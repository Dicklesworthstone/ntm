package robot

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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

// checkAttentionConditionsWithFeed is a test-only convenience wrapper for
// one-shot attention checks against an explicit feed (falling back to
// GetAttentionFeed when nil).
func checkAttentionConditionsWithFeed(feed *AttentionFeed, conditions []string, sinceCursor int64, session, profile string) *AttentionConditionResult {
	return checkAttentionConditionsWithFeedAndState(feed, conditions, sinceCursor, session, profile, &attentionWaitState{})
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

// A process-local journal is only a partial cache: another process can own
// cursors between its entries. A SQL read outage must never acknowledge that gap.
func TestAttentionSurfacesRejectReadOutageAndRecoverFromSameCursor(t *testing.T) {
	store, outside := openAttentionReplayReadStores(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	first := feed.Append(attentionReplayReadEvent("already consumed", ActionabilityBackground))
	external := appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("external stall", ActionabilityActionRequired))
	last := feed.Append(attentionReplayReadEvent("local stall", ActionabilityActionRequired))
	cached, _, err := feed.journal.Replay(first.Cursor, 10)
	if err != nil || len(cached) != 1 || cached[0].Cursor != last.Cursor || external >= last.Cursor {
		t.Fatalf("fixture does not have a gap in its local cache: cached=%+v external=%d err=%v", cached, external, err)
	}

	restore := interruptAttentionReplayReads(t, store)
	if output, err := GetAttention(AttentionQueryOptions{Feed: feed, Cursor: first.Cursor, Session: "proj", Profile: "operator"}); err == nil || output != nil {
		t.Fatalf("attention query substituted partial cache for failed SQL read: output=%+v err=%v", output, err)
	}
	for _, tail := range []bool{false, true} {
		cursor := first.Cursor
		if tail {
			cursor = 0
		}
		output, status := BuildEventsOutput(EventsOptions{Feed: feed, SinceCursor: cursor, Session: "proj", Limit: 10, Tail: tail})
		if status != 500 || output.Success || output.ErrorCode != ErrCodeInternalError || len(output.Events) != 0 || output.NextCursor > cursor {
			t.Fatalf("events tail=%t acknowledged a failed SQL read: status=%d output=%+v", tail, status, output)
		}
	}
	opts := AttentionOptions{
		Feed:         feed,
		SinceCursor:  first.Cursor,
		Session:      "proj",
		Profile:      "operator",
		Condition:    WaitConditionActionRequired,
		Timeout:      time.Second,
		PollInterval: time.Millisecond,
	}
	failed, code := captureAttentionReplayResponse(t, opts)
	if code != 1 || failed.Success || failed.ErrorCode != ErrCodeInternalError || failed.WakeReason != "error" ||
		failed.CursorInfo.StartCursor != first.Cursor || failed.CursorInfo.EndCursor != first.Cursor ||
		failed.CursorInfo.NextCommand != buildAttentionNextCommand(opts, first.Cursor) {
		t.Fatalf("attention wait hid the outage or advanced its cursor: code=%d output=%+v", code, failed)
	}

	restore()
	query, err := GetAttention(AttentionQueryOptions{Feed: feed, Cursor: first.Cursor, Session: "proj", Profile: "operator"})
	if err != nil || len(query.Items) != 2 || query.CursorInfo.EndCursor != last.Cursor {
		t.Fatalf("attention query did not recover the original window: output=%+v err=%v", query, err)
	}
	if query.Items[0].Cursor != external || query.Items[1].Cursor != last.Cursor {
		t.Fatalf("attention query lost the independent writer: %+v", query.Items)
	}
	recovered, code := captureAttentionReplayResponse(t, opts)
	if code != 0 || !recovered.Success || recovered.TriggerEvent == nil || recovered.TriggerEvent.Cursor != external ||
		recovered.Digest == nil || recovered.Digest.EventCount != 2 || recovered.CursorInfo.EndCursor != last.Cursor {
		t.Fatalf("attention wait lost the independent writer after recovery: code=%d output=%+v", code, recovered)
	}
}

func TestAttentionEmptyReplayBoundaryDoesNotConsumeLaterExternalWriter(t *testing.T) {
	for _, surface := range []string{"query", "timeout_digest", "start_from_now"} {
		t.Run(surface, func(t *testing.T) {
			store, outside := openAttentionReplayReadStores(t)
			hooked := &attentionReplayReadHookStore{Store: store}
			var external int64
			hooked.afterPage = func(since int64, rows []state.StoredAttentionEvent) {
				hooked.afterPage = nil
				if len(rows) != 0 {
					t.Fatalf("expected empty authoritative boundary, got %+v", rows)
				}
				external = appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("arrived after snapshot", ActionabilityActionRequired))
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(hooked))
			t.Cleanup(feed.Stop)
			switch surface {
			case "query":
				output, err := GetAttention(AttentionQueryOptions{Feed: feed, Session: "proj", Profile: "operator"})
				if err != nil || len(output.Items) != 0 || output.CursorInfo.EndCursor != 0 ||
					output.ReplayWindow.LatestCursor != external {
					t.Fatalf("query promoted later metadata into its continuation: output=%+v err=%v", output, err)
				}
			case "timeout_digest":
				output, code := captureAttentionReplayResponse(t, AttentionOptions{
					Feed: feed, Session: "proj", Profile: "operator", Timeout: time.Nanosecond,
				})
				if code != 1 || output.ErrorCode != ErrCodeTimeout || output.Digest == nil ||
					output.Digest.EventCount != 0 || output.CursorInfo.EndCursor != 0 || output.ReplayWindow.LatestCursor != external {
					t.Fatalf("timeout promoted later metadata into its continuation: code=%d output=%+v", code, output)
				}
			case "start_from_now":
				output, code := captureAttentionReplayResponse(t, AttentionOptions{
					Feed:         feed,
					SinceCursor:  -1,
					Session:      "proj",
					Profile:      "operator",
					Timeout:      time.Second,
					PollInterval: time.Millisecond,
				})
				if code != 0 || !output.Success || output.TriggerEvent == nil || output.TriggerEvent.Cursor != external ||
					output.Digest == nil || output.Digest.EventCount != 1 || output.CursorInfo.StartCursor != 0 || output.CursorInfo.EndCursor != external {
					t.Fatalf("start-from-now reanchored after the arriving event: code=%d output=%+v", code, output)
				}
			}
			if external == 0 {
				t.Fatal("fixture never committed an external event after the replay snapshot")
			}
			next, err := GetAttention(AttentionQueryOptions{Feed: feed, Cursor: 0, Session: "proj", Profile: "operator"})
			if err != nil || len(next.Items) != 1 || next.Items[0].Cursor != external {
				t.Fatalf("continuation cannot recover the post-snapshot event: output=%+v err=%v", next, err)
			}
		})
	}
}

// The caller has received no digest when either a later poll or the final
// digest read fails. Preserve the original window, including already scanned
// background pages, and return the first read error instead of polling to timeout.
func TestPrintAttentionReadFailurePreservesUndeliveredWindow(t *testing.T) {
	for _, phase := range []string{"operator_state", "later_poll", "final_digest"} {
		t.Run(phase, func(t *testing.T) {
			store, outside := openAttentionReplayReadStores(t)
			start := appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("before wait", ActionabilityBackground))
			level := ActionabilityBackground
			if phase == "final_digest" {
				level = ActionabilityActionRequired
			}
			appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("not yet delivered", level))
			hooked := &attentionReplayReadHookStore{Store: store, beforeHydration: phase == "operator_state"}
			var restore func()
			hooked.afterPage = func(since int64, rows []state.StoredAttentionEvent) {
				hooked.afterPage = nil
				if since != start || len(rows) != 1 {
					t.Fatalf("unexpected first replay: since=%d rows=%+v", since, rows)
				}
				restore = interruptAttentionReplayReads(t, store)
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(hooked))
			t.Cleanup(feed.Stop)
			opts := AttentionOptions{
				Feed:            feed,
				SinceCursor:     start,
				Session:         "proj",
				Profile:         "debug",
				Condition:       WaitConditionActionRequired,
				Timeout:         time.Second,
				PollInterval:    time.Millisecond,
				BackgroundLimit: 1,
			}
			output, code := captureAttentionReplayResponse(t, opts)
			wantReads := 2
			if phase == "operator_state" {
				wantReads = 1
			}
			if code != 1 || output.Success || output.ErrorCode != ErrCodeInternalError || output.WakeReason != "error" ||
				output.CursorInfo.StartCursor != start || output.CursorInfo.EndCursor != start ||
				output.CursorInfo.NextCommand != buildAttentionNextCommand(opts, start) || hooked.pageReads != wantReads {
				t.Fatalf("failed %s consumed undisclosed history or hid an error: reads=%d code=%d output=%+v", phase, hooked.pageReads, code, output)
			}
			if restore == nil {
				t.Fatal("fixture never interrupted the later read")
			}
			restore()
			appendAttentionReplayReadEvent(t, outside, attentionReplayReadEvent("new attention", ActionabilityActionRequired))
			opts.SinceCursor = output.CursorInfo.EndCursor
			recovered, code := captureAttentionReplayResponse(t, opts)
			if code != 0 || !recovered.Success || recovered.Digest == nil || recovered.Digest.EventCount != 2 {
				t.Fatalf("retry lost the undisclosed window: code=%d output=%+v", code, recovered)
			}
		})
	}
}

func openAttentionReplayReadStores(t *testing.T) (*state.Store, *state.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "attention-read.db")
	store := openFastRobotStateStore(t, path)
	t.Cleanup(func() { _ = store.Close() })
	outside, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outside.Close() })
	return store, outside
}

func attentionReplayReadEvent(summary string, level Actionability) AttentionEvent {
	return AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStalled,
		Source:        "read-recovery-test",
		Summary:       summary,
		Actionability: level,
		Severity:      SeverityWarning,
	}
}

func appendAttentionReplayReadEvent(t *testing.T, store *state.Store, event AttentionEvent) int64 {
	t.Helper()
	row := attentionEventToStored(event, time.Hour)
	cursor, err := store.AppendAttentionEvent(&row)
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

func interruptAttentionReplayReads(t *testing.T, store *state.Store) func() {
	t.Helper()
	if _, err := store.DB().Exec("ALTER TABLE attention_events RENAME TO attention_events_read_outage"); err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		t.Helper()
		if restored {
			return
		}
		if _, err := store.DB().Exec("ALTER TABLE attention_events_read_outage RENAME TO attention_events"); err != nil {
			t.Fatal(err)
		}
		restored = true
	}
	t.Cleanup(restore)
	return restore
}

func captureAttentionReplayResponse(t *testing.T, opts AttentionOptions) (AttentionResponse, int) {
	t.Helper()
	previousFormat := GetOutputFormat()
	SetOutputFormat(FormatJSON)
	defer SetOutputFormat(previousFormat)
	var code int
	output, err := captureStdout(t, func() error {
		code = PrintAttention(opts)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var response AttentionResponse
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatalf("attention response was not JSON: %v\n%s", err, output)
	}
	return response, code
}

// A nonempty replay page includes its durable operator state. Most tests
// interrupt the next read after the entire first page was observed. Tests
// of a failed first page can interrupt between the two database reads.
type attentionReplayReadHookStore struct {
	*state.Store
	afterPage       func(int64, []state.StoredAttentionEvent)
	afterHydration  func()
	beforeHydration bool
	pageReads       int
}

func (s *attentionReplayReadHookStore) ReadAttentionStreamPage(since int64, limit int) (state.AttentionReplayWindow, []state.StoredAttentionEvent, error) {
	s.pageReads++
	window, rows, err := s.Store.ReadAttentionStreamPage(since, limit)
	if err == nil && s.afterPage != nil {
		if len(rows) == 0 || s.beforeHydration {
			s.afterPage(since, rows)
		} else {
			s.afterHydration = func() { s.afterPage(since, rows) }
		}
	}
	return window, rows, err
}

func (s *attentionReplayReadHookStore) GetAttentionItemStatesForCursors(cursors []int64) (map[int64]state.AttentionItemState, error) {
	states, err := s.Store.GetAttentionItemStatesForCursors(cursors)
	if hook := s.afterHydration; err == nil && hook != nil {
		s.afterHydration = nil
		hook()
	}
	return states, err
}

func TestAttentionNoDeadlinePreservesMatchAfterStartCursorExpires(t *testing.T) {
	var exitCode int
	var matchedCursor int64
	stdout, err := captureStdout(t, func() error {
		synctest.Test(t, func(t *testing.T) {
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 2, RetentionPeriod: time.Hour})
			defer feed.Stop()
			start := feed.Append(waitStateActionEvent(0))
			go func() {
				for range 2 {
					time.Sleep(2 * time.Minute)
					feed.Append(waitStateActionEvent(0))
				}
				time.Sleep(2 * time.Minute)
				mail := feed.PublishMailPending("/project", "sender", "recipient", "review ready", 42, "")
				matchedCursor = mail.Cursor
			}()
			exitCode = PrintAttention(AttentionOptions{
				Feed:         feed,
				SinceCursor:  start.Cursor,
				Condition:    WaitConditionMailPending,
				TimeoutSet:   true,
				PollInterval: 15 * time.Second,
			})
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out AttentionResponse
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatal(err)
	}
	if exitCode != 0 || out.WakeReason != "attention" || out.MatchedCondition != WaitConditionMailPending ||
		out.TriggerEvent == nil || out.TriggerEvent.Cursor != matchedCursor || out.CursorInfo.EndCursor < matchedCursor {
		t.Fatalf("exit=%d, response=%s", exitCode, stdout)
	}
	if out.Digest == nil || out.Digest.EventCount == 0 || !strings.Contains(out.CursorInfo.NextCommand, "--attention-timeout=0") {
		t.Fatalf("missing digest or unbounded continuation: %s", stdout)
	}
}

func TestAttentionDigestKeepsEvictedTrigger(t *testing.T) {
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 2, RetentionPeriod: time.Hour})
	defer feed.Stop()
	start := feed.Append(waitStateActionEvent(0))
	trigger := feed.PublishMailPending("/project", "sender", "recipient", "review ready", 42, "")
	for range 3 {
		feed.Append(waitStateActionEvent(0))
	}
	opts := DefaultAttentionDigestOptions()
	if _, err := digestAfterAttentionWait(feed, start.Cursor, nil, opts); err == nil {
		t.Fatal("expected expired cursor without a witnessed match")
	}
	digest, err := digestAfterAttentionWait(feed, start.Cursor, &trigger, opts)
	if err != nil || digest.CursorEnd != trigger.Cursor || digest.EventCount != 1 {
		t.Fatalf("evicted trigger digest = %+v, err = %v", digest, err)
	}
}

func TestAttentionRejectsNegativeTimeout(t *testing.T) {
	var code int
	stdout, err := captureStdout(t, func() error {
		code = PrintAttention(AttentionOptions{Timeout: -time.Second, TimeoutSet: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out AttentionResponse
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatal(err)
	}
	if code != 1 || out.Success || out.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("exit=%d, response=%s", code, stdout)
	}
}

func TestPrintAttentionColdStartResolvesProjectScopedMailAndPreservesCursorOnFailure(t *testing.T) {
	store := newTestAttentionStore(t)
	if row, err := store.GetRuntimeSession("cold-attn"); err != nil || row != nil {
		t.Fatalf("expected unobserved runtime session: row=%+v err=%v", row, err)
	}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	project, unrelated := t.TempDir(), t.TempDir()
	start := feed.Append(waitStateActionEvent(0))
	feed.PublishMailPending(unrelated, "OtherSender", "OtherAgent", "Wrong project", 1, "")
	want := feed.PublishMailPending(project, "GreenStone", "BlueLake", "Headless mail", 2, "")

	// When project resolution fails on cold start, cursor must stay at start.Cursor.
	failedResp, failedCode := captureAttentionReplayResponse(t, AttentionOptions{
		Feed:         feed,
		SinceCursor:  start.Cursor,
		Session:      "cold-attn",
		Condition:    WaitConditionMailPending,
		Timeout:      time.Second,
		PollInterval: time.Millisecond,
		ResolveProject: func() (string, error) {
			return "", errors.New("tmux unavailable")
		},
	})
	if failedCode != 1 || failedResp.Success || failedResp.WakeReason != "error" ||
		failedResp.CursorInfo.StartCursor != start.Cursor || failedResp.CursorInfo.EndCursor != start.Cursor {
		t.Fatalf("cold-start failure did not preserve cursor: code=%d resp=%+v", failedCode, failedResp)
	}

	// Retrying from the preserved cursor once project resolves must wake on the project's mail
	// and keep the matched event in the digest while excluding the unrelated project's mail.
	resolveCalls := 0
	okResp, okCode := captureAttentionReplayResponse(t, AttentionOptions{
		Feed:         feed,
		SinceCursor:  failedResp.CursorInfo.EndCursor,
		Session:      "cold-attn",
		Condition:    WaitConditionMailPending,
		Timeout:      time.Second,
		PollInterval: time.Millisecond,
		ResolveProject: func() (string, error) {
			resolveCalls++
			return project, nil
		},
	})
	if okCode != 0 || !okResp.Success || okResp.WakeReason != "attention" || okResp.MatchedCondition != WaitConditionMailPending {
		t.Fatalf("cold-start PrintAttention did not wake: code=%d resp=%+v", okCode, okResp)
	}
	if okResp.TriggerEvent == nil || okResp.TriggerEvent.Cursor != want.Cursor {
		t.Fatalf("trigger_event = %+v, want cursor %d", okResp.TriggerEvent, want.Cursor)
	}
	if okResp.Digest == nil || okResp.Digest.EventCount != 1 {
		t.Fatalf("digest = %+v, want exactly 1 event from matching project", okResp.Digest)
	}
	if resolveCalls != 1 {
		t.Fatalf("ResolveProject called %d times, want 1", resolveCalls)
	}
}
