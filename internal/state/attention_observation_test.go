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
