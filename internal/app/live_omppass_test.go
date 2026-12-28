package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/omppass"
	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

func ompPassTestPrefs() store.Preferences {
	p := store.DefaultPreferences()
	p.OMPPassMonitoringEnabled = true
	p.SelectedProvider = store.ProviderOMPPass
	return p
}

func ompPassTestBridge(t *testing.T, runner omppass.CommandRunner) *quotaOnlyBridge {
	t.Helper()
	src := &ompPassSource{client: omppass.Client{Binary: "/fake/omp", Runner: runner}}
	b := newQuotaOnlyBridge(store.ProviderOMPPass, src, ompPassTestPrefs(), []string{"en"})
	b.now = func() time.Time { return quotaOnlyNow }
	b.sessionsDir = filepath.Join(t.TempDir(), "sessions")
	return b
}

const ompPassUsageJSON = `{
  "generatedAt": 1795161600000,
  "reports": [{
    "provider": "stencil",
    "fetchedAt": 1795161590000,
    "limits": [
      {
        "id": "stencil:5h",
        "label": "omp pass",
        "window": {"id": "5h", "label": "5 Hour", "durationMs": 18000000, "resetsAt": 1795168800000},
        "amount": {"used": 10.5, "limit": 100, "remaining": 89.5, "usedFraction": 0.105, "remainingFraction": 0.895, "unit": "percent"},
        "status": "ok"
      },
      {
        "id": "stencil:7d",
        "label": "omp pass",
        "window": {"id": "7d", "label": "Weekly", "durationMs": 604800000, "resetsAt": 1795593600000},
        "amount": {"used": 4.2, "limit": 100, "remaining": 95.8, "usedFraction": 0.042, "remainingFraction": 0.958, "unit": "percent"},
        "status": "ok"
      }
    ],
    "resetCredits": {"availableCount": 2, "redeemableCount": 1},
    "metadata": {
      "pollAfterMs": 15000,
      "subscriptionPlan": "Max",
      "planStatus": "active",
      "email": "ada@example.com",
      "accountId": "sub_1"
    }
  }]
}`

func TestOMPPassBridgeReadsQuotaAndSessions(t *testing.T) {
	b := ompPassTestBridge(t, func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		if len(args) >= 2 && args[1] == "invalidate" {
			return []byte("ok\n"), nil, nil
		}
		return []byte(ompPassUsageJSON), nil, nil
	})
	// Provide a local session inside the active 5h and 7d windows.
	projDir := filepath.Join(b.sessionsDir, "-dev-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	msgTime := quotaOnlyNow.Add(-30 * time.Minute)
	sessionFile := filepath.Join(projDir, "sess.jsonl")
	content := `{"type":"title","v":1,"title":"Ship omp pass","source":"user"}` + "\n" +
		`{"type":"session","version":3,"id":"sess-omp","cwd":"/Users/dev/proj"}` + "\n" +
		`{"type":"message","timestamp":"` + msgTime.Format(time.RFC3339) + `","message":{"role":"assistant","provider":"stencil","model":"anthropic/claude-opus-5-6","duration":4000,"ttft":1000,"usage":{"input":1000,"output":300,"cacheRead":9000,"cacheWrite":0,"cost":{"total":1.05}}}}` + "\n"
	if err := os.WriteFile(sessionFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sessionFile, msgTime, msgTime); err != nil {
		t.Fatal(err)
	}
	d := func(s string) *decimal.Decimal { v := decimal.MustParse(s); return &v }
	snap, err := pricing.NewSnapshot([]pricing.Model{
		{ProviderID: "anthropic", ID: "claude-opus-5-6", Rate: pricing.Rate{Input: d("5"), CacheRead: d("0.5"), Output: d("25")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.pricingSnapshot = func() pricing.Snapshot { return snap }

	prefs := ompPassTestPrefs()
	prefs.ShowsCostSummary = true
	prefs.ShowsSpeedAnalysis = true
	b.setPreferences(prefs, []string{"en"})

	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	st := b.State(quotaOnlyNow)
	if st.Availability != runway.QuotaOnlyReady || st.Email != "ada@example.com" || st.Plan != "Max" {
		t.Fatalf("state = %+v", st)
	}
	if len(st.Meters) != 2 || st.Meters[0].UsedPercent != 11 || st.Meters[1].UsedPercent != 4 {
		t.Fatalf("meters = %+v", st.Meters)
	}
	if len(st.Details) != 3 || st.Details[0].Value != "Max" || st.Details[1].Value != "$1,000" || st.Details[2].Value != "2" {
		t.Fatalf("details = %+v", st.Details)
	}
	if len(st.WindowAllowances) != 2 || st.WindowAllowances[0].TotalCents != 10000 || st.WindowAllowances[0].UsedCents != 1050 ||
		st.WindowAllowances[1].TotalCents != 25000 || st.WindowAllowances[1].UsedCents != 1050 {
		t.Fatalf("windowAllowances = %+v", st.WindowAllowances)
	}
	if len(st.WindowCosts) != 2 || !st.WindowCosts[0].HasExactPercent || !st.WindowCosts[0].HighPrecisionPercent || st.WindowCosts[0].UsedPercentExact != 10.5 {
		t.Fatalf("windowCosts = %+v", st.WindowCosts)
	}
	if st.Cost == nil || st.Cost.Totals.TotalTokens != 10300 {
		t.Fatalf("cost = %+v", st.Cost)
	}
	if st.Speed == nil || st.Speed.Empty() || st.Speed.NoTTFT {
		t.Fatalf("speed = %+v", st.Speed)
	}
	if _, ok := st.SpeedSessionCache["sess-omp"]; !ok {
		t.Fatalf("speed session cache missing sess-omp: %+v", st.SpeedSessionCache)
	}
}

func TestOMPPassBridgeErrorStatesAndRateLimitBackoff(t *testing.T) {
	calls := 0
	b := ompPassTestBridge(t, func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
		calls++
		return nil, []byte("HTTP 429 rate limited"), errors.New("exit 1")
	})
	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	st := b.State(quotaOnlyNow)
	if st.Availability != runway.QuotaOnlyRateLimited {
		t.Fatalf("availability = %v, want rate limited", st.Availability)
	}
	// Automatic refresh during backoff is skipped; forced refresh runs.
	_ = b.Refresh(context.Background(), false)
	if calls != 1 {
		t.Fatalf("backoff calls = %d, want 1", calls)
	}
	_ = b.Refresh(context.Background(), true)
	if calls != 3 { // invalidate + usage
		t.Fatalf("forced calls = %d, want 3", calls)
	}
}

func TestPanelOMPPassOptInAndEmptyState(t *testing.T) {
	l := l10n.New(l10n.English)
	var got []bool
	acts := PanelActions{SetQuotaOnlyMonitoring: func(p store.Provider, on bool) {
		if p == store.ProviderOMPPass {
			got = append(got, on)
		}
	}}
	snap := quotaOnlyFixture()
	snap.OMPPass = runway.QuotaOnlyState{
		Availability: runway.QuotaOnlyReady, Email: "dev@example.com", Plan: "Max",
		Meters: []runway.Meter{
			{Title: "5-hour", WindowMinutes: runway.FiveHourMinutes, RemainingPercent: 89, UsedPercent: 11, Source: runway.SourceStandard},
			{Title: "Weekly", WindowMinutes: runway.WeeklyMinutes, RemainingPercent: 96, UsedPercent: 4, Source: runway.SourceStandard},
		},
		Details: []runway.DetailLine{{Title: "Plan", Value: "Max"}},
	}

	// While disabled, shows opt-in button.
	_, disabled := newPanel(t, func(p *store.Preferences) { p.SelectedProvider = store.ProviderOMPPass }, snap, acts)
	if !disabled.HasText(l.Text(l10n.KeyOMPPassHint)) {
		t.Fatalf("disabled omp pass missing hint; texts %q", disabled.Texts())
	}
	if err := disabled.Click(l.Text(l10n.KeyOMPPassEnable)); err != nil || len(got) != 1 || !got[0] {
		t.Fatalf("enable click %v %v", err, got)
	}

	// While enabled, renders meters, email and plan.
	_, enabled := newPanel(t, func(p *store.Preferences) {
		p.OMPPassMonitoringEnabled = true
		p.SelectedProvider = store.ProviderOMPPass
	}, snap, acts)
	for _, want := range []string{"5-hour", "Weekly", "dev@example.com", "Max"} {
		if !enabled.HasText(want) {
			t.Fatalf("%q missing; texts %q", want, enabled.Texts())
		}
	}

	// Not installed empty state shows omp install guide button.
	missingSnap := snap
	missingSnap.OMPPass = runway.QuotaOnlyState{Availability: runway.QuotaOnlyNotInstalled, LastError: l.Text(l10n.KeyOMPPassNotInstalled)}
	_, missing := newPanel(t, func(p *store.Preferences) {
		p.OMPPassMonitoringEnabled = true
		p.SelectedProvider = store.ProviderOMPPass
	}, missingSnap, acts)
	for _, want := range []string{l.Text(l10n.KeyOMPPassNotInstalled), l.Text(l10n.KeyOMPPassInstallHint), l.Text(l10n.KeyOMPPassOpenInstallGuide)} {
		if !missing.HasText(want) {
			t.Fatalf("%q missing; texts %q", want, missing.Texts())
		}
	}
}

func TestOMPPassSummaryLinesShowEstimatedAndStandardAtLowPercent(t *testing.T) {
	l := l10n.New(l10n.SimplifiedChinese)
	reset5h := quotaOnlyNow.Add(4 * time.Hour)
	reset7d := quotaOnlyNow.Add(6 * 24 * time.Hour)
	meters := []runway.Meter{
		{Title: "5小时", WindowMinutes: runway.FiveHourMinutes, RemainingPercent: 99, UsedPercent: 1, ResetsAt: reset5h, Source: runway.SourceStandard},
		{Title: "每周", WindowMinutes: runway.WeeklyMinutes, RemainingPercent: 100, UsedPercent: 0, ResetsAt: reset7d, Source: runway.SourceStandard},
	}
	costs := []runway.QuotaOnlyWindowCost{
		{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("3.34"), Priced: true, PricedTokens: 1000, UsedPercentExact: 1.69, HasExactPercent: true, HighPrecisionPercent: true},
		{Source: runway.SourceStandard, WindowMinutes: runway.WeeklyMinutes, USD: decimal.MustParse("3.34"), Priced: true, PricedTokens: 1000, UsedPercentExact: 0.67, HasExactPercent: true, HighPrecisionPercent: true},
	}
	allowances := []runway.QuotaOnlyWindowAllowance{
		{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, UsedCents: 169, TotalCents: 10000},
		{Source: runway.SourceStandard, WindowMinutes: runway.WeeklyMinutes, UsedCents: 168, TotalCents: 25000},
	}
	lines := quotaOnlySummaryLines(l, meters, costs, allowances, true)
	if len(lines) != 4 {
		t.Fatalf("lines = %+v", lines)
	}
	if lines[0].Title != "5小时" || lines[0].Value != "$3.34 / $197.63 · 估算" {
		t.Fatalf("line 0 = %+v", lines[0])
	}
	if lines[1].Title != "5小时 · 标准额度" || lines[1].Value != "$1.69 / $100.00" {
		t.Fatalf("line 1 = %+v", lines[1])
	}
	if lines[2].Title != "每周" || lines[2].Value != "$3.34 / $498.51 · 估算" {
		t.Fatalf("line 2 = %+v", lines[2])
	}
	if lines[3].Title != "每周 · 标准额度" || lines[3].Value != "$1.68 / $250.00" {
		t.Fatalf("line 3 = %+v", lines[3])
	}
}

func TestOMPPassOfficialIconsParseAndRender(t *testing.T) {
	for _, data := range [][]byte{ompPassProviderSVG, ompPassMonoProviderSVG} {
		svg, err := ui.ParseSVG(data)
		if err != nil {
			t.Fatal(err)
		}
		if w, h := svg.Size(); w <= 0 || w != h {
			t.Fatalf("omp pass icon intrinsic size is %vx%v", w, h)
		}
	}
	tt := ui.NewTester(func(c *ui.Context) {
		theme := applyTheme(c)
		ui.Row(c).Fill().Background(theme.Background).Gap(12).Padding(12).Children(func() {
			ProviderIcon(c, store.ProviderOMPPass, 48).Label("color")
			ProviderMonoIcon(c, store.ProviderOMPPass, 48).Label("mono").TextColor(theme.Text)
		})
	}, 144, 72)
	colorBox, _ := tt.Find("color")
	if coloredProviderPixels(tt.Image(), colorBox) < 50 {
		t.Fatal("omp pass color icon lost its official gradient")
	}
}
