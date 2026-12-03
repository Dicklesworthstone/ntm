package robot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

type attentionScopeFailureStore struct {
	*state.Store
	lookupErr error
}

func (s *attentionScopeFailureStore) GetRuntimeSession(name string) (*state.RuntimeSession, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.Store.GetRuntimeSession(name)
}

func TestAttentionScopeLookupFailurePreservesReplayForRecovery(t *testing.T) {
	t.Parallel()
	store := &attentionScopeFailureStore{Store: newTestAttentionStore(t)}
	project, at := t.TempDir(), time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "proj", ProjectPath: project, HealthStatus: state.HealthStatusHealthy,
		CollectedAt: at, StaleAfter: at.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	baseline, err := feed.AppendDurable(AttentionEvent{
		Session: "other", Category: EventCategoryAgent, Type: EventTypeAgentStateChange,
		Actionability: ActionabilityInteresting, Severity: SeverityInfo, Summary: "prior event",
	})
	if err != nil {
		t.Fatal(err)
	}
	mail, err := feed.AppendDurable(AttentionEvent{
		Category: EventCategoryMail, Type: EventTypeMailAckRequired,
		Actionability: ActionabilityActionRequired, Severity: SeverityWarning, Summary: "review needs acknowledgement",
		Details: map[string]any{"project_dir": project},
	})
	if err != nil {
		t.Fatal(err)
	}
	lookupErr := errors.New("injected runtime session read failure")
	store.lookupErr = lookupErr

	// A successful event read does not authorize consuming events until the
	// session's project membership is known. This used to return a successful
	// empty page and permanently skip the project-wide acknowledgement.
	waitState := &attentionWaitState{}
	wait := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionMailAckRequired}, baseline.Cursor, "proj", "operator", waitState)
	if wait == nil || wait.Met || !errors.Is(wait.ReplayError, lookupErr) || wait.NextCursor != baseline.Cursor || wait.ObservedCursor != baseline.Cursor {
		t.Fatalf("scope failure consumed attention wait evidence: %+v", wait)
	}
	output, code := BuildEventsOutput(EventsOptions{Feed: feed, Session: "proj", SinceCursor: baseline.Cursor})
	if code != 500 || output.Success || output.NextCursor != baseline.Cursor || len(output.Events) != 0 {
		t.Fatalf("scope failure consumed robot events: status=%d output=%+v", code, output)
	}
	if output, err := GetAttention(AttentionQueryOptions{Feed: feed, Session: "proj", Cursor: baseline.Cursor}); !errors.Is(err, lookupErr) || output != nil {
		t.Fatalf("attention query hid scope failure: output=%+v err=%v", output, err)
	}
	if digest, err := feed.Digest(baseline.Cursor, AttentionDigestOptions{Session: "proj"}); !errors.Is(err, lookupErr) || digest != nil {
		t.Fatalf("digest hid scope failure: digest=%+v err=%v", digest, err)
	}
	if events, cursor, err := feed.replayRecentMatching(10, EventsOptions{Session: "proj"}); !errors.Is(err, lookupErr) || len(events) != 0 || cursor != 0 {
		t.Fatalf("recent replay hid scope failure: events=%+v cursor=%d err=%v", events, cursor, err)
	}

	// Unscoped reads do not need session membership and remain usable while
	// that particular source is unavailable.
	all, code := BuildEventsOutput(EventsOptions{Feed: feed, SinceCursor: baseline.Cursor})
	if code != 200 || len(all.Events) != 1 || all.Events[0].Cursor != mail.Cursor {
		t.Fatalf("unscoped replay was unnecessarily blocked: %+v status=%d", all, code)
	}

	store.lookupErr = nil
	wait = checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionMailAckRequired}, baseline.Cursor, "proj", "operator", waitState)
	if wait == nil || !wait.Met || wait.ReplayError != nil || wait.TriggerEvent == nil || wait.TriggerEvent.Cursor != mail.Cursor || wait.NextCursor != mail.Cursor {
		t.Fatalf("recovery lost pending acknowledgement: %+v", wait)
	}
	output, code = BuildEventsOutput(EventsOptions{Feed: feed, Session: "proj", SinceCursor: output.NextCursor})
	if code != 200 || !output.Success || len(output.Events) != 1 || output.Events[0].Cursor != mail.Cursor || output.NextCursor != mail.Cursor {
		t.Fatalf("retry from preserved cursor lost project event: status=%d output=%+v", code, output)
	}
	if recent, _, err := feed.replayRecentMatching(10, EventsOptions{Session: "proj"}); err != nil || len(recent) != 1 || recent[0].Cursor != mail.Cursor {
		t.Fatalf("recent replay did not recover project membership: events=%+v err=%v", recent, err)
	}
	if unknown, err := feed.Scope("unknown"); err != nil || unknown.ProjectDir != "" || unknown.Matches(mail) {
		t.Fatalf("unknown session must remain exact-session-only: scope=%+v err=%v", unknown, err)
	}
}

func TestAttentionProjectAliasesAgreeAcrossLiveAndDurableReplay(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Join(project, "child"), alias); err != nil {
		t.Fatal(err)
	}
	// Preserve .. after the symlink; filepath.Join would erase it first.
	alias += string(filepath.Separator) + ".."
	project = canonicalAttentionProject(project)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativeAlias, err := filepath.Rel(cwd, filepath.Join(root, "alias"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := resolveNormalizedProjectDir(relativeAlias + string(filepath.Separator) + ".."); err != nil || got != project {
		t.Fatalf("relative projection project = %q, %v; want %q", got, err, project)
	}
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	at := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: alias, HealthStatus: state.HealthStatusHealthy, CollectedAt: at, StaleAfter: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	scope, err := feed.Scope("proj")
	if err != nil {
		t.Fatal(err)
	}
	if scope.ProjectDir != project {
		t.Fatalf("scope project = %q, want %q", scope.ProjectDir, project)
	}
	details := map[string]any{"project_dir": alias, "message_id": json.Number("9007199254740993")}
	event := AttentionEvent{Category: EventCategoryMail, Type: EventTypeMailAckRequired,
		Actionability: ActionabilityActionRequired, Severity: SeverityWarning, Summary: "pending ack", Details: details}
	live := feed.Append(event)
	if live.Details["project_dir"] != project || !scope.Matches(live) {
		t.Fatalf("live project identity = %+v", live)
	}
	if details["project_dir"] != alias {
		t.Fatal("publishing mutated caller-owned details")
	}
	// Observation callbacks stay pure. Their stored envelopes are normalized
	// by the same durable append path used for direct state writers.
	appended, err := feed.PublishObservation(context.Background(), &state.AttentionObservation{
		Scope: "alias-observation", ProjectDir: project, Revision: "1", ObservedAt: at, Payload: []byte("{}"),
	}, func([]byte) ([]state.StoredAttentionEvent, error) {
		event.Ts = at.Format(time.RFC3339Nano)
		return []state.StoredAttentionEvent{attentionEventToStored(event, time.Hour)}, nil
	})
	if err != nil || len(appended) != 1 || appended[0].Details["project_dir"] != project {
		t.Fatalf("observation project identity = %+v, %v", appended, err)
	}
	mail := feed.PublishMailAckRequired(alias, "sender", "recipient", "Please review", 7, "bd-7")
	if !scope.Matches(mail) {
		t.Fatalf("direct mail producer lost project identity: %+v", mail)
	}
	feed.Append(AttentionEvent{Category: EventCategoryMail, Type: EventTypeMailAckRequired,
		Actionability: ActionabilityActionRequired, Severity: SeverityWarning, Summary: "other project",
		Details: map[string]any{"project_dir": t.TempDir()}})
	for _, tail := range []bool{false, true} {
		out, code := BuildEventsOutput(EventsOptions{Feed: feed, Session: "proj", Limit: 3, Tail: tail})
		if code != 200 || len(out.Events) != 3 {
			t.Fatalf("project alias replay tail=%v = %+v, status %d", tail, out, code)
		}
		for _, got := range out.Events {
			if got.Details["project_dir"] != project {
				t.Fatalf("tail=%v returned unnormalized project: %+v", tail, got)
			}
		}
	}
	rows, err := store.GetRecentAttentionEvents(3, "proj", alias)
	if err != nil || len(rows) != 3 {
		t.Fatalf("direct store alias replay = %+v, %v", rows, err)
	}
	var storedDetails map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rows[1].Details), &storedDetails); err != nil {
		t.Fatal(err)
	}
	if string(storedDetails["message_id"]) != "9007199254740993" {
		t.Fatalf("project normalization changed an unrelated number: %s", rows[1].Details)
	}
}

func TestMailAttentionReplayPreservesExactMessageIDs(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("Agent Mail message IDs are int")
	}
	for _, durable := range []bool{false, true} {
		t.Run(map[bool]string{false: "journal", true: "sqlite"}[durable], func(t *testing.T) {
			var options []AttentionFeedOption
			if durable {
				options = append(options, WithAttentionStore(newTestAttentionStore(t)))
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour}, options...)
			t.Cleanup(feed.Stop)
			project := t.TempDir()
			var live []AttentionEvent
			unsubscribe := feed.Subscribe(func(event AttentionEvent) { live = append(live, event) })
			defer unsubscribe()

			first := int64(1 << 53)
			pending := feed.PublishMailPending(project, "sender", "recipient", "notice", int(first), "thread")
			ack := feed.PublishMailAckRequired(project, "sender", "recipient", "notice", int(first+1), "thread")
			out, code := BuildEventsOutput(EventsOptions{Feed: feed, SinceCursor: 0, Limit: 10})
			if code != 200 || !out.Success {
				t.Fatalf("replay failed: code %d, output %+v", code, out)
			}
			for name, events := range map[string][]AttentionEvent{"append": {pending, ack}, "live": live, "replay": out.Events} {
				if len(events) != 2 {
					t.Fatalf("%s returned %d events", name, len(events))
				}
				for i, event := range events {
					got, err := json.Marshal(event.Details["message_id"])
					want := strconv.FormatInt(first+int64(i), 10)
					if err != nil || string(got) != want {
						t.Fatalf("%s message ID encoded as %s, want numeric %s (err=%v)", name, got, want, err)
					}
				}
			}
		})
	}
}
