package cli

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestAssignRelaxFlagReachesBalancedPlanningAndJSON(t *testing.T) {
	previousPressure := collectAssignAllocationPressure
	previousRelax, previousStrategy := assignRelax, assignStrategy
	pressure := assign.AllocationPressure{Available: true, Level: "high", AgentHeadroom: 1}
	collectAssignAllocationPressure = func(context.Context) assign.AllocationPressure { return pressure }
	t.Cleanup(func() {
		collectAssignAllocationPressure = previousPressure
		assignRelax, assignStrategy = previousRelax, previousStrategy
	})
	cmd := newAssignCmd()
	if err := cmd.ParseFlags([]string{"--strategy=balanced", "--relax"}); err != nil {
		t.Fatal(err)
	}
	if !assignRelax || assignStrategy != "balanced" {
		t.Fatal("assign flags did not populate command options")
	}
	// The low score comes from what the observer reports for a busy pane:
	// 94% context used (just under the context_high gate) and a full
	// scrollback backlog, on a P4 refactor where codex is a middling match.
	agents := []assignAgentInfo{{
		pane: tmux.Pane{ID: "%41", Index: 1}, agentType: "codex", state: "idle",
		contextUsage: 0.94, scrollback: strings.Repeat("build output\n", 800),
	}}
	beads := []bv.BeadPreview{{ID: "low-score", Title: "Refactor parser", Priority: "P4"}}
	opts := &AssignCommandOptions{Strategy: assignStrategy}
	strict, strictPlan := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts, true)
	if len(strict) != 0 || strictPlan == nil {
		t.Fatalf("fixture needs an empty strict plan: items=%+v plan=%+v", strict, strictPlan)
	}
	opts.Relax = assignRelax
	items, plan := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts, true)
	if len(items) != 1 || plan == nil || len(plan.Recommendations) != 1 || items[0].PaneID != "%41" || items[0].PromptSent {
		t.Fatalf("relaxed command path did not produce one reviewable assignment: items=%+v plan=%+v", items, plan)
	}
	receipt := items[0].Relaxation
	if receipt == nil || receipt.OriginalThreshold != 0.25 || receipt.RelaxedThreshold != 0.125 ||
		receipt.OriginalScore != items[0].Score || receipt.RelaxedScore != items[0].Score ||
		!reflect.DeepEqual(receipt, plan.Recommendations[0].Relaxation) {
		t.Fatalf("assignment item lost planner provenance: item=%+v plan=%+v", items[0], plan)
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []AssignmentItem
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded[0].Relaxation, receipt) {
		t.Fatalf("CLI JSON lost relaxation provenance: %s", encoded)
	}

	for _, tc := range []struct {
		name   string
		change func(*assignAgentInfo)
	}{
		{"working", func(a *assignAgentInfo) { a.state = "working" }},
		{"context full", func(a *assignAgentInfo) { a.contextUsage = 0.95 }},
		{"negative context", func(a *assignAgentInfo) { a.contextUsage = -0.1 }},
		{"NaN context", func(a *assignAgentInfo) { a.contextUsage = math.NaN() }},
		{"infinite context", func(a *assignAgentInfo) { a.contextUsage = math.Inf(1) }},
		{"negative infinite context", func(a *assignAgentInfo) { a.contextUsage = math.Inf(-1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := agents[0]
			tc.change(&candidate)
			if got, _ := generateAssignmentsEnhancedWithPlan(t.Context(), []assignAgentInfo{candidate}, beads, opts, true); len(got) != 0 {
				t.Fatalf("relaxation bypassed %s: %+v", tc.name, got)
			}
		})
	}
	// Occupancy comes from the session's durable assignment store, the same
	// record `ntm assign` reads; an active row on the pane fills its one slot.
	t.Run("occupied", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		const session = "relax-occupied"
		store := assignment.NewStore(session)
		store.Assignments["bd-held"] = &assignment.Assignment{
			BeadID: "bd-held", Pane: 1, Status: assignment.StatusWorking,
			OccupancyKey: "%41", DispatchTarget: "%41", AssignedAt: time.Now().UTC(),
		}
		if err := store.Save(); err != nil {
			t.Fatalf("save assignment store: %v", err)
		}
		occupied := *opts
		occupied.Session = session
		if got, _ := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, &occupied, true); len(got) != 0 {
			t.Fatalf("relaxation bypassed occupied: %+v", got)
		}
	})
	pressure = assign.AllocationPressure{Available: true, Level: "critical", AgentHeadroom: 0}
	if got, _ := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts, true); len(got) != 0 {
		t.Fatalf("relaxation bypassed critical resource pressure: %+v", got)
	}
}

// ntm#415: every `ntm assign` strategy reads the project's
// `[assign] label_agent_types` policy and places each labelled bead only on a
// pane of an allowed agent type. Each strategy first plans without routing;
// each bead is then routed to the agent type it did not get, so the routed
// plan can only match if the strategy applies the rule.
func TestAssignPlanningRoutesLabelledBeadsForEveryStrategy(t *testing.T) {
	previous := collectAssignAllocationPressure
	collectAssignAllocationPressure = func(context.Context) assign.AllocationPressure {
		return assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2}
	}
	t.Cleanup(func() { collectAssignAllocationPressure = previous })

	agents := []assignAgentInfo{
		{pane: tmux.Pane{ID: "%41", Index: 1}, agentType: "claude", state: "idle"},
		{pane: tmux.Pane{ID: "%42", Index: 2}, agentType: "codex", state: "idle"},
	}
	otherType := map[string]string{"%41": "cod", "%42": "cc"}
	otherPane := map[string]string{"%41": "%42", "%42": "%41"}

	for _, strategy := range []string{"balanced", "round-robin", "quality", "speed", "dependency"} {
		t.Run(strategy, func(t *testing.T) {
			projectDir := t.TempDir()
			opts := &AssignCommandOptions{Strategy: strategy, ProjectDir: projectDir}
			if err := bv.ConfigureProjectLabelAgentTypes(projectDir, nil); err != nil {
				t.Fatal(err)
			}
			beads := []bv.BeadPreview{
				{ID: "feature", Title: "Implement feature", Priority: "P0"},
				{ID: "bug", Title: "Fix bug", Priority: "P1"},
			}
			baseline, _ := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts, true)
			if len(baseline) != 2 {
				t.Fatalf("fixture premise: unrouted plan should place both beads, got %+v", baseline)
			}
			rules := make(map[string][]string)
			want := make(map[string]string)
			for _, item := range baseline {
				rules["route:"+item.BeadID] = []string{otherType[item.PaneID]}
				want[item.BeadID] = otherPane[item.PaneID]
			}
			for i := range beads {
				beads[i].Labels = []string{"route:" + beads[i].ID}
			}
			if err := bv.ConfigureProjectLabelAgentTypes(projectDir, rules); err != nil {
				t.Fatal(err)
			}
			items, _ := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts, true)
			got := make(map[string]string, len(items))
			for _, item := range items {
				got[item.BeadID] = item.PaneID
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("routed plan = %v, want %v (baseline %+v)", got, want, baseline)
			}
		})
	}
}

// ntm#415: a bead whose routing labels match no available pane is reported
// as skipped with reason no_matching_agent_type instead of being planned.
func TestWithoutUnroutableBeadsReportsNoMatchingAgentType(t *testing.T) {
	agents := []assignAgentInfo{
		{pane: tmux.Pane{ID: "%41", Index: 1}, agentType: "claude", state: "idle"},
		{pane: tmux.Pane{ID: "%42", Index: 2}, agentType: "codex", state: "idle"},
	}
	routing := assignment.NewLabelAgentTypes(map[string][]string{
		"fam:neon": {"agy"}, "fam:sol": {"cc"}, "fam:codex": {"cod"},
	})
	beads := []bv.BeadPreview{
		{ID: "plain", Title: "Plain"},
		{ID: "sol", Title: "Sol", Labels: []string{"fam:sol"}},
		{ID: "neon", Title: "Neon", Labels: []string{"fam:neon"}},
		{ID: "conflict", Title: "Conflict", Labels: []string{"fam:sol", "fam:codex"}},
	}
	kept, skipped := withoutUnroutableBeads(beads, agents, routing)
	if len(kept) != 2 || kept[0].ID != "plain" || kept[1].ID != "sol" {
		t.Fatalf("kept = %+v, want plain and sol", kept)
	}
	want := []SkippedItem{
		{BeadID: "neon", BeadTitle: "Neon", Reason: assign.SkipReasonNoMatchingAgentType, Detail: "label fam:neon requires agent type agy; no available pane has that agent type"},
		{BeadID: "conflict", BeadTitle: "Conflict", Reason: assign.SkipReasonNoMatchingAgentType, Detail: "labels fam:codex, fam:sol allow no common agent type"},
	}
	if !reflect.DeepEqual(skipped, want) {
		t.Fatalf("skipped = %+v, want %+v", skipped, want)
	}
	if kept, skipped := withoutUnroutableBeads(beads, agents, nil); len(kept) != len(beads) || len(skipped) != 0 {
		t.Fatalf("without a policy kept=%d skipped=%+v, want every bead kept", len(kept), skipped)
	}
}

// Exercise the planning path used by the assign command, including conversion
// of real pane and bead metadata into the balanced allocation model and back
// into dispatchable assignment items. No pane input is sent by this test.
func TestAssignBalancedPlanningUsesWholeBatchMatching(t *testing.T) {
	previous := collectAssignAllocationPressure
	collectAssignAllocationPressure = func(context.Context) assign.AllocationPressure {
		return assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2}
	}
	t.Cleanup(func() { collectAssignAllocationPressure = previous })

	agents := []assignAgentInfo{
		{pane: tmux.Pane{ID: "%41", Index: 1}, agentType: "claude", state: "idle"},
		{pane: tmux.Pane{ID: "%42", Index: 2}, agentType: "codex", state: "idle"},
	}
	beads := []bv.BeadPreview{
		{ID: "feature", Title: "Implement feature", Priority: "P0"},
		{ID: "bug", Title: "Fix bug", Priority: "P1"},
	}
	// The urgent feature is individually the highest scoring Codex pairing.
	// But Codex's advantage over Claude is larger on the bug. Both tasks fit,
	// so the best total allocation gives the feature to Claude and bug to Codex.
	items, plan := generateAssignmentsEnhancedWithPlan(context.Background(), agents, beads, &AssignCommandOptions{Strategy: "balanced"}, false)
	if plan == nil || len(items) != 2 || plan.Summary.Recommended != 2 {
		t.Fatalf("balanced command path did not return a complete plan: items=%+v plan=%+v", items, plan)
	}
	byBead := make(map[string]AssignmentItem)
	for _, item := range items {
		byBead[item.BeadID] = item
		if item.PromptSent {
			t.Fatal("planning must not report a dispatched prompt")
		}
	}
	if byBead["feature"].AgentType != string(tmux.AgentClaude) || byBead["feature"].PaneID != "%41" {
		t.Fatalf("feature lost its globally selected Claude target: %+v", byBead["feature"])
	}
	if byBead["bug"].AgentType != string(tmux.AgentCodex) || byBead["bug"].PaneID != "%42" {
		t.Fatalf("bug lost its specialist Codex target: %+v", byBead["bug"])
	}
}

// installAssignmentTrackerTools puts fake bv and br first on PATH and returns
// the project they serve: bv answers --robot-triage and --robot-plan with the
// given JSON, and br answers ready and list with the tracked rows.
func installAssignmentTrackerTools(t *testing.T, triage, plan, tracked string) string {
	t.Helper()
	projectDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"bv": "#!/bin/sh\ncase \" $* \" in\n" +
			"  *' --robot-triage '*) printf '%s\\n' '" + triage + "' ;;\n" +
			"  *' --robot-plan '*) printf '%s\\n' '" + plan + "' ;;\n" +
			"  *) printf 'unexpected bv args: %s\\n' \"$*\" >&2; exit 64 ;;\nesac\n",
		"br": "#!/bin/sh\ncase \" $* \" in\n" +
			"  *' ready '*|*' list '*) printf '%s\\n' '" + tracked + "' ;;\n" +
			"  *) printf 'unexpected br args: %s\\n' \"$*\" >&2; exit 64 ;;\nesac\n",
	}
	binDir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	bv.InvalidateTriageCache()
	t.Cleanup(bv.InvalidateTriageCache)
	return projectDir
}

// bd-7wmn6, bd-ggqrd, bd-k62mv: bv's unblocks, PageRank and betweenness reach
// every CLI planner. The leaf bug fix is the better capability match for the
// lone Codex pane and bv ranks it first, so a planner that drops the graph
// signals gives it the pane; one that scores them picks the hub. Breakdowns
// are in bv v0.29.1's --robot-triage shape, where pagerank/betweenness are
// weighted and the *_norm fields are [0,1].
func TestAssignPlanningScoresBVGraphSignals(t *testing.T) {
	projectDir := installAssignmentTrackerTools(t,
		`{"triage":{"recommendations":[`+
			`{"id":"bd-leaf","title":"Fix crash in config parser","type":"bug","status":"open","priority":2,"labels":[],"score":0.52,`+
			`"breakdown":{"pagerank":0.0643,"betweenness":0,"blocker_ratio":0,"pagerank_norm":0.2922,"betweenness_norm":0,"blocker_ratio_norm":0},"reasons":["Stale"],"unblocks_ids":[]},`+
			`{"id":"bd-hub","title":"Schema groundwork","type":"task","status":"open","priority":2,"labels":[],"score":0.40,`+
			`"breakdown":{"pagerank":0.22,"betweenness":0.1,"blocker_ratio":0.13,"pagerank_norm":1,"betweenness_norm":0.5,"blocker_ratio_norm":1},"reasons":["High PageRank"],"unblocks_ids":["bd-a","bd-b","bd-c"]}]}}`,
		`{"plan":{"tracks":[{"track_id":"one","items":[`+
			`{"id":"bd-leaf","title":"Fix crash in config parser","status":"open","priority":2,"unblocks":[]},`+
			`{"id":"bd-hub","title":"Schema groundwork","status":"open","priority":2,"unblocks":["bd-a","bd-b","bd-c"]}]}]}}`,
		`[{"id":"bd-leaf","issue_type":"bug","labels":[]},{"id":"bd-hub","issue_type":"task","labels":[]}]`,
	)
	withAssignAllocationPressure(t, assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 8})

	recs, err := loadActionableRecommendationsForAssignment(t.Context(), projectDir, false)
	if err != nil {
		t.Fatalf("load actionable work: %v", err)
	}
	noGate := func(string) bool { return false }
	ready, skipped := partitionActionableRecommendationsForAssignment(recs, nil, noGate)
	if len(ready) != 2 || len(skipped) != 0 || ready[0].ID != "bd-leaf" {
		t.Fatalf("fixture premise: ready=%+v skipped=%+v, want the leaf ranked before the hub", ready, skipped)
	}
	agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%41", Index: 1}, agentType: "codex", state: "idle"}}
	opts := func(strategy string) *AssignCommandOptions {
		return &AssignCommandOptions{Strategy: strategy, ProjectDir: projectDir}
	}

	assertGraphScored := func(t *testing.T, beads []bv.BeadPreview) {
		t.Helper()
		items, plan := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts("balanced"), true)
		if plan == nil || len(items) != 1 {
			t.Fatalf("items=%+v plan=%+v, want one recommendation", items, plan)
		}
		hub := items[0]
		if hub.BeadID != "bd-hub" {
			t.Fatalf("lone pane went to %s (%s), want the hub that unblocks three beads", hub.BeadID, hub.Reasoning)
		}
		// graph value 1.0*0.55 + 0.5*0.30 + (3/5)*0.15; unblock impact 3/5.
		if c := hub.ScoreComponents; c == nil || c.GraphValue != 0.79 || c.UnblockImpact != 0.6 {
			t.Fatalf("hub score components = %+v, want graph_value 0.79 and unblock_impact 0.6", c)
		}
		if !hasAssignReasonCode(hub, "graph_value") || !hasAssignReasonCode(hub, "unblock_impact") {
			t.Fatalf("hub reason codes = %v, want graph_value and unblock_impact", hub.ReasonCodes)
		}
	}

	t.Run("assign", func(t *testing.T) { assertGraphScored(t, ready) })

	t.Run("watch auto-reassignment", func(t *testing.T) {
		newlyUnblocked := []UnblockedBead{
			{ID: "bd-leaf", PrevBlockers: []string{"bd-done"}, UnblockedByID: "bd-done"},
			{ID: "bd-hub", PrevBlockers: []string{"bd-done"}, UnblockedByID: "bd-done"},
		}
		authorized, skipped := filterNewlyUnblockedByVerifiedPlanWithGate(newlyUnblocked, recs, nil, nil, noGate)
		if len(authorized) != 2 || len(skipped) != 0 {
			t.Fatalf("authorized=%+v skipped=%+v, want both newly unblocked beads verified", authorized, skipped)
		}
		assertGraphScored(t, unblockedBeadPreviews(authorized))
	})

	t.Run("dependency strategy", func(t *testing.T) {
		items := generateAssignmentsEnhanced(t.Context(), agents, ready, opts("dependency"))
		if len(items) != 1 || items[0].BeadID != "bd-hub" || !strings.HasPrefix(items[0].Reasoning, "unblocks 3 items; ") {
			t.Fatalf("dependency plan = %+v, want the lone pane on the hub, citing its 3 unblocks", items)
		}
	})
}

// bd-b9vny: every CLI planner types work from the issue type br verified, and
// falls back to the title only without one. "Add retry to the flaky parser"
// reads as a feature, and bv's stale triage row calls it a task, but br says it
// is a bug, so it must be scored with Claude's bug capability, not its feature
// capability.
func TestAssignPlanningTypesWorkFromVerifiedIssueType(t *testing.T) {
	const title = "Add retry to the flaky parser"
	projectDir := installAssignmentTrackerTools(t,
		`{"triage":{"recommendations":[{"id":"bd-typed","title":"`+title+`","type":"task","status":"open","priority":2,"labels":[],"score":0.5}]}}`,
		`{"plan":{"tracks":[{"track_id":"one","items":[{"id":"bd-typed","title":"`+title+`","status":"open","priority":2,"unblocks":[]}]}]}}`,
		`[{"id":"bd-typed","issue_type":"bug","labels":[]}]`,
	)
	withAssignAllocationPressure(t, assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 8})
	bugCapability := assign.GlobalMatrix().GetScore(tmux.AgentClaude, assign.TaskBug)
	if assign.InferTaskType(title) != assign.TaskFeature || bugCapability == assign.GlobalMatrix().GetScore(tmux.AgentClaude, assign.TaskFeature) {
		t.Fatal("fixture premise: the title must read as a feature, and Claude must score bugs and features differently")
	}

	recs, err := loadActionableRecommendationsForAssignment(t.Context(), projectDir, false)
	if err != nil {
		t.Fatalf("load actionable work: %v", err)
	}
	noGate := func(string) bool { return false }
	ready, skipped := partitionActionableRecommendationsForAssignment(recs, nil, noGate)
	if len(ready) != 1 || len(skipped) != 0 {
		t.Fatalf("ready=%+v skipped=%+v, want the one verified bead", ready, skipped)
	}
	agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%51", Index: 1}, agentType: "claude", state: "idle"}}
	opts := func(strategy string) *AssignCommandOptions {
		return &AssignCommandOptions{Strategy: strategy, ProjectDir: projectDir}
	}
	assertPlannedAsBug := func(t *testing.T, beads []bv.BeadPreview) {
		t.Helper()
		items, _ := generateAssignmentsEnhancedWithPlan(t.Context(), agents, beads, opts("balanced"), true)
		if len(items) != 1 || items[0].ScoreComponents == nil || items[0].ScoreComponents.Capability != bugCapability {
			t.Fatalf("plan = %+v, want capability %.2f (bug) for the bug-typed bead", items, bugCapability)
		}
	}

	t.Run("assign", func(t *testing.T) { assertPlannedAsBug(t, ready) })

	t.Run("watch auto-reassignment", func(t *testing.T) {
		newlyUnblocked := []UnblockedBead{{ID: "bd-typed", PrevBlockers: []string{"bd-done"}, UnblockedByID: "bd-done"}}
		authorized, skipped := filterNewlyUnblockedByVerifiedPlanWithGate(newlyUnblocked, recs, nil, nil, noGate)
		if len(authorized) != 1 || len(skipped) != 0 {
			t.Fatalf("authorized=%+v skipped=%+v, want the bead verified", authorized, skipped)
		}
		assertPlannedAsBug(t, unblockedBeadPreviews(authorized))
	})

	t.Run("legacy strategies", func(t *testing.T) {
		quality := generateAssignmentsEnhanced(t.Context(), agents, ready, opts("quality"))
		if len(quality) != 1 || quality[0].Score != bugCapability {
			t.Fatalf("quality plan = %+v, want score %.2f (bug capability)", quality, bugCapability)
		}
		want := assign.CalculateMatchConfidence("claude", assign.TaskBug, "P2", "speed")
		speed := generateAssignmentsEnhanced(t.Context(), agents, ready, opts("speed"))
		if len(speed) != 1 || speed[0].Score != want {
			t.Fatalf("speed plan = %+v, want confidence %.2f (bug)", speed, want)
		}
	})
}
