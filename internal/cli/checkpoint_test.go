package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestNewCheckpointCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointCmd()

	if cmd.Use != "checkpoint" {
		t.Errorf("Use = %q, want %q", cmd.Use, "checkpoint")
	}

	// Verify subcommands are registered
	subcommands := cmd.Commands()
	names := make(map[string]bool)
	for _, sub := range subcommands {
		names[sub.Use] = true
	}

	expected := []string{
		"save <session>",
		"list [session]",
		"show <session> <id>",
		"restore <session> [checkpoint-id]",
		"delete <session> <id>",
	}
	for _, exp := range expected {
		if !names[exp] {
			t.Errorf("missing subcommand %q", exp)
		}
	}
}

func TestNewCheckpointSaveCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointSaveCmd()

	if cmd.Use != "save <session>" {
		t.Errorf("Use = %q, want %q", cmd.Use, "save <session>")
	}

	// Verify flags exist
	flags := []string{"message", "scrollback", "no-git"}
	for _, flag := range flags {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("missing flag: %s", flag)
		}
	}
}

func TestNewCheckpointListCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointListCmd()

	if cmd.Use != "list [session]" {
		t.Errorf("Use = %q, want %q", cmd.Use, "list [session]")
	}
}

func TestNewCheckpointShowCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointShowCmd()

	if cmd.Use != "show <session> <id>" {
		t.Errorf("Use = %q, want %q", cmd.Use, "show <session> <id>")
	}
}

func TestNewCheckpointDeleteCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointDeleteCmd()

	if cmd.Use != "delete <session> <id>" {
		t.Errorf("Use = %q, want %q", cmd.Use, "delete <session> <id>")
	}

	// Verify force flag exists
	if cmd.Flags().Lookup("force") == nil {
		t.Error("missing force flag")
	}
}

func TestNewCheckpointRestoreCmd(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointRestoreCmd()

	if cmd.Use != "restore <session> [checkpoint-id]" {
		t.Errorf("Use = %q, want %q", cmd.Use, "restore <session> [checkpoint-id]")
	}

	for _, flag := range []string{"force", "inject-context", "allow-degraded-context", "dry-run"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("missing flag: %s", flag)
		}
	}
}

func TestFormatAge(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ago  time.Duration
		want string
	}{
		{"just now", 30 * time.Second, "just now"},
		{"minutes", 5 * time.Minute, "5m ago"},
		{"hours", 3 * time.Hour, "3h ago"},
		{"days", 2 * 24 * time.Hour, "2d ago"},
		// Week+ uses date format, harder to test exactly
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testTime := time.Now().Add(-tt.ago)
			got := formatAge(testTime)
			if got != tt.want {
				t.Errorf("formatAge() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTruncateStr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		s      string
		maxLen int
		want   string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"this is a longer string", 10, "this is..."},
		{"abc", 3, "abc"},
		{"abcd", 3, "..."},
		{"", 5, ""},
		{"hello", 0, ""},
	}

	for _, tt := range tests {
		t.Run(tt.s, func(t *testing.T) {
			got := truncateStr(tt.s, tt.maxLen)
			if got != tt.want {
				t.Errorf("truncateStr(%q, %d) = %q, want %q", tt.s, tt.maxLen, got, tt.want)
			}
		})
	}
}

// TestFormatAge_WeekPlus tests the default case (>7 days) that returns a date format.
func TestFormatAge_WeekPlus(t *testing.T) {
	t.Parallel()

	// 10 days ago
	testTime := time.Now().Add(-10 * 24 * time.Hour)
	got := formatAge(testTime)
	// Should return something like "Jan 26" — not "just now", "Xm ago", "Xh ago", "Xd ago"
	if strings.Contains(got, "ago") || got == "just now" {
		t.Errorf("formatAge(10 days ago) = %q, expected date format (e.g. 'Jan 26')", got)
	}
}

// TestTruncateStr_MultibyteLoopFallthrough tests line 852: all rune starts
// fit within targetLen but string length exceeds maxLen.
func TestTruncateStr_MultibyteLoopFallthrough(t *testing.T) {
	t.Parallel()

	// "aaaa🌍" = 8 bytes. maxLen=7, targetLen=4.
	// Rune starts: 0,1,2,3,4. All <=4. Loop completes.
	// prevI=4. return s[:4]+"..." = "aaaa..."
	s := "aaaa\xf0\x9f\x8c\x8d" // "aaaa🌍"
	got := truncateStr(s, 7)
	want := "aaaa..."
	if got != want {
		t.Errorf("truncateStr(%q, 7) = %q, want %q", s, got, want)
	}
}

// TestTruncateStr_MaxLen1 tests a very small positive maxLen.
func TestTruncateStr_MaxLen1(t *testing.T) {
	t.Parallel()

	got := truncateStr("hello", 1)
	want := "."
	if got != want {
		t.Errorf("truncateStr(\"hello\", 1) = %q, want %q", got, want)
	}
}

// TestTruncateStr_MaxLen2 tests maxLen=2 with "..."[:2]
func TestTruncateStr_MaxLen2(t *testing.T) {
	t.Parallel()

	got := truncateStr("hello", 2)
	want := ".."
	if got != want {
		t.Errorf("truncateStr(\"hello\", 2) = %q, want %q", got, want)
	}
}

func TestListCheckpointSessions(t *testing.T) {
	t.Parallel()
	tmpDir, err := os.MkdirTemp("", "ntm-cli-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	storage := &checkpoint.Storage{BaseDir: tmpDir}

	// Empty directory should return nil
	sessions, err := listCheckpointSessions(storage)
	if err != nil {
		t.Fatalf("listCheckpointSessions error: %v", err)
	}
	if sessions != nil && len(sessions) > 0 {
		t.Errorf("expected empty sessions, got %v", sessions)
	}

	// Create an empty session directory; it should not count as a session with checkpoints.
	sessDir := filepath.Join(tmpDir, "test-session")
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatalf("failed to create session dir: %v", err)
	}

	sessions, err = listCheckpointSessions(storage)
	if err != nil {
		t.Fatalf("listCheckpointSessions error: %v", err)
	}
	if sessions != nil && len(sessions) > 0 {
		t.Errorf("expected empty sessions for bare session dir, got %v", sessions)
	}

	cp := &checkpoint.Checkpoint{
		ID:          "cp-001",
		SessionName: "test-session",
		CreatedAt:   time.Now(),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%0", Index: 0}},
		},
		PaneCount: 1,
	}
	if err := storage.Save(cp); err != nil {
		t.Fatalf("Save() failed: %v", err)
	}

	sessions, err = listCheckpointSessions(storage)
	if err != nil {
		t.Fatalf("listCheckpointSessions error after save: %v", err)
	}
	if len(sessions) != 1 || sessions[0] != "test-session" {
		t.Errorf("expected [test-session], got %v", sessions)
	}
}

func TestListCheckpointSessions_SkipsSymlinkSessionDir(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(tmpDir, "symlink-session")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	sessions, err := listCheckpointSessions(storage)
	if err != nil {
		t.Fatalf("listCheckpointSessions error: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected symlink-backed session dir to be skipped, got %v", sessions)
	}
}

func TestListCheckpointSessions_IncludesSessionWithOnlyInvalidCheckpoints(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	sessionName := "broken-session"
	cpDir := filepath.Join(tmpDir, sessionName, "20251210-120000-broken")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	sessions, err := listCheckpointSessions(storage)
	if err != nil {
		t.Fatalf("listCheckpointSessions error: %v", err)
	}
	if len(sessions) != 1 || sessions[0] != sessionName {
		t.Fatalf("expected [%s], got %v", sessionName, sessions)
	}
}

func TestListSessionCheckpoints_JSONMarksInvalidOnlySession(t *testing.T) {
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	sessionName := "broken-session"
	cpDir := filepath.Join(tmpDir, sessionName, "20251210-120000-broken")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	oldJSONOutput := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSONOutput })

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	callErr := listSessionCheckpoints(storage, sessionName, 0, 0)
	if err := w.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	if callErr != nil {
		t.Fatalf("listSessionCheckpoints error: %v", callErr)
	}

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading stdout: %v", err)
	}

	var decoded map[string]interface{}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decoding JSON output: %v\noutput=%s", err, out)
	}
	if decoded["session"] != sessionName {
		t.Fatalf("session = %v, want %s", decoded["session"], sessionName)
	}
	if decoded["count"] != float64(0) {
		t.Fatalf("count = %v, want 0", decoded["count"])
	}
	if decoded["invalid_checkpoints_present"] != true {
		t.Fatalf("invalid_checkpoints_present = %v, want true", decoded["invalid_checkpoints_present"])
	}
	invalidIDs, ok := decoded["invalid_checkpoint_ids"].([]interface{})
	if !ok || len(invalidIDs) != 1 || invalidIDs[0] != "20251210-120000-broken" {
		t.Fatalf("invalid_checkpoint_ids = %#v, want [20251210-120000-broken]", decoded["invalid_checkpoint_ids"])
	}
}

func TestListSessionCheckpoints_JSONIncludesInvalidIDsAlongsideValidCheckpoints(t *testing.T) {
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	sessionName := "mixed-session"
	valid := &checkpoint.Checkpoint{
		Version:     checkpoint.CurrentVersion,
		ID:          "20251210-120100-valid",
		Name:        "valid",
		SessionName: sessionName,
		CreatedAt:   time.Now(),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%0", Index: 0}},
		},
		PaneCount: 1,
	}
	if err := storage.Save(valid); err != nil {
		t.Fatalf("Save(valid): %v", err)
	}

	cpDir := filepath.Join(tmpDir, sessionName, "20251210-120000-broken")
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	oldJSONOutput := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSONOutput })

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	callErr := listSessionCheckpoints(storage, sessionName, 0, 0)
	if err := w.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	if callErr != nil {
		t.Fatalf("listSessionCheckpoints error: %v", callErr)
	}

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading stdout: %v", err)
	}

	var decoded map[string]interface{}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decoding JSON output: %v\noutput=%s", err, out)
	}
	if decoded["count"] != float64(1) {
		t.Fatalf("count = %v, want 1", decoded["count"])
	}
	invalidIDs, ok := decoded["invalid_checkpoint_ids"].([]interface{})
	if !ok || len(invalidIDs) != 1 || invalidIDs[0] != "20251210-120000-broken" {
		t.Fatalf("invalid_checkpoint_ids = %#v, want [20251210-120000-broken]", decoded["invalid_checkpoint_ids"])
	}
}

func TestCheckpointDeleteCmd_DeletesInvalidCheckpointEntry(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	storage := checkpoint.NewStorage()
	sessionName := "delete-invalid-session"
	checkpointID := "20251210-120000-broken"
	cpDir := filepath.Join(storage.BaseDir, sessionName, checkpointID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	cmd := newCheckpointDeleteCmd()
	cmd.SetArgs([]string{sessionName, checkpointID, "--force"})

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("reading stdout: %v", err)
	}

	exists, err := storage.HasCheckpointPath(sessionName, checkpointID)
	if err != nil {
		t.Fatalf("HasCheckpointPath(): %v", err)
	}
	if exists {
		t.Fatal("invalid checkpoint entry still exists after delete command")
	}
}

func TestVerifySingleCheckpoint_JSONReturnsErrorForInvalidCheckpoint(t *testing.T) {
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	sessionName := "verify-invalid-session"
	checkpointID := "20251210-120000-broken"
	cpDir := filepath.Join(tmpDir, sessionName, checkpointID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	oldJSONOutput := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSONOutput })

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	callErr := verifySingleCheckpoint(storage, sessionName, checkpointID)
	if err := w.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	if callErr == nil {
		t.Fatal("verifySingleCheckpoint() error = nil, want verification failure")
	}
	if !errors.Is(callErr, errJSONFailure) {
		t.Fatalf("verifySingleCheckpoint() error = %v, want errJSONFailure", callErr)
	}
	if !strings.Contains(callErr.Error(), "verification failed") {
		t.Fatalf("verifySingleCheckpoint() error = %v, want verification failure context", callErr)
	}

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading stdout: %v", err)
	}

	var decoded map[string]interface{}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decoding JSON output: %v\noutput=%s", err, out)
	}
	if decoded["valid"] != false {
		t.Fatalf("valid = %v, want false", decoded["valid"])
	}
	if decoded["success"] != false {
		t.Fatalf("success = %v, want false", decoded["success"])
	}
	if decoded["id"] != checkpointID {
		t.Fatalf("id = %v, want %s", decoded["id"], checkpointID)
	}
}

func TestVerifyAllCheckpoints_JSONReturnsErrorForInvalidCheckpoint(t *testing.T) {
	tmpDir := t.TempDir()
	storage := &checkpoint.Storage{BaseDir: tmpDir}

	sessionName := "verify-all-invalid-session"
	valid := &checkpoint.Checkpoint{
		Version:     checkpoint.CurrentVersion,
		ID:          "20251210-120100-valid",
		Name:        "valid",
		SessionName: sessionName,
		CreatedAt:   time.Now(),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%0", Index: 0}},
		},
		PaneCount: 1,
	}
	if err := storage.Save(valid); err != nil {
		t.Fatalf("Save(valid): %v", err)
	}

	invalidID := "20251210-120000-broken"
	cpDir := filepath.Join(tmpDir, sessionName, invalidID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	oldJSONOutput := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = oldJSONOutput })

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(): %v", err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	callErr := verifyAllCheckpoints(storage, sessionName)
	if err := w.Close(); err != nil {
		t.Fatalf("stdout close: %v", err)
	}
	if callErr == nil {
		t.Fatal("verifyAllCheckpoints() error = nil, want verification failure")
	}
	if !errors.Is(callErr, errJSONFailure) {
		t.Fatalf("verifyAllCheckpoints() error = %v, want errJSONFailure", callErr)
	}
	if !strings.Contains(callErr.Error(), "1 checkpoint(s) failed verification") {
		t.Fatalf("verifyAllCheckpoints() error = %v, want verification failure count", callErr)
	}

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading stdout: %v", err)
	}

	var decoded map[string]interface{}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decoding JSON output: %v\noutput=%s", err, out)
	}
	if decoded["valid_count"] != float64(1) {
		t.Fatalf("valid_count = %v, want 1", decoded["valid_count"])
	}
	if decoded["success"] != false {
		t.Fatalf("success = %v, want false", decoded["success"])
	}
	if decoded["total_count"] != float64(2) {
		t.Fatalf("total_count = %v, want 2", decoded["total_count"])
	}
}

func TestCheckpointExportCmd_InvalidCheckpointReportsLoadFailure(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	storage := checkpoint.NewStorage()
	sessionName := "export-invalid-session"
	checkpointID := "20251210-120000-broken"
	cpDir := filepath.Join(storage.BaseDir, sessionName, checkpointID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("failed to create checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("failed to write invalid metadata: %v", err)
	}

	cmd := newCheckpointExportCmd()
	outputPath := filepath.Join(t.TempDir(), "checkpoint.tar.gz")
	cmd.SetArgs([]string{sessionName, checkpointID, "--output", outputPath})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("Execute() error = nil, want load failure for invalid checkpoint")
	}
	if !strings.Contains(err.Error(), "loading checkpoint:") {
		t.Fatalf("Execute() error = %v, want load failure context", err)
	}
	if strings.Contains(err.Error(), "checkpoint not found") {
		t.Fatalf("Execute() error = %v, want invalid checkpoint to be distinguished from not found", err)
	}
}

// listCheckpointSessionsWithDir is a helper for testing that accepts a custom directory.
func listCheckpointSessionsWithDir(baseDir string) ([]string, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var sessions []string
	for _, entry := range entries {
		if entry.IsDir() {
			sessions = append(sessions, entry.Name())
		}
	}
	return sessions, nil
}

func TestCheckpointRestoreCmdArgs(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointRestoreCmd()

	if err := cmd.Args(cmd, []string{"myproject"}); err != nil {
		t.Errorf("Args(1 arg) returned error: %v", err)
	}
	if err := cmd.Args(cmd, []string{"myproject", "last"}); err != nil {
		t.Errorf("Args(2 args) returned error: %v", err)
	}
	if err := cmd.Args(cmd, []string{}); err == nil {
		t.Error("Args(0 args) = nil, want error")
	}
	if err := cmd.Args(cmd, []string{"myproject", "last", "extra"}); err == nil {
		t.Error("Args(3 args) = nil, want error")
	}
}

func TestCheckpointCmdJSONOutput(t *testing.T) {
	t.Parallel()
	// Test that JSON output produces valid JSON structure
	tmpDir, err := os.MkdirTemp("", "ntm-cli-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Simulate what JSON output would look like
	result := map[string]interface{}{
		"session":          "test-session",
		"panes_restored":   2,
		"context_injected": false,
		"dry_run":          true,
		"warnings":         []string{"test warning"},
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(result); err != nil {
		t.Fatalf("JSON encode error: %v", err)
	}

	// Verify it decodes back correctly
	var decoded map[string]interface{}
	if err := json.NewDecoder(&buf).Decode(&decoded); err != nil {
		t.Fatalf("JSON decode error: %v", err)
	}

	if decoded["session"] != "test-session" {
		t.Errorf("session = %v, want test-session", decoded["session"])
	}
	if decoded["panes_restored"] != float64(2) {
		t.Errorf("panes_restored = %v, want 2", decoded["panes_restored"])
	}
}

func TestCheckpointSaveCmdFlags(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointSaveCmd()

	// Verify default values
	scrollback := cmd.Flags().Lookup("scrollback")
	if scrollback.DefValue != "1000" {
		t.Errorf("scrollback default = %s, want 1000", scrollback.DefValue)
	}

	noGit := cmd.Flags().Lookup("no-git")
	if noGit.DefValue != "false" {
		t.Errorf("no-git default = %s, want false", noGit.DefValue)
	}
}

func TestCheckpointRestoreCmdFlags(t *testing.T) {
	t.Parallel()
	cmd := newCheckpointRestoreCmd()

	flags := []string{
		"force",
		"attach",
		"skip-git-check",
		"inject-context",
		"dry-run",
		"directory",
		"scrollback",
	}
	for _, flag := range flags {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("missing flag: %s", flag)
		}
	}

	scrollback := cmd.Flags().Lookup("scrollback")
	if scrollback.DefValue != "0" {
		t.Errorf("scrollback default = %s, want 0", scrollback.DefValue)
	}
}

func TestCheckpointRestoreCmd_InvalidCheckpointReportsLoadFailure(t *testing.T) {
	resetFlags()
	t.Cleanup(resetFlags)

	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	storage := checkpoint.NewStorage()
	sessionName := "restore-invalid"
	checkpointID := "broken-restore"
	cpDir := filepath.Join(storage.BaseDir, sessionName, checkpointID)
	if err := os.MkdirAll(cpDir, 0o755); err != nil {
		t.Fatalf("mkdir checkpoint dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, "metadata.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	cmd := newCheckpointRestoreCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{sessionName, checkpointID, "--dry-run"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("Execute() error = nil, want load failure")
	}
	if !strings.Contains(err.Error(), "loading checkpoint:") {
		t.Fatalf("error = %q, want loading checkpoint context", err)
	}
	if strings.Contains(err.Error(), "finding checkpoint: no checkpoint found matching") {
		t.Fatalf("error = %q, want exact invalid checkpoint load failure", err)
	}
}

func checkpointRestoreCommandFixture(t *testing.T, paneCount int) (*checkpoint.Checkpoint, string, string) {
	t.Helper()
	resetFlags()
	t.Cleanup(resetFlags)
	jsonOutput = true
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	logPath, readyPath := filepath.Join(dir, "calls"), filepath.Join(dir, "ready")
	t.Setenv("NTM_CLI_RESTORE_LOG", logPath)
	t.Setenv("NTM_CLI_RESTORE_READY", readyPath)
	t.Setenv("NTM_CLI_RESTORE_BLOCK", "")
	bin := filepath.Join(dir, "tmux")
	const script = `#!/bin/sh
printf '%s\n' "$*" >> "$NTM_CLI_RESTORE_LOG"
if [ "$1" = "$NTM_CLI_RESTORE_BLOCK" ]; then
  echo ready > "$NTM_CLI_RESTORE_READY"
  exec sleep 30
fi
case "$1" in
  has-session) echo "can't find session" >&2; exit 1 ;;
  list-windows) echo 0 ;;
  list-panes) echo "%0_NTM_SEP_0_NTM_SEP__NTM_SEP_${NTM_CLI_RESTORE_PANE_CMD:-bash}_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_user_NTM_SEP__NTM_SEP__NTM_SEP_0" ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", bin)
	old := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = old })
	cp := &checkpoint.Checkpoint{
		Version: 1, ID: "cp-restore-cli", Name: "recovery", SessionName: "restore-source",
		WorkingDir: t.TempDir(), CreatedAt: time.Now(), PaneCount: paneCount,
	}
	for i := 0; i < paneCount; i++ {
		cp.Session.Panes = append(cp.Session.Panes, checkpoint.PaneState{Index: i, AgentType: "user"})
	}
	if err := checkpoint.NewStorage().Save(cp); err != nil {
		t.Fatal(err)
	}
	return cp, logPath, readyPath
}

func TestCheckpointRestoreCmd_TargetSessionPreservesSource(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	cp, logPath, _ := checkpointRestoreCommandFixture(t, 1)
	cmd := newCheckpointRestoreCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{cp.SessionName, cp.ID, "--as", "restore-copy", "--skip-git-check"})
	out, err := captureStdout(t, cmd.Execute)
	if err != nil {
		t.Fatalf("restore failed: %v; output=%s", err, out)
	}
	var result map[string]interface{}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	if result["success"] != true || result["session"] != "restore-copy" || result["source_session"] != cp.SessionName || result["panes_restored"] != float64(1) {
		t.Fatalf("incorrect restore result: %#v", result)
	}
	stored, err := checkpoint.NewStorage().Load(cp.SessionName, cp.ID)
	if err != nil || stored.SessionName != cp.SessionName {
		t.Fatalf("source checkpoint changed: %#v, %v", stored, err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "new-session -d -s restore-copy") || strings.Contains(string(calls), "kill-session") {
		t.Fatalf("restore targeted wrong session: %s", calls)
	}
}

func TestCheckpointRestoreCmd_CancellationRetainsPartialProgress(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	cp, logPath, readyPath := checkpointRestoreCommandFixture(t, 2)
	t.Setenv("NTM_CLI_RESTORE_BLOCK", "split-window")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := newCheckpointRestoreCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{cp.SessionName, cp.ID, "--as", "restore-copy", "--skip-git-check"})
	type outcome struct {
		output string
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		out, err := captureStdout(t, func() error { return cmd.ExecuteContext(ctx) })
		done <- outcome{out, err}
	}()
	defer func() { cancel() }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		select {
		case got := <-done:
			t.Fatalf("restore returned before blocking: %v; %s", got.err, got.output)
		case <-deadline:
			cancel()
			<-done
			t.Fatal("restore did not reach split-window")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancellation error lost: %v; %s", got.err, got.output)
		}
		var result map[string]interface{}
		if err := json.Unmarshal([]byte(got.output), &result); err != nil {
			t.Fatal(err)
		}
		if result["success"] != false || result["session"] != "restore-copy" || result["stage"] != "restoring_layout" || result["panes_restored"] != float64(1) || result["interrupted"] != true {
			t.Fatalf("partial recovery evidence lost: %#v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop the in-flight restore")
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "kill-session") || strings.Contains(string(calls), "respawn-pane") {
		t.Fatalf("cancellation caused further mutations: %s", calls)
	}
}

func TestCheckpointRestoreCmd_AllowDegradedContextFlag(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	cp, logPath, _ := checkpointRestoreCommandFixture(t, 1)
	t.Setenv("NTM_CLI_RESTORE_PANE_CMD", "claude")
	storage := checkpoint.NewStorage()
	// Record an expected pane scrollback in the checkpoint metadata and manifest,
	// then corrupt its existence by saving with an intact pane scrollback and
	// replacing metadata to point at a missing pane scrollback artifact.
	cp.Session.Panes[0].ScrollbackFile = "panes/pane__0.txt"
	cp.Session.Panes[0].ScrollbackLines = 1
	if err := storage.Save(cp); err == nil {
		t.Fatal("expected Save to fail when declared scrollback file is missing")
	}
	// Save a valid checkpoint first, then declare a second pane with an unrecorded
	// missing scrollback artifact and re-seal metadata with missing artifact entry.
	cp.Session.Panes[0].ScrollbackFile = ""
	cp.Session.Panes[0].ScrollbackLines = 0
	if err := storage.Save(cp); err != nil {
		t.Fatalf("save base checkpoint: %v", err)
	}
	cpDir := storage.CheckpointDir(cp.SessionName, cp.ID)
	metaPath := filepath.Join(cpDir, checkpoint.MetadataFile)
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	var persisted checkpoint.Checkpoint
	if err := json.Unmarshal(rawMeta, &persisted); err != nil {
		t.Fatalf("unmarshal metadata: %v", err)
	}
	persisted.Session.Panes[0].AgentType = "cc"
	persisted.Session.Panes[0].Command = "claude"
	persisted.Session.Panes[0].ScrollbackFile = "panes/pane__0.txt"
	persisted.Session.Panes[0].ScrollbackLines = 3
	updatedSession, err := json.MarshalIndent(persisted.Session, "", "  ")
	if err != nil {
		t.Fatalf("marshal session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cpDir, checkpoint.SessionFile), updatedSession, 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}
	persisted.ArtifactIntegrity.Files["panes/pane__0.txt"] = checkpoint.ArtifactChecksum{
		SHA256:    strings.Repeat("a", 64),
		SizeBytes: 12,
	}
	updatedMeta, err := json.MarshalIndent(&persisted, "", "  ")
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if err := os.WriteFile(metaPath, updatedMeta, 0o600); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	// Default restore (even with --force) must fail closed at validating before tmux mutations.
	cmd := newCheckpointRestoreCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{cp.SessionName, cp.ID, "--as", "restore-strict", "--skip-git-check", "--inject-context", "--force"})
	strictOut, strictErr := captureStdout(t, cmd.Execute)
	if !errors.Is(strictErr, checkpoint.ErrArtifactIntegrity) {
		t.Fatalf("strict restore err = %v, want ErrArtifactIntegrity; output=%s", strictErr, strictOut)
	}
	if calls, readErr := os.ReadFile(logPath); readErr == nil && strings.Contains(string(calls), "new-session") {
		t.Fatalf("strict restore mutated tmux before artifact integrity failure: %s", calls)
	}

	// Explicit --allow-degraded-context permits missing pane scrollback during preflight
	// and reports the missing context delivery at injecting_context.
	cmdDegraded := newCheckpointRestoreCmd()
	cmdDegraded.SetOut(io.Discard)
	cmdDegraded.SetErr(io.Discard)
	cmdDegraded.SetArgs([]string{cp.SessionName, cp.ID, "--as", "restore-degraded", "--skip-git-check", "--inject-context", "--allow-degraded-context"})
	degOut, degErr := captureStdout(t, cmdDegraded.Execute)
	if degErr == nil || errors.Is(degErr, checkpoint.ErrArtifactIntegrity) {
		t.Fatalf("degraded restore err = %v, want non-integrity context delivery error; output=%s", degErr, degOut)
	}
	var degPayload map[string]interface{}
	if err := json.Unmarshal([]byte(degOut), &degPayload); err != nil {
		t.Fatalf("unmarshal degraded output: %v (%s)", err, degOut)
	}
	if degPayload["stage"] != "injecting_context" || degPayload["panes_restored"] != float64(1) {
		t.Fatalf("unexpected degraded restore payload: %#v", degPayload)
	}
}

// TestCheckpointSaveWithoutTerminalContents covers ntm#406: `checkpoint save
// --no-scrollback` (or --scrollback=0) must not read or store any terminal
// contents, not even the visible screen, and the checkpoint must still verify
// and restore its layout.
func TestCheckpointSaveWithoutTerminalContents(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	for _, flags := range [][]string{{"--no-scrollback"}, {"--scrollback=0"}} {
		t.Run(flags[0], func(t *testing.T) {
			resetFlags()
			t.Cleanup(resetFlags)
			jsonOutput = true
			home := t.TempDir()
			t.Setenv("HOME", home)
			dir := t.TempDir()
			logPath := filepath.Join(dir, "calls")
			t.Setenv("NTM_CLI_SAVE_LOG", logPath)
			t.Setenv("NTM_CLI_SAVE_WORKDIR", t.TempDir())
			const marker = "SAVE-MARKER-406"
			// The source session exists and its pane would print the marker if
			// captured; the restore target does not exist yet.
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$NTM_CLI_SAVE_LOG"
case "$1" in
  has-session) case "$*" in *nosb-source*) exit 0 ;; *) echo "can't find session" >&2; exit 1 ;; esac ;;
  list-sessions) printf 'nosb-source_NTM_SEP_1_NTM_SEP_0_NTM_SEP_1700000000\n' ;;
  display-message)
    case "$*" in
      *pane_current_path*) echo "$NTM_CLI_SAVE_WORKDIR" ;;
      *pane_current_command*) echo bash ;;
      *pane_id*) echo %7 ;;
      *window_layout*) echo "b25d,80x24,0,0,7" ;;
      *) echo "[]" ;;
    esac ;;
  list-windows) echo 0 ;;
  list-panes) echo "%7_NTM_SEP_0_NTM_SEP_nosb-source__user_1_NTM_SEP_bash_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_user_NTM_SEP__NTM_SEP__NTM_SEP_0" ;;
  capture-pane) echo "` + marker + `" ;;
esac
`
			bin := filepath.Join(dir, "tmux")
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", bin)
			old := tmux.DefaultClient
			tmux.DefaultClient = tmux.NewClient("")
			t.Cleanup(func() { tmux.DefaultClient = old })

			save := newCheckpointSaveCmd()
			save.SetOut(io.Discard)
			save.SetErr(io.Discard)
			save.SetArgs(append([]string{"nosb-source", "--no-git"}, flags...))
			out, err := captureStdout(t, save.Execute)
			if err != nil {
				t.Fatalf("save: %v; output=%s", err, out)
			}
			var saved struct {
				ID              string `json:"id"`
				ScrollbackSaved bool   `json:"scrollback_saved"`
				PaneCount       int    `json:"pane_count"`
			}
			if err := json.Unmarshal([]byte(out), &saved); err != nil || saved.ID == "" || saved.ScrollbackSaved || saved.PaneCount != 1 {
				t.Fatalf("save output = %s (%v), want one pane and scrollback_saved=false", out, err)
			}
			if calls, _ := os.ReadFile(logPath); strings.Contains(string(calls), "capture-pane") {
				t.Fatalf("save read terminal contents:\n%s", calls)
			}
			storage := checkpoint.NewStorage()
			cpDir := storage.CheckpointDir("nosb-source", saved.ID)
			walkErr := filepath.WalkDir(cpDir, func(path string, entry os.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					return readErr
				}
				if strings.Contains(string(data), marker) {
					t.Errorf("terminal contents stored in %s", path)
				}
				return nil
			})
			if walkErr != nil {
				t.Fatal(walkErr)
			}
			cp, err := storage.Load("nosb-source", saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			if pane := cp.Session.Panes[0]; pane.ScrollbackFile != "" || pane.Scrollback == nil || !pane.Scrollback.Skipped || pane.Scrollback.Degraded {
				t.Fatalf("pane scrollback record = %+v / %+v, want skipped by request, not degraded", pane, pane.Scrollback)
			}

			verify := newCheckpointVerifyCmd()
			verify.SetOut(io.Discard)
			verify.SetErr(io.Discard)
			verify.SetArgs([]string{"nosb-source", saved.ID})
			if out, err := captureStdout(t, verify.Execute); err != nil {
				t.Fatalf("verify: %v; output=%s", err, out)
			}

			restore := newCheckpointRestoreCmd()
			restore.SetOut(io.Discard)
			restore.SetErr(io.Discard)
			restore.SetArgs([]string{"nosb-source", saved.ID, "--as", "nosb-copy", "--skip-git-check"})
			restoreOut, err := captureStdout(t, restore.Execute)
			if err != nil {
				t.Fatalf("restore: %v; output=%s", err, restoreOut)
			}
			var restored map[string]interface{}
			if err := json.Unmarshal([]byte(restoreOut), &restored); err != nil || restored["success"] != true || restored["panes_restored"] != float64(1) {
				t.Fatalf("restore output = %s (%v), want one pane restored", restoreOut, err)
			}
		})
	}
}

func TestCheckpointListCmd_Flat(t *testing.T) {
	resetFlags()
	t.Cleanup(resetFlags)

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	storage := checkpoint.NewStorage()
	cp1 := &checkpoint.Checkpoint{
		Version:     checkpoint.CurrentVersion,
		ID:          "20251210-100000-alpha",
		Name:        "alpha-snap",
		SessionName: "proj-alpha",
		CreatedAt:   time.Date(2025, 12, 10, 10, 0, 0, 0, time.UTC),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%0", Index: 0}},
		},
		PaneCount: 1,
	}
	cp2 := &checkpoint.Checkpoint{
		Version:     checkpoint.CurrentVersion,
		ID:          "20251210-120000-beta",
		Name:        "beta-snap",
		SessionName: "proj-beta",
		CreatedAt:   time.Date(2025, 12, 10, 12, 0, 0, 0, time.UTC),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%1", Index: 0}},
		},
		PaneCount: 1,
	}
	if err := storage.Save(cp1); err != nil {
		t.Fatalf("Save(cp1): %v", err)
	}
	if err := storage.Save(cp2); err != nil {
		t.Fatalf("Save(cp2): %v", err)
	}

	// Human-readable --flat output includes Summary() and chronological ordering
	cmd := newCheckpointListCmd()
	cmd.SetArgs([]string{"--flat"})
	textOut, err := captureStdout(t, cmd.Execute)
	if err != nil {
		t.Fatalf("checkpoint list --flat error: %v", err)
	}
	if !strings.Contains(textOut, cp2.Summary()) || !strings.Contains(textOut, cp1.Summary()) {
		t.Fatalf("expected flat output to contain summaries %q and %q, got:\n%s", cp2.Summary(), cp1.Summary(), textOut)
	}
	if strings.Index(textOut, cp2.ID) > strings.Index(textOut, cp1.ID) {
		t.Fatalf("expected newer checkpoint %s before older %s in:\n%s", cp2.ID, cp1.ID, textOut)
	}

	// JSON --flat output with --limit=1 pagination
	jsonOutput = true
	cmdJSON := newCheckpointListCmd()
	cmdJSON.SetArgs([]string{"--flat", "--limit=1"})
	rawJSON, err := captureStdout(t, cmdJSON.Execute)
	if err != nil {
		t.Fatalf("checkpoint list --flat --json error: %v", err)
	}
	var flatOut CheckpointFlatListOutput
	if err := json.Unmarshal([]byte(rawJSON), &flatOut); err != nil {
		t.Fatalf("unmarshal flat JSON: %v\nraw=%s", err, rawJSON)
	}
	if !flatOut.Success || flatOut.TotalMatches != 2 || flatOut.Count != 1 || !flatOut.HasMore {
		t.Fatalf("unexpected flat JSON pagination: %+v", flatOut)
	}
	if len(flatOut.Checkpoints) != 1 || flatOut.Checkpoints[0].ID != cp2.ID {
		t.Fatalf("expected newest checkpoint %s first, got %+v", cp2.ID, flatOut.Checkpoints)
	}
}

func TestCheckpointShowCmd_SummaryDirectoryAndExists(t *testing.T) {
	resetFlags()
	t.Cleanup(resetFlags)

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	storage := checkpoint.NewStorage()
	cp := &checkpoint.Checkpoint{
		Version:     checkpoint.CurrentVersion,
		ID:          "20251210-140000-show",
		Name:        "pre-release",
		SessionName: "show-proj",
		WorkingDir:  "/tmp/work",
		CreatedAt:   time.Date(2025, 12, 10, 14, 0, 0, 0, time.UTC),
		Session: checkpoint.SessionState{
			Panes: []checkpoint.PaneState{{ID: "%0", Index: 0, Title: "main", AgentType: "cc"}},
		},
		PaneCount: 1,
	}
	if err := storage.Save(cp); err != nil {
		t.Fatalf("Save(cp): %v", err)
	}

	cmd := newCheckpointShowCmd()
	cmd.SetArgs([]string{cp.SessionName, cp.ID})
	out, err := captureStdout(t, cmd.Execute)
	if err != nil {
		t.Fatalf("checkpoint show error: %v", err)
	}
	wantDir := storage.CheckpointDir(cp.SessionName, cp.ID)
	if !strings.Contains(out, "Summary: "+cp.Summary()) {
		t.Fatalf("expected Summary %q in output:\n%s", cp.Summary(), out)
	}
	if !strings.Contains(out, "Directory: "+wantDir) {
		t.Fatalf("expected Directory %q in output:\n%s", wantDir, out)
	}

	// Missing checkpoint reports not found via Exists/HasCheckpointPath
	cmdMissing := newCheckpointShowCmd()
	cmdMissing.SetArgs([]string{cp.SessionName, "20251210-999999-missing"})
	if _, err := captureStdout(t, cmdMissing.Execute); err == nil || !strings.Contains(err.Error(), "checkpoint not found") {
		t.Fatalf("expected checkpoint not found error, got: %v", err)
	}
}
