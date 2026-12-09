package app

import (
	"runtime"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/runway"
	"github.com/licoy/quosparr/internal/store"
)

const cursorUsageURL = "https://cursor.com/dashboard?tab=usage"

func cursorIdentityRow(c *ui.Context, l l10n.Localizer, p store.Preferences, s runway.CursorState) {
	ui.Row(c).Gap(8).Padding(8, 0, 0, 0).Children(func() {
		name := s.Email
		if name == "" {
			name = l.Text(l10n.KeyProviderCursor)
		}
		ui.Text(c, accountPrivate(p.AccountPrivacyModeEnabled, name)).FontSize(fsCallout).Grow(1).Basis(0).SingleLine().Ellipsis("…")
		if s.Plan != "" {
			runwayTagPadded(c, s.Plan, toneNeutral, 1, 5)
		}
	})
}

func panelCursorQuota(c *ui.Context, l l10n.Localizer, p store.Preferences, s runway.CursorState, acts PanelActions, first *bool, st *panelState) {
	sectionBlock(c, first, func() {
		spec := sectionSpec{title: l.Text(l10n.KeyProviderCursor), refreshing: s.Refreshing}
		if p.CursorMonitoringEnabled {
			spec.refresh = sectionRefresh(acts, runway.SectionQuota)
		}
		drawSectionHead(c, l, st, spec)
		if !p.CursorMonitoringEnabled {
			dimText(c, l.Text(l10n.KeyCursorReadOnlyHint))
			if accentButton(c, icPlug, l.Text(l10n.KeyCursorEnable), acts.SetCursorMonitoring == nil).Clicked() && acts.SetCursorMonitoring != nil {
				acts.SetCursorMonitoring(true)
			}
			return
		}
		if s.Stale {
			dimText(c, l.Text(l10n.KeyCursorStale))
		}
		cursorAuthorizationButton(c, l, s, acts.AuthorizeCursor)
		ui.Column(c).Gap(12).Children(func() {
			for _, m := range s.Meters {
				quotaRow(c.Key("cursor-pool-"+m.Title), l, m, time.Now(), false, quotaView{reset: st.resetSwitch(p.QuotaResetTimeFormat), mode: p.QuotaDisplayMode})
			}
			for _, line := range s.Lines {
				quotaLineRow(c, line)
			}
		})
		if len(s.Meters) == 0 && len(s.Lines) == 0 && s.LastError == "" {
			sectionEmpty(c, l, s.Refreshing)
		}
		if !s.UpdatedAt.IsZero() {
			dimText(c, l.Text(l10n.KeyLastUpdated)+" · "+s.UpdatedAt.In(time.Local).Format("2006-01-02 15:04:05"))
		}
		if linkButton(c, l.Text(l10n.KeyCursorOpenUsage)).Clicked() {
			c.OpenURL(cursorUsageURL)
		}
	})
}

func (u *settingsUI) cursorGroup(c *ui.Context) {
	s, l := u.s, u.L()
	settingsGroup(c, l.Text(l10n.KeyProviderCursor), "", nil, func(row rowFunc) {
		row(l.Text(l10n.KeyCursorEnable), l.Text(l10n.KeyCursorReadOnlyHint), func() {
			if v, ok := toggle(c, "cursor-monitor", l.Text(l10n.KeyCursorEnable), s.Prefs().CursorMonitoringEnabled, s.ReadOnly()); ok {
				s.SetCursorMonitoringEnabled(v)
			}
		})
		if runtime.GOOS == "darwin" {
			row(l.CursorAuthorization("permanent"), l.CursorAuthorization("rememberHint"), func() {
				p := s.Prefs()
				if v, ok := toggle(c, "cursor-remember-authorization", l.CursorAuthorization("permanent"), p.CursorRememberAuthorization, s.ReadOnly() || (!p.CursorMonitoringEnabled && !p.CursorRememberAuthorization)); ok {
					if !v {
						s.SetCursorRememberAuthorization(false)
					} else if rt := currentRuntime(); rt != nil {
						rt.requestCursorAuthorization(s)
					}
				}
			})
		}
	})
}

func renderCursorAccount(c *ui.Context, u *settingsUI, s runway.CursorState, refresh func(), authorize func()) {
	u.cursorGroup(c)
	p, l := u.s.Prefs(), u.L()
	if !p.CursorMonitoringEnabled {
		return
	}
	e := externalAccount{
		email: s.Email, plan: s.Plan, warning: s.LastError, empty: runway.CursorStatusText(l, s),
		meters: s.LiveMeters(), details: s.Lines, updated: s.UpdatedAt,
	}
	if e.warning == "" && s.Stale {
		e.warning = l.Text(l10n.KeyCursorStale)
	}
	externalAccountList(c, u, store.ProviderCursor, e, s.Refreshing, func() {
		if refresh != nil {
			refresh()
		}
	}, func() { externalAccountEmpty(c, e) })
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		cursorAuthorizationButton(c, l, s, authorize)
		if linkButton(c, l.Text(l10n.KeyCursorOpenUsage)).Clicked() {
			c.OpenURL(cursorUsageURL)
		}
	})
}

func quotaLineRow(c *ui.Context, line runway.DetailLine) {
	ui.Row(c).Gap(8).Children(func() {
		ui.Text(c, line.Title).FontSize(fsCaption).Grow(1).Basis(0)
		ui.Text(c, line.Value).FontSize(fsCaption).FontFeatures("tnum")
	})
}

func cursorAuthorizationButton(c *ui.Context, l l10n.Localizer, s runway.CursorState, authorize func()) {
	if !s.NeedsAuthorization {
		return
	}
	if accentButton(c, icPlug, l.CursorAuthorization("action"), s.Refreshing || authorize == nil).Clicked() && authorize != nil {
		authorize()
	}
}
