package robot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

func TestGetQuotaStatus(t *testing.T) {
	tests := []struct {
		name     string
		percent  float64
		expected string
	}{
		{"ok_low", 0.0, "ok"},
		{"ok_mid", 50.0, "ok"},
		{"ok_high", 79.9, "ok"},
		{"warning_threshold", 80.0, "warning"},
		{"warning_mid", 90.0, "warning"},
		{"warning_high", 94.9, "warning"},
		{"critical_threshold", 95.0, "critical"},
		{"critical_high", 100.0, "critical"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getQuotaStatus(tt.percent)
			if got != tt.expected {
				t.Errorf("getQuotaStatus(%v) = %q, want %q", tt.percent, got, tt.expected)
			}
		})
	}
}

func TestQuotaStatusOutput_Struct(t *testing.T) {
	// Verify the struct embeds RobotResponse correctly
	output := QuotaStatusOutput{
		RobotResponse: NewRobotResponse(true),
		Quota: QuotaInfo{
			LastUpdated:   "2026-01-15T10:30:00Z",
			CautAvailable: true,
			Providers: map[string]ProviderQuota{
				"claude": {
					UsagePercent: 45.0,
					RequestsUsed: 450,
					TokensUsed:   45000,
					CostUSD:      12.50,
					Status:       "ok",
				},
			},
			TotalCostToday: 12.50,
			HasWarning:     false,
			HasCritical:    false,
		},
	}

	if !output.Success {
		t.Error("Expected Success to be true")
	}

	if output.Timestamp == "" {
		t.Error("Expected Timestamp to be set")
	}

	if !output.Quota.CautAvailable {
		t.Error("Expected CautAvailable to be true")
	}

	claude, ok := output.Quota.Providers["claude"]
	if !ok {
		t.Fatal("Expected claude provider in Providers map")
	}

	if claude.UsagePercent != 45.0 {
		t.Errorf("Expected UsagePercent 45.0, got %v", claude.UsagePercent)
	}

	if claude.Status != "ok" {
		t.Errorf("Expected Status 'ok', got %q", claude.Status)
	}
}

func TestQuotaCheckOutput_Struct(t *testing.T) {
	output := QuotaCheckOutput{
		RobotResponse: NewRobotResponse(true),
		Provider:      "openai",
		Quota: ProviderQuota{
			UsagePercent: 85.0,
			RequestsUsed: 850,
			TokensUsed:   170000,
			CostUSD:      25.00,
			Status:       "warning",
		},
	}

	if !output.Success {
		t.Error("Expected Success to be true")
	}

	if output.Provider != "openai" {
		t.Errorf("Expected Provider 'openai', got %q", output.Provider)
	}

	if output.Quota.Status != "warning" {
		t.Errorf("Expected Status 'warning', got %q", output.Quota.Status)
	}
}

func TestQuotaInfo_Warning(t *testing.T) {
	// Test that HasWarning is set correctly based on provider quotas
	qi := QuotaInfo{
		Providers: map[string]ProviderQuota{
			"claude": {UsagePercent: 45.0, Status: "ok"},
			"openai": {UsagePercent: 82.0, Status: "warning"},
		},
	}

	// Check warning detection (would be set by PrintQuotaStatus)
	hasWarning := false
	for _, p := range qi.Providers {
		if p.UsagePercent >= 80.0 && p.UsagePercent < 95.0 {
			hasWarning = true
		}
	}

	if !hasWarning {
		t.Error("Expected to detect warning when provider at 82%")
	}
}

func TestQuotaInfo_Critical(t *testing.T) {
	// Test that HasCritical is set correctly
	qi := QuotaInfo{
		Providers: map[string]ProviderQuota{
			"claude": {UsagePercent: 96.0, Status: "critical"},
		},
	}

	hasCritical := false
	for _, p := range qi.Providers {
		if p.UsagePercent >= 95.0 {
			hasCritical = true
		}
	}

	if !hasCritical {
		t.Error("Expected to detect critical when provider at 96%")
	}
}

func TestProviderQuota_Fields(t *testing.T) {
	pq := ProviderQuota{
		UsagePercent:  75.5,
		RequestsUsed:  1000,
		RequestsLimit: 2000,
		TokensUsed:    150000,
		TokensLimit:   200000,
		CostUSD:       50.00,
		ResetAt:       "2026-01-16T00:00:00Z",
		Status:        "ok",
	}

	if pq.UsagePercent != 75.5 {
		t.Errorf("Expected UsagePercent 75.5, got %v", pq.UsagePercent)
	}

	if pq.RequestsUsed != 1000 {
		t.Errorf("Expected RequestsUsed 1000, got %d", pq.RequestsUsed)
	}

	if pq.TokensLimit != 200000 {
		t.Errorf("Expected TokensLimit 200000, got %d", pq.TokensLimit)
	}

	if pq.ResetAt == "" {
		t.Error("Expected ResetAt to be set")
	}
}

func TestCanonicalRobotProvider(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"claude", "claude"},
		{"anthropic", "claude"},
		{"openai", "openai"},
		{"gemini", "gemini"},
		{"google", "gemini"},
		{"google-ai", "gemini"},
		{"GEMINI", "gemini"},
	}

	for _, tt := range tests {
		if got := canonicalRobotProvider(tt.input); got != tt.want {
			t.Fatalf("canonicalRobotProvider(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestGetQuotaCheck_NormalizesProviderAlias(t *testing.T) {
	poller := caut.GetGlobalPoller()
	cache := poller.GetCache()
	snapshot := cache.Snapshot()
	t.Cleanup(func() {
		cache.Clear()
		if snapshot.Status != nil {
			cache.UpdateStatus(snapshot.Status)
		}
		if len(snapshot.Usage) > 0 {
			cache.UpdateAllUsage(snapshot.Usage)
		}
		if snapshot.HasError {
			cache.SetError(errors.New(snapshot.ErrorMessage))
		}
	})

	cache.Clear()
	cache.UpdateStatus(&tools.CautStatus{
		Running:       true,
		Tracking:      true,
		ProviderCount: 1,
		Providers: []tools.CautProvider{
			{Name: "anthropic", Enabled: true, HasQuota: true, QuotaUsed: 62.5},
		},
	})
	cache.UpdateUsage("anthropic", &tools.CautUsage{
		Provider:     "anthropic",
		RequestCount: 12,
		TokensIn:     100,
		TokensOut:    50,
		Cost:         1.25,
		Period:       "day",
	})

	output, err := GetQuotaCheck("claude")
	if err != nil {
		t.Fatalf("GetQuotaCheck() error = %v", err)
	}
	if !output.Success {
		t.Fatalf("GetQuotaCheck() success = false, error=%q", output.Error)
	}
	if output.Provider != "claude" {
		t.Fatalf("Provider = %q, want claude", output.Provider)
	}
	if output.Quota.RequestsUsed != 12 {
		t.Fatalf("RequestsUsed = %d, want 12", output.Quota.RequestsUsed)
	}
	if output.Quota.UsagePercent != 62.5 {
		t.Fatalf("UsagePercent = %v, want 62.5", output.Quota.UsagePercent)
	}
}

func TestGetQuotaStatus_CanonicalizesProviderNames(t *testing.T) {
	poller := caut.GetGlobalPoller()
	cache := poller.GetCache()
	snapshot := cache.Snapshot()
	t.Cleanup(func() {
		cache.Clear()
		if snapshot.Status != nil {
			cache.UpdateStatus(snapshot.Status)
		}
		if len(snapshot.Usage) > 0 {
			cache.UpdateAllUsage(snapshot.Usage)
		}
		if snapshot.HasError {
			cache.SetError(errors.New(snapshot.ErrorMessage))
		}
	})

	cache.Clear()
	cache.UpdateStatus(&tools.CautStatus{
		Running:       true,
		Tracking:      true,
		ProviderCount: 2,
		Providers: []tools.CautProvider{
			{Name: "anthropic", Enabled: true, HasQuota: true, QuotaUsed: 45.0},
			{Name: "gemini", Enabled: true, HasQuota: true, QuotaUsed: 12.0},
		},
	})
	cache.UpdateAllUsage([]tools.CautUsage{
		{Provider: "anthropic", RequestCount: 3, Cost: 0.75},
		{Provider: "gemini", RequestCount: 1, Cost: 0.25},
	})

	output, err := GetQuotaStatus()
	if err != nil {
		t.Fatalf("GetQuotaStatus() error = %v", err)
	}
	if !output.Success {
		t.Fatalf("GetQuotaStatus() success = false, error=%q", output.Error)
	}
	if _, exists := output.Quota.Providers["anthropic"]; exists {
		t.Fatalf("providers should expose canonical claude key, got %+v", output.Quota.Providers)
	}
	if _, exists := output.Quota.Providers["claude"]; !exists {
		t.Fatalf("providers missing canonical claude key: %+v", output.Quota.Providers)
	}
	if _, exists := output.Quota.Providers["gemini"]; !exists {
		t.Fatalf("providers missing gemini key: %+v", output.Quota.Providers)
	}
}

// --robot-quota-status read caut's usage cache, which nothing had filled since
// its background poller was removed: with caut installed it reported
// caut_available and no caut usage at all. A stale cache is now refilled from
// caut itself, here a stand-in answering in caut's v1 contract.
func TestGetQuotaStatusReadsCautUsage(t *testing.T) {
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)

	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "args")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
echo "$*" >> "` + argsLog + `"
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude) pct=82.5 ;;
  codex) pct=30 ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider"; exit 0 ;;
esac
printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"%s","source":"cli","usage":{"primary":{"usedPercent":%s,"windowMinutes":300},"updatedAt":"2026-10-06T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider" "$pct"
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter := tools.NewCautAdapter()
	adapter.InvalidateAvailabilityCache()
	t.Cleanup(adapter.InvalidateAvailabilityCache)

	output, err := GetQuotaStatus()
	if err != nil || !output.Success {
		t.Fatalf("GetQuotaStatus() = %+v, %v", output, err)
	}
	quota := output.Quota
	if !quota.CautAvailable || quota.LastUpdated == "" {
		t.Fatalf("caut_available=%v last_updated=%q, want a caut read", quota.CautAvailable, quota.LastUpdated)
	}
	if claude := quota.Providers["claude"]; claude.UsagePercent != 82.5 || claude.Status != "warning" {
		t.Fatalf("claude quota = %+v, want caut's 82.5%% as a warning", claude)
	}
	if codex := quota.Providers["openai"]; codex.UsagePercent != 30 || codex.Status != "ok" {
		t.Fatalf("openai quota = %+v, want caut's codex 30%%", codex)
	}
	if !quota.HasWarning || quota.HasCritical {
		t.Fatalf("has_warning=%v has_critical=%v, want the 82.5%% warning only", quota.HasWarning, quota.HasCritical)
	}

	check, err := GetQuotaCheck("codex")
	if err != nil || !check.Success || check.Quota.UsagePercent != 30 {
		t.Fatalf("GetQuotaCheck(codex) = %+v, %v; want caut's 30%%", check, err)
	}

	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "usage --format json --provider claude") {
		t.Fatalf("caut was called as %q, want usage --format json --provider <name>", logged)
	}
}

// bd-w9buu: on the reporting host real caut answered codex with only a weekly
// window (85%, later 98%) and --robot-quota-status printed codex as 0% used
// and ok. A stand-in answering with that payload shape now reads as the
// weekly window: 98%, critical, rate limited, with that window's length and
// reset. A weekly cap also binds over an idle session window (claude), and a
// provider caut lists with no window at all is graded unknown, never ok. The
// caam overlay must not replace a percentage caut measured.
func TestGetQuotaStatusReportsTheBindingWindowNeverAFalseOK(t *testing.T) {
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)
	var probed []string
	stubLimits(t, func(_ context.Context, provider string) (*tools.CAAMLimitsResult, error) {
		probed = append(probed, provider)
		return codexPool(t), nil // 34%: a different reading than caut's
	})

	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  codex) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"codex","account":"seat@example.com","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z","identity":{"accountEmail":"seat@example.com","loginMethod":"pro"}}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  claude) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":4,"windowMinutes":300},"secondary":{"usedPercent":36.0,"windowMinutes":10080,"resetsAt":"2026-12-13T20:59:59Z","resetDescription":"in 5 days"}}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  gemini) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"gemini","source":"cli","usage":{"updatedAt":"2026-12-08T08:19:40Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[],"errors":["%s: not configured"],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider" ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter := tools.NewCautAdapter()
	adapter.InvalidateAvailabilityCache()
	t.Cleanup(adapter.InvalidateAvailabilityCache)
	t.Chdir(t.TempDir()) // no rate-limit tracker overlay

	output, err := GetQuotaStatus()
	if err != nil || !output.Success {
		t.Fatalf("GetQuotaStatus() = %+v, %v", output, err)
	}
	quota := output.Quota
	if codex := quota.Providers["openai"]; codex.UsagePercent != 98 || codex.Status != "critical" || !codex.RateLimited ||
		codex.WindowMinutes != 10080 || codex.ResetAt != "2026-12-14T20:55:36Z" || codex.AccountEmail != "seat@example.com" {
		t.Fatalf("openai quota = %+v, want caut's weekly 98%% as critical and rate limited, with its window and reset", codex)
	}
	if claude := quota.Providers["claude"]; claude.UsagePercent != 36 || claude.Status != "ok" || claude.WindowMinutes != 10080 ||
		claude.ResetDescription != "in 5 days" || claude.RateLimited {
		t.Fatalf("claude quota = %+v, want the binding weekly window's 36%% over the 4%% session window", claude)
	}
	if gemini := quota.Providers["gemini"]; gemini.Status != "unknown" || gemini.UsagePercent != 0 || gemini.HasUsageData {
		t.Fatalf("gemini quota = %+v, want status unknown for a provider caut measured no window for", gemini)
	}
	if !quota.HasCritical {
		t.Fatalf("has_critical=%v, want the 98%% weekly window flagged", quota.HasCritical)
	}
	if len(probed) == 0 {
		t.Fatal("caam overlay never ran; the check that it leaves caut's readings alone proved nothing")
	}

	check, err := GetQuotaCheck("gemini")
	if err != nil || !check.Success || check.Quota.Status != "unknown" {
		t.Fatalf("GetQuotaCheck(gemini) = %+v, %v; want status unknown, not ok", check, err)
	}
	check, err = GetQuotaCheck("codex")
	if err != nil || !check.Success || check.Quota.UsagePercent != 98 || check.Quota.Status != "critical" {
		t.Fatalf("GetQuotaCheck(codex) = %+v, %v; want the weekly 98%% as critical", check, err)
	}
}

// A window caut reports for one model or one plan slice is not the account's
// quota. With the payload caut makes of its own gemini fixture (Pro 75%,
// Flash 0%, Flash-Lite 100%), reading every window printed gemini as 100%,
// critical and rate limited; claude's spent Opus allowance and cursor's API
// slice did the same. Each provider reads its account-wide window and nothing
// is critical.
func TestGetQuotaStatusDoesNotGradeAModelScopedWindowAsTheAccount(t *testing.T) {
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)
	stubLimits(t, func(context.Context, string) (*tools.CAAMLimitsResult, error) {
		return nil, errors.New("no caam seats")
	})

	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  gemini) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  claude) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"},"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  cursor) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-11-15T00:00:00Z","command":"usage","data":[{"provider":"cursor","source":"web","usage":{"primary":{"usedPercent":44.0,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"secondary":{"usedPercent":12.0,"windowMinutes":43200},"tertiary":{"usedPercent":97.0,"windowMinutes":43200},"updatedAt":"2026-11-15T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider" ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter := tools.NewCautAdapter()
	adapter.InvalidateAvailabilityCache()
	t.Cleanup(adapter.InvalidateAvailabilityCache)
	t.Chdir(t.TempDir()) // no rate-limit tracker overlay

	output, err := GetQuotaStatus()
	if err != nil || !output.Success {
		t.Fatalf("GetQuotaStatus() = %+v, %v", output, err)
	}
	quota := output.Quota
	if gemini := quota.Providers["gemini"]; gemini.UsagePercent != 75 || gemini.Status != "ok" || gemini.RateLimited ||
		gemini.ResetAt != "2030-01-02T04:04:05Z" {
		t.Fatalf("gemini quota = %+v, want Pro's 75%%, ok and not rate limited, with Pro's reset", gemini)
	}
	if claude := quota.Providers["claude"]; claude.UsagePercent != 56 || claude.Status != "ok" || claude.RateLimited || claude.WindowMinutes != 10080 {
		t.Fatalf("claude quota = %+v, want the all-models weekly 56%%, not the spent Opus allowance", claude)
	}
	if cursor := quota.Providers["cursor"]; cursor.UsagePercent != 44 || cursor.Status != "ok" || cursor.RateLimited {
		t.Fatalf("cursor quota = %+v, want the plan total's 44%%, not its API slice", cursor)
	}
	if quota.HasCritical || quota.HasWarning {
		t.Fatalf("has_critical=%v has_warning=%v, want neither: no account-wide window is at 80%%", quota.HasCritical, quota.HasWarning)
	}

	check, err := GetQuotaCheck("gemini")
	if err != nil || !check.Success || check.Quota.UsagePercent != 75 || check.Quota.Status != "ok" || check.Quota.RateLimited {
		t.Fatalf("GetQuotaCheck(gemini) = %+v, %v; want Pro's 75%% as ok", check, err)
	}
}

// bd-b4p46: with the model-scoped windows no longer read as the account's
// quota, --robot-quota-status reported them nowhere, so a claude account whose
// Opus allowance is spent read 56% and ok with nothing saying an Opus-pinned
// agent cannot work. Each provider now names the window its reading comes
// from and lists its scoped windows by model, without grading them as the
// account. The claude payload is caut's exhausted_fable_json shape with the
// spent allowance on Opus (seven_day_opus, which caut also puts in tertiary);
// gemini's is caut's tests/fixtures/gemini/quota.json.
func TestGetQuotaStatusListsModelScopedWindows(t *testing.T) {
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)
	stubLimits(t, func(context.Context, string) (*tools.CAAMLimitsResult, error) {
		return nil, errors.New("no caam seats")
	})

	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z","resetDescription":"in 3 days"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"},"scoped":[{"label":"Opus","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z","resetDescription":"in 3 days"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  gemini) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash","kind":"REQUESTS","isActive":false,"window":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":25.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-future-model","kind":"REQUESTS","isActive":false,"window":{"usedPercent":50.0}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[],"meta":{"format":"json","flags":[],"runtime":"cli"}}' ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"],"meta":{"format":"json","flags":[],"runtime":"cli"}}\n' "$provider" ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter := tools.NewCautAdapter()
	adapter.InvalidateAvailabilityCache()
	t.Cleanup(adapter.InvalidateAvailabilityCache)
	t.Chdir(t.TempDir()) // no rate-limit tracker overlay

	type servedWindow struct {
		Label       string   `json:"label"`
		Kind        string   `json:"kind"`
		Severity    string   `json:"severity"`
		Active      bool     `json:"active"`
		UsedPercent *float64 `json:"used_percent"`
		ResetAt     string   `json:"reset_at"`
	}
	type servedQuota struct {
		UsagePercent  float64        `json:"usage_percent"`
		Status        string         `json:"status"`
		RateLimited   bool           `json:"rate_limited"`
		WindowLabel   string         `json:"window_label"`
		ScopedWindows []servedWindow `json:"scoped_windows"`
	}
	encode := func(v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	output, err := GetQuotaStatus()
	if err != nil || !output.Success {
		t.Fatalf("GetQuotaStatus() = %+v, %v", output, err)
	}
	raw := encode(output)
	var served struct {
		Quota struct {
			Providers   map[string]servedQuota `json:"providers"`
			HasCritical bool                   `json:"has_critical"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}

	claude := served.Quota.Providers["claude"]
	if claude.UsagePercent != 56 || claude.Status != "ok" || claude.RateLimited || claude.WindowLabel != "Weekly" {
		t.Fatalf("claude quota = %+v, want the Weekly window's 56%%, ok and not rate limited", claude)
	}
	if len(claude.ScopedWindows) != 1 {
		t.Fatalf("claude scoped windows = %+v, want the spent Opus allowance", claude.ScopedWindows)
	}
	if opus := claude.ScopedWindows[0]; opus.Label != "Opus" || opus.Kind != "weekly_scoped" || opus.Severity != "critical" ||
		!opus.Active || opus.UsedPercent == nil || *opus.UsedPercent != 100 || opus.ResetAt != "2030-01-04T19:59:59Z" {
		t.Fatalf("claude scoped window = %+v, want Opus at 100%% (critical, active) with its reset", opus)
	}

	gemini := served.Quota.Providers["gemini"]
	if gemini.UsagePercent != 75 || gemini.Status != "ok" || gemini.RateLimited || gemini.WindowLabel != "Pro" {
		t.Fatalf("gemini quota = %+v, want the Pro window's 75%%, ok", gemini)
	}
	var labels []string
	for _, w := range gemini.ScopedWindows {
		if w.UsedPercent == nil {
			t.Fatalf("gemini scoped window %+v has no used_percent", w)
		}
		labels = append(labels, w.Label+" "+w.Kind)
		if w.Label == "gemini-2.5-flash-lite" && *w.UsedPercent != 100 {
			t.Fatalf("gemini Flash-Lite bucket = %+v, want 100%%", w)
		}
	}
	// gemini-2.5-pro INPUT_TOKENS (75%) is the bucket caut copied into the
	// Pro slot, the window_label reading above; it is not listed twice.
	if got, want := strings.Join(labels, ", "), "gemini-2.5-flash REQUESTS, gemini-2.5-flash-lite REQUESTS, gemini-2.5-pro REQUESTS, gemini-future-model REQUESTS"; got != want {
		t.Fatalf("gemini scoped windows = %q, want caut's buckets but the binding one %q", got, want)
	}
	if served.Quota.HasCritical {
		t.Fatal("has_critical set: a spent model window graded the account critical")
	}

	check, err := GetQuotaCheck("claude")
	if err != nil || !check.Success {
		t.Fatalf("GetQuotaCheck(claude) = %+v, %v", check, err)
	}
	var checked struct {
		Quota servedQuota `json:"quota"`
	}
	if err := json.Unmarshal(encode(check), &checked); err != nil {
		t.Fatal(err)
	}
	if checked.Quota.WindowLabel != "Weekly" || len(checked.Quota.ScopedWindows) != 1 || checked.Quota.ScopedWindows[0].Label != "Opus" {
		t.Fatalf("GetQuotaCheck(claude) quota = %+v, want the Weekly reading and the Opus window", checked.Quota)
	}
}

// TestGetQuotaCheck_OmpReportsNoQuotaAPI pins that omp (and its aliases) gets
// an explicit NOT_IMPLEMENTED answer naming the provider-error fallback, not
// "provider not found".
func TestGetQuotaCheck_OmpReportsNoQuotaAPI(t *testing.T) {
	for _, provider := range []string{"omp", "oh-my-pi", " OMP "} {
		out, err := GetQuotaCheck(provider)
		if err != nil {
			t.Fatalf("GetQuotaCheck(%q): %v", provider, err)
		}
		if out.Success || out.ErrorCode != ErrCodeNotImplemented || ExitCodeForResponse(out.RobotResponse) != 2 {
			t.Fatalf("GetQuotaCheck(%q) = success:%v code:%s, want NOT_IMPLEMENTED (exit 2)", provider, out.Success, out.ErrorCode)
		}
		if out.Provider != "omp" || out.Quota.Status != "unsupported" ||
			!strings.Contains(out.Hint, "no quota API") || !strings.Contains(out.Hint, "provider-error classification") {
			t.Fatalf("GetQuotaCheck(%q) = provider:%q status:%q hint:%q", provider, out.Provider, out.Quota.Status, out.Hint)
		}
	}
}

func TestGetQuotaStatus_PayloadMetadataAndRateLimitOverlay(t *testing.T) {
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)

	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "caut 0.6.0"; exit 0; fi
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude)
    echo '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"cli","usage":{"primary":{"usedPercent":96.0,"windowMinutes":300,"resetDescription":"in 2h"},"identity":{"accountEmail":"dev@example.com"}}}],"errors":[]}'
    ;;
  *)
    printf '{"schemaVersion":"caut.v1","generatedAt":"2026-10-06T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"]}\n' "$provider"
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub caut: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter := tools.NewCautAdapter()
	adapter.InvalidateAvailabilityCache()
	t.Cleanup(adapter.InvalidateAvailabilityCache)

	projectDir := t.TempDir()
	tracker := ratelimit.NewRateLimitTracker(projectDir)
	tracker.RecordRateLimitWithCooldown("anthropic", "send", 120)
	if err := tracker.SaveToDir(projectDir); err != nil {
		t.Fatalf("SaveToDir: %v", err)
	}
	t.Chdir(projectDir)

	out, err := GetQuotaStatus()
	if err != nil || !out.Success {
		t.Fatalf("GetQuotaStatus: %+v, %v", out, err)
	}
	if out.Quota.CacheUpdates < 1 {
		t.Fatalf("expected CacheUpdates >= 1, got %d", out.Quota.CacheUpdates)
	}
	claude := out.Quota.Providers["claude"]
	if claude.AccountEmail != "dev@example.com" || claude.WindowMinutes != 300 || !claude.HasUsageData || !claude.RateLimited {
		t.Fatalf("claude provider metadata = %+v, want email=dev@example.com window=300 has_usage=true rate_limited=true", claude)
	}
	if claude.RateLimit == nil || !claude.RateLimit.InCooldown || claude.RateLimit.TotalRateLimits != 1 || len(claude.RateLimit.RecentEvents) != 1 {
		t.Fatalf("claude rate_limit overlay = %+v, want active cooldown with 1 event", claude.RateLimit)
	}
}
