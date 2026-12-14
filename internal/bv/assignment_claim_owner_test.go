package bv

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

func recipientClaimFixture(t *testing.T) (string, *assignment.Assignment) {
	t.Helper()
	requireRealBR(t)
	dir, ids := seedRealBRDirWithOpenBeads(t, 1)
	current := &assignment.Assignment{
		BeadID: ids[0], AgentName: "BlueLake", IdempotencyKey: "recipient-generation-424",
		ClaimState: assignment.ClaimClaimed, DispatchState: assignment.DispatchSent,
		DispatchReceiptID: "pane-delivery-424", Status: assignment.StatusWorking,
	}
	current.ClaimActor = assignment.StableClaimActor(current.AgentName, current.IdempotencyKey)
	claim, err := ClaimBeadForAssignment(t.Context(), dir, current.BeadID, current.ClaimActor)
	if err != nil {
		t.Fatal(err)
	}
	current.ClaimedAt = &claim.ClaimedAt
	current.AssignedAt = claim.ClaimedAt
	runRealBR(t, dir, "update", current.BeadID, "--assignee", current.AgentName, "--status", "in_progress", "--no-auto-import", "--no-auto-flush", "--json")
	return dir, current
}

func TestAssignmentRecipientClaimReleaseUsesBeadsHistory(t *testing.T) {
	t.Parallel()
	defer acquireLightRealBRSlot()()
	dir, current := recipientClaimFixture(t)
	if released, err := ReleaseBeadClaim(t.Context(), dir, current.BeadID, current.ClaimActor); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
		t.Fatalf("exact-actor release changed its contract: released=%v err=%v", released, err)
	}
	if owned, err := AssignmentOwnsBeadClaim(t.Context(), dir, current, current.AgentName); err != nil || !owned {
		t.Fatalf("delivered recipient ownership=%v err=%v", owned, err)
	}
	if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); err != nil || !released {
		t.Fatalf("recipient release=%v err=%v", released, err)
	}
	assertRealBRStatusAndAssignee(t, dir, current.BeadID, "open", "")
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(realBRDatabasePath(t, dir), "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	var dirty, released int
	if err := db.QueryRow(`SELECT content_hash,
		(SELECT COUNT(*) FROM dirty_issues WHERE issue_id = issues.id),
		(SELECT COUNT(*) FROM events WHERE issue_id = issues.id AND event_type = 'assignee_changed' AND old_value = ? AND new_value = '')
		FROM issues WHERE id = ?`, current.AgentName, current.BeadID).Scan(&hash, &dirty, &released); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if hash == "" || dirty != 0 || released != 1 {
		t.Fatalf("release did not finalize tracker invariants: hash=%q dirty=%d release events=%d", hash, dirty, released)
	}
	if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); err != nil || released {
		t.Fatalf("recipient release retry=%v err=%v", released, err)
	}
}

func TestAssignmentRecipientClaimRejectsLaterOwnership(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"new generation", "handoff and return", "closed and reopened", "missing receipt", "unknown delivery", "unclaimed generation"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir, current := recipientClaimFixture(t)
			switch mode {
			case "new generation":
				newActor := assignment.StableClaimActor(current.AgentName, "newer-generation")
				runRealBR(t, dir, "update", current.BeadID, "--assignee", newActor, "--no-auto-import", "--no-auto-flush", "--json")
				runRealBR(t, dir, "update", current.BeadID, "--assignee", current.AgentName, "--no-auto-import", "--no-auto-flush", "--json")
			case "handoff and return":
				runRealBR(t, dir, "update", current.BeadID, "--assignee", "RedHill", "--no-auto-import", "--no-auto-flush", "--json")
				runRealBR(t, dir, "update", current.BeadID, "--assignee", current.AgentName, "--no-auto-import", "--no-auto-flush", "--json")
			case "closed and reopened":
				runRealBR(t, dir, "close", current.BeadID, "--no-auto-import", "--no-auto-flush", "--json")
				runRealBR(t, dir, "update", current.BeadID, "--status", "in_progress", "--no-auto-import", "--no-auto-flush", "--json")
			case "missing receipt":
				current.DispatchReceiptID = ""
			case "unknown delivery":
				current.DispatchState = assignment.DispatchSending
			case "unclaimed generation":
				current.ClaimState = assignment.ClaimUnknown
			}
			if owned, err := AssignmentOwnsBeadClaim(t.Context(), dir, current, current.AgentName); err != nil || owned {
				t.Fatalf("later or unproven recipient ownership=%v err=%v", owned, err)
			}
			if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
				t.Fatalf("later or unproven recipient release=%v err=%v", released, err)
			}
			assertRealBRStatusAndAssignee(t, dir, current.BeadID, "in_progress", current.AgentName)
		})
	}
}

func TestAssignmentRecipientClaimPreservesHeldAndClosedStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"blocked", "deferred", "closed"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir, current := recipientClaimFixture(t)
			if status == "closed" {
				runRealBR(t, dir, "close", current.BeadID, "--no-auto-import", "--no-auto-flush", "--json")
			} else {
				runRealBR(t, dir, "update", current.BeadID, "--status", status, "--no-auto-import", "--no-auto-flush", "--json")
			}
			if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); err != nil || !released {
				t.Fatalf("held recipient release=%v err=%v", released, err)
			}
			assertRealBRStatusAndAssignee(t, dir, current.BeadID, status, "")
		})
	}
}

func TestAssignmentRecipientClaimRetainsPredecessorActor(t *testing.T) {
	t.Parallel()
	defer acquireLightRealBRSlot()()
	dir, current := recipientClaimFixture(t)
	// Replacement dispatches deliberately keep the original claim receipt
	// while issuing a new delivery generation, sometimes to a new recipient.
	runRealBR(t, dir, "update", current.BeadID, "--assignee", current.ClaimActor, "--no-auto-import", "--no-auto-flush", "--json")
	current.AgentName = "GreenField"
	current.IdempotencyKey = "replacement-generation"
	current.DispatchReceiptID = "replacement-delivery"
	runRealBR(t, dir, "update", current.BeadID, "--assignee", current.AgentName, "--no-auto-import", "--no-auto-flush", "--json")
	if owned, err := AssignmentOwnsBeadClaim(t.Context(), dir, current, current.AgentName); err != nil || !owned {
		t.Fatalf("replacement recipient ownership=%v err=%v", owned, err)
	}
	if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); err != nil || !released {
		t.Fatalf("replacement recipient release=%v err=%v", released, err)
	}
	assertRealBRStatusAndAssignee(t, dir, current.BeadID, "open", "")
}

func TestAssignmentRecipientClaimRequiresIntactHistory(t *testing.T) {
	t.Parallel()
	defer acquireLightRealBRSlot()()
	dir, current := recipientClaimFixture(t)
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(realBRDatabasePath(t, dir), "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("DELETE FROM events WHERE issue_id = ? AND event_type = 'assignee_changed'", current.BeadID)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if owned, err := AssignmentOwnsBeadClaim(t.Context(), dir, current, current.AgentName); err != nil || owned {
		t.Fatalf("missing history ownership=%v err=%v", owned, err)
	}
	if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
		t.Fatalf("missing history release=%v err=%v", released, err)
	}
	assertRealBRStatusAndAssignee(t, dir, current.BeadID, "in_progress", current.AgentName)
	// A terminal tracker can retire local bookkeeping without authorizing a
	// mutation of an unproven recipient claim. In-progress work stays blocked.
	started := time.Now().UTC()
	current.ClearState = assignment.ClearStateLeasesReleased
	current.ClearStartedAt = &started
	current.PendingTerminalStatus = assignment.StatusFailed
	_, releaseErr := ReleaseAssignmentBeadClaim(t.Context(), dir, current)
	if err := CheckAssignmentClaimRelease(current, releaseErr); !errors.Is(err, ErrBeadClaimReleaseBlocked) {
		t.Fatalf("unproven live claim lost its cleanup barrier: %v", err)
	}
	runRealBR(t, dir, "close", current.BeadID, "--no-auto-import", "--no-auto-flush", "--json")
	_, releaseErr = ReleaseAssignmentBeadClaim(t.Context(), dir, current)
	if !errors.Is(releaseErr, ErrBeadClaimReleaseBlocked) {
		t.Fatalf("closed unproven claim should remain untouched: %v", releaseErr)
	}
	if err := CheckAssignmentClaimRelease(current, releaseErr); err != nil {
		t.Fatalf("terminal tracker should permit local retirement: %v", err)
	}
	assertRealBRStatusAndAssignee(t, dir, current.BeadID, "closed", current.AgentName)
}

func TestAssignmentRecipientClaimRetryFinalizesCommittedRelease(t *testing.T) {
	t.Parallel()
	defer acquireLightRealBRSlot()()
	dir, current := recipientClaimFixture(t)
	result, err := releaseBeadClaimTransaction(t.Context(), realBRDatabasePath(t, dir), current.BeadID, current.ClaimActor, current)
	if err != nil || !result.Released || !result.NeedsFinalization {
		t.Fatalf("interrupted recipient release=%+v err=%v", result, err)
	}
	if released, err := ReleaseAssignmentBeadClaim(t.Context(), dir, current); err != nil || released {
		t.Fatalf("recipient finalization retry=%v err=%v", released, err)
	}
	assertRealBRStatusAndAssignee(t, dir, current.BeadID, "open", "")
	// The finalized row must be claimable by a new generation immediately.
	if _, err := ClaimBeadForAssignment(t.Context(), dir, current.BeadID, assignment.StableClaimActor("RedHill", time.Now().UTC().String())); err != nil {
		t.Fatalf("finalized recipient release stranded the next worker: %v", err)
	}
}
