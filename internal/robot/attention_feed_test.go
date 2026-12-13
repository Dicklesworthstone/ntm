package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	ntmevents "github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/integrations/pt"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func newTestAttentionFeed(t *testing.T) *AttentionFeed {
	t.Helper()

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	return feed
}

func TestRefreshMailAttentionHeadlessWakesMailWaits(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	at := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "headless", ProjectPath: project, HealthStatus: state.HealthStatusHealthy, CollectedAt: at, StaleAfter: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	read := agentmail.FlexTime{Time: at}
	fetch := func(ctx context.Context, opts agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		if opts.ProjectKey != project || opts.AgentName != "BlueLake" || opts.IncludeBodies || opts.Limit != mailAttentionInboxLimit {
			return nil, fmt.Errorf("unexpected inbox options: %+v", opts)
		}
		return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{
			{ID: 11, From: "GreenStone", Subject: "New work", BodyMD: "private body must not enter attention"},
			{ID: 12, From: "GreenStone", Subject: "Please acknowledge", AckRequired: true},
			{ID: 13, From: "GreenStone", Subject: "Read but unacknowledged", AckRequired: true, ReadAt: &read},
			{ID: 14, From: "GreenStone", Subject: "Already handled", AckRequired: true, ReadAt: &read, AcknowledgedAt: &read},
		}}, nil
	}
	if err := refreshMailAttentionInboxes(context.Background(), feed, project, []string{"BlueLake"}, fetch); err != nil {
		t.Fatal(err)
	}
	out, code := BuildEventsOutput(EventsOptions{Feed: feed, Session: "headless", Limit: 100})
	if code != 200 || len(out.Events) != 4 {
		t.Fatalf("headless inbox events: code=%d events=%+v", code, out.Events)
	}
	received, acknowledgements := 0, 0
	for _, event := range out.Events {
		if strings.Contains(fmt.Sprint(event), "private body must not enter attention") {
			t.Fatal("inbox body leaked into attention")
		}
		switch event.Type {
		case EventTypeMailReceived:
			received++
		case EventTypeMailAckRequired:
			acknowledgements++
		}
	}
	if received != 2 || acknowledgements != 2 {
		t.Fatalf("received=%d acknowledgements=%d, want 2 each", received, acknowledgements)
	}
	for _, condition := range []string{WaitConditionMailPending, WaitConditionMailAckRequired} {
		got := checkAttentionConditionsWithFeedAndState(feed, []string{condition}, 0, "headless", "operator", nil)
		if got == nil || !got.Met || got.TriggerEvent == nil {
			t.Fatalf("%s did not wake headless operator: %+v", condition, got)
		}
	}
	before := feed.Stats().NewestCursor
	// A new feed has no process-local deduplication history. The durable journal
	// still prevents the resident monitor from replaying an unchanged inbox.
	restarted := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(restarted.Stop)
	if err := refreshMailAttentionInboxes(context.Background(), restarted, project, []string{"BlueLake"}, fetch); err != nil {
		t.Fatal(err)
	}
	// The dashboard uses these same publishers and must not duplicate the
	// headless monitor's notifications.
	restarted.PublishMailPending(project, "GreenStone", "BlueLake", "New work", 11, "")
	restarted.PublishMailAckRequired(project, "GreenStone", "BlueLake", "Please acknowledge", 12, "")
	if after, err := store.GetLatestEventCursor(); err != nil || after != before {
		t.Fatalf("unchanged inbox republished after restart: before=%d after=%d err=%v", before, after, err)
	}
}

func TestMailAttentionDedupIsolatesProjectRecipientAndSignal(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	project, other := t.TempDir(), t.TempDir()
	first := feed.PublishMailPending(project, "GreenStone", "BlueLake", "Review", 42, "")
	if first.Cursor == 0 {
		t.Fatal("first mail notification was not published")
	}
	feed.PublishMailPending(project, "GreenStone", "bluelake", "Review", 42, "")
	if feed.Stats().NewestCursor != first.Cursor {
		t.Fatal("recipient casing changed delivery identity")
	}
	feed.PublishMailPending(project, "GreenStone", "RedHill", "Review", 42, "")
	feed.PublishMailPending(other, "GreenStone", "BlueLake", "Review", 42, "")
	feed.PublishMailAckRequired(project, "GreenStone", "BlueLake", "Review", 42, "")
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 4 {
		t.Fatalf("distinct project, recipient, or signal was suppressed: events=%+v err=%v", events, err)
	}
}

func TestRefreshMailAttentionFindsPendingMailBeyondRecentPage(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	project := t.TempDir()
	read := agentmail.FlexTime{Time: time.Now().UTC()}
	var calls atomic.Int32
	fetch := func(ctx context.Context, opts agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		calls.Add(1)
		if opts.IncludeBodies || opts.ProjectKey != project || opts.AgentName != "BlueLake" {
			return nil, fmt.Errorf("unexpected inbox options: %+v", opts)
		}
		switch {
		case opts.UnreadOnly:
			return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 1, From: "GreenStone", Subject: "Older unread"}}}, nil
		case opts.AckOverdueOnly:
			// The Python server's sparse overdue view can omit sender and read_at
			// for already-read messages. This is acknowledgement evidence only.
			return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 2, Subject: "Older unacknowledged", AckRequired: true}}}, nil
		default:
			return &agentmail.InboxPage{Truncated: true, Messages: []agentmail.InboxMessage{{ID: 3, From: "GreenStone", Subject: "Recent handled", ReadAt: &read}}}, nil
		}
	}
	if err := refreshMailAttentionInboxes(context.Background(), feed, project, []string{"BlueLake"}, fetch); err != nil {
		t.Fatal(err)
	}
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 2 || calls.Load() != 3 {
		t.Fatalf("older pending mail missing: calls=%d events=%+v err=%v", calls.Load(), events, err)
	}
	if events[0].Type != EventTypeMailReceived || events[1].Type != EventTypeMailAckRequired {
		t.Fatalf("unexpected pending-mail signals: %+v", events)
	}
}

func TestRefreshMailAttentionSparseAcknowledgementPreservesObservedHeaders(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	project := t.TempDir()
	read := agentmail.FlexTime{Time: time.Now().UTC()}
	thread := "thread-7"
	fetch := func(ctx context.Context, opts agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		switch {
		case opts.UnreadOnly:
			return &agentmail.InboxPage{}, nil
		case opts.AckOverdueOnly:
			return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 7, AckRequired: true}}}, nil
		default:
			return &agentmail.InboxPage{Truncated: true, Messages: []agentmail.InboxMessage{{ID: 7, From: "GreenStone", Subject: "Keep this subject", ThreadID: &thread, ReadAt: &read}}}, nil
		}
	}
	if err := refreshMailAttentionInboxes(context.Background(), feed, project, []string{"BlueLake"}, fetch); err != nil {
		t.Fatal(err)
	}
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 1 {
		t.Fatalf("expected only pending acknowledgement: events=%+v err=%v", events, err)
	}
	event := events[0]
	if event.Type != EventTypeMailAckRequired || event.Details["from"] != "GreenStone" || event.Details["subject"] != "Keep this subject" || event.Details["thread_id"] != "thread-7" {
		t.Fatalf("sparse acknowledgement erased observed headers or invented unread mail: %+v", event)
	}
}

func TestRefreshMailAttentionKeepsHealthyInboxesOnPartialFailure(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	project := t.TempDir()
	unavailable := errors.New("injected inbox outage")
	fetch := func(ctx context.Context, opts agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		if opts.AgentName == "Broken" {
			return nil, unavailable
		}
		return &agentmail.InboxPage{Messages: []agentmail.InboxMessage{{ID: 1, From: "GreenStone", Subject: "Available inbox"}}}, nil
	}
	err := refreshMailAttentionInboxes(context.Background(), feed, project, []string{"Broken", "Healthy"}, fetch)
	if !errors.Is(err, unavailable) {
		t.Fatalf("inbox failure was hidden: %v", err)
	}
	events, _, replayErr := feed.Replay(0, 100)
	if replayErr != nil || len(events) != 1 || events[0].Details["to"] != "Healthy" {
		t.Fatalf("failed inbox silenced healthy recipient: events=%+v err=%v", events, replayErr)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var reads atomic.Int32
	err = refreshMailAttentionInboxes(ctx, feed, project, []string{"Healthy"}, func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error) {
		reads.Add(1)
		return nil, errors.New("must not read after cancellation")
	})
	if !errors.Is(err, context.Canceled) || reads.Load() != 0 {
		t.Fatalf("cancellation did not stop inbox reads: reads=%d err=%v", reads.Load(), err)
	}
}

func digestTestEvent(cursor int64, category EventCategory, eventType EventType, actionability Actionability, severity Severity, summary string) AttentionEvent {
	return AttentionEvent{
		Cursor:        cursor,
		Ts:            time.Date(2026, 3, 21, 4, 0, 0, 0, time.UTC).Add(time.Duration(cursor) * time.Second).Format(time.RFC3339Nano),
		Session:       "proj",
		Pane:          2,
		Category:      category,
		Type:          eventType,
		Actionability: actionability,
		Severity:      severity,
		Summary:       summary,
		Details: map[string]any{
			"pane_ref": "2",
		},
	}
}

func TestPtAttentionSessionUsesFinalSeparator(t *testing.T) {
	t.Parallel()

	if got := ptAttentionSession("", "my__project__cc_1"); got != "my__project" {
		t.Fatalf("ptAttentionSession() = %q, want %q", got, "my__project")
	}
}

// =============================================================================
// Cursor Allocator Tests
// =============================================================================

func TestCursorAllocator_Monotonic(t *testing.T) {
	t.Parallel()
	alloc := NewCursorAllocator()

	// Cursors must be strictly increasing
	prev := int64(0)
	for i := 0; i < 1000; i++ {
		cur := alloc.Next()
		if cur <= prev {
			t.Errorf("cursor %d not greater than previous %d", cur, prev)
		}
		prev = cur
	}
}

func TestCursorAllocator_Current(t *testing.T) {
	t.Parallel()
	alloc := NewCursorAllocator()

	// Current returns 0 before any allocations
	if got := alloc.Current(); got != 0 {
		t.Errorf("Current() before allocation = %d, want 0", got)
	}

	// Current returns the last allocated cursor
	c1 := alloc.Next()
	if got := alloc.Current(); got != c1 {
		t.Errorf("Current() after Next() = %d, want %d", got, c1)
	}

	c2 := alloc.Next()
	if got := alloc.Current(); got != c2 {
		t.Errorf("Current() after second Next() = %d, want %d", got, c2)
	}
}

func TestNewAttentionFeed_CustomJournalUsesDefaultRetentionForDurableEvents(t *testing.T) {
	t.Parallel()
	store := newStubAttentionStore()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       37,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	feed.Append(AttentionEvent{
		Category:      EventCategorySystem,
		Type:          EventTypeSystemHealthChange,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "retention must be durable",
	})

	if feed.config.RetentionPeriod != time.Hour {
		t.Fatalf("configured retention = %s, want %s", feed.config.RetentionPeriod, time.Hour)
	}
	if got := feed.journal.Stats().RetentionPeriod; got != time.Hour {
		t.Fatalf("journal retention = %s, want %s", got, time.Hour)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.events) != 1 {
		t.Fatalf("stored event count = %d, want 1", len(store.events))
	}
	stored := store.events[0]
	if stored.ExpiresAt == nil {
		t.Fatal("durable event expiry is nil when retention was omitted")
	}
	if got := stored.ExpiresAt.Sub(stored.Ts); got != time.Hour {
		t.Fatalf("durable event retention = %s, want %s", got, time.Hour)
	}
}

func TestCursorAllocator_AdvanceToNeverRegresses(t *testing.T) {
	t.Parallel()
	alloc := NewCursorAllocator()
	alloc.AdvanceTo(105)
	alloc.AdvanceTo(110)
	alloc.AdvanceTo(105)

	if got := alloc.Current(); got != 110 {
		t.Fatalf("Current() = %d, want 110", got)
	}
	if got := alloc.Next(); got != 111 {
		t.Fatalf("Next() = %d, want 111", got)
	}
}

func TestCursorAllocator_Concurrent(t *testing.T) {
	t.Parallel()
	alloc := NewCursorAllocator()
	const goroutines = 100
	const iterations = 100

	seen := make(map[int64]bool)
	var mu sync.Mutex
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				c := alloc.Next()
				mu.Lock()
				if seen[c] {
					t.Errorf("duplicate cursor %d", c)
				}
				seen[c] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	expected := goroutines * iterations
	if len(seen) != expected {
		t.Errorf("got %d unique cursors, want %d", len(seen), expected)
	}

	// Verify cursors are monotonic (all unique and starting from 1)
	for i := int64(1); i <= int64(expected); i++ {
		if !seen[i] {
			t.Errorf("cursor %d not allocated", i)
		}
	}
}

// =============================================================================
// Attention Journal Tests
// =============================================================================

func TestAttentionJournal_AppendAndReplay(t *testing.T) {
	t.Parallel()
	journal := NewAttentionJournal(100, time.Hour)

	// Append some events
	events := []AttentionEvent{
		{Cursor: 1, Ts: "2026-03-20T10:00:00Z", Summary: "Event 1"},
		{Cursor: 2, Ts: "2026-03-20T10:00:01Z", Summary: "Event 2"},
		{Cursor: 3, Ts: "2026-03-20T10:00:02Z", Summary: "Event 3"},
	}
	for _, e := range events {
		journal.Append(e)
	}

	// Replay from start (cursor 0)
	got, newest, err := journal.Replay(0, 100)
	if err != nil {
		t.Fatalf("Replay(0) error: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("Replay(0) returned %d events, want 3", len(got))
	}
	if newest != 3 {
		t.Errorf("newest cursor = %d, want 3", newest)
	}

	// Replay from cursor 1 (should get events 2 and 3)
	got, _, err = journal.Replay(1, 100)
	if err != nil {
		t.Fatalf("Replay(1) error: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("Replay(1) returned %d events, want 2", len(got))
	}

	// Replay from cursor -1 (start from "now")
	got, newest, err = journal.Replay(-1, 100)
	if err != nil {
		t.Fatalf("Replay(-1) error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Replay(-1) returned %d events, want 0", len(got))
	}
	if newest != 3 {
		t.Errorf("newest cursor from Replay(-1) = %d, want 3", newest)
	}
}

func TestAttentionJournal_Limit(t *testing.T) {
	t.Parallel()
	journal := NewAttentionJournal(100, time.Hour)

	// Append 10 events
	for i := int64(1); i <= 10; i++ {
		journal.Append(AttentionEvent{Cursor: i, Summary: "Event"})
	}

	// Replay with limit
	got, _, err := journal.Replay(0, 5)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(got) != 5 {
		t.Errorf("got %d events, want 5", len(got))
	}

	// Events should be oldest first
	if got[0].Cursor != 1 {
		t.Errorf("first event cursor = %d, want 1", got[0].Cursor)
	}
}

func TestAttentionJournal_Wraparound(t *testing.T) {
	t.Parallel()
	journal := NewAttentionJournal(5, time.Hour)

	// Append 10 events (will wrap around)
	for i := int64(1); i <= 10; i++ {
		journal.Append(AttentionEvent{Cursor: i, Summary: "Event"})
	}

	// Should only have the last 5 events
	stats := journal.Stats()
	if stats.Count != 5 {
		t.Errorf("count = %d, want 5", stats.Count)
	}
	if stats.OldestCursor < 6 {
		t.Errorf("oldest cursor = %d, want >= 6", stats.OldestCursor)
	}
	if stats.NewestCursor != 10 {
		t.Errorf("newest cursor = %d, want 10", stats.NewestCursor)
	}

	// Replay all should return 5 events
	got, _, err := journal.Replay(0, 100)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(got) != 5 {
		t.Errorf("got %d events, want 5", len(got))
	}
}

func TestAttentionJournal_CursorExpired(t *testing.T) {
	t.Parallel()
	journal := NewAttentionJournal(5, time.Hour)

	// Append events to cause wraparound
	for i := int64(1); i <= 10; i++ {
		journal.Append(AttentionEvent{Cursor: i, Summary: "Event"})
	}

	// Try to replay from expired cursor
	_, _, err := journal.Replay(3, 100)
	if err == nil {
		t.Fatal("expected CursorExpiredError, got nil")
	}

	expErr, ok := err.(*CursorExpiredError)
	if !ok {
		t.Fatalf("expected *CursorExpiredError, got %T", err)
	}

	if expErr.RequestedCursor != 3 {
		t.Errorf("RequestedCursor = %d, want 3", expErr.RequestedCursor)
	}
	if expErr.EarliestCursor < 6 {
		t.Errorf("EarliestCursor = %d, want >= 6", expErr.EarliestCursor)
	}

	// Verify ToDetails
	details := expErr.ToDetails()
	if details.RequestedCursor != 3 {
		t.Errorf("details.RequestedCursor = %d, want 3", details.RequestedCursor)
	}
	if details.ResyncCommand != "ntm --robot-snapshot" {
		t.Errorf("unexpected ResyncCommand: %s", details.ResyncCommand)
	}
}

func TestAttentionJournal_Stats(t *testing.T) {
	t.Parallel()
	journal := NewAttentionJournal(100, time.Hour)

	// Initial stats
	stats := journal.Stats()
	if stats.Size != 100 {
		t.Errorf("Size = %d, want 100", stats.Size)
	}
	if stats.Count != 0 {
		t.Errorf("Count = %d, want 0", stats.Count)
	}

	// After appending
	journal.Append(AttentionEvent{Cursor: 1})
	journal.Append(AttentionEvent{Cursor: 2})

	stats = journal.Stats()
	if stats.Count != 2 {
		t.Errorf("Count = %d, want 2", stats.Count)
	}
	if stats.TotalAppended != 2 {
		t.Errorf("TotalAppended = %d, want 2", stats.TotalAppended)
	}
}

// =============================================================================
// Attention Feed Tests
// =============================================================================

func TestAttentionFeed_Append(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0, // Disable heartbeats for tests
	})
	defer feed.Stop()

	// Append event without cursor (feed assigns it)
	event := AttentionEvent{
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Summary:       "Test event",
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
	}

	result := feed.Append(event)

	// Cursor should be assigned
	if result.Cursor == 0 {
		t.Error("cursor not assigned")
	}

	// Timestamp should be set
	if result.Ts == "" {
		t.Error("timestamp not set")
	}

	// Should be replayable
	events, _, err := feed.Replay(0, 100)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 1 {
		t.Errorf("got %d events, want 1", len(events))
	}
}

func TestAttentionFeed_Subscribe(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	received := make([]AttentionEvent, 0)
	var mu sync.Mutex

	unsub := feed.Subscribe(func(e AttentionEvent) {
		mu.Lock()
		received = append(received, e)
		mu.Unlock()
	})

	// Append events
	feed.Append(AttentionEvent{Summary: "Event 1"})
	feed.Append(AttentionEvent{Summary: "Event 2"})

	mu.Lock()
	if len(received) != 2 {
		t.Errorf("received %d events, want 2", len(received))
	}
	mu.Unlock()

	// Unsubscribe
	unsub()

	// Further events should not be received
	feed.Append(AttentionEvent{Summary: "Event 3"})

	mu.Lock()
	if len(received) != 2 {
		t.Errorf("received %d events after unsub, want 2", len(received))
	}
	mu.Unlock()
}

func TestAttentionFeed_CurrentCursor(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	if got := feed.CurrentCursor(); got != 0 {
		t.Errorf("CurrentCursor() before any events = %d, want 0", got)
	}

	e1 := feed.Append(AttentionEvent{Summary: "Event 1"})
	if got := feed.CurrentCursor(); got != e1.Cursor {
		t.Errorf("CurrentCursor() = %d, want %d", got, e1.Cursor)
	}

	e2 := feed.Append(AttentionEvent{Summary: "Event 2"})
	if got := feed.CurrentCursor(); got != e2.Cursor {
		t.Errorf("CurrentCursor() = %d, want %d", got, e2.Cursor)
	}
}

func TestAttentionFeed_HeartbeatLoopSkipsWithoutSubscribers(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	defer feed.Stop()

	time.Sleep(30 * time.Millisecond)

	if got := feed.CurrentCursor(); got != 0 {
		t.Fatalf("CurrentCursor() = %d, want 0 with no subscribers", got)
	}

	events, newest, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("Replay returned %d events, want 0", len(events))
	}
	if newest != 0 {
		t.Fatalf("Replay newest = %d, want 0", newest)
	}
}

func TestAttentionFeed_HeartbeatLoopPublishesEphemeralHeartbeats(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	defer feed.Stop()

	heartbeats := make(chan AttentionEvent, 4)
	unsub := feed.Subscribe(func(e AttentionEvent) {
		if e.Type != EventType(DefaultTransportLiveness.HeartbeatType) {
			return
		}
		select {
		case heartbeats <- e:
		default:
		}
	})
	defer unsub()

	var heartbeat AttentionEvent
	select {
	case heartbeat = <-heartbeats:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("timed out waiting for heartbeat")
	}

	// A heartbeat mirrors the current durable position instead of allocating
	// a cursor of its own (bd-fresh-eyes-audit .10): it is a liveness signal
	// with nothing to replay, and allocating would push the shared counter
	// past real event rowids.
	if heartbeat.Cursor != feed.cursor.Current() {
		t.Fatalf("heartbeat cursor = %d, want the current durable cursor %d", heartbeat.Cursor, feed.cursor.Current())
	}
	switch got := heartbeat.Details["subscriber_count"].(type) {
	case int:
		if got != 1 {
			t.Fatalf("heartbeat subscriber_count = %d, want 1", got)
		}
	case int64:
		if got != 1 {
			t.Fatalf("heartbeat subscriber_count = %d, want 1", got)
		}
	case float64:
		if got != 1 {
			t.Fatalf("heartbeat subscriber_count = %v, want 1", got)
		}
	default:
		t.Fatalf("heartbeat subscriber_count type = %T, value = %v, want numeric 1", got, got)
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("Replay returned %d events, want 0 for live-only heartbeats", len(events))
	}
	if got := feed.CurrentCursor(); got < heartbeat.Cursor {
		t.Fatalf("CurrentCursor() = %d, want at least %d", got, heartbeat.Cursor)
	}
}

func TestAttentionFeed_HeartbeatLoopDefersHeartbeatUntilQuiet(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 40 * time.Millisecond,
	})
	defer feed.Stop()

	heartbeats := make(chan AttentionEvent, 4)
	unsub := feed.Subscribe(func(e AttentionEvent) {
		if e.Type != EventType(DefaultTransportLiveness.HeartbeatType) {
			return
		}
		select {
		case heartbeats <- e:
		default:
		}
	})
	defer unsub()

	feed.Append(AttentionEvent{
		Category: EventCategoryAlert,
		Type:     EventTypeAlertAttentionRequired,
		Summary:  "real event proves liveness",
	})

	select {
	case heartbeat := <-heartbeats:
		t.Fatalf("heartbeat arrived before quiet period elapsed: %#v", heartbeat)
	case <-time.After(25 * time.Millisecond):
	}

	var heartbeat AttentionEvent
	select {
	case heartbeat = <-heartbeats:
	case <-time.After(120 * time.Millisecond):
		t.Fatal("timed out waiting for deferred heartbeat")
	}

	if got, ok := heartbeat.Details["last_event_time"].(string); !ok || got == "" {
		t.Fatalf("heartbeat last_event_time = %#v, want RFC3339 string", heartbeat.Details["last_event_time"])
	}
	switch got := heartbeat.Details["idle_ms"].(type) {
	case int64:
		if got < 0 {
			t.Fatalf("heartbeat idle_ms = %d, want non-negative", got)
		}
	case float64:
		if got < 0 {
			t.Fatalf("heartbeat idle_ms = %v, want non-negative", got)
		}
	default:
		t.Fatalf("heartbeat idle_ms type = %T, value = %v, want numeric", got, got)
	}
}

func TestAttentionFeed_StopWaitsForHeartbeatDelivery(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 5 * time.Millisecond,
	})

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once

	unsub := feed.Subscribe(func(e AttentionEvent) {
		if e.Type != EventType(DefaultTransportLiveness.HeartbeatType) {
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	})
	defer unsub()
	defer func() {
		releaseOnce.Do(func() { close(release) })
		feed.Stop()
	}()

	select {
	case <-started:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("timed out waiting for heartbeat delivery to start")
	}

	stopped := make(chan struct{})
	go func() {
		feed.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop() returned before in-flight heartbeat delivery completed")
	case <-time.After(50 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop() did not wait for heartbeat delivery")
	}
}

func TestAttentionFeed_ConcurrentAppend(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       10000,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	const goroutines = 10
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				feed.Append(AttentionEvent{Summary: "Concurrent event"})
			}
		}()
	}
	wg.Wait()

	// All events should be in journal
	stats := feed.Stats()
	expected := int64(goroutines * iterations)
	if stats.TotalAppended != expected {
		t.Errorf("TotalAppended = %d, want %d", stats.TotalAppended, expected)
	}
}

func TestAttentionFeed_SubscriberPanicRecovery(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	var received atomic.Int32

	// Subscriber that panics
	feed.Subscribe(func(e AttentionEvent) {
		panic("test panic")
	})

	// Good subscriber
	feed.Subscribe(func(e AttentionEvent) {
		received.Add(1)
	})

	// Append should not crash despite panicking subscriber
	feed.Append(AttentionEvent{Summary: "Event 1"})

	if got := received.Load(); got != 1 {
		t.Errorf("good subscriber received = %d, want 1", got)
	}
}

func TestAttentionFeed_SubscriberCanAppendFollowOnEvent(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	feed.Subscribe(func(e AttentionEvent) {
		if e.Summary == "seed" {
			feed.Append(AttentionEvent{Summary: "follow-up"})
		}
	})

	done := make(chan struct{})
	go func() {
		feed.Append(AttentionEvent{Summary: "seed"})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Append deadlocked when subscriber emitted a follow-up event")
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].Summary != "seed" || events[1].Summary != "follow-up" {
		t.Fatalf("unexpected replay order: %#v", events)
	}
}

func TestAttentionFeed_SubscriberFollowOnEventPreservesDeliveryOrder(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	feed.Subscribe(func(e AttentionEvent) {
		if e.Summary == "seed" {
			feed.Append(AttentionEvent{Summary: "follow-up"})
		}
	})

	received := make([]string, 0, 2)
	feed.Subscribe(func(e AttentionEvent) {
		received = append(received, e.Summary)
	})

	feed.Append(AttentionEvent{Summary: "seed"})

	if len(received) != 2 {
		t.Fatalf("received %d events, want 2", len(received))
	}
	if received[0] != "seed" || received[1] != "follow-up" {
		t.Fatalf("delivery order = %#v, want []string{\"seed\", \"follow-up\"}", received)
	}
}

func TestAttentionFeed_QueuedFollowOnEventUsesStableSnapshot(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	details := map[string]any{"status": "original"}
	received := make(chan AttentionEvent, 1)

	feed.Subscribe(func(e AttentionEvent) {
		if e.Summary == "seed" {
			followUp := AttentionEvent{
				Summary:       "follow-up",
				Details:       details,
				Actionability: ActionabilityInteresting,
			}
			feed.Append(followUp)
			details["status"] = "mutated"
			return
		}
		if e.Summary == "follow-up" {
			received <- e
		}
	})

	feed.Append(AttentionEvent{Summary: "seed"})

	var delivered AttentionEvent
	select {
	case delivered = <-received:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for follow-up delivery")
	}

	if got := delivered.Details["status"]; got != "original" {
		t.Fatalf("delivered status = %v, want %q", got, "original")
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if got := events[1].Details["status"]; got != "original" {
		t.Fatalf("replayed status = %v, want %q", got, "original")
	}
}

func TestAttentionFeed_PublishActuationOutcome(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)

	published := feed.PublishActuation(ActuationRecord{
		Session:        "proj",
		Action:         "send",
		Stage:          ActuationStageOutcome,
		Source:         "robot.send",
		Method:         "paste_enter",
		RequestID:      "req-123",
		CorrelationID:  "corr-123",
		IdempotencyKey: "idem-123",
		Targets:        []string{"2"},
		Successful:     []string{"2"},
		MessagePreview: "safe preview",
		Result:         "succeeded",
		Summary:        "send completed for 1 target(s)",
		ReasonCode:     "actuation_succeeded",
		Actionability:  ActionabilityInteresting,
		Severity:       SeverityInfo,
	})

	if published.Category != EventCategoryActuation {
		t.Fatalf("Category = %q, want %q", published.Category, EventCategoryActuation)
	}
	if published.Type != EventTypeActuationOutcome {
		t.Fatalf("Type = %q, want %q", published.Type, EventTypeActuationOutcome)
	}
	if published.Pane != 2 {
		t.Fatalf("Pane = %d, want 2", published.Pane)
	}
	if got := published.Details["request_id"]; got != "req-123" {
		t.Fatalf("request_id = %#v, want req-123", got)
	}
	if got := published.Details["correlation_id"]; got != "corr-123" {
		t.Fatalf("correlation_id = %#v, want corr-123", got)
	}
	if got := published.Details["idempotency_key"]; got != "idem-123" {
		t.Fatalf("idempotency_key = %#v, want idem-123", got)
	}
	if got := published.Details["target_ref"]; got != "session:proj:2" {
		t.Fatalf("target_ref = %#v, want session:proj:2", got)
	}
	if got := published.Details["message_preview"]; got != "safe preview" {
		t.Fatalf("message_preview = %#v, want safe preview", got)
	}

	replayed, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d actuation events, want 1", len(replayed))
	}
	if replayed[0].ReasonCode != "actuation_succeeded" {
		t.Fatalf("ReasonCode = %q, want actuation_succeeded", replayed[0].ReasonCode)
	}
}

func TestAttentionFeed_PublishActuationVerificationTimeout(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)

	published := feed.PublishActuation(ActuationRecord{
		Session:       "proj",
		Action:        "interrupt",
		Stage:         ActuationStageVerification,
		Source:        "robot.interrupt",
		Method:        "ctrl_c",
		RequestID:     "req-verify",
		CorrelationID: "corr-verify",
		Targets:       []string{"1", "3"},
		Successful:    []string{"1"},
		Pending:       []string{"3"},
		Verification:  "timed_out",
		TimedOut:      true,
		Summary:       "interrupt verification timed out for 1 target(s)",
		ReasonCode:    "actuation_verification_timeout",
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
	})

	if published.Type != EventTypeActuationVerified {
		t.Fatalf("Type = %q, want %q", published.Type, EventTypeActuationVerified)
	}
	if published.Actionability != ActionabilityActionRequired {
		t.Fatalf("Actionability = %q, want %q", published.Actionability, ActionabilityActionRequired)
	}
	if published.Severity != SeverityWarning {
		t.Fatalf("Severity = %q, want %q", published.Severity, SeverityWarning)
	}
	if got := published.Details["verification_state"]; got != "timed_out" {
		t.Fatalf("verification_state = %#v, want timed_out", got)
	}
	if got := published.Details["pending_count"]; got != 1 {
		t.Fatalf("pending_count = %#v, want 1", got)
	}
	if got := published.Details["timed_out"]; got != true {
		t.Fatalf("timed_out = %#v, want true", got)
	}
}

// A kill emits session_killed and the legacy session_ended; the feed keeps one
// record of it (bd-zp9su).
func TestNewBusAttentionEvent_KillRecordedOnce(t *testing.T) {
	t.Parallel()
	if _, ok := NewBusAttentionEvent(ntmevents.NewWebhookEvent(ntmevents.WebhookSessionKilled, "proj", "", "", "Killed session 'proj'", nil)); ok {
		t.Fatal("session_killed must not add a second record next to session_ended")
	}
	ended, ok := NewBusAttentionEvent(ntmevents.NewWebhookEvent(ntmevents.WebhookSessionEnded, "proj", "", "", "Killed session 'proj'", nil))
	if !ok || ended.Type != EventTypeSessionDestroyed {
		t.Fatalf("session_ended = %+v ok=%v, want one session destroyed record", ended, ok)
	}
}

func TestAttentionFeed_SubscribeEventBus(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	bus := ntmevents.NewEventBus(10)

	unsubscribeBus := feed.SubscribeEventBus(bus)
	defer unsubscribeBus()

	bus.PublishSync(ntmevents.NewWebhookEvent(ntmevents.WebhookAgentCrashed, "proj", "%3", "claude", "Agent claude crashed: Pane no longer exists", nil))

	replayed, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay after unsubscribe error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d events after unsubscribe, want 1", len(replayed))
	}
	if replayed[0].Type != EventTypeAgentError || replayed[0].Actionability != ActionabilityActionRequired {
		t.Fatalf("live bus event = %q/%q, want %q/%q", replayed[0].Type, replayed[0].Actionability, EventTypeAgentError, ActionabilityActionRequired)
	}

	unsubscribeBus()
	bus.PublishSync(ntmevents.NewWebhookEvent(ntmevents.WebhookAgentRateLimit, "proj", "%3", "claude", "after unsubscribe", nil))

	replayed, _, err = feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay after unsubscribe error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d events after unsubscribe, want 1", len(replayed))
	}
}

// TestAttentionFeed_RepeatedAgentErrorKeepsOneItem is the ntm#359 regression
// guard: repeats of the same agent.error for one pane used to get a fresh
// cursor-only attention_item_key and attention_state "new" each time, even
// with an identical fingerprint, so digest consumers that dedupe by item key
// re-alerted on every repeat and an acknowledgement never stuck.
func TestAttentionFeed_RepeatedAgentErrorKeepsOneItem(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	bus := ntmevents.NewEventBus(10)
	unsubscribe := feed.SubscribeEventBus(bus)
	defer unsubscribe()

	crash := func(pane string) ntmevents.WebhookEvent {
		return ntmevents.NewWebhookEvent(ntmevents.WebhookAgentCrashed, "god", pane, "cc",
			"Agent cc crashed: Agent unhealthy", map[string]string{"pane_index": "1", "reason": "Agent unhealthy"})
	}
	bus.PublishSync(crash("%1"))
	bus.PublishSync(crash("%1"))
	bus.PublishSync(crash("%2"))

	replayed, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay() error: %v", err)
	}
	if len(replayed) != 3 {
		t.Fatalf("replayed %d events, want every occurrence recorded (3)", len(replayed))
	}
	const wantKey = "dedup:agent|error|god|%1|cc"
	first, second, other := replayed[0], replayed[1], replayed[2]
	if first.Cursor == second.Cursor {
		t.Fatalf("repeats share cursor %d; each occurrence must keep its own record", first.Cursor)
	}
	for _, event := range []AttentionEvent{first, second} {
		if got := attentionStringDetail(event.Details, attentionDetailItemKey); got != wantKey {
			t.Fatalf("cursor %d attention_item_key = %q, want %q", event.Cursor, got, wantKey)
		}
	}
	if got := attentionStringDetail(other.Details, attentionDetailItemKey); got == wantKey || !strings.HasPrefix(got, "dedup:agent|error|god|%2|") {
		t.Fatalf("other pane attention_item_key = %q, want its own item", got)
	}

	// An operator acknowledges the item; the next identical repeat keeps that
	// state instead of arriving as a new item.
	if err := store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey:     wantKey,
		DedupKey:    strings.TrimPrefix(wantKey, "dedup:"),
		State:       state.AttentionStateAcknowledged,
		Fingerprint: attentionStringDetail(second.Details, attentionDetailFingerprint),
	}); err != nil {
		t.Fatalf("UpsertAttentionItemState() error: %v", err)
	}
	bus.PublishSync(crash("%1"))
	replayed, _, err = feed.Replay(other.Cursor, 10)
	if err != nil {
		t.Fatalf("Replay() after acknowledgement error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d events after acknowledgement, want 1", len(replayed))
	}
	repeat := replayed[0]
	if got := attentionStringDetail(repeat.Details, attentionDetailItemKey); got != wantKey {
		t.Fatalf("repeat attention_item_key = %q, want %q", got, wantKey)
	}
	if got := attentionStringDetail(repeat.Details, attentionDetailState); got != string(state.AttentionStateAcknowledged) {
		t.Fatalf("repeat attention_state = %q, want %q", got, state.AttentionStateAcknowledged)
	}

	// Without a pane there is nothing to scope the item to: keep the
	// per-occurrence identity rather than merging a session's agents.
	if key := agentErrorDedupKey("god", "", "cc"); key != "" {
		t.Fatalf("agentErrorDedupKey without pane = %q, want empty", key)
	}
}

// =============================================================================
// Store-backed Persistence Tests (bd-j9jo3.4.1)
// =============================================================================

func TestAttentionFeed_StoreBackedPersistence(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	// Append event - should persist to store
	event := AttentionEvent{
		Session:       "test-proj",
		Pane:          1,
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Source:        "test",
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		ReasonCode:    "agent:state:busy",
		Summary:       "agent state changed",
		Details:       map[string]any{"old": "idle", "new": "busy"},
		NextActions: []NextAction{{
			Action: "robot-status",
			Args:   "--robot-status",
			Reason: "Inspect the updated agent state",
		}},
		DedupKey: "agent|test-proj|1|busy",
	}
	appended := feed.Append(event)

	if appended.Cursor <= 0 {
		t.Fatalf("appended event should have positive cursor, got %d", appended.Cursor)
	}

	// Verify replay from store works
	replayed, latestCursor, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("expected 1 replayed event, got %d", len(replayed))
	}
	if replayed[0].Cursor != appended.Cursor {
		t.Fatalf("replayed cursor = %d, want %d", replayed[0].Cursor, appended.Cursor)
	}
	if replayed[0].Summary != "agent state changed" {
		t.Fatalf("replayed summary = %q, want %q", replayed[0].Summary, "agent state changed")
	}
	if replayed[0].ReasonCode != event.ReasonCode {
		t.Fatalf("replayed reason code = %q, want %q", replayed[0].ReasonCode, event.ReasonCode)
	}
	if replayed[0].DedupKey != event.DedupKey {
		t.Fatalf("replayed dedup key = %q, want %q", replayed[0].DedupKey, event.DedupKey)
	}
	if len(replayed[0].NextActions) != 1 || replayed[0].NextActions[0].Action != "robot-status" {
		t.Fatalf("replayed next actions = %+v, want robot-status action", replayed[0].NextActions)
	}
	if latestCursor < appended.Cursor {
		t.Fatalf("latest cursor = %d, should be >= appended cursor %d", latestCursor, appended.Cursor)
	}

	// Verify stats reflect store state
	stats := feed.Stats()
	if stats.Count != 1 {
		t.Fatalf("stats.Count = %d, want 1", stats.Count)
	}
	if stats.NewestCursor != appended.Cursor {
		t.Fatalf("stats.NewestCursor = %d, want %d", stats.NewestCursor, appended.Cursor)
	}
}

func TestAttentionFeed_StoreSyncCursorOnStartup(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)

	// Pre-seed store with events
	for i := 0; i < 5; i++ {
		stored := state.StoredAttentionEvent{
			Ts:            time.Now().UTC(),
			SessionName:   "proj",
			Category:      "agent",
			EventType:     "agent.state_change",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityInfo,
			Summary:       "seeded event",
			DedupCount:    1,
		}
		if _, err := store.AppendAttentionEvent(&stored); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	// Create feed with store - should sync cursor
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	// Cursor should be synced from store (at least 5)
	currentCursor := feed.CurrentCursor()
	if currentCursor < 5 {
		t.Fatalf("cursor should be synced from store (>= 5), got %d", currentCursor)
	}

	// New events should get cursors after the synced value
	appended := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategorySystem,
		Type:          EventTypeSystemHealthChange,
		Source:        "test",
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "new event after sync",
	})

	if appended.Cursor <= currentCursor {
		t.Fatalf("new event cursor %d should be > synced cursor %d", appended.Cursor, currentCursor)
	}
}

func TestAttentionFeed_ReplayForIncidentIncludesBoundedContext(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	appendStored := func(ts time.Time, summary string) int64 {
		t.Helper()
		cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "proj",
			Category:      "incident",
			EventType:     "incident.replayed",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityWarning,
			Summary:       summary,
		})
		if err != nil {
			t.Fatalf("AppendAttentionEvent(%q): %v", summary, err)
		}
		return cursor
	}

	contextCursor := appendStored(now.Add(-25*time.Second), "context")
	firstIncidentCursor := appendStored(now.Add(-18*time.Second), "incident-1")
	secondIncidentCursor := appendStored(now.Add(-11*time.Second), "incident-2")
	appendStored(now.Add(-5*time.Second), "after")

	if err := store.CreateIncident(&state.Incident{
		ID:          "inc-replay",
		Title:       "incident replay",
		Fingerprint: "incident.replay:test",
		Family:      "incident.replay",
		Category:    "testing",
		Status:      state.IncidentStatusOpen,
		Severity:    state.SeverityWarning,
		EventCount:  2,
		StartedAt:   now.Add(-18 * time.Second),
		LastEventAt: now.Add(-11 * time.Second),
	}); err != nil {
		t.Fatalf("CreateIncident(): %v", err)
	}
	for _, cursor := range []int64{firstIncidentCursor, secondIncidentCursor} {
		if err := store.LinkEventToIncident("inc-replay", cursor); err != nil {
			t.Fatalf("LinkEventToIncident(%d): %v", cursor, err)
		}
	}

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	events, latestCursor, err := feed.ReplayForIncident("inc-replay", 10*time.Second, 0)
	if err != nil {
		t.Fatalf("ReplayForIncident() error: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("ReplayForIncident() returned %d events, want 3", len(events))
	}
	if got := []int64{events[0].Cursor, events[1].Cursor, events[2].Cursor}; got[0] != contextCursor || got[1] != firstIncidentCursor || got[2] != secondIncidentCursor {
		t.Fatalf("ReplayForIncident() cursors = %v", got)
	}
	if latestCursor < secondIncidentCursor {
		t.Fatalf("latestCursor = %d, want >= %d", latestCursor, secondIncidentCursor)
	}
}

func TestAttentionFeed_ReconstructAsOfReturnsRecentWindowAndMetadata(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	appendStored := func(ts time.Time, summary string) {
		t.Helper()
		if _, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "proj",
			Category:      "incident",
			EventType:     "incident.replayed",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityWarning,
			Summary:       summary,
		}); err != nil {
			t.Fatalf("AppendAttentionEvent(%q): %v", summary, err)
		}
	}

	appendStored(now.Add(-40*time.Second), "older")
	appendStored(now.Add(-20*time.Second), "target-1")
	appendStored(now.Add(-15*time.Second), "target-2")
	appendStored(now.Add(-5*time.Second), "future")

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	events, meta, err := feed.ReconstructAsOf(EventsOptions{AsOf: now.Add(-10 * time.Second), Limit: 2})
	if err != nil {
		t.Fatalf("ReconstructAsOf() error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("ReconstructAsOf() returned %d events, want 2", len(events))
	}
	if events[0].Summary != "target-1" || events[1].Summary != "target-2" {
		t.Fatalf("ReconstructAsOf() summaries = [%q %q], want [target-1 target-2]", events[0].Summary, events[1].Summary)
	}
	if meta == nil {
		t.Fatal("ReconstructAsOf() meta is nil")
	}
	if meta.Method != "event_replay" {
		t.Fatalf("meta.Method = %q, want event_replay", meta.Method)
	}
	if meta.Confidence != ReconstructionConfidenceMedium {
		t.Fatalf("meta.Confidence = %q, want %q", meta.Confidence, ReconstructionConfidenceMedium)
	}
	if meta.EventsReplayed != 2 {
		t.Fatalf("meta.EventsReplayed = %d, want 2", meta.EventsReplayed)
	}
	if meta.ActualEnd != events[1].Ts {
		t.Fatalf("meta.ActualEnd = %q, want %q", meta.ActualEnd, events[1].Ts)
	}

	foundReconstructed := false
	foundPartial := false
	for _, warning := range meta.Warnings {
		if warning == "RECONSTRUCTED" {
			foundReconstructed = true
		}
		if warning == "PARTIAL_DATA" {
			foundPartial = true
		}
	}
	if !foundReconstructed || !foundPartial {
		t.Fatalf("meta.Warnings = %#v, want RECONSTRUCTED and PARTIAL_DATA", meta.Warnings)
	}
}

func TestBuildEventsOutput_IncidentReplayIncludesHistoricalMetadata(t *testing.T) {

	store := newTestAttentionStore(t)

	now := time.Now().UTC().Truncate(time.Second)
	appendStored := func(ts time.Time, summary string) int64 {
		t.Helper()
		cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "proj",
			Category:      "incident",
			EventType:     "incident.replayed",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityWarning,
			Summary:       summary,
		})
		if err != nil {
			t.Fatalf("AppendAttentionEvent(%q): %v", summary, err)
		}
		return cursor
	}

	contextCursor := appendStored(now.Add(-25*time.Second), "context")
	firstIncidentCursor := appendStored(now.Add(-18*time.Second), "incident-1")
	secondIncidentCursor := appendStored(now.Add(-11*time.Second), "incident-2")
	appendStored(now.Add(-5*time.Second), "after")

	if err := store.CreateIncident(&state.Incident{
		ID:          "inc-replay",
		Title:       "incident replay",
		Fingerprint: "incident.replay:test",
		Family:      "incident.replay",
		Category:    "testing",
		Status:      state.IncidentStatusOpen,
		Severity:    state.SeverityWarning,
		EventCount:  2,
		StartedAt:   now.Add(-18 * time.Second),
		LastEventAt: now.Add(-11 * time.Second),
	}); err != nil {
		t.Fatalf("CreateIncident(): %v", err)
	}
	for _, cursor := range []int64{firstIncidentCursor, secondIncidentCursor} {
		if err := store.LinkEventToIncident("inc-replay", cursor); err != nil {
			t.Fatalf("LinkEventToIncident(%d): %v", cursor, err)
		}
	}

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	oldFeed := PeekAttentionFeed()
	SetAttentionFeed(feed)
	t.Cleanup(func() {
		SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	output, status := BuildEventsOutput(EventsOptions{
		IncidentID:    "inc-replay",
		Limit:         10,
		WindowBefore:  10 * time.Second,
		Store:         store,
		ExplicitStore: true,
	})
	if status != 200 {
		t.Fatalf("status = %d, want 200", status)
	}
	if !output.Success {
		t.Fatalf("expected success, got %#v", output)
	}
	if output.ReplayTarget == nil || output.ReplayTarget.Mode != "incident_replay" {
		t.Fatalf("ReplayTarget = %#v, want incident_replay", output.ReplayTarget)
	}
	if output.ReplayTarget.Ref != "incident:inc-replay" {
		t.Fatalf("ReplayTarget.Ref = %q, want incident:inc-replay", output.ReplayTarget.Ref)
	}
	if output.Incident == nil || output.Incident.ID != "inc-replay" {
		t.Fatalf("Incident = %#v, want inc-replay anchor", output.Incident)
	}
	if output.Boundedness == nil || output.Boundedness.RequestedRangeMS != (10*time.Second+DefaultIncidentReplayWindowAfter).Milliseconds() {
		t.Fatalf("Boundedness = %#v, want requested_range_ms=%d", output.Boundedness, (10*time.Second + DefaultIncidentReplayWindowAfter).Milliseconds())
	}
	if len(output.Events) != 4 {
		t.Fatalf("len(output.Events) = %d, want 4", len(output.Events))
	}
	if got := []int64{output.Events[0].Cursor, output.Events[1].Cursor, output.Events[2].Cursor, output.Events[3].Cursor}; got[0] != contextCursor || got[1] != firstIncidentCursor || got[2] != secondIncidentCursor || got[3] <= secondIncidentCursor {
		t.Fatalf("output event cursors = %v", got)
	}
}

type asOfSessionLookupErrorStore struct {
	*stubAttentionStore
}

func (*asOfSessionLookupErrorStore) GetRuntimeSession(string) (*state.RuntimeSession, error) {
	return nil, errors.New("session lookup unavailable")
}

func TestBuildEventsOutputAsOfPreservesCursorOnScopeFailure(t *testing.T) {
	t.Parallel()

	store := &asOfSessionLookupErrorStore{newStubAttentionStore()}
	store.seed("already consumed")
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 10, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	out, status := BuildEventsOutput(EventsOptions{
		Feed: feed, AsOf: time.Now().UTC().Add(-time.Second), Session: "proj", SinceCursor: 1,
	})
	if status != 500 || out.Success || out.NextCursor != 1 || len(out.Events) != 0 {
		t.Fatalf("as-of session lookup failure reset the cursor: status=%d output=%+v", status, out)
	}
}

func TestBuildEventsOutputAsOfFindsLatestMatchesAcrossBusySessions(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)
	asOf := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	appendEvent := func(ts time.Time, session, category, summary string) int64 {
		t.Helper()
		cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts: ts, SessionName: session, Category: category, EventType: "test.observation",
			Source: "test", Summary: summary, Severity: state.SeverityWarning,
			Actionability: state.ActionabilityInteresting,
		})
		if err != nil {
			t.Fatalf("append %q: %v", summary, err)
		}
		return cursor
	}

	// A late-arriving observation has the higher cursor but an older time.
	latest := appendEvent(asOf, "proj", "mail", "latest")
	// Force the keyset to cross a page in the middle of an equal-timestamp run.
	for i := 0; i < 270; i++ {
		appendEvent(asOf, "other", "mail", "other session")
	}
	appendEvent(asOf, "proj", "agent", "wrong category")
	older := appendEvent(asOf.Add(-time.Minute), "proj", "mail", "older")
	appendEvent(asOf.Add(time.Second), "proj", "mail", "future")
	appendEvent(asOf.Add(-2*time.Hour), "proj", "mail", "outside lookback")

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:     100,
		RetentionPeriod: time.Hour,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	opts := EventsOptions{AsOf: asOf, Limit: 2, Feed: feed, Session: "proj", CategoryFilter: []string{"mail"}}
	output, status := BuildEventsOutput(opts)
	if status != 200 || len(output.Events) != 2 || output.Events[0].Cursor != older || output.Events[1].Cursor != latest {
		t.Fatalf("as-of replay lost the most recent matching observations: %+v", output)
	}
	if output.Reconstruction == nil || output.Reconstruction.EventsReplayed != 2 || output.Reconstruction.Partial ||
		output.Boundedness == nil || output.Boundedness.Truncated || output.NextCursor != older {
		t.Fatalf("unrelated observations affected replay bounds: %+v", output)
	}

	opts.Limit = 1
	output, status = BuildEventsOutput(opts)
	if status != 200 || len(output.Events) != 1 || output.Events[0].Cursor != latest ||
		output.Reconstruction == nil || !output.Reconstruction.Partial || output.Boundedness == nil || !output.Boundedness.Truncated {
		t.Fatalf("bounded replay did not identify the newest observation and omitted match: %+v", output)
	}
}

func TestBuildEventsOutput_AsOfIncludesHistoricalMetadata(t *testing.T) {

	store := newTestAttentionStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	appendStored := func(ts time.Time, summary string) {
		t.Helper()
		if _, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "proj",
			Category:      "incident",
			EventType:     "incident.replayed",
			Source:        "test",
			Actionability: state.ActionabilityInteresting,
			Severity:      state.SeverityWarning,
			Summary:       summary,
		}); err != nil {
			t.Fatalf("AppendAttentionEvent(%q): %v", summary, err)
		}
	}

	appendStored(now.Add(-40*time.Second), "older")
	appendStored(now.Add(-20*time.Second), "target-1")
	appendStored(now.Add(-15*time.Second), "target-2")
	appendStored(now.Add(-5*time.Second), "future")

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	oldFeed := PeekAttentionFeed()
	SetAttentionFeed(feed)
	t.Cleanup(func() {
		SetAttentionFeed(oldFeed)
		feed.Stop()
	})

	asOf := now.Add(-10 * time.Second)
	output, status := BuildEventsOutput(EventsOptions{
		AsOf:  asOf,
		Limit: 2,
	})
	if status != 200 {
		t.Fatalf("status = %d, want 200", status)
	}
	if !output.Success {
		t.Fatalf("expected success, got %#v", output)
	}
	if output.ReplayTarget == nil || output.ReplayTarget.Mode != "as_of" {
		t.Fatalf("ReplayTarget = %#v, want as_of", output.ReplayTarget)
	}
	if output.ReplayTarget.RequestedAt != asOf.Format(time.RFC3339Nano) {
		t.Fatalf("ReplayTarget.RequestedAt = %q, want %q", output.ReplayTarget.RequestedAt, asOf.Format(time.RFC3339Nano))
	}
	if output.Reconstruction == nil || output.Reconstruction.Method != "event_replay" {
		t.Fatalf("Reconstruction = %#v, want event_replay metadata", output.Reconstruction)
	}
	if !output.Reconstruction.Partial {
		t.Fatalf("Reconstruction.Partial = %v, want true", output.Reconstruction.Partial)
	}
	if output.Boundedness == nil || !output.Boundedness.Truncated {
		t.Fatalf("Boundedness = %#v, want truncated historical metadata", output.Boundedness)
	}
	if len(output.Events) != 2 {
		t.Fatalf("len(output.Events) = %d, want 2", len(output.Events))
	}
}

func TestAttentionFeed_ReplayAnnotatesDurableOperatorState(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	appended := feed.Append(AttentionEvent{
		Session:       "proj",
		Pane:          2,
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Source:        "test",
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		ReasonCode:    "alert:quota",
		Summary:       "quota at 92%",
		DedupKey:      "alert|proj|quota",
	})

	itemKey, err := store.ResolveAttentionItemKey(appended.Cursor)
	if err != nil {
		t.Fatalf("ResolveAttentionItemKey() error: %v", err)
	}
	if itemKey != "dedup:alert|proj|quota" {
		t.Fatalf("item key = %q, want %q", itemKey, "dedup:alert|proj|quota")
	}

	acknowledgedAt := time.Now().UTC().Add(-15 * time.Minute).Round(0)
	snoozedUntil := time.Now().UTC().Add(45 * time.Minute).Round(0)
	overrideExpiresAt := time.Now().UTC().Add(2 * time.Hour).Round(0)
	if err := store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey:           itemKey,
		DedupKey:          appended.DedupKey,
		State:             state.AttentionStateSnoozed,
		AcknowledgedAt:    &acknowledgedAt,
		AcknowledgedBy:    "operator",
		SnoozedUntil:      &snoozedUntil,
		Pinned:            true,
		Muted:             true,
		OverridePriority:  "urgent",
		OverrideReason:    "manual-escalation",
		OverrideExpiresAt: &overrideExpiresAt,
		ResurfacingPolicy: "manual_review",
	}); err != nil {
		t.Fatalf("UpsertAttentionItemState() error: %v", err)
	}

	replayed, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay() error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d events, want 1", len(replayed))
	}

	event := replayed[0]
	if got := attentionStringDetail(event.Details, attentionDetailItemKey); got != itemKey {
		t.Fatalf("attention_item_key = %q, want %q", got, itemKey)
	}
	if got := attentionStringDetail(event.Details, attentionDetailState); got != string(state.AttentionStateSnoozed) {
		t.Fatalf("attention_state = %q, want %q", got, state.AttentionStateSnoozed)
	}
	if got := attentionStringDetail(event.Details, attentionDetailAcknowledgedAt); got != acknowledgedAt.Format(time.RFC3339Nano) {
		t.Fatalf("attention_acknowledged_at = %q, want %q", got, acknowledgedAt.Format(time.RFC3339Nano))
	}
	if got := attentionStringDetail(event.Details, attentionDetailAcknowledgedBy); got != "operator" {
		t.Fatalf("attention_acknowledged_by = %q, want operator", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailSnoozedUntil); got != snoozedUntil.Format(time.RFC3339Nano) {
		t.Fatalf("attention_snoozed_until = %q, want %q", got, snoozedUntil.Format(time.RFC3339Nano))
	}
	if got := event.Details[attentionDetailPinned]; got != true {
		t.Fatalf("attention_pinned = %#v, want true", got)
	}
	if got := event.Details[attentionDetailMuted]; got != true {
		t.Fatalf("attention_muted = %#v, want true", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailOverridePriority); got != "urgent" {
		t.Fatalf("attention_override_priority = %q, want urgent", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailOverrideReason); got != "manual-escalation" {
		t.Fatalf("attention_override_reason = %q, want manual-escalation", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailOverrideExpiresAt); got != overrideExpiresAt.Format(time.RFC3339Nano) {
		t.Fatalf("attention_override_expires_at = %q, want %q", got, overrideExpiresAt.Format(time.RFC3339Nano))
	}
	if got := attentionStringDetail(event.Details, attentionDetailResurfacingPolicy); got != "manual_review" {
		t.Fatalf("attention_resurfacing_policy = %q, want manual_review", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailFingerprint); got == "" {
		t.Fatal("attention_fingerprint should be populated")
	}
	if got := attentionStringDetail(event.Details, attentionDetailExplanationCode); got != attentionExplainPinned {
		t.Fatalf("attention_explanation_code = %q, want %q", got, attentionExplainPinned)
	}
}

func TestAttentionFeed_ReplayResurfacesAcknowledgedItemOnFingerprintChange(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	appended := feed.Append(AttentionEvent{
		Session:       "proj",
		Pane:          1,
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Source:        "test",
		Actionability: ActionabilityInteresting,
		Severity:      SeverityWarning,
		ReasonCode:    "alert:quota",
		Summary:       "quota at 95%",
		DedupKey:      "alert|proj|quota",
	})

	itemKey, err := store.ResolveAttentionItemKey(appended.Cursor)
	if err != nil {
		t.Fatalf("ResolveAttentionItemKey() error: %v", err)
	}

	if err := store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey:           itemKey,
		DedupKey:          appended.DedupKey,
		State:             state.AttentionStateAcknowledged,
		Fingerprint:       "fp-old-occurrence",
		AcknowledgedBy:    "operator",
		ResurfacingPolicy: "on_change",
	}); err != nil {
		t.Fatalf("UpsertAttentionItemState() error: %v", err)
	}

	replayed, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay() error: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d events, want 1", len(replayed))
	}

	event := replayed[0]
	if got := attentionStringDetail(event.Details, attentionDetailState); got != string(state.AttentionStateNew) {
		t.Fatalf("attention_state = %q, want %q", got, state.AttentionStateNew)
	}
	if got := attentionStringDetail(event.Details, attentionDetailStoredState); got != string(state.AttentionStateAcknowledged) {
		t.Fatalf("attention_stored_state = %q, want %q", got, state.AttentionStateAcknowledged)
	}
	if got := attentionStringDetail(event.Details, attentionDetailPreviousState); got != string(state.AttentionStateAcknowledged) {
		t.Fatalf("attention_previous_state = %q, want %q", got, state.AttentionStateAcknowledged)
	}
	if got := event.Details[attentionDetailResurfaced]; got != true {
		t.Fatalf("resurfaced = %#v, want true", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailResurfaceReason); got != attentionResurfaceReasonFingerprintChange {
		t.Fatalf("resurface_reason = %q, want %q", got, attentionResurfaceReasonFingerprintChange)
	}
	if got := attentionStringDetail(event.Details, attentionDetailStoredFingerprint); got != "fp-old-occurrence" {
		t.Fatalf("attention_stored_fingerprint = %q, want fp-old-occurrence", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailPreviousFingerprint); got != "fp-old-occurrence" {
		t.Fatalf("attention_previous_fingerprint = %q, want fp-old-occurrence", got)
	}
	if got := attentionStringDetail(event.Details, attentionDetailExplanationCode); got != attentionExplainResurfaced {
		t.Fatalf("attention_explanation_code = %q, want %q", got, attentionExplainResurfaced)
	}
	if got := attentionStringDetail(event.Details, attentionDetailHiddenReason); got != "" {
		t.Fatalf("attention_hidden_reason = %q, want empty", got)
	}
}

func TestBuildAttentionDigest_RespectsOperatorStateVisibility(t *testing.T) {
	t.Parallel()

	base := digestTestEvent(1, EventCategoryAlert, EventTypeAlertWarning, ActionabilityInteresting, SeverityWarning, "operator-managed alert")

	acknowledged := annotateAttentionOperatorState(cloneAttentionEvent(base), "dedup:ack", &state.AttentionItemState{
		ItemKey:     "dedup:ack",
		State:       state.AttentionStateAcknowledged,
		Fingerprint: attentionEventFingerprint(base),
	})
	acknowledged.Cursor = 1

	muted := cloneAttentionEvent(base)
	muted.Cursor = 2
	muted.Summary = "muted alert"
	muted = annotateAttentionOperatorState(muted, "dedup:muted", &state.AttentionItemState{
		ItemKey:     "dedup:muted",
		State:       state.AttentionStateNew,
		Fingerprint: attentionEventFingerprint(muted),
		Muted:       true,
	})
	muted.Cursor = 2

	pinned := cloneAttentionEvent(base)
	pinned.Cursor = 3
	pinned.Severity = SeverityDebug
	pinned.Actionability = ActionabilityBackground
	pinned.Summary = "pinned deployment item"
	pinned = annotateAttentionOperatorState(pinned, "dedup:pinned", &state.AttentionItemState{
		ItemKey:     "dedup:pinned",
		State:       state.AttentionStateSnoozed,
		Fingerprint: attentionEventFingerprint(pinned),
		Pinned:      true,
	})
	pinned.Cursor = 3

	digest := BuildAttentionDigest([]AttentionEvent{acknowledged, muted, pinned}, 0, 3, AttentionDigestOptions{
		MinSeverity:      SeverityWarning,
		MinActionability: ActionabilityInteresting,
	})

	if len(digest.Buckets.ActionRequired) != 0 {
		t.Fatalf("action_required bucket = %d, want 0", len(digest.Buckets.ActionRequired))
	}
	if len(digest.Buckets.Interesting) != 1 {
		t.Fatalf("interesting bucket = %d, want 1", len(digest.Buckets.Interesting))
	}
	if got := digest.Buckets.Interesting[0].Event.Summary; got != "pinned deployment item" {
		t.Fatalf("surfaced summary = %q, want pinned deployment item", got)
	}
	if got := digest.Suppressed.ByReason["attention_state_acknowledged"]; got != 1 {
		t.Fatalf("suppressed acknowledged = %d, want 1", got)
	}
	if got := digest.Suppressed.ByReason["attention_state_muted"]; got != 1 {
		t.Fatalf("suppressed muted = %d, want 1", got)
	}
}

func TestAttentionFeed_AppendDeduplicated_AnnotatesCooldownResurfacing(t *testing.T) {
	t.Parallel()

	feed := newTestAttentionFeed(t)
	window := 2 * time.Minute
	baseTS := time.Date(2026, 3, 22, 4, 0, 0, 0, time.UTC)

	baseEvent := AttentionEvent{
		Session:       "proj",
		Pane:          2,
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Source:        "test",
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		ReasonCode:    "alert:quota",
		Summary:       "quota at 92%",
		DedupKey:      "alert|proj|quota",
	}

	first := baseEvent
	first.Ts = baseTS.Format(time.RFC3339Nano)
	appended, ok := feed.AppendDeduplicated(first, window)
	if !ok {
		t.Fatal("expected first event to publish")
	}
	if attentionStringDetail(appended.Details, attentionDetailResurfaceReason) != "" {
		t.Fatalf("first event should not have resurface reason, got %+v", appended.Details)
	}

	duplicate1 := baseEvent
	duplicate1.Ts = baseTS.Add(30 * time.Second).Format(time.RFC3339Nano)
	if _, ok := feed.AppendDeduplicated(duplicate1, window); ok {
		t.Fatal("expected duplicate inside cooldown to be suppressed")
	}

	duplicate2 := baseEvent
	duplicate2.Ts = baseTS.Add(90 * time.Second).Format(time.RFC3339Nano)
	if _, ok := feed.AppendDeduplicated(duplicate2, window); ok {
		t.Fatal("expected second duplicate inside cooldown to be suppressed")
	}

	resurfaced := baseEvent
	resurfaced.Ts = baseTS.Add(window + 15*time.Second).Format(time.RFC3339Nano)
	resurfaced.Summary = "quota at 95%"
	appended, ok = feed.AppendDeduplicated(resurfaced, window)
	if !ok {
		t.Fatal("expected event after cooldown to resurface")
	}

	if appended.Details[attentionDetailResurfaced] != true {
		t.Fatalf("resurfaced detail = %#v, want true", appended.Details[attentionDetailResurfaced])
	}
	if reason := attentionStringDetail(appended.Details, attentionDetailResurfaceReason); reason != attentionResurfaceReasonCooldownExpired {
		t.Fatalf("resurface reason = %q, want %q", reason, attentionResurfaceReasonCooldownExpired)
	}
	if count := attentionFloatDetail(appended.Details, attentionDetailCooldownSuppressedCount); count != 2 {
		t.Fatalf("cooldown_suppressed_count = %v, want 2", count)
	}
	if windowMS := attentionFloatDetail(appended.Details, attentionDetailCooldownWindowMS); windowMS != float64(window.Milliseconds()) {
		t.Fatalf("cooldown_window_ms = %v, want %d", windowMS, window.Milliseconds())
	}
	if got := attentionStringDetail(appended.Details, attentionDetailCooldownSuppressedSince); got != duplicate1.Ts {
		t.Fatalf("cooldown_suppressed_since = %q, want %q", got, duplicate1.Ts)
	}
	if got := attentionStringDetail(appended.Details, attentionDetailCooldownLastSuppressed); got != duplicate2.Ts {
		t.Fatalf("cooldown_last_suppressed_at = %q, want %q", got, duplicate2.Ts)
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 stored events after cooldown resurfacing, got %d", len(events))
	}
	if got := attentionStringDetail(events[1].Details, attentionDetailResurfaceReason); got != attentionResurfaceReasonCooldownExpired {
		t.Fatalf("replayed resurface reason = %q, want %q", got, attentionResurfaceReasonCooldownExpired)
	}
}

func TestAttentionFeed_StoreCursorExpiration(t *testing.T) {
	t.Parallel()

	store := newTestAttentionStore(t)

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Minute, // Short retention for test
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	// Add events
	for i := int64(1); i <= 100; i++ {
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      EventCategoryAgent,
			Type:          EventTypeAgentStateChange,
			Source:        "test",
			Actionability: ActionabilityInteresting,
			Severity:      SeverityInfo,
			Summary:       "test event",
		})
	}

	// Replay from valid cursor should work
	events, _, err := feed.Replay(0, 100)
	if err != nil {
		t.Fatalf("Replay(0) error: %v", err)
	}
	if len(events) != 100 {
		t.Fatalf("expected 100 events, got %d", len(events))
	}

	// Replay from cursor=-1 should return empty with current cursor
	events, latestCursor, err := feed.Replay(-1, 100)
	if err != nil {
		t.Fatalf("Replay(-1) error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("Replay(-1) should return 0 events, got %d", len(events))
	}
	if latestCursor < 100 {
		t.Fatalf("latest cursor should be >= 100, got %d", latestCursor)
	}
}

// A failed one-shot publisher must not poison later monitor/source writes or
// allocate cursors that conflict with rows committed by another process.
func TestAttentionFeed_StoreWriteFailureRetriesWithoutPoisoningDurableCursors(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: 5 * time.Millisecond,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	delivered := make(chan AttentionEvent, 10)
	unsubscribe := feed.Subscribe(func(event AttentionEvent) { delivered <- event })
	t.Cleanup(unsubscribe)

	at := time.Now().UTC().Add(-time.Minute)
	first := attentionRecoveryTestEvent("first queued event", at)
	first.DedupKey = "original-occurrence"
	first.Details = map[string]any{"nested": map[string]any{"value": "original"}}
	first.NextActions = []NextAction{{Action: "robot-status", Args: "--robot-status", Reason: "original reason"}}
	second := attentionRecoveryTestEvent("second queued event", at.Add(time.Millisecond))
	if got := feed.Append(first); got.Cursor != 0 {
		t.Fatalf("failed append advertised cursor %d", got.Cursor)
	}
	if got := feed.Append(second); got.Cursor != 0 {
		t.Fatalf("queued append advertised cursor %d", got.Cursor)
	}
	first.Summary = "mutated summary"
	first.Details["nested"].(map[string]any)["value"] = "mutated value"
	first.NextActions[0].Reason = "mutated reason"
	if stats := feed.Stats(); stats.PendingWrites != 2 || stats.NewestCursor != 0 ||
		stats.Count != 0 || !stats.PersistenceDegraded || stats.LastPersistenceError == "" ||
		feed.CurrentCursor() != 0 || feed.ephemeralFromCursor.Load() != 0 {
		t.Fatalf("outage fabricated progress or hid pending writes: %+v", stats)
	}
	select {
	case event := <-delivered:
		t.Fatalf("uncommitted event reached a subscriber: %+v", event)
	default:
	}

	idle := AttentionEvent{Session: "proj", Category: EventCategoryAgent, Type: EventTypeAgentIdle,
		Source: "session_monitor", Summary: "strict idle edge", Actionability: ActionabilityInteresting, Severity: SeverityInfo}
	if _, err := feed.AppendDurable(idle); !errors.Is(err, ErrAttentionPersistencePending) {
		t.Fatalf("strict idle append overtook pending events: %v", err)
	}
	observation := &state.AttentionObservation{
		Scope: "retry-observation", Revision: "one", ObservedAt: time.Now().UTC(), Payload: []byte(`{"revision":"one"}`),
	}
	diffCalls := 0
	diff := func([]byte) ([]state.StoredAttentionEvent, error) {
		diffCalls++
		return []state.StoredAttentionEvent{attentionEventToStored(AttentionEvent{
			Category: EventCategoryBead, Type: EventTypeBeadUpdated, Source: "observation",
			Summary: "observed tracker change", Actionability: ActionabilityInteresting, Severity: SeverityInfo,
		}, time.Hour)}, nil
	}
	if _, err := feed.PublishObservation(t.Context(), observation, diff); !errors.Is(err, ErrAttentionPersistencePending) || diffCalls != 0 {
		t.Fatalf("source baseline advanced ahead of pending events: calls=%d err=%v", diffCalls, err)
	}
	if matched, err := feed.refreshObservation(t.Context(), observation); matched || !errors.Is(err, ErrAttentionPersistencePending) {
		t.Fatalf("unchanged source refresh overtook pending events: matched=%t err=%v", matched, err)
	}
	if stats := feed.Stats(); stats.PendingWrites != 2 {
		t.Fatalf("strict rejection also enqueued its event: %+v", stats)
	}

	external := attentionEventToStored(AttentionEvent{Source: "external", Summary: "external writer"}, time.Hour)
	externalCursor, err := outside.AppendAttentionEvent(&external)
	if err != nil {
		t.Fatal(err)
	}
	events, head, err := feed.ReplayForStream(0, 10)
	if err != nil || len(events) != 1 || events[0].Cursor != externalCursor || head != externalCursor {
		t.Fatalf("outage broke durable stream replay: events=%+v head=%d err=%v", events, head, err)
	}

	allowAttentionRecoveryWrites(t, store)
	waitForAttentionRecovery(t, feed, func() bool { return feed.Stats().PendingWrites == 0 })
	rows, err := outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("outside reader lost queued events: rows=%+v err=%v", rows, err)
	}
	for i, want := range []string{"external writer", "first queued event", "second queued event"} {
		if rows[i].Summary != want || (i > 0 && rows[i].Cursor <= rows[i-1].Cursor) {
			t.Fatalf("recovery changed FIFO or aliased an external cursor: %+v", rows)
		}
	}
	var details map[string]any
	var actions []NextAction
	if err := json.Unmarshal([]byte(rows[1].Details), &details); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(rows[1].NextActions), &actions); err != nil {
		t.Fatal(err)
	}
	nested, ok := details["nested"].(map[string]any)
	if !ok || nested["value"] != "original" || len(actions) != 1 || actions[0].Reason != "original reason" ||
		!rows[1].Ts.Equal(at) || rows[1].DedupKey != "original-occurrence" {
		t.Fatalf("retry did not preserve the original event snapshot: %+v", rows[1])
	}
	for _, want := range []string{"first queued event", "second queued event"} {
		select {
		case event := <-delivered:
			if event.Summary != want || event.Cursor <= externalCursor {
				t.Fatalf("committed subscriber delivery changed order: %+v, want %q", event, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("committed event %q never reached subscribers", want)
		}
	}

	reader := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(outside))
	t.Cleanup(reader.Stop)
	since := externalCursor
	for _, row := range rows[1:] {
		events, head, err = reader.ReplayForStream(since, 1)
		if err != nil || len(events) != 1 || events[0].Cursor != row.Cursor || head != rows[2].Cursor {
			t.Fatalf("fresh stream reader skipped a recovered row: events=%+v head=%d err=%v", events, head, err)
		}
		since = events[0].Cursor
	}
	persistedIdle, err := feed.AppendDurable(idle)
	if err != nil || persistedIdle.Cursor <= since {
		t.Fatalf("strict idle producer remained poisoned after recovery: %+v err=%v", persistedIdle, err)
	}
	published, err := feed.PublishObservation(t.Context(), observation, diff)
	if err != nil || len(published) != 1 || published[0].Cursor <= persistedIdle.Cursor || diffCalls != 1 {
		t.Fatalf("source observation remained poisoned after recovery: events=%+v calls=%d err=%v", published, diffCalls, err)
	}
	if repeated, err := feed.PublishObservation(t.Context(), observation, diff); err != nil || len(repeated) != 0 || diffCalls != 1 {
		t.Fatalf("recovered source baseline was not committed atomically: events=%+v calls=%d err=%v", repeated, diffCalls, err)
	}
	if stats := feed.Stats(); stats.PendingWrites != 0 || stats.PendingWriteBytes != 0 || stats.PersistenceDegraded {
		t.Fatalf("successful recovery left pending/degraded state: %+v", stats)
	}
}

func TestAttentionFeed_DurableRetryRunsWithoutHeartbeatOrSubscribers(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour, HeartbeatInterval: 0, RetryInterval: 5 * time.Millisecond,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	feed.Append(attentionRecoveryTestEvent("one-shot event", time.Now().UTC()))
	if feed.SubscriberCount() != 0 {
		t.Fatal("fixture unexpectedly has a subscriber")
	}
	allowAttentionRecoveryWrites(t, store)
	// Only the independent SQL reader is polled: no append, replay, stats or
	// subscriber operation can accidentally drive recovery on the producer.
	waitForAttentionRecovery(t, feed, func() bool {
		rows, err := outside.GetAttentionEventsSince(0, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows) == 1
	})
	rows, err := outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 1 || rows[0].Summary != "one-shot event" {
		t.Fatalf("autonomous retry did not persist the one-shot event: %+v err=%v", rows, err)
	}
}

func TestAttentionFeed_DurableRetryDrainsMoreThanOneBatchWithoutAnotherInterval(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	blocked := &armedAttentionRetryStore{
		Store: store, started: make(chan struct{}), release: make(chan struct{}),
	}
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 200, RetentionPeriod: time.Hour, RetryInterval: 5 * time.Second,
	}, WithAttentionStore(blocked))
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocked.release) }) }
	t.Cleanup(func() {
		release()
		feed.Stop()
	})
	// One more than the bounded runtime batch is sufficient to catch a worker
	// that unnecessarily sleeps for another retry interval after making progress.
	const count = 129
	for i := 0; i < count; i++ {
		if event := feed.Append(attentionRecoveryTestEvent(fmt.Sprintf("queued-%03d", i), time.Now().UTC())); event.Cursor != 0 {
			t.Fatalf("outage advertised event %d as committed: %+v", i, event)
		}
	}
	if stats := feed.Stats(); stats.PendingWrites != count {
		t.Fatalf("fixture did not retain all events: %+v", stats)
	}
	// Arm only after admission so an early timer cannot block the test's
	// enqueue loop. Subsequent timing begins at a known in-flight store call.
	blocked.blockNext.Store(true)
	select {
	case <-blocked.started:
	case <-time.After(8 * time.Second):
		t.Fatal("retry worker did not reach the recovery barrier")
	}
	allowAttentionRecoveryWrites(t, store)
	release()
	// The helper allows three seconds; the next retry interval is five.
	// Poll only the independent reader, so no producer operation drives progress.
	waitForAttentionRecovery(t, feed, func() bool {
		rows, err := outside.GetAttentionEventsSince(0, count+1)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows) == count
	})
	rows, err := outside.GetAttentionEventsSince(0, count+1)
	if err != nil || len(rows) != count {
		t.Fatalf("recovered batch count=%d err=%v, want %d", len(rows), err, count)
	}
	for i, row := range rows {
		if row.Summary != fmt.Sprintf("queued-%03d", i) {
			t.Fatalf("recovery changed FIFO at %d: %+v", i, row)
		}
	}
}

func TestAttentionFeed_DurableRetryKeepsTransactionalCooldown(t *testing.T) {
	t.Parallel()
	for _, externalDuplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("external_duplicate=%t", externalDuplicate), func(t *testing.T) {
			store, outside := openAttentionRecoveryStores(t)
			feed := NewAttentionFeed(AttentionFeedConfig{
				JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: 5 * time.Millisecond,
			}, WithAttentionStore(store))
			t.Cleanup(feed.Stop)
			at := time.Now().UTC().Add(-3 * time.Minute)
			window := 2 * time.Minute
			event := attentionRecoveryTestEvent("original cooldown occurrence", at)
			event.DedupKey = "cooldown-during-outage"
			if got, appended := feed.AppendDeduplicated(event, window); appended || got.Cursor != 0 {
				t.Fatalf("failed cooldown write claimed a durable append: %+v appended=%t", got, appended)
			}
			if stats := feed.Stats(); stats.PendingWrites != 1 {
				t.Fatalf("failed cooldown write was not retained: %+v", stats)
			}
			if externalDuplicate {
				other := event
				other.Source = "external"
				stored := attentionEventToStored(other, time.Hour)
				if _, appended, err := outside.AppendAttentionEventDeduplicated(&stored, window); err != nil || !appended {
					t.Fatalf("external publisher could not claim cooldown: appended=%t err=%v", appended, err)
				}
			}
			allowAttentionRecoveryWrites(t, store)
			waitForAttentionRecovery(t, feed, func() bool { return feed.Stats().PendingWrites == 0 })
			rows, err := outside.GetAttentionEventsSince(0, 10)
			if err != nil || len(rows) != 1 || rows[0].DedupKey != event.DedupKey {
				t.Fatalf("retry bypassed transactional deduplication: rows=%+v err=%v", rows, err)
			}
			if externalDuplicate && rows[0].Source != "external" {
				t.Fatalf("retry replaced the external cooldown winner: %+v", rows)
			}
			event.Ts = at.Add(30 * time.Second).Format(time.RFC3339Nano)
			if got, appended := feed.AppendDeduplicated(event, window); appended || got.Cursor != 0 {
				t.Fatalf("retry consumed no cooldown: %+v appended=%t", got, appended)
			}
			event.Ts = at.Add(window + 15*time.Second).Format(time.RFC3339Nano)
			if got, appended := feed.AppendDeduplicated(event, window); !appended || got.Cursor <= rows[0].Cursor {
				t.Fatalf("recovery suppressed a new cooldown occurrence: %+v appended=%t", got, appended)
			}
			rows, err = outside.GetAttentionEventsSince(0, 10)
			if err != nil || len(rows) != 2 {
				t.Fatalf("cooldown recovery journal=%+v err=%v", rows, err)
			}
		})
	}
}

func TestAttentionFeed_DurableQueueLimitsRejectWithoutEvictingAcceptedEvents(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"count", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			store, outside := openAttentionRecoveryStores(t)
			config := AttentionFeedConfig{
				JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: time.Hour,
				PendingWriteLimit: 1, PendingWriteByteLimit: 16 << 20,
			}
			rejected := attentionRecoveryTestEvent("rejected event", time.Now().UTC())
			if limit == "bytes" {
				config.PendingWriteLimit = 10
				config.PendingWriteByteLimit = 2048
				rejected.Details = map[string]any{"oversized": strings.Repeat("x", 4096)}
			}
			feed := NewAttentionFeed(config, WithAttentionStore(store))
			t.Cleanup(feed.Stop)
			if got := feed.Append(attentionRecoveryTestEvent("accepted event", time.Now().UTC())); got.Cursor != 0 {
				t.Fatalf("outage advertised an accepted event cursor: %+v", got)
			}
			before := feed.Stats()
			if before.PendingWrites != 1 || before.PendingWriteBytes <= 0 {
				t.Fatalf("first event was not queued: %+v", before)
			}
			if got := feed.Append(rejected); got.Cursor != 0 {
				t.Fatalf("queue rejection advertised a cursor: %+v", got)
			}
			after := feed.Stats()
			if after.PendingWrites != before.PendingWrites || after.PendingWriteBytes != before.PendingWriteBytes ||
				after.PendingWriteBytes > config.PendingWriteByteLimit || after.RejectedWrites <= before.RejectedWrites ||
				!after.PersistenceDegraded || after.LastPersistenceError == "" || after.NewestCursor != 0 {
				t.Fatalf("saturated queue evicted history or hid rejection: before=%+v after=%+v", before, after)
			}
			allowAttentionRecoveryWrites(t, store)
			feed.Stop()
			rows, err := outside.GetAttentionEventsSince(0, 10)
			if err != nil || len(rows) != 1 || rows[0].Summary != "accepted event" {
				t.Fatalf("saturation displaced accepted history: rows=%+v err=%v", rows, err)
			}
		})
	}
}

func TestAttentionFeed_PublishBusEventReportsPendingAdmissionAndRejection(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: time.Hour,
		PendingWriteLimit: 2,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	feed.Append(attentionRecoveryTestEvent("queue blocker", time.Now().UTC()))
	accepted := ntmevents.NewWebhookEvent(ntmevents.WebhookAgentCrashed, "accepted-session", "%3", "claude", "accepted crash", nil)
	if event, ok := feed.PublishBusEvent(accepted); !ok || event.Cursor != 0 {
		t.Fatalf("pending bus event did not report admission without a cursor: event=%+v ok=%t", event, ok)
	}
	before := feed.Stats()
	if before.PendingWrites != 2 {
		t.Fatalf("accepted bus event was not retained behind the failed write: %+v", before)
	}
	rejected := ntmevents.NewWebhookEvent(ntmevents.WebhookAgentCrashed, "rejected-session", "%4", "claude", "rejected crash", nil)
	if event, ok := feed.PublishBusEvent(rejected); ok || event.Cursor != 0 {
		t.Fatalf("saturated bus event falsely reported success: event=%+v ok=%t", event, ok)
	}
	if stats := feed.Stats(); stats.PendingWrites != 2 || stats.RejectedWrites <= before.RejectedWrites {
		t.Fatalf("bus rejection was not observable or displaced an accepted event: %+v", stats)
	}
	allowAttentionRecoveryWrites(t, store)
	feed.Stop()
	rows, err := outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 2 || rows[0].Summary != "queue blocker" ||
		rows[1].SessionName != "accepted-session" || rows[1].EventType != string(EventTypeAgentError) {
		t.Fatalf("bus admission did not match durable history: rows=%+v err=%v", rows, err)
	}
	if event, ok := feed.PublishBusEvent(accepted); ok || event.Cursor != 0 {
		t.Fatalf("stopped bus publisher falsely reported success: event=%+v ok=%t", event, ok)
	}
}

func TestAttentionFeed_StopFlushesPendingAndRejectsNewWrites(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: time.Hour, ShutdownRetryTimeout: time.Second,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	feed.Append(attentionRecoveryTestEvent("last session event", time.Now().UTC()))
	if stats := feed.Stats(); stats.PendingWrites != 1 {
		t.Fatalf("fixture has no final pending event: %+v", stats)
	}
	allowAttentionRecoveryWrites(t, store)
	feed.Stop()
	rows, err := outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 1 || rows[0].Summary != "last session event" {
		t.Fatalf("shutdown lost the final queued event: rows=%+v err=%v", rows, err)
	}
	cursor := rows[0].Cursor
	if got := feed.Append(attentionRecoveryTestEvent("after stop", time.Now().UTC())); got.Cursor != 0 {
		t.Fatalf("stopped feed accepted an append: %+v", got)
	}
	if _, err := feed.AppendDurable(AttentionEvent{Summary: "strict after stop"}); !errors.Is(err, ErrAttentionFeedStopped) {
		t.Fatalf("stopped feed accepted strict append: %v", err)
	}
	if got, appended := feed.AppendDeduplicated(AttentionEvent{Summary: "cooldown after stop", DedupKey: "stopped"}, time.Minute); appended || got.Cursor != 0 {
		t.Fatalf("stopped feed accepted cooldown append: %+v appended=%t", got, appended)
	}
	called := false
	if _, err := feed.PublishObservation(t.Context(), &state.AttentionObservation{
		Scope: "after-stop", Revision: "one", ObservedAt: time.Now().UTC(), Payload: []byte(`{"revision":"one"}`),
	}, func([]byte) ([]state.StoredAttentionEvent, error) {
		called = true
		return nil, nil
	}); !errors.Is(err, ErrAttentionFeedStopped) || called {
		t.Fatalf("stopped feed accepted a source baseline: called=%t err=%v", called, err)
	}
	if matched, err := feed.refreshObservation(t.Context(), &state.AttentionObservation{
		Scope: "after-stop", Revision: "one", ObservedAt: time.Now().UTC(),
	}); matched || !errors.Is(err, ErrAttentionFeedStopped) {
		t.Fatalf("stopped feed accepted a source refresh: matched=%t err=%v", matched, err)
	}
	rows, err = outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 1 || rows[0].Cursor != cursor {
		t.Fatalf("append after stop changed durable history: rows=%+v err=%v", rows, err)
	}
}

func TestAttentionFeed_StopJoinsInFlightRetry(t *testing.T) {
	t.Parallel()
	store, outside := openAttentionRecoveryStores(t)
	blocked := &blockingAttentionRetryStore{
		Store: store, started: make(chan struct{}), release: make(chan struct{}),
	}
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize: 100, RetentionPeriod: time.Hour, RetryInterval: 5 * time.Millisecond,
	}, WithAttentionStore(blocked))
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocked.release) }) }
	t.Cleanup(func() {
		release()
		feed.Stop()
	})
	feed.Append(attentionRecoveryTestEvent("in-flight retry", time.Now().UTC()))
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("retry worker did not enter the store")
	}
	allowAttentionRecoveryWrites(t, store)
	stopped := make(chan struct{})
	go func() {
		feed.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while its retry still owned the store")
	case <-time.After(25 * time.Millisecond):
	}
	release()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop failed to join the released retry writer")
	}
	if blocked.inFlight.Load() != 0 {
		t.Fatal("retry writer outlived Stop")
	}
	rows, err := outside.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 1 || rows[0].Summary != "in-flight retry" {
		t.Fatalf("joined retry did not persist exactly once: rows=%+v err=%v", rows, err)
	}
}

func TestAttentionFeed_ReplayForStreamReadsExternalRowsDespiteAllocatorAdvance(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	writer, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Migrate(); err != nil {
		t.Fatal(err)
	}
	reader, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(reader))
	t.Cleanup(feed.Stop)
	appendExternal := func(summary string, at time.Time) int64 {
		t.Helper()
		stored := attentionEventToStored(AttentionEvent{
			Ts: at.UTC().Format(time.RFC3339Nano), Category: EventCategoryBead,
			Type: EventTypeBeadUpdated, Source: "external", Summary: summary,
			Actionability: ActionabilityInteresting, Severity: SeverityInfo,
		}, time.Hour)
		cursor, err := writer.AppendAttentionEvent(&stored)
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}

	first := appendExternal("external before local", time.Now())
	if stats := feed.Stats(); stats.NewestCursor != first || feed.CurrentCursor() != first {
		t.Fatalf("Stats did not observe the external cursor: %+v", stats)
	}
	local := feed.Append(AttentionEvent{Summary: "local event"})
	last := appendExternal("external after local", time.Now())
	if stats := feed.Stats(); stats.NewestCursor != last || feed.CurrentCursor() != last {
		t.Fatalf("Stats did not advance to the external head: %+v", stats)
	}
	// The local journal only knows the local append. Strict replay must read
	// both external rows even though Stats and that append advanced the allocator.
	if events, _, err := feed.journal.Replay(0, 10); err != nil || len(events) != 1 || events[0].Cursor != local.Cursor {
		t.Fatalf("fixture unexpectedly caught up the local journal: %+v err=%v", events, err)
	}
	var since int64
	for _, want := range []int64{first, local.Cursor, last} {
		events, head, err := feed.ReplayForStream(since, 1)
		if err != nil || len(events) != 1 || events[0].Cursor != want || head != last {
			t.Fatalf("strict page after %d = %+v head=%d err=%v; want cursor=%d head=%d", since, events, head, err, want, last)
		}
		since = events[0].Cursor
	}

	// GC can lower MAX(cursor). SQLite's sequence must preserve the durable
	// high-water mark rather than depending on this feed's allocator lifetime.
	expired := appendExternal("expired external tail", time.Now().Add(-2*time.Hour))
	if stats := feed.Stats(); stats.NewestCursor != expired {
		t.Fatalf("expired row did not establish the allocator fixture: %+v", stats)
	}
	if deleted, err := writer.GCExpiredEvents(); err != nil || deleted != 1 {
		t.Fatalf("external GC deleted=%d err=%v", deleted, err)
	}
	for _, cursor := range []int64{-1, last} {
		events, head, err := feed.ReplayForStream(cursor, 10)
		if err != nil || len(events) != 0 || head != expired {
			t.Fatalf("strict boundary after %d = %+v head=%d err=%v; want durable head %d", cursor, events, head, err, expired)
		}
	}
	if feed.CurrentCursor() != expired {
		t.Fatal("strict replay changed the feed allocator")
	}
	if _, err := writer.DB().Exec("UPDATE attention_events SET expires_at = ?", time.Now().Add(-time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	if deleted, err := writer.GCExpiredEvents(); err != nil || deleted != 3 {
		t.Fatalf("full external GC deleted=%d err=%v", deleted, err)
	}
	events, head, err := feed.ReplayForStream(first, 10)
	var cursorErr *CursorExpiredError
	if !errors.As(err, &cursorErr) || cursorErr.EarliestCursor != expired || len(events) != 0 || head != 0 {
		t.Fatalf("full GC silently consumed the unread suffix: %+v head=%d err=%v", events, head, err)
	}
	events, head, err = feed.ReplayForStream(-1, 10)
	if err != nil || len(events) != 0 || head != expired {
		t.Fatalf("empty durable journal reset start-now: %+v head=%d err=%v", events, head, err)
	}
	next := appendExternal("after full GC", time.Now())
	events, head, err = feed.ReplayForStream(expired, 10)
	if err != nil || next <= expired || len(events) != 1 || events[0].Cursor != next || head != next {
		t.Fatalf("post-GC stream continuation=%+v head=%d err=%v", events, head, err)
	}
}

func TestAttentionFeed_ReplayDoesNotFallBackOnReadFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"query", "stream"} {
		for _, atomicPage := range []bool{true, false} {
			for _, failure := range []string{"window", "rows"} {
				t.Run(fmt.Sprintf("%s/atomic=%t/%s", mode, atomicPage, failure), func(t *testing.T) {
					store := &streamReplayAttentionStore{stubAttentionStore: newStubAttentionStore()}
					store.seed("baseline")
					store.seed("external before local")
					var replayStore AttentionStore = store
					if !atomicPage {
						// Expose only the required interface, without the optional
						// atomic page capability implemented by the real SQLite store.
						replayStore = struct{ AttentionStore }{store}
					}
					feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(replayStore))
					t.Cleanup(feed.Stop)
					local := feed.Append(AttentionEvent{Summary: "local event"})
					store.seed("external after local")
					before := feed.Stats().NewestCursor
					replay := feed.Replay
					if mode == "stream" {
						replay = feed.ReplayForStream
					}
					wantErr := errors.New("injected durable read failure")
					if failure == "window" {
						store.windowErr = wantErr
					} else {
						store.rowsErr = wantErr
					}
					events, head, err := replay(1, 10)
					if !errors.Is(err, wantErr) || len(events) != 0 || head != 0 {
						t.Fatalf("failed read returned progress: events=%+v head=%d err=%v", events, head, err)
					}
					if feed.CurrentCursor() != before || store.gcCalls != 0 {
						t.Fatalf("failed read changed cursor or ran GC: cursor=%d gc=%d", feed.CurrentCursor(), store.gcCalls)
					}
					// The local journal has only cursor 3. Returning it as a successful
					// page would permanently skip the external event at cursor 2.
					store.windowErr, store.rowsErr = nil, nil
					for range 3 {
						events, head, err := replay(1, 10)
						if err != nil || len(events) != 3 || events[0].Summary != "external before local" || events[1].Cursor != local.Cursor || events[2].Summary != "external after local" || head != before {
							t.Fatalf("retry lost the durable prefix: %+v head=%d err=%v", events, head, err)
						}
					}
					wantGC := 3
					if mode == "stream" {
						wantGC = 0
					}
					if store.gcCalls != wantGC {
						t.Fatalf("GC calls=%d, want %d", store.gcCalls, wantGC)
					}
					wantPages := 0
					if atomicPage {
						wantPages = 4
					}
					if store.pageCalls != wantPages {
						t.Fatalf("atomic reader calls=%d, want %d", store.pageCalls, wantPages)
					}
				})
			}
		}
	}
}

func TestAttentionFeed_ReplaySelectsAtomicStorePage(t *testing.T) {
	t.Parallel()
	store := &atomicOnlyAttentionStore{Store: newTestAttentionStore(t)}
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	appended, err := feed.AppendDurable(AttentionEvent{Summary: "atomic page"})
	if err != nil {
		t.Fatal(err)
	}
	// Both legacy split-read methods refuse. The embedded real Store's atomic
	// method must supply rows and a start-now boundary without calling either.
	for _, replay := range []func(int64, int) ([]AttentionEvent, int64, error){feed.Replay, feed.ReplayForStream} {
		events, head, err := replay(0, 10)
		if err != nil || len(events) != 1 || events[0].Cursor != appended.Cursor || head != appended.Cursor {
			t.Fatalf("replay did not select the atomic page: %+v head=%d err=%v", events, head, err)
		}
		events, head, err = replay(-1, 10)
		if err != nil || len(events) != 0 || head != appended.Cursor {
			t.Fatalf("boundary did not select the atomic page: %+v head=%d err=%v", events, head, err)
		}
	}
}

func TestAttentionFeed_ReplayRejectsConflictingEphemeralTail(t *testing.T) {
	t.Parallel()
	store := newStubAttentionStore()
	store.seed("persisted")
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	// Seed the illegal legacy state directly. A new failed write must never
	// create this conflicting cursor space, but the guard still fails closed
	// if an old or corrupted feed instance already contains one.
	fallback := AttentionEvent{
		Cursor: 2, Ts: time.Now().UTC().Format(time.RFC3339Nano), Summary: "legacy journal-only event",
	}
	feed.journal.Append(fallback)
	feed.cursor.AdvanceTo(fallback.Cursor)
	feed.ephemeralFromCursor.Store(fallback.Cursor)
	store.seed("external event with the same cursor")
	if fallback.Cursor != 2 || feed.ephemeralFromCursor.Load() != 2 {
		t.Fatalf("journal-only fixture did not diverge: %+v", fallback)
	}
	for _, replay := range []func(int64, int) ([]AttentionEvent, int64, error){feed.Replay, feed.ReplayForStream} {
		for _, since := range []int64{-1, 0, 1, 2} {
			events, head, err := replay(since, 10)
			if !errors.Is(err, ErrAttentionDurabilityLost) || len(events) != 0 || head != 0 {
				t.Fatalf("replay merged conflicting cursor spaces after %d: %+v head=%d err=%v", since, events, head, err)
			}
		}
	}
	if events, head, err := feed.replayRecentMatching(10, EventsOptions{}); !errors.Is(err, ErrAttentionDurabilityLost) || len(events) != 0 || head != 0 {
		t.Fatalf("recent replay merged conflicting cursor spaces: %+v head=%d err=%v", events, head, err)
	}
	if matched, err := feed.refreshObservation(t.Context(), &state.AttentionObservation{
		Scope: "diverged", Revision: "one", ObservedAt: time.Now().UTC(),
	}); matched || !errors.Is(err, ErrAttentionDurabilityLost) {
		t.Fatalf("source refresh ignored conflicting cursor spaces: matched=%t err=%v", matched, err)
	}
}

func TestAttentionFeed_ReplayRecentDoesNotFallBackOnReadFailure(t *testing.T) {
	t.Parallel()
	for _, nativeRecent := range []bool{true, false} {
		for _, failure := range []string{"window", "rows"} {
			t.Run(fmt.Sprintf("native=%t/%s", nativeRecent, failure), func(t *testing.T) {
				store := &recentReadFailureAttentionStore{Store: newTestAttentionStore(t)}
				var replayStore AttentionStore = store
				if !nativeRecent {
					replayStore = struct{ AttentionStore }{store}
				}
				feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(replayStore))
				t.Cleanup(feed.Stop)
				appendExternal := func(summary string) int64 {
					t.Helper()
					event := attentionEventToStored(AttentionEvent{
						Ts: time.Now().UTC().Format(time.RFC3339Nano), Session: "proj",
						Category: EventCategoryAgent, Type: EventTypeAgentStalled,
						Source: "external", Summary: summary,
						Actionability: ActionabilityActionRequired, Severity: SeverityWarning,
					}, time.Hour)
					cursor, err := store.Store.AppendAttentionEvent(&event)
					if err != nil {
						t.Fatal(err)
					}
					return cursor
				}
				first := appendExternal("external before local")
				local := feed.Append(AttentionEvent{Session: "proj", Summary: "local event"})
				last := appendExternal("external after local")
				before := feed.Stats().NewestCursor
				wantErr := errors.New("injected recent replay failure")
				if failure == "window" {
					store.windowErr = wantErr
				} else {
					store.rowsErr = wantErr
				}
				events, head, err := feed.replayRecentMatching(10, EventsOptions{Session: "proj"})
				if !errors.Is(err, wantErr) || len(events) != 0 || head != 0 {
					t.Fatalf("failed recent replay returned progress: events=%+v head=%d err=%v", events, head, err)
				}
				if feed.CurrentCursor() != before || store.gcCalls != 0 {
					t.Fatalf("failed recent replay changed cursor or ran GC: cursor=%d gc=%d", feed.CurrentCursor(), store.gcCalls)
				}
				store.windowErr, store.rowsErr = nil, nil
				events, head, err = feed.replayRecentMatching(10, EventsOptions{Session: "proj"})
				if err != nil || len(events) != 3 || events[0].Cursor != first || events[1].Cursor != local.Cursor || events[2].Cursor != last || head != last {
					t.Fatalf("recent replay recovery lost external rows: events=%+v head=%d err=%v", events, head, err)
				}
				if store.gcCalls != 1 {
					t.Fatalf("successful recent replay GC calls=%d, want 1", store.gcCalls)
				}
			})
		}
	}
}

func TestAttentionFeed_ReplayBoundaryExcludesLaterAllocatorAdvance(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"query", "stream", "query_start_now", "stream_start_now", "recent"} {
		t.Run(mode, func(t *testing.T) {
			store := &boundaryAdvanceAttentionStore{Store: newTestAttentionStore(t)}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			t.Cleanup(feed.Stop)
			baseline, err := feed.AppendDurable(AttentionEvent{Summary: "baseline"})
			if err != nil {
				t.Fatal(err)
			}
			var later int64
			store.afterRead = func() {
				event := attentionEventToStored(AttentionEvent{
					Ts: time.Now().UTC().Format(time.RFC3339Nano), Summary: "committed after snapshot",
				}, time.Hour)
				var err error
				later, err = store.Store.AppendAttentionEvent(&event)
				if err != nil {
					t.Fatal(err)
				}
				// This is the metadata-reading part of Stats. Model its durable
				// head advancing after the event page's SQLite snapshot, before
				// the replay method chooses the continuation it will return.
				if _, err := feed.storeBackedStats(); err != nil {
					t.Fatal(err)
				}
			}
			since := baseline.Cursor
			if strings.HasSuffix(mode, "_start_now") {
				since = -1
			}
			var events []AttentionEvent
			var head int64
			switch mode {
			case "query", "query_start_now":
				events, head, err = feed.Replay(since, 10)
			case "stream", "stream_start_now":
				events, head, err = feed.ReplayForStream(since, 10)
			case "recent":
				events, head, err = feed.replayRecentMatching(10, EventsOptions{})
			}
			wantCount := 0
			if mode == "recent" {
				wantCount = 1
			}
			if err != nil || len(events) != wantCount || head != baseline.Cursor {
				t.Fatalf("replay promoted a post-snapshot cursor: events=%+v head=%d err=%v; want head %d", events, head, err, baseline.Cursor)
			}
			if later <= baseline.Cursor || feed.CurrentCursor() != later {
				t.Fatalf("fixture did not advance the cached watermark: later=%d current=%d baseline=%d", later, feed.CurrentCursor(), baseline.Cursor)
			}
			events, nextHead, err := feed.Replay(head, 10)
			if err != nil || len(events) != 1 || events[0].Cursor != later || nextHead != later {
				t.Fatalf("continuation skipped the concurrent commit: events=%+v head=%d err=%v", events, nextHead, err)
			}
		})
	}
}

func TestAttentionFeed_ReplayForStreamUsesJournalWithoutStore(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	appended := feed.Append(AttentionEvent{Summary: "in-memory event"})
	events, head, err := feed.ReplayForStream(0, 10)
	if err != nil || len(events) != 1 || events[0].Cursor != appended.Cursor || head != appended.Cursor {
		t.Fatalf("storeless stream replay=%+v head=%d err=%v", events, head, err)
	}
	events, head, err = feed.ReplayForStream(-1, 10)
	if err != nil || len(events) != 0 || head != appended.Cursor {
		t.Fatalf("storeless start-now=%+v head=%d err=%v", events, head, err)
	}
}

func TestAttentionFeed_ConcurrentAppendPreservesCursorOrder(t *testing.T) {
	t.Parallel()

	store := newStubAttentionStore()
	store.blockFirstAppend()

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      EventCategoryAlert,
			Type:          EventTypeAlertWarning,
			Source:        "first",
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityWarning,
			Summary:       "first append",
		})
	}()

	<-store.firstAppendStarted

	go func() {
		defer wg.Done()
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      EventCategoryAgent,
			Type:          EventTypeAgentStateChange,
			Source:        "second",
			Actionability: ActionabilityInteresting,
			Severity:      SeverityInfo,
			Summary:       "second append",
		})
	}()

	close(store.releaseFirstAppend)
	wg.Wait()

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay error: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 replayed events, got %d", len(events))
	}
	if events[0].Cursor != 1 || events[1].Cursor != 2 {
		t.Fatalf("replay cursors = [%d %d], want [1 2]", events[0].Cursor, events[1].Cursor)
	}
}

func TestGetAttentionFeed_ReinitializesAfterSetNil(t *testing.T) {
	oldFeed := PeekAttentionFeed()
	SetAttentionFeed(nil)
	t.Cleanup(func() {
		SetAttentionFeed(oldFeed)
	})

	feed := GetAttentionFeed()
	if feed == nil {
		t.Fatal("GetAttentionFeed returned nil after SetAttentionFeed(nil)")
	}
}

func TestSetAttentionFeed_ReplacesInitializedDefault(t *testing.T) {
	oldFeed := PeekAttentionFeed()
	defaultFeed := GetAttentionFeed()
	customFeed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       8,
		RetentionPeriod:   time.Minute,
		HeartbeatInterval: 0,
	})
	t.Cleanup(func() {
		SetAttentionFeed(oldFeed)
		if customFeed != oldFeed && customFeed != defaultFeed {
			customFeed.Stop()
		}
	})

	SetAttentionFeed(customFeed)

	if got := GetAttentionFeed(); got != customFeed {
		t.Fatalf("GetAttentionFeed() = %p, want %p", got, customFeed)
	}
}

func TestSetAttentionFeed_StopsReplacedFeed(t *testing.T) {
	oldFeed := PeekAttentionFeed()
	replaced := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       8,
		RetentionPeriod:   time.Minute,
		HeartbeatInterval: time.Hour,
	})
	replacement := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       8,
		RetentionPeriod:   time.Minute,
		HeartbeatInterval: 0,
	})
	t.Cleanup(func() {
		SetAttentionFeed(oldFeed)
		replacement.Stop()
		replaced.Stop()
	})

	SetAttentionFeed(replaced)
	SetAttentionFeed(replacement)

	select {
	case <-replaced.stopCh:
		// The old global feed must not retain its heartbeat goroutine.
	default:
		t.Fatal("replaced global attention feed was not stopped")
	}
}

// newTestAttentionStore creates a real in-memory SQLite store for testing.
func newTestAttentionStore(t *testing.T) *state.Store {
	t.Helper()

	store := openFastRobotMemoryStore(t)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestAttentionObservationRefreshPreservesBaselineAndFence(t *testing.T) {
	t.Parallel()
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("durable=%t", durable), func(t *testing.T) {
			t.Parallel()
			var options []AttentionFeedOption
			if durable {
				options = append(options, WithAttentionStore(newTestAttentionStore(t)))
			}
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, options...)
			t.Cleanup(feed.Stop)
			at := time.Now().UTC()
			observation := state.AttentionObservation{
				Scope: "tracker:/project", ProjectDir: "/project", SourcePath: "/project/.beads/issues.jsonl",
				Revision: "current", ObservedAt: at, Payload: []byte("original baseline"),
			}
			if matched, err := feed.refreshObservation(t.Context(), &observation); err != nil || matched {
				t.Fatalf("missing baseline matched: matched=%t err=%v", matched, err)
			}
			if _, err := feed.PublishObservation(t.Context(), &observation, func(previous []byte) ([]state.StoredAttentionEvent, error) {
				if previous != nil {
					t.Fatalf("refresh created a baseline: %q", previous)
				}
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"scope", "project", "path", "revision"} {
				mismatch := observation
				mismatch.ObservedAt = at.Add(time.Hour)
				mismatch.Payload = nil
				switch field {
				case "scope":
					mismatch.Scope = "other"
				case "project":
					mismatch.ProjectDir = "/other"
				case "path":
					mismatch.SourcePath = "/other/.beads/issues.jsonl"
				case "revision":
					mismatch.Revision = "other"
				}
				if matched, err := feed.refreshObservation(t.Context(), &mismatch); err != nil || matched {
					t.Fatalf("mismatched %s refreshed baseline: matched=%t err=%v", field, matched, err)
				}
			}
			refresh := observation
			refresh.Payload = nil // Fast refreshes never supply a replacement payload.
			for _, delay := range []time.Duration{3 * time.Second, time.Second} {
				refresh.ObservedAt = at.Add(delay)
				if matched, err := feed.refreshObservation(t.Context(), &refresh); err != nil || !matched {
					t.Fatalf("unchanged source was not refreshed: matched=%t err=%v", matched, err)
				}
			}
			older := observation
			older.Revision, older.Payload, older.ObservedAt = "stale", []byte("stale baseline"), at.Add(2*time.Second)
			if _, err := feed.PublishObservation(t.Context(), &older, func([]byte) ([]state.StoredAttentionEvent, error) {
				t.Fatal("unchanged refresh allowed an older reverse delta")
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			refresh.ObservedAt = at.Add(time.Hour)
			if matched, err := feed.refreshObservation(canceled, &refresh); matched || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled refresh advanced baseline: matched=%t err=%v", matched, err)
			}
			changed := observation
			changed.Revision, changed.Payload, changed.ObservedAt = "next", []byte("next baseline"), at.Add(4*time.Second)
			called := false
			if _, err := feed.PublishObservation(t.Context(), &changed, func(previous []byte) ([]state.StoredAttentionEvent, error) {
				called = true
				if string(previous) != "original baseline" {
					t.Fatalf("refresh replaced baseline payload: %q", previous)
				}
				return nil, nil
			}); err != nil || !called {
				t.Fatalf("refresh consumed a later change: called=%t err=%v", called, err)
			}
			if events, _, err := feed.Replay(0, 100); err != nil || len(events) != 0 {
				t.Fatalf("quiet refreshes emitted events: %+v err=%v", events, err)
			}
		})
	}
}

func normalizedAttentionFixture(at time.Time, bead string, pending int) *adapters.AggregatedSignals {
	inbox := make([]agentmail.InboxMessage, pending)
	readAt := agentmail.FlexTime{Time: at}
	for i := range inbox {
		inbox[i] = agentmail.InboxMessage{
			ID: i + 1, AckRequired: true, ReadAt: &readAt, CreatedTS: agentmail.FlexTime{Time: at},
		}
	}
	signals := &adapters.AggregatedSignals{
		CollectedAt: at,
		Work:        &adapters.WorkSection{Available: true, Triage: &adapters.WorkTriage{}},
		Coordination: adapters.NormalizeCoordination(adapters.CoordinationInputs{
			InboxByAgent: map[string][]agentmail.InboxMessage{"BlueLake": inbox},
			MailComplete: true, ReservationsComplete: true, Now: at,
		}),
	}
	if bead != "" {
		signals.Work.Triage = &adapters.WorkTriage{TopRecommendation: &adapters.WorkRecommendation{ID: bead, Title: "Ready task", Priority: 1}}
	}
	return signals
}

func TestNormalizedAttentionObservationSurvivesRestartAndCooldown(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	openFeed := func() (*AttentionFeed, *state.Store) {
		store := openFastRobotStateStore(t, dbPath)
		feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
		t.Cleanup(func() { feed.Stop(); _ = store.Close() })
		return feed, store
	}
	feed, store := openFeed()
	at := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: project, HealthStatus: state.HealthStatusHealthy, CollectedAt: at, StaleAfter: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, normalizedAttentionFixture(at, "bd-1", 106)); err != nil {
		t.Fatal(err)
	}
	cursor := feed.Stats().NewestCursor
	if cursor != 2 {
		t.Fatalf("initial cursor = %d, want two source facts", cursor)
	}

	// Reopen the same SQLite database through a fresh feed, just as each CLI
	// invocation does. Passing the old cooldown must not re-announce state.
	restarted, reopened := openFeed()
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, reopened, project, normalizedAttentionFixture(at.Add(3*time.Minute), "bd-1", 106)); err != nil {
		t.Fatal(err)
	}
	quiet := checkAttentionConditionsWithFeedAndState(restarted, []string{WaitConditionAttention}, cursor, "proj", "operator", nil)
	if quiet == nil || quiet.Met || quiet.NextCursor != cursor {
		t.Fatalf("unchanged startup refresh woke attention: %+v", quiet)
	}
	// The same key with a changed ack count is a real change, even inside
	// the former cooldown. It must wake the session-scoped operator loop.
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, reopened, project, normalizedAttentionFixture(at.Add(3*time.Minute+time.Second), "bd-1", 107)); err != nil {
		t.Fatal(err)
	}
	wake := checkAttentionConditionsWithFeedAndState(restarted, []string{WaitConditionAttention}, cursor, "proj", "operator", nil)
	if wake == nil || !wake.Met || wake.TriggerEvent == nil || wake.TriggerEvent.Type != EventTypeMailAckRequired || wake.TriggerEvent.Session != "" {
		t.Fatalf("project mail change did not wake session: %+v", wake)
	}
	if again := checkAttentionConditionsWithFeedAndState(restarted, []string{WaitConditionAttention}, wake.NextCursor, "proj", "operator", nil); again.Met {
		t.Fatalf("cursor handoff replayed change: %+v", again)
	}
}

func TestNormalizedAttentionObservationReactivationAndJournalGC(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	publish := func(step int, bead string) {
		t.Helper()
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, normalizedAttentionFixture(at.Add(time.Duration(step)*time.Second), bead, 0)); err != nil {
			t.Fatal(err)
		}
	}
	publish(0, "bd-A")
	publish(1, "bd-B")
	publish(2, "bd-A")
	publish(3, "")
	publish(4, "bd-A")
	events, _, err := feed.Replay(0, 100)
	if err != nil || len(events) != 4 {
		t.Fatalf("reactivations = %d, error %v; want 4", len(events), err)
	}
	if _, err := store.DB().Exec(`UPDATE attention_events SET expires_at = datetime('now', '-1 hour')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GCExpiredEvents(); err != nil {
		t.Fatal(err)
	}
	restarted := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(restarted.Stop)
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, store, project, normalizedAttentionFixture(at.Add(2*time.Hour), "bd-A", 0)); err != nil {
		t.Fatal(err)
	}
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 0 {
		t.Fatalf("journal GC lost current observation baseline: %d events, %v", len(rows), err)
	}
}

func TestNormalizedAttentionConcurrentPublishersAndProjectIsolation(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	stores := make([]*state.Store, 4)
	feeds := make([]*AttentionFeed, len(stores))
	for i := range stores {
		stores[i] = openFastRobotStateStore(t, dbPath)
		feeds[i] = NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(stores[i]))
		feed, store := feeds[i], stores[i]
		t.Cleanup(func() { feed.Stop(); _ = store.Close() })
	}
	start, errs := make(chan struct{}), make(chan error, len(feeds))
	at := time.Now().UTC()
	for i, feed := range feeds {
		go func(i int, feed *AttentionFeed) {
			<-start
			errs <- publishNormalizedAttentionSignals(context.Background(), feed, stores[i], project, normalizedAttentionFixture(at.Add(time.Duration(i)*time.Millisecond), "same-id", 106))
		}(i, feed)
	}
	close(start)
	for range feeds {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	rows, err := stores[0].GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 2 {
		t.Fatalf("concurrent refresh appended %d rows, error %v; want 2", len(rows), err)
	}
	otherProject := t.TempDir()
	if err := publishNormalizedAttentionSignals(context.Background(), feeds[0], stores[0], otherProject, normalizedAttentionFixture(at.Add(time.Second), "same-id", 106)); err != nil {
		t.Fatal(err)
	}
	rows, err = stores[0].GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 4 {
		t.Fatalf("project identities collided: %d rows, %v", len(rows), err)
	}
}

func TestAttentionProjectScopeAcrossWaitEventsTailAndDigest(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, other, at := t.TempDir(), t.TempDir(), time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: project, HealthStatus: state.HealthStatusHealthy, CollectedAt: at, StaleAfter: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	appendMail := func(session, path string) AttentionEvent {
		return feed.Append(AttentionEvent{Session: session, Category: EventCategoryMail, Type: EventTypeMailAckRequired,
			Actionability: ActionabilityActionRequired, Severity: SeverityWarning, Summary: "pending ack", Details: map[string]any{"project_dir": path}})
	}
	want := appendMail("", project)
	appendMail("", other)
	appendMail("", "")
	appendMail("other-session", project)
	for _, tail := range []bool{false, true} {
		out, code := BuildEventsOutput(EventsOptions{Feed: feed, Session: "proj", Limit: 100, Tail: tail})
		if code != 200 || len(out.Events) != 1 || out.Events[0].Cursor != want.Cursor {
			t.Fatalf("events tail=%v, code=%d: %+v", tail, code, out.Events)
		}
	}
	digest, err := feed.Digest(0, AttentionDigestOptions{Session: "proj"})
	if err != nil || digest.EventCount != 1 {
		t.Fatalf("scoped digest = %+v, %v", digest, err)
	}
	got := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionAttention}, 0, "proj", "operator", nil)
	if got == nil || !got.Met || got.TriggerEvent.Cursor != want.Cursor {
		t.Fatalf("scoped wait = %+v", got)
	}
	unknown := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionAttention}, 0, "unknown", "operator", nil)
	if unknown == nil || unknown.Met {
		t.Fatalf("unknown session admitted project events: %+v", unknown)
	}
}

func TestBeadCloseAttentionUsesPaneIndexAcrossReplay(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	for _, index := range []string{"0", "3"} {
		event, ok := feed.PublishBusEvent(ntmevents.NewWebhookEvent(ntmevents.WebhookBeadCompleted, "proj", "%34", "claude", "closed", map[string]string{"pane_index": index, "bead_id": "bd-1"}))
		if !ok || fmt.Sprint(event.Pane) != index || event.Actionability != ActionabilityInteresting {
			t.Fatalf("live close = %+v", event)
		}
		replayed, _, err := feed.Replay(event.Cursor-1, 1)
		if err != nil || len(replayed) != 1 || fmt.Sprint(replayed[0].Pane) != index {
			t.Fatalf("replayed close = %+v, %v", replayed, err)
		}
		wake := checkAttentionConditionsWithFeedAndState(feed, []string{WaitConditionAttention}, event.Cursor-1, "proj", "operator", nil)
		if wake == nil || !wake.Met {
			t.Fatalf("bead close did not wake operator: %+v", wake)
		}
	}
	if event := NewBeadEvent(EventTypeBeadClosed, "bd-2", "Self-picked", nil); event.Actionability != ActionabilityInteresting {
		t.Fatalf("tracker close = %+v", event)
	}
}

func TestPersistNormalizedProjection_ReplacesRows(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)
	project := t.TempDir()
	firstCollectedAt := time.Now().UTC()
	staleWindow := 10 * time.Minute
	firstTmuxSnapshot := &NormalizedSnapshot{
		Sessions: []state.RuntimeSession{
			{
				Name:         "ntm--proj",
				Label:        "proj",
				ProjectPath:  "/tmp/proj",
				Attached:     true,
				WindowCount:  1,
				PaneCount:    2,
				AgentCount:   2,
				ActiveAgents: 1,
				IdleAgents:   1,
				ErrorAgents:  0,
				HealthStatus: state.HealthStatusHealthy,
			},
		},
		Agents: []state.RuntimeAgent{
			{
				ID:             "ntm--proj:%1",
				SessionName:    "ntm--proj",
				Pane:           "%1",
				AgentType:      "claude",
				TypeConfidence: 0.95,
				TypeMethod:     "process",
				State:          state.AgentStateBusy,
				PendingMail:    2,
				AgentMailName:  "BlueLake",
				HealthStatus:   state.HealthStatusHealthy,
			},
			{
				ID:             "ntm--proj:%2",
				SessionName:    "ntm--proj",
				Pane:           "%2",
				AgentType:      "codex",
				TypeConfidence: 0.95,
				TypeMethod:     "process",
				State:          state.AgentStateIdle,
				HealthStatus:   state.HealthStatusHealthy,
			},
		},
	}

	first := &adapters.AggregatedSignals{
		CollectedAt: firstCollectedAt,
		Work: &adapters.WorkSection{
			Ready: []adapters.WorkItem{
				{
					ID:              "bd-1",
					Title:           "Top ready bead",
					TitleDisclosure: &adapters.DisclosureMetadata{DisclosureState: "visible"},
					Priority:        1,
					Type:            "task",
					Labels:          []string{"robot-redesign"},
					Unblocks:        2,
					Score:           float64Pointer(8.5),
				},
			},
			Blocked: []adapters.WorkItem{
				{ID: "bd-2", Title: "Blocked bead", Priority: 2, Type: "task", BlockedBy: []string{"bd-9"}},
			},
			InProgress: []adapters.WorkItem{
				{ID: "bd-3", Title: "In progress bead", Priority: 1, Type: "task", Assignee: "BlueLake", UpdatedAt: firstCollectedAt.Format(time.RFC3339)},
			},
			Triage: &adapters.WorkTriage{
				TopRecommendation: &adapters.WorkRecommendation{
					ID:       "bd-1",
					Title:    "Top ready bead",
					Priority: 1,
					Score:    8.5,
					Reasons:  []string{"high impact", "unblocks downstream"},
					Unblocks: 2,
				},
			},
		},
		Coordination: &adapters.CoordinationSection{
			ProjectDir: project,
			Mail: &adapters.MailSummary{
				LatestMessage: firstCollectedAt.Format(time.RFC3339),
				ByAgent: map[string]adapters.AgentMailStats{
					"BlueLake": {
						Unread:                  2,
						Pending:                 1,
						Urgent:                  1,
						LatestMessage:           firstCollectedAt.Format(time.RFC3339),
						LatestSubject:           "Claim update",
						LatestSubjectDisclosure: &adapters.DisclosureMetadata{DisclosureState: "visible"},
						LatestPreview:           "Need restart token [REDACTED:generic-secret] before merge",
						LatestPreviewDisclosure: &adapters.DisclosureMetadata{DisclosureState: "redacted", RedactionMode: "detector", Findings: 1},
					},
					"RedHill": {
						Unread:                  1,
						LatestMessage:           firstCollectedAt.Add(-30 * time.Minute).Format(time.RFC3339),
						LatestSubject:           "Earlier coordination",
						LatestSubjectDisclosure: &adapters.DisclosureMetadata{DisclosureState: "visible"},
						LatestPreview:           "Earlier coordination",
						LatestPreviewDisclosure: &adapters.DisclosureMetadata{DisclosureState: "redact"},
					},
				},
			},
			Handoff: &adapters.HandoffSummary{
				Session:            "ntm--proj",
				Status:             "blocked",
				Goal:               "Ship [REDACTED:generic-secret] safely",
				GoalDisclosure:     &adapters.DisclosureMetadata{DisclosureState: "redacted", Findings: 1, Preview: "Ship [REDACTED:generic-secret] safely"},
				Now:                "Need safe preview before merge",
				NowDisclosure:      &adapters.DisclosureMetadata{DisclosureState: "visible", Preview: "Need safe preview before merge"},
				UpdatedAt:          firstCollectedAt.Format(time.RFC3339),
				ActiveBeads:        []string{"bd-3"},
				AgentMailThreads:   []string{"bd-j9jo3.3.5"},
				Blockers:           []string{"waiting on [REDACTED:generic-secret] confirmation"},
				BlockerDisclosures: []adapters.DisclosureMetadata{{DisclosureState: "redacted", Findings: 1, Preview: "waiting on [REDACTED:generic-secret] confirmation"}},
				Files:              []string{"internal/robot/robot.go"},
			},
		},
		Quota: &adapters.QuotaSection{
			Available: true,
			Accounts: []adapters.AccountQuota{
				{
					ID:           "acct-1",
					Provider:     "anthropic",
					UsagePercent: func() *float64 { v := 82.5; return &v }(),
					TokensUsed:   10,
					TokensLimit:  100,
					Status:       "warning",
					ReasonCode:   adapters.ReasonQuotaWarningTokens,
					IsActive:     true,
				},
			},
		},
		Health: &adapters.SourceHealthSection{
			Sources: map[string]adapters.SourceInfo{
				"work_coordination": {
					Name:           "work_coordination",
					Available:      false,
					Fresh:          false,
					ReasonCode:     adapters.ReasonHealthSourceUnavailable,
					Degraded:       true,
					DegradedSince:  firstCollectedAt.Format(time.RFC3339),
					DegradedReason: "agent mail unavailable",
					LastError:      "agent mail unavailable",
				},
			},
			Degraded: []string{"work_coordination"},
			AllFresh: false,
		},
	}

	if err := persistNormalizedProjection(store, first, firstTmuxSnapshot, staleWindow); err != nil {
		t.Fatalf("persistNormalizedProjection(first) error: %v", err)
	}

	workRows, err := store.ListFreshRuntimeWork("", 0)
	if err != nil {
		t.Fatalf("ListFreshRuntimeWork() error: %v", err)
	}
	if len(workRows) != 3 {
		t.Fatalf("runtime work row count = %d, want 3", len(workRows))
	}
	workByID := make(map[string]state.RuntimeWork, len(workRows))
	for _, row := range workRows {
		workByID[row.BeadID] = row
	}
	if workByID["bd-1"].ScoreReason != "high impact; unblocks downstream" {
		t.Fatalf("bd-1 score reason = %q", workByID["bd-1"].ScoreReason)
	}
	var titleDisclosure adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(workByID["bd-1"].TitleDisclosure), &titleDisclosure); err != nil {
		t.Fatalf("unmarshal title disclosure: %v", err)
	}
	if titleDisclosure.DisclosureState != "visible" {
		t.Fatalf("title disclosure = %+v", titleDisclosure)
	}
	if workByID["bd-3"].Status != normalizedProjectionInProgStatus {
		t.Fatalf("bd-3 status = %q, want %q", workByID["bd-3"].Status, normalizedProjectionInProgStatus)
	}

	coordinationRows, err := store.ListFreshRuntimeCoordination(project, "")
	if err != nil {
		t.Fatalf("ListFreshRuntimeCoordination() error: %v", err)
	}
	if len(coordinationRows) != 2 {
		t.Fatalf("unexpected coordination rows: %+v", coordinationRows)
	}
	coordinationByAgent := make(map[string]state.RuntimeCoordination, len(coordinationRows))
	for _, row := range coordinationRows {
		coordinationByAgent[row.AgentName] = row
	}
	blueCoordination, ok := coordinationByAgent["BlueLake"]
	if !ok {
		t.Fatalf("missing BlueLake coordination row: %+v", coordinationByAgent)
	}
	if blueCoordination.LastMessageSubject != "Claim update" {
		t.Fatalf("coordination subject = %q", blueCoordination.LastMessageSubject)
	}
	if blueCoordination.LastMessagePreview != "Need restart token [REDACTED:generic-secret] before merge" {
		t.Fatalf("coordination preview = %q", blueCoordination.LastMessagePreview)
	}
	expectedBlueTime := firstCollectedAt.UTC().Truncate(time.Second)
	if blueCoordination.LastMessageAt == nil || !blueCoordination.LastMessageAt.Equal(expectedBlueTime) {
		t.Fatalf("blue LastMessageAt = %v, want %v", blueCoordination.LastMessageAt, expectedBlueTime)
	}
	var subjectDisclosure adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(blueCoordination.LastMessageSubjectDisclosure), &subjectDisclosure); err != nil {
		t.Fatalf("unmarshal subject disclosure: %v", err)
	}
	if subjectDisclosure.DisclosureState != "visible" {
		t.Fatalf("subject disclosure = %+v", subjectDisclosure)
	}
	var previewDisclosure adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(blueCoordination.LastMessagePreviewDisclosure), &previewDisclosure); err != nil {
		t.Fatalf("unmarshal preview disclosure: %v", err)
	}
	if previewDisclosure.DisclosureState != "redacted" || previewDisclosure.Findings != 1 {
		t.Fatalf("preview disclosure = %+v", previewDisclosure)
	}
	redCoordination, ok := coordinationByAgent["RedHill"]
	if !ok {
		t.Fatalf("missing RedHill coordination row: %+v", coordinationByAgent)
	}
	expectedRedTime := firstCollectedAt.Add(-30 * time.Minute).UTC().Truncate(time.Second)
	if redCoordination.LastMessageAt == nil || !redCoordination.LastMessageAt.Equal(expectedRedTime) {
		t.Fatalf("red LastMessageAt = %v, want %v", redCoordination.LastMessageAt, expectedRedTime)
	}
	handoffRow, err := store.GetRuntimeHandoffForProject(canonicalAttentionProject(project))
	if err != nil {
		t.Fatalf("GetRuntimeHandoffForProject(first) error: %v", err)
	}
	if handoffRow == nil || handoffRow.SessionName != "ntm--proj" || handoffRow.Status != "blocked" {
		t.Fatalf("unexpected handoff row: %+v", handoffRow)
	}
	var goalDisclosure adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(handoffRow.GoalDisclosure), &goalDisclosure); err != nil {
		t.Fatalf("unmarshal handoff goal disclosure: %v", err)
	}
	if goalDisclosure.DisclosureState != "redacted" || goalDisclosure.Findings != 1 {
		t.Fatalf("handoff goal disclosure = %+v", goalDisclosure)
	}
	var blockerDisclosures []adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(handoffRow.BlockerDisclosures), &blockerDisclosures); err != nil {
		t.Fatalf("unmarshal handoff blocker disclosures: %v", err)
	}
	if len(blockerDisclosures) != 1 || blockerDisclosures[0].DisclosureState != "redacted" {
		t.Fatalf("handoff blocker disclosures = %+v", blockerDisclosures)
	}

	sessionRows, err := store.GetFreshRuntimeSessions()
	if err != nil {
		t.Fatalf("GetFreshRuntimeSessions() error: %v", err)
	}
	if len(sessionRows) != 1 || sessionRows[0].Name != "ntm--proj" || sessionRows[0].AgentCount != 2 {
		t.Fatalf("unexpected session rows: %+v", sessionRows)
	}

	agentRows, err := store.GetRuntimeAgentsBySession("ntm--proj")
	if err != nil {
		t.Fatalf("GetRuntimeAgentsBySession(first) error: %v", err)
	}
	if len(agentRows) != 2 {
		t.Fatalf("runtime agent row count = %d, want 2", len(agentRows))
	}
	agentByID := make(map[string]state.RuntimeAgent, len(agentRows))
	for _, row := range agentRows {
		agentByID[row.ID] = row
	}
	if agentByID["ntm--proj:%1"].PendingMail != 2 || agentByID["ntm--proj:%1"].AgentMailName != "BlueLake" {
		t.Fatalf("unexpected first agent row: %+v", agentByID["ntm--proj:%1"])
	}

	quotaRows, err := store.ListFreshRuntimeQuota("")
	if err != nil {
		t.Fatalf("ListFreshRuntimeQuota() error: %v", err)
	}
	if len(quotaRows) != 1 || quotaRows[0].Provider != "anthropic" {
		t.Fatalf("unexpected quota rows: %+v", quotaRows)
	}
	if quotaRows[0].UsedPct != 82.5 || !quotaRows[0].UsedPctKnown || quotaRows[0].UsedPctSource != state.RuntimeQuotaUsedPctSourceProvider {
		t.Fatalf("unexpected quota provenance: %+v", quotaRows[0])
	}

	healthRows, err := store.GetAllSourceHealth()
	if err != nil {
		t.Fatalf("GetAllSourceHealth() error: %v", err)
	}
	if len(healthRows) != 1 || healthRows[0].SourceName != "work_coordination" {
		t.Fatalf("unexpected health rows: %+v", healthRows)
	}

	secondCollectedAt := firstCollectedAt.Add(2 * time.Minute)
	secondTmuxSnapshot := &NormalizedSnapshot{
		Sessions: []state.RuntimeSession{
			{
				Name:         "ntm--next",
				Label:        "next",
				ProjectPath:  "/tmp/next",
				Attached:     false,
				WindowCount:  1,
				PaneCount:    1,
				AgentCount:   1,
				ActiveAgents: 0,
				IdleAgents:   1,
				ErrorAgents:  0,
				HealthStatus: state.HealthStatusWarning,
				HealthReason: "one agent compacting",
			},
		},
		Agents: []state.RuntimeAgent{
			{
				ID:             "ntm--next:%4",
				SessionName:    "ntm--next",
				Pane:           "%4",
				AgentType:      "claude",
				TypeConfidence: 0.90,
				TypeMethod:     "title",
				State:          state.AgentStateCompacting,
				PendingMail:    1,
				AgentMailName:  "GreenStone",
				HealthStatus:   state.HealthStatusWarning,
				HealthReason:   "context compacting",
			},
		},
	}
	second := &adapters.AggregatedSignals{
		CollectedAt: secondCollectedAt,
		Work: &adapters.WorkSection{
			Ready: []adapters.WorkItem{
				{ID: "bd-4", Title: "Fresh replacement bead", Priority: 1, Type: "task"},
			},
		},
		// Both the coordination section and the unscoped inbox sweep completed.
		// Available alone can also mean a handoff or reservations succeeded
		// while inbox collection failed, so it cannot authorize clearing mail.
		Coordination: &adapters.CoordinationSection{ProjectDir: project, Available: true, MailComplete: true, HandoffRead: true},
		Health: &adapters.SourceHealthSection{
			Sources: map[string]adapters.SourceInfo{
				"mail": {
					Name:       "mail",
					Available:  true,
					Fresh:      true,
					ReasonCode: adapters.ReasonHealthOK,
				},
			},
			AllFresh: true,
		},
	}

	if err := persistNormalizedProjection(store, second, secondTmuxSnapshot, staleWindow); err != nil {
		t.Fatalf("persistNormalizedProjection(second) error: %v", err)
	}

	workRows, err = store.ListFreshRuntimeWork("", 0)
	if err != nil {
		t.Fatalf("ListFreshRuntimeWork(second) error: %v", err)
	}
	if len(workRows) != 1 || workRows[0].BeadID != "bd-4" {
		t.Fatalf("unexpected runtime work rows after replacement: %+v", workRows)
	}

	coordinationRows, err = store.ListFreshRuntimeCoordination(project, "")
	if err != nil {
		t.Fatalf("ListFreshRuntimeCoordination(second) error: %v", err)
	}
	if len(coordinationRows) != 0 {
		t.Fatalf("expected coordination rows to be removed, got %+v", coordinationRows)
	}
	handoffRow, err = store.GetRuntimeHandoffForProject(canonicalAttentionProject(project))
	if err != nil {
		t.Fatalf("GetRuntimeHandoffForProject(second) error: %v", err)
	}
	if handoffRow != nil {
		t.Fatalf("expected handoff row to be removed, got %+v", handoffRow)
	}

	sessionRows, err = store.GetFreshRuntimeSessions()
	if err != nil {
		t.Fatalf("GetFreshRuntimeSessions(second) error: %v", err)
	}
	if len(sessionRows) != 1 || sessionRows[0].Name != "ntm--next" || sessionRows[0].HealthReason != "one agent compacting" {
		t.Fatalf("unexpected session rows after replacement: %+v", sessionRows)
	}

	agentRows, err = store.GetRuntimeAgentsBySession("ntm--proj")
	if err != nil {
		t.Fatalf("GetRuntimeAgentsBySession(old session) error: %v", err)
	}
	if len(agentRows) != 0 {
		t.Fatalf("expected old session agents to cascade away, got %+v", agentRows)
	}

	agentRows, err = store.GetRuntimeAgentsBySession("ntm--next")
	if err != nil {
		t.Fatalf("GetRuntimeAgentsBySession(second) error: %v", err)
	}
	if len(agentRows) != 1 || agentRows[0].ID != "ntm--next:%4" || agentRows[0].PendingMail != 1 {
		t.Fatalf("unexpected runtime agent rows after replacement: %+v", agentRows)
	}

	quotaRows, err = store.ListFreshRuntimeQuota("")
	if err != nil {
		t.Fatalf("ListFreshRuntimeQuota(second) error: %v", err)
	}
	if len(quotaRows) != 1 || !quotaRows[0].CollectedAt.Equal(firstCollectedAt) || !quotaRows[0].StaleAfter.Equal(firstCollectedAt.Add(staleWindow)) {
		t.Fatalf("unobserved quota changed: %+v", quotaRows)
	}

	healthRows, err = store.GetAllSourceHealth()
	if err != nil {
		t.Fatalf("GetAllSourceHealth(second) error: %v", err)
	}
	if len(healthRows) != 2 {
		t.Fatalf("expected both independent health observations, got %+v", healthRows)
	}
	for _, row := range healthRows {
		switch row.SourceName {
		case "work_coordination":
			if row.Healthy || !row.LastCheckAt.Equal(firstCollectedAt) {
				t.Fatalf("unobserved source changed: %+v", row)
			}
		case "mail":
			if !row.Healthy || !row.LastCheckAt.Equal(secondCollectedAt) {
				t.Fatalf("observed source did not advance: %+v", row)
			}
		default:
			t.Fatalf("unexpected health source: %+v", row)
		}
	}
}

func TestPublishNormalizedAttentionSignals_DeduplicatesRefreshOutput(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)
	collectedAt := time.Date(2026, 3, 22, 19, 45, 0, 0, time.UTC)

	signals := &adapters.AggregatedSignals{
		CollectedAt: collectedAt,
		Work: &adapters.WorkSection{
			Available: true,
			Triage: &adapters.WorkTriage{
				TopRecommendation: &adapters.WorkRecommendation{
					ID:       "bd-42",
					Title:    "Ship projection refresh",
					Priority: 1,
					Score:    9.1,
					Reasons:  []string{"high leverage"},
				},
			},
		},
		Coordination: &adapters.CoordinationSection{
			Available: true, ReservationsComplete: true,
			Problems: []adapters.CoordinationProblem{
				{
					Kind:     "reservation_conflict",
					Severity: "warning",
					Summary:  "internal/robot/*.go <-> internal/robot/attention_feed.go",
					Agents:   []string{"BlueLake", "GreenStone"},
					Paths:    []string{"internal/robot/attention_feed.go"},
				},
			},
		},
		Health: &adapters.SourceHealthSection{
			Sources: map[string]adapters.SourceInfo{
				"work_coordination": {
					Name:           "work_coordination",
					Available:      false,
					Fresh:          false,
					ReasonCode:     adapters.ReasonHealthSourceUnavailable,
					Degraded:       true,
					DegradedSince:  collectedAt.Format(time.RFC3339),
					DegradedReason: "agent mail unavailable",
					LastError:      "agent mail unavailable",
				},
			},
			Degraded: []string{"work_coordination"},
			AllFresh: false,
		},
	}

	project := t.TempDir()
	if err := publishNormalizedAttentionSignals(context.Background(), feed, nil, project, signals); err != nil {
		t.Fatal(err)
	}
	if err := publishNormalizedAttentionSignals(context.Background(), feed, nil, project, signals); err != nil {
		t.Fatal(err)
	}

	events, _, err := feed.Replay(0, 100)
	if err != nil {
		t.Fatalf("Replay() error: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("event count = %d, want 3 after dedup", len(events))
	}

	var (
		sawTopRecommendation bool
		sawHealthUnavailable bool
		sawReservation       bool
	)
	for _, event := range events {
		switch event.ReasonCode {
		case string(adapters.ReasonWorkReadyTopRecommendation):
			sawTopRecommendation = true
			if len(event.NextActions) == 0 || event.NextActions[0].Action != "robot-bead-show" {
				t.Fatalf("top recommendation next actions = %+v", event.NextActions)
			}
		case string(adapters.ReasonHealthSourceUnavailable):
			sawHealthUnavailable = true
			if event.Actionability != ActionabilityActionRequired {
				t.Fatalf("health actionability = %q, want %q", event.Actionability, ActionabilityActionRequired)
			}
		case string(adapters.ReasonCoordinationReservationConflict):
			sawReservation = true
			if event.Actionability != ActionabilityActionRequired {
				t.Fatalf("reservation conflict actionability = %q, want %q", event.Actionability, ActionabilityActionRequired)
			}
			var sawInspectCoordination bool
			for _, action := range event.NextActions {
				if action.Action == "robot-inspect-coordination" {
					sawInspectCoordination = true
				}
			}
			if !sawInspectCoordination {
				t.Fatalf("reservation conflict next actions = %+v, want robot-inspect-coordination guidance", event.NextActions)
			}
		}
	}

	if !sawTopRecommendation || !sawHealthUnavailable || !sawReservation {
		t.Fatalf("missing normalized attention events: top=%v health=%v reservation=%v events=%+v", sawTopRecommendation, sawHealthUnavailable, sawReservation, events)
	}
}

func float64Pointer(v float64) *float64 {
	return &v
}

func TestPublishMailPending_UsesRobotMailCheckAction(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)

	event := feed.PublishMailPending("/data/projects/ntm", "GreenStone", "BlueLake", "Need review", 42, "br-42")

	if len(event.NextActions) != 1 {
		t.Fatalf("NextActions len = %d, want 1", len(event.NextActions))
	}
	action := event.NextActions[0]
	if action.Action != "robot-mail-check" {
		t.Fatalf("action = %q, want %q", action.Action, "robot-mail-check")
	}
	if strings.Contains(action.Args, "robot-mail-read") || strings.Contains(action.Args, "robot-mail-ack") {
		t.Fatalf("args = %q, want canonical robot-mail-check command", action.Args)
	}
	for _, want := range []string{
		"--robot-mail-check",
		"--mail-project=/data/projects/ntm",
		"--mail-agent=BlueLake",
		"--thread=br-42",
		"--mail-status=unread",
	} {
		if !strings.Contains(action.Args, want) {
			t.Fatalf("args = %q, want substring %q", action.Args, want)
		}
	}
}

func TestPublishMailAckRequired_UsesRobotMailCheckAction(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)

	event := feed.PublishMailAckRequired("/data/projects/ntm", "GreenStone", "BlueLake", "Need ack", 77, "br-77")

	if len(event.NextActions) != 1 {
		t.Fatalf("NextActions len = %d, want 1", len(event.NextActions))
	}
	action := event.NextActions[0]
	if action.Action != "robot-mail-check" {
		t.Fatalf("action = %q, want %q", action.Action, "robot-mail-check")
	}
	if strings.Contains(action.Args, "robot-mail-read") || strings.Contains(action.Args, "robot-mail-ack") {
		t.Fatalf("args = %q, want canonical robot-mail-check command", action.Args)
	}
	for _, want := range []string{
		"--robot-mail-check",
		"--mail-project=/data/projects/ntm",
		"--mail-agent=BlueLake",
		"--thread=br-77",
	} {
		if !strings.Contains(action.Args, want) {
			t.Fatalf("args = %q, want substring %q", action.Args, want)
		}
	}
	if strings.Contains(action.Args, "--mail-status=unread") {
		t.Fatalf("args = %q, want ack-required follow-up to avoid unread-only filtering", action.Args)
	}
}

// These are real SQLite failures, scoped to one producer so another process
// can still commit rows and claim cooldowns while this feed is retrying.
func openAttentionRecoveryStores(t *testing.T) (*state.Store, *state.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "attention.db")
	store := openFastRobotStateStore(t, path)
	t.Cleanup(func() { _ = store.Close() })
	outside, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = outside.Close() })
	if _, err := store.DB().Exec(`
		CREATE TRIGGER attention_write_failure_test BEFORE INSERT ON attention_events
		WHEN NEW.source = 'recovery-test'
		BEGIN SELECT RAISE(ABORT, 'injected transient attention write failure'); END`); err != nil {
		t.Fatal(err)
	}
	return store, outside
}

func allowAttentionRecoveryWrites(t *testing.T, store *state.Store) {
	t.Helper()
	if _, err := store.DB().Exec("DROP TRIGGER attention_write_failure_test"); err != nil {
		t.Fatal(err)
	}
}

func attentionRecoveryTestEvent(summary string, at time.Time) AttentionEvent {
	return AttentionEvent{
		Ts: at.UTC().Format(time.RFC3339Nano), Session: "proj", Pane: 1,
		Category: EventCategoryAgent, Type: EventTypeAgentIdle, Source: "recovery-test",
		Actionability: ActionabilityInteresting, Severity: SeverityInfo, Summary: summary,
	}
}

func waitForAttentionRecovery(t *testing.T, feed *AttentionFeed, ready func() bool) {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		if ready() {
			return
		}
		select {
		case <-poll.C:
		case <-timeout.C:
			t.Fatalf("attention persistence did not recover: %+v", feed.Stats())
		}
	}
}

type armedAttentionRetryStore struct {
	*state.Store
	blockNext atomic.Bool
	started   chan struct{}
	release   chan struct{}
}

func (s *armedAttentionRetryStore) AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error) {
	if s.blockNext.Swap(false) {
		close(s.started)
		<-s.release
	}
	return s.Store.AppendAttentionEvent(event)
}

type blockingAttentionRetryStore struct {
	*state.Store
	attempts atomic.Int32
	inFlight atomic.Int32
	started  chan struct{}
	release  chan struct{}
}

func (s *blockingAttentionRetryStore) AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error) {
	attempt := s.attempts.Add(1)
	s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	if attempt == 2 {
		close(s.started)
		<-s.release
	}
	return s.Store.AppendAttentionEvent(event)
}

type stubAttentionStore struct {
	mu                       sync.Mutex
	events                   []state.StoredAttentionEvent
	appendAttempts           atomic.Int32
	failAppend               atomic.Bool
	blockFirst               atomic.Bool
	firstAppendStarted       chan struct{}
	releaseFirstAppend       chan struct{}
	replayWindowCalls        int
	appendOnReplayWindowCall int
}

type streamReplayAttentionStore struct {
	*stubAttentionStore
	windowErr error
	rowsErr   error
	gcCalls   int
	pageCalls int
}

func (s *streamReplayAttentionStore) ReadAttentionStreamPage(sinceCursor int64, limit int) (state.AttentionReplayWindow, []state.StoredAttentionEvent, error) {
	s.pageCalls++
	window, err := s.GetAttentionReplayWindow()
	if err != nil || sinceCursor == -1 {
		return window, nil, err
	}
	events, err := s.GetAttentionEventsSince(sinceCursor, limit)
	return window, events, err
}

func (s *streamReplayAttentionStore) GetAttentionReplayWindow() (state.AttentionReplayWindow, error) {
	if s.windowErr != nil {
		return state.AttentionReplayWindow{}, s.windowErr
	}
	return s.stubAttentionStore.GetAttentionReplayWindow()
}

func (s *streamReplayAttentionStore) GetAttentionEventsSince(sinceCursor int64, limit int) ([]state.StoredAttentionEvent, error) {
	if s.rowsErr != nil {
		return nil, s.rowsErr
	}
	return s.stubAttentionStore.GetAttentionEventsSince(sinceCursor, limit)
}

func (s *streamReplayAttentionStore) GCExpiredEvents() (int64, error) {
	s.gcCalls++
	return s.stubAttentionStore.GCExpiredEvents()
}

type recentReadFailureAttentionStore struct {
	*state.Store
	windowErr error
	rowsErr   error
	gcCalls   int
}

func (s *recentReadFailureAttentionStore) GetAttentionReplayWindow() (state.AttentionReplayWindow, error) {
	if s.windowErr != nil {
		return state.AttentionReplayWindow{}, s.windowErr
	}
	return s.Store.GetAttentionReplayWindow()
}

func (s *recentReadFailureAttentionStore) GetRecentAttentionEvents(limit int, session, project string) ([]state.StoredAttentionEvent, error) {
	if s.rowsErr != nil {
		return nil, s.rowsErr
	}
	return s.Store.GetRecentAttentionEvents(limit, session, project)
}

func (s *recentReadFailureAttentionStore) GetAttentionEventsSince(since int64, limit int) ([]state.StoredAttentionEvent, error) {
	if s.rowsErr != nil {
		return nil, s.rowsErr
	}
	return s.Store.GetAttentionEventsSince(since, limit)
}

func (s *recentReadFailureAttentionStore) GCExpiredEvents() (int64, error) {
	s.gcCalls++
	return s.Store.GCExpiredEvents()
}

type boundaryAdvanceAttentionStore struct {
	*state.Store
	afterRead func()
}

func (s *boundaryAdvanceAttentionStore) advanceAfterRead() {
	if s.afterRead != nil {
		advance := s.afterRead
		s.afterRead = nil
		advance()
	}
}

func (s *boundaryAdvanceAttentionStore) ReadAttentionStreamPage(since int64, limit int) (state.AttentionReplayWindow, []state.StoredAttentionEvent, error) {
	window, events, err := s.Store.ReadAttentionStreamPage(since, limit)
	if err == nil {
		s.advanceAfterRead()
	}
	return window, events, err
}

func (s *boundaryAdvanceAttentionStore) GetRecentAttentionEvents(limit int, session, project string) ([]state.StoredAttentionEvent, error) {
	events, err := s.Store.GetRecentAttentionEvents(limit, session, project)
	if err == nil {
		s.advanceAfterRead()
	}
	return events, err
}

type atomicOnlyAttentionStore struct {
	*state.Store
}

func (s *atomicOnlyAttentionStore) GetAttentionReplayWindow() (state.AttentionReplayWindow, error) {
	return state.AttentionReplayWindow{}, errors.New("split window read forbidden")
}

func (s *atomicOnlyAttentionStore) GetAttentionEventsSince(int64, int) ([]state.StoredAttentionEvent, error) {
	return nil, errors.New("split event read forbidden")
}

func newStubAttentionStore() *stubAttentionStore {
	return &stubAttentionStore{
		firstAppendStarted: make(chan struct{}),
		releaseFirstAppend: make(chan struct{}),
	}
}

func (s *stubAttentionStore) seed(summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cursor := int64(len(s.events) + 1)
	s.events = append(s.events, state.StoredAttentionEvent{
		Cursor:        cursor,
		Ts:            time.Now().UTC(),
		SessionName:   "proj",
		Category:      string(EventCategorySystem),
		EventType:     string(EventTypeSystemHealthChange),
		Source:        "seed",
		Actionability: state.ActionabilityBackground,
		Severity:      state.SeverityInfo,
		Summary:       summary,
		DedupCount:    1,
	})
}

func (s *stubAttentionStore) blockFirstAppend() {
	s.blockFirst.Store(true)
}

func (s *stubAttentionStore) AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error) {
	attempt := s.appendAttempts.Add(1)
	if s.failAppend.Load() {
		return 0, fmt.Errorf("append failed")
	}
	if s.blockFirst.Load() && attempt == 1 {
		close(s.firstAppendStarted)
		<-s.releaseFirstAppend
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cursor := int64(len(s.events) + 1)
	stored := *event
	stored.Cursor = cursor
	s.events = append(s.events, stored)
	return cursor, nil
}

func (s *stubAttentionStore) GetAttentionEventsSince(sinceCursor int64, limit int) ([]state.StoredAttentionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if limit <= 0 {
		limit = 100
	}

	events := make([]state.StoredAttentionEvent, 0, len(s.events))
	for _, event := range s.events {
		if event.Cursor <= sinceCursor {
			continue
		}
		events = append(events, event)
		if len(events) == limit {
			break
		}
	}
	return events, nil
}

func (s *stubAttentionStore) GetAttentionEventsInTimeRange(start, end time.Time, limit int) ([]state.StoredAttentionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if end.Before(start) {
		return []state.StoredAttentionEvent{}, nil
	}
	if limit <= 0 {
		limit = 100
	}

	events := make([]state.StoredAttentionEvent, 0, len(s.events))
	for _, event := range s.events {
		if event.Ts.Before(start) || event.Ts.After(end) {
			continue
		}
		events = append(events, event)
		if len(events) == limit {
			break
		}
	}
	return events, nil
}

func (s *stubAttentionStore) GetAttentionEventsAsOfPage(start, end time.Time, limit int, head int64, before *state.StoredAttentionEvent) ([]state.StoredAttentionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var page []state.StoredAttentionEvent
	for _, event := range s.events {
		if event.Cursor > head || event.Ts.Before(start) || event.Ts.After(end) {
			continue
		}
		if before != nil && (event.Ts.After(before.Ts) || (event.Ts.Equal(before.Ts) && event.Cursor >= before.Cursor)) {
			continue
		}
		page = append(page, event)
	}
	sort.Slice(page, func(i, j int) bool {
		if page[i].Ts.Equal(page[j].Ts) {
			return page[i].Cursor > page[j].Cursor
		}
		return page[i].Ts.After(page[j].Ts)
	})
	return page[:min(len(page), limit)], nil
}

func (s *stubAttentionStore) GetAttentionItemStatesForCursors(cursors []int64) (map[int64]state.AttentionItemState, error) {
	return map[int64]state.AttentionItemState{}, nil
}

func (s *stubAttentionStore) GetAttentionReplayWindow() (state.AttentionReplayWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replayWindowCalls++
	if s.replayWindowCalls == s.appendOnReplayWindowCall {
		cursor := int64(len(s.events) + 1)
		s.events = append(s.events, state.StoredAttentionEvent{
			Cursor:        cursor,
			Ts:            time.Now().UTC(),
			SessionName:   "proj",
			Category:      string(EventCategorySystem),
			EventType:     string(EventTypeSystemHealthChange),
			Source:        "race_test",
			Actionability: state.ActionabilityBackground,
			Severity:      state.SeverityInfo,
			Summary:       "appended between digest stats and replay",
			DedupCount:    1,
		})
	}

	window := state.AttentionReplayWindow{
		EventCount: len(s.events),
	}
	if len(s.events) > 0 {
		window.OldestCursor = s.events[0].Cursor
		window.NewestCursor = s.events[len(s.events)-1].Cursor
	}
	return window, nil
}

func (s *stubAttentionStore) GetLatestEventCursor() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.events) == 0 {
		return 0, nil
	}
	return s.events[len(s.events)-1].Cursor, nil
}

func (s *stubAttentionStore) GetEventsForIncident(incidentID string, limit int) ([]state.StoredAttentionEvent, error) {
	return []state.StoredAttentionEvent{}, nil
}

func (s *stubAttentionStore) GetIncident(id string) (*state.Incident, error) {
	return nil, nil
}

func (s *stubAttentionStore) GCExpiredEvents() (int64, error) {
	return 0, nil
}

// =============================================================================
// Event Builder Tests
// =============================================================================

func TestAttentionSignal_ContextHotThresholdBoundary(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		usagePercent      float64
		wantActionability Actionability
	}{
		{
			name:              "below threshold stays interesting",
			usagePercent:      89.9,
			wantActionability: ActionabilityInteresting,
		},
		{
			name:              "at threshold becomes action required",
			usagePercent:      90.0,
			wantActionability: ActionabilityActionRequired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event := NewContextPressureAttentionEvent("proj", tmux.Pane{ID: "%1", Index: 1, Title: "proj__cc_1"}, tt.usagePercent, 75)
			t.Logf("usage=%.1f signal=%v reason=%v actionability=%q next_actions=%v", tt.usagePercent, event.Details["signal"], event.Details["signal_reason"], event.Actionability, event.NextActions)

			if event.Details["signal"] != attentionSignalContextHot {
				t.Fatalf("signal = %#v, want %q", event.Details["signal"], attentionSignalContextHot)
			}
			if event.Actionability != tt.wantActionability {
				t.Fatalf("actionability = %q, want %q", event.Actionability, tt.wantActionability)
			}
			if len(event.NextActions) != 1 || event.NextActions[0].Action != "robot-context" {
				t.Fatalf("next_actions = %v, want single robot-context action", event.NextActions)
			}
		})
	}
}

// The monitor publishes context pressure every minute with a ten-minute dedup
// window. A repeat in the same band is suppressed, but crossing into the
// action band must surface at once, not wait out the window.
func TestPublishContextPressureSurfacesEscalationDespiteDedup(t *testing.T) {
	feed := newTestAttentionFeed(t)
	usage := 80.0
	oldUsage := contextPressureUsage
	contextPressureUsage = func(string, []tmux.Pane) map[string]float64 {
		return map[string]float64{"%1": usage}
	}
	t.Cleanup(func() { contextPressureUsage = oldUsage })
	panes := []tmux.Pane{{ID: "%1", Index: 1, Title: "proj__cc_1"}}

	if got := feed.PublishContextPressure("proj", panes, 75); len(got) != 1 || got[0].Actionability != ActionabilityInteresting {
		t.Fatalf("first warning = %+v, want one interesting event", got)
	}
	if got := feed.PublishContextPressure("proj", panes, 75); len(got) != 0 {
		t.Fatalf("repeat in the warning band = %+v, want it deduplicated", got)
	}
	usage = 95
	got := feed.PublishContextPressure("proj", panes, 75)
	if len(got) != 1 || got[0].Actionability != ActionabilityActionRequired {
		t.Fatalf("escalation to %.0f%% = %+v, want one action_required event now", usage, got)
	}
}

func TestAttentionSignal_DoesNotPromotePaneOutput(t *testing.T) {
	t.Parallel()
	event := annotateAttentionSignal(AttentionEvent{
		Session:       "proj",
		Pane:          5,
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "agent output detected in proj pane 5",
		Details:       map[string]any{"line_count": 12},
	})
	t.Logf("pane output summary=%q actionability=%q details=%v", event.Summary, event.Actionability, event.Details)

	if _, ok := event.Details["signal"]; ok {
		t.Fatalf("pane output should not derive a first-class signal: %v", event.Details)
	}
	if event.Actionability != ActionabilityInteresting {
		t.Fatalf("pane output actionability = %q, want %q", event.Actionability, ActionabilityInteresting)
	}
}

// The resilience monitor's rate-limit webhook event is the live rate-limit
// producer; it must carry the rate_limited signal.
func TestAttentionSignal_RateLimitedFromMonitorWebhook(t *testing.T) {
	t.Parallel()
	event, ok := NewBusAttentionEvent(ntmevents.NewWebhookEvent(ntmevents.WebhookAgentRateLimit, "proj", "%2", "codex",
		"Agent codex rate limited", map[string]string{"wait_seconds": "60"}))
	if !ok {
		t.Fatal("rate-limit webhook event did not normalize")
	}
	t.Logf("rate limit signal=%v details=%v", event.Details["signal"], event.Details)

	if event.Details["signal"] != attentionSignalRateLimited {
		t.Fatalf("rate limit signal = %#v, want %q", event.Details["signal"], attentionSignalRateLimited)
	}
	if event.Actionability != ActionabilityActionRequired {
		t.Fatalf("rate limit actionability = %q, want %q", event.Actionability, ActionabilityActionRequired)
	}
}

func TestAttentionSignal_AlertInfoPreservesSeverity(t *testing.T) {
	t.Parallel()
	event := annotateAttentionSignal(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertInfo,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "background sync complete",
	})
	t.Logf("alert info signal=%v severity=%q actionability=%q next_actions=%v", event.Details["signal"], event.Severity, event.Actionability, event.NextActions)

	if event.Details["signal"] != attentionSignalAlertRaised {
		t.Fatalf("signal = %#v, want %q", event.Details["signal"], attentionSignalAlertRaised)
	}
	if event.Severity != SeverityInfo {
		t.Fatalf("severity = %q, want %q", event.Severity, SeverityInfo)
	}
	if event.Actionability != ActionabilityInteresting {
		t.Fatalf("actionability = %q, want %q", event.Actionability, ActionabilityInteresting)
	}
	if len(event.NextActions) != 1 || event.NextActions[0].Action != "robot-status" {
		t.Fatalf("next_actions = %v, want single robot-status action", event.NextActions)
	}
}

func TestBuildAttentionDigest_CoalescesPaneOutputBursts(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		digestTestEvent(1, EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update 1"),
		digestTestEvent(2, EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update 2"),
		digestTestEvent(3, EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update 3"),
		digestTestEvent(4, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, "agent became idle"),
	}

	opts := DefaultAttentionDigestOptions()
	opts.IncludeTrace = true
	opts.ActionRequiredLimit = 5
	opts.InterestingLimit = 5
	opts.BackgroundLimit = 5

	digest := BuildAttentionDigest(events, 0, 4, opts)
	t.Logf("digest summary=%q suppressed=%+v trace=%+v", digest.Summary, digest.Suppressed, digest.Trace)

	if len(digest.Buckets.Interesting) != 2 {
		t.Fatalf("interesting bucket len = %d, want 2", len(digest.Buckets.Interesting))
	}

	var burst *AttentionDigestItem
	for i := range digest.Buckets.Interesting {
		if digest.Buckets.Interesting[i].Event.Type == EventTypePaneOutput {
			burst = &digest.Buckets.Interesting[i]
			break
		}
	}
	if burst == nil {
		t.Fatal("expected pane output burst item in interesting bucket")
	}
	if burst.SourceEventCount != 3 {
		t.Fatalf("burst.SourceEventCount = %d, want 3", burst.SourceEventCount)
	}
	if burst.SuppressedCount != 2 {
		t.Fatalf("burst.SuppressedCount = %d, want 2", burst.SuppressedCount)
	}
	if burst.SuppressionReason != attentionDigestSuppressionPaneOutputBurst {
		t.Fatalf("burst.SuppressionReason = %q, want %q", burst.SuppressionReason, attentionDigestSuppressionPaneOutputBurst)
	}
	if burst.Event.Summary != "3 output updates in proj pane 2" {
		t.Fatalf("burst summary = %q, want %q", burst.Event.Summary, "3 output updates in proj pane 2")
	}
	if digest.Suppressed.Total != 2 {
		t.Fatalf("suppressed total = %d, want 2", digest.Suppressed.Total)
	}
	if digest.Suppressed.ByReason[attentionDigestSuppressionPaneOutputBurst] != 2 {
		t.Fatalf("pane output suppression count = %d, want 2", digest.Suppressed.ByReason[attentionDigestSuppressionPaneOutputBurst])
	}

	hasCoalesced := false
	hasSuppressed := false
	for _, decision := range digest.Trace {
		if decision.Decision == "coalesced" {
			hasCoalesced = true
		}
		if decision.Decision == "suppressed" && decision.Reason == attentionDigestSuppressionPaneOutputBurst {
			hasSuppressed = true
		}
	}
	if !hasCoalesced || !hasSuppressed {
		t.Fatalf("trace missing coalesced/suppressed pane output decisions: %+v", digest.Trace)
	}
}

func TestBuildAttentionDigest_SuppressesLifecycleNoiseAndDuplicateAlerts(t *testing.T) {
	t.Parallel()
	attached := digestTestEvent(1, EventCategorySession, EventTypeSessionAttached, ActionabilityInteresting, SeverityInfo, "session attached")
	attached.Pane = 0
	delete(attached.Details, "pane_ref")

	resized := digestTestEvent(2, EventCategoryPane, EventTypePaneResized, ActionabilityBackground, SeverityInfo, "pane resized")
	dupAlert1 := digestTestEvent(3, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "quota at 85%")
	dupAlert2 := digestTestEvent(4, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "quota at 85%")
	background := digestTestEvent(5, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, "checkpoint created")
	background.Pane = 0
	delete(background.Details, "pane_ref")

	opts := DefaultAttentionDigestOptions()
	opts.IncludeTrace = true
	opts.ActionRequiredLimit = 5
	opts.InterestingLimit = 5
	opts.BackgroundLimit = 5

	digest := BuildAttentionDigest([]AttentionEvent{attached, resized, dupAlert1, dupAlert2, background}, 0, 5, opts)
	t.Logf("digest summary=%q suppressed=%+v trace=%+v", digest.Summary, digest.Suppressed, digest.Trace)

	if len(digest.Buckets.ActionRequired) != 1 {
		t.Fatalf("action_required bucket len = %d, want 1", len(digest.Buckets.ActionRequired))
	}
	alert := digest.Buckets.ActionRequired[0]
	if alert.SourceEventCount != 2 || alert.SuppressedCount != 1 {
		t.Fatalf("duplicate alert item = %+v, want source=2 suppressed=1", alert)
	}
	if alert.SuppressionReason != attentionDigestSuppressionDuplicateAlert {
		t.Fatalf("duplicate alert reason = %q, want %q", alert.SuppressionReason, attentionDigestSuppressionDuplicateAlert)
	}
	if len(digest.Buckets.Background) != 1 {
		t.Fatalf("background bucket len = %d, want 1", len(digest.Buckets.Background))
	}
	if digest.Suppressed.Total != 3 {
		t.Fatalf("suppressed total = %d, want 3", digest.Suppressed.Total)
	}
	if digest.Suppressed.ByReason[attentionDigestSuppressionLifecycleNoise] != 2 {
		t.Fatalf("lifecycle suppression count = %d, want 2", digest.Suppressed.ByReason[attentionDigestSuppressionLifecycleNoise])
	}
	if digest.Suppressed.ByReason[attentionDigestSuppressionDuplicateAlert] != 1 {
		t.Fatalf("duplicate alert suppression count = %d, want 1", digest.Suppressed.ByReason[attentionDigestSuppressionDuplicateAlert])
	}
}

func TestBuildAttentionDigest_PrefersRecurringResurfacedItemsWhenBucketLimited(t *testing.T) {
	t.Parallel()
	recurring := digestTestEvent(1, EventCategoryAlert, EventTypeAlertWarning, ActionabilityInteresting, SeverityInfo, "quota still high")
	recurring.Details[attentionDetailResurfaced] = true
	recurring.Details[attentionDetailResurfaceReason] = attentionResurfaceReasonCooldownExpired
	recurring.Details[attentionDetailCooldownSuppressedCount] = 3
	recurring.Details[attentionDetailCooldownWindowMS] = (2 * time.Minute).Milliseconds()

	oneOff := digestTestEvent(2, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, "agent became idle")

	opts := DefaultAttentionDigestOptions()
	opts.IncludeTrace = true
	opts.ActionRequiredLimit = 5
	opts.InterestingLimit = 1
	opts.BackgroundLimit = 5

	digest := BuildAttentionDigest([]AttentionEvent{recurring, oneOff}, 0, 2, opts)
	if len(digest.Buckets.Interesting) != 1 {
		t.Fatalf("interesting bucket len = %d, want 1", len(digest.Buckets.Interesting))
	}
	if got := digest.Buckets.Interesting[0].Event.Summary; got != recurring.Summary {
		t.Fatalf("top interesting summary = %q, want %q", got, recurring.Summary)
	}
}

func TestAttentionFeed_DigestPreservesCursorBoundariesAndImportantSignals(t *testing.T) {
	t.Parallel()
	feed := newTestAttentionFeed(t)

	feed.Append(digestTestEvent(0, EventCategorySystem, EventType(DefaultTransportLiveness.HeartbeatType), ActionabilityBackground, SeverityDebug, "Heartbeat"))
	feed.Append(digestTestEvent(0, EventCategoryPane, EventTypePaneOutput, ActionabilityBackground, SeverityInfo, "output update 1"))
	feed.Append(digestTestEvent(0, EventCategoryPane, EventTypePaneOutput, ActionabilityBackground, SeverityInfo, "output update 2"))
	feed.Append(digestTestEvent(0, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "quota at 92%"))
	feed.Append(digestTestEvent(0, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, "agent became idle"))

	opts := DefaultAttentionDigestOptions()
	opts.IncludeTrace = true
	opts.MinSeverity = SeverityDebug
	opts.ActionRequiredLimit = 1
	opts.InterestingLimit = 1
	opts.BackgroundLimit = 1

	digest, err := feed.Digest(0, opts)
	if err != nil {
		t.Fatalf("Digest error: %v", err)
	}
	t.Logf("digest summary=%q cursor_start=%d cursor_end=%d suppressed=%+v trace=%+v", digest.Summary, digest.CursorStart, digest.CursorEnd, digest.Suppressed, digest.Trace)

	if digest.CursorStart != 1 {
		t.Fatalf("CursorStart = %d, want 1", digest.CursorStart)
	}
	if digest.CursorEnd != 5 {
		t.Fatalf("CursorEnd = %d, want 5", digest.CursorEnd)
	}
	if len(digest.Buckets.ActionRequired) != 1 {
		t.Fatalf("action_required bucket len = %d, want 1", len(digest.Buckets.ActionRequired))
	}
	if digest.Buckets.ActionRequired[0].Event.Summary != "quota at 92%" {
		t.Fatalf("action_required summary = %q, want %q", digest.Buckets.ActionRequired[0].Event.Summary, "quota at 92%")
	}
	if !strings.HasPrefix(digest.Summary, "quota at 92%") {
		t.Fatalf("summary = %q, want prefix %q", digest.Summary, "quota at 92%")
	}
	if digest.Suppressed.Total < 2 {
		t.Fatalf("suppressed total = %d, want at least 2", digest.Suppressed.Total)
	}
}

func TestBuildAttentionDigest_HonorsExplicitZeroBackgroundLimit(t *testing.T) {
	t.Parallel()
	background := digestTestEvent(1, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, "background work")
	interesting := digestTestEvent(2, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, "agent is waiting")

	digest := BuildAttentionDigest([]AttentionEvent{background, interesting}, 0, 2, AttentionDigestOptions{
		MinSeverity:         SeverityInfo,
		MinActionability:    ActionabilityBackground,
		ActionRequiredLimit: 1,
		InterestingLimit:    1,
		BackgroundLimit:     0,
		BackgroundLimitSet:  true,
	})
	if len(digest.Buckets.Background) != 0 {
		t.Fatalf("background bucket = %#v, want no items", digest.Buckets.Background)
	}
	if len(digest.Buckets.Interesting) != 1 {
		t.Fatalf("interesting bucket = %#v, want one item", digest.Buckets.Interesting)
	}
}

func TestAttentionFeed_DigestCursorEndDoesNotSkipConcurrentAppend(t *testing.T) {
	t.Parallel()
	store := newStubAttentionStore()
	store.seed("existing event")
	store.appendOnReplayWindowCall = 2
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	digest, err := feed.Digest(0, DefaultAttentionDigestOptions())
	if err != nil {
		t.Fatalf("Digest error: %v", err)
	}
	if digest.EventCount != 1 {
		t.Fatalf("EventCount = %d, want 1", digest.EventCount)
	}
	if digest.CursorEnd != 1 {
		t.Fatalf("CursorEnd = %d, want 1 so the concurrent event remains replayable", digest.CursorEnd)
	}

	next, err := feed.Digest(digest.CursorEnd, DefaultAttentionDigestOptions())
	if err != nil {
		t.Fatalf("next Digest error: %v", err)
	}
	if next.EventCount != 1 || next.CursorEnd != 2 {
		t.Fatalf("next digest = %#v, want one event ending at cursor 2", next)
	}
}

func TestBuildAttentionDigest_SummaryStableAndBucketAssignment(t *testing.T) {
	t.Parallel()
	heartbeat := digestTestEvent(1, EventCategorySystem, EventType(DefaultTransportLiveness.HeartbeatType), ActionabilityBackground, SeverityDebug, "Heartbeat")
	heartbeat.Pane = 0
	delete(heartbeat.Details, "pane_ref")

	alert := digestTestEvent(2, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "quota at 92%")
	bead := digestTestEvent(3, EventCategoryBead, EventTypeBeadUpdated, ActionabilityInteresting, SeverityInfo, "bead ready")
	output1 := digestTestEvent(4, EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update 1")
	output2 := digestTestEvent(5, EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update 2")
	background := digestTestEvent(6, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, "checkpoint created")
	background.Pane = 0
	delete(background.Details, "pane_ref")

	opts := DefaultAttentionDigestOptions()
	opts.MinSeverity = SeverityDebug
	opts.ActionRequiredLimit = 15
	opts.InterestingLimit = 15
	opts.BackgroundLimit = 15

	digest := BuildAttentionDigest([]AttentionEvent{heartbeat, alert, bead, output1, output2, background}, 0, 6, opts)
	t.Logf("digest summary=%q buckets=%+v suppressed=%+v", digest.Summary, digest.Buckets, digest.Suppressed)

	if digest.CursorStart != 1 {
		t.Fatalf("CursorStart = %d, want 1", digest.CursorStart)
	}
	if digest.CursorEnd != 6 {
		t.Fatalf("CursorEnd = %d, want 6", digest.CursorEnd)
	}
	if digest.PeriodStart != heartbeat.Ts {
		t.Fatalf("PeriodStart = %q, want %q", digest.PeriodStart, heartbeat.Ts)
	}
	if digest.PeriodEnd != background.Ts {
		t.Fatalf("PeriodEnd = %q, want %q", digest.PeriodEnd, background.Ts)
	}
	if len(digest.Buckets.ActionRequired) != 1 || len(digest.Buckets.Interesting) != 2 || len(digest.Buckets.Background) != 1 {
		t.Fatalf("bucket sizes = action_required:%d interesting:%d background:%d, want 1/2/1",
			len(digest.Buckets.ActionRequired), len(digest.Buckets.Interesting), len(digest.Buckets.Background))
	}

	wantSummary := "quota at 92%; 1 action_required, 2 interesting, 1 background; 2 suppressed from 6 events"
	if digest.Summary != wantSummary {
		t.Fatalf("summary = %q, want %q", digest.Summary, wantSummary)
	}
}

func TestBuildAttentionDigest_PrioritizedQueueMergesBuckets(t *testing.T) {
	t.Parallel()
	// Create events across all three actionability levels
	action1 := digestTestEvent(1, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityError, "critical alert 1")
	action2 := digestTestEvent(2, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "critical alert 2")
	interesting1 := digestTestEvent(3, EventCategoryBead, EventTypeBeadUpdated, ActionabilityInteresting, SeverityInfo, "bead ready")
	interesting2 := digestTestEvent(4, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, "agent idle")
	background1 := digestTestEvent(5, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, "health check")
	background2 := digestTestEvent(6, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityDebug, "metric update")

	opts := DefaultAttentionDigestOptions()
	opts.ActionRequiredLimit = 15
	opts.InterestingLimit = 15
	opts.BackgroundLimit = 15
	opts.MinSeverity = SeverityDebug

	digest := BuildAttentionDigest([]AttentionEvent{action1, action2, interesting1, interesting2, background1, background2}, 0, 6, opts)

	// Verify buckets are populated as expected
	if len(digest.Buckets.ActionRequired) != 2 {
		t.Fatalf("ActionRequired = %d, want 2", len(digest.Buckets.ActionRequired))
	}
	if len(digest.Buckets.Interesting) != 2 {
		t.Fatalf("Interesting = %d, want 2", len(digest.Buckets.Interesting))
	}
	if len(digest.Buckets.Background) != 2 {
		t.Fatalf("Background = %d, want 2", len(digest.Buckets.Background))
	}

	// Verify PrioritizedQueue merges all buckets in order
	if len(digest.PrioritizedQueue) != 6 {
		t.Fatalf("PrioritizedQueue = %d, want 6", len(digest.PrioritizedQueue))
	}

	// First two should be action_required
	if digest.PrioritizedQueue[0].Event.Actionability != ActionabilityActionRequired {
		t.Errorf("PrioritizedQueue[0] actionability = %s, want action_required", digest.PrioritizedQueue[0].Event.Actionability)
	}
	if digest.PrioritizedQueue[1].Event.Actionability != ActionabilityActionRequired {
		t.Errorf("PrioritizedQueue[1] actionability = %s, want action_required", digest.PrioritizedQueue[1].Event.Actionability)
	}

	// Next two should be interesting
	if digest.PrioritizedQueue[2].Event.Actionability != ActionabilityInteresting {
		t.Errorf("PrioritizedQueue[2] actionability = %s, want interesting", digest.PrioritizedQueue[2].Event.Actionability)
	}
	if digest.PrioritizedQueue[3].Event.Actionability != ActionabilityInteresting {
		t.Errorf("PrioritizedQueue[3] actionability = %s, want interesting", digest.PrioritizedQueue[3].Event.Actionability)
	}

	// Last two should be background
	if digest.PrioritizedQueue[4].Event.Actionability != ActionabilityBackground {
		t.Errorf("PrioritizedQueue[4] actionability = %s, want background", digest.PrioritizedQueue[4].Event.Actionability)
	}
	if digest.PrioritizedQueue[5].Event.Actionability != ActionabilityBackground {
		t.Errorf("PrioritizedQueue[5] actionability = %s, want background", digest.PrioritizedQueue[5].Event.Actionability)
	}
}

func TestBuildAttentionDigest_PrioritizedQueueCapsAtLimit(t *testing.T) {
	t.Parallel()
	// Create more events than the cap (10)
	events := make([]AttentionEvent, 15)
	for i := 0; i < 15; i++ {
		events[i] = digestTestEvent(int64(i+1), EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, fmt.Sprintf("alert %d", i+2))
	}

	opts := DefaultAttentionDigestOptions()
	opts.ActionRequiredLimit = 15 // Allow all in bucket

	digest := BuildAttentionDigest(events, 0, 15, opts)

	// Buckets should have all 15
	if len(digest.Buckets.ActionRequired) != 15 {
		t.Fatalf("ActionRequired = %d, want 15", len(digest.Buckets.ActionRequired))
	}

	// PrioritizedQueue should be capped at 10
	if len(digest.PrioritizedQueue) != 10 {
		t.Fatalf("PrioritizedQueue = %d, want 10 (capped)", len(digest.PrioritizedQueue))
	}
}

func TestBuildAttentionDigest_PrioritizedQueueEmptyWhenNoBuckets(t *testing.T) {
	t.Parallel()
	opts := DefaultAttentionDigestOptions()
	digest := BuildAttentionDigest([]AttentionEvent{}, 0, 0, opts)

	if digest.PrioritizedQueue != nil {
		t.Fatalf("PrioritizedQueue = %v, want nil for empty digest", digest.PrioritizedQueue)
	}
}

// =============================================================================
// JSON Serialization Tests
// =============================================================================

func TestAttentionEvent_JSONSerialization(t *testing.T) {
	t.Parallel()
	event := AttentionEvent{
		Cursor:        42,
		Ts:            "2026-03-20T10:00:00Z",
		Session:       "myproject",
		Pane:          2,
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Source:        "test",
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "Test event",
		Details: map[string]any{
			"key": "value",
		},
		NextActions: []NextAction{
			{Action: "robot-tail", Args: "--robot-tail=myproject --panes=2 --lines=50", Reason: "Check output"},
		},
	}

	// Serialize
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal error: %v", err)
	}

	// Deserialize
	var decoded AttentionEvent
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}

	// Verify fields
	if decoded.Cursor != 42 {
		t.Errorf("Cursor = %d, want 42", decoded.Cursor)
	}
	if decoded.Session != "myproject" {
		t.Errorf("Session = %q, want %q", decoded.Session, "myproject")
	}
	if decoded.Category != EventCategoryAgent {
		t.Errorf("Category = %q, want %q", decoded.Category, EventCategoryAgent)
	}
}

func TestCursorExpiredDetails_JSONSerialization(t *testing.T) {
	t.Parallel()
	details := CursorExpiredDetails{
		RequestedCursor: 42,
		EarliestCursor:  100,
		RetentionPeriod: "1h",
		ResyncCommand:   "ntm --robot-snapshot",
	}

	data, err := json.Marshal(details)
	if err != nil {
		t.Fatalf("Marshal error: %v", err)
	}

	var decoded CursorExpiredDetails
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}

	if decoded.RequestedCursor != 42 {
		t.Errorf("RequestedCursor = %d, want 42", decoded.RequestedCursor)
	}
	if decoded.ResyncCommand != "ntm --robot-snapshot" {
		t.Errorf("ResyncCommand = %q, want %q", decoded.ResyncCommand, "ntm --robot-snapshot")
	}
}

// =============================================================================
// Benchmark Tests
// =============================================================================

func BenchmarkCursorAllocator_Next(b *testing.B) {
	alloc := NewCursorAllocator()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		alloc.Next()
	}
}

func BenchmarkCursorAllocator_NextParallel(b *testing.B) {
	alloc := NewCursorAllocator()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			alloc.Next()
		}
	})
}

func BenchmarkAttentionJournal_Append(b *testing.B) {
	journal := NewAttentionJournal(10000, time.Hour)
	event := AttentionEvent{Summary: "Benchmark event"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		event.Cursor = int64(i + 1)
		journal.Append(event)
	}
}

func BenchmarkAttentionJournal_Replay(b *testing.B) {
	journal := NewAttentionJournal(10000, time.Hour)
	// Pre-fill journal
	for i := int64(1); i <= 1000; i++ {
		journal.Append(AttentionEvent{Cursor: i, Summary: "Event"})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		journal.Replay(500, 100)
	}
}

func BenchmarkAttentionFeed_Append(b *testing.B) {
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       100000,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	event := AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Source:        "test",
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "Benchmark event",
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		feed.Append(event)
	}
}

// =============================================================================
// Conflict Event Tests (br-vdfjr)
// =============================================================================

// File conflicts reach the feed as work-coordination problems from the
// projection refresh; the guidance must point at the session diff and use no
// stale --session/--file argument forms.
func TestNormalizedCoordinationProblemEvent_FileConflict(t *testing.T) {
	t.Parallel()
	att, ok := normalizedCoordinationProblemEvent(time.Date(2026, 3, 22, 19, 45, 0, 0, time.UTC), "myproject", adapters.CoordinationProblem{
		Kind:     "file_conflict",
		Severity: "warning",
		Summary:  "cmd/main.go edited by BlueLake and GreenCastle",
		Agents:   []string{"GreenCastle", "BlueLake"},
		Paths:    []string{"cmd/main.go"},
	})
	if !ok {
		t.Fatal("file_conflict problem should normalize")
	}
	if att.Category != EventCategoryFile || att.Type != EventTypeFileConflict {
		t.Fatalf("category/type = %q/%q, want %q/%q", att.Category, att.Type, EventCategoryFile, EventTypeFileConflict)
	}
	if att.Actionability != ActionabilityActionRequired {
		t.Fatalf("Actionability = %q, want %q", att.Actionability, ActionabilityActionRequired)
	}
	if att.Details["signal"] != attentionSignalFileConflict {
		t.Fatalf("signal = %v, want %q", att.Details["signal"], attentionSignalFileConflict)
	}
	if len(att.NextActions) != 1 || att.NextActions[0].Action != "robot-diff" || att.NextActions[0].Args != "--robot-diff=myproject" {
		t.Fatalf("NextActions = %+v, want a single --robot-diff=myproject action", att.NextActions)
	}
	if strings.Contains(att.NextActions[0].Args, "--session=") || strings.Contains(att.NextActions[0].Args, "--file=") {
		t.Fatalf("NextAction args use a stale form: %q", att.NextActions[0].Args)
	}
}

func BenchmarkBuildAttentionDigest_Burst(b *testing.B) {
	events := make([]AttentionEvent, 0, 4096)
	for i := 0; i < 4000; i++ {
		event := digestTestEvent(int64(i+1), EventCategoryPane, EventTypePaneOutput, ActionabilityInteresting, SeverityInfo, "output update")
		events = append(events, event)
	}
	events = append(events, digestTestEvent(4001, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "quota at 92%"))

	opts := DefaultAttentionDigestOptions()
	opts.ActionRequiredLimit = 5
	opts.InterestingLimit = 5
	opts.BackgroundLimit = 5

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = BuildAttentionDigest(events, 0, 4001, opts)
	}
}

// =============================================================================
// EventsOptions / filterEventsForRobot Tests (br-kpvhy)
// =============================================================================

func TestFilterEventsForRobot_NoFilters(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane, Actionability: ActionabilityInteresting, Severity: SeverityInfo},
		{Cursor: 2, Session: "other", Category: EventCategoryAlert, Actionability: ActionabilityActionRequired, Severity: SeverityWarning},
	}

	opts := EventsOptions{} // No filters
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 2 {
		t.Errorf("expected 2 events with no filters, got %d", len(result))
	}
}

func TestFilterEventsForRobot_SessionFilter(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane},
		{Cursor: 2, Session: "other", Category: EventCategoryAlert},
		{Cursor: 3, Session: "proj", Category: EventCategorySystem},
	}

	opts := EventsOptions{Session: "proj"}
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 2 {
		t.Errorf("expected 2 events for session 'proj', got %d", len(result))
	}
	for _, ev := range result {
		if ev.Session != "proj" {
			t.Errorf("expected session 'proj', got %q", ev.Session)
		}
	}
}

func TestFilterEventsForRobot_CategoryFilter(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane},
		{Cursor: 2, Session: "proj", Category: EventCategoryAlert},
		{Cursor: 3, Session: "other", Category: EventCategoryPane},
		{Cursor: 4, Session: "proj", Category: EventCategoryPane},
	}

	opts := EventsOptions{CategoryFilter: []string{string(EventCategoryPane)}}
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 3 {
		t.Errorf("expected 3 pane events, got %d", len(result))
	}
	for _, ev := range result {
		if ev.Category != EventCategoryPane {
			t.Errorf("expected category 'pane', got %q", ev.Category)
		}
	}
}

func TestFilterEventsForRobot_ActionabilityFilter(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane, Actionability: ActionabilityActionRequired},
		{Cursor: 2, Session: "proj", Category: EventCategoryAlert, Actionability: ActionabilityActionRequired},
		{Cursor: 3, Session: "other", Category: EventCategoryPane, Actionability: ActionabilityActionRequired},
		{Cursor: 4, Session: "proj", Category: EventCategoryPane, Actionability: ActionabilityActionRequired},
	}

	opts := EventsOptions{
		Session:             "proj",
		CategoryFilter:      []string{string(EventCategoryPane)},
		ActionabilityFilter: []string{string(ActionabilityActionRequired)},
	}
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 2 {
		t.Errorf("expected 2 action_required events, got %d", len(result))
	}
	for _, ev := range result {
		if ev.Actionability != ActionabilityActionRequired {
			t.Errorf("expected actionability 'action_required', got %q", ev.Actionability)
		}
	}
}

func TestFilterEventsForRobot_SeverityFilter(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane, Actionability: ActionabilityActionRequired, Severity: SeverityInfo},
		{Cursor: 2, Session: "proj", Category: EventCategoryAlert, Actionability: ActionabilityActionRequired, Severity: SeverityWarning},
		{Cursor: 3, Session: "other", Category: EventCategoryPane, Actionability: ActionabilityActionRequired, Severity: SeverityInfo},
		{Cursor: 4, Session: "proj", Category: EventCategoryPane, Actionability: ActionabilityActionRequired, Severity: SeverityWarning},
	}

	opts := EventsOptions{
		Session:             "proj",
		CategoryFilter:      []string{string(EventCategoryPane)},
		ActionabilityFilter: []string{string(ActionabilityActionRequired)},
		SeverityFilter:      []string{string(SeverityWarning), string(SeverityError)},
	}
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 1 {
		t.Errorf("expected 1 event matching all filters, got %d", len(result))
	}
	if len(result) > 0 {
		if result[0].Cursor != 4 {
			t.Errorf("expected cursor 4, got %d", result[0].Cursor)
		}
	}
}

func TestFilterEventsForRobot_MultipleCategoryValues(t *testing.T) {
	t.Parallel()
	events := []AttentionEvent{
		{Cursor: 1, Session: "proj", Category: EventCategoryPane},
		{Cursor: 2, Session: "proj", Category: EventCategoryAlert},
		{Cursor: 3, Session: "proj", Category: EventCategorySystem},
	}

	opts := EventsOptions{CategoryFilter: []string{string(EventCategoryPane), string(EventCategoryAlert)}}
	result, err := filterEventsForRobot(events, opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 2 {
		t.Errorf("expected 2 events (pane or alert), got %d", len(result))
	}
}

func TestToStringSetForEvents_Empty(t *testing.T) {
	t.Parallel()
	result := toStringSetForEvents(nil)
	if result != nil {
		t.Errorf("expected nil for empty input, got %v", result)
	}

	result = toStringSetForEvents([]string{})
	if result != nil {
		t.Errorf("expected nil for empty slice, got %v", result)
	}
}

func TestToStringSetForEvents_Values(t *testing.T) {
	t.Parallel()
	input := []string{"a", "b", "c"}
	result := toStringSetForEvents(input)

	if len(result) != 3 {
		t.Errorf("expected 3 items, got %d", len(result))
	}
	for _, v := range input {
		if !result[v] {
			t.Errorf("expected %q in set", v)
		}
	}
}

func TestEventsOptions_Fields(t *testing.T) {
	t.Parallel()
	// Verify the EventsOptions struct has expected fields
	opts := EventsOptions{
		SinceCursor:         100,
		Limit:               50,
		Session:             "test",
		CategoryFilter:      []string{"pane"},
		ActionabilityFilter: []string{"action_required"},
		SeverityFilter:      []string{"warning"},
	}

	if opts.SinceCursor != 100 {
		t.Errorf("expected SinceCursor 100, got %d", opts.SinceCursor)
	}
	if opts.Limit != 50 {
		t.Errorf("expected Limit 50, got %d", opts.Limit)
	}
	if opts.Session != "test" {
		t.Errorf("expected Session 'test', got %q", opts.Session)
	}
}

// =============================================================================
// DigestOptions / DigestResponse Tests (br-6tzh9)
// =============================================================================

func TestDigestOptions_Fields(t *testing.T) {
	t.Parallel()

	opts := DigestOptions{
		SinceCursor:         100,
		Session:             "test",
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
		IncludeTrace:        true,
	}

	if opts.SinceCursor != 100 {
		t.Errorf("expected SinceCursor 100, got %d", opts.SinceCursor)
	}
	if opts.Session != "test" {
		t.Errorf("expected Session 'test', got %q", opts.Session)
	}
	if opts.ActionRequiredLimit != 5 {
		t.Errorf("expected ActionRequiredLimit 5, got %d", opts.ActionRequiredLimit)
	}
	if opts.InterestingLimit != 4 {
		t.Errorf("expected InterestingLimit 4, got %d", opts.InterestingLimit)
	}
	if opts.BackgroundLimit != 3 {
		t.Errorf("expected BackgroundLimit 3, got %d", opts.BackgroundLimit)
	}
	if !opts.IncludeTrace {
		t.Error("expected IncludeTrace to be true")
	}
}

func TestDigestResponse_EmptyFeed(t *testing.T) {

	feed := newTestAttentionFeed(t)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(nil)

	opts := DigestOptions{
		SinceCursor: 0,
	}

	// Build digest directly using feed.Digest
	digestOpts := AttentionDigestOptions{
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
	}
	digest, err := feed.Digest(opts.SinceCursor, digestOpts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if digest.EventCount != 0 {
		t.Errorf("expected 0 events in empty feed, got %d", digest.EventCount)
	}
	if digest.CursorStart != 0 {
		t.Errorf("expected CursorStart 0, got %d", digest.CursorStart)
	}
	if digest.CursorEnd != 0 {
		t.Errorf("expected CursorEnd 0, got %d", digest.CursorEnd)
	}
	if len(digest.Buckets.ActionRequired) != 0 {
		t.Errorf("expected 0 action_required items, got %d", len(digest.Buckets.ActionRequired))
	}
	if len(digest.Buckets.Interesting) != 0 {
		t.Errorf("expected 0 interesting items, got %d", len(digest.Buckets.Interesting))
	}
}

func TestDigestResponse_WithEvents(t *testing.T) {

	feed := newTestAttentionFeed(t)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(nil)

	// Add some events
	now := time.Now()
	events := []AttentionEvent{
		{
			Ts:            now.Add(-3 * time.Minute).Format(time.RFC3339),
			Session:       "proj",
			Category:      EventCategoryPane,
			Type:          EventTypePaneOutput,
			Actionability: ActionabilityBackground,
			Severity:      SeverityInfo,
			Summary:       "Background output",
		},
		{
			Ts:            now.Add(-2 * time.Minute).Format(time.RFC3339),
			Session:       "proj",
			Pane:          1,
			Category:      EventCategoryAgent,
			Type:          EventTypeAgentError,
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityError,
			Summary:       "Agent error detected",
		},
		{
			Ts:            now.Add(-1 * time.Minute).Format(time.RFC3339),
			Session:       "proj",
			Pane:          2,
			Category:      EventCategoryAgent,
			Type:          EventTypeAgentStateChange,
			Actionability: ActionabilityInteresting,
			Severity:      SeverityInfo,
			Summary:       "Agent waiting for prompt",
		},
	}
	for _, ev := range events {
		feed.Append(ev)
	}

	// Build digest
	digestOpts := AttentionDigestOptions{
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
	}
	digest, err := feed.Digest(0, digestOpts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if digest.EventCount != 3 {
		t.Errorf("expected 3 events, got %d", digest.EventCount)
	}
	if digest.CursorStart < 1 {
		t.Errorf("expected CursorStart >= 1, got %d", digest.CursorStart)
	}
	if digest.CursorEnd < digest.CursorStart {
		t.Errorf("expected CursorEnd >= CursorStart, got start=%d end=%d",
			digest.CursorStart, digest.CursorEnd)
	}

	// Verify buckets contain expected items
	if len(digest.Buckets.ActionRequired) == 0 {
		t.Error("expected at least one action_required item")
	}
	if len(digest.Buckets.Interesting) == 0 {
		t.Error("expected at least one interesting item")
	}
}

func TestDigestResponse_CursorChaining(t *testing.T) {

	feed := newTestAttentionFeed(t)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(nil)

	now := time.Now()

	// First batch
	feed.Append(AttentionEvent{
		Ts:            now.Add(-10 * time.Minute).Format(time.RFC3339),
		Session:       "proj",
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "First batch event",
	})

	digestOpts := AttentionDigestOptions{
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
	}

	// First digest
	digest1, err := feed.Digest(0, digestOpts)
	if err != nil {
		t.Fatalf("first digest error: %v", err)
	}
	if digest1.EventCount != 1 {
		t.Errorf("expected 1 event in first digest, got %d", digest1.EventCount)
	}

	// Add second batch after first digest
	feed.Append(AttentionEvent{
		Ts:            now.Add(-5 * time.Minute).Format(time.RFC3339),
		Session:       "proj",
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "Second batch event",
	})

	// Second digest from cursor_end of first
	digest2, err := feed.Digest(digest1.CursorEnd, digestOpts)
	if err != nil {
		t.Fatalf("second digest error: %v", err)
	}

	// Second digest should only have the new event
	if digest2.EventCount != 1 {
		t.Errorf("expected 1 event in second digest (cursor chaining), got %d", digest2.EventCount)
	}
	if digest2.CursorStart <= digest1.CursorEnd {
		t.Logf("cursor chaining: first.CursorEnd=%d second.CursorStart=%d",
			digest1.CursorEnd, digest2.CursorStart)
	}
}

func TestDigestResponse_SessionFilter(t *testing.T) {

	feed := newTestAttentionFeed(t)
	SetAttentionFeed(feed)
	defer SetAttentionFeed(nil)

	now := time.Now()

	// Add events from different sessions
	feed.Append(AttentionEvent{
		Ts:            now.Add(-2 * time.Minute).Format(time.RFC3339),
		Session:       "proj-a",
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "Event from proj-a",
	})
	feed.Append(AttentionEvent{
		Ts:            now.Add(-1 * time.Minute).Format(time.RFC3339),
		Session:       "proj-b",
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "Event from proj-b",
	})

	// Digest with session filter
	digestOpts := AttentionDigestOptions{
		Session:             "proj-a",
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
	}
	digest, err := feed.Digest(0, digestOpts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should only include events from proj-a
	if digest.EventCount != 1 {
		t.Errorf("expected 1 event for proj-a, got %d", digest.EventCount)
	}
}

// =============================================================================
// AttentionOptions / AttentionResponse Tests (br-t540i)
// =============================================================================

func TestAttentionOptions_Fields(t *testing.T) {
	t.Parallel()
	// Verify AttentionOptions has all expected fields
	opts := AttentionOptions{
		SinceCursor:         100,
		Session:             "test-session",
		Timeout:             30 * time.Second,
		PollInterval:        500 * time.Millisecond,
		Condition:           "action_required",
		ActionRequiredLimit: 10,
		InterestingLimit:    5,
		BackgroundLimit:     2,
		IncludeTrace:        true,
	}

	if opts.SinceCursor != 100 {
		t.Errorf("SinceCursor: expected 100, got %d", opts.SinceCursor)
	}
	if opts.Session != "test-session" {
		t.Errorf("Session: expected test-session, got %s", opts.Session)
	}
	if opts.Timeout != 30*time.Second {
		t.Errorf("Timeout: expected 30s, got %v", opts.Timeout)
	}
	if opts.PollInterval != 500*time.Millisecond {
		t.Errorf("PollInterval: expected 500ms, got %v", opts.PollInterval)
	}
	if opts.Condition != "action_required" {
		t.Errorf("Condition: expected action_required, got %s", opts.Condition)
	}
}

func TestAttentionResponse_Fields(t *testing.T) {
	t.Parallel()
	// Verify AttentionResponse has all expected fields
	resp := AttentionResponse{
		RobotResponse: RobotResponse{
			Success:      true,
			Timestamp:    "2026-03-21T00:00:00Z",
			Version:      "1.0.0",
			OutputFormat: "json",
		},
		WakeReason:       "attention",
		MatchedCondition: "action_required",
		TriggerEvent: &AttentionEvent{
			Cursor:        42,
			Type:          EventTypeMailReceived,
			Category:      EventCategoryMail,
			Actionability: ActionabilityActionRequired,
		},
		WaitedSeconds: 2.5,
		Digest: &AttentionDigest{
			CursorStart: 10,
			CursorEnd:   42,
			EventCount:  5,
		},
		CursorInfo: AttentionCursorInfo{
			StartCursor:  10,
			EndCursor:    42,
			OldestCursor: 1,
			NextCommand:  "ntm --robot-attention --attention-cursor=42",
		},
	}

	if resp.WakeReason != "attention" {
		t.Errorf("WakeReason: expected attention, got %s", resp.WakeReason)
	}
	if resp.MatchedCondition != "action_required" {
		t.Errorf("MatchedCondition: expected action_required, got %s", resp.MatchedCondition)
	}
	if resp.WaitedSeconds != 2.5 {
		t.Errorf("WaitedSeconds: expected 2.5, got %f", resp.WaitedSeconds)
	}
	if resp.CursorInfo.EndCursor != 42 {
		t.Errorf("CursorInfo.EndCursor: expected 42, got %d", resp.CursorInfo.EndCursor)
	}
	if resp.Digest.EventCount != 5 {
		t.Errorf("Digest.EventCount: expected 5, got %d", resp.Digest.EventCount)
	}
}

func TestAttentionCursorInfo_NextCommand(t *testing.T) {
	t.Parallel()
	// Verify NextCommand format is correct for cursor chaining
	info := AttentionCursorInfo{
		StartCursor:  10,
		EndCursor:    50,
		OldestCursor: 1,
		NextCommand:  "ntm --robot-attention --attention-cursor=50 --attention-session=proj",
	}

	if info.NextCommand == "" {
		t.Error("NextCommand should not be empty")
	}
	if info.EndCursor <= info.StartCursor {
		t.Error("EndCursor should be greater than StartCursor in normal flow")
	}
}

func TestAttentionResponse_TimeoutWake(t *testing.T) {
	t.Parallel()
	// Verify timeout response has correct wake reason
	resp := AttentionResponse{
		RobotResponse: RobotResponse{Success: false},
		WakeReason:    "timeout",
		WaitedSeconds: 300.0,
		Digest:        &AttentionDigest{EventCount: 0},
		CursorInfo: AttentionCursorInfo{
			StartCursor:  50,
			EndCursor:    50,
			OldestCursor: 50,
		},
	}

	if resp.WakeReason != "timeout" {
		t.Errorf("WakeReason: expected timeout, got %s", resp.WakeReason)
	}
	if resp.RobotResponse.Success {
		t.Error("Success should be false on timeout")
	}
	if resp.CursorInfo.OldestCursor != 50 {
		t.Errorf("OldestCursor should be 50, got %d", resp.CursorInfo.OldestCursor)
	}
}

func TestPrintAttentionTimeoutForcesCanonicalFailureJSON(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(oldFeed) })

	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatTOON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	var exitCode int
	stdout, err := captureStdout(t, func() error {
		exitCode = PrintAttention(AttentionOptions{
			Timeout:      5 * time.Millisecond,
			PollInterval: time.Millisecond,
			Condition:    WaitConditionActionRequired,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("capture PrintAttention: %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("PrintAttention exit = %d, want 1", exitCode)
	}
	var output AttentionResponse
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("attention timeout is not canonical JSON: %v\noutput=%q", err, stdout)
	}
	if output.Success || output.ErrorCode != ErrCodeTimeout || output.OutputFormat != string(FormatJSON) || output.WakeReason != "timeout" {
		t.Fatalf("attention response = %+v, want TIMEOUT JSON failure", output)
	}
	if output.Digest == nil || output.CursorInfo.NextCommand == "" {
		t.Fatalf("attention timeout lost recovery state: %+v", output)
	}
}

func TestPrintAttentionAdvancesAcrossBoundedReplay(t *testing.T) {
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       2000,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	t.Cleanup(feed.Stop)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(oldFeed) })

	for i := 0; i < 1000; i++ {
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      EventCategorySystem,
			Actionability: ActionabilityBackground,
			Severity:      SeverityInfo,
			Summary:       "background event",
		})
	}
	target := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAgent,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "operator action required",
	})

	stdout, err := captureStdout(t, func() error {
		if exitCode := PrintAttention(AttentionOptions{
			SinceCursor:  0,
			Session:      "proj",
			Timeout:      250 * time.Millisecond,
			PollInterval: time.Millisecond,
			Condition:    WaitConditionActionRequired,
		}); exitCode != 0 {
			t.Fatalf("PrintAttention exit code = %d, want 0", exitCode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("capture PrintAttention: %v", err)
	}

	var output AttentionResponse
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("attention response is not JSON: %v\\noutput=%q", err, stdout)
	}
	if output.TriggerEvent == nil || output.TriggerEvent.Cursor != target.Cursor {
		t.Fatalf("TriggerEvent = %#v, want cursor %d beyond the first replay page", output.TriggerEvent, target.Cursor)
	}
}

func TestAttentionResponse_CursorExpired(t *testing.T) {
	t.Parallel()
	// Verify cursor expired response has correct structure
	resp := AttentionResponse{
		RobotResponse: NewErrorResponse(
			&CursorExpiredError{RequestedCursor: 5, EarliestCursor: 100},
			ErrCodeCursorExpired,
			"ntm --robot-snapshot",
		),
		WakeReason: "cursor_expired",
		Digest:     &AttentionDigest{},
		CursorInfo: AttentionCursorInfo{
			StartCursor:  5,
			OldestCursor: 100,
			NextCommand:  "ntm --robot-snapshot",
		},
	}

	if resp.WakeReason != "cursor_expired" {
		t.Errorf("WakeReason: expected cursor_expired, got %s", resp.WakeReason)
	}
	if resp.RobotResponse.Success {
		t.Error("Success should be false on cursor expiry")
	}
	if resp.CursorInfo.OldestCursor != 100 {
		t.Errorf("OldestCursor should be 100, got %d", resp.CursorInfo.OldestCursor)
	}
}

func TestPrintDigest_ProfileFiltersBackgroundNoise(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategorySession,
		Type:          EventTypeSessionCreated,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "session created",
	})
	actionRequired := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "operator action required",
	})

	output, err := captureStdout(t, func() error {
		return PrintDigest(DigestOptions{
			SinceCursor:         0,
			Session:             "proj",
			Profile:             "operator",
			ActionRequiredLimit: 5,
			InterestingLimit:    4,
			BackgroundLimit:     3,
		})
	})
	if err != nil {
		t.Fatalf("PrintDigest returned error: %v", err)
	}

	var resp DigestResponse
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("failed to decode digest response: %v\noutput=%s", err, output)
	}
	if !resp.Success {
		t.Fatalf("expected successful digest response, got %#v", resp)
	}
	if resp.EventCount != 1 {
		t.Fatalf("EventCount = %d, want 1 after operator profile filtering", resp.EventCount)
	}
	if len(resp.Buckets.ActionRequired) != 1 {
		t.Fatalf("ActionRequired bucket len = %d, want 1", len(resp.Buckets.ActionRequired))
	}
	if len(resp.Buckets.Background) != 0 {
		t.Fatalf("Background bucket len = %d, want 0 after filtering", len(resp.Buckets.Background))
	}
	if resp.Buckets.ActionRequired[0].Event.Cursor != actionRequired.Cursor {
		t.Fatalf("action bucket cursor = %d, want %d", resp.Buckets.ActionRequired[0].Event.Cursor, actionRequired.Cursor)
	}
}

func TestPrintAttention_ProfileShapesDigestAndNextCommand(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategorySession,
		Type:          EventTypeSessionCreated,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "session created",
	})
	actionRequired := feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "operator action required",
	})

	output, err := captureStdout(t, func() error {
		if exitCode := PrintAttention(AttentionOptions{
			SinceCursor:         0,
			Session:             "proj",
			Timeout:             20 * time.Millisecond,
			PollInterval:        time.Millisecond,
			Condition:           WaitConditionActionRequired,
			Profile:             "operator",
			ActionRequiredLimit: 5,
			InterestingLimit:    4,
			BackgroundLimit:     3,
		}); exitCode != 0 {
			t.Fatalf("PrintAttention exit code = %d, want 0", exitCode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("PrintAttention returned error: %v", err)
	}

	var resp AttentionResponse
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("failed to decode attention response: %v\noutput=%s", err, output)
	}
	if !resp.Success {
		t.Fatalf("expected successful attention response, got %#v", resp)
	}
	if resp.WakeReason != "attention" {
		t.Fatalf("WakeReason = %q, want %q", resp.WakeReason, "attention")
	}
	if resp.MatchedCondition != WaitConditionActionRequired {
		t.Fatalf("MatchedCondition = %q, want %q", resp.MatchedCondition, WaitConditionActionRequired)
	}
	if resp.TriggerEvent == nil || resp.TriggerEvent.Cursor != actionRequired.Cursor {
		t.Fatalf("TriggerEvent = %#v, want cursor %d", resp.TriggerEvent, actionRequired.Cursor)
	}
	if resp.Digest == nil {
		t.Fatal("expected digest payload")
	}
	if resp.Digest.EventCount != 1 {
		t.Fatalf("Digest.EventCount = %d, want 1 after operator profile filtering", resp.Digest.EventCount)
	}
	if len(resp.Digest.Buckets.Background) != 0 {
		t.Fatalf("Digest background bucket len = %d, want 0", len(resp.Digest.Buckets.Background))
	}
	if !strings.Contains(resp.CursorInfo.NextCommand, "--attention-cursor=") {
		t.Fatalf("NextCommand = %q, want --attention-cursor", resp.CursorInfo.NextCommand)
	}
	if !strings.Contains(resp.CursorInfo.NextCommand, "--attention-session=proj") {
		t.Fatalf("NextCommand = %q, want attention-session handoff", resp.CursorInfo.NextCommand)
	}
	if !strings.Contains(resp.CursorInfo.NextCommand, "--profile=operator") {
		t.Fatalf("NextCommand = %q, want profile handoff", resp.CursorInfo.NextCommand)
	}
	if !strings.Contains(resp.CursorInfo.NextCommand, "--attention-condition=action_required") {
		t.Fatalf("NextCommand = %q, want condition handoff", resp.CursorInfo.NextCommand)
	}
}

// =============================================================================
// Operator Loop Integration Tests (br-9bmtl)
// =============================================================================

func TestOperatorLoop_CursorChaining(t *testing.T) {

	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	// Step 1: Bootstrap — empty feed returns cursor 0
	events, latestCursor, err := feed.Replay(0, 100)
	if err != nil {
		t.Fatalf("initial replay error: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("expected 0 events on empty feed, got %d", len(events))
	}
	if latestCursor != 0 {
		t.Errorf("expected cursor 0 on empty feed, got %d", latestCursor)
	}

	// Step 2: Add events and replay from cursor 0
	ev1 := feed.Append(AttentionEvent{
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStalled,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "agent stalled",
		Session:       "proj",
	})
	ev2 := feed.Append(AttentionEvent{
		Category:      EventCategoryPane,
		Type:          EventTypePaneOutput,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "pane output",
		Session:       "proj",
	})

	events, latestCursor, err = feed.Replay(0, 100)
	if err != nil {
		t.Fatalf("replay error: %v", err)
	}
	if len(events) != 2 {
		t.Errorf("expected 2 events, got %d", len(events))
	}
	if latestCursor != ev2.Cursor {
		t.Errorf("latest cursor = %d, want %d", latestCursor, ev2.Cursor)
	}

	// Step 3: Replay from ev1's cursor — should get only ev2
	events, latestCursor, err = feed.Replay(ev1.Cursor, 100)
	if err != nil {
		t.Fatalf("chained replay error: %v", err)
	}
	if len(events) != 1 {
		t.Errorf("expected 1 event from cursor %d, got %d", ev1.Cursor, len(events))
	}
	if len(events) > 0 && events[0].Cursor != ev2.Cursor {
		t.Errorf("expected event cursor %d, got %d", ev2.Cursor, events[0].Cursor)
	}

	// Step 4: Replay from latest — should get 0 events
	events, _, err = feed.Replay(latestCursor, 100)
	if err != nil {
		t.Fatalf("replay from latest error: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("expected 0 events from latest cursor, got %d", len(events))
	}
}

func TestOperatorLoop_ProfileFilteredEvents(t *testing.T) {
	t.Parallel()

	feed := newTestAttentionFeed(t)

	// Add events at different actionability levels
	feed.Append(AttentionEvent{
		Category:      EventCategorySystem,
		Type:          EventTypeSystemHealthChange,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "system healthy",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "agent state changed",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "context hot",
	})

	events, _, _ := feed.Replay(0, 100)
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}

	// Operator profile: min_actionability=interesting → should exclude background
	operatorProfile := GetProfile("operator")
	if operatorProfile == nil {
		t.Fatal("operator profile not found")
	}
	filters := ResolveEffectiveFilters("operator", ProfileFilters{})
	if filters.MinActionability != ActionabilityInteresting {
		t.Errorf("operator min_actionability = %q, want %q", filters.MinActionability, ActionabilityInteresting)
	}

	// Apply filters manually to verify
	var filtered []AttentionEvent
	for _, ev := range events {
		if filters.MatchesFilters(&ev) {
			filtered = append(filtered, ev)
		}
	}
	if len(filtered) != 2 {
		t.Errorf("operator profile should show 2 events (interesting+action_required), got %d", len(filtered))
	}

	// Debug profile: min_actionability=background → should include all
	debugFilters := ResolveEffectiveFilters("debug", ProfileFilters{})
	var debugFiltered []AttentionEvent
	for _, ev := range events {
		if debugFilters.MatchesFilters(&ev) {
			debugFiltered = append(debugFiltered, ev)
		}
	}
	if len(debugFiltered) != 3 {
		t.Errorf("debug profile should show all 3 events, got %d", len(debugFiltered))
	}

	// Minimal profile: min_severity=error AND min_actionability=action_required
	// The alert (severity=warning, actionability=action_required) does NOT meet min_severity=error.
	// So minimal profile should exclude all our test events (none have severity >= error).
	minFilters := ResolveEffectiveFilters("minimal", ProfileFilters{})
	var minFiltered []AttentionEvent
	for _, ev := range events {
		if minFilters.MatchesFilters(&ev) {
			minFiltered = append(minFiltered, ev)
		}
	}
	// None of our 3 events have severity >= error (warning < error), so 0 pass minimal.
	if len(minFiltered) != 0 {
		t.Errorf("minimal profile should show 0 events (none have severity>=error), got %d", len(minFiltered))
	}
}

func TestPrintAttentionSuppressesBackgroundByDefault(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	t.Cleanup(func() { SetAttentionFeed(oldFeed) })

	feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategorySystem,
		Type:          EventTypeSystemHealthChange,
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "background work",
	})
	feed.Append(AttentionEvent{
		Session:       "proj",
		Category:      EventCategoryAgent,
		Type:          EventTypeAgentStateChange,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "agent is waiting",
	})

	output, err := captureStdout(t, func() error {
		if exitCode := PrintAttention(AttentionOptions{
			Session:      "proj",
			Timeout:      20 * time.Millisecond,
			PollInterval: time.Millisecond,
			Condition:    WaitConditionAttention,
			Profile:      "debug",
		}); exitCode != 0 {
			t.Fatalf("PrintAttention exit code = %d, want 0", exitCode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("PrintAttention returned error: %v", err)
	}
	var resp AttentionResponse
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("failed to decode attention response: %v\noutput=%s", err, output)
	}
	if resp.Digest == nil || len(resp.Digest.Buckets.Background) != 0 {
		t.Fatalf("background bucket = %#v, want no items", resp.Digest)
	}
}

func TestNewPTStateChangeAttentionEvent_SuppressesBenignInitialClassification(t *testing.T) {
	t.Parallel()

	event, ok := NewPTStateChangeAttentionEvent(pt.ClassificationStateChange{
		Session:  "proj",
		Pane:     "proj__cc_1",
		PID:      12345,
		Previous: pt.ClassUnknown,
		Current:  pt.ClassUseful,
		Event: pt.ClassificationEvent{
			Classification: pt.ClassUseful,
			Confidence:     0.95,
			Timestamp:      time.Date(2026, 3, 22, 20, 0, 0, 0, time.UTC),
			Reason:         "working normally",
		},
		Initial:          true,
		ConsecutiveCount: 1,
	})
	if ok {
		t.Fatalf("expected benign initial PT classification to be suppressed, got %#v", event)
	}
}

func TestNewPTStateChangeAttentionEvent_RecoverySemantics(t *testing.T) {
	t.Parallel()

	event, ok := NewPTStateChangeAttentionEvent(pt.ClassificationStateChange{
		Session:  "proj",
		Pane:     "proj__cc_1",
		PID:      12345,
		Previous: pt.ClassStuck,
		Current:  pt.ClassWaiting,
		Event: pt.ClassificationEvent{
			Classification: pt.ClassWaiting,
			Confidence:     0.88,
			Timestamp:      time.Date(2026, 3, 22, 20, 1, 0, 0, time.UTC),
			Reason:         "network activity detected",
			NetworkActive:  true,
		},
		ConsecutiveCount: 1,
	})
	if !ok {
		t.Fatal("expected recovery PT classification to normalize")
	}
	if event.Type != EventTypeAgentRecovered {
		t.Fatalf("event.Type = %q, want %q", event.Type, EventTypeAgentRecovered)
	}
	if event.ReasonCode != "pt:state:recovered" {
		t.Fatalf("event.ReasonCode = %q, want pt:state:recovered", event.ReasonCode)
	}
	if event.Actionability != ActionabilityInteresting {
		t.Fatalf("event.Actionability = %q, want %q", event.Actionability, ActionabilityInteresting)
	}
	if got := fmt.Sprint(event.Details["current_classification"]); got != string(pt.ClassWaiting) {
		t.Fatalf("current_classification = %q, want %q", got, pt.ClassWaiting)
	}
}

func TestPTAttentionEventsUseStatusActionForPaneTitles(t *testing.T) {
	t.Parallel()
	timestamp := time.Date(2026, 3, 22, 20, 2, 0, 0, time.UTC)

	stateEvent, ok := NewPTStateChangeAttentionEvent(pt.ClassificationStateChange{
		Session: "proj",
		Pane:    "proj__cc_1",
		Current: pt.ClassStuck,
		Event: pt.ClassificationEvent{
			Classification: pt.ClassStuck,
			Timestamp:      timestamp,
		},
	})
	if !ok {
		t.Fatal("expected stuck PT state change to normalize")
	}

	alertEvent, ok := NewPTAlertAttentionEvent(pt.Alert{
		Session:   "proj",
		Pane:      "proj__cc_1",
		Type:      pt.AlertZombie,
		Timestamp: timestamp,
	})
	if !ok {
		t.Fatal("expected zombie PT alert to normalize")
	}

	for _, event := range []AttentionEvent{stateEvent, alertEvent} {
		if len(event.NextActions) != 1 {
			t.Fatalf("next action count = %d, want 1", len(event.NextActions))
		}
		action := event.NextActions[0]
		if action.Action != "robot-status" || action.Args != "--robot-status" {
			t.Fatalf("pane title action = %#v, want robot status", action)
		}
		if strings.Contains(action.Args, "--panes=") {
			t.Fatalf("pane title action must not include a pane selector: %q", action.Args)
		}
	}
}

func TestAttentionTailOrStatusActionsAcceptsRobotPaneSelectors(t *testing.T) {
	t.Parallel()
	for _, paneRef := range []string{"2", "1.2", "%42"} {
		actions := attentionTailOrStatusActions("proj", paneRef, "inspect output")
		if len(actions) != 1 {
			t.Fatalf("actions for %q = %d, want 1", paneRef, len(actions))
		}
		if actions[0].Action != "robot-tail" {
			t.Fatalf("action for %q = %q, want robot-tail", paneRef, actions[0].Action)
		}
		if !strings.Contains(actions[0].Args, "--panes="+paneRef) {
			t.Fatalf("args for %q = %q, want pane selector", paneRef, actions[0].Args)
		}
	}
}

func TestPublishPTAlert_DeduplicatesRepeatedThresholdAlerts(t *testing.T) {
	t.Parallel()

	feed := newTestAttentionFeed(t)
	base := time.Date(2026, 3, 22, 20, 2, 0, 0, time.UTC)
	alert := pt.Alert{
		Session:   "proj",
		Type:      pt.AlertStuck,
		Pane:      "proj__cc_1",
		PID:       12345,
		State:     pt.ClassStuck,
		Duration:  10 * time.Minute,
		Timestamp: base,
		Message:   "Agent proj__cc_1 has been stuck for 10m0s",
	}

	first, ok := feed.PublishPTAlert(alert)
	if !ok {
		t.Fatal("expected first PT alert to publish")
	}
	second, ok := feed.PublishPTAlert(alert)
	if ok {
		t.Fatalf("expected duplicate PT alert to be suppressed, got %#v", second)
	}

	events, newest, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}
	if newest != first.Cursor {
		t.Fatalf("newest cursor = %d, want %d", newest, first.Cursor)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 PT alert event after dedup, got %d", len(events))
	}
	if events[0].ReasonCode != "pt:alert:stuck" {
		t.Fatalf("stored PT alert reason_code = %q, want pt:alert:stuck", events[0].ReasonCode)
	}
}

func TestOperatorLoop_SnapshotSummaryConsistency(t *testing.T) {
	t.Parallel()

	feed := newTestAttentionFeed(t)

	// Add known events
	feed.Append(AttentionEvent{
		Category:      EventCategoryAlert,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityInfo,
		Summary:       "critical alert",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryAgent,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       "agent info",
	})
	feed.Append(AttentionEvent{
		Category:      EventCategoryAgent,
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       "agent warning",
	})

	summary := buildSnapshotAttentionSummary(feed)
	if summary == nil {
		t.Fatal("expected non-nil summary")
	}

	// Verify counts match what we added
	if summary.TotalEvents != 3 {
		t.Errorf("TotalEvents = %d, want 3", summary.TotalEvents)
	}
	if summary.ActionRequiredCount != 2 {
		t.Errorf("ActionRequiredCount = %d, want 2", summary.ActionRequiredCount)
	}
	if summary.InterestingCount != 1 {
		t.Errorf("InterestingCount = %d, want 1", summary.InterestingCount)
	}

	// Category breakdown
	if summary.ByCategoryCount["alert"] != 1 {
		t.Errorf("ByCategoryCount[alert] = %d, want 1", summary.ByCategoryCount["alert"])
	}
	if summary.ByCategoryCount["agent"] != 2 {
		t.Errorf("ByCategoryCount[agent] = %d, want 2", summary.ByCategoryCount["agent"])
	}

	// TopItems should include both action_required events (capped at 3)
	if len(summary.TopItems) != 2 {
		t.Errorf("TopItems = %d, want 2", len(summary.TopItems))
	}

	// Unsupported signals should always be present
	if len(summary.UnsupportedSignals) == 0 {
		t.Error("expected unsupported signals for honest representation")
	}

	// Next steps should reference action_required events
	if len(summary.NextSteps) == 0 {
		t.Error("expected next-step hints")
	}
}

// A tick whose coordination source was unreachable reports no handoff, but that
// means "unknown", not "none". Truncating the projection on such a tick blanked
// every session's handoff surface on a transient Agent Mail outage; the row must
// survive and expire via stale_after instead.
func TestPersistNormalizedProjectionKeepsHandoffWhenCoordinationUnavailable(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)

	project := t.TempDir()
	collectedAt := time.Now().UTC()
	staleWindow := 10 * time.Minute

	seeded := &adapters.AggregatedSignals{
		CollectedAt: collectedAt,
		Coordination: &adapters.CoordinationSection{
			ProjectDir: project,
			Available:  true,
			Handoff: &adapters.HandoffSummary{
				Session: "ntm--proj",
				Status:  "blocked",
				Goal:    "Ship the release",
				Now:     "Waiting on review",
			},
		},
	}
	if err := persistNormalizedProjection(store, seeded, nil, staleWindow); err != nil {
		t.Fatalf("persistNormalizedProjection(seed) error: %v", err)
	}
	if row, err := store.GetRuntimeHandoffForProject(canonicalAttentionProject(project)); err != nil || row == nil {
		t.Fatalf("seed did not persist a handoff row: row=%+v err=%v", row, err)
	}

	degradedCases := map[string]*adapters.CoordinationSection{
		"section absent":      nil,
		"section unavailable": {ProjectDir: project, Available: false, Reason: "agent mail unreachable"},
		"only mail succeeded": {ProjectDir: project, Available: true, MailComplete: true},
	}
	for name, section := range degradedCases {
		t.Run(name, func(t *testing.T) {
			degraded := &adapters.AggregatedSignals{
				CollectedAt:  time.Now().UTC(),
				Coordination: section,
			}
			if err := persistNormalizedProjection(store, degraded, nil, staleWindow); err != nil {
				t.Fatalf("persistNormalizedProjection(degraded) error: %v", err)
			}
			row, err := store.GetRuntimeHandoffForProject(canonicalAttentionProject(project))
			if err != nil {
				t.Fatalf("GetRuntimeHandoffForProject() error: %v", err)
			}
			if row == nil {
				t.Fatal("handoff row was deleted on a tick whose coordination source was unavailable")
			}
			if row.Goal != "Ship the release" {
				t.Fatalf("handoff row was altered: %+v", row)
			}
		})
	}

	// A successful handoff read is authoritative even when mail is unavailable.
	authoritative := &adapters.AggregatedSignals{
		CollectedAt:  time.Now().UTC(),
		Coordination: &adapters.CoordinationSection{ProjectDir: project, HandoffRead: true},
	}
	if err := persistNormalizedProjection(store, authoritative, nil, staleWindow); err != nil {
		t.Fatalf("persistNormalizedProjection(authoritative) error: %v", err)
	}
	row, err := store.GetRuntimeHandoffForProject(canonicalAttentionProject(project))
	if err != nil {
		t.Fatalf("GetRuntimeHandoffForProject() error: %v", err)
	}
	if row != nil {
		t.Fatalf("an available, handoff-free report must clear the projection, got %+v", row)
	}
}

// bd-fresh-eyes-audit .10: heartbeats shared the durable cursor counter, so a
// quiet feed with an active subscriber advertised a NewestCursor beyond every
// real event. Consumers polling --since-cursor=<that value> then never saw the
// next real events, and the first durable append regressed the counter.
func TestAttentionFeed_EphemeralDoesNotAdvanceDurableCursor(t *testing.T) {
	t.Parallel()
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:     100,
		RetentionPeriod: time.Hour,
	})
	defer feed.Stop()

	first := feed.Append(AttentionEvent{Category: EventCategorySystem, Summary: "real event"})
	if first.Cursor <= 0 {
		t.Fatalf("durable append cursor = %d, want positive", first.Cursor)
	}

	// Twenty heartbeats must not move the position.
	for i := 0; i < 20; i++ {
		hb := feed.PublishEphemeral(AttentionEvent{
			Category: EventCategorySystem,
			Type:     EventType(DefaultTransportLiveness.HeartbeatType),
			Summary:  "Heartbeat",
		})
		if hb.Cursor != first.Cursor {
			t.Fatalf("heartbeat %d cursor = %d, want the unchanged durable cursor %d", i, hb.Cursor, first.Cursor)
		}
	}
	if got := feed.Stats().NewestCursor; got != first.Cursor {
		t.Fatalf("NewestCursor after heartbeats = %d, want %d", got, first.Cursor)
	}

	// The next real event must be reachable from the advertised cursor —
	// the exact property the shared counter destroyed.
	second := feed.Append(AttentionEvent{Category: EventCategorySystem, Summary: "next real event"})
	if second.Cursor <= first.Cursor {
		t.Fatalf("second durable cursor = %d, want > %d (monotonic)", second.Cursor, first.Cursor)
	}
	events, _, err := feed.Replay(first.Cursor, 10)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Cursor == second.Cursor {
			found = true
		}
	}
	if !found {
		t.Fatalf("event at cursor %d unreachable from advertised cursor %d (replayed %d events)", second.Cursor, first.Cursor, len(events))
	}
}

func TestAttentionJournal_ReplayRecentReturnsNewestTailBeyond100(t *testing.T) {
	t.Parallel()

	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       500,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()

	for i := 1; i <= 150; i++ {
		sess := "alpha"
		if i%2 == 0 {
			sess = "beta"
		}
		feed.Append(AttentionEvent{
			Session:       sess,
			Category:      EventCategoryAlert,
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityWarning,
			Summary:       fmt.Sprintf("event-%d", i),
		})
	}

	// Verify replayRecentMatching returns the newest 10 events across >100 entries (not oldest 100!).
	recent, newest, err := feed.replayRecentMatching(10, EventsOptions{})
	if err != nil {
		t.Fatalf("replayRecentMatching failed: %v", err)
	}
	if newest != 150 {
		t.Fatalf("newest cursor = %d, want 150", newest)
	}
	if len(recent) != 10 {
		t.Fatalf("len(recent) = %d, want 10", len(recent))
	}
	if recent[0].Cursor != 141 || recent[9].Cursor != 150 {
		t.Fatalf("recent cursors = [%d..%d], want [141..150]", recent[0].Cursor, recent[9].Cursor)
	}

	// Verify session-filtered replayRecentMatching returns newest 5 events for "alpha" (odd cursors 141..149).
	alphaRecent, _, err := feed.replayRecentMatching(5, EventsOptions{Session: "alpha"})
	if err != nil {
		t.Fatalf("replayRecentMatching(alpha) failed: %v", err)
	}
	if len(alphaRecent) != 5 {
		t.Fatalf("len(alphaRecent) = %d, want 5", len(alphaRecent))
	}
	if alphaRecent[0].Cursor != 141 || alphaRecent[4].Cursor != 149 {
		t.Fatalf("alphaRecent cursors = [%d..%d], want [141..149]", alphaRecent[0].Cursor, alphaRecent[4].Cursor)
	}
}

func TestBuildEventsOutput_TailModeNoFalseHasMore(t *testing.T) {
	feed := NewAttentionFeed(AttentionFeedConfig{
		JournalSize:       200,
		RetentionPeriod:   time.Hour,
		HeartbeatInterval: 0,
	})
	defer feed.Stop()
	prev := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(prev)

	for i := 1; i <= 15; i++ {
		cat := EventCategoryPane
		if i > 12 {
			cat = EventCategoryAlert
		}
		feed.Append(AttentionEvent{
			Session:       "proj",
			Category:      cat,
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityWarning,
			Summary:       fmt.Sprintf("ev-%d", i),
		})
	}

	out, status := BuildEventsOutput(EventsOptions{
		Tail:           true,
		Order:          "desc",
		Limit:          10,
		CategoryFilter: []string{string(EventCategoryAlert)},
	})
	if status != 200 || !out.Success {
		t.Fatalf("BuildEventsOutput tail failed: status=%d err=%s", status, out.Error)
	}
	if len(out.Events) != 3 {
		t.Fatalf("len(out.Events) = %d, want 3", len(out.Events))
	}
	if out.Events[0].Cursor != 15 || out.Events[2].Cursor != 13 {
		t.Fatalf("desc order cursors = [%d,%d,%d], want [15,14,13]", out.Events[0].Cursor, out.Events[1].Cursor, out.Events[2].Cursor)
	}
	if out.HasMore {
		t.Fatal("HasMore = true, want false when all matching events fit within fetch window and limit")
	}
	if out.NextCursor != 15 {
		t.Fatalf("NextCursor = %d, want 15", out.NextCursor)
	}
}

func TestHandoffRefreshIsIsolatedByProjectAndSession(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)
	a, b := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	refresh := func(dir, session, goal string, at time.Time) {
		t.Helper()
		section := &adapters.CoordinationSection{ProjectDir: dir, HandoffSession: session, HandoffRead: true}
		if goal != "" {
			section.Handoff = &adapters.HandoffSummary{Session: session, Goal: goal}
		}
		err := persistNormalizedProjection(store, &adapters.AggregatedSignals{Coordination: section, CollectedAt: at}, nil, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(dir, goal string) {
		t.Helper()
		row, err := store.GetRuntimeHandoffForProject(canonicalAttentionProject(dir))
		if err != nil || (goal == "" && row != nil) || (goal != "" && (row == nil || row.Goal != goal)) {
			t.Fatalf("project %q: got %+v, err %v, want goal %q", dir, row, err, goal)
		}
	}
	refresh(a, "shared", "A", now)
	refresh(b, "shared", "B", now)
	refresh(b, "second", "second goal", now.Add(time.Second))
	check(a, "A")
	check(b, "second goal")
	refresh(b, "", "", now.Add(-time.Second))
	refresh(b, "second", "older goal", now.Add(-time.Second))
	check(b, "second goal")
	refresh(b, "second", "", now.Add(2*time.Second))
	check(b, "B")
	refresh(b, "", "", now.Add(3*time.Second))
	check(b, "")
	check(a, "A")
}

// GitHub #395: bv's triage score has time-based terms, so it differs on every
// collection of an unchanged tracker. Every CLI startup refresh re-announced
// the same top ready bead, and --robot-attention woke on its own refresh.
func TestNormalizedAttentionTopRecommendationScoreDriftStaysQuiet(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	openFeed := func() (*AttentionFeed, *state.Store) {
		store := openFastRobotStateStore(t, dbPath)
		feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
		t.Cleanup(func() { feed.Stop(); _ = store.Close() })
		return feed, store
	}
	at := time.Now().UTC()
	signals := func(step time.Duration, score float64, priority int) *adapters.AggregatedSignals {
		s := normalizedAttentionFixture(at.Add(step), "bd-1", 0)
		s.Work.Triage.TopRecommendation.Score = score
		s.Work.Triage.TopRecommendation.Priority = priority
		return s
	}
	feed, store := openFeed()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{Name: "proj", ProjectPath: project, HealthStatus: state.HealthStatusHealthy, CollectedAt: at, StaleAfter: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, signals(0, 0.26167873656949153, 1)); err != nil {
		t.Fatal(err)
	}
	cursor := feed.Stats().NewestCursor
	if cursor == 0 {
		t.Fatal("initial top recommendation was not published")
	}

	// A later CLI process sees the same bead with a slightly different score.
	restarted, reopened := openFeed()
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, reopened, project, signals(time.Second, 0.26167891260190185, 1)); err != nil {
		t.Fatal(err)
	}
	if quiet := checkAttentionConditionsWithFeedAndState(restarted, []string{WaitConditionAttention}, cursor, "proj", "operator", nil); quiet == nil || quiet.Met || quiet.NextCursor != cursor {
		t.Fatalf("score drift on an unchanged top bead woke attention: %+v", quiet)
	}

	// A material change to the same bead still wakes the loop.
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, reopened, project, signals(2*time.Second, 0.31, 0)); err != nil {
		t.Fatal(err)
	}
	wake := checkAttentionConditionsWithFeedAndState(restarted, []string{WaitConditionAttention}, cursor, "proj", "operator", nil)
	if wake == nil || !wake.Met || wake.TriggerEvent == nil || wake.TriggerEvent.Type != EventTypeBeadUpdated {
		t.Fatalf("priority change of the top bead did not wake attention: %+v", wake)
	}

	// Operator ack/snooze state uses the same material fingerprint.
	base := AttentionEvent{Category: EventCategoryBead, Type: EventTypeBeadUpdated,
		ReasonCode: string(adapters.ReasonWorkReadyTopRecommendation), Summary: "top ready bead bd-1: Ready task",
		Details: map[string]any{"bead_id": "bd-1", "priority": 1, "score": 0.2616787}}
	drifted := base
	drifted.Details = map[string]any{"bead_id": "bd-1", "priority": 1, "score": 0.2616789}
	if attentionEventFingerprint(base) != attentionEventFingerprint(drifted) {
		t.Fatal("score drift changed the material fingerprint of the top recommendation")
	}
	reprioritized := base
	reprioritized.Details = map[string]any{"bead_id": "bd-1", "priority": 0, "score": 0.2616787}
	if attentionEventFingerprint(base) == attentionEventFingerprint(reprioritized) {
		t.Fatal("a priority change did not change the material fingerprint")
	}
}
