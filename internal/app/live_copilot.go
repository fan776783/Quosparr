package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/copilot"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
)

type copilotBridge struct {
	mu                               sync.Mutex
	costMu                           sync.Mutex
	speedMu                          sync.Mutex
	gate                             chan struct{}
	enabled, refreshing              bool
	localRefreshes                   int
	showsCost, showsSpeed            bool
	costRange                        store.CostRange
	generation                       uint64
	pricingGen                       uint64
	speedGen                         uint64
	cancel                           context.CancelFunc
	source, account, identity, login string
	accounts                         []runway.CopilotAccount
	quota                            *copilot.Snapshot
	cost                             *usage.Summary
	effectiveCostRange               store.CostRange
	speed                            *speed.Report
	speedErr                         string
	speedCache                       map[string]cachehit.Totals
	err                              error
	nextPoll, retryAt                time.Time
	lc                               l10n.Localizer
	onChange                         func()
	cliDir                           string
	reader                           *copilot.Reader
	pricingSnapshot                  func() pricing.Snapshot
	eventsScanner                    func(ctx context.Context, w usage.Window, now time.Time) ([]usage.PricedEvent, string, error)
	speedScanner                     func(ctx context.Context, now time.Time) ([]speed.Session, error)
	cacheScanner                     func(ctx context.Context, w usage.Window, now time.Time) (cachehit.Report, error)
	read                             func(context.Context, string) ([]copilot.Auth, error)
	authorize                        func(context.Context, string) ([]copilot.Auth, error)
	fetch                            func(context.Context, copilot.Auth) (copilot.Snapshot, error)
	now                              func() time.Time
}

func newCopilotBridge(home string, p store.Preferences, langs []string) *copilotBridge {
	r := copilot.NewReader(home)
	cliDir := filepath.Join(home, ".copilot")
	if dir := os.Getenv("COPILOT_HOME"); filepath.IsAbs(dir) {
		r.CLIDir = dir
		cliDir = dir
	}
	b := &copilotBridge{
		gate:      make(chan struct{}, 1),
		cliDir:    cliDir,
		reader:    r,
		read:      r.Read,
		authorize: r.Authorize,
		fetch:     (copilot.Client{}).FetchAccount,
		now:       time.Now,
	}
	b.setPreferences(p, langs)
	return b
}

func (b *copilotBridge) SetOnChange(fn func()) { b.mu.Lock(); b.onChange = fn; b.mu.Unlock() }

func (b *copilotBridge) notify() {
	b.mu.Lock()
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *copilotBridge) setPreferences(p store.Preferences, langs []string) {
	_ = b.applyPreferences(p, langs)
}

func (b *copilotBridge) applyPreferences(p store.Preferences, langs []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lc = l10n.ForPreference(string(p.Language), langs)
	nextRange := p.APICostSummaryRange
	if !nextRange.Valid() {
		nextRange = store.CostRangeCurrent
	}
	costToggled := b.showsCost != p.ShowsCostSummary
	rangeChanged := b.costRange.Valid() && b.costRange != nextRange
	speedToggled := b.showsSpeed != p.ShowsSpeedAnalysis
	b.showsCost = p.ShowsCostSummary
	b.costRange = nextRange
	b.showsSpeed = p.ShowsSpeedAnalysis

	if b.enabled != p.CopilotMonitoringEnabled || b.source != p.CopilotCredentialSource() || b.account != p.CopilotAccountID {
		clearReader := !p.CopilotMonitoringEnabled || b.source != p.CopilotCredentialSource()
		b.enabled, b.source, b.account = p.CopilotMonitoringEnabled, p.CopilotCredentialSource(), p.CopilotAccountID
		b.generation++
		b.pricingGen++
		b.speedGen++
		if b.cancel != nil {
			b.cancel()
		}
		b.quota, b.err, b.accounts = nil, nil, nil
		b.cost, b.effectiveCostRange = nil, ""
		b.speed, b.speedErr, b.speedCache = nil, "", nil
		b.identity, b.login = "", ""
		b.refreshing = false
		b.nextPoll, b.retryAt = time.Time{}, time.Time{}
		// Preferences are applied by the serial preference worker.
		if clearReader {
			b.reader.Clear()
		}
		return false
	}
	if costToggled && !p.ShowsCostSummary {
		b.pricingGen++
		b.cost, b.effectiveCostRange = nil, ""
	} else if rangeChanged {
		b.pricingGen++
		b.cost, b.effectiveCostRange = nil, ""
	}
	if speedToggled && !p.ShowsSpeedAnalysis {
		b.speedGen++
		b.speed, b.speedErr, b.speedCache = nil, "", nil
	}
	return rangeChanged
}

func (b *copilotBridge) close() {
	b.mu.Lock()
	b.enabled = false
	b.generation++
	b.pricingGen++
	b.speedGen++
	if b.cancel != nil {
		b.cancel()
	}
	b.mu.Unlock()
	b.reader.Clear()
}

func (b *copilotBridge) Refresh(ctx context.Context, force bool) error {
	err := b.refresh(ctx, force, false)
	if ctx.Err() == nil {
		_ = b.scanCost(ctx)
		_ = b.scanSpeed(ctx)
	}
	return err
}

func (b *copilotBridge) Authorize(ctx context.Context) error {
	err := b.refresh(ctx, true, true)
	if ctx.Err() == nil {
		_ = b.scanCost(ctx)
		_ = b.scanSpeed(ctx)
	}
	return err
}

// RefreshLocal rescans local Copilot CLI session cost and speed without
// touching the remote quota API.
func (b *copilotBridge) RefreshLocal(ctx context.Context) error {
	b.mu.Lock()
	enabled := b.enabled && (b.showsCost || b.showsSpeed)
	b.mu.Unlock()
	if !enabled {
		return nil
	}
	b.changeLocalRefreshing(1)
	defer b.changeLocalRefreshing(-1)
	if err := ctx.Err(); err != nil {
		return err
	}
	costErr := b.scanCost(ctx)
	speedErr := b.scanSpeed(ctx)
	return errors.Join(costErr, speedErr)
}

func (b *copilotBridge) changeLocalRefreshing(delta int) {
	b.mu.Lock()
	b.localRefreshes += delta
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *copilotBridge) invalidateCost() {
	b.mu.Lock()
	b.pricingGen++
	b.cost, b.effectiveCostRange = nil, ""
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (b *copilotBridge) resetTime() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.quota != nil {
		return b.quota.ResetsAt
	}
	return time.Time{}
}

func (b *copilotBridge) effectiveCostRangeLocked() store.CostRange {
	if b.costRange.Valid() {
		return b.costRange
	}
	return store.CostRangeCurrent
}

func (b *copilotBridge) scanCost(ctx context.Context) error {
	b.costMu.Lock()
	defer b.costMu.Unlock()

	b.mu.Lock()
	if !b.enabled || !b.showsCost {
		b.mu.Unlock()
		return nil
	}
	gen := b.generation
	priceGen := b.pricingGen
	costRange := b.effectiveCostRangeLocked()
	var resetsAt time.Time
	if b.quota != nil {
		resetsAt = b.quota.ResetsAt
	}
	snapFn := b.pricingSnapshot
	b.mu.Unlock()

	now := b.now()
	costWindow := copilotCostWindow(costRange, resetsAt, now)
	hasCostWin := costWindow.End.After(costWindow.Start)
	var fallbackWindow usage.Window
	fallbackCurrent := false
	if costRange == store.CostRangeToday {
		fallbackWindow = copilotCostWindow(store.CostRangeCurrent, resetsAt, now)
		fallbackCurrent = fallbackWindow.End.After(fallbackWindow.Start)
	}
	if !hasCostWin && !fallbackCurrent {
		return nil
	}

	scanWindow := costWindow
	if fallbackCurrent && (!hasCostWin || fallbackWindow.Start.Before(scanWindow.Start)) {
		if !hasCostWin {
			scanWindow = fallbackWindow
		} else {
			scanWindow.Start = fallbackWindow.Start
			if fallbackWindow.End.After(scanWindow.End) {
				scanWindow.End = fallbackWindow.End
			}
		}
	}

	var snap pricing.Snapshot
	if snapFn != nil {
		snap = snapFn()
	}
	priceVer := usage.VendorPricingVersion("", snap)
	events, ver, err := b.scanCostEvents(ctx, scanWindow, now, snapFn)
	if err != nil {
		return err
	}
	var costSummary *usage.Summary
	effectiveRange := costRange
	if hasCostWin {
		s := usage.SummarizePricedEvents(events, costWindow, time.Local, copilot.SessionClientName, ver, now)
		costSummary = &s
	}
	if costRange == store.CostRangeToday && (costSummary == nil || !costSummary.IsDisplayableCost()) && fallbackCurrent {
		fs := usage.SummarizePricedEvents(events, fallbackWindow, time.Local, copilot.SessionClientName, ver, now)
		if fs.IsDisplayableCost() {
			costSummary = &fs
			effectiveRange = store.CostRangeCurrent
		}
	}

	b.mu.Lock()
	if gen != b.generation || priceGen != b.pricingGen || !b.enabled || !b.showsCost || ctx.Err() != nil || b.effectiveCostRangeLocked() != costRange {
		b.mu.Unlock()
		return ctx.Err()
	}
	if snapFn != nil && usage.VendorPricingVersion("", snapFn()) != priceVer {
		b.mu.Unlock()
		return context.Canceled
	}
	b.cost = costSummary
	b.effectiveCostRange = effectiveRange
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (b *copilotBridge) scanSpeed(ctx context.Context) error {
	b.speedMu.Lock()
	defer b.speedMu.Unlock()

	b.mu.Lock()
	if !b.enabled || !b.showsSpeed {
		b.mu.Unlock()
		return nil
	}
	gen := b.generation
	speedGen := b.speedGen
	b.mu.Unlock()

	now := b.now()
	sessions, err := b.scanSpeedSessions(ctx, now)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.mu.Lock()
		if gen != b.generation || speedGen != b.speedGen || !b.enabled || !b.showsSpeed || ctx.Err() != nil {
			b.mu.Unlock()
			return ctx.Err()
		}
		b.speedErr = err.Error()
		fn := b.onChange
		b.mu.Unlock()
		if fn != nil {
			fn()
		}
		return err
	}

	report := speed.Build(sessions, now)
	var speedCache map[string]cachehit.Totals
	cacheWindow := usage.Window{Start: now.Add(-speed.Window), End: now.Add(time.Nanosecond)}
	if cacheReport, cerr := b.scanCache(ctx, cacheWindow, now); cerr == nil && len(report.Sessions) > 0 {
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
	if gen != b.generation || speedGen != b.speedGen || !b.enabled || !b.showsSpeed || ctx.Err() != nil {
		b.mu.Unlock()
		return ctx.Err()
	}
	b.speed = &report
	b.speedErr = ""
	b.speedCache = speedCache
	fn := b.onChange
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (b *copilotBridge) scanCache(ctx context.Context, w usage.Window, now time.Time) (cachehit.Report, error) {
	if b.cacheScanner != nil {
		return b.cacheScanner(ctx, w, now)
	}
	return (copilot.SessionScanner{Dir: b.cliDir}).ScanCache(ctx, w, now)
}

func (b *copilotBridge) scanSpeedSessions(ctx context.Context, now time.Time) ([]speed.Session, error) {
	if b.speedScanner != nil {
		return b.speedScanner(ctx, now)
	}
	return (copilot.SessionScanner{Dir: b.cliDir}).ScanSpeed(ctx, now)
}

func (b *copilotBridge) scanCostEvents(ctx context.Context, w usage.Window, now time.Time, snapFn func() pricing.Snapshot) ([]usage.PricedEvent, string, error) {
	if b.eventsScanner != nil {
		return b.eventsScanner(ctx, w, now)
	}
	if snapFn == nil {
		snapFn = b.pricingSnapshot
	}
	return (copilot.SessionScanner{
		Dir:             b.cliDir,
		Location:        time.Local,
		PricingSnapshot: snapFn,
	}).ScanEvents(ctx, w, now)
}

func (b *copilotBridge) scanCostWindow(ctx context.Context, w usage.Window, now time.Time, snapFn func() pricing.Snapshot) (usage.Summary, error) {
	if snapFn == nil {
		snapFn = b.pricingSnapshot
	}
	if b.eventsScanner != nil {
		events, ver, err := b.eventsScanner(ctx, w, now)
		if err != nil {
			return usage.Summary{}, err
		}
		return usage.SummarizePricedEvents(events, w, time.Local, copilot.SessionClientName, ver, now), nil
	}
	return (copilot.SessionScanner{
		Dir:             b.cliDir,
		Location:        time.Local,
		PricingSnapshot: snapFn,
	}).ScanCost(ctx, w, now)
}

// copilotCostWindow resolves the cost window for Copilot: Today and ThisMonth
// follow the local calendar; Current and Previous follow the monthly quota
// reset when available, falling back to the current / previous calendar month.
func copilotCostWindow(r store.CostRange, resetsAt, now time.Time) usage.Window {
	switch r {
	case store.CostRangeToday:
		return usage.Today(now, time.Local).Window
	case store.CostRangeThisMonth:
		return usage.ThisMonth(now, time.Local).Window
	}
	if !resetsAt.IsZero() && resetsAt.After(now) {
		end := resetsAt
		start := end.AddDate(0, -1, 0)
		if r == store.CostRangePrevious {
			return usage.Window{Start: start.AddDate(0, -1, 0), End: start}
		}
		return usage.Window{Start: start, End: minTime(end, now)}
	}
	month := usage.ThisMonth(now, time.Local).Window
	if r == store.CostRangePrevious {
		return usage.Window{Start: month.Start.AddDate(0, -1, 0), End: month.Start}
	}
	return month
}

func (b *copilotBridge) refresh(parent context.Context, force, authorize bool) error {
	select {
	case b.gate <- struct{}{}:
		defer func() { <-b.gate }()
	case <-parent.Done():
		return parent.Err()
	}
	b.mu.Lock()
	if !b.enabled {
		b.mu.Unlock()
		return nil
	}
	gen, source, selected := b.generation, b.source, b.account
	timeout := 30 * time.Second
	if authorize {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	b.cancel = cancel
	b.refreshing = true
	b.mu.Unlock()
	b.notify()
	defer func() {
		cancel()
		b.mu.Lock()
		if gen == b.generation {
			b.refreshing = false
			b.cancel = nil
		}
		b.mu.Unlock()
		b.notify()
	}()
	var auths []copilot.Auth
	var err error
	if authorize {
		auths, err = b.authorize(ctx, source)
	} else {
		auths, err = b.read(ctx, source)
	}
	b.mu.Lock()
	if gen != b.generation || !b.enabled {
		b.mu.Unlock()
		return nil
	}
	if err != nil {
		b.err = err
		if errors.Is(err, copilot.ErrLogin) {
			b.reader.Clear()
			b.quota = nil
			b.identity, b.login = "", ""
			b.accounts = nil
		}
		b.mu.Unlock()
		return err
	}
	b.accounts = nil
	var auth copilot.Auth
	for _, a := range auths {
		b.accounts = append(b.accounts, runway.CopilotAccount{ID: a.ID, Login: a.Login})
		if a.ID == selected {
			auth = a
		}
	}
	if selected == "" && len(auths) == 1 {
		auth = auths[0]
	}
	if auth.Token == "" {
		b.quota = nil
		b.identity, b.login = "", ""
		b.err = copilot.ErrAccount
		b.mu.Unlock()
		return copilot.ErrAccount
	}
	id := source + ":" + auth.ID
	if id != b.identity {
		b.quota = nil
		b.err = nil
		b.nextPoll = time.Time{}
		b.retryAt = time.Time{}
	}
	b.identity, b.login = id, auth.Login
	// Read the login before applying account-scoped cooldowns, so an external
	// switch or logout cannot inherit another account's schedule or quota.
	if b.now().Before(b.retryAt) || !force && b.now().Before(b.nextPoll) {
		b.mu.Unlock()
		return nil
	}
	b.nextPoll = b.now().Add(5 * time.Minute)
	b.mu.Unlock()
	q, err := b.fetch(ctx, auth)
	// Reject results if the source login changed during the request.
	if ctx.Err() == nil {
		current, e := b.read(ctx, source)
		same := false
		for _, a := range current {
			same = same || a.ID == auth.ID && a.Token == auth.Token
		}
		if e != nil || !same {
			err = copilot.ErrLogin
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation || !b.enabled || ctx.Err() == context.Canceled {
		return nil
	}
	b.err = err
	if err == nil {
		b.quota = &q
		b.retryAt = time.Time{}
	} else {
		if errors.Is(err, copilot.ErrLogin) {
			b.reader.Clear()
			b.identity, b.login = "", ""
			b.accounts = nil
		}
		if errors.Is(err, copilot.ErrUnauthorized) {
			b.reader.Clear()
		}
		if errors.Is(err, copilot.ErrUnauthorized) || errors.Is(err, copilot.ErrLogin) || errors.Is(err, copilot.ErrBilling) {
			b.quota = nil
		}
		var limited *copilot.RateLimitedError
		if errors.As(err, &limited) {
			b.retryAt = b.now().Add(limited.RetryAfter)
		}
	}
	return err
}

func (b *copilotBridge) State(now time.Time) runway.CopilotState {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := runway.CopilotState{Availability: runway.CopilotDisabled}
	if !b.enabled {
		return st
	}
	st.Availability = runway.CopilotLoading
	st.Refreshing = b.refreshing || b.localRefreshes > 0
	st.IdentityID, st.Email = b.identity, b.login
	st.Accounts = append([]runway.CopilotAccount(nil), b.accounts...)
	if b.showsCost {
		st.Cost = b.cost
		st.CostRange = b.effectiveCostRange
	}
	if b.showsSpeed {
		st.Speed = b.speed
		st.SpeedError = b.speedErr
		st.SpeedSessionCache = b.speedCache
	}
	l := b.lc
	if q := b.quota; q != nil {
		st.Availability = runway.CopilotReady
		st.UpdatedAt = q.UpdatedAt
		st.Plan = q.Plan
		st.Stale = now.Sub(q.UpdatedAt) > 15*time.Minute
		if q.PercentRemaining != nil {
			m := runway.NewMeter("AI Credits", runway.MeterWindow{UsedPercent: int(math.Round(100 - *q.PercentRemaining)), ResetsAt: q.ResetsAt}, now, nil, runway.SourceStandard)
			m.PreserveTitle = true
			m.Projection = nil
			st.Meters = []runway.Meter{m}
		}
		for _, v := range []struct {
			key   string
			value *float64
		}{{"remaining", q.Remaining}, {"total", q.Limit}, {"used", q.Used}, {"overage", q.Overage}} {
			if v.value != nil {
				st.Lines = append(st.Lines, runway.DetailLine{Title: l.Copilot(v.key), Value: fmt.Sprintf("%.2f AIC", *v.value)})
			}
		}
		if q.Unlimited {
			st.Lines = append(st.Lines, runway.DetailLine{Title: "AI Credits", Value: l.Copilot("shared")})
		}
		if q.Unlimited && !q.HasQuota || q.PercentRemaining != nil && *q.PercentRemaining == 0 {
			st.Lines = append(st.Lines, runway.DetailLine{Title: "AI Credits", Value: l.Copilot("exhausted")})
		}
		key := "off"
		if q.OveragePermitted {
			key = "enabled"
		}
		st.Lines = append(st.Lines, runway.DetailLine{Title: l.Copilot("additional"), Value: l.Copilot(key)})
	}
	if b.err != nil {
		st.Stale = b.quota != nil
		st.Availability = runway.CopilotFailed
		key := "failed"
		var limited *copilot.RateLimitedError
		switch {
		case errors.Is(b.err, copilot.ErrAuthorize):
			key = "authorize"
			st.NeedsAuthorization = true
		case errors.Is(b.err, copilot.ErrAccount):
			key = "choose"
		case errors.Is(b.err, copilot.ErrLogin):
			key = "login"
			st.Availability = runway.CopilotNotLoggedIn
		case errors.Is(b.err, copilot.ErrBilling):
			key = "billing"
		case errors.Is(b.err, copilot.ErrUnauthorized):
			key = "reauth"
			st.NeedsAuthorization = true
			st.Availability = runway.CopilotReauthRequired
		case errors.Is(b.err, copilot.ErrUnsupported):
			key = "unsupported"
		case errors.Is(b.err, copilot.ErrCredentials):
			key = "credentials"
		case errors.As(b.err, &limited):
			key = "limited"
		}
		st.LastError = l.Copilot(key)
	}
	return st
}
