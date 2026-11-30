package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Dicklesworthstone/ntm/internal/robot"
)

func TestAttentionReplayOverflowDrainsPrefixBeforeReconnect(t *testing.T) {
	t.Parallel()
	events := []robot.AttentionEvent{
		{Cursor: 1, Type: "mail.pending"},
		{Cursor: 2, Type: "mail.pending"},
		{Cursor: 3, Type: "mail.pending"},
	}
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		feed := &fakeAttentionStreamFeed{
			stats:        robot.JournalStats{Count: 3, OldestCursor: 1, NewestCursor: 3, RetentionPeriod: time.Hour},
			replayEvents: events, replayNewest: 3,
		}
		client := &WSClient{
			conn: conn, send: make(chan []byte, 2), topics: make(map[string]struct{}),
			attentionFeed: feed, attentionOverflow: make(chan struct{}, 1),
		}
		_, request, err := conn.ReadMessage()
		if err != nil {
			_ = conn.Close()
			t.Errorf("read subscribe: %v", err)
			return
		}
		// Hold the writer until the subscribe finishes to saturate a known queue.
		client.handleMessage(request)
		if len(client.attentionOverflow) == 0 {
			close(client.send)
		}
		client.writePump()
	}))
	defer server.Close()

	read := func(since int, wantClose int) []map[string]any {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if err := conn.WriteJSON(WSMessage{Type: WSMsgSubscribe, RequestID: "resume",
			Data: map[string]any{"topics": []string{"attention"}, "since_cursor": since},
		}); err != nil {
			t.Fatal(err)
		}
		var frames []map[string]any
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, wantClose) {
					t.Fatalf("read since %d: %v", since, err)
				}
				return frames
			}
			for _, line := range strings.Split(string(data), "\n") {
				var frame map[string]any
				if err := json.Unmarshal([]byte(line), &frame); err != nil {
					t.Fatal(err)
				}
				frames = append(frames, frame)
			}
		}
	}

	first := read(0, websocket.CloseTryAgainLater)
	if len(first) != 2 || first[0]["seq"] != float64(1) || first[1]["seq"] != float64(2) {
		t.Fatalf("partial replay must deliver only its ordered prefix: %#v", first)
	}
	next := read(int(first[1]["seq"].(float64)), websocket.CloseNoStatusReceived)
	if len(next) != 2 || next[0]["seq"] != float64(3) || next[1]["type"] != "ack" {
		t.Fatalf("resumed replay must deliver the missing event and acknowledge: %#v", next)
	}
}

func TestAttentionLiveOverflowCannotAdvanceCursor(t *testing.T) {
	t.Parallel()
	sub := &WSAttentionSub{Active: true}
	client := &WSClient{attentionSub: sub, send: make(chan []byte, 1), attentionOverflow: make(chan struct{}, 1)}
	client.deliverAttentionEvent(robot.AttentionEvent{Cursor: 1, Type: "mail.pending"}, sub)
	client.deliverAttentionEvent(robot.AttentionEvent{Cursor: 2, Type: "mail.pending"}, sub)
	<-client.send
	client.deliverAttentionEvent(robot.AttentionEvent{Cursor: 3, Type: "mail.pending"}, sub)
	if sub.Active || sub.Cursor != 1 || sub.DroppedCount != 1 || len(client.attentionOverflow) != 1 || len(client.send) != 0 {
		t.Fatalf("live delivery crossed a missing cursor: %+v", sub)
	}
}

func TestAttentionBufferedLiveOverflowRejectsSubscribe(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	unblock := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer unblock()
	barrier := &wiringAttentionMarshalBarrier{entered: make(chan struct{}), release: release}
	feed := &fakeAttentionStreamFeed{
		stats:        robot.JournalStats{Count: 1, OldestCursor: 1, NewestCursor: 1, RetentionPeriod: time.Hour},
		replayEvents: []robot.AttentionEvent{{Cursor: 1, Type: "mail.pending", Details: map[string]any{"diagnostic": barrier}}},
		replayNewest: 1,
	}
	client := &WSClient{topics: make(map[string]struct{}), send: make(chan []byte, 1), attentionOverflow: make(chan struct{}, 1)}
	t.Cleanup(client.cancelAttentionSubscription)
	completed := make(chan map[string]any, 1)
	go func() {
		completed <- client.handleAttentionSubscribeWithFeed(feed, WSMessage{Data: map[string]any{"since_cursor": 0}}, []string{"attention"})
	}()
	select {
	case <-barrier.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("replay did not reach the serialization barrier")
	}
	feed.emit(robot.AttentionEvent{Cursor: 2, Type: "mail.pending"})
	// Hold historical replay until the asynchronous reader has actually
	// buffered the live frame. The one-slot send queue then admits cursor 1
	// and must reject cursor 2 before acknowledging the subscription.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		client.attentionSubMu.Lock()
		buffered := client.attentionSub != nil && len(client.attentionSub.pendingLive) == 1
		client.attentionSubMu.Unlock()
		if buffered {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("live event was not buffered while replay was blocked")
		case <-ticker.C:
		}
	}
	unblock()
	var result map[string]any
	select {
	case result = <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("subscription did not finish after releasing replay")
	}
	if result["error_code"] != "ATTENTION_BACKPRESSURE" || result["subscribed"] != nil || feed.hasSubscriber() || len(client.attentionOverflow) != 1 {
		t.Fatalf("overflow while draining buffered live frame: %v", result)
	}
	if frame := queuedWSReplayFrame(t, client); frame["seq"] != float64(1) || len(client.send) != 0 {
		t.Fatalf("overflow did not preserve exactly the admitted replay prefix: %v", frame)
	}
}

func TestAttentionBufferedLiveHonorsTopicRemovalDuringReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		topics     []string
		remove     string
		wantSeq    []int64
		wantTopics []string
	}{
		{name: "scoped_route_removed", topics: []string{"attention:removed", "attention:keep"}, remove: "attention:removed", wantSeq: []int64{1, 3}, wantTopics: []string{"attention:keep", "attention:keep"}},
		{name: "scoped_route_removed_wildcard_remains", topics: []string{"attention:removed", "attention"}, remove: "attention:removed", wantSeq: []int64{1, 3}, wantTopics: []string{"attention", "attention"}},
		{name: "wildcard_route_removed", topics: []string{"attention", "attention:keep"}, remove: "attention", wantSeq: []int64{1, 3}, wantTopics: []string{"attention:keep", "attention:keep"}},
		{name: "star_wildcard_remains", topics: []string{"attention", "attention:*"}, remove: "attention", wantSeq: []int64{1, 2, 3}, wantTopics: []string{"attention", "attention", "attention"}},
		{name: "plain_wildcard_remains", topics: []string{"attention:*", "attention"}, remove: "attention:*", wantSeq: []int64{1, 2, 3}, wantTopics: []string{"attention", "attention", "attention"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			unblock := func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}
			defer unblock()
			barrier := &wiringAttentionMarshalBarrier{entered: make(chan struct{}), release: release}
			feed := &fakeAttentionStreamFeed{
				stats:        robot.JournalStats{Count: 1, OldestCursor: 1, NewestCursor: 1, RetentionPeriod: time.Hour},
				replayEvents: []robot.AttentionEvent{{Cursor: 1, Session: "keep", Type: "mail.pending", Details: map[string]any{"diagnostic": barrier}}},
				replayNewest: 1,
			}
			client := &WSClient{topics: make(map[string]struct{}), send: make(chan []byte, 8), attentionOverflow: make(chan struct{}, 1)}
			t.Cleanup(client.cancelAttentionSubscription)
			completed := make(chan map[string]any, 1)
			go func() {
				completed <- client.handleAttentionSubscribeWithFeed(feed, WSMessage{Data: map[string]any{"since_cursor": 0}}, tc.topics)
			}()
			select {
			case <-barrier.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("replay did not reach the serialization barrier")
			}
			feed.emit(robot.AttentionEvent{Cursor: 2, Session: "removed", Type: "mail.pending"})
			feed.emit(robot.AttentionEvent{Cursor: 3, Session: "keep", Type: "mail.pending"})
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				client.attentionSubMu.Lock()
				buffered := client.attentionSub != nil && len(client.attentionSub.pendingLive) == 2
				client.attentionSubMu.Unlock()
				if buffered {
					break
				}
				select {
				case <-deadline.C:
					t.Fatal("live frames were not buffered while replay was blocked")
				case <-ticker.C:
				}
			}
			// Exercise the same topic removal used by an unsubscribe request
			// after both routes have been serialized but before they are sent.
			client.removeAttentionTopics([]string{tc.remove})
			unblock()
			select {
			case result := <-completed:
				if result["subscribed"] != true || result["error_code"] != nil {
					t.Fatalf("remaining subscription failed: %v", result)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("subscription did not finish after releasing replay")
			}
			for i, want := range tc.wantSeq {
				frame := queuedWSReplayFrame(t, client)
				if frame["seq"] != float64(want) || frame["topic"] != tc.wantTopics[i] {
					t.Fatalf("frame %d = %v, want cursor %d on %q", i, frame, want, tc.wantTopics[i])
				}
			}
			if len(client.send) != 0 {
				t.Fatal("buffered frame escaped through a removed route")
			}
			client.attentionSubMu.Lock()
			sub := client.attentionSub
			active := sub != nil && sub.Active && sub.Cursor == 3 && sub.DroppedCount == 0 && len(sub.pendingLive) == 0
			client.attentionSubMu.Unlock()
			if !active {
				t.Fatal("topic removal interrupted the retained route or changed overflow accounting")
			}
		})
	}
}
