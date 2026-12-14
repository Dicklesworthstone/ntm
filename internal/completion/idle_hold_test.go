package completion

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
)

func TestIdleTimeoutRetriesUntilDurable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const session = "idle-retry"
	store := assignment.NewStore(session)
	a, err := store.Assign("bd-stalled", "Task", 1, "codex", "CodexOne", "work")
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	d := NewWithConfig(session, store, cfg)
	if d.checkIdle(a, "silent", a.AssignedAt) != nil {
		t.Fatal("timed out on first observation")
	}
	target := assignmentTargetKey(a)
	d.activityTracker[target].lastOutputTime = time.Now().Add(-2 * cfg.IdleThreshold)
	first := d.checkIdle(a, "silent", a.AssignedAt)
	if first == nil {
		t.Fatal("expected idle timeout")
	}
	// Model a failed write with no change to the underlying assignment.
	d.Store = assignment.NewStore("no-such-generation")
	if applied, _ := d.persistCompletionEvent(t.Context(), a, first); applied {
		t.Fatal("persisted to a ledger without this generation")
	}
	d.Store = store
	retry := d.checkIdle(a, "silent", a.AssignedAt)
	if retry == nil || retry.Method != MethodIdle {
		t.Fatal("lost the idle event while the pane remained silent")
	}
	retry.IsFailed, retry.FailReason = true, "stalled"
	if ok, err := d.persistCompletionEvent(t.Context(), a, retry); err != nil || !ok {
		t.Fatalf("retry applied=%v err=%v", ok, err)
	}
	if row := store.Get(a.BeadID); row.Status != assignment.StatusFailed || row.PendingCompletionEventID == "" {
		t.Fatalf("missing durable failure: %+v", row)
	}
}

func TestUnscannedHoldReportsByAttemptAndCondition(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	var warnings []string
	cfg := DefaultConfig()
	cfg.ReportProblem = func(_ *assignment.Assignment, message string) { warnings = append(warnings, message) }
	d := NewWithConfig("held", assignment.NewStore("held"), cfg)
	a := &assignment.Assignment{BeadID: "bd-held", OccupancyKey: "%8", Status: assignment.StatusClaimed,
		DispatchState: assignment.DispatchSending, AssignedAt: old, DispatchStartedAt: &now, IdempotencyKey: "one"}
	d.reportUnscannedHold(a, now)
	if len(warnings) != 0 {
		t.Fatal("warned about a just-started retry")
	}
	a.DispatchStartedAt = &old
	d.reportUnscannedHold(a, now)
	d.reportUnscannedHold(a, now.Add(time.Second))
	d.reportUnscannedHold(a, now.Add(time.Minute))
	a.IdempotencyKey = "two"
	d.reportUnscannedHold(a, now.Add(time.Minute))
	a.DispatchState = assignment.DispatchPending
	d.reportUnscannedHold(a, now.Add(time.Minute))
	a.ClearState = assignment.ClearStateLeasesReleased
	d.reportUnscannedHold(a, now.Add(time.Minute))
	if len(warnings) != 5 || !strings.Contains(warnings[0], "outcome unknown") ||
		!strings.Contains(warnings[3], "delivery pending") || !strings.Contains(warnings[4], "cleanup") {
		t.Fatalf("warnings = %q", warnings)
	}
}

func TestIdleHoldRequiresSafePaneAndSentAssignment(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ProjectDir = t.TempDir()
	calls := 0
	var readErr error
	cfg.IdleHoldReason = func(_ context.Context, project string, current *assignment.Assignment) (string, error) {
		if project != cfg.ProjectDir || current.BeadID != "held" {
			t.Fatalf("checked wrong assignment: project=%s assignment=%+v", project, current)
		}
		calls++
		return "operator hold", readErr
	}
	d := &CompletionDetector{Config: cfg}
	now := time.Now()
	a := &assignment.Assignment{
		BeadID: "held", ClaimActor: "Owner", Status: assignment.StatusAssigned,
		DispatchState: assignment.DispatchSent, OccupancyKey: "%1", AssignedAt: now,
	}
	idle := statuspkg.PaneObservation{Current: statuspkg.StateObservation{
		Status:     statuspkg.AgentStatus{State: statuspkg.StateIdle},
		Freshness:  statuspkg.FreshnessFresh,
		ObservedAt: now,
		Confidence: 0.95,
	}}
	busy := idle
	busy.Current.Status.State = statuspkg.StateWorking
	if event := d.checkIdleHold(t.Context(), a, now, busy); event != nil || calls != 0 {
		t.Fatalf("retired busy assignment: %+v checks=%d", event, calls)
	}
	stale := idle
	stale.Current.ObservedAt = now.Add(-time.Minute)
	if event := d.checkIdleHold(t.Context(), a, now, stale); event != nil || calls != 0 {
		t.Fatalf("retired on stale observation: %+v checks=%d", event, calls)
	}
	a.DispatchState = assignment.DispatchSending
	if event := d.checkIdleHold(t.Context(), a, now, idle); event != nil || calls != 0 {
		t.Fatalf("retired ambiguous send: %+v checks=%d", event, calls)
	}
	a.DispatchState = assignment.DispatchSent
	readErr = errors.New("tracker changed")
	if event := d.checkIdleHold(t.Context(), a, now, idle); event != nil || calls != 1 {
		t.Fatalf("retired on read error: %+v checks=%d", event, calls)
	}
	readErr = nil
	event := d.checkIdleHold(t.Context(), a, now, idle)
	if event == nil || !event.IsFailed || event.Method != MethodTrackerHold || event.FailReason != "operator hold" || event.BeadID != a.BeadID {
		t.Fatalf("expected failed event for held work: %+v", event)
	}
}
