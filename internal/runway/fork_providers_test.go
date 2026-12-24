package runway

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/licoy/quosparr/internal/store"
)

// forkGemini embeds the upstream interface so methods upstream adds later do
// not break compilation; only the methods this test exercises are defined.
type forkGemini struct{ GeminiProvider }

func (*forkGemini) State(time.Time) GeminiState {
	return GeminiState{Availability: GeminiReady, Meters: []Meter{{Source: SourceStandard, WindowMinutes: FiveHourMinutes, RemainingPercent: 67}}}
}
func (*forkGemini) Refresh(context.Context, GeminiRefreshMode) error { return nil }
func (*forkGemini) RefreshLocal(context.Context) error               { return nil }
func (*forkGemini) SetOnChange(func())                               {}

// Shared wiring must retain both the upstream provider and the fork's
// quota-only providers when their adjacent initialization blocks change.
func TestForkProvidersCoexistWithGemini(t *testing.T) {
	s, _ := newService(t, newFake(t), func(o *Options) {
		o.Gemini = &forkGemini{}
		o.Copilot = &fakeCopilot{}
		o.Droid = &fakeQuotaOnly{state: QuotaOnlyState{Availability: QuotaOnlyReady}}
	})
	p := s.Preferences()
	p.SelectedProvider = store.ProviderGemini
	s.SetPreferences(p)
	settle(t, s)
	snap := s.Snapshot()
	if snap.Gemini.Availability != GeminiReady || snap.Copilot.Availability != CopilotReady || snap.Droid.Availability != QuotaOnlyReady {
		t.Fatal("snapshot lost an upstream or fork provider")
	}
	if len(snap.StatusBar.Components) != 1 || snap.StatusBar.Components[0].Cells[0].Percent != "67%" {
		t.Fatal("Gemini status bar lost its provider state")
	}
}

type forkCopilotProbe struct {
	fakeCopilot
	state CopilotState
}

func (c *forkCopilotProbe) State(time.Time) CopilotState { return c.state }

func TestForkRefreshKeepsAuthorizationAndForceBoundaries(t *testing.T) {
	copilot := &fakeCopilot{}
	droid := &fakeQuotaOnly{state: QuotaOnlyState{Availability: QuotaOnlyReady}}
	s, _ := newService(t, newFake(t), func(o *Options) {
		o.Copilot, o.Droid = copilot, droid
		o.Preferences.CopilotMonitoringEnabled = true
		o.Preferences.DroidMonitoringEnabled = true
	})
	refreshAll(t, s)
	if copilot.count.Load() != 1 || len(droid.calls()) != 1 || droid.calls()[0] {
		t.Fatal("full refresh changed fork refresh semantics")
	}
}

func TestForkQuotaResetKeepsProviderSemantics(t *testing.T) {
	now := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	after := now.Add(-time.Hour)
	meters := []Meter{
		{ResetsAt: now.Add(time.Hour)},
		{ResetsAt: now.Add(-500 * time.Millisecond)},
		{ResetsAt: now.Add(-2 * time.Minute)},
		{ResetsAt: now.Add(-3 * time.Minute)},
	}
	for _, enabled := range []bool{false, true} {
		for _, stale := range []bool{false, true} {
			t.Run(fmt.Sprintf("copilot/enabled=%t/stale=%t", enabled, stale), func(t *testing.T) {
				s, _ := newService(t, newFake(t), func(o *Options) {
					o.Copilot = &forkCopilotProbe{state: CopilotState{Meters: meters, Stale: stale}}
					o.Preferences.SelectedProvider = store.ProviderCopilot
					o.Preferences.CopilotMonitoringEnabled = enabled
				})
				var want time.Time
				if enabled && !stale {
					want = now.Add(-3 * time.Minute)
				}
				if got := s.NextDueQuotaReset(after, now); !got.Equal(want) {
					t.Fatalf("due reset = %v, want %v", got, want)
				}
			})
		}
	}
}
