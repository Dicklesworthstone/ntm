package robot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func useFailingTmuxBinary(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 'permission denied while connecting to tmux server' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatalf("write fake tmux binary: %v", err)
	}
	t.Setenv("NTM_TMUX_BINARY", path)
}

func TestGetWaitContextReturnsCanceledBeforeTmuxLookup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	response, exitCode := GetWaitContext(ctx, WaitOptions{
		Session:   "does-not-need-a-live-session",
		Condition: WaitConditionIdle,
		WaitID:    "cancelled-wait",
	})
	if exitCode != 1 {
		t.Fatalf("GetWaitContext() exit code = %d, want 1", exitCode)
	}
	if response.Success || response.ErrorCode != "CANCELED" {
		t.Fatalf("GetWaitContext() response = %+v, want CANCELED failure", response.RobotResponse)
	}
	if response.WaitID != "cancelled-wait" {
		t.Fatalf("WaitID = %q, want cancelled-wait", response.WaitID)
	}
}

func TestGetWaitContextSurfacesTmuxLookupFailure(t *testing.T) {
	useFailingTmuxBinary(t)

	response, exitCode := GetWaitContext(context.Background(), WaitOptions{
		Session:   "project",
		Condition: WaitConditionIdle,
		Timeout:   time.Second,
	})
	if exitCode != 1 {
		t.Fatalf("GetWaitContext() exit code = %d, want 1", exitCode)
	}
	if response.Success || response.ErrorCode != ErrCodeInternalError {
		t.Fatalf("GetWaitContext() response = %+v, want INTERNAL_ERROR failure", response.RobotResponse)
	}
}

func useColdStartWaitTmux(t *testing.T, project string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tmux")
	script := `#!/bin/sh
case "$1" in
has-session) exit 0 ;;
list-panes)
  if [ "$2" = "-s" ]; then
    if [ "$NTM_WAIT_SCOPE_FAILURE" = "unavailable" ]; then
      echo 'permission denied while listing panes' >&2
      exit 1
    fi
    printf '%s\n' "$NTM_WAIT_SCOPE_PANES"
  elif [ "$2" = "-t" ]; then
    case "$3" in
    %1) printf '%%1_NTM_SEP_%s\n' "$NTM_WAIT_SCOPE_PROJECT" ;;
    %2) printf '%%2_NTM_SEP_%s\n' "$NTM_WAIT_SCOPE_OTHER_PROJECT" ;;
    *) exit 2 ;;
    esac
  else
    exit 2
  fi
  ;;
*) echo 'unexpected tmux command' >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_WAIT_SCOPE_PROJECT", project)
	t.Setenv("NTM_WAIT_SCOPE_OTHER_PROJECT", "")
	t.Setenv("NTM_WAIT_SCOPE_FAILURE", "")
	t.Setenv("NTM_WAIT_SCOPE_PANES", coldStartWaitPane("%1", "1", false))
	previous := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	tmux.DefaultClient.Binary = path
	t.Cleanup(func() { tmux.DefaultClient = previous })
}

func coldStartWaitPane(id, index string, dead bool) string {
	deadFlag := "0"
	if dead {
		deadFlag = "1"
	}
	return strings.Join([]string{id, index, "cold-wait__cod_" + index, "codex", "120", "40", "0", "101", "0", "", "", "", deadFlag, "[]"}, tmux.FieldSeparator)
}

func TestGetWaitColdStartResolvesProjectScopedAttention(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project, unrelated := tempDirCanonical(t), tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	for _, condition := range []string{
		WaitConditionMailPending, WaitConditionMailAckRequired,
		WaitConditionAttention, WaitConditionActionRequired,
		WaitConditionReservationConflict, WaitConditionFileConflict,
		WaitConditionMailPending + "," + WaitConditionMailAckRequired,
	} {
		t.Run(condition, func(t *testing.T) {
			store := newTestAttentionStore(t)
			if row, err := store.GetRuntimeSession("cold-wait"); err != nil || row != nil {
				t.Fatalf("expected an unobserved runtime session: row=%+v err=%v", row, err)
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			// Earlier events from another project must not satisfy this session's
			// wait, including broad attention/action_required predicates.
			for _, dir := range []string{unrelated, project} {
				feed.PublishMailPending(dir, "GreenStone", "BlueLake", "New work", 1, "")
				feed.PublishMailAckRequired(dir, "GreenStone", "BlueLake", "Please acknowledge", 2, "")
				for _, kind := range []string{"reservation_conflict", "file_conflict"} {
					event, ok := normalizedCoordinationProblemEvent(time.Now().UTC(), "", adapters.CoordinationProblem{
						Kind: kind, Severity: "warning", Summary: kind + " needs attention",
						Agents: []string{"BlueLake", "GreenStone"}, Paths: []string{"main.go"},
					})
					if !ok {
						t.Fatalf("unsupported coordination problem fixture %q", kind)
					}
					event.Details["project_dir"] = dir
					feed.Append(event)
				}
			}
			response, code := GetWaitContext(t.Context(), WaitOptions{
				Session: "cold-wait", Condition: condition, Timeout: 2 * time.Second,
				PollInterval: time.Millisecond, SinceCursor: 0, SinceCursorSet: true,
			})
			if code != 0 || !response.Success || response.WakePayload == nil || response.WakePayload.TriggerEvent == nil {
				t.Fatalf("cold-start wait did not wake: code=%d response=%+v", code, response)
			}
			trigger := response.WakePayload.TriggerEvent
			if trigger.Session != "" || trigger.Details["project_dir"] != canonicalAttentionProject(project) {
				t.Fatalf("wait accepted another project's event or required a session-tagged event: %+v", trigger)
			}
		})
	}
}

func TestGetWaitProjectScopeFailurePreservesCursor(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project, unrelated := tempDirCanonical(t), tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	// Saved metadata cannot stand in for live project authority when the
	// current runtime inventory has never observed this session.
	if err := agentmail.SaveSessionAgent("cold-wait", project, &agentmail.SessionAgentInfo{AgentName: "BlueLake", ProjectKey: project}); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []string{"unavailable", "ambiguous", "no_panes", "dead_panes"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("NTM_WAIT_SCOPE_FAILURE", failure)
			switch failure {
			case "ambiguous":
				t.Setenv("NTM_WAIT_SCOPE_OTHER_PROJECT", unrelated)
				t.Setenv("NTM_WAIT_SCOPE_PANES", coldStartWaitPane("%1", "1", false)+"\n"+coldStartWaitPane("%2", "2", false))
			case "no_panes":
				t.Setenv("NTM_WAIT_SCOPE_PANES", "")
			case "dead_panes":
				t.Setenv("NTM_WAIT_SCOPE_PANES", coldStartWaitPane("%1", "1", true))
			}
			store := newTestAttentionStore(t)
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			start := feed.PublishMailPending(unrelated, "GreenStone", "BlueLake", "Before wait", 1, "").Cursor
			feed.PublishMailPending(unrelated, "GreenStone", "BlueLake", "Unrelated new work", 2, "")
			wanted := feed.PublishMailPending(project, "GreenStone", "BlueLake", "Target new work", 3, "")
			opts := WaitOptions{
				Session: "cold-wait", Condition: WaitConditionMailPending, Timeout: 2 * time.Second,
				PollInterval: time.Millisecond, SinceCursor: start, SinceCursorSet: true,
			}
			response, code := GetWaitContext(t.Context(), opts)
			if code != 1 || response.Success || response.TimedOut || response.ErrorCode != ErrCodeInternalError ||
				response.CursorInfo == nil || response.CursorInfo.ObservedCursor != start || response.CursorInfo.NextCursor != start {
				t.Fatalf("unresolved project consumed mail: code=%d response=%+v", code, response)
			}
			// Repair the live observation without creating a runtime projection.
			// Retrying the returned cursor must still deliver the original mail.
			t.Setenv("NTM_WAIT_SCOPE_FAILURE", "")
			t.Setenv("NTM_WAIT_SCOPE_PANES", coldStartWaitPane("%1", "1", false))
			opts.SinceCursor = response.CursorInfo.NextCursor
			retried, code := GetWaitContext(t.Context(), opts)
			if code != 0 || !retried.Success || retried.WakePayload == nil || retried.WakePayload.TriggerEvent == nil || retried.WakePayload.TriggerEvent.Cursor != wanted.Cursor {
				t.Fatalf("retry lost the pending mail or admitted another project: code=%d response=%+v", code, retried)
			}
		})
	}
}

func TestGetWaitProjectScopePreservesExistingAndSessionOnlyWaits(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	isolateSpawnIdentityStorage(t)
	project := tempDirCanonical(t)
	useColdStartWaitTmux(t, project)
	// Every case must succeed without inspecting the live project.
	t.Setenv("NTM_WAIT_SCOPE_FAILURE", "unavailable")
	for _, mode := range []string{"mapped_mail", "global_mail", WaitConditionContextHot, WaitConditionSessionChanged, WaitConditionPaneChanged} {
		t.Run(mode, func(t *testing.T) {
			store := newTestAttentionStore(t)
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			session, condition := "cold-wait", mode
			switch mode {
			case "mapped_mail":
				now := time.Now().UTC()
				if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: session, ProjectPath: project, CollectedAt: now, StaleAfter: now.Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				condition = WaitConditionMailPending
				feed.PublishMailPending(project, "GreenStone", "BlueLake", "New work", 1, "")
			case "global_mail":
				session, condition = "", WaitConditionMailPending
				feed.PublishMailPending(project, "GreenStone", "BlueLake", "New work", 1, "")
			case WaitConditionContextHot:
				feed.Append(NewContextPressureAttentionEvent(session, tmux.Pane{ID: "%1", Index: 1}, 95, 75))
			case WaitConditionSessionChanged:
				feed.Append(AttentionEvent{Session: session, Type: EventTypeSessionCreated, Actionability: ActionabilityInteresting, Severity: SeverityInfo, Summary: "Session created"})
			case WaitConditionPaneChanged:
				feed.Append(AttentionEvent{Session: session, Type: EventTypePaneResized, Actionability: ActionabilityInteresting, Severity: SeverityInfo, Summary: "Pane resized"})
			}
			response, code := GetWaitContext(t.Context(), WaitOptions{
				Session: session, Condition: condition, Timeout: time.Second,
				PollInterval: time.Millisecond, SinceCursor: 0, SinceCursorSet: true,
			})
			if code != 0 || !response.Success {
				t.Fatalf("existing scope or session-only wait required live project resolution: code=%d response=%+v", code, response)
			}
		})
	}
}

func TestGetSnapshotWithOptionsSurfacesTmuxEnumerationFailure(t *testing.T) {
	useFailingTmuxBinary(t)
	// A refused local endpoint makes Agent Mail availability fail immediately;
	// this test isolates the tmux enumeration contract.
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1")

	response, err := GetSnapshotWithOptions(config.Default(), PaginationOptions{})
	if err != nil {
		t.Fatalf("GetSnapshotWithOptions() error = %v", err)
	}
	if response.Success || response.ErrorCode != ErrCodeInternalError {
		t.Fatalf("GetSnapshotWithOptions() response = %+v, want INTERNAL_ERROR failure", response.RobotResponse)
	}
}

func TestWaitForPollOrCancellationInterruptsPendingPoll(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan bool, 1)
	go func() {
		done <- waitForPollOrCancellation(ctx, time.Minute)
	}()

	cancel()
	select {
	case completed := <-done:
		if completed {
			t.Fatal("waitForPollOrCancellation() = true after cancellation, want false")
		}
	case <-time.After(time.Second):
		t.Fatal("waitForPollOrCancellation() did not return after cancellation")
	}
}

func TestGetWaitCancelTargetsOnlyActiveHandle(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	store := openFastRobotStateStore(t, "")
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateRobotWaitHandle(&state.RobotWaitHandle{ID: "active-wait", SessionName: "project"}); err != nil {
		t.Fatalf("create active wait: %v", err)
	}

	response, exitCode := GetWaitCancel("active-wait")
	if exitCode != 0 || !response.Success || !response.Canceled || response.WaitID != "active-wait" {
		t.Fatalf("GetWaitCancel active = %+v, exit %d", response, exitCode)
	}
	response, exitCode = GetWaitCancel("active-wait")
	if exitCode != 1 || response.Success || response.ErrorCode != "WAIT_NOT_FOUND" {
		t.Fatalf("GetWaitCancel completed = %+v, exit %d", response, exitCode)
	}
}

func TestIsValidWaitCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		condition string
		want      bool
	}{
		// Pane-based conditions
		{"idle valid", "idle", true},
		{"complete valid", "complete", true},
		{"generating valid", "generating", true},
		{"healthy valid", "healthy", true},
		{"stalled valid", "stalled", true},
		{"rate_limited valid", "rate_limited", true},
		{"rate_limit_lifted valid", "rate_limit_lifted", true},
		{"converged valid", "converged", true},

		// Attention-based conditions
		{"attention valid", "attention", true},
		{"action_required valid", "action_required", true},
		{"mail_pending valid", "mail_pending", true},
		{"mail_ack_required valid", "mail_ack_required", true},
		{"context_hot valid", "context_hot", true},
		{"reservation_conflict valid", "reservation_conflict", true},
		{"file_conflict valid", "file_conflict", true},
		{"session_changed valid", "session_changed", true},
		{"pane_changed valid", "pane_changed", true},

		// Composed conditions
		{"composed valid", "idle,healthy", true},
		{"composed with spaces", "idle, healthy", true},
		{"three conditions", "idle,healthy,complete", true},
		{"mixed pane and attention", "idle,action_required", true},

		// Invalid conditions
		{"invalid condition", "invalid", false},
		{"empty string", "", false},
		{"partial invalid", "idle,invalid", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isValidWaitCondition(tt.condition)
			if got != tt.want {
				t.Errorf("isValidWaitCondition(%q) = %v, want %v", tt.condition, got, tt.want)
			}
		})
	}
}

func TestSplitWaitConditionsSeparatesConvergenceEvidence(t *testing.T) {
	t.Parallel()
	panes, attention, convergence := splitWaitConditions([]string{
		WaitConditionIdle,
		WaitConditionActionRequired,
		WaitConditionConverged,
	})
	if len(panes) != 1 || panes[0] != WaitConditionIdle {
		t.Fatalf("pane conditions = %v, want [idle]", panes)
	}
	if len(attention) != 1 || attention[0] != WaitConditionActionRequired {
		t.Fatalf("attention conditions = %v, want [action_required]", attention)
	}
	if len(convergence) != 1 || convergence[0] != WaitConditionConverged {
		t.Fatalf("convergence conditions = %v, want [converged]", convergence)
	}
}

func TestMeetsSingleWaitCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		state     AgentState
		condition string
		want      bool
	}{
		{"waiting meets idle", StateWaiting, WaitConditionIdle, true},
		{"generating meets generating", StateGenerating, WaitConditionGenerating, true},
		{"waiting meets healthy", StateWaiting, WaitConditionHealthy, true},
		{"thinking meets healthy", StateThinking, WaitConditionHealthy, true},
		{"generating meets healthy", StateGenerating, WaitConditionHealthy, true},
		{"unknown meets healthy", StateUnknown, WaitConditionHealthy, true},
		{"error does not meet healthy", StateError, WaitConditionHealthy, false},
		{"stalled does not meet healthy", StateStalled, WaitConditionHealthy, false},
		{"generating does not meet idle", StateGenerating, WaitConditionIdle, false},
		{"thinking does not meet idle", StateThinking, WaitConditionIdle, false},
		{"unknown does not meet idle", StateUnknown, WaitConditionIdle, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			activity := &AgentActivity{
				State: tt.state,
			}
			got := meetsSingleWaitCondition(activity, tt.condition)
			if got != tt.want {
				t.Errorf("meetsSingleWaitCondition(state=%s, condition=%s) = %v, want %v",
					tt.state, tt.condition, got, tt.want)
			}
		})
	}
}

func TestMeetsAllWaitConditions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		state      AgentState
		conditions []string
		want       bool
	}{
		{"single condition met", StateWaiting, []string{"idle"}, true},
		{"single condition not met", StateGenerating, []string{"idle"}, false},
		{"both conditions met", StateWaiting, []string{"idle", "healthy"}, true},
		{"first met second not", StateError, []string{"healthy"}, false},
		{"empty conditions", StateWaiting, []string{}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			activity := &AgentActivity{
				State: tt.state,
			}
			got := meetsAllWaitConditions(activity, tt.conditions)
			if got != tt.want {
				t.Errorf("meetsAllWaitConditions(state=%s, conditions=%v) = %v, want %v",
					tt.state, tt.conditions, got, tt.want)
			}
		})
	}
}

func TestCompleteCondition(t *testing.T) {
	t.Parallel()
	t.Run("waiting with no recent output", func(t *testing.T) {
		t.Parallel()
		activity := &AgentActivity{
			State:      StateWaiting,
			LastOutput: time.Time{}, // Zero time - no output recorded
		}
		got := meetsSingleWaitCondition(activity, WaitConditionComplete)
		if !got {
			t.Error("Expected 'complete' condition to be met for waiting agent with no output")
		}
	})

	t.Run("waiting with recent output", func(t *testing.T) {
		t.Parallel()
		activity := &AgentActivity{
			State:      StateWaiting,
			LastOutput: time.Now(), // Just now
		}
		got := meetsSingleWaitCondition(activity, WaitConditionComplete)
		if got {
			t.Error("Expected 'complete' condition not to be met for waiting agent with recent output")
		}
	})

	t.Run("waiting with old output", func(t *testing.T) {
		t.Parallel()
		activity := &AgentActivity{
			State:      StateWaiting,
			LastOutput: time.Now().Add(-10 * time.Second), // 10 seconds ago
		}
		got := meetsSingleWaitCondition(activity, WaitConditionComplete)
		if !got {
			t.Error("Expected 'complete' condition to be met for waiting agent with old output")
		}
	})

	t.Run("generating does not meet complete", func(t *testing.T) {
		t.Parallel()
		activity := &AgentActivity{
			State: StateGenerating,
		}
		got := meetsSingleWaitCondition(activity, WaitConditionComplete)
		if got {
			t.Error("Expected 'complete' condition not to be met for generating agent")
		}
	})
}

func TestWaitConditionConstants(t *testing.T) {
	t.Parallel()
	// Ensure condition constants have expected string values
	if WaitConditionIdle != "idle" {
		t.Errorf("WaitConditionIdle = %q, want %q", WaitConditionIdle, "idle")
	}
	if WaitConditionComplete != "complete" {
		t.Errorf("WaitConditionComplete = %q, want %q", WaitConditionComplete, "complete")
	}
	if WaitConditionGenerating != "generating" {
		t.Errorf("WaitConditionGenerating = %q, want %q", WaitConditionGenerating, "generating")
	}
	if WaitConditionHealthy != "healthy" {
		t.Errorf("WaitConditionHealthy = %q, want %q", WaitConditionHealthy, "healthy")
	}
}

func TestWaitOptionsDefaults(t *testing.T) {
	t.Parallel()
	opts := WaitOptions{
		Session:   "test",
		Condition: "idle",
	}

	// Check that zero values are handled correctly
	if opts.CountN != 0 {
		t.Errorf("Default CountN should be 0, got %d", opts.CountN)
	}
	if opts.WaitForAny {
		t.Error("Default WaitForAny should be false")
	}
	if opts.ExitOnError {
		t.Error("Default ExitOnError should be false")
	}
}

func TestSplitWaitConditions(t *testing.T) {
	t.Parallel()
	paneConditions, attentionConditions, convergenceConditions := splitWaitConditions([]string{
		" idle ",
		"action_required",
		" pane_changed ",
		"healthy",
	})

	if len(paneConditions) != 2 || paneConditions[0] != "idle" || paneConditions[1] != "healthy" {
		t.Fatalf("paneConditions = %#v, want [idle healthy]", paneConditions)
	}
	if len(attentionConditions) != 2 || attentionConditions[0] != "action_required" || attentionConditions[1] != "pane_changed" {
		t.Fatalf("attentionConditions = %#v, want [action_required pane_changed]", attentionConditions)
	}
	if len(convergenceConditions) != 0 {
		t.Fatalf("convergenceConditions = %#v, want none", convergenceConditions)
	}
}

func TestAttentionEventMatchesWaitCondition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		condition string
		event     AttentionEvent
		want      bool
	}{
		{
			name:      "attention requires interesting or higher",
			condition: WaitConditionAttention,
			event: AttentionEvent{
				Actionability: ActionabilityInteresting,
			},
			want: true,
		},
		{
			name:      "background does not satisfy attention",
			condition: WaitConditionAttention,
			event: AttentionEvent{
				Actionability: ActionabilityBackground,
			},
			want: false,
		},
		{
			name:      "context hot fires on the context pressure producer",
			condition: WaitConditionContextHot,
			event:     NewContextPressureAttentionEvent("proj", tmux.Pane{ID: "%1", Index: 1}, 95, 75),
			want:      true,
		},
		{
			name:      "context hot ignores other alerts that mention context usage",
			condition: WaitConditionContextHot,
			event: annotateAttentionSignal(AttentionEvent{
				Type:    EventTypeAlertWarning,
				Source:  "adapter.work_coordination",
				Summary: "context usage 95%",
				Details: map[string]any{"usage_percent": 95.0},
			}),
			want: false,
		},
		{
			name:      "session changed uses lifecycle event",
			condition: WaitConditionSessionChanged,
			event: AttentionEvent{
				Type: EventTypeSessionCreated,
			},
			want: true,
		},
		{
			name:      "pane changed uses lifecycle event",
			condition: WaitConditionPaneChanged,
			event: AttentionEvent{
				Type: EventTypePaneResized,
			},
			want: true,
		},
		{
			name:      "reservation conflict fires on the coordination problem",
			condition: WaitConditionReservationConflict,
			event:     coordinationProblemAttentionEvent("reservation_conflict"),
			want:      true,
		},
		{
			name:      "reservation conflict ignores a file conflict",
			condition: WaitConditionReservationConflict,
			event:     coordinationProblemAttentionEvent("file_conflict"),
			want:      false,
		},
		{
			name:      "file conflict fires on the coordination problem",
			condition: WaitConditionFileConflict,
			event:     coordinationProblemAttentionEvent("file_conflict"),
			want:      true,
		},
		{
			name:      "file conflict ignores a reservation conflict",
			condition: WaitConditionFileConflict,
			event:     coordinationProblemAttentionEvent("reservation_conflict"),
			want:      false,
		},
		{
			name:      "mail pending uses mail received events",
			condition: WaitConditionMailPending,
			event: AttentionEvent{
				Category: EventCategoryMail,
				Type:     EventTypeMailReceived,
			},
			want: true,
		},
		{
			name:      "mail ack required uses ack events",
			condition: WaitConditionMailAckRequired,
			event: AttentionEvent{
				Category: EventCategoryMail,
				Type:     EventTypeMailAckRequired,
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := attentionEventMatchesWaitCondition(tt.condition, tt.event)
			if got != tt.want {
				t.Fatalf("attentionEventMatchesWaitCondition(%q, %#v) = %v, want %v", tt.condition, tt.event, got, tt.want)
			}
		})
	}
}

// coordinationProblemAttentionEvent is what the projection refresh appends for a
// work-coordination problem of the given kind.
func coordinationProblemAttentionEvent(kind string) AttentionEvent {
	event, _ := normalizedCoordinationProblemEvent(time.Now().UTC(), "proj", adapters.CoordinationProblem{
		Kind:     kind,
		Severity: "warning",
		Summary:  kind + " on internal/robot/wait.go",
		Agents:   []string{"BlueLake", "QuietSeal"},
		Paths:    []string{"internal/robot/wait.go"},
	})
	return event
}

// --robot-wait wakes on the conflict and context-pressure events the live
// producers append: the projection refresh and the internal monitor's context
// check (bd-13qsw). Before, neither condition could match anything ntm wrote.
func TestCheckAttentionConditions_LiveProducersSatisfyConflictAndContextHot(t *testing.T) {
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)
	project := t.TempDir()
	now := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: project, CollectedAt: now, StaleAfter: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}

	oldUsage := contextPressureUsage
	contextPressureUsage = func(string, []tmux.Pane) map[string]float64 {
		return map[string]float64{"%1": 82}
	}
	defer func() { contextPressureUsage = oldUsage }()

	for _, condition := range []string{WaitConditionContextHot, WaitConditionReservationConflict} {
		if result := checkAttentionConditions([]string{condition}, 0, "proj", ""); result != nil && result.Met {
			t.Fatalf("%s met on an empty feed: %#v", condition, result)
		}
	}

	if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, &adapters.AggregatedSignals{
		CollectedAt: time.Now().UTC(),
		Coordination: &adapters.CoordinationSection{Available: true, ReservationsComplete: true, Problems: []adapters.CoordinationProblem{{
			Kind:     "reservation_conflict",
			Severity: "warning",
			Summary:  "internal/robot/*.go <-> internal/robot/wait.go",
			Agents:   []string{"BlueLake", "QuietSeal"},
			Paths:    []string{"internal/robot/wait.go"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	reservation := checkAttentionConditions([]string{WaitConditionReservationConflict}, 0, "proj", "")
	if reservation == nil || !reservation.Met {
		t.Fatalf("reservation_conflict not met by the projection's conflict event: %#v", reservation)
	}

	panes := []tmux.Pane{{ID: "%1", Index: 1, Title: "proj__cc_1"}, {ID: "%2", Index: 2, Title: "proj__cc_2"}}
	if published := feed.PublishContextPressure("proj", panes, 75); len(published) != 1 {
		t.Fatalf("PublishContextPressure published %d events, want 1 for the one pane over 75%%", len(published))
	}
	hot := checkAttentionConditions([]string{WaitConditionContextHot}, 0, "proj", "")
	if hot == nil || !hot.Met || hot.TriggerEvent == nil || hot.TriggerEvent.Pane != 1 {
		t.Fatalf("context_hot not met by pane 1's context pressure event: %#v", hot)
	}
}

func TestCheckAttentionConditions_AllConditionsRequired(t *testing.T) {
	// Ensure globalFeedOnce has fired before we override globalFeed
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := newWaitTestFeed(time.Hour)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	mailEvent := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryMail,
		Type:          EventTypeMailReceived,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "new mail",
	})
	actionRequiredEvent := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "operator action required",
	})

	result := checkAttentionConditions([]string{WaitConditionMailPending, WaitConditionActionRequired}, 0, "proj", "")
	if result == nil || !result.Met {
		t.Fatalf("expected attention conditions to be met, got %#v", result)
	}
	if result.Condition != WaitConditionActionRequired {
		t.Fatalf("Condition = %q, want %q", result.Condition, WaitConditionActionRequired)
	}
	if result.TriggerEvent == nil || result.TriggerEvent.Cursor != actionRequiredEvent.Cursor {
		t.Fatalf("TriggerEvent cursor = %#v, want %d", result.TriggerEvent, actionRequiredEvent.Cursor)
	}
	if result.ObservedCursor != actionRequiredEvent.Cursor {
		t.Fatalf("ObservedCursor = %d, want %d", result.ObservedCursor, actionRequiredEvent.Cursor)
	}
	if result.NextCursor != actionRequiredEvent.Cursor {
		t.Fatalf("NextCursor = %d, want %d", result.NextCursor, actionRequiredEvent.Cursor)
	}
	if result.OldestCursor != mailEvent.Cursor {
		t.Fatalf("OldestCursor = %d, want %d", result.OldestCursor, mailEvent.Cursor)
	}
	matchedConditions, ok := result.Details["matched_conditions"].([]string)
	if !ok {
		t.Fatalf("matched_conditions type = %T, want []string", result.Details["matched_conditions"])
	}
	if len(matchedConditions) != 2 || matchedConditions[0] != WaitConditionMailPending || matchedConditions[1] != WaitConditionActionRequired {
		t.Fatalf("matched_conditions = %#v", matchedConditions)
	}
	matchCounts, ok := result.Details["match_count_by_condition"].(map[string]int)
	if !ok {
		t.Fatalf("match_count_by_condition type = %T, want map[string]int", result.Details["match_count_by_condition"])
	}
	if matchCounts[WaitConditionMailPending] != 1 || matchCounts[WaitConditionActionRequired] != 1 {
		t.Fatalf("match_count_by_condition = %#v", matchCounts)
	}

	notMet := checkAttentionConditions([]string{WaitConditionMailPending, WaitConditionActionRequired}, 0, "other", "")
	if notMet == nil {
		t.Fatal("expected a non-nil result for unmet conditions")
	}
	if notMet.Met {
		t.Fatalf("expected session-filtered conditions not to match, got %#v", notMet)
	}
	if notMet.NextCursor != actionRequiredEvent.Cursor {
		t.Fatalf("NextCursor = %d, want %d", notMet.NextCursor, actionRequiredEvent.Cursor)
	}
}

func TestCheckAttentionConditions_CursorExpired(t *testing.T) {
	// Ensure globalFeedOnce has fired before we override globalFeed
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := newWaitTestFeed(time.Nanosecond)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	first := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryMail,
		Type:          EventTypeMailReceived,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "old mail",
	})
	second := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "new attention",
	})

	time.Sleep(2 * time.Millisecond)

	result := checkAttentionConditions([]string{WaitConditionAttention}, first.Cursor, "proj", "")
	if result == nil || result.CursorExpired == nil {
		t.Fatalf("expected cursor expiration, got %#v", result)
	}
	if result.Met {
		t.Fatalf("expected expired cursor result not to be met, got %#v", result)
	}
	if result.OldestCursor != second.Cursor {
		t.Fatalf("OldestCursor = %d, want %d", result.OldestCursor, second.Cursor)
	}
	if result.NextCursor != first.Cursor {
		t.Fatalf("NextCursor = %d, want unchanged requested cursor %d", result.NextCursor, first.Cursor)
	}
}

func TestCheckAttentionConditions_ProfileFiltersLifecycleNoise(t *testing.T) {
	// Ensure globalFeedOnce has fired before we override globalFeed
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := newWaitTestFeed(time.Hour)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	lifecycle := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategorySession,
		Type:          EventTypeSessionCreated,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "session created",
	})

	operator := checkAttentionConditions([]string{WaitConditionSessionChanged}, 0, "proj", "operator")
	if operator == nil {
		t.Fatal("expected operator result")
	}
	if operator.Met {
		t.Fatalf("operator profile should suppress background lifecycle noise, got %#v", operator)
	}
	if operator.NextCursor != lifecycle.Cursor {
		t.Fatalf("NextCursor = %d, want %d", operator.NextCursor, lifecycle.Cursor)
	}
	if got := operator.Details["profile"]; got != "operator" {
		t.Fatalf("profile detail = %#v, want operator", got)
	}
	if got := operator.Details["raw_event_count"]; got != 1 {
		t.Fatalf("raw_event_count = %#v, want 1", got)
	}
	if got := operator.Details["scanned_event_count"]; got != 0 {
		t.Fatalf("scanned_event_count = %#v, want 0 after operator filtering", got)
	}

	debug := checkAttentionConditions([]string{WaitConditionSessionChanged}, 0, "proj", "debug")
	if debug == nil || !debug.Met {
		t.Fatalf("debug profile should retain lifecycle event, got %#v", debug)
	}
	if debug.TriggerEvent == nil || debug.TriggerEvent.Cursor != lifecycle.Cursor {
		t.Fatalf("TriggerEvent = %#v, want cursor %d", debug.TriggerEvent, lifecycle.Cursor)
	}
}

func TestCheckAttentionConditions_IgnoresHiddenOperatorState(t *testing.T) {
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := newWaitTestFeed(time.Hour)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	hidden := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "acknowledged alert",
		Details: map[string]any{
			attentionDetailState:        string(state.AttentionStateAcknowledged),
			attentionDetailHiddenReason: attentionHiddenReasonAcknowledged,
		},
	})

	result := checkAttentionConditions([]string{WaitConditionAttention}, 0, "proj", "")
	if result == nil {
		t.Fatal("expected attention result")
	}
	if result.Met {
		t.Fatalf("hidden attention item should not wake operator loop, got %#v", result)
	}
	if result.NextCursor != hidden.Cursor {
		t.Fatalf("NextCursor = %d, want %d", result.NextCursor, hidden.Cursor)
	}
	if got := result.Details["raw_event_count"]; got != 1 {
		t.Fatalf("raw_event_count = %#v, want 1", got)
	}
	if got := result.Details["scanned_event_count"]; got != 0 {
		t.Fatalf("scanned_event_count = %#v, want 0 after operator-state filtering", got)
	}
}

func TestCheckAttentionConditions_AdvancesOnlyThroughScannedReplayPage(t *testing.T) {
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       2048,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(oldFeed) })

	for i := 0; i < 1000; i++ {
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      EventCategoryAgent,
			Type:          EventTypePaneOutput,
			Actionability: ActionabilityBackground,
			Severity:      SeverityInfo,
			Summary:       "background output",
		})
	}
	trigger := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "operator action required",
	})

	first := checkAttentionConditions([]string{WaitConditionActionRequired}, 0, "proj", "")
	if first == nil || first.Met {
		t.Fatalf("first replay page should not match the tail event, got %#v", first)
	}
	if first.NextCursor != 1000 {
		t.Fatalf("first NextCursor = %d, want 1000", first.NextCursor)
	}

	second := checkAttentionConditions([]string{WaitConditionActionRequired}, first.NextCursor, "proj", "")
	if second == nil || !second.Met {
		t.Fatalf("second replay page should match the tail event, got %#v", second)
	}
	if second.TriggerEvent == nil || second.TriggerEvent.Cursor != trigger.Cursor {
		t.Fatalf("second TriggerEvent = %#v, want cursor %d", second.TriggerEvent, trigger.Cursor)
	}
}

func TestInitialAttentionWaitCursor_SkipsStaleHistoryUnlessExplicitlySupplied(t *testing.T) {
	_ = GetAttentionFeed()
	oldFeed := PeekAttentionFeed()
	feed := newWaitTestFeed(time.Hour)
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(oldFeed) })

	stale := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "stale action required",
	})

	omitted, err := initialAttentionWaitCursor(WaitOptions{SinceCursor: 0}, true)
	if err != nil || omitted != stale.Cursor {
		t.Fatalf("omitted cursor = %d, err=%v, want current cursor %d", omitted, err, stale.Cursor)
	}
	if result := checkAttentionConditions([]string{WaitConditionActionRequired}, omitted, "proj", ""); result == nil || result.Met {
		t.Fatalf("omitted cursor should not replay stale attention, got %#v", result)
	}

	explicit, err := initialAttentionWaitCursor(WaitOptions{SinceCursor: 0, SinceCursorSet: true}, true)
	if err != nil || explicit != 0 {
		t.Fatalf("explicit zero cursor = %d, err=%v, want 0", explicit, err)
	}
	if result := checkAttentionConditions([]string{WaitConditionActionRequired}, explicit, "proj", ""); result == nil || !result.Met {
		t.Fatalf("explicit zero cursor should replay history, got %#v", result)
	}
	sentinel, err := initialAttentionWaitCursor(WaitOptions{SinceCursor: -1, SinceCursorSet: true}, true)
	if err != nil || sentinel != stale.Cursor {
		t.Fatalf("start-from-now cursor = %d, err=%v, want resolved cursor %d", sentinel, err, stale.Cursor)
	}
}

func newWaitTestFeed(retention time.Duration) *AttentionFeed {
	return NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       64,
		RetentionPeriod:   retention,
		HeartbeatInterval: 0,
	})
}

// =============================================================================
// filterWaitPanes Tests
// =============================================================================

func TestWaitPaneAgentTypePrefersParsedPaneType(t *testing.T) {
	t.Parallel()
	pane := tmux.Pane{
		Title: "operator-notes",
		Type:  tmux.AgentGemini,
	}

	if got := waitPaneAgentType(pane); got != "gemini" {
		t.Fatalf("waitPaneAgentType() = %q, want gemini", got)
	}
}

func TestResolveWaitPanesCanonicalSelectors(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%10", WindowIndex: 0, Index: 0, Type: tmux.AgentUser},
		{ID: "%11", WindowIndex: 0, Index: 1, Type: tmux.AgentClaude},
		{ID: "%20", WindowIndex: 1, Index: 0, Type: tmux.AgentCodex},
		{ID: "%21", WindowIndex: 1, Index: 1, Type: tmux.AgentGemini},
	}

	selected, err := resolveWaitPanes(panes, WaitOptions{PaneSelectors: []string{"1"}})
	if err != nil {
		t.Fatalf("resolveWaitPanes(window selector) error = %v", err)
	}
	if len(selected) != 2 || selected[0].ID != "%20" || selected[1].ID != "%21" {
		t.Fatalf("window selector resolved %+v, want %%20 then %%21", selected)
	}

	selected, err = resolveWaitPanes(panes, WaitOptions{PaneSelectors: []string{"0.1", "%11", "0.1"}})
	if err != nil {
		t.Fatalf("resolveWaitPanes(alias dedup) error = %v", err)
	}
	if len(selected) != 1 || selected[0].ID != "%11" {
		t.Fatalf("alias dedup resolved %+v, want only %%11", selected)
	}

	if _, err := resolveWaitPanes(panes, WaitOptions{PaneSelectors: []string{"9.0"}}); err == nil || paneSelectorRobotErrorCode(err) != ErrCodePaneNotFound {
		t.Fatalf("missing selector error = %v, code = %q", err, paneSelectorRobotErrorCode(err))
	}
	if _, err := resolveWaitPanes(panes, WaitOptions{PaneSelectors: []string{"1.x"}}); err == nil || paneSelectorRobotErrorCode(err) != ErrCodeInvalidFlag {
		t.Fatalf("malformed selector error = %v, code = %q", err, paneSelectorRobotErrorCode(err))
	}
}

// agent_ready semantics (ntm-3a9i): ready = classified agent state (prompt or
// working), pending on unknown/error/stalled/rate-limited. Replaces the
// documented "sleep 8-10 after relaunch" folklore.
func TestAgentReadyWaitCondition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		activity *AgentActivity
		want     bool
	}{
		{"waiting at prompt is ready", &AgentActivity{State: StateWaiting}, true},
		{"running own jobs is ready", &AgentActivity{State: StateWaitingOnJob}, true},
		{"thinking is ready", &AgentActivity{State: StateThinking}, true},
		{"generating is ready", &AgentActivity{State: StateGenerating}, true},
		{"unknown (bare shell / booting) pending", &AgentActivity{State: StateUnknown}, false},
		{"error pending", &AgentActivity{State: StateError}, false},
		{"stalled pending", &AgentActivity{State: StateStalled}, false},
		{"rate-limited prompt not ready", &AgentActivity{State: StateWaiting, RateLimited: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := meetsSingleWaitCondition(tc.activity, WaitConditionAgentReady); got != tc.want {
				t.Errorf("agent_ready(%+v) = %v, want %v", tc.activity, got, tc.want)
			}
		})
	}
	if !isSingleValidWaitCondition(WaitConditionAgentReady) {
		t.Error("agent_ready must be a valid wait condition")
	}
}

func TestWaitIdleAndCompleteAcrossBackgroundJob(t *testing.T) {
	t.Parallel()
	const prompt = "› Ask Codex to do anything\n"
	sc := NewStateClassifier("%8", &ClassifierConfig{AgentType: "codex", PaneHeight: 3, HysteresisDuration: time.Nanosecond})
	observe := func(output string) *AgentActivity {
		t.Helper()
		activity, err := sc.ClassifyWithOutput(output)
		if err != nil {
			t.Fatal(err)
		}
		return activity
	}
	if got := observe(prompt); !meetsSingleWaitCondition(got, WaitConditionIdle) {
		t.Fatalf("expected initially idle prompt, got %+v", got)
	}
	busy := observe("  2 background terminals running · /ps to view · /stop to close\n\n" + prompt)
	if busy.State != StateWaitingOnJob || busy.BackgroundJobCount != 2 {
		t.Fatalf("first poll after footer appeared = %+v", busy)
	}
	busy.LastOutput = time.Now().Add(-2 * CompleteIdleThreshold)
	if meetsSingleWaitCondition(busy, WaitConditionIdle) || meetsSingleWaitCondition(busy, WaitConditionComplete) {
		t.Fatalf("running jobs satisfied idle or complete: %+v", busy)
	}
	// The old footer has scrolled above the three visible rows.
	updated := "2 background terminals running\n\n" + prompt + "? for shortcuts"
	observe(updated)
	observe(updated)
	done := observe(updated)
	if done.BackgroundJobCount != 0 || !meetsSingleWaitCondition(done, WaitConditionIdle) {
		t.Fatalf("expected idle after the footer disappeared: %+v", done)
	}
	done.LastOutput = time.Now()
	if meetsSingleWaitCondition(done, WaitConditionComplete) {
		t.Fatalf("idle without a quiet interval satisfied complete: %+v", done)
	}
	done.LastOutput = time.Now().Add(-2 * CompleteIdleThreshold)
	if !meetsSingleWaitCondition(done, WaitConditionComplete) {
		t.Fatalf("expected completion after the quiet interval: %+v", done)
	}
}

// GitHub #394: the model and effort segments are part of Antigravity's live
// footer. Its owned jobs keep idle/complete waits pending without turning a
// completed tool failure into an agent failure; provider failures still block.
func TestWaitAntigravityModelFooterConditions(t *testing.T) {
	t.Parallel()
	const failedTool = "○ Thought for 12s\n● Ran 2 commands (1 failed)\n  Error: planted negative assertion failed\n"
	const survey = " How's the CLI experience so far? Help us improve:\n [1] Good  [2] Fine  [3] Bad  [0] Skip\n\n"
	const model = "? for shortcuts   auto · Gemini 4 Neon · xhigh"
	const jobs = model + " · 1 task(s) · /tasks\n"
	for _, tc := range []struct {
		name        string
		content     string
		want        AgentState
		wantJobs    int
		wantReady   bool
		wantIdle    bool
		wantLimited bool
	}{
		{
			name: "owned job survives completed tool failure and survey", content: failedTool + survey + jobs,
			want: StateWaitingOnJob, wantJobs: 1, wantReady: true,
		},
		{
			name: "provider error above model footer stays blocking", content: "Error: provider unavailable\n" + survey + jobs,
			want: StateError, wantJobs: 1,
		},
		{
			name: "new error below model footer stays blocking", content: failedTool + survey + jobs + "Error: provider unavailable\n",
			want: StateError, wantJobs: 1,
		},
		{
			name: "owned job does not clear provider limit", content: "Quota exceeded\n" + survey + jobs,
			want: StateError, wantJobs: 1, wantLimited: true,
		},
		{
			name: "clean model footer is idle", content: ">\n" + model + "\n",
			want: StateWaiting, wantReady: true, wantIdle: true,
		},
		{
			name: "clean redraw clears owned jobs", content: ">\n" + jobs + model + "\n",
			want: StateWaiting, wantReady: true, wantIdle: true,
		},
		{
			name: "zero redraw clears owned jobs", content: ">\n" + jobs + model + " · 0 task(s) · /tasks\n",
			want: StateWaiting, wantReady: true, wantIdle: true,
		},
		{
			name: "stale job footer cannot dismiss an error", content: failedTool + jobs + model + "\n",
			want: StateError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := NewStateClassifier("%8", &ClassifierConfig{AgentType: "agy", PaneWidth: 160, PaneHeight: 20})
			activity, err := sc.ClassifyWithOutput(tc.content)
			if err != nil {
				t.Fatal(err)
			}
			if activity.State != tc.want || activity.BackgroundJobCount != tc.wantJobs || activity.RateLimited != tc.wantLimited {
				t.Fatalf("activity = %+v, want state=%s jobs=%d rate_limited=%v", activity, tc.want, tc.wantJobs, tc.wantLimited)
			}
			// A quiet background job must never satisfy a completion wait.
			activity.LastOutput = time.Now().Add(-2 * CompleteIdleThreshold)
			for _, condition := range []struct {
				name string
				want bool
			}{
				{WaitConditionAgentReady, tc.wantReady},
				{WaitConditionIdle, tc.wantIdle},
				{WaitConditionComplete, tc.wantIdle},
			} {
				if got := meetsSingleWaitCondition(activity, condition.name); got != condition.want {
					t.Errorf("%s = %v, want %v for %+v", condition.name, got, condition.want, activity)
				}
			}
		})
	}
}

func newCodexWaitTestPane(t *testing.T) (session, paneID string) {
	t.Helper()
	testutil.RequireTmuxThrottled(t)
	sessName := fmt.Sprintf("ntm-wait-codex-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(sessName, ""); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(sessName) })
	panes, err := tmux.GetPanes(sessName)
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes = %+v, err = %v", panes, err)
	}
	return sessName, panes[0].ID
}

func renderCodexWaitFrame(t *testing.T, session, pane, frame, marker string) {
	t.Helper()
	capture := filepath.Join(t.TempDir(), "codex-capture.txt")
	if err := os.WriteFile(capture, []byte(frame), 0o600); err != nil {
		t.Fatalf("write capture: %v", err)
	}
	if _, err := tmux.DefaultClient.Run("respawn-pane", "-k", "-t", pane, "sh", "-c", `cat "$1"; exec cat`, "sh", capture); err != nil {
		t.Fatalf("respawn codex stand-in: %v", err)
	}
	if _, err := tmux.DefaultClient.Run("select-pane", "-t", pane, "-T", session+"__cod_1"); err != nil {
		t.Fatalf("title codex pane: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		shown, captureErr := tmux.CapturePaneVisible(pane)
		if captureErr == nil && strings.Contains(shown, marker) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("codex stand-in never rendered: %q (%v)", shown, captureErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// GitHub #387 end to end: --robot-wait --wait-until=idle timed out on an idle
// Codex pane whose last reply quoted a hook's "ERROR: ..." line.
func TestGetWaitIdleReturnsForCodexPaneQuotingAnErrorRealTmux(t *testing.T) {
	sessName, pane := newCodexWaitTestPane(t)
	renderCodexWaitFrame(t, sessName, pane, "• Ran git commit; the pre-commit hook rejected the commit:\n"+
		"  ERROR: mcp-agent-mail: file reservation conflict detected!\n"+
		"  exited with status 1\n\n"+
		"› Ask Codex to do anything\n\n"+
		"  GPT-6.2-Sol high · /tmp/demo · GPT-6.2-Sol · high\n"+
		"  ← for agents · ? for shortcuts\n", "Ask Codex to do anything")

	response, exitCode := GetWaitContext(t.Context(), WaitOptions{
		Session: sessName, Condition: WaitConditionIdle, Timeout: 10 * time.Second, PollInterval: 100 * time.Millisecond,
	})
	if exitCode != 0 || !response.Success {
		t.Fatalf("wait idle = exit %d, response %+v; want the idle pane reported", exitCode, response.RobotResponse)
	}
	if len(response.Agents) != 1 || response.Agents[0].State != string(StateWaiting) {
		t.Fatalf("wait agents = %+v, want one WAITING codex pane", response.Agents)
	}
}

// GitHub #389 and #394: exercise the wait surface against captured Antigravity frames,
// including a feedback survey hiding the composer while a task still runs.
func TestGetWaitAntigravityToolErrorsWithLiveWorkRealTmux(t *testing.T) {
	session, pane := newCodexWaitTestPane(t)
	const failedTool = "○ Thought for 12s\n● Ran 2 commands (1 failed)\n  Error: planted negative assertion failed\n"
	const survey = " How's the CLI experience so far? Help us improve:\n [1] Good  [2] Fine  [3] Bad  [0] Skip\n\n"
	const modelJobs = "? for shortcuts   auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks\n"
	for _, tc := range []struct {
		name    string
		content string
		marker  string
		want    AgentState
	}{
		{"foreground", failedTool + "● Running (scripts/check-diff)\n" + survey + "esc to cancel\n", "esc to cancel", StateThinking},
		{"background", failedTool + survey + "? for shortcuts · 1 task(s) · /tasks\n", "/tasks", StateWaitingOnJob},
		{"background with full model footer", failedTool + survey + modelJobs, "/tasks", StateWaitingOnJob},
		{"current provider error", "Error: provider unavailable\n" + survey + "? for shortcuts · 1 task(s) · /tasks\n", "provider unavailable", StateError},
		{"provider error with full model footer", "Error: provider unavailable\n" + survey + modelJobs, "provider unavailable", StateError},
		{"new provider error below full model footer", failedTool + survey + modelJobs + "Error: provider unavailable\n", "provider unavailable", StateError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			renderCodexWaitFrame(t, session, pane, tc.content, tc.marker)
			if _, err := tmux.DefaultClient.Run("select-pane", "-t", pane, "-T", session+"__agy_1"); err != nil {
				t.Fatalf("title Antigravity pane: %v", err)
			}
			response, code := GetWaitContext(t.Context(), WaitOptions{
				Session: session, Condition: WaitConditionAgentReady,
				Timeout: 5 * time.Second, PollInterval: 50 * time.Millisecond, ExitOnError: true,
			})
			t.Logf("wait response: %+v", response)
			if tc.want == StateError {
				if code != 1 || response.Success || response.ErrorCode != "AGENT_ERROR" {
					t.Fatalf("provider failure returned exit=%d response=%+v", code, response)
				}
			} else if code != 0 || !response.Success {
				t.Fatalf("live work returned exit=%d response=%+v", code, response)
			}
			if len(response.Agents) != 1 || response.Agents[0].Pane != pane || response.Agents[0].State != string(tc.want) {
				t.Fatalf("wait agents = %+v, want %s in %s", response.Agents, tc.want, pane)
			}
		})
	}
}

func TestGetWaitIdleBlocksUntilBackgroundJobClearsRealTmux(t *testing.T) {
	session, pane := newCodexWaitTestPane(t)
	const prompt = "› Ask Codex to do anything\n"
	renderCodexWaitFrame(t, session, pane, "  1 background terminal running · /ps to view · /stop to close\n\n"+prompt, "background terminal running")

	opts := WaitOptions{Session: session, Condition: WaitConditionIdle, PollInterval: 50 * time.Millisecond, Timeout: 1 * time.Second}
	response, code := GetWaitContext(t.Context(), opts)
	if code == 0 || response.ErrorCode != ErrCodeTimeout || len(response.AgentsPending) != 1 || response.AgentsPending[0] != pane {
		t.Fatalf("wait on live background terminal = %d, %+v; want timeout with target pending", code, response)
	}

	renderCodexWaitFrame(t, session, pane, "The test run finished.\n\n"+prompt, "test run finished")
	opts.Timeout = 5 * time.Second
	response, code = GetWaitContext(t.Context(), opts)
	if code != 0 || !response.Success || len(response.Agents) != 1 || response.Agents[0].Pane != pane || response.Agents[0].State != string(StateWaiting) {
		t.Fatalf("wait after the terminal finished = %d, %+v; want original pane idle", code, response)
	}
}

func TestGetWaitReadFailurePreservesUnreturnedWitnesses(t *testing.T) {
	useAttentionWaitSessionLookup(t)
	for _, mode := range []string{"explicit", "omitted", "start_from_now"} {
		t.Run(mode, func(t *testing.T) {
			store, outside := openAttentionReplayReadStores(t)
			now := time.Now().UTC()
			if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: t.TempDir(), CollectedAt: now, StaleAfter: now.Add(time.Minute)}); err != nil {
				t.Fatal(err)
			}
			start := appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("before wait", ActionabilityBackground))
			mail := AttentionEvent{
				Session:       "proj",
				Category:      EventCategoryMail,
				Type:          EventTypeMailReceived,
				Source:        "read-recovery-test",
				Summary:       "mail witness",
				Actionability: ActionabilityInteresting,
				Severity:      SeverityInfo,
			}
			if mode == "explicit" {
				appendAttentionReplayReadEvent(t, outside, mail)
			}
			hooked := &attentionReplayReadHookStore{Store: store}
			var restore func()
			hooked.afterPage = func(since int64, rows []state.StoredAttentionEvent) {
				if since == -1 {
					// Arrival after the resolved start must survive an error
					// later in this same wait, including an explicit -1 input.
					appendAttentionReplayReadEvent(t, outside, mail)
					return
				}
				hooked.afterPage = nil
				if since != start || len(rows) != 1 || rows[0].Summary != "mail witness" {
					t.Fatalf("unexpected partial witness page: since=%d rows=%+v", since, rows)
				}
				restore = interruptAttentionReplayReads(t, store)
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(hooked))
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			opts := WaitOptions{
				Session:      "proj",
				Condition:    WaitConditionMailPending + "," + WaitConditionActionRequired,
				Timeout:      time.Second,
				PollInterval: time.Millisecond,
			}
			switch mode {
			case "explicit":
				opts.SinceCursor, opts.SinceCursorSet = start, true
			case "start_from_now":
				opts.SinceCursor, opts.SinceCursorSet = -1, true
			}
			response, code := GetWaitContext(t.Context(), opts)
			wantReads := 3
			if mode == "explicit" {
				wantReads = 2
			}
			if code != 1 || response.Success || response.ErrorCode != ErrCodeInternalError || response.TimedOut ||
				response.CursorInfo == nil || response.CursorInfo.ObservedCursor != start || response.CursorInfo.NextCursor != start ||
				hooked.pageReads != wantReads {
				t.Fatalf("failed wait discarded its partial witness: reads=%d code=%d response=%+v", hooked.pageReads, code, response)
			}
			if restore == nil {
				t.Fatal("fixture never interrupted the later read")
			}
			restore()
			action := appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("action witness", ActionabilityActionRequired))
			opts.SinceCursor, opts.SinceCursorSet = response.CursorInfo.NextCursor, true
			retried, code := GetWaitContext(t.Context(), opts)
			if code != 0 || !retried.Success || retried.WakePayload == nil ||
				retried.CursorInfo == nil || retried.CursorInfo.NextCursor != action {
				t.Fatalf("retry could not rebuild the earlier mail witness: code=%d response=%+v", code, retried)
			}
		})
	}
}

func TestGetWaitCannotEstablishBoundaryDuringReadOutage(t *testing.T) {
	useAttentionWaitSessionLookup(t)
	for _, explicitNow := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_now=%t", explicitNow), func(t *testing.T) {
			store, outside := openAttentionReplayReadStores(t)
			appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("retained history", ActionabilityActionRequired))
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			SetAttentionFeed(feed)
			t.Cleanup(func() { SetAttentionFeed(nil) })
			restore := interruptAttentionReplayReads(t, store)
			opts := WaitOptions{
				Session:      "proj",
				Condition:    WaitConditionActionRequired,
				Timeout:      time.Second,
				PollInterval: time.Millisecond,
			}
			if explicitNow {
				opts.SinceCursor, opts.SinceCursorSet = -1, true
			}
			response, code := GetWaitContext(t.Context(), opts)
			if code != 1 || response.Success || response.ErrorCode != ErrCodeInternalError || response.TimedOut ||
				response.CursorInfo == nil || response.CursorInfo.NextCursor != -1 {
				t.Fatalf("unread boundary was reported as established: code=%d response=%+v", code, response)
			}
			restore()
		})
	}
}

func TestGetWaitCancellationDuringAttentionBoundaryReadTakesPrecedence(t *testing.T) {
	useAttentionWaitSessionLookup(t)
	store := newTestAttentionStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wrapped := &cancelingAttentionBoundaryStore{Store: store, cancel: cancel}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(wrapped))
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(nil) })
	response, code := GetWaitContext(ctx, WaitOptions{
		Session: "proj", Condition: WaitConditionActionRequired, Timeout: time.Second,
	})
	if code != 1 || response.Success || response.ErrorCode != "CANCELED" || wrapped.reads != 1 {
		t.Fatalf("boundary failure masked cancellation: reads=%d code=%d response=%+v", wrapped.reads, code, response)
	}
}

func useAttentionWaitSessionLookup(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1\" = \"has-session\" ]; then exit 0; fi\necho 'unexpected tmux command' >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", path)
}

type cancelingAttentionBoundaryStore struct {
	*state.Store
	cancel context.CancelFunc
	reads  int
}

func (s *cancelingAttentionBoundaryStore) ReadAttentionStreamPage(int64, int) (state.AttentionReplayWindow, []state.StoredAttentionEvent, error) {
	s.reads++
	s.cancel()
	return state.AttentionReplayWindow{}, nil, fmt.Errorf("injected boundary read failure")
}

func TestWaitRequiresALiveAgentProcess(t *testing.T) {
	const session = "wait-proc"
	row := func(id, index, cmd, pid, service, dead string) string {
		return strings.Join([]string{
			id, index, session + "__cod_" + index, cmd, "100", "20", "0", pid, "0", "", service, "", dead, "[]",
		}, tmux.FieldSeparator)
	}
	// %1's process exited; %2's CLI dropped back to a shell. The service
	// in %3 carries an agent-looking title. All could display an old prompt.
	first := strings.Join([]string{
		row("%1", "1", "", "", "", "1"), row("%2", "2", "bash", "0", "", "0"),
		row("%3", "3", "node", "803", "cass", "0"), row("%4", "4", "codex", "804", "", "0"),
	}, "\n")
	recovered := strings.Join([]string{
		row("%1", "1", "codex", "901", "", "0"), row("%2", "2", "codex", "902", "", "0"),
		row("%3", "3", "node", "803", "cass", "0"), row("%4", "4", "codex", "804", "", "0"),
	}, "\n")
	for _, tc := range []struct {
		name      string
		condition string
		any       bool
		count     int
		exitError bool
		wantFirst bool
	}{
		{"all ready", WaitConditionAgentReady, false, 0, false, false},
		{"all complete", WaitConditionComplete, false, 0, false, false},
		{"all healthy", WaitConditionHealthy, false, 0, false, false},
		{"limits lifted", WaitConditionRateLimitLifted, false, 0, false, false},
		{"any idle", WaitConditionIdle, true, 1, false, true},
		{"two idle", WaitConditionIdle, true, 2, false, false},
		{"error gate", WaitConditionIdle, true, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "poll")
			log := filepath.Join(dir, "captures")
			binary := filepath.Join(dir, "tmux")
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  has-session) exit 0 ;;
  list-panes)
    if [ -f %[1]s ]; then
      echo poll >> %[2]s
      printf '%%s\n' %[3]s
    else
      : > %[1]s
      printf '%%s\n' %[4]s
    fi
    ;;
  capture-pane)
    printf '%%s\n' "$3" >> %[2]s
    printf '› Ask Codex to do anything\n'
    ;;
  *) exit 2 ;;
esac
`, tmux.ShellQuote(marker), tmux.ShellQuote(log), tmux.ShellQuote(recovered), tmux.ShellQuote(first))
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			previous := tmux.DefaultClient
			t.Cleanup(func() { tmux.DefaultClient = previous })
			client := tmux.NewClient("")
			client.Binary = binary
			tmux.DefaultClient = client
			resp, code := GetWaitContext(t.Context(), WaitOptions{
				Session: session, Condition: tc.condition, WaitForAny: tc.any, CountN: tc.count,
				ExitOnError: tc.exitError, Timeout: 5 * time.Second, PollInterval: time.Millisecond,
			})
			if code != 0 || !resp.Success {
				t.Fatalf("wait failed: code=%d response=%+v", code, resp)
			}
			captures, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			want := "%4\n"
			if !tc.wantFirst {
				want += "poll\n%1\n%2\n%4\n"
			}
			if string(captures) != want {
				t.Fatalf("captures = %q, want %q; matched %+v", captures, want, resp.Agents)
			}
			if tc.wantFirst && (len(resp.Agents) != 1 || resp.Agents[0].Pane != "%4") {
				t.Fatalf("ANY returned an unavailable agent: %+v", resp.Agents)
			}
		})
	}
}

func TestWaitReadyTransitionAcrossShellRelaunch(t *testing.T) {
	dir := t.TempDir()
	polls := filepath.Join(dir, "polls")
	binary := filepath.Join(dir, "tmux")
	row := func(command string) string {
		// The shell owns the pane throughout both agent processes.
		return strings.Join([]string{"%7", "1", "relaunch__cod_1", command, "100", "20", "1", "0", "0", "codex", "", "", "0", "[]"}, tmux.FieldSeparator)
	}
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  has-session) exit 0 ;;
  list-panes)
    echo poll >> %[1]s
    case $(wc -l < %[1]s) in
      2) printf '%%s\n' %[2]s ;;
      *) printf '%%s\n' %[3]s ;;
    esac
    ;;
  capture-pane) printf '› Ask Codex to do anything\n' ;;
  *) exit 2 ;;
esac
`, tmux.ShellQuote(polls), tmux.ShellQuote(row("bash")), tmux.ShellQuote(row("codex")))
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = previous })
	client := tmux.NewClient("")
	client.Binary = binary
	tmux.DefaultClient = client
	resp, code := GetWaitContext(t.Context(), WaitOptions{
		Session: "relaunch", Condition: WaitConditionAgentReady, RequireTransition: true,
		Timeout: 5 * time.Second, PollInterval: time.Millisecond,
	})
	if code != 0 || !resp.Success || len(resp.Agents) != 1 || resp.Agents[0].Pane != "%7" {
		t.Fatalf("ready -> shell -> ready did not satisfy transition: code=%d response=%+v", code, resp)
	}
	seen, err := os.ReadFile(polls)
	if err != nil || strings.Count(string(seen), "poll") != 3 {
		t.Fatalf("expected success on the first live observation after relaunch: polls=%q err=%v", seen, err)
	}
}
