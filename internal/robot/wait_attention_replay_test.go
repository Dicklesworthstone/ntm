package robot

import (
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

// Exercise the production feed, not just the per-wait accumulator. Filtering
// and replay continuation must happen before a witness becomes durable in a wait.
func withAttentionReplayTestFeed(t *testing.T) *AttentionFeed {
	t.Helper()
	_ = GetAttentionFeed()
	old := PeekAttentionFeed()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 2048, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	})
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(old) })
	return feed
}

func TestAttentionWaitReplayComposedConditionsSpanPages(t *testing.T) {
	feed := withAttentionReplayTestFeed(t)
	feed.Append(waitStateMailEvent(0))
	for i := 1; i < 1000; i++ {
		feed.Append(AttentionEvent{
			Session: "elsewhere", Category: EventCategoryAgent, Type: EventTypePaneOutput,
			Actionability: ActionabilityBackground, Severity: SeverityInfo, Summary: "output",
		})
	}
	action := feed.Append(waitStateActionEvent(0))
	var progress attentionWaitState
	conditions := []string{WaitConditionMailPending, WaitConditionActionRequired}
	first := checkAttentionConditionsWithState(conditions, 0, "proj", "", &progress)
	if first == nil || first.Met || first.NextCursor != 1000 {
		t.Fatalf("incorrect first-page result: %+v", first)
	}
	second := checkAttentionConditionsWithState(conditions, first.NextCursor, "proj", "", &progress)
	if second == nil || !second.Met || second.TriggerEvent.Cursor != action.Cursor || second.NextCursor != action.Cursor {
		t.Fatalf("composed predicates failed across replay pages: %+v", second)
	}
}

func TestAttentionWaitReplayComposedConditionsSpanPolls(t *testing.T) {
	feed := withAttentionReplayTestFeed(t)
	mail := feed.Append(waitStateMailEvent(0))
	var progress attentionWaitState
	conditions := []string{WaitConditionMailPending, WaitConditionActionRequired}
	first := checkAttentionConditionsWithState(conditions, 0, "proj", "", &progress)
	if first == nil || first.Met || first.NextCursor != mail.Cursor {
		t.Fatalf("incorrect initial result: %+v", first)
	}
	action := feed.Append(waitStateActionEvent(0))
	second := checkAttentionConditionsWithState(conditions, first.NextCursor, "proj", "", &progress)
	if second == nil || !second.Met || second.ObservedCursor != action.Cursor {
		t.Fatalf("event from previous poll was forgotten: %+v", second)
	}
	// A one-shot caller starting after the mail must NOT inherit these witnesses.
	isolated := checkAttentionConditions(conditions, mail.Cursor, "proj", "")
	if isolated == nil || isolated.Met {
		t.Fatalf("one-shot checks shared state: %+v", isolated)
	}
}

func TestAttentionWaitReplayFiltersBeforeRetainingWitnesses(t *testing.T) {
	feed := withAttentionReplayTestFeed(t)
	wrongSession := waitStateMailEvent(0)
	wrongSession.Session = "other"
	feed.Append(wrongSession)
	hidden := waitStateMailEvent(0)
	hidden.Details = map[string]any{
		attentionDetailState:        string(state.AttentionStateAcknowledged),
		attentionDetailHiddenReason: attentionHiddenReasonAcknowledged,
	}
	feed.Append(hidden)
	feed.Append(waitStateActionEvent(0))
	var progress attentionWaitState
	conditions := []string{WaitConditionMailPending, WaitConditionActionRequired}
	first := checkAttentionConditionsWithState(conditions, 0, "proj", "", &progress)
	if first == nil || first.Met || len(progress.matches) != 1 {
		t.Fatalf("wrong-session or hidden evidence was retained: %+v", first)
	}
	mail := feed.Append(waitStateMailEvent(0))
	second := checkAttentionConditionsWithState(conditions, first.NextCursor, "proj", "", &progress)
	if second == nil || !second.Met || second.TriggerEvent.Cursor != mail.Cursor {
		t.Fatalf("visible scoped mail did not complete the wait: %+v", second)
	}
}

func TestAttentionWaitReplayStopsAfterWitnessWhilePaneStateRemainsLive(t *testing.T) {
	feed := withAttentionReplayTestFeed(t)
	mail := feed.Append(waitStateMailEvent(0))
	var progress attentionWaitState
	conditions := []string{WaitConditionMailPending}
	first := checkAttentionConditionsWithState(conditions, 0, "proj", "", &progress)
	if first == nil || !first.Met {
		t.Fatalf("expected event evidence: %+v", first)
	}
	busy := []*AgentActivity{{PaneID: "%1", State: StateGenerating}}
	met, _, _ := checkWaitPaneObservations(busy, nil, WaitOptions{}, []string{WaitConditionIdle}, nil, nil)
	if met {
		t.Fatal("event witness must not make a busy pane idle")
	}
	later := feed.Append(waitStateActionEvent(0))
	second := checkAttentionConditionsWithState(conditions, first.NextCursor, "proj", "", &progress)
	if second != first || second.NextCursor != mail.Cursor || second.TriggerEvent.Cursor != mail.Cursor {
		t.Fatalf("pending mixed wait consumed later attention: %+v", second)
	}
	idle := []*AgentActivity{{PaneID: "%1", State: StateWaiting}}
	met, _, _ = checkWaitPaneObservations(idle, nil, WaitOptions{}, []string{WaitConditionIdle}, nil, nil)
	if !met || !second.Met {
		t.Fatal("mixed wait lost event evidence before the pane became idle")
	}
	followup := checkAttentionConditions([]string{WaitConditionActionRequired}, second.NextCursor, "proj", "")
	if followup == nil || !followup.Met || followup.TriggerEvent.Cursor != later.Cursor {
		t.Fatalf("next consumer lost later event: %+v", followup)
	}
}

func TestAttentionMultiWindowDigestKeysAndStoredRoundTrip(t *testing.T) {
	t.Parallel()

	evWin1 := AttentionEvent{
		Session:  "proj",
		Pane:     1,
		Category: EventCategoryAlert,
		Type:     EventTypeAlertWarning,
		Summary:  "rate limit approaching",
		Details:  map[string]any{"pane_ref": "1.1"},
	}
	evWin2 := AttentionEvent{
		Session:  "proj",
		Pane:     1,
		Category: EventCategoryAlert,
		Type:     EventTypeAlertWarning,
		Summary:  "rate limit approaching",
		Details:  map[string]any{"pane_ref": "2.1"},
	}
	k1, _ := attentionDigestGroupKey(evWin1)
	k2, _ := attentionDigestGroupKey(evWin2)
	if k1 == k2 {
		t.Fatalf("multi-window alert digest keys collided: %q == %q", k1, k2)
	}

	life1 := AttentionEvent{
		Session:  "proj",
		Pane:     1,
		Category: EventCategoryAgent,
		Type:     EventTypeAgentStateChange,
		Details:  map[string]any{"pane_ref": "1.1", "signal": "idle"},
	}
	life2 := AttentionEvent{
		Session:  "proj",
		Pane:     1,
		Category: EventCategoryAgent,
		Type:     EventTypeAgentStateChange,
		Details:  map[string]any{"pane_ref": "2.1", "signal": "idle"},
	}
	lk1, _ := attentionDigestGroupKey(life1)
	lk2, _ := attentionDigestGroupKey(life2)
	if lk1 == lk2 {
		t.Fatalf("multi-window lifecycle digest keys collided: %q == %q", lk1, lk2)
	}

	for _, tc := range []struct {
		name     string
		event    AttentionEvent
		wantPane string
		wantRef  string
	}{
		{
			name:     "pane zero preserved",
			event:    AttentionEvent{Session: "proj", Pane: 0, Details: map[string]any{"pane_index": 0}},
			wantPane: "0",
			wantRef:  "0",
		},
		{
			name:     "multi-window W.P preserved",
			event:    AttentionEvent{Session: "proj", Pane: 1, Details: map[string]any{"pane_ref": "2.1"}},
			wantPane: "2.1",
			wantRef:  "2.1",
		},
		{
			name:     "physical pane ID preserved",
			event:    AttentionEvent{Session: "proj", Details: map[string]any{"pane_ref": "%9"}},
			wantPane: "%9",
			wantRef:  "%9",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := attentionEventToStored(tc.event, 0)
			if stored.Pane != tc.wantPane {
				t.Fatalf("stored.Pane=%q, want %q", stored.Pane, tc.wantPane)
			}
			// Simulate replay even if Details JSON had no pane_ref field.
			stored.Details = ""
			replayed := attentionEventFromStored(stored)
			if got := attentionEventPaneRef(replayed); got != tc.wantRef {
				t.Fatalf("replayed attentionEventPaneRef=%q, want %q (event=%+v)", got, tc.wantRef, replayed)
			}
			// Serve and robot must derive identical fingerprints for stored events.
			if gotFP, wantFP := AttentionEventFingerprintFromStored(stored), attentionEventFingerprint(replayed); gotFP == "" || gotFP != wantFP {
				t.Fatalf("stored vs replayed fingerprint mismatch: %q != %q", gotFP, wantFP)
			}
		})
	}

	// Distinct multi-window panes sharing integer Pane=1 must not share fingerprints.
	fpWin1 := attentionEventFingerprint(evWin1)
	fpWin2 := attentionEventFingerprint(evWin2)
	if fpWin1 == fpWin2 {
		t.Fatalf("multi-window fingerprints collided: %q == %q", fpWin1, fpWin2)
	}
	// Empty pane_ref must fall through to pane_id instead of returning "".
	if got := attentionPaneRef(map[string]any{"pane_ref": "  ", "pane_id": "%42"}); got != "%42" {
		t.Fatalf("attentionPaneRef with empty pane_ref = %q, want %%42", got)
	}
}

// checkAttentionConditions is a test-only convenience wrapper for one-shot
// attention checks against the global attention feed.
func checkAttentionConditions(conditions []string, sinceCursor int64, session, profile string) *AttentionConditionResult {
	return checkAttentionConditionsWithFeed(GetAttentionFeed(), conditions, sinceCursor, session, profile)
}

func TestCheckAttentionConditionsWithFeed_UsesInjectedFeed(t *testing.T) {
	globalFeed := withAttentionReplayTestFeed(t)
	_ = globalFeed // intentionally empty; injected feed carries the event.

	injected := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 64, RetentionPeriod: time.Hour, HeartbeatInterval: 0,
	})
	ev := injected.Append(waitStateMailEvent(0))

	var progress attentionWaitState
	res := checkAttentionConditionsWithFeedAndState(injected, []string{WaitConditionMailPending}, 0, "proj", "", &progress)
	if res == nil || !res.Met || res.TriggerEvent == nil || res.TriggerEvent.Cursor != ev.Cursor {
		t.Fatalf("expected match from injected feed, got %+v", res)
	}

	// Global feed still has no matching events.
	globalRes := checkAttentionConditions([]string{WaitConditionMailPending}, 0, "proj", "")
	if globalRes != nil && globalRes.Met {
		t.Fatalf("global feed should not have matched: %+v", globalRes)
	}
}
