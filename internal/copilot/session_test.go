package copilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/licoy/quosparr/internal/pricing"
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
			Rate:       pricing.Rate{Input: d("4"), Output: d("20"), CacheRead: d("0.2"), CacheWrite: d("5")},
		},
		{
			ProviderID: "google",
			ID:         "gemini-4-neon",
			Rate:       pricing.Rate{Input: d("3"), Output: d("15"), CacheRead: d("0.15")},
		},
		{
			ProviderID: "openai",
			ID:         "gpt-6-sol",
			Rate:       pricing.Rate{Input: d("2"), Output: d("10"), CacheRead: d("0.2"), CacheWrite: d("2.5")},
			Tiers: []pricing.Tier{
				{Type: "context", Size: 272000, Rate: pricing.Rate{Input: d("4"), Output: d("15"), CacheRead: d("0.4"), CacheWrite: d("5")}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestSessionScannerCostCacheAndSpeed(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "session-state", "s-main")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "workspace.yaml"), []byte("cwd: /work/quosparr\nname: Fix copilot metrics\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Include a huge irrelevant tool output line to verify streaming skip without buffering.
	bigLine := `{"type":"tool.execution_complete","data":{"output":"` + strings.Repeat("x", 64*1024) + `"}}`
	rec1 := `{"type":"session.usage_record","timestamp":"` + now.Add(-2*time.Hour).Format(time.RFC3339) + `","data":{"usage":{"model":"claude-opus-5.6","inputTokens":100000,"outputTokens":1000,"cacheReadTokens":80000,"cacheWriteTokens":10000,"duration":4000,"timeToFirstTokenMs":1500,"reasoningEffort":"medium","copilotUsage":{"tokenDetails":[{"tokenType":"input","tokenCount":10000},{"tokenType":"cache_read","tokenCount":80000},{"tokenType":"cache_write","tokenCount":10000},{"tokenType":"output","tokenCount":1000}]}}}}`
	// Second record uses a long-context OpenAI call (>272k) and no copilotUsage block (fallback uncached).
	rec2 := `{"type":"session.usage_record","timestamp":"` + now.Add(-time.Hour).Format(time.RFC3339) + `","data":{"usage":{"model":"gpt-6-sol","inputTokens":300000,"outputTokens":2000,"cacheReadTokens":200000,"cacheWriteTokens":0,"duration":5000,"timeToFirstTokenMs":1000}}}`
	// Third record falls outside the today window.
	recOld := `{"type":"session.usage_record","timestamp":"` + now.Add(-48*time.Hour).Format(time.RFC3339) + `","data":{"usage":{"model":"gemini-4-neon","inputTokens":50000,"outputTokens":500,"cacheReadTokens":40000,"cacheWriteTokens":0,"duration":2000,"timeToFirstTokenMs":500}}}`

	evPath := filepath.Join(sessDir, "events.jsonl")
	content := strings.Join([]string{
		`{"type":"session.start","timestamp":"` + now.Add(-3*time.Hour).Format(time.RFC3339) + `","data":{"context":{"cwd":"/work/quosparr"}}}`,
		bigLine,
		rec1,
		rec2,
		recOld,
	}, "\n") + "\n"
	if err := os.WriteFile(evPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(evPath, now.Add(-time.Minute), now.Add(-time.Minute))

	// Legacy session with only session.shutdown fallback.
	legacyDir := filepath.Join(dir, "session-state", "s-legacy")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(legacyDir, "events.jsonl")
	legacyContent := strings.Join([]string{
		`{"type":"session.model_change","timestamp":"` + now.Add(-30*time.Minute).Format(time.RFC3339) + `","data":{"newModel":"gemini-4-neon"}}`,
		`{"type":"session.shutdown","timestamp":"` + now.Add(-20*time.Minute).Format(time.RFC3339) + `","data":{"tokenDetails":{"input":{"tokenCount":10000},"cache_read":{"tokenCount":90000},"cache_write":{"tokenCount":0},"output":{"tokenCount":1000}}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(legacyPath, now.Add(-20*time.Minute), now.Add(-20*time.Minute))

	snap := testPricingSnapshot(t)
	scanner := SessionScanner{
		Dir:             dir,
		Location:        time.UTC,
		PricingSnapshot: func() pricing.Snapshot { return snap },
	}
	win := usage.Window{
		Start: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
	}

	// 1. ScanCost
	cost, err := scanner.ScanCost(context.Background(), win, now)
	if err != nil {
		t.Fatal(err)
	}
	// Expected USD:
	// rec1 (claude-opus-5-6): 10k*4 + 80k*0.2 + 10k*5 + 1k*20 = (40000+16000+50000+20000)/1e6 = 0.126
	// rec2 (gpt-6-sol >272k tier): 100k*4 + 200k*0.4 + 2k*15 = (400000+80000+30000)/1e6 = 0.51
	// legacy (gemini-4-neon): 10k*3 + 90k*0.15 + 1k*15 = (30000+13500+15000)/1e6 = 0.0585
	// Total = 0.6945
	if cost.EstimatedUSD == nil || cost.EstimatedUSD.String() != "0.6945" {
		t.Fatalf("EstimatedUSD = %v, want 0.6945 (summary=%+v)", cost.EstimatedUSD, cost)
	}
	if cost.Totals.Threads != 2 || cost.Totals.Turns != 2 || cost.Totals.CachedInputTokens != 370000 {
		t.Fatalf("Totals = %+v", cost.Totals)
	}
	if len(cost.ClientRows) != 1 || cost.ClientRows[0].Name != SessionClientName {
		t.Fatalf("ClientRows = %+v", cost.ClientRows)
	}

	// 2. ScanCache
	cache, err := scanner.ScanCache(context.Background(), win, now)
	if err != nil {
		t.Fatal(err)
	}
	// Total input in window: 100k + 300k + 100k = 500k; cached: 80k + 200k + 90k = 370k
	if cache.Totals.InputTokens != 500000 || cache.Totals.CachedInputTokens != 370000 || cache.Totals.Samples != 3 {
		t.Fatalf("cache totals = %+v", cache.Totals)
	}
	if len(cache.Models) != 3 || len(cache.Sessions) != 2 {
		t.Fatalf("cache rows models=%+v sessions=%+v", cache.Models, cache.Sessions)
	}
	if cache.Sessions[0].Name != "Fix copilot metrics" {
		t.Fatalf("session title = %q, want %q", cache.Sessions[0].Name, "Fix copilot metrics")
	}

	// 3. ScanSpeed
	speedSessions, err := scanner.ScanSpeed(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(speedSessions) != 1 || speedSessions[0].ID != "s-main" || len(speedSessions[0].Samples) != 3 {
		t.Fatalf("speedSessions = %+v", speedSessions)
	}
	first := speedSessions[0].Samples[0]
	if first.Model != "claude-opus-5.6" || !first.HasTTFT || first.TTFT != 1500*time.Millisecond || first.Decode != 2500*time.Millisecond || first.OutputTokens != 1000 || first.Effort != "medium" {
		t.Fatalf("first speed sample = %+v", first)
	}
}

func TestSessionScannerMissingDir(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	win := usage.Window{Start: now.Add(-time.Hour), End: now}
	s := SessionScanner{Dir: filepath.Join(t.TempDir(), "missing")}

	cost, err := s.ScanCost(context.Background(), win, now)
	if err != nil || cost.Totals.TotalTokens != 0 {
		t.Fatalf("missing ScanCost = (%+v, %v)", cost, err)
	}
	cache, err := s.ScanCache(context.Background(), win, now)
	if err != nil || cache.Totals.InputTokens != 0 {
		t.Fatalf("missing ScanCache = (%+v, %v)", cache, err)
	}
	sp, err := s.ScanSpeed(context.Background(), now)
	if err != nil || len(sp) != 0 {
		t.Fatalf("missing ScanSpeed = (%+v, %v)", sp, err)
	}
}
