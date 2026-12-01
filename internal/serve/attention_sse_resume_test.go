package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot"
)

func TestAttentionSSEReconnectReplaysEventsMissedWhileOffline(t *testing.T) {
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour})
	t.Cleanup(feed.Stop)
	s := &Server{attentionFeed: feed}
	publish := func(summary string) string {
		event := feed.Append(robot.AttentionEvent{Category: robot.EventCategoryAlert, Type: robot.EventTypeAlertWarning, Summary: summary})
		return strconv.FormatInt(event.Cursor, 10)
	}
	connect := func(url, lastID string, wantFrames int) []sseTestFrame {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		rec := &sseTestRecorder{ResponseRecorder: httptest.NewRecorder()}
		rec.onFlush = func() {
			if len(readSSETestFrames(t, rec.Body.String())) >= wantFrames {
				cancel()
			}
		}
		s.handleAttentionStreamV1(rec, req)
		frames := readSSETestFrames(t, rec.Body.String())
		if rec.Code != http.StatusOK || len(frames) != wantFrames || ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("reconnect with ID %q returned %d: %s", lastID, rec.Code, rec.Body.String())
		}
		return frames
	}

	const liveURL = "/api/v1/attention/stream?since_cursor=-1&heartbeat=0"
	initial := publish("before connection")
	first := connect(liveURL, "", 1)
	if first[0].event != "connected" || first[0].id != initial {
		t.Fatalf("live-only connection should capture current cursor %s: %+v", initial, first)
	}
	second := publish("while offline")
	third := publish("still offline")
	resumed := connect(liveURL, first[0].id, 3)
	for i, want := range []string{initial, second, third} {
		if resumed[i].id != want || (i > 0 && resumed[i].event != "attention") {
			t.Fatalf("resumed frame %d = %+v, want cursor %s", i, resumed[i], want)
		}
	}
	// A new history reader must not checkpoint the feed head before replay.
	history := connect("/api/v1/attention/stream?since_cursor=0&heartbeat=0", "", 4)
	if history[0].id != "0" {
		t.Fatalf("connected frame skipped unread history: %+v", history[0])
	}
}

func TestAttentionSSERejectsInvalidReconnectID(t *testing.T) {
	for _, ids := range [][]string{{"-1"}, {"abc"}, {"9223372036854775808"}, {"1", "2"}} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/attention/stream?since_cursor=-1", nil)
		for _, id := range ids {
			req.Header.Add("Last-Event-ID", id)
		}
		rec := httptest.NewRecorder()
		(&Server{}).handleAttentionStreamV1(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("invalid Last-Event-ID %v: status %d", ids, rec.Code)
		}
	}
}
