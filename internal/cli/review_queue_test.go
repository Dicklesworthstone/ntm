package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func newReviewQueueTestStore(t *testing.T) *assignment.AssignmentStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return assignment.NewStore("test-session")
}

// =============================================================================
// detectIdleAgents
// =============================================================================

func TestDetectIdleAgents_AllIdle(t *testing.T) {

	store := newReviewQueueTestStore(t)
	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
		{Index: 1, Title: "__cc_1", Active: true},
		{Index: 2, Title: "__cod_1", Active: true},
	}

	idle := detectIdleAgents(store, panes, "", 0)

	if len(idle) != 2 {
		t.Fatalf("expected 2 idle agents, got %d", len(idle))
	}
	if idle[0].Pane != 1 {
		t.Errorf("first idle pane should be 1, got %d", idle[0].Pane)
	}
	if idle[1].Pane != 2 {
		t.Errorf("second idle pane should be 2, got %d", idle[1].Pane)
	}
}

func TestDetectIdleAgents_BusyAgentExcluded(t *testing.T) {

	store := newReviewQueueTestStore(t)
	_, _ = store.Assign("bd-123", "Fix bug", 1, "claude", "", "")

	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
		{Index: 1, Title: "__cc_1", Active: true},
		{Index: 2, Title: "__cod_1", Active: true},
	}

	idle := detectIdleAgents(store, panes, "", 0)

	if len(idle) != 1 {
		t.Fatalf("expected 1 idle agent, got %d", len(idle))
	}
	if idle[0].Pane != 2 {
		t.Errorf("idle pane should be 2, got %d", idle[0].Pane)
	}
}

func TestDetectIdleAgents_MultiWindowOccupancyKeyDoesNotCollide(t *testing.T) {
	store := newReviewQueueTestStore(t)
	now := time.Now().UTC()
	store.Assignments["bd-w0"] = &assignment.Assignment{
		BeadID:         "bd-w0",
		Pane:           1,
		OccupancyKey:   "%1",
		DispatchTarget: "%1",
		AgentType:      "claude",
		Status:         assignment.StatusWorking,
		AssignedAt:     now,
	}

	panes := []tmux.Pane{
		{ID: "%0", WindowIndex: 0, Index: 0, Title: "user", Type: tmux.AgentUser},
		{ID: "%1", WindowIndex: 0, Index: 1, Title: "proj__cc_1", Type: tmux.AgentClaude},
		{ID: "%2", WindowIndex: 1, Index: 1, Title: "proj__cod_1", Type: tmux.AgentCodex},
	}

	idle := detectIdleAgents(store, panes, "", 0)
	if len(idle) != 1 || idle[0].PaneID != "%2" {
		t.Fatalf("expected only window 1 pane %%2 idle, got %+v", idle)
	}

	// Session-prefixed W.P OccupancyKey ("proj:1.1") must mark %2 busy too.
	store.Assignments["bd-w1"] = &assignment.Assignment{
		BeadID:       "bd-w1",
		Pane:         1,
		OccupancyKey: "proj:1.1",
		AgentType:    "codex",
		Status:       assignment.StatusWorking,
		AssignedAt:   now,
	}
	if idle := detectIdleAgents(store, panes, "", 0); len(idle) != 0 {
		t.Fatalf("expected 0 idle panes when proj:1.1 is working, got %+v", idle)
	}

	// Legacy bare target ("proj:.2" / "2") on a unique pane index must fall back to bare index and mark it busy.
	singleWindow := []tmux.Pane{
		{ID: "%0", WindowIndex: 0, Index: 0, Title: "user", Type: tmux.AgentUser},
		{ID: "%8", WindowIndex: 0, Index: 2, Title: "proj__cc_2", Type: tmux.AgentClaude},
	}
	legacyStore := newReviewQueueTestStore(t)
	legacyStore.Assignments["bd-legacy"] = &assignment.Assignment{
		BeadID:         "bd-legacy",
		Pane:           2,
		OccupancyKey:   "2",
		DispatchTarget: "proj:.2",
		AgentType:      "claude",
		Status:         assignment.StatusWorking,
		AssignedAt:     now,
	}
	if idle := detectIdleAgents(legacyStore, singleWindow, "", 0); len(idle) != 0 {
		t.Fatalf("expected legacy bare-index assignment to mark unique pane busy, got %+v", idle)
	}
}

func TestDetectIdleAgents_FilterByType(t *testing.T) {

	store := newReviewQueueTestStore(t)
	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
		{Index: 1, Title: "__cc_1", Active: true},
		{Index: 2, Title: "__cod_1", Active: true},
		{Index: 3, Title: "__cc_2", Active: true},
	}

	idle := detectIdleAgents(store, panes, "cc", 0)

	if len(idle) != 2 {
		t.Fatalf("expected 2 idle cc agents, got %d", len(idle))
	}
	for _, a := range idle {
		if !strings.Contains(strings.ToLower(a.AgentType), "claude") && !strings.HasPrefix(a.AgentType, "cc") {
			t.Errorf("agent type %q should match cc filter", a.AgentType)
		}
	}
}

func TestDetectIdleAgents_NoPanes(t *testing.T) {

	store := newReviewQueueTestStore(t)
	idle := detectIdleAgents(store, nil, "", 0)

	if len(idle) != 0 {
		t.Errorf("expected 0 idle agents, got %d", len(idle))
	}
}

func TestDetectIdleAgents_SkipsUserPane(t *testing.T) {

	store := newReviewQueueTestStore(t)
	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
	}

	idle := detectIdleAgents(store, panes, "", 0)

	if len(idle) != 0 {
		t.Errorf("expected 0 idle agents (user pane skipped), got %d", len(idle))
	}
}

func TestDetectIdleAgents_IdleThreshold(t *testing.T) {

	store := newReviewQueueTestStore(t)

	// Create a completed assignment with recent completion time
	a, _ := store.Assign("bd-100", "Task A", 1, "claude", "", "")
	_ = store.UpdateStatus(a.BeadID, assignment.StatusWorking)
	_ = store.UpdateStatus(a.BeadID, assignment.StatusCompleted)

	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
		{Index: 1, Title: "__cc_1", Active: true},
	}

	// With a very high threshold, the recently-completed agent won't be idle
	idle := detectIdleAgents(store, panes, "", 1*time.Hour)
	if len(idle) != 0 {
		t.Errorf("expected 0 idle agents with 1h threshold, got %d", len(idle))
	}

	// With zero threshold, agent should be idle
	idle = detectIdleAgents(store, panes, "", 0)
	if len(idle) != 1 {
		t.Errorf("expected 1 idle agent with 0 threshold, got %d", len(idle))
	}
}

func TestDetectIdleAgents_LastTaskInfo(t *testing.T) {

	store := newReviewQueueTestStore(t)

	a, _ := store.Assign("bd-200", "Implement auth", 1, "claude", "", "")
	_ = store.UpdateStatus(a.BeadID, assignment.StatusWorking)
	_ = store.UpdateStatus(a.BeadID, assignment.StatusCompleted)

	panes := []tmux.Pane{
		{Index: 0, Title: "user", Active: true},
		{Index: 1, Title: "__cc_1", Active: true},
	}

	idle := detectIdleAgents(store, panes, "", 0)
	if len(idle) != 1 {
		t.Fatalf("expected 1 idle agent, got %d", len(idle))
	}
	if idle[0].LastTask != "Implement auth" {
		t.Errorf("last task should be %q, got %q", "Implement auth", idle[0].LastTask)
	}
}

func TestDetectIdleAgents_UsesParsedPaneType(t *testing.T) {

	store := newReviewQueueTestStore(t)
	panes := []tmux.Pane{
		{Index: 1, Type: tmux.AgentClaude, Title: "notes", Active: true},
		{Index: 2, Type: tmux.AgentUser, Title: "__cc_2", Active: true},
		{Index: 3, Type: tmux.AgentType("openai-codex"), Title: "custom", Active: true},
	}

	idle := detectIdleAgents(store, panes, "cc", 0)
	if len(idle) != 1 {
		t.Fatalf("expected 1 idle agent matching cc, got %d", len(idle))
	}
	if idle[0].Pane != 1 || idle[0].AgentType != "claude" {
		t.Fatalf("idle agent = %+v, want pane 1 claude", idle[0])
	}
}

func TestDetectIdleAgentsPreservesCanonicalGrokTypeForAdmission(t *testing.T) {
	store := newReviewQueueTestStore(t)
	panes := []tmux.Pane{{Index: 2, Type: tmux.AgentType(" XAI_GROK_BUILD "), Title: "custom", Active: true}}

	idle := detectIdleAgents(store, panes, "", 0)
	if len(idle) != 1 {
		t.Fatalf("idle agents = %+v, want one Grok agent", idle)
	}
	if idle[0].AgentType != tmux.AgentGrok.String() {
		t.Fatalf("agent type = %q, want %q", idle[0].AgentType, tmux.AgentGrok)
	}
}

// =============================================================================
// assignSuggestionsToAgents
// =============================================================================

func TestAssignSuggestionsToAgents_RoundRobin(t *testing.T) {
	t.Parallel()

	suggestions := []ReviewSuggestion{
		{Prompt: "review A", Source: "agent_work"},
		{Prompt: "review B", Source: "git_commit"},
		{Prompt: "review C", Source: "agent_work"},
	}

	agents := []IdleAgent{
		{Pane: 1, AgentType: "claude"},
		{Pane: 2, AgentType: "codex"},
	}

	result := assignSuggestionsToAgents(suggestions, agents)

	if len(result) != 3 {
		t.Fatalf("expected 3 suggestions, got %d", len(result))
	}
	// Round-robin: 0->agent[0], 1->agent[1], 2->agent[0]
	if result[0].Pane != 1 {
		t.Errorf("suggestion 0 should go to pane 1, got %d", result[0].Pane)
	}
	if result[1].Pane != 2 {
		t.Errorf("suggestion 1 should go to pane 2, got %d", result[1].Pane)
	}
	if result[2].Pane != 1 {
		t.Errorf("suggestion 2 should go to pane 1, got %d", result[2].Pane)
	}
}

func TestAssignSuggestionsToAgents_EmptySuggestions(t *testing.T) {
	t.Parallel()

	agents := []IdleAgent{{Pane: 1, AgentType: "claude"}}
	result := assignSuggestionsToAgents(nil, agents)

	if result != nil {
		t.Errorf("expected nil for empty suggestions, got %v", result)
	}
}

func TestAssignSuggestionsToAgents_EmptyAgents(t *testing.T) {
	t.Parallel()

	suggestions := []ReviewSuggestion{{Prompt: "review A"}}
	result := assignSuggestionsToAgents(suggestions, nil)

	if result != nil {
		t.Errorf("expected nil for empty agents, got %v", result)
	}
}

func TestAssignSuggestionsToAgents_SingleAgent(t *testing.T) {
	t.Parallel()

	suggestions := []ReviewSuggestion{
		{Prompt: "A"},
		{Prompt: "B"},
		{Prompt: "C"},
	}
	agents := []IdleAgent{
		{Pane: 5, AgentType: "claude", AgentName: "BlueLake"},
	}

	result := assignSuggestionsToAgents(suggestions, agents)

	if len(result) != 3 {
		t.Fatalf("expected 3, got %d", len(result))
	}
	for i, s := range result {
		if s.Pane != 5 {
			t.Errorf("suggestion %d: expected pane 5, got %d", i, s.Pane)
		}
		if s.Agent != "BlueLake" {
			t.Errorf("suggestion %d: expected agent BlueLake, got %q", i, s.Agent)
		}
	}
}

// =============================================================================
// agentLabel
// =============================================================================

func TestAgentLabel_WithName(t *testing.T) {
	t.Parallel()

	a := IdleAgent{Pane: 1, AgentType: "claude", AgentName: "BlueLake"}
	if got := agentLabel(a); got != "BlueLake" {
		t.Errorf("agentLabel() = %q, want %q", got, "BlueLake")
	}
}

func TestAgentLabel_WithoutName(t *testing.T) {
	t.Parallel()

	a := IdleAgent{Pane: 3, AgentType: "codex"}
	if got := agentLabel(a); got != "codex_3" {
		t.Errorf("agentLabel() = %q, want %q", got, "codex_3")
	}
}

// GH#251 phase 2: review prompts now deliver to Grok Build panes too.
func TestSendReviewPromptsAcceptsMixedGrokBatch(t *testing.T) {
	t.Parallel()
	suggestions := []ReviewSuggestion{
		{Pane: 1, AgentType: "claude", Prompt: "review one"},
		{Pane: 2, AgentType: " XAI_GROK_BUILD ", Prompt: "review two"},
		{Pane: 3, AgentType: "codex", Prompt: "review three"},
	}
	calls := 0
	sent, skipped, err := sendReviewPromptsWithSender("demo", suggestions, func(string, string, bool) error {
		calls++
		return nil
	})

	if err != nil {
		t.Fatalf("error = %v, want nil (grok delivery supported in phase 2)", err)
	}
	if sent != 3 || skipped != 0 || calls != 3 {
		t.Fatalf("sent=%d skipped=%d calls=%d, want sent=3 skipped=0 calls=3", sent, skipped, calls)
	}
}

func TestSendReviewPromptsAttemptsEachPaneOnce(t *testing.T) {
	t.Parallel()
	suggestions := []ReviewSuggestion{
		{Pane: 1, AgentType: "claude", Prompt: "first"},
		{Pane: 1, AgentType: "claude", Prompt: "another for pane 1"},
		{PaneID: "%23", Pane: 2, AgentType: "codex", Prompt: "second"},
		{PaneID: "%23", Pane: 2, AgentType: "codex", Prompt: "another for %23"},
	}
	var attempts []string
	sent, skipped, err := sendReviewPromptsWithSender("demo", suggestions, func(target, prompt string, enter bool) error {
		attempts = append(attempts, target+" "+prompt)
		if target == "demo:.1" {
			return errors.New("delivery failed")
		}
		return nil
	})
	if err != nil || sent != 1 || skipped != 1 || strings.Join(attempts, ",") != "demo:.1 first,%23 second" {
		t.Fatalf("sent=%d skipped=%d err=%v attempts=%v", sent, skipped, err, attempts)
	}
}

// =============================================================================
// matchesReviewQueueFilter (delegates to matchesRebalanceFilter)
// =============================================================================

func TestMatchesReviewQueueFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentType string
		filter    string
		want      bool
	}{
		{"claude", "cc", true},
		{"cc", "cc", true},
		{"claude", "claude_code", true},
		{"codex", "cc", false},
		{"codex", "cod", true},
		{"cod_2", "openai-codex", true},
		{"gemini", "gmi", true},
		{"gmi_3", "google-gemini", true},
		{"claude", "", true},
		{"codex", "", true},
		{"claude", "not-an-agent", false},
	}

	for _, tt := range tests {
		t.Run(tt.agentType+"_"+tt.filter, func(t *testing.T) {
			got := matchesReviewQueueFilter(tt.agentType, tt.filter)
			if got != tt.want {
				t.Errorf("matchesReviewQueueFilter(%q, %q) = %v, want %v",
					tt.agentType, tt.filter, got, tt.want)
			}
		})
	}
}

// =============================================================================
// minInt
// =============================================================================

func TestMinInt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		a, b, want int
	}{
		{3, 5, 3},
		{5, 3, 3},
		{0, 0, 0},
		{-1, 1, -1},
		{8, 8, 8},
	}

	for _, tt := range tests {
		if got := minInt(tt.a, tt.b); got != tt.want {
			t.Errorf("minInt(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// =============================================================================
// generateReviewSuggestions
// =============================================================================

func TestGenerateReviewSuggestions_NoIdleAgents(t *testing.T) {

	store := newReviewQueueTestStore(t)
	result := generateReviewSuggestions(store, nil, 5)

	if result != nil {
		t.Errorf("expected nil for no idle agents, got %v", result)
	}
}

func TestGenerateReviewSuggestions_CompletedWork(t *testing.T) {

	store := newReviewQueueTestStore(t)

	// Create a completed assignment as review source
	a, _ := store.Assign("bd-300", "Refactor auth", 2, "codex", "", "")
	_ = store.UpdateStatus(a.BeadID, assignment.StatusWorking)
	_ = store.UpdateStatus(a.BeadID, assignment.StatusCompleted)

	idleAgents := []IdleAgent{
		{Pane: 1, AgentType: "claude"},
	}

	// commitLimit=0 means no git commits - only agent work
	result := generateReviewSuggestions(store, idleAgents, 0)

	if len(result) == 0 {
		t.Fatal("expected at least 1 suggestion from completed work")
	}

	found := false
	for _, s := range result {
		if s.Source == "agent_work" && strings.Contains(s.SourceRef, "bd-300") {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected suggestion from completed bead bd-300")
	}
}

func TestGenerateReviewSuggestions_AgentWorkPromptFormat(t *testing.T) {

	store := newReviewQueueTestStore(t)

	a, _ := store.Assign("bd-400", "Add login page", 2, "codex", "", "")
	_ = store.UpdateStatus(a.BeadID, assignment.StatusWorking)
	_ = store.UpdateStatus(a.BeadID, assignment.StatusCompleted)

	idleAgents := []IdleAgent{
		{Pane: 1, AgentType: "claude"},
	}

	result := generateReviewSuggestions(store, idleAgents, 0)

	if len(result) < 1 {
		t.Fatal("expected at least 1 suggestion")
	}

	agentWorkSuggestion := result[0]
	if !strings.Contains(agentWorkSuggestion.Prompt, "bd-400") {
		t.Errorf("prompt should contain bead ID, got %q", agentWorkSuggestion.Prompt)
	}
	if !strings.Contains(agentWorkSuggestion.Prompt, "Add login page") {
		t.Errorf("prompt should contain bead title, got %q", agentWorkSuggestion.Prompt)
	}
}

// =============================================================================
// ReviewQueueResponse struct
// =============================================================================

func TestReviewQueueResponse_EmptyState(t *testing.T) {
	t.Parallel()

	resp := ReviewQueueResponse{
		Session:     "test",
		IdleAgents:  []IdleAgent{},
		Suggestions: []ReviewSuggestion{},
	}

	if resp.Session != "test" {
		t.Errorf("session = %q, want %q", resp.Session, "test")
	}
	if len(resp.IdleAgents) != 0 {
		t.Errorf("expected 0 idle agents, got %d", len(resp.IdleAgents))
	}
	if len(resp.Suggestions) != 0 {
		t.Errorf("expected 0 suggestions, got %d", len(resp.Suggestions))
	}
}

// =============================================================================
// printReviewQueueReport - output formatting
// =============================================================================

func TestPrintReviewQueueReport_NoIdle(t *testing.T) {

	resp := ReviewQueueResponse{
		Session:     "test",
		IdleAgents:  []IdleAgent{},
		Suggestions: []ReviewSuggestion{},
	}

	// Just ensure it doesn't panic
	printReviewQueueReport(resp)
}

func TestPrintReviewQueueReport_WithSuggestions(t *testing.T) {

	resp := ReviewQueueResponse{
		Session: "test",
		IdleAgents: []IdleAgent{
			{Pane: 1, AgentType: "claude", IdleDuration: "5m", LastTask: "Fix auth"},
		},
		Suggestions: []ReviewSuggestion{
			{Agent: "claude_1", Pane: 1, AgentType: "claude", Prompt: "Review auth.go", Source: "agent_work"},
		},
	}

	// Just ensure it doesn't panic
	printReviewQueueReport(resp)
}

func TestPrintReviewQueueReport_IdleButNoSuggestions(t *testing.T) {

	resp := ReviewQueueResponse{
		Session: "test",
		IdleAgents: []IdleAgent{
			{Pane: 1, AgentType: "claude"},
		},
		Suggestions: []ReviewSuggestion{},
	}

	// Just ensure it doesn't panic
	printReviewQueueReport(resp)
}

// Regression for ntm#134. The bug had two symptoms:
//
//  1. `ntm review-queue <s> --json` (global --json flag) fell through to
//     the human-readable report path because runReviewQueue only checked
//     `formatOut == "json"`, so stdout was prose instead of JSON.
//  2. Even with `--format json`, slog.Info telemetry could appear ahead of
//     the JSON payload on any consumer that merged stderr into stdout
//     (`2>&1`), blocking `jq` parsing.
//
// The fix flips both: isJSON now considers IsJSONOutput() too, and JSON
// mode swaps slog.Default() to an io.Discard handler for the duration
// of the call. This test pins the global-flag plumbing by exercising
// runReviewQueue with `jsonOutput = true` and asserting the slog
// suppression path activates.
func TestReviewQueue_GlobalJSONFlagSuppressesSlog(t *testing.T) {
	prevJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = prevJSON })

	prevLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// runReviewQueue requires a live tmux session, so we expect an
	// error here. What we care about is the slog-suppression side
	// effect happening before any failure.
	_ = runReviewQueue("non-existent-session-ntm-134", "", 2*time.Minute, false, "", 5)

	if got := buf.String(); got != "" {
		t.Fatalf(
			"slog output captured under JSON mode; expected empty buffer because "+
				"slog.Default() should be routed to io.Discard. Got:\n%s",
			got,
		)
	}
}

func TestReviewQueue_FormatJSONSuppressesSlogCaseInsensitive(t *testing.T) {
	prevJSON := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = prevJSON })

	prevLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	_ = runReviewQueue("non-existent-session-ntm-134", "", 2*time.Minute, false, "JSON", 5)

	if got := buf.String(); got != "" {
		t.Fatalf(
			"slog output captured under --format JSON; expected empty buffer because "+
				"format handling should be case-insensitive. Got:\n%s",
			got,
		)
	}
}

func TestReviewQueue_NonJSONLeavesSlogIntact(t *testing.T) {
	prevJSON := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = prevJSON })

	prevLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	_ = runReviewQueue("non-existent-session-ntm-134", "", 2*time.Minute, false, "", 5)

	if buf.Len() == 0 {
		t.Fatal(
			"non-JSON mode unexpectedly produced no slog output; the runReviewQueue " +
				"telemetry path is supposed to emit an [E2E-REVIEWQ] start record before " +
				"the session lookup fails.",
		)
	}
	if !strings.Contains(buf.String(), "[E2E-REVIEWQ] start") {
		t.Fatalf(
			"expected the start telemetry record in non-JSON mode; got %q",
			buf.String(),
		)
	}
}

func TestOutputReviewQueueErrorReturnsJSONFailureSentinel(t *testing.T) {
	out, err := captureStdout(t, func() error {
		return outputReviewQueueError("demo-session", "boom")
	})
	if !errors.Is(err, errJSONFailure) {
		t.Fatalf("outputReviewQueueError returned %v, want errJSONFailure", err)
	}

	var envelope struct {
		Success bool   `json:"success"`
		Session string `json:"session"`
		Error   string `json:"error"`
	}
	if unmarshalErr := json.Unmarshal([]byte(out), &envelope); unmarshalErr != nil {
		t.Fatalf("outputReviewQueueError wrote invalid JSON %q: %v", out, unmarshalErr)
	}
	if envelope.Success {
		t.Fatal("expected success=false")
	}
	if envelope.Session != "demo-session" {
		t.Fatalf("session = %q", envelope.Session)
	}
	if envelope.Error != "boom" {
		t.Fatalf("error = %q", envelope.Error)
	}
}
