package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func writeAttentionTracker(t testing.TB, project, records string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(project, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".beads", "issues.jsonl"), []byte(records+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openTrackerAttentionFeed(t *testing.T, path string) (*AttentionFeed, *state.Store) {
	t.Helper()
	store := openFastRobotStateStore(t, path)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(func() {
		feed.Stop()
		_ = store.Close()
	})
	return feed, store
}

type countedTrackerAttentionStore struct {
	*state.Store
	refreshes  int
	publishes  int
	publishErr error
}

func (s *countedTrackerAttentionStore) RefreshAttentionObservation(ctx context.Context, observation *state.AttentionObservation) (bool, error) {
	s.refreshes++
	return s.Store.RefreshAttentionObservation(ctx, observation)
}

func (s *countedTrackerAttentionStore) PublishAttentionObservation(ctx context.Context, observation *state.AttentionObservation, diff func([]byte) ([]state.StoredAttentionEvent, error)) ([]state.StoredAttentionEvent, error) {
	s.publishes++
	if s.publishErr != nil {
		return nil, s.publishErr
	}
	return s.Store.PublishAttentionObservation(ctx, observation, diff)
}

func openCountedTrackerAttentionFeed(t *testing.T, path string) (*AttentionFeed, *countedTrackerAttentionStore) {
	t.Helper()
	store := &countedTrackerAttentionStore{Store: openFastRobotStateStore(t, path)}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(func() {
		feed.Stop()
		_ = store.Close()
	})
	return feed, store
}

func TestTrackerAttentionUnchangedRefreshUsesDurableRevision(t *testing.T) {
	t.Parallel()
	project, path := t.TempDir(), filepath.Join(t.TempDir(), "state.db")
	feed, store := openCountedTrackerAttentionFeed(t, path)
	writeAttentionTracker(t, project, `{"id":"quiet","status":"open","comments":[{"id":1,"text":"Existing discussion"}]}`)
	for range 3 {
		if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
			t.Fatal(err)
		}
	}
	if store.refreshes != 3 || store.publishes != 1 {
		t.Fatalf("unchanged refreshes rebuilt the baseline: refreshes=%d publications=%d", store.refreshes, store.publishes)
	}
	feed.Stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// A fresh feed and connection must reuse the durable revision without
	// warming an in-process cache or parsing the baseline again.
	restarted, reopened := openCountedTrackerAttentionFeed(t, path)
	if err := RefreshTrackerAttention(t.Context(), restarted, project); err != nil {
		t.Fatal(err)
	}
	if reopened.refreshes != 1 || reopened.publishes != 0 {
		t.Fatalf("restart rebuilt unchanged tracker: refreshes=%d publications=%d", reopened.refreshes, reopened.publishes)
	}
	if events, _, err := restarted.Replay(0, 100); err != nil || len(events) != 0 {
		t.Fatalf("unchanged tracker replayed history: %+v err=%v", events, err)
	}

	writeAttentionTracker(t, project, `{"id":"quiet","status":"closed","comments":[{"id":1,"text":"Existing discussion"}]}`)
	if err := RefreshTrackerAttention(t.Context(), restarted, project); err != nil {
		t.Fatal(err)
	}
	if reopened.publishes != 1 {
		t.Fatalf("changed tracker publications=%d, want 1", reopened.publishes)
	}
	if events, _, err := restarted.Replay(0, 100); err != nil || len(events) != 1 || events[0].Type != EventTypeBeadClosed {
		t.Fatalf("post-restart change lost or duplicated: %+v err=%v", events, err)
	}
}

func TestTrackerAttentionRevisionIsScopedToStore(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeAttentionTracker(t, project, `{"id":"shared-project","status":"open"}`)
	first, firstStore := openCountedTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "first.db"))
	second, secondStore := openCountedTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "second.db"))
	for _, feed := range []*AttentionFeed{first, second} {
		if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
			t.Fatal(err)
		}
	}
	if firstStore.publishes != 1 || secondStore.publishes != 1 {
		t.Fatalf("one store borrowed another's baseline: publications=%d, %d", firstStore.publishes, secondStore.publishes)
	}
	writeAttentionTracker(t, project, `{"id":"shared-project","status":"closed"}`)
	for _, feed := range []*AttentionFeed{first, second} {
		if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
			t.Fatal(err)
		}
		if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 1 || events[0].Type != EventTypeBeadClosed {
			t.Fatalf("independent store missed tracker change: %+v err=%v", events, err)
		}
	}
}

func TestTrackerAttentionDetectsSameSizeRestoredMtimeChange(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	feed, store := openCountedTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
	writeAttentionTracker(t, project, `{"id":"quiet","status":"active"}`)
	if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, ".beads", "issues.jsonl")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeAttentionTracker(t, project, `{"id":"quiet","status":"closed"}`)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("fixture did not preserve file identity, size, and modification time")
	}
	for range 2 {
		if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
			t.Fatal(err)
		}
	}
	if store.publishes != 2 {
		t.Fatalf("same-size content change publications=%d, want baseline and change", store.publishes)
	}
	if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 1 || events[0].Type != EventTypeBeadClosed || events[0].Details["previous_status"] != "active" {
		t.Fatalf("restored timestamp hid or duplicated change: %+v err=%v", events, err)
	}
}

func TestTrackerAttentionSameContentRetargetRebaselines(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"redirect", "symlink"} {
		t.Run(route, func(t *testing.T) {
			project, target := t.TempDir(), t.TempDir()
			feed, store := openCountedTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
			const baseline = `{"id":"routed","status":"open"}`
			writeAttentionTracker(t, project, baseline)
			writeAttentionTracker(t, target, baseline)
			if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
				t.Fatal(err)
			}
			targetPath := filepath.Join(target, ".beads", "issues.jsonl")
			if route == "redirect" {
				if err := os.WriteFile(filepath.Join(project, ".beads", "redirect"), []byte(filepath.Dir(targetPath)), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				path := filepath.Join(project, ".beads", "issues.jsonl")
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(targetPath, path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
				t.Fatal(err)
			}
			if store.publishes != 2 {
				t.Fatalf("identical bytes hid a source change: publications=%d", store.publishes)
			}
			if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 0 {
				t.Fatalf("new source should establish a quiet baseline: %+v err=%v", events, err)
			}
			writeAttentionTracker(t, target, `{"id":"routed","status":"closed"}`)
			if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
				t.Fatal(err)
			}
			events, _, err := feed.Replay(0, 100)
			if err != nil || len(events) != 1 || events[0].Type != EventTypeBeadClosed || events[0].Details["source_path"] != testutil.CanonicalPath(t, targetPath) {
				t.Fatalf("retargeted tracker lost its next change: %+v err=%v", events, err)
			}
		})
	}
}

func TestTrackerAttentionFailedPublicationRemainsRetryable(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	feed, store := openCountedTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
	writeAttentionTracker(t, project, `{"id":"retry","status":"open"}`)
	if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
		t.Fatal(err)
	}
	writeAttentionTracker(t, project, `{"id":"retry","status":"closed"}`)
	store.publishErr = errors.New("injected observation commit failure")
	if err := RefreshTrackerAttention(t.Context(), feed, project); !errors.Is(err, store.publishErr) {
		t.Fatalf("publication failure was hidden: %v", err)
	}
	store.publishErr = nil
	for range 2 {
		if err := RefreshTrackerAttention(t.Context(), feed, project); err != nil {
			t.Fatal(err)
		}
	}
	if store.publishes != 3 {
		t.Fatalf("failed revision was consumed or unchanged retry rebuilt: publications=%d", store.publishes)
	}
	if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 1 || events[0].Type != EventTypeBeadClosed {
		t.Fatalf("publication retry lost or duplicated the change: %+v err=%v", events, err)
	}
}

func TestTrackerAttentionPublishesHandoffsCommentsAndUnassignedCloses(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	feed, store := openTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
	// No assignment.Store entry exists for this self-picked bead.
	writeAttentionTracker(t, project, `{"id":"self-picked","title":"Implement feature","status":"in_progress","comments":[{"id":1,"text":"Old comment"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 0 {
		t.Fatalf("initial observation replayed history: %+v, %v", events, err)
	}
	writeAttentionTracker(t, project, `{"id":"self-picked","title":"Implement feature","status":"batch_pending","comments":[{"id":1,"text":"Old comment"},{"id":2,"author":"agent","text":"QUESTION: ready for review?"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	events, cursor, err := feed.Replay(0, 100)
	if err != nil || len(events) != 2 {
		t.Fatalf("handoff and comment events=%+v err=%v", events, err)
	}
	if events[0].Type != EventTypeBeadUpdated || events[0].Details["previous_status"] != "in_progress" || events[0].Details["status"] != "batch_pending" {
		t.Fatalf("custom handoff status not preserved: %+v", events[0])
	}
	if events[1].Type != EventTypeBeadCommentAdded || !strings.Contains(events[1].Summary, "QUESTION:") {
		t.Fatalf("new comment did not reach the feed: %+v", events[1])
	}
	// Attention records the symlink-resolved project (macOS t.TempDir() is a
	// /var -> /private/var alias).
	wantProject := testutil.CanonicalPath(t, project)
	for _, event := range events {
		if event.Session != "" || event.Details["project_dir"] != wantProject || event.Details["bead_id"] != "self-picked" {
			t.Fatalf("tracker event was assigned a guessed session or lost project identity: %+v", event)
		}
	}
	writeAttentionTracker(t, project, `{"id":"self-picked","title":"Implement feature","status":"closed","comments":[{"id":1,"text":"Old comment"},{"id":2,"author":"agent","text":"QUESTION: ready for review?"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	closed, _, err := feed.Replay(cursor, 100)
	if err != nil || len(closed) != 1 || closed[0].Type != EventTypeBeadClosed || closed[0].Actionability != ActionabilityInteresting {
		t.Fatalf("self-picked close not actionable: %+v err=%v", closed, err)
	}
	for _, profile := range []string{"operator", "debug"} {
		result := checkAttentionConditionsWithFeed(feed, []string{WaitConditionAttention}, cursor, "", profile)
		if result == nil || !result.Met || result.TriggerEvent == nil || result.TriggerEvent.Type != EventTypeBeadClosed {
			t.Fatalf("%s attention did not wake on close: %+v", profile, result)
		}
	}
	// Verify through durable replay as well as the in-process subscriber path.
	durable, err := store.GetAttentionEventsSince(cursor, 100)
	if err != nil || len(durable) != 1 || durable[0].EventType != string(EventTypeBeadClosed) {
		t.Fatalf("close was not durable: %+v, %v", durable, err)
	}
	output, status := BuildEventsOutput(EventsOptions{Feed: feed, Store: store, ExplicitStore: true, SinceCursor: cursor, Profile: "operator"})
	if status != 200 || !output.Success || len(output.Events) != 1 || output.Events[0].Type != EventTypeBeadClosed {
		t.Fatalf("robot-events surface lost the tracker close: status=%d output=%+v", status, output)
	}
}

func TestTrackerAttentionRestartAndUnchangedCommentsStayQuiet(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	path := filepath.Join(t.TempDir(), "state.db")
	feed, _ := openTrackerAttentionFeed(t, path)
	writeAttentionTracker(t, project, `{"id":"review","status":"batch_pending","comments":[]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	writeAttentionTracker(t, project, `{"id":"review","status":"rework","comments":[{"id":3,"text":"REVIEW FAIL: missing validation"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	_, cursor, err := feed.Replay(0, 100)
	if err != nil || cursor != 2 {
		t.Fatalf("rework and review comment cursor=%d err=%v", cursor, err)
	}
	restarted, _ := openTrackerAttentionFeed(t, path)
	if err := RefreshTrackerAttention(context.Background(), restarted, project); err != nil {
		t.Fatal(err)
	}
	// A new JSONL revision with an existing comment edited is not a new
	// comment, and a metadata-only title change is not a status transition.
	writeAttentionTracker(t, project, `{"id":"review","title":"New title","status":"rework","comments":[{"id":3,"text":"REVIEW FAIL: updated explanation"}]}`)
	if err := RefreshTrackerAttention(context.Background(), restarted, project); err != nil {
		t.Fatal(err)
	}
	if events, after, err := restarted.Replay(cursor, 100); err != nil || len(events) != 0 || after != cursor {
		t.Fatalf("restart/edit produced phantom changes: %+v cursor=%d err=%v", events, after, err)
	}
	writeAttentionTracker(t, project, `{"id":"review","title":"New title","status":"council_hold","comments":[{"id":3,"text":"REVIEW FAIL: updated explanation"},{"id":4,"text":"QUESTION: what should change?"}]}`)
	if err := RefreshTrackerAttention(context.Background(), restarted, project); err != nil {
		t.Fatal(err)
	}
	if events, _, err := restarted.Replay(cursor, 100); err != nil || len(events) != 2 || events[0].Details["status"] != "council_hold" {
		t.Fatalf("post-restart custom status/comment lost: %+v err=%v", events, err)
	}
}

func TestTrackerAttentionMalformedReadDoesNotConsumeLaterChange(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	feed, _ := openTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
	writeAttentionTracker(t, project, `{"id":"review","status":"in_progress"}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	writeAttentionTracker(t, project, `{"id":"review","status":"closed"`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err == nil {
		t.Fatal("malformed tracker was treated as an authoritative observation")
	}
	writeAttentionTracker(t, project, `{"id":"review","status":"closed","comments":[{"id":1,"text":"QUESTION: follow up?"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
		t.Fatal(err)
	}
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 2 || events[0].Details["previous_status"] != "in_progress" {
		t.Fatalf("bad read consumed valid changes: %+v err=%v", events, err)
	}
}

func TestTrackerAttentionProjectsAreIndependentAndTextIsRedacted(t *testing.T) {
	t.Parallel()
	feed, store := openTrackerAttentionFeed(t, filepath.Join(t.TempDir(), "state.db"))
	projects := []string{t.TempDir(), t.TempDir()}
	for _, project := range projects {
		writeAttentionTracker(t, project, `{"id":"same-id","status":"open"}`)
		if err := RefreshTrackerAttention(context.Background(), feed, project); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "sk_live_12345678901234567890"
	writeAttentionTracker(t, projects[0], `{"id":"same-id","status":"open","comments":[{"id":1,"text":"Authorization: Bearer `+secret+`"}]}`)
	if err := RefreshTrackerAttention(context.Background(), feed, projects[0]); err != nil {
		t.Fatal(err)
	}
	if err := RefreshTrackerAttention(context.Background(), feed, projects[1]); err != nil {
		t.Fatal(err)
	}
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 1 || events[0].Details["project_dir"] != testutil.CanonicalPath(t, projects[0]) {
		t.Fatalf("project observations contaminated each other: %+v err=%v", events, err)
	}
	encoded, err := json.Marshal(events)
	if err != nil || strings.Contains(string(encoded), secret) || !strings.Contains(string(encoded), "REDACTED") {
		t.Fatalf("comment disclosure controls not applied: %s err=%v", encoded, err)
	}
	durable, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(durable) != 1 || strings.Contains(durable[0].Details+durable[0].Summary, secret) {
		t.Fatalf("raw comment leaked into durable feed: %+v err=%v", durable, err)
	}
	// Exercise the same session/project filter used by robot-events and the
	// alternate transports, without assigning either bead through NTM.
	now := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "project-a", ProjectPath: projects[0], HealthStatus: state.HealthStatusHealthy,
		CollectedAt: now, StaleAfter: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	writeAttentionTracker(t, projects[1], `{"id":"same-id","status":"closed"}`)
	if err := RefreshTrackerAttention(context.Background(), feed, projects[1]); err != nil {
		t.Fatal(err)
	}
	output, status := BuildEventsOutput(EventsOptions{Feed: feed, Store: store, ExplicitStore: true, Session: "project-a", Profile: "operator"})
	if status != 200 || !output.Success || len(output.Events) != 1 || output.Events[0].Type != EventTypeBeadCommentAdded {
		t.Fatalf("session-scoped robot-events mixed projects: status=%d output=%+v", status, output)
	}
}

// fullReadTrackerAttentionStore exposes the same durable publication path but
// intentionally omits the optional revision refresh method. This exercises the
// original four-read implementation through the production entry point, keeping
// the incumbent and optimized pipeline together in every benchmark invocation.
type fullReadTrackerAttentionStore struct {
	AttentionStore
	store *state.Store
}

func (s fullReadTrackerAttentionStore) PublishAttentionObservation(ctx context.Context, observation *state.AttentionObservation, diff func([]byte) ([]state.StoredAttentionEvent, error)) ([]state.StoredAttentionEvent, error) {
	return s.store.PublishAttentionObservation(ctx, observation, diff)
}

func BenchmarkTrackerAttentionUnchanged(b *testing.B) {
	// Match the report's scale, including large descriptions skipped by the
	// projection and comments decoded by the full lifecycle pipeline. Both
	// cases observe the exact same unchanged file in a non-Git workspace.
	const issues = 1606
	project := b.TempDir()
	var records strings.Builder
	encoder := json.NewEncoder(&records)
	description := strings.Repeat("d", 8192)
	comment := strings.Repeat("c", 1024)
	for i := range issues {
		if err := encoder.Encode(map[string]any{
			"id": fmt.Sprintf("bd-%04d", i), "title": "Existing tracked work", "status": "in_progress",
			"description": description, "updated_at": "2026-12-01T12:00:00Z",
			"comments": []map[string]any{{"id": 1, "author": "agent", "text": comment}},
		}); err != nil {
			b.Fatal(err)
		}
	}
	writeAttentionTracker(b, project, records.String())
	trackerBytes := int64(records.Len() + 1)
	b.Logf("unchanged tracker: %d issues, %d bytes", issues, trackerBytes)
	for _, fullRead := range []bool{true, false} {
		name := "revision_fast_path"
		if fullRead {
			name = "full_read"
		}
		b.Run(name, func(b *testing.B) {
			store := openFastRobotStateStore(b, filepath.Join(b.TempDir(), "state.db"))
			var backing AttentionStore = store
			if fullRead {
				backing = fullReadTrackerAttentionStore{AttentionStore: store, store: store}
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(backing))
			b.Cleanup(func() {
				feed.Stop()
				_ = store.Close()
			})
			ctx := context.Background()
			if err := RefreshTrackerAttention(ctx, feed, project); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(trackerBytes)
			b.ResetTimer()
			for range b.N {
				if err := RefreshTrackerAttention(ctx, feed, project); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if events, _, err := feed.Replay(0, 1); err != nil || len(events) != 0 {
				b.Fatalf("unchanged benchmark tracker emitted events: %+v err=%v", events, err)
			}
		})
	}
}
