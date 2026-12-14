package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestAssignmentEntryPointsRejectCanceledContextBeforeSideEffects(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for name, run := range map[string]func() error{
		"retry":    func() error { return runRetryAssignments(ctx, "unused") },
		"reassign": func() error { return runReassignment(ctx, "unused") },
		"direct": func() error {
			return runDirectPaneAssignment(ctx, &AssignCommandOptions{Session: "unused", BeadIDs: []string{"bd-cancel"}, PaneSelector: "%1"})
		},
		"plan": func() error {
			_, err := getAssignOutputEnhanced(ctx, &AssignCommandOptions{Session: "unused"})
			return err
		},
		"execute": func() error {
			return executeAssignmentsEnhanced(ctx, "unused", &AssignOutputEnhanced{}, &AssignCommandOptions{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(); !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		})
	}
}

type assignGlobalsSnapshot struct {
	cfg                *config.Config
	jsonOutput         bool
	assignReassign     string
	assignRetry        string
	assignRetryFailed  bool
	assignToPane       string
	assignToType       string
	assignForce        bool
	assignPrompt       string
	assignTemplate     string
	assignTemplateFile string
	assignTimeout      time.Duration
	assignQuiet        bool
	assignVerbose      bool
	assignRepoPath     string
	assignReserveFiles bool
	assignWithCASS     bool
	assignNoCASS       bool
	assignWithMemory   bool
}

func captureAssignGlobals() assignGlobalsSnapshot {
	return assignGlobalsSnapshot{
		cfg:                cfg,
		jsonOutput:         jsonOutput,
		assignReassign:     assignReassign,
		assignRetry:        assignRetry,
		assignRetryFailed:  assignRetryFailed,
		assignToPane:       assignToPane,
		assignToType:       assignToType,
		assignForce:        assignForce,
		assignPrompt:       assignPrompt,
		assignTemplate:     assignTemplate,
		assignTemplateFile: assignTemplateFile,
		assignTimeout:      assignTimeout,
		assignQuiet:        assignQuiet,
		assignVerbose:      assignVerbose,
		assignRepoPath:     assignRepoPath,
		assignReserveFiles: assignReserveFiles,
		assignWithCASS:     assignWithCASS,
		assignNoCASS:       assignNoCASS,
		assignWithMemory:   assignWithMemory,
	}
}

func (s assignGlobalsSnapshot) restore() {
	cfg = s.cfg
	jsonOutput = s.jsonOutput
	assignReassign = s.assignReassign
	assignRetry = s.assignRetry
	assignRetryFailed = s.assignRetryFailed
	assignToPane = s.assignToPane
	assignToType = s.assignToType
	assignForce = s.assignForce
	assignPrompt = s.assignPrompt
	assignTemplate = s.assignTemplate
	assignTemplateFile = s.assignTemplateFile
	assignTimeout = s.assignTimeout
	assignQuiet = s.assignQuiet
	assignVerbose = s.assignVerbose
	assignRepoPath = s.assignRepoPath
	assignReserveFiles = s.assignReserveFiles
	assignWithCASS = s.assignWithCASS
	assignNoCASS = s.assignNoCASS
	assignWithMemory = s.assignWithMemory
}

func setupReassignSession(t *testing.T, tmpDir string) (string, tmux.Pane, tmux.Pane) {
	t.Helper()

	sessionName := fmt.Sprintf("ntm-test-reassign-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = tmux.DefaultClient.KillSession(sessionName)
	})

	agents := []FlatAgent{
		{Type: AgentTypeClaude, Index: 1, Model: "test-model"},
		{Type: AgentTypeCodex, Index: 1, Model: "test-model"},
	}
	opts := SpawnOptions{
		Session:  sessionName,
		Agents:   agents,
		CCCount:  1,
		CodCount: 1,
		UserPane: true,
	}
	if err := spawnSessionLogicContext(t.Context(), opts); err != nil {
		t.Fatalf("spawnSessionLogic failed: %v", err)
	}

	if err := testutil.WaitForSession(sessionName, 5*time.Second); err != nil {
		t.Fatalf("WaitForSession failed: %v", err)
	}

	claudePane, codexPane, err := waitForAgentPanes(sessionName, 5*time.Second)
	if err != nil {
		t.Fatalf("waitForAgentPanes failed: %v", err)
	}

	return sessionName, claudePane, codexPane
}

func agentTypeLabel(pane tmux.Pane) string {
	switch pane.Type {
	case tmux.AgentClaude:
		return "claude"
	case tmux.AgentCodex:
		return "codex"
	case tmux.AgentGemini:
		return "gemini"
	default:
		return "unknown"
	}
}

func waitForAgentPanes(sessionName string, timeout time.Duration) (tmux.Pane, tmux.Pane, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error

	for time.Now().Before(deadline) {
		panes, err := tmux.GetPanes(sessionName)
		if err != nil {
			lastErr = err
			time.Sleep(100 * time.Millisecond)
			continue
		}

		var claudePane *tmux.Pane
		var codexPane *tmux.Pane
		for i := range panes {
			switch panes[i].Type {
			case tmux.AgentClaude:
				claudePane = &panes[i]
			case tmux.AgentCodex:
				codexPane = &panes[i]
			}
		}

		if claudePane != nil && codexPane != nil {
			return *claudePane, *codexPane, nil
		}

		time.Sleep(100 * time.Millisecond)
	}

	if lastErr != nil {
		return tmux.Pane{}, tmux.Pane{}, fmt.Errorf("last tmux error: %w", lastErr)
	}
	return tmux.Pane{}, tmux.Pane{}, fmt.Errorf("timed out waiting for claude+codex panes in %s", sessionName)
}

func persistCanonicalAssignmentFixture(t *testing.T, store *assignment.AssignmentStore, beadID string, pane tmux.Pane, claimActor string) {
	t.Helper()
	record := store.Assignments[beadID]
	if record == nil {
		t.Fatalf("assignment fixture %s is missing", beadID)
	}
	record.DispatchTarget = pane.ID
	record.OccupancyKey = pane.ID
	record.IdempotencyKey = "fixture-" + beadID
	record.ClaimActor = claimActor
	record.ClaimState = assignment.ClaimClaimed
	record.DispatchState = assignment.DispatchSent
	if err := store.Save(); err != nil {
		t.Fatalf("persist canonical assignment fixture %s: %v", beadID, err)
	}
}

func TestRunReassignment_ToPane_Success(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()
	previousClaim := claimBeadForAssignmentWithPolicy
	previousStatus := getBeadStatusForAssignment
	previousDetails := getBeadAssignmentDetailsForAssignment
	claimBeadForAssignmentWithPolicy = func(_ context.Context, _ string, beadID, actor string, _ []string) (bv.BeadClaimResult, error) {
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	getBeadStatusForAssignment = func(_ context.Context, _ string, _ string) (string, error) { return "in_progress", nil }
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Status: "in_progress", Assignee: "LegacyClaude"}, nil
	}
	t.Cleanup(func() {
		claimBeadForAssignmentWithPolicy = previousClaim
		getBeadStatusForAssignment = previousStatus
		getBeadAssignmentDetailsForAssignment = previousDetails
	})

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	cfg.Agents.Gemini = testAgentCatCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-123", "Test bead", claudePane.Index, "claude", "LegacyClaude", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-123", claudePane, "LegacyClaude")
	if err := store.MarkWorking("bd-123"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	assignReassign = "bd-123"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = true
	assignPrompt = "Continue work on bd-123"
	assignTemplate = ""
	assignTemplateFile = ""
	assignQuiet = true
	assignVerbose = false
	assignReserveFiles = false

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if !envelope.Success || envelope.Data == nil {
		t.Fatalf("expected success envelope, got: %+v\nraw: %s", envelope, output)
	}
	if envelope.Data.Pane != codexPane.Index {
		t.Fatalf("expected pane %d, got %d", codexPane.Index, envelope.Data.Pane)
	}
	if envelope.Data.AgentType != agentTypeLabel(codexPane) {
		t.Fatalf("expected agent type %q, got %q", agentTypeLabel(codexPane), envelope.Data.AgentType)
	}
	if !envelope.Data.PromptSent {
		t.Fatalf("expected prompt to be sent")
	}
	if envelope.Data.PreviousStatus != string(assignment.StatusWorking) {
		t.Fatalf("expected previous status %q, got %q", assignment.StatusWorking, envelope.Data.PreviousStatus)
	}

	storeAfter, _ := assignment.LoadStore(sessionName)
	assignmentAfter := storeAfter.Get("bd-123")
	if assignmentAfter == nil {
		t.Fatalf("expected assignment to exist after reassignment")
	}
	if assignmentAfter.Pane != codexPane.Index {
		t.Fatalf("expected reassigned pane %d, got %d", codexPane.Index, assignmentAfter.Pane)
	}
	if assignmentAfter.AgentType != agentTypeLabel(codexPane) {
		t.Fatalf("expected reassigned agent type %q, got %q", agentTypeLabel(codexPane), assignmentAfter.AgentType)
	}
	if assignmentAfter.PromptSent != assignPrompt {
		t.Fatalf("expected persisted prompt %q, got %q", assignPrompt, assignmentAfter.PromptSent)
	}
	if assignmentAfter.ClaimActor != "LegacyClaude" || assignmentAfter.IdempotencyKey == "" || assignmentAfter.DispatchState != assignment.DispatchSent {
		t.Fatalf("expected atomic reassignment metadata with reused actor: %+v", assignmentAfter)
	}

	time.Sleep(400 * time.Millisecond)
	promptOutput, err := tmux.CapturePaneOutput(codexPane.ID, 20)
	if err != nil {
		t.Fatalf("CapturePaneOutput failed: %v", err)
	}
	if !strings.Contains(promptOutput, assignPrompt) {
		t.Fatalf("expected prompt to be delivered, output:\n%s", promptOutput)
	}
}

func TestRunRetryAssignments_PreservesPreviousFailReasonAndMetadata(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()
	previousClaim := claimBeadForAssignmentWithPolicy
	previousStatus := getBeadStatusForAssignment
	previousDetails := getBeadAssignmentDetailsForAssignment
	claimBeadForAssignmentWithPolicy = func(_ context.Context, _ string, beadID, actor string, _ []string) (bv.BeadClaimResult, error) {
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	getBeadStatusForAssignment = func(_ context.Context, _ string, _ string) (string, error) { return "open", nil }
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Status: "open", Assignee: "RetryClaude"}, nil
	}
	t.Cleanup(func() {
		claimBeadForAssignmentWithPolicy = previousClaim
		getBeadStatusForAssignment = previousStatus
		getBeadAssignmentDetailsForAssignment = previousDetails
	})

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	cfg.Agents.Gemini = testAgentCatCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)
	previousObserver := newAssignSessionObserver
	observedAt := time.Now().UTC()
	newAssignSessionObserver = func() assignSessionObserver {
		return fixedAssignSessionObserver{observation: statuspkg.SessionObservation{
			Session: sessionName, ObservedAt: observedAt, Complete: true,
			Panes: []statuspkg.PaneObservation{{
				Pane: tmux.PaneRef{ID: codexPane.ID, WindowIndex: codexPane.WindowIndex, PaneIndex: codexPane.Index},
				Current: statuspkg.StateObservation{
					Status:     statuspkg.AgentStatus{State: statuspkg.StateIdle},
					ObservedAt: observedAt,
					Freshness:  statuspkg.FreshnessFresh,
					Confidence: 0.99,
				},
			}},
		}}
	}
	t.Cleanup(func() { newAssignSessionObserver = previousObserver })

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-131", "Test bead 131", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-131", claudePane, "RetryClaude")
	if err := store.MarkWorking("bd-131"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}
	if err := store.MarkFailed("bd-131", "Agent crashed"); err != nil {
		t.Fatalf("MarkFailed failed: %v", err)
	}

	assignRetry = "bd-131"
	assignRetryFailed = false
	assignReserveFiles = false
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignTemplate = "impl"
	assignTemplateFile = ""
	assignQuiet = true
	assignVerbose = false

	output, err := captureStdout(t, func() error { return runRetryAssignments(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runRetryAssignments failed: %v", err)
	}

	var envelope AssignEnvelope[RetryData]
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if !envelope.Success || envelope.Data == nil {
		t.Fatalf("expected success envelope (run error %v), got: %+v\nraw: %s", err, envelope, output)
	}
	if len(envelope.Data.Retried) != 1 {
		t.Fatalf("expected exactly 1 retried item, got %d", len(envelope.Data.Retried))
	}

	item := envelope.Data.Retried[0]
	if item.PreviousFailReason != "Agent crashed" {
		t.Fatalf("expected previous fail reason %q, got %q", "Agent crashed", item.PreviousFailReason)
	}
	if item.RetryCount != 1 {
		t.Fatalf("expected retry count 1, got %d", item.RetryCount)
	}
	if !item.PromptSent {
		t.Fatalf("expected prompt to be sent")
	}

	expectedPrompt := expandPromptTemplate("bd-131", "Test bead 131", assignTemplate, assignTemplateFile)
	storeAfter, _ := assignment.LoadStore(sessionName)
	assignmentAfter := storeAfter.Get("bd-131")
	if assignmentAfter == nil {
		t.Fatalf("expected assignment to exist after retry")
	}
	if assignmentAfter.Pane != codexPane.Index {
		t.Fatalf("expected retried pane %d, got %d", codexPane.Index, assignmentAfter.Pane)
	}
	if assignmentAfter.RetryCount != 1 {
		t.Fatalf("expected persisted retry count 1, got %d", assignmentAfter.RetryCount)
	}
	if assignmentAfter.PromptSent != expectedPrompt {
		t.Fatalf("expected persisted prompt %q, got %q", expectedPrompt, assignmentAfter.PromptSent)
	}
}

func TestRunRetryAssignments_TargetedPendingMissingPhysicalPaneFailsAndPreservesLedger(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	cfg.Agents.Gemini = testAgentCatCommandTemplate
	jsonOutput = true

	sessionName, claudePane, _ := setupReassignSession(t, tmpDir)
	const beadID = "ntm-pending-missing-pane"
	store := assignment.NewStore(sessionName)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID:         beadID,
		BeadTitle:      "Pending retry",
		Pane:           claudePane.Index,
		AgentType:      "claude",
		AgentName:      "BlueLake",
		Status:         assignment.StatusClaimed,
		AssignedAt:     time.Now().UTC(),
		IdempotencyKey: "pending-key",
		ClaimActor:     "BlueLake",
		ClaimState:     assignment.ClaimClaimed,
		DispatchState:  assignment.DispatchPending,
		DispatchTarget: "%999999",
		OccupancyKey:   "%999999",
		PendingPrompt:  "do not transfer",
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save pending fixture: %v", err)
	}

	assignRetry = beadID
	assignRetryFailed = false
	assignToPane = ""
	assignToType = ""
	assignReserveFiles = false
	assignRepoPath = tmpDir
	assignQuiet = true
	assignVerbose = false

	output, err := captureStdout(t, func() error { return runRetryAssignments(t.Context(), sessionName) })
	if !errors.Is(err, errJSONFailure) {
		t.Fatalf("targeted retry error = %v, want JSON failure exit", err)
	}
	var envelope AssignEnvelope[RetryData]
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode retry envelope: %v\noutput=%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != "RETRY_SKIPPED" || envelope.Data == nil {
		t.Fatalf("targeted retry envelope = %+v", envelope)
	}
	if envelope.Data.Summary.RetriedCount != 0 || envelope.Data.Summary.SkippedCount != 1 || len(envelope.Data.Skipped) != 1 ||
		!strings.Contains(envelope.Data.Skipped[0].Reason, "%999999 is unavailable") {
		t.Fatalf("targeted retry data = %+v", envelope.Data)
	}

	reloaded, err := assignment.LoadStoreStrict(sessionName)
	if err != nil {
		t.Fatalf("reload pending ledger: %v", err)
	}
	pending := reloaded.Get(beadID)
	if pending == nil || pending.Status != assignment.StatusClaimed || pending.DispatchState != assignment.DispatchPending || pending.OccupancyKey != "%999999" {
		t.Fatalf("targeted retry changed pending ledger: %+v", pending)
	}
}

func TestRunReassignment_AlreadyAssigned(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, _ := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-124", "Test bead 124", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-124", claudePane, "ExistingClaude")
	if err := store.MarkWorking("bd-124"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	assignReassign = "bd-124"
	assignToPane = fmt.Sprintf("%d", claudePane.Index)
	assignToType = ""
	assignForce = true
	assignPrompt = "noop"

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "ALREADY_ASSIGNED" {
		t.Fatalf("expected error code ALREADY_ASSIGNED, got %q", envelope.Error.Code)
	}
}

func TestRunReassignment_NoIdleAgentForType(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, _ := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-125", "Test bead 125", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-125", claudePane, "BusyClaude")
	if err := store.MarkWorking("bd-125"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	assignReassign = "bd-125"
	assignToPane = ""
	assignToType = "gemini"
	assignForce = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "NO_IDLE_AGENT" {
		t.Fatalf("expected error code NO_IDLE_AGENT, got %q", envelope.Error.Code)
	}
}

func TestRunReassignment_TargetBusyWithoutForce(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-126", "Test bead 126", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-126", claudePane, "BusyTargetClaude")
	if err := store.MarkWorking("bd-126"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	// Make the target pane appear busy: the fake codex (cat) echoes whatever it
	// receives, so echoing Codex's in-flight footer is what the status observer
	// classifies as working (a plain word leaves the composer idle).
	targetPaneID := codexPane.ID
	_ = tmux.SendKeys(targetPaneID, "• Working (esc to interrupt)", true)
	time.Sleep(200 * time.Millisecond)

	assignReassign = "bd-126"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = false

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "TARGET_BUSY" {
		t.Fatalf("expected error code TARGET_BUSY, got %q", envelope.Error.Code)
	}
}

func TestRunReassignment_NotAssigned(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, _, codexPane := setupReassignSession(t, tmpDir)

	assignReassign = "bd-missing"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "NOT_ASSIGNED" {
		t.Fatalf("expected error code NOT_ASSIGNED, got %q", envelope.Error.Code)
	}
}

func TestRunReassignment_ToPaneNotFound(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, _ := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-127", "Test bead 127", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-127", claudePane, "MissingTargetClaude")
	if err := store.MarkWorking("bd-127"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	t.Logf("TEST: %s - starting with bead bd-127, targeting non-existent pane 999", t.Name())

	assignReassign = "bd-127"
	assignToPane = "999" // Non-existent pane
	assignToType = ""
	assignForce = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	t.Logf("TEST: %s - got output: %s", t.Name(), output)

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}

	t.Logf("TEST: %s - assertion: expect error envelope with PANE_NOT_FOUND", t.Name())
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "PANE_NOT_FOUND" {
		t.Fatalf("expected error code PANE_NOT_FOUND, got %q", envelope.Error.Code)
	}
}

func TestRunReassignment_CompletedBead(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-128", "Test bead 128", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-128", claudePane, "CompletedClaude")
	if err := store.MarkWorking("bd-128"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}
	if err := store.MarkCompleted("bd-128"); err != nil {
		t.Fatalf("MarkCompleted failed: %v", err)
	}

	t.Logf("TEST: %s - starting with completed bead bd-128", t.Name())

	assignReassign = "bd-128"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	t.Logf("TEST: %s - got output: %s", t.Name(), output)

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}

	t.Logf("TEST: %s - assertion: expect error envelope with INVALID_STATE and status detail", t.Name())
	if envelope.Success || envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "INVALID_STATE" {
		t.Fatalf("expected error code INVALID_STATE, got %q", envelope.Error.Code)
	}
	// Verify the details include current_status
	if envelope.Error.Details == nil {
		t.Fatalf("expected error details, got nil")
	}
	status, ok := envelope.Error.Details["current_status"].(string)
	if !ok || status != "completed" {
		t.Fatalf("expected current_status='completed' in details, got %v", envelope.Error.Details["current_status"])
	}
}

func TestRunReassignment_FailedBead(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-129", "Test bead 129", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-129", claudePane, "FailedClaude")
	if err := store.MarkWorking("bd-129"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}
	if err := store.MarkFailed("bd-129", "Agent crashed"); err != nil {
		t.Fatalf("MarkFailed failed: %v", err)
	}

	t.Logf("TEST: %s - starting with failed bead bd-129", t.Name())

	assignReassign = "bd-129"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	t.Logf("TEST: %s - got output: %s", t.Name(), output)

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}

	t.Logf("TEST: %s - assertion: expect early invalid-state rejection", t.Name())
	if envelope.Success {
		t.Fatalf("expected error envelope, got success: %+v", envelope)
	}
	if envelope.Error == nil {
		t.Fatalf("expected error envelope, got: %+v", envelope)
	}
	if envelope.Error.Code != "INVALID_STATE" {
		t.Fatalf("expected error code INVALID_STATE, got %q", envelope.Error.Code)
	}
	status, ok := envelope.Error.Details["current_status"].(string)
	if !ok || status != string(assignment.StatusFailed) {
		t.Fatalf("expected current_status=%q, got %v", assignment.StatusFailed, envelope.Error.Details["current_status"])
	}
}

func TestRunReassignment_ReservationRequiredFailsClosedWhenAgentMailUnavailable(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	// Point to non-existent Agent Mail to test graceful degradation
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)

	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-130", "Test bead with file reservations", claudePane.Index, "claude", "", "Original prompt"); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-130", claudePane, "ReservedClaude")
	if err := store.MarkWorking("bd-130"); err != nil {
		t.Fatalf("MarkWorking failed: %v", err)
	}

	t.Logf("TEST: %s - starting with bead bd-130, Agent Mail disabled", t.Name())

	assignReassign = "bd-130"
	assignToPane = fmt.Sprintf("%d", codexPane.Index)
	assignToType = ""
	assignForce = true
	assignPrompt = "Continue work on bd-130"
	assignQuiet = true

	output, err := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if err != nil && !errors.Is(err, errJSONFailure) {
		t.Fatalf("runReassignment failed: %v", err)
	}

	t.Logf("TEST: %s - got output: %s", t.Name(), output)

	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("Failed to parse JSON output: %v\nOutput: %s", err, output)
	}

	if envelope.Success || envelope.Error == nil || envelope.Error.Code != "RESERVATION_REQUIRED" {
		t.Fatalf("expected reservation-required failure envelope, got: %+v", envelope)
	}
	reloaded, err := assignment.LoadStoreStrict(sessionName)
	if err != nil {
		t.Fatalf("reload assignment: %v", err)
	}
	durable := reloaded.Get("bd-130")
	if durable == nil || durable.Status != assignment.StatusWorking || durable.ClearState != assignment.ClearStateNone || durable.Pane != claudePane.Index {
		t.Fatalf("reservation preflight changed the original assignment: %+v", durable)
	}
}

func TestRunReassignment_ForceDoesNotBypassDurableTargetOccupancy(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)
	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-moving", "Moving bead", claudePane.Index, "claude", "LegacyClaude", "old prompt"); err != nil {
		t.Fatalf("assign moving bead: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-moving", claudePane, "LegacyClaude")
	if err := store.MarkWorking("bd-moving"); err != nil {
		t.Fatalf("mark moving bead working: %v", err)
	}
	occupied, err := store.Assign("bd-occupied", "Occupied bead", codexPane.Index, "codex", "ExistingCodex", "occupied prompt")
	if err != nil {
		t.Fatalf("assign occupied bead: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, occupied.BeadID, codexPane, "ExistingCodex")

	assignReassign = "bd-moving"
	assignToPane = codexPane.ID
	assignToType = ""
	assignForce = true
	assignReserveFiles = false
	output, runErr := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if !errors.Is(runErr, errJSONFailure) {
		t.Fatalf("runReassignment error = %v, want JSON failure", runErr)
	}
	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode reassignment output: %v\n%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != "TARGET_BUSY" {
		t.Fatalf("force occupancy envelope = %+v", envelope)
	}
	reloaded, err := assignment.LoadStoreStrict(sessionName)
	if err != nil {
		t.Fatalf("reload assignment store: %v", err)
	}
	moving := reloaded.Get("bd-moving")
	if moving == nil || moving.Status != assignment.StatusWorking || moving.ClearState != assignment.ClearStateNone || moving.Pane != claudePane.Index {
		t.Fatalf("occupied target changed source assignment: %+v", moving)
	}
}

func TestRunReassignment_RedactionBlockLeavesRecoverableHandoffBarrier(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	snapshot := captureAssignGlobals()
	defer snapshot.restore()

	tmpDir := t.TempDir()
	fakeBinDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(fakeBinDir, 0o755); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	fakeBr := filepath.Join(fakeBinDir, "br")
	if err := os.WriteFile(fakeBr, []byte("#!/bin/sh\necho '[{\"id\":\"bd-redaction\",\"title\":\"Redaction bead\",\"status\":\"in_progress\"}]'\n"), 0o755); err != nil {
		t.Fatalf("write fake br: %v", err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	cfg.Redaction.Mode = string(redaction.ModeBlock)
	jsonOutput = true

	sessionName, claudePane, codexPane := setupReassignSession(t, tmpDir)
	store := assignment.NewStore(sessionName)
	if _, err := store.Assign("bd-redaction", "Redaction bead", claudePane.Index, "claude", "LegacyClaude", "old prompt"); err != nil {
		t.Fatalf("assign redaction bead: %v", err)
	}
	persistCanonicalAssignmentFixture(t, store, "bd-redaction", claudePane, "LegacyClaude")
	if err := store.MarkWorking("bd-redaction"); err != nil {
		t.Fatalf("mark redaction bead working: %v", err)
	}
	before := store.Get("bd-redaction")
	if before == nil {
		t.Fatal("redaction assignment fixture is missing")
	}

	assignReassign = "bd-redaction"
	assignToPane = codexPane.ID
	assignToType = ""
	assignForce = true
	assignReserveFiles = false
	assignPrompt = "password=hunter2hunter2"
	output, runErr := captureStdout(t, func() error { return runReassignment(t.Context(), sessionName) })
	if !errors.Is(runErr, errJSONFailure) {
		t.Fatalf("runReassignment error = %v, want JSON failure", runErr)
	}
	var envelope ReassignEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode reassignment output: %v\n%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != "SENSITIVE_DATA_BLOCKED" {
		t.Fatalf("redaction envelope = %+v (err=%+v)", envelope, envelope.Error)
	}
	reloaded, err := assignment.LoadStoreStrict(sessionName)
	if err != nil {
		t.Fatalf("reload assignment store: %v", err)
	}
	durable := reloaded.Get("bd-redaction")
	if durable == nil ||
		durable.Status != before.Status ||
		durable.ClearState != before.ClearState ||
		durable.Pane != before.Pane ||
		durable.AgentType != before.AgentType ||
		durable.AgentName != before.AgentName ||
		durable.IdempotencyKey != before.IdempotencyKey ||
		durable.ClaimActor != before.ClaimActor ||
		durable.ClaimState != before.ClaimState ||
		durable.DispatchState != before.DispatchState ||
		durable.DispatchTarget != before.DispatchTarget ||
		durable.OccupancyKey != before.OccupancyKey ||
		durable.PromptSent != before.PromptSent ||
		durable.PendingPrompt != before.PendingPrompt {
		t.Fatalf("redaction failure changed the source before preflight completed: %+v", durable)
	}
	outputPane, err := tmux.CapturePaneOutput(codexPane.ID, 20)
	if err != nil {
		t.Fatalf("capture target pane: %v", err)
	}
	if strings.Contains(outputPane, "hunter2hunter2") {
		t.Fatalf("blocked reassignment leaked prompt to target pane: %q", outputPane)
	}
}

// --- Assignment-time CASS/CM prompt enrichment (--with-cass / --no-cass) ---

const (
	assignContextCASSMarker = "NTM_ASSIGN_CASS_HISTORY"
	assignContextTitle      = "Add rate limiting middleware"
)

// writeAssignContextStubCass writes a stub cass that logs each invocation's
// arguments and prints one dateless, high-scoring hit, so the relevance and
// age filters keep it.
func writeAssignContextStubCass(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cass.log")
	payload := `{"query":"rate limiting","total_matches":1,"hits":[{"source_path":"/home/user/.cass/sessions/gateway/session-a.jsonl",` +
		`"line_number":7,"agent":"codex","content":"` + assignContextCASSMarker + ` token bucket per API key fixed the burst","score":0.93}]}`
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logPath + "'\ncat <<'NTM_FIXTURE_EOF'\n" + payload + "\nNTM_FIXTURE_EOF\n"
	binPath := filepath.Join(dir, "cass")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub cass: %v", err)
	}
	return binPath, logPath
}

func readAssignContextStubLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read stub cass log: %v", err)
	}
	return string(data)
}

// assertAssignContextSearches checks one assignment's cass calls. Assignment
// enrichment prefers the bead's own project, so context search runs the global
// query plus one scoped to that workspace, both over the bead's text.
func assertAssignContextSearches(t *testing.T, cassCalls, projectDir string, terms ...string) {
	t.Helper()
	searches := strings.Split(strings.TrimSpace(cassCalls), "\n")
	if len(searches) != 2 {
		t.Fatalf("cass calls = %q, want one global and one workspace-scoped search", cassCalls)
	}
	queries, scoped := make([]string, 0, 2), 0
	for _, call := range searches {
		flags, query, ok := strings.Cut(call, " -- ")
		if !ok || !strings.HasPrefix(flags, "search ") {
			t.Fatalf("cass calls = %q, want only searches", cassCalls)
		}
		queries = append(queries, query)
		if strings.Contains(flags, " --workspace=") {
			if !strings.Contains(flags+" ", " --workspace="+projectDir+" ") {
				t.Fatalf("cass calls = %q, want the scoped search in %s", cassCalls, projectDir)
			}
			scoped++
		}
	}
	if scoped != 1 {
		t.Fatalf("cass calls = %q, want one global and one workspace-scoped search", cassCalls)
	}
	if queries[0] != queries[1] {
		t.Fatalf("cass calls = %q, want both searches over the same text", cassCalls)
	}
	for _, term := range terms {
		if !strings.Contains(queries[0], term) {
			t.Fatalf("cass calls = %q, want the search over the bead (missing %q)", cassCalls, term)
		}
	}
}

// installAssignContextTracker stubs the tracker with a stateful fake: a claim
// makes the bead in_progress and owned by its actor, so a fresh assignment
// and a same-key recovery both pass the atomic eligibility gate.
func installAssignContextTracker(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	owners := map[string]string{}
	previousClaim, previousStatus, previousDetails := claimBeadForAssignmentWithPolicy, getBeadStatusForAssignment, getBeadAssignmentDetailsForAssignment
	claimBeadForAssignmentWithPolicy = func(_ context.Context, _ string, beadID, actor string, _ []string) (bv.BeadClaimResult, error) {
		mu.Lock()
		defer mu.Unlock()
		owners[beadID] = actor
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	getBeadStatusForAssignment = func(_ context.Context, _ string, beadID string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if owners[beadID] != "" {
			return "in_progress", nil
		}
		return "open", nil
	}
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		mu.Lock()
		defer mu.Unlock()
		details := &bv.BeadAssignmentDetails{
			ID: beadID, Title: assignContextTitle, IssueType: "task", Status: "open",
			Labels: []string{"gateway"}, Description: "Throttle bursts with a token bucket keyed by API key.",
		}
		if owner := owners[beadID]; owner != "" {
			details.Status, details.Assignee = "in_progress", owner
		}
		return details, nil
	}
	t.Cleanup(func() {
		claimBeadForAssignmentWithPolicy = previousClaim
		getBeadStatusForAssignment = previousStatus
		getBeadAssignmentDetailsForAssignment = previousDetails
	})
}

// installAssignContextObserver reports pane freshly idle on every observation
// except those refuse selects, which fail before any keystroke is sent.
func installAssignContextObserver(t *testing.T, session string, pane tmux.Pane, refuse func(call int32) bool) {
	t.Helper()
	var calls atomic.Int32
	previous := newAssignSessionObserver
	newAssignSessionObserver = func() assignSessionObserver {
		return fixedAssignSessionObserver{observe: func(context.Context, string) (statuspkg.SessionObservation, error) {
			if call := calls.Add(1); refuse != nil && refuse(call) {
				return statuspkg.SessionObservation{}, errors.New("pane became busy")
			}
			observedAt := time.Now().UTC()
			return statuspkg.SessionObservation{
				Session: session, ObservedAt: observedAt, Complete: true,
				Panes: []statuspkg.PaneObservation{{
					Pane: tmux.PaneRef{ID: pane.ID, WindowIndex: pane.WindowIndex, PaneIndex: pane.Index},
					Current: statuspkg.StateObservation{
						Status:     statuspkg.AgentStatus{State: statuspkg.StateIdle},
						ObservedAt: observedAt,
						Freshness:  statuspkg.FreshnessFresh,
						Confidence: 0.99,
					},
				}},
			}, nil
		}}
	}
	t.Cleanup(func() { newAssignSessionObserver = previous })
}

// setupAssignContextSession spawns a real tmux session whose codex pane runs
// cat, and returns the session, its project directory, and that pane.
func setupAssignContextSession(t *testing.T) (string, string, tmux.Pane) {
	t.Helper()
	testutil.RequireTmuxThrottled(t)
	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCodexCommandTemplate
	cfg.Agents.Gemini = testAgentCatCommandTemplate
	jsonOutput = true // non-interactive spawn creates the project directory
	session, _, codexPane := setupReassignSession(t, tmpDir)
	return session, tmpDir, codexPane
}

func assignContextLedgerRow(t *testing.T, session, beadID string) *assignment.Assignment {
	t.Helper()
	store, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("load assignment ledger: %v", err)
	}
	row := store.Get(beadID)
	if row == nil {
		t.Fatalf("%s missing from the assignment ledger", beadID)
	}
	return row
}

func waitForAssignContextPaneText(t *testing.T, paneID, marker string) {
	t.Helper()
	deadline := time.Now().Add(testutil.ScaleTimeout(10 * time.Second))
	for {
		output, err := tmux.CapturePaneOutput(paneID, 120)
		if err == nil && strings.Contains(output, marker) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane %s never showed %q (err=%v):\n%s", paneID, marker, err, output)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestExecuteAssignmentsEnhancedEnrichesPromptBeforeRecordingIntent drives the
// `ntm assign --auto` execution path against a real tmux agent pane with a
// stub cass: [cass.context] enabled=true enriches the prompt before the intent
// is recorded (delivered to the pane and persisted in the ledger), --no-cass
// disables it without touching cass, and a missing cass degrades to a
// recorded skip while the bead is still assigned.
func TestExecuteAssignmentsEnhancedEnrichesPromptBeforeRecordingIntent(t *testing.T) {
	snapshot := captureAssignGlobals()
	defer snapshot.restore()
	installAssignContextTracker(t)
	session, projectDir, codexPane := setupAssignContextSession(t)
	installAssignContextObserver(t, session, codexPane, nil)
	cassBin, cassLog := writeAssignContextStubCass(t)
	cfg.CASS.BinaryPath = cassBin
	cfg.CASS.Context.Enabled = true

	execute := func(beadID string, noCASS bool) AssignmentItem {
		t.Helper()
		out := &AssignOutputEnhanced{Assignments: []AssignmentItem{{
			BeadID: beadID, BeadTitle: assignContextTitle, Pane: codexPane.Index,
			PaneTarget: assignmentPaneTarget(codexPane), PaneID: codexPane.ID, AgentType: "codex",
		}}}
		opts := &AssignCommandOptions{
			Session: session, ProjectDir: projectDir, Template: "impl", Quiet: true,
			Timeout: 15 * time.Second, NoCASS: noCASS, policyProject: projectDir,
		}
		if err := executeAssignmentsEnhanced(t.Context(), session, out, opts); err != nil {
			t.Fatalf("assign %s: %v (errors %v)", beadID, err, out.Errors)
		}
		if item := out.Assignments[0]; !item.PromptSent {
			t.Fatalf("assign %s did not deliver: %+v", beadID, item)
		}
		return out.Assignments[0]
	}
	release := func(beadID string) {
		t.Helper()
		store, err := assignment.LoadStoreStrict(session)
		if err != nil {
			t.Fatalf("load ledger: %v", err)
		}
		if err := store.MarkFailed(beadID, "phase complete"); err != nil {
			t.Fatalf("free pane after %s: %v", beadID, err)
		}
		// Restart the fixture agent so the next phase meets a fresh composer
		// rather than the previous prompt's echo.
		if _, err := tmux.DefaultClient.Run("respawn-pane", "-k", "-t", codexPane.ID, `printf '\342\200\272 \n'; exec /bin/cat`); err != nil {
			t.Fatalf("respawn fixture agent: %v", err)
		}
		waitForAssignContextPaneText(t, codexPane.ID, "›")
	}

	// [cass.context] enabled=true with no flag: the history is injected.
	const enrichedBead = "ntm-ctx-config"
	enriched := execute(enrichedBead, false)
	if enriched.CASSInjection == nil || enriched.CASSInjection.ItemsInjected == 0 || enriched.CASSInjection.SkippedReason != "" {
		t.Fatalf("cass_injection = %+v, want injected history", enriched.CASSInjection)
	}
	raw, err := json.Marshal(enriched)
	if err != nil || !strings.Contains(string(raw), `"cass_injection"`) {
		t.Fatalf("assignment JSON lacks cass_injection: %s (%v)", raw, err)
	}
	cassCalls := readAssignContextStubLog(t, cassLog)
	assertAssignContextSearches(t, cassCalls, projectDir, "gateway", "bucket")
	if strings.Contains(cassCalls, "dependencies") {
		t.Fatalf("cass query carried template boilerplate: %q", cassCalls)
	}
	waitForAssignContextPaneText(t, codexPane.ID, assignContextCASSMarker)
	base := expandPromptTemplate(enrichedBead, assignContextTitle, "impl", "")
	row := assignContextLedgerRow(t, session, enrichedBead)
	if row.DispatchState != assignment.DispatchSent || !strings.Contains(row.PromptSent, assignContextCASSMarker) ||
		!strings.HasSuffix(row.PromptSent, "\n---\n\n"+base) {
		t.Fatalf("ledger row = %+v, want the enriched prompt recorded as sent", row)
	}
	if row.BaseIntentSHA256 != assignment.PromptSHA256(base) || row.IntentSHA256 != assignment.PromptSHA256(row.PromptSent) {
		t.Fatalf("ledger checksums base=%q intent=%q, want base over the template and intent over the enriched prompt", row.BaseIntentSHA256, row.IntentSHA256)
	}
	release(enrichedBead)

	// --no-cass overrides [cass.context] enabled=true and never runs cass.
	const disabledBead = "ntm-ctx-no-cass"
	disabled := execute(disabledBead, true)
	if disabled.CASSInjection != nil || disabled.MemoryInjection != nil {
		t.Fatalf("--no-cass assignment reported enrichment: cass=%+v memory=%+v", disabled.CASSInjection, disabled.MemoryInjection)
	}
	if calls := readAssignContextStubLog(t, cassLog); calls != cassCalls {
		t.Fatalf("--no-cass queried cass: %q", calls)
	}
	if row := assignContextLedgerRow(t, session, disabledBead); row.PromptSent != expandPromptTemplate(disabledBead, assignContextTitle, "impl", "") || row.BaseIntentSHA256 != "" {
		t.Fatalf("--no-cass ledger row = %+v, want the bare template prompt and no enrichment record", row)
	}
	release(disabledBead)

	// cass missing: still assigned, with the skip recorded.
	cfg.CASS.BinaryPath = filepath.Join(t.TempDir(), "no-such-cass")
	const degradedBead = "ntm-ctx-missing"
	degraded := execute(degradedBead, false)
	// Context search reports the cass client's ErrNotInstalled.
	if degraded.CASSInjection == nil || degraded.CASSInjection.ItemsInjected != 0 || !strings.Contains(degraded.CASSInjection.SkippedReason, "cass is not installed") {
		t.Fatalf("degraded cass_injection = %+v, want a recorded missing-cass skip", degraded.CASSInjection)
	}
	if row := assignContextLedgerRow(t, session, degradedBead); row.PromptSent != expandPromptTemplate(degradedBead, assignContextTitle, "impl", "") {
		t.Fatalf("degraded ledger prompt = %q, want the bare template prompt", row.PromptSent)
	}
}

// TestDirectPaneAssignWithCASSRecoveryReplaysRecordedPrompt drives
// `ntm assign --pane --with-cass`: the first attempt enriches and records the
// prompt, but the dispatch-time re-observation refuses before any keystroke;
// the same-intent re-run recovers that claim and delivers exactly the
// recorded enriched prompt and reservation inputs without querying cass again.
func TestDirectPaneAssignWithCASSRecoveryReplaysRecordedPrompt(t *testing.T) {
	snapshot := captureAssignGlobals()
	defer snapshot.restore()
	installAssignContextTracker(t)
	session, projectDir, codexPane := setupAssignContextSession(t)
	// Observation 1 is the direct preflight gate; observation 2 is the first
	// attempt's dispatch-time re-check.
	installAssignContextObserver(t, session, codexPane, func(call int32) bool { return call == 2 })
	cassBin, cassLog := writeAssignContextStubCass(t)
	cfg.CASS.BinaryPath = cassBin // [cass.context] stays disabled: --with-cass alone drives injection
	jsonOutput = true
	am := newPartialGrantAgentMail(t)
	am.grantAll = true
	t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
	paths := []string{"internal/gateway/limit.go", "internal/gateway/limit_test.go"}
	readDetails := getBeadAssignmentDetailsForAssignment
	metadataChanged := false
	getBeadAssignmentDetailsForAssignment = func(ctx context.Context, projectDir, beadID string) (*bv.BeadAssignmentDetails, error) {
		details, err := readDetails(ctx, projectDir, beadID)
		if details != nil {
			details.Description += " Edit `internal/gateway/limit.go` and `internal/gateway/limit_test.go`."
			if metadataChanged {
				details.Title = "Later task metadata"
				details.Description = "Edit `internal/gateway/unrelated.go`."
			}
		}
		return details, err
	}
	claim := claimBeadForAssignmentWithPolicy
	var claimCalls atomic.Int32
	claimBeadForAssignmentWithPolicy = func(ctx context.Context, projectDir, beadID, actor string, labels []string) (bv.BeadClaimResult, error) {
		claimCalls.Add(1)
		return claim(ctx, projectDir, beadID, actor, labels)
	}

	const beadID = "ntm-ctx-direct"
	run := func() (AssignEnvelope[DirectAssignData], error) {
		t.Helper()
		opts := &AssignCommandOptions{
			Session: session, ProjectDir: projectDir, BeadIDs: []string{beadID}, PaneSelector: codexPane.ID,
			Template: "impl", IgnoreDeps: true, Quiet: true, Timeout: 15 * time.Second, WithCASS: true, ReserveFiles: true,
			policyProject: projectDir,
		}
		output, runErr := captureStdout(t, func() error { return runDirectPaneAssignment(t.Context(), opts) })
		var envelope AssignEnvelope[DirectAssignData]
		if err := json.Unmarshal([]byte(output), &envelope); err != nil {
			t.Fatalf("decode direct assignment JSON: %v\n%s", err, output)
		}
		return envelope, runErr
	}

	first, err := run()
	if !errors.Is(err, errJSONFailure) || first.Success || first.Data == nil || first.Data.Assignment == nil {
		t.Fatalf("first attempt = %+v (err %v), want a refused dispatch", first, err)
	}
	if cass := first.Data.Assignment.CASSInjection; cass == nil || cass.ItemsInjected == 0 {
		t.Fatalf("first attempt cass_injection = %+v, want injected history", cass)
	}
	cassCalls := readAssignContextStubLog(t, cassLog)
	assertAssignContextSearches(t, cassCalls, projectDir, "gateway")
	pending := assignContextLedgerRow(t, session, beadID)
	if pending.Status != assignment.StatusClaimed || pending.DispatchState != assignment.DispatchPending ||
		!strings.Contains(pending.PendingPrompt, assignContextCASSMarker) ||
		pending.BaseIntentSHA256 != assignment.PromptSHA256(expandPromptTemplate(beadID, assignContextTitle, "impl", "")) {
		t.Fatalf("pending ledger row = %+v, want a claimed, undelivered, enriched intent", pending)
	}
	if !pending.ReservationRequired || !pending.ReservationDiscovery || !pending.ReservationCompleted ||
		!slices.Equal(pending.ReservationInputPaths, paths) || len(pending.ReservationIDs) != 2 {
		t.Fatalf("pending reservation = %+v, want both original input paths and grant handles", pending)
	}

	metadataChanged = true
	second, err := run()
	if err != nil || !second.Success || second.Data == nil || second.Data.Assignment == nil || !second.Data.Assignment.PromptSent {
		t.Fatalf("recovery = %+v (err %v), want the recorded intent delivered", second, err)
	}
	if second.Data.Assignment.CASSInjection != nil {
		t.Fatalf("recovery re-ran enrichment: %+v", second.Data.Assignment.CASSInjection)
	}
	if calls := readAssignContextStubLog(t, cassLog); calls != cassCalls {
		t.Fatalf("recovery queried cass again: %q", calls)
	}
	waitForAssignContextPaneText(t, codexPane.ID, assignContextCASSMarker)
	delivered := assignContextLedgerRow(t, session, beadID)
	if delivered.PromptSent != pending.PendingPrompt || delivered.DispatchState != assignment.DispatchSent ||
		delivered.IdempotencyKey != pending.IdempotencyKey || !slices.Equal(delivered.ReservationInputPaths, paths) ||
		!slices.Equal(delivered.ReservationIDs, pending.ReservationIDs) {
		t.Fatalf("recovered ledger row = %+v, want the recorded prompt and reservations under key %s", delivered, pending.IdempotencyKey)
	}
	third, err := run()
	if err != nil || !third.Success || third.Data == nil || third.Data.Assignment == nil ||
		third.Data.Receipt == nil || second.Data.Receipt == nil ||
		third.Data.Receipt.Transport.DeliveryID != second.Data.Receipt.Transport.DeliveryID {
		t.Fatalf("sent replay = %+v (err %v), want the original delivery receipt", third, err)
	}
	if row := assignContextLedgerRow(t, session, beadID); row.DispatchAttempts != delivered.DispatchAttempts ||
		row.ReservationAttempts != delivered.ReservationAttempts || row.ClaimAttempts != delivered.ClaimAttempts ||
		row.DispatchReceiptID != delivered.DispatchReceiptID || row.PromptSent != pending.PendingPrompt {
		t.Fatalf("recovered ledger row = %+v, want the recorded prompt sent under key %s", row, pending.IdempotencyKey)
	}
	am.mu.Lock()
	defer am.mu.Unlock()
	if claimCalls.Load() != 1 || len(am.reservationRequests) != 1 || !slices.Equal(am.reservationRequests[0], paths) ||
		len(am.active) != 2 || len(am.releasedIDs) != 0 {
		t.Fatalf("recovery duplicated side effects: claims=%d reservation requests=%v active=%v released=%v",
			claimCalls.Load(), am.reservationRequests, am.active, am.releasedIDs)
	}
}

// TestDirectPaneAssignReservationReplay covers ntm#434 through the direct
// assignment surface: a saved reservation must not turn an identical retry
// into an idempotency conflict, including after a partial grant.
func TestDirectPaneAssignReservationReplay(t *testing.T) {
	for _, grantAll := range []bool{true, false} {
		t.Run(fmt.Sprintf("full_grant=%t", grantAll), func(t *testing.T) {
			var observations atomic.Int32
			f := newUndeliveredAssignFixture(t, func(call int32) bool {
				observations.Store(call)
				return call > 1
			})
			am := newPartialGrantAgentMail(t)
			am.grantAll = grantAll
			t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
			jsonOutput = true
			const beadID = "ntm-434-replay"
			paths := []string{"internal/gateway/limit.go", "internal/gateway/limit_test.go"}
			opts := &AssignCommandOptions{
				Session: f.session, ProjectDir: f.projectDir, BeadIDs: []string{beadID}, PaneSelector: f.pane.ID,
				Template: "impl", IgnoreDeps: true, Quiet: true, Timeout: 10 * time.Second,
				NoCASS: true, ReserveFiles: true, policyProject: f.projectDir,
			}
			run := func(wantCode, wantMessage string) AssignEnvelope[DirectAssignData] {
				t.Helper()
				output, runErr := captureStdout(t, func() error { return runDirectPaneAssignment(t.Context(), opts) })
				var envelope AssignEnvelope[DirectAssignData]
				if err := json.Unmarshal([]byte(output), &envelope); err != nil {
					t.Fatalf("decode assignment JSON: %v\n%s", err, output)
				}
				if !errors.Is(runErr, errJSONFailure) || envelope.Success || envelope.Error == nil ||
					envelope.Error.Code != wantCode || !strings.Contains(envelope.Error.Message, wantMessage) {
					t.Fatalf("assignment = %+v (err %v), want %s containing %q", envelope, runErr, wantCode, wantMessage)
				}
				return envelope
			}
			wantCode, wantMessage, grants := "ASSIGN_ERROR", assignment.ErrReservationReleaseRequired.Error(), 1
			if grantAll {
				wantCode, wantMessage, grants = "SEND_ERROR", "pane became busy", 2
			}
			run(wantCode, wantMessage)
			pending := assignContextLedgerRow(t, f.session, beadID)
			if pending.Status != assignment.StatusClaimed || pending.DispatchState != assignment.DispatchPending ||
				!pending.ReservationRequired || !pending.ReservationDiscovery ||
				!slices.Equal(pending.ReservationInputPaths, paths) || !slices.Equal(pending.ReservationRequested, paths) ||
				len(pending.ReservationIDs) != grants || pending.ReservationCompleted != grantAll {
				t.Fatalf("first attempt lost claim or reservation inputs: %+v", pending)
			}
			am.mu.Lock()
			readsBeforeRetry := am.reservationReads
			// The partial-grant scenario's foreign conflict is now gone, but
			// our own partial lease still requires explicit reconciliation.
			am.grantAll = true
			am.mu.Unlock()

			retried := run(wantCode, wantMessage)
			row := assignContextLedgerRow(t, f.session, beadID)
			if row.IdempotencyKey != pending.IdempotencyKey || row.ClaimActor != pending.ClaimActor ||
				!slices.Equal(row.ReservationInputPaths, paths) || !slices.Equal(row.ReservationIDs, pending.ReservationIDs) ||
				row.ReservationAttempts != 1 || row.ClaimAttempts != 1 {
				t.Fatalf("retry changed the original claim or reservation: %+v", row)
			}
			if retried.Data == nil || retried.Data.FileReservations == nil ||
				!slices.Equal(retried.Data.FileReservations.Requested, paths) || len(retried.Data.FileReservations.Granted) != grants {
				t.Fatalf("retry lost the original requested/granted scope: %+v", retried.Data)
			}
			am.mu.Lock()
			readsAfterRetry, requestsAfterRetry, activeAfterRetry := am.reservationReads, len(am.reservationRequests), len(am.active)
			am.mu.Unlock()
			if requestsAfterRetry != 1 || activeAfterRetry != grants {
				t.Fatalf("retry acquired duplicate leases: requests=%d active=%d", requestsAfterRetry, activeAfterRetry)
			}
			if grantAll {
				if observations.Load() != 3 || row.DispatchAttempts != pending.DispatchAttempts+1 || readsAfterRetry <= readsBeforeRetry {
					t.Fatalf("retry did not recheck the lease and readiness: observations=%d attempts=%d reads=%d->%d",
						observations.Load(), row.DispatchAttempts, readsBeforeRetry, readsAfterRetry)
				}
				// External lease loss must reacquire the persisted input scope,
				// even if the bead now mentions a completely different file.
				readDetails := getBeadAssignmentDetailsForAssignment
				getBeadAssignmentDetailsForAssignment = func(ctx context.Context, projectDir, id string) (*bv.BeadAssignmentDetails, error) {
					details, err := readDetails(ctx, projectDir, id)
					if details != nil {
						details.Title = "Changed metadata"
						details.Description = "Edit `internal/gateway/unrelated.go`."
					}
					return details, err
				}
				am.mu.Lock()
				am.active = map[int]agentmail.FileReservation{}
				am.mu.Unlock()
				run(wantCode, wantMessage)
				row = assignContextLedgerRow(t, f.session, beadID)
				if row.ReservationAttempts != 2 || !slices.Equal(row.ReservationInputPaths, paths) ||
					!slices.Equal(row.ReservedPaths, paths) || slices.Equal(row.ReservationIDs, pending.ReservationIDs) {
					t.Fatalf("reacquisition changed the original reservation scope or reused missing handles: %+v", row)
				}
			} else if observations.Load() != 1 || row.DispatchAttempts != 0 || row.ReservationError == "" {
				t.Fatalf("partial lease bypassed its dispatch barrier: observations=%d row=%+v", observations.Load(), row)
			}

			// A changed command remains a conflicting intent; restoration is
			// valid only for the original idempotency key.
			opts.ReserveFiles = false
			run("CLAIM_CONFLICT", assignment.ErrClaimConflict.Error())
			unchanged := assignContextLedgerRow(t, f.session, beadID)
			if unchanged.IdempotencyKey != row.IdempotencyKey || unchanged.DispatchAttempts != row.DispatchAttempts ||
				!unchanged.ReservationRequired || !slices.Equal(unchanged.ReservationIDs, row.ReservationIDs) {
				t.Fatalf("changed reservation policy replaced the active intent: %+v", unchanged)
			}
			f.mu.Lock()
			owner, claims, releases := f.owners[beadID], len(f.claimed), len(f.released)
			f.mu.Unlock()
			if owner != pending.ClaimActor || claims != 1 || releases != 0 {
				t.Fatalf("retries changed tracker ownership: owner=%q claims=%d releases=%d", owner, claims, releases)
			}
			am.mu.Lock()
			defer am.mu.Unlock()
			if len(am.reservationRequests) != row.ReservationAttempts || len(am.releasedIDs) != 0 {
				t.Fatalf("unexpected reservation effects: requests=%v released=%v", am.reservationRequests, am.releasedIDs)
			}
			for _, requested := range am.reservationRequests {
				if !slices.Equal(requested, paths) {
					t.Fatalf("reservation request = %v, want original paths %v", requested, paths)
				}
			}
		})
	}
}

// A refused direct assignment stays retryable. Changing its prompt must
// explain how to start over without dispatching or releasing it (ntm#435).
func TestDirectPaneAssignChangedUnsentPrompt(t *testing.T) {
	f := newUndeliveredAssignFixture(t, func(call int32) bool { return call > 1 })
	jsonOutput = true
	const beadID = "ntm-435-unsent"
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, BeadIDs: []string{beadID}, PaneSelector: f.pane.ID,
		Prompt: "Alpha", IgnoreDeps: true, Quiet: true, Timeout: 10 * time.Second, NoCASS: true, policyProject: f.projectDir,
	}
	run := func(code string) AssignEnvelope[DirectAssignData] {
		t.Helper()
		output, err := captureStdout(t, func() error { return runDirectPaneAssignment(t.Context(), opts) })
		var envelope AssignEnvelope[DirectAssignData]
		if decodeErr := json.Unmarshal([]byte(output), &envelope); decodeErr != nil {
			t.Fatalf("decode assignment: %v\n%s", decodeErr, output)
		}
		if !errors.Is(err, errJSONFailure) || envelope.Success || envelope.Error == nil || envelope.Error.Code != code {
			t.Fatalf("got %s (err %v), want %s", output, err, code)
		}
		return envelope
	}

	run("SEND_ERROR")
	run("SEND_ERROR")
	pending := assignContextLedgerRow(t, f.session, beadID)
	opts.Prompt = "Beta"
	conflict := run("UNSENT_ASSIGNMENT")
	wantClear := fmt.Sprintf("ntm assign '%s' --clear '%s' --repo '%s'", f.session, beadID, f.projectDir)
	if !strings.Contains(conflict.Error.Message, wantClear) || strings.Contains(conflict.Error.Message, "another actor") ||
		conflict.Data == nil || conflict.Data.Receipt != nil || conflict.Data.Assignment == nil ||
		conflict.Data.Assignment.PromptSent || conflict.Data.Assignment.Prompt != "" {
		t.Fatalf("unexpected recovery guidance or delivery evidence: %+v data=%+v", conflict.Error, conflict.Data)
	}
	jsonOutput = false
	if err := runDirectPaneAssignment(t.Context(), opts); err == nil || err.Error() != conflict.Error.Message {
		t.Fatalf("plain error = %v, want %q", err, conflict.Error.Message)
	}
	jsonOutput = true
	row := assignContextLedgerRow(t, f.session, beadID)
	if row.IdempotencyKey != pending.IdempotencyKey || row.PendingPrompt != "Alpha" || row.DispatchAttempts != 2 ||
		row.DispatchState != assignment.DispatchPending || row.ClaimActor != pending.ClaimActor {
		t.Fatalf("changed prompt disturbed the original assignment: %+v", row)
	}
	f.mu.Lock()
	owner, claims, releases := f.owners[beadID], len(f.claimed), len(f.released)
	f.owners[beadID] = "OtherWorker"
	f.mu.Unlock()
	if owner != pending.ClaimActor || claims != 1 || releases != 0 {
		t.Fatalf("owner=%q claims=%d releases=%d, want one unchanged claim", owner, claims, releases)
	}
	if foreign := run("CLAIM_CONFLICT"); strings.Contains(foreign.Error.Message, "--clear") {
		t.Fatalf("suggested clearing a competing claim: %+v", foreign.Error)
	}
	f.mu.Lock()
	owner = f.owners[beadID]
	f.owners[beadID] = pending.ClaimActor
	f.mu.Unlock()
	if owner != "OtherWorker" {
		t.Fatalf("competing claim replaced by %q", owner)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	if output, err := captureStdout(t, func() error { return runClearSpecificBeads(cmd, f.session, beadID) }); err != nil {
		t.Fatalf("explicit clear: %v\n%s", err, output)
	}
	f.assertReleased(t, beadID)
}

// TestResolvePromptContextOptionsMirrorsSendPrecedence pins the flag/config
// precedence the assignment surfaces share with --robot-send, and that every
// assignment command registers the flags.
func TestResolvePromptContextOptionsMirrorsSendPrecedence(t *testing.T) {
	cfgOn := config.Default() // [cass.context] enabled=true, [memory] send_injection=false
	cfgOn.CASS.Context.MaxTokens = 777
	cfgOn.Memory.SendMaxRules = 2

	if opts := resolvePromptContextOptions(false, false, false, cfgOn); !opts.WithCASS || opts.WithMemory || opts.InjectConfig == nil || opts.InjectConfig.MaxTokens != 777 {
		t.Fatalf("config default = %+v, want CASS on with [cass.context] parameters and memory off", opts)
	}
	if opts := resolvePromptContextOptions(true, true, false, cfgOn); opts.WithCASS {
		t.Fatal("--no-cass must override both --with-cass and [cass.context] enabled=true")
	}
	if opts := resolvePromptContextOptions(false, false, true, cfgOn); !opts.WithMemory || opts.MemoryInject == nil || opts.MemoryInject.MaxRules != 2 {
		t.Fatalf("--with-memory = %+v, want memory on with [memory] send_max_rules", opts)
	}
	cfgOn.Memory.SendInjection = true
	if opts := resolvePromptContextOptions(false, false, false, cfgOn); !opts.WithMemory {
		t.Fatal("[memory] send_injection=true must enable memory by default")
	}
	cfgOn.Memory.Enabled = false
	if opts := resolvePromptContextOptions(false, false, true, cfgOn); !opts.WithMemory || opts.MemoryInject.Enabled {
		t.Fatalf("[memory] enabled=false + --with-memory = %+v, want a request that degrades to a recorded skip", opts)
	}
	cfgOff := config.Default()
	cfgOff.CASS.Context.Enabled = false
	if opts := resolvePromptContextOptions(false, false, false, cfgOff); opts.Enabled() {
		t.Fatalf("[cass.context] off without flags = %+v, want nothing enabled", opts)
	}
	if opts := resolvePromptContextOptions(true, false, false, cfgOff); !opts.WithCASS {
		t.Fatal("--with-cass must enable injection when [cass.context] is off")
	}

	for name, cmd := range map[string]*cobra.Command{"assign": newAssignCmd(), "coordinator assign": newCoordinatorAssignCmd()} {
		for _, flag := range []string{"with-cass", "no-cass", "with-memory"} {
			if cmd.Flags().Lookup(flag) == nil {
				t.Errorf("ntm %s missing --%s", name, flag)
			}
		}
	}
}

// undeliveredAssignFixture drives executeAssignmentsEnhanced against a fake
// tmux binary (one idle codex pane) and a stubbed tracker, so a test can make
// an assignment fail before anything reaches the pane and then inspect what
// the failure left behind.
type undeliveredAssignFixture struct {
	session    string
	projectDir string
	pane       tmux.Pane

	mu       sync.Mutex
	owners   map[string]string
	claimed  []string
	released []string
}

func newUndeliveredAssignFixture(t *testing.T, refuseObservation func(call int32) bool) *undeliveredAssignFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux binary needs a POSIX shell")
	}
	snapshot := captureAssignGlobals()
	t.Cleanup(snapshot.restore)
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	cfg = config.Default()
	cfg.CASS.Context.Enabled = false
	cfg.Memory.SendInjection = false
	// --clear resolves the project the same way; point it at the fixture.
	assignRepoPath = projectDir

	f := &undeliveredAssignFixture{
		session:    fmt.Sprintf("undelivered-%d", time.Now().UnixNano()),
		projectDir: projectDir,
		owners:     map[string]string{},
	}
	f.pane = tmux.Pane{
		ID: "%31", Index: 1, WindowIndex: 0, Title: f.session + "__cod_1",
		Type: tmux.AgentCodex, RecordedType: tmux.AgentCodex, Command: "codex", Width: 120, Height: 40,
	}
	line := strings.Join([]string{
		f.pane.ID, "1", f.pane.Title, "codex", "120", "40", "1", "4242", "0", "cod", "", "", "0", "[]",
	}, tmux.FieldSeparator)
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    list-panes) printf '%s\\n' '" + line + "'; exit 0 ;;\n" +
		"    send-keys|paste-buffer|load-buffer|set-buffer) echo \"unexpected delivery: $*\" >&2; exit 1 ;;\n" +
		"  esac\n" +
		"done\n" +
		"exit 0\n"
	binary := filepath.Join(root, "tmux")
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = previousClient })
	installAssignContextObserver(t, f.session, f.pane, refuseObservation)

	previousClaim, previousStatus := claimBeadForAssignmentWithPolicy, getBeadStatusForAssignment
	previousDetails, previousRelease := getBeadAssignmentDetailsForAssignment, releaseBeadClaimForAssignment
	t.Cleanup(func() {
		claimBeadForAssignmentWithPolicy, getBeadStatusForAssignment = previousClaim, previousStatus
		getBeadAssignmentDetailsForAssignment, releaseBeadClaimForAssignment = previousDetails, previousRelease
	})
	claimBeadForAssignmentWithPolicy = func(_ context.Context, _ string, beadID, actor string, _ []string) (bv.BeadClaimResult, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.claimed = append(f.claimed, beadID)
		if owner := f.owners[beadID]; owner != "" {
			return bv.BeadClaimResult{}, fmt.Errorf("%w: %s is owned by %s", bv.ErrBeadAlreadyClaimed, beadID, owner)
		}
		f.owners[beadID] = actor
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	getBeadStatusForAssignment = func(_ context.Context, _ string, beadID string) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.owners[beadID] != "" {
			return "in_progress", nil
		}
		return "open", nil
	}
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		details := &bv.BeadAssignmentDetails{
			ID: beadID, Title: "Tighten internal/gateway/limit.go and internal/gateway/limit_test.go",
			IssueType: "task", Status: "open",
			Description: "Edit `internal/gateway/limit.go` and `internal/gateway/limit_test.go`.",
		}
		if owner := f.owners[beadID]; owner != "" {
			details.Status, details.Assignee = "in_progress", owner
		}
		return details, nil
	}
	releaseBeadClaimForAssignment = func(_ context.Context, _ string, beadID, actor string) (bool, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		owner := f.owners[beadID]
		if owner == "" {
			return false, nil
		}
		if owner != actor {
			return false, &bv.BeadClaimReleaseBlockedError{BeadID: beadID, ExpectedActor: actor, CurrentActor: owner, Status: "in_progress"}
		}
		delete(f.owners, beadID)
		f.released = append(f.released, beadID)
		return true, nil
	}
	return f
}

func (f *undeliveredAssignFixture) execute(t *testing.T, beadID string, reserveFiles bool) (*AssignOutputEnhanced, error) {
	t.Helper()
	return f.executeContext(t, t.Context(), beadID, reserveFiles)
}

func (f *undeliveredAssignFixture) executeContext(t *testing.T, ctx context.Context, beadID string, reserveFiles bool) (*AssignOutputEnhanced, error) {
	t.Helper()
	out := &AssignOutputEnhanced{Assignments: []AssignmentItem{{
		BeadID: beadID, BeadTitle: "Tighten the gateway limiter", Pane: f.pane.Index,
		PaneTarget: assignmentPaneTarget(f.pane), PaneID: f.pane.ID, AgentType: "codex", AgentName: "BlueLake",
	}}}
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, Template: "impl", Quiet: true,
		Timeout: 10 * time.Second, NoCASS: true, ReserveFiles: reserveFiles, policyProject: f.projectDir,
	}
	return out, executeAssignmentsEnhanced(ctx, f.session, out, opts)
}

// assertReleased checks that a failed assignment left no ledger row, no
// tracker claim, and no ownership of the pane.
func (f *undeliveredAssignFixture) assertReleased(t *testing.T, beadID string) {
	t.Helper()
	store, err := assignment.LoadStoreStrict(f.session)
	if err != nil {
		t.Fatalf("load ledger: %v", err)
	}
	if row := store.Get(beadID); row != nil {
		t.Fatalf("failed assignment still in the ledger: status=%s dispatch=%s reservation=%s", row.Status, row.DispatchState, row.ReservationState)
	}
	activePanes, err := loadActiveAssignmentPanes(f.session)
	if err != nil {
		t.Fatal(err)
	}
	if owner, held := activePanes[f.pane.ID]; held {
		t.Fatalf("pane %s still held by %s after the failed assignment", f.pane.ID, owner)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if owner := f.owners[beadID]; owner != "" {
		t.Fatalf("tracker claim on %s still held by %s", beadID, owner)
	}
}

// TestExecuteAssignmentsReleasesUndeliveredAssignment covers ntm#409: when an
// assignment fails before anything reaches the pane, the bead is released
// back to ready and the pane stays placeable for the next scan, instead of
// both being held by a claim nobody works.
func TestExecuteAssignmentsReleasesUndeliveredAssignment(t *testing.T) {
	t.Run("dispatch refused before actuation", func(t *testing.T) {
		// Observation 1 is the execution gate, 2 the dispatch-time recheck.
		f := newUndeliveredAssignFixture(t, func(call int32) bool { return call == 2 })
		out, err := f.execute(t, "ntm-409-dispatch", false)
		if err == nil || len(out.Errors) == 0 || !strings.Contains(out.Errors[0], "not freshly and confidently idle") &&
			!strings.Contains(out.Errors[0], "pane became busy") {
			t.Fatalf("err=%v errors=%v, want a refused dispatch", err, out.Errors)
		}
		if out.Assignments[0].PromptSent {
			t.Fatal("refused dispatch reported as sent")
		}
		f.assertReleased(t, "ntm-409-dispatch")
		if len(f.released) != 1 {
			t.Fatalf("claim releases = %v, want exactly one", f.released)
		}

		// The next scan can place work on the same pane at once.
		installAssignContextObserver(t, f.session, f.pane, func(call int32) bool { return call == 2 })
		if _, err := f.execute(t, "ntm-409-next", false); err == nil {
			t.Fatal("second attempt unexpectedly delivered through the refusing observer")
		}
		f.assertReleased(t, "ntm-409-next")
	})

	t.Run("reservation only partly granted", func(t *testing.T) {
		f := newUndeliveredAssignFixture(t, nil)
		am := newPartialGrantAgentMail(t)
		t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
		out, err := f.execute(t, "ntm-409-lease", true)
		if err == nil || len(out.Errors) == 0 || !strings.Contains(out.Errors[0], "reserve files") {
			t.Fatalf("err=%v errors=%v, want a reservation failure", err, out.Errors)
		}
		f.assertReleased(t, "ntm-409-lease")
		am.mu.Lock()
		defer am.mu.Unlock()
		if len(am.active) != 0 || len(am.releasedIDs) == 0 {
			t.Fatalf("partial lease not released: active=%v released=%v", am.active, am.releasedIDs)
		}
	})
	t.Run("explicit ProjectDir works without global assignRepoPath", func(t *testing.T) {
		f := newUndeliveredAssignFixture(t, func(call int32) bool { return call == 2 })
		// Clear the global --repo flag so rollback MUST honor opts.ProjectDir.
		assignRepoPath = ""
		am := newPartialGrantAgentMail(t)
		am.grantAll = true
		t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
		out, err := f.execute(t, "ntm-409-projdir", true)
		if err == nil || len(out.Errors) == 0 || !strings.Contains(out.Errors[0], "not freshly and confidently idle") &&
			!strings.Contains(out.Errors[0], "pane became busy") {
			t.Fatalf("err=%v errors=%v, want a refused dispatch", err, out.Errors)
		}
		f.assertReleased(t, "ntm-409-projdir")
		am.mu.Lock()
		defer am.mu.Unlock()
		if len(am.active) != 0 || len(am.releasedIDs) != 2 {
			t.Fatalf("full leases were not released using opts.ProjectDir: active=%v released=%v", am.active, am.releasedIDs)
		}
		// Reservations are keyed by the symlink-resolved project, as Agent Mail
		// registers it (macOS t.TempDir() is a /var -> /private/var alias), and
		// the release must use the key the leases were granted under.
		if want := testutil.CanonicalPath(t, f.projectDir); am.lastReleaseProject != want || am.projectKey != want {
			t.Fatalf("release_file_reservations project_key = %q (reserved under %q), want %q", am.lastReleaseProject, am.projectKey, want)
		}
	})

	t.Run("parent context cancellation rolls back undelivered claim", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newUndeliveredAssignFixture(t, func(call int32) bool {
			if call == 2 {
				cancel()
			}
			return false
		})
		assignRepoPath = ""
		out := &AssignOutputEnhanced{Assignments: []AssignmentItem{{
			BeadID: "ntm-409-cancel", BeadTitle: "Tighten the gateway limiter", Pane: f.pane.Index,
			PaneTarget: assignmentPaneTarget(f.pane), PaneID: f.pane.ID, AgentType: "codex", AgentName: "BlueLake",
		}}}
		opts := &AssignCommandOptions{
			Session: f.session, ProjectDir: f.projectDir, Template: "impl", Quiet: true,
			Timeout: 10 * time.Second, NoCASS: true, ReserveFiles: false, policyProject: f.projectDir,
		}
		err := executeAssignmentsEnhanced(ctx, f.session, out, opts)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		f.assertReleased(t, "ntm-409-cancel")
	})
}

func TestExecuteAssignmentsCancellationReleasesUndeliveredAssignment(t *testing.T) {
	cleanupFailure := errors.New("tracker unavailable during cleanup")
	for _, test := range []struct {
		name              string
		cancelDuringClaim bool
		cleanupErr        error
	}{
		{name: "canceled before dispatch"},
		{name: "claim reply lost on cancellation", cancelDuringClaim: true},
		{name: "cleanup failure retains barrier", cleanupErr: cleanupFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			type cleanupContextKey struct{}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), cleanupContextKey{}, "assignment-cleanup"))
			defer cancel()
			f := newUndeliveredAssignFixture(t, func(call int32) bool {
				if call == 2 {
					cancel()
					return true
				}
				return false
			})
			if test.cancelDuringClaim {
				claim := claimBeadForAssignmentWithPolicy
				claimBeadForAssignmentWithPolicy = func(claimCtx context.Context, projectDir, beadID, actor string, labels []string) (bv.BeadClaimResult, error) {
					if _, err := claim(claimCtx, projectDir, beadID, actor, labels); err != nil {
						return bv.BeadClaimResult{}, err
					}
					// The tracker accepted the claim, but cancellation hid its reply.
					cancel()
					return bv.BeadClaimResult{}, context.Canceled
				}
			}

			release := releaseBeadClaimForAssignment
			releaseCalls := 0
			releaseBeadClaimForAssignment = func(releaseCtx context.Context, projectDir, beadID, actor string) (bool, error) {
				releaseCalls++
				if ctx.Err() == nil || releaseCtx.Err() != nil {
					t.Fatalf("cleanup inherited canceled context: attempt=%v cleanup=%v", ctx.Err(), releaseCtx.Err())
				}
				if releaseCtx.Value(cleanupContextKey{}) != "assignment-cleanup" {
					t.Fatal("cleanup lost the assignment context values")
				}
				deadline, ok := releaseCtx.Deadline()
				if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 10*time.Second {
					t.Fatalf("cleanup has no bounded fresh deadline: deadline=%v ok=%v", deadline, ok)
				}
				if test.cleanupErr != nil {
					return false, test.cleanupErr
				}
				return release(releaseCtx, projectDir, beadID, actor)
			}

			const beadID = "ntm-409-canceled"
			out, err := f.executeContext(t, ctx, beadID, false)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("execution error=%v, want cancellation", err)
			}
			if releaseCalls != 1 {
				t.Fatalf("claim release calls=%d, want 1", releaseCalls)
			}
			if out.Assignments[0].PromptSent || out.Summary.AssignedCount != 0 {
				t.Fatalf("canceled unsent assignment reported as delivered: %+v", out)
			}
			if test.cleanupErr == nil {
				f.assertReleased(t, beadID)
				return
			}
			if !errors.Is(err, test.cleanupErr) || len(out.Errors) != 2 || !strings.Contains(out.Errors[1], test.cleanupErr.Error()) {
				t.Fatalf("cleanup failure hidden by cancellation: err=%v errors=%v", err, out.Errors)
			}
			store, loadErr := assignment.LoadStoreStrict(f.session)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			kept := store.Get(beadID)
			if kept == nil || kept.DispatchState != assignment.DispatchPending ||
				kept.ClearState != assignment.ClearStateLeasesReleased || kept.ClearError == "" {
				t.Fatalf("failed cleanup lost its durable barrier: %+v", kept)
			}
			if f.owners[beadID] != kept.ClaimActor || len(f.released) != 0 {
				t.Fatalf("failed cleanup released its claim: owners=%v released=%v", f.owners, f.released)
			}
		})
	}
}

// TestRollbackUndeliveredAssignmentKeepsOutcomeUnknownSends pins the safety
// boundary of the ntm#409 rollback, including cancellation: only the same
// generation with explicit pending delivery can release its claim and pane.
func TestRollbackUndeliveredAssignmentKeepsOutcomeUnknownSends(t *testing.T) {
	for _, test := range []struct {
		name     string
		dispatch assignment.DispatchState
		key      string
	}{
		{name: "outcome unknown", dispatch: assignment.DispatchSending, key: "key-sending"},
		{name: "delivered", dispatch: assignment.DispatchSent, key: "key-sending"},
		{name: "missing delivery evidence", key: "key-sending"},
		{name: "unrecognized delivery evidence", dispatch: "unrecognized", key: "key-sending"},
		{name: "other generation", dispatch: assignment.DispatchPending, key: "another-generation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newUndeliveredAssignFixture(t, nil)
			store, err := assignment.LoadStoreStrict(f.session)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			row := &assignment.Assignment{
				BeadID: "ntm-409-sending", Pane: f.pane.Index, OccupancyKey: f.pane.ID, DispatchTarget: f.pane.ID,
				AgentType: "codex", AgentName: "BlueLake", Status: assignment.StatusClaimed, AssignedAt: now,
				IdempotencyKey: "key-sending", ClaimActor: "BlueLake/ntm-sending", DispatchState: test.dispatch,
				DispatchStartedAt: &now,
			}
			store.Assignments[row.BeadID] = row
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.owners[row.BeadID] = row.ClaimActor
			f.mu.Unlock()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			removed, err := rollbackUndeliveredAssignment(ctx, store, f.session, f.projectDir, row.BeadID, test.key, time.Second)
			if err != nil || removed {
				t.Fatalf("rollback(%s) = %v, %v; want the protected row kept", test.key, removed, err)
			}
			if test.dispatch == assignment.DispatchSending {
				// A stale pre-lock snapshot that still says pending must not
				// pass undeliveredOnly once the locked row is outcome-unknown.
				stalePending := *row
				stalePending.DispatchState = assignment.DispatchPending
				if _, err := clearStoredAssignmentWithOptions(t.Context(), store, f.session, &stalePending, assignmentClearOptions{
					expected:               []assignment.AssignmentStatus{assignment.StatusClaiming, assignment.StatusClaimed},
					undeliveredOnly:        true,
					expectedIdempotencyKey: row.IdempotencyKey,
					projectDir:             f.projectDir,
				}); !errors.Is(err, errAssignmentRollbackSkipped) {
					t.Fatalf("locked undeliveredOnly guard = %v, want errAssignmentRollbackSkipped", err)
				}
			}
			if kept := store.Get(row.BeadID); kept == nil || kept.DispatchState != test.dispatch || kept.ClearState != assignment.ClearStateNone {
				t.Fatalf("protected dispatch barrier lost: %+v", kept)
			}
			f.mu.Lock()
			owner := f.owners[row.BeadID]
			released := append([]string(nil), f.released...)
			f.mu.Unlock()
			if owner != row.ClaimActor || len(released) != 0 {
				t.Fatalf("protected claim released: owners=%q released=%v", owner, released)
			}
		})
	}
}

// partialGrantAgentMail is a minimal Agent Mail JSON-RPC server that grants
// the first requested path (or all paths when grantAll is set), reports any
// remaining paths as held by another agent, and records releases.
type partialGrantAgentMail struct {
	server              *httptest.Server
	mu                  sync.Mutex
	grantAll            bool
	projectKey          string
	lastReleaseProject  string
	nextID              int
	active              map[int]agentmail.FileReservation
	releasedIDs         []int
	reservationRequests [][]string
	reservationReads    int
}

func newPartialGrantAgentMail(t *testing.T) *partialGrantAgentMail {
	t.Helper()
	am := &partialGrantAgentMail{nextID: 4090, active: map[int]agentmail.FileReservation{}}
	am.server = httptest.NewServer(http.HandlerFunc(am.serve))
	t.Cleanup(am.server.Close)
	return am
}

func (am *partialGrantAgentMail) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}
	var req agentmail.JSONRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	params, _ := req.Params.(map[string]any)
	args, _ := params["arguments"].(map[string]any)
	am.mu.Lock()
	var result any = map[string]any{}
	switch req.Method {
	case "tools/call":
		switch params["name"] {
		case "health_check":
			result = map[string]any{"status": "ok"}
		case "ensure_project":
			key, _ := args["human_key"].(string)
			am.projectKey = key
			result = agentmail.Project{ID: 1, Slug: "project", HumanKey: key}
		case "file_reservation_paths":
			if key, _ := args["project_key"].(string); key != "" {
				am.projectKey = key
			}
			agentName, _ := args["agent_name"].(string)
			reason, _ := args["reason"].(string)
			paths, _ := args["paths"].([]any)
			requested := make([]string, 0, len(paths))
			granted := []agentmail.FileReservation{}
			conflicts := []agentmail.ReservationConflict{}
			for i, raw := range paths {
				path, _ := raw.(string)
				requested = append(requested, path)
				if !am.grantAll && i > 0 {
					conflicts = append(conflicts, agentmail.ReservationConflict{Path: path, Holders: []string{"OtherAgent"}})
					continue
				}
				am.nextID++
				now := time.Now().UTC()
				grant := agentmail.FileReservation{
					ID: am.nextID, ProjectID: 1, PathPattern: path, AgentName: agentName, Exclusive: true, Reason: reason,
					CreatedTS: agentmail.FlexTime{Time: now}, ExpiresTS: agentmail.FlexTime{Time: now.Add(time.Hour)},
				}
				am.active[grant.ID] = grant
				granted = append(granted, grant)
			}
			am.reservationRequests = append(am.reservationRequests, requested)
			result = agentmail.ReservationResult{Granted: granted, Conflicts: conflicts}
		case "release_file_reservations":
			am.lastReleaseProject, _ = args["project_key"].(string)
			released := 0
			ids, _ := args["file_reservation_ids"].([]any)
			for _, raw := range ids {
				id, _ := raw.(float64)
				if _, ok := am.active[int(id)]; ok {
					delete(am.active, int(id))
					am.releasedIDs = append(am.releasedIDs, int(id))
					released++
				}
			}
			if len(ids) == 0 {
				for id := range am.active {
					am.releasedIDs = append(am.releasedIDs, id)
					released++
				}
				am.active = map[int]agentmail.FileReservation{}
			}
			now := agentmail.FlexTime{Time: time.Now().UTC()}
			result = agentmail.ReleaseReservationsResult{Released: released, ReleasedAt: &now}
		}
		raw, _ := json.Marshal(result)
		result = map[string]any{"structuredContent": json.RawMessage(raw)}
	case "resources/read":
		uri, _ := params["uri"].(string)
		var data any = map[string]any{}
		switch {
		case strings.HasPrefix(uri, "resource://project/"):
			data = agentmail.Project{ID: 1, Slug: "project", HumanKey: am.projectKey}
		case strings.HasPrefix(uri, "resource://file_reservations/"):
			am.reservationReads++
			rows := []agentmail.FileReservation{}
			for _, row := range am.active {
				rows = append(rows, row)
			}
			data = rows
		}
		text, _ := json.Marshal(data)
		result = map[string]any{"contents": []map[string]string{{"uri": uri, "text": string(text)}}}
	}
	am.mu.Unlock()
	raw, _ := json.Marshal(result)
	_ = json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
}

// TestExecuteAssignmentsReleasesLeasesLeftOnTerminalGeneration covers ntm#413:
// a bead whose previous generation is terminal but still holds lease handles
// was refused on every scan ("reconcile and clear assignment ... before
// starting a new generation") and nothing retired the row. The next
// generation now releases the leftover leases first and proceeds.
func TestExecuteAssignmentsReleasesLeasesLeftOnTerminalGeneration(t *testing.T) {
	const beadID = "ntm-413-leftover"
	seed := func(t *testing.T, pendingEvent string) (*undeliveredAssignFixture, *partialGrantAgentMail) {
		t.Helper()
		// Observation 2 is the dispatch-time recheck: refusing it shows the new
		// generation got through claim and reservation to the dispatch stage.
		f := newUndeliveredAssignFixture(t, func(call int32) bool { return call == 2 })
		getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, id string) (*bv.BeadAssignmentDetails, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			details := &bv.BeadAssignmentDetails{
				ID: id, Title: "Tighten the gateway limiter", IssueType: "task", Status: "open",
				Description: "Edit `internal/gateway/limit.go`.",
			}
			if owner := f.owners[id]; owner != "" {
				details.Status, details.Assignee = "in_progress", owner
			}
			return details, nil
		}
		am := newPartialGrantAgentMail(t)
		t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
		now := time.Now().UTC()
		expires, completedAt := now.Add(30*time.Minute), now.Add(-time.Hour)
		am.active[701] = agentmail.FileReservation{
			ID: 701, ProjectID: 1, PathPattern: "internal/gateway/limit.go", AgentName: "BlueLake", Exclusive: true,
			Reason: "bead assignment: " + beadID, CreatedTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)},
			ExpiresTS: agentmail.FlexTime{Time: expires},
		}
		store, err := assignment.LoadStoreStrict(f.session)
		if err != nil {
			t.Fatal(err)
		}
		var detectedAt *time.Time
		if pendingEvent != "" {
			detectedAt = &completedAt
		}
		store.Assignments[beadID] = &assignment.Assignment{
			CompletionDetectedAt: detectedAt,
			BeadID:               beadID, BeadTitle: "Tighten the gateway limiter", Pane: f.pane.Index, OccupancyKey: f.pane.ID, DispatchTarget: f.pane.ID,
			AgentType: "codex", AgentName: "BlueLake", Status: assignment.StatusCompleted, AssignedAt: now.Add(-2 * time.Hour),
			CompletedAt: &completedAt, IdempotencyKey: "previous-generation", ClaimActor: "BlueLake/ntm-previous",
			DispatchState: assignment.DispatchSent, DispatchReceiptID: "previous-receipt", PendingCompletionEventID: pendingEvent,
			ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
			ReservationAgent: "BlueLake", ReservationTarget: f.pane.ID, ReservationRequested: []string{"internal/gateway/limit.go"},
			ReservedPaths: []string{"internal/gateway/limit.go"}, ReservationIDs: []int{701}, ReservationExpiresAt: &expires,
		}
		if err := store.Save(); err != nil {
			t.Fatal(err)
		}
		return f, am
	}

	t.Run("leftover leases released before the next generation", func(t *testing.T) {
		f, am := seed(t, "")
		out, err := f.execute(t, beadID, true)
		if err == nil || len(out.Errors) == 0 {
			t.Fatalf("err=%v errors=%v, want the fixture's refused dispatch", err, out.Errors)
		}
		if strings.Contains(out.Errors[0], "before starting a new generation") || !strings.Contains(out.Errors[0], "pane became busy") {
			t.Fatalf("next generation did not reach dispatch: %v", out.Errors)
		}
		am.mu.Lock()
		defer am.mu.Unlock()
		if _, held := am.active[701]; held || len(am.releasedIDs) == 0 || am.releasedIDs[0] != 701 {
			t.Fatalf("leftover lease 701 not released first: active=%v released=%v", am.active, am.releasedIDs)
		}
	})

	t.Run("unacknowledged completion event keeps its barrier", func(t *testing.T) {
		f, am := seed(t, "completion-event-1")
		out, err := f.execute(t, beadID, true)
		if err == nil || len(out.Errors) == 0 || !strings.Contains(out.Errors[0], "completion-event-1") {
			t.Fatalf("err=%v errors=%v, want the pending completion event named", err, out.Errors)
		}
		store, loadErr := assignment.LoadStoreStrict(f.session)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if row := store.Get(beadID); row == nil || row.IdempotencyKey != "previous-generation" || len(row.ReservationIDs) != 1 {
			t.Fatalf("previous generation changed before its event was acknowledged: %+v", row)
		}
		am.mu.Lock()
		defer am.mu.Unlock()
		if len(am.releasedIDs) != 0 {
			t.Fatalf("released leases of an unacknowledged generation: %v", am.releasedIDs)
		}
	})
}

// TestAssignWatchSkipsParentWithOpenChildren covers ntm#414 for `ntm assign`
// and `assign --watch`: plan-time triage lists a parent task and its child as
// ready, so the planner may pick the parent. The live read must refuse it
// before any claim, and the watch must then offer the pane to the child.
func TestAssignWatchSkipsParentWithOpenChildren(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	const parent, child = "ntm-414", "ntm-414.1"
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		details := &bv.BeadAssignmentDetails{ID: beadID, Title: "Track B", IssueType: "task", Status: "open"}
		if beadID == parent {
			details.OpenChildren = []string{child}
		} else {
			details.Title = "Track B slice 1"
		}
		return details, nil
	}
	previousRecommendations, previousCycles := getActionableRecommendationsForAssign, checkAssignCycles
	t.Cleanup(func() {
		getActionableRecommendationsForAssign, checkAssignCycles = previousRecommendations, previousCycles
	})
	getActionableRecommendationsForAssign = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{
			{ID: parent, Title: "Track B", Type: "task", Status: "open", Priority: 0, Score: 0.9},
			{ID: child, Title: "Track B slice 1", Type: "task", Status: "open", Priority: 2, Score: 0.3},
		}, nil
	}
	checkAssignCycles = func(context.Context, string, bool) ([][]string, error) { return nil, nil }
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, Template: "impl", Quiet: true, Auto: true,
		Timeout: 10 * time.Second, NoCASS: true, policyProject: f.projectDir,
		beadDeferrals: newAssignBeadDeferrals(),
	}
	plan := func(scan string) *AssignOutputEnhanced {
		t.Helper()
		out, err := getAssignOutputEnhanced(t.Context(), opts)
		if err != nil || len(out.Assignments) != 1 {
			t.Fatalf("%s scan: plan=%+v err=%v, want one assignment", scan, out, err)
		}
		return out
	}

	first := plan("first")
	if first.Assignments[0].BeadID != parent {
		t.Fatalf("first scan planned %s, want the top-ranked parent", first.Assignments[0].BeadID)
	}
	if err := executeAssignmentsEnhanced(t.Context(), f.session, first, opts); err == nil ||
		len(first.Errors) == 0 || !strings.Contains(first.Errors[0], "parent_with_open_children") {
		t.Fatalf("err=%v errors=%v, want the parent refused by live validation", err, first.Errors)
	}
	f.mu.Lock()
	claimed := append([]string(nil), f.claimed...)
	f.mu.Unlock()
	if len(claimed) != 0 {
		t.Fatalf("parent with open children was claimed: %v", claimed)
	}

	if second := plan("second"); second.Assignments[0].BeadID != child {
		t.Fatalf("second scan planned %s, want the child %s", second.Assignments[0].BeadID, child)
	}
}

// TestAssignWatchSetsAsideBeadWithoutReservablePaths covers ntm#408: with
// reservations on, a top-ranked bead whose title and description name no file
// is refused at execution. The watch must then plan the idle pane for the next
// ready bead instead of offering it the same refused bead on every scan.
func TestAssignWatchSetsAsideBeadWithoutReservablePaths(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	am := newPartialGrantAgentMail(t)
	t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
	const pathless, listed = "ntm-408-pathless", "ntm-408-listed"
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		details := &bv.BeadAssignmentDetails{ID: beadID, IssueType: "task", Status: "open"}
		if beadID == pathless {
			details.Title, details.Description = "Decide the retry policy", "Pick a retry policy for the gateway and write it down."
		} else {
			details.Title, details.Description = "Fix the limiter", "Edit `internal/gateway/limit.go`."
		}
		return details, nil
	}
	previousRecommendations, previousCycles := getActionableRecommendationsForAssign, checkAssignCycles
	t.Cleanup(func() {
		getActionableRecommendationsForAssign, checkAssignCycles = previousRecommendations, previousCycles
	})
	getActionableRecommendationsForAssign = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{
			{ID: pathless, Title: "Decide the retry policy", Type: "task", Status: "open", Priority: 0, Score: 0.9},
			{ID: listed, Title: "Fix the limiter", Type: "task", Status: "open", Priority: 2, Score: 0.3},
		}, nil
	}
	checkAssignCycles = func(context.Context, string, bool) ([][]string, error) { return nil, nil }

	// The watch keeps one AssignCommandOptions, and so one deferral set, for
	// all of its scans.
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, Template: "impl", Quiet: true, Auto: true,
		Timeout: 10 * time.Second, ReserveFiles: true, NoCASS: true, policyProject: f.projectDir,
		beadDeferrals: newAssignBeadDeferrals(),
	}
	plan := func(scan string) *AssignOutputEnhanced {
		t.Helper()
		out, err := getAssignOutputEnhanced(t.Context(), opts)
		if err != nil {
			t.Fatalf("%s scan: plan: %v", scan, err)
		}
		if len(out.Assignments) != 1 || out.Assignments[0].PaneID != f.pane.ID {
			t.Fatalf("%s scan: assignments = %+v, want one bead on pane %s", scan, out.Assignments, f.pane.ID)
		}
		return out
	}

	first := plan("first")
	if first.Assignments[0].BeadID != pathless {
		t.Fatalf("first scan planned %s, want the top-ranked %s", first.Assignments[0].BeadID, pathless)
	}
	if err := executeAssignmentsEnhanced(t.Context(), f.session, first, opts); err == nil ||
		len(first.Errors) == 0 || !strings.Contains(first.Errors[0], "no file paths to reserve") {
		t.Fatalf("err=%v errors=%v, want the pathless bead refused", err, first.Errors)
	}

	second := plan("second")
	if second.Assignments[0].BeadID != listed {
		t.Fatalf("second scan planned %s again; want the idle pane offered to %s", second.Assignments[0].BeadID, listed)
	}
	setAside := false
	for _, skipped := range second.Skipped {
		if skipped.BeadID == pathless && skipped.Reason == SkipReasonNoReservablePaths {
			setAside = true
		}
	}
	if !setAside {
		t.Fatalf("second scan skipped = %+v, want %s reported as %s", second.Skipped, pathless, SkipReasonNoReservablePaths)
	}

	// After the back-off the bead is considered again, so a description fixed
	// in the meantime is picked up.
	opts.beadDeferrals.deferBead(pathless, SkipReasonNoReservablePaths, time.Now(), -time.Second)
	if third := plan("post-deferral"); third.Assignments[0].BeadID != pathless {
		t.Fatalf("post-deferral scan planned %s, want %s considered again", third.Assignments[0].BeadID, pathless)
	}
}
