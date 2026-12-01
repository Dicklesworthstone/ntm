package serve

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ============================================================================
// WebSocket Hub + Subscription Protocol
// ============================================================================

// WSMessageType defines WebSocket message types.
type WSMessageType string

const (
	WSMsgSubscribe   WSMessageType = "subscribe"
	WSMsgUnsubscribe WSMessageType = "unsubscribe"
	WSMsgEvent       WSMessageType = "event"
	WSMsgError       WSMessageType = "error"
	WSMsgAck         WSMessageType = "ack"
	WSMsgPing        WSMessageType = "ping"
	WSMsgPong        WSMessageType = "pong"
)

// WSMessage is the base WebSocket message envelope.
type WSMessage struct {
	Type      WSMessageType          `json:"type"`
	Timestamp string                 `json:"ts"`
	RequestID string                 `json:"request_id,omitempty"`
	Data      map[string]interface{} `json:"data,omitempty"`
}

// WSSubscribeRequest is sent by clients to subscribe to topics.
// Since is the replay cursor: the seq of the last event frame the client
// processed. When present, persisted events with seq > Since matching the
// requested topics are replayed before live delivery. See the replay contract
// in ws_events.go.
type WSSubscribeRequest struct {
	Topics []string `json:"topics"`
	Since  int64    `json:"since,omitempty"` // Cursor for replay (event seq)
}

// WSEvent is an event pushed to clients.
// Seq is the resume cursor: clients persist the highest seq they have
// processed and pass it back as `since` on re-subscribe. Replay is set only on
// frames re-delivered from the event store during cursor replay (additive
// field; absent on live frames).
type WSEvent struct {
	Type      WSMessageType `json:"type"`
	Timestamp string        `json:"ts"`
	Seq       int64         `json:"seq"`
	Topic     string        `json:"topic"`
	EventType string        `json:"event_type"`
	Data      interface{}   `json:"data"`
	Replay    bool          `json:"replay,omitempty"`
}

// WSError represents a WebSocket error frame.
type WSError struct {
	Type      WSMessageType `json:"type"`
	Timestamp string        `json:"ts"`
	RequestID string        `json:"request_id,omitempty"`
	Code      string        `json:"code"`
	Message   string        `json:"message"`
}

// WSAttentionSub tracks attention-specific subscription state for a WebSocket client.
// This enables durable attention semantics: cursor replay, cursor expiration,
// operator state filtering, and transport parity with SSE.
type WSAttentionSub struct {
	// Active indicates whether attention streaming is active for this client.
	Active bool `json:"active"`

	// Cursor is the last event cursor delivered to this client.
	// Used for replay deduplication and heartbeat reporting.
	Cursor int64 `json:"cursor"`

	// SinceCursor is the cursor from which streaming started.
	SinceCursor int64 `json:"since_cursor"`

	// Session filters events to a specific session (empty = all).
	Session string `json:"session,omitempty"`

	// Profile is the attention profile name (e.g., "operator", "minimal").
	Profile string `json:"profile,omitempty"`

	// CategoryFilter limits events to these categories.
	CategoryFilter []string `json:"category_filter,omitempty"`

	// ActionabilityFilter limits events to these actionability levels.
	ActionabilityFilter []string `json:"actionability_filter,omitempty"`

	// ExcludeMuted excludes items with muted operator state.
	ExcludeMuted bool `json:"exclude_muted"`

	// ExcludeSnoozed excludes items that are currently snoozed.
	ExcludeSnoozed bool `json:"exclude_snoozed"`

	// StartedAt is when this subscription started.
	StartedAt time.Time `json:"started_at"`

	feed attentionStreamFeed
	// Resolve durable project membership once for this subscription. The maps
	// are immutable; topic removal changes only the active topics slice.
	scope       robot.AttentionScope
	topicScopes map[string]robot.AttentionScope

	// EventCount is the number of events delivered since subscription started.
	EventCount int64 `json:"event_count"`

	// DroppedCount is events dropped due to backpressure.
	DroppedCount uint64 `json:"dropped_count"`

	// unsubscribe is the function to stop the feed subscription.
	unsubscribe func()
	topics      []string
	streamErr   error
	// replaying and pendingLive serialize historical replay ahead of live
	// feed callbacks (guarded by WSClient.attentionSubMu) so concurrent live
	// events never arrive out-of-order or duplicate replayed cursors while
	// redaction failures still fail-fast during replay.
	replaying   bool
	pendingLive []bufferedAttentionFrame
}

type bufferedAttentionFrame struct {
	cursor int64
	topic  string
	data   []byte
	// event is used only to select an authorized route. Delivery always uses
	// the frozen JSON bytes, never marshals the original payload again.
	event robot.AttentionEvent
}

// WSClient represents a connected WebSocket client.
type WSClient struct {
	id               string
	conn             *websocket.Conn
	hub              *WSHub
	send             chan []byte
	sendMu           sync.Mutex
	sendClosed       bool
	topics           map[string]struct{}
	wildcardTopics   map[string]struct{}
	wildcardsTracked bool
	topicOptions     map[string]WSSubscriptionOptions
	lastTopicSent    map[string]time.Time
	topicsMu         sync.RWMutex
	authClaims       map[string]interface{}
	closeOnce        sync.Once

	// Attention subscription state for durable attention semantics.
	attentionFeed     attentionStreamFeed
	attentionSub      *WSAttentionSub
	attentionSubMu    sync.Mutex
	attentionOverflow chan struct{} // Wake the writer even when the data queue is full.
}

// WSHub manages WebSocket connections and topic routing.
type WSHub struct {
	clients    map[*WSClient]struct{}
	clientsMu  sync.RWMutex
	register   chan *WSClient
	unregister chan *WSClient
	broadcast  chan *WSEvent
	// Once ingress loses an event, pause admission until the Run goroutine
	// drains the accepted prefix and records a durable gap. Publishers only
	// hold this mutex for channel admission, never for persistence or delivery.
	ingressMu    sync.Mutex
	ingressGap   bool
	ingressWake  chan struct{}
	resetWake    chan struct{} // Coalesced transport progress; owned by Run.
	dropped      atomic.Int64
	seq          int64
	seqMu        sync.Mutex
	done         chan struct{}
	stopOnce     sync.Once
	redactionCfg *RedactionConfig
	redactionMu  sync.RWMutex

	// store is the optional persistence/replay backend (see the replay
	// contract in ws_events.go). Nil pointer = live streaming only.
	store atomic.Pointer[WSEventStore]
	// replayCh carries subscribe-with-cursor requests into the Run loop so
	// replay and live delivery are serialized (gap-free, duplicate-free).
	replayCh chan *wsReplayRequest
	// pendingDrops coalesces per-client dropped-event ranges. Owned
	// exclusively by the Run goroutine; no locking.
	pendingDrops map[*WSClient]map[string]*wsDropRange
	// pendingResets blocks later events until a backpressured client receives
	// the explicit resync signal. Owned by the Run goroutine.
	pendingResets map[*WSClient][]byte
}

// NewWSHub creates a new WebSocket hub.
func NewWSHub() *WSHub {
	return &WSHub{
		clients:       make(map[*WSClient]struct{}),
		register:      make(chan *WSClient),
		unregister:    make(chan *WSClient),
		broadcast:     make(chan *WSEvent, 256),
		ingressWake:   make(chan struct{}, 1),
		resetWake:     make(chan struct{}, 1),
		done:          make(chan struct{}),
		replayCh:      make(chan *wsReplayRequest),
		pendingDrops:  make(map[*WSClient]map[string]*wsDropRange),
		pendingResets: make(map[*WSClient][]byte),
	}
}

// Run starts the hub's main event loop.
func (h *WSHub) Run() {
	for {
		select {
		case <-h.done:
			h.flushIngressGap()
			// Persist any drop ranges still pending so slow-client gaps are
			// visible in ws_dropped_events across a restart. Best-effort.
			h.flushAllDrops()
			return
		case client := <-h.register:
			h.clientsMu.Lock()
			h.clients[client] = struct{}{}
			total := len(h.clients)
			h.clientsMu.Unlock()
			log.Printf("ws client connected id=%s total=%d", client.id, total)
		case client := <-h.unregister:
			h.flushClientDrops(client, false)
			delete(h.pendingResets, client)
			h.clientsMu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				client.closeSend()
			}
			total := len(h.clients)
			h.clientsMu.Unlock()
			log.Printf("ws client disconnected id=%s total=%d", client.id, total)
		case <-h.ingressWake:
			h.flushIngressGap()
		case <-h.resetWake:
			h.flushPendingResets()
		case req := <-h.replayCh:
			h.handleReplay(req)
		case event := <-h.broadcast:
			h.broadcastEvent(event)
		}
	}
}

// Stop shuts down the hub.
func (h *WSHub) Stop() {
	h.stopOnce.Do(func() {
		close(h.done)
		h.clientsMu.Lock()
		defer h.clientsMu.Unlock()
		for client := range h.clients {
			delete(h.clients, client)
			client.closeSend()
		}
	})
}

// nextSeq returns the next sequence number.
func (h *WSHub) nextSeq() int64 {
	h.seqMu.Lock()
	defer h.seqMu.Unlock()
	h.seq++
	return h.seq
}

// broadcastEvent sends an event to all subscribed clients.
// Runs on the hub's Run goroutine: the bounded broadcast channel (Publish
// drops on overflow instead of blocking) keeps the persistence insert below
// off the publication hot path.
func (h *WSHub) broadcastEvent(event *WSEvent) {
	// Apply redaction first so the persisted copy matches the wire form and
	// replay cannot leak content that live delivery would have redacted.
	if err := h.redactEvent(event); err != nil {
		// No cursor has been allocated and no data has been persisted. Signal
		// the loss without copying untrusted payload, metadata or errors into
		// the reset frame or logs.
		log.Printf("ws redaction: event withheld; stream resynchronization required")
		cursor := h.currentSeq()
		if store := h.eventStore(); store != nil {
			cursor = store.CurrentSeq()
		}
		h.clientsMu.RLock()
		for client := range h.clients {
			if client.isSubscribed(event.Topic) {
				h.trySendReset(client, "", "redaction_failed", cursor, 0)
			}
		}
		h.clientsMu.RUnlock()
		return
	}

	// Assign the frame cursor. When an event store is attached the persisted
	// seq is authoritative: it survives restarts and is what clients pass back
	// as `since` to resume (see the replay contract in ws_events.go).
	if store := h.eventStore(); store != nil {
		if stored, err := store.Store(event.Topic, event.EventType, event.Data); err == nil {
			event.Seq = stored.Seq
		} else {
			// A separate ephemeral counter would rewind or collide with the
			// durable cursor and conceal a gap from reconnecting clients. Make
			// the loss explicit so consumers can refresh their state instead.
			log.Printf("ws_events: store failed, resetting stream topic=%s: %v", event.Topic, err)
			h.clientsMu.RLock()
			for client := range h.clients {
				if client.isSubscribed(event.Topic) {
					h.trySendReset(client, event.Topic, "persistence_failed", store.CurrentSeq(), 0)
				}
			}
			h.clientsMu.RUnlock()
			return
		}
	} else {
		event.Seq = h.nextSeq()
	}

	data, err := json.Marshal(event)
	if err != nil {
		log.Printf("ws marshal error: %v", err)
		return
	}

	h.clientsMu.RLock()
	defer h.clientsMu.RUnlock()

	for client := range h.clients {
		if !h.flushClientReset(client) {
			if client.isSubscribed(event.Topic) {
				h.noteClientDrop(client, event.Topic, event.Seq)
			}
			continue
		}
		if client.isSubscribed(event.Topic) {
			payload, throttled, throttleInterval := client.prepareEventPayload(event, data)
			if throttled {
				// Intentional client-requested throttle_ms rate limiting is not
				// slow_client backpressure; do not emit slow_client drop records.
				continue
			}
			if sent, closed := client.trySendStatus(payload); sent {
				if throttleInterval > 0 {
					client.recordTopicSent(event.Topic, time.Now(), throttleInterval)
				}
				// Delivery succeeded again: report and persist any gap this
				// client accumulated while it was slow.
				h.flushClientDrops(client, true)
			} else if !closed {
				dropped := h.dropped.Add(1)
				h.noteClientDrop(client, event.Topic, event.Seq)
				log.Printf("ws client buffer full id=%s surface=websocket session= pane= queue_depth=%d dropped_count=%d latency_ms=0 decision=coalesce reason_codes=queue_depth,dropped_output", client.id, len(client.send), dropped)
			}
		}
	}
}

// redactEvent protects each publication boundary, including historical replay
// and attention frames that do not pass through broadcastEvent. Routing keys
// must retain their identity; refuse a sensitive one instead of rewriting it.
func (h *WSHub) redactEvent(event *WSEvent) error {
	h.redactionMu.RLock()
	cfg := h.redactionCfg
	h.redactionMu.RUnlock()
	if cfg == nil || !cfg.Enabled || cfg.Config.Mode == redaction.ModeOff || cfg.Config.Mode == redaction.ModeWarn {
		return nil
	}

	metadata, err := json.Marshal(struct {
		Topic     string `json:"topic"`
		EventType string `json:"event_type"`
	}{Topic: event.Topic, EventType: event.EventType})
	if err != nil {
		return errors.New("cannot encode event metadata")
	}
	metadataCfg := cfg.Config
	metadataCfg.Mode = redaction.ModeBlock
	result := scanServerJSON(string(metadata), metadataCfg)
	if result.LimitExceeded {
		return errRedactionInspectionLimit
	}
	if result.Blocked {
		return errors.New("event metadata contains sensitive content")
	}
	data, err := redactWSEventData(event.Data, cfg.Config)
	if err != nil {
		return err
	}
	event.Data = data
	return nil
}

// redactWSEventData scans the complete JSON representation, preserving field
// names as detection context and covering structs, typed maps/slices and raw
// JSON alike. Freeze the encoded payload once: custom marshalers must not
// produce different data for persistence and live delivery. Raw JSON also
// preserves exact numbers without a float64 round trip.
func redactWSEventData(data interface{}, cfg redaction.Config) (interface{}, error) {
	if cfg.Mode == redaction.ModeOff || cfg.Mode == redaction.ModeWarn {
		return data, nil
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		// MarshalJSON errors may themselves contain credentials.
		return nil, errors.New("cannot encode event data for redaction")
	}
	output, _, err := redactJSONBytes(encoded, cfg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(output), nil
}

// Publish publishes an event without waiting for consumers or persistence.
// A full queue closes admission until the hub records the missing history;
// otherwise a later accepted event could conceal an unrecorded ingress loss.
func (h *WSHub) Publish(topic, eventType string, data interface{}) {
	h.ingressMu.Lock()
	select {
	case <-h.done:
		h.ingressMu.Unlock()
		return
	default:
	}

	if !h.ingressGap {
		event := &WSEvent{
			Type:      WSMsgEvent,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Topic:     topic,
			EventType: eventType,
			Data:      data,
		}
		select {
		case h.broadcast <- event:
			h.ingressMu.Unlock()
			return
		default:
		}
	}

	firstDrop := !h.ingressGap
	h.ingressGap = true
	dropped := h.dropped.Add(1)
	select {
	case h.ingressWake <- struct{}{}:
	default:
	}
	h.ingressMu.Unlock()
	if firstDrop {
		// Metadata has not passed redaction. The loss marker and log must
		// contain no caller-supplied topic, event type, or payload.
		log.Printf("ws broadcast buffer full, resynchronization required surface=websocket queue_depth=%d dropped_count=%d decision=coalesce reason_codes=queue_depth,dropped_output", len(h.broadcast), dropped)
	}
}

func (h *WSHub) RegisterClient(client *WSClient) bool {
	if client == nil {
		return false
	}
	select {
	case <-h.done:
		return false
	case h.register <- client:
		return true
	}
}

func (h *WSHub) UnregisterClient(client *WSClient) {
	if client == nil {
		return
	}
	select {
	case <-h.done:
		return
	case h.unregister <- client:
	}
}

const maxTopicsPerClient = 256

func isWildcardTopic(topic string) bool {
	return topic == "*" || strings.HasSuffix(topic, ":*")
}

// isSubscribed checks if a client is subscribed to a topic.
func (c *WSClient) isSubscribed(topic string) bool {
	c.topicsMu.RLock()
	defer c.topicsMu.RUnlock()

	// Check exact match
	if _, ok := c.topics[topic]; ok {
		return true
	}

	// Check wildcard patterns
	// "global" matches all global.* topics
	// "sessions:*" matches all session topics
	// "panes:*" matches all pane topics
	if c.wildcardsTracked {
		for pattern := range c.wildcardTopics {
			if matchTopic(pattern, topic) {
				return true
			}
		}
		return false
	}
	for pattern := range c.topics {
		if matchTopic(pattern, topic) {
			return true
		}
	}
	return false
}

// matchTopic checks if a pattern matches a topic.
// Supports:
//   - "*" matches everything
//   - "prefix:*" matches prefix:anything
//   - exact match
func matchTopic(pattern, topic string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, ":*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(topic, prefix)
	}
	return pattern == topic
}

func (c *WSClient) canAddTopics(topics []string) bool {
	c.topicsMu.RLock()
	defer c.topicsMu.RUnlock()

	newCount := 0
	seenNew := make(map[string]struct{}, len(topics))
	for _, topic := range topics {
		if _, exists := c.topics[topic]; exists {
			continue
		}
		if _, counted := seenNew[topic]; counted {
			continue
		}
		seenNew[topic] = struct{}{}
		newCount++
	}
	return len(c.topics)+newCount <= maxTopicsPerClient
}

// Subscribe adds topics to the client's subscription.
func (c *WSClient) Subscribe(topics []string) {
	c.topicsMu.Lock()
	defer c.topicsMu.Unlock()
	if c.topics == nil {
		c.topics = make(map[string]struct{})
	}
	if c.wildcardsTracked && c.wildcardTopics == nil {
		c.wildcardTopics = make(map[string]struct{})
	}
	for _, topic := range topics {
		if _, exists := c.topics[topic]; !exists {
			if len(c.topics) >= maxTopicsPerClient {
				continue
			}
			c.topics[topic] = struct{}{}
		}
		if c.wildcardsTracked && isWildcardTopic(topic) {
			c.wildcardTopics[topic] = struct{}{}
		}
	}
	log.Printf("ws client subscribed id=%s topic_count=%d", c.id, len(topics))
}

// Unsubscribe removes topics from the client's subscription.
func (c *WSClient) Unsubscribe(topics []string) {
	c.topicsMu.Lock()
	defer c.topicsMu.Unlock()
	for _, topic := range topics {
		delete(c.topics, topic)
		delete(c.wildcardTopics, topic)
		delete(c.topicOptions, topic)
		c.clearLastTopicSentLocked(topic)
	}
	log.Printf("ws client unsubscribed id=%s topic_count=%d", c.id, len(topics))
}

func (c *WSClient) clearLastTopicSentLocked(pattern string) {
	if len(c.lastTopicSent) == 0 {
		return
	}
	if !isWildcardTopic(pattern) {
		if _, bestOpts, ok := c.effectiveTopicOptionMatchLocked(pattern); ok && bestOpts.ThrottleMS > 0 {
			return
		}
		delete(c.lastTopicSent, pattern)
		return
	}
	for k := range c.lastTopicSent {
		if !matchTopic(pattern, k) {
			continue
		}
		if _, bestOpts, ok := c.effectiveTopicOptionMatchLocked(k); ok && bestOpts.ThrottleMS > 0 {
			continue
		}
		delete(c.lastTopicSent, k)
	}
}

func (c *WSClient) setTopicOptions(topics []string, opts WSSubscriptionOptions) {
	c.topicsMu.Lock()
	defer c.topicsMu.Unlock()
	if opts.ThrottleMS == 0 && opts.MaxLinesPerMsg == 0 && opts.Mode == "" {
		for _, topic := range topics {
			delete(c.topicOptions, topic)
			c.clearLastTopicSentLocked(topic)
		}
		return
	}
	if c.topicOptions == nil {
		c.topicOptions = make(map[string]WSSubscriptionOptions)
	}
	for _, topic := range topics {
		c.topicOptions[topic] = opts
		if opts.ThrottleMS == 0 {
			c.clearLastTopicSentLocked(topic)
		}
	}
}

func (c *WSClient) effectiveTopicOptionMatchLocked(topic string) (string, WSSubscriptionOptions, bool) {
	if len(c.topicOptions) == 0 {
		return "", WSSubscriptionOptions{}, false
	}
	if opts, ok := c.topicOptions[topic]; ok {
		return topic, opts, true
	}
	var bestPattern string
	var bestOpts WSSubscriptionOptions
	found := false
	for pattern, opts := range c.topicOptions {
		if !matchTopic(pattern, topic) {
			continue
		}
		if !found || len(pattern) > len(bestPattern) || (len(pattern) == len(bestPattern) && pattern < bestPattern) {
			bestPattern = pattern
			bestOpts = opts
			found = true
		}
	}
	return bestPattern, bestOpts, found
}

func (c *WSClient) effectiveTopicOptions(topic string) (WSSubscriptionOptions, bool) {
	c.topicsMu.RLock()
	defer c.topicsMu.RUnlock()
	_, opts, ok := c.effectiveTopicOptionMatchLocked(topic)
	return opts, ok
}

const maxThrottleStateAge = 60 * time.Second

func (c *WSClient) recordTopicSent(topic string, now time.Time, minInterval time.Duration) {
	c.topicsMu.Lock()
	defer c.topicsMu.Unlock()
	if c.lastTopicSent == nil {
		c.lastTopicSent = make(map[string]time.Time)
	}
	if len(c.lastTopicSent) >= maxTopicsPerClient {
		for k, ts := range c.lastTopicSent {
			if now.Sub(ts) >= maxThrottleStateAge || (k == topic && minInterval > 0 && now.Sub(ts) >= minInterval) {
				delete(c.lastTopicSent, k)
			}
		}
		for len(c.lastTopicSent) >= maxTopicsPerClient {
			var oldestKey string
			var oldestTS time.Time
			first := true
			for k, ts := range c.lastTopicSent {
				if first || ts.Before(oldestTS) {
					oldestKey = k
					oldestTS = ts
					first = false
				}
			}
			if first {
				break
			}
			delete(c.lastTopicSent, oldestKey)
		}
	}
	c.lastTopicSent[topic] = now
}

func decodePaneOutputDataMap(raw interface{}) (map[string]interface{}, bool) {
	switch v := raw.(type) {
	case map[string]interface{}:
		if v == nil {
			return nil, false
		}
		return v, true
	case json.RawMessage:
		if len(v) == 0 {
			return nil, false
		}
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.UseNumber()
		var m map[string]interface{}
		if err := dec.Decode(&m); err != nil || m == nil {
			return nil, false
		}
		return m, true
	case []byte:
		if len(v) == 0 {
			return nil, false
		}
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.UseNumber()
		var m map[string]interface{}
		if err := dec.Decode(&m); err != nil || m == nil {
			return nil, false
		}
		return m, true
	default:
		return nil, false
	}
}

func extractPaneOutputLines(raw interface{}) ([]string, bool) {
	switch v := raw.(type) {
	case []string:
		return v, true
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func formatPaneOutputEvent(event *WSEvent, opts WSSubscriptionOptions, defaultPayload []byte) []byte {
	if event == nil || event.EventType != "pane.output" {
		return defaultPayload
	}
	if opts.MaxLinesPerMsg <= 0 && opts.Mode != "raw" {
		return defaultPayload
	}
	dataMap, ok := decodePaneOutputDataMap(event.Data)
	if !ok {
		return defaultPayload
	}
	lines, hasLines := extractPaneOutputLines(dataMap["lines"])
	if !hasLines {
		return defaultPayload
	}
	needsTruncate := opts.MaxLinesPerMsg > 0 && len(lines) > opts.MaxLinesPerMsg
	needsRaw := opts.Mode == "raw"
	if !needsTruncate && !needsRaw {
		return defaultPayload
	}
	clonedData := make(map[string]interface{}, len(dataMap)+2)
	for k, v := range dataMap {
		clonedData[k] = v
	}
	if needsTruncate {
		lines = lines[len(lines)-opts.MaxLinesPerMsg:]
		clonedData["lines"] = lines
		clonedData["truncated"] = true
	}
	if needsRaw {
		clonedData["data"] = strings.Join(lines, "\n")
		clonedData["mode"] = "raw"
	}
	customEvent := *event
	customEvent.Data = clonedData
	encoded, err := json.Marshal(&customEvent)
	if err != nil {
		return defaultPayload
	}
	return encoded
}

func (c *WSClient) prepareEventPayload(event *WSEvent, defaultPayload []byte) ([]byte, bool, time.Duration) {
	if event == nil || event.EventType != "pane.output" {
		return defaultPayload, false, 0
	}
	opts, ok := c.effectiveTopicOptions(event.Topic)
	if !ok {
		return defaultPayload, false, 0
	}
	var minInterval time.Duration
	if opts.ThrottleMS > 0 {
		minInterval = time.Duration(opts.ThrottleMS) * time.Millisecond
		now := time.Now()
		c.topicsMu.RLock()
		last, seen := c.lastTopicSent[event.Topic]
		c.topicsMu.RUnlock()
		if seen && now.Sub(last) < minInterval {
			return nil, true, minInterval
		}
	}
	return formatPaneOutputEvent(event, opts, defaultPayload), false, minInterval
}

// Topics returns the client's subscribed topics.
func (c *WSClient) Topics() []string {
	c.topicsMu.RLock()
	defer c.topicsMu.RUnlock()
	topics := make([]string, 0, len(c.topics))
	for t := range c.topics {
		topics = append(topics, t)
	}
	return topics
}

// WebSocket upgrader configuration.
// Note: CheckOrigin always returns true here because origin validation
// is performed in handleWebSocket using Server.checkWSOrigin() which has
// access to the configured allowed origins. This is necessary because
// CORS middleware does NOT apply to WebSocket upgrade requests.
var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		// Origin validation is performed in handleWebSocket
		return true
	},
}

// WebSocket timeouts.
const (
	wsWriteWait      = 10 * time.Second
	wsPongWait       = 60 * time.Second
	wsPingPeriod     = (wsPongWait * 9) / 10
	wsMaxMessageSize = 4096
)

// =============================================================================
// Streaming API Handlers
// =============================================================================

const paneStreamLeaseDuration = 2 * time.Minute

// Missing lease preserves the original shared start/stop contract. Reject
// malformed lease parameters so they cannot accidentally release that claim.
func paneStreamLeaseFromRequest(w http.ResponseWriter, r *http.Request, reqID string) (string, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest, "invalid pane stream query", nil, reqID)
		return "", false
	}
	values, present := query["lease"]
	if !present {
		return "", true
	}
	if len(values) == 1 && len(values[0]) == 32 {
		if _, err := hex.DecodeString(values[0]); err == nil {
			return strings.ToLower(values[0]), true
		}
	}
	writeErrorResponse(w, http.StatusBadRequest, ErrCodeBadRequest, "lease must be a 32-digit hexadecimal viewer ID", nil, reqID)
	return "", false
}

// handleStartPaneStreamV1 handles POST /api/v1/sessions/{sessionId}/panes/{paneIdx}/stream.
func (s *Server) handleStartPaneStreamV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())
	sessionID := chi.URLParam(r, "sessionId")

	if !validateSessionParam(w, sessionID, reqID) {
		return
	}

	paneSelector, ok := validatePaneSelectorFromRequest(w, r, reqID)
	if !ok {
		return
	}

	lease, ok := paneStreamLeaseFromRequest(w, r, reqID)
	if !ok {
		return
	}
	target, ok := s.resolvePaneTargetForRequest(w, r, sessionID, paneSelector, reqID)
	if !ok {
		return
	}
	topic := streamTopicForTarget(target)

	var err error
	if lease == "" {
		err = s.streamManager.StartStream(target)
	} else {
		err = s.streamManager.AcquireStreamLease(target, lease, paneStreamLeaseDuration)
	}
	if errors.Is(err, tmux.ErrStreamViewerLimit) {
		writeErrorResponse(w, http.StatusTooManyRequests, ErrCodeRateLimited, err.Error(), nil, reqID)
		return
	}
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, ErrCodeInternalError, err.Error(), nil, reqID)
		return
	}

	response := map[string]interface{}{
		"target":  target,
		"topic":   topic,
		"message": "streaming started",
	}
	if lease != "" {
		response["lease_ttl_seconds"] = int(paneStreamLeaseDuration.Seconds())
	}
	writeSuccessResponse(w, http.StatusOK, response, reqID)
}

// handleStopPaneStreamV1 handles DELETE /api/v1/sessions/{sessionId}/panes/{paneIdx}/stream.
func (s *Server) handleStopPaneStreamV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())
	sessionID := chi.URLParam(r, "sessionId")

	if !validateSessionParam(w, sessionID, reqID) {
		return
	}

	paneSelector, ok := validatePaneSelectorFromRequest(w, r, reqID)
	if !ok {
		return
	}

	lease, ok := paneStreamLeaseFromRequest(w, r, reqID)
	if !ok {
		return
	}
	target, ok := s.resolvePaneTargetForRequest(w, r, sessionID, paneSelector, reqID)
	if !ok {
		return
	}
	message := "streaming stopped"
	if lease == "" {
		s.streamManager.StopStream(target)
	} else {
		s.streamManager.ReleaseStreamLease(target, lease)
		message = "stream lease released"
	}

	writeSuccessResponse(w, http.StatusOK, map[string]interface{}{
		"target":  target,
		"message": message,
	}, reqID)
}

func streamTopicForTarget(target string) string {
	if strings.HasPrefix(target, "panes:") {
		return target
	}
	return "panes:" + target
}

// handleStreamingStatsV1 handles GET /api/v1/streaming/stats.
func (s *Server) handleStreamingStatsV1(w http.ResponseWriter, r *http.Request) {
	reqID := requestIDFromContext(r.Context())

	stats := s.streamManager.Stats()
	stats["active_targets"] = s.streamManager.ListActive()

	writeSuccessResponse(w, http.StatusOK, stats, reqID)
}

// ============================================================================
// WebSocket Handler
// ============================================================================

// checkWSOrigin validates the Origin header for WebSocket connections.
//
// The allowlist applies in every auth mode, including local. WebSocket
// handshakes are exempt from CORS, and the REST CSRF defence is the CORS
// middleware's 403-on-bad-Origin, which never runs for an upgrade — so accepting
// any origin in local mode let any page the operator happened to visit open a
// socket to 127.0.0.1 and subscribe to the attention journal, pane output, and
// mail. Local mode is the default, so that was the default posture.
//
// An absent Origin header is still allowed: only browsers send Origin, and only
// browsers are the CSWSH vector, so requiring it would break agents and curl
// without adding protection.
func (s *Server) checkWSOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// No origin header - allow for non-browser clients
		return true
	}

	// Parse the origin URL to reject malformed values before matching.
	originURL, err := url.Parse(origin)
	if err != nil {
		log.Printf("ws: invalid origin URL %q: %v", origin, err)
		return false
	}

	// Reject malformed origins (e.g., "//example.com" or "https://")
	if originURL.Scheme == "" || originURL.Host == "" {
		log.Printf("ws: malformed origin %q (missing scheme or host)", origin)
		return false
	}

	// Match with the same predicate the CORS middleware uses. The two must not
	// diverge: this used to compare Host (port-sensitive) while CORS compares
	// Hostname, so the default localhost allowlist — which carries no ports —
	// would have rejected a browser at http://localhost:7337 here while allowing
	// it there.
	s.mu.RLock()
	origins := s.corsAllowedOrigins
	s.mu.RUnlock()
	if len(origins) == 0 {
		// Config documents an empty allowlist as "default localhost only".
		// applyDefaults normally materializes that, but honoring it here too
		// means a Server built without defaults enforces the documented policy
		// rather than rejecting every browser origin.
		origins = defaultLocalOrigins()
	}
	if originAllowed(origin, origins) {
		return true
	}

	log.Printf("ws: rejected origin %q (allowed: %v)", origin, origins)
	return false
}

// handleWebSocket handles WebSocket connections at /api/v1/ws.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// Validate origin to prevent WebSocket CSRF attacks
	// Note: CORS middleware does NOT apply to WebSocket upgrades
	if !s.checkWSOrigin(r) {
		reqID := requestIDFromContext(r.Context())
		writeErrorResponse(w, http.StatusForbidden, ErrCodeForbidden, "origin not allowed", nil, reqID)
		return
	}

	// Upgrade HTTP connection to WebSocket
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("ws upgrade failed: %v", err)
		return
	}

	// Generate client ID
	clientID := generateRequestID()

	// Create client
	client := &WSClient{
		id:                clientID,
		conn:              conn,
		hub:               s.wsHub,
		send:              make(chan []byte, 256),
		topics:            make(map[string]struct{}),
		wildcardTopics:    make(map[string]struct{}),
		wildcardsTracked:  true,
		authClaims:        extractAuthClaims(r),
		attentionFeed:     s.getAttentionFeed(),
		attentionOverflow: make(chan struct{}, 1),
	}

	// Wire persistence before the hub loop starts so seq assignment is
	// durable from the very first broadcast (mirrors ensureWSHubRunning for
	// routers exercised without Start()).
	s.ensureWSEventStore()
	s.ensureWSHubRunning()

	// Register client with hub
	if !s.wsHub.RegisterClient(client) {
		if err := conn.Close(); err != nil {
			log.Printf("ws close after failed register id=%s: %v", clientID, err)
		}
		return
	}

	// Start read and write pumps
	go client.writePump()
	go client.readPump()
}

// readPump reads messages from the WebSocket connection.
func (c *WSClient) readPump() {
	defer func() {
		// Cancel attention subscription before unregistering
		c.cancelAttentionSubscription()
		c.hub.UnregisterClient(c)
		c.closeOnce.Do(func() {
			if err := c.conn.Close(); err != nil {
				log.Printf("ws close error id=%s: %v", c.id, err)
			}
		})
	}()

	c.conn.SetReadLimit(wsMaxMessageSize)
	if err := c.conn.SetReadDeadline(time.Now().Add(wsPongWait)); err != nil {
		log.Printf("ws set read deadline error id=%s: %v", c.id, err)
		return
	}
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("ws read error id=%s: %v", c.id, err)
			}
			break
		}

		c.handleMessage(message)
	}
}

// writePump writes messages to the WebSocket connection.
func (c *WSClient) writePump() {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		c.closeOnce.Do(func() {
			if err := c.conn.Close(); err != nil {
				log.Printf("ws close error id=%s: %v", c.id, err)
			}
		})
	}()

	for {
		select {
		case message, ok := <-c.send:
			if err := c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait)); err != nil {
				log.Printf("ws set write deadline error id=%s: %v", c.id, err)
				return
			}
			if !ok {
				// Hub closed the channel
				if err := c.conn.WriteMessage(websocket.CloseMessage, []byte{}); err != nil {
					log.Printf("ws close frame error id=%s: %v", c.id, err)
				}
				return
			}

			if err := c.writeBatch(message); err != nil {
				return
			}
			// Draining the send queue may make a withheld reset deliverable,
			// even when no publisher emits another event after the loss.
			if c.hub != nil {
				select {
				case c.hub.resetWake <- struct{}{}:
				default:
				}
			}
		case <-c.attentionOverflow:
			// Commit the accepted prefix to the wire before asking the peer to
			// resume. Even a replay larger than the queue can make progress.
			if len(c.send) > 0 {
				if err := c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait)); err != nil {
					return
				}
				if err := c.writeBatch(<-c.send); err != nil {
					return
				}
			}
			payload := websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "attention overflow: resume from last received cursor")
			_ = c.conn.WriteControl(websocket.CloseMessage, payload, time.Now().Add(wsWriteWait))
			return
		case <-ticker.C:
			if err := c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait)); err != nil {
				log.Printf("ws ping deadline error id=%s: %v", c.id, err)
				return
			}
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// writeBatch preserves queue order and bounds the batch to the frames already
// queued. Only writePump consumes c.send.
func (c *WSClient) writeBatch(message []byte) error {
	w, err := c.conn.NextWriter(websocket.TextMessage)
	if err != nil {
		return err
	}
	if _, err := w.Write(message); err != nil {
		return err
	}
	for n := len(c.send); n > 0; n-- {
		if _, err := w.Write([]byte{'\n'}); err != nil {
			return err
		}
		if _, err := w.Write(<-c.send); err != nil {
			return err
		}
	}
	return w.Close()
}

// handleMessage processes an incoming WebSocket message.
func (c *WSClient) handleMessage(data []byte) {
	var msg WSMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		c.sendError("", "parse_error", "invalid JSON message")
		return
	}

	switch msg.Type {
	case WSMsgSubscribe:
		// The rest of the protocol uses float64 JSON numbers, but attention
		// cursors are int64 sequence IDs. Recover this field's exact integer
		// token before validation so a reconnect cannot round past an event.
		if _, numeric := msg.Data["since_cursor"].(float64); numeric {
			var exact struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(data, &exact); err != nil {
				c.sendError(msg.RequestID, "parse_error", "invalid JSON message")
				return
			}
			msg.Data["since_cursor"] = json.Number(strings.TrimSpace(string(exact.Data["since_cursor"])))
		}
		c.handleSubscribe(msg)
	case WSMsgUnsubscribe:
		c.handleUnsubscribe(msg)
	case WSMsgPing:
		c.sendPong(msg.RequestID)
	default:
		c.sendError(msg.RequestID, "unknown_type", fmt.Sprintf("unknown message type: %s", msg.Type))
	}
}

// handleSubscribe processes a subscribe request.
func (c *WSClient) handleSubscribe(msg WSMessage) {
	// Extract topics from data
	topicsRaw, ok := msg.Data["topics"]
	if !ok {
		c.sendError(msg.RequestID, "missing_topics", "subscribe requires topics array")
		return
	}

	topicsSlice, ok := topicsRaw.([]interface{})
	if !ok {
		c.sendError(msg.RequestID, "invalid_topics", "topics must be an array")
		return
	}

	topics := make([]string, 0, len(topicsSlice))
	for _, t := range topicsSlice {
		if str, ok := t.(string); ok {
			// Validate topic format
			if !isValidTopic(str) {
				c.sendError(msg.RequestID, "invalid_topic", fmt.Sprintf("invalid topic: %s", str))
				return
			}
			topics = append(topics, str)
		}
	}

	if len(topics) == 0 {
		c.sendError(msg.RequestID, "empty_topics", "at least one topic required")
		return
	}

	// Check RBAC for topics
	for _, topic := range topics {
		if !c.canSubscribe(topic) {
			c.sendError(msg.RequestID, "unauthorized", fmt.Sprintf("not authorized for topic: %s", topic))
			return
		}
	}

	if !c.canAddTopics(topics) {
		c.sendError(msg.RequestID, "too_many_topics", fmt.Sprintf("subscription limit of %d topics exceeded", maxTopicsPerClient))
		return
	}

	// Optional replay cursor (see the replay contract in ws_events.go).
	// Presence of "since" requests replay of persisted events with seq > since
	// for the regular (non-attention) topics before live delivery. Attention
	// topics use their own durable cursor field, since_cursor.
	since := int64(-1)
	if sinceRaw, hasSince := msg.Data["since"]; hasSince {
		f, ok := sinceRaw.(float64)
		// float64(math.MaxInt64) rounds up to 2^63 (9223372036854775808.0), so
		// strict < 9223372036854775808 prevents int64(f) overflow wrapping negative.
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= 9223372036854775808 || math.Trunc(f) != f {
			c.sendError(msg.RequestID, "invalid_since", "since must be a non-negative integer event seq")
			return
		}
		since = int64(f)
	}

	var subOpts WSSubscriptionOptions
	if throttleRaw, hasThrottle := msg.Data["throttle_ms"]; hasThrottle {
		f, ok := throttleRaw.(float64)
		if !ok || f < 0 || f > 60000 || f != float64(int(f)) {
			c.sendError(msg.RequestID, "invalid_throttle_ms", "throttle_ms must be an integer between 0 and 60000")
			return
		}
		subOpts.ThrottleMS = int(f)
	}
	if maxLinesRaw, hasMaxLines := msg.Data["max_lines_per_msg"]; hasMaxLines {
		f, ok := maxLinesRaw.(float64)
		if !ok || f < 0 || f > 10000 || f != float64(int(f)) {
			c.sendError(msg.RequestID, "invalid_max_lines_per_msg", "max_lines_per_msg must be an integer between 0 and 10000")
			return
		}
		subOpts.MaxLinesPerMsg = int(f)
	}
	if modeRaw, hasMode := msg.Data["mode"]; hasMode {
		modeStr, ok := modeRaw.(string)
		modeStr = strings.ToLower(strings.TrimSpace(modeStr))
		if !ok || (modeStr != "" && modeStr != "lines" && modeStr != "raw") {
			c.sendError(msg.RequestID, "invalid_mode", "mode must be 'lines' or 'raw'")
			return
		}
		subOpts.Mode = modeStr
	}

	// Check for attention topic subscriptions with durable semantics
	attentionTopics, regularTopics := partitionAttentionTopics(topics)

	// Subscribe attention topics first. A cursor-expired or unavailable feed
	// cannot satisfy the requested subscription, so do not acknowledge the
	// complete request (or partially subscribe its regular topics) as though it
	// had succeeded.
	var attentionResult map[string]interface{}
	var attentionSub *WSAttentionSub
	if len(attentionTopics) > 0 {
		attentionResult = c.handleAttentionSubscribe(msg, attentionTopics)
		if errorCode, failed := attentionResult["error_code"].(string); failed {
			message, _ := attentionResult["error"].(string)
			if message == "" {
				message = "attention subscription failed"
			}
			c.sendError(msg.RequestID, errorCode, message)
			return
		}
		c.attentionSubMu.Lock()
		attentionSub = c.attentionSub
		c.attentionSubMu.Unlock()
	}

	response := map[string]interface{}{"subscribed": topics}
	if attentionResult != nil {
		response["attention"] = attentionResult
	}
	sendSubscriptionAck := func() bool {
		if len(attentionTopics) == 0 {
			return c.sendAck(msg.RequestID, response)
		}
		// A live callback can fail while replay or the regular-topic
		// subscription is being prepared. Commit the acknowledgment under the
		// same lock as delivery so no failed subscription is acknowledged.
		c.attentionSubMu.Lock()
		defer c.attentionSubMu.Unlock()
		if attentionSub != nil && c.attentionSub == attentionSub && attentionSub.DroppedCount > 0 {
			return false // Writer will request reconnect after flushing the prefix.
		}
		if attentionSub == nil || c.attentionSub != attentionSub || !attentionSub.Active {
			return c.sendError(msg.RequestID, "REDACTION_FAILED", "attention subscription is no longer active; resynchronize the subscription")
		}
		if !c.sendAck(msg.RequestID, response) {
			c.stopAttentionOnOverflow(attentionSub)
			return false
		}
		return true
	}

	// Regular topics are only committed after any durable attention request has
	// been accepted, keeping a single subscribe message all-or-nothing.
	if len(regularTopics) > 0 {
		c.setTopicOptions(regularTopics, subOpts)
		if since >= 0 {
			// Queue the completion ack on the hub loop too: live delivery
			// must not overtake it or consume the slot reserved for it.
			c.hub.SubscribeWithReplay(c, regularTopics, since, func(res wsReplayResult) bool {
				response["total"] = len(c.Topics())
				response["replay"] = map[string]interface{}{
					"since":    since,
					"replayed": res.replayed,
					"reset":    res.reset,
					"cursor":   res.cursor,
				}
				return sendSubscriptionAck()
			})
			return
		} else {
			c.Subscribe(regularTopics)
		}
	}

	response["total"] = len(c.Topics())
	sendSubscriptionAck()
}

// handleUnsubscribe processes an unsubscribe request.
func (c *WSClient) handleUnsubscribe(msg WSMessage) {
	topicsRaw, ok := msg.Data["topics"]
	if !ok {
		c.sendError(msg.RequestID, "missing_topics", "unsubscribe requires topics array")
		return
	}

	topicsSlice, ok := topicsRaw.([]interface{})
	if !ok {
		c.sendError(msg.RequestID, "invalid_topics", "topics must be an array")
		return
	}

	topics := make([]string, 0, len(topicsSlice))
	for _, t := range topicsSlice {
		if str, ok := t.(string); ok {
			topics = append(topics, str)
		}
	}

	// Check if any attention topics are being unsubscribed
	attentionTopics, _ := partitionAttentionTopics(topics)
	if len(attentionTopics) > 0 {
		c.removeAttentionTopics(attentionTopics)
	}

	c.Unsubscribe(topics)
	c.sendAck(msg.RequestID, map[string]interface{}{
		"unsubscribed": topics,
		"total":        len(c.Topics()),
	})
}

// isValidTopic checks if a topic string is valid.
//
// Note: This is intentionally permissive for topic *values* and primarily
// validates known topic namespaces, not the full shape of each topic string.
func isValidTopic(topic string) bool {
	if topic == "" {
		return false
	}
	if topic == "*" || topic == "global" || topic == "global:*" || topic == "scanner" || topic == "memory" {
		return true
	}
	// sessions:* or sessions:{name}
	if strings.HasPrefix(topic, "sessions:") {
		return true
	}
	// panes:* or panes:{session}:{idx}
	if strings.HasPrefix(topic, "panes:") {
		return true
	}
	// agent:{type} or agents:{type} (accept both singular and plural forms)
	if topic == "agent" || topic == "agents" || strings.HasPrefix(topic, "agent:") || strings.HasPrefix(topic, "agents:") {
		return true
	}
	// tool systems
	if strings.HasPrefix(topic, "beads:") ||
		strings.HasPrefix(topic, "mail:") ||
		strings.HasPrefix(topic, "reservations:") ||
		strings.HasPrefix(topic, "pipelines:") ||
		strings.HasPrefix(topic, "workflows:") ||
		strings.HasPrefix(topic, "approvals:") ||
		strings.HasPrefix(topic, "accounts:") ||
		strings.HasPrefix(topic, "attention:") {
		return true
	}
	// attention topic without prefix (for main feed)
	if topic == "attention" {
		return true
	}
	return false
}

// canSubscribe checks if the client is authorized to subscribe to a topic.
func (c *WSClient) canSubscribe(topic string) bool {
	// Deliberate: every authenticated client may subscribe to any topic.
	// ntm serve is a single-operator surface (auth gates the connection, not
	// individual topics); per-topic RBAC is not part of the current design.
	return true
}

// partitionAttentionTopics separates attention topics from regular topics.
// Attention topics ("attention", "attention:*") get special durable semantics.
func partitionAttentionTopics(topics []string) (attention, regular []string) {
	for _, topic := range topics {
		if isAttentionTopic(topic) {
			attention = append(attention, topic)
		} else {
			regular = append(regular, topic)
		}
	}
	return attention, regular
}

// isAttentionTopic checks if a topic is an attention feed topic.
func isAttentionTopic(topic string) bool {
	return topic == "attention" || strings.HasPrefix(topic, "attention:")
}

// handleAttentionSubscribe processes attention topic subscriptions with durable semantics.
// Supports cursor-based replay, filtering, and operator attention state.
//
// Subscription options in msg.Data:
//   - since_cursor: int64 - Replay from cursor (0 = beginning, -1 = now)
//   - session: string - Filter to session
//   - profile: string - Attention profile (operator, minimal, debug, alerts)
//   - category: []string - Filter by event categories
//   - actionability: []string - Filter by actionability levels
//   - exclude_muted: bool - Skip muted items
//   - exclude_snoozed: bool - Skip snoozed items
func (c *WSClient) handleAttentionSubscribe(msg WSMessage, topics []string) map[string]interface{} {
	if sc, supplied := msg.Data["since_cursor"]; supplied {
		if _, valid := parseAttentionSinceCursor(sc); !valid {
			return map[string]interface{}{
				"error":      "since_cursor must be -1 or a non-negative integer within int64 range",
				"error_code": "invalid_since_cursor",
			}
		}
	}
	feed := c.attentionFeed
	if feed == nil {
		feed = robot.GetAttentionFeed()
	}
	return c.handleAttentionSubscribeWithFeed(feed, msg, topics)
}

// parseAttentionSinceCursor accepts the documented start-now sentinel and
// non-negative integer cursors. JSON integer tokens and direct int64 callers
// keep their precision; float64 callers are checked before any conversion.
func parseAttentionSinceCursor(value interface{}) (int64, bool) {
	var cursor int64
	switch v := value.(type) {
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return 0, false
		}
		cursor = parsed
	case float64:
		// MaxInt64 rounds up to 2^63 as a float64, so the upper bound
		// must be strict. NaN and infinities must not reach the cast.
		if math.IsNaN(v) || math.IsInf(v, 0) || v < -1 || v >= 9223372036854775808 || math.Trunc(v) != v {
			return 0, false
		}
		cursor = int64(v)
	case int64:
		cursor = v
	case int:
		cursor = int64(v)
	default:
		return 0, false
	}
	return cursor, cursor >= -1
}

// handleAttentionSubscribeWithFeed establishes a durable attention subscription.
// The feed parameter keeps the cursor-validation and replay path testable at the
// point where subscription state is committed.
func (c *WSClient) handleAttentionSubscribeWithFeed(feed attentionStreamFeed, msg WSMessage, topics []string) map[string]interface{} {
	// Validate before reading the feed or replacing a live subscription. A
	// malformed replay cursor must never silently request different history.
	sinceCursor := int64(0)
	if sc, supplied := msg.Data["since_cursor"]; supplied {
		var valid bool
		sinceCursor, valid = parseAttentionSinceCursor(sc)
		if !valid {
			return map[string]interface{}{
				"error":      "since_cursor must be -1 or a non-negative integer within int64 range",
				"error_code": "invalid_since_cursor",
			}
		}
	}

	session := ""
	if s, ok := msg.Data["session"].(string); ok {
		session = strings.TrimSpace(s)
	}

	profile := ""
	if p, ok := msg.Data["profile"].(string); ok {
		profile = p
	}

	categoryFilter := extractStringSlice(msg.Data["category"])
	actionabilityFilter := extractStringSlice(msg.Data["actionability"])

	excludeMuted := false
	if em, ok := msg.Data["exclude_muted"].(bool); ok {
		excludeMuted = em
	}

	excludeSnoozed := false
	if es, ok := msg.Data["exclude_snoozed"].(bool); ok {
		excludeSnoozed = es
	}

	if feed == nil {
		return map[string]interface{}{
			"error":      "attention_feed_unavailable",
			"error_code": "ATTENTION_UNAVAILABLE",
		}
	}

	// Resolve every membership before consuming replay or replacing the
	// current subscription. A transient lookup failure must not install a
	// narrower scope that silently advances past project-wide events.
	scope, err := feed.Scope(session)
	if err != nil {
		return attentionSubscriptionFailure(err, feed.Stats())
	}
	topicScopes := make(map[string]robot.AttentionScope, len(topics))
	for _, topic := range topics {
		if topic != "attention" && topic != "attention:*" && strings.HasPrefix(topic, "attention:") {
			topicScope, err := feed.Scope(strings.TrimPrefix(topic, "attention:"))
			if err != nil {
				return attentionSubscriptionFailure(err, feed.Stats())
			}
			topicScopes[topic] = topicScope
		}
	}

	prepared, err := prepareAttentionStream(feed, sinceCursor, 100)
	if err != nil {
		return attentionSubscriptionFailure(err, feed.Stats())
	}
	stats := prepared.stats

	// Replace the previous durable subscription and its hub memberships.
	c.cancelAttentionSubscription()

	// Create new attention subscription
	sub := &WSAttentionSub{
		Active:              true,
		Cursor:              sinceCursor,
		SinceCursor:         sinceCursor,
		Session:             session,
		Profile:             profile,
		CategoryFilter:      categoryFilter,
		ActionabilityFilter: actionabilityFilter,
		ExcludeMuted:        excludeMuted,
		ExcludeSnoozed:      excludeSnoozed,
		StartedAt:           time.Now(),
		feed:                feed,
		unsubscribe:         prepared.unsubscribe,
		scope:               scope,
		topicScopes:         topicScopes,
		topics:              append([]string(nil), topics...),
		replaying:           sinceCursor >= 0,
	}
	if sinceCursor < 0 {
		sub.Cursor = prepared.replayBoundary
	}

	// The shared reader has already fenced replay and is collecting later rows.
	// Install topic membership atomically before starting transport delivery.
	c.attentionSubMu.Lock()
	c.attentionSub = sub
	c.Subscribe(topics)
	c.attentionSubMu.Unlock()
	go c.followAttentionStream(prepared, sub)

	// Perform replay if cursor is not "start from now"
	var replayCount int
	if sinceCursor >= 0 {
		// Live rows are read in durable order and buffered while historical
		// replay is serialized. Redaction failures still stop both paths.
		var replayErr error
		replayCount, replayErr = c.deliverAttentionReplay(prepared.replayEvents, topics, sub)
		if replayErr != nil {
			c.attentionSubMu.Lock()
			streamErr := sub.streamErr
			c.attentionSubMu.Unlock()
			c.cancelAttentionSubscriptionIfCurrent(sub)
			if streamErr != nil {
				return attentionSubscriptionFailure(streamErr, feed.Stats())
			}
			if errors.Is(replayErr, errAttentionOverflow) {
				return map[string]interface{}{"error": replayErr.Error(), "error_code": "ATTENTION_BACKPRESSURE"}
			}
			if errors.Is(replayErr, errAttentionSubChanged) {
				return map[string]interface{}{
					"error":      "attention subscription was replaced during replay; retry subscription",
					"error_code": "ATTENTION_REPLAY_FAILED",
				}
			}
			return map[string]interface{}{
				"error":      "attention replay could not be disclosed safely; resynchronize the subscription",
				"error_code": "REDACTION_FAILED",
			}
		}
		// Drain any live frames buffered during replay strictly in cursor order
		// and deduplicated against sub.Cursor before enabling direct live sends.
		c.attentionSubMu.Lock()
		if c.attentionSub == sub && sub.Active {
			// Filtered replay rows have also been processed successfully.
			sub.Cursor = max(sub.Cursor, prepared.replayBoundary)
			for _, frame := range sub.pendingLive {
				if frame.cursor <= sub.Cursor {
					continue
				}
				// Removing one overlapping route must not discard an event
				// still covered by another subscribed session or wildcard.
				routed, err := c.routeAttentionFrame(&frame, sub)
				if err != nil {
					sub.Active = false
					break
				}
				if !routed {
					continue
				}
				if c.trySend(frame.data, nil) {
					sub.Cursor = frame.cursor
					sub.EventCount++
				} else {
					c.stopAttentionOnOverflow(sub)
					break
				}
			}
		}
		sub.replaying = false
		sub.pendingLive = nil
		c.attentionSubMu.Unlock()
	}

	// Live delivery may have failed while replay was in progress, including
	// an empty replay. Never report that inactive subscription as accepted.
	c.attentionSubMu.Lock()
	replaced := c.attentionSub != sub
	active := !replaced && sub.Active
	overflow := sub.DroppedCount > 0
	streamErr := sub.streamErr
	c.attentionSubMu.Unlock()
	if !active {
		c.cancelAttentionSubscriptionIfCurrent(sub)
		if overflow && !replaced {
			return map[string]interface{}{"error": errAttentionOverflow.Error(), "error_code": "ATTENTION_BACKPRESSURE"}
		}
		if replaced {
			return map[string]interface{}{
				"error":      "attention subscription was replaced during subscribe; retry subscription",
				"error_code": "ATTENTION_REPLAY_FAILED",
			}
		}
		if streamErr != nil {
			return attentionSubscriptionFailure(streamErr, feed.Stats())
		}
		return map[string]interface{}{
			"error":      "attention subscription is no longer active; resynchronize the subscription",
			"error_code": "REDACTION_FAILED",
		}
	}

	// Build response
	result := map[string]interface{}{
		"subscribed":    true,
		"topics":        topics,
		"since_cursor":  sinceCursor,
		"oldest_cursor": attentionReplayEarliestCursor(stats),
		"newest_cursor": stats.NewestCursor,
		"replay_count":  replayCount,
	}
	if session != "" {
		result["session_filter"] = session
	}
	if profile != "" {
		result["profile"] = profile
	}
	return result
}

func attentionSubscriptionFailure(err error, stats robot.JournalStats) map[string]interface{} {
	var expired *robot.CursorExpiredError
	if errors.As(err, &expired) {
		return map[string]interface{}{
			"error":          "cursor_expired",
			"error_code":     robot.ErrCodeCursorExpired,
			"oldest_cursor":  expired.EarliestCursor,
			"newest_cursor":  stats.NewestCursor,
			"resync_hint":    "Resync via --robot-snapshot, then resubscribe with since_cursor=-1",
			"resync_command": "ntm --robot-snapshot",
		}
	}
	if errors.Is(err, robot.ErrAttentionDurabilityLost) {
		return map[string]interface{}{
			"error":          "attention stream is no longer resumable; resync required",
			"error_code":     "ATTENTION_DURABILITY_LOST",
			"resync_command": "ntm --robot-snapshot",
		}
	}
	return map[string]interface{}{
		"error":      "attention replay failed; retry the subscription",
		"error_code": "ATTENTION_REPLAY_FAILED",
	}
}

func (c *WSClient) followAttentionStream(prepared *preparedAttentionStream, sub *WSAttentionSub) {
	defer prepared.unsubscribe()
	for {
		select {
		case <-prepared.doneCh:
			return
		case err := <-prepared.errorCh:
			failure := attentionSubscriptionFailure(err, prepared.stats)
			c.attentionSubMu.Lock()
			if c.attentionSub == sub && sub.Active {
				sub.Active = false
				sub.streamErr = err
				if !c.sendError("", failure["error_code"].(string), failure["error"].(string)) {
					c.stopAttentionOnOverflow(sub)
				}
			}
			c.attentionSubMu.Unlock()
			return
		case event := <-prepared.eventCh:
			c.deliverAttentionEvent(event, sub)
			c.attentionSubMu.Lock()
			active := c.attentionSub == sub && sub.Active
			c.attentionSubMu.Unlock()
			if !active {
				return
			}
		}
	}
}

var errAttentionSubChanged = errors.New("attention subscription changed during replay")
var errAttentionOverflow = errors.New("attention queue filled; reconnect from the last received cursor")

// stopAttentionOnOverflow runs under attentionSubMu. Closing the connection
// via the writer makes loss visible even to an idle client with a full queue.
func (c *WSClient) stopAttentionOnOverflow(sub *WSAttentionSub) {
	sub.Active = false
	sub.DroppedCount++
	select {
	case c.attentionOverflow <- struct{}{}:
	default:
	}
}

// cancelAttentionSubscription stops any existing attention subscription.
func (c *WSClient) cancelAttentionSubscription() {
	c.attentionSubMu.Lock()
	sub := c.attentionSub
	c.attentionSub = nil
	if sub != nil && len(sub.topics) > 0 {
		c.Unsubscribe(sub.topics)
	}
	c.attentionSubMu.Unlock()

	if sub != nil && sub.unsubscribe != nil {
		sub.unsubscribe()
	}
}

// cancelAttentionSubscriptionIfCurrent stops expected only if it is still the
// client's active attention subscription, avoiding clobbering a concurrent
// replacement subscription.
func (c *WSClient) cancelAttentionSubscriptionIfCurrent(expected *WSAttentionSub) {
	if expected == nil {
		return
	}
	c.attentionSubMu.Lock()
	if c.attentionSub != expected {
		c.attentionSubMu.Unlock()
		return
	}
	c.attentionSub = nil
	if len(expected.topics) > 0 {
		c.Unsubscribe(expected.topics)
	}
	c.attentionSubMu.Unlock()

	if expected.unsubscribe != nil {
		expected.unsubscribe()
	}
}

func (c *WSClient) removeAttentionTopics(topics []string) {
	c.attentionSubMu.Lock()
	sub := c.attentionSub
	if sub == nil {
		c.attentionSubMu.Unlock()
		return
	}
	remaining := make([]string, 0, len(sub.topics))
	for _, subscribed := range sub.topics {
		remove := false
		for _, requested := range topics {
			if subscribed == requested {
				remove = true
				break
			}
		}
		if !remove {
			remaining = append(remaining, subscribed)
		}
	}
	sub.topics = remaining
	if len(remaining) != 0 {
		c.attentionSubMu.Unlock()
		return
	}
	c.attentionSub = nil
	c.attentionSubMu.Unlock()
	if sub.unsubscribe != nil {
		sub.unsubscribe()
	}
}

// attentionTopic selects the subscribed route for a session event or an event
// from its verified project. Unattributed global events require a wildcard.
func (sub WSAttentionSub) attentionTopic(event robot.AttentionEvent) string {
	if len(sub.topics) == 0 {
		return "attention"
	}
	wildcard := false
	for _, topic := range sub.topics {
		if topic == "attention" || topic == "attention:*" {
			wildcard = true
			continue
		}
		if !strings.HasPrefix(topic, "attention:") {
			continue
		}
		scope, ok := sub.topicScopes[topic]
		if !ok {
			scope = robot.AttentionScope{Session: strings.TrimPrefix(topic, "attention:")}
		}
		if scope.Session != "" && scope.Matches(event) {
			return topic
		}
	}
	if wildcard {
		return "attention"
	}
	return ""
}

// routeAttentionFrame rechecks topic coverage while attentionSubMu is held.
// The selected route can disappear while serialization is outside the lock or
// while a live frame waits behind replay. Retained overlapping subscriptions
// still authorize delivery; losing every matching route does not.
//
// Rerouting rewrites the frozen envelope, preserving exact JSON numbers and
// avoiding a second call to any custom payload marshaler. A different route is
// checked against the current redaction policy before it becomes observable.
func (c *WSClient) routeAttentionFrame(frame *bufferedAttentionFrame, sub *WSAttentionSub) (bool, error) {
	topic := sub.attentionTopic(frame.event)
	if topic == "" {
		return false, nil
	}
	if topic == frame.topic {
		return true, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(frame.data, &fields); err != nil {
		return false, errors.New("cannot decode attention event envelope")
	}
	var eventType string
	if err := json.Unmarshal(fields["event_type"], &eventType); err != nil {
		return false, errors.New("cannot decode attention event type")
	}
	rerouted := &WSEvent{Topic: topic, EventType: eventType, Data: fields["data"]}
	if c.hub != nil {
		if err := c.hub.redactEvent(rerouted); err != nil {
			return false, err
		}
	}
	encodedTopic, err := json.Marshal(topic)
	if err != nil {
		return false, errors.New("cannot encode attention event route")
	}
	encodedData, err := json.Marshal(rerouted.Data)
	if err != nil {
		return false, errors.New("cannot encode rerouted attention event data")
	}
	fields["topic"], fields["data"] = encodedTopic, encodedData
	data, err := json.Marshal(fields)
	if err != nil {
		return false, errors.New("cannot encode rerouted attention event envelope")
	}
	frame.topic, frame.data = topic, data
	return true, nil
}

// deliverAttentionEvent delivers a single attention event to the client.
// matchesAttentionSub applies topic, session, profile, category, actionability,
// and operator muted/snoozed exclusion filters consistently for both replay and
// live WebSocket attention delivery.
func matchesAttentionSub(sub WSAttentionSub, event robot.AttentionEvent) bool {
	if sub.attentionTopic(event) == "" {
		return false
	}
	scope := sub.scope
	if scope.Session != sub.Session {
		scope = robot.AttentionScope{Session: sub.Session}
	}
	if sub.Profile != "" {
		resolved := robot.ResolveEffectiveFilters(sub.Profile, robot.ProfileFilters{})
		if !resolved.MatchesFilters(&event) {
			return false
		}
	}
	if !matchesAttentionFilters(event, sub.CategoryFilter, scope, sub.ActionabilityFilter) {
		return false
	}
	if sub.ExcludeMuted && attentionEventIsMuted(event) {
		return false
	}
	if sub.ExcludeSnoozed && attentionEventIsSnoozed(event, time.Now().UTC()) {
		return false
	}
	return true
}

func attentionEventHasPriorityOverride(event robot.AttentionEvent) bool {
	if event.Details == nil {
		return false
	}
	override, ok := event.Details["attention_override_priority"].(string)
	return ok && strings.TrimSpace(override) != ""
}

func attentionEventIsMuted(event robot.AttentionEvent) bool {
	if event.Details == nil {
		return false
	}
	if pinned, ok := event.Details["attention_pinned"].(bool); ok && pinned {
		return false
	}
	if attentionEventHasPriorityOverride(event) {
		return false
	}
	if reason, ok := event.Details["attention_hidden_reason"].(string); ok && strings.TrimSpace(reason) != "" {
		return strings.EqualFold(strings.TrimSpace(reason), "muted")
	}
	if muted, ok := event.Details["attention_muted"].(bool); ok && muted {
		return true
	}
	if st, ok := event.Details["attention_state"].(string); ok && strings.EqualFold(strings.TrimSpace(st), "muted") {
		return true
	}
	return false
}

func attentionEventIsSnoozed(event robot.AttentionEvent, now time.Time) bool {
	if event.Details == nil {
		return false
	}
	if pinned, ok := event.Details["attention_pinned"].(bool); ok && pinned {
		return false
	}
	if attentionEventHasPriorityOverride(event) {
		return false
	}
	hasState := false
	stateIsSnoozed := false
	if st, ok := event.Details["attention_state"].(string); ok && strings.TrimSpace(st) != "" {
		hasState = true
		stateIsSnoozed = strings.EqualFold(strings.TrimSpace(st), "snoozed")
		if !stateIsSnoozed {
			return false
		}
	}
	if raw, ok := event.Details["attention_snoozed_until"].(string); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		if until, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
			return now.Before(until)
		}
		if until, err := time.Parse(time.RFC3339, trimmed); err == nil {
			return now.Before(until)
		}
	}
	return hasState && stateIsSnoozed
}

type attentionEventHydrator interface {
	HydrateEvent(event robot.AttentionEvent) robot.AttentionEvent
}

// Applies subscription filters, runs redaction immediately (so redaction
// failures fail-fast even during replay), buffers valid live frames until
// historical replay completes so cursors never interleave or duplicate, and
// advances cursor position atomically under attentionSubMu.
func (c *WSClient) deliverAttentionEvent(event robot.AttentionEvent, expected *WSAttentionSub) {
	c.attentionSubMu.Lock()
	sub := c.attentionSub
	if sub == nil || sub != expected || !sub.Active {
		c.attentionSubMu.Unlock()
		return
	}
	criteria := *sub
	c.attentionSubMu.Unlock()

	// Skip events already sent during replay
	if event.Cursor <= criteria.Cursor {
		return
	}

	// Skip transport heartbeat events (handled separately)
	if event.Type == robot.EventType(robot.DefaultTransportLiveness.HeartbeatType) {
		return
	}

	// Hydrate live events with durable operator state when mute/snooze exclusion
	// is active so muted or snoozed items are filtered on live delivery as well
	// as during historical replay. Prefer the subscribed feed over the global feed.
	if (criteria.ExcludeMuted || criteria.ExcludeSnoozed) &&
		(event.Details == nil || event.Details["attention_state"] == nil) {
		if hydrator, ok := criteria.feed.(attentionEventHydrator); ok {
			event = hydrator.HydrateEvent(event)
		} else if globalFeed := robot.GetAttentionFeed(); globalFeed != nil {
			event = globalFeed.HydrateEvent(event)
		}
	}

	// Apply session, profile, category, actionability, and muted/snoozed filters
	if !matchesAttentionSub(criteria, event) {
		return
	}

	topic := criteria.attentionTopic(event)

	// Build event envelope
	wsEvent := &WSEvent{
		Type:      WSMsgEvent,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Seq:       event.Cursor, // Use attention cursor as seq for correlation
		Topic:     topic,
		EventType: string(event.Type),
		Data:      event,
	}

	if c.hub != nil {
		if err := c.hub.redactEvent(wsEvent); err != nil {
			// Do not let a later cursor conceal the withheld event. The next
			// subscribe replaces this inactive subscription and releases its
			// feed callback; an in-flight callback for a replaced subscription
			// must not stop the new one.
			c.attentionSubMu.Lock()
			current := c.attentionSub == expected && expected.Active && expected.attentionTopic(event) != ""
			if current {
				expected.Active = false
				if !c.sendError("", "REDACTION_FAILED", "attention event could not be disclosed safely; resynchronize the subscription") {
					c.stopAttentionOnOverflow(expected)
				}
			}
			c.attentionSubMu.Unlock()
			return
		}
	}
	data, err := json.Marshal(wsEvent)
	if err != nil {
		return
	}

	// Redaction can take time, so a replay failure or replacement may have
	// invalidated the snapshot. Sending and committing the cursor must be one
	// operation with respect to those changes.
	c.attentionSubMu.Lock()
	if c.attentionSub != expected || !expected.Active || event.Cursor <= expected.Cursor {
		c.attentionSubMu.Unlock()
		return
	}
	frame := bufferedAttentionFrame{cursor: event.Cursor, topic: topic, data: data, event: event}
	routed, err := c.routeAttentionFrame(&frame, expected)
	if err != nil {
		expected.Active = false
		if !c.sendError("", "REDACTION_FAILED", "attention event could not be disclosed safely; resynchronize the subscription") {
			c.stopAttentionOnOverflow(expected)
		}
		c.attentionSubMu.Unlock()
		return
	}
	if !routed {
		c.attentionSubMu.Unlock()
		return
	}
	if expected.replaying {
		const maxPendingLiveEvents = 4096
		if len(expected.pendingLive) < maxPendingLiveEvents {
			expected.pendingLive = append(expected.pendingLive, frame)
		} else {
			c.stopAttentionOnOverflow(expected)
		}
		c.attentionSubMu.Unlock()
		return
	}
	sent := c.trySend(frame.data, nil)
	if sent {
		expected.Cursor = event.Cursor
		expected.EventCount++
	} else {
		c.stopAttentionOnOverflow(expected)
	}
	c.attentionSubMu.Unlock()
}

// deliverAttentionReplay delivers replayed attention events to the client.
// Returns the count of events delivered and refuses an unsafe replay so the
// caller cannot acknowledge a partial subscription as successful.
func (c *WSClient) deliverAttentionReplay(events []robot.AttentionEvent, topics []string, sub *WSAttentionSub) (int, error) {
	if sub == nil {
		return 0, nil
	}

	c.attentionSubMu.Lock()
	replayTopics := sub.topics
	if len(replayTopics) == 0 {
		replayTopics = topics
	}
	criteria := WSAttentionSub{
		SinceCursor:         sub.SinceCursor,
		Session:             sub.Session,
		Profile:             sub.Profile,
		CategoryFilter:      sub.CategoryFilter,
		ActionabilityFilter: sub.ActionabilityFilter,
		ExcludeMuted:        sub.ExcludeMuted,
		ExcludeSnoozed:      sub.ExcludeSnoozed,
		topics:              append([]string(nil), replayTopics...),
		scope:               sub.scope,
		topicScopes:         sub.topicScopes,
	}
	c.attentionSubMu.Unlock()

	delivered := 0
	for _, event := range events {
		// Skip events before cursor
		if event.Cursor <= criteria.SinceCursor {
			continue
		}

		// Skip transport heartbeats
		if event.Type == robot.EventType(robot.DefaultTransportLiveness.HeartbeatType) {
			continue
		}

		// Apply session, profile, category, actionability, and muted/snoozed filters
		if !matchesAttentionSub(criteria, event) {
			continue
		}

		topic := criteria.attentionTopic(event)

		// Build replay event
		wsEvent := &WSEvent{
			Type:      WSMsgEvent,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Seq:       event.Cursor,
			Topic:     topic,
			EventType: string(event.Type),
			Data:      event,
		}

		if c.hub != nil {
			if err := c.hub.redactEvent(wsEvent); err != nil {
				c.attentionSubMu.Lock()
				if c.attentionSub == sub {
					sub.Active = false
				}
				c.attentionSubMu.Unlock()
				return delivered, err
			}
		}
		data, err := json.Marshal(wsEvent)
		if err != nil {
			continue
		}

		c.attentionSubMu.Lock()
		if c.attentionSub != sub {
			c.attentionSubMu.Unlock()
			return delivered, errAttentionSubChanged
		}
		if !sub.Active {
			overflow := sub.DroppedCount > 0
			c.attentionSubMu.Unlock()
			if overflow {
				return delivered, errAttentionOverflow
			}
			return delivered, errors.New("attention subscription became inactive during replay")
		}
		frame := bufferedAttentionFrame{cursor: event.Cursor, topic: topic, data: data, event: event}
		routed, err := c.routeAttentionFrame(&frame, sub)
		if err != nil {
			sub.Active = false
			c.attentionSubMu.Unlock()
			return delivered, err
		}
		if !routed {
			c.attentionSubMu.Unlock()
			continue
		}
		if !c.trySend(frame.data, nil) {
			c.stopAttentionOnOverflow(sub)
			c.attentionSubMu.Unlock()
			return delivered, errAttentionOverflow
		}
		delivered++
		if event.Cursor > sub.Cursor {
			sub.Cursor = event.Cursor
		}
		c.attentionSubMu.Unlock()
	}

	return delivered, nil
}

// extractStringSlice extracts a string slice from an interface{}.
func extractStringSlice(v interface{}) []string {
	if v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []string:
		return arr
	case []interface{}:
		result := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	}
	return nil
}

func (c *WSClient) closeSend() {
	if c == nil || c.send == nil {
		return
	}
	c.sendMu.Lock()
	if !c.sendClosed {
		c.sendClosed = true
		close(c.send)
	}
	c.sendMu.Unlock()
}

func (c *WSClient) trySendStatus(data []byte) (sent, closed bool) {
	if c == nil || c.send == nil {
		return false, true
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.sendClosed {
		return false, true
	}
	// Guard against callers that close c.send directly without closeSend().
	defer func() {
		if recover() != nil {
			c.sendClosed = true
			sent = false
			closed = true
		}
	}()
	select {
	case c.send <- data:
		return true, false
	default:
		return false, false
	}
}

func (c *WSClient) trySend(data []byte, onDrop func()) bool {
	sent, closed := c.trySendStatus(data)
	if !sent && !closed && onDrop != nil {
		onDrop()
	}
	return sent
}

// sendError sends a WebSocket error frame.
func (c *WSClient) sendError(requestID, code, message string) bool {
	errMsg := WSError{
		Type:      WSMsgError,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		RequestID: requestID,
		Code:      code,
		Message:   message,
	}
	data, err := json.Marshal(errMsg)
	if err != nil {
		return false
	}
	return c.trySend(data, func() {
		log.Printf("ws client buffer full, dropping error id=%s", c.id)
	})
}

// sendAck sends a WebSocket acknowledgment frame.
func (c *WSClient) sendAck(requestID string, data map[string]interface{}) bool {
	ack := WSMessage{
		Type:      WSMsgAck,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		RequestID: requestID,
		Data:      data,
	}
	msg, err := json.Marshal(ack)
	if err != nil {
		return false
	}
	return c.trySend(msg, func() {
		log.Printf("ws client buffer full, dropping ack id=%s", c.id)
	})
}

// sendPong sends a WebSocket pong response.
func (c *WSClient) sendPong(requestID string) {
	pong := WSMessage{
		Type:      WSMsgPong,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		RequestID: requestID,
	}
	data, err := json.Marshal(pong)
	if err != nil {
		return
	}
	c.trySend(data, func() {
		// Buffer full, skip
	})
}
