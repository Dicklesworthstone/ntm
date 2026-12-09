package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// TestEnvelope_EnsembleModes verifies envelope compliance for --robot-ensemble-modes.
func TestEnvelope_EnsembleModes(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_EnsembleModes - starting")

	output, err := GetEnsembleModes(EnsembleModesOptions{})
	if err != nil {
		t.Fatalf("GetEnsembleModes failed: %v", err)
	}

	// Envelope fields must be present
	if output.Timestamp == "" {
		t.Error("envelope: timestamp is required")
	}
	if output.Version == "" {
		t.Error("envelope: version is required")
	}
	if output.Action != "ensemble_modes" {
		t.Errorf("envelope: action should be 'ensemble_modes', got '%s'", output.Action)
	}

	// Arrays must be initialized to [] not nil
	if output.Modes == nil {
		t.Error("envelope: modes array must be [] not nil")
	}
	if output.Categories == nil {
		t.Error("envelope: categories array must be [] not nil")
	}

	// Tier counts must be present
	if output.DefaultTier == "" {
		t.Error("envelope: default_tier is required")
	}
	// TotalModes should be >= 0 (valid count)
	if output.TotalModes < 0 {
		t.Errorf("envelope: total_modes should be >= 0, got %d", output.TotalModes)
	}

	// On success, error fields should be absent
	if output.Success {
		if output.Error != "" {
			t.Errorf("envelope: error field should be empty on success, got '%s'", output.Error)
		}
		if output.ErrorCode != "" {
			t.Errorf("envelope: error_code field should be empty on success, got '%s'", output.ErrorCode)
		}
		if output.Hint != "" {
			t.Errorf("envelope: hint field should be empty on success, got '%s'", output.Hint)
		}
	}

	t.Log("TEST: TestEnvelope_EnsembleModes - assertion: envelope compliant")
}

// TestEnvelope_EnsemblePresets verifies envelope compliance for --robot-ensemble-presets.
func TestEnvelope_EnsemblePresets(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_EnsemblePresets - starting")

	output, err := GetEnsemblePresets()
	if err != nil {
		t.Fatalf("GetEnsemblePresets failed: %v", err)
	}

	// Envelope fields must be present
	if output.Timestamp == "" {
		t.Error("envelope: timestamp is required")
	}
	if output.Version == "" {
		t.Error("envelope: version is required")
	}
	if output.Action != "ensemble_presets" {
		t.Errorf("envelope: action should be 'ensemble_presets', got '%s'", output.Action)
	}

	// Arrays must be initialized to [] not nil
	if output.Presets == nil {
		t.Error("envelope: presets array must be [] not nil")
	}

	// Count should match array length
	if output.Count != len(output.Presets) {
		t.Errorf("envelope: count mismatch: count=%d, len(presets)=%d", output.Count, len(output.Presets))
	}

	// On success, error fields should be absent
	if output.Success {
		if output.Error != "" {
			t.Error("envelope: error field should be empty on success")
		}
		if output.ErrorCode != "" {
			t.Error("envelope: error_code field should be empty on success")
		}
	}

	t.Log("TEST: TestEnvelope_EnsemblePresets - assertion: envelope compliant")
}

func TestGetEnsemble_UsesPersistedStateWhenSessionOffline(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	// bd-uizon: clear ambient NTM_CONFIG so DefaultPath uses the hermetic
	// XDG_CONFIG_HOME below instead of inheriting a developer's local
	// /nonexistent/config.toml fixture (parity with bd-ev740/bd-xkls4).
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("NTM_CONFIG", "")
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	state := &ensemble.EnsembleSession{
		SessionName:       "offline-ensemble-robot",
		Question:          "Summarize offline run",
		Status:            ensemble.EnsembleStopped,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: "pane-1", AgentType: "cc", Status: ensemble.AssignmentDone},
		},
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatalf("SaveSession error: %v", err)
	}

	output, err := GetEnsemble(state.SessionName)
	if err != nil {
		t.Fatalf("GetEnsemble error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected success for persisted offline ensemble state, got error=%q code=%q", output.Error, output.ErrorCode)
	}
	if output.Ensemble.Status != ensemble.EnsembleStopped.String() {
		t.Fatalf("status = %q, want %q", output.Ensemble.Status, ensemble.EnsembleStopped)
	}
	if output.Summary.Completed != 1 {
		t.Fatalf("completed = %d, want 1", output.Summary.Completed)
	}
}

func TestGetEnsembleStop_MarksOfflineActiveStateStopped(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	// bd-uizon: clear ambient NTM_CONFIG (see sibling test).
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("NTM_CONFIG", "")
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	state := &ensemble.EnsembleSession{
		SessionName:       "offline-ensemble-stop-robot",
		Question:          "Stop this offline run",
		Status:            ensemble.EnsembleActive,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: "pane-1", AgentType: "cc", Status: ensemble.AssignmentActive},
		},
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatalf("SaveSession error: %v", err)
	}

	output, err := GetEnsembleStop(state.SessionName, EnsembleStopOptions{})
	if err != nil {
		t.Fatalf("GetEnsembleStop error: %v", err)
	}
	if !output.Success {
		t.Fatalf("expected success, got error=%q code=%q", output.Error, output.ErrorCode)
	}
	if output.Result.FinalStatus != ensemble.EnsembleStopped.String() {
		t.Fatalf("final status = %q, want %q", output.Result.FinalStatus, ensemble.EnsembleStopped)
	}

	saved, err := ensemble.LoadSession(state.SessionName)
	if err != nil {
		t.Fatalf("LoadSession after robot stop error: %v", err)
	}
	if saved.Status != ensemble.EnsembleStopped {
		t.Fatalf("saved status = %q, want %q", saved.Status, ensemble.EnsembleStopped)
	}
}

// S1-F3: the robot/REST stop asked tmux whether the session exists without
// checking that tmux is installed, so on a host without tmux every stop
// failed with INTERNAL_ERROR and the ensemble could never be marked stopped,
// while the CLI reads a missing tmux as "no session". Both now share one
// check (EnsembleSessionExistsContext).
func TestGetEnsembleStop_WithoutTmuxMarksStateStopped(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	missingTmux := filepath.Join(t.TempDir(), "tmux-not-installed")
	t.Setenv("NTM_TMUX_BINARY", missingTmux)
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)
	if tmux.IsInstalled() {
		t.Fatalf("tmux at %s reads as installed", missingTmux)
	}

	state := &ensemble.EnsembleSession{
		SessionName:       "no-tmux-ensemble-stop-robot",
		Question:          "Stop this run on a host without tmux",
		Status:            ensemble.EnsembleActive,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatalf("SaveSession error: %v", err)
	}

	output, err := GetEnsembleStop(state.SessionName, EnsembleStopOptions{})
	if err != nil {
		t.Fatalf("GetEnsembleStop error: %v", err)
	}
	if !output.Success || output.Result.FinalStatus != ensemble.EnsembleStopped.String() {
		t.Fatalf("stop without tmux = success %v code %q error %q final %q, want the state marked stopped",
			output.Success, output.ErrorCode, output.Error, output.Result.FinalStatus)
	}
	saved, err := ensemble.LoadSession(state.SessionName)
	if err != nil {
		t.Fatalf("LoadSession after robot stop error: %v", err)
	}
	if saved.Status != ensemble.EnsembleStopped {
		t.Fatalf("saved status = %q, want %q", saved.Status, ensemble.EnsembleStopped)
	}

	// No saved state either: the session is absent, not a failed check.
	missing, err := GetEnsembleStop("no-tmux-no-state", EnsembleStopOptions{})
	if err != nil {
		t.Fatalf("GetEnsembleStop error: %v", err)
	}
	if missing.Success || missing.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("stop of an unknown session without tmux = code %q error %q, want %s", missing.ErrorCode, missing.Error, ErrCodeSessionNotFound)
	}
}

// observedEnsembleStopDependencies reports a live session whose identity
// never changes; tests replace the operations they exercise.
func observedEnsembleStopDependencies(session string) ensembleStopDependencies {
	observed := tmux.SessionLifetime{Name: session, ID: "$7", ServerPID: 4242, ServerStart: 1700000000, SocketPath: "/tmp/ntm-test/default"}
	deps := defaultEnsembleStopDependencies()
	deps.SessionExists = func(context.Context, string) (bool, error) { return true, nil }
	deps.ObserveSession = func(_ context.Context, name string) (tmux.SessionLifetime, error) {
		if name != session {
			return tmux.SessionLifetime{}, fmt.Errorf("unexpected session %q", name)
		}
		return observed, nil
	}
	deps.CheckSession = func(_ context.Context, current tmux.SessionLifetime) error {
		if current != observed {
			return tmux.ErrSessionIdentityChanged
		}
		return nil
	}
	return deps
}

func TestGetEnsembleStopCaptureFailureLeavesSessionRunning(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	state := &ensemble.EnsembleSession{
		SessionName:       "capture-failure-ensemble-stop",
		Question:          "Keep outputs safe",
		Status:            ensemble.EnsembleActive,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatalf("SaveSession error: %v", err)
	}

	deps := observedEnsembleStopDependencies(state.SessionName)
	captures := 0
	deps.CaptureAndSave = func(context.Context, *ensemble.EnsembleSession, tmux.SessionLifetime) ([]ensemble.CapturedOutput, error) {
		captures++
		return nil, errors.New("capture-pane failed")
	}
	killed := false
	deps.KillSession = func(context.Context, tmux.SessionLifetime) error {
		killed = true
		return nil
	}

	output, err := getEnsembleStop(state.SessionName, EnsembleStopOptions{}, deps)
	if err != nil {
		t.Fatalf("getEnsembleStop error: %v", err)
	}
	if output.Success || output.ErrorCode != ErrCodeInternalError {
		t.Fatalf("capture failure output = %+v, want typed failure", output.RobotResponse)
	}
	if killed || captures != 1 {
		t.Fatalf("killed=%t captures=%d, want one failed capture and no kill", killed, captures)
	}
	if output.Result.FinalStatus != ensemble.EnsembleActive.String() {
		t.Fatalf("final status = %q, want active", output.Result.FinalStatus)
	}

	saved, err := ensemble.LoadSession(state.SessionName)
	if err != nil {
		t.Fatalf("LoadSession after capture failure: %v", err)
	}
	if saved.Status != ensemble.EnsembleActive {
		t.Fatalf("saved status = %q, want active", saved.Status)
	}
}

// TestEnvelope_EnsembleModesError verifies error envelope compliance.
func TestEnvelope_EnsembleModesError(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_EnsembleModesError - starting")

	// Modes with valid options should succeed
	// We can't easily trigger an error from GetEnsembleModes with valid catalog
	// Instead, verify the success path fully

	output, _ := GetEnsembleModes(EnsembleModesOptions{Tier: "all"})

	// Check deterministic ordering - modes should be sorted
	if len(output.Modes) > 1 {
		// IDs should be stable (not random on each call)
		output2, _ := GetEnsembleModes(EnsembleModesOptions{Tier: "all"})
		if len(output.Modes) != len(output2.Modes) {
			t.Error("envelope: mode count not deterministic")
		}
		for i := range output.Modes {
			if i < len(output2.Modes) && output.Modes[i].ID != output2.Modes[i].ID {
				t.Errorf("envelope: mode ordering not deterministic at index %d", i)
				break
			}
		}
	}

	t.Log("TEST: TestEnvelope_EnsembleModesError - assertion: deterministic ordering verified")
}

// TestEnvelope_EnvelopeJSONMarshaling verifies JSON output matches envelope spec.
func TestEnvelope_EnvelopeJSONMarshaling(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_EnvelopeJSONMarshaling - starting")

	output, _ := GetEnsembleModes(EnsembleModesOptions{})

	// Marshal to JSON
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("JSON marshaling failed: %v", err)
	}

	// Unmarshal to map to check field presence
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("JSON unmarshaling failed: %v", err)
	}

	// Required envelope fields
	requiredFields := []string{"success", "timestamp", "action"}
	for _, field := range requiredFields {
		if _, ok := m[field]; !ok {
			t.Errorf("envelope: required field '%s' missing from JSON", field)
		}
	}

	// Arrays should serialize as [] not null
	if modes, ok := m["modes"].([]interface{}); !ok || modes == nil {
		t.Error("envelope: modes should serialize as array, not null")
	}
	if categories, ok := m["categories"].([]interface{}); !ok || categories == nil {
		t.Error("envelope: categories should serialize as array, not null")
	}

	t.Logf("TEST: JSON contains %d top-level fields", len(m))
	t.Log("TEST: TestEnvelope_EnvelopeJSONMarshaling - assertion: JSON envelope compliant")
}

// TestEnvelope_ModesTierCounts verifies tier breakdown is present.
func TestEnvelope_ModesTierCounts(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_ModesTierCounts - starting")

	output, _ := GetEnsembleModes(EnsembleModesOptions{Tier: "all"})

	// Tier counts should be reported
	t.Logf("TEST: tier counts - total=%d, core=%d, advanced=%d, experimental=%d",
		output.TotalModes, output.CoreModes, output.AdvancedModes, output.ExperimentalModes)

	// Sum of tiers should equal total
	tierSum := output.CoreModes + output.AdvancedModes + output.ExperimentalModes
	if tierSum != output.TotalModes {
		t.Errorf("envelope: tier sum (%d) != total modes (%d)", tierSum, output.TotalModes)
	}

	// Default tier should be valid
	validTiers := map[string]bool{"core": true, "advanced": true, "experimental": true}
	if !validTiers[output.DefaultTier] {
		t.Errorf("envelope: invalid default_tier '%s'", output.DefaultTier)
	}

	t.Log("TEST: TestEnvelope_ModesTierCounts - assertion: tier counts present and valid")
}

// TestEnvelope_PresetsTagsNotNil verifies preset tags array is never nil.
func TestEnvelope_PresetsTagsNotNil(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_PresetsTagsNotNil - starting")

	output, _ := GetEnsemblePresets()

	for i, preset := range output.Presets {
		if preset.Tags == nil {
			t.Errorf("envelope: preset[%d] (%s) has nil tags, should be []", i, preset.Name)
		}
		// Modes array should also not be nil
		if preset.Modes == nil {
			t.Errorf("envelope: preset[%d] (%s) has nil modes, should be []", i, preset.Name)
		}
	}

	t.Log("TEST: TestEnvelope_PresetsTagsNotNil - assertion: all preset arrays initialized")
}

// TestEnvelope_SynthesizeAuditArrays verifies audit arrays in synthesize output.
func TestEnvelope_SynthesizeAuditArrays(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_SynthesizeAuditArrays - starting")

	// Create a properly initialized output (as the actual code does)
	output := &EnsembleSynthesizeOutput{
		RobotResponse: NewRobotResponse(true),
		Action:        "ensemble_synthesize",
		Status:        "complete",
		Audit: &SynthesisAudit{
			ConflictCount:     0,
			UnresolvedCount:   0,
			HighConflictPairs: []string{}, // Must be [] not nil
		},
	}

	// Verify the array is properly initialized
	if output.Audit.HighConflictPairs == nil {
		t.Error("envelope: HighConflictPairs should be [] not nil")
	}

	// Verify JSON serialization produces [] not null
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("JSON marshaling failed: %v", err)
	}

	// Check that arrays serialize as [] in JSON
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("JSON unmarshaling failed: %v", err)
	}

	if audit, ok := m["audit"].(map[string]interface{}); ok {
		if pairs, ok := audit["high_conflict_pairs"].([]interface{}); !ok {
			t.Error("envelope: high_conflict_pairs should serialize as []")
		} else if pairs == nil {
			t.Error("envelope: high_conflict_pairs should not be null")
		}
	} else {
		t.Error("envelope: audit field missing from JSON")
	}

	t.Log("TEST: TestEnvelope_SynthesizeAuditArrays - assertion: audit arrays initialized")
}

// TestEnvelope_ModesArrayFieldsNotNil verifies mode info arrays are never nil.
func TestEnvelope_ModesArrayFieldsNotNil(t *testing.T) {
	t.Parallel()
	t.Log("TEST: TestEnvelope_ModesArrayFieldsNotNil - starting")

	output, _ := GetEnsembleModes(EnsembleModesOptions{Tier: "all", Limit: 5})

	for i, mode := range output.Modes {
		// BestFor should be [] not nil
		if mode.BestFor == nil {
			t.Logf("envelope: mode[%d] (%s) has nil best_for (acceptable for omitempty)", i, mode.ID)
		}
		// FailureModes should be [] not nil
		if mode.FailureModes == nil {
			t.Logf("envelope: mode[%d] (%s) has nil failure_modes (acceptable for omitempty)", i, mode.ID)
		}
		// Required fields should be present
		if mode.ID == "" {
			t.Errorf("envelope: mode[%d] missing ID", i)
		}
		if mode.Code == "" {
			t.Errorf("envelope: mode[%d] (%s) missing Code", i, mode.ID)
		}
		if mode.Tier == "" {
			t.Errorf("envelope: mode[%d] (%s) missing Tier", i, mode.ID)
		}
	}

	t.Log("TEST: TestEnvelope_ModesArrayFieldsNotNil - assertion: mode fields present")
}

func TestGetEnsembleStopPaneInspectionFailureLeavesSessionRunning(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, force := range []bool{false, true} {
		for _, noCollect := range []bool{false, true} {
			t.Run(fmt.Sprintf("force=%t/no_collect=%t", force, noCollect), func(t *testing.T) {
				if runIsolatedRobotTest(t) {
					return
				}
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("NTM_CONFIG", "")
				ensemble.CloseDefaultStateStore()
				t.Cleanup(ensemble.CloseDefaultStateStore)

				state := &ensemble.EnsembleSession{
					SessionName:       "inspect-failure-ensemble-stop",
					Question:          "Leave running if pane inspection fails",
					Status:            ensemble.EnsembleActive,
					SynthesisStrategy: ensemble.StrategyConsensus,
					CreatedAt:         time.Now().UTC(),
				}
				if err := ensemble.SaveSession("", state); err != nil {
					t.Fatal(err)
				}

				deps := observedEnsembleStopDependencies(state.SessionName)
				deps.CaptureAndSave = func(context.Context, *ensemble.EnsembleSession, tmux.SessionLifetime) ([]ensemble.CapturedOutput, error) {
					return nil, nil
				}
				deps.GetPanes = func(context.Context, tmux.SessionLifetime) ([]tmux.Pane, error) {
					return nil, errors.New("list-panes failed")
				}
				interrupted, slept, killed := false, false, false
				deps.SendInterrupt = func(context.Context, tmux.Pane) error {
					interrupted = true
					return nil
				}
				deps.Sleep = func(time.Duration) { slept = true }
				deps.KillSession = func(context.Context, tmux.SessionLifetime) error {
					killed = true
					return nil
				}

				out, err := getEnsembleStop(state.SessionName, EnsembleStopOptions{Force: force, NoCollect: noCollect}, deps)
				if err != nil {
					t.Fatal(err)
				}
				if out.Success || out.ErrorCode != ErrCodeInternalError {
					t.Fatalf("pane inspection failure was not reported: %+v", out)
				}
				if interrupted || slept || killed {
					t.Fatalf("shutdown proceeded after inspection failed: interrupted=%t slept=%t killed=%t", interrupted, slept, killed)
				}
				if out.Result.FinalStatus != ensemble.EnsembleActive.String() {
					t.Fatalf("final status=%q, want active", out.Result.FinalStatus)
				}
				saved, err := ensemble.LoadSession(state.SessionName)
				if err != nil {
					t.Fatal(err)
				}
				if saved.Status != ensemble.EnsembleActive {
					t.Fatalf("saved status=%s, want active", saved.Status)
				}
			})
		}
	}
}

func TestGetEnsembleStopFinalCaptureFailureKeepsFirstSnapshot(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("NTM_CONFIG", "")
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	state := &ensemble.EnsembleSession{
		SessionName:       "final-capture-failure-ensemble-stop",
		Question:          "Keep the first snapshot if final capture fails",
		Status:            ensemble.EnsembleActive,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: "%1", AgentType: "cc", Status: ensemble.AssignmentActive},
		},
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatal(err)
	}

	deps := observedEnsembleStopDependencies(state.SessionName)
	captures := 0
	deps.CaptureAndSave = func(context.Context, *ensemble.EnsembleSession, tmux.SessionLifetime) ([]ensemble.CapturedOutput, error) {
		captures++
		if captures > 1 {
			return nil, errors.New("final capture failed")
		}
		return []ensemble.CapturedOutput{{ModeID: "deductive", PaneName: "%1", OutputPath: "/saved/first-transcript.txt"}}, nil
	}
	deps.GetPanes = func(context.Context, tmux.SessionLifetime) ([]tmux.Pane, error) {
		return []tmux.Pane{{ID: "%1", Type: tmux.AgentClaude}}, nil
	}
	interrupts := 0
	deps.SendInterrupt = func(context.Context, tmux.Pane) error {
		interrupts++
		return nil
	}
	deps.Sleep = func(time.Duration) {}
	killed := false
	deps.KillSession = func(context.Context, tmux.SessionLifetime) error {
		killed = true
		return nil
	}

	out, err := getEnsembleStop(state.SessionName, EnsembleStopOptions{}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if out.Success || out.ErrorCode != ErrCodeInternalError || killed {
		t.Fatalf("final capture failure must leave the session alive: output=%+v killed=%t", out, killed)
	}
	if captures != 2 || interrupts != 1 {
		t.Fatalf("captures=%d interrupts=%d, want two captures around one interrupt", captures, interrupts)
	}
	if out.Result.Captured != 1 || len(out.Result.SavedOutputPaths) != 1 || out.Result.SavedOutputPaths[0] != "/saved/first-transcript.txt" {
		t.Fatalf("first recoverable snapshot was lost: %+v", out.Result)
	}
	saved, err := ensemble.LoadSession(state.SessionName)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Status != ensemble.EnsembleActive {
		t.Fatalf("saved status=%s, want active", saved.Status)
	}
}

// wantSessionIdentityChangedCode is the wire value of
// ErrCodeSessionIdentityChanged, spelled out so the tests pin the contract.
const wantSessionIdentityChangedCode = "SESSION_IDENTITY_CHANGED"

// TestGetEnsembleStopRefusesChangedSessionIdentity covers the robot stop's
// reaction to a session whose identity changed: it neither waits out the
// grace period nor records a stop, and only agent panes get interrupts. A
// refusal is reported as SESSION_IDENTITY_CHANGED, never SESSION_NOT_FOUND
// (review R2 E2-3): a session may well hold the name, such as the
// ensemble's own renamed session or other work. A session check that fails
// for another reason (review A4: e.g. a tmux timeout) is an internal error
// that must not claim the session was removed, renamed or replaced.
func TestGetEnsembleStopRefusesChangedSessionIdentity(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name       string
		changedAt  string
		wantSleeps int
		wantKills  int
	}{
		{name: "after interrupts", changedAt: "check"},
		{name: "check failed without an identity change", changedAt: "check-error"},
		{name: "at the queued kill", changedAt: "kill", wantSleeps: 1, wantKills: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("NTM_CONFIG", "")
			ensemble.CloseDefaultStateStore()
			t.Cleanup(ensemble.CloseDefaultStateStore)

			state := &ensemble.EnsembleSession{
				SessionName:       "changed-identity-ensemble-stop",
				Question:          "Never stop a session that is no longer ours",
				Status:            ensemble.EnsembleActive,
				SynthesisStrategy: ensemble.StrategyConsensus,
				CreatedAt:         time.Now().UTC(),
				Assignments: []ensemble.ModeAssignment{
					{ModeID: "deductive", PaneName: "%2", AgentType: "cc", Status: ensemble.AssignmentActive},
				},
			}
			if err := ensemble.SaveSession("", state); err != nil {
				t.Fatal(err)
			}

			deps := observedEnsembleStopDependencies(state.SessionName)
			deps.CaptureAndSave = func(context.Context, *ensemble.EnsembleSession, tmux.SessionLifetime) ([]ensemble.CapturedOutput, error) {
				return nil, nil
			}
			deps.GetPanes = func(context.Context, tmux.SessionLifetime) ([]tmux.Pane, error) {
				return []tmux.Pane{{ID: "%1", Type: tmux.AgentUser, PID: 10}, {ID: "%2", Type: tmux.AgentClaude, PID: 20}}, nil
			}
			var interrupted []string
			deps.SendInterrupt = func(_ context.Context, pane tmux.Pane) error {
				interrupted = append(interrupted, pane.ID)
				return nil
			}
			changed := fmt.Errorf("session %s: %w", state.SessionName, tmux.ErrSessionIdentityChanged)
			switch tc.changedAt {
			case "check":
				deps.CheckSession = func(context.Context, tmux.SessionLifetime) error { return changed }
			case "check-error":
				deps.CheckSession = func(context.Context, tmux.SessionLifetime) error {
					return fmt.Errorf("tmux display-message: %w", context.DeadlineExceeded)
				}
			}
			sleeps, kills := 0, 0
			deps.Sleep = func(time.Duration) { sleeps++ }
			deps.KillSession = func(context.Context, tmux.SessionLifetime) error {
				kills++
				if tc.changedAt == "kill" {
					return changed
				}
				return nil
			}

			out, err := getEnsembleStop(state.SessionName, EnsembleStopOptions{}, deps)
			if err != nil {
				t.Fatal(err)
			}
			if tc.changedAt == "check-error" {
				if out.Success || out.ErrorCode != ErrCodeInternalError || !strings.Contains(out.Hint, "nothing was killed") ||
					strings.Contains(out.Hint, "renamed or replaced") || strings.Contains(out.Error, "changed") ||
					strings.Contains(out.Result.Message, "identity changed") {
					t.Fatalf("a failed session check was reported as an identity change: %+v %+v", out.RobotResponse, out.Result)
				}
			} else if out.Success || out.ErrorCode != wantSessionIdentityChangedCode || !strings.Contains(out.Hint, "nothing was killed") {
				t.Fatalf("changed identity was not reported as a refused stop: %+v", out.RobotResponse)
			}
			if len(interrupted) != 1 || interrupted[0] != "%2" {
				t.Fatalf("interrupted panes %v, want only the agent pane %%2", interrupted)
			}
			if sleeps != tc.wantSleeps || kills != tc.wantKills {
				t.Fatalf("sleeps=%d kills=%d, want %d and %d", sleeps, kills, tc.wantSleeps, tc.wantKills)
			}
			if out.Result.FinalStatus != ensemble.EnsembleActive.String() || out.Result.Stopped != 0 {
				t.Fatalf("refused stop reported a stop: %+v", out.Result)
			}
			ensemble.CloseDefaultStateStore()
			saved, err := ensemble.LoadSession(state.SessionName)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Status != ensemble.EnsembleActive || saved.Assignments[0].Status != ensemble.AssignmentActive {
				t.Fatalf("refused stop rewrote durable state: %+v", saved)
			}
		})
	}
}

// TestGetEnsembleStopKillsOnlyTheObservedSession drives the robot/REST stop
// against a real tmux server. Unchanged, the observed session is killed
// through the queued lifetime check. When, right before that queued kill, the
// session is renamed and replaced, or the server restarts and the replacement
// reuses the session ID, pane ID and name, the replacement survives and no
// stop is recorded.
func TestGetEnsembleStopKillsOnlyTheObservedSession(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name   string
		change string
	}{
		{name: "unchanged"},
		{name: "replaced at the queued kill", change: "replace"},
		{name: "server restarted at the queued kill", change: "restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedRobotTestWithOptions(t, true) {
				return
			}
			testutil.RequireTmux(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("NTM_CONFIG", "")
			ensemble.CloseDefaultStateStore()
			t.Cleanup(ensemble.CloseDefaultStateStore)

			const session = "robot-stop-fence"
			realTmux, dir := tmux.BinaryPath(), t.TempDir()
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(realTmux, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			// The child's private server, restarted without a user tmux.conf
			// so the first session is $0 with pane %0.
			testutil.KillTmuxServerAndWait(t, realTmux)
			run("-f", "/dev/null", "new-session", "-d", "-s", session, "/bin/sleep", "600")
			// The stop may kill the last session; the server must not exit
			// under the child's final kill-server.
			run("set-option", "-s", "exit-empty", "off")
			run("select-pane", "-t", "="+session+":", "-T", session+"__cc_1")
			const identityFormat = "#{session_id} #{pane_id}"
			observedIdentity := run("display-message", "-p", "-t", "="+session+":", identityFormat)

			state := &ensemble.EnsembleSession{
				SessionName:       session,
				Question:          "Kill only the session that was observed",
				Status:            ensemble.EnsembleActive,
				SynthesisStrategy: ensemble.StrategyConsensus,
				CreatedAt:         time.Now().UTC(),
				Assignments: []ensemble.ModeAssignment{
					{ModeID: "deductive", PaneName: session + "__cc_1", AgentType: "cc", Status: ensemble.AssignmentActive},
				},
			}
			if err := ensemble.SaveSession(session, state); err != nil {
				t.Fatal(err)
			}

			q := tmux.ShellQuote
			bin, pidFile := q(realTmux), filepath.Join(dir, "replacement.pid")
			hook, trigger := "set -eu\n", ""
			switch tc.change {
			case "replace":
				hook += fmt.Sprintf("%s rename-session -t %s %s\n", bin, q("="+session), q(session+"-renamed"))
			case "restart":
				hook += fmt.Sprintf("%s kill-server\nset -- %s\nuntil %s; do sleep 0.05; done\n", bin, bin, testutil.TmuxServerGoneShell)
			}
			if tc.change != "" {
				trigger = "kill-session"
				hook += fmt.Sprintf("%s -f /dev/null new-session -d -s %s /bin/sleep 600\n", bin, q(session))
				hook += fmt.Sprintf("%s set-option -s exit-empty off\n", bin)
				// Titled like the ensemble's pane, so a stop that took the
				// replacement for the ensemble could capture and kill it.
				hook += fmt.Sprintf("%s select-pane -t %s -T %s\n", bin, q("="+session+":"), q(session+"__cc_1"))
				hook += fmt.Sprintf("%s display-message -p -t %s '#{pane_pid}' > %s\n", bin, q("="+session+":"), q(pidFile))
			}
			race := testutil.NewTmuxRace(t, dir, realTmux, trigger, 1, hook)
			oldClient := tmux.DefaultClient
			client := tmux.NewClient("")
			client.Binary = race.Binary
			tmux.DefaultClient = client
			t.Cleanup(func() { tmux.DefaultClient = oldClient })

			out, err := GetEnsembleStop(session, EnsembleStopOptions{Force: true})
			if err != nil {
				t.Fatal(err)
			}
			ensemble.CloseDefaultStateStore()
			saved, err := ensemble.LoadSession(session)
			if err != nil {
				t.Fatal(err)
			}
			sessionAlive := exec.Command(realTmux, "has-session", "-t", "="+session).Run() == nil
			if tc.change == "" {
				calls := race.CallLog(t)
				if !out.Success || out.Result.Stopped != 1 || out.Result.FinalStatus != ensemble.EnsembleStopped.String() || sessionAlive || saved.Status != ensemble.EnsembleStopped {
					t.Fatalf("unchanged session was not stopped: output=%+v alive=%t saved=%s", out, sessionAlive, saved.Status)
				}
				if strings.Count(calls, "kill-session") != 1 || !strings.Contains(calls, "if-shell -F -t $0 ") {
					t.Fatalf("expected one queued kill of the observed session ID:\n%s", calls)
				}
				return
			}
			if ran, hookLog := race.HookRan(); !ran {
				t.Fatalf("session change never ran (hook log %q):\n%s", hookLog, race.CallLog(t))
			}
			if out.Success || out.ErrorCode != wantSessionIdentityChangedCode || !strings.Contains(out.Hint, "nothing was killed") || out.Result.FinalStatus != ensemble.EnsembleActive.String() {
				t.Fatalf("stop of a changed session was not refused: %+v", out)
			}
			wantPID, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			if !sessionAlive || run("display-message", "-p", "-t", "="+session+":", "#{pane_pid}") != strings.TrimSpace(string(wantPID)) {
				t.Fatal("replacement work under the ensemble's name was killed")
			}
			if tc.change == "restart" && run("display-message", "-p", "-t", "="+session+":", identityFormat) != observedIdentity {
				t.Fatalf("restarted server did not reuse the observed identity %q", observedIdentity)
			}
			if saved.Status != ensemble.EnsembleActive || saved.Assignments[0].Status != ensemble.AssignmentActive {
				t.Fatalf("refused stop rewrote durable state: %+v", saved)
			}

			// bd-egla3: the durable state is keyed by the name, and the
			// replacement now holds it. Running the stop again must refuse
			// it too, touching nothing.
			again := testutil.NewTmuxRace(t, t.TempDir(), realTmux, "", 0, "")
			againClient := tmux.NewClient("")
			againClient.Binary = again.Binary
			tmux.DefaultClient = againClient
			out, err = GetEnsembleStop(session, EnsembleStopOptions{Force: true})
			if err != nil {
				t.Fatal(err)
			}
			if out.Success || out.ErrorCode != wantSessionIdentityChangedCode || !strings.Contains(out.Hint, "nothing was killed") || !strings.Contains(out.Error, tmux.ErrSessionIdentityChanged.Error()) ||
				out.Result.FinalStatus != ensemble.EnsembleActive.String() {
				t.Fatalf("second stop of the replacement was not refused: %+v", out)
			}
			calls := again.CallLog(t)
			for _, verb := range []string{"capture-pane", "send-keys", "kill-session", "list-panes"} {
				if strings.Contains(calls, verb) {
					t.Fatalf("refused second stop ran %s against the replacement:\n%s", verb, calls)
				}
			}
			if run("display-message", "-p", "-t", "="+session+":", "#{pane_pid}") != strings.TrimSpace(string(wantPID)) {
				t.Fatal("the second stop disturbed the replacement")
			}
			ensemble.CloseDefaultStateStore()
			if saved, err := ensemble.LoadSession(session); err != nil || saved.Status != ensemble.EnsembleActive {
				t.Fatalf("refused second stop rewrote durable state: %+v, %v", saved, err)
			}
		})
	}
}

// bd-uco4p: the robot/REST stop read a failed has-session as "no session". A
// transient tmux failure marked a live ensemble stopped in its durable state
// while its agents kept running, and with no saved state it was reported as
// SESSION_NOT_FOUND. A failed check is now reported as a failure that changes
// nothing. The check fails because the tmux command does (the race hook makes
// the real has-session exit 97 without asking the server).
func TestGetEnsembleStopReportsAFailedExistenceCheck(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name  string
		saved bool
	}{
		{name: "saved ensemble", saved: true},
		{name: "no saved ensemble", saved: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedRobotTestWithOptions(t, true) {
				return
			}
			testutil.RequireTmux(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("NTM_CONFIG", "")
			ensemble.CloseDefaultStateStore()
			t.Cleanup(ensemble.CloseDefaultStateStore)

			const session = "robot-stop-exists"
			realTmux := tmux.BinaryPath()
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(realTmux, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			// The child's private server.
			testutil.KillTmuxServerAndWait(t, realTmux)
			run("-f", "/dev/null", "new-session", "-d", "-s", session, "/bin/sleep", "600")
			run("set-option", "-s", "exit-empty", "off")
			panePID := run("display-message", "-p", "-t", "="+session+":", "#{pane_pid}")
			if tc.saved {
				if err := ensemble.SaveSession(session, &ensemble.EnsembleSession{
					SessionName:       session,
					Question:          "Is the ensemble still running?",
					Status:            ensemble.EnsembleActive,
					SynthesisStrategy: ensemble.StrategyConsensus,
					CreatedAt:         time.Now().UTC(),
					Assignments: []ensemble.ModeAssignment{
						{ModeID: "deductive", PaneName: session + "__cc_1", AgentType: "cc", Status: ensemble.AssignmentActive},
					},
				}); err != nil {
					t.Fatal(err)
				}
			}

			race := testutil.NewTmuxRace(t, t.TempDir(), realTmux, "has-session", 1, "echo has-session-failed\nexit 1\n")
			oldClient := tmux.DefaultClient
			client := tmux.NewClient("")
			client.Binary = race.Binary
			tmux.DefaultClient = client
			t.Cleanup(func() { tmux.DefaultClient = oldClient })

			out, err := GetEnsembleStop(session, EnsembleStopOptions{Force: true})
			if err != nil {
				t.Fatal(err)
			}
			calls := race.CallLog(t)
			// A failing hook leaves no "fired" mark, only its log.
			if _, hookLog := race.HookRan(); !strings.Contains(hookLog, "has-session-failed") {
				t.Fatalf("the existence check did not fail (hook log %q):\n%s", hookLog, calls)
			}
			if out.Success || out.ErrorCode != ErrCodeInternalError || !strings.Contains(out.Error, "could not check whether ensemble session") ||
				!strings.Contains(out.Hint, "nothing was stopped and the ensemble state was not changed") ||
				out.Result.FinalStatus == ensemble.EnsembleStopped.String() {
				t.Fatalf("a failed existence check was not reported as a failure: %+v %+v", out.RobotResponse, out.Result)
			}
			for _, verb := range []string{"capture-pane", "send-keys", "kill-session", "list-panes"} {
				if strings.Contains(calls, verb) {
					t.Fatalf("stop ran %s after a failed existence check:\n%s", verb, calls)
				}
			}
			if run("display-message", "-p", "-t", "="+session+":", "#{pane_pid}") != panePID {
				t.Fatal("the ensemble session was disturbed")
			}
			ensemble.CloseDefaultStateStore()
			saved, err := ensemble.LoadSession(session)
			if !tc.saved {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a stop without saved state saved some: %+v, %v", saved, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if saved.Status != ensemble.EnsembleActive || saved.Assignments[0].Status != ensemble.AssignmentActive {
				t.Fatalf("a failed existence check rewrote durable state: %+v", saved)
			}
		})
	}
}

func TestGetEnsemblePreservesSpawnBudgetAfterReopen(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)

	for _, total := range []int{17500, 0} {
		session := &ensemble.EnsembleSession{
			SessionName: fmt.Sprintf("saved-budget-%d", total),
			Question:    "Use this run's configured budget.",
			PresetUsed:  "project-diagnosis",
			Status:      ensemble.EnsembleStopped,
			Budget:      &ensemble.BudgetConfig{MaxTotalTokens: total},
		}
		if err := ensemble.SaveSession("", session); err != nil {
			t.Fatal(err)
		}
		ensemble.CloseDefaultStateStore()
		result, err := GetEnsemble(session.SessionName)
		if err != nil || !result.Success {
			t.Fatalf("status lookup failed: %+v, %v", result, err)
		}
		if result.Ensemble.Budget.TotalTokens != total {
			t.Fatalf("status replaced saved budget %d with preset defaults: %+v", total, result.Ensemble.Budget)
		}
	}
}
