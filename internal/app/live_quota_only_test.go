package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/copilot"
	"github.com/licoy/quosparr/internal/droid"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

var quotaOnlyNow = time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)

func quotaOnlyPrefs() store.Preferences {
	p := store.DefaultPreferences()
	p.DroidMonitoringEnabled = true
	p.CopilotMonitoringEnabled = true
	return p
}

// writeDroidLogin seals a synthetic login into dir/auth.v2.file.
func writeDroidLogin(t *testing.T, dir, email string, exp time.Time) {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	claims, _ := json.Marshal(map[string]any{"email": email, "first_name": "Ada", "iat": quotaOnlyNow.Add(-time.Hour).Unix(), "exp": exp.Unix()})
	doc, _ := json.Marshal(map[string]string{"access_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig", "refresh_token": "synthetic"})
	iv := make([]byte, 16)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCMWithNonceSize(block, 16)
	sealed := gcm.Seal(nil, iv, doc, nil)
	enc := base64.StdEncoding.EncodeToString
	text := enc(iv) + ":" + enc(sealed[len(sealed)-16:]) + ":" + enc(sealed[:len(sealed)-16])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "auth.v2.key"), []byte(enc(key)), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "auth.v2.file"), []byte(text), 0o600)
}

func droidTestBridge(t *testing.T, dir string, handler http.HandlerFunc) *quotaOnlyBridge {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	noKey := func(context.Context, string) (string, error) { return "", droid.ErrKeyUnavailable }
	src := &droidSource{store: droid.Store{Dir: dir, Key: noKey}, client: droid.Client{HTTP: srv.Client(), Origin: srv.URL}}
	b := newQuotaOnlyBridge(store.ProviderDroid, src, quotaOnlyPrefs(), []string{"en"})
	b.now = func() time.Time { return quotaOnlyNow }
	return b
}

const droidLimitsBody = `{"hasActiveSubscription":true,"extraUsageBalanceCents":1250,"limits":{
 "standard":{"fiveHour":{"usedPercent":23.4,"windowEnd":"2026-11-21T10:00:00Z"},"weekly":{"usedPercent":51,"windowEnd":"2026-11-26T00:00:00Z"}},
 "core":{"weekly":{"usedPercent":75,"windowEnd":"2026-11-25T00:00:00Z"}}}}`

func TestDroidBridgeReadsQuota(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/app/auth/me" {
			_, _ = w.Write([]byte(`{"organization":{"subscription":{"factoryTier":"pro_monthly"}}}`))
			return
		}
		_, _ = w.Write([]byte(droidLimitsBody))
	})
	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if st.Availability != runway.QuotaOnlyReady || st.Name != "Ada" || st.Email != "ada@example.com" || st.Plan != "Pro" {
		t.Fatalf("state %+v", st)
	}
	if len(st.Meters) != 2 || st.Meters[0].Title != "Standard · 5-hour" || st.Meters[0].UsedPercent != 23 ||
		st.Meters[0].Source != runway.SourceStandard || st.Meters[1].Title != "Standard · Weekly" || st.Meters[1].Source != runway.SourceStandard {
		t.Fatalf("meters %+v", st.Meters)
	}
	if !st.Meters[0].ResetsAt.Equal(time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)) ||
		!st.Meters[1].ResetsAt.Equal(time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("resets %+v", st.Meters)
	}
	if len(st.Details) != 2 || st.Details[1].Value != "$12.50" {
		t.Fatalf("details %+v", st.Details)
	}
}

func TestDroidBridgeStates(t *testing.T) {
	calls := atomic.Int32{}
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	handler := func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write([]byte(droidLimitsBody))
	}
	missing := droidTestBridge(t, filepath.Join(t.TempDir(), ".factory"), handler)
	_ = missing.Refresh(context.Background(), false)
	if st := missing.State(quotaOnlyNow); st.Availability != runway.QuotaOnlyNotInstalled {
		t.Fatalf("missing: %+v", st)
	}

	dir := filepath.Join(t.TempDir(), ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	b := droidTestBridge(t, dir, handler)
	_ = b.Refresh(context.Background(), false)
	status.Store(http.StatusTooManyRequests)
	_ = b.Refresh(context.Background(), false)
	st := b.State(quotaOnlyNow)
	if st.Availability != runway.QuotaOnlyRateLimited || len(st.Meters) == 0 {
		t.Fatalf("rate limited keeps the reading: %+v", st)
	}
	before := calls.Load()
	_ = b.Refresh(context.Background(), false)
	if calls.Load() != before {
		t.Fatal("automatic refresh ignored the backoff")
	}
	status.Store(http.StatusUnauthorized)
	_ = b.Refresh(context.Background(), true)
	if st := b.State(quotaOnlyNow); st.Availability != runway.QuotaOnlyReauthRequired || calls.Load() == before {
		t.Fatalf("manual refresh: %+v", st)
	}

	expired := filepath.Join(t.TempDir(), ".factory")
	writeDroidLogin(t, expired, "old@example.com", quotaOnlyNow.Add(-time.Minute))
	e := droidTestBridge(t, expired, handler)
	_ = e.Refresh(context.Background(), false)
	if st := e.State(quotaOnlyNow); st.Availability != runway.QuotaOnlyReauthRequired || st.Email != "old@example.com" ||
		st.LastError != l10n.New(l10n.English).Text(l10n.KeyDroidLoginExpired) {
		t.Fatalf("expired: %+v", st)
	}
}

func TestQuotaOnlyBridgeMonitoringSwitch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	var calls atomic.Int32
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(droidLimitsBody))
	})
	_ = b.Refresh(context.Background(), true)
	off := quotaOnlyPrefs()
	off.DroidMonitoringEnabled = false
	b.setPreferences(off, nil)
	if st := b.State(quotaOnlyNow); st.Availability != runway.QuotaOnlyDisabled || len(st.Meters) != 0 || st.Email != "" {
		t.Fatalf("disabled state %+v", st)
	}
	before := calls.Load()
	_ = b.Refresh(context.Background(), true)
	if calls.Load() != before {
		t.Fatal("disabled bridge read the quota")
	}
	b.setPreferences(quotaOnlyPrefs(), nil)
	if st := b.State(quotaOnlyNow); st.Availability != runway.QuotaOnlyLoading || len(st.Meters) != 0 {
		t.Fatalf("re-enabled state kept the old reading: %+v", st)
	}
}

func testQuotaOnlyPricing(t *testing.T, kimiInput string) pricing.Snapshot {
	t.Helper()
	d := func(s string) *decimal.Decimal { v := decimal.MustParse(s); return &v }
	snap, err := pricing.NewSnapshot([]pricing.Model{
		{ProviderID: "anthropic", ID: "claude-opus-5-5", Rate: pricing.Rate{Input: d("5"), Output: d("25"), CacheRead: d("0.5"), CacheWrite: d("6.25")}},
		{ProviderID: "moonshotai", ID: "kimi-k3", Rate: pricing.Rate{Input: d(kimiInput), Output: d("4")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestQuotaOnlyCostWindow(t *testing.T) {
	now := time.Date(2026, 11, 21, 8, 0, 0, 0, time.Local)
	week := 7 * 24 * time.Hour
	futureReset := now.Add(48 * time.Hour)
	pastReset := now.Add(-time.Hour)

	droidDetail := &droid.Limits{Standard: droid.Pool{Weekly: &droid.Window{UsedPercent: 51, EndsAt: futureReset}}}

	cur := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangeCurrent, droidDetail, now)
	if !cur.Start.Equal(futureReset.Add(-week)) || !cur.End.Equal(now) {
		t.Fatalf("droid current = %+v", cur)
	}
	prev := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangePrevious, droidDetail, now)
	if !prev.End.Equal(cur.Start) || !prev.Start.Equal(cur.Start.Add(-week)) {
		t.Fatalf("droid previous = %+v", prev)
	}
	today := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangeToday, droidDetail, now)
	if today != usage.Today(now, time.Local).Window {
		t.Fatalf("droid today = %+v", today)
	}
	month := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangeThisMonth, droidDetail, now)
	if month != usage.ThisMonth(now, time.Local).Window {
		t.Fatalf("droid month = %+v", month)
	}

	expiredDroid := &droid.Limits{Standard: droid.Pool{Weekly: &droid.Window{EndsAt: pastReset}}}
	for _, detail := range []any{nil, expiredDroid} {
		cur := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangeCurrent, detail, now)
		if !cur.Start.Equal(now.Add(-week)) || !cur.End.Equal(now) {
			t.Fatalf("fallback current %v = %+v", detail, cur)
		}
		prev := quotaOnlyCostWindow(store.ProviderDroid, store.CostRangePrevious, detail, now)
		if !prev.Start.Equal(now.Add(-2*week)) || !prev.End.Equal(now.Add(-week)) {
			t.Fatalf("fallback previous %v = %+v", detail, prev)
		}
	}

	// Copilot follows monthly reset when available, falling back to calendar month.
	copReset := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)
	copCur := copilotCostWindow(store.CostRangeCurrent, copReset, now)
	if !copCur.Start.Equal(copReset.AddDate(0, -1, 0)) || !copCur.End.Equal(now) {
		t.Fatalf("copilot current = %+v", copCur)
	}
	copPrev := copilotCostWindow(store.CostRangePrevious, copReset, now)
	if !copPrev.Start.Equal(copCur.Start.AddDate(0, -1, 0)) || !copPrev.End.Equal(copCur.Start) {
		t.Fatalf("copilot previous = %+v", copPrev)
	}
	if copFallback := copilotCostWindow(store.CostRangeCurrent, time.Time{}, now); copFallback != usage.ThisMonth(now, time.Local).Window {
		t.Fatalf("copilot fallback current = %+v", copFallback)
	}
}

func TestQuotaOnlyCostLines(t *testing.T) {
	zh := l10n.New(l10n.SimplifiedChinese)
	reset := quotaOnlyNow.Add(2 * time.Hour)
	standard5h := runway.Meter{Title: "Standard · 5小时", Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, UsedPercent: 25, ResetsAt: reset}
	standard5hLowInt := runway.Meter{Title: "Standard · 5小时", Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, UsedPercent: 4, ResetsAt: reset}
	standard5hMinInt := runway.Meter{Title: "Standard · 5小时", Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, UsedPercent: 5, ResetsAt: reset}
	standard5hRound3 := runway.Meter{Title: "Standard · 5小时", Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, UsedPercent: 3, ResetsAt: reset}
	standard7dZero := runway.Meter{Title: "Standard · 每周", Source: runway.SourceStandard, WindowMinutes: runway.WeeklyMinutes, UsedPercent: 0, ResetsAt: reset}
	standard30d := runway.Meter{Title: "Standard · 每月", Source: runway.SourceStandard, WindowMinutes: runway.MonthlyMinutes, UsedPercent: 50, ResetsAt: reset}
	core7d := runway.Meter{Title: "Core · 每周", Source: runway.SourceModelSpecific, WindowMinutes: runway.WeeklyMinutes, UsedPercent: 80, ResetsAt: reset}
	unstarted := runway.Meter{Title: "Standard · 未开始", Source: runway.SourceStandard, WindowMinutes: runway.WeeklyMinutes, UsedPercent: 10}

	cases := []struct {
		name   string
		meters []runway.Meter
		costs  []runway.QuotaOnlyWindowCost
		want   []runway.DetailLine
	}{
		{
			name:   "estimated total",
			meters: []runway.Meter{standard5h},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时", Value: "$12.50 / $50.00 · 估算"}},
		},
		{
			name:   "estimated total with negligible partial (<5%)",
			meters: []runway.Meter{standard5h},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true, Partial: true, PricedTokens: 9600, UnpricedTokens: 400}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时", Value: "$12.50 / $50.00 · 估算 · " + zh.Pricing("partial")}},
		},
		{
			name:   "significant partial (>=5%) suppresses misleading total",
			meters: []runway.Meter{standard5h},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true, Partial: true, PricedTokens: 9000, UnpricedTokens: 1000}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时 · " + zh.Text(l10n.KeyUsed), Value: "$12.50 · " + zh.Pricing("partial")}},
		},
		{
			name:   "partial without token counts suppresses total conservatively",
			meters: []runway.Meter{standard5h},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true, Partial: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时 · " + zh.Text(l10n.KeyUsed), Value: "$12.50 · " + zh.Pricing("partial")}},
		},
		{
			name:   "exact fractional percent avoids integer rounding error",
			meters: []runway.Meter{standard5hRound3},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true, UsedPercentExact: 2.5, HasExactPercent: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时", Value: "$12.50 / $500.00 · 估算"}},
		},
		{
			name:   "exact fractional percent below 2% suppresses extrapolation",
			meters: []runway.Meter{standard5hRound3},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true, UsedPercentExact: 1.8, HasExactPercent: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时 · " + zh.Text(l10n.KeyUsed), Value: "$12.50"}},
		},
		{
			name:   "integer percent below 5% suppresses noisy extrapolation",
			meters: []runway.Meter{standard5hLowInt},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时 · " + zh.Text(l10n.KeyUsed), Value: "$12.50"}},
		},
		{
			name:   "integer percent at 5% extrapolates",
			meters: []runway.Meter{standard5hMinInt},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true}},
			want:   []runway.DetailLine{{Title: "Standard · 5小时", Value: "$12.50 / $250.00 · 估算"}},
		},
		{
			name:   "used percent zero",
			meters: []runway.Meter{standard7dZero},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.WeeklyMinutes, USD: decimal.MustParse("3.45"), Priced: true}},
			want:   []runway.DetailLine{{Title: "Standard · 每周 · " + zh.Text(l10n.KeyUsed), Value: "$3.45"}},
		},
		{
			name:   "all unpriced never shows 0/0",
			meters: []runway.Meter{standard30d},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.MonthlyMinutes, Priced: false, Partial: true}},
			want:   []runway.DetailLine{{Title: "Standard · 每月 · " + zh.Text(l10n.KeyUsed), Value: zh.Pricing("unpriced")}},
		},
		{
			name:   "zero usage never shows 0/0",
			meters: []runway.Meter{standard30d},
			costs:  []runway.QuotaOnlyWindowCost{{Source: runway.SourceStandard, WindowMinutes: runway.MonthlyMinutes, Priced: false, Partial: false}},
			want:   []runway.DetailLine{{Title: "Standard · 每月 · " + zh.Text(l10n.KeyUsed), Value: "$0.00"}},
		},
		{
			name:   "skips droid core and unstarted windows",
			meters: []runway.Meter{standard5h, core7d, unstarted},
			costs: []runway.QuotaOnlyWindowCost{
				{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.5"), Priced: true},
				{Source: runway.SourceModelSpecific, WindowMinutes: runway.WeeklyMinutes, USD: decimal.MustParse("99"), Priced: true},
			},
			want: []runway.DetailLine{{Title: "Standard · 5小时", Value: "$12.50 / $50.00 · 估算"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := quotaOnlyCostLines(zh, tc.meters, tc.costs)
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d (%+v)", len(got), len(tc.want), got)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestDroidBridgeWindowCostsAndErrorPreservation(t *testing.T) {
	pinQuotaOnlyLocalUTC(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	sessionsDir := filepath.Join(dir, "sessions")
	projDir := filepath.Join(sessionsDir, "my-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSess := func(name, model string, input, output int64, age time.Duration) {
		p := filepath.Join(projDir, name+".settings.json")
		body := fmt.Sprintf(`{"model":%q,"tokenUsage":{"inputTokens":%d,"outputTokens":%d}}`, model, input, output)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := quotaOnlyNow.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Standard.FiveHour ends at 2026-11-21T10:00Z -> start 05:00Z (3h before quotaOnlyNow 08:00Z)
	// Standard.Weekly ends at 2026-11-26T00:00Z -> start 2026-11-19T00:00Z (~2d8h before quotaOnlyNow)
	// Standard.Monthly ends at 2026-12-10T00:00Z -> start 2026-11-10T00:00Z (~11d8h before quotaOnlyNow)
	// claude-opus-5-5: 100k*5 + 10k*25 = $0.75 each
	writeSess("in-5h", "claude-opus-5-5", 100000, 10000, 2*time.Hour)     // counted in 5h, 7d, 30d ($0.75)
	writeSess("in-7d", "claude-opus-5-5", 100000, 10000, 24*time.Hour)    // counted in 7d, 30d ($0.75)
	writeSess("in-30d", "claude-opus-5-5", 100000, 10000, 5*24*time.Hour) // counted in 30d ($0.75)
	// Core pool models (kimi-k3 + unpriced deepseek-v4.1-flash-1017) must be excluded from Standard
	// WindowCosts when limits.core is present, while still included in the total Cost summary.
	writeSess("core-kimi", "kimi-k3", 1000000, 100000, time.Hour)
	writeSess("core-ds", "deepseek-v4.1-flash-1017", 500000, 50000, time.Hour)

	limitsWithMonthly := `{"hasActiveSubscription":true,"limits":{
		"standard":{
			"fiveHour":{"usedPercent":20.5,"windowEnd":"2026-11-21T10:00:00Z"},
			"weekly":{"usedPercent":40,"windowEnd":"2026-11-26T00:00:00Z"},
			"monthly":{"usedPercent":50,"windowEnd":"2026-12-10T00:00:00Z"}
		},
		"core":{"weekly":{"usedPercent":75,"windowEnd":"2026-11-25T00:00:00Z"}}
	}}`
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(limitsWithMonthly))
	})
	b.sessionsDir = sessionsDir
	snap := testQuotaOnlyPricing(t, "1")
	b.pricingSnapshot = func() pricing.Snapshot { return snap }

	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if len(st.WindowCosts) != 3 {
		t.Fatalf("windowCosts = %+v, want 3 standard windows (no core)", st.WindowCosts)
	}
	wantByWin := map[int]struct {
		usd   string
		exact float64
	}{
		runway.FiveHourMinutes: {usd: "0.75", exact: 20.5},
		runway.WeeklyMinutes:   {usd: "1.5", exact: 40},
		runway.MonthlyMinutes:  {usd: "2.25", exact: 50},
	}
	for _, wc := range st.WindowCosts {
		want := wantByWin[wc.WindowMinutes]
		if wc.Source != runway.SourceStandard || !wc.Priced || wc.Partial || wc.USD.String() != want.usd || !wc.HasExactPercent || wc.UsedPercentExact != want.exact {
			t.Fatalf("unexpected windowCost %+v, want usd=%s exact=%v partial=false", wc, want.usd, want.exact)
		}
	}
	// Today's total Cost summary still includes Core kimi-k3 ($1.40) + Standard in-5h ($0.75) = $2.15.
	if st.Cost == nil || st.Cost.EstimatedUSD == nil || st.Cost.EstimatedUSD.String() != "2.15" {
		t.Fatalf("total Cost = %+v, want 2.15 (including Core pool)", st.Cost)
	}

	// Scan error preserves the previous WindowCosts.
	b.eventsScanner = func(context.Context, usage.Window, time.Time) ([]usage.PricedEvent, string, error) {
		return nil, "", errors.New("boom")
	}
	if err := b.RefreshLocal(context.Background()); err == nil {
		t.Fatal("expected error from failing eventsScanner")
	}
	if got := b.State(quotaOnlyNow).WindowCosts; len(got) != 3 || got[0].USD.String() != "0.75" {
		t.Fatalf("previous windowCosts lost on error: %+v", got)
	}

	// Disabling ShowsCostSummary clears WindowCosts without canceling quota state.
	p := quotaOnlyPrefs()
	p.ShowsCostSummary = false
	b.setPreferences(p, []string{"en"})
	stAfter := b.State(quotaOnlyNow)
	if len(stAfter.WindowCosts) != 0 || stAfter.Availability != runway.QuotaOnlyReady {
		t.Fatalf("state after ShowsCostSummary=false: %+v", stAfter)
	}
	if err := b.RefreshLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDroidBridgeIncludesCoreModelsWhenCorePoolAbsent(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	sessionsDir := filepath.Join(dir, "sessions")
	projDir := filepath.Join(sessionsDir, "my-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(projDir, "kimi.settings.json")
	if err := os.WriteFile(p, []byte(`{"model":"kimi-k3","tokenUsage":{"inputTokens":1000000,"outputTokens":100000}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := quotaOnlyNow.Add(-time.Hour)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}

	limitsNoCore := `{"hasActiveSubscription":true,"limits":{
		"standard":{"fiveHour":{"usedPercent":10,"windowEnd":"2026-11-21T10:00:00Z"}}
	}}`
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(limitsNoCore))
	})
	b.sessionsDir = sessionsDir
	snap := testQuotaOnlyPricing(t, "1")
	b.pricingSnapshot = func() pricing.Snapshot { return snap }

	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if len(st.WindowCosts) != 1 || !st.WindowCosts[0].Priced || st.WindowCosts[0].USD.String() != "1.4" {
		t.Fatalf("windowCosts without Core pool = %+v, want 1.4", st.WindowCosts)
	}
}

func TestCopilotBridgeLocalCostCacheAndSpeed(t *testing.T) {
	pinQuotaOnlyLocalUTC(t)
	home := t.TempDir()
	cliDir := filepath.Join(home, ".copilot")
	sessDir := filepath.Join(cliDir, "session-state", "sess-1")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "workspace.yaml"), []byte("cwd: /tmp/copilot-proj\nname: Fix cache metrics\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ev1 := `{"type":"session.usage_record","timestamp":"` + quotaOnlyNow.Add(-time.Hour).Format(time.RFC3339) + `","data":{"usage":{"model":"claude-opus-5.5","inputTokens":100000,"outputTokens":10000,"cacheReadTokens":80000,"cacheWriteTokens":0,"duration":4000,"timeToFirstTokenMs":1500,"copilotUsage":{"tokenDetails":[{"tokenType":"input","tokenCount":20000},{"tokenType":"cache_read","tokenCount":80000},{"tokenType":"output","tokenCount":10000}]}}}}`
	ev2 := `{"type":"session.usage_record","timestamp":"` + quotaOnlyNow.Add(-48*time.Hour).Format(time.RFC3339) + `","data":{"usage":{"model":"claude-opus-5.5","inputTokens":100000,"outputTokens":10000,"cacheReadTokens":50000,"cacheWriteTokens":0,"duration":5000,"timeToFirstTokenMs":2000,"copilotUsage":{"tokenDetails":[{"tokenType":"input","tokenCount":50000},{"tokenType":"cache_read","tokenCount":50000},{"tokenType":"output","tokenCount":10000}]}}}}`
	evPath := filepath.Join(sessDir, "events.jsonl")
	if err := os.WriteFile(evPath, []byte(ev1+"\n"+ev2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(evPath, quotaOnlyNow.Add(-time.Minute), quotaOnlyNow.Add(-time.Minute))

	snap := testQuotaOnlyPricing(t, "1")
	p := quotaOnlyPrefs()
	p.ShowsCostSummary = true
	p.ShowsSpeedAnalysis = true
	p.APICostSummaryRange = store.CostRangeCurrent
	b := newCopilotBridge(home, p, []string{"en"})
	b.cliDir = cliDir
	b.now = func() time.Time { return quotaOnlyNow }
	b.pricingSnapshot = func() pricing.Snapshot { return snap }
	rem := 70.0
	b.read = func(context.Context, string) ([]copilot.Auth, error) {
		return []copilot.Auth{{ID: "u1", Login: "octo", Token: "tok"}}, nil
	}
	b.fetch = func(context.Context, copilot.Auth) (copilot.Snapshot, error) {
		return copilot.Snapshot{Plan: "business", PercentRemaining: &rem, ResetsAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), UpdatedAt: quotaOnlyNow}, nil
	}

	if err := b.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if st.Cost == nil || st.Cost.EstimatedUSD == nil || st.Cost.Totals.Turns != 2 {
		t.Fatalf("copilot cost = %+v", st.Cost)
	}
	if st.Speed == nil || st.Speed.Empty() || len(st.SpeedSessionCache) != 1 {
		t.Fatalf("copilot speed = %+v, cache = %+v", st.Speed, st.SpeedSessionCache)
	}

	rt := &liveApp{
		copilotB: b,
		droidB: func() *quotaOnlyBridge {
			db := newDroidBridge(t.TempDir(), quotaOnlyPrefs(), []string{"en"})
			db.pricingSnapshot = func() pricing.Snapshot { return snap }
			return db
		}(),
	}
	var actions PanelActions
	installDetailActions(rt, &actions)
	rt.addForkPanelActions(&actions, nil)
	for _, r := range store.CostRanges() {
		sum, err := actions.QueryCost(context.Background(), store.ProviderCopilot, CostQuery{Range: r})
		if err != nil {
			t.Fatalf("copilot cost range %s: %v", r, err)
		}
		if r == store.CostRangeToday && sum.Totals.Turns != 1 {
			t.Fatalf("copilot today cost = %+v", sum)
		}
	}
	cr, err := actions.QueryCache(context.Background(), store.ProviderCopilot, CostQuery{Range: store.CostRangeToday})
	if err != nil || cr.Totals.InputTokens != 100000 || cr.Totals.CachedInputTokens != 80000 {
		t.Fatalf("copilot today cache = (%+v, %v)", cr, err)
	}
}

func TestForkPanelActionsWrapQueryCost(t *testing.T) {
	snap := testQuotaOnlyPricing(t, "1")
	db := newDroidBridge(t.TempDir(), quotaOnlyPrefs(), []string{"en"})
	db.pricingSnapshot = func() pricing.Snapshot { return snap }
	cb := newCopilotBridge(t.TempDir(), quotaOnlyPrefs(), []string{"en"})
	cb.pricingSnapshot = func() pricing.Snapshot { return snap }
	rt := &liveApp{droidB: db, copilotB: cb}

	var baseCalls []store.Provider
	actions := PanelActions{
		QueryCost: func(_ context.Context, p store.Provider, _ CostQuery) (usage.Summary, error) {
			baseCalls = append(baseCalls, p)
			return usage.Summary{Source: usage.SourceLocalSessions}, nil
		},
	}
	rt.addForkPanelActions(&actions, nil)

	if _, err := actions.QueryCost(context.Background(), store.ProviderDroid, CostQuery{Range: store.CostRangeToday}); err != nil {
		t.Fatalf("droid QueryCost = %v", err)
	}
	if _, err := actions.QueryCost(context.Background(), store.ProviderCopilot, CostQuery{Range: store.CostRangeToday}); err != nil {
		t.Fatalf("copilot QueryCost = %v", err)
	}
	sum, err := actions.QueryCost(context.Background(), store.ProviderCodex, CostQuery{Range: store.CostRangeToday})
	if err != nil || sum.Source != usage.SourceLocalSessions || len(baseCalls) != 1 || baseCalls[0] != store.ProviderCodex {
		t.Fatalf("codex QueryCost = (%+v, %v), baseCalls=%v", sum, err, baseCalls)
	}
}

func TestPanelQuotaOnlyRendersAPICostSection(t *testing.T) {
	l := l10n.New(l10n.English)
	snap := quotaOnlyFixture()
	snap.Droid.Meters[0].ResetsAt = time.Now().Add(2 * time.Hour)
	snap.Droid.Meters[0].UsedPercent = 25
	snap.Droid.Meters[1].ResetsAt = time.Now().Add(24 * time.Hour)
	snap.Droid.WindowCosts = []runway.QuotaOnlyWindowCost{
		{Source: runway.SourceStandard, WindowMinutes: runway.FiveHourMinutes, USD: decimal.MustParse("12.50"), Priced: true},
		{Source: runway.SourceModelSpecific, WindowMinutes: runway.WeeklyMinutes, USD: decimal.MustParse("99.00"), Priced: true},
	}
	a, tt := newPanel(t, func(p *store.Preferences) {
		enableQuotaOnly(p)
		p.SelectedProvider = store.ProviderDroid
		p.ShowsSpeedAnalysis = false
		p.ShowsCacheAnalysis = false
		p.ShowsCostSummary = true
	}, snap, PanelActions{})
	if !tt.HasText(l.Text(l10n.KeyApiCost)) {
		t.Fatalf("standalone API cost section should be shown for Droid: %q", tt.Texts())
	}
	wantLine := "$12.50 / $50.00 · " + l.Text(l10n.KeyQuotaOnlyEstimated)
	if !tt.HasText(wantLine) || !tt.HasText(l.Text(l10n.KeyShowDetails)) {
		t.Fatalf("window cost line or Show details missing for Droid: %q", tt.Texts())
	}
	if tt.HasText("$99.00") {
		t.Fatalf("Core window cost should not be shown: %q", tt.Texts())
	}
	if err := tt.Click(l.Text(l10n.KeyShowDetails)); err != nil {
		t.Fatal(err)
	}
	if a.panelState.detail != store.ModuleAPICost {
		t.Fatalf("detail = %q, want %q", a.panelState.detail, store.ModuleAPICost)
	}

	// Hidden when ShowsCostSummary is false.
	_, hidden := newPanel(t, func(p *store.Preferences) {
		enableQuotaOnly(p)
		p.SelectedProvider = store.ProviderDroid
		p.ShowsSpeedAnalysis = false
		p.ShowsCacheAnalysis = false
		p.ShowsCostSummary = false
	}, snap, PanelActions{})
	if hidden.HasText(wantLine) || hidden.HasText(l.Text(l10n.KeyApiCost)) || hidden.HasText(l.Text(l10n.KeyShowDetails)) {
		t.Fatalf("cost shown while disabled: %q", hidden.Texts())
	}
}

func TestQuotaOnlyBridgeCostSummaryRangeAndToggle(t *testing.T) {
	pinQuotaOnlyLocalUTC(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	sessionsDir := filepath.Join(dir, "sessions")
	projDir := filepath.Join(sessionsDir, "my-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSess := func(name string, age time.Duration) {
		p := filepath.Join(projDir, name+".settings.json")
		if err := os.WriteFile(p, []byte(`{"model":"kimi-k3","tokenUsage":{"inputTokens":1000000,"outputTokens":100000}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := quotaOnlyNow.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	writeSess("today", time.Hour)
	writeSess("this-week", 24*time.Hour)

	limitsBody := `{"hasActiveSubscription":true,"limits":{"standard":{"weekly":{"usedPercent":40,"windowEnd":"2026-11-26T00:00:00Z"}}}}`
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(limitsBody))
	})
	b.sessionsDir = sessionsDir
	snap := testQuotaOnlyPricing(t, "1")
	b.pricingSnapshot = func() pricing.Snapshot { return snap }

	p := quotaOnlyPrefs()
	p.ShowsCostSummary = true
	p.ShowsSpeedAnalysis = false
	p.APICostSummaryRange = store.CostRangeCurrent
	b.setPreferences(p, []string{"en"})

	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if st.Cost == nil || st.Cost.EstimatedUSD == nil || st.Cost.EstimatedUSD.String() != "2.8" {
		t.Fatalf("current cost = %+v, want $2.80", st.Cost)
	}

	// Switching APICostSummaryRange to Today invalidates old Cost and recomputes on RefreshLocal.
	pToday := p.Clone()
	pToday.APICostSummaryRange = store.CostRangeToday
	b.setPreferences(pToday, []string{"en"})
	if got := b.State(quotaOnlyNow).Cost; got != nil {
		t.Fatalf("changing costRange did not clear stale Cost: %+v", got)
	}
	if err := b.RefreshLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	stToday := b.State(quotaOnlyNow)
	if stToday.Cost == nil || stToday.Cost.EstimatedUSD == nil || stToday.Cost.EstimatedUSD.String() != "1.4" {
		t.Fatalf("today cost = %+v, want $1.40", stToday.Cost)
	}

	// Re-rendering on language switch keeps Cost.
	zh := pToday.Clone()
	zh.Language = store.LanguageSimplifiedChinese
	b.setPreferences(zh, nil)
	if got := b.State(quotaOnlyNow).Cost; got == nil || got.EstimatedUSD == nil || got.EstimatedUSD.String() != "1.4" {
		t.Fatalf("language switch lost Cost: %+v", got)
	}

	// Disabling ShowsCostSummary clears Cost.
	off := zh.Clone()
	off.ShowsCostSummary = false
	b.setPreferences(off, nil)
	if got := b.State(quotaOnlyNow).Cost; got != nil {
		t.Fatalf("disabling ShowsCostSummary did not clear Cost: %+v", got)
	}
}

func TestForkPanelActionsWrapQueryCache(t *testing.T) {
	droidDir := t.TempDir()
	copilotDir := t.TempDir()
	db := newDroidBridge(droidDir, quotaOnlyPrefs(), []string{"en"})
	cb := newCopilotBridge(copilotDir, quotaOnlyPrefs(), []string{"en"})
	db.cacheScanner = func(_ context.Context, _ usage.Window, _ time.Time) (cachehit.Report, error) {
		return cachehit.Report{Totals: cachehit.Totals{InputTokens: 100, CachedInputTokens: 90, Samples: 1}}, nil
	}
	cb.cacheScanner = func(_ context.Context, _ usage.Window, _ time.Time) (cachehit.Report, error) {
		return cachehit.Report{Totals: cachehit.Totals{InputTokens: 200, CachedInputTokens: 150, Samples: 1}}, nil
	}
	rt := &liveApp{droidB: db, copilotB: cb}

	var baseCalls []store.Provider
	actions := PanelActions{
		QueryCache: func(_ context.Context, p store.Provider, _ CostQuery) (cachehit.Report, error) {
			baseCalls = append(baseCalls, p)
			return cachehit.Report{Totals: cachehit.Totals{InputTokens: 50, CachedInputTokens: 25, Samples: 1}}, nil
		},
	}
	rt.addForkPanelActions(&actions, nil)

	dr, err := actions.QueryCache(context.Background(), store.ProviderDroid, CostQuery{Range: store.CostRangeToday})
	if err != nil || dr.Totals.CachedInputTokens != 90 {
		t.Fatalf("droid QueryCache = (%+v, %v)", dr, err)
	}
	cpr, err := actions.QueryCache(context.Background(), store.ProviderCopilot, CostQuery{Range: store.CostRangeToday})
	if err != nil || cpr.Totals.CachedInputTokens != 150 {
		t.Fatalf("copilot QueryCache = (%+v, %v)", cpr, err)
	}
	cr, err := actions.QueryCache(context.Background(), store.ProviderCodex, CostQuery{Range: store.CostRangeToday})
	if err != nil || cr.Totals.CachedInputTokens != 25 || len(baseCalls) != 1 || baseCalls[0] != store.ProviderCodex {
		t.Fatalf("codex QueryCache = (%+v, %v), baseCalls=%v", cr, err, baseCalls)
	}
}

func TestQuotaOnlyBridgeTodayCostFallback(t *testing.T) {
	pinQuotaOnlyLocalUTC(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	sessionsDir := filepath.Join(dir, "sessions")
	projDir := filepath.Join(sessionsDir, "my-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSess := func(name string, age time.Duration) {
		p := filepath.Join(projDir, name+".settings.json")
		if err := os.WriteFile(p, []byte(`{"model":"kimi-k3","tokenUsage":{"inputTokens":1000000,"outputTokens":100000}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := quotaOnlyNow.Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Only a session from yesterday (inside Current weekly window, outside Today).
	writeSess("yesterday", 24*time.Hour)

	limitsBody := `{"hasActiveSubscription":true,"limits":{"standard":{"weekly":{"usedPercent":40,"windowEnd":"2026-11-26T00:00:00Z"}}}}`
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(limitsBody))
	})
	b.sessionsDir = sessionsDir
	snap := testQuotaOnlyPricing(t, "1")
	b.pricingSnapshot = func() pricing.Snapshot { return snap }

	p := quotaOnlyPrefs()
	p.ShowsCostSummary = true
	p.ShowsSpeedAnalysis = false
	p.APICostSummaryRange = store.CostRangeToday
	b.setPreferences(p, []string{"en"})

	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if st.CostRange != store.CostRangeCurrent || st.Cost == nil || !st.Cost.IsDisplayableCost() || st.Cost.EstimatedUSD.String() != "1.4" {
		t.Fatalf("today empty fallback state = (range=%s, cost=%+v)", st.CostRange, st.Cost)
	}

	// forkProviderView uses CostRangeCurrent for CostSubtitle.
	l := l10n.New(l10n.English)
	viewSnap := quotaOnlyFixture()
	viewSnap.Provider = store.ProviderDroid
	viewSnap.Droid = st
	view, ok := forkProviderView(l, viewSnap, store.CostRangeToday)
	wantSub := runway.CostSubtitle(l, *st.Cost, store.CostRangeCurrent, time.Now())
	if !ok || view.DisplayedRange != store.CostRangeCurrent || view.CostSubtitle != wantSub {
		t.Fatalf("forkProviderView = (range=%s, sub=%q), want (current, %q)", view.DisplayedRange, view.CostSubtitle, wantSub)
	}

	// When ThisMonth is selected and has no fallback, CostRange stays ThisMonth (tested on empty earlier range? Use today session check next).
	pMonth := p.Clone()
	pMonth.APICostSummaryRange = store.CostRangeThisMonth
	b.setPreferences(pMonth, []string{"en"})
	if err := b.RefreshLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stMonth := b.State(quotaOnlyNow); stMonth.CostRange != store.CostRangeThisMonth {
		t.Fatalf("ThisMonth CostRange = %s, want thisMonth", stMonth.CostRange)
	}

	// Add a session today: Today does NOT fall back to Current.
	writeSess("today", time.Hour)
	b.setPreferences(p, []string{"en"})
	if err := b.RefreshLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	stToday := b.State(quotaOnlyNow)
	if stToday.CostRange != store.CostRangeToday || stToday.Cost == nil || stToday.Cost.EstimatedUSD.String() != "1.4" {
		t.Fatalf("today with data = (range=%s, cost=%+v)", stToday.CostRange, stToday.Cost)
	}
}

func TestDroidMetersIgnoresCorePool(t *testing.T) {
	lc := l10n.New(l10n.English)
	limits := droid.Limits{
		Standard:  droid.Pool{FiveHour: &droid.Window{UsedPercent: 10, EndsAt: quotaOnlyNow.Add(time.Hour)}},
		Core:      &droid.Pool{Weekly: &droid.Window{UsedPercent: 75, EndsAt: quotaOnlyNow.Add(24 * time.Hour)}},
		UpdatedAt: quotaOnlyNow,
	}
	meters := droidMeters(lc, limits)
	if len(meters) != 1 || meters[0].Source != runway.SourceStandard || meters[0].Title != "Standard · 5-hour" {
		t.Fatalf("droidMeters = %+v, want only Standard meter", meters)
	}
}

func TestQuotaOnlyBridgeSpeedScanToggleAndRefreshSection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".factory")
	writeDroidLogin(t, dir, "ada@example.com", quotaOnlyNow.Add(time.Hour))
	b := droidTestBridge(t, dir, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(droidLimitsBody))
	})
	p := quotaOnlyPrefs()
	p.ShowsCostSummary = false
	p.ShowsSpeedAnalysis = true
	b.setPreferences(p, []string{"en"})

	sampleSessions := []speed.Session{{
		ID: "s1", Title: "Droid session", ProjectName: "proj", UpdatedAt: quotaOnlyNow.Add(-time.Minute),
		Samples: []speed.Sample{{At: quotaOnlyNow.Add(-time.Minute), Model: "claude-opus-5-5", OutputTokens: 200, Decode: 4 * time.Second}},
	}}
	var scanErr error
	var scans atomic.Int32
	b.speedScanner = func(context.Context, time.Time) ([]speed.Session, error) {
		scans.Add(1)
		if scanErr != nil {
			return nil, scanErr
		}
		return sampleSessions, nil
	}

	// Refresh scans speed and sets NoTTFT for Droid.
	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	st := b.State(quotaOnlyNow)
	if st.Speed == nil || !st.Speed.NoTTFT || len(st.Speed.Groups) != 1 || st.Speed.Groups[0].OutputTokens != 200 {
		t.Fatalf("speed state = %+v", st.Speed)
	}

	// Re-rendering on language switch preserves Speed.
	zh := p.Clone()
	zh.Language = store.LanguageSimplifiedChinese
	b.setPreferences(zh, nil)
	if got := b.State(quotaOnlyNow); got.Speed == nil || len(got.Speed.Groups) != 1 {
		t.Fatalf("setPreferences lost Speed: %+v", got.Speed)
	}

	// Subsequent Refresh re-renders state without losing Speed even before rescan.
	if err := b.Refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if b.State(quotaOnlyNow).Speed == nil {
		t.Fatal("Refresh lost Speed")
	}

	// Scan error preserves previous Speed and sets SpeedError.
	scanErr = errors.New("speed read boom")
	if err := b.RefreshLocal(context.Background()); err == nil {
		t.Fatal("expected RefreshLocal speed error")
	}
	errSt := b.State(quotaOnlyNow)
	if errSt.Speed == nil || errSt.SpeedError == "" {
		t.Fatalf("error state = %+v", errSt)
	}

	// Disabling ShowsSpeedAnalysis clears Speed and SpeedError without scanning.
	off := zh.Clone()
	off.ShowsSpeedAnalysis = false
	b.setPreferences(off, nil)
	cleared := b.State(quotaOnlyNow)
	if cleared.Speed != nil || cleared.SpeedError != "" || cleared.Availability != runway.QuotaOnlyReady {
		t.Fatalf("cleared state = %+v", cleared)
	}
	before := scans.Load()
	if err := b.RefreshLocal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if scans.Load() != before {
		t.Fatalf("hidden speed was scanned: %d -> %d", before, scans.Load())
	}

	// RefreshSection(SectionSpeed) routes to RefreshQuotaOnlyLocal via runway.Service.
	scanErr = nil
	b.setPreferences(p, []string{"en"})
	svc := runway.New(runway.Options{
		Preferences: func() store.Preferences {
			pr := p.Clone()
			pr.SelectedProvider = store.ProviderDroid
			return pr
		}(),
		Droid: b,
	})
	defer svc.Close()
	before = scans.Load()
	refreshSection(svc, runway.SectionSpeed)
	waitSpeedCond(t, "droid speed section refresh", func() bool { return scans.Load() > before })
}

// pinQuotaOnlyLocalUTC makes the local calendar day of the cost windows match
// the UTC fixture times on every runner.
func pinQuotaOnlyLocalUTC(t *testing.T) {
	t.Helper()
	previous := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = previous })
}
