package pipeline

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

const isolatedPipelineTestTargetEnv = "NTM_PIPELINE_TEST_ISOLATED_TARGET"

// Environment contract for the subprocess half of the two-process test.
const (
	paneLockHelperEnv    = "NTM_TEST_PANE_LOCK_HELPER_DIR"
	paneLockHelperPaneID = "%117"
	// paneLockHelperHold is short on purpose: this test runs in the ordinary
	// `go test -short ./...` gate, and a regression test for a two-process
	// bug that only runs outside the gate protects nothing.
	//
	// It still has to comfortably outlast the parent's 300ms acquire attempt
	// even when the suite has saturated the machine and the parent is
	// descheduled mid-probe — hence a 5x margin rather than the tightest
	// value that passes on an idle box.
	paneLockHelperHold = 1500 * time.Millisecond
	// paneLockHelperReadyFile is touched once the lock is actually held, so
	// the parent never races the child's startup.
	paneLockHelperReadyFile = "helper-holds-lock"
)

// TestMain lets this test binary re-exec itself as the lock-holding child.
// The unit tests model two processes with two Executors, which is faithful
// (flock belongs to the open file description, so two descriptions contend
// even in one process) — but ntm#324 is a two-PROCESS bug, so it is worth one
// test that is literally two processes.
var testMainHelperHook func() (int, bool)

func TestMain(m *testing.M) {
	if len(os.Args) >= 2 && os.Args[1] == StepReaperSubcommand {
		ExitFromStepReaper(RunStepReaper(os.Args[2:]))
	}
	if testMainHelperHook != nil {
		if code, handled := testMainHelperHook(); handled {
			os.Exit(code)
		}
	}
	if dir := os.Getenv(paneLockHelperEnv); dir != "" {
		os.Exit(runPaneLockHelper(dir))
	}
	// Under `go test -race`, LLVM TSAN defaults to atexit_sleep_ms=1000, causing
	// every re-exec'd `internal-step-reaper` helper to sleep 1s inside os.Exit
	// after publishing its settlement record — exceeding the 250ms test grace and
	// drain windows. Disable only the artificial teardown sleep for child helpers
	// while keeping full race detection intact.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms=") {
		if gorace == "" {
			_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
		} else {
			_ = os.Setenv("GORACE", gorace+" atexit_sleep_ms=0")
		}
	}
	// Isolate CWD for the top-level test runner only so tests with empty
	// ProjectDir do not write to or scan/dir-sync a giant repo-local
	// .ntm/pipelines/ folder, while preserving cmd.Dir for re-exec'd child
	// test subprocesses (e.g., backgroundHelper).
	var origDir string
	var origErr error
	var isolatedCwd string
	isSubprocess := os.Getenv("NTM_PIPELINE_TEST_CWD_ISOLATED") != ""
	for _, arg := range os.Args[1:] {
		if arg == "--" {
			isSubprocess = true
			break
		}
	}
	if !isSubprocess {
		// Under `go test -race` on high-core hosts (e.g., 64 CPUs), Go defaults
		// -test.parallel to GOMAXPROCS. Running 64 subprocess/cgroup_v2 tests
		// simultaneously under TSAN saturates kernel cgroup_mutex and starves
		// the 250ms test WaitDelay/drain budgets. Cap the implicit default to
		// 16 under -race while honoring any explicit -parallel flag.
		if isRaceBuild() && runtime.GOMAXPROCS(0) > 16 && !hasExplicitParallelFlag(os.Args[1:]) {
			if !flag.Parsed() {
				flag.Parse()
			}
			if f := flag.Lookup("test.parallel"); f != nil {
				_ = f.Value.Set("16")
			}
		}
		origDir, origErr = os.Getwd()
		if tmpDir, tmpErr := os.MkdirTemp("", "ntmpipe-cwd-*"); tmpErr == nil {
			if chErr := os.Chdir(tmpDir); chErr != nil {
				_ = os.RemoveAll(tmpDir)
			} else {
				isolatedCwd = tmpDir
				_ = os.Setenv("NTM_PIPELINE_TEST_CWD_ISOLATED", "1")
			}
		}
	}
	code := m.Run()
	if isolatedCwd != "" {
		if origErr == nil {
			_ = os.Chdir(origDir)
		}
		_ = os.RemoveAll(isolatedCwd)
	}
	os.Exit(code)
}

func isRaceBuild() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" && setting.Value == "true" {
			return true
		}
	}
	return false
}

func hasExplicitParallelFlag(args []string) bool {
	for _, arg := range args {
		if arg == "-test.parallel" || strings.HasPrefix(arg, "-test.parallel=") ||
			arg == "--test.parallel" || strings.HasPrefix(arg, "--test.parallel=") {
			return true
		}
	}
	return false
}

func isIsolatedPipelineTestChild() bool {
	return os.Getenv(isolatedPipelineTestTargetEnv) != ""
}

func setPipelineEnvSlice(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	if value != "" {
		out = append(out, prefix+value)
	}
	return out
}

func isolatedPipelineTestRunPattern(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

func runIsolatedPipelineTest(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedPipelineTestTargetEnv) == t.Name() {
		return false
	}
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	args := []string{"-test.run=" + isolatedPipelineTestRunPattern(t.Name()), "-test.v"}
	if testing.Short() {
		args = append(args, "-test.short")
	}
	childRoot, err := os.MkdirTemp("", "ntmp-")
	if err != nil {
		t.Fatalf("mkdir isolated child root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(childRoot) })
	childTmp := filepath.Join(childRoot, "t")
	if err := os.MkdirAll(childTmp, 0o700); err != nil {
		t.Fatalf("mkdir isolated child tmp: %v", err)
	}
	env := os.Environ()
	env = setPipelineEnvSlice(env, "TMPDIR", childTmp)
	env = setPipelineEnvSlice(env, "GOTMPDIR", "")
	env = setPipelineEnvSlice(env, "NTM_PIPELINE_TEST_CWD_ISOLATED", "1")
	env = setPipelineEnvSlice(env, isolatedPipelineTestTargetEnv, t.Name())

	cmd := exec.CommandContext(t.Context(), exe, args...)
	cmd.Dir = childRoot
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		t.Fatalf("isolated test %s failed: %v\n%s", t.Name(), err, outStr)
	}
	if strings.Contains(outStr, "--- SKIP: "+t.Name()+" ") {
		t.Skipf("isolated test %s skipped:\n%s", t.Name(), outStr)
	}
	if !strings.Contains(outStr, "--- PASS: "+t.Name()+" ") {
		t.Fatalf("isolated test %s did not report PASS:\n%s", t.Name(), outStr)
	}
	return true
}

// runPaneLockHelper takes the pane lock, signals readiness, holds, releases.
func runPaneLockHelper(dir string) int {
	e := NewExecutor(ExecutorConfig{
		Session:      "helper",
		ProjectDir:   dir,
		PaneLockWait: time.Second,
	})

	release, err := e.acquirePaneLockCrossProcess(context.Background(), paneLockHelperPaneID)
	if err != nil {
		return 1
	}
	defer release()

	if err := os.WriteFile(dir+"/"+paneLockHelperReadyFile, []byte("held"), 0o600); err != nil {
		return 1
	}
	// Hold the lock until the parent closes stdin (after confirming lock refusal),
	// bounded by a safety ceiling so an orphaned child can never linger.
	done := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(os.Stdin)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return 0
}

// TestPaneLockExcludesASeparateProcess is the ntm#324 regression against a
// real second process: while the child owns the pane, this process must be
// refused, and once the child exits the pane must become available.
//
// It also proves the crash-safety property the design relies on: the child is
// never asked to clean up, so the lock's release is the OS closing its file
// descriptors at exit.
func TestPaneLockExcludesASeparateProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ready := dir + "/" + paneLockHelperReadyFile

	child := exec.Command(os.Args[0], "-test.run=TestPaneLockExcludesASeparateProcess")
	child.Env = append(os.Environ(), paneLockHelperEnv+"="+dir)
	childStdin, err := child.StdinPipe()
	if err != nil {
		t.Fatalf("child stdin pipe: %v", err)
	}
	if err := child.Start(); err != nil {
		_ = childStdin.Close()
		t.Fatalf("start lock-holding child: %v", err)
	}
	t.Cleanup(func() {
		_ = childStdin.Close()
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	})

	// Wait for the child to actually hold the lock.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child never signalled that it holds the pane lock")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// While the child owns the pane, this process must be refused.
	e := NewExecutor(ExecutorConfig{
		Session:      "parent",
		ProjectDir:   dir,
		PaneLockWait: 80 * time.Millisecond,
	})
	if _, err := e.acquirePaneLockCrossProcess(context.Background(), paneLockHelperPaneID); !errors.Is(err, ErrPaneBusyOtherProcess) {
		t.Fatalf("acquired a pane another PROCESS owns (err=%v); dispatch is not exclusive across processes", err)
	}

	// Signal the child to exit cleanly; the OS drops its lock and the pane frees.
	_ = childStdin.Close()
	if err := child.Wait(); err != nil {
		t.Fatalf("lock-holding child failed: %v", err)
	}

	e2 := NewExecutor(ExecutorConfig{
		Session:      "parent",
		ProjectDir:   dir,
		PaneLockWait: 5 * time.Second,
	})
	release, err := e2.acquirePaneLockCrossProcess(context.Background(), paneLockHelperPaneID)
	if err != nil {
		t.Fatalf("pane stayed locked after the owning process exited: %v", err)
	}
	release()
}
