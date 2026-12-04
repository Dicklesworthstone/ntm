package checkpoint

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// Shared read-only fake-tmux scripts written once in TestMain before any
// parallel tests run. Per-test fixtures symlink into these scripts so parallel
// tests never open an executable file for writing while another goroutine is
// calling fork/exec (which otherwise triggers Linux ETXTBSY / "text file busy").
var (
	restoreLifecycleStubScript string
	restoreTargetStubScript    string
)

const restoreLifecycleStubBody = `#!/bin/sh
DIR=$(dirname "$0")
cfg() {
  if [ -f "$DIR/cfg/$1" ]; then
    cat "$DIR/cfg/$1"
  fi
}
printf '%s\n' "$1" >> "$DIR/calls"
block=$(cfg block)
if [ -n "$block" ] && [ "$1" = "$block" ] && { [ "$1" != list-panes ] || [ -f "$DIR/launched" ]; }; then
  echo ready > "$DIR/ready"
  exec sleep 30
fi
fail=$(cfg fail)
if [ -n "$fail" ] && [ "$1" = "$fail" ]; then
  echo 'fixture operation failed' >&2
  exit 2
fi
pane_offset=$(cfg pane_offset)
: "${pane_offset:=0}"
case "$1" in
  has-session)
    if [ "$(cfg exists)" = 1 ]; then exit 0; fi
    echo "can't find session: restore_lifecycle" >&2
    exit 1 ;;
  new-session)
    printf '%s\n' "$*" >> "$DIR/topology"
    echo 1 > "$DIR/count" ;;
  split-window|new-window)
    printf '%s\n' "$*" >> "$DIR/topology"
    n=$(cat "$DIR/count")
    echo $((n + 1)) > "$DIR/count"
    printf '%%%s\n' "$((n + pane_offset))" ;;
  list-windows) echo 0 ;;
  list-panes)
    n=$(cat "$DIR/count")
    state=''
    if [ -f "$DIR/launched" ]; then
      observations=$(cat "$DIR/observations")
      observations=$((observations + 1))
      echo "$observations" > "$DIR/observations"
      if [ "$observations" -gt 2 ]; then state=$(cfg inject_state); fi
    fi
    if [ "$state" = read-error ]; then echo 'fixture read failed' >&2; exit 2; fi
    start_cmd=$(cfg start_command)
    agent_type=$(cfg agent_type)
    start_dead=$(cfg start_dead)
    : "${start_dead:=0}"
    i=0
    while [ "$i" -lt "$n" ]; do
      id="$((i + pane_offset))"
      index="$i"
      command="$start_cmd"
      type="$agent_type"
      dead="$start_dead"
      case "$state" in
        shell) command=bash ;;
        dead) dead=1 ;;
        empty) command='' ;;
        starting) command=tmux ;;
        retagged) type=cod ;;
        missing) i=$((i + 1)); continue ;;
        replacement) id=$((i + 99)) ;;
        reordered) index=$((n - i - 1)) ;;
      esac
      printf '%%%s_NTM_SEP_%s_NTM_SEP__NTM_SEP_%s_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_%s\n' "$id" "$index" "$command" "$type" "$dead"
      i=$((i + 1))
    done ;;
  respawn-pane)
    printf '%s\n' "$*" >> "$DIR/launches"
    printf '%s\000' "$@" > "$DIR/launch-argv"
    echo launched > "$DIR/launched"
    echo 0 > "$DIR/observations" ;;
  set-option)
    if [ "$5" = '@ntm_agent_launch' ]; then
      if [ "$(cfg fail_launch_metadata)" = 1 ]; then echo 'metadata write failed' >&2; exit 2; fi
      printf '%s' "$6" > "$DIR/options/$4"
    fi ;;
  show-options)
    if [ -f "$DIR/options/$5" ]; then
      cat "$DIR/options/$5"
    else
      echo 'invalid option: @ntm_agent_launch' >&2
      exit 1
    fi ;;
  display-message)
    case "$5" in
      '#{pane_current_path}')
        fail_path_target=$(cfg fail_path_target)
        if [ -n "$fail_path_target" ] && [ "$4" = "$fail_path_target" ]; then echo 'cannot read pane cwd' >&2; exit 2; fi
        if [ -f "$DIR/pane-directories/$4" ]; then
          cat "$DIR/pane-directories/$4"
        else
          default_dir=$(cfg default_dir)
          printf '%s\n' "${default_dir:-$DIR}"
        fi ;;
      '#{pane_id}') printf '%%0\n' ;;
    esac ;;
  capture-pane)
    printf '%s\n' "$*" >> "$DIR/captures"
    captures=$(wc -l < "$DIR/captures")
    boot_captures=$(cfg boot_captures)
    : "${boot_captures:=0}"
    if [ "$captures" -le "$boot_captures" ]; then
      printf 'Loading agent UI...\n'
    else
      cat "$DIR/screen"
    fi ;;
  load-buffer) cat >> "$DIR/payload" ;;
  paste-buffer|send-keys) printf '%s\n' "$*" >> "$DIR/deliveries" ;;
esac
`

const restoreTargetStubBody = `#!/bin/sh
DIR=$(dirname "$0")
printf '%s\n' "$*" >> "$DIR/calls"
case "$1" in
  has-session)
    if [ -f "$DIR/exists" ]; then exit 0; fi
    case "$*" in *source*) exit 0 ;; esac
    echo "can't find session: recovery" >&2; exit 1 ;;
  list-windows) echo 0 ;;
  list-panes)
    printf '%%91_NTM_SEP_0_NTM_SEP_recovery__cc_1_NTM_SEP_claude_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n' ;;
  display-message) echo claude ;;
  capture-pane) printf '\342\235\257 \n' ;;
esac
`

func initRestoreTestStubScripts() (func() error, error) {
	dir, err := os.MkdirTemp("", "ntm-checkpoint-stubs-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() error { return os.RemoveAll(dir) }
	lifecyclePath := filepath.Join(dir, "fake-lifecycle-tmux.sh")
	if err := os.WriteFile(lifecyclePath, []byte(restoreLifecycleStubBody), 0700); err != nil {
		_ = cleanup()
		return nil, err
	}
	targetPath := filepath.Join(dir, "fake-target-tmux.sh")
	if err := os.WriteFile(targetPath, []byte(restoreTargetStubBody), 0700); err != nil {
		_ = cleanup()
		return nil, err
	}
	restoreLifecycleStubScript = lifecyclePath
	restoreTargetStubScript = targetPath
	return cleanup, nil
}

// TestMain isolates every real-tmux checkpoint test behind a private tmux
// server (private TMUX_TMPDIR socket root) and isolated git config so
// capture/restore suites can never touch sessions on the developer's default
// tmux server (#220) or read the developer's global git config.
func TestMain(m *testing.M) {
	tmux.PaneProcessStartPoll = 5 * time.Millisecond
	restoreContextReadyPoll = 5 * time.Millisecond
	tmux.DefaultClient.MaxSendDelay = 2 * time.Millisecond
	if os.Getenv("NTM_TEST_IMPORT_CRASH_PHASE") != "" {
		os.Exit(m.Run())
	}
	cleanupStubs, err := initRestoreTestStubScripts()
	if err != nil {
		fmt.Fprintf(os.Stderr, "init checkpoint test stubs: %v\n", err)
		os.Exit(1)
	}
	if os.Getenv("NTM_CHECKPOINT_TEST_ISOLATED") == "1" {
		code := m.Run()
		if err := cleanupStubs(); err != nil {
			fmt.Fprintf(os.Stderr, "clean up checkpoint test stubs: %v\n", err)
			code = 1
		}
		os.Exit(code)
	}
	cleanupTmux, err := testutil.IsolateTmuxTestProcess()
	if err != nil {
		_ = cleanupStubs()
		fmt.Fprintf(os.Stderr, "isolate checkpoint tmux tests: %v\n", err)
		os.Exit(1)
	}
	cleanupGit, err := testutil.IsolateGitConfigProcess()
	if err != nil {
		_ = cleanupTmux()
		_ = cleanupStubs()
		fmt.Fprintf(os.Stderr, "isolate checkpoint git config: %v\n", err)
		os.Exit(1)
	}
	xdgDir, err := os.MkdirTemp("", "ntm-checkpoint-xdg-*")
	if err != nil {
		_ = cleanupGit()
		_ = cleanupTmux()
		_ = cleanupStubs()
		fmt.Fprintf(os.Stderr, "isolate checkpoint xdg data home: %v\n", err)
		os.Exit(1)
	}
	prevXDG, hadXDG := os.LookupEnv("XDG_DATA_HOME")
	_ = os.Setenv("XDG_DATA_HOME", xdgDir)
	_ = os.Setenv("NTM_CHECKPOINT_TEST_ISOLATED", "1")

	code := m.Run()

	_ = os.Unsetenv("NTM_CHECKPOINT_TEST_ISOLATED")
	if hadXDG {
		_ = os.Setenv("XDG_DATA_HOME", prevXDG)
	} else {
		_ = os.Unsetenv("XDG_DATA_HOME")
	}
	if err := os.RemoveAll(xdgDir); err != nil {
		fmt.Fprintf(os.Stderr, "clean up isolated checkpoint xdg data home: %v\n", err)
		code = 1
	}
	if err := cleanupGit(); err != nil {
		fmt.Fprintf(os.Stderr, "clean up isolated checkpoint git config: %v\n", err)
		code = 1
	}
	if err := cleanupTmux(); err != nil {
		fmt.Fprintf(os.Stderr, "clean up isolated checkpoint tmux: %v\n", err)
		code = 1
	}
	if err := cleanupStubs(); err != nil {
		fmt.Fprintf(os.Stderr, "clean up checkpoint test stubs: %v\n", err)
		code = 1
	}

	os.Exit(code)
}
