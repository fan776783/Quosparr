package omppass

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

func testPricingSnapshot(t *testing.T) pricing.Snapshot {
	t.Helper()
	d := func(s string) *decimal.Decimal { v := decimal.MustParse(s); return &v }
	snap, err := pricing.NewSnapshot([]pricing.Model{
		{
			ProviderID: "anthropic",
			ID:         "claude-opus-5-6",
			Rate: pricing.Rate{
				Input:      d("5"),
				CacheRead:  d("0.5"),
				CacheWrite: d("6.25"),
				Output:     d("25"),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func writeTestSession(t *testing.T, root, projectDir, fileName string, lines []string, modTime time.Time) string {
	t.Helper()
	dir := filepath.Join(root, projectDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fileName)
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSessionScannerCostCacheAndSpeed(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	t1 := now.Add(-2 * time.Hour)
	t2 := now.Add(-1 * time.Hour)
	root := t.TempDir()

	writeTestSession(t, root, "-dev-alpha", "sess-1.jsonl", []string{
		`{"type":"title","v":1,"title":"Fix omp pass","source":"user"}`,
		`{"type":"session","version":3,"id":"sess-1","timestamp":"2026-12-28T09:00:00Z","cwd":"/Users/dev/alpha","title":"Initial"}`,
		`{"type":"thinking_level_change","thinkingLevel":"high"}`,
		// Stencil call priced by pricing.Snapshot
		`{"type":"message","timestamp":"` + t1.Format(time.RFC3339) + `","message":{"role":"assistant","provider":"stencil","model":"anthropic/claude-opus-5-6","serviceTier":"fast","duration":5000,"ttft":1000,"usage":{"input":1000,"output":400,"cacheRead":9000,"cacheWrite":0,"cost":{"total":0.99}}}}`,
		// Stencil call for model not in snapshot -> falls back to local cost.total
		`{"type":"message","timestamp":"` + t2.Format(time.RFC3339) + `","message":{"role":"assistant","provider":"stencil","model":"deepseek/deepseek-v4.1-flash","serviceTier":"ultrafast","duration":2000,"ttft":0,"usage":{"input":2000,"output":500,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.0125}}}}`,
		// Direct non-stencil provider must be excluded from omp pass stats
		`{"type":"message","timestamp":"` + t2.Format(time.RFC3339) + `","message":{"role":"assistant","provider":"anthropic","model":"claude-opus-5-6","duration":3000,"ttft":500,"usage":{"input":50000,"output":5000,"cacheRead":0,"cacheWrite":0,"cost":{"total":9.99}}}}`,
	}, t2)

	snap := testPricingSnapshot(t)
	scanner := SessionScanner{
		Dir:             root,
		Location:        time.UTC,
		PricingSnapshot: func() pricing.Snapshot { return snap },
	}
	win := usage.Window{Start: now.Add(-24 * time.Hour), End: now}

	// Cost scan:
	// Call 1 via snapshot: 1000*5/1e6 + 9000*0.5/1e6 + 400*25/1e6 = 0.005 + 0.0045 + 0.01 = 0.0195
	// Call 2 via fallback: 0.0125
	// Total = 0.0320
	sum, err := scanner.ScanCost(context.Background(), win, now)
	if err != nil {
		t.Fatalf("ScanCost: %v", err)
	}
	if sum.Totals.TotalTokens != 1000+9000+400+2000+500 {
		t.Fatalf("TotalTokens = %d, want 12900", sum.Totals.TotalTokens)
	}
	if sum.Totals.Turns != 2 {
		t.Fatalf("Turns = %d, want 2", sum.Totals.Turns)
	}
	if sum.EstimatedUSD == nil || sum.EstimatedUSD.String() != "0.032" {
		t.Fatalf("EstimatedUSD = %v, want 0.032", sum.EstimatedUSD)
	}

	// Cache scan:
	// Call 1: input=10000, cached=9000
	// Call 2: input=2000, cached=0
	cacheReport, err := scanner.ScanCache(context.Background(), win, now)
	if err != nil {
		t.Fatalf("ScanCache: %v", err)
	}
	if cacheReport.Totals.InputTokens != 12000 || cacheReport.Totals.CachedInputTokens != 9000 {
		t.Fatalf("cache totals = %+v", cacheReport.Totals)
	}
	if len(cacheReport.Sessions) != 1 || cacheReport.Sessions[0].Name != "Fix omp pass" {
		t.Fatalf("cache sessions = %+v", cacheReport.Sessions)
	}

	// Speed scan:
	sessions, err := scanner.ScanSpeed(context.Background(), now)
	if err != nil {
		t.Fatalf("ScanSpeed: %v", err)
	}
	if len(sessions) != 1 || sessions[0].Title != "Fix omp pass" || sessions[0].ProjectName != "alpha" {
		t.Fatalf("speed sessions = %+v", sessions)
	}
	if len(sessions[0].Samples) != 2 {
		t.Fatalf("samples = %+v", sessions[0].Samples)
	}
	s0 := sessions[0].Samples[0]
	if s0.Model != "claude-opus-5-6" || s0.Effort != "high" || s0.Tier != speed.TierFast || !s0.HasTTFT || s0.TTFT != time.Second || s0.Decode != 4*time.Second || s0.OutputTokens != 400 {
		t.Fatalf("sample 0 = %+v", s0)
	}
	s1 := sessions[0].Samples[1]
	if s1.Model != "deepseek-v4.1-flash" || s1.Tier != speed.TierUltrafast || s1.HasTTFT || s1.Decode != 2*time.Second || s1.OutputTokens != 500 {
		t.Fatalf("sample 1 = %+v", s1)
	}
}

func TestSessionScannerMissingDirAndInvalidWindow(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	scanner := SessionScanner{Dir: filepath.Join(t.TempDir(), "missing")}

	if _, err := scanner.ScanCost(context.Background(), usage.Window{Start: now.Add(-time.Hour), End: now}, now); err != nil {
		t.Fatalf("ScanCost missing dir: %v", err)
	}
	if sessions, err := scanner.ScanSpeed(context.Background(), now); err != nil || len(sessions) != 0 {
		t.Fatalf("ScanSpeed missing dir = %v, %v", sessions, err)
	}
	if _, err := scanner.ScanCache(context.Background(), usage.Window{Start: now, End: now}, now); err == nil {
		t.Fatal("ScanCache invalid window expected error")
	}
}
