package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/droid"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/omppass"
	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
)

// quotaOnlyBackoff spaces automatic reads after the service rate limited one.
const quotaOnlyBackoff = 5 * time.Minute

// quotaOnlySource is the provider half of a quota-only bridge. fetch keeps
// the last reading and returns a renderer of it that no later fetch changes;
// the bridge serializes fetch and never holds its state lock across it.
type quotaOnlySource interface {
	fetch(ctx context.Context, force bool, now time.Time) (quotaOnlyRender, error)
	// costDetail returns the last quota detail snapshot used to derive weekly
	// cost cycles; never runs alongside fetch.
	costDetail() any
	// reset forgets the last reading; it never runs alongside fetch.
	reset()
}

// quotaOnlyRender builds the state of a reading in a language.
type quotaOnlyRender func(lc l10n.Localizer) runway.QuotaOnlyState

type quotaOnlyCostCache struct {
	valid              bool
	fingerprint        string
	windowKey          string
	pricingVersion     string
	windowCosts        []runway.QuotaOnlyWindowCost
	costSummary        *usage.Summary
	effectiveCostRange store.CostRange
}

type quotaOnlyWindowTarget struct {
	source               runway.MeterSource
	windowMinutes        int
	start                time.Time
	usedPercentExact     float64
	hasExactPercent      bool
	highPrecisionPercent bool
}

// quotaOnlyBridge adapts Droid to runway.QuotaOnlyProvider. It reads nothing
// while monitoring is off, and drops its reading when monitoring is turned off.
type quotaOnlyBridge struct {
	provider        store.Provider
	src             quotaOnlySource
	sessionsDir     string
	pricingSnapshot func() pricing.Snapshot
	eventsScanner   func(ctx context.Context, w usage.Window, now time.Time) ([]usage.PricedEvent, string, error)
	speedScanner    func(ctx context.Context, now time.Time) ([]speed.Session, error)
	cacheScanner    func(ctx context.Context, w usage.Window, now time.Time) (cachehit.Report, error)
	enabled         bool
	showsCost       bool
	costRange       store.CostRange
	showsSpeed      bool
	gen             uint64
	pricingGen      uint64
	speedGen        uint64
	// resetSrc asks the next refresh to forget the source's reading; only a
	// refresh, which holds refreshMu, touches the source.
	resetSrc           bool
	now                func() time.Time
	refreshMu          sync.Mutex
	costMu             sync.Mutex
	speedMu            sync.Mutex
	mu                 sync.Mutex
	lc                 l10n.Localizer
	state              runway.QuotaOnlyState
	render             quotaOnlyRender
	detail             any
	costs              []runway.QuotaOnlyWindowCost
	cost               *usage.Summary
	effectiveCostRange store.CostRange
	costCache          quotaOnlyCostCache
	speed              *speed.Report
	speedErr           string
	speedCache         map[string]cachehit.Totals
	refreshes          int
	retryAt            time.Time
	onChange           func()
}

func newQuotaOnlyBridge(provider store.Provider, src quotaOnlySource, prefs store.Preferences, langs []string) *quotaOnlyBridge {
	b := &quotaOnlyBridge{provider: provider, src: src, now: time.Now}
	b.setPreferences(prefs, langs)
	return b
}

func newDroidBridge(home string, prefs store.Preferences, langs []string) *quotaOnlyBridge {
	b := newQuotaOnlyBridge(store.ProviderDroid, &droidSource{store: droid.NewStore(home)}, prefs, langs)
	b.sessionsDir = filepath.Join(home, ".factory", "sessions")
	return b
}

func newOMPPassBridge(home string, prefs store.Preferences, langs []string) *quotaOnlyBridge {
	b := newQuotaOnlyBridge(store.ProviderOMPPass, &ompPassSource{client: omppass.NewClient(home)}, prefs, langs)
	b.sessionsDir = omppass.SessionsDir(home)
	return b
}

func (b *quotaOnlyBridge) sessionClientName() string {
	if b.provider == store.ProviderOMPPass {
		return omppass.SessionClientName
	}
	return droid.SessionClientName
}

func (b *quotaOnlyBridge) State(time.Time) runway.QuotaOnlyState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return runway.QuotaOnlyState{Availability: runway.QuotaOnlyDisabled}
	}
	st := b.state
	st.Refreshing = b.refreshes > 0
	return st
}

// Refresh rereads the login and the quota, publishes the quota immediately,
// and then scans local session cost when enabled. After a rate limited read
// only a manual refresh reads the quota again before the backoff ends.
func (b *quotaOnlyBridge) Refresh(ctx context.Context, force bool) error {
	b.mu.Lock()
	wait := !b.enabled || !force && b.now().Before(b.retryAt)
	b.mu.Unlock()
	if wait {
		return nil
	}
	b.changeRefreshing(1)
	defer b.changeRefreshing(-1)
	b.refreshMu.Lock()
	if err := ctx.Err(); err != nil {
		b.refreshMu.Unlock()
		return err
	}
	b.mu.Lock()
	gen, enabled, reset := b.gen, b.enabled, b.resetSrc
	b.resetSrc = false
	b.mu.Unlock()
	if reset {
		b.src.reset()
	}
	if !enabled {
		b.refreshMu.Unlock()
		return nil
	}
	render, err := b.src.fetch(ctx, force, b.now())
	detail := b.src.costDetail()
	b.refreshMu.Unlock()

	b.mu.Lock()
	if gen != b.gen {
		// Monitoring was turned off meanwhile: drop the reading.
		b.mu.Unlock()
		return nil
	}
	if errors.Is(err, droid.ErrRateLimited) || errors.Is(err, omppass.ErrRateLimited) {
		b.retryAt = b.now().Add(quotaOnlyBackoff)
	} else if err == nil {
		b.retryAt = time.Time{}
	}
	b.render = render
	b.detail = detail
	st := render(b.lc)
	if b.showsCost && len(b.costs) > 0 {
		st.WindowCosts = append([]runway.QuotaOnlyWindowCost(nil), b.costs...)
	}
	if b.showsCost {
		st.Cost = b.cost
		st.CostRange = b.effectiveCostRange
	}
	if b.showsSpeed {
		st.Speed = b.speed
		st.SpeedError = b.speedErr
		st.SpeedSessionCache = b.speedCache
	}
	b.state = st
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	_ = b.scanCost(ctx, false)
	_ = b.scanSpeed(ctx)
	return ctx.Err()
}

// RefreshLocal rescans local session cost and speed without touching the quota API.
func (b *quotaOnlyBridge) RefreshLocal(ctx context.Context) error {
	b.mu.Lock()
	enabled := b.enabled && (b.showsCost || b.showsSpeed)
	b.mu.Unlock()
	if !enabled {
		return nil
	}
	b.changeRefreshing(1)
	defer b.changeRefreshing(-1)
	if err := ctx.Err(); err != nil {
		return err
	}
	costErr := b.scanCost(ctx, true)
	speedErr := b.scanSpeed(ctx)
	return errors.Join(costErr, speedErr)
}

func (b *quotaOnlyBridge) scanSpeed(ctx context.Context) error {
	b.speedMu.Lock()
	defer b.speedMu.Unlock()

	b.mu.Lock()
	if !b.enabled || !b.showsSpeed {
		b.mu.Unlock()
		return nil
	}
	gen := b.gen
	speedGen := b.speedGen
	b.mu.Unlock()

	now := b.now()
	sessions, err := b.scanSpeedSessions(ctx, now)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.mu.Lock()
		if gen != b.gen || speedGen != b.speedGen || !b.enabled || !b.showsSpeed || ctx.Err() != nil {
			b.mu.Unlock()
			return ctx.Err()
		}
		b.speedErr = err.Error()
		b.state.SpeedError = b.speedErr
		fn := b.onChange
		b.mu.Unlock()
		if fn != nil {
			fn()
		}
		return err
	}

	report := speed.Build(sessions, now)
	if b.provider == store.ProviderDroid {
		report.NoTTFT = true
	}

	var speedCache map[string]cachehit.Totals
	cacheWindow := usage.Window{Start: now.Add(-speed.Window), End: now.Add(time.Nanosecond)}
	if cacheReport, cerr := b.scanSpeedCache(ctx, cacheWindow, now); cerr == nil && len(report.Sessions) > 0 {
		wanted := make(map[string]struct{}, len(report.Sessions))
		for _, s := range report.Sessions {
			wanted[s.ID] = struct{}{}
		}
		for _, row := range cacheReport.Sessions {
			if _, ok := wanted[row.ID]; ok {
				if speedCache == nil {
					speedCache = make(map[string]cachehit.Totals, len(wanted))
				}
				speedCache[row.ID] = row.Totals
			}
		}
	}

	b.mu.Lock()
	if gen != b.gen || speedGen != b.speedGen || !b.enabled || !b.showsSpeed || ctx.Err() != nil {
		b.mu.Unlock()
		return ctx.Err()
	}
	b.speed = &report
	b.speedErr = ""
	b.speedCache = speedCache
	b.state.Speed = b.speed
	b.state.SpeedError = ""
	b.state.SpeedSessionCache = b.speedCache
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (b *quotaOnlyBridge) scanSpeedCache(ctx context.Context, w usage.Window, now time.Time) (cachehit.Report, error) {
	if b.cacheScanner != nil {
		return b.cacheScanner(ctx, w, now)
	}
	if b.provider == store.ProviderOMPPass {
		return (omppass.SessionScanner{Dir: b.sessionsDir}).ScanCache(ctx, w, now)
	}
	return (droid.SessionScanner{Dir: b.sessionsDir}).ScanCache(ctx, w, now)
}

func (b *quotaOnlyBridge) scanSpeedSessions(ctx context.Context, now time.Time) ([]speed.Session, error) {
	if b.speedScanner != nil {
		return b.speedScanner(ctx, now)
	}
	if b.provider == store.ProviderOMPPass {
		return (omppass.SessionScanner{Dir: b.sessionsDir}).ScanSpeed(ctx, now)
	}
	return (droid.SessionScanner{Dir: b.sessionsDir}).ScanSpeed(ctx, now)
}

func (b *quotaOnlyBridge) scanCost(ctx context.Context, force bool) error {
	b.costMu.Lock()
	defer b.costMu.Unlock()

	b.mu.Lock()
	if !b.enabled || !b.showsCost {
		b.mu.Unlock()
		return nil
	}
	gen := b.gen
	priceGen := b.pricingGen
	meters := append([]runway.Meter(nil), b.state.Meters...)
	detail := b.detail
	costRange := b.costRange
	if !costRange.Valid() {
		costRange = store.CostRangeCurrent
	}
	snapFn := b.pricingSnapshot
	cache := b.costCache
	b.mu.Unlock()

	now := b.now()
	targets, earliest, hasTargets := quotaOnlyWindowTargets(b.provider, meters, detail, now)
	costWindow := quotaOnlyCostWindow(b.provider, costRange, detail, now)
	hasCostWin := costWindow.End.After(costWindow.Start)
	var fallbackWindow usage.Window
	fallbackCurrent := false
	if costRange == store.CostRangeToday {
		fallbackWindow = quotaOnlyCostWindow(b.provider, store.CostRangeCurrent, detail, now)
		fallbackCurrent = fallbackWindow.End.After(fallbackWindow.Start)
	}
	if !hasTargets && !hasCostWin && !fallbackCurrent {
		b.mu.Lock()
		if gen == b.gen && priceGen == b.pricingGen && b.enabled && b.showsCost && ctx.Err() == nil && (len(b.costs) > 0 || b.cost != nil || b.effectiveCostRange != "") {
			b.costs = nil
			b.cost = nil
			b.effectiveCostRange = ""
			b.state.WindowCosts = nil
			b.state.Cost = nil
			b.state.CostRange = ""
			fn := b.onChange
			b.mu.Unlock()
			if fn != nil {
				fn()
			}
		} else {
			b.mu.Unlock()
		}
		return nil
	}

	var scanWindow usage.Window
	extendScan := func(w usage.Window) {
		if !w.End.After(w.Start) {
			return
		}
		if scanWindow.Start.IsZero() && scanWindow.End.IsZero() {
			scanWindow = w
			return
		}
		if w.Start.Before(scanWindow.Start) {
			scanWindow.Start = w.Start
		}
		if w.End.After(scanWindow.End) {
			scanWindow.End = w.End
		}
	}
	if hasTargets {
		extendScan(usage.Window{Start: earliest, End: now})
	}
	if hasCostWin {
		extendScan(costWindow)
	}
	if fallbackCurrent {
		extendScan(fallbackWindow)
	}

	var snap pricing.Snapshot
	if snapFn != nil {
		snap = snapFn()
	}
	priceVer := usage.VendorPricingVersion("", snap)
	fp := b.costFingerprint()
	winKey := quotaOnlyWindowTargetKey(targets) + "#" + quotaOnlyCostWindowKey(costRange, costWindow, hasCostWin) + "#" + quotaOnlyCostWindowKey(store.CostRangeCurrent, fallbackWindow, fallbackCurrent)
	if !force && fp != "" && cache.valid && cache.fingerprint == fp && cache.windowKey == winKey && cache.pricingVersion == priceVer {
		reused := append([]runway.QuotaOnlyWindowCost(nil), cache.windowCosts...)
		var reusedCost *usage.Summary
		if cache.costSummary != nil {
			cp := *cache.costSummary
			reusedCost = &cp
		}
		reusedRange := cache.effectiveCostRange
		b.mu.Lock()
		if gen == b.gen && priceGen == b.pricingGen && b.enabled && b.showsCost && ctx.Err() == nil && b.effectiveCostRangeLocked() == costRange {
			b.costs = reused
			b.cost = reusedCost
			b.effectiveCostRange = reusedRange
			b.state.WindowCosts = append([]runway.QuotaOnlyWindowCost(nil), reused...)
			b.state.Cost = reusedCost
			b.state.CostRange = reusedRange
			fn := b.onChange
			b.mu.Unlock()
			if fn != nil {
				fn()
			}
		} else {
			b.mu.Unlock()
		}
		return nil
	}

	events, ver, err := b.scanCostEvents(ctx, scanWindow, now, snapFn)
	if err != nil {
		return err
	}
	var costs []runway.QuotaOnlyWindowCost
	if hasTargets {
		costs = summarizeWindowCosts(b.provider, detail, targets, events, now)
	}
	var costSummary *usage.Summary
	effectiveRange := costRange
	clientName := b.sessionClientName()
	if hasCostWin {
		s := usage.SummarizePricedEvents(events, costWindow, time.Local, clientName, ver, now)
		costSummary = &s
	}
	if costRange == store.CostRangeToday && (costSummary == nil || !costSummary.IsDisplayableCost()) && fallbackCurrent {
		fs := usage.SummarizePricedEvents(events, fallbackWindow, time.Local, clientName, ver, now)
		if fs.IsDisplayableCost() {
			costSummary = &fs
			effectiveRange = store.CostRangeCurrent
		}
	}
	b.mu.Lock()
	if gen != b.gen || priceGen != b.pricingGen || !b.enabled || !b.showsCost || ctx.Err() != nil || b.effectiveCostRangeLocked() != costRange {
		b.mu.Unlock()
		return ctx.Err()
	}
	if snapFn != nil && usage.VendorPricingVersion("", snapFn()) != priceVer {
		b.mu.Unlock()
		return context.Canceled
	}
	b.costs = costs
	b.cost = costSummary
	b.effectiveCostRange = effectiveRange
	b.state.WindowCosts = append([]runway.QuotaOnlyWindowCost(nil), costs...)
	b.state.Cost = costSummary
	b.state.CostRange = effectiveRange
	if fp != "" {
		var cachedCost *usage.Summary
		if costSummary != nil {
			cp := *costSummary
			cachedCost = &cp
		}
		b.costCache = quotaOnlyCostCache{
			valid:              true,
			fingerprint:        fp,
			windowKey:          winKey,
			pricingVersion:     priceVer,
			windowCosts:        append([]runway.QuotaOnlyWindowCost(nil), costs...),
			costSummary:        cachedCost,
			effectiveCostRange: effectiveRange,
		}
	}
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (b *quotaOnlyBridge) effectiveCostRangeLocked() store.CostRange {
	if b.costRange.Valid() {
		return b.costRange
	}
	return store.CostRangeCurrent
}

func quotaOnlyCostWindowKey(r store.CostRange, w usage.Window, ok bool) string {
	if !ok {
		return string(r) + ":invalid"
	}
	return fmt.Sprintf("%s:%d:%d", r, w.Start.UnixNano(), w.End.UnixNano())
}

func quotaOnlyWindowTargets(provider store.Provider, meters []runway.Meter, detail any, now time.Time) (targets []quotaOnlyWindowTarget, earliest time.Time, ok bool) {
	var droidLimits *droid.Limits
	var ompPassLimits *omppass.Limits
	switch provider {
	case store.ProviderDroid:
		droidLimits, _ = detail.(*droid.Limits)
	case store.ProviderOMPPass:
		ompPassLimits, _ = detail.(*omppass.Limits)
	}
	for _, m := range meters {
		if m.Source != runway.SourceStandard || m.WindowMinutes <= 0 || !m.HasReset() {
			continue
		}
		start := m.ResetsAt.Add(-time.Duration(m.WindowMinutes) * time.Minute)
		target := quotaOnlyWindowTarget{
			source:        m.Source,
			windowMinutes: m.WindowMinutes,
			start:         start,
		}
		if droidLimits != nil {
			if w := droidStandardWindow(droidLimits.Standard, m.WindowMinutes); w != nil {
				target.usedPercentExact = w.UsedPercent
				target.hasExactPercent = true
			}
		} else if ompPassLimits != nil {
			if w := ompPassStandardWindow(*ompPassLimits, m.WindowMinutes); w != nil {
				target.usedPercentExact = w.UsedPercent
				target.hasExactPercent = true
				target.highPrecisionPercent = true
			}
		}
		targets = append(targets, target)
		if start.Before(now) && (earliest.IsZero() || start.Before(earliest)) {
			earliest = start
		}
	}
	if len(targets) == 0 || earliest.IsZero() || !now.After(earliest) {
		return nil, time.Time{}, false
	}
	return targets, earliest, true
}

func ompPassStandardWindow(l omppass.Limits, windowMinutes int) *omppass.Window {
	switch windowMinutes {
	case runway.FiveHourMinutes:
		return l.FiveHour
	case runway.WeeklyMinutes:
		return l.Weekly
	case runway.MonthlyMinutes:
		return l.Monthly
	}
	return nil
}

func droidStandardWindow(p droid.Pool, windowMinutes int) *droid.Window {
	switch windowMinutes {
	case runway.FiveHourMinutes:
		return p.FiveHour
	case runway.WeeklyMinutes:
		return p.Weekly
	case runway.MonthlyMinutes:
		return p.Monthly
	}
	return nil
}

func quotaOnlyWindowTargetKey(targets []quotaOnlyWindowTarget) string {
	var b strings.Builder
	for i, t := range targets {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(strconv.Itoa(int(t.source)))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(t.windowMinutes))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(t.start.UnixNano(), 10))
		if t.hasExactPercent {
			b.WriteByte(':')
			b.WriteString(strconv.FormatFloat(t.usedPercentExact, 'f', 6, 64))
		}
	}
	return b.String()
}

func summarizeWindowCosts(provider store.Provider, detail any, targets []quotaOnlyWindowTarget, events []usage.PricedEvent, now time.Time) []runway.QuotaOnlyWindowCost {
	excludeDroidCore := false
	if provider == store.ProviderDroid {
		if limits, ok := detail.(*droid.Limits); ok && limits != nil && limits.Core != nil {
			excludeDroidCore = true
		}
	}
	out := make([]runway.QuotaOnlyWindowCost, len(targets))
	for i, t := range targets {
		wc := runway.QuotaOnlyWindowCost{
			Source:               t.source,
			WindowMinutes:        t.windowMinutes,
			UsedPercentExact:     t.usedPercentExact,
			HasExactPercent:      t.hasExactPercent,
			HighPrecisionPercent: t.highPrecisionPercent,
		}
		if now.After(t.start) {
			for _, ev := range events {
				if ev.Totals.TotalTokens <= 0 || ev.Time.Before(t.start) || !ev.Time.Before(now) {
					continue
				}
				if excludeDroidCore && t.source == runway.SourceStandard && droid.IsCoreModel(ev.Model) {
					continue
				}
				if ev.USD != nil {
					wc.USD = wc.USD.Add(*ev.USD)
					wc.Priced = true
					wc.PricedTokens += ev.Totals.TotalTokens
				} else {
					wc.Partial = true
					wc.UnpricedTokens += ev.Totals.TotalTokens
				}
			}
		}
		out[i] = wc
	}
	return out
}

func (b *quotaOnlyBridge) costFingerprint() string { return "" }

func (b *quotaOnlyBridge) scanCostEvents(ctx context.Context, w usage.Window, now time.Time, snapFn func() pricing.Snapshot) ([]usage.PricedEvent, string, error) {
	if b.eventsScanner != nil {
		return b.eventsScanner(ctx, w, now)
	}
	if snapFn == nil {
		snapFn = b.pricingSnapshot
	}
	if b.provider == store.ProviderOMPPass {
		return (omppass.SessionScanner{
			Dir:             b.sessionsDir,
			Location:        time.Local,
			PricingSnapshot: snapFn,
		}).ScanEvents(ctx, w, now)
	}
	return (droid.SessionScanner{
		Dir:             b.sessionsDir,
		Location:        time.Local,
		PricingSnapshot: snapFn,
	}).ScanEvents(ctx, w, now)
}

func (b *quotaOnlyBridge) scanCostWindow(ctx context.Context, w usage.Window, now time.Time, snapFn func() pricing.Snapshot) (usage.Summary, error) {
	if snapFn == nil {
		snapFn = b.pricingSnapshot
	}
	if b.eventsScanner != nil {
		events, ver, err := b.eventsScanner(ctx, w, now)
		if err != nil {
			return usage.Summary{}, err
		}
		return usage.SummarizePricedEvents(events, w, time.Local, b.sessionClientName(), ver, now), nil
	}
	if b.provider == store.ProviderOMPPass {
		return (omppass.SessionScanner{
			Dir:             b.sessionsDir,
			Location:        time.Local,
			PricingSnapshot: snapFn,
		}).ScanCost(ctx, w, now)
	}
	return (droid.SessionScanner{
		Dir:             b.sessionsDir,
		Location:        time.Local,
		PricingSnapshot: snapFn,
	}).ScanCost(ctx, w, now)
}

func (b *quotaOnlyBridge) costDetail() any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.detail
}

func (b *quotaOnlyBridge) invalidateCost() {
	b.mu.Lock()
	b.pricingGen++
	b.costs = nil
	b.cost = nil
	b.effectiveCostRange = ""
	b.costCache = quotaOnlyCostCache{}
	b.state.WindowCosts = nil
	b.state.Cost = nil
	b.state.CostRange = ""
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// quotaOnlyCostWindow resolves the cost window for Droid: Today and ThisMonth
// follow the local calendar; Current and Previous use the active weekly quota
// reset (Standard.Weekly) when it is still in the future, falling back to the
// trailing 7-day / prior 7-day window.
func quotaOnlyCostWindow(provider store.Provider, r store.CostRange, detail any, now time.Time) usage.Window {
	switch r {
	case store.CostRangeToday:
		return usage.Today(now, time.Local).Window
	case store.CostRangeThisMonth:
		return usage.ThisMonth(now, time.Local).Window
	}
	var resetAt time.Time
	switch provider {
	case store.ProviderDroid:
		if limits, ok := detail.(*droid.Limits); ok && limits != nil && limits.Standard.Weekly != nil {
			resetAt = limits.Standard.Weekly.EndsAt
		}
	case store.ProviderOMPPass:
		if limits, ok := detail.(*omppass.Limits); ok && limits != nil && limits.Weekly != nil {
			resetAt = limits.Weekly.EndsAt
		}
	}
	if !resetAt.IsZero() && resetAt.After(now) {
		end := resetAt
		start := end.Add(-7 * 24 * time.Hour)
		if r == store.CostRangePrevious {
			return usage.Window{Start: start.Add(-7 * 24 * time.Hour), End: start}
		}
		return usage.Window{Start: start, End: minTime(end, now)}
	}
	start := now.Add(-7 * 24 * time.Hour)
	if r == store.CostRangePrevious {
		return usage.Window{Start: start.Add(-7 * 24 * time.Hour), End: start}
	}
	return usage.Window{Start: start, End: now}
}

func (b *quotaOnlyBridge) SetOnChange(fn func()) {
	b.mu.Lock()
	b.onChange = fn
	b.mu.Unlock()
}

func (b *quotaOnlyBridge) changeRefreshing(delta int) {
	b.mu.Lock()
	b.refreshes += delta
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// setPreferences relabels the reading in the new language and follows the
// monitoring switch; turning it off forgets the reading.
func (b *quotaOnlyBridge) setPreferences(p store.Preferences, langs []string) {
	_ = b.applyPreferences(p, langs)
}

func (b *quotaOnlyBridge) applyPreferences(p store.Preferences, langs []string) bool {
	b.mu.Lock()
	lc := l10n.ForPreference(string(p.Language), langs)
	enabled := p.MonitoringEnabled(b.provider)
	costToggled := b.showsCost != p.ShowsCostSummary
	nextRange := p.APICostSummaryRange
	if !nextRange.Valid() {
		nextRange = store.CostRangeCurrent
	}
	rangeChanged := b.costRange.Valid() && b.costRange != nextRange
	speedToggled := b.showsSpeed != p.ShowsSpeedAnalysis
	changed := lc.Language() != b.lc.Language() || enabled != b.enabled || costToggled || rangeChanged || speedToggled
	b.lc = lc
	b.showsCost = p.ShowsCostSummary
	b.costRange = nextRange
	b.showsSpeed = p.ShowsSpeedAnalysis
	if enabled != b.enabled {
		b.enabled = enabled
		b.gen++
		b.render, b.retryAt = nil, time.Time{}
		b.detail, b.costs, b.cost, b.effectiveCostRange, b.costCache = nil, nil, nil, "", quotaOnlyCostCache{}
		b.speed, b.speedErr, b.speedCache = nil, "", nil
		b.state = runway.QuotaOnlyState{Availability: runway.QuotaOnlyLoading}
		b.resetSrc = true
	} else {
		if costToggled && !p.ShowsCostSummary {
			// Only the cost is stale: a quota read in flight stays valid.
			b.pricingGen++
			b.costs = nil
			b.cost = nil
			b.effectiveCostRange = ""
			b.costCache = quotaOnlyCostCache{}
			b.state.WindowCosts = nil
			b.state.Cost = nil
			b.state.CostRange = ""
		} else if rangeChanged {
			b.pricingGen++
			b.cost = nil
			b.effectiveCostRange = ""
			b.costCache = quotaOnlyCostCache{}
			b.state.Cost = nil
			b.state.CostRange = ""
		}
		if speedToggled && !p.ShowsSpeedAnalysis {
			b.speedGen++
			b.speed, b.speedErr, b.speedCache = nil, "", nil
			b.state.Speed = nil
			b.state.SpeedError = ""
			b.state.SpeedSessionCache = nil
		}
	}
	if changed && b.render != nil {
		st := b.render(lc)
		if b.showsCost && len(b.costs) > 0 {
			st.WindowCosts = append([]runway.QuotaOnlyWindowCost(nil), b.costs...)
		}
		if b.showsCost {
			st.Cost = b.cost
			st.CostRange = b.effectiveCostRange
		}
		if b.showsSpeed {
			st.Speed = b.speed
			st.SpeedError = b.speedErr
			st.SpeedSessionCache = b.speedCache
		}
		b.state = st
	}
	fn := b.onChange
	b.mu.Unlock()
	if changed && fn != nil {
		fn()
	}
	return rangeChanged
}

// droidSource reads the droid CLI login and its billing limits.
type droidSource struct {
	store  droid.Store
	client droid.Client
	login  *droid.Login
	limits *droid.Limits
	err    error
}

func (s *droidSource) fetch(ctx context.Context, _ bool, now time.Time) (quotaOnlyRender, error) {
	err := s.read(ctx, now)
	view := *s
	return view.state, err
}

func (s *droidSource) costDetail() any {
	if s.limits == nil {
		return nil
	}
	cp := *s.limits
	return &cp
}

func (s *droidSource) reset() { s.login, s.limits, s.err = nil, nil, nil }

func (s *droidSource) read(ctx context.Context, now time.Time) error {
	login, err := s.store.Load(ctx, now)
	if err != nil && !errors.Is(err, droid.ErrLoginExpired) {
		if ctx.Err() == nil {
			s.login, s.limits, s.err = nil, nil, err
		}
		return err
	}
	if s.login == nil || s.login.Email != login.Email {
		s.limits = nil
	}
	s.login = &login
	if err == nil {
		var limits droid.Limits
		if limits, err = s.client.Fetch(ctx, login, now); err == nil {
			s.limits = &limits
		}
	}
	if ctx.Err() == nil {
		s.err = err
	}
	return err
}

func (s droidSource) state(lc l10n.Localizer) runway.QuotaOnlyState {
	st := runway.QuotaOnlyState{Availability: runway.QuotaOnlyLoading}
	if s.login != nil {
		st.Name, st.Email = s.login.Name, s.login.Email
	}
	st.Availability, st.LastError = droidAvailability(lc, s.err, s.limits != nil)
	if s.limits == nil {
		return st
	}
	l := *s.limits
	st.UpdatedAt = l.UpdatedAt
	st.Plan = droid.PlanName(l.Plan)
	st.Meters = droidMeters(lc, l)
	if st.Plan != "" {
		st.Details = append(st.Details, runway.DetailLine{Title: lc.Text(l10n.KeyPlan), Value: st.Plan})
	}
	if l.ExtraUsageBalanceCents != nil {
		st.Details = append(st.Details, runway.DetailLine{Title: lc.Text(l10n.KeyDroidExtraUsage), Value: fmt.Sprintf("$%.2f", float64(*l.ExtraUsageBalanceCents)/100)})
	}
	return st
}

func droidAvailability(lc l10n.Localizer, err error, reading bool) (runway.QuotaOnlyAvailability, string) {
	switch {
	case err == nil && reading:
		return runway.QuotaOnlyReady, ""
	case err == nil:
		return runway.QuotaOnlyLoading, ""
	case errors.Is(err, droid.ErrNotInstalled):
		return runway.QuotaOnlyNotInstalled, lc.Text(l10n.KeyDroidNotInstalled)
	case errors.Is(err, droid.ErrNotLoggedIn):
		return runway.QuotaOnlyNotLoggedIn, lc.Text(l10n.KeyDroidNotLoggedIn)
	case errors.Is(err, droid.ErrLoginExpired):
		return runway.QuotaOnlyReauthRequired, lc.Text(l10n.KeyDroidLoginExpired)
	case errors.Is(err, droid.ErrUnauthorized):
		return runway.QuotaOnlyReauthRequired, lc.Text(l10n.KeyDroidLoginRejected)
	case errors.Is(err, droid.ErrNoSubscription):
		return runway.QuotaOnlyNoSubscription, lc.Text(l10n.KeyDroidNoSubscription)
	case errors.Is(err, droid.ErrRateLimited):
		return runway.QuotaOnlyRateLimited, lc.Text(l10n.KeyQuotaOnlyRateLimited)
	case errors.Is(err, droid.ErrLoginUnreadable):
		return runway.QuotaOnlyFailed, lc.Text(l10n.KeyDroidLoginUnreadable)
	case errors.Is(err, droid.ErrBadResponse):
		return runway.QuotaOnlyFailed, lc.Text(l10n.KeyQuotaOnlyParseFailed)
	}
	return runway.QuotaOnlyFailed, lc.Text(l10n.KeyQuotaOnlyRefreshFailed)
}

// droidMeters are the Standard quota windows.
func droidMeters(lc l10n.Localizer, l droid.Limits) []runway.Meter {
	return droidPoolMeters(lc, lc.Text(l10n.KeyDroidStandard), l.Standard, runway.SourceStandard, l.UpdatedAt)
}

func droidPoolMeters(lc l10n.Localizer, pool string, p droid.Pool, source runway.MeterSource, now time.Time) []runway.Meter {
	var meters []runway.Meter
	for _, w := range []struct {
		window  *droid.Window
		minutes int
	}{{p.FiveHour, runway.FiveHourMinutes}, {p.Weekly, runway.WeeklyMinutes}, {p.Monthly, runway.MonthlyMinutes}} {
		if w.window == nil {
			continue
		}
		window := runway.MeterWindow{UsedPercent: int(math.Round(w.window.UsedPercent)), WindowMinutes: w.minutes, ResetsAt: w.window.EndsAt}
		title := pool + " · " + runway.ShortWindowTitle(lc, w.minutes)
		meters = append(meters, runway.NewMeter(title, window, now, runway.DefaultMarkers(), source))
	}
	return meters
}

// ompPassSource reads omp pass quota via the local omp CLI.
type ompPassSource struct {
	client omppass.Client
	limits *omppass.Limits
	err    error
}

func (s *ompPassSource) fetch(ctx context.Context, force bool, now time.Time) (quotaOnlyRender, error) {
	err := s.read(ctx, force, now)
	view := *s
	return view.state, err
}

func (s *ompPassSource) costDetail() any {
	if s.limits == nil {
		return nil
	}
	cp := *s.limits
	return &cp
}

func (s *ompPassSource) reset() { s.limits, s.err = nil, nil }

func (s *ompPassSource) read(ctx context.Context, force bool, now time.Time) error {
	limits, err := s.client.Fetch(ctx, force, now)
	if err != nil {
		if ctx.Err() == nil {
			if errors.Is(err, omppass.ErrNotInstalled) || errors.Is(err, omppass.ErrNotLoggedIn) || errors.Is(err, omppass.ErrNoSubscription) {
				s.limits = nil
			}
			s.err = err
		}
		return err
	}
	s.limits = &limits
	if ctx.Err() == nil {
		s.err = nil
	}
	return nil
}

func (s ompPassSource) state(lc l10n.Localizer) runway.QuotaOnlyState {
	st := runway.QuotaOnlyState{Availability: runway.QuotaOnlyLoading}
	st.Availability, st.LastError = ompPassAvailability(lc, s.err, s.limits != nil)
	if s.limits == nil {
		return st
	}
	l := *s.limits
	st.Email = l.Email
	if st.Email == "" {
		st.Email = l.AccountID
	}
	st.UpdatedAt = l.UpdatedAt
	st.Plan = l.Plan
	st.Meters = ompPassMeters(lc, l)
	st.WindowAllowances = ompPassWindowAllowances(l)
	if st.Plan != "" {
		st.Details = append(st.Details, runway.DetailLine{Title: lc.Text(l10n.KeyPlan), Value: st.Plan})
	}
	if monthlyCents, ok := omppass.PlanMonthlyAllowanceCents(l.Plan); ok {
		st.Details = append(st.Details, runway.DetailLine{
			Title: lc.Text(l10n.KeyOMPPassPlanAllowance),
			Value: formatNominalAllowance(monthlyCents),
		})
	}
	if l.ResetCreditsAvailable > 0 {
		st.Details = append(st.Details, runway.DetailLine{
			Title: lc.Text(l10n.KeyOMPPassResetCredits),
			Value: strconv.Itoa(l.ResetCreditsAvailable),
		})
	}
	if l.AccountCount > 1 {
		st.Details = append(st.Details, runway.DetailLine{
			Title: lc.Text(l10n.KeyOMPPassAccounts),
			Value: strconv.Itoa(l.AccountCount),
		})
	}
	return st
}

func ompPassWindowAllowances(l omppass.Limits) []runway.QuotaOnlyWindowAllowance {
	var out []runway.QuotaOnlyWindowAllowance
	for _, w := range []struct {
		window  *omppass.Window
		minutes int
	}{{l.FiveHour, runway.FiveHourMinutes}, {l.Weekly, runway.WeeklyMinutes}, {l.Monthly, runway.MonthlyMinutes}} {
		if w.window == nil {
			continue
		}
		usedCents, totalCents, ok := omppass.WindowStandardUsedCents(l.Plan, w.minutes, w.window.UsedPercent)
		if !ok {
			continue
		}
		out = append(out, runway.QuotaOnlyWindowAllowance{
			Source:        runway.SourceStandard,
			WindowMinutes: w.minutes,
			UsedCents:     usedCents,
			TotalCents:    totalCents,
		})
	}
	return out
}

func formatNominalAllowance(cents int64) string {
	dollars := cents / 100
	rem := cents % 100
	if rem == 0 {
		if dollars >= 1000 {
			return fmt.Sprintf("$%d,%03d", dollars/1000, dollars%1000)
		}
		return fmt.Sprintf("$%d", dollars)
	}
	return quotaOnlyMoney(cents)
}

func ompPassAvailability(lc l10n.Localizer, err error, reading bool) (runway.QuotaOnlyAvailability, string) {
	switch {
	case err == nil && reading:
		return runway.QuotaOnlyReady, ""
	case err == nil:
		return runway.QuotaOnlyLoading, ""
	case errors.Is(err, omppass.ErrNotInstalled):
		return runway.QuotaOnlyNotInstalled, lc.Text(l10n.KeyOMPPassNotInstalled)
	case errors.Is(err, omppass.ErrNotLoggedIn):
		return runway.QuotaOnlyNotLoggedIn, lc.Text(l10n.KeyOMPPassNotLoggedIn)
	case errors.Is(err, omppass.ErrLoginExpired):
		return runway.QuotaOnlyReauthRequired, lc.Text(l10n.KeyOMPPassLoginExpired)
	case errors.Is(err, omppass.ErrUnauthorized):
		return runway.QuotaOnlyReauthRequired, lc.Text(l10n.KeyOMPPassLoginRejected)
	case errors.Is(err, omppass.ErrNoSubscription):
		return runway.QuotaOnlyNoSubscription, lc.Text(l10n.KeyOMPPassNoSubscription)
	case errors.Is(err, omppass.ErrRateLimited):
		return runway.QuotaOnlyRateLimited, lc.Text(l10n.KeyQuotaOnlyRateLimited)
	case errors.Is(err, omppass.ErrBadResponse):
		return runway.QuotaOnlyFailed, lc.Text(l10n.KeyQuotaOnlyParseFailed)
	}
	return runway.QuotaOnlyFailed, lc.Text(l10n.KeyQuotaOnlyRefreshFailed)
}

func ompPassMeters(lc l10n.Localizer, l omppass.Limits) []runway.Meter {
	var meters []runway.Meter
	for _, w := range []struct {
		window  *omppass.Window
		minutes int
	}{{l.FiveHour, runway.FiveHourMinutes}, {l.Weekly, runway.WeeklyMinutes}, {l.Monthly, runway.MonthlyMinutes}} {
		if w.window == nil {
			continue
		}
		window := runway.MeterWindow{UsedPercent: int(math.Round(w.window.UsedPercent)), WindowMinutes: w.minutes, ResetsAt: w.window.EndsAt}
		title := runway.ShortWindowTitle(lc, w.minutes)
		meters = append(meters, runway.NewMeter(title, window, l.UpdatedAt, runway.DefaultMarkers(), runway.SourceStandard))
	}
	return meters
}
