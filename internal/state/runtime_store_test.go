package state

// Coverage for runtime-store primitives that gate actions rather than merely
// record progress.

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// TestClaimWatermarkRejectsConcurrentClaim covers watermarks that gate an
// ACTION rather than record progress. The CAAM failover checker reads the
// per-pane switch watermark, then runs its remaining gates — including a real
// `caam list --json` subprocess — and only then records. Nothing stops two
// `ntm coordinator run` processes watching one session, so both could read
// "not recently switched", both pass every gate, and both rotate the same
// pane seconds apart, breaking the one-hour cooldown the gate documents.
func TestClaimWatermarkRejectsConcurrentClaim(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	const wmType, scope = "caam_failover", "sess:cc_1"
	seed := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	if err := store.SetWatermark(&OutputWatermark{
		WatermarkType: wmType, Scope: scope, LastTs: &seed,
		CreatedAt: seed, UpdatedAt: seed,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Both coordinators read the same watermark and decide to switch.
	observed, err := store.GetWatermark(wmType, scope)
	if err != nil || observed == nil || observed.LastTs == nil {
		t.Fatalf("read: %v (wm=%+v)", err, observed)
	}
	expected := *observed.LastTs

	firstAt := time.Now().UTC().Truncate(time.Second)
	claimed, err := store.ClaimWatermark(&OutputWatermark{
		WatermarkType: wmType, Scope: scope, LastTs: &firstAt,
		CreatedAt: firstAt, UpdatedAt: firstAt,
	}, &expected)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if !claimed {
		t.Fatal("the first claimant must win an uncontended slot")
	}

	secondAt := firstAt.Add(2 * time.Second)
	claimed, err = store.ClaimWatermark(&OutputWatermark{
		WatermarkType: wmType, Scope: scope, LastTs: &secondAt,
		CreatedAt: secondAt, UpdatedAt: secondAt,
	}, &expected)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if claimed {
		t.Error("a peer claimed the same cooldown slot; the pane would be rotated twice inside the cooldown")
	}

	final, err := store.GetWatermark(wmType, scope)
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	if !final.LastTs.Equal(firstAt) {
		t.Errorf("watermark = %v, want the first claimant's %v", final.LastTs, firstAt)
	}
}

// TestClaimWatermarkFirstClaimantWinsEmptySlot covers the no-row case: two
// processes that both saw no watermark must not both believe they claimed it.
func TestClaimWatermarkFirstClaimantWinsEmptySlot(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	const wmType, scope = "caam_failover", "sess:cc_2"
	first := time.Now().UTC().Truncate(time.Second)
	ok, err := store.ClaimWatermark(&OutputWatermark{
		WatermarkType: wmType, Scope: scope, LastTs: &first,
		CreatedAt: first, UpdatedAt: first,
	}, nil)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if !ok {
		t.Fatal("claiming an empty slot must succeed")
	}

	second := first.Add(time.Second)
	ok, err = store.ClaimWatermark(&OutputWatermark{
		WatermarkType: wmType, Scope: scope, LastTs: &second,
		CreatedAt: second, UpdatedAt: second,
	}, nil)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if ok {
		t.Error("a second claimant that also saw no row took the slot as well")
	}
}

func TestRuntimeAgentContextPercentRoundTripsUnknownAndZero(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	if err := store.UpsertRuntimeSession(&RuntimeSession{Name: "context", CollectedAt: now, StaleAfter: expires}); err != nil {
		t.Fatal(err)
	}
	zero, measured := 0.0, 73.5
	for _, mode := range []string{"direct", "transaction"} {
		t.Run(mode, func(t *testing.T) {
			agent := &RuntimeAgent{
				ID: "context:" + mode, SessionName: "context", Pane: mode,
				AgentType: "claude", State: AgentStateIdle, HealthStatus: HealthStatusHealthy,
				CollectedAt: now, StaleAfter: expires,
			}
			for _, want := range []*float64{nil, &zero, &measured, nil} {
				agent.ContextPercent = want
				var err error
				if mode == "transaction" {
					err = store.Transaction(func(tx *Tx) error { return tx.UpsertRuntimeAgent(agent) })
				} else {
					err = store.UpsertRuntimeAgent(agent)
				}
				if err != nil {
					t.Fatal(err)
				}
				byID, err := store.GetRuntimeAgent(agent.ID)
				if err != nil || byID == nil {
					t.Fatalf("GetRuntimeAgent: %+v, %v", byID, err)
				}
				rows, err := store.GetRuntimeAgentsBySession("context")
				if err != nil {
					t.Fatal(err)
				}
				var listed *RuntimeAgent
				for i := range rows {
					if rows[i].ID == agent.ID {
						listed = &rows[i]
					}
				}
				if listed == nil {
					t.Fatalf("agent %s missing from fresh session rows", agent.ID)
				}
				for _, got := range []*RuntimeAgent{byID, listed} {
					if (got.ContextPercent == nil) != (want == nil) {
						t.Fatalf("context presence = %v, want %v", got.ContextPercent, want)
					}
					if want != nil && *got.ContextPercent != *want {
						t.Fatalf("context = %v, want %v", *got.ContextPercent, *want)
					}
				}
			}
		})
	}
	// Rows written by an older binary omit the new column. Missing evidence
	// must read as unknown rather than as a measured empty context.
	if _, err := store.db.Exec("INSERT INTO runtime_agents (id, session_name, pane, agent_type, collected_at, stale_after) VALUES (?, ?, ?, ?, ?, ?)",
		"context:legacy", "context", "legacy", "claude", now, expires); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.GetRuntimeAgent("context:legacy")
	if err != nil || legacy == nil || legacy.ContextPercent != nil {
		t.Fatalf("legacy context should remain unknown: %+v, %v", legacy, err)
	}
}

func TestRunGCCompactsAuditDecisionLogAndGetDecisionHistoryFilters(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	empty, err := store.GetDecisionHistory("nonexistent", "", 10)
	if err != nil {
		t.Fatalf("GetDecisionHistory empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty decisions = %#v, want non-nil empty slice", empty)
	}

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for i := 0; i < 12; i++ {
		entityType := "attention_item"
		if i%2 == 1 {
			entityType = "approval"
		}
		_, err := store.RecordAuditDecision(&AuditDecision{
			DecisionType: "ack",
			DecisionAt:   base.Add(time.Duration(i) * time.Second),
			ActorType:    "user",
			ActorID:      "operator",
			EntityType:   entityType,
			EntityID:     fmt.Sprintf("item-%02d", i),
			Reason:       "routine triage",
		})
		if err != nil {
			t.Fatalf("RecordAuditDecision(%d): %v", i, err)
		}
	}

	all, err := store.GetDecisionHistory("", "", 0)
	if err != nil {
		t.Fatalf("GetDecisionHistory all: %v", err)
	}
	if len(all) != 12 {
		t.Fatalf("len(all) = %d, want 12", len(all))
	}
	if all[0].EntityID != "item-11" {
		t.Fatalf("newest decision = %q, want item-11", all[0].EntityID)
	}

	onlyAttention, err := store.GetDecisionHistory("attention_item", "", 0)
	if err != nil {
		t.Fatalf("GetDecisionHistory filtered by type: %v", err)
	}
	if len(onlyAttention) != 6 {
		t.Fatalf("len(onlyAttention) = %d, want 6", len(onlyAttention))
	}

	gcRes, err := store.RunGC(RuntimeGCConfig{MaxAuditDecisionRows: 5})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if gcRes.CompactedAuditDecisions != 7 {
		t.Fatalf("CompactedAuditDecisions = %d, want 7", gcRes.CompactedAuditDecisions)
	}

	remaining, err := store.GetDecisionHistory("", "", 0)
	if err != nil {
		t.Fatalf("GetDecisionHistory after GC: %v", err)
	}
	if len(remaining) != 5 {
		t.Fatalf("len(remaining) = %d, want 5", len(remaining))
	}
	if remaining[0].EntityID != "item-11" || remaining[4].EntityID != "item-07" {
		t.Fatalf("remaining window = [%s..%s], want [item-11..item-07]", remaining[0].EntityID, remaining[4].EntityID)
	}
}

func TestRuntimeStore_GetRecentAttentionEventsAndDedupLookup(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	now := time.Now().UTC()
	for i := 1; i <= 125; i++ {
		sess := "alpha"
		if i%2 == 0 {
			sess = "beta"
		}
		dedup := fmt.Sprintf("key-%03d", i)
		if i == 121 {
			dedup = "repeated-key"
		}
		if i == 125 {
			dedup = "repeated-key"
		}
		_, err := store.AppendAttentionEvent(&StoredAttentionEvent{
			Ts:            now.Add(time.Duration(i) * time.Second),
			SessionName:   sess,
			Pane:          "%1",
			Category:      "agent",
			EventType:     "agent.error",
			Source:        "test",
			Actionability: ActionabilityActionRequired,
			Severity:      SeverityWarning,
			Summary:       fmt.Sprintf("event %d", i),
			DedupKey:      dedup,
			DedupCount:    1,
		})
		if err != nil {
			t.Fatalf("AppendAttentionEvent(%d): %v", i, err)
		}
	}

	recent, err := store.GetRecentAttentionEvents(5, "", "")
	if err != nil {
		t.Fatalf("GetRecentAttentionEvents(all): %v", err)
	}
	if len(recent) != 5 || recent[0].Cursor != 125 || recent[4].Cursor != 121 {
		t.Fatalf("unexpected recent tail: len=%d first=%d last=%d", len(recent), recent[0].Cursor, recent[len(recent)-1].Cursor)
	}

	alphaRecent, err := store.GetRecentAttentionEvents(3, "alpha", "")
	if err != nil {
		t.Fatalf("GetRecentAttentionEvents(alpha): %v", err)
	}
	if len(alphaRecent) != 3 || alphaRecent[0].Cursor != 125 || alphaRecent[1].Cursor != 123 || alphaRecent[2].Cursor != 121 {
		t.Fatalf("unexpected alpha tail: %+v", alphaRecent)
	}

	latest, err := store.GetLatestAttentionEventByDedupKey("repeated-key")
	if err != nil || latest == nil || latest.Cursor != 125 {
		t.Fatalf("GetLatestAttentionEventByDedupKey = %+v, %v; want cursor 125", latest, err)
	}
	missing, err := store.GetLatestAttentionEventByDedupKey("nonexistent-key")
	if err != nil || missing != nil {
		t.Fatalf("missing dedup key = %+v, %v; want nil, nil", missing, err)
	}
}

func attentionStreamStores(t *testing.T) (*Store, *Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Migrate(); err != nil {
		t.Fatal(err)
	}
	reader, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return reader, writer
}

func appendAttentionStreamFixture(t *testing.T, store *Store, summary string, expiry *time.Time) int64 {
	t.Helper()
	cursor, err := store.AppendAttentionEvent(&StoredAttentionEvent{
		Ts: time.Now().UTC(), SessionName: "proj", Pane: "%4", Category: "bead",
		EventType: "bead.updated", Source: "tracker", Actionability: ActionabilityInteresting,
		Severity: SeverityInfo, ReasonCode: "TRACKER_STATUS_CHANGED", Summary: summary,
		Details: `{"status":"rework"}`, NextActions: `[{"action":"robot-bead-show"}]`,
		DedupKey: "bead:review", DedupCount: 1, ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cursor
}

func TestRuntimeStore_ReadAttentionStreamPageBoundsAndEligibility(t *testing.T) {
	t.Parallel()
	reader, writer := attentionStreamStores(t)
	expiredAt, retainedUntil := time.Now().Add(-time.Minute).UTC(), time.Now().Add(time.Hour).UTC()
	appendAttentionStreamFixture(t, writer, "expired", &expiredAt)
	first := appendAttentionStreamFixture(t, writer, "first retained", &retainedUntil)
	last := appendAttentionStreamFixture(t, writer, "last retained", nil)

	window, events, err := reader.ReadAttentionStreamPage(0, 1)
	if err != nil || window.OldestCursor != first || window.NewestCursor != last || window.EventCount != 2 || len(events) != 1 || events[0].Cursor != first {
		t.Fatalf("bounded page window=%+v events=%+v err=%v", window, events, err)
	}
	event := events[0]
	if event.Ts.IsZero() || event.SessionName != "proj" || event.Pane != "%4" || event.EventType != "bead.updated" || event.ReasonCode != "TRACKER_STATUS_CHANGED" || event.Details != `{"status":"rework"}` || event.NextActions != `[{"action":"robot-bead-show"}]` || event.DedupKey != "bead:review" || event.ExpiresAt == nil || !event.ExpiresAt.Equal(retainedUntil) {
		t.Fatalf("stream page lost stored fields: %+v", event)
	}
	window, events, err = reader.ReadAttentionStreamPage(first, 1)
	if err != nil || len(events) != 1 || events[0].Cursor != last || events[0].ExpiresAt != nil || window.LastEventAt == nil || !window.LastEventAt.Equal(events[0].Ts) {
		t.Fatalf("second page window=%+v events=%+v err=%v", window, events, err)
	}
	for _, since := range []int64{-1, last} {
		window, events, err = reader.ReadAttentionStreamPage(since, 10)
		if err != nil || len(events) != 0 || window.OldestCursor != first || window.NewestCursor != last || window.EventCount != 2 {
			t.Fatalf("empty page after %d lost metadata: window=%+v events=%+v err=%v", since, window, events, err)
		}
	}
	window, events, err = reader.ReadAttentionStreamPage(0, 0)
	if err != nil || len(events) != window.EventCount || len(events) != 2 {
		t.Fatalf("default page limit or eligibility mismatch: window=%+v events=%+v err=%v", window, events, err)
	}
	var count int
	if err := reader.db.QueryRow("SELECT COUNT(*) FROM attention_events").Scan(&count); err != nil || count != 3 {
		t.Fatalf("stream read unexpectedly ran GC: count=%d err=%v", count, err)
	}
}

func TestRuntimeStore_ReadAttentionStreamPageRetainsHeadAfterExternalGC(t *testing.T) {
	t.Parallel()
	reader, writer := attentionStreamStores(t)
	expiredAt := time.Now().Add(-time.Minute).UTC()
	first := appendAttentionStreamFixture(t, writer, "first expired", &expiredAt)
	head := appendAttentionStreamFixture(t, writer, "last expired", &expiredAt)
	if deleted, err := writer.GCExpiredEvents(); err != nil || deleted != 2 {
		t.Fatalf("external GC deleted=%d err=%v", deleted, err)
	}
	for _, since := range []int64{first, head, -1} {
		window, events, err := reader.ReadAttentionStreamPage(since, 1)
		if err != nil || len(events) != 0 || window.EventCount != 0 || window.OldestCursor != 0 || window.NewestCursor != head {
			t.Fatalf("full GC reset the durable boundary after %d: window=%+v events=%+v err=%v", since, window, events, err)
		}
		if since == first && !window.CursorExpired(since) {
			t.Fatal("full GC hid the unread expired suffix")
		}
		if since == head && window.CursorExpired(since) {
			t.Fatal("an already-consumed empty tail should remain a valid boundary")
		}
	}
	if window, err := reader.GetAttentionReplayWindow(); err != nil || window.NewestCursor != head || !window.CursorExpired(first) {
		t.Fatalf("ordinary replay window lost the sequence high-water: %+v err=%v", window, err)
	}
	next := appendAttentionStreamFixture(t, writer, "after GC", nil)
	window, events, err := reader.ReadAttentionStreamPage(head, 10)
	if err != nil || next <= head || window.NewestCursor != next || window.CursorExpired(head) || len(events) != 1 || events[0].Cursor != next {
		t.Fatalf("post-GC continuation window=%+v events=%+v err=%v", window, events, err)
	}
}

func TestRuntimeStore_ReadAttentionStreamPageDoesNotReserveWriter(t *testing.T) {
	t.Parallel()
	reader, writer := attentionStreamStores(t)
	first := appendAttentionStreamFixture(t, writer, "first", nil)
	head := appendAttentionStreamFixture(t, writer, "last", nil)
	conn, err := writer.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(t.Context(), "ROLLBACK") }()
	// The peer has an uncommitted expiry change and holds the only writer
	// reservation. Stream reads must still see a consistent committed page.
	if _, err := conn.ExecContext(t.Context(), "UPDATE attention_events SET expires_at = ?", time.Now().Add(-time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}
	window, events, err := reader.ReadAttentionStreamPage(0, 10)
	if err != nil || window.EventCount != 2 || window.OldestCursor != first || window.NewestCursor != head || len(events) != 2 {
		t.Fatalf("read under held writer reservation window=%+v events=%+v err=%v", window, events, err)
	}
	if _, err := conn.ExecContext(t.Context(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := writer.GCExpiredEvents(); err != nil || deleted != 2 {
		t.Fatalf("committed external GC deleted=%d err=%v", deleted, err)
	}
	window, events, err = reader.ReadAttentionStreamPage(first, 10)
	if err != nil || len(events) != 0 || window.EventCount != 0 || window.NewestCursor != head || !window.CursorExpired(first) {
		t.Fatalf("post-GC read lost the expired suffix: window=%+v events=%+v err=%v", window, events, err)
	}
}
