package coordinator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const isolatedCoordTestTargetEnv = "NTM_COORDINATOR_TEST_ISOLATED_TARGET"

var (
	testSessionCounter atomic.Uint64
	testPaneCounter    atomic.Uint64
)

func TestMain(m *testing.M) {
	// Under `go test -race`, LLVM TSAN defaults to atexit_sleep_ms=1000, causing
	// every re-exec'd coordinator helper subprocess to sleep 1s inside os.Exit.
	// Disable only the artificial teardown sleep while keeping full race
	// detection intact.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms=") {
		if gorace == "" {
			_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
		} else {
			_ = os.Setenv("GORACE", gorace+" atexit_sleep_ms=0")
		}
	}

	if os.Getenv("NTM_COORDINATOR_TEST_ISOLATED") == "1" {
		if stateDir := os.Getenv("XDG_STATE_HOME"); stateDir != "" {
			ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(filepath.Join(stateDir, "pending.jsonl"))
		}
		os.Exit(m.Run())
	}

	isolatedDir, err := os.MkdirTemp("", "ntm-coordinator-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate coordinator tests: %v\n", err)
		os.Exit(1)
	}

	homeDir := filepath.Join(isolatedDir, "home")
	configDir := filepath.Join(isolatedDir, "config")
	dataDir := filepath.Join(isolatedDir, "data")
	stateDir := filepath.Join(isolatedDir, "state")
	for _, dir := range []string{homeDir, configDir, dataDir, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			_ = os.RemoveAll(isolatedDir)
			fmt.Fprintf(os.Stderr, "create isolated coordinator dir %s: %v\n", dir, err)
			os.Exit(1)
		}
	}

	type savedEnv struct {
		key string
		val string
		ok  bool
	}
	envOverrides := []struct {
		key string
		val string
	}{
		{"HOME", homeDir},
		{"XDG_CONFIG_HOME", configDir},
		{"XDG_DATA_HOME", dataDir},
		{"XDG_STATE_HOME", stateDir},
		{"NTM_COORDINATOR_TEST_ISOLATED", "1"},
	}
	saved := make([]savedEnv, 0, len(envOverrides))
	for _, ov := range envOverrides {
		val, ok := os.LookupEnv(ov.key)
		saved = append(saved, savedEnv{key: ov.key, val: val, ok: ok})
		if err := os.Setenv(ov.key, ov.val); err != nil {
			_ = os.RemoveAll(isolatedDir)
			fmt.Fprintf(os.Stderr, "set %s for coordinator tests: %v\n", ov.key, err)
			os.Exit(1)
		}
	}

	origPendingStore := ctxmon.DefaultPendingRotationStore
	ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(filepath.Join(isolatedDir, "pending.jsonl"))

	code := m.Run()

	ctxmon.DefaultPendingRotationStore = origPendingStore
	for _, s := range saved {
		if s.ok {
			_ = os.Setenv(s.key, s.val)
		} else {
			_ = os.Unsetenv(s.key)
		}
	}
	if err := os.RemoveAll(isolatedDir); err != nil {
		fmt.Fprintf(os.Stderr, "clean up isolated coordinator temp dir: %v\n", err)
		code = 1
	}

	os.Exit(code)
}

// testSessionName returns a unique, tmux-valid session name for parallel tests
// so per-session assignment stores and Agent Mail registries never collide.
func testSessionName(t *testing.T, prefix string) string {
	t.Helper()
	var b strings.Builder
	b.Grow(len(prefix))
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		clean = "coord"
	}
	return fmt.Sprintf("%s-%d", clean, testSessionCounter.Add(1))
}

// testPaneID returns a unique canonical tmux pane ID (%<num>) for parallel
// tests so process-wide lifecycle coordinator leases never collide.
func testPaneID(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%%%d", 10000+testPaneCounter.Add(1))
}

// setTestMonitorObserver configures a per-coordinator session observer without
// mutating the package-level getPanesWithActivity or captureForHealthCheckWithCtx
// hooks, keeping coordinator tests safe for t.Parallel().
func setTestMonitorObserver(
	c *SessionCoordinator,
	listPanes func(context.Context, string) ([]tmux.PaneActivity, error),
	capturePane func(context.Context, string) (string, error),
) {
	c.monitor = NewAgentMonitor(c.session, c.mailClient, c.projectKey)
	c.monitor.observer = status.NewSessionObserverWithDependencies(
		c.monitor.detector,
		status.DefaultSessionObserverConfig(c.monitor.detector.Config()),
		status.SessionObserverDependencies{
			ListPanes: listPanes,
			CapturePane: func(ctx context.Context, paneID string, _ int) (string, error) {
				if capturePane == nil {
					return "", nil
				}
				return capturePane(ctx, paneID)
			},
		},
	)
}

func isIsolatedCoordTestChild() bool {
	return os.Getenv(isolatedCoordTestTargetEnv) != ""
}

func setCoordEnvSlice(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	if value != "" {
		out = append(out, prefix+value)
	}
	return out
}

func isolatedCoordTestRunPattern(testName string) string {
	parts := strings.Split(testName, "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

// runIsolatedCoordTest runs the current test (or subtest) in a parallel
// isolated child coordinator.test process so tests that genuinely mutate
// process-global state (PATH, tmux.DefaultClient, fixture env vars) execute
// concurrently with the rest of the suite without racing.
//
// In the parent process it calls t.Parallel(), spawns the isolated child,
// verifies pass/skip fidelity, and returns true (caller should return).
// In the matching child process it returns false so the test body runs.
func runIsolatedCoordTest(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedCoordTestTargetEnv) == t.Name() {
		return false
	}
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	args := []string{"-test.run=" + isolatedCoordTestRunPattern(t.Name()), "-test.v"}
	if testing.Short() {
		args = append(args, "-test.short")
	}

	childRoot, err := os.MkdirTemp("", "ntmco-")
	if err != nil {
		t.Fatalf("mkdir isolated child root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(childRoot) })
	childTmp := filepath.Join(childRoot, "t")
	homeDir := filepath.Join(childRoot, "home")
	configDir := filepath.Join(childRoot, "config")
	dataDir := filepath.Join(childRoot, "data")
	stateDir := filepath.Join(childRoot, "state")
	for _, dir := range []string{childTmp, homeDir, configDir, dataDir, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir isolated child dir %s: %v", dir, err)
		}
	}

	env := os.Environ()
	env = setCoordEnvSlice(env, "TMPDIR", childTmp)
	env = setCoordEnvSlice(env, "GOTMPDIR", "")
	env = setCoordEnvSlice(env, "HOME", homeDir)
	env = setCoordEnvSlice(env, "XDG_CONFIG_HOME", configDir)
	env = setCoordEnvSlice(env, "XDG_DATA_HOME", dataDir)
	env = setCoordEnvSlice(env, "XDG_STATE_HOME", stateDir)
	env = setCoordEnvSlice(env, isolatedCoordTestTargetEnv, t.Name())
	env = setCoordEnvSlice(env, "NTM_COORDINATOR_TEST_ISOLATED", "1")

	cmd := exec.CommandContext(t.Context(), exe, args...)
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
