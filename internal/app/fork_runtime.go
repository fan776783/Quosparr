package app

import (
	"context"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/pricing"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
)

// forkRuntime owns the quota-only bridges. Keep their lifecycle and UI actions
// here so upstream provider additions do not need parallel wiring blocks.
type forkRuntime struct {
	copilotB *copilotBridge
	droidB   *quotaOnlyBridge
	ompPassB *quotaOnlyBridge
}

func newForkRuntime(home, _ string, prefs store.Preferences, langs []string) forkRuntime {
	return forkRuntime{
		copilotB: newCopilotBridge(home, prefs, langs),
		droidB:   newDroidBridge(home, prefs, langs),
		ompPassB: newOMPPassBridge(home, prefs, langs),
	}
}

func (f forkRuntime) providers() runway.ForkProviders {
	return runway.ForkProviders{Copilot: f.copilotB, Droid: f.droidB, OMPPass: f.ompPassB}
}

func (f forkRuntime) setPricingSnapshot(fn func() pricing.Snapshot) {
	if f.copilotB != nil {
		f.copilotB.pricingSnapshot = fn
	}
	if f.droidB != nil {
		f.droidB.pricingSnapshot = fn
	}
	if f.ompPassB != nil {
		f.ompPassB.pricingSnapshot = fn
	}
}

func (rt *liveApp) quotaOnlyPricesChanged() {
	if rt.copilotB != nil {
		rt.copilotB.invalidateCost()
		if rt.svc != nil {
			rt.svc.RefreshCopilotLocal()
		}
	}
	if rt.droidB != nil {
		rt.droidB.invalidateCost()
		if rt.svc != nil {
			rt.svc.RefreshQuotaOnlyLocal(store.ProviderDroid)
		}
	}
	if rt.ompPassB != nil {
		rt.ompPassB.invalidateCost()
		if rt.svc != nil {
			rt.svc.RefreshQuotaOnlyLocal(store.ProviderOMPPass)
		}
	}
}

func (rt *liveApp) closeForkProviders() {
	if rt.copilotB != nil {
		rt.copilotB.close()
	}
}

func (rt *liveApp) setForkPreferences(p store.Preferences) {
	if rt.copilotB != nil {
		if rt.copilotB.applyPreferences(p, rt.langs) && p.SelectedProvider == store.ProviderCopilot && p.ShowsCostSummary && p.CopilotMonitoringEnabled && rt.svc != nil {
			rt.svc.RefreshCopilotLocal()
		}
	}
	if rt.droidB != nil {
		if rt.droidB.applyPreferences(p, rt.langs) && p.SelectedProvider == store.ProviderDroid && p.ShowsCostSummary && p.MonitoringEnabled(store.ProviderDroid) && rt.svc != nil {
			rt.svc.RefreshQuotaOnlyLocal(store.ProviderDroid)
		}
	}
	if rt.ompPassB != nil {
		if rt.ompPassB.applyPreferences(p, rt.langs) && p.SelectedProvider == store.ProviderOMPPass && p.ShowsCostSummary && p.MonitoringEnabled(store.ProviderOMPPass) && rt.svc != nil {
			rt.svc.RefreshQuotaOnlyLocal(store.ProviderOMPPass)
		}
	}
}

func (rt *liveApp) addForkPanelActions(actions *PanelActions, s *Settings) {
	actions.AuthorizeCopilot = func() { rt.svc.AuthorizeCopilot() }
	actions.SetCopilotMonitoring = func(on bool) {
		if s != nil {
			s.SetCopilotMonitoringEnabled(on)
		}
	}
	actions.SetQuotaOnlyMonitoring = func(p store.Provider, on bool) {
		if s != nil {
			s.SetQuotaOnlyMonitoring(p, on)
		}
	}
	base := actions.QueryCost
	actions.QueryCost = func(ctx context.Context, provider store.Provider, q CostQuery) (usage.Summary, error) {
		if !provider.QuotaOnly() {
			if base == nil {
				return usage.Summary{}, errDetailUnavailable
			}
			return base(ctx, provider, q)
		}
		return rt.queryForkDetailCost(ctx, provider, q)
	}
	baseCache := actions.QueryCache
	actions.QueryCache = func(ctx context.Context, provider store.Provider, q CostQuery) (cachehit.Report, error) {
		if !provider.QuotaOnly() {
			if baseCache == nil {
				return cachehit.Report{}, errInvalidCacheProvider
			}
			return baseCache(ctx, provider, q)
		}
		return rt.queryForkCache(ctx, provider, q)
	}
}

func (rt *liveApp) queryForkCache(ctx context.Context, provider store.Provider, q CostQuery) (cachehit.Report, error) {
	switch provider {
	case store.ProviderCopilot:
		b := rt.copilotB
		if b == nil {
			return cachehit.Report{}, errDetailUnavailable
		}
		now := b.now()
		var (
			window usage.Window
			err    error
		)
		switch {
		case q.Custom != nil:
			window, err = validCacheWindow(q.Custom.Window)
		case q.Range.Valid():
			window, err = validCacheWindow(copilotCostWindow(q.Range, b.resetTime(), now))
		default:
			return cachehit.Report{}, errInvalidCostRange
		}
		if err != nil {
			return cachehit.Report{}, err
		}
		return b.scanCache(ctx, window, now)
	case store.ProviderDroid, store.ProviderOMPPass:
		b := rt.quotaOnlyBridge(provider)
		if b == nil {
			return cachehit.Report{}, errDetailUnavailable
		}
		now := b.now()
		var (
			window usage.Window
			err    error
		)
		switch {
		case q.Custom != nil:
			window, err = validCacheWindow(q.Custom.Window)
		case q.Range.Valid():
			window, err = validCacheWindow(quotaOnlyCostWindow(provider, q.Range, b.costDetail(), now))
		default:
			return cachehit.Report{}, errInvalidCostRange
		}
		if err != nil {
			return cachehit.Report{}, err
		}
		return b.scanSpeedCache(ctx, window, now)
	default:
		return cachehit.Report{}, errInvalidCacheProvider
	}
}

func (rt *liveApp) quotaOnlyBridge(provider store.Provider) *quotaOnlyBridge {
	switch provider {
	case store.ProviderDroid:
		return rt.droidB
	case store.ProviderOMPPass:
		return rt.ompPassB
	}
	return nil
}

func (rt *liveApp) queryForkDetailCost(ctx context.Context, provider store.Provider, q CostQuery) (result usage.Summary, err error) {
	version := rt.pricingVersion(provider)
	defer func() {
		if version != rt.pricingVersion(provider) {
			result = usage.Summary{}
			err = context.Canceled
		}
	}()
	switch provider {
	case store.ProviderCopilot:
		b := rt.copilotB
		if b == nil {
			return usage.Summary{}, errDetailUnavailable
		}
		now := b.now()
		var window usage.Window
		switch {
		case q.Custom != nil:
			window = q.Custom.Window
		case q.Range.Valid():
			window = copilotCostWindow(q.Range, b.resetTime(), now)
		default:
			return usage.Summary{}, errInvalidCostRange
		}
		if !window.End.After(window.Start) {
			return usage.Summary{}, errInvalidCostRange
		}
		return b.scanCostWindow(ctx, window, now, nil)
	case store.ProviderDroid, store.ProviderOMPPass:
		return rt.queryQuotaOnlyDetailCost(ctx, provider, rt.quotaOnlyBridge(provider), q)
	default:
		return usage.Summary{}, errDetailUnavailable
	}
}

func (rt *liveApp) queryQuotaOnlyDetailCost(ctx context.Context, provider store.Provider, b *quotaOnlyBridge, q CostQuery) (usage.Summary, error) {
	if b == nil {
		return usage.Summary{}, errDetailUnavailable
	}
	now := b.now()
	var window usage.Window
	switch {
	case q.Custom != nil:
		window = q.Custom.Window
	case q.Range.Valid():
		window = quotaOnlyCostWindow(provider, q.Range, b.costDetail(), now)
	default:
		return usage.Summary{}, errInvalidCostRange
	}
	if !window.End.After(window.Start) {
		return usage.Summary{}, errInvalidCostRange
	}
	return b.scanCostWindow(ctx, window, now, nil)
}

func refreshForkSection(s *runway.Service, sec runway.Section) bool {
	switch s.Preferences().SelectedProvider {
	case store.ProviderCopilot:
		switch sec {
		case runway.SectionQuota:
			s.RefreshCopilot(true)
		case runway.SectionAPICost, runway.SectionSpeed:
			s.RefreshCopilotLocal()
		}
	case store.ProviderDroid, store.ProviderOMPPass:
		p := s.Preferences().SelectedProvider
		switch sec {
		case runway.SectionQuota:
			s.RefreshQuotaOnly(p, true)
		case runway.SectionAPICost, runway.SectionSpeed:
			s.RefreshQuotaOnlyLocal(p)
		}
	default:
		return false
	}
	return true
}

// renderForkAccountsPage renders a fork provider's accounts page and reports
// whether it handled the selected tab.
func renderForkAccountsPage(c *ui.Context, u *settingsUI, f *accountForm, rt *liveApp) bool {
	return renderCopilotAccountsPage(c, u, f, rt) || renderQuotaOnlyAccountsPage(c, u, f, rt)
}

func forkStatusBarSample(_ l10n.Localizer, now time.Time) runway.ForkSnapshot {
	return runway.ForkSnapshot{
		Copilot: runway.CopilotState{Availability: runway.CopilotReady, Meters: []runway.Meter{
			{Title: "AI Credits", PreserveTitle: true, RemainingPercent: 73, Health: runway.HealthGreen, ResetsAt: now.Add(400 * time.Hour)},
		}},
	}
}
