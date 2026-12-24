package copilot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

// SessionClientName is the ClientRows label for Copilot CLI local sessions.
const SessionClientName = "Copilot CLI"

const (
	sessionStateDirName  = "session-state"
	sessionEventsFile    = "events.jsonl"
	sessionWorkspaceFile = "workspace.yaml"
	sessionLineLimit     = 2 << 20
	sessionYAMLMaxBytes  = 32 << 10
	jsonlPrefixBytes     = 256
	sessionPricingPrefix = "copilot-snapshot"
)

// SessionScanner reads local Copilot CLI session logs under Dir (normally
// <home>/.copilot or $COPILOT_HOME), scanning session-state/<id>/events.jsonl
// for API-equivalent cost, cache hit analysis, and model speed.
type SessionScanner struct {
	// Dir is the Copilot CLI home directory, normally <home>/.copilot.
	Dir string
	// Location decides local calendar days; nil means time.Local.
	Location *time.Location
	// PricingSnapshot is captured once per scan.
	PricingSnapshot func() pricing.Snapshot
}

type sessionRecord struct {
	Time            time.Time
	Model           string
	Effort          string
	UncachedInput   int64
	CacheRead       int64
	CacheWrite      int64
	Output          int64
	DurationMs      float64
	TTFTMs          float64
	HasPromptLength bool
}

func (r sessionRecord) totalInput() int64 {
	return r.UncachedInput + r.CacheRead + r.CacheWrite
}

func (r sessionRecord) totalTokens() int64 {
	return r.totalInput() + r.Output
}

type parsedSession struct {
	ID          string
	Title       string
	Project     string
	UpdatedAt   time.Time
	Records     []sessionRecord
	UnreadLines int
}

type sessionWorkspaceMeta struct {
	CWD   string
	Title string
}

type eventHeader struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

type eventStartData struct {
	Context struct {
		CWD     string `json:"cwd"`
		GitRoot string `json:"gitRoot"`
	} `json:"context"`
}

type eventModelChangeData struct {
	NewModel string `json:"newModel"`
}

type eventTokenDetail struct {
	TokenCount int64  `json:"tokenCount"`
	TokenType  string `json:"tokenType"`
	Model      string `json:"model"`
}

type eventUsageRecordData struct {
	Usage struct {
		Model              string  `json:"model"`
		InputTokens        int64   `json:"inputTokens"`
		OutputTokens       int64   `json:"outputTokens"`
		CacheReadTokens    int64   `json:"cacheReadTokens"`
		CacheWriteTokens   int64   `json:"cacheWriteTokens"`
		ReasoningTokens    int64   `json:"reasoningTokens"`
		Duration           float64 `json:"duration"`
		TimeToFirstTokenMs float64 `json:"timeToFirstTokenMs"`
		ReasoningEffort    string  `json:"reasoningEffort"`
		CopilotUsage       *struct {
			TokenDetails []eventTokenDetail `json:"tokenDetails"`
		} `json:"copilotUsage"`
	} `json:"usage"`
}

type eventShutdownData struct {
	TokenDetails map[string]struct {
		TokenCount int64 `json:"tokenCount"`
	} `json:"tokenDetails"`
	AccountingSnapshot *struct {
		ModelMetrics map[string]struct {
			Usage struct {
				InputTokens      int64 `json:"inputTokens"`
				OutputTokens     int64 `json:"outputTokens"`
				CacheReadTokens  int64 `json:"cacheReadTokens"`
				CacheWriteTokens int64 `json:"cacheWriteTokens"`
			} `json:"usage"`
		} `json:"modelMetrics"`
	} `json:"accountingSnapshot"`
}

// ScanCost totals the API-equivalent cost of Copilot CLI sessions whose model
// calls fall inside [w.Start, w.End). Missing directories yield an empty
// unavailable Summary without error.
func (s SessionScanner) ScanCost(ctx context.Context, w usage.Window, now time.Time) (usage.Summary, error) {
	if now.IsZero() {
		now = time.Now()
	}
	loc := s.Location
	if loc == nil {
		loc = time.Local
	}
	events, pricingVersion, err := s.ScanEvents(ctx, w, now)
	if err != nil {
		return usage.Summary{}, err
	}
	return usage.SummarizePricedEvents(events, w, loc, SessionClientName, pricingVersion, now), nil
}

// ScanEvents reads Copilot CLI sessions and returns priced events in
// [w.Start, w.End) together with the vendor pricing version stamp. Missing
// directories yield nil events without error.
func (s SessionScanner) ScanEvents(ctx context.Context, w usage.Window, now time.Time) ([]usage.PricedEvent, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var snap pricing.Snapshot
	if s.PricingSnapshot != nil {
		snap = s.PricingSnapshot()
	}
	pricingVersion := usage.VendorPricingVersion(sessionPricingPrefix, snap)
	entries, err := s.listSessionFiles(ctx, w.Start)
	if err != nil {
		return nil, "", err
	}
	var events []usage.PricedEvent
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		parsed, ok := readSessionEvents(entry)
		if !ok {
			continue
		}
		for _, rec := range parsed.Records {
			if rec.Time.Before(w.Start) || !rec.Time.Before(w.End) {
				continue
			}
			if ev, ok := buildPricedEvent(rec, parsed.Project, parsed.ID, snap); ok {
				events = append(events, ev)
			}
		}
	}
	return events, pricingVersion, nil
}

func buildPricedEvent(rec sessionRecord, project, sessionID string, snap pricing.Snapshot) (usage.PricedEvent, bool) {
	prompt := rec.totalInput()
	total := prompt + rec.Output
	if total <= 0 {
		return usage.PricedEvent{}, false
	}
	model := strings.TrimSpace(rec.Model)
	if model == "" {
		model = "unknown"
	}
	promptForTier := int64(-1)
	if rec.HasPromptLength {
		promptForTier = prompt
	}
	var usd *decimal.Decimal
	var reason string
	if pm, found := snap.LookupVendor(model); !found {
		reason = "unknown-model:" + model
	} else if cost, priced := usage.VendorCost(pm, rec.UncachedInput, rec.CacheRead, rec.CacheWrite, rec.Output, promptForTier); priced {
		usd = &cost
	} else {
		reason = "missing-price-rule:" + model
	}
	turns := int64(1)
	if !rec.HasPromptLength {
		turns = 0
	}
	return usage.PricedEvent{
		Time:    rec.Time,
		Model:   model,
		Project: project,
		Session: sessionID,
		Totals: usage.Totals{
			TotalTokens:         total,
			UncachedInputTokens: rec.UncachedInput + rec.CacheWrite,
			CachedInputTokens:   rec.CacheRead,
			OutputTokens:        rec.Output,
			Turns:               turns,
		},
		USD:            usd,
		UnpricedReason: reason,
	}, true
}

type sessionFileEntry struct {
	id         string
	dir        string
	eventsPath string
	mtime      time.Time
}

func (s SessionScanner) listSessionFiles(ctx context.Context, minTime time.Time) ([]sessionFileEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.Dir) == "" {
		return nil, nil
	}
	root := filepath.Join(filepath.Clean(s.Dir), sessionStateDirName)
	st, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("copilot: session-state path is not a directory")
	}
	items, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []sessionFileEntry
	for _, item := range items {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		name := item.Name()
		if strings.HasPrefix(name, ".") || !item.IsDir() {
			continue
		}
		dir := filepath.Join(root, name)
		evPath := filepath.Join(dir, sessionEventsFile)
		info, err := os.Stat(evPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if !minTime.IsZero() && info.ModTime().Before(minTime) {
			continue
		}
		out = append(out, sessionFileEntry{
			id:         name,
			dir:        dir,
			eventsPath: evPath,
			mtime:      info.ModTime(),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].mtime.Equal(out[j].mtime) {
			return out[i].mtime.After(out[j].mtime)
		}
		return out[i].id < out[j].id
	})
	return out, nil
}

func readSessionEvents(entry sessionFileEntry) (parsedSession, bool) {
	f, err := os.Open(entry.eventsPath)
	if err != nil {
		return parsedSession{}, false
	}
	defer f.Close()

	meta := readWorkspaceMeta(filepath.Join(entry.dir, sessionWorkspaceFile))
	parsed := parsedSession{
		ID:        entry.id,
		Title:     meta.Title,
		Project:   usage.ProjectDisplayName(meta.CWD),
		UpdatedAt: entry.mtime,
	}

	r := bufio.NewReaderSize(f, 64*1024)
	var lastModel string
	var shutdownFallback []sessionRecord

	for {
		line, keep, eof, err := readCopilotJSONLLine(r)
		if err != nil {
			break
		}
		if keep && len(line) > 0 {
			var hdr eventHeader
			if json.Unmarshal(line, &hdr) != nil {
				parsed.UnreadLines++
			} else {
				ts := parseEventTime(hdr.Timestamp, entry.mtime)
				switch hdr.Type {
				case "session.start":
					var d eventStartData
					if json.Unmarshal(hdr.Data, &d) == nil {
						cwd := strings.TrimSpace(d.Context.CWD)
						if cwd == "" {
							cwd = strings.TrimSpace(d.Context.GitRoot)
						}
						if cwd != "" && parsed.Project == usage.UnknownProject {
							parsed.Project = usage.ProjectDisplayName(cwd)
						}
					}
				case "session.model_change":
					var d eventModelChangeData
					if json.Unmarshal(hdr.Data, &d) == nil && strings.TrimSpace(d.NewModel) != "" {
						lastModel = strings.TrimSpace(d.NewModel)
					}
				case "session.usage_record":
					if rec, ok := parseUsageRecord(hdr.Data, ts, lastModel); ok {
						parsed.Records = append(parsed.Records, rec)
					}
				case "session.shutdown":
					if len(parsed.Records) == 0 {
						shutdownFallback = parseShutdownRecords(hdr.Data, ts, lastModel)
					}
				}
			}
		}
		if eof {
			break
		}
	}

	if len(parsed.Records) == 0 && len(shutdownFallback) > 0 {
		parsed.Records = shutdownFallback
	}
	if parsed.Title == "" && parsed.Project != "" && parsed.Project != usage.UnknownProject {
		parsed.Title = parsed.Project
	}
	return parsed, true
}

func parseUsageRecord(raw json.RawMessage, ts time.Time, fallbackModel string) (sessionRecord, bool) {
	var d eventUsageRecordData
	if json.Unmarshal(raw, &d) != nil {
		return sessionRecord{}, false
	}
	u := d.Usage
	model := strings.TrimSpace(u.Model)
	if model == "" {
		model = fallbackModel
	}
	cacheRead := max(0, u.CacheReadTokens)
	cacheWrite := max(0, u.CacheWriteTokens)
	output := max(0, u.OutputTokens)
	totalInput := max(0, u.InputTokens)

	var uncached int64
	if u.CopilotUsage != nil && len(u.CopilotUsage.TokenDetails) > 0 {
		var tdInput, tdRead, tdWrite, tdOut int64
		for _, td := range u.CopilotUsage.TokenDetails {
			cnt := max(0, td.TokenCount)
			switch td.TokenType {
			case "input":
				tdInput += cnt
			case "cache_read":
				tdRead += cnt
			case "cache_write":
				tdWrite += cnt
			case "output":
				tdOut += cnt
			}
			if model == "" && strings.TrimSpace(td.Model) != "" {
				model = strings.TrimSpace(td.Model)
			}
		}
		if cacheRead == 0 && tdRead > 0 {
			cacheRead = tdRead
		}
		if cacheWrite == 0 && tdWrite > 0 {
			cacheWrite = tdWrite
		}
		if output == 0 && tdOut > 0 {
			output = tdOut
		}
		uncached = tdInput
		if extra := totalInput - (uncached + cacheRead + cacheWrite); extra > 0 {
			uncached += extra
		}
	} else {
		uncached = max(0, totalInput-cacheRead-cacheWrite)
	}

	rec := sessionRecord{
		Time:            ts,
		Model:           model,
		Effort:          strings.TrimSpace(u.ReasoningEffort),
		UncachedInput:   uncached,
		CacheRead:       cacheRead,
		CacheWrite:      cacheWrite,
		Output:          output,
		DurationMs:      u.Duration,
		TTFTMs:          u.TimeToFirstTokenMs,
		HasPromptLength: true,
	}
	return rec, rec.totalTokens() > 0
}

func parseShutdownRecords(raw json.RawMessage, ts time.Time, fallbackModel string) []sessionRecord {
	var d eventShutdownData
	if json.Unmarshal(raw, &d) != nil {
		return nil
	}
	if d.AccountingSnapshot != nil && len(d.AccountingSnapshot.ModelMetrics) > 0 {
		models := make([]string, 0, len(d.AccountingSnapshot.ModelMetrics))
		for m := range d.AccountingSnapshot.ModelMetrics {
			models = append(models, m)
		}
		sort.Strings(models)
		var out []sessionRecord
		for _, m := range models {
			u := d.AccountingSnapshot.ModelMetrics[m].Usage
			cr := max(0, u.CacheReadTokens)
			cw := max(0, u.CacheWriteTokens)
			inTotal := max(0, u.InputTokens)
			uncached := max(0, inTotal-cr-cw)
			rec := sessionRecord{
				Time:          ts,
				Model:         strings.TrimSpace(m),
				UncachedInput: uncached,
				CacheRead:     cr,
				CacheWrite:    cw,
				Output:        max(0, u.OutputTokens),
			}
			if rec.totalTokens() > 0 {
				out = append(out, rec)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if len(d.TokenDetails) > 0 {
		rec := sessionRecord{
			Time:          ts,
			Model:         fallbackModel,
			UncachedInput: max(0, d.TokenDetails["input"].TokenCount),
			CacheRead:     max(0, d.TokenDetails["cache_read"].TokenCount),
			CacheWrite:    max(0, d.TokenDetails["cache_write"].TokenCount),
			Output:        max(0, d.TokenDetails["output"].TokenCount),
		}
		if rec.totalTokens() > 0 {
			return []sessionRecord{rec}
		}
	}
	return nil
}

func parseEventTime(raw string, fallback time.Time) time.Time {
	s := strings.TrimSpace(raw)
	if s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
	}
	return fallback
}

// readCopilotJSONLLine streams one line from events.jsonl. Only the few event
// types carrying session metadata or usage counters are retained in full; all
// large message/tool lines are drained without buffering.
func readCopilotJSONLLine(r *bufio.Reader) (line []byte, keep, eof bool, err error) {
	var pbuf [jsonlPrefixBytes]byte
	plen := 0
	decided := false
	tooLarge := false
	var rest []byte

	for {
		frag, rerr := r.ReadSlice('\n')
		if len(frag) > 0 {
			if plen < jsonlPrefixBytes {
				n := copy(pbuf[plen:], frag)
				plen += n
				frag = frag[n:]
			}
			if !decided && (plen >= jsonlPrefixBytes || rerr != bufio.ErrBufferFull) {
				decided = true
				keep = isWantedCopilotEvent(pbuf[:plen])
			}
			if keep && len(frag) > 0 && !tooLarge {
				if len(rest)+len(frag) <= sessionLineLimit {
					rest = append(rest, frag...)
				} else {
					tooLarge = true
					rest = nil
				}
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr == io.EOF {
			eof = true
		} else if rerr != nil {
			return nil, false, false, rerr
		}
		break
	}
	if tooLarge {
		return nil, false, eof, nil
	}
	if !decided && plen > 0 {
		keep = isWantedCopilotEvent(pbuf[:plen])
	}
	if !keep {
		return nil, false, eof, nil
	}
	if len(rest) == 0 {
		return bytes.TrimSpace(append([]byte(nil), pbuf[:plen]...)), true, eof, nil
	}
	full := make([]byte, 0, plen+len(rest))
	full = append(full, pbuf[:plen]...)
	full = append(full, rest...)
	return bytes.TrimSpace(full), true, eof, nil
}

var wantedEventTags = [][]byte{
	[]byte(`"session.usage_record"`),
	[]byte(`"session.start"`),
	[]byte(`"session.model_change"`),
	[]byte(`"session.shutdown"`),
}

func isWantedCopilotEvent(prefix []byte) bool {
	for _, tag := range wantedEventTags {
		if bytes.Contains(prefix, tag) {
			return true
		}
	}
	return false
}

// readWorkspaceMeta parses the small flat workspace.yaml next to events.jsonl
// for cwd/git_root and a single-line title without adding a YAML dependency.
func readWorkspaceMeta(path string) sessionWorkspaceMeta {
	f, err := os.Open(path)
	if err != nil {
		return sessionWorkspaceMeta{}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, sessionYAMLMaxBytes))
	if err != nil {
		return sessionWorkspaceMeta{}
	}
	var meta sessionWorkspaceMeta
	var gitRoot string
	lines := strings.Split(string(data), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		switch {
		case strings.HasPrefix(line, "cwd:"):
			meta.CWD = unquoteYAMLValue(strings.TrimSpace(strings.TrimPrefix(line, "cwd:")))
		case strings.HasPrefix(line, "git_root:"):
			gitRoot = unquoteYAMLValue(strings.TrimSpace(strings.TrimPrefix(line, "git_root:")))
		case strings.HasPrefix(line, "name:"):
			val := strings.TrimSpace(strings.TrimPrefix(line, "name:"))
			if val == "|-" || val == "|" || val == ">-" || val == ">" {
				for j := i + 1; j < len(lines); j++ {
					next := strings.TrimRight(lines[j], "\r")
					if next != "" && next[0] != ' ' && next[0] != '\t' {
						break
					}
					trimmed := strings.TrimSpace(next)
					if trimmed != "" {
						val = trimmed
						break
					}
				}
			}
			val = cleanSessionTitle(unquoteYAMLValue(val))
			if val != "" {
				meta.Title = val
			}
		}
	}
	if meta.CWD == "" {
		meta.CWD = gitRoot
	}
	return meta
}

func unquoteYAMLValue(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func cleanSessionTitle(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "<") {
		return ""
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if runes := []rune(s); len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return s
}
