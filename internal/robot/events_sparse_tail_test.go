package robot

import (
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
