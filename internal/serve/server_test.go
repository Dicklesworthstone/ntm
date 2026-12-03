package serve

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/pipeline"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const (
	isolatedServeTestTargetEnv     = "NTM_SERVE_TEST_ISOLATED_TARGET"
	serveStateSchemaSnapshotEnvVar = "NTM_SERVE_STATE_SCHEMA_SNAPSHOT_PATH"
)

var (
	errServeTestAgentSpawnDisabled = errors.New("agent spawning disabled in serve unit tests")

	defaultServeTestTmuxTmpDir string

	deadMailURLOnce sync.Once
	deadMailBaseURL string

	serveSchemaBootstrapOnce    sync.Once
	serveSchemaSnapshotBytes    []byte
	serveSchemaBootstrapErr     error
	serveSchemaSnapshotFileOnce sync.Once
	serveSchemaSnapshotFilePath string
	serveSchemaSnapshotFileErr  error
)

func TestMain(m *testing.M) {
	// Under `go test -race`, LLVM TSAN defaults to atexit_sleep_ms=1000, causing
	// every re-exec'd serve helper subprocess to sleep 1s inside os.Exit. Disable
	// only the artificial teardown sleep for child helpers while keeping full
	// race detection intact.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms=") {
		if gorace == "" {
			_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
		} else {
			_ = os.Setenv("GORACE", gorace+" atexit_sleep_ms=0")
		}
	}
	agentmail.AvailabilityProbeBackoff = 5 * time.Millisecond
	agentmail.ApplyRetryPolicy(3, 5)
	tmux.PaneProcessStartPoll = 5 * time.Millisecond
	tmux.DefaultClient.MaxSendDelay = 2 * time.Millisecond
	pipeline.DefaultIdleDebounce = 15 * time.Millisecond
	pipeline.StageIdlePollInterval = 15 * time.Millisecond
	pipeline.BackgroundWorkerFlags = func() ([]string, error) {
		return []string{"-test.run=^TestAPIDetachedPipelineProcess$", "--"}, nil
	}
	if os.Getenv("NTM_SERVE_TEST_ISOLATED") == "1" {
		if os.Getenv("TMUX") == "" && os.Getenv("TMUX_PANE") == "" {
			defaultServeTestTmuxTmpDir = os.Getenv("TMUX_TMPDIR")
		}
		os.Exit(m.Run())
	}
	socketRoot, err := os.MkdirTemp("", "ntmt")
	if err == nil {
		defaultServeTestTmuxTmpDir = socketRoot
		_ = os.Setenv("TMUX", "")
		_ = os.Setenv("TMUX_PANE", "")
		_ = os.Setenv("TMUX_TMPDIR", socketRoot)
	}
	// Isolate XDG data/config dirs and Agent Mail URL so serve unit tests
	// never scan the developer's live audit logs, CASS/CM stores, or ambient
	// Agent Mail server. Tests needing custom stubs override via t.Setenv.
	dataHome, dataErr := os.MkdirTemp("", "ntm-serve-data-")
	if dataErr == nil {
		_ = os.Setenv("XDG_DATA_HOME", dataHome)
		_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(dataHome, "config"))
		_ = os.Setenv("XDG_STATE_HOME", filepath.Join(dataHome, "state"))
	}
	_ = os.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
	_ = os.Setenv("NTM_SERVE_TEST_ISOLATED", "1")

	code := m.Run()
	if serveSchemaSnapshotFilePath != "" {
		_ = os.Remove(serveSchemaSnapshotFilePath)
	}
	if dataHome != "" {
		_ = os.RemoveAll(dataHome)
	}
	if socketRoot != "" {
		_ = os.RemoveAll(socketRoot)
	}
	os.Exit(code)
}

type sqliteConnSerializer interface {
	Serialize() ([]byte, error)
}

type sqliteConnDeserializer interface {
	Deserialize([]byte) error
}

// deadAgentMailClient returns a client whose base URL points at a closed
// local port so every call fails immediately (agent mail disabled in serve
// unit tests). Resolving the closed port once avoids 1,500+ ephemeral TCP
// bind/close cycles across the package test suite.
func deadAgentMailClient(t *testing.T) *agentmail.Client {
	t.Helper()
	deadMailURLOnce.Do(func() {
		ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadMailBaseURL = ts.URL + "/"
		ts.Close()
	})
	return agentmail.NewClient(agentmail.WithBaseURL(deadMailBaseURL))
}

// buildSerializedMigratedStateImage runs state.Migrate() once on an isolated
// in-memory store and captures its binary B-tree page image via sqlite3_serialize.
// Restoring that pre-migrated image into each test's ":memory:" connection via
// sqlite3_deserialize (SQLITE_DESERIALIZE_RESIZEABLE|SQLITE_DESERIALIZE_FREEONCLOSE)
// eliminates 31 incremental migration scripts, ~22 ALTER TABLE schema re-parses,
// and 140 CREATE TABLE / CREATE INDEX statements per setupTestServer call while
// preserving store.Path() == ":memory:", foreign_keys = ON, and 100% bit-exact
// schema + _migrations parity.
func buildSerializedMigratedStateImage() ([]byte, error) {
	refStore, err := state.Open(":memory:")
	if err != nil {
		return nil, fmt.Errorf("open reference memory store: %w", err)
	}
	defer refStore.Close()

	if err := refStore.Migrate(); err != nil {
		return nil, fmt.Errorf("migrate reference memory store: %w", err)
	}

	sqlConn, err := refStore.DB().Conn(context.Background())
	if err != nil {
		return nil, fmt.Errorf("checkout reference sqlite conn: %w", err)
	}
	defer sqlConn.Close()

	var snapshot []byte
	if err := sqlConn.Raw(func(driverConn any) error {
		ser, ok := driverConn.(sqliteConnSerializer)
		if !ok {
			return fmt.Errorf("sqlite driver connection %T does not implement Serialize()", driverConn)
		}
		var sErr error
		snapshot, sErr = ser.Serialize()
		return sErr
	}); err != nil {
		return nil, fmt.Errorf("serialize reference memory store: %w", err)
	}
	if len(snapshot) == 0 {
		return nil, errors.New("serialized sqlite image is empty")
	}
	return snapshot, nil
}

func serveSchemaSnapshot(t testing.TB) []byte {
	t.Helper()
	serveSchemaBootstrapOnce.Do(func() {
		if snapPath := os.Getenv(serveStateSchemaSnapshotEnvVar); snapPath != "" {
			if data, err := os.ReadFile(snapPath); err == nil && len(data) > 0 {
				serveSchemaSnapshotBytes = data
				return
			}
		}
		serveSchemaSnapshotBytes, serveSchemaBootstrapErr = buildSerializedMigratedStateImage()
	})
	if serveSchemaBootstrapErr != nil {
		t.Fatalf("build serialized state schema image: %v", serveSchemaBootstrapErr)
	}
	return serveSchemaSnapshotBytes
}

func serveSchemaSnapshotFile(t testing.TB) string {
	t.Helper()
	if existing := os.Getenv(serveStateSchemaSnapshotEnvVar); existing != "" {
		return existing
	}
	data := serveSchemaSnapshot(t)
	serveSchemaSnapshotFileOnce.Do(func() {
		f, err := os.CreateTemp("", "ntm-serve-schema-snap-*.db")
		if err != nil {
			serveSchemaSnapshotFileErr = err
			return
		}
		path := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			serveSchemaSnapshotFileErr = err
			return
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			serveSchemaSnapshotFileErr = err
			return
		}
		serveSchemaSnapshotFilePath = path
	})
	if serveSchemaSnapshotFileErr != nil {
		t.Fatalf("persist serve state schema snapshot: %v", serveSchemaSnapshotFileErr)
	}
	return serveSchemaSnapshotFilePath
}

func isIsolatedServeTestChild() bool {
	return os.Getenv(isolatedServeTestTargetEnv) != ""
}

func setServeEnvSlice(env []string, key, value string) []string {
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

func isolatedServeTestRunPattern(testName string) string {
	parts := strings.Split(testName, "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

// runIsolatedServeTest runs the current test (or subtest) in a parallel
// isolated child serve.test process so tests that mutate process-global state
// (env vars, cwd, log/slog default writers, memoryStore, scannerStore,
// tmux.DefaultClient, pipeline globals) execute concurrently with the rest of
// the suite without racing.
//
// In the parent process it calls t.Parallel(), spawns the isolated child,
// verifies pass/skip fidelity, and returns true (caller should return).
// In the matching child process it returns false so the test body runs.
func runIsolatedServeTest(t *testing.T) bool {
	t.Helper()
	if os.Getenv(isolatedServeTestTargetEnv) == t.Name() {
		return false
	}
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	args := []string{"-test.run=" + isolatedServeTestRunPattern(t.Name()), "-test.v"}
	if testing.Short() {
		args = append(args, "-test.short")
	}

	childRoot, err := os.MkdirTemp("", "ntms-")
	if err != nil {
		t.Fatalf("mkdir isolated child root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(childRoot) })
	childTmp := filepath.Join(childRoot, "t")
	if err := os.MkdirAll(childTmp, 0o700); err != nil {
		t.Fatalf("mkdir isolated child tmp: %v", err)
	}
	snapPath := serveSchemaSnapshotFile(t)

	env := os.Environ()
	env = setServeEnvSlice(env, "TMPDIR", childTmp)
	env = setServeEnvSlice(env, "GOTMPDIR", "")
	env = setServeEnvSlice(env, "XDG_DATA_HOME", filepath.Join(childRoot, "xdg-data"))
	env = setServeEnvSlice(env, "XDG_CONFIG_HOME", filepath.Join(childRoot, "xdg-config"))
	env = setServeEnvSlice(env, "XDG_STATE_HOME", filepath.Join(childRoot, "xdg-state"))
	env = setServeEnvSlice(env, "NTM_STATE_DIR", "")
	env = setServeEnvSlice(env, "TMUX", "")
	env = setServeEnvSlice(env, "TMUX_PANE", "")
	env = setServeEnvSlice(env, "AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
	env = setServeEnvSlice(env, serveStateSchemaSnapshotEnvVar, snapPath)
	env = setServeEnvSlice(env, isolatedServeTestTargetEnv, t.Name())
	env = setServeEnvSlice(env, "NTM_SERVE_TEST_ISOLATED", "1")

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

func openFastMigratedMemoryStore(t testing.TB) *state.Store {
	t.Helper()
	snapshot := serveSchemaSnapshot(t)

	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("Failed to open store: %v", err)
	}

	sqlConn, err := store.DB().Conn(context.Background())
	if err != nil {
		store.Close()
		t.Fatalf("Failed to checkout sqlite conn: %v", err)
	}
	rawErr := sqlConn.Raw(func(driverConn any) error {
		deser, ok := driverConn.(sqliteConnDeserializer)
		if !ok {
			return fmt.Errorf("sqlite driver connection %T does not implement Deserialize()", driverConn)
		}
		return deser.Deserialize(snapshot)
	})
	_ = sqlConn.Close()
	if rawErr != nil {
		store.Close()
		t.Fatalf("Failed to deserialize state schema image: %v", rawErr)
	}
	if _, err := store.DB().Exec("PRAGMA foreign_keys = ON"); err != nil {
		store.Close()
		t.Fatalf("Failed to enable foreign_keys on deserialized store: %v", err)
	}
	return store
}

func openFastServeStateStore(t testing.TB, dbPath string) *state.Store {
	t.Helper()
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatalf("mkdir serve state db dir: %v", err)
		}
		if err := os.WriteFile(dbPath, serveSchemaSnapshot(t), 0o600); err != nil {
			t.Fatalf("seed serve state db: %v", err)
		}
	}
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("state.Open(%q): %v", dbPath, err)
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		t.Fatalf("store.Migrate(%q): %v", dbPath, err)
	}
	return store
}

func deterministicTestPressure(context.Context) pressure.Snapshot {
	return pressure.Snapshot{
		TakenAt: time.Now().UTC(),
		Overall: pressure.LevelLow,
	}
}

// setForceReleasePolicy points HOME at a hermetic dir whose policy pins
// automation.force_release to the given value, so force-release handler tests
// exercise a chosen gate verdict (bd-2y2on) instead of inheriting the
// developer's real ~/.ntm/policy.yaml.
func setForceReleasePolicy(t *testing.T, value string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".ntm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir hermetic .ntm: %v", err)
	}
	yaml := fmt.Sprintf("version: 1\nautomation:\n  force_release: %s\n", value)
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatalf("write policy: %v", err)
	}
}

func skipServeRealToolsInShort(t *testing.T, tools ...string) {
	t.Helper()
	if testing.Short() {
		t.Skipf("skipping real %s integration in short mode", strings.Join(tools, ", "))
	}
}

func setupTestServer(t *testing.T) (*Server, *state.Store) {
	t.Helper()

	// Handler tests must never inherit a developer's live tmux server. Tests
	// that need real tmux own their lifecycle in the E2E suite instead.
	// TestMain establishes an isolated empty TMUX_TMPDIR for the package once;
	// only touch process env via t.Setenv when a serial test modified it so
	// parallel setupTestServer tests can run concurrently without panicking.
	if os.Getenv("TMUX") != "" || os.Getenv("TMUX_PANE") != "" ||
		defaultServeTestTmuxTmpDir == "" || os.Getenv("TMUX_TMPDIR") != defaultServeTestTmuxTmpDir {
		t.Setenv("TMUX", "")
		t.Setenv("TMUX_PANE", "")
		socketRoot, err := os.MkdirTemp("", "ntmt")
		if err != nil {
			t.Fatalf("create tmux socket root: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(socketRoot) })
		t.Setenv("TMUX_TMPDIR", socketRoot)
	}

	// Most serve tests only exercise handler logic and do not need a file-backed
	// database. Use an isolated in-memory store bootstrapped from the once-built
	// consolidated migration DDL to avoid repeating 31 incremental migrations
	// and ~22 ALTER TABLE schema re-parses across ~1,500 tests.
	store := openFastMigratedMemoryStore(t)

	t.Cleanup(func() {
		store.Close()
	})

	eventBus := events.NewEventBus(100)

	srv := New(Config{
		Port:       0, // Will use default
		EventBus:   eventBus,
		StateStore: store,
	})
	srv.mailClient = deadAgentMailClient(t)
	srv.projectDir = t.TempDir()
	srv.spawnAgents = func(context.Context, robot.SpawnOptions) (*robot.SpawnOutput, error) {
		return nil, errServeTestAgentSpawnDisabled
	}

	t.Cleanup(func() {
		srv.Stop()
	})

	return srv, store
}

func TestSetupTestServerIsolatesTMUXAndAgentSpawn(t *testing.T) {
	t.Setenv("TMUX", "/tmp/live-tmux,123,0")
	t.Setenv("TMUX_PANE", "%123")

	srv, _ := setupTestServer(t)

	if got := os.Getenv("TMUX"); got != "" {
		t.Fatalf("TMUX = %q, want empty", got)
	}
	if got := os.Getenv("TMUX_PANE"); got != "" {
		t.Fatalf("TMUX_PANE = %q, want empty", got)
	}
	if got := os.Getenv("TMUX_TMPDIR"); got == "" {
		t.Fatal("TMUX_TMPDIR must identify an isolated socket root")
	}
	if srv.projectDir == "" {
		t.Fatal("projectDir must identify an isolated project root")
	}
	if cwd, err := os.Getwd(); err != nil {
		t.Fatalf("get working directory: %v", err)
	} else if filepath.Clean(srv.projectDir) == filepath.Clean(cwd) {
		t.Fatalf("projectDir = %q, must not use package working directory", srv.projectDir)
	}

	result, err := srv.spawnAgents(context.Background(), robot.SpawnOptions{Session: "must-not-launch", CCCount: 1})
	if result != nil {
		t.Fatalf("spawn result = %+v, want nil", result)
	}
	if !errors.Is(err, errServeTestAgentSpawnDisabled) {
		t.Fatalf("spawn error = %v, want %v", err, errServeTestAgentSpawnDisabled)
	}

	health, err := srv.mailClient.HealthCheck(context.Background())
	if health != nil {
		t.Fatalf("agent mail health = %+v, want nil", health)
	}
	if !agentmail.IsServerUnavailable(err) {
		t.Fatalf("agent mail health error = %v, want server unavailable", err)
	}
}

func TestSetupTestServerConsolidatedSchemaEquivalenceAndSpeedup(t *testing.T) {
	t.Parallel()
	// 1. Verify exact schema & _migrations parity against live state.Open(":memory:") + Migrate()
	incumbent, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("open incumbent store: %v", err)
	}
	defer incumbent.Close()
	if err := incumbent.Migrate(); err != nil {
		t.Fatalf("migrate incumbent store: %v", err)
	}

	fast := openFastMigratedMemoryStore(t)
	defer fast.Close()

	// Running Migrate() on top of fast store must be a clean no-op.
	if err := fast.Migrate(); err != nil {
		t.Fatalf("fast.Migrate() idempotency check failed: %v", err)
	}

	dumpSchema := func(st *state.Store) string {
		rows, qErr := st.DB().Query(`
			SELECT type, name, tbl_name, COALESCE(sql, '')
			FROM sqlite_master
			WHERE name NOT LIKE 'sqlite_%'
			ORDER BY type, name
		`)
		if qErr != nil {
			t.Fatalf("query schema: %v", qErr)
		}
		defer rows.Close()
		var out strings.Builder
		for rows.Next() {
			var typ, name, tbl, ddl string
			if sErr := rows.Scan(&typ, &name, &tbl, &ddl); sErr != nil {
				t.Fatalf("scan schema: %v", sErr)
			}
			fmt.Fprintf(&out, "%s|%s|%s|%s\n", typ, name, tbl, strings.TrimSpace(ddl))
		}
		return out.String()
	}

	if got, want := dumpSchema(fast), dumpSchema(incumbent); got != want {
		t.Fatalf("consolidated schema mismatch vs incumbent Migrate():\ngot:\n%s\nwant:\n%s", got, want)
	}

	// 2. Measure incumbent vs consolidated bootstrap live in the SAME invocation.
	const samples = 5
	incStart := time.Now()
	for i := 0; i < samples; i++ {
		s, oErr := state.Open(":memory:")
		if oErr != nil {
			t.Fatalf("incumbent open: %v", oErr)
		}
		if mErr := s.Migrate(); mErr != nil {
			s.Close()
			t.Fatalf("incumbent migrate: %v", mErr)
		}
		_ = s.Close()
	}
	incElapsed := time.Since(incStart)

	fastStart := time.Now()
	for i := 0; i < samples; i++ {
		s := openFastMigratedMemoryStore(t)
		_ = s.Close()
	}
	fastElapsed := time.Since(fastStart)

	t.Logf("setupTestServer SQLite bootstrap (%d iterations): incumbent=%s (%s/iter), consolidated=%s (%s/iter), speedup=%.2fx",
		samples,
		incElapsed, incElapsed/samples,
		fastElapsed, fastElapsed/samples,
		float64(incElapsed)/float64(max(fastElapsed, time.Nanosecond)),
	)
}

func TestHandleAgentWaitV1ReturnsTimeoutObservation(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)
	srv.waitAgents = func(_ context.Context, opts robot.WaitOptions) (*robot.WaitResponse, int) {
		return &robot.WaitResponse{
			RobotResponse: robot.NewErrorResponse(
				errors.New("timeout after test window"),
				robot.ErrCodeTimeout,
				"retry when ready",
			),
			Session:       opts.Session,
			Condition:     opts.Condition,
			Agents:        []robot.WaitAgentInfo{},
			AgentsPending: []string{"%1"},
		}, 1
	}

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("sessionId", "timeout-session")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/timeout-session/agents/wait",
		strings.NewReader(`{"condition":"idle","timeout_ms":1}`))
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleAgentWaitV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var response struct {
		Success   bool   `json:"success"`
		TimedOut  bool   `json:"timed_out"`
		ErrorCode string `json:"error_code"`
		Session   string `json:"session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode timeout response: %v", err)
	}
	if !response.Success || !response.TimedOut || response.ErrorCode != robot.ErrCodeTimeout || response.Session != "timeout-session" {
		t.Fatalf("timeout response = %+v, want successful timeout observation with timed_out=true for timeout-session", response)
	}
}

func TestRobotErrorHTTPStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code string
		want int
	}{
		{code: robot.ErrCodeInvalidFlag, want: http.StatusBadRequest},
		{code: robot.ErrCodeSessionNotFound, want: http.StatusNotFound},
		{code: robot.ErrCodePaneNotFound, want: http.StatusNotFound},
		{code: robot.ErrCodeNotFound, want: http.StatusNotFound},
		{code: robot.ErrCodePermissionDenied, want: http.StatusForbidden},
		{code: robot.ErrCodeDestructiveCommandBlocked, want: http.StatusForbidden},
		{code: "SENSITIVE_DATA_BLOCKED", want: http.StatusForbidden},
		{code: robot.ErrCodeResourceBusy, want: http.StatusConflict},
		{code: robot.ErrCodeStaleWorkCoordination, want: http.StatusConflict},
		{code: robot.ErrCodeIdempotencyConflict, want: http.StatusConflict},
		{code: robot.ErrCodeOperationInProgress, want: http.StatusConflict},
		{code: robot.ErrCodeOperationOutcomeUnknown, want: http.StatusConflict},
		{code: robot.ErrCodeTimeout, want: http.StatusGatewayTimeout},
		{code: robot.ErrCodeNotImplemented, want: http.StatusNotImplemented},
		{code: robot.ErrCodeDependencyMissing, want: http.StatusServiceUnavailable},
		{code: robot.ErrCodeInternalError, want: http.StatusInternalServerError},
		{code: "", want: http.StatusInternalServerError},
		{code: "UNKNOWN_CODE", want: http.StatusInternalServerError},
	}

	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			if got := robotErrorHTTPStatus(test.code); got != test.want {
				t.Fatalf("robotErrorHTTPStatus(%q) = %d, want %d", test.code, got, test.want)
			}
		})
	}
}

func requireRegisterWSClient(tb testing.TB, hub *WSHub, client *WSClient) {
	tb.Helper()
	if ok := hub.RegisterClient(client); !ok {
		tb.Fatalf("register client %q: hub stopped", client.id)
	}
}

func newMockAgentMailMCPHandler(
	t *testing.T,
	handlers map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError),
) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRPCResponse := func(resp agentmail.JSONRPCResponse) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				t.Errorf("encode response: %v", err)
			}
		}

		var req agentmail.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			writeRPCResponse(agentmail.JSONRPCResponse{
				JSONRPC: "2.0",
				Error: &agentmail.JSONRPCError{
					Code:    -32700,
					Message: "parse error",
				},
			})
			return
		}

		params, _ := req.Params.(map[string]interface{})
		toolName, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]interface{})

		handler, ok := handlers[toolName]
		if !ok {
			writeRPCResponse(agentmail.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &agentmail.JSONRPCError{
					Code:    -32601,
					Message: "unknown tool: " + toolName,
				},
			})
			return
		}

		result, rpcErr := handler(args)
		if rpcErr != nil {
			writeRPCResponse(agentmail.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   rpcErr,
			})
			return
		}

		resultJSON, err := json.Marshal(result)
		if err != nil {
			t.Errorf("marshal result: %v", err)
			writeRPCResponse(agentmail.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &agentmail.JSONRPCError{
					Code:    -32603,
					Message: "internal error",
				},
			})
			return
		}
		writeRPCResponse(agentmail.JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  resultJSON,
		})
	})
}

func newMockAgentMailMCPClient(
	t *testing.T,
	handlers map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError),
) *agentmail.Client {
	t.Helper()
	handler := newMockAgentMailMCPHandler(t, handlers)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return agentmail.NewClient(agentmail.WithBaseURL(ts.URL + "/"))
}

func TestNew(t *testing.T) {
	t.Parallel()
	srv := New(Config{})
	if srv == nil {
		t.Fatal("New returned nil")
	}
	if srv.port != 7337 {
		t.Errorf("Default port = %d, want 7337", srv.port)
	}
}

func TestNewWithCustomPort(t *testing.T) {
	t.Parallel()
	srv := New(Config{Port: 8080})
	if srv.port != 8080 {
		t.Errorf("Port = %d, want 8080", srv.port)
	}
}

func TestResolveProjectDir(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	want, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, project)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{project, relative} {
		got, err := ResolveProjectDir(path)
		if err != nil || got != want || !filepath.IsAbs(got) {
			t.Errorf("ResolveProjectDir(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
	if got, err := ResolveProjectDir(""); err != nil || got != "" {
		t.Fatalf("empty project must remain unscoped: %q, %v", got, err)
	}
	t.Run("symlink", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "project-link")
		if err := os.Symlink(project, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if got, err := ResolveProjectDir(alias); err != nil || got != want {
			t.Fatalf("symlink project = %q, %v; want %q", got, err, want)
		}
	})
}

func TestServerProjectDirRejectsInvalidStartupPaths(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"missing": filepath.Join(t.TempDir(), "missing"), "file": file} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{ProjectDir: path}
			if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "project directory") {
				t.Fatalf("ValidateConfig admitted invalid project %q: %v", path, err)
			}
			srv := New(cfg)
			defer srv.Stop()
			if err := srv.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "project directory") {
				t.Fatalf("Start admitted invalid project %q: %v", path, err)
			}
		})
	}
}

// GH #360: the first mail request must use the configured project without a
// preceding global PATCH. Keep the real router, mail-client creation, and MCP
// request; only the external Agent Mail service is a local fixture.
func TestServerProjectDirScopesMailAtStartup(t *testing.T) {
	project := t.TempDir()
	want, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, project)
	if err != nil {
		t.Fatal(err)
	}
	mcp := newMockAgentMailMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"ensure_project": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			key, _ := args["human_key"].(string)
			return agentmail.Project{ID: 1, Slug: "startup-project", HumanKey: key}, nil
		},
	})
	mail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK) // Agent Mail liveness probe.
			return
		}
		mcp.ServeHTTP(w, r)
	}))
	defer mail.Close()
	t.Setenv("AGENT_MAIL_URL", mail.URL+"/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "")
	srv := New(Config{ProjectDir: relative})
	defer srv.Stop()

	configResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(configResponse, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	var configBody struct {
		ProjectDir string `json:"project_dir"`
	}
	if err := json.Unmarshal(configResponse.Body.Bytes(), &configBody); err != nil {
		t.Fatal(err)
	}
	if configResponse.Code != http.StatusOK || configBody.ProjectDir != want {
		t.Fatalf("startup configuration = %d %s; want project %q", configResponse.Code, configResponse.Body, want)
	}

	mailResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(mailResponse, httptest.NewRequest(http.MethodGet, "/api/v1/mail/projects", nil))
	var mailBody struct {
		Success  bool                `json:"success"`
		Projects []agentmail.Project `json:"projects"`
	}
	if err := json.Unmarshal(mailResponse.Body.Bytes(), &mailBody); err != nil {
		t.Fatal(err)
	}
	if mailResponse.Code != http.StatusOK || !mailBody.Success || len(mailBody.Projects) != 1 || mailBody.Projects[0].HumanKey != want {
		t.Fatalf("first mail request lost startup scope: %d %s; want project %q", mailResponse.Code, mailResponse.Body, want)
	}
	client, err := srv.getMailClient(context.Background())
	if err != nil || client == nil || client.ProjectKey() != want {
		t.Fatalf("mail client did not inherit configured scope: client=%v, error=%v", client, err)
	}

	unscoped := New(Config{})
	defer unscoped.Stop()
	if unscoped.projectDirSnapshot() != "" {
		t.Fatalf("default server unexpectedly selected a project: %q", unscoped.projectDirSnapshot())
	}
}

// patchProjectDir sends PATCH /api/v1/config through the real router with the
// given raw project_dir JSON value ("" omits the field) and returns the
// response code and the project_dir the response reports.
func patchProjectDir(t *testing.T, srv *Server, rawProjectDir string) (int, string) {
	t.Helper()
	body := `{}`
	if rawProjectDir != "" {
		body = `{"project_dir":` + rawProjectDir + `}`
	}
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/config", strings.NewReader(body)))
	var resp struct {
		Config struct {
			ProjectDir string `json:"project_dir"`
		} `json:"config"`
	}
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode PATCH response %s: %v", rec.Body, err)
		}
	}
	return rec.Code, resp.Config.ProjectDir
}

// GH #360: PATCH /api/v1/config ignored an empty project_dir, so once a caller
// repointed the server-wide project (and with it mail, beads and jobs), only a
// restart restored the --project-dir value. An explicit "" or null now resets
// it to the startup project, or to no project when none was given.
func TestPatchConfigResetsProjectDirToStartupValue(t *testing.T) {
	canonical := func(dir string) string {
		t.Helper()
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	startup, other := canonical(t.TempDir()), canonical(t.TempDir())
	mcp := newMockAgentMailMCPHandler(t, nil)
	mail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK) // Agent Mail liveness probe.
			return
		}
		mcp.ServeHTTP(w, r)
	}))
	defer mail.Close()
	t.Setenv("AGENT_MAIL_URL", mail.URL+"/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "")

	srv := New(Config{ProjectDir: startup})
	defer srv.Stop()

	// GET reports the reset target next to the current project.
	getRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	var getResp struct {
		ProjectDir        string `json:"project_dir"`
		StartupProjectDir string `json:"startup_project_dir"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil || getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/config = %d %s (decode err %v)", getRec.Code, getRec.Body, err)
	}
	if getResp.ProjectDir != startup || getResp.StartupProjectDir != startup {
		t.Fatalf("GET /api/v1/config project_dir=%q startup_project_dir=%q, want both %q", getResp.ProjectDir, getResp.StartupProjectDir, startup)
	}

	for _, reset := range []string{`""`, `null`} {
		t.Run("reset with "+reset, func(t *testing.T) {
			otherJSON, err := json.Marshal(other)
			if err != nil {
				t.Fatal(err)
			}
			if code, got := patchProjectDir(t, srv, string(otherJSON)); code != http.StatusOK || got != other {
				t.Fatalf("select other project: %d %q", code, got)
			}
			// A PATCH that omits project_dir leaves the selection alone (both empty
			// body in local auth mode and unrelated field patch in authenticated mode).
			if code, got := patchProjectDir(t, srv, ""); code != http.StatusOK || got != other {
				t.Fatalf("PATCH without project_dir changed the project: %d %q, want %q", code, got, other)
			}
			srv.auth = AuthConfig{Mode: AuthModeAPIKey, APIKey: "reset-test-key"}
			authReq := httptest.NewRequest(http.MethodPatch, "/api/v1/config", strings.NewReader(`{"allowed_origins":["http://localhost:7337"]}`))
			authReq.Header.Set("Authorization", "Bearer reset-test-key")
			authRec := httptest.NewRecorder()
			srv.Router().ServeHTTP(authRec, authReq)
			srv.auth = AuthConfig{}
			if authRec.Code != http.StatusOK || srv.projectDirSnapshot() != other {
				t.Fatalf("authenticated PATCH omitting project_dir = %d (project=%q), want 200 %q", authRec.Code, srv.projectDirSnapshot(), other)
			}
			if client, err := srv.getMailClient(context.Background()); err != nil || client == nil || client.ProjectKey() != other {
				t.Fatalf("mail client not scoped to the selected project: client=%v err=%v", client, err)
			}
			srv.mu.Lock()
			srv.mailUnavailableUntil = time.Now().Add(time.Hour)
			srv.mu.Unlock()

			if code, got := patchProjectDir(t, srv, reset); code != http.StatusOK || got != startup {
				t.Fatalf("PATCH project_dir=%s = %d %q, want 200 and the startup project %q", reset, code, got, startup)
			}
			if got := srv.projectDirSnapshot(); got != startup {
				t.Fatalf("server project after reset = %q, want %q", got, startup)
			}
			// Mail must follow the reset like any other project change: no
			// cached client or unavailability verdict for the previous project.
			if client, err := srv.getMailClient(context.Background()); err != nil || client == nil || client.ProjectKey() != startup {
				t.Fatalf("mail client after reset: client=%v err=%v, want project %q", client, err, startup)
			}
		})
	}

	t.Run("non-string value is rejected", func(t *testing.T) {
		before := srv.projectDirSnapshot()
		if code, _ := patchProjectDir(t, srv, `42`); code != http.StatusBadRequest {
			t.Fatalf("PATCH project_dir=42 = %d, want 400", code)
		}
		if got := srv.projectDirSnapshot(); got != before {
			t.Fatalf("rejected PATCH changed the project to %q", got)
		}
	})

	t.Run("server started without a project resets to none", func(t *testing.T) {
		unscoped := New(Config{})
		defer unscoped.Stop()
		otherJSON, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		if code, got := patchProjectDir(t, unscoped, string(otherJSON)); code != http.StatusOK || got != other {
			t.Fatalf("select other project: %d %q", code, got)
		}
		if code, got := patchProjectDir(t, unscoped, `""`); code != http.StatusOK || got != "" {
			t.Fatalf("reset of an unscoped server = %d %q, want 200 and no project", code, got)
		}
		if got := unscoped.projectDirSnapshot(); got != "" {
			t.Fatalf("unscoped server still points at %q after reset", got)
		}
	})

	t.Run("startup project that no longer exists is not restored", func(t *testing.T) {
		gone := filepath.Join(canonical(t.TempDir()), "gone")
		if err := os.Mkdir(gone, 0o700); err != nil {
			t.Fatal(err)
		}
		vanishing := New(Config{ProjectDir: gone})
		defer vanishing.Stop()
		otherJSON, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		if code, got := patchProjectDir(t, vanishing, string(otherJSON)); code != http.StatusOK || got != other {
			t.Fatalf("select other project: %d %q", code, got)
		}
		if err := os.Rename(gone, gone+".moved"); err != nil {
			t.Fatal(err)
		}
		if code, _ := patchProjectDir(t, vanishing, `""`); code != http.StatusBadRequest {
			t.Fatalf("reset to a removed startup project = %d, want 400", code)
		}
		if got := vanishing.projectDirSnapshot(); got != other {
			t.Fatalf("failed reset changed the project to %q, want %q", got, other)
		}
	})
}

func TestValidateConfigDefaults(t *testing.T) {
	t.Parallel()
	if err := ValidateConfig(Config{}); err != nil {
		t.Fatalf("ValidateConfig default should succeed, got %v", err)
	}
}

func TestValidateConfigRejectsExternalLocalAuth(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Host: "0.0.0.0",
		Auth: AuthConfig{Mode: AuthModeLocal},
	}
	if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "refusing to bind") {
		t.Fatalf("expected bind refusal error, got %v", err)
	}
}

func TestValidateConfigAllowsExternalWithAuth(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Host: "0.0.0.0",
		Auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "test-key"},
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("expected external bind with auth to succeed, got %v", err)
	}
}

func TestValidateConfigPublicBaseURL(t *testing.T) {
	t.Parallel()
	cfg := Config{
		PublicBaseURL: "https://ntm.example.com",
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("expected valid public base URL, got %v", err)
	}

	cfg.PublicBaseURL = "not-a-url"
	if err := ValidateConfig(cfg); err == nil {
		t.Fatalf("expected invalid public base URL error")
	}
}

func TestHandleGetMessage_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/messages/42", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleGetMessage(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
	if !strings.Contains(resp.Hint, "include_bodies") {
		t.Fatalf("hint = %q, want include_bodies guidance", resp.Hint)
	}
}

func TestHandleMailInbox_SanitizesDisclosureFields(t *testing.T) {
	t.Parallel()

	secret := strings.Repeat("s", 20)
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return []agentmail.InboxMessage{
				{
					ID:         7,
					Subject:    "Rotate credential",
					BodyMD:     "Need token=" + secret + " before merge",
					From:       "BlueLake",
					Importance: "urgent",
					Kind:       "to",
					CreatedTS:  agentmail.FlexTime{},
				},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=GreenStone&include_bodies=true", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success  bool                       `json:"success"`
		Messages []MailInboxMessageResponse `json:"messages"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("message count = %d, want 1", len(resp.Messages))
	}
	msg := resp.Messages[0]
	if msg.Subject != "Rotate credential" {
		t.Fatalf("subject = %q", msg.Subject)
	}
	if msg.SubjectDisclosure == nil || msg.SubjectDisclosure.DisclosureState != "visible" {
		t.Fatalf("unexpected subject disclosure: %+v", msg.SubjectDisclosure)
	}
	if !strings.Contains(msg.Preview, "[REDACTED:GENERIC_SECRET:") {
		t.Fatalf("expected redacted preview, got %q", msg.Preview)
	}
	if msg.PreviewDisclosure == nil || msg.PreviewDisclosure.DisclosureState != "redacted" || msg.PreviewDisclosure.Findings != 1 {
		t.Fatalf("unexpected preview disclosure: %+v", msg.PreviewDisclosure)
	}
	if msg.BodyMD == nil || !strings.Contains(*msg.BodyMD, "[REDACTED:GENERIC_SECRET:") {
		t.Fatalf("expected redacted body_md, got %+v", msg.BodyMD)
	}
	if msg.BodyDisclosure == nil || msg.BodyDisclosure.DisclosureState != "redacted" || msg.BodyDisclosure.RedactionMode != "redact" || msg.BodyDisclosure.Findings != 1 {
		t.Fatalf("unexpected body disclosure: %+v", msg.BodyDisclosure)
	}
}

func TestHandleGetMessage_SanitizesDisclosureFields(t *testing.T) {
	t.Parallel()

	secret := strings.Repeat("s", 20)
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"get_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return &agentmail.Message{
				ID:          42,
				ProjectID:   1,
				SenderID:    2,
				Subject:     "Rotate credential",
				BodyMD:      "Need token=" + secret + " before merge",
				From:        "BlueLake",
				To:          []string{"GreenStone"},
				Importance:  "urgent",
				AckRequired: true,
				CreatedTS:   agentmail.FlexTime{},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/messages/42", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleGetMessage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success bool                 `json:"success"`
		Message *MailMessageResponse `json:"message"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Message == nil {
		t.Fatal("expected message payload")
	}
	if resp.Message.Subject != "Rotate credential" {
		t.Fatalf("subject = %q", resp.Message.Subject)
	}
	if resp.Message.SubjectDisclosure == nil || resp.Message.SubjectDisclosure.DisclosureState != "visible" {
		t.Fatalf("unexpected subject disclosure: %+v", resp.Message.SubjectDisclosure)
	}
	if !strings.Contains(resp.Message.Preview, "[REDACTED:GENERIC_SECRET:") {
		t.Fatalf("expected redacted preview, got %q", resp.Message.Preview)
	}
	if resp.Message.BodyMD == nil || !strings.Contains(*resp.Message.BodyMD, "[REDACTED:GENERIC_SECRET:") {
		t.Fatalf("expected redacted body_md, got %+v", resp.Message.BodyMD)
	}
	if resp.Message.BodyDisclosure == nil || resp.Message.BodyDisclosure.DisclosureState != "redacted" || resp.Message.BodyDisclosure.Findings != 1 {
		t.Fatalf("unexpected body disclosure: %+v", resp.Message.BodyDisclosure)
	}
}

func TestHandleReplyMessage_MessageNotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"reply_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{Code: -32000, Message: "Message not found"}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/reply", strings.NewReader(`{"sender_name":"BlueLake","body_md":"reply"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleReplyMessage(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeMessageNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeMessageNotFound)
	}
}

func TestHandleSendMessage_ContactBlocked(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"send_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "CONTACT_BLOCKED: target agent only accepts approved contacts",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages", strings.NewReader(`{"sender_name":"BlueLake","to":["RedStone"],"subject":"hello","body_md":"hi"}`))

	srv.handleSendMessage(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeContactDenied {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeContactDenied)
	}
}

func TestHandleReplyMessage_ContactBlocked(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"reply_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "CONTACT_BLOCKED: target agent only accepts approved contacts",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/reply", strings.NewReader(`{"sender_name":"BlueLake","body_md":"reply"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleReplyMessage(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusForbidden, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeContactDenied {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeContactDenied)
	}
}

func TestHandleReservePaths_ConflictReturnsStructured409(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	canonicalKey := agentmail.CanonicalProjectKey(projectDir)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req agentmail.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode jsonrpc request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		params, _ := req.Params.(map[string]interface{})
		var payload interface{}
		switch req.Method {
		case "tools/call":
			if params["name"] != "file_reservation_paths" {
				t.Errorf("unexpected tool call: %v", params["name"])
			}
			payload = agentmail.ReservationResult{
				Granted: []agentmail.FileReservation{
					{
						ID:          7,
						ProjectID:   42,
						PathPattern: "internal/serve/*.go",
						AgentName:   "BlueLake",
						Exclusive:   true,
						ExpiresTS:   agentmail.FlexTime{Time: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)},
					},
				},
				Conflicts: []agentmail.ReservationConflict{
					{Path: "internal/serve/*.go", Holders: []string{"RedStone"}},
				},
			}
		case "resources/read":
			uri, _ := params["uri"].(string)
			var text []byte
			if strings.HasPrefix(uri, "resource://project/") {
				text, _ = json.Marshal(map[string]any{"id": 42, "slug": "test", "human_key": canonicalKey})
			} else {
				text, _ = json.Marshal([]map[string]any{{
					"id":           7,
					"project_id":   42,
					"agent":        "BlueLake",
					"path_pattern": "internal/serve/*.go",
					"exclusive":    true,
					"created_ts":   "2026-01-01T00:00:00Z",
					"expires_ts":   "2099-01-01T00:00:00Z",
				}})
			}
			payload = map[string]any{"contents": []map[string]string{{"text": string(text)}}}
		default:
			t.Errorf("unexpected method: %s", req.Method)
		}
		raw, _ := json.Marshal(payload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  raw,
		})
	}))
	t.Cleanup(ts.Close)

	srv, _ := setupTestServer(t)
	srv.projectDir = projectDir
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL(ts.URL + "/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations", strings.NewReader(`{"agent_name":"BlueLake","paths":["internal/serve/*.go"],"exclusive":true}`))

	srv.handleReservePaths(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}

	var resp struct {
		Success   bool   `json:"success"`
		ErrorCode string `json:"error_code"`
		Details   struct {
			Granted   []agentmail.FileReservation     `json:"granted"`
			Conflicts []agentmail.ReservationConflict `json:"conflicts"`
		} `json:"details"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Success {
		t.Fatal("expected success=false for conflict response")
	}
	if resp.ErrorCode != ErrCodeConflict {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeConflict)
	}
	if len(resp.Details.Granted) != 1 {
		t.Fatalf("len(details.granted) = %d, want 1", len(resp.Details.Granted))
	}
	if len(resp.Details.Conflicts) != 1 {
		t.Fatalf("len(details.conflicts) = %d, want 1", len(resp.Details.Conflicts))
	}
}

func TestHandleReservePaths_UnverifiedPartialConflictFailsClosed(t *testing.T) {
	t.Parallel()

	// Mock only tools/call without resources/read so grant ownership readback fails
	// with ErrReservationUnverified + ErrReservationConflict.
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"file_reservation_paths": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ReservationResult{
				Granted: []agentmail.FileReservation{
					{ID: 7, PathPattern: "internal/serve/*.go", AgentName: "BlueLake", Exclusive: true},
				},
				Conflicts: []agentmail.ReservationConflict{
					{Path: "internal/serve/*.go", Holders: []string{"RedStone"}},
				},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations", strings.NewReader(`{"agent_name":"BlueLake","paths":["internal/serve/*.go"],"exclusive":true}`))

	srv.handleReservePaths(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d (fail-closed on unverified grant); body: %s", rec.Code, http.StatusBadGateway, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"unverified":true`) {
		t.Fatalf("expected unverified inspection evidence in details, got: %s", rec.Body.String())
	}
	select {
	case ev := <-srv.wsHub.broadcast:
		t.Fatalf("unverified reservation must NOT broadcast WS event, got %+v", ev)
	default:
	}
}

func TestHandleGetReservation_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/reservations/42", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleGetReservation(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestHandleGetReservation_NotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"list_file_reservations": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return []agentmail.FileReservation{}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/reservations/42", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleGetReservation(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotFound)
	}
}

func TestHandleRenewReservation_ReturnsRenewedReservations(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = newReservationProjectClient(t, map[string]int{srv.projectDir: 1}, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/17/renew", strings.NewReader(`{"agent_name":"BlueLake","extend_seconds":900}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "17")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleRenewReservation(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success      bool                           `json:"success"`
		Renewed      int                            `json:"renewed"`
		Reservations []agentmail.RenewedReservation `json:"reservations"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	if resp.Renewed != 1 {
		t.Fatalf("renewed = %d, want 1", resp.Renewed)
	}
	if len(resp.Reservations) != 1 {
		t.Fatalf("len(reservations) = %d, want 1", len(resp.Reservations))
	}
	row := resp.Reservations[0]
	if row.ID != 17 || row.NewExpiresTS.Sub(row.OldExpiresTS.Time) != 900*time.Second {
		t.Fatalf("missing verified expiry transition: %+v", row)
	}
	if resp.Reservations[0].PathPattern != "internal/serve/*" {
		t.Fatalf("path_pattern = %q, want %q", resp.Reservations[0].PathPattern, "internal/serve/*")
	}
}

func TestHandleReleaseReservations_ReturnsReleaseCount(t *testing.T) {
	t.Parallel()

	releasedAt := "2026-03-23T02:03:04Z"
	releasedTime, err := time.Parse(time.RFC3339, releasedAt)
	if err != nil {
		t.Fatalf("parse released_at: %v", err)
	}
	releasedFlexTime := agentmail.FlexTime{Time: releasedTime}
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"release_file_reservations": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ReleaseReservationsResult{Released: 2, ReleasedAt: &releasedFlexTime}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/reservations", strings.NewReader(`{"agent_name":"BlueLake","paths":["a/*","b/*"]}`))

	srv.handleReleaseReservations(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success    bool   `json:"success"`
		Released   int    `json:"released"`
		ReleasedAt string `json:"released_at"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	if resp.Released != 2 {
		t.Fatalf("released = %d, want 2", resp.Released)
	}
	if resp.ReleasedAt != releasedAt {
		t.Fatalf("released_at = %q, want %q", resp.ReleasedAt, releasedAt)
	}
}

func TestHandleReleaseReservationByID_NotFoundOnZeroRelease(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"release_file_reservations": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ReleaseReservationsResult{Released: 0}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/42/release?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleReleaseReservationByID(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotFound)
	}
}

func TestHandleMarkMessageRead_AgentNotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{Code: -32000, Message: "Agent not registered in project"}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/read?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleMarkMessageRead(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeAgentNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeAgentNotFound)
	}
}

func TestHandleMarkMessageRead_ReturnsReadMetadata(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.MessageReadResult{
				MessageID: 42,
				Read:      true,
				ReadAt:    &agentmail.FlexTime{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/read?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleMarkMessageRead(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success   bool   `json:"success"`
		MessageID int    `json:"message_id"`
		Read      bool   `json:"read"`
		ReadAt    string `json:"read_at"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success || !resp.Read || resp.MessageID != 42 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.ReadAt == "" {
		t.Fatal("expected read_at in response")
	}
}

func TestHandleMarkMessageRead_DefaultsMessageIDWhenToolReturnsNull(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/read?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleMarkMessageRead(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success   bool `json:"success"`
		MessageID int  `json:"message_id"`
		Read      bool `json:"read"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success || resp.Read {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", resp.MessageID)
	}
}

func TestHandleAckMessage_ReturnsAckMetadata(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"acknowledge_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.MessageAckResult{
				MessageID:      42,
				Acknowledged:   true,
				AcknowledgedAt: &agentmail.FlexTime{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
				ReadAt:         &agentmail.FlexTime{Time: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/ack?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleAckMessage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success        bool   `json:"success"`
		MessageID      int    `json:"message_id"`
		Acknowledged   bool   `json:"acknowledged"`
		AcknowledgedAt string `json:"acknowledged_at"`
		ReadAt         string `json:"read_at"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success || !resp.Acknowledged || resp.MessageID != 42 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.AcknowledgedAt == "" || resp.ReadAt == "" {
		t.Fatal("expected acknowledged_at and read_at in response")
	}
}

func TestHandleAckMessage_DefaultsMessageIDWhenToolReturnsNull(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"acknowledge_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/ack?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleAckMessage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success      bool `json:"success"`
		MessageID    int  `json:"message_id"`
		Acknowledged bool `json:"acknowledged"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success || resp.Acknowledged {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.MessageID != 42 {
		t.Fatalf("message_id = %d, want 42", resp.MessageID)
	}
}

func TestHandleSearchMessages_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/search?q=test", nil)

	srv.handleSearchMessages(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestHandleMailInbox_InvalidSinceTS(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=BlueLake&since_ts=not-a-timestamp", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleMailInbox_InvalidLimit(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=BlueLake&limit=zero", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleMailInbox_InvalidUrgentOnly(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=BlueLake&urgent_only=maybe", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleMailInbox_InvalidIncludeBodies(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=BlueLake&include_bodies=maybe", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleSearchMessages_InvalidLimit(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/search?q=test&limit=bogus", nil)

	srv.handleSearchMessages(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleThreadSummary_InvalidLLMMode(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/threads/TKT-123/summary?llm_mode=definitely", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "TKT-123")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleThreadSummary(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleThreadSummary_InvalidIncludeExamples(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:8765/"))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/threads/TKT-123/summary?include_examples=maybe", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "TKT-123")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleThreadSummary(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleThreadSummary_ForwardsExplicitLLMModeFalse(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			receivedArgs = args
			return agentmail.ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: agentmail.ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/threads/TKT-123/summary?llm_mode=false", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "TKT-123")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleThreadSummary(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got, ok := receivedArgs["llm_mode"]; !ok {
		t.Fatal("expected llm_mode argument to be forwarded")
	} else if got != false {
		t.Fatalf("llm_mode = %#v, want false", got)
	}
}

func TestHandleThreadSummary_OmitsIncludeExamplesWhenUnset(t *testing.T) {
	t.Parallel()

	var receivedArgs map[string]interface{}
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			receivedArgs = args
			return agentmail.ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: agentmail.ThreadSummary{
					Participants: []string{"BlueLake"},
				},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/threads/TKT-123/summary", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "TKT-123")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleThreadSummary(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if _, ok := receivedArgs["include_examples"]; ok {
		t.Fatal("did not expect include_examples argument when query param is omitted")
	}
}

func TestHandleThreadSummary_ReturnsExamplesWhenRequested(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"summarize_thread": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ThreadSummaryResponse{
				ThreadID: args["thread_id"].(string),
				Summary: agentmail.ThreadSummary{
					ThreadID:     args["thread_id"].(string),
					Participants: []string{"BlueLake"},
				},
				Examples: []agentmail.InboxMessage{
					{ID: 7, Subject: "Example"},
				},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/threads/TKT-123/summary?include_examples=true", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "TKT-123")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleThreadSummary(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success  bool                     `json:"success"`
		Summary  agentmail.ThreadSummary  `json:"summary"`
		Examples []agentmail.InboxMessage `json:"examples"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	if len(resp.Examples) != 1 {
		t.Fatalf("len(examples) = %d, want 1", len(resp.Examples))
	}
	if resp.Examples[0].Subject != "Example" {
		t.Fatalf("examples[0].subject = %q, want Example", resp.Examples[0].Subject)
	}
}

func TestHandleMarkMessageRead_DoesNotPublishEventWhenReadFalse(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)
	srv.mailClient = newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"mark_message_read": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.MessageReadResult{
				MessageID: 42,
				Read:      false,
			}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/read?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleMarkMessageRead(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	select {
	case event := <-srv.wsHub.broadcast:
		t.Fatalf("unexpected mail.read event published: %+v", event)
	default:
	}
}

func TestHandleAckMessage_DoesNotPublishEventWhenAckFalse(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)
	srv.mailClient = newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"acknowledge_message": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.MessageAckResult{
				MessageID:    42,
				Acknowledged: false,
			}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/messages/42/ack?agent_name=BlueLake", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleAckMessage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	select {
	case event := <-srv.wsHub.broadcast:
		t.Fatalf("unexpected mail.acknowledged event published: %+v", event)
	default:
	}
}

func TestHandleListMailProjects_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/projects", nil)

	srv.handleListMailProjects(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestHandleCreateMailAgent_InvalidRequest(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"register_agent": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32602,
				Message: "invalid params: name must be adjective+noun",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/agents", strings.NewReader(`{"program":"claude-code","model":"opus-4.5","name":"bad-name"}`))

	srv.handleCreateMailAgent(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeBadRequest {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeBadRequest)
	}
}

func TestHandleCreateMailAgent_TransientBusy(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"register_agent": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "resource temporarily busy",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/agents", strings.NewReader(`{"program":"claude-code","model":"opus-4.5","name":"BlueLake"}`))

	srv.handleCreateMailAgent(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeServiceUnavail {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeServiceUnavail)
	}
}

func TestHandleMailInbox_AgentNotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "agent not registered in project",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=BlueLake", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeAgentNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeAgentNotFound)
	}
}

func TestHandleMailInbox_DoesNotEmitMailReceivedEvent(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"fetch_inbox": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return []agentmail.InboxMessage{
				{ID: 1, Subject: "Hello", From: "BlueLake", Importance: "normal", Kind: "to"},
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient
	srv.wsHub = NewWSHub()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mail/inbox?agent_name=GreenStone", nil)

	srv.handleMailInbox(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := len(srv.wsHub.broadcast); got != 0 {
		t.Fatalf("expected inbox reads to emit no mail event, found %d queued events", got)
	}
}

func TestHandleRequestContact_ReturnsLinkAndExpiry(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-22T12:34:56Z"
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"request_contact": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ContactRequestResult{
				Status: "pending",
				Link: &agentmail.ContactLink{
					FromAgent: "BlueLake",
					ToAgent:   "RedStone",
					Status:    "pending",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/request", strings.NewReader(`{"from_agent":"BlueLake","to_agent":"RedStone","reason":"coordination"}`))

	srv.handleRequestContact(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "pending" {
		t.Fatalf("status = %v, want pending", resp["status"])
	}
	if resp["expires_ts"] != expiresAt {
		t.Fatalf("expires_ts = %v, want %s", resp["expires_ts"], expiresAt)
	}
	link, ok := resp["link"].(map[string]interface{})
	if !ok {
		t.Fatalf("link = %#v, want object", resp["link"])
	}
	if link["from_agent"] != "BlueLake" || link["to_agent"] != "RedStone" {
		t.Fatalf("unexpected link payload: %#v", link)
	}
}

func TestHandleRequestContact_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/request", strings.NewReader(`{"from_agent":"BlueLake","to_agent":"RedStone"}`))

	srv.handleRequestContact(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestHandleRequestContact_AgentNotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"request_contact": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "agent not registered: RedStone",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/request", strings.NewReader(`{"from_agent":"BlueLake","to_agent":"RedStone"}`))

	srv.handleRequestContact(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeAgentNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeAgentNotFound)
	}
}

func TestHandleRespondContact_NotImplemented(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/respond", strings.NewReader(`{"to_agent":"BlueLake","from_agent":"RedStone","accept":true}`))

	srv.handleRespondContact(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestHandleRespondContact_ReturnsStatus(t *testing.T) {
	t.Parallel()

	expiresAt := "2026-03-23T00:00:00Z"
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"respond_contact": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ContactRespondResult{
				Status: "approved",
				Link: &agentmail.ContactLink{
					FromAgent: "RedStone",
					ToAgent:   "BlueLake",
					Status:    "approved",
				},
				ExpiresTS: &expiresAt,
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/respond", strings.NewReader(`{"to_agent":"BlueLake","from_agent":"RedStone","accept":true}`))

	srv.handleRespondContact(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["status"] != "approved" {
		t.Fatalf("status = %v, want approved", resp["status"])
	}
	if resp["expires_ts"] != expiresAt {
		t.Fatalf("expires_ts = %v, want %s", resp["expires_ts"], expiresAt)
	}
	link, ok := resp["link"].(map[string]interface{})
	if !ok {
		t.Fatalf("link = %#v, want object", resp["link"])
	}
	if link["from_agent"] != "RedStone" || link["to_agent"] != "BlueLake" {
		t.Fatalf("unexpected link payload: %#v", link)
	}
}

func TestHandleRespondContact_NotFound(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"respond_contact": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return nil, &agentmail.JSONRPCError{
				Code:    -32000,
				Message: "contact request not found",
			}
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mail/contacts/respond", strings.NewReader(`{"to_agent":"BlueLake","from_agent":"RedStone","accept":true}`))

	srv.handleRespondContact(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotFound)
	}
}

func TestHandleForceReleaseReservation_ReturnsMCPResultFields(t *testing.T) {
	setForceReleasePolicy(t, "auto")

	releasedAt := "2026-03-23T01:02:03Z"
	releasedTime, err := time.Parse(time.RFC3339, releasedAt)
	if err != nil {
		t.Fatalf("parse released_at: %v", err)
	}
	releasedFlexTime := agentmail.FlexTime{Time: releasedTime}
	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"force_release_file_reservation": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ForceReleaseResult{
				Success:        true,
				ReleasedAt:     &releasedFlexTime,
				PreviousHolder: "BlueLake",
				PathPattern:    "internal/serve/*",
				Notified:       false,
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/17/force-release", strings.NewReader(`{"agent_name":"RedStone","notify_previous":true}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "17")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleForceReleaseReservation(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["force_released"] != true {
		t.Fatalf("force_released = %#v, want true", resp["force_released"])
	}
	if resp["previous_holder"] != "BlueLake" {
		t.Fatalf("previous_holder = %#v, want BlueLake", resp["previous_holder"])
	}
	if resp["path_pattern"] != "internal/serve/*" {
		t.Fatalf("path_pattern = %#v, want internal/serve/*", resp["path_pattern"])
	}
	if resp["notified"] != false {
		t.Fatalf("notified = %#v, want false", resp["notified"])
	}
	if resp["released_at"] != releasedAt {
		t.Fatalf("released_at = %#v, want %s", resp["released_at"], releasedAt)
	}
}

func TestHandleForceReleaseReservation_DeniedReturnsConflict(t *testing.T) {
	setForceReleasePolicy(t, "auto")

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"force_release_file_reservation": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ForceReleaseResult{
				Success:        false,
				PreviousHolder: "BlueLake",
				PathPattern:    "internal/serve/*",
				Notified:       false,
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/17/force-release", strings.NewReader(`{"agent_name":"RedStone","notify_previous":true}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "17")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleForceReleaseReservation(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeConflict {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeConflict)
	}
	if resp.Details["previous_holder"] != "BlueLake" {
		t.Fatalf("previous_holder = %#v, want BlueLake", resp.Details["previous_holder"])
	}
	if resp.Details["path_pattern"] != "internal/serve/*" {
		t.Fatalf("path_pattern = %#v, want internal/serve/*", resp.Details["path_pattern"])
	}
}

// TestHandleForceReleaseReservation_PolicyGate: bd-2y2on — the HTTP surface
// must honor automation.force_release exactly like the CLI gate. "never"
// refuses outright; "approval" creates a durable review request after
// inspecting the lease, without calling force-release before approval.
func TestHandleForceReleaseReservation_PolicyGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		policy     string // "" = no policy file at all (default policy applies)
		wantSubstr string
	}{
		{name: "never_refuses", policy: "never", wantSubstr: "automation.force_release=never"},
		{name: "approval_fails_closed", policy: "approval", wantSubstr: "requires approval"},
		{name: "default_policy_fails_closed", policy: "", wantSubstr: "requires approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.policy == "" {
				// Hermetic empty HOME: LoadOrDefault falls back to
				// DefaultPolicy(), whose force_release is "approval".
				t.Setenv("HOME", t.TempDir())
			} else {
				setForceReleasePolicy(t, tc.policy)
			}

			// A mail client whose transport fails the test if the handler
			// ever consults Agent Mail past a refusing gate.
			mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
				"list_file_reservations": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
					return []agentmail.FileReservation{{ID: 17, AgentName: "BlueLake", PathPattern: "internal/serve/*"}}, nil
				},
				"force_release_file_reservation": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
					t.Error("gate bypassed: force_release_file_reservation was called")
					return agentmail.ForceReleaseResult{Success: true}, nil
				},
			})

			srv, _ := setupTestServer(t)
			srv.projectDir = t.TempDir()
			srv.mailClient = mailClient

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/17/force-release", strings.NewReader(`{"agent_name":"RedStone"}`))
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", "17")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

			srv.handleForceReleaseReservation(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusForbidden, rec.Body.String())
			}
			var resp APIError
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.ErrorCode != ErrCodeForbidden {
				t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeForbidden)
			}
			if !strings.Contains(resp.Error, tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", resp.Error, tc.wantSubstr)
			}
		})
	}
}

func TestHandleRenewReservation_NotFoundOnZeroRenew(t *testing.T) {
	t.Parallel()

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = newReservationProjectClient(t, map[string]int{srv.projectDir: 1}, func(tool, _ string) {
		if tool == "renew_file_reservations" {
			t.Error("missing reservation was sent for renewal")
		}
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/reservations/42/renew", strings.NewReader(`{"agent_name":"BlueLake","extend_seconds":900}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "42")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))

	srv.handleRenewReservation(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp APIError
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ErrorCode != ErrCodeNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, ErrCodeNotFound)
	}
}

func TestHandleSetContactPolicy_ReturnsMCPResultFields(t *testing.T) {
	t.Parallel()

	mailClient := newMockAgentMailMCPClient(t, map[string]func(map[string]interface{}) (interface{}, *agentmail.JSONRPCError){
		"set_contact_policy": func(args map[string]interface{}) (interface{}, *agentmail.JSONRPCError) {
			return agentmail.ContactPolicyResult{
				AgentName: "BlueLake",
				Policy:    "contacts_only",
			}, nil
		},
	})

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	srv.mailClient = mailClient

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/mail/contacts/policy", strings.NewReader(`{"agent_name":"BlueLake","policy":"open"}`))

	srv.handleSetContactPolicy(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["agent_name"] != "BlueLake" {
		t.Fatalf("agent_name = %#v, want BlueLake", resp["agent_name"])
	}
	if resp["policy"] != "contacts_only" {
		t.Fatalf("policy = %#v, want contacts_only", resp["policy"])
	}
}

func TestParseAuthMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw     string
		expect  AuthMode
		wantErr bool
	}{
		{"", AuthModeLocal, false},
		{"local", AuthModeLocal, false},
		{"LOCAL", AuthModeLocal, false},
		{"api_key", AuthModeAPIKey, false},
		{"oidc", AuthModeOIDC, false},
		{"mtls", AuthModeMTLS, false},
		{"invalid", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			mode, err := ParseAuthMode(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tt.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tt.raw, err)
			}
			if mode != tt.expect {
				t.Fatalf("ParseAuthMode(%q) = %q, want %q", tt.raw, mode, tt.expect)
			}
		})
	}
}

func TestDefaultLocalOrigins(t *testing.T) {
	t.Parallel()
	origins := defaultLocalOrigins()
	if len(origins) == 0 {
		t.Fatal("expected defaultLocalOrigins to return entries")
	}
	want := []string{
		"http://localhost",
		"http://127.0.0.1",
		"http://[::1]",
		"https://localhost",
		"https://127.0.0.1",
		"https://[::1]",
	}
	for _, expected := range want {
		found := false
		for _, origin := range origins {
			if origin == expected {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing default origin %q", expected)
		}
	}
}

func TestHealthEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	srv.handleHealth(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	if resp["status"] != "healthy" {
		t.Error("Expected status=healthy")
	}
}

func TestHealthEndpointMethodNotAllowed(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	rec := httptest.NewRecorder()

	srv.handleHealth(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestSessionsEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	rec := httptest.NewRecorder()

	srv.handleSessions(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	if _, ok := resp["sessions"]; !ok {
		t.Error("Expected sessions field")
	}
}

func TestHandleListBeadsStub(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-1")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/beads", nil)
	rec := httptest.NewRecorder()
	srv.handleListBeads(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(resp["count"].(float64)); got != 1 {
		t.Fatalf("count=%d, want 1", got)
	}
}

func TestHandleListBeadsStubWithLabelFilter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-1")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/beads?label=api", nil)
	rec := httptest.NewRecorder()
	srv.handleListBeads(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(resp["count"].(float64)); got != 1 {
		t.Fatalf("count=%d, want 1", got)
	}
}

func TestHandleCreateBeadSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-2")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/beads", strings.NewReader(`{"title":"Test bead","priority":"P2","labels":["api","triaged"],"blocked_by":["bd-dep"]}`))
	rec := httptest.NewRecorder()
	srv.handleCreateBead(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusCreated)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if _, ok := resp["bead"]; !ok {
		t.Fatalf("missing bead in response")
	}
	bead, ok := resp["bead"].(map[string]interface{})
	if !ok {
		t.Fatalf("bead payload type = %T, want object", resp["bead"])
	}
	if bead["id"] != "bd-2" {
		t.Fatalf("bead id = %v, want %q", bead["id"], "bd-2")
	}
}

func TestHandleBeadsStatsAndReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-3")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	statsReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/stats", nil)
	statsRec := httptest.NewRecorder()
	srv.handleBeadsStats(statsRec, statsReq)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("stats status=%d, want %d", statsRec.Code, http.StatusOK)
	}
	var statsResp map[string]interface{}
	if err := json.NewDecoder(statsRec.Body).Decode(&statsResp); err != nil {
		t.Fatalf("decode stats response: %v", err)
	}
	if _, ok := statsResp["stats"]; !ok {
		t.Fatalf("missing stats in response")
	}

	readyReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/ready", nil)
	readyRec := httptest.NewRecorder()
	srv.handleBeadsReady(readyRec, readyReq)
	if readyRec.Code != http.StatusOK {
		t.Fatalf("ready status=%d, want %d", readyRec.Code, http.StatusOK)
	}
	var readyResp map[string]interface{}
	if err := json.NewDecoder(readyRec.Body).Decode(&readyResp); err != nil {
		t.Fatalf("decode ready response: %v", err)
	}
	if got := int(readyResp["count"].(float64)); got != 0 {
		t.Fatalf("ready count=%d, want 0", got)
	}
}

func TestHandleBeadsBlockedAndInProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-4")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	blockedReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/blocked", nil)
	blockedRec := httptest.NewRecorder()
	srv.handleBeadsBlocked(blockedRec, blockedReq)
	if blockedRec.Code != http.StatusOK {
		t.Fatalf("blocked status=%d, want %d", blockedRec.Code, http.StatusOK)
	}
	var blockedResp map[string]interface{}
	if err := json.NewDecoder(blockedRec.Body).Decode(&blockedResp); err != nil {
		t.Fatalf("decode blocked response: %v", err)
	}
	if got := int(blockedResp["count"].(float64)); got != 0 {
		t.Fatalf("blocked count=%d, want 0", got)
	}

	inProgressReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/in-progress", nil)
	inProgressRec := httptest.NewRecorder()
	srv.handleBeadsInProgress(inProgressRec, inProgressReq)
	if inProgressRec.Code != http.StatusOK {
		t.Fatalf("in-progress status=%d, want %d", inProgressRec.Code, http.StatusOK)
	}
	var inProgressResp map[string]interface{}
	if err := json.NewDecoder(inProgressRec.Body).Decode(&inProgressResp); err != nil {
		t.Fatalf("decode in-progress response: %v", err)
	}
	if got := int(inProgressResp["count"].(float64)); got != 1 {
		t.Fatalf("in-progress count=%d, want 1", got)
	}
}

func TestHandleGetUpdateCloseClaimBead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-5")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(srv.projectDir, ".beads"), 0o700); err != nil {
		t.Fatalf("create local Beads workspace: %v", err)
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/bd-5", nil)
	getCtx := chi.NewRouteContext()
	getCtx.URLParams.Add("id", "bd-5")
	getReq = getReq.WithContext(context.WithValue(getReq.Context(), chi.RouteCtxKey, getCtx))
	getRec := httptest.NewRecorder()
	srv.handleGetBead(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get status=%d, want %d", getRec.Code, http.StatusOK)
	}
	var getResp map[string]interface{}
	if err := json.NewDecoder(getRec.Body).Decode(&getResp); err != nil {
		t.Fatalf("decode get response: %v", err)
	}
	bead, ok := getResp["bead"].(map[string]interface{})
	if !ok {
		t.Fatalf("get bead payload type = %T, want object", getResp["bead"])
	}
	if bead["id"] != "bd-5" {
		t.Fatalf("get bead id = %v, want %q", bead["id"], "bd-5")
	}

	updateReq := httptest.NewRequest(http.MethodPatch, "/api/v1/beads/bd-5", strings.NewReader(`{"title":"Updated","labels":["api","triaged"]}`))
	upCtx := chi.NewRouteContext()
	upCtx.URLParams.Add("id", "bd-5")
	updateReq = updateReq.WithContext(context.WithValue(updateReq.Context(), chi.RouteCtxKey, upCtx))
	updateRec := httptest.NewRecorder()
	srv.handleUpdateBead(updateRec, updateReq)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("update status=%d, want %d", updateRec.Code, http.StatusOK)
	}
	var updateResp map[string]interface{}
	if err := json.NewDecoder(updateRec.Body).Decode(&updateResp); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	updatedBead, ok := updateResp["bead"].(map[string]interface{})
	if !ok {
		t.Fatalf("update bead payload type = %T, want object", updateResp["bead"])
	}
	if updatedBead["title"] != "Updated" {
		t.Fatalf("updated bead title = %v, want %q", updatedBead["title"], "Updated")
	}

	closeReq := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-5/close", nil)
	closeCtx := chi.NewRouteContext()
	closeCtx.URLParams.Add("id", "bd-5")
	closeReq = closeReq.WithContext(context.WithValue(closeReq.Context(), chi.RouteCtxKey, closeCtx))
	closeRec := httptest.NewRecorder()
	srv.handleCloseBead(closeRec, closeReq)
	if closeRec.Code != http.StatusOK {
		t.Fatalf("close status=%d, want %d", closeRec.Code, http.StatusOK)
	}

	claimReq := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-5/claim", strings.NewReader(`{"assignee":"tester"}`))
	claimCtx := chi.NewRouteContext()
	claimCtx.URLParams.Add("id", "bd-5")
	claimReq = claimReq.WithContext(context.WithValue(claimReq.Context(), chi.RouteCtxKey, claimCtx))
	claimRec := httptest.NewRecorder()
	srv.handleClaimBead(claimRec, claimReq)
	if claimRec.Code != http.StatusOK {
		t.Fatalf("claim status=%d, want %d", claimRec.Code, http.StatusOK)
	}
}

func TestHandleClaimBeadBindsSelectedOrDefaultProject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	for _, test := range []struct {
		name     string
		explicit bool
		missing  bool
		canceled bool
	}{
		{name: "unscoped server discovers cwd project"},
		{name: "explicit project ignores foreign cwd and database", explicit: true},
		{name: "explicit missing tracker cannot use parent", explicit: true, missing: true},
		{name: "canceled discovery cannot claim", canceled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv, _ := setupTestServer(t)
			project, foreign := t.TempDir(), t.TempDir()
			for _, dir := range []string{project, foreign} {
				if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			child := filepath.Join(project, "child")
			if err := os.Mkdir(child, 0o700); err != nil {
				t.Fatal(err)
			}
			srv.projectDir = ""
			t.Chdir(child)
			if test.explicit {
				srv.projectDir = project
				t.Chdir(foreign)
			}
			if test.missing {
				srv.projectDir = child
			}
			t.Setenv("BEADS_DIR", filepath.Join(foreign, ".beads"))
			t.Setenv("BEADS_DB", filepath.Join(foreign, ".beads", "beads.db"))
			calls := filepath.Join(t.TempDir(), "claims")
			t.Setenv("NTM_TEST_CLAIM_SCOPE", calls)
			bin := t.TempDir()
			const script = `#!/bin/sh
printf '%s\n%s\n%s\n' "$PWD" "$BEADS_DIR" "$*" > "$NTM_TEST_CLAIM_SCOPE"
if [ -n "${BEADS_DB:-}" ]; then
  echo 'inherited foreign database reached claim' >&2
  exit 1
fi
case "$*" in
  '--lock-timeout 5000 update bd-scope --claim --actor ScopeActor --json') ;;
  *) echo 'unexpected claim command' >&2; exit 2 ;;
esac
printf '[{"id":"bd-scope","title":"selected project","status":"in_progress"}]\n'
`
			if err := os.WriteFile(filepath.Join(bin, "br"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-scope/claim", strings.NewReader(`{"assignee":"ScopeActor"}`))
			route := chi.NewRouteContext()
			route.URLParams.Add("id", "bd-scope")
			ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
			if test.canceled {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			req = req.WithContext(ctx)
			rec := httptest.NewRecorder()
			srv.handleClaimBead(rec, req)
			if test.missing || test.canceled {
				if rec.Code < http.StatusBadRequest {
					t.Fatalf("unverified claim succeeded: status=%d body=%s", rec.Code, rec.Body.String())
				}
				if _, err := os.Stat(calls); !os.IsNotExist(err) {
					t.Fatalf("unverified claim reached br: %v", err)
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
			}
			canonical, err := filepath.EvalSymlinks(project)
			if err != nil {
				t.Fatal(err)
			}
			commands, err := os.ReadFile(calls)
			want := canonical + "\n" + filepath.Join(canonical, ".beads") + "\n--lock-timeout 5000 update bd-scope --claim --actor ScopeActor --json\n"
			if err != nil || string(commands) != want {
				t.Fatalf("claim scope=%q err=%v, want %q", commands, err, want)
			}
			if !test.explicit && srv.projectDirSnapshot() != "" {
				t.Fatalf("request changed unscoped server default to %q", srv.projectDirSnapshot())
			}
		})
	}
}

func TestCloseBeadAsyncEndpointIsQueryableAndIdempotent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-async")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 8, HeartbeatInterval: 0})
	previousFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(previousFeed)
		feed.Stop()
	})

	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-async/close?async=true", nil)
		req.Header.Set("Idempotency-Key", "async-close-bd-async")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	first := request()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first async close status=%d, want %d: %s", first.Code, http.StatusAccepted, first.Body.String())
	}
	var firstResponse map[string]interface{}
	if err := json.NewDecoder(first.Body).Decode(&firstResponse); err != nil {
		t.Fatalf("decode first async close response: %v", err)
	}
	jobPayload, ok := firstResponse["job"].(map[string]interface{})
	if !ok {
		t.Fatalf("job payload=%T, want object", firstResponse["job"])
	}
	jobID, _ := jobPayload["id"].(string)
	if jobID == "" {
		t.Fatal("async close response omitted job ID")
	}

	deadline := time.Now().Add(time.Second)
	for {
		job := srv.jobStore.Get(jobID)
		if job != nil && (job.Status == JobStatusCompleted || job.Status == JobStatusFailed) {
			if job.Status != JobStatusCompleted {
				t.Fatalf("async close job status=%q, error=%q", job.Status, job.Error)
			}
			if job.Result["bead_id"] != "bd-async" || job.Result["closed"] != true {
				t.Fatalf("async close job result=%#v", job.Result)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("async close job did not reach a terminal state")
		}
		time.Sleep(10 * time.Millisecond)
	}

	replay := request()
	if replay.Code != http.StatusAccepted {
		t.Fatalf("idempotent replay status=%d, want %d: %s", replay.Code, http.StatusAccepted, replay.Body.String())
	}
	if replay.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("idempotent replay header=%q, want true", replay.Header().Get("X-Idempotent-Replay"))
	}
	var replayResponse map[string]interface{}
	if err := json.NewDecoder(replay.Body).Decode(&replayResponse); err != nil {
		t.Fatalf("decode replay response: %v", err)
	}
	replayJob, ok := replayResponse["job"].(map[string]interface{})
	if !ok || replayJob["id"] != jobID {
		t.Fatalf("replay job=%#v, want original ID %q", replayResponse["job"], jobID)
	}
	if jobs := srv.jobStore.List(); len(jobs) != 1 {
		t.Fatalf("jobs=%d, want one queued close", len(jobs))
	}
	attentionEvents, _, err := feed.Replay(0, 8)
	if err != nil {
		t.Fatalf("replay attention events: %v", err)
	}
	if len(attentionEvents) != 1 || attentionEvents[0].Type != robot.EventTypeBeadClosed ||
		attentionEvents[0].Details["job_id"] != jobID {
		t.Fatalf("async close attention events=%#v", attentionEvents)
	}
}

func TestCloseBeadAsyncJobReportsFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-failure")
	t.Setenv("NTM_STUB_BR_CLOSE_FAIL", "1")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-failure/close?async=true", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("async close status=%d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body.String())
	}

	var response map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
		t.Fatalf("decode async close response: %v", err)
	}
	job, ok := response["job"].(map[string]interface{})
	if !ok {
		t.Fatalf("job payload=%T, want object", response["job"])
	}
	jobID, _ := job["id"].(string)

	deadline := time.Now().Add(time.Second)
	for {
		stored := srv.jobStore.Get(jobID)
		if stored != nil && (stored.Status == JobStatusCompleted || stored.Status == JobStatusFailed) {
			if stored.Status != JobStatusFailed || stored.Error == "" {
				t.Fatalf("async failure job=%+v, want failed with error", stored)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed async close job did not reach a terminal state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHandleListAddRemoveBeadDepsWithStubBr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-7")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/beads/bd-7/deps", nil)
	listCtx := chi.NewRouteContext()
	listCtx.URLParams.Add("id", "bd-7")
	listReq = listReq.WithContext(context.WithValue(listReq.Context(), chi.RouteCtxKey, listCtx))
	listRec := httptest.NewRecorder()
	srv.handleListBeadDeps(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list deps status=%d, want %d", listRec.Code, http.StatusOK)
	}
	var listResp map[string]interface{}
	if err := json.NewDecoder(listRec.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode list deps response: %v", err)
	}
	deps, ok := listResp["dependencies"].([]interface{})
	if !ok || len(deps) != 1 {
		t.Fatalf("dependencies payload = %#v, want single dependency row", listResp["dependencies"])
	}

	addReq := httptest.NewRequest(http.MethodPost, "/api/v1/beads/bd-7/deps", strings.NewReader(`{"blocked_by":"bd-dep"}`))
	addCtx := chi.NewRouteContext()
	addCtx.URLParams.Add("id", "bd-7")
	addReq = addReq.WithContext(context.WithValue(addReq.Context(), chi.RouteCtxKey, addCtx))
	addRec := httptest.NewRecorder()
	srv.handleAddBeadDep(addRec, addReq)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("add dep status=%d, want %d", addRec.Code, http.StatusCreated)
	}

	removeReq := httptest.NewRequest(http.MethodDelete, "/api/v1/beads/bd-7/deps/bd-dep", nil)
	removeCtx := chi.NewRouteContext()
	removeCtx.URLParams.Add("id", "bd-7")
	removeCtx.URLParams.Add("depId", "bd-dep")
	removeReq = removeReq.WithContext(context.WithValue(removeReq.Context(), chi.RouteCtxKey, removeCtx))
	removeRec := httptest.NewRecorder()
	srv.handleRemoveBeadDep(removeRec, removeReq)
	if removeRec.Code != http.StatusOK {
		t.Fatalf("remove dep status=%d, want %d", removeRec.Code, http.StatusOK)
	}
}

func TestHandleBeadsSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}
	writeStubBr(t, "bd-6")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	syncReq := httptest.NewRequest(http.MethodPost, "/api/v1/beads/sync", nil)
	syncRec := httptest.NewRecorder()
	srv.handleBeadsSync(syncRec, syncReq)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("sync status=%d, want %d", syncRec.Code, http.StatusOK)
	}
}

func TestSessionsEndpointNoStore(t *testing.T) {
	t.Parallel()
	srv := New(Config{})

	req := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	rec := httptest.NewRecorder()

	srv.handleSessions(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestSessionEndpointNotFound(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/sessions/nonexistent", nil)
	rec := httptest.NewRecorder()

	srv.handleSession(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestSessionEndpointMissingID(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/sessions/", nil)
	rec := httptest.NewRecorder()

	srv.handleSession(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestRobotStatusEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()

	req := httptest.NewRequest(http.MethodGet, "/api/robot/status", nil)
	rec := httptest.NewRecorder()

	srv.handleRobotStatus(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
}

func TestKernelCommandsEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/kernel/commands", nil)
	rec := httptest.NewRecorder()

	srv.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Success  bool `json:"success"`
		Count    int  `json:"count"`
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if !resp.Success {
		t.Fatal("Expected success=true")
	}
	if resp.Count != len(resp.Commands) {
		t.Fatalf("Count = %d, want len(commands)=%d", resp.Count, len(resp.Commands))
	}

	expected := kernel.List()
	if resp.Count != len(expected) {
		t.Fatalf("Count = %d, want %d", resp.Count, len(expected))
	}
	for i, cmd := range expected {
		if i >= len(resp.Commands) {
			t.Fatalf("missing command at index %d", i)
		}
		if resp.Commands[i].Name != cmd.Name {
			t.Fatalf("Command[%d] = %q, want %q", i, resp.Commands[i].Name, cmd.Name)
		}
	}
}

func TestRobotHealthEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/robot/health", nil)
	rec := httptest.NewRecorder()

	srv.handleRobotHealth(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestSessionEventsEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// Publish an event
	srv.eventBus.Publish(events.BaseEvent{
		Type:      "test_event",
		Timestamp: time.Now().UTC(),
		Session:   "test-session",
	})

	// Give event time to be recorded
	time.Sleep(10 * time.Millisecond)

	req := httptest.NewRequest(http.MethodGet, "/api/sessions/test-session/events", nil)
	rec := httptest.NewRecorder()

	srv.handleSessionEvents(rec, req, "test-session")

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
}

func TestSSEClientManagement(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	ch := make(chan events.BusEvent, 10)
	srv.addSSEClient(ch)

	srv.sseClientsMu.RLock()
	clientCount := len(srv.sseClients)
	srv.sseClientsMu.RUnlock()

	if clientCount != 1 {
		t.Errorf("Client count = %d, want 1", clientCount)
	}

	srv.removeSSEClient(ch)

	srv.sseClientsMu.RLock()
	clientCount = len(srv.sseClients)
	srv.sseClientsMu.RUnlock()

	if clientCount != 0 {
		t.Errorf("Client count = %d, want 0 after removal", clientCount)
	}
}

func TestBroadcastEvent(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	ch := make(chan events.BusEvent, 10)
	srv.addSSEClient(ch)
	defer srv.removeSSEClient(ch)

	testEvent := events.BaseEvent{
		Type:      "broadcast_test",
		Timestamp: time.Now().UTC(),
		Session:   "test",
	}

	srv.broadcastEvent(testEvent)

	select {
	case e := <-ch:
		if e.EventType() != "broadcast_test" {
			t.Errorf("Event type = %s, want broadcast_test", e.EventType())
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("Timeout waiting for broadcast")
	}
}

func TestEventStreamSSE(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// Create a request with a cancelable context
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx)
	flushed := make(chan struct{}, 1)
	rec := &sseTestRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		onFlush: func() {
			select {
			case flushed <- struct{}{}:
			default:
			}
		},
	}

	// Start the handler in a goroutine
	done := make(chan struct{})
	go func() {
		srv.handleEventStream(rec, req)
		close(done)
	}()

	// Wait deterministically for the initial connected event flush
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Timed out waiting for initial SSE event flush")
	}

	// Cancel to end the request
	cancel()

	// Wait for handler to complete
	select {
	case <-done:
		// OK
	case <-time.After(5 * time.Second):
		t.Error("Handler did not complete after context cancel")
	}

	// Check headers
	contentType := rec.Header().Get("Content-Type")
	if contentType != "text/event-stream" {
		t.Errorf("Content-Type = %s, want text/event-stream", contentType)
	}

	// Check for connected event
	body, _ := io.ReadAll(rec.Body)
	if len(body) == 0 {
		t.Error("Expected some output from SSE stream")
	}
}

type sseTestRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (r *sseTestRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if r.onFlush != nil {
		r.onFlush()
	}
}

type sseTestFrame struct {
	id    string
	event string
	data  json.RawMessage
}

func readSSETestFrames(t *testing.T, body string) []sseTestFrame {
	t.Helper()
	var frames []sseTestFrame
	for _, record := range strings.Split(body, "\n\n") {
		if record == "" {
			continue
		}
		lines := strings.Split(record, "\n")
		id := ""
		if len(lines) == 3 && strings.HasPrefix(lines[2], "id: ") {
			id = strings.TrimPrefix(lines[2], "id: ")
			parsed, err := strconv.ParseInt(id, 10, 64)
			if err != nil || parsed < 0 {
				t.Fatalf("invalid SSE cursor %q", id)
			}
			lines = lines[:2]
		}
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatal("invalid SSE frame boundaries")
		}
		data := json.RawMessage(strings.TrimPrefix(lines[1], "data: "))
		if !json.Valid(data) {
			t.Fatal("SSE frame contains invalid JSON")
		}
		frames = append(frames, sseTestFrame{id: id, event: strings.TrimPrefix(lines[0], "event: "), data: data})
	}
	return frames
}

func newRedactionTestAttentionFeed(t *testing.T) *robot.AttentionFeed {
	t.Helper()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 8, RetentionPeriod: time.Hour})
	previous := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(previous)
		feed.Stop()
	})
	return feed
}

func TestSSEFrameRedactionModesPreserveExactJSONAndSource(t *testing.T) {
	t.Parallel()
	provider := "sk-" + strings.Repeat("x", 48)
	token := strings.Repeat("q", 32)
	for _, mode := range []redaction.Mode{redaction.ModeOff, redaction.ModeWarn, redaction.ModeRedact, redaction.ModeBlock} {
		t.Run(string(mode), func(t *testing.T) {
			s := &Server{redactionCfg: &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: mode}}}
			payload := map[string]any{
				"cursor":  json.Number("9007199254740993"),
				"items":   []any{},
				"summary": "ordinary context",
				"details": map[string]any{
					"api_token": token,
					"nested":    []any{map[string]any{"message": provider}},
				},
			}
			original, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			if err := s.writeSSEEvent(rec, "attention", payload); err != nil {
				t.Fatalf("writeSSEEvent: %v", err)
			}
			frames := readSSETestFrames(t, rec.Body.String())
			if len(frames) != 1 || frames[0].event != "attention" {
				t.Fatal("event routing or frame count changed")
			}
			var decoded map[string]json.RawMessage
			if err := json.Unmarshal(frames[0].data, &decoded); err != nil {
				t.Fatal(err)
			}
			if string(decoded["cursor"]) != "9007199254740993" || string(decoded["items"]) != "[]" || string(decoded["summary"]) != `"ordinary context"` {
				t.Fatal("redaction changed exact cursors, empty arrays, or safe context")
			}
			if mode == redaction.ModeRedact || mode == redaction.ModeBlock {
				if strings.Contains(rec.Body.String(), provider) || strings.Contains(rec.Body.String(), token) || !strings.Contains(rec.Body.String(), "[REDACTED:") {
					t.Fatal("enforcing mode disclosed sensitive SSE data")
				}
			} else if !bytes.Equal(frames[0].data, original) {
				t.Fatal("off/warn mode changed the serialized payload")
			}
			after, err := json.Marshal(payload)
			if err != nil || !bytes.Equal(after, original) {
				t.Fatal("output redaction mutated its source object")
			}
		})
	}
}

type ssePrivateMarshalError string

func (value ssePrivateMarshalError) MarshalJSON() ([]byte, error) {
	return nil, errors.New(string(value))
}

func TestSSEFrameRefusesUnsafeOutputWithoutPartialWritesOrSecretDiagnostics(t *testing.T) {
	secret := "sk-" + strings.Repeat("z", 48)
	for _, tc := range []struct {
		name    string
		event   string
		payload any
		cfg     redaction.Config
	}{
		{name: "sensitive routing label", event: secret, payload: map[string]string{"message": "safe"}},
		{name: "injected frame boundary", event: "attention\ndata: " + secret, payload: map[string]string{"message": "safe"}},
		{name: "private marshaler error", event: "attention", payload: ssePrivateMarshalError(secret)},
		{name: "unsafe structural rewrite", event: "attention", payload: map[string]int{"count": 1234567890}, cfg: redaction.Config{ExtraPatterns: map[redaction.Category][]string{"TEST_CUSTOM": {`1234567890`}}}},
		{name: "oversized frame", event: "attention", payload: strings.Repeat("a", sseMaxFrameBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			tc.cfg.Mode = redaction.ModeRedact
			s := &Server{redactionCfg: &RedactionConfig{Enabled: true, Config: tc.cfg}}
			rec := httptest.NewRecorder()
			err := s.writeSSEEvent(rec, tc.event, tc.payload)
			if err == nil || rec.Body.Len() != 0 {
				t.Fatal("unsafe event was not refused before any frame bytes were written")
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(logs.String(), secret) {
				t.Fatal("SSE refusal disclosed private source data in diagnostics")
			}
		})
	}
}

func TestEventStreamSSERedactsMetadataAndRefusesSensitiveRouting(t *testing.T) {
	t.Parallel()
	secret := "sk-" + strings.Repeat("y", 48)
	for _, mode := range []redaction.Mode{redaction.ModeRedact, redaction.ModeBlock} {
		for _, sensitiveType := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sensitive_type_%t", mode, sensitiveType), func(t *testing.T) {
				s := New(Config{Redaction: &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: mode}}})
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
				event := events.BaseEvent{Type: "agent.started", Session: secret, Timestamp: time.Now().UTC()}
				if sensitiveType {
					event.Type = secret
				}
				published := false
				rec.onFlush = func() {
					if !published {
						published = true
						s.broadcastEvent(event)
					} else {
						cancel()
					}
				}
				s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
				if ctx.Err() == context.DeadlineExceeded {
					t.Fatal("stream did not terminate after its last deliverable frame")
				}
				frames := readSSETestFrames(t, rec.Body.String())
				wantFrames := 2
				if sensitiveType {
					wantFrames = 1
				}
				if len(frames) != wantFrames || frames[0].event != "connected" || strings.Contains(rec.Body.String(), secret) {
					t.Fatal("legacy SSE disclosed metadata or changed safe frame boundaries")
				}
				if !sensitiveType && (frames[1].event != "agent.started" || !strings.Contains(string(frames[1].data), "[REDACTED:")) {
					t.Fatal("safe event type or redacted session metadata was lost")
				}
				if event.Session != secret {
					t.Fatal("streaming mutated the source event")
				}
			})
		}
	}
}

func TestAttentionStreamSSERedactsReplayLiveAndUpdatedPolicy(t *testing.T) {
	secret := "sk-" + strings.Repeat("v", 48)
	token := strings.Repeat("p", 32)
	for _, initialMode := range []redaction.Mode{redaction.ModeRedact, redaction.ModeBlock, redaction.ModeOff} {
		t.Run(string(initialMode), func(t *testing.T) {
			feed := newRedactionTestAttentionFeed(t)
			replay := feed.PublishMailPending("/project", "sender", "receiver", "replay "+secret, 1, "thread")
			s := New(Config{Redaction: &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: initialMode}}})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
			published := false
			rec.onFlush = func() {
				if !published {
					published = true
					if initialMode == redaction.ModeOff {
						s.mu.Lock()
						s.redactionCfg = &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: redaction.ModeBlock}}
						s.mu.Unlock()
					}
					feed.Append(robot.AttentionEvent{Category: robot.EventCategoryAlert, Summary: "live " + secret, Details: map[string]any{"api_token": token}})
				}
				if strings.Count(rec.Body.String(), "event: attention\n") == 2 {
					cancel()
				}
			}
			s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat=0", nil).WithContext(ctx))
			if ctx.Err() == context.DeadlineExceeded {
				t.Fatal("stream did not deliver replay and queued live events")
			}
			frames := readSSETestFrames(t, rec.Body.String())
			if len(frames) != 3 || frames[0].event != "connected" || frames[1].event != "attention" || frames[2].event != "attention" {
				t.Fatal("connection/replay/live frame sequence changed")
			}
			if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), token) {
				t.Fatal("SSE replay or live data escaped the current output policy")
			}
			for i, frame := range frames[1:] {
				var delivered robot.AttentionEvent
				if err := json.Unmarshal(frame.data, &delivered); err != nil {
					t.Fatal(err)
				}
				if delivered.Cursor != replay.Cursor+int64(i) || !strings.Contains(delivered.Summary, "[REDACTED:") {
					t.Fatal("stream lost cursor identity or summary protection")
				}
			}
			stored, _, err := feed.Replay(0, 8)
			if err != nil || len(stored) != 2 || !strings.Contains(stored[0].Summary, secret) || stored[1].Details["api_token"] != token {
				t.Fatal("per-client redaction changed the shared feed")
			}
		})
	}
}

func TestAttentionStreamSSEProtectsHeartbeatDiagnostics(t *testing.T) {
	t.Parallel()
	s, store := setupTestServer(t)
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       16,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	s.attentionFeed = feed
	secret := "sk-" + strings.Repeat("h", 48)
	now := time.Now().UTC()
	if err := store.UpsertSourceHealth(&state.SourceHealth{SourceName: "mail", Available: true, Healthy: false, Reason: "service unavailable", LastErrorCode: secret, LastError: secret, LastCheckAt: now, ConsecutiveFailures: 1}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(s.attentionHeartbeatSourceSummary().degradedReasons, " "), secret) {
		t.Fatal("source-health fixture does not expose the sensitive diagnostic")
	}
	s.redactionCfg = &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: redaction.ModeBlock}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
	rec.onFlush = func() {
		if strings.Contains(rec.Body.String(), "event: heartbeat\n") {
			cancel()
		}
	}
	s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat=1", nil).WithContext(ctx))
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("heartbeat was not delivered")
	}
	frames := readSSETestFrames(t, rec.Body.String())
	if len(frames) != 2 || frames[1].event != "heartbeat" || strings.Contains(rec.Body.String(), secret) {
		t.Fatal("heartbeat diagnostics disclosed sensitive content")
	}
	var heartbeat struct {
		SourcesDegraded  int      `json:"sources_degraded"`
		DegradedReasons  []string `json:"degraded_reasons"`
		SubscriptionLive bool     `json:"subscription_active"`
	}
	if err := json.Unmarshal(frames[1].data, &heartbeat); err != nil {
		t.Fatal(err)
	}
	if heartbeat.SourcesDegraded != 1 || !heartbeat.SubscriptionLive || len(heartbeat.DegradedReasons) != 1 || !strings.Contains(heartbeat.DegradedReasons[0], "[REDACTED:") {
		t.Fatal("heartbeat lost its non-secret health diagnostics")
	}
}

func TestAttentionStreamSSETerminatesOnUnsafeLiveFrame(t *testing.T) {
	t.Parallel()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       16,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	s := New(Config{Redaction: &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: redaction.ModeRedact}}})
	s.attentionFeed = feed
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
	published := false
	rec.onFlush = func() {
		if !published {
			published = true
			feed.Append(robot.AttentionEvent{Summary: "undeliverable", Details: map[string]any{"value": ssePrivateMarshalError("private source failure")}})
			feed.Append(robot.AttentionEvent{Summary: "must not skip ahead"})
		}
	}
	s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat=0", nil).WithContext(ctx))
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("unsafe live frame was silently skipped instead of terminating the stream")
	}
	frames := readSSETestFrames(t, rec.Body.String())
	if len(frames) != 1 || frames[0].event != "connected" {
		t.Fatal("stream advanced past an unsafe event or emitted a partial frame")
	}
}

func TestAttentionSSEReplayRefusalPreservesLastDeliveredCursor(t *testing.T) {
	t.Parallel()
	const exactCursor int64 = 9007199254740993
	s := &Server{redactionCfg: &RedactionConfig{Enabled: true, Config: redaction.Config{Mode: redaction.ModeBlock}}}
	secret := "sk-" + strings.Repeat("r", 48)
	events := []robot.AttentionEvent{
		{Cursor: exactCursor, Summary: "safe context " + secret},
		{Cursor: exactCursor + 1, Summary: "undeliverable", Details: map[string]any{"value": ssePrivateMarshalError(secret)}},
		{Cursor: exactCursor + 2, Summary: "must not skip ahead"},
	}
	rec := httptest.NewRecorder()
	cursor, delivered, err := s.writeAttentionReplay(rec, rec, events, nil, robot.AttentionScope{}, nil, exactCursor-1)
	if err == nil || strings.Contains(err.Error(), secret) || cursor != exactCursor || delivered != 1 {
		t.Fatal("replay refusal lost the last delivered cursor or leaked error contents")
	}
	frames := readSSETestFrames(t, rec.Body.String())
	if len(frames) != 1 || frames[0].id != strconv.FormatInt(exactCursor, 10) || strings.Contains(rec.Body.String(), secret) {
		t.Fatal("replay emitted an unsafe or subsequent frame")
	}
	var event robot.AttentionEvent
	if err := json.Unmarshal(frames[0].data, &event); err != nil {
		t.Fatal(err)
	}
	if event.Cursor != exactCursor || !strings.Contains(event.Summary, "safe context") || !strings.Contains(event.Summary, "[REDACTED:") {
		t.Fatal("replay changed the exact cursor or discarded safe context")
	}
	if !strings.Contains(events[0].Summary, secret) || events[1].Details["value"] != ssePrivateMarshalError(secret) {
		t.Fatal("replay protection mutated source events")
	}
}

func installServeTestAttentionFeed(t *testing.T) (*robot.AttentionFeed, robot.JournalStats) {
	t.Helper()

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       2,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	for i := 0; i < 4; i++ {
		feed.Append(robot.AttentionEvent{
			Session:       "proj",
			Pane:          2,
			Category:      robot.EventCategoryAlert,
			Type:          robot.EventTypeAlertAttentionRequired,
			Actionability: robot.ActionabilityActionRequired,
			Severity:      robot.SeverityWarning,
			Summary:       "operator attention item",
		})
	}

	stats := feed.Stats()
	if stats.Count != 2 {
		t.Fatalf("journal count = %d, want 2 retained events", stats.Count)
	}
	if stats.OldestCursor < 2 {
		t.Fatalf("oldest cursor = %d, want wrapped journal", stats.OldestCursor)
	}

	return feed, stats
}

func newProjectScopedAttentionTestFeed(t *testing.T) (*robot.AttentionFeed, *state.Store, string, string) {
	t.Helper()
	store := openFastServeStateStore(t, filepath.Join(t.TempDir(), "attention.db"))
	t.Cleanup(func() { _ = store.Close() })
	project, otherProject := t.TempDir(), t.TempDir()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "scope-a", ProjectPath: project, CollectedAt: time.Now().UTC(), StaleAfter: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize: 32, RetentionPeriod: time.Hour,
	}, robot.WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	return feed, store, project, otherProject
}

type attentionScopeReadFailureStore struct {
	*state.Store
	failLookup atomic.Bool
}

func (s *attentionScopeReadFailureStore) GetRuntimeSession(name string) (*state.RuntimeSession, error) {
	if s.failLookup.Load() {
		return nil, errors.New("injected attention scope lookup failure")
	}
	return s.Store.GetRuntimeSession(name)
}

func TestAttentionScopeLookupFailureHTTPPreservesProjectEvents(t *testing.T) {
	t.Parallel()
	_, store, project, _ := newProjectScopedAttentionTestFeed(t)
	failingStore := &attentionScopeReadFailureStore{Store: store}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize: 32, RetentionPeriod: time.Hour,
	}, robot.WithAttentionStore(failingStore))
	t.Cleanup(feed.Stop)
	mail := appendAttentionStreamTestEvent(t, feed, robot.AttentionEvent{
		Category: robot.EventCategoryMail, Type: robot.EventTypeMailAckRequired,
		Actionability: robot.ActionabilityActionRequired, Severity: robot.SeverityWarning,
		Summary: "project review pending", Details: map[string]any{"project_dir": project},
	})
	srv := &Server{attentionFeed: feed, stateStore: store}
	for _, endpoint := range []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{name: "events", path: "/api/v1/attention/events?since_cursor=0", handler: srv.handleAttentionEventsV1},
		{name: "attention", path: "/api/v1/robot/attention?cursor=0", handler: srv.handleRobotAttentionV1},
		{name: "digest", path: "/api/v1/attention/digest?since_cursor=0", handler: srv.handleAttentionDigestV1},
		{name: "stream", path: "/api/v1/attention/stream?since_cursor=0&heartbeat=0", handler: srv.handleAttentionStreamV1},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			failingStore.failLookup.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			rec := httptest.NewRecorder()
			endpoint.handler(rec, httptest.NewRequest(http.MethodGet, endpoint.path+"&session=scope-a", nil).WithContext(ctx))
			cancel()
			if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "event: connected") {
				t.Fatalf("scope failure committed a successful response: status=%d body=%s", rec.Code, rec.Body.String())
			}
			if feed.SubscriberCount() != 0 {
				t.Fatal("scope failure left a live stream subscription")
			}

			// Retry the same cursor after the lookup recovers. The project-wide
			// event must still be delivered, including through the SSE surface.
			failingStore.failLookup.Store(false)
			ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			recovered := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
			recovered.onFlush = func() {
				if strings.Contains(recovered.Body.String(), mail.Summary) {
					cancel()
				}
			}
			endpoint.handler(recovered, httptest.NewRequest(http.MethodGet, endpoint.path+"&session=scope-a", nil).WithContext(ctx))
			if ctx.Err() == context.DeadlineExceeded || recovered.Code != http.StatusOK || !strings.Contains(recovered.Body.String(), mail.Summary) {
				t.Fatalf("scope recovery lost project event: status=%d body=%s", recovered.Code, recovered.Body.String())
			}
		})
	}
}

func TestWSAttentionScopeFailurePreservesExistingSubscription(t *testing.T) {
	t.Parallel()
	for _, session := range []string{"scope-a", ""} {
		t.Run("session="+session, func(t *testing.T) {
			_, store, project, _ := newProjectScopedAttentionTestFeed(t)
			failingStore := &attentionScopeReadFailureStore{Store: store}
			feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
				JournalSize: 32, RetentionPeriod: time.Hour,
			}, robot.WithAttentionStore(failingStore))
			t.Cleanup(feed.Stop)
			mail := appendAttentionStreamTestEvent(t, feed, robot.AttentionEvent{
				Category: robot.EventCategoryMail, Type: robot.EventTypeMailAckRequired,
				Actionability: robot.ActionabilityActionRequired, Severity: robot.SeverityWarning,
				Summary: "project review pending", Details: map[string]any{"project_dir": project},
			})
			client := &WSClient{
				id: "scope-retry-client", hub: NewWSHub(), send: make(chan []byte, 4), topics: make(map[string]struct{}),
			}
			defer client.cancelAttentionSubscription()
			initial := client.handleAttentionSubscribeWithFeed(feed, WSMessage{
				Type: WSMsgSubscribe, Data: map[string]interface{}{"since_cursor": float64(-1)},
			}, []string{"attention:old"})
			if initial["error_code"] != nil {
				t.Fatalf("initial subscription failed: %v", initial)
			}
			client.attentionSubMu.Lock()
			old := client.attentionSub
			client.attentionSubMu.Unlock()
			failingStore.failLookup.Store(true)
			request := WSMessage{Type: WSMsgSubscribe, Data: map[string]interface{}{
				"since_cursor": float64(0), "session": session,
			}}
			failed := client.handleAttentionSubscribeWithFeed(feed, request, []string{"attention:scope-a"})
			if failed["error_code"] != "ATTENTION_REPLAY_FAILED" || failed["subscribed"] != nil {
				t.Fatalf("scope failure was not reported: %v", failed)
			}
			client.attentionSubMu.Lock()
			preserved := client.attentionSub == old && old != nil && old.Active && old.Cursor == mail.Cursor
			client.attentionSubMu.Unlock()
			if !preserved || feed.SubscriberCount() != 1 {
				t.Fatal("failed scope resolution replaced the established subscription or cursor")
			}
			if topics := client.Topics(); len(topics) != 1 || topics[0] != "attention:old" {
				t.Fatalf("failed scope resolution changed topic memberships: %v", topics)
			}

			failingStore.failLookup.Store(false)
			retried := client.handleAttentionSubscribeWithFeed(feed, request, []string{"attention:scope-a"})
			if retried["error_code"] != nil {
				t.Fatalf("retry failed: %v", retried)
			}
			select {
			case payload := <-client.send:
				var frame struct {
					Data robot.AttentionEvent `json:"data"`
				}
				if err := json.Unmarshal(payload, &frame); err != nil || frame.Data.Cursor != mail.Cursor || frame.Data.Summary != mail.Summary {
					t.Fatalf("retry lost the project-wide event: frame=%s err=%v", payload, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("retry did not replay the project-wide event")
			}
		})
	}
}

// A resident monitor has its own SQLite connection and feed. Its appends must
// reach serve without invoking any callback registered on serve's feed.
func newIndependentAttentionTestWriter(t *testing.T, store *state.Store) *robot.AttentionFeed {
	t.Helper()
	writerStore, err := state.Open(store.Path())
	if err != nil {
		t.Fatalf("open independent attention writer: %v", err)
	}
	t.Cleanup(func() { _ = writerStore.Close() })
	writer := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize: 32, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	}, robot.WithAttentionStore(writerStore))
	t.Cleanup(writer.Stop)
	return writer
}

func appendAttentionStreamTestEvent(t *testing.T, feed *robot.AttentionFeed, event robot.AttentionEvent) robot.AttentionEvent {
	t.Helper()
	appended, err := feed.AppendDurable(event)
	if err != nil {
		t.Fatalf("persist attention event %q: %v", event.Summary, err)
	}
	return appended
}

func projectScopedAttentionTestEvents(project, otherProject, prefix string) []robot.AttentionEvent {
	events := []robot.AttentionEvent{
		{Summary: prefix + "other-project", Details: map[string]any{"project_dir": otherProject}},
		{Summary: prefix + "unattributed"},
		{Summary: prefix + "other-session", Session: "scope-sibling", Details: map[string]any{"project_dir": project}},
		{Summary: prefix + "session", Session: "scope-a"},
		{Summary: prefix + "project", Details: map[string]any{"project_dir": project}},
	}
	for i := range events {
		events[i].Category = robot.EventCategoryMail
		events[i].Type = robot.EventTypeMailAckRequired
		events[i].Actionability = robot.ActionabilityActionRequired
		events[i].Severity = robot.SeverityInfo
		events[i].Source = "scope-regression"
	}
	return events
}

func TestAttentionSessionProjectScopeHTTP(t *testing.T) {
	t.Parallel()
	feed, store, project, otherProject := newProjectScopedAttentionTestFeed(t)
	for _, event := range projectScopedAttentionTestEvents(project, otherProject, "http-") {
		feed.Append(event)
	}
	s := &Server{attentionFeed: feed, stateStore: store}
	for _, endpoint := range []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{name: "events", path: "/api/v1/attention/events?since_cursor=0", handler: s.handleAttentionEventsV1},
		{name: "attention", path: "/api/v1/robot/attention?cursor=0", handler: s.handleRobotAttentionV1},
		{name: "digest", path: "/api/v1/attention/digest?since_cursor=0", handler: s.handleAttentionDigestV1},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			endpoint.handler(rec, httptest.NewRequest(http.MethodGet, endpoint.path+"&session=scope-a", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var output struct {
				Events  []robot.AttentionEvent       `json:"events"`
				Items   []robot.AttentionEvent       `json:"items"`
				Buckets robot.AttentionDigestBuckets `json:"buckets"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &output); err != nil {
				t.Fatal(err)
			}
			delivered := append(output.Events, output.Items...)
			for _, item := range output.Buckets.ActionRequired {
				delivered = append(delivered, item.Event)
			}
			if len(delivered) != 2 {
				t.Fatalf("session query got %d events, want session and own project: %s", len(delivered), rec.Body.String())
			}
			for _, event := range delivered {
				if event.Summary != "http-session" && event.Summary != "http-project" {
					t.Errorf("session query disclosed unrelated event: %+v", event)
				}
			}
		})
	}
}

func TestAttentionSessionProjectScopeSSEReplayAndLive(t *testing.T) {
	t.Parallel()
	feed, store, project, otherProject := newProjectScopedAttentionTestFeed(t)
	for _, event := range projectScopedAttentionTestEvents(project, otherProject, "replay-") {
		feed.Append(event)
	}
	s := &Server{attentionFeed: feed, stateStore: store}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
	published := false
	rec.onFlush = func() {
		if !published {
			published = true
			for _, event := range projectScopedAttentionTestEvents(project, otherProject, "live-") {
				feed.Append(event)
			}
		}
		if strings.Count(rec.Body.String(), "event: attention\n") >= 4 {
			cancel()
		}
	}
	s.handleAttentionStreamV1(rec, httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?session=scope-a&since_cursor=0&heartbeat=0", nil).WithContext(ctx))
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatal("SSE did not deliver session and project events in replay and live delivery")
	}
	want := []string{"replay-session", "replay-project", "live-session", "live-project"}
	frames := readSSETestFrames(t, rec.Body.String())
	if len(frames) != len(want)+1 || frames[0].event != "connected" {
		t.Fatalf("unexpected stream frames: %s", rec.Body.String())
	}
	for i, frame := range frames[1:] {
		var event robot.AttentionEvent
		if err := json.Unmarshal(frame.data, &event); err != nil {
			t.Fatal(err)
		}
		if frame.event != "attention" || event.Summary != want[i] {
			t.Errorf("SSE frame %d=%s %+v, want %s", i, frame.event, event, want[i])
		}
	}
}

func TestAttentionSSEFollowsIndependentWriterWithoutHeartbeats(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		since int64
	}{
		{name: "replay_then_live", since: 0},
		{name: "start_now_fences_existing_rows", since: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			feed, store, project, otherProject := newProjectScopedAttentionTestFeed(t)
			writer := newIndependentAttentionTestWriter(t, store)
			var want []robot.AttentionEvent
			for _, event := range projectScopedAttentionTestEvents(project, otherProject, "before-") {
				event = appendAttentionStreamTestEvent(t, writer, event)
				if test.since >= 0 && (event.Summary == "before-session" || event.Summary == "before-project") {
					want = append(want, event)
				}
			}
			replayed := len(want)
			s := &Server{attentionFeed: feed, stateStore: store}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
			published, paired := false, false
			var quietTimer *time.Timer
			defer func() {
				if quietTimer != nil {
					quietTimer.Stop()
				}
			}()
			rec.onFlush = func() {
				if !published {
					published = true
					// No local publication or heartbeat wakes the server for this
					// batch. It can arrive only by following the durable journal.
					for _, event := range projectScopedAttentionTestEvents(project, otherProject, "external-only-") {
						event = appendAttentionStreamTestEvent(t, writer, event)
						if event.Summary == "external-only-session" || event.Summary == "external-only-project" {
							want = append(want, event)
						}
					}
					return
				}
				delivered := strings.Count(rec.Body.String(), "event: attention\n")
				if !paired && delivered == replayed+2 {
					paired = true
					external := robot.AttentionEvent{
						Session: "scope-a", Pane: 3, Category: robot.EventCategoryAgent,
						Type: robot.EventTypeAgentIdle, Actionability: robot.ActionabilityInteresting,
						Severity: robot.SeverityInfo, Summary: "external-before-local",
					}
					want = append(want, appendAttentionStreamTestEvent(t, writer, external))
					local := external
					local.Summary = "local-after-external"
					want = append(want, appendAttentionStreamTestEvent(t, feed, local))
				}
				if paired && delivered == len(want) && quietTimer == nil {
					// Keep the stream alive across several poll ticks to detect
					// duplicate delivery of either local or external rows.
					quietTimer = time.AfterFunc(time.Second, cancel)
				}
			}
			path := fmt.Sprintf("/api/v1/attention/stream?session=scope-a&since_cursor=%d&heartbeat=0", test.since)
			s.handleAttentionStreamV1(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
			if ctx.Err() == context.DeadlineExceeded {
				t.Fatalf("durable attention did not reach heartbeat-disabled SSE: %s", rec.Body.String())
			}
			if feed.SubscriberCount() != 0 {
				t.Fatal("cancelled SSE stream retained its attention subscription")
			}
			frames := readSSETestFrames(t, rec.Body.String())
			if !paired || len(frames) != len(want)+1 || frames[0].event != "connected" {
				t.Fatalf("SSE did not deliver exactly the scoped durable rows: %s", rec.Body.String())
			}
			for i, frame := range frames[1:] {
				var event robot.AttentionEvent
				if err := json.Unmarshal(frame.data, &event); err != nil {
					t.Fatal(err)
				}
				if frame.event != "attention" || event.Cursor != want[i].Cursor || event.Summary != want[i].Summary {
					t.Errorf("frame %d = %s %+v, want cursor=%d summary=%q", i, frame.event, event, want[i].Cursor, want[i].Summary)
				}
			}
		})
	}
}

func expiredServeTestAttentionCursor(t *testing.T, feed *robot.AttentionFeed) (robot.JournalStats, int64) {
	t.Helper()

	stats := feed.Stats()
	for stats.OldestCursor < 3 {
		feed.Append(robot.AttentionEvent{
			Session:       "proj",
			Pane:          2,
			Category:      robot.EventCategoryAlert,
			Type:          robot.EventTypeAlertAttentionRequired,
			Actionability: robot.ActionabilityActionRequired,
			Severity:      robot.SeverityWarning,
			Summary:       "operator attention item",
		})
		stats = feed.Stats()
	}

	sinceCursor := stats.OldestCursor - 2
	if sinceCursor <= 0 {
		t.Fatalf("expired test cursor = %d, need positive expired cursor", sinceCursor)
	}
	return stats, sinceCursor
}

func TestAttentionEventsAcceptsBoundaryCursor(t *testing.T) {
	srv, _ := setupTestServer(t)
	_, stats := installServeTestAttentionFeed(t)

	sinceCursor := stats.OldestCursor - 1
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/events", nil)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionEventsV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Events       []robot.AttentionEvent `json:"events"`
		SinceCursor  int64                  `json:"since_cursor"`
		NewestCursor int64                  `json:"newest_cursor"`
		OldestCursor int64                  `json:"oldest_cursor"`
		EventCount   int                    `json:"event_count"`
		Truncated    bool                   `json:"truncated"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.SinceCursor != sinceCursor {
		t.Fatalf("since_cursor = %d, want %d", resp.SinceCursor, sinceCursor)
	}
	if resp.OldestCursor != stats.OldestCursor {
		t.Fatalf("oldest_cursor = %d, want %d", resp.OldestCursor, stats.OldestCursor)
	}
	if resp.NewestCursor != stats.NewestCursor {
		t.Fatalf("newest_cursor = %d, want %d", resp.NewestCursor, stats.NewestCursor)
	}
	if resp.EventCount != stats.Count {
		t.Fatalf("event_count = %d, want %d", resp.EventCount, stats.Count)
	}
	if len(resp.Events) != stats.Count {
		t.Fatalf("events = %d, want %d", len(resp.Events), stats.Count)
	}
	if resp.Events[0].Cursor != stats.OldestCursor {
		t.Fatalf("first replay cursor = %d, want %d", resp.Events[0].Cursor, stats.OldestCursor)
	}
	if resp.Truncated {
		t.Fatal("boundary replay should not be truncated")
	}
}

func TestAttentionDigestAcceptsBoundaryCursor(t *testing.T) {
	srv, _ := setupTestServer(t)
	_, stats := installServeTestAttentionFeed(t)

	sinceCursor := stats.OldestCursor - 1
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/digest", nil)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionDigestV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		CursorStart int64 `json:"cursor_start"`
		CursorEnd   int64 `json:"cursor_end"`
		EventCount  int   `json:"event_count"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.CursorStart != stats.OldestCursor {
		t.Fatalf("cursor_start = %d, want %d", resp.CursorStart, stats.OldestCursor)
	}
	if resp.CursorEnd != stats.NewestCursor {
		t.Fatalf("cursor_end = %d, want %d", resp.CursorEnd, stats.NewestCursor)
	}
	if resp.EventCount != stats.Count {
		t.Fatalf("event_count = %d, want %d", resp.EventCount, stats.Count)
	}
}

func TestAttentionDigestHonorsZeroBackgroundLimit(t *testing.T) {
	srv, _ := setupTestServer(t)
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour})
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})
	feed.Append(robot.AttentionEvent{
		Category:      robot.EventCategorySystem,
		Type:          robot.EventTypeSystemHealthChange,
		Actionability: robot.ActionabilityBackground,
		Severity:      robot.SeverityInfo,
		Summary:       "background work",
	})
	feed.Append(robot.AttentionEvent{
		Category:      robot.EventCategoryAgent,
		Type:          robot.EventTypeAgentStateChange,
		Actionability: robot.ActionabilityInteresting,
		Severity:      robot.SeverityInfo,
		Summary:       "agent waiting",
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/digest?background_limit=0", nil)
	rec := httptest.NewRecorder()
	srv.handleAttentionDigestV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp struct {
		Buckets struct {
			Background  []robot.AttentionDigestItem `json:"background"`
			Interesting []robot.AttentionDigestItem `json:"interesting"`
		} `json:"buckets"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Buckets.Background) != 0 || len(resp.Buckets.Interesting) != 1 {
		t.Fatalf("buckets = %#v, want no background and one interesting item", resp.Buckets)
	}
}

func TestAttentionStreamAcceptsBoundaryCursor(t *testing.T) {
	srv, _ := setupTestServer(t)
	_, stats := installServeTestAttentionFeed(t)

	sinceCursor := stats.OldestCursor - 1
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil).WithContext(ctx)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleAttentionStreamV1(rec, req)
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("attention stream handler did not exit after cancel")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: connected") {
		t.Fatalf("stream body missing connected event: %s", body)
	}
	if !strings.Contains(body, "event: attention") {
		t.Fatalf("stream body missing replayed attention event: %s", body)
	}
	if strings.Contains(body, robot.ErrCodeCursorExpired) {
		t.Fatalf("stream incorrectly treated boundary cursor as expired: %s", body)
	}
}

func TestAttentionStreamSuppressesFeedHeartbeatEvents(t *testing.T) {
	srv, _ := setupTestServer(t)

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       10,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil).WithContext(ctx)
	query := req.URL.Query()
	query.Set("heartbeat", "0")
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleAttentionStreamV1(rec, req)
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("attention stream handler did not exit after cancel")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: connected") {
		t.Fatalf("stream body missing connected event: %s", body)
	}
	if strings.Contains(body, `"type":"system.heartbeat"`) {
		t.Fatalf("stream body should not include feed heartbeat as attention event: %s", body)
	}
}

func TestAttentionStreamHeartbeatIncludesCounters(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       10,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	srv.attentionFeed = feed

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil).WithContext(ctx)
	query := req.URL.Query()
	query.Set("heartbeat", "1")
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleAttentionStreamV1(rec, req)
		close(done)
	}()

	time.Sleep(1100 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("attention stream handler did not exit after cancel")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: heartbeat") {
		t.Fatalf("stream body missing heartbeat event: %s", body)
	}
	for _, want := range []string{
		`"stream_id":"watch_`,
		`"cursor_position":0`,
		`"events_since_start":0`,
		`"subscriber_count":1`,
		`"next_heartbeat_ms":1000`,
		`"events_since_last_heartbeat":0`,
		`"filtered_since_last":0`,
		`"dropped_since_last":0`,
		`"subscription_active":true`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream body missing %s: %s", want, body)
		}
	}
}

func TestAttentionStreamHeartbeatIncludesSourceHealth(t *testing.T) {
	t.Parallel()
	srv, store := setupTestServer(t)

	now := time.Now().UTC()
	successAt := now.Add(-30 * time.Second)
	failureAt := now.Add(-15 * time.Second)
	for _, health := range []*state.SourceHealth{
		{
			SourceName:    "beads",
			Available:     true,
			Healthy:       true,
			LastSuccessAt: &successAt,
			LastCheckAt:   now,
		},
		{
			SourceName:          "mail",
			Available:           true,
			Healthy:             false,
			Reason:              "rate limited",
			LastFailureAt:       &failureAt,
			LastCheckAt:         now,
			ConsecutiveFailures: 2,
			LastError:           "mail quota exceeded",
			LastErrorCode:       "quota:rate_limited",
		},
		{
			SourceName:          "tmux",
			Available:           false,
			Healthy:             false,
			Reason:              "socket unavailable",
			LastFailureAt:       &failureAt,
			LastCheckAt:         now,
			ConsecutiveFailures: 1,
			LastError:           "tmux socket missing",
			LastErrorCode:       "tmux:disconnected",
		},
	} {
		if err := store.UpsertSourceHealth(health); err != nil {
			t.Fatalf("UpsertSourceHealth(%s): %v", health.SourceName, err)
		}
	}

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       10,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	srv.attentionFeed = feed

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil).WithContext(ctx)
	query := req.URL.Query()
	query.Set("heartbeat", "1")
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleAttentionStreamV1(rec, req)
		close(done)
	}()

	time.Sleep(1100 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("attention stream handler did not exit after cancel")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: heartbeat") {
		t.Fatalf("stream body missing heartbeat event: %s", body)
	}
	for _, want := range []string{
		`"sources_healthy":1`,
		`"sources_degraded":2`,
		`"sources_unavailable":1`,
		`"degraded_reasons":["quota:rate_limited","tmux:disconnected"]`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream body missing %s: %s", want, body)
		}
	}
}

func TestAttentionStreamHeartbeatIncludesLastEventTimeAfterRealEvent(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       10,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	feed.Append(robot.AttentionEvent{
		Session:       "proj",
		Pane:          2,
		Category:      robot.EventCategoryAlert,
		Type:          robot.EventTypeAlertAttentionRequired,
		Actionability: robot.ActionabilityActionRequired,
		Severity:      robot.SeverityWarning,
		Summary:       "operator attention item",
	})
	t.Cleanup(feed.Stop)
	srv.attentionFeed = feed

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil).WithContext(ctx)
	query := req.URL.Query()
	query.Set("heartbeat", "1")
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.handleAttentionStreamV1(rec, req)
		close(done)
	}()

	time.Sleep(1100 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("attention stream handler did not exit after cancel")
	}

	body := rec.Body.String()
	for _, want := range []string{
		`"cursor_position":1`,
		`"events_since_start":1`,
		`"last_event_time":"`,
		`"idle_ms":`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream body missing %s: %s", want, body)
		}
	}
}

func TestAttentionEventsAsOfIncludesHistoricalMetadata(t *testing.T) {
	srv, store := setupTestServer(t)

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, robot.WithAttentionStore(store))
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	now := time.Now().UTC().Truncate(time.Second)
	appendStored := func(ts time.Time, summary string) {
		t.Helper()
		if _, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "proj",
			Category:      "incident",
			EventType:     "incident.replayed",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityWarning,
			Summary:       summary,
		}); err != nil {
			t.Fatalf("AppendAttentionEvent(%q): %v", summary, err)
		}
	}

	appendStored(now.Add(-40*time.Second), "older")
	appendStored(now.Add(-20*time.Second), "target-1")
	appendStored(now.Add(-15*time.Second), "target-2")
	appendStored(now.Add(-5*time.Second), "future")

	asOf := now.Add(-10 * time.Second)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/events", nil)
	query := req.URL.Query()
	query.Set("as_of", asOf.Format(time.RFC3339))
	query.Set("limit", "2")
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionEventsV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Events         []robot.AttentionEvent        `json:"events"`
		SinceCursor    int64                         `json:"since_cursor"`
		EventCount     int                           `json:"event_count"`
		Truncated      bool                          `json:"truncated"`
		ReplayTarget   *robot.HistoricalReplayTarget `json:"replay_target"`
		Reconstruction *robot.ReconstructionMeta     `json:"reconstruction"`
		Boundedness    *robot.HistoricalBoundedness  `json:"boundedness"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.SinceCursor != 0 {
		t.Fatalf("since_cursor = %d, want 0", resp.SinceCursor)
	}
	if resp.EventCount != 2 || len(resp.Events) != 2 {
		t.Fatalf("event_count/events = %d/%d, want 2/2", resp.EventCount, len(resp.Events))
	}
	if resp.ReplayTarget == nil || resp.ReplayTarget.Mode != "as_of" {
		t.Fatalf("ReplayTarget = %#v, want as_of", resp.ReplayTarget)
	}
	if resp.Reconstruction == nil || resp.Reconstruction.Method != "event_replay" {
		t.Fatalf("Reconstruction = %#v, want event_replay", resp.Reconstruction)
	}
	if resp.Boundedness == nil || !resp.Boundedness.Truncated {
		t.Fatalf("Boundedness = %#v, want truncated historical metadata", resp.Boundedness)
	}
	if resp.Truncated {
		t.Fatalf("truncated = %v, want false when pagination is complete", resp.Truncated)
	}
}

func TestAttentionEventsIncidentNotFoundIncludesRobotErrorEnvelope(t *testing.T) {
	srv, store := setupTestServer(t)

	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, robot.WithAttentionStore(store))
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/events?incident_id=missing-incident", nil)
	rec := httptest.NewRecorder()

	srv.handleAttentionEventsV1(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNotFound, rec.Body.String())
	}

	var resp struct {
		Success     bool                   `json:"success"`
		Error       string                 `json:"error"`
		ErrorCode   string                 `json:"error_code"`
		SinceCursor int64                  `json:"since_cursor"`
		EventCount  int                    `json:"event_count"`
		Truncated   bool                   `json:"truncated"`
		Events      []robot.AttentionEvent `json:"events"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Success {
		t.Fatalf("success = %v, want false", resp.Success)
	}
	if resp.ErrorCode != robot.ErrCodeNotFound {
		t.Fatalf("error_code = %q, want %q", resp.ErrorCode, robot.ErrCodeNotFound)
	}
	if resp.Error == "" {
		t.Fatal("error = empty, want incident-not-found message")
	}
	if resp.SinceCursor != 0 || resp.EventCount != 0 || resp.Truncated {
		t.Fatalf("since_cursor/event_count/truncated = %d/%d/%v, want 0/0/false", resp.SinceCursor, resp.EventCount, resp.Truncated)
	}
	if len(resp.Events) != 0 {
		t.Fatalf("len(events) = %d, want 0", len(resp.Events))
	}
}

func TestAttentionEventsCursorExpiredUsesResyncCommand(t *testing.T) {
	srv, _ := setupTestServer(t)
	feed, _ := installServeTestAttentionFeed(t)
	stats, sinceCursor := expiredServeTestAttentionCursor(t, feed)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/events", nil)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionEventsV1(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := resp["error_code"]; got != robot.ErrCodeCursorExpired {
		t.Fatalf("error_code = %v, want %q", got, robot.ErrCodeCursorExpired)
	}
	if got := resp["resync_command"]; got != "ntm --robot-snapshot" {
		t.Fatalf("resync_command = %v, want %q", got, "ntm --robot-snapshot")
	}
	if _, ok := resp["resync_hint"]; ok {
		t.Fatalf("unexpected legacy resync_hint field in response: %#v", resp)
	}
	if got := int64(resp["oldest_cursor"].(float64)); got != stats.OldestCursor {
		t.Fatalf("oldest_cursor = %d, want %d", got, stats.OldestCursor)
	}
}

func TestAttentionDigestCursorExpiredUsesResyncCommand(t *testing.T) {
	srv, _ := setupTestServer(t)
	feed, _ := installServeTestAttentionFeed(t)
	stats, sinceCursor := expiredServeTestAttentionCursor(t, feed)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/digest", nil)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionDigestV1(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := resp["resync_command"]; got != "ntm --robot-snapshot" {
		t.Fatalf("resync_command = %v, want %q", got, "ntm --robot-snapshot")
	}
	if _, ok := resp["resync_hint"]; ok {
		t.Fatalf("unexpected legacy resync_hint field in response: %#v", resp)
	}
	if got := int64(resp["oldest_cursor"].(float64)); got != stats.OldestCursor {
		t.Fatalf("oldest_cursor = %d, want %d", got, stats.OldestCursor)
	}
}

func TestAttentionStreamCursorExpiredUsesResyncCommand(t *testing.T) {
	srv, _ := setupTestServer(t)
	feed, _ := installServeTestAttentionFeed(t)
	_, sinceCursor := expiredServeTestAttentionCursor(t, feed)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream", nil)
	query := req.URL.Query()
	query.Set("since_cursor", strconv.FormatInt(sinceCursor, 10))
	req.URL.RawQuery = query.Encode()

	rec := httptest.NewRecorder()
	srv.handleAttentionStreamV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	body := rec.Body.String()
	if !strings.Contains(body, `"error_code":"CURSOR_EXPIRED"`) {
		t.Fatalf("stream body missing cursor-expired error: %s", body)
	}
	if !strings.Contains(body, `"resync_command":"ntm --robot-snapshot"`) {
		t.Fatalf("stream body missing resync_command: %s", body)
	}
	if strings.Contains(body, `"resync_hint"`) {
		t.Fatalf("stream body still exposes legacy resync_hint: %s", body)
	}
}

func appendServeTestAttentionEvent(t *testing.T, store *state.Store, summary string) int64 {
	t.Helper()

	cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
		Ts:            time.Now().UTC(),
		SessionName:   "proj",
		Pane:          "2",
		Category:      "alert",
		EventType:     "alert_warning",
		Source:        "serve_test",
		Actionability: state.ActionabilityActionRequired,
		Severity:      state.SeverityWarning,
		ReasonCode:    "test_attention",
		Summary:       summary,
		Details:       `{"kind":"serve_test","count":1}`,
		DedupKey:      "serve-test:" + strings.ReplaceAll(summary, " ", "-"),
		DedupCount:    1,
	})
	if err != nil {
		t.Fatalf("AppendAttentionEvent() error: %v", err)
	}
	return cursor
}

func newAttentionStateRequest(method string, cursor int64, body string, requestID string, userID string, role Role) *http.Request {
	req := httptest.NewRequest(method, fmt.Sprintf("/api/v1/attention/items/%d/state", cursor), strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("cursor", strconv.FormatInt(cursor, 10))
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, requestIDKey, requestID)
	ctx = withRoleContext(ctx, &RoleContext{Role: role, UserID: userID})
	return req.WithContext(ctx)
}

func TestAttentionItemStateAcknowledgePersistsAudit(t *testing.T) {
	t.Parallel()
	srv, store := setupTestServer(t)
	cursor := appendServeTestAttentionEvent(t, store, "operator attention ack")

	req := newAttentionStateRequest(
		http.MethodPost,
		cursor,
		`{"action":"acknowledge","reason":"handled in operator loop"}`,
		"req-att-ack",
		"operator-alice",
		RoleOperator,
	)
	rec := httptest.NewRecorder()

	srv.handleAttentionItemStateV1(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp struct {
		Success bool   `json:"success"`
		Request string `json:"request_id"`
		Result  struct {
			Action         string                   `json:"action"`
			PreviousState  string                   `json:"previous_state"`
			NewState       string                   `json:"new_state"`
			AttentionState state.AttentionItemState `json:"attention_state"`
		} `json:"result"`
		Audit struct {
			EventID    int64  `json:"event_id"`
			DecisionID int64  `json:"decision_id"`
			ActorType  string `json:"actor_type"`
			ActorID    string `json:"actor_id"`
		} `json:"audit"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !resp.Success {
		t.Fatal("expected success=true")
	}
	if resp.Result.Action != "acknowledge" {
		t.Fatalf("action = %q, want acknowledge", resp.Result.Action)
	}
	if resp.Result.PreviousState != string(state.AttentionStateNew) {
		t.Fatalf("previous_state = %q, want %q", resp.Result.PreviousState, state.AttentionStateNew)
	}
	if resp.Result.NewState != string(state.AttentionStateAcknowledged) {
		t.Fatalf("new_state = %q, want %q", resp.Result.NewState, state.AttentionStateAcknowledged)
	}
	if resp.Audit.ActorID != "operator-alice" {
		t.Fatalf("audit.actor_id = %q, want operator-alice", resp.Audit.ActorID)
	}
	if resp.Audit.EventID == 0 || resp.Audit.DecisionID == 0 {
		t.Fatalf("expected non-zero audit ids, got event=%d decision=%d", resp.Audit.EventID, resp.Audit.DecisionID)
	}

	itemState, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil {
		t.Fatalf("GetAttentionItemStateByCursor() error: %v", err)
	}
	if itemState == nil {
		t.Fatal("expected persisted attention item state")
	}
	if itemState.State != state.AttentionStateAcknowledged {
		t.Fatalf("persisted state = %q, want %q", itemState.State, state.AttentionStateAcknowledged)
	}
	if itemState.AcknowledgedBy != "operator-alice" {
		t.Fatalf("acknowledged_by = %q, want operator-alice", itemState.AcknowledgedBy)
	}
	if itemState.Fingerprint == "" {
		t.Fatal("expected persisted fingerprint to be set")
	}

	itemKey, err := store.ResolveAttentionItemKey(cursor)
	if err != nil {
		t.Fatalf("ResolveAttentionItemKey() error: %v", err)
	}
	events, err := store.GetAuditHistory("attention_item", itemKey, 10)
	if err != nil {
		t.Fatalf("GetAuditHistory() error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(events))
	}
	if events[0].RequestID != "req-att-ack" {
		t.Fatalf("audit request_id = %q, want req-att-ack", events[0].RequestID)
	}
	if events[0].ActorID != "operator-alice" {
		t.Fatalf("audit actor_id = %q, want operator-alice", events[0].ActorID)
	}

	decisions, err := store.GetDecisionHistory("attention_item", itemKey, 10)
	if err != nil {
		t.Fatalf("GetDecisionHistory() error: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("decision history = %d, want 1", len(decisions))
	}
	if decisions[0].DecisionType != "acknowledge" {
		t.Fatalf("decision_type = %q, want acknowledge", decisions[0].DecisionType)
	}
}

func TestAttentionItemStateSnoozeRestoreClearsState(t *testing.T) {
	t.Parallel()
	srv, store := setupTestServer(t)
	cursor := appendServeTestAttentionEvent(t, store, "operator attention snooze")

	snoozeUntil := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	req := newAttentionStateRequest(
		http.MethodPost,
		cursor,
		fmt.Sprintf(`{"action":"snooze","until":"%s","reason":"later"}`, snoozeUntil),
		"req-att-snooze",
		"operator-bob",
		RoleOperator,
	)
	rec := httptest.NewRecorder()
	srv.handleAttentionItemStateV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("snooze status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	snoozed, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil {
		t.Fatalf("GetAttentionItemStateByCursor() after snooze error: %v", err)
	}
	if snoozed == nil || snoozed.State != state.AttentionStateSnoozed || snoozed.SnoozedUntil == nil {
		t.Fatalf("expected snoozed state with until, got %#v", snoozed)
	}

	restoreReq := newAttentionStateRequest(
		http.MethodPost,
		cursor,
		`{"action":"restore","reason":"back in scope"}`,
		"req-att-restore",
		"operator-bob",
		RoleOperator,
	)
	restoreRec := httptest.NewRecorder()
	srv.handleAttentionItemStateV1(restoreRec, restoreReq)
	if restoreRec.Code != http.StatusOK {
		t.Fatalf("restore status = %d, want %d: %s", restoreRec.Code, http.StatusOK, restoreRec.Body.String())
	}

	restored, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil {
		t.Fatalf("GetAttentionItemStateByCursor() after restore error: %v", err)
	}
	if restored == nil {
		t.Fatal("expected restored state to persist")
	}
	if restored.State != state.AttentionStateNew {
		t.Fatalf("restored state = %q, want %q", restored.State, state.AttentionStateNew)
	}
	if restored.SnoozedUntil != nil {
		t.Fatalf("restore should clear snoozed_until, got %v", restored.SnoozedUntil)
	}
	if restored.DismissedAt != nil || restored.DismissedBy != "" {
		t.Fatalf("restore should clear dismissed fields, got %#v", restored)
	}
}

func TestAttentionItemStatePinAndEscalateSetFlags(t *testing.T) {
	t.Parallel()
	srv, store := setupTestServer(t)
	cursor := appendServeTestAttentionEvent(t, store, "operator attention priority")

	pinReq := newAttentionStateRequest(
		http.MethodPost,
		cursor,
		`{"action":"pin","reason":"watch closely"}`,
		"req-att-pin",
		"operator-carol",
		RoleOperator,
	)
	pinRec := httptest.NewRecorder()
	srv.handleAttentionItemStateV1(pinRec, pinReq)
	if pinRec.Code != http.StatusOK {
		t.Fatalf("pin status = %d, want %d: %s", pinRec.Code, http.StatusOK, pinRec.Body.String())
	}

	escalateReq := newAttentionStateRequest(
		http.MethodPost,
		cursor,
		`{"action":"escalate","override_priority":"critical","reason":"force visibility"}`,
		"req-att-escalate",
		"operator-carol",
		RoleOperator,
	)
	escalateRec := httptest.NewRecorder()
	srv.handleAttentionItemStateV1(escalateRec, escalateReq)
	if escalateRec.Code != http.StatusOK {
		t.Fatalf("escalate status = %d, want %d: %s", escalateRec.Code, http.StatusOK, escalateRec.Body.String())
	}

	itemState, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil {
		t.Fatalf("GetAttentionItemStateByCursor() error: %v", err)
	}
	if itemState == nil {
		t.Fatal("expected item state to persist")
	}
	if !itemState.Pinned {
		t.Fatal("expected pinned=true after pin action")
	}
	if itemState.PinnedBy != "operator-carol" {
		t.Fatalf("pinned_by = %q, want operator-carol", itemState.PinnedBy)
	}
	if itemState.OverridePriority != "critical" {
		t.Fatalf("override_priority = %q, want critical", itemState.OverridePriority)
	}
	if itemState.OverrideReason != "force visibility" {
		t.Fatalf("override_reason = %q, want force visibility", itemState.OverrideReason)
	}
}

func TestCheckWSOriginAllowsConfiguredOrigin(t *testing.T) {
	t.Parallel()
	srv := New(Config{
		Auth: AuthConfig{
			Mode:   AuthModeAPIKey,
			APIKey: "secret",
		},
		AllowedOrigins: []string{"https://ui.example.com"},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ws", nil)
	req.Header.Set("Origin", "https://ui.example.com")

	if !srv.checkWSOrigin(req) {
		t.Fatalf("expected origin to be allowed")
	}
}

func TestCheckWSOriginRejectsUnlistedOrigin(t *testing.T) {
	t.Parallel()
	srv := New(Config{
		Auth: AuthConfig{
			Mode:   AuthModeAPIKey,
			APIKey: "secret",
		},
		AllowedOrigins: []string{"https://ui.example.com"},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ws", nil)
	req.Header.Set("Origin", "https://evil.example.com")

	if srv.checkWSOrigin(req) {
		t.Fatalf("expected origin to be rejected")
	}
}

func mustGenerateKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

func startJWKS(t *testing.T, key *rsa.PrivateKey, kid string) string {
	t.Helper()
	n := base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes())
	payload := map[string]interface{}{
		"keys": []map[string]string{
			{
				"kty": "RSA",
				"kid": kid,
				"n":   n,
				"e":   e,
			},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func signJWT(t *testing.T, key *rsa.PrivateKey, kid, issuer, audience string, exp time.Time) string {
	t.Helper()
	header := map[string]string{
		"alg": "RS256",
		"kid": kid,
		"typ": "JWT",
	}
	claims := map[string]interface{}{
		"iss": issuer,
		"aud": audience,
		"exp": exp.Unix(),
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	headerEnc := base64.RawURLEncoding.EncodeToString(headerJSON)
	claimsEnc := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signingInput := headerEnc + "." + claimsEnc
	hash := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	sigEnc := base64.RawURLEncoding.EncodeToString(sig)
	return signingInput + "." + sigEnc
}

type oidcTestSigner struct {
	alg string
	key crypto.Signer
	jwk jwk
}

func oidcTestSigners(t *testing.T) []oidcTestSigner {
	t.Helper()
	rsaKey := mustGenerateKey(t)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signers := []oidcTestSigner{
		{alg: "RS256", key: rsaKey},
		{alg: "PS256", key: mustGenerateKey(t)},
		{alg: "ES256", key: p256},
		{alg: "ES384", key: p384},
		{alg: "EdDSA", key: edKey},
	}
	for i := range signers {
		signer := &signers[i]
		signer.jwk = jwk{Kid: signer.alg + "-key", Alg: signer.alg, Use: "sig", KeyOps: []string{"verify"}}
		switch key := signer.key.Public().(type) {
		case *rsa.PublicKey:
			signer.jwk.Kty = "RSA"
			signer.jwk.N = base64.RawURLEncoding.EncodeToString(key.N.Bytes())
			signer.jwk.E = base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())
		case *ecdsa.PublicKey:
			size := (key.Curve.Params().BitSize + 7) / 8
			signer.jwk.Kty, signer.jwk.Crv = "EC", key.Curve.Params().Name
			signer.jwk.X = base64.RawURLEncoding.EncodeToString(key.X.FillBytes(make([]byte, size)))
			signer.jwk.Y = base64.RawURLEncoding.EncodeToString(key.Y.FillBytes(make([]byte, size)))
		case ed25519.PublicKey:
			signer.jwk.Kty, signer.jwk.Crv = "OKP", "Ed25519"
			signer.jwk.X = base64.RawURLEncoding.EncodeToString(key)
		}
	}
	return signers
}

// The signer deliberately receives signingAlg separately from the JOSE header
// so adversarial tests can sign genuinely well-formed tokens with false metadata.
func signOIDCTestJWT(t *testing.T, key crypto.Signer, signingAlg string, header, claims map[string]interface{}) string {
	t.Helper()
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(payloadJSON)
	var sig []byte
	switch signingAlg {
	case "RS256", "PS256":
		digest := sha256.Sum256([]byte(input))
		if signingAlg == "RS256" {
			sig, err = rsa.SignPKCS1v15(rand.Reader, key.(*rsa.PrivateKey), crypto.SHA256, digest[:])
		} else {
			sig, err = rsa.SignPSS(rand.Reader, key.(*rsa.PrivateKey), crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		}
	case "ES256", "ES384":
		var digest []byte
		if signingAlg == "ES256" {
			hash := sha256.Sum256([]byte(input))
			digest = hash[:]
		} else {
			hash := sha512.Sum384([]byte(input))
			digest = hash[:]
		}
		ecKey := key.(*ecdsa.PrivateKey)
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, ecKey, digest)
		if err == nil {
			size := (ecKey.Curve.Params().BitSize + 7) / 8
			sig = make([]byte, size*2)
			r.FillBytes(sig[:size])
			s.FillBytes(sig[size:])
		}
	case "EdDSA":
		sig = ed25519.Sign(key.(ed25519.PrivateKey), []byte(input))
	case "HS256":
		// A real RSA-public-key-as-HMAC-secret confusion attempt.
		var publicDER []byte
		publicDER, err = x509.MarshalPKIXPublicKey(key.Public())
		if err == nil {
			mac := hmac.New(sha256.New, publicDER)
			_, _ = mac.Write([]byte(input))
			sig = mac.Sum(nil)
		}
	case "none":
	default:
		t.Fatalf("unsupported test algorithm %q", signingAlg)
	}
	if err != nil {
		t.Fatalf("sign %s JWT: %v", signingAlg, err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func oidcTestClaims() map[string]interface{} {
	return map[string]interface{}{
		"iss": "https://identity.example.test",
		"aud": "ntm",
		"sub": "test-operator",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
}

func serveOIDCTestToken(t *testing.T, srv *Server, token string, wantStatus int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	t.Logf(`{"method":"GET","path":"/api/v1/health","status":%d,"response":%s}`, rec.Code, strings.TrimSpace(rec.Body.String()))
	if rec.Code != wantStatus {
		t.Fatalf("OIDC status = %d, want %d; response: %s", rec.Code, wantStatus, rec.Body.String())
	}
	var envelope APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if wantStatus == http.StatusOK && !envelope.Success {
		t.Fatalf("authenticated request did not succeed: %s", rec.Body.String())
	}
	if wantStatus == http.StatusUnauthorized && (envelope.Success || envelope.ErrorCode != ErrCodeUnauthorized) {
		t.Fatalf("missing UNAUTHORIZED error envelope: %s", rec.Body.String())
	}
}

func newOIDCTestServer(jwksURL string) *Server {
	return New(Config{Auth: AuthConfig{Mode: AuthModeOIDC, OIDC: OIDCConfig{
		Issuer: "https://identity.example.test", Audience: "ntm", JWKSURL: jwksURL,
	}}})
}

func TestOIDCAlgorithmMatrixThroughRouter(t *testing.T) {
	t.Parallel()
	signers := oidcTestSigners(t)
	var keys []jwk
	for _, signer := range signers {
		keys = append(keys, signer.jwk)
	}
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksPayload{Keys: keys})
	}))
	defer jwksServer.Close()

	for _, signer := range signers {
		t.Run(signer.alg, func(t *testing.T) {
			srv := newOIDCTestServer(jwksServer.URL)
			for _, scenario := range []string{"valid", "valid_iat", "fractional_dates", "expired", "wrong_issuer", "wrong_audience", "missing_exp", "future_nbf", "extreme_future_nbf", "overflow_exp", "overflow_nbf", "overflow_iat", "underflow_iat", "string_iat", "null_iat", "object_iat", "bad_signature", "truncated_signature"} {
				t.Run(scenario, func(t *testing.T) {
					claims := oidcTestClaims()
					header := map[string]interface{}{"alg": signer.alg, "kid": signer.jwk.Kid}
					want := http.StatusUnauthorized
					switch scenario {
					case "valid":
						want = http.StatusOK
					case "valid_iat":
						claims["iat"] = time.Now().Unix()
						want = http.StatusOK
					case "fractional_dates":
						claims["exp"] = float64(time.Now().Add(time.Hour).Unix()) + 0.5
						claims["nbf"] = float64(time.Now().Add(-time.Minute).Unix()) + 0.5
						claims["iat"] = float64(time.Now().Unix()) + 0.5
						want = http.StatusOK
					case "expired":
						claims["exp"] = time.Now().Add(-time.Hour).Unix()
					case "wrong_issuer":
						claims["iss"] = "https://wrong.example.test"
					case "wrong_audience":
						claims["aud"] = "other-service"
					case "missing_exp":
						delete(claims, "exp")
					case "future_nbf":
						claims["nbf"] = time.Now().Add(time.Hour).Unix()
					case "extreme_future_nbf":
						claims["nbf"] = math.Nextafter(0x1p63, 0)
					case "overflow_exp":
						claims["exp"] = 1e100
					case "overflow_nbf":
						claims["nbf"] = 1e100
					case "overflow_iat":
						claims["iat"] = 1e100
					case "underflow_iat":
						claims["iat"] = -1e100
					case "string_iat":
						claims["iat"] = "not-a-timestamp"
					case "null_iat":
						claims["iat"] = nil
					case "object_iat":
						claims["iat"] = map[string]interface{}{"time": time.Now().Unix()}
					}
					token := signOIDCTestJWT(t, signer.key, signer.alg, header, claims)
					if scenario == "bad_signature" || scenario == "truncated_signature" {
						parts := strings.Split(token, ".")
						sig, err := base64.RawURLEncoding.DecodeString(parts[2])
						if err != nil {
							t.Fatal(err)
						}
						if scenario == "bad_signature" {
							sig[0] ^= 1
						} else {
							sig = sig[:len(sig)-1]
						}
						parts[2] = base64.RawURLEncoding.EncodeToString(sig)
						token = strings.Join(parts, ".")
					}
					serveOIDCTestToken(t, srv, token, want)
				})
			}
		})
	}
}

func TestOIDCJWKPinningThroughRouter(t *testing.T) {
	t.Parallel()
	for _, signer := range oidcTestSigners(t) {
		t.Run(signer.alg, func(t *testing.T) {
			for _, scenario := range []string{"optional_metadata", "sign_and_verify", "encryption_key", "sign_only", "empty_key_ops", "mixed_key_ops", "duplicate_key_ops", "wrong_alg", "wrong_key_type", "wrong_curve"} {
				t.Run(scenario, func(t *testing.T) {
					key := signer.jwk
					want := http.StatusUnauthorized
					switch scenario {
					case "optional_metadata":
						key.Alg, key.Use, key.KeyOps = "", "", nil
						// Unannotated RSA keys retain the existing RS256 binding;
						// using PSS requires the provider to explicitly select it.
						if signer.alg != "PS256" {
							want = http.StatusOK
						}
					case "sign_and_verify":
						key.KeyOps = []string{"sign", "verify"}
						want = http.StatusOK
					case "encryption_key":
						key.Use = "enc"
					case "sign_only":
						key.KeyOps = []string{"sign"}
					case "empty_key_ops":
						key.KeyOps = []string{}
					case "mixed_key_ops":
						key.KeyOps = []string{"verify", "decrypt"}
					case "duplicate_key_ops":
						key.KeyOps = []string{"verify", "verify"}
					case "wrong_alg":
						key.Alg = "HS256"
						if signer.alg == "RS256" {
							key.Alg = "PS256" // same kty, wrong declared algorithm
						} else if signer.alg == "PS256" {
							key.Alg = "RS256"
						}
					case "wrong_key_type":
						key.Kty = "oct"
					case "wrong_curve":
						if signer.alg == "RS256" || signer.alg == "PS256" {
							// A correct RSA signature may not authenticate as EC.
							key.Kty, key.Crv, key.Alg = "EC", "P-256", "ES256"
						} else {
							key.Crv = "X25519"
						}
					}
					jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{key}})
					}))
					defer jwksServer.Close()
					srv := newOIDCTestServer(jwksServer.URL)
					token := signOIDCTestJWT(t, signer.key, signer.alg, map[string]interface{}{"alg": signer.alg, "kid": key.Kid}, oidcTestClaims())
					serveOIDCTestToken(t, srv, token, want)
				})
			}
		})
	}
}

func TestOIDCRejectsAlgorithmConfusionAndCriticalHeaders(t *testing.T) {
	t.Parallel()
	signer := oidcTestSigners(t)[0]
	signer.jwk.Alg = "" // key-type pinning must hold even without optional alg metadata
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{signer.jwk}})
	}))
	defer jwksServer.Close()
	srv := newOIDCTestServer(jwksServer.URL)
	for _, scenario := range []string{"none", "HS256", "RSA_as_EC", "RSA_as_EdDSA", "critical_extension", "unencoded_payload"} {
		t.Run(scenario, func(t *testing.T) {
			header := map[string]interface{}{"alg": "RS256", "kid": signer.jwk.Kid}
			signingAlg := "RS256"
			switch scenario {
			case "none", "HS256":
				header["alg"], signingAlg = scenario, scenario
			case "RSA_as_EC":
				header["alg"] = "ES256"
			case "RSA_as_EdDSA":
				header["alg"] = "EdDSA"
			case "critical_extension":
				header["crit"] = []string{"custom"}
				header["custom"] = true
			case "unencoded_payload":
				header["b64"] = false
			}
			token := signOIDCTestJWT(t, signer.key, signingAlg, header, oidcTestClaims())
			serveOIDCTestToken(t, srv, token, http.StatusUnauthorized)
		})
	}
}

func TestOIDCRejectsAmbiguousKeyIDs(t *testing.T) {
	t.Parallel()
	signers := oidcTestSigners(t)
	for _, scenario := range []string{"missing_kid_multiple_keys", "duplicate_kid", "duplicate_anonymous", "anonymous_and_named", "anonymous_does_not_alias_default"} {
		t.Run(scenario, func(t *testing.T) {
			keys := []jwk{signers[0].jwk, signers[2].jwk}
			kid := ""
			want := http.StatusUnauthorized
			switch scenario {
			case "duplicate_kid":
				keys[1].Kid = keys[0].Kid
				kid = keys[0].Kid
			case "duplicate_anonymous":
				keys[0].Kid, keys[1].Kid = "", ""
			case "anonymous_and_named":
				keys[0].Kid, keys[1].Kid = "", "default"
			case "anonymous_does_not_alias_default":
				keys = keys[:1]
				keys[0].Kid = ""
				kid = "default"
			}
			jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(jwksPayload{Keys: keys})
			}))
			defer jwksServer.Close()
			srv := newOIDCTestServer(jwksServer.URL)
			token := signOIDCTestJWT(t, signers[0].key, "RS256", map[string]interface{}{"alg": "RS256", "kid": kid}, oidcTestClaims())
			serveOIDCTestToken(t, srv, token, want)
		})
	}
}

func TestOIDCRejectsInvalidSignatureEncodings(t *testing.T) {
	t.Parallel()
	signers := oidcTestSigners(t)
	for _, index := range []int{1, 2, 3} {
		signer := signers[index]
		t.Run(signer.alg, func(t *testing.T) {
			jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{signer.jwk}})
			}))
			defer jwksServer.Close()
			token := signOIDCTestJWT(t, signer.key, signer.alg, map[string]interface{}{"alg": signer.alg, "kid": signer.jwk.Kid}, oidcTestClaims())
			parts := strings.Split(token, ".")
			input := []byte(parts[0] + "." + parts[1])
			var sig []byte
			var err error
			if signer.alg == "PS256" {
				hash := sha256.Sum256(input)
				sig, err = rsa.SignPSS(rand.Reader, signer.key.(*rsa.PrivateKey), crypto.SHA256, hash[:], &rsa.PSSOptions{SaltLength: 20})
			} else if signer.alg == "ES256" {
				hash := sha256.Sum256(input)
				sig, err = ecdsa.SignASN1(rand.Reader, signer.key.(*ecdsa.PrivateKey), hash[:])
			} else {
				hash := sha512.Sum384(input)
				sig, err = ecdsa.SignASN1(rand.Reader, signer.key.(*ecdsa.PrivateKey), hash[:])
			}
			if err != nil {
				t.Fatal(err)
			}
			parts[2] = base64.RawURLEncoding.EncodeToString(sig)
			serveOIDCTestToken(t, newOIDCTestServer(jwksServer.URL), strings.Join(parts, "."), http.StatusUnauthorized)
		})
	}
}

func TestJWKSCacheConcurrentMissesAndRotation(t *testing.T) {
	t.Parallel()
	signer := oidcTestSigners(t)[4]
	var response atomic.Value
	response.Store(jwksPayload{Keys: []jwk{signer.jwk}})
	var fetches atomic.Int64
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		_ = json.NewEncoder(w).Encode(response.Load())
	}))
	defer jwksServer.Close()
	cache := newJWKSCache(time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := cache.getKey(context.Background(), jwksServer.URL, fmt.Sprintf("unknown-%d", i)); err == nil {
				t.Errorf("unknown kid %d authenticated", i)
			}
		}(i)
	}
	wg.Wait()
	if got := fetches.Load(); got != 1 {
		t.Fatalf("concurrent unknown kids fetched JWKS %d times, want 1", got)
	}
	if _, err := cache.getKey(context.Background(), jwksServer.URL, signer.jwk.Kid); err != nil {
		t.Fatalf("unknown kids poisoned existing key: %v", err)
	}
	rotated := signer.jwk
	rotated.Kid = "rotated-key"
	response.Store(jwksPayload{Keys: []jwk{rotated}})
	cache.mu.Lock()
	cache.lastAttempt = time.Now().Add(-6 * time.Second)
	cache.mu.Unlock()
	if _, err := cache.getKey(context.Background(), jwksServer.URL, rotated.Kid); err != nil {
		t.Fatalf("key rotation did not refresh before TTL: %v", err)
	}
	if got := fetches.Load(); got != 2 {
		t.Fatalf("rotation fetches = %d, want 2", got)
	}
	if _, err := cache.getKey(context.Background(), jwksServer.URL, signer.jwk.Kid); err == nil {
		t.Fatal("removed key remained usable after refresh")
	}
}

func TestJWKSCacheDoesNotReuseKeysAcrossURLs(t *testing.T) {
	t.Parallel()
	signer := oidcTestSigners(t)[4]
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{signer.jwk}})
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	cache := newJWKSCache(time.Hour)
	if _, err := cache.getKey(context.Background(), good.URL, signer.jwk.Kid); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := cache.getKey(context.Background(), bad.URL, signer.jwk.Kid); err == nil {
			t.Fatal("failed JWKS source reused another source's key")
		}
	}
}

func TestJWKSRejectsMalformedPublicKeys(t *testing.T) {
	t.Parallel()
	signers := oidcTestSigners(t)
	for _, scenario := range []struct {
		name   string
		signer int
		mutate func(*jwk)
	}{
		{"rsa_empty_modulus", 0, func(k *jwk) { k.N = "" }},
		{"rsa_small_modulus", 0, func(k *jwk) { k.N = "AQ" }},
		{"rsa_huge_exponent", 0, func(k *jwk) { k.E = base64.RawURLEncoding.EncodeToString([]byte{1, 0, 0, 0, 0, 0, 0, 0, 1}) }},
		{"rsa_even_exponent", 0, func(k *jwk) { k.E = "Ag" }},
		{"rsa_zero_exponent", 0, func(k *jwk) { k.E = "AA" }},
		{"rsa_padded_exponent", 0, func(k *jwk) { k.E = "AAEAAQ" }},
		{"ec_missing_x", 2, func(k *jwk) { k.X = "" }},
		{"ec_bad_base64", 2, func(k *jwk) { k.Y = "!" }},
		{"ec_off_curve", 2, func(k *jwk) { k.X = base64.RawURLEncoding.EncodeToString(make([]byte, 32)); k.Y = k.X }},
		{"ec_curve_alg_mismatch", 2, func(k *jwk) { k.Alg = "ES384" }},
		{"ec_coordinate_width", 3, func(k *jwk) { k.X = base64.RawURLEncoding.EncodeToString(make([]byte, 32)) }},
		{"ed_short_key", 4, func(k *jwk) { k.X = base64.RawURLEncoding.EncodeToString(make([]byte, 31)) }},
		{"ed_wrong_curve", 4, func(k *jwk) { k.Crv = "X25519" }},
		{"ed_bad_base64", 4, func(k *jwk) { k.X = "!" }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			key := signers[scenario.signer].jwk
			scenario.mutate(&key)
			if _, err := parseSigningJWK(key); err == nil {
				t.Fatalf("malformed public key was accepted: %+v", key)
			}
		})
	}
}

func TestJWKSCacheExpiredKeysFailClosed(t *testing.T) {
	t.Parallel()
	signer := oidcTestSigners(t)[4]
	var unavailable atomic.Bool
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{signer.jwk}})
	}))
	defer jwksServer.Close()
	cache := newJWKSCache(time.Hour)
	if _, err := cache.getKey(context.Background(), jwksServer.URL, signer.jwk.Kid); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	cache.mu.Lock()
	cache.fetchedAt = time.Now().Add(-2 * time.Hour)
	cache.lastAttempt = time.Now().Add(-6 * time.Second)
	cache.mu.Unlock()
	for i := 0; i < 2; i++ {
		if _, err := cache.getKey(context.Background(), jwksServer.URL, signer.jwk.Kid); err == nil {
			t.Fatal("expired key authenticated after refresh failed")
		}
	}
}

func TestJWKSCacheWaitRespectsCancellation(t *testing.T) {
	t.Parallel()
	signer := oidcTestSigners(t)[4]
	started, release := make(chan struct{}), make(chan struct{})
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_ = json.NewEncoder(w).Encode(jwksPayload{Keys: []jwk{signer.jwk}})
	}))
	defer jwksServer.Close()
	defer close(release)
	cache := newJWKSCache(time.Hour)
	leaderDone := make(chan error, 1)
	go func() {
		_, err := cache.getKey(context.Background(), jwksServer.URL, signer.jwk.Kid)
		leaderDone <- err
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := cache.getKey(ctx, jwksServer.URL, signer.jwk.Kid)
		waiterDone <- err
	}()
	cancel()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled cache waiter: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled cache waiter blocked behind a network refresh")
	}
	// Release the first request before cleanup, without closing the channel twice.
	release <- struct{}{}
	if err := <-leaderDone; err != nil {
		t.Fatalf("one waiter's cancellation aborted the shared refresh: %v", err)
	}
}

// =============================================================================
// API v1 Tests
// =============================================================================

func TestHealthV1Endpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	if resp["status"] != "healthy" {
		t.Error("Expected status=healthy")
	}
	if _, ok := resp["timestamp"]; !ok {
		t.Error("Expected timestamp field")
	}
}

func TestPerformDoctorCheckAPI_DaemonList(t *testing.T) {
	t.Parallel()
	report := performDoctorCheckAPIWithOptions(context.Background(), robot.DoctorOptions{})

	daemonsAny, ok := report["daemons"]
	if !ok {
		t.Fatal("expected daemons in doctor report")
	}
	daemons, ok := daemonsAny.([]map[string]interface{})
	if !ok {
		t.Fatalf("daemons type = %T, want []map[string]interface{}", daemonsAny)
	}
	if len(daemons) != 2 {
		t.Fatalf("daemon count = %d, want 2", len(daemons))
	}

	names := map[string]bool{}
	for _, daemon := range daemons {
		name, _ := daemon["name"].(string)
		names[name] = true
	}

	if !names["agent-mail"] {
		t.Fatal("expected agent-mail daemon probe")
	}
	if !names["cm-server"] {
		t.Fatal("expected cm-server daemon probe")
	}
	if names["bd-daemon"] {
		t.Fatal("did not expect bd-daemon probe")
	}
}

func TestVersionV1Endpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	if resp["api_version"] != "v1" {
		t.Error("Expected api_version=v1")
	}
}

func TestCapabilitiesV1Endpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	if _, ok := resp["version"]; !ok {
		t.Error("Expected version field")
	}
	if _, ok := resp["commands"]; !ok {
		t.Error("Expected commands field")
	}
	if _, ok := resp["categories"]; !ok {
		t.Error("Expected categories field")
	}
}

func TestSessionsV1Endpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	// Verify sessions is an array (never null)
	sessions, ok := resp["sessions"].([]interface{})
	if !ok {
		t.Error("Expected sessions to be an array")
	}
	if sessions == nil {
		t.Error("Expected sessions to be non-nil array")
	}
}

func TestSessionsV1EndpointLargeSyntheticSetStableOrdering(t *testing.T) {
	t.Parallel()
	srv, store := setupTestServer(t)

	const sessionCount = 500
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < sessionCount; i++ {
		id := fmt.Sprintf("load-session-%03d", i)
		if err := store.CreateSession(&state.Session{
			ID:          id,
			Name:        id,
			ProjectPath: "/tmp/ntm-load-lab",
			CreatedAt:   baseTime.Add(time.Duration(i) * time.Second),
			Status:      state.SessionActive,
		}); err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
	}

	doRequest := func() []state.Session {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
		rec := httptest.NewRecorder()

		start := time.Now()
		srv.Router().ServeHTTP(rec, req)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("large sessions response took %s, want <= 2s", elapsed)
		}

		if rec.Code != http.StatusOK {
			t.Fatalf("Status = %d, want %d", rec.Code, http.StatusOK)
		}
		if rec.Body.Len() > 512*1024 {
			t.Fatalf("large sessions response size = %d bytes, want <= 512KiB", rec.Body.Len())
		}

		var resp struct {
			Success  bool            `json:"success"`
			Sessions []state.Session `json:"sessions"`
			Count    int             `json:"count"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !resp.Success {
			t.Fatal("success = false, want true")
		}
		if resp.Count != sessionCount {
			t.Fatalf("count = %d, want %d", resp.Count, sessionCount)
		}
		if len(resp.Sessions) != sessionCount {
			t.Fatalf("sessions len = %d, want %d", len(resp.Sessions), sessionCount)
		}
		return resp.Sessions
	}

	sessions := doRequest()
	if sessions[0].ID != "load-session-499" {
		t.Fatalf("first session = %q, want newest load-session-499", sessions[0].ID)
	}
	if sessions[len(sessions)-1].ID != "load-session-000" {
		t.Fatalf("last session = %q, want oldest load-session-000", sessions[len(sessions)-1].ID)
	}

	sessionsAgain := doRequest()
	for i := range sessions {
		if sessions[i].ID != sessionsAgain[i].ID {
			t.Fatalf("sessions order drifted at index %d: %q != %q", i, sessions[i].ID, sessionsAgain[i].ID)
		}
	}
}

// =============================================================================
// Jobs API Tests
// =============================================================================

func TestListJobsEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
	// Verify jobs is an array (never null)
	jobs, ok := resp["jobs"].([]interface{})
	if !ok {
		t.Error("Expected jobs to be an array")
	}
	if jobs == nil {
		t.Error("Expected jobs to be non-nil array")
	}
}

func TestCreateJobEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	body := `{"type": "pipeline_run", "params": {"workflow_file": "missing.yaml", "session": "endpointjob1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusAccepted)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}

	job, ok := resp["job"].(map[string]interface{})
	if !ok {
		t.Fatal("Expected job object in response")
	}

	if job["type"] != "pipeline_run" {
		t.Errorf("Job type = %v, want pipeline_run", job["type"])
	}
	// The dispatched job races the assertion: it can still be pending/running,
	// or already failed for real (the workflow file does not exist).
	status, _ := job["status"].(string)
	if status != "pending" && status != "running" && status != "failed" {
		t.Errorf("Job status = %v, want pending, running, or failed", job["status"])
	}
}

func TestCreateJobInvalidType(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	body := `{"type": "invalid"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	// D5b: non-allow-listed job types are honestly NOT_IMPLEMENTED.
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusNotImplemented)
	}
}

func TestGetJobEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// Create a job first
	job := srv.jobStore.Create("spawn")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/"+job.ID, nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != true {
		t.Error("Expected success=true")
	}
}

func TestGetJobNotFound(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/nonexistent", nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestCancelJobEndpoint(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// Create a job first
	job := srv.jobStore.Create("spawn")

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/jobs/"+job.ID, nil)
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Verify job is cancelled
	updatedJob := srv.jobStore.Get(job.ID)
	if updatedJob.Status != JobStatusCancelled {
		t.Errorf("Job status = %v, want cancelled", updatedJob.Status)
	}
}

// =============================================================================
// Idempotency Tests
// =============================================================================

func TestIdempotencyStore(t *testing.T) {
	t.Parallel()
	store := NewIdempotencyStore(time.Hour)

	// Test set and get
	store.SetWithFingerprint("key1", "", []byte(`{"test": true}`), 200, nil)

	resp, status, _, _, ok := store.GetWithFingerprint("key1")
	if !ok {
		t.Fatal("Expected to find key1")
	}
	if status != 200 {
		t.Errorf("Status = %d, want 200", status)
	}
	if string(resp) != `{"test": true}` {
		t.Errorf("Response = %s, want {\"test\": true}", string(resp))
	}

	// Test non-existent key
	_, _, _, _, ok = store.GetWithFingerprint("nonexistent")
	if ok {
		t.Error("Expected not to find nonexistent key")
	}
}

func TestIdempotencyMiddleware(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// First request
	body := `{"type": "pipeline_run", "params": {"workflow_file": "missing.yaml", "session": "idemjob1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "test-key-123")
	rec := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Errorf("First request status = %d, want %d", rec.Code, http.StatusAccepted)
	}

	// Capture the job ID from first response
	var firstResp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&firstResp); err != nil {
		t.Fatalf("Failed to decode first response: %v", err)
	}
	firstJob := firstResp["job"].(map[string]interface{})
	firstJobID := firstJob["id"].(string)

	// Second request with same idempotency key
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Idempotency-Key", "test-key-123")
	rec2 := httptest.NewRecorder()

	srv.Router().ServeHTTP(rec2, req2)

	// Should get same response (replay)
	if rec2.Header().Get("X-Idempotent-Replay") != "true" {
		t.Error("Expected X-Idempotent-Replay header")
	}

	var secondResp map[string]interface{}
	if err := json.NewDecoder(rec2.Body).Decode(&secondResp); err != nil {
		t.Fatalf("Failed to decode second response: %v", err)
	}
	secondJob := secondResp["job"].(map[string]interface{})
	secondJobID := secondJob["id"].(string)

	// Should return same job ID
	if firstJobID != secondJobID {
		t.Errorf("Idempotent replay returned different job ID: %s vs %s", firstJobID, secondJobID)
	}
}

// =============================================================================
// Panic Recovery Tests
// =============================================================================

func TestRecovererMiddleware(t *testing.T) {
	t.Parallel()
	srv := New(Config{})

	// Create a handler that panics
	panicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	})

	// Wrap with recoverer
	handler := srv.recovererMiddleware(panicHandler)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	rec := httptest.NewRecorder()

	// Should not panic
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp["success"] != false {
		t.Error("Expected success=false")
	}
	if resp["error_code"] != "INTERNAL_ERROR" {
		t.Errorf("Error code = %v, want INTERNAL_ERROR", resp["error_code"])
	}
}

// =============================================================================
// WebSocket Hub Tests
// =============================================================================

func TestWSHubRegisterClientAfterStop(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	hub.Stop()

	client := &WSClient{
		id:     "stopped-client",
		hub:    hub,
		send:   make(chan []byte, 1),
		topics: make(map[string]struct{}),
	}

	if ok := hub.RegisterClient(client); ok {
		t.Fatal("RegisterClient() on stopped hub = true, want false")
	}
}

func TestWSHubUnregisterClientAfterStopDoesNotBlock(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	hub.Stop()

	client := &WSClient{
		id:     "stopped-client",
		hub:    hub,
		send:   make(chan []byte, 1),
		topics: make(map[string]struct{}),
	}

	done := make(chan struct{})
	go func() {
		hub.UnregisterClient(client)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("UnregisterClient() blocked after hub stop")
	}
}

func TestTopicMatching(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern string
		topic   string
		want    bool
	}{
		{"*", "anything", true},
		{"*", "sessions:test", true},
		{"global", "global", true},
		{"global", "sessions:test", false},
		{"sessions:*", "sessions:test", true},
		{"sessions:*", "sessions:my-session", true},
		{"sessions:*", "panes:test:0", false},
		{"panes:*", "panes:test:0", true},
		{"panes:*", "panes:other:5", true},
		{"panes:test:*", "panes:test:0", true},
		{"panes:test:*", "panes:other:0", false},
		{"sessions:test", "sessions:test", true},
		{"sessions:test", "sessions:other", false},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.topic, func(t *testing.T) {
			got := matchTopic(tt.pattern, tt.topic)
			if got != tt.want {
				t.Errorf("matchTopic(%q, %q) = %v, want %v", tt.pattern, tt.topic, got, tt.want)
			}
		})
	}
}

func TestWSClientSubscription(t *testing.T) {
	t.Parallel()
	client := &WSClient{
		id:     "test-client",
		topics: make(map[string]struct{}),
	}

	// Initially no subscriptions
	if client.isSubscribed("global") {
		t.Error("Expected not subscribed to global")
	}

	// Subscribe to global
	client.Subscribe([]string{"global", "sessions:test"})
	if !client.isSubscribed("global") {
		t.Error("Expected subscribed to global")
	}
	if !client.isSubscribed("sessions:test") {
		t.Error("Expected subscribed to sessions:test")
	}

	// Unsubscribe
	client.Unsubscribe([]string{"global"})
	if client.isSubscribed("global") {
		t.Error("Expected not subscribed to global after unsubscribe")
	}
	if !client.isSubscribed("sessions:test") {
		t.Error("Expected still subscribed to sessions:test")
	}

	// Test wildcard subscription
	client.Subscribe([]string{"panes:*"})
	if !client.isSubscribed("panes:test:0") {
		t.Error("Expected wildcard to match panes:test:0")
	}
	if !client.isSubscribed("panes:other:5") {
		t.Error("Expected wildcard to match panes:other:5")
	}
}

func TestIsValidTopic(t *testing.T) {
	t.Parallel()
	valid := []string{
		"*",
		"global",
		"global:*",
		"scanner",
		"memory",
		"sessions:*",
		"sessions:my-session",
		"panes:*",
		"panes:test:0",
		"agent:claude",
		"beads:*",
		"beads:bd-123",
		"mail:*",
		"mail:CoralOtter",
		"reservations:*",
		"reservations:CoralOtter",
		"pipelines:*",
		"pipelines:my-session",
		"approvals:*",
		"approvals:my-session",
		"accounts:anthropic",
	}

	invalid := []string{
		"",
		"invalid",
		"random:topic",
		"foo:bar:baz",
	}

	for _, topic := range valid {
		if !isValidTopic(topic) {
			t.Errorf("isValidTopic(%q) = false, want true", topic)
		}
	}

	for _, topic := range invalid {
		if isValidTopic(topic) {
			t.Errorf("isValidTopic(%q) = true, want false", topic)
		}
	}
}

func TestPipelineEventTypeFromProgressType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		progressType string
		want         string
		wantOK       bool
	}{
		{progressType: "workflow_start", want: "pipeline.started", wantOK: true},
		{progressType: "step_complete", want: "pipeline.step_completed", wantOK: true},
		{progressType: "step_error", want: "pipeline.step_failed", wantOK: true},
		{progressType: "workflow_complete", want: "pipeline.complete", wantOK: true},
		{progressType: "workflow_error", want: "pipeline.complete", wantOK: true},
		{progressType: "step_start", want: "", wantOK: false},
		{progressType: "", want: "", wantOK: false},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.progressType, func(t *testing.T) {
			got, ok := pipelineEventTypeFromProgressType(tc.progressType)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v, want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("eventType=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunPipelineWithResult_InvalidWorkflowDoesNotPanic(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)

	// The workflow must live inside the server's project directory: workflow paths
	// are confined there, so an out-of-project fixture would be rejected on the
	// path instead of exercising the schema-failure path this test is about.
	tmpDir := t.TempDir()
	srv.projectDir = tmpDir
	workflowPath := filepath.Join(tmpDir, "invalid.yaml")
	content := `
name: invalid-workflow
steps:
  - id: step1
    prompt: test
`
	if err := os.WriteFile(workflowPath, []byte(content), 0644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	result := srv.runPipelineWithResult(context.Background(), pipeline.PipelineRunOptions{
		WorkflowFile: workflowPath,
		Session:      "test-session",
	})
	if result.Success {
		t.Fatal("expected invalid workflow to fail")
	}
	if result.ErrorCode != ErrCodeInvalidWorkflow {
		t.Fatalf("error_code = %q, want %q", result.ErrorCode, ErrCodeInvalidWorkflow)
	}
	if !strings.Contains(strings.ToLower(result.Error), "schema") {
		t.Fatalf("error = %q, want schema validation message", result.Error)
	}
}

func TestExecPipelineInline_UsesServerProjectDir(t *testing.T) {
	if runIsolatedServeTest(t) {
		return
	}
	srv, _ := setupTestServer(t)
	projectDir := t.TempDir()
	srv.projectDir = projectDir

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	cwd := t.TempDir()
	if err := os.Chdir(cwd); err != nil {
		t.Fatalf("chdir temp cwd: %v", err)
	}
	defer os.Chdir(origDir)

	output := srv.execPipelineInline(context.Background(), &pipeline.Workflow{
		SchemaVersion: pipeline.SchemaVersion,
		Name:          "inline-project-dir",
		Steps:         []pipeline.Step{{ID: "noop", Command: "true"}},
	}, "inline-session", nil, false)

	if !output.Success {
		t.Fatalf("execPipelineInline failed: %s", output.Error)
	}
	if output.RunID == "" {
		t.Fatal("expected run id")
	}
	if _, err := pipeline.LoadState(projectDir, output.RunID); err != nil {
		t.Fatalf("expected state in server project dir: %v", err)
	}
	if _, err := pipeline.LoadState(cwd, output.RunID); err == nil {
		t.Fatal("expected no state file in process cwd")
	}
}

func TestHandleResumePipeline_UsesServerProjectDir(t *testing.T) {
	srv, _ := setupTestServer(t)
	projectDir := t.TempDir()
	srv.projectDir = projectDir

	workflowPath := filepath.Join(projectDir, "resume.yaml")
	content := `
schema_version: "2.0"
name: resume-workflow
steps:
  - id: step1
    agent: claude
    prompt: done
`
	if err := os.WriteFile(workflowPath, []byte(content), 0644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}

	finishedAt := time.Now().UTC()
	state := &pipeline.ExecutionState{
		RunID:        "resume-project-dir",
		WorkflowID:   "resume-workflow",
		WorkflowFile: workflowPath,
		Session:      "resume-session",
		Status:       pipeline.StatusFailed,
		StartedAt:    finishedAt.Add(-time.Minute),
		FinishedAt:   finishedAt,
		UpdatedAt:    finishedAt,
		Steps: map[string]pipeline.StepResult{
			"step1": {
				StepID:     "step1",
				Status:     pipeline.StatusCompleted,
				StartedAt:  finishedAt.Add(-2 * time.Minute),
				FinishedAt: finishedAt.Add(-time.Minute),
			},
		},
		Variables: map[string]interface{}{},
	}
	if err := pipeline.SaveState(projectDir, state); err != nil {
		t.Fatalf("save state: %v", err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	cwd := t.TempDir()
	if err := os.Chdir(cwd); err != nil {
		t.Fatalf("chdir temp cwd: %v", err)
	}
	defer os.Chdir(origDir)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/resume-project-dir/resume", strings.NewReader(`{}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "resume-project-dir")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleResumePipeline(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleCleanupPipelines_UsesServerProjectDir(t *testing.T) {
	srv, _ := setupTestServer(t)
	projectDir := t.TempDir()
	srv.projectDir = projectDir

	finishedAt := time.Now().Add(-4 * time.Hour)
	state := &pipeline.ExecutionState{
		RunID:                    "cleanup-project-dir",
		WorkflowID:               "cleanup-workflow",
		Session:                  "cleanup-session",
		Status:                   pipeline.StatusCompleted,
		StartedAt:                finishedAt.Add(-time.Minute),
		FinishedAt:               finishedAt,
		UpdatedAt:                finishedAt,
		CommandEvaluationVersion: 2,
	}
	if err := pipeline.SaveState(projectDir, state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	statePath := filepath.Join(projectDir, ".ntm", "pipelines", "cleanup-project-dir.json")
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(statePath, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	cwd := t.TempDir()
	if err := os.Chdir(cwd); err != nil {
		t.Fatalf("chdir temp cwd: %v", err)
	}
	defer os.Chdir(origDir)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/cleanup", strings.NewReader(`{"older_than_hours":1}`))
	rec := httptest.NewRecorder()

	srv.handleCleanupPipelines(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("expected cleanup to remove %s, err=%v", statePath, err)
	}
}

func TestApprovals_WebSocketEvents(t *testing.T) {
	t.Parallel()
	// WS approval events are sourced from durable transitions (bd-d2uxt), so
	// the server needs a state store for its approval engine.
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	srv := New(Config{StateStore: store})
	srv.ensureWSHubRunning()
	defer srv.wsHub.Stop()

	testClient := &WSClient{
		id:     "test-client",
		hub:    srv.wsHub,
		send:   make(chan []byte, 256),
		topics: map[string]struct{}{"approvals:*": {}},
	}
	requireRegisterWSClient(t, srv.wsHub, testClient)

	time.Sleep(10 * time.Millisecond)

	reqBody := strings.NewReader(`{"action":"git status","resource":"repo","reason":"test"}`)
	req := httptest.NewRequest(http.MethodPost, "/approvals/request", reqBody)
	req = req.WithContext(withRoleContext(req.Context(), &RoleContext{
		Role:   RoleOperator,
		UserID: "requestor-1",
	}))
	rec := httptest.NewRecorder()
	srv.handleApprovalRequestV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleApprovalRequestV1 status=%d, want %d", rec.Code, http.StatusOK)
	}
	var createResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	approvalID := createResp.ID
	if approvalID == "" {
		t.Fatalf("no approval id in response: %s", rec.Body.String())
	}

	var ev1 struct {
		Topic     string                 `json:"topic"`
		EventType string                 `json:"event_type"`
		Data      map[string]interface{} `json:"data"`
	}
	select {
	case msg := <-testClient.send:
		if err := json.Unmarshal(msg, &ev1); err != nil {
			t.Fatalf("unmarshal ws event: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for approval.requested ws event")
	}
	if ev1.EventType != "approval.requested" {
		t.Fatalf("event_type=%q, want %q", ev1.EventType, "approval.requested")
	}
	if got, _ := ev1.Data["approval_id"].(string); got != approvalID {
		t.Fatalf("approval_id=%q, want %q", got, approvalID)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/approvals/"+approvalID+"/approve", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", approvalID)
	req2 = req2.WithContext(context.WithValue(req2.Context(), chi.RouteCtxKey, rctx))
	req2 = req2.WithContext(withRoleContext(req2.Context(), &RoleContext{
		Role:   RoleAdmin,
		UserID: "approver-1",
	}))
	rec2 := httptest.NewRecorder()
	srv.handleApprovalApproveV1(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("handleApprovalApproveV1 status=%d, want %d", rec2.Code, http.StatusOK)
	}

	var ev2 struct {
		Topic     string                 `json:"topic"`
		EventType string                 `json:"event_type"`
		Data      map[string]interface{} `json:"data"`
	}
	select {
	case msg := <-testClient.send:
		if err := json.Unmarshal(msg, &ev2); err != nil {
			t.Fatalf("unmarshal ws event: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for approval.resolved ws event")
	}
	if ev2.EventType != "approval.resolved" {
		t.Fatalf("event_type=%q, want %q", ev2.EventType, "approval.resolved")
	}
	if got, _ := ev2.Data["approval_id"].(string); got != approvalID {
		t.Fatalf("approval_id=%q, want %q", got, approvalID)
	}
	if got, _ := ev2.Data["decision"].(string); got != "approved" {
		t.Fatalf("decision=%q, want %q", got, "approved")
	}

	srv.wsHub.UnregisterClient(testClient)
}

func TestWSHubPublish(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	// Give hub time to start
	time.Sleep(10 * time.Millisecond)

	// Publish should not block even with no clients
	hub.Publish("global:events", "test_event", map[string]interface{}{
		"message": "hello",
	})

	// Give time for event to be processed
	time.Sleep(20 * time.Millisecond)

	// Verify sequence incremented (happens in broadcastEvent)
	hub.seqMu.Lock()
	seq := hub.seq
	hub.seqMu.Unlock()
	if seq != 1 {
		t.Errorf("seq = %d, want 1", seq)
	}
}

// =============================================================================
// WebSocket Streaming Tests (bd-3ef1l)
// Tests for streaming event delivery and client subscription behavior
// =============================================================================

func TestWSHub_PaneOutputSequence(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	time.Sleep(10 * time.Millisecond)

	// Publish multiple pane output events
	for i := 0; i < 10; i++ {
		hub.Publish("panes:test:0", "pane.output", map[string]interface{}{
			"lines": []string{"output line " + string(rune('A'+i))},
			"seq":   i,
		})
	}

	time.Sleep(50 * time.Millisecond)

	// Verify sequence numbers
	hub.seqMu.Lock()
	finalSeq := hub.seq
	hub.seqMu.Unlock()

	if finalSeq != 10 {
		t.Errorf("expected final seq 10, got %d", finalSeq)
	}

	t.Logf("WS_STREAMING_TEST: hub assigned sequences 1-%d for 10 pane output events", finalSeq)
}

func TestWSHub_TopicFiltering(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	time.Sleep(10 * time.Millisecond)

	// Create two clients with different subscriptions
	paneClient := &WSClient{
		id:     "pane-watcher",
		hub:    hub,
		send:   make(chan []byte, 100),
		topics: make(map[string]struct{}),
	}
	paneClient.Subscribe([]string{"panes:*"})
	requireRegisterWSClient(t, hub, paneClient)

	sessionClient := &WSClient{
		id:     "session-watcher",
		hub:    hub,
		send:   make(chan []byte, 100),
		topics: make(map[string]struct{}),
	}
	sessionClient.Subscribe([]string{"sessions:*"})
	requireRegisterWSClient(t, hub, sessionClient)

	time.Sleep(20 * time.Millisecond)

	// Publish a pane event
	hub.Publish("panes:test:0", "pane.output", map[string]interface{}{"data": "pane"})

	// Publish a session event
	hub.Publish("sessions:test", "session.started", map[string]interface{}{"data": "session"})

	time.Sleep(50 * time.Millisecond)

	// Pane client should only receive pane event
	paneCount := 0
	for {
		select {
		case <-paneClient.send:
			paneCount++
		default:
			goto donePane
		}
	}
donePane:

	// Session client should only receive session event
	sessionCount := 0
	for {
		select {
		case <-sessionClient.send:
			sessionCount++
		default:
			goto doneSession
		}
	}
doneSession:

	if paneCount != 1 {
		t.Errorf("pane client expected 1 message, got %d", paneCount)
	}
	if sessionCount != 1 {
		t.Errorf("session client expected 1 message, got %d", sessionCount)
	}

	t.Logf("WS_STREAMING_TEST: topic filtering verified, pane_client=%d session_client=%d", paneCount, sessionCount)

	// Cleanup
	hub.UnregisterClient(paneClient)
	hub.UnregisterClient(sessionClient)
}

func TestWSHub_ClientBufferFull(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	time.Sleep(10 * time.Millisecond)

	// Create client with tiny buffer (1)
	slowClient := &WSClient{
		id:     "slow-client",
		hub:    hub,
		send:   make(chan []byte, 1), // Very small buffer
		topics: make(map[string]struct{}),
	}
	slowClient.Subscribe([]string{"panes:*"})
	requireRegisterWSClient(t, hub, slowClient)

	time.Sleep(20 * time.Millisecond)

	// Publish many events quickly - some should be dropped due to full buffer
	for i := 0; i < 50; i++ {
		hub.Publish("panes:test:0", "pane.output", map[string]interface{}{"idx": i})
	}

	time.Sleep(100 * time.Millisecond)

	// Count received messages
	received := 0
	for {
		select {
		case <-slowClient.send:
			received++
		default:
			goto done
		}
	}
done:

	// Should receive some but not all (buffer was full)
	if received >= 50 {
		t.Errorf("expected some messages to be dropped, but received all %d", received)
	}
	if received == 0 {
		t.Error("expected at least some messages to be received")
	}

	t.Logf("WS_STREAMING_TEST: backpressure test - sent 50, received %d (dropped %d)", received, 50-received)

	hub.UnregisterClient(slowClient)
}

func TestWSHub_GlobalWildcard(t *testing.T) {
	t.Parallel()
	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()

	time.Sleep(10 * time.Millisecond)

	// Client subscribed to everything
	globalClient := &WSClient{
		id:     "global-watcher",
		hub:    hub,
		send:   make(chan []byte, 100),
		topics: make(map[string]struct{}),
	}
	globalClient.Subscribe([]string{"*"})
	requireRegisterWSClient(t, hub, globalClient)

	time.Sleep(20 * time.Millisecond)

	// Publish to different topics
	hub.Publish("panes:test:0", "pane.output", map[string]interface{}{})
	hub.Publish("sessions:test", "session.started", map[string]interface{}{})
	hub.Publish("global:events", "system.event", map[string]interface{}{})

	// Global client should receive all 3 (deadline-bounded so CPU contention never flakes).
	received := 0
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for received < 3 {
		select {
		case <-globalClient.send:
			received++
		case <-deadline.C:
			goto done
		}
	}
done:

	if received != 3 {
		t.Errorf("global wildcard client expected 3 messages, got %d", received)
	}

	t.Logf("WS_STREAMING_TEST: global wildcard subscription received all %d events", received)

	hub.UnregisterClient(globalClient)
}

func TestMatchTopic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pattern string
		topic   string
		want    bool
	}{
		{"wildcard matches anything", "*", "sessions:foo", true},
		{"wildcard matches empty-like", "*", "x", true},
		{"exact match", "global", "global", true},
		{"exact mismatch", "global", "sessions:foo", false},
		{"prefix wildcard match", "sessions:*", "sessions:my-session", true},
		{"prefix wildcard mismatch", "sessions:*", "panes:foo", false},
		{"prefix wildcard exact prefix", "panes:*", "panes:test:0", true},
		{"empty pattern no match", "", "global", false},
		{"empty topic no match", "global", "", false},
		{"both empty", "", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchTopic(tc.pattern, tc.topic)
			if got != tc.want {
				t.Errorf("matchTopic(%q, %q) = %v, want %v", tc.pattern, tc.topic, got, tc.want)
			}
		})
	}
}

func TestSanitizeRequestID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", ""},
		{"alphanumeric", "abc123", "abc123"},
		{"with dashes", "req-123-abc", "req-123-abc"},
		{"with underscores", "req_123_abc", "req_123_abc"},
		{"with dots", "req.123.abc", "req.123.abc"},
		{"with colons", "req:123", "req.123"},
		{"with slashes", "req/path", "req/path"},
		{"strips special chars", "req<script>alert", "reqscriptalert"},
		{"strips spaces", "req 123", "req123"},
		{"truncates long input", strings.Repeat("a", 100), strings.Repeat("a", 64)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeRequestID(tc.input)
			if got != tc.want {
				t.Errorf("sanitizeRequestID(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		want bool
	}{
		{"empty", "", true},
		{"localhost", "localhost", true},
		{"LOCALHOST", "LOCALHOST", true},
		{"127.0.0.1", "127.0.0.1", true},
		{"::1", "::1", true},
		{"bracketed ::1", "[::1]", true},
		{"external IP", "192.168.1.1", false},
		{"domain", "example.com", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isLoopbackHost(tc.host)
			if got != tc.want {
				t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
			}
		})
	}
}

func TestOriginAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		origin    string
		allowlist []string
		want      bool
	}{
		{"empty origin always allowed", "", []string{"example.com"}, true},
		{"empty allowlist rejects", "http://evil.com", []string{}, false},
		{"wildcard allows all", "http://evil.com", []string{"*"}, true},
		{"hostname match", "http://example.com", []string{"example.com"}, true},
		{"hostname mismatch", "http://evil.com", []string{"example.com"}, false},
		{"full URL match", "http://localhost:3000", []string{"http://localhost:3000"}, true},
		{"port mismatch in full URL", "http://localhost:3001", []string{"http://localhost:3000"}, false},
		{"host:port match", "http://localhost:8080", []string{"localhost:8080"}, true},
		{"case insensitive", "http://Example.Com", []string{"example.com"}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := originAllowed(tc.origin, tc.allowlist)
			if got != tc.want {
				t.Errorf("originAllowed(%q, %v) = %v, want %v", tc.origin, tc.allowlist, got, tc.want)
			}
		})
	}
}

func TestFormatAge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		d    time.Duration
		want string
	}{
		{"seconds", 30 * time.Second, "just now"},
		{"minutes", 5 * time.Minute, "5m ago"},
		{"hours", 3 * time.Hour, "3h ago"},
		{"days", 48 * time.Hour, "2d ago"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatAge(tc.d)
			if got != tc.want {
				t.Errorf("formatAge(%v) = %q, want %q", tc.d, got, tc.want)
			}
		})
	}
}

func TestAttentionHeartbeatInterval(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		delivered int
		recovery  bool
		degraded  int
		base      time.Duration
		override  bool
		want      time.Duration
		streamAge time.Duration
	}{
		{
			name:     "override keeps explicit interval",
			base:     12 * time.Second,
			override: true,
			want:     12 * time.Second,
		},
		{
			name:      "recovery mode uses fast heartbeat",
			recovery:  true,
			base:      attentionHeartbeatIdleInterval,
			want:      attentionHeartbeatRecoveryInterval,
			streamAge: 500 * time.Millisecond,
		},
		{
			name:     "degraded sources stay chatty",
			degraded: 1,
			base:     attentionHeartbeatIdleInterval,
			want:     attentionHeartbeatIdleInterval,
		},
		{
			name:      "recent delivered activity stretches heartbeat",
			delivered: 2,
			base:      attentionHeartbeatIdleInterval,
			want:      attentionHeartbeatHighActivityInterval,
		},
		{
			name: "idle falls back to idle interval",
			base: attentionHeartbeatIdleInterval,
			want: attentionHeartbeatIdleInterval,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := attentionHeartbeatInterval(
				tc.streamAge,
				tc.delivered,
				tc.recovery,
				attentionHeartbeatSourceSummary{degraded: tc.degraded},
				tc.base,
				tc.override,
			)
			if got != tc.want {
				t.Fatalf("attentionHeartbeatInterval() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestClaimString(t *testing.T) {
	t.Parallel()

	claims := map[string]interface{}{
		"iss":    "https://auth.example.com",
		"number": float64(42),
		"empty":  "",
	}

	tests := []struct {
		name   string
		key    string
		wantV  string
		wantOK bool
	}{
		{"present string", "iss", "https://auth.example.com", true},
		{"missing key", "sub", "", false},
		{"non-string value", "number", "", false},
		{"empty string", "empty", "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := claimString(claims, tc.key)
			if ok != tc.wantOK || v != tc.wantV {
				t.Errorf("claimString(claims, %q) = (%q, %v), want (%q, %v)", tc.key, v, ok, tc.wantV, tc.wantOK)
			}
		})
	}
}

func TestClaimInt64(t *testing.T) {
	t.Parallel()

	claims := map[string]interface{}{
		"exp":             float64(1700000000),
		"string":          "not a number",
		"number":          json.Number("42"),
		"fractional":      float64(1700000000.5),
		"number_fraction": json.Number("42.5"),
		"nan":             math.NaN(),
		"positive_inf":    math.Inf(1),
		"negative_inf":    math.Inf(-1),
		"overflow":        float64(0x1p63),
		"underflow":       math.Nextafter(-0x1p63, math.Inf(-1)),
		"number_overflow": json.Number("9223372036854775808"),
	}

	tests := []struct {
		name   string
		key    string
		wantV  int64
		wantOK bool
	}{
		{"float64 value", "exp", 1700000000, true},
		{"json.Number value", "number", 42, true},
		{"fractional value", "fractional", 1700000000, true},
		{"fractional json.Number", "number_fraction", 42, true},
		{"NaN", "nan", 0, false},
		{"positive infinity", "positive_inf", 0, false},
		{"negative infinity", "negative_inf", 0, false},
		{"overflow", "overflow", 0, false},
		{"underflow", "underflow", 0, false},
		{"json.Number overflow", "number_overflow", 0, false},
		{"string value", "string", 0, false},
		{"missing key", "nbf", 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := claimInt64(claims, tc.key)
			if ok != tc.wantOK || v != tc.wantV {
				t.Errorf("claimInt64(claims, %q) = (%d, %v), want (%d, %v)", tc.key, v, ok, tc.wantV, tc.wantOK)
			}
		})
	}
}

func TestClaimAudienceContains(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		claims   map[string]interface{}
		expected string
		want     bool
	}{
		{"string aud match", map[string]interface{}{"aud": "my-app"}, "my-app", true},
		{"string aud mismatch", map[string]interface{}{"aud": "other-app"}, "my-app", false},
		{"array aud match", map[string]interface{}{"aud": []interface{}{"app1", "my-app"}}, "my-app", true},
		{"array aud mismatch", map[string]interface{}{"aud": []interface{}{"app1", "app2"}}, "my-app", false},
		{"missing aud", map[string]interface{}{}, "my-app", false},
		{"wrong type", map[string]interface{}{"aud": 42}, "my-app", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := claimAudienceContains(tc.claims, tc.expected)
			if got != tc.want {
				t.Errorf("claimAudienceContains(%v, %q) = %v, want %v", tc.claims, tc.expected, got, tc.want)
			}
		})
	}
}

func TestExtractBearerToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		auth string
		want string
	}{
		{"valid bearer", "Bearer my-token-123", "my-token-123"},
		{"bearer lowercase", "bearer my-token", "my-token"},
		{"BEARER uppercase", "BEARER my-token", "my-token"},
		{"empty header", "", ""},
		{"no bearer prefix", "Basic dXNlcjpwYXNz", ""},
		{"just bearer", "Bearer", ""},
		{"extra parts", "Bearer token extra", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := http.NewRequest("GET", "/", nil)
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			got := extractBearerToken(r)
			if got != tc.want {
				t.Errorf("extractBearerToken(auth=%q) = %q, want %q", tc.auth, got, tc.want)
			}
		})
	}
}

func TestExtractAPIKey(t *testing.T) {
	t.Parallel()

	t.Run("from X-API-Key header", func(t *testing.T) {
		r, _ := http.NewRequest("GET", "/", nil)
		r.Header.Set("X-API-Key", "api-key-123")
		got := extractAPIKey(r)
		if got != "api-key-123" {
			t.Errorf("extractAPIKey() = %q, want %q", got, "api-key-123")
		}
	})

	t.Run("falls back to bearer token", func(t *testing.T) {
		r, _ := http.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer fallback-token")
		got := extractAPIKey(r)
		if got != "fallback-token" {
			t.Errorf("extractAPIKey() = %q, want %q", got, "fallback-token")
		}
	})

	t.Run("X-API-Key takes priority", func(t *testing.T) {
		r, _ := http.NewRequest("GET", "/", nil)
		r.Header.Set("X-API-Key", "api-key")
		r.Header.Set("Authorization", "Bearer bearer-token")
		got := extractAPIKey(r)
		if got != "api-key" {
			t.Errorf("extractAPIKey() = %q, want %q (X-API-Key should take priority)", got, "api-key")
		}
	})

	t.Run("no key", func(t *testing.T) {
		r, _ := http.NewRequest("GET", "/", nil)
		got := extractAPIKey(r)
		if got != "" {
			t.Errorf("extractAPIKey() = %q, want empty", got)
		}
	})
}

func TestParseJWT(t *testing.T) {
	t.Parallel()

	// Build a valid JWT: header.payload.signature (base64url encoded)
	headerB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"key1"}`))
	payloadB64 := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://auth.example.com","sub":"user-1"}`))
	sigB64 := base64.RawURLEncoding.EncodeToString([]byte("fakesig"))
	validToken := headerB64 + "." + payloadB64 + "." + sigB64

	t.Run("valid JWT", func(t *testing.T) {
		header, claims, sigInput, sig, err := parseJWT(validToken)
		if err != nil {
			t.Fatalf("parseJWT() error: %v", err)
		}
		if header.Alg != "RS256" {
			t.Errorf("header.Alg = %q, want RS256", header.Alg)
		}
		if header.Kid != "key1" {
			t.Errorf("header.Kid = %q, want key1", header.Kid)
		}
		if claims["iss"] != "https://auth.example.com" {
			t.Errorf("claims[iss] = %v, want https://auth.example.com", claims["iss"])
		}
		if sigInput != headerB64+"."+payloadB64 {
			t.Error("signing input mismatch")
		}
		if len(sig) == 0 {
			t.Error("signature should not be empty")
		}
	})

	t.Run("invalid format", func(t *testing.T) {
		_, _, _, _, err := parseJWT("not.a.jwt.token")
		if err == nil {
			t.Error("expected error for invalid JWT format")
		}
	})

	t.Run("only two parts", func(t *testing.T) {
		_, _, _, _, err := parseJWT("two.parts")
		if err == nil {
			t.Error("expected error for two-part token")
		}
	})

	t.Run("invalid base64 header", func(t *testing.T) {
		_, _, _, _, err := parseJWT("!!!invalid." + payloadB64 + "." + sigB64)
		if err == nil {
			t.Error("expected error for invalid base64 header")
		}
	})
}

// TestToJSONMap tests the toJSONMap function for converting values to maps via JSON round-trip.
func TestToJSONMap(t *testing.T) {
	t.Parallel()

	t.Run("struct to map", func(t *testing.T) {
		type sample struct {
			Name  string `json:"name"`
			Count int    `json:"count"`
		}
		m, err := toJSONMap(sample{Name: "test", Count: 42})
		if err != nil {
			t.Fatalf("toJSONMap() error: %v", err)
		}
		if m["name"] != "test" {
			t.Errorf("m[name] = %v, want test", m["name"])
		}
		if m["count"] != float64(42) { // JSON numbers become float64
			t.Errorf("m[count] = %v, want 42", m["count"])
		}
	})

	t.Run("map passthrough", func(t *testing.T) {
		input := map[string]interface{}{"key": "value", "nested": map[string]interface{}{"inner": 123}}
		m, err := toJSONMap(input)
		if err != nil {
			t.Fatalf("toJSONMap() error: %v", err)
		}
		if m["key"] != "value" {
			t.Errorf("m[key] = %v, want value", m["key"])
		}
	})

	t.Run("nil input", func(t *testing.T) {
		m, err := toJSONMap(nil)
		if err != nil {
			t.Fatalf("toJSONMap(nil) error: %v", err)
		}
		if m == nil {
			t.Error("toJSONMap(nil) returned nil, want non-nil empty map")
		}
		if len(m) != 0 {
			t.Errorf("toJSONMap(nil) = %v, want empty map", m)
		}
	})

	t.Run("empty struct", func(t *testing.T) {
		type empty struct{}
		m, err := toJSONMap(empty{})
		if err != nil {
			t.Fatalf("toJSONMap(empty{}) error: %v", err)
		}
		if len(m) != 0 {
			t.Errorf("len(m) = %d, want 0", len(m))
		}
	})

	t.Run("unmarshalable type returns error", func(t *testing.T) {
		// Channels cannot be marshaled to JSON
		ch := make(chan int)
		_, err := toJSONMap(ch)
		if err == nil {
			t.Error("expected error for unmarshalable type")
		}
	})

	t.Run("non-object JSON returns error", func(t *testing.T) {
		// A slice marshals to JSON array, which cannot unmarshal to map
		slice := []string{"a", "b", "c"}
		_, err := toJSONMap(slice)
		if err == nil {
			t.Error("expected error when JSON result is not an object")
		}
	})
}

// TestIsLoopbackHostExtended adds edge cases for isLoopbackHost.
func TestIsLoopbackHostExtended(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		want bool
	}{
		// Note: localhost:port returns false because after SplitHostPort extracts "localhost",
		// ParseIP("localhost") returns nil since localhost is not a valid IP address.
		// Only literal IPs are recognized after port stripping.
		{"localhost with port returns false", "localhost:8080", false},
		{"127.0.0.1 with port", "127.0.0.1:3000", true},
		{"[::1] with port", "[::1]:8080", true},
		{"whitespace padded", "  localhost  ", true},
		{"whitespace padded IP with port", "  127.0.0.1:8080  ", true},
		{"external IP with port", "192.168.1.1:8080", false},
		{"invalid host:port:extra", "host:port:extra", false},
		{"only port number", ":8080", false},
		{"IPv6 no brackets with port (invalid)", "::1:8080", false}, // ambiguous, treated as IPv6
		{"loopback IPv6 long form", "0:0:0:0:0:0:0:1", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isLoopbackHost(tc.host)
			if got != tc.want {
				t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
			}
		})
	}
}

// TestOriginAllowedExtended adds edge cases for originAllowed.
func TestOriginAllowedExtended(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		origin    string
		allowlist []string
		want      bool
	}{
		{"invalid origin URL", "not-a-valid-url", []string{"example.com"}, false},
		{"origin with path ignored", "http://example.com/path", []string{"example.com"}, true},
		{"allowlist with empty strings", "http://example.com", []string{"", "  ", "example.com"}, true},
		{"scheme mismatch in full URL", "https://localhost:3000", []string{"http://localhost:3000"}, false},
		{"port in allowlist but not origin", "http://localhost", []string{"localhost:3000"}, false},
		{"multiple allowlist entries", "http://api.example.com", []string{"web.example.com", "api.example.com"}, true},
		{"allowlist with invalid URL", "http://example.com", []string{"://invalid", "example.com"}, true},
		// "://" parses with error (missing protocol scheme), so originAllowed returns false
		{"malformed origin with empty host", "://", []string{"*"}, false},
		{"URL with userinfo", "http://user:pass@example.com", []string{"example.com"}, true},
		{"allowlist full URL without port matches any port", "http://localhost:9999", []string{"http://localhost"}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := originAllowed(tc.origin, tc.allowlist)
			if got != tc.want {
				t.Errorf("originAllowed(%q, %v) = %v, want %v", tc.origin, tc.allowlist, got, tc.want)
			}
		})
	}
}

// TestGenerateRequestID tests the generateRequestID function.
func TestGenerateRequestID(t *testing.T) {
	t.Parallel()

	t.Run("returns non-empty string", func(t *testing.T) {
		id := generateRequestID()
		if id == "" {
			t.Error("generateRequestID() returned empty string")
		}
	})

	t.Run("returns 24 character hex string", func(t *testing.T) {
		id := generateRequestID()
		if len(id) != 24 { // 12 bytes = 24 hex chars
			t.Errorf("len(generateRequestID()) = %d, want 24", len(id))
		}
		// Verify it's valid hex
		for _, c := range id {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				t.Errorf("generateRequestID() contains non-hex char: %c", c)
			}
		}
	})

	t.Run("generates unique IDs", func(t *testing.T) {
		seen := make(map[string]bool)
		for i := 0; i < 100; i++ {
			id := generateRequestID()
			if seen[id] {
				t.Errorf("duplicate ID generated: %s", id)
			}
			seen[id] = true
		}
	})
}

// TestRequestIDFromContext tests the requestIDFromContext function.
func TestRequestIDFromContext(t *testing.T) {
	t.Parallel()

	t.Run("nil context returns empty", func(t *testing.T) {
		id := requestIDFromContext(context.TODO())
		if id != "" {
			t.Errorf("requestIDFromContext(nil) = %q, want empty", id)
		}
	})

	t.Run("context without request ID returns empty", func(t *testing.T) {
		ctx := context.Background()
		id := requestIDFromContext(ctx)
		if id != "" {
			t.Errorf("requestIDFromContext(background) = %q, want empty", id)
		}
	})

	t.Run("context with request ID returns value", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), requestIDKey, "test-request-123")
		id := requestIDFromContext(ctx)
		if id != "test-request-123" {
			t.Errorf("requestIDFromContext() = %q, want test-request-123", id)
		}
	})

	t.Run("context with wrong type returns empty", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), requestIDKey, 12345) // wrong type
		id := requestIDFromContext(ctx)
		if id != "" {
			t.Errorf("requestIDFromContext() = %q, want empty for wrong type", id)
		}
	})
}

// =============================================================================
// checkWSOrigin tests
// =============================================================================

// Local mode is the default, and WebSocket upgrades are exempt from CORS, so a
// local-mode bypass meant any page the operator visited could open a socket to
// 127.0.0.1 and subscribe to the attention journal, pane output, and mail. The
// allowlist applies in every mode now.
func TestCheckWSOrigin_LocalModeRejectsForeignOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeLocal}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://evil.com")
	if srv.checkWSOrigin(req) {
		t.Error("local mode must not accept a foreign origin (CSWSH)")
	}
}

func TestCheckWSOrigin_EmptyModeRejectsForeignOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: ""}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://evil.com")
	if srv.checkWSOrigin(req) {
		t.Error("empty auth mode must not accept a foreign origin (CSWSH)")
	}
}

// The local operator surfaces must keep working: the default allowlist carries no
// ports, so origin matching has to be port-insensitive on the hostname, exactly
// as the CORS middleware already was.
func TestCheckWSOrigin_LocalModeAllowsLocalhostWithPort(t *testing.T) {
	t.Parallel()
	for _, mode := range []AuthMode{AuthModeLocal, ""} {
		srv := &Server{auth: AuthConfig{Mode: mode}}
		for _, origin := range []string{
			"http://localhost:7337",
			"http://127.0.0.1:7337",
			"http://[::1]:7337",
		} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Origin", origin)
			if !srv.checkWSOrigin(req) {
				t.Errorf("mode %q rejected local operator origin %q", mode, origin)
			}
		}
	}
}

func TestCheckWSOrigin_NoOriginHeader(t *testing.T) {
	t.Parallel()
	srv := &Server{
		auth:               AuthConfig{Mode: AuthModeAPIKey, APIKey: "key"},
		corsAllowedOrigins: []string{"https://example.com"},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	// No Origin header
	if !srv.checkWSOrigin(req) {
		t.Error("no origin header should be accepted for non-browser clients")
	}
}

func TestCheckWSOrigin_AllowedOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{
		auth:               AuthConfig{Mode: AuthModeAPIKey, APIKey: "key"},
		corsAllowedOrigins: []string{"https://example.com", "https://app.example.com:8080"},
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://example.com")
	if !srv.checkWSOrigin(req) {
		t.Error("allowed origin should be accepted")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("Origin", "https://app.example.com:8080")
	if !srv.checkWSOrigin(req2) {
		t.Error("allowed origin with port should be accepted")
	}
}

func TestCheckWSOrigin_RejectedOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{
		auth:               AuthConfig{Mode: AuthModeAPIKey, APIKey: "key"},
		corsAllowedOrigins: []string{"https://example.com"},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://evil.com")
	if srv.checkWSOrigin(req) {
		t.Error("rejected origin should return false")
	}
}

func TestCheckWSOrigin_MalformedOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{
		auth:               AuthConfig{Mode: AuthModeAPIKey, APIKey: "key"},
		corsAllowedOrigins: []string{"https://example.com"},
	}

	// Missing scheme
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "//example.com")
	if srv.checkWSOrigin(req) {
		t.Error("origin with missing scheme should be rejected")
	}
}

func TestCheckWSOrigin_MalformedAllowedOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{
		auth:               AuthConfig{Mode: AuthModeAPIKey, APIKey: "key"},
		corsAllowedOrigins: []string{"not-a-url", "https://good.com"},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://good.com")
	if !srv.checkWSOrigin(req) {
		t.Error("should skip malformed allowed origins and still match valid ones")
	}
}

// =============================================================================
// extractAuthClaims tests
// =============================================================================

func TestExtractAuthClaims_NoClaims(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	claims := extractAuthClaims(req)
	if len(claims) != 0 {
		t.Errorf("expected empty claims, got %v", claims)
	}
}

func TestExtractAuthClaims_WithClaims(t *testing.T) {
	t.Parallel()
	authData := map[string]interface{}{
		"sub":   "user-123",
		"email": "user@example.com",
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), authContextKey, authData)
	req = req.WithContext(ctx)

	claims := extractAuthClaims(req)
	if claims["sub"] != "user-123" {
		t.Errorf("expected sub=user-123, got %v", claims["sub"])
	}
	if claims["email"] != "user@example.com" {
		t.Errorf("expected email, got %v", claims["email"])
	}
}

func TestExtractAuthClaims_WrongType(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), authContextKey, "not-a-map")
	req = req.WithContext(ctx)

	claims := extractAuthClaims(req)
	if len(claims) != 0 {
		t.Errorf("expected empty claims for wrong type, got %v", claims)
	}
}

// =============================================================================
// ValidateConfig additional branch tests
// =============================================================================

func TestValidateConfig_APIKeyNoKey(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Auth: AuthConfig{Mode: AuthModeAPIKey}, // No APIKey
	}
	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "requires --api-key") {
		t.Errorf("expected api-key error, got %v", err)
	}
}

func TestValidateConfig_OIDCMissingIssuer(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Host: "0.0.0.0",
		Auth: AuthConfig{
			Mode: AuthModeOIDC,
			OIDC: OIDCConfig{JWKSURL: "https://example.com/.well-known/jwks.json"},
		},
	}
	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "requires --oidc-issuer") {
		t.Errorf("expected oidc-issuer error, got %v", err)
	}
}

func TestValidateConfig_OIDCMissingJWKS(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Host: "0.0.0.0",
		Auth: AuthConfig{
			Mode: AuthModeOIDC,
			OIDC: OIDCConfig{Issuer: "https://example.com"},
		},
	}
	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "requires --oidc-jwks-url") {
		t.Errorf("expected oidc-jwks error, got %v", err)
	}
}

func TestValidateConfig_MTLSMissing(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Host: "0.0.0.0",
		Auth: AuthConfig{Mode: AuthModeMTLS},
	}
	err := ValidateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "requires --mtls") {
		t.Errorf("expected mtls error, got %v", err)
	}
}

func TestValidateConfig_InvalidAuthMode(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Auth: AuthConfig{Mode: "bogus_mode"},
	}
	err := ValidateConfig(cfg)
	if err == nil {
		t.Error("expected error for invalid auth mode")
	}
}

// ---------------------------------------------------------------------------
// corsMiddlewareFunc (33.3% → target higher)
// ---------------------------------------------------------------------------

func TestCorsMiddlewareFunc_ForbiddenOrigin(t *testing.T) {
	t.Parallel()
	srv := &Server{corsAllowedOrigins: []string{"https://good.com"}}
	handler := srv.corsMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called for forbidden origin")
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://evil.com")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

func TestCorsMiddlewareFunc_AllowedOriginSetsHeaders(t *testing.T) {
	t.Parallel()
	srv := &Server{corsAllowedOrigins: []string{"https://good.com"}}
	called := false
	handler := srv.corsMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("Origin", "https://good.com")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("next handler should be called for allowed origin")
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://good.com" {
		t.Errorf("expected ACAO=https://good.com, got %q", got)
	}
	if got := w.Header().Get("Vary"); got != "Origin" {
		t.Errorf("expected Vary=Origin, got %q", got)
	}
}

func TestCorsMiddlewareFunc_OptionsRequest(t *testing.T) {
	t.Parallel()
	srv := &Server{corsAllowedOrigins: []string{"https://good.com"}}
	handler := srv.corsMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called on options")
	}))
	req := httptest.NewRequest(http.MethodOptions, "/api", nil)
	req.Header.Set("Origin", "https://good.com")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	if methods := w.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(methods, http.MethodPatch) {
		t.Fatalf("expected PATCH in Access-Control-Allow-Methods, got %q", methods)
	}
	if headers := w.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(headers, "Idempotency-Key") {
		t.Fatalf("expected Idempotency-Key in Access-Control-Allow-Headers, got %q", headers)
	}
}

func TestCorsMiddlewareFunc_NoOriginPassesThrough(t *testing.T) {
	t.Parallel()
	srv := &Server{corsAllowedOrigins: []string{"https://good.com"}}
	called := false
	handler := srv.corsMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	// No Origin header
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("next handler should be called when no Origin header")
	}
}

// ---------------------------------------------------------------------------
// authMiddlewareFunc (40.0% → target higher)
// ---------------------------------------------------------------------------

func TestAuthMiddlewareFunc_LocalMode(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeLocal}}
	called := false
	handler := srv.authMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("local mode should pass through")
	}
}

func TestAuthMiddlewareFunc_EmptyMode(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: ""}}
	called := false
	handler := srv.authMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("empty mode should pass through")
	}
}

func TestAuthMiddlewareFunc_OptionsPassthrough(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}
	called := false
	handler := srv.authMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodOptions, "/api", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("OPTIONS should pass through regardless of auth mode")
	}
}

func TestAuthMiddlewareFunc_FailedAuth(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}
	handler := srv.authMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("next handler should not be called on auth failure")
	}))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("X-API-Key", "wrong-key")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestAuthMiddlewareFunc_SuccessfulAuth(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}
	called := false
	handler := srv.authMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	req.Header.Set("X-API-Key", "secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if !called {
		t.Error("next handler should be called after successful auth")
	}
}

// ---------------------------------------------------------------------------
// authenticateRequest (66.7% → covers unsupported mode path)
// ---------------------------------------------------------------------------

func TestAuthenticateRequest_UnsupportedMode(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: "foobar"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	_, err := srv.authenticateRequest(req)
	if err == nil {
		t.Error("expected error for unsupported auth mode")
	}
	if !strings.Contains(err.Error(), "unsupported auth mode") {
		t.Errorf("expected 'unsupported auth mode' error, got: %v", err)
	}
}

func TestAuthenticateRequest_APIKeyPath(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "key123"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-API-Key", "key123")
	if _, err := srv.authenticateRequest(req); err != nil {
		t.Errorf("expected nil error, got: %v", err)
	}
}

func TestAuthenticateRequest_MTLSPath(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeMTLS}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.TLS = &tls.ConnectionState{
		PeerCertificates: []*x509.Certificate{{}},
	}
	if _, err := srv.authenticateRequest(req); err != nil {
		t.Errorf("expected nil error for mTLS, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// authenticateAPIKey (75.0% → covers invalid key branch)
// ---------------------------------------------------------------------------

func TestAuthenticateAPIKey_InvalidKey(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "correct-key"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-API-Key", "wrong-key")
	err := srv.authenticateAPIKey(req)
	if err == nil || !strings.Contains(err.Error(), "invalid api key") {
		t.Errorf("expected 'invalid api key' error, got: %v", err)
	}
}

func TestAuthenticateAPIKey_MissingKey(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "correct-key"}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	err := srv.authenticateAPIKey(req)
	if err == nil || !strings.Contains(err.Error(), "missing api key") {
		t.Errorf("expected 'missing api key' error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// parseJWT (78.9% → covers error branches)
// ---------------------------------------------------------------------------

func TestParseJWT_InvalidFormat(t *testing.T) {
	t.Parallel()
	_, _, _, _, err := parseJWT("not.a.valid.jwt.too.many.parts")
	if err == nil || !strings.Contains(err.Error(), "invalid jwt format") {
		t.Errorf("expected 'invalid jwt format' error, got: %v", err)
	}
}

func TestParseJWT_BadHeaderBase64(t *testing.T) {
	t.Parallel()
	_, _, _, _, err := parseJWT("!!!bad-base64.eyJ0ZXN0IjoxfQ.sig")
	if err == nil || !strings.Contains(err.Error(), "decode jwt header") {
		t.Errorf("expected header decode error, got: %v", err)
	}
}

func TestParseJWT_BadPayloadBase64(t *testing.T) {
	t.Parallel()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	_, _, _, _, err := parseJWT(header + ".!!!bad.sig")
	if err == nil || !strings.Contains(err.Error(), "decode jwt payload") {
		t.Errorf("expected payload decode error, got: %v", err)
	}
}

func TestParseJWT_BadSignatureBase64(t *testing.T) {
	t.Parallel()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user"}`))
	_, _, _, _, err := parseJWT(header + "." + payload + ".!!!bad")
	if err == nil || !strings.Contains(err.Error(), "decode jwt signature") {
		t.Errorf("expected signature decode error, got: %v", err)
	}
}

func TestParseJWT_InvalidHeaderJSON(t *testing.T) {
	t.Parallel()
	header := base64.RawURLEncoding.EncodeToString([]byte(`not-json`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user"}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte(`sig`))
	_, _, _, _, err := parseJWT(header + "." + payload + "." + sig)
	if err == nil || !strings.Contains(err.Error(), "parse jwt header") {
		t.Errorf("expected header parse error, got: %v", err)
	}
}

func TestParseJWT_InvalidPayloadJSON(t *testing.T) {
	t.Parallel()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`not-json`))
	sig := base64.RawURLEncoding.EncodeToString([]byte(`sig`))
	_, _, _, _, err := parseJWT(header + "." + payload + "." + sig)
	if err == nil || !strings.Contains(err.Error(), "parse jwt payload") {
		t.Errorf("expected payload parse error, got: %v", err)
	}
}

func TestParseJWT_ValidToken(t *testing.T) {
	t.Parallel()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"key1"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user-123","iss":"https://example.com"}`))
	sig := base64.RawURLEncoding.EncodeToString([]byte(`fakesig`))
	h, claims, signingInput, sigBytes, err := parseJWT(header + "." + payload + "." + sig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if h.Alg != "RS256" {
		t.Errorf("expected alg=RS256, got %q", h.Alg)
	}
	if h.Kid != "key1" {
		t.Errorf("expected kid=key1, got %q", h.Kid)
	}
	if claims["sub"] != "user-123" {
		t.Errorf("expected sub=user-123, got %v", claims["sub"])
	}
	if signingInput != header+"."+payload {
		t.Errorf("unexpected signing input: %q", signingInput)
	}
	if len(sigBytes) == 0 {
		t.Error("expected non-empty signature bytes")
	}
}

// ---------------------------------------------------------------------------
// parseRSAPublicKey (72.7% → covers error branches)
// ---------------------------------------------------------------------------

func TestParseRSAPublicKey_Valid(t *testing.T) {
	t.Parallel()
	// Generate a real RSA key and extract n/e
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("key gen: %v", err)
	}
	nStr := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
	eStr := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())
	pub, err := parseRSAPublicKey(nStr, eStr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pub.N.Cmp(key.N) != 0 {
		t.Error("modulus mismatch")
	}
	if pub.E != key.E {
		t.Errorf("exponent mismatch: got %d, want %d", pub.E, key.E)
	}
}

func TestParseRSAPublicKey_BadN(t *testing.T) {
	t.Parallel()
	_, err := parseRSAPublicKey("!!!bad-base64", base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}))
	if err == nil || !strings.Contains(err.Error(), "decode jwk n") {
		t.Errorf("expected n decode error, got: %v", err)
	}
}

func TestParseRSAPublicKey_BadE(t *testing.T) {
	t.Parallel()
	nStr := base64.RawURLEncoding.EncodeToString([]byte{0x01})
	_, err := parseRSAPublicKey(nStr, "!!!bad-base64")
	if err == nil || !strings.Contains(err.Error(), "decode jwk e") {
		t.Errorf("expected e decode error, got: %v", err)
	}
}

func TestParseRSAPublicKey_ZeroExponent(t *testing.T) {
	t.Parallel()
	nStr := base64.RawURLEncoding.EncodeToString([]byte{0x01})
	eStr := base64.RawURLEncoding.EncodeToString([]byte{}) // empty = zero exponent
	_, err := parseRSAPublicKey(nStr, eStr)
	if err == nil || !strings.Contains(err.Error(), "invalid jwk exponent") {
		t.Errorf("expected exponent error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// claimInt64 (90.0% → covers json.Number error path)
// ---------------------------------------------------------------------------

func TestClaimInt64_JsonNumberError(t *testing.T) {
	t.Parallel()
	claims := map[string]interface{}{
		"val": json.Number("not-a-number"),
	}
	_, ok := claimInt64(claims, "val")
	if ok {
		t.Error("expected ok=false for non-numeric json.Number")
	}
}

func TestClaimInt64_UnsupportedType(t *testing.T) {
	t.Parallel()
	claims := map[string]interface{}{
		"val": "string-value",
	}
	_, ok := claimInt64(claims, "val")
	if ok {
		t.Error("expected ok=false for string type")
	}
}

// ---------------------------------------------------------------------------
// writeSuccessResponse (85.7% → covers nil data + empty requestID)
// ---------------------------------------------------------------------------

func TestWriteSuccessResponse_NilData(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	writeSuccessResponse(w, http.StatusOK, nil, "")
	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json decode error: %v", err)
	}
	if resp["success"] != true {
		t.Error("expected success=true")
	}
	if _, exists := resp["request_id"]; exists {
		t.Error("expected no request_id when empty")
	}
}

func TestWriteSuccessResponse_WithRequestID(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	writeSuccessResponse(w, http.StatusCreated, map[string]interface{}{"foo": "bar"}, "req-123")
	if w.Code != http.StatusCreated {
		t.Errorf("expected 201, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json decode error: %v", err)
	}
	if resp["request_id"] != "req-123" {
		t.Errorf("expected request_id=req-123, got %v", resp["request_id"])
	}
	if resp["foo"] != "bar" {
		t.Errorf("expected foo=bar, got %v", resp["foo"])
	}
}

// ---------------------------------------------------------------------------
// writeErrorResponse (90.0% → covers hint extraction path)
// ---------------------------------------------------------------------------

func TestWriteErrorResponse_WithHint(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	details := map[string]interface{}{
		"hint":  "try using a different key",
		"extra": "detail",
	}
	writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest, "bad input", details, "req-456")
	var resp APIError
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json decode error: %v", err)
	}
	if resp.Hint != "try using a different key" {
		t.Errorf("expected hint, got %q", resp.Hint)
	}
	if resp.Details == nil || resp.Details["extra"] != "detail" {
		t.Errorf("expected extra detail preserved, got %v", resp.Details)
	}
}

func TestWriteErrorResponse_HintOnlyDetail(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	details := map[string]interface{}{
		"hint": "only hint, no other details",
	}
	writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest, "bad", details, "")
	var resp APIError
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json decode error: %v", err)
	}
	if resp.Hint != "only hint, no other details" {
		t.Errorf("expected hint, got %q", resp.Hint)
	}
	// When hint is the only detail, details should be nil after extraction
	if resp.Details != nil {
		t.Errorf("expected nil details after hint extraction, got %v", resp.Details)
	}
}

// ---------------------------------------------------------------------------
// loggingMiddleware (75.0% → covers reqID branch)
// ---------------------------------------------------------------------------

type fakeAttentionStreamFeed struct {
	mu                 sync.Mutex
	stats              robot.JournalStats
	replayEvents       []robot.AttentionEvent
	replayNewest       int64
	replayErr          error
	onReplay           func()
	subscriber         robot.AttentionHandler
	streamReadCursors  []int64
	streamReadErrors   map[int64]error
	streamReadFailures chan int64
}

func (f *fakeAttentionStreamFeed) Stats() robot.JournalStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func (f *fakeAttentionStreamFeed) Scope(session string) (robot.AttentionScope, error) {
	return robot.AttentionScope{Session: session}, nil
}

func (f *fakeAttentionStreamFeed) Replay(sinceCursor int64, limit int) ([]robot.AttentionEvent, int64, error) {
	f.mu.Lock()
	var onReplay func()
	if sinceCursor >= 0 {
		onReplay, f.onReplay = f.onReplay, nil
	}
	f.mu.Unlock()
	if onReplay != nil {
		onReplay()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var events []robot.AttentionEvent
	if sinceCursor >= 0 {
		for _, event := range f.replayEvents {
			if event.Cursor > sinceCursor {
				events = append(events, event)
				if limit > 0 && len(events) >= limit {
					break
				}
			}
		}
	}
	return events, f.replayNewest, f.replayErr
}

func (f *fakeAttentionStreamFeed) ReplayForStream(sinceCursor int64, limit int) ([]robot.AttentionEvent, int64, error) {
	f.mu.Lock()
	stats, newest, replayErr := f.stats, f.replayNewest, f.replayErr
	var streamErr error
	if sinceCursor >= 0 {
		f.streamReadCursors = append(f.streamReadCursors, sinceCursor)
		streamErr = f.streamReadErrors[sinceCursor]
		delete(f.streamReadErrors, sinceCursor)
	}
	failures := f.streamReadFailures
	f.mu.Unlock()
	if sinceCursor < 0 {
		return nil, newest, nil
	}
	if streamErr != nil {
		select {
		case failures <- sinceCursor:
		default:
		}
		return nil, newest, streamErr
	}
	if expired, earliest := attentionCursorExpired(sinceCursor, stats); expired && replayErr == nil {
		return nil, newest, &robot.CursorExpiredError{
			RequestedCursor: sinceCursor,
			EarliestCursor:  earliest,
			RetentionPeriod: stats.RetentionPeriod,
		}
	}
	return f.Replay(sinceCursor, limit)
}

func (f *fakeAttentionStreamFeed) Subscribe(handler robot.AttentionHandler) func() {
	f.mu.Lock()
	f.subscriber = handler
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.subscriber = nil
	}
}

func (f *fakeAttentionStreamFeed) hasSubscriber() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscriber != nil
}

func (f *fakeAttentionStreamFeed) commit(events ...robot.AttentionEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, event := range events {
		f.replayEvents = append(f.replayEvents, event)
		f.replayNewest = max(f.replayNewest, event.Cursor)
		f.stats.NewestCursor = max(f.stats.NewestCursor, event.Cursor)
		if f.stats.OldestCursor == 0 {
			f.stats.OldestCursor = event.Cursor
		}
	}
	f.stats.Count = len(f.replayEvents)
}

func (f *fakeAttentionStreamFeed) emit(event robot.AttentionEvent) {
	f.commit(event)
	f.mu.Lock()
	handler := f.subscriber
	f.mu.Unlock()
	if handler != nil {
		handler(event)
	}
}

func TestPrepareAttentionStream_ReplayBoundaryPreservesLiveEvents(t *testing.T) {
	t.Parallel()

	liveEvent := robot.AttentionEvent{Cursor: 2, Summary: "live"}
	feed := &fakeAttentionStreamFeed{
		stats: robot.JournalStats{
			Count:           1,
			OldestCursor:    1,
			NewestCursor:    1,
			RetentionPeriod: time.Hour,
		},
		replayEvents: []robot.AttentionEvent{
			{Cursor: 1, Summary: "baseline"},
		},
		replayNewest: 1,
	}
	feed.onReplay = func() {
		feed.emit(liveEvent)
	}

	prepared, err := prepareAttentionStream(feed, 0, 4)
	if err != nil {
		t.Fatalf("prepareAttentionStream() error = %v", err)
	}
	defer prepared.unsubscribe()

	if prepared.replayBoundary != 1 {
		t.Fatalf("replayBoundary = %d, want 1", prepared.replayBoundary)
	}
	if len(prepared.replayEvents) != 1 || prepared.replayEvents[0].Cursor != 1 {
		t.Fatalf("replayEvents = %+v, want only cursor 1", prepared.replayEvents)
	}

	select {
	case got := <-prepared.eventCh:
		if got.Cursor != liveEvent.Cursor {
			t.Fatalf("live event cursor = %d, want %d", got.Cursor, liveEvent.Cursor)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("live event inserted during replay was not followed after the boundary")
	}
}

func TestAttentionStreamFollowerPagesThroughBackpressureAndCancels(t *testing.T) {
	t.Parallel()
	feed := &fakeAttentionStreamFeed{}
	rows := make([]robot.AttentionEvent, 600)
	for i := range rows {
		rows[i] = robot.AttentionEvent{Cursor: int64(i + 1), Summary: fmt.Sprintf("external row %d", i+1)}
	}
	feed.commit(rows...)
	prepared := &preparedAttentionStream{
		eventCh: make(chan robot.AttentionEvent, 1), errorCh: make(chan error, 1), doneCh: make(chan struct{}),
	}
	stopped := make(chan struct{})
	go func() {
		prepared.follow(feed, nil)
		close(stopped)
	}()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() { close(prepared.doneCh) })
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("follower remained blocked after cancellation")
		}
	}
	defer stop()
	waitForFullBuffer := func() {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for len(prepared.eventCh) != cap(prepared.eventCh) {
			select {
			case <-deadline.C:
				t.Fatal("follower did not fill its bounded output buffer")
			case <-ticker.C:
			}
		}
	}
	waitForFullBuffer()
	// Another writer can commit while the one-slot delivery queue is full.
	// Draining must cross multiple replay pages without dropping any cursor.
	feed.commit(robot.AttentionEvent{Cursor: 601, Summary: "committed while reader blocked"})
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for cursor := int64(1); cursor <= 601; cursor++ {
		select {
		case event := <-prepared.eventCh:
			if event.Cursor != cursor {
				t.Fatalf("bounded follower delivered cursor %d, want %d", event.Cursor, cursor)
			}
		case err := <-prepared.errorCh:
			t.Fatalf("bounded follower failed: %v", err)
		case <-deadline.C:
			t.Fatalf("bounded follower stalled before cursor %d", cursor)
		}
	}
	feed.commit(robot.AttentionEvent{Cursor: 602}, robot.AttentionEvent{Cursor: 603})
	waitForFullBuffer()
	stop()
}

func TestAttentionStreamFollowerRetriesTransientReadWithoutSkipping(t *testing.T) {
	t.Parallel()
	feed := &fakeAttentionStreamFeed{
		streamReadErrors:   map[int64]error{1: errors.New("transient SQLite read failure")},
		streamReadFailures: make(chan int64, 1),
	}
	prepared, err := prepareAttentionStream(feed, -1, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.unsubscribe()
	readCursor := func(want int64) {
		t.Helper()
		select {
		case event := <-prepared.eventCh:
			if event.Cursor != want {
				t.Fatalf("follower delivered cursor %d, want %d", event.Cursor, want)
			}
		case err := <-prepared.errorCh:
			t.Fatalf("transient read failure terminated the follower: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatalf("follower did not deliver cursor %d", want)
		}
	}
	feed.commit(robot.AttentionEvent{Cursor: 1})
	readCursor(1)
	// These commits have no local callback; the poll after the failed read
	// must retry cursor 1 instead of adopting the newer source watermark.
	feed.commit(robot.AttentionEvent{Cursor: 2}, robot.AttentionEvent{Cursor: 3})
	select {
	case cursor := <-feed.streamReadFailures:
		if cursor != 1 {
			t.Fatalf("injected failure at cursor %d, want 1", cursor)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower did not encounter the transient read failure")
	}
	readCursor(2)
	readCursor(3)
	feed.mu.Lock()
	var retries int
	for _, cursor := range feed.streamReadCursors {
		if cursor == 1 {
			retries++
		}
	}
	feed.mu.Unlock()
	if retries < 2 {
		t.Fatalf("cursor 1 was read %d times, want failure followed by retry", retries)
	}
	prepared.unsubscribe()
	if feed.hasSubscriber() {
		t.Fatal("cancelled follower retained its wake-up callback")
	}
}

func TestAttentionStreamFollowerStopsOnUnresumableHistory(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "cursor_expired", err: &robot.CursorExpiredError{RequestedCursor: 10, EarliestCursor: 12, RetentionPeriod: time.Hour}},
		{name: "durability_lost", err: robot.ErrAttentionDurabilityLost},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			feed := &fakeAttentionStreamFeed{streamReadErrors: map[int64]error{10: test.err}}
			feed.commit(robot.AttentionEvent{Cursor: 10})
			prepared := &preparedAttentionStream{
				replayBoundary: 10,
				eventCh:        make(chan robot.AttentionEvent, 1), errorCh: make(chan error, 1), doneCh: make(chan struct{}),
			}
			defer close(prepared.doneCh)
			stopped := make(chan struct{})
			go func() {
				prepared.follow(feed, nil)
				close(stopped)
			}()
			select {
			case err := <-prepared.errorCh:
				if !errors.Is(err, test.err) {
					t.Fatalf("terminal error=%v, want %v", err, test.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("follower did not surface its terminal replay error")
			}
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("follower kept polling after history became unresumable")
			}
			feed.commit(robot.AttentionEvent{Cursor: 13})
			select {
			case event := <-prepared.eventCh:
				t.Fatalf("follower crossed missing history to cursor %d", event.Cursor)
			default:
			}
		})
	}
}

func TestWriteAttentionReplay_AdvancesCursorToLastDeliveredEvent(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	events := []robot.AttentionEvent{
		{Cursor: 4, Session: "alpha", Summary: "first"},
		{Cursor: 7, Session: "alpha", Summary: "second"},
	}

	finalCursor, delivered, err := (&Server{}).writeAttentionReplay(rec, rec, events, nil, robot.AttentionScope{}, nil, 2)
	if err != nil {
		t.Fatalf("writeAttentionReplay() error = %v", err)
	}
	if delivered != 2 {
		t.Fatalf("delivered = %d, want 2", delivered)
	}
	if finalCursor != 7 {
		t.Fatalf("finalCursor = %d, want 7", finalCursor)
	}

	body := rec.Body.String()
	if strings.Count(body, "event: attention") != 2 {
		t.Fatalf("expected 2 replayed attention events, got body %q", body)
	}
	if !rec.Flushed {
		t.Fatal("expected replay writer to flush")
	}
}

func TestWriteAttentionReplay_SuppressesReplayHeartbeatEventsAndPreservesCursor(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	events := []robot.AttentionEvent{
		{Cursor: 12, Type: robot.EventType(robot.DefaultTransportLiveness.HeartbeatType), Summary: "heartbeat"},
		{Cursor: 7, Session: "alpha", Summary: "real"},
	}

	finalCursor, delivered, err := (&Server{}).writeAttentionReplay(rec, rec, events, nil, robot.AttentionScope{}, nil, 10)
	if err != nil {
		t.Fatalf("writeAttentionReplay() error = %v", err)
	}
	if delivered != 1 {
		t.Fatalf("delivered = %d, want 1", delivered)
	}
	if finalCursor != 12 {
		t.Fatalf("finalCursor = %d, want 12", finalCursor)
	}

	body := rec.Body.String()
	if strings.Contains(body, "heartbeat") {
		t.Fatalf("replay should not emit transport heartbeat events: %q", body)
	}
	if strings.Count(body, "event: attention") != 1 {
		t.Fatalf("expected 1 replayed attention event, got body %q", body)
	}
}

func TestPrepareAttentionStream_CursorExpired(t *testing.T) {
	t.Parallel()

	feed := &fakeAttentionStreamFeed{
		stats: robot.JournalStats{
			Count:           3,
			OldestCursor:    10,
			NewestCursor:    12,
			RetentionPeriod: time.Hour,
		},
		replayNewest: 12,
	}

	prepared, err := prepareAttentionStream(feed, 5, 4)
	if err == nil {
		t.Fatal("expected cursor-expired error")
	}
	if prepared != nil {
		t.Fatalf("prepared stream = %#v, want nil on error", prepared)
	}

	var cursorErr *robot.CursorExpiredError
	if !errors.As(err, &cursorErr) {
		t.Fatalf("error = %T, want *robot.CursorExpiredError", err)
	}
	if cursorErr.EarliestCursor != 10 {
		t.Fatalf("EarliestCursor = %d, want 10", cursorErr.EarliestCursor)
	}
	if feed.hasSubscriber() {
		t.Fatal("subscriber should be released after cursor-expired setup failure")
	}
}

// TestWSAttentionSubscription tests WebSocket attention subscription with durable semantics.
func TestWSAttentionSubscription(t *testing.T) {

	// Install test attention feed
	feed, stats := installServeTestAttentionFeed(t)
	_ = stats

	// Create server and client
	srv := New(Config{})
	srv.ensureWSHubRunning()
	defer srv.wsHub.Stop()

	client := &WSClient{
		id:     "attention-ws-client",
		hub:    srv.wsHub,
		send:   make(chan []byte, 256),
		topics: make(map[string]struct{}),
	}

	// Test subscription with cursor
	msg := WSMessage{
		Type:      WSMsgSubscribe,
		RequestID: "sub-req-1",
		Data: map[string]interface{}{
			"topics":       []interface{}{"attention"},
			"since_cursor": float64(0), // Start from beginning
		},
	}

	result := client.handleAttentionSubscribe(msg, []string{"attention"})

	// Verify subscription result
	if result["subscribed"] != true {
		t.Fatalf("expected subscribed=true, got %v", result["subscribed"])
	}
	if result["error"] != nil {
		t.Fatalf("unexpected error: %v", result["error"])
	}

	// Verify cursor info is present
	if _, ok := result["oldest_cursor"]; !ok {
		t.Fatal("expected oldest_cursor in result")
	}
	if _, ok := result["newest_cursor"]; !ok {
		t.Fatal("expected newest_cursor in result")
	}

	// Verify attention subscription is active
	client.attentionSubMu.Lock()
	sub := client.attentionSub
	client.attentionSubMu.Unlock()

	if sub == nil || !sub.Active {
		t.Fatal("expected attention subscription to be active")
	}
	if !client.isSubscribed("attention") {
		t.Fatal("durable attention subscription must retain requested topic state")
	}

	// Publish an event and verify it's delivered
	feed.Append(robot.AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339),
		Session:       "test-session",
		Category:      robot.EventCategoryAgent,
		Type:          robot.EventTypeAgentStateChange,
		Actionability: robot.ActionabilityInteresting,
		Severity:      robot.SeverityInfo,
		Summary:       "Test event for WebSocket",
	})

	// Wait for event delivery
	select {
	case msg := <-client.send:
		var event WSEvent
		if err := json.Unmarshal(msg, &event); err != nil {
			t.Fatalf("failed to unmarshal event: %v", err)
		}
		if event.Topic != "attention" {
			t.Fatalf("expected topic=attention, got %s", event.Topic)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for attention event")
	}

	// Clean up
	client.cancelAttentionSubscription()
}

func TestServerAttentionSubscriptionDeliversLiveEventOnce(t *testing.T) {
	if runIsolatedServeTest(t) {
		return
	}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 8, HeartbeatInterval: 0})
	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release reserved local port: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv := New(Config{Host: "127.0.0.1", Port: port})
	startErr := make(chan error, 1)
	go func() {
		startErr <- srv.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-startErr:
			if err != nil {
				t.Errorf("server shutdown: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("timed out waiting for server shutdown")
		}
	})

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/api/v1/ws", port)
	var conn *websocket.Conn
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		conn, _, err = websocket.DefaultDialer.Dial(wsURL, nil)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial running server: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteJSON(WSMessage{
		Type:      WSMsgSubscribe,
		RequestID: "attention-live-once",
		Data: map[string]interface{}{
			"topics":       []string{"attention"},
			"since_cursor": -1,
		},
	}); err != nil {
		t.Fatalf("subscribe to attention: %v", err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read subscription acknowledgement: %v", err)
	}

	feed.Append(robot.AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Session:       "live-session",
		Category:      robot.EventCategoryAgent,
		Type:          robot.EventTypeAgentStateChange,
		Actionability: robot.ActionabilityInteresting,
		Severity:      robot.SeverityInfo,
		Summary:       "single live websocket delivery",
	})

	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, message, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read live attention event: %v", err)
	}
	var event WSEvent
	if err := json.Unmarshal(message, &event); err != nil {
		t.Fatalf("unmarshal live attention event: %v", err)
	}
	if event.Topic != "attention" {
		t.Fatalf("event topic = %q, want attention", event.Topic)
	}
	if event.EventType != string(robot.EventTypeAgentStateChange) {
		t.Fatalf("event type = %q, want %q", event.EventType, robot.EventTypeAgentStateChange)
	}

	conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("received duplicate live attention event")
	} else if networkErr, ok := err.(net.Error); !ok || !networkErr.Timeout() {
		t.Fatalf("read after live attention event = %v, want timeout", err)
	}
}

func TestWSAttentionSubscriptionReplacementRemovesOldTopics(t *testing.T) {
	installServeTestAttentionFeed(t)
	client := &WSClient{
		id:     "attention-replacement-client",
		hub:    NewWSHub(),
		send:   make(chan []byte, 4),
		topics: make(map[string]struct{}),
	}
	defer client.cancelAttentionSubscription()

	msg := WSMessage{Type: WSMsgSubscribe, Data: map[string]interface{}{"since_cursor": float64(-1)}}
	client.handleAttentionSubscribe(msg, []string{"attention:alpha"})
	client.handleAttentionSubscribe(msg, []string{"attention:beta"})

	topics := client.Topics()
	if len(topics) != 1 || topics[0] != "attention:beta" {
		t.Fatalf("topics after replacement = %v, want [attention:beta]", topics)
	}
}

// TestWSAttentionSubscriptionCursorExpired tests cursor expiration handling.
func TestWSAttentionSubscriptionCursorExpired(t *testing.T) {

	// Install test attention feed with known state
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       10,
		RetentionPeriod:   time.Millisecond,
		HeartbeatInterval: 0,
	})

	// Publish events to establish cursor range
	for i := 0; i < 5; i++ {
		feed.Append(robot.AttentionEvent{
			Ts:       time.Now().UTC().Format(time.RFC3339),
			Category: robot.EventCategoryAgent,
			Type:     robot.EventTypeAgentStateChange,
			Summary:  "Event " + strconv.Itoa(i),
		})
	}

	// Wait for retention to expire
	time.Sleep(10 * time.Millisecond)

	// Publish more events to shift the window
	for i := 0; i < 5; i++ {
		feed.Append(robot.AttentionEvent{
			Ts:       time.Now().UTC().Format(time.RFC3339),
			Category: robot.EventCategoryAgent,
			Type:     robot.EventTypeAgentStateChange,
			Summary:  "New Event " + strconv.Itoa(i),
		})
	}

	oldFeed := robot.GetAttentionFeed()
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() { robot.SetAttentionFeed(oldFeed) })

	// Create client and try to subscribe with old cursor
	client := &WSClient{
		id:     "cursor-expired-client",
		hub:    NewWSHub(),
		send:   make(chan []byte, 256),
		topics: make(map[string]struct{}),
	}

	msg := WSMessage{
		Type:      WSMsgSubscribe,
		RequestID: "sub-expired",
		Data: map[string]interface{}{
			"topics":       []interface{}{"attention"},
			"since_cursor": float64(1), // Very old cursor
		},
	}

	result := client.handleAttentionSubscribe(msg, []string{"attention"})

	// Verify cursor expiration error
	if result["error_code"] != robot.ErrCodeCursorExpired {
		t.Fatalf("expected error_code=%s, got %v", robot.ErrCodeCursorExpired, result["error_code"])
	}
	if result["resync_hint"] == nil {
		t.Fatal("expected resync_hint in cursor expired response")
	}
}

func TestWSSubscribeRejectsExpiredAttentionCursor(t *testing.T) {
	feed, _ := installServeTestAttentionFeed(t)
	_, sinceCursor := expiredServeTestAttentionCursor(t, feed)

	client := &WSClient{
		id:     "expired-subscribe-client",
		hub:    NewWSHub(),
		send:   make(chan []byte, 1),
		topics: make(map[string]struct{}),
	}
	client.handleSubscribe(WSMessage{
		Type:      WSMsgSubscribe,
		RequestID: "expired-subscribe",
		Data: map[string]interface{}{
			"topics":       []interface{}{"attention", "sessions:proj"},
			"since_cursor": float64(sinceCursor),
		},
	})

	select {
	case payload := <-client.send:
		var response WSError
		if err := json.Unmarshal(payload, &response); err != nil {
			t.Fatalf("decode WebSocket response: %v", err)
		}
		if response.Type != WSMsgError || response.Code != robot.ErrCodeCursorExpired {
			t.Fatalf("response = %+v, want cursor-expired error", response)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a cursor-expired WebSocket error")
	}

	if topics := client.Topics(); len(topics) != 0 {
		t.Fatalf("failed subscription committed topics: %v", topics)
	}
	client.attentionSubMu.Lock()
	subscription := client.attentionSub
	client.attentionSubMu.Unlock()
	if subscription != nil {
		t.Fatal("failed subscription left an attention subscription active")
	}
}

func TestWSAttentionSubscribeRollsBackCursorExpiredDuringReplay(t *testing.T) {
	t.Parallel()
	feed := &fakeAttentionStreamFeed{
		stats: robot.JournalStats{
			Count:           1,
			OldestCursor:    5,
			NewestCursor:    5,
			RetentionPeriod: time.Hour,
		},
		replayErr: &robot.CursorExpiredError{
			RequestedCursor: 4,
			EarliestCursor:  6,
			RetentionPeriod: time.Hour,
		},
		replayNewest: 5,
	}
	client := &WSClient{
		id:     "replay-expired-client",
		hub:    NewWSHub(),
		send:   make(chan []byte, 1),
		topics: make(map[string]struct{}),
	}

	result := client.handleAttentionSubscribeWithFeed(feed, WSMessage{
		Type:      WSMsgSubscribe,
		RequestID: "replay-expired",
		Data: map[string]interface{}{
			"topics":       []interface{}{"attention"},
			"since_cursor": float64(4),
		},
	}, []string{"attention"})

	if got := result["error_code"]; got != robot.ErrCodeCursorExpired {
		t.Fatalf("error_code = %v, want %q", got, robot.ErrCodeCursorExpired)
	}
	if result["subscribed"] != nil {
		t.Fatalf("failed replay reported subscribed result: %v", result)
	}
	if feed.hasSubscriber() {
		t.Fatal("failed replay left a live attention callback registered")
	}
	if topics := client.Topics(); len(topics) != 0 {
		t.Fatalf("failed replay committed attention topics: %v", topics)
	}
	client.attentionSubMu.Lock()
	subscription := client.attentionSub
	client.attentionSubMu.Unlock()
	if subscription != nil {
		t.Fatal("failed replay left an attention subscription active")
	}
}

// TestPartitionAttentionTopics tests topic partitioning.
func TestPartitionAttentionTopics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		topics        []string
		wantAttention []string
		wantRegular   []string
	}{
		{
			name:          "all attention",
			topics:        []string{"attention", "attention:session1"},
			wantAttention: []string{"attention", "attention:session1"},
			wantRegular:   nil,
		},
		{
			name:          "all regular",
			topics:        []string{"sessions:*", "beads:*"},
			wantAttention: nil,
			wantRegular:   []string{"sessions:*", "beads:*"},
		},
		{
			name:          "mixed",
			topics:        []string{"attention", "sessions:*", "attention:project"},
			wantAttention: []string{"attention", "attention:project"},
			wantRegular:   []string{"sessions:*"},
		},
		{
			name:          "empty",
			topics:        nil,
			wantAttention: nil,
			wantRegular:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attention, regular := partitionAttentionTopics(tc.topics)
			if len(attention) != len(tc.wantAttention) {
				t.Errorf("attention topics = %v, want %v", attention, tc.wantAttention)
			}
			if len(regular) != len(tc.wantRegular) {
				t.Errorf("regular topics = %v, want %v", regular, tc.wantRegular)
			}
		})
	}
}

// TestIsAttentionTopic tests attention topic detection.
func TestIsAttentionTopic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		topic string
		want  bool
	}{
		{"attention", true},
		{"attention:session1", true},
		{"attention:*", true},
		{"sessions:*", false},
		{"beads:*", false},
		{"", false},
		{"attentionFoo", false},
	}

	for _, tc := range tests {
		t.Run(tc.topic, func(t *testing.T) {
			got := isAttentionTopic(tc.topic)
			if got != tc.want {
				t.Errorf("isAttentionTopic(%q) = %v, want %v", tc.topic, got, tc.want)
			}
		})
	}
}

func TestAgentWaitRequestUnmarshalJSON_StringsAndLegacyInts(t *testing.T) {
	t.Parallel()

	var fromStrings AgentWaitRequest
	if err := json.Unmarshal([]byte(`{"condition":"idle","panes":["1","1.2","%7"]}`), &fromStrings); err != nil {
		t.Fatalf("unmarshal string selectors: %v", err)
	}
	if len(fromStrings.Panes) != 3 || fromStrings.Panes[0] != "1" || fromStrings.Panes[1] != "1.2" || fromStrings.Panes[2] != "%7" {
		t.Fatalf("string panes = %v, want [1 1.2 %%7]", fromStrings.Panes)
	}

	var fromInts AgentWaitRequest
	if err := json.Unmarshal([]byte(`{"condition":"idle","panes":[0,2]}`), &fromInts); err != nil {
		t.Fatalf("unmarshal legacy int selectors: %v", err)
	}
	if len(fromInts.Panes) != 2 || fromInts.Panes[0] != "0" || fromInts.Panes[1] != "2" {
		t.Fatalf("int panes = %v, want [0 2]", fromInts.Panes)
	}

	for _, bad := range []string{
		`{"condition":"idle","panes":[-1]}`,
		`{"condition":"idle","panes":[""]}`,
		`{"condition":"idle","panes":[true]}`,
	} {
		var req AgentWaitRequest
		if err := json.Unmarshal([]byte(bad), &req); err == nil {
			t.Fatalf("expected error for %s, got panes=%v", bad, req.Panes)
		}
	}
}

func TestAttentionStreamRejectsInvalidCursorBeforeStreaming(t *testing.T) {
	t.Parallel()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize: 10, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	})
	defer feed.Stop()
	server := &Server{attentionFeed: feed}
	for _, query := range []string{
		"since_cursor=-2",
		"since_cursor=-9223372036854775808",
		"since_cursor=0.5",
		"since_cursor=NaN",
		"since_cursor=Inf",
		"since_cursor=9223372036854775808",
		"since_cursor=-9223372036854775809",
		"since_cursor=",
		"since_cursor=0&since_cursor=-1",
	} {
		t.Run(query, func(t *testing.T) {
			// A canceled request also makes a regressed acceptance terminate,
			// so the assertion observes the HTTP contract without a sleep.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			request := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat=0&"+query, nil).WithContext(ctx)
			recorder := httptest.NewRecorder()
			server.handleAttentionStreamV1(recorder, request)
			if recorder.Code != http.StatusBadRequest || strings.Contains(recorder.Body.String(), "event: connected") {
				t.Fatalf("invalid cursor began a stream: status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if feed.SubscriberCount() != 0 {
				t.Fatal("invalid cursor left a feed subscription")
			}
		})
	}
}

func TestAttentionStreamAcceptsExactInt64CursorRange(t *testing.T) {
	t.Parallel()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize: 10, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	})
	defer feed.Stop()
	server := &Server{attentionFeed: feed}
	for _, cursor := range []int64{-1, 0, 42, 9007199254740993, 9223372036854775807} {
		t.Run(strconv.FormatInt(cursor, 10), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			request := httptest.NewRequest(http.MethodGet,
				"/api/v1/attention/stream?heartbeat=0&since_cursor="+strconv.FormatInt(cursor, 10), nil).WithContext(ctx)
			recorder := httptest.NewRecorder()
			server.handleAttentionStreamV1(recorder, request)
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "event: connected") {
				t.Fatalf("valid cursor was rejected: status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			found := false
			for _, line := range strings.Split(recorder.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var connected struct {
					Status      string `json:"status"`
					SinceCursor int64  `json:"since_cursor"`
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &connected); err != nil {
					t.Fatal(err)
				}
				if connected.Status == "connected" {
					found = true
					if connected.SinceCursor != cursor {
						t.Fatalf("cursor rounded from %d to %d", cursor, connected.SinceCursor)
					}
					break
				}
			}
			if !found {
				t.Fatalf("missing connected cursor: %s", recorder.Body.String())
			}
		})
	}
}

func TestAttentionStreamShutdownJoinsFollowerBeforeStoreClose(t *testing.T) {
	t.Parallel()
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		t.Fatalf("store.Migrate: %v", err)
	}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:     100,
		RetentionPeriod: time.Hour,
	}, robot.WithAttentionStore(store))

	prepared, err := prepareAttentionStream(feed, 0, 16)
	if err != nil {
		feed.Stop()
		_ = store.Close()
		t.Fatalf("prepareAttentionStream: %v", err)
	}

	// Drive concurrent appends while the follower reads via ReplayForStream.
	appendDone := make(chan struct{})
	go func() {
		defer close(appendDone)
		for i := range 25 {
			feed.Append(robot.AttentionEvent{
				Session:  "demo",
				Category: robot.EventCategorySystem,
				Summary:  fmt.Sprintf("concurrent event %d", i),
			})
		}
	}()
	// Wait for at least one event to flow through the follower.
	select {
	case <-prepared.eventCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamed event")
	}

	// Unsubscribe must join the follower goroutine before returning so immediate
	// feed.Stop() + store.Close() never races with a live ReplayForStream call.
	prepared.unsubscribe()
	select {
	case <-prepared.followDone:
	default:
		t.Fatal("unsubscribe returned before follower goroutine exited")
	}
	<-appendDone
	feed.Stop()
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

func TestAttentionV1ErrorsAndHeartbeatDurationAndDigestCursorExpired(t *testing.T) {
	t.Parallel()
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{
		JournalSize:       2,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()
	for i := range 5 {
		feed.Append(robot.AttentionEvent{
			Session:  "demo",
			Category: robot.EventCategorySystem,
			Summary:  fmt.Sprintf("ev-%d", i),
		})
	}
	server := &Server{attentionFeed: feed}

	// 1. v1 error envelope on bad since_cursor
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/events?since_cursor=not-a-number", nil)
	server.handleAttentionEventsV1(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("events status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	var errEnv APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil {
		t.Fatalf("unmarshal v1 error envelope: %v", err)
	}
	if errEnv.Success || errEnv.ErrorCode != ErrCodeBadRequest || errEnv.Timestamp == "" {
		t.Fatalf("unexpected v1 error envelope: %+v", errEnv)
	}

	// 2. heartbeat accepts both integer seconds and Go duration strings, rejects sub-second/negative
	for _, validHB := range []string{"0", "0s", "30", "30s", "1m"} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		recHB := httptest.NewRecorder()
		reqHB := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat="+validHB, nil).WithContext(ctx)
		server.handleAttentionStreamV1(recHB, reqHB)
		if recHB.Code != http.StatusOK {
			t.Fatalf("heartbeat=%s status = %d, want 200: %s", validHB, recHB.Code, recHB.Body.String())
		}
	}
	for _, invalidHB := range []string{"-1", "-5s", "500ms", "3601", "2h", "abc"} {
		recHB := httptest.NewRecorder()
		reqHB := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?heartbeat="+invalidHB, nil)
		server.handleAttentionStreamV1(recHB, reqHB)
		if recHB.Code != http.StatusBadRequest {
			t.Fatalf("heartbeat=%s status = %d, want 400: %s", invalidHB, recHB.Code, recHB.Body.String())
		}
		var hbErr APIError
		if err := json.Unmarshal(recHB.Body.Bytes(), &hbErr); err != nil || hbErr.ErrorCode != ErrCodeBadRequest {
			t.Fatalf("heartbeat=%s non-v1 error envelope: %s", invalidHB, recHB.Body.String())
		}
	}

	// 3. Digest returns HTTP 409 CURSOR_EXPIRED for evicted cursor
	recDigest := httptest.NewRecorder()
	reqDigest := httptest.NewRequest(http.MethodGet, "/api/v1/attention/digest?since_cursor=1", nil)
	server.handleAttentionDigestV1(recDigest, reqDigest)
	if recDigest.Code != http.StatusConflict {
		t.Fatalf("digest expired cursor status = %d, want 409: %s", recDigest.Code, recDigest.Body.String())
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(recDigest.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal digest 409: %v", err)
	}
	if payload["error_code"] != robot.ErrCodeCursorExpired {
		t.Fatalf("digest error_code = %v, want %s", payload["error_code"], robot.ErrCodeCursorExpired)
	}
}
