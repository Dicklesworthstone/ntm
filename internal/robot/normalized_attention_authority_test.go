package robot

import (
	"context"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
)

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

	// A partial inbox sweep can report a different count, but it cannot prove
	// that the complete project's pending-ack item changed or disappeared.
	partial := normalizedAttentionFixture(at.Add(2*time.Second), "", 17)
	partial.Coordination.MailComplete = false
	partial.Coordination.Handoff = unavailable.Coordination.Handoff
	partial.Coordination.Reason = "agent mail inbox enrichment timed out"
	publish(partial)
	publish(normalizedAttentionFixture(at.Add(3*time.Second), "", 106))
	if result := checkAttentionConditionsWithFeed(feed, []string{WaitConditionAttention}, cursor, "", "operator"); result == nil || result.Met || result.NextCursor != cursor {
		t.Fatalf("incomplete mail sweep/recovery woke attention: %+v", result)
	}
	if rows, err := store.GetAttentionEventsSince(cursor, 100); err != nil || len(rows) != 0 {
		t.Fatalf("incomplete mail produced phantom durable events: %+v err=%v", rows, err)
	}

	// A complete successful empty mail collection carries different authority
	// from Mail=nil after an outage, even when both produce zero problems.
	empty := normalizedAttentionFixture(at.Add(4*time.Second), "", 0)
	empty.Coordination = adapters.NormalizeCoordination(adapters.CoordinationInputs{MailComplete: true, Now: at.Add(4 * time.Second)})
	if empty.Coordination.Mail == nil || !empty.Coordination.MailComplete || len(empty.Coordination.Problems) != 0 {
		t.Fatalf("authoritative empty mail fixture is invalid: %+v", empty.Coordination)
	}
	publish(empty)
	publish(normalizedAttentionFixture(at.Add(5*time.Second), "", 106))
	publish(normalizedAttentionFixture(at.Add(6*time.Second), "", 106))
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
