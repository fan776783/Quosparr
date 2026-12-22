package droid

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

// SessionClientName is the ClientRows label for Droid local sessions.
const SessionClientName = "Droid"

const (
	sessionSettingsSuffix = ".settings.json"
	sessionFileLimit      = 1 << 20
	jsonlPrefixBytes      = 512
	jsonlTurnFiguresTag   = `"agent_turn_figures"`
	sessionPricingPrefix  = "droid-snapshot"
)

// SessionScanner reads local Droid session summaries under Dir (normally
// <home>/.factory/sessions) and totals their API-equivalent cost.
type SessionScanner struct {
	// Dir is the Droid sessions directory, normally <home>/.factory/sessions.
	Dir string
	// Location decides local calendar days; nil means time.Local.
	Location *time.Location
	// PricingSnapshot is captured once per scan.
	PricingSnapshot func() pricing.Snapshot
}

type tokenUsageCounters struct {
	InputTokens         int64 `json:"inputTokens"`
	OutputTokens        int64 `json:"outputTokens"`
	CacheCreationTokens int64 `json:"cacheCreationTokens"`
	CacheReadTokens     int64 `json:"cacheReadTokens"`
	ThinkingTokens      int64 `json:"thinkingTokens"`
}

func (c tokenUsageCounters) clamped() tokenUsageCounters {
	return tokenUsageCounters{
		InputTokens:         max(0, c.InputTokens),
		OutputTokens:        max(0, c.OutputTokens),
		CacheCreationTokens: max(0, c.CacheCreationTokens),
		CacheReadTokens:     max(0, c.CacheReadTokens),
		ThinkingTokens:      max(0, c.ThinkingTokens),
	}
}

func (c tokenUsageCounters) totalTokens() int64 {
	cl := c.clamped()
	// thinkingTokens is already included in outputTokens.
	return cl.InputTokens + cl.CacheCreationTokens + cl.CacheReadTokens + cl.OutputTokens
}

func (c tokenUsageCounters) add(other tokenUsageCounters) tokenUsageCounters {
	a, b := c.clamped(), other.clamped()
	return tokenUsageCounters{
		InputTokens:         a.InputTokens + b.InputTokens,
		OutputTokens:        a.OutputTokens + b.OutputTokens,
		CacheCreationTokens: a.CacheCreationTokens + b.CacheCreationTokens,
		CacheReadTokens:     a.CacheReadTokens + b.CacheReadTokens,
		ThinkingTokens:      a.ThinkingTokens + b.ThinkingTokens,
	}
}

func (c tokenUsageCounters) sub(other tokenUsageCounters) tokenUsageCounters {
	a, b := c.clamped(), other.clamped()
	return tokenUsageCounters{
		InputTokens:         max(0, a.InputTokens-b.InputTokens),
		OutputTokens:        max(0, a.OutputTokens-b.OutputTokens),
		CacheCreationTokens: max(0, a.CacheCreationTokens-b.CacheCreationTokens),
		CacheReadTokens:     max(0, a.CacheReadTokens-b.CacheReadTokens),
		ThinkingTokens:      max(0, a.ThinkingTokens-b.ThinkingTokens),
	}
}

type sessionTokenUsage struct {
	tokenUsageCounters
	ByModel map[string]tokenUsageCounters `json:"byModel"`
}

type sessionSettingsDoc struct {
	Model                 string             `json:"model"`
	ReasoningEffort       string             `json:"reasoningEffort"`
	AssistantActiveTimeMs float64            `json:"assistantActiveTimeMs"`
	TokenUsage            *sessionTokenUsage `json:"tokenUsage"`
}

type jsonlTurnFiguresDoc struct {
	Type    string `json:"type"`
	TurnID  string `json:"turnId"`
	Figures *struct {
		TokenUsage      *sessionTokenUsage `json:"tokenUsage"`
		ChildTokenUsage *sessionTokenUsage `json:"childTokenUsage"`
		DurationMs      float64            `json:"durationMs"`
	} `json:"figures"`
}

type sessionUsageSlice struct {
	Time     time.Time
	Model    string
	Counters tokenUsageCounters
}

// ScanCost totals the API-equivalent cost of Droid sessions whose turn or
// fallback timestamps fall inside [w.Start, w.End). Missing directories yield
// an empty unavailable Summary without error.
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

// ScanEvents reads Droid sessions and returns priced events in [w.Start, w.End)
// together with the vendor pricing version stamp. Sessions with per-turn
// agent_turn_figures in their sibling .jsonl are attributed per turn and per
// model (subtracting childTokenUsage to avoid double-counting sub-agent
// sessions, plus any unflushed .settings.json residual at session mtime).
// Legacy sessions without agent_turn_figures fall back to .settings.json
// (preferring tokenUsage.byModel over top-level model) at session mtime.
// Missing directories yield nil events without error.
func (s SessionScanner) ScanEvents(ctx context.Context, w usage.Window, now time.Time) ([]usage.PricedEvent, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var snap pricing.Snapshot
	if s.PricingSnapshot != nil {
		snap = s.PricingSnapshot()
	}
	pricingVersion := usage.VendorPricingVersion(sessionPricingPrefix, snap)

	if s.Dir == "" {
		return nil, pricingVersion, nil
	}
	root := filepath.Clean(s.Dir)
	st, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, pricingVersion, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !st.IsDir() {
		return nil, "", fmt.Errorf("droid: sessions root is not a directory")
	}

	var events []usage.PricedEvent
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return nil
		}
		name := d.Name()
		if path != root && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(name, sessionSettingsSuffix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		sessionTime := info.ModTime()
		jsonlPath := strings.TrimSuffix(path, sessionSettingsSuffix) + ".jsonl"
		hasJSONL := false
		if jinfo, err := os.Stat(jsonlPath); err == nil {
			hasJSONL = true
			if jinfo.ModTime().After(sessionTime) {
				sessionTime = jinfo.ModTime()
			}
		}
		// If the session was last modified before w.Start, neither its turns
		// nor its settings fallback can fall inside [w.Start, w.End).
		if sessionTime.Before(w.Start) {
			return nil
		}
		doc, ok := readSessionSettings(path)
		if !ok || doc.TokenUsage == nil || !hasPositiveUsage(doc.TokenUsage) {
			return nil
		}

		project := usage.UnknownProject
		parentDir := filepath.Dir(path)
		if parentDir != root {
			if base := filepath.Base(parentDir); base != "" && base != "." && base != string(filepath.Separator) {
				project = base
			}
		}

		var slices []sessionUsageSlice
		var hasATF bool
		if hasJSONL {
			slices, hasATF = readJSONLTurnUsage(jsonlPath, doc.Model, sessionTime)
		}
		if hasATF {
			slices = appendSettingsResidual(slices, doc, sessionTime)
		} else {
			if !sessionTime.Before(w.End) {
				return nil
			}
			slices = settingsUsageSlices(doc, sessionTime)
		}

		for _, sl := range slices {
			if sl.Time.Before(w.Start) || !sl.Time.Before(w.End) {
				continue
			}
			ev, ok := buildPricedEvent(sl, project, path, snap)
			if ok {
				events = append(events, ev)
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return events, pricingVersion, nil
}

func hasPositiveUsage(tu *sessionTokenUsage) bool {
	if tu == nil {
		return false
	}
	if tu.totalTokens() > 0 {
		return true
	}
	for _, c := range tu.ByModel {
		if c.totalTokens() > 0 {
			return true
		}
	}
	return false
}

func isCustomModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "custom:")
}

func buildPricedEvent(sl sessionUsageSlice, project, sessionPath string, snap pricing.Snapshot) (usage.PricedEvent, bool) {
	model := strings.TrimSpace(sl.Model)
	if isCustomModel(model) {
		return usage.PricedEvent{}, false
	}
	c := sl.Counters.clamped()
	input := c.InputTokens
	cacheWrite := c.CacheCreationTokens
	cacheRead := c.CacheReadTokens
	output := c.OutputTokens
	uncached := input + cacheWrite
	total := uncached + cacheRead + output
	if total == 0 {
		return usage.PricedEvent{}, false
	}
	if model == "" {
		model = "unknown"
	}
	var usd *decimal.Decimal
	var reason string
	if pm, found := snap.LookupVendor(model); !found {
		reason = "unknown-model:" + model
	} else if cost, priced := usage.VendorCost(pm, input, cacheRead, cacheWrite, output, -1); priced {
		usd = &cost
	} else {
		reason = "missing-price-rule:" + model
	}
	return usage.PricedEvent{
		Time:    sl.Time,
		Model:   model,
		Project: project,
		Session: sessionPath,
		Totals: usage.Totals{
			TotalTokens:         total,
			UncachedInputTokens: uncached,
			CachedInputTokens:   cacheRead,
			OutputTokens:        output,
			Turns:               0,
		},
		USD:            usd,
		UnpricedReason: reason,
	}, true
}

func settingsUsageSlices(doc sessionSettingsDoc, sessionTime time.Time) []sessionUsageSlice {
	tu := doc.TokenUsage
	if tu == nil {
		return nil
	}
	if len(tu.ByModel) == 0 {
		if tu.totalTokens() == 0 {
			return nil
		}
		return []sessionUsageSlice{{
			Time:     sessionTime,
			Model:    doc.Model,
			Counters: tu.tokenUsageCounters.clamped(),
		}}
	}
	models := sortedModelKeys(tu.ByModel)
	var out []sessionUsageSlice
	var sumByModel tokenUsageCounters
	for _, m := range models {
		c := tu.ByModel[m].clamped()
		sumByModel = sumByModel.add(c)
		if c.totalTokens() > 0 {
			out = append(out, sessionUsageSlice{
				Time:     sessionTime,
				Model:    m,
				Counters: c,
			})
		}
	}
	// Sessions started on older Droid CLI versions (without byModel) and resumed
	// on newer versions may have top-level tokenUsage larger than sum(byModel).
	if residual := tu.tokenUsageCounters.sub(sumByModel); residual.totalTokens() > 0 {
		out = append(out, sessionUsageSlice{
			Time:     sessionTime,
			Model:    doc.Model,
			Counters: residual,
		})
	}
	return out
}

// appendSettingsResidual reconciles per-turn agent_turn_figures totals against
// .settings.json tokenUsage so an active or interrupted final turn whose
// figures line has not yet been written to .jsonl is still accounted for at
// sessionTime, without double-counting completed turns.
func appendSettingsResidual(turns []sessionUsageSlice, doc sessionSettingsDoc, sessionTime time.Time) []sessionUsageSlice {
	tu := doc.TokenUsage
	if tu == nil {
		return turns
	}
	byModelSum := map[string]tokenUsageCounters{}
	var allTurnsSum tokenUsageCounters
	for _, sl := range turns {
		m := strings.TrimSpace(sl.Model)
		byModelSum[m] = byModelSum[m].add(sl.Counters)
		allTurnsSum = allTurnsSum.add(sl.Counters)
	}
	if len(tu.ByModel) > 0 {
		var settingsByModelSum tokenUsageCounters
		for _, m := range sortedModelKeys(tu.ByModel) {
			sc := tu.ByModel[m].clamped()
			settingsByModelSum = settingsByModelSum.add(sc)
			if res := sc.sub(byModelSum[strings.TrimSpace(m)]); res.totalTokens() > 0 {
				turns = append(turns, sessionUsageSlice{
					Time:     sessionTime,
					Model:    m,
					Counters: res,
				})
			}
		}
		// Unattributed pre-byModel tokens in top-level tokenUsage, if any remain
		// unaccounted for by turn figures.
		if topExtra := tu.tokenUsageCounters.sub(settingsByModelSum); topExtra.totalTokens() > 0 {
			if unattributed := topExtra.sub(allTurnsSum.sub(settingsByModelSum)); unattributed.totalTokens() > 0 {
				turns = append(turns, sessionUsageSlice{
					Time:     sessionTime,
					Model:    doc.Model,
					Counters: unattributed,
				})
			}
		}
		return turns
	}
	if res := tu.tokenUsageCounters.sub(allTurnsSum); res.totalTokens() > 0 {
		turns = append(turns, sessionUsageSlice{
			Time:     sessionTime,
			Model:    doc.Model,
			Counters: res,
		})
	}
	return turns
}

type parsedTurnRecord struct {
	turnID string
	slices []sessionUsageSlice
}

// readJSONLTurnUsage streams jsonlPath and extracts per-turn own token usage
// from agent_turn_figures records (figures.tokenUsage minus
// figures.childTokenUsage). Arbitrarily long non-figure lines (such as large
// tool outputs or embedded images) are streamed without full buffering.
func readJSONLTurnUsage(jsonlPath, fallbackModel string, sessionTime time.Time) ([]sessionUsageSlice, bool) {
	f, err := os.Open(jsonlPath)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	var lastTS time.Time
	idTS := map[string]time.Time{}
	var records []parsedTurnRecord
	turnIndex := map[string]int{}
	hasATF := false

	for {
		prefix, rest, isATF, eof, err := readJSONLLine(r)
		if err != nil {
			break
		}
		if len(prefix) > 0 {
			if isATF {
				var full []byte
				if len(rest) == 0 {
					full = prefix
				} else {
					full = make([]byte, 0, len(prefix)+len(rest))
					full = append(full, prefix...)
					full = append(full, rest...)
				}
				var doc jsonlTurnFiguresDoc
				if json.Unmarshal(full, &doc) == nil && doc.Type == "agent_turn_figures" && doc.Figures != nil && doc.Figures.TokenUsage != nil {
					hasATF = true
					turnTime := lastTS
					if turnTime.IsZero() && doc.TurnID != "" {
						if t, ok := idTS[doc.TurnID]; ok {
							turnTime = t
							if doc.Figures.DurationMs > 0 {
								turnTime = turnTime.Add(time.Duration(doc.Figures.DurationMs) * time.Millisecond)
							}
						}
					}
					if turnTime.IsZero() {
						turnTime = sessionTime
					}
					sl := turnOwnUsageSlices(doc.Figures.TokenUsage, doc.Figures.ChildTokenUsage, fallbackModel, turnTime)
					rec := parsedTurnRecord{turnID: doc.TurnID, slices: sl}
					if doc.TurnID != "" {
						if idx, exists := turnIndex[doc.TurnID]; exists {
							records[idx] = rec
						} else {
							turnIndex[doc.TurnID] = len(records)
							records = append(records, rec)
						}
					} else {
						records = append(records, rec)
					}
				}
			} else if bytes.Contains(prefix, []byte(`"timestamp"`)) {
				id, ts := extractJSONLPrefixMeta(prefix)
				if !ts.IsZero() {
					lastTS = ts
					if id != "" {
						idTS[id] = ts
					}
				}
			}
		}
		if eof {
			break
		}
	}

	if !hasATF {
		return nil, false
	}
	var out []sessionUsageSlice
	for _, rec := range records {
		out = append(out, rec.slices...)
	}
	return out, true
}

func turnOwnUsageSlices(tu, child *sessionTokenUsage, fallbackModel string, turnTime time.Time) []sessionUsageSlice {
	if tu == nil {
		return nil
	}
	if len(tu.ByModel) > 0 {
		var childByModel map[string]tokenUsageCounters
		if child != nil {
			childByModel = child.ByModel
		}
		var out []sessionUsageSlice
		for _, m := range sortedModelKeys(tu.ByModel) {
			own := tu.ByModel[m].sub(childByModel[m])
			if own.totalTokens() > 0 {
				out = append(out, sessionUsageSlice{
					Time:     turnTime,
					Model:    m,
					Counters: own,
				})
			}
		}
		return out
	}
	var childTotals tokenUsageCounters
	if child != nil {
		childTotals = child.tokenUsageCounters
	}
	own := tu.tokenUsageCounters.sub(childTotals)
	if own.totalTokens() == 0 {
		return nil
	}
	return []sessionUsageSlice{{
		Time:     turnTime,
		Model:    fallbackModel,
		Counters: own,
	}}
}

// readJSONLLine reads one line from r. It retains up to jsonlPrefixBytes in
// prefix; only when the prefix identifies an agent_turn_figures record does it
// retain the remainder (up to sessionFileLimit). All other long lines are
// drained without retaining their body.
func readJSONLLine(r *bufio.Reader) (prefix, rest []byte, isATF, eof bool, err error) {
	var pbuf [jsonlPrefixBytes]byte
	plen := 0
	decided := false
	tooLarge := false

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
				isATF = bytes.Contains(pbuf[:plen], []byte(jsonlTurnFiguresTag))
			}
			if isATF && len(frag) > 0 && !tooLarge {
				if len(rest)+len(frag) <= sessionFileLimit {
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
			return nil, nil, false, false, rerr
		}
		break
	}
	if tooLarge {
		return nil, nil, false, eof, nil
	}
	if !decided && plen > 0 {
		isATF = bytes.Contains(pbuf[:plen], []byte(jsonlTurnFiguresTag))
	}
	prefix = bytes.TrimSpace(pbuf[:plen])
	if isATF && len(rest) > 0 {
		// Re-slice without trimming the join boundary; only trim trailing newline.
		prefix = append([]byte(nil), pbuf[:plen]...)
		rest = bytes.TrimRight(rest, "\r\n")
	} else {
		prefix = append([]byte(nil), prefix...)
	}
	return prefix, rest, isATF, eof, nil
}

// extractJSONLPrefixMeta reads top-level "id" and "timestamp" string fields
// from the beginning of a JSON object line, stopping before any nested object
// or array so truncated prefixes of multi-megabyte lines parse cleanly.
func extractJSONLPrefixMeta(prefix []byte) (id string, ts time.Time) {
	dec := json.NewDecoder(bytes.NewReader(prefix))
	tok, err := dec.Token()
	if err != nil {
		return "", time.Time{}
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", time.Time{}
	}
	for {
		tok, err = dec.Token()
		if err != nil {
			break
		}
		key, ok := tok.(string)
		if !ok {
			break
		}
		val, err := dec.Token()
		if err != nil {
			break
		}
		if d, isDelim := val.(json.Delim); isDelim && (d == '{' || d == '[') {
			break
		}
		switch key {
		case "id":
			if s, ok := val.(string); ok {
				id = s
			}
		case "timestamp":
			if s, ok := val.(string); ok {
				if parsed, perr := time.Parse(time.RFC3339Nano, strings.TrimSpace(s)); perr == nil {
					ts = parsed
				}
			}
		}
		if id != "" && !ts.IsZero() {
			break
		}
	}
	return id, ts
}

func sortedModelKeys(m map[string]tokenUsageCounters) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func readSessionSettings(path string) (sessionSettingsDoc, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sessionSettingsDoc{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, sessionFileLimit+1))
	if err != nil || len(data) > sessionFileLimit {
		return sessionSettingsDoc{}, false
	}
	var doc sessionSettingsDoc
	if json.Unmarshal(data, &doc) != nil {
		return sessionSettingsDoc{}, false
	}
	return doc, true
}
