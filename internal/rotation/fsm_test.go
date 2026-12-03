package rotation

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestLifecycleFSMValidTransitionsAndOwnerFencing(t *testing.T) {
	t.Parallel()
	coord := NewLifecycleCoordinator()

	// Happy path: idle -> draining -> handing_off -> verifying -> active -> idle
	lease, err := coord.Acquire("%10", "context-rotator", "op-1", "context_rotation")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !coord.IsActive("%10") {
		t.Fatal("expected pane %10 to be active after Acquire")
	}

	// Competing owner (e.g. CAAM failover) must be fenced out cleanly.
	if _, err := coord.Acquire("%10", "caam-failover", "op-2", "caam_failover"); !errors.Is(err, ErrLifecycleLeaseHeld) {
		t.Fatalf("competing Acquire err = %v, want ErrLifecycleLeaseHeld", err)
	}

	// Same owner + same opID re-acquire is idempotent.
	sameLease, err := coord.Acquire("%10", "context-rotator", "op-1", "context_rotation")
	if err != nil || sameLease.Token != lease.Token {
		t.Fatalf("idempotent Acquire = (%+v, %v), want token %d", sameLease, err, lease.Token)
	}

	// Disallowed jump (draining -> active) fails closed.
	if err := coord.Transition(lease, StateActive, "skip"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("invalid transition err = %v, want ErrInvalidTransition", err)
	}

	if err := coord.Transition(lease, StateHandingOff, "handoff_started"); err != nil {
		t.Fatalf("Transition(handing_off): %v", err)
	}
	// Idempotent same-state transition succeeds.
	if err := coord.Transition(lease, StateHandingOff, "handoff_retry"); err != nil {
		t.Fatalf("idempotent Transition(handing_off): %v", err)
	}
	// Cannot abort once past draining into handing_off (must fail_recoverable).
	if err := coord.Abort(lease, "too_late"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Abort from handing_off err = %v, want ErrInvalidTransition", err)
	}
	if err := coord.Transition(lease, StateVerifying, "verify_started"); err != nil {
		t.Fatalf("Transition(verifying): %v", err)
	}
	if err := coord.Complete(lease, "verified"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if coord.IsActive("%10") {
		t.Fatal("pane %10 still active after Complete")
	}
	snap, ok := coord.Snapshot("%10")
	if !ok || snap.State != StateIdle {
		t.Fatalf("final Snapshot = (%+v, %v), want StateIdle", snap, ok)
	}
}

func TestLifecycleFSMCrashRecoveryAndStaleTokenFencing(t *testing.T) {
	t.Parallel()
	coord := NewLifecycleCoordinator()

	// Crash during handing_off -> failed_recoverable retains unambiguous recovery state.
	lease1, err := coord.Acquire("%20", "caam-failover", "op-crash-1", "caam_failover")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := coord.Transition(lease1, StateHandingOff, "activate_account"); err != nil {
		t.Fatalf("Transition(handing_off): %v", err)
	}
	if err := coord.FailRecoverable(lease1, "account_activated_unverified", "restart timeout", "inspect pane %20 and retry failover"); err != nil {
		t.Fatalf("FailRecoverable: %v", err)
	}

	snap, ok := coord.Snapshot("%20")
	if !ok || snap.State != StateFailedRecoverable || snap.FailedFrom != StateHandingOff || snap.LastCheckpoint != "account_activated_unverified" {
		t.Fatalf("unexpected failed_recoverable snapshot: %+v", snap)
	}

	// Retry/takeover from failed_recoverable succeeds with a new fenced token.
	lease2, err := coord.Acquire("%20", "caam-failover", "op-retry-2", "caam_failover")
	if err != nil {
		t.Fatalf("retry Acquire from failed_recoverable: %v", err)
	}
	if lease2.Token == lease1.Token {
		t.Fatalf("retry reused stale token %d", lease2.Token)
	}

	// Old crashed owner token is permanently fenced out!
	if err := coord.Transition(lease1, StateVerifying, "zombie_continue"); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("stale lease Transition err = %v, want ErrLeaseFenced", err)
	}

	if err := coord.Abort(lease2, "operator_cancelled"); err != nil {
		t.Fatalf("Abort from draining: %v", err)
	}
	if coord.IsActive("%20") {
		t.Fatal("expected pane %20 idle after Abort")
	}
}

func TestLifecycleFSMConcurrentAcquireSingleOwnerInvariant(t *testing.T) {
	t.Parallel()
	coord := NewLifecycleCoordinator()

	const contenders = 16
	var wg sync.WaitGroup
	winners := make(chan *LifecycleLease, contenders)

	for i := 0; i < contenders; i++ {
		id := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := coord.Acquire("%99", "worker", string(rune('A'+id)), "context_rotation")
			if err == nil {
				winners <- lease
			}
		}()
	}
	wg.Wait()
	close(winners)

	count := 0
	for range winners {
		count++
	}
	if count != 1 {
		t.Fatalf("concurrent Acquire admitted %d owners for pane %%99, want exactly 1", count)
	}
}

func TestLifecycleFSMPreventsReentryCrossReleaseAndEmptyOpCollision(t *testing.T) {
	t.Parallel()
	coord := NewLifecycleCoordinator()

	// Empty opID must mint unique monotonic IDs so concurrent calls from the
	// same ownerID do not collide as idempotent re-acquires.
	lease1, err := coord.Acquire("%50", "caam-failover", "", "caam_failover")
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if _, err := coord.Acquire("%50", "caam-failover", "", "caam_failover"); !errors.Is(err, ErrLifecycleLeaseHeld) {
		t.Fatalf("second empty-op Acquire err = %v, want ErrLifecycleLeaseHeld", err)
	}

	// Transition cannot bypass Abort to reach StateIdle.
	if err := coord.Transition(lease1, StateIdle, "bypass"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Transition(StateIdle) err = %v, want ErrInvalidTransition", err)
	}

	// Abort releases the pane; subsequent Complete must NOT silently succeed,
	// and Transition(StateDraining) must NOT re-enter an active state.
	if err := coord.Abort(lease1, "cancelled"); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if err := coord.Complete(lease1, "after_abort"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Complete after Abort err = %v, want ErrInvalidTransition", err)
	}
	if err := coord.Transition(lease1, StateDraining, "reenter"); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("Transition(StateDraining) after Abort err = %v, want ErrLeaseFenced", err)
	}

	// Full completion: subsequent Abort must NOT silently succeed, and
	// Transition(StateDraining) must NOT re-enter an active state.
	lease2, err := coord.Acquire("%50", "auth-restart", "", "auth_restart")
	if err != nil {
		t.Fatalf("Acquire lease2: %v", err)
	}
	if err := coord.Transition(lease2, StateHandingOff, "handoff"); err != nil {
		t.Fatalf("Transition(handing_off): %v", err)
	}
	if err := coord.Transition(lease2, StateVerifying, "verify"); err != nil {
		t.Fatalf("Transition(verifying): %v", err)
	}
	// Transition cannot bypass Complete/FailRecoverable to reach StateActive or StateFailedRecoverable.
	if err := coord.Transition(lease2, StateActive, "bypass_complete"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Transition(StateActive) err = %v, want ErrInvalidTransition", err)
	}
	if err := coord.Transition(lease2, StateFailedRecoverable, "bypass_fail"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Transition(StateFailedRecoverable) err = %v, want ErrInvalidTransition", err)
	}
	if err := coord.Complete(lease2, "done"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := coord.Abort(lease2, "after_complete"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Abort after Complete err = %v, want ErrInvalidTransition", err)
	}
	if err := coord.Transition(lease2, StateDraining, "reenter_after_complete"); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("Transition(StateDraining) after Complete err = %v, want ErrLeaseFenced", err)
	}

	// Failed lease cannot re-enter StateDraining via Transition without re-acquiring.
	lease3, err := coord.Acquire("%50", "context-rotator", "", "context_rotation")
	if err != nil {
		t.Fatalf("Acquire lease3: %v", err)
	}
	if err := coord.FailRecoverable(lease3, "drain", "boom", "retry"); err != nil {
		t.Fatalf("FailRecoverable: %v", err)
	}
	if err := coord.Transition(lease3, StateDraining, "reenter_from_failed"); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("Transition(StateDraining) from failed_recoverable err = %v, want ErrLeaseFenced", err)
	}
	if err := coord.Abort(lease3, "reset"); err != nil {
		t.Fatalf("Abort from failed_recoverable: %v", err)
	}
	abortedSnap, ok := coord.Snapshot("%50")
	if !ok || abortedSnap.FailedFrom != "" || abortedSnap.RecoveryHint != "" {
		t.Fatalf("Abort must clear stale FailedFrom and RecoveryHint, got FailedFrom=%q RecoveryHint=%q", abortedSnap.FailedFrom, abortedSnap.RecoveryHint)
	}

	// History length stays bounded across many cycles.
	for i := 0; i < maxLifecycleHistory; i++ {
		l, err := coord.Acquire("%50", "worker", "", "context_rotation")
		if err != nil {
			t.Fatalf("cycle %d Acquire: %v", i, err)
		}
		if err := coord.Abort(l, "cycle"); err != nil {
			t.Fatalf("cycle %d Abort: %v", i, err)
		}
	}
	snap, ok := coord.Snapshot("%50")
	if !ok || len(snap.History) > maxLifecycleHistory {
		t.Fatalf("history exceeded bound: len=%d max=%d", len(snap.History), maxLifecycleHistory)
	}
}

// TestLifecycleDefaultProcessHelper exercises the same default coordinator
// used by context rotation, failover, and CLI auth restart in another process.
// EOF and SIGKILL deliberately leave the lease unreleased in Go: the kernel
// must release it without TTLs, stale PID guesses, or deleting the lock inode.
func TestLifecycleDefaultProcessHelper(t *testing.T) {
	mode := os.Getenv("NTM_LIFECYCLE_TEST_MODE")
	if mode == "" {
		return
	}
	if mode == "idle" {
		fmt.Println("idle")
	} else {
		_, err := DefaultLifecycleCoordinator().Acquire("%44", "auth-restart", "helper", "auth_restart")
		if errors.Is(err, ErrLifecycleLeaseHeld) {
			fmt.Println("busy")
		} else if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		} else {
			fmt.Println("owned")
		}
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type lifecycleProcess struct {
	output *bufio.Reader
	stop   func(bool)
}

func startLifecycleProcess(t *testing.T, mode string) *lifecycleProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecycleDefaultProcessHelper$")
	cmd.Env = append(os.Environ(), "NTM_LIFECYCLE_TEST_MODE="+mode, "GORACE=atexit_sleep_ms=0")
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		cancel()
		t.Fatal(err)
	}
	p := &lifecycleProcess{output: bufio.NewReader(output)}
	var once sync.Once
	p.stop = func(kill bool) {
		once.Do(func() {
			if kill {
				if err := cmd.Process.Kill(); err != nil {
					t.Errorf("kill lifecycle owner: %v", err)
				}
			}
			_ = input.Close()
			err := cmd.Wait()
			if !kill && err != nil {
				t.Errorf("lifecycle helper: %v", err)
			}
			cancel()
		})
	}
	t.Cleanup(func() { p.stop(false) })
	return p
}

func (p *lifecycleProcess) outcome(t *testing.T) string {
	t.Helper()
	line, err := p.output.ReadString('\n')
	if err != nil {
		t.Fatalf("read lifecycle helper: %v", err)
	}
	return strings.TrimSpace(line)
}

func setupLifecycleDefaultTest(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("cross-process lifecycle leases require Linux or macOS")
	}
	root := t.TempDir()
	// Both Go's Unix cache conventions are isolated, including subprocesses.
	t.Setenv("XDG_CACHE_HOME", root)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", root)
	}
	t.Setenv("NTM_LIFECYCLE_TEST_SOCKET", filepath.Join(root, "server.sock"))
	t.Setenv("NTM_LIFECYCLE_TEST_SERVER_PID", "31415")
	t.Setenv("NTM_LIFECYCLE_TEST_HOST", "lifecycle-test-host")
	tool := filepath.Join(root, "tmux")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" != display-message ] || [ \"$2\" != -p ] || [ \"$3\" != -t ] || [ \"$5\" != " + tmux.ShellQuote(lifecycleScopeFormat) + " ]; then exit 2; fi\n" +
		"printf '%s\\t%s\\t%s\\t%s\\n' \"$NTM_LIFECYCLE_TEST_SOCKET\" \"$NTM_LIFECYCLE_TEST_SERVER_PID\" \"$NTM_LIFECYCLE_TEST_HOST\" \"$4\"\n"
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", tool)
	return root
}

func TestLifecycleFSMCrossProcessRaceAndOwnerDeath(t *testing.T) {
	root := setupLifecycleDefaultTest(t)
	// Start every contender before reading a result: independent processes
	// race through the real default scope lookup and kernel acquisition.
	var contenders []*lifecycleProcess
	for range 4 {
		contenders = append(contenders, startLifecycleProcess(t, "own"))
	}
	var owner *lifecycleProcess
	for _, process := range contenders {
		switch result := process.outcome(t); result {
		case "owned":
			if owner != nil {
				t.Fatal("two independent NTM processes own the same lifecycle")
			}
			owner = process
		case "busy":
		default:
			t.Fatalf("unexpected helper outcome %q", result)
		}
	}
	if owner == nil {
		t.Fatal("no lifecycle contender acquired the available pane")
	}
	coord := DefaultLifecycleCoordinator()
	if !coord.IsActive("%44") {
		t.Fatal("another process's lifecycle was reported inactive")
	}
	if lease, err := coord.Acquire("%44", "context-rotator", "parent", "context_rotation"); lease != nil || !errors.Is(err, ErrLifecycleLeaseHeld) {
		t.Fatalf("competing context rotation admitted: lease=%+v err=%v", lease, err)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	lockFiles, err := filepath.Glob(filepath.Join(cacheDir, "ntm", "pane-lifecycle", "*.lock"))
	if err != nil || len(lockFiles) != 1 {
		t.Fatalf("lifecycle rendezvous files = %v, err=%v, root=%s", lockFiles, err, root)
	}
	before, err := os.Stat(lockFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	owner.stop(true)
	if coord.IsActive("%44") {
		t.Fatal("dead owner's kernel lease remained active")
	}
	lease, err := coord.Acquire("%44", "caam-failover", "after-death", "caam_failover")
	if err != nil {
		t.Fatalf("owner death wedged pane recovery: %v", err)
	}
	defer coord.Abort(lease, "test cleanup")
	after, err := os.Stat(lockFiles[0])
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("recovery replaced the stable rendezvous inode: %v", err)
	}
}

func TestLifecycleFSMCrossProcessReleaseAndExec(t *testing.T) {
	setupLifecycleDefaultTest(t)
	coord := DefaultLifecycleCoordinator()
	for _, action := range []string{"complete", "abort", "fail"} {
		t.Run(action, func(t *testing.T) {
			lease, err := coord.Acquire("%44", "context-rotator", action, "context_rotation")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = coord.FailRecoverable(lease, "cleanup", "test exit", "retry") })
			again, err := coord.Acquire("%44", "context-rotator", action, "context_rotation")
			if err != nil || again.Token != lease.Token {
				t.Fatalf("re-acquire changed or lost live kernel lease: %+v %v", again, err)
			}
			blocked := startLifecycleProcess(t, "own")
			if got := blocked.outcome(t); got != "busy" {
				t.Fatalf("live lease admitted subprocess: %q", got)
			}
			// Keep this exec'd child alive through release; it must not retain
			// a copy of the parent's lock descriptor.
			child := startLifecycleProcess(t, "idle")
			if got := child.outcome(t); got != "idle" {
				t.Fatalf("idle child outcome: %q", got)
			}
			var finish func() error
			switch action {
			case "complete":
				if err := coord.Transition(lease, StateHandingOff, "handoff"); err != nil {
					t.Fatal(err)
				}
				if err := coord.Transition(lease, StateVerifying, "verify"); err != nil {
					t.Fatal(err)
				}
				finish = func() error { return coord.Complete(lease, "done") }
			case "abort":
				finish = func() error { return coord.Abort(lease, "preflight declined") }
			case "fail":
				finish = func() error { return coord.FailRecoverable(lease, "handoff", "transport failed", "inspect receipt") }
			}
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			next := startLifecycleProcess(t, "own")
			if got := next.outcome(t); got != "owned" {
				t.Fatalf("terminal lifecycle or exec'd child retained lease: %q", got)
			}
			// Replaying a terminal release cannot drop the next process's lease.
			if err := finish(); err != nil {
				t.Fatalf("terminal operation was not idempotent: %v", err)
			}
			if !coord.IsActive("%44") {
				t.Fatal("replayed release dropped successor ownership")
			}
			next.stop(false)
		})
	}
}

func TestLifecycleFSMScopesServersAndPinsLeaseIdentity(t *testing.T) {
	root := setupLifecycleDefaultTest(t)
	coord := DefaultLifecycleCoordinator()
	lease, err := coord.Acquire("%44", "context-rotator", "first-server", "context_rotation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Abort(lease, "cleanup") })
	otherPane, err := coord.Acquire("%45", "auth-restart", "other-pane", "auth_restart")
	if err != nil {
		t.Fatalf("independent pane conflicted: %v", err)
	}
	defer coord.Abort(otherPane, "cleanup")
	t.Setenv("NTM_LIFECYCLE_TEST_SOCKET", filepath.Join(root, "second.sock"))
	second := startLifecycleProcess(t, "own")
	if got := second.outcome(t); got != "owned" {
		t.Fatalf("independent tmux server conflicted: %q", got)
	}
	// The caller is now pointed at a different server with the same pane ID.
	// Releasing its original lease must release only the original socket.
	if err := coord.Abort(lease, "first server complete"); err != nil {
		t.Fatal(err)
	}
	if !coord.IsActive("%44") {
		t.Fatal("original lease release dropped second server's ownership")
	}
	t.Setenv("NTM_LIFECYCLE_TEST_SOCKET", filepath.Join(root, "server.sock"))
	if coord.IsActive("%44") {
		t.Fatal("original server retained its released lease")
	}
	snapshot, ok := coord.Snapshot("%44")
	if !ok || snapshot.PaneKey != "%44" || snapshot.State != StateIdle {
		t.Fatalf("scoped snapshot lost original pane identity: %+v %v", snapshot, ok)
	}
}

func TestLifecycleFSMPinsExplicitClientBeforeGlobalSelectionChanges(t *testing.T) {
	root := setupLifecycleDefaultTest(t)
	originalSocket := os.Getenv("NTM_LIFECYCLE_TEST_SOCKET")
	owner := startLifecycleProcess(t, "own")
	if got := owner.outcome(t); got != "owned" {
		t.Fatalf("original server owner: %q", got)
	}
	pinnedTool := filepath.Join(root, "pinned-tmux")
	script := "#!/bin/sh\nprintf '%s\\t31415\\tlifecycle-test-host\\t%s\\n' " +
		tmux.ShellQuote(originalSocket) + " \"$4\"\n"
	if err := os.WriteFile(pinnedTool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	pinned := tmux.NewClient("")
	pinned.Binary = pinnedTool
	oldDefault := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = oldDefault })
	t.Setenv("NTM_LIFECYCLE_TEST_SOCKET", filepath.Join(root, "new-global.sock"))
	coord := DefaultLifecycleCoordinator()
	if lease, err := coord.AcquireForClient(pinned, "%44", "auth-restart", "pinned", "auth_restart"); lease != nil || !errors.Is(err, ErrLifecycleLeaseHeld) {
		t.Fatalf("pinned mutation bypassed original server owner: %+v %v", lease, err)
	}
	globalLease, err := coord.Acquire("%44", "context-rotator", "global", "context_rotation")
	if err != nil {
		t.Fatalf("independent new global server conflicted: %v", err)
	}
	defer coord.Abort(globalLease, "test cleanup")
	owner.stop(false)
	pinnedLease, err := coord.AcquireForClient(pinned, "%44", "auth-restart", "pinned", "auth_restart")
	if err != nil {
		t.Fatalf("explicit client's released server remained blocked: %v", err)
	}
	defer coord.Abort(pinnedLease, "test cleanup")
	if err := coord.Abort(pinnedLease, "pinned completed"); err != nil {
		t.Fatal(err)
	}
	if !coord.IsActive("%44") {
		t.Fatal("pinned release dropped the independent global server's lease")
	}
	if lease, err := coord.AcquireForClient(nil, "%44", "worker", "nil", "auth_restart"); lease != nil || err == nil {
		t.Fatalf("missing client acquired an unbound lifecycle: %+v %v", lease, err)
	}
}

func TestLifecycleFSMDefaultRejectsUnverifiedIdentityAndCache(t *testing.T) {
	setupLifecycleDefaultTest(t)
	coord := DefaultLifecycleCoordinator()
	for _, pane := range []string{"session:0.1", "%", "%44;kill-pane", ""} {
		if lease, err := coord.Acquire(pane, "worker", "invalid", "auth_restart"); err == nil || lease != nil {
			t.Fatalf("unverified pane selector %q acquired a lifecycle: %+v %v", pane, lease, err)
		}
	}
	t.Setenv("NTM_LIFECYCLE_TEST_SERVER_PID", "")
	if lease, err := coord.Acquire("%44", "worker", "invalid-server", "auth_restart"); err == nil || lease != nil {
		t.Fatalf("unverified server acquired a lifecycle: %+v %v", lease, err)
	}
	if !coord.IsActive("%44") {
		t.Fatal("unavailable server identity permitted automatic rotation")
	}
	t.Setenv("NTM_LIFECYCLE_TEST_SERVER_PID", "31415")
	if runtime.GOOS == "linux" {
		t.Setenv("XDG_CACHE_HOME", "relative")
		if lease, err := coord.Acquire("%44", "worker", "invalid-cache", "auth_restart"); err == nil || lease != nil {
			t.Fatalf("invalid cache acquired an unfenced lifecycle: %+v %v", lease, err)
		}
	}
}

func TestLifecycleFileLockPreservesRendezvousAndRejectsUnsafeFiles(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("cross-process lifecycle leases require Linux or macOS")
	}
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "pane.lock")
	const contents = "retained rendezvous contents"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	release, err := tryLifecycleFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if other, err := tryLifecycleFileLock(path); other != nil || !errors.Is(err, ErrLifecycleLeaseHeld) {
		t.Fatalf("independent descriptor bypassed owner: %t %v", other != nil, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatalf("duplicate release: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("release removed or replaced rendezvous: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != contents {
		t.Fatalf("lease truncated rendezvous: %q %v", data, err)
	}
	for _, name := range []string{"symlink", "hardlink", "directory", "shared"} {
		t.Run(name, func(t *testing.T) {
			unsafePath := filepath.Join(t.TempDir(), name)
			var err error
			switch name {
			case "symlink":
				err = os.Symlink(path, unsafePath)
			case "hardlink":
				err = os.Link(path, unsafePath)
			case "directory":
				err = os.Mkdir(unsafePath, 0o700)
			case "shared":
				err = os.WriteFile(unsafePath, nil, 0o600)
				if err == nil {
					err = os.Chmod(unsafePath, 0o666)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if unlock, err := tryLifecycleFileLock(unsafePath); err == nil || unlock != nil {
				if unlock != nil {
					_ = unlock()
				}
				t.Fatalf("unsafe %s rendezvous admitted: %v", name, err)
			}
			if active, err := probeLifecycleFileLock(unsafePath); err == nil || !active {
				t.Fatalf("probeLifecycleFileLock(%s) = (%t, %v), want fail-closed (true, non-nil)", name, active, err)
			}
		})
	}
}

func TestLifecycleProbeFileLockSharedAndNonMutating(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix flock lease probes are tested on Unix platforms")
	}
	t.Parallel()
	root := t.TempDir()
	missingPath := filepath.Join(root, "never-created.lock")

	// Probing a nonexistent lock must return inactive without creating the file.
	active, err := probeLifecycleFileLock(missingPath)
	if err != nil || active {
		t.Fatalf("probeLifecycleFileLock(missing) = (%t, %v), want (false, nil)", active, err)
	}
	if _, statErr := os.Lstat(missingPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("probeLifecycleFileLock created %s: %v", missingPath, statErr)
	}

	// Acquire exclusive lease -> probe reports active.
	lockPath := filepath.Join(root, "pane-probe.lock")
	release, err := tryLifecycleFileLock(lockPath)
	if err != nil {
		t.Fatalf("tryLifecycleFileLock: %v", err)
	}
	if active, err := probeLifecycleFileLock(lockPath); err != nil || !active {
		t.Fatalf("probeLifecycleFileLock(held) = (%t, %v), want (true, nil)", active, err)
	}

	// Release exclusive lease -> concurrent probes must all observe inactive without
	// contending against one another via LOCK_EX.
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				a, probeErr := probeLifecycleFileLock(lockPath)
				if probeErr != nil || a {
					errs <- fmt.Errorf("concurrent probe = (%t, %v), want (false, nil)", a, probeErr)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for probeErr := range errs {
		t.Fatal(probeErr)
	}
}
