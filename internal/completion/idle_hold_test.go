package completion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
)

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
