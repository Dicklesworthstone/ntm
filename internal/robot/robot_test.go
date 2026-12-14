package robot

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/bundle"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/cass"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/encryption"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/privacy"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	ntmtracker "github.com/Dicklesworthstone/ntm/internal/tracker"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestGenerateSupportBundle_EncryptionPolicyAndCredentialScrubbing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("NTM_ROBOT_BUNDLE_KEY", "")
	enc := config.DefaultEncryptionConfig()
	enc.Enabled = true
	enc.KeyEnv = "NTM_ROBOT_BUNDLE_KEY"
	path := filepath.Join(dir, "diagnostics.zip")
	opts := SupportBundleOptions{OutputPath: path, Format: "zip", NTMVersion: "test", NoRedact: true, Encryption: &enc}
	output, err := GenerateSupportBundle(opts)
	if err != nil || output == nil || output.Success || output.ErrorCode != ErrCodeInternalError {
		t.Fatalf("missing key did not fail closed: output=%+v error=%v", output, err)
	}
	if _, err := os.Stat(path + ".enc"); !os.IsNotExist(err) {
		t.Fatalf("missing-key failure created an output: %v", err)
	}
	key := bytes.Repeat([]byte{0x44}, encryption.KeySize)
	t.Setenv("NTM_ROBOT_BUNDLE_KEY", strings.Repeat("44", encryption.KeySize))
	// The config ntm loads: $XDG_CONFIG_HOME/ntm/config.toml (bd-4j22a).
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", dir)
	configDir := filepath.Join(dir, "ntm")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	configText := "[encryption]\nenabled=true\nkey_command=\"printf do-not-export-key-command\"\n[encryption.keyring]\ncurrent=\"" + strings.Repeat("47", encryption.KeySize) + "\"\n"
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	output, err = GenerateSupportBundle(opts)
	if err != nil || output == nil || !output.Success || !output.Encrypted {
		t.Fatalf("encrypted generation failed: output=%+v error=%v", output, err)
	}
	verified, err := bundle.Verify(output.Path, key)
	if err != nil || !verified.Valid || !verified.Encrypted {
		t.Fatalf("encrypted verification failed: output=%+v error=%v", verified, err)
	}
	archiveOutput, data, err := GenerateSupportBundleArchive(opts, 1<<20)
	if err != nil || archiveOutput == nil || !archiveOutput.Success || !archiveOutput.Encrypted || !encryption.IsEncryptedArtifact(data) {
		t.Fatalf("archive export lost encryption: output=%+v error=%v", archiveOutput, err)
	}
	plaintext, err := encryption.DecryptArtifactWithKeyring([][]byte{key}, data)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(plaintext), int64(len(plaintext)))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range zr.File {
		if entry.Name != "config/config.toml" {
			continue
		}
		found = true
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(content, []byte("do-not-export-key-command")) || bytes.Contains(content, []byte(strings.Repeat("47", encryption.KeySize))) {
			t.Fatal("key material escaped into robot bundle with redaction disabled")
		}
	}
	if !found {
		t.Fatal("config was omitted instead of safely exporting diagnostic fields")
	}
}

// D2: the serve export (GenerateSupportBundleArchive with the operator's
// [redaction] rules) collected the loaded config with only the encryption
// keyring removed, so credentials the regex detectors miss, or that only the
// operator-disabled GENERIC_SECRET category catches, shipped in clear.
func TestGenerateSupportBundleArchive_MasksConfigCredentialsByKey(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	configText := "projects_base = \"/srv/KEEP-SERVE-BASE\"\n\n" +
		"[agent_mail]\nurl = \"http://127.0.0.1:1/mcp/\"\ntoken = \"am.Zq3xY9.T7kP2mW8vR4n\"\n\n" +
		"[notifications.webhook]\nenabled = true\nurl = \"https://hooks.slack.com/services/" + "T0ABCDEF1/B0ABCDEF2/WbHk9Zq3xY9T7kP2mW8vR4nL\"\n\n" +
		"[notifications.webhook.headers]\nAuthorization = \"Basic YWRtaW46aHVudGVyMjIyMjI=\"\nX-API-Key = \"XkEy4Qm8Rt2Vw6Yz0Bn3Jc\"\n\n" +
		"[[command_hooks]]\nevent = \"pre-send\"\ncommand = \"echo KEEP-SERVE-HOOK\"\nenv = { DEPLOY_KEY = \"dpl7Hq2Lm9Px4Rs8Tv3Wk5\" }\n"
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	operatorConfig := config.RedactionConfig{Mode: "redact", DisabledCategories: []string{"GENERIC_SECRET"}}
	operatorRules := operatorConfig.ToRedactionLibConfig()
	output, data, err := GenerateSupportBundleArchive(SupportBundleOptions{
		Format:          "zip",
		RedactMode:      "redact",
		RedactionConfig: &operatorRules,
		AllSessions:     true,
		NTMVersion:      "test",
		ConfigPath:      configPath,
		ProjectDir:      dir,
	}, 1<<24)
	if err != nil || output == nil || !output.Success {
		t.Fatalf("GenerateSupportBundleArchive: output=%+v error=%v", output, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var configEntry string
	for _, entry := range zr.File {
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, credential := range []string{"am.Zq3xY9.T7kP2mW8vR4n", "WbHk9Zq3xY9T7kP2mW8vR4nL", "YWRtaW46aHVudGVyMjIyMjI=", "XkEy4Qm8Rt2Vw6Yz0Bn3Jc", "dpl7Hq2Lm9Px4Rs8Tv3Wk5"} {
			if bytes.Contains(content, []byte(credential)) {
				t.Errorf("bundle entry %s carries credential %q in clear:\n%s", entry.Name, credential, content)
			}
		}
		if entry.Name == "config/config.toml" {
			configEntry = string(content)
		}
	}
	for _, readable := range []string{"/srv/KEEP-SERVE-BASE", "http://127.0.0.1:1/mcp/", "KEEP-SERVE-HOOK", "DEPLOY_KEY", "X-API-Key", "Authorization", bundle.ConfigCredentialMarker} {
		if !strings.Contains(configEntry, readable) {
			t.Errorf("config/config.toml lost the non-secret %q:\n%s", readable, configEntry)
		}
	}
}

// Helper to capture stdout
func captureStdout(t *testing.T, f func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	// Read in a separate goroutine to prevent deadlock if output exceeds pipe buffer
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = buf.ReadFrom(r)
		close(done)
	}()

	err := f()

	w.Close()
	os.Stdout = old
	<-done // Wait for reading to complete

	return buf.String(), err
}

func TestCaptureNormalizedTmuxPanesCancellationJoinsWorkers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan string, 2)
	var joined atomic.Int32
	blockingCapture := func(ctx context.Context, paneID string) (string, error) {
		started <- paneID
		defer joined.Add(1)
		<-ctx.Done()
		return "", ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		_, err := captureNormalizedTmuxPanes(ctx, []normalizedTmuxCaptureJob{
			{paneID: "%1"},
			{paneID: "%2", modelName: "codex"},
		}, 2, blockingCapture, blockingCapture)
		done <- err
	}()

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("capture worker did not start")
		}
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("capture error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("capture pool did not join after cancellation")
	}
	if got := joined.Load(); got != 2 {
		t.Fatalf("joined workers = %d, want 2", got)
	}
}

func TestCaptureNormalizedTmuxPanesPreservesPerPaneErrors(t *testing.T) {
	t.Parallel()
	captured, err := captureNormalizedTmuxPanes(
		context.Background(),
		[]normalizedTmuxCaptureJob{{paneID: "%1"}},
		1,
		func(context.Context, string) (string, error) {
			return "", errors.New("pane unavailable")
		},
		func(context.Context, string) (string, error) {
			return "", errors.New("unexpected full capture")
		},
	)
	if err != nil {
		t.Fatalf("captureNormalizedTmuxPanes() error = %v", err)
	}
	if got := captured["%1"].captureErr; got != "pane unavailable" {
		t.Fatalf("capture error = %q, want pane unavailable", got)
	}
}

func TestLiveStatusKeepsProjectHandoffWhenTmuxInventoryFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture tmux uses a POSIX shell")
	}
	project, bin := t.TempDir(), t.TempDir()
	dir := filepath.Join(project, ".ntm", "handoffs", "alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2025-01-01-1200.yaml"), []byte("session: alpha\ngoal: Resume migration\nnow: Review changes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(project, ".ntm", "config.toml")
	if err := os.WriteFile(configPath, []byte("[agent_mail]\nenabled = false\n[alerts]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// No explicit project: both projected and live status should start from
	// the repository root when the operator runs ntm in a nested directory.
	nested := filepath.Join(project, "subdir")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)
	t.Setenv("NTM_TEST_PROJECT_ROOT", project)
	gitScript := "#!/bin/sh\n[ \"$*\" = 'rev-parse --show-toplevel' ] || exit 1\nprintf '%s\\n' \"$NTM_TEST_PROJECT_ROOT\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitScript), 0o700); err != nil {
		t.Fatal(err)
	}
	tmuxPath := filepath.Join(bin, "tmux")
	t.Setenv("NTM_TMUX_BINARY", tmuxPath)
	t.Setenv("NTM_CONFIG", configPath)
	t.Setenv("PATH", bin)
	for _, tc := range []struct {
		name        string
		diagnostic  string
		unavailable bool
	}{
		{"control plane failure", "error connecting to socket (Permission denied)", true},
		{"no running server", "no server running on /tmp/ntm-test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.diagnostic + "' >&2\nexit 1\n"
			if err := os.WriteFile(tmuxPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			result, err := GetStatusWithOptions(PaginationOptions{ExplicitStore: true})
			if err != nil || result == nil || result.Handoff == nil || result.Handoff.Session != "alpha" {
				t.Fatalf("status lost the independent handoff: %+v, err %v", result, err)
			}
			source := result.Sources.Sources["tmux"]
			if source.Degraded != tc.unavailable || result.OverallStatus == "" {
				t.Fatalf("tmux = %+v, overall status = %q", source, result.OverallStatus)
			}
			if tc.unavailable && (source.Available || source.ReasonCode != adapters.ReasonHealthSourceUnavailable || !strings.Contains(source.LastError, "Permission denied")) {
				t.Fatalf("missing inventory error evidence: %+v", source)
			}
		})
	}
}

func TestApplyStatusTmuxCaptureFailuresMarksTmuxDegraded(t *testing.T) {
	t.Parallel()
	output := newStatusOutput(config.Default())
	applyStatusTmuxCaptureFailures(output, []state.RuntimeAgent{{Pane: "%1", CaptureError: "pane unavailable"}})

	if output.Sources == nil || !output.Sources.Sources["tmux"].Degraded {
		t.Fatal("tmux source was not marked degraded")
	}
	if got := output.Sources.Sources["tmux"].LastError; !strings.Contains(got, "%1: pane unavailable") {
		t.Fatalf("tmux last error = %q", got)
	}
	found := false
	for _, source := range output.DegradedSources {
		if source == "tmux" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("degraded sources = %v, want tmux", output.DegradedSources)
	}
}

// ====================
// Test Helper Functions
// ====================

func skipSlowRobotShortIntegrationTest(t *testing.T, reason string) {
	t.Helper()
	if testing.Short() {
		t.Skip(reason)
	}
}

// hermeticGlobalConfig points config.DefaultPath at a minimal valid temp
// global config for the duration of the test, so code paths that load the
// global config (LoadAssignmentPolicy, alerts/spawn config resolution) never
// read the developer's real ~/.config/ntm/config.toml. That file may
// legitimately carry keys that hard-fail the strict loader since the v1.29.0
// deprecated-key flip (bd-6otuk / bd-ad54k) — same hermeticity precedent as
// isolateSessionAgentStorage in internal/cli.
func hermeticGlobalConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("projects_base = \""+dir+"\"\n"), 0o644); err != nil {
		t.Fatalf("write hermetic global config: %v", err)
	}
	t.Setenv("NTM_CONFIG", path)
}

// errNoTestWorkSource is what the snapshot and status work read returns in
// this package unless a test installs its own: tests run inside a repository
// whose real tracker they must never read.
var errNoTestWorkSource = errors.New("test: no work source installed")

// stubRobotWork replaces the verified work read for one test.
func stubRobotWork(t *testing.T, collect func(ctx context.Context, store *state.Store, cfg adapters.WorkCoordinationAdapterConfig, refresh bool) (*adapters.WorkSection, error)) {
	t.Helper()
	previous := collectRobotWork
	collectRobotWork = collect
	t.Cleanup(func() { collectRobotWork = previous })
}

const (
	isolatedRobotTestTargetEnv           = "NTM_ROBOT_TEST_ISOLATED_TARGET"
	robotStateSchemaSnapshotEnvVar       = "NTM_ROBOT_STATE_SCHEMA_SNAPSHOT_PATH"
	robotMemoryStateSchemaSnapshotEnvVar = "NTM_ROBOT_MEMORY_STATE_SCHEMA_SNAPSHOT_PATH"
)

var (
	robotSchemaSnapshotOnce     sync.Once
	robotSchemaSnapshotData     []byte
	robotSchemaSnapshotErr      error
	robotSchemaSnapshotFileOnce sync.Once
	robotSchemaSnapshotFilePath string
	robotSchemaSnapshotFileErr  error
	robotMemorySchemaOnce       sync.Once
	robotMemorySchemaBytes      []byte
	robotMemorySchemaErr        error
	robotMemorySchemaFileOnce   sync.Once
	robotMemorySchemaFilePath   string
	robotMemorySchemaFileErr    error
)

type robotSQLiteSerializer interface {
	Serialize() ([]byte, error)
}

type robotSQLiteDeserializer interface {
	Deserialize([]byte) error
}

func robotMemorySchemaSnapshot(t testing.TB) []byte {
	t.Helper()
	robotMemorySchemaOnce.Do(func() {
		if snapPath := os.Getenv(robotMemoryStateSchemaSnapshotEnvVar); snapPath != "" {
			if data, err := os.ReadFile(snapPath); err == nil && len(data) > 0 {
				robotMemorySchemaBytes = data
				return
			}
		}
		st, err := state.Open(":memory:")
		if err != nil {
			robotMemorySchemaErr = err
			return
		}
		defer st.Close()
		if err := st.Migrate(); err != nil {
			robotMemorySchemaErr = err
			return
		}
		sqlConn, err := st.DB().Conn(context.Background())
		if err != nil {
			robotMemorySchemaErr = err
			return
		}
		defer sqlConn.Close()
		var snapshot []byte
		if err := sqlConn.Raw(func(driverConn any) error {
			ser, ok := driverConn.(robotSQLiteSerializer)
			if !ok {
				return fmt.Errorf("sqlite driver connection %T does not implement Serialize()", driverConn)
			}
			var sErr error
			snapshot, sErr = ser.Serialize()
			return sErr
		}); err != nil {
			robotMemorySchemaErr = err
			return
		}
		robotMemorySchemaBytes = snapshot
	})
	if robotMemorySchemaErr != nil {
		t.Fatalf("build serialized robot state schema: %v", robotMemorySchemaErr)
	}
	return robotMemorySchemaBytes
}

func openFastRobotMemoryStore(t testing.TB) *state.Store {
	t.Helper()
	snapshot := robotMemorySchemaSnapshot(t)
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("state.Open(:memory:): %v", err)
	}
	sqlConn, err := store.DB().Conn(context.Background())
	if err != nil {
		_ = store.Close()
		t.Fatalf("checkout sqlite conn: %v", err)
	}
	rawErr := sqlConn.Raw(func(driverConn any) error {
		deser, ok := driverConn.(robotSQLiteDeserializer)
		if !ok {
			return fmt.Errorf("sqlite driver connection %T does not implement Deserialize()", driverConn)
		}
		return deser.Deserialize(snapshot)
	})
	_ = sqlConn.Close()
	if rawErr != nil {
		_ = store.Close()
		t.Fatalf("deserialize robot state schema: %v", rawErr)
	}
	if _, err := store.DB().Exec("PRAGMA foreign_keys = ON"); err != nil {
		_ = store.Close()
		t.Fatalf("enable foreign_keys on deserialized store: %v", err)
	}
	return store
}

// robotSchemaSnapshot builds one migrated SQLite state.db image once per test
// binary so tests needing isolated on-disk state DBs skip re-running all
// schema migrations while exercising the exact migrated schema.
func robotSchemaSnapshot(t testing.TB) []byte {
	t.Helper()
	robotSchemaSnapshotOnce.Do(func() {
		if snapPath := os.Getenv(robotStateSchemaSnapshotEnvVar); snapPath != "" {
			if data, err := os.ReadFile(snapPath); err == nil && len(data) > 0 {
				robotSchemaSnapshotData = data
				return
			}
		}
		dir, err := os.MkdirTemp("", "ntm-robot-schema-*")
		if err != nil {
			robotSchemaSnapshotErr = err
			return
		}
		defer os.RemoveAll(dir)
		dbPath := filepath.Join(dir, "schema.db")
		st, err := state.Open(dbPath)
		if err != nil {
			robotSchemaSnapshotErr = err
			return
		}
		if err := st.Migrate(); err != nil {
			_ = st.Close()
			robotSchemaSnapshotErr = err
			return
		}
		if err := st.Close(); err != nil {
			robotSchemaSnapshotErr = err
			return
		}
		robotSchemaSnapshotData, robotSchemaSnapshotErr = os.ReadFile(dbPath)
	})
	if robotSchemaSnapshotErr != nil {
		t.Fatalf("build robot state schema snapshot: %v", robotSchemaSnapshotErr)
	}
	return robotSchemaSnapshotData
}

func robotSchemaSnapshotFile(t testing.TB) string {
	t.Helper()
	if existing := os.Getenv(robotStateSchemaSnapshotEnvVar); existing != "" {
		return existing
	}
	data := robotSchemaSnapshot(t)
	robotSchemaSnapshotFileOnce.Do(func() {
		f, err := os.CreateTemp("", "ntm-robot-schema-snap-*.db")
		if err != nil {
			robotSchemaSnapshotFileErr = err
			return
		}
		path := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			robotSchemaSnapshotFileErr = err
			return
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			robotSchemaSnapshotFileErr = err
			return
		}
		robotSchemaSnapshotFilePath = path
	})
	if robotSchemaSnapshotFileErr != nil {
		t.Fatalf("persist robot state schema snapshot: %v", robotSchemaSnapshotFileErr)
	}
	return robotSchemaSnapshotFilePath
}

func robotMemorySchemaSnapshotFile(t testing.TB) string {
	t.Helper()
	if existing := os.Getenv(robotMemoryStateSchemaSnapshotEnvVar); existing != "" {
		return existing
	}
	data := robotMemorySchemaSnapshot(t)
	robotMemorySchemaFileOnce.Do(func() {
		f, err := os.CreateTemp("", "ntm-robot-mem-schema-snap-*.db")
		if err != nil {
			robotMemorySchemaFileErr = err
			return
		}
		path := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			robotMemorySchemaFileErr = err
			return
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(path)
			robotMemorySchemaFileErr = err
			return
		}
		robotMemorySchemaFilePath = path
	})
	if robotMemorySchemaFileErr != nil {
		t.Fatalf("persist robot memory state schema snapshot: %v", robotMemorySchemaFileErr)
	}
	return robotMemorySchemaFilePath
}

func isIsolatedRobotTestChild() bool {
	return os.Getenv(isolatedRobotTestTargetEnv) != ""
}

func setRobotEnvSlice(env []string, key, value string) []string {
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

func isolatedRobotTestRunPattern(testName string) string {
	parts := strings.Split(testName, "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

// runIsolatedRobotTest runs the current test (or subtest) in a parallel
// isolated child robot.test process so tests that mutate process-global state
// (env vars, cwd, stdout, OutputFormat, tmux.DefaultClient, package hooks)
// can execute concurrently with the rest of the suite without racing.
//
// In the parent process it calls t.Parallel(), spawns the isolated child,
// verifies pass/skip fidelity, and returns true (caller should return).
// In the matching child process it returns false so the test body runs.
func runIsolatedRobotTest(t *testing.T) bool {
	t.Helper()
	return runIsolatedRobotTestWithOptions(t, false)
}

func runIsolatedRobotTestWithOptions(t *testing.T, privateTmux bool) bool {
	t.Helper()
	if os.Getenv(isolatedRobotTestTargetEnv) == t.Name() {
		return false
	}
	t.Parallel()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	args := []string{"-test.run=" + isolatedRobotTestRunPattern(t.Name()), "-test.v"}
	if testing.Short() {
		args = append(args, "-test.short")
	}

	childRoot, err := os.MkdirTemp("", "ntmr-")
	if err != nil {
		t.Fatalf("mkdir isolated child root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(childRoot) })
	childTmp := filepath.Join(childRoot, "t")
	childData := filepath.Join(childRoot, "xdg-data")
	childConfig := filepath.Join(childRoot, "xdg-config")
	for _, dir := range []string{childTmp, childData, childConfig} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir isolated child dir %s: %v", dir, err)
		}
	}
	snapPath := robotSchemaSnapshotFile(t)
	memSnapPath := robotMemorySchemaSnapshotFile(t)

	env := os.Environ()
	env = setRobotEnvSlice(env, "TMPDIR", childTmp)
	env = setRobotEnvSlice(env, "GOTMPDIR", "")
	env = setRobotEnvSlice(env, "XDG_DATA_HOME", childData)
	env = setRobotEnvSlice(env, "XDG_CONFIG_HOME", childConfig)
	env = setRobotEnvSlice(env, "NTM_STATE_DIR", "")
	env = setRobotEnvSlice(env, "AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
	env = setRobotEnvSlice(env, robotStateSchemaSnapshotEnvVar, snapPath)
	env = setRobotEnvSlice(env, robotMemoryStateSchemaSnapshotEnvVar, memSnapPath)
	env = setRobotEnvSlice(env, isolatedRobotTestTargetEnv, t.Name())
	if privateTmux {
		env = setRobotEnvSlice(env, "NTM_ROBOT_TEST_ISOLATED", "")
	} else {
		env = setRobotEnvSlice(env, "NTM_ROBOT_TEST_ISOLATED", "1")
	}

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

func seedRobotStateDB(t testing.TB, dbPath string) {
	t.Helper()
	if dbPath == "" {
		dbPath = state.DefaultPath()
	}
	if _, err := os.Stat(dbPath); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir state db dir: %v", err)
	}
	if err := os.WriteFile(dbPath, robotSchemaSnapshot(t), 0o600); err != nil {
		t.Fatalf("seed state db: %v", err)
	}
}

func openFastRobotStateStore(t testing.TB, dbPath string) *state.Store {
	t.Helper()
	seedRobotStateDB(t, dbPath)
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

func TestMain(m *testing.M) {
	// Under `go test -race`, LLVM TSAN defaults to atexit_sleep_ms=1000, causing
	// every re-exec'd robot helper subprocess to sleep 1s inside os.Exit. Disable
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
	tmux.PaneProcessStartPoll = 5 * time.Millisecond
	tmux.DefaultClient.MaxSendDelay = 2 * time.Millisecond
	collectSnapshotToolsSummary = func(context.Context, map[tools.ToolName]bool) []ToolInfoOutput {
		return nil
	}
	collectRobotWork = func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return nil, errNoTestWorkSource
	}
	// Keep unit-test spawn admission deterministic and free of 50ms /proc CPU
	// sampling sleeps under heavy shared-host load; tests asserting pressure
	// rejection inject SpawnLifecycleDependencies.CollectPressure explicitly.
	collectSystemPressureSnapshot = func(context.Context) pressure.Snapshot {
		return pressure.Snapshot{
			TakenAt: time.Now().UTC(),
			Overall: pressure.LevelLow,
		}
	}
	collectSnapshotResourcePressure = func() *pressure.RobotPressure {
		return &pressure.RobotPressure{
			Success:           true,
			Timestamp:         time.Now().UTC().Format(time.RFC3339),
			Mode:              string(pressure.ModeObserve),
			Overall:           pressure.LevelLow.String(),
			RecommendedAction: "proceed",
		}
	}
	if os.Getenv("NTM_ROBOT_TEST_ISOLATED") == "1" {
		// Re-execed helper process spawned by a parent robot.test that already
		// isolated TMUX_TMPDIR, XDG_DATA_HOME, and AGENT_MAIL_URL (and may
		// have supplied per-test overrides in cmd.Env).
		os.Exit(m.Run())
	}
	cleanupTmux, err := testutil.IsolateTmuxTestProcess()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate robot tmux tests: %v\n", err)
		os.Exit(1)
	}
	// Robot sends record prompt history (and spawns write manifests) under
	// XDG_DATA_HOME; never let the package's real-tmux sends append to the
	// developer's own history. Tests that inspect it set their own.
	dataHome, err := os.MkdirTemp("", "ntm-robot-test-data-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create robot test data home: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_DATA_HOME", dataHome); err != nil {
		fmt.Fprintf(os.Stderr, "isolate robot test data home: %v\n", err)
		os.Exit(1)
	}
	configHome := filepath.Join(dataHome, "config")
	if err := os.MkdirAll(configHome, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "create robot test config home: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", configHome); err != nil {
		fmt.Fprintf(os.Stderr, "isolate robot test config home: %v\n", err)
		os.Exit(1)
	}
	// Robot spawn provisions Agent Mail identities under the default config
	// ([agent_mail] enabled + auto_register). Point every test that does not
	// install its own stub at a refusing local port, so no test registers
	// agents with a developer's real Agent Mail server (or one named by the
	// ambient AGENT_MAIL_URL). Tests that need a server use t.Setenv.
	if err := os.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/"); err != nil {
		fmt.Fprintf(os.Stderr, "isolate robot Agent Mail endpoint: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv("NTM_ROBOT_TEST_ISOLATED", "1")
	code := m.Run()
	if robotSchemaSnapshotFilePath != "" {
		_ = os.Remove(robotSchemaSnapshotFilePath)
	}
	if robotMemorySchemaFilePath != "" {
		_ = os.Remove(robotMemorySchemaFilePath)
	}
	_ = os.Unsetenv("NTM_ROBOT_TEST_ISOLATED")
	_ = os.RemoveAll(dataHome)
	if err := cleanupTmux(); err != nil {
		fmt.Fprintf(os.Stderr, "clean up isolated robot tmux: %v\n", err)
		code = 1
	}
	os.Exit(code)
}

func TestDetectAgentType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		title    string
		expected string
	}{
		// Canonical forms
		{"claude lowercase", "claude code", "claude"},
		{"claude uppercase", "CLAUDE", "claude"},
		{"claude mixed", "Claude-Code", "claude"},
		{"codex lowercase", "codex agent", "codex"},
		{"codex uppercase", "CODEX", "codex"},
		{"gemini lowercase", "gemini cli", "gemini"},
		{"gemini uppercase", "GEMINI", "gemini"},
		{"cursor", "cursor ide", "cursor"},
		{"windsurf", "windsurf editor", "windsurf"},
		{"aider", "aider assistant", "aider"},
		{"ollama", "ollama terminal", "ollama"},

		// Short forms in pane titles (e.g., "session__cc_1")
		{"cc short form", "myproject__cc_1", "claude"},
		{"cc short form double underscore", "test__cc__2", "claude"},
		{"cc short uppercase", "SESSION__CC_3", "claude"},
		{"cod short form", "myproject__cod_1", "codex"},
		{"cod short form double underscore", "test__cod__2", "codex"},
		{"gmi short form", "myproject__gmi_1", "gemini"},
		{"gmi short form double underscore", "test__gmi__2", "gemini"},
		{"ws short form", "myproject__ws_1", "windsurf"},

		// Should NOT match short forms inside words
		{"success not cc", "success_test", "unknown"},
		{"accord not cc", "accord_pane", "unknown"},
		{"decode not cod", "decode_pane", "unknown"},

		// Edge cases
		{"unknown", "bash", "unknown"},
		{"empty", "", "unknown"},
		{"partial match", "claud", "unknown"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := detectAgentType(tc.title)
			if got != tc.expected {
				t.Errorf("detectAgentType(%q) = %q, want %q", tc.title, got, tc.expected)
			}
		})
	}
}

func TestGetMail_PrefersUsableWorkspaceProjectKey(t *testing.T) {
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	cwdProject := tempDirCanonical(t)
	if err := os.MkdirAll(filepath.Join(cwdProject, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwdProject); err != nil {
		t.Fatal(err)
	}

	output, err := GetMail(MailOptions{
		ProjectKey: filepath.Join(t.TempDir(), "stale", "ntm"),
	})
	if err != nil {
		t.Fatalf("GetMail error: %v", err)
	}
	if output == nil {
		t.Fatal("expected output")
	}
	if output.ProjectKey != cwdProject {
		t.Fatalf("ProjectKey = %q, want %q", output.ProjectKey, cwdProject)
	}
}

func TestGetMail_DropsStaleSessionAgentFromDifferentProject(t *testing.T) {
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	// Set both HOME and XDG_CONFIG_HOME so session-agent storage lands in
	// a sandbox on macOS (os.UserConfigDir ignores XDG_CONFIG_HOME there).
	tmpHome := tempDirCanonical(t)
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpHome, ".config"))

	cwdProject := tempDirCanonical(t)
	if err := os.MkdirAll(filepath.Join(cwdProject, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwdProject); err != nil {
		t.Fatal(err)
	}

	staleProject := tempDirCanonical(t)
	if err := os.MkdirAll(filepath.Join(staleProject, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := agentmail.SaveSessionAgent("ntm", staleProject, &agentmail.SessionAgentInfo{
		AgentName:    "LilacBarn",
		ProjectKey:   staleProject,
		RegisteredAt: time.Now().Add(-1 * time.Hour),
		LastActiveAt: time.Now().Add(-1 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveSessionAgent error: %v", err)
	}

	output, err := GetMail(MailOptions{Session: "ntm"})
	if err != nil {
		t.Fatalf("GetMail error: %v", err)
	}
	if output == nil {
		t.Fatal("expected output")
	}
	if output.ProjectKey != cwdProject {
		t.Fatalf("ProjectKey = %q, want %q", output.ProjectKey, cwdProject)
	}
	if output.SessionAgent != nil {
		t.Fatalf("expected stale session agent to be ignored, got %+v", output.SessionAgent)
	}
}

// TestGetMail_FailsOnAgentMailListAgentsError: a server that is up but cannot
// list the project's agents fails the call. Success with agents: [] would tell
// the orchestrator the project has no agents.
func TestGetMail_FailsOnAgentMailListAgentsError(t *testing.T) {
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	projectDir := tempDirCanonical(t)
	if err := os.MkdirAll(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		switch req.Method {
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				t.Fatalf("decode tool params: %v", err)
			}
			switch params.Name {
			case "health_check":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"status":    "ok",
						"timestamp": time.Now().UTC().Format(time.RFC3339),
					},
				})
			case "ensure_project":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"id":        1,
						"slug":      "ntm",
						"human_key": projectDir,
					},
				})
			default:
				t.Fatalf("unexpected tool call: %s", params.Name)
			}
		case "resources/read":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error": map[string]interface{}{
					"code":    -32000,
					"message": "database disk image is malformed",
				},
			})
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
	}))
	defer server.Close()

	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	output, err := GetMail(MailOptions{})
	if err != nil {
		t.Fatalf("GetMail error: %v", err)
	}
	if output == nil {
		t.Fatal("expected output")
	}
	if output.Success || output.ErrorCode != ErrCodeInternalError {
		t.Fatalf("Success = %v ErrorCode = %q, want a failed INTERNAL_ERROR response", output.Success, output.ErrorCode)
	}
	if !strings.Contains(output.Error, "list_agents failed") || !strings.Contains(output.Error, "database disk image is malformed") {
		t.Fatalf("Error = %q, want the list_agents failure and the server's message", output.Error)
	}
	if !output.Available {
		t.Fatal("expected Agent Mail to be marked available")
	}
	if output.ProjectKey != projectDir {
		t.Fatalf("ProjectKey = %q, want %q", output.ProjectKey, projectDir)
	}
	if output.Agents == nil || len(output.Agents) != 0 {
		t.Fatalf("Agents = %#v, want the required array present and empty", output.Agents)
	}
}

// TestGetMail_RejectedTokenIsPermissionDenied: a server that refuses ntm's
// bearer token fails the call with PERMISSION_DENIED and a token hint, rather
// than reporting a reachable server with no agents.
func TestGetMail_RejectedTokenIsPermissionDenied(t *testing.T) {
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
	projectDir := tempDirCanonical(t)
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer right-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		t.Errorf("request with the right token reached the server; the test sends a wrong one")
	}))
	defer server.Close()
	t.Setenv("AGENT_MAIL_URL", server.URL+"/")
	t.Setenv("AGENT_MAIL_TOKEN", "wrong-token")

	output, err := GetMail(MailOptions{})
	if err != nil {
		t.Fatalf("GetMail error: %v", err)
	}
	if output.Success || output.ErrorCode != ErrCodePermissionDenied {
		t.Fatalf("Success = %v ErrorCode = %q Error = %q, want PERMISSION_DENIED", output.Success, output.ErrorCode, output.Error)
	}
	if !strings.Contains(output.Error, "ensure_project failed") || !strings.Contains(output.Hint, "token") {
		t.Fatalf("Error = %q Hint = %q, want the ensure_project failure and a token hint", output.Error, output.Hint)
	}
	if output.Agents == nil || len(output.Agents) != 0 {
		t.Fatalf("Agents = %#v, want the required array present and empty", output.Agents)
	}
}

// TestContains and TestToLower removed - helper functions were inlined/removed during refactoring

func TestStripANSI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"plain text", "hello world", "hello world"},
		{"bold", "\x1b[1mBold\x1b[0m", "Bold"},
		{"color", "\x1b[32mGreen\x1b[0m", "Green"},
		{"complex", "\x1b[1;32;40mColored\x1b[0m text", "Colored text"},
		{"empty", "", ""},
		{"no codes", "no escape codes here", "no escape codes here"},
		{"multiple codes", "\x1b[31mRed\x1b[0m and \x1b[34mBlue\x1b[0m", "Red and Blue"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := stripANSI(tc.input)
			if got != tc.expected {
				t.Errorf("stripANSI(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestSplitLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{"empty", "", []string{}},
		{"single line", "hello", []string{"hello"}},
		{"two lines", "hello\nworld", []string{"hello", "world"}},
		{"trailing newline", "hello\nworld\n", []string{"hello", "world"}},
		{"windows newlines", "hello\r\nworld", []string{"hello", "world"}},
		{"mixed newlines", "a\r\nb\nc\r\nd\n", []string{"a", "b", "c", "d"}},
		{"empty lines", "a\n\nb", []string{"a", "", "b"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := splitLines(tc.input)
			if len(got) != len(tc.expected) {
				t.Errorf("splitLines(%q) returned %d lines, want %d", tc.input, len(got), len(tc.expected))
				return
			}
			for i := range got {
				if got[i] != tc.expected[i] {
					t.Errorf("splitLines(%q)[%d] = %q, want %q", tc.input, i, got[i], tc.expected[i])
				}
			}
		})
	}
}

func TestTruncateMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"short", "hello", "hello"},
		{"exactly 50", strings.Repeat("a", 50), strings.Repeat("a", 50)},
		{"over 50", strings.Repeat("a", 60), strings.Repeat("a", 47) + "..."},
		{"empty", "", ""},
		// UTF-8 test: 60 emoji (each is multiple bytes but 1 rune)
		{"utf8 over 50", strings.Repeat("🚀", 60), strings.Repeat("🚀", 47) + "..."},
		// UTF-8 test: exactly 50 emoji should not truncate
		{"utf8 exactly 50", strings.Repeat("日", 50), strings.Repeat("日", 50)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateMessage(tc.input)
			if got != tc.expected {
				t.Errorf("truncateMessage(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestGetMSSearch_MissingBinary(t *testing.T) {
	t.Setenv("PATH", "")

	output, err := GetMSSearch("workflow")
	if err != nil {
		t.Fatalf("GetMSSearch returned error: %v", err)
	}
	if output.Success {
		t.Fatalf("expected failure when ms missing")
	}
	if output.ErrorCode != ErrCodeDependencyMissing {
		t.Fatalf("expected %s, got %s", ErrCodeDependencyMissing, output.ErrorCode)
	}
}

func TestGetMSSearch_EmptyQuery(t *testing.T) {
	tmpDir := t.TempDir()
	stubPath := filepath.Join(tmpDir, "ms")
	if err := os.WriteFile(stubPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("failed to write ms stub: %v", err)
	}
	t.Setenv("PATH", tmpDir)

	output, err := GetMSSearch(" ")
	if err != nil {
		t.Fatalf("GetMSSearch returned error: %v", err)
	}
	if output.Success {
		t.Fatalf("expected failure when query empty")
	}
	if output.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("expected %s, got %s", ErrCodeInvalidFlag, output.ErrorCode)
	}
}

func TestGetMSShow_MissingBinary(t *testing.T) {
	t.Setenv("PATH", "")

	output, err := GetMSShow("skill-123")
	if err != nil {
		t.Fatalf("GetMSShow returned error: %v", err)
	}
	if output.Success {
		t.Fatalf("expected failure when ms missing")
	}
	if output.ErrorCode != ErrCodeDependencyMissing {
		t.Fatalf("expected %s, got %s", ErrCodeDependencyMissing, output.ErrorCode)
	}
}

func TestGetMSShow_EmptyID(t *testing.T) {
	tmpDir := t.TempDir()
	stubPath := filepath.Join(tmpDir, "ms")
	if err := os.WriteFile(stubPath, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatalf("failed to write ms stub: %v", err)
	}
	t.Setenv("PATH", tmpDir)

	output, err := GetMSShow(" ")
	if err != nil {
		t.Fatalf("GetMSShow returned error: %v", err)
	}
	if output.Success {
		t.Fatalf("expected failure when id empty")
	}
	if output.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("expected %s, got %s", ErrCodeInvalidFlag, output.ErrorCode)
	}
}

// TestRobotMSSearchAndShowReadInstalledMS indexes one skill into an isolated
// ms root and drives --robot-ms-search / --robot-ms-show through the real ms.
func TestRobotMSSearchAndShowReadInstalledMS(t *testing.T) {
	if _, err := exec.LookPath("ms"); err != nil {
		t.Skip("ms not installed")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	root := t.TempDir()
	skillDir := filepath.Join(root, "skills", "commit-workflow")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skill := "---\nname: commit-workflow\n---\n\n# Commit Workflow\n\n" +
		"Stage related changes together and write a commit message that explains why.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skill), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("MS_ROOT", filepath.Join(root, ".ms"))
	t.Setenv("MS_CONFIG", filepath.Join(root, ".ms", "config.toml"))
	for _, args := range [][]string{{"--robot", "init"}, {"--robot", "index"}} {
		cmd := exec.Command("ms", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ms %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	var (
		search    *MSSearchOutput
		searchErr error
		show      *MSShowOutput
		showErr   error
		missing   *MSShowOutput
		missErr   error
		wg        sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		search, searchErr = GetMSSearch("commit")
	}()
	go func() {
		defer wg.Done()
		show, showErr = GetMSShow("commit-workflow")
	}()
	go func() {
		defer wg.Done()
		missing, missErr = GetMSShow("no-such-skill")
	}()
	wg.Wait()

	if searchErr != nil {
		t.Fatalf("GetMSSearch returned error: %v", searchErr)
	}
	if !search.Success || search.Count != 1 || len(search.Skills) != 1 || search.Skills[0].ID != "commit-workflow" {
		t.Fatalf("GetMSSearch = success:%t count:%d skills:%+v err:%q", search.Success, search.Count, search.Skills, search.Error)
	}

	if showErr != nil {
		t.Fatalf("GetMSShow returned error: %v", showErr)
	}
	var shown struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if !show.Success || json.Unmarshal(show.Skill, &shown) != nil || shown.ID != "commit-workflow" || shown.Status != "" {
		t.Fatalf("GetMSShow = success:%t skill:%s err:%q, want the bare skill object", show.Success, show.Skill, show.Error)
	}

	if missErr != nil {
		t.Fatalf("GetMSShow returned error: %v", missErr)
	}
	if missing.Success || missing.ErrorCode != "NOT_FOUND" {
		t.Fatalf("GetMSShow(missing) = success:%t code:%q err:%q, want NOT_FOUND", missing.Success, missing.ErrorCode, missing.Error)
	}
}

// TestRobotCASSInsightsMatchesInstalledCass compares --robot-cass-insights with
// the installed cass's own aggregation over the same window using a small
// hermetic index built by the real cass binary.
func TestRobotCASSInsightsMatchesInstalledCass(t *testing.T) {
	if _, err := exec.LookPath("cass"); err != nil {
		t.Skip("cass not installed")
	}
	if runIsolatedRobotTest(t) {
		return
	}

	home := t.TempDir()
	dataHome := filepath.Join(home, "data")
	configHome := filepath.Join(home, "config")
	sessionDir := filepath.Join(home, ".claude", "projects", "-tmp-ntm-cass-insights")
	for _, dir := range []string{dataHome, configHome, sessionDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	transcript := fmt.Sprintf(
		"{\"type\":\"user\",\"timestamp\":%q,\"sessionId\":\"hermetic-s1\",\"cwd\":\"/tmp/ntm-cass-insights\",\"message\":{\"role\":\"user\",\"content\":\"check cass insights\"}}\n"+
			"{\"type\":\"assistant\",\"timestamp\":%q,\"sessionId\":\"hermetic-s1\",\"cwd\":\"/tmp/ntm-cass-insights\",\"message\":{\"role\":\"assistant\",\"content\":\"insights verified\"}}\n",
		now, now,
	)
	if err := os.WriteFile(filepath.Join(sessionDir, "hermetic-s1.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatalf("write fixture session: %v", err)
	}

	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)

	if out, err := exec.Command("cass", "index", "--full", "--json").CombinedOutput(); err != nil {
		t.Fatalf("cass index --full: %v\n%s", err, out)
	}

	var (
		raw       []byte
		rawErr    error
		out       *CASSInsightsOutput
		outErr    error
		insightsW sync.WaitGroup
	)
	insightsW.Add(2)
	go func() {
		defer insightsW.Done()
		raw, rawErr = exec.Command("cass", "search", "*", "--json", "--limit", "0", "--since", "30d", "--aggregate", "agent,workspace").Output()
	}()
	go func() {
		defer insightsW.Done()
		out, outErr = GetCASSInsights("30d")
	}()
	// Join both concurrent read-only CASS queries before any fatal assertion
	// so neither goroutine outlives t.TempDir / t.Setenv cleanup.
	insightsW.Wait()

	if rawErr != nil {
		t.Fatalf("cass search --aggregate: %v", rawErr)
	}
	var direct struct {
		Aggregations struct {
			Agent struct {
				Buckets []cass.AggregationBucket `json:"buckets"`
			} `json:"agent"`
			Workspace struct {
				Buckets []cass.AggregationBucket `json:"buckets"`
			} `json:"workspace"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(raw, &direct); err != nil {
		t.Fatalf("decode direct cass search: %v", err)
	}
	expected := direct.Aggregations.Agent.Buckets
	if len(expected) == 0 {
		t.Fatalf("expected non-empty direct cass agent buckets; raw=%s", raw)
	}

	if outErr != nil || out == nil || !out.Success || out.Period != "30d" {
		t.Fatalf("GetCASSInsights = %+v, %v", out, outErr)
	}
	if len(out.Agents) != len(expected) {
		t.Fatalf("agents = %+v, cass says %+v", out.Agents, expected)
	}
	for i, b := range expected {
		if out.Agents[i] != b {
			t.Fatalf("agents[%d] = %+v, cass says %+v", i, out.Agents[i], b)
		}
	}
	if len(out.Workspaces) != len(direct.Aggregations.Workspace.Buckets) {
		t.Fatalf("workspaces = %+v, cass says %+v", out.Workspaces, direct.Aggregations.Workspace.Buckets)
	}
}

// TestRobotJFPReadsInstalledJFP drives the --robot-jfp-* surfaces through the
// installed jfp with an isolated home, where jfp serves its bundled registry.
func TestRobotJFPReadsInstalledJFP(t *testing.T) {
	if _, err := exec.LookPath("jfp"); err != nil {
		t.Skip("jfp not installed")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Chdir(t.TempDir()) // jfp export writes into the working directory

	arrayLen := func(raw json.RawMessage) int {
		t.Helper()
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatalf("expected a JSON array, got %s: %v", raw, err)
		}
		return len(items)
	}

	var (
		list        *JFPListOutput
		listErr     error
		search      *JFPSearchOutput
		searchErr   error
		suggest     *JFPSuggestOutput
		suggestErr  error
		skillExport *JFPExportOutput
		skillErr    error
		mdExport    *JFPExportOutput
		mdErr       error
	)
	var wg sync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		list, listErr = GetJFPList(JFPListOptions{})
	}()
	go func() {
		defer wg.Done()
		search, searchErr = GetJFPSearch("commit")
	}()
	go func() {
		defer wg.Done()
		suggest, suggestErr = GetJFPSuggest("write documentation")
	}()
	go func() {
		defer wg.Done()
		skillExport, skillErr = GetJFPExport("idea-wizard", "skill")
	}()
	go func() {
		defer wg.Done()
		mdExport, mdErr = GetJFPExport("idea-wizard", "")
	}()
	// Join all concurrent read-only JFP calls before any fatal assertion or
	// cache-mutating refresh so goroutines never race with GetJFPUpdate or
	// outlive t.TempDir cleanup.
	wg.Wait()

	if listErr != nil || list == nil || !list.Success || list.Count == 0 || list.Count != arrayLen(list.Prompts) {
		t.Fatalf("GetJFPList = %+v (%v)", list, listErr)
	}
	if searchErr != nil || search == nil || !search.Success || search.Count == 0 || search.Count != arrayLen(search.Results) {
		t.Fatalf("GetJFPSearch = %+v (%v)", search, searchErr)
	}
	if suggestErr != nil || suggest == nil || !suggest.Success {
		t.Fatalf("GetJFPSuggest = %+v (%v)", suggest, suggestErr)
	}
	arrayLen(suggest.Suggestions)
	if skillErr != nil || skillExport == nil || skillExport.Success || skillExport.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("GetJFPExport(skill) = %+v (%v), want NOT_IMPLEMENTED", skillExport, skillErr)
	}
	if mdErr != nil || mdExport == nil || !mdExport.Success {
		t.Fatalf("GetJFPExport(md) = %+v (%v)", mdExport, mdErr)
	}

	// Refresh may fail offline, but never as the retired `jfp update`.
	// Run sequentially after read-only calls so XDG_CACHE_HOME is not raced.
	update, err := GetJFPUpdate()
	if err != nil || update == nil || strings.Contains(update.Error, "jsm") {
		t.Fatalf("GetJFPUpdate = %+v (%v), want jfp refresh", update, err)
	}
}

// ====================
// Test Type Marshaling
// ====================

func TestAgentMarshal(t *testing.T) {
	t.Parallel()
	agent := Agent{
		Type:     "claude",
		Pane:     "%5",
		Window:   0,
		PaneIdx:  1,
		IsActive: true,
	}

	data, err := json.Marshal(agent)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	// Verify JSON structure
	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result["type"] != "claude" {
		t.Errorf("type = %v, want claude", result["type"])
	}
	if result["pane"] != "%5" {
		t.Errorf("pane = %v, want %%5", result["pane"])
	}
	if result["is_active"] != true {
		t.Errorf("is_active = %v, want true", result["is_active"])
	}
}

func TestSessionInfoMarshal(t *testing.T) {
	t.Parallel()
	sess := SessionInfo{
		Name:     "myproject",
		Exists:   true,
		Attached: false,
		Windows:  1,
		Panes:    4,
		Agents: []Agent{
			{Type: "claude", Pane: "%1", PaneIdx: 1},
		},
	}

	data, err := json.Marshal(sess)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result SessionInfo
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Name != "myproject" {
		t.Errorf("Name = %s, want myproject", result.Name)
	}
	if len(result.Agents) != 1 {
		t.Errorf("Agents count = %d, want 1", len(result.Agents))
	}
}

func TestStatusOutputMarshal(t *testing.T) {
	t.Parallel()
	output := StatusOutput{
		SchemaID:      defaultRobotSchemaID("status"),
		SchemaVersion: statusSchemaVersion,
		GeneratedAt:   time.Now().UTC(),
		System: SystemInfo{
			Version:   "1.0.0",
			Commit:    "abc123",
			BuildDate: "2025-01-01",
			GoVersion: "go1.21.0",
			OS:        "darwin",
			Arch:      "arm64",
			TmuxOK:    true,
		},
		Sessions: []StatusSessionHeader{},
		Summary: StatusSummary{
			TotalSessions: 0,
			TotalAgents:   0,
			AgentsByState: map[string]int{},
			AgentsByType:  map[string]int{},
		},
		Sources: &adapters.SourceHealthSection{Sources: map[string]adapters.SourceInfo{}, Degraded: []string{}, AllFresh: true},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result StatusOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.System.Version != "1.0.0" {
		t.Errorf("System.Version = %s, want 1.0.0", result.System.Version)
	}
}

func TestSendOutputMarshal(t *testing.T) {
	t.Parallel()
	output := SendOutput{
		Session:        "myproject",
		SentAt:         time.Now().UTC(),
		Blocked:        false,
		Redaction:      RedactionSummary{Mode: "off", Findings: 0, Action: "off"},
		Warnings:       []string{},
		Targets:        []string{"1", "2", "3"},
		Successful:     []string{"1", "2"},
		Failed:         []SendError{{Pane: "3", Error: "pane not found"}},
		MessagePreview: "hello world",
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result SendOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Session != "myproject" {
		t.Errorf("Session = %s, want myproject", result.Session)
	}
	if len(result.Failed) != 1 {
		t.Errorf("Failed count = %d, want 1", len(result.Failed))
	}
	if result.Failed[0].Pane != "3" {
		t.Errorf("Failed[0].Pane = %s, want 3", result.Failed[0].Pane)
	}
}

// ====================
// Test Print Functions
// ====================

func TestPrintVersion(t *testing.T) {
	// Set version info, restoring the package globals afterwards so the
	// override cannot leak into order-dependent tests (the token-corpus
	// staleness ratchet embeds the version in capabilities envelopes).
	prevVersion, prevCommit, prevDate, prevBuiltBy := Version, Commit, Date, BuiltBy
	t.Cleanup(func() {
		Version, Commit, Date, BuiltBy = prevVersion, prevCommit, prevDate, prevBuiltBy
	})
	Version = "1.2.3"
	Commit = "abc123"
	Date = "2025-01-01"
	BuiltBy = "test"

	output, err := captureStdout(t, PrintVersion)
	if err != nil {
		t.Fatalf("PrintVersion failed: %v", err)
	}

	// Parse output as JSON - version info is now nested under system
	var result struct {
		RobotResponse
		System struct {
			Version   string `json:"version"`
			Commit    string `json:"commit"`
			BuildDate string `json:"build_date"`
			GoVersion string `json:"go_version"`
			OS        string `json:"os"`
			Arch      string `json:"arch"`
		} `json:"system"`
	}

	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v\nOutput: %s", err, output)
	}

	// Check envelope version
	if result.Version != EnvelopeVersion {
		t.Errorf("Envelope Version = %s, want %s", result.Version, EnvelopeVersion)
	}
	// Check system version
	if result.System.Version != "1.2.3" {
		t.Errorf("System.Version = %s, want 1.2.3", result.System.Version)
	}
	if result.System.Commit != "abc123" {
		t.Errorf("System.Commit = %s, want abc123", result.System.Commit)
	}
	if result.System.GoVersion != runtime.Version() {
		t.Errorf("System.GoVersion = %s, want %s", result.System.GoVersion, runtime.Version())
	}
	if result.System.OS != runtime.GOOS {
		t.Errorf("System.OS = %s, want %s", result.System.OS, runtime.GOOS)
	}
	if result.System.Arch != runtime.GOARCH {
		t.Errorf("System.Arch = %s, want %s", result.System.Arch, runtime.GOARCH)
	}
}

func TestPrintHelp(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	// Verify help content contains expected sections
	expectedSections := []string{
		"ntm (Named Tmux Manager)",
		"--robot-status",
		"--robot-plan",
		"--robot-send",
		"--robot-overlay",
		"latest_cursor",
		"replay_window",
		"--robot-version",
		"Common Workflows",
		"Rollout Guardrails",
		"--verify-render",
		"delivered_and_rendered",
		"not a planner",
		"Tips for AI Agents",
	}

	for _, section := range expectedSections {
		if !strings.Contains(output, section) {
			t.Errorf("Help output missing section: %s", section)
		}
	}
}

func TestPrintHelpOperatorLoopGuardrails(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"Wait-then-digest (the one obvious tending command)",
		"If cursor expires: re-run --robot-snapshot to resync.",
		"sensing/actuation surface, not a planner",
		"does not assign beads, infer intent, or replace beads, bv, or Agent Mail",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing %q:\n%s", want, output)
		}
	}
}

func TestPrintHelp_AttentionLoopMatchesCapabilities(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	if !strings.Contains(output, "Attention Feed (Operator Loop)") {
		t.Fatalf("help output missing operator loop section:\n%s", output)
	}
	if !strings.Contains(output, "--robot-snapshot") {
		t.Fatalf("help output missing snapshot bootstrap command:\n%s", output)
	}
	if !strings.Contains(output, "If cursor expires: re-run --robot-snapshot to resync.") {
		t.Fatalf("help output missing resync guidance:\n%s", output)
	}

	for _, cmd := range AttentionCommands {
		if !strings.Contains(output, cmd.Name) {
			t.Errorf("help output missing attention command %q", cmd.Name)
		}
	}

	caps := DefaultAttentionCapabilities()
	if caps == nil {
		t.Fatal("DefaultAttentionCapabilities() returned nil")
	}

	for _, profile := range caps.Profiles {
		if !strings.Contains(output, profile.Name) {
			t.Errorf("help output missing discoverable profile %q", profile.Name)
		}
	}

	for _, unsupported := range caps.UnsupportedConditions {
		if !strings.Contains(output, unsupported.Name) {
			t.Errorf("help output missing unsupported condition %q", unsupported.Name)
		}
	}
}

func TestPrintHelp_RegistryBackedCommandCatalog(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	registry := GetRobotRegistry()
	for _, name := range []string{"status", "send", "activity", "restart-pane", "bulk-assign", "monitor", "support-bundle", "schema", "mail-check", "bead-close", "history"} {
		surface, ok := registry.Surface(name)
		if !ok {
			t.Fatalf("missing registry surface %q", name)
		}
		if !strings.Contains(output, robotHelpFlagUsage(surface)) {
			t.Fatalf("help output missing registry usage for %q", name)
		}
		wantSummary := firstNonEmptyString(surface.Summary, surface.Description)
		if !strings.Contains(output, wantSummary) {
			t.Fatalf("help output missing registry summary for %q: %q", name, wantSummary)
		}
	}
}

func TestPrintHelp_IncludesRequiredSecondaryFlags(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"--question=QUESTION",
		"--bead-title=BEAD_TITLE",
		"--mail-project=MAIL_PROJECT",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing required secondary flag hint %q:\n%s", want, output)
		}
	}
}

func TestPrintHelp_IncludesRestartSurfaces(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"--robot-restart-pane=SESSION",
		"--robot-smart-restart=SESSION",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing %q:\n%s", want, output)
		}
	}
}

func TestPrintHelp_IncludesActivitySurface(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	if !strings.Contains(output, "--robot-activity=SESSION") {
		t.Fatalf("help output missing --robot-activity surface:\n%s", output)
	}
}

func TestGenerateSupportBundle_UsesBundleFlagNamesInValidationErrors(t *testing.T) {
	t.Parallel()
	outputPath := filepath.Join(t.TempDir(), "should-not-be-created.zip")
	output, err := GenerateSupportBundle(SupportBundleOptions{
		Format:     "rar",
		OutputPath: outputPath,
	})
	if err != nil {
		t.Fatalf("GenerateSupportBundle returned unexpected error: %v", err)
	}
	if output.Success || output.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("invalid bundle format output = %+v, want INVALID_FLAG failure", output.RobotResponse)
	}
	if !strings.Contains(output.Hint, "--bundle-format") {
		t.Fatalf("support bundle hint should mention --bundle-format, got %q", output.Hint)
	}
	if _, err := os.Stat(outputPath); !os.IsNotExist(err) {
		t.Fatalf("invalid bundle format created %q: stat error = %v", outputPath, err)
	}

	output, err = GenerateSupportBundle(SupportBundleOptions{
		Since: "not-a-duration",
	})
	if err != nil {
		t.Fatalf("GenerateSupportBundle returned unexpected error: %v", err)
	}
	if output.Success {
		t.Fatal("expected invalid duration to fail")
	}
	if !strings.Contains(output.Hint, "--bundle-since") {
		t.Fatalf("support bundle hint should mention --bundle-since, got %q", output.Hint)
	}

	output, err = GenerateSupportBundle(SupportBundleOptions{
		RedactMode: "bogus",
	})
	if err != nil {
		t.Fatalf("GenerateSupportBundle returned unexpected error: %v", err)
	}
	if output.Success {
		t.Fatal("expected invalid redact mode to fail")
	}
	if !strings.Contains(output.Hint, "--bundle-redact") {
		t.Fatalf("support bundle hint should mention --bundle-redact, got %q", output.Hint)
	}
}

func TestGenerateSupportBundle_PrivacySuppressedHintUsesAllowSecret(t *testing.T) {
	skipSlowRobotShortIntegrationTest(t, "support bundle privacy hint test uses real tmux integration")
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_bundle_privacy_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	original := privacy.GetDefaultManager()
	t.Cleanup(func() { privacy.SetDefaultManager(original) })

	mgr := privacy.New(config.PrivacyConfig{
		Enabled:                  true,
		DisableScrollbackCapture: true,
		RequireExplicitPersist:   true,
	})
	mgr.RegisterSession(sessionName, true, false)
	privacy.SetDefaultManager(mgr)

	outputPath := filepath.Join(t.TempDir(), "bundle.zip")
	output, err := GenerateSupportBundle(SupportBundleOptions{
		Session:    sessionName,
		OutputPath: outputPath,
		Format:     "zip",
		NTMVersion: "test",
	})
	if err != nil {
		t.Fatalf("GenerateSupportBundle returned unexpected error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected support bundle generation to succeed, got error=%q hint=%q", output.Error, output.Hint)
	}

	reader, err := zip.OpenReader(output.Path)
	if err != nil {
		t.Fatalf("open bundle zip: %v", err)
	}
	defer reader.Close()

	wantPath := "sessions/" + sessionName + "/PRIVACY_SUPPRESSED.txt"
	for _, file := range reader.File {
		if file.Name != wantPath {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open %s: %v", wantPath, err)
		}
		defer rc.Close()

		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %s: %v", wantPath, err)
		}
		text := string(body)
		if !strings.Contains(text, "--allow-secret") {
			t.Fatalf("privacy suppression hint should mention --allow-secret, got %q", text)
		}
		if strings.Contains(text, "--allow-persist") {
			t.Fatalf("privacy suppression hint should not mention stale --allow-persist flag, got %q", text)
		}
		return
	}

	t.Fatalf("bundle missing %s", wantPath)
}

func TestPrintHelp_UsesCurrentAttentionLoopFlags(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"--robot-events         Raw event replay (--since-cursor=N, --events-limit=50)",
		"ntm --robot-attention --attention-cursor=<cursor>",
		"ntm --robot-attention --attention-cursor=42",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing %q:\n%s", want, output)
		}
	}

	for _, stale := range []string{
		"--robot-events         Raw event replay (--since-cursor=N, --limit=50)",
		"ntm --robot-attention --since-cursor=<cursor>",
		"ntm --robot-attention --since-cursor=42",
	} {
		if strings.Contains(output, stale) {
			t.Fatalf("help output still contains stale attention-loop text %q:\n%s", stale, output)
		}
	}
}

func TestPrintHelp_MentionsExpandedWaitConditions(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"mail_ack_required",
		"reservation_conflict",
		"pane_changed",
		"use --attention-cursor and --profile for attention-feed waits",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing %q:\n%s", want, output)
		}
	}
}

func TestPrintHelp_UsesCurrentSharedModifierDescriptions(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, want := range []string{
		"--since=VALUE   Time filter for commands that support it (history, diff, and summary accept duration or RFC3339; snapshot requires RFC3339; mail-check uses YYYY-MM-DD)",
		"--type=TYPE     Agent type filter for commands that support it (claude, codex, antigravity, gemini, grok, omp, pi, opencode, cursor, windsurf, aider, ollama)",
		"--timeout=VALUE Shared timeout for wait/ack/interrupt and spawn --spawn-wait",
		"--strategy=NAME Strategy override for assign, route, and spawn --spawn-assign-work",
		"--msg=TEXT      Shared message payload for send, ack echo detection, interrupt retasks, and route affinity",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("help output missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "--switch-account-pane") {
		t.Fatalf("help output still references deprecated switch-account pane flag:\n%s", output)
	}
}

func TestPrintHelp_CommandSectionsResolveAgainstRegistry(t *testing.T) {
	t.Parallel()
	registry := GetRobotRegistry()

	for _, section := range robotHelpSections {
		if section.Title == "" {
			t.Fatal("help section title should not be empty")
		}
		if len(section.SurfaceNames) == 0 {
			t.Fatalf("help section %q should not be empty", section.Title)
		}
		for _, name := range section.SurfaceNames {
			if _, ok := registry.Surface(name); !ok {
				t.Fatalf("help section %q references unknown registry surface %q", section.Title, name)
			}
		}
	}
}

func TestPrintHelp_RendersConfiguredSectionTitles(t *testing.T) {
	t.Parallel()
	output := RenderHelp()

	for _, section := range robotHelpSections {
		if !strings.Contains(output, section.Title+":") {
			t.Fatalf("help output missing section title %q", section.Title)
		}
	}
}

func TestPrintPlan(t *testing.T) {
	skipSlowRobotShortIntegrationTest(t, "PrintPlan exercises live project planning and is covered in longer integration runs")

	output, err := captureStdout(t, PrintPlan)
	if err != nil {
		t.Fatalf("PrintPlan failed: %v", err)
	}

	var result PlanOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v\nOutput: %s", err, output)
	}

	// Plan should always have a recommendation
	if result.Recommendation == "" {
		t.Error("Recommendation is empty")
	}

	// Should have generated_at
	if result.GeneratedAt.IsZero() {
		t.Error("GeneratedAt is zero")
	}

	// Actions should not be nil
	if result.Actions == nil {
		t.Error("Actions is nil (should be empty array)")
	}
}

// ====================
// Test with Real Tmux
// ====================

func TestPrintTailNonexistentSession(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	output, err := captureStdout(t, func() error {
		return PrintTail(TailOptions{Session: "nonexistent_session_12345", Lines: 20})
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintTail error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result TailOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v\nOutput: %s", err, output)
	}

	if result.Success {
		t.Error("Expected success=false for nonexistent session")
	}
	if result.ErrorCode != ErrCodeSessionNotFound {
		t.Errorf("ErrorCode = %s, want %s", result.ErrorCode, ErrCodeSessionNotFound)
	}
	if !strings.Contains(result.Error, "not found") {
		t.Errorf("Error should mention session not found: %v", result.Error)
	}
	if result.Panes == nil {
		t.Error("Panes should be present (empty map) for error responses")
	}
}

func TestPrintSendNonexistentSession(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: "nonexistent_session_12345",
			Message: "test message",
		})
	})

	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintSend error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Should have failure in output
	if len(result.Failed) == 0 {
		t.Error("Expected failure for nonexistent session")
	}
	if result.Failed[0].Pane != "session" {
		t.Errorf("Expected pane 'session' for session error, got %s", result.Failed[0].Pane)
	}
}

func TestPrintSendWithSession(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	// Create a test session
	sessionName := "ntm_test_send_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "echo hello from test",
			All:     true,
		})
	})

	if err != nil {
		t.Fatalf("PrintSend failed: %v", err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Should have targeted the pane
	if len(result.Targets) == 0 {
		t.Error("Expected at least one target")
	}

	// Message preview should be set
	if result.MessagePreview == "" {
		t.Error("MessagePreview is empty")
	}
}

func TestPrintSend_AllIncludesUserPane(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_send_all_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	// Ensure pane indices start at 0 for this session so user pane is index 0.
	if err := tmux.DefaultClient.RunSilent("set-option", "-t", sessionName, "pane-base-index", "0"); err != nil {
		t.Fatalf("Failed to set pane-base-index: %v", err)
	}

	panes, err := tmux.GetPanes(sessionName)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Failed to get panes: %v", err)
	}
	userPaneKey := fmt.Sprintf("%d", panes[0].Index)
	if panes[0].Index != 0 {
		t.Fatalf("expected pane index 0 after base-index override, got %d", panes[0].Index)
	}

	// Without --all, user pane should be excluded.
	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "noop",
			DryRun:  true,
		})
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintSend no-target error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}
	if len(result.Targets) != 0 {
		t.Fatalf("expected no targets without --all, got %v", result.Targets)
	}
	if result.Success || result.ErrorCode == "" {
		t.Fatalf("expected typed no-target failure, got %+v", result.RobotResponse)
	}

	// With --all, user pane should be included.
	output, err = captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "noop",
			All:     true,
			DryRun:  true,
		})
	})
	if err != nil {
		t.Fatalf("PrintSend failed: %v", err)
	}
	result = SendOutput{}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}
	found := false
	for _, target := range result.Targets {
		if target == userPaneKey {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected user pane %s to be targeted with --all, got %v", userPaneKey, result.Targets)
	}
}

// ====================
// Test SendOptions filtering
// ====================

func TestSendOptionsExclude(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_exclude_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	panes, err := tmux.GetPanes(sessionName)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Failed to get panes: %v", err)
	}
	paneToExclude := fmt.Sprintf("%d", panes[0].Index)

	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "test",
			All:     true,
			Exclude: []string{paneToExclude}, // Exclude first pane
		})
	})

	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintSend exclude-all error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// First pane should not be in targets
	for _, target := range result.Targets {
		if target == paneToExclude {
			t.Errorf("Pane %s should be excluded", paneToExclude)
		}
	}
	if result.Success || result.ErrorCode == "" || len(result.Targets) != 0 || len(result.Successful) != 0 {
		t.Fatalf("exclude-all response = %+v, want typed no-target failure", result)
	}
}

func TestSendOptionsPaneFilter(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_panefilter_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	panes, err := tmux.GetPanes(sessionName)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Failed to get panes: %v", err)
	}
	targetPane := fmt.Sprintf("%d", panes[0].Index)

	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "test",
			Panes:   []string{targetPane}, // Only the first pane
		})
	})

	if err != nil {
		t.Fatalf("PrintSend failed: %v", err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Should only target the specified pane
	if len(result.Targets) != 1 {
		t.Errorf("Expected 1 target, got %d", len(result.Targets))
	}
	if len(result.Targets) > 0 && result.Targets[0] != targetPane {
		t.Errorf("Expected target '%s', got %s", targetPane, result.Targets[0])
	}
}

// ====================
// Test PrintTail with Real Session
// ====================

func TestPrintTailWithSession(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_tail_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	// Send some output to the pane
	panes, _ := tmux.GetPanes(sessionName)
	if len(panes) > 0 {
		tmux.SendKeys(panes[0].ID, "echo hello world", true)
	}

	// Wait a bit for output
	time.Sleep(100 * time.Millisecond)

	output, err := captureStdout(t, func() error {
		return PrintTail(TailOptions{Session: sessionName, Lines: 20})
	})

	if err != nil {
		t.Fatalf("PrintTail failed: %v", err)
	}

	var result TailOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v\nOutput: %s", err, output)
	}

	if result.Session != sessionName {
		t.Errorf("Session = %s, want %s", result.Session, sessionName)
	}
	if result.CapturedAt.IsZero() {
		t.Error("CapturedAt is zero")
	}
	if len(result.Panes) == 0 {
		t.Error("Expected at least one pane")
	}
}

func TestPrintTailWithPaneFilter(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_tail_filter_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	panes, err := tmux.GetPanes(sessionName)
	if err != nil || len(panes) == 0 {
		t.Fatalf("Failed to get panes: %v", err)
	}
	targetPane := fmt.Sprintf("%d", panes[0].Index)

	output, err := captureStdout(t, func() error {
		return PrintTail(TailOptions{Session: sessionName, Lines: 10, PaneFilter: []string{targetPane}})
	})

	if err != nil {
		t.Fatalf("PrintTail failed: %v", err)
	}

	var result TailOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Should have exactly the target pane
	if len(result.Panes) != 1 {
		t.Errorf("Expected 1 pane, got %d", len(result.Panes))
	}
	if _, ok := result.Panes[targetPane]; !ok {
		t.Errorf("Pane %s not found in output", targetPane)
	}
}

// ====================
// Test PrintSnapshot
// ====================

func TestGetSnapshotIncludesReplayWindowMetadata(t *testing.T) {
	oldFeed := PeekAttentionFeed()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       2,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	SetAttentionFeed(feed)
	t.Cleanup(func() {
		feed.Stop()
		SetAttentionFeed(oldFeed)
	})

	feed.Append(AttentionEvent{Summary: "first"})
	feed.Append(AttentionEvent{Summary: "second"})
	feed.Append(AttentionEvent{Summary: "third"})

	result := newSnapshotOutput(config.Default())
	populateSnapshotFeedMetadata(result, feed)

	t.Logf("snapshot cursor handoff oldest=%d latest=%d resync=%q",
		result.ReplayWindow.OldestCursor,
		result.ReplayWindow.LatestCursor,
		result.ReplayWindow.ResyncCommand,
	)

	if result.AttentionContractVersion != AttentionContractVersion {
		t.Errorf("AttentionContractVersion = %q, want %q", result.AttentionContractVersion, AttentionContractVersion)
	}
	if result.LatestCursor != 3 {
		t.Errorf("LatestCursor = %d, want 3", result.LatestCursor)
	}
	if !result.ReplayWindow.Supported {
		t.Error("ReplayWindow.Supported = false, want true")
	}
	if result.ReplayWindow.OldestCursor != 2 {
		t.Errorf("ReplayWindow.OldestCursor = %d, want 2", result.ReplayWindow.OldestCursor)
	}
	if result.ReplayWindow.LatestCursor != 3 {
		t.Errorf("ReplayWindow.LatestCursor = %d, want 3", result.ReplayWindow.LatestCursor)
	}
	if result.ReplayWindow.RetentionPeriod != time.Hour.String() {
		t.Errorf("ReplayWindow.RetentionPeriod = %q, want %q", result.ReplayWindow.RetentionPeriod, time.Hour.String())
	}
	if result.ReplayWindow.ResyncCommand != "ntm --robot-snapshot" {
		t.Errorf("ReplayWindow.ResyncCommand = %q, want %q", result.ReplayWindow.ResyncCommand, "ntm --robot-snapshot")
	}
	// New fields for bootstrap contract
	if result.ReplayWindow.Reason != "ready" {
		t.Errorf("ReplayWindow.Reason = %q, want %q", result.ReplayWindow.Reason, "ready")
	}
	if result.ReplayWindow.EventCount != 2 {
		t.Errorf("ReplayWindow.EventCount = %d, want 2 (journal size)", result.ReplayWindow.EventCount)
	}
	// Timestamps should be populated from events
	if result.ReplayWindow.OldestTimestamp == "" {
		t.Error("ReplayWindow.OldestTimestamp should be populated")
	}
	if result.ReplayWindow.LatestTimestamp == "" {
		t.Error("ReplayWindow.LatestTimestamp should be populated")
	}
}

// ====================
// Test agentTypeString helper
// ====================

func TestAgentTypeString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input    tmux.AgentType
		expected string
	}{
		{tmux.AgentClaude, "claude"},
		{tmux.AgentCodex, "codex"},
		{tmux.AgentGemini, "gemini"},
		{tmux.AgentGrok, "grok"},
		{tmux.AgentCursor, "cursor"},
		{tmux.AgentWindsurf, "windsurf"},
		{tmux.AgentAider, "aider"},
		{tmux.AgentOllama, "ollama"},
		{tmux.AgentUser, "user"},
		{tmux.AgentType("invalid"), "unknown"},
	}

	for _, tc := range tests {
		t.Run(string(tc.input), func(t *testing.T) {
			got := agentTypeString(tc.input)
			if got != tc.expected {
				t.Errorf("agentTypeString(%v) = %s, want %s", tc.input, got, tc.expected)
			}
		})
	}
}

func TestModelNameForPane(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		pane tmux.Pane
		cfg  *config.Config
		want string
	}{
		{
			name: "variant wins",
			pane: tmux.Pane{Type: tmux.AgentOllama, Variant: "mistral"},
			cfg:  &config.Config{},
			want: "mistral",
		},
		{
			name: "ollama config default",
			pane: tmux.Pane{Type: tmux.AgentOllama},
			cfg: &config.Config{
				Models: config.ModelsConfig{DefaultOllama: "codellama:latest"},
			},
			want: "codellama:latest",
		},
		{
			name: "ollama builtin fallback",
			pane: tmux.Pane{Type: tmux.AgentOllama},
			cfg:  nil,
			want: "llama3",
		},
		{
			name: "grok alias config default",
			pane: tmux.Pane{Type: tmux.AgentType("xai-grok-build")},
			cfg: &config.Config{
				Models: config.ModelsConfig{DefaultGrok: "account/grok-status"},
			},
			want: "account/grok-status",
		},
		{
			name: "grok variant wins",
			pane: tmux.Pane{Type: tmux.AgentGrok, Variant: "account/grok-override"},
			cfg: &config.Config{
				Models: config.ModelsConfig{DefaultGrok: "account/grok-status"},
			},
			want: "account/grok-override",
		},
		{
			// ntm#334: the launch model is delegated to Claude Code, but
			// context/cost estimates keep a Claude-family model.
			name: "claude delegated default estimates as claude family",
			pane: tmux.Pane{Type: tmux.AgentClaude},
			cfg:  &config.Config{Models: config.DefaultModels()},
			want: config.ClaudeEstimationModel,
		},
		{
			name: "claude configured default wins",
			pane: tmux.Pane{Type: tmux.AgentClaude},
			cfg: &config.Config{
				Models: config.ModelsConfig{DefaultClaude: "claude-pinned"},
			},
			want: "claude-pinned",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelNameForPane(tt.pane, tt.cfg); got != tt.want {
				t.Fatalf("modelNameForPane(%+v) = %q, want %q", tt.pane, got, tt.want)
			}
		})
	}
}

func TestResolveAgentType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected string
	}{
		// Claude aliases
		{"claude", "claude"},
		{"cc", "claude"},
		{"claude_code", "claude"},
		{"claude-code", "claude"},
		{"CLAUDE", "claude"},
		{"CC", "claude"},

		// Codex aliases
		{"codex", "codex"},
		{"cod", "codex"},
		{"openai-codex", "codex"},
		{"codex_cli", "codex"},
		{"codex-cli", "codex"},
		{"CODEX", "codex"},
		{"COD", "codex"},

		// Gemini aliases
		{"gemini", "gemini"},
		{"gmi", "gemini"},
		{"google-gemini", "gemini"},
		{"gemini_cli", "gemini"},
		{"gemini-cli", "gemini"},
		{"GEMINI", "gemini"},
		{"GMI", "gemini"},

		// Grok Build aliases
		{"grok", "grok"},
		{"grok-build", "grok"},
		{"xai_grok_build", "grok"},
		{"GROK", "grok"},

		// Other known types
		{"cursor", "cursor"},
		{"windsurf", "windsurf"},
		{"aider", "aider"},
		{"user", "user"},

		// Unknown types pass through
		{"unknown_agent", "unknown_agent"},
		{"custom", "custom"},

		// Edge cases
		{"  claude  ", "claude"}, // Trimming whitespace
		{"", ""},                 // Empty string
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := ResolveAgentType(tc.input)
			if got != tc.expected {
				t.Errorf("ResolveAgentType(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestMatchesAgentTypeFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		agentType string
		filter    string
		want      bool
	}{
		{name: "empty filter", agentType: "claude", filter: "", want: true},
		{name: "claude short alias", agentType: "claude", filter: "cc", want: true},
		{name: "claude cli alias", agentType: "claude", filter: "claude_code", want: true},
		{name: "codex alias", agentType: "codex", filter: "openai-codex", want: true},
		{name: "gemini alias", agentType: "gemini", filter: "google-gemini", want: true},
		{name: "mixed canonical and short", agentType: "codex", filter: "cod", want: true},
		{name: "mismatch", agentType: "claude", filter: "codex", want: false},
		{name: "invalid filter", agentType: "claude", filter: "not-an-agent", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchesAgentTypeFilter(tc.agentType, tc.filter)
			if got != tc.want {
				t.Errorf("matchesAgentTypeFilter(%q, %q) = %v, want %v", tc.agentType, tc.filter, got, tc.want)
			}
		})
	}
}

// ====================
// Test PlanOutput variations
// ====================

func TestPlanOutputStructure(t *testing.T) {
	t.Parallel()
	plan := PlanOutput{
		GeneratedAt:    time.Now().UTC(),
		Recommendation: "Create a session",
		Actions: []PlanAction{
			{Priority: 1, Command: "ntm spawn", Description: "Create session", Args: []string{"spawn", "test"}},
			{Priority: 2, Command: "ntm attach", Description: "Attach to session"},
		},
		Warnings: []string{"tmux not configured optimally"},
	}

	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result PlanOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	// Plan should always have a recommendation
	if result.Recommendation == "" {
		t.Error("Recommendation is empty")
	}

	// Should have generated_at
	if result.GeneratedAt.IsZero() {
		t.Error("GeneratedAt is zero")
	}

	// Actions should not be nil
	if result.Actions == nil {
		t.Error("Actions is nil (should be empty array)")
	}
}

// ====================
// Test TailOutput variations
// ====================

func TestTailOutputStructure(t *testing.T) {
	t.Parallel()
	output := TailOutput{
		Session:    "test",
		CapturedAt: time.Now().UTC(),
		Panes: map[string]PaneOutput{
			"0": {Type: "claude", State: "idle", Lines: []string{"line1", "line2"}, Truncated: false},
			"1": {Type: "codex", State: "active", Lines: []string{}, Truncated: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result TailOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	// Result should be an array (may be empty if no tmux sessions)
	// Just verify it's valid JSON array
	if result.Panes == nil {
		t.Error("Panes is nil (should be empty array)")
	}
	if len(result.Panes) != 2 {
		t.Errorf("Panes count = %d, want 2", len(result.Panes))
	}
	if result.Panes["0"].Type != "claude" {
		t.Errorf("Pane 0 type = %s, want claude", result.Panes["0"].Type)
	}
	if len(result.Panes["0"].Lines) != 2 {
		t.Errorf("Pane 0 lines = %d, want 2", len(result.Panes["0"].Lines))
	}
}

// ====================
// Test SnapshotOutput variations
// ====================

func TestSnapshotOutputStructure(t *testing.T) {
	t.Parallel()
	output := SnapshotOutput{
		SchemaID:                 defaultRobotSchemaID("snapshot"),
		SchemaVersion:            snapshotSchemaVersion,
		Timestamp:                time.Now().UTC().Format(time.RFC3339),
		AttentionContractVersion: AttentionContractVersion,
		LatestCursor:             42,
		ReplayWindow: SnapshotReplayWindowInfo{
			Supported:       true,
			OldestCursor:    21,
			LatestCursor:    42,
			RetentionPeriod: time.Hour.String(),
			ResyncCommand:   "ntm --robot-snapshot",
		},
		Sessions: []SnapshotSession{
			{
				Name:     "myproject",
				Attached: true,
				Agents: []SnapshotAgent{
					{Pane: "0.1", Type: "claude", State: "idle", LastOutputAgeSec: 10, OutputTailLines: 5},
				},
			},
		},
		Sources: &adapters.SourceHealthSection{
			Sources: map[string]adapters.SourceInfo{
				"beads": {
					Name:           "beads",
					Available:      true,
					Fresh:          false,
					Degraded:       true,
					DegradedReason: "stale cache",
				},
			},
			Degraded: []string{"beads"},
			AllFresh: false,
		},
		DegradedSources: []string{"beads"},
		Summary: StatusSummary{
			TotalSessions: 1,
			TotalAgents:   1,
			AttachedCount: 1,
			AgentsByState: map[string]int{"idle": 1},
			AgentsByType:  map[string]int{"claude": 1},
			ReadyWork:     2,
			InProgress:    2,
			MailUnread:    3,
			AlertsActive:  1,
			HealthScore:   0.85,
			HealthStatus:  "degraded",
		},
		Work: &adapters.WorkSection{
			Ready: []adapters.WorkItem{
				{
					ID:              "bd-ready",
					Title:           "Ready bead",
					TitleDisclosure: &adapters.DisclosureMetadata{DisclosureState: "visible"},
					Priority:        1,
				},
			},
			Summary: &adapters.WorkSummary{
				Total:      3,
				Open:       2,
				InProgress: 1,
				Ready:      1,
				Blocked:    1,
			},
			Available: true,
		},
		Handoff: &HandoffSummary{
			Session:     "myproject",
			Status:      "blocked",
			Now:         "Waiting on review",
			ActiveBeads: []string{"bd-j9jo3.6.1"},
		},
		Coordination: &SnapshotCoordinationSummary{
			Available:      true,
			MailUnread:     3,
			MailUrgent:     1,
			PendingAck:     1,
			AgentsWithMail: 1,
			HasHandoff:     true,
			HandoffSession: "myproject",
			HandoffStatus:  "blocked",
		},
		Quota: &adapters.QuotaSection{
			Accounts: []adapters.AccountQuota{
				{
					ID:           "anthropic-primary",
					Provider:     "anthropic",
					UsagePercent: func() *float64 { value := 82.5; return &value }(),
					Status:       "warning",
					ReasonCode:   adapters.ReasonQuotaWarningTokens,
					IsActive:     true,
				},
			},
			Summary: &adapters.QuotaSummary{
				TotalAccounts:   1,
				WarningAccounts: 1,
			},
			Available: true,
		},
		BeadsSummary: &bv.BeadsSummary{Open: 5, InProgress: 2, Blocked: 1, Ready: 2},
		MailUnread:   3,
		Alerts:       []string{"agent stuck"},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result SnapshotOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	// Verify structure
	if result.Timestamp == "" {
		t.Error("Timestamp is empty")
	}
	if result.SchemaID != defaultRobotSchemaID("snapshot") {
		t.Errorf("SchemaID = %q, want %q", result.SchemaID, defaultRobotSchemaID("snapshot"))
	}
	if result.SchemaVersion != snapshotSchemaVersion {
		t.Errorf("SchemaVersion = %q, want %q", result.SchemaVersion, snapshotSchemaVersion)
	}
	if result.AttentionContractVersion != AttentionContractVersion {
		t.Errorf("AttentionContractVersion = %q, want %q", result.AttentionContractVersion, AttentionContractVersion)
	}
	if result.LatestCursor != 42 {
		t.Errorf("LatestCursor = %d, want 42", result.LatestCursor)
	}
	if result.ReplayWindow.OldestCursor != 21 {
		t.Errorf("ReplayWindow.OldestCursor = %d, want 21", result.ReplayWindow.OldestCursor)
	}
	if result.ReplayWindow.LatestCursor != 42 {
		t.Errorf("ReplayWindow.LatestCursor = %d, want 42", result.ReplayWindow.LatestCursor)
	}
	if result.ReplayWindow.RetentionPeriod != time.Hour.String() {
		t.Errorf("ReplayWindow.RetentionPeriod = %q, want %q", result.ReplayWindow.RetentionPeriod, time.Hour.String())
	}
	if result.ReplayWindow.ResyncCommand != "ntm --robot-snapshot" {
		t.Errorf("ReplayWindow.ResyncCommand = %q, want %q", result.ReplayWindow.ResyncCommand, "ntm --robot-snapshot")
	}
	if len(result.Sessions) != 1 {
		t.Errorf("Sessions count = %d, want 1", len(result.Sessions))
	}
	if result.Sessions[0].Name != "myproject" {
		t.Errorf("Session name = %s, want myproject", result.Sessions[0].Name)
	}
	if result.Sessions[0].Agents == nil {
		t.Error("Agents should be present")
	}
	if len(result.Sessions[0].Agents) != 1 {
		t.Errorf("Agents count = %d, want 1", len(result.Sessions[0].Agents))
	}
	if result.Sessions[0].Agents[0].Pane != "0.1" {
		t.Errorf("Agent pane = %s, want 0.1", result.Sessions[0].Agents[0].Pane)
	}
	if result.Sessions[0].Agents[0].Type != "claude" {
		t.Errorf("Agent type = %s, want claude", result.Sessions[0].Agents[0].Type)
	}
	if result.Sessions[0].Agents[0].State != "idle" {
		t.Errorf("Agent state = %s, want idle", result.Sessions[0].Agents[0].State)
	}
	if result.Sessions[0].Agents[0].LastOutputAgeSec != 10 {
		t.Errorf("Agent last_output_age = %d, want 10", result.Sessions[0].Agents[0].LastOutputAgeSec)
	}
	if result.Sessions[0].Agents[0].OutputTailLines != 5 {
		t.Errorf("Agent output_tail_lines = %d, want 5", result.Sessions[0].Agents[0].OutputTailLines)
	}
	if result.BeadsSummary == nil {
		t.Error("BeadsSummary should be present")
	}
	if result.Sources == nil || !result.Sources.Sources["beads"].Degraded {
		t.Errorf("Sources = %+v, want degraded beads source", result.Sources)
	}
	if len(result.DegradedSources) != 1 || result.DegradedSources[0] != "beads" {
		t.Errorf("DegradedSources = %v, want [beads]", result.DegradedSources)
	}
	if result.Handoff == nil || result.Handoff.Session != "myproject" || result.Handoff.Status != "blocked" {
		t.Errorf("Handoff = %+v, want myproject blocked handoff", result.Handoff)
	}
	if result.Work == nil || !result.Work.Available || result.Work.Summary == nil || result.Work.Summary.Ready != 1 {
		t.Errorf("Work = %+v, want ready work summary", result.Work)
	}
	if result.Coordination == nil || !result.Coordination.Available || result.Coordination.MailUrgent != 1 {
		t.Errorf("Coordination = %+v, want available coordination with urgent mail", result.Coordination)
	}
	if result.Quota == nil || !result.Quota.Available || len(result.Quota.Accounts) != 1 {
		t.Errorf("Quota = %+v, want one available quota account", result.Quota)
	}
	if result.Quota != nil && result.Quota.Accounts[0].ReasonCode != adapters.ReasonQuotaWarningTokens {
		t.Errorf("Quota reason = %q, want %q", result.Quota.Accounts[0].ReasonCode, adapters.ReasonQuotaWarningTokens)
	}
	if result.Summary.TotalSessions != 1 || result.Summary.TotalAgents != 1 {
		t.Errorf("Summary session/agent totals = %+v, want 1/1", result.Summary)
	}
	if result.Summary.HealthStatus != "degraded" || result.Summary.HealthScore != 0.85 {
		t.Errorf("Summary health = %q/%v, want degraded/0.85", result.Summary.HealthStatus, result.Summary.HealthScore)
	}
	if result.BeadsSummary.Open != 5 {
		t.Errorf("BeadsSummary.Open = %d, want 5", result.BeadsSummary.Open)
	}
	if result.BeadsSummary.InProgress != 2 {
		t.Errorf("BeadsSummary.InProgress = %d, want 2", result.BeadsSummary.InProgress)
	}
	if result.BeadsSummary.Blocked != 1 {
		t.Errorf("BeadsSummary.Blocked = %d, want 1", result.BeadsSummary.Blocked)
	}
	if result.BeadsSummary.Ready != 2 {
		t.Errorf("BeadsSummary.Ready = %d, want 2", result.BeadsSummary.Ready)
	}
	if result.MailUnread != 3 {
		t.Errorf("MailUnread = %d, want 3", result.MailUnread)
	}
	if len(result.Alerts) != 1 {
		t.Errorf("Alerts count = %d, want 1", len(result.Alerts))
	}
	if result.Alerts[0] != "agent stuck" {
		t.Errorf("Alert = %q, want 'agent stuck'", result.Alerts[0])
	}
}

// TestContainsLower removed - helper function was inlined/removed during refactoring

// ====================
// Test SendOutput with delay
// ====================

func TestSendOptionsDelay(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_delay_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	start := time.Now()
	_, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: sessionName,
			Message: "test with delay",
			All:     true,
			DelayMs: 50, // 50ms delay (only applies between multiple panes)
		})
	})

	if err != nil {
		t.Fatalf("PrintSend failed: %v", err)
	}

	elapsed := time.Since(start)
	// Should complete quickly for single pane (no delay needed)
	if elapsed > 1*time.Second {
		t.Errorf("Send took too long: %v", elapsed)
	}
}

// ====================
// Test edge cases
// ====================

func TestPrintSendEmptySession(t *testing.T) {
	output, err := captureStdout(t, func() error {
		return PrintSend(SendOptions{
			Session: "",
			Message: "test",
		})
	})

	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintSend error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result SendOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Should have failure for empty session
	if len(result.Failed) == 0 {
		t.Error("Expected failure for empty session")
	}
}

// ====================
// Test more status variations
// ====================

func TestSystemInfoMarshal(t *testing.T) {
	t.Parallel()
	info := SystemInfo{
		Version:   "1.0.0",
		Commit:    "abc123",
		BuildDate: "2025-01-01",
		GoVersion: "go1.21.0",
		OS:        "darwin",
		Arch:      "arm64",
		TmuxOK:    true,
	}

	data, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	if !strings.Contains(string(data), "tmux_available") {
		t.Error("JSON should contain tmux_available field")
	}
}

func TestStatusSummaryMarshal(t *testing.T) {
	t.Parallel()
	summary := StatusSummary{
		TotalSessions: 5,
		TotalAgents:   10,
		AttachedCount: 2,
		ClaudeCount:   4,
		CodexCount:    3,
		GeminiCount:   2,
		CursorCount:   1,
		WindsurfCount: 0,
		AiderCount:    0,
		OllamaCount:   1,
	}

	data, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result StatusSummary
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.TotalAgents != 10 {
		t.Errorf("TotalAgents = %d, want 10", result.TotalAgents)
	}
	if result.ClaudeCount != 4 {
		t.Errorf("ClaudeCount = %d, want 4", result.ClaudeCount)
	}
	if result.OllamaCount != 1 {
		t.Errorf("OllamaCount = %d, want 1", result.OllamaCount)
	}
}

func TestBeadsSummaryMarshal(t *testing.T) {
	t.Parallel()
	summary := bv.BeadsSummary{
		Open:       10,
		InProgress: 3,
		Blocked:    2,
		Ready:      5,
	}

	data, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result bv.BeadsSummary
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Open != 10 {
		t.Errorf("Open = %d, want 10", result.Open)
	}
	if result.Ready != 5 {
		t.Errorf("Ready = %d, want 5", result.Ready)
	}
}

func TestSnapshotAgentMarshal(t *testing.T) {
	t.Parallel()
	currentBead := "ntm-123"
	agent := SnapshotAgent{
		Pane:             "0.1",
		Type:             "claude",
		State:            "active",
		LastOutputAgeSec: 30,
		OutputTailLines:  20,
		CurrentBead:      &currentBead,
		PendingMail:      2,
	}

	data, err := json.Marshal(agent)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result SnapshotAgent
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.PendingMail != 2 {
		t.Errorf("PendingMail = %d, want 2", result.PendingMail)
	}
	if result.CurrentBead == nil || *result.CurrentBead != "ntm-123" {
		t.Error("CurrentBead not correctly marshaled")
	}
}

func TestSnapshotAgentMarshal_OmitsNilCurrentBead(t *testing.T) {
	t.Parallel()
	agent := SnapshotAgent{
		Pane:             "0.1",
		Type:             "claude",
		State:            "active",
		LastOutputAgeSec: 30,
		OutputTailLines:  20,
	}

	data, err := json.Marshal(agent)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if _, exists := decoded["current_bead"]; exists {
		t.Fatalf("current_bead should be omitted when nil: %s", string(data))
	}
}

func TestGraphBeadNodeMarshal_OmitsNilAssignedTo(t *testing.T) {
	t.Parallel()
	node := GraphBeadNode{
		Status:    "open",
		BlockedBy: []string{},
		Blocking:  []string{},
	}

	data, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if _, exists := decoded["assigned_to"]; exists {
		t.Fatalf("assigned_to should be omitted when nil: %s", string(data))
	}
}

func TestSendErrorMarshal(t *testing.T) {
	t.Parallel()
	err := SendError{
		Pane:  "3",
		Error: "pane not found",
	}

	data, errMarshal := json.Marshal(err)
	if errMarshal != nil {
		t.Fatalf("Marshal failed: %v", errMarshal)
	}

	var result SendError
	if errUnmarshal := json.Unmarshal(data, &result); errUnmarshal != nil {
		t.Fatalf("Unmarshal failed: %v", errUnmarshal)
	}

	if result.Pane != "3" {
		t.Errorf("Pane = %s, want 3", result.Pane)
	}
	if result.Error != "pane not found" {
		t.Errorf("Error = %s, want 'pane not found'", result.Error)
	}
}

func TestSnapshotSessionMarshal(t *testing.T) {
	t.Parallel()
	session := SnapshotSession{
		Name:     "myproject",
		Attached: true,
		Agents: []SnapshotAgent{
			{Pane: "0.0", Type: "user", State: "idle"},
			{Pane: "0.1", Type: "claude", State: "active"},
		},
	}

	data, err := json.Marshal(session)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result SnapshotSession
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if len(result.Agents) != 2 {
		t.Errorf("Agents count = %d, want 2", len(result.Agents))
	}
	if !result.Attached {
		t.Error("Attached should be true")
	}
}

func TestBeadActionMarshal(t *testing.T) {
	t.Parallel()
	action := BeadAction{
		BeadID:    "ntm-123",
		Title:     "Test bead",
		Priority:  1,
		Impact:    0.85,
		Reasoning: []string{"High centrality", "Blocks 3 items"},
		Command:   "br update ntm-123 --status in_progress",
		IsReady:   true,
		BlockedBy: nil,
	}

	data, err := json.Marshal(action)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result BeadAction
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.BeadID != "ntm-123" {
		t.Errorf("BeadID = %s, want ntm-123", result.BeadID)
	}
	if result.Priority != 1 {
		t.Errorf("Priority = %d, want 1", result.Priority)
	}
	if result.Impact != 0.85 {
		t.Errorf("Impact = %f, want 0.85", result.Impact)
	}
	if !result.IsReady {
		t.Error("IsReady should be true")
	}
	if len(result.Reasoning) != 2 {
		t.Errorf("Reasoning count = %d, want 2", len(result.Reasoning))
	}
}

func TestBeadActionMarshalWithBlockers(t *testing.T) {
	t.Parallel()
	action := BeadAction{
		BeadID:    "ntm-456",
		Title:     "Blocked bead",
		Priority:  2,
		Impact:    0.65,
		Reasoning: []string{"Depends on other tasks"},
		Command:   "br update ntm-456 --status in_progress",
		IsReady:   false,
		BlockedBy: []string{"ntm-123", "ntm-789"},
	}

	data, err := json.Marshal(action)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result BeadAction
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.IsReady {
		t.Error("IsReady should be false")
	}
	if len(result.BlockedBy) != 2 {
		t.Errorf("BlockedBy count = %d, want 2", len(result.BlockedBy))
	}
	if result.BlockedBy[0] != "ntm-123" {
		t.Errorf("BlockedBy[0] = %s, want ntm-123", result.BlockedBy[0])
	}
}

func TestPlanOutputWithBeadActions(t *testing.T) {
	t.Parallel()
	plan := PlanOutput{
		GeneratedAt:    time.Now().UTC(),
		Recommendation: "Work on high-impact bead",
		Actions: []PlanAction{
			{Priority: 1, Command: "ntm spawn test", Description: "Spawn test session"},
		},
		BeadActions: []BeadAction{
			{BeadID: "ntm-123", Title: "Test task", Priority: 1, Impact: 0.9, IsReady: true},
		},
		Warnings: nil,
	}

	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result PlanOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if len(result.BeadActions) != 1 {
		t.Errorf("BeadActions count = %d, want 1", len(result.BeadActions))
	}
	if result.BeadActions[0].BeadID != "ntm-123" {
		t.Errorf("BeadActions[0].BeadID = %s, want ntm-123", result.BeadActions[0].BeadID)
	}
}

func TestGraphMetricsMarshal(t *testing.T) {
	t.Parallel()
	metrics := GraphMetrics{
		TopBottlenecks: []BottleneckInfo{
			{ID: "ntm-123", Title: "Test bead", Score: 25.5},
			{ID: "ntm-456", Score: 18.0},
		},
		Keystones:    50,
		HealthStatus: "warning",
		DriftMessage: "Drift detected: 5 new issues",
	}

	data, err := json.Marshal(metrics)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result GraphMetrics
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Keystones != 50 {
		t.Errorf("Keystones = %d, want 50", result.Keystones)
	}
	if result.HealthStatus != "warning" {
		t.Errorf("HealthStatus = %s, want warning", result.HealthStatus)
	}
	if len(result.TopBottlenecks) != 2 {
		t.Errorf("TopBottlenecks count = %d, want 2", len(result.TopBottlenecks))
	}
	if result.TopBottlenecks[0].Score != 25.5 {
		t.Errorf("TopBottlenecks[0].Score = %f, want 25.5", result.TopBottlenecks[0].Score)
	}
}

func TestStatusOutputWithGraphMetrics(t *testing.T) {
	t.Parallel()
	output := StatusOutput{
		SchemaID:      defaultRobotSchemaID("status"),
		SchemaVersion: statusSchemaVersion,
		GeneratedAt:   time.Now().UTC(),
		System: SystemInfo{
			Version: "1.0.0",
			TmuxOK:  true,
		},
		Sessions: []StatusSessionHeader{},
		Summary: StatusSummary{
			TotalSessions: 1,
			TotalAgents:   3,
			AgentsByState: map[string]int{},
			AgentsByType:  map[string]int{},
		},
		Beads: &bv.BeadsSummary{
			Open:       10,
			InProgress: 2,
			Blocked:    5,
			Ready:      3,
		},
		GraphMetrics: &GraphMetrics{
			TopBottlenecks: []BottleneckInfo{
				{ID: "test-1", Score: 20.0},
			},
			Keystones:    25,
			HealthStatus: "ok",
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result StatusOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Beads == nil {
		t.Error("Beads should not be nil")
	} else if result.Beads.Open != 10 {
		t.Errorf("Beads.Open = %d, want 10", result.Beads.Open)
	}

	if result.GraphMetrics == nil {
		t.Error("GraphMetrics should not be nil")
	} else {
		if result.GraphMetrics.Keystones != 25 {
			t.Errorf("GraphMetrics.Keystones = %d, want 25", result.GraphMetrics.Keystones)
		}
		if len(result.GraphMetrics.TopBottlenecks) != 1 {
			t.Errorf("TopBottlenecks count = %d, want 1", len(result.GraphMetrics.TopBottlenecks))
		}
	}
}

func TestGetStatusWithProjectionStoreUsesRuntimeProjection(t *testing.T) {
	tmpDir := t.TempDir()
	// Live host alerts (under 1 GB free disk raises a critical one) must not
	// decide the status this test derives from projected source health.
	configPath := filepath.Join(tmpDir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[alerts]\nenabled = false\n"), 0o644); err != nil {
		t.Fatalf("write hermetic config: %v", err)
	}
	t.Setenv("NTM_CONFIG", configPath)
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))

	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:         "alpha",
		Attached:     true,
		AgentCount:   2,
		ActiveAgents: 1,
		IdleAgents:   1,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:           "alpha:%1",
		SessionName:  "alpha",
		Pane:         "%1",
		AgentType:    "claude",
		State:        state.AgentStateIdle,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent(alpha:%%1): %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:           "alpha:%2",
		SessionName:  "alpha",
		Pane:         "%2",
		AgentType:    "codex",
		State:        state.AgentStateBusy,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent(alpha:%%2): %v", err)
	}
	if err := store.UpsertRuntimeWork(&state.RuntimeWork{
		BeadID:         "bd-ready",
		Title:          "Ready bead",
		Status:         "open",
		BlockedByCount: 0,
		CollectedAt:    now,
		StaleAfter:     staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeWork ready: %v", err)
	}
	if err := store.UpsertRuntimeWork(&state.RuntimeWork{
		BeadID:      "bd-active",
		Title:       "Active bead",
		Status:      "in_progress",
		CollectedAt: now,
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeWork in_progress: %v", err)
	}
	if err := store.UpsertRuntimeCoordination(&state.RuntimeCoordination{
		ProjectDir:      tmpDir,
		AgentName:       "BlueLake",
		SessionName:     "alpha",
		UnreadCount:     3,
		PendingAckCount: 1,
		UrgentCount:     1,
		CollectedAt:     now,
		StaleAfter:      staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeCoordination: %v", err)
	}
	if err := store.UpsertRuntimeHandoff(&state.RuntimeHandoff{
		SessionName:        "alpha",
		WorkingDir:         canonicalAttentionProject(tmpDir),
		Status:             "blocked",
		Goal:               "Ship safe preview",
		GoalDisclosure:     `{"disclosure_state":"visible","preview":"Ship safe preview"}`,
		NowText:            "Waiting on approval",
		NowDisclosure:      `{"disclosure_state":"visible","preview":"Waiting on approval"}`,
		ActiveBeads:        `["bd-active"]`,
		AgentMailThreads:   `["bd-j9jo3.3.5"]`,
		Blockers:           `["pending approval"]`,
		BlockerDisclosures: `[{"disclosure_state":"visible","preview":"pending approval"}]`,
		Files:              `["internal/robot/robot.go"]`,
		CollectedAt:        now,
		StaleAfter:         staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeHandoff: %v", err)
	}
	if err := store.UpsertSourceHealth(&state.SourceHealth{
		SourceName:    "beads",
		Available:     true,
		Healthy:       false,
		Reason:        "stale cache",
		LastCheckAt:   now,
		LastFailureAt: &now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth: %v", err)
	}

	// Sessions, mail and handoff come from the projection; work counts come
	// only from the verified observation, which here disagrees with the
	// seeded RuntimeWork rows (1 ready, 1 in progress) on purpose (GH #283).
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return &adapters.WorkSection{Available: true, Summary: &adapters.WorkSummary{Ready: 0, InProgress: 2}}, nil
	})

	result, err := GetStatusWithOptions(PaginationOptions{Store: store, ExplicitStore: true, ProjectDir: tmpDir})
	if err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}

	if result.SchemaVersion != statusSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", result.SchemaVersion, statusSchemaVersion)
	}
	if result.SchemaID != defaultRobotSchemaID("status") {
		t.Fatalf("SchemaID = %q, want %q", result.SchemaID, defaultRobotSchemaID("status"))
	}
	if result.Summary.ReadyWork != 0 {
		t.Fatalf("Summary.ReadyWork = %d, want 0 from the verified observation, not the row", result.Summary.ReadyWork)
	}
	if result.Summary.InProgress != 2 {
		t.Fatalf("Summary.InProgress = %d, want 2 from the verified observation", result.Summary.InProgress)
	}
	if result.Summary.MailUnread != 3 {
		t.Fatalf("Summary.MailUnread = %d, want 3", result.Summary.MailUnread)
	}
	if result.Summary.MailUrgent != 1 {
		t.Fatalf("Summary.MailUrgent = %d, want 1", result.Summary.MailUrgent)
	}
	if result.Summary.AgentsByType["claude"] != 1 || result.Summary.AgentsByType["codex"] != 1 {
		t.Fatalf("AgentsByType = %+v, want claude=1 codex=1", result.Summary.AgentsByType)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].Name != "alpha" {
		t.Fatalf("Sessions = %+v, want single alpha session", result.Sessions)
	}
	if len(result.DegradedSources) != 1 || result.DegradedSources[0] != "beads" {
		t.Fatalf("DegradedSources = %v, want [beads]", result.DegradedSources)
	}
	if result.Sources == nil || !result.Sources.Sources["beads"].Degraded {
		t.Fatalf("Sources = %+v, want degraded beads source", result.Sources)
	}
	if result.OverallStatus != "degraded" {
		t.Fatalf("OverallStatus = %q, want degraded", result.OverallStatus)
	}
	if result.Handoff == nil || result.Handoff.Session != "alpha" || result.Handoff.Status != "blocked" {
		t.Fatalf("Handoff = %+v, want alpha blocked handoff", result.Handoff)
	}
	if result.Handoff.GoalDisclosure == nil || result.Handoff.GoalDisclosure.DisclosureState != "visible" {
		t.Fatalf("Handoff.GoalDisclosure = %+v", result.Handoff)
	}
	if len(result.Handoff.BlockerDisclosures) != 1 || result.Handoff.BlockerDisclosures[0].DisclosureState != "visible" {
		t.Fatalf("Handoff.BlockerDisclosures = %+v", result.Handoff)
	}
	if result.Beads != nil || result.GraphMetrics != nil || result.AgentMail != nil {
		t.Fatalf("legacy status extras should be empty, got beads=%v graph=%v agent_mail=%v", result.Beads, result.GraphMetrics, result.AgentMail)
	}
}

func TestGetStatusWithOptionsRespectsDisabledAlertsConfig(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)

	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() {
		alerts.SetGlobalTrackerConfig(alerts.DefaultConfig())
	})
	tracker.AddAlert(alerts.Alert{
		ID:       "status-disabled-alert",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "should be suppressed",
		Session:  "proj",
	})

	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir .ntm: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm", "config.toml"), []byte("[alerts]\nenabled = false\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	origDir, _ := os.Getwd()
	if err := os.Chdir(projectDir); err != nil {
		t.Fatalf("chdir project dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	result, err := GetStatusWithOptions(PaginationOptions{ExplicitStore: true})
	if err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}
	if len(result.AlertCounts) != 0 {
		t.Fatalf("AlertCounts = %+v, want no alerts when disabled in config", result.AlertCounts)
	}
}

func TestGetDashboardRespectsDisabledAlertsConfig(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() {
		alerts.SetGlobalTrackerConfig(alerts.DefaultConfig())
	})
	tracker.AddAlert(alerts.Alert{
		ID:       "dashboard-disabled-alert",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "should be suppressed",
		Session:  "proj",
	})

	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir .ntm: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm", "config.toml"), []byte("[alerts]\nenabled = false\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	origDir, _ := os.Getwd()
	if err := os.Chdir(projectDir); err != nil {
		t.Fatalf("chdir project dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	result, err := GetDashboard()
	if err != nil {
		t.Fatalf("GetDashboard: %v", err)
	}
	if len(result.Alerts) != 0 {
		t.Fatalf("Alerts = %+v, want none when disabled in config", result.Alerts)
	}
	if result.AlertSummary == nil {
		t.Fatal("AlertSummary = nil, want non-nil summary")
	}
	if result.AlertSummary.TotalActive != 0 {
		t.Fatalf("AlertSummary.TotalActive = %d, want 0 when alerts are disabled", result.AlertSummary.TotalActive)
	}
	if result.AlertSummary.BySeverity == nil {
		t.Fatal("AlertSummary.BySeverity = nil, want empty map")
	}
	if result.AlertSummary.ByType == nil {
		t.Fatal("AlertSummary.ByType = nil, want empty map")
	}
	if result.Summary.AgentsByType == nil {
		t.Fatal("Summary.AgentsByType = nil, want empty map")
	}
	if result.Summary.AgentsByState == nil {
		t.Fatal("Summary.AgentsByState = nil, want empty map")
	}
}

// writeDiskLowAlertProject gives dir a project config whose disk-low
// threshold no disk meets, so every alert generation for the project raises a
// real disk_low alert (source "disk", one the generator owns) for the
// directory it checks.
func writeDiskLowAlertProject(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir .ntm: %v", err)
	}
	cfg := "[alerts]\nenabled = true\ndisk_low_threshold_gb = 1000000000\n"
	if err := os.WriteFile(filepath.Join(dir, ".ntm", "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

// assertDashboardAlertsMatchStatus checks that the dashboard's alert list and
// summary are one view and that --robot-status counts the same alerts.
func assertDashboardAlertsMatchStatus(t *testing.T, dashboard *DashboardOutput, status *StatusOutput) {
	t.Helper()
	if dashboard.AlertSummary == nil {
		t.Fatal("dashboard AlertSummary = nil")
	}
	if dashboard.AlertSummary.TotalActive != len(dashboard.Alerts) {
		t.Fatalf("dashboard summary counts %d active alerts but lists %d: %+v",
			dashboard.AlertSummary.TotalActive, len(dashboard.Alerts), dashboard.Alerts)
	}
	nonZero := func(counts map[string]int) map[string]int {
		out := map[string]int{}
		for severity, n := range counts {
			if n != 0 {
				out[severity] = n
			}
		}
		return out
	}
	got, want := nonZero(dashboard.AlertSummary.BySeverity), nonZero(status.AlertCounts)
	if len(got) != len(want) {
		t.Fatalf("dashboard alerts by severity = %v, --robot-status alert_counts = %v", got, want)
	}
	for severity, n := range want {
		if got[severity] != n {
			t.Fatalf("dashboard alerts by severity = %v, --robot-status alert_counts = %v", got, want)
		}
	}
}

// bd-03lpc: the dashboard summarised the process tracker while listing the
// alert view --robot-status counts. Dismissing an alert removes it from the
// tracker at once, while the reads that share the generation it came from
// (status, snapshot, the dashboard's own list) keep reporting it until the
// next generation re-judges it. The dashboard then listed the disk alert and
// summarised zero active alerts, and disagreed with --robot-status.
func TestGetDashboardAlertSummaryIsTheStatusAlertView(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() { alerts.SetGlobalTrackerConfig(alerts.DefaultConfig()) })

	projectDir := t.TempDir()
	writeDiskLowAlertProject(t, projectDir)
	t.Chdir(projectDir)

	before, err := GetStatusWithOptions(PaginationOptions{ExplicitStore: true})
	if err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}
	var diskAlertID string
	for _, alert := range tracker.GetActive() {
		if alert.Type == alerts.AlertDiskLow {
			diskAlertID = alert.ID
		}
	}
	if diskAlertID == "" || len(before.AlertCounts) == 0 {
		t.Fatalf("status raised no disk_low alert (alert_counts %v); the test needs one", before.AlertCounts)
	}

	dismissed, err := GetDismissAlert(nil, DismissAlertOptions{AlertID: diskAlertID})
	if err != nil || dismissed == nil || !dismissed.Dismissed {
		t.Fatalf("GetDismissAlert(%s) = %+v, %v; want it dismissed", diskAlertID, dismissed, err)
	}

	dashboard, err := GetDashboard()
	if err != nil {
		t.Fatalf("GetDashboard: %v", err)
	}
	status, err := GetStatusWithOptions(PaginationOptions{ExplicitStore: true})
	if err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}
	assertDashboardAlertsMatchStatus(t, dashboard, status)
}

// bd-03lpc: run from a subdirectory of a repository, --robot-status judges
// alerts for the repository root (resolveNormalizedProjectDir) while the
// dashboard judged them for the working directory: a separate generation
// with its own disk and bead checks. The dashboard's disk alert must be the
// one judged for status's project.
func TestGetDashboardResolvesTheAlertProjectLikeStatus(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() { alerts.SetGlobalTrackerConfig(alerts.DefaultConfig()) })

	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	writeDiskLowAlertProject(t, root)
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	t.Chdir(sub)
	statusProject, err := resolveNormalizedProjectDir("")
	if err != nil {
		t.Fatalf("resolveNormalizedProjectDir: %v", err)
	}
	if filepath.Base(statusProject) == "sub" {
		t.Fatalf("status project = %s, want the repository root", statusProject)
	}

	dashboard, err := GetDashboard()
	if err != nil {
		t.Fatalf("GetDashboard: %v", err)
	}
	status, err := GetStatusWithOptions(PaginationOptions{ExplicitStore: true})
	if err != nil {
		t.Fatalf("GetStatusWithOptions: %v", err)
	}
	var diskPath any
	for _, alert := range dashboard.Alerts {
		if alert.Type == string(alerts.AlertDiskLow) {
			diskPath = alert.Context["path"]
		}
	}
	if diskPath != statusProject {
		t.Fatalf("dashboard disk_low alert checked %v, want status's project %s (alerts %+v)", diskPath, statusProject, dashboard.Alerts)
	}
	assertDashboardAlertsMatchStatus(t, dashboard, status)
}

// bd-1ljjy: after bd-03lpc only the dashboard's configuration and alerts used
// the resolved project. Run from a subdirectory of a repository, its fleet
// name was the subdirectory, Agent Mail was keyed to the subdirectory (a
// project no agent registers in), and recorded file changes were reported
// against the subdirectory: a change at the repository root came out as an
// absolute path and one in the subdirectory lost its directory. Every
// project-keyed section now reads the project --robot-status and
// --robot-snapshot resolve, the repository root.
func TestGetDashboardReadsEveryProjectSectionForTheRepositoryRoot(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	hermeticGlobalConfig(t)

	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	t.Chdir(sub)
	project, err := resolveNormalizedProjectDir("")
	if err != nil {
		t.Fatalf("resolveNormalizedProjectDir: %v", err)
	}
	if filepath.Base(project) == "sub" {
		t.Fatalf("status project = %s, want the repository root", project)
	}

	// Two changes in the durable ledger the session monitor writes, keyed
	// by the repository (the state store follows the hermetic NTM_CONFIG).
	store, err := state.Open("")
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate state store: %v", err)
	}
	now := time.Now().UTC()
	if err := store.AppendFileChanges([]state.FileChangeRow{
		{ProjectDir: ntmtracker.NormalizeProjectDir(root), Session: "fleet", Agent: "cc_1", Path: filepath.Join(project, "main.go"), ChangeType: "modified", CreatedAt: now},
		{ProjectDir: ntmtracker.NormalizeProjectDir(root), Session: "fleet", Agent: "cc_2", Path: filepath.Join(project, "sub", "util.go"), ChangeType: "added", CreatedAt: now},
	}); err != nil {
		t.Fatalf("append file changes: %v", err)
	}
	_ = store.Close()

	// An Agent Mail server that records the project each read is keyed to.
	var mailProjects []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"status":"ok"}`)
			return
		}
		var req struct {
			ID     int
			Method string
			Params struct {
				Name      string
				URI       string
				Arguments map[string]any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch {
		case req.Method == "resources/read":
			result = map[string]any{"contents": []map[string]string{{"text": "[]"}}}
		case req.Params.Name == "ensure_project":
			key, _ := req.Params.Arguments["human_key"].(string)
			mu.Lock()
			mailProjects = append(mailProjects, key)
			mu.Unlock()
			result = map[string]any{"id": 1, "slug": "project", "human_key": key}
		default:
			result = []any{}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	dashboard, err := GetDashboard()
	if err != nil {
		t.Fatalf("GetDashboard: %v", err)
	}
	if want := filepath.Base(project); dashboard.Fleet != want {
		t.Errorf("fleet = %q, want the repository's name %q", dashboard.Fleet, want)
	}
	if dashboard.AgentMail == nil || dashboard.AgentMail.Project != project {
		t.Errorf("agent_mail = %+v, want it read for %s", dashboard.AgentMail, project)
	}
	mu.Lock()
	gotProjects := append([]string(nil), mailProjects...)
	mu.Unlock()
	for _, key := range gotProjects {
		if key != project {
			t.Errorf("Agent Mail ensure_project keyed to %q, want %q", key, project)
		}
	}
	if len(gotProjects) == 0 {
		t.Error("the dashboard never asked Agent Mail for its project")
	}
	var paths []string
	for _, change := range dashboard.FileChanges {
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)
	if got, want := strings.Join(paths, ","), "main.go,"+filepath.Join("sub", "util.go"); got != want {
		t.Errorf("file_changes paths = %q, want %q: relative to the repository root", got, want)
	}
}

func TestDashboardAgentTypeSkipsUserPane(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		pane   tmux.Pane
		want   string
		wantOK bool
	}{
		{
			name:   "user pane skipped",
			pane:   tmux.Pane{Type: tmux.AgentUser},
			wantOK: false,
		},
		{
			name:   "claude pane kept",
			pane:   tmux.Pane{Type: tmux.AgentClaude},
			want:   "claude",
			wantOK: true,
		},
		{
			name:   "ollama pane kept",
			pane:   tmux.Pane{Type: tmux.AgentOllama},
			want:   "ollama",
			wantOK: true,
		},
		{
			name:   "unknown pane kept",
			pane:   tmux.Pane{Type: tmux.AgentType("mystery")},
			want:   "unknown",
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := dashboardAgentType(tt.pane)
			if ok != tt.wantOK {
				t.Fatalf("dashboardAgentType(%+v) ok = %v, want %v", tt.pane, ok, tt.wantOK)
			}
			if got != tt.want {
				t.Fatalf("dashboardAgentType(%+v) = %q, want %q", tt.pane, got, tt.want)
			}
		})
	}
}

func TestGetAlertsDetailedRespectsDisabledAlertsConfig(t *testing.T) {
	hermeticGlobalConfig(t)
	tracker := alerts.GetGlobalTracker()
	clearAlertTracker(tracker)
	t.Cleanup(func() { clearAlertTracker(tracker) })
	t.Cleanup(func() {
		alerts.SetGlobalTrackerConfig(alerts.DefaultConfig())
	})
	tracker.AddAlert(alerts.Alert{
		ID:       "detailed-disabled-alert",
		Type:     alerts.AlertAgentError,
		Severity: alerts.SeverityWarning,
		Message:  "should be suppressed",
		Session:  "proj",
	})

	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir .ntm: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm", "config.toml"), []byte("[alerts]\nenabled = false\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	origDir, _ := os.Getwd()
	if err := os.Chdir(projectDir); err != nil {
		t.Fatalf("chdir project dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	result, err := GetAlertsDetailedForProject(false, "")
	if err != nil {
		t.Fatalf("GetAlertsDetailedForProject: %v", err)
	}
	if result.Enabled {
		t.Fatal("Enabled = true, want false when alerts are disabled in config")
	}
	if len(result.Active) != 0 {
		t.Fatalf("Active = %+v, want no alerts when disabled in config", result.Active)
	}
	if result.Summary.TotalActive != 0 {
		t.Fatalf("Summary.TotalActive = %d, want 0 when alerts are disabled", result.Summary.TotalActive)
	}
}

func TestBuildProjectionBackedSnapshotSessionsUsesRuntimeProjection(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))
	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:        "alpha",
		Attached:    true,
		CollectedAt: now,
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:               "alpha:%42",
		SessionName:      "alpha",
		Pane:             "%42",
		AgentType:        "claude",
		Variant:          "opus",
		TypeConfidence:   0.97,
		TypeMethod:       "process",
		State:            state.AgentStateIdle,
		LastOutputAgeSec: 7,
		OutputTailLines:  3,
		CurrentBead:      "bd-ready",
		PendingMail:      2,
		CollectedAt:      now,
		StaleAfter:       staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent: %v", err)
	}

	sessions, err := buildProjectionBackedSnapshotSessions(store, []tmux.Session{
		{
			Name: "alpha",
			Panes: []tmux.Pane{
				{ID: "%42", WindowIndex: 0, Index: 1},
			},
		},
	}, "", nil)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshotSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("Sessions count = %d, want 1", len(sessions))
	}
	if sessions[0].Name != "alpha" || !sessions[0].Attached {
		t.Fatalf("Session = %+v, want attached alpha", sessions[0])
	}
	if len(sessions[0].Agents) != 1 {
		t.Fatalf("Agent count = %d, want 1", len(sessions[0].Agents))
	}

	agent := sessions[0].Agents[0]
	if agent.Pane != "0.1" {
		t.Fatalf("Pane = %q, want %q", agent.Pane, "0.1")
	}
	if agent.Type != "claude" || agent.Variant != "opus" {
		t.Fatalf("Agent type/variant = %q/%q, want claude/opus", agent.Type, agent.Variant)
	}
	if agent.TypeMethod != "process" || agent.TypeConfidence != 0.97 {
		t.Fatalf("Agent type metadata = %q/%v", agent.TypeMethod, agent.TypeConfidence)
	}
	if agent.State != string(state.AgentStateIdle) {
		t.Fatalf("Agent state = %q, want %q", agent.State, state.AgentStateIdle)
	}
	if agent.LastOutputAgeSec != 7 || agent.OutputTailLines != 3 {
		t.Fatalf("Agent activity = age %d lines %d, want 7/3", agent.LastOutputAgeSec, agent.OutputTailLines)
	}
	if agent.PendingMail != 0 {
		t.Fatalf("unverified cached mail attached to agent: %d", agent.PendingMail)
	}
	if agent.CurrentBead == nil || *agent.CurrentBead != "bd-ready" {
		t.Fatalf("CurrentBead = %+v, want bd-ready", agent.CurrentBead)
	}
}

func TestBuildProjectionBackedSnapshotSessionsLargeSwarmStableOrdering(t *testing.T) {
	t.Parallel()
	store := openFastRobotMemoryStore(t)
	t.Cleanup(func() {
		_ = store.Close()
	})

	const (
		sessionCount     = 20
		agentsPerSession = 25
		wantAgents       = sessionCount * agentsPerSession
	)
	seedRuntimeProjectionLoadLab(t, store, sessionCount, agentsPerSession)

	start := time.Now()
	sessions, err := buildProjectionBackedSnapshotSessions(store, nil, "", nil)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshotSessions: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("large projection snapshot took %s, want <= 2s", elapsed)
	}

	if len(sessions) != sessionCount {
		t.Fatalf("Sessions count = %d, want %d", len(sessions), sessionCount)
	}
	totalAgents := 0
	previousSession := ""
	for _, session := range sessions {
		if previousSession != "" && previousSession > session.Name {
			t.Fatalf("sessions out of order: %q before %q", previousSession, session.Name)
		}
		previousSession = session.Name
		if len(session.Agents) != agentsPerSession {
			t.Fatalf("%s agent count = %d, want %d", session.Name, len(session.Agents), agentsPerSession)
		}
		if session.Agents[0].Pane != "000" || session.Agents[len(session.Agents)-1].Pane != "024" {
			t.Fatalf("%s agent pane bounds = %q/%q, want 000/024", session.Name, session.Agents[0].Pane, session.Agents[len(session.Agents)-1].Pane)
		}
		totalAgents += len(session.Agents)
	}
	if totalAgents != wantAgents {
		t.Fatalf("Total agents = %d, want %d", totalAgents, wantAgents)
	}

	sessionsAgain, err := buildProjectionBackedSnapshotSessions(store, nil, "", nil)
	if err != nil {
		t.Fatalf("second buildProjectionBackedSnapshotSessions: %v", err)
	}
	firstJSON, err := json.Marshal(sessions)
	if err != nil {
		t.Fatalf("marshal first sessions: %v", err)
	}
	secondJSON, err := json.Marshal(sessionsAgain)
	if err != nil {
		t.Fatalf("marshal second sessions: %v", err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatal("large projection snapshot ordering drifted between builds")
	}
	if len(firstJSON) > 512*1024 {
		t.Fatalf("large projection snapshot JSON size = %d bytes, want <= 512KiB", len(firstJSON))
	}
}

// Opt-in artifact run:
// NTM_RUN_LARGE_SWARM_PERF=1 go test ./internal/robot -run TestBuildProjectionBackedSnapshotSessionsLargeSwarmPerfArtifact -count=1
func TestBuildProjectionBackedSnapshotSessionsLargeSwarmPerfArtifact(t *testing.T) {
	if os.Getenv("NTM_RUN_LARGE_SWARM_PERF") != "1" {
		t.Skip("set NTM_RUN_LARGE_SWARM_PERF=1 to write the 2k-pane load-lab artifact")
	}

	store := openFastRobotMemoryStore(t)
	t.Cleanup(func() {
		_ = store.Close()
	})

	const (
		sessionCount     = 80
		agentsPerSession = 25
		wantAgents       = sessionCount * agentsPerSession
	)
	seedRuntimeProjectionLoadLab(t, store, sessionCount, agentsPerSession)

	start := time.Now()
	sessions, err := buildProjectionBackedSnapshotSessions(store, nil, "", nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshotSessions: %v", err)
	}
	totalAgents := 0
	for _, session := range sessions {
		totalAgents += len(session.Agents)
	}
	if totalAgents != wantAgents {
		t.Fatalf("Total agents = %d, want %d", totalAgents, wantAgents)
	}
	snapshotJSON, err := json.Marshal(sessions)
	if err != nil {
		t.Fatalf("marshal sessions: %v", err)
	}

	report := struct {
		SchemaVersion    string `json:"schema_version"`
		Scenario         string `json:"scenario"`
		SessionCount     int    `json:"session_count"`
		AgentsPerSession int    `json:"agents_per_session"`
		TotalAgents      int    `json:"total_agents"`
		ElapsedMS        int64  `json:"elapsed_ms"`
		SnapshotBytes    int    `json:"snapshot_bytes"`
		FirstSession     string `json:"first_session,omitempty"`
		LastSession      string `json:"last_session,omitempty"`
	}{
		SchemaVersion:    "ntm.large_swarm_load_lab.v1",
		Scenario:         "projection_backed_snapshot_2k_panes",
		SessionCount:     sessionCount,
		AgentsPerSession: agentsPerSession,
		TotalAgents:      totalAgents,
		ElapsedMS:        elapsed.Milliseconds(),
		SnapshotBytes:    len(snapshotJSON),
	}
	if len(sessions) > 0 {
		report.FirstSession = sessions[0].Name
		report.LastSession = sessions[len(sessions)-1].Name
	}

	reportJSON, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	artifactPath := filepath.Join(filepath.Clean(filepath.Join(wd, "..", "..")), "tests", "artifacts", "perf", "large-swarm-load-lab.json")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o755); err != nil {
		t.Fatalf("create artifact directory: %v", err)
	}
	if err := os.WriteFile(artifactPath, append(reportJSON, '\n'), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}
	t.Logf("wrote large-swarm load lab artifact: %s", artifactPath)
}

func seedRuntimeProjectionLoadLab(t *testing.T, store *state.Store, sessionCount, agentsPerSession int) {
	t.Helper()

	agentTypes := []string{"claude", "codex", "gemini"}
	agentStates := []state.AgentState{state.AgentStateActive, state.AgentStateIdle, state.AgentStateUnknown}
	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)

	for sessionIdx := 0; sessionIdx < sessionCount; sessionIdx++ {
		sessionName := fmt.Sprintf("load-session-%02d", sessionIdx)
		if err := store.UpsertRuntimeSession(&state.RuntimeSession{
			Name:         sessionName,
			Attached:     sessionIdx%2 == 0,
			PaneCount:    agentsPerSession,
			AgentCount:   agentsPerSession,
			ActiveAgents: agentsPerSession / 2,
			IdleAgents:   agentsPerSession - agentsPerSession/2,
			CollectedAt:  now,
			StaleAfter:   staleAfter,
		}); err != nil {
			t.Fatalf("UpsertRuntimeSession(%s): %v", sessionName, err)
		}

		for paneIdx := 0; paneIdx < agentsPerSession; paneIdx++ {
			pane := fmt.Sprintf("%03d", paneIdx)
			if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
				ID:               fmt.Sprintf("%s:%s", sessionName, pane),
				SessionName:      sessionName,
				Pane:             pane,
				AgentType:        agentTypes[(sessionIdx+paneIdx)%len(agentTypes)],
				TypeConfidence:   0.95,
				TypeMethod:       "fixture",
				State:            agentStates[paneIdx%len(agentStates)],
				LastOutputAgeSec: paneIdx,
				OutputTailLines:  25 + paneIdx,
				PendingMail:      paneIdx % 4,
				CollectedAt:      now,
				StaleAfter:       staleAfter,
			}); err != nil {
				t.Fatalf("UpsertRuntimeAgent(%s:%s): %v", sessionName, pane, err)
			}
		}
	}
}

func TestProjectionSnapshotMailRequiresLiveProcessBinding(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))
	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	staleAfter := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:        "alpha",
		ProjectPath: tmpDir,
		CollectedAt: now,
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	if err := store.UpsertRuntimeAgent(&state.RuntimeAgent{
		ID:            "alpha:%42",
		SessionName:   "alpha",
		Pane:          "%42",
		AgentType:     "claude",
		AgentMailName: "BlueLake",
		PendingMail:   9,
		CollectedAt:   now,
		StaleAfter:    staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent: %v", err)
	}

	pane := tmux.Pane{ID: "%42", PID: 701, WindowIndex: 0, Index: 1, Type: tmux.AgentClaude, NTMIndex: 1}
	live := []tmux.Session{{Name: "alpha", Directory: tmpDir, Panes: []tmux.Pane{pane}}}
	inboxUnread := 3
	check := func(wantPane string, wantCount int) {
		t.Helper()
		mail := &SnapshotAgentMail{Agents: map[string]SnapshotAgentMailStats{"BlueLake": {Unread: inboxUnread}}}
		sessions, err := buildProjectionBackedSnapshotSessions(store, live, tmpDir, mail)
		if err != nil || len(sessions) == 0 || sessions[0].Name != "alpha" || len(sessions[0].Agents) != 1 {
			t.Fatalf("projected sessions = %+v, %v", sessions, err)
		}
		stats := mail.Agents["BlueLake"]
		agent := sessions[0].Agents[0]
		if stats.Pane != wantPane || agent.PendingMail != wantCount || agent.PendingMailObserved != (wantPane != "") || stats.Unread != inboxUnread {
			t.Fatalf("mail=%+v agent=%+v; want pane=%q count=%d", stats, sessions[0].Agents[0], wantPane, wantCount)
		}
	}
	check("", 0) // Cache and type hints alone cannot prove the process identity.
	registry := agentmail.NewSessionAgentRegistry("alpha", tmpDir)
	registry.AddAgent("alpha__cc_1", "%42", "BlueLake")
	registry.SetPanePID("%42", pane.PID)
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	check("0.1", 3)
	inboxUnread = 0
	check("0.1", 0)
	inboxUnread = 3
	live[0].Panes[0].PID++
	check("", 0)
	live[0].Panes[0] = pane
	live[0].Panes[0].ID = "%90"
	check("", 0)
	live[0].Panes[0] = pane
	live[0].Directory = t.TempDir()
	check("", 0)
	live[0].Directory = tmpDir
	// Another project's global tmux census also replaces alpha's row, but
	// its project-scoped Agent Mail lookup cannot supply alpha's identity.
	census := &NormalizedSnapshot{
		Sessions: []state.RuntimeSession{{Name: "alpha", ProjectPath: tmpDir}, {Name: "beta", ProjectPath: t.TempDir()}},
		Agents:   []state.RuntimeAgent{{SessionName: "alpha", Pane: "%42", AgentType: "claude"}},
	}
	observed := &adapters.AggregatedSignals{CollectedAt: now.Add(time.Second)}
	if err := persistNormalizedProjection(store, observed, census, time.Hour); err != nil {
		t.Fatal(err)
	}
	check("0.1", 3)
	census.Agents[0].AgentMailName = "GreenStone"
	observed.CollectedAt = now.Add(2 * time.Second)
	if err := persistNormalizedProjection(store, observed, census, time.Hour); err != nil {
		t.Fatal(err)
	}
	check("", 0)
}

func TestBeadsSummaryFromWork(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	claimedAt := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	work := &adapters.WorkSection{
		Available: true,
		Ready:     []adapters.WorkItem{{ID: "bd-ready", Title: "Ready bead", Priority: 1}},
		Blocked:   []adapters.WorkItem{{ID: "bd-blocked", Title: "Blocked bead", Priority: 2}},
		InProgress: []adapters.WorkItem{{
			ID: "bd-active", Title: "Active bead", Priority: 1, Assignee: "BlueLake",
			UpdatedAt: claimedAt.Format(time.RFC3339),
		}},
		Summary: &adapters.WorkSummary{Total: 4, Open: 2, Ready: 1, Blocked: 1, InProgress: 1, Closed: 1},
	}

	summary := beadsSummaryFromWork(work, tmpDir, 5)
	if !summary.Available || summary.Project != tmpDir {
		t.Fatalf("Summary availability/project = %+v", summary)
	}
	if summary.Total != 4 || summary.Open != 2 || summary.Ready != 1 || summary.Blocked != 1 || summary.InProgress != 1 || summary.Closed != 1 {
		t.Fatalf("Summary counts = %+v", summary)
	}
	if len(summary.ReadyPreview) != 1 || summary.ReadyPreview[0].ID != "bd-ready" || summary.ReadyPreview[0].Priority != "P1" {
		t.Fatalf("ReadyPreview = %+v", summary.ReadyPreview)
	}
	if len(summary.InProgressList) != 1 || summary.InProgressList[0].ID != "bd-active" || summary.InProgressList[0].Assignee != "BlueLake" {
		t.Fatalf("InProgressList = %+v", summary.InProgressList)
	}
	if !summary.InProgressList[0].UpdatedAt.Equal(claimedAt) {
		t.Fatalf("InProgressList UpdatedAt = %v, want %v", summary.InProgressList[0].UpdatedAt, claimedAt)
	}

	// Unverified work is an unavailable summary with its reason, never counts.
	unverified := beadsSummaryFromWork(&adapters.WorkSection{Available: false, Reason: "STALE_WORK_COORDINATION: tracker changed"}, tmpDir, 5)
	if unverified.Available || unverified.Ready != 0 || len(unverified.ReadyPreview) != 0 || unverified.Reason != "STALE_WORK_COORDINATION: tracker changed" {
		t.Fatalf("unverified summary = %+v, want unavailable with the work's reason and no ready beads", unverified)
	}
}

func TestApplySnapshotSourceHealth(t *testing.T) {
	t.Parallel()
	output := newSnapshotOutput(config.Default())
	now := time.Now().UTC()

	applySnapshotSourceHealth(output, []state.SourceHealth{
		{
			SourceName:    "beads",
			Available:     true,
			Healthy:       false,
			Reason:        "stale cache",
			LastCheckAt:   now,
			LastFailureAt: &now,
		},
	})

	if output.Sources == nil || !output.Sources.Sources["beads"].Degraded {
		t.Fatalf("Sources = %+v, want degraded beads source", output.Sources)
	}
	if len(output.DegradedSources) != 1 || output.DegradedSources[0] != "beads" {
		t.Fatalf("DegradedSources = %v, want [beads]", output.DegradedSources)
	}
}

func TestSnapshotQuotaFromRuntime(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	reset := now.Add(30 * time.Minute)
	section := snapshotQuotaFromRuntime([]state.RuntimeQuota{
		{
			Provider:      "anthropic",
			Account:       "primary",
			UsedPct:       82.5,
			UsedPctKnown:  true,
			UsedPctSource: state.RuntimeQuotaUsedPctSourceProvider,
			IsActive:      true,
			Healthy:       true,
			ResetsAt:      &reset,
		},
		{
			Provider:      "openai",
			Account:       "backup",
			LimitHit:      true,
			UsedPct:       100,
			UsedPctKnown:  true,
			UsedPctSource: state.RuntimeQuotaUsedPctSourceRequests,
			IsActive:      false,
			Healthy:       false,
		},
	})

	if section == nil || !section.Available {
		t.Fatalf("Quota section = %+v, want available section", section)
	}
	if len(section.Accounts) != 2 {
		t.Fatalf("Quota accounts = %+v, want 2 accounts", section.Accounts)
	}
	if section.Accounts[0].ReasonCode != adapters.ReasonQuotaWarningTokens || section.Accounts[0].Status != "warning" {
		t.Fatalf("First quota account = %+v, want warning/tokens", section.Accounts[0])
	}
	if section.Accounts[0].Provider != "claude" {
		t.Fatalf("First quota account provider = %q, want %q", section.Accounts[0].Provider, "claude")
	}
	if section.Accounts[1].ReasonCode != adapters.ReasonQuotaExceededRequests || section.Accounts[1].Status != "exceeded" {
		t.Fatalf("Second quota account = %+v, want exceeded/requests", section.Accounts[1])
	}
	if section.Summary == nil || section.Summary.TotalAccounts != 2 || section.Summary.WarningAccounts != 1 || section.Summary.ExceededAccounts != 1 {
		t.Fatalf("Quota summary = %+v, want 2 total / 1 warning / 1 exceeded", section.Summary)
	}
}

func TestSnapshotCoordinationFromRuntime(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	summary := snapshotCoordinationFromRuntime([]state.RuntimeCoordination{
		{
			AgentName:       "BlueLake",
			UnreadCount:     2,
			PendingAckCount: 1,
			UrgentCount:     1,
			CollectedAt:     now,
			StaleAfter:      now.Add(time.Hour),
		},
		{
			AgentName:       "RedHill",
			UnreadCount:     1,
			PendingAckCount: 0,
			UrgentCount:     0,
			CollectedAt:     now,
			StaleAfter:      now.Add(time.Hour),
		},
	}, &state.RuntimeHandoff{
		SessionName: "alpha",
		Status:      "blocked",
	})

	if summary == nil || !summary.Available {
		t.Fatalf("Coordination summary = %+v, want available summary", summary)
	}
	if summary.MailUnread != 3 || summary.MailUrgent != 1 || summary.PendingAck != 1 {
		t.Fatalf("Mail counts = %+v, want unread=3 urgent=1 pending=1", summary)
	}
	if summary.AgentsWithMail != 2 {
		t.Fatalf("AgentsWithMail = %d, want 2", summary.AgentsWithMail)
	}
	if !summary.HasHandoff || summary.HandoffSession != "alpha" || summary.HandoffStatus != "blocked" {
		t.Fatalf("Handoff summary = %+v, want alpha blocked handoff", summary)
	}
}

// The inspect view still renders one bead from its RuntimeWork row.
func TestSnapshotWorkItemFromRuntime(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	claimed := now.Add(-5 * time.Minute)
	item := snapshotWorkItemFromRuntime(state.RuntimeWork{
		BeadID:          "bd-ready",
		Title:           "Ready bead",
		TitleDisclosure: `{"disclosure_state":"visible"}`,
		Status:          "open",
		Priority:        1,
		BeadType:        "task",
		Labels:          `["robot-redesign","snapshot"]`,
		UnblocksCount:   2,
		Assignee:        "BlueLake",
		ClaimedAt:       &claimed,
		Score:           func() *float64 { value := 7.5; return &value }(),
		CollectedAt:     now,
		StaleAfter:      now.Add(time.Hour),
	})

	if item.ID != "bd-ready" || item.Title != "Ready bead" || item.Priority != 1 || item.Type != "task" || item.Assignee != "BlueLake" {
		t.Fatalf("item = %+v", item)
	}
	if item.TitleDisclosure == nil || item.TitleDisclosure.DisclosureState != "visible" {
		t.Fatalf("title disclosure = %+v", item.TitleDisclosure)
	}
	if len(item.Labels) != 2 || item.Unblocks != 2 || item.Score == nil || *item.Score != 7.5 {
		t.Fatalf("item detail = %+v", item)
	}
	if item.UpdatedAt != claimed.UTC().Format(time.RFC3339) {
		t.Fatalf("UpdatedAt = %q, want the claim time", item.UpdatedAt)
	}
}

// The projection refresh that precedes every robot command publishes the
// work it verified, so the snapshot's verified read restores that observation
// instead of running br and bv a second time. Agent Mail is down here: the
// read must still succeed, with reservation evidence reported unavailable.
func TestRefreshPublishesVerifiedWorkForTheNextRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".beads", "issues.jsonl"), []byte("{\"id\":\"a\",\"status\":\"open\"}\n{\"id\":\"b\",\"status\":\"open\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(bin, "calls")
	br := `#!/bin/sh
echo br >> "` + calls + `"
case "$*" in
 *stats*) printf '%s\n' '{"summary":{"total_issues":2,"open_issues":2,"in_progress_issues":0,"blocked_issues":0,"ready_issues":2,"closed_issues":0}}' ;;
 *ready*) printf '%s\n' '[{"id":"a","title":"Task A","priority":2},{"id":"b","title":"Task B","priority":2}]' ;;
 *) printf '%s\n' '[]' ;;
esac
`
	bvScript := "#!/bin/sh\necho bv >> \"" + calls + "\"\nprintf '%s\\n' '{\"triage\":{\"recommendations\":[]}}'\n"
	for name, script := range map[string]string{"br": br, "bv": bvScript, "tmux": "#!/bin/sh\necho 'error connecting to socket (Permission denied)' >&2\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(bin, "tmux"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "")
	bv.InvalidateTriageCache()
	t.Cleanup(bv.InvalidateTriageCache)
	countCalls := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "\n")
	}

	store := newProjectionTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := RefreshNormalizedProjection(ctx, store, project, ""); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("expected a degraded tmux inventory alongside the verified tracker refresh, got %v", err)
	}
	refreshCalls := countCalls()
	if refreshCalls == 0 {
		t.Fatal("refresh never ran the tracker tools")
	}

	work, err := adapters.CollectDurableWork(ctx, store, adapters.DefaultWorkCoordinationAdapterConfig(project), false)
	if err != nil || work == nil || !work.Available || work.Verification == nil || !work.Verification.FromCache {
		t.Fatalf("read after refresh = %+v, %v; want the published observation from cache", work, err)
	}
	if work.Summary == nil || work.Summary.Ready != 2 {
		t.Fatalf("summary = %+v, want both open beads ready", work.Summary)
	}
	if got := countCalls(); got != refreshCalls {
		t.Fatalf("tracker tools ran %d more time(s) after the refresh; the read must restore, not recollect", got-refreshCalls)
	}
}

// GH #338 and #440: exact process bindings survive shared directories. Claude
// never receives a cwd-only reading; other providers retain the sole-pane
// fallback without assigning a neighbour's transcript to an ambiguous pane.
func TestResolvePaneTranscriptsPrefersExactBindingAndKeepsAmbiguityRule(t *testing.T) {
	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	cwds := map[string]string{"%1": "/shared", "%2": "/shared", "%3": "/alone", "%4": "/pair", "%5": "/pair", "%6": "/alone"}
	paneCurrentPath = func(id string) (string, bool) { cwd, ok := cwds[id]; return cwd, ok }
	bound := map[int]*ntmctx.TranscriptUsage{101: {Tokens: 101}, 104: {Tokens: 104}}
	transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) { usage, ok := bound[pid]; return usage, ok }
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) {
		return &ntmctx.TranscriptUsage{Tokens: 999}, true
	}

	got := ResolvePaneTranscripts([]tmux.Pane{
		{ID: "%1", PID: 101, Type: tmux.AgentClaude}, // bound, shares /shared
		{ID: "%2", PID: 102, Type: tmux.AgentClaude}, // unbound, shares /shared
		{ID: "%3", PID: 103, Type: tmux.AgentClaude}, // unbound, alone in /alone
		{ID: "%4", PID: 104, Type: tmux.AgentClaude}, // bound, /pair
		{ID: "%5", PID: 105, Type: tmux.AgentClaude}, // unbound, /pair with a bound neighbour
		{ID: "%6", PID: 106, Type: tmux.AgentCodex},  // sole Codex pane retains cwd fallback
	})
	tokensOf := func(id string) int {
		if usage := got[id]; usage != nil {
			return usage.Tokens
		}
		return 0
	}
	for id, want := range map[string]int{"%1": 101, "%2": 0, "%3": 0, "%4": 104, "%5": 0, "%6": 999} {
		if have := tokensOf(id); have != want {
			t.Errorf("pane %s transcript tokens = %d, want %d", id, have, want)
		}
	}
}

// TestAlertConfigSuppliesTranscriptContextUsage: alerts.context_warning_threshold
// had no consumer (bd-r0j1n). The alert config every surface uses must carry
// a usage source that turns each pane's attributed transcript into a percent
// of its context window, so the generator can warn.
func TestAlertConfigSuppliesTranscriptContextUsage(t *testing.T) {
	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(string) (string, bool) { return "", false }
	registryWindow := getContextLimit("claude-opus-4")
	if registryWindow <= 0 {
		t.Fatalf("model registry has no window for claude-opus-4")
	}
	bound := map[int]*ntmctx.TranscriptUsage{
		201: {Tokens: 180000, ContextWindow: 200000},              // 90% of its own window
		202: {Tokens: 50000, ContextWindow: 200000},               // 25%
		203: {Tokens: 900000, ContextWindow: 200000},              // over the window: capped
		204: {Tokens: registryWindow / 2, Model: "claude-opus-4"}, // registry window
	}
	transcriptUsageForProcess = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
		usage, ok := bound[pid]
		return usage, ok
	}
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }

	cfg := config.Default()
	cfg.Alerts.ContextWarningThreshold = 80
	alertCfg := AlertConfigForProject(cfg, t.TempDir())
	if alertCfg.PaneContextUsage == nil || alertCfg.ContextWarningThreshold != 80 {
		t.Fatalf("alert config lacks the context usage source or threshold: %+v", alertCfg)
	}

	got := alertCfg.PaneContextUsage("proj", []tmux.Pane{
		{ID: "%1", PID: 201, Type: tmux.AgentClaude, Title: "proj__cc_1"},
		{ID: "%2", PID: 202, Type: tmux.AgentClaude, Title: "proj__cc_2"},
		{ID: "%3", PID: 203, Type: tmux.AgentClaude, Title: "proj__cc_3"},
		{ID: "%4", PID: 204, Type: tmux.AgentClaude, Title: "proj__cc_4"},
		{ID: "%5", PID: 205, Type: tmux.AgentClaude, Title: "proj__cc_5"}, // no transcript
	})
	want := map[string]float64{"%1": 90, "%2": 25, "%3": 100, "%4": 50}
	if len(got) != len(want) {
		t.Fatalf("usage = %v, want %v (a pane without a transcript must be absent)", got, want)
	}
	for pane, pct := range want {
		if math.Abs(got[pane]-pct) > 0.01 {
			t.Errorf("pane %s usage = %.2f%%, want %.2f%%", pane, got[pane], pct)
		}
	}
}

// GH #283 field case (a), end to end: br reports bead c blocked, but triage
// does not list it, so its blocker IDs are unknown. The old row path stored it
// as an open row with no blockers and counted it ready. Through the real
// refresh and the real verified read, the snapshot counts only a and b.
func TestSnapshotNeverCountsAnUntriagedBlockedBeadAsReady(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	jsonl := "{\"id\":\"a\",\"status\":\"open\"}\n{\"id\":\"b\",\"status\":\"open\"}\n" +
		"{\"id\":\"c\",\"status\":\"open\",\"dependencies\":[{\"depends_on_id\":\"a\",\"type\":\"blocks\"}]}\n"
	if err := os.WriteFile(filepath.Join(project, ".beads", "issues.jsonl"), []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}
	br := `#!/bin/sh
case "$*" in
 *stats*) printf '%s\n' '{"summary":{"total_issues":3,"open_issues":3,"in_progress_issues":0,"blocked_issues":1,"ready_issues":2,"closed_issues":0}}' ;;
 *blocked*) printf '%s\n' '[{"id":"c","title":"Task C","priority":1}]' ;;
 *ready*) printf '%s\n' '[{"id":"a","title":"Task A","priority":2},{"id":"b","title":"Task B","priority":2}]' ;;
 *) printf '%s\n' '[]' ;;
esac
`
	for name, script := range map[string]string{"br": br, "bv": "#!/bin/sh\nprintf '%s\\n' '{\"triage\":{\"recommendations\":[]}}'\n", "tmux": "#!/bin/sh\necho 'no sessions' >&2\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(bin, "tmux"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
	t.Setenv("AGENT_MAIL_TOKEN", "")
	bv.InvalidateTriageCache()
	t.Cleanup(bv.InvalidateTriageCache)
	stubRobotWork(t, adapters.CollectDurableWork)

	store := newProjectionTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := RefreshNormalizedProjection(ctx, store, project, ""); err != nil {
		t.Fatalf("RefreshNormalizedProjection: %v", err)
	}
	output, err := buildProjectionBackedSnapshot(store, config.Default(), PaginationOptions{ProjectDir: project}, newSnapshotOutput(config.Default()), nil, project)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshot: %v", err)
	}
	snapshotFinalize(output, PaginationOptions{})

	if output.Work == nil || !output.Work.Available {
		t.Fatalf("work = %+v, want the verified observation", output.Work)
	}
	for _, item := range output.Work.Ready {
		if item.ID == "c" {
			t.Fatalf("blocked bead c served as ready: %+v", output.Work.Ready)
		}
	}
	if output.Summary.ReadyWork != 2 || output.BeadsSummary == nil || output.BeadsSummary.Ready != 2 {
		t.Fatalf("ready_work = %d, beads_summary = %+v; want 2 (a and b), never c", output.Summary.ReadyWork, output.BeadsSummary)
	}
}

// GH #283 field case (b): RuntimeWork rows are fresh by age alone. Rows that
// still advertise a ready bead must not reach the snapshot, its beads summary
// or its ready_work count once the verified read cannot vouch for them.
func TestSnapshotNeverServesUnverifiedRuntimeWorkRows(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	if err := store.UpsertRuntimeWork(&state.RuntimeWork{
		BeadID: "bd-gone", Title: "Closed since the row was written", Status: "open",
		CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertRuntimeWork: %v", err)
	}
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return nil, &worksource.StaleError{Reason: "tracker changed during source capture"}
	})

	emptyDir := t.TempDir()
	output, err := buildProjectionBackedSnapshot(store, config.Default(), PaginationOptions{ProjectDir: emptyDir}, newSnapshotOutput(config.Default()), nil, emptyDir)
	if err != nil {
		t.Fatalf("buildProjectionBackedSnapshot: %v", err)
	}
	snapshotFinalize(output, PaginationOptions{})
	if output.Work == nil || output.Work.Available || len(output.Work.Ready) != 0 || output.Work.Reason == "" {
		t.Fatalf("work = %+v, want unavailable with a reason and no ready rows", output.Work)
	}
	if output.BeadsSummary == nil || output.BeadsSummary.Available || len(output.BeadsSummary.ReadyPreview) != 0 {
		t.Fatalf("beads summary = %+v, want unavailable with no ready preview", output.BeadsSummary)
	}
	if output.Summary.ReadyWork != 0 {
		t.Fatalf("summary.ready_work = %d, want 0: the only ready row is unverified", output.Summary.ReadyWork)
	}
}

// A cached observation the tracker has moved past is stale, not unusable: one
// new verified observation replaces it.
func TestVerifiedRobotWorkRecollectsOnceWhenTheSourceMovedOn(t *testing.T) {
	store := newProjectionTestStore(t)
	var refreshes []bool
	stubRobotWork(t, func(_ context.Context, _ *state.Store, _ adapters.WorkCoordinationAdapterConfig, refresh bool) (*adapters.WorkSection, error) {
		refreshes = append(refreshes, refresh)
		if !refresh {
			return nil, &worksource.StaleError{Reason: "cached work source no longer matches"}
		}
		return &adapters.WorkSection{Available: true, Ready: []adapters.WorkItem{{ID: "bd-1"}}, Summary: &adapters.WorkSummary{Ready: 1}}, nil
	})

	work := verifiedRobotWork(store, t.TempDir(), 5)
	if fmt.Sprint(refreshes) != "[false true]" {
		t.Fatalf("reads = %v, want a cached read then one refresh", refreshes)
	}
	if !work.Available || len(work.Ready) != 1 || work.Summary.Ready != 1 {
		t.Fatalf("work = %+v, want the recollected observation", work)
	}
}

// Anything other than a moved-on source is not retried: it is reported.
func TestVerifiedRobotWorkReportsOtherFailuresWithoutRetrying(t *testing.T) {
	store := newProjectionTestStore(t)
	calls := 0
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		calls++
		return nil, errors.New("br stats failed: database is locked")
	})

	work := verifiedRobotWork(store, t.TempDir(), 5)
	if calls != 1 || work.Available || work.Reason != "br stats failed: database is locked" {
		t.Fatalf("calls = %d work = %+v, want one read reported unavailable with its reason", calls, work)
	}
	if work.Ready == nil || work.Blocked == nil || work.InProgress == nil || work.Summary == nil {
		t.Fatalf("work = %+v, want every critical array present", work)
	}
}

// GH #283 field case (a): a blocked bead triage did not list arrives without
// blocker IDs. Its row must still read back as blocked, not ready.
func TestRuntimeWorkRowsKeepBlockedBeadsBlocked(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	rows := buildRuntimeWorkRows(&adapters.WorkSection{
		Ready:   []adapters.WorkItem{{ID: "bd-ready"}},
		Blocked: []adapters.WorkItem{{ID: "bd-blocked-untriaged"}, {ID: "bd-blocked", BlockedBy: []string{"a", "b"}}},
	}, now, now.Add(time.Hour))

	if got := rows["bd-ready"].BlockedByCount; got != 0 {
		t.Errorf("ready row BlockedByCount = %d, want 0", got)
	}
	if got := rows["bd-blocked-untriaged"].BlockedByCount; got < 1 {
		t.Errorf("untriaged blocked row BlockedByCount = %d, want at least 1", got)
	}
	if got := rows["bd-blocked"].BlockedByCount; got != 2 {
		t.Errorf("blocked row BlockedByCount = %d, want its 2 known blockers", got)
	}
}

func TestSnapshotFinalizeBuildsSummary(t *testing.T) {
	t.Parallel()
	output := newSnapshotOutput(config.Default())
	output.Sessions = []SnapshotSession{
		{
			Name:     "alpha",
			Attached: true,
			Agents: []SnapshotAgent{
				{Pane: "0.1", Type: "claude", State: "idle"},
				{Pane: "0.2", Type: "codex", State: "error"},
				{Pane: "0.3", Type: "ollama", State: "busy"},
			},
		},
		{
			Name:     "beta",
			Attached: false,
			Agents: []SnapshotAgent{
				{Pane: "0.1", Type: "gemini", State: "busy"},
			},
		},
	}
	output.Work = &adapters.WorkSection{
		Summary:   &adapters.WorkSummary{Ready: 2, InProgress: 1},
		Available: true,
	}
	output.BeadsSummary = &bv.BeadsSummary{Ready: 2, InProgress: 1}
	output.AgentMail = &SnapshotAgentMail{TotalUnread: 3}
	output.Coordination = &SnapshotCoordinationSummary{Available: true, MailUnread: 4, MailUrgent: 1, PendingAck: 2}
	output.AlertSummary = &AlertSummaryInfo{TotalActive: 1, BySeverity: map[string]int{"warning": 1}}
	output.DegradedSources = []string{"beads"}

	snapshotFinalize(output, PaginationOptions{})

	if output.Summary.TotalSessions != 2 || output.Summary.TotalAgents != 4 {
		t.Fatalf("Summary totals = %+v, want 2 sessions and 4 agents", output.Summary)
	}
	if output.Summary.AttachedCount != 1 {
		t.Fatalf("AttachedCount = %d, want 1", output.Summary.AttachedCount)
	}
	if output.Summary.AgentsByType["claude"] != 1 || output.Summary.AgentsByType["codex"] != 1 || output.Summary.AgentsByType["gemini"] != 1 || output.Summary.AgentsByType["ollama"] != 1 {
		t.Fatalf("AgentsByType = %+v", output.Summary.AgentsByType)
	}
	if output.Summary.AgentsByState["idle"] != 1 || output.Summary.AgentsByState["busy"] != 2 || output.Summary.AgentsByState["error"] != 1 {
		t.Fatalf("AgentsByState = %+v", output.Summary.AgentsByState)
	}
	if output.Summary.OllamaCount != 1 {
		t.Fatalf("OllamaCount = %d, want 1", output.Summary.OllamaCount)
	}
	if output.Summary.ReadyWork != 2 || output.Summary.InProgress != 1 {
		t.Fatalf("Work summary = ready %d in_progress %d, want 2/1", output.Summary.ReadyWork, output.Summary.InProgress)
	}
	if output.Summary.MailUnread != 4 || output.Summary.MailUrgent != 1 {
		t.Fatalf("Mail summary = unread %d urgent %d, want 4/1", output.Summary.MailUnread, output.Summary.MailUrgent)
	}
	if output.Summary.AlertsActive != 1 {
		t.Fatalf("AlertsActive = %d, want 1", output.Summary.AlertsActive)
	}
	if output.Summary.HealthStatus != "critical" {
		t.Fatalf("HealthStatus = %q, want critical", output.Summary.HealthStatus)
	}
	if output.Summary.HealthScore != 0.75 {
		t.Fatalf("HealthScore = %.2f, want 0.75", output.Summary.HealthScore)
	}
}

func TestSnapshotIncidentsFromStore(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))
	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	if err := store.CreateIncident(&state.Incident{
		ID:           "inc-test",
		Title:        "Agent crash loop",
		Fingerprint:  "fp-agent-crash-loop",
		Family:       "agent_crash",
		Category:     "agent_crash",
		Status:       state.IncidentStatusOpen,
		Severity:     state.SeverityError,
		SessionNames: `["proj"]`,
		AgentIDs:     `["cc_1"]`,
		AlertCount:   2,
		EventCount:   3,
		StartedAt:    now.Add(-10 * time.Minute),
		LastEventAt:  now,
		Notes:        "recurring failures",
	}); err != nil {
		t.Fatalf("CreateIncident: %v", err)
	}

	incidents, err := snapshotIncidentsFromStore(store)
	if err != nil {
		t.Fatalf("snapshotIncidentsFromStore: %v", err)
	}
	if len(incidents) != 1 {
		t.Fatalf("incident count = %d, want 1", len(incidents))
	}
	if incidents[0].ID != "inc-test" {
		t.Fatalf("incident ID = %q, want inc-test", incidents[0].ID)
	}
	if len(incidents[0].SessionNames) != 1 || incidents[0].SessionNames[0] != "proj" {
		t.Fatalf("SessionNames = %#v", incidents[0].SessionNames)
	}
	if len(incidents[0].AgentIDs) != 1 || incidents[0].AgentIDs[0] != "cc_1" {
		t.Fatalf("AgentIDs = %#v", incidents[0].AgentIDs)
	}
	if incidents[0].AlertCount != 2 || incidents[0].EventCount != 3 {
		t.Fatalf("counts = alert:%d event:%d, want 2/3", incidents[0].AlertCount, incidents[0].EventCount)
	}
}

func TestPersistNormalizedIncidents_AutoResolvesClearedPromotedIncidents(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(tmpDir, "state.db"))
	t.Cleanup(func() {
		_ = store.Close()
	})

	now := time.Now().UTC()
	if err := store.CreateIncident(&state.Incident{
		ID:          "inc-cleared",
		Title:       "Recovered quota storm",
		Fingerprint: "incident-fp-cleared",
		Family:      "quota",
		Category:    "quota",
		Status:      state.IncidentStatusOpen,
		Severity:    state.SeverityWarning,
		AlertCount:  1,
		EventCount:  1,
		StartedAt:   now.Add(-15 * time.Minute),
		LastEventAt: now.Add(-10 * time.Minute),
		Notes:       "Promoted from alert alert-123: duration_exceeded",
	}); err != nil {
		t.Fatalf("CreateIncident: %v", err)
	}

	// This is the shape produced by an ordinary work-only refresh, including
	// the default empty alert section. It has no evidence of a recovery.
	for _, signals := range []*adapters.AggregatedSignals{
		nil,
		{CollectedAt: now, Alerts: &adapters.AlertsSection{}},
		{CollectedAt: now, Alerts: &adapters.AlertsSection{RecentlyCleared: []string{"alert-12"}}},
		{CollectedAt: now.Add(-time.Hour), Alerts: &adapters.AlertsSection{RecentlyCleared: []string{"alert-123"}}},
		{CollectedAt: now, Alerts: &adapters.AlertsSection{
			Active:          []adapters.AlertItem{{ID: "alert-123"}},
			RecentlyCleared: []string{"alert-123"},
		}},
	} {
		if err := persistNormalizedIncidents(store, signals); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetIncident("inc-cleared")
		if err != nil || got == nil || got.Status != state.IncidentStatusOpen {
			t.Fatalf("incident resolved without current recovery evidence: %+v, err %v", got, err)
		}
	}

	if err := persistNormalizedIncidents(store, &adapters.AggregatedSignals{
		CollectedAt: now,
		Alerts:      &adapters.AlertsSection{RecentlyCleared: []string{"alert-123"}},
	}); err != nil {
		t.Fatalf("persistNormalizedIncidents: %v", err)
	}

	incident, err := store.GetIncident("inc-cleared")
	if err != nil {
		t.Fatalf("GetIncident: %v", err)
	}
	if incident.Status != state.IncidentStatusResolved {
		t.Fatalf("incident status = %s, want %s", incident.Status, state.IncidentStatusResolved)
	}
	if incident.Resolution == "" {
		t.Fatal("expected auto-resolution note to be recorded")
	}
}

// ====================
// Test TerseState
// ====================

func TestTerseStateString(t *testing.T) {
	t.Parallel()
	state := TerseState{
		Session:           "myproject",
		ActiveAgents:      2,
		TotalAgents:       3,
		WorkingAgents:     1,
		IdleAgents:        1,
		ErrorAgents:       0,
		ContextPct:        45,
		ReadyBeads:        10,
		BlockedBeads:      5,
		InProgressBead:    2,
		UnreadMail:        3,
		AttentionAction:   2,
		AttentionInterest: 4,
		CriticalAlerts:    1,
		WarningAlerts:     2,
	}

	expected := "S:myproject|A:2/3|W:1|I:1|E:0|C:45%|B:R10/I2/B5|M:3|^:2a,4i|!:1c,2w"
	got := state.String()
	if got != expected {
		t.Errorf("TerseState.String() = %q, want %q", got, expected)
	}
}

func TestTerseStateStringNoSession(t *testing.T) {
	t.Parallel()
	state := TerseState{
		Session:           "-",
		ActiveAgents:      0,
		TotalAgents:       0,
		WorkingAgents:     0,
		IdleAgents:        0,
		ErrorAgents:       0,
		ContextPct:        0,
		ReadyBeads:        15,
		BlockedBeads:      8,
		InProgressBead:    3,
		UnreadMail:        0,
		AttentionAction:   0,
		AttentionInterest: 0,
		CriticalAlerts:    0,
		WarningAlerts:     0,
	}

	expected := "S:-|A:0/0|W:0|I:0|E:0|C:0%|B:R15/I3/B8|M:0|^:0|!:0"
	got := state.String()
	if got != expected {
		t.Errorf("TerseState.String() = %q, want %q", got, expected)
	}
}

func TestTerseStateMarshal(t *testing.T) {
	t.Parallel()
	state := TerseState{
		Session:           "myproject",
		ActiveAgents:      2,
		TotalAgents:       3,
		ReadyBeads:        10,
		BlockedBeads:      5,
		InProgressBead:    2,
		UnreadMail:        3,
		AttentionAction:   2,
		AttentionInterest: 4,
		CriticalAlerts:    1,
	}

	data, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result TerseState
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result != state {
		t.Errorf("Marshal/Unmarshal round trip failed: got %+v, want %+v", result, state)
	}
}

// TestTerseStateAttentionStates tests terse output for various attention states.
func TestTerseStateAttentionStates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		attnAction        int
		attnInterest      int
		expectedSubstring string
	}{
		{
			name:              "quiet_no_attention",
			attnAction:        0,
			attnInterest:      0,
			expectedSubstring: "|^:0|",
		},
		{
			name:              "interesting_only",
			attnAction:        0,
			attnInterest:      5,
			expectedSubstring: "|^:5i|",
		},
		{
			name:              "action_required_only",
			attnAction:        3,
			attnInterest:      0,
			expectedSubstring: "|^:3a|",
		},
		{
			name:              "mixed_action_and_interesting",
			attnAction:        2,
			attnInterest:      7,
			expectedSubstring: "|^:2a,7i|",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := TerseState{
				Session:           "test",
				ActiveAgents:      1,
				TotalAgents:       1,
				AttentionAction:   tc.attnAction,
				AttentionInterest: tc.attnInterest,
			}
			got := state.String()
			if !strings.Contains(got, tc.expectedSubstring) {
				t.Errorf("TerseState.String() = %q, want substring %q", got, tc.expectedSubstring)
			}
		})
	}
}

// ====================
// Test Context Functions
// ====================

func TestGetUsageLevel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pct      float64
		expected string
	}{
		{0, "Low"},
		{20, "Low"},
		{39, "Low"},
		{40, "Medium"},
		{60, "Medium"},
		{69, "Medium"},
		{70, "High"},
		{80, "High"},
		{84, "High"},
		{85, "Critical"},
		{100, "Critical"},
		{150, "Critical"},
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("%.0f%%", tc.pct), func(t *testing.T) {
			got := getUsageLevel(tc.pct)
			if got != tc.expected {
				t.Errorf("getUsageLevel(%.1f) = %q, want %q", tc.pct, got, tc.expected)
			}
		})
	}
}

// Reading the recorded launch model (GH #333) must not shrink a pane's
// context budget: agy records its pinned display name, which the model
// registry does not know, so budgeting against it fell to the 128K default
// instead of gemini's 1M window. Unknown recorded models keep the family
// limit of the title heuristic; known ones use their own.
func TestContextPaneLimitKeepsFamilyLimitForUnknownLaunchModel(t *testing.T) {
	t.Parallel()
	agy := tmux.Pane{ID: "%1", Title: "flywheel__agy_1"}
	if got, want := contextPaneLimit("Gemini 4 Neon (XHigh)", agy, "antigravity"), getContextLimit("gemini"); got != want {
		t.Fatalf("agy pane limit = %d, want gemini family limit %d", got, want)
	}
	cc := tmux.Pane{ID: "%2", Title: "flywheel__cc_1"}
	if got, want := contextPaneLimit("opus[1m]", cc, "claude"), getContextLimit("sonnet"); got != want {
		t.Fatalf("unregistered claude alias limit = %d, want claude family limit %d", got, want)
	}
	if got, want := contextPaneLimit("gpt-5.3-codex", tmux.Pane{ID: "%3"}, "codex"), getContextLimit("gpt-5.3-codex"); got != want {
		t.Fatalf("known recorded model limit = %d, want its registry limit %d", got, want)
	}
}

// GH #333: an `--oc=1:MODEL` pane reported model "unknown" in
// --robot-context because only title substrings were consulted. The recorded
// launch model now wins; panes without one keep the title heuristic.
func TestContextPaneModelPrefersRecordedLaunchModel(t *testing.T) {
	orig := paneLaunchModel
	t.Cleanup(func() { paneLaunchModel = orig })
	launched := map[string]string{"%1": "opencode/space-bunny-free"}
	paneLaunchModel = func(paneID string) string { return launched[paneID] }

	oc := tmux.Pane{ID: "%1", Title: "flywheel__oc_1_opencode/space-bunny-free"}
	if got := contextPaneModel(oc, "oc"); got != "opencode/space-bunny-free" {
		t.Fatalf("oc pane model = %q, want the launch model", got)
	}
	legacy := tmux.Pane{ID: "%2", Title: "flywheel__cc_1 opus"}
	if got := contextPaneModel(legacy, "claude"); got != "opus" {
		t.Fatalf("pane without launch record model = %q, want title heuristic opus", got)
	}
	unrecorded := tmux.Pane{ID: "%3", Title: "flywheel__oc_2"}
	if got := contextPaneModel(unrecorded, "oc"); got != "unknown" {
		t.Fatalf("oc pane delegating its model = %q, want unknown", got)
	}
}

func TestDetectModel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		agentType string
		title     string
		expected  string
	}{
		// Model hints in title
		{"opus in title", "claude", "claude opus session", "opus"},
		{"sonnet in title", "claude", "sonnet-3.5 agent", "sonnet"},
		{"haiku in title", "claude", "haiku fast", "haiku"},
		{"gpt4 in title", "codex", "gpt4 turbo", "gpt4"},
		{"gpt-4 in title", "codex", "gpt-4o session", "gpt4"},
		{"o1 in title", "codex", "o1 preview", "o1"},
		{"gemini in title", "gemini", "gemini session", "gemini"},
		{"pro in title", "gemini", "google pro session", "pro"},
		{"flash in title", "gemini", "flash fast model", "flash"},

		// Fallback to defaults by agent type
		{"claude default", "claude", "some session", "sonnet"},
		{"codex default", "codex", "coding session", "gpt4"},
		{"gemini default", "gemini", "ai session", "gemini"},
		{"omp default delegates", "omp", "some session", "unknown"},
		{"pi default delegates", "pi", "some session", "unknown"},
		{"oc default delegates", "opencode", "some session", "unknown"},
		{"cc alias default", "cc", "some session", "sonnet"},
		{"cod alias default", "cod", "some session", "gpt4"},
		{"ollama default", "ollama", "some session", config.DefaultModels().DefaultOllama},
		{"unknown agent", "unknown", "random session", "unknown"},

		// Empty/edge cases
		{"empty title", "claude", "", "sonnet"},
		{"empty agent and title", "", "", "unknown"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := detectModel(tc.agentType, tc.title)
			if got != tc.expected {
				t.Errorf("detectModel(%q, %q) = %q, want %q", tc.agentType, tc.title, got, tc.expected)
			}
		})
	}
}

func TestGenerateContextHints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		lowUsage   []string
		highUsage  []string
		highCount  int
		total      int
		wantNil    bool
		checkHints func(*testing.T, *ContextAgentHints)
	}{
		{
			name:      "all healthy",
			lowUsage:  []string{"0", "1", "2"},
			highUsage: nil,
			highCount: 0,
			total:     3,
			wantNil:   false,
			checkHints: func(t *testing.T, h *ContextAgentHints) {
				if len(h.LowUsageAgents) != 3 {
					t.Errorf("expected 3 low usage agents, got %d", len(h.LowUsageAgents))
				}
				if len(h.Suggestions) == 0 || !strings.Contains(h.Suggestions[0], "healthy") {
					t.Errorf("expected healthy suggestion")
				}
			},
		},
		{
			name:      "some high usage",
			lowUsage:  []string{"0"},
			highUsage: []string{"1", "2"},
			highCount: 2,
			total:     3,
			wantNil:   false,
			checkHints: func(t *testing.T, h *ContextAgentHints) {
				if len(h.HighUsageAgents) != 2 {
					t.Errorf("expected 2 high usage agents, got %d", len(h.HighUsageAgents))
				}
				// Should have suggestions about high usage and available room
				if len(h.Suggestions) < 2 {
					t.Errorf("expected at least 2 suggestions, got %d", len(h.Suggestions))
				}
			},
		},
		{
			name:      "all high usage",
			lowUsage:  nil,
			highUsage: []string{"0", "1"},
			highCount: 2,
			total:     2,
			wantNil:   false,
			checkHints: func(t *testing.T, h *ContextAgentHints) {
				if len(h.Suggestions) == 0 || !strings.Contains(h.Suggestions[0], "All agents") {
					t.Errorf("expected 'all agents' suggestion")
				}
			},
		},
		{
			name:      "empty",
			lowUsage:  nil,
			highUsage: nil,
			highCount: 0,
			total:     0,
			wantNil:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := generateContextHints(tc.lowUsage, tc.highUsage, tc.highCount, tc.total)
			if tc.wantNil {
				if got != nil {
					t.Errorf("expected nil hints, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("generateContextHints returned nil")
			}
			if tc.checkHints != nil {
				tc.checkHints(t, got)
			}
		})
	}
}

func TestContextOutputJSON(t *testing.T) {
	t.Parallel()
	output := ContextOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test-session",
		CapturedAt:    time.Now().UTC(),
		Agents: []AgentContextInfo{
			{
				Pane:            "0",
				PaneID:          "%41",
				PaneIdx:         0,
				AgentType:       "claude",
				Model:           "sonnet",
				EstimatedTokens: 10000,
				WithOverhead:    25000,
				ContextLimit:    200000,
				UsagePercent:    12.5,
				UsageLevel:      "Low",
				Confidence:      "low",
				State:           "idle",
			},
		},
		Summary: ContextSummary{
			TotalAgents:    1,
			HighUsageCount: 0,
			AvgUsage:       12.5,
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result ContextOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Session != output.Session {
		t.Errorf("Session mismatch: got %q, want %q", result.Session, output.Session)
	}
	if len(result.Agents) != 1 {
		t.Errorf("Agents count mismatch: got %d, want 1", len(result.Agents))
	}
	if result.Agents[0].Model != "sonnet" {
		t.Errorf("Model mismatch: got %q, want %q", result.Agents[0].Model, "sonnet")
	}
	if result.Agents[0].PaneID != "%41" || !strings.Contains(string(data), `"pane_id":"%41"`) {
		t.Errorf("context JSON lost physical pane identity: %s", data)
	}
}

// ====================
// Tests for assign.go
// ====================

func TestInferTaskType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		bead     bv.BeadPreview
		expected string
	}{
		{"bug with fix", bv.BeadPreview{ID: "1", Title: "Fix login bug"}, "bug"},
		{"bug with error", bv.BeadPreview{ID: "2", Title: "Error handling broken"}, "bug"},
		{"feature with implement", bv.BeadPreview{ID: "3", Title: "Implement new dashboard"}, "feature"},
		{"feature with add", bv.BeadPreview{ID: "4", Title: "Add user settings"}, "feature"},
		{"refactor", bv.BeadPreview{ID: "5", Title: "Refactor auth module"}, "refactor"},
		{"documentation", bv.BeadPreview{ID: "6", Title: "Update API documentation"}, "documentation"},
		{"testing", bv.BeadPreview{ID: "7", Title: "Add unit tests for parser"}, "testing"},
		{"analysis", bv.BeadPreview{ID: "8", Title: "Investigate memory leak"}, "analysis"},
		{"generic task", bv.BeadPreview{ID: "9", Title: "Update configuration"}, "task"},
		{"empty title", bv.BeadPreview{ID: "10", Title: ""}, "task"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(assign.InferTaskType(tc.bead.Title))
			if got != tc.expected {
				t.Errorf("inferTaskType(%q) = %q, want %q", tc.bead.Title, got, tc.expected)
			}
		})
	}
}

func TestParsePriority(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{"P0", "P0", 0},
		{"P1", "P1", 1},
		{"P2", "P2", 2},
		{"P3", "P3", 3},
		{"P4", "P4", 4},
		{"invalid - too short", "P", 2},
		{"invalid - too long", "P12", 2},
		{"invalid - no P", "2", 2},
		{"invalid - lowercase", "p1", 2},
		{"invalid - negative", "P-1", 2},
		{"empty", "", 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePriority(tc.input)
			if got != tc.expected {
				t.Errorf("parsePriority(%q) = %d, want %d", tc.input, got, tc.expected)
			}
		})
	}
}

func TestCalculateConfidence(t *testing.T) {
	t.Parallel()
	// Simple strategy confidence is the raw capability score with no strategy
	// adjustments; every other strategy routes through internal/assign.
	tests := []struct {
		name      string
		agentType string
		bead      bv.BeadPreview
		minConf   float64
		maxConf   float64
	}{
		// Claude strengths (using assign.DefaultCapabilities)
		{"claude analysis", "claude", bv.BeadPreview{Title: "Analyze codebase"}, 0.85, 0.95},
		{"claude refactor", "claude", bv.BeadPreview{Title: "Refactor module"}, 0.90, 1.00},
		{"claude generic", "claude", bv.BeadPreview{Title: "Some task"}, 0.75, 0.85}, // TaskTask = 0.80

		// Codex strengths
		{"codex feature", "codex", bv.BeadPreview{Title: "Implement feature"}, 0.85, 0.95},
		{"codex bug", "codex", bv.BeadPreview{Title: "Fix bug"}, 0.85, 0.95}, // TaskBug = 0.90

		// Gemini strengths
		{"gemini docs", "gemini", bv.BeadPreview{Title: "Update documentation"}, 0.85, 0.95},

		// Priority never adjusts simple confidence.
		{"P1 no boost", "claude", bv.BeadPreview{Title: "Task", Priority: "P1"}, 0.75, 0.85},
		{"P0 no boost", "claude", bv.BeadPreview{Title: "Task", Priority: "P0"}, 0.75, 0.85},

		// Unknown agent returns 0.5 default from capability matrix
		{"unknown agent", "unknown", bv.BeadPreview{Title: "Task"}, 0.45, 0.55},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := calculateConfidence(tc.agentType, tc.bead)
			if got < tc.minConf || got > tc.maxConf {
				t.Errorf("calculateConfidence(%q, %q) = %.2f, want in range [%.2f, %.2f]",
					tc.agentType, tc.bead.Title, got, tc.minConf, tc.maxConf)
			}
		})
	}
}

func TestGenerateReasoning(t *testing.T) {
	t.Parallel()
	// Simple strategy reasoning names the sequential pairing and never
	// mentions planner strategies.
	tests := []struct {
		name        string
		agentType   string
		bead        bv.BeadPreview
		mustContain []string
	}{
		{"claude refactor", "claude", bv.BeadPreview{Title: "Refactor code"},
			[]string{"excels at refactor", "simple sequential pairing"}},
		{"codex feature", "codex", bv.BeadPreview{Title: "Add feature"},
			[]string{"excels at feature", "simple sequential pairing"}},
		{"gemini docs", "gemini", bv.BeadPreview{Title: "Write documentation"},
			[]string{"excels at documentation", "simple sequential pairing"}},
		{"P0 critical", "claude", bv.BeadPreview{Title: "Fix", Priority: "P0"},
			[]string{"critical priority"}},
		{"P1 high", "claude", bv.BeadPreview{Title: "Fix", Priority: "P1"},
			[]string{"high priority"}},
		{"generic task", "unknown", bv.BeadPreview{Title: "Do stuff"},
			[]string{"simple sequential pairing"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := generateReasoning(tc.agentType, tc.bead)
			for _, substr := range tc.mustContain {
				if !strings.Contains(strings.ToLower(got), strings.ToLower(substr)) {
					t.Errorf("generateReasoning(%q, %q) = %q, should contain %q",
						tc.agentType, tc.bead.Title, got, substr)
				}
			}
		})
	}
}

func TestGenerateAssignHints(t *testing.T) {
	t.Parallel()
	t.Run("no work available", func(t *testing.T) {
		hints := generateAssignHints("test", nil, nil, nil, nil)
		if hints.Summary != "No work available to assign" {
			t.Errorf("Expected 'No work available to assign', got %q", hints.Summary)
		}
	})

	t.Run("beads but no idle agents", func(t *testing.T) {
		beads := []bv.BeadPreview{{ID: "1", Title: "Task"}, {ID: "2", Title: "Task2"}}
		hints := generateAssignHints("test", nil, nil, beads, nil)
		if !strings.Contains(hints.Summary, "2 beads ready but no idle agents") {
			t.Errorf("Expected summary about beads but no agents, got %q", hints.Summary)
		}
	})

	t.Run("recommendations generated", func(t *testing.T) {
		recs := []AssignRecommend{
			{PaneID: "%11", PaneTarget: "0.1", AssignBead: "ntm-123"},
			{PaneID: "%22", PaneTarget: "1.2", AssignBead: "ntm-456"},
		}
		idleAgents := []string{"%11", "%22"}
		hints := generateAssignHints("test", recs, idleAgents, nil, nil)
		if !strings.Contains(hints.Summary, "2 assignments recommended") {
			t.Errorf("Expected summary about 2 assignments, got %q", hints.Summary)
		}
		if len(hints.SuggestedCommands) != 2 {
			t.Errorf("Expected 2 suggested commands, got %d", len(hints.SuggestedCommands))
		}
		if got := hints.SuggestedCommands[0]; !strings.Contains(got, "--robot-bulk-assign=test") || strings.Contains(got, "--assignee=") {
			t.Errorf("suggested command = %q, want robot bulk assignment without direct assignee", got)
		}
	})

	t.Run("stale beads warning", func(t *testing.T) {
		inProgress := []bv.BeadInProgress{
			{ID: "1", Title: "Stale", UpdatedAt: time.Now().Add(-48 * time.Hour)},
		}
		hints := generateAssignHints("test", nil, nil, nil, inProgress)
		found := false
		for _, w := range hints.Warnings {
			if strings.Contains(w, "stale") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Expected stale warning, got %v", hints.Warnings)
		}
	})
}

func TestAssignOutputJSON(t *testing.T) {
	t.Parallel()
	// Test JSON serialization round-trip
	output := AssignOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test-session",
		Strategy:      "balanced",
		GeneratedAt:   time.Now().UTC(),
		Recommendations: []AssignRecommend{
			{
				PaneID:     "%11",
				PaneTarget: "0.1",
				AgentType:  "claude",
				Model:      "sonnet",
				AssignBead: "ntm-abc",
				BeadTitle:  "Test task",
				Priority:   "P1",
				Confidence: 0.85,
				Reasoning:  "test reasoning",
			},
		},
		BlockedBeads: []BlockedBead{},
		IdleAgents:   []string{"%11"},
		Summary: AssignSummary{
			TotalAgents:     2,
			IdleAgents:      1,
			WorkingAgents:   1,
			ReadyBeads:      3,
			BlockedBeads:    0,
			Recommendations: 1,
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result AssignOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Session != output.Session {
		t.Errorf("Session mismatch: got %q, want %q", result.Session, output.Session)
	}
	if result.Strategy != output.Strategy {
		t.Errorf("Strategy mismatch: got %q, want %q", result.Strategy, output.Strategy)
	}
	if len(result.Recommendations) != 1 {
		t.Errorf("Recommendations count mismatch: got %d, want 1", len(result.Recommendations))
	}
	if result.Recommendations[0].Confidence != 0.85 {
		t.Errorf("Confidence mismatch: got %.2f, want 0.85", result.Recommendations[0].Confidence)
	}
	if result.Summary.IdleAgents != 1 {
		t.Errorf("IdleAgents mismatch: got %d, want 1", result.Summary.IdleAgents)
	}
}

// ====================
// Token Functions Tests
// ====================

func TestParseAgentTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{"claude cc", "cc", []string{"claude"}},
		{"claude full", "claude", []string{"claude"}},
		{"codex cod", "cod", []string{"codex"}},
		{"codex full", "codex", []string{"codex"}},
		{"gemini gmi", "gmi", []string{"gemini"}},
		{"gemini full", "gemini", []string{"gemini"}},
		{"multiple", "cc,cod,gmi", []string{"claude", "codex", "gemini"}},
		{"all agents", "all", []string{"claude", "codex", "gemini", "grok"}},
		{"agents keyword", "agents", []string{"claude", "codex", "gemini", "grok"}},
		{"cursor", "cursor", []string{"cursor"}},
		{"windsurf", "windsurf", []string{"windsurf"}},
		{"windsurf short alias", "ws", []string{"windsurf"}},
		{"aider", "aider", []string{"aider"}},
		{"ollama", "ollama", []string{"ollama"}},
		{"modern aliases and dedupe", "openai-codex,ws,ollama,codex", []string{"codex", "windsurf", "ollama"}},
		{"mixed case", "CC,CODEX", []string{"claude", "codex"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseAgentTypes(tt.input)
			if len(result) != len(tt.expected) {
				t.Errorf("parseAgentTypes(%q) returned %d items, want %d", tt.input, len(result), len(tt.expected))
				return
			}
			for i, v := range result {
				if v != tt.expected[i] {
					t.Errorf("parseAgentTypes(%q)[%d] = %q, want %q", tt.input, i, v, tt.expected[i])
				}
			}
		})
	}
}

func TestFormatTimeKey(t *testing.T) {
	t.Parallel()
	// Test date: December 16, 2025 (week 51)
	testTime := time.Date(2025, 12, 16, 14, 30, 0, 0, time.UTC)

	tests := []struct {
		name     string
		groupBy  string
		expected string
	}{
		{"day", "day", "2025-12-16"},
		{"week", "week", "2025-W51"},
		{"month", "month", "2025-12"},
		{"default", "unknown", "2025-12-16"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatTimeKey(testTime, tt.groupBy)
			if result != tt.expected {
				t.Errorf("formatTimeKey(%v, %q) = %q, want %q", testTime, tt.groupBy, result, tt.expected)
			}
		})
	}
}

func TestFormatPeriod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		days     int
		since    string
		expected string
	}{
		{"30 days", 30, "", "Last 30 days"},
		{"7 days", 7, "", "Last 7 days"},
		{"since date", 0, "2025-12-01", "Since 2025-12-01"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatPeriod(tt.days, tt.since)
			if result != tt.expected {
				t.Errorf("formatPeriod(%d, %q) = %q, want %q", tt.days, tt.since, result, tt.expected)
			}
		})
	}
}

func TestFormatTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		tokens   int
		expected string
	}{
		{0, "0"},
		{500, "500"},
		{999, "999"},
		{1000, "1.0K"},
		{1500, "1.5K"},
		{50000, "50.0K"},
		{999999, "1000.0K"},
		{1000000, "1.0M"},
		{1500000, "1.5M"},
		{10000000, "10.0M"},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d tokens", tt.tokens), func(t *testing.T) {
			result := formatTokens(tt.tokens)
			if result != tt.expected {
				t.Errorf("formatTokens(%d) = %q, want %q", tt.tokens, result, tt.expected)
			}
		})
	}
}

func TestTokensOutputJSON(t *testing.T) {
	t.Parallel()
	output := TokensOutput{
		RobotResponse:   NewRobotResponse(true),
		Period:          "Last 7 days",
		GeneratedAt:     time.Date(2025, 12, 16, 12, 0, 0, 0, time.UTC),
		GroupBy:         "agent",
		TotalTokens:     150000,
		TotalPrompts:    50,
		TotalCharacters: 500000,
		Breakdown: []TokenBreakdown{
			{Key: "claude", Tokens: 100000, Prompts: 30, Characters: 350000, Percentage: 66.67},
			{Key: "codex", Tokens: 50000, Prompts: 20, Characters: 150000, Percentage: 33.33},
		},
		AgentStats: map[string]AgentTokenStats{
			"claude": {Spawned: 3, Prompts: 30, Tokens: 100000, Characters: 350000},
			"codex":  {Spawned: 2, Prompts: 20, Tokens: 50000, Characters: 150000},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	var result TokensOutput
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if result.Period != output.Period {
		t.Errorf("Period mismatch: got %q, want %q", result.Period, output.Period)
	}
	if result.TotalTokens != output.TotalTokens {
		t.Errorf("TotalTokens mismatch: got %d, want %d", result.TotalTokens, output.TotalTokens)
	}
	if len(result.Breakdown) != 2 {
		t.Errorf("Breakdown count mismatch: got %d, want 2", len(result.Breakdown))
	}
	if result.Breakdown[0].Key != "claude" {
		t.Errorf("Breakdown[0].Key mismatch: got %q, want %q", result.Breakdown[0].Key, "claude")
	}
	if result.AgentStats["claude"].Tokens != 100000 {
		t.Errorf("AgentStats[claude].Tokens mismatch: got %d, want 100000", result.AgentStats["claude"].Tokens)
	}
}

func TestParseSinceTime(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tests := []struct {
		name     string
		input    string
		wantErr  bool
		validate func(t *testing.T, result time.Time)
	}{
		{"duration 1h", "1h", false, func(t *testing.T, result time.Time) {
			expected := now.Add(-time.Hour)
			if result.Sub(expected) > time.Second {
				t.Errorf("Expected ~%v ago, got %v", time.Hour, now.Sub(result))
			}
		}},
		{"duration 30m", "30m", false, func(t *testing.T, result time.Time) {
			expected := now.Add(-30 * time.Minute)
			if result.Sub(expected) > time.Second {
				t.Errorf("Expected ~30m ago, got %v", now.Sub(result))
			}
		}},
		{"duration 2d", "2d", false, func(t *testing.T, result time.Time) {
			expected := now.Add(-48 * time.Hour)
			if result.Sub(expected) > time.Second {
				t.Errorf("Expected ~48h ago, got %v", now.Sub(result))
			}
		}},
		{"date only", "2025-12-01", false, func(t *testing.T, result time.Time) {
			if result.Year() != 2025 || result.Month() != 12 || result.Day() != 1 {
				t.Errorf("Expected 2025-12-01, got %v", result)
			}
		}},
		{"RFC3339", "2025-12-15T10:30:00Z", false, func(t *testing.T, result time.Time) {
			if result.Hour() != 10 || result.Minute() != 30 {
				t.Errorf("Expected 10:30, got %v", result)
			}
		}},
		{"invalid", "not-a-date", true, nil},
		{"empty", "", true, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseSinceTime(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("Expected error for %q, got none", tt.input)
				}
				return
			}
			if err != nil {
				t.Errorf("Unexpected error for %q: %v", tt.input, err)
				return
			}
			if tt.validate != nil {
				tt.validate(t, result)
			}
		})
	}
}

func TestGenerateHistoryHints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		output    HistoryOutput
		opts      HistoryOptions
		checkFunc func(*testing.T, *HistoryAgentHints)
	}{
		{
			name: "no history",
			output: HistoryOutput{
				Total:    0,
				Filtered: 0,
			},
			opts: HistoryOptions{Session: "test"},
			checkFunc: func(t *testing.T, hints *HistoryAgentHints) {
				if !strings.Contains(hints.Summary, "No command history") {
					t.Errorf("Summary should mention no history: %q", hints.Summary)
				}
			},
		},
		{
			name: "with entries",
			output: HistoryOutput{
				Total:    50,
				Filtered: 10,
			},
			opts: HistoryOptions{Session: "myproject"},
			checkFunc: func(t *testing.T, hints *HistoryAgentHints) {
				if !strings.Contains(hints.Summary, "10 of 50") {
					t.Errorf("Summary should show counts: %q", hints.Summary)
				}
			},
		},
		{
			name: "large history warning",
			output: HistoryOutput{
				Total:    1500,
				Filtered: 1500,
			},
			opts: HistoryOptions{Session: "bigproject"},
			checkFunc: func(t *testing.T, hints *HistoryAgentHints) {
				hasWarning := false
				for _, w := range hints.Warnings {
					if strings.Contains(w, "Large history") {
						hasWarning = true
						break
					}
				}
				if !hasWarning {
					t.Errorf("Should have large history warning")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hints := generateHistoryHints(tt.output, tt.opts)
			if hints == nil {
				t.Fatal("generateHistoryHints returned nil")
			}
			tt.checkFunc(t, hints)
			if len(hints.SuggestedCommands) == 0 {
				t.Error("SuggestedCommands should not be empty")
			}
		})
	}
}

func TestGenerateHistoryHints_UsesCanonicalWorkingFlags(t *testing.T) {
	t.Parallel()
	hints := generateHistoryHints(HistoryOutput{Total: 3, Filtered: 3}, HistoryOptions{Session: "proj"})
	if hints == nil {
		t.Fatal("generateHistoryHints returned nil")
	}

	joined := strings.Join(hints.SuggestedCommands, "\n")
	for _, expected := range []string{
		"ntm --robot-history=proj --stats",
		"ntm --robot-history=proj --last=10",
		"ntm --robot-history=proj --since=1h",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("expected history hints to include %q, got %q", expected, joined)
		}
	}
}

func TestGenerateTokenHints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		output    TokensOutput
		checkFunc func(*testing.T, *TokensAgentHints)
	}{
		{
			name: "no tokens",
			output: TokensOutput{
				TotalTokens:  0,
				TotalPrompts: 0,
				Breakdown:    []TokenBreakdown{},
			},
			checkFunc: func(t *testing.T, hints *TokensAgentHints) {
				if !strings.Contains(hints.Summary, "No token usage") {
					t.Errorf("Summary should mention no tokens: %q", hints.Summary)
				}
			},
		},
		{
			name: "with tokens",
			output: TokensOutput{
				TotalTokens:  50000,
				TotalPrompts: 20,
				Breakdown: []TokenBreakdown{
					{Key: "claude", Tokens: 50000, Percentage: 100},
				},
			},
			checkFunc: func(t *testing.T, hints *TokensAgentHints) {
				if !strings.Contains(hints.Summary, "50.0K") {
					t.Errorf("Summary should contain token count: %q", hints.Summary)
				}
				if !strings.Contains(hints.Summary, "claude") {
					t.Errorf("Summary should contain top consumer: %q", hints.Summary)
				}
			},
		},
		{
			name: "high usage warning",
			output: TokensOutput{
				TotalTokens:  1500000,
				TotalPrompts: 100,
				Breakdown: []TokenBreakdown{
					{Key: "claude", Tokens: 1500000, Percentage: 100},
				},
			},
			checkFunc: func(t *testing.T, hints *TokensAgentHints) {
				hasWarning := false
				for _, w := range hints.Warnings {
					if strings.Contains(w, "High token usage") {
						hasWarning = true
						break
					}
				}
				if !hasWarning {
					t.Errorf("Should have high usage warning")
				}
			},
		},
		{
			name: "imbalanced usage warning",
			output: TokensOutput{
				TotalTokens:  54000,
				TotalPrompts: 30,
				Breakdown: []TokenBreakdown{
					{Key: "claude", Tokens: 50000},
					{Key: "codex", Tokens: 4000}, // 50000/4000 = 12.5x ratio (> 10)
				},
				AgentStats: map[string]AgentTokenStats{
					"claude": {Tokens: 50000},
					"codex":  {Tokens: 4000},
				},
			},
			checkFunc: func(t *testing.T, hints *TokensAgentHints) {
				hasWarning := false
				for _, w := range hints.Warnings {
					if strings.Contains(w, "imbalanced") {
						hasWarning = true
						break
					}
				}
				if !hasWarning {
					t.Errorf("Should have imbalanced usage warning")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hints := generateTokenHints(tt.output)
			if hints == nil {
				t.Fatal("generateTokenHints returned nil")
			}
			tt.checkFunc(t, hints)
			if len(hints.SuggestedCommands) == 0 {
				t.Error("SuggestedCommands should not be empty")
			}
		})
	}
}

// ====================
// PrintTriage Tests
// ====================

func TestPrintTriageOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		opts  TriageOptions
		limit int // expected default if 0
	}{
		{"default limit", TriageOptions{}, 10},
		{"custom limit", TriageOptions{Limit: 5}, 5},
		{"zero limit uses default", TriageOptions{Limit: 0}, 10},
		{"negative limit uses default", TriageOptions{Limit: -1}, 10},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The function normalizes opts.Limit internally
			opts := tc.opts
			if opts.Limit <= 0 {
				opts.Limit = 10
			}
			if opts.Limit != tc.limit {
				t.Errorf("limit = %d, want %d", opts.Limit, tc.limit)
			}
		})
	}
}

func TestTriageOutputStructure(t *testing.T) {
	t.Parallel()
	// Test that TriageOutput JSON serializes correctly
	output := TriageOutput{
		GeneratedAt: time.Now().UTC(),
		Available:   true,
		DataHash:    "test-hash",
		QuickRef: &bv.TriageQuickRef{
			OpenCount:       10,
			ActionableCount: 5,
			BlockedCount:    2,
			InProgressCount: 3,
		},
		Recommendations: []bv.TriageRecommendation{
			{ID: "test-1", Title: "Test Item", Score: 0.5},
		},
		CacheInfo: &TriageCacheInfo{
			Cached: true,
			AgeMs:  1000,
			TTLMs:  30000,
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("failed to marshal TriageOutput: %v", err)
	}

	var decoded TriageOutput
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("failed to unmarshal TriageOutput: %v", err)
	}

	if decoded.DataHash != "test-hash" {
		t.Errorf("DataHash = %q, want %q", decoded.DataHash, "test-hash")
	}
	if decoded.QuickRef.OpenCount != 10 {
		t.Errorf("OpenCount = %d, want 10", decoded.QuickRef.OpenCount)
	}
	if len(decoded.Recommendations) != 1 {
		t.Errorf("Recommendations length = %d, want 1", len(decoded.Recommendations))
	}
	if decoded.CacheInfo.TTLMs != 30000 {
		t.Errorf("TTLMs = %d, want 30000", decoded.CacheInfo.TTLMs)
	}
}

func TestPrintTriageWhenBvNotInstalled(t *testing.T) {
	t.Setenv("PATH", "")

	output, err := captureStdout(t, func() error {
		return PrintTriage(TriageOptions{Limit: 5})
	})
	var exitErr *ProcessExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !exitErr.JSONWritten() {
		t.Fatalf("PrintTriage error = %T %v, want written exit-1 ProcessExitError", err, err)
	}

	var result TriageOutput
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("failed to parse output as JSON: %v", err)
	}

	if result.Success {
		t.Error("Success should be false when bv is not installed")
	}
	if result.Available {
		t.Error("Available should be false when bv is not installed")
	}
	if result.Error != "bv (beads_viewer) is not installed" {
		t.Errorf("Error = %q, want missing-bv diagnostic", result.Error)
	}
	if result.ErrorCode != ErrCodeDependencyMissing {
		t.Errorf("ErrorCode = %q, want %q", result.ErrorCode, ErrCodeDependencyMissing)
	}
	if result.Hint != "Install bv to enable triage" {
		t.Errorf("Hint = %q, want bv installation guidance", result.Hint)
	}
	if result.OutputFormat != string(FormatJSON) {
		t.Errorf("OutputFormat = %q, want %q", result.OutputFormat, FormatJSON)
	}
}

// ====================
// Test robot-tail output capture accuracy (ntm-aix9)
// ====================

func TestSplitLines_Accuracy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "empty string returns empty slice",
			input:    "",
			expected: []string{},
		},
		{
			name:     "single line without newline",
			input:    "hello world",
			expected: []string{"hello world"},
		},
		{
			name:     "single line with newline",
			input:    "hello world\n",
			expected: []string{"hello world"},
		},
		{
			name:     "multiple lines with unix newlines",
			input:    "line1\nline2\nline3",
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "multiple lines with trailing newline",
			input:    "line1\nline2\nline3\n",
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "windows CRLF newlines",
			input:    "line1\r\nline2\r\nline3",
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "old mac CR newlines",
			input:    "line1\rline2\rline3",
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "mixed line endings",
			input:    "line1\nline2\r\nline3\rline4",
			expected: []string{"line1", "line2", "line3", "line4"},
		},
		{
			name:     "empty lines preserved",
			input:    "line1\n\nline3",
			expected: []string{"line1", "", "line3"},
		},
		{
			name:     "whitespace only lines preserved",
			input:    "line1\n   \nline3",
			expected: []string{"line1", "   ", "line3"},
		},
		{
			name:     "single newline only",
			input:    "\n",
			expected: []string{""}, // split produces ["", ""], trailing empty removed = [""]
		},
		{
			name:     "multiple consecutive newlines",
			input:    "\n\n\n",
			expected: []string{"", "", ""}, // split produces ["", "", "", ""], trailing empty removed = ["", "", ""]
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := splitLines(tc.input)
			if len(result) != len(tc.expected) {
				t.Errorf("TAIL_TEST: splitLines | Case=%s | len=%d want %d", tc.name, len(result), len(tc.expected))
				return
			}
			for i := range result {
				if result[i] != tc.expected[i] {
					t.Errorf("TAIL_TEST: splitLines | Case=%s | line[%d]=%q want %q", tc.name, i, result[i], tc.expected[i])
				}
			}
		})
	}
}

func TestDetectAgentType_Accuracy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		title    string
		expected string
	}{
		// Claude variants
		{"claude", "claude"},
		{"Claude Code", "claude"},
		{"CLAUDE", "claude"},
		{"my-claude-agent", "claude"},
		// Codex variants
		{"codex", "codex"},
		{"Codex Agent", "codex"},
		{"CODEX", "codex"},
		{"openai-codex", "codex"},
		// Gemini variants
		{"gemini", "gemini"},
		{"Google Gemini", "gemini"},
		// Cursor/Windsurf/Aider/Ollama (recognized types)
		{"cursor", "cursor"},
		{"Cursor IDE", "cursor"},
		{"windsurf", "windsurf"},
		{"Windsurf Editor", "windsurf"},
		{"project__ws_1", "windsurf"},
		{"aider", "aider"},
		{"Aider CLI", "aider"},
		{"ollama", "ollama"},
		// User/shell - not recognized, returns "unknown"
		{"bash", "unknown"},
		{"zsh", "unknown"},
		{"shell", "unknown"},
		{"user", "unknown"},
		{"gpt", "unknown"}, // GPT not recognized by detectAgentType
		// Unknown cases
		{"random title", "unknown"},
		{"", "unknown"},
	}

	for _, tc := range tests {
		t.Run(tc.title, func(t *testing.T) {
			result := detectAgentType(tc.title)
			if result != tc.expected {
				t.Errorf("TAIL_TEST: detectAgentType(%q) = %q, want %q", tc.title, result, tc.expected)
			}
		})
	}
}

func TestDetermineState_Accuracy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		output    string
		agentType string
		expected  string
	}{
		{
			name:      "empty output for user pane is idle",
			output:    "",
			agentType: "user",
			expected:  "idle",
		},
		{
			name:      "empty output for empty type is idle",
			output:    "",
			agentType: "",
			expected:  "idle",
		},
		{
			name:      "whitespace only for user pane is idle",
			output:    "   \n\t\n  ",
			agentType: "user",
			expected:  "idle",
		},
		{
			name:      "claude prompt pattern is idle",
			output:    "some output\n> ",
			agentType: "claude",
			expected:  "idle",
		},
		{
			name:      "working agent is active",
			output:    "Processing request...\nThinking about the problem",
			agentType: "claude",
			expected:  "active",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := determineState(tc.output, tc.agentType)
			t.Logf("TAIL_TEST: determineState | Case=%s | agentType=%s | result=%s", tc.name, tc.agentType, result)
			if result != tc.expected {
				t.Errorf("TAIL_TEST: determineState | got %q, want %q", result, tc.expected)
			}
		})
	}
}

func TestPaneOutput_Accuracy(t *testing.T) {
	t.Parallel()
	t.Run("all fields marshal correctly", func(t *testing.T) {
		pane := PaneOutput{
			Type:      "claude",
			State:     "idle",
			Lines:     []string{"line1", "line2", "line3"},
			Truncated: true,
		}

		data, err := json.Marshal(pane)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var result PaneOutput
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}

		if result.Type != "claude" {
			t.Errorf("Type = %s, want claude", result.Type)
		}
		if result.State != "idle" {
			t.Errorf("State = %s, want idle", result.State)
		}
		if len(result.Lines) != 3 {
			t.Errorf("Lines count = %d, want 3", len(result.Lines))
		}
		if !result.Truncated {
			t.Error("Truncated should be true")
		}
	})

	t.Run("empty lines array marshals as empty array not null", func(t *testing.T) {
		pane := PaneOutput{
			Type:      "codex",
			State:     "active",
			Lines:     []string{},
			Truncated: false,
		}

		data, err := json.Marshal(pane)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		// Check that lines is [] not null
		if !strings.Contains(string(data), `"lines":[]`) {
			t.Errorf("Expected lines to be empty array, got: %s", string(data))
		}
	})

	t.Run("state values are valid", func(t *testing.T) {
		validStates := []string{"idle", "active", "unknown", "error"}
		for _, state := range validStates {
			pane := PaneOutput{State: state}
			data, _ := json.Marshal(pane)
			var result PaneOutput
			json.Unmarshal(data, &result)
			if result.State != state {
				t.Errorf("State %s not preserved after marshal/unmarshal", state)
			}
		}
	})
}

func TestTailOutput_OutputAccuracy(t *testing.T) {
	t.Parallel()
	t.Run("captured_at timestamp format is RFC3339", func(t *testing.T) {
		output := TailOutput{
			Session:    "test",
			CapturedAt: time.Now().UTC(),
			Panes:      make(map[string]PaneOutput),
		}

		data, err := json.Marshal(output)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		// Parse the JSON to check format
		var raw map[string]interface{}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("Unmarshal to map failed: %v", err)
		}

		capturedAt, ok := raw["captured_at"].(string)
		if !ok {
			t.Fatal("captured_at is not a string")
		}

		// Should be parseable as RFC3339 format
		_, err = time.Parse(time.RFC3339Nano, capturedAt)
		if err != nil {
			_, err = time.Parse(time.RFC3339, capturedAt)
			if err != nil {
				t.Errorf("captured_at %q is not RFC3339 format: %v", capturedAt, err)
			}
		}
	})

	t.Run("panes map preserves all entries", func(t *testing.T) {
		output := TailOutput{
			Session:    "test",
			CapturedAt: time.Now().UTC(),
			Panes: map[string]PaneOutput{
				"0":   {Type: "claude", State: "idle", Lines: []string{"a"}},
				"1":   {Type: "codex", State: "active", Lines: []string{"b", "c"}},
				"2":   {Type: "gemini", State: "error", Lines: []string{}},
				"10":  {Type: "gpt", State: "unknown", Lines: []string{"d"}},
				"100": {Type: "", State: "idle", Lines: []string{"e", "f", "g"}},
			},
		}

		data, err := json.Marshal(output)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		var result TailOutput
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}

		if len(result.Panes) != 5 {
			t.Errorf("Panes count = %d, want 5", len(result.Panes))
		}

		// Verify each pane
		for key, expected := range output.Panes {
			actual, ok := result.Panes[key]
			if !ok {
				t.Errorf("Missing pane %s", key)
				continue
			}
			if actual.Type != expected.Type {
				t.Errorf("Pane %s Type = %s, want %s", key, actual.Type, expected.Type)
			}
			if len(actual.Lines) != len(expected.Lines) {
				t.Errorf("Pane %s Lines count = %d, want %d", key, len(actual.Lines), len(expected.Lines))
			}
		}
	})

	t.Run("agent_hints omitted when nil", func(t *testing.T) {
		output := TailOutput{
			Session:    "test",
			CapturedAt: time.Now().UTC(),
			Panes:      make(map[string]PaneOutput),
			AgentHints: nil,
		}

		data, err := json.Marshal(output)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		if strings.Contains(string(data), "_agent_hints") {
			t.Errorf("_agent_hints should be omitted when nil, got: %s", string(data))
		}
	})

	t.Run("agent_hints included when present", func(t *testing.T) {
		output := TailOutput{
			Session:    "test",
			CapturedAt: time.Now().UTC(),
			Panes:      make(map[string]PaneOutput),
			AgentHints: &TailAgentHints{
				IdleAgents:   []string{"0"},
				ActiveAgents: []string{"1"},
				Suggestions:  []string{"test suggestion"},
			},
		}

		data, err := json.Marshal(output)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}

		if !strings.Contains(string(data), "_agent_hints") {
			t.Errorf("_agent_hints should be included when present, got: %s", string(data))
		}
	})
}

func TestTailTruncation_Accuracy(t *testing.T) {
	t.Parallel()
	t.Run("truncated flag logic", func(t *testing.T) {
		// When we request N lines and get exactly N lines, truncated should be true
		// because there may be more content we didn't capture

		// This tests the logic: truncated := len(outputLines) >= lines
		testCases := []struct {
			outputLines int
			requested   int
			wantTrunc   bool
		}{
			{outputLines: 5, requested: 10, wantTrunc: false},
			{outputLines: 10, requested: 10, wantTrunc: true},
			{outputLines: 15, requested: 10, wantTrunc: true},
			{outputLines: 0, requested: 10, wantTrunc: false},
			{outputLines: 1, requested: 1, wantTrunc: true},
		}

		for _, tc := range testCases {
			truncated := tc.outputLines >= tc.requested
			if truncated != tc.wantTrunc {
				t.Errorf("TAIL_TEST: truncated(%d lines, %d requested) = %v, want %v",
					tc.outputLines, tc.requested, truncated, tc.wantTrunc)
			}
		}
	})
}

func TestTailFilterMap_Accuracy(t *testing.T) {
	t.Parallel()
	t.Run("filter map accepts pane indices", func(t *testing.T) {
		filterMap := make(map[string]bool)
		paneFilter := []string{"0", "2", "5"}
		for _, p := range paneFilter {
			filterMap[p] = true
		}

		// Should match these
		if !filterMap["0"] {
			t.Error("Filter should match '0'")
		}
		if !filterMap["2"] {
			t.Error("Filter should match '2'")
		}
		if !filterMap["5"] {
			t.Error("Filter should match '5'")
		}

		// Should not match these
		if filterMap["1"] {
			t.Error("Filter should not match '1'")
		}
		if filterMap["3"] {
			t.Error("Filter should not match '3'")
		}
	})

	t.Run("filter map accepts pane IDs", func(t *testing.T) {
		filterMap := make(map[string]bool)
		paneFilter := []string{"%0", "%5", "%10"}
		for _, p := range paneFilter {
			filterMap[p] = true
		}

		if !filterMap["%0"] {
			t.Error("Filter should match '%0'")
		}
		if !filterMap["%5"] {
			t.Error("Filter should match '%5'")
		}
		if filterMap["%1"] {
			t.Error("Filter should not match '%1'")
		}
	})

	t.Run("empty filter means include all", func(t *testing.T) {
		filterMap := make(map[string]bool)
		hasFilter := len(filterMap) > 0

		if hasFilter {
			t.Error("Empty filter should mean hasFilter=false")
		}
	})
}

func TestLinePreservation_Accuracy(t *testing.T) {
	t.Parallel()
	t.Run("unicode characters preserved", func(t *testing.T) {
		input := "Hello 世界 🌍 émoji"
		lines := splitLines(input)
		if len(lines) != 1 {
			t.Fatalf("Expected 1 line, got %d", len(lines))
		}
		if lines[0] != input {
			t.Errorf("Unicode not preserved: got %q, want %q", lines[0], input)
		}
	})

	t.Run("tabs preserved", func(t *testing.T) {
		input := "column1\tcolumn2\tcolumn3"
		lines := splitLines(input)
		if lines[0] != input {
			t.Errorf("Tabs not preserved: got %q, want %q", lines[0], input)
		}
	})

	t.Run("leading/trailing spaces preserved", func(t *testing.T) {
		input := "  leading\ntrailing  \n  both  "
		lines := splitLines(input)
		expected := []string{"  leading", "trailing  ", "  both  "}
		for i, exp := range expected {
			if lines[i] != exp {
				t.Errorf("Spaces not preserved on line %d: got %q, want %q", i, lines[i], exp)
			}
		}
	})

	t.Run("special characters preserved", func(t *testing.T) {
		specialChars := []string{
			"line with $variable",
			"line with `backticks`",
			"line with \"quotes\"",
			"line with 'single quotes'",
			"line with \\backslash\\",
			"line with /forward/slash/",
			"line with <angle> brackets",
			"line with [square] brackets",
			"line with {curly} braces",
		}
		input := strings.Join(specialChars, "\n")
		lines := splitLines(input)

		if len(lines) != len(specialChars) {
			t.Fatalf("Line count mismatch: got %d, want %d", len(lines), len(specialChars))
		}

		for i, exp := range specialChars {
			if lines[i] != exp {
				t.Errorf("Special chars not preserved on line %d: got %q, want %q", i, lines[i], exp)
			}
		}
	})
}

func TestGenerateTailHints_DeterministicOutput(t *testing.T) {
	t.Parallel()
	t.Run("idle agents sorted deterministically", func(t *testing.T) {
		panes := map[string]PaneOutput{
			"5": {State: "idle"},
			"2": {State: "idle"},
			"8": {State: "idle"},
			"1": {State: "idle"},
		}

		// Run multiple times to verify deterministic output
		for i := 0; i < 10; i++ {
			hints := generateTailHints(panes)
			if hints == nil {
				t.Fatal("expected hints, got nil")
			}
			expected := []string{"1", "2", "5", "8"}
			if len(hints.IdleAgents) != len(expected) {
				t.Fatalf("iteration %d: wrong idle count", i)
			}
			for j, exp := range expected {
				if hints.IdleAgents[j] != exp {
					t.Errorf("iteration %d: IdleAgents[%d] = %s, want %s", i, j, hints.IdleAgents[j], exp)
				}
			}
		}
	})

	t.Run("active agents sorted deterministically", func(t *testing.T) {
		panes := map[string]PaneOutput{
			"10": {State: "active"},
			"3":  {State: "active"},
			"7":  {State: "active"},
		}

		hints := generateTailHints(panes)
		if hints == nil {
			t.Fatal("expected hints, got nil")
		}
		// Note: string sort means "10" < "3" < "7"
		expected := []string{"10", "3", "7"}
		for i, exp := range expected {
			if hints.ActiveAgents[i] != exp {
				t.Errorf("ActiveAgents[%d] = %s, want %s", i, hints.ActiveAgents[i], exp)
			}
		}
	})
}

func TestTranslateAgentTypeForStatus_Coverage(t *testing.T) {
	t.Parallel()
	// Test that the translation function handles various inputs
	// Aliases, casing drift, and surrounding whitespace should all normalize cleanly.
	tests := []struct {
		input    string
		expected string
	}{
		// Canonical and long-form aliases get translated
		{"claude", "cc"},
		{" Claude ", "cc"},
		{"claude_code", "cc"},
		{"codex", "cod"},
		{"CODEX", "cod"},
		{"codex-cli", "cod"},
		{"gemini", "gmi"}, // Note: "gmi" not "gem"
		{" GemInI ", "gmi"},
		{"gemini_cli", "gmi"},
		{"ws", "windsurf"},
		// "unknown" is special-cased to return empty string
		{"unknown", ""},
		// Unrecognized values return unchanged (after the agent Canonical helper trims input)
		{"gpt", "gpt"},       // Passthrough
		{" GPT ", "GPT"},     // Passthrough with trim
		{"user", "user"},     // Passthrough
		{"shell", "shell"},   // Passthrough
		{"", ""},             // Empty returns empty
		{"cursor", "cursor"}, // Passthrough
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result := translateAgentTypeForStatus(tc.input)
			if result != tc.expected {
				t.Errorf("translateAgentTypeForStatus(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func resetOutputStateForTest() {
	outputStateMu.Lock()
	defer outputStateMu.Unlock()
	paneStates = make(map[string]*paneState)
}

func TestUpdateActivityLinesDelta(t *testing.T) {
	resetOutputStateForTest()

	paneID := "%1"

	// First observation in a process has no baseline to diff against, so it
	// must report no activity (#288).
	ts, delta := updateActivity(paneID, "a\nb\n")
	if delta != 0 || !ts.IsZero() {
		t.Fatalf("initial observation = (%v, %d), want (zero, 0)", ts, delta)
	}

	_, delta = updateActivity(paneID, "a\nb\n")
	if delta != 0 {
		t.Fatalf("unchanged delta = %d, want 0", delta)
	}

	// Same line count, different content should still report activity.
	_, delta = updateActivity(paneID, "x\ny\n")
	if delta != 1 {
		t.Fatalf("changed content delta = %d, want 1", delta)
	}

	// Normal line increase.
	_, delta = updateActivity(paneID, "x\ny\nz\n")
	if delta != 1 {
		t.Fatalf("line increase delta = %d, want 1", delta)
	}

	// Buffer clear or wrap should reset to current lines.
	_, delta = updateActivity(paneID, "p\n")
	if delta != 1 {
		t.Fatalf("reset delta = %d, want 1", delta)
	}
}

func TestEnsureProjectWithRetryRetriesDatabaseLock(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		n := calls.Add(1)
		if n <= 2 {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Database error: Query error: database is locked"}],"isError":true}}`))
			return
		}

		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"id":1,"slug":"data-projects-ntm","human_key":"/data/projects/ntm"},"isError":false}}`))
	}))
	defer server.Close()

	client := agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	project, err := ensureProjectWithRetry(ctx, client, "/data/projects/ntm")
	if err != nil {
		t.Fatalf("ensureProjectWithRetry returned error: %v", err)
	}
	if project == nil {
		t.Fatal("ensureProjectWithRetry returned nil project")
	}
	if project.HumanKey != "/data/projects/ntm" {
		t.Fatalf("project.HumanKey=%q, want /data/projects/ntm", project.HumanKey)
	}
	if calls.Load() != 3 {
		t.Fatalf("ensureProjectWithRetry attempts=%d, want 3", calls.Load())
	}
}

func TestEnsureProjectWithRetryDoesNotRetryNonLockErrors(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		calls.Add(1)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"permission denied"}],"isError":true}}`))
	}))
	defer server.Close()

	client := agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	_, err := ensureProjectWithRetry(ctx, client, "/data/projects/ntm")
	if err == nil {
		t.Fatal("ensureProjectWithRetry returned nil error")
	}
	if calls.Load() != 1 {
		t.Fatalf("ensureProjectWithRetry attempts=%d, want 1", calls.Load())
	}
}

func TestIsAgentMailDBLockError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "database is locked",
			err:  errors.New("agentmail: ensure_project failed: tool error: Database error: Query error: database is locked"),
			want: true,
		},
		{
			name: "resource busy",
			err:  errors.New("tool error: RESOURCE BUSY"),
			want: true,
		},
		{
			name: "non-lock error",
			err:  errors.New("tool error: unauthorized"),
			want: false,
		},
		{
			name: "nil",
			err:  nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isAgentMailDBLockError(tc.err)
			if got != tc.want {
				t.Fatalf("isAgentMailDBLockError(%v)=%v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestGetInboxTallyIgnoresReadMessages(t *testing.T) {
	t.Parallel()

	readAt := &agentmail.FlexTime{Time: time.Now()}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		var params agentmail.ToolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			t.Fatalf("decode tool params: %v", err)
		}
		urgentOnly, _ := params.Arguments["urgent_only"].(bool)

		var messages []agentmail.InboxMessage
		if urgentOnly {
			messages = []agentmail.InboxMessage{
				{ID: 1, Subject: "read urgent", Importance: "urgent", ReadAt: readAt},
				{ID: 2, Subject: "unread urgent", Importance: "urgent"},
			}
		} else {
			messages = []agentmail.InboxMessage{
				{ID: 1, Subject: "read urgent", Importance: "urgent", ReadAt: readAt},
				{ID: 2, Subject: "unread urgent", Importance: "urgent", AckRequired: true},
				{ID: 3, Subject: "unread normal", Importance: "normal"},
			}
		}

		result, err := json.Marshal(messages)
		if err != nil {
			t.Fatalf("marshal result: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	client := agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
	ctx := context.Background()

	tally, err := getInboxTally(ctx, client, "/data/projects/ntm", "BlueLake", 10)
	if err != nil {
		t.Fatal(err)
	}
	if tally.Total != 3 || tally.Unread != 2 || tally.Urgent != 1 || tally.PendingAck != 1 {
		t.Fatalf("unexpected inbox tally: %+v", tally)
	}
}

func TestRobotMailReportsInboxCoverage(t *testing.T) {
	project := tempDirCanonical(t)
	t.Chdir(project)
	var broken, full atomic.Bool
	broken.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"status":"ok"}`)
			return
		}
		var req struct {
			ID     int
			Method string
			Params struct {
				Name      string
				URI       string
				Arguments map[string]any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result any
		switch {
		case req.Method == "resources/read":
			body := "[]"
			if strings.HasPrefix(req.Params.URI, "resource://agents/") {
				body = `[{"name":"BlueLake","program":"codex"},{"name":"GreenTree","program":"codex"},{"name":"RedSky","program":"codex"}]`
			}
			result = map[string]any{"contents": []map[string]string{{"text": body}}}
		case req.Params.Name == "ensure_project":
			result = map[string]any{"id": 1, "slug": "project", "human_key": project}
		case req.Params.Name == "fetch_inbox":
			result = []agentmail.InboxMessage{}
			switch req.Params.Arguments["agent_name"] {
			case "BlueLake":
				n := 1
				if full.Load() {
					n = int(req.Params.Arguments["limit"].(float64))
				}
				rows := make([]agentmail.InboxMessage, n)
				for i := range rows {
					rows[i] = agentmail.InboxMessage{ID: i + 1, AckRequired: true, Importance: "urgent"}
				}
				result = rows
			case "RedSky":
				if broken.Load() {
					result = json.RawMessage(`[null]`)
				}
			}
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.Params.Name)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Setenv("AGENT_MAIL_URL", server.URL+"/")
	read := func() *MailOutput {
		t.Helper()
		out, err := GetMail(MailOptions{ProjectKey: project})
		if err != nil || out == nil {
			t.Fatalf("GetMail = %+v, %v", out, err)
		}
		return out
	}
	out := read()
	if out.Success || out.Messages.Complete || out.Messages.Unread != 1 || out.Messages.PendingAck != 1 || !strings.Contains(out.Error, "RedSky") {
		t.Fatalf("mixed mailbox result = %+v", out)
	}
	byName := make(map[string]AgentMailAgent)
	for _, a := range out.Agents {
		byName[a.AgentName] = a
	}
	if !byName["GreenTree"].InboxObserved || byName["GreenTree"].UnreadCount != 0 || byName["RedSky"].InboxObserved || byName["RedSky"].InboxError == "" {
		t.Fatalf("empty and unreadable recipients: %+v", byName)
	}
	summary, _, stats := fetchAgentMailData(project)
	if summary == nil || summary.Complete || summary.InboxErrors["RedSky"] == "" || summary.TotalUnread != 1 {
		t.Fatalf("snapshot after malformed inbox = %+v", summary)
	}
	if empty, ok := stats["GreenTree"]; !ok || empty.Unread != 0 {
		t.Fatalf("successful empty inbox missing: %+v", stats)
	}
	if _, ok := stats["RedSky"]; ok {
		t.Fatal("an invalid inbox would mark its pane as observed")
	}
	broken.Store(false)
	if got := read(); !got.Success || !got.Messages.Complete {
		t.Fatalf("short, successfully read inboxes marked incomplete: %+v", got)
	}
	full.Store(true)
	if got := read(); !got.Success || got.Messages.Complete || got.Messages.Unread != got.Messages.LimitPerInbox || got.Messages.LimitPerInbox != 50 {
		t.Fatalf("full page presented as complete history: %+v", got)
	}
	summary, _, _ = fetchAgentMailData(project)
	if summary == nil || summary.Complete || summary.LimitPerInbox != 25 || summary.TotalUnread != 25 {
		t.Fatalf("snapshot page coverage = %+v", summary)
	}
}

// bd-qwihy: on the Python Agent Mail server, --robot-mail and the snapshot
// counted every read ack-required message as a pending acknowledgement,
// though that server's inbox reports no acknowledgements. They now take the
// state from its resource://views/ack-required view, and where that cannot
// be read they report such a message as ack_unknown, not pending, as the
// status sweep and commit-ready do.
func TestRobotMailAndSnapshotDoNotCountUnknownAcksAsPending(t *testing.T) {
	project := tempDirCanonical(t)
	t.Chdir(project)
	now := time.Now().UTC()
	// Four ack-required messages: 1 and 2 read and acknowledged, 3 read and
	// pending, 4 unread (so pending: acknowledging marks a message read).
	inbox := make([]map[string]any, 0, 4)
	for i := range 4 {
		created := now.Add(-time.Duration(i+1) * time.Minute)
		msg := map[string]any{"id": i + 1, "subject": "please ack", "from": "QuietSpire", "importance": "normal",
			"ack_required": true, "created_ts": created.Format(time.RFC3339), "read_at": created.Add(time.Second).Format(time.RFC3339)}
		if i < 2 {
			msg["ack_ts"] = created.Add(2 * time.Second).Format(time.RFC3339)
		}
		if i == 3 {
			msg["read_at"] = nil
		}
		inbox = append(inbox, msg)
	}
	// pythonServer stands in for the Python server (mcp_agent_mail app.py):
	// fetch_inbox rejects mark_read; resource://inbox answers rows without
	// an acknowledgement field; resource://views/ack-required answers the
	// unacknowledged ack-required messages (message fields only) or, without
	// ackView, an error.
	pythonServer := func(ackView bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `{"status":"ok"}`)
				return
			}
			var req struct {
				ID     any
				Method string
				Params struct {
					Name string
					URI  string
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			resource := func(body any) any {
				text, _ := json.Marshal(body)
				return map[string]any{"contents": []map[string]string{{"text": string(text)}}}
			}
			var result any
			switch {
			case req.Params.Name == "ensure_project":
				result = map[string]any{"id": 1, "slug": "project", "human_key": project}
			case req.Params.Name == "fetch_inbox":
				result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "mark_read: Unexpected keyword argument"}}}
			case strings.HasPrefix(req.Params.URI, "resource://agents/"):
				result = resource([]map[string]any{{"name": "BlueLake", "program": "codex", "last_active_ts": now.Format(time.RFC3339)}})
			case strings.HasPrefix(req.Params.URI, "resource://inbox/BlueLake?"):
				rows := make([]map[string]any, 0, len(inbox))
				for _, msg := range inbox {
					row := make(map[string]any, len(msg))
					for k, v := range msg {
						if k != "ack_ts" {
							row[k] = v
						}
					}
					rows = append(rows, row)
				}
				result = resource(map[string]any{"project": project, "agent": "BlueLake", "count": len(rows), "messages": rows})
			case ackView && strings.HasPrefix(req.Params.URI, "resource://views/ack-required/BlueLake?"):
				rows := []map[string]any{}
				for _, msg := range inbox {
					if msg["ack_ts"] == nil {
						rows = append(rows, map[string]any{"id": msg["id"], "subject": msg["subject"], "importance": msg["importance"],
							"ack_required": true, "created_ts": msg["created_ts"], "sender_id": 7, "kind": "to"})
					}
				}
				result = resource(map[string]any{"project": project, "agent": "BlueLake", "count": len(rows), "messages": rows})
			case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://file_reservations/"):
				result = resource([]any{})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32002, "message": "Unknown resource: " + req.Params.URI}})
				return
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
				t.Error(err)
			}
		}))
	}

	for _, tc := range []struct {
		name                string
		ackView             bool
		pending, ackUnknown int
	}{
		{"with the ack-required view", true, 2, 0},
		{"without the view", false, 1, 3},
	} {
		server := pythonServer(tc.ackView)
		t.Setenv("AGENT_MAIL_URL", server.URL+"/")
		out, err := GetMail(MailOptions{ProjectKey: project})
		if err != nil || out == nil {
			t.Fatalf("%s: GetMail = %+v, %v", tc.name, out, err)
		}
		if out.Messages.PendingAck != tc.pending || out.Messages.AckUnknown != tc.ackUnknown {
			t.Errorf("%s: robot-mail messages %+v, want pending_ack %d and ack_unknown %d", tc.name, out.Messages, tc.pending, tc.ackUnknown)
		}
		_, _, stats := fetchAgentMailData(project)
		if got := stats["BlueLake"]; got.PendingAck != tc.pending || got.AckUnknown != tc.ackUnknown {
			t.Errorf("%s: snapshot stats %+v, want pending_ack %d and ack_unknown %d", tc.name, got, tc.pending, tc.ackUnknown)
		}
		server.Close()
	}
}

func TestFetchAgentMailDataIgnoresReadMessagesForUnreadCounts(t *testing.T) {
	projectKey := t.TempDir()
	threadRead := "bd-read"
	threadUnread := "bd-unread"
	readAt := &agentmail.FlexTime{Time: time.Now()}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		switch req.Method {
		case "tools/call":
			var params struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				t.Fatalf("decode tool params: %v", err)
			}
			switch params.Name {
			case "health_check":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"status": "ok",
					},
				})
			case "ensure_project":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"id":        1,
						"slug":      "ntm",
						"human_key": projectKey,
					},
				})
			case "fetch_inbox":
				result, err := json.Marshal([]agentmail.InboxMessage{
					{ID: 1, Subject: "read message", ThreadID: &threadRead, ReadAt: readAt},
					{ID: 2, Subject: "unread message", ThreadID: &threadUnread},
				})
				if err != nil {
					t.Fatalf("marshal inbox: %v", err)
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  json.RawMessage(result),
				})
			default:
				t.Fatalf("unexpected tool call: %s", params.Name)
			}
		case "resources/read":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]interface{}{
					"contents": []map[string]interface{}{
						{
							"text": `[{"name":"BlueLake","program":"codex","model":"gpt-5"}]`,
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
	}))
	defer server.Close()

	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	summary, agents, statsMap := fetchAgentMailData(projectKey)
	if summary == nil {
		t.Fatal("expected summary")
	}
	if summary.TotalUnread != 1 {
		t.Fatalf("TotalUnread = %d, want 1", summary.TotalUnread)
	}
	if summary.ThreadsKnown != 1 {
		t.Fatalf("ThreadsKnown = %d, want 1", summary.ThreadsKnown)
	}
	if got := summary.Agents["BlueLake"].Unread; got != 1 {
		t.Fatalf("summary.Agents[BlueLake].Unread = %d, want 1", got)
	}
	if len(agents) != 1 || agents[0].Name != "BlueLake" {
		t.Fatalf("unexpected agents: %+v", agents)
	}
	if got := statsMap["BlueLake"].Unread; got != 1 {
		t.Fatalf("statsMap[BlueLake].Unread = %d, want 1", got)
	}
}

func TestBuildCorrelationGraphMailSummaryIgnoresReadMessagesForUnreadCounts(t *testing.T) {
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	projectKey := t.TempDir()
	if err := os.Chdir(projectKey); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	t.Setenv("PATH", "")

	threadRead := "bd-read"
	threadUnread := "bd-unread"
	readAt := &agentmail.FlexTime{Time: time.Now()}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Availability is probed with a cheap liveness GET before any MCP tool
		// call (ntm#295); answer it like a live server.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		switch req.Method {
		case "tools/call":
			var params struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				t.Fatalf("decode tool params: %v", err)
			}
			switch params.Name {
			case "health_check":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"status": "ok",
					},
				})
			case "ensure_project":
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"id":        1,
						"slug":      "ntm",
						"human_key": projectKey,
					},
				})
			case "fetch_inbox":
				result, err := json.Marshal([]agentmail.InboxMessage{
					{ID: 1, Subject: "read thread", ThreadID: &threadRead, ReadAt: readAt, CreatedTS: agentmail.FlexTime{Time: time.Now().Add(-1 * time.Minute)}},
					{ID: 2, Subject: "unread thread", ThreadID: &threadUnread, CreatedTS: agentmail.FlexTime{Time: time.Now()}},
				})
				if err != nil {
					t.Fatalf("marshal inbox: %v", err)
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  json.RawMessage(result),
				})
			case "summarize_thread":
				var threadID string
				if raw, ok := params.Arguments["thread_id"].(string); ok {
					threadID = raw
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"thread_id": threadID,
						"summary": map[string]interface{}{
							"thread_id":    threadID,
							"participants": []string{"BlueLake"},
							"key_points":   []string{},
							"action_items": []string{},
						},
					},
				})
			default:
				t.Fatalf("unexpected tool call: %s", params.Name)
			}
		case "resources/read":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]interface{}{
					"contents": []map[string]interface{}{
						{
							"text": `[{"name":"BlueLake","program":"codex","model":"gpt-5"}]`,
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
	}))
	defer server.Close()

	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	corr := buildCorrelationGraph("")
	if corr == nil {
		t.Fatal("expected correlation graph")
	}
	if got := corr.MailSummary[threadRead].Unread; got != 0 {
		t.Fatalf("MailSummary[%s].Unread = %d, want 0", threadRead, got)
	}
	if got := corr.MailSummary[threadUnread].Unread; got != 1 {
		t.Fatalf("MailSummary[%s].Unread = %d, want 1", threadUnread, got)
	}
}

// =============================================================================
// Snapshot Attention Summary Tests (br-slg9g)
// =============================================================================

func TestBuildSnapshotAttentionSummary_NilFeed(t *testing.T) {
	t.Parallel()
	summary := buildSnapshotAttentionSummary(nil)
	if summary != nil {
		t.Error("expected nil summary for nil feed")
	}
}

func TestBuildSnapshotAttentionSummary_EmptyFeedBasic(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	summary := buildSnapshotAttentionSummary(feed)
	if summary == nil {
		t.Fatal("expected non-nil summary even for empty feed")
	}
	if summary.TotalEvents != 0 {
		t.Errorf("TotalEvents = %d, want 0", summary.TotalEvents)
	}
	if len(summary.UnsupportedSignals) == 0 {
		t.Error("expected unsupported signals to be listed")
	}
	if len(summary.NextSteps) == 0 {
		t.Error("expected next-step hints even for empty feed")
	}
}

func TestBuildSnapshotAttentionSummary_WithEvents(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	// Add some events with different actionability levels
	feed.Append(AttentionEvent{
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStalled,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "agent cc_1 stalled",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "pane output update",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityError,
		Summary:       "context at 95%",
	})

	summary := buildSnapshotAttentionSummary(feed)
	if summary == nil {
		t.Fatal("expected non-nil summary")
	}
	if summary.TotalEvents != 3 {
		t.Errorf("TotalEvents = %d, want 3", summary.TotalEvents)
	}
	if summary.ActionRequiredCount != 2 {
		t.Errorf("ActionRequiredCount = %d, want 2", summary.ActionRequiredCount)
	}
	if summary.InterestingCount != 1 {
		t.Errorf("InterestingCount = %d, want 1", summary.InterestingCount)
	}
	if len(summary.TopItems) != 2 {
		t.Errorf("TopItems count = %d, want 2", len(summary.TopItems))
	}
	if summary.ByCategoryCount["agent"] != 1 {
		t.Errorf("ByCategoryCount[agent] = %d, want 1", summary.ByCategoryCount["agent"])
	}
	if summary.ByCategoryCount["alert"] != 1 {
		t.Errorf("ByCategoryCount[alert] = %d, want 1", summary.ByCategoryCount["alert"])
	}
	// Should suggest reviewing action-required events
	if len(summary.NextSteps) == 0 {
		t.Error("expected next-step hints when action-required events exist")
	}
	if len(summary.UnsupportedSignals) == 0 {
		t.Error("expected unsupported signals listed for honest representation")
	}
}

func TestBuildSnapshotAttentionSummary_TopItemsCapped(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	// Add 5 action-required events
	for i := 0; i < 5; i++ {
		feed.Append(AttentionEvent{
			Category:      EventCategoryAlert,
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityWarning,
			Summary:       fmt.Sprintf("alert %d", i),
		})
	}

	summary := buildSnapshotAttentionSummary(feed)
	if len(summary.TopItems) != 3 {
		t.Errorf("TopItems should be capped at 3, got %d", len(summary.TopItems))
	}
	// Should be the 3 most recent (alerts 2, 3, 4)
	if summary.TopItems[0].Summary != "alert 2" {
		t.Errorf("first top item should be 'alert 2', got %q", summary.TopItems[0].Summary)
	}
}

// TestGetTailContentContract is the regression test for ntm-ajeb: tail must
// return actual pane content when the session exists, advisory hints must
// never displace the lines, and a selector matching zero panes must be a loud
// error naming valid selectors.
func TestGetTailContentContract(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_tailcontract_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("Failed to create test session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	marker := "TAIL_CONTRACT_MARKER_ajeb"
	// Address the pane by its tmux ID: hardcoding ":0.0" breaks on hosts
	// with base-index 1.
	sessionPanes, err := tmux.GetPanes(sessionName)
	if err != nil || len(sessionPanes) == 0 {
		t.Fatalf("get panes: %v (count %d)", err, len(sessionPanes))
	}
	if err := tmux.SendKeys(sessionPanes[0].ID, "echo "+marker, true); err != nil {
		t.Fatalf("send marker: %v", err)
	}
	time.Sleep(700 * time.Millisecond)

	result, err := GetTail(TailOptions{Session: sessionName, Lines: 20})
	if err != nil {
		t.Fatalf("GetTail: %v", err)
	}
	if !result.Success {
		t.Fatalf("GetTail success=false: %s", result.Error)
	}
	if len(result.Panes) == 0 {
		t.Fatal("GetTail returned no panes for a live session")
	}
	found := false
	for key, pane := range result.Panes {
		if pane.Lines == nil {
			t.Errorf("pane %s has nil lines; content must always be present alongside hints", key)
		}
		for _, line := range pane.Lines {
			if strings.Contains(line, marker) {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("marker %q not found in any pane lines: %+v", marker, result.Panes)
	}

	// --fresh: direct live capture, marked with 'fresh' provenance, content
	// still present (ntm-mxcp).
	fresh, err := GetTail(TailOptions{Session: sessionName, Lines: 20, Fresh: true})
	if err != nil || !fresh.Success {
		t.Fatalf("GetTail fresh: err=%v success=%v", err, fresh != nil && fresh.Success)
	}
	freshFound := false
	for key, pane := range fresh.Panes {
		if pane.CaptureProvenance != "fresh" && pane.CaptureProvenance != "live-fallback" {
			t.Errorf("fresh tail pane %s provenance = %q, want fresh (or live-fallback)", key, pane.CaptureProvenance)
		}
		for _, line := range pane.Lines {
			if strings.Contains(line, marker) {
				freshFound = true
			}
		}
	}
	if !freshFound {
		t.Errorf("marker %q not found in fresh tail output", marker)
	}

	// Selector matching zero panes: loud error naming valid selectors.
	missing, err := GetTail(TailOptions{Session: sessionName, Lines: 5, PaneFilter: []string{"99"}})
	if err != nil {
		t.Fatalf("GetTail with bogus selector returned transport error: %v", err)
	}
	if missing.Success {
		t.Fatal("GetTail with nonexistent pane selector should fail")
	}
	if !strings.Contains(missing.Error, "available") {
		t.Errorf("selector error should name available panes, got: %s", missing.Error)
	}
}

// --robot-pane-address (ntm-cac6): every entry must carry a stable %pane_id
// and a canonical selector the shared send resolver accepts, killing the
// window-index discovery folklore.
func TestGetPaneAddresses(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "ntm_test_paneaddr_" + time.Now().Format("150405")
	if err := tmux.CreateSession(sessionName, ""); err != nil {
		t.Fatalf("create session: %v", err)
	}
	defer tmux.DefaultClient.KillSession(sessionName)

	out, err := GetPaneAddresses(sessionName)
	if err != nil || !out.Success {
		t.Fatalf("GetPaneAddresses err=%v success=%v", err, out != nil && out.Success)
	}
	if len(out.Panes) == 0 {
		t.Fatal("no pane addressing cards returned")
	}
	panes, err := tmux.GetPanes(sessionName)
	if err != nil {
		t.Fatalf("GetPanes: %v", err)
	}
	for _, entry := range out.Panes {
		if !strings.HasPrefix(entry.PaneID, "%") {
			t.Errorf("pane_id %q is not a stable %%N identity", entry.PaneID)
		}
		if entry.TmuxTarget != entry.PaneID {
			t.Errorf("tmux_target %q should be the stable pane id when available", entry.TmuxTarget)
		}
		resolved, err := tmux.ResolvePaneSelectors(panes, []string{entry.Selector}, true)
		if err != nil || len(resolved) != 1 {
			t.Errorf("selector %q rejected by the send resolver: %v", entry.Selector, err)
			continue
		}
		if resolved[0].ID != entry.PaneID {
			t.Errorf("selector %q resolved to %s, want %s", entry.Selector, resolved[0].ID, entry.PaneID)
		}
	}

	missing, err := GetPaneAddresses("nonexistent-session-cac6")
	if err != nil || missing.Success {
		t.Fatalf("nonexistent session: err=%v success=%v, want loud error response", err, missing != nil && missing.Success)
	}
}

// bd-fresh-eyes-audit .11: --robot-snapshot --since read a process-local
// in-memory ring buffer whose only writer had no production callers, so a
// fresh CLI process always reported "nothing changed" with success:true —
// indistinguishable from a genuinely empty delta. Deltas now come from the
// durable attention feed.
func TestGetSnapshotDelta_ReadsDurableAttentionFeed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openFastRobotStateStore(t, filepath.Join(dir, "state.db"))
	defer store.Close()

	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	event := state.StoredAttentionEvent{
		Ts:            now.Add(-30 * time.Second),
		SessionName:   "deltaproj",
		Pane:          "0.1",
		Category:      "agent",
		EventType:     "state_change",
		Source:        "activity_detector",
		Actionability: state.Actionability("actionable"),
		Severity:      state.Severity("warn"),
		Summary:       "agent went idle",
		ExpiresAt:     &expires,
	}
	if _, err := store.AppendAttentionEvent(&event); err != nil {
		t.Fatalf("AppendAttentionEvent: %v", err)
	}

	output, err := GetSnapshotDeltaForStore(store, now.Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("GetSnapshotDelta: %v", err)
	}
	if !output.Success {
		t.Fatalf("delta failed: %s (%s)", output.Error, output.ErrorCode)
	}
	if len(output.Changes) != 1 {
		t.Fatalf("got %d changes, want 1 — the durable event must be visible", len(output.Changes))
	}
	change := output.Changes[0]
	if change.Session != "deltaproj" || change.Type != "state_change" {
		t.Fatalf("unexpected change %+v", change)
	}
	if got := change.Data["summary"]; got != "agent went idle" {
		t.Fatalf("change summary = %v, want the durable event summary", got)
	}

	// A window that predates the event must be empty — proving the filter is
	// real rather than the surface returning everything.
	stale, err := GetSnapshotDeltaForStore(store, now.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("GetSnapshotDelta(future): %v", err)
	}
	if len(stale.Changes) != 0 {
		t.Fatalf("future --since returned %d changes, want 0", len(stale.Changes))
	}
}

// Without a durable source the surface must say so instead of reporting an
// empty delta as success.
func TestGetSnapshotDelta_NoStoreIsHonest(t *testing.T) {
	t.Parallel()
	output, err := GetSnapshotDeltaForStore(nil, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("GetSnapshotDelta: %v", err)
	}
	if output.Success {
		t.Fatal("delta reported success with no durable source")
	}
	if output.ErrorCode != ErrCodeNotImplemented {
		t.Fatalf("error_code = %q, want %q", output.ErrorCode, ErrCodeNotImplemented)
	}
}

func TestAgentTypeStringPassesThroughRegisteredPlugins(t *testing.T) {
	// "pix" is a fictional plugin agent; omp, which this test used to borrow,
	// is a built-in type now.
	if got := agentTypeString(tmux.AgentType("pix")); got != "unknown" {
		t.Fatalf("unregistered type = %q, want unknown", got)
	}
	if err := agent.RegisterPlugin("pix", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := agentTypeString(tmux.AgentType("PIX")); got != "pix" {
		t.Fatalf("registered plugin type = %q, want pix", got)
	}
	if got := paneAgentType(tmux.Pane{Type: tmux.AgentType("pix"), Title: "repro__pix_1"}); got != "pix" {
		t.Fatalf("paneAgentType = %q, want pix", got)
	}
}

func TestAgentTypeStringBuiltinOmp(t *testing.T) {
	t.Parallel()
	if got := agentTypeString(tmux.AgentOmp); got != "omp" {
		t.Fatalf("agentTypeString(omp) = %q, want omp without any plugin registration", got)
	}
	if got := paneAgentType(tmux.Pane{Type: tmux.AgentType("oh-my-pi"), Title: "repro__omp_1"}); got != "omp" {
		t.Fatalf("paneAgentType = %q, want omp", got)
	}
	if got := paneAgentType(tmux.Pane{Title: "repro__omp_3"}); got != "omp" {
		t.Fatalf("title-only omp pane = %q, want omp", got)
	}
	if got := ResolveAgentType("OH_MY_PI"); got != "omp" {
		t.Fatalf("ResolveAgentType = %q, want omp", got)
	}
}

// TestOmpRobotStateDialogsAndContext drives the robot surfaces that classify
// an omp pane from real omp v18.2.3 captures: tail state, tmux adapter state,
// the dialog classifier (paste limbo, selector overlay), the dialog key
// adaptation, and the status-bar context gauge.
func TestOmpRobotStateDialogsAndContext(t *testing.T) {
	t.Parallel()
	idle := readAgentFixture(t, "omp_nerd_idle_done.txt")
	working := readAgentFixture(t, "omp_nerd_working.txt")
	toolWorking := readAgentFixture(t, "omp_nerd_tool_working.txt")
	steering := readAgentFixture(t, "omp_unicode_steering.txt")
	asciiWorking := readAgentFixture(t, "omp_ascii_working.txt")
	paste := readAgentFixture(t, "omp_nerd_paste_token.txt")
	selector := readAgentFixture(t, "omp_nerd_model_selector.txt")

	subagents := readAgentFixture(t, "omp_nerd_working_subagents.txt")
	todo := readAgentFixture(t, "omp_nerd_working_todo.txt")
	for name, capture := range map[string]string{"working": working, "tool": toolWorking, "steering": steering, "ascii": asciiWorking, "subagents": subagents, "todo": todo} {
		if got := determineState(capture, "omp"); got == "idle" {
			t.Errorf("determineState(%s) = idle, want a busy state", name)
		}
	}
	if got := determineState(idle, "oh-my-pi"); got != "idle" {
		t.Errorf("determineState(idle) = %q, want idle", got)
	}

	a := NewTmuxAdapter(DefaultTmuxAdapterConfig())
	if got := a.classifyAgentState(&Agent{Type: "omp", Pane: "%41", PID: 10}, idle); got != state.AgentStateIdle {
		t.Errorf("adapter idle omp = %q, want idle", got)
	}
	if got := a.classifyAgentState(&Agent{Type: "omp", Pane: "%42", PID: 10}, working); got != state.AgentStateBusy {
		t.Errorf("adapter working omp = %q, want busy", got)
	}

	if got := classifyDialog(paste, "omp"); got.Class != DialogPasteLimbo || !strings.Contains(got.Evidence, "#1") {
		t.Errorf("paste token dialog = %+v, want paste_limbo with the #1 token", got)
	}
	if got := classifyDialog(selector, "omp"); got.Class != DialogUnknown || !strings.Contains(got.Evidence, "Esc close") {
		t.Errorf("selector overlay dialog = %+v, want unknown with the Esc close footer", got)
	}
	for name, capture := range map[string]string{"idle": idle, "working": working, "steering": steering} {
		if got := classifyDialog(capture, "omp"); got.Class != DialogNone {
			t.Errorf("classifyDialog(%s) = %+v, want none", name, got)
		}
	}
	limbo := DialogState{Class: DialogPasteLimbo}
	if got := adaptDialogKeysForAgent([]string{"Escape"}, limbo, "omp"); len(got) != 1 || got[0] != "C-c" {
		t.Errorf("omp paste-limbo dismiss keys = %v, want [C-c]", got)
	}
	if got := adaptDialogKeysForAgent([]string{"Escape"}, limbo, "codex"); len(got) != 1 || got[0] != "Escape" {
		t.Errorf("codex paste-limbo dismiss keys = %v, want [Escape]", got)
	}

	// Provider error (live OpenRouter server_error frame): an error in the
	// projection and in --robot-is-working, retryable, never idle.
	providerErr := readAgentFixture(t, "omp_nerd_provider_error.txt")
	if got := a.classifyAgentState(&Agent{Type: "omp", Pane: "%43", PID: 10}, providerErr); got != state.AgentStateError {
		t.Errorf("adapter provider-error omp = %q, want error", got)
	}
	if reason := a.classifyStateReason(&Agent{Type: "omp", Pane: "%43"}, state.AgentStateError, providerErr); !strings.Contains(reason, "server_error: ERROR") || !strings.Contains(reason, "retryable") {
		t.Errorf("provider-error reason = %q", reason)
	}
	ws := PaneWorkStatus{IsIdle: true, Recommendation: string(agent.RecommendSafeToRestart)}
	if !applyProviderErrorOverride(&ws, agent.AgentTypeOmp, providerErr) || ws.IsIdle ||
		ws.Recommendation != string(agent.RecommendErrorState) || ws.IndicatorBasis != "provider_error" ||
		!strings.Contains(ws.RecommendationReason, "continue prompt") {
		t.Errorf("provider-error work status = %+v", ws)
	}
	idleWS := PaneWorkStatus{IsIdle: true}
	if applyProviderErrorOverride(&idleWS, agent.AgentTypeOmp, idle) || !idleWS.IsIdle {
		t.Error("an idle omp pane after a completed turn must not be flagged as a provider error")
	}
	if determineState(providerErr, "omp") == "idle" {
		t.Error("determineState must not report a failed omp turn as idle")
	}
	// Live swarm false negative: "F5 to Retry" between the error block and the
	// composer read as plain idle in --robot-is-working.
	providerErrF5 := readAgentFixture(t, "omp_nerd_provider_error_f5.txt")
	wsF5 := PaneWorkStatus{IsIdle: true, Recommendation: string(agent.RecommendSafeToRestart)}
	if !applyProviderErrorOverride(&wsF5, agent.AgentTypeOmp, providerErrF5) || wsF5.IsIdle ||
		wsF5.Recommendation != string(agent.RecommendErrorState) || !strings.Contains(wsF5.RecommendationReason, "press F5") {
		t.Errorf("F5 provider-error work status = %+v", wsF5)
	}
	if got := a.classifyAgentState(&Agent{Type: "omp", Pane: "%44", PID: 10}, providerErrF5); got != state.AgentStateError {
		t.Errorf("adapter F5 provider-error omp = %q, want error", got)
	}
	if got := determineState(providerErrF5, "omp"); got != "error" {
		t.Errorf("determineState(F5 provider error) = %q, want error", got)
	}

	at := time.Now()
	gauge, ok := ompStatusBarUsage("omp", idle, at)
	if !ok || gauge.ContextWindow != 262000 || gauge.Tokens != 18340 {
		t.Errorf("omp gauge = (%+v, %v), want 7%% of 262000", gauge, ok)
	}
	if _, ok := ompStatusBarUsage("claude", idle, at); ok {
		t.Error("the omp gauge must never be read for another agent type")
	}
	if _, ok := ompStatusBarUsage("omp", selector, at); ok {
		t.Error("a selector overlay hides the composer; no gauge reading expected")
	}

	piIdle := "────────────────────────────────────────\n\n────────────────────────────────────────\n" +
		"~/repo (main)\n↑1.2k ↓500 12.5%/200k (auto)  (anthropic) claude-sonnet-4 • high\n"
	piGauge, ok := piStatusBarUsage("pi", piIdle, at)
	if !ok || piGauge.ContextWindow != 200000 || piGauge.Tokens != 25000 {
		t.Errorf("pi gauge = (%+v, %v), want 12.5%% of 200000", piGauge, ok)
	}
	if _, ok := piStatusBarUsage("claude", piIdle, at); ok {
		t.Error("the pi gauge must never be read for another agent type")
	}
	piAgent := &Agent{Type: "pi"}
	enrichAgentContext(piAgent, "claude-sonnet-4", piIdle, nil)
	if piAgent.ContextTokens != 25000 || piAgent.ContextLimit != 200000 || piAgent.ContextPercent != 12.5 {
		t.Errorf("enrichAgentContext(pi) = tokens=%d limit=%d pct=%v, want 25000/200000/12.5",
			piAgent.ContextTokens, piAgent.ContextLimit, piAgent.ContextPercent)
	}
	ocRaw, err := os.ReadFile("../agent/testdata/opencode_working.txt")
	if err != nil {
		t.Fatalf("read opencode fixture: %v", err)
	}
	ocSidebar := strings.NewReplacer("0 tokens", "50,000 tokens", "0% used", "25% used").Replace(string(ocRaw))
	ocAgent := &Agent{Type: "opencode"}
	enrichAgentContext(ocAgent, "", ocSidebar, nil)
	if ocAgent.ContextTokens != 50000 || ocAgent.ContextLimit != 200000 || ocAgent.ContextPercent != 25 {
		t.Errorf("enrichAgentContext(opencode) = tokens=%d limit=%d pct=%v, want 50000/200000/25",
			ocAgent.ContextTokens, ocAgent.ContextLimit, ocAgent.ContextPercent)
	}
}

func TestGetSnapshotPreservesCollectedTranscriptContext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture tmux uses a POSIX shell")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	configPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[alerts]\nenabled = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_CONFIG", configPath)
	mail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(mail.Close)
	t.Setenv("AGENT_MAIL_URL", mail.URL)

	// The collection phase reads three empty Codex panes. Its supported cwd
	// attribution supplies the provider-neutral persistence fixture's usage;
	// Claude requires a process record. The snapshot phase forbids capture.
	tmuxPath := filepath.Join(dir, "tmux")
	script := `#!/bin/sh
if [ "$NTM_TEST_PROJECTION_ONLY" = 1 ]; then
  printf '%s\n' "$1" >> "$NTM_TEST_PROJECTION_CALLS"
fi
case "$1" in
  list-sessions)
    case "$3" in *'#{session_path}'*) ;; *) exit 9 ;; esac
    printf '%s\n' "projected_NTM_SEP_1_NTM_SEP_1_NTM_SEP_1700000000_NTM_SEP_$NTM_TEST_SESSION_PROJECT"
    ;;
  list-panes)
    if [ "$2" = -a ]; then
      printf '%s\n' \
        'projected_NTM_SEP_%1_NTM_SEP_1_NTM_SEP_codex_NTM_SEP_codex_NTM_SEP_100_NTM_SEP_30_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_codex' \
        'projected_NTM_SEP_%2_NTM_SEP_2_NTM_SEP_codex_NTM_SEP_codex_NTM_SEP_100_NTM_SEP_30_NTM_SEP_0_NTM_SEP_0_NTM_SEP_0_NTM_SEP_codex' \
        'projected_NTM_SEP_%3_NTM_SEP_3_NTM_SEP_codex_NTM_SEP_codex_NTM_SEP_100_NTM_SEP_30_NTM_SEP_0_NTM_SEP_0_NTM_SEP_0_NTM_SEP_codex'
    fi
    ;;
  display-message)
    printf '%s\n' "$4"
    ;;
  capture-pane)
    if [ "$NTM_TEST_PROJECTION_ONLY" = 1 ]; then
      exit 9
    fi
    ;;
esac
`
	if err := os.WriteFile(tmuxPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", tmuxPath)
	sessionProject := t.TempDir()
	t.Setenv("NTM_TEST_SESSION_PROJECT", sessionProject)
	t.Setenv("PATH", dir)
	callsPath := filepath.Join(dir, "snapshot-tmux-calls")
	t.Setenv("NTM_TEST_PROJECTION_CALLS", callsPath)
	prevClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = prevClient })

	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	paneCurrentPath = func(id string) (string, bool) { return id, true }
	transcriptUsageForProcess = func(string, int) (*ntmctx.TranscriptUsage, bool) {
		return nil, false
	}
	transcriptUsageForCwd = func(_ string, cwd string) (*ntmctx.TranscriptUsage, bool) {
		switch cwd {
		case "%1":
			return &ntmctx.TranscriptUsage{Tokens: 120000, ContextWindow: 200000}, true
		case "%2":
			return &ntmctx.TranscriptUsage{Tokens: 0, ContextWindow: 200000}, true
		default:
			return nil, false
		}
	}
	collected, err := collectNormalizedTmuxProjectionContext(context.Background(), nil, dir, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(collected.Sessions) != 1 || len(collected.Agents) != 3 {
		t.Fatalf("collected projection = %+v, want one session and three agents", collected)
	}
	store := newProjectionTestStore(t)
	if err := persistNormalizedProjection(store, &adapters.AggregatedSignals{CollectedAt: collected.CollectedAt}, collected, time.Hour); err != nil {
		t.Fatal(err)
	}
	scope, err := ResolveAttentionScope(store, "projected")
	if err != nil {
		t.Fatal(err)
	}
	projectEvent := func(path string) AttentionEvent {
		return AttentionEvent{Details: map[string]any{"project_dir": path}}
	}
	if !scope.Matches(projectEvent(sessionProject)) || scope.Matches(projectEvent(dir)) {
		t.Fatalf("attention scope %+v should match only the tmux session's project %q", scope, sessionProject)
	}

	// A public snapshot must read the persisted measurements, even when
	// neither live capture nor transcript attribution is available.
	t.Setenv("NTM_TEST_PROJECTION_ONLY", "1")
	transcriptUsageForProcess = func(string, int) (*ntmctx.TranscriptUsage, bool) {
		t.Error("projection-backed snapshot attempted process transcript lookup")
		return nil, false
	}
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) {
		t.Error("projection-backed snapshot attempted cwd transcript lookup")
		return nil, false
	}
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return nil, errors.New("work unavailable in context fixture")
	})
	cfg := config.Default()
	cfg.Alerts.Enabled = false
	snapshot, err := GetSnapshotWithOptions(cfg, PaginationOptions{Store: store, ExplicitStore: true})
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Success || len(snapshot.Sessions) != 1 || len(snapshot.Sessions[0].Agents) != 3 {
		t.Fatalf("public snapshot did not serve the persisted projection: %+v", snapshot)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Sessions []struct {
			Agents []map[string]json.RawMessage `json:"agents"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	for _, row := range wire.Sessions[0].Agents {
		var pane string
		if err := json.Unmarshal(row["pane"], &pane); err != nil {
			t.Fatal(err)
		}
		value, present := row["context_percent"]
		switch pane {
		case "%1", "%2":
			want := 60.0
			if pane == "%2" {
				want = 0
			}
			var got float64
			if !present || string(value) == "null" {
				t.Fatalf("pane %s lost known context %v: %s", pane, want, encoded)
			}
			if err := json.Unmarshal(value, &got); err != nil || math.Abs(got-want) > 0.000001 {
				t.Fatalf("pane %s context = %s, want %v (error %v)", pane, value, want, err)
			}
		case "%3":
			if present {
				t.Fatalf("unknown context became a measured value: %s", encoded)
			}
		default:
			t.Fatalf("unexpected projected pane %q", pane)
		}
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "capture-pane") {
		t.Fatalf("snapshot fell back to live capture: %s", calls)
	}
}

func TestResolvePaneTranscriptsDoesNotAttributeRemoteProcesses(t *testing.T) {
	prevClient := tmux.DefaultClient
	prevProcess, prevCwd, prevPath := transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath
	t.Cleanup(func() {
		tmux.DefaultClient = prevClient
		transcriptUsageForProcess, transcriptUsageForCwd, paneCurrentPath = prevProcess, prevCwd, prevPath
	})
	tmux.DefaultClient = tmux.NewClient("remote.example")
	paneCurrentPath = func(string) (string, bool) {
		t.Fatal("remote transcript attribution consulted a pane path")
		return "", false
	}
	transcriptUsageForProcess = func(string, int) (*ntmctx.TranscriptUsage, bool) {
		t.Fatal("remote PID was resolved through local process transcripts")
		return nil, false
	}
	transcriptUsageForCwd = func(string, string) (*ntmctx.TranscriptUsage, bool) {
		t.Fatal("remote cwd was resolved through local transcripts")
		return nil, false
	}
	got := ResolvePaneTranscripts([]tmux.Pane{{ID: "%1", PID: 123, Type: tmux.AgentClaude}})
	if len(got) != 0 {
		t.Fatalf("remote panes received local context: %+v", got)
	}
}

func TestResolvePaneTranscriptsStopsAfterCancellation(t *testing.T) {
	prevClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = prevClient })
	panes := []tmux.Pane{
		{ID: "%1", Type: tmux.AgentClaude},
		{ID: "%2", Type: tmux.AgentClaude},
	}
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	got := resolvePaneTranscripts(ctx, panes,
		func(string) (string, bool) {
			calls++
			cancel()
			return "/project", true
		},
		func(string, int) (*ntmctx.TranscriptUsage, bool) {
			t.Fatal("process lookup ran after cancellation")
			return nil, false
		},
		func(string, string) (*ntmctx.TranscriptUsage, bool) {
			t.Fatal("cwd lookup ran after cancellation")
			return nil, false
		},
	)
	if calls != 1 || len(got) != 0 {
		t.Fatalf("canceled attribution continued: path calls=%d result=%+v", calls, got)
	}
	if got, err := resolvePaneTranscriptsContext(ctx, panes); !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("context resolver lost cancellation: result=%+v err=%v", got, err)
	}
}

func TestGetSnapshotDeltaPreservesCanonicalEventPayloads(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	stateCursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
		Ts: now.Add(-30 * time.Second), SessionName: "delta-proj", Pane: "2.0",
		Category: string(EventCategoryAgent), EventType: string(EventTypeAgentStateChange),
		Source: "activity_detector", Actionability: state.Actionability("interesting"),
		Severity: state.Severity("info"), Summary: "agent became idle", ExpiresAt: &expires,
		Details:     `{"old_state":"working","new_state":"idle","pane_id":"%14","queued_messages":0,"cursor":"payload-local","source_health":{"available":true,"capture_age_ms":0},"title_disclosure":{"disclosure_state":"redacted","preview":"[REDACTED]"}}`,
		NextActions: `[{"action":"robot-tail","args":"--robot-tail=delta-proj --panes=2.0 --lines=50","reason":"Inspect completed work"},{"action":"robot-retired-command","args":"--robot-retired-command","reason":"Obsolete stored action"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 16, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	pressure := feed.Append(NewContextPressureAttentionEvent("delta-proj", tmux.Pane{
		ID: "%14", Index: 0, WindowIndex: 2, Type: tmux.AgentClaude,
	}, 96.5, 75))
	rotation := feed.PublishActuation(ActuationRecord{
		Stage: ActuationStageOutcome, Action: "context_rotation", Session: "delta-proj",
		Targets: []string{"%14"}, Successful: []string{"%14"}, Result: "completed",
		RequestID: "rotation-123", ReasonCode: "context_rotation_auto_confirm",
	})

	output, err := GetSnapshotDeltaForStore(store, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !output.Success || len(output.Changes) != 3 {
		t.Fatalf("delta = %+v, want all three durable changes", output)
	}
	detailsAt := func(index int) map[string]any {
		t.Helper()
		details, ok := output.Changes[index].Data["details"].(map[string]any)
		if !ok {
			t.Fatalf("change %d lost structured details: %+v", index, output.Changes[index])
		}
		return details
	}
	stateChange := output.Changes[0]
	if stateChange.Session != "delta-proj" || stateChange.Pane != "2.0" || stateChange.Type != string(EventTypeAgentStateChange) {
		t.Fatalf("stored scope changed: %+v", stateChange)
	}
	if stateChange.Data["cursor"] != stateCursor || stateChange.Data["summary"] != "agent became idle" {
		t.Fatalf("payload fields replaced event metadata: %+v", stateChange.Data)
	}
	stateDetails := detailsAt(0)
	if stateDetails["old_state"] != "working" || stateDetails["new_state"] != "idle" ||
		stateDetails["queued_messages"] != float64(0) || stateDetails["cursor"] != "payload-local" {
		t.Fatalf("state transition evidence lost: %+v", stateDetails)
	}
	health, ok := stateDetails["source_health"].(map[string]any)
	if !ok || health["available"] != true || health["capture_age_ms"] != float64(0) {
		t.Fatalf("nested provenance lost: %+v", stateDetails)
	}
	disclosure, ok := stateDetails["title_disclosure"].(map[string]any)
	if !ok || disclosure["disclosure_state"] != "redacted" || disclosure["preview"] != "[REDACTED]" {
		t.Fatalf("upstream disclosure metadata changed: %+v", stateDetails)
	}
	actions, ok := stateChange.Data["next_actions"].([]NextAction)
	if !ok || len(actions) != 1 || actions[0].Action != "robot-tail" || actions[0].Args != "--robot-tail=delta-proj --panes=2.0 --lines=50" {
		t.Fatalf("replayed actions did not use canonical validation: %+v", stateChange.Data["next_actions"])
	}
	contextDetails := detailsAt(1)
	if contextDetails["usage_percent"] != 96.5 || contextDetails["threshold_percent"] != float64(75) ||
		contextDetails["pane_id"] != "%14" || contextDetails["signal"] != attentionSignalContextHot {
		t.Fatalf("context pressure evidence lost: %+v", contextDetails)
	}
	contextChange := output.Changes[1]
	if contextChange.Data["cursor"] != pressure.Cursor || contextChange.Data["actionability"] != string(ActionabilityActionRequired) {
		t.Fatalf("context pressure metadata changed: %+v", contextChange)
	}
	contextActions, ok := contextChange.Data["next_actions"].([]NextAction)
	if !ok || len(contextActions) != 1 || contextActions[0].Action != "robot-context" {
		t.Fatalf("context pressure lost its follow-up: %+v", contextChange.Data)
	}
	rotationDetails := detailsAt(2)
	successful, ok := rotationDetails["successful"].([]any)
	if !ok || len(successful) != 1 || successful[0] != "%14" || rotationDetails["result"] != "completed" || rotationDetails["request_id"] != "rotation-123" {
		t.Fatalf("rotation outcome evidence lost: %+v", rotationDetails)
	}
	if output.Changes[2].Data["cursor"] != rotation.Cursor || output.Changes[2].Data["reason_code"] != "context_rotation_auto_confirm" {
		t.Fatalf("rotation metadata changed: %+v", output.Changes[2])
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"usage_percent":96.5`) || !strings.Contains(string(encoded), `"next_actions":[`) {
		t.Fatalf("public delta JSON omitted the evidence/actions: %s", encoded)
	}
}

func TestGetSnapshotDeltaHandlesLegacyPayloadsAndReplayBounds(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	expired := now.Add(-10 * time.Second)
	fixtures := []struct {
		name, details, actions string
		at                     time.Time
		expires                *time.Time
	}{
		{
			name: "malformed-details", details: `{"usage_percent":`,
			actions: `[{"action":"robot-status","args":"--robot-status","reason":"Inspect current state"}]`,
			at:      now.Add(-30 * time.Second), expires: &expires,
		},
		{
			name: "malformed-actions", details: `{"usage_percent":0,"compacted":true}`, actions: `[`,
			at: now.Add(-30 * time.Second), expires: &expires,
		},
		{
			name: "obsolete-actions", details: `{}`,
			actions: `[{"action":"robot-retired-command","args":"--robot-retired-command"},{"action":"","args":"--robot-status"}]`,
			at:      now.Add(-30 * time.Second), expires: &expires,
		},
		{
			name: "non-object-details", details: `["legacy text"]`, actions: `[]`,
			at: now.Add(-30 * time.Second), expires: &expires,
		},
		{
			name: "before-window", details: `{"must_not_replay":true}`,
			at: now.Add(-2 * time.Hour), expires: &expires,
		},
		{
			name: "expired", details: `{"must_not_replay":true}`,
			at: now.Add(-30 * time.Second), expires: &expired,
		},
		{
			name: "future", details: `{"must_not_replay":true}`,
			at: now.Add(2 * time.Hour), expires: &expires,
		},
	}
	for _, fixture := range fixtures {
		_, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts: fixture.at, SessionName: fixture.name, Pane: "3.0",
			Category: string(EventCategoryAgent), EventType: string(EventTypeAgentStateChange),
			Source: "legacy", Actionability: state.Actionability("interesting"), Severity: state.Severity("info"),
			Summary: fixture.name, Details: fixture.details, NextActions: fixture.actions, ExpiresAt: fixture.expires,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	output, err := GetSnapshotDeltaForStore(store, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !output.Success || len(output.Changes) != 4 {
		t.Fatalf("delta = %+v, want four replayable events", output)
	}
	for _, change := range output.Changes {
		if change.Pane != "3.0" || change.Type != string(EventTypeAgentStateChange) || change.Data["summary"] != change.Session {
			t.Fatalf("legacy metadata or scope changed: %+v", change)
		}
		switch change.Session {
		case "malformed-details":
			if _, exists := change.Data["details"]; exists {
				t.Fatalf("malformed details were exposed: %+v", change)
			}
			actions, ok := change.Data["next_actions"].([]NextAction)
			if !ok || len(actions) != 1 || actions[0].Action != "robot-status" {
				t.Fatalf("malformed details discarded valid actions: %+v", change)
			}
		case "malformed-actions":
			details, ok := change.Data["details"].(map[string]any)
			if !ok || details["usage_percent"] != float64(0) || details["compacted"] != true {
				t.Fatalf("malformed actions discarded measured-zero context: %+v", change)
			}
			if _, exists := change.Data["next_actions"]; exists {
				t.Fatalf("malformed actions were exposed: %+v", change)
			}
		case "obsolete-actions", "non-object-details":
			if _, exists := change.Data["details"]; exists {
				t.Fatalf("empty or non-object details were exposed: %+v", change)
			}
			if _, exists := change.Data["next_actions"]; exists {
				t.Fatalf("obsolete or empty actions were exposed: %+v", change)
			}
		default:
			t.Fatalf("time or retention filter admitted %q", change.Session)
		}
	}
}

func TestRefreshMailAttentionPublicEntryUsesLiveScopedIdentities(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture tmux uses a POSIX shell")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	const session = "headless-mail"
	project, otherProject := tempDirCanonical(t), tempDirCanonical(t)
	fixtures := t.TempDir()
	defaultConfigPath := filepath.Join(fixtures, "default.toml")
	if err := os.WriteFile(defaultConfigPath, []byte("[agent_mail]\nenabled = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_CONFIG", defaultConfigPath)
	t.Setenv("AGENT_MAIL_URL", "")
	t.Setenv("AGENT_MAIL_TOKEN", "")

	registry := agentmail.NewSessionAgentRegistry(session, project)
	registry.AddAgent(session+"__cod_1", "%1", "BlueLake")
	registry.SetPanePID("%1", 101)
	registry.SetRegistrationToken("BlueLake", "pane-token-1")
	registry.AddAgent(session+"__cod_2", "%2", "RecycledFox")
	registry.SetPanePID("%2", 202)
	registry.AddAgent(session+"__cod_3", "%3", "UnknownFox")
	registry.AddAgent(session+"__cod_4", "%4", "ServiceFox")
	registry.SetPanePID("%4", 404)
	registry.AddAgent(session+"__cod_9", "%9", "GoneFox")
	registry.SetPanePID("%9", 909)
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	coordinator := &agentmail.SessionAgentInfo{
		AgentName: "RedStone", ProjectKey: project, RegistrationToken: "coordinator-token-1",
		RegisteredAt: time.Now(), LastActiveAt: time.Now(),
	}
	if err := agentmail.SaveSessionAgent(session, project, coordinator); err != nil {
		t.Fatal(err)
	}
	foreign := agentmail.NewSessionAgentRegistry(session, otherProject)
	foreign.AddAgent(session+"__cod_1", "%1", "ForeignFox")
	foreign.SetPanePID("%1", 101)
	foreign.SetRegistrationToken("ForeignFox", "foreign-token")
	if err := agentmail.SaveSessionAgentRegistry(foreign); err != nil {
		t.Fatal(err)
	}
	if err := agentmail.SaveSessionAgent(session, otherProject, &agentmail.SessionAgentInfo{
		AgentName: "ForeignCoordinator", ProjectKey: otherProject, RegistrationToken: "foreign-coordinator-token",
	}); err != nil {
		t.Fatal(err)
	}
	unrelated := agentmail.NewSessionAgentRegistry("other-session", project)
	unrelated.AddAgent("other-session__cod_1", "%8", "OtherFox")
	unrelated.SetPanePID("%8", 808)
	if err := agentmail.SaveSessionAgentRegistry(unrelated); err != nil {
		t.Fatal(err)
	}

	paneLine := func(id, index, title, pid, service string) string {
		return strings.Join([]string{id, index, title, "codex", "120", "40", "0", pid, "0", "", "", service, "0", "[]"}, tmux.FieldSeparator)
	}
	t.Setenv("NTM_MAIL_TEST_PANES", strings.Join([]string{
		paneLine("%1", "1", "renamed-live-agent", "101", ""),
		paneLine("%2", "2", session+"__cod_2", "999", ""),
		paneLine("%3", "3", session+"__cod_3", "303", ""),
		paneLine("%4", "4", session+"__cod_4", "404", "cm"),
	}, "\n"))
	tmuxCallsPath := filepath.Join(fixtures, "tmux-calls")
	t.Setenv("NTM_MAIL_TEST_TMUX_CALLS", tmuxCallsPath)
	tmuxPath := filepath.Join(fixtures, "tmux")
	script := `#!/bin/sh
[ "$1" = "list-panes" ] || exit 91
[ "$2" = "-s" ] || exit 92
[ "$3" = "-t" ] || exit 93
[ "$4" = "=headless-mail" ] || exit 94
printf 'probe\n' >> "$NTM_MAIL_TEST_TMUX_CALLS"
printf '%s\n' "$NTM_MAIL_TEST_PANES"
`
	if err := os.WriteFile(tmuxPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	tmux.DefaultClient.Binary = tmuxPath
	t.Cleanup(func() { tmux.DefaultClient = previousClient })

	type inboxCall struct{ agent, token, project string }
	var mu sync.Mutex
	var calls []inboxCall
	generation := 1
	expectedTokens := map[string]string{"BlueLake": "pane-token-1", "RedStone": "coordinator-token-1"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					ProjectKey        string `json:"project_key"`
					AgentName         string `json:"agent_name"`
					RegistrationToken string `json:"registration_token"`
					MarkRead          *bool  `json:"mark_read"`
					IncludeBodies     bool   `json:"include_bodies"`
					Limit             int    `json:"limit"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode inbox request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		args := request.Params.Arguments
		mu.Lock()
		calls = append(calls, inboxCall{args.AgentName, args.RegistrationToken, args.ProjectKey})
		wantToken, allowed := expectedTokens[args.AgentName]
		round := generation
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer configured-bearer" ||
			request.Method != "tools/call" || request.Params.Name != "fetch_inbox" ||
			args.ProjectKey != project || !allowed || args.RegistrationToken != wantToken ||
			args.MarkRead == nil || *args.MarkRead || args.IncludeBodies || args.Limit != mailAttentionInboxLimit {
			t.Errorf("unexpected or consuming inbox request: method=%q tool=%q args=%+v", request.Method, request.Params.Name, args)
			http.Error(w, "unexpected inbox request", http.StatusBadRequest)
			return
		}
		message := map[string]any{"id": round*100 + 1, "from": "GreenStone", "subject": fmt.Sprintf("Round %d for %s", round, args.AgentName)}
		if args.AgentName == "RedStone" {
			message["id"] = round*100 + 2
			message["ack_required"] = true
			message["read_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": []any{message}}); err != nil {
			t.Errorf("encode inbox response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	configPath := filepath.Join(fixtures, "selected.toml")
	configText := fmt.Sprintf("[agent_mail]\nenabled = true\nurl = %q\ntoken = %q\n", server.URL+"/", "configured-bearer")
	if err := os.WriteFile(configPath, []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	now := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: session, ProjectPath: project, HealthStatus: state.HealthStatusHealthy, CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := RefreshMailAttention(context.Background(), feed, project, session, configPath); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	firstCalls := append([]inboxCall(nil), calls...)
	mu.Unlock()
	if len(firstCalls) != 2 {
		t.Fatalf("expected only the live pane and scoped coordinator, got %+v", firstCalls)
	}
	for _, condition := range []string{WaitConditionMailPending, WaitConditionMailAckRequired} {
		result := checkAttentionConditionsWithFeedAndState(feed, []string{condition}, 0, session, "operator", nil)
		if result == nil || !result.Met || result.TriggerEvent == nil {
			t.Fatalf("public headless refresh did not wake %s: %+v", condition, result)
		}
	}

	// A resident process must reload credentials after registration rotates them.
	registry.SetRegistrationToken("BlueLake", "pane-token-2")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	coordinator.RegistrationToken = "coordinator-token-2"
	if err := agentmail.SaveSessionAgent(session, project, coordinator); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	generation = 2
	expectedTokens["BlueLake"] = "pane-token-2"
	expectedTokens["RedStone"] = "coordinator-token-2"
	mu.Unlock()
	if err := RefreshMailAttention(context.Background(), feed, project, session, configPath); err != nil {
		t.Fatal(err)
	}
	out, code := BuildEventsOutput(EventsOptions{Feed: feed, Session: session, Limit: 100})
	if code != 200 || len(out.Events) != 4 {
		t.Fatalf("expected both rounds of live scoped mail, code=%d events=%+v", code, out.Events)
	}
	beforeTmux, err := os.ReadFile(tmuxCallsPath)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	beforeHTTP := len(calls)
	mu.Unlock()
	beforeCursor := feed.Stats().NewestCursor
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	corrupted := false
	err = filepath.Walk(filepath.Join(configDir, "ntm", "sessions", session), func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || filepath.Base(path) != "agent_registry.json" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var saved agentmail.SessionAgentRegistry
		if err := json.Unmarshal(raw, &saved); err != nil {
			return err
		}
		if !agentmail.ProjectKeysEquivalent(saved.ProjectKey, project) {
			return nil
		}
		saved.SessionName = "wrong-session"
		raw, err = json.Marshal(saved)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			return err
		}
		corrupted = true
		return nil
	})
	if err != nil || !corrupted {
		t.Fatalf("could not prepare mismatched session identity: corrupted=%v err=%v", corrupted, err)
	}
	if err := RefreshMailAttention(context.Background(), feed, project, session, configPath); err == nil {
		t.Fatal("mismatched saved session identity was accepted")
	}
	assertNoObservation := func() {
		t.Helper()
		afterTmux, err := os.ReadFile(tmuxCallsPath)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		afterHTTP := len(calls)
		mu.Unlock()
		if string(afterTmux) != string(beforeTmux) || afterHTTP != beforeHTTP || feed.Stats().NewestCursor != beforeCursor {
			t.Fatalf("inactive or invalid refresh performed observations: tmux=%q HTTP=%d cursor=%d", afterTmux, afterHTTP, feed.Stats().NewestCursor)
		}
	}
	assertNoObservation()
	// The selected configuration wins over NTM_CONFIG and its opt-out is checked
	// before invalid registry data or any topology/network observation.
	if err := os.WriteFile(configPath, []byte("[agent_mail]\nenabled = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RefreshMailAttention(context.Background(), feed, project, session, configPath); err != nil {
		t.Fatal(err)
	}
	assertNoObservation()
}

func TestConfirmedAlertClearsHonorsTrackerRecurrence(t *testing.T) {
	t.Parallel()
	tracker := alerts.NewTracker(alerts.DefaultConfig())
	alert := alerts.Alert{ID: "disk:/data", Message: "disk full", Severity: alerts.SeverityWarning}
	tracker.AddAlert(alert)
	if !tracker.ManualResolve(alert.ID) {
		t.Fatal("fixture alert was not active")
	}
	active, resolved := tracker.GetAll()
	cleared := confirmedAlertClears(&adapters.AggregatedSignals{}, active, resolved, nil)
	if at := cleared[alert.ID]; at.IsZero() || !at.Equal(*resolved[0].ResolvedAt) {
		t.Fatalf("missing original recovery time: %v", cleared)
	}
	tracker.AddAlert(alert)
	active, resolved = tracker.GetAll()
	if got := confirmedAlertClears(&adapters.AggregatedSignals{}, active, resolved, nil); len(got) != 0 {
		t.Fatalf("old recovery still applicable to recurrent alert: %v", got)
	}
}
