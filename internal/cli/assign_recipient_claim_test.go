package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
)

// The worker in GH#424 changed the unique NTM claim actor to its Agent Mail
// name after receiving work. Exercise the CLI cleanup callers against actual
// br ownership events, rather than substituting an ownership decision.
type recipientClaimFixture struct {
	project, session, beadID, br string
	store                        *assignment.AssignmentStore
	owner                        *assignment.Assignment
}

// StableClaimActor uses the first 12 key characters, so this successor must
// differ at the beginning from the fixture's recipient-generation-one key.
const nextRecipientClaimGeneration = "next-generation-424"

func newRecipientClaimFixture(t *testing.T) *recipientClaimFixture {
	t.Helper()
	br, err := exec.LookPath("br")
	if err != nil {
		t.Skip("br is required for recipient claim cleanup integration coverage")
	}
	isolateSessionAgentStorage(t)
	f := &recipientClaimFixture{project: canonicalTempDir(t), session: "recipient-claim-424", br: br}
	if err := os.Mkdir(filepath.Join(f.project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.runBR(t, "init", "--quiet")
	created := f.runBR(t, "create", "--title", "Delivered work with renamed owner", "--type", "task", "--priority", "2", "--json")
	var bead struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created, &bead); err != nil || bead.ID == "" {
		t.Fatalf("create bead: id=%q err=%v output=%s", bead.ID, err, created)
	}
	f.beadID = bead.ID
	now := time.Now().UTC()
	f.owner = &assignment.Assignment{
		BeadID: f.beadID, BeadTitle: "Delivered work with renamed owner", Pane: 1,
		AgentType: "codex", AgentName: "BlueLake", Status: assignment.StatusWorking,
		AssignedAt: now, StartedAt: &now, IdempotencyKey: "recipient-generation-one",
		ClaimState: assignment.ClaimClaimed, ClaimStatus: "in_progress", ClaimedAt: &now,
		DispatchState: assignment.DispatchSent, DispatchReceiptID: "mail-recipient-424",
		DispatchTarget: "%42", OccupancyKey: "%42", DispatchedAt: &now,
	}
	f.owner.ClaimActor = assignment.StableClaimActor(f.owner.AgentName, f.owner.IdempotencyKey)
	claimed, err := bv.ClaimBeadForAssignment(t.Context(), f.project, f.beadID, f.owner.ClaimActor)
	if err != nil || claimed.Actor != f.owner.ClaimActor || claimed.Status != "in_progress" {
		t.Fatalf("claim assignment: %+v, %v", claimed, err)
	}
	f.store = assignment.NewStore(f.session)
	f.store.Assignments[f.beadID] = f.owner
	if err := f.store.Save(); err != nil {
		t.Fatalf("persist delivered assignment: %v", err)
	}
	f.owner = f.store.Get(f.beadID)
	f.runBR(t, "update", f.beadID, "--assignee", f.owner.AgentName)
	previousRepo := assignRepoPath
	assignRepoPath = f.project
	t.Cleanup(func() { assignRepoPath = previousRepo })
	f.assertTracker(t, "in_progress", f.owner.AgentName)
	return f
}

func (f *recipientClaimFixture) runBR(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), f.br, args...)
	cmd.Dir = f.project
	// An ambient tracker must not receive this fixture's updates.
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		switch key {
		case "BEADS_DIR", "BEADS_DB", "BD_DB", "BD_DATABASE", "BEADS_JSONL", "BEADS_CACHE_DIR":
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("br %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, output, stderr.Bytes())
	}
	return output
}

func (f *recipientClaimFixture) assertTracker(t *testing.T, status, owner string) {
	t.Helper()
	details, err := bv.GetBeadAssignmentDetailsContext(t.Context(), f.project, f.beadID)
	if err != nil || details == nil || details.ID != f.beadID || details.Status != status || details.Assignee != owner {
		t.Fatalf("tracker = %+v, %v; want status=%q owner=%q", details, err, status, owner)
	}
}

func (f *recipientClaimFixture) beginIdleFailure(t *testing.T) *assignment.Assignment {
	t.Helper()
	barrier, applied, err := f.store.BeginTerminalReconciliationIfCurrent(t.Context(), f.owner, assignment.StatusFailed, "agent exceeded idle threshold")
	if err != nil || !applied || barrier == nil || barrier.PendingTerminalStatus != assignment.StatusFailed {
		t.Fatalf("begin idle-failure reconciliation = %+v, %v, %v", barrier, applied, err)
	}
	return barrier
}

func (f *recipientClaimFixture) assertRetired(t *testing.T) {
	t.Helper()
	if err := f.store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	row := f.store.Get(f.beadID)
	if row == nil || row.Status != assignment.StatusFailed || row.FailReason != "agent exceeded idle threshold" ||
		row.ClearState != assignment.ClearStateNone || row.PendingTerminalStatus != "" || row.ClearError != "" ||
		len(f.store.ListActive()) != 0 {
		t.Fatalf("idle failure retained its ownership barrier: %+v", row)
	}
}

func TestTerminalReconciliationReleasesRecipientRenamedClaim(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	f := newRecipientClaimFixture(t)
	barrier := f.beginIdleFailure(t)
	reloaded, err := assignment.LoadStoreStrict(f.session)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := reconcilePendingTerminalAssignment(t.Context(), reloaded, f.session, barrier); err != nil || !applied {
		t.Fatalf("reconcile renamed recipient = %v, %v", applied, err)
	}
	f.assertTracker(t, "open", "")
	f.assertRetired(t)
	// Retrying the same durable observation after completion is harmless.
	if applied, err := reconcilePendingTerminalAssignment(t.Context(), reloaded, f.session, barrier); err != nil || !applied {
		t.Fatalf("repeat terminal cleanup = %v, %v", applied, err)
	}
	f.assertTracker(t, "open", "")
}

func TestClearStoredAssignmentReleasesRecipientRenamedClaim(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	f := newRecipientClaimFixture(t)
	if _, err := clearStoredAssignment(t.Context(), f.store, f.session, f.owner); err != nil {
		t.Fatalf("clear delivered recipient claim: %v", err)
	}
	f.assertTracker(t, "open", "")
	if err := f.store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if row := f.store.Get(f.beadID); row != nil || len(f.store.ListActive()) != 0 {
		t.Fatalf("clear retained assignment: %+v", row)
	}
}

// Fail once at the external claim boundary, after lease release has been
// checkpointed. The retry must use live ownership history rather than the
// recipient name captured by the original detector.
func (f *recipientClaimFixture) interruptCleanup(t *testing.T, barrier *assignment.Assignment) *assignment.Assignment {
	t.Helper()
	original := releaseBeadClaimForAssignment
	interrupted := errors.New("tracker unavailable during claim cleanup")
	releaseBeadClaimForAssignment = func(context.Context, string, string, string) (bool, error) {
		return false, interrupted
	}
	t.Cleanup(func() { releaseBeadClaimForAssignment = original })
	applied, err := reconcilePendingTerminalAssignment(t.Context(), f.store, f.session, barrier)
	releaseBeadClaimForAssignment = original
	if !errors.Is(err, interrupted) || applied {
		t.Fatalf("interrupted cleanup = %v, %v", applied, err)
	}
	if err := f.store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	pending := f.store.Get(f.beadID)
	if pending == nil || pending.ClearState != assignment.ClearStateLeasesReleased || pending.ClearError == "" ||
		pending.PendingTerminalStatus != assignment.StatusFailed || pending.TerminalClaimReleased {
		t.Fatalf("interrupted claim cleanup lost its checkpoint: %+v", pending)
	}
	f.assertTracker(t, "in_progress", f.owner.AgentName)
	return pending
}

func TestTerminalRecipientClaimRetryPreservesNewerTrackerOwner(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	for _, sameRecipient := range []bool{false, true} {
		name := "another recipient"
		if sameRecipient {
			name = "same recipient under a newer claim"
		}
		t.Run(name, func(t *testing.T) {
			f := newRecipientClaimFixture(t)
			pending := f.interruptCleanup(t, f.beginIdleFailure(t))
			newOwner := "GreenOak"
			if sameRecipient {
				newActor := assignment.StableClaimActor(f.owner.AgentName, nextRecipientClaimGeneration)
				if newActor == f.owner.ClaimActor {
					t.Fatal("successor claim actor must differ from the original generation")
				}
				f.runBR(t, "update", f.beadID, "--assignee", newActor)
				newOwner = f.owner.AgentName
			}
			f.runBR(t, "update", f.beadID, "--assignee", newOwner)
			retry, err := assignment.LoadStoreStrict(f.session)
			if err != nil {
				t.Fatal(err)
			}
			applied, cleanupErr := reconcilePendingTerminalAssignment(t.Context(), retry, f.session, pending)
			var blocked *bv.BeadClaimReleaseBlockedError
			if applied || !errors.Is(cleanupErr, bv.ErrBeadClaimReleaseBlocked) || !errors.As(cleanupErr, &blocked) {
				t.Fatalf("retry with newer tracker owner = %v, %v; want typed claim-release refusal", applied, cleanupErr)
			}
			f.assertTracker(t, "in_progress", newOwner)
			if err := retry.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			retained := retry.Get(f.beadID)
			if retained == nil || retained.ClearState != assignment.ClearStateLeasesReleased ||
				retained.PendingTerminalStatus != assignment.StatusFailed || retained.TerminalClaimReleased ||
				retained.ClearError == "" || retained.OccupancyKey != f.owner.OccupancyKey ||
				retained.DispatchTarget != f.owner.DispatchTarget || len(retry.ListActive()) != 1 {
				t.Fatalf("blocked claim release lost its pending-failure barrier or occupancy: %+v", retained)
			}
			// Only an explicit tracker resolution permits the old failure to
			// retire; cleanup must never steal or clear the newer owner's claim.
			f.runBR(t, "update", f.beadID, "--assignee", "")
			if applied, err := reconcilePendingTerminalAssignment(t.Context(), retry, f.session, retained); err != nil || !applied {
				t.Fatalf("retry after explicit claim removal = %v, %v", applied, err)
			}
			f.assertTracker(t, "in_progress", "")
			f.assertRetired(t)
		})
	}
}

func TestTerminalRecipientClaimRetryPreservesNewerLedgerGeneration(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	f := newRecipientClaimFixture(t)
	pending := f.interruptCleanup(t, f.beginIdleFailure(t))
	writer, err := assignment.LoadStoreStrict(f.session)
	if err != nil {
		t.Fatal(err)
	}
	// Model another caller having completed the old cleanup and installed
	// the next delivered generation before this stale observer retries.
	if err := writer.Remove(f.beadID); err != nil {
		t.Fatal(err)
	}
	replacement := *f.owner
	replacement.IdempotencyKey = nextRecipientClaimGeneration
	replacement.ClaimActor = assignment.StableClaimActor(replacement.AgentName, replacement.IdempotencyKey)
	if replacement.ClaimActor == f.owner.ClaimActor {
		t.Fatal("successor claim actor must differ from the original generation")
	}
	replacement.DispatchReceiptID = "mail-recipient-424-next"
	replacement.AssignedAt = time.Now().UTC()
	writer.Assignments[f.beadID] = &replacement
	if err := writer.Save(); err != nil {
		t.Fatalf("save successor generation: %v", err)
	}
	f.runBR(t, "update", f.beadID, "--assignee", replacement.ClaimActor)
	f.runBR(t, "update", f.beadID, "--assignee", replacement.AgentName)
	before := writer.Get(f.beadID)
	if applied, err := reconcilePendingTerminalAssignment(t.Context(), f.store, f.session, pending); err != nil || applied {
		t.Fatalf("stale generation cleanup = %v, %v", applied, err)
	}
	if err := writer.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if after := writer.Get(f.beadID); !reflect.DeepEqual(before, after) || len(writer.ListActive()) != 1 {
		t.Fatalf("stale retry changed the delivered successor: before=%+v after=%+v", before, after)
	}
	f.assertTracker(t, "in_progress", replacement.AgentName)
}

func TestWatchIdleHoldRetainsRecipientRenamedClaim(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	f := newRecipientClaimFixture(t)
	for _, status := range []string{"blocked", "deferred"} {
		f.runBR(t, "update", f.beadID, "--status", status)
		reason, err := watchIdleHoldReason(t.Context(), f.project, f.owner)
		if err != nil || reason != "tracker work item is "+status {
			t.Fatalf("renamed recipient hold for %s = %q, %v", status, reason, err)
		}
		f.assertTracker(t, status, f.owner.AgentName)
	}
	// A later generation reusing the same Agent Mail name is not this
	// assignment's blocked work, despite matching the recipient string.
	newActor := assignment.StableClaimActor(f.owner.AgentName, nextRecipientClaimGeneration)
	if newActor == f.owner.ClaimActor {
		t.Fatal("successor claim actor must differ from the original generation")
	}
	f.runBR(t, "update", f.beadID, "--assignee", newActor)
	f.runBR(t, "update", f.beadID, "--assignee", f.owner.AgentName)
	if reason, err := watchIdleHoldReason(t.Context(), f.project, f.owner); err != nil || reason != "" {
		t.Fatalf("newer recipient generation held the old assignment: reason=%q err=%v", reason, err)
	}
	f.assertTracker(t, "deferred", f.owner.AgentName)
}
