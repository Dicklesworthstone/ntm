package robot

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

func TestEventsSparseTail(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"journal", "sqlite", "forward-only"} {
		t.Run(backend, func(t *testing.T) {
			const count = 305
			event := func(i int) AttentionEvent {
				category := EventCategoryPane
				if i == 2 || i == 18 || i == 30 {
					category = EventCategoryAlert
				}
				return AttentionEvent{
					Cursor: int64(i), Session: "proj", Category: category,
					Ts:   time.Now().UTC().Format(time.RFC3339Nano),
					Type: EventTypeAlertWarning, Source: "test", Summary: fmt.Sprint(i),
					Severity: SeverityWarning, Actionability: ActionabilityInteresting,
				}
			}
			var options []AttentionFeedOption
			if backend != "journal" {
				store := newTestAttentionStore(t)
				err := store.Transaction(func(tx *state.Tx) error {
					for i := 1; i <= count; i++ {
						row := attentionEventToStored(event(i), time.Hour)
						if _, err := tx.AppendAttentionEvent(&row); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				var reader AttentionStore = store
				if backend == "forward-only" {
					reader = struct{ AttentionStore }{reader}
				}
				options = append(options, WithAttentionStore(reader))
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: count, RetentionPeriod: time.Hour}, options...)
			t.Cleanup(feed.Stop)
			if backend == "journal" {
				for i := 1; i <= count; i++ {
					feed.journal.Append(event(i))
				}
			}
			opts := EventsOptions{Feed: feed, Tail: true, Session: "proj", Limit: 2, Order: "desc",
				CategoryFilter: []string{string(EventCategoryAlert)}}
			out, status := BuildEventsOutput(opts)
			if status != 200 || !out.HasMore || len(out.Events) != 2 || out.Events[0].Cursor != 30 || out.Events[1].Cursor != 18 || out.NextCursor != count {
				t.Fatalf("descending sparse tail: status=%d result=%+v", status, out)
			}
			opts.Limit, opts.Order = 3, "asc"
			out, status = BuildEventsOutput(opts)
			if status != 200 || out.HasMore || len(out.Events) != 3 || out.Events[0].Cursor != 2 || out.Events[2].Cursor != 30 || out.NextCursor != count {
				t.Fatalf("exact-fit tail: status=%d result=%+v", status, out)
			}
			opts.Session = "absent"
			out, status = BuildEventsOutput(opts)
			if status != 200 || out.HasMore || len(out.Events) != 0 || out.NextCursor != count {
				t.Fatalf("empty scoped tail: status=%d result=%+v", status, out)
			}
		})
	}
}

func TestEventsTailHydratesBeforeFilteringAndPinsContinuation(t *testing.T) {
	t.Parallel()
	store := &boundaryAdvanceAttentionStore{Store: newTestAttentionStore(t)}
	feed := NewAttentionFeed(AttentionFeedConfig{RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	appendRow := func(summary string) int64 {
		t.Helper()
		row := attentionEventToStored(AttentionEvent{
			Ts: time.Now().UTC().Format(time.RFC3339Nano), Summary: summary, Session: "proj",
			Category: EventCategoryAlert, Type: EventTypeAlertWarning, Source: "test",
			Severity: SeverityInfo, Actionability: ActionabilityInteresting,
		}, time.Hour)
		cursor, err := store.Store.AppendAttentionEvent(&row)
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	match := appendRow("escalated by operator")
	key, err := store.ResolveAttentionItemKey(match)
	if err != nil {
		t.Fatal(err)
	}
	err = store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey: key, OverridePriority: "critical", State: state.AttentionStateNew,
	})
	if err != nil {
		t.Fatal(err)
	}
	var head, concurrent int64
	for i := 0; i < 20; i++ {
		head = appendRow(fmt.Sprint(i))
	}
	store.afterRead = func() { concurrent = appendRow("after tail began") }
	opts := EventsOptions{Feed: feed, Tail: true, Limit: 1, SeverityFilter: []string{string(SeverityCritical)}}
	out, status := BuildEventsOutput(opts)
	if status != 200 || out.HasMore || out.NextCursor != head || len(out.Events) != 1 || out.Events[0].Cursor != match || out.Events[0].Severity != SeverityCritical {
		t.Fatalf("operator-filtered tail: status=%d result=%+v", status, out)
	}
	next, status := BuildEventsOutput(EventsOptions{Feed: feed, SinceCursor: out.NextCursor})
	if status != 200 || concurrent <= head || len(next.Events) != 1 || next.Events[0].Cursor != concurrent {
		t.Fatalf("continuation: status=%d result=%+v", status, next)
	}
}

type failingOperatorReplayStore struct {
	*state.Store
	failAt int
	reads  int
	fault  error
}

func (s *failingOperatorReplayStore) GetAttentionItemStatesForCursors(cursors []int64) (map[int64]state.AttentionItemState, error) {
	s.reads++
	if s.reads == s.failAt {
		return nil, s.fault
	}
	return s.Store.GetAttentionItemStatesForCursors(cursors)
}

func TestEventsOperatorReadFailurePreservesReplay(t *testing.T) {
	store := &failingOperatorReplayStore{Store: newTestAttentionStore(t), fault: errors.New("operator state unavailable")}
	feed := NewAttentionFeed(AttentionFeedConfig{RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	// Place one of the two matches in the first reverse page and the other
	// on the next page. A failure on that page must discard the partial tail.
	var older, latest int64
	for i := 0; i < 10; i++ {
		event := AttentionEvent{
			Session: "proj", Category: EventCategoryPane, Type: EventTypeAlertWarning,
			Severity: SeverityInfo, Actionability: ActionabilityInteresting, Source: "test",
			Summary: fmt.Sprint(i), Ts: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if i == 1 || i == 9 {
			event.Category = EventCategoryAlert
		}
		row := attentionEventToStored(event, time.Hour)
		cursor, err := store.AppendAttentionEvent(&row)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			older = cursor
		}
		latest = cursor
	}
	opts := EventsOptions{Feed: feed, Tail: true, Limit: 2, CategoryFilter: []string{string(EventCategoryAlert)}}
	store.failAt = store.reads + 2
	out, status := BuildEventsOutput(opts)
	if status != 500 || out.Success || out.NextCursor != 0 || len(out.Events) != 0 {
		t.Fatalf("tail exposed partial results: status=%d result=%+v", status, out)
	}
	out, status = BuildEventsOutput(opts)
	if status != 200 || out.NextCursor != latest || out.HasMore || len(out.Events) != 2 || out.Events[0].Cursor != older || out.Events[1].Cursor != latest {
		t.Fatalf("tail retry: status=%d result=%+v", status, out)
	}

	store.failAt = store.reads + 1
	events, head, err := feed.ReplayForStream(older, 2)
	if !errors.Is(err, store.fault) || len(events) != 0 || head != 0 {
		t.Fatalf("stream returned incomplete page: events=%v head=%d err=%v", events, head, err)
	}
	opts = EventsOptions{Feed: feed, SinceCursor: older, Limit: 1}
	store.failAt = store.reads + 1
	out, status = BuildEventsOutput(opts)
	if status != 500 || out.Success || out.NextCursor != older || len(out.Events) != 0 {
		t.Fatalf("forward cursor after failure: status=%d result=%+v", status, out)
	}
	opts.SinceCursor = out.NextCursor
	out, status = BuildEventsOutput(opts)
	if status != 200 || len(out.Events) != 1 || out.Events[0].Cursor != older+1 {
		t.Fatalf("forward retry: status=%d result=%+v", status, out)
	}
}
