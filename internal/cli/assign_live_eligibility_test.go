package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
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

func TestPlanLiveAssignmentsSkipsReservationConflictsAndIntraBatchOverlaps(t *testing.T) {
	originalDetails := getBeadAssignmentDetailsForAssignment
	originalList := listActiveProjectReservations
	t.Cleanup(func() {
		getBeadAssignmentDetailsForAssignment = originalDetails
		listActiveProjectReservations = originalList
	})

	project := t.TempDir()
	now := time.Now().UTC()
	future := agentmail.FlexTime{Time: now.Add(time.Hour)}
	past := agentmail.FlexTime{Time: now.Add(-time.Hour)}
	releasedAt := agentmail.FlexTime{Time: now.Add(-time.Minute)}

	t.Run("active_other_agent_lease_refills_on_same_scan", func(t *testing.T) {
		listActiveProjectReservations = func(_ context.Context, dir string) ([]agentmail.FileReservation, error) {
			if dir != project {
				t.Fatalf("list dir = %q, want %q", dir, project)
			}
			return []agentmail.FileReservation{{
				ID:          1,
				PathPattern: "internal/conflict.go",
				AgentName:   "PeerAgent",
				Exclusive:   true,
				ExpiresTS:   future,
			}}, nil
		}
		getBeadAssignmentDetailsForAssignment = func(_ context.Context, _, id string) (*bv.BeadAssignmentDetails, error) {
			switch id {
			case "task-conflict":
				return &bv.BeadAssignmentDetails{
					ID: id, Title: "Touch internal/side.go and internal/conflict.go", Status: "open",
				}, nil
			case "task-clean":
				return &bv.BeadAssignmentDetails{
					ID: id, Title: "Touch internal/clean.go", Status: "open",
				}, nil
			default:
				return &bv.BeadAssignmentDetails{ID: id, Status: "open"}, nil
			}
		}

		agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc"}}
		candidates := []bv.BeadPreview{
			{ID: "task-conflict", Title: "Conflicting bead", Priority: "P0"},
			{ID: "task-clean", Title: "Clean bead", Priority: "P1"},
		}
		opts := &AssignCommandOptions{Session: "demo", ProjectDir: project, Strategy: "round-robin", Limit: 1, ReserveFiles: true}

		got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.assignments) != 1 || got.assignments[0].BeadID != "task-clean" {
			t.Fatalf("assignments = %+v, want [task-clean]", got.assignments)
		}
		if len(got.skipped) != 1 || got.skipped[0].BeadID != "task-conflict" || got.skipped[0].Reason != SkipReasonReservationConflict {
			t.Fatalf("skipped = %+v, want task-conflict skipped as %s", got.skipped, SkipReasonReservationConflict)
		}
	})

	t.Run("intra_batch_overlap_refills_second_pane_without_rereading_first", func(t *testing.T) {
		listActiveProjectReservations = func(context.Context, string) ([]agentmail.FileReservation, error) {
			return nil, nil
		}
		readCounts := map[string]int{}
		getBeadAssignmentDetailsForAssignment = func(_ context.Context, _, id string) (*bv.BeadAssignmentDetails, error) {
			readCounts[id]++
			switch id {
			case "task-first":
				return &bv.BeadAssignmentDetails{ID: id, Title: "Edit internal/shared.go", Status: "open"}, nil
			case "task-overlap":
				return &bv.BeadAssignmentDetails{ID: id, Title: "Also edit internal/shared.go", Status: "open"}, nil
			case "task-third":
				return &bv.BeadAssignmentDetails{ID: id, Title: "Edit internal/independent.go", Status: "open"}, nil
			default:
				return &bv.BeadAssignmentDetails{ID: id, Status: "open"}, nil
			}
		}

		agents := []assignAgentInfo{
			{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc"},
			{pane: tmux.Pane{ID: "%2", Index: 2}, agentType: "cod"},
		}
		candidates := []bv.BeadPreview{
			{ID: "task-first", Title: "First", Priority: "P0"},
			{ID: "task-overlap", Title: "Overlap", Priority: "P1"},
			{ID: "task-third", Title: "Third", Priority: "P2"},
		}
		opts := &AssignCommandOptions{Session: "demo", ProjectDir: project, Strategy: "round-robin", Limit: 2, ReserveFiles: true}

		got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.assignments) != 2 || got.assignments[0].BeadID != "task-first" || got.assignments[1].BeadID != "task-third" {
			t.Fatalf("assignments = %+v, want [task-first, task-third]", got.assignments)
		}
		if len(got.skipped) != 1 || got.skipped[0].BeadID != "task-overlap" || got.skipped[0].Reason != SkipReasonReservationConflict {
			t.Fatalf("skipped = %+v, want task-overlap skipped as %s", got.skipped, SkipReasonReservationConflict)
		}
		if readCounts["task-first"] != 1 {
			t.Fatalf("task-first read count = %d, want 1", readCounts["task-first"])
		}
	})

	t.Run("same_agent_and_inactive_or_shared_leases_do_not_conflict", func(t *testing.T) {
		listActiveProjectReservations = func(context.Context, string) ([]agentmail.FileReservation, error) {
			return []agentmail.FileReservation{
				{ID: 1, PathPattern: "internal/self.go", AgentName: "demo_cc_1", Exclusive: true, ExpiresTS: future},
				{ID: 2, PathPattern: "internal/self.go", AgentName: "PeerShared", Exclusive: false, ExpiresTS: future},
				{ID: 3, PathPattern: "internal/self.go", AgentName: "PeerExpired", Exclusive: true, ExpiresTS: past},
				{ID: 4, PathPattern: "internal/self.go", AgentName: "PeerReleased", Exclusive: true, ExpiresTS: future, ReleasedTS: &releasedAt},
			}, nil
		}
		getBeadAssignmentDetailsForAssignment = func(_ context.Context, _, id string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: id, Title: "Edit internal/self.go", Status: "open"}, nil
		}

		agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc"}}
		candidates := []bv.BeadPreview{{ID: "task-self", Title: "Self", Priority: "P0"}}
		opts := &AssignCommandOptions{Session: "demo", ProjectDir: project, Strategy: "round-robin", Limit: 1, ReserveFiles: true}

		got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.assignments) != 1 || got.assignments[0].BeadID != "task-self" || len(got.skipped) != 0 {
			t.Fatalf("assignments=%+v skipped=%+v, want [task-self] with no skips", got.assignments, got.skipped)
		}
	})

	t.Run("explicit_beads_not_auto_skipped", func(t *testing.T) {
		listCalled := false
		listActiveProjectReservations = func(context.Context, string) ([]agentmail.FileReservation, error) {
			listCalled = true
			return []agentmail.FileReservation{{
				ID: 1, PathPattern: "internal/conflict.go", AgentName: "PeerAgent", Exclusive: true, ExpiresTS: future,
			}}, nil
		}
		getBeadAssignmentDetailsForAssignment = func(_ context.Context, _, id string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: id, Title: "Edit internal/conflict.go", Status: "open"}, nil
		}

		agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc"}}
		candidates := []bv.BeadPreview{{ID: "task-conflict", Title: "Explicit", Priority: "P0"}}
		opts := &AssignCommandOptions{
			Session: "demo", ProjectDir: project, Strategy: "round-robin", Limit: 1, ReserveFiles: true,
			BeadIDs: []string{"task-conflict"},
		}

		got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
		if err != nil {
			t.Fatal(err)
		}
		if listCalled {
			t.Fatal("expected explicit --beads planning to skip active reservation prefetch")
		}
		if len(got.assignments) != 1 || got.assignments[0].BeadID != "task-conflict" {
			t.Fatalf("assignments = %+v, want [task-conflict]", got.assignments)
		}
	})
}

func TestExecuteAssignmentsWithConflictFallbackRefillsSameScanOnTOCTOUConflict(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	// Allow fake tmux delivery commands so the fallback bead completes full atomic dispatch.
	line := strings.Join([]string{
		f.pane.ID, "1", f.pane.Title, "codex", "120", "40", "1", "4242", "0", "cod", "", "", "0", "[]",
	}, tmux.FieldSeparator)
	script := "#!/bin/sh\n" +
		"case \"${1:-}\" in\n" +
		"  list-panes) printf '%s\\n' '" + line + "'; exit 0 ;;\n" +
		"  display-message)\n" +
		"    case \"$*\" in\n" +
		"      *@ntm_agent_type*) printf '[cod]\\n' ;;\n" +
		"      *) printf '[]\\n' ;;\n" +
		"    esac\n" +
		"    exit 0 ;;\n" +
		"  capture-pane) printf '› \\n'; exit 0 ;;\n" +
		"esac\n" +
		"exit 0\n"
	deliveryBin := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(deliveryBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", deliveryBin)
	client := tmux.NewClient("")
	client.MaxSendDelay = time.Millisecond
	tmux.DefaultClient = client

	am := newPartialGrantAgentMail(t)
	t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")

	previousActionable := getActionableRecommendationsForAssign
	previousCycles := checkAssignCycles
	previousList := listActiveProjectReservations
	t.Cleanup(func() {
		getActionableRecommendationsForAssign = previousActionable
		checkAssignCycles = previousCycles
		listActiveProjectReservations = previousList
	})

	// Simulate TOCTOU: planning sees no active leases, then file_reservation_paths
	// returns a partial grant + conflict for task-conflict's second path.
	listActiveProjectReservations = func(context.Context, string) ([]agentmail.FileReservation, error) {
		return nil, nil
	}
	checkAssignCycles = func(context.Context, string, bool) ([][]string, error) { return nil, nil }
	getActionableRecommendationsForAssign = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{
			{ID: "task-conflict", Title: "Conflicting top bead", Type: "task", Status: "open", Priority: 0, Score: 0.9},
			{ID: "task-clean", Title: "Clean fallback bead", Type: "task", Status: "open", Priority: 1, Score: 0.5},
		}, nil
	}
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _, id string) (*bv.BeadAssignmentDetails, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var details *bv.BeadAssignmentDetails
		switch id {
		case "task-conflict":
			details = &bv.BeadAssignmentDetails{
				ID: id, Title: "Conflicting top bead", IssueType: "task", Status: "open",
				Description: "Edit `internal/side.go` and `internal/conflict.go`.",
			}
		case "task-clean":
			details = &bv.BeadAssignmentDetails{
				ID: id, Title: "Clean fallback bead", IssueType: "task", Status: "open",
				Description: "Edit `internal/clean.go`.",
			}
		default:
			details = &bv.BeadAssignmentDetails{ID: id, IssueType: "task", Status: "open"}
		}
		if owner := f.owners[id]; owner != "" {
			details.Status, details.Assignee = "in_progress", owner
		}
		return details, nil
	}

	opts := &AssignCommandOptions{
		Session:       f.session,
		ProjectDir:    f.projectDir,
		Template:      "impl",
		Quiet:         true,
		Auto:          true,
		Timeout:       10 * time.Second,
		ReserveFiles:  true,
		NoCASS:        true,
		policyProject: f.projectDir,
	}

	out, err := getAssignOutputEnhanced(t.Context(), opts)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(out.Assignments) != 1 || out.Assignments[0].BeadID != "task-conflict" {
		t.Fatalf("initial plan = %+v, want [task-conflict]", out.Assignments)
	}

	if err := executeAssignmentsWithConflictFallback(t.Context(), f.session, out, opts); err != nil {
		t.Fatalf("executeAssignmentsWithConflictFallback: %v (errors=%v)", err, out.Errors)
	}
	if len(out.Assignments) != 1 || out.Assignments[0].BeadID != "task-clean" || !out.Assignments[0].PromptSent {
		t.Fatalf("final assignments = %+v, want [task-clean (PromptSent=true)]", out.Assignments)
	}
	foundConflictSkip := false
	for _, skip := range out.Skipped {
		if skip.BeadID == "task-conflict" && skip.Reason == SkipReasonReservationConflict {
			foundConflictSkip = true
		}
	}
	if !foundConflictSkip {
		t.Fatalf("skipped = %+v, want task-conflict with reason %s", out.Skipped, SkipReasonReservationConflict)
	}
	if opts.excludeBeadIDs != nil {
		t.Fatalf("opts.excludeBeadIDs mutated to %v; exclusions must stay scan-local", opts.excludeBeadIDs)
	}

	f.mu.Lock()
	conflictOwner := f.owners["task-conflict"]
	cleanOwner := f.owners["task-clean"]
	f.mu.Unlock()
	if conflictOwner != "" {
		t.Fatalf("task-conflict still claimed by %q after TOCTOU rollback", conflictOwner)
	}
	if cleanOwner == "" {
		t.Fatal("task-clean was not claimed on fallback pass")
	}

	am.mu.Lock()
	releasedCount := len(am.releasedIDs)
	activeCount := len(am.active)
	am.mu.Unlock()
	if releasedCount != 1 {
		t.Fatalf("released reservation IDs = %d, want 1 (partial grant rolled back)", releasedCount)
	}
	if activeCount != 1 {
		t.Fatalf("active reservations = %d, want 1 (only task-clean)", activeCount)
	}

	// Explicit --beads must stay fail-closed and never substitute another bead.
	explicitOpts := *opts
	explicitOpts.BeadIDs = []string{"task-conflict"}
	explicitOut := &AssignOutputEnhanced{Assignments: []AssignmentItem{{
		BeadID: "task-conflict", BeadTitle: "Conflicting top bead", Pane: f.pane.Index,
		PaneTarget: assignmentPaneTarget(f.pane), PaneID: f.pane.ID, AgentType: "codex", AgentName: "BlueLake",
	}}}
	if err := executeAssignmentsWithConflictFallback(t.Context(), f.session, explicitOut, &explicitOpts); err == nil {
		t.Fatal("expected explicit --beads conflict to fail closed without fallback")
	}
}
