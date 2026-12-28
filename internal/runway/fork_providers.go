package runway

import (
	"context"
	"time"

	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/store"
)

// ForkProviders groups the fork's quota-only sources without adding them to
// upstream's account providers. Their refreshes never initiate authorization.
type ForkProviders struct {
	Copilot CopilotProvider
	Droid   QuotaOnlyProvider
	OMPPass QuotaOnlyProvider
}

// ForkSnapshot carries the fork's immutable views in snapshots and compact
// status inputs. Each source owns the same read-only slice contract as before.
type ForkSnapshot struct {
	Copilot CopilotState
	Droid   QuotaOnlyState
	OMPPass QuotaOnlyState
}

func (s *Service) initForkProviders() {
	if c := s.opts.Copilot; c != nil {
		c.SetOnChange(s.publish)
	}
	if q := s.opts.Droid; q != nil {
		q.SetOnChange(s.publish)
	}
	if q := s.opts.OMPPass; q != nil {
		q.SetOnChange(s.publish)
	}
}

func (s *Service) fillForkSnapshotLocked(snap *Snapshot, in *StatusInputs, now time.Time) {
	if c := s.opts.Copilot; c != nil {
		snap.Copilot = c.State(now)
	}
	if q := s.opts.Droid; q != nil {
		snap.Droid = q.State(now)
	}
	if q := s.opts.OMPPass; q != nil {
		snap.OMPPass = q.State(now)
	}
	in.ForkSnapshot = snap.ForkSnapshot
}

type forkQuotaWanted struct{ copilot, droid, ompPass bool }

// Called under s.mu alongside the upstream provider selection. Capturing both
// sides of a preference update preserves the newly-visible refresh semantics.
func (s *Service) forkQuotaWantedLocked() forkQuotaWanted {
	return forkQuotaWanted{
		copilot: s.quotaWantedLocked(store.ProviderCopilot),
		droid:   s.quotaWantedLocked(store.ProviderDroid),
		ompPass: s.quotaWantedLocked(store.ProviderOMPPass),
	}
}

func (s *Service) refreshForkPreferences(old, next store.Preferences, before, after forkQuotaWanted) {
	if !before.copilot && after.copilot || next.CopilotMonitoringEnabled && (old.CopilotSource != next.CopilotSource || old.CopilotAccountID != next.CopilotAccountID) {
		s.RefreshCopilot(false)
	}
	if !before.droid && after.droid {
		s.RefreshQuotaOnly(store.ProviderDroid, false)
	}
	if !before.ompPass && after.ompPass {
		s.RefreshQuotaOnly(store.ProviderOMPPass, false)
	}
	costOn := next.ShowsCostSummary && !old.ShowsCostSummary
	speedOn := next.ShowsSpeedAnalysis && !old.ShowsSpeedAnalysis
	if costOn || speedOn {
		switch next.SelectedProvider {
		case store.ProviderDroid:
			s.RefreshQuotaOnlyLocal(store.ProviderDroid)
		case store.ProviderOMPPass:
			s.RefreshQuotaOnlyLocal(store.ProviderOMPPass)
		case store.ProviderCopilot:
			s.RefreshCopilotLocal()
		}
	}
}

func (s *Service) refreshForkQuota(ctx context.Context, wanted forkQuotaWanted) {
	if c := s.opts.Copilot; c != nil && wanted.copilot {
		_ = c.Refresh(ctx, false)
	}
	if q := s.opts.Droid; q != nil && wanted.droid {
		_ = q.Refresh(ctx, false)
	}
	if q := s.opts.OMPPass; q != nil && wanted.ompPass {
		_ = q.Refresh(ctx, false)
	}
}

func (s *Service) refreshForkQuotaSection() {
	// A running full refresh already covers the fork providers.
	s.mu.Lock()
	busy := s.allBusy
	s.mu.Unlock()
	if busy {
		return
	}
	// Copilot has its own explicit section action and the scheduled full refresh.
	s.RefreshQuotaOnly(store.ProviderDroid, false)
	s.RefreshQuotaOnly(store.ProviderOMPPass, false)
}

func (s *Service) forkDueResetLocked(after, now time.Time) (time.Time, bool) {
	var meters []Meter
	switch s.prefs.SelectedProvider {
	case store.ProviderCopilot:
		if s.opts.Copilot != nil && s.prefs.CopilotMonitoringEnabled {
			meters = s.opts.Copilot.State(now).LiveMeters()
		}
	case store.ProviderDroid, store.ProviderOMPPass:
		p := s.prefs.SelectedProvider
		if q := s.quotaOnly(p); q != nil && s.prefs.MonitoringEnabled(p) {
			meters = q.State(now).Meters
		}
	default:
		return time.Time{}, false
	}
	var due time.Time
	for _, m := range meters {
		r := m.ResetsAt
		if r.After(after) && now.Sub(r) >= time.Second && (due.IsZero() || r.Before(due)) {
			due = r
		}
	}
	return due, true
}

func (s *Service) nextDueProviderResetLocked(after, now time.Time) time.Time {
	if reset, handled := s.forkDueResetLocked(after, now); handled {
		return reset
	}
	return s.nextDueResetLocked(after, now)
}

// The status item dispatch of the fork's providers, consulted before the
// upstream switches; ok is false for an upstream provider.

func forkStatusText(lc l10n.Localizer, in StatusInputs, p store.Provider) (string, bool) {
	switch p {
	case store.ProviderCopilot:
		return CopilotStatusText(lc, in.Copilot), true
	case store.ProviderDroid:
		return QuotaOnlyStatusText(lc, in.Droid, in.Now), true
	case store.ProviderOMPPass:
		return QuotaOnlyStatusText(lc, in.OMPPass, in.Now), true
	}
	return "", false
}

func forkMeters(in StatusInputs, p store.Provider) ([]Meter, bool) {
	switch p {
	case store.ProviderCopilot:
		return in.Copilot.LiveMeters(), true
	case store.ProviderDroid:
		return in.Droid.Meters, true
	case store.ProviderOMPPass:
		return in.OMPPass.Meters, true
	}
	return nil, false
}

func forkPreferred(p store.Provider) ([]int, bool) {
	switch p {
	case store.ProviderCopilot:
		return nil, true
	case store.ProviderDroid, store.ProviderOMPPass:
		return quotaOnlyPreferredWindows, true
	}
	return nil, false
}

func forkStatusKey(p store.Provider) (l10n.Key, bool) {
	switch p {
	case store.ProviderCopilot:
		return l10n.KeyProviderCopilot, true
	case store.ProviderDroid:
		return l10n.KeyProviderDroid, true
	case store.ProviderOMPPass:
		return l10n.KeyProviderOMPPass, true
	}
	return "", false
}
