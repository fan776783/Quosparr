package runway

import (
	"context"
	"time"

	"github.com/licoy/quosparr/internal/cachehit"
	"github.com/licoy/quosparr/internal/l10n"
	"github.com/licoy/quosparr/internal/speed"
	"github.com/licoy/quosparr/internal/store"
	"github.com/licoy/quosparr/internal/usage"
	"github.com/licoy/quosparr/internal/usage/decimal"
)

// quotaOnlyPreferredWindows put the shortest standard window of Droid first.
var quotaOnlyPreferredWindows = []int{FiveHourMinutes, WeeklyMinutes}

// QuotaOnlyAvailability is the state of Droid.
type QuotaOnlyAvailability int

// QuotaOnlyAvailability values.
const (
	QuotaOnlyDisabled QuotaOnlyAvailability = iota
	QuotaOnlyLoading
	QuotaOnlyReady
	QuotaOnlyNotInstalled
	QuotaOnlyNotLoggedIn
	// QuotaOnlyReauthRequired: the login expired or was rejected; the
	// provider's own client has to renew it.
	QuotaOnlyReauthRequired
	QuotaOnlyNoSubscription
	// QuotaOnlyUnsupported: the login is of a kind without a subscription
	// quota.
	QuotaOnlyUnsupported
	QuotaOnlyRateLimited
	QuotaOnlyFailed
)

// QuotaOnlyWindowCost is the local API-equivalent cost inside one quota window.
type QuotaOnlyWindowCost struct {
	Source         MeterSource // identifies the meter together with WindowMinutes
	WindowMinutes  int
	USD            decimal.Decimal
	Priced         bool // at least one event priced
	Partial        bool // some tokens unpriced
	PricedTokens   int64
	UnpricedTokens int64
	// UsedPercentExact is the unrounded window percentage when the provider
	// reports a fractional value (such as Droid's /api/billing/limits).
	UsedPercentExact float64
	// HasExactPercent reports whether UsedPercentExact comes from a
	// fractional API reading rather than an integer meter percentage.
	HasExactPercent bool
	// HighPrecisionPercent reports a 4-decimal fractional reading (such as
	// omp pass's usedFraction with 0.01% step), enabling extrapolation at
	// lower percentages.
	HighPrecisionPercent bool
}

// QuotaOnlyWindowAllowance is the nominal plan allowance for one quota window.
type QuotaOnlyWindowAllowance struct {
	Source        MeterSource
	WindowMinutes int
	UsedCents     int64
	TotalCents    int64
}

// QuotaOnlyState is the view of Droid or omp pass. It holds no credential
// material; a failed refresh keeps the last reading.
type QuotaOnlyState struct {
	Availability QuotaOnlyAvailability
	// Name and Email identify the signed-in account, "" when unknown.
	Name, Email string
	// Plan is the subscription name, "" when unknown.
	Plan      string
	UpdatedAt time.Time
	// Meters are the quota bars, the standard windows first.
	Meters []Meter
	// Details are the extra rows of the info popover.
	Details          []DetailLine
	WindowCosts      []QuotaOnlyWindowCost
	WindowAllowances []QuotaOnlyWindowAllowance
	Cost        *usage.Summary
	CostRange   store.CostRange
	// Speed is the model speed of the recent sessions, nil until read;
	// SpeedError is the error of its last scan.
	Speed             *speed.Report
	SpeedError        string
	SpeedSessionCache map[string]cachehit.Totals
	LastError         string
	Refreshing        bool
}

// QuotaOnlyProvider follows the lock rules of ClaudeProvider.
type QuotaOnlyProvider interface {
	State(time.Time) QuotaOnlyState
	Refresh(context.Context, bool) error
	SetOnChange(func())
}

// QuotaOnlyLocalProvider is optionally implemented by a QuotaOnlyProvider
// that scans local session usage for API-equivalent cost.
type QuotaOnlyLocalProvider interface {
	RefreshLocal(context.Context) error
}

func (s *Service) quotaOnly(p store.Provider) QuotaOnlyProvider {
	switch p {
	case store.ProviderDroid:
		return s.opts.Droid
	case store.ProviderOMPPass:
		return s.opts.OMPPass
	}
	return nil
}

// RefreshQuotaOnly refreshes Droid while its monitoring is on; a non-forced
// refresh also needs the provider to be shown.
func (s *Service) RefreshQuotaOnly(p store.Provider, force bool) <-chan struct{} {
	s.mu.Lock()
	q := s.quotaOnly(p)
	wanted := s.prefs.MonitoringEnabled(p) && (force || s.quotaWantedLocked(p))
	s.mu.Unlock()
	if q == nil || !wanted {
		return closedChan()
	}
	return s.run(func() { _ = q.Refresh(s.root, force); s.publish() })
}

// RefreshQuotaOnlyLocal refreshes local session cost for Droid or Devin when
// monitoring is on, falling back to RefreshQuotaOnly if the provider does not
// implement QuotaOnlyLocalProvider.
func (s *Service) RefreshQuotaOnlyLocal(p store.Provider) <-chan struct{} {
	s.mu.Lock()
	q := s.quotaOnly(p)
	wanted := s.prefs.MonitoringEnabled(p)
	s.mu.Unlock()
	if q == nil || !wanted {
		return closedChan()
	}
	local, ok := q.(QuotaOnlyLocalProvider)
	if !ok {
		return s.RefreshQuotaOnly(p, true)
	}
	return s.run(func() { _ = local.RefreshLocal(s.root); s.publish() })
}

// QuotaOnlyStatusText is the status text of Droid or Devin: the countdown or
// remaining percentage of the preferred standard meter, else the state.
func QuotaOnlyStatusText(lc l10n.Localizer, g QuotaOnlyState, now time.Time) string {
	m, ok := PrimaryStandardMeter(g.Meters, quotaOnlyPreferredWindows)
	if !ok {
		switch g.Availability {
		case QuotaOnlyDisabled:
			return lc.Text(l10n.KeyQuotaOnlyOff)
		case QuotaOnlyNotLoggedIn, QuotaOnlyReauthRequired:
			return lc.Text(l10n.KeyStatusLogin)
		case QuotaOnlyLoading:
			return lc.Text(l10n.KeyStatusWait)
		case QuotaOnlyReady:
			return lc.Text(l10n.KeyStatusUnknown)
		}
		return lc.Text(l10n.KeyStatusError)
	}
	if m.HasReset() {
		return DurationLocalized(m.ResetsAt.Sub(now).Seconds(), lc.Language(), false)
	}
	return percentText(m)
}
