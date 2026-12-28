package omppass

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/licoy/quosparr/internal/speed"
)

// ScanSpeed reads the per-call model speed samples of the newest
// speed.SessionLimit omp pass sessions updated within speed.Window before now,
// newest first. Missing directories yield nil without error.
func (s SessionScanner) ScanSpeed(ctx context.Context, now time.Time) ([]speed.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-speed.Window)
	entries, err := s.listSessionFiles(ctx, cutoff)
	if err != nil {
		return nil, err
	}
	var out []speed.Session
	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(out) >= speed.SessionLimit {
			break
		}
		if entry.mtime.After(now) {
			continue
		}
		parsed, ok := readSessionFile(entry)
		if !ok {
			continue
		}
		var samples []speed.Sample
		for _, rec := range parsed.Records {
			if rec.Time.Before(cutoff) || rec.Time.After(now) {
				continue
			}
			model := strings.TrimSpace(rec.Model)
			if model == "" {
				continue
			}
			sample := speed.Sample{
				At:     rec.Time,
				Model:  model,
				Effort: rec.Effort,
				Tier:   speedTier(rec.ServiceTier),
			}
			ttft := msToDuration(rec.TTFTMs)
			if ttft > 0 && ttft <= speed.MaxTTFT {
				sample.TTFT, sample.HasTTFT = ttft, true
			}
			totalDur := msToDuration(rec.DurationMs)
			var decode time.Duration
			switch {
			case ttft > 0 && totalDur > ttft:
				decode = totalDur - ttft
			case ttft <= 0 && totalDur > 0:
				decode = totalDur
			}
			if rec.Output > 0 && decode > 0 {
				sample.OutputTokens, sample.Decode = rec.Output, decode
			}
			if sample.HasTTFT || sample.OutputTokens > 0 {
				samples = append(samples, sample)
			}
		}
		if len(samples) == 0 {
			continue
		}
		out = append(out, speed.Session{
			ID:          parsed.ID,
			Title:       parsed.Title,
			ProjectName: parsed.Project,
			UpdatedAt:   parsed.UpdatedAt,
			Samples:     samples,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func msToDuration(ms float64) time.Duration {
	if ms <= 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
		return 0
	}
	return time.Duration(math.Round(ms * float64(time.Millisecond)))
}

func speedTier(raw string) speed.Tier {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ultrafast":
		return speed.TierUltrafast
	case "fast", "priority":
		return speed.TierFast
	case "standard", "default":
		return speed.TierStandard
	default:
		return speed.TierUnknown
	}
}
