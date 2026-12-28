package omppass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// BinaryEnv overrides omp binary discovery for local testing.
	BinaryEnv = "QUOSPARR_DEV_OMP_BIN"
	// AgentDirEnv is omp's own override for ~/.omp/agent.
	AgentDirEnv = "PI_CODING_AGENT_DIR"

	commandTimeout      = 20 * time.Second
	commandOutputLimit  = 2 << 20
	minCacheRefreshAge  = 60 * time.Second
	stencilProviderName = "stencil"
)

// Errors returned by Client.Fetch and ParseUsage.
var (
	ErrNotInstalled   = errors.New("omppass: omp CLI is not installed")
	ErrNotLoggedIn    = errors.New("omppass: not signed in to omp pass")
	ErrLoginExpired   = errors.New("omppass: omp pass login expired or disabled")
	ErrUnauthorized   = errors.New("omppass: omp pass login rejected")
	ErrNoSubscription = errors.New("omppass: no active omp pass subscription")
	ErrRateLimited    = errors.New("omppass: rate limited")
	ErrBadResponse    = errors.New("omppass: unreadable quota response")
	ErrCommandFailed  = errors.New("omppass: omp usage command failed")
)

// Window is one quota window. EndsAt is zero while it has not started.
type Window struct {
	UsedPercent float64
	EndsAt      time.Time
}

// Limits is one omp pass quota reading.
type Limits struct {
	Email                  string
	AccountID              string
	WorkspaceID            string
	Plan                   string
	PlanStatus             string
	FiveHour               *Window
	Weekly                 *Window
	Monthly                *Window
	ResetCreditsAvailable  int
	ResetCreditsRedeemable int
	AccountCount           int
	FetchedAt              time.Time
	PollAfter              time.Duration
	UpdatedAt              time.Time
}

// CommandRunner runs an external command at an absolute executable path.
type CommandRunner func(ctx context.Context, binary string, args ...string) (stdout, stderr []byte, err error)

// Client reads omp pass quota via the local omp CLI.
type Client struct {
	Home   string
	Binary string
	Runner CommandRunner
}

// NewClient returns a Client rooted at home.
func NewClient(home string) Client {
	return Client{Home: home}
}

// SessionsDir returns omp's sessions directory for home, honoring
// PI_CODING_AGENT_DIR when set.
func SessionsDir(home string) string {
	if dir := strings.TrimSpace(os.Getenv(AgentDirEnv)); dir != "" {
		return filepath.Join(filepath.Clean(dir), "sessions")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".omp", "agent", "sessions")
}

// FindBinary locates the omp executable and returns its absolute path.
func FindBinary(home string) (string, error) {
	if override := strings.TrimSpace(os.Getenv(BinaryEnv)); override != "" {
		return verifyExecutable(override)
	}
	if found, err := exec.LookPath("omp"); err == nil {
		if abs, err := verifyExecutable(found); err == nil {
			return abs, nil
		}
	}
	for _, candidate := range candidateBinaryPaths(home, runtime.GOOS) {
		if abs, err := verifyExecutable(candidate); err == nil {
			return abs, nil
		}
	}
	return "", ErrNotInstalled
}

func candidateBinaryPaths(home, goos string) []string {
	var paths []string
	if goos == "windows" {
		if home != "" {
			paths = append(paths,
				filepath.Join(home, ".local", "bin", "omp.exe"),
				filepath.Join(home, ".bun", "bin", "omp.exe"),
				filepath.Join(home, "AppData", "Local", "omp", "omp.exe"),
				filepath.Join(home, "AppData", "Roaming", "npm", "omp.cmd"),
			)
		}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			paths = append(paths, filepath.Join(localAppData, "omp", "omp.exe"))
		}
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			paths = append(paths, filepath.Join(appData, "npm", "omp.cmd"))
		}
		return paths
	}
	if home != "" {
		paths = append(paths,
			filepath.Join(home, ".local", "bin", "omp"),
			filepath.Join(home, ".bun", "bin", "omp"),
			filepath.Join(home, ".npm-global", "bin", "omp"),
			filepath.Join(home, ".cargo", "bin", "omp"),
		)
	}
	paths = append(paths,
		"/opt/homebrew/bin/omp",
		"/usr/local/bin/omp",
	)
	return paths
}

func verifyExecutable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", ErrNotInstalled
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		return "", ErrNotInstalled
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return "", ErrNotInstalled
	}
	return abs, nil
}

// Fetch invokes omp usage to read the current omp pass quota.
func (c Client) Fetch(ctx context.Context, force bool, now time.Time) (Limits, error) {
	if err := ctx.Err(); err != nil {
		return Limits{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	bin := strings.TrimSpace(c.Binary)
	if bin == "" {
		var err error
		bin, err = FindBinary(c.Home)
		if err != nil {
			return Limits{}, err
		}
	}
	run := c.Runner
	if run == nil {
		run = defaultCommandRunner
	}

	if force {
		// Best-effort cache invalidation so manual refresh fetches live data.
		_, _, _ = run(ctx, bin, "usage", "invalidate", "--provider", stencilProviderName, "--no-extensions")
		if err := ctx.Err(); err != nil {
			return Limits{}, err
		}
	}

	limits, err := c.fetchOnce(ctx, run, bin, now)
	if err != nil || force {
		return limits, err
	}

	// If omp returned a cached report older than max(pollAfter, 60s),
	// invalidate once and re-fetch so periodic refreshes stay current even
	// when omp is not actively open.
	if !limits.FetchedAt.IsZero() {
		maxAge := max(limits.PollAfter, minCacheRefreshAge)
		if now.Sub(limits.FetchedAt) > maxAge {
			_, _, _ = run(ctx, bin, "usage", "invalidate", "--provider", stencilProviderName, "--no-extensions")
			if err := ctx.Err(); err != nil {
				return Limits{}, err
			}
			if fresh, ferr := c.fetchOnce(ctx, run, bin, now); ferr == nil {
				return fresh, nil
			} else if errors.Is(ferr, ErrRateLimited) || errors.Is(ferr, ErrUnauthorized) || errors.Is(ferr, ErrLoginExpired) {
				return Limits{}, ferr
			}
		}
	}
	return limits, nil
}

func (c Client) fetchOnce(ctx context.Context, run CommandRunner, bin string, now time.Time) (Limits, error) {
	stdout, stderr, err := run(ctx, bin, "usage", "--provider", stencilProviderName, "--json", "--no-extensions")
	if err != nil {
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Limits{}, ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			return Limits{}, ErrNotInstalled
		}
		if classified := classifyCommandOutput(stderr, stdout); classified != nil {
			return Limits{}, classified
		}
		return Limits{}, ErrCommandFailed
	}
	return ParseUsage(stdout, now)
}

func defaultCommandRunner(ctx context.Context, binary string, args ...string) ([]byte, []byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, binary, args...)
	var stdout, stderr limitedBuffer
	stdout.limit = commandOutputLimit
	stderr.limit = 64 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if stdout.overflowed {
		return nil, stderr.Bytes(), ErrBadResponse
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

type limitedBuffer struct {
	buf        bytes.Buffer
	limit      int
	overflowed bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.overflowed = true
		rem := b.limit - b.buf.Len()
		if rem > 0 {
			_, _ = b.buf.Write(p[:rem])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

func classifyCommandOutput(stderr, stdout []byte) error {
	combined := strings.ToLower(string(stderr) + "\n" + string(stdout))
	switch {
	case strings.Contains(combined, "429") || strings.Contains(combined, "rate limit") || strings.Contains(combined, "too many requests"):
		return ErrRateLimited
	case strings.Contains(combined, "401") || strings.Contains(combined, "403") || strings.Contains(combined, "unauthorized") || strings.Contains(combined, "invalid_grant"):
		return ErrUnauthorized
	case strings.Contains(combined, "expired"):
		return ErrLoginExpired
	default:
		return nil
	}
}

type usageOutputJSON struct {
	GeneratedAt          int64                       `json:"generatedAt"`
	Reports              []usageReportJSON           `json:"reports"`
	AccountsWithoutUsage []accountWithoutUsageJSON   `json:"accountsWithoutUsage"`
	DisabledCredentials  []disabledCredentialJSON    `json:"disabledCredentials"`
}

type usageReportJSON struct {
	Provider     string             `json:"provider"`
	FetchedAt    int64              `json:"fetchedAt"`
	Limits       []usageLimitJSON   `json:"limits"`
	ResetCredits *resetCreditsJSON  `json:"resetCredits"`
	Metadata     *usageMetadataJSON `json:"metadata"`
}

type usageLimitJSON struct {
	ID     string           `json:"id"`
	Label  string           `json:"label"`
	Window *limitWindowJSON `json:"window"`
	Amount *limitAmountJSON `json:"amount"`
	Status string           `json:"status"`
}

type limitWindowJSON struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	DurationMs int64  `json:"durationMs"`
	ResetsAt   *int64 `json:"resetsAt"`
}

type limitAmountJSON struct {
	Used              *float64 `json:"used"`
	Limit             *float64 `json:"limit"`
	Remaining         *float64 `json:"remaining"`
	UsedFraction      *float64 `json:"usedFraction"`
	RemainingFraction *float64 `json:"remainingFraction"`
	Unit              string   `json:"unit"`
}

type resetCreditsJSON struct {
	AvailableCount  int `json:"availableCount"`
	RedeemableCount int `json:"redeemableCount"`
}

type usageMetadataJSON struct {
	PollAfterMs      int64  `json:"pollAfterMs"`
	WorkspaceID      string `json:"workspaceId"`
	SubscriptionPlan string `json:"subscriptionPlan"`
	PlanStatus       string `json:"planStatus"`
	AccountID        string `json:"accountId"`
	Email            string `json:"email"`
}

type accountWithoutUsageJSON struct {
	Provider  string `json:"provider"`
	Email     string `json:"email"`
	AccountID string `json:"accountId"`
	Reason    string `json:"reason"`
	Error     string `json:"error"`
	Status    string `json:"status"`
}

type disabledCredentialJSON struct {
	Provider      string `json:"provider"`
	Email         string `json:"email"`
	AccountID     string `json:"accountId"`
	DisabledCause string `json:"disabledCause"`
	Cause         string `json:"cause"`
}

// ParseUsage decodes the JSON output of `omp usage --provider stencil --json`.
func ParseUsage(data []byte, now time.Time) (Limits, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Limits{}, ErrBadResponse
	}
	// Tolerate any leading non-JSON diagnostic line before the top-level object.
	if idx := bytes.IndexByte(trimmed, '{'); idx > 0 {
		trimmed = trimmed[idx:]
	}
	var doc usageOutputJSON
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return Limits{}, ErrBadResponse
	}

	var stencilReports []usageReportJSON
	for _, r := range doc.Reports {
		if strings.EqualFold(strings.TrimSpace(r.Provider), stencilProviderName) {
			stencilReports = append(stencilReports, r)
		}
	}

	if len(stencilReports) == 0 {
		return Limits{}, classifyMissingReports(doc)
	}

	selected := selectPrimaryReport(stencilReports)
	limits := Limits{
		AccountCount: len(stencilReports),
		UpdatedAt:    now,
	}
	if selected.FetchedAt > 0 {
		limits.FetchedAt = time.UnixMilli(selected.FetchedAt).UTC()
	}
	if selected.Metadata != nil {
		limits.Email = strings.TrimSpace(selected.Metadata.Email)
		limits.AccountID = strings.TrimSpace(selected.Metadata.AccountID)
		limits.WorkspaceID = strings.TrimSpace(selected.Metadata.WorkspaceID)
		limits.Plan = PlanName(selected.Metadata.SubscriptionPlan)
		limits.PlanStatus = strings.TrimSpace(selected.Metadata.PlanStatus)
		if selected.Metadata.PollAfterMs > 0 {
			limits.PollAfter = time.Duration(selected.Metadata.PollAfterMs) * time.Millisecond
		}
	}
	if selected.ResetCredits != nil {
		limits.ResetCreditsAvailable = max(0, selected.ResetCredits.AvailableCount)
		limits.ResetCreditsRedeemable = max(0, selected.ResetCredits.RedeemableCount)
	}

	for _, item := range selected.Limits {
		usedPct, ok := extractUsedPercent(item.Amount)
		if !ok {
			continue
		}
		win := &Window{UsedPercent: usedPct}
		if item.Window != nil && item.Window.ResetsAt != nil && *item.Window.ResetsAt > 0 {
			win.EndsAt = time.UnixMilli(*item.Window.ResetsAt).UTC()
		}
		switch classifyWindowKind(item) {
		case windowKindFiveHour:
			if limits.FiveHour == nil {
				limits.FiveHour = win
			}
		case windowKindWeekly:
			if limits.Weekly == nil {
				limits.Weekly = win
			}
		case windowKindMonthly:
			if limits.Monthly == nil {
				limits.Monthly = win
			}
		}
	}

	if limits.FiveHour == nil && limits.Weekly == nil && limits.Monthly == nil {
		if isInactivePlanStatus(limits.PlanStatus) {
			return Limits{}, ErrNoSubscription
		}
		return Limits{}, ErrBadResponse
	}
	return limits, nil
}

func selectPrimaryReport(reports []usageReportJSON) usageReportJSON {
	for _, r := range reports {
		if len(r.Limits) > 0 && r.Metadata != nil && strings.EqualFold(strings.TrimSpace(r.Metadata.PlanStatus), "active") {
			return r
		}
	}
	for _, r := range reports {
		if len(r.Limits) > 0 {
			return r
		}
	}
	return reports[0]
}

func classifyMissingReports(doc usageOutputJSON) error {
	for _, d := range doc.DisabledCredentials {
		if strings.EqualFold(strings.TrimSpace(d.Provider), stencilProviderName) {
			return ErrLoginExpired
		}
	}
	for _, a := range doc.AccountsWithoutUsage {
		if strings.EqualFold(strings.TrimSpace(a.Provider), stencilProviderName) {
			detail := strings.ToLower(a.Reason + " " + a.Error + " " + a.Status)
			switch {
			case strings.Contains(detail, "429") || strings.Contains(detail, "rate"):
				return ErrRateLimited
			case strings.Contains(detail, "401") || strings.Contains(detail, "403") || strings.Contains(detail, "unauth"):
				return ErrUnauthorized
			case strings.Contains(detail, "expired"):
				return ErrLoginExpired
			default:
				return ErrNoSubscription
			}
		}
	}
	return ErrNotLoggedIn
}

func isInactivePlanStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "none", "inactive", "canceled", "cancelled", "expired", "unpaid":
		return true
	}
	return false
}

type windowKind int

const (
	windowKindUnknown windowKind = iota
	windowKindFiveHour
	windowKindWeekly
	windowKindMonthly
)

func classifyWindowKind(item usageLimitJSON) windowKind {
	var id, label string
	var durationMs int64
	if item.Window != nil {
		id = strings.ToLower(strings.TrimSpace(item.Window.ID))
		label = strings.ToLower(strings.TrimSpace(item.Window.Label))
		durationMs = item.Window.DurationMs
	}
	limitID := strings.ToLower(strings.TrimSpace(item.ID))
	switch {
	case id == "5h" || strings.HasSuffix(limitID, ":5h") || durationMs == 5*60*60*1000 || strings.Contains(label, "5 hour"):
		return windowKindFiveHour
	case id == "7d" || id == "weekly" || strings.HasSuffix(limitID, ":7d") || durationMs == 7*24*60*60*1000 || strings.Contains(label, "week"):
		return windowKindWeekly
	case id == "30d" || id == "monthly" || strings.HasSuffix(limitID, ":30d") || strings.Contains(label, "month") || (durationMs >= 28*24*60*60*1000 && durationMs <= 31*24*60*60*1000):
		return windowKindMonthly
	default:
		return windowKindUnknown
	}
}

func extractUsedPercent(a *limitAmountJSON) (float64, bool) {
	if a == nil {
		return 0, false
	}
	var pct float64
	switch {
	case a.UsedFraction != nil:
		pct = *a.UsedFraction * 100
	case a.RemainingFraction != nil:
		pct = (1 - *a.RemainingFraction) * 100
	case a.Used != nil && strings.EqualFold(strings.TrimSpace(a.Unit), "percent"):
		pct = *a.Used
	case a.Used != nil && a.Limit != nil && *a.Limit > 0:
		pct = (*a.Used / *a.Limit) * 100
	default:
		return 0, false
	}
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		return 0, false
	}
	return min(100, max(0, pct)), true
}

// PlanName normalizes subscriptionPlan for display (e.g. "max" -> "Max").
func PlanName(plan string) string {
	plan = strings.TrimSpace(plan)
	if plan == "" {
		return ""
	}
	var words []string
	for _, w := range strings.FieldsFunc(plan, func(r rune) bool { return r == '_' || r == '-' || r == ' ' }) {
		lower := strings.ToLower(w)
		switch lower {
		case "annual", "annually", "monthly", "yearly", "quarterly":
			continue
		}
		words = append(words, strings.ToUpper(lower[:1])+lower[1:])
	}
	return strings.Join(words, " ")
}

// PlanMonthlyAllowanceCents returns the official nominal monthly usage
// allowance in USD cents for known omp pass plans (Core $60, Pro $350, Max
// $1,000).
func PlanMonthlyAllowanceCents(plan string) (int64, bool) {
	switch strings.ToLower(strings.TrimSpace(PlanName(plan))) {
	case "core":
		return 6000, true
	case "pro":
		return 35000, true
	case "max":
		return 100000, true
	default:
		return 0, false
	}
}

// WindowStandardAllowanceCents derives the nominal window cap in USD cents
// from the plan's official monthly allowance: weekly is monthly/4 and 5-hour
// is monthly/10 (40% of weekly, matching Stencil's 2.5x 7d/5h ratio).
func WindowStandardAllowanceCents(plan string, windowMinutes int) (int64, bool) {
	monthly, ok := PlanMonthlyAllowanceCents(plan)
	if !ok {
		return 0, false
	}
	switch windowMinutes {
	case 5 * 60:
		return monthly / 10, true
	case 7 * 24 * 60:
		return monthly / 4, true
	case 30 * 24 * 60:
		return monthly, true
	default:
		return 0, false
	}
}

// WindowStandardUsedCents returns the nominal used and total USD cents for one
// omp pass window given its plan and exact used percentage [0, 100].
func WindowStandardUsedCents(plan string, windowMinutes int, usedPercent float64) (usedCents, totalCents int64, ok bool) {
	totalCents, ok = WindowStandardAllowanceCents(plan, windowMinutes)
	if !ok {
		return 0, 0, false
	}
	clamped := min(100, max(0, usedPercent))
	usedCents = int64(math.Round(float64(totalCents) * clamped / 100))
	usedCents = min(totalCents, max(0, usedCents))
	return usedCents, totalCents, true
}
