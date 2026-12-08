package coordinator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// bd-3js9h: a swarm records each pane's project as filepath.Abs of the swarm
// project path (for example /dp/<name>, where /dp is a symlink), while tmux
// reports pane_current_path with symlinks resolved. The failover guard must
// accept a pane that never left its project and still refuse one that did.
//
// No-Claim: green proves the guard's project check against a real tmux
// pane_current_path for a pane started in a symlinked directory. It does not
// exercise CAAM account activation or pane recovery after the guard passes.
func TestAccountFailoverGuardAcceptsPaneInSymlinkedProject(t *testing.T) {
	t.Parallel()
	binary := tmux.BinaryPath()
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("tmux unavailable: %v", err)
	}
	root := t.TempDir()
	real := filepath.Join(root, "real-project")
	alias := filepath.Join(root, "project-alias")
	elsewhere := filepath.Join(root, "other-project")
	for _, dir := range []string{real, elsewhere} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// A private tmux server, so the observation is tmux's own and no user
	// session is touched.
	socket := fmt.Sprintf("ntm-caam-symlink-%d-%d", os.Getpid(), time.Now().UnixNano())
	run := func(args ...string) (string, error) {
		out, err := exec.Command(binary, append([]string{"-L", socket, "-f", "/dev/null"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := run("new-session", "-d", "-s", "probe", "-c", alias, "sleep 60"); err != nil {
		t.Skipf("cannot start a private tmux server: %v %s", err, out)
	}
	t.Cleanup(func() { _, _ = run("kill-server") })
	paneID, err := run("display-message", "-p", "-t", "probe", "#{pane_id}")
	if err != nil || !strings.HasPrefix(paneID, "%") {
		t.Fatalf("probe pane id = %q, %v", paneID, err)
	}
	observe := func(ctx context.Context, target string) (string, error) {
		if target != paneID {
			return "", fmt.Errorf("unexpected pane %s", target)
		}
		return run("display-message", "-p", "-t", target, "#{pane_current_path}")
	}
	var reported string
	for deadline := time.Now().Add(10 * time.Second); ; {
		reported, err = observe(t.Context(), paneID)
		if err == nil && filepath.IsAbs(reported) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane_current_path = %q, %v", reported, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("pane started in %s; tmux reports pane_current_path=%s", alias, reported)

	cfg := config.Default()
	cfg.Integrations.CAAM.AutoFailover = true
	cfg.Integrations.CAAM.FailoverProviders = []string{"claude"}
	guard := func(projectDir string) error {
		t.Helper()
		monitor, err := NewAccountFailoverMonitor(testSessionName(t, "symlink"), AccountFailoverOptions{
			Config:        cfg,
			Targets:       map[string]AccountFailoverTarget{paneID: {AgentType: "cc", ProjectDir: projectDir}},
			ValidateScope: func(context.Context) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.Close()
		monitor.checker.paneCwd = observe
		return monitor.checker.guardPaneSwitch(t.Context(), tmux.Pane{ID: paneID, Type: tmux.AgentClaude}, "claude")
	}

	for _, projectDir := range []string{alias, real} {
		if err := guard(projectDir); err != nil {
			t.Fatalf("guard refused a pane started in %s (tmux reports %s): %v", projectDir, reported, err)
		}
	}
	if err := guard(elsewhere); err == nil || !strings.Contains(err.Error(), "pane left its monitored project") {
		t.Fatalf("guard for a pane outside its project = %v, want pane left its monitored project", err)
	}
}
