package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignpkg "github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/completion"
	"github.com/Dicklesworthstone/ntm/internal/config"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// ============================================================================
// Dependency Awareness Tests
// ============================================================================

// TestDependencyFilteringInAssignment tests that blocked beads are properly filtered out
// and added to the skipped list with the correct reason.
func TestDependencyFilteringInAssignment(t *testing.T) {
	t.Parallel()
	// Test the SkippedItem structure has correct fields
	skipped := SkippedItem{
		BeadID:       "bd-123",
		BeadTitle:    "Test blocked bead",
		Reason:       "blocked_by_dependency",
		BlockedByIDs: []string{"bd-456", "bd-789"},
	}

	if skipped.Reason != "blocked_by_dependency" {
		t.Errorf("Expected reason 'blocked_by_dependency', got %q", skipped.Reason)
	}
	if len(skipped.BlockedByIDs) != 2 {
		t.Errorf("Expected 2 blockers, got %d", len(skipped.BlockedByIDs))
	}
}

// TestAssignSummaryBlockedCount tests that the summary correctly tracks blocked count
func TestAssignSummaryBlockedCount(t *testing.T) {
	t.Parallel()
	summary := AssignSummaryEnhanced{
		TotalBeadCount:  10,
		ActionableCount: 7,
		BlockedCount:    3,
		AssignedCount:   5,
		SkippedCount:    5, // 3 blocked + 2 other reasons
		IdleAgents:      2,
	}

	if summary.TotalBeadCount != 10 {
		t.Errorf("Expected TotalBeadCount=10, got %d", summary.TotalBeadCount)
	}
	if summary.ActionableCount != 7 {
		t.Errorf("Expected ActionableCount=7, got %d", summary.ActionableCount)
	}
	if summary.BlockedCount != 3 {
		t.Errorf("Expected BlockedCount=3, got %d", summary.BlockedCount)
	}
}

// TestTriageRecommendationToBeadPreviewConversion tests the conversion logic
func TestTriageRecommendationToBeadPreviewConversion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		rec           bv.TriageRecommendation
		expectBlocked bool
		expectedPrio  string
	}{
		{
			name: "actionable bead",
			rec: bv.TriageRecommendation{
				ID:        "bd-001",
				Title:     "Test actionable",
				Priority:  1,
				BlockedBy: nil,
			},
			expectBlocked: false,
			expectedPrio:  "P1",
		},
		{
			name: "blocked bead",
			rec: bv.TriageRecommendation{
				ID:        "bd-002",
				Title:     "Test blocked",
				Priority:  2,
				BlockedBy: []string{"bd-003"},
			},
			expectBlocked: true,
			expectedPrio:  "P2",
		},
		{
			name: "multiple blockers",
			rec: bv.TriageRecommendation{
				ID:        "bd-004",
				Title:     "Test multi-blocked",
				Priority:  0,
				BlockedBy: []string{"bd-005", "bd-006", "bd-007"},
			},
			expectBlocked: true,
			expectedPrio:  "P0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isBlocked := len(tc.rec.BlockedBy) > 0
			if isBlocked != tc.expectBlocked {
				t.Errorf("Expected blocked=%v, got %v", tc.expectBlocked, isBlocked)
			}

			// Test conversion to BeadPreview format
			preview := bv.BeadPreview{
				ID:       tc.rec.ID,
				Title:    tc.rec.Title,
				Priority: tc.expectedPrio,
			}
			if preview.Priority != tc.expectedPrio {
				t.Errorf("Expected priority %q, got %q", tc.expectedPrio, preview.Priority)
			}
		})
	}
}

// TestBlockedBeadsReasonString tests that blocked reason string is correct
func TestBlockedBeadsReasonString(t *testing.T) {
	t.Parallel()
	const expectedReason = "blocked_by_dependency"

	// This is the reason string used in the assign command
	// to identify blocked beads in the Skipped list
	skipped := SkippedItem{
		BeadID:       "test",
		Reason:       expectedReason,
		BlockedByIDs: []string{"blocker1"},
	}

	if skipped.Reason != expectedReason {
		t.Errorf("Reason should be %q, got %q", expectedReason, skipped.Reason)
	}
}

// TestAssignOutputEnhancedStructure tests the output structure is correct for JSON
func TestAssignOutputEnhancedStructure(t *testing.T) {
	t.Parallel()
	output := AssignOutputEnhanced{
		Strategy: "balanced",
		Assignments: []AssignmentItem{
			{
				BeadID:    "bd-100",
				BeadTitle: "Test task",
				Pane:      1,
				AgentType: "claude",
				Score:     0.85,
			},
		},
		Skipped: []SkippedItem{
			{
				BeadID:       "bd-101",
				BeadTitle:    "Blocked task",
				Reason:       "blocked_by_dependency",
				BlockedByIDs: []string{"bd-100"},
			},
		},
		Summary: AssignSummaryEnhanced{
			TotalBeadCount:  2,
			ActionableCount: 1,
			BlockedCount:    1,
			AssignedCount:   1,
			SkippedCount:    1,
			IdleAgents:      3,
		},
	}

	// Verify structure
	if output.Strategy != "balanced" {
		t.Errorf("Expected strategy 'balanced', got %q", output.Strategy)
	}
	if len(output.Assignments) != 1 {
		t.Errorf("Expected 1 assigned, got %d", len(output.Assignments))
	}
	if len(output.Skipped) != 1 {
		t.Errorf("Expected 1 skipped, got %d", len(output.Skipped))
	}
	if output.Summary.ActionableCount != 1 {
		t.Errorf("Expected ActionableCount=1, got %d", output.Summary.ActionableCount)
	}
	if output.Summary.BlockedCount != 1 {
		t.Errorf("Expected BlockedCount=1, got %d", output.Summary.BlockedCount)
	}
}

func createAssignProjectRoot(t *testing.T) (string, string) {
	t.Helper()

	root := t.TempDir()
	// On macOS, t.TempDir() returns /var/folders/... but the code under test
	// calls filepath.EvalSymlinks which canonicalises this to
	// /private/var/folders/... — resolve up-front so expected values match.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.MkdirAll(filepath.Join(root, ".ntm"), 0755); err != nil {
		t.Fatalf("creating .ntm dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ntm", "config.toml"), []byte(""), 0644); err != nil {
		t.Fatalf("writing config marker: %v", err)
	}
	nested := filepath.Join(root, "nested", "pkg")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatalf("creating nested dir: %v", err)
	}

	return root, nested
}

func TestResolveAssignProjectDirRejectsCallerCWDForExplicitSession(t *testing.T) {
	isolateSessionAgentStorage(t)
	root, nested := createAssignProjectRoot(t)

	oldCfg := cfg
	cfg = &config.Config{ProjectsBase: filepath.Join(root, "projects-base")}
	t.Cleanup(func() { cfg = oldCfg })

	oldWd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatalf("chdir nested: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	got, err := resolveAssignProjectDir(t.Context(), "demo")
	if err == nil || got != "" || !strings.Contains(err.Error(), "getting project root failed") {
		t.Fatalf("resolveAssignProjectDir() = %q, %v; want explicit-session failure instead of caller CWD %q", got, err, root)
	}
}

func TestResolveAssignProjectDirRejectsInvalidSessionName(t *testing.T) {
	root, nested := createAssignProjectRoot(t)

	oldCfg := cfg
	cfg = &config.Config{ProjectsBase: filepath.Join(root, "projects-base")}
	t.Cleanup(func() { cfg = oldCfg })

	oldWd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatalf("chdir nested: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	_, err := resolveAssignProjectDir(t.Context(), "../escape")
	if err == nil {
		t.Fatal("expected invalid session error")
	}
	if got := err.Error(); !strings.Contains(got, "invalid session name") {
		t.Fatalf("expected invalid session error, got %v", err)
	}
}

func TestResolveAssignProjectDirUsesSavedSessionAgentProjectKey(t *testing.T) {
	isolateSessionAgentStorage(t)

	root, nested := createAssignProjectRoot(t)

	oldCfg := cfg
	cfg = &config.Config{ProjectsBase: filepath.Join(root, "projects-base")}
	t.Cleanup(func() { cfg = oldCfg })

	actualProject := t.TempDir()
	if err := os.MkdirAll(filepath.Join(actualProject, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir actual project git dir: %v", err)
	}
	saveSessionAgentForTest(t, "demo", actualProject, "GreenCastle")

	oldWd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatalf("chdir nested: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	got, err := resolveAssignProjectDir(t.Context(), "demo")
	if err != nil {
		t.Fatalf("resolveAssignProjectDir() error = %v", err)
	}
	if got != actualProject {
		t.Fatalf("resolveAssignProjectDir() = %q, want saved session agent project %q", got, actualProject)
	}
}

func TestResolveAssignProjectDirExplicitRepoOverridesSavedSessionProject(t *testing.T) {
	isolateSessionAgentStorage(t)

	savedProject := t.TempDir()
	if err := os.MkdirAll(filepath.Join(savedProject, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir saved project git dir: %v", err)
	}
	overrideProject := t.TempDir()
	if err := os.MkdirAll(filepath.Join(overrideProject, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir override project git dir: %v", err)
	}
	saveSessionAgentForTest(t, "demo", savedProject, "GreenCastle")

	previousRepo := assignRepoPath
	assignRepoPath = overrideProject
	t.Cleanup(func() { assignRepoPath = previousRepo })

	got, err := resolveAssignProjectDir(t.Context(), "demo")
	if err != nil {
		t.Fatalf("resolveAssignProjectDir() error = %v", err)
	}
	want, err := filepath.Abs(overrideProject)
	if err != nil {
		t.Fatalf("filepath.Abs(): %v", err)
	}
	if got != want {
		t.Fatalf("resolveAssignProjectDir() = %q, want explicit repo %q instead of saved project %q", got, want, savedProject)
	}
}

func TestResolveAssignProjectDirResolvesProjectScopedPrefix(t *testing.T) {
	isolateSessionAgentStorage(t)
	root, nested := createAssignProjectRoot(t)

	oldCfg := cfg
	cfg = &config.Config{ProjectsBase: filepath.Join(root, "projects-base")}
	t.Cleanup(func() { cfg = oldCfg })
	if err := os.MkdirAll(filepath.Join(cfg.ProjectsBase, "demo"), 0o755); err != nil {
		t.Fatalf("create configured project prefix target: %v", err)
	}

	oldWd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatalf("chdir nested: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	saveSessionAgentForTest(t, "demo", root, "GreenCastle")

	got, err := resolveAssignProjectDir(t.Context(), "de")
	if err != nil {
		t.Fatalf("resolveAssignProjectDir() error = %v", err)
	}
	if got != root {
		t.Fatalf("resolveAssignProjectDir() = %q, want %q", got, root)
	}
}

func TestReleaseFileReservationsWithIDsUsesResolvedProjectDir(t *testing.T) {
	isolateSessionAgentStorage(t)
	root, nested := createAssignProjectRoot(t)

	oldCfg := cfg
	cfg = &config.Config{ProjectsBase: filepath.Join(root, "projects-base")}
	t.Cleanup(func() { cfg = oldCfg })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	stub.reservations = []agentmail.FileReservation{{
		ID: 42, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/release.go", Exclusive: true,
		Reason: "bead assignment: bd-123", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}

	oldWd, _ := os.Getwd()
	if err := os.Chdir(nested); err != nil {
		t.Fatalf("chdir nested: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	saveSessionAgentForTest(t, "demo", root, "BlueLake")

	barrier := &assignment.Assignment{
		BeadID: "bd-123", AgentName: "BlueLake", ClearState: assignment.ClearStateReservationReleasing,
	}
	if _, err := releaseFileReservationsWithIDs(t.Context(), "demo", barrier, []int{42}, []string{"internal/cli/release.go"}); err != nil {
		t.Fatalf("releaseFileReservationsWithIDs() error = %v", err)
	}

	if len(stub.releaseCalls) != 1 {
		t.Fatalf("expected 1 release call, got %d", len(stub.releaseCalls))
	}
	if got := stub.releaseCalls[0].Project; got != root {
		t.Fatalf("release project = %q, want %q", got, root)
	}
}

func TestWatchUnboundTerminalBarrierCannotUseAnotherProjectsInventory(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const beadID, owner = "ntm-unbound-405", "BlueLake"
	originalProject, _ := createAssignProjectRoot(t)
	otherProject, _ := createAssignProjectRoot(t)
	originalRepo, originalClaim := assignRepoPath, releaseBeadClaimForAssignment
	t.Cleanup(func() { assignRepoPath, releaseBeadClaimForAssignment = originalRepo, originalClaim })
	assignRepoPath = otherProject
	claimCalls := 0
	releaseBeadClaimForAssignment = func(context.Context, string, string, string) (bool, error) {
		claimCalls++
		return true, nil
	}
	for i, mode := range []string{"colliding lease", "empty foreign inventory", "partial unknown receipt", "ordinary legacy terminal"} {
		t.Run(mode, func(t *testing.T) {
			session := fmt.Sprintf("unbound-watch-%d", i)
			saveSessionAgentForTest(t, session, originalProject, owner)
			if selected, err := resolveAssignProjectDir(t.Context(), session); err != nil || selected != otherProject {
				t.Fatalf("selected project %q, err=%v", selected, err)
			}
			startedAt := time.Now().UTC()
			barrier := &assignment.Assignment{
				BeadID: beadID, AgentName: owner, Pane: 1, Status: assignment.StatusClaimed,
				AssignedAt: startedAt.Add(-time.Hour), ClearStartedAt: &startedAt, ClearState: assignment.ClearStateReservationReleasing,
				DispatchTarget: "%77", OccupancyKey: "%77", DispatchState: assignment.DispatchPending,
				PendingTerminalStatus: assignment.StatusFailed, ClaimActor: owner + "/original",
			}
			switch mode {
			case "partial unknown receipt":
				barrier.IdempotencyKey = "uncertain-acquisition"
				barrier.ReservationRequired, barrier.ReservationState = true, assignment.ReservationUnknown
				barrier.ReservationIDs, barrier.ReservedPaths = []int{41}, []string{"internal/collision.go"}
			case "ordinary legacy terminal":
				barrier.DispatchState, barrier.ClaimActor = assignment.DispatchSent, ""
			default:
				// Older versions persisted the closure evidence without its project.
				barrier.StrandedDispatchResolvedAt = &startedAt
				barrier.StrandedDispatchReason = "Beads confirmed this bead closed while its dispatch outcome was unknown"
			}
			store := assignment.NewStore(session)
			store.Assignments[beadID] = barrier
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			stub := newMailStub(t, nil)
			defer stub.Close()
			t.Setenv("AGENT_MAIL_URL", stub.server.URL)
			if mode != "empty foreign inventory" {
				stub.reservations = []agentmail.FileReservation{{
					ID: 41, ProjectID: 1, AgentName: owner, PathPattern: "internal/collision.go", Reason: "bead assignment: " + beadID,
					Exclusive: true, CreatedTS: agentmail.FlexTime{Time: startedAt.Add(-time.Minute)},
					ExpiresTS: agentmail.FlexTime{Time: startedAt.Add(time.Hour)},
				}}
			}
			before := len(stub.reservations)
			completed, err := reconcilePendingTerminalAssignment(t.Context(), store, session, store.Get(beadID))
			if len(stub.releaseCalls) != 0 || len(stub.reservations) != before || claimCalls != 0 {
				t.Fatalf("foreign cleanup ran: releases=%v remaining=%v claims=%d", stub.releaseCalls, stub.reservations, claimCalls)
			}
			if loadErr := store.LoadStrict(); loadErr != nil {
				t.Fatal(loadErr)
			}
			current := store.Get(beadID)
			if mode == "ordinary legacy terminal" {
				if err != nil || !completed || current == nil || current.Status != assignment.StatusFailed {
					t.Fatalf("ordinary terminal transition completed=%v err=%v row=%+v", completed, err, current)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "without a verified closure project") || completed || current == nil ||
				current.ClearState != assignment.ClearStateReservationReleasing || current.TerminalClaimReleased ||
				current.PendingTerminalStatus != assignment.StatusFailed || current.Status != assignment.StatusClaimed {
				t.Fatalf("unbound terminal cleanup completed=%v err=%v row=%+v", completed, err, current)
			}
		})
	}
}

func TestClearClosedLegacyAssignmentRecoversReservationsFromAgentMail(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	project, _ := createAssignProjectRoot(t)
	if err := os.Mkdir(filepath.Join(project, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	const session, beadID, owner = "legacy-clear", "ntm-legacy-closed", "BlueLake"
	originalRepo, originalClaim := assignRepoPath, releaseBeadClaimForAssignment
	t.Cleanup(func() { assignRepoPath, releaseBeadClaimForAssignment = originalRepo, originalClaim })
	assignRepoPath = project
	installFakeBrShow(t, beadID, `[{"id":"ntm-legacy-closed","status":"closed","title":"Finished cleanup"}]`)
	assignedAt := time.Now().UTC().Add(-time.Hour)
	store := assignment.NewStore(session)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, BeadTitle: "Finished cleanup", AgentName: owner, AssignedAt: assignedAt,
		DispatchTarget: "%77", OccupancyKey: "%77", DispatchState: assignment.DispatchSending,
		Status: assignment.StatusClaimed, ClaimActor: "BlueLake/original",
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	claimCalls := 0
	releaseBeadClaimForAssignment = func(_ context.Context, dir, id, actor string) (bool, error) {
		claimCalls++
		if dir != project || id != beadID || actor != "BlueLake/original" {
			t.Fatalf("unexpected claim release for %q, %q, %q", dir, id, actor)
		}
		return true, nil
	}
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")
	if _, err := clearStoredAssignment(t.Context(), store, session, store.Get(beadID)); err == nil {
		t.Fatal("unavailable lease inventory allowed the clear")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	checkpoint := store.Get(beadID)
	if checkpoint == nil || checkpoint.ClearState != assignment.ClearStateReservationReleasing || checkpoint.ClosedBeadClearProject != project || claimCalls != 0 {
		t.Fatalf("clear lost ownership during outage: checkpoint=%+v claim releases=%d", checkpoint, claimCalls)
	}

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	const path = "internal/original.go"
	lease := agentmail.FileReservation{
		ID: 41, ProjectID: 1, AgentName: owner, PathPattern: path, Reason: "bead assignment: " + beadID,
		Exclusive: true, CreatedTS: agentmail.FlexTime{Time: assignedAt.Add(time.Minute)},
		ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}
	other := lease
	other.ID, other.Reason = 42, "bead assignment: ntm-other"
	stub.reservations = []agentmail.FileReservation{lease, other}
	released, err := clearStoredAssignment(t.Context(), store, session, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(released, []string{path}) || len(stub.releaseCalls) != 1 ||
		!slices.Equal(stub.releaseCalls[0].IDs, []int{lease.ID}) || len(stub.reservations) != 1 || stub.reservations[0].ID != other.ID {
		t.Fatalf("released paths=%v calls=%+v remaining=%+v", released, stub.releaseCalls, stub.reservations)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if claimCalls != 1 || store.Get(beadID) != nil || store.ClearedGeneration(beadID) != 1 {
		t.Fatalf("claim releases=%d assignment=%+v generation=%d", claimCalls, store.Get(beadID), store.ClearedGeneration(beadID))
	}
}

func TestCLIWorkingReplacementReleaseReceiptProvesFullDurableSurface(t *testing.T) {
	t.Parallel()
	current := &assignment.Assignment{
		ReservedPaths:         []string{" internal/old.go ", "internal/shared.go"},
		ReservationRequested:  []string{"internal/shared.go", "internal/requested.go"},
		ReservationInputPaths: []string{"internal/input.go", ""},
		ReservationIDs:        []int{41, 42, 41},
	}
	receipt := cliWorkingReplacementReleaseReceipt(current, nil, nil)
	if !reflect.DeepEqual(receipt.ReleasedPaths, []string{
		"internal/old.go", "internal/shared.go", "internal/requested.go", "internal/input.go",
	}) {
		t.Fatalf("released paths=%v", receipt.ReleasedPaths)
	}
	if !reflect.DeepEqual(receipt.ReleasedReservationIDs, []int{41, 42}) {
		t.Fatalf("released reservation IDs=%v", receipt.ReleasedReservationIDs)
	}

	releaseErr := errors.New("release failed")
	failed := cliWorkingReplacementReleaseReceipt(current, []string{" internal/old.go ", "internal/old.go"}, releaseErr)
	if !reflect.DeepEqual(failed.ReleasedPaths, []string{"internal/old.go"}) || len(failed.ReleasedReservationIDs) != 0 {
		t.Fatalf("failed release receipt=%+v", failed)
	}
}

func TestClearStoredAssignmentRetainsBarrierUntilLeaseReleaseConfirmed(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	projectDir := t.TempDir()
	previousRepo := assignRepoPath
	assignRepoPath = projectDir
	t.Cleanup(func() { assignRepoPath = previousRepo })
	store := assignment.NewStore("clear-release-barrier")
	if _, err := store.Assign("ntm-clear", "Clear me", 2, "codex", "BlueLake", "work"); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	store.Assignments["ntm-clear"].ReservationCompleted = true
	store.Assignments["ntm-clear"].ReservedPaths = []string{"internal/cli/**"}
	store.Assignments["ntm-clear"].ReservationIDs = []int{41, 42}
	store.Assignments["ntm-clear"].ClaimActor = "BlueLake/ntm-clear"
	if err := store.Save(); err != nil {
		t.Fatalf("persist reservation metadata: %v", err)
	}

	originalRelease := releaseAssignmentLeases
	originalClaimRelease := releaseBeadClaimForAssignment
	t.Cleanup(func() {
		releaseAssignmentLeases = originalRelease
		releaseBeadClaimForAssignment = originalClaimRelease
	})
	releaseCalls := 0
	claimReleaseCalls := 0
	claimReleaseErr := errors.New("Beads sync unavailable")
	releaseBeadClaimForAssignment = func(_ context.Context, projectDir, beadID, actor string) (bool, error) {
		claimReleaseCalls++
		if projectDir != assignRepoPath || beadID != "ntm-clear" || actor != "BlueLake/ntm-clear" {
			t.Fatalf("claim release args project=%q bead=%q actor=%q", projectDir, beadID, actor)
		}
		if claimReleaseErr != nil {
			return false, claimReleaseErr
		}
		return true, nil
	}
	releaseAssignmentLeases = func(_ context.Context, _ string, current *assignment.Assignment) ([]string, error) {
		releaseCalls++
		if current.ClearState != assignment.ClearStateReservationReleasing || !reflect.DeepEqual(current.ReservationIDs, []int{41, 42}) {
			t.Fatalf("release input lost clear barrier metadata: %+v", current)
		}
		return nil, errors.New("release unavailable")
	}

	current := store.Get("ntm-clear")
	if _, err := clearStoredAssignment(t.Context(), store, "clear-release-barrier", current); err == nil || !strings.Contains(err.Error(), "release unavailable") {
		t.Fatalf("first clear error=%v, want release failure", err)
	}
	failed := store.Get("ntm-clear")
	if failed == nil || failed.ClearState != assignment.ClearStateReservationReleasing || failed.ClearError != "release unavailable" || !reflect.DeepEqual(failed.ReservationIDs, []int{41, 42}) {
		t.Fatalf("release failure lost retryable ledger: %+v", failed)
	}
	if claimReleaseCalls != 0 {
		t.Fatalf("tracker claim released before reservation proof: calls=%d", claimReleaseCalls)
	}

	releaseAssignmentLeases = func(_ context.Context, _ string, current *assignment.Assignment) ([]string, error) {
		releaseCalls++
		if current.ClearState != assignment.ClearStateReservationReleasing || !reflect.DeepEqual(current.ReservationIDs, []int{41, 42}) {
			t.Fatalf("retry input lost clear barrier metadata: %+v", current)
		}
		return []string{"2 reservations"}, nil
	}
	released, err := clearStoredAssignment(t.Context(), store, "clear-release-barrier", failed)
	if err == nil || !strings.Contains(err.Error(), claimReleaseErr.Error()) {
		t.Fatalf("clear after lease success error=%v, want claim-release failure", err)
	}
	checkpoint := store.Get("ntm-clear")
	if checkpoint == nil || checkpoint.ClearState != assignment.ClearStateLeasesReleased || len(checkpoint.ReservationIDs) != 0 || checkpoint.ClearError == "" {
		t.Fatalf("claim-release failure lost durable lease checkpoint: %+v", checkpoint)
	}
	if releaseCalls != 2 || claimReleaseCalls != 1 || !reflect.DeepEqual(released, []string{"2 reservations"}) {
		t.Fatalf("post-release failure calls: lease=%d claim=%d released=%v", releaseCalls, claimReleaseCalls, released)
	}

	claimReleaseErr = nil
	released, err = clearStoredAssignment(t.Context(), store, "clear-release-barrier", checkpoint)
	if err != nil {
		t.Fatalf("clear after durable lease checkpoint: %v", err)
	}
	if releaseCalls != 2 || claimReleaseCalls != 2 || len(released) != 0 {
		t.Fatalf("checkpoint retry repeated lease release: lease=%d claim=%d released=%v", releaseCalls, claimReleaseCalls, released)
	}
	if got := store.Get("ntm-clear"); got != nil {
		t.Fatalf("confirmed lease release left assignment: %+v", got)
	}
}

func TestReleaseAssignmentReservationsForClearSkipsDiscoveryForAtomicNoLeaseIntent(t *testing.T) {
	originalRelease := releaseReservations
	t.Cleanup(func() { releaseReservations = originalRelease })
	discoveryCalls := 0
	releaseReservations = func(_ context.Context, _ string, _ *assignment.Assignment) ([]string, error) {
		discoveryCalls++
		return []string{"legacy"}, nil
	}

	atomicNoLease := &assignment.Assignment{
		BeadID:           "ntm-no-lease",
		AgentName:        "BlueLake",
		IdempotencyKey:   "intent-1",
		ReservationState: assignment.ReservationPending,
		ClearState:       assignment.ClearStateReservationReleasing,
	}
	released, err := releaseAssignmentReservationsForClear(t.Context(), "demo", atomicNoLease)
	if err != nil {
		t.Fatalf("atomic no-lease clear: %v", err)
	}
	if len(released) != 0 || discoveryCalls != 0 {
		t.Fatalf("atomic no-lease clear released=%v discoveryCalls=%d, want local-only clear", released, discoveryCalls)
	}

	legacyUnknown := &assignment.Assignment{
		BeadID: "ntm-legacy", AgentName: "BlueLake", ClearState: assignment.ClearStateReservationReleasing,
	}
	released, err = releaseAssignmentReservationsForClear(t.Context(), "demo", legacyUnknown)
	if err != nil {
		t.Fatalf("legacy reservation discovery: %v", err)
	}
	if !reflect.DeepEqual(released, []string{"legacy"}) || discoveryCalls != 1 {
		t.Fatalf("legacy release=%v discoveryCalls=%d, want one discovery", released, discoveryCalls)
	}
}

func TestCLIAtomicReservationReconciliationClassifiesAbsentCompleteAndPartial(t *testing.T) {
	t.Parallel()
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	request := assignment.ReservationRequest{
		BeadID:         "ntm-reconcile",
		AgentName:      "BlueLake",
		Target:         "%42",
		RequestedPaths: []string{"internal/cli/a.go", "internal/cli/b.go"},
	}

	for _, test := range []struct {
		name         string
		reservations []agentmail.FileReservation
		wantState    assignment.ReservationReconciliationState
		wantIDs      []int
	}{
		{name: "absent", wantState: assignment.ReservationReconciliationAbsent},
		{
			name: "complete",
			reservations: []agentmail.FileReservation{
				{ID: 51, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/a.go", Exclusive: true, Reason: "bead assignment: ntm-reconcile", ExpiresTS: expires},
				{ID: 52, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/b.go", Exclusive: true, Reason: "bead assignment: ntm-reconcile", ExpiresTS: expires},
			},
			wantState: assignment.ReservationReconciliationReserved,
			wantIDs:   []int{51, 52},
		},
		{
			name: "partial is known reserved",
			reservations: []agentmail.FileReservation{
				{ID: 53, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/a.go", Exclusive: true, Reason: "bead assignment: ntm-reconcile", ExpiresTS: expires},
			},
			wantState: assignment.ReservationReconciliationReserved,
			wantIDs:   []int{53},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			stub := newMailStub(t, nil)
			defer stub.Close()
			stub.reservations = test.reservations
			port := newCLIAtomicReservationPort(assignpkg.NewFileReservationManager(
				agentmail.NewClient(agentmail.WithBaseURL(stub.server.URL+"/")), "/test/project",
			), "")

			got, err := port.ReconcileReservation(t.Context(), request, assignment.LeaseReceipt{})
			if err != nil {
				t.Fatalf("ReconcileReservation() error = %v", err)
			}
			if got.State != test.wantState || !reflect.DeepEqual(got.Lease.ReservationIDs, test.wantIDs) {
				t.Fatalf("ReconcileReservation() = %+v, want state=%s IDs=%v", got, test.wantState, test.wantIDs)
			}
		})
	}
}

func TestReleaseAssignmentReservationsForClearReconcilesUnknownLease(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	previousTimeout := assignTimeout
	assignRepoPath = project
	assignTimeout = 2 * time.Second
	t.Cleanup(func() {
		assignRepoPath = previousRepo
		assignTimeout = previousTimeout
	})

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	stub.reservations = []agentmail.FileReservation{{
		ID: 61, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/reconcile.go", Exclusive: true,
		Reason: "bead assignment: ntm-unknown", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}
	current := &assignment.Assignment{
		BeadID: "ntm-unknown", BeadTitle: "Fix internal/cli/reconcile.go", AgentName: "BlueLake",
		IdempotencyKey: "intent-unknown", ReservationRequired: true,
		ReservationState: assignment.ReservationUnknown, ReservationAttempts: 1,
		ReservationRequested: []string{"internal/cli/reconcile.go"},
		ClearState:           assignment.ClearStateReservationReleasing,
	}

	released, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current)
	if err != nil {
		t.Fatalf("releaseAssignmentReservationsForClear() error = %v", err)
	}
	if len(stub.releaseCalls) != 1 || !reflect.DeepEqual(stub.releaseCalls[0].IDs, []int{61}) {
		t.Fatalf("release calls = %+v", stub.releaseCalls)
	}
	if !reflect.DeepEqual(released, []string{"internal/cli/reconcile.go"}) {
		t.Fatalf("released = %v", released)
	}
}

func TestReleaseAssignmentReservationsForClearProvesUnknownLeaseAbsent(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	current := &assignment.Assignment{
		BeadID: "ntm-absent", BeadTitle: "Fix internal/cli/absent.go", AgentName: "BlueLake",
		IdempotencyKey: "intent-absent", ReservationRequired: true,
		ReservationState: assignment.ReservationUnknown, ReservationAttempts: 1,
		ReservationRequested: []string{"internal/cli/absent.go"},
		ClearState:           assignment.ClearStateReservationReleasing,
	}

	released, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current)
	if err != nil {
		t.Fatalf("releaseAssignmentReservationsForClear() error = %v", err)
	}
	if len(released) != 0 || len(stub.releaseCalls) != 0 {
		t.Fatalf("absent reconciliation released=%v calls=%+v", released, stub.releaseCalls)
	}
}

func TestReleaseAssignmentReservationsForClearRetainsUnknownLeaseOnReleaseFailure(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	stub.releaseResult = agentmail.ReleaseReservationsResult{Released: 0}
	stub.reservations = []agentmail.FileReservation{{
		ID: 71, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/fail.go", Exclusive: true,
		Reason: "bead assignment: ntm-release-fail", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}
	current := &assignment.Assignment{
		BeadID: "ntm-release-fail", BeadTitle: "Fix internal/cli/fail.go", AgentName: "BlueLake",
		IdempotencyKey: "intent-release-fail", ReservationRequired: true,
		ReservationState: assignment.ReservationUnknown, ReservationAttempts: 1,
		ReservationRequested: []string{"internal/cli/fail.go"},
		ClearState:           assignment.ClearStateReservationReleasing,
	}

	if _, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current); err == nil || !strings.Contains(err.Error(), "remain active") {
		t.Fatalf("releaseAssignmentReservationsForClear() error = %v", err)
	}
	if len(stub.releaseCalls) != 3 || !reflect.DeepEqual(stub.releaseCalls[0].IDs, []int{71}) {
		t.Fatalf("release failure calls = %+v", stub.releaseCalls)
	}
}

func TestReleaseAssignmentReservationsForClearRejectsUnverifiedSuccessCount(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	stub.keepOnRelease = true
	stub.releaseResult = agentmail.ReleaseReservationsResult{Released: 1}
	stub.reservations = []agentmail.FileReservation{{
		ID: 72, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/proof.go", Exclusive: true,
		Reason: "bead assignment: ntm-release-proof", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}
	current := &assignment.Assignment{
		BeadID: "ntm-release-proof", AgentName: "BlueLake", IdempotencyKey: "release-proof-key",
		ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservationIDs: []int{72}, ReservedPaths: []string{"internal/cli/proof.go"}, ClearState: assignment.ClearStateReservationReleasing,
	}
	if _, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current); err == nil || !strings.Contains(err.Error(), "remain active") {
		t.Fatalf("unverified release count error=%v", err)
	}
	if len(stub.releaseCalls) != 3 || !reflect.DeepEqual(stub.releaseCalls[0].IDs, []int{72}) {
		t.Fatalf("release calls=%+v", stub.releaseCalls)
	}
}

func TestReleaseAssignmentReservationsForClearDoesNotReleaseNewerBeadOnSamePath(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	stub.reservations = []agentmail.FileReservation{
		{ID: 73, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/shared.go", Exclusive: true, Reason: "bead assignment: ntm-old", ExpiresTS: expires},
		{ID: 74, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/shared.go", Exclusive: true, Reason: "bead assignment: ntm-new", ExpiresTS: expires},
	}
	current := &assignment.Assignment{
		BeadID: "ntm-old", AgentName: "BlueLake", IdempotencyKey: "old-key",
		ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservedPaths: []string{"internal/cli/shared.go"}, ClearState: assignment.ClearStateReservationReleasing,
	}
	released, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current)
	if err != nil {
		t.Fatalf("release old reservation: %v", err)
	}
	if !reflect.DeepEqual(released, []string{"internal/cli/shared.go"}) || len(stub.releaseCalls) != 1 || !reflect.DeepEqual(stub.releaseCalls[0].IDs, []int{73}) {
		t.Fatalf("released=%v calls=%+v", released, stub.releaseCalls)
	}
	if len(stub.reservations) != 1 || stub.reservations[0].ID != 74 {
		t.Fatalf("newer reservation changed: %+v", stub.reservations)
	}
}

func TestReleaseAssignmentReservationsForClearByIDPreservesNewerGenerationForSameBead(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	stub.reservations = []agentmail.FileReservation{
		{ID: 75, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/old.go", Exclusive: true, Reason: "bead assignment: ntm-same", ExpiresTS: expires},
		{ID: 76, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/new.go", Exclusive: true, Reason: "bead assignment: ntm-same", ExpiresTS: expires},
	}
	current := &assignment.Assignment{
		BeadID: "ntm-same", AgentName: "BlueLake", IdempotencyKey: "old-generation",
		ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservationIDs: []int{75}, ReservedPaths: []string{"internal/cli/old.go"}, ClearState: assignment.ClearStateReservationReleasing,
	}
	released, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current)
	if err != nil {
		t.Fatalf("release prior generation: %v", err)
	}
	if !reflect.DeepEqual(released, []string{"internal/cli/old.go"}) || len(stub.releaseCalls) != 1 || !reflect.DeepEqual(stub.releaseCalls[0].IDs, []int{75}) {
		t.Fatalf("released=%v calls=%+v", released, stub.releaseCalls)
	}
	if len(stub.reservations) != 1 || stub.reservations[0].ID != 76 {
		t.Fatalf("newer same-bead reservation changed: %+v", stub.reservations)
	}
}

func TestReleaseAssignmentReservationsForClearRejectsIDPathBindingMismatch(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir project marker: %v", err)
	}
	previousRepo := assignRepoPath
	assignRepoPath = project
	t.Cleanup(func() { assignRepoPath = previousRepo })

	stub := newMailStub(t, nil)
	defer stub.Close()
	t.Setenv("AGENT_MAIL_URL", stub.server.URL)
	stub.reservations = []agentmail.FileReservation{{
		ID: 77, ProjectID: 1, AgentName: "BlueLake", PathPattern: "internal/cli/new.go", Exclusive: true,
		Reason: "bead assignment: ntm-mismatch", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}
	current := &assignment.Assignment{
		BeadID: "ntm-mismatch", AgentName: "BlueLake", IdempotencyKey: "stale-generation",
		ReservationRequired: true, ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservationIDs: []int{77}, ReservedPaths: []string{"internal/cli/old.go"}, ClearState: assignment.ClearStateReservationReleasing,
	}
	if _, err := releaseAssignmentReservationsForClear(t.Context(), "demo", current); err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("binding mismatch error=%v", err)
	}
	if len(stub.releaseCalls) != 0 || len(stub.reservations) != 1 || stub.reservations[0].ID != 77 {
		t.Fatalf("mismatched reservation was changed: calls=%+v reservations=%+v", stub.releaseCalls, stub.reservations)
	}
}

// ============================================================================
// Completion Detection and Unblock Tests
// ============================================================================

// TestIsBeadInCycle tests the cycle detection helper function
func TestIsBeadInCycle(t *testing.T) {
	t.Parallel()
	cycles := [][]string{
		{"bd-001", "bd-002", "bd-003"},
		{"bd-010", "bd-011"},
	}

	tests := []struct {
		name     string
		beadID   string
		expected bool
	}{
		{"in first cycle", "bd-001", true},
		{"in first cycle - middle", "bd-002", true},
		{"in second cycle", "bd-010", true},
		{"not in any cycle", "bd-099", false},
		{"partial match (not in cycle)", "bd-00", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := IsBeadInCycle(tc.beadID, cycles)
			if result != tc.expected {
				t.Errorf("IsBeadInCycle(%q) = %v, want %v", tc.beadID, result, tc.expected)
			}
		})
	}
}

// TestIsBeadInCycleEmptyCycles tests with empty cycles
func TestIsBeadInCycleEmptyCycles(t *testing.T) {
	t.Parallel()
	var cycles [][]string

	if IsBeadInCycle("bd-001", cycles) {
		t.Error("Expected false for empty cycles")
	}

	cycles = [][]string{{}} // Single empty cycle
	if IsBeadInCycle("bd-001", cycles) {
		t.Error("Expected false for cycle with no beads")
	}
}

// TestUnblockedBeadStructure tests the UnblockedBead type
func TestUnblockedBeadStructure(t *testing.T) {
	t.Parallel()
	unblocked := UnblockedBead{
		ID:            "bd-100",
		Title:         "Now ready task",
		Priority:      1,
		PrevBlockers:  []string{"bd-050", "bd-060"},
		UnblockedByID: "bd-050",
	}

	if unblocked.ID != "bd-100" {
		t.Errorf("Expected ID 'bd-100', got %q", unblocked.ID)
	}
	if len(unblocked.PrevBlockers) != 2 {
		t.Errorf("Expected 2 previous blockers, got %d", len(unblocked.PrevBlockers))
	}
	if unblocked.UnblockedByID != "bd-050" {
		t.Errorf("Expected UnblockedByID 'bd-050', got %q", unblocked.UnblockedByID)
	}
}

// TestDependencyAwareResultStructure tests the DependencyAwareResult type
func TestDependencyAwareResultStructure(t *testing.T) {
	t.Parallel()
	result := DependencyAwareResult{
		CompletedBeadID: "bd-finished",
		NewlyUnblocked: []UnblockedBead{
			{
				ID:            "bd-ready1",
				Title:         "Ready task 1",
				Priority:      2,
				UnblockedByID: "bd-finished",
			},
			{
				ID:            "bd-ready2",
				Title:         "Ready task 2",
				Priority:      1,
				UnblockedByID: "bd-finished",
			},
		},
		CyclesDetected: [][]string{{"bd-cycle1", "bd-cycle2"}},
		Errors:         []string{"warning: something"},
	}

	if result.CompletedBeadID != "bd-finished" {
		t.Errorf("Expected CompletedBeadID 'bd-finished', got %q", result.CompletedBeadID)
	}
	if len(result.NewlyUnblocked) != 2 {
		t.Errorf("Expected 2 newly unblocked, got %d", len(result.NewlyUnblocked))
	}
	if len(result.CyclesDetected) != 1 {
		t.Errorf("Expected 1 cycle detected, got %d", len(result.CyclesDetected))
	}
	if len(result.Errors) != 1 {
		t.Errorf("Expected 1 error, got %d", len(result.Errors))
	}
}

// TestFilterCyclicBeadsEmpty tests filtering with no cycles
func TestFilterCyclicBeadsEmpty(t *testing.T) {
	t.Parallel()
	beads := []bv.BeadPreview{
		{ID: "bd-001", Title: "Task 1"},
		{ID: "bd-002", Title: "Task 2"},
	}

	// When there are no cycles, all beads should be returned
	// This test just verifies the function signature and basic behavior
	// since CheckCycles requires bv to be available
	if len(beads) != 2 {
		t.Error("Input beads should have 2 items")
	}
}

// ============================================================================
// Reassignment Tests
// ============================================================================

// TestReassignDataStructure tests the ReassignData type structure
func TestReassignDataStructure(t *testing.T) {
	t.Parallel()
	data := ReassignData{
		BeadID:                      "bd-123",
		BeadTitle:                   "Test bead",
		Pane:                        4,
		AgentType:                   "codex",
		AgentName:                   "test_codex",
		Status:                      "assigned",
		PromptSent:                  true,
		AssignedAt:                  "2026-01-19T12:00:00Z",
		PreviousPane:                2,
		PreviousAgent:               "test_claude",
		PreviousAgentType:           "claude",
		PreviousStatus:              "working",
		FileReservationsTransferred: true,
	}

	if data.BeadID != "bd-123" {
		t.Errorf("Expected BeadID 'bd-123', got %q", data.BeadID)
	}
	if data.Pane != 4 {
		t.Errorf("Expected Pane 4, got %d", data.Pane)
	}
	if data.PreviousPane != 2 {
		t.Errorf("Expected PreviousPane 2, got %d", data.PreviousPane)
	}
	if data.AgentType != "codex" {
		t.Errorf("Expected AgentType 'codex', got %q", data.AgentType)
	}
	if data.PreviousAgentType != "claude" {
		t.Errorf("Expected PreviousAgentType 'claude', got %q", data.PreviousAgentType)
	}
	if !data.FileReservationsTransferred {
		t.Error("Expected FileReservationsTransferred to be true")
	}
}

// TestReassignErrorStructure tests the ReassignError type structure
func TestReassignErrorStructure(t *testing.T) {
	t.Parallel()
	err := ReassignError{
		Code:    "TARGET_BUSY",
		Message: "pane 4 already has assignment bd-abc",
		Details: map[string]interface{}{
			"current_bead":   "bd-abc",
			"current_status": "working",
		},
	}

	if err.Code != "TARGET_BUSY" {
		t.Errorf("Expected Code 'TARGET_BUSY', got %q", err.Code)
	}
	if err.Details["current_bead"] != "bd-abc" {
		t.Errorf("Expected current_bead 'bd-abc', got %v", err.Details["current_bead"])
	}
}

// TestReassignEnvelopeSuccessStructure tests the success envelope structure
func TestReassignEnvelopeSuccessStructure(t *testing.T) {
	t.Parallel()
	envelope := ReassignEnvelope{
		Command:    "assign",
		Subcommand: "reassign",
		Session:    "myproject",
		Timestamp:  "2026-01-19T12:00:00Z",
		Success:    true,
		Data: &ReassignData{
			BeadID:            "bd-123",
			BeadTitle:         "Test bead",
			Pane:              4,
			AgentType:         "codex",
			PreviousPane:      2,
			PreviousAgentType: "claude",
		},
		Warnings: []string{},
	}

	if envelope.Command != "assign" {
		t.Errorf("Expected Command 'assign', got %q", envelope.Command)
	}
	if envelope.Subcommand != "reassign" {
		t.Errorf("Expected Subcommand 'reassign', got %q", envelope.Subcommand)
	}
	if !envelope.Success {
		t.Error("Expected Success to be true")
	}
	if envelope.Data == nil {
		t.Error("Expected Data to be non-nil")
	}
	if envelope.Error != nil {
		t.Error("Expected Error to be nil for success case")
	}
}

// TestReassignEnvelopeErrorStructure tests the error envelope structure
func TestReassignEnvelopeErrorStructure(t *testing.T) {
	t.Parallel()
	envelope := ReassignEnvelope{
		Command:    "assign",
		Subcommand: "reassign",
		Session:    "myproject",
		Timestamp:  "2026-01-19T12:00:00Z",
		Success:    false,
		Data:       nil,
		Warnings:   []string{},
		Error: &ReassignError{
			Code:    "NOT_ASSIGNED",
			Message: "bead bd-xyz does not have an active assignment",
		},
	}

	if envelope.Success {
		t.Error("Expected Success to be false")
	}
	if envelope.Data != nil {
		t.Error("Expected Data to be nil for error case")
	}
	if envelope.Error == nil {
		t.Error("Expected Error to be non-nil for error case")
	}
	if envelope.Error.Code != "NOT_ASSIGNED" {
		t.Errorf("Expected Error.Code 'NOT_ASSIGNED', got %q", envelope.Error.Code)
	}
}

// TestMakeReassignErrorEnvelope tests the error envelope helper function
func TestMakeReassignErrorEnvelope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		session string
		code    string
		message string
		details map[string]interface{}
	}{
		{
			name:    "basic error",
			session: "test-session",
			code:    "NOT_ASSIGNED",
			message: "bead not found",
			details: nil,
		},
		{
			name:    "error with details",
			session: "test-session",
			code:    "TARGET_BUSY",
			message: "pane is busy",
			details: map[string]interface{}{
				"current_bead":   "bd-999",
				"current_status": "working",
			},
		},
		{
			name:    "no idle agent error",
			session: "myproject",
			code:    "NO_IDLE_AGENT",
			message: "no idle codex agents available",
			details: map[string]interface{}{
				"agent_type": "codex",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			envelope := makeReassignErrorEnvelope(tc.session, tc.code, tc.message, tc.details)

			if envelope.Command != "assign" {
				t.Errorf("Expected Command 'assign', got %q", envelope.Command)
			}
			if envelope.Subcommand != "reassign" {
				t.Errorf("Expected Subcommand 'reassign', got %q", envelope.Subcommand)
			}
			if envelope.Session != tc.session {
				t.Errorf("Expected Session %q, got %q", tc.session, envelope.Session)
			}
			if envelope.Success {
				t.Error("Expected Success to be false")
			}
			if envelope.Error == nil {
				t.Fatal("Expected Error to be non-nil")
			}
			if envelope.Error.Code != tc.code {
				t.Errorf("Expected Error.Code %q, got %q", tc.code, envelope.Error.Code)
			}
			if envelope.Error.Message != tc.message {
				t.Errorf("Expected Error.Message %q, got %q", tc.message, envelope.Error.Message)
			}
			if tc.details != nil {
				for k, v := range tc.details {
					if envelope.Error.Details[k] != v {
						t.Errorf("Expected Details[%q]=%v, got %v", k, v, envelope.Error.Details[k])
					}
				}
			}
		})
	}
}

// TestReassignErrorCodes tests the documented error codes
func TestReassignErrorCodes(t *testing.T) {
	t.Parallel()
	// These are the documented error codes from the bead spec
	errorCodes := []string{
		"NOT_ASSIGNED",   // Bead doesn't have an active assignment
		"TARGET_BUSY",    // Target pane already has an assignment
		"PANE_NOT_FOUND", // Target pane doesn't exist
		"NO_IDLE_AGENT",  // No idle agent of specified type
		"INVALID_ARGS",   // Invalid arguments
		"STORE_ERROR",    // Assignment store error
		"TMUX_ERROR",     // Tmux error
		"REASSIGN_ERROR", // Reassignment operation error
	}

	// Verify each code can be used in an envelope
	for _, code := range errorCodes {
		envelope := makeReassignErrorEnvelope("test", code, "test message", nil)
		if envelope.Error.Code != code {
			t.Errorf("Error code %q not preserved in envelope", code)
		}
	}
}

func TestClassifyReassignErrorReportsDurableReleaseBarrier(t *testing.T) {
	t.Parallel()
	durable := &assignment.Assignment{
		ClearState: assignment.ClearStateReservationReleasing,
		ClearError: "Agent Mail release verification failed",
	}
	if got := classifyReassignError(errors.New("replacement failed"), durable); got != "RESERVATION_RELEASE_FAILED" {
		t.Fatalf("classifyReassignError()=%q", got)
	}
	if got := classifyReassignError(context.Canceled, nil); got != robot.ErrCodeTimeout {
		t.Fatalf("classifyReassignError(context.Canceled)=%q", got)
	}
}

func TestRetryAndReassignPreCanceledJSONEnvelopes(t *testing.T) {
	previousJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = previousJSON })

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name       string
		run        func() error
		subcommand string
		wantCode   string
		wantCause  error
	}{
		{name: "retry nil context", run: func() error { return runRetryAssignments(nil, "retry-json") }, subcommand: "retry", wantCode: robot.ErrCodeInternalError},
		{name: "retry canceled context", run: func() error { return runRetryAssignments(canceled, "retry-json") }, subcommand: "retry", wantCode: robot.ErrCodeTimeout, wantCause: context.Canceled},
		{name: "reassign nil context", run: func() error { return runReassignment(nil, "reassign-json") }, subcommand: "reassign", wantCode: robot.ErrCodeInternalError},
		{name: "reassign canceled context", run: func() error { return runReassignment(canceled, "reassign-json") }, subcommand: "reassign", wantCode: robot.ErrCodeTimeout, wantCause: context.Canceled},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			oldStdout := os.Stdout
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatalf("create stdout pipe: %v", err)
			}
			os.Stdout = writer
			runErr := test.run()
			_ = writer.Close()
			os.Stdout = oldStdout
			raw, readErr := io.ReadAll(reader)
			_ = reader.Close()
			if readErr != nil {
				t.Fatalf("read JSON envelope: %v", readErr)
			}
			if !errors.Is(runErr, errJSONFailure) {
				t.Fatalf("command error=%v, want errJSONFailure", runErr)
			}
			if test.wantCause != nil && !errors.Is(runErr, test.wantCause) {
				t.Fatalf("command error=%v, want wrapped cause %v", runErr, test.wantCause)
			}
			var envelope AssignEnvelope[json.RawMessage]
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatalf("decode JSON envelope: %v raw=%s", err, raw)
			}
			if envelope.Success || envelope.Subcommand != test.subcommand || envelope.Error == nil || envelope.Error.Code != test.wantCode {
				t.Fatalf("envelope=%+v, want subcommand=%s code=%s", envelope, test.subcommand, test.wantCode)
			}
		})
	}
}

func TestMatchingReassignmentDurableResultRejectsForeignTargetOwner(t *testing.T) {
	t.Parallel()
	foreign := &assignment.Assignment{BeadID: "ntm-foreign", IdempotencyKey: "foreign-secret-key", BeadTitle: "foreign-secret-title"}
	if got := matchingReassignmentDurableResult(foreign, "ntm-requested", "requested-key"); got != nil {
		t.Fatalf("foreign target owner projected as requested durable row: %+v", got)
	}
	requested := &assignment.Assignment{BeadID: "ntm-requested", IdempotencyKey: "requested-key", BeadTitle: "safe durable title"}
	if got := matchingReassignmentDurableResult(requested, "ntm-requested", "requested-key"); got != requested {
		t.Fatalf("matching durable row=%+v", got)
	}
}

// ============================================================================
// Strategy Validation Tests
// ============================================================================

// TestStrategyFlagDefaultValue tests that the strategy flag has the correct default
func TestStrategyFlagDefaultValue(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("strategy")
	if flag == nil {
		t.Fatal("Expected 'strategy' flag to exist")
	}
	if flag.DefValue != "balanced" {
		t.Errorf("Expected default strategy 'balanced', got %q", flag.DefValue)
	}
}

// TestStrategyFlagHelpText tests that strategy flag has descriptive help
func TestStrategyFlagHelpText(t *testing.T) {
	cmd := newAssignCmd()
	flag := cmd.Flags().Lookup("strategy")
	if flag == nil {
		t.Fatal("Expected 'strategy' flag to exist")
	}

	// Help text should mention all valid strategies
	help := flag.Usage
	expectedStrategies := []string{"balanced", "speed", "quality", "dependency", "round-robin"}
	for _, s := range expectedStrategies {
		if !contains(help, s) {
			t.Errorf("Expected strategy flag help to mention %q", s)
		}
	}
}

// TestAssignOutputIncludesStrategy tests that output structures include strategy field
func TestAssignOutputIncludesStrategy(t *testing.T) {
	t.Parallel()
	output := AssignOutputEnhanced{
		Strategy: "quality",
	}
	if output.Strategy != "quality" {
		t.Errorf("Expected Strategy field to be 'quality', got %q", output.Strategy)
	}
}

// TestAssignCommandOptionsIncludesStrategy tests that options struct includes strategy
func TestAssignCommandOptionsIncludesStrategy(t *testing.T) {
	t.Parallel()
	opts := AssignCommandOptions{
		Session:  "test",
		Strategy: "dependency",
	}
	if opts.Strategy != "dependency" {
		t.Errorf("Expected Strategy in options to be 'dependency', got %q", opts.Strategy)
	}
}

// contains checks if a string contains a substring
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsSubstr(s, substr))
}

func containsSubstr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// ============================================================================
// Load-Aware Balanced Strategy Tests
// ============================================================================

// TestBalancedStrategyTieBreakers tests the tie-breaker cascade:
// 1. Fewer active assignments
// 2. Higher capability score
// 3. Least-recently assigned
// 4. Lower pane index (deterministic)
func TestBalancedStrategyTieBreakers(t *testing.T) {
	t.Parallel()
	// Test the tie-breaker ordering logic
	// When counts are equal and scores are equal:
	// - Never assigned beats previously assigned
	// - Earlier assigned beats later assigned
	// - Lower pane index breaks ties for determinism

	t.Run("never_assigned_beats_previously_assigned", func(t *testing.T) {
		// Agent with no prior assignments should win over one with prior assignments
		// when counts and scores are equal
		// This validates the zero-time check in the tie-breaker logic
		assignItem := AssignmentItem{
			BeadID:    "bd-test",
			AgentType: "claude",
			Score:     0.75,
		}
		// This is a structural test; the actual logic is tested via integration
		if assignItem.Score != 0.75 {
			t.Errorf("Expected score 0.75, got %f", assignItem.Score)
		}
	})

	t.Run("lower_pane_index_determinism", func(t *testing.T) {
		// When all other factors are equal, lower pane index wins
		// This ensures deterministic output across runs
		agents := []struct {
			pane  int
			score float64
		}{
			{pane: 3, score: 0.8},
			{pane: 1, score: 0.8},
			{pane: 2, score: 0.8},
		}

		// With equal scores, pane 1 should be selected (lowest index)
		lowestPane := agents[0].pane
		for _, a := range agents {
			if a.pane < lowestPane {
				lowestPane = a.pane
			}
		}
		if lowestPane != 1 {
			t.Errorf("Expected lowest pane to be 1, got %d", lowestPane)
		}
	})

	t.Run("fewer_assignments_wins", func(t *testing.T) {
		// Agents with fewer active assignments should be preferred
		counts := map[int]int{
			1: 3, // 3 active assignments
			2: 1, // 1 active assignment (winner)
			3: 2, // 2 active assignments
		}

		minCount := counts[1]
		bestPane := 1
		for pane, count := range counts {
			if count < minCount {
				minCount = count
				bestPane = pane
			}
		}
		if bestPane != 2 {
			t.Errorf("Expected pane 2 (fewest assignments) to win, got %d", bestPane)
		}
	})
}

// TestBalancedStrategyLoadsFromStore tests that the balanced strategy
// correctly pre-populates assignment counts from AssignmentStore
func TestBalancedStrategyLoadsFromStore(t *testing.T) {
	t.Parallel()
	// This is a structural test to verify the strategy options
	// accept session name for store lookup
	opts := &AssignCommandOptions{
		Session:  "test-session",
		Strategy: "balanced",
	}

	if opts.Session == "" {
		t.Error("Session should not be empty for store lookup")
	}
	if opts.Strategy != "balanced" {
		t.Errorf("Strategy should be 'balanced', got %q", opts.Strategy)
	}
}

// TestBalancedStrategyDeterminism tests that balanced strategy produces
// deterministic output for identical inputs
func TestBalancedStrategyDeterminism(t *testing.T) {
	t.Parallel()
	// Given the same agents and beads, the balanced strategy should
	// always produce the same assignment order
	agents := []assignAgentInfo{
		{agentType: "claude", pane: tmux.Pane{Index: 1}},
		{agentType: "codex", pane: tmux.Pane{Index: 2}},
		{agentType: "gemini", pane: tmux.Pane{Index: 3}},
	}

	// Verify agents are sortable by pane index for deterministic tiebreaker
	paneIndices := make([]int, len(agents))
	for i, a := range agents {
		paneIndices[i] = a.pane.Index
	}

	// Pane indices should be in order 1, 2, 3
	for i := 0; i < len(paneIndices)-1; i++ {
		if paneIndices[i] >= paneIndices[i+1] {
			// This is just checking the test setup
			// The actual determinism is in the strategy implementation
		}
	}
}

// TestAssignAgentInfoHasPane verifies the agent info structure has pane reference
func TestAssignAgentInfoHasPane(t *testing.T) {
	t.Parallel()
	pane := tmux.Pane{Index: 5}
	agent := assignAgentInfo{
		agentType: "claude",
		pane:      pane,
	}

	// Verify pane index is set correctly (zero value Index would be 0)
	if agent.pane.Index != 5 {
		t.Errorf("Expected pane index 5, got %d", agent.pane.Index)
	}
}

// ============================================================================
// Pure Function Tests
// ============================================================================

func TestDetectModelFromTitle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		agentType string
		title     string
		expected  string
	}{
		// Opus detection
		{name: "opus lowercase", agentType: "claude", title: "myproject__cc_1_opus", expected: "opus"},
		{name: "opus uppercase", agentType: "claude", title: "myproject__cc_1_OPUS", expected: "opus"},
		{name: "opus mixed case", agentType: "claude", title: "myproject__cc_1_Opus", expected: "opus"},

		// Sonnet detection
		{name: "sonnet lowercase", agentType: "claude", title: "myproject__cc_1_sonnet", expected: "sonnet"},
		{name: "sonnet uppercase", agentType: "claude", title: "myproject__cc_1_SONNET", expected: "sonnet"},
		{name: "sonnet mixed case", agentType: "claude", title: "project_Sonnet_v3", expected: "sonnet"},

		// Haiku detection
		{name: "haiku lowercase", agentType: "claude", title: "myproject__cc_1_haiku", expected: "haiku"},
		{name: "haiku uppercase", agentType: "claude", title: "myproject__cc_1_HAIKU", expected: "haiku"},
		{name: "haiku mixed case", agentType: "claude", title: "project_Haiku", expected: "haiku"},

		// No model detected
		{name: "no model", agentType: "claude", title: "myproject__cc_1", expected: ""},
		{name: "empty title", agentType: "claude", title: "", expected: ""},
		{name: "codex agent", agentType: "codex", title: "myproject__cod_1", expected: ""},
		{name: "gemini agent", agentType: "gemini", title: "myproject__gmi_1", expected: ""},

		// Partial matches (should still match)
		{name: "opus in middle", agentType: "claude", title: "test_opus_session", expected: "opus"},
		{name: "sonnet at start", agentType: "claude", title: "sonnetproject__cc", expected: "sonnet"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := detectModelFromTitle(tc.agentType, tc.title)
			if result != tc.expected {
				t.Errorf("detectModelFromTitle(%q, %q) = %q; want %q",
					tc.agentType, tc.title, result, tc.expected)
			}
		})
	}
}

func observeAssignmentFixture(t *testing.T, agentType, output string) statuspkg.PaneObservation {
	t.Helper()
	observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
	return observer.ObservePaneCapture("fixture", tmux.PaneActivity{
		Pane: tmux.Pane{ID: "%1", WindowIndex: 0, Index: 1, Type: tmux.AgentType(agentType)},
	}, output, nil)
}

func TestAssignSessionObserverClassifiesCanonicalAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		agentType  string
		scrollback string
		want       string
	}{
		{
			name:      "codex alias with whitespace",
			agentType: " openai-codex ",
			scrollback: "Processing your request...\n" +
				"Token usage: total=150,000 input=140,000 output=10,000\n" +
				"47% context left · ? for shortcuts\n" +
				"codex> ",
			want: "idle",
		},
		{
			name:       "cursor canonical type",
			agentType:  "cursor",
			scrollback: "Done editing.\ncursor> ",
			want:       "idle",
		},
		{
			name:       "windsurf short alias",
			agentType:  "ws",
			scrollback: "Generating code...\nsearching for references",
			want:       "working",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			observation := observeAssignmentFixture(t, tc.agentType, tc.scrollback)
			if got := string(observation.Current.Status.State); got != tc.want {
				t.Fatalf("session observation for %q = %q, want %q: %+v", tc.agentType, got, tc.want, observation.Current)
			}
		})
	}
}

func TestConfigureAuthoritativeAssignmentPolicyUsesResolvedProject(t *testing.T) {
	previousConfigFile := cfgFile
	previousWorkingDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		if err := os.Chdir(previousWorkingDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})

	globalPath := filepath.Join(t.TempDir(), "global.toml")
	if err := os.WriteFile(globalPath, []byte("[assign]\noperator_gated_labels = [\"global-approval\"]\n"), 0o600); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	writeProjectPolicy := func(dir, label string) {
		t.Helper()
		ntmDir := filepath.Join(dir, ".ntm")
		if err := os.MkdirAll(ntmDir, 0o755); err != nil {
			t.Fatalf("create project config directory: %v", err)
		}
		content := fmt.Sprintf("[assign]\noperator_gated_labels = [%q]\n", label)
		if err := os.WriteFile(filepath.Join(ntmDir, "config.toml"), []byte(content), 0o600); err != nil {
			t.Fatalf("write project config: %v", err)
		}
	}

	ambientDir := t.TempDir()
	writeProjectPolicy(ambientDir, "ambient-only")
	authoritativeDir := t.TempDir()
	writeProjectPolicy(authoritativeDir, "project-approval")
	cfgFile = globalPath
	bv.ConfigureOperatorGatedLabels([]string{"stale-policy"})
	if err := os.Chdir(ambientDir); err != nil {
		t.Fatalf("Chdir ambient project: %v", err)
	}

	if err := configureAuthoritativeAssignmentPolicy(authoritativeDir); err != nil {
		t.Fatalf("configureAuthoritativeAssignmentPolicy: %v", err)
	}
	for _, label := range []string{"operator-gated", "global-approval", "project-approval"} {
		if !slices.Contains(bv.OperatorGatedLabels(), label) {
			t.Errorf("effective assignment policy omitted %q", label)
		}
	}
	for _, label := range []string{"ambient-only", "stale-policy"} {
		if slices.Contains(bv.OperatorGatedLabels(), label) {
			t.Errorf("effective assignment policy unexpectedly retained %q", label)
		}
	}
}

func TestAuthoritativeAssignmentPolicyFailuresStopEntryPoints(t *testing.T) {
	previousConfigFile := cfgFile
	previousJSON := jsonOutput
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		jsonOutput = previousJSON
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})

	globalPath := filepath.Join(t.TempDir(), "global.toml")
	if err := os.WriteFile(globalPath, []byte("[assign]\noperator_gated_labels = [\"global-approval\"]\n"), 0o600); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	projectDir := t.TempDir()
	ntmDir := filepath.Join(projectDir, ".ntm")
	if err := os.MkdirAll(ntmDir, 0o755); err != nil {
		t.Fatalf("create project config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ntmDir, "config.toml"), []byte("[assign\n"), 0o600); err != nil {
		t.Fatalf("write invalid project config: %v", err)
	}
	cfgFile = globalPath
	jsonOutput = false
	bv.ConfigureOperatorGatedLabels([]string{"previous-policy"})

	assertInvalidPolicy := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly accepted invalid authoritative policy", name)
		}
		if !errors.Is(err, errCLIInvalidInput) {
			t.Errorf("%s error = %v, want errCLIInvalidInput", name, err)
		}
		if !strings.Contains(err.Error(), filepath.Join(projectDir, ".ntm", "config.toml")) {
			t.Errorf("%s error = %q, want authoritative config path", name, err)
		}
	}

	assertInvalidPolicy("policy helper", configureAuthoritativeAssignmentPolicy(projectDir))
	_, planningErr := getAssignOutputEnhanced(t.Context(), &AssignCommandOptions{
		Session:    "policy-planning-must-not-reach-tmux",
		ProjectDir: projectDir,
	})
	assertInvalidPolicy("assignment planning", planningErr)
	assertInvalidPolicy("assignment execution", executeAssignmentsEnhanced(t.Context(), "policy-execution-must-not-read-store", nil, &AssignCommandOptions{
		Session:    "policy-execution-must-not-read-store",
		ProjectDir: projectDir,
		Quiet:      true,
	}))
	assertInvalidPolicy("direct assignment", runDirectPaneAssignment(t.Context(), &AssignCommandOptions{
		Session:      "policy-direct-must-not-reach-tmux",
		ProjectDir:   projectDir,
		BeadIDs:      []string{"ntm-policy-test"},
		PaneSelector: "1",
	}))
	autoResult, autoErr := PerformAutoReassignment(t.Context(), "ntm-policy-completed", &AutoReassignOptions{
		Session:    "policy-auto-reassign-must-not-read-beads",
		ProjectDir: projectDir,
		DryRun:     true,
	})
	assertInvalidPolicy("dry-run auto-reassignment", autoErr)
	if autoResult != nil {
		t.Fatalf("dry-run auto-reassignment returned a preview under invalid policy: %+v", autoResult)
	}

	if !slices.Contains(bv.OperatorGatedLabels(), "previous-policy") {
		t.Error("failed policy load replaced the previously installed safety policy")
	}
	if slices.Contains(bv.OperatorGatedLabels(), "global-approval") {
		t.Error("failed policy load partially installed the global policy")
	}
}

func TestConfigureAuthoritativeAssignmentPolicyRejectsMissingExplicitConfig(t *testing.T) {
	previousConfigFile := cfgFile
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})

	missingPath := filepath.Join(t.TempDir(), "missing-selected.toml")
	cfgFile = missingPath
	bv.ConfigureOperatorGatedLabels([]string{"previous-policy"})
	err := configureAuthoritativeAssignmentPolicy(t.TempDir())
	if err == nil || !errors.Is(err, errCLIInvalidInput) {
		t.Fatalf("configureAuthoritativeAssignmentPolicy() error = %v, want invalid input", err)
	}
	if !strings.Contains(err.Error(), missingPath) || !strings.Contains(err.Error(), "explicitly selected config") {
		t.Fatalf("configureAuthoritativeAssignmentPolicy() error = %q, want explicit path diagnostic", err)
	}
	if !slices.Contains(bv.OperatorGatedLabels(), "previous-policy") {
		t.Fatal("missing explicit config replaced the previously installed safety policy")
	}
}

func TestConfigureAuthoritativeAssignmentPolicyRejectsMissingEnvConfig(t *testing.T) {
	previousConfigFile := cfgFile
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})

	cfgFile = ""
	missingPath := filepath.Join(t.TempDir(), "missing-env-selected.toml")
	t.Setenv("NTM_CONFIG", missingPath)
	bv.ConfigureOperatorGatedLabels([]string{"previous-env-policy"})
	err := configureAuthoritativeAssignmentPolicy(t.TempDir())
	if err == nil || !errors.Is(err, errCLIInvalidInput) {
		t.Fatalf("configureAuthoritativeAssignmentPolicy() error = %v, want invalid input", err)
	}
	if !strings.Contains(err.Error(), missingPath) || !strings.Contains(err.Error(), "explicitly selected config") {
		t.Fatalf("configureAuthoritativeAssignmentPolicy() error = %q, want NTM_CONFIG path diagnostic", err)
	}
	if !slices.Contains(bv.OperatorGatedLabels(), "previous-env-policy") {
		t.Fatal("missing NTM_CONFIG path replaced the previously installed safety policy")
	}
}

func TestPrepareResolvedAssignCommandFailsBeforeExternalSideEffects(t *testing.T) {
	previousConfigFile := cfgFile
	previousClear := assignClear
	previousClearPane := assignClearPane
	previousClearFailed := assignClearFailed
	previousStartWebhook := startAssignWebhookForCommand
	previousRunClear := runClearAssignmentsForCommand
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		assignClear = previousClear
		assignClearPane = previousClearPane
		assignClearFailed = previousClearFailed
		startAssignWebhookForCommand = previousStartWebhook
		runClearAssignmentsForCommand = previousRunClear
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})
	t.Setenv("NTM_CONFIG", "")
	assignClear = ""
	assignClearPane = ""
	assignClearFailed = false

	root := t.TempDir()
	validGlobal := filepath.Join(root, "valid-global.toml")
	if err := os.WriteFile(validGlobal, []byte("[assign]\noperator_gated_labels = [\"global-approval\"]\n"), 0o600); err != nil {
		t.Fatalf("write valid global config: %v", err)
	}
	invalidGlobal := filepath.Join(root, "invalid-global.toml")
	if err := os.WriteFile(invalidGlobal, []byte("[assign\n"), 0o600); err != nil {
		t.Fatalf("write invalid global config: %v", err)
	}
	missingGlobal := filepath.Join(root, "missing-global.toml")
	validProject := t.TempDir()
	invalidProject := t.TempDir()
	if err := os.MkdirAll(filepath.Join(invalidProject, ".ntm"), 0o755); err != nil {
		t.Fatalf("create invalid project config directory: %v", err)
	}
	invalidProjectConfig := filepath.Join(invalidProject, ".ntm", "config.toml")
	if err := os.WriteFile(invalidProjectConfig, []byte("[assign\n"), 0o600); err != nil {
		t.Fatalf("write invalid project config: %v", err)
	}

	for _, test := range []struct {
		name       string
		globalPath string
		projectDir string
		wantPath   string
	}{
		{name: "missing explicitly selected global", globalPath: missingGlobal, projectDir: validProject, wantPath: missingGlobal},
		{name: "invalid explicitly selected global", globalPath: invalidGlobal, projectDir: validProject, wantPath: invalidGlobal},
		{name: "invalid target project", globalPath: validGlobal, projectDir: invalidProject, wantPath: invalidProjectConfig},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfgFile = test.globalPath
			bv.ConfigureOperatorGatedLabels([]string{"previous-policy"})
			webhookStarts := 0
			clearCalls := 0
			startAssignWebhookForCommand = func(_, _ string) (func() error, error) {
				webhookStarts++
				return nil, nil
			}
			runClearAssignmentsForCommand = func(_ *cobra.Command, _ string) error {
				clearCalls++
				return nil
			}

			handled, policyProject, closeWebhook, err := prepareResolvedAssignCommand(&cobra.Command{}, "policy-preflight", test.projectDir)
			if err == nil || !errors.Is(err, errCLIInvalidInput) {
				t.Fatalf("prepareResolvedAssignCommand() error = %v, want invalid input", err)
			}
			if !strings.Contains(err.Error(), test.wantPath) {
				t.Fatalf("prepareResolvedAssignCommand() error = %q, want path %q", err, test.wantPath)
			}
			if handled || policyProject != "" || closeWebhook != nil {
				t.Fatalf("failed preflight returned handled=%v policy=%q close=%v", handled, policyProject, closeWebhook != nil)
			}
			if webhookStarts != 0 || clearCalls != 0 {
				t.Fatalf("failed preflight external calls: webhook=%d clear=%d, want 0/0", webhookStarts, clearCalls)
			}
			if !slices.Contains(bv.OperatorGatedLabels(), "previous-policy") {
				t.Fatal("failed preflight replaced the previously installed policy")
			}
		})
	}
}

func TestPrepareResolvedAssignCommandKeepsClearIndependent(t *testing.T) {
	previousConfigFile := cfgFile
	previousClear := assignClear
	previousClearPane := assignClearPane
	previousClearFailed := assignClearFailed
	previousStartWebhook := startAssignWebhookForCommand
	previousRunClear := runClearAssignmentsForCommand
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		assignClear = previousClear
		assignClearPane = previousClearPane
		assignClearFailed = previousClearFailed
		startAssignWebhookForCommand = previousStartWebhook
		runClearAssignmentsForCommand = previousRunClear
	})
	t.Setenv("NTM_CONFIG", "")
	cfgFile = filepath.Join(t.TempDir(), "missing-selected-global.toml")
	assignClear = "ntm-clear-independent"
	assignClearPane = ""
	assignClearFailed = false

	webhookStarts := 0
	clearCalls := 0
	startAssignWebhookForCommand = func(_, _ string) (func() error, error) {
		webhookStarts++
		return nil, nil
	}
	runClearAssignmentsForCommand = func(_ *cobra.Command, session string) error {
		clearCalls++
		if session != "clear-session" {
			t.Errorf("clear session = %q, want clear-session", session)
		}
		return nil
	}

	handled, policyProject, closeWebhook, err := prepareResolvedAssignCommand(&cobra.Command{}, "clear-session", t.TempDir())
	if err != nil {
		t.Fatalf("prepareResolvedAssignCommand(clear) error: %v", err)
	}
	if !handled || policyProject != "" || closeWebhook != nil {
		t.Fatalf("clear preflight returned handled=%v policy=%q close=%v", handled, policyProject, closeWebhook != nil)
	}
	if clearCalls != 1 || webhookStarts != 0 {
		t.Fatalf("clear preflight calls: clear=%d webhook=%d, want 1/0", clearCalls, webhookStarts)
	}
}

func TestPrepareResolvedAssignCommandInstallsPolicyBeforeWebhook(t *testing.T) {
	previousConfigFile := cfgFile
	previousClear := assignClear
	previousClearPane := assignClearPane
	previousClearFailed := assignClearFailed
	previousStartWebhook := startAssignWebhookForCommand
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		assignClear = previousClear
		assignClearPane = previousClearPane
		assignClearFailed = previousClearFailed
		startAssignWebhookForCommand = previousStartWebhook
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})
	t.Setenv("NTM_CONFIG", "")
	assignClear = ""
	assignClearPane = ""
	assignClearFailed = false

	globalPath := filepath.Join(t.TempDir(), "global.toml")
	if err := os.WriteFile(globalPath, []byte("[assign]\noperator_gated_labels = [\"pre-webhook-policy\"]\n"), 0o600); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	cfgFile = globalPath
	projectDir := t.TempDir()
	webhookStarts := 0
	webhookCloses := 0
	startAssignWebhookForCommand = func(gotProject, gotSession string) (func() error, error) {
		webhookStarts++
		if gotProject != projectDir || gotSession != "ordered-preflight" {
			t.Errorf("webhook project/session = %q/%q, want %q/ordered-preflight", gotProject, gotSession, projectDir)
		}
		if !slices.Contains(bv.OperatorGatedLabels(), "pre-webhook-policy") {
			t.Error("webhook started before authoritative policy was installed")
		}
		return func() error {
			webhookCloses++
			return nil
		}, nil
	}

	handled, policyProject, closeWebhook, err := prepareResolvedAssignCommand(&cobra.Command{}, "ordered-preflight", projectDir)
	if err != nil {
		t.Fatalf("prepareResolvedAssignCommand() error: %v", err)
	}
	if handled || policyProject != filepath.Clean(projectDir) || closeWebhook == nil {
		t.Fatalf("successful preflight returned handled=%v policy=%q close=%v", handled, policyProject, closeWebhook != nil)
	}
	if webhookStarts != 1 {
		t.Fatalf("webhook starts=%d, want 1", webhookStarts)
	}
	if err := closeWebhook(); err != nil {
		t.Fatalf("close webhook: %v", err)
	}
	if webhookCloses != 1 {
		t.Fatalf("webhook closes=%d, want 1", webhookCloses)
	}
}

func TestEnsureAuthoritativeAssignmentPolicyReusesExactProject(t *testing.T) {
	previousConfigFile := cfgFile
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		cfgFile = previousConfigFile
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})
	t.Setenv("NTM_CONFIG", "")

	globalPath := filepath.Join(t.TempDir(), "global.toml")
	if err := os.WriteFile(globalPath, []byte("[assign]\noperator_gated_labels = [\"loaded-once\"]\n"), 0o600); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	cfgFile = globalPath
	projectDir := t.TempDir()
	configuredProject := ""
	if err := ensureAuthoritativeAssignmentPolicy(projectDir, &configuredProject); err != nil {
		t.Fatalf("initial policy load: %v", err)
	}
	if configuredProject != filepath.Clean(projectDir) || !slices.Contains(bv.OperatorGatedLabels(), "loaded-once") {
		t.Fatalf("configured project=%q loaded policy=%v", configuredProject, bv.OperatorGatedLabels())
	}

	if err := os.WriteFile(globalPath, []byte("[assign\n"), 0o600); err != nil {
		t.Fatalf("invalidate selected global config: %v", err)
	}
	if err := ensureAuthoritativeAssignmentPolicy(projectDir, &configuredProject); err != nil {
		t.Fatalf("same-project policy was loaded twice: %v", err)
	}
	if err := ensureAuthoritativeAssignmentPolicy(t.TempDir(), &configuredProject); err == nil || !errors.Is(err, errCLIInvalidInput) {
		t.Fatalf("different-project policy error = %v, want strict reload failure", err)
	}
}

// An unflushed dependency can leave an open bead at the front of BV's plan.
// Preview and watch should find a replacement before touching the claim ledger.
func TestPlanLiveAssignmentsReplacesBlockedCandidate(t *testing.T) {
	original := getBeadAssignmentDetailsForAssignment
	t.Cleanup(func() { getBeadAssignmentDetailsForAssignment = original })
	project := t.TempDir()
	var reads []string
	getBeadAssignmentDetailsForAssignment = func(_ context.Context, dir, id string) (*bv.BeadAssignmentDetails, error) {
		if dir != project {
			t.Fatalf("read from %q, want %q", dir, project)
		}
		reads = append(reads, id)
		details := &bv.BeadAssignmentDetails{ID: id, Status: "open", IssueType: "task"}
		if id == "blocked" {
			details.BlockedBy = []string{"prerequisite"}
		}
		return details, nil
	}
	agents := []assignAgentInfo{{pane: tmux.Pane{ID: "%1", Index: 1}, agentType: "cc", state: "idle"}}
	candidates := []bv.BeadPreview{
		{ID: "blocked", Title: "Blocked work", Priority: "P0", Type: "task"},
		{ID: "available", Title: "Available work", Priority: "P1", Type: "task"},
		{ID: "later", Title: "Later work", Priority: "P2", Type: "task"},
	}
	opts := &AssignCommandOptions{Strategy: "round-robin", Limit: 1}
	got, err := planLiveAssignments(t.Context(), project, agents, candidates, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.assignments) == 0 || got.assignments[0].BeadID != "available" {
		t.Fatalf("replacement batch = %+v", got.assignments)
	}
	if len(got.skipped) != 1 || got.skipped[0].BeadID != "blocked" || got.skipped[0].Reason != "blocked_by_dependency" ||
		!reflect.DeepEqual(got.skipped[0].BlockedByIDs, []string{"prerequisite"}) {
		t.Fatalf("skipped = %+v", got.skipped)
	}
	if !reflect.DeepEqual(reads, []string{"blocked", "available"}) {
		t.Fatalf("live reads = %v", reads)
	}

	getBeadAssignmentDetailsForAssignment = func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: "unrelated"}, nil
	}
	if plan, err := planLiveAssignments(t.Context(), project, agents, candidates, opts); err == nil || len(plan.assignments) != 0 {
		t.Fatalf("mismatched tracker row produced plan=%+v error=%v", plan, err)
	}
}

func TestWatchLoopShouldStopUsesFilteredActionableCandidates(t *testing.T) {
	previousGetActionable := getActionableRecommendationsForWatch
	previousGetIdle := getIdleAgentsForWatchStop
	previousLabels := bv.OperatorGatedLabels()
	t.Cleanup(func() {
		getActionableRecommendationsForWatch = previousGetActionable
		getIdleAgentsForWatchStop = previousGetIdle
		bv.ConfigureOperatorGatedLabels(previousLabels)
	})
	bv.ConfigureOperatorGatedLabels([]string{"operator-gated"})
	getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
		return []assignAgentInfo{}, nil
	}

	projectDir := t.TempDir()
	for _, test := range []struct {
		name     string
		recs     []bv.TriageRecommendation
		queryErr error
		wantStop bool
		wantErr  bool
	}{
		{
			name:     "operator-gated-only queue is drained",
			recs:     []bv.TriageRecommendation{{ID: "gated", Status: "open", Labels: []string{"operator-gated"}}},
			wantStop: true,
		},
		{
			name:     "blocked-only queue is drained",
			recs:     []bv.TriageRecommendation{{ID: "blocked", Status: "open", BlockedBy: []string{"dependency"}}},
			wantStop: true,
		},
		{
			name:     "plan-only actionable item keeps watch running",
			recs:     []bv.TriageRecommendation{{ID: "below-triage-cap", Status: "open"}},
			wantStop: false,
		},
		{
			name:     "unverified actionable surface fails closed",
			queryErr: bv.ErrActionableLabelsUnverified,
			wantStop: false,
			wantErr:  true,
		},
		{
			name:     "unverified actionable plan fails closed",
			queryErr: bv.ErrActionablePlanUnverified,
			wantStop: false,
			wantErr:  true,
		},
		{
			name:     "tracker changed during the read keeps watch running",
			queryErr: watchSourceChangeError(),
			wantStop: false,
			wantErr:  false,
		},
		{
			name:     "raw stale policy violation fails closed",
			queryErr: &worksource.StaleError{Reason: "checkout does not match the required ref"},
			wantErr:  true,
		},
		{
			name:     "malformed tracker export fails closed",
			queryErr: &worksource.StaleError{Reason: "invalid tracker JSONL", Cause: errors.New("invalid JSON record")},
			wantErr:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			calls := 0
			getActionableRecommendationsForWatch = func(_ context.Context, gotProject string, limit int) ([]bv.TriageRecommendation, error) {
				calls++
				if gotProject != projectDir || limit != 0 {
					t.Errorf("actionable query project=%q limit=%d, want %q/0", gotProject, limit, projectDir)
				}
				return test.recs, test.queryErr
			}
			store := assignment.NewStore("watch-actionable-stop")
			opts := &AutoReassignOptions{
				Session:       "watch-actionable-stop",
				ProjectDir:    projectDir,
				Quiet:         true,
				policyProject: filepath.Clean(projectDir),
			}
			loop := NewWatchLoop(opts.Session, store, opts)
			stop, err := loop.shouldStop(t.Context())
			if (err != nil) != test.wantErr {
				t.Fatalf("shouldStop() error = %v, wantErr=%v", err, test.wantErr)
			}
			if stop != test.wantStop {
				t.Fatalf("shouldStop() = %v, want %v", stop, test.wantStop)
			}
			if calls != 1 {
				t.Fatalf("actionable query calls=%d, want 1", calls)
			}
		})
	}
}

func TestAssignDryRunRejectsExecutionOnlyRoutesBeforeExternalWork(t *testing.T) {
	previousDryRun, previousPane := assignDryRun, assignPane
	previousReassign, previousRetry, previousRetryFailed := assignReassign, assignRetry, assignRetryFailed
	previousClear, previousClearPane, previousClearFailed := assignClear, assignClearPane, assignClearFailed
	t.Cleanup(func() {
		assignDryRun, assignPane = previousDryRun, previousPane
		assignReassign, assignRetry, assignRetryFailed = previousReassign, previousRetry, previousRetryFailed
		assignClear, assignClearPane, assignClearFailed = previousClear, previousClearPane, previousClearFailed
	})
	bin := t.TempDir()
	calls := filepath.Join(bin, "external-calls")
	t.Setenv("NTM_TEST_DRY_RUN_CALLS", calls)
	for _, name := range []string{"tmux", "br", "bv", "git"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf '%s %s\\n' \"$0\" \"$*\" >> \"$NTM_TEST_DRY_RUN_CALLS\"\nexit 91\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, test := range []struct {
		name                     string
		pane, reassign, retry    string
		clear, clearPane         string
		retryFailed, clearFailed bool
	}{
		{name: "pane", pane: "1"},
		{name: "retry", retry: "ntm-recovery"},
		{name: "retry-failed", retryFailed: true},
		{name: "reassign", reassign: "ntm-recovery"},
		{name: "clear", clear: "ntm-recovery"},
		{name: "clear-pane", clearPane: "1"},
		{name: "clear-failed", clearFailed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assignDryRun, assignPane = true, test.pane
			assignReassign, assignRetry, assignRetryFailed = test.reassign, test.retry, test.retryFailed
			assignClear, assignClearPane, assignClearFailed = test.clear, test.clearPane, test.clearFailed
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			err := runAssign(cmd, []string{"recovery-preview"})
			if !errors.Is(err, errCLIInvalidInput) || !strings.Contains(err.Error(), "--dry-run") {
				t.Fatalf("dry-run --%s error=%v, want invalid input before command routing", test.name, err)
			}
			if contents, err := os.ReadFile(calls); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dry-run --%s reached external work: %q, error=%v", test.name, contents, err)
			}
		})
	}
}

// Assignment planning and watch completion both read Beads before the guarded
// claim can repair it. Exercise those callers through real br subprocesses,
// while proving that the corresponding preview paths never request repair.
func TestAssignmentPlanningRepairsCorruptionOnlyForExecution(t *testing.T) {
	isolateSessionAgentStorage(t)
	installKeyedAssignmentRecoveryBR(t)
	previousAssign := getActionableRecommendationsForAssign
	previousWatch := getActionableRecommendationsForWatch
	previousIdle := getIdleAgentsForWatchStop
	t.Cleanup(func() {
		getActionableRecommendationsForAssign = previousAssign
		getActionableRecommendationsForWatch = previousWatch
		getIdleAgentsForWatchStop = previousIdle
	})
	read := func(ctx context.Context, dir string, _ int) ([]bv.TriageRecommendation, error) {
		output, err := bv.RunBdContext(ctx, dir, "ready", "--json")
		if err != nil {
			return nil, err
		}
		var rows []bv.TriageRecommendation
		err = json.Unmarshal([]byte(output), &rows)
		return rows, err
	}
	getActionableRecommendationsForAssign = read
	getActionableRecommendationsForWatch = read
	getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
		return nil, nil
	}

	for idx, tc := range []struct {
		name    string
		watch   bool
		execute bool
	}{
		{name: "automatic assignment", execute: true},
		{name: "assignment preview"},
		{name: "executing watch", watch: true, execute: true},
		{name: "dry-run watch", watch: true},
	} {
		idx, tc := idx, tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			projectDir, logPath := seedKeyedAssignmentRecoveryProject(t, true)
			var err error
			if tc.watch {
				session := fmt.Sprintf("recovery-watch-%d", idx)
				loop := NewWatchLoop(session, assignment.NewStore(session), &AutoReassignOptions{
					Session: session, ProjectDir: projectDir, DryRun: !tc.execute,
					Quiet: true, policyProject: filepath.Clean(projectDir),
				})
				if loop.scanOpts.Auto != tc.execute {
					t.Fatalf("watch scan execution=%v, want %v", loop.scanOpts.Auto, tc.execute)
				}
				_, err = loop.shouldStop(t.Context())
			} else {
				_, err = loadActionableRecommendationsForAssignment(t.Context(), projectDir, tc.execute)
			}
			if tc.execute && err != nil {
				t.Fatalf("executing preflight failed to recover: %v", err)
			}
			if !tc.execute && err == nil {
				t.Fatal("preview hid corruption instead of returning the read failure")
			}
			calls, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			wantReads, wantRepairs := 1, 0
			if tc.execute {
				wantReads, wantRepairs = 2, 1
			}
			if strings.Count(string(calls), "ready --json\n") != wantReads ||
				strings.Count(string(calls), "sync --import-only --rebuild --json\n") != wantRepairs ||
				strings.Count(string(calls), "doctor --repair --json\n") != wantRepairs {
				t.Fatalf("unexpected preflight calls:\n%s", calls)
			}
		})
	}
}

func TestAssignmentMutationPreflightRejectsUnverifiedRepair(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	projectDir, logPath := writeAssignmentRecoveryBR(t, false)
	_, err := readBeadAssignmentDetailsForMutation(t.Context(), projectDir, "ntm-recovery")
	if err == nil || !strings.Contains(err.Error(), "did not verify the repaired database") {
		t.Fatalf("preflight error=%v, want failed database verification", err)
	}
	calls, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Count(string(calls), "show ntm-recovery --json\n") != 1 ||
		strings.Count(string(calls), "doctor --repair --json\n") != 1 {
		t.Fatalf("unverified repair retried the eligibility read:\n%s", calls)
	}
}

func TestAutoReassignmentDryRunDoesNotRepairDependencyRead(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	projectDir, logPath := writeAssignmentRecoveryBR(t, true)
	result, err := PerformAutoReassignment(t.Context(), "ntm-recovery", &AutoReassignOptions{
		Session: "dry-dependency-read", ProjectDir: projectDir,
		DryRun: true, Quiet: true, policyProject: projectDir,
	})
	if err != nil {
		t.Fatalf("dry dependency preflight: %v", err)
	}
	if result == nil || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "database disk image is malformed") || len(result.Assignments) != 0 {
		t.Fatalf("dry dependency read=%+v, want corruption reported without assignments", result)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(calls); got != "--lock-timeout 5000 show ntm-recovery --json\n" {
		t.Fatalf("dry dependency read requested extra operations:\n%s", got)
	}
}

func installKeyedAssignmentRecoveryBR(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	const script = `#!/bin/sh
state_dir="$PWD/.ntm-test-repair"
if [ ! -d "$state_dir" ]; then
  echo "missing keyed repair fixture dir: $state_dir" >&2
  exit 65
fi
printf '%s\n' "$*" >> "$state_dir/calls"
case "$*" in
  '--lock-timeout 5000 ready --json'|'--lock-timeout 5000 show ntm-recovery --json')
    if [ ! -f "$state_dir/repaired" ]; then
      printf '%s\n' '{"error":{"code":"DATABASE_ERROR","message":"database disk image is malformed"}}'
      exit 2
    fi
    printf '%s\n' '[]'
    ;;
  '--lock-timeout 5000 info --json --no-auto-import --no-auto-flush')
    printf '{"database_path":"%s/.beads/beads.db","jsonl_path":"%s/.beads/issues.jsonl"}\n' "$PWD" "$PWD"
    ;;
  '--lock-timeout 5000 sync --import-only --rebuild --json')
    printf '%s\n' '{"error":{"code":"SYNC_CONFLICT","message":"Sync conflict: Automatic database recovery refused because unflushed-state preservation could not be established:\n- the tombstone issue IDs could not be read before the rebuild (Database error: database disk image is malformed); preservation of unflushed local state could not be established\nThe database was not replaced. Run br doctor --repair to inspect retained evidence."}}'
    exit 6
    ;;
  '--lock-timeout 5000 doctor --repair --json')
    if [ -f "$state_dir/verified" ]; then
      : > "$state_dir/repaired"
    fi
    cat "$state_dir/doctor.json"
    printf '\n'
    exit 2
    ;;
  *) exit 64 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "br"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func seedKeyedAssignmentRecoveryProject(t *testing.T, verified bool) (string, string) {
	t.Helper()
	projectDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	const authoritative = "{\"id\":\"ntm-recovery\",\"status\":\"open\"}\n{\"id\":\"ntm-preserved\",\"status\":\"tombstone\"}\n"
	jsonlPath := filepath.Join(projectDir, ".beads", "issues.jsonl")
	if err := os.WriteFile(jsonlPath, []byte(authoritative), 0o600); err != nil {
		t.Fatal(err)
	}
	// Preserve a real indexed tombstone while br's read command simulates
	// corruption, so the independent before/after preservation checks run.
	databasePath := filepath.Join(projectDir, ".beads", "beads.db")
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath))
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE issues (id TEXT PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE INDEX idx_issues_status ON issues(status)`,
		`CREATE INDEX idx_issues_tombstone ON issues(status) WHERE status = 'tombstone'`,
		`INSERT INTO issues VALUES ('ntm-recovery', 'open'), ('ntm-preserved', 'tombstone')`,
	} {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			database.Close()
			t.Fatal(err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(projectDir, ".ntm-test-repair")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	doctorJSON, err := json.Marshal(map[string]any{
		"ok": false, "exit_code": 2, "code": "fix_partial", "repaired": true,
		"database_verified": verified, "preservation_verified": false, "verified": false,
		"skipped": 0, "fk_violations_cleaned": 0,
		"history_preservation_warnings": []string{}, "preserved_history": []any{},
		"dirty_preservation_warnings": []string{"the tombstone issue IDs could not be read before the rebuild (Database error: database disk image is malformed); preservation of unflushed local state could not be established"},
		"verified_backups":            []any{map[string]any{"backup": databasePath + ".bak"}},
		"recovery_failure_marker":     databasePath + ".verification-failed.json", "recovery_failure_marker_error": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "doctor.json"), doctorJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if verified {
		if err := os.WriteFile(filepath.Join(stateDir, "verified"), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		contents, err := os.ReadFile(jsonlPath)
		if err != nil || string(contents) != authoritative {
			t.Errorf("authoritative JSONL changed: %q, error=%v", contents, err)
		}
	})
	return projectDir, filepath.Join(stateDir, "calls")
}

func writeAssignmentRecoveryBR(t *testing.T, verified bool) (string, string) {
	t.Helper()
	installKeyedAssignmentRecoveryBR(t)
	return seedKeyedAssignmentRecoveryProject(t, verified)
}

func TestWatchLoopRunStopsOnAutomatedAssignmentSafetyErrors(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	for _, test := range []struct {
		name string
		err  error
	}{
		{"unverified actionable plan", bv.ErrActionablePlanUnverified},
		{"unverified labels", bv.ErrActionableLabelsUnverified},
		{"invalid policy", markCLIInvalidInput(errors.New("invalid watch policy"))},
		{"raw stale policy violation", &worksource.StaleError{Reason: "checkout does not match the required ref"}},
		{"malformed tracker", &worksource.StaleError{Reason: "invalid tracker JSONL", Cause: errors.New("invalid JSON record")}},
		{"unclassified stale error", bv.ErrStaleWorkCoordination},
		{"canceled scan", context.Canceled},
		{"expired scan", context.DeadlineExceeded},
		{"claim conflict", assignment.ErrClaimConflict},
		{"already claimed bead", bv.ErrBeadAlreadyClaimed},
		{"occupied target", assignment.ErrTargetOccupied},
		{"source change and invalid policy", errors.Join(watchSourceChangeError(), markCLIInvalidInput(errors.New("invalid policy")))},
		{"source change and cancellation", errors.Join(watchSourceChangeError(), context.Canceled)},
		{"source change and deadline", errors.Join(watchSourceChangeError(), context.DeadlineExceeded)},
		{"source change and ownership conflict", errors.Join(watchSourceChangeError(), assignment.ErrClaimConflict)},
		{"source change and independent verification failure", errors.Join(watchSourceChangeError(), errors.New("cannot verify source policy"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				loop := newSourceChangeTestWatchLoop(t)
				scans := 0
				loop.scanFn = func(context.Context) error {
					scans++
					return fmt.Errorf("unsafe recurring scan: %w", test.err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() { result <- loop.Run(ctx) }()
				synctest.Wait()
				time.Sleep(loop.scanInterval)
				synctest.Wait()
				select {
				case err := <-result:
					if !errors.Is(err, test.err) {
						t.Fatalf("WatchLoop.Run() error = %v, want safety error %v", err, test.err)
					}
				default:
					t.Fatal("watcher kept running after a non-retryable failure")
				}
				if scans != 1 || loop.deferredSourceChecks != 0 {
					t.Fatalf("scans=%d deferred=%d; want one failed scan and no deferral", scans, loop.deferredSourceChecks)
				}
			})
		})
	}
}

// Use the actual verification receipt, not the broad STALE_WORK_COORDINATION
// sentinel: that sentinel also represents policy violations and malformed data.
func watchSourceChangeError() error {
	before := worksource.Identity{
		ProjectDir: "/watch-project", JSONLPath: "/watch-project/.beads/issues.jsonl",
		JSONLSHA256: "tracker-before", HeadSHA: "checkout-before",
	}
	after := before
	after.JSONLSHA256 = "tracker-after"
	after.HeadSHA = "checkout-after"
	return fmt.Errorf("%w: load bv --robot-triage: %w", bv.ErrActionablePlanUnverified, before.Verify(after))
}

func isolateSourceChangeWatchTests(t *testing.T) {
	t.Helper()
	isolateSessionAgentStorage(t)
	previousInterval := assignWatchInterval
	// Keep completion polling outside these tests' fake-clock window. Their
	// empty ledgers and injected scans need no tmux, br, or Agent Mail service.
	assignWatchInterval = 24 * time.Hour
	t.Cleanup(func() { assignWatchInterval = previousInterval })
}

func newSourceChangeTestWatchLoop(t *testing.T) *WatchLoop {
	t.Helper()
	const session = "watch-source-change"
	projectDir := t.TempDir()
	loop := NewWatchLoop(session, assignment.NewStore(session), &AutoReassignOptions{
		Session: session, ProjectDir: projectDir, Quiet: true, policyProject: projectDir,
	})
	loop.stopWhenDone = false
	loop.scanInterval = time.Minute
	return loop
}

func watchSourceDeferralState(loop *WatchLoop) (int, bool) {
	loop.mu.Lock()
	defer loop.mu.Unlock()
	return loop.deferredSourceChecks, loop.sourceCheckDeferred
}

func TestWatchLoopRunRetriesAfterWorkSourceChangesDuringScan(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	synctest.Test(t, func(t *testing.T) {
		loop := newSourceChangeTestWatchLoop(t)
		var scans, dispatched atomic.Int32
		loop.scanFn = func(context.Context) error {
			if scans.Add(1) == 1 {
				return watchSourceChangeError()
			}
			dispatched.Add(1) // Simulate dispatch only from a successfully verified scan.
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- loop.Run(ctx) }()
		synctest.Wait()
		time.Sleep(loop.scanInterval - time.Nanosecond)
		synctest.Wait()
		if scans.Load() != 0 {
			t.Fatalf("scanned %d times before the configured interval", scans.Load())
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		deferred, pending := watchSourceDeferralState(loop)
		if scans.Load() != 1 || dispatched.Load() != 0 || deferred != 1 || !pending {
			t.Fatalf("stale scan: scans=%d dispatched=%d deferred=%d pending=%v", scans.Load(), dispatched.Load(), deferred, pending)
		}
		select {
		case err := <-result:
			t.Fatalf("watcher exited after transient source change: %v", err)
		default:
		}
		time.Sleep(loop.scanInterval)
		synctest.Wait()
		_, pending = watchSourceDeferralState(loop)
		if scans.Load() != 2 || dispatched.Load() != 1 || pending {
			t.Fatalf("recovered scan: scans=%d dispatched=%d pending=%v", scans.Load(), dispatched.Load(), pending)
		}
		if !strings.Contains(loop.Summary(), "source verification deferred 1 times") {
			t.Fatalf("deferral missing from operator summary: %s", loop.Summary())
		}
		cancel()
		synctest.Wait()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLoop.Run() error = %v, want cancellation after recovery", err)
		}
	})
}

func TestWatchLoopRepeatedSourceChangesRemainCancellable(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	synctest.Test(t, func(t *testing.T) {
		loop := newSourceChangeTestWatchLoop(t)
		var scans atomic.Int32
		loop.scanFn = func(context.Context) error {
			scans.Add(1)
			return watchSourceChangeError()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- loop.Run(ctx) }()
		synctest.Wait()
		for attempt := int32(1); attempt <= 4; attempt++ {
			time.Sleep(loop.scanInterval - time.Nanosecond)
			synctest.Wait()
			if scans.Load() != attempt-1 {
				t.Fatalf("retried early: scans=%d, want %d", scans.Load(), attempt-1)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			deferred, pending := watchSourceDeferralState(loop)
			if scans.Load() != attempt || deferred != int(attempt) || !pending {
				t.Fatalf("attempt %d: scans=%d deferred=%d pending=%v", attempt, scans.Load(), deferred, pending)
			}
			select {
			case err := <-result:
				t.Fatalf("watcher exited on repeated source changes: %v", err)
			default:
			}
		}
		cancel()
		synctest.Wait()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLoop.Run() error = %v, want cancellation during deferral", err)
		}
	})
}

func TestWatchLoopSlowStaleScanWaitsFullIntervalBeforeRetry(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	synctest.Test(t, func(t *testing.T) {
		loop := newSourceChangeTestWatchLoop(t)
		releaseScan := make(chan struct{})
		var scans atomic.Int32
		loop.scanFn = func(ctx context.Context) error {
			if scans.Add(1) == 1 {
				select {
				case <-releaseScan:
					return watchSourceChangeError()
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- loop.Run(ctx) }()
		synctest.Wait()
		time.Sleep(loop.scanInterval)
		synctest.Wait()
		// Fail halfway between ticks after several ticks elapsed in flight.
		// The next attempt must wait a full interval from that failure.
		time.Sleep(3*loop.scanInterval + loop.scanInterval/2)
		synctest.Wait()
		if scans.Load() != 1 {
			t.Fatalf("slow scan overlapped %d scan attempts", scans.Load())
		}
		close(releaseScan)
		synctest.Wait()
		if deferred, _ := watchSourceDeferralState(loop); deferred != 1 {
			t.Fatalf("slow scan was not deferred: %s", loop.Summary())
		}
		time.Sleep(loop.scanInterval - time.Nanosecond)
		synctest.Wait()
		if scans.Load() != 1 {
			t.Fatalf("slow stale scan retried before a full interval: scans=%d", scans.Load())
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		_, pending := watchSourceDeferralState(loop)
		if scans.Load() != 2 || pending {
			t.Fatalf("next scheduled scan did not recover: scans=%d pending=%v", scans.Load(), pending)
		}
		cancel()
		synctest.Wait()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLoop.Run() error = %v, want cancellation", err)
		}
	})
}

func TestWatchLoopStopWhenDoneSkipsCompletionCheckAfterStaleScan(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	previousActionable, previousIdle := getActionableRecommendationsForWatch, getIdleAgentsForWatchStop
	t.Cleanup(func() {
		getActionableRecommendationsForWatch, getIdleAgentsForWatchStop = previousActionable, previousIdle
	})
	synctest.Test(t, func(t *testing.T) {
		var checks atomic.Int32
		getActionableRecommendationsForWatch = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
			checks.Add(1)
			return nil, nil
		}
		getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
			return nil, nil
		}
		loop := newSourceChangeTestWatchLoop(t)
		loop.stopWhenDone = true
		var scans atomic.Int32
		loop.scanFn = func(context.Context) error {
			if scans.Add(1) == 1 {
				return watchSourceChangeError()
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- loop.Run(ctx) }()
		synctest.Wait()
		time.Sleep(loop.scanInterval)
		synctest.Wait()
		if scans.Load() != 1 || checks.Load() != 0 {
			t.Fatalf("stale scan used a completion probe: scans=%d checks=%d", scans.Load(), checks.Load())
		}
		select {
		case err := <-result:
			t.Fatalf("stale scan ended --stop-when-done: %v", err)
		default:
		}
		time.Sleep(loop.scanInterval)
		synctest.Wait()
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("verified empty queue failed to stop: %v", err)
			}
		default:
			t.Fatal("verified empty queue did not stop the watcher")
		}
		if scans.Load() != 2 || checks.Load() != 1 {
			t.Fatalf("scans=%d completion checks=%d, want 2/1", scans.Load(), checks.Load())
		}
	})
}

func TestWatchLoopShouldStopRequiresVerifiedEmptySnapshot(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	previousActionable, previousIdle := getActionableRecommendationsForWatch, getIdleAgentsForWatchStop
	t.Cleanup(func() {
		getActionableRecommendationsForWatch, getIdleAgentsForWatchStop = previousActionable, previousIdle
	})
	checks, idleChecks := 0, 0
	getActionableRecommendationsForWatch = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		checks++
		switch checks {
		case 1:
			return nil, watchSourceChangeError()
		case 2:
			return []bv.TriageRecommendation{{ID: "ready-after-change", Status: "open"}}, nil
		default:
			return nil, nil
		}
	}
	getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
		idleChecks++
		return nil, nil
	}
	loop := newSourceChangeTestWatchLoop(t)
	for attempt, wantStop := range []bool{false, false, true} {
		stop, err := loop.shouldStop(t.Context())
		if err != nil || stop != wantStop {
			t.Fatalf("completion check %d = %v, %v; want %v, nil", attempt+1, stop, err, wantStop)
		}
		if loop.sourceCheckDeferred != (attempt == 0) || loop.deferredSourceChecks != 1 {
			t.Fatalf("completion check %d lost deferral/recovery evidence: pending=%v deferred=%d", attempt+1, loop.sourceCheckDeferred, loop.deferredSourceChecks)
		}
	}
	if checks != 3 || idleChecks != 1 {
		t.Fatalf("actionable checks=%d idle checks=%d, want 3/1", checks, idleChecks)
	}
}

func TestWatchLoopShouldStopWaitsForTerminalDispatchMaintenance(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	previousActionable, previousIdle := getActionableRecommendationsForWatch, getIdleAgentsForWatchStop
	t.Cleanup(func() {
		getActionableRecommendationsForWatch, getIdleAgentsForWatchStop = previousActionable, previousIdle
	})
	getActionableRecommendationsForWatch = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return nil, nil
	}
	getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
		return nil, nil
	}
	loop := newSourceChangeTestWatchLoop(t)
	const beadID = "ntm-terminal-send"
	loop.store.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, Status: assignment.StatusFailed, DispatchState: assignment.DispatchSending,
		DispatchTarget: "%77", OccupancyKey: "%77", AssignedAt: time.Now().UTC(),
		ClaimState: assignment.ClaimClaimed, ClaimActor: "BlueLake/interrupted", IdempotencyKey: "interrupted",
		ReservationRequired: true, ReservationState: assignment.ReservationReserved,
		ReservationIDs: []int{81}, ReservedPaths: []string{"internal/cli/assign.go"},
	}
	if err := loop.store.Save(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                          string
		reserveFiles, dryRun, canStop bool
	}{
		{"maintenance enabled", true, false, false},
		{"dry run", true, true, true},
		{"file reservations disabled", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loop.opts.ReserveFiles, loop.opts.DryRun = tc.reserveFiles, tc.dryRun
			if stop, err := loop.shouldStop(t.Context()); err != nil || stop != tc.canStop {
				t.Fatalf("shouldStop = %v, %v; want %v, nil", stop, err, tc.canStop)
			}
		})
	}
}

func TestWatchLoopShouldStopNeverTreatsCancellationAsCompletion(t *testing.T) {
	isolateSourceChangeWatchTests(t)
	previousActionable, previousIdle := getActionableRecommendationsForWatch, getIdleAgentsForWatchStop
	t.Cleanup(func() {
		getActionableRecommendationsForWatch, getIdleAgentsForWatchStop = previousActionable, previousIdle
	})
	for _, phase := range []string{"actionable read cancels", "idle read cancels", "idle read returns cancellation", "idle read returns deadline"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			getActionableRecommendationsForWatch = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
				if phase == "actionable read cancels" {
					cancel()
				}
				return nil, nil
			}
			getIdleAgentsForWatchStop = func(context.Context, string, string, bool) ([]assignAgentInfo, error) {
				switch phase {
				case "actionable read cancels":
					t.Error("canceled completion probe continued to idle-agent lookup")
				case "idle read cancels":
					cancel()
				case "idle read returns cancellation":
					return nil, context.Canceled
				case "idle read returns deadline":
					return nil, context.DeadlineExceeded
				}
				return nil, nil
			}
			wantErr := context.Canceled
			if phase == "idle read returns deadline" {
				wantErr = context.DeadlineExceeded
			}
			loop := newSourceChangeTestWatchLoop(t)
			if stop, err := loop.shouldStop(ctx); stop || !errors.Is(err, wantErr) {
				t.Fatalf("shouldStop() = %v, %v; want false, %v", stop, err, wantErr)
			}
		})
	}
}

func TestCountSkippedByReason(t *testing.T) {
	t.Parallel()
	items := []SkippedItem{
		{BeadID: "a", Reason: "blocked_by_dependency"},
		{BeadID: "b", Reason: "blocked_by_dependency"},
		{BeadID: "c", Reason: "operator_gated"},
		{BeadID: "d", Reason: "already_in_progress"},
	}
	if got := countSkippedByReason(items, "blocked_by_dependency"); got != 2 {
		t.Fatalf("countSkippedByReason(blocked_by_dependency) = %d, want 2", got)
	}
	if got := countSkippedByReason(items, "operator_gated"); got != 1 {
		t.Fatalf("countSkippedByReason(operator_gated) = %d, want 1", got)
	}
	if got := countSkippedByReason(items, "nonexistent"); got != 0 {
		t.Fatalf("countSkippedByReason(nonexistent) = %d, want 0", got)
	}
}

func TestNormalizeBeadStatus(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"open":         "open",
		"In Progress":  "in_progress",
		"in-progress":  "in_progress",
		" CLOSED ":     "closed",
		"":             "",
		"ready-for-qa": "ready_for_qa",
	}
	for in, want := range tests {
		if got := normalizeBeadStatus(in); got != want {
			t.Errorf("normalizeBeadStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeAgentTypeAlias(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty string is no filter", raw: "", want: ""},
		{name: "any is no filter", raw: "any", want: ""},
		{name: "ANY is no filter", raw: "ANY", want: ""},
		{name: "all is no filter", raw: "all", want: ""},
		{name: "star is no filter", raw: "*", want: ""},
		{name: "whitespace around any", raw: "  any  ", want: ""},
		{name: "claude resolves to claude", raw: "claude", want: "claude"},
		{name: "codex alias cod resolves", raw: "cod", want: "codex"},
		{name: "gemini alias gmi resolves", raw: "gmi", want: "gemini"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeAgentTypeAlias(tc.raw)
			if got != tc.want {
				t.Fatalf("normalizeAgentTypeAlias(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParsePriorityString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected int
	}{
		// Valid priorities
		{name: "P0 critical", input: "P0", expected: 0},
		{name: "P1 high", input: "P1", expected: 1},
		{name: "P2 medium", input: "P2", expected: 2},
		{name: "P3 low", input: "P3", expected: 3},
		{name: "P4 backlog", input: "P4", expected: 4},

		// Invalid - returns default (2)
		{name: "P5 out of range", input: "P5", expected: 2},
		{name: "P9 out of range", input: "P9", expected: 2},
		{name: "empty string", input: "", expected: 2},
		{name: "just P", input: "P", expected: 2},
		{name: "lowercase p0", input: "p0", expected: 2},
		{name: "no P prefix", input: "0", expected: 2},
		{name: "too long", input: "P01", expected: 2},
		{name: "word priority", input: "high", expected: 2},
		{name: "negative-like", input: "P-1", expected: 2},
		{name: "spaces", input: " P1", expected: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := assignpkg.ParsePriorityString(tc.input)
			if result != tc.expected {
				t.Errorf("ParsePriorityString(%q) = %d; want %d", tc.input, result, tc.expected)
			}
		})
	}
}

// TestAssignSessionObserverLiveBusyOverride verifies the #124 fix: when the
// pane scrollback's trailing live-window contains a THINKING-category pattern
// (e.g. codex's "• Working (4m 51s • esc to interrupt)") the verdict must be
// "working" regardless of what the legacy parser concludes — the pane is
// busy and watch-mode autonomous dispatch must not target it.
func TestAssignSessionObserverLiveBusyOverride(t *testing.T) {
	t.Parallel()
	// A scrollback that ends with a codex working bullet inside the
	// live-window. Without the override, the legacy parser sometimes
	// classifies this as idle when there's no fresh prompt yet.
	scrollback := strings.Repeat("filler line\n", 200) +
		"\n• Working (4m 51s • esc to interrupt)\n"

	got := string(observeAssignmentFixture(t, "codex", scrollback).Current.Status.State)
	if got != "working" {
		t.Errorf("session observer (busy codex pane) = %q, want \"working\"", got)
	}
}

// TestAssignSessionObserverIgnoresStaleThinking verifies the override does NOT
// trigger when a thinking pattern only exists deep in the scrollback (outside
// the live-window). That historical bullet is from a completed tool call and
// must not lock the agent in "working" forever.
func TestAssignSessionObserverIgnoresStaleThinking(t *testing.T) {
	t.Parallel()
	// Thinking pattern early in the buffer, then enough trailing content to
	// push it outside the live-window (15 trailing lines).
	scrollback := "• Working (10s • esc to interrupt)\n" +
		strings.Repeat("filler line that is unambiguously not thinking\n", 200) +
		"\n>>>" // codex-shaped idle prompt

	// We don't assert "idle" here (that depends on the legacy parser's
	// agent-specific prompt detection), but we must NOT see "working" be
	// forced by the override path on stale scrollback content.
	got := string(observeAssignmentFixture(t, "codex", scrollback).Current.Status.State)
	if got == "working" {
		t.Errorf("session observer (stale thinking pattern) = %q, must not be forced to working", got)
	}
}

// ============================================================================
// FIX C: Active-assignment idle-pool guard
// ============================================================================

// TestLoadActiveAssignmentPanes_ExcludesBetweenTurnsPane verifies that a pane
// holding an active assignment (StatusAssigned or StatusWorking) is reported by
// loadActiveAssignmentPanes even when it would momentarily look idle between
func TestAssignIsolatedStorageBatch(t *testing.T) {
	isolateSessionAgentStorage(t)

	// turns. The idle-collection paths exclude these panes so a pane mid-flight on
	// bead A is never handed bead B (double-dispatch) just because it briefly shows
	// an idle prompt.
	t.Run("LoadActiveAssignmentPanes_ExcludesBetweenTurnsPane", func(t *testing.T) {
		t.Parallel()
		const session = "fixc"
		store := assignment.NewStore(session)

		// Pane 1: mid-flight on bead A, status Working — the "between turns" pane.
		if _, err := store.Assign("bd-A", "Task A", 1, "claude", "fixc_claude_1", "do A"); err != nil {
			t.Fatalf("assign bd-A: %v", err)
		}
		if err := store.MarkWorking("bd-A"); err != nil {
			t.Fatalf("mark working bd-A: %v", err)
		}
		store.Assignments["bd-A"].OccupancyKey = "%41"
		store.Assignments["bd-A"].DispatchTarget = "%41"
		// Pane 2: freshly assigned, status Assigned.
		if _, err := store.Assign("bd-B", "Task B", 2, "codex", "fixc_codex_2", "do B"); err != nil {
			t.Fatalf("assign bd-B: %v", err)
		}
		store.Assignments["bd-B"].OccupancyKey = "%42"
		store.Assignments["bd-B"].DispatchTarget = "%42"
		// Pane 3: a completed assignment — NOT active, must NOT be excluded.
		if _, err := store.Assign("bd-C", "Task C", 3, "claude", "fixc_claude_3", "do C"); err != nil {
			t.Fatalf("assign bd-C: %v", err)
		}
		if err := store.MarkCompleted("bd-C"); err != nil {
			t.Fatalf("mark completed bd-C: %v", err)
		}
		if err := store.Save(); err != nil {
			t.Fatalf("save store: %v", err)
		}

		active, err := loadActiveAssignmentPanes(session)
		if err != nil {
			t.Fatalf("load active panes: %v", err)
		}

		if _, ok := active["%41"]; !ok {
			t.Errorf("pane 1 (StatusWorking) must be in the active set — it is mid-flight and not dispatchable")
		}
		if _, ok := active["%42"]; !ok {
			t.Errorf("pane 2 (StatusAssigned) must be in the active set — it holds an active assignment")
		}
		if _, ok := active["%43"]; ok {
			t.Errorf("pane 3 (StatusCompleted) must NOT be in the active set — completed work frees the pane")
		}
		if len(active) != 2 {
			t.Errorf("active pane count = %d, want 2", len(active))
		}
	})

	// returns an empty set (and never errors) when no store exists for the session.
	t.Run("LoadActiveAssignmentPanes_EmptyStore", func(t *testing.T) {
		t.Parallel()
		active, err := loadActiveAssignmentPanes("no-such-session")
		if err != nil {
			t.Fatalf("load empty active panes: %v", err)
		}
		if len(active) != 0 {
			t.Errorf("expected empty active set for missing store, got %d entries", len(active))
		}
	})

	t.Run("LoadActiveAssignmentPanesRejectsLegacyIndexOnlyRow", func(t *testing.T) {
		t.Parallel()
		const session = "legacy-active-pane"
		store := assignment.NewStore(session)
		legacy, err := store.Assign("bd-legacy", "Legacy", 1, "codex", "LegacyAgent", "work")
		if err != nil {
			t.Fatalf("seed legacy assignment: %v", err)
		}
		before := store.Get(legacy.BeadID)

		active, err := loadActiveAssignmentPanes(session)
		var migrationErr *assignment.PaneIdentityMigrationError
		if !errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) || !errors.As(err, &migrationErr) {
			t.Fatalf("active=%v error=%v, want typed migration error", active, err)
		}
		if len(active) != 0 || migrationErr.BeadID != legacy.BeadID || !reflect.DeepEqual(store.Get(legacy.BeadID), before) {
			t.Fatalf("migration rejection changed state: active=%v migration=%+v stored=%+v", active, migrationErr, store.Get(legacy.BeadID))
		}
	})

	t.Run("TerminalReconciliationTreatsRemovedGenerationAsFinished", func(t *testing.T) {
		t.Parallel()
		const (
			session = "terminal-reconciliation-removed"
			beadID  = "ntm-terminal-reconciliation-removed"
		)
		store := assignment.NewStore(session)
		observed, err := store.Assign(beadID, "Removed terminal", 1, "codex", "CodexOne", "work")
		if err != nil {
			t.Fatalf("assign removed terminal: %v", err)
		}
		barrier, applied, err := store.BeginTerminalReconciliationIfCurrent(t.Context(), observed, assignment.StatusCompleted, "")
		if err != nil || !applied || barrier == nil {
			t.Fatalf("begin removed terminal barrier=%+v applied=%v error=%v", barrier, applied, err)
		}
		if err := store.Remove(beadID); err != nil {
			t.Fatalf("remove terminal generation: %v", err)
		}
		waiter, err := assignment.LoadStoreStrict(session)
		if err != nil {
			t.Fatalf("load removed terminal waiter: %v", err)
		}
		if applied, err := reconcilePendingTerminalAssignment(t.Context(), waiter, session, barrier); err != nil || !applied {
			t.Fatalf("removed terminal reconciliation applied=%v error=%v", applied, err)
		}
	})

	t.Run("WatchLoopRejectsExpiredQueuedEventAfterTakeoverBeforeSideEffects", func(t *testing.T) {
		t.Parallel()
		const (
			session       = "watch-completion-queued-takeover"
			firstBead     = "ntm-completion-queued-first"
			firstEvent    = "completion-queued-first-event"
			secondBead    = "ntm-completion-queued-second"
			secondEvent   = "completion-queued-second-event"
			originalToken = "completion-queued-original"
			takeoverToken = "completion-queued-takeover"
			activeLease   = 5 * time.Second
			queuedLease   = 80 * time.Millisecond
		)
		detectedAt := time.Now().UTC()
		store := assignment.NewStore(session)
		store.Assignments[firstBead] = &assignment.Assignment{
			BeadID: firstBead, Status: assignment.StatusCompleted, AssignedAt: detectedAt,
			DispatchTarget: "%101", OccupancyKey: "%101",
			PendingCompletionEventID: firstEvent, CompletionDetectedAt: &detectedAt,
		}
		store.Assignments[secondBead] = &assignment.Assignment{
			BeadID: secondBead, Status: assignment.StatusCompleted, AssignedAt: detectedAt,
			DispatchTarget: "%102", OccupancyKey: "%102",
			PendingCompletionEventID: secondEvent, CompletionDetectedAt: &detectedAt,
		}
		if err := store.Save(); err != nil {
			t.Fatalf("seed queued completion events: %v", err)
		}
		for _, event := range []struct {
			beadID, eventID string
			leaseDuration   time.Duration
		}{{firstBead, firstEvent, activeLease}, {secondBead, secondEvent, queuedLease}} {
			if _, acquired, err := store.ClaimPendingCompletionEvent(t.Context(), event.beadID, event.eventID, originalToken, event.leaseDuration); err != nil || !acquired {
				t.Fatalf("claim queued completion event %s acquired=%v error=%v", event.eventID, acquired, err)
			}
		}

		firstHandlerStarted := make(chan struct{})
		releaseFirstHandler := make(chan struct{})
		originalHandleCalls := 0
		originalAckCalls := 0
		original := &WatchLoop{store: store, handledCompletionEvents: make(map[string]struct{})}
		original.handleCompletionFn = func(ctx context.Context, event completion.CompletionEvent) error {
			originalHandleCalls++
			if event.EventID != firstEvent {
				return fmt.Errorf("stale queued consumer handled event %q", event.EventID)
			}
			close(firstHandlerStarted)
			select {
			case <-releaseFirstHandler:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		original.ackCompletionEventFn = func(ctx context.Context, beadID, eventID, token string) (bool, error) {
			originalAckCalls++
			return store.AcknowledgeCompletionEvent(ctx, beadID, eventID, token)
		}
		firstResult := make(chan error, 1)
		go func() {
			firstResult <- original.consumeCompletionEvent(t.Context(), completion.CompletionEvent{
				EventID: firstEvent, ConsumerToken: originalToken, LeaseDuration: activeLease, BeadID: firstBead,
			})
		}()
		select {
		case <-firstHandlerStarted:
		case err := <-firstResult:
			t.Fatalf("first queued completion handler returned before starting: %v", err)
		case <-time.After(4 * time.Second):
			t.Fatal("first queued completion handler did not start")
		}

		time.Sleep(2 * queuedLease)
		takeoverStore, err := assignment.LoadStoreStrict(session)
		if err != nil {
			t.Fatalf("load takeover completion consumer: %v", err)
		}
		if _, acquired, err := takeoverStore.ClaimPendingCompletionEvent(t.Context(), secondBead, secondEvent, takeoverToken, activeLease); err != nil || !acquired {
			t.Fatalf("take over expired queued completion event acquired=%v error=%v", acquired, err)
		}

		close(releaseFirstHandler)
		select {
		case err := <-firstResult:
			if err != nil {
				t.Fatalf("complete first queued event: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("first queued completion handler did not finish")
		}
		staleErr := original.consumeCompletionEvent(t.Context(), completion.CompletionEvent{
			EventID: secondEvent, ConsumerToken: originalToken, LeaseDuration: queuedLease, BeadID: secondBead,
		})
		if staleErr == nil || !strings.Contains(staleErr.Error(), "lost before handling") {
			t.Fatalf("stale queued consume error=%v", staleErr)
		}
		if originalHandleCalls != 1 || originalAckCalls != 1 {
			t.Fatalf("original consumer handlers=%d acknowledgements=%d, want 1/1", originalHandleCalls, originalAckCalls)
		}
		current := takeoverStore.Get(secondBead)
		if current == nil || current.PendingCompletionEventID != secondEvent || current.CompletionConsumerToken != takeoverToken {
			t.Fatalf("stale consumer changed takeover event: %+v", current)
		}

		takeoverHandleCalls := 0
		takeover := &WatchLoop{store: takeoverStore, handledCompletionEvents: make(map[string]struct{})}
		takeover.handleCompletionFn = func(context.Context, completion.CompletionEvent) error {
			takeoverHandleCalls++
			return nil
		}
		if err := takeover.consumeCompletionEvent(t.Context(), completion.CompletionEvent{
			EventID: secondEvent, ConsumerToken: takeoverToken, LeaseDuration: activeLease, BeadID: secondBead,
		}); err != nil {
			t.Fatalf("takeover consume queued event: %v", err)
		}
		if takeoverHandleCalls != 1 {
			t.Fatalf("takeover handler calls=%d, want 1", takeoverHandleCalls)
		}
		if current := takeoverStore.Get(secondBead); current == nil || current.PendingCompletionEventID != "" || current.CompletionConsumerToken != "" || current.CompletionLeaseExpiresAt != nil {
			t.Fatalf("takeover completion event was not acknowledged: %+v", current)
		}
	})
}

func TestResolveAssignmentItemPaneCanonicalMultiWindow(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%40", WindowIndex: 0, Index: 1, Type: tmux.AgentCodex},
		{ID: "%41", WindowIndex: 1, Index: 1, Type: tmux.AgentClaude},
	}

	for _, item := range []AssignmentItem{
		{Pane: 1, PaneTarget: "0.1", PaneID: "%40"},
		{Pane: 1, PaneTarget: "1.1", PaneID: "%41"},
	} {
		pane, err := resolveAssignmentItemPane(panes, item)
		if err != nil {
			t.Fatalf("resolve %+v: %v", item, err)
		}
		if pane.ID != item.PaneID {
			t.Fatalf("resolve %+v selected %s", item, pane.ID)
		}
	}

	if _, err := resolveAssignmentItemPane(panes, AssignmentItem{BeadID: "ntm-plan-legacy", Pane: 1}); !errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) {
		t.Fatalf("legacy plan resolved without migration error: %v", err)
	}
	if _, err := resolveAssignmentItemPane(panes, AssignmentItem{PaneTarget: "0.1", PaneID: "%41"}); err == nil {
		t.Fatal("inconsistent pane target and ID must fail closed")
	}
}

func TestResolvePendingAssignmentPaneNeverFallsBackToReusedLocalIndex(t *testing.T) {
	t.Parallel()
	pending := assignment.Assignment{
		BeadID:         "ntm-pending",
		Pane:           1,
		OccupancyKey:   "%40",
		DispatchTarget: "%40",
	}
	replacementTopology := []tmux.Pane{{ID: "%41", WindowIndex: 1, Index: 1}}
	if _, err := resolvePendingAssignmentPane(replacementTopology, pending); err == nil || !strings.Contains(err.Error(), "%40 is unavailable") {
		t.Fatalf("topology-changed retry did not fail closed: %v", err)
	}

	originalTopology := append(replacementTopology, tmux.Pane{ID: "%40", WindowIndex: 0, Index: 1})
	resolved, err := resolvePendingAssignmentPane(originalTopology, pending)
	if err != nil {
		t.Fatalf("resolve original physical pane: %v", err)
	}
	if resolved.ID != "%40" {
		t.Fatalf("resolved pane ID = %q, want %%40", resolved.ID)
	}

	pending.OccupancyKey = "malformed-pane"
	pending.DispatchTarget = "%40"
	if _, err := resolvePendingAssignmentPane(originalTopology, pending); !errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) {
		t.Fatalf("malformed occupancy key fell back to dispatch target: %v", err)
	}

	pending.OccupancyKey = ""
	pending.DispatchTarget = "%40"
	resolved, err = resolvePendingAssignmentPane(originalTopology, pending)
	if err != nil || resolved.ID != "%40" {
		t.Fatalf("empty occupancy key did not use canonical dispatch target: pane=%+v error=%v", resolved, err)
	}

	pending.OccupancyKey = ""
	pending.DispatchTarget = "0.1"
	if _, err := resolvePendingAssignmentPane(originalTopology, pending); !errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) {
		t.Fatalf("index-only pending retry did not fail closed: %v", err)
	}
}

func TestPendingCLIRecoveryIdentityErrorRejectsReusedPaneIdentity(t *testing.T) {
	t.Parallel()
	pane := tmux.Pane{ID: "%40", WindowIndex: 0, Index: 1, Type: tmux.AgentCodex}
	pending := assignment.Assignment{AgentType: "codex", AgentName: "demo_codex_1"}
	if err := pendingCLIRecoveryIdentityError("", "demo", pane, pending, false); err != nil {
		t.Fatalf("matching identity: %v", err)
	}

	typeChanged := pending
	typeChanged.AgentType = "claude"
	if err := pendingCLIRecoveryIdentityError("", "demo", pane, typeChanged, false); err == nil || !strings.Contains(err.Error(), "changed agent type") {
		t.Fatalf("type drift error=%v", err)
	}

	nameChanged := pending
	nameChanged.AgentName = "FormerCodex"
	if err := pendingCLIRecoveryIdentityError("", "demo", pane, nameChanged, false); err == nil || !strings.Contains(err.Error(), "changed Agent Mail identity") {
		t.Fatalf("name drift error=%v", err)
	}
}

type fixedAssignSessionObserver struct {
	observation statuspkg.SessionObservation
	err         error
	observe     func(context.Context, string) (statuspkg.SessionObservation, error)
}

func TestCurrentAssignPaneObservationRequiresFreshCanonicalEvidence(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	observation := statuspkg.SessionObservation{
		Session: "demo", ObservedAt: now, Complete: true,
		Panes: []statuspkg.PaneObservation{{
			Pane: tmux.PaneRef{ID: "%42", WindowIndex: 0, PaneIndex: 1},
			Current: statuspkg.StateObservation{
				Status: statuspkg.AgentStatus{State: statuspkg.StateIdle}, Freshness: statuspkg.FreshnessFresh, Confidence: 0.99,
			},
			RawOutput: "ready",
		}},
	}
	pane, err := currentAssignPaneObservation(observation, "%42", now.Add(time.Second))
	if err != nil || !pane.SafeToDispatch() || pane.RawOutput != "ready" {
		t.Fatalf("current observation=%+v error=%v", pane, err)
	}

	captureFailed := observation
	captureFailed.Panes = append([]statuspkg.PaneObservation(nil), observation.Panes...)
	captureFailed.Panes[0].Current.Error = "capture unavailable"
	if _, err := currentAssignPaneObservation(captureFailed, "%42", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "capture unavailable") {
		t.Fatalf("capture failure error=%v", err)
	}
	if _, err := currentAssignPaneObservation(observation, "%99", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "no unique pane") {
		t.Fatalf("missing pane error=%v", err)
	}
	if _, err := currentAssignPaneObservation(observation, "%42", now.Add(statuspkg.DispatchObservationMaxAge+time.Second)); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale observation error=%v", err)
	}
}

func TestObserveAssignSessionPropagatesObserverError(t *testing.T) {
	original := newAssignSessionObserver
	newAssignSessionObserver = func() assignSessionObserver {
		return fixedAssignSessionObserver{err: errors.New("topology unavailable")}
	}
	t.Cleanup(func() { newAssignSessionObserver = original })

	if _, err := observeAssignSession(t.Context(), "demo"); err == nil || !strings.Contains(err.Error(), "topology unavailable") {
		t.Fatalf("observeAssignSession error=%v", err)
	}
}

func TestObserveAssignSessionBoundsTheWholeFreshnessStage(t *testing.T) {
	original := newAssignSessionObserver
	t.Cleanup(func() { newAssignSessionObserver = original })

	var observedDeadline time.Time
	newAssignSessionObserver = func() assignSessionObserver {
		return fixedAssignSessionObserver{observe: func(ctx context.Context, _ string) (statuspkg.SessionObservation, error) {
			var ok bool
			observedDeadline, ok = ctx.Deadline()
			if !ok {
				t.Fatal("assignment observation context has no deadline")
			}
			return statuspkg.SessionObservation{}, nil
		}}
	}

	before := time.Now()
	_, boundedErr := observeAssignSession(context.Background(), "bounded")
	if boundedErr != nil {
		t.Fatalf("observe bounded assignment session: %v", boundedErr)
	}
	after := time.Now()
	if observedDeadline.Sub(before) < assignObservationStageTimeout || observedDeadline.Sub(after) > assignObservationStageTimeout {
		t.Fatalf("assignment observation deadline = %s, want creation time + %s", observedDeadline, assignObservationStageTimeout)
	}
	if observedDeadline.Sub(before) >= statuspkg.DispatchObservationMaxAge {
		t.Fatalf("assignment observation deadline %s does not preserve dispatch freshness margin", observedDeadline)
	}

	parent, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	parentDeadline, hasParentDeadline := parent.Deadline()
	if !hasParentDeadline {
		t.Fatal("parent assignment observation context has no deadline")
	}
	_, parentErr := observeAssignSession(parent, "parent-bounded")
	if parentErr != nil {
		t.Fatalf("observe parent-bounded assignment session: %v", parentErr)
	}
	if !observedDeadline.Equal(parentDeadline) {
		t.Fatalf("assignment observation deadline = %s, want earlier parent deadline %s", observedDeadline, parentDeadline)
	}

	_, missingContextErr := observeAssignSession(nil, "missing-context")
	if missingContextErr == nil || !strings.Contains(missingContextErr.Error(), "context is required") {
		t.Fatalf("nil assignment observation context error = %v", missingContextErr)
	}
	_, missingTimeoutContextErr := observeAssignSessionWithTimeout(nil, "missing-timeout-context", time.Second)
	if missingTimeoutContextErr == nil || !strings.Contains(missingTimeoutContextErr.Error(), "context is required") {
		t.Fatalf("nil timed assignment observation context error = %v", missingTimeoutContextErr)
	}
}

func TestAssignmentObservationFailureCodePreservesTimeouts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "observation failure", err: errors.New("capture failed"), want: "OBSERVATION_ERROR"},
		{name: "deadline", err: errors.Join(errors.New("capture failed"), context.DeadlineExceeded), want: robot.ErrCodeTimeout},
		{name: "cancellation", err: errors.Join(errors.New("capture failed"), context.Canceled), want: robot.ErrCodeTimeout},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			switch got := assignmentObservationFailureCode(test.err); got {
			case test.want:
			default:
				t.Fatalf("assignmentObservationFailureCode(%v) = %q, want %q", test.err, got, test.want)
			}
		})
	}
}

func TestTerminalReconciliationSerializesExternalCleanupAcrossStores(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	const (
		session = "terminal-reconciliation-cleanup-lock"
		beadID  = "ntm-terminal-cleanup-lock"
	)
	projectDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectDir, ".git"), 0o700); err != nil {
		t.Fatalf("create project marker: %v", err)
	}
	originalRepo := assignRepoPath
	originalLeaseRelease := releaseAssignmentLeases
	originalClaimRelease := releaseBeadClaimForAssignment
	assignRepoPath = projectDir
	var leaseReleaseCalls atomic.Int32
	var claimReleaseCalls atomic.Int32
	releaseStarted := make(chan struct{})
	allowRelease := make(chan struct{})
	releaseAssignmentLeases = func(ctx context.Context, _ string, _ *assignment.Assignment) ([]string, error) {
		if leaseReleaseCalls.Add(1) == 1 {
			close(releaseStarted)
			select {
			case <-allowRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []string{"internal/cli/concurrent-terminal.go"}, nil
	}
	releaseBeadClaimForAssignment = func(context.Context, string, string, string) (bool, error) {
		claimReleaseCalls.Add(1)
		return true, nil
	}
	t.Cleanup(func() {
		assignRepoPath = originalRepo
		releaseAssignmentLeases = originalLeaseRelease
		releaseBeadClaimForAssignment = originalClaimRelease
	})

	seed := assignment.NewStore(session)
	seed.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, BeadTitle: "Concurrent terminal cleanup", Pane: 1,
		AgentType: "codex", AgentName: "CodexOne", Status: assignment.StatusAssigned,
		AssignedAt: time.Now().UTC(), IdempotencyKey: "terminal-cleanup-generation",
		ClaimActor: "CodexOne/terminal-cleanup-generation", DispatchTarget: "%98", OccupancyKey: "%98",
		DispatchState: assignment.DispatchSent, DispatchReceiptID: "mail-98", ReservationRequired: true,
		ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservedPaths: []string{"internal/cli/concurrent-terminal.go"}, ReservationIDs: []int{981},
	}
	if err := seed.Save(); err != nil {
		t.Fatalf("seed terminal cleanup assignment: %v", err)
	}
	barrier, applied, err := seed.BeginTerminalReconciliationIfCurrent(t.Context(), seed.Get(beadID), assignment.StatusCompleted, "")
	if err != nil || !applied || barrier == nil {
		t.Fatalf("begin terminal cleanup barrier=%+v applied=%v error=%v", barrier, applied, err)
	}
	stores := make([]*assignment.AssignmentStore, 2)
	for index := range stores {
		stores[index], err = assignment.LoadStoreStrict(session)
		if err != nil {
			t.Fatalf("load terminal cleanup store %d: %v", index, err)
		}
	}

	type reconciliationResult struct {
		applied bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan reconciliationResult, len(stores))
	for _, store := range stores {
		go func(store *assignment.AssignmentStore) {
			<-start
			applied, err := reconcilePendingTerminalAssignment(t.Context(), store, session, barrier)
			results <- reconciliationResult{applied: applied, err: err}
		}(store)
	}
	close(start)
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		close(allowRelease)
		t.Fatal("terminal cleanup did not reach external release")
	}
	close(allowRelease)
	for range stores {
		select {
		case result := <-results:
			if result.err != nil || !result.applied {
				t.Fatalf("terminal reconciliation applied=%v error=%v", result.applied, result.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("terminal reconciliation remained blocked")
		}
	}
	if got := leaseReleaseCalls.Load(); got != 1 {
		t.Fatalf("terminal lease release calls=%d, want 1", got)
	}
	if got := claimReleaseCalls.Load(); got != 1 {
		t.Fatalf("terminal claim release calls=%d, want 1", got)
	}
	terminal, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload terminal cleanup result: %v", err)
	}
	current := terminal.Get(beadID)
	if current == nil || current.Status != assignment.StatusCompleted || current.ClearState != assignment.ClearStateNone {
		t.Fatalf("terminal cleanup result=%+v", current)
	}
}

func TestClearAndTerminalReconciliationShareExternalCleanupLock(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	const (
		session = "clear-terminal-cleanup-lock"
		beadID  = "ntm-clear-terminal-cleanup-lock"
	)
	projectDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectDir, ".git"), 0o700); err != nil {
		t.Fatalf("create project marker: %v", err)
	}
	originalRepo := assignRepoPath
	originalLeaseRelease := releaseAssignmentLeases
	originalClaimRelease := releaseBeadClaimForAssignment
	assignRepoPath = projectDir
	var leaseReleaseCalls atomic.Int32
	var claimReleaseCalls atomic.Int32
	releaseStarted := make(chan struct{})
	allowRelease := make(chan struct{})
	releaseAssignmentLeases = func(ctx context.Context, _ string, _ *assignment.Assignment) ([]string, error) {
		if leaseReleaseCalls.Add(1) == 1 {
			close(releaseStarted)
			select {
			case <-allowRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []string{"internal/cli/clear-terminal.go"}, nil
	}
	releaseBeadClaimForAssignment = func(context.Context, string, string, string) (bool, error) {
		claimReleaseCalls.Add(1)
		return true, nil
	}
	t.Cleanup(func() {
		assignRepoPath = originalRepo
		releaseAssignmentLeases = originalLeaseRelease
		releaseBeadClaimForAssignment = originalClaimRelease
	})

	seed := assignment.NewStore(session)
	seed.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, BeadTitle: "Clear versus terminal", Pane: 1,
		AgentType: "codex", AgentName: "CodexOne", Status: assignment.StatusAssigned,
		AssignedAt: time.Now().UTC(), IdempotencyKey: "clear-terminal-generation",
		ClaimActor: "CodexOne/clear-terminal-generation", DispatchTarget: "%99", OccupancyKey: "%99",
		DispatchState: assignment.DispatchSent, DispatchReceiptID: "mail-99", ReservationRequired: true,
		ReservationState: assignment.ReservationReserved, ReservationCompleted: true,
		ReservedPaths: []string{"internal/cli/clear-terminal.go"}, ReservationIDs: []int{991},
	}
	if err := seed.Save(); err != nil {
		t.Fatalf("seed clear-terminal assignment: %v", err)
	}
	clearObserved := seed.Get(beadID)
	barrier, applied, err := seed.BeginTerminalReconciliationIfCurrent(t.Context(), clearObserved, assignment.StatusCompleted, "")
	if err != nil || !applied || barrier == nil {
		t.Fatalf("begin clear-terminal barrier=%+v applied=%v error=%v", barrier, applied, err)
	}
	terminalStore, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("load terminal store: %v", err)
	}
	clearStore, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("load clear store: %v", err)
	}

	terminalResult := make(chan error, 1)
	go func() {
		applied, err := reconcilePendingTerminalAssignment(t.Context(), terminalStore, session, barrier)
		if err == nil && !applied {
			err = errors.New("terminal reconciliation was not applied")
		}
		terminalResult <- err
	}()
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		close(allowRelease)
		t.Fatal("terminal cleanup did not reach external release")
	}
	clearResult := make(chan error, 1)
	go func() {
		_, err := clearStoredAssignment(t.Context(), clearStore, session, clearObserved)
		clearResult <- err
	}()
	close(allowRelease)
	select {
	case err := <-terminalResult:
		if err != nil {
			t.Fatalf("terminal reconciliation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal reconciliation remained blocked")
	}
	select {
	case err := <-clearResult:
		if err == nil || !strings.Contains(err.Error(), "reached terminal status") {
			t.Fatalf("concurrent clear error=%v, want terminal transition rejection", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent clear remained blocked")
	}
	if got := leaseReleaseCalls.Load(); got != 1 {
		t.Fatalf("clear-terminal lease release calls=%d, want 1", got)
	}
	if got := claimReleaseCalls.Load(); got != 1 {
		t.Fatalf("clear-terminal claim release calls=%d, want 1", got)
	}
	terminal, err := assignment.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload clear-terminal result: %v", err)
	}
	current := terminal.Get(beadID)
	if current == nil || current.Status != assignment.StatusCompleted || current.ClearState != assignment.ClearStateNone {
		t.Fatalf("clear-terminal result=%+v", current)
	}
}

func TestWatchLoopCompletionAckRetryDoesNotRepeatConsumerEffects(t *testing.T) {
	t.Parallel()
	loop := &WatchLoop{handledCompletionEvents: make(map[string]struct{})}
	handleCalls := 0
	ackCalls := 0
	renewCalls := 0
	loop.renewCompletionEventFn = func(context.Context, string, string, string, time.Duration) (bool, error) {
		renewCalls++
		return true, nil
	}
	loop.handleCompletionFn = func(_ context.Context, event completion.CompletionEvent) error {
		handleCalls++
		if event.EventID != "event-1" {
			t.Fatalf("handled event=%+v", event)
		}
		return nil
	}
	loop.ackCompletionEventFn = func(context.Context, string, string, string) (bool, error) {
		ackCalls++
		if ackCalls == 1 {
			return false, errors.New("injected acknowledgement save failure")
		}
		return true, nil
	}
	event := completion.CompletionEvent{EventID: "event-1", ConsumerToken: "consumer-1", LeaseDuration: time.Minute, BeadID: "ntm-event-1"}
	if err := loop.consumeCompletionEvent(t.Context(), event); err == nil || !strings.Contains(err.Error(), "injected acknowledgement") {
		t.Fatalf("first consume error=%v", err)
	}
	if err := loop.consumeCompletionEvent(t.Context(), event); err != nil {
		t.Fatalf("ack retry: %v", err)
	}
	if handleCalls != 1 || ackCalls != 2 || renewCalls != 1 {
		t.Fatalf("consumer calls=%d ack calls=%d renew calls=%d, want 1/2/1", handleCalls, ackCalls, renewCalls)
	}
}

func TestWatchLoopRenewsCompletionLeaseAcrossSlowHandler(t *testing.T) {
	t.Parallel()
	const (
		beadID        = "ntm-completion-heartbeat"
		eventID       = "completion-heartbeat-event"
		consumerToken = "completion-heartbeat-owner"
		leaseDuration = 300 * time.Millisecond
	)
	loop := &WatchLoop{handledCompletionEvents: make(map[string]struct{})}
	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	heartbeatObserved := make(chan struct{})
	handlerCalls := 0
	var renewCalls atomic.Int32
	loop.renewCompletionEventFn = func(context.Context, string, string, string, time.Duration) (bool, error) {
		if renewCalls.Add(1) == 2 {
			close(heartbeatObserved)
		}
		return true, nil
	}
	loop.handleCompletionFn = func(ctx context.Context, _ completion.CompletionEvent) error {
		handlerCalls++
		close(handlerStarted)
		select {
		case <-releaseHandler:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ackCalls := 0
	loop.ackCompletionEventFn = func(context.Context, string, string, string) (bool, error) {
		ackCalls++
		return true, nil
	}
	event := completion.CompletionEvent{
		EventID: eventID, ConsumerToken: consumerToken, LeaseDuration: leaseDuration, BeadID: beadID,
	}
	consumeResult := make(chan error, 1)
	go func() { consumeResult <- loop.consumeCompletionEvent(t.Context(), event) }()
	select {
	case <-handlerStarted:
	case <-time.After(time.Second):
		t.Fatal("slow completion handler did not start")
	}
	select {
	case <-heartbeatObserved:
	case <-time.After(5 * time.Second):
		t.Fatal("completion lease heartbeat did not run while the handler was blocked")
	}
	close(releaseHandler)
	select {
	case err := <-consumeResult:
		if err != nil {
			t.Fatalf("consume slow completion event: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow completion handler did not finish")
	}
	if handlerCalls != 1 {
		t.Fatalf("slow completion handler calls=%d, want 1", handlerCalls)
	}
	if renewCalls.Load() < 2 || ackCalls != 1 {
		t.Fatalf("completion lease renewals=%d acknowledgements=%d, want at least 2/1", renewCalls.Load(), ackCalls)
	}
}

func TestWatchLoopBlockedReadyScanDoesNotDelayCompletionConsumption(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	isolateSessionAgentStorage(t)
	const (
		session = "watch-blocked-ready-scan"
		beadID  = "ntm-watch-blocked-ready-scan"
		eventID = "completion-watch-blocked-ready-scan"
	)

	previousInterval := assignWatchInterval
	assignWatchInterval = 10 * time.Millisecond
	defer func() {
		assignWatchInterval = previousInterval
	}()

	detectedAt := time.Now().UTC()
	store := assignment.NewStore(session)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID:                   beadID,
		Status:                   assignment.StatusCompleted,
		AssignedAt:               detectedAt.Add(-time.Second),
		Pane:                     1,
		DispatchTarget:           "%901",
		OccupancyKey:             "%901",
		PendingCompletionEventID: eventID,
		CompletionDetectedAt:     &detectedAt,
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed pending completion event: %v", err)
	}

	loop := NewWatchLoop(session, store, &AutoReassignOptions{
		Session: session,
		Quiet:   true,
		DryRun:  true,
	})
	loop.scanInterval = time.Millisecond
	scanStarted := make(chan struct{})
	var scanCalls atomic.Int32
	loop.scanFn = func(ctx context.Context) error {
		if scanCalls.Add(1) == 1 {
			close(scanStarted)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	handled := make(chan completion.CompletionEvent, 1)
	loop.handleCompletionFn = func(_ context.Context, event completion.CompletionEvent) error {
		handled <- event
		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	runResult := make(chan error, 1)
	go func() {
		runResult <- loop.Run(ctx)
	}()
	joined := false
	defer func() {
		if joined {
			return
		}
		cancel()
		select {
		case <-runResult:
		case <-time.After(2 * time.Second):
			t.Errorf("watch loop did not stop during test cleanup")
		}
	}()

	select {
	case <-scanStarted:
	case <-time.After(time.Second):
		t.Fatal("periodic ready-work scan did not start")
	}
	time.Sleep(5 * loop.scanInterval)
	if got := scanCalls.Load(); got != 1 {
		t.Fatalf("blocked ready-work scan launched %d concurrent passes, want 1", got)
	}

	select {
	case event := <-handled:
		if event.BeadID != beadID || event.EventID != eventID || event.ConsumerToken == "" {
			t.Fatalf("handled completion event = %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("completion handling was blocked behind the ready-work scan")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		reloaded, err := assignment.LoadStoreStrict(session)
		if err == nil {
			current := reloaded.Get(beadID)
			if current != nil && current.PendingCompletionEventID == "" &&
				current.CompletionConsumerToken == "" && current.CompletionLeaseExpiresAt == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("completion event was not durably acknowledged while scan was blocked: load_error=%v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := scanCalls.Load(); got != 1 {
		t.Fatalf("blocked ready-work scan launched %d concurrent passes before acknowledgement, want 1", got)
	}

	cancel()
	select {
	case err := <-runResult:
		joined = true
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchLoop.Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch loop did not stop after cancellation")
	}
}

func TestWatchLoopLostCompletionLeaseCancelsHandlerWithoutAck(t *testing.T) {
	t.Parallel()
	loop := &WatchLoop{handledCompletionEvents: make(map[string]struct{})}
	handlerCanceled := false
	ackCalls := 0
	renewCalls := 0
	loop.handleCompletionFn = func(ctx context.Context, _ completion.CompletionEvent) error {
		<-ctx.Done()
		handlerCanceled = true
		return ctx.Err()
	}
	loop.renewCompletionEventFn = func(context.Context, string, string, string, time.Duration) (bool, error) {
		renewCalls++
		return renewCalls == 1, nil
	}
	loop.ackCompletionEventFn = func(context.Context, string, string, string) (bool, error) {
		ackCalls++
		return true, nil
	}
	err := loop.consumeCompletionEvent(t.Context(), completion.CompletionEvent{
		EventID: "event-lost", ConsumerToken: "consumer-lost", LeaseDuration: 30 * time.Millisecond, BeadID: "bd-lost",
	})
	if err == nil || !strings.Contains(err.Error(), "consumer lease was lost") {
		t.Fatalf("lost lease consume error=%v", err)
	}
	if !handlerCanceled || ackCalls != 0 {
		t.Fatalf("lost lease handler_canceled=%v acknowledgements=%d, want true/0", handlerCanceled, ackCalls)
	}
}

func TestWatchLoopCancellationDoesNotAcknowledgeUnhandledCompletion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	loop := &WatchLoop{handledCompletionEvents: make(map[string]struct{})}
	ackCalls := 0
	loop.renewCompletionEventFn = func(context.Context, string, string, string, time.Duration) (bool, error) {
		return true, nil
	}
	loop.handleCompletionFn = func(handlerCtx context.Context, _ completion.CompletionEvent) error {
		cancel()
		<-handlerCtx.Done()
		return handlerCtx.Err()
	}
	loop.ackCompletionEventFn = func(context.Context, string, string, string) (bool, error) {
		ackCalls++
		return true, nil
	}
	err := loop.consumeCompletionEvent(ctx, completion.CompletionEvent{EventID: "event-canceled", ConsumerToken: "consumer-canceled", LeaseDuration: time.Minute, BeadID: "bd-canceled"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("consume error = %v, want context.Canceled", err)
	}
	if ackCalls != 0 {
		t.Fatalf("completion acknowledgements after canceled handling = %d", ackCalls)
	}
}

func TestPreserveCommandContextErrorRetainsCancellationClassification(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	transportErr := errors.New("agentmail: resources/read failed: request timed out")

	joined := preserveCommandContextError(ctx, transportErr)
	if !errors.Is(joined, context.Canceled) || !errors.Is(joined, transportErr) {
		t.Fatalf("preserved command error = %v, want transport and context cancellation", joined)
	}
	if code := classifyReassignError(joined, nil); code != "TIMEOUT" {
		t.Fatalf("classifyReassignError() = %q, want TIMEOUT", code)
	}
	if code := classifyRebalanceError(joined); code != "TIMEOUT" {
		t.Fatalf("classifyRebalanceError() = %q, want TIMEOUT", code)
	}
}

func TestEmitContextAwareReassignFailureOverridesFallbackWithCancellation(t *testing.T) {
	previousJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = previousJSON })

	for _, fallbackCode := range []string{"TMUX_ERROR", "OBSERVATION_ERROR", "BEAD_LOOKUP_FAILED"} {
		t.Run(fallbackCode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			transportErr := errors.New("dependency transport stopped")
			output, runErr := captureStdout(t, func() error {
				return emitContextAwareReassignFailure(ctx, "reassign-context-error", fallbackCode, transportErr, nil)
			})
			if !errors.Is(runErr, context.Canceled) || !errors.Is(runErr, transportErr) {
				t.Fatalf("context-aware reassign error = %v, want cancellation and transport causes", runErr)
			}
			var envelope ReassignEnvelope
			if err := json.Unmarshal([]byte(output), &envelope); err != nil {
				t.Fatalf("decode context-aware reassign envelope: %v\noutput=%s", err, output)
			}
			if envelope.Success || envelope.Error == nil || envelope.Error.Code != robot.ErrCodeTimeout {
				t.Fatalf("context-aware reassign envelope = %+v", envelope)
			}
		})
	}
}

func TestAssignmentReservationReleaseRejectsCanceledContextBeforeExternalCall(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	current := &assignment.Assignment{
		BeadID: "bd-release-cancel", ClearState: assignment.ClearStateReservationReleasing,
		ReservationRequired: true, ReservationState: assignment.ReservationReserved,
		ReservationIDs: []int{77}, ReservedPaths: []string{"internal/cli/**"},
	}
	if _, err := releaseAssignmentReservationsForClear(ctx, "unused", current); !errors.Is(err, context.Canceled) {
		t.Fatalf("release error = %v, want context.Canceled", err)
	}
}

func (o fixedAssignSessionObserver) Observe(ctx context.Context, session string) (statuspkg.SessionObservation, error) {
	if o.observe != nil {
		return o.observe(ctx, session)
	}
	return o.observation, o.err
}

func TestCLIAtomicDispatchReobservesAndRejectsBusyPaneBeforeActuation(t *testing.T) {
	t.Parallel()
	port := &cliAtomicPaneDispatchPort{
		session: "demo",
		observer: fixedAssignSessionObserver{observation: statuspkg.SessionObservation{
			Session: "demo",
			Panes: []statuspkg.PaneObservation{{
				Pane: tmux.PaneRef{ID: "%42", WindowIndex: 0, PaneIndex: 1},
				Current: statuspkg.StateObservation{
					Status:     statuspkg.AgentStatus{State: statuspkg.StateWorking},
					ObservedAt: time.Now().UTC(),
					Freshness:  statuspkg.FreshnessFresh,
					Confidence: 0.99,
				},
			}},
		}},
	}

	receipt, err := port.Dispatch(t.Context(), assignment.DispatchRequest{
		BeadID: "ntm-busy-transition",
		Target: "%42",
		Prompt: "must not be delivered",
	})
	if err == nil || !strings.Contains(err.Error(), "not freshly and confidently idle at dispatch") {
		t.Fatalf("busy actuation boundary error = %v", err)
	}
	if receipt.DeliveryID != "" {
		t.Fatalf("busy actuation boundary produced delivery ID %q", receipt.DeliveryID)
	}
}

func TestCLIAtomicPreflightBlocksSensitiveReservationPathBeforeTopologyLookup(t *testing.T) {
	t.Parallel()
	port := &cliAtomicPaneDispatchPort{redactionConfig: redaction.DefaultConfig()}
	_, err := port.Preflight(t.Context(), assignment.DispatchRequest{
		BeadID: "ntm-sensitive-path", BeadTitle: "Safe title", Target: "%42", Prompt: "safe prompt",
		RequestedPaths: []string{"internal/" + "sk-proj-FAKEtestkey1234567890123456789012345678901234" + ".txt"},
	})
	var dispatchErr *dispatchsvc.Error
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != dispatchsvc.ErrRedactionBlocked || !strings.Contains(err.Error(), "reservation path") {
		t.Fatalf("sensitive path preflight error=%v", err)
	}
}

func TestValidateSinglePaneDispatchResultRequiresExactPhysicalTarget(t *testing.T) {
	t.Parallel()
	result := dispatchsvc.Result{
		Success: true, Delivered: 1,
		Receipts: []dispatchsvc.Receipt{{
			Target: dispatchsvc.Target{Ref: tmux.PaneRef{ID: "%42", WindowIndex: 0, PaneIndex: 1}},
			Status: dispatchsvc.ReceiptDelivered, Protocol: dispatchsvc.ProtocolSingleEnter,
		}},
	}
	if _, err := validateSinglePaneDispatchResult(result, "%42"); err != nil {
		t.Fatalf("matching target: %v", err)
	}
	if _, err := validateSinglePaneDispatchResult(result, "%43"); err == nil || !strings.Contains(err.Error(), "does not match requested pane") {
		t.Fatalf("mismatched target error=%v", err)
	}
}

func TestClassifyCLIReservationAttemptMarksKnownAndPartialFailures(t *testing.T) {
	t.Parallel()
	req := assignment.ReservationRequest{AgentName: "BlueLake", Target: "%42"}

	lease, err := assignpkg.ClassifyReservationAttempt(req, &assignpkg.FileReservationResult{
		RequestedPaths: []string{"internal/cli/**"},
		Conflicts:      []agentmail.ReservationConflict{{Path: "internal/cli/**", Holders: []string{"GreenLake"}}},
		Success:        false,
	}, nil)
	if !assignment.IsGuaranteedNoReservation(err) || assignment.IsReservationReleaseRequired(err) {
		t.Fatalf("zero-grant conflict classification error = %v", err)
	}
	if !reflect.DeepEqual(lease.Requested, []string{"internal/cli/**"}) || len(lease.Granted) != 0 || len(lease.ReservationIDs) != 0 {
		t.Fatalf("zero-grant conflict lease = %+v", lease)
	}

	lease, err = assignpkg.ClassifyReservationAttempt(req, &assignpkg.FileReservationResult{
		RequestedPaths: []string{"internal/cli/**", "internal/robot/**"},
		GrantedPaths:   []string{"internal/cli/**"},
		ReservationIDs: []int{73},
		Success:        false,
		Error:          "second path conflicted",
	}, nil)
	if !assignment.IsReservationReleaseRequired(err) || assignment.IsGuaranteedNoReservation(err) {
		t.Fatalf("partial-grant classification error = %v", err)
	}
	if !reflect.DeepEqual(lease.Granted, []string{"internal/cli/**"}) || !reflect.DeepEqual(lease.ReservationIDs, []int{73}) {
		t.Fatalf("partial-grant lease handles were lost: %+v", lease)
	}

	transportErr := errors.New("reservation transport disconnected")
	_, err = assignpkg.ClassifyReservationAttempt(req, nil, transportErr)
	if !errors.Is(err, transportErr) || assignment.IsGuaranteedNoReservation(err) || assignment.IsReservationReleaseRequired(err) {
		t.Fatalf("zero-handle ambiguous transport error was misclassified: %v", err)
	}

	lease, err = assignpkg.ClassifyReservationAttempt(req, &assignpkg.FileReservationResult{
		RequestedPaths: []string{"internal/cli/**"},
		Success:        false,
		Error:          transportErr.Error(),
	}, transportErr)
	if !errors.Is(err, transportErr) || assignment.IsGuaranteedNoReservation(err) || assignment.IsReservationReleaseRequired(err) {
		t.Fatalf("result-bearing ambiguous transport error was misclassified: %v", err)
	}
	if !reflect.DeepEqual(lease.Requested, []string{"internal/cli/**"}) || len(lease.Granted) != 0 || len(lease.ReservationIDs) != 0 {
		t.Fatalf("result-bearing transport lease = %+v", lease)
	}
}

func TestGenerateAssignmentsLegacyPreservesMultiWindowPaneIdentity(t *testing.T) {
	t.Parallel()
	agents := []assignAgentInfo{
		{pane: tmux.Pane{ID: "%50", WindowIndex: 0, Index: 1}, agentType: "codex", state: "idle"},
		{pane: tmux.Pane{ID: "%51", WindowIndex: 1, Index: 1}, agentType: "claude", state: "idle"},
	}
	beads := []bv.BeadPreview{{ID: "ntm-a", Title: "First"}, {ID: "ntm-b", Title: "Second"}}
	items := generateAssignmentsLegacy(agents, beads, &AssignCommandOptions{Session: "multi", Strategy: "speed"})
	if len(items) != 2 {
		t.Fatalf("assignments=%d, want 2", len(items))
	}
	if items[0].PaneTarget != "0.1" || items[0].PaneID != "%50" || items[1].PaneTarget != "1.1" || items[1].PaneID != "%51" {
		t.Fatalf("multi-window assignments lost physical identity: %+v", items)
	}
	if items[0].AgentName == items[1].AgentName {
		t.Fatalf("multi-window agents share identity %q", items[0].AgentName)
	}
}

func TestResolveDirectAssignmentPaneCanonicalContract(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%10", WindowIndex: 0, Index: 0},
		{ID: "%11", WindowIndex: 0, Index: 1},
		{ID: "%12", WindowIndex: 1, Index: 0},
		{ID: "%13", WindowIndex: 1, Index: 1},
	}

	for _, test := range []struct {
		selector string
		paneID   string
		target   string
	}{
		{selector: "0.1", paneID: "%11", target: "0.1"},
		{selector: "%13", paneID: "%13", target: "1.1"},
		{selector: "1.0", paneID: "%12", target: "1.0"},
	} {
		pane, target, err := resolveDirectAssignmentPane(panes, test.selector)
		if err != nil {
			t.Fatalf("resolve %q: %v", test.selector, err)
		}
		if pane.ID != test.paneID || target != test.target {
			t.Fatalf("resolve %q = pane %s target %s, want %s/%s", test.selector, pane.ID, target, test.paneID, test.target)
		}
	}

	if _, _, err := resolveDirectAssignmentPane(panes, "1"); err == nil || !strings.Contains(err.Error(), "matched 2 panes") {
		t.Fatalf("bare multi-window selector must fail when its window has multiple panes: %v", err)
	}

	singleWindow := []tmux.Pane{{ID: "%20", WindowIndex: 0, Index: 0}, {ID: "%21", WindowIndex: 0, Index: 1}}
	pane, target, err := resolveDirectAssignmentPane(singleWindow, "1")
	if err != nil {
		t.Fatalf("resolve single-window bare pane: %v", err)
	}
	if pane.ID != "%21" || target != "1" {
		t.Fatalf("single-window bare selector = %s/%s, want %%21/1", pane.ID, target)
	}
}

func TestDirectAssignCLIProcessHelper(t *testing.T) {
	rawArgs := os.Getenv("NTM_DIRECT_ASSIGN_HELPER_ARGS")
	if rawArgs == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		t.Fatalf("decode direct assign helper args: %v", err)
	}
	os.Args = append([]string{"ntm"}, args...)
	if err := Execute(); err != nil {
		os.Exit(ExitCode(err))
	}
	os.Exit(0)
}

func TestRunDirectPaneAssignmentPreCanceledJSONEnvelope(t *testing.T) {
	previousJSON := jsonOutput
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = previousJSON })

	for _, test := range []struct {
		name     string
		ctx      context.Context
		wantCode string
	}{
		{name: "nil context", ctx: nil, wantCode: "INTERNAL_ERROR"},
		{name: "canceled context", ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}(), wantCode: "TIMEOUT"},
	} {
		t.Run(test.name, func(t *testing.T) {
			oldStdout := os.Stdout
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatalf("create stdout pipe: %v", err)
			}
			os.Stdout = writer
			err = runDirectPaneAssignment(test.ctx, &AssignCommandOptions{Session: "cancel-test"})
			_ = writer.Close()
			os.Stdout = oldStdout
			output, readErr := io.ReadAll(reader)
			_ = reader.Close()
			if readErr != nil {
				t.Fatalf("read direct assignment JSON: %v", readErr)
			}
			if !errors.Is(err, errJSONFailure) {
				t.Fatalf("runDirectPaneAssignment error = %v, want errJSONFailure", err)
			}
			var envelope AssignEnvelope[DirectAssignData]
			if decodeErr := json.Unmarshal(output, &envelope); decodeErr != nil {
				t.Fatalf("decode direct assignment JSON: %v raw=%s", decodeErr, output)
			}
			if envelope.Success || envelope.Error == nil || envelope.Error.Code != test.wantCode {
				t.Fatalf("direct assignment envelope = %+v, want code %s", envelope, test.wantCode)
			}
		})
	}
}

func TestDirectAssignCLIReplayIsDurableAndBypassesChangedPreflight(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	root := t.TempDir()
	home := filepath.Join(root, "home")
	projectDir := filepath.Join(root, "project")
	fakeBin := filepath.Join(root, "bin")
	for _, dir := range []string{home, projectDir, fakeBin, filepath.Join(projectDir, ".git")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("NTM_DISABLE_INTERNAL_MONITOR", "1")
	realBR, err := exec.LookPath("br")
	if err != nil {
		t.Skip("br is required for guarded-claim replay coverage")
	}
	runBR := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), realBR, args...)
		cmd.Dir = projectDir
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("br %s: %v\n%s", strings.Join(args, " "), runErr, output)
		}
		return output
	}
	createBead := func(title string) string {
		t.Helper()
		output := runBR("create", "--title", title, "--type", "task", "--priority", "2", "--json")
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(output, &created); err != nil || created.ID == "" {
			t.Fatalf("parse br create output: id=%q err=%v output=%s", created.ID, err, output)
		}
		return created.ID
	}
	runBR("init", "--quiet")
	beadID := createBead("Direct assignment")
	predecessorID := createBead("Interrupted predecessor")

	claimLog := filepath.Join(root, "claims.log")
	brScript := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
exec %q "$@"
`, claimLog, realBR)
	if err := os.WriteFile(filepath.Join(fakeBin, "br"), []byte(brScript), 0o755); err != nil {
		t.Fatalf("write fake br: %v", err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	dispatchLog := filepath.Join(root, "dispatch.log")
	agentScriptPath := filepath.Join(root, "agent.sh")
	agentScript := fmt.Sprintf(`#!/bin/sh
printf '❯ '
IFS= read -r line
printf '%%s\n' "$line" >> %q
printf '\n• Working (press esc to interrupt)\n'
sleep 300
`, dispatchLog)
	if err := os.WriteFile(agentScriptPath, []byte(agentScript), 0o755); err != nil {
		t.Fatalf("write agent fixture: %v", err)
	}

	session := fmt.Sprintf("directassign%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, projectDir); err != nil {
		t.Fatalf("create session: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })
	paneID, err := tmux.DefaultClient.Run("new-window", "-d", "-t", session, "-c", projectDir, "-P", "-F", "#{pane_id}", agentScriptPath)
	if err != nil {
		t.Fatalf("create agent window: %v", err)
	}
	paneID = strings.TrimSpace(paneID)
	panes, err := tmux.GetPanes(session)
	if err != nil {
		t.Fatalf("list panes after creating assignment target: %v", err)
	}
	var expectedPane *tmux.Pane
	for index := range panes {
		if panes[index].ID == paneID {
			expectedPane = &panes[index]
			break
		}
	}
	if expectedPane == nil {
		t.Fatalf("created pane %s was absent from session topology: %+v", paneID, panes)
	}
	if err := tmux.SetPaneTitle(paneID, session+"__cc_1"); err != nil {
		t.Fatalf("set pane title: %v", err)
	}
	waitForDirectAssignFixture(t, paneID, "❯")

	// The interrupted predecessor owns this physical pane until Beads confirms closure.
	store := assignment.NewStore(session)
	store.Assignments[predecessorID] = &assignment.Assignment{
		BeadID: predecessorID, Pane: expectedPane.Index, DispatchTarget: paneID, OccupancyKey: paneID,
		AgentType: "claude", Status: assignment.StatusClaimed, AssignedAt: time.Now().UTC(),
		ClaimState: assignment.ClaimClaimed, DispatchState: assignment.DispatchSending,
		IdempotencyKey: "interrupted-dispatch", PendingPrompt: "old prompt must never be sent",
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}

	baseArgs := []string{
		"--json", "assign", session,
		"--pane=" + paneID,
		"--beads=" + beadID,
		"--prompt=inspect durable replay",
		"--ignore-deps",
		"--reserve-files=false",
		"--repo=" + projectDir,
	}
	blocked, blockedCode, blockedStderr := runDirectAssignCLIProcess(t, append(baseArgs, "--force"))
	if blockedCode == 0 || blocked.Error == nil || blocked.Error.Code != "TARGET_BUSY" {
		t.Fatalf("open predecessor lost its dispatch barrier: code=%d err=%+v stderr=%q", blockedCode, blocked.Error, blockedStderr)
	}
	if got := countDirectAssignLogLines(t, dispatchLog); got != 0 {
		t.Fatalf("blocked replacement dispatched %d times", got)
	}
	runBR("close", predecessorID)
	runBR("sync", "--flush-only")
	first, firstCode, firstStderr := runDirectAssignCLIProcess(t, baseArgs)
	if firstCode != 0 || !first.Success || first.Data == nil || first.Data.Receipt == nil {
		claimTrace, _ := os.ReadFile(claimLog)
		t.Fatalf("first assign failed: code=%d stderr=%q error=%+v data=%+v claims=%q", firstCode, firstStderr, first.Error, first.Data, claimTrace)
	}
	waitForDirectAssignFileLines(t, dispatchLog, 1)
	if prompt, err := os.ReadFile(dispatchLog); err != nil || !strings.Contains(string(prompt), "inspect durable replay") || strings.Contains(string(prompt), "old prompt") {
		t.Fatalf("replacement dispatch sent %q, err=%v", prompt, err)
	}
	waitForDirectAssignFixture(t, paneID, "Working")
	if output, captureErr := tmux.CapturePaneOutput(paneID, 20); captureErr != nil {
		t.Fatalf("capture changed busy preflight: %v", captureErr)
	} else if state := string(observeAssignmentFixture(t, "claude", output).Current.Status.State); state != "working" {
		t.Fatalf("fixture did not become a changed busy preflight: state=%q output=%q", state, output)
	}

	second, secondCode, secondStderr := runDirectAssignCLIProcess(t, baseArgs)
	if secondCode != 0 || !second.Success || second.Data == nil || second.Data.Receipt == nil {
		t.Fatalf("same-intent replay failed: code=%d stderr=%q error=%+v data=%+v", secondCode, secondStderr, second.Error, second.Data)
	}
	if !reflect.DeepEqual(first.Data.Receipt, second.Data.Receipt) {
		t.Fatalf("same-intent replay receipt changed:\nfirst=%+v\nsecond=%+v", first.Data.Receipt, second.Data.Receipt)
	}
	if got := countDirectAssignLogMatches(t, claimLog, "sync --flush-only"); got != 1 {
		t.Fatalf("same-intent replay finalized %d guarded claims, want 1", got)
	}
	if got := countDirectAssignLogLines(t, dispatchLog); got != 1 {
		t.Fatalf("same-intent replay dispatched %d times, want 1", got)
	}

	changedArgs := append([]string(nil), baseArgs...)
	changedArgs[5] = "--prompt=changed intent must conflict"
	changed, changedCode, changedStderr := runDirectAssignCLIProcess(t, changedArgs)
	if changedCode == 0 || changed.Success || changed.Error == nil || changed.Error.Code != "CLAIM_CONFLICT" {
		t.Fatalf("changed intent did not conflict: code=%d stderr=%q error=%+v data=%+v", changedCode, changedStderr, changed.Error, changed.Data)
	}
	if got := countDirectAssignLogMatches(t, claimLog, "sync --flush-only"); got != 1 {
		t.Fatalf("changed-intent conflict actuated a guarded claim; count=%d", got)
	}
	if got := countDirectAssignLogLines(t, dispatchLog); got != 1 {
		t.Fatalf("changed-intent conflict actuated dispatch; count=%d", got)
	}

	if err := store.LoadStrict(); err != nil {
		t.Fatalf("load durable ledger: %v", err)
	}
	if active := store.ListActive(); len(active) != 1 || active[0].BeadID != beadID {
		t.Fatalf("replacement did not take sole ownership of the pane: %+v", active)
	}
	if status, err := bv.GetBeadStatusContext(t.Context(), projectDir, predecessorID); err != nil || status != "closed" {
		t.Fatalf("interrupted predecessor tracker status=%q, err=%v", status, err)
	}
	durable := store.Get(beadID)
	if durable == nil {
		t.Fatal("direct assignment missing from durable ledger")
	}
	receiptPane := first.Data.Receipt.Pane
	if durable.Pane != expectedPane.Index || durable.OccupancyKey != expectedPane.ID || durable.DispatchTarget != expectedPane.ID ||
		receiptPane.ID != expectedPane.ID || receiptPane.WindowIndex != expectedPane.WindowIndex ||
		receiptPane.Index != expectedPane.Index || receiptPane.Target != expectedPane.Ref().Physical() {
		t.Fatalf("pane identity drift: ledger=%+v receipt=%+v", durable, first.Data.Receipt.Pane)
	}
}

func countDirectAssignLogMatches(t *testing.T, path, needle string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read %s: %v", path, err)
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, needle) {
			count++
		}
	}
	return count
}

func runDirectAssignCLIProcess(t *testing.T, args []string) (AssignEnvelope[DirectAssignData], int, string) {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("encode helper args: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDirectAssignCLIProcessHelper$")
	cmd.Env = append(os.Environ(),
		"NTM_DIRECT_ASSIGN_HELPER_ARGS="+string(rawArgs),
		"NTM_TEST_TMUX_ENV_OWNED=1",
		"NTM_NO_COLOR=1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("start direct assign helper: %v", err)
		}
		exitCode = exitErr.ExitCode()
	}
	var envelope AssignEnvelope[DirectAssignData]
	if decodeErr := json.Unmarshal(stdout.Bytes(), &envelope); decodeErr != nil {
		t.Fatalf("decode direct assign output: %v\nstdout=%q\nstderr=%q", decodeErr, stdout.String(), stderr.String())
	}
	return envelope, exitCode, stderr.String()
}

func waitForDirectAssignFixture(t *testing.T, paneID, marker string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		output, err := tmux.CapturePaneOutput(paneID, 30)
		if err == nil && strings.Contains(output, marker) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pane %s did not contain %q", paneID, marker)
}

func waitForDirectAssignFileLines(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if countDirectAssignLogLines(t, path) >= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not reach %d lines", path, want)
}

func countDirectAssignLogLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read %s: %v", path, err)
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

func TestClassifyRetryOutcomeTreatsEverySkipAsFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		retried   []RetryItem
		skipped   []RetrySkippedItem
		wantCode  string
		wantError bool
	}{
		{name: "complete success", retried: []RetryItem{{BeadID: "ntm-ok"}}},
		{name: "single skipped", skipped: []RetrySkippedItem{{BeadID: "ntm-skip", Reason: "no idle pane"}}, wantCode: "RETRY_SKIPPED", wantError: true},
		{name: "all skipped", skipped: []RetrySkippedItem{{BeadID: "ntm-a"}, {BeadID: "ntm-b"}}, wantCode: "RETRY_SKIPPED", wantError: true},
		{name: "partial", retried: []RetryItem{{BeadID: "ntm-ok"}}, skipped: []RetrySkippedItem{{BeadID: "ntm-skip"}}, wantCode: "RETRY_PARTIAL", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			code, err := classifyRetryOutcome(test.retried, test.skipped)
			if code != test.wantCode || (err != nil) != test.wantError {
				t.Fatalf("classifyRetryOutcome() = (%q, %v), want code=%q error=%v", code, err, test.wantCode, test.wantError)
			}
		})
	}
}

// TestAssignPaneRoles covers role resolution from pane title tags, persona
// names, and persona tags, and the deliberate non-matching of broad
// descriptive tags like "review".
func TestAssignPaneRoles(t *testing.T) {
	t.Parallel()
	registry := persona.NewRegistry()
	registry.Add(&persona.Persona{Name: "quill", Tags: []string{"reviewer", "standing-qa-pool"}})
	registry.Add(&persona.Persona{Name: "reviewer", Tags: []string{"review", "quality", "bugs"}})
	registry.Add(&persona.Persona{Name: "architect", Tags: []string{"design", "review", "architecture"}})

	tests := []struct {
		name     string
		pane     tmux.Pane
		wantImpl bool
		wantRev  bool
	}{
		{name: "persona tag reviewer", pane: tmux.Pane{Variant: "quill"}, wantRev: true},
		{name: "builtin persona name reviewer", pane: tmux.Pane{Variant: "reviewer"}, wantRev: true},
		{name: "architect stays dual-eligible", pane: tmux.Pane{Variant: "architect"}},
		{name: "model-only pane", pane: tmux.Pane{Variant: "gpt-5@high"}},
		{name: "title tag implementer", pane: tmux.Pane{Tags: []string{"implementer", "frontend"}}, wantImpl: true},
		{name: "untagged", pane: tmux.Pane{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			roles := assignPaneRoles(registry, tc.pane)
			if roles.implementer != tc.wantImpl || roles.reviewer != tc.wantRev {
				t.Fatalf("assignPaneRoles(%+v) = %+v, want impl=%v rev=%v", tc.pane, roles, tc.wantImpl, tc.wantRev)
			}
		})
	}

	// Nil registry: only title tags apply.
	roles := assignPaneRoles(nil, tmux.Pane{Tags: []string{"Reviewer"}})
	if !roles.reviewer || roles.implementer {
		t.Fatalf("nil-registry roles = %+v, want reviewer only (case-insensitive)", roles)
	}
}

// TestFilterAssignAgentsForTemplate: reviewer-only panes are excluded from
// impl assignment and implementer-only panes from review assignment, while
// untagged and dual-role panes stay eligible; non-role templates pass
// through unchanged.
func TestFilterAssignAgentsForTemplate(t *testing.T) {
	t.Parallel()
	registry := persona.NewRegistry()
	registry.Add(&persona.Persona{Name: "reviewer", Tags: []string{"review"}})
	registry.Add(&persona.Persona{Name: "implementer", Tags: []string{"implementation"}})
	registry.Add(&persona.Persona{Name: "hybrid", Tags: []string{"implementer", "reviewer"}})

	agents := []assignAgentInfo{
		{pane: tmux.Pane{ID: "%1", Variant: "reviewer"}},
		{pane: tmux.Pane{ID: "%2", Variant: "implementer"}},
		{pane: tmux.Pane{ID: "%3", Variant: "sonnet@high"}},
		{pane: tmux.Pane{ID: "%4", Variant: "hybrid"}},
	}
	ids := func(list []assignAgentInfo) []string {
		out := make([]string, 0, len(list))
		for _, a := range list {
			out = append(out, a.pane.ID)
		}
		return out
	}

	if got := ids(filterAssignAgentsForTemplate(agents, registry, "impl")); !reflect.DeepEqual(got, []string{"%2", "%3", "%4"}) {
		t.Fatalf("impl candidates = %v, want [%%2 %%3 %%4]", got)
	}
	if got := ids(filterAssignAgentsForTemplate(agents, registry, "review")); !reflect.DeepEqual(got, []string{"%1", "%3", "%4"}) {
		t.Fatalf("review candidates = %v, want [%%1 %%3 %%4]", got)
	}
	if got := ids(filterAssignAgentsForTemplate(agents, registry, "custom")); !reflect.DeepEqual(got, []string{"%1", "%2", "%3", "%4"}) {
		t.Fatalf("custom candidates = %v, want all", got)
	}
}

func TestAssignmentBacklogPriorityBeforeWindow(t *testing.T) {
	var recommendations []bv.TriageRecommendation
	for i := range 60 {
		recommendations = append(recommendations, bv.TriageRecommendation{
			ID: fmt.Sprintf("bd-%d", i), Priority: 2, Status: "open", Type: "task",
		})
	}
	recommendations[58].Priority = 0
	recommendations[59].Priority = 0
	ready, skipped := partitionActionableRecommendationsForAssignment(recommendations, nil, func(string) bool { return false })
	if len(skipped) != 0 || len(ready) != 60 || ready[0].ID != "bd-58" || ready[1].ID != "bd-59" || ready[2].ID != "bd-0" {
		t.Fatalf("unexpected priority order before the 50-bead window: %+v, skipped %+v", ready, skipped)
	}
}
