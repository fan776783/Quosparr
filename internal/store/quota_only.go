package store

// Droid is a quota-only display provider like Copilot: it never enters
// Providers, so accounts, CLI, session, Skill, MCP and pricing pages keep the
// base catalog.
const (
	ProviderDroid Provider = "droid"
)

// QuotaOnlyPreferences is the opt-in switch of Droid. Its promoted field keeps
// its JSON name and is omitted while off.
type QuotaOnlyPreferences struct {
	DroidMonitoringEnabled bool `json:"droidMonitoringEnabled,omitempty"`
}

func readQuotaOnlyPreferences(r *reader) QuotaOnlyPreferences {
	return QuotaOnlyPreferences{
		DroidMonitoringEnabled: r.bool("droidMonitoringEnabled", false),
	}
}

// MonitoringEnabled reports whether a quota-only provider may read its
// login; the other providers are always on.
func (p Preferences) MonitoringEnabled(provider Provider) bool {
	switch provider {
	case ProviderDroid:
		return p.DroidMonitoringEnabled
	case ProviderCopilot:
		return p.CopilotMonitoringEnabled
	}
	return true
}

// DisplayProviders includes quota-only providers. Account, CLI, session, Skill,
// MCP and pricing operations must continue to use Providers.
func DisplayProviders() []Provider {
	return append(Providers(), ProviderCopilot, ProviderDroid)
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
