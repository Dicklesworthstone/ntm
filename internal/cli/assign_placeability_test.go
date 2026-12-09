package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func placeabilityPane(id string, index int, agentType tmux.AgentType, tags ...string) tmux.Pane {
	return tmux.Pane{ID: id, Index: index, WindowIndex: 0, Type: agentType, Tags: tags}
}

func placeabilityObservation(now time.Time, panes ...statuspkg.PaneObservation) statuspkg.SessionObservation {
	return statuspkg.SessionObservation{Session: "demo", ObservedAt: now, Complete: true, Panes: panes}
}

func observedPane(id string, state statuspkg.AgentState, confidence float64) statuspkg.PaneObservation {
	return statuspkg.PaneObservation{
		Pane: tmux.PaneRef{ID: id},
		Current: statuspkg.StateObservation{
			Status:     statuspkg.AgentStatus{State: state},
			Freshness:  statuspkg.FreshnessFresh,
			Confidence: confidence,
		},
		RawOutput: "output for " + id,
	}
}

// Both assign and assign --watch use this gate at candidate selection. A
// later capture must release the same pane when the footer disappears.
func TestAssignPlaceabilityTracksBackgroundJobs(t *testing.T) {
	pane := placeabilityPane("%1", 1, tmux.AgentClaude)
	pane.Height = 4
	pane.Width = 80
	activity := tmux.PaneActivity{Pane: pane, LastActivity: time.Now().Add(-time.Hour)}
	observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
	const composer = "────────────\n❯ \n────────────\n"
	const jobs = "1 shell, 1 monitor · ↓ to manage"
	for _, tc := range []struct {
		name    string
		output  string
		count   int
		verdict string
	}{
		{"live jobs", composer + jobs, 2, PlaceabilityBackgroundJobs},
		{"jobs only in scrollback", jobs + "\nfinished\n" + composer, 0, PlaceabilityPlaceable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := observer.ObservePaneCapture("demo", activity, tc.output, nil)
			now := observed.Current.ObservedAt
			observation := placeabilityObservation(now, observed)
			verdict, candidate, err := evaluateAssignPane(pane, nil, observation, "", now)
			if err != nil || observed.Current.Status.BackgroundJobCount != tc.count || verdict.Verdict != tc.verdict || (candidate != nil) != (tc.count == 0) {
				t.Fatalf("observation=%+v verdict=%+v candidate=%v error=%v", observed.Current, verdict, candidate, err)
			}
			if tc.count > 0 && (observed.SafeToDispatch() || isRelaxableThinkingPane(observation, pane, "claude", now) || verdict.Detail != "background_job_count=2") {
				t.Fatalf("background work must fence strict and relaxed assignment: %+v", verdict)
			}
		})
	}
}

// TestEvaluateAssignPanePlaceabilityNamesEveryGate pins ntm#306: each gate
// that used to collapse into "no idle agents" now yields its own verdict, in
// evaluation order, and only the pane that clears all of them becomes an agent.
func TestEvaluateAssignPanePlaceabilityNamesEveryGate(t *testing.T) {
	now := time.Now().UTC()
	panes := []tmux.Pane{
		placeabilityPane("%1", 1, tmux.AgentUser),
		placeabilityPane("%2", 2, tmux.AgentClaude),
		placeabilityPane("%3", 3, tmux.AgentCodex),
		placeabilityPane("%4", 4, tmux.AgentCodex),
		placeabilityPane("%5", 5, tmux.AgentCodex),
		placeabilityPane("%6", 6, tmux.AgentCodex),
		placeabilityPane("%7", 7, tmux.AgentCodex),
	}
	stale := observedPane("%6", statuspkg.StateIdle, 0.95)
	stale.Current.Freshness = statuspkg.FreshnessStale
	observation := placeabilityObservation(now,
		observedPane("%1", statuspkg.StateIdle, 0.95),
		observedPane("%2", statuspkg.StateIdle, 0.95),
		observedPane("%3", statuspkg.StateIdle, 0.95),
		observedPane("%4", statuspkg.StateWorking, 0.95),
		observedPane("%5", statuspkg.StateIdle, 0.40),
		stale,
		observedPane("%7", statuspkg.StateIdle, 0.95),
	)
	active := map[string]string{"%3": "ntm-held"}

	agents, verdicts, err := evaluateAssignPanePlaceability(panes, active, observation, "codex", now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(agents) != 1 || agents[0].pane.ID != "%7" || agents[0].agentType != "codex" || agents[0].state != "idle" || agents[0].scrollback != "output for %7" {
		t.Fatalf("agents = %+v, want only pane %%7", agents)
	}
	if len(verdicts) != len(panes) {
		t.Fatalf("got %d verdicts for %d panes", len(verdicts), len(panes))
	}

	want := []struct {
		verdict   string
		detail    string
		state     string
		placeable bool
	}{
		{verdict: PlaceabilityNotAgentPane},
		{verdict: PlaceabilityAgentTypeFiltered, detail: "filter=codex"},
		{verdict: PlaceabilityActiveAssignment, detail: "held by ntm-held", state: "idle"},
		{verdict: PlaceabilityNotIdle, detail: "state=working", state: "working"},
		{verdict: PlaceabilityLowConfidence, detail: "confidence 0.40 outside [0.75, 1.00]", state: "idle"},
		{verdict: PlaceabilityObservationStale, detail: "freshness=stale", state: "idle"},
		{verdict: PlaceabilityPlaceable, state: "idle", placeable: true},
	}
	for i, expected := range want {
		got := verdicts[i]
		if got.PaneID != panes[i].ID || got.PaneTarget != panes[i].Ref().Physical() {
			t.Errorf("verdict %d identity = %s/%s, want %s/%s", i, got.PaneID, got.PaneTarget, panes[i].ID, panes[i].Ref().Physical())
		}
		if got.Verdict != expected.verdict || got.Detail != expected.detail || got.State != expected.state || got.Placeable != expected.placeable {
			t.Errorf("verdict %d = %+v, want verdict=%q detail=%q state=%q placeable=%v", i, got, expected.verdict, expected.detail, expected.state, expected.placeable)
		}
	}
	// The fenced pane reports its observed idle state: "idle and held" is the
	// leaked-claim signature the old output could not show.
	if verdicts[2].Confidence != 0.95 {
		t.Errorf("fenced pane confidence = %.2f, want the observed 0.95", verdicts[2].Confidence)
	}
	// Panes rejected before observation carry no state.
	if verdicts[0].State != "" || verdicts[0].Confidence != 0 || verdicts[1].State != "" {
		t.Errorf("pre-observation rejections must not carry state: %+v %+v", verdicts[0], verdicts[1])
	}
	if verdicts[1].AgentType != "claude" || verdicts[0].AgentType != "user" {
		t.Errorf("agent types = %q/%q, want user/claude", verdicts[0].AgentType, verdicts[1].AgentType)
	}
}

// TestEvaluateAssignPanePlaceabilityFailsClosedOnCandidateEvidence keeps the
// assigner from acting on evidence it cannot trust: a capture error or a missing
// observation on a candidate pane aborts, while the same defect on a pane that
// is excluded anyway (held by an assignment) is reported, not fatal.
func TestEvaluateAssignPanePlaceabilityFailsClosedOnCandidateEvidence(t *testing.T) {
	now := time.Now().UTC()
	panes := []tmux.Pane{placeabilityPane("%1", 1, tmux.AgentClaude)}

	errored := observedPane("%1", statuspkg.StateIdle, 0.95)
	errored.Current.Error = "capture unavailable"
	if _, _, err := evaluateAssignPanePlaceability(panes, nil, placeabilityObservation(now, errored), "", now); err == nil || !strings.Contains(err.Error(), "capture unavailable") {
		t.Fatalf("capture error on a candidate must abort, got %v", err)
	}
	if _, _, err := evaluateAssignPanePlaceability(panes, nil, placeabilityObservation(now), "", now); err == nil || !strings.Contains(err.Error(), "no unique pane") {
		t.Fatalf("missing observation on a candidate must abort, got %v", err)
	}
	if _, _, err := evaluateAssignPanePlaceability(panes, nil, placeabilityObservation(now.Add(-statuspkg.DispatchObservationMaxAge-time.Second), observedPane("%1", statuspkg.StateIdle, 0.95)), "", now); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale session observation must abort, got %v", err)
	}

	agents, verdicts, err := evaluateAssignPanePlaceability(panes, map[string]string{"%1": "ntm-held"}, placeabilityObservation(now, errored), "", now)
	if err != nil {
		t.Fatalf("held pane with a capture error must not abort: %v", err)
	}
	if len(agents) != 0 || len(verdicts) != 1 || verdicts[0].Verdict != PlaceabilityActiveAssignment || verdicts[0].State != "idle" {
		t.Fatalf("held pane verdict = %+v agents=%d", verdicts, len(agents))
	}
}

// TestEvaluateAssignPanePlaceabilityMatchesFenceByPhysicalTarget covers stores
// whose active rows are keyed by window.pane rather than pane ID.
func TestEvaluateAssignPanePlaceabilityMatchesFenceByPhysicalTarget(t *testing.T) {
	now := time.Now().UTC()
	pane := placeabilityPane("%9", 2, tmux.AgentClaude)
	_, verdicts, err := evaluateAssignPanePlaceability([]tmux.Pane{pane}, map[string]string{pane.Ref().Physical(): "ntm-phys"}, placeabilityObservation(now, observedPane("%9", statuspkg.StateIdle, 0.95)), "", now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if verdicts[0].Verdict != PlaceabilityActiveAssignment || verdicts[0].Detail != "held by ntm-phys" {
		t.Fatalf("verdict = %+v, want active_assignment held by ntm-phys", verdicts[0])
	}
}

// TestMarkRoleIneligiblePanesOnlyDowngradesDroppedPlaceablePanes: role gating
// explains the panes it removed and never rewrites an earlier gate's verdict.
func TestMarkRoleIneligiblePanesOnlyDowngradesDroppedPlaceablePanes(t *testing.T) {
	reviewer := placeabilityPane("%1", 1, tmux.AgentClaude, "reviewer")
	implementer := placeabilityPane("%2", 2, tmux.AgentClaude, "implementer")
	untagged := placeabilityPane("%3", 3, tmux.AgentCodex)
	agents := []assignAgentInfo{
		{pane: reviewer, agentType: "claude"},
		{pane: implementer, agentType: "claude"},
		{pane: untagged, agentType: "codex"},
	}
	verdicts := []AssignPanePlaceability{
		{PaneID: "%1", Placeable: true, Verdict: PlaceabilityPlaceable},
		{PaneID: "%2", Placeable: true, Verdict: PlaceabilityPlaceable},
		{PaneID: "%3", Placeable: true, Verdict: PlaceabilityPlaceable},
		{PaneID: "%4", Verdict: PlaceabilityNotIdle, Detail: "state=working"},
	}

	eligible := filterAssignAgentsForTemplate(agents, nil, "impl")
	if len(eligible) != 2 {
		t.Fatalf("impl template kept %d agents, want 2", len(eligible))
	}
	markRoleIneligiblePanes(verdicts, eligible, " IMPL ")

	if verdicts[0].Placeable || verdicts[0].Verdict != PlaceabilityRoleIneligible || verdicts[0].Detail != "template=impl" {
		t.Errorf("reviewer-only pane = %+v, want role_ineligible template=impl", verdicts[0])
	}
	for _, i := range []int{1, 2} {
		if !verdicts[i].Placeable || verdicts[i].Verdict != PlaceabilityPlaceable {
			t.Errorf("surviving pane %d = %+v, want placeable", i, verdicts[i])
		}
	}
	if verdicts[3].Verdict != PlaceabilityNotIdle || verdicts[3].Detail != "state=working" {
		t.Errorf("earlier verdict was rewritten: %+v", verdicts[3])
	}

	// No template filter: nothing is dropped, nothing changes.
	unchanged := []AssignPanePlaceability{{PaneID: "%1", Placeable: true, Verdict: PlaceabilityPlaceable}}
	markRoleIneligiblePanes(unchanged, filterAssignAgentsForTemplate(agents[:1], nil, "custom"), "custom")
	if !unchanged[0].Placeable {
		t.Errorf("pass-through template downgraded a pane: %+v", unchanged[0])
	}
}

func TestPlaceabilityBreakdownFollowsGateOrder(t *testing.T) {
	counts := placeabilityCounts([]AssignPanePlaceability{
		{Verdict: PlaceabilityNotIdle},
		{Verdict: PlaceabilityActiveAssignment},
		{Verdict: PlaceabilityNotIdle},
		{Verdict: PlaceabilityNotAgentPane},
		{Verdict: "future_gate"},
	})
	if got := placeabilityBreakdown(counts); got != "1 not_agent_pane, 1 active_assignment, 2 not_idle, 1 future_gate" {
		t.Fatalf("breakdown = %q", got)
	}
	if placeabilityCounts(nil) != nil {
		t.Fatal("no panes must yield no counts (omitted from JSON)")
	}
	if placeabilityBreakdown(nil) != "" {
		t.Fatal("empty breakdown must render as empty")
	}
}

// TestDisplayAssignOutputEnhancedNamesPlaceabilityGates: the human zero-agent
// path names the gate breakdown and every pane instead of "No idle agents".
func TestDisplayAssignOutputEnhancedNamesPlaceabilityGates(t *testing.T) {
	out := &AssignOutputEnhanced{
		Strategy: "balanced",
		Panes: []AssignPanePlaceability{
			{PaneID: "%11", PaneTarget: "1.1", AgentType: "claude", State: "idle", Confidence: 0.95, Verdict: PlaceabilityActiveAssignment, Detail: "held by ntm-42"},
			{PaneID: "%12", PaneTarget: "1.2", AgentType: "codex", State: "working", Confidence: 0.90, Verdict: PlaceabilityNotIdle, Detail: "state=working"},
			{PaneID: "%13", PaneTarget: "1.3", AgentType: "user", Verdict: PlaceabilityNotAgentPane},
		},
		Summary: AssignSummaryEnhanced{
			TotalBeadCount:  3,
			ActionableCount: 3,
			SkippedCount:    3,
			PlaceabilityCounts: map[string]int{
				PlaceabilityActiveAssignment: 1, PlaceabilityNotIdle: 1, PlaceabilityNotAgentPane: 1,
			},
		},
		Skipped: []SkippedItem{{BeadID: "ntm-1", Reason: SkipReasonNoPlaceableAgents}},
	}

	text, err := captureStdout(t, func() error {
		displayAssignOutputEnhanced(out, false)
		return nil
	})
	if err != nil {
		t.Fatalf("display: %v", err)
	}
	if strings.Contains(text, "No idle agents available") {
		t.Fatalf("output still uses the opaque reason:\n%s", text)
	}
	for _, want := range []string{
		"Reason: No placeable agents (1 not_agent_pane, 1 active_assignment, 1 not_idle)",
		"Panes:",
		"1.1   %11    claude   idle     0.95 active_assignment (held by ntm-42)",
		"1.2   %12    codex    working  0.90 not_idle (state=working)",
		"1.3   %13    user     -           - not_agent_pane",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}

	// With placeable agents but no beads, the pane list is verbose-only.
	withAgents := &AssignOutputEnhanced{
		Strategy: "balanced",
		Panes:    []AssignPanePlaceability{{PaneID: "%11", PaneTarget: "1.1", AgentType: "claude", State: "idle", Confidence: 0.95, Placeable: true, Verdict: PlaceabilityPlaceable}},
		Summary:  AssignSummaryEnhanced{IdleAgents: 1, PlaceabilityCounts: map[string]int{PlaceabilityPlaceable: 1}},
	}
	quiet, _ := captureStdout(t, func() error { displayAssignOutputEnhanced(withAgents, false); return nil })
	if !strings.Contains(quiet, "No ready beads to assign") || strings.Contains(quiet, "Panes:") {
		t.Errorf("non-verbose output with agents should not list panes:\n%s", quiet)
	}
	loud, _ := captureStdout(t, func() error { displayAssignOutputEnhanced(withAgents, true); return nil })
	if !strings.Contains(loud, "ok 1.1   %11    claude   idle     0.95 placeable") {
		t.Errorf("verbose output should list placeable panes:\n%s", loud)
	}
}

// TestAssignOutputEnhancedJSONCarriesPanePlaceability pins the JSON shape:
// existing fields unchanged, one stable new array, and counts in the summary.
func TestAssignOutputEnhancedJSONCarriesPanePlaceability(t *testing.T) {
	out := &AssignOutputEnhanced{
		Strategy:    "balanced",
		Assignments: []AssignmentItem{},
		Skipped:     []SkippedItem{{BeadID: "ntm-1", Reason: SkipReasonNoPlaceableAgents}},
		Panes: []AssignPanePlaceability{
			{PaneID: "%11", PaneTarget: "1.1", AgentType: "claude", State: "idle", Confidence: 0.95, Verdict: PlaceabilityActiveAssignment, Detail: "held by ntm-42"},
			{PaneID: "%13", PaneTarget: "1.3", AgentType: "user", Verdict: PlaceabilityNotAgentPane},
		},
		Summary: AssignSummaryEnhanced{TotalBeadCount: 1, ActionableCount: 1, SkippedCount: 1, PlaceabilityCounts: map[string]int{PlaceabilityActiveAssignment: 1, PlaceabilityNotAgentPane: 1}},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"strategy", "assignments", "skipped", "summary", "pane_placeability"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("JSON missing %q: %s", key, raw)
		}
	}
	panes, ok := doc["pane_placeability"].([]any)
	if !ok || len(panes) != 2 {
		t.Fatalf("pane_placeability = %#v, want 2 entries", doc["pane_placeability"])
	}
	first := panes[0].(map[string]any)
	for key, want := range map[string]any{
		"pane_id": "%11", "pane_target": "1.1", "agent_type": "claude", "state": "idle", "confidence": 0.95,
		"placeable": false, "verdict": "active_assignment", "detail": "held by ntm-42",
	} {
		if first[key] != want {
			t.Errorf("pane_placeability[0].%s = %#v, want %#v", key, first[key], want)
		}
	}
	second := panes[1].(map[string]any)
	for _, absent := range []string{"state", "confidence", "detail"} {
		if _, present := second[absent]; present {
			t.Errorf("pane_placeability[1] should omit %q: %#v", absent, second)
		}
	}
	if second["placeable"] != false || second["verdict"] != "not_agent_pane" {
		t.Errorf("pane_placeability[1] = %#v", second)
	}
	summary := doc["summary"].(map[string]any)
	counts, ok := summary["placeability_counts"].(map[string]any)
	if !ok || counts["active_assignment"] != float64(1) || counts["not_agent_pane"] != float64(1) {
		t.Errorf("summary.placeability_counts = %#v", summary["placeability_counts"])
	}
	if summary["idle_agent_count"] != float64(0) {
		t.Errorf("idle_agent_count must remain: %#v", summary)
	}
	skipped := doc["skipped"].([]any)[0].(map[string]any)
	if skipped["reason"] != "no_placeable_agents" {
		t.Errorf("skipped reason = %#v", skipped["reason"])
	}

	// A result built without pane evaluation omits the new fields entirely,
	// so older-shaped documents stay byte-compatible.
	legacy, _ := json.Marshal(&AssignOutputEnhanced{Strategy: "balanced", Assignments: []AssignmentItem{}, Skipped: []SkippedItem{}})
	if strings.Contains(string(legacy), "pane_placeability") || strings.Contains(string(legacy), "placeability_counts") {
		t.Errorf("unevaluated output must omit placeability fields: %s", legacy)
	}
}

func TestApplyAssignRelaxationAndAllocation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	withAssignAllocationPressure(t, assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 2})
	projectDir := t.TempDir()
	now := time.Now().UTC()

	panes := []tmux.Pane{
		placeabilityPane("%1", 1, tmux.AgentClaude),
		placeabilityPane("%2", 2, tmux.AgentCodex),
		placeabilityPane("%3", 3, tmux.AgentClaude, "reviewer"),
	}

	obsHeld := observedPane("%1", statuspkg.StateWorking, 0.95)
	obsHeld.Current.ObservedAt = now
	obsHeld.RawOutput = "· thinking… (3s)\n"

	obsEligible := observedPane("%2", statuspkg.StateWorking, 0.95)
	obsEligible.Current.ObservedAt = now
	obsEligible.RawOutput = "• Thinking...\n"

	obsReviewer := observedPane("%3", statuspkg.StateWorking, 0.95)
	obsReviewer.Current.ObservedAt = now
	obsReviewer.RawOutput = "· thinking… (3s)\n"

	observation := placeabilityObservation(now, obsHeld, obsEligible, obsReviewer)
	active := map[string]string{"%1": "bd-existing"}

	idleAgents, verdicts, err := evaluateAssignPanePlaceability(panes, active, observation, "", now)
	if err != nil {
		t.Fatalf("evaluateAssignPanePlaceability: %v", err)
	}
	if len(idleAgents) != 0 {
		t.Fatalf("idleAgents = %+v, want 0", idleAgents)
	}

	strictCandidates, strictRelaxed, strictConstraints, strictOrig, strictRel, err := applyAssignRelaxation(
		panes, observation, idleAgents, verdicts, projectDir, "impl", 2, false, now,
	)
	if err != nil {
		t.Fatalf("strict applyAssignRelaxation: %v", err)
	}
	if len(strictCandidates) != 0 || strictRelaxed {
		t.Fatalf("strict candidates = %+v, relaxed = %v; want empty and false", strictCandidates, strictRelaxed)
	}
	if strictConstraints == nil || len(strictConstraints) != 0 {
		t.Fatalf("strictConstraints = %#v, want non-nil empty slice", strictConstraints)
	}
	if strictOrig != 0 || strictRel != 0 {
		t.Fatalf("strict scores = (%v, %v), want (0, 0)", strictOrig, strictRel)
	}

	relaxedCandidates, relaxedFlag, relaxedConstraints, origScore, relaxedScore, err := applyAssignRelaxation(
		panes, observation, idleAgents, verdicts, projectDir, "impl", 2, true, now,
	)
	if err != nil {
		t.Fatalf("relaxed applyAssignRelaxation: %v", err)
	}
	// %1 is fenced by active_assignment; %3 is fenced by reviewer role on impl template; only %2 is relaxed.
	if len(relaxedCandidates) != 1 || relaxedCandidates[0].pane.ID != "%2" || !relaxedCandidates[0].relaxed {
		t.Fatalf("relaxedCandidates = %+v, want only relaxed pane %%2", relaxedCandidates)
	}
	if !relaxedFlag {
		t.Fatal("relaxedFlag = false, want true")
	}
	if len(relaxedConstraints) != 1 || relaxedConstraints[0] != "thinking_state" {
		t.Fatalf("relaxedConstraints = %#v, want [\"thinking_state\"]", relaxedConstraints)
	}
	if origScore != 0 || relaxedScore <= 0 {
		t.Fatalf("scores = (orig=%v, relaxed=%v), want (0, >0)", origScore, relaxedScore)
	}

	beads := []bv.BeadPreview{
		{ID: "bd-101", Title: "Wire relaxed routing", Priority: "P1"},
	}
	items, _ := generateAssignmentsEnhancedWithPlan(t.Context(), relaxedCandidates, beads, &AssignCommandOptions{
		Session:  "demo",
		Strategy: "balanced",
		Template: "impl",
		Relax:    true,
	}, true)
	if len(items) != 1 || items[0].PaneID != "%2" || items[0].BeadID != "bd-101" {
		t.Fatalf("assignments = %+v, want bd-101 assigned to %%2", items)
	}
}

// bd-97pwq: the allocation planner's context_high gate must read the context
// usage the session observer measured, through the constructors `ntm assign`
// actually uses. Each pane below is classified by the real observer from a
// Codex footer, admitted by evaluateAssignPanePlaceability (strict) or
// applyAssignRelaxation (--relax), and planned by the real allocation planner;
// nothing sets contextUsage by hand. The fresh-context rows are the control:
// the same pane, bead, and planner place the bead when context is available.
func TestAssignContextHighGateReadsObservedContextUsage(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	withAssignAllocationPressure(t, assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 8})
	observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
	beads := []bv.BeadPreview{{ID: "bd-ctx", Title: "Implement feature", Priority: "P1"}}
	const composer = "› Ask Codex to do anything\n"

	for _, tc := range []struct {
		name        string
		relax       bool
		output      string
		wantContext float64
		wantPlaced  bool
	}{
		{"idle pane with fresh context", false, composer + "60% context left\n", 0.40, true},
		{"idle pane at 97% context", false, composer + "3% context left\n", 0.97, false},
		{"relaxed thinking pane with fresh context", true, "◐ Thinking\n" + composer + "60% context left\n", 0.40, true},
		{"relaxed thinking pane at 97% context", true, "◐ Thinking\n" + composer + "3% context left\n", 0.97, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pane := placeabilityPane("%61", 1, tmux.AgentCodex)
			pane.Height, pane.Width = 6, 100
			activity := tmux.PaneActivity{Pane: pane, LastActivity: time.Now().Add(-time.Hour)}
			observed := observer.ObservePaneCapture("demo", activity, tc.output, nil)
			now := observed.Current.ObservedAt
			observation := placeabilityObservation(now, observed)
			panes := []tmux.Pane{pane}

			idle, verdicts, err := evaluateAssignPanePlaceability(panes, nil, observation, "", now)
			if err != nil {
				t.Fatalf("evaluateAssignPanePlaceability: %v", err)
			}
			candidates, _, _, _, _, err := applyAssignRelaxation(panes, observation, idle, verdicts, t.TempDir(), "impl", len(beads), tc.relax, now)
			if err != nil {
				t.Fatalf("applyAssignRelaxation: %v", err)
			}
			if len(candidates) != 1 || candidates[0].relaxed != tc.relax {
				t.Fatalf("fixture premise: observed=%+v verdicts=%+v candidates=%+v, want one candidate with relaxed=%v",
					observed.Current, verdicts, candidates, tc.relax)
			}
			if diff := candidates[0].contextUsage - tc.wantContext; diff > 1e-9 || diff < -1e-9 {
				t.Errorf("candidate contextUsage = %v, want the observed %v (status context_usage=%v)",
					candidates[0].contextUsage, tc.wantContext, observed.Current.Status.ContextUsage)
			}

			opts := &AssignCommandOptions{Strategy: "balanced", Template: "impl", Relax: tc.relax}
			items, plan := generateAssignmentsEnhancedWithPlan(t.Context(), candidates, beads, opts, true)
			if plan == nil {
				t.Fatal("balanced strategy must return an allocation plan")
			}
			if tc.wantPlaced {
				if len(items) != 1 || items[0].PaneID != "%61" || items[0].BeadID != "bd-ctx" {
					t.Fatalf("control: items=%+v plan=%+v, want bd-ctx placed on %%61", items, plan)
				}
				return
			}
			if len(items) != 0 || len(plan.Recommendations) != 0 || plan.Decision != assign.AllocationDecisionNoCapacity {
				t.Fatalf("pane at 97%% context was recommended: items=%+v decision=%s recommendations=%+v", items, plan.Decision, plan.Recommendations)
			}
			rejected := false
			for _, row := range plan.Logs {
				if row.BeadID != "bd-ctx" || row.Decision != assign.AllocationDecisionReject {
					continue
				}
				for _, code := range row.ReasonCodes {
					rejected = rejected || code == assign.AllocationReasonContextHigh
				}
			}
			if !rejected {
				t.Fatalf("plan logs = %+v, want a context_high rejection for bd-ctx", plan.Logs)
			}
		})
	}
}

// Most agents print no context gauge (Claude Code never does), so the
// observer cannot say how full their context is. Before this fix that
// unknown reached the planner as 0% used: an unmeasured pane got full context
// headroom and outranked every measured pane for being unmeasured. Each pane
// below is classified by the real observer, admitted by placeability, and
// scored by the real allocation planner; nothing sets contextUsage by hand.
func TestAssignAllocationScoresUnknownContextAtMeasuredMean(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	withAssignAllocationPressure(t, assign.AllocationPressure{Available: true, Level: "normal", AgentHeadroom: 8})
	const (
		codexComposer  = "› Ask Codex to do anything\n"
		claudeComposer = "────────────\n❯ \n────────────\n"
		claudeWarning  = "Tip: This conversation is getting long. Consider starting a new conversation to avoid context issues.\n"
	)
	type paneSpec struct {
		id        string
		agentType tmux.AgentType
		output    string
	}
	// plan observes the panes, plans one feature bead across them, and
	// returns each candidate pane's score components.
	plan := func(t *testing.T, specs ...paneSpec) map[string]assign.AllocationScoreComponents {
		t.Helper()
		observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
		panes := make([]tmux.Pane, 0, len(specs))
		observed := make([]statuspkg.PaneObservation, 0, len(specs))
		for i, spec := range specs {
			pane := placeabilityPane(spec.id, i+1, spec.agentType)
			pane.Height, pane.Width = 6, 100
			activity := tmux.PaneActivity{Pane: pane, LastActivity: time.Now().Add(-time.Hour)}
			panes = append(panes, pane)
			observed = append(observed, observer.ObservePaneCapture("demo", activity, spec.output, nil))
		}
		now := time.Now().UTC()
		idle, verdicts, err := evaluateAssignPanePlaceability(panes, nil, placeabilityObservation(now, observed...), "", now)
		if err != nil {
			t.Fatalf("evaluateAssignPanePlaceability: %v", err)
		}
		if len(idle) != len(specs) {
			t.Fatalf("fixture premise: verdicts=%+v, want every pane placeable", verdicts)
		}
		beads := []bv.BeadPreview{{ID: "bd-ctx", Title: "Implement feature", Priority: "P1"}}
		_, allocation := generateAssignmentsEnhancedWithPlan(t.Context(), idle, beads, &AssignCommandOptions{Strategy: "balanced"}, true)
		if allocation == nil || len(allocation.Recommendations) != 1 {
			t.Fatalf("plan = %+v, want bd-ctx recommended", allocation)
		}
		byPane := make(map[string]assign.AllocationScoreComponents, len(specs))
		for _, recommendation := range allocation.Recommendations {
			byPane[recommendation.PaneID] = recommendation.ScoreComponents
			for _, alternative := range recommendation.Alternatives {
				byPane[alternative.PaneID] = alternative.ScoreComponents
			}
		}
		if len(byPane) != len(specs) {
			t.Fatalf("plan = %+v, want every pane scored for bd-ctx", allocation)
		}
		return byPane
	}
	near := func(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }

	t.Run("unknown claude scores like a measured codex at 60%", func(t *testing.T) {
		got := plan(t,
			paneSpec{"%71", tmux.AgentCodex, codexComposer + "40% context left\n"},
			paneSpec{"%72", tmux.AgentClaude, claudeComposer},
		)
		if !near(got["%72"].ResourceFit, got["%71"].ResourceFit) {
			t.Fatalf("resource fit: unknown claude %.3f, measured codex at 60%% %.3f; unknown context must score at the measured mean",
				got["%72"].ResourceFit, got["%71"].ResourceFit)
		}
	})
	t.Run("unknown pane does not outrank an equally good measured pane", func(t *testing.T) {
		// Two codex panes; the second's footer is off screen, so its context is unknown.
		got := plan(t,
			paneSpec{"%71", tmux.AgentCodex, codexComposer + "40% context left\n"},
			paneSpec{"%72", tmux.AgentCodex, codexComposer},
		)
		if !near(got["%72"].Total, got["%71"].Total) {
			t.Fatalf("total score: unknown codex %.3f, measured codex at 60%% %.3f; the unknown pane must not win for being unmeasured",
				got["%72"].Total, got["%71"].Total)
		}
	})
	t.Run("claude low-context warning costs headroom", func(t *testing.T) {
		got := plan(t,
			paneSpec{"%71", tmux.AgentCodex, codexComposer + "100% context left\n"},
			paneSpec{"%72", tmux.AgentClaude, claudeWarning + claudeComposer},
		)
		// The warning stands for usage above 80%, read as 81% (status
		// contextLowWarningUsage): 0.35*0.81 headroom at the normal-pressure
		// factor of 0.95 is 0.269 of resource fit.
		if drop := got["%71"].ResourceFit - got["%72"].ResourceFit; !near(drop, 0.269) {
			t.Fatalf("resource fit: fresh codex %.3f, warned claude %.3f (drop %.3f), want the warned pane scored at 81%% used",
				got["%71"].ResourceFit, got["%72"].ResourceFit, drop)
		}
	})
	t.Run("nothing measured leaves context out of the ranking", func(t *testing.T) {
		got := plan(t,
			paneSpec{"%71", tmux.AgentCodex, codexComposer},
			paneSpec{"%72", tmux.AgentClaude, claudeComposer},
		)
		for _, pane := range []string{"%71", "%72"} {
			if fit := got[pane].ResourceFit; fit < 0.89 {
				t.Fatalf("%s resource fit %.3f, want no context penalty when no pane is measured (components %+v)", pane, fit, got)
			}
		}
	})
	t.Run("imputed usage cannot trip context_high", func(t *testing.T) {
		// Only the measured pane may be declared full. The unknown pane is
		// scored at the 97% mean but stays a candidate.
		observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
		full := placeabilityPane("%71", 1, tmux.AgentCodex)
		unknown := placeabilityPane("%72", 2, tmux.AgentClaude)
		full.Height, full.Width, unknown.Height, unknown.Width = 6, 100, 6, 100
		idleSince := time.Now().Add(-time.Hour)
		observed := []statuspkg.PaneObservation{
			observer.ObservePaneCapture("demo", tmux.PaneActivity{Pane: full, LastActivity: idleSince}, codexComposer+"3% context left\n", nil),
			observer.ObservePaneCapture("demo", tmux.PaneActivity{Pane: unknown, LastActivity: idleSince}, claudeComposer, nil),
		}
		now := time.Now().UTC()
		idle, verdicts, err := evaluateAssignPanePlaceability([]tmux.Pane{full, unknown}, nil, placeabilityObservation(now, observed...), "", now)
		if err != nil || len(idle) != 2 {
			t.Fatalf("fixture premise: verdicts=%+v err=%v, want both panes placeable", verdicts, err)
		}
		beads := []bv.BeadPreview{{ID: "bd-ctx", Title: "Implement feature", Priority: "P1"}}
		items, allocation := generateAssignmentsEnhancedWithPlan(t.Context(), idle, beads, &AssignCommandOptions{Strategy: "balanced"}, true)
		if len(items) != 1 || items[0].PaneID != "%72" {
			t.Fatalf("items=%+v plan=%+v, want bd-ctx on the unknown pane", items, allocation)
		}
		contextHigh := map[tmux.AgentType]bool{}
		for _, row := range allocation.Logs {
			if row.Decision == assign.AllocationDecisionReject && slices.Contains(row.ReasonCodes, assign.AllocationReasonContextHigh) {
				contextHigh[row.AgentType] = true
			}
		}
		if !contextHigh[tmux.AgentCodex] || contextHigh[tmux.AgentClaude] {
			t.Fatalf("context_high rejections by agent type = %v, want the measured codex only (logs %+v)", contextHigh, allocation.Logs)
		}
	})
}
