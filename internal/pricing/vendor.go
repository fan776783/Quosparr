package pricing

import "strings"

var vendorPrefixes = []struct {
	prefix   string
	provider string
}{
	{prefix: "claude", provider: "anthropic"},
	{prefix: "gpt-", provider: "openai"},
	{prefix: "o1", provider: "openai"},
	{prefix: "o3", provider: "openai"},
	{prefix: "o4", provider: "openai"},
	{prefix: "codex", provider: "openai"},
	{prefix: "gemini", provider: "google"},
	{prefix: "grok", provider: "xai"},
	{prefix: "kimi", provider: "moonshotai"},
	{prefix: "glm", provider: "zhipuai"},
	{prefix: "deepseek", provider: "deepseek"},
	{prefix: "qwen", provider: "alibaba"},
	{prefix: "minimax", provider: "minimax"},
}

var reasoningEffortSuffixes = []string{
	"-minimal",
	"-low",
	"-medium",
	"-high",
	"-xhigh",
	"-max",
	"-thinking",
}

// LookupVendor infers the official vendor provider ID from model's prefix and
// searches only that provider in the snapshot. Candidates are tried in order:
// original, lowercase, without a reasoning-effort suffix, with digit-dot /
// digit-hyphen separators swapped (e.g. 5.5 <-> 5-5), and finally without a
// trailing date snapshot suffix (e.g. -20251001, -2025-10-01, -0731).
func (s Snapshot) LookupVendor(model string) (Model, bool) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return Model{}, false
	}
	lower := strings.ToLower(trimmed)
	provider := vendorProvider(lower)
	if provider == "" {
		return Model{}, false
	}
	for _, candidate := range vendorCandidates(trimmed, lower) {
		if m, ok := s.Lookup(provider, candidate); ok {
			return m, true
		}
	}
	return Model{}, false
}

func vendorProvider(lowerModel string) string {
	for _, rule := range vendorPrefixes {
		if strings.HasPrefix(lowerModel, rule.prefix) {
			return rule.provider
		}
	}
	return ""
}

func vendorCandidates(trimmed, lower string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(c string) {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	add(trimmed)
	add(lower)
	stripped := stripReasoningSuffix(lower)
	add(stripped)
	for _, base := range []string{trimmed, lower, stripped} {
		if base == "" {
			continue
		}
		add(swapDigitSep(base, '.', '-'))
		add(swapDigitSep(base, '-', '.'))
		if rest, ok := strings.CutPrefix(base, "gemini-4-"); ok && rest != "" {
			add("gemini-" + rest)
		}
	}
	for _, base := range []string{lower, stripped} {
		if base == "" {
			continue
		}
		undated := stripDateSuffix(base)
		if undated == "" {
			continue
		}
		add(undated)
		add(swapDigitSep(undated, '.', '-'))
		add(swapDigitSep(undated, '-', '.'))
	}
	return out
}

func stripReasoningSuffix(lower string) string {
	for _, suffix := range reasoningEffortSuffixes {
		if base, ok := strings.CutSuffix(lower, suffix); ok && base != "" {
			return base
		}
	}
	return ""
}

// stripDateSuffix removes a trailing snapshot date suffix (-YYYY-MM-DD,
// -YYYYMMDD, or -MMDD) when the date components are in plausible calendar
// ranges, without altering model version numbers.
func stripDateSuffix(lower string) string {
	n := len(lower)
	if n > 11 && lower[n-11] == '-' && lower[n-6] == '-' && lower[n-3] == '-' {
		if validYear(lower[n-10:n-6]) && validMonth(lower[n-5:n-3]) && validDay(lower[n-2:n]) {
			return lower[:n-11]
		}
	}
	if n > 9 && lower[n-9] == '-' {
		if validYear(lower[n-8:n-4]) && validMonth(lower[n-4:n-2]) && validDay(lower[n-2:n]) {
			return lower[:n-9]
		}
	}
	if n > 5 && lower[n-5] == '-' {
		if validMonth(lower[n-4:n-2]) && validDay(lower[n-2:n]) {
			return lower[:n-5]
		}
	}
	return ""
}

func validYear(s string) bool {
	v, ok := parseDigits(s)
	return ok && v >= 2020 && v <= 2099
}

func validMonth(s string) bool {
	v, ok := parseDigits(s)
	return ok && v >= 1 && v <= 12
}

func validDay(s string) bool {
	v, ok := parseDigits(s)
	return ok && v >= 1 && v <= 31
}

func parseDigits(s string) (int, bool) {
	if len(s) == 0 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, true
}

func swapDigitSep(s string, from, to byte) string {
	b := []byte(s)
	changed := false
	for i := 1; i+1 < len(b); i++ {
		if b[i] == from && isDigit(b[i-1]) && isDigit(b[i+1]) {
			b[i] = to
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return string(b)
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
