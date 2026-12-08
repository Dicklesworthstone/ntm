package approval

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

// bd-zx5i3: slb admits a requester session only from the project path
// spelling the session was started under. An agent shell in a symlinked
// project (/dp/ntm, or macOS /tmp and /var) starts its session under that
// logical spelling, so mirroring must request from it rather than from the
// resolved directory, while the stored link keeps the resolved identity.
//
// No-Claim: green proves the request is admitted and linked for a session
// started under the symlinked spelling, with the project taken from the working
// directory or passed explicitly. It does not prove admission when the session
// was started under a spelling different from the one NTM is given, and it
// does not exercise slb reviewer decisions.
func TestRequestMirrorsToSLBFromSymlinkedProject(t *testing.T) {
	if _, err := exec.LookPath("slb"); err != nil {
		t.Skip("slb not installed")
	}
	store := setupTestStore(t)
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	real := filepath.Join(root, "real-project")
	alias := filepath.Join(root, "project-alias")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	identity, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	// The agent's shell sits in the symlinked spelling ($PWD), and slb records
	// that spelling for the session it starts there.
	t.Chdir(alias)
	if out, err := exec.Command("slb", "init", "--json").CombinedOutput(); err != nil {
		t.Fatalf("slb init: %v\n%s", err, out)
	}
	raw, err := exec.Command("slb", "session", "start", "--agent", "requester", "--program", "ntm-test", "--model", "test", "--json").Output()
	var session struct {
		SessionID string `json:"session_id"`
	}
	if err != nil || json.Unmarshal(raw, &session) != nil || session.SessionID == "" {
		t.Fatalf("slb session start: %s, %v", raw, err)
	}
	t.Setenv("SLB_SESSION_ID", session.SessionID)

	engine := New(store, nil, nil, DefaultConfig())
	ctx := context.Background()
	want := map[string]string{}
	for _, tc := range []struct{ resource, projectDir string }{
		{"internal/from-cwd.go", ""},
		{"internal/explicit-alias.go", alias},
	} {
		approval, err := engine.Request(ctx, RequestParams{
			Action: "force_release", Resource: tc.resource, Reason: "holder is stale",
			RequestedBy: "alice", RequiresSLB: true, ProjectDir: tc.projectDir,
		})
		if err != nil {
			t.Fatalf("Request(%s): %v", tc.resource, err)
		}
		requestID, ok := strings.CutPrefix(approval.CorrelationID, "slb:")
		if !ok || requestID == "" {
			t.Fatalf("Request(%s) in %s was not mirrored to slb: CorrelationID=%q", tc.resource, alias, approval.CorrelationID)
		}
		link, err := store.GetApprovalSLBLink(ctx, approval.ID)
		if err != nil || link == nil || link.RequestID != requestID || link.ProjectDir != identity {
			t.Fatalf("SLB link for %s = %+v, %v; want request %s bound to %s", tc.resource, link, err, requestID, identity)
		}
		checked, err := engine.Check(ctx, approval.ID)
		if err != nil || checked.Status != state.ApprovalPending {
			t.Fatalf("Check(%s) = %+v, %v; want pending while slb has no review", tc.resource, checked, err)
		}
		want[requestID] = "ntm approval: force_release " + tc.resource
	}

	raw, err = exec.Command("slb", "pending", "--json").Output()
	var pending []struct {
		RequestID string `json:"request_id"`
		Command   string `json:"command"`
	}
	if err != nil || json.Unmarshal(raw, &pending) != nil {
		t.Fatalf("slb pending: %s, %v", raw, err)
	}
	got := map[string]string{}
	for _, request := range pending {
		got[request.RequestID] = request.Command
	}
	if len(got) != len(want) {
		t.Fatalf("slb pending = %+v, want exactly %v", pending, want)
	}
	for id, command := range want {
		if got[id] != command {
			t.Fatalf("slb pending = %+v, want %s for %s", pending, command, id)
		}
	}
}
