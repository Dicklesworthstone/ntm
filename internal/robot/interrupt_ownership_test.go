package robot

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Exercise the public interrupt engine with real durable receipts and a tmux
// command queue that can replace an owner before or between control keys.
// This runs under -short and needs neither a tmux socket nor installed agents.
func TestInterruptFencesOriginalPaneOwnership(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("recording tmux transport requires a POSIX shell")
	}
	for _, scenario := range []string{"busy", "before-first", "between-targets", "first-replaced", "user-shell"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			const transport = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$NTM_INTERRUPT_GUARD_ROOT/calls"
if [ "$1" = if-shell ]; then
  case "$4" in
    %7) expected_pid=7001 ;;
    %8) expected_pid=7002 ;;
    *) exit 88 ;;
  esac
  case "$5" in
    *"#{==:#{pane_pid},$expected_pid}"*) ;;
    *) printf 'missing original pane PID guard\n' >&2; exit 89 ;;
  esac
  if [ -f "$NTM_INTERRUPT_GUARD_ROOT/changed-all" ] || [ -f "$NTM_INTERRUPT_GUARD_ROOT/changed-$4" ]; then
    printf 'ntm_pane_identity_changed\n'
    exit 0
  fi
  eval "set -- $6"
fi
case "$1" in
  -V) printf 'tmux 3.5a\n' ;;
  has-session) ;;
  list-panes)
    activity=
    case "$*" in *'#{window_activity}'*) activity=0_NTM_SEP_ ;; esac
    printf '%%9_NTM_SEP_0_NTM_SEP_interrupt-fence__user_1_NTM_SEP_bash_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_%s7003_NTM_SEP_0_NTM_SEP_user_NTM_SEP__NTM_SEP__NTM_SEP_0\n' "$activity"
    printf '%%7_NTM_SEP_1_NTM_SEP_interrupt-fence__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s7001_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n' "$activity"
    printf '%%8_NTM_SEP_2_NTM_SEP_interrupt-fence__oc_1_NTM_SEP_opencode_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s7002_NTM_SEP_0_NTM_SEP_oc_NTM_SEP__NTM_SEP__NTM_SEP_0\n' "$activity"
    ;;
  display-message)
    case "$*" in
      *'@ntm_agent_type'*)
        case "$4" in %7) printf '[cc]\n' ;; %8) printf '[oc]\n' ;; %9) printf '[user]\n' ;; esac ;;
      *'window_activity'*) printf '0\n' ;;
      *) printf '%s\n' "$NTM_INTERRUPT_GUARD_ROOT" ;;
    esac
    ;;
  capture-pane)
    case "$NTM_INTERRUPT_GUARD_SCENARIO" in
      before-first) : > "$NTM_INTERRUPT_GUARD_ROOT/changed-all" ;;
      first-replaced) : > "$NTM_INTERRUPT_GUARD_ROOT/changed-%7" ;;
    esac
    case "$*" in
      *%7*) printf '✻ Simmering… (esc to interrupt · 12s)\n ❯\n' ;;
      *%8*) printf '⠹ Thinking\n╭────────────╮\n│            │\n╰────────────╯\n  esc interrupt\n' ;;
      *) printf '$ \n' ;;
    esac
    ;;
  send-keys)
    printf '%s\n' "$*" >> "$NTM_INTERRUPT_GUARD_ROOT/keys"
    if [ "$NTM_INTERRUPT_GUARD_SCENARIO" = between-targets ] && [ "$3" = %7 ]; then
      : > "$NTM_INTERRUPT_GUARD_ROOT/changed-%8"
    fi
    ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 90 ;;
esac
`
			binary := filepath.Join(root, "tmux")
			if err := os.WriteFile(binary, []byte(transport), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptOwnershipTransportHelper$", "-test.short", "-test.v")
			cmd.Env = append(os.Environ(),
				"NTM_TEST_TMUX_ENV_OWNED=1", "NTM_TMUX_BINARY="+binary,
				"NTM_INTERRUPT_GUARD_ROOT="+root, "NTM_INTERRUPT_GUARD_SCENARIO="+scenario,
			)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("interrupt ownership regression: %v\n%s", err, output)
			}
		})
	}
}

func TestInterruptOwnershipTransportHelper(t *testing.T) {
	root := os.Getenv("NTM_INTERRUPT_GUARD_ROOT")
	if root == "" {
		return
	}
	t.Chdir(root)
	t.Setenv("NTM_CONFIG", filepath.Join(root, "config.toml"))
	installIdempotencyBranchFeed(t)
	store := installIdempotencyBranchStore(t)
	opts := InterruptOptions{
		Context: t.Context(), Session: "interrupt-fence", Panes: []string{"%7", "%8"},
		NoWait: true, IdempotencyKey: "interrupt-ownership", Store: store, ExplicitStore: true,
	}
	wantInterrupted, wantFailed := []string{"1", "2"}, 0
	wantKeys := "send-keys -t %7 C-c\nsend-keys -t %8 Escape\n"
	scenario := os.Getenv("NTM_INTERRUPT_GUARD_SCENARIO")
	switch scenario {
	case "before-first":
		wantInterrupted, wantFailed, wantKeys = nil, 2, ""
	case "between-targets":
		wantInterrupted, wantFailed, wantKeys = []string{"1"}, 1, "send-keys -t %7 C-c\n"
	case "first-replaced":
		wantInterrupted, wantFailed, wantKeys = []string{"2"}, 1, "send-keys -t %8 Escape\n"
	case "user-shell":
		opts.Panes, opts.Force = []string{"%9"}, true
		wantInterrupted, wantKeys = []string{"0"}, "send-keys -t %9 C-c\n"
	}
	readLog := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return data
	}

	result, err := GetInterrupt(opts)
	if err != nil || result == nil {
		t.Fatalf("GetInterrupt returned (%+v, %v)", result, err)
	}
	if result.Success != (wantFailed == 0) || len(result.Failed) != wantFailed ||
		!slices.Equal(result.Interrupted, wantInterrupted) || !slices.Equal(result.ReadyForInput, wantInterrupted) {
		t.Fatalf("interrupt result lost target ownership or sibling progress: %+v", result)
	}
	if scenario != "user-shell" {
		for _, key := range []string{"1", "2"} {
			if result.PreviousStates[key].State != "active" {
				t.Fatalf("busy pane %s was not active in the fixture: %+v", key, result.PreviousStates[key])
			}
		}
	}
	if got := string(readLog("keys")); got != wantKeys {
		t.Fatalf("control keys = %q, want %q; replacement owner received input", got, wantKeys)
	}
	for _, failure := range result.Failed {
		if !strings.Contains(failure.Reason, tmux.ErrPaneIdentityChanged.Error()) {
			t.Fatalf("ownership refusal lost its diagnostic: %+v", failure)
		}
	}
	calls, keys := readLog("calls"), readLog("keys")
	for _, call := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(call, "send-keys -t %7 ") || strings.HasPrefix(call, "send-keys -t %8 ") {
			t.Fatalf("agent interrupt bypassed the tmux queue guard: %s", call)
		}
	}
	original, err := store.GetSendOperation(opts.IdempotencyKey, opts.Session)
	if err != nil || original == nil || original.Status != state.SendOperationCompleted || result.Operation == nil {
		t.Fatalf("interrupt lost its terminal receipt: operation=%+v error=%v result=%+v", original, err, result)
	}
	for attempt := 0; attempt < 2; attempt++ {
		replayed, err := GetInterrupt(opts)
		if err != nil || replayed == nil || replayed.Operation == nil || !replayed.Operation.Replayed ||
			replayed.Success != result.Success || !slices.Equal(replayed.Interrupted, result.Interrupted) ||
			len(replayed.Failed) != len(result.Failed) || !bytes.Equal(readLog("calls"), calls) || !bytes.Equal(readLog("keys"), keys) {
			t.Fatalf("receipt replay repeated control input or lost the original outcome: result=%+v error=%v", replayed, err)
		}
	}
	receipt, err := GetSendReceiptForStore(store, opts.IdempotencyKey, opts.Session)
	if err != nil || receipt == nil || !receipt.Success || receipt.InterruptOutcome == nil ||
		receipt.InterruptOutcome.Success != result.Success || !slices.Equal(receipt.InterruptOutcome.Interrupted, wantInterrupted) {
		t.Fatalf("receipt lookup lost the interrupt outcome: receipt=%+v error=%v", receipt, err)
	}
}
