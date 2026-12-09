package tmux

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
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/Dicklesworthstone/ntm/internal/process"
)

var testSessionCounter atomic.Uint64

func TestMain(m *testing.M) {
	PaneProcessStartPoll = 5 * time.Millisecond
	if os.Getenv("NTM_TEST_TMUX_ENV_OWNED") == "1" {
		os.Exit(m.Run())
	}

	tmuxRoot, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-tmux-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create isolated tmux root: %v\n", err)
		os.Exit(1)
	}
	for _, setting := range []struct {
		key   string
		value string
	}{
		{key: "TMUX", value: ""},
		{key: "TMUX_PANE", value: ""},
		{key: "TMUX_TMPDIR", value: tmuxRoot},
	} {
		if err := os.Setenv(setting.key, setting.value); err != nil {
			_ = os.RemoveAll(tmuxRoot)
			fmt.Fprintf(os.Stderr, "set %s for tmux isolation: %v\n", setting.key, err)
			os.Exit(1)
		}
	}
	cleanupBinary := findInstalledTmuxBinaryPath()
	if cleanupBinary != "" {
		startupCtx, cancelStartup := context.WithTimeout(context.Background(), 8*time.Second)
		startArgs := []string{"start-server", ";", "set-option", "-s", "exit-empty", "off"}
		if _, statErr := os.Stat("/bin/sh"); statErr == nil {
			// Use lightweight POSIX /bin/sh as default-shell (never default-command,
			// which would spawn a wrapper child process and make IdleShell() false)
			// so panes skip heavy interactive .zshrc startup and never drop keys.
			startArgs = append(startArgs, ";", "set-option", "-g", "default-shell", "/bin/sh")
		}
		cmd := exec.CommandContext(
			startupCtx,
			cleanupBinary,
			startArgs...,
		)
		cmd.Env = isolatedTmuxTestEnvironment(tmuxRoot)
		output, startupErr := cmd.CombinedOutput()
		contextErr := startupCtx.Err()
		cancelStartup()
		if startupErr != nil {
			_ = os.RemoveAll(tmuxRoot)
			fmt.Fprintf(
				os.Stderr,
				"start isolated tmux server: %s: %v: %s\n",
				cleanupBinary,
				errors.Join(startupErr, contextErr),
				strings.TrimSpace(string(output)),
			)
			os.Exit(1)
		}
	}

	code := m.Run()
	if cleanupBinary != "" {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 8*time.Second)
		cmd := exec.CommandContext(cleanupCtx, cleanupBinary, "kill-server")
		cmd.Env = isolatedTmuxTestEnvironment(tmuxRoot)
		output, cleanupErr := cmd.CombinedOutput()
		contextErr := cleanupCtx.Err()
		cancelCleanup()
		if cleanupErr != nil {
			wrapped := fmt.Errorf(
				"%s kill-server: %w: %s",
				cleanupBinary,
				errors.Join(cleanupErr, contextErr),
				strings.TrimSpace(string(output)),
			)
			if ClassifyCommandError(wrapped).Kind != CommandErrorNoServer {
				fmt.Fprintf(os.Stderr, "stop isolated tmux server: %v\n", wrapped)
				code = 1
			}
		}
	}
	if err := os.RemoveAll(tmuxRoot); err != nil {
		fmt.Fprintf(os.Stderr, "remove isolated tmux root %s: %v\n", tmuxRoot, err)
		code = 1
	}
	os.Exit(code)
}

func tmuxTestTempBase() string {
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	return "/tmp"
}

func isolatedTmuxTestEnvironment(root string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "TMUX", "TMUX_PANE", "TMUX_TMPDIR":
			continue
		default:
			env = append(env, entry)
		}
	}
	return append(env, "TMUX=", "TMUX_PANE=", "TMUX_TMPDIR="+root)
}

func TestPaneCommandIsShell(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		command string
		want    bool
	}{
		{command: "zsh", want: true},
		{command: "/bin/bash", want: true},
		{command: "  /usr/local/bin/fish  ", want: true},
		{command: "/bin/ash", want: true},
		{command: "mksh", want: true},
		{command: "yash", want: true},
		{command: "xonsh", want: true},
		{command: "elvish", want: true},
		{command: "pwsh.exe", want: true},
		{command: "grok"},
		{command: "/opt/bin/grok"},
		{command: ""},
	} {
		if got := PaneCommandIsShell(test.command); got != test.want {
			t.Fatalf("PaneCommandIsShell(%q) = %v, want %v", test.command, got, test.want)
		}
	}
}

// TestPaneAgentAlive covers the ntm#359 liveness rule against real processes:
// a pane whose root process is the agent itself is alive without children,
// while a shell root still needs a living child.
func TestPaneAgentAlive(t *testing.T) {
	t.Parallel()
	startProcess := func(t *testing.T, name string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...)
		setTestProcessGroup(cmd)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("stdin pipe for %s: %v", name, err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			killTestProcessGroup(cmd)
			_ = cmd.Wait()
		})
		return cmd
	}

	t.Run("agent as the pane's own process, no children", func(t *testing.T) {
		t.Parallel()
		agent := startProcess(t, "sleep", "30")
		if !PaneAgentAlive(agent.Process.Pid) {
			t.Fatalf("PaneAgentAlive(%d) = false for a live non-shell root process; between tool calls an agent has no children", agent.Process.Pid)
		}
	})

	shellBin := "sh"
	if _, err := os.Stat("/bin/sh"); err == nil {
		// Use the real POSIX shell directly so user PATH shims (e.g. a
		// `#!/usr/bin/env bash` wrapper) cannot briefly appear as `env`
		// before exec'ing `sh`.
		shellBin = "/bin/sh"
	}

	t.Run("shell root without a child is not a running agent", func(t *testing.T) {
		t.Parallel()
		// `read` is a builtin, so the shell waits on its stdin with no child.
		shell := startProcess(t, shellBin, "-c", "read line")
		if PaneAgentAlive(shell.Process.Pid) {
			t.Fatalf("PaneAgentAlive(%d) = true for a childless shell; an agent that exited back to its shell must read as dead", shell.Process.Pid)
		}
	})

	t.Run("shell root with a living child", func(t *testing.T) {
		t.Parallel()
		// The trailing `:` keeps the shell from exec'ing sleep in its place.
		shell := startProcess(t, shellBin, "-c", "sleep 30; :")
		deadline := time.Now().Add(5 * time.Second)
		for !PaneAgentAlive(shell.Process.Pid) {
			if time.Now().After(deadline) {
				t.Fatalf("PaneAgentAlive(%d) stayed false for a shell running a child", shell.Process.Pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("exited root process", func(t *testing.T) {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), "sleep", "0")
		if err := cmd.Run(); err != nil {
			t.Fatalf("run sleep 0: %v", err)
		}
		if PaneAgentAlive(cmd.Process.Pid) {
			t.Fatalf("PaneAgentAlive(%d) = true for a reaped process", cmd.Process.Pid)
		}
		if PaneAgentAlive(0) || PaneAgentAlive(-1) {
			t.Fatal("PaneAgentAlive accepted a non-positive PID")
		}
	})
}

func TestRootProcessIsNonShell(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want bool
	}{
		{argv: nil, want: false},
		{argv: []string{""}, want: false},
		{argv: []string{"-zsh"}, want: false},
		{argv: []string{"/bin/bash", "-l"}, want: false},
		{argv: []string{"fish"}, want: false},
		{argv: []string{"claude", "--resume"}, want: true},
		{argv: []string{"/usr/local/bin/node", "/opt/claude/cli.js"}, want: true},
		{argv: []string{"muse-bin-1.4.10-R6427.1"}, want: true},
	}
	for _, tc := range cases {
		if got := rootProcessIsNonShell(tc.argv); got != tc.want {
			t.Errorf("rootProcessIsNonShell(%q) = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

func TestValidatePaneLaunchBaseline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pane    Pane
		wantErr bool
	}{
		{name: "empty observation", pane: Pane{ID: "%1"}},
		{name: "shell", pane: Pane{ID: "%2", Command: "zsh"}},
		{name: "shell path", pane: Pane{ID: "%3", Command: "/bin/bash"}},
		{name: "starting (child has not exec'd the shell yet)", pane: Pane{ID: "%6", Command: "tmux"}},
		{name: "occupied utility", pane: Pane{ID: "%4", Command: "sleep"}, wantErr: true},
		{name: "occupied agent", pane: Pane{ID: "%5", Command: "/opt/bin/grok"}, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidatePaneLaunchBaseline(test.pane)
			if !test.wantErr {
				if err != nil {
					t.Fatalf("ValidatePaneLaunchBaseline(%+v) error = %v", test.pane, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidatePaneLaunchBaseline(%+v) error = nil, want occupied-pane rejection", test.pane)
			}
			if !errors.Is(err, ErrPaneOccupied) {
				t.Fatalf("ValidatePaneLaunchBaseline(%+v) error = %v, want wrapped ErrPaneOccupied", test.pane, err)
			}
			for _, want := range []string{test.pane.ID, strings.TrimSpace(test.pane.Command), "pre-launch", "non-shell", "free the pane"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("ValidatePaneLaunchBaseline(%+v) error = %q, want %q", test.pane, err, want)
				}
			}
		})
	}
}

func TestValidatePaneLaunchBaselineLiveContextRefusesInsteadOfRetargeting(t *testing.T) {
	savedTimeout, savedPoll := paneLaunchSettleTimeout, paneLaunchSettlePoll
	paneLaunchSettleTimeout, paneLaunchSettlePoll = 60*time.Millisecond, 5*time.Millisecond
	defer func() { paneLaunchSettleTimeout, paneLaunchSettlePoll = savedTimeout, savedPoll }()
	ctx := context.Background()

	t.Run("exact target became occupied after the batch preflight", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) {
			return []Pane{{ID: "%other", Command: "zsh"}, {ID: "%target", Command: "claude"}}, nil
		}
		err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list)
		if err == nil || !errors.Is(err, ErrPaneOccupied) {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v, want occupied-pane rejection", err)
		}
		for _, want := range []string{"%target", `"claude"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %q, want %q", err, want)
			}
		}
	})

	t.Run("exact target is still an idle shell", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) {
			return []Pane{{ID: "%other", Command: "vim"}, {ID: "%target", Command: "/bin/zsh"}}, nil
		}
		if err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list); err != nil {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v", err)
		}
	})

	t.Run("freshly created pane still shows tmux, then its shell", func(t *testing.T) {
		// tmux reports its own binary as the pane command until the child execs
		// the shell (~300 ms on Linux); the live check must wait, not refuse.
		calls := 0
		list := func(context.Context, string) ([]Pane, error) {
			calls++
			command := "tmux"
			if calls >= 3 {
				command = "zsh"
			}
			return []Pane{{ID: "%target", Command: command}}, nil
		}
		if err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list); err != nil {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v, want the launch to proceed once the shell appears", err)
		}
		if calls < 3 {
			t.Fatalf("listPanes called %d time(s), want the check to re-observe until the shell appears", calls)
		}
	})

	t.Run("pane that never leaves tmux is refused as a nested client after the settle window", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) {
			return []Pane{{ID: "%target", Command: "tmux"}}, nil
		}
		err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list)
		if err == nil || !errors.Is(err, ErrPaneOccupied) {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v, want occupied-pane refusal after the starting timeout", err)
		}
		if !strings.Contains(err.Error(), "did not become a shell") {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %q, want the starting-timeout wording", err)
		}
	})

	t.Run("missing target is never replaced by another pane", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) {
			return []Pane{{ID: "%other", Command: "zsh"}}, nil
		}
		err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list)
		if err == nil || !strings.Contains(err.Error(), "pane %target disappeared") {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v, want missing-pane refusal", err)
		}
	})

	t.Run("unreadable topology fails closed", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) {
			return nil, errors.New("tmux unavailable")
		}
		err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", list)
		if err == nil || !strings.Contains(err.Error(), "tmux unavailable") {
			t.Fatalf("validatePaneLaunchBaselineLiveContext() error = %v, want lister failure surfaced", err)
		}
	})

	t.Run("canceled context is not a launch", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		listed := false
		list := func(context.Context, string) ([]Pane, error) {
			listed = true
			return []Pane{{ID: "%target", Command: "zsh"}}, nil
		}
		err := validatePaneLaunchBaselineLiveContext(canceled, "project", "%target", list)
		if !errors.Is(err, context.Canceled) || listed {
			t.Fatalf("validatePaneLaunchBaselineLiveContext(canceled) error = %v listed=%v, want cancellation before any read", err, listed)
		}
	})

	t.Run("blank identifiers are refused", func(t *testing.T) {
		list := func(context.Context, string) ([]Pane, error) { return nil, nil }
		if err := validatePaneLaunchBaselineLiveContext(ctx, "", "%target", list); err == nil {
			t.Fatal("blank session accepted")
		}
		if err := validatePaneLaunchBaselineLiveContext(ctx, "project", " ", list); err == nil {
			t.Fatal("blank pane ID accepted")
		}
		if err := validatePaneLaunchBaselineLiveContext(ctx, "project", "%target", nil); err == nil {
			t.Fatal("nil lister accepted")
		}
	})
}

func TestWaitForPaneProcessStartRequiresStableNonShellObservation(t *testing.T) {
	t.Parallel()
	observations := [][]Pane{
		{{ID: "%7", Command: "zsh"}},
		{{ID: "%7", Command: "/opt/bin/grok"}},
		{{ID: "%7", Command: "grok"}},
	}
	calls := 0
	pane, err := waitForPaneProcessStartContext(
		t.Context(), "proj", "%7", 100*time.Millisecond, time.Millisecond, 2,
		func(context.Context, string) ([]Pane, error) {
			index := calls
			calls++
			if index >= len(observations) {
				index = len(observations) - 1
			}
			return observations[index], nil
		},
	)
	if err != nil {
		t.Fatalf("waitForPaneProcessStartContext returned error: %v", err)
	}
	if pane.ID != "%7" || calls != 3 {
		t.Fatalf("pane=%+v calls=%d, want %%7 after three observations", pane, calls)
	}
}

func TestWaitForPaneProcessStartRejectsImmediatelyExitingProcess(t *testing.T) {
	t.Parallel()
	observations := [][]Pane{
		{{ID: "%7", Command: "ash"}},
		{{ID: "%7", Command: "grok"}},
		{{ID: "%7", Command: "ash"}},
	}
	calls := 0
	_, err := waitForPaneProcessStartContext(
		t.Context(), "proj", "%7", 100*time.Millisecond, time.Millisecond, 2,
		func(context.Context, string) ([]Pane, error) {
			index := calls
			calls++
			if index >= len(observations) {
				index = len(observations) - 1
			}
			return observations[index], nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), `current command "ash"`) {
		t.Fatalf("error = %v, want stable-process timeout reporting ash", err)
	}
	if calls < 3 {
		t.Fatalf("pane observations=%d, want at least three", calls)
	}
}

func TestWaitForPaneProcessStartBoundsBlockingObservation(t *testing.T) {
	t.Parallel()
	started := time.Now()
	_, err := waitForPaneProcessStartContext(
		t.Context(), "proj", "%7", 20*time.Millisecond, time.Millisecond, 2,
		func(ctx context.Context, _ string) ([]Pane, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	)
	if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("error = %v, want bounded list-panes deadline", err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("blocking pane observation took %s, want a bounded timeout", elapsed)
	}
}

func TestWaitForPaneProcessStartReportsObservationFailureAndCancellation(t *testing.T) {
	t.Parallel()
	observationErr := errors.New("tmux socket unavailable")
	_, err := waitForPaneProcessStartContext(
		t.Context(), "proj", "%7", 5*time.Millisecond, time.Millisecond, 2,
		func(context.Context, string) ([]Pane, error) { return nil, observationErr },
	)
	if err == nil || !strings.Contains(err.Error(), observationErr.Error()) {
		t.Fatalf("error = %v, want observation failure", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = waitForPaneProcessStartContext(
		canceled, "proj", "%7", time.Second, time.Millisecond, 2,
		func(context.Context, string) ([]Pane, error) { return []Pane{{ID: "%7", Command: "zsh"}}, nil },
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v, want context.Canceled", err)
	}
}

func TestClassifySessionExistsResultUsesExactExitStatus(t *testing.T) {
	t.Parallel()
	exitOne := commandExitError(t, 1)
	exitTwo := commandExitError(t, 2)
	exit255 := commandExitError(t, 255)
	wrappedExitOne := fmt.Errorf("tmux has-session -t absent: %w: can't find session: absent", exitOne)
	wrappedExitTwo := fmt.Errorf("tmux has-session -t broken: %w: can't find session: broken", exitTwo)
	noServer := fmt.Errorf("tmux has-session -t first: %w: no server running on /tmp/tmux-1000/default", exitOne)
	noSocket := fmt.Errorf("tmux has-session -t first: %w: error connecting to /tmp/tmux-1000/default (No such file or directory)", exitOne)
	// tmux 3.6 with exit-empty off: a live server holding no sessions at all.
	emptyServer := fmt.Errorf("tmux has-session -t =absent: %w: no current target", exitOne)
	permissionSocket := fmt.Errorf("tmux has-session -t private: %w: error connecting to /tmp/tmux-1000/default (Permission denied)", exitOne)
	staleSocket := fmt.Errorf("tmux has-session -t stale: %w: error connecting to /tmp/tmux-1000/default (Connection refused)", exitOne)
	remoteFailure := fmt.Errorf("ssh -- host tmux has-session -t absent: %w: can't find session: absent", exit255)
	binaryMissing := &exec.Error{Name: "missing-tmux", Err: exec.ErrNotFound}
	permissionDenied := fmt.Errorf("tmux: %w", os.ErrPermission)
	unknown := errors.New("unexpected transport failure")

	for _, test := range []struct {
		name       string
		err        error
		wantExists bool
		wantErr    bool
	}{
		{name: "exists", wantExists: true},
		{name: "bare exit one is ambiguous", err: exitOne, wantErr: true},
		{name: "wrapped has-session exit one", err: wrappedExitOne},
		{name: "first session without server", err: noServer},
		{name: "first session without socket", err: noSocket},
		{name: "live server with no sessions", err: emptyServer},
		{name: "socket permission denied", err: permissionSocket, wantErr: true},
		{name: "stale socket connection refused", err: staleSocket, wantErr: true},
		{name: "exit two", err: exitTwo, wantErr: true},
		{name: "wrapped exit two", err: wrappedExitTwo, wantErr: true},
		{name: "remote exit 255", err: remoteFailure, wantErr: true},
		{name: "text-only named session absent", err: errors.New("can't find session: absent"), wantErr: true},
		{name: "text-only no server", err: errors.New("no server running on /tmp/tmux.sock"), wantErr: true},
		{name: "binary unavailable", err: binaryMissing, wantErr: true},
		{name: "permission denied", err: permissionDenied, wantErr: true},
		{name: "canceled", err: context.Canceled, wantErr: true},
		{name: "deadline", err: context.DeadlineExceeded, wantErr: true},
		{name: "unknown", err: unknown, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			exists, err := classifySessionExistsResult(test.err)
			if exists != test.wantExists || (err != nil) != test.wantErr {
				t.Fatalf("classifySessionExistsResult(%v) = (%v, %v), want exists=%v error=%v", test.err, exists, err, test.wantExists, test.wantErr)
			}
			if test.wantErr && err != test.err {
				t.Fatalf("infrastructure error identity changed: got %v want %v", err, test.err)
			}
		})
	}
}

func TestSendBufferCancellationRunsBoundedCleanupWithoutEnter(t *testing.T) {
	if os.Getenv("NTM_TEST_BUFFER_CLEANUP_HELPER") == "1" {
		root := os.Getenv("NTM_TEST_BUFFER_CLEANUP_ROOT")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- NewClient("").SendBufferWithDelayContext(ctx, "%1", "first\nsecond", true, time.Hour)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(root, "paste-started")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("fake tmux never entered paste-buffer")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("buffer send error = %v, want context.Canceled", err)
		}
		logData, err := os.ReadFile(filepath.Join(root, "tmux.log"))
		if err != nil {
			t.Fatalf("read fake tmux log: %v", err)
		}
		logText := string(logData)
		if !strings.Contains(logText, "load-buffer") || !strings.Contains(logText, "paste-buffer") ||
			!strings.Contains(logText, "delete-buffer") || strings.Contains(logText, "send-keys") {
			t.Fatalf("fake tmux calls = %q, want load/paste/delete and no Enter", logText)
		}
		return
	}

	root := t.TempDir()
	scriptPath := filepath.Join(root, "tmux")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$1" >> "$NTM_TEST_BUFFER_CLEANUP_ROOT/tmux.log"
case "$1" in
  load-buffer)
    cat >/dev/null
    ;;
  paste-buffer)
    : > "$NTM_TEST_BUFFER_CLEANUP_ROOT/paste-started"
    exec /bin/sleep 30
    ;;
  delete-buffer)
    : > "$NTM_TEST_BUFFER_CLEANUP_ROOT/delete-called"
    ;;
  send-keys)
    : > "$NTM_TEST_BUFFER_CLEANUP_ROOT/enter-called"
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSendBufferCancellationRunsBoundedCleanupWithoutEnter$")
	cmd.Env = append(os.Environ(),
		"NTM_TEST_BUFFER_CLEANUP_HELPER=1",
		"NTM_TEST_BUFFER_CLEANUP_ROOT="+root,
		"NTM_TEST_TMUX_ENV_OWNED=1",
		"NTM_TMUX_BINARY="+scriptPath,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("buffer cleanup helper failed: %v output=%s", err, output)
	}
}

// createTestSession creates a unique test session with cleanup
func createTestSession(t *testing.T) string {
	t.Helper()
	if !IsInstalled() {
		t.Skip("tmux not installed")
	}
	name := fmt.Sprintf("ntm_test_%d_%d", os.Getpid(), testSessionCounter.Add(1))
	t.Cleanup(func() {
		_ = DefaultClient.KillSession(name) // ignore error on cleanup
	})
	if err := CreateSession(name, os.TempDir()); err != nil {
		// Skip instead of fail when tmux server has issues (common on CI)
		t.Skipf("failed to create test session: %v", err)
	}
	// Small delay to let tmux settle (/bin/sh starts in ~1ms on isolated test servers)
	time.Sleep(25 * time.Millisecond)
	return name
}

// skipIfNoTmux skips the test if tmux is not installed
func skipIfNoTmux(t *testing.T) {
	t.Helper()
	if !IsInstalled() {
		t.Skip("tmux not installed, skipping test")
	}
}

// ntm spawn --privacy records its settings on the session, where every other
// ntm process reads them back for as long as the session exists.
func TestRealSessionPrivacyRoundTrip(t *testing.T) {
	t.Parallel()
	session := createTestSession(t)
	ctx := context.Background()

	read := func() (bool, bool, bool) {
		t.Helper()
		privacyMode, allowPersist, recorded, err := SessionPrivacyContext(ctx, session)
		if err != nil {
			t.Fatalf("SessionPrivacyContext: %v", err)
		}
		return privacyMode, allowPersist, recorded
	}
	if _, _, recorded := read(); recorded {
		t.Fatal("a fresh session reported recorded privacy settings")
	}
	if err := SetSessionPrivacyContext(ctx, session, true, false); err != nil {
		t.Fatal(err)
	}
	if p, a, recorded := read(); !recorded || !p || a {
		t.Fatalf("after --privacy: privacy=%v allow=%v recorded=%v", p, a, recorded)
	}
	if err := SetSessionPrivacyContext(ctx, session, true, true); err != nil {
		t.Fatal(err)
	}
	if p, a, recorded := read(); !recorded || !p || !a {
		t.Fatalf("after --privacy --allow-persist: privacy=%v allow=%v recorded=%v", p, a, recorded)
	}
	if err := SetSessionPrivacyContext(ctx, session, false, false); err != nil {
		t.Fatal(err)
	}
	if _, _, recorded := read(); recorded {
		t.Fatal("clearing the settings left them recorded")
	}

	if err := DefaultClient.KillSession(session); err != nil {
		t.Fatal(err)
	}
	if _, _, recorded, err := SessionPrivacyContext(ctx, session); recorded || err != nil {
		t.Fatalf("a killed session = recorded %v, err %v; want nothing recorded and no error", recorded, err)
	}
}

func TestValidateSessionName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"myproject", false},
		{"my-project", false},
		{"my_project", false},
		{"MyProject123", false},
		{"", true},            // empty
		{"my.project", true},  // dot rejected
		{"my project", true},  // space rejected
		{"my:project", true},  // contains :
		{"my/project", true},  // contains /
		{"my\\project", true}, // contains \
		{"my;project", true},  // semicolon rejected
		{"my&project", true},  // ampersand rejected
		{"my$project", true},  // dollar rejected
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSessionName(tt.name)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateSessionName(%q) error = %v, wantErr %v", tt.name, err, tt.wantErr)
			}
		})
	}
}

func TestCreateSessionUsesReadableDetachedDimensions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell for the tmux transport")
	}
	root := t.TempDir()
	tmuxPath := filepath.Join(root, "tmux")
	script := `#!/bin/sh
printf '%s\000' "$@" >> "$NTM_SESSION_SIZE_LOG"
printf '\n' >> "$NTM_SESSION_SIZE_LOG"
if [ "${1:-}" = "${NTM_SESSION_SIZE_FAIL:-}" ]; then
  printf 'requested session failure\n' >&2
  exit 81
fi
case "${1:-}" in
  new-session|set-option) exit 0 ;;
  *) exit 64 ;;
esac
`
	if err := os.WriteFile(tmuxPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write tmux transport: %v", err)
	}
	t.Setenv("NTM_TMUX_BINARY", tmuxPath)

	for _, tt := range []struct {
		name         string
		historyLimit int
		useDefault   bool
		failCommand  string
		wantError    string
	}{
		{name: "default history", historyLimit: 50000, useDefault: true},
		{name: "custom history", historyLimit: 1234},
		{name: "tmux history default", historyLimit: 0},
		{name: "creation failure", historyLimit: 50000, failCommand: "new-session", wantError: "requested session failure"},
		{name: "history failure", historyLimit: 50000, failCommand: "set-option", wantError: `tmux session "detached-size" was created but setting history limit failed`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "commands")
			t.Setenv("NTM_SESSION_SIZE_LOG", logPath)
			t.Setenv("NTM_SESSION_SIZE_FAIL", tt.failCommand)
			directory := filepath.Join(root, "project with spaces")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := NewClient("")
			var err error
			if tt.useDefault {
				err = client.CreateSessionContext(ctx, "detached-size", directory)
			} else {
				err = client.CreateSessionWithHistoryLimitContext(ctx, "detached-size", directory, tt.historyLimit)
			}
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("create detached session: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("create detached session error = %v, want %q", err, tt.wantError)
			}

			// Record argument boundaries and every command: the size must be set
			// at creation, without freezing later resizes via window-size manual.
			want := strings.Join([]string{"new-session", "-d", "-s", "detached-size", "-c", directory, "-x", "320", "-y", "100", ""}, "\x00") + "\n"
			if tt.historyLimit > 0 && tt.failCommand != "new-session" {
				want += strings.Join([]string{"set-option", "-t", "=detached-size:", "history-limit", fmt.Sprint(tt.historyLimit), ""}, "\x00") + "\n"
			}
			got, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatalf("read tmux command log: %v", readErr)
			}
			if string(got) != want {
				t.Fatalf("tmux commands = %q, want %q", got, want)
			}
		})
	}
}

func TestCreateSessionRejectsInvalidNameBeforeInvokingTmux(t *testing.T) {
	t.Parallel()
	client := NewClient("")

	err := client.CreateSessionWithHistoryLimit("bad/session", t.TempDir(), 0)
	if err == nil {
		t.Fatal("CreateSessionWithHistoryLimit() error = nil, want invalid session name error")
	}
	if !strings.Contains(err.Error(), "invalid session name") {
		t.Fatalf("CreateSessionWithHistoryLimit() error = %v, want invalid session name", err)
	}
}

func TestSessionCreationAndSplitHonorPreCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := NewClient("")

	if err := client.CreateSessionWithHistoryLimitContext(ctx, "cancel_test", t.TempDir(), DefaultHistoryLimit); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateSessionWithHistoryLimitContext() error = %v, want context.Canceled", err)
	}
	if _, err := client.SplitWindowContext(ctx, "cancel_test", t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("SplitWindowContext() error = %v, want context.Canceled", err)
	}
	if err := client.ApplyTiledLayoutContext(ctx, "cancel_test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyTiledLayoutContext() error = %v, want context.Canceled", err)
	}
	if err := client.KillPaneContext(ctx, "%999"); !errors.Is(err, context.Canceled) {
		t.Fatalf("KillPaneContext() error = %v, want context.Canceled", err)
	}
	if _, err := client.CapturePaneVisibleContext(ctx, "%999"); !errors.Is(err, context.Canceled) {
		t.Fatalf("CapturePaneVisibleContext() error = %v, want context.Canceled", err)
	}
}

func TestSessionCreationAndSplitRejectNilContext(t *testing.T) {
	t.Parallel()
	client := NewClient("")

	if err := client.CreateSessionWithHistoryLimitContext(nil, "nil_context_test", t.TempDir(), DefaultHistoryLimit); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("CreateSessionWithHistoryLimitContext(nil) error = %v, want required-context error", err)
	}
	if _, err := client.SplitWindowContext(nil, "nil_context_test", t.TempDir()); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("SplitWindowContext(nil) error = %v, want required-context error", err)
	}
	if err := client.ApplyTiledLayoutContext(nil, "nil_context_test"); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("ApplyTiledLayoutContext(nil) error = %v, want required-context error", err)
	}
	if err := client.KillPaneContext(nil, "%999"); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("KillPaneContext(nil) error = %v, want required-context error", err)
	}
}

func TestApplyTiledLayoutContextFailureHelper(t *testing.T) {
	failCommand := os.Getenv("NTM_LAYOUT_FAIL_COMMAND")
	if failCommand == "" {
		return
	}

	err := NewClient("").ApplyTiledLayoutContext(context.Background(), "layout-test")
	if err == nil {
		t.Fatalf("ApplyTiledLayoutContext() error = nil, want %s failure", failCommand)
	}
	if !strings.Contains(err.Error(), failCommand) || !strings.Contains(err.Error(), "layout-test:0") {
		t.Fatalf("ApplyTiledLayoutContext() error = %v, want command %q and window target", err, failCommand)
	}
}

func TestApplyTiledLayoutContextReturnsActuationFailures(t *testing.T) {
	root := t.TempDir()
	tmuxPath := filepath.Join(root, "tmux")
	script := `#!/bin/sh
case "${1:-}" in
  list-windows)
    printf '0\n'
    ;;
  display-message)
    if [ "${NTM_LAYOUT_FAIL_COMMAND:-}" = "display-message" ]; then exit 71; fi
    if [ "${NTM_LAYOUT_FAIL_COMMAND:-}" = "resize-pane" ]; then printf '1\n'; else printf '0\n'; fi
    ;;
  resize-pane)
    if [ "${NTM_LAYOUT_FAIL_COMMAND:-}" = "resize-pane" ]; then exit 72; fi
    ;;
  select-layout)
    if [ "${NTM_LAYOUT_FAIL_COMMAND:-}" = "select-layout" ]; then exit 73; fi
    ;;
  *)
    exit 64
    ;;
esac
`
	if err := os.WriteFile(tmuxPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write layout tmux: %v", err)
	}

	for _, failCommand := range []string{"display-message", "resize-pane", "select-layout"} {
		t.Run(failCommand, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestApplyTiledLayoutContextFailureHelper$")
			cmd.Env = append(os.Environ(),
				"NTM_TEST_TMUX_ENV_OWNED=1",
				"NTM_TMUX_BINARY="+tmuxPath,
				"NTM_LAYOUT_FAIL_COMMAND="+failCommand,
			)
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("layout failure helper timed out: %v output=%s", ctx.Err(), output)
			}
			if err != nil {
				t.Fatalf("layout failure helper failed: %v output=%s", err, output)
			}
		})
	}
}

func TestSessionPostCreationFailureHelper(t *testing.T) {
	mutation := os.Getenv("NTM_SESSION_MUTATION_FAILURE")
	if mutation == "" {
		return
	}

	client := NewClient("")
	switch mutation {
	case "history-limit":
		err := client.CreateSessionWithHistoryLimitContext(context.Background(), "created-session", t.TempDir(), 50000)
		if err == nil || !strings.Contains(err.Error(), "created-session") || !strings.Contains(err.Error(), "setting history limit failed") {
			t.Fatalf("CreateSessionWithHistoryLimitContext() error = %v, want truthful post-create failure", err)
		}
	case "split-layout":
		paneID, err := client.SplitWindowContext(context.Background(), "created-session", t.TempDir())
		if paneID != "%42" || err == nil || !strings.Contains(err.Error(), paneID) || !strings.Contains(err.Error(), "applying tiled layout failed") {
			t.Fatalf("SplitWindowContext() = (%q, %v), want created pane and truthful layout failure", paneID, err)
		}
	default:
		t.Fatalf("unknown mutation failure %q", mutation)
	}
}

func TestSessionCreationAndSplitReturnPostCreationFailures(t *testing.T) {
	root := t.TempDir()
	tmuxPath := filepath.Join(root, "tmux")
	script := `#!/bin/sh
case "${1:-}" in
  new-session)
	exit 0
	;;
  set-option)
	exit 81
	;;
  list-windows)
	printf '0\n'
	;;
  split-window)
	printf '%%42\n'
	;;
  select-layout)
	exit 82
	;;
  *)
	exit 64
	;;
esac
`
	if err := os.WriteFile(tmuxPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write post-creation tmux: %v", err)
	}

	for _, mutation := range []string{"history-limit", "split-layout"} {
		t.Run(mutation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSessionPostCreationFailureHelper$")
			cmd.Env = append(os.Environ(),
				"NTM_TEST_TMUX_ENV_OWNED=1",
				"NTM_TMUX_BINARY="+tmuxPath,
				"NTM_SESSION_MUTATION_FAILURE="+mutation,
			)
			output, err := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("post-creation helper timed out: %v output=%s", ctx.Err(), output)
			}
			if err != nil {
				t.Fatalf("post-creation helper failed: %v output=%s", err, output)
			}
		})
	}
}

func TestAgentTypeFromTitle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		title    string
		expected AgentType
	}{
		{"myproject__cc_1", AgentClaude},
		{"myproject__cod_1", AgentCodex},
		{"myproject__gmi_1", AgentGemini},
		{"myproject", AgentUser},
		{"zsh", AgentUser},
	}

	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			// Create a pane and check type detection logic
			pane := Pane{Title: tt.title, Type: AgentUser}

			// Apply same logic as GetPanes
			if contains(pane.Title, "__cc") {
				pane.Type = AgentClaude
			} else if contains(pane.Title, "__cod") {
				pane.Type = AgentCodex
			} else if contains(pane.Title, "__gmi") {
				pane.Type = AgentGemini
			}

			if pane.Type != tt.expected {
				t.Errorf("Expected type %v for title %q, got %v", tt.expected, tt.title, pane.Type)
			}
		})
	}
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestInTmux(t *testing.T) {
	// This will be false in test environment
	// Just verify the function doesn't panic
	_ = InTmux()
}

func TestIsInstalled(t *testing.T) {
	// This checks if tmux is installed on the system
	// Just verify the function doesn't panic
	_ = IsInstalled()
}

func TestSanitizePaneCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"simple command", "claude --model opus", false},
		{"tabs allowed", "codex\t--dangerously-bypass-approvals-and-sandbox", false},
		{"newline rejected", "echo hi\necho bye", true},
		{"carriage return rejected", "echo hi\recho bye", true},
		{"escape rejected", "echo \x1b[31mred\x1b[0m", true},
		{"null byte rejected", "echo hi\x00", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := SanitizePaneCommand(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SanitizePaneCommand(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

// ============== Session Management Tests ==============

func TestCreateSession(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)
	session := createTestSession(t)

	// Verify session exists
	if !SessionExists(session) {
		t.Errorf("session %s should exist after creation", session)
	}
}

func TestPrivateServerSurvivesEmptySessionTransition(t *testing.T) {
	skipIfNoTmux(t)
	acquireGlobalTmuxTestLock(t)

	first := fmt.Sprintf("ntm_test_empty_transition_first_%d", time.Now().UnixNano())
	second := fmt.Sprintf("ntm_test_empty_transition_second_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = DefaultClient.KillSession(first)
		_ = DefaultClient.KillSession(second)
	})
	if err := CreateSession(first, t.TempDir()); err != nil {
		t.Fatalf("create first isolated session: %v", err)
	}
	if err := DefaultClient.KillSession(first); err != nil {
		t.Fatalf("kill sole isolated session: %v", err)
	}

	exitEmpty, err := DefaultClient.Run("show-options", "-sv", "exit-empty")
	if err != nil {
		t.Fatalf("query isolated server after its last session exited: %v", err)
	}
	if got := strings.TrimSpace(exitEmpty); got != "off" {
		t.Fatalf("isolated server exit-empty = %q, want off", got)
	}
	if err := CreateSession(second, t.TempDir()); err != nil {
		t.Fatalf("create session immediately after empty transition: %v", err)
	}
}

func TestCreateSessionWithDir(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	// Create temp directory
	tmpDir := t.TempDir()

	name := fmt.Sprintf("ntm_test_dir_%d_%d", os.Getpid(), testSessionCounter.Add(1))
	t.Cleanup(func() { _ = DefaultClient.KillSession(name) })

	if err := CreateSession(name, tmpDir); err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Verify session was created
	if !SessionExists(name) {
		t.Errorf("session %s should exist", name)
	}
}

func TestSessionExistsNonExistent(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	nonExistent := "ntm_definitely_nonexistent_12345"
	if SessionExists(nonExistent) {
		t.Errorf("session %s should not exist", nonExistent)
	}
}

func TestKillSession(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	name := fmt.Sprintf("ntm_test_kill_%d_%d", os.Getpid(), testSessionCounter.Add(1))

	if err := CreateSession(name, os.TempDir()); err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	if !SessionExists(name) {
		t.Fatalf("session %s should exist before kill", name)
	}

	if err := DefaultClient.KillSession(name); err != nil {
		t.Errorf("KillSession failed: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	if SessionExists(name) {
		t.Errorf("session %s should not exist after kill", name)
	}
}

func TestListSessions(t *testing.T) {
	skipIfNoTmux(t)
	acquireGlobalTmuxTestLock(t)

	session := createTestSession(t)

	sessions, err := ListSessions()
	if err != nil {
		t.Fatalf("ListSessions failed: %v", err)
	}

	found := false
	for _, s := range sessions {
		if s.Name == session {
			found = true
			if s.Directory != os.TempDir() {
				t.Errorf("session directory = %q, want %q", s.Directory, os.TempDir())
			}
			if _, err := time.Parse(time.RFC3339, s.Created); err != nil {
				t.Errorf("invalid session creation time %q: %v", s.Created, err)
			}
			detail, err := GetSession(session)
			if err != nil || detail.Directory != s.Directory || detail.Created != s.Created {
				t.Errorf("session details disagree with inventory: %+v, %v", detail, err)
			}
			break
		}
	}

	if !found {
		t.Errorf("session %s not found in ListSessions result", session)
	}
}

func TestParseSessionRowProjectAndAttachment(t *testing.T) {
	dir := "/work/two projects" + FieldSeparator + "in name"
	fields := []string{"alpha", "3", "2", "1700000000"}
	got, err := parseSessionRow(strings.Join(append(fields, dir), FieldSeparator))
	if err != nil || got.Directory != dir || !got.Attached || got.Created != "2023-11-14T22:13:20Z" {
		t.Fatalf("session inventory = %+v, %v", got, err)
	}
	legacy, err := parseSessionRow(strings.Join(fields, FieldSeparator))
	if err != nil || legacy.Directory != "" {
		t.Fatalf("legacy row supplied a project: %+v, %v", legacy, err)
	}
}

func TestGetAllPanes_NoServerReturnsEmpty(t *testing.T) {
	skipIfNoTmux(t)

	// Point tmux at an empty socket directory so no server exists. Also
	// neutralize TMUX so a CI/agent shell that already lives inside a tmux
	// server cannot leak its panes into list-panes -a (bd-wt9d4).
	tmuxTmpDir, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-tmux-test-*")
	if err != nil {
		t.Fatalf("create short tmux socket root: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tmuxTmpDir); err != nil {
			t.Errorf("remove short tmux socket root %q: %v", tmuxTmpDir, err)
		}
	})
	t.Setenv("TMUX_TMPDIR", tmuxTmpDir)
	t.Setenv("TMUX", "")

	panes, err := GetAllPanes()
	if err != nil {
		t.Fatalf("GetAllPanes error: %v", err)
	}
	if panes == nil {
		t.Fatal("expected non-nil panes map")
	}
	if len(panes) != 0 {
		t.Fatalf("expected no panes, got %d", len(panes))
	}
}

func TestGetAllPanesAndListSessions_EmptyServerWithExitEmptyOffReturnsEmpty(t *testing.T) {
	skipIfNoTmux(t)

	tmuxTmpDir, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-tmux-empty-*")
	if err != nil {
		t.Fatalf("create short tmux socket root: %v", err)
	}
	t.Setenv("TMUX_TMPDIR", tmuxTmpDir)
	t.Setenv("TMUX", "")
	t.Cleanup(func() {
		killCmd := exec.Command(BinaryPath(), "kill-server")
		killCmd.Env = append(os.Environ(), "TMUX_TMPDIR="+tmuxTmpDir, "TMUX=")
		_ = killCmd.Run()
		if err := os.RemoveAll(tmuxTmpDir); err != nil {
			t.Errorf("remove short tmux socket root %q: %v", tmuxTmpDir, err)
		}
	})

	// Start a live tmux server with exit-empty off and zero sessions. On tmux
	// 3.4/3.6, `list-panes -a` exits 1 with "no current target".
	startCmd := exec.Command(BinaryPath(), "-f", "/dev/null", "start-server", ";", "set-option", "-g", "exit-empty", "off")
	if out, err := startCmd.CombinedOutput(); err != nil {
		t.Fatalf("start empty tmux server: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	panes, err := GetAllPanes()
	if err != nil {
		t.Fatalf("GetAllPanes on empty live server error: %v", err)
	}
	if panes == nil || len(panes) != 0 {
		t.Fatalf("GetAllPanes on empty live server = %#v, want non-nil empty map", panes)
	}

	sessions, err := ListSessions()
	if err != nil {
		t.Fatalf("ListSessions on empty live server error: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("ListSessions on empty live server = %#v, want empty", sessions)
	}
}

func TestGetSession(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	s, err := GetSession(session)
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}

	if s.Name != session {
		t.Errorf("GetSession returned wrong name: got %s, want %s", s.Name, session)
	}

	if s.Windows < 1 {
		t.Errorf("GetSession should show at least 1 window, got %d", s.Windows)
	}
}

func TestGetSessionNonExistent(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	_, err := GetSession("ntm_nonexistent_session")
	if err == nil {
		t.Error("GetSession should fail for non-existent session")
	}
}

// ============== Pane Operations Tests ==============

func TestGetPanes(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}

	if len(panes) < 1 {
		t.Errorf("GetPanes should return at least 1 pane, got %d", len(panes))
	}

	// Verify pane has expected fields
	pane := panes[0]
	if pane.ID == "" {
		t.Error("pane ID should not be empty")
	}
	if pane.Width == 0 || pane.Height == 0 {
		t.Errorf("pane dimensions should be positive: %dx%d", pane.Width, pane.Height)
	}
}

func TestSetPaneTitleRejectsValuesThatCorruptPaneDiscovery(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)
	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes before setting title: %v", err)
	}
	if len(panes) == 0 {
		t.Fatal("GetPanes returned no panes")
	}

	for _, title := range []string{
		"title" + FieldSeparator + "collision",
		"title\ncollision",
		"title\rcollision",
	} {
		if err := SetPaneTitle(panes[0].ID, title); err == nil {
			t.Fatalf("SetPaneTitle(%q) accepted a title that corrupts delimited tmux output", title)
		}
		if _, err := GetPanes(session); err != nil {
			t.Fatalf("GetPanes failed after rejecting title %q: %v", title, err)
		}
	}
}

func TestParsePaneFromPartsRejectsMalformedNumbers(t *testing.T) {
	t.Parallel()
	_, err := parsePaneFromParts(
		[]string{"%1", "not-an-index", "title", "zsh", "80", "24", "1"},
		[]string{"123", "0"},
	)
	if err == nil {
		t.Fatal("parsePaneFromParts accepted a malformed numeric field")
	}
}

func TestSplitWindow(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Get initial pane count
	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}
	initialCount := len(panes)

	// Split window
	paneID, err := SplitWindow(session, os.TempDir())
	if err != nil {
		t.Fatalf("SplitWindow failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	if paneID == "" {
		t.Error("SplitWindow should return pane ID")
	}

	// Verify pane count increased
	panes, err = GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}

	if len(panes) != initialCount+1 {
		t.Errorf("expected %d panes after split, got %d", initialCount+1, len(panes))
	}
}

func TestSplitWindowMultiple(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Create 4 more panes (5 total)
	for i := 0; i < 4; i++ {
		_, err := SplitWindow(session, os.TempDir())
		if err != nil {
			t.Fatalf("SplitWindow %d failed: %v", i, err)
		}
	}
	time.Sleep(200 * time.Millisecond)

	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}

	if len(panes) != 5 {
		t.Errorf("expected 5 panes, got %d", len(panes))
	}
}

func TestSetPaneTitle(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Get the first pane
	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}

	paneID := panes[0].ID
	newTitle := "test_pane_title"

	if err := SetPaneTitle(paneID, newTitle); err != nil {
		t.Fatalf("SetPaneTitle failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Verify title changed
	panes, err = GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes failed: %v", err)
	}

	found := false
	for _, p := range panes {
		if p.ID == paneID && p.Title == newTitle {
			found = true
			break
		}
	}

	if !found {
		t.Errorf("pane title should be %q", newTitle)
	}
}

// ============== Key Sending Tests ==============

func TestSendKeys(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Send some text without enter
	text := "hello world"
	panes, _ := GetPanes(session)
	target := panes[0].ID

	if err := SendKeys(target, text, false); err != nil {
		t.Fatalf("SendKeys failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Capture output to verify (text should be in buffer)
	output, err := CapturePaneOutput(target, 10)
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}

	// Normalize by removing all whitespace to handle terminal line wrapping on
	// narrow CI terminals (e.g., "hello wor\nld" should still match "hello world")
	removeAllWhitespace := func(s string) string {
		var result []rune
		for _, r := range s {
			if !unicode.IsSpace(r) {
				result = append(result, r)
			}
		}
		return string(result)
	}
	normalizedOutput := removeAllWhitespace(output)
	normalizedText := removeAllWhitespace(text)
	if !strings.Contains(normalizedOutput, normalizedText) {
		t.Logf("output: %q", output)
		t.Logf("normalized: %q", normalizedOutput)
		t.Errorf("output should contain %q (normalized: %q)", text, normalizedText)
	}
}

func TestSendKeysWithEnter(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, _ := GetPanes(session)
	target := panes[0].ID

	// Send echo command with enter
	if err := SendKeys(target, "echo TESTMARKER123", true); err != nil {
		t.Fatalf("SendKeys failed: %v", err)
	}
	time.Sleep(500 * time.Millisecond) // wait for command to execute

	output, err := CapturePaneOutput(target, 20)
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}

	if !strings.Contains(output, "TESTMARKER123") {
		t.Logf("output: %q", output)
		t.Errorf("output should contain TESTMARKER123")
	}
}

func TestSendInterrupt(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, _ := GetPanes(session)
	target := panes[0].ID

	// Just verify interrupt doesn't error
	if err := SendInterrupt(target); err != nil {
		t.Errorf("SendInterrupt failed: %v", err)
	}
}

func TestSendKeysMultiByteChunking(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)
	panes, _ := GetPanes(session)
	target := panes[0].ID

	// Create a payload larger than 4096 bytes with multi-byte characters.
	// '€' is 3 bytes (0xE2 0x82 0xAC).
	const numChars = 2000
	payload := strings.Repeat("€", numChars)

	// Use 'cat' to echo back input, avoiding shell line-editor limits (readline/zle)
	// which might choke on 6000+ byte lines or drop characters when flooded.
	if err := SendKeys(target, "cat", true); err != nil {
		t.Fatalf("Failed to start cat: %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	// Send the payload
	if err := SendKeys(target, payload, false); err != nil {
		t.Fatalf("SendKeys failed: %v", err)
	}
	// Send EOF to cat
	if err := SendKeys(target, "", true); err != nil { // Enter to ensure newline
		t.Fatalf("Failed to send newline: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := SendInterrupt(target); err != nil {
		t.Fatalf("Failed to interrupt cat: %v", err)
	}

	// Capture output
	output, err := CapturePaneOutput(target, 500) // Increase capture lines
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}

	// Analysis:
	// If the fix works, we should see very few UTF-8 replacement characters ().
	// If the fix failed, naive splitting would break the multi-byte char '€'
	// resulting in invalid UTF-8 sequences which are typically rendered as .
	// Allow a small tolerance (<=3) for terminal timing issues on CI.
	replacementCount := strings.Count(output, "\ufffd")
	if replacementCount > 3 {
		t.Errorf("Found %d UTF-8 replacement characters (), confirming corruption.", replacementCount)
	} else if replacementCount > 0 {
		t.Logf("Found %d UTF-8 replacement characters (within tolerance)", replacementCount)
	}

	// Due to shell/tmux buffer limits/rate-limiting, we might not get the full 6000 chars echoed back
	// in a short test window. But we should get a significant amount (at least the first chunk).
	// And crucially, it should be valid UTF-8 (no replacement chars).
	if len(output) < 100 {
		t.Errorf("Captured output too short: %d bytes", len(output))
	}

	// Verify we see our payload characters
	if !strings.Contains(output, "€€€") {
		t.Error("Output does not contain payload characters")
	}
}

// ============== Output Capture Tests ==============

func TestCapturePaneOutput(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, _ := GetPanes(session)
	target := panes[0].ID

	output, err := CapturePaneOutput(target, 10)
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}

	// Output should be a string (possibly empty for new pane)
	if output == "" {
		// This is fine for a new pane
		t.Log("captured empty output (expected for new pane)")
	}
}

func TestCapturePaneOutputWithContent(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, _ := GetPanes(session)
	target := panes[0].ID

	// Generate some output
	SendKeys(target, "echo LINE1; echo LINE2; echo LINE3", true)
	time.Sleep(300 * time.Millisecond)

	output, err := CapturePaneOutput(target, 10)
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}

	// Should contain our echo output
	if !strings.Contains(output, "LINE1") {
		t.Logf("output: %q", output)
		t.Error("output should contain LINE1")
	}
}

func TestCapturePaneOutputZeroAndNegativeBoundaries(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)
	panes, err := GetPanes(session)
	if err != nil || len(panes) == 0 {
		t.Fatalf("GetPanes(%s): %v", session, err)
	}
	target := panes[0].ID

	if err := SendKeys(target, "printf 'ZERO_TOP\\nZERO_MID\\nZERO_BOT\\n'", true); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	time.Sleep(250 * time.Millisecond)

	for _, lines := range []int{0, -10, 1, 500} {
		out, err := CapturePaneOutput(target, lines)
		if err != nil {
			t.Fatalf("CapturePaneOutput(lines=%d) failed: %v", lines, err)
		}
		if lines == 0 || lines == -10 || lines == 500 {
			for _, want := range []string{"ZERO_TOP", "ZERO_MID", "ZERO_BOT"} {
				if !strings.Contains(out, want) {
					t.Errorf("CapturePaneOutput(lines=%d) missing %q; got:\n%s", lines, want, out)
				}
			}
		}
	}
}

// ============== Layout Tests ==============

func TestApplyTiledLayout(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Create multiple panes
	for i := 0; i < 3; i++ {
		_, err := SplitWindow(session, os.TempDir())
		if err != nil {
			t.Fatalf("SplitWindow failed: %v", err)
		}
	}
	time.Sleep(200 * time.Millisecond)

	// Apply tiled layout
	if err := ApplyTiledLayout(session); err != nil {
		t.Errorf("ApplyTiledLayout failed: %v", err)
	}
}

func TestZoomPane(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Create another pane so we can zoom
	_, err := SplitWindow(session, os.TempDir())
	if err != nil {
		t.Fatalf("SplitWindow failed: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Get the first pane index
	panes, err := GetPanes(session)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Failed to get panes: %v", err)
	}
	firstPaneIndex := panes[0].Index

	// Zoom first pane
	if err := ZoomPane(session, firstPaneIndex); err != nil {
		t.Errorf("ZoomPane failed: %v", err)
	}
}

// ============== Helper Functions Tests ==============

func TestGetFirstWindow(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	winIdx, err := GetFirstWindow(session)
	if err != nil {
		t.Fatalf("GetFirstWindow failed: %v", err)
	}

	// Window index should be 0 or 1 depending on tmux config
	if winIdx < 0 || winIdx > 1 {
		t.Errorf("unexpected first window index: %d", winIdx)
	}
}

func TestGetCurrentSession(t *testing.T) {
	acquireGlobalTmuxTestLock(t)

	// This will return empty string when not in tmux
	session := GetCurrentSession()
	t.Logf("GetCurrentSession returned: %q", session)
}

func TestGetCurrentSessionContextRejectsCanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := DefaultClient.GetCurrentSessionContext(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GetCurrentSessionContext() error = %v, want context.Canceled", err)
	}
}

func TestSessionCreatedAtContextHonorsCancellationAndEarlierDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SSH fixture uses a POSIX shell")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	t.Setenv("NTM_SESSION_CREATED_CALLS", calls)
	t.Setenv("NTM_SESSION_CREATED_PROBE", "timestamp")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$NTM_SESSION_CREATED_CALLS\"\n" +
		"if [ \"$NTM_SESSION_CREATED_PROBE\" = stall ]; then exec " + ShellQuote(sleepPath) + " 30; fi\n" +
		"printf '1700000000\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	client := NewClient("session-age-probe.invalid")
	for _, read := range []func() (time.Time, error){
		func() (time.Time, error) { return client.SessionCreatedAt("session-age") },
		func() (time.Time, error) { return client.SessionCreatedAtContext(nil, "session-age") },
	} {
		created, err := read()
		if err != nil || !created.Equal(time.Unix(1700000000, 0)) {
			t.Fatalf("session creation time = %v, %v", created, err)
		}
	}
	before, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.SessionCreatedAtContext(ctx, "session-age"); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled lookup error = %v", err)
	}
	after, err := os.ReadFile(calls)
	if err != nil || string(after) != string(before) {
		t.Fatalf("pre-canceled lookup started a subprocess: %v", err)
	}

	// The helper's default command bound must preserve an earlier caller
	// deadline instead of replacing it with a fresh 30-second budget.
	t.Setenv("NTM_SESSION_CREATED_PROBE", "stall")
	deadlineCtx, deadlineCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer deadlineCancel()
	start := time.Now()
	if _, err := client.SessionCreatedAtContext(deadlineCtx, "session-age"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded lookup error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("lookup ignored its caller's earlier deadline: %v", elapsed)
	}
}

// ============== Additional Tests for Coverage ==============

func TestEnsureInstalled(t *testing.T) {
	err := EnsureInstalled()
	if IsInstalled() && err != nil {
		t.Errorf("EnsureInstalled should not error when tmux is installed: %v", err)
	}
	if !IsInstalled() && err == nil {
		t.Error("EnsureInstalled should error when tmux is not installed")
	}
}

func TestGetPaneActivity(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	panes, _ := GetPanes(session)
	paneID := panes[0].ID

	// Generate some activity
	SendKeys(paneID, "echo activity", true)
	time.Sleep(300 * time.Millisecond)

	activity, err := GetPaneActivity(paneID)
	if err != nil {
		// Some tmux versions may not support this - skip test
		t.Skipf("GetPaneActivity not supported: %v", err)
	}

	// Activity time should be recent (within last minute)
	if time.Since(activity) > time.Minute {
		t.Errorf("pane activity should be recent, got %v ago", time.Since(activity))
	}
}

func TestParsePaneActivityTimestamp(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 25, 6, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		raw       string
		want      time.Time
		wantError bool
	}{
		{name: "empty", raw: "", want: now},
		{name: "whitespace", raw: "   ", want: now},
		{name: "zero", raw: "0", want: now},
		{name: "negative", raw: "-1", want: now},
		{name: "valid", raw: "123", want: time.Unix(123, 0)},
		{name: "invalid", raw: "abc", wantError: true},
	}

	for _, tt := range tests {
		got, err := parsePaneActivityTimestamp(tt.raw, now)
		if tt.wantError {
			if err == nil {
				t.Fatalf("%s: expected error for %q", tt.name, tt.raw)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected error for %q: %v", tt.name, tt.raw, err)
		}
		if !got.Equal(tt.want) {
			t.Fatalf("%s: got %v want %v", tt.name, got, tt.want)
		}
	}
}

func TestGetPanesWithActivity(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	session := createTestSession(t)

	// Create additional pane
	_, err := SplitWindow(session, os.TempDir())
	if err != nil {
		t.Fatalf("SplitWindow failed: %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	// Generate activity
	panes, _ := GetPanes(session)
	for _, p := range panes {
		SendKeys(p.ID, "echo test", true)
	}
	time.Sleep(300 * time.Millisecond)

	// Get panes with activity
	panesWithActivity, err := GetPanesWithActivity(session)
	if err != nil {
		t.Fatalf("GetPanesWithActivity failed: %v", err)
	}

	if len(panesWithActivity) != len(panes) {
		t.Errorf("expected %d panes with activity, got %d", len(panes), len(panesWithActivity))
	}

	// Verify each pane has activity info
	for _, p := range panesWithActivity {
		if p.LastActivity.IsZero() {
			t.Errorf("pane %s should have activity timestamp", p.Pane.ID)
		}
	}
}

func TestListSessionsNoServer(t *testing.T) {
	// This just verifies the function handles edge cases
	// When tmux is running, it should return sessions or empty list
	skipIfNoTmux(t)
	acquireGlobalTmuxTestLock(t)

	sessions, err := ListSessions()
	// Should not error even if no sessions exist
	if err != nil {
		t.Logf("ListSessions returned error: %v", err)
	}
	t.Logf("ListSessions returned %d sessions", len(sessions))
}

func TestGetPanesWithBadSession(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	_, err := GetPanes("nonexistent_session_xyz")
	if err == nil {
		t.Error("GetPanes should fail for non-existent session")
	}
}

func TestSplitWindowWithBadSession(t *testing.T) {
	t.Parallel()
	skipIfNoTmux(t)

	_, err := SplitWindow("nonexistent_session_xyz", os.TempDir())
	if err == nil {
		t.Error("SplitWindow should fail for non-existent session")
	}
}

func TestAgentType_ProfileName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		agentType AgentType
		expected  string
	}{
		{AgentClaude, "Claude"},
		{AgentCodex, "Codex"},
		{AgentGemini, "Gemini"},
		{AgentUser, "User"},
		{AgentType("unknown"), "Unknown"},
	}

	for _, tt := range tests {
		t.Run(string(tt.agentType), func(t *testing.T) {
			result := tt.agentType.ProfileName()
			if result != tt.expected {
				t.Errorf("ProfileName() = %q, want %q", result, tt.expected)
			}
		})
	}
}

// ============== Binary Path Resolution Tests ==============

func TestBinaryPath(t *testing.T) {
	// BinaryPath should return a non-empty path
	path := BinaryPath()
	if path == "" {
		t.Fatal("BinaryPath() returned empty string")
	}

	// Path should either be a full path or "tmux" as fallback
	if path != "tmux" && !strings.HasPrefix(path, "/") {
		t.Errorf("BinaryPath() should return absolute path or 'tmux', got %q", path)
	}

	// If tmux is installed, the path should be a valid executable
	if IsInstalled() {
		// Path should point to an existing file
		if _, err := os.Stat(path); err != nil && path != "tmux" {
			t.Errorf("BinaryPath() returned non-existent path: %q", path)
		}
	}
}

func TestBinaryPathConsistency(t *testing.T) {
	// BinaryPath should return the same value when called multiple times
	// (it uses sync.Once internally)
	path1 := BinaryPath()
	path2 := BinaryPath()
	path3 := BinaryPath()

	if path1 != path2 || path2 != path3 {
		t.Errorf("BinaryPath() inconsistent: %q, %q, %q", path1, path2, path3)
	}
}

func TestBinaryPathExplicitOverrideWinsAfterInstalledPathIsCached(t *testing.T) {
	t.Setenv("NTM_TMUX_BINARY", "")
	if baseline := BinaryPath(); baseline == "" {
		t.Fatal("BinaryPath() returned an empty baseline")
	}
	override := filepath.Join(t.TempDir(), "late-custom-tmux")
	t.Setenv("NTM_TMUX_BINARY", "  "+override+"  ")
	if got := BinaryPath(); got != override {
		t.Fatalf("BinaryPath() after cache initialization = %q, want override %q", got, override)
	}
}

func TestBinaryPathPreferredLocations(t *testing.T) {
	// BinaryPath should prefer standard install locations
	path := BinaryPath()

	// If tmux is installed in a standard location, BinaryPath should find it
	preferredPaths := []string{
		"/usr/bin/tmux",
		"/usr/local/bin/tmux",
		"/opt/homebrew/bin/tmux",
	}

	// Check if path matches one of the preferred locations
	isPreferred := path == "tmux" // fallback is also acceptable
	for _, p := range preferredPaths {
		if path == p {
			isPreferred = true
			break
		}
	}

	// If tmux is installed but path is not from preferred locations,
	// it should at least be in PATH
	if IsInstalled() && !isPreferred {
		t.Logf("BinaryPath returned non-standard path: %q (this is fine if tmux is installed elsewhere)", path)
	}
}

// ============== Pure Function Tests ==============

func TestParseAgentFromTitleEdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		title       string
		wantType    AgentType
		wantIndex   int
		wantVariant string
		wantTags    []string
	}{
		{
			name:        "basic claude",
			title:       "myproject__cc_1",
			wantType:    AgentType("cc"),
			wantIndex:   1,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "codex with variant",
			title:       "myproject__cod_2_gpt4o",
			wantType:    AgentType("cod"),
			wantIndex:   2,
			wantVariant: "gpt4o",
			wantTags:    nil,
		},
		{
			name:        "gemini with tags",
			title:       "myproject__gmi_3[api,backend]",
			wantType:    AgentType("gmi"),
			wantIndex:   3,
			wantVariant: "",
			wantTags:    []string{"api", "backend"},
		},
		{
			name:        "full format",
			title:       "myproject__cc_1_opus[frontend,ui]",
			wantType:    AgentType("cc"),
			wantIndex:   1,
			wantVariant: "opus",
			wantTags:    []string{"frontend", "ui"},
		},
		{
			name:        "non-NTM format",
			title:       "zsh",
			wantType:    AgentUser,
			wantIndex:   0,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "double underscore no suffix",
			title:       "just__",
			wantType:    AgentUser,
			wantIndex:   0,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "single underscore",
			title:       "project_name",
			wantType:    AgentUser,
			wantIndex:   0,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "high index",
			title:       "session__cc_999",
			wantType:    AgentType("cc"),
			wantIndex:   999,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "custom agent type",
			title:       "session__aider_1",
			wantType:    AgentType("aider"),
			wantIndex:   1,
			wantVariant: "",
			wantTags:    nil,
		},
		{
			name:        "variant with special chars",
			title:       "session__cc_1_opus-4.5",
			wantType:    AgentType("cc"),
			wantIndex:   1,
			wantVariant: "opus-4.5",
			wantTags:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, gotIndex, gotVariant, gotTags := parseAgentFromTitle(tt.title)
			if gotType != tt.wantType {
				t.Errorf("parseAgentFromTitle(%q) type = %q, want %q", tt.title, gotType, tt.wantType)
			}
			if gotIndex != tt.wantIndex {
				t.Errorf("parseAgentFromTitle(%q) index = %d, want %d", tt.title, gotIndex, tt.wantIndex)
			}
			if gotVariant != tt.wantVariant {
				t.Errorf("parseAgentFromTitle(%q) variant = %q, want %q", tt.title, gotVariant, tt.wantVariant)
			}
			if len(gotTags) != len(tt.wantTags) {
				t.Errorf("parseAgentFromTitle(%q) tags = %v, want %v", tt.title, gotTags, tt.wantTags)
			} else {
				for i := range gotTags {
					if gotTags[i] != tt.wantTags[i] {
						t.Errorf("parseAgentFromTitle(%q) tags[%d] = %q, want %q", tt.title, i, gotTags[i], tt.wantTags[i])
					}
				}
			}
		})
	}
}

func TestDetectAgentFromCommandEdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    AgentType
	}{
		// Claude variants
		{"claude bare", "claude", AgentClaude},
		{"claude with args", "claude --model opus", AgentClaude},
		{"claude path", "/usr/bin/claude", AgentClaude},
		{"cc alias", "cc", AgentUser},
		{"cc with args", "cc --resume", AgentUser},

		// Codex variants
		{"codex bare", "codex", AgentCodex},
		{"codex with args", "codex --model gpt4o", AgentCodex},
		{"codex path", "/opt/codex", AgentCodex},
		{"cod alias", "cod", AgentUser},
		{"cod with args", "cod --dangerously-bypass", AgentUser},

		// Gemini variants
		{"gemini bare", "gemini", AgentGemini},
		{"gemini with args", "gemini --model flash", AgentGemini},
		{"gemini path", "/bin/gemini", AgentGemini},
		{"gmi alias", "gmi", AgentUser},
		{"gmi with args", "gmi start", AgentUser},

		// Grok Build requires an exact executable basename because "grok" is
		// common in unrelated executable names and search arguments.
		{"grok bare", "grok", AgentGrok},
		{"grok with args", "grok --always-approve", AgentGrok},
		{"grok path", "/home/user/.local/bin/grok --always-approve", AgentGrok},
		{"grok windows path", `C:\\Tools\\grok.exe --always-approve`, AgentGrok},
		{"ngrok", "ngrok http 8080", AgentUser},
		{"grok exporter", "grok-exporter", AgentUser},
		{"grok search argument", "rg grok", AgentUser},

		// Cursor
		{"cursor bare", "cursor", AgentCursor},
		{"cursor with args", "cursor .", AgentCursor},
		{"cursor path", "/Applications/cursor", AgentCursor},

		// Windsurf
		{"windsurf bare", "windsurf", AgentWindsurf},
		{"windsurf with args", "windsurf --new-window", AgentWindsurf},
		{"windsurf path", "/snap/bin/windsurf", AgentWindsurf},

		// Aider
		{"aider bare", "aider", AgentAider},
		{"aider with args", "aider --watch", AgentAider},
		{"aider path", "/home/user/.local/bin/aider", AgentAider},

		// User fallback
		{"bash", "bash", AgentUser},
		{"zsh", "zsh", AgentUser},
		{"vim", "vim", AgentUser},
		{"empty", "", AgentUser},
		{"random command", "some_random_program", AgentUser},

		// Case insensitivity
		{"CLAUDE uppercase", "CLAUDE", AgentClaude},
		{"Claude mixed", "Claude", AgentClaude},
		{"CODEX uppercase", "CODEX", AgentCodex},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detectAgentFromCommand(tt.command)
			if got != tt.want {
				t.Errorf("detectAgentFromCommand(%q) = %q, want %q", tt.command, got, tt.want)
			}
		})
	}
}

func TestDetectAgentFromArgvRequiresGrokExecutable(t *testing.T) {
	t.Parallel()
	positive := [][]string{{"grok", "--always-approve"}, {"/opt/xai/grok", "--model", "current"}}
	for _, argv := range positive {
		if got := detectAgentFromArgv(argv); got != AgentGrok {
			t.Errorf("detectAgentFromArgv(%q) = %q, want %q", argv, got, AgentGrok)
		}
	}
	negative := [][]string{{"ngrok", "http", "8080"}, {"grok-exporter"}, {"rg", "grok"}, {"bash", "-lc", "echo grok"}}
	for _, argv := range negative {
		if got := detectAgentFromArgv(argv); got == AgentGrok {
			t.Errorf("detectAgentFromArgv(%q) falsely detected Grok", argv)
		}
	}
}

// Regression test for acfs#267: when an agent runs under a wrapper
// like Bun, tmux's pane_current_command reports the wrapper, not the
// agent. We need to identify the wrapper as a candidate for deeper
// inspection (process-tree walk) rather than treating it as a plain
// user pane.
func TestIsAgentWrapperCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    bool
	}{
		// tmux `pane_current_command` returns the immediate process
		// basename — bare names like "bun", "node", or absolute paths.
		// It does NOT return argv, so all realistic inputs are short.
		{"bun bare", "bun", true},
		{"bun absolute path", "/home/jerry/.bun/bin/bun", true},
		{"node bare", "node", true},
		{"npx bare", "npx", true},
		{"deno bare", "deno", true},
		{"python bare", "python", true},
		{"python3 bare", "python3", true},

		// Shells — also wrappers when the agent was launched directly
		// inside the pane shell.
		{"sh", "sh", true},
		{"bash", "bash", true},
		{"zsh", "zsh", true},

		// Direct agent / non-wrapper commands.
		{"claude bare", "claude", false},
		{"codex bare", "codex", false},
		{"gemini bare", "gemini", false},
		{"random program", "some_other_tool", false},
		{"empty", "", false},

		// Case insensitivity / whitespace.
		{"BUN uppercase", "BUN", true},
		{"  bun with spaces", "  bun  ", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isAgentWrapperCommand(tt.command)
			if got != tt.want {
				t.Errorf("isAgentWrapperCommand(%q) = %v, want %v", tt.command, got, tt.want)
			}
		})
	}
}

// Tests the joined-argv detection path inside detectAgentFromProcessTree
// without spawning real processes. The logic that runs at each frame
// is `detectAgentFromCommand(strings.Join(argv, " "))` plus per-arg
// detection — exercise both shapes against the patterns we care
// about for issue acfs#267.
func TestDetectAgentFromCommand_BunCodexArgvShape(t *testing.T) {
	t.Parallel()

	// The exact argv shape from the issue body.
	bunCodexArgv := []string{
		"bun",
		"/home/jerry/.bun/bin/codex",
		"--dangerously-bypass-approvals-and-sandbox",
		"-m", "gpt-5.5-codex",
	}
	if got := detectAgentFromCommand(strings.Join(bunCodexArgv, " ")); got != AgentCodex {
		t.Errorf("joined bun-codex argv: detectAgentFromCommand = %q, want %q", got, AgentCodex)
	}

	// And one of the arg elements alone — `/home/.../codex` should
	// match through the `/codex` suffix branch.
	if got := detectAgentFromCommand("/home/jerry/.bun/bin/codex"); got != AgentCodex {
		t.Errorf("argv[1] /home/.../codex: detectAgentFromCommand = %q, want %q", got, AgentCodex)
	}
}

func TestFormatTagsEdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		tags []string
		want string
	}{
		{"nil", nil, ""},
		{"empty slice", []string{}, ""},
		{"single tag", []string{"frontend"}, "[frontend]"},
		{"two tags", []string{"api", "backend"}, "[api,backend]"},
		{"three tags", []string{"a", "b", "c"}, "[a,b,c]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatTags(tt.tags)
			if got != tt.want {
				t.Errorf("FormatTags(%v) = %q, want %q", tt.tags, got, tt.want)
			}
		})
	}
}

func TestParseTagsEdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tagStr string
		want   []string
	}{
		{"empty", "", nil},
		{"single", "frontend", []string{"frontend"}},
		{"multiple", "a,b,c", []string{"a", "b", "c"}},
		{"with spaces", "a, b, c", []string{"a", "b", "c"}},
		{"trailing comma", "a,b,", []string{"a", "b"}},
		{"leading comma", ",a,b", []string{"a", "b"}},
		{"only commas", ",,", nil},
		{"whitespace only entries", "a, ,b", []string{"a", "b"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseTags(tt.tagStr)
			if len(got) != len(tt.want) {
				t.Errorf("parseTags(%q) = %v, want %v", tt.tagStr, got, tt.want)
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("parseTags(%q)[%d] = %q, want %q", tt.tagStr, i, got[i], tt.want[i])
				}
			}
		})
	}
}

// ============== Pure Function Tests ==============

func TestFormatPaneName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		session   string
		agentType string
		index     int
		variant   string
		want      string
	}{
		{
			name:      "claude agent no variant",
			session:   "myproject",
			agentType: "cc",
			index:     1,
			variant:   "",
			want:      "myproject__cc_1",
		},
		{
			name:      "codex agent no variant",
			session:   "myproject",
			agentType: "cod",
			index:     2,
			variant:   "",
			want:      "myproject__cod_2",
		},
		{
			name:      "gemini agent no variant",
			session:   "backend",
			agentType: "gmi",
			index:     3,
			variant:   "",
			want:      "backend__gmi_3",
		},
		{
			name:      "claude with variant",
			session:   "myproject",
			agentType: "cc",
			index:     1,
			variant:   "opus",
			want:      "myproject__cc_1_opus",
		},
		{
			name:      "codex with variant",
			session:   "frontend",
			agentType: "cod",
			index:     4,
			variant:   "gpt5",
			want:      "frontend__cod_4_gpt5",
		},
		{
			name:      "user pane",
			session:   "test",
			agentType: "user",
			index:     0,
			variant:   "",
			want:      "test__user_0",
		},
		{
			name:      "hyphenated session name",
			session:   "my-cool-project",
			agentType: "cc",
			index:     1,
			variant:   "",
			want:      "my-cool-project__cc_1",
		},
		{
			name:      "underscore session name",
			session:   "my_other_project",
			agentType: "gmi",
			index:     5,
			variant:   "pro",
			want:      "my_other_project__gmi_5_pro",
		},
		{
			name:      "high index",
			session:   "swarm",
			agentType: "cc",
			index:     100,
			variant:   "",
			want:      "swarm__cc_100",
		},
		{
			name:      "zero index",
			session:   "proj",
			agentType: "user",
			index:     0,
			variant:   "",
			want:      "proj__user_0",
		},
		{
			name:      "claude alias canonicalized",
			session:   "proj",
			agentType: "claude",
			index:     2,
			variant:   "",
			want:      "proj__cc_2",
		},
		{
			name:      "codex alias canonicalized",
			session:   "proj",
			agentType: "openai-codex",
			index:     3,
			variant:   "gpt5",
			want:      "proj__cod_3_gpt5",
		},
		{
			name:      "unknown plugin type preserved",
			session:   "proj",
			agentType: "custom-plugin",
			index:     1,
			variant:   "",
			want:      "proj__custom-plugin_1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatPaneName(tt.session, tt.agentType, tt.index, tt.variant)
			if got != tt.want {
				t.Errorf("FormatPaneName(%q, %q, %d, %q) = %q, want %q",
					tt.session, tt.agentType, tt.index, tt.variant, got, tt.want)
			}
		})
	}
}

func TestNeedsBufferSend(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		agentType AgentType
		content   string
		want      bool
	}{
		// Gemini cases - uses buffer for newlines
		{
			name:      "gemini single line",
			agentType: AgentGemini,
			content:   "hello world",
			want:      false,
		},
		{
			name:      "gemini with newline",
			agentType: AgentGemini,
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "gemini multiple newlines",
			agentType: AgentGemini,
			content:   "a\nb\nc\nd",
			want:      true,
		},
		{
			name:      "gemini empty string",
			agentType: AgentGemini,
			content:   "",
			want:      false,
		},
		// Codex cases - uses buffer for newlines or large content (>512)
		{
			name:      "codex single line short",
			agentType: AgentCodex,
			content:   "hello world",
			want:      false,
		},
		{
			name:      "codex with newline",
			agentType: AgentCodex,
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "codex long content no newline",
			agentType: AgentCodex,
			content:   strings.Repeat("a", 513),
			want:      true,
		},
		{
			name:      "codex exactly 512 chars",
			agentType: AgentCodex,
			content:   strings.Repeat("b", 512),
			want:      false,
		},
		{
			name:      "codex 511 chars",
			agentType: AgentCodex,
			content:   strings.Repeat("c", 511),
			want:      false,
		},
		{
			name:      "codex empty string",
			agentType: AgentCodex,
			content:   "",
			want:      false,
		},
		{
			name:      "codex alias with newline",
			agentType: AgentType("codex"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "codex alias long content no newline",
			agentType: AgentType("codex"),
			content:   strings.Repeat("a", 513),
			want:      true,
		},
		{
			name:      "codex cli alias with newline",
			agentType: AgentType("codex-cli"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "openai codex alias long content no newline",
			agentType: AgentType("openai-codex"),
			content:   strings.Repeat("a", 513),
			want:      true,
		},
		// Claude cases - uses buffer for multi-line content
		{
			name:      "claude single line",
			agentType: AgentClaude,
			content:   "hello world",
			want:      false,
		},
		{
			name:      "claude with newline",
			agentType: AgentClaude,
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "claude long content",
			agentType: AgentClaude,
			content:   strings.Repeat("x", 1000),
			want:      false,
		},
		// Claude single-line autocomplete-trigger tokens — must buffer (#198)
		{
			name:      "claude single line with filename",
			agentType: AgentClaude,
			content:   "open README.md and summarize",
			want:      true,
		},
		{
			name:      "claude single line with path",
			agentType: AgentClaude,
			content:   "read .orch-dispatch/x.txt then start",
			want:      true,
		},
		{
			name:      "claude single line with leading slash path",
			agentType: AgentClaude,
			content:   "look at src/main.go",
			want:      true,
		},
		{
			name:      "claude single line with at mention",
			agentType: AgentClaude,
			content:   "review @internal/tmux/session.go",
			want:      true,
		},
		{
			name:      "claude single line plain prose no submit risk",
			agentType: AgentClaude,
			content:   "Reply with one word: ALIVE",
			want:      false,
		},
		{
			name:      "claude single line prose with sentence period",
			agentType: AgentClaude,
			content:   "Say hello. Then stop",
			want:      false,
		},
		{
			name:      "claude alias with newline",
			agentType: AgentType("claude"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "claude underscore alias with newline",
			agentType: AgentType("claude_code"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "gemini alias with newline",
			agentType: AgentType("gemini"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "gemini cli alias with newline",
			agentType: AgentType("gemini-cli"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "google gemini alias with newline",
			agentType: AgentType("google-gemini"),
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "codex alias trimmed and cased",
			agentType: AgentType(" CodEx "),
			content:   strings.Repeat("z", 513),
			want:      true,
		},
		// User pane - never uses buffer
		{
			name:      "user single line",
			agentType: AgentUser,
			content:   "echo hello",
			want:      false,
		},
		{
			name:      "user with newline",
			agentType: AgentUser,
			content:   "echo line1\necho line2",
			want:      false,
		},
		// Remaining built-in agent harnesses use buffer for multi-line prompts
		// (tmux 3.6+ send-keys -l strips newlines).
		{
			name:      "cursor single line",
			agentType: AgentCursor,
			content:   "test",
			want:      false,
		},
		{
			name:      "cursor with newline",
			agentType: AgentCursor,
			content:   "a\nb",
			want:      true,
		},
		{
			name:      "windsurf with newline",
			agentType: AgentWindsurf,
			content:   "x\ny",
			want:      true,
		},
		{
			name:      "aider with newline",
			agentType: AgentAider,
			content:   "test\ndata",
			want:      true,
		},
		{
			name:      "ollama single line",
			agentType: AgentOllama,
			content:   "hello",
			want:      false,
		},
		{
			name:      "ollama with newline",
			agentType: AgentOllama,
			content:   "line1\nline2",
			want:      true,
		},
		// Non-agent panes remain on literal send-keys.
		{
			name:      "user pane with newline",
			agentType: AgentUser,
			content:   "a\nb",
			want:      false,
		},
		{
			name:      "pi single line",
			agentType: AgentPi,
			content:   "hello",
			want:      false,
		},
		{
			name:      "pi with newline",
			agentType: AgentPi,
			content:   "line1\nline2",
			want:      true,
		},
		{
			name:      "grok single line",
			agentType: AgentGrok,
			content:   "hello",
			want:      false,
		},
		{
			name:      "grok with newline",
			agentType: AgentGrok,
			content:   "line1\nline2",
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := needsBufferSend(tt.agentType, tt.content)
			if got != tt.want {
				t.Errorf("needsBufferSend(%v, %q) = %v, want %v",
					tt.agentType, truncateForLog(tt.content), got, tt.want)
			}
		})
	}
}

// truncateForLog truncates long strings for readable test output
func truncateForLog(s string) string {
	if len(s) > 50 {
		return s[:47] + "..."
	}
	return s
}

func TestPaneSelectorTopologyHelpers(t *testing.T) {
	t.Parallel()
	panes := []Pane{
		{ID: "%0", WindowIndex: 0, Index: 0},
		{ID: "%1", WindowIndex: 0, Index: 1},
		{ID: "%2", WindowIndex: 1, Index: 0},
		{ID: "%3", WindowIndex: 1, Index: 1},
	}
	if !PanesSpanMultipleWindows(panes) {
		t.Fatal("PanesSpanMultipleWindows returned false for two-window fixture")
	}
	if got := PaneTargetKey(panes[3], true); got != "1.1" {
		t.Fatalf("PaneTargetKey multi-window = %q, want 1.1", got)
	}
	if got := PaneTargetKey(panes[3], false); got != "1" {
		t.Fatalf("PaneTargetKey single-window = %q, want 1", got)
	}

	tests := []struct {
		name        string
		pane        Pane
		selector    string
		multiWindow bool
		want        bool
	}{
		{name: "pane id", pane: panes[3], selector: "%3", multiWindow: true, want: true},
		{name: "window pane", pane: panes[3], selector: "1.1", multiWindow: true, want: true},
		{name: "multi-window bare selects window", pane: panes[2], selector: "1", multiWindow: true, want: true},
		{name: "multi-window bare rejects another window", pane: panes[1], selector: "1", multiWindow: true, want: false},
		{name: "single-window bare selects pane", pane: panes[1], selector: "1", multiWindow: false, want: true},
		{name: "malformed", pane: panes[1], selector: "1.x", multiWindow: true, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := PaneMatchesSelector(test.pane, test.selector, test.multiWindow); got != test.want {
				t.Fatalf("PaneMatchesSelector(%+v, %q, %v) = %v, want %v", test.pane, test.selector, test.multiWindow, got, test.want)
			}
		})
	}
}

func TestParsePaneSelectorStrict(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		kind  PaneSelectorKind
		valid bool
	}{
		{input: "0", kind: PaneSelectorPaneIndex, valid: true},
		{input: " 12 ", kind: PaneSelectorPaneIndex, valid: true},
		{input: "2.7", kind: PaneSelectorWindowPane, valid: true},
		{input: "%19", kind: PaneSelectorID, valid: true},
		{input: ""},
		{input: "-1"},
		{input: "+1"},
		{input: "%"},
		{input: "%x"},
		{input: "1."},
		{input: ".1"},
		{input: "1.2.3"},
		{input: "1 .2"},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			selector, err := ParsePaneSelector(test.input)
			if !test.valid {
				if err == nil {
					t.Fatalf("ParsePaneSelector(%q) succeeded: %+v", test.input, selector)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePaneSelector(%q) error: %v", test.input, err)
			}
			if selector.Kind != test.kind {
				t.Fatalf("ParsePaneSelector(%q) kind = %v, want %v", test.input, selector.Kind, test.kind)
			}
		})
	}
}

func TestResolvePaneSelectorsCanonicalContract(t *testing.T) {
	t.Parallel()
	panes := []Pane{
		{ID: "%3", WindowIndex: 1, Index: 1},
		{ID: "%0", WindowIndex: 0, Index: 0},
		{ID: "%2", WindowIndex: 1, Index: 0},
		{ID: "%1", WindowIndex: 0, Index: 1},
	}

	selected, err := ResolvePaneSelectors(panes, []string{"0.1", "%1", "1.0"}, false)
	if err != nil {
		t.Fatalf("ResolvePaneSelectors aliases: %v", err)
	}
	if len(selected) != 2 || selected[0].ID != "%1" || selected[1].ID != "%2" {
		t.Fatalf("ResolvePaneSelectors aliases = %+v, want %%1 then %%2", selected)
	}

	window, err := ResolvePaneSelectors(panes, []string{"1"}, false)
	if err != nil {
		t.Fatalf("ResolvePaneSelectors window: %v", err)
	}
	if len(window) != 2 || window[0].ID != "%2" || window[1].ID != "%3" {
		t.Fatalf("ResolvePaneSelectors window = %+v, want %%2 then %%3", window)
	}

	if _, err := ResolvePaneSelectors(panes, []string{"1"}, true); err == nil || !strings.Contains(err.Error(), "matched 2 panes") {
		t.Fatalf("ambiguous singular error = %v", err)
	}
	if _, err := ResolvePaneSelectors(panes, []string{"9.9"}, false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing selector error = %v", err)
	}
	if _, err := ResolvePaneSelectors(panes, []string{"1.x"}, false); err == nil || !strings.Contains(err.Error(), "invalid pane selector") {
		t.Fatalf("invalid selector error = %v", err)
	}
}

func TestResolvePaneSelectorsRealTmuxTopologyMatrix(t *testing.T) {
	t.Parallel()
	session := createTestSession(t)
	directory := t.TempDir()

	initial, err := GetPanes(session)
	if err != nil || len(initial) != 1 {
		t.Fatalf("initial panes = %d, err = %v; want one pane", len(initial), err)
	}
	baseWindow := initial[0].WindowIndex
	if _, err := DefaultClient.Run("split-window", "-d", "-t", fmt.Sprintf("%s:%d", session, baseWindow), "-c", directory); err != nil {
		t.Fatalf("split initial window: %v", err)
	}

	singleWindow, err := GetPanes(session)
	if err != nil {
		t.Fatalf("get single-window panes: %v", err)
	}
	if len(singleWindow) != 2 || PanesSpanMultipleWindows(singleWindow) {
		t.Fatalf("single-window topology = %+v, want two panes in one window", singleWindow)
	}
	for i, pane := range SortPanesByTopology(singleWindow) {
		if _, err := DefaultClient.Run("select-pane", "-t", pane.ID, "-T", fmt.Sprintf("%s__cc_%d", session, i+1)); err != nil {
			t.Fatalf("title single-window pane %s: %v", pane.ID, err)
		}
	}
	singleWindow, err = GetPanes(session)
	if err != nil {
		t.Fatalf("refresh single-window panes: %v", err)
	}
	orderedSingle := SortPanesByTopology(singleWindow)
	bare := fmt.Sprintf("%d", orderedSingle[1].Index)
	selected, err := ResolvePaneSelectors(singleWindow, []string{bare, orderedSingle[1].ID}, false)
	if err != nil {
		t.Fatalf("single-window alias resolution: %v", err)
	}
	if len(selected) != 1 || selected[0].ID != orderedSingle[1].ID {
		t.Fatalf("single-window alias resolution = %+v, want %s once", selected, orderedSingle[1].ID)
	}

	if _, err := DefaultClient.Run("new-window", "-d", "-t", session, "-c", directory); err != nil {
		t.Fatalf("create second window: %v", err)
	}
	multiWindow, err := GetPanes(session)
	if err != nil {
		t.Fatalf("get multi-window panes: %v", err)
	}
	secondWindow := -1
	for _, pane := range multiWindow {
		if pane.WindowIndex != baseWindow {
			secondWindow = pane.WindowIndex
			break
		}
	}
	if secondWindow < 0 {
		t.Fatalf("second window not found in %+v", multiWindow)
	}
	if _, err := DefaultClient.Run("split-window", "-d", "-t", fmt.Sprintf("%s:%d", session, secondWindow), "-c", directory); err != nil {
		t.Fatalf("split second window: %v", err)
	}

	multiWindow, err = GetPanes(session)
	if err != nil {
		t.Fatalf("refresh multi-window panes: %v", err)
	}
	orderedMulti := SortPanesByTopology(multiWindow)
	if len(orderedMulti) != 4 || !PanesSpanMultipleWindows(orderedMulti) {
		t.Fatalf("multi-window topology = %+v, want four panes across two windows", orderedMulti)
	}
	for i, pane := range orderedMulti {
		if _, err := DefaultClient.Run("select-pane", "-t", pane.ID, "-T", fmt.Sprintf("%s__cod_%d", session, i+1)); err != nil {
			t.Fatalf("title multi-window pane %s: %v", pane.ID, err)
		}
	}
	multiWindow, err = GetPanes(session)
	if err != nil {
		t.Fatalf("refresh titled multi-window panes: %v", err)
	}
	orderedMulti = SortPanesByTopology(multiWindow)

	exact := orderedMulti[2]
	aliases := []string{exact.Ref().Physical(), exact.ID, exact.Ref().Physical()}
	selected, err = ResolvePaneSelectors(multiWindow, aliases, true)
	if err != nil {
		t.Fatalf("multi-window exact alias resolution: %v", err)
	}
	if len(selected) != 1 || selected[0].ID != exact.ID {
		t.Fatalf("multi-window aliases = %+v, want %s once", selected, exact.ID)
	}

	windowSelector := fmt.Sprintf("%d", secondWindow)
	windowPanes, err := ResolvePaneSelectors(multiWindow, []string{windowSelector}, false)
	if err != nil {
		t.Fatalf("bare multi-window selector: %v", err)
	}
	if len(windowPanes) != 2 {
		t.Fatalf("bare window selector resolved %d panes, want 2: %+v", len(windowPanes), windowPanes)
	}
	if _, err := ResolvePaneSelectors(multiWindow, []string{windowSelector}, true); err == nil {
		t.Fatal("singular bare window selector succeeded, want ambiguity error")
	} else if selectorErr, ok := err.(*PaneSelectorError); !ok || selectorErr.Kind != PaneSelectorAmbiguous {
		t.Fatalf("singular bare window error = %T %v, want ambiguous PaneSelectorError", err, err)
	}
	if _, err := ResolvePaneSelectors(multiWindow, []string{"999.999"}, false); err == nil {
		t.Fatal("missing physical selector succeeded")
	} else if selectorErr, ok := err.(*PaneSelectorError); !ok || selectorErr.Kind != PaneSelectorNotFound {
		t.Fatalf("missing selector error = %T %v, want not-found PaneSelectorError", err, err)
	}
	if _, err := ResolvePaneSelectors(multiWindow, []string{"1.x"}, false); err == nil {
		t.Fatal("malformed selector succeeded")
	} else if selectorErr, ok := err.(*PaneSelectorError); !ok || selectorErr.Kind != PaneSelectorInvalid {
		t.Fatalf("malformed selector error = %T %v, want invalid PaneSelectorError", err, err)
	}

	// Put the operator pane after an agent in topology order. Selector identity
	// must remain stable regardless of where the user pane appears.
	userPane := orderedMulti[1]
	if _, err := DefaultClient.Run("select-pane", "-t", userPane.ID, "-T", "operator"); err != nil {
		t.Fatalf("mark reordered user pane: %v", err)
	}
	withUser, err := GetPanes(session)
	if err != nil {
		t.Fatalf("get reordered-user topology: %v", err)
	}
	orderedUser := SortPanesByTopology(withUser)
	if len(orderedUser) != 4 || orderedUser[0].Type == AgentUser || orderedUser[1].Type != AgentUser {
		t.Fatalf("user pane order = %+v, want user pane second", orderedUser)
	}
	selected, err = ResolvePaneSelectors(withUser, []string{exact.ID}, true)
	if err != nil || len(selected) != 1 || selected[0].ID != exact.ID {
		t.Fatalf("exact selection with reordered user = %+v, err=%v", selected, err)
	}
}

// tmux's command parser treats an argument ending in an unescaped ";" as a
// command terminator, and "--" does not protect it. Verified on tmux 3.5a:
// send-keys -l -- 'A=x;' delivers "A=x" and 'C=y;;' delivers "C=y;", while
// 'D=z\;' correctly delivers "D=z;".
func TestEscapeTrailingSemicolon(t *testing.T) {
	cases := map[string]string{
		"":      "",
		"plain": "plain",
		"A=x;":  `A=x\;`,
		";":     `\;`,
		"C=y;;": `C=y;\;`,
		"a;b":   "a;b", // interior semicolons are delivered verbatim
		// A slash before the semicolon is caller data. Add a new tmux escape
		// instead of treating the existing slash as parser syntax; otherwise
		// tmux consumes it and silently changes the delivered prompt.
		`D=z\;`:       `D=z\\;`,
		`E=w\\;`:      `E=w\\\;`,
		"trailing ; ": "trailing ; ",
	}
	for input, want := range cases {
		if got := escapeTrailingSemicolon(input); got != want {
			t.Errorf("escapeTrailingSemicolon(%q) = %q, want %q", input, got, want)
		}
	}
}

// Tests for the codex submission-verification heuristics (ntm-8ubn).
func TestCodexComposerHoldsPayload(t *testing.T) {
	message := "Fix the auth layer and report blockers.\nThen run the tests."

	cases := []struct {
		name    string
		capture string
		want    bool
	}{
		{
			name:    "unsubmitted prompt visible in composer",
			capture: "some earlier output\n› Fix the auth layer and report blockers.\n  Then run the tests.\n",
			want:    true,
		},
		{
			name:    "pasted placeholder in composer",
			capture: "banner\n› [Pasted text +12 lines]\n",
			want:    true,
		},
		{
			name:    "empty composer",
			capture: "response text\n› \n",
			want:    false,
		},
		{
			name:    "idle placeholder suggestion does not count as payload",
			capture: "response text\n› Try \"summarize this repo\"\n",
			want:    false,
		},
		{
			name:    "submitted prompt echoed in history without composer marker",
			capture: "user: Fix the auth layer and report blockers.\ncodex is thinking...\n",
			want:    false,
		},
		{
			// The critical false-failure case: codex echoes submitted user
			// messages into the transcript with a "›" prefix. Only the
			// bottom-most "›" line (the live composer) may count as payload.
			name:    "submitted prompt echoed with marker in transcript, empty composer below",
			capture: "› Fix the auth layer and report blockers.\n\nWorked for 2m 10s\nAll done, tests pass.\n› \n",
			want:    false,
		},
		{
			name:    "transcript echo above but payload still in composer below",
			capture: "› Fix the auth layer and report blockers.\nsome response\n› Fix the auth layer and report blockers.\n",
			want:    true,
		},
		{
			name:    "no composer marker at all",
			capture: "plain shell output\n$\n",
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexComposerHoldsPayload(tc.capture, message); got != tc.want {
				t.Errorf("codexComposerHoldsPayload() = %v, want %v\ncapture:\n%s", got, tc.want, tc.capture)
			}
		})
	}
}

func TestCodexLooksWorking(t *testing.T) {
	if !codexLooksWorking("Working (3s • Esc to interrupt)") {
		t.Error("working footer should classify as working")
	}
	if codexLooksWorking("› waiting for input\n") {
		t.Error("idle composer should not classify as working")
	}
}

// Tests for the Claude submission-verification heuristic (GH#241 / ntm-utq6).
func TestClaudeComposerHoldsPayload(t *testing.T) {
	message := "Refactor the dispatcher and run the tests.\nReport blockers."

	cases := []struct {
		name    string
		capture string
		want    bool
	}{
		{
			name:    "unsubmitted prompt in composer",
			capture: "some output\n╭────╮\n│ ❯ Refactor the dispatcher and run the tests. │\n╰────╯\n",
			want:    true,
		},
		{
			name:    "pasted stand-in in composer",
			capture: "banner\n│ ❯ [Pasted text #1 +8 lines] │\n",
			want:    true,
		},
		{
			name:    "empty composer",
			capture: "response done\n│ ❯  │\n⏵⏵ bypass permissions on\n",
			want:    false,
		},
		{
			name:    "history user turn with plain > above empty composer",
			capture: "> Refactor the dispatcher and run the tests.\nWorked on it.\n│ ❯  │\n",
			want:    false,
		},
		{
			name:    "no composer marker",
			capture: "plain shell\n$\n",
			want:    false,
		},
		{
			name:    "history echo above but payload still in composer below",
			capture: "❯ Refactor the dispatcher and run the tests.\nsome text\n│ ❯ Refactor the dispatcher and run the tests. │\n",
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeComposerHoldsPayload(tc.capture, message); got != tc.want {
				t.Errorf("claudeComposerHoldsPayload() = %v, want %v\ncapture:\n%s", got, tc.want, tc.capture)
			}
		})
	}
}

// AgentCLIDead (ntm-0g0b): only a definite bare shell in an agent-typed pane
// counts as dead — wrappers and unknown binaries must never false-refuse.
func TestAgentCLIDead(t *testing.T) {
	cases := []struct {
		name string
		pane Pane
		want bool
	}{
		{"claude pane at zsh is dead", Pane{Type: AgentClaude, Command: "zsh"}, true},
		{"codex pane at bash is dead", Pane{Type: AgentCodex, Command: "/bin/bash"}, true},
		{"claude pane running claude alive", Pane{Type: AgentClaude, Command: "claude"}, false},
		{"codex pane under bun wrapper alive", Pane{Type: AgentCodex, Command: "bun"}, false},
		{"agy pane under unknown binary alive", Pane{Type: AgentAntigravity, Command: "agy-locked"}, false},
		{"user pane at zsh is not dead", Pane{Type: AgentUser, Command: "zsh"}, false},
		{"unknown-typed pane at zsh not dead", Pane{Type: AgentType("mystery"), Command: "zsh"}, false},
		{"empty command not dead", Pane{Type: AgentClaude, Command: ""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pane.AgentCLIDead(); got != tc.want {
				t.Errorf("AgentCLIDead(%+v) = %v, want %v", tc.pane, got, tc.want)
			}
		})
	}
}

// ntm-5p0b: the pre-send composer clear sequence is per-agent because the
// same keys mean different things per TUI. Escape pairs enter history in
// Claude Code and current Codex, so Codex uses editing keys (GH#345).
func TestComposerClearKeys_PerAgentSequences(t *testing.T) {
	cases := []struct {
		agent AgentType
		want  []string
	}{
		{AgentCodex, []string{"C-e", "C-u"}},
		{AgentClaude, []string{"Escape", "C-u"}},
		{AgentGemini, []string{"C-u"}},
		{AgentUser, []string{"C-u"}},
	}
	for _, tc := range cases {
		got := ComposerClearKeys(tc.agent)
		if len(got) != len(tc.want) {
			t.Fatalf("ComposerClearKeys(%s) = %v, want %v", tc.agent, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("ComposerClearKeys(%s)[%d] = %q, want %q", tc.agent, i, got[i], tc.want[i])
			}
		}
	}
}

func TestComposerLineEmpty_BottomMostMarkerOnly(t *testing.T) {
	cases := []struct {
		name      string
		capture   string
		marker    string
		wantFound bool
		wantEmpty bool
	}{
		{"empty composer", "transcript\n› \n", "›", true, true},
		{"leftover text", "transcript\n› stale half-typed prompt\n", "›", true, false},
		{"history echo above live empty composer", "› old submitted msg\nworking...\n› \n", "›", true, true},
		{"no marker visible", "plain shell output\n$ \n", "›", false, false},
		{"claude leftover", "chat\n❯ residue\n", "❯", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, empty, _ := composerBlockEmpty(tc.capture, []string{tc.marker}, nil)
			if found != tc.wantFound || empty != tc.wantEmpty {
				t.Fatalf("composerBlockEmpty = (found=%v, empty=%v), want (found=%v, empty=%v)", found, empty, tc.wantFound, tc.wantEmpty)
			}
		})
	}
}

// Empty composers render dim placeholder hints after the marker (claude:
// `❯ Try "refactor <filepath>"`, codex: `› Ask Codex to...`); a plain capture
// cannot see dimness, so placeholder text must count as empty or every
// verified clear on an idle pane would false-fail.
func TestComposerLineEmpty_PlaceholderCountsAsEmpty(t *testing.T) {
	capture := "chat\n❯ Try \"refactor <filepath>\"\n────\n"
	found, empty, _ := composerBlockEmpty(capture, []string{"❯"}, composerPlaceholderPrefixes(AgentClaude))
	if !found || !empty {
		t.Fatalf("claude placeholder: got (found=%v, empty=%v), want (true, true)", found, empty)
	}
	found, empty, _ = composerBlockEmpty("› Ask Codex to do anything\n", []string{"›"}, composerPlaceholderPrefixes(AgentCodex))
	if !found || !empty {
		t.Fatalf("codex placeholder: got (found=%v, empty=%v), want (true, true)", found, empty)
	}
	// Real residue must still read as non-empty.
	found, empty, _ = composerBlockEmpty("❯ Try harder next time, agent\n", []string{"❯"}, composerPlaceholderPrefixes(AgentClaude))
	if !found {
		t.Fatalf("residue: marker not found")
	}
	if empty {
		t.Fatalf("residue starting with placeholder-adjacent text must not be empty unless it matches the exact placeholder prefix")
	}
}

// An empty pane_current_command means the pane's process is gone — tmux
// reports it for a pane whose command died instantly and is held open by
// remain-on-exit, which is exactly what launch verification exists to catch.
// This used to pass verification: the emptiness check ran on
// filepath.Base(""), which is ".", not "", so the guard was dead and "."
// counted as a stable non-shell process. Callers then reported the agent as
// successfully launched.
func TestWaitForPaneProcessStartRejectsEmptyCurrentCommand(t *testing.T) {
	t.Parallel()
	calls := 0
	_, err := waitForPaneProcessStartContext(
		t.Context(), "proj", "%7", 60*time.Millisecond, time.Millisecond, 2,
		func(context.Context, string) ([]Pane, error) {
			calls++
			return []Pane{{ID: "%7", Command: ""}}, nil
		},
	)
	if err == nil {
		t.Fatal("empty current command was accepted as a running agent process")
	}
	if !strings.Contains(err.Error(), "empty current command") {
		t.Fatalf("error = %q, want it to name the empty current command", err)
	}
	if calls < 2 {
		t.Fatalf("only %d observations taken; the wait should have kept polling", calls)
	}
}

// The breaker must shed load once open: exactly one probe per backoff window.
// cbRecordFailure used to clear cbProbing on every failure, so a failed probe
// re-armed the gate and the next caller was admitted as a fresh probe — the
// breaker admitted every caller against a fast-failing tmux and never shed
// anything.
func TestCircuitBreakerShedsLoadAfterFailedProbe(t *testing.T) {
	c := NewClient("")

	// Drive it open.
	for i := 0; i < cbMaxFailures; i++ {
		if err := c.cbCheck(); err != nil {
			t.Fatalf("cbCheck rejected call %d before the circuit opened: %v", i, err)
		}
		c.cbRecordFailure()
	}

	// First caller in the window is the probe and is admitted.
	if err := c.cbCheck(); err != nil {
		t.Fatalf("half-open probe was not admitted: %v", err)
	}
	c.cbRecordFailure() // the probe fails

	// Every subsequent caller in the window must be shed.
	for i := 0; i < 20; i++ {
		if err := c.cbCheck(); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("caller %d after a failed probe got err=%v, want ErrCircuitOpen", i, err)
		}
	}
}

// A successful probe must fully close the circuit again.
func TestCircuitBreakerClosesAfterSuccessfulProbe(t *testing.T) {
	c := NewClient("")
	for i := 0; i < cbMaxFailures; i++ {
		_ = c.cbCheck()
		c.cbRecordFailure()
	}
	if err := c.cbCheck(); err != nil {
		t.Fatalf("probe not admitted: %v", err)
	}
	c.cbRecordSuccess()
	for i := 0; i < 5; i++ {
		if err := c.cbCheck(); err != nil {
			t.Fatalf("call %d rejected after a successful probe: %v", i, err)
		}
	}
}

func TestNewSendBufferNameUniqueUnderConcurrency(t *testing.T) {
	// Concurrent sends must never share a tmux buffer name: paste-buffer -d
	// deletes the buffer after pasting, so a name collision means one send
	// pastes/deletes the other's payload ("no buffer ntm-..." in the field).
	const goroutines = 32
	const perGoroutine = 64
	names := make(chan string, goroutines*perGoroutine)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				names <- newSendBufferName()
			}
		}()
	}
	wg.Wait()
	close(names)
	seen := make(map[string]struct{}, goroutines*perGoroutine)
	prefix := fmt.Sprintf("ntm-%d-", os.Getpid())
	for name := range names {
		if _, dup := seen[name]; dup {
			t.Fatalf("duplicate buffer name generated: %s", name)
		}
		seen[name] = struct{}{}
		if !strings.HasPrefix(name, prefix) {
			t.Fatalf("buffer name %q missing PID prefix %q (cross-process uniqueness)", name, prefix)
		}
	}
}

// claudeComposerBox renders a bordered Claude Code composer around the given
// rows, matching the frame shape a wrapped entry produces.
func claudeComposerBox(rows ...string) string {
	out := "⏺ Previous turn output\n\n╭──────────────────────────────────────────────╮\n"
	for _, row := range rows {
		out += "│ " + row + "  │\n"
	}
	out += "╰──────────────────────────────────────────────╯\n  ? for shortcuts\n"
	return out
}

// TestComposerBlockEmptyCoversWrappedEntries is the ntm#300 regression: a
// stranded Claude prompt long enough to wrap renders its tail on the rows BELOW
// the marker, so a verifier that only reads the marker row calls a
// half-cleared composer "empty" and lets the leftover text survive delivery.
func TestComposerBlockEmptyCoversWrappedEntries(t *testing.T) {
	markers := composerMarkersForAgent(AgentClaude)
	placeholders := composerPlaceholderPrefixes(AgentClaude)

	wrapped := claudeComposerBox(
		"❯ this is a long stranded prompt that wrapped",
		"  across several visual rows and is one entry",
		"  that must be gone before delivery",
	)
	found, empty, text := composerBlockEmpty(wrapped, markers, placeholders)
	if !found || empty {
		t.Fatalf("wrapped entry: found=%v empty=%v, want found and not empty", found, empty)
	}
	if !strings.Contains(text, "across several visual rows") {
		t.Fatalf("residual text lost the continuation rows: %q", text)
	}

	// The exact half-cleared shape the old single-row check accepted.
	halfCleared := claudeComposerBox(
		"❯ ",
		"  across several visual rows and is one entry",
	)
	if _, empty, _ := composerBlockEmpty(halfCleared, markers, placeholders); empty {
		t.Fatal("a composer whose marker row was cleared but whose continuation rows still hold text must NOT verify as empty")
	}

	// A genuinely empty composer stays empty.
	if _, empty, _ := composerBlockEmpty(claudeComposerBox("❯ "), markers, placeholders); !empty {
		t.Fatal("an empty bordered composer must verify as empty")
	}
	// Placeholder hint text counts as empty.
	if _, empty, _ := composerBlockEmpty(claudeComposerBox(`❯ Try "fix the auth bug"`), markers, placeholders); !empty {
		t.Fatal("TUI placeholder text must count as an empty composer")
	}
	// An unboxed marker line keeps the old single-row behavior.
	if _, empty, _ := composerBlockEmpty("transcript\n❯ \n", markers, placeholders); !empty {
		t.Fatal("an unboxed empty composer must verify as empty")
	}
	if _, empty, _ := composerBlockEmpty("transcript\n❯ stranded\n", markers, placeholders); empty {
		t.Fatal("an unboxed composer holding text must not verify as empty")
	}
	// No marker at all is unverifiable, not empty.
	if found, _, _ := composerBlockEmpty("no composer here\n", markers, placeholders); found {
		t.Fatal("a capture with no marker must report found=false")
	}
}

// TestInspectComposerReportsWrappedUnsubmittedInput pins that the
// message-independent composer view sees a wrapped entry too, so
// `unsubmitted_input` is true for exactly the panes --clear-input must handle.
func TestInspectComposerReportsWrappedUnsubmittedInput(t *testing.T) {
	state := InspectComposer(claudeComposerBox(
		"❯ ",
		"  a wrapped entry whose head row was cleared",
	), AgentClaude)
	if !state.MarkerVisible || !state.HoldsText {
		t.Fatalf("InspectComposer(wrapped) = %+v, want MarkerVisible and HoldsText", state)
	}
	if state := InspectComposer(claudeComposerBox("❯ "), AgentClaude); !state.MarkerVisible || state.HoldsText {
		t.Fatalf("InspectComposer(empty) = %+v, want MarkerVisible without HoldsText", state)
	}
}

// TestInspectComposerQueuedFooterAboveBlankFrameRows: a frame capture keeps
// the pane's empty bottom rows, so when the agent UI does not reach the bottom
// of the pane the queued footer sits above a run of blank rows. The footer is
// still the live one and must be reported; a footer with more than the tail
// window of real output below it has scrolled away and must not be.
func TestInspectComposerQueuedFooterAboveBlankFrameRows(t *testing.T) {
	live := claudeComposerBox("❯ ") + "  Press up to edit queued messages\n"
	blankRows := strings.Repeat("\n", 2*queuedMarkerTailLines) + strings.Repeat("   \n", 3)
	if state := InspectComposer(live+blankRows, AgentClaude); !state.QueuedMessages {
		t.Fatalf("InspectComposer(footer above %d blank frame rows) = %+v, want QueuedMessages", 2*queuedMarkerTailLines+3, state)
	}
	if state := InspectComposer(live, AgentClaude); !state.QueuedMessages {
		t.Fatalf("InspectComposer(footer on the last row) = %+v, want QueuedMessages", state)
	}
	scrolled := live + strings.Repeat("⏺ later output\n", queuedMarkerTailLines+1) + blankRows
	if state := InspectComposer(scrolled, AgentClaude); state.QueuedMessages {
		t.Fatalf("InspectComposer(footer scrolled above the tail window) = %+v, want no QueuedMessages", state)
	}
}

// TestComposerClearEscalationIsBoundedAndKeyOnly pins the escalation ladder
// ntm#300 needs: the per-agent ritual, then end-of-entry + line-kill rounds,
// then a measured backspace drain that depends on no editor binding at all.
func TestComposerClearEscalationIsBoundedAndKeyOnly(t *testing.T) {
	if composerClearMaxRounds < 2 {
		t.Fatalf("composerClearMaxRounds = %d, want at least one escalation round", composerClearMaxRounds)
	}
	if got := composerClearEscalationKeys; len(got) != 2 || got[0] != "C-e" || got[1] != "C-u" {
		t.Fatalf("composerClearEscalationKeys = %v, want [C-e C-u]", got)
	}

	if got := backspaceCount(""); got <= 0 {
		t.Fatalf("backspaceCount(\"\") = %d, want a positive margin", got)
	}
	if got, want := backspaceCount("abcde"), len("abcde")+8; got != want {
		t.Fatalf("backspaceCount = %d, want %d", got, want)
	}
	// Multi-byte runes count once each, not per byte.
	if got, want := backspaceCount("héllo→"), 6+8; got != want {
		t.Fatalf("backspaceCount(multibyte) = %d, want %d", got, want)
	}
	long := strings.Repeat("x", composerClearMaxBackspaces*2)
	if got := backspaceCount(long); got != composerClearMaxBackspaces {
		t.Fatalf("backspaceCount(long) = %d, want the cap %d", got, composerClearMaxBackspaces)
	}
}

// TestComposerClearBlockerVocabularyIsDistinct pins that the typed reasons a
// clear can report are distinct and non-empty except for "no blocker", so the
// dispatch surface can render them without ambiguity (ntm#300).
func TestComposerClearBlockerVocabularyIsDistinct(t *testing.T) {
	if ComposerBlockerNone != "" {
		t.Fatalf("ComposerBlockerNone = %q, want the empty string", ComposerBlockerNone)
	}
	seen := map[ComposerClearBlocker]bool{}
	for _, blocker := range []ComposerClearBlocker{ComposerBlockerInput, ComposerBlockerQueued, ComposerBlockerModal} {
		if blocker == ComposerBlockerNone {
			t.Fatalf("blocker %q collides with ComposerBlockerNone", blocker)
		}
		if seen[blocker] {
			t.Fatalf("duplicate blocker value %q", blocker)
		}
		seen[blocker] = true
	}
}

func TestBorderedComposerPayloadSpansRows(t *testing.T) {
	const message = "Refactor the dispatcher and run the tests."
	cases := []struct {
		name    string
		capture string
		message string
		want    bool
	}{
		{"hard wrap inside word", claudeComposerBox("❯ Refactor the dispatch", "  er and run the tests."), message, true},
		{"word boundary wrap", claudeComposerBox("❯ Refactor the dispatcher", "  and run the tests."), message, true},
		{"numbered prompt", claudeComposerBox("❯ 1. Refactor the dispatch", "  er and run the tests."), "1. Refactor the dispatcher and run the tests.", true},
		{"unicode prompt", claudeComposerBox("❯ Réparer le réparti", "  teur et exécuter tous les tests."), "Réparer le répartiteur et exécuter tous les tests.", true},
		{"payload on continuation", claudeComposerBox("❯ ", "  Refactor the dispatch", "  er and run the tests."), message, true},
		{"wrapped pasted marker", claudeComposerBox("❯ [Pas", "  ted text +12 lines]"), message, true},
		{"wrong continuation", claudeComposerBox("❯ Refactor the dispatch", "  UNRELATED and run the tests."), message, false},
		{"missing word boundary", claudeComposerBox("❯ Refactor the dispatch", "  erand run the tests."), message, false},
		{"invented word boundary", claudeComposerBox("❯ Refactor the dis patcher", "  and run the tests."), message, false},
		{"blank row interrupts prefix", claudeComposerBox("❯ Refactor the dispatch", "", "  er and run the tests."), message, false},
		{"footer cannot finish prefix", claudeComposerBox("❯ Refactor the dispatch") + "er and run the tests.\n", message, false},
		{"empty box cannot borrow footer", claudeComposerBox("❯ ") + message + "\n", message, false},
		{"history above empty live box", claudeComposerBox("❯ Refactor the dispatch", "  er and run the tests.") + claudeComposerBox("❯ "), message, false},
		{"invalid bytes are not replacement characters", claudeComposerBox("❯ Refactor � authentication and run the tests."), "Refactor \xff authentication and run the tests.", false},
		{"unboxed wrapped behavior unchanged", "❯ Refactor the dispatch\ner and run the tests.\n", message, false},
		{"unboxed single row unchanged", "❯ " + message + "\n", message, true},
	}
	providers := []struct {
		name  string
		holds func(string, string) bool
	}{
		{"claude", claudeComposerHoldsPayload},
		{"grok", grokComposerHoldsPayload},
	}
	for _, provider := range providers {
		t.Run(provider.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					if got := provider.holds(tc.capture, tc.message); got != tc.want {
						t.Fatalf("holds payload = %v, want %v\ncapture:\n%s", got, tc.want, tc.capture)
					}
				})
			}
		})
	}
}

func TestVerifyBorderedComposerSubmissionRescuesWrappedPayload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell fixture")
	}
	const message = "Refactor the dispatcher and run the tests."
	const script = `#!/bin/sh
set -eu
case "$1" in
  capture-pane)
    if [ -f "$NTM_TEST_WRAPPED_COMPOSER_ROOT/submitted" ]; then
      cat "$NTM_TEST_WRAPPED_COMPOSER_ROOT/empty"
    else
      cat "$NTM_TEST_WRAPPED_COMPOSER_ROOT/held"
    fi
    ;;
  send-keys)
    for key in "$@"; do :; done
    printf '%s\n' "$key" >> "$NTM_TEST_WRAPPED_COMPOSER_ROOT/keys"
    if [ "$key" = Enter ] && [ "$NTM_TEST_WRAPPED_COMPOSER_RELEASE" = 1 ]; then
      : > "$NTM_TEST_WRAPPED_COMPOSER_ROOT/submitted"
    fi
    ;;
  *) exit 9 ;;
esac
`
	for _, provider := range []struct {
		name     string
		verify   func(*Client, context.Context, string, string, int) (bool, bool, error)
		wantKeys string
	}{
		{"claude", (*Client).VerifyClaudeSubmissionContext, "Escape\nEnter\n"},
		{"grok", (*Client).VerifyGrokSubmissionContext, "Enter\n"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			for _, outcome := range []struct {
				name          string
				release       string
				wantConfirmed bool
			}{
				{"rescued", "1", true},
				{"still stranded", "0", false},
			} {
				t.Run(outcome.name, func(t *testing.T) {
					root := t.TempDir()
					binary := filepath.Join(root, "tmux")
					if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
						t.Fatal(err)
					}
					for name, capture := range map[string]string{
						"held":  claudeComposerBox("❯ Refactor the dispatch", "  er and run the tests."),
						"empty": claudeComposerBox("❯ "),
					} {
						if err := os.WriteFile(filepath.Join(root, name), []byte(capture), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					t.Setenv("NTM_TMUX_BINARY", binary)
					t.Setenv("NTM_TEST_WRAPPED_COMPOSER_ROOT", root)
					t.Setenv("NTM_TEST_WRAPPED_COMPOSER_RELEASE", outcome.release)
					ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()
					client := NewClient("")
					client.MaxSendDelay = time.Millisecond
					confirmed, rescued, err := provider.verify(client, ctx, "%1", message, 80)
					if err != nil || confirmed != outcome.wantConfirmed || !rescued {
						t.Fatalf("verification = (%v, %v, %v), want (%v, true, nil)", confirmed, rescued, err, outcome.wantConfirmed)
					}
					keys, err := os.ReadFile(filepath.Join(root, "keys"))
					if err != nil {
						t.Fatal(err)
					}
					if string(keys) != provider.wantKeys {
						t.Fatalf("rescue keys = %q, want %q", keys, provider.wantKeys)
					}
				})
			}
		})
	}
}

func TestShellArgvLooksInteractiveRejectsCommandModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want bool
	}{
		{"login shell", []string{"-zsh"}, true},
		{"interactive shell", []string{"/bin/sh", "-i"}, true},
		{"interactive noclobber", []string{"bash", "-iC"}, true},
		{"interactive login flags", []string{"bash", "--noprofile", "--norc", "-il"}, true},
		{"command", []string{"sh", "-c", "agent"}, false},
		{"combined command flags", []string{"bash", "-lc", "agent"}, false},
		{"interactive command still exits", []string{"sh", "-ic", "agent"}, false},
		{"long command", []string{"fish", "--command=agent"}, false},
		{"script", []string{"sh", "/tmp/agent-wrapper"}, false},
		{"script after separator", []string{"sh", "--", "/tmp/agent-wrapper"}, false},
		{"stdin shell on pane terminal", []string{"bash", "-s"}, true},
		{"explicit interactive stdin", []string{"sh", "-is"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellArgvLooksInteractive(tc.argv); got != tc.want {
				t.Fatalf("shellArgvLooksInteractive(%q) = %t, want %t", tc.argv, got, tc.want)
			}
		})
	}
}

func TestValidatePanePersistentShellRootIdentity(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("persistent shell verification requires Linux or macOS")
	}
	for _, tc := range []struct {
		name  string
		file  string
		args  []string
		argv0 string
		want  bool
	}{
		{name: "interactive shell", file: "/bin/sh", args: []string{"-i"}, want: true},
		{name: "direct process", file: "sleep", args: []string{"30"}},
		{name: "direct process with shell argv zero", file: "sleep", args: []string{"30"}, argv0: "bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(tc.file, tc.args...)
			process.DetachControllingTerminal(cmd)
			if tc.argv0 != "" {
				cmd.Args[0] = tc.argv0
			}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			pane := Pane{ID: "%99", PID: cmd.Process.Pid, Type: AgentCodex, Command: "codex"}
			err = NewClient("").ValidatePanePersistentShellContext(t.Context(), pane)
			if (err == nil) != tc.want {
				t.Fatalf("persistent shell proof error = %v, want success=%t", err, tc.want)
			}
		})
	}
}

func TestValidatePanePersistentShellRejectsGoneRoot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("persistent shell verification requires Linux or macOS")
	}
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	pane := Pane{ID: "%99", PID: cmd.Process.Pid, Type: AgentCodex, Command: "sh"}
	if err := NewClient("").ValidatePanePersistentShellContext(t.Context(), pane); err == nil {
		t.Fatal("an exited root process was accepted as a persistent shell")
	}
}

func TestValidatePanePersistentShellRejectsFailedObservation(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("persistent shell verification requires Linux or macOS")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pane := Pane{ID: "%99", PID: os.Getpid(), Type: AgentCodex, Command: "sh"}
	if err := NewClient("").ValidatePanePersistentShellContext(t.Context(), pane); err == nil || !strings.Contains(err.Error(), "process snapshot") {
		t.Fatalf("failed process observation was not reported: %v", err)
	}
}

func TestPiComposerHoldsPayload_ScrolledAndPasteToken(t *testing.T) {
	t.Parallel()
	msg := "first line of long prompt\nmiddle line\nfinal trailing line here"
	scrolled := strings.Join([]string{
		"── ↑ 2 more ────────",
		"final trailing line here",
		"────────────────────",
		"~/proj",
		"↑1k 5%/200k",
	}, "\n")
	if !piComposerHoldsPayload(scrolled, msg) {
		t.Fatal("piComposerHoldsPayload(scrolled) = false, want true when trailing line remains visible")
	}

	wrappedSingle := strings.Repeat("alpha ", 40) + "final trailing phrase at cursor"
	scrolledWrapped := strings.Join([]string{
		"── ↑ 3 more ────────",
		"final trailing phrase at cursor",
		"────────────────────",
		"~/proj",
		"↑1k 5%/200k",
	}, "\n")
	if !piComposerHoldsPayload(scrolledWrapped, wrappedSingle) {
		t.Fatal("piComposerHoldsPayload(scrolled wrapped single line) = false, want true when trailing tail remains visible")
	}

	pasted := strings.Join([]string{
		"────────────────────",
		"[paste #1 12 lines]",
		"────────────────────",
		"~/proj",
		"↑1k 5%/200k",
	}, "\n")
	if !piComposerHoldsPayload(pasted, msg) {
		t.Fatal("piComposerHoldsPayload(paste token) = false, want true for collapsed paste token")
	}

	empty := strings.Join([]string{
		"────────────────────",
		"",
		"────────────────────",
		"~/proj",
		"↑1k 5%/200k",
	}, "\n")
	if piComposerHoldsPayload(empty, msg) {
		t.Fatal("piComposerHoldsPayload(empty) = true, want false")
	}
}

func TestZoomPaneByIDValidatesAndTargetsPhysicalPane(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tmux.log")
	binPath := filepath.Join(dir, "tmux")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$NTM_TEST_ZOOM_LOG\"\n"
	if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binPath)
	t.Setenv("NTM_TEST_ZOOM_LOG", logPath)

	client := NewClient("")

	// Non-physical selectors must fail before invoking tmux.
	for _, invalid := range []string{"", "0", "1.2", "%", "%abc", "  "} {
		if err := client.ZoomPaneByID(invalid); err == nil {
			t.Fatalf("ZoomPaneByID(%q) = nil, want validation error", invalid)
		}
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("expected invalid ZoomPaneByID calls not to invoke tmux, stat err = %v", err)
	}

	if err := client.ZoomPaneByID(" %20 "); err != nil {
		t.Fatalf("ZoomPaneByID(%%20) error = %v", err)
	}
	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read tmux log: %v", err)
	}
	want := "select-window -t %20\nselect-pane -t %20\nresize-pane -t %20 -Z\n"
	if string(got) != want {
		t.Fatalf("tmux invocations =\n%s\nwant:\n%s", string(got), want)
	}
}

func TestObservedSessionLifetimeFailsClosedBeforeContactingTmux(t *testing.T) {
	t.Parallel()
	// Any tmux invocation would fail as an unavailable binary instead of the
	// sentinel errors asserted below.
	client := NewClient("")
	client.Binary = filepath.Join(t.TempDir(), "missing-tmux")
	observed := SessionLifetime{Name: "ens", ID: "$3", ServerPID: 10, ServerStart: 20, SocketPath: "/tmp/ntm/default"}
	ctx := WithObservedSessionLifetime(t.Context(), observed)

	if err := client.SendKeyNameContext(ctx, "%1", "C-c"); !errors.Is(err, ErrPaneIdentityChanged) {
		t.Fatalf("unguarded pane input bound to a session = %v, want ErrPaneIdentityChanged", err)
	}
	other := observed
	other.ID = "$4"
	conflicted, err := WithPaneMutationGuard(WithObservedSessionLifetime(ctx, other), "%1", 99)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SendInterruptForAgentContext(conflicted, "%1", AgentClaude); !errors.Is(err, ErrSessionIdentityChanged) {
		t.Fatalf("conflicting nested session binding = %v, want ErrSessionIdentityChanged", err)
	}
	for _, bad := range []SessionLifetime{
		{},
		{Name: "ens.bad", ID: "$3", ServerPID: 10, ServerStart: 20, SocketPath: "/tmp/s"},
		{Name: "ens", ID: "3", ServerPID: 10, ServerStart: 20, SocketPath: "/tmp/s"},
		{Name: "ens", ID: "$3;kill-server", ServerPID: 10, ServerStart: 20, SocketPath: "/tmp/s"},
		{Name: "ens", ID: "$3", ServerStart: 20, SocketPath: "/tmp/s"},
		{Name: "ens", ID: "$3", ServerPID: 10, SocketPath: "/tmp/s"},
		{Name: "ens", ID: "$3", ServerPID: 10, ServerStart: 20},
		{Name: "ens", ID: "$3", ServerPID: 10, ServerStart: 20, SocketPath: "/tmp/s\n#{pid}"},
	} {
		if _, err := client.ListSessionLifetimePanesContext(t.Context(), bad); !errors.Is(err, ErrSessionIdentityChanged) {
			t.Fatalf("listing with unfenceable lifetime %+v = %v", bad, err)
		}
		if err := client.KillSessionIfCurrentContext(t.Context(), bad); !errors.Is(err, ErrSessionIdentityChanged) {
			t.Fatalf("kill with unfenceable lifetime %+v = %v", bad, err)
		}
	}
}

// TestSessionLifetimeFenceOnRealServer observes a session through a socket
// whose path contains tmux format syntax, then checks that only the exact
// observed lifetime can list or kill it.
func TestSessionLifetimeFenceOnRealServer(t *testing.T) {
	t.Parallel()
	realTmux := findInstalledTmuxBinaryPath()
	if realTmux == "" {
		t.Skip("tmux not installed")
	}
	root, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-fence-")
	if err != nil {
		t.Fatal(err)
	}
	socketDir := filepath.Join(root, "a,b}c#d")
	if err := os.Mkdir(socketDir, 0o700); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(root, "tmux")
	script := "#!/bin/sh\nexec " + ShellQuote(realTmux) + " -S " + ShellQuote(filepath.Join(socketDir, "s")) + " -f /dev/null \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	client := NewClient("")
	client.Binary = shim
	t.Cleanup(func() {
		_ = exec.Command(shim, "kill-server").Run()
		_ = os.RemoveAll(root)
	})
	const session = "fence-socket"
	if err := client.RunSilent("new-session", "-d", "-s", session, "/bin/sleep", "600"); err != nil {
		t.Fatal(err)
	}
	// The guarded kill below removes the server's last session. Keep the
	// server running, so the second kill asks a live server about a vanished
	// session instead of racing the server's own exit ("server exited
	// unexpectedly" is not an answer about the session).
	if err := client.RunSilent("set-option", "-s", "exit-empty", "off"); err != nil {
		t.Fatal(err)
	}

	observed, err := client.ObserveSessionLifetimeContext(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	if observed.Name != session || !strings.HasPrefix(observed.ID, "$") || observed.ServerPID <= 0 || observed.ServerStart <= 0 || !strings.Contains(observed.SocketPath, "a,b}c#d") {
		t.Fatalf("observed lifetime = %+v", observed)
	}
	if err := client.CheckSessionLifetimeContext(t.Context(), observed); err != nil {
		t.Fatalf("unchanged lifetime check = %v", err)
	}
	panes, err := client.ListSessionLifetimePanesContext(t.Context(), observed)
	if err != nil || len(panes) != 1 {
		t.Fatalf("fenced listing = %+v, %v", panes, err)
	}

	// Each field of the lifetime is load-bearing on its own.
	for _, stale := range []SessionLifetime{
		{Name: "fence-other", ID: observed.ID, ServerPID: observed.ServerPID, ServerStart: observed.ServerStart, SocketPath: observed.SocketPath},
		{Name: session, ID: "$999", ServerPID: observed.ServerPID, ServerStart: observed.ServerStart, SocketPath: observed.SocketPath},
		{Name: session, ID: observed.ID, ServerPID: observed.ServerPID + 1, ServerStart: observed.ServerStart, SocketPath: observed.SocketPath},
		{Name: session, ID: observed.ID, ServerPID: observed.ServerPID, ServerStart: observed.ServerStart - 1, SocketPath: observed.SocketPath},
		{Name: session, ID: observed.ID, ServerPID: observed.ServerPID, ServerStart: observed.ServerStart, SocketPath: observed.SocketPath + "x"},
	} {
		if _, err := client.ListSessionLifetimePanesContext(t.Context(), stale); !errors.Is(err, ErrSessionIdentityChanged) {
			t.Fatalf("listing with stale lifetime %+v = %v", stale, err)
		}
		if err := client.KillSessionIfCurrentContext(t.Context(), stale); !errors.Is(err, ErrSessionIdentityChanged) {
			t.Fatalf("kill with stale lifetime %+v = %v", stale, err)
		}
		if !client.SessionExists(session) {
			t.Fatalf("stale lifetime %+v killed the session", stale)
		}
	}

	if err := client.KillSessionIfCurrentContext(t.Context(), observed); err != nil {
		t.Fatalf("kill with the observed lifetime = %v", err)
	}
	if client.SessionExists(session) {
		t.Fatal("observed session survived its guarded kill")
	}
	if err := client.KillSessionIfCurrentContext(t.Context(), observed); !errors.Is(err, ErrSessionIdentityChanged) {
		t.Fatalf("second kill of a vanished session = %v, want ErrSessionIdentityChanged", err)
	}
}

// TestCreateSessionLifetimeIsReportedByNewSession creates sessions on a
// private server, directly and through the SSH transport (an ssh stand-in
// that runs the remote command on this host, against the same server), and
// checks that the identity new-session reported (-P -F) is the session's own,
// as observing its name reads it, with the history limit set. A report that
// cannot be read is ErrSessionLifetimeUnreadable, which says the session was
// created; a failed new-session is not.
func TestCreateSessionLifetimeIsReportedByNewSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell for the tmux and SSH transports")
	}
	realTmux := findInstalledTmuxBinaryPath()
	if realTmux == "" {
		t.Skip("tmux not installed")
	}
	root, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-created-")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	privateTmux, sshCalls := filepath.Join(bin, "tmux"), filepath.Join(root, "ssh.calls")
	wrapper := "#!/bin/sh\nexec env SHELL=/bin/sh " + ShellQuote(realTmux) + " -S " + ShellQuote(filepath.Join(root, "s")) + " -f /dev/null \"$@\"\n"
	if err := os.WriteFile(privateTmux, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	// ssh -- HOST COMMAND runs COMMAND here, as the remote host's shell
	// would; its tmux is the private server's wrapper, first on PATH.
	ssh := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + ShellQuote(sshCalls) + "\n[ \"$1\" = -- ] && shift\nshift\nexec /bin/sh -c \"$1\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	local := NewClient("")
	local.Binary = privateTmux
	t.Cleanup(func() {
		_ = exec.Command(privateTmux, "kill-server").Run()
		_ = os.RemoveAll(root)
	})

	for _, tc := range []struct {
		session string
		client  *Client
	}{
		{session: "created-local", client: local},
		{session: "created-remote", client: NewClient("created-session-host.invalid")},
	} {
		created, err := tc.client.CreateSessionLifetimeContext(t.Context(), tc.session, root)
		if err != nil {
			t.Fatalf("create %s: %v", tc.session, err)
		}
		observed, err := local.ObserveSessionLifetimeContext(t.Context(), tc.session)
		if err != nil {
			t.Fatal(err)
		}
		if created != observed || created.Name != tc.session {
			t.Fatalf("new-session reported %+v for %s, which is %+v", created, tc.session, observed)
		}
		history, err := local.RunContext(t.Context(), "show-options", "-v", "-t", SessionOptionTarget(tc.session), "history-limit")
		if err != nil || history != strconv.Itoa(DefaultHistoryLimit) {
			t.Fatalf("history limit of %s = %q, %v", tc.session, history, err)
		}
	}
	if calls, err := os.ReadFile(sshCalls); err != nil || !strings.Contains(string(calls), "new-session") || !strings.Contains(string(calls), "-P") {
		t.Fatalf("the remote session was not created over ssh with -P: %q, %v", calls, err)
	}

	// A stand-in tmux whose new-session prints NEW_SESSION_OUTPUT and exits
	// NEW_SESSION_EXIT; set-option succeeds.
	stub := filepath.Join(root, "tmux-stub")
	script := "#!/bin/sh\ncase \"$1\" in\n  new-session) printf '%s\\n' \"$NEW_SESSION_OUTPUT\"; exit \"$NEW_SESSION_EXIT\" ;;\n  set-option) exit 0 ;;\nesac\nexit 64\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	stubbed := NewClient("")
	stubbed.Binary = stub
	t.Setenv("NEW_SESSION_OUTPUT", "$3")
	t.Setenv("NEW_SESSION_EXIT", "0")
	if _, err := stubbed.CreateSessionLifetimeContext(t.Context(), "unreadable", root); !errors.Is(err, ErrSessionLifetimeUnreadable) {
		t.Fatalf("created session with an unreadable report = %v, want ErrSessionLifetimeUnreadable", err)
	}
	t.Setenv("NEW_SESSION_EXIT", "1")
	if _, err := stubbed.CreateSessionLifetimeContext(t.Context(), "refused", root); err == nil || errors.Is(err, ErrSessionLifetimeUnreadable) {
		t.Fatalf("failed new-session = %v, want a creation error", err)
	}
}

// bd-7z9gi / S1-F5: the history limit was set on whatever the name resolved
// to after new-session, so when the created session was renamed (or killed)
// right after creation and other work took the name, the replacement was
// configured and the created session was not. It is now set on the session
// new-session reported, by its ID. A passthrough to a private server renames
// the created session and starts a replacement just before the set-option.
func TestCreateSessionLifetimeConfiguresTheSessionItCreated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	realTmux := findInstalledTmuxBinaryPath()
	if realTmux == "" {
		t.Skip("tmux not installed")
	}
	root, err := os.MkdirTemp(tmuxTestTempBase(), "ntm-created-id-")
	if err != nil {
		t.Fatal(err)
	}
	privateTmux := filepath.Join(root, "tmux-private")
	wrapper := "#!/bin/sh\nexec env SHELL=/bin/sh " + ShellQuote(realTmux) + " -S " + ShellQuote(filepath.Join(root, "s")) + " -f /dev/null \"$@\"\n"
	if err := os.WriteFile(privateTmux, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command(privateTmux, "kill-server").Run()
		_ = os.RemoveAll(root)
	})
	const name = "created-by-id"
	q := ShellQuote
	race := filepath.Join(root, "tmux-race")
	raceScript := "#!/bin/sh\n" +
		"case \"$*\" in\n*history-limit*)\n" +
		"  if [ ! -e " + q(filepath.Join(root, "fired")) + " ]; then\n" +
		"    : > " + q(filepath.Join(root, "fired")) + "\n" +
		"    " + q(privateTmux) + " rename-session -t " + q("="+name) + " " + q(name+"-renamed") + " || exit 97\n" +
		"    " + q(privateTmux) + " new-session -d -s " + q(name) + " /bin/sleep 600 || exit 97\n" +
		"  fi ;;\nesac\n" +
		"exec " + q(privateTmux) + " \"$@\"\n"
	if err := os.WriteFile(race, []byte(raceScript), 0o700); err != nil {
		t.Fatal(err)
	}
	client := NewClient("")
	client.Binary = race

	created, err := client.CreateSessionLifetimeContext(t.Context(), name, root)
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if _, err := os.Stat(filepath.Join(root, "fired")); err != nil {
		t.Fatalf("the replacement never ran: %v", err)
	}
	direct := NewClient("")
	direct.Binary = privateTmux
	renamedID, err := direct.RunContext(t.Context(), "display-message", "-p", "-t", SessionPaneTarget(name+"-renamed"), "#{session_id}")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != strings.TrimSpace(renamedID) {
		t.Fatalf("new-session reported %s, but the created session (now %s-renamed) is %s", created.ID, name, renamedID)
	}
	historyOf := func(target string) string {
		t.Helper()
		out, err := direct.RunContext(t.Context(), "show-options", "-v", "-t", target, "history-limit")
		if err != nil {
			t.Fatalf("history limit of %s: %v", target, err)
		}
		return strings.TrimSpace(out)
	}
	if got := historyOf(created.ID); got != strconv.Itoa(DefaultHistoryLimit) {
		t.Fatalf("history limit of the created session %s = %q, want %d", created.ID, got, DefaultHistoryLimit)
	}
	if got := historyOf(SessionOptionTarget(name)); got == strconv.Itoa(DefaultHistoryLimit) {
		t.Fatalf("the replacement now under %q was configured as the created session (history limit %s)", name, got)
	}
}
