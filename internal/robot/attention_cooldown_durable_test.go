package robot

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

func openDurableCooldownFeed(t *testing.T, dbPath string) (*AttentionFeed, *state.Store) {
	t.Helper()
	store := openFastRobotStateStore(t, dbPath)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour,
	}, WithAttentionStore(store))
	t.Cleanup(func() {
		feed.Stop()
		_ = store.Close()
	})
	return feed, store
}

func durableCooldownEvent(at time.Time, key string) AttentionEvent {
	return AttentionEvent{
		Ts: at.UTC().Format(time.RFC3339Nano), Session: "cooldown-session", Pane: 2,
		Category: EventCategoryAlert, Type: EventTypeAlertWarning, Source: "cooldown-test",
		Actionability: ActionabilityActionRequired, Severity: SeverityWarning,
		ReasonCode: "alert:quota", Summary: "quota at 92%", DedupKey: key,
	}
}

func assertDurableCooldownMetadata(t *testing.T, event AttentionEvent, window time.Duration, first, last time.Time) {
	t.Helper()
	if event.Details[attentionDetailResurfaced] != true {
		t.Fatalf("missing resurfaced marker: %+v", event.Details)
	}
	if got := attentionStringDetail(event.Details, attentionDetailResurfaceReason); got != attentionResurfaceReasonCooldownExpired {
		t.Fatalf("resurface reason = %q, want %q", got, attentionResurfaceReasonCooldownExpired)
	}
	if got := attentionFloatDetail(event.Details, attentionDetailCooldownSuppressedCount); got != 2 {
		t.Fatalf("suppressed recurrence count = %v, want 2", got)
	}
	if got := attentionFloatDetail(event.Details, attentionDetailCooldownWindowMS); got != float64(window.Milliseconds()) {
		t.Fatalf("cooldown window = %v ms, want %d", got, window.Milliseconds())
	}
	if got := attentionStringDetail(event.Details, attentionDetailCooldownSuppressedSince); got != first.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("first suppressed time = %q, want %s", got, first)
	}
	if got := attentionStringDetail(event.Details, attentionDetailCooldownLastSuppressed); got != last.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("last suppressed time = %q, want %s", got, last)
	}
}

func TestDurableAttentionCooldownResurfacingMetadata(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopen_before_suppression=%t", reopen), func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "attention.db")
			feed, store := openDurableCooldownFeed(t, dbPath)
			window := 2 * time.Minute
			at := time.Now().UTC().Add(-3 * time.Minute)
			const key = "alert|cooldown-session|quota"
			first, appended := feed.AppendDeduplicated(durableCooldownEvent(at, key), window)
			if !appended || first.Cursor <= 0 {
				t.Fatalf("initial publish = %+v, appended=%t", first, appended)
			}
			if reopen {
				feed.Stop()
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				// A new process has no recentDedup entry. SQLite must still
				// suppress the persisted occurrence, while the new feed tracks
				// the recurrence attempts it observes after startup.
				feed, store = openDurableCooldownFeed(t, dbPath)
			}
			for _, offset := range []time.Duration{30 * time.Second, 90 * time.Second} {
				if event, ok := feed.AppendDeduplicated(durableCooldownEvent(at.Add(offset), key), window); ok || event.Cursor != 0 {
					t.Fatalf("duplicate at %s published: %+v, appended=%t", offset, event, ok)
				}
			}
			rows, err := store.GetAttentionEventsSince(0, 10)
			if err != nil || len(rows) != 1 || rows[0].Cursor != first.Cursor {
				t.Fatalf("suppression changed durable journal: %+v, %v", rows, err)
			}
			next := durableCooldownEvent(at.Add(window+15*time.Second), key)
			next.Summary = "quota at 95%"
			resurfaced, appended := feed.AppendDeduplicated(next, window)
			if !appended || resurfaced.Cursor <= first.Cursor {
				t.Fatalf("resurfaced publish = %+v, appended=%t", resurfaced, appended)
			}
			assertDurableCooldownMetadata(t, resurfaced, window, at.Add(30*time.Second), at.Add(90*time.Second))
			feed.Stop()
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			replayedFeed, _ := openDurableCooldownFeed(t, dbPath)
			events, _, err := replayedFeed.Replay(0, 10)
			if err != nil || len(events) != 2 {
				t.Fatalf("reopened replay = %+v, %v; want two durable occurrences", events, err)
			}
			if events[1].Cursor != resurfaced.Cursor {
				t.Fatalf("replay cursor = %d, want %d", events[1].Cursor, resurfaced.Cursor)
			}
			assertDurableCooldownMetadata(t, events[1], window, at.Add(30*time.Second), at.Add(90*time.Second))
		})
	}
}

func TestDurableAttentionCooldownConcurrentIndependentFeeds(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "attention.db")
	feeds := make([]*AttentionFeed, 4)
	stores := make([]*state.Store, len(feeds))
	var deliveries atomic.Int64
	for i := range feeds {
		feeds[i], stores[i] = openDurableCooldownFeed(t, dbPath)
		unsubscribe := feeds[i].Subscribe(func(AttentionEvent) { deliveries.Add(1) })
		t.Cleanup(unsubscribe)
	}
	at := time.Now().UTC().Add(-3 * time.Minute)
	window := 2 * time.Minute
	const key = "alert|concurrent-processes|quota"
	type publishResult struct {
		event    AttentionEvent
		appended bool
	}
	var precedingCursor int64
	for round, offset := range []time.Duration{0, window + 15*time.Second} {
		start := make(chan struct{})
		results := make(chan publishResult, len(feeds))
		for i, feed := range feeds {
			eventKey := key
			if i%2 == 0 {
				eventKey = " " + key + " "
			}
			go func(feed *AttentionFeed, eventKey string) {
				<-start
				event, appended := feed.AppendDeduplicated(durableCooldownEvent(at.Add(offset), eventKey), window)
				results <- publishResult{event: event, appended: appended}
			}(feed, eventKey)
		}
		close(start)
		published := 0
		for range feeds {
			result := <-results
			if result.appended {
				published++
				if result.event.Cursor <= precedingCursor {
					t.Fatalf("round %d cursor = %d, want > %d", round, result.event.Cursor, precedingCursor)
				}
			} else if result.event.Cursor != 0 {
				t.Fatalf("suppressed event allocated cursor %d", result.event.Cursor)
			}
		}
		if published != 1 {
			t.Fatalf("round %d independently published %d copies, want one", round, published)
		}
		rows, err := stores[0].GetAttentionEventsSince(0, 10)
		if err != nil || len(rows) != round+1 {
			t.Fatalf("round %d durable journal = %+v, %v", round, rows, err)
		}
		precedingCursor = rows[len(rows)-1].Cursor
		if rows[len(rows)-1].DedupKey != key {
			t.Fatalf("durable cooldown key = %q, want %q", rows[len(rows)-1].DedupKey, key)
		}
		if got := deliveries.Load(); got != int64(round+1) {
			t.Fatalf("round %d subscriber deliveries = %d, want %d", round, got, round+1)
		}
		for _, feed := range feeds {
			if feed.ephemeralFromCursor.Load() != 0 {
				t.Fatal("concurrent publication unexpectedly fell back to journal-only mode")
			}
		}
	}
	for i, feed := range feeds {
		feed.Stop()
		if err := stores[i].Close(); err != nil {
			t.Fatal(err)
		}
	}
	reopened, store := openDurableCooldownFeed(t, dbPath)
	if event, ok := reopened.AppendDeduplicated(durableCooldownEvent(at.Add(window+30*time.Second), key), window); ok || event.Cursor != 0 {
		t.Fatalf("startup duplicated last committed occurrence: %+v, appended=%t", event, ok)
	}
	if latest, err := store.GetLatestEventCursor(); err != nil || latest != precedingCursor {
		t.Fatalf("startup advanced durable cursor to %d, want %d; error %v", latest, precedingCursor, err)
	}
}

func TestDurableAttentionCooldownReentrantSubscriber(t *testing.T) {
	t.Parallel()
	feed, store := openDurableCooldownFeed(t, filepath.Join(t.TempDir(), "attention.db"))
	window := 2 * time.Minute
	at := time.Now().UTC()
	const firstKey, followKey = "cooldown:first", "cooldown:follow"
	type publishResult struct {
		event    AttentionEvent
		appended bool
	}
	follow := make(chan publishResult, 1)
	duplicate := make(chan bool, 1)
	delivered := make(chan AttentionEvent, 2)
	unsubscribe := feed.Subscribe(func(event AttentionEvent) {
		delivered <- event
		if event.DedupKey == firstKey {
			next, ok := feed.AppendDeduplicated(durableCooldownEvent(at, followKey), window)
			follow <- publishResult{event: next, appended: ok}
			_, ok = feed.AppendDeduplicated(durableCooldownEvent(at, firstKey), window)
			duplicate <- ok
		}
	})
	defer unsubscribe()
	finished := make(chan publishResult, 1)
	go func() {
		event, ok := feed.AppendDeduplicated(durableCooldownEvent(at, firstKey), window)
		finished <- publishResult{event: event, appended: ok}
	}()
	var first publishResult
	select {
	case first = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber publication deadlocked while reentering durable cooldown")
	}
	if !first.appended {
		t.Fatal("initial durable publication was suppressed")
	}
	var next publishResult
	select {
	case next = <-follow:
	default:
		t.Fatal("subscriber did not finish its follow-on publication")
	}
	if !next.appended || <-duplicate {
		t.Fatalf("subscriber append/suppression failed: first=%+v, follow=%+v", first, next)
	}
	one, two := <-delivered, <-delivered
	if one.Cursor != first.event.Cursor || two.Cursor != next.event.Cursor || two.Cursor <= one.Cursor {
		t.Fatalf("subscriber delivery lost cursor order: %+v, %+v", one, two)
	}
	rows, err := store.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("reentrant durable journal = %+v, %v", rows, err)
	}
}
