//go:build linux

package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

func groupTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func awaitGroupTestFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return data
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process did not publish %s", path)
	return nil
}

func startGroupTestCommand(t *testing.T, dir, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = dir
	configureCommandProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Only the child group allocated by this test is signaled. Normal
		// successful cleanup has already reaped the direct process.
		if cmd.ProcessState == nil {
			_ = cancelCommandProcessGroup(cmd)
			_ = cmd.Wait()
		}
	})
	return cmd
}

func TestCommandCancellationSettlesRedirectedDescendant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	groupTestFile(t, dir, "child.sh", "trap '' TERM\nprintf '%s' \"$$\" > child.pid\n"+waitRelease+"\nprintf orphan > late-effect\n")
	cmd := startGroupTestCommand(t, dir, `trap 'exit 0' TERM
/bin/sh child.sh </dev/null >/dev/null 2>&1 &
wait
`)
	childPID, err := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, "child.pid"))))
	if err != nil {
		t.Fatal(err)
	}
	child, err := os.FindProcess(childPID)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Kill()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcome := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !outcome.Cancelled || !errors.Is(outcome.Err, context.Canceled) {
		t.Fatalf("cancellation outcome: %+v", outcome)
	}
	release()
	// The child can produce its side effect only AFTER cleanup returned.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "late-effect")); err == nil {
			t.Fatal("cancelled command descendant performed work after cleanup returned")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCommandWaitRetainsLeaderUntilBackgroundWorkFinishes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	groupTestFile(t, dir, "child.sh", "printf ready > child.ready\n"+waitRelease+"\nprintf complete\n")
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh child.sh &`)
	cmd.Dir = dir
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	configureCommandProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan commandCleanupResult, 1)
	go func() { done <- waitCommandWithProcessGroupCleanup(ctx, cmd) }()
	defer release()
	awaitGroupTestFile(t, filepath.Join(dir, "child.ready"))
	// The leader must remain waitable while its child is still doing work.
	deadline := time.Now().Add(time.Second)
	pinned := false
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
		if err == nil && strings.Contains(string(data), ") Z ") {
			pinned = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	release()
	result := <-done
	if !pinned {
		t.Error("leader was reaped while a descendant was still running")
	}
	if result.Err != nil || result.Cancelled || output.String() != "complete" {
		t.Fatalf("natural descendant completion: %+v output=%q", result, output.String())
	}
}

func TestCommandCancellationAfterLeaderExitStillOwnsDescendants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	groupTestFile(t, dir, "child.sh", "printf ready > child.ready\n"+waitRelease+"\nprintf orphan > late-effect\n")
	cmd := startGroupTestCommand(t, dir, `/bin/sh child.sh >/dev/null 2>&1 &`)
	awaitGroupTestFile(t, filepath.Join(dir, "child.ready"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan commandCleanupResult, 1)
	go func() { done <- waitCommandWithProcessGroupCleanup(ctx, cmd) }()
	// No cancellation yet: redirected descendants still belong to this run.
	select {
	case result := <-done:
		release()
		t.Fatalf("command surrendered ownership of its live descendant: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	result := <-done
	if !result.Cancelled || !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("cancel after leader exit: %+v", result)
	}
	release()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "late-effect")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled descendant performed work: %v", err)
	}
}

func TestCommandCleanupPreservesExitStatusAndOutput(t *testing.T) {
	t.Parallel()
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf("printf before; (sleep 0.05; printf after) & wait; exit %d", code))
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			configureCommandProcessGroup(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result := waitCommandWithProcessGroupCleanup(ctx, cmd)
			if result.Cancelled || output.String() != "beforeafter" {
				t.Fatalf("changed normal output/status: %+v %q", result, output.String())
			}
			if code == 0 && result.Err != nil {
				t.Fatal(result.Err)
			}
			if code != 0 {
				var exit *exec.ExitError
				if !errors.As(result.Err, &exit) || exit.ExitCode() != code {
					t.Fatalf("lost exit code %d: %v", code, result.Err)
				}
			}
		})
	}
}

func TestCommandCancellationAllowsCooperativeDescendantCleanup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitHold, _ := newShellGate(t, dir, "hold")
	groupTestFile(t, dir, "child.sh", "trap 'printf handled > handled; exit 0' TERM\nprintf ready > child.ready\n"+waitHold+"\n")
	cmd := startGroupTestCommand(t, dir, `trap 'exit 0' TERM; /bin/sh child.sh >/dev/null 2>&1 & wait`)
	awaitGroupTestFile(t, filepath.Join(dir, "child.ready"))
	baseCtx := context.WithValue(context.Background(), commandTimingTestOverrideKey{}, commandTimingOverride{
		pipeDrain:          600 * time.Millisecond,
		settlementRecovery: 1500 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(baseCtx)
	cancel()
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !result.Cancelled || !errors.Is(result.Err, context.Canceled) || result.SignalSent != "SIGTERM,SIGKILL" || !result.Settled {
		t.Fatalf("cooperative cancellation: %+v", result)
	}
	if string(awaitGroupTestFile(t, filepath.Join(dir, "handled"))) != "handled" {
		t.Fatal("descendant was killed before its graceful cleanup")
	}
}

func TestCommandCleanupDoesNotSignalOtherGroups(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	other := startGroupTestCommand(t, dir, "sleep 30")
	cmd := startGroupTestCommand(t, dir, "sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !result.Cancelled {
		t.Fatalf("expected cancellation: %+v", result)
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("cancelled a process from another group: %v", err)
	}
	_ = cancelCommandProcessGroup(other)
	_ = other.Wait()
}

func TestCommandCleanupBoundsEscapedInheritedOutput(t *testing.T) {
	// Keep serial: asserts a tight 1s wall bound combining WaitDelay=100ms with
	// a real Tier-3 /proc census; running under parallel fork load can exceed 1s.
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is required for the escaped-descriptor fixture")
	}
	dir := t.TempDir()
	waitRelease, _ := newShellGate(t, dir, "release")
	waitPidReady, signalPidReady, _ := newShellGateWithSignal(t, dir, "escaped-pid")
	groupTestFile(t, dir, "escaped.sh", "printf '%s' \"$$\" > escaped.pid\n"+signalPidReady+"\n"+waitRelease+"\n")
	cmd := exec.Command("/bin/sh", "-c", `"$1" /bin/sh escaped.sh & `+waitPidReady+`; printf done`, "fixture", setsid)
	cmd.Dir = dir
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	configureCommandProcessGroup(cmd)
	cmd.WaitDelay = 100 * time.Millisecond
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, "escaped.pid"))))
	if err != nil {
		t.Fatal(err)
	}
	escaped, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer escaped.Kill()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !errors.Is(result.Err, exec.ErrWaitDelay) || result.Cancelled || time.Since(start) > time.Second {
		t.Fatalf("escaped descriptor was not bounded: %+v elapsed=%v", result, time.Since(start))
	}
	if output.String() != "done" {
		t.Fatalf("lost leader output: %q", output.String())
	}
}

func TestCommandCleanupRejectsUnstartedAndReapedCommands(t *testing.T) {
	t.Parallel()
	for _, cmd := range []*exec.Cmd{nil, exec.Command("/bin/sh", "-c", "exit 0")} {
		if result := waitCommandWithProcessGroupCleanup(context.Background(), cmd); result.Err == nil {
			t.Fatal("invalid command was accepted")
		}
	}
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	configureCommandProcessGroup(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if result := waitCommandWithProcessGroupCleanup(context.Background(), cmd); result.Err == nil {
		t.Fatal("already reaped command accepted for numeric group signaling")
	}
}

// The shell's exit status does not establish that inherited output descriptors
// have closed. In particular, Cmd.Wait reports ExitError instead of ErrWaitDelay
// when BOTH the command exits nonzero and its pipe-drain deadline expires.
// Exercise the same capped captures used by executeCommand, then allow the
// escaped child to produce a real side effect only AFTER cleanup returns.
func TestCommandCleanupRefusesSettlementWithEscapedOutput(t *testing.T) {
	t.Parallel()
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is required for the escaped-descriptor fixture")
	}
	for _, stream := range []string{"merged", "stderr"} {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("%s/exit_%d", stream, code), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				waitRelease, release := newShellGate(t, dir, "release")
				waitPidReady, signalPidReady, _ := newShellGateWithSignal(t, dir, "escaped-pid")
				childScript := "printf '%s' \"$$\" > escaped.pid\n" + signalPidReady + "\n" + waitRelease + "\nprintf late-effect > effect\n"
				if stream == "stderr" {
					childScript = "exec 1>/dev/null\n" + childScript
				}
				groupTestFile(t, dir, "escaped.sh", childScript)
				cmd := exec.Command("/bin/sh", "-c", `"$1" /bin/sh escaped.sh &`+"\n"+waitPidReady+"\nprintf done\nexit \"$2\"\n", "fixture", setsid, strconv.Itoa(code))
				cmd.Dir = dir
				stdout := newCappedWriter(2)
				cmd.Stdout, cmd.Stderr = stdout, stdout
				if stream == "stderr" {
					cmd.Stderr = newCappedWriter(2)
				}
				configureCommandProcessGroup(cmd)
				cmd.WaitDelay = 80 * time.Millisecond
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					release()
					if cmd.ProcessState == nil {
						_ = cancelCommandProcessGroup(cmd)
						_ = cmd.Wait()
					}
				}()
				pid, err := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, "escaped.pid"))))
				if err != nil {
					t.Fatal(err)
				}
				escaped, err := os.FindProcess(pid)
				if err != nil {
					t.Fatal(err)
				}
				defer escaped.Kill()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				outcome := waitCommandWithProcessGroupCleanup(ctx, cmd)

				release()
				if got := string(awaitGroupTestFile(t, filepath.Join(dir, "effect"))); got != "late-effect" {
					t.Fatalf("escaped child did not perform the post-cleanup effect: %q", got)
				}
				if outcome.Settled {
					t.Errorf("certified replay-safe settlement while escaped child could still act: %+v", outcome)
				}
				if outcome.Err == nil || !strings.Contains(outcome.Err.Error(), "output capture did not reach EOF") {
					t.Errorf("missing capture-uncertainty error: %+v", outcome)
				}
				if outcome.Cancelled || stdout.String() != "do" || stdout.Total() != 4 || !stdout.Truncated() {
					t.Errorf("changed capture/cancellation contract: %+v output=%q total=%d", outcome, stdout.String(), stdout.Total())
				}
				if code != 0 {
					var exit *exec.ExitError
					if !errors.As(outcome.Err, &exit) || exit.ExitCode() != code {
						t.Errorf("lost exit code %d: %v", code, outcome.Err)
					}
				}
			})
		}
	}
}

// A detached child can retain only stdin, with both output captures already at
// EOF. WaitDelay then interrupts the blocked input copy, but a nonzero leader
// exit masks that error. A normal command closing its unused stdin is different:
// the kernel's EPIPE proves there are no remaining readers of that pipe.
func TestCommandCleanupTracksStdinSettlement(t *testing.T) {
	t.Parallel()
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is required for the escaped-input fixture")
	}
	for _, escapedInput := range []bool{false, true} {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprintf("escaped_%t/exit_%d", escapedInput, code), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				script := `printf done; exit "$2"`
				var release func()
				if escapedInput {
					var waitRelease string
					waitRelease, release = newShellGate(t, dir, "release")
					waitPidReady, signalPidReady, _ := newShellGateWithSignal(t, dir, "escaped-pid")
					groupTestFile(t, dir, "escaped.sh", "exec 3<&-\nprintf '%s' \"$$\" > escaped.pid\n"+signalPidReady+"\n"+waitRelease+"\nprintf late-effect > effect\n")
					script = "exec 3<&0\n\"$1\" /bin/sh escaped.sh <&3 >/dev/null 2>&1 &\n" + waitPidReady + "\nprintf done\nexit \"$2\"\n"
				}
				cmd := exec.Command("/bin/sh", "-c", script, "fixture", setsid, strconv.Itoa(code))
				cmd.Dir = dir
				// Exceed the pipe capacity so the detached reader cannot be
				// hidden by a fully delivered, buffered input payload.
				cmd.Stdin = strings.NewReader(strings.Repeat("x", 4<<20))
				capture := newCappedWriter(128)
				cmd.Stdout, cmd.Stderr = capture, capture
				configureCommandProcessGroup(cmd)
				cmd.WaitDelay = 80 * time.Millisecond
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if escapedInput {
						release()
					}
					if cmd.ProcessState == nil {
						_ = cancelCommandProcessGroup(cmd)
						_ = cmd.Wait()
					}
				}()
				if escapedInput {
					pid, err := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, "escaped.pid"))))
					if err != nil {
						t.Fatal(err)
					}
					escaped, err := os.FindProcess(pid)
					if err != nil {
						t.Fatal(err)
					}
					defer escaped.Kill()
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				outcome := waitCommandWithProcessGroupCleanup(ctx, cmd)
				if outcome.Settled == escapedInput {
					t.Errorf("stdin settlement did not distinguish a live escaped reader from closed readers: %+v", outcome)
				}
				if outcome.Cancelled || capture.String() != "done" || !capture.outputCaptureComplete() {
					t.Errorf("changed output or cancellation contract: %+v output=%q EOF=%t", outcome, capture.String(), capture.outputCaptureComplete())
				}
				var exit *exec.ExitError
				if code != 0 && (!errors.As(outcome.Err, &exit) || exit.ExitCode() != code) {
					t.Errorf("lost exit code %d: %v", code, outcome.Err)
				}
				if !escapedInput && code == 0 && outcome.Err != nil {
					t.Errorf("unused input made a successful owned command fail: %v", outcome.Err)
				}
				if escapedInput {
					release()
					if got := string(awaitGroupTestFile(t, filepath.Join(dir, "effect"))); got != "late-effect" {
						t.Fatalf("escaped reader did not perform its post-cleanup effect: %q", got)
					}
				}
			})
		}
	}
}

type commandInputFailureWriter struct{ err error }

func (writer commandInputFailureWriter) Write([]byte) (int, error) { return 0, writer.err }

func TestCommandInputSettlementRequiresCopyOrClosedReaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		source  io.Reader
		dst     io.Writer
		cause   error
		settled bool
	}{
		{name: "delivered", source: strings.NewReader("payload"), dst: io.Discard, settled: true},
		{name: "closed_readers", source: strings.NewReader("payload"), dst: commandInputFailureWriter{syscall.EPIPE}, cause: syscall.EPIPE, settled: true},
		{name: "forced_close", source: strings.NewReader("payload"), dst: commandInputFailureWriter{os.ErrClosed}, cause: os.ErrClosed},
		{name: "source_epipe_is_not_reader_closure", source: iotest.ErrReader(syscall.EPIPE), dst: io.Discard, cause: syscall.EPIPE},
		{name: "short_write", source: strings.NewReader("payload"), dst: commandInputFailureWriter{}, cause: io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := &exec.Cmd{Stdin: tc.source}
			configureCommandProcessGroup(cmd)
			input, ok := cmd.Stdin.(*commandInput)
			if !ok {
				t.Fatal("non-file stdin was not tracked before Start")
			}
			if input.settlementError() == nil {
				t.Fatal("unstarted input copy was treated as settled")
			}
			_, err := io.Copy(tc.dst, cmd.Stdin)
			if !errors.Is(err, tc.cause) {
				t.Fatalf("copy changed its original cause: %v, want %v", err, tc.cause)
			}
			result := commandCleanupResult{Settled: true}
			verifyCommandOutputSettlement(cmd, &result)
			if result.Settled != tc.settled || (result.Err == nil) != tc.settled {
				t.Fatalf("incorrect input settlement: %+v", result)
			}
			if !tc.settled && !errors.Is(result.Err, tc.cause) {
				t.Fatalf("receipt lost its input-copy cause: %v", result.Err)
			}
			configureCommandProcessGroup(cmd)
			if cmd.Stdin != input {
				t.Fatal("reconfiguration replaced input-copy evidence")
			}
		})
	}
	file, err := os.CreateTemp(t.TempDir(), "direct-input")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, source := range []io.Reader{nil, file} {
		cmd := &exec.Cmd{Stdin: source}
		configureCommandProcessGroup(cmd)
		if cmd.Stdin != source {
			t.Fatal("direct stdin acquired an unnecessary copy goroutine")
		}
	}
}

func TestCommandOutputRefusesEscapedStdin(t *testing.T) {
	t.Parallel()
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is required for the escaped-input fixture")
	}
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	waitPidReady, signalPidReady, _ := newShellGateWithSignal(t, dir, "escaped-pid")
	groupTestFile(t, dir, "escaped.sh", "exec 3<&-\nprintf '%s' \"$$\" > escaped.pid\n"+signalPidReady+"\n"+waitRelease+"\nprintf late-effect > effect\n")
	cmd := exec.Command("/bin/sh", "-c", "exec 3<&0\n\"$1\" /bin/sh escaped.sh <&3 >/dev/null 2>&1 &\n"+waitPidReady+"\nprintf chosen\nexit 7\n", "fixture", setsid)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(strings.Repeat("x", 4<<20))
	cmd.WaitDelay = 80 * time.Millisecond
	defer release()
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), commandContainmentTierTestKey{}, ContainmentTierProcPGID), 3*time.Second)
	defer cancel()
	output, err := runCommandOutput(ctx, cmd, 128, 128)
	if output != nil || !errors.Is(err, errCommandOutputUnsettled) || !strings.Contains(err.Error(), "stdin copy did not settle") {
		t.Fatalf("selector accepted incomplete stdin as settlement: output=%q err=%v", output, err)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || ctx.Err() != nil {
		t.Fatalf("selector lost exit/cancellation provenance: %v ctx=%v", err, ctx.Err())
	}
	release()
	if got := string(awaitGroupTestFile(t, filepath.Join(dir, "effect"))); got != "late-effect" {
		t.Fatalf("escaped selector reader did not survive cleanup: %q", got)
	}
}

// WaitNone only confirms the launch synchronously. Its final cleanup must
// still prevent a false workflow success when an escaped child holds a pipe
// open and can perform work after the executor returns.
func TestWaitNoneUnsettledCleanupReachesWorkflowOutcome(t *testing.T) {
	t.Parallel()
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is required for the escaped-descriptor fixture")
	}
	quotedSetsid := "'" + strings.ReplaceAll(setsid, "'", "'\\''") + "'"
	for _, mode := range []string{"run", "resume", "primary_failure", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			waitRelease, release := newShellGate(t, dir, "release")
			waitAlphaPID, signalAlphaPID, _ := newShellGateWithSignal(t, dir, "alpha.pid.ready")
			waitZetaPID, signalZetaPID, _ := newShellGateWithSignal(t, dir, "zeta.pid.ready")
			cfg := DefaultExecutorConfig("wait-none-unsettled")
			cfg.ProjectDir, cfg.RunID = dir, "wait-none-unsettled-"+mode
			e := NewExecutor(cfg)
			groupTestFile(t, dir, "escaped.sh", "printf '%s' \"$$\" > \"$1.pid\"\nif [ \"$1\" = alpha ]; then "+signalAlphaPID+"; else "+signalZetaPID+"; fi\n"+waitRelease+"\nprintf late-effect > \"$1.effect\"\n")
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: "wait-none-unsettled", Settings: DefaultWorkflowSettings(),
			}
			// Two workers exercise aggregation without allowing completion
			// order to replace an earlier sidecar failure.
			waitPID := map[string]string{"alpha": waitAlphaPID, "zeta": waitZetaPID}
			for _, id := range []string{"zeta", "alpha"} {
				workflow.Steps = append(workflow.Steps, Step{
					ID: id, Wait: WaitNone,
					Command: fmt.Sprintf(`printf 'once\n' >> %s.launches
if [ -f repair ]; then exit 0; fi
%s /bin/sh escaped.sh %s &
%s
printf started
`, id, quotedSetsid, id, waitPID[id]),
				})
			}
			finish := waitAlphaPID + "\n" + waitZetaPID + "\nprintf ready > pipeline.ready\n"
			if mode == "cancelled" {
				finish += "sleep 30"
			} else if mode == "primary_failure" {
				finish += "exit 7"
			} else {
				finish += "printf finished"
			}
			workflow.Steps = append(workflow.Steps, Step{ID: "finish", Command: finish, DependsOn: []string{"alpha", "zeta"}})

			baseCtx := context.WithValue(context.Background(), commandContainmentTierTestKey{}, ContainmentTierProcPGID)
			baseCtx = context.WithValue(baseCtx, commandTimingTestOverrideKey{}, commandTimingOverride{
				settlementRecovery: 1500 * time.Millisecond,
			})
			ctx, cancel := context.WithTimeout(baseCtx, 20*time.Second)
			events := make(chan ProgressEvent, 100)
			type outcome struct {
				state *ExecutionState
				err   error
			}
			done := make(chan outcome, 1)
			var escaped []*os.Process
			t.Cleanup(func() {
				cancel()
				release()
				for _, child := range escaped {
					_ = child.Kill()
					_ = child.Release()
				}
				select {
				case <-done:
				case <-time.After(8 * time.Second):
					t.Error("workflow did not join background cleanup")
				}
			})
			go func() {
				var state *ExecutionState
				var runErr error
				if mode == "resume" {
					prior := &ExecutionState{
						RunID: cfg.RunID, WorkflowID: workflow.Name, Session: cfg.Session,
						Status: StatusFailed, StartedAt: time.Now().Add(-time.Minute), UpdatedAt: time.Now().Add(-time.Minute),
					}
					state, runErr = e.Resume(ctx, workflow, prior, events)
				} else {
					state, runErr = e.Run(ctx, workflow, nil, events)
				}
				done <- outcome{state, runErr}
				close(done)
			}()
			awaitGroupTestFile(t, filepath.Join(dir, "pipeline.ready"))
			for _, id := range []string{"alpha", "zeta"} {
				pid, parseErr := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, id+".pid"))))
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				child, findErr := os.FindProcess(pid)
				if findErr != nil {
					t.Fatal(findErr)
				}
				escaped = append(escaped, child)
			}
			if mode == "cancelled" {
				cancel()
			}
			var result outcome
			select {
			case result = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("unsettled background cleanup did not return within its bound")
			}
			wantStatus := StatusFailed
			if mode == "cancelled" {
				wantStatus = StatusCancelled
				if !errors.Is(result.err, context.Canceled) {
					t.Fatalf("cleanup failure masked caller cancellation: %v", result.err)
				}
			}
			if result.state == nil || result.state.Status != wantStatus || result.err == nil {
				t.Fatalf("unsettled background command reported the wrong outcome: %+v %v", result.state, result.err)
			}
			message := result.err.Error()
			alpha, zeta := strings.Index(message, `background command "alpha"`), strings.Index(message, `background command "zeta"`)
			if alpha < 0 || zeta < alpha || !strings.Contains(message, "output capture did not reach EOF") || !strings.Contains(message, "unresolved launch") {
				t.Fatalf("background cleanup causes were lost or reordered: %v", result.err)
			}
			if mode == "primary_failure" && !strings.Contains(message, "exit_code=7") {
				t.Fatalf("cleanup failure masked the main step failure: %v", result.err)
			}
			assertNoCompletionEvent(t, events)
			saved, loadErr := LoadState(dir, cfg.RunID)
			if loadErr != nil || saved.Status != wantStatus {
				t.Fatalf("terminal outcome was not persisted: %+v %v", saved, loadErr)
			}
			for _, id := range []string{"alpha", "zeta"} {
				receipt, ok := saved.CommandExecutions[id]
				if !ok || receipt.Status != commandExecutionUnresolved || !receipt.Background || !receipt.SettledAt.IsZero() || receipt.Result.Error == nil {
					t.Fatalf("unsettled %s receipt was replaced with replay permission: %+v", id, receipt)
				}
			}
			persistedCause := false
			for _, diagnostic := range saved.Errors {
				if diagnostic.Fatal && strings.Contains(diagnostic.Message, "background command") && strings.Contains(diagnostic.Message, "unresolved launch") {
					persistedCause = true
				}
			}
			if !persistedCause {
				t.Fatalf("public status lost the background cleanup cause: %+v", saved.Errors)
			}
			if _, resumeErr := NewExecutor(cfg).Resume(baseCtx, workflow, saved, nil); resumeErr == nil || !strings.Contains(resumeErr.Error(), "unresolved launch") {
				t.Fatalf("ordinary resume replayed uncertain background work: %v", resumeErr)
			}
			for _, id := range []string{"alpha", "zeta"} {
				if got := string(awaitGroupTestFile(t, filepath.Join(dir, id+".launches"))); got != "once\n" {
					t.Fatalf("rejected resume repeated %s: %q", id, got)
				}
			}
			// The original children really can act after the failed workflow
			// returns; no error or receipt may claim that they were stopped.
			release()
			for _, id := range []string{"alpha", "zeta"} {
				if got := string(awaitGroupTestFile(t, filepath.Join(dir, id+".effect"))); got != "late-effect" {
					t.Fatalf("escaped %s child did not perform its post-return effect: %q", id, got)
				}
			}
			if mode == "run" {
				e.config.RunID += "-reused"
				clean := &Workflow{SchemaVersion: SchemaVersion, Name: "clean", Steps: []Step{{ID: "work", Command: "printf recovered"}}}
				next, nextErr := e.Run(baseCtx, clean, nil, nil)
				if nextErr != nil || next.Status != StatusCompleted {
					t.Fatalf("new Run inherited the prior background failure: %+v %v", next, nextErr)
				}
			} else if mode == "resume" {
				groupTestFile(t, dir, "repair", "do not start another escaped child")
				e.config.ResumeOptions = ResumeOptions{Mode: ResumeModeRestartFailed}
				next, nextErr := e.Resume(baseCtx, workflow, saved, nil)
				if nextErr != nil || next.Status != StatusCompleted {
					t.Fatalf("explicit repaired Resume inherited the prior background failure: %+v %v", next, nextErr)
				}
			}
		})
	}
}

func TestCommandCleanupSettlesCompleteCappedOutput(t *testing.T) {
	t.Parallel()
	for _, code := range []int{0, 7} {
		for _, merged := range []bool{false, true} {
			for _, limit := range []int64{0, 3} {
				t.Run(fmt.Sprintf("exit_%d/merged_%t/cap_%d", code, merged, limit), func(t *testing.T) {
					t.Parallel()
					stdout, stderr := newCappedWriter(limit), newCappedWriter(limit)
					cmd := exec.Command("/bin/sh", "-c", `printf stdout; printf stderr >&2; exit "$1"`, "fixture", strconv.Itoa(code))
					cmd.Stdout, cmd.Stderr = stdout, stderr
					if merged {
						stderr = stdout
						cmd.Stderr = stderr
					}
					configureCommandProcessGroup(cmd)
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					outcome := waitCommandWithProcessGroupCleanup(ctx, cmd)
					if !outcome.Settled || outcome.Cancelled {
						t.Fatalf("complete captures must settle, even after truncation or exit failure: %+v", outcome)
					}
					if !stdout.outputCaptureComplete() || !stderr.outputCaptureComplete() {
						t.Fatal("Cmd.Wait did not leave complete EOF evidence")
					}
					wantTotal := int64(6)
					if merged {
						wantTotal = 12
					}
					if stdout.Total() != wantTotal || stderr.Truncated() != (limit > 0) {
						t.Fatalf("capture counts changed: stdout=%d stderr truncated=%t", stdout.Total(), stderr.Truncated())
					}
					if code == 0 && outcome.Err != nil {
						t.Fatal(outcome.Err)
					}
					if code != 0 {
						var exit *exec.ExitError
						if !errors.As(outcome.Err, &exit) || exit.ExitCode() != code {
							t.Fatalf("lost command exit: %v", outcome.Err)
						}
					}
				})
			}
		}
	}
}

func TestCappedCaptureRetainsIncompleteReadEvidence(t *testing.T) {
	t.Parallel()
	writer := newCappedWriter(3)
	reader, pipe := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		_, err := writer.ReadFrom(reader)
		finished <- err
	}()
	if _, err := pipe.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	if writer.outputCaptureComplete() {
		t.Fatal("reaching the cap must not settle a still-open stream")
	}
	if err := pipe.CloseWithError(io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("lost read failure: %v", err)
	}
	if _, err := writer.ReadFrom(strings.NewReader("later")); err != nil {
		t.Fatal(err)
	}
	if writer.outputCaptureComplete() || writer.String() != "par" || writer.Total() != 12 {
		t.Fatalf("later EOF erased failure or changed accounting: complete=%t output=%q total=%d", writer.outputCaptureComplete(), writer.String(), writer.Total())
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCommandGroupInspectionRejectsMissingLeader(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	configureCommandProcessGroup(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if alive, err := commandGroupHasLiveMembers(cmd.Process.Pid); err == nil {
		t.Fatalf("missing pinned leader was accepted as group evidence: alive=%t", alive)
	}
	for _, pgid := range []int{-1, 0} {
		if _, err := commandGroupHasLiveMembers(pgid); err == nil {
			t.Errorf("invalid group ID %d accepted as settlement evidence", pgid)
		}
	}
}

func TestCommandGroupInspectionRejectsForeignGroupLeader(t *testing.T) {
	t.Parallel()
	// This child inherits the test's group; its PID is not a group we own.
	// Killing the child by its own handle is safe. Never signal its group.
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if alive, err := commandGroupHasLiveMembers(cmd.Process.Pid); err == nil {
		t.Fatalf("foreign process-group membership accepted: alive=%t", alive)
	}
}

func TestCommandGroupInspectionRetainsZombieLeaderEvidence(t *testing.T) {
	t.Parallel()
	cmd := startGroupTestCommand(t, t.TempDir(), "exit 0")
	// Observe without reaping, exactly as the production waiter does.
	if err := observeCommandExit(cmd.Process.Pid, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := waitCommandGroupQuiescent(ctx, cmd.Process.Pid); err != nil {
		t.Fatalf("unreaped zombie leader should establish a guarded quiet owned group: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := commandGroupHasLiveMembers(cmd.Process.Pid); err == nil {
		t.Fatal("reaped leader must no longer establish group ownership")
	}
}

func TestParseCommandGroupStatRequiresCompleteIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		input string
		group int
		state string
		valid bool
	}{
		{"running", "42 (worker) R 1 42 0 0 0", 42, "R", true},
		{"zombie", "42 (worker) Z 1 42 0", 42, "Z", true},
		{"dead", "42 (worker) X 1 42 0", 42, "X", true},
		{"released task with stale zombie state", "42 (sleep) Z 0 -1 -1 0 -1 4227084 481 0 1 0", -1, "Z", true},
		{"released task with stale running state", "42 (sleep) R 0 -1 -1 0 -1 4227084 475 0 0 0", -1, "R", true},
		{"released task with stale sleeping state", "42 (sleep) S 0 -1 -1 0 -1 4227084 475 0 1 0", -1, "S", true},
		{"released task in dead state", "42 (sleep) X 0 -1 -1 0 -1 4227084 475 0 0 0", -1, "X", true},
		{"zombie with exiting flag clear", "42 (sleep) Z 0 -1 -1 0 -1 4227080 481 0 1 0", 0, "", false},
		{"running with exiting flag clear", "42 (sleep) R 0 -1 -1 0 -1 4227080 475 0 0 0", 0, "", false},
		{"sleeping with exiting flag clear", "42 (sleep) S 0 -1 -1 0 -1 4227080 475 0 1 0", 0, "", false},
		{"dead with exiting flag clear", "42 (sleep) X 0 -1 -1 0 -1 4227080 475 0 0 0", 0, "", false},
		{"released task with a parent", "42 (sleep) R 1 -1 -1 0 -1 4227084 475", 0, "", false},
		{"released task with a session", "42 (sleep) R 0 -1 7 0 -1 4227084 475", 0, "", false},
		{"too short to carry flags", "42 (sleep) Z 0 -1 -1 0 -1", 0, "", false},
		{"cut off at flags", "42 (sleep) Z 0 -1 -1 0 -1 4227084", 0, "", false},
		{"flags not a number", "42 (sleep) R 0 -1 -1 0 -1 none 475", 0, "", false},
		{"flags negative", "42 (sleep) R 0 -1 -1 0 -1 -4 475", 0, "", false},
		{"group -1 while still running", "42 (worker) R 0 -1 -1 0", 0, "", false},
		{"group -1 while sleeping", "42 (worker) S 0 -1 -1 0", 0, "", false},
		{"group below -1 even when dead", "42 (worker) X 0 -2 -1 0 -1 4227084 475", 0, "", false},
		{"comm parentheses and newline", "42 (name )\n(inner)) S 1 42 0", 42, "S", true},
		{"unknown remains nonterminal", "42 (worker) ? 1 42 0", 42, "?", true},
		{"foreign group", "42 (worker) R 1 80 0", 80, "R", true},
		{"empty", "", 0, "", false},
		{"wrong pid", "43 (worker) Z 1 42 0", 0, "", false},
		{"missing pid", "(worker) Z 1 42", 0, "", false},
		{"missing comm", "42 Z 1 42", 0, "", false},
		{"missing state", "42 (worker) 1 42", 0, "", false},
		{"truncated group", "42 (worker) Z 1", 0, "", false},
		{"malformed state", "42 (worker) ZZ 1 42", 0, "", false},
		{"malformed parent", "42 (worker) Z none 42", 0, "", false},
		{"negative parent", "42 (worker) Z -1 42", 0, "", false},
		{"malformed group", "42 (worker) Z 1 none", 0, "", false},
		{"negative group", "42 (worker) Z 1 -1", 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			group, state, err := parseCommandGroupStat([]byte(tc.input), 42)
			if (err == nil) != tc.valid || group != tc.group || state != tc.state {
				t.Fatalf("got group=%d state=%q err=%v, want group=%d state=%q valid=%t", group, state, err, tc.group, tc.state, tc.valid)
			}
		})
	}
}

func TestCommandCleanupSettlesEmptyCapturedStreams(t *testing.T) {
	t.Parallel()
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code))
			stdout, stderr := newCappedWriter(3), newCappedWriter(3)
			cmd.Stdout, cmd.Stderr = stdout, stderr
			configureCommandProcessGroup(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := waitCommandWithProcessGroupCleanup(ctx, cmd)
			if !result.Settled || result.Cancelled || !stdout.outputCaptureComplete() || !stderr.outputCaptureComplete() {
				t.Fatalf("empty captures did not settle: %+v", result)
			}
		})
	}
}

func TestCommandGroupObservationRetriesAndPreservesFailure(t *testing.T) {
	t.Parallel()
	fault := errors.New("injected process census failure")
	for _, tc := range []struct {
		name      string
		recover   bool
		live      bool
		wantError bool
	}{
		{name: "transient then quiet", recover: true},
		{name: "transient then live until deadline", recover: true, live: true},
		{name: "unresolved at deadline", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			ctx, cancel := context.WithTimeout(context.Background(), 12*commandGroupPollInterval)
			defer cancel()
			ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(int) (bool, error) {
				calls++
				if calls <= 2 || !tc.recover {
					return false, fault
				}
				return tc.live, nil
			})
			err := waitCommandGroupQuiescent(ctx, 42)
			if calls < 3 || errors.Is(err, fault) != tc.wantError {
				t.Fatalf("calls=%d err=%v, want retained observation failure=%t", calls, err, tc.wantError)
			}
			if tc.live || !tc.recover {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lost observation deadline: %v", err)
				}
			} else if err != nil {
				t.Fatalf("recovered observation poisoned a complete census: %v", err)
			}
		})
	}
}

func TestCommandObservationFailureKeepsHealthyChildAndOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	groupTestFile(t, dir, "child.sh", "printf ready > child.ready\n"+waitRelease+"\nprintf child-finished\n")
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh child.sh &`)
	cmd.Dir = dir
	capture := newCappedWriter(128)
	cmd.Stdout, cmd.Stderr = capture, capture
	configureCommandProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	observed := make(chan struct{}, 1)
	calls := 0
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		calls++
		if calls <= 4 {
			select {
			case observed <- struct{}{}:
			default:
			}
			return false, errors.New("injected unrelated process read failure")
		}
		return commandGroupHasLiveMembersContext(obsCtx, pgid)
	})
	done := make(chan commandCleanupResult, 1)
	go func() { done <- waitCommandWithProcessGroupCleanup(ctx, cmd) }()
	t.Cleanup(func() {
		release()
		cancel()
	})
	awaitGroupTestFile(t, filepath.Join(dir, "child.ready"))
	select {
	case <-observed:
	case <-ctx.Done():
		t.Fatal("waiter never observed its exited leader's group")
	}
	if err := observeCommandExit(cmd.Process.Pid, syscall.WNOHANG); err != nil {
		t.Errorf("observation failure released the leader identity: %v", err)
	}
	release()
	select {
	case result := <-done:
		if result.Err != nil || result.Cancelled || !result.Settled || capture.String() != "child-finished" || !capture.outputCaptureComplete() || calls < 5 {
			t.Fatalf("healthy work harmed by census failure: %+v output=%q calls=%d", result, capture.String(), calls)
		}
	case <-ctx.Done():
		t.Fatal("healthy child did not finish after observation recovered")
	}
}

func TestCommandGroupCleanupRequiresActualCancellation(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{syscall.EACCES, context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			input, release, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = input.Close(); _ = release.Close() })
			cmd := exec.Command("/bin/sh", "-c", `trap 'printf terminated; exit 1' TERM
printf ready > ready
read finish
printf completed
printf effect > effect
`)
			capture := newCappedWriter(128)
			cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, input, capture, capture
			configureCommandProcessGroup(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			awaitGroupTestFile(t, filepath.Join(dir, "ready"))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			fault := fmt.Errorf("unrelated process observation failed: %w", cause)
			// Exercise the cancellation boundary itself. A future observer
			// that returns an error before the caller cancels must be unable
			// to turn that error (even context.Canceled) into a group signal.
			result := cleanupCancelledCommandGroup(ctx, cmd, fault)
			if result.Cancelled || result.Settled || result.SignalSent != "" || !errors.Is(result.Err, cause) {
				t.Fatalf("observation error authorized cancellation: %+v", result)
			}
			if ctx.Err() != nil || cmd.WaitDelay != 0 || capture.outputCaptureComplete() {
				t.Fatalf("healthy command lost its execution window or output pipe: ctx=%v wait_delay=%v complete=%t",
					ctx.Err(), cmd.WaitDelay, capture.outputCaptureComplete())
			}
			if err := observeCommandExit(cmd.Process.Pid, syscall.WNOHANG); err != errCommandLeaderRunning {
				t.Fatalf("observation error stopped healthy leader: %v", err)
			}
			if _, err := release.WriteString("finish\n"); err != nil {
				t.Fatal(err)
			}
			result = waitCommandWithProcessGroupCleanup(ctx, cmd)
			if result.Err != nil || result.Cancelled || !result.Settled || result.SignalSent != "" ||
				capture.String() != "completed" || !capture.outputCaptureComplete() {
				t.Fatalf("refused cleanup disrupted natural completion: %+v output=%q", result, capture.String())
			}
			if data, err := os.ReadFile(filepath.Join(dir, "effect")); err != nil || string(data) != "effect" {
				t.Fatalf("healthy command could not finish its work: %q %v", data, err)
			}
		})
	}
}

func TestCommandObservationFailureDoesNotShortenGraceOrStrandSettlement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	waitRelease, release := newShellGate(t, dir, "release")
	groupTestFile(t, dir, "child.sh", "trap '' TERM\nprintf '%s' \"$$\" > child.pid\n"+waitRelease+"\nprintf orphan > late-effect\n")
	cmd := startGroupTestCommand(t, dir, `trap 'exit 0' TERM; /bin/sh child.sh >/dev/null 2>&1 & wait`)
	childPID, err := strconv.Atoi(string(awaitGroupTestFile(t, filepath.Join(dir, "child.pid"))))
	if err != nil {
		t.Fatal(err)
	}
	child, err := os.FindProcess(childPID)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Kill()
	fault := errors.New("injected grace observation failure")
	quietCalls := 0
	const (
		pipeDrain          = 600 * time.Millisecond
		settlementRecovery = 1500 * time.Millisecond
	)
	baseCtx := context.WithValue(context.Background(), commandTimingTestOverrideKey{}, commandTimingOverride{
		cancelGrace:        commandCancelGracePeriod,
		pipeDrain:          pipeDrain,
		settlementRecovery: settlementRecovery,
	})
	ctx, cancel := context.WithCancel(baseCtx)
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		alive, err := commandGroupHasLiveMembersContext(obsCtx, pgid)
		if err != nil {
			return false, err
		}
		if alive {
			return false, fault
		}
		quietCalls++
		if quietCalls <= 2 {
			return false, errors.New("injected post-kill observation failure")
		}
		return false, nil
	})
	cancel()
	started := time.Now()
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	elapsed := time.Since(started)
	if elapsed < commandCancelGracePeriod || elapsed > commandCancelGracePeriod+3*pipeDrain+settlementRecovery {
		t.Errorf("observation failure changed cleanup budget: elapsed=%v result=%+v", elapsed, result)
	}
	if !result.Cancelled || !result.Settled || !errors.Is(result.Err, context.Canceled) || !errors.Is(result.Err, fault) ||
		!strings.Contains(result.Err.Error(), "SIGTERM grace period") || result.SignalSent != "SIGTERM,SIGKILL" || quietCalls < 3 {
		t.Fatalf("cancellation lost grace failure or final settlement: %+v quiet_calls=%d", result, quietCalls)
	}
	release()
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "late-effect")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled child survived cleanup: %v", err)
	}
}

func TestCommandCancellationRacingFailedGroupObservation(t *testing.T) {
	dir := t.TempDir()
	cmd := startGroupTestCommand(t, dir, `sleep 30 >/dev/null 2>&1 &`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	calls := 0
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		calls++
		if calls == 1 {
			cancel()
			return false, errors.New("census failed while cancellation arrived")
		}
		return commandGroupHasLiveMembersContext(obsCtx, pgid)
	})
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !result.Cancelled || !result.Settled || !errors.Is(result.Err, context.Canceled) || calls < 2 {
		t.Fatalf("cancellation during census lost group ownership: %+v calls=%d", result, calls)
	}
}

func TestCommandCancellationRacingQuietGroupObservation(t *testing.T) {
	cmd := startGroupTestCommand(t, t.TempDir(), "exit 0")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	quietObserved := false
	calls := 0
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		calls++
		alive, err := commandGroupHasLiveMembersContext(obsCtx, pgid)
		if err == nil && !alive && !quietObserved {
			// Cancellation arrives after a real complete census but before
			// its successful result reaches the owner's lifecycle decision.
			quietObserved = true
			cancel()
		}
		return alive, err
	})
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !quietObserved || !result.Cancelled || !result.Settled || !errors.Is(result.Err, context.Canceled) ||
		result.SignalSent != "SIGTERM,SIGKILL" || calls < 3 {
		t.Fatalf("successful census masked concurrent cancellation: %+v calls=%d quiet=%t", result, calls, quietObserved)
	}
}

func TestCommandNaturalSettlementDoesNotReobserveProvenQuietGroup(t *testing.T) {
	t.Parallel()
	cmd := startGroupTestCommand(t, t.TempDir(), "exit 0")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	quietSeen := false
	lateCalls := 0
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		if quietSeen {
			lateCalls++
			return false, errors.New("later unrelated churn invalidated a redundant census")
		}
		alive, err := commandGroupHasLiveMembersContext(obsCtx, pgid)
		quietSeen = err == nil && !alive
		return alive, err
	})
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !quietSeen || lateCalls != 0 || !result.Settled || result.Cancelled || result.Err != nil || cmd.ProcessState == nil {
		t.Fatalf("certified quiet command was stranded by a redundant census: %+v quiet=%t late_calls=%d", result, quietSeen, lateCalls)
	}
}

func TestCommandGroupForkHandoffCannotKillHealthyGrandchild(t *testing.T) {
	// Intentionally runs startPipelineReceiptChurn (host-wide fork churn), so
	// keep serial to avoid starving concurrent Tier-3 procfs birth-race scans.
	dir := t.TempDir()
	groupTestFile(t, dir, "forker.sh", `printf '%s' "$$" > forker.pid
read proceed <&3
/bin/sh worker.sh &
`)
	groupTestFile(t, dir, "worker.sh", `printf '%s' "$$" > worker.pid
read proceed <&4
printf healthy > effect
printf child
`)
	forkInput, forkRelease, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkInput.Close(); _ = forkRelease.Close() })
	workInput, workRelease, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workInput.Close(); _ = workRelease.Close() })
	cmd := exec.Command("/bin/sh", "-c", "printf leader-; /bin/sh forker.sh &")
	cmd.Dir, cmd.ExtraFiles = dir, []*os.File{forkInput, workInput}
	capture := newCappedWriter(64)
	cmd.Stdout, cmd.Stderr = capture, capture
	configureCommandProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The waiter becomes the sole reaper. Cleanup can release or stop the
	// test-owned handles, but must not start a second Wait after that handoff.
	waiterStarted := false
	var forker, worker *os.Process
	t.Cleanup(func() {
		_ = forkRelease.Close()
		_ = workRelease.Close()
		for _, process := range []*os.Process{forker, worker, cmd.Process} {
			if process != nil {
				_ = process.Kill()
				if process != cmd.Process {
					_ = process.Release()
				}
			}
		}
		if !waiterStarted {
			_ = cmd.Wait()
		}
	})
	forkerPID := waitForPIDFile(t, filepath.Join(dir, "forker.pid"))
	forker, err = os.FindProcess(forkerPID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first := true
	var handoffErr error
	workerObservedLive := false
	var churn atomic.Int32
	// Start fallible test helpers before transferring exclusive reaping to
	// the waiter. Once inside its observer, return errors instead of FailNow.
	startPipelineReceiptChurn(t, &churn)
	ctx = context.WithValue(ctx, commandGroupObservationTestHookKey{}, func(obsCtx context.Context, pgid int) (bool, error) {
		if !first {
			alive, err := commandGroupHasLiveMembersContext(obsCtx, pgid)
			if err == nil && alive && !workerObservedLive && churn.Load() > 1 {
				workerObservedLive = true
				if _, err := workRelease.WriteString("finish\n"); err != nil {
					return false, err
				}
			}
			return alive, err
		}
		first = false
		alive, err := inspectCommandGroup(pgid, commandGroupInspector{
			getpgid:  syscall.Getpgid,
			readFile: os.ReadFile,
			readDir: func(path string) ([]os.DirEntry, error) {
				entries, err := os.ReadDir(path)
				if err != nil {
					return nil, err
				}
				listed := false
				for _, entry := range entries {
					listed = listed || entry.Name() == strconv.Itoa(forkerPID)
				}
				if !listed {
					return nil, errors.New("gated forker was missing from the real directory snapshot")
				}
				// Every PID and stat record is real. Only scheduling is
				// controlled: fork AFTER enumeration, then retire the forker
				// BEFORE the observer can read its old directory entry.
				if _, err := forkRelease.WriteString("fork\n"); err != nil {
					return nil, err
				}
				workerPID := 0
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					data, readErr := os.ReadFile(filepath.Join(dir, "worker.pid"))
					if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
						return nil, readErr
					}
					if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pid > 1 {
						workerPID = pid
						break
					}
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					time.Sleep(time.Millisecond)
				}
				if workerPID == 0 {
					return nil, errors.New("new worker did not publish its PID before observation deadline")
				}
				worker, err = os.FindProcess(workerPID)
				if err != nil {
					return nil, err
				}
				for _, entry := range entries {
					if entry.Name() == strconv.Itoa(workerPID) {
						return nil, errors.New("new worker unexpectedly appeared in the earlier snapshot")
					}
				}
				deadline = time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					data, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", forkerPID))
					if errors.Is(readErr, os.ErrNotExist) {
						return entries, nil
					}
					if readErr != nil {
						return nil, readErr
					}
					_, state, parseErr := parseCommandGroupStat(data, forkerPID)
					if parseErr != nil {
						return nil, parseErr
					}
					if state == "Z" || state == "X" {
						return entries, nil
					}
					time.Sleep(time.Millisecond)
				}
				return nil, errors.New("forker did not exit before its census row was inspected")
			},
		})
		handoffErr = err
		return alive, err
	})
	waiterStarted = true
	result := waitCommandWithProcessGroupCleanup(ctx, cmd)
	if !errors.Is(handoffErr, errCommandGroupBirthRace) {
		t.Fatalf("real fork/exit handoff was accepted as quiet evidence: %v", handoffErr)
	}
	if !workerObservedLive || churn.Load() < 2 || result.Err != nil || result.Cancelled || result.SignalSent != "" || !result.Settled {
		t.Fatalf("normal completion killed or abandoned the hidden grandchild: %+v observed_live=%t churn=%d", result, workerObservedLive, churn.Load())
	}
	if data, err := os.ReadFile(filepath.Join(dir, "effect")); err != nil || string(data) != "healthy" {
		t.Fatalf("healthy grandchild did not finish its side effect: %q %v", data, err)
	}
	if capture.String() != "leader-child" || !capture.outputCaptureComplete() {
		t.Fatalf("natural descendant completion lost captured-stream EOF: output=%q complete=%t", capture.String(), capture.outputCaptureComplete())
	}
}
