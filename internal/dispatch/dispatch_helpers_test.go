package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// PlanDelivery adapts the function to ProtocolPlanner (test-only adapter; the
// production adapter method was removed as dead code).
func (f ProtocolPlannerFunc) PlanDelivery(ctx context.Context, target Target, submit bool) (ProtocolPlan, error) {
	return f(ctx, target, submit)
}

// Wait adapts the function to Pacer (test-only adapter).
func (f PacerFunc) Wait(ctx context.Context, pace Pace) error {
	return f(ctx, pace)
}

// The fake executable is the external tmux boundary, not a replacement
// deliverer. These tests exercise the application's actual Prepare/Dispatch
// service and TMUXDeliverer, including the retry-safe error wrapper.
func installTrustDialogTMUX(t *testing.T, capture string) (screen, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux executable requires a POSIX shell")
	}
	dir := t.TempDir()
	screen, log = filepath.Join(dir, "screen"), filepath.Join(dir, "commands")
	if err := os.WriteFile(screen, []byte(capture), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "tmux")
	if err := os.WriteFile(binary, []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$NTM_TEST_TRUST_LOG.queued"
if [ "$1" = if-shell ]; then
  if [ "${NTM_TEST_PANE_CHANGED:-}" = 1 ] || [ -f "$NTM_TEST_TRUST_LOG.changed" ]; then
    printf 'ntm_pane_identity_changed\n'
    exit 0
  fi
  # The production transport quotes every argument. Interpret only its
  # selected mutation to model tmux's command queue, without executing it.
  eval "set -- $6"
fi
printf '%s\n' "$*" >> "$NTM_TEST_TRUST_LOG"
case " $* " in
  *" display-message "*)
    case "$*" in
      *"@ntm_agent_type"*) printf '[%s]\n' "${NTM_TEST_LIVE_TYPE:-}" ;;
      *"@ntm_rotation_token"*) printf '[%s]\n' "${NTM_TEST_ROTATION_TOKEN:-}" ;;
    esac
    ;;
  *" list-panes "*)
    command=$NTM_TEST_LIVE_COMMAND
    if [ -f "$NTM_TEST_TRUST_LOG.captured" ] && [ -n "$NTM_TEST_AFTER_CAPTURE" ]; then
      command=$NTM_TEST_AFTER_CAPTURE
    fi
    printf '%%12_NTM_SEP_1_NTM_SEP_agent_NTM_SEP_%s_NTM_SEP_120_NTM_SEP_30_NTM_SEP_1_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[]\n' "$command" "$NTM_TEST_LIVE_PID" "$NTM_TEST_LIVE_TYPE"
    ;;
  *" capture-pane "*)
    : > "$NTM_TEST_TRUST_LOG.captured"
    if [ "${NTM_TEST_CAPTURE_ERROR:-}" = 1 ]; then exit 1; fi
    cat "$NTM_TEST_TRUST_SCREEN"
    ;;
  *" send-keys "*)
    case "$*" in
      *" Escape")
        if [ -n "${NTM_TEST_COMPOSER_AFTER_ESCAPE:-}" ]; then
          cat "$NTM_TEST_COMPOSER_AFTER_ESCAPE" > "$NTM_TEST_TRUST_SCREEN"
        fi
        ;;
      *" C-u")
        if [ -n "${NTM_TEST_COMPOSER_AFTER_CLEAR:-}" ]; then
          cat "$NTM_TEST_COMPOSER_AFTER_CLEAR" > "$NTM_TEST_TRUST_SCREEN"
        fi
        ;;
    esac
    if [ "${NTM_TEST_CHANGE_AFTER_INPUT:-}" = 1 ]; then
      : > "$NTM_TEST_TRUST_LOG.changed"
    fi
    ;;
  *" paste-buffer "*)
    if [ "${NTM_TEST_CHANGE_AFTER_INPUT:-}" = 1 ]; then
      : > "$NTM_TEST_TRUST_LOG.changed"
    fi
    ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	t.Setenv("NTM_TEST_TRUST_LOG", log)
	t.Setenv("NTM_TEST_TRUST_SCREEN", screen)
	t.Setenv("NTM_TEST_LIVE_COMMAND", "agent")
	t.Setenv("NTM_TEST_LIVE_TYPE", "")
	t.Setenv("NTM_TEST_LIVE_PID", "2147483600")
	t.Setenv("NTM_TEST_AFTER_CAPTURE", "")
	t.Setenv("NTM_TEST_COMPOSER_AFTER_ESCAPE", "")
	t.Setenv("NTM_TEST_COMPOSER_AFTER_CLEAR", "")
	t.Setenv("NTM_TEST_ROTATION_TOKEN", "")
	t.Setenv("NTM_TEST_PANE_CHANGED", "")
	t.Setenv("NTM_TEST_CHANGE_AFTER_INPUT", "")
	t.Setenv("NTM_TEST_CAPTURE_ERROR", "")
	original := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = original })
	return screen, log
}

func TestTMUXDelivererTrustMenuRefusalIsPreActuationAndRetrySafe(t *testing.T) {
	for _, tc := range []struct {
		name, capture string
		kind          tmux.AgentType
		width         int
	}{
		{"claude cursor", "Quick safety check: Is this a project you created or one you trust?\n❯ No, exit\n  Yes, I trust this folder\nEnter to confirm · Esc to cancel", tmux.AgentClaude, 120},
		{"claude numbered", "Quick safety check: Is this a project you created or one you trust?\n❯ 1. Yes, I trust this folder\n  2. No, exit\nEnter to confirm · Esc to cancel", tmux.AgentClaude, 120},
		{"claude usage overlay", "❯\nStatus · Config · Usage\nCurrent session\n███░░░░░ 40% used\nResets in 2 hours\nEsc to cancel", tmux.AgentClaude, 120},
		{"claude narrow lsp modal", "❯\nInstall\nthis\nLSP\nplugin?\n\n1.\nYes,\ninstall\n\n2.\nNot\nnow\n\n3.\nNever\nfor\nthis\nplugin\n\n4.\nDisable\nall\nLSP\nrecommendations\n\nEnter\nto\nconfirm\n·\nEsc\nto\ncancel", tmux.AgentClaude, 28},
		{"antigravity", "Do you trust the contents of this project?\n> Yes, I trust this folder\n  No, exit\n↑/↓ Navigate · enter Confirm", tmux.AgentAntigravity, 120},
		{"antigravity survey", "Done.\nHow's the CLI experience so far? Help us improve:\n[1] Good  [2] Fine  [3] Bad  [0] Skip", tmux.AgentAntigravity, 120},
		{"grok hotkeys", "Grok Build may run or modify contents in this directory,\nposing security risks.\nYes, proceed  y\nNo, quit  n", tmux.AgentGrok, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := installTrustDialogTMUX(t, tc.capture)
			svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.Execute(context.Background(), Request{
				Session: "trust-test",
				Panes: []tmux.Pane{{
					ID: "%12", WindowIndex: 0, Index: 1, Type: tc.kind, Width: tc.width,
					Command: string(tc.kind), Title: "trust-test__agent_1",
				}},
				Message: "never send this prompt into a trust menu", ClearInput: true,
			})
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != ErrDelivery || !IsGuaranteedNoDeliveryActuation(err) {
				t.Fatalf("error = %v; want retry-safe pre-actuation dispatch failure", err)
			}
			if !strings.Contains(err.Error(), "PANE_INTERACTIVE_GATE") || !strings.Contains(err.Error(), "--robot-answer-dialog") {
				t.Fatalf("missing actionable gate diagnosis: %v", err)
			}
			if result.Success || result.Delivered != 0 || result.Failed != 1 || len(result.Receipts) != 1 || result.Receipts[0].Status != ReceiptFailed {
				t.Fatalf("refused gate reported a delivery: %+v", result)
			}
			commands, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			lines := strings.Split(strings.TrimSpace(string(commands)), "\n")
			if len(lines) != 3 || !strings.Contains(lines[0], "@ntm_rotation_token") || !strings.Contains(lines[1], "list-panes") || !strings.Contains(lines[2], "capture-pane") {
				t.Fatalf("only quarantine, live pane inspection, and preflight capture are permitted:\n%s", commands)
			}
		})
	}
}

func TestTMUXDelivererRechecksAgentAfterPlanningAndBeforePaste(t *testing.T) {
	for _, tc := range []struct {
		name, command, afterCapture, pid, wantError string
		clearInput                                  bool
	}{
		{"exited after planning", "zsh", "", "2147483600", "PANE_AGENT_DEAD", false},
		{"exited before clear", "aider", "zsh", "2147483600", "PANE_AGENT_DEAD", true},
		{"exited before paste", "aider", "zsh", "2147483600", "PANE_AGENT_DEAD", false},
		{"replaced on the same pane", "aider", "", "2147483601", "root process changed", false},
		{"another agent in the same shell", "claude", "", "2147483600", "ownership changed", false},
		{"foreground unavailable", "", "", "2147483600", "cannot verify foreground command", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := installTrustDialogTMUX(t, "Ready for work")
			svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
			if err != nil {
				t.Fatal(err)
			}
			const message = "review the changes"
			prepared, err := svc.Prepare(t.Context(), Request{
				Session: "review", Message: message, Submit: true, ClearInput: tc.clearInput,
				Panes: []tmux.Pane{{ID: "%12", Type: tmux.AgentAider, PID: 2147483600, Command: "aider"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TEST_LIVE_COMMAND", tc.command)
			t.Setenv("NTM_TEST_AFTER_CAPTURE", tc.afterCapture)
			t.Setenv("NTM_TEST_LIVE_PID", tc.pid)
			result, err := svc.Dispatch(t.Context(), prepared)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || !IsGuaranteedNoDeliveryActuation(err) || result.Success || result.Delivered != 0 || result.Failed != 1 {
				t.Fatalf("unsafe delivery: result=%+v err=%v", result, err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			for _, call := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if !strings.HasPrefix(call, "display-message ") && !strings.HasPrefix(call, "list-panes ") && !strings.HasPrefix(call, "capture-pane ") {
					t.Fatalf("expected only observation after planning, got %q", call)
				}
			}
		})
	}
}

func TestPluginDeliveryChecksLiveProcess(t *testing.T) {
	const plugin = "dispatch-plugin-test"
	const other = "dispatch-other-plugin-test"
	for _, name := range []string{plugin, other} {
		if err := agent.RegisterPlugin(name, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, plannedCommand, liveCommand, afterCapture, liveType, wantError string
	}{
		{"live plugin", plugin, plugin, "", plugin, ""},
		{"already at shell", "bash", "bash", "", "", "PANE_AGENT_DEAD"},
		{"exited after planning", plugin, "bash", "", "", "PANE_AGENT_DEAD"},
		{"exited during preflight", plugin, plugin, "bash", "", "PANE_AGENT_DEAD"},
		{"adopted by another plugin", plugin, "node", "", other, "ownership changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := installTrustDialogTMUX(t, "Plugin ready")
			t.Setenv("NTM_TEST_LIVE_COMMAND", tc.liveCommand)
			t.Setenv("NTM_TEST_LIVE_TYPE", tc.liveType)
			t.Setenv("NTM_TEST_AFTER_CAPTURE", tc.afterCapture)
			pane := tmux.Pane{ID: "%12", PID: 2147483600, Type: plugin, Command: tc.plannedCommand}
			_, target, err := PrepareTMUXDelivery(t.Context(), Delivery{Target: targetFromPane(pane, false)})
			if tc.wantError == "" {
				if err != nil || target != pane.ID {
					t.Fatalf("live plugin preflight = %q, %v", target, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || !IsGuaranteedNoDeliveryActuation(err) {
				t.Fatalf("preflight = %q, %v; want retry-safe refusal %q", target, err, tc.wantError)
			}
			calls, err := os.ReadFile(log)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, call := range strings.FieldsFunc(string(calls), func(r rune) bool { return r == '\n' }) {
				if !strings.HasPrefix(call, "display-message ") && !strings.HasPrefix(call, "list-panes ") && !strings.HasPrefix(call, "capture-pane ") {
					t.Fatalf("unexpected mutation during plugin preflight: %s", call)
				}
			}
		})
	}
}

func TestPluginDeliveryRequiresDeclaredReadiness(t *testing.T) {
	const plugin = "dispatch-ready-plugin"
	if err := agent.RegisterPlugin(plugin, []string{`^PLUGIN READY$`}, []string{`^WORKING$`}, []string{`^ERROR:`}, "dispatch-ready-alias"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, capture, wantError string
		captureError             bool
	}{
		{name: "blank boot", wantError: "still booting"},
		{name: "initializing", capture: "Loading plugin configuration...", wantError: "idle composer not visible"},
		{name: "working vetoes persistent composer", capture: "WORKING\nPLUGIN READY", wantError: "is working"},
		{name: "error vetoes composer", capture: "ERROR: authentication failed\nPLUGIN READY", wantError: "declared error"},
		{name: "idle scrollback cannot authorize input", capture: "PLUGIN READY\n" + strings.Repeat("initializing\n", 20), wantError: "idle composer not visible"},
		{name: "capture failure", capture: "PLUGIN READY", wantError: "readiness cannot be verified", captureError: true},
		{name: "ready", capture: "\x1b[32mPLUGIN READY\x1b[0m\n\n   \n"},
		{name: "historical error cleared", capture: "ERROR: recovered\n" + strings.Repeat("completed output\n", 20) + "PLUGIN READY\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, log := installTrustDialogTMUX(t, tc.capture)
			t.Setenv("NTM_TEST_LIVE_COMMAND", plugin)
			t.Setenv("NTM_TEST_LIVE_TYPE", plugin)
			if tc.captureError {
				t.Setenv("NTM_TEST_CAPTURE_ERROR", "1")
			}
			svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.Execute(t.Context(), Request{
				Session: "plugin-test", Message: "review this change", ClearInput: true,
				Panes:        []tmux.Pane{{ID: "%12", Type: plugin, Command: plugin, Width: 120}},
				AgentFilters: []AgentFilter{{Type: "dispatch-ready-alias"}},
			})
			calls, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.wantError == "" {
				if err != nil || !result.Success || result.Delivered != 1 || strings.Count(string(calls), "-l -- review this change\n") != 1 {
					t.Fatalf("ready plugin did not receive exactly one prompt: result=%+v error=%v calls=%s", result, err, calls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || !IsGuaranteedNoDeliveryActuation(err) || result.Success || result.Delivered != 0 || result.Failed != 1 {
				t.Fatalf("not-ready plugin: result=%+v err=%v; want retry-safe refusal %q", result, err, tc.wantError)
			}
			for _, operation := range []string{"send-keys", "load-buffer", "paste-buffer"} {
				if strings.Contains(string(calls), operation) {
					t.Fatalf("readiness refusal actuated %s: %s", operation, calls)
				}
			}
		})
	}
}

func TestTMUXDelivererRejectsRotationAfterPlanningWithoutActuation(t *testing.T) {
	_, log := installTrustDialogTMUX(t, "❯ ")
	svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := svc.Prepare(t.Context(), Request{
		Session: "rotation-test", Message: "new assignment must wait", ClearInput: true,
		Panes: []tmux.Pane{{ID: "%12", Index: 1, Type: tmux.AgentClaude, Command: "claude"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The rotation begins after the caller captured and prepared its pane.
	t.Setenv("NTM_TEST_ROTATION_TOKEN", "continuation-1")
	result, err := svc.Dispatch(t.Context(), prepared)
	if err == nil || !strings.Contains(err.Error(), string(ErrRotationPending)) || !IsGuaranteedNoDeliveryActuation(err) {
		t.Fatalf("expected retry-safe rotation refusal, got result=%+v err=%v", result, err)
	}
	if result.Delivered != 0 || result.Success {
		t.Fatalf("quarantined pane reported delivery: %+v", result)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(commands)), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "@ntm_rotation_token") {
		t.Fatalf("quarantine must refuse before capture, clear, paste, or Enter:\n%s", commands)
	}
}

func TestTMUXDelivererTrustGateRecoveryAndShellExemption(t *testing.T) {
	gate := "Do you trust this folder?\n❯ No, exit\n  Yes, I trust this folder\nEnter to confirm"
	screen, log := installTrustDialogTMUX(t, gate)
	delivery := Delivery{
		Session: "trust-test", Message: "run the review", Protocol: ProtocolStageOnly,
		Target: Target{Ref: tmux.PaneRef{ID: "%12"}, AgentType: tmux.AgentClaude,
			Pane: tmux.Pane{ID: "%12", Type: tmux.AgentClaude, Command: "claude"}},
	}
	if err := (TMUXDeliverer{}).Deliver(context.Background(), delivery); !IsGuaranteedNoDeliveryActuation(err) {
		t.Fatalf("initial gate refusal = %v", err)
	}
	// After an explicit dialog answer the ordinary send can be retried. The
	// old gate remaining in visible history must not latch this refusal.
	if err := os.WriteFile(screen, []byte(gate+"\nThe workspace is ready.\n❯ "), 0600); err != nil {
		t.Fatal(err)
	}
	if err := (TMUXDeliverer{}).Deliver(context.Background(), delivery); err != nil {
		t.Fatalf("retry after trust dialog cleared: %v", err)
	}
	// A deliberately targeted user shell is not an agent startup gate, even
	// when the operator is printing a trust-menu fixture.
	if err := os.WriteFile(screen, []byte(gate), 0600); err != nil {
		t.Fatal(err)
	}
	delivery.Target.AgentType = tmux.AgentUser
	delivery.Target.Pane.Type = tmux.AgentUser
	delivery.Target.Pane.Command = "bash"
	if err := (TMUXDeliverer{}).Deliver(context.Background(), delivery); err != nil {
		t.Fatalf("explicit user shell send blocked by gate text: %v", err)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(commands), delivery.Message); got != 2 {
		t.Fatalf("wanted exactly the recovered agent and explicit shell sends, got %d:\n%s", got, commands)
	}
}

func TestTMUXDelivererCancelledTrustPreflightDoesNotActuate(t *testing.T) {
	_, log := installTrustDialogTMUX(t, "Do you trust this folder?\n❯ Yes\n No\nEnter to confirm")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := (TMUXDeliverer{}).Deliver(ctx, Delivery{
		Target:   Target{AgentType: tmux.AgentClaude, Ref: tmux.PaneRef{ID: "%12"}},
		Protocol: ProtocolStageOnly, Message: "never sent",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled delivery error = %v", err)
	}
	if data, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatal(fmt.Sprintf("cancelled delivery performed I/O: %s, error=%v", data, err))
	}
}

func TestTMUXDelivererOmpEmptyComposerHintDoesNotClearOrQuit(t *testing.T) {
	const capture = "╭── 󰵗   K3   project ──2%──────────────󰁨────────1M───╮\n" +
		"╰─                         󰘶 󰌒 to change thinking effort ─╯\n"
	_, log := installTrustDialogTMUX(t, capture)
	if state := tmux.InspectComposer(capture, tmux.AgentOmp); !state.MarkerVisible || state.HoldsText {
		t.Fatalf("empty composer with shortcut hint = %+v", state)
	}
	svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
	if err != nil {
		t.Fatal(err)
	}
	const message = "review the next task"
	result, err := svc.Execute(context.Background(), Request{
		Session: "omp-hint-test",
		Panes:   []tmux.Pane{{ID: "%12", Type: tmux.AgentOmp, Command: "omp", Width: 120}},
		Message: message, ClearInput: true, Submit: true,
	})
	if err != nil || !result.Success || result.Delivered != 1 || result.Failed != 0 {
		t.Fatalf("clear-and-send refused an empty omp composer: result=%+v error=%v", result, err)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "C-c") {
		t.Fatalf("empty composer got a quit-capable Ctrl+C:\n%s", commands)
	}
	if strings.Count(string(commands), message) != 1 {
		t.Fatalf("prompt must reach the actual transport exactly once:\n%s", commands)
	}
}

func TestTMUXDelivererCodexComposerClearAndModalRefusal(t *testing.T) {
	const idle = "› Ask Codex to do anything\n47% context left\n"
	const modal = "› an earlier user prompt\nBrowsing transcript · ↑↓/jk scroll · ←→/hl prompts · ⌃t details · ↵ rewind · esc back\n"
	cases := []struct {
		name, capture, afterEscape, afterClear, wantError string
		clearInput                                        bool
		escapes, clears                                   int
	}{
		{name: "empty composer receives no clearing keys", capture: idle, clearInput: true},
		{name: "ultra empty composer receives no clearing keys", capture: "» Ask Codex to do anything\n47% context left\n", clearInput: true},
		{name: "initializing pane receives no blind clearing keys", capture: "initializing\n", clearInput: true, wantError: "not ready for delivery"},
		{name: "draft clears without entering history", capture: "› old draft\n47% context left\n", afterClear: idle, clearInput: true, clears: 1},
		{name: "one Escape restores the live composer", capture: modal, afterEscape: idle, clearInput: true, escapes: 1},
		{name: "history restores a draft before clearing", capture: modal, afterEscape: "› preserved draft\n47% context left\n", afterClear: idle, clearInput: true, escapes: 1, clears: 1},
		{name: "markerless history still recovers", capture: "Browsing · esc back\n", afterEscape: idle, clearInput: true, escapes: 1},
		{name: "persistent history refuses without more keys", capture: modal, clearInput: true, escapes: 1, wantError: "COMPOSER_NOT_CLEARED"},
		{name: "history exit requires a visible composer", capture: modal, afterEscape: "initializing\n", clearInput: true, escapes: 1, wantError: "COMPOSER_NOT_CLEARED"},
		{name: "ordinary send cannot rewind", capture: modal, wantError: "Enter would rewind"},
		{name: "history overrides old working chrome", capture: "• Working (5s • esc to interrupt)\n" + modal, wantError: "Enter would rewind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			screen, log := installTrustDialogTMUX(t, tc.capture)
			for key, capture := range map[string]string{
				"NTM_TEST_COMPOSER_AFTER_ESCAPE": tc.afterEscape,
				"NTM_TEST_COMPOSER_AFTER_CLEAR":  tc.afterClear,
			} {
				if capture == "" {
					continue
				}
				path := filepath.Join(filepath.Dir(screen), key)
				if err := os.WriteFile(path, []byte(capture), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(key, path)
			}
			svc, err := NewService(Ports{Redactor: AllowAllRedactor{}, Deliverer: TMUXDeliverer{}})
			if err != nil {
				t.Fatal(err)
			}
			const message = "review the next task"
			result, err := svc.Execute(context.Background(), Request{
				Session: "codex-clear-test",
				Panes:   []tmux.Pane{{ID: "%12", Type: tmux.AgentCodex, Command: "codex", Width: 120}},
				Message: message, ClearInput: tc.clearInput, Submit: true,
			})
			commands, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			calls := string(commands)
			if strings.Count(calls, " Escape\n") != tc.escapes || strings.Count(calls, " C-u\n") != tc.clears || strings.Count(calls, " C-e\n") != tc.clears {
				t.Fatalf("unexpected editing of composer/modal:\n%s", calls)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !IsGuaranteedNoDeliveryActuation(err) || result.Success || result.Delivered != 0 || result.Failed != 1 {
					t.Fatalf("modal refusal: result=%+v error=%v", result, err)
				}
				if strings.Contains(calls, message) || strings.Contains(calls, " Enter\n") || strings.Contains(calls, " BSpace\n") {
					t.Fatalf("modal received prompt, Enter, or drain keys:\n%s", calls)
				}
				return
			}
			if err != nil || !result.Success || result.Delivered != 1 || result.Failed != 0 {
				t.Fatalf("clear-and-send: result=%+v error=%v", result, err)
			}
			if strings.Count(calls, message) != 1 {
				t.Fatalf("recovered prompt was not transported exactly once:\n%s", calls)
			}
		})
	}
}

func TestCodexSubmissionVerificationNeverRewindsTranscript(t *testing.T) {
	const message = "an earlier user prompt"
	const capture = "› " + message + "\nBrowsing transcript · ↑↓/jk scroll · ←→/hl prompts · ⌃t details · ↵ rewind · esc back\n"
	_, log := installTrustDialogTMUX(t, capture)
	confirmed, rescued, err := tmux.VerifyCodexSubmissionContext(context.Background(), "%12", message, 120)
	if confirmed || rescued || !errors.Is(err, tmux.ErrCodexTranscriptBrowsing) {
		t.Fatalf("history was confirmed or rescued: confirmed=%v rescued=%v error=%v", confirmed, rescued, err)
	}
	// The service must not turn this positive modal diagnosis into the
	// fail-open result reserved for an inconclusive capture failure.
	if err := VerifyAgentSubmission(context.Background(), "%12", message, tmux.AgentCodex, 120); !errors.Is(err, tmux.ErrCodexTranscriptBrowsing) {
		t.Fatalf("submission wrapper hid the rewind hazard: %v", err)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "send-keys") {
		t.Fatalf("submission verification sent a key into history:\n%s", commands)
	}
}

func TestAgentSubmissionVerificationPreservesRestartIdentityRefusal(t *testing.T) {
	const message = "review the next task"
	for _, tc := range []struct {
		kind    tmux.AgentType
		capture string
	}{
		{tmux.AgentCodex, "› " + message + "\n47% context left\n"},
		{tmux.AgentClaude, "❯ " + message + "\n"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			_, log := installTrustDialogTMUX(t, tc.capture)
			t.Setenv("NTM_TEST_PANE_CHANGED", "1")
			ctx, err := tmux.WithPaneMutationGuard(t.Context(), "%12", 123)
			if err != nil {
				t.Fatal(err)
			}
			if err := VerifyAgentSubmission(ctx, "%12", message, tc.kind, 120); !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("submission verifier hid restart ownership loss: %v", err)
			}
			calls, err := os.ReadFile(log + ".queued")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(calls), "if-shell -F") {
				t.Fatal("regression did not reach guarded rescue-key delivery")
			}
			for _, call := range strings.Split(string(calls), "\n") {
				if strings.HasPrefix(call, "send-keys ") {
					t.Fatal("submission verifier sent an unguarded rescue key")
				}
			}
		})
	}
}

func TestAgentSubmissionVerificationPreservesRescueFailure(t *testing.T) {
	const message = "review the next task"
	for _, provider := range []struct {
		kind       tmux.AgentType
		capture    string
		rescueKeys int
	}{
		{tmux.AgentCodex, "› " + message + "\n47% context left\n", 1},
		{tmux.AgentClaude, "❯ " + message + "\n", 2},
	} {
		for _, phase := range []string{"guard refusal", "initial capture failure", "rescue readback failure"} {
			t.Run(string(provider.kind)+"/"+phase, func(t *testing.T) {
				_, log := installTrustDialogTMUX(t, provider.capture)
				guardFailure := errors.New("original tmux endpoint is unavailable")
				callbacks := 0
				ctx, err := tmux.WithPaneMutationGuard(t.Context(), "%12", 2147483600, func(context.Context) error {
					callbacks++
					if phase == "rescue readback failure" {
						t.Setenv("NTM_TEST_CAPTURE_ERROR", "1")
						return nil
					}
					return guardFailure
				})
				if err != nil {
					t.Fatal(err)
				}
				if phase == "initial capture failure" {
					t.Setenv("NTM_TEST_CAPTURE_ERROR", "1")
				}
				err = VerifyAgentSubmission(ctx, "%12", message, provider.kind, 120)
				wantKeys, wantCallbacks := 0, 0
				switch phase {
				case "guard refusal":
					wantCallbacks = 1
					if !errors.Is(err, guardFailure) {
						t.Fatalf("submission verifier hid rescue refusal: %v", err)
					}
				case "initial capture failure":
					if err != nil {
						t.Fatalf("initial observation failure changed best-effort delivery: %v", err)
					}
				case "rescue readback failure":
					wantKeys, wantCallbacks = provider.rescueKeys, provider.rescueKeys
					if err == nil || !strings.Contains(err.Error(), "capture") {
						t.Fatalf("unobserved rescue reported successful submission: %v", err)
					}
				}
				calls, readErr := os.ReadFile(log)
				if readErr != nil {
					t.Fatal(readErr)
				}
				keys := 0
				for _, call := range strings.Split(string(calls), "\n") {
					if strings.HasPrefix(call, "send-keys ") {
						keys++
					}
				}
				if keys != wantKeys || callbacks != wantCallbacks {
					t.Fatalf("unexpected rescue actuation: keys=%d want=%d callbacks=%d want=%d\n%s", keys, wantKeys, callbacks, wantCallbacks, calls)
				}
			})
		}
	}
}

func TestTMUXDelivererRefusesLiveShellWrapperBeforeInput(t *testing.T) {
	_, log := installTrustDialogTMUX(t, "Ready for work\n")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wrapper := exec.CommandContext(ctx, "/bin/sh", "-c", "read ignored; :")
	input, err := wrapper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := wrapper.Start(); err != nil {
		input.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		input.Close()
		_ = wrapper.Wait()
	})
	pane := tmux.Pane{ID: "%12", PID: wrapper.Process.Pid, Type: tmux.AgentAider, RecordedType: tmux.AgentAider, Command: "sh"}
	if pane.AgentCLIDead() {
		t.Fatal("fixture did not establish a live noninteractive shell wrapper")
	}
	t.Setenv("NTM_TEST_LIVE_COMMAND", "sh")
	t.Setenv("NTM_TEST_LIVE_TYPE", string(tmux.AgentAider))
	t.Setenv("NTM_TEST_LIVE_PID", strconv.Itoa(pane.PID))
	err = (TMUXDeliverer{}).Deliver(t.Context(), Delivery{
		Session: "wrapper-test", Target: Target{Ref: pane.Ref(), Pane: pane, AgentType: pane.Type},
		Message: "do not submit to an ambiguous wrapper", Protocol: ProtocolStageOnly,
	})
	if err == nil || !strings.Contains(err.Error(), "PANE_AGENT_WRAPPER") || !strings.Contains(err.Error(), "exec the provider") || !IsGuaranteedNoDeliveryActuation(err) {
		t.Fatalf("live wrapper refusal = %v, want actionable pre-input diagnosis", err)
	}
	commands, err := os.ReadFile(log + ".queued")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"send-keys", "paste-buffer", "load-buffer"} {
		if strings.Contains(string(commands), forbidden) {
			t.Fatalf("wrapper refusal actuated %s:\n%s", forbidden, commands)
		}
	}
}

func TestTMUXDelivererFencesEveryInputAfterPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		protocol      DeliveryProtocol
		enterDelay    time.Duration
		secondDelay   time.Duration
		changeAfter   bool
		clearInput    bool
	}{
		{name: "ownership changes before staging", message: "review", protocol: ProtocolStageOnly},
		{name: "composer clear loses ownership", message: "review", protocol: ProtocolStageOnly, clearInput: true},
		{name: "single Enter after typed text", message: "review", protocol: ProtocolSingleEnter, enterDelay: time.Millisecond, changeAfter: true},
		{name: "single Enter after buffered text", message: "review\nthe change", protocol: ProtocolSingleEnter, enterDelay: time.Millisecond, changeAfter: true},
		{name: "double Enter after typed text", message: "review", protocol: ProtocolDoubleEnter, enterDelay: tmux.DoubleEnterFirstDelay, secondDelay: tmux.DoubleEnterSecondDelay, changeAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := "› Ask Codex to do anything\n47% context left\n"
			if tc.clearInput {
				capture = "› old draft\n47% context left\n"
			}
			_, log := installTrustDialogTMUX(t, capture)
			t.Setenv("NTM_TEST_LIVE_TYPE", "cod")
			if tc.changeAfter {
				t.Setenv("NTM_TEST_CHANGE_AFTER_INPUT", "1")
			} else {
				t.Setenv("NTM_TEST_PANE_CHANGED", "1")
			}
			err := (TMUXDeliverer{}).Deliver(t.Context(), Delivery{
				Session: "fenced", Message: tc.message, ClearInput: tc.clearInput,
				Protocol: tc.protocol, EnterDelay: tc.enterDelay, SecondEnterDelay: tc.secondDelay,
				Target: targetFromPane(tmux.Pane{
					ID: "%12", PID: 2147483600, Type: tmux.AgentCodex, RecordedType: tmux.AgentCodex, Command: "codex", Width: 120,
				}, false),
			})
			if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("delivery after ownership loss = %v, want identity refusal", err)
			}
			if IsGuaranteedNoDeliveryActuation(err) != tc.clearInput {
				t.Fatalf("retry-safe refusal = %t; only composer preflight proves no prompt was attempted", IsGuaranteedNoDeliveryActuation(err))
			}
			queued, readErr := os.ReadFile(log + ".queued")
			if readErr != nil {
				t.Fatal(readErr)
			}
			for _, call := range strings.Split(string(queued), "\n") {
				if strings.HasPrefix(call, "send-keys ") || strings.HasPrefix(call, "paste-buffer ") {
					t.Fatalf("delivery sent unguarded input: %s", call)
				}
			}
			calls, readErr := os.ReadFile(log)
			if readErr != nil {
				t.Fatal(readErr)
			}
			inputCount := 0
			for _, call := range strings.Split(string(calls), "\n") {
				if strings.HasPrefix(call, "send-keys ") || strings.HasPrefix(call, "paste-buffer ") {
					inputCount++
					if strings.HasSuffix(call, " Enter") || strings.HasSuffix(call, " C-u") {
						t.Fatalf("replacement pane received a clearing or submission key: %s", call)
					}
				}
			}
			wantInputs := 0
			if tc.changeAfter {
				wantInputs = 1
			}
			if inputCount != wantInputs {
				t.Fatalf("delivered input operations = %d, want %d:\n%s", inputCount, wantInputs, calls)
			}
		})
	}
}
