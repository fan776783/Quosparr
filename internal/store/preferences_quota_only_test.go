package store

import (
	"slices"
	"strings"
	"testing"
)

func TestQuotaOnlyPreferencesRoundTrip(t *testing.T) {
	p := DefaultPreferences()
	if p.MonitoringEnabled(ProviderDroid) || p.MonitoringEnabled(ProviderCopilot) || !p.MonitoringEnabled(ProviderCodex) {
		t.Fatal("Droid and Copilot must be opt-in")
	}
	p.DroidMonitoringEnabled = true
	p.SelectedProvider = ProviderDroid
	p.PanelProviders = []Provider{ProviderDroid, ProviderCopilot}
	data, err := EncodePreferences(p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodePreferences(data)
	if err != nil || !back.DroidMonitoringEnabled || back.SelectedProvider != ProviderDroid ||
		!slices.Equal(back.DisplayPanelSelection(), []Provider{ProviderCopilot, ProviderDroid}) {
		t.Fatalf("round trip: %+v %v", back.QuotaOnlyPreferences, err)
	}
	for _, provider := range []Provider{ProviderCopilot, ProviderDroid} {
		if slices.Contains(Providers(), provider) || !provider.QuotaOnly() || !slices.Contains(DisplayProviders(), provider) {
			t.Fatalf("%s catalog membership", provider)
		}
	}
	off, _ := EncodePreferences(DefaultPreferences())
	if strings.Contains(string(off), "droidMonitoringEnabled") {
		t.Fatal("default preferences write the switch")
	}
}
