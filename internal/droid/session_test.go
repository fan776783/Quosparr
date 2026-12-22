package droid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

func testDroidPricing(t *testing.T) pricing.Snapshot {
	t.Helper()
	d := func(s string) *decimal.Decimal { v := decimal.MustParse(s); return &v }
	snap, err := pricing.NewSnapshot([]pricing.Model{
		{
			ProviderID: "anthropic",
			ID:         "claude-opus-5-5",
			Rate:       pricing.Rate{Input: d("5"), Output: d("25"), CacheRead: d("0.5"), CacheWrite: d("6.25")},
			Tiers:      []pricing.Tier{{Size: 200_000, Type: "context", Rate: pricing.Rate{Input: d("10"), Output: d("37.5")}}},
		},
		{
			ProviderID: "moonshotai",
			ID:         "kimi-k3",
			Rate:       pricing.Rate{Input: d("1"), Output: d("4"), CacheRead: d("0.2")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func writeDroidSession(t *testing.T, path string, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionScannerMissingAndCanceled(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	w := usage.Window{Start: now.Add(-24 * time.Hour), End: now}

	missing := SessionScanner{Dir: filepath.Join(t.TempDir(), "missing"), Location: time.UTC}
	sum, err := missing.ScanCost(context.Background(), w, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Source != usage.SourceUnavailable || sum.Confidence != usage.ConfidenceUnavailable || sum.Totals.TotalTokens != 0 {
		t.Fatalf("missing summary = %+v", sum)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := missing.ScanCost(ctx, w, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
}

func TestSessionScannerCountsPricingAndBoundaries(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, loc)
	end := time.Date(2026, 11, 22, 0, 0, 0, 0, loc)
	w := usage.Window{Start: start, End: end}
	dir := filepath.Join(t.TempDir(), ".factory", "sessions")
	snap := testDroidPricing(t)

	// 1. Valid priced Anthropic session using tokenUsage (not inclusiveTokenUsage),
	//    with .jsonl mtime pulling it into the window.
	//    Cost at base Rate (prompt unknown):
	//    input=300_000 * 5 + cacheRead=20_000 * 0.5 + cacheWrite=10_000 * 6.25 + output=4_000 * 25
	//    = (1_500_000 + 10_000 + 62_500 + 100_000) / 1_000_000 = 1.6725
	writeDroidSession(t, filepath.Join(dir, "proj-alpha", "s1.settings.json"), `{
		"model": "claude-opus-5-5-medium",
		"tokenUsage": {"inputTokens": 300000, "outputTokens": 4000, "cacheCreationTokens": 10000, "cacheReadTokens": 20000, "thinkingTokens": 500},
		"inclusiveTokenUsage": {"inputTokens": 9999999, "outputTokens": 9999999}
	}`, start.Add(-48*time.Hour))
	writeDroidSession(t, filepath.Join(dir, "proj-alpha", "s1.jsonl"), "{}\n", start.Add(2*time.Hour))

	// 2. custom: BYOK model must be excluded from both cost and tokens.
	writeDroidSession(t, filepath.Join(dir, "proj-alpha", "s-custom.settings.json"), `{
		"model": "custom:my-local-model",
		"tokenUsage": {"inputTokens": 5000, "outputTokens": 1000}
	}`, start.Add(3*time.Hour))

	// 3. Unknown model on next local day.
	writeDroidSession(t, filepath.Join(dir, "proj-beta", "s2.settings.json"), `{
		"model": "swe-2-medium",
		"tokenUsage": {"inputTokens": 1000, "outputTokens": 200}
	}`, start.Add(25*time.Hour))

	// 4. Missing cache_write rate when cacheCreationTokens > 0 -> unpriced.
	writeDroidSession(t, filepath.Join(dir, "proj-beta", "s3.settings.json"), `{
		"model": "kimi-k3",
		"tokenUsage": {"inputTokens": 100, "cacheCreationTokens": 50, "outputTokens": 10}
	}`, start.Add(26*time.Hour))

	// 5. Zero-token session -> excluded.
	writeDroidSession(t, filepath.Join(dir, "proj-beta", "s-zero.settings.json"), `{
		"model": "kimi-k3",
		"tokenUsage": {"inputTokens": 0, "outputTokens": 0}
	}`, start.Add(4*time.Hour))

	// 6. Outside window (End is exclusive) -> excluded.
	writeDroidSession(t, filepath.Join(dir, "proj-beta", "s-out.settings.json"), `{
		"model": "kimi-k3",
		"tokenUsage": {"inputTokens": 1000, "outputTokens": 100}
	}`, end)

	// 7. Malformed JSON -> skipped without error.
	writeDroidSession(t, filepath.Join(dir, "proj-beta", "s-bad.settings.json"), `{not-json`, start.Add(5*time.Hour))

	scanner := SessionScanner{
		Dir:             dir,
		Location:        loc,
		PricingSnapshot: func() pricing.Snapshot { return snap },
	}
	sum, err := scanner.ScanCost(context.Background(), w, end)
	if err != nil {
		t.Fatal(err)
	}

	if sum.Source != usage.SourceLocalSessions || sum.Confidence != usage.ConfidencePartiallyPriced {
		t.Fatalf("source=%s confidence=%s", sum.Source, sum.Confidence)
	}
	if sum.EstimatedUSD == nil || sum.EstimatedUSD.String() != "1.6725" {
		t.Fatalf("usd = %v, want 1.6725", sum.EstimatedUSD)
	}
	wantTotals := usage.Totals{
		UncachedInputTokens: 300_000 + 10_000 + 1_000 + 100 + 50,
		CachedInputTokens:   20_000,
		OutputTokens:        4_000 + 200 + 10,
		TotalTokens:         335_360,
		Turns:               0,
		Threads:             3,
	}
	if sum.Totals != wantTotals {
		t.Fatalf("totals = %+v, want %+v", sum.Totals, wantTotals)
	}
	if sum.UnpricedTokens != 1360 {
		t.Fatalf("unpriced = %d, want 1360", sum.UnpricedTokens)
	}
	wantWarnings := []string{"missing-price-rule:kimi-k3", "unknown-model:swe-2-medium"}
	if !slices.Equal(sum.Warnings, wantWarnings) {
		t.Fatalf("warnings = %v, want %v", sum.Warnings, wantWarnings)
	}
	if len(sum.ClientRows) != 1 || sum.ClientRows[0].Name != "Droid" {
		t.Fatalf("clients = %+v", sum.ClientRows)
	}
	if len(sum.ProjectRows) != 2 || sum.ProjectRows[0].Name != "proj-alpha" || sum.ProjectRows[1].Name != "proj-beta" {
		t.Fatalf("projects = %+v", sum.ProjectRows)
	}
	if len(sum.DailyRows) != 2 || sum.DailyRows[0].Date != "2026-11-20" || sum.DailyRows[1].Date != "2026-11-21" {
		t.Fatalf("daily = %+v", sum.DailyRows)
	}

	events, ver, err := scanner.ScanEvents(context.Background(), w, end)
	if err != nil {
		t.Fatal(err)
	}
	fromEvents := usage.SummarizePricedEvents(events, w, loc, SessionClientName, ver, end)
	if fromEvents.Totals != sum.Totals || fromEvents.EstimatedUSD.String() != sum.EstimatedUSD.String() || fromEvents.PricingVersion != sum.PricingVersion {
		t.Fatalf("ScanEvents summary mismatch: got %+v, want %+v", fromEvents, sum)
	}
}

func TestSessionScannerByModelAndCustomLastModel(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	w := usage.Window{Start: now.Add(-24 * time.Hour), End: now}
	dir := filepath.Join(t.TempDir(), ".factory", "sessions")
	snap := testDroidPricing(t)

	// Session switched from claude-opus-5-5 to custom:byok at the end:
	// claude-opus-5-5 and kimi-k3 must still be priced separately; custom:byok skipped;
	// thinkingTokens must NOT be double-counted on top of outputTokens.
	// claude-opus-5-5: 100k*5 + 10k*25 = $0.75
	// kimi-k3:         200k*1 + 50k*4  = $0.40
	// total = $1.15
	writeDroidSession(t, filepath.Join(dir, "proj-multi", "s-multi.settings.json"), `{
		"model": "custom:my-local-model",
		"tokenUsage": {
			"inputTokens": 350000,
			"outputTokens": 70000,
			"thinkingTokens": 15000,
			"byModel": {
				"claude-opus-5-5": {"inputTokens": 100000, "outputTokens": 10000, "thinkingTokens": 5000},
				"kimi-k3": {"inputTokens": 200000, "outputTokens": 50000, "thinkingTokens": 10000},
				"custom:my-local-model": {"inputTokens": 50000, "outputTokens": 10000}
			}
		}
	}`, now.Add(-time.Hour))

	// Session started on older CLI (no byModel) and resumed with byModel:
	// top-level exceeds sum(byModel) by (100k in, 10k out) -> residual priced at doc.model (kimi-k3 = $0.14).
	// byModel claude-opus-5-5 (100k in, 10k out = $0.75) -> session total = $0.89.
	writeDroidSession(t, filepath.Join(dir, "proj-multi", "s-resumed.settings.json"), `{
		"model": "kimi-k3",
		"tokenUsage": {
			"inputTokens": 200000,
			"outputTokens": 20000,
			"byModel": {
				"claude-opus-5-5": {"inputTokens": 100000, "outputTokens": 10000}
			}
		}
	}`, now.Add(-2*time.Hour))

	sum, err := (SessionScanner{
		Dir:             dir,
		Location:        time.UTC,
		PricingSnapshot: func() pricing.Snapshot { return snap },
	}).ScanCost(context.Background(), w, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.EstimatedUSD == nil || sum.EstimatedUSD.String() != "2.04" {
		t.Fatalf("usd = %v, want 2.04", sum.EstimatedUSD)
	}
	if sum.Totals.Threads != 2 {
		t.Fatalf("threads = %d, want 2", sum.Totals.Threads)
	}
	// Total tokens: (110k + 250k) + (110k + 110k) = 580k (custom 60k excluded, thinking not double-counted).
	if sum.Totals.TotalTokens != 580_000 {
		t.Fatalf("totalTokens = %d, want 580000", sum.Totals.TotalTokens)
	}
}

func TestSessionScannerPerTurnWindowingChildSubtractionAndResidual(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	win5h := usage.Window{Start: now.Add(-5 * time.Hour), End: now}
	winOld := usage.Window{Start: now.Add(-24 * time.Hour), End: now.Add(-10 * time.Hour)}
	dir := filepath.Join(t.TempDir(), ".factory", "sessions")
	snap := testDroidPricing(t)

	// Parent session has:
	// - Turn 1 at now-18h (outside 5h, inside winOld): claude-opus-5-5 inclusive (200k in, 20k out),
	//   childTokenUsage (100k in, 10k out) -> parent own = (100k in, 10k out) = $0.75.
	// - A >1 MiB message line between turns to verify streaming without buffer overflow.
	// - Turn 2 (absorbed) at now-2h (inside 5h): kimi-k3 own (100k in, 10k out) = $0.14.
	// - Unflushed final turn in settings.json: extra claude-opus-5-5 (100k in, 0 out = $0.50) at mtime now-1h.
	hugeText := strings.Repeat("x", (1<<20)+64*1024)
	parentJSONL := strings.Join([]string{
		`{"type":"session_start","id":"sess-parent","title":"Parent"}`,
		`{"type":"message","id":"t1","timestamp":"` + now.Add(-18*time.Hour-time.Minute).Format(time.RFC3339Nano) + `","message":{"role":"user"}}`,
		`{"type":"message","id":"m1","timestamp":"` + now.Add(-18*time.Hour).Format(time.RFC3339Nano) + `","message":{"role":"assistant"}}`,
		`{"type":"agent_turn_figures","turnId":"t1","figures":{"tokenUsage":{"inputTokens":200000,"outputTokens":20000,"byModel":{"claude-opus-5-5":{"inputTokens":200000,"outputTokens":20000}}},"childTokenUsage":{"inputTokens":100000,"outputTokens":10000,"byModel":{"claude-opus-5-5":{"inputTokens":100000,"outputTokens":10000}}}}}`,
		`{"type":"message","id":"t2","timestamp":"` + now.Add(-2*time.Hour-time.Minute).Format(time.RFC3339Nano) + `","message":{"role":"user","content":"` + hugeText + `"}}`,
		`{"type":"message","id":"m2","timestamp":"` + now.Add(-2*time.Hour).Format(time.RFC3339Nano) + `","message":{"role":"assistant"}}`,
		`{"type":"agent_turn_figures","turnId":"t2","absorbed":["task-completion:child-1"],"figures":{"tokenUsage":{"inputTokens":100000,"outputTokens":10000,"byModel":{"kimi-k3":{"inputTokens":100000,"outputTokens":10000}}},"childTokenUsage":{"inputTokens":0,"outputTokens":0,"byModel":{}}}}`,
	}, "\n") + "\n"

	writeDroidSession(t, filepath.Join(dir, "proj", "parent.settings.json"), `{
		"model": "claude-opus-5-5",
		"tokenUsage": {
			"inputTokens": 300000,
			"outputTokens": 20000,
			"byModel": {
				"claude-opus-5-5": {"inputTokens": 200000, "outputTokens": 10000},
				"kimi-k3": {"inputTokens": 100000, "outputTokens": 10000}
			}
		}
	}`, now.Add(-time.Hour))
	writeDroidSession(t, filepath.Join(dir, "proj", "parent.jsonl"), parentJSONL, now.Add(-time.Hour))

	// Child subagent session recorded at now-18h (its own settings + jsonl):
	// claude-opus-5-5 (100k in, 10k out) = $0.75.
	childJSONL := strings.Join([]string{
		`{"type":"message","id":"c1","timestamp":"` + now.Add(-18*time.Hour).Format(time.RFC3339Nano) + `","message":{"role":"assistant"}}`,
		`{"type":"agent_turn_figures","turnId":"c1","figures":{"tokenUsage":{"inputTokens":100000,"outputTokens":10000,"byModel":{"claude-opus-5-5":{"inputTokens":100000,"outputTokens":10000}}}}}`,
	}, "\n") + "\n"
	writeDroidSession(t, filepath.Join(dir, "proj", "child.settings.json"), `{
		"model": "claude-opus-5-5",
		"tokenUsage": {
			"inputTokens": 100000,
			"outputTokens": 10000,
			"byModel": {"claude-opus-5-5": {"inputTokens": 100000, "outputTokens": 10000}}
		}
	}`, now.Add(-18*time.Hour))
	writeDroidSession(t, filepath.Join(dir, "proj", "child.jsonl"), childJSONL, now.Add(-18*time.Hour))

	scanner := SessionScanner{
		Dir:             dir,
		Location:        time.UTC,
		PricingSnapshot: func() pricing.Snapshot { return snap },
	}

	// 1. 5h window: MUST exclude parent's 18h-old turn 1 and child session;
	//    MUST include parent's absorbed turn 2 ($0.14) + unflushed residual ($0.50) = $0.64.
	sum5h, err := scanner.ScanCost(context.Background(), win5h, now)
	if err != nil {
		t.Fatal(err)
	}
	if sum5h.EstimatedUSD == nil || sum5h.EstimatedUSD.String() != "0.64" {
		t.Fatalf("5h usd = %v, want 0.64", sum5h.EstimatedUSD)
	}
	if sum5h.Totals.TotalTokens != 210_000 {
		t.Fatalf("5h tokens = %d, want 210000", sum5h.Totals.TotalTokens)
	}

	// 2. Old window [now-24h, now-10h): MUST include parent's turn 1 own ($0.75) even though
	//    parent's mtime is now-1h (>= winOld.End), plus child session ($0.75) = $1.50 (no double-count!).
	sumOld, err := scanner.ScanCost(context.Background(), winOld, now)
	if err != nil {
		t.Fatal(err)
	}
	if sumOld.EstimatedUSD == nil || sumOld.EstimatedUSD.String() != "1.5" {
		t.Fatalf("old usd = %v, want 1.5", sumOld.EstimatedUSD)
	}
	if sumOld.Totals.TotalTokens != 220_000 {
		t.Fatalf("old tokens = %d, want 220000", sumOld.Totals.TotalTokens)
	}
}

func TestIsCoreModel(t *testing.T) {
	for _, m := range []string{"kimi-k3", "kimi-k3.1-pro", "GLM-5.3", "deepseek-v4.1-flash-1017", "minimax-m2", "qwen-3"} {
		if !IsCoreModel(m) {
			t.Errorf("IsCoreModel(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"claude-opus-5-6", "claude-fable-5.2", "gpt-6.3-astra", "gemini-4-neon", "custom:kimi-k3", ""} {
		if IsCoreModel(m) {
			t.Errorf("IsCoreModel(%q) = true, want false", m)
		}
	}
}
