package robot

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

func normalizedRecipientMailFixture(at time.Time, inboxes map[string][]agentmail.InboxMessage, complete, restricted bool) *adapters.AggregatedSignals {
	return &adapters.AggregatedSignals{
		CollectedAt: at,
		Coordination: adapters.NormalizeCoordination(adapters.CoordinationInputs{
			InboxByAgent: inboxes, MailComplete: complete, MailScopeRestricted: restricted, Now: at,
		}),
	}
}

func TestNormalizedRecipientMailIdentityChangeResurfacesAcknowledgedItem(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	store := openFastRobotStateStore(t, dbPath)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(func() { feed.Stop(); _ = store.Close() })
	at := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "proj", ProjectPath: project, CollectedAt: at, StaleAfter: at.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	ids := []string{"101", "103", "105"}
	if strconv.IntSize == 64 {
		// These IDs must survive cloning, persistence, and public replay exactly.
		ids = []string{"9007199254740993", "9007199254740995", "9007199254740997"}
	}
	readAt := agentmail.FlexTime{Time: at}
	message := func(rawID string) agentmail.InboxMessage {
		t.Helper()
		id, err := strconv.Atoi(rawID)
		if err != nil {
			t.Fatal(err)
		}
		return agentmail.InboxMessage{ID: id, AckRequired: true, ReadAt: &readAt, CreatedTS: agentmail.FlexTime{Time: at}}
	}
	first, second, replacement := message(ids[0]), message(ids[1]), message(ids[2])
	step := 0
	publish := func(inboxes map[string][]agentmail.InboxMessage, complete bool) {
		t.Helper()
		step++
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project,
			normalizedRecipientMailFixture(at.Add(time.Duration(step)*time.Second), inboxes, complete, true)); err != nil {
			t.Fatal(err)
		}
	}
	readEvents := func(cursor int64) EventsOutput {
		t.Helper()
		out, status := BuildEventsOutput(EventsOptions{Feed: feed, Session: "proj", Profile: "operator", SinceCursor: cursor, Limit: 100})
		if status != 200 || !out.Success {
			t.Fatalf("robot events failed: status=%d output=%+v", status, out)
		}
		return out
	}
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {first, second}}, true)
	initial := readEvents(0)
	if len(initial.Events) != 1 {
		t.Fatalf("initial pending mail = %+v, want one recipient item", initial.Events)
	}
	old := initial.Events[0]
	if got := attentionStringSliceDetail(old.Details, "message_ids"); !slices.Equal(got, ids[:2]) {
		t.Fatalf("initial message identities = %v, want %v", got, ids[:2])
	}
	itemKey, err := store.ResolveAttentionItemKey(old.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := attentionStringDetail(old.Details, attentionDetailFingerprint)
	if fingerprint == "" {
		t.Fatal("initial pending item has no fingerprint")
	}
	if err := store.UpsertAttentionItemState(&state.AttentionItemState{
		ItemKey: itemKey, DedupKey: old.DedupKey, State: state.AttentionStateAcknowledged,
		Fingerprint: fingerprint, AcknowledgedBy: "operator", ResurfacingPolicy: "on_change",
	}); err != nil {
		t.Fatal(err)
	}

	// Ordering, identical duplicate rows, and another selected recipient do
	// not constitute new mail or erase the acknowledged recipient's baseline.
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {second, first, second}}, true)
	publish(map[string][]agentmail.InboxMessage{"RedFox": {}}, false)
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {first, second}}, false)
	if out := readEvents(old.Cursor); len(out.Events) != 0 || out.NextCursor != old.Cursor {
		t.Fatalf("unchanged identities advanced attention: %+v", out)
	}
	if wait := checkAttentionConditionsWithFeed(feed, []string{WaitConditionMailAckRequired}, 0, "proj", "operator"); wait == nil || wait.Met {
		t.Fatalf("acknowledged unchanged mail woke the operator: %+v", wait)
	}
	feed.Stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	feed = NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {second, first}}, true)
	if out := readEvents(old.Cursor); len(out.Events) != 0 || out.NextCursor != old.Cursor {
		t.Fatalf("restart reannounced unchanged mail: %+v", out)
	}

	// The pending count stays at two, but one message has been replaced.
	// A successful recipient read is useful even during a partial sweep.
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {replacement, first}}, false)
	changed := readEvents(old.Cursor)
	if len(changed.Events) != 1 || changed.NextCursor <= old.Cursor {
		t.Fatalf("same-count replacement was lost: %+v", changed)
	}
	event := changed.Events[0]
	wantIDs := []string{ids[0], ids[2]}
	if event.Type != EventTypeMailAckRequired || event.Summary != old.Summary || event.DedupKey != old.DedupKey || changed.NextCursor != event.Cursor {
		t.Fatalf("replacement changed item identity/count or lost cursor handoff: old=%+v new=%+v", old, event)
	}
	if got := attentionStringSliceDetail(event.Details, "message_ids"); !slices.Equal(got, wantIDs) {
		t.Fatalf("replacement message identities = %v, want %v", got, wantIDs)
	}
	if attentionStringDetail(event.Details, attentionDetailItemKey) != itemKey ||
		attentionStringDetail(event.Details, attentionDetailState) != string(state.AttentionStateNew) ||
		attentionStringDetail(event.Details, attentionDetailStoredState) != string(state.AttentionStateAcknowledged) ||
		attentionStringDetail(event.Details, attentionDetailResurfaceReason) != attentionResurfaceReasonFingerprintChange ||
		event.Details[attentionDetailResurfaced] != true {
		t.Fatalf("new message did not resurface the acknowledged item: %+v", event)
	}
	attention, err := GetAttention(AttentionQueryOptions{Feed: feed, Cursor: old.Cursor, Session: "proj", Profile: "operator"})
	if err != nil || attention == nil || len(attention.Items) != 1 || attention.Items[0].Cursor != event.Cursor ||
		!slices.Equal(attentionStringSliceDetail(attention.Items[0].Details, "message_ids"), wantIDs) {
		t.Fatalf("public attention query lost replacement identity: output=%+v err=%v", attention, err)
	}
	for _, condition := range []string{WaitConditionMailAckRequired, WaitConditionAttention} {
		wait := checkAttentionConditionsWithFeed(feed, []string{condition}, old.Cursor, "proj", "operator")
		if wait == nil || !wait.Met || wait.TriggerEvent == nil || wait.TriggerEvent.Cursor != event.Cursor || wait.NextCursor != event.Cursor {
			t.Fatalf("%s did not wake on the replacement: %+v", condition, wait)
		}
	}
	publish(map[string][]agentmail.InboxMessage{"BlueLake": {first, replacement, first}}, true)
	if out := readEvents(event.Cursor); len(out.Events) != 0 || out.NextCursor != event.Cursor {
		t.Fatalf("repeated replacement produced another alert: %+v", out)
	}
}

func TestNormalizedRecipientMailIdentityCategoriesStayIndependent(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	readAt := agentmail.FlexTime{Time: at}
	pending := agentmail.InboxMessage{ID: 101, AckRequired: true, ReadAt: &readAt, CreatedTS: agentmail.FlexTime{Time: at}}
	urgent := agentmail.InboxMessage{ID: 201, Importance: "urgent", CreatedTS: agentmail.FlexTime{Time: at}}
	normal := agentmail.InboxMessage{ID: 301, CreatedTS: agentmail.FlexTime{Time: at}}
	readUrgent := agentmail.InboxMessage{ID: 401, Importance: "urgent", ReadAt: &readAt, CreatedTS: agentmail.FlexTime{Time: at}}
	step := 0
	publish := func(inbox []agentmail.InboxMessage) {
		t.Helper()
		step++
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project,
			normalizedRecipientMailFixture(at.Add(time.Duration(step)*time.Second), map[string][]agentmail.InboxMessage{"BlueLake": inbox}, true, true)); err != nil {
			t.Fatal(err)
		}
	}
	readEvents := func(cursor int64) []AttentionEvent {
		t.Helper()
		out, status := BuildEventsOutput(EventsOptions{Feed: feed, SinceCursor: cursor, Limit: 100})
		if status != 200 || !out.Success {
			t.Fatalf("robot events failed: status=%d output=%+v", status, out)
		}
		return out.Events
	}
	publish([]agentmail.InboxMessage{pending, urgent, normal, readUrgent})
	initial := readEvents(0)
	if len(initial) != 2 {
		t.Fatalf("initial pending and urgent items = %+v, want two", initial)
	}
	cursor := initial[len(initial)-1].Cursor
	normal.ID, readUrgent.ID = 302, 402
	publish([]agentmail.InboxMessage{readUrgent, normal, urgent, pending})
	if events := readEvents(cursor); len(events) != 0 {
		t.Fatalf("normal or already-read urgent mail changed actionable identity: %+v", events)
	}
	pending.ID = 102
	publish([]agentmail.InboxMessage{pending, urgent, normal, readUrgent})
	events := readEvents(cursor)
	if len(events) != 1 || events[0].ReasonCode != string(adapters.ReasonCoordinationPendingAck) ||
		!slices.Equal(attentionStringSliceDetail(events[0].Details, "message_ids"), []string{"102"}) {
		t.Fatalf("pending replacement changed the wrong category: %+v", events)
	}
	cursor = events[0].Cursor
	urgent.ID = 202
	publish([]agentmail.InboxMessage{pending, urgent, normal, readUrgent})
	events = readEvents(cursor)
	if len(events) != 1 || events[0].ReasonCode != string(adapters.ReasonCoordinationUrgentMail) ||
		!slices.Equal(attentionStringSliceDetail(events[0].Details, "message_ids"), []string{"202"}) {
		t.Fatalf("urgent replacement changed the wrong category: %+v", events)
	}
	cursor = events[0].Cursor
	publish([]agentmail.InboxMessage{urgent, pending, urgent, readUrgent, normal})
	if events := readEvents(cursor); len(events) != 0 {
		t.Fatalf("reordered duplicate urgent row produced new attention: %+v", events)
	}
}

func TestNormalizedRecipientMailRotatingRosterSurvivesRestart(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	store := openFastRobotStateStore(t, dbPath)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(func() { feed.Stop(); _ = store.Close() })
	at := time.Now().UTC()
	blue := []agentmail.InboxMessage{{ID: 101, AckRequired: true, Importance: "urgent", CreatedTS: agentmail.FlexTime{Time: at}}}
	red := []agentmail.InboxMessage{{ID: 201, AckRequired: true, Importance: "urgent", CreatedTS: agentmail.FlexTime{Time: at}}}
	full := map[string][]agentmail.InboxMessage{"BlueLake": blue, "RedFox": red}
	step := 0
	publish := func(inboxes map[string][]agentmail.InboxMessage, complete, restricted bool) {
		t.Helper()
		step++
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project,
			normalizedRecipientMailFixture(at.Add(time.Duration(step)*time.Second), inboxes, complete, restricted)); err != nil {
			t.Fatal(err)
		}
	}
	publish(full, true, false)
	cursor := feed.CurrentCursor()
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 4 {
		t.Fatalf("initial urgent and pending recipient alerts = %+v, err=%v; want four", rows, err)
	}
	for _, row := range rows {
		event := attentionEventFromStored(row)
		agents := attentionStringSliceDetail(event.Details, "agents")
		if len(agents) != 1 || (agents[0] != "BlueLake" && agents[0] != "RedFox") || attentionStringDetail(event.Details, "project_dir") != canonicalAttentionProject(project) {
			t.Fatalf("mail alert lost recipient or project identity: %+v", event)
		}
	}

	// Only the selected roster changes; each inbox still contains precisely
	// the same mail. The old aggregate key changed at every one of these steps.
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue}, true, true)
	publish(map[string][]agentmail.InboxMessage{"RedFox": red}, true, true)
	publish(map[string][]agentmail.InboxMessage{}, true, true)
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue}, false, true)
	feed.Stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	feed = NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	publish(full, true, false)
	publish(map[string][]agentmail.InboxMessage{"RedFox": red}, true, true)
	if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
		t.Fatalf("roster rotation or restart manufactured mail alerts: %+v err=%v", rows, err)
	}
	if result := checkAttentionConditionsWithFeed(feed, []string{WaitConditionAttention}, cursor, "", "operator"); result == nil || result.Met || result.NextCursor != cursor {
		t.Fatalf("unchanged recipient mail woke attention: %+v", result)
	}
}

func TestNormalizedRecipientMailObservedChangesPreserveOtherRecipients(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pending_ack", "urgent_mail"} {
		t.Run(kind, func(t *testing.T) {
			store := newTestAttentionStore(t)
			feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
			t.Cleanup(feed.Stop)
			project, at := t.TempDir(), time.Now().UTC()
			message := agentmail.InboxMessage{ID: 101, CreatedTS: agentmail.FlexTime{Time: at}, AckRequired: kind == "pending_ack"}
			if kind == "urgent_mail" {
				message.Importance = "urgent"
			}
			one, two := []agentmail.InboxMessage{message}, []agentmail.InboxMessage{message, message}
			two[1].ID = 102
			step := 0
			publish := func(inboxes map[string][]agentmail.InboxMessage, complete, restricted bool) {
				t.Helper()
				step++
				if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project,
					normalizedRecipientMailFixture(at.Add(time.Duration(step)*time.Second), inboxes, complete, restricted)); err != nil {
					t.Fatal(err)
				}
			}
			publish(map[string][]agentmail.InboxMessage{"BlueLake": one, "RedFox": one}, true, false)
			cursor := feed.CurrentCursor()
			if cursor != 2 {
				t.Fatalf("initial mail cursor=%d, want two recipient alerts", cursor)
			}
			// BlueLake was successfully read empty while another inbox failed.
			// This clears only BlueLake, despite the incomplete aggregate sweep.
			publish(map[string][]agentmail.InboxMessage{"BlueLake": {}}, false, true)
			publish(map[string][]agentmail.InboxMessage{"RedFox": one}, true, true)
			if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
				t.Fatalf("recipient resolution/omission manufactured alerts: %+v err=%v", rows, err)
			}

			// New work in a successfully read inbox must surface even while the
			// aggregate sweep remains partial. Repeated observations stay quiet.
			publish(map[string][]agentmail.InboxMessage{"BlueLake": one}, false, true)
			publish(map[string][]agentmail.InboxMessage{"BlueLake": one}, true, true)
			publish(map[string][]agentmail.InboxMessage{"BlueLake": two}, false, true)
			publish(map[string][]agentmail.InboxMessage{"BlueLake": two, "RedFox": one}, true, false)
			rows, err := store.GetAttentionEventsSince(cursor, 100)
			if err != nil || len(rows) != 2 {
				t.Fatalf("recipient reappearance/increase = %+v err=%v; want two alerts", rows, err)
			}
			for _, row := range rows {
				event := attentionEventFromStored(row)
				agents := attentionStringSliceDetail(event.Details, "agents")
				if len(agents) != 1 || agents[0] != "BlueLake" || attentionStringDetail(event.Details, "problem_kind") != kind {
					t.Fatalf("observing BlueLake changed another recipient's alert: %+v", event)
				}
			}
			if rows[0].Summary == rows[1].Summary {
				t.Fatal("recipient count increase was not reflected in its alert")
			}
		})
	}
}

func TestNormalizedRecipientMailConcurrentPublishersAndProjectIsolation(t *testing.T) {
	t.Parallel()
	project, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "attention.db")
	stores := make([]*state.Store, 4)
	feeds := make([]*AttentionFeed, len(stores))
	for i := range stores {
		if i == 0 {
			stores[i] = openFastRobotStateStore(t, dbPath)
		} else {
			var err error
			stores[i], err = state.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
		}
		feeds[i] = NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(stores[i]))
		feed, store := feeds[i], stores[i]
		t.Cleanup(func() { feed.Stop(); _ = store.Close() })
	}
	at := time.Now().UTC()
	inboxes := map[string][]agentmail.InboxMessage{
		"BlueLake": {{ID: 101, AckRequired: true, CreatedTS: agentmail.FlexTime{Time: at}}},
		"RedFox":   {{ID: 201, AckRequired: true, CreatedTS: agentmail.FlexTime{Time: at}}},
	}
	start, errs := make(chan struct{}), make(chan error, len(feeds))
	for i, feed := range feeds {
		go func() {
			<-start
			selected := inboxes
			if i < 2 {
				name := []string{"BlueLake", "RedFox"}[i]
				selected = map[string][]agentmail.InboxMessage{name: inboxes[name]}
			}
			errs <- publishNormalizedAttentionSignals(context.Background(), feed, stores[i], project,
				normalizedRecipientMailFixture(at.Add(time.Duration(i)*time.Millisecond), selected, true, i < 2))
		}()
	}
	close(start)
	for range feeds {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	rows, err := stores[0].GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 2 {
		t.Fatalf("concurrent roster observations = %+v err=%v; want one alert per recipient", rows, err)
	}
	cursor := rows[len(rows)-1].Cursor
	otherProject := t.TempDir()
	if err := publishNormalizedAttentionSignals(context.Background(), feeds[0], stores[0], otherProject,
		normalizedRecipientMailFixture(at.Add(time.Second), map[string][]agentmail.InboxMessage{"BlueLake": inboxes["BlueLake"]}, true, true)); err != nil {
		t.Fatal(err)
	}
	rows, err = stores[0].GetAttentionEventsSince(cursor, 100)
	if err != nil || len(rows) != 1 || attentionStringDetail(attentionEventFromStored(rows[0]).Details, "project_dir") != canonicalAttentionProject(otherProject) {
		t.Fatalf("same recipient in another project lost its independent alert: %+v err=%v", rows, err)
	}
}

func TestNormalizedRecipientMailPreservesAggregateBacklogThreshold(t *testing.T) {
	t.Parallel()
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	message := agentmail.InboxMessage{ID: 101, CreatedTS: agentmail.FlexTime{Time: at}}
	blue := []agentmail.InboxMessage{message, message}
	blue[1].ID = 102
	red := []agentmail.InboxMessage{message}
	red[0].ID = 201
	publish := func(inboxes map[string][]agentmail.InboxMessage, when time.Time) {
		t.Helper()
		signals := &adapters.AggregatedSignals{CollectedAt: when, Coordination: adapters.NormalizeCoordination(adapters.CoordinationInputs{
			InboxByAgent: inboxes, MailComplete: true, MailBacklogThreshold: 3, Now: when,
		})}
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, signals); err != nil {
			t.Fatal(err)
		}
	}
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue}, at)
	if cursor := feed.CurrentCursor(); cursor != 0 {
		t.Fatalf("below-threshold unread mail emitted attention at cursor %d", cursor)
	}
	// mail_backlog_threshold is per inbox: three unread across two inboxes,
	// neither holding three, is no backlog.
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue, "RedFox": red}, at.Add(time.Second))
	if cursor := feed.CurrentCursor(); cursor != 0 {
		t.Fatalf("a swarm total at the per-agent threshold emitted attention at cursor %d", cursor)
	}
	third := message
	third.ID = 103
	blue = append(blue, third)
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue, "RedFox": red}, at.Add(2*time.Second))
	publish(map[string][]agentmail.InboxMessage{"BlueLake": blue, "RedFox": red}, at.Add(3*time.Second))
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 1 || rows[0].ReasonCode != string(adapters.ReasonCoordinationMailBacklog) {
		t.Fatalf("an inbox at the threshold should emit exactly one aggregate backlog: %+v err=%v", rows, err)
	}
	event := attentionEventFromStored(rows[0])
	if agents := attentionStringSliceDetail(event.Details, "agents"); len(agents) != 1 || agents[0] != "BlueLake" || event.Summary != "1 agent(s) with 3 or more unread message(s)" {
		t.Fatalf("recipient observations changed aggregate backlog semantics: %+v", event)
	}
}

func TestNormalizedAttentionUnavailableWorkPreservesRecommendationBaseline(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	publish := func(signals *adapters.AggregatedSignals) {
		t.Helper()
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, signals); err != nil {
			t.Fatal(err)
		}
	}
	publish(normalizedAttentionFixture(at, "ready-A", 0))
	cursor := feed.Stats().NewestCursor
	if cursor != 1 {
		t.Fatalf("initial recommendation cursor=%d, want 1", cursor)
	}

	// rejectWorkSource leaves the Triage object allocated but empties its
	// recommendation. Unavailability is not proof that the ready item vanished.
	rejected := normalizedAttentionFixture(at.Add(time.Second), "", 0)
	rejected.Work.Available = false
	rejected.Work.Reason = "STALE_WORK_COORDINATION: tracker changed during collection"
	publish(rejected)
	// Even a retained, unverified candidate must not replace the baseline.
	unchecked := normalizedAttentionFixture(at.Add(2*time.Second), "unverified-B", 0)
	unchecked.Work.Available = false
	publish(unchecked)

	// A fresh process must read the saved baseline rather than announcing the
	// unchanged recommendation again after the source recovers.
	restarted := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(restarted.Stop)
	if err := publishNormalizedAttentionSignals(context.Background(), restarted, store, project, normalizedAttentionFixture(at.Add(3*time.Second), "ready-A", 0)); err != nil {
		t.Fatal(err)
	}
	if result := checkAttentionConditionsWithFeed(restarted, []string{WaitConditionAttention}, cursor, "", "operator"); result == nil || result.Met || result.NextCursor != cursor {
		t.Fatalf("source outage/recovery woke attention: %+v", result)
	}
	if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
		t.Fatalf("unavailable work changed durable events: %+v err=%v", rows, err)
	}

	// A successful empty result does clear the baseline. The same work becoming
	// relevant again then warrants one new event, followed by a quiet refresh.
	publish(normalizedAttentionFixture(at.Add(4*time.Second), "", 0))
	publish(normalizedAttentionFixture(at.Add(5*time.Second), "ready-A", 0))
	publish(normalizedAttentionFixture(at.Add(6*time.Second), "ready-A", 0))
	rows, err := store.GetAttentionEventsSince(cursor, 100)
	if err != nil || len(rows) != 1 || rows[0].EventType != string(EventTypeBeadUpdated) {
		t.Fatalf("authoritative work reactivation must publish once: %+v err=%v", rows, err)
	}
}

func TestNormalizedAttentionIncompleteMailDoesNotErasePendingAcknowledgement(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	publish := func(signals *adapters.AggregatedSignals) {
		t.Helper()
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, signals); err != nil {
			t.Fatal(err)
		}
	}
	publish(normalizedAttentionFixture(at, "", 106))
	cursor := feed.Stats().NewestCursor
	if cursor != 1 {
		t.Fatalf("initial mail cursor=%d, want 1", cursor)
	}

	// Exercise the real normalizer: a local handoff leaves the aggregate
	// section available while Agent Mail itself is unavailable.
	unavailable := normalizedAttentionFixture(at.Add(time.Second), "", 0)
	unavailable.Coordination = adapters.NormalizeCoordination(adapters.CoordinationInputs{
		Handoff: &handoff.Handoff{Session: "proj", Status: "complete", Goal: "Review work", Now: "Wait for mail"},
		Reason:  "agent mail unavailable", Now: at.Add(time.Second),
	})
	if !unavailable.Coordination.Available || unavailable.Coordination.MailComplete {
		t.Fatalf("fixture did not reproduce partial source authority: %+v", unavailable.Coordination)
	}
	publish(unavailable)

	// A failed/omitted BlueLake read cannot change its baseline. A successful
	// empty read of another recipient has authority only over that recipient.
	partial := &adapters.AggregatedSignals{CollectedAt: at.Add(2 * time.Second), Coordination: adapters.NormalizeCoordination(adapters.CoordinationInputs{
		InboxByAgent: map[string][]agentmail.InboxMessage{"RedFox": {}},
		MailComplete: false, MailScopeRestricted: true, Reason: "agent mail inbox enrichment timed out", Now: at.Add(2 * time.Second),
	})}
	publish(partial)
	// An aggregate count without an observed recipient is not an inbox read.
	// Even a complete marker must not invent recipient evidence from it.
	aggregateOnly := normalizedAttentionFixture(at.Add(3*time.Second), "", 17)
	aggregateOnly.Coordination.Mail.ByAgent = nil
	publish(aggregateOnly)
	publish(normalizedAttentionFixture(at.Add(4*time.Second), "", 106))
	if result := checkAttentionConditionsWithFeed(feed, []string{WaitConditionAttention}, cursor, "", "operator"); result == nil || result.Met || result.NextCursor != cursor {
		t.Fatalf("incomplete mail sweep/recovery woke attention: %+v", result)
	}
	if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
		t.Fatalf("incomplete mail produced phantom durable events: %+v err=%v", rows, err)
	}

	// A successful empty BlueLake read clears its own baseline even while
	// other inboxes fail. Missing Mail after an outage has no such authority.
	empty := &adapters.AggregatedSignals{CollectedAt: at.Add(5 * time.Second), Coordination: adapters.NormalizeCoordination(adapters.CoordinationInputs{
		InboxByAgent: map[string][]agentmail.InboxMessage{"BlueLake": {}},
		MailComplete: false, MailScopeRestricted: true, Now: at.Add(5 * time.Second),
	})}
	if empty.Coordination.Mail == nil || empty.Coordination.MailComplete || len(empty.Coordination.Mail.ByAgent) != 1 || len(empty.Coordination.Problems) != 0 {
		t.Fatalf("authoritative recipient-empty fixture is invalid: %+v", empty.Coordination)
	}
	publish(empty)
	publish(normalizedAttentionFixture(at.Add(6*time.Second), "", 106))
	publish(normalizedAttentionFixture(at.Add(7*time.Second), "", 106))
	rows, err := store.GetAttentionEventsSince(cursor, 100)
	if err != nil || len(rows) != 1 || rows[0].EventType != string(EventTypeMailAckRequired) {
		t.Fatalf("authoritative mail reactivation must publish once: %+v err=%v", rows, err)
	}
}

func TestNormalizedAttentionHealthObservationAgeDoesNotReemit(t *testing.T) {
	store := newTestAttentionStore(t)
	feed := NewAttentionFeed(AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, WithAttentionStore(store))
	t.Cleanup(feed.Stop)
	project, at := t.TempDir(), time.Now().UTC()
	signals := normalizedAttentionFixture(at, "", 0)
	info := adapters.SourceInfo{
		Name: "work_coordination", Available: false, Fresh: false, Degraded: true,
		ReasonCode: adapters.ReasonHealthSourceUnavailable, DegradedReason: "collection failed",
		LastError: "agent mail unavailable", UpdatedAt: at.Add(-time.Minute).Format(time.RFC3339Nano),
		AgeMs: 60000, DegradedSince: at.Format(time.RFC3339Nano),
	}
	signals.Health = &adapters.SourceHealthSection{Sources: map[string]adapters.SourceInfo{"work_coordination": info}}
	publish := func() {
		t.Helper()
		if err := publishNormalizedAttentionSignals(context.Background(), feed, store, project, signals); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	cursor := feed.Stats().NewestCursor
	if cursor != 1 {
		t.Fatalf("initial health cursor=%d, want 1", cursor)
	}

	signals.CollectedAt = at.Add(5 * time.Second)
	info.AgeMs = 65000
	info.UpdatedAt = at.Add(-30 * time.Second).Format(time.RFC3339Nano)
	info.DegradedSince = at.Add(5 * time.Second).Format(time.RFC3339Nano)
	signals.Health.Sources["work_coordination"] = info
	publish()
	if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
		t.Fatalf("observation timestamps or age re-emitted unchanged health: %+v err=%v", rows, err)
	}

	// Real source evidence must still change the event fingerprint.
	signals.CollectedAt = at.Add(6 * time.Second)
	info.LastError = "tracker export is malformed"
	signals.Health.Sources["work_coordination"] = info
	publish()
	signals.CollectedAt = at.Add(7 * time.Second)
	publish()
	rows, err := store.GetAttentionEventsSince(cursor, 100)
	if err != nil || len(rows) != 1 || rows[0].EventType != string(EventTypeHealthChange) {
		t.Fatalf("material source-health change must publish once: %+v err=%v", rows, err)
	}
}
