package robot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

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
	scope := feed.Scope("proj")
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
