package cli

import (
	"context"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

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
