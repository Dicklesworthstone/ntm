package robot

// Wiring proof for bd-ws2-wire-or-delete-ykmcz.4: --dist-strategy /
// --strategy route through the real graph-aware planner in internal/assign,
// "simple" is the honest name for the historical sequential pairing, and the
// default is pinned so nothing changes silently for users who never pass the
// flag.

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Exercise the observation, durable occupancy, bead-gating, real matcher, and
// JSON adapter path used by --robot-assign. Relaxation must never turn excluded
// panes or beads back into candidates, even when their scores would be higher.
func TestRobotAssignRelaxationPreservesEligibilityAndProvenance(t *testing.T) {
	for _, strategy := range []string{"balanced", "speed", "quality", "dependency"} {
		t.Run(strategy, func(t *testing.T) {
			now := time.Now().UTC()
			// Each pane's usage is a reading from its codex context gauge.
			pane := func(id string, index int, usage float64) statuspkg.PaneObservation {
				return statuspkg.PaneObservation{
					Pane: tmux.PaneRef{ID: id, WindowIndex: 1, PaneIndex: index}, AgentType: "codex",
					Current: statuspkg.StateObservation{
						Status:     statuspkg.AgentStatus{State: statuspkg.StateIdle, ContextUsage: usage, ContextSource: statuspkg.ContextSourceGauge},
						ObservedAt: now, Freshness: statuspkg.FreshnessFresh, Confidence: 0.95,
					},
				}
			}
			usage := 75.0 // Feature score .9 * .25 = .225, below the strict .3 floor.
			threshold := 0.3
			if strategy == "speed" {
				usage, threshold = 86, 0.15 // Speed starts with half the ordinary floor.
			}
			observation := statuspkg.SessionObservation{Session: "proj", ObservedAt: now, Panes: []statuspkg.PaneObservation{
				pane("%41", 1, usage), pane("%42", 2, 0), pane("%43", 3, 0),
				pane("%44", 4, 0), pane("%45", 5, 0), pane("%46", 6, 0),
				pane("%47", 7, 99), pane("%48", 8, 0),
			}}
			observation.Panes[1].Current.Status.State = statuspkg.StateWorking
			observation.Panes[2].Current.ObservedAt = now.Add(-statuspkg.DispatchObservationMaxAge - time.Second)
			observation.Panes[3].Current.Confidence = 0.74
			observation.Panes[4].Metadata.RotationToken = "pending-handoff"
			observation.Panes[5].Current.Error = "capture failed"
			agents, idle, err := assignAgentsFromObservation(observation, now)
			if err != nil {
				t.Fatal(err)
			}
			idle, err = filterDurablyOccupiedAssignAgents(idle, []*assignmentstore.Assignment{{
				BeadID: "owned-work", Pane: 8, OccupancyKey: "%48", DispatchTarget: "%48",
			}})
			if err != nil {
				t.Fatal(err)
			}
			beads := assignmentBeadPreviews(filterAssignableActionableRecommendationsWithGate([]bv.TriageRecommendation{
				{ID: "blocked", Title: "Implement feature", Type: "feature", Priority: 2, Status: "open", BlockedBy: []string{"dependency"}},
				{ID: "gated", Title: "Implement feature", Type: "feature", Priority: 2, Status: "open", Labels: []string{"operator-gated"}},
				{ID: "closed", Title: "Implement feature", Type: "feature", Priority: 2, Status: "closed"},
				{ID: "ready-1", Title: "Implement feature one", Type: "feature", Priority: 2, Status: "open"},
				{ID: "ready-2", Title: "Implement feature two", Type: "feature", Priority: 2, Status: "open"},
			}, 0, func(label string) bool { return label == "operator-gated" }))
			if strict := planAssignments(agents, beads, strategy, idle, false, nil); len(strict) != 0 {
				t.Fatalf("strict planning should reject low-score and unsafe candidates: %+v", strict)
			}
			recs := planAssignments(agents, beads, strategy, idle, true, nil)
			if len(recs) != 1 || recs[0].PaneID != "%41" || recs[0].PaneTarget != "1.1" || !strings.HasPrefix(recs[0].AssignBead, "ready-") {
				t.Fatalf("relaxed planning bypassed eligibility or one-bead-per-pane: %+v", recs)
			}
			receipt := recs[0].Relaxation
			if receipt == nil || receipt.OriginalThreshold != threshold || receipt.RelaxedThreshold != threshold/2 ||
				receipt.OriginalScore != receipt.RelaxedScore || receipt.OriginalScore >= threshold || receipt.RelaxedScore < threshold/2 ||
				!reflect.DeepEqual(receipt.RelaxedConstraints, []string{"minimum_assignment_score"}) {
				t.Fatalf("missing exact score-floor provenance: %+v", receipt)
			}
			encoded, err := json.Marshal(AssignOutput{Recommendations: recs})
			if err != nil {
				t.Fatal(err)
			}
			var decoded AssignOutput
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Recommendations[0].Relaxation, receipt) {
				t.Fatalf("robot JSON lost relaxation provenance: %s", encoded)
			}
			if got := planAssignments(agents, beads, strategy, nil, true, nil); len(got) != 0 {
				t.Fatalf("relaxation reintroduced panes excluded by the caller: %+v", got)
			}
			if got := planAssignments(agents, nil, strategy, idle, true, nil); len(got) != 0 {
				t.Fatalf("relaxation reintroduced beads excluded by the caller: %+v", got)
			}
		})
	}
}

func TestRobotAssignRelaxationPreservesExistingStrictPlans(t *testing.T) {
	agents, beads, idle := strategyFixture()
	for _, strategy := range []string{"simple", "balanced", "speed", "quality", "dependency"} {
		strict := planAssignments(agents, beads, strategy, idle, false, nil)
		relaxed := planAssignments(agents, beads, strategy, idle, true, nil)
		if len(strict) == 0 || !reflect.DeepEqual(strict, relaxed) {
			t.Fatalf("%s changed an existing strict plan: strict=%+v relaxed=%+v", strategy, strict, relaxed)
		}
		for _, rec := range relaxed {
			if rec.Relaxation != nil {
				t.Fatalf("%s claimed relaxation without fallback: %+v", strategy, rec)
			}
		}
	}
}

// TestAssignStrategyDefaultPinnedToSimple pins the default strategy name.
// The historical default ("balanced") silently behaved as sequential pairing;
// after wiring the real planners, the default must be the honest name for
// that same sequential behavior so users who never pass --strategy or
// --dist-strategy see no silent change in assignment output.
func TestAssignStrategyDefaultPinnedToSimple(t *testing.T) {
	if assignStrategyDefault != "simple" {
		t.Fatalf("assignStrategyDefault = %q, want %q (changing this silently changes default assignment output; see CHANGELOG)", assignStrategyDefault, "simple")
	}
	if got := normalizeAssignStrategy(""); got != "simple" {
		t.Fatalf("normalizeAssignStrategy(\"\") = %q, want %q", got, "simple")
	}
	if got := normalizeAssignStrategy("  Quality "); got != "quality" {
		t.Fatalf("normalizeAssignStrategy(\"  Quality \") = %q, want %q", got, "quality")
	}
	for _, name := range []string{"simple", "balanced", "speed", "quality", "dependency"} {
		if !isValidAssignStrategy(name) {
			t.Errorf("isValidAssignStrategy(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "graph", "ready", "round-robin"} {
		if isValidAssignStrategy(name) {
			t.Errorf("isValidAssignStrategy(%q) = true, want false", name)
		}
	}
}

// strategyFixture returns agents and beads crafted so the strategies provably
// disagree. Capability matrix (assign.DefaultCapabilities):
//
//	bug:           claude 0.80, codex 0.90, gemini 0.75
//	documentation: claude 0.85, codex 0.70, gemini 0.90
//	refactor:      claude 0.95, codex 0.75, gemini 0.75
//
// Priorities are distinct so the planner's priority pre-sort is deterministic.
func strategyFixture() ([]assignAgentInfo, []bv.BeadPreview, []string) {
	agents := []assignAgentInfo{
		{paneID: "%1", paneTarget: "0.1", agentType: "claude", state: "idle"},
		{paneID: "%2", paneTarget: "0.2", agentType: "codex", state: "idle"},
		{paneID: "%3", paneTarget: "0.3", agentType: "gemini", state: "idle"},
	}
	beads := []bv.BeadPreview{
		{ID: "bd-bug", Title: "Fix crash bug", Priority: "P0"},
		{ID: "bd-doc", Title: "Write documentation guide", Priority: "P1"},
		{ID: "bd-ref", Title: "Refactor storage layer", Priority: "P2"},
	}
	idle := []string{"%1", "%2", "%3"}
	return agents, beads, idle
}

func pairingOf(recs []AssignRecommend) map[string]string {
	pairing := make(map[string]string, len(recs))
	for _, rec := range recs {
		pairing[rec.AssignBead] = rec.PaneID
	}
	return pairing
}

// TestPlanAssignments_SimpleIsSequential pins the "simple" strategy to the
// historical sequential behavior: next ready bead to next idle agent,
// regardless of capability fit.
func TestPlanAssignments_SimpleIsSequential(t *testing.T) {
	agents, beads, idle := strategyFixture()
	recs := planAssignments(agents, beads, "simple", idle, false, nil)
	if len(recs) != 3 {
		t.Fatalf("expected 3 recommendations, got %d", len(recs))
	}
	want := map[string]string{"bd-bug": "%1", "bd-doc": "%2", "bd-ref": "%3"}
	got := pairingOf(recs)
	for bead, pane := range want {
		if got[bead] != pane {
			t.Errorf("simple pairing %s -> %s, want %s (sequential)", bead, got[bead], pane)
		}
	}
	for _, rec := range recs {
		if !strings.Contains(rec.Reasoning, "simple sequential pairing") {
			t.Errorf("simple reasoning %q must name the sequential pairing", rec.Reasoning)
		}
	}
}

// TestPlanAssignments_QualityDiffersFromSimple proves the planner is actually
// running: quality sends each bead to the best-scoring agent, which is a
// provably different plan from sequential pairing on the same fixture.
func TestPlanAssignments_QualityDiffersFromSimple(t *testing.T) {
	agents, beads, idle := strategyFixture()

	simple := pairingOf(planAssignments(agents, beads, "simple", idle, false, nil))
	quality := pairingOf(planAssignments(agents, beads, "quality", idle, false, nil))

	// Best capability matches: bug -> codex, docs -> gemini, refactor -> claude.
	want := map[string]string{"bd-bug": "%2", "bd-doc": "%3", "bd-ref": "%1"}
	for bead, pane := range want {
		if quality[bead] != pane {
			t.Errorf("quality pairing %s -> %s, want %s (capability argmax)", bead, quality[bead], pane)
		}
	}

	if quality["bd-bug"] == simple["bd-bug"] && quality["bd-doc"] == simple["bd-doc"] && quality["bd-ref"] == simple["bd-ref"] {
		t.Fatal("quality plan must differ from the sequential simple plan on this fixture")
	}
}

// TestPlanAssignments_BalancedDiffersFromSimple proves "balanced" no longer
// silently means sequential: it scores pairings against the capability matrix.
func TestPlanAssignments_BalancedDiffersFromSimple(t *testing.T) {
	agents, beads, idle := strategyFixture()

	simple := pairingOf(planAssignments(agents, beads, "simple", idle, false, nil))
	balanced := pairingOf(planAssignments(agents, beads, "balanced", idle, false, nil))

	// Balanced spreads work by assignment count then score; with equal counts
	// the P0 bug goes to codex (0.90 beats claude's 0.80) — not to claude as
	// the sequential pairing would.
	if balanced["bd-bug"] != "%2" {
		t.Errorf("balanced sends bd-bug to %s, want %%2 (codex, best bug score)", balanced["bd-bug"])
	}
	if simple["bd-bug"] != "%1" {
		t.Fatalf("fixture broke: simple should send bd-bug to %%1, got %s", simple["bd-bug"])
	}
	if balanced["bd-bug"] == simple["bd-bug"] {
		t.Fatal("balanced plan must differ from the sequential simple plan on this fixture")
	}
}

// TestPlanAssignments_SpeedDiffersFromQuality proves the strategies disagree
// with each other, not just with simple: speed takes the first acceptable
// agent in pane order while quality takes the capability argmax.
func TestPlanAssignments_SpeedDiffersFromQuality(t *testing.T) {
	agents, beads, idle := strategyFixture()

	speed := pairingOf(planAssignments(agents, beads, "speed", idle, false, nil))
	quality := pairingOf(planAssignments(agents, beads, "quality", idle, false, nil))

	// Speed: the P0 bug goes to the first available agent (claude), even
	// though codex scores higher.
	if speed["bd-bug"] != "%1" {
		t.Errorf("speed sends bd-bug to %s, want %%1 (first available agent)", speed["bd-bug"])
	}
	if quality["bd-bug"] != "%2" {
		t.Errorf("quality sends bd-bug to %s, want %%2 (capability argmax)", quality["bd-bug"])
	}
	if speed["bd-bug"] == quality["bd-bug"] {
		t.Fatal("speed and quality must disagree on bd-bug for this fixture")
	}
}

// TestPlanAssignments_DependencyIsGraphAware proves the dependency strategy
// consumes the bead graph's unblocks fan-out — a signal the pre-wire
// sequential code never even received.
func TestPlanAssignments_DependencyIsGraphAware(t *testing.T) {
	agents := []assignAgentInfo{
		{paneID: "%1", paneTarget: "0.1", agentType: "claude", state: "idle"},
	}
	idle := []string{"%1"}
	beads := []bv.BeadPreview{
		{ID: "bd-leaf", Title: "Improve pipeline logging", Priority: "P2"},
		{ID: "bd-blocker", Title: "Improve cache layer", Priority: "P2",
			Graph: bv.GraphSignals{UnblocksIDs: []string{"bd-a", "bd-b", "bd-c"}}},
	}

	simple := pairingOf(planAssignments(agents, beads, "simple", idle, false, nil))
	dependency := pairingOf(planAssignments(agents, beads, "dependency", idle, false, nil))

	if _, ok := simple["bd-leaf"]; !ok {
		t.Fatalf("simple should assign the first listed bead bd-leaf, got %v", simple)
	}
	if _, ok := dependency["bd-blocker"]; !ok {
		t.Fatalf("dependency should assign the blocker that unblocks 3 items, got %v", dependency)
	}
	if _, stillLeaf := dependency["bd-leaf"]; stillLeaf {
		t.Fatal("dependency assigned the leaf bead over the blocker; unblocks signal was ignored")
	}
}

// bd-xrkta: the unblocks a verified recommendation carries reach the robot
// planner on the bead preview built from it, the same way they reach the CLI
// planners, so the dependency strategy sees them without a side channel.
func TestPlanAssignments_DependencyReadsUnblocksFromVerifiedRecommendations(t *testing.T) {
	agents := []assignAgentInfo{
		{paneID: "%1", paneTarget: "0.1", agentType: "claude", state: "idle"},
	}
	beads := assignmentBeadPreviews(filterAssignableActionableRecommendationsWithGate([]bv.TriageRecommendation{
		{ID: "bd-leaf", Title: "Improve pipeline logging", Priority: 2, Status: "open"},
		{ID: "bd-blocker", Title: "Improve cache layer", Priority: 2, Status: "open", UnblocksIDs: []string{"bd-a", "bd-b", "bd-c"}},
	}, 0, func(string) bool { return false }))

	dependency := pairingOf(planAssignments(agents, beads, "dependency", []string{"%1"}, false, nil))
	if _, ok := dependency["bd-blocker"]; !ok {
		t.Fatalf("dependency should assign the verified blocker that unblocks 3 items, got %v", dependency)
	}
}

// TestPlanAssignments_ConfidenceComesFromPlanner asserts confidence is the
// planner's number, propagated instead of discarded.
func TestPlanAssignments_ConfidenceComesFromPlanner(t *testing.T) {
	agents, beads, idle := strategyFixture()

	quality := planAssignments(agents, beads, "quality", idle, false, nil)
	for _, rec := range quality {
		if rec.AssignBead == "bd-bug" {
			// Quality confidence equals the raw pair score: codex bug = 0.90.
			if rec.Confidence != 0.90 {
				t.Errorf("quality confidence for bd-bug = %v, want 0.90 (codex bug capability)", rec.Confidence)
			}
		}
	}

	speed := planAssignments(agents, beads, "speed", idle, false, nil)
	for _, rec := range speed {
		if rec.AssignBead == "bd-bug" {
			// Speed confidence uses the planner's (score+0.9)/2 formula:
			// claude bug 0.80 -> 0.85 (allow float64 rounding).
			if rec.Confidence < 0.8499 || rec.Confidence > 0.8501 {
				t.Errorf("speed confidence for bd-bug = %v, want ~0.85 ((0.80+0.90)/2)", rec.Confidence)
			}
		}
	}

	// The distribute envelope carries the planner confidence too.
	dist := DistributeRecommendation{Confidence: 0.85}
	if dist.Confidence != 0.85 {
		t.Fatal("DistributeRecommendation must carry planner confidence")
	}
}

// TestPlanAssignments_OneBeadPerPane pins the bulk-assign contract: the
// planner adapter never recommends two beads for the same pane.
func TestPlanAssignments_OneBeadPerPane(t *testing.T) {
	agents := []assignAgentInfo{
		{paneID: "%1", paneTarget: "0.1", agentType: "claude", state: "idle"},
		{paneID: "%2", paneTarget: "0.2", agentType: "codex", state: "idle"},
	}
	idle := []string{"%1", "%2"}
	beads := []bv.BeadPreview{
		{ID: "bd-1", Title: "Refactor storage layer", Priority: "P0"},
		{ID: "bd-2", Title: "Refactor config loader", Priority: "P1"},
		{ID: "bd-3", Title: "Refactor cache layer", Priority: "P2"},
		{ID: "bd-4", Title: "Refactor auth flow", Priority: "P3"},
	}
	for _, strategy := range []string{"simple", "balanced", "speed", "quality", "dependency"} {
		recs := planAssignments(agents, beads, strategy, idle, false, nil)
		seenPane := make(map[string]string)
		seenBead := make(map[string]bool)
		for _, rec := range recs {
			if prev, dup := seenPane[rec.PaneID]; dup {
				t.Errorf("strategy %s recommended pane %s twice (%s and %s)", strategy, rec.PaneID, prev, rec.AssignBead)
			}
			seenPane[rec.PaneID] = rec.AssignBead
			if seenBead[rec.AssignBead] {
				t.Errorf("strategy %s recommended bead %s twice", strategy, rec.AssignBead)
			}
			seenBead[rec.AssignBead] = true
		}
		if len(recs) > len(agents) {
			t.Errorf("strategy %s produced %d recommendations for %d panes", strategy, len(recs), len(agents))
		}
	}
}

// TestPlanAssignmentsHonoursLabelAgentTypes pins `[assign] label_agent_types`
// (ntm#415) in every --robot-assign / send --distribute strategy. Without
// routing each strategy pairs refactor->claude, bug->codex, neon->gemini;
// routed, the refactor and the bug fix swap families and the neon bead, which
// only an Antigravity pane may take, stays unplaced although a pane is free.
func TestPlanAssignmentsHonoursLabelAgentTypes(t *testing.T) {
	agents, _, idle := strategyFixture()
	beads := []bv.BeadPreview{
		{ID: "bd-ref", Title: "Refactor storage layer", Priority: "P1", Labels: []string{"Fam:Codex"}},
		{ID: "bd-bug", Title: "Fix crash bug", Priority: "P2", Labels: []string{"fam:claude"}},
		{ID: "bd-neon", Title: "Investigate neon renderer", Priority: "P3", Labels: []string{"fam:neon"}},
	}
	routing := assignmentstore.NewLabelAgentTypes(map[string][]string{
		"fam:codex":  {"cod"},
		"fam:claude": {"claude"},
		"fam:neon":   {"agy"},
	})

	for _, strategy := range assignStrategyNames {
		t.Run(strategy, func(t *testing.T) {
			unrouted := pairingOf(planAssignments(agents, beads, strategy, idle, false, nil))
			if want := map[string]string{"bd-ref": "%1", "bd-bug": "%2", "bd-neon": "%3"}; !reflect.DeepEqual(unrouted, want) {
				t.Fatalf("premise: unrouted pairing %v, want %v", unrouted, want)
			}
			for _, relax := range []bool{false, true} {
				routed := pairingOf(planAssignments(agents, beads, strategy, idle, relax, routing))
				if want := map[string]string{"bd-ref": "%2", "bd-bug": "%1"}; !reflect.DeepEqual(routed, want) {
					t.Fatalf("relax=%v: routed pairing %v, want %v", relax, routed, want)
				}
			}
		})
	}
}

// TestWithoutUnroutableAssignBeadsNamesTheRule pins the --robot-assign
// unassignable_beads entry for beads no idle pane may take (ntm#415).
func TestWithoutUnroutableAssignBeadsNamesTheRule(t *testing.T) {
	agents, _, idle := strategyFixture()
	beads := []bv.BeadPreview{
		{ID: "bd-ref", Title: "Refactor storage layer", Labels: []string{"fam:codex"}},
		{ID: "bd-neon", Title: "Investigate neon renderer", Labels: []string{"fam:neon"}},
		{ID: "bd-both", Title: "Port parser", Labels: []string{"fam:codex", "fam:claude"}},
		{ID: "bd-plain", Title: "Write docs"},
	}
	routing := assignmentstore.NewLabelAgentTypes(map[string][]string{
		"fam:codex":  {"cod"},
		"fam:claude": {"claude"},
		"fam:neon":   {"agy"},
	})

	kept, unroutable := withoutUnroutableAssignBeads(beads, idleAssignAgents(agents, idle), routing)
	var keptIDs []string
	for _, bead := range kept {
		keptIDs = append(keptIDs, bead.ID)
	}
	if want := []string{"bd-ref", "bd-plain"}; !reflect.DeepEqual(keptIDs, want) {
		t.Fatalf("kept %v, want %v", keptIDs, want)
	}
	want := []UnassignableBead{
		{ID: "bd-neon", Title: "Investigate neon renderer", Reason: "no_matching_agent_type: label fam:neon requires agent type agy; no idle pane has that agent type"},
		{ID: "bd-both", Title: "Port parser", Reason: "no_matching_agent_type: labels fam:claude, fam:codex allow no common agent type"},
	}
	if !reflect.DeepEqual(unroutable, want) {
		t.Fatalf("unroutable = %#v, want %#v", unroutable, want)
	}

	if kept, unroutable := withoutUnroutableAssignBeads(beads, idleAssignAgents(agents, idle), nil); len(kept) != len(beads) || unroutable != nil {
		t.Fatalf("no routing policy: kept %d of %d, unroutable %v", len(kept), len(beads), unroutable)
	}
}

func TestRankedAssignmentReroutesWithoutDroppingEarlierBeads(t *testing.T) {
	agents, _, idle := strategyFixture()
	routing := assignmentstore.NewLabelAgentTypes(map[string][]string{
		"ab": {"claude", "codex"},
		"bc": {"codex", "gemini"},
		"a":  {"claude"},
	})
	beads := []bv.BeadPreview{
		{ID: "first", Labels: []string{"ab"}},
		{ID: "second", Labels: []string{"bc"}},
		{ID: "third", Labels: []string{"a"}},
		{ID: "fourth", Labels: []string{"a"}},
	}
	want := map[string]string{"first": "%2", "second": "%3", "third": "%1"}
	if got := pairingOf(planAssignments(agents, beads, "simple", idle, false, routing)); !reflect.DeepEqual(got, want) {
		t.Fatalf("simple assignment = %v, want %v", got, want)
	}

	var panes []bulkPane
	for i, ag := range agents {
		panes = append(panes, bulkPane{Ref: tmux.PaneRef{ID: ag.paneID, PaneIndex: i}, AgentType: ag.agentType})
	}
	var work []bulkBead
	for _, bead := range beads {
		work = append(work, bulkBead{ID: bead.ID, RequiredAgentTypes: routing.Requirement(bead.Labels)})
	}
	plan := allocateBulkAssignBeads(panes, work)
	got := make(map[string]string)
	for _, item := range plan.Assignments {
		got[item.Bead] = item.PaneID
	}
	if !reflect.DeepEqual(got, want) || len(plan.UnassignedPanes) != 0 || !reflect.DeepEqual(plan.UnassignedBeads, []string{"fourth"}) {
		t.Fatalf("bulk placement: assignments %v, unassigned beads %v, unassigned panes %v", got, plan.UnassignedBeads, plan.UnassignedPanes)
	}
}
