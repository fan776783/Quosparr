package omppass

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

// SessionClientName is the ClientRows label for omp pass local sessions.
const SessionClientName = "omp pass"

const (
	sessionPricingPrefix = "omppass-snapshot"
	jsonlLineLimit       = 2 << 20
	jsonlPrefixBytes     = 256
)

// SessionScanner reads local omp session logs under Dir (normally
// <home>/.omp/agent/sessions) and filters to omp pass (provider "stencil")
// assistant turns for API-equivalent cost, cache hit analysis, and speed.
type SessionScanner struct {
	// Dir is the omp sessions directory, normally <home>/.omp/agent/sessions.
	Dir string
	// Location decides local calendar days; nil means time.Local.
	Location *time.Location
	// PricingSnapshot is captured once per scan.
	PricingSnapshot func() pricing.Snapshot
}

type sessionEntry struct {
	path  string
	id    string
	dir   string
	mtime time.Time
}

type sessionRecord struct {
	Time          time.Time
	Model         string
	Effort        string
	ServiceTier   string
	UncachedInput int64
	CacheRead     int64
	CacheWrite    int64
	Output        int64
	DurationMs    float64
	TTFTMs        float64
	LocalCostUSD  float64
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

type jsonlEnvelope struct {
	Type          string          `json:"type"`
	ID            string          `json:"id"`
	Timestamp     string          `json:"timestamp"`
	CWD           string          `json:"cwd"`
	Title         string          `json:"title"`
	ThinkingLevel string          `json:"thinkingLevel"`
	Message       json.RawMessage `json:"message"`
}

type assistantMessage struct {
	Role        string             `json:"role"`
	Provider    string             `json:"provider"`
	Model       string             `json:"model"`
	ServiceTier string             `json:"serviceTier"`
	Timestamp   int64              `json:"timestamp"`
	CompletedAt int64              `json:"completedAt"`
	Duration    float64            `json:"duration"`
	TTFT        float64            `json:"ttft"`
	Usage       *assistantUsageDoc `json:"usage"`
}

type assistantUsageDoc struct {
	Input      int64             `json:"input"`
	Output     int64             `json:"output"`
	CacheRead  int64             `json:"cacheRead"`
	CacheWrite int64             `json:"cacheWrite"`
	Cost       *assistantCostDoc `json:"cost"`
}

type assistantCostDoc struct {
	Total float64 `json:"total"`
}

// ScanCost totals the API-equivalent cost of omp pass assistant calls inside
// [w.Start, w.End). Missing directories yield an empty unavailable Summary
// without error.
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

// ScanEvents reads omp session logs and returns priced omp pass events in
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
		parsed, ok := readSessionFile(entry)
		if !ok {
			continue
		}
		project := parsed.Project
		if project == "" {
			project = usage.UnknownProject
		}
		for _, rec := range parsed.Records {
			if rec.Time.Before(w.Start) || !rec.Time.Before(w.End) {
				continue
			}
			if ev, ok := buildPricedEvent(rec, project, entry.path, snap); ok {
				events = append(events, ev)
			}
		}
	}
	return events, pricingVersion, nil
}

func (s SessionScanner) listSessionFiles(ctx context.Context, minModTime time.Time) ([]sessionEntry, error) {
	if s.Dir == "" {
		return nil, nil
	}
	root := filepath.Clean(s.Dir)
	st, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("omppass: sessions root is not a directory")
	}

	var entries []sessionEntry
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if path != root && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if !minModTime.IsZero() && info.ModTime().Before(minModTime) {
			return nil
		}
		parentDir := ""
		if p := filepath.Dir(path); p != root {
			parentDir = filepath.Base(p)
		}
		entries = append(entries, sessionEntry{
			path:  path,
			id:    strings.TrimSuffix(name, ".jsonl"),
			dir:   parentDir,
			mtime: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].mtime.Equal(entries[j].mtime) {
			return entries[i].mtime.After(entries[j].mtime)
		}
		return entries[i].path < entries[j].path
	})
	return entries, nil
}

func readSessionFile(entry sessionEntry) (parsedSession, bool) {
	f, err := os.Open(entry.path)
	if err != nil {
		return parsedSession{}, false
	}
	defer f.Close()

	parsed := parsedSession{
		ID:        entry.id,
		Project:   entry.dir,
		UpdatedAt: entry.mtime,
	}
	r := bufio.NewReaderSize(f, 64*1024)
	var currentEffort string

	for {
		line, skipped, eof, err := readInterestingLine(r)
		if err != nil {
			break
		}
		if skipped {
			if eof {
				break
			}
			continue
		}
		if len(line) > 0 {
			var env jsonlEnvelope
			if json.Unmarshal(line, &env) != nil {
				parsed.UnreadLines++
			} else {
				switch env.Type {
				case "session":
					if id := strings.TrimSpace(env.ID); id != "" {
						parsed.ID = id
					}
					if cwd := strings.TrimSpace(env.CWD); cwd != "" {
						if proj := usage.ProjectDisplayName(cwd); proj != "" {
							parsed.Project = proj
						}
					}
					if t := strings.TrimSpace(env.Title); t != "" && parsed.Title == "" {
						parsed.Title = t
					}
				case "title", "title_change":
					if t := strings.TrimSpace(env.Title); t != "" {
						parsed.Title = t
					}
				case "thinking_level_change":
					currentEffort = strings.TrimSpace(env.ThinkingLevel)
				case "message":
					if len(env.Message) == 0 {
						break
					}
					var msg assistantMessage
					if json.Unmarshal(env.Message, &msg) != nil {
						parsed.UnreadLines++
						break
					}
					if !isStencilAssistantMessage(msg) || msg.Usage == nil {
						break
					}
					rec := sessionRecord{
						Time:          resolveRecordTime(msg, env.Timestamp, entry.mtime),
						Model:         normalizeModel(msg.Model),
						Effort:        currentEffort,
						ServiceTier:   strings.TrimSpace(msg.ServiceTier),
						UncachedInput: max(0, msg.Usage.Input),
						CacheRead:     max(0, msg.Usage.CacheRead),
						CacheWrite:    max(0, msg.Usage.CacheWrite),
						Output:        max(0, msg.Usage.Output),
						DurationMs:    msg.Duration,
						TTFTMs:        msg.TTFT,
					}
					if msg.Usage.Cost != nil && msg.Usage.Cost.Total > 0 && !math.IsNaN(msg.Usage.Cost.Total) && !math.IsInf(msg.Usage.Cost.Total, 0) {
						rec.LocalCostUSD = msg.Usage.Cost.Total
					}
					if rec.totalTokens() > 0 || rec.DurationMs > 0 || rec.TTFTMs > 0 {
						parsed.Records = append(parsed.Records, rec)
						if rec.Time.After(parsed.UpdatedAt) {
							parsed.UpdatedAt = rec.Time
						}
					}
				}
			}
		}
		if eof {
			break
		}
	}
	return parsed, true
}

// readInterestingLine streams a single JSONL line while skipping oversized
// lines (such as base64 images or massive tool results) without OOMing.
func readInterestingLine(r *bufio.Reader) (line []byte, skipped bool, eof bool, err error) {
	var buf []byte
	for {
		frag, rerr := r.ReadSlice('\n')
		if rerr != nil && !errors.Is(rerr, bufio.ErrBufferFull) && !errors.Is(rerr, io.EOF) {
			return nil, false, false, rerr
		}
		if !skipped {
			if len(buf)+len(frag) > jsonlLineLimit {
				skipped = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		eof = errors.Is(rerr, io.EOF)
		if skipped {
			return nil, true, eof, nil
		}
		trimmed := bytes.TrimSpace(buf)
		if len(trimmed) == 0 {
			return nil, false, eof, nil
		}
		if !lineMayBeInteresting(trimmed) {
			return nil, true, eof, nil
		}
		return trimmed, false, eof, nil
	}
}

func lineMayBeInteresting(line []byte) bool {
	head := line
	if len(head) > jsonlPrefixBytes {
		head = head[:jsonlPrefixBytes]
	}
	if bytes.Contains(head, []byte(`"session"`)) ||
		bytes.Contains(head, []byte(`"title"`)) ||
		bytes.Contains(head, []byte(`"title_change"`)) ||
		bytes.Contains(head, []byte(`"thinking_level_change"`)) {
		return true
	}
	if bytes.Contains(head, []byte(`"message"`)) {
		return bytes.Contains(line, []byte(`"assistant"`)) && bytes.Contains(line, []byte(`"stencil"`))
	}
	return false
}

func isStencilAssistantMessage(msg assistantMessage) bool {
	if !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(msg.Provider), stencilProviderName) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(msg.Model)), stencilProviderName+"/")
}

// normalizeModel strips omp's "stencil/" prefix and any leading "<vendor>/"
// prefix so model names align with Quosparr's pricing catalog and charts.
func normalizeModel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return ""
	}
	lower := strings.ToLower(m)
	if strings.HasPrefix(lower, stencilProviderName+"/") {
		m = m[len(stencilProviderName)+1:]
	}
	if slash := strings.IndexByte(m, '/'); slash > 0 && slash+1 < len(m) {
		m = m[slash+1:]
	}
	return strings.TrimSpace(m)
}

func resolveRecordTime(msg assistantMessage, envelopeTS string, fallback time.Time) time.Time {
	if msg.CompletedAt > 0 {
		return time.UnixMilli(msg.CompletedAt).UTC()
	}
	if ts := strings.TrimSpace(envelopeTS); ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UTC()
		}
	}
	if msg.Timestamp > 0 {
		return time.UnixMilli(msg.Timestamp).UTC()
	}
	return fallback
}

func buildPricedEvent(rec sessionRecord, project, sessionPath string, snap pricing.Snapshot) (usage.PricedEvent, bool) {
	uncached := rec.UncachedInput + rec.CacheWrite
	total := uncached + rec.CacheRead + rec.Output
	if total <= 0 {
		return usage.PricedEvent{}, false
	}
	model := strings.TrimSpace(rec.Model)
	if model == "" {
		model = "unknown"
	}
	var usd *decimal.Decimal
	var reason string
	promptTokens := rec.totalInput()
	if pm, found := snap.LookupVendor(model); found {
		if cost, priced := usage.VendorCost(pm, rec.UncachedInput, rec.CacheRead, rec.CacheWrite, rec.Output, promptTokens); priced {
			usd = &cost
		} else {
			reason = "missing-price-rule:" + model
		}
	} else {
		reason = "unknown-model:" + model
	}
	if usd == nil && rec.LocalCostUSD > 0 {
		if parsed, err := decimal.Parse(strconv.FormatFloat(rec.LocalCostUSD, 'f', 9, 64)); err == nil && parsed.Sign() > 0 {
			usd = &parsed
			reason = ""
		}
	}
	return usage.PricedEvent{
		Time:    rec.Time,
		Model:   model,
		Project: project,
		Session: sessionPath,
		Totals: usage.Totals{
			TotalTokens:         total,
			UncachedInputTokens: uncached,
			CachedInputTokens:   rec.CacheRead,
			OutputTokens:        rec.Output,
			Turns:               1,
		},
		USD:            usd,
		UnpricedReason: reason,
	}, true
}
