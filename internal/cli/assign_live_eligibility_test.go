package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestWatchClaimConflictTracksOtherWorkWithoutRetiringThePane(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	a := &assignment.Assignment{BeadID: "bd-first", AgentName: "BlueLake", ClaimActor: "BlueLake/ntm-111111111111",
		AssignedAt: old, Status: assignment.StatusWorking, DispatchState: assignment.DispatchSent}
	current := bv.BeadInProgress{ID: a.BeadID, UpdatedAt: old, Assignee: a.ClaimActor}
	for _, tc := range []struct {
		other   string
		updated time.Time
		want    bool
	}{
		{"BlueLake", now, true},
		{"BlueLake/ntm-222222222222", now, true},
		{"BlueLakeTwo", now, false},
		{"BlueLake/ntm-not-an-actor", now, false},
		{"BlueLake", old.Add(-time.Minute), false},
		{"BlueLake", now.Add(time.Minute), false},
	} {
		other := bv.BeadInProgress{ID: "bd-second", Assignee: tc.other, UpdatedAt: tc.updated}
		reason := watchClaimConflict(a, []bv.BeadInProgress{other, current}, now.Add(-time.Minute), now)
		if strings.Contains(reason, other.ID) != tc.want || a.Status != assignment.StatusWorking {
			t.Fatalf("other=%+v reason=%q status=%s", other, reason, a.Status)
		}
	}
	other := bv.BeadInProgress{ID: "bd-second", Assignee: a.AgentName, UpdatedAt: now}
	for _, rows := range [][]bv.BeadInProgress{
		{other},
		{other, {ID: a.BeadID, UpdatedAt: now.Add(-time.Second), Assignee: a.ClaimActor}},
		{other, {ID: a.BeadID, Assignee: a.ClaimActor}},
	} {
		if reason := watchClaimConflict(a, rows, now.Add(-time.Minute), now); reason != "" {
			t.Fatalf("unexpected conflict without a stale current claim: %s", reason)
		}
	}
}

func TestWatchRollbackProtectsReboundProjectAndClaim(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	project, err := filepath.EvalSymlinks(f.projectDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	actor := assignment.StableClaimActor("BlueLake", "old-attempt")
	a := &assignment.Assignment{
		BeadID: "bd-reused", AgentName: "BlueLake", IdempotencyKey: "old-attempt", ClaimActor: actor,
		AssignedAt: now.Add(-time.Hour), Status: assignment.StatusClaimed, RollbackProject: project,
		DispatchTarget: f.pane.ID, OccupancyKey: f.pane.ID, DispatchState: assignment.DispatchPending,
		ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservationIDs: []int{71}, ReservedPaths: []string{"pkg/only.go"},
	}
	store := assignment.NewStore(f.session)
	store.Assignments[a.BeadID] = a
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, ".beads"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(other, alias); err != nil {
		t.Fatal(err)
	}
	f.owners[a.BeadID] = actor
	opts := assignmentClearOptions{expected: []assignment.AssignmentStatus{assignment.StatusClaimed},
		undeliveredOnly: true, abandonedBefore: now.Add(-time.Minute), expectedIdempotencyKey: a.IdempotencyKey, projectDir: alias}
	if _, err := clearStoredAssignmentWithOptions(t.Context(), store, f.session, a, opts); !errors.Is(err, errAssignmentRollbackSkipped) {
		t.Fatalf("wrong project allowed: %v", err)
	}
	f.owners[a.BeadID] = assignment.StableClaimActor("BlueLake", "new-attempt")
	opts.projectDir = project
	if _, err := clearStoredAssignmentWithOptions(t.Context(), store, f.session, a, opts); err == nil || !strings.Contains(err.Error(), "tracker owner changed") {
		t.Fatalf("wrong claim allowed: %v", err)
	}
	if row := store.Get(a.BeadID); row == nil || row.ClearState != assignment.ClearStateNone || len(f.released) > 0 {
		t.Fatalf("changed ownership entered cleanup: row=%+v released=%v", row, f.released)
	}
}

func TestWatchRecoversOnlyAbandonedAutomaticAttempts(t *testing.T) {
	for _, phase := range []string{"claiming", "claimed", "releasing", "released"} {
		t.Run(phase, func(t *testing.T) {
			f := newUndeliveredAssignFixture(t, nil)
			store := assignment.NewStore(f.session)
			project, err := filepath.EvalSymlinks(f.projectDir)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			old := now.Add(-time.Hour)
			req := assignment.AtomicRequest{
				BeadID: "bd-abandoned", IdempotencyKey: "auto-key", AgentName: "BlueLake",
				AgentType: "codex", Target: f.pane.ID, OccupancyKey: f.pane.ID, Pane: f.pane.Index,
				Prompt: "work", IntentSHA256: assignment.PromptSHA256("work"), RollbackProject: project,
			}
			actor := assignment.StableClaimActor(req.AgentName, req.IdempotencyKey)
			if _, err := store.RecordAtomicIntent(req, actor, old); err != nil {
				t.Fatal(err)
			}
			f.owners[req.BeadID] = actor
			if phase != "claiming" {
				if _, err := store.RecordAtomicClaim(req, assignment.ClaimReceipt{
					BeadID: req.BeadID, Actor: actor, Status: "in_progress", ClaimedAt: old,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "releasing" || phase == "released" {
				if _, err := store.BeginClear(t.Context(), req.BeadID, old); err != nil {
					t.Fatal(err)
				}
				if phase == "released" {
					if _, err := store.RecordClearLeasesReleased(t.Context(), req.BeadID); err != nil {
						t.Fatal(err)
					}
				}
			}
			w := NewWatchLoop(f.session, store, &AutoReassignOptions{
				ProjectDir: f.projectDir, IdleThreshold: time.Minute, DryRun: true, Quiet: true,
			})
			w.recoverUndelivered(t.Context(), now)
			w.opts.DryRun = false
			w.recoverUndelivered(t.Context(), old.Add(time.Second))
			if len(f.released) != 0 {
				t.Fatal("dry run or fresh attempt released a claim")
			}
			w.recoverUndelivered(t.Context(), now)
			w.recoverUndelivered(t.Context(), now)
			f.assertReleased(t, req.BeadID)
			if len(f.released) != 1 {
				t.Fatalf("claim releases = %v", f.released)
			}
		})
	}
}

func TestWatchRollbackRevalidatesBeforeRelease(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	now := time.Now().UTC()
	cutoff := now.Add(-time.Minute)
	a := &assignment.Assignment{
		BeadID: "bd-stale", AgentName: "BlueLake", IdempotencyKey: "generation",
		ClaimActor: assignment.StableClaimActor("BlueLake", "generation"),
		AssignedAt: now.Add(-time.Hour), Status: assignment.StatusClaimed, RollbackProject: f.projectDir,
		DispatchTarget: f.pane.ID, OccupancyKey: f.pane.ID, DispatchState: assignment.DispatchPending,
	}
	if !watchRollbackEligible(a, f.projectDir, cutoff) {
		t.Fatal("expected stale pending row")
	}
	for _, change := range []func(*assignment.Assignment){
		func(r *assignment.Assignment) { r.DispatchState = assignment.DispatchSending },
		func(r *assignment.Assignment) { r.DispatchState = "" },
		func(r *assignment.Assignment) { r.DispatchReceiptID = "receipt" },
		func(r *assignment.Assignment) { r.RollbackProject = "" },
		func(r *assignment.Assignment) { r.RollbackProject = t.TempDir() },
		func(r *assignment.Assignment) { r.ClaimActor = "AnotherWorker" },
		func(r *assignment.Assignment) { r.PendingCompletionEventID = "pending" },
		func(r *assignment.Assignment) { r.ReservationStartedAt = &now },
	} {
		changed := *a
		change(&changed)
		if watchRollbackEligible(&changed, f.projectDir, cutoff) {
			t.Fatalf("accepted protected attempt: %+v", changed)
		}
	}
	store := assignment.NewStore(f.session)
	retried := *a
	retried.DispatchStartedAt = &now
	store.Assignments[a.BeadID] = &retried
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	_, err := clearStoredAssignmentWithOptions(t.Context(), store, f.session, a, assignmentClearOptions{
		expected: []assignment.AssignmentStatus{assignment.StatusClaimed}, undeliveredOnly: true,
		expectedIdempotencyKey: a.IdempotencyKey, projectDir: f.projectDir, abandonedBefore: cutoff,
	})
	if !errors.Is(err, errAssignmentRollbackSkipped) || len(f.released) != 0 || store.Get(a.BeadID) == nil {
		t.Fatalf("fresh retry lost its ownership: err=%v released=%v", err, f.released)
	}
}

func TestPlanLiveAssignmentsRefillsAfterEligibilityChanges(t *testing.T) {
	original := getBeadAssignmentDetailsForAssignment
	t.Cleanup(func() { getBeadAssignmentDetailsForAssignment = original })
	project := t.TempDir()
	later := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		live   bv.BeadAssignmentDetails
		reason string
	}{
		{bv.BeadAssignmentDetails{Status: "open", Labels: []string{"operator-gated"}}, "operator_gated"},
		{bv.BeadAssignmentDetails{Status: "in_progress"}, "already_in_progress"},
		{bv.BeadAssignmentDetails{Status: "open", Assignee: "AnotherWorker"}, "already_assigned"},
		{bv.BeadAssignmentDetails{Status: "blocked"}, "blocked_status"},
		{bv.BeadAssignmentDetails{Status: "open", DeferUntil: &later}, "deferred"},
		{bv.BeadAssignmentDetails{Status: "open", OpenChildren: []string{"child"}}, "parent_with_open_children"},
		{bv.BeadAssignmentDetails{Status: "open", IssueType: "epic"}, "container_issue_type"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			getBeadAssignmentDetailsForAssignment = func(_ context.Context, dir, id string) (*bv.BeadAssignmentDetails, error) {
				if dir != project {
					t.Fatalf("read from %q, want %q", dir, project)
				}
				if id == "first" {
					row := tc.live
					row.ID, row.Title = id, "tracker-only text"
					return &row, nil
				}
				return &bv.BeadAssignmentDetails{ID: id, Status: "open"}, nil
			}
			agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc"}}
			candidates := []bv.BeadPreview{{ID: "first", Priority: "P0"}, {ID: "next", Priority: "P1"}}
			opts := &AssignCommandOptions{Strategy: "round-robin", Limit: 1}
			got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.assignments) != 1 || got.assignments[0].BeadID != "next" ||
				len(got.skipped) != 1 || got.skipped[0].BeadID != "first" ||
				got.skipped[0].Reason != tc.reason || got.skipped[0].BeadTitle != "" {
				t.Fatalf("live refill: %+v", got)
			}
		})
	}
}

func TestNewlyUnblockedStillHasInheritedBlocker(t *testing.T) {
	details := &bv.BeadAssignmentDetails{
		ID: "child", Status: "open", BlockedBy: []string{"ancestor-gate"},
		BlockingDependencies: []bv.BeadDependencyState{{ID: "direct", Status: "closed"}},
	}
	candidate, reason, blockers := newlyUnblockedCandidateWithGate("direct", bv.BeadDependentState{ID: "child"}, details, nil)
	if candidate != nil || reason != "blocked_by_dependency" || len(blockers) != 1 || blockers[0] != "ancestor-gate" {
		t.Fatalf("candidate=%v reason=%s blockers=%v", candidate, reason, blockers)
	}
}

func TestWatchIdleHoldReasonUsesLiveOwnershipAndGates(t *testing.T) {
	original := getBeadAssignmentDetailsForAssignment
	t.Cleanup(func() { getBeadAssignmentDetailsForAssignment = original })
	project := t.TempDir()
	current := &assignment.Assignment{BeadID: "task", ClaimActor: "Owner"}
	later := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name string
		row  bv.BeadAssignmentDetails
		held bool
	}{
		{"normal", bv.BeadAssignmentDetails{Status: "in_progress"}, false},
		{"closed", bv.BeadAssignmentDetails{Status: "closed"}, false},
		{"held", bv.BeadAssignmentDetails{Status: "open", Labels: []string{"operator-gated"}}, true},
		{"blocked", bv.BeadAssignmentDetails{Status: "blocked"}, true},
		{"deferred", bv.BeadAssignmentDetails{Status: "deferred"}, true},
		{"scheduled", bv.BeadAssignmentDetails{Status: "in_progress", DeferUntil: &later}, true},
		{"dependency", bv.BeadAssignmentDetails{Status: "in_progress", BlockedBy: []string{"gate"}, Assignee: "Owner"}, true},
		{"other owner", bv.BeadAssignmentDetails{Status: "blocked", Assignee: "Other"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getBeadAssignmentDetailsForAssignment = func(_ context.Context, dir, id string) (*bv.BeadAssignmentDetails, error) {
				if dir != project || id != current.BeadID {
					t.Fatalf("wrong tracker or bead: %q %q", dir, id)
				}
				row := tc.row
				row.ID = id
				return &row, nil
			}
			reason, err := watchIdleHoldReason(t.Context(), project, current)
			if err != nil || (reason != "") != tc.held {
				t.Fatalf("hold reason = %q, err = %v, want held = %v", reason, err, tc.held)
			}
		})
	}
}
