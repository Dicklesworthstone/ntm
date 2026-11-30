package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Dicklesworthstone/ntm/internal/redaction"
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
		{name: "scoped_route_removed_wildcard_remains", topics: []string{"attention:removed", "attention"}, remove: "attention:removed", wantSeq: []int64{1, 2, 3}, wantTopics: []string{"attention", "attention", "attention"}},
		{name: "scoped_route_removed_star_remains", topics: []string{"attention:removed", "attention:*"}, remove: "attention:removed", wantSeq: []int64{1, 2, 3}, wantTopics: []string{"attention", "attention", "attention"}},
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

func TestAttentionTopicRemovalDuringSerializationRetainsCoverage(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "replay"} {
		for _, tc := range []struct {
			name        string
			remaining   string
			projectWide bool
			wantTopic   string
		}{
			{name: "plain_wildcard", remaining: "attention", wantTopic: "attention"},
			{name: "star_wildcard", remaining: "attention:*", wantTopic: "attention"},
			{name: "same_project_session", remaining: "attention:keep", projectWide: true, wantTopic: "attention:keep"},
			{name: "unrelated_session", remaining: "attention:keep"},
			{name: "last_route_removed"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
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
				topics := []string{"attention:removed"}
				if tc.remaining != "" {
					topics = append(topics, tc.remaining)
				}
				sub := &WSAttentionSub{Active: true, topics: topics}
				client := &WSClient{attentionSub: sub, send: make(chan []byte, 4), topics: make(map[string]struct{})}
				t.Cleanup(client.cancelAttentionSubscription)
				event := robot.AttentionEvent{
					Cursor: 2, Session: "removed", Type: "mail.pending",
					Details: map[string]any{
						"diagnostic": barrier,
						"large_id":   json.Number("9007199254740993"),
					},
				}
				if tc.projectWide {
					event.Session = ""
					event.Details["project_dir"] = "/project"
					sub.topicScopes = map[string]robot.AttentionScope{
						"attention:removed": {Session: "removed", ProjectDir: "/project"},
						"attention:keep":    {Session: "keep", ProjectDir: "/project"},
					}
				}
				completed := make(chan struct{})
				var replayCount int
				var replayErr error
				go func() {
					defer close(completed)
					if mode == "replay" {
						replayCount, replayErr = client.deliverAttentionReplay([]robot.AttentionEvent{event}, topics, sub)
					} else {
						client.deliverAttentionEvent(event, sub)
					}
				}()
				select {
				case <-barrier.entered:
				case <-time.After(5 * time.Second):
					t.Fatal("delivery did not reach the serialization barrier")
				}
				client.removeAttentionTopics([]string{"attention:removed"})
				unblock()
				select {
				case <-completed:
				case <-time.After(5 * time.Second):
					t.Fatal("delivery did not finish after releasing serialization")
				}
				if mode == "replay" && tc.remaining == "" {
					if replayErr != errAttentionSubChanged {
						t.Fatalf("last route removal returned %v, want subscription cancellation", replayErr)
					}
				} else if replayErr != nil {
					t.Fatal(replayErr)
				}
				if tc.wantTopic == "" {
					if len(client.send) != 0 || sub.Cursor != 0 || replayCount != 0 {
						t.Fatalf("removed coverage still delivered: queue=%d cursor=%d replay=%d", len(client.send), sub.Cursor, replayCount)
					}
					return
				}
				if len(client.send) != 1 {
					t.Fatalf("retained route delivered %d frames, want one", len(client.send))
				}
				var frame struct {
					Seq   int64  `json:"seq"`
					Topic string `json:"topic"`
					Data  struct {
						Details map[string]json.RawMessage `json:"details"`
					} `json:"data"`
				}
				if err := json.Unmarshal(<-client.send, &frame); err != nil {
					t.Fatal(err)
				}
				if frame.Seq != 2 || frame.Topic != tc.wantTopic || sub.Cursor != 2 || !sub.Active {
					t.Fatalf("retained route lost the event: seq=%d topic=%q cursor=%d active=%t", frame.Seq, frame.Topic, sub.Cursor, sub.Active)
				}
				// Rerouting must preserve numbers beyond float64 precision and
				// the already-frozen payload. The barrier panics if marshaled twice.
				if string(frame.Data.Details["large_id"]) != "9007199254740993" ||
					string(frame.Data.Details["diagnostic"]) != `"ordinary diagnostic"` {
					t.Fatalf("rerouting changed the frozen payload: %v", frame.Data.Details)
				}
				if mode == "replay" && replayCount != 1 {
					t.Fatalf("replay count = %d, want one", replayCount)
				}
			})
		}
	}
}

func TestAttentionRerouteRechecksMetadataRedaction(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "replay"} {
		t.Run(mode, func(t *testing.T) {
			hub := NewWSHub()
			defer hub.Stop()
			hub.setRedactionCfgForTest(&RedactionConfig{Enabled: true, Config: redaction.Config{
				Mode: redaction.ModeBlock,
				ExtraPatterns: map[redaction.Category][]string{
					"CUSTOM": {`private-route`},
				},
			}})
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
			topics := []string{"attention:removed", "attention:private-route"}
			sub := &WSAttentionSub{
				Active: true, topics: topics,
				topicScopes: map[string]robot.AttentionScope{
					"attention:removed":       {Session: "removed", ProjectDir: "/project"},
					"attention:private-route": {Session: "private-route", ProjectDir: "/project"},
				},
			}
			client := &WSClient{hub: hub, attentionSub: sub, send: make(chan []byte, 4), topics: make(map[string]struct{})}
			t.Cleanup(client.cancelAttentionSubscription)
			event := robot.AttentionEvent{
				Cursor: 2, Type: "mail.pending",
				Details: map[string]any{"diagnostic": barrier, "project_dir": "/project"},
			}
			completed := make(chan struct{})
			var replayCount int
			var replayErr error
			go func() {
				defer close(completed)
				if mode == "replay" {
					replayCount, replayErr = client.deliverAttentionReplay([]robot.AttentionEvent{event}, topics, sub)
				} else {
					client.deliverAttentionEvent(event, sub)
				}
			}()
			select {
			case <-barrier.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("delivery did not reach the redaction barrier")
			}
			client.removeAttentionTopics([]string{"attention:removed"})
			unblock()
			select {
			case <-completed:
			case <-time.After(5 * time.Second):
				t.Fatal("delivery did not finish after releasing redaction")
			}
			if sub.Active || sub.Cursor != 0 || replayCount != 0 {
				t.Fatalf("sensitive reroute advanced the subscription: active=%t cursor=%d replay=%d", sub.Active, sub.Cursor, replayCount)
			}
			if mode == "replay" && replayErr == nil {
				t.Fatal("replay acknowledged a sensitive retained route")
			}
			for len(client.send) > 0 {
				data := <-client.send
				var frame map[string]any
				if err := json.Unmarshal(data, &frame); err != nil {
					t.Fatal(err)
				}
				if frame["type"] != "error" || frame["code"] != "REDACTION_FAILED" || strings.Contains(string(data), "private-route") {
					t.Fatalf("sensitive route escaped redaction: %s", data)
				}
			}
		})
	}
}
