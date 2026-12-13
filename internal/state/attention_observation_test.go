package state

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func attentionObservationFixture(scope, revision string, at time.Time) *AttentionObservation {
	return &AttentionObservation{
		Scope: scope, ProjectDir: "/project", SourcePath: "/project/.beads/issues.jsonl",
		Revision: revision, ObservedAt: at, Payload: []byte(revision),
	}
}

func attentionObservationEvent(kind string) StoredAttentionEvent {
	return StoredAttentionEvent{
		Ts: time.Now().UTC(), Category: "bead", EventType: kind, Source: "bead_tracker",
		Actionability: ActionabilityInteresting, Severity: SeverityInfo,
		Summary: kind, DedupCount: 1,
	}
}

func TestAttentionObservationRollbackKeepsBaselineAndEventsTogether(t *testing.T) {
	store := testStore(t)
	at := time.Now().UTC()
	quiet := func([]byte) ([]StoredAttentionEvent, error) { return nil, nil }
	if _, err := store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "before", at), quiet); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_attention_test BEFORE INSERT ON attention_events
		WHEN NEW.event_type = 'reject' BEGIN SELECT RAISE(FAIL, 'injected journal failure'); END`); err != nil {
		t.Fatal(err)
	}
	observation := attentionObservationFixture("tracker", "after", at.Add(time.Second))
	_, err := store.PublishAttentionObservation(context.Background(), observation, func(previous []byte) ([]StoredAttentionEvent, error) {
		if string(previous) != "before" {
			t.Fatalf("previous baseline = %q", previous)
		}
		return []StoredAttentionEvent{attentionObservationEvent("accepted"), attentionObservationEvent("reject")}, nil
	})
	if err == nil {
		t.Fatal("injected journal failure was ignored")
	}
	if cursor, err := store.GetLatestEventCursor(); err != nil || cursor != 0 {
		t.Fatalf("partial batch survived rollback: cursor=%d err=%v", cursor, err)
	}
	committed, err := store.PublishAttentionObservation(context.Background(), observation, func(previous []byte) ([]StoredAttentionEvent, error) {
		if string(previous) != "before" {
			t.Fatalf("failed append advanced baseline to %q", previous)
		}
		return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
	})
	if err != nil || len(committed) != 1 || committed[0].Cursor <= 0 {
		t.Fatalf("retry did not publish a durable event: %+v, %v", committed, err)
	}
}

func TestAttentionObservationConcurrentStoresPublishOneRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	stores := make([]*Store, 4)
	for i := range stores {
		store, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = store
		t.Cleanup(func() { _ = store.Close() })
		if i == 0 {
			if err := store.Migrate(); err != nil {
				t.Fatal(err)
			}
		}
	}
	at := time.Now().UTC()
	if _, err := stores[0].PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "before", at), func([]byte) ([]StoredAttentionEvent, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errorsCh := make(chan error, len(stores))
	var wg sync.WaitGroup
	for i, store := range stores {
		wg.Add(1)
		go func(i int, store *Store) {
			defer wg.Done()
			<-start
			_, err := store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "after", at.Add(time.Second+time.Duration(i))), func(previous []byte) ([]StoredAttentionEvent, error) {
				if string(previous) != "before" {
					return nil, fmt.Errorf("duplicate diff from %q", previous)
				}
				return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
			})
			errorsCh <- err
		}(i, store)
	}
	close(start)
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	events, err := stores[0].GetAttentionEventsSince(0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("concurrent publishers produced %+v, err=%v", events, err)
	}
}

func TestAttentionObservationRejectsOlderCollectionAndRebaselinesSource(t *testing.T) {
	store := testStore(t)
	at := time.Now().UTC()
	quiet := func([]byte) ([]StoredAttentionEvent, error) { return nil, nil }
	if _, err := store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "current", at), quiet); err != nil {
		t.Fatal(err)
	}
	// An unchanged read still establishes a collection fence.
	if _, err := store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "current", at.Add(3*time.Second)), func([]byte) ([]StoredAttentionEvent, error) {
		t.Fatal("unchanged revision was diffed")
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "stale", at.Add(time.Second)), func([]byte) ([]StoredAttentionEvent, error) {
		t.Fatal("older collection was diffed")
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	redirected := attentionObservationFixture("tracker", "current", at.Add(4*time.Second))
	redirected.SourcePath = "/other/.beads/issues.jsonl"
	called := false
	if _, err := store.PublishAttentionObservation(context.Background(), redirected, func(previous []byte) ([]StoredAttentionEvent, error) {
		called = true
		if previous != nil {
			t.Fatalf("source replacement was compared against unrelated baseline %q", previous)
		}
		return nil, nil
	}); err != nil || !called {
		t.Fatalf("replacement source did not establish a baseline: called=%t err=%v", called, err)
	}
}

func TestAttentionObservationCancellationDoesNotConsumeChange(t *testing.T) {
	store := testStore(t)
	at := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := store.PublishAttentionObservation(ctx, attentionObservationFixture("tracker", "first", at), func([]byte) ([]StoredAttentionEvent, error) {
		cancel()
		return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
	_, err = store.PublishAttentionObservation(context.Background(), attentionObservationFixture("tracker", "first", at), func(previous []byte) ([]StoredAttentionEvent, error) {
		if previous != nil {
			t.Fatalf("canceled first observation left a baseline: %q", previous)
		}
		return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.GetAttentionEventsSince(0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("retry events=%+v err=%v", events, err)
	}
}

func TestRefreshAttentionObservationRequiresMatchingBaseline(t *testing.T) {
	store := testStore(t)
	at := time.Now().UTC()
	observation := attentionObservationFixture("tracker", "before", at)
	observation.Payload = nil
	if matched, err := store.RefreshAttentionObservation(t.Context(), observation); err != nil || matched {
		t.Fatalf("missing baseline refresh: matched=%t err=%v", matched, err)
	}
	if _, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "before", at), func(previous []byte) ([]StoredAttentionEvent, error) {
		if previous != nil {
			t.Fatalf("refresh created a baseline: %q", previous)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*AttentionObservation)
	}{
		{"scope", func(o *AttentionObservation) { o.Scope = "other-tracker" }},
		{"project", func(o *AttentionObservation) { o.ProjectDir = "/other-project" }},
		{"source", func(o *AttentionObservation) { o.SourcePath = "/other/.beads/issues.jsonl" }},
		{"revision", func(o *AttentionObservation) { o.Revision = "other-revision" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := attentionObservationFixture("tracker", "before", at.Add(3*time.Second))
			candidate.Payload = nil
			tc.change(candidate)
			if matched, err := store.RefreshAttentionObservation(t.Context(), candidate); err != nil || matched {
				t.Fatalf("different %s matched: matched=%t err=%v", tc.name, matched, err)
			}
		})
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM attention_observations`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unmatched refresh created an observation: count=%d err=%v", count, err)
	}
	called := false
	_, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "after", at.Add(time.Second)), func(previous []byte) ([]StoredAttentionEvent, error) {
		called = true
		if string(previous) != "before" {
			t.Fatalf("unmatched refresh changed the baseline: %q", previous)
		}
		return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
	})
	if err != nil || !called {
		t.Fatalf("unmatched refresh fenced off a valid change: called=%t err=%v", called, err)
	}
}

func TestRefreshAttentionObservationPreservesPayloadAndCollectionFence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	at := time.Now().UTC()
	if _, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "before", at), func([]byte) ([]StoredAttentionEvent, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{3 * time.Second, time.Second, 3 * time.Second} {
		observation := attentionObservationFixture("tracker", "before", at.Add(offset))
		observation.Payload = nil
		if matched, err := other.RefreshAttentionObservation(t.Context(), observation); err != nil || !matched {
			t.Fatalf("unchanged refresh at %s: matched=%t err=%v", offset, matched, err)
		}
	}
	if _, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "stale", at.Add(2*time.Second)), func([]byte) ([]StoredAttentionEvent, error) {
		t.Fatal("late older collection passed the refreshed fence")
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	committed, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "after", at.Add(4*time.Second)), func(previous []byte) ([]StoredAttentionEvent, error) {
		if string(previous) != "before" {
			t.Fatalf("refresh replaced the baseline payload: %q", previous)
		}
		return []StoredAttentionEvent{attentionObservationEvent("bead.closed")}, nil
	})
	if err != nil || len(committed) != 1 {
		t.Fatalf("new collection after refresh: events=%+v err=%v", committed, err)
	}
	// A second process may have published since the caller captured its
	// source. Refresh must compare the durable revision, not a local cache.
	if matched, err := other.RefreshAttentionObservation(t.Context(), attentionObservationFixture("tracker", "before", at.Add(5*time.Second))); err != nil || matched {
		t.Fatalf("superseded revision matched: matched=%t err=%v", matched, err)
	}
	events, err := store.GetAttentionEventsSince(0, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("refresh emitted or lost events: events=%+v err=%v", events, err)
	}
}

func TestRefreshAttentionObservationFailureCanRetry(t *testing.T) {
	for _, failure := range []string{"canceled", "write-failure"} {
		t.Run(failure, func(t *testing.T) {
			store := testStore(t)
			at := time.Now().UTC()
			if _, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "before", at), func([]byte) ([]StoredAttentionEvent, error) {
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if failure == "canceled" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			} else {
				// Fail after the UPDATE has run to prove its fence change rolls
				// back with the failed SQL statement.
				if _, err := store.db.Exec(`CREATE TRIGGER reject_attention_refresh AFTER UPDATE OF observed_at_ns ON attention_observations
					BEGIN SELECT RAISE(ABORT, 'injected fence failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			observation := attentionObservationFixture("tracker", "before", at.Add(3*time.Second))
			observation.Payload = nil
			matched, err := store.RefreshAttentionObservation(ctx, observation)
			if err == nil || matched {
				t.Fatalf("failed refresh reported success: matched=%t err=%v", matched, err)
			}
			if failure == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error = %v", err)
			}
			var observedAt int64
			if err := store.db.QueryRow(`SELECT observed_at_ns FROM attention_observations WHERE scope = 'tracker'`).Scan(&observedAt); err != nil || observedAt != at.UnixNano() {
				t.Fatalf("failed refresh changed the fence: observed_at=%d want=%d err=%v", observedAt, at.UnixNano(), err)
			}
			if failure == "write-failure" {
				if _, err := store.db.Exec(`DROP TRIGGER reject_attention_refresh`); err != nil {
					t.Fatal(err)
				}
			}
			if matched, err := store.RefreshAttentionObservation(t.Context(), observation); err != nil || !matched {
				t.Fatalf("refresh retry: matched=%t err=%v", matched, err)
			}
			if _, err := store.PublishAttentionObservation(t.Context(), attentionObservationFixture("tracker", "stale", at.Add(time.Second)), func([]byte) ([]StoredAttentionEvent, error) {
				t.Fatal("successful retry did not establish the collection fence")
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRefreshAttentionObservationRejectsInvalidInput(t *testing.T) {
	store := testStore(t)
	for _, tc := range []struct {
		name   string
		change func(*AttentionObservation)
	}{
		{"scope", func(o *AttentionObservation) { o.Scope = " " }},
		{"revision", func(o *AttentionObservation) { o.Revision = " " }},
		{"collection-time", func(o *AttentionObservation) { o.ObservedAt = time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := attentionObservationFixture("tracker", "current", time.Now().UTC())
			tc.change(observation)
			if matched, err := store.RefreshAttentionObservation(t.Context(), observation); err == nil || matched {
				t.Fatalf("invalid %s accepted: matched=%t err=%v", tc.name, matched, err)
			}
		})
	}
	if matched, err := store.RefreshAttentionObservation(nil, attentionObservationFixture("tracker", "current", time.Now().UTC())); err == nil || matched {
		t.Fatalf("nil context accepted: matched=%t err=%v", matched, err)
	}
	if matched, err := store.RefreshAttentionObservation(t.Context(), nil); err == nil || matched {
		t.Fatalf("nil observation accepted: matched=%t err=%v", matched, err)
	}
}
