package app

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

// Install guides of quota-only providers.
const (
	droidInstallGuideURL   = "https://docs.factory.ai/cli/getting-started/overview"
	ompPassInstallGuideURL = "https://github.com/can1357/oh-my-pi"
)

// SetQuotaOnlyMonitoring turns Droid or omp pass monitoring on or off.
func (s *Settings) SetQuotaOnlyMonitoring(provider store.Provider, on bool) bool {
	return s.Update(func(p *store.Preferences) {
		switch provider {
		case store.ProviderDroid:
			p.DroidMonitoringEnabled = on
		case store.ProviderOMPPass:
			p.OMPPassMonitoringEnabled = on
		}
	})
}

// quotaOnlyState is the state of a quota-only provider in the snapshot.
func quotaOnlyState(snap runway.Snapshot, p store.Provider) runway.QuotaOnlyState {
	if p == store.ProviderOMPPass {
		return snap.OMPPass
	}
	return snap.Droid
}

func quotaOnlyEnableKey(p store.Provider) l10n.Key {
	if p == store.ProviderOMPPass {
		return l10n.KeyOMPPassEnable
	}
	return l10n.KeyDroidEnable
}

func quotaOnlyHintKey(p store.Provider) l10n.Key {
	if p == store.ProviderOMPPass {
		return l10n.KeyOMPPassHint
	}
	return l10n.KeyDroidHint
}

func quotaOnlyInstallHintKey(p store.Provider) l10n.Key {
	if p == store.ProviderOMPPass {
		return l10n.KeyOMPPassInstallHint
	}
	return l10n.KeyDroidInstallHint
}

func quotaOnlyOpenGuideKey(p store.Provider) l10n.Key {
	if p == store.ProviderOMPPass {
		return l10n.KeyOMPPassOpenInstallGuide
	}
	return l10n.KeyDroidOpenInstallGuide
}

func quotaOnlyInstallGuideURL(p store.Provider) string {
	if p == store.ProviderOMPPass {
		return ompPassInstallGuideURL
	}
	return droidInstallGuideURL
}

func quotaLineRow(c *ui.Context, line runway.DetailLine) {
	ui.Row(c).Gap(8).Children(func() {
		ui.Text(c, line.Title).FontSize(fsCaption).Grow(1).Basis(0)
		ui.Text(c, line.Value).FontSize(fsCaption).FontFeatures("tnum")
	})
}

func forkAccountTabs(c *ui.Context, l l10n.Localizer, selected *int, busy bool) bool {
	providers := store.DisplayProviders()
	return providerTabsOf(c, providers, selected, busy, providerTabLabelsSelected(l, providers, *selected)...)
}

// panelQuotaOnly is the quota section of Droid: the opt-in switch while
// monitoring is off, else the meters, a warning when the last read failed, and
// the plan and balances behind the info button. Each Droid window also shows
// its own reset time.
func panelQuotaOnly(c *ui.Context, l l10n.Localizer, prefs store.Preferences, snap runway.Snapshot, p store.Provider, acts PanelActions, first *bool, st *panelState) {
	q := quotaOnlyState(snap, p)
	on := prefs.MonitoringEnabled(p)
	spec := sectionSpec{title: l.Text(providerKey(p)), refreshing: q.Refreshing}
	if on {
		spec.refresh = sectionRefresh(acts, runway.SectionQuota)
	}
	if on && len(q.Details) > 0 {
		spec.info = &sectionInfo{id: string(p) + "-quota", help: l.Text(l10n.KeyQuotaOnlyDetails), body: quotaOnlyDetailsBody(c, l, st, q.Details)}
	}
	sectionBlock(c, first, func() {
		drawSectionHead(c, l, st, spec)
		if !on {
			dimText(c, l.Text(quotaOnlyHintKey(p)))
			set := acts.SetQuotaOnlyMonitoring
			if accentButton(c, icPlug, l.Text(quotaOnlyEnableKey(p)), set == nil).Clicked() && set != nil {
				set(p, true)
			}
			return
		}
		if len(q.Meters) == 0 {
			if q.Refreshing && q.Availability == runway.QuotaOnlyLoading {
				sectionEmpty(c, l, true)
			} else {
				quotaOnlyEmptyState(c, l, p, q)
			}
			return
		}
		if q.Availability != runway.QuotaOnlyReady && q.LastError != "" {
			ui.Text(c, q.LastError).FontSize(fsCaption).TextColor(sys(c.Theme(), sysOrange)).MaxLines(2)
		}
		rs := st.resetSwitch(prefs.QuotaResetTimeFormat)
		ui.Column(c).Gap(12).Children(func() {
			now := time.Now()
			for i, m := range q.Meters {
				mc := c.Key(string(p) + "-" + m.Title)
				if i == 0 {
					quotaRow(mc, l, m, now, false, quotaView{reset: rs, mode: prefs.QuotaDisplayMode})
				} else {
					slimMeterRow(mc, l, m, now, &rs)
				}
			}
			for _, line := range quotaOnlySummaryLines(l, q.Meters, q.WindowCosts, q.WindowAllowances, prefs.ShowsCostSummary) {
				quotaLineRow(c, line)
			}
		})
	})
}

func panelQuotaOnlyBody(c *ui.Context, l l10n.Localizer, prefs store.Preferences, snap runway.Snapshot, p store.Provider, acts PanelActions, state *panelState) {
	first := true
	if !prefs.MonitoringEnabled(p) {
		panelQuotaOnly(c, l, prefs, snap, p, acts, &first, state)
		return
	}
	snap.Provider = p
	if v, ok := forkProviderView(l, snap, prefs.APICostSummaryRange); ok {
		snap.Codex = v
	}
	q := quotaOnlyState(snap, p)
	for _, m := range store.NormalizeModuleOrder(prefs.MainPanelModuleOrder) {
		switch m {
		case store.ModuleQuota:
			if prefs.ShowsQuotaSummary {
				panelQuotaOnly(c, l, prefs, snap, p, acts, &first, state)
			}
		case store.ModuleSpeedAnalysis:
			if prefs.ShowsSpeedAnalysis {
				panelForkSpeed(c, l, snap, p, q.Speed, q.SpeedError, acts, &first, state)
			}
		case store.ModuleCacheAnalysis:
			if prefs.ShowsCacheAnalysis {
				panelQuotaOnlyCache(c, l, snap, acts, &first, state)
			}
		case store.ModuleAPICost:
			if prefs.ShowsCostSummary {
				panelCost(c, l, snap, acts, &first, state)
			}
		}
	}
}

func forkProviderView(l l10n.Localizer, snap runway.Snapshot, displayRange store.CostRange) (runway.CodexView, bool) {
	build := func(meters []runway.Meter, cost *usage.Summary, costRange store.CostRange, sp *speed.Report, speedErr string) runway.CodexView {
		v := runway.CodexView{
			Meters:         meters,
			DisplayedCost:  cost,
			DisplayedRange: displayRange,
			Cost:           cost,
			Speed:          sp,
			SpeedError:     speedErr,
		}
		if cost != nil {
			effective := costRange
			if !effective.Valid() {
				effective = displayRange
			}
			v.DisplayedRange = effective
			d := runway.DisplayCost(l, *cost, effective, "", time.Now())
			v.CostText, v.CostSubtitle, v.CostLines = d.Text, d.Subtitle, d.Lines
		}
		return v
	}
	switch snap.Provider {
	case store.ProviderCopilot:
		return build(snap.Copilot.Meters, snap.Copilot.Cost, snap.Copilot.CostRange, snap.Copilot.Speed, snap.Copilot.SpeedError), true
	case store.ProviderDroid, store.ProviderOMPPass:
		q := quotaOnlyState(snap, snap.Provider)
		return build(q.Meters, q.Cost, q.CostRange, q.Speed, q.SpeedError), true
	}
	return runway.CodexView{}, false
}

func resetForkCache(f *panelCacheQueryState) {
	if f.cancel != nil {
		f.cancel()
	}
	*f = panelCacheQueryState{generation: f.generation + 1}
}

func panelQuotaOnlyCache(c *ui.Context, l l10n.Localizer, _ runway.Snapshot, acts PanelActions, first *bool, st *panelState) {
	a := st.cacheOwner
	if a == nil {
		return
	}
	s := &st.cache.summary
	f := &st.forkCache
	shouldFallback := !s.task.Running && s.task.Err == nil && s.report != nil && s.report.Totals.InputTokens == 0
	if shouldFallback {
		fresh := f.query != nil && f.query.Custom == nil && f.query.Range == store.CostRangeCurrent &&
			f.day == s.day && a.cacheContextMatches(f) &&
			(f.task.Err != nil || f.report != nil && !f.loadedAt.IsZero() && time.Since(f.loadedAt) < cacheSummaryTTL)
		if !f.task.Running && !fresh && acts.QueryCache != nil {
			a.startCacheQuery(f, CostQuery{Range: store.CostRangeCurrent}, acts)
			f.day = s.day
		}
	}
	sectionBlock(c, first, func() {
		var refresh func()
		if acts.QueryCache != nil {
			refresh = func() {
				resetForkCache(f)
				a.startCacheSummary(acts)
			}
		}
		drawSectionHead(c, l, st, sectionSpec{
			title: tx(l, xCacheTitle), refreshing: s.task.Running || (shouldFallback && f.task.Running),
			refresh: refresh,
		})
		switch {
		case s.task.Running && s.report == nil:
			sectionEmpty(c, l, true)
		case s.task.Err != nil:
			ui.Text(c, detailErrorText(l, s.task.Err)).FontSize(fsCallout).TextColor(sys(c.Theme(), sysRed))
		case shouldFallback && f.task.Running:
			sectionEmpty(c, l, true)
		case shouldFallback && f.task.Err == nil && f.report != nil && f.report.Totals.InputTokens > 0 && f.day == s.day && a.cacheContextMatches(f):
			cacheSummaryContent(c, l, *f.report)
			dimText(c, l.Text(l10n.KeyQuotaOnlyCycleFallback))
		case s.report != nil:
			cacheSummaryContent(c, l, *s.report)
		default:
			calloutDim(c, tx(l, xCacheNoData))
		}
		if disclosureRow(c, nil, tx(l, xCacheViewDetails), true).Clicked() {
			st.detail = store.ModuleCacheAnalysis
		}
	})
}

func forkRefreshEverything(a *App, acts PanelActions) bool {
	prefs := a.settings.Prefs()
	p := prefs.SelectedProvider
	if !p.QuotaOnly() {
		return false
	}
	if acts.RefreshSection != nil {
		acts.RefreshSection(runway.SectionQuota)
		acts.RefreshSection(runway.SectionAPICost)
	}
	if prefs.ShowsCacheAnalysis && acts.QueryCache != nil {
		resetForkCache(&a.panelState.forkCache)
		a.startCacheSummary(acts)
		if a.panelState.detail == store.ModuleCacheAnalysis && !a.panelState.cache.detail.isToday() {
			a.startCacheDetail(a.panelState.cache.detail.queryValue(), acts)
		}
	}
	if a.panelState.detail == store.ModuleAPICost && a.panelState.cost.query != nil {
		a.startCostQuery(*a.panelState.cost.query, acts)
	}
	return true
}

func forkSyncsCacheSummary(p store.Provider) bool {
	return !p.QuotaOnly() || p == store.ProviderCopilot || p == store.ProviderDroid || p == store.ProviderOMPPass
}

// panelForkSpeed draws the speed analysis summary of Copilot or Droid.
func panelForkSpeed(c *ui.Context, l l10n.Localizer, snap runway.Snapshot, p store.Provider, r *speed.Report, errText string, acts PanelActions, first *bool, st *panelState) {
	snap.Provider = p
	busy := sectionRefreshing(snap, runway.SectionSpeed)
	title := tx(l, xSpeedTitle)
	info := speedInfo(l, r)
	if p == store.ProviderDroid {
		info = append(info, l.Text(l10n.KeyDroidSpeedInfo))
	}
	sectionBlock(c, first, func() {
		drawSectionHead(c, l, st, sectionSpec{
			title: title, refreshing: busy, refresh: sectionRefresh(acts, runway.SectionSpeed),
			info: &sectionInfo{id: string(p) + "-speed-info", help: title, body: popoverBody(c, l, st, title, info...)},
		})
		switch {
		case r != nil:
			speedSummary(c, l, st, *r, errText)
		case errText != "":
			ui.Text(c, errText).FontSize(fsCallout).TextColor(sys(c.Theme(), sysRed))
		default:
			sectionEmpty(c, l, busy)
		}
	})
}

func (a *App) forkDetailBody(c *ui.Context, l l10n.Localizer, prefs store.Preferences, snap runway.Snapshot) bool {
	if a.panelState.detail != store.ModuleSpeedAnalysis {
		return false
	}
	var (
		r     *speed.Report
		errTx string
		cache map[string]cachehit.Totals
	)
	p := prefs.SelectedProvider
	switch p {
	case store.ProviderCopilot:
		r, errTx, cache = snap.Copilot.Speed, snap.Copilot.SpeedError, snap.Copilot.SpeedSessionCache
	case store.ProviderDroid, store.ProviderOMPPass:
		q := quotaOnlyState(snap, p)
		r, errTx, cache = q.Speed, q.SpeedError, q.SpeedSessionCache
	default:
		return false
	}
	ui.Scroll(c.Key("panel-detail-scroll")).Grow(1).TrackScroll(&a.panelState.detailScroll).Children(func() {
		ui.Column(c).Padding(4, 0).Children(func() { forkSpeedDetail(c, l, p, r, errTx, cache) })
	})
	return true
}

func forkSpeedDetail(c *ui.Context, l l10n.Localizer, p store.Provider, r *speed.Report, errText string, cache map[string]cachehit.Totals) {
	switch {
	case r == nil && errText != "":
		ui.Text(c, errText).FontSize(fsBody).TextColor(sys(c.Theme(), sysRed))
		return
	case r == nil:
		calloutDim(c, l.Text(l10n.KeyNotLoaded)).FontSize(fsBody)
		return
	case r.Empty():
		calloutDim(c, tx(l, xSpeedEmpty)).FontSize(fsBody)
		speedError(c, errText)
		return
	}
	ui.Column(c).Gap(16).Children(func() {
		speedModelTable(c, l, r.Groups, !r.NoTTFT)
		quotaOnlySpeedSessionList(c, l, r.Sessions, cache, !r.NoTTFT)
		quotaOnlySpeedNote(c, l, p, *r, errText)
	})
}

func quotaOnlySpeedSessionList(c *ui.Context, l l10n.Localizer, list []speed.SessionStat, cache map[string]cachehit.Totals, ttft bool) {
	if len(list) == 0 {
		return
	}
	ui.Column(c).Gap(8).Children(func() {
		ui.Text(c, l.Text(l10n.KeyRecentSessions)).FontSize(fsHeadline).FontWeight(600)
		for _, s := range list {
			quotaOnlySpeedSessionCard(c, l, s, cache[s.ID], ttft)
		}
	})
}

func quotaOnlySpeedSessionCard(c *ui.Context, l l10n.Localizer, s speed.SessionStat, cache cachehit.Totals, ttft bool) {
	t := c.Theme()
	title := speedOneLine(s.Title)
	if title == "" {
		title = l.Text(l10n.KeyUnknown)
	}
	meta := speedSessionMeta(l, s)
	h, hasCache := cacheHealth(cache)
	cardColumn(c, surfaceSunkenKind, radiusCard).Children(func() {
		ui.Column(c).Gap(2).Padding(8, 10).Children(func() {
			ui.Text(c, title).FontSize(fsCallout).FontWeight(500).SingleLine().Ellipsis("…").Tooltip(title)
			if meta != "" || hasCache {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
					if meta != "" {
						ui.Text(c, meta).FontSize(fsCaption).TextColor(inkSecondary(t)).SingleLine().Ellipsis("…").Shrink(1)
					}
					if hasCache {
						prefix := tx(l, xSessionsCacheHitRate)
						if meta != "" {
							prefix = "· " + prefix
						}
						ui.Text(c, prefix).FontSize(fsCaption).TextColor(inkSecondary(t)).SingleLine().Shrink(0)
						pct := cachePercent(cache)
						if cache.MissingSamples > 0 {
							pct += " *"
						}
						ui.Text(c, pct).FontSize(fsCaption).FontWeight(600).FontFeatures("tnum").TextColor(healthInk(t, h)).SingleLine().Shrink(0).
							Tooltip(cacheRowRateHelp(l, cache))
					}
				})
			}
		})
		for _, g := range s.Groups {
			speedGroupRow(c, l, g, false, ttft)
		}
	})
}

func quotaOnlySpeedNote(c *ui.Context, l l10n.Localizer, p store.Provider, r speed.Report, errText string) {
	t := c.Theme()
	info := speedInfo(l, &r)
	if p == store.ProviderDroid {
		info = append(info, l.Text(l10n.KeyDroidSpeedInfo))
	}
	ui.Column(c).Gap(6).Children(func() {
		if !r.From.IsZero() && !r.To.IsZero() {
			dimText(c, tx(l, xSpeedRange, r.From.Local().Format(time.DateOnly), r.To.Local().Format(time.DateOnly)))
		}
		for _, text := range info {
			ui.Text(c, text).FontSize(fsCaption).TextColor(inkSecondary(t))
		}
		speedError(c, errText)
	})
}

// slimMeterRow is the secondary meter row of Droid: title, "N% used" and the
// used-share bar, then the reset when rs is set and the meter has one.
func slimMeterRow(c *ui.Context, l l10n.Localizer, m runway.Meter, now time.Time, rs *resetSwitch) {
	t := c.Theme()
	ui.Column(c).Gap(6).Padding(0, 0, 0, 8).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, m.Title).FontSize(fsCaption).FontWeight(600).TextColor(inkSecondary(t)).Grow(1).Basis(0)
			ui.Text(c, l10n.Format("%d%% %s", m.UsedPercent, l.Text(l10n.KeyUsed))).FontSize(fsCaption).FontWeight(600).FontFeatures("tnum").TextColor(healthInk(t, m.Health)).SingleLine()
		})
		usedBar(c, m)
		if rs != nil && m.HasReset() {
			ui.Row(c).Children(func() {
				ui.Spacer(c).Grow(1)
				resetLine(c, l, "reset", m.ResetsAt, now, *rs)
			})
		}
	})
}

const (
	// quotaOnlyMinExtrapolateExactPercent requires at least 2% usage on
	// fractional API percentages (e.g. Droid) before extrapolating a total,
	// avoiding small-sample jitter near 0%.
	quotaOnlyMinExtrapolateExactPercent = 2.0
	// quotaOnlyMinExtrapolateHighPrecisionPercent applies to 4-decimal
	// fractional readings (such as omp pass's usedFraction with 0.01% step).
	quotaOnlyMinExtrapolateHighPrecisionPercent = 0.1
	// quotaOnlyMinExtrapolateIntPercent requires at least 5% usage on
	// integer-only percentages, where ±0.5% rounding below 5% would introduce
	// >10% extrapolation error.
	quotaOnlyMinExtrapolateIntPercent = 5.0
	// quotaOnlyMaxUnpricedShare suppresses linear total extrapolation when
	// unpriced tokens reach at least 5% of window tokens, avoiding a
	// misleadingly low estimated total.
	quotaOnlyMaxUnpricedShare = 0.05
)

// quotaOnlySummaryLines builds the per-window cost and standard allowance
// rows under the quota meters, keeping each window's estimated line paired
// with its nominal standard allowance line when present.
func quotaOnlySummaryLines(l l10n.Localizer, meters []runway.Meter, costs []runway.QuotaOnlyWindowCost, allowances []runway.QuotaOnlyWindowAllowance, showsCost bool) []runway.DetailLine {
	if len(meters) == 0 || ((!showsCost || len(costs) == 0) && len(allowances) == 0) {
		return nil
	}
	var lines []runway.DetailLine
	for _, m := range meters {
		if m.Source != runway.SourceStandard || m.WindowMinutes <= 0 {
			continue
		}
		if showsCost && len(costs) > 0 && m.HasReset() {
			if wc, ok := findWindowCost(costs, m.Source, m.WindowMinutes); ok {
				lines = append(lines, formatQuotaOnlyCostLine(l, m, wc))
			}
		}
		if len(allowances) > 0 {
			if wa, ok := findWindowAllowance(allowances, m.Source, m.WindowMinutes); ok {
				lines = append(lines, runway.DetailLine{
					Title: m.Title + " · " + l.Text(l10n.KeyQuotaOnlyStandard),
					Value: quotaOnlyMoney(wa.UsedCents) + " / " + quotaOnlyMoney(wa.TotalCents),
				})
			}
		}
	}
	return lines
}

// quotaOnlyCostLines formats per-window local API-equivalent costs as
// "used / estimated_total · Estimated" rows. Extrapolation uses the exact
// fractional percentage when available and degrades to "used · partial" when
// the percentage is too small or unpriced tokens are significant.
func quotaOnlyCostLines(l l10n.Localizer, meters []runway.Meter, costs []runway.QuotaOnlyWindowCost) []runway.DetailLine {
	return quotaOnlySummaryLines(l, meters, costs, nil, true)
}

func formatQuotaOnlyCostLine(l l10n.Localizer, m runway.Meter, wc runway.QuotaOnlyWindowCost) runway.DetailLine {
	if !wc.Priced {
		val := quotaOnlyUSD(decimal.Zero)
		if wc.Partial {
			val = l.Pricing("unpriced")
		}
		return runway.DetailLine{
			Title: m.Title + " · " + l.Text(l10n.KeyUsed),
			Value: val,
		}
	}
	if totalCents, ok := quotaOnlyExtrapolatedTotalCents(m, wc); ok {
		val := quotaOnlyUSD(wc.USD) + " / " + quotaOnlyMoney(totalCents) + " · " + l.Text(l10n.KeyQuotaOnlyEstimated)
		if wc.Partial {
			val += " · " + l.Pricing("partial")
		}
		return runway.DetailLine{Title: m.Title, Value: val}
	}
	val := quotaOnlyUSD(wc.USD)
	if wc.Partial {
		val += " · " + l.Pricing("partial")
	}
	return runway.DetailLine{
		Title: m.Title + " · " + l.Text(l10n.KeyUsed),
		Value: val,
	}
}

func quotaOnlyExtrapolatedTotalCents(m runway.Meter, wc runway.QuotaOnlyWindowCost) (int64, bool) {
	if wc.USD.Sign() <= 0 || quotaOnlySuppressPartialExtrapolation(wc) {
		return 0, false
	}
	usedPct := float64(m.UsedPercent)
	minPct := quotaOnlyMinExtrapolateIntPercent
	if wc.HasExactPercent {
		usedPct = min(100, max(0, wc.UsedPercentExact))
		minPct = quotaOnlyMinExtrapolateExactPercent
		if wc.HighPrecisionPercent {
			minPct = quotaOnlyMinExtrapolateHighPrecisionPercent
		}
	}
	if usedPct < minPct || usedPct <= 0 {
		return 0, false
	}
	usdFloat, err := strconv.ParseFloat(wc.USD.String(), 64)
	if err != nil || usdFloat <= 0 || math.IsNaN(usdFloat) || math.IsInf(usdFloat, 0) {
		return 0, false
	}
	totalCentsFloat := math.Round(usdFloat * 100 / (usedPct / 100))
	if math.IsNaN(totalCentsFloat) || math.IsInf(totalCentsFloat, 0) || totalCentsFloat <= 0 || totalCentsFloat >= float64(math.MaxInt64/2) {
		return 0, false
	}
	return int64(totalCentsFloat), true
}

func quotaOnlySuppressPartialExtrapolation(wc runway.QuotaOnlyWindowCost) bool {
	if !wc.Partial {
		return false
	}
	totalTokens := wc.PricedTokens + wc.UnpricedTokens
	if totalTokens <= 0 {
		return true
	}
	return float64(wc.UnpricedTokens)/float64(totalTokens) >= quotaOnlyMaxUnpricedShare
}

func findWindowCost(costs []runway.QuotaOnlyWindowCost, source runway.MeterSource, minutes int) (runway.QuotaOnlyWindowCost, bool) {
	for _, wc := range costs {
		if wc.Source == source && wc.WindowMinutes == minutes {
			return wc, true
		}
	}
	return runway.QuotaOnlyWindowCost{}, false
}

func findWindowAllowance(allowances []runway.QuotaOnlyWindowAllowance, source runway.MeterSource, minutes int) (runway.QuotaOnlyWindowAllowance, bool) {
	for _, wa := range allowances {
		if wa.Source == source && wa.WindowMinutes == minutes {
			return wa, true
		}
	}
	return runway.QuotaOnlyWindowAllowance{}, false
}

func quotaOnlyMoney(cents int64) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }

func quotaOnlyUSD(v decimal.Decimal) string {
	f, _ := strconv.ParseFloat(v.String(), 64)
	cents := int64(math.Round(f * 100))
	if cents < 0 {
		cents = 0
	}
	return quotaOnlyMoney(cents)
}

// quotaOnlyEmptyState explains why there is no reading and links the guide
// that sets the client up.
func quotaOnlyEmptyState(c *ui.Context, l l10n.Localizer, p store.Provider, q runway.QuotaOnlyState) {
	t := c.Theme()
	title, detail, icon, tint := quotaOnlyEmptyCopy(l, p, q)
	cardColumn(c, surfaceSunkenKind, radiusCard).Gap(7).Padding(12).Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, icon).Size(13, 13).TextColor(tint(t))
			ui.Text(c, title).FontSize(fsCallout).FontWeight(600).TextColor(tint(t))
		})
		if detail != "" {
			dimText(c, detail)
		}
		if q.Availability != runway.QuotaOnlyNotInstalled && q.Availability != runway.QuotaOnlyNotLoggedIn {
			return
		}
		if linkButton(c, l.Text(quotaOnlyOpenGuideKey(p))).Clicked() {
			c.OpenURL(quotaOnlyInstallGuideURL(p))
		}
	})
}

func quotaOnlyEmptyCopy(l l10n.Localizer, p store.Provider, q runway.QuotaOnlyState) (title, detail string, icon *ui.SVG, tint func(*ui.Theme) ui.Color) {
	secondary := func(t *ui.Theme) ui.Color { return inkSecondary(t) }
	warn := func(t *ui.Theme) ui.Color { return sys(t, sysOrange) }
	hint := l.Text(quotaOnlyInstallHintKey(p))
	switch q.Availability {
	case runway.QuotaOnlyLoading:
		return l.Text(l10n.KeyQuotaOnlyRefreshing), "", icRefresh, secondary
	case runway.QuotaOnlyReady:
		return l.Text(l10n.KeyQuotaOnlyNoData), "", icUsers, secondary
	case runway.QuotaOnlyNotInstalled:
		return q.LastError, hint, icTerminal, secondary
	case runway.QuotaOnlyNotLoggedIn:
		return q.LastError, hint, icUsers, secondary
	case runway.QuotaOnlyReauthRequired:
		return q.LastError, "", icKey, warn
	case runway.QuotaOnlyNoSubscription, runway.QuotaOnlyUnsupported:
		return q.LastError, "", icKey, secondary
	}
	title = q.LastError
	if title == "" {
		title = l.Text(l10n.KeyQuotaOnlyRefreshFailed)
	}
	return title, "", icAlert, warn
}

// quotaOnlyDetailsBody is the quota details popover.
func quotaOnlyDetailsBody(c *ui.Context, l l10n.Localizer, st *panelState, lines []runway.DetailLine) func() {
	t := c.Theme()
	return func() {
		ui.Text(c, l.Text(l10n.KeyQuotaOnlyDetails)).FontSize(fsTitle3).FontWeight(600)
		cardColumn(c, surfaceSunkenKind, radiusCard).Children(func() {
			for i, line := range lines {
				tableRowRule(c, i == 0)
				ui.Row(c).Gap(10).Padding(7, 10).Children(func() {
					ui.Text(c, line.Title).FontSize(fsCallout).TextColor(inkSecondary(t)).Grow(1).Basis(0)
					ui.Text(c, line.Value).FontSize(fsCallout).FontFeatures("tnum").TextAlign(ui.End)
				})
			}
		})
		ui.Row(c).Children(func() {
			ui.Spacer(c).Grow(1)
			if PillButton(c, nil, l.Text(l10n.KeyOk), false).Clicked() {
				st.info = ""
			}
		})
	}
}

// quotaOnlyIdentity is the signed-in name, else the email, masked in privacy
// mode; "" without a login.
func quotaOnlyIdentity(prefs store.Preferences, q runway.QuotaOnlyState) string {
	name := q.Name
	if name == "" {
		name = q.Email
	}
	if name == "" {
		return ""
	}
	return accountPrivate(prefs.AccountPrivacyModeEnabled, name)
}

func quotaOnlySignedOutKey(p store.Provider) l10n.Key {
	if p == store.ProviderOMPPass {
		return l10n.KeyOMPPassNotLoggedIn
	}
	return l10n.KeyDroidNotLoggedIn
}

// quotaOnlyIdentityRow shows the account and the plan, like Copilot's row:
// there is no account library behind it.
func quotaOnlyIdentityRow(c *ui.Context, l l10n.Localizer, prefs store.Preferences, q runway.QuotaOnlyState, p store.Provider) {
	ui.Row(c).Gap(8).Padding(8, 0, 0, 0).AlignItems(ui.Center).Children(func() {
		name := quotaOnlyIdentity(prefs, q)
		switch {
		case !prefs.MonitoringEnabled(p):
			name = l.Text(providerKey(p))
		case name == "":
			name = l.Text(quotaOnlySignedOutKey(p))
		}
		ui.Text(c, name).FontSize(fsCallout).Grow(1).Basis(0).SingleLine().Ellipsis("…")
		if q.Plan != "" {
			runwayTagPadded(c, q.Plan, toneNeutral, 1, 5)
		}
	})
}

// compactSettingsTabs is the most provider tabs a settings row names at its
// minimum width.
const compactSettingsTabs = 6

// providerTabLabelsSelected names every tab while they fit; beyond that only
// the selected one keeps its name and the others show their logo, whose
// accessible name and tooltip stay the brand name.
func providerTabLabelsSelected(l l10n.Localizer, providers []store.Provider, selected int) []string {
	labels := providerLabels(l, providers)
	if len(providers) <= compactSettingsTabs {
		return labels
	}
	for i := range labels {
		if i != selected {
			labels[i] = ""
		}
	}
	return labels
}

// Droid and omp pass follow Copilot in the account tabs.
func quotaOnlyAccountKind(p store.Provider) int {
	if p == store.ProviderOMPPass {
		return len(store.Providers()) + 2
	}
	return len(store.Providers()) + 1
}

// renderQuotaOnlyAccountsPage renders the Droid or omp pass account tab: the
// monitoring switch and the current login, read-only.
func renderQuotaOnlyAccountsPage(c *ui.Context, u *settingsUI, f *accountForm, rt *liveApp) bool {
	var p store.Provider
	switch f.kind {
	case quotaOnlyAccountKind(store.ProviderDroid):
		p = store.ProviderDroid
	case quotaOnlyAccountKind(store.ProviderOMPPass):
		p = store.ProviderOMPPass
	default:
		return false
	}
	s, prefs, l := u.s, u.s.Prefs(), u.L()
	q := quotaOnlyState(rt.svc.Snapshot(), p)
	settingsGroup(c, l.Text(providerKey(p)), "", nil, func(row rowFunc) {
		row(l.Text(quotaOnlyEnableKey(p)), l.Text(quotaOnlyHintKey(p)), func() {
			if v, ok := toggle(c, string(p)+"-monitor", l.Text(quotaOnlyEnableKey(p)), prefs.MonitoringEnabled(p), s.ReadOnly()); ok {
				s.SetQuotaOnlyMonitoring(p, v)
			}
		})
	})
	if !prefs.MonitoringEnabled(p) {
		return true
	}
	e := externalAccount{
		name: q.Name, email: q.Email, plan: q.Plan, empty: runway.QuotaOnlyStatusText(l, q, time.Now()),
		meters: q.Meters, details: q.Details, updated: q.UpdatedAt,
	}
	if q.Availability != runway.QuotaOnlyReady {
		e.warning = q.LastError
	}
	externalAccountList(c, u, p, e, q.Refreshing, func() { rt.svc.RefreshQuotaOnly(p, true) }, func() {
		if q.Refreshing && q.Availability == runway.QuotaOnlyLoading {
			externalAccountEmpty(c, e)
			return
		}
		quotaOnlyEmptyState(c, l, p, q)
	})
	return true
}
