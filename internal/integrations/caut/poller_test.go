package caut

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installFakeCaut puts a stand-in caut first on PATH whose usage command runs
// body and logs each invocation's arguments to the returned file.
func installFakeCaut(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> \"" + calls + "\"\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func cautCallCount(t *testing.T, calls string) int {
	t.Helper()
	data, err := os.ReadFile(calls)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func TestRefreshIfStaleFillsCacheFromCautUsage(t *testing.T) {
	installFakeCaut(t, `case "$*" in
  *"--provider claude"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":64},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[]}' ;;
  *) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[],"errors":["not configured"]}' ;;
esac`)
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)

	status := poller.GetCache().GetStatus()
	if status == nil || status.ProviderCount != 1 || status.QuotaPercent != 64 {
		t.Fatalf("status = %+v, want claude's 64%% as the only provider", status)
	}
	if p := status.Providers[0]; p.Name != "claude" || !p.HasQuota || p.QuotaUsed != 64 {
		t.Fatalf("provider = %+v, want claude at 64%%", p)
	}
	if _, err := poller.GetCache().GetLastError(); err != nil {
		t.Fatalf("unexpected cache error: %v", err)
	}
}

// bd-w9buu: real caut reports some subscriptions with only a weekly window
// (codex at 98% here, the shape caut printed on the reporting host). The
// reading is that window's, and a session window that is idle does not hide a
// weekly cap that binds. A provider caut lists with no measured window has no
// percentage at all.
func TestRefreshIfStaleReadsTheBindingWindow(t *testing.T) {
	installFakeCaut(t, `case "$*" in
  *"--provider codex"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z"}}],"errors":[]}' ;;
  *"--provider claude"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":4,"windowMinutes":300},"secondary":{"usedPercent":36.0,"windowMinutes":10080,"resetsAt":"2026-12-13T20:59:59Z","resetDescription":"in 5 days"}}}],"errors":[]}' ;;
  *"--provider gemini"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"gemini","source":"cli","usage":{}}],"errors":[]}' ;;
  *) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[],"errors":["not configured"]}' ;;
esac`)
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)

	status := poller.GetCache().GetStatus()
	if status == nil || status.ProviderCount != 3 || status.QuotaPercent != 98 {
		t.Fatalf("status = %+v, want three providers with codex's weekly 98%% as the overall reading", status)
	}
	providers := map[string]struct {
		has  bool
		used float64
	}{}
	for _, p := range status.Providers {
		providers[p.Name] = struct {
			has  bool
			used float64
		}{p.HasQuota, p.QuotaUsed}
	}
	if got := providers["codex"]; !got.has || got.used != 98 {
		t.Fatalf("codex = %+v, want the weekly window's 98%%", got)
	}
	if got := providers["claude"]; !got.has || got.used != 36 {
		t.Fatalf("claude = %+v, want the weekly window's 36%% over the idle session window", got)
	}
	if got := providers["gemini"]; got.has || got.used != 0 {
		t.Fatalf("gemini = %+v, want no reading for a provider with no window", got)
	}

	details := map[string]ProviderDetail{}
	for _, d := range poller.GetCache().GetProviderDetails() {
		details[d.Provider] = d
	}
	if d := details["codex"]; d.WindowMinutes != 10080 || d.ResetAt != "2026-12-14T20:55:36Z" || !d.RateLimited || !d.HasUsageData {
		t.Fatalf("codex detail = %+v, want the weekly window, its reset, and rate_limited at 98%%", d)
	}
	if d := details["claude"]; d.WindowMinutes != 10080 || d.ResetDescription != "in 5 days" || d.RateLimited {
		t.Fatalf("claude detail = %+v, want the weekly window's minutes and reset, not rate limited", d)
	}
	if d := details["gemini"]; d.WindowMinutes != 0 || d.RateLimited || d.HasUsageData {
		t.Fatalf("gemini detail = %+v, want no window data", d)
	}
}

// A window caut reports for one model, or for one slice of a plan, is not the
// account's limit. caut's gemini slots are model buckets (Pro, Flash,
// Flash-Lite; these values are its tests/fixtures/gemini/quota.json), claude's
// tertiary is its weekly Opus allowance, and cursor's secondary and tertiary
// are the Auto and API slices of the plan total. A spent model bucket must
// not read as the account at 100% and rate limited, nor raise the overall
// percentage.
func TestRefreshIfStaleIgnoresModelScopedWindows(t *testing.T) {
	installFakeCaut(t, `case "$*" in
  *"--provider gemini"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *"--provider claude"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z","resetDescription":"in 3 days"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z","resetDescription":"Opus"},"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *"--provider cursor"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-11-15T00:00:00Z","command":"usage","data":[{"provider":"cursor","source":"web","usage":{"primary":{"usedPercent":44.0,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"secondary":{"usedPercent":12.0,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"tertiary":{"usedPercent":97.0,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"updatedAt":"2026-11-15T00:00:00Z"}}],"errors":[]}' ;;
  *) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["not configured"]}' ;;
esac`)
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)

	status := poller.GetCache().GetStatus()
	if status == nil || status.ProviderCount != 3 || status.QuotaPercent != 75 {
		t.Fatalf("status = %+v, want three providers with gemini Pro's 75%% as the overall reading", status)
	}
	used := map[string]float64{}
	for _, p := range status.Providers {
		if !p.HasQuota {
			t.Fatalf("provider %+v has no reading; each has an account-wide window", p)
		}
		used[p.Name] = p.QuotaUsed
	}
	for name, want := range map[string]float64{"gemini": 75, "claude": 56, "cursor": 44} {
		if used[name] != want {
			t.Fatalf("%s = %v%%, want %v%% (its account-wide window, not a model-scoped one)", name, used[name], want)
		}
	}

	details := map[string]ProviderDetail{}
	for _, d := range poller.GetCache().GetProviderDetails() {
		details[d.Provider] = d
	}
	if d := details["gemini"]; d.RateLimited || d.ResetAt != "2030-01-02T04:04:05Z" || !d.HasUsageData {
		t.Fatalf("gemini detail = %+v, want Pro's reset and not rate limited", d)
	}
	if d := details["claude"]; d.RateLimited || d.WindowMinutes != 10080 || d.ResetAt != "2030-01-04T00:00:00Z" || d.ResetDescription != "in 3 days" {
		t.Fatalf("claude detail = %+v, want the all-models weekly window, not the spent Opus allowance", d)
	}
	if d := details["cursor"]; d.RateLimited || d.WindowMinutes != 43200 || d.ResetAt != "2026-12-01T00:00:00Z" {
		t.Fatalf("cursor detail = %+v, want the plan total's window, not rate limited by its API slice", d)
	}
}

// A caut that fails every read records the failure and is not re-run by each
// reader until maxAge passes; the dashboard refreshes every 30s.
func TestRefreshIfStaleThrottlesFailingCaut(t *testing.T) {
	calls := installFakeCaut(t, `echo "error: no credentials" >&2; exit 1`)
	poller := NewUsagePoller()

	poller.RefreshIfStale(context.Background(), time.Minute)
	first := cautCallCount(t, calls)
	if first == 0 {
		t.Fatal("caut was never called")
	}
	if _, err := poller.GetCache().GetLastError(); err == nil {
		t.Fatal("failed caut read left no error for the panel to show")
	}
	poller.RefreshIfStale(context.Background(), time.Minute)
	if got := cautCallCount(t, calls); got != first {
		t.Fatalf("second refresh within maxAge called caut again (%d calls, want %d)", got, first)
	}
}

func TestRefreshIfStaleWithoutCautLeavesCacheEmpty(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)
	if status := poller.GetCache().GetStatus(); status != nil {
		t.Fatalf("status = %+v without caut, want none", status)
	}
}

func TestNewUsagePoller(t *testing.T) {
	poller := NewUsagePoller()
	if poller == nil {
		t.Fatal("NewUsagePoller returned nil")
	}

	if poller.cache == nil {
		t.Error("cache not initialized")
	}
}

func TestUsagePoller_GetCache(t *testing.T) {
	poller := NewUsagePoller()

	cache := poller.GetCache()
	if cache == nil {
		t.Error("GetCache should not return nil")
	}

	// Verify it's the same cache
	if cache != poller.cache {
		t.Error("GetCache should return internal cache")
	}
}

func TestGlobalPoller(t *testing.T) {
	// GetGlobalPoller should return non-nil
	poller := GetGlobalPoller()
	if poller == nil {
		t.Error("GetGlobalPoller returned nil")
	}

	// Multiple calls should return same instance
	poller2 := GetGlobalPoller()
	if poller != poller2 {
		t.Error("GetGlobalPoller should return singleton")
	}
}
