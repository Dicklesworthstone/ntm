package robot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestDefaultIsWorkingOptions(t *testing.T) {
	opts := DefaultIsWorkingOptions()

	if opts.LinesCaptured != 100 {
		t.Errorf("expected LinesCaptured=100, got %d", opts.LinesCaptured)
	}
	if opts.Verbose {
		t.Error("expected Verbose=false")
	}
	if opts.Session != "" {
		t.Errorf("expected empty Session, got %q", opts.Session)
	}
	if len(opts.Panes) != 0 {
		t.Errorf("expected empty Panes, got %v", opts.Panes)
	}
}

func TestPrintIsWorkingFailureReturnsTypedErrorAndRawJSON(t *testing.T) {
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatTOON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	stdout, err := captureStdout(t, func() error {
		return PrintIsWorking(t.Context(), IsWorkingOptions{Session: "ntm-is-working-missing-session-for-test"})
	})
	if err == nil {
		t.Fatal("PrintIsWorking() error = nil, want typed terminal failure")
	}
	var response IsWorkingOutput
	if json.Unmarshal([]byte(stdout), &response) != nil {
		t.Fatalf("stdout is not raw JSON: %q", stdout)
	}
	if response.Success || response.ErrorCode != ErrCodeSessionNotFound || response.OutputFormat != string(FormatJSON) {
		t.Fatalf("response = %+v, want SESSION_NOT_FOUND JSON failure", response)
	}
	if response.Query.PanesRequested == nil || response.Panes == nil || response.Summary.ByRecommendation == nil {
		t.Fatalf("critical collections must be empty, not null: %+v", response)
	}
}

func TestGetIsWorkingCanceledContextReturnsTimeoutWithoutObservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := GetIsWorking(ctx, IsWorkingOptions{Session: "must-not-observe"})
	if err != nil {
		t.Fatalf("GetIsWorking() error=%v", err)
	}
	if out == nil || out.Success || out.ErrorCode != ErrCodeTimeout || !strings.Contains(strings.ToLower(out.Error), "canceled") {
		t.Fatalf("canceled is-working output=%+v", out)
	}
}

// Exercise the public JSON surface with live and retained Antigravity panes sharing one
// active window. Every invocation creates a fresh observer, matching a robot
// polling loop: the idle verdict cannot depend on prior capture history.
func TestPrintIsWorkingAntigravityIdleWithBusySibling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	const transport = `#!/bin/sh
set -eu
case "$1" in
  -V) printf 'tmux 3.6a\n' ;;
  has-session) ;;
  list-panes) printf '%s\n' "$NTM_AGY_TEST_PANES" ;;
  capture-pane)
    target=
    while [ "$#" -gt 0 ]; do
      if [ "$1" = -t ]; then shift; target="$1"; break; fi
      shift
    done
    case "$target" in
      %1) printf '%s\n' "$NTM_AGY_TEST_IDLE" ;;
      %2) printf '%s\n' "$NTM_AGY_TEST_WORKING" ;;
      *) printf 'unexpected capture target: %s\n' "$target" >&2; exit 1 ;;
    esac
    ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 1 ;;
esac
`
	binary := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(binary, []byte(transport), 0o700); err != nil {
		t.Fatalf("write tmux transport: %v", err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	t.Setenv("NTM_AGY_TEST_IDLE", "Implemented the requested change.\n──────────────────────────────────────────────────\n>\n──────────────────────────────────────────────────\n? for shortcuts")
	t.Setenv("NTM_AGY_TEST_WORKING", "Inspecting the project.\n──────────────────────────────────────────────────\n>\n──────────────────────────────────────────────────\nesc to cancel")
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatJSON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	for range 2 {
		activity := strconv.FormatInt(time.Now().Unix(), 10)
		rows := make([]string, 0, 2)
		for index := 1; index <= 2; index++ {
			rows = append(rows, strings.Join([]string{
				fmt.Sprintf("%%%d", index), strconv.Itoa(index), fmt.Sprintf("s__agy_%d", index),
				"agy", "160", "40", "0", activity, strconv.Itoa(os.Getpid()), "0", "agy", "", "", "0",
			}, tmux.FieldSeparator))
		}
		rows = append(rows, strings.Join([]string{
			"%3", "3", "s__agy_3", "agy", "160", "40", "0", activity, "", "0", "agy", "", "", "1",
		}, tmux.FieldSeparator))
		t.Setenv("NTM_AGY_TEST_PANES", strings.Join(rows, "\n"))
		stdout, err := captureStdout(t, func() error {
			return PrintIsWorking(t.Context(), IsWorkingOptions{Session: "s", LinesCaptured: 100})
		})
		if err != nil {
			t.Fatalf("PrintIsWorking() error = %v; stdout = %q", err, stdout)
		}
		var output IsWorkingOutput
		if err := json.Unmarshal([]byte(stdout), &output); err != nil {
			t.Fatalf("PrintIsWorking() did not emit one JSON document: %v; stdout = %q", err, stdout)
		}
		if !output.Success || output.Summary.TotalPanes != 3 || output.Summary.IdleCount != 1 || output.Summary.WorkingCount != 1 || output.Summary.ErrorCount != 1 {
			t.Fatalf("unexpected work-state summary: %+v", output)
		}
		dead, ok := output.Panes["3"]
		if !ok || !dead.AgentCLIDead || dead.SafeToDispatch || dead.IsIdle || dead.IsWorking ||
			dead.ObservationState != "error" || dead.ObservationFreshness != "fresh" || dead.IndicatorBasis != "pane_dead" ||
			dead.Recommendation != string(agent.RecommendErrorState) {
			t.Fatalf("retained pane = %+v, want a known exited process", dead)
		}
		idle, ok := output.Panes["1"]
		if !ok || idle.AgentType != "agy" || !idle.IsIdle || idle.IsWorking || !idle.SafeToDispatch || idle.Recommendation != string(agent.RecommendSafeToRestart) {
			t.Fatalf("idle agy pane in a busy window = %+v, want dispatchable idle", idle)
		}
		if idle.ObservationState != "idle" || idle.ObservationFreshness != "fresh" {
			t.Fatalf("idle agy observation = %q/%q, want idle/fresh", idle.ObservationState, idle.ObservationFreshness)
		}
		working, ok := output.Panes["2"]
		if !ok || !working.IsWorking || working.IsIdle || working.SafeToDispatch || working.Recommendation != string(agent.RecommendDoNotInterrupt) {
			t.Fatalf("working agy sibling = %+v, want protected active work", working)
		}
	}
}

// GitHub #402: the live Claude Code 2.1.335 /usage panel owns the pane's
// input. Before the fix the narrow frame read as idle and safe to dispatch,
// and the wide frame as rate limited from its per-model breakdown row.
func TestGetIsWorkingClaudeSettingsUsagePanelOwnsInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	const transport = `#!/bin/sh
set -eu
case "$1" in
  -V) printf 'tmux 3.6a\n' ;;
  has-session) ;;
  list-panes) printf '%s\n' "$NTM_WORK_FRAME_PANES" ;;
  capture-pane) printf '%s' "$NTM_WORK_FRAME_CAPTURE" ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 1 ;;
esac
`
	binary := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(binary, []byte(transport), 0o700); err != nil {
		t.Fatalf("write tmux transport: %v", err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	for _, tc := range []struct {
		name    string
		width   int
		capture string
	}{
		{"wide", 110, claudeSettingsUsageWideFixture},
		{"narrow", 46, claudeSettingsUsageNarrowFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NTM_WORK_FRAME_CAPTURE", "✻ Worked for 2m · done 9:41 PM\n"+tc.capture)
			t.Setenv("NTM_WORK_FRAME_PANES", strings.Join([]string{
				"%1", "1", "s__cc_1", "cc", strconv.Itoa(tc.width), "40", "0",
				strconv.FormatInt(time.Now().Unix(), 10), strconv.Itoa(os.Getpid()), "0", "cc", "", "", "0",
			}, tmux.FieldSeparator))
			output, err := GetIsWorking(t.Context(), IsWorkingOptions{Session: "s", LinesCaptured: 100})
			if err != nil || output == nil || !output.Success {
				t.Fatalf("GetIsWorking() = %+v, err=%v", output, err)
			}
			pane, ok := output.Panes["1"]
			if !ok || pane.IsWorking || pane.IsIdle || pane.IsRateLimited || pane.SafeToDispatch ||
				pane.Recommendation != string(RecommendManualIntervention) || pane.IndicatorBasis != "interactive_gate" {
				t.Fatalf("pane = %+v; want an input-owning usage panel: not working, idle or rate limited, MANUAL_INTERVENTION via interactive_gate", pane)
			}
		})
	}
}

// A short pane's historical markers must not override the canonical visible
// frame, and a final parser or modal blocker must veto SafeToDispatch even
// when the canonical observation recognizes idle composer chrome.
func TestPrintIsWorkingUsesVisibleFrameAndFinalDispatchVerdict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	const transport = `#!/bin/sh
set -eu
case "$1" in
  -V) printf 'tmux 3.6a\n' ;;
  has-session) ;;
  list-panes) printf '%s\n' "$NTM_WORK_FRAME_PANES" ;;
  capture-pane) printf '%s' "$NTM_WORK_FRAME_CAPTURE" ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 1 ;;
esac
`
	binary := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(binary, []byte(transport), 0o700); err != nil {
		t.Fatalf("write tmux transport: %v", err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatJSON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	const codexIdle = "› Ask Codex to do anything\n47% context left\n? for shortcuts"
	const agyIdle = ">\n──────────────────────────────────────────────────\n? for shortcuts"
	const agyModelFooter = "? for shortcuts   auto · Gemini 4 Neon · xhigh"
	const codexBusy = "• Working (12s • esc to interrupt)\n" + codexIdle
	const agyBusy = ">\n──────────────────────────────────────────────────\nesc to cancel"
	for _, tc := range []struct {
		name            string
		agentType       string
		height          int
		capture         string
		wantWorking     bool
		wantIdle        bool
		wantLimited     bool
		wantDispatch    bool
		wantObservation string
		wantRecommend   string
		wantJobs        int
		wantBasis       string
		wantJobWait     bool
	}{
		{
			name: "Claude usage overlay below stale work and limits", agentType: "cc", height: 20,
			capture:         "Rate limit exceeded.\n✻ Simmering… (esc to interrupt · 12s)\n❯\n" + claudeUsageResetFixture,
			wantObservation: "unknown", wantRecommend: string(RecommendManualIntervention), wantBasis: "interactive_gate",
		},
		{
			name: "Claude permissions footer counts shells and monitors", agentType: "cc", height: 20,
			capture:  "✻ Churned for 6s\n───────\n❯\n───────\n⏵⏵ bypass permissions on · 1 shell, 2 monitors · ↓ to manage",
			wantJobs: 3, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(StateWaitingOnJob), wantBasis: "background_job_footer",
		},
		{
			name: "Claude mixed jobs in completion suffix", agentType: "cc", height: 20,
			capture:  "✻ Worked for 5s · done 9:44 AM · 1 shell, 1 monitor still running\n────\n❯",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(StateWaitingOnJob), wantBasis: "background_job_footer",
		},
		{
			name: "Claude background tasks in completion suffix", agentType: "cc", height: 20,
			capture:  "✻ Worked for 5s · done 9:44 AM · 2 background tasks still running\n❯",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(StateWaitingOnJob), wantBasis: "background_job_footer",
		},
		{
			name: "Claude wrapped mixed completion suffix", agentType: "cc", height: 20,
			capture:  "✻ Worked for 5s · done 9:44 AM\n· 1 shell, 1 monitor still running\n❯",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(StateWaitingOnJob), wantBasis: "background_job_footer",
		},
		{
			name: "Claude prompt with background shells", agentType: "cc", height: 20,
			capture:  "❯\n  ⏵⏵ bypass permissions on · 2 shells · ↓ to manage",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(StateWaitingOnJob), wantBasis: "background_job_footer",
		},
		{
			name: "Claude draft with background shells", agentType: "cc", height: 20,
			capture:  "❯ my unsent prompt\n  ⏵⏵ bypass permissions on · 2 shells · ↓ to manage",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Claude management footer with interrupt segment", agentType: "cc", height: 20,
			capture:  "❯\n  ⏵⏵ bypass permissions on · 1 monitor · esc to interrupt · ↓ to manage",
			wantJobs: 1, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "claude_live_spinner",
		},
		{
			name: "Claude newer completion clears earlier jobs", agentType: "cc", height: 20,
			capture:  "✻ Cooked for 7m 1s · done 4:25 AM · 1 shell still running\n✻ Worked for 13m 34s · done 5:09 AM\n  ⏵⏵ bypass permissions on (shift+tab to cycle)",
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "Codex background terminal at prompt", agentType: "cod", height: 4,
			capture:  "1 background terminal running · /ps to view\n" + codexIdle,
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Codex foreground work alongside terminal", agentType: "cod", height: 4,
			capture:  "• Working (12s • esc to interrupt) · 1 background terminal running · /ps to view\n" + codexIdle,
			wantJobs: 1, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "codex_live_working_indicator",
		},
		{
			name: "Codex custom spinner with truncated terminal status", agentType: "cod", height: 4,
			capture:  "• Estimating brief wait time (5m 41s • esc to interrupt) · 3 background terminals ru…\n" + codexIdle,
			wantJobs: 3, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "codex_live_working_indicator",
		},
		{
			name: "Codex prose bullet does not count as a job footer", agentType: "cod", height: 4,
			capture:  "• Reported status · 1 background terminal running\n" + codexIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "Antigravity feedback survey owns input", agentType: "agy", height: 8,
			capture:         agyIdle + "\nFinished the changes.\n" + antigravitySurveyFixture,
			wantObservation: "unknown", wantRecommend: "MANUAL_INTERVENTION", wantBasis: "interactive_gate",
		},
		{
			name: "Antigravity composer replaces feedback survey", agentType: "agy", height: 8,
			capture:  antigravitySurveyFixture + "\n" + agyIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "Antigravity background work with feedback survey", agentType: "agy", height: 8,
			capture:  antigravitySurveyFixture + "\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity task at prompt", agentType: "agy", height: 4,
			capture:  agyIdle + "\n2 task(s) · /tasks",
			wantJobs: 2, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity full model and effort footer", agentType: "agy", height: 3,
			capture:  ">\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity production background command frame", agentType: "agy", height: 3,
			capture:  ">\n● [23:18:51] npm ci --prefix rigor-mode/scripts/watch-pr ... running\n? for shortcuts    auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity failed tool cell above live background task stays DO_NOT_INTERRUPT", agentType: "agy", height: 8,
			capture:  "● Ran 2 commands (1 failed)\n  Error: planted negative assertion failed\n>\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity ownerless provider error above background task remains ERROR_STATE", agentType: "agy", height: 6,
			capture:  "Error: authentication failed\n>\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendErrorState), wantBasis: "error_indicator",
		},
		{
			name: "Antigravity prose rate limit with background task", agentType: "agy", height: 6,
			capture:  "The rate limit configuration and capacity look correct.\n>\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity tool quota with background task", agentType: "agy", height: 7,
			capture:  "● Ran 1 command\n  Quota exceeded; retry in 60s\n>\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "background_job_footer",
		},
		{
			name: "Antigravity real quota wall with background task", agentType: "agy", height: 6,
			capture:  "Quota exceeded; retry in 60s\n>\n──────────────────────────────────────────────────\n" + agyModelFooter + " · 1 task(s) · /tasks",
			wantJobs: 1, wantJobWait: true, wantLimited: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendRateLimitedWait), wantBasis: "rate_limit_indicator",
		},
		{
			name: "Antigravity foreground turn supersedes old quota", agentType: "agy", height: 5,
			capture:     "Quota exceeded; retry in 60s\n" + agyBusy,
			wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt), wantBasis: "live_window_thinking",
		},
		{
			name: "Antigravity clean model footer", agentType: "agy", height: 3,
			capture:  ">\n? for shortcuts                                          auto · Gemini 4 Neon · xhigh",
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "Antigravity clean redraw clears model footer jobs", agentType: "agy", height: 3,
			capture:  ">\n" + agyModelFooter + " · 1 task(s) · /tasks\n" + agyModelFooter,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "Antigravity explicit zero model footer", agentType: "agy", height: 3,
			capture:  ">\n" + agyModelFooter + " · 0 task(s) · /tasks",
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "job footer above viewport", agentType: "cod", height: 3,
			capture:  "1 background terminal running\n" + codexIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "rate limit with background terminal", agentType: "cod", height: 5,
			capture:  "Rate limit exceeded\n" + codexIdle + "\n1 background terminal running",
			wantJobs: 1, wantJobWait: true, wantLimited: true, wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendRateLimitedWait), wantBasis: "rate_limit_indicator",
		},
		{
			name: "codex spinner above viewport", agentType: "cod", height: 3, capture: codexBusy,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "codex spinner inside viewport", agentType: "cod", height: 4, capture: codexBusy,
			wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt),
		},
		{
			name: "unknown height retains busy evidence", agentType: "cod", height: 0, capture: codexBusy,
			wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt),
		},
		{
			name: "antigravity cancel hint above viewport", agentType: "agy", height: 3, capture: "esc to cancel\n" + agyIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "antigravity cancel hint inside viewport", agentType: "agy", height: 3, capture: agyBusy,
			wantWorking: true, wantObservation: "working", wantRecommend: string(agent.RecommendDoNotInterrupt),
		},
		{
			name: "rate limit above viewport", agentType: "cod", height: 3, capture: "Rate limit exceeded\n" + codexIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "visible rate limit vetoes idle observation", agentType: "cod", height: 4, capture: "Rate limit exceeded\n" + codexIdle,
			wantLimited: true, wantObservation: "idle", wantRecommend: string(agent.RecommendRateLimitedWait),
		},
		{
			name: "interactive gate above viewport", agentType: "agy", height: 3, capture: "Do you trust the contents of this project?\n" + agyIdle,
			wantIdle: true, wantDispatch: true, wantObservation: "idle", wantRecommend: string(agent.RecommendSafeToRestart),
		},
		{
			name: "visible interactive gate vetoes idle observation", agentType: "agy", height: 4, capture: "Do you trust the contents of this project?\n" + agyIdle,
			wantObservation: "idle", wantRecommend: "MANUAL_INTERVENTION",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NTM_WORK_FRAME_CAPTURE", tc.capture)
			t.Setenv("NTM_WORK_FRAME_PANES", strings.Join([]string{
				"%1", "1", "s__" + tc.agentType + "_1", tc.agentType, "160", strconv.Itoa(tc.height), "0",
				strconv.FormatInt(time.Now().Unix(), 10), strconv.Itoa(os.Getpid()), "0", tc.agentType, "", "", "0",
			}, tmux.FieldSeparator))
			stdout, err := captureStdout(t, func() error {
				return PrintIsWorking(t.Context(), IsWorkingOptions{Session: "s", LinesCaptured: 100, Verbose: true})
			})
			if err != nil {
				t.Fatalf("PrintIsWorking() error = %v; stdout = %q", err, stdout)
			}
			var output IsWorkingOutput
			if err := json.Unmarshal([]byte(stdout), &output); err != nil {
				t.Fatalf("PrintIsWorking() did not emit one JSON document: %v; stdout = %q", err, stdout)
			}
			if !output.Success || output.Summary.TotalPanes != 1 {
				t.Fatalf("unexpected work-state response: %+v", output)
			}
			pane, ok := output.Panes["1"]
			if pane.BackgroundJobCount != tc.wantJobs || pane.WaitingOnOwnJob != tc.wantJobWait ||
				(tc.wantBasis != "" && pane.IndicatorBasis != tc.wantBasis) {
				t.Fatalf("background work verdict = %+v, want jobs=%d basis=%q", pane, tc.wantJobs, tc.wantBasis)
			}
			if !ok || pane.AgentType != tc.agentType || pane.IsWorking != tc.wantWorking ||
				pane.IsIdle != tc.wantIdle || pane.IsRateLimited != tc.wantLimited ||
				pane.SafeToDispatch != tc.wantDispatch || pane.Recommendation != tc.wantRecommend ||
				pane.ObservationState != tc.wantObservation || pane.ObservationFreshness != "fresh" {
				t.Fatalf("work-state verdict = %+v; want working=%v idle=%v limited=%v dispatch=%v observation=%s recommendation=%s",
					pane, tc.wantWorking, tc.wantIdle, tc.wantLimited, tc.wantDispatch, tc.wantObservation, tc.wantRecommend)
			}
			if pane.RawSample != tc.capture {
				t.Fatalf("verbose diagnostic lost full capture: got %q, want %q", pane.RawSample, tc.capture)
			}
			if got := output.Summary.ByRecommendation[tc.wantRecommend]; len(got) != 1 || got[0] != "1" {
				t.Fatalf("summary recommendations = %v, want pane 1 in %s", output.Summary.ByRecommendation, tc.wantRecommend)
			}
			if (output.Summary.WorkingCount == 1) != tc.wantWorking ||
				(output.Summary.IdleCount == 1) != tc.wantIdle ||
				(output.Summary.RateLimitedCount == 1) != tc.wantLimited {
				t.Fatalf("summary contradicts final pane verdict: %+v", output.Summary)
			}
		})
	}
}

func TestParsePaneSelectorsArg_Matrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		input     string
		expected  []string
		expectErr bool
	}{
		{
			name:     "empty string returns empty slice",
			input:    "",
			expected: []string{},
		},
		{
			name:     "all keyword returns empty slice",
			input:    "all",
			expected: []string{},
		},
		{
			name:     "ALL uppercase returns empty slice",
			input:    "ALL",
			expected: []string{},
		},
		{
			name:     "single pane",
			input:    "2",
			expected: []string{"2"},
		},
		{
			name:     "mixed N, W.P, and %N selectors with dedupe",
			input:    "1, 2.0, %7, 2.0",
			expected: []string{"1", "2.0", "%7"},
		},
		{
			name:     "pane zero is valid",
			input:    "0",
			expected: []string{"0"},
		},
		{
			name:      "negative pane is invalid",
			input:     "-1",
			expectErr: true,
		},
		{
			name:      "non-numeric is invalid",
			input:     "abc",
			expectErr: true,
		},
		{
			name:      "mixed valid and invalid",
			input:     "1,abc,3",
			expectErr: true,
		},
		{
			name:      "trailing comma rejected",
			input:     "1,2,",
			expectErr: true,
		},
		{
			name:      "leading comma rejected",
			input:     ",1,2",
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, err := ParsePaneSelectorsArg(tc.input)

			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error for input %q, got nil", tc.input)
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error for input %q: %v", tc.input, err)
				return
			}

			if len(result) != len(tc.expected) {
				t.Errorf("expected %v, got %v", tc.expected, result)
				return
			}

			for i, v := range tc.expected {
				if result[i] != v {
					t.Errorf("at index %d: expected %q, got %q", i, v, result[i])
				}
			}
		})
	}
}

func TestParsePaneSelectorsArg(t *testing.T) {
	selectors, err := ParsePaneSelectorsArg(" 1,1.0,%7,1 ")
	if err != nil {
		t.Fatalf("ParsePaneSelectorsArg() error = %v", err)
	}
	want := []string{"1", "1.0", "%7"}
	if len(selectors) != len(want) {
		t.Fatalf("selectors = %v, want %v", selectors, want)
	}
	for index := range want {
		if selectors[index] != want[index] {
			t.Fatalf("selectors[%d] = %q, want %q", index, selectors[index], want[index])
		}
	}
	for _, input := range []string{"-1", "1.x", "%x", " ", ",", "1,", ",1", "1,,2"} {
		if _, err := ParsePaneSelectorsArg(input); err == nil {
			t.Errorf("ParsePaneSelectorsArg(%q) expected error", input)
		}
	}

	for _, input := range []string{"", "all", " ALL "} {
		selectors, err := ParsePaneSelectorsArg(input)
		if err != nil {
			t.Errorf("ParsePaneSelectorsArg(%q) error = %v", input, err)
			continue
		}
		if len(selectors) != 0 {
			t.Errorf("ParsePaneSelectorsArg(%q) = %v, want empty default selection", input, selectors)
		}
	}
}

func TestResolveIsWorkingPanesSelectorsDeduplicateAliases(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", WindowIndex: 0, Index: 0, Type: tmux.AgentType("claude")},
		{ID: "%2", WindowIndex: 1, Index: 0, Type: tmux.AgentType("codex")},
	}
	selected, err := resolveIsWorkingPanes("proj", panes, []string{"1", "1.0", "%2"}, nil)
	if err != nil {
		t.Fatalf("resolveIsWorkingPanes() error = %v", err)
	}
	if len(selected) != 1 || selected[0].id != "%2" {
		t.Fatalf("selected = %+v, want one physical pane %%2", selected)
	}

	_, err = resolveIsWorkingPanes("proj", panes, []string{"9.0"}, nil)
	if err == nil || paneSelectorRobotErrorCode(err) != ErrCodePaneNotFound {
		t.Fatalf("missing selector error = %v, code = %q", err, paneSelectorRobotErrorCode(err))
	}
	_, err = resolveIsWorkingPanes("proj", panes, []string{"1.x"}, nil)
	if err == nil || paneSelectorRobotErrorCode(err) != ErrCodeInvalidFlag {
		t.Fatalf("invalid selector error = %v, code = %q", err, paneSelectorRobotErrorCode(err))
	}
}

func TestPaneWorkStatusReportsUnavailableCurrentObservation(t *testing.T) {
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	observation := statuspkg.PaneObservation{
		AgentType: "cod",
		Current: statuspkg.StateObservation{
			Status:     statuspkg.AgentStatus{State: statuspkg.StateUnknown},
			ObservedAt: now,
			Freshness:  statuspkg.FreshnessUnavailable,
			Error:      "capture failed",
		},
	}

	got := paneWorkStatusFromObservation(observation)
	if got.ObservationState != "unknown" || got.ObservationFreshness != "unavailable" {
		t.Fatalf("current observation = %q/%q", got.ObservationState, got.ObservationFreshness)
	}
	if got.SafeToDispatch {
		t.Fatal("unavailable current observation must fail closed")
	}
}

func TestApplyCanonicalWorkSafetyFailsClosed(t *testing.T) {
	working := PaneWorkStatus{IsIdle: true, Recommendation: string(agent.RecommendSafeToRestart)}
	applyCanonicalWorkSafety(&working, statuspkg.PaneObservation{Current: statuspkg.StateObservation{
		Status:    statuspkg.AgentStatus{State: statuspkg.StateWorking},
		Freshness: statuspkg.FreshnessFresh,
	}}, false)
	if !working.IsWorking || working.IsIdle || working.Recommendation != string(agent.RecommendDoNotInterrupt) {
		t.Fatalf("working safety override = %+v", working)
	}

	unknown := PaneWorkStatus{IsIdle: true, Recommendation: string(agent.RecommendSafeToRestart)}
	applyCanonicalWorkSafety(&unknown, statuspkg.PaneObservation{Current: statuspkg.StateObservation{
		Status:    statuspkg.AgentStatus{State: statuspkg.StateUnknown},
		Freshness: statuspkg.FreshnessFresh,
	}}, false)
	if unknown.IsWorking || unknown.IsIdle || unknown.Recommendation != string(agent.RecommendUnknown) {
		t.Fatalf("unknown safety override = %+v", unknown)
	}
}

// TestApplyCanonicalWorkSafetyIdleCorrectsStaleWorking is the #234 guard for the
// idle arm: a canonical idle observation must be able to correct a stale parser
// "working" verdict, but only from an actionable observation and never over a
// live-window override, a rate-limit wall, or an error verdict.
func TestApplyCanonicalWorkSafetyIdleCorrectsStaleWorking(t *testing.T) {
	idleObservation := func() statuspkg.PaneObservation {
		return statuspkg.PaneObservation{Current: statuspkg.StateObservation{
			Status:     statuspkg.AgentStatus{State: statuspkg.StateIdle},
			Freshness:  statuspkg.FreshnessFresh,
			Confidence: 0.95,
		}}
	}

	corrected := PaneWorkStatus{IsWorking: true, Recommendation: string(agent.RecommendDoNotInterrupt)}
	applyCanonicalWorkSafety(&corrected, idleObservation(), false)
	if corrected.IsWorking || !corrected.IsIdle || corrected.Recommendation != string(agent.RecommendSafeToRestart) {
		t.Fatalf("idle safety override = %+v", corrected)
	}

	// Negative case 1: the live-window THINKING override (#133) pins working.
	liveBusy := PaneWorkStatus{IsWorking: true, Recommendation: string(agent.RecommendDoNotInterrupt)}
	applyCanonicalWorkSafety(&liveBusy, idleObservation(), true)
	if !liveBusy.IsWorking || liveBusy.IsIdle || liveBusy.Recommendation != string(agent.RecommendDoNotInterrupt) {
		t.Fatalf("live-busy pane was talked down to idle = %+v", liveBusy)
	}

	// Negative case 2: a weak idle observation is not actionable evidence.
	weak := PaneWorkStatus{IsWorking: true, Recommendation: string(agent.RecommendDoNotInterrupt)}
	weakObservation := idleObservation()
	weakObservation.Current.Confidence = 0.5
	applyCanonicalWorkSafety(&weak, weakObservation, false)
	if !weak.IsWorking || weak.IsIdle {
		t.Fatalf("weak idle evidence flipped the verdict = %+v", weak)
	}

	// Negative case 3: rate-limit and error verdicts keep precedence.
	walled := PaneWorkStatus{IsWorking: true, IsRateLimited: true, Recommendation: string(agent.RecommendRateLimitedWait)}
	applyCanonicalWorkSafety(&walled, idleObservation(), false)
	if walled.Recommendation != string(agent.RecommendRateLimitedWait) || walled.IsIdle {
		t.Fatalf("rate-limited pane was advertised as free = %+v", walled)
	}
	broken := PaneWorkStatus{IsWorking: true, Recommendation: string(agent.RecommendErrorState)}
	applyCanonicalWorkSafety(&broken, idleObservation(), false)
	if broken.Recommendation != string(agent.RecommendErrorState) || broken.IsIdle {
		t.Fatalf("errored pane was advertised as free = %+v", broken)
	}
}

func TestGetRecommendationReason(t *testing.T) {
	tests := []struct {
		name     string
		state    *agent.AgentState
		contains string // substring that should be in the reason
	}{
		{
			name: "working agent",
			state: &agent.AgentState{
				IsWorking: true,
			},
			contains: "actively producing",
		},
		{
			name: "idle agent",
			state: &agent.AgentState{
				IsIdle: true,
			},
			contains: "idle",
		},
		{
			name: "rate limited agent",
			state: &agent.AgentState{
				IsRateLimited: true,
			},
			contains: "rate limit",
		},
		{
			name: "context low with percentage",
			state: &agent.AgentState{
				IsWorking:    true,
				IsContextLow: true,
				ContextRemaining: func() *float64 {
					v := 15.0
					return &v
				}(),
			},
			contains: "15%",
		},
		{
			name: "context low without percentage",
			state: &agent.AgentState{
				IsWorking:    true,
				IsContextLow: true,
			},
			contains: "low context",
		},
		{
			name: "error state",
			state: &agent.AgentState{
				IsInError: true,
			},
			contains: "error",
		},
		{
			name:     "unknown state",
			state:    &agent.AgentState{},
			contains: "Could not determine",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reason := getRecommendationReason(tc.state)
			if reason == "" {
				t.Error("expected non-empty reason")
			}
			if !containsSubstring(reason, tc.contains) {
				t.Errorf("reason %q does not contain %q", reason, tc.contains)
			}
		})
	}
}

func TestWorkIndicatorsInitialization(t *testing.T) {
	// Ensure WorkIndicators has proper defaults for JSON marshaling
	indicators := WorkIndicators{}

	// After initialization, Work and Limit should be nil
	// But we need to ensure they're set to empty slices in the code
	if indicators.Work != nil {
		t.Error("expected Work to be nil by default")
	}
	if indicators.Limit != nil {
		t.Error("expected Limit to be nil by default")
	}
}

func TestPaneWorkStatusDefaults(t *testing.T) {
	status := PaneWorkStatus{
		AgentType:      "cc",
		Recommendation: "DO_NOT_INTERRUPT",
		Indicators:     WorkIndicators{Work: []string{}, Limit: []string{}},
	}

	if status.AgentType != "cc" {
		t.Errorf("expected AgentType='cc', got %q", status.AgentType)
	}
	if status.IsWorking {
		t.Error("expected IsWorking=false by default")
	}
	if status.IsIdle {
		t.Error("expected IsIdle=false by default")
	}
	if len(status.Indicators.Work) != 0 {
		t.Errorf("expected empty Work indicators, got %v", status.Indicators.Work)
	}
	if len(status.Indicators.Limit) != 0 {
		t.Errorf("expected empty Limit indicators, got %v", status.Indicators.Limit)
	}
}

func TestIsWorkingSummaryInitialization(t *testing.T) {
	summary := IsWorkingSummary{
		ByRecommendation: make(map[string][]string),
	}

	if summary.TotalPanes != 0 {
		t.Errorf("expected TotalPanes=0, got %d", summary.TotalPanes)
	}
	if summary.WorkingCount != 0 {
		t.Errorf("expected WorkingCount=0, got %d", summary.WorkingCount)
	}
	if summary.ByRecommendation == nil {
		t.Error("ByRecommendation should not be nil")
	}
}

func TestIsWorkingQueryFields(t *testing.T) {
	query := IsWorkingQuery{
		PanesRequested: []string{"0.1", "1.0", "%7"},
		LinesCaptured:  100,
	}

	if len(query.PanesRequested) != 3 {
		t.Errorf("expected 3 panes, got %d", len(query.PanesRequested))
	}
	if query.LinesCaptured != 100 {
		t.Errorf("expected LinesCaptured=100, got %d", query.LinesCaptured)
	}
}

func TestIsWorkingOutputStructure(t *testing.T) {
	output := IsWorkingOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test-session",
		Query: IsWorkingQuery{
			PanesRequested: []string{"0.1", "1.0"},
			LinesCaptured:  50,
		},
		Panes: make(map[string]PaneWorkStatus),
		Summary: IsWorkingSummary{
			TotalPanes:       2,
			WorkingCount:     1,
			IdleCount:        1,
			ByRecommendation: map[string][]string{"DO_NOT_INTERRUPT": {"0.1"}, "SAFE_TO_RESTART": {"1.0"}},
		},
	}

	if !output.Success {
		t.Error("expected Success=true")
	}
	if output.Session != "test-session" {
		t.Errorf("expected Session='test-session', got %q", output.Session)
	}
	if output.Query.LinesCaptured != 50 {
		t.Errorf("expected LinesCaptured=50, got %d", output.Query.LinesCaptured)
	}
	if output.Summary.TotalPanes != 2 {
		t.Errorf("expected TotalPanes=2, got %d", output.Summary.TotalPanes)
	}
}

// TestIsLiveBusyOverridesIdleVerdict_Codex pins the predicate that drives the
// #133 fix: when a Codex pane shows live "Working …" + "esc to interrupt"
// chrome, IsLiveBusy must return true so GetIsWorking forces IsWorking=true /
// IsIdle=false and re-derives the recommendation from the corrected state.
// Without this, the same scrollback that --robot-activity classifies as
// THINKING was being marked SAFE_TO_RESTART by --robot-is-working.
//
// The negative case pins that an idle codex prompt does not trip the override
// — otherwise every pane would be locked into the working bucket after any
// ambient match.
func TestIsLiveBusyOverridesIdleVerdict_Codex(t *testing.T) {
	scrollback := `> previous user prompt

• Working (4m 51s • esc to interrupt)
  Reading src/main.rs

`
	if !IsLiveBusy(scrollback, agent.AgentTypeCodex.String(), 0) {
		t.Fatalf("IsLiveBusy(<codex working scrollback>, %q) = false, expected true; the live-window override would not fire and SAFE_TO_RESTART would leak through", agent.AgentTypeCodex.String())
	}

	idleScrollback := `> previous user prompt

  Done.

codex>
`
	if IsLiveBusy(idleScrollback, agent.AgentTypeCodex.String(), 0) {
		t.Fatalf("IsLiveBusy(<idle codex prompt>, %q) = true, expected false; this would falsely keep idle panes out of the SAFE_TO_RESTART bucket", agent.AgentTypeCodex.String())
	}
}

// TestIsLiveBusy_Claude_DefersToOrderingAwareClassifier pins the Fix-6
// behavior: for Claude panes IsLiveBusy must defer to the ordering-aware
// agent.ClaudeActivelyWorking instead of a position-blind CategoryThinking
// match. A STALE spinner ("· Thundering… (4s)") can sit ABOVE a turn-ended
// completion line ("✻ Churned for 6s") in the live window; a bare
// CategoryThinking match would see the stale spinner and report busy,
// overriding the correct idle verdict so the dispatcher sees 0 idle agents
// after every burst and the swarm stalls with ready work waiting.
func TestIsLiveBusy_Claude_DefersToOrderingAwareClassifier(t *testing.T) {
	// Stale spinner ABOVE the most-recent completion line ⇒ turn ended ⇒ idle.
	staleSpinnerAboveCompletion := "· Thundering… (4s)\n" +
		"● final summary of the work\n" +
		"✻ Churned for 6s\n" +
		"────────────\n❯ \n────────────\n"
	if IsLiveBusy(staleSpinnerAboveCompletion, agent.AgentTypeClaudeCode.String(), 0) {
		t.Fatalf("IsLiveBusy(<stale spinner above completion>, claude) = true, expected false; the position-blind CategoryThinking match would override the correct idle verdict and stall the swarm")
	}

	// A genuinely active spinner (most-recent dynamic marker) ⇒ working.
	activeSpinner := "✻ Cooked for 3m 1s\n" +
		"● starting next step\n" +
		"✻ Churning… (ctrl+c to interrupt · 4s)\n" +
		"────────────\n❯ \n"
	if !IsLiveBusy(activeSpinner, agent.AgentTypeClaudeCode.String(), 0) {
		t.Fatalf("IsLiveBusy(<active claude spinner>, claude) = false, expected true; a mid-turn Claude pane must read busy")
	}

	// Alias "cc" must normalize to claude and take the same path.
	if IsLiveBusy(staleSpinnerAboveCompletion, "cc", 0) {
		t.Fatalf("IsLiveBusy(<stale spinner above completion>, cc) = true, expected false; the cc alias must normalize to claude")
	}
}

func TestApplyLiveBusyOverrideRecommendationPrecedence(t *testing.T) {
	activeSpinner := "Error: prior command failed\n" +
		"✻ Germinating… (ctrl+c to interrupt · 5m 56s)\n" +
		"❯\n"
	tests := []struct {
		name  string
		state *agent.AgentState
		want  agent.Recommendation
	}{
		{
			name: "stale error does not override current work",
			state: &agent.AgentState{
				Type:      agent.AgentTypeClaudeCode,
				IsIdle:    true,
				IsInError: true,
			},
			want: agent.RecommendDoNotInterrupt,
		},
		{
			name: "rate limit retains precedence",
			state: &agent.AgentState{
				Type:          agent.AgentTypeClaudeCode,
				IsRateLimited: true,
				IsInError:     true,
			},
			want: agent.RecommendRateLimitedWait,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !applyLiveBusyOverride(activeSpinner, tt.state, 0) {
				t.Fatal("expected live-busy override")
			}
			if !tt.state.IsWorking || tt.state.IsIdle || tt.state.IsInError {
				t.Fatalf("overridden state = %+v", tt.state)
			}
			if got := tt.state.GetRecommendation(); got != tt.want {
				t.Fatalf("recommendation = %q, want %q", got, tt.want)
			}
		})
	}

	currentError := &agent.AgentState{Type: agent.AgentTypeClaudeCode, IsInError: true}
	currentErrorOutput := "· Germinating… (5m 56s)\n" +
		"  ⎿ \u00a0Error: Exit code 1\n" +
		"     current command failed\n❯\n"
	if applyLiveBusyOverride(currentErrorOutput, currentError, 0) {
		t.Fatal("current error after an older spinner must not be overridden")
	}
	if got := currentError.GetRecommendation(); got != agent.RecommendErrorState {
		t.Fatalf("current-error recommendation = %q, want %q", got, agent.RecommendErrorState)
	}

	codexError := &agent.AgentState{Type: agent.AgentTypeCodex, IsInError: true, IsIdle: true}
	codexOutput := "Error: current command failed\n• Working (4s · esc to interrupt)\ncodex>\n"
	if applyLiveBusyOverride(codexOutput, codexError, 0) {
		t.Fatal("position-blind Codex working text must not override a current error")
	}
	if got := codexError.GetRecommendation(); got != agent.RecommendErrorState {
		t.Fatalf("codex current-error recommendation = %q, want %q", got, agent.RecommendErrorState)
	}
}

func TestWorkIndicatorBasisDocumentsAuthoritativeSignals(t *testing.T) {
	parser := agent.NewParser()
	tests := []struct {
		name        string
		output      string
		agentType   agent.AgentType
		liveBusy    bool
		wantWorking bool
		wantIdle    bool
		wantBasis   string
	}{
		{
			name: "stale claude timer yields to finished turn prompt",
			output: "✻ Cogitated for 35m\n" +
				"● completed requested work\n" +
				"✻ Churned for 6s\n" +
				"────────────\n❯ \n────────────\n" +
				"  ⏵⏵ bypass permissions on          ·\n",
			agentType: agent.AgentTypeClaudeCode,
			wantIdle:  true,
			wantBasis: "claude_finished_turn_prompt",
		},
		{
			name: "claude waiting for background terminal remains active",
			output: "Waiting for background terminal\n" +
				"✻ Churning… (ctrl+c to interrupt · 4s)\n" +
				"────────────\n❯ \n────────────\n",
			agentType:   agent.AgentTypeClaudeCode,
			liveBusy:    true,
			wantWorking: true,
			wantBasis:   "claude_live_spinner",
		},
		{
			name: "codex composer placeholder is idle",
			output: "• Ran command\n" +
				"  └ go test ./...\n" +
				"• Turn complete\n\n" +
				"▌ Ask Codex to do something\n" +
				"›\n" +
				"  ⏎ send   ⌃J newline   ⌃T transcript   ⌃C quit\n",
			agentType: agent.AgentTypeCodex,
			wantIdle:  true,
			wantBasis: "codex_composer_placeholder",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, err := parser.ParseWithHint(tt.output, tt.agentType)
			if err != nil {
				t.Fatalf("ParseWithHint: %v", err)
			}
			if state.IsWorking != tt.wantWorking || state.IsIdle != tt.wantIdle {
				t.Fatalf("parsed state = working:%t idle:%t, want working:%t idle:%t", state.IsWorking, state.IsIdle, tt.wantWorking, tt.wantIdle)
			}

			parsed := PaneWorkStatus{IsWorking: state.IsWorking, IsIdle: state.IsIdle}
			final := parsed
			if tt.liveBusy {
				final.IsWorking = true
				final.IsIdle = false
			}
			if got := workIndicatorBasis(state, tt.liveBusy, parsed, final, statuspkg.PaneObservation{}); got != tt.wantBasis {
				t.Fatalf("indicator basis = %q, want %q", got, tt.wantBasis)
			}
		})
	}
}

func TestPaneWorkStatusIndicatorBasisMarshals(t *testing.T) {
	encoded, err := json.Marshal(PaneWorkStatus{IndicatorBasis: "codex_composer_placeholder"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"indicator_basis":"codex_composer_placeholder"`) {
		t.Fatalf("encoded status = %s", encoded)
	}
}

// TestIsLiveBusy_WildcardPatternsDocumentTheUserPaneSkipReason locks in the
// reason GetIsWorking gates the live-window override on `state.Type` being a
// known AI agent: the pattern library carries agent-agnostic CategoryThinking
// patterns (notably the braille spinner, which is unanchored and matches
// anywhere) that will fire on incidental shell output. If the override fired
// on user/unknown panes, a `tar`-style spinner or a starship-flavored prompt
// would falsely flip the pane into the working bucket. The GetIsWorking call
// site's shared isAIAgentLiveBusy guard filters for AI agents specifically so this never reaches
// PaneWorkStatus, but the predicate itself remains permissive — keep this
// test as the load-bearing canary if the wildcard set is ever rewritten.
func TestIsLiveBusy_WildcardPatternsDocumentTheUserPaneSkipReason(t *testing.T) {
	// Braille spinner pattern is `[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]` with Agent: "*", and it is
	// unanchored (no $ at the end of the regex), so any line containing one
	// of those chars matches. With a user hint the predicate still says
	// "live-busy" — so the GetIsWorking site must skip the override for
	// AgentTypeUser to avoid a false flip.
	shellScrollback := `$ tar -xzf data.tar.gz
extracting archive ⠋
`
	if !IsLiveBusy(shellScrollback, agent.AgentTypeUser.String(), 0) {
		t.Fatalf("expected wildcard CategoryThinking match (braille_spinner) on shell scrollback with user hint; if this assertion changes, the GetIsWorking user-pane skip may no longer be needed")
	}
	if isAIAgentLiveBusy(shellScrollback, agent.AgentTypeUser.String(), 0) {
		t.Fatal("shared live-busy guard must reject user panes even when wildcard thinking patterns match")
	}
}

// =============================================================================
// Window-aware pane selection (#170)
// =============================================================================
//
// In a window-per-agent layout (N windows × 1 pane all at window-local index 0)
// the legacy selection (`skip the global minimum index`) excluded every pane,
// and the bare-index response-map key collapsed N panes onto one entry. These
// tests pin both the single-window (unchanged) and multi-window (fixed)
// behavior of the pure selection helpers.

// singleWindowSession models the classic layout: one window, a control pane and
// two agent panes (pane-base-index = 1, so the control pane is index 1).
func singleWindowSession() []tmux.Pane {
	return []tmux.Pane{
		{ID: "%0", WindowIndex: 0, Index: 1, Title: "ctrl"},
		{ID: "%1", WindowIndex: 0, Index: 2, Title: "sess__cc_1"},
		{ID: "%2", WindowIndex: 0, Index: 3, Title: "sess__cod_1"},
	}
}

// windowPerAgentSession models the #170 layout: 3 windows, each with one pane at
// index 0.
func windowPerAgentSession() []tmux.Pane {
	return []tmux.Pane{
		{ID: "%0", WindowIndex: 0, Index: 0, Title: "sess__cc_1"},
		{ID: "%1", WindowIndex: 1, Index: 0, Title: "sess__cod_1"},
		{ID: "%2", WindowIndex: 2, Index: 0, Title: "sess__gmi_1"},
	}
}

func selectedTargets(sel []selectedPane) []string {
	out := make([]string, 0, len(sel))
	for _, s := range sel {
		out = append(out, s.target)
	}
	sort.Strings(out)
	return out
}

func TestSessionSpansMultipleWindows(t *testing.T) {
	if sessionSpansMultipleWindows(singleWindowSession()) {
		t.Error("single-window session reported as multi-window")
	}
	if !sessionSpansMultipleWindows(windowPerAgentSession()) {
		t.Error("window-per-agent session not reported as multi-window")
	}
	if sessionSpansMultipleWindows(nil) {
		t.Error("empty session reported as multi-window")
	}
}

func TestSelectIsWorkingPanes_SingleWindowDefaultSkipsControlPane(t *testing.T) {
	// Default selection (no requested panes): skip the window's lowest index
	// (control pane = 1), keep agent panes 2 and 3. This is unchanged behavior.
	sel := selectIsWorkingPanes("sess", singleWindowSession(), nil)
	if len(sel) != 2 {
		t.Fatalf("expected 2 non-control panes, got %d (%+v)", len(sel), sel)
	}
	gotTargets := selectedTargets(sel)
	wantTargets := []string{"sess:0.2", "sess:0.3"}
	for i, w := range wantTargets {
		if gotTargets[i] != w {
			t.Fatalf("target[%d] = %q, want %q (all: %v)", i, gotTargets[i], w, gotTargets)
		}
	}
}

// adoptedOmpSwarmSession mirrors the live adopted frankengraphdb swarm: one
// window, pane-base-index 1, no user pane, every pane recorded as omp by
// `ntm adopt --omp=1-8` (@ntm_agent_type), one of them showing a title omp set
// for itself.
func adoptedOmpSwarmSession() []tmux.Pane {
	panes := make([]tmux.Pane, 0, 8)
	for i := 1; i <= 8; i++ {
		title := fmt.Sprintf("frankengraphdb__omp_%d", i)
		if i == 4 {
			title = "π ⠙ Bulk Ingestion API Implementation Task"
		}
		panes = append(panes, tmux.Pane{ID: fmt.Sprintf("%%%d", i+2), WindowIndex: 1, Index: i, Title: title, Command: "omp", Type: tmux.AgentOmp})
	}
	return panes
}

// TestSelectIsWorkingPanes_AdoptedSessionWithoutUserPaneKeepsPaneOne is the
// regression for the live report: --robot-is-working (and every surface built
// on it: --robot-agent-health, --robot-smart-restart) silently dropped pane 1
// of an adopted all-agent session because the lowest-index pane was assumed to
// be the control pane.
func TestSelectIsWorkingPanes_AdoptedSessionWithoutUserPaneKeepsPaneOne(t *testing.T) {
	sel := selectIsWorkingPanes("frankengraphdb", adoptedOmpSwarmSession(), nil)
	targets := selectedTargets(sel)
	if len(sel) != 8 || targets[0] != "frankengraphdb:1.1" {
		t.Fatalf("adopted all-agent session selected %v, want all 8 panes including 1.1", targets)
	}

	// A real user pane at the lowest index is still skipped, recorded or not.
	withUser := append([]tmux.Pane{{ID: "%2", WindowIndex: 1, Index: 1, Title: "frankengraphdb__user", Command: "zsh", Type: tmux.AgentUser}},
		adoptedOmpSwarmSession()...)
	for i := 1; i < len(withUser); i++ {
		withUser[i].Index++
	}
	if sel := selectIsWorkingPanes("frankengraphdb", withUser, nil); len(sel) != 8 || selectedTargets(sel)[0] != "frankengraphdb:1.2" {
		t.Fatalf("user-pane session selected %v, want the 8 agents without pane 1", selectedTargets(sel))
	}

	if got := defaultMonitorPaneIndices(adoptedOmpSwarmSession()); len(got) != 8 || got[0] != 1 {
		t.Fatalf("--robot-monitor default panes = %v, want 1..8", got)
	}
}

// TestGetIsWorking_LiveAdoptedSessionIncludesPaneOne drives the real tmux path
// (list-panes → @ntm_agent_type → default selection) on a pane-base-index 1
// session whose panes were all recorded as agents, with no user pane.
func TestGetIsWorking_LiveAdoptedSessionIncludesPaneOne(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	session := fmt.Sprintf("ntm-adopted-no-user-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, ""); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(session)
	if _, err := tmux.DefaultClient.Run("set-option", "-t", session, "pane-base-index", "1"); err != nil {
		t.Fatalf("set pane-base-index: %v", err)
	}
	if _, err := tmux.DefaultClient.Run("respawn-pane", "-k", "-t", tmux.SessionPaneTarget(session)); err != nil {
		t.Fatalf("respawn first pane under pane-base-index 1: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := tmux.DefaultClient.Run("split-window", "-d", "-t", session); err != nil {
			t.Fatalf("split: %v", err)
		}
	}
	panes, err := tmux.GetPanes(session)
	if err != nil {
		t.Fatal(err)
	}
	for _, pane := range panes {
		if err := tmux.DefaultClient.SetPaneAgentTypeContext(t.Context(), pane.ID, tmux.AgentOmp); err != nil {
			t.Fatalf("record omp on %s: %v", pane.ID, err)
		}
	}
	panes, err = tmux.GetPanes(session)
	if err != nil {
		t.Fatal(err)
	}
	minIdx := panes[0].Index
	for _, pane := range panes {
		if pane.Type != tmux.AgentOmp {
			t.Fatalf("pane %s type = %q, want recorded omp", pane.ID, pane.Type)
		}
		if pane.Index < minIdx {
			minIdx = pane.Index
		}
	}

	out, err := GetIsWorking(t.Context(), IsWorkingOptions{Session: session, LinesCaptured: 20})
	if err != nil || !out.Success {
		t.Fatalf("GetIsWorking = (%+v, %v)", out, err)
	}
	if out.Summary.TotalPanes != len(panes) {
		t.Fatalf("total_panes = %d (requested %v), want all %d recorded agent panes", out.Summary.TotalPanes, out.Query.PanesRequested, len(panes))
	}
	if _, ok := out.Panes[strconv.Itoa(minIdx)]; !ok {
		t.Fatalf("lowest-index pane %d missing from %v", minIdx, out.Query.PanesRequested)
	}
}

func TestSelectIsWorkingPanes_WindowPerAgentDoesNotCollapse(t *testing.T) {
	// The bug: every pane shares index 0, so the global-minimum heuristic
	// excluded all of them (total_panes:0). Window-aware selection must keep
	// every window's single pane and address each by window.pane.
	sel := selectIsWorkingPanes("sess", windowPerAgentSession(), nil)
	if len(sel) != 3 {
		t.Fatalf("expected 3 panes (one per window), got %d (%+v)", len(sel), sel)
	}
	gotTargets := selectedTargets(sel)
	wantTargets := []string{"sess:0.0", "sess:1.0", "sess:2.0"}
	for i, w := range wantTargets {
		if gotTargets[i] != w {
			t.Fatalf("target[%d] = %q, want %q (all: %v)", i, gotTargets[i], w, gotTargets)
		}
	}
}

func TestSelectIsWorkingPanes_RequestedBareIndexIsWindowAware(t *testing.T) {
	// Topology-aware bare-index resolution (#172): on a window-per-agent layout
	// a bare `--panes=N` request selects the agent in WINDOW N (consistent with
	// the send/interrupt/restart-pane surfaces), not every window's index-N
	// pane. This makes single-agent dispatch possible on multi-window sessions
	// where every pane shares window-local index 0.
	sess := windowPerAgentSession()

	sel := selectIsWorkingPanes("sess", sess, []int{0})
	if len(sel) != 1 {
		t.Fatalf("expected requested index 0 to match only window 0, got %d", len(sel))
	}
	if got := selectedTargets(sel); got[0] != "sess:0.0" {
		t.Fatalf("target = %q, want %q", got[0], "sess:0.0")
	}

	sel = selectIsWorkingPanes("sess", sess, []int{2})
	if len(sel) != 1 {
		t.Fatalf("expected requested index 2 to match only window 2, got %d", len(sel))
	}
	if got := selectedTargets(sel); got[0] != "sess:2.0" {
		t.Fatalf("target = %q, want %q", got[0], "sess:2.0")
	}
}

func TestSelectIsWorkingPanes_RequestedMissingIndexIsNotFound(t *testing.T) {
	sel := selectIsWorkingPanes("sess", singleWindowSession(), []int{9})
	if len(sel) != 1 {
		t.Fatalf("expected 1 placeholder, got %d", len(sel))
	}
	if sel[0].found {
		t.Fatal("expected missing pane to be marked not-found")
	}
	if sel[0].Index != 9 {
		t.Fatalf("expected placeholder Index 9, got %d", sel[0].Index)
	}
}

func TestIsWorkingPaneKey(t *testing.T) {
	p := selectedPane{WindowIndex: 2, Index: 0}
	if got := isWorkingPaneKey(p, false); got != "0" {
		t.Errorf("single-window key = %q, want bare index %q", got, "0")
	}
	if got := isWorkingPaneKey(p, true); got != "2.0" {
		t.Errorf("multi-window key = %q, want %q", got, "2.0")
	}
}

// Helper function for substring matching
func containsSubstring(s, substr string) bool {
	return len(s) >= len(substr) && hasSubstr(s, substr)
}

func hasSubstr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
