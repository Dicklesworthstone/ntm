package caut

import (
	"context"
	"encoding/json"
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

// bd-b4p46: the model-scoped windows QuotaWindow no longer reads as the
// account's limit were reported nowhere, so a spent Fable or Opus allowance,
// or a spent gemini bucket, was invisible. Each provider's detail names its
// binding window and lists its scoped windows with caut's labels, and those
// windows never raise the reading. The payloads are caut's: claude's
// exhausted_fable_json fixture, tests/fixtures/gemini/quota.json, and the
// codex weekly-only shape live caut prints. Read through the JSON the
// details are served as.
func TestRefreshIfStaleNamesBindingAndModelScopedWindows(t *testing.T) {
	installFakeCaut(t, `case "$*" in
  *"--provider claude"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z","resetDescription":"in 5h"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z","resetDescription":"in 3 days"},"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z","resetDescription":"in 3 days"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *"--provider gemini"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash","kind":"REQUESTS","isActive":false,"window":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":25.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-future-model","kind":"REQUESTS","isActive":false,"window":{"usedPercent":50.0}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *"--provider codex"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z"}}],"errors":[]}' ;;
  *) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["not configured"]}' ;;
esac`)
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)

	used := map[string]float64{}
	if status := poller.GetCache().GetStatus(); status != nil {
		for _, p := range status.Providers {
			used[p.Name] = p.QuotaUsed
		}
	}
	if used["claude"] != 56 || used["gemini"] != 75 || used["codex"] != 98 {
		t.Fatalf("readings = %v, want claude 56, gemini 75, codex 98: a scoped window never raises one", used)
	}

	raw, err := json.Marshal(poller.GetCache().GetProviderDetails())
	if err != nil {
		t.Fatal(err)
	}
	var served []struct {
		Provider      string `json:"provider"`
		WindowLabel   string `json:"window_label"`
		RateLimited   bool   `json:"rate_limited"`
		ScopedWindows []struct {
			Label         string   `json:"label"`
			Kind          string   `json:"kind"`
			Severity      string   `json:"severity"`
			Active        bool     `json:"active"`
			UsedPercent   *float64 `json:"used_percent"`
			WindowMinutes int      `json:"window_minutes"`
			ResetAt       string   `json:"reset_at"`
		} `json:"scoped_windows"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	details := map[string]int{}
	for i, d := range served {
		details[d.Provider] = i
	}
	if len(served) != 3 {
		t.Fatalf("details = %s, want claude, codex and gemini", raw)
	}

	claude := served[details["claude"]]
	if claude.WindowLabel != "Weekly" || claude.RateLimited || len(claude.ScopedWindows) != 1 {
		t.Fatalf("claude detail = %s, want the Weekly window, not rate limited, and its one scoped window", raw)
	}
	if fable := claude.ScopedWindows[0]; fable.Label != "Fable" || fable.Kind != "weekly_scoped" || fable.Severity != "critical" ||
		!fable.Active || fable.UsedPercent == nil || *fable.UsedPercent != 100 || fable.WindowMinutes != 10080 ||
		fable.ResetAt != "2030-01-04T19:59:59Z" {
		t.Fatalf("claude scoped window = %+v, want caut's spent Fable allowance", fable)
	}

	gemini := served[details["gemini"]]
	if gemini.WindowLabel != "Pro" || gemini.RateLimited {
		t.Fatalf("gemini detail = %s, want the Pro window, not rate limited", raw)
	}
	// The gemini-2.5-pro INPUT_TOKENS bucket (75%) is the Pro reading
	// itself (caut copies it into the Pro slot), so it is the window_label
	// above and is not listed again (S4-N2).
	wantGemini := []struct {
		label, kind string
		pct         float64
	}{
		{"gemini-2.5-flash", "REQUESTS", 0},
		{"gemini-2.5-flash-lite", "REQUESTS", 100},
		{"gemini-2.5-pro", "REQUESTS", 25},
		{"gemini-future-model", "REQUESTS", 50},
	}
	if len(gemini.ScopedWindows) != len(wantGemini) {
		t.Fatalf("gemini scoped windows = %+v, want caut's %d buckets", gemini.ScopedWindows, len(wantGemini))
	}
	for i, want := range wantGemini {
		got := gemini.ScopedWindows[i]
		if got.Label != want.label || got.Kind != want.kind || got.UsedPercent == nil || *got.UsedPercent != want.pct {
			t.Fatalf("gemini scoped window %d = %+v, want %+v", i, got, want)
		}
	}

	codex := served[details["codex"]]
	if codex.WindowLabel != "Weekly" || !codex.RateLimited || len(codex.ScopedWindows) != 0 {
		t.Fatalf("codex detail = %s, want the Weekly window at 98%% rate limited and no scoped windows", raw)
	}
}

// S4-N2: caut lists a gemini bucket that names no model as "All models"
// (providers/gemini normalize_quota) and fills no slot with it. It covers
// every model, yet NTM listed it as a one-model window, so a spent account
// bucket never became the reading or marked gemini rate limited. And a
// claude usage response whose limits[] held only model allowances reported
// has_usage_data false although caut measured a window.
func TestRefreshIfStaleReadsAllModelsBucketAsTheAccountLimit(t *testing.T) {
	installFakeCaut(t, `case "$*" in
  *"--provider gemini"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":40.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"All models","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T05:00:00Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":40.0,"resetsAt":"2030-01-02T03:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *"--provider claude"*) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["not configured"]}' ;;
esac`)
	poller := NewUsagePoller()
	poller.RefreshIfStale(context.Background(), time.Minute)

	status := poller.GetCache().GetStatus()
	if status == nil || status.ProviderCount != 2 || status.QuotaPercent != 100 {
		t.Fatalf("status = %+v, want two providers with gemini's spent All models bucket as the overall reading", status)
	}
	for _, p := range status.Providers {
		switch p.Name {
		case "gemini":
			if !p.HasQuota || p.QuotaUsed != 100 {
				t.Fatalf("gemini = %+v, want the All models bucket's 100%%", p)
			}
		case "claude":
			if p.HasQuota {
				t.Fatalf("claude = %+v, want no account reading: Fable binds one model", p)
			}
		}
	}

	details := map[string]ProviderDetail{}
	for _, d := range poller.GetCache().GetProviderDetails() {
		details[d.Provider] = d
	}
	gemini := details["gemini"]
	if gemini.WindowLabel != "All models" || !gemini.RateLimited || gemini.ResetAt != "2030-01-02T05:00:00Z" || !gemini.HasUsageData {
		t.Fatalf("gemini detail = %+v, want the All models bucket as the binding window, rate limited, with its reset", gemini)
	}
	if len(gemini.ScopedWindows) != 1 || gemini.ScopedWindows[0].Label != "gemini-2.5-pro" || gemini.ScopedWindows[0].UsedPercent != 40 {
		t.Fatalf("gemini scoped windows = %+v, want only the gemini-2.5-pro bucket (All models is the account's window)", gemini.ScopedWindows)
	}
	claude := details["claude"]
	if !claude.HasUsageData || claude.RateLimited || claude.WindowLabel != "" {
		t.Fatalf("claude detail = %+v, want usage data, no binding window and not rate limited", claude)
	}
	if len(claude.ScopedWindows) != 1 || claude.ScopedWindows[0].Label != "Fable" || claude.ScopedWindows[0].UsedPercent != 100 {
		t.Fatalf("claude scoped windows = %+v, want the spent Fable allowance", claude.ScopedWindows)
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
