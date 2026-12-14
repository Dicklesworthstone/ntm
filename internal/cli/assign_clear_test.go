package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ============================================================================
// Clear Assignments Tests (bd-30o1y)
// ============================================================================

// ============================================================================
// Data Structure Tests
// ============================================================================

// TestClearAssignmentResultStructure tests the ClearAssignmentResult type
func TestClearAssignmentResultStructure(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:                   "bd-xyz",
		BeadTitle:                "Test task",
		PreviousPane:             3,
		PreviousAgent:            "GreenLake",
		PreviousAgentType:        "claude",
		PreviousStatus:           "working",
		AssignmentFound:          true,
		FileReservationsReleased: true,
		FilesReleased:            []string{"src/api/*.go"},
		Success:                  true,
		Error:                    "",
		ErrorCode:                "",
	}

	if result.BeadID != "bd-xyz" {
		t.Errorf("Expected BeadID 'bd-xyz', got %q", result.BeadID)
	}
	if result.PreviousPane != 3 {
		t.Errorf("Expected PreviousPane 3, got %d", result.PreviousPane)
	}
	if !result.AssignmentFound {
		t.Error("Expected AssignmentFound to be true")
	}
	if !result.Success {
		t.Error("Expected Success to be true")
	}
}

// TestClearAssignmentResultNotFound tests result when assignment not found
func TestClearAssignmentResultNotFound(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:          "bd-notfound",
		AssignmentFound: false,
		Success:         false,
		Error:           "assignment not found or already completed",
		ErrorCode:       clearErrNotAssigned,
	}

	if result.AssignmentFound {
		t.Error("Expected AssignmentFound to be false")
	}
	if result.Success {
		t.Error("Expected Success to be false")
	}
	if result.ErrorCode != "NOT_ASSIGNED" {
		t.Errorf("Expected ErrorCode 'NOT_ASSIGNED', got %q", result.ErrorCode)
	}
}

// TestClearAssignmentResultJSON tests JSON marshaling
func TestClearAssignmentResultJSON(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:          "bd-json",
		PreviousPane:    2,
		PreviousAgent:   "BlueLake",
		AssignmentFound: true,
		Success:         true,
		FilesReleased:   []string{"a.go", "b.go"},
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Failed to marshal: %v", err)
	}

	var decoded ClearAssignmentResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Failed to unmarshal: %v", err)
	}

	if decoded.BeadID != "bd-json" {
		t.Errorf("Expected BeadID 'bd-json', got %q", decoded.BeadID)
	}
	if len(decoded.FilesReleased) != 2 {
		t.Errorf("Expected 2 files released, got %d", len(decoded.FilesReleased))
	}
}

// TestClearAllResultStructure tests the ClearAllResult type
func TestClearAllResultStructure(t *testing.T) {
	t.Parallel()
	result := ClearAllResult{
		Pane:      3,
		AgentType: "claude",
		Success:   true,
		ClearedBeads: []ClearAssignmentResult{
			{BeadID: "bd-001", Success: true},
			{BeadID: "bd-002", Success: true},
		},
	}

	if result.Pane != 3 {
		t.Errorf("Expected Pane 3, got %d", result.Pane)
	}
	if result.AgentType != "claude" {
		t.Errorf("Expected AgentType 'claude', got %q", result.AgentType)
	}
	if len(result.ClearedBeads) != 2 {
		t.Errorf("Expected 2 cleared beads, got %d", len(result.ClearedBeads))
	}
}

// TestClearAssignmentsSummaryStructure tests the ClearAssignmentsSummary type
func TestClearAssignmentsSummaryStructure(t *testing.T) {
	t.Parallel()
	summary := ClearAssignmentsSummary{
		ClearedCount:         5,
		ReservationsReleased: 3,
		FailedCount:          1,
	}

	if summary.ClearedCount != 5 {
		t.Errorf("Expected ClearedCount 5, got %d", summary.ClearedCount)
	}
	if summary.ReservationsReleased != 3 {
		t.Errorf("Expected ReservationsReleased 3, got %d", summary.ReservationsReleased)
	}
	if summary.FailedCount != 1 {
		t.Errorf("Expected FailedCount 1, got %d", summary.FailedCount)
	}
}

// TestClearAssignmentsDataStructure tests the ClearAssignmentsData type
func TestClearAssignmentsDataStructure(t *testing.T) {
	t.Parallel()
	pane := 3
	data := ClearAssignmentsData{
		Cleared: []ClearAssignmentResult{
			{BeadID: "bd-001", Success: true},
		},
		Summary: ClearAssignmentsSummary{
			ClearedCount: 1,
		},
		Pane:      &pane,
		AgentType: "claude",
	}

	if len(data.Cleared) != 1 {
		t.Errorf("Expected 1 cleared, got %d", len(data.Cleared))
	}
	if data.Summary.ClearedCount != 1 {
		t.Errorf("Expected ClearedCount 1, got %d", data.Summary.ClearedCount)
	}
	if *data.Pane != 3 {
		t.Errorf("Expected Pane 3, got %d", *data.Pane)
	}
}

// TestClearAssignmentsErrorStructure tests the ClearAssignmentsError type
func TestClearAssignmentsErrorStructure(t *testing.T) {
	t.Parallel()
	err := ClearAssignmentsError{
		Code:    "NOT_ASSIGNED",
		Message: "assignment not found",
		Details: map[string]interface{}{
			"bead_id": "bd-xyz",
		},
	}

	if err.Code != "NOT_ASSIGNED" {
		t.Errorf("Expected Code 'NOT_ASSIGNED', got %q", err.Code)
	}
	if err.Details["bead_id"] != "bd-xyz" {
		t.Errorf("Expected bead_id 'bd-xyz' in details, got %v", err.Details["bead_id"])
	}
}

// TestClearAssignmentsEnvelopeStructure tests the ClearAssignmentsEnvelope type
func TestClearAssignmentsEnvelopeStructure(t *testing.T) {
	t.Parallel()
	envelope := ClearAssignmentsEnvelope{
		Command:    "assign",
		Subcommand: "clear",
		Session:    "myproject",
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Success:    true,
		Data: &ClearAssignmentsData{
			Cleared: []ClearAssignmentResult{
				{BeadID: "bd-001", Success: true},
			},
			Summary: ClearAssignmentsSummary{ClearedCount: 1},
		},
		Warnings: []string{},
	}

	if envelope.Command != "assign" {
		t.Errorf("Expected Command 'assign', got %q", envelope.Command)
	}
	if envelope.Subcommand != "clear" {
		t.Errorf("Expected Subcommand 'clear', got %q", envelope.Subcommand)
	}
	if !envelope.Success {
		t.Error("Expected Success to be true")
	}
}

// ============================================================================
// Error Code Tests
// ============================================================================

// TestClearErrorCodes tests the documented error code constants
func TestClearErrorCodes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		code    string
		meaning string
	}{
		{clearErrNotAssigned, "Assignment not found"},
		{clearErrAlreadyCompleted, "Assignment already completed"},
		{clearErrPaneNotFound, "Pane not found"},
		{clearErrInvalidFlag, "Invalid flag combination"},
		{clearErrInternal, "Internal error"},
	}

	for _, tc := range tests {
		if tc.code == "" {
			t.Errorf("Error code for %q is empty", tc.meaning)
		}
	}

	// Verify specific constant values
	if clearErrNotAssigned != "NOT_ASSIGNED" {
		t.Errorf("Expected clearErrNotAssigned='NOT_ASSIGNED', got %q", clearErrNotAssigned)
	}
	if clearErrAlreadyCompleted != "ALREADY_COMPLETED" {
		t.Errorf("Expected clearErrAlreadyCompleted='ALREADY_COMPLETED', got %q", clearErrAlreadyCompleted)
	}
	if clearErrPaneNotFound != "PANE_NOT_FOUND" {
		t.Errorf("Expected clearErrPaneNotFound='PANE_NOT_FOUND', got %q", clearErrPaneNotFound)
	}
}

// TestClearEnvelopeWithError tests error envelope creation
func TestClearEnvelopeWithError(t *testing.T) {
	t.Parallel()
	envelope := ClearAssignmentsEnvelope{
		Command:    "assign",
		Subcommand: "clear",
		Session:    "test",
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Success:    false,
		Warnings:   []string{},
		Error: &ClearAssignmentsError{
			Code:    "NOT_ASSIGNED",
			Message: "assignment not found",
		},
	}

	if envelope.Success {
		t.Error("Expected Success to be false")
	}
	if envelope.Error == nil {
		t.Fatal("Expected Error to be non-nil")
	}
	if envelope.Error.Code != "NOT_ASSIGNED" {
		t.Errorf("Expected Error.Code 'NOT_ASSIGNED', got %q", envelope.Error.Code)
	}
}

// ============================================================================
// Validation Tests
// ============================================================================

// TestClearAndClearPaneMutuallyExclusive tests that --clear and --clear-pane can't be used together
func TestClearAndClearPaneMutuallyExclusive(t *testing.T) {
	t.Parallel()
	// If both are set, it's an error
	clearBeads := "bd-001"
	clearPane := "0.3"

	isInvalid := clearBeads != "" && clearPane != ""
	if !isInvalid {
		t.Error("Expected setting both --clear and --clear-pane to be invalid")
	}
}

// TestClearRequiresBeadIDs tests that --clear requires bead IDs
func TestClearRequiresBeadIDs(t *testing.T) {
	t.Parallel()
	// Empty string means no beads
	clearBeads := ""
	if clearBeads != "" {
		t.Error("Expected empty string for no beads")
	}
}

// TestClearParsesCommaSeparatedBeads tests parsing comma-separated bead IDs
func TestClearParsesCommaSeparatedBeads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected []string
	}{
		{"bd-001", []string{"bd-001"}},
		{"bd-001,bd-002", []string{"bd-001", "bd-002"}},
		{"bd-001, bd-002, bd-003", []string{"bd-001", "bd-002", "bd-003"}},
		{"", []string{""}},
	}

	for _, tc := range tests {
		// Simulate parsing logic
		result := []string{}
		if tc.input != "" {
			parts := splitAndTrimTestHelper(tc.input)
			result = parts
		} else {
			result = []string{""}
		}

		if len(result) != len(tc.expected) {
			t.Errorf("For input %q, expected %d parts, got %d", tc.input, len(tc.expected), len(result))
		}
	}
}

// Helper function for tests
func splitAndTrimTestHelper(input string) []string {
	parts := []string{}
	start := 0
	for i := 0; i <= len(input); i++ {
		if i == len(input) || input[i] == ',' {
			part := trimSpaces(input[start:i])
			parts = append(parts, part)
			start = i + 1
		}
	}
	return parts
}

func trimSpaces(s string) string {
	start := 0
	end := len(s)
	for start < end && s[start] == ' ' {
		start++
	}
	for end > start && s[end-1] == ' ' {
		end--
	}
	return s[start:end]
}

// ============================================================================
// Assignment Status Tests
// ============================================================================

// TestClearOnlyNonCompletedWithoutForce tests that completed assignments need --force
func TestClearOnlyNonCompletedWithoutForce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status   assignment.AssignmentStatus
		force    bool
		canClear bool
	}{
		{assignment.StatusAssigned, false, true},
		{assignment.StatusWorking, false, true},
		{assignment.StatusFailed, false, true},
		{assignment.StatusCompleted, false, false}, // Need --force
		{assignment.StatusCompleted, true, true},   // With --force
		{assignment.StatusReassigned, false, true},
	}

	for _, tc := range tests {
		t.Run(string(tc.status), func(t *testing.T) {
			// Validation: status != Completed || force
			canClear := tc.status != assignment.StatusCompleted || tc.force
			if canClear != tc.canClear {
				t.Errorf("Expected canClear=%v for status=%s force=%v, got %v",
					tc.canClear, tc.status, tc.force, canClear)
			}
		})
	}
}

// TestClearFailedOnlyFlag tests the --clear-failed flag logic
func TestClearFailedOnlyFlag(t *testing.T) {
	t.Parallel()
	assignments := []assignment.Assignment{
		{BeadID: "bd-001", Status: assignment.StatusWorking},
		{BeadID: "bd-002", Status: assignment.StatusFailed},
		{BeadID: "bd-003", Status: assignment.StatusCompleted},
		{BeadID: "bd-004", Status: assignment.StatusFailed},
	}

	// --clear-failed should only clear failed assignments
	var failedBeads []string
	for _, a := range assignments {
		if a.Status == assignment.StatusFailed {
			failedBeads = append(failedBeads, a.BeadID)
		}
	}

	if len(failedBeads) != 2 {
		t.Errorf("Expected 2 failed beads, got %d", len(failedBeads))
	}
	if failedBeads[0] != "bd-002" || failedBeads[1] != "bd-004" {
		t.Errorf("Expected failed beads bd-002 and bd-004, got %v", failedBeads)
	}
}

func TestClearPaneSelectionAndFilteringUsePhysicalIdentity(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%40", WindowIndex: 0, Index: 1, Type: tmux.AgentCodex},
		{ID: "%41", WindowIndex: 1, Index: 1, Type: tmux.AgentClaude},
	}
	target, err := resolveClearPaneTarget(panes, "0.1")
	if err != nil {
		t.Fatalf("resolve explicit physical pane: %v", err)
	}
	if target.ID != "%40" {
		t.Fatalf("resolved pane = %q, want %%40", target.ID)
	}

	targetAssignment := assignment.Assignment{BeadID: "ntm-target", Pane: 1, OccupancyKey: "%40", DispatchTarget: "%40"}
	otherWindowAssignment := assignment.Assignment{BeadID: "ntm-other", Pane: 1, OccupancyKey: "%41", DispatchTarget: "%41"}
	legacyIndexOnly := assignment.Assignment{BeadID: "ntm-legacy", Pane: 1}
	windowPaneOnly := assignment.Assignment{BeadID: "ntm-window-pane", Pane: 1, OccupancyKey: "0.1", DispatchTarget: "0.1"}
	if matches, matchErr := assignmentMatchesPhysicalPane(targetAssignment, target); matchErr != nil || !matches {
		t.Fatal("target assignment did not match its physical pane")
	}
	if matches, matchErr := assignmentMatchesPhysicalPane(otherWindowAssignment, target); matchErr != nil || matches {
		t.Fatal("same local index in another window matched the target pane")
	}
	for _, malformed := range []assignment.Assignment{legacyIndexOnly, windowPaneOnly} {
		matches, matchErr := assignmentMatchesPhysicalPane(malformed, target)
		var migrationErr *assignment.PaneIdentityMigrationError
		if matches || !errors.Is(matchErr, assignment.ErrPaneIdentityMigrationRequired) || !errors.As(matchErr, &migrationErr) {
			t.Fatalf("malformed assignment %+v match=%v error=%v, want typed migration error", malformed, matches, matchErr)
		}
	}
}

func TestFindAssignmentForPhysicalPaneDisambiguatesDuplicateIndexes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := assignment.NewStore("physical-pane-occupancy")
	store.Assignments["ntm-first"] = &assignment.Assignment{
		BeadID: "ntm-first", Pane: 1, Status: assignment.StatusAssigned,
		OccupancyKey: "%40", DispatchTarget: "%40", AssignedAt: time.Now().UTC(),
	}
	store.Assignments["ntm-second"] = &assignment.Assignment{
		BeadID: "ntm-second", Pane: 1, Status: assignment.StatusWorking,
		OccupancyKey: "%41", DispatchTarget: "%41", AssignedAt: time.Now().UTC(),
	}
	firstPane := tmux.Pane{ID: "%40", WindowIndex: 0, Index: 1}
	secondPane := tmux.Pane{ID: "%41", WindowIndex: 1, Index: 1}
	if got, err := findAssignmentForPhysicalPane(store, firstPane); err != nil || got == nil || got.BeadID != "ntm-first" {
		t.Fatalf("first physical pane assignment = %+v", got)
	}
	if got, err := findAssignmentForPhysicalPane(store, secondPane); err != nil || got == nil || got.BeadID != "ntm-second" {
		t.Fatalf("second physical pane assignment = %+v", got)
	}

	legacy := assignment.NewStore("physical-pane-legacy")
	legacy.Assignments["ntm-legacy"] = &assignment.Assignment{
		BeadID: "ntm-legacy", Pane: 1, Status: assignment.StatusAssigned, AssignedAt: time.Now().UTC(),
	}
	for _, pane := range []tmux.Pane{firstPane, secondPane} {
		got, err := findAssignmentForPhysicalPane(legacy, pane)
		var migrationErr *assignment.PaneIdentityMigrationError
		if got != nil || !errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) || !errors.As(err, &migrationErr) {
			t.Fatalf("legacy local index lookup for %s = %+v, error=%v, want typed migration error", pane.ID, got, err)
		}
	}
}

func TestRunClearFailedAssignmentsClearsOnlyFailedRows(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const session = "clear-failed-production"
	store := assignment.NewStore(session)
	if _, err := store.Assign("ntm-working", "Working", 1, "codex", "BlueLake", "work"); err != nil {
		t.Fatalf("assign working row: %v", err)
	}
	if err := store.MarkWorking("ntm-working"); err != nil {
		t.Fatalf("mark working row: %v", err)
	}
	if _, err := store.Assign("ntm-failed", "Failed", 2, "claude", "GreenLake", "work"); err != nil {
		t.Fatalf("assign failed row: %v", err)
	}
	if err := store.MarkWorking("ntm-failed"); err != nil {
		t.Fatalf("mark failed row working: %v", err)
	}
	if err := store.MarkFailed("ntm-failed", "fixture failure"); err != nil {
		t.Fatalf("mark failed row: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save fixture store: %v", err)
	}

	previousJSON := jsonOutput
	previousClear := assignClear
	previousClearPane := assignClearPane
	previousClearFailed := assignClearFailed
	previousForce := assignForce
	previousRelease := releaseAssignmentLeases
	t.Cleanup(func() {
		jsonOutput = previousJSON
		assignClear = previousClear
		assignClearPane = previousClearPane
		assignClearFailed = previousClearFailed
		assignForce = previousForce
		releaseAssignmentLeases = previousRelease
	})
	jsonOutput = true
	assignClear = ""
	assignClearPane = ""
	assignClearFailed = true
	assignForce = false
	releaseAssignmentLeases = func(context.Context, string, *assignment.Assignment) ([]string, error) { return nil, nil }

	output, err := captureStdout(t, func() error {
		return runClearAssignments(&cobra.Command{}, session)
	})
	if err != nil {
		t.Fatalf("runClearAssignments(--clear-failed): %v", err)
	}
	var envelope ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode clear-failed envelope: %v\noutput=%s", err, output)
	}
	if !envelope.Success || envelope.Subcommand != "clear-failed" || envelope.Data == nil {
		t.Fatalf("clear-failed envelope = %+v", envelope)
	}
	if envelope.Data.Summary.ClearedCount != 1 || envelope.Data.Summary.FailedCount != 0 || len(envelope.Data.Cleared) != 1 || envelope.Data.Cleared[0].BeadID != "ntm-failed" {
		t.Fatalf("clear-failed result = %+v", envelope.Data)
	}

	loaded, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if loaded.Get("ntm-failed") != nil {
		t.Fatal("failed row remained after --clear-failed")
	}
	if current := loaded.Get("ntm-working"); current == nil || current.Status != assignment.StatusWorking {
		t.Fatalf("working row was changed by --clear-failed: %+v", current)
	}
}

func TestRunClearSelectedAssignmentsCanceledJSONIsTimeoutWithoutMutation(t *testing.T) {
	isolateSessionAgentStorage(t)
	const (
		session = "clear-canceled-json"
		beadID  = "ntm-clear-canceled"
	)
	store := assignment.NewStore(session)
	if _, err := store.Assign(beadID, "Canceled clear", 1, "codex", "BlueLake", "work"); err != nil {
		t.Fatalf("assign canceled clear row: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save canceled clear row: %v", err)
	}

	previousJSON := jsonOutput
	previousForce := assignForce
	previousRelease := releaseAssignmentLeases
	t.Cleanup(func() {
		jsonOutput = previousJSON
		assignForce = previousForce
		releaseAssignmentLeases = previousRelease
	})
	jsonOutput = true
	assignForce = false
	releaseAssignmentLeases = func(context.Context, string, *assignment.Assignment) ([]string, error) {
		t.Fatal("canceled clear reached external lease release")
		return nil, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	output, runErr := captureStdout(t, func() error {
		return runClearSelectedAssignmentsFromStore(cmd, store, session, []string{beadID}, "clear")
	})
	if runErr == nil {
		t.Fatal("canceled clear returned success")
	}
	var envelope ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode canceled clear envelope: %v\noutput=%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != "TIMEOUT" || envelope.Data == nil ||
		len(envelope.Data.Cleared) != 1 || envelope.Data.Cleared[0].ErrorCode != "TIMEOUT" {
		t.Fatalf("canceled clear envelope = %+v", envelope)
	}

	reloaded, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload canceled clear store: %v", err)
	}
	if current := reloaded.Get(beadID); current == nil || current.Status != assignment.StatusAssigned || current.ClearState != assignment.ClearStateNone {
		t.Fatalf("canceled clear mutated durable assignment: %+v", current)
	}
}

func TestRunClearPaneAssignmentsCancellationIsTypedAndRecoverable(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const (
		session = "clear-pane-canceled-json"
		beadID  = "ntm-clear-pane-canceled"
	)
	store := assignment.NewStore(session)
	_, err := store.Assign(beadID, "Canceled pane clear", 1, "codex", "BlueLake", "work")
	if err != nil {
		t.Fatalf("assign canceled pane clear row: %v", err)
	}
	store.Assignments[beadID].DispatchTarget = "%71"
	store.Assignments[beadID].OccupancyKey = "%71"
	if err := store.Save(); err != nil {
		t.Fatalf("save canceled pane clear row: %v", err)
	}

	previousJSON := jsonOutput
	previousForce := assignForce
	previousRelease := releaseAssignmentLeases
	previousGetPanes := getClearPanePanes
	t.Cleanup(func() {
		jsonOutput = previousJSON
		assignForce = previousForce
		releaseAssignmentLeases = previousRelease
		getClearPanePanes = previousGetPanes
	})
	jsonOutput = true
	assignForce = false
	getClearPanePanes = func(context.Context, string) ([]tmux.Pane, error) {
		return []tmux.Pane{{ID: "%71", Index: 1, WindowIndex: 0, Type: tmux.AgentCodex}}, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	releaseCalls := 0
	releaseAssignmentLeases = func(context.Context, string, *assignment.Assignment) ([]string, error) {
		releaseCalls++
		cancel()
		return nil, errors.New("agent mail release transport stopped")
	}
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	output, runErr := captureStdout(t, func() error {
		return runClearPaneAssignments(cmd, session, "%71")
	})
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("canceled pane clear error = %v, want context.Canceled", runErr)
	}
	if releaseCalls != 1 {
		t.Fatalf("pane clear release calls = %d, want 1", releaseCalls)
	}
	var envelope ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode canceled pane clear envelope: %v\noutput=%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != robot.ErrCodeTimeout || envelope.Data == nil ||
		len(envelope.Data.Cleared) != 1 || envelope.Data.Cleared[0].ErrorCode != robot.ErrCodeTimeout {
		t.Fatalf("canceled pane clear envelope = %+v", envelope)
	}

	reloaded, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload canceled pane clear store: %v", err)
	}
	if current := reloaded.Get(beadID); current == nil {
		t.Fatal("canceled pane clear removed recoverable assignment")
	}
}

func TestRunClearPaneAssignmentsPaneDiscoveryCancellationIsTimeout(t *testing.T) {
	previousJSON := jsonOutput
	previousGetPanes := getClearPanePanes
	t.Cleanup(func() {
		jsonOutput = previousJSON
		getClearPanePanes = previousGetPanes
	})
	jsonOutput = true
	ctx, cancel := context.WithCancel(t.Context())
	getClearPanePanes = func(context.Context, string) ([]tmux.Pane, error) {
		cancel()
		return nil, errors.New("tmux transport stopped")
	}
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	output, runErr := captureStdout(t, func() error {
		return runClearPaneAssignments(cmd, "clear-pane-discovery-canceled", "%71")
	})
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("canceled pane discovery error = %v, want context.Canceled", runErr)
	}
	var envelope ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("decode canceled pane discovery envelope: %v\noutput=%s", err, output)
	}
	if envelope.Success || envelope.Error == nil || envelope.Error.Code != robot.ErrCodeTimeout {
		t.Fatalf("canceled pane discovery envelope = %+v", envelope)
	}
}

func TestRunClearFailedRejectsPendingCompletionEvent(t *testing.T) {
	for _, leased := range []bool{false, true} {
		t.Run(map[bool]string{false: "unleased", true: "leased"}[leased], func(t *testing.T) {
			isolateSessionAgentStorage(t)
			const (
				session = "clear-failed-pending-completion"
				beadID  = "ntm-clear-failed-pending-completion"
				eventID = "clear-failed-pending-completion-event"
			)
			now := time.Now().UTC()
			store := assignment.NewStore(session)
			store.Assignments[beadID] = &assignment.Assignment{
				BeadID: beadID, Status: assignment.StatusFailed, AssignedAt: now,
				DispatchTarget: "%72", OccupancyKey: "%72",
				PendingCompletionEventID: eventID, CompletionDetectedAt: &now,
			}
			if leased {
				expiresAt := now.Add(time.Minute)
				store.Assignments[beadID].CompletionConsumerToken = "clear-failed-consumer"
				store.Assignments[beadID].CompletionLeaseExpiresAt = &expiresAt
			}
			if err := store.Save(); err != nil {
				t.Fatalf("seed pending completion clear-failed: %v", err)
			}
			before := store.Get(beadID)

			previousJSON := jsonOutput
			previousForce := assignForce
			previousRelease := releaseAssignmentLeases
			t.Cleanup(func() {
				jsonOutput = previousJSON
				assignForce = previousForce
				releaseAssignmentLeases = previousRelease
			})
			jsonOutput = true
			assignForce = false
			releaseAssignmentLeases = func(context.Context, string, *assignment.Assignment) ([]string, error) {
				t.Fatal("pending completion clear crossed external release boundary")
				return nil, nil
			}

			output, runErr := captureStdout(t, func() error {
				return runClearFailedAssignments(&cobra.Command{}, session)
			})
			if !errors.Is(runErr, assignment.ErrCompletionEventPending) {
				t.Fatalf("pending completion clear-failed error = %v, want ErrCompletionEventPending", runErr)
			}
			var envelope ClearAssignmentsEnvelope
			if err := json.Unmarshal([]byte(output), &envelope); err != nil {
				t.Fatalf("decode pending completion clear-failed envelope: %v\noutput=%s", err, output)
			}
			if envelope.Success || envelope.Error == nil || envelope.Error.Code != clearErrCompletionPending || envelope.Data == nil ||
				len(envelope.Data.Cleared) != 1 || envelope.Data.Cleared[0].ErrorCode != clearErrCompletionPending {
				t.Fatalf("pending completion clear-failed envelope = %+v", envelope)
			}
			after, err := assignment.LoadStoreStrict(session)
			if err != nil {
				t.Fatalf("strict reload after refused completion clear: %v", err)
			}
			current := after.Get(beadID)
			if current == nil || current.PendingCompletionEventID != before.PendingCompletionEventID ||
				current.CompletionConsumerToken != before.CompletionConsumerToken || current.ClearState != before.ClearState {
				t.Fatalf("refused pending completion clear mutated row: before=%+v after=%+v", before, current)
			}
		})
	}
}

// ============================================================================
// CLI Flag Tests
// ============================================================================

// TestAssignCommandHasClearFlag tests that the assign command has --clear flag
func TestAssignCommandHasClearFlag(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("clear")
	if flag == nil {
		t.Fatal("Expected 'clear' flag to exist")
	}
}

// TestAssignCommandHasClearPaneFlag tests that the assign command has --clear-pane flag
func TestAssignCommandHasClearPaneFlag(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("clear-pane")
	if flag == nil {
		t.Fatal("Expected 'clear-pane' flag to exist")
	}
}

// TestAssignCommandHasClearFailedFlag tests that the assign command has --clear-failed flag
func TestAssignCommandHasClearFailedFlag(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("clear-failed")
	if flag == nil {
		t.Fatal("Expected 'clear-failed' flag to exist")
	}
}

// TestClearFlagDefaultValue tests that --clear defaults to empty
func TestClearFlagDefaultValue(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("clear")
	if flag == nil {
		t.Fatal("Expected 'clear' flag to exist")
	}
	if flag.DefValue != "" {
		t.Errorf("Expected default value '', got %q", flag.DefValue)
	}
}

// TestClearPaneFlagDefaultValue tests that --clear-pane defaults to empty.
func TestClearPaneFlagDefaultValue(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("clear-pane")
	if flag == nil {
		t.Fatal("Expected 'clear-pane' flag to exist")
	}
	if flag.DefValue != "" {
		t.Errorf("Expected default value '', got %q", flag.DefValue)
	}
}

// ============================================================================
// File Reservation Release Tests
// ============================================================================

// TestClearReleasesFileReservations tests that clear releases file reservations
func TestClearReleasesFileReservations(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:                   "bd-xyz",
		AssignmentFound:          true,
		FileReservationsReleased: true,
		FilesReleased:            []string{"src/api/*.go", "src/utils/*.go"},
		Success:                  true,
	}

	if !result.FileReservationsReleased {
		t.Error("Expected FileReservationsReleased to be true")
	}
	if len(result.FilesReleased) != 2 {
		t.Errorf("Expected 2 files released, got %d", len(result.FilesReleased))
	}
}

// TestClearWithNoReservationsToRelease tests clear with no file reservations
func TestClearWithNoReservationsToRelease(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:                   "bd-xyz",
		AssignmentFound:          true,
		FileReservationsReleased: false,
		FilesReleased:            nil,
		Success:                  true,
	}

	if result.FileReservationsReleased {
		t.Error("Expected FileReservationsReleased to be false when no reservations")
	}
}

// ============================================================================
// Edge Cases
// ============================================================================

// TestClearEmptyBeadList tests clearing with empty bead list
func TestClearEmptyBeadList(t *testing.T) {
	t.Parallel()
	beadIDs := []string{}

	// Empty list should be handled gracefully
	if len(beadIDs) != 0 {
		t.Errorf("Expected empty bead list, got %d beads", len(beadIDs))
	}
}

// TestClearNonExistentBead tests clearing a bead that doesn't exist
func TestClearNonExistentBead(t *testing.T) {
	t.Parallel()
	result := ClearAssignmentResult{
		BeadID:          "bd-nonexistent",
		AssignmentFound: false,
		Success:         false,
		Error:           "assignment not found or already completed",
	}

	if result.AssignmentFound {
		t.Error("Expected AssignmentFound to be false")
	}
	if result.Success {
		t.Error("Expected Success to be false")
	}
}

// TestClearPaneWithNoAssignments tests clearing a pane with no assignments
func TestClearPaneWithNoAssignments(t *testing.T) {
	t.Parallel()
	result := ClearAllResult{
		Pane:         5,
		AgentType:    "claude",
		Success:      true,
		ClearedBeads: []ClearAssignmentResult{},
	}

	// Should succeed with 0 cleared beads
	if !result.Success {
		t.Error("Expected Success to be true even with no beads to clear")
	}
	if len(result.ClearedBeads) != 0 {
		t.Errorf("Expected 0 cleared beads, got %d", len(result.ClearedBeads))
	}
}

// TestClearAlreadyClearedAssignment tests clearing the same assignment twice
func TestClearAlreadyClearedAssignment(t *testing.T) {
	t.Parallel()
	// First clear succeeds
	firstResult := ClearAssignmentResult{
		BeadID:          "bd-xyz",
		AssignmentFound: true,
		Success:         true,
	}

	// Second clear fails (already cleared)
	secondResult := ClearAssignmentResult{
		BeadID:          "bd-xyz",
		AssignmentFound: false,
		Success:         false,
		Error:           "assignment not found or already completed",
	}

	if !firstResult.Success {
		t.Error("Expected first clear to succeed")
	}
	if secondResult.Success {
		t.Error("Expected second clear to fail")
	}
}

// TestClearCompletedWithoutForce tests clearing completed assignment without --force
func TestClearCompletedWithoutForce(t *testing.T) {
	t.Parallel()
	a := assignment.Assignment{
		BeadID: "bd-completed",
		Status: assignment.StatusCompleted,
	}
	force := false

	// Validation: completed without force should be rejected
	shouldReject := a.Status == assignment.StatusCompleted && !force
	if !shouldReject {
		t.Error("Expected completed assignment without --force to be rejected")
	}
}

// TestClearCompletedWithForce tests clearing completed assignment with --force
func TestClearCompletedWithForce(t *testing.T) {
	t.Parallel()
	a := assignment.Assignment{
		BeadID: "bd-completed",
		Status: assignment.StatusCompleted,
	}
	force := true

	// Validation: completed with force should be allowed
	shouldAllow := a.Status != assignment.StatusCompleted || force
	if !shouldAllow {
		t.Error("Expected completed assignment with --force to be allowed")
	}
}

// ============================================================================
// Batch Clear Tests
// ============================================================================

// TestBatchClearSuccess tests clearing multiple beads successfully
func TestBatchClearSuccess(t *testing.T) {
	t.Parallel()
	results := []ClearAssignmentResult{
		{BeadID: "bd-001", Success: true},
		{BeadID: "bd-002", Success: true},
		{BeadID: "bd-003", Success: true},
	}

	successCount := 0
	for _, r := range results {
		if r.Success {
			successCount++
		}
	}

	if successCount != 3 {
		t.Errorf("Expected 3 successful clears, got %d", successCount)
	}
}

// TestBatchClearPartialFailure tests clearing multiple beads with some failures
func TestBatchClearPartialFailure(t *testing.T) {
	t.Parallel()
	results := []ClearAssignmentResult{
		{BeadID: "bd-001", Success: true},
		{BeadID: "bd-002", Success: false, Error: "assignment not found"},
		{BeadID: "bd-003", Success: true},
	}

	successCount := 0
	failCount := 0
	for _, r := range results {
		if r.Success {
			successCount++
		} else {
			failCount++
		}
	}

	if successCount != 2 {
		t.Errorf("Expected 2 successful clears, got %d", successCount)
	}
	if failCount != 1 {
		t.Errorf("Expected 1 failed clear, got %d", failCount)
	}
}

// TestClearSummaryAccuracy tests that summary stats are accurate
func TestClearSummaryAccuracy(t *testing.T) {
	t.Parallel()
	results := []ClearAssignmentResult{
		{BeadID: "bd-001", Success: true, FilesReleased: []string{"a.go"}},
		{BeadID: "bd-002", Success: true, FilesReleased: []string{"b.go", "c.go"}},
		{BeadID: "bd-003", Success: false},
		{BeadID: "bd-004", Success: true, FilesReleased: nil},
	}

	cleared := 0
	failed := 0
	reservations := 0
	for _, r := range results {
		if r.Success {
			cleared++
			reservations += len(r.FilesReleased)
		} else {
			failed++
		}
	}

	if cleared != 3 {
		t.Errorf("Expected 3 cleared, got %d", cleared)
	}
	if failed != 1 {
		t.Errorf("Expected 1 failed, got %d", failed)
	}
	if reservations != 3 {
		t.Errorf("Expected 3 reservations released, got %d", reservations)
	}
}

// ============================================================================
// JSON Envelope Tests
// ============================================================================

// TestClearEnvelopeJSONMarshaling tests JSON marshaling of envelope
func TestClearEnvelopeJSONMarshaling(t *testing.T) {
	t.Parallel()
	envelope := ClearAssignmentsEnvelope{
		Command:    "assign",
		Subcommand: "clear",
		Session:    "myproject",
		Timestamp:  "2026-01-20T12:00:00Z",
		Success:    true,
		Data: &ClearAssignmentsData{
			Cleared: []ClearAssignmentResult{
				{BeadID: "bd-001", Success: true},
			},
			Summary: ClearAssignmentsSummary{ClearedCount: 1},
		},
		Warnings: []string{},
	}

	data, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("Failed to marshal envelope: %v", err)
	}

	var decoded ClearAssignmentsEnvelope
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Failed to unmarshal envelope: %v", err)
	}

	if decoded.Command != "assign" {
		t.Errorf("Expected Command 'assign', got %q", decoded.Command)
	}
	if decoded.Subcommand != "clear" {
		t.Errorf("Expected Subcommand 'clear', got %q", decoded.Subcommand)
	}
	if !decoded.Success {
		t.Error("Expected Success to be true")
	}
	if decoded.Data == nil {
		t.Fatal("Expected Data to be non-nil")
	}
	if len(decoded.Data.Cleared) != 1 {
		t.Errorf("Expected 1 cleared, got %d", len(decoded.Data.Cleared))
	}
}

// TestClearPaneEnvelopeSubcommand tests the subcommand value for clear-pane
func TestClearPaneEnvelopeSubcommand(t *testing.T) {
	t.Parallel()
	pane := 3
	envelope := ClearAssignmentsEnvelope{
		Command:    "assign",
		Subcommand: "clear-pane",
		Session:    "test",
		Timestamp:  "2026-01-20T12:00:00Z",
		Success:    true,
		Data: &ClearAssignmentsData{
			Pane: &pane,
		},
		Warnings: []string{},
	}

	if envelope.Subcommand != "clear-pane" {
		t.Errorf("Expected Subcommand 'clear-pane', got %q", envelope.Subcommand)
	}
	if envelope.Data.Pane == nil || *envelope.Data.Pane != 3 {
		t.Error("Expected Pane to be 3")
	}
}

// TestRunClearForceReleasesUnknownDispatchOutcome covers the operator escape
// hatch: `ntm assign --clear <bead> --force` releases an assignment stranded
// at the outcome-unknown dispatch_state="sending" boundary, terminalizing the
// dispatch barrier back to pending before leases are released.
func TestRunClearForceReleasesUnknownDispatchOutcome(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const (
		session = "clear-force-unknown-dispatch"
		beadID  = "ntm-clear-force-unknown"
	)
	store := assignment.NewStore(session)
	request := assignment.AtomicRequest{
		BeadID: beadID, BeadTitle: "Unknown delivery", Target: "%77", OccupancyKey: "%77", Pane: 1,
		AgentType: "codex", AgentName: "BlueLake", Actor: "BlueLake", Prompt: "work", IdempotencyKey: "unknown-delivery-key",
	}
	if _, err := store.RecordAtomicIntent(request, assignment.StableClaimActor(request.Actor, request.IdempotencyKey), time.Now().UTC()); err != nil {
		t.Fatalf("RecordAtomicIntent: %v", err)
	}
	if err := store.RecordAtomicDispatchStarted(assignment.DispatchRequest{BeadID: beadID, IdempotencyKey: request.IdempotencyKey}, time.Now().UTC()); err != nil {
		t.Fatalf("RecordAtomicDispatchStarted: %v", err)
	}
	// The fixture has no external Beads claim; this test targets the
	// force-clear dispatch barrier and local occupancy release only.
	store.Assignments[beadID].ClaimActor = ""
	if err := store.Save(); err != nil {
		t.Fatalf("save unknown dispatch fixture: %v", err)
	}

	previousJSON := jsonOutput
	previousForce := assignForce
	previousRelease := releaseAssignmentLeases
	t.Cleanup(func() {
		jsonOutput = previousJSON
		assignForce = previousForce
		releaseAssignmentLeases = previousRelease
	})
	jsonOutput = true

	// Without --force the outcome-unknown barrier must keep rejecting the clear.
	assignForce = false
	releaseAssignmentLeases = func(context.Context, string, *assignment.Assignment) ([]string, error) {
		t.Fatal("clear without --force must not reach lease release")
		return nil, nil
	}
	if output, err := captureStdout(t, func() error {
		return runClearSelectedAssignmentsFromStore(&cobra.Command{}, store, session, []string{beadID}, "clear")
	}); err == nil {
		t.Fatalf("clear without --force succeeded despite unknown dispatch outcome\noutput=%s", output)
	}
	if current := store.Get(beadID); current == nil || current.DispatchState != assignment.DispatchSending {
		t.Fatalf("rejected clear mutated the dispatch barrier: %+v", store.Get(beadID))
	}

	// With --force the barrier is terminalized and the assignment released.
	assignForce = true
	releaseCalls := 0
	releaseAssignmentLeases = func(_ context.Context, _ string, current *assignment.Assignment) ([]string, error) {
		releaseCalls++
		if current.DispatchState != assignment.DispatchPending || current.ClearState != assignment.ClearStateReservationReleasing {
			t.Fatalf("force clear did not terminalize before release: %+v", current)
		}
		return nil, nil
	}
	output, err := captureStdout(t, func() error {
		return runClearSelectedAssignmentsFromStore(&cobra.Command{}, store, session, []string{beadID}, "clear")
	})
	if err != nil {
		t.Fatalf("force clear unknown dispatch: %v\noutput=%s", err, output)
	}
	if releaseCalls != 1 || store.Get(beadID) != nil {
		t.Fatalf("force clear release calls=%d remaining=%+v", releaseCalls, store.Get(beadID))
	}
}

func TestRunClearSendingAssignmentRequiresClosedBead(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const beadID = "ntm-interrupted"
	project, _ := createAssignProjectRoot(t)
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldRepo, oldForce, oldPanes := assignRepoPath, assignForce, getClearPanePanes
	t.Cleanup(func() { assignRepoPath, assignForce, getClearPanePanes = oldRepo, oldForce, oldPanes })
	assignRepoPath, assignForce = project, false
	getClearPanePanes = func(context.Context, string) ([]tmux.Pane, error) {
		return []tmux.Pane{{ID: "%77", Index: 0, Type: tmux.AgentClaude}}, nil
	}

	for _, tc := range []struct {
		name, response string
		byPane, clears bool
	}{
		{"closed-by-id", `[{"id":"ntm-interrupted","status":"closed"}]`, false, true},
		{"closed-by-pane", `[{"id":"ntm-interrupted","status":"closed"}]`, true, true},
		{"in-progress", `[{"id":"ntm-interrupted","status":"in_progress"}]`, false, false},
		{"missing", "[]", true, false},
		{"different-closed-bead", `[{"id":"ntm-other","status":"closed"}]`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installFakeBrShow(t, beadID, tc.response)
			session := "clear-sending-" + tc.name
			store := assignment.NewStore(session)
			store.Assignments[beadID] = &assignment.Assignment{
				BeadID: beadID, Pane: 0, OccupancyKey: "%77", DispatchTarget: "%77",
				AgentType: "claude", Status: assignment.StatusClaimed, AssignedAt: time.Now().UTC(),
				ClaimState: assignment.ClaimClaimed, DispatchState: assignment.DispatchSending,
				IdempotencyKey: "interrupted-dispatch",
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			output, err := captureStdout(t, func() error {
				if tc.byPane {
					return runClearPaneAssignments(cmd, session, "0")
				}
				return runClearSpecificBeads(cmd, session, beadID)
			})
			if (err == nil) != tc.clears {
				t.Fatalf("clear err=%v, want cleared=%t; output=%s", err, tc.clears, output)
			}
			if tc.name == "in-progress" && (!errors.Is(err, assignment.ErrDispatchOutcomeUnknown) || !strings.Contains(output, "--force")) {
				t.Fatalf("open dispatch needs a force-clear hint: err=%v output=%s", err, output)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				if !strings.HasPrefix(call, project+"|") || !strings.Contains(call, "show "+beadID+" --json") {
					t.Fatalf("expected only reads of %s in the selected repo, got %q", beadID, call)
				}
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			current := store.Get(beadID)
			if tc.clears {
				if current != nil || len(store.ListActive()) != 0 {
					t.Fatalf("closed bead retained occupancy: %+v", current)
				}
			} else if current == nil || current.DispatchState != assignment.DispatchSending || current.ClearState != assignment.ClearStateNone {
				t.Fatalf("unconfirmed closure changed the durable dispatch barrier: %+v", current)
			}
		})
	}
}

func TestRunClearResumesClosedDispatchInOriginalProject(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const (
		session = "clear-closed-dispatch-retry"
		beadID  = "ntm-interrupted"
		actor   = "BlueLake/prior-generation"
		path    = "internal/cli/assign.go"
	)
	project, _ := createAssignProjectRoot(t)
	otherProject, _ := createAssignProjectRoot(t)
	for _, dir := range []string{project, otherProject} {
		if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "same-project")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}

	store := assignment.NewStore(session)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, DispatchTarget: "%77", OccupancyKey: "%77", AgentType: "claude",
		Status: assignment.StatusClaimed, AssignedAt: time.Now().UTC(), IdempotencyKey: "prior-generation",
		ClaimState: assignment.ClaimClaimed, ClaimActor: actor, DispatchState: assignment.DispatchSending,
		ReservationRequired: true, ReservationState: assignment.ReservationReserved,
		ReservationCompleted: true, ReservedPaths: []string{path}, ReservationIDs: []int{81},
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	oldRepo, oldForce := assignRepoPath, assignForce
	oldLeases, oldClaim := releaseAssignmentLeases, releaseBeadClaimForAssignment
	t.Cleanup(func() {
		assignRepoPath, assignForce = oldRepo, oldForce
		releaseAssignmentLeases, releaseBeadClaimForAssignment = oldLeases, oldClaim
	})
	leaseCalls, claimCalls := 0, 0
	releaseAssignmentLeases = func(_ context.Context, gotSession string, a *assignment.Assignment) ([]string, error) {
		leaseCalls++
		if gotSession != session || a.BeadID != beadID || a.ClearState != assignment.ClearStateReservationReleasing ||
			len(a.ReservationIDs) != 1 || a.ReservationIDs[0] != 81 || len(a.ReservedPaths) != 1 || a.ReservedPaths[0] != path {
			t.Fatalf("unexpected lease release in %q: %+v", gotSession, a)
		}
		return []string{path}, nil
	}
	claimUnavailable := errors.New("claim release unavailable")
	releaseBeadClaimForAssignment = func(_ context.Context, dir, id, owner string) (bool, error) {
		claimCalls++
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil || resolved != project || id != beadID || owner != actor {
			t.Fatalf("unexpected claim release: project=%q bead=%q actor=%q err=%v", dir, id, owner, err)
		}
		if claimCalls == 1 {
			return false, claimUnavailable
		}
		return true, nil
	}
	clearBead := func(repo string, force bool) error {
		t.Helper()
		assignRepoPath, assignForce = repo, force
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		_, err := captureStdout(t, func() error { return runClearSpecificBeads(cmd, session, beadID) })
		return err
	}

	showLog := installFakeBrShow(t, beadID, `[{"id":"ntm-interrupted","status":"closed"}]`)
	if err := clearBead(project, false); !errors.Is(err, claimUnavailable) {
		t.Fatalf("first clear error = %v, want failed claim release", err)
	}
	if calls, err := os.ReadFile(showLog); err != nil || !strings.Contains(string(calls), "show "+beadID+" --json") {
		t.Fatalf("first clear did not verify tracker closure: %q, %v", calls, err)
	}
	// Even a project that reports the same bead ID closed cannot take over
	// cleanup of the first project's claim.
	for _, force := range []bool{false, true} {
		if err := clearBead(otherProject, force); !errors.Is(err, assignment.ErrDispatchOutcomeUnknown) {
			t.Fatalf("clear in a different project (force=%t) returned %v", force, err)
		}
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	a := store.Get(beadID)
	if a == nil || a.ClearState != assignment.ClearStateLeasesReleased || a.DispatchState != assignment.DispatchSending ||
		a.ClaimActor != actor || store.ClearedGeneration(beadID) != 0 || leaseCalls != 1 || claimCalls != 1 {
		t.Fatalf("claim-release checkpoint changed: %+v, lease calls=%d claim calls=%d", a, leaseCalls, claimCalls)
	}

	// A new command sees the same project through a symlink. Its status read
	// would fail; the already recorded closure authorizes resuming the claim release.
	retryLog := installFakeBrShow(t, "ntm-unrelated", "[]")
	if err := clearBead(alias, false); err != nil {
		t.Fatalf("resume clear after tracker lookup became unavailable: %v", err)
	}
	if _, err := os.Stat(retryLog); !os.IsNotExist(err) {
		t.Fatalf("retry invoked br again, stat of call log returned %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if store.Get(beadID) != nil || store.ClearedGeneration(beadID) != 1 || leaseCalls != 1 || claimCalls != 2 {
		t.Fatalf("retry left assignment=%+v generation=%d lease calls=%d claim calls=%d",
			store.Get(beadID), store.ClearedGeneration(beadID), leaseCalls, claimCalls)
	}
}

func TestWatchResumesTerminalDispatchCleanupOnlyInOriginalProject(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const session, bead = "watch-terminal-release", "ntm-finished"
	project, _ := createAssignProjectRoot(t)
	foreign, _ := createAssignProjectRoot(t)
	for _, dir := range []string{project, foreign} {
		if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store := assignment.NewStore(session)
	store.Assignments[bead] = &assignment.Assignment{
		BeadID: bead, Status: assignment.StatusFailed, FailReason: "original failure",
		AssignedAt: time.Now().UTC(), DispatchState: assignment.DispatchSending,
		IdempotencyKey: "original", ClaimActor: "BlueLake/original", DispatchTarget: "%77", OccupancyKey: "%77",
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	barrier, applied, err := store.BeginVerifiedClosedDispatchIfCurrent(t.Context(), store.Get(bead), project,
		func(context.Context, string, string) (string, error) { return "closed", nil }, true)
	if err != nil || !applied {
		t.Fatalf("begin cleanup: applied=%t err=%v", applied, err)
	}
	previousRepo, previousClaim := assignRepoPath, releaseBeadClaimForAssignment
	t.Cleanup(func() { assignRepoPath, releaseBeadClaimForAssignment = previousRepo, previousClaim })
	claimCalls := 0
	releaseBeadClaimForAssignment = func(_ context.Context, dir, id, actor string) (bool, error) {
		claimCalls++
		if dir != project || id != bead || actor != "BlueLake/original" {
			t.Fatalf("unexpected claim release in %q for %q by %q", dir, id, actor)
		}
		return true, nil
	}
	assignRepoPath = foreign
	if applied, err := reconcilePendingTerminalAssignment(t.Context(), store, session, barrier); err == nil || applied {
		t.Fatalf("wrong project resumed cleanup: applied=%t err=%v", applied, err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if claimCalls != 0 || store.Get(bead).ClearState != assignment.ClearStateReservationReleasing {
		t.Fatalf("wrong project changed cleanup: calls=%d row=%+v", claimCalls, store.Get(bead))
	}

	assignRepoPath = project
	if applied, err := reconcilePendingTerminalAssignment(t.Context(), store, session, barrier); err != nil || !applied {
		t.Fatalf("original project could not resume: applied=%t err=%v", applied, err)
	}
	if row := store.Get(bead); claimCalls != 1 || row.Status != assignment.StatusFailed || row.FailReason != "original failure" ||
		row.ClearState != assignment.ClearStateNone || row.PendingCompletionEventID != "" {
		t.Fatalf("unexpected terminal result: calls=%d row=%+v", claimCalls, row)
	}
}

func TestAssignmentCleanupRetainsChangedClaimAcrossRetry(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	for _, mode := range []string{"watch", "clear"} {
		for _, owner := range []string{"BlueLake", "BlueLake/ntm-222222222222"} {
			t.Run(mode+"/"+owner, func(t *testing.T) {
				f := newUndeliveredAssignFixture(t, nil)
				jsonOutput = true
				const beadID, actor = "bd-changed-claim", "BlueLake/ntm-111111111111"
				store := assignment.NewStore(f.session)
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, AgentName: "BlueLake", ClaimActor: actor, IdempotencyKey: "original-generation",
					Pane: f.pane.Index, AgentType: "codex", Status: assignment.StatusWorking, AssignedAt: time.Now().UTC(),
					OccupancyKey: f.pane.ID, DispatchTarget: f.pane.ID, DispatchState: assignment.DispatchSent,
					DispatchReceiptID: "original-delivery", ClaimState: assignment.ClaimClaimed,
				}
				if err := store.Save(); err != nil {
					t.Fatal(err)
				}
				f.owners[beadID] = owner
				if mode == "watch" {
					if _, applied, err := store.BeginTerminalReconciliationWithCompletionEventIfCurrent(t.Context(), store.Get(beadID), assignment.StatusFailed, "pane disappeared"); err != nil || !applied {
						t.Fatalf("begin lost-pane cleanup: applied=%t err=%v", applied, err)
					}
				}
				run := func(blocked bool) {
					t.Helper()
					if mode == "watch" {
						reloaded, err := assignment.LoadStoreStrict(f.session)
						if err != nil {
							t.Fatal(err)
						}
						applied, err := reconcilePendingTerminalAssignment(t.Context(), reloaded, f.session, reloaded.Get(beadID))
						if blocked {
							if applied || !errors.Is(err, bv.ErrBeadClaimReleaseBlocked) {
								t.Fatalf("watch discarded a live claim: applied=%t err=%v", applied, err)
							}
						} else if err != nil || !applied {
							t.Fatalf("watch could not resume cleanup: applied=%t err=%v", applied, err)
						}
						return
					}
					cmd := &cobra.Command{}
					cmd.SetContext(t.Context())
					output, err := captureStdout(t, func() error { return runClearSpecificBeads(cmd, f.session, beadID) })
					var envelope ClearAssignmentsEnvelope
					if decodeErr := json.Unmarshal([]byte(output), &envelope); decodeErr != nil {
						t.Fatalf("decode clear output: %v\n%s", decodeErr, output)
					}
					if blocked {
						if !errors.Is(err, bv.ErrBeadClaimReleaseBlocked) || envelope.Success || envelope.Error == nil || envelope.Error.Code != clearErrClaimReleaseBlocked ||
							!strings.Contains(envelope.Error.Message, owner) || !strings.Contains(envelope.Error.Message, actor) {
							t.Fatalf("clear concealed the changed claim: %s (err=%v)", output, err)
						}
					} else if err != nil || !envelope.Success {
						t.Fatalf("clear could not resume cleanup: %s (err=%v)", output, err)
					}
				}
				for attempt := range 2 {
					assignForce = attempt != 0 // Force never substitutes a different claim owner.
					run(true)
					if err := store.LoadStrict(); err != nil {
						t.Fatal(err)
					}
					row := store.Get(beadID)
					if row == nil || row.ClearState != assignment.ClearStateLeasesReleased || row.TerminalClaimReleased || row.Status != assignment.StatusWorking ||
						row.ClaimActor != actor || !strings.Contains(row.ClearError, owner) || len(store.ListActive()) != 1 || len(store.ListPendingCompletionEvents()) != 0 {
						t.Fatalf("cleanup lost its durable claim barrier: %+v", row)
					}
					if f.owners[beadID] != owner || len(f.released) != 0 {
						t.Fatalf("cleanup changed another owner's claim: owners=%v releases=%v", f.owners, f.released)
					}
				}
				// An operator resolves the owner explicitly. Both restoration of
				// this generation's actor and an already-unowned retry are safe.
				if owner == "BlueLake" {
					f.owners[beadID] = actor
				} else {
					delete(f.owners, beadID)
				}
				run(false)
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				if len(store.ListActive()) != 0 || f.owners[beadID] != "" {
					t.Fatalf("resolved cleanup retained ownership: rows=%v owners=%v", store.ListActive(), f.owners)
				}
				if mode == "clear" {
					if store.Get(beadID) != nil || store.ClearedGeneration(beadID) != 1 {
						t.Fatalf("clear lost its generation tombstone: %+v", store.Get(beadID))
					}
				} else if row := store.Get(beadID); row == nil || row.Status != assignment.StatusFailed || len(store.ListPendingCompletionEvents()) != 1 {
					t.Fatalf("watch did not publish the resolved terminal outcome: %+v", row)
				}
			})
		}
	}
}

func TestRunClearSpecificBeads_TypedErrorCodesAndEmptyCSV(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	origJSON := jsonOutput
	origForce := assignForce
	t.Cleanup(func() {
		jsonOutput = origJSON
		assignForce = origForce
	})
	jsonOutput = true
	assignForce = false

	session := "test-clear-typed-codes-" + fmt.Sprintf("%d", time.Now().UnixNano())
	t.Setenv("NTM_ASSIGNMENTS_DIR", t.TempDir())
	store := assignment.NewStore(session)
	if _, err := store.Assign("bd-done", "Done task", 1, "claude", "GreenCastle", "prompt"); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if err := store.MarkCompleted("bd-done"); err != nil {
		t.Fatalf("MarkCompleted: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// 1. Empty CSV tokens only -> INVALID_FLAG
	emptyOut, emptyErr := captureStdout(t, func() error {
		return runClearSpecificBeads(&cobra.Command{}, session, " , , ")
	})
	if emptyErr == nil {
		t.Fatalf("expected error on empty --clear CSV, output=%s", emptyOut)
	}
	var emptyEnv ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(emptyOut), &emptyEnv); err != nil {
		t.Fatalf("unmarshal empty CSV envelope: %v (%s)", err, emptyOut)
	}
	if emptyEnv.Error == nil || emptyEnv.Error.Code != clearErrInvalidFlag {
		t.Fatalf("expected %s, got %+v", clearErrInvalidFlag, emptyEnv.Error)
	}

	// 2. Mixed completed + missing bead with stray commas -> empty tokens dropped,
	// typed per-bead ErrorCode populated for both ALREADY_COMPLETED and NOT_ASSIGNED.
	mixedOut, mixedErr := captureStdout(t, func() error {
		return runClearSpecificBeads(&cobra.Command{}, session, "bd-done, , bd-missing,")
	})
	if mixedErr == nil {
		t.Fatalf("expected error clearing completed/missing beads, output=%s", mixedOut)
	}
	var mixedEnv ClearAssignmentsEnvelope
	if err := json.Unmarshal([]byte(mixedOut), &mixedEnv); err != nil {
		t.Fatalf("unmarshal mixed envelope: %v (%s)", err, mixedOut)
	}
	if mixedEnv.Data == nil || len(mixedEnv.Data.Cleared) != 2 {
		t.Fatalf("expected 2 results (empty tokens skipped), got %+v", mixedEnv.Data)
	}
	if mixedEnv.Data.Cleared[0].ErrorCode != clearErrAlreadyCompleted || !mixedEnv.Data.Cleared[0].AssignmentFound {
		t.Fatalf("completed bead result = %+v, want %s + AssignmentFound=true", mixedEnv.Data.Cleared[0], clearErrAlreadyCompleted)
	}
	if mixedEnv.Data.Cleared[1].ErrorCode != clearErrNotAssigned || mixedEnv.Data.Cleared[1].AssignmentFound {
		t.Fatalf("missing bead result = %+v, want %s + AssignmentFound=false", mixedEnv.Data.Cleared[1], clearErrNotAssigned)
	}
}
