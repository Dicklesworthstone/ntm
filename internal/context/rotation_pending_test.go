package context

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
)

func TestRotator_GetPendingRotations_Empty(t *testing.T) {
	t.Parallel()
	r := NewRotator(RotatorConfig{})

	got := r.GetPendingRotations()
	if len(got) != 0 {
		t.Errorf("GetPendingRotations() on empty rotator returned %d items; want 0", len(got))
	}
}

func TestRotator_GetPendingRotations_Multiple(t *testing.T) {
	t.Parallel()
	r := NewRotator(RotatorConfig{})

	r.pending["agent-1"] = &PendingRotation{
		AgentID:     "agent-1",
		SessionName: "session-a",
		PaneID:      "pane-1",
		CreatedAt:   time.Now(),
	}
	r.pending["agent-2"] = &PendingRotation{
		AgentID:     "agent-2",
		SessionName: "session-b",
		PaneID:      "pane-2",
		CreatedAt:   time.Now(),
	}

	got := r.GetPendingRotations()
	if len(got) != 2 {
		t.Fatalf("GetPendingRotations() returned %d items; want 2", len(got))
	}

	ids := map[string]bool{}
	for _, p := range got {
		ids[p.AgentID] = true
	}
	if !ids["agent-1"] || !ids["agent-2"] {
		t.Errorf("GetPendingRotations() missing expected agent IDs; got %v", ids)
	}
}

func TestRotator_GetPendingRotation_Exists(t *testing.T) {
	t.Parallel()
	r := NewRotator(RotatorConfig{})

	expected := &PendingRotation{
		AgentID:     "agent-1",
		SessionName: "test-session",
		PaneID:      "pane-5",
	}
	r.pending["agent-1"] = expected

	got := r.GetPendingRotation("agent-1")
	if got != expected {
		t.Errorf("GetPendingRotation(%q) returned different pointer", "agent-1")
	}
	if got.SessionName != "test-session" {
		t.Errorf("GetPendingRotation(%q).SessionName = %q; want %q", "agent-1", got.SessionName, "test-session")
	}
}

func TestRotator_GetPendingRotation_Missing(t *testing.T) {
	t.Parallel()
	r := NewRotator(RotatorConfig{})

	got := r.GetPendingRotation("nonexistent")
	if got != nil {
		t.Errorf("GetPendingRotation(%q) = %v; want nil", "nonexistent", got)
	}
}

func TestRotator_HasPendingRotation(t *testing.T) {
	t.Parallel()
	r := NewRotator(RotatorConfig{})

	r.pending["agent-1"] = &PendingRotation{AgentID: "agent-1"}

	tests := []struct {
		agentID string
		want    bool
	}{
		{"agent-1", true},
		{"agent-2", false},
		{"", false},
	}

	for _, tc := range tests {
		got := r.HasPendingRotation(tc.agentID)
		if got != tc.want {
			t.Errorf("HasPendingRotation(%q) = %v; want %v", tc.agentID, got, tc.want)
		}
	}
}

// TestRotator_EnqueuePendingRotation covers the external-trigger entry point
// used by the coordinator's transcript-usage check (bd-rpmg8): it must land in
// both the rotator's in-memory pending map (so ConfirmRotation can execute it)
// and the persistent store the CLI 'rotate context pending' surface reads.
func TestRotator_EnqueuePendingRotation(t *testing.T) {
	// Not parallel: redirects the package-level DefaultPendingRotationStore.
	origStore := DefaultPendingRotationStore
	DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	t.Cleanup(func() { DefaultPendingRotationStore = origStore })

	r := NewRotator(RotatorConfig{Config: config.ContextRotationConfig{
		ConfirmTimeoutSec: 300,
	}})

	p := r.EnqueuePendingRotation("sess", "sess__cc_1", "%3", 91.5, RotationTriggerUsagePercent, 85, "/work")
	if p == nil {
		t.Fatal("EnqueuePendingRotation returned nil")
	}
	if p.AgentID != "sess__cc_1" || p.SessionName != "sess" || p.PaneID != "%3" ||
		p.ContextPercent != 91.5 || p.WorkDir != "/work" ||
		p.Trigger != RotationTriggerUsagePercent || p.TriggerThreshold != 85 {
		t.Fatalf("pending = %+v", p)
	}
	if remaining := p.RemainingSeconds(); remaining < 290 || remaining > 300 {
		t.Errorf("request lifetime = %ds, want the configured 300s", remaining)
	}
	if !r.HasPendingRotation("sess__cc_1") {
		t.Error("pending rotation missing from rotator memory")
	}
	stored, err := GetPendingRotationByID("sess__cc_1")
	if err != nil {
		t.Fatal(err)
	}
	// bd-e6a3z: the trigger and its threshold persist with the request, so a
	// confirmation in another process judges it against what raised it.
	if stored == nil || stored.ContextPercent != 91.5 || stored.Trigger != RotationTriggerUsagePercent || stored.TriggerThreshold != 85 {
		t.Fatalf("stored pending = %+v, want persisted entry at 91.5%% raised by usage_percent at 85", stored)
	}

	// Re-enqueueing while pending returns the existing entry unchanged.
	again := r.EnqueuePendingRotation("sess", "sess__cc_1", "%3", 95.0, RotationTriggerTokensAbove, 100000, "/work")
	if again != p {
		t.Error("re-enqueue created a new pending rotation instead of returning the existing one")
	}
	if again.ContextPercent != 91.5 || again.Trigger != RotationTriggerUsagePercent {
		t.Errorf("re-enqueue mutated pending: %+v", again)
	}

	// An expired in-memory entry is replaced with a fresh one.
	r.mu.Lock()
	r.pending["sess__cc_1"].TimeoutAt = time.Now().Add(-time.Minute)
	r.mu.Unlock()
	replaced := r.EnqueuePendingRotation("sess", "sess__cc_1", "%3", 97.0, RotationTriggerSessionAge, 8, "/work")
	if replaced == p {
		t.Fatal("expired pending rotation was not replaced")
	}
	if replaced.ContextPercent != 97.0 || replaced.IsExpired() || replaced.Trigger != RotationTriggerSessionAge || replaced.TriggerThreshold != 8 {
		t.Fatalf("replacement pending = %+v", replaced)
	}
}

// bd-e6a3z: a confirmation that left the rotation due (compaction did not
// resolve what raised the request) reopens the stored request for any action.
// Recorded as a failed claim instead, it hid nothing from the coordinator but
// refused the rotate the result asks for ("already selected compact") until
// the same compact was retried.
func TestFinishConfirmationReopensARequestLeftDue(t *testing.T) {
	store := NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	if err := store.Add(&PendingRotation{AgentID: "sess__cc_1", SessionName: "sess", PaneID: "%3", ContextPercent: 95,
		CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claimed, release, err := store.BeginConfirmation(t.Context(), "sess__cc_1", ConfirmCompact, false)
	if err != nil {
		t.Fatal(err)
	}
	// As ConfirmRotationContext reports it (decoded so the wire field is what
	// is exercised).
	var due RotationResult
	if err := json.Unmarshal([]byte(`{"success":false,"state":"pending","error":"compaction succeeded but usage 85.0% is still above the 80.0% threshold that raised the request; rotation is still due and the request remains pending","rotation_due":true}`), &due); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishConfirmation(t.Context(), claimed, due); err != nil {
		t.Fatal(err)
	}
	release()

	open, err := store.Get("sess__cc_1")
	if err != nil || open == nil {
		t.Fatalf("request left due is no longer pending: %+v, %v", open, err)
	}
	if open.SelectedAction != "" || open.ExecutionState != "" || open.ExecutionID != "" ||
		open.Result == nil || !strings.Contains(open.Result.Error, "rotation is still due") {
		t.Fatalf("request left due = %+v (result %+v), want it open with the outcome as its last result", open, open.Result)
	}
	// The operator can now choose rotate without --retry.
	again, releaseAgain, err := store.BeginConfirmation(t.Context(), "sess__cc_1", ConfirmRotate, false)
	if err != nil {
		t.Fatalf("rotate after a compaction that left the rotation due: %v", err)
	}
	releaseAgain()
	if again.SelectedAction != ConfirmRotate || again.Result != nil {
		t.Fatalf("new claim = %+v", again)
	}
}

// bd-e6a3z: a request stored by a build that did not record triggers has no
// trigger or threshold. It must still load, and be judged against
// context_rotation.rotate_threshold, as it always was.
func TestPendingRotationWithoutTriggerLoadsAndUsesRotateThreshold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	timeout := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	legacy := `{"agent_id":"sess__cc_1","session_name":"sess","pane_id":"%3","context_percent":96,"created_at":"2026-12-01T00:00:00Z","timeout_at":"` + timeout + `","work_dir":"/work","pane_pid":42,"pane_type":"cc"}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewPendingRotationStoreWithPath(path).Get("sess__cc_1")
	if err != nil || loaded == nil {
		t.Fatalf("legacy request did not load: %+v, %v", loaded, err)
	}
	if loaded.Trigger != "" || loaded.TriggerThreshold != 0 || loaded.ContextPercent != 96 || loaded.PanePID != 42 {
		t.Fatalf("legacy request = %+v", loaded)
	}
	if bar := loaded.requestBar(0.90); bar != (rotationBar{RotationTriggerRotateThreshold, 90}) {
		t.Fatalf("legacy request judged against %+v, want rotate_threshold at 90%%", bar)
	}
	// 96% -> 88% under a 90% rotate_threshold resolves it, as before.
	compaction := &CompactionResult{Success: true, UsageBefore: 96, UsageAfter: 88, TokensBefore: 192000, TokensAfter: 176000}
	if resolved, why := loaded.requestBar(0.90).compactionResolves(compaction); !resolved {
		t.Fatalf("legacy request not resolved by 96%% -> 88%% under 90%%: %s", why)
	}
	if resolved, _ := loaded.requestBar(0.85).compactionResolves(compaction); resolved {
		t.Fatal("legacy request resolved by 88% under an 85% rotate_threshold")
	}
}
