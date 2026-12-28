package store

// Droid and omp pass are quota-only display providers like Copilot: they never
// enter Providers, so accounts, CLI, session, Skill, MCP and pricing pages
// keep the base catalog.
const (
	ProviderDroid   Provider = "droid"
	ProviderOMPPass Provider = "omppass"
)

// QuotaOnlyPreferences holds the opt-in switches of fork quota-only providers.
// Promoted fields keep their JSON names and are omitted while off.
type QuotaOnlyPreferences struct {
	DroidMonitoringEnabled   bool `json:"droidMonitoringEnabled,omitempty"`
	OMPPassMonitoringEnabled bool `json:"ompPassMonitoringEnabled,omitempty"`
}

func readQuotaOnlyPreferences(r *reader) QuotaOnlyPreferences {
	return QuotaOnlyPreferences{
		DroidMonitoringEnabled:   r.bool("droidMonitoringEnabled", false),
		OMPPassMonitoringEnabled: r.bool("ompPassMonitoringEnabled", false),
	}
}

// MonitoringEnabled reports whether a quota-only provider may read its
// login; the other providers are always on.
func (p Preferences) MonitoringEnabled(provider Provider) bool {
	switch provider {
	case ProviderDroid:
		return p.DroidMonitoringEnabled
	case ProviderOMPPass:
		return p.OMPPassMonitoringEnabled
	case ProviderCopilot:
		return p.CopilotMonitoringEnabled
	}
	return true
}

// DisplayProviders includes quota-only providers. Account, CLI, session, Skill,
// MCP and pricing operations must continue to use Providers.
func DisplayProviders() []Provider {
	return append(Providers(), ProviderCopilot, ProviderDroid, ProviderOMPPass)
}

func canonicalDisplayProviders(in []Provider, limit int) []Provider {
	seen := make(map[Provider]bool, len(in))
	for _, p := range in {
		if p.Valid() {
			seen[p] = true
		}
	}
	out := make([]Provider, 0, limit)
	for _, p := range DisplayProviders() {
		if seen[p] {
			out = append(out, p)
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

// DisplayPanelSelection adds the fork's quota-only providers without changing
// PanelSelection, which upstream callers and tests use for the base catalog.
func (p Preferences) DisplayPanelSelection() []Provider {
	if sel := canonicalDisplayProviders(p.PanelProviders, len(DisplayProviders())); len(sel) > 0 {
		return sel
	}
	return DisplayProviders()
}
