package coordinator

import (
	"context"
	"math"
	"reflect"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/persona"
)

// Exercise the production planner that AssignWork calls, not just a synthetic
// matrix: the first agent has both a file specialization and an implementation
// persona, so taking its single highest score wastes the latter specialization.
func TestScoreAndSelectAssignmentsOptimizesWholeBatch(t *testing.T) {
	t.Parallel()
	agents := []*AgentState{
		{PaneID: "%1", PaneIndex: 1, AgentType: "test-provider", AgentMailName: "FirstAgent", Profile: &persona.Persona{
			Tags: []string{"implementation"}, FocusPatterns: []string{"src/*.go"},
		}},
		{PaneID: "%2", PaneIndex: 2, AgentType: "test-provider", AgentMailName: "SecondAgent"},
	}
	recommendations := []bv.TriageRecommendation{
		{ID: "ntm-test", Title: "Test src/x.go", Type: "task", Status: "open", Score: 1.0},
		{ID: "ntm-build", Title: "Implement delivery", Type: "task", Status: "open", Score: 0.1},
	}
	selected := ScoreAndSelectAssignments(agents, recommendations, ScoreConfig{UseAgentProfiles: true}, nil)
	if len(selected) != 2 {
		t.Fatalf("selected %d assignments, want 2: %+v", len(selected), selected)
	}
	got := make(map[string]string)
	total := 0.0
	for _, selection := range selected {
		got[selection.Agent.PaneID] = selection.Recommendation.ID
		total += selection.TotalScore
		work := selection.Assignment
		if work == nil || work.AgentPaneID != selection.Agent.PaneID ||
			work.AgentMailName != selection.Agent.AgentMailName ||
			work.BeadID != selection.Recommendation.ID || work.Score != selection.TotalScore {
			t.Fatalf("lost or mixed dispatch metadata: %+v", selection)
		}
	}
	if want := map[string]string{"%1": "ntm-build", "%2": "ntm-test"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pairings = %v, want %v", got, want)
	}
	if math.Abs(total-1.25) > 1e-12 {
		t.Fatalf("batch score = %v, want 1.25 (greedy produces 1.20)", total)
	}
	if selected[0].TotalScore < selected[1].TotalScore {
		t.Fatal("dispatch order must remain highest-score first")
	}
}

func TestScoreAndSelectAssignmentsMatchingRetainsSemanticGates(t *testing.T) {
	t.Parallel()
	agents := []*AgentState{nil, {PaneID: " "}, {PaneID: "%1"}, {PaneID: "%2"}}
	recommendations := []bv.TriageRecommendation{
		{ID: "ntm-open", Title: "Implement delivery", Type: "task", Status: "open", Score: 1},
		{ID: "ntm-closed", Type: "task", Status: "closed", Score: 100},
		{ID: "ntm-blocked", Type: "task", Status: "open", BlockedBy: []string{"dependency"}, Score: 100},
		{ID: "ntm-epic", Type: "epic", Status: "open", Score: 100},
		{ID: "ntm-inf", Type: "task", Status: "open", Score: math.Inf(1)},
		{ID: "ntm-nan", Type: "task", Status: "open", Score: math.NaN()},
		{ID: "", Type: "task", Status: "open", Score: 100},
	}
	for _, label := range bv.OperatorGatedLabels() {
		recommendations = append(recommendations, bv.TriageRecommendation{
			ID: "ntm-operator-" + label, Type: "task", Status: "open", Labels: []string{label}, Score: 100,
		})
	}
	selected := ScoreAndSelectAssignments(agents, recommendations, ScoreConfig{}, nil)
	if len(selected) != 1 || selected[0].Recommendation.ID != "ntm-open" {
		t.Fatalf("matching admitted gated or malformed work: %+v", selected)
	}
}

func TestScoreAndSelectAssignmentsPriorityTiersPreserveRouting(t *testing.T) {
	t.Parallel()
	agents := []*AgentState{
		{PaneID: "%1", AgentType: "cc"},
		{PaneID: "%2", AgentType: "cod"},
	}
	recommendations := []bv.TriageRecommendation{
		{ID: "backlog", Type: "task", Status: "open", Priority: 4, Score: 1000},
		{ID: "unrunnable", Type: "task", Status: "open", Priority: 0, Score: 100, Labels: []string{"fam:grok"}},
		{ID: "next", Type: "task", Status: "open", Priority: 1, Score: 0.6, Labels: []string{"fam:codex"}},
		{ID: "urgent", Type: "task", Status: "open", Priority: 0, Score: 0.05, Labels: []string{"fam:claude"}},
	}
	config := ScoreConfig{
		LabelAgentTypes: assignmentstore.NewLabelAgentTypes(map[string][]string{
			"fam:claude": {"cc"},
			"fam:codex":  {"cod"},
			"fam:grok":   {"grok"},
		}),
	}
	selected := ScoreAndSelectAssignments(agents, recommendations, config, nil)
	if len(selected) != 2 || selected[0].Assignment.BeadID != "urgent" || selected[0].Assignment.AgentPaneID != "%1" ||
		selected[1].Assignment.BeadID != "next" || selected[1].Assignment.AgentPaneID != "%2" {
		t.Fatalf("priority-tier admission or dispatch order lost hard routing: %+v", selected)
	}
	if selected[0].TotalScore >= selected[1].TotalScore {
		t.Fatal("fixture must put higher-priority work ahead of the higher scoring lower tier")
	}
}

// Exercise the actual coordinator assignment surface with a stale triage
// ranking. The tracker promoted one bead and demoted the graph-score leader:
// live priority must determine which work is claimed, reserved and delivered.
func TestAssignWorkUsesLivePrioritiesBeforeScoring(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "coordinator-live-priority"), t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	addEligibleCoordinatorAgent(c, "%1", "BlueLake")
	recommendations := []bv.TriageRecommendation{
		{ID: "was-urgent", Title: "Previously urgent", Type: "task", Status: "open", Priority: 0, Score: 100},
		{ID: "normal", Title: "Ordinary work", Type: "task", Status: "open", Priority: 1, Score: 1},
		{ID: "now-urgent", Title: "Newly urgent", Type: "task", Status: "open", Priority: 4, Score: 0.1},
	}
	before := append([]bv.TriageRecommendation(nil), recommendations...)
	livePriorities := map[string]int{"was-urgent": 4, "normal": 1, "now-urgent": 0}
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		priority, ok := livePriorities[beadID]
		if !ok {
			t.Fatalf("unexpected work item %q", beadID)
		}
		return &bv.BeadAssignmentDetails{
			ID: beadID, Title: "Live " + beadID, IssueType: "task", Status: "open", Priority: priority,
		}, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return recommendations, nil
	}
	c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory("mail-live-priority")

	results, err := c.AssignWork(t.Context())
	if err != nil || len(results) != 1 || !results[0].Success || !results[0].MessageSent {
		t.Fatalf("AssignWork results=%+v error=%v", results, err)
	}
	work := results[0].Assignment
	if work == nil || work.BeadID != "now-urgent" || work.Priority != 0 || work.AgentPaneID != "%1" {
		t.Fatalf("stale triage priority or score displaced live P0: %+v", work)
	}
	store, err := assignmentstore.LoadStoreStrictReadOnly(c.session)
	if err != nil {
		t.Fatal(err)
	}
	active := store.ListActive()
	if len(active) != 1 || active[0].BeadID != "now-urgent" || active[0].DispatchState != assignmentstore.DispatchSent {
		t.Fatalf("durable dispatch disagrees with the priority decision: %+v", active)
	}
	if !reflect.DeepEqual(recommendations, before) {
		t.Fatal("coordinator changed the shared triage snapshot")
	}
}
