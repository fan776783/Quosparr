package store

import (
	"slices"
	"strings"
	"testing"
)

func TestQuotaOnlyPreferencesRoundTrip(t *testing.T) {
	p := DefaultPreferences()
	if p.MonitoringEnabled(ProviderDroid) || p.MonitoringEnabled(ProviderOMPPass) || p.MonitoringEnabled(ProviderCopilot) || !p.MonitoringEnabled(ProviderCodex) {
		t.Fatal("Droid, omp pass and Copilot must be opt-in")
	}
	p.DroidMonitoringEnabled = true
	p.OMPPassMonitoringEnabled = true
	p.SelectedProvider = ProviderOMPPass
	p.PanelProviders = []Provider{ProviderOMPPass, ProviderDroid, ProviderCopilot}
	data, err := EncodePreferences(p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodePreferences(data)
	if err != nil || !back.DroidMonitoringEnabled || !back.OMPPassMonitoringEnabled || back.SelectedProvider != ProviderOMPPass ||
		!slices.Equal(back.DisplayPanelSelection(), []Provider{ProviderCopilot, ProviderDroid, ProviderOMPPass}) {
		t.Fatalf("round trip: %+v %v", back.QuotaOnlyPreferences, err)
	}
	for _, provider := range []Provider{ProviderCopilot, ProviderDroid, ProviderOMPPass} {
		if slices.Contains(Providers(), provider) || !provider.QuotaOnly() || !slices.Contains(DisplayProviders(), provider) {
			t.Fatalf("%s catalog membership", provider)
		}
	}
	off, _ := EncodePreferences(DefaultPreferences())
	if strings.Contains(string(off), "droidMonitoringEnabled") || strings.Contains(string(off), "ompPassMonitoringEnabled") {
		t.Fatal("default preferences write the switches")
	}
}
