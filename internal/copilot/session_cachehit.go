package copilot

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/usage"
)

var errSessionCacheWindow = errors.New("copilot: invalid cache-hit window")

// ScanCache summarizes the cache reads of Copilot CLI model calls inside
// [window.Start, window.End). Missing directories yield an empty Report
// without error.
func (s SessionScanner) ScanCache(ctx context.Context, window usage.Window, now time.Time) (cachehit.Report, error) {
	if !window.End.After(window.Start) {
		return cachehit.Report{}, errSessionCacheWindow
	}
	if err := ctx.Err(); err != nil {
		return cachehit.Report{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	report := cachehit.Report{Start: window.Start, End: window.End, CalculatedAt: now}
	entries, err := s.listSessionFiles(ctx, window.Start)
	if err != nil {
		return cachehit.Report{}, err
	}
	models := map[string]cachehit.Totals{}
	sessions := map[string]cachehit.Totals{}
	names := map[string]string{}

	for _, entry := range entries {
		if ctx.Err() != nil {
			return cachehit.Report{}, ctx.Err()
		}
		parsed, ok := readSessionEvents(entry)
		if !ok {
			report.UnreadLines++
			continue
		}
		report.UnreadLines += parsed.UnreadLines
		for _, rec := range parsed.Records {
			if rec.Time.Before(window.Start) || !rec.Time.Before(window.End) {
				continue
			}
			input := rec.totalInput()
			if input <= 0 {
				continue
			}
			model := strings.TrimSpace(rec.Model)
			if model == "" {
				model = "unknown"
			}
			mt, ct := models[model], sessions[parsed.ID]
			for _, t := range []*cachehit.Totals{&report.Totals, &mt, &ct} {
				if err := t.AddSample(input, rec.CacheRead); err != nil {
					return cachehit.Report{}, err
				}
			}
			models[model], sessions[parsed.ID] = mt, ct
			if parsed.Title != "" {
				names[parsed.ID] = parsed.Title
			}
		}
	}

	report.Models = sessionCacheRows(models, nil)
	report.Sessions = sessionCacheRows(sessions, names)
	return report, nil
}

func sessionCacheRows(values map[string]cachehit.Totals, names map[string]string) []cachehit.Row {
	rows := make([]cachehit.Row, 0, len(values))
	for id, totals := range values {
		name := id
		if names[id] != "" {
			name = names[id]
		}
		rows = append(rows, cachehit.Row{ID: id, Name: name, Totals: totals})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Totals.InputTokens != rows[j].Totals.InputTokens {
			return rows[i].Totals.InputTokens > rows[j].Totals.InputTokens
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}
