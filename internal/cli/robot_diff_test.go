package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// TestRobotDiffJudgesTheSessionProjectNotTheCallerCwd runs `ntm --robot-diff`
// through the root command from a different repository than the session's.
// The session's repository is what its panes changed, and its Agent Mail
// project is where their reservations live; the caller's cwd is neither.
func TestRobotDiffJudgesTheSessionProjectNotTheCallerCwd(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	// No Agent Mail server: this test is about which repository is judged,
	// and an unreachable server is disclosed rather than consulted.
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")

	newRepo := func(file string) string {
		t.Helper()
		// tmux reports pane paths symlink-resolved (/private/var on macOS).
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		git := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		git("init", "-q")
		if err := os.WriteFile(filepath.Join(dir, file), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-q", "-m", "init")
		if err := os.WriteFile(filepath.Join(dir, file), []byte("package p\n\n// edited\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	sessionRepo := newRepo("session_side.go")
	callerRepo := newRepo("caller_side.go")

	session := fmt.Sprintf("ntm-test-robot-diff-project-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, sessionRepo); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })
	t.Chdir(callerRepo)

	stdout, err := captureStdout(t, func() error {
		_, runErr := execCommand(t, "--robot-diff="+session)
		return runErr
	})
	if err != nil {
		t.Fatalf("--robot-diff: %v\nstdout=%s", err, stdout)
	}
	var out robot.DiffOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("parse robot-diff JSON: %v\nstdout=%s", err, stdout)
	}
	if !out.Success || out.Session != session {
		t.Fatalf("robot-diff = %+v, want success for %s", out.RobotResponse, session)
	}
	if !slices.Equal(out.Files.Modified, []string{"session_side.go"}) {
		t.Fatalf("Modified = %v, want the session repository's [session_side.go], not the caller cwd %s", out.Files.Modified, callerRepo)
	}
}
