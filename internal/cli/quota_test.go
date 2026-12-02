package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/quota"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

func TestQuotaCLI_RateLimitsAndCooldownManagement(t *testing.T) {
	projectDir := t.TempDir()
	tracker := ratelimit.NewRateLimitTracker(projectDir)
	tracker.RecordRateLimitWithCooldown("anthropic", "spawn", 180)
	tracker.RecordRateLimitWithCooldown("openai", "send", 90)
	if err := tracker.SaveToDir(projectDir); err != nil {
		t.Fatalf("SaveToDir: %v", err)
	}
	t.Chdir(projectDir)

	inspectOut, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "quota", "--rate-limits", "--json")
		return runErr
	})
	if err != nil {
		t.Fatalf("quota --rate-limits --json: %v", err)
	}
	var inspectPayload struct {
		Success   bool                         `json:"success"`
		Action    string                       `json:"action"`
		Providers []quotaRateLimitProviderView `json:"providers"`
	}
	if err := json.Unmarshal([]byte(inspectOut), &inspectPayload); err != nil {
		t.Fatalf("unmarshal inspect JSON: %v\nout=%s", err, inspectOut)
	}
	if !inspectPayload.Success || len(inspectPayload.Providers) != 2 || !inspectPayload.Providers[0].InCooldown {
		t.Fatalf("unexpected rate-limits inspect payload: %+v", inspectPayload)
	}

	clearOut, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "quota", "--clear-cooldown", "anthropic", "--json")
		return runErr
	})
	if err != nil {
		t.Fatalf("quota --clear-cooldown anthropic --json: %v", err)
	}
	if err := json.Unmarshal([]byte(clearOut), &inspectPayload); err != nil {
		t.Fatalf("unmarshal clear-cooldown JSON: %v", err)
	}
	if inspectPayload.Providers[0].Provider != "anthropic" || inspectPayload.Providers[0].InCooldown {
		t.Fatalf("expected anthropic cooldown cleared, got %+v", inspectPayload.Providers)
	}

	resetOneOut, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "quota", "--reset-rate-limit", "openai", "--json")
		return runErr
	})
	if err != nil {
		t.Fatalf("quota --reset-rate-limit openai --json: %v", err)
	}
	if err := json.Unmarshal([]byte(resetOneOut), &inspectPayload); err != nil {
		t.Fatalf("unmarshal reset-rate-limit JSON: %v", err)
	}
	if len(inspectPayload.Providers) != 1 || inspectPayload.Providers[0].Provider != "anthropic" {
		t.Fatalf("expected only anthropic remaining after resetting openai, got %+v", inspectPayload.Providers)
	}

	resetAllOut, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "quota", "--reset-all-rate-limits", "--json")
		return runErr
	})
	if err != nil {
		t.Fatalf("quota --reset-all-rate-limits --json: %v", err)
	}
	if err := json.Unmarshal([]byte(resetAllOut), &inspectPayload); err != nil {
		t.Fatalf("unmarshal reset-all JSON: %v", err)
	}
	if len(inspectPayload.Providers) != 0 {
		t.Fatalf("expected zero providers after reset-all, got %+v", inspectPayload.Providers)
	}

	cache := caut.GetGlobalPoller().GetCache()
	cache.UpdateStatus(&tools.CautStatus{Running: true, ProviderCount: 1})
	t.Cleanup(cache.Clear)
	if _, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "quota", "--clear-cache", "--json")
		return runErr
	}); err != nil {
		t.Fatalf("quota --clear-cache --json: %v", err)
	}
	if cache.GetStatus() != nil || cache.GetUpdateCount() != 0 {
		t.Fatalf("expected caut cache cleared, got status=%+v updates=%d", cache.GetStatus(), cache.GetUpdateCount())
	}
}

func TestFormatQuotaTable_HealthAndStaleness(t *testing.T) {
	now := time.Now()
	results := []*quota.QuotaInfo{
		{
			PaneIndex:    1,
			Provider:     quota.ProviderClaude,
			SessionUsage: 24.5,
			WeeklyUsage:  40.0,
			AccountID:    "alice@example.com",
			FetchedAt:    now,
		},
		{
			PaneIndex:    2,
			Provider:     quota.ProviderCodex,
			SessionUsage: 94.0,
			IsLimited:    true,
			FetchedAt:    now.Add(-10 * time.Minute),
		},
		{
			PaneIndex: 3,
			Provider:  quota.ProviderGemini,
			Error:     "probe timeout",
			FetchedAt: now,
		},
	}

	var buf bytes.Buffer
	formatQuotaTable(&buf, results)
	got := buf.String()

	if !strings.Contains(got, "healthy") ||
		!strings.Contains(got, "unhealthy (stale)") ||
		!strings.Contains(got, "unknown") ||
		!strings.Contains(got, "Healthy panes: 1/3 (1 stale)") {
		t.Fatalf("unexpected formatted quota table:\n%s", got)
	}
}

type quotaCommandPane struct {
	index      int
	agentType  tmux.AgentType
	output     string
	captureErr bool
}

// Keep the production quota reader and record every tmux command, including
// rejected writes, so opening an agent menu cannot hide behind a fetch error.
func setupQuotaCommandTransport(t *testing.T, panes []quotaCommandPane) string {
	t.Helper()
	isolateSessionAgentStorage(t)
	root := t.TempDir()
	oldJSON, oldClient := jsonOutput, tmux.DefaultClient
	jsonOutput, tmux.DefaultClient = true, tmux.NewClient("")
	t.Cleanup(func() {
		jsonOutput, tmux.DefaultClient = oldJSON, oldClient
	})
	writeFile := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	var inventory []string
	for _, pane := range panes {
		index := strconv.Itoa(pane.index)
		inventory = append(inventory, strings.Join([]string{
			"%" + index, index, "scan__" + string(pane.agentType) + "_" + index, "node",
			"100", "30", "0", "0", "0", string(pane.agentType), "", "", "0", "[]",
		}, tmux.FieldSeparator))
		if !pane.captureErr {
			writeFile("pane-"+index, pane.output, 0o600)
		}
	}
	writeFile("panes", strings.Join(inventory, "\n")+"\n", 0o600)
	writeFile("sessions", strings.Join([]string{"scan", "1", "0", "1700000000", root}, tmux.FieldSeparator)+"\n", 0o600)
	writeFile("calls", "", 0o600)
	writeFile("tmux", `#!/bin/sh
printf '%s\n' "$*" >> "$NTM_QUOTA_COMMAND_ROOT/calls"
case "$1" in
  list-sessions) cat "$NTM_QUOTA_COMMAND_ROOT/sessions" ;;
  list-panes) cat "$NTM_QUOTA_COMMAND_ROOT/panes" ;;
  capture-pane)
    target=
    start=
    shift
    while [ "$#" -gt 0 ]; do
      case "$1" in
        -t) target=$2; shift 2 ;;
        -S) start=$2; shift 2 ;;
        *) shift ;;
      esac
    done
    if [ "$start" != 0 ]; then
      printf "You've hit your usage limit in old scrollback.\n"
      exit 0
    fi
    cat "$NTM_QUOTA_COMMAND_ROOT/pane-${target#%}"
    ;;
  *) echo "unexpected tmux mutation: $*" >&2; exit 2 ;;
esac
`, 0o700)
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(root, "tmux"))
	t.Setenv("NTM_QUOTA_COMMAND_ROOT", root)
	return filepath.Join(root, "calls")
}

func assertQuotaCommandReadsOnly(t *testing.T, logPath string, wantCaptures []int) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var captures []int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "list-sessions", "list-panes":
		case "capture-pane":
			if len(fields) != 6 || fields[1] != "-t" || fields[3] != "-p" || fields[4] != "-S" || fields[5] != "0" {
				t.Fatalf("quota read historical output: %q\nall commands:\n%s", line, data)
			}
			index, err := strconv.Atoi(strings.TrimPrefix(fields[2], "%"))
			if err != nil {
				t.Fatalf("capture target %q: %v", fields[2], err)
			}
			captures = append(captures, index)
		default:
			t.Fatalf("quota attempted a non-read command: %q\nall commands:\n%s", line, data)
		}
	}
	if !reflect.DeepEqual(captures, wantCaptures) {
		t.Fatalf("captured panes = %v, want %v\nall commands:\n%s", captures, wantCaptures, data)
	}
}

func TestQuotaCommandScansReadOnly(t *testing.T) {
	logPath := setupQuotaCommandTransport(t, []quotaCommandPane{
		{index: 8200, agentType: tmux.AgentUser},
		{index: 8201, agentType: tmux.AgentClaude, output: "Usage\nCurrent session: 0% used\nEsc to cancel"},
		{index: 8202, agentType: tmux.AgentCodex, output: "You've hit your usage limit. Try again at 7:00 PM."},
		{index: 8203, agentType: tmux.AgentGemini, output: "Quota exceeded"},
		{index: 8204, agentType: tmux.AgentAntigravity, output: "Quota exceeded\nProcessing file changes\nesc to cancel"},
		{index: 8205, agentType: tmux.AgentClaude, output: "Session: 100%\nMemory usage: 99%\nContext usage: 99%\nPlease wait while I retry the operation."},
		{index: 8206, agentType: tmux.AgentGemini, captureErr: true},
		{index: 8207, agentType: tmux.AgentOmp},
	})
	cmd := newQuotaCmd()
	cmd.SetArgs([]string{"scan"})
	out, err := captureStdout(t, func() error { return cmd.ExecuteContext(t.Context()) })
	if err != nil {
		t.Fatalf("quota command: %v\n%s", err, out)
	}
	assertQuotaCommandReadsOnly(t, logPath, []int{8201, 8202, 8203, 8204, 8205, 8206})
	var readings []*quota.QuotaInfo
	if err := json.Unmarshal([]byte(out), &readings); err != nil {
		t.Fatalf("quota JSON: %v\n%s", err, out)
	}
	if len(readings) != 7 {
		t.Fatalf("quota returned %d readings, want 7: %+v", len(readings), readings)
	}
	for i, reading := range readings {
		if reading == nil || reading.PaneIndex != 8201+i {
			t.Fatalf("quota omitted or misidentified pane %d: %+v", 8201+i, reading)
		}
	}
	if readings[0].Health() != quota.HealthHealthy || readings[0].SessionUsage != 0 {
		t.Fatalf("explicit zero quota must be a known reading: %+v", readings[0])
	}
	for _, reading := range readings[1:3] {
		if !reading.IsLimited || reading.Error != "" {
			t.Fatalf("visible provider refusal was lost: %+v", reading)
		}
	}
	for _, reading := range readings[3:] {
		if reading.Health() != quota.HealthUnknown || reading.IsLimited {
			t.Fatalf("busy, missing, failed or unsupported evidence was treated as known quota: %+v", reading)
		}
	}
}

func TestQuotaCommandHonorsCancellation(t *testing.T) {
	logPath := setupQuotaCommandTransport(t, []quotaCommandPane{
		{index: 8220, agentType: tmux.AgentClaude, output: "Usage\nCurrent session: 10% used\nEsc to cancel"},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := newQuotaCmd()
	cmd.SetArgs([]string{"scan"})
	_, err := captureStdout(t, func() error { return cmd.ExecuteContext(ctx) })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("quota command error = %v, want cancellation", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("canceled quota command still contacted tmux:\n%s", data)
	}
}
