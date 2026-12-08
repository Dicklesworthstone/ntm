package checkpoint

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// ntm#310: `display-message -p -t =session '#{pane_current_path}'` exits 0 with
// empty output (tmux 3.4, 3.6a), so checkpoints silently recorded an empty
// working_dir and skipped Git capture with clean-looking defaults. These tests
// pin both layers: the tmux target form and the resulting checkpoint fields.

func realPath(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	return resolved
}

func newIsolatedTmuxSession(t *testing.T, prefix, workDir string) string {
	t.Helper()
	sessionName := prefix + time.Now().Format("150405000000")
	if err := tmux.CreateSession(sessionName, workDir); err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	t.Cleanup(func() {
		if tmux.SessionExists(sessionName) {
			_ = tmux.DefaultClient.KillSession(sessionName)
		}
	})
	// Wait for tmux's forked pane process to complete chdir(workDir)+exec(shell)
	// so raw #{pane_current_path} probes do not observe the server's pre-chdir cwd.
	target := tmux.SessionPaneTarget(sessionName)
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		cmdOut, err := tmux.DefaultClient.Run("display-message", "-p", "-t", target, "#{pane_current_command}")
		if err != nil {
			break
		}
		cmd := strings.TrimSpace(cmdOut)
		if cmd != "tmux" && !strings.HasPrefix(cmd, "tmux:") && !strings.HasPrefix(cmd, "tmux ") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return sessionName
}

func initGitRepoWithCommit(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("test\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "initial")
}

func TestGetSessionDir_UsesPaneQualifiedExactTarget(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	workDir := realPath(t, t.TempDir())
	sessionName := newIsolatedTmuxSession(t, "cpdir-", workDir)

	// Document the tmux behaviour the fix works around: the bare exact
	// session target answers a pane format with nothing. Not asserted, a
	// future tmux may fix it; the pane-qualified form is the contract.
	bare, bareErr := tmux.DefaultClient.Run("display-message", "-p", "-t", tmux.TargetSession(sessionName), "#{pane_current_path}")
	t.Logf("bare =session target: out=%q err=%v", strings.TrimSpace(bare), bareErr)

	qualified, err := tmux.DefaultClient.Run("display-message", "-p", "-t", tmux.SessionPaneTarget(sessionName), "#{pane_current_path}")
	if err != nil {
		t.Fatalf("display-message with pane-qualified target: %v", err)
	}
	if got := realPath(t, strings.TrimSpace(qualified)); got != workDir {
		t.Fatalf("pane-qualified target path = %q, want %q", got, workDir)
	}

	dir, err := NewCapturer().getSessionDir(sessionName)
	if err != nil {
		t.Fatalf("getSessionDir: %v", err)
	}
	if got := realPath(t, dir); got != workDir {
		t.Fatalf("getSessionDir = %q, want %q", got, workDir)
	}

	// Exact matching is preserved: a session whose name merely extends this
	// one must not be selected by prefix.
	longer := newIsolatedTmuxSession(t, sessionName+"-x", t.TempDir())
	dir, err = NewCapturer().getSessionDir(sessionName)
	if err != nil {
		t.Fatalf("getSessionDir with sibling %q present: %v", longer, err)
	}
	if got := realPath(t, dir); got != workDir {
		t.Fatalf("getSessionDir resolved to %q with sibling session present, want %q", got, workDir)
	}

	// A session that does not exist is an error, not an empty path.
	if _, err := NewCapturer().getSessionDir(sessionName + "-missing"); err == nil {
		t.Fatal("getSessionDir on a missing session returned no error")
	}
}

func TestGetSessionDir_FollowsCurrentWindow(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	firstDir := realPath(t, t.TempDir())
	secondDir := realPath(t, t.TempDir())
	sessionName := newIsolatedTmuxSession(t, "cpwin-", firstDir)

	if err := tmux.DefaultClient.RunSilent("new-window", "-t", tmux.SessionOptionTarget(sessionName), "-c", secondDir); err != nil {
		t.Fatalf("new-window failed: %v", err)
	}
	dir, err := NewCapturer().getSessionDir(sessionName)
	if err != nil {
		t.Fatalf("getSessionDir: %v", err)
	}
	if got := realPath(t, dir); got != secondDir {
		t.Fatalf("getSessionDir after new-window = %q, want current window dir %q", got, secondDir)
	}
}

func TestCheckpointWorkingDirectoriesAcrossWindowsAndGitWorktrees(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	root := realPath(t, t.TempDir())
	initGitRepoWithCommit(t, root)
	worktree := filepath.Join(realPath(t, t.TempDir()), "agent-worktree")
	gitSnapshotTestCommand(t, root, "worktree", "add", "--detach", worktree, "HEAD")
	nested := filepath.Join(root, "nested-project")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	source := newIsolatedTmuxSession(t, "cpworktrees-", root)
	if _, err := tmux.DefaultClient.Run("split-window", "-t", tmux.SessionPaneTarget(source), "-c", worktree); err != nil {
		t.Fatalf("split worktree pane: %v", err)
	}
	if err := tmux.DefaultClient.RunSilent("new-window", "-t", tmux.SessionOptionTarget(source), "-c", nested); err != nil {
		t.Fatalf("new project window: %v", err)
	}
	storage := NewStorageWithDir(t.TempDir())
	cp, err := NewCapturerWithStorage(storage).Create(source, "worktree-round-trip", WithGitCapture(false), WithScrollbackLines(10), func(opts *checkpointOptions) {
		opts.captureAssignments = false
		opts.captureBVSnapshot = false
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	loaded, err := storage.Load(source, cp.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	saved := sortedCheckpointPanes(loaded.Session.Panes)
	if len(saved) != 3 || realPath(t, saved[0].WorkingDir) != root || realPath(t, saved[1].WorkingDir) != worktree || realPath(t, saved[2].WorkingDir) != nested {
		t.Fatalf("capture lost independent window/worktree cwd: %+v", saved)
	}
	destination := source + "-copy"
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(destination) })
	result, err := NewRestorerWithStorage(storage).RestoreFromCheckpointContext(t.Context(), loaded, RestoreOptions{
		TargetSession: destination, SkipGitCheck: true,
	})
	if err != nil || result == nil || result.Stage != "completed" || result.PanesRestored != 3 {
		t.Fatalf("restore: %+v, %v", result, err)
	}
	panes, err := tmux.GetPanes(destination)
	if err != nil || len(panes) != 3 {
		t.Fatalf("restored topology: %+v, %v", panes, err)
	}
	for _, pane := range panes {
		var expected string
		for _, original := range saved {
			if original.Index == pane.Index && original.WindowIndex == pane.WindowIndex {
				expected = original.WorkingDir
				break
			}
		}
		directory, err := NewCapturer().getPaneDir(pane.ID)
		if err != nil || expected == "" || realPath(t, directory) != realPath(t, expected) {
			t.Fatalf("restored pane %d.%d cwd = %q, want %q: %v", pane.WindowIndex, pane.Index, directory, expected, err)
		}
	}
}

func TestCapturer_Create_CapturesGitStateFromSessionDir(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	repoDir := realPath(t, t.TempDir())
	initGitRepoWithCommit(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("modified\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	if err := os.Mkdir(filepath.Join(repoDir, "untracked"), 0o755); err != nil {
		t.Fatalf("mkdir untracked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "untracked", "new.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}

	sessionName := newIsolatedTmuxSession(t, "cpgit-", repoDir)
	capturer := NewCapturerWithStorage(NewStorageWithDir(t.TempDir()))

	cp, err := capturer.Create(sessionName, "git-state", WithScrollbackLines(10))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := realPath(t, cp.WorkingDir); got != repoDir {
		t.Fatalf("WorkingDir = %q, want %q", got, repoDir)
	}
	if cp.WorkingDirError != "" {
		t.Fatalf("WorkingDirError = %q, want empty", cp.WorkingDirError)
	}
	if !cp.Git.Captured || !cp.Git.HasState() || cp.Git.Unavailable() {
		t.Fatalf("git state not marked captured: %+v", cp.Git)
	}
	if cp.Git.SkipReason != "" {
		t.Fatalf("SkipReason = %q, want empty", cp.Git.SkipReason)
	}
	if cp.Git.Branch == "" || cp.Git.Commit == "" {
		t.Fatalf("branch/commit empty: %+v", cp.Git)
	}
	if !cp.Git.IsDirty || cp.Git.UnstagedCount != 1 || cp.Git.UntrackedCount != 1 {
		t.Fatalf("dirty counts = dirty:%v staged:%d unstaged:%d untracked:%d, want dirty with 1 unstaged and 1 untracked",
			cp.Git.IsDirty, cp.Git.StagedCount, cp.Git.UnstagedCount, cp.Git.UntrackedCount)
	}
	if cp.Git.PatchFile == "" {
		t.Fatal("dirty tracked change did not produce a patch file")
	}
	if reason := DescribeGitUnavailable(cp); reason != "" {
		t.Fatalf("DescribeGitUnavailable = %q, want empty for captured state", reason)
	}
}

func TestCapturer_Create_GitDisabledIsRecorded(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	repoDir := realPath(t, t.TempDir())
	initGitRepoWithCommit(t, repoDir)
	sessionName := newIsolatedTmuxSession(t, "cpnogit-", repoDir)
	capturer := NewCapturerWithStorage(NewStorageWithDir(t.TempDir()))

	cp, err := capturer.Create(sessionName, "no-git", WithGitCapture(false), WithScrollbackLines(10))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if cp.Git.HasState() || !cp.Git.Unavailable() || cp.Git.SkipReason != GitSkipDisabled {
		t.Fatalf("git state = %+v, want unavailable with reason %q", cp.Git, GitSkipDisabled)
	}
}

func TestGitStateNotCaptured(t *testing.T) {
	if got := gitStateNotCaptured(true, nil); got != (GitState{}) {
		t.Fatalf("enabled with resolved dir = %+v, want zero value awaiting capture", got)
	}
	if got := gitStateNotCaptured(false, nil); got.SkipReason != GitSkipDisabled || got.Captured {
		t.Fatalf("disabled = %+v, want %q", got, GitSkipDisabled)
	}
	got := gitStateNotCaptured(true, os.ErrNotExist)
	if got.SkipReason != GitSkipWorkingDirUnavailable || got.SkipDetail != os.ErrNotExist.Error() || got.Captured {
		t.Fatalf("unresolved dir = %+v, want %q with detail", got, GitSkipWorkingDirUnavailable)
	}
	if !got.Unavailable() || got.HasState() {
		t.Fatalf("unresolved dir state must read as unavailable: %+v", got)
	}
}

func TestCaptureGitState_NonRepositoryIsMarkedSkipped(t *testing.T) {
	c := NewCapturerWithStorage(NewStorageWithDir(t.TempDir()))
	state, err := c.captureGitState(t.TempDir(), "session", "chk-1", false)
	if err != nil {
		t.Fatalf("captureGitState on plain dir: %v", err)
	}
	if state.Captured || state.SkipReason != GitSkipNotRepository || state.HasState() {
		t.Fatalf("plain dir state = %+v, want skip reason %q", state, GitSkipNotRepository)
	}
}

func TestCaptureGitState_RepositoryIsMarkedCaptured(t *testing.T) {
	repoDir := t.TempDir()
	initGitRepoWithCommit(t, repoDir)
	c := NewCapturerWithStorage(NewStorageWithDir(t.TempDir()))
	state, err := c.captureGitState(repoDir, "session", "chk-1", false)
	if err != nil {
		t.Fatalf("captureGitState: %v", err)
	}
	if !state.Captured || state.SkipReason != "" || !state.HasState() || state.Unavailable() {
		t.Fatalf("repo state = %+v, want captured", state)
	}
}

// Checkpoints written before `captured` existed must keep reading as real git
// state, and their clean zero values must not be reported as unavailable.
func TestGitState_LegacyJSONWithoutCapturedFlag(t *testing.T) {
	var legacy GitState
	if err := json.Unmarshal([]byte(`{"branch":"main","commit":"abc123","is_dirty":false,"staged_count":0,"unstaged_count":0,"untracked_count":0}`), &legacy); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	if !legacy.HasState() || legacy.Unavailable() {
		t.Fatalf("legacy state with branch must count as captured: %+v", legacy)
	}

	var legacyEmpty GitState
	if err := json.Unmarshal([]byte(`{"branch":"","commit":"","is_dirty":false,"staged_count":0,"unstaged_count":0,"untracked_count":0}`), &legacyEmpty); err != nil {
		t.Fatalf("unmarshal legacy empty: %v", err)
	}
	if legacyEmpty.HasState() || legacyEmpty.Unavailable() {
		t.Fatalf("legacy empty state is undeclared, neither captured nor unavailable: %+v", legacyEmpty)
	}

	var skipped GitState
	if err := json.Unmarshal([]byte(`{"captured":false,"skip_reason":"working_dir_unavailable","skip_detail":"tmux reported no current path","branch":"","commit":""}`), &skipped); err != nil {
		t.Fatalf("unmarshal skipped: %v", err)
	}
	if skipped.HasState() || !skipped.Unavailable() {
		t.Fatalf("skipped state must read as unavailable: %+v", skipped)
	}
}

func TestDescribeGitUnavailable(t *testing.T) {
	if got := DescribeGitUnavailable(nil); got != "" {
		t.Fatalf("nil checkpoint = %q, want empty", got)
	}
	cp := &Checkpoint{
		WorkingDirError: "tmux reported no current path for the active pane of session s",
		Git:             GitState{SkipReason: GitSkipWorkingDirUnavailable, SkipDetail: "tmux reported no current path for the active pane of session s"},
	}
	want := GitSkipWorkingDirUnavailable + ": " + cp.WorkingDirError
	if got := DescribeGitUnavailable(cp); got != want {
		t.Fatalf("working dir unavailable = %q, want %q", got, want)
	}
	failed := &Checkpoint{Git: GitState{SkipReason: GitSkipCaptureFailed, SkipDetail: "getting git branch: boom"}}
	if got := DescribeGitUnavailable(failed); got != "capture_failed (getting git branch: boom)" {
		t.Fatalf("capture failed = %q", got)
	}
	captured := &Checkpoint{Git: GitState{Captured: true, Branch: "main", Commit: "abc"}}
	if got := DescribeGitUnavailable(captured); got != "" {
		t.Fatalf("captured = %q, want empty", got)
	}
}

func TestIntegrity_ReportsGitSkipReason(t *testing.T) {
	storage := NewStorageWithDir(t.TempDir())
	cp := &Checkpoint{
		Version:         CurrentVersion,
		ID:              GenerateID("skip"),
		Name:            "skip",
		SessionName:     "sess",
		CreatedAt:       time.Now(),
		WorkingDirError: "tmux reported no current path",
		Git:             GitState{SkipReason: GitSkipWorkingDirUnavailable, SkipDetail: "tmux reported no current path"},
		Session:         SessionState{Panes: []PaneState{{Index: 0, ID: "%0", Title: "p"}}},
		PaneCount:       1,
	}
	if err := storage.Save(cp); err != nil {
		t.Fatalf("Save: %v", err)
	}
	result := VerifyStoredCheckpoint(storage, cp.SessionName, cp.ID)
	if result.Details["has_git_state"] != "false" {
		t.Fatalf("has_git_state = %q, want false", result.Details["has_git_state"])
	}
	if result.Details["git_skip_reason"] != GitSkipWorkingDirUnavailable {
		t.Fatalf("git_skip_reason = %q, want %q", result.Details["git_skip_reason"], GitSkipWorkingDirUnavailable)
	}
	foundGit, foundDir := false, false
	for _, w := range result.Warnings {
		if strings.Contains(w, "git state was not captured") && strings.Contains(w, GitSkipWorkingDirUnavailable) {
			foundGit = true
		}
		if strings.Contains(w, "checkpoint has no working_dir: tmux reported no current path") {
			foundDir = true
		}
	}
	if !foundGit || !foundDir {
		t.Fatalf("warnings = %v, want git skip and working_dir error surfaced", result.Warnings)
	}

	// Disabled capture is a choice, not a defect: no warning, reason still recorded.
	cp.Git = GitState{SkipReason: GitSkipDisabled}
	cp.WorkingDirError = ""
	cp.WorkingDir = t.TempDir()
	if err := storage.Save(cp); err != nil {
		t.Fatalf("Save: %v", err)
	}
	result = VerifyStoredCheckpoint(storage, cp.SessionName, cp.ID)
	if result.Details["git_skip_reason"] != GitSkipDisabled {
		t.Fatalf("git_skip_reason = %q, want %q", result.Details["git_skip_reason"], GitSkipDisabled)
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "git state was not captured") {
			t.Fatalf("disabled capture must not warn: %v", result.Warnings)
		}
	}
}

func TestCheckpointLiveRestoreRelaunchesAgentsInDistinctWorktrees(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	dirA := realPath(t, t.TempDir())
	dirB := realPath(t, t.TempDir())
	source := newIsolatedTmuxSession(t, "cpwt-agent-", dirA)
	if _, err := tmux.DefaultClient.Run("split-window", "-t", tmux.SessionPaneTarget(source), "-c", dirB); err != nil {
		t.Fatalf("split worktree pane: %v", err)
	}
	storage := NewStorageWithDir(t.TempDir())
	cp, err := NewCapturerWithStorage(storage).Create(source, "worktree-agents", WithGitCapture(false), WithScrollbackLines(10), func(opts *checkpointOptions) {
		opts.captureAssignments = false
		opts.captureBVSnapshot = false
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	for i := range cp.Session.Panes {
		cp.Session.Panes[i].AgentType = "cc"
		cp.Session.Panes[i].Command = "sleep 30"
	}
	if err := storage.Save(cp); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	destination := source + "-restored"
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(destination) })
	result, err := NewRestorerWithStorage(storage).RestoreFromCheckpointContext(t.Context(), cp, RestoreOptions{
		TargetSession: destination,
		SkipGitCheck:  true,
	})
	if err != nil || result == nil || result.Stage != "completed" || result.PanesRestored != 2 {
		t.Fatalf("live agent worktree restore failed: result=%+v err=%v", result, err)
	}

	panes, err := tmux.GetPanes(destination)
	if err != nil || len(panes) != 2 {
		t.Fatalf("restored panes = %+v, err=%v", panes, err)
	}
	sorted := sortedTmuxPanes(panes)
	gotDir0, err := NewCapturer().getPaneDir(sorted[0].ID)
	if err != nil || realPath(t, gotDir0) != dirA {
		t.Fatalf("pane 0 cwd = %q (err=%v), want %q", gotDir0, err, dirA)
	}
	gotDir1, err := NewCapturer().getPaneDir(sorted[1].ID)
	if err != nil || realPath(t, gotDir1) != dirB {
		t.Fatalf("pane 1 cwd = %q (err=%v), want %q", gotDir1, err, dirB)
	}
	if !restoredPaneRunsCommand(sorted[0], "sleep") || !restoredPaneRunsCommand(sorted[1], "sleep") {
		t.Fatalf("restored panes did not relaunch sleep command: [%+v, %+v]", sorted[0], sorted[1])
	}

	// Planted negative: removing a non-root pane worktree (while cp.WorkingDir
	// itself still exists) must still be rejected by per-pane preflight before
	// --force replaces the already-running destination session.
	nonRootDir := dirB
	if realPath(t, cp.WorkingDir) == dirB {
		nonRootDir = dirA
	}
	if err := os.RemoveAll(nonRootDir); err != nil {
		t.Fatalf("remove non-root pane dir %q: %v", nonRootDir, err)
	}
	_, err = NewRestorerWithStorage(storage).RestoreFromCheckpointContext(t.Context(), cp, RestoreOptions{
		TargetSession: destination,
		Force:         true,
		SkipGitCheck:  true,
	})
	if !errors.Is(err, ErrWorkingDirInvalid) {
		t.Fatalf("expected ErrWorkingDirInvalid for missing pane worktree, got %v", err)
	}
	if !tmux.SessionExists(destination) {
		t.Fatal("existing destination session was destroyed before pane directory preflight")
	}
}
