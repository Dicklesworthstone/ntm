package approval

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

type slbTestSession struct {
	ID  string `json:"session_id"`
	Key string `json:"session_key"`
}

// startSLBSession starts a real slb session from the working directory, which
// slb records as the session's project path spelling.
func startSLBSession(t *testing.T, agent, model string) slbTestSession {
	t.Helper()
	raw, err := exec.Command("slb", "session", "start", "--agent", agent, "--program", "ntm-test", "--model", model, "--json").Output()
	var session slbTestSession
	if err != nil || json.Unmarshal(raw, &session) != nil || session.ID == "" || session.Key == "" {
		t.Fatalf("slb session start --agent %s: %s, %v", agent, raw, err)
	}
	return session
}

// symlinkedSLBProject initialises a real slb project behind a symlink and
// exports a requester session started from the symlinked spelling, as an agent
// shell sitting in /dp/ntm (or macOS /tmp and /var) has. The working directory
// is left at the alias. Call after setupTestStore, which clears SLB_SESSION_ID.
func symlinkedSLBProject(t *testing.T) (alias, identity string) {
	t.Helper()
	if _, err := exec.LookPath("slb"); err != nil {
		t.Skip("slb not installed")
	}
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	real := filepath.Join(root, "real-project")
	alias = filepath.Join(root, "project-alias")
	if err := os.MkdirAll(filepath.Join(real, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	identity, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(alias)
	if out, err := exec.Command("slb", "init", "--json").CombinedOutput(); err != nil {
		t.Fatalf("slb init: %v\n%s", err, out)
	}
	t.Setenv("SLB_SESSION_ID", startSLBSession(t, "requester", "test").ID)
	return alias, identity
}

// rejectInSLB records a real reviewer rejection of requestID. Under its default
// "independent" approval policy slb refuses approvals from local sessions but
// accepts their rejections, so a rejection is the decision a test can make that
// Check only observes if `slb status` found this exact request.
func rejectInSLB(t *testing.T, reviewer slbTestSession, requestID, reason string) {
	t.Helper()
	out, err := exec.Command("slb", "reject", "--json", "--session-id", reviewer.ID, "--session-key", reviewer.Key, "--reason", reason, "--", requestID).CombinedOutput()
	if err != nil {
		t.Fatalf("slb reject %s: %v\n%s", requestID, err, out)
	}
}

// slbPendingCommands lists slb's pending requests as request ID -> command.
func slbPendingCommands(t *testing.T) map[string]string {
	t.Helper()
	raw, err := exec.Command("slb", "pending", "--json").Output()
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
	return got
}

// bd-zx5i3: slb admits a requester session only from the project path
// spelling the session was started under. An agent shell in a symlinked
// project (/dp/ntm, or macOS /tmp and /var) starts its session under that
// logical spelling, so mirroring must request from it rather than from the
// resolved directory, while the stored link keeps the resolved identity.
// Force-release passes the resolved project key, so the request must still run
// from the caller's spelling, including from a subdirectory of the project.
//
// No-Claim: green proves the request is admitted and linked for a session
// started under the symlinked spelling when NTM is given no project, the alias,
// or the resolved path, and that Check reads a real slb reviewer decision back
// through the link. It does not prove admission when the caller's working
// directory is outside the project and the session was started under a
// spelling other than the one NTM is given, and it does not exercise slb
// approvals, which slb refuses from local sessions.
func TestRequestMirrorsToSLBFromSymlinkedProject(t *testing.T) {
	store := setupTestStore(t)
	alias, identity := symlinkedSLBProject(t)

	engine := New(store, nil, nil, DefaultConfig())
	ctx := context.Background()
	type mirrored struct{ approvalID, requestID, resource string }
	var requests []mirrored
	want := map[string]string{}
	for _, tc := range []struct{ resource, projectDir, cwd string }{
		{"internal/from-cwd.go", "", alias},
		{"internal/explicit-alias.go", alias, alias},
		// agentmail.CanonicalProjectKey, as force-release passes it.
		{"internal/canonical-key.go", identity, alias},
		{"internal/canonical-key-from-subdir.go", identity, filepath.Join(alias, "internal")},
	} {
		t.Chdir(tc.cwd)
		approval, err := engine.Request(ctx, RequestParams{
			Action: "force_release", Resource: tc.resource, Reason: "holder is stale",
			RequestedBy: "alice", RequiresSLB: true, ProjectDir: tc.projectDir,
		})
		if err != nil {
			t.Fatalf("Request(%s): %v", tc.resource, err)
		}
		requestID, ok := strings.CutPrefix(approval.CorrelationID, "slb:")
		if !ok || requestID == "" {
			t.Fatalf("Request(%s) with ProjectDir %q from %s was not mirrored to slb: CorrelationID=%q", tc.resource, tc.projectDir, tc.cwd, approval.CorrelationID)
		}
		link, err := store.GetApprovalSLBLink(ctx, approval.ID)
		if err != nil || link == nil || link.RequestID != requestID || link.ProjectDir != identity {
			t.Fatalf("SLB link for %s = %+v, %v; want request %s bound to %s", tc.resource, link, err, requestID, identity)
		}
		checked, err := engine.Check(ctx, approval.ID)
		if err != nil || checked.Status != state.ApprovalPending {
			t.Fatalf("Check(%s) = %+v, %v; want pending while slb has no review", tc.resource, checked, err)
		}
		requests = append(requests, mirrored{approval.ID, requestID, tc.resource})
		want[requestID] = "ntm approval: force_release " + tc.resource
	}

	t.Chdir(alias)
	got := slbPendingCommands(t)
	if len(got) != len(want) {
		t.Fatalf("slb pending = %v, want exactly %v", got, want)
	}
	for id, command := range want {
		if got[id] != command {
			t.Fatalf("slb pending = %v, want %s for %s", got, command, id)
		}
	}

	// A pending Check cannot tell "slb status found the request" from "slb
	// status failed". A real reviewer rejection can: Check reaches denied only
	// by reading this request's review back through the linked directory.
	reviewer := startSLBSession(t, "reviewer", "reviewer-model")
	for _, request := range requests {
		reason := "holder of " + request.resource + " is still active"
		rejectInSLB(t, reviewer, request.requestID, reason)
		checked, err := engine.Check(ctx, request.approvalID)
		if err != nil || checked.Status != state.ApprovalDenied || checked.ApprovedBy != "slb:reviewer" || checked.DeniedReason != reason {
			t.Fatalf("Check(%s) after slb rejection = %+v, %v; want denied by slb:reviewer with %q", request.resource, checked, err, reason)
		}
	}
}

// The force-release gate stores approvals under the canonical Agent Mail
// project key, which is the resolved path, while the agent's slb session was
// started under the symlinked $PWD. Its approval must still reach slb, and an
// slb reviewer's decision must come back through the gate.
//
// No-Claim: green proves the shared CLI/HTTP gate mirrors to slb from the
// caller's spelling and observes an slb rejection. It does not run the CLI or
// HTTP handlers, does not reach Agent Mail (the lease comes from a fixture
// loader), and does not exercise slb approvals.
func TestForceReleaseApprovalMirrorsToSLBFromSymlinkedProject(t *testing.T) {
	store := setupTestStore(t)
	alias, identity := symlinkedSLBProject(t)
	op := forceReleaseTestOperation()
	op.ProjectKey = agentmail.CanonicalProjectKey(alias)
	if op.ProjectKey != identity {
		t.Fatalf("CanonicalProjectKey(%s) = %s, want the resolved %s", alias, op.ProjectKey, identity)
	}

	engine := New(store, nil, nil, DefaultConfig())
	ctx := context.Background()
	first, err := engine.EvaluateForceRelease(ctx, "approval", op, "", forceReleaseTestLease)
	if err != nil || first.ApprovalStatus != "pending" || first.Allowed || !first.Created || first.ApprovalID == "" {
		t.Fatalf("first force-release decision = %+v, %v; want a new pending approval", first, err)
	}
	link, err := store.GetApprovalSLBLink(ctx, first.ApprovalID)
	if err != nil || link == nil || link.RequestID == "" || link.ProjectDir != identity {
		t.Fatalf("SLB link for force-release approval %s = %+v, %v; want an slb request bound to %s", first.ApprovalID, link, err, identity)
	}
	record, err := store.GetApproval(first.ApprovalID)
	if err != nil || record == nil {
		t.Fatalf("GetApproval(%s) = %+v, %v", first.ApprovalID, record, err)
	}
	if got := slbPendingCommands(t); len(got) != 1 || got[link.RequestID] != "ntm approval: force_release "+record.Resource {
		t.Fatalf("slb pending = %v, want only %s for the force-release operation", got, link.RequestID)
	}

	reason := "holder RedStone is still active"
	rejectInSLB(t, startSLBSession(t, "reviewer", "reviewer-model"), link.RequestID, reason)
	denied, err := engine.EvaluateForceRelease(ctx, "approval", op, "", forceReleaseTestLease)
	if err != nil || denied.ApprovalStatus != string(state.ApprovalDenied) || denied.Allowed || denied.Created ||
		denied.ApprovalID != first.ApprovalID || !strings.Contains(denied.Message, reason) {
		t.Fatalf("force-release decision after slb rejection = %+v, %v; want %s denied with %q", denied, err, first.ApprovalID, reason)
	}
}
