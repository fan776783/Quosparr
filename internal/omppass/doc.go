// Package omppass reads the omp pass (Stencil) subscription quota and local
// session usage from the omp CLI on this computer.
//
// # Quota
//
// Client runs the local omp binary (resolved to an absolute path from
// QUOSPARR_DEV_OMP_BIN, PATH, or well-known per-OS install locations) with:
//
//	omp usage --provider stencil --json --no-extensions
//
// Quosparr never opens, decrypts, modifies, or logs omp's credential vault
// (~/.omp/agent/agent.db); omp itself owns credential storage and OAuth token
// refresh. When force is true, or when a cached report's fetchedAt is older
// than max(pollAfter, 60s), Client runs:
//
//	omp usage invalidate --provider stencil --no-extensions
//
// before fetching again so manual and periodic refreshes observe live quota
// readings without redundant API calls while omp is actively polling.
//
// ParseUsage decodes the JSON report for provider "stencil", extracting the
// 5-hour and weekly (and optional monthly) rolling windows with exact
// fractional usage percentages, reset timestamps, subscription plan, account
// email/id, and available reset credits. Missing stencil reports are classified
// from disabledCredentials (ErrLoginExpired), accountsWithoutUsage
// (ErrNoSubscription / ErrUnauthorized / ErrRateLimited), or ErrNotLoggedIn.
//
// # Local Sessions
//
// SessionScanner reads <agentDir>/sessions/**/*.jsonl read-only, where
// <agentDir> defaults to <home>/.omp/agent (or PI_CODING_AGENT_DIR when set).
// Only assistant messages with provider "stencil" (or model prefixed with
// "stencil/") are attributed to omp pass so direct provider keys configured in
// omp are not mixed into omp pass statistics.
//
// Model identifiers are normalized by stripping leading "stencil/" and
// "<vendor>/" prefixes for pricing.Snapshot.LookupVendor. When a model is not
// yet present in pricing.Snapshot, a positive local usage.cost.total recorded
// by omp is used as a fallback API-equivalent USD cost.
//
// # Speed
//
// ScanSpeed reads per-call model speed samples from assistant messages in the
// newest speed.SessionLimit sessions updated within speed.Window before now.
// When both duration and ttft are positive (with ttft <= speed.MaxTTFT and
// duration > ttft), TTFT is recorded and decode time is duration - ttft;
// otherwise decode falls back to duration without TTFT. Reasoning effort comes
// from thinking_level_change entries and service tier from message.serviceTier.
//
// # Cache Hit
//
// ScanCache summarizes cache reads across stencil assistant messages in
// [window.Start, window.End), where input = uncached input + cacheRead +
// cacheWrite and cached = cacheRead.
package omppass
