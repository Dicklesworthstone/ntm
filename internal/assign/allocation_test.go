package assign

import (
	"math"
	"reflect"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestAllocationRelaxationRetainsHardGatesAndProvenance(t *testing.T) {
	base := AllocationInput{
		BVAvailable: true, MinScore: 0.8,
		Pressure:   AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 1},
		ReadyBeads: []AllocationReadyBead{{ID: "work", Priority: 2, TaskType: TaskFeature}},
		Agents:     []AllocationAgent{{ID: "agent", Session: "proj", Idle: true, AgentType: tmux.AgentCodex}},
	}
	strict := PlanAllocations(base)
	if len(strict.Recommendations) != 0 {
		t.Fatalf("fixture unexpectedly passed strict score threshold: %+v", strict)
	}
	base.Relax = true
	got := PlanAllocations(base)
	if len(got.Recommendations) != 1 {
		t.Fatalf("opt-in score fallback did not place work: %+v", got)
	}
	recommendation := got.Recommendations[0]
	receipt := recommendation.Relaxation
	if receipt == nil || receipt.OriginalThreshold != 0.8 || receipt.RelaxedThreshold != 0.4 ||
		receipt.OriginalScore != recommendation.Score || receipt.RelaxedScore != recommendation.Score ||
		!reflect.DeepEqual(receipt.RelaxedConstraints, []string{"minimum_assignment_score"}) {
		t.Fatalf("missing exact score relaxation provenance: %+v", recommendation)
	}
	for _, tc := range []struct {
		name  string
		alter func(*AllocationInput)
	}{
		{"busy", func(in *AllocationInput) { in.Agents[0].Idle = false }},
		{"context", func(in *AllocationInput) { in.Agents[0].ContextUsage = 0.95 }},
		{"negative context", func(in *AllocationInput) { in.Agents[0].ContextUsage = -0.1 }},
		{"NaN context", func(in *AllocationInput) { in.Agents[0].ContextUsage = math.NaN() }},
		{"infinite context", func(in *AllocationInput) { in.Agents[0].ContextUsage = math.Inf(1) }},
		{"negative infinite context", func(in *AllocationInput) { in.Agents[0].ContextUsage = math.Inf(-1) }},
		{"agent capacity", func(in *AllocationInput) { in.Agents[0].AssignmentLimit, in.Agents[0].ActiveAssignments = 1, 1 }},
		{"session capacity", func(in *AllocationInput) {
			in.Sessions = []AllocationSession{{Name: "proj", AssignmentLimit: 1, ActiveAssignments: 1}}
		}},
		{"critical pressure", func(in *AllocationInput) { in.Pressure.Level, in.Pressure.AgentHeadroom = "critical", 0 }},
		{"no candidates", func(in *AllocationInput) { in.Agents = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.Agents = append([]AllocationAgent(nil), base.Agents...)
			tc.alter(&in)
			if got := PlanAllocations(in); len(got.Recommendations) != 0 {
				t.Fatalf("relaxation bypassed %s: %+v", tc.name, got)
			}
		})
	}
	base.MinScore = 0.25
	base.Relax = false
	strict = PlanAllocations(base)
	base.Relax = true
	if got := PlanAllocations(base); len(strict.Recommendations) == 0 || !reflect.DeepEqual(got, strict) {
		t.Fatalf("relaxation changed a nonempty strict plan: got %+v, want %+v", got, strict)
	}
}

// An unknown context usage is scored at the mean of the plan's valid measured
// readings, and only a measured usage can declare a pane full.
func TestPlanContextUsagesImputesMeasuredMeanAndGatesMeasuredOnly(t *testing.T) {
	got := PlanContextUsages([]ContextReading{
		{Usage: 0.6}, {Unknown: true}, {Usage: 0.2}, {Usage: math.NaN()}, {Usage: 1.5}, {Usage: 0, Unknown: true},
	})
	if got[0] != 0.6 || got[1] != 0.4 || got[2] != 0.2 || !math.IsNaN(got[3]) || got[4] != 1.5 || got[5] != 0.4 {
		t.Fatalf("PlanContextUsages = %v, want measured values kept (invalid ones for the context_invalid gate) and unknown at the valid mean 0.4", got)
	}
	if got := PlanContextUsages([]ContextReading{{Unknown: true}, {Usage: 0.7, Unknown: true}}); got[0] != 0 || got[1] != 0 {
		t.Fatalf("all-unknown PlanContextUsages = %v, want no context for anyone", got)
	}

	plan := func(imputed bool) AllocationPlan {
		return PlanAllocations(AllocationInput{
			BVAvailable: true,
			Pressure:    AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 1},
			ReadyBeads:  []AllocationReadyBead{{ID: "work", Priority: 1, TaskType: TaskFeature}},
			Agents:      []AllocationAgent{{ID: "agent", Session: "proj", Idle: true, AgentType: tmux.AgentCodex, ContextUsage: 0.97, ContextImputed: imputed}},
		})
	}
	if measured := plan(false); len(measured.Recommendations) != 0 {
		t.Fatalf("measured 97%% context was recommended: %+v", measured)
	}
	if imputed := plan(true); len(imputed.Recommendations) != 1 {
		t.Fatalf("imputed 97%% context tripped context_high: %+v", imputed)
	}

	// 0.90 capability x 0.40 free = 0.36 clears the 0.30 score floor, so only
	// the 0.5 MaxContextUsage gate can keep the pane out.
	matcher := &Matcher{matrix: GlobalMatrix(), config: MatcherConfig{MaxContextUsage: 0.5, MinConfidence: 0.3}}
	beads := []Bead{{ID: "work", Priority: 1, TaskType: TaskFeature}}
	if assigned := matcher.AssignTasks(beads, []Agent{{ID: "agent", AgentType: tmux.AgentCodex, Idle: true, ContextUsage: 0.6}}, StrategyBalanced); len(assigned) != 0 {
		t.Fatalf("matcher assigned a pane measured above MaxContextUsage: %+v", assigned)
	}
	if assigned := matcher.AssignTasks(beads, []Agent{{ID: "agent", AgentType: tmux.AgentCodex, Idle: true, ContextUsage: 0.6, ContextImputed: true}}, StrategyBalanced); len(assigned) != 1 {
		t.Fatalf("imputed usage was held to MaxContextUsage: %+v", assigned)
	}
}

func TestAllocationRelaxationPreservesPartiallyFulfilledStrictPlan(t *testing.T) {
	in := AllocationInput{
		BVAvailable: true, MinScore: 0.6,
		Pressure: AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		ReadyBeads: []AllocationReadyBead{
			{ID: "high-score", Priority: 0, TaskType: TaskFeature, PageRank: 1, Betweenness: 1},
			{ID: "low-score", Priority: 4, TaskType: TaskFeature},
		},
		Agents: []AllocationAgent{
			{ID: "one", Session: "proj", Idle: true, AgentType: tmux.AgentCodex},
			{ID: "two", Session: "proj", Idle: true, AgentType: tmux.AgentCodex},
		},
	}
	strict := PlanAllocations(in)
	if len(strict.Recommendations) != 1 || strict.Recommendations[0].BeadID != "high-score" || len(strict.UnassignedBeads) != 1 {
		t.Fatalf("fixture needs a partially fulfilled strict plan: %+v", strict)
	}
	// Show that the second bead really could be added at the relaxed floor.
	in.MinScore /= 2
	if lowered := PlanAllocations(in); len(lowered.Recommendations) != 2 {
		t.Fatalf("fixture needs additional work below the strict floor: %+v", lowered)
	}
	in.MinScore *= 2
	in.Relax = true
	if got := PlanAllocations(in); !reflect.DeepEqual(got, strict) {
		t.Fatalf("relaxation filled or changed a nonempty strict plan: got %+v, want %+v", got, strict)
	}
}

func TestPlanAllocationsEmptyReadyState(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable: true,
		Pressure:    AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		Agents: []AllocationAgent{
			{ID: "cod-1", Session: "alpha", AgentType: tmux.AgentCodex, Idle: true},
		},
	})

	if allocationTestNotEqual(plan.Decision, AllocationDecisionNoReadyWork) {
		t.Fatalf("decision = %s, want %s", plan.Decision, AllocationDecisionNoReadyWork)
	}
	if len(plan.Recommendations) != 0 {
		t.Fatalf("recommendations = %d, want 0", len(plan.Recommendations))
	}
	if len(plan.Logs) != 1 || !hasReason(plan.Logs[0].ReasonCodes, AllocationReasonNoReadyBeads) {
		t.Fatalf("logs missing no-ready reason: %+v", plan.Logs)
	}
}

func TestPlanAllocationsPriorityConflict(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable:        true,
		MaxRecommendations: 1,
		Pressure:           AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		ReadyBeads: []AllocationReadyBead{
			{ID: "bd-urgent", Title: "Urgent fix", TaskType: TaskBug, Priority: 0, PageRank: 0.6, Betweenness: 0.9},
			{ID: "bd-graph", Title: "High graph task", TaskType: TaskBug, Priority: 3, PageRank: 1, Betweenness: 0.5},
		},
		Agents: []AllocationAgent{
			{ID: "cod-1", Session: "alpha", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.90},
		},
	})

	if len(plan.Recommendations) != 1 {
		t.Fatalf("recommendations = %d, want 1", len(plan.Recommendations))
	}
	got := plan.Recommendations[0]
	if allocationTestNotEqual(got.BeadID, "bd-urgent") {
		t.Fatalf("recommended bead = %s, want bd-urgent", got.BeadID)
	}
	if !hasReason(got.ReasonCodes, AllocationReasonPriorityConflict) {
		t.Fatalf("recommendation missing priority reason: %+v", got.ReasonCodes)
	}
}

func TestPlanAllocationsResourcePressurePrefersHeadroom(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable: true,
		Pressure:    AllocationPressure{Available: true, Level: "high", Limiting: []string{"proc_count"}, AgentHeadroom: 1},
		ReadyBeads: []AllocationReadyBead{
			{ID: "bd-heavy", Title: "Heavy feature", TaskType: TaskFeature, Priority: 2, PageRank: 0.9, Betweenness: 0.85, ResourceCost: 0.85},
		},
		Agents: []AllocationAgent{
			{ID: "cod-low", Session: "packed", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.20},
			{ID: "cod-high", Session: "roomy", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.95},
		},
	})

	if len(plan.Recommendations) != 1 {
		t.Fatalf("recommendations = %d, want 1", len(plan.Recommendations))
	}
	got := plan.Recommendations[0]
	if allocationTestNotEqual(got.AgentID, "cod-high") {
		t.Fatalf("recommended agent = %s, want cod-high", got.AgentID)
	}
	if !hasReason(got.ReasonCodes, AllocationReasonResourcePressure) {
		t.Fatalf("recommendation missing resource pressure reason: %+v", got.ReasonCodes)
	}
	if got.ScoreComponents.ResourceFit <= plan.Recommendations[0].Alternatives[0].ScoreComponents.ResourceFit {
		t.Fatalf("selected resource fit = %.3f, alternative = %.3f", got.ScoreComponents.ResourceFit, plan.Recommendations[0].Alternatives[0].ScoreComponents.ResourceFit)
	}
}

func TestPlanAllocationsStarvationAvoidance(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable: true,
		Pressure:    AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		Fairness: AllocationFairness{
			AgentRecentAssignments: map[string]int{"cod-busy": 4},
			StarvedAgents:          []string{"cod-starved"},
		},
		ReadyBeads: []AllocationReadyBead{
			{ID: "bd-next", Title: "Next feature", TaskType: TaskFeature, Priority: 2, PageRank: 1, Betweenness: 0.5},
		},
		Agents: []AllocationAgent{
			{ID: "cod-busy", Session: "alpha", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.90},
			{ID: "cod-starved", Session: "beta", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.90},
		},
	})

	if len(plan.Recommendations) != 1 {
		t.Fatalf("recommendations = %d, want 1", len(plan.Recommendations))
	}
	got := plan.Recommendations[0]
	if allocationTestNotEqual(got.AgentID, "cod-starved") {
		t.Fatalf("recommended agent = %s, want cod-starved", got.AgentID)
	}
	if !hasReason(got.ReasonCodes, AllocationReasonStarvationRisk) {
		t.Fatalf("recommendation missing starvation reason: %+v", got.ReasonCodes)
	}
}

func TestPlanAllocationsMissingBVAndPressureDegradeCleanly(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		ReadyBeads: []AllocationReadyBead{
			{ID: "bd-missing", Title: "Needs fallback data", TaskType: TaskTask, Priority: 2},
		},
		Agents: []AllocationAgent{
			{ID: "cod-1", Session: "fallback", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.80},
		},
	})

	if allocationTestNotEqual(plan.Decision, AllocationDecisionRecommend) {
		t.Fatalf("decision = %s, want %s", plan.Decision, AllocationDecisionRecommend)
	}
	if len(plan.Warnings) != 2 {
		t.Fatalf("warnings = %v, want bv and pressure warnings", plan.Warnings)
	}
	if len(plan.Recommendations) != 1 {
		t.Fatalf("recommendations = %d, want 1", len(plan.Recommendations))
	}
	got := plan.Recommendations[0]
	if !hasReason(got.ReasonCodes, AllocationReasonBVMissing) {
		t.Fatalf("recommendation missing bv fallback reason: %+v", got.ReasonCodes)
	}
	if !hasReason(got.ReasonCodes, AllocationReasonPressureMissing) {
		t.Fatalf("recommendation missing pressure fallback reason: %+v", got.ReasonCodes)
	}
}

func TestPlanAllocationsLogsRequiredFields(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable: true,
		Pressure:    AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		ReadyBeads: []AllocationReadyBead{
			{ID: "bd-log", Title: "Log row", TaskType: TaskBug, Priority: 1, PageRank: 1, Betweenness: 0.5},
		},
		Agents: []AllocationAgent{
			{ID: "cod-1", Session: "alpha", AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.90},
		},
	})

	if len(plan.Logs) == 0 {
		t.Fatal("expected at least one log row")
	}
	row := plan.Logs[0]
	if allocationTestNotEqual(row.BeadID, "bd-log") ||
		allocationTestNotEqual(row.Session, "alpha") ||
		allocationTestNotEqual(row.AgentType, tmux.AgentCodex) {
		t.Fatalf("log row missing required identity fields: %+v", row)
	}
	if row.ScoreComponents.Total == 0 {
		t.Fatalf("log row missing score components: %+v", row.ScoreComponents)
	}
	if allocationTestEqual(row.Decision, "") || len(row.ReasonCodes) == 0 {
		t.Fatalf("log row missing decision or reasons: %+v", row)
	}
	if allocationTestNotEqual(row.Decision, AllocationDecisionRecommend) {
		t.Fatalf("log row decision = %s, want %s", row.Decision, AllocationDecisionRecommend)
	}
}

func TestPlanAllocationsPreservesCanonicalPaneIdentity(t *testing.T) {
	plan := PlanAllocations(AllocationInput{
		BVAvailable: true,
		Pressure:    AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2},
		ReadyBeads:  []AllocationReadyBead{{ID: "ntm-pane", Title: "Topology", Priority: 1}},
		Agents: []AllocationAgent{{
			ID: "cod-1", Session: "alpha", PaneIndex: 1, PaneTarget: "2.1", PaneID: "%91",
			AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.90,
		}},
	})
	if len(plan.Recommendations) != 1 {
		t.Fatalf("recommendations=%d, want 1", len(plan.Recommendations))
	}
	recommendation := plan.Recommendations[0]
	if recommendation.PaneTarget != "2.1" || recommendation.PaneID != "%91" {
		t.Fatalf("recommendation lost canonical pane identity: %+v", recommendation)
	}
}

func allocationTestEqual[T comparable](left, right T) bool {
	return left == right
}

func allocationTestNotEqual[T comparable](left, right T) bool {
	return !allocationTestEqual(left, right)
}

// ntm#415: `[assign] label_agent_types` is a hard requirement. The planner
// must route a labelled bead to an allowed agent type even when another idle
// pane scores higher, must not lift the rule under --relax, and must name it.
func TestPlanAllocationsEnforcesLabelAgentTypeRouting(t *testing.T) {
	routing := assignment.NewLabelAgentTypes(map[string][]string{"fam:claude": {"claude"}})
	// A bug fix scores higher on codex than on claude in the default matrix,
	// so without the rule the planner would pick the codex pane.
	bead := AllocationReadyBead{
		ID: "routed", Title: "Fix crash in parser", TaskType: TaskBug, Priority: 1,
		Labels:             []string{"fam:claude"},
		RequiredAgentTypes: routing.Requirement([]string{"fam:claude"}),
	}
	codex := AllocationAgent{ID: "cod-1", Session: "proj", PaneIndex: 0, AgentType: tmux.AgentCodex, Idle: true, ResourceHeadroom: 0.9}
	claude := AllocationAgent{ID: "cc-2", Session: "proj", PaneIndex: 1, AgentType: tmux.AgentClaude, Idle: true, ResourceHeadroom: 0.9}
	pressure := AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 4}

	unrouted := bead
	unrouted.RequiredAgentTypes = assignment.AgentTypeRequirement{}
	baseline := PlanAllocations(AllocationInput{BVAvailable: true, Pressure: pressure, ReadyBeads: []AllocationReadyBead{unrouted}, Agents: []AllocationAgent{codex, claude}})
	if len(baseline.Recommendations) != 1 || baseline.Recommendations[0].AgentID != "cod-1" {
		t.Fatalf("fixture premise: unrouted bug fix should prefer codex, got %+v", baseline.Recommendations)
	}

	plan := PlanAllocations(AllocationInput{BVAvailable: true, Pressure: pressure, ReadyBeads: []AllocationReadyBead{bead}, Agents: []AllocationAgent{codex, claude}})
	if len(plan.Recommendations) != 1 || plan.Recommendations[0].AgentID != "cc-2" {
		t.Fatalf("routed bead recommendations = %+v, want only cc-2", plan.Recommendations)
	}
	for _, alternative := range plan.Recommendations[0].Alternatives {
		if alternative.AgentID == "cod-1" {
			t.Fatalf("disallowed codex pane offered as an alternative: %+v", alternative)
		}
	}
	var rejected bool
	for _, row := range plan.Logs {
		if row.AgentID == "cod-1" && row.Decision == AllocationDecisionReject && reflect.DeepEqual(row.ReasonCodes, []AllocationReasonCode{AllocationReasonAgentTypeRequired}) {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("plan logs did not reject codex with %q: %+v", AllocationReasonAgentTypeRequired, plan.Logs)
	}

	for _, relax := range []bool{false, true} {
		onlyCodex := PlanAllocations(AllocationInput{BVAvailable: true, Relax: relax, Pressure: pressure, ReadyBeads: []AllocationReadyBead{bead}, Agents: []AllocationAgent{codex}})
		if len(onlyCodex.Recommendations) != 0 || !reflect.DeepEqual(onlyCodex.UnassignedBeads, []string{"routed"}) {
			t.Fatalf("relax=%v: routed bead placed on a codex-only pool: %+v unassigned=%v", relax, onlyCodex.Recommendations, onlyCodex.UnassignedBeads)
		}
	}

	conflicting := bead
	conflicting.RequiredAgentTypes = assignment.NewLabelAgentTypes(map[string][]string{
		"fam:claude": {"cc"}, "fam:codex": {"cod"},
	}).Requirement([]string{"fam:claude", "fam:codex"})
	none := PlanAllocations(AllocationInput{BVAvailable: true, Relax: true, Pressure: pressure, ReadyBeads: []AllocationReadyBead{conflicting}, Agents: []AllocationAgent{codex, claude}})
	if len(none.Recommendations) != 0 {
		t.Fatalf("bead with disjoint routing labels was placed: %+v", none.Recommendations)
	}
}
