package omppass

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

const sampleUsageJSON = `{
  "generatedAt": 1798423244109,
  "reports": [
    {
      "provider": "stencil",
      "fetchedAt": 1798423230000,
      "limits": [
        {
          "id": "stencil:5h",
          "label": "omp pass",
          "window": {
            "id": "5h",
            "label": "5 Hour",
            "durationMs": 18000000,
            "resetsAt": 1798440719000
          },
          "amount": {
            "used": 12.5,
            "limit": 100,
            "remaining": 87.5,
            "usedFraction": 0.125,
            "remainingFraction": 0.875,
            "unit": "percent"
          },
          "status": "ok"
        },
        {
          "id": "stencil:7d",
          "label": "omp pass",
          "window": {
            "id": "7d",
            "label": "Weekly",
            "durationMs": 604800000,
            "resetsAt": 1799027519000
          },
          "amount": {
            "used": 3.4,
            "limit": 100,
            "remaining": 96.6,
            "usedFraction": 0.034,
            "remainingFraction": 0.966,
            "unit": "percent"
          },
          "status": "ok"
        }
      ],
      "resetCredits": {
        "availableCount": 2,
        "redeemableCount": 1,
        "credits": []
      },
      "metadata": {
        "pollAfterMs": 15000,
        "workspaceId": "wrk_test123",
        "subscriptionPlan": "max",
        "planStatus": "active",
        "accountId": "sub_abc",
        "email": "dev@example.com"
      }
    }
  ],
  "accountsWithoutUsage": [],
  "disabledCredentials": []
}`

func TestParseUsageSuccess(t *testing.T) {
	now := time.UnixMilli(1798423244109).UTC()
	got, err := ParseUsage([]byte(sampleUsageJSON), now)
	if err != nil {
		t.Fatalf("ParseUsage: %v", err)
	}
	if got.Email != "dev@example.com" || got.AccountID != "sub_abc" || got.Plan != "Max" || got.PlanStatus != "active" {
		t.Fatalf("metadata = %+v", got)
	}
	if got.ResetCreditsAvailable != 2 || got.ResetCreditsRedeemable != 1 || got.AccountCount != 1 {
		t.Fatalf("credits/accounts = %+v", got)
	}
	if got.FiveHour == nil || math.Abs(got.FiveHour.UsedPercent-12.5) > 1e-9 || !got.FiveHour.EndsAt.Equal(time.UnixMilli(1798440719000).UTC()) {
		t.Fatalf("fiveHour = %+v", got.FiveHour)
	}
	if got.Weekly == nil || math.Abs(got.Weekly.UsedPercent-3.4) > 1e-9 || !got.Weekly.EndsAt.Equal(time.UnixMilli(1799027519000).UTC()) {
		t.Fatalf("weekly = %+v", got.Weekly)
	}
	if got.PollAfter != 15*time.Second || !got.UpdatedAt.Equal(now) {
		t.Fatalf("timing = %+v", got)
	}
}

func TestParseUsageLeadingNoiseAndFallbacks(t *testing.T) {
	body := "notice: checking usage\n" + `{
		"reports": [{
			"provider": "stencil",
			"limits": [
				{"id": "stencil:5h", "window": {"id": "5h", "durationMs": 18000000}, "amount": {"remainingFraction": 0.25}},
				{"id": "stencil:7d", "window": {"id": "7d", "durationMs": 604800000}, "amount": {"used": 40, "limit": 200}}
			],
			"metadata": {"subscriptionPlan": "pro_quarterly", "planStatus": "active", "accountId": "acct-1"}
		}]
	}`
	got, err := ParseUsage([]byte(body), time.Now())
	if err != nil {
		t.Fatalf("ParseUsage: %v", err)
	}
	if got.Plan != "Pro" || got.AccountID != "acct-1" {
		t.Fatalf("meta = %+v", got)
	}
	if got.FiveHour == nil || got.FiveHour.UsedPercent != 75 {
		t.Fatalf("fiveHour = %+v", got.FiveHour)
	}
	if got.Weekly == nil || got.Weekly.UsedPercent != 20 {
		t.Fatalf("weekly = %+v", got.Weekly)
	}
}

func TestParseUsageErrors(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		body string
		want error
	}{
		{
			name: "not logged in",
			body: `{"generatedAt":1,"reports":[],"accountsWithoutUsage":[],"disabledCredentials":[]}`,
			want: ErrNotLoggedIn,
		},
		{
			name: "disabled credential",
			body: `{"reports":[],"accountsWithoutUsage":[],"disabledCredentials":[{"provider":"stencil","disabledCause":"expired"}]}`,
			want: ErrLoginExpired,
		},
		{
			name: "account without usage no subscription",
			body: `{"reports":[],"accountsWithoutUsage":[{"provider":"stencil","reason":"no active plan"}],"disabledCredentials":[]}`,
			want: ErrNoSubscription,
		},
		{
			name: "account without usage rate limited",
			body: `{"reports":[],"accountsWithoutUsage":[{"provider":"stencil","error":"HTTP 429 rate limited"}],"disabledCredentials":[]}`,
			want: ErrRateLimited,
		},
		{
			name: "account without usage unauthorized",
			body: `{"reports":[],"accountsWithoutUsage":[{"provider":"stencil","status":"401 unauthorized"}],"disabledCredentials":[]}`,
			want: ErrUnauthorized,
		},
		{
			name: "inactive plan with empty limits",
			body: `{"reports":[{"provider":"stencil","limits":[],"metadata":{"planStatus":"canceled"}}]}`,
			want: ErrNoSubscription,
		},
		{
			name: "invalid json",
			body: `not json`,
			want: ErrBadResponse,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseUsage([]byte(tc.body), now)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestClientFetchCachingAndForce(t *testing.T) {
	freshNow := time.UnixMilli(1798423244109).UTC() // 14s after fetchedAt
	var calls [][]string
	c := Client{
		Binary: "/fake/omp",
		Runner: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(args) >= 2 && args[1] == "invalidate" {
				return []byte("ok\n"), nil, nil
			}
			return []byte(sampleUsageJSON), nil, nil
		},
	}

	// Non-forced with fresh fetchedAt makes a single call without invalidate.
	if _, err := c.Fetch(context.Background(), false, freshNow); err != nil {
		t.Fatalf("fresh fetch: %v", err)
	}
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"usage", "--provider", "stencil", "--json", "--no-extensions"}) {
		t.Fatalf("fresh calls = %v", calls)
	}

	// Forced fetch invalidates first, then reads.
	calls = nil
	if _, err := c.Fetch(context.Background(), true, freshNow); err != nil {
		t.Fatalf("force fetch: %v", err)
	}
	if len(calls) != 2 || calls[0][1] != "invalidate" || calls[1][0] != "usage" {
		t.Fatalf("force calls = %v", calls)
	}

	// Non-forced with stale fetchedAt (> 60s) invalidates once and re-fetches.
	calls = nil
	staleNow := time.UnixMilli(1798423230000).UTC().Add(2 * time.Minute)
	if _, err := c.Fetch(context.Background(), false, staleNow); err != nil {
		t.Fatalf("stale fetch: %v", err)
	}
	if len(calls) != 3 || calls[1][1] != "invalidate" {
		t.Fatalf("stale calls = %v", calls)
	}
}

func TestClientFetchCommandErrors(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		err    error
		want   error
	}{
		{name: "rate limited", stderr: "Error: HTTP 429 Too Many Requests", err: errors.New("exit 1"), want: ErrRateLimited},
		{name: "unauthorized", stderr: "Error: 401 unauthorized", err: errors.New("exit 1"), want: ErrUnauthorized},
		{name: "expired", stderr: "token expired", err: errors.New("exit 1"), want: ErrLoginExpired},
		{name: "missing", stderr: "", err: os.ErrNotExist, want: ErrNotInstalled},
		{name: "generic", stderr: "boom", err: errors.New("exit 1"), want: ErrCommandFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Client{
				Binary: "/fake/omp",
				Runner: func(context.Context, string, ...string) ([]byte, []byte, error) {
					return nil, []byte(tc.stderr), tc.err
				},
			}
			_, err := c.Fetch(context.Background(), false, time.Now())
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestFindBinaryEnvOverrideAndSessionsDir(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "omp")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(BinaryEnv, bin)
	got, err := FindBinary(tmp)
	if err != nil || got != bin {
		t.Fatalf("FindBinary = %q, %v; want %q", got, err, bin)
	}

	customAgent := filepath.Join(tmp, "custom-omp")
	t.Setenv(AgentDirEnv, customAgent)
	if got := SessionsDir(tmp); got != filepath.Join(customAgent, "sessions") {
		t.Fatalf("SessionsDir with env = %q", got)
	}
	t.Setenv(AgentDirEnv, "")
	if got := SessionsDir(tmp); got != filepath.Join(tmp, ".omp", "agent", "sessions") {
		t.Fatalf("SessionsDir default = %q", got)
	}
}

func TestPlanStandardAllowances(t *testing.T) {
	cases := []struct {
		plan      string
		minutes   int
		usedPct   float64
		wantUsed  int64
		wantTotal int64
		wantOK    bool
	}{
		{plan: "Max", minutes: 5 * 60, usedPct: 3.61, wantUsed: 361, wantTotal: 10000, wantOK: true},
		{plan: "Max", minutes: 7 * 24 * 60, usedPct: 1.44, wantUsed: 360, wantTotal: 25000, wantOK: true},
		{plan: "Pro", minutes: 5 * 60, usedPct: 10, wantUsed: 350, wantTotal: 3500, wantOK: true},
		{plan: "Pro", minutes: 7 * 24 * 60, usedPct: 10, wantUsed: 875, wantTotal: 8750, wantOK: true},
		{plan: "Core", minutes: 5 * 60, usedPct: 50, wantUsed: 300, wantTotal: 600, wantOK: true},
		{plan: "Core", minutes: 7 * 24 * 60, usedPct: 20, wantUsed: 300, wantTotal: 1500, wantOK: true},
		{plan: "Unknown", minutes: 5 * 60, usedPct: 10, wantOK: false},
	}
	for _, tc := range cases {
		used, total, ok := WindowStandardUsedCents(tc.plan, tc.minutes, tc.usedPct)
		if ok != tc.wantOK || used != tc.wantUsed || total != tc.wantTotal {
			t.Errorf("%s/%dm/%.2f%% = (%d, %d, %v), want (%d, %d, %v)",
				tc.plan, tc.minutes, tc.usedPct, used, total, ok, tc.wantUsed, tc.wantTotal, tc.wantOK)
		}
	}
}
