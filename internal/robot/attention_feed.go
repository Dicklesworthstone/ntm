// Package robot provides machine-readable output for AI agents.
// attention_feed.go implements the attention feed runtime components.
package robot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ntmevents "github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/integrations/pt"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// AttentionStore defines the interface for durable attention event storage.
// This interface allows the AttentionFeed to persist events to SQLite.
type AttentionStore interface {
	// AppendAttentionEvent inserts an attention event and returns its cursor.
	AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error)
	// GetAttentionEventsSince returns events with cursor > sinceCursor.
	GetAttentionEventsSince(sinceCursor int64, limit int) ([]state.StoredAttentionEvent, error)
	// GetAttentionEventsInTimeRange returns events inside a bounded time window.
	GetAttentionEventsInTimeRange(start, end time.Time, limit int) ([]state.StoredAttentionEvent, error)
	// GetAttentionEventsAsOfPage returns historical rows in descending (ts, cursor) order.
	GetAttentionEventsAsOfPage(start, end time.Time, limit int, head int64, before *state.StoredAttentionEvent) ([]state.StoredAttentionEvent, error)
	// GetAttentionItemStatesForCursors returns durable operator state keyed by cursor.
	GetAttentionItemStatesForCursors(cursors []int64) (map[int64]state.AttentionItemState, error)
	// GetAttentionReplayWindow returns the currently replayable cursor range.
	GetAttentionReplayWindow() (state.AttentionReplayWindow, error)
	// GetLatestEventCursor returns the most recent event cursor.
	GetLatestEventCursor() (int64, error)
	// GetEventsForIncident returns attention events linked to an incident.
	GetEventsForIncident(incidentID string, limit int) ([]state.StoredAttentionEvent, error)
	// GetIncident loads an incident row by ID.
	GetIncident(id string) (*state.Incident, error)
	// GCExpiredEvents deletes events past their expiration time.
	GCExpiredEvents() (int64, error)
}

type ReconstructionConfidence string

const (
	ReconstructionConfidenceHigh        ReconstructionConfidence = "high"
	ReconstructionConfidenceMedium      ReconstructionConfidence = "medium"
	ReconstructionConfidenceLow         ReconstructionConfidence = "low"
	ReconstructionConfidenceUnavailable ReconstructionConfidence = "unavailable"
)

// ReconstructionMeta describes how a bounded historical response was reconstructed.
type ReconstructionMeta struct {
	RequestedAt    string                   `json:"requested_at,omitempty"`
	Method         string                   `json:"method"`
	Source         string                   `json:"source"`
	EventsReplayed int                      `json:"events_replayed"`
	GapsDetected   int                      `json:"gaps_detected"`
	Interpolations int                      `json:"interpolations"`
	StartedAt      string                   `json:"started_at"`
	CompletedAt    string                   `json:"completed_at"`
	DurationMs     int64                    `json:"duration_ms"`
	Confidence     ReconstructionConfidence `json:"confidence"`
	Warnings       []string                 `json:"warnings,omitempty"`
	ActualStart    string                   `json:"actual_start,omitempty"`
	ActualEnd      string                   `json:"actual_end,omitempty"`
	Partial        bool                     `json:"partial,omitempty"`
}

// =============================================================================
// Configuration
// =============================================================================

// AttentionFeedConfig controls the behavior of the attention feed.
type AttentionFeedConfig struct {
	// JournalSize is the maximum number of events retained for replay.
	// Events beyond this limit are garbage-collected.
	// Default: 10000
	JournalSize int

	// RetentionPeriod is the minimum time events are retained.
	// Events older than this may be garbage-collected even if within JournalSize.
	// Default: 1 hour
	RetentionPeriod time.Duration

	// HeartbeatInterval is how often heartbeat events are emitted.
	// Set to 0 to disable heartbeats.
	// Default: 30 seconds
	HeartbeatInterval time.Duration

	// PendingWriteLimit and PendingWriteByteLimit bound uncommitted writes.
	// These are in-memory retry buffers, not a durable outbox.
	// Defaults: 10000 events and 16 MiB of serialized event payloads.
	PendingWriteLimit     int
	PendingWriteByteLimit int

	// RetryInterval controls retries after a durable write fails. Retrying does
	// not depend on heartbeat delivery or the presence of subscribers.
	// Default: 1 second.
	RetryInterval time.Duration

	// ShutdownRetryTimeout bounds a final flush between write attempts. Stop
	// joins an in-flight store call; it cannot cancel that call's existing API.
	// The final pass stops at its first persistence error.
	// Default: 2 seconds.
	ShutdownRetryTimeout time.Duration
}

// DefaultAttentionFeedConfig returns sensible defaults.
func DefaultAttentionFeedConfig() AttentionFeedConfig {
	return AttentionFeedConfig{
		JournalSize:           10000,
		RetentionPeriod:       time.Hour,
		HeartbeatInterval:     30 * time.Second,
		PendingWriteLimit:     10000,
		PendingWriteByteLimit: 16 << 20,
		RetryInterval:         time.Second,
		ShutdownRetryTimeout:  2 * time.Second,
	}
}

// =============================================================================
// Cursor Allocator
// =============================================================================

// CursorAllocator generates monotonically increasing cursors.
// It is safe for concurrent use.
type CursorAllocator struct {
	counter atomic.Int64
}

// NewCursorAllocator creates a new cursor allocator starting from 1.
// Cursor 0 is reserved to mean "no cursor" or "start from beginning".
func NewCursorAllocator() *CursorAllocator {
	return &CursorAllocator{}
}

// Next returns the next cursor value.
// Cursors are guaranteed to be strictly monotonically increasing.
func (c *CursorAllocator) Next() int64 {
	return c.counter.Add(1)
}

// Current returns the most recently allocated cursor.
// Returns 0 if no cursors have been allocated.
func (c *CursorAllocator) Current() int64 {
	return c.counter.Load()
}

// AdvanceTo raises the cursor to at least next without ever moving it backwards.
func (c *CursorAllocator) AdvanceTo(next int64) {
	current := c.counter.Load()
	for current < next && !c.counter.CompareAndSwap(current, next) {
		current = c.counter.Load()
	}
}

// =============================================================================
// Journal Entry
// =============================================================================

// journalEntry wraps an event with metadata for the journal.
type journalEntry struct {
	event     AttentionEvent
	timestamp time.Time
}

// =============================================================================
// Attention Journal
// =============================================================================

// AttentionJournal is a bounded, thread-safe buffer for attention events.
// It supports replay from a cursor and automatic garbage collection.
type AttentionJournal struct {
	mu        sync.Mutex
	entries   []journalEntry
	size      int
	oldest    int64
	newest    int64
	lastEvent time.Time
	retention time.Duration

	// Metrics for observability
	totalAppended   atomic.Int64
	totalEvicted    atomic.Int64
	replayRequests  atomic.Int64
	expiredRequests atomic.Int64
}

// NewAttentionJournal creates a new journal with the specified capacity.
func NewAttentionJournal(size int, retention time.Duration) *AttentionJournal {
	if size < 1 {
		size = 1000
	}
	if retention <= 0 {
		retention = time.Hour
	}
	return &AttentionJournal{
		entries:   make([]journalEntry, 0, size),
		size:      size,
		retention: retention,
	}
}

// Append adds an event to the journal.
// The event must already have a cursor assigned.
func (j *AttentionJournal) Append(event AttentionEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()

	now := time.Now()
	j.pruneLocked(now)

	entry := journalEntry{
		event:     cloneAttentionEvent(event),
		timestamp: now,
	}

	if len(j.entries) >= j.size {
		overflow := len(j.entries) - j.size + 1
		j.entries = j.entries[overflow:]
		j.totalEvicted.Add(int64(overflow))
	}

	j.entries = append(j.entries, entry)
	j.oldest = j.entries[0].event.Cursor
	j.newest = event.Cursor
	j.lastEvent = now
	j.totalAppended.Add(1)
}

// Replay returns events with cursor > sinceCursor.
// If sinceCursor is expired, returns ErrCursorExpired.
// If sinceCursor is 0, returns all available events.
// If sinceCursor is -1, returns no events (caller wants to start from "now").
func (j *AttentionJournal) Replay(sinceCursor int64, limit int) ([]AttentionEvent, int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.replayRequests.Add(1)
	j.pruneLocked(time.Now())

	// Handle special cursor values
	if sinceCursor == -1 {
		// Start from "now" - return newest cursor, no events
		return []AttentionEvent{}, j.newest, nil
	}

	if limit <= 0 {
		limit = 100
	}

	// Check if cursor is expired
	if sinceCursor > 0 && j.cursorExpiredLocked(sinceCursor) {
		j.expiredRequests.Add(1)
		return nil, 0, &CursorExpiredError{
			RequestedCursor: sinceCursor,
			EarliestCursor:  j.earliestReplayCursorLocked(),
			RetentionPeriod: j.retention,
		}
	}

	events := make([]AttentionEvent, 0, minInt(limit, len(j.entries)))
	for _, entry := range j.entries {
		if entry.event.Cursor <= sinceCursor {
			continue
		}
		events = append(events, cloneAttentionEvent(entry.event))
		if len(events) == limit {
			break
		}
	}

	return events, j.newest, nil
}

func (j *AttentionJournal) replayRecentMatching(minCursor int64, limit int, matches func(AttentionEvent) bool) ([]AttentionEvent, int64) {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.replayRequests.Add(1)
	j.pruneLocked(time.Now())

	if limit <= 0 {
		limit = 100
	}

	events := make([]AttentionEvent, 0, minInt(limit, len(j.entries)))
	for i := len(j.entries) - 1; i >= 0 && len(events) < limit; i-- {
		ev := j.entries[i].event
		if ev.Cursor < minCursor {
			break
		}
		if !matches(ev) {
			continue
		}
		events = append(events, cloneAttentionEvent(ev))
	}
	for i, k := 0, len(events)-1; i < k; i, k = i+1, k-1 {
		events[i], events[k] = events[k], events[i]
	}
	return events, j.newest
}

// Stats returns current journal statistics.
func (j *AttentionJournal) Stats() JournalStats {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.pruneLocked(time.Now())

	var lastEventTime *time.Time
	if !j.lastEvent.IsZero() {
		ts := j.lastEvent.UTC()
		lastEventTime = &ts
	}

	return JournalStats{
		Size:            j.size,
		Count:           len(j.entries),
		OldestCursor:    j.oldest,
		NewestCursor:    j.newest,
		LastEventTime:   lastEventTime,
		RetentionPeriod: j.retention,
		TotalAppended:   j.totalAppended.Load(),
		TotalEvicted:    j.totalEvicted.Load(),
		ReplayRequests:  j.replayRequests.Load(),
		ExpiredRequests: j.expiredRequests.Load(),
	}
}

// RangeStats returns retained journal stats for entries with cursor >= minCursor.
func (j *AttentionJournal) RangeStats(minCursor int64) (count int, oldest, newest int64) {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.pruneLocked(time.Now())

	for _, entry := range j.entries {
		if entry.event.Cursor < minCursor {
			continue
		}
		if count == 0 {
			oldest = entry.event.Cursor
		}
		count++
		newest = entry.event.Cursor
	}

	return count, oldest, newest
}

func (j *AttentionJournal) pruneLocked(now time.Time) {
	if len(j.entries) == 0 {
		j.oldest = 0
		return
	}

	cutoff := now.Add(-j.retention)
	trim := 0
	for trim < len(j.entries) && j.entries[trim].timestamp.Before(cutoff) {
		trim++
	}
	if trim > 0 {
		j.entries = j.entries[trim:]
		j.totalEvicted.Add(int64(trim))
	}

	if len(j.entries) == 0 {
		j.oldest = 0
		return
	}
	j.oldest = j.entries[0].event.Cursor
}

func (j *AttentionJournal) cursorExpiredLocked(sinceCursor int64) bool {
	if sinceCursor <= 0 || j.newest == 0 {
		return false
	}
	if len(j.entries) == 0 {
		return sinceCursor < j.newest
	}
	earliest := j.entries[0].event.Cursor
	return sinceCursor < earliest-1
}

func (j *AttentionJournal) earliestReplayCursorLocked() int64 {
	if len(j.entries) > 0 {
		return j.entries[0].event.Cursor
	}
	return j.newest
}

// JournalStats contains observability metrics for the journal.
type JournalStats struct {
	Size            int           `json:"size"`
	Count           int           `json:"count"`
	OldestCursor    int64         `json:"oldest_cursor"`
	NewestCursor    int64         `json:"newest_cursor"`
	LastEventTime   *time.Time    `json:"last_event_time,omitempty"`
	RetentionPeriod time.Duration `json:"retention_period"`
	TotalAppended   int64         `json:"total_appended"`
	TotalEvicted    int64         `json:"total_evicted"`
	ReplayRequests  int64         `json:"replay_requests"`
	ExpiredRequests int64         `json:"expired_requests"`

	PendingWrites        int    `json:"pending_writes,omitempty"`
	PendingWriteBytes    int    `json:"pending_write_bytes,omitempty"`
	RejectedWrites       uint64 `json:"rejected_writes,omitempty"`
	LastPersistenceError string `json:"last_persistence_error,omitempty"`
	PersistenceDegraded  bool   `json:"persistence_degraded,omitempty"`
}

// =============================================================================
// Cursor Expired Error
// =============================================================================

// ErrAttentionDurabilityLost means this feed allocated journal-only cursors
// after a failed store write. Those cursors can conflict with another process's
// durable events, so a resumable stream must stop instead of merging the tails.
var ErrAttentionDurabilityLost = errors.New("attention feed lost durable cursor continuity")

// Strict publishers retain responsibility for retrying these errors. They are
// never queued internally after an error is returned to their caller.
var (
	ErrAttentionFeedStopped        = errors.New("attention feed is stopped")
	ErrAttentionPersistencePending = errors.New("attention feed has pending durable writes")
	ErrAttentionWriteQueueFull     = errors.New("attention durable write queue is full")
)

// CursorExpiredError indicates a cursor references garbage-collected events.
type CursorExpiredError struct {
	RequestedCursor int64
	EarliestCursor  int64
	RetentionPeriod time.Duration
}

func (e *CursorExpiredError) Error() string {
	return fmt.Sprintf("cursor %d has expired (earliest available: %d, retention: %s)",
		e.RequestedCursor, e.EarliestCursor, e.RetentionPeriod)
}

// ToDetails converts the error to CursorExpiredDetails for JSON output.
func (e *CursorExpiredError) ToDetails() CursorExpiredDetails {
	return CursorExpiredDetails{
		RequestedCursor: e.RequestedCursor,
		EarliestCursor:  e.EarliestCursor,
		RetentionPeriod: e.RetentionPeriod.String(),
		ResyncCommand:   "ntm --robot-snapshot",
	}
}

// =============================================================================
// Subscription
// =============================================================================

// AttentionHandler is called for each event in the feed.
type AttentionHandler func(AttentionEvent)

// subscription wraps a handler with an ID for management.
type subscription struct {
	id      uint64
	handler AttentionHandler
}

// =============================================================================
// Attention Feed Service
// =============================================================================

// AttentionFeed is the main service for the attention feed system.
// It manages cursor allocation, event journaling, and subscriptions.
// When a store is configured, events are persisted to SQLite for restart-safe replay.
type AttentionFeed struct {
	config  AttentionFeedConfig
	cursor  *CursorAllocator
	journal *AttentionJournal
	store   AttentionStore // Optional SQLite store for durable persistence

	appendMu            sync.Mutex
	ephemeralFromCursor atomic.Int64 // Defensive fence for an already-diverged cursor space; never reset.
	pendingEvents       []AttentionEvent
	drainingEvents      bool
	recentDedup         map[string]attentionDedupEntry // Protected by appendMu, including retry commits.
	observations        map[string]state.AttentionObservation

	pendingWrites        []attentionPendingWrite
	pendingWriteBytes    int
	rejectedWrites       uint64
	lastPersistenceError string
	retryStarted         bool
	stopped              atomic.Bool

	subMu     sync.RWMutex
	subNextID atomic.Uint64
	subs      map[uint64]subscription

	stopOnce sync.Once
	stopCh   chan struct{}
	stopWg   sync.WaitGroup
}

// attentionPendingWrite owns a serialized envelope and the original persistence
// operation. In particular, a failed transactional cooldown write must never be
// replayed as an unconditional insert. Stored string fields cannot alias the
// caller's mutable Details map or NextActions slice.
type attentionPendingWrite struct {
	event              state.StoredAttentionEvent
	window             time.Duration
	transactionalDedup bool
	bytes              int
}

type attentionDedupEntry struct {
	surfacedAt       time.Time
	suppressedCount  int
	suppressedSince  time.Time
	lastSuppressedAt time.Time
}

// ActuationStage identifies where an actuation event sits in the closed loop.
type ActuationStage string

const (
	ActuationStageRequest      ActuationStage = "request"
	ActuationStageOutcome      ActuationStage = "outcome"
	ActuationStageVerification ActuationStage = "verification"
)

// ActuationRecord is a high-level description of an operator-triggered action
// that should be published into the durable attention stream.
type ActuationRecord struct {
	Session        string
	Action         string
	Stage          ActuationStage
	Source         string
	Method         string
	RequestID      string
	CorrelationID  string
	IdempotencyKey string
	Targets        []string
	Successful     []string
	Failed         []map[string]any
	Confirmations  []map[string]any
	Pending        []string
	MessagePreview string
	Result         string
	Verification   string
	ErrorCode      string
	Error          string
	Blocked        bool
	TimedOut       bool
	ReasonCode     string
	Summary        string
	Actionability  Actionability
	Severity       Severity
}

// AttentionFeedOption is a functional option for configuring AttentionFeed.
type AttentionFeedOption func(*AttentionFeed)

// WithAttentionStore configures a durable SQLite store for attention events.
// When set, events are persisted to survive restarts and support cursor-based replay.
func WithAttentionStore(store AttentionStore) AttentionFeedOption {
	return func(f *AttentionFeed) {
		f.store = store
	}
}

// NewAttentionFeed creates a new attention feed service.
func NewAttentionFeed(config AttentionFeedConfig, opts ...AttentionFeedOption) *AttentionFeed {
	defaults := DefaultAttentionFeedConfig()
	if config.JournalSize == 0 {
		config.JournalSize = defaults.JournalSize
		// Retain the existing zero-config heartbeat default without discarding
		// explicitly configured retry limits or intervals.
		if config.HeartbeatInterval == 0 {
			config.HeartbeatInterval = defaults.HeartbeatInterval
		}
	}
	if config.RetentionPeriod <= 0 {
		config.RetentionPeriod = defaults.RetentionPeriod
	}
	if config.PendingWriteLimit <= 0 {
		config.PendingWriteLimit = defaults.PendingWriteLimit
	}
	if config.PendingWriteByteLimit <= 0 {
		config.PendingWriteByteLimit = defaults.PendingWriteByteLimit
	}
	if config.RetryInterval <= 0 {
		config.RetryInterval = defaults.RetryInterval
	}
	if config.ShutdownRetryTimeout <= 0 {
		config.ShutdownRetryTimeout = defaults.ShutdownRetryTimeout
	}

	feed := &AttentionFeed{
		config:       config,
		cursor:       NewCursorAllocator(),
		journal:      NewAttentionJournal(config.JournalSize, config.RetentionPeriod),
		recentDedup:  make(map[string]attentionDedupEntry),
		observations: make(map[string]state.AttentionObservation),
		subs:         make(map[uint64]subscription),
		stopCh:       make(chan struct{}),
	}

	for _, opt := range opts {
		opt(feed)
	}
	feed.syncCursorFromStore()

	if config.HeartbeatInterval > 0 {
		feed.stopWg.Add(1)
		go feed.heartbeatLoop()
	}
	// The persistence retry worker starts lazily when a write is queued, so
	// ordinary readers and successful publishers need no additional goroutine.
	return feed
}

func (f *AttentionFeed) enqueuePendingEventLocked(event AttentionEvent) bool {
	f.pendingEvents = append(f.pendingEvents, cloneAttentionEvent(event))
	if f.drainingEvents {
		return false
	}
	f.drainingEvents = true
	return true
}

// Append publishes an event immediately when possible. A failed store-backed
// write is retained in a bounded in-memory queue and returns a zero-cursor
// event. Only committed writes reach replay or subscribers. A storeless feed
// continues to allocate its own journal cursors.
func (f *AttentionFeed) Append(event AttentionEvent) AttentionEvent {
	appended, _ := f.appendEvent(event, false)
	return appended
}

// AppendDurable returns a persistence error without taking ownership of the
// event. Its caller retries; enqueueing it here as well would duplicate writes.
func (f *AttentionFeed) AppendDurable(event AttentionEvent) (AttentionEvent, error) {
	return f.appendEvent(event, true)
}

func (f *AttentionFeed) appendEvent(event AttentionEvent, requireDurable bool) (AttentionEvent, error) {
	event = normalizeAttentionEventProject(event)
	event.NextActions = sanitizeNextActions(event.NextActions)
	event.Cursor = 0
	if event.Ts == "" {
		event.Ts = time.Now().UTC().Format(time.RFC3339Nano)
	}

	f.appendMu.Lock()
	if f.stopped.Load() {
		if !requireDurable {
			f.rejectPersistenceWriteLocked(ErrAttentionFeedStopped)
		}
		f.appendMu.Unlock()
		return AttentionEvent{}, ErrAttentionFeedStopped
	}
	if requireDurable && f.store == nil {
		f.appendMu.Unlock()
		return AttentionEvent{}, fmt.Errorf("durable attention store unavailable")
	}
	if f.store != nil && f.ephemeralFromCursor.Load() != 0 {
		if !requireDurable {
			f.rejectPersistenceWriteLocked(ErrAttentionDurabilityLost)
		}
		f.appendMu.Unlock()
		return AttentionEvent{}, ErrAttentionDurabilityLost
	}

	if f.store == nil {
		event.Cursor = f.cursor.Next()
		startDrain := f.recordCommittedEventLocked(event)
		f.appendMu.Unlock()
		if startDrain {
			f.drainPendingEvents()
		}
		return event, nil
	}

	if requireDurable && len(f.pendingWrites) != 0 {
		f.appendMu.Unlock()
		return AttentionEvent{}, ErrAttentionPersistencePending
	}
	write := attentionPendingWrite{event: attentionEventToStored(event, f.config.RetentionPeriod)}
	if len(f.pendingWrites) != 0 {
		err := f.queuePersistenceWriteLocked(write)
		f.appendMu.Unlock()
		return AttentionEvent{}, err
	}

	cursor, _, err := f.persistWriteLocked(write)
	if err != nil {
		f.recordPersistenceErrorLocked(err)
		if requireDurable {
			f.appendMu.Unlock()
			return AttentionEvent{}, fmt.Errorf("persist attention event: %w", err)
		}
		err = f.queuePersistenceWriteLocked(write)
		f.appendMu.Unlock()
		return AttentionEvent{}, err
	}
	event.Cursor = cursor
	f.lastPersistenceError = ""
	startDrain := f.recordCommittedEventLocked(event)
	f.appendMu.Unlock()
	if startDrain {
		f.drainPendingEvents()
	}
	return event, nil
}

// recordCommittedEventLocked is the sole journal/subscriber admission point for
// individual writes, including successful asynchronous retries.
func (f *AttentionFeed) recordCommittedEventLocked(event AttentionEvent) bool {
	f.cursor.AdvanceTo(event.Cursor)
	f.journal.Append(event)
	return f.enqueuePendingEventLocked(event)
}

// persistWriteLocked retries the exact operation selected at admission. Stores
// without the optional transactional cooldown API retain local cooldowns; a
// store that implements that API never falls back to an unconditional insert.
func (f *AttentionFeed) persistWriteLocked(write attentionPendingWrite) (int64, bool, error) {
	if f.store == nil {
		return 0, false, fmt.Errorf("durable attention store unavailable")
	}
	if f.ephemeralFromCursor.Load() != 0 {
		return 0, false, ErrAttentionDurabilityLost
	}
	stored := write.event
	if write.transactionalDedup {
		type deduplicatingStore interface {
			AppendAttentionEventDeduplicated(*state.StoredAttentionEvent, time.Duration) (int64, bool, error)
		}
		store, ok := f.store.(deduplicatingStore)
		if !ok {
			return 0, false, fmt.Errorf("transactional attention cooldown unavailable")
		}
		return store.AppendAttentionEventDeduplicated(&stored, write.window)
	}
	cursor, err := f.store.AppendAttentionEvent(&stored)
	return cursor, err == nil, err
}

func (f *AttentionFeed) recordPersistenceErrorLocked(err error) {
	message := err.Error()
	if message != f.lastPersistenceError {
		log.Printf("attention persistence unavailable: %v", err)
	}
	f.lastPersistenceError = message
}

func (f *AttentionFeed) rejectPersistenceWriteLocked(err error) {
	f.rejectedWrites++
	f.recordPersistenceErrorLocked(err)
}

// queuePersistenceWriteLocked never evicts an admitted event. The byte limit
// measures serialized envelopes, in addition to the independent event limit.
// Saturation is explicit in Stats and logs; it never creates a fake cursor.
func (f *AttentionFeed) queuePersistenceWriteLocked(write attentionPendingWrite) error {
	encoded, err := json.Marshal(write.event)
	if err != nil {
		err = fmt.Errorf("encode pending attention event: %w", err)
		f.rejectPersistenceWriteLocked(err)
		return err
	}
	write.bytes = len(encoded)
	if len(f.pendingWrites) >= f.config.PendingWriteLimit ||
		write.bytes > f.config.PendingWriteByteLimit-f.pendingWriteBytes {
		f.rejectPersistenceWriteLocked(ErrAttentionWriteQueueFull)
		return ErrAttentionWriteQueueFull
	}
	// Own the only pointer field as well as the immutable serialized strings.
	if write.event.ExpiresAt != nil {
		expires := *write.event.ExpiresAt
		write.event.ExpiresAt = &expires
	}
	f.pendingWrites = append(f.pendingWrites, write)
	f.pendingWriteBytes += write.bytes
	if !f.retryStarted {
		f.retryStarted = true
		// Stop takes appendMu before waiting, so a queued write accepted before
		// shutdown cannot race a WaitGroup.Add after Stop's join begins.
		f.stopWg.Add(1)
		go f.persistenceRetryLoop()
	}
	return nil
}

func (f *AttentionFeed) persistenceRetryLoop() {
	defer f.stopWg.Done()
	timer := time.NewTimer(f.config.RetryInterval)
	defer timer.Stop()
	for {
		select {
		case <-f.stopCh:
			f.retryPendingWrites(true)
			return
		case <-timer.C:
			for f.retryPendingWrites(false) {
				// Recovery throughput must not be capped at one batch per
				// retry interval: that can starve strict publishers forever.
				// Yield between successful batches so Stop and publishers run.
				runtime.Gosched()
			}
			timer.Reset(f.config.RetryInterval)
		}
	}
}

// retryPendingWrites commits a FIFO prefix, stopping at the first failed write.
// Runtime batches are bounded so shutdown and strict publishers can acquire
// appendMu. The final pass checks its budget between attempts and joins any
// store call already in progress; the store API has no cancellation parameter.
func (f *AttentionFeed) retryPendingWrites(final bool) bool {
	const runtimeBatchLimit = 128
	var deadline time.Time
	if final {
		deadline = time.Now().Add(f.config.ShutdownRetryTimeout)
	}

	startDrain := false
	f.appendMu.Lock()
	hadPending := len(f.pendingWrites) != 0
	progress, failed := 0, false
	for attempted := 0; len(f.pendingWrites) != 0; attempted++ {
		if !final && (f.stopped.Load() || attempted >= runtimeBatchLimit) {
			break
		}
		if final && !time.Now().Before(deadline) {
			f.recordPersistenceErrorLocked(fmt.Errorf("attention shutdown flush budget exhausted"))
			failed = true
			break
		}
		write := f.pendingWrites[0]
		cursor, appended, err := f.persistWriteLocked(write)
		if err != nil {
			f.recordPersistenceErrorLocked(err)
			failed = true
			break
		}
		progress++
		if write.window > 0 {
			f.recordCooldownResultLocked(write.event.DedupKey, write.event.Ts, appended)
		}
		// A transaction may suppress a queued cooldown event because another
		// process committed it first. That is a successful dequeue with no
		// local cursor, journal entry, or subscriber notification.
		f.pendingWrites[0] = attentionPendingWrite{}
		f.pendingWrites = f.pendingWrites[1:]
		f.pendingWriteBytes -= write.bytes
		if appended {
			event := attentionEventFromStored(write.event)
			event.Cursor = cursor
			if f.recordCommittedEventLocked(event) {
				startDrain = true
			}
		}
	}
	if hadPending && len(f.pendingWrites) == 0 {
		f.lastPersistenceError = ""
	}
	if final && len(f.pendingWrites) != 0 {
		log.Printf("attention feed stopped with %d uncommitted events (%d serialized bytes): %s",
			len(f.pendingWrites), f.pendingWriteBytes, f.lastPersistenceError)
	}
	more := !final && progress > 0 && !failed && len(f.pendingWrites) != 0 && !f.stopped.Load()
	f.appendMu.Unlock()
	if startDrain {
		// Keep this joined retry worker out of subscriber callback shutdown
		// dependencies. An existing drainer retains its delivery context,
		// including the synchronous heartbeat lifecycle.
		go f.drainPendingEvents()
	}
	return more
}

func (f *AttentionFeed) recordCooldownResultLocked(key string, ts time.Time, appended bool) {
	if appended {
		f.recentDedup[key] = attentionDedupEntry{surfacedAt: ts}
		return
	}
	entry := f.recentDedup[key]
	if entry.suppressedCount == 0 {
		entry.suppressedSince = ts
	}
	entry.suppressedCount++
	entry.lastSuppressedAt = ts
	f.recentDedup[key] = entry
}

// observationWriteErrorLocked keeps unchanged refreshes subject to the same
// persistence and ordering gates as new observations. appendMu must be held.
func (f *AttentionFeed) observationWriteErrorLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.stopped.Load() {
		return ErrAttentionFeedStopped
	}
	if f.store != nil && f.ephemeralFromCursor.Load() != 0 {
		return ErrAttentionDurabilityLost
	}
	if f.store != nil && len(f.pendingWrites) != 0 {
		return ErrAttentionPersistencePending
	}
	return nil
}

// refreshObservation advances the collection fence only if this exact source
// revision already has a baseline. It neither loads nor replaces the payload.
// A miss requires a complete observation; a match must still advance the fence
// so a slower, older collection cannot subsequently publish a reverse delta.
func (f *AttentionFeed) refreshObservation(ctx context.Context, observation *state.AttentionObservation) (bool, error) {
	if ctx == nil || observation == nil || observation.Scope == "" || observation.Revision == "" || observation.ObservedAt.IsZero() {
		return false, fmt.Errorf("invalid attention observation")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.appendMu.Lock()
	defer f.appendMu.Unlock()
	if err := f.observationWriteErrorLocked(ctx); err != nil {
		return false, err
	}
	if f.store != nil {
		type observationRefresher interface {
			RefreshAttentionObservation(context.Context, *state.AttentionObservation) (bool, error)
		}
		store, ok := f.store.(observationRefresher)
		if !ok {
			return false, nil
		}
		matched, err := store.RefreshAttentionObservation(ctx, observation)
		if err != nil {
			f.recordPersistenceErrorLocked(err)
		} else {
			f.lastPersistenceError = ""
		}
		return matched, err
	}
	previous, exists := f.observations[observation.Scope]
	if !exists || previous.ProjectDir != observation.ProjectDir || previous.SourcePath != observation.SourcePath || previous.Revision != observation.Revision {
		return false, nil
	}
	if observation.ObservedAt.After(previous.ObservedAt) {
		previous.ObservedAt = observation.ObservedAt
		f.observations[observation.Scope] = previous
	}
	return true, nil
}

// PublishObservation publishes a source delta and its new baseline as one
// durable operation. Keeping the feed lock across the commit and notification
// prevents a concurrent local append from delivering a later cursor first.
func (f *AttentionFeed) PublishObservation(ctx context.Context, observation *state.AttentionObservation, diff func([]byte) ([]state.StoredAttentionEvent, error)) ([]AttentionEvent, error) {
	if ctx == nil || observation == nil || diff == nil || observation.Scope == "" || observation.Revision == "" || observation.ObservedAt.IsZero() || len(observation.Payload) == 0 || len(observation.Payload) > state.MaxAttentionObservationBytes {
		return nil, fmt.Errorf("invalid attention observation")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.appendMu.Lock()
	if err := f.observationWriteErrorLocked(ctx); err != nil {
		f.appendMu.Unlock()
		return nil, err
	}
	var stored []state.StoredAttentionEvent
	var err error
	if f.store != nil {
		type observationStore interface {
			PublishAttentionObservation(context.Context, *state.AttentionObservation, func([]byte) ([]state.StoredAttentionEvent, error)) ([]state.StoredAttentionEvent, error)
		}
		store, ok := f.store.(observationStore)
		if !ok {
			f.appendMu.Unlock()
			return nil, fmt.Errorf("durable attention observations unavailable")
		}
		stored, err = store.PublishAttentionObservation(ctx, observation, diff)
	} else {
		previous, exists := f.observations[observation.Scope]
		if exists && !observation.ObservedAt.After(previous.ObservedAt) {
			f.appendMu.Unlock()
			return nil, nil
		}
		sameSource := exists && previous.ProjectDir == observation.ProjectDir && previous.SourcePath == observation.SourcePath
		if !sameSource || previous.Revision != observation.Revision {
			var payload []byte
			if sameSource {
				payload = append([]byte(nil), previous.Payload...)
			}
			stored, err = diff(payload)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			snapshot := *observation
			snapshot.Payload = append([]byte(nil), observation.Payload...)
			f.observations[observation.Scope] = snapshot
			for i := range stored {
				stored[i].Cursor = f.cursor.Next()
			}
		}
	}
	if err != nil {
		if f.store != nil {
			f.recordPersistenceErrorLocked(err)
		}
		f.appendMu.Unlock()
		return nil, err
	}
	if f.store != nil {
		f.lastPersistenceError = ""
	}
	appended := make([]AttentionEvent, 0, len(stored))
	startDrain := false
	for _, row := range stored {
		event := attentionEventFromStored(row)
		if f.recordCommittedEventLocked(event) {
			startDrain = true
		}
		appended = append(appended, event)
	}
	f.appendMu.Unlock()
	if startDrain {
		f.drainPendingEvents()
	}
	return appended, nil
}

// AttentionScope includes a session and project-wide events for its verified
// project. An empty event session alone is never evidence of project membership.
type AttentionScope struct {
	Session    string
	ProjectDir string
}

// Scope resolves project membership from the same durable runtime store as the
// feed. Unknown sessions remain exact-session-only rather than seeing all mail.
func (f *AttentionFeed) Scope(session string) (AttentionScope, error) {
	if f == nil {
		return AttentionScope{Session: strings.TrimSpace(session)}, nil
	}
	return ResolveAttentionScope(f.store, session)
}

// ResolveAttentionScope also serves commands that open a store without a feed.
// A failed lookup is not evidence that a session has no project. Callers must
// leave their replay cursor unchanged until membership can be resolved, or
// project-wide mail and tracker events could be filtered out permanently.
func ResolveAttentionScope(attentionStore AttentionStore, session string) (AttentionScope, error) {
	scope := AttentionScope{Session: strings.TrimSpace(session)}
	if scope.Session == "" || attentionStore == nil {
		return scope, nil
	}
	type sessionStore interface {
		GetRuntimeSession(string) (*state.RuntimeSession, error)
	}
	if store, ok := attentionStore.(sessionStore); ok {
		row, err := store.GetRuntimeSession(scope.Session)
		if err != nil {
			return scope, fmt.Errorf("resolve attention session %q: %w", scope.Session, err)
		}
		if row != nil {
			scope.ProjectDir = canonicalAttentionProject(row.ProjectPath)
		}
	}
	return scope, nil
}

// Matches uses exact session identity for session events and canonical project
// identity for project events. Unattributed legacy global events stay global.
func (scope AttentionScope) Matches(event AttentionEvent) bool {
	if scope.Session == "" || event.Session == scope.Session {
		return true
	}
	return event.Session == "" && scope.ProjectDir != "" &&
		canonicalAttentionProject(attentionStringDetail(event.Details, "project_dir")) == scope.ProjectDir
}

func canonicalAttentionProject(projectDir string) string {
	return state.CanonicalAttentionProject(projectDir)
}

func normalizeAttentionEventProject(event AttentionEvent) AttentionEvent {
	project := attentionStringDetail(event.Details, "project_dir")
	if canonical := canonicalAttentionProject(project); canonical != "" && canonical != project {
		event.Details = cloneAnyMap(event.Details)
		event.Details["project_dir"] = canonical
	}
	return event
}

// PublishEphemeral notifies subscribers without persisting or journaling the
// event. This is used for live-only control signals such as watch heartbeats
// that should not appear in replay.
//
// Ephemeral events deliberately do NOT allocate a cursor. They used to call
// cursor.Next(), which shares the counter with durable appends: 20 heartbeats
// pushed the counter past the store's max rowid, Stats().NewestCursor
// advertised that inflated value, and the next 20 real events were assigned
// rowids at or below it — permanently unreachable via --since-cursor. The
// first durable append then reset the counter downward, emitting
// non-monotonic live cursors (bd-fresh-eyes-audit .10).
//
// Instead a heartbeat reports the CURRENT durable position. It carries no new
// position of its own (there is nothing to replay), and a consumer that
// blindly echoes the cursor back as --since-cursor lands exactly where it
// already was: no skipped events, no re-replay, and the sequence a subscriber
// observes stays monotonic.
func (f *AttentionFeed) PublishEphemeral(event AttentionEvent) AttentionEvent {
	event = normalizeAttentionEventProject(event)
	event.NextActions = sanitizeNextActions(event.NextActions)

	if event.Ts == "" {
		event.Ts = time.Now().UTC().Format(time.RFC3339Nano)
	}

	f.appendMu.Lock()
	if f.stopped.Load() {
		f.appendMu.Unlock()
		return AttentionEvent{}
	}
	event.Cursor = f.cursor.Current()
	startDrain := f.enqueuePendingEventLocked(event)
	f.appendMu.Unlock()

	if startDrain {
		f.drainPendingEvents()
	}

	return event
}

func (f *AttentionFeed) appendDeduplicated(event AttentionEvent, window time.Duration) (AttentionEvent, bool) {
	appended, fresh, _ := f.appendDeduplicatedWithError(event, window)
	return appended, fresh
}

// appendDeduplicatedWithError distinguishes a committed duplicate from a
// write still awaiting persistence. Queued events retain their original
// deduplication identity, so a caller can retry without duplicating delivery.
func (f *AttentionFeed) appendDeduplicatedWithError(event AttentionEvent, window time.Duration) (AttentionEvent, bool, error) {
	event = normalizeAttentionEventProject(event)
	key := strings.TrimSpace(event.DedupKey)
	if key == "" || window <= 0 {
		appended, err := f.appendEvent(event, false)
		if err == nil && appended.Cursor == 0 {
			err = ErrAttentionPersistencePending
		}
		return appended, appended.Cursor > 0, err
	}
	event.DedupKey = key
	event.Cursor = 0
	event.NextActions = sanitizeNextActions(event.NextActions)
	ts := parseAttentionEventTime(event.Ts)
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	event.Ts = ts.Format(time.RFC3339Nano)
	cutoff := ts.Add(-window)

	// One lock protects admission, cooldown state, retry commits and delivery
	// order. A worker must not invert a dedupMu -> appendMu lock order.
	f.appendMu.Lock()
	if f.stopped.Load() {
		f.rejectPersistenceWriteLocked(ErrAttentionFeedStopped)
		f.appendMu.Unlock()
		return AttentionEvent{}, false, ErrAttentionFeedStopped
	}
	if f.store != nil && f.ephemeralFromCursor.Load() != 0 {
		f.rejectPersistenceWriteLocked(ErrAttentionDurabilityLost)
		f.appendMu.Unlock()
		return AttentionEvent{}, false, ErrAttentionDurabilityLost
	}
	for existingKey, entry := range f.recentDedup {
		lastSeen := entry.surfacedAt
		if entry.lastSuppressedAt.After(lastSeen) {
			lastSeen = entry.lastSuppressedAt
		}
		if lastSeen.Before(cutoff) {
			delete(f.recentDedup, existingKey)
		}
	}
	if entry, ok := f.recentDedup[key]; ok && !entry.surfacedAt.Before(cutoff) {
		f.recordCooldownResultLocked(key, ts, false)
		f.appendMu.Unlock()
		return AttentionEvent{}, false, nil
	}
	// Repeated threshold samples during an outage need only one queued
	// representative per cooldown window. Admission is not a surfaced
	// baseline: only the eventual store result can establish one.
	for i := len(f.pendingWrites) - 1; i >= 0; i-- {
		pending := f.pendingWrites[i]
		if pending.window == window && pending.event.DedupKey == key && !pending.event.Ts.Before(cutoff) {
			f.appendMu.Unlock()
			return AttentionEvent{}, false, ErrAttentionPersistencePending
		}
	}
	if entry, ok := f.recentDedup[key]; ok && entry.suppressedCount > 0 {
		event = annotateAttentionDedupResurfacing(event, window, entry)
	}
	if f.store == nil {
		event.Cursor = f.cursor.Next()
		f.recordCooldownResultLocked(key, ts, true)
		startDrain := f.recordCommittedEventLocked(event)
		f.appendMu.Unlock()
		if startDrain {
			f.drainPendingEvents()
		}
		return event, true, nil
	}

	type deduplicatingStore interface {
		AppendAttentionEventDeduplicated(*state.StoredAttentionEvent, time.Duration) (int64, bool, error)
	}
	_, transactional := f.store.(deduplicatingStore)
	write := attentionPendingWrite{
		event:              attentionEventToStored(event, f.config.RetentionPeriod),
		window:             window,
		transactionalDedup: transactional,
	}
	if len(f.pendingWrites) != 0 {
		err := f.queuePersistenceWriteLocked(write)
		f.appendMu.Unlock()
		return AttentionEvent{}, false, errors.Join(ErrAttentionPersistencePending, err)
	}

	cursor, appended, err := f.persistWriteLocked(write)
	if err != nil {
		f.recordPersistenceErrorLocked(err)
		queueErr := f.queuePersistenceWriteLocked(write)
		f.appendMu.Unlock()
		return AttentionEvent{}, false, errors.Join(fmt.Errorf("persist deduplicated attention event: %w", err), queueErr)
	}
	f.lastPersistenceError = ""
	f.recordCooldownResultLocked(key, ts, appended)
	if !appended {
		f.appendMu.Unlock()
		return AttentionEvent{}, false, nil
	}
	event.Cursor = cursor
	startDrain := f.recordCommittedEventLocked(event)
	f.appendMu.Unlock()
	if startDrain {
		f.drainPendingEvents()
	}
	return event, true, nil
}

const (
	attentionDetailItemKey                 = "attention_item_key"
	attentionDetailState                   = "attention_state"
	attentionDetailStoredState             = "attention_stored_state"
	attentionDetailPreviousState           = "attention_previous_state"
	attentionDetailFingerprint             = "attention_fingerprint"
	attentionDetailStoredFingerprint       = "attention_stored_fingerprint"
	attentionDetailPreviousFingerprint     = "attention_previous_fingerprint"
	attentionDetailAcknowledgedAt          = "attention_acknowledged_at"
	attentionDetailAcknowledgedBy          = "attention_acknowledged_by"
	attentionDetailSnoozedUntil            = "attention_snoozed_until"
	attentionDetailDismissedAt             = "attention_dismissed_at"
	attentionDetailDismissedBy             = "attention_dismissed_by"
	attentionDetailPinned                  = "attention_pinned"
	attentionDetailMuted                   = "attention_muted"
	attentionDetailOverridePriority        = "attention_override_priority"
	attentionDetailOverrideReason          = "attention_override_reason"
	attentionDetailOverrideExpiresAt       = "attention_override_expires_at"
	attentionDetailResurfacingPolicy       = "attention_resurfacing_policy"
	attentionDetailHandledThroughCursor    = "attention_handled_through_cursor"
	attentionDetailHiddenReason            = "attention_hidden_reason"
	attentionDetailExplanationCode         = "attention_explanation_code"
	attentionDetailResurfaced              = "resurfaced"
	attentionDetailResurfaceReason         = "resurface_reason"
	attentionDetailCooldownWindowMS        = "cooldown_window_ms"
	attentionDetailCooldownSuppressedCount = "cooldown_suppressed_count"
	attentionDetailCooldownSuppressedSince = "cooldown_suppressed_since"
	attentionDetailCooldownLastSuppressed  = "cooldown_last_suppressed_at"

	attentionHiddenReasonAcknowledged = "acknowledged"
	attentionHiddenReasonSnoozed      = "snoozed"
	attentionHiddenReasonDismissed    = "dismissed"
	attentionHiddenReasonMuted        = "muted"

	attentionExplainNew        = "EXPLAIN_ATT_NEW"
	attentionExplainAck        = "EXPLAIN_ATT_ACK"
	attentionExplainSnoozed    = "EXPLAIN_ATT_SNOOZED"
	attentionExplainDismissed  = "EXPLAIN_ATT_DISMISSED"
	attentionExplainPinned     = "EXPLAIN_ATT_PINNED"
	attentionExplainMuted      = "EXPLAIN_ATT_MUTED"
	attentionExplainEscalated  = "EXPLAIN_ATT_ESCALATED"
	attentionExplainResurfaced = "EXPLAIN_ATT_RESURFACED"

	attentionResurfaceReasonCooldownExpired   = "cooldown_expired"
	attentionResurfaceReasonFingerprintChange = "fingerprint_changed"
	attentionResurfaceReasonSnoozeExpired     = "snooze_expired"
	attentionResurfaceReasonSeverityEscalated = "severity_escalation"
)

func annotateAttentionDedupResurfacing(event AttentionEvent, window time.Duration, entry attentionDedupEntry) AttentionEvent {
	if entry.suppressedCount <= 0 {
		return event
	}
	if event.Details == nil {
		event.Details = map[string]any{}
	}
	event.Details[attentionDetailResurfaced] = true
	event.Details[attentionDetailResurfaceReason] = attentionResurfaceReasonCooldownExpired
	event.Details[attentionDetailCooldownWindowMS] = window.Milliseconds()
	event.Details[attentionDetailCooldownSuppressedCount] = entry.suppressedCount
	if !entry.suppressedSince.IsZero() {
		event.Details[attentionDetailCooldownSuppressedSince] = entry.suppressedSince.UTC().Format(time.RFC3339Nano)
	}
	if !entry.lastSuppressedAt.IsZero() {
		event.Details[attentionDetailCooldownLastSuppressed] = entry.lastSuppressedAt.UTC().Format(time.RFC3339Nano)
	}
	return event
}

func attentionItemKeyForReplayEvent(event AttentionEvent) string {
	return (state.StoredAttentionEvent{DedupKey: event.DedupKey, Cursor: event.Cursor}).ItemKey()
}

func attentionEventFingerprint(event AttentionEvent) string {
	payload := map[string]any{
		"session":       strings.TrimSpace(event.Session),
		"pane":          attentionEventPaneRef(event),
		"category":      string(event.Category),
		"type":          string(event.Type),
		"source":        strings.TrimSpace(event.Source),
		"actionability": string(event.Actionability),
		"severity":      string(event.Severity),
		"reason_code":   strings.TrimSpace(event.ReasonCode),
		"summary":       strings.TrimSpace(event.Summary),
	}
	if details := attentionMaterialDetails(event.Details); len(details) > 0 {
		if strings.TrimSpace(event.ReasonCode) == string(adapters.ReasonWorkReadyTopRecommendation) {
			// bv's triage score has time-based terms and drifts on every
			// collection. Which bead is on top, and why, is the material
			// state; a drifting score re-emitted the same top bead on every
			// CLI refresh and woke --robot-attention at once (#395).
			delete(details, "score")
		}
		if len(details) > 0 {
			payload["details"] = details
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("fp-%x", sum[:8])
}

// AttentionEventFingerprintFromStored computes the canonical material
// fingerprint for a stored attention event using the same rules as robot
// operator-state annotation so REST and robot surfaces never disagree.
func AttentionEventFingerprintFromStored(event state.StoredAttentionEvent) string {
	return attentionEventFingerprint(attentionEventFromStored(event))
}

// AnnotateStoredAttentionEvent applies operator state, including material changes,
// snooze expiry and priority overrides, to a persisted occurrence.
func AnnotateStoredAttentionEvent(event state.StoredAttentionEvent, itemState *state.AttentionItemState) AttentionEvent {
	return annotateAttentionOperatorState(attentionEventFromStored(event), event.ItemKey(), itemState)
}

func attentionMaterialDetails(details map[string]any) map[string]any {
	cloned := cloneAnyMap(details)
	if len(cloned) == 0 {
		return nil
	}
	for key := range cloned {
		switch {
		case strings.HasPrefix(key, "attention_"):
			delete(cloned, key)
		case strings.HasPrefix(key, "digest_"):
			delete(cloned, key)
		case key == attentionDetailResurfaced,
			key == attentionDetailResurfaceReason,
			key == attentionDetailCooldownWindowMS,
			key == attentionDetailCooldownSuppressedCount,
			key == attentionDetailCooldownSuppressedSince,
			key == attentionDetailCooldownLastSuppressed:
			delete(cloned, key)
		}
	}
	if len(cloned) == 0 {
		return nil
	}
	return cloned
}

func attentionPriorityOverrideActive(itemState *state.AttentionItemState, now time.Time) bool {
	if itemState == nil || strings.TrimSpace(itemState.OverridePriority) == "" {
		return false
	}
	if itemState.OverrideExpiresAt != nil && now.After(itemState.OverrideExpiresAt.UTC()) {
		return false
	}
	return true
}

func applyAttentionPriorityOverride(event AttentionEvent, override string) AttentionEvent {
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "critical":
		event.Severity = SeverityCritical
		event.Actionability = ActionabilityActionRequired
	case "error", "high", "urgent":
		if attentionSeverityRank(event.Severity) < attentionSeverityRank(SeverityError) {
			event.Severity = SeverityError
		}
		event.Actionability = ActionabilityActionRequired
	case "warning", "medium", "interesting":
		if attentionSeverityRank(event.Severity) < attentionSeverityRank(SeverityWarning) {
			event.Severity = SeverityWarning
		}
		if attentionActionabilityRank(event.Actionability) < attentionActionabilityRank(ActionabilityInteresting) {
			event.Actionability = ActionabilityInteresting
		}
	default:
		if attentionSeverityRank(event.Severity) < attentionSeverityRank(SeverityInfo) {
			event.Severity = SeverityInfo
		}
		if attentionActionabilityRank(event.Actionability) < attentionActionabilityRank(ActionabilityInteresting) {
			event.Actionability = ActionabilityInteresting
		}
	}
	return event
}

func annotateAttentionOperatorState(event AttentionEvent, itemKey string, itemState *state.AttentionItemState) AttentionEvent {
	if event.Details == nil {
		event.Details = map[string]any{}
	}
	event.Details[attentionDetailItemKey] = itemKey
	if fingerprint := attentionEventFingerprint(event); fingerprint != "" {
		event.Details[attentionDetailFingerprint] = fingerprint
	}
	if itemState == nil {
		event.Details[attentionDetailState] = string(state.AttentionStateNew)
		event.Details[attentionDetailExplanationCode] = attentionExplainNew
		return event
	}

	now := time.Now().UTC()
	storedState := strings.TrimSpace(string(itemState.State))
	if storedState == "" {
		storedState = string(state.AttentionStateNew)
	}
	event.Details[attentionDetailStoredState] = storedState
	if itemState.Fingerprint != "" {
		event.Details[attentionDetailStoredFingerprint] = itemState.Fingerprint
	}
	if itemState.AcknowledgedAt != nil {
		event.Details[attentionDetailAcknowledgedAt] = itemState.AcknowledgedAt.UTC().Format(time.RFC3339Nano)
	}
	if itemState.AcknowledgedBy != "" {
		event.Details[attentionDetailAcknowledgedBy] = itemState.AcknowledgedBy
	}
	if itemState.SnoozedUntil != nil {
		event.Details[attentionDetailSnoozedUntil] = itemState.SnoozedUntil.UTC().Format(time.RFC3339Nano)
	}
	if itemState.DismissedAt != nil {
		event.Details[attentionDetailDismissedAt] = itemState.DismissedAt.UTC().Format(time.RFC3339Nano)
	}
	if itemState.DismissedBy != "" {
		event.Details[attentionDetailDismissedBy] = itemState.DismissedBy
	}
	if itemState.Pinned {
		event.Details[attentionDetailPinned] = true
	}
	if itemState.Muted {
		event.Details[attentionDetailMuted] = true
	}
	overrideActive := attentionPriorityOverrideActive(itemState, now)
	if overrideActive {
		event.Details[attentionDetailOverridePriority] = itemState.OverridePriority
		event = applyAttentionPriorityOverride(event, itemState.OverridePriority)
		if event.Details[attentionDetailExplanationCode] == nil {
			event.Details[attentionDetailExplanationCode] = attentionExplainEscalated
		}
	}
	if itemState.OverrideReason != "" {
		event.Details[attentionDetailOverrideReason] = itemState.OverrideReason
	}
	if itemState.OverrideExpiresAt != nil {
		event.Details[attentionDetailOverrideExpiresAt] = itemState.OverrideExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if itemState.ResurfacingPolicy != "" {
		event.Details[attentionDetailResurfacingPolicy] = itemState.ResurfacingPolicy
	}
	if itemState.HandledThroughCursor > 0 {
		event.Details[attentionDetailHandledThroughCursor] = itemState.HandledThroughCursor
	}
	if itemState.Pinned && attentionActionabilityRank(event.Actionability) < attentionActionabilityRank(ActionabilityInteresting) {
		event.Actionability = ActionabilityInteresting
	}

	effectiveState := storedState
	// A changed older row is history. Only an occurrence after the operator's
	// decision can reopen an item. A zero cursor preserves legacy state.
	laterOccurrence := itemState.HandledThroughCursor == 0 || event.Cursor > itemState.HandledThroughCursor
	fingerprintChanged := laterOccurrence && itemState.Fingerprint != "" &&
		attentionStringDetail(event.Details, attentionDetailFingerprint) != "" &&
		itemState.Fingerprint != attentionStringDetail(event.Details, attentionDetailFingerprint) &&
		!strings.EqualFold(itemState.ResurfacingPolicy, "never")

	switch {
	case fingerprintChanged && storedState != string(state.AttentionStateNew):
		effectiveState = string(state.AttentionStateNew)
		event.Details[attentionDetailPreviousState] = storedState
		event.Details[attentionDetailPreviousFingerprint] = itemState.Fingerprint
		event.Details[attentionDetailResurfaced] = true
		event.Details[attentionDetailResurfaceReason] = attentionResurfaceReasonFingerprintChange
		event.Details[attentionDetailExplanationCode] = attentionExplainResurfaced
	case event.Cursor >= itemState.HandledThroughCursor && storedState == string(state.AttentionStateSnoozed) && itemState.SnoozedUntil != nil && !now.Before(itemState.SnoozedUntil.UTC()):
		effectiveState = string(state.AttentionStateNew)
		event.Details[attentionDetailPreviousState] = storedState
		event.Details[attentionDetailResurfaced] = true
		event.Details[attentionDetailResurfaceReason] = attentionResurfaceReasonSnoozeExpired
		event.Details[attentionDetailExplanationCode] = attentionExplainResurfaced
	case laterOccurrence && storedState == string(state.AttentionStateSnoozed) && event.Severity == SeverityCritical:
		effectiveState = string(state.AttentionStateNew)
		event.Details[attentionDetailPreviousState] = storedState
		event.Details[attentionDetailResurfaced] = true
		event.Details[attentionDetailResurfaceReason] = attentionResurfaceReasonSeverityEscalated
		event.Details[attentionDetailExplanationCode] = attentionExplainResurfaced
	}

	event.Details[attentionDetailState] = effectiveState

	if !itemState.Pinned && !overrideActive {
		hiddenReason := ""
		explanationCode := ""
		switch {
		case itemState.Muted:
			hiddenReason = attentionHiddenReasonMuted
			explanationCode = attentionExplainMuted
		case effectiveState == string(state.AttentionStateAcknowledged):
			hiddenReason = attentionHiddenReasonAcknowledged
			explanationCode = attentionExplainAck
		case effectiveState == string(state.AttentionStateSnoozed):
			hiddenReason = attentionHiddenReasonSnoozed
			explanationCode = attentionExplainSnoozed
		case effectiveState == string(state.AttentionStateDismissed):
			hiddenReason = attentionHiddenReasonDismissed
			explanationCode = attentionExplainDismissed
		}
		if hiddenReason != "" {
			event.Details[attentionDetailHiddenReason] = hiddenReason
			event.Details[attentionDetailExplanationCode] = explanationCode
		}
	} else if itemState.Pinned {
		event.Details[attentionDetailExplanationCode] = attentionExplainPinned
	}

	return event
}

func (f *AttentionFeed) drainPendingEvents() {
	for {
		f.appendMu.Lock()
		if len(f.pendingEvents) == 0 {
			f.drainingEvents = false
			f.appendMu.Unlock()
			return
		}
		event := f.pendingEvents[0]
		f.pendingEvents[0] = AttentionEvent{}
		f.pendingEvents = f.pendingEvents[1:]
		f.appendMu.Unlock()

		// Notify subscribers outside appendMu so handlers can emit follow-on
		// attention events. Those appends requeue behind the current event and
		// are drained in cursor order after the current delivery completes.
		f.notifySubscribers(event)
	}
}

// Replay returns events since the given cursor.
// Use cursor=0 to get all available events.
// Use cursor=-1 to get no events and just the current cursor.
// Store-backed replay uses the same authoritative source and failure semantics
// as streaming. A partial resident journal cannot establish a safe continuation.
func (f *AttentionFeed) Replay(sinceCursor int64, limit int) ([]AttentionEvent, int64, error) {
	events, newestCursor, err := f.ReplayForStream(sinceCursor, limit)
	if err == nil && f.store != nil && sinceCursor != -1 {
		// Ordinary queries retain opportunistic cleanup after the page and its
		// boundary have been read. Stream polling itself remains read-only.
		_, _ = f.store.GCExpiredEvents()
	}
	return events, newestCursor, err
}

// ReplayForStream reads the authoritative replay source for a resumable stream.
// Store-backed feeds never substitute their partial local journal for a failed
// durable read or mix journal-only cursors with externally allocated cursors.
// The returned head is durable metadata, not permission to skip a limited page:
// callers must advance through the events they actually consume.
func (f *AttentionFeed) ReplayForStream(sinceCursor int64, limit int) ([]AttentionEvent, int64, error) {
	if f.store == nil {
		return f.journal.Replay(sinceCursor, limit)
	}

	// Reject an already-diverged legacy feed before and after reading the
	// durable snapshot without serializing readers behind writer appendMu.
	// Queued writes do not allocate cursors or enter replay, and store reads
	// run concurrently against SQLite WAL snapshots.
	if f.ephemeralFromCursor.Load() != 0 {
		return nil, 0, ErrAttentionDurabilityLost
	}
	events, newestCursor, err := f.replayFromStore(sinceCursor, limit)
	if err != nil {
		return nil, 0, err
	}
	if f.ephemeralFromCursor.Load() != 0 {
		return nil, 0, ErrAttentionDurabilityLost
	}
	return events, newestCursor, nil
}

// replayRecentMatching reads until it finds limit matches after applying
// operator state, or exhausts the retained feed. The first page's head is
// the continuation for live polling even when backfill takes several reads.
func (f *AttentionFeed) replayRecentMatching(limit int, opts EventsOptions) ([]AttentionEvent, int64, error) {
	if limit <= 0 {
		limit = 100
	}
	scope, err := f.Scope(opts.Session)
	if err != nil {
		return nil, 0, err
	}
	matches := robotEventMatcher(opts, scope)
	if f.store == nil {
		events, head := f.journal.replayRecentMatching(0, limit, matches)
		return events, head, nil
	}
	if f.ephemeralFromCursor.Load() != 0 {
		return nil, 0, ErrAttentionDurabilityLost
	}
	window, err := f.store.GetAttentionReplayWindow()
	if err != nil {
		return nil, 0, fmt.Errorf("read recent attention replay window from store: %w", err)
	}
	type recentPageStore interface {
		GetRecentAttentionEvents(limit int, sessionName, projectDir string) ([]state.StoredAttentionEvent, error)
		GetRecentAttentionEventsBefore(beforeCursor int64, limit int, sessionName, projectDir string) ([]state.StoredAttentionEvent, error)
	}
	const pageSize = 256
	head := window.NewestCursor
	events := make([]AttentionEvent, 0, min(limit, pageSize))
	if store, ok := f.store.(recentPageStore); ok {
		pageLimit := min(limit, pageSize)
		rows, err := store.GetRecentAttentionEvents(pageLimit, scope.Session, scope.ProjectDir)
		if err != nil {
			return nil, 0, fmt.Errorf("replay recent attention events from store: %w", err)
		}
		if len(rows) > 0 {
			head = max(head, rows[0].Cursor)
		}
		for len(rows) > 0 {
			page, err := f.hydrateStoredAttentionEvents(rows)
			if err != nil {
				return nil, 0, err
			}
			for _, event := range page {
				if matches(event) {
					events = append(events, event)
					if len(events) == limit {
						break
					}
				}
			}
			if len(events) == limit || len(rows) < pageLimit {
				break
			}
			pageLimit = pageSize
			rows, err = store.GetRecentAttentionEventsBefore(rows[len(rows)-1].Cursor, pageLimit, scope.Session, scope.ProjectDir)
			if err != nil {
				return nil, 0, fmt.Errorf("replay recent attention events from store: %w", err)
			}
		}
		slices.Reverse(events)
	} else {
		// Forward-only stores can compute an exact tail with bounded pages.
		// Stop at the captured head, even while other writers append.
		for since := int64(0); since < head; {
			rows, err := f.store.GetAttentionEventsSince(since, pageSize)
			if err != nil {
				return nil, 0, fmt.Errorf("replay recent attention events from store: %w", err)
			}
			if len(rows) == 0 {
				break
			}
			page, err := f.hydrateStoredAttentionEvents(rows)
			if err != nil {
				return nil, 0, err
			}
			for _, event := range page {
				if event.Cursor <= head && matches(event) {
					events = append(events, event)
				}
			}
			if len(events) > limit {
				events = events[len(events)-limit:]
			}
			since = rows[len(rows)-1].Cursor
		}
	}
	_, _ = f.store.GCExpiredEvents()
	return events, head, nil
}

// ReplayForIncident returns replayable attention events around an incident's timeline.
func (f *AttentionFeed) ReplayForIncident(incidentID string, windowBefore, windowAfter time.Duration) ([]AttentionEvent, int64, error) {
	if f.store == nil {
		return nil, 0, fmt.Errorf("attention replay store unavailable")
	}

	incident, err := f.store.GetIncident(incidentID)
	if err != nil {
		return nil, 0, fmt.Errorf("load incident: %w", err)
	}
	if incident == nil {
		return nil, 0, fmt.Errorf("incident %q not found", incidentID)
	}

	if windowBefore < 0 {
		windowBefore = 0
	}
	if windowAfter < 0 {
		windowAfter = 0
	}

	// incidentEventPadding provides extra events beyond the incident count to capture
	// surrounding context (~30s at typical event rates).
	// minIncidentQueryLimit ensures enough events for meaningful analysis even for
	// small incidents.
	// maxIncidentQueryLimit caps memory usage for very large incidents.
	const (
		incidentEventPadding  = 64
		minIncidentQueryLimit = 128
		maxIncidentQueryLimit = 2048
	)
	limit := minInt(maxInt(incident.EventCount+incidentEventPadding, minIncidentQueryLimit), maxIncidentQueryLimit)
	linkedEvents, err := f.store.GetEventsForIncident(incidentID, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("load linked incident events: %w", err)
	}

	replayEnd := incident.LastEventAt.UTC()
	if len(linkedEvents) > 0 {
		lastLinked := linkedEvents[len(linkedEvents)-1].Ts.UTC()
		if !lastLinked.IsZero() && (replayEnd.IsZero() || lastLinked.Before(replayEnd)) {
			replayEnd = lastLinked
		}
	}
	start := incident.StartedAt.UTC().Add(-windowBefore)
	end := replayEnd.Add(windowAfter)
	if end.Before(start) {
		end = start
	}

	rangeEvents, err := f.store.GetAttentionEventsInTimeRange(start, end, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("load incident replay window: %w", err)
	}
	rangeEvents = filterStoredAttentionEventsByTimeRange(rangeEvents, start, end)

	merged := mergeStoredAttentionEvents(rangeEvents, linkedEvents)
	events, err := f.hydrateStoredAttentionEvents(merged)
	if err != nil {
		return nil, 0, err
	}
	return events, maxStoredAttentionCursor(merged, f.cursor.Current()), nil
}

// ReconstructAsOf returns the most recent bounded replayable attention context at or before a timestamp.
func (f *AttentionFeed) ReconstructAsOf(opts EventsOptions) ([]AttentionEvent, *ReconstructionMeta, error) {
	if f.store == nil {
		return nil, nil, fmt.Errorf("attention replay store unavailable")
	}

	requestedAt := opts.AsOf.UTC()
	if requestedAt.IsZero() {
		requestedAt = time.Now().UTC()
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}

	startedAt := time.Now().UTC()
	lookback := f.config.RetentionPeriod
	if lookback <= 0 {
		lookback = time.Hour
	}
	scope, err := f.Scope(opts.Session)
	if err != nil {
		return nil, nil, err
	}
	matches := robotEventMatcher(opts, scope)
	head, err := f.store.GetLatestEventCursor()
	if err != nil {
		return nil, nil, fmt.Errorf("read attention as-of boundary: %w", err)
	}

	// Page backward through observation time. Later inserts may describe older
	// observations, so cursor order alone cannot identify the latest matches.
	// Read one extra matching event to establish whether the result is partial.
	const pageSize = 256
	start := requestedAt.Add(-lookback)
	events := make([]AttentionEvent, 0, min(limit, pageSize))
	var before *state.StoredAttentionEvent
	partial := false
	for head > 0 {
		rows, err := f.store.GetAttentionEventsAsOfPage(start, requestedAt, pageSize, head, before)
		if err != nil {
			return nil, nil, fmt.Errorf("reconstruct attention as-of: %w", err)
		}
		page, err := f.hydrateStoredAttentionEvents(rows)
		if err != nil {
			return nil, nil, err
		}
		for _, event := range page {
			if !matches(event) {
				continue
			}
			if len(events) == limit {
				partial = true
				break
			}
			events = append(events, event)
		}
		if partial || len(rows) < pageSize {
			break
		}
		before = &rows[len(rows)-1]
	}
	slices.Reverse(events)

	confidence := ReconstructionConfidenceHigh
	warnings := []string{"RECONSTRUCTED"}
	if partial {
		confidence = ReconstructionConfidenceMedium
		warnings = append(warnings, "PARTIAL_DATA")
	}
	if len(events) == 0 {
		confidence = ReconstructionConfidenceUnavailable
		warnings = append(warnings, "PARTIAL_DATA")
	}

	completedAt := time.Now().UTC()
	meta := &ReconstructionMeta{
		RequestedAt:    requestedAt.Format(time.RFC3339Nano),
		Method:         "event_replay",
		Source:         "attention_store",
		EventsReplayed: len(events),
		GapsDetected:   0,
		Interpolations: 0,
		StartedAt:      startedAt.Format(time.RFC3339Nano),
		CompletedAt:    completedAt.Format(time.RFC3339Nano),
		DurationMs:     completedAt.Sub(startedAt).Milliseconds(),
		Confidence:     confidence,
		Warnings:       warnings,
		Partial:        partial,
	}
	if len(events) > 0 {
		meta.ActualStart = events[0].Ts
		meta.ActualEnd = events[len(events)-1].Ts
	}

	return events, meta, nil
}

// CurrentCursor returns the cached observed cursor watermark. It may lag an
// external writer or include rows absent from the resident journal. Use Replay
// or ReplayForStream to establish a resumable durable boundary and handle errors.
func (f *AttentionFeed) CurrentCursor() int64 {
	return f.cursor.Current()
}

// Stats returns journal statistics for observability.
// When a store is configured, returns stats based on durable storage.
func (f *AttentionFeed) Stats() JournalStats {
	stats := f.journal.Stats()
	if f.store != nil {
		if durable, err := f.storeBackedStats(); err == nil {
			stats = durable
		}
	}
	f.appendMu.Lock()
	stats.PendingWrites = len(f.pendingWrites)
	stats.PendingWriteBytes = f.pendingWriteBytes
	stats.RejectedWrites = f.rejectedWrites
	stats.LastPersistenceError = f.lastPersistenceError
	stats.PersistenceDegraded = len(f.pendingWrites) != 0 || f.rejectedWrites != 0 ||
		f.lastPersistenceError != "" || f.ephemeralFromCursor.Load() != 0
	f.appendMu.Unlock()
	return stats
}

// =============================================================================
// Digest Engine
// =============================================================================

// AttentionDigestOptions controls how the digest engine filters and coalesces
// events before they are surfaced to operator-facing commands.
type AttentionDigestOptions struct {
	Session             string
	ProjectDir          string
	MailTo              string
	Categories          []EventCategory
	Types               []EventType
	ExcludeTypes        []EventType
	MinSeverity         Severity
	MinActionability    Actionability
	ActionRequiredLimit int
	InterestingLimit    int
	BackgroundLimit     int
	// BackgroundLimitSet distinguishes an explicit zero from an omitted limit.
	BackgroundLimitSet bool
	IncludeTrace       bool
}

// AttentionDigest is the token-efficient delta view built from the raw feed.
// It preserves cursor boundaries, counts, and representative event details so
// higher-level robot commands can summarize "what changed?" without forcing a
// full snapshot or full event replay each time.
type AttentionDigest struct {
	CursorStart     int64                      `json:"cursor_start"`
	CursorEnd       int64                      `json:"cursor_end"`
	PeriodStart     string                     `json:"period_start,omitempty"`
	PeriodEnd       string                     `json:"period_end,omitempty"`
	EventCount      int                        `json:"event_count"`
	ByCategory      map[EventCategory]int      `json:"by_category"`
	ByActionability map[Actionability]int      `json:"by_actionability"`
	Buckets         AttentionDigestBuckets     `json:"buckets"`
	Suppressed      AttentionDigestSuppression `json:"suppressed"`
	Summary         string                     `json:"summary"`
	Trace           []AttentionDigestDecision  `json:"trace,omitempty"`

	// PrioritizedQueue is a flattened, pre-ordered list of digest items for
	// operator loops that want a single iteration target. Items appear in
	// actionability order (action_required first, then interesting, then
	// background) and are capped at 10 total.
	PrioritizedQueue []AttentionDigestItem `json:"prioritized_queue,omitempty"`
}

// AttentionDigestBuckets groups representative digest items by urgency so
// operators can see the most important changes first.
type AttentionDigestBuckets struct {
	ActionRequired []AttentionDigestItem `json:"action_required,omitempty"`
	Interesting    []AttentionDigestItem `json:"interesting,omitempty"`
	Background     []AttentionDigestItem `json:"background,omitempty"`
}

// AttentionDigestItem represents one surfaced digest entry. It preserves the
// representative event plus the cursor span and source-event count that produced
// the item so follow-up inspection can stay targeted.
type AttentionDigestItem struct {
	Event             AttentionEvent `json:"event"`
	CursorStart       int64          `json:"cursor_start"`
	CursorEnd         int64          `json:"cursor_end"`
	SourceEventCount  int            `json:"source_event_count"`
	SuppressedCount   int            `json:"suppressed_count,omitempty"`
	SuppressionReason string         `json:"suppression_reason,omitempty"`
}

// AttentionDigestSuppression summarizes how much raw feed noise was suppressed
// and why.
type AttentionDigestSuppression struct {
	Total    int            `json:"total"`
	ByReason map[string]int `json:"by_reason,omitempty"`
}

// AttentionDigestDecision captures the deterministic surface/coalesce/suppress
// decision made for a source event. Tests use this to print high-signal traces
// when digest expectations fail.
type AttentionDigestDecision struct {
	Cursor               int64         `json:"cursor"`
	Summary              string        `json:"summary"`
	Bucket               Actionability `json:"bucket,omitempty"`
	Decision             string        `json:"decision"`
	Reason               string        `json:"reason,omitempty"`
	RepresentativeCursor int64         `json:"representative_cursor,omitempty"`
}

const (
	attentionDigestSuppressionHeartbeat       = "heartbeat_noise"
	attentionDigestSuppressionPaneOutputBurst = "pane_output_burst"
	attentionDigestSuppressionLifecycleNoise  = "lifecycle_noise"
	attentionDigestSuppressionDuplicateAlert  = "duplicate_alert"
	attentionDigestSuppressionBucketLimit     = "bucket_limit"
)

type attentionDigestCandidate struct {
	item    AttentionDigestItem
	members []AttentionEvent
}

// DefaultAttentionDigestOptions returns conservative defaults that keep the
// surfaced digest compact while preserving the most important signals.
func DefaultAttentionDigestOptions() AttentionDigestOptions {
	return AttentionDigestOptions{
		MinSeverity:         SeverityInfo,
		MinActionability:    ActionabilityBackground,
		ActionRequiredLimit: 5,
		InterestingLimit:    4,
		BackgroundLimit:     3,
		BackgroundLimitSet:  true,
	}
}

// Digest builds a token-efficient digest from all replayable events newer than
// sinceCursor. It reuses replay cursor semantics so callers can chain digest
// calls without inventing a second cursor model.
func (f *AttentionFeed) Digest(sinceCursor int64, opts AttentionDigestOptions) (*AttentionDigest, error) {
	scope, err := f.Scope(opts.Session)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.MailTo) != "" {
		project := canonicalAttentionProject(opts.ProjectDir)
		if project == "" && scope.ProjectDir == "" {
			return nil, errors.New("recipient mail digest requires a verified project directory")
		}
		if project != "" && scope.ProjectDir != "" && project != scope.ProjectDir {
			return nil, errors.New("recipient mail project changed before digest")
		}
	}
	if scope.ProjectDir != "" {
		opts.ProjectDir = scope.ProjectDir
	} else {
		opts.ProjectDir = canonicalAttentionProject(opts.ProjectDir)
	}
	limit := f.Stats().Count
	if limit < 1 {
		limit = 1
	}

	events, newest, err := f.Replay(sinceCursor, limit)
	if err != nil {
		return nil, err
	}

	cursorEnd := newest
	if len(events) == limit {
		cursorEnd = events[len(events)-1].Cursor
	}

	return BuildAttentionDigest(events, sinceCursor, cursorEnd, opts), nil
}

// BuildAttentionDigest reduces a set of replayed events into a compact summary
// that preserves cursor boundaries and representative event details.
func BuildAttentionDigest(events []AttentionEvent, sinceCursor, cursorEnd int64, opts AttentionDigestOptions) *AttentionDigest {
	options := normalizeAttentionDigestOptions(opts)

	filtered := make([]AttentionEvent, 0, len(events))
	for _, event := range events {
		if matchesAttentionDigestFilters(event, options) {
			filtered = append(filtered, cloneAttentionEvent(event))
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].Cursor != filtered[j].Cursor {
			return filtered[i].Cursor < filtered[j].Cursor
		}
		return filtered[i].Ts < filtered[j].Ts
	})

	digest := &AttentionDigest{
		CursorStart:     cursorEnd,
		CursorEnd:       cursorEnd,
		EventCount:      len(filtered),
		ByCategory:      map[EventCategory]int{},
		ByActionability: map[Actionability]int{},
		Buckets: AttentionDigestBuckets{
			ActionRequired: []AttentionDigestItem{},
			Interesting:    []AttentionDigestItem{},
			Background:     []AttentionDigestItem{},
		},
		Suppressed: AttentionDigestSuppression{
			ByReason: map[string]int{},
		},
	}
	if digest.CursorStart < 0 {
		digest.CursorStart = 0
	}
	if len(filtered) > 0 {
		digest.CursorStart = filtered[0].Cursor
		digest.PeriodStart = filtered[0].Ts
		digest.PeriodEnd = filtered[len(filtered)-1].Ts
	} else if sinceCursor >= 0 {
		digest.CursorStart = sinceCursor
	}

	candidates := buildAttentionDigestCandidates(filtered, options, digest)
	actionRequired, interesting, background := partitionAttentionDigestCandidates(candidates)

	digest.Buckets.ActionRequired = surfaceAttentionDigestBucket(actionRequired, ActionabilityActionRequired, options.ActionRequiredLimit, options, digest)
	digest.Buckets.Interesting = surfaceAttentionDigestBucket(interesting, ActionabilityInteresting, options.InterestingLimit, options, digest)
	digest.Buckets.Background = surfaceAttentionDigestBucket(background, ActionabilityBackground, options.BackgroundLimit, options, digest)

	// Build flattened prioritized queue for operator loops (capped at 10)
	digest.PrioritizedQueue = buildAttentionDigestPrioritizedQueue(digest.Buckets, 10)

	digest.Summary = buildAttentionDigestSummary(digest)

	if len(digest.Suppressed.ByReason) == 0 {
		digest.Suppressed.ByReason = nil
	}
	if !options.IncludeTrace {
		digest.Trace = nil
	}

	return digest
}

func normalizeAttentionDigestOptions(opts AttentionDigestOptions) AttentionDigestOptions {
	if opts.MinSeverity == "" {
		opts.MinSeverity = SeverityInfo
	}
	if opts.MinActionability == "" {
		opts.MinActionability = ActionabilityBackground
	}
	if opts.ActionRequiredLimit <= 0 {
		opts.ActionRequiredLimit = 5
	}
	if opts.InterestingLimit <= 0 {
		opts.InterestingLimit = 4
	}
	if opts.BackgroundLimit < 0 || (!opts.BackgroundLimitSet && opts.BackgroundLimit == 0) {
		opts.BackgroundLimit = 3
	}
	return opts
}

func matchesAttentionDigestFilters(event AttentionEvent, opts AttentionDigestOptions) bool {
	if !(AttentionScope{Session: opts.Session, ProjectDir: opts.ProjectDir}).Matches(event) {
		return false
	}
	if !attentionEventMatchesMailRecipient(event, opts.MailTo, opts.ProjectDir) {
		return false
	}
	if len(opts.Categories) > 0 {
		matched := false
		for _, category := range opts.Categories {
			if event.Category == category {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(opts.Types) > 0 {
		matched := false
		for _, eventType := range opts.Types {
			if event.Type == eventType {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(opts.ExcludeTypes) > 0 {
		for _, eventType := range opts.ExcludeTypes {
			if event.Type == eventType {
				return false
			}
		}
	}
	if !attentionEventHasVisibilityOverride(event) {
		if attentionSeverityRank(event.Severity) < attentionSeverityRank(opts.MinSeverity) {
			return false
		}
		if attentionActionabilityRank(event.Actionability) < attentionActionabilityRank(opts.MinActionability) {
			return false
		}
	}
	return true
}

func buildAttentionDigestCandidates(events []AttentionEvent, opts AttentionDigestOptions, digest *AttentionDigest) []*attentionDigestCandidate {
	candidates := make([]*attentionDigestCandidate, 0, len(events))
	grouped := make(map[string]int)

	for _, event := range events {
		digest.ByCategory[event.Category]++
		digest.ByActionability[event.Actionability]++

		if reason, drop := attentionDigestDropReason(event); drop {
			recordAttentionDigestSuppression(digest, reason)
			recordAttentionDigestDecision(digest, opts, event, event.Actionability, "suppressed", reason, 0)
			continue
		}

		if key, reason := attentionDigestGroupKey(event); key != "" {
			if idx, ok := grouped[key]; ok {
				coalesceAttentionDigestCandidate(candidates[idx], event, reason, digest)
				continue
			}
			grouped[key] = len(candidates)
			candidates = append(candidates, newAttentionDigestCandidate(event, opts))
			continue
		}

		candidates = append(candidates, newAttentionDigestCandidate(event, opts))
	}

	return candidates
}

func partitionAttentionDigestCandidates(candidates []*attentionDigestCandidate) (actionRequired, interesting, background []*attentionDigestCandidate) {
	for _, candidate := range candidates {
		switch candidate.item.Event.Actionability {
		case ActionabilityActionRequired:
			actionRequired = append(actionRequired, candidate)
		case ActionabilityInteresting:
			interesting = append(interesting, candidate)
		default:
			background = append(background, candidate)
		}
	}
	return actionRequired, interesting, background
}

func surfaceAttentionDigestBucket(candidates []*attentionDigestCandidate, bucket Actionability, limit int, opts AttentionDigestOptions, digest *AttentionDigest) []AttentionDigestItem {
	if len(candidates) == 0 {
		return []AttentionDigestItem{}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		left := candidates[i].item.Event
		right := candidates[j].item.Event
		if attentionBoolDetail(left.Details, attentionDetailPinned) != attentionBoolDetail(right.Details, attentionDetailPinned) {
			return attentionBoolDetail(left.Details, attentionDetailPinned)
		}
		if attentionSeverityRank(left.Severity) != attentionSeverityRank(right.Severity) {
			return attentionSeverityRank(left.Severity) > attentionSeverityRank(right.Severity)
		}
		if attentionDigestRecurrencePriority(left) != attentionDigestRecurrencePriority(right) {
			return attentionDigestRecurrencePriority(left) > attentionDigestRecurrencePriority(right)
		}
		if candidates[i].item.CursorEnd != candidates[j].item.CursorEnd {
			return candidates[i].item.CursorEnd > candidates[j].item.CursorEnd
		}
		if left.Category != right.Category {
			return left.Category < right.Category
		}
		if left.Type != right.Type {
			return left.Type < right.Type
		}
		return left.Summary < right.Summary
	})

	surfaced := make([]AttentionDigestItem, 0, minInt(limit, len(candidates)))
	for idx, candidate := range candidates {
		if idx < limit {
			surfaced = append(surfaced, candidate.item)
			recordAttentionDigestCandidateTrace(digest, opts, candidate, bucket, false)
			continue
		}

		recordAttentionDigestSuppression(digest, attentionDigestSuppressionBucketLimit)
		recordAttentionDigestCandidateTrace(digest, opts, candidate, bucket, true)
	}

	return surfaced
}

func newAttentionDigestCandidate(event AttentionEvent, opts AttentionDigestOptions) *attentionDigestCandidate {
	item := AttentionDigestItem{
		Event:            cloneAttentionEvent(event),
		CursorStart:      event.Cursor,
		CursorEnd:        event.Cursor,
		SourceEventCount: 1,
	}
	candidate := &attentionDigestCandidate{item: item}
	if opts.IncludeTrace {
		candidate.members = []AttentionEvent{cloneAttentionEvent(event)}
	}
	return candidate
}

func coalesceAttentionDigestCandidate(candidate *attentionDigestCandidate, event AttentionEvent, reason string, digest *AttentionDigest) {
	candidate.item.SourceEventCount++
	candidate.item.SuppressedCount++
	candidate.item.SuppressionReason = reason
	if candidate.item.CursorStart == 0 || event.Cursor < candidate.item.CursorStart {
		candidate.item.CursorStart = event.Cursor
	}
	if event.Cursor > candidate.item.CursorEnd {
		candidate.item.CursorEnd = event.Cursor
	}
	if shouldReplaceAttentionDigestRepresentative(candidate.item.Event, event) {
		candidate.item.Event = cloneAttentionEvent(event)
	}
	if candidate.members != nil {
		candidate.members = append(candidate.members, cloneAttentionEvent(event))
	}

	annotateAttentionDigestRepresentative(&candidate.item)
	recordAttentionDigestSuppression(digest, reason)
}

func shouldReplaceAttentionDigestRepresentative(current, next AttentionEvent) bool {
	if attentionSeverityRank(next.Severity) != attentionSeverityRank(current.Severity) {
		return attentionSeverityRank(next.Severity) > attentionSeverityRank(current.Severity)
	}
	if attentionActionabilityRank(next.Actionability) != attentionActionabilityRank(current.Actionability) {
		return attentionActionabilityRank(next.Actionability) > attentionActionabilityRank(current.Actionability)
	}
	return next.Cursor >= current.Cursor
}

func annotateAttentionDigestRepresentative(item *AttentionDigestItem) {
	if item == nil {
		return
	}
	if item.Event.Details == nil {
		item.Event.Details = map[string]any{}
	}
	item.Event.Details["digest_cursor_start"] = item.CursorStart
	item.Event.Details["digest_cursor_end"] = item.CursorEnd
	item.Event.Details["digest_source_event_count"] = item.SourceEventCount
	if item.SuppressedCount > 0 {
		item.Event.Details["digest_suppressed_count"] = item.SuppressedCount
		item.Event.Details["digest_suppression_reason"] = item.SuppressionReason
	}
	switch item.SuppressionReason {
	case attentionDigestSuppressionPaneOutputBurst:
		item.Event.Summary = attentionDigestOutputSummary(item.Event, item.SourceEventCount)
	case attentionDigestSuppressionLifecycleNoise, attentionDigestSuppressionDuplicateAlert:
		item.Event.Summary = attentionDigestRepeatedSummary(item.Event.Summary, item.SourceEventCount)
	}
}

func attentionDigestOutputSummary(event AttentionEvent, count int) string {
	if count <= 1 {
		return event.Summary
	}
	paneRef := attentionEventPaneRef(event)
	switch {
	case event.Session != "" && paneRef != "":
		return fmt.Sprintf("%d output updates in %s pane %s", count, event.Session, paneRef)
	case event.Session != "":
		return fmt.Sprintf("%d output updates in %s", count, event.Session)
	default:
		return fmt.Sprintf("%d output updates", count)
	}
}

func attentionDigestRepeatedSummary(summary string, count int) string {
	if summary == "" || count <= 1 {
		return summary
	}
	return fmt.Sprintf("%s (%dx)", summary, count)
}

func attentionDigestDropReason(event AttentionEvent) (string, bool) {
	switch event.Type {
	case EventType(DefaultTransportLiveness.HeartbeatType):
		return attentionDigestSuppressionHeartbeat, true
	case EventTypePaneResized, EventTypeSessionAttached, EventTypeSessionDetached:
		return attentionDigestSuppressionLifecycleNoise, true
	default:
		if hiddenReason := attentionEventHiddenReason(event); hiddenReason != "" {
			return "attention_state_" + hiddenReason, true
		}
		return "", false
	}
}

func attentionDigestGroupKey(event AttentionEvent) (string, string) {
	paneRef := attentionEventPaneRef(event)
	if event.Type == EventTypePaneOutput {
		return fmt.Sprintf("output:%s:%s", event.Session, paneRef), attentionDigestSuppressionPaneOutputBurst
	}
	if isAttentionDigestDuplicateAlertCandidate(event) {
		return fmt.Sprintf("alert:%s:%s:%s:%s", event.Type, event.Session, paneRef, strings.ToLower(strings.TrimSpace(event.Summary))), attentionDigestSuppressionDuplicateAlert
	}
	if isAttentionDigestLifecycleCandidate(event) {
		return fmt.Sprintf("lifecycle:%s:%s:%s:%s", event.Type, event.Session, paneRef, attentionStringDetail(event.Details, "signal")), attentionDigestSuppressionLifecycleNoise
	}
	return "", ""
}

func isAttentionDigestDuplicateAlertCandidate(event AttentionEvent) bool {
	if event.Category != EventCategoryAlert {
		return false
	}
	return strings.TrimSpace(event.Summary) != ""
}

func isAttentionDigestLifecycleCandidate(event AttentionEvent) bool {
	if event.Actionability == ActionabilityActionRequired {
		return false
	}
	switch event.Type {
	case EventTypeSessionCreated,
		EventTypeSessionDestroyed,
		EventTypePaneCreated,
		EventTypePaneDestroyed,
		EventTypeAgentStarted,
		EventTypeAgentStopped,
		EventTypeAgentStateChange,
		EventTypeAgentRecovered,
		EventTypeAgentCompacted:
		return true
	default:
		return false
	}
}

func recordAttentionDigestSuppression(digest *AttentionDigest, reason string) {
	if digest == nil || reason == "" {
		return
	}
	digest.Suppressed.Total++
	if digest.Suppressed.ByReason == nil {
		digest.Suppressed.ByReason = map[string]int{}
	}
	digest.Suppressed.ByReason[reason]++
}

func recordAttentionDigestDecision(digest *AttentionDigest, opts AttentionDigestOptions, event AttentionEvent, bucket Actionability, decision, reason string, representativeCursor int64) {
	if digest == nil || !opts.IncludeTrace {
		return
	}
	digest.Trace = append(digest.Trace, AttentionDigestDecision{
		Cursor:               event.Cursor,
		Summary:              event.Summary,
		Bucket:               bucket,
		Decision:             decision,
		Reason:               reason,
		RepresentativeCursor: representativeCursor,
	})
}

func recordAttentionDigestCandidateTrace(digest *AttentionDigest, opts AttentionDigestOptions, candidate *attentionDigestCandidate, bucket Actionability, bucketSuppressed bool) {
	if digest == nil || candidate == nil || !opts.IncludeTrace {
		return
	}

	representative := candidate.item.Event
	representativeCursor := representative.Cursor
	surfaceReason := attentionDigestSurfaceReason(representative)
	if len(candidate.members) == 0 {
		decision := "surfaced"
		reason := surfaceReason
		if bucketSuppressed {
			decision = "suppressed"
			reason = attentionDigestSuppressionBucketLimit
		} else if candidate.item.SuppressedCount > 0 {
			decision = "coalesced"
			reason = candidate.item.SuppressionReason
		}
		recordAttentionDigestDecision(digest, opts, representative, bucket, decision, reason, 0)
		return
	}

	for _, member := range candidate.members {
		switch {
		case member.Cursor == representativeCursor && bucketSuppressed:
			recordAttentionDigestDecision(digest, opts, member, bucket, "suppressed", attentionDigestSuppressionBucketLimit, 0)
		case member.Cursor == representativeCursor && candidate.item.SuppressedCount > 0:
			recordAttentionDigestDecision(digest, opts, member, bucket, "coalesced", candidate.item.SuppressionReason, representativeCursor)
		case member.Cursor == representativeCursor:
			recordAttentionDigestDecision(digest, opts, member, bucket, "surfaced", surfaceReason, 0)
		default:
			recordAttentionDigestDecision(digest, opts, member, bucket, "suppressed", candidate.item.SuppressionReason, representativeCursor)
		}
	}
}

func attentionDigestRecurrencePriority(event AttentionEvent) float64 {
	score := attentionFloatDetail(event.Details, attentionDetailCooldownSuppressedCount)
	if score <= 0 {
		return 0
	}
	if attentionDigestSurfaceReason(event) != "" {
		score += 1
	}
	return score
}

func attentionDigestSurfaceReason(event AttentionEvent) string {
	return attentionStringDetail(event.Details, attentionDetailResurfaceReason)
}

// buildAttentionDigestPrioritizedQueue flattens the three actionability buckets
// into a single ordered list for operator loops. Items maintain their bucket
// order (action_required first, then interesting, then background) and are
// capped at the specified limit.
func buildAttentionDigestPrioritizedQueue(buckets AttentionDigestBuckets, limit int) []AttentionDigestItem {
	if limit <= 0 {
		limit = 10
	}

	total := len(buckets.ActionRequired) + len(buckets.Interesting) + len(buckets.Background)
	if total == 0 {
		return nil
	}

	queue := make([]AttentionDigestItem, 0, minInt(total, limit))
	for _, items := range [][]AttentionDigestItem{
		buckets.ActionRequired,
		buckets.Interesting,
		buckets.Background,
	} {
		if len(queue) >= limit {
			break
		}
		remaining := limit - len(queue)
		if remaining > len(items) {
			remaining = len(items)
		}
		queue = append(queue, items[:remaining]...)
	}

	return queue
}

func buildAttentionDigestSummary(digest *AttentionDigest) string {
	if digest == nil {
		return "no matching changes"
	}

	actionRequired := len(digest.Buckets.ActionRequired)
	interesting := len(digest.Buckets.Interesting)
	background := len(digest.Buckets.Background)
	countSummary := fmt.Sprintf("%d action_required, %d interesting, %d background", actionRequired, interesting, background)

	switch {
	case digest.EventCount == 0:
		return "no matching changes"
	case actionRequired == 0 && interesting == 0 && background == 0:
		return fmt.Sprintf("no surfaced items; %d suppressed from %d events", digest.Suppressed.Total, digest.EventCount)
	}

	lead := attentionDigestLeadSummary(digest)
	if digest.Suppressed.Total > 0 {
		countSummary = fmt.Sprintf("%s; %d suppressed from %d events", countSummary, digest.Suppressed.Total, digest.EventCount)
	} else {
		countSummary = fmt.Sprintf("%s from %d events", countSummary, digest.EventCount)
	}
	if lead == "" {
		return countSummary
	}
	return fmt.Sprintf("%s; %s", lead, countSummary)
}

func attentionDigestLeadSummary(digest *AttentionDigest) string {
	if digest == nil {
		return ""
	}
	for _, items := range [][]AttentionDigestItem{
		digest.Buckets.ActionRequired,
		digest.Buckets.Interesting,
		digest.Buckets.Background,
	} {
		if len(items) == 0 {
			continue
		}
		return items[0].Event.Summary
	}
	return ""
}

// PublishBusEvent normalizes an event-bus event and appends it to the feed.
// Unsupported bus events return ok=false and are not appended.
func (f *AttentionFeed) PublishBusEvent(event ntmevents.BusEvent) (published AttentionEvent, ok bool) {
	normalized, ok := NewBusAttentionEvent(event)
	if !ok {
		return AttentionEvent{}, false
	}
	published, err := f.appendEvent(normalized, false)
	return published, err == nil
}

// SubscribeEventBus forwards live event-bus events into the feed using the shared
// normalization logic.
func (f *AttentionFeed) SubscribeEventBus(bus *ntmevents.EventBus) func() {
	if bus == nil {
		bus = ntmevents.DefaultBus
	}
	return bus.SubscribeAll(func(event ntmevents.BusEvent) {
		f.PublishBusEvent(event)
	})
}

// AppendDeduplicated appends a pre-normalized attention event with a suppression window.
// Higher orchestration layers own source-specific translation and can use this to
// publish durable events without duplicating feed-local dedup behavior.
func (f *AttentionFeed) AppendDeduplicated(event AttentionEvent, window time.Duration) (AttentionEvent, bool) {
	return f.appendDeduplicated(event, window)
}

const ptAttentionSource = "pt.monitor"

// PublishPTStateChange normalizes a PT classification transition and appends it
// to the durable attention feed with light suppression for duplicate bridge emissions.
func (f *AttentionFeed) PublishPTStateChange(change pt.ClassificationStateChange) (AttentionEvent, bool) {
	event, ok := NewPTStateChangeAttentionEvent(change)
	if !ok {
		return AttentionEvent{}, false
	}
	return f.AppendDeduplicated(event, 30*time.Second)
}

// PublishPTAlert normalizes a PT alert and appends it to the durable attention
// feed with a wider suppression window to avoid repeated threshold floods.
func (f *AttentionFeed) PublishPTAlert(alert pt.Alert) (AttentionEvent, bool) {
	event, ok := NewPTAlertAttentionEvent(alert)
	if !ok {
		return AttentionEvent{}, false
	}
	return f.AppendDeduplicated(event, ptAlertDedupWindow(alert.Type))
}

const (
	contextPressureAttentionSource = "context.monitor"
	// contextPressureDedupWindow keeps one context_hot event per pane per
	// window while its usage stays at or above the warning threshold.
	contextPressureDedupWindow = 10 * time.Minute
)

// contextPressureUsage is PublishContextPressure's usage source, swapped in tests.
var contextPressureUsage = paneContextUsagePercents

// PublishContextPressure appends a context_hot attention event for each agent
// pane whose transcript-attributed context usage is at or above threshold
// percent. It is the producer behind --robot-wait --condition=context_hot:
// the bus event that signal was derived from had no publisher (bd-13qsw).
func (f *AttentionFeed) PublishContextPressure(session string, panes []tmux.Pane, threshold float64) []AttentionEvent {
	if threshold <= 0 {
		return nil
	}
	usage := contextPressureUsage(session, panes)
	var published []AttentionEvent
	for _, pane := range panes {
		pct, ok := usage[pane.ID]
		if !ok || pct < threshold {
			continue
		}
		event, appended := f.AppendDeduplicated(NewContextPressureAttentionEvent(session, pane, pct, threshold), contextPressureDedupWindow)
		if appended {
			published = append(published, event)
		}
	}
	return published
}

// NewContextPressureAttentionEvent describes one agent pane at or above the
// context warning threshold. Usage at or above
// attentionContextHotActionThreshold makes it action_required. The dedup key
// carries that band, so a pane escalating from warning to action_required
// surfaces at once instead of being suppressed for the dedup window.
func NewContextPressureAttentionEvent(session string, pane tmux.Pane, usagePercent, threshold float64) AttentionEvent {
	paneRef := strconv.Itoa(pane.Index)
	band := "warning"
	if usagePercent >= attentionContextHotActionThreshold {
		band = "action"
	}
	return annotateAttentionSignal(AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Session:       session,
		Pane:          pane.Index,
		Category:      EventCategoryAlert,
		Type:          EventTypeAlertWarning,
		Source:        contextPressureAttentionSource,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityWarning,
		Summary:       attentionSummary(session, paneRef, fmt.Sprintf("context usage %.1f%% (warning threshold %.0f%%)", usagePercent, threshold)),
		Details: map[string]any{
			"usage_percent":     usagePercent,
			"threshold_percent": threshold,
			"pane_id":           pane.ID,
			"agent_type":        paneAgentType(pane),
		},
		DedupKey: "context_hot:" + session + ":" + pane.ID + ":" + band,
	})
}

// NewPTStateChangeAttentionEvent converts a PT classification transition into a
// normalized attention event. Benign steady-state classifications are suppressed.
func NewPTStateChangeAttentionEvent(change pt.ClassificationStateChange) (AttentionEvent, bool) {
	session := ptAttentionSession(change.Session, change.Pane)
	paneRef := strings.TrimSpace(change.Pane)
	ts := attentionTimestamp(change.Event.Timestamp)

	details := map[string]any{
		"monitor":                 "pt",
		"pid":                     change.PID,
		"pane_ref":                paneRef,
		"previous_classification": strings.TrimSpace(string(change.Previous)),
		"current_classification":  strings.TrimSpace(string(change.Current)),
		"confidence":              change.Event.Confidence,
		"initial":                 change.Initial,
		"consecutive_count":       change.ConsecutiveCount,
	}
	if !change.Since.IsZero() {
		details["since"] = change.Since.UTC().Format(time.RFC3339Nano)
	}
	if reason := strings.TrimSpace(change.Event.Reason); reason != "" {
		details["reason"] = reason
	}
	if change.Event.NetworkActive {
		details["network_active"] = true
	}

	build := func(category EventCategory, eventType EventType, actionability Actionability, severity Severity, reasonCode, summary string, nextActions []NextAction) (AttentionEvent, bool) {
		return annotateAttentionSignal(AttentionEvent{
			Ts:            ts.Format(time.RFC3339Nano),
			Session:       session,
			Pane:          attentionPaneIndex(paneRef),
			Category:      category,
			Type:          eventType,
			Source:        ptAttentionSource,
			Actionability: actionability,
			Severity:      severity,
			ReasonCode:    reasonCode,
			Summary:       attentionSummary(session, paneRef, summary),
			Details:       details,
			NextActions:   nextActions,
			DedupKey:      ptStateChangeDedupKey(session, paneRef, change.Previous, change.Current),
		}), true
	}

	switch change.Current {
	case pt.ClassStuck:
		return build(
			EventCategoryAgent,
			EventTypeAgentStalled,
			ActionabilityInteresting,
			SeverityWarning,
			"pt:state:stuck",
			"agent classified as stuck",
			attentionTailOrStatusActions(session, paneRef, "Inspect the stalled agent output"),
		)
	case pt.ClassZombie:
		return build(
			EventCategoryAgent,
			EventTypeAgentError,
			ActionabilityActionRequired,
			SeverityError,
			"pt:state:zombie",
			"agent classified as zombie",
			attentionTailOrStatusActions(session, paneRef, "Inspect the zombie agent output"),
		)
	default:
		if ptStateIsDegraded(change.Previous) && !ptStateIsDegraded(change.Current) {
			return build(
				EventCategoryAgent,
				EventTypeAgentRecovered,
				ActionabilityInteresting,
				SeverityInfo,
				"pt:state:recovered",
				fmt.Sprintf("agent recovered from %s to %s", change.Previous, change.Current),
				[]NextAction{attentionStatusNextAction("Inspect current PT health state")},
			)
		}
		return AttentionEvent{}, false
	}
}

// NewPTAlertAttentionEvent converts a PT alert into a normalized attention
// event. Alert thresholds remain actionable even when the PT alert channel is full.
func NewPTAlertAttentionEvent(alert pt.Alert) (AttentionEvent, bool) {
	session := ptAttentionSession(alert.Session, alert.Pane)
	paneRef := strings.TrimSpace(alert.Pane)
	ts := attentionTimestamp(alert.Timestamp)
	details := map[string]any{
		"monitor":          "pt",
		"alert_type":       strings.TrimSpace(string(alert.Type)),
		"state":            strings.TrimSpace(string(alert.State)),
		"pid":              alert.PID,
		"pane_ref":         paneRef,
		"duration":         alert.Duration.String(),
		"duration_seconds": int(alert.Duration.Round(time.Second) / time.Second),
	}
	if message := strings.TrimSpace(alert.Message); message != "" {
		details["message"] = message
	}

	build := func(category EventCategory, eventType EventType, actionability Actionability, severity Severity, reasonCode, summary string, nextActions []NextAction) (AttentionEvent, bool) {
		return annotateAttentionSignal(AttentionEvent{
			Ts:            ts.Format(time.RFC3339Nano),
			Session:       session,
			Pane:          attentionPaneIndex(paneRef),
			Category:      category,
			Type:          eventType,
			Source:        ptAttentionSource,
			Actionability: actionability,
			Severity:      severity,
			ReasonCode:    reasonCode,
			Summary:       attentionSummary(session, paneRef, summary),
			Details:       details,
			NextActions:   nextActions,
			DedupKey:      ptAlertDedupKey(session, paneRef, alert.Type),
		}), true
	}

	switch alert.Type {
	case pt.AlertStuck:
		return build(
			EventCategoryAlert,
			EventTypeAlertWarning,
			ActionabilityActionRequired,
			SeverityWarning,
			"pt:alert:stuck",
			fmt.Sprintf("agent stuck for %s", alert.Duration.Round(time.Second)),
			attentionTailOrStatusActions(session, paneRef, "Inspect the stalled agent output"),
		)
	case pt.AlertZombie:
		return build(
			EventCategoryAlert,
			EventTypeAlertAttentionRequired,
			ActionabilityActionRequired,
			SeverityError,
			"pt:alert:zombie",
			"agent is a zombie process",
			attentionTailOrStatusActions(session, paneRef, "Inspect the zombie agent output"),
		)
	case pt.AlertIdle:
		return build(
			EventCategoryAgent,
			EventTypeAgentIdle,
			ActionabilityInteresting,
			SeverityWarning,
			"pt:alert:idle",
			fmt.Sprintf("agent idle for %s", alert.Duration.Round(time.Second)),
			[]NextAction{attentionStatusNextAction("Inspect current PT health state")},
		)
	default:
		return AttentionEvent{}, false
	}
}

func ptStateIsDegraded(classification pt.Classification) bool {
	switch classification {
	case pt.ClassStuck, pt.ClassZombie:
		return true
	default:
		return false
	}
}

func ptAlertDedupWindow(alertType pt.AlertType) time.Duration {
	switch alertType {
	case pt.AlertIdle:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

func ptStateChangeDedupKey(session, pane string, previous, current pt.Classification) string {
	return fmt.Sprintf("pt|state|%s|%s|%s|%s", strings.TrimSpace(session), strings.TrimSpace(pane), strings.TrimSpace(string(previous)), strings.TrimSpace(string(current)))
}

// agentErrorDedupKey binds repeated agent.error / agent crash events for the
// same agent pane to one attention item (ntm#359). Every occurrence is still
// recorded with its own cursor; the shared key only gives the repeats one
// attention_item_key, so operator state (acknowledged, snoozed, dismissed)
// carries over and a digest consumer sees one item instead of a new one per
// repeat. A materially different error still changes the fingerprint and
// resurfaces the item. Events that do not name both a session and a pane keep
// their per-cursor identity rather than being merged across panes.
func agentErrorDedupKey(session, pane, agentType string) string {
	session, pane = strings.TrimSpace(session), strings.TrimSpace(pane)
	if session == "" || pane == "" {
		return ""
	}
	return fmt.Sprintf("agent|error|%s|%s|%s", session, pane, strings.TrimSpace(agentType))
}

func ptAlertDedupKey(session, pane string, alertType pt.AlertType) string {
	return fmt.Sprintf("pt|alert|%s|%s|%s", strings.TrimSpace(session), strings.TrimSpace(pane), strings.TrimSpace(string(alertType)))
}

func ptAttentionSession(session, pane string) string {
	if trimmed := strings.TrimSpace(session); trimmed != "" {
		return trimmed
	}
	pane = strings.TrimSpace(pane)
	if pane == "" {
		return ""
	}
	if candidate := strings.TrimSpace(tmux.PaneTitleSession(pane)); candidate != "" {
		return candidate
	}
	return ""
}

func mailAttentionDedupKey(projectKey, recipient string, messageID int, kind EventType) string {
	project := canonicalAttentionProject(projectKey)
	recipient = strings.ToLower(strings.TrimSpace(recipient))
	if project == "" || recipient == "" || messageID <= 0 {
		return ""
	}
	key, _ := json.Marshal([]string{"mail", project, recipient, strconv.Itoa(messageID), string(kind)})
	return string(key)
}

// PublishMailPending creates and appends a mail_pending signal for unread mail.
func (f *AttentionFeed) PublishMailPending(projectKey, from, to, subject string, messageID int, threadID string) AttentionEvent {
	published, _ := f.publishMailPending(projectKey, from, to, subject, messageID, threadID)
	return published
}

// publishMailPending reports when an observed inbox cannot yet establish a
// replayable baseline. An already committed duplicate is a successful read.
func (f *AttentionFeed) publishMailPending(projectKey, from, to, subject string, messageID int, threadID string) (AttentionEvent, error) {
	event := AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Category:      EventCategoryMail,
		Type:          EventTypeMailReceived,
		Source:        "agent_mail",
		DedupKey:      mailAttentionDedupKey(projectKey, to, messageID, EventTypeMailReceived),
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		Summary:       fmt.Sprintf("New mail from %s: %s", from, subject),
		Details: map[string]any{
			"project_key": projectKey,
			"project_dir": canonicalAttentionProject(projectKey),
			"from":        from,
			"to":          to,
			"subject":     subject,
			"message_id":  messageID,
			"thread_id":   threadID,
		},
		NextActions: attentionMailCheckActions(projectKey, to, threadID, true, "Inspect the unread message"),
	}
	published, _, err := f.appendDeduplicatedWithError(annotateAttentionSignal(event), f.config.RetentionPeriod)
	return published, err
}

// PublishMailAckRequired creates and appends a mail_ack_required signal for messages needing acknowledgment.
func (f *AttentionFeed) PublishMailAckRequired(projectKey, from, to, subject string, messageID int, threadID string) AttentionEvent {
	published, _ := f.publishMailAckRequired(projectKey, from, to, subject, messageID, threadID)
	return published
}

func (f *AttentionFeed) publishMailAckRequired(projectKey, from, to, subject string, messageID int, threadID string) (AttentionEvent, error) {
	event := AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Category:      EventCategoryMail,
		Type:          EventTypeMailAckRequired,
		Source:        "agent_mail",
		DedupKey:      mailAttentionDedupKey(projectKey, to, messageID, EventTypeMailAckRequired),
		Actionability: ActionabilityActionRequired,
		Severity:      SeverityWarning,
		Summary:       fmt.Sprintf("Ack required from %s: %s", from, subject),
		Details: map[string]any{
			"project_key":  projectKey,
			"project_dir":  canonicalAttentionProject(projectKey),
			"from":         from,
			"to":           to,
			"subject":      subject,
			"message_id":   messageID,
			"thread_id":    threadID,
			"ack_required": true,
		},
		NextActions: attentionMailCheckActions(projectKey, to, threadID, false, "Inspect the message before acknowledging it"),
	}
	published, _, err := f.appendDeduplicatedWithError(annotateAttentionSignal(event), f.config.RetentionPeriod)
	return published, err
}

// PublishActuation appends a first-class actuation event to the durable feed.
func (f *AttentionFeed) PublishActuation(record ActuationRecord) AttentionEvent {
	action := strings.TrimSpace(record.Action)
	if action == "" {
		action = "actuation"
	}
	if record.Source == "" {
		record.Source = "robot.actuation"
	}
	if record.Actionability == "" {
		record.Actionability = ActionabilityInteresting
	}
	if record.Severity == "" {
		record.Severity = SeverityInfo
	}

	eventType := EventTypeActuationOutcome
	switch record.Stage {
	case ActuationStageRequest:
		eventType = EventTypeActuationRequested
	case ActuationStageVerification:
		eventType = EventTypeActuationVerified
	}

	targets := append([]string(nil), record.Targets...)
	targetRef := actuationTargetRef(record.Session, targets)
	paneRef := actuationPaneRef(targets)

	details := map[string]any{
		"action":       action,
		"stage":        string(record.Stage),
		"target_count": len(targets),
		"target_ref":   targetRef,
	}
	if len(targets) > 0 {
		details["targets"] = targets
		details["target_refs"] = actuationTargetRefs(record.Session, targets)
	}
	if paneRef != "" {
		details["pane_ref"] = paneRef
	}
	if record.Method != "" {
		details["method"] = record.Method
	}
	if record.RequestID != "" {
		details["request_id"] = record.RequestID
	}
	if record.CorrelationID != "" {
		details["correlation_id"] = record.CorrelationID
	}
	if record.IdempotencyKey != "" {
		details["idempotency_key"] = record.IdempotencyKey
	}
	if record.MessagePreview != "" {
		details["message_preview"] = record.MessagePreview
	}
	if record.Result != "" {
		details["result"] = record.Result
	}
	if record.Verification != "" {
		details["verification_state"] = record.Verification
	}
	if len(record.Successful) > 0 {
		details["successful"] = append([]string(nil), record.Successful...)
		details["successful_count"] = len(record.Successful)
	}
	if len(record.Failed) > 0 {
		details["failed"] = cloneAnyMapSlice(record.Failed)
		details["failed_count"] = len(record.Failed)
	}
	if len(record.Confirmations) > 0 {
		details["confirmations"] = cloneAnyMapSlice(record.Confirmations)
		details["confirmation_count"] = len(record.Confirmations)
	}
	if len(record.Pending) > 0 {
		details["pending"] = append([]string(nil), record.Pending...)
		details["pending_count"] = len(record.Pending)
	}
	if record.ErrorCode != "" {
		details["error_code"] = record.ErrorCode
	}
	if record.Error != "" {
		details["error"] = record.Error
	}
	if record.Blocked {
		details["blocked"] = true
	}
	if record.TimedOut {
		details["timed_out"] = true
	}

	reason := "Inspect the actuation state"
	switch record.Stage {
	case ActuationStageOutcome:
		reason = "Inspect the actuation outcome and resulting agent output"
	case ActuationStageVerification:
		reason = "Inspect the verification state before proceeding"
	}

	summary := strings.TrimSpace(record.Summary)
	if summary == "" {
		switch record.Stage {
		case ActuationStageRequest:
			summary = fmt.Sprintf("%s requested", action)
		case ActuationStageVerification:
			state := robotFirstNonEmpty(record.Verification, "pending")
			summary = fmt.Sprintf("%s verification %s", action, state)
		default:
			state := robotFirstNonEmpty(record.Result, "recorded")
			summary = fmt.Sprintf("%s outcome %s", action, state)
		}
	}

	reasonCode := strings.TrimSpace(record.ReasonCode)
	if reasonCode == "" {
		switch record.Stage {
		case ActuationStageRequest:
			reasonCode = "actuation_requested"
		case ActuationStageVerification:
			reasonCode = "actuation_verification"
		default:
			reasonCode = "actuation_outcome"
		}
	}

	return f.Append(AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Session:       record.Session,
		Pane:          attentionPaneIndex(paneRef),
		Category:      EventCategoryActuation,
		Type:          eventType,
		Source:        record.Source,
		Actionability: record.Actionability,
		Severity:      record.Severity,
		ReasonCode:    reasonCode,
		Summary:       attentionSummary(record.Session, paneRef, summary),
		Details:       details,
		NextActions:   actuationNextActions(record.Session, targets, reason),
	})
}

// Subscribe registers a handler to receive events.
// Returns an unsubscribe function.
func (f *AttentionFeed) Subscribe(handler AttentionHandler) func() {
	f.subMu.Lock()
	defer f.subMu.Unlock()

	id := f.subNextID.Add(1)
	f.subs[id] = subscription{id: id, handler: handler}

	return func() {
		f.subMu.Lock()
		defer f.subMu.Unlock()
		delete(f.subs, id)
	}
}

// Stop closes intake and joins the feed's workers before its owner closes the
// store. A started retry worker makes one final bounded pass, stopping on its
// first error. Any uncommitted remainder is logged and remains visible in Stats.
// The budget is checked between attempts; an in-flight store call is joined.
func (f *AttentionFeed) Stop() {
	f.stopOnce.Do(func() {
		// Set this before waiting on appendMu so a runtime retry batch yields
		// between store calls. The mutex barrier then ensures no lazy worker
		// can be added after the WaitGroup join begins.
		f.stopped.Store(true)
		f.appendMu.Lock()
		close(f.stopCh)
		f.appendMu.Unlock()
	})
	f.stopWg.Wait()
}

// notifySubscribers sends an event to all registered handlers.
func (f *AttentionFeed) notifySubscribers(event AttentionEvent) {
	f.subMu.RLock()
	handlers := make([]AttentionHandler, 0, len(f.subs))
	for _, sub := range f.subs {
		handlers = append(handlers, sub.handler)
	}
	f.subMu.RUnlock()

	for _, h := range handlers {
		// Run handlers synchronously to preserve ordering guarantees.
		// Handlers should be fast; slow handlers will block the feed.
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("attention feed: handler panic recovered: %v", r)
				}
			}()
			h(cloneAttentionEvent(event))
		}()
	}
}

func (f *AttentionFeed) subscriberCount() int {
	f.subMu.RLock()
	defer f.subMu.RUnlock()
	return len(f.subs)
}

// SubscriberCount returns the number of active feed subscriptions.
func (f *AttentionFeed) SubscriberCount() int {
	return f.subscriberCount()
}

// heartbeatLoop emits periodic heartbeat events.
func (f *AttentionFeed) heartbeatLoop() {
	defer f.stopWg.Done()
	if f.config.HeartbeatInterval <= 0 {
		return
	}
	timer := time.NewTimer(f.config.HeartbeatInterval)
	defer timer.Stop()

	for {
		select {
		case <-f.stopCh:
			return
		case t := <-timer.C:
			nextInterval := f.config.HeartbeatInterval
			if f.subscriberCount() == 0 {
				timer.Reset(nextInterval)
				continue
			}
			journalStats := f.journal.Stats()
			if journalStats.LastEventTime != nil && !journalStats.LastEventTime.IsZero() {
				idle := t.Sub(*journalStats.LastEventTime)
				if idle < f.config.HeartbeatInterval {
					nextInterval = f.config.HeartbeatInterval - idle
					if nextInterval < time.Millisecond {
						nextInterval = time.Millisecond
					}
					timer.Reset(nextInterval)
					continue
				}
			}
			details := map[string]any{
				"journal_stats":    journalStats,
				"subscriber_count": f.subscriberCount(),
			}
			if journalStats.LastEventTime != nil && !journalStats.LastEventTime.IsZero() {
				lastEventTime := journalStats.LastEventTime.UTC()
				details["last_event_time"] = lastEventTime.Format(time.RFC3339Nano)
				details["idle_ms"] = t.Sub(lastEventTime).Milliseconds()
			}
			f.PublishEphemeral(AttentionEvent{
				Ts:            t.UTC().Format(time.RFC3339Nano),
				Category:      EventCategorySystem,
				Type:          EventType(DefaultTransportLiveness.HeartbeatType),
				Source:        "attention_feed",
				Actionability: ActionabilityBackground,
				Severity:      SeverityDebug,
				Summary:       "Heartbeat",
				Details:       details,
			})
			timer.Reset(nextInterval)
		}
	}
}

// =============================================================================
// Event Builder Helpers
// =============================================================================

var supportedAttentionActionNames = map[string]struct{}{
	"robot-attention":            {},
	"robot-bead-show":            {},
	"robot-context":              {},
	"robot-diff":                 {},
	"robot-digest":               {},
	"robot-events":               {},
	"robot-graph":                {},
	"robot-inspect-coordination": {},
	"robot-mail-check":           {},
	"robot-plan":                 {},
	"robot-send":                 {},
	"robot-snapshot":             {},
	"robot-status":               {},
	"robot-tail":                 {},
	"robot-watch-bead":           {},
}

const (
	attentionSignalSessionChanged      = "session_changed"
	attentionSignalPaneChanged         = "pane_changed"
	attentionSignalAgentStateChanged   = "agent_state_changed"
	attentionSignalStalled             = "stalled"
	attentionSignalContextHot          = "context_hot"
	attentionSignalRateLimited         = "rate_limited"
	attentionSignalAlertRaised         = "alert_raised"
	attentionSignalReservationConflict = "reservation_conflict"
	attentionSignalFileConflict        = "file_conflict"

	attentionContextHotActionThreshold = 90.0
)

// NewBusAttentionEvent converts an event-bus event into the normalized
// attention envelope. It returns false when the source event is intentionally
// suppressed from the high-level operator feed.
func NewBusAttentionEvent(event ntmevents.BusEvent) (AttentionEvent, bool) {
	switch e := event.(type) {
	case ntmevents.WebhookEvent:
		// Every kill emits session_killed and, for webhook configs that use
		// the legacy name, session_ended; the feed records the kill once,
		// from session_ended (which a natural end emits too).
		if e.Type == ntmevents.WebhookSessionKilled {
			return AttentionEvent{}, false
		}
		return attentionFromWebhookEvent(e), true
	case ntmevents.BaseEvent:
		return attentionFromBusStruct(e, "event_bus", nil, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, attentionHumanize(e.Type), nil), true
	default:
		return AttentionEvent{}, false
	}
}

// NewBeadEvent creates a bead-related event.
func NewBeadEvent(eventType EventType, beadID, title string, details map[string]any) AttentionEvent {
	actionability := ActionabilityBackground
	severity := SeverityInfo

	switch eventType {
	case EventTypeBeadUnblocked:
		actionability = ActionabilityInteresting
		severity = SeverityInfo
	case EventTypeBeadClosed:
		actionability = ActionabilityInteresting
		severity = SeverityInfo
	}

	summary := fmt.Sprintf("Bead %s: %s", beadID, title)
	if eventType == EventTypeBeadUnblocked {
		summary = fmt.Sprintf("Bead %s became ready: %s", beadID, title)
	}

	return AttentionEvent{
		Ts:            time.Now().UTC().Format(time.RFC3339Nano),
		Category:      EventCategoryBead,
		Type:          eventType,
		Source:        "bead_tracker",
		Actionability: actionability,
		Severity:      severity,
		Summary:       summary,
		Details:       details,
		NextActions: []NextAction{
			{
				Action: "robot-bead-show",
				Args:   fmt.Sprintf("--robot-bead-show=%s", beadID),
				Reason: "View bead details",
			},
		},
	}
}

// =============================================================================
// Global Feed Instance
// =============================================================================

// globalFeed is the default attention feed instance.
var globalFeed *AttentionFeed
var globalFeedMu sync.Mutex

// GetAttentionFeed returns the global attention feed instance.
// The feed is lazily initialized with default configuration and can later be
// replaced with a store-backed instance during application startup.
func GetAttentionFeed() *AttentionFeed {
	globalFeedMu.Lock()
	defer globalFeedMu.Unlock()
	if globalFeed == nil {
		globalFeed = NewAttentionFeed(DefaultAttentionFeedConfig())
	}
	return globalFeed
}

// PeekAttentionFeed returns the global attention feed if it has already been
// initialized. Unlike GetAttentionFeed, it never creates a new feed instance.
func PeekAttentionFeed() *AttentionFeed {
	globalFeedMu.Lock()
	defer globalFeedMu.Unlock()
	return globalFeed
}

// SetAttentionFeed sets a custom global feed (for testing).
// Production startup uses this to replace the default in-memory feed with a
// durable store-backed instance. Tests also use it to install controlled feeds.
func SetAttentionFeed(feed *AttentionFeed) {
	globalFeedMu.Lock()
	previous := globalFeed
	globalFeed = feed
	globalFeedMu.Unlock()

	// Replacing the global feed transfers it out of service. In particular, the
	// lazy default owns a heartbeat goroutine, so leaving it running after
	// startup installs the durable feed leaks that goroutine for the process.
	if previous != nil && previous != feed {
		previous.Stop()
	}
}

// ReleaseAttentionFeed detaches feed only if it still owns the global slot,
// and always stops that exact instance before its owner closes the store.
// A replacement feed must never be stopped by an earlier owner's cleanup.
func ReleaseAttentionFeed(feed *AttentionFeed) {
	if feed == nil {
		return
	}
	globalFeedMu.Lock()
	if globalFeed == feed {
		globalFeed = nil
	}
	globalFeedMu.Unlock()
	feed.Stop()
}

// NOTE: --robot-events command implementation lives in events.go (br-kpvhy).
// The EventsOptions, EventsResponse, GetEvents, filterEvents, and toStringSetForEvents
// are all defined there. This comment preserves the bead reference.

func cloneAttentionEvent(event AttentionEvent) AttentionEvent {
	cloned := event
	cloned.Details = cloneAnyMap(event.Details)
	if event.NextActions != nil {
		cloned.NextActions = append([]NextAction(nil), event.NextActions...)
	}
	return cloned
}

func sanitizeNextActions(actions []NextAction) []NextAction {
	if len(actions) == 0 {
		// Normalize nil to empty slice so JSON always emits [] not null.
		return []NextAction{}
	}

	filtered := make([]NextAction, 0, len(actions))
	for _, action := range actions {
		if action.Action == "" {
			continue
		}
		if _, ok := supportedAttentionActionNames[action.Action]; !ok {
			continue
		}
		filtered = append(filtered, action)
	}
	if len(filtered) == 0 {
		return []NextAction{}
	}
	return filtered
}

// decodeAttentionDetails retains wide JSON integers through generic event
// details. Existing consumers use float64 for ordinary counters and metrics.
func decodeAttentionDetails(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var details map[string]any
	if err := decoder.Decode(&details); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw[decoder.InputOffset():])) != 0 {
		return nil, errors.New("unexpected trailing attention details")
	}
	for key, value := range details {
		details[key] = attentionJSONValue(value)
	}
	return details, nil
}

func attentionJSONValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			v[key] = attentionJSONValue(item)
		}
	case []any:
		for i, item := range v {
			v[i] = attentionJSONValue(item)
		}
	case json.Number:
		// Only integers beyond the contiguous float64 integer range need a
		// different Go representation. Keep them numeric on the JSON wire.
		const floatIntegerLimit = 1 << 53
		n, floatErr := v.Float64()
		if floatErr == nil && n > -floatIntegerLimit && n < floatIntegerLimit {
			return n
		}
		if exact, err := v.Int64(); err == nil {
			return exact
		}
		if !strings.ContainsAny(v.String(), ".eE") {
			if n, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
				return n
			}
			return v
		}
		if floatErr == nil {
			return n
		}
	}
	return value
}

func cloneAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	if raw, err := json.Marshal(src); err == nil {
		if dst, err := decodeAttentionDetails(raw); err == nil {
			return dst
		}
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func attentionDetailsFromStruct(src any) map[string]any {
	raw, err := json.Marshal(src)
	if err != nil {
		return map[string]any{}
	}

	details, err := decodeAttentionDetails(raw)
	if err != nil {
		return map[string]any{}
	}

	delete(details, "type")
	delete(details, "timestamp")
	delete(details, "session")
	return details
}

func attentionFromBusStruct(base ntmevents.BaseEvent, source string, details map[string]any, category EventCategory, eventType EventType, actionability Actionability, severity Severity, summary string, actions []NextAction) AttentionEvent {
	paneRef := attentionPaneRef(details)
	return annotateAttentionSignal(AttentionEvent{
		Ts:            attentionTimestamp(base.Timestamp).Format(time.RFC3339Nano),
		Session:       base.Session,
		Pane:          attentionPaneIndexFromDetails(paneRef, details),
		Category:      category,
		Type:          eventType,
		Source:        source,
		Actionability: actionability,
		Severity:      severity,
		Summary:       attentionSummary(base.Session, paneRef, summary),
		Details:       details,
		NextActions:   actions,
	})
}

func attentionFromWebhookEvent(event ntmevents.WebhookEvent) AttentionEvent {
	details := attentionDetailsFromStruct(event)
	paneRef := event.Pane
	if paneRef != "" {
		details["pane_ref"] = paneRef
	}
	base := ntmevents.BaseEvent{
		Type:      event.Type,
		Timestamp: event.Timestamp,
		Session:   event.Session,
	}

	switch event.Type {
	case ntmevents.WebhookSessionCreated:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategorySession, EventTypeSessionCreated, ActionabilityInteresting, SeverityInfo, "session created", []NextAction{attentionStatusNextAction("Inspect active sessions and panes")})
	case ntmevents.WebhookSessionEnded:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategorySession, EventTypeSessionDestroyed, ActionabilityInteresting, SeverityWarning, "session ended", nil)
	case ntmevents.WebhookAgentStarted:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentStarted, ActionabilityInteresting, SeverityInfo, attentionAgentSummary("agent started", event.Agent, details), nil)
	case ntmevents.WebhookAgentStopped:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentStopped, ActionabilityInteresting, SeverityInfo, attentionAgentSummary("agent stopped", event.Agent, details), nil)
	case ntmevents.WebhookAgentError, ntmevents.WebhookAgentCrashed:
		normalized := attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentError, ActionabilityActionRequired, SeverityError, attentionAgentSummary("agent error", event.Agent, details), attentionTailOrStatusActions(event.Session, paneRef, "Inspect the failing agent output"))
		normalized.DedupKey = agentErrorDedupKey(event.Session, paneRef, event.Agent)
		return normalized
	case ntmevents.WebhookAgentRestarted:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentRecovered, ActionabilityInteresting, SeverityInfo, attentionAgentSummary("agent restarted", event.Agent, details), nil)
	case ntmevents.WebhookAgentIdle:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, attentionAgentSummary("agent became idle", event.Agent, details), nil)
	case ntmevents.WebhookAgentBusy:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityBackground, SeverityInfo, attentionAgentSummary("agent became busy", event.Agent, details), nil)
	case ntmevents.WebhookAgentRateLimit:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, attentionAgentSummary("agent hit a rate limit", event.Agent, details), attentionTailOrStatusActions(event.Session, paneRef, "Inspect the rate-limited agent output"))
	case ntmevents.WebhookAgentCompleted:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAgent, EventTypeAgentStateChange, ActionabilityInteresting, SeverityInfo, attentionAgentSummary("agent completed work", event.Agent, details), nil)
	case ntmevents.WebhookRotationNeeded:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAlert, EventTypeAlertAttentionRequired, ActionabilityActionRequired, SeverityWarning, "agent rotation needed", attentionContextActions(event.Session, "Inspect context pressure before rotating the agent"))
	case ntmevents.WebhookHealthDegraded:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityWarning, "system health degraded", []NextAction{attentionStatusNextAction("Inspect the current robot state")})
	case ntmevents.WebhookBeadAssigned:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryBead, EventTypeBeadUpdated, ActionabilityInteresting, SeverityInfo, "bead assigned", attentionBeadActions(attentionBeadID(details), "Inspect bead details"))
	case ntmevents.WebhookBeadCompleted:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryBead, EventTypeBeadClosed, ActionabilityInteresting, SeverityInfo, "bead completed", attentionBeadActions(attentionBeadID(details), "Inspect bead details"))
	case ntmevents.WebhookBeadFailed:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategoryAlert, EventTypeAlertWarning, ActionabilityActionRequired, SeverityError, "bead failed", attentionBeadActions(attentionBeadID(details), "Inspect the failed bead"))
	default:
		return attentionFromBusStruct(base, "event_bus.webhook", details, EventCategorySystem, EventTypeSystemHealthChange, ActionabilityBackground, SeverityInfo, attentionHumanize(event.Type), nil)
	}
}

func attentionPaneIndex(raw string) int {
	pane := strings.TrimSpace(raw)
	if pane == "" || strings.HasPrefix(pane, "%") {
		return 0
	}
	if dot := strings.LastIndex(pane, "."); dot >= 0 {
		pane = pane[dot+1:]
	}
	idx, err := strconv.Atoi(pane)
	if err != nil || idx < 0 {
		return 0
	}
	return idx
}

func attentionPaneIndexFromDetails(paneRef string, details map[string]any) int {
	// Physical tmux %IDs identify incarnations, not positions. Keep that ID in
	// pane_ref but obtain the public pane index from the producer's metadata.
	for _, source := range []map[string]any{details, attentionNestedDetails(details)} {
		if raw, ok := source["pane_index"]; ok {
			value := fmt.Sprint(raw)
			if index, err := strconv.Atoi(value); err == nil && index >= 0 {
				return index
			}
		}
	}
	return attentionPaneIndex(paneRef)
}

func attentionNestedDetails(details map[string]any) map[string]any {
	nested, _ := details["details"].(map[string]any)
	return nested
}

func attentionSummary(session, pane, action string) string {
	switch {
	case session != "" && pane != "":
		return fmt.Sprintf("%s in %s pane %s", action, session, pane)
	case session != "":
		return fmt.Sprintf("%s in %s", action, session)
	default:
		return action
	}
}

func attentionTimestamp(ts time.Time) time.Time {
	if ts.IsZero() {
		return time.Now().UTC()
	}
	return ts.UTC()
}

func attentionHumanize(raw string) string {
	return strings.ReplaceAll(strings.ReplaceAll(raw, "_", " "), ".", " ")
}

func attentionPaneRef(details map[string]any) string {
	if details == nil {
		return ""
	}
	for _, key := range []string{"pane_ref", "pane_id", "pane", "pane_index"} {
		value, ok := details[key]
		if !ok {
			continue
		}
		var normalized string
		switch v := value.(type) {
		case string:
			normalized = strings.TrimSpace(v)
		case int:
			normalized = strconv.Itoa(v)
		case int32:
			normalized = strconv.Itoa(int(v))
		case int64:
			normalized = strconv.FormatInt(v, 10)
		case float64:
			normalized = strconv.Itoa(int(v))
		}
		if normalized != "" {
			return normalized
		}
	}
	return ""
}

func attentionAgentSummary(prefix, fallback string, details map[string]any) string {
	for _, key := range []string{"agent_id", "agent_name", "agent"} {
		if value, ok := details[key]; ok {
			if label := strings.TrimSpace(fmt.Sprint(value)); label != "" && label != "<nil>" {
				return fmt.Sprintf("%s for %s", prefix, label)
			}
		}
	}
	if label := strings.TrimSpace(fallback); label != "" {
		return fmt.Sprintf("%s for %s", prefix, label)
	}
	return prefix
}

func annotateAttentionSignal(event AttentionEvent) AttentionEvent {
	signal, reason, metadata := deriveAttentionSignal(event)
	if signal == "" {
		return event
	}
	event = applyAttentionSignalPolicy(event, signal)
	if event.Details == nil {
		event.Details = map[string]any{}
	} else {
		event.Details = cloneAnyMap(event.Details)
	}
	event.Details["signal"] = signal
	event.Details["signal_reason"] = reason
	for key, value := range metadata {
		if _, exists := event.Details[key]; !exists {
			event.Details[key] = value
		}
	}
	return event
}

func applyAttentionSignalPolicy(event AttentionEvent, signal string) AttentionEvent {
	switch signal {
	case attentionSignalSessionChanged:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityInteresting)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityInfo)
		if len(event.NextActions) == 0 {
			event.NextActions = []NextAction{attentionStatusNextAction("Inspect the updated session state")}
		}
	case attentionSignalPaneChanged:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityInteresting)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityInfo)
		if len(event.NextActions) == 0 {
			event.NextActions = []NextAction{attentionStatusNextAction("Inspect the updated pane layout")}
		}
	case attentionSignalAgentStateChanged:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityInteresting)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityInfo)
		if len(event.NextActions) == 0 {
			event.NextActions = []NextAction{attentionStatusNextAction("Inspect the updated agent state")}
		}
	case attentionSignalStalled:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityActionRequired)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityWarning)
		if len(event.NextActions) == 0 {
			event.NextActions = attentionContextActions(event.Session, "Inspect context pressure for the stalled agent")
		}
	case attentionSignalContextHot:
		event.Actionability = maxAttentionActionability(event.Actionability, attentionContextHotActionability(event))
		event.Severity = maxAttentionSeverity(event.Severity, SeverityWarning)
		if len(event.NextActions) == 0 {
			event.NextActions = attentionContextActions(event.Session, "Inspect context pressure before the agent stalls")
		}
	case attentionSignalRateLimited:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityActionRequired)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityWarning)
		if len(event.NextActions) == 0 {
			event.NextActions = attentionTailOrStatusActions(event.Session, attentionEventPaneRef(event), "Inspect the rate-limited agent output")
		}
	case attentionSignalAlertRaised:
		event.Actionability = maxAttentionActionability(event.Actionability, attentionAlertActionability(event))
		event.Severity = maxAttentionSeverity(event.Severity, SeverityInfo)
		if len(event.NextActions) == 0 {
			event.NextActions = []NextAction{attentionStatusNextAction("Inspect the active alerts")}
		}
	case attentionSignalReservationConflict:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityActionRequired)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityWarning)
		if len(event.NextActions) == 0 {
			event.NextActions = attentionReservationConflictActions(event.Session, event.Details, "Inspect the conflicting reservation state")
		}
	case attentionSignalFileConflict:
		event.Actionability = maxAttentionActionability(event.Actionability, ActionabilityActionRequired)
		event.Severity = maxAttentionSeverity(event.Severity, SeverityWarning)
		if len(event.NextActions) == 0 {
			event.NextActions = attentionConflictActions(event.Session, attentionConflictPath(event), "Compare conflicting file edits")
		}
	}
	return event
}

func deriveAttentionSignal(event AttentionEvent) (string, string, map[string]any) {
	switch event.Type {
	case EventTypeSessionCreated, EventTypeSessionDestroyed, EventTypeSessionAttached, EventTypeSessionDetached:
		return attentionSignalSessionChanged, "session lifecycle changed", nil
	case EventTypePaneCreated, EventTypePaneDestroyed, EventTypePaneResized:
		return attentionSignalPaneChanged, "pane lifecycle or geometry changed", nil
	case EventTypeAgentStarted, EventTypeAgentStopped, EventTypeAgentStateChange, EventTypeAgentRecovered, EventTypeAgentCompacted:
		return attentionSignalAgentStateChanged, "agent lifecycle or state changed", nil
	case EventTypeAgentStalled:
		return attentionSignalStalled, fmt.Sprintf("agent exceeded the %ds stall heuristic", int(DefaultStallThreshold/time.Second)), map[string]any{
			"signal_threshold_seconds":   int(DefaultStallThreshold / time.Second),
			"signal_threshold_rationale": "stalling is inferred with the activity classifier's default 30s heuristic",
		}
	case EventTypeAlertAttentionRequired, EventTypeAlertWarning, EventTypeAlertInfo:
		if isContextHotAttentionEvent(event) {
			usage := attentionFloatDetail(event.Details, "usage_percent")
			reason := fmt.Sprintf("context usage %.1f%% crossed the operator warning heuristic", usage)
			if usage >= attentionContextHotActionThreshold {
				reason = fmt.Sprintf("context usage %.1f%% is at or above the %.0f%% action threshold", usage, attentionContextHotActionThreshold)
			}
			return attentionSignalContextHot, reason, map[string]any{
				"signal_threshold_percent":   attentionContextHotActionThreshold,
				"signal_threshold_rationale": "context warnings stay interesting below 90% usage and become action_required at 90%",
			}
		}
		if isRateLimitedAttentionEvent(event) {
			return attentionSignalRateLimited, "matched explicit rate-limit telemetry or rate-limit text", map[string]any{
				"signal_threshold_rationale": "rate-limit signals come from explicit webhook/events or known rate-limit text patterns",
			}
		}
		return attentionSignalAlertRaised, "alert emitted by ntm monitoring", nil
	case EventTypeFileConflict:
		return deriveConflictSignal(event)
	default:
		return "", "", nil
	}
}

func deriveConflictSignal(event AttentionEvent) (string, string, map[string]any) {
	if isReservationConflictAttentionEvent(event) {
		holders := attentionStringSliceDetail(event.Details, "holders")
		path := attentionConflictPath(event)
		reason := "active reservation holders blocked another reservation request"
		if len(holders) > 0 && path != "" {
			reason = fmt.Sprintf("%d active holder(s) blocked a reservation on %s", len(holders), path)
		}
		return attentionSignalReservationConflict, reason, map[string]any{
			"conflict_holder_count": len(holders),
			"conflict_kind":         "reservation",
		}
	}
	if isFileConflictAttentionEvent(event) {
		agents := attentionStringSliceDetail(event.Details, "agents")
		path := attentionConflictPath(event)
		reason := "multiple agents touched the same file"
		if len(agents) > 0 && path != "" {
			reason = fmt.Sprintf("%d agent(s) touched %s", len(agents), path)
		}
		return attentionSignalFileConflict, reason, map[string]any{
			"conflict_agent_count": len(agents),
			"conflict_kind":        "file",
		}
	}
	return "", "", nil
}

func isContextHotAttentionEvent(event AttentionEvent) bool {
	return event.Source == contextPressureAttentionSource
}

func isRateLimitedAttentionEvent(event AttentionEvent) bool {
	values := []string{
		event.Summary,
		event.Source,
		attentionStringDetail(event.Details, "alert_type"),
		attentionStringDetail(event.Details, "error_type"),
		attentionStringDetail(event.Details, "message"),
		attentionStringDetail(event.Details, "reason"),
		attentionStringDetail(event.Details, "status"),
	}
	for _, value := range values {
		lower := strings.ToLower(strings.TrimSpace(value))
		if lower == "" {
			continue
		}
		if strings.Contains(lower, "rate limit") ||
			strings.Contains(lower, "rate_limit") ||
			strings.Contains(lower, "rate-limit") ||
			strings.Contains(lower, "ratelimit") ||
			strings.Contains(lower, "too many requests") ||
			strings.Contains(lower, "quota exceeded") ||
			strings.Contains(lower, "429") {
			return true
		}
	}
	return false
}

// Conflicts reach the feed as work-coordination problems from the projection
// refresh (normalizedCoordinationProblemEvent); its reason code is the
// classifier. The source and detail shapes these predicates used to look for
// (watcher.file_reservation, tracker.conflicts, requestor_agent) had no
// producer, so a live reservation conflict never satisfied --robot-wait
// --condition=reservation_conflict (bd-13qsw).
func isReservationConflictAttentionEvent(event AttentionEvent) bool {
	return event.ReasonCode == string(adapters.ReasonCoordinationReservationConflict)
}

func isFileConflictAttentionEvent(event AttentionEvent) bool {
	return event.ReasonCode == string(adapters.ReasonCoordinationFileConflict)
}

func attentionStringDetail(details map[string]any, key string) string {
	if details == nil {
		return ""
	}
	value, ok := details[key]
	if !ok {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func attentionStringSliceDetail(details map[string]any, key string) []string {
	if details == nil {
		return nil
	}
	value, ok := details[key]
	if !ok {
		return nil
	}
	switch v := value.(type) {
	case []string:
		return compactStringSlice(v)
	case []any:
		items := make([]string, 0, len(v))
		for _, item := range v {
			label := strings.TrimSpace(fmt.Sprint(item))
			if label != "" && label != "<nil>" {
				items = append(items, label)
			}
		}
		return items
	case []int:
		items := make([]string, 0, len(v))
		for _, item := range v {
			items = append(items, strconv.Itoa(item))
		}
		return items
	}
	return nil
}

func attentionFloatDetail(details map[string]any, key string) float64 {
	if details == nil {
		return 0
	}
	value, ok := details[key]
	if !ok {
		return 0
	}
	switch v := value.(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int32:
		return float64(v)
	case int64:
		return float64(v)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err == nil {
			return parsed
		}
	}
	return 0
}

func attentionBoolDetail(details map[string]any, key string) bool {
	if details == nil {
		return false
	}
	value, ok := details[key]
	if !ok {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		normalized := strings.TrimSpace(strings.ToLower(v))
		return normalized == "true" || normalized == "1" || normalized == "yes"
	case int:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case float64:
		return v != 0
	}
	return false
}

func attentionEventHasVisibilityOverride(event AttentionEvent) bool {
	return attentionBoolDetail(event.Details, attentionDetailPinned) ||
		attentionStringDetail(event.Details, attentionDetailOverridePriority) != ""
}

func attentionEventHiddenReason(event AttentionEvent) string {
	if attentionEventHasVisibilityOverride(event) {
		return ""
	}
	return attentionStringDetail(event.Details, attentionDetailHiddenReason)
}

func filterVisibleAttentionEvents(events []AttentionEvent) []AttentionEvent {
	filtered := make([]AttentionEvent, 0, len(events))
	for _, event := range events {
		if attentionEventHiddenReason(event) != "" {
			continue
		}
		filtered = append(filtered, event)
	}
	return filtered
}

func attentionContextHotActionability(event AttentionEvent) Actionability {
	if attentionFloatDetail(event.Details, "usage_percent") >= attentionContextHotActionThreshold {
		return ActionabilityActionRequired
	}
	return ActionabilityInteresting
}

func attentionAlertActionability(event AttentionEvent) Actionability {
	if event.Severity == SeverityDebug || event.Severity == SeverityInfo {
		return ActionabilityInteresting
	}
	return ActionabilityActionRequired
}

func attentionEventPaneRef(event AttentionEvent) string {
	if paneRef := attentionPaneRef(event.Details); paneRef != "" {
		return paneRef
	}
	if paneRef := strings.TrimSpace(event.paneRef); paneRef != "" {
		return paneRef
	}
	if event.Pane > 0 {
		return strconv.Itoa(event.Pane)
	}
	return ""
}

func maxAttentionActionability(current, required Actionability) Actionability {
	if attentionActionabilityRank(current) >= attentionActionabilityRank(required) {
		return current
	}
	return required
}

func attentionActionabilityRank(level Actionability) int {
	switch level {
	case ActionabilityActionRequired:
		return 2
	case ActionabilityInteresting:
		return 1
	default:
		return 0
	}
}

func maxAttentionSeverity(current, required Severity) Severity {
	if attentionSeverityRank(current) >= attentionSeverityRank(required) {
		return current
	}
	return required
}

func attentionSeverityRank(level Severity) int {
	switch level {
	case SeverityCritical:
		return 4
	case SeverityError:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

// attentionConflictActions builds NextActions for file conflict events.
// path is currently unused (robot-diff takes only a session) but kept in the
// signature so callers remain ready when per-file diff filtering is added.
func attentionConflictActions(session, path, reason string) []NextAction { //nolint:unparam
	if session == "" {
		return []NextAction{attentionStatusNextAction(reason)}
	}
	return []NextAction{{
		Action: "robot-diff",
		Args:   fmt.Sprintf("--robot-diff=%s", session),
		Reason: reason,
	}}
}

func attentionReservationConflictActions(session string, details map[string]any, reason string) []NextAction {
	actions := []NextAction{attentionStatusNextAction(reason)}
	if agentName := attentionReservationConflictAgent(details); agentName != "" {
		actions = append(actions, NextAction{
			Action: "robot-inspect-coordination",
			Args:   fmt.Sprintf("--robot-inspect-coordination=%s", agentName),
			Reason: "Inspect the agent coordination state behind the reservation conflict",
		})
	}
	if session != "" {
		actions = append(actions, attentionConflictActions(session, attentionStringDetail(details, "path"), "Inspect related session activity")...)
	}
	return actions
}

func attentionMailCheckActions(projectKey, agentName, threadID string, unreadOnly bool, reason string) []NextAction {
	projectKey = strings.TrimSpace(projectKey)
	if projectKey == "" {
		return []NextAction{attentionStatusNextAction(reason)}
	}

	args := []string{
		"--robot-mail-check",
		fmt.Sprintf("--mail-project=%s", attentionCommandArgValue(projectKey)),
	}
	if unreadOnly {
		args = append(args, "--mail-status=unread")
	}
	if agentName = strings.TrimSpace(agentName); agentName != "" {
		args = append(args, fmt.Sprintf("--mail-agent=%s", attentionCommandArgValue(agentName)))
	}
	if threadID = strings.TrimSpace(threadID); threadID != "" {
		args = append(args, fmt.Sprintf("--thread=%s", attentionCommandArgValue(threadID)))
	}

	return []NextAction{{
		Action: "robot-mail-check",
		Args:   strings.Join(args, " "),
		Reason: reason,
	}}
}

func attentionCommandArgValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return `""`
	}
	if strings.ContainsAny(value, " \t\n\"'") {
		return strconv.Quote(value)
	}
	return value
}

func attentionReservationConflictAgent(details map[string]any) string {
	if agentName := attentionStringDetail(details, "requestor_agent"); agentName != "" {
		return agentName
	}
	holders := attentionStringSliceDetail(details, "holders")
	if len(holders) > 0 {
		return holders[0]
	}
	return ""
}

func attentionConflictPath(event AttentionEvent) string {
	for _, key := range []string{"path", "file", "pattern", "path_pattern"} {
		if value := attentionStringDetail(event.Details, key); value != "" {
			return value
		}
	}
	return ""
}

func compactStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		label := strings.TrimSpace(value)
		if label != "" {
			out = append(out, label)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func attentionStatusNextAction(reason string) NextAction {
	return NextAction{
		Action: "robot-status",
		Args:   "--robot-status",
		Reason: reason,
	}
}

func actuationNextActions(session string, targets []string, reason string) []NextAction {
	if paneRef := actuationPaneRef(targets); paneRef != "" {
		return attentionTailOrStatusActions(session, paneRef, reason)
	}
	return []NextAction{attentionStatusNextAction(reason)}
}

func actuationPaneRef(targets []string) string {
	if len(targets) != 1 {
		return ""
	}
	return strings.TrimSpace(targets[0])
}

func actuationTargetRef(session string, targets []string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return ""
	}
	if paneRef := actuationPaneRef(targets); paneRef != "" {
		return fmt.Sprintf("session:%s:%s", session, paneRef)
	}
	if len(targets) > 0 {
		return fmt.Sprintf("session:%s:multi", session)
	}
	return fmt.Sprintf("session:%s", session)
}

func actuationTargetRefs(session string, targets []string) []string {
	if strings.TrimSpace(session) == "" || len(targets) == 0 {
		return nil
	}
	refs := make([]string, 0, len(targets))
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		refs = append(refs, fmt.Sprintf("session:%s:%s", session, target))
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

func cloneAnyMapSlice(values []map[string]any) []map[string]any {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]map[string]any, 0, len(values))
	for _, value := range values {
		cloned = append(cloned, cloneAnyMap(value))
	}
	return cloned
}

func attentionContextActions(session, reason string) []NextAction {
	if session == "" {
		return []NextAction{attentionStatusNextAction(reason)}
	}
	return []NextAction{{
		Action: "robot-context",
		Args:   fmt.Sprintf("--robot-context=%s", session),
		Reason: reason,
	}}
}

func attentionTailOrStatusActions(session, paneRef, reason string) []NextAction {
	if session == "" {
		return []NextAction{attentionStatusNextAction(reason)}
	}
	if _, err := tmux.ParsePaneSelector(paneRef); err != nil {
		return []NextAction{attentionStatusNextAction(reason)}
	}
	return []NextAction{{
		Action: "robot-tail",
		Args:   fmt.Sprintf("--robot-tail=%s --panes=%s --lines=50", session, paneRef),
		Reason: reason,
	}}
}

func attentionBeadActions(beadID, reason string) []NextAction {
	if beadID == "" {
		return nil
	}
	return []NextAction{{
		Action: "robot-bead-show",
		Args:   fmt.Sprintf("--robot-bead-show=%s", beadID),
		Reason: reason,
	}}
}

func attentionBeadID(details map[string]any) string {
	if details == nil {
		return ""
	}
	for _, key := range []string{"bead_id", "bead", "id"} {
		if value, ok := details[key]; ok {
			if label := strings.TrimSpace(fmt.Sprint(value)); label != "" && label != "<nil>" {
				return label
			}
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// NOTE: buildSnapshotAttentionSummary is defined in robot.go (br-slg9g)

// NOTE: EventsOptions, filterEventsForRobot, and toStringSetForEvents are
// defined in events.go (br-kpvhy: --robot-events command implementation)

// =============================================================================
// Store-backed Operations (bd-j9jo3.4.1)
// =============================================================================

// syncCursorFromStore initializes the cursor allocator from durable storage.
func (f *AttentionFeed) syncCursorFromStore() {
	if f.store == nil {
		return
	}

	latestCursor, err := f.store.GetLatestEventCursor()
	if err == nil && latestCursor > 0 {
		f.cursor.AdvanceTo(latestCursor)
	}
}

// replayFromStore reads events from SQLite with cursor expiration handling.
func (f *AttentionFeed) replayFromStore(sinceCursor int64, limit int) ([]AttentionEvent, int64, error) {
	var (
		window       state.AttentionReplayWindow
		storedEvents []state.StoredAttentionEvent
		err          error
		atomicPage   bool
	)
	type streamPageStore interface {
		ReadAttentionStreamPage(int64, int) (state.AttentionReplayWindow, []state.StoredAttentionEvent, error)
	}
	if store, ok := f.store.(streamPageStore); ok {
		window, storedEvents, err = store.ReadAttentionStreamPage(sinceCursor, limit)
		atomicPage = true
	}
	if !atomicPage {
		window, err = f.store.GetAttentionReplayWindow()
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read attention replay from store: %w", err)
	}

	// Handle cursor=-1 (start from now)
	if sinceCursor == -1 {
		return []AttentionEvent{}, window.NewestCursor, nil
	}

	if limit <= 0 {
		limit = 100
	}

	// Check cursor expiration
	if window.CursorExpired(sinceCursor) {
		earliest := window.OldestCursor
		if window.EventCount == 0 {
			earliest = window.NewestCursor
		}
		return nil, 0, &CursorExpiredError{
			RequestedCursor: sinceCursor,
			EarliestCursor:  earliest,
			RetentionPeriod: f.config.RetentionPeriod,
		}
	}

	if !atomicPage {
		storedEvents, err = f.store.GetAttentionEventsSince(sinceCursor, limit)
		if err != nil {
			return nil, 0, fmt.Errorf("replay attention events from store: %w", err)
		}
	}
	events, err := f.hydrateStoredAttentionEvents(storedEvents)
	if err != nil {
		return nil, 0, err
	}
	// SQLite provides an atomic page. Other store implementations may still
	// read metadata and rows separately, so never report a head below a row
	// just read. The allocator is not evidence of durable replay progress.
	return events, maxStoredAttentionCursor(storedEvents, window.NewestCursor), nil
}

// hydrateStoredAttentionEvents requires operator state for authoritative replay.
// A missing state row means "new". A failed lookup cannot establish that.
func (f *AttentionFeed) hydrateStoredAttentionEvents(storedEvents []state.StoredAttentionEvent) ([]AttentionEvent, error) {
	if len(storedEvents) == 0 {
		return []AttentionEvent{}, nil
	}
	cursors := make([]int64, len(storedEvents))
	for i, stored := range storedEvents {
		cursors[i] = stored.Cursor
	}
	itemStates, err := f.store.GetAttentionItemStatesForCursors(cursors)
	if err != nil {
		return nil, fmt.Errorf("load attention operator state for replay: %w", err)
	}

	events := make([]AttentionEvent, 0, len(storedEvents))
	for _, stored := range storedEvents {
		if itemState, ok := itemStates[stored.Cursor]; ok {
			events = append(events, AnnotateStoredAttentionEvent(stored, &itemState))
		} else {
			events = append(events, AnnotateStoredAttentionEvent(stored, nil))
		}
	}
	return events, nil
}

// HydrateEvent clones and annotates a single attention event with its durable
// operator state (muted/snoozed/pinned/resurfaced) when a store is attached.
func (f *AttentionFeed) HydrateEvent(event AttentionEvent) AttentionEvent {
	if f == nil || f.store == nil {
		return event
	}
	hydrated := f.hydrateReplayEvents([]AttentionEvent{cloneAttentionEvent(event)})
	if len(hydrated) == 0 {
		return event
	}
	return hydrated[0]
}

func (f *AttentionFeed) hydrateReplayEvents(events []AttentionEvent) []AttentionEvent {
	if f.store == nil || len(events) == 0 {
		return events
	}

	cursors := make([]int64, 0, len(events))
	for _, event := range events {
		if event.Cursor > 0 {
			cursors = append(cursors, event.Cursor)
		}
	}

	itemStates := map[int64]state.AttentionItemState{}
	if len(cursors) > 0 {
		if loaded, err := f.store.GetAttentionItemStatesForCursors(cursors); err == nil {
			itemStates = loaded
		}
	}

	hydrated := make([]AttentionEvent, 0, len(events))
	for _, event := range events {
		itemKey := attentionItemKeyForReplayEvent(event)
		if itemState, ok := itemStates[event.Cursor]; ok {
			itemStateCopy := itemState
			event = annotateAttentionOperatorState(event, itemKey, &itemStateCopy)
		} else {
			event = annotateAttentionOperatorState(event, itemKey, nil)
		}
		hydrated = append(hydrated, event)
	}
	return hydrated
}

func mergeStoredAttentionEvents(groups ...[]state.StoredAttentionEvent) []state.StoredAttentionEvent {
	byCursor := make(map[int64]state.StoredAttentionEvent)
	for _, group := range groups {
		for _, event := range group {
			byCursor[event.Cursor] = event
		}
	}
	cursors := make([]int64, 0, len(byCursor))
	for cursor := range byCursor {
		cursors = append(cursors, cursor)
	}
	sort.Slice(cursors, func(i, j int) bool {
		return cursors[i] < cursors[j]
	})
	merged := make([]state.StoredAttentionEvent, 0, len(cursors))
	for _, cursor := range cursors {
		merged = append(merged, byCursor[cursor])
	}
	return merged
}

func filterStoredAttentionEventsByTimeRange(events []state.StoredAttentionEvent, start, end time.Time) []state.StoredAttentionEvent {
	start = start.UTC()
	end = end.UTC()
	filtered := make([]state.StoredAttentionEvent, 0, len(events))
	for _, event := range events {
		ts := event.Ts.UTC()
		if ts.Before(start) || ts.After(end) {
			continue
		}
		filtered = append(filtered, event)
	}
	return filtered
}

func maxStoredAttentionCursor(events []state.StoredAttentionEvent, fallback int64) int64 {
	if len(events) == 0 {
		return fallback
	}
	return maxCursor(events[len(events)-1].Cursor, fallback)
}

// storeBackedStats returns journal stats from durable storage.
func (f *AttentionFeed) storeBackedStats() (JournalStats, error) {
	window, err := f.store.GetAttentionReplayWindow()
	if err != nil {
		return JournalStats{}, err
	}

	latestCursor := window.NewestCursor
	if latestCursor > f.cursor.Current() {
		f.cursor.AdvanceTo(latestCursor)
	}

	stats := f.journal.Stats()
	stats.Size = f.config.JournalSize
	stats.Count = window.EventCount
	stats.OldestCursor = window.OldestCursor
	stats.NewestCursor = maxCursor(latestCursor, f.cursor.Current())
	if window.LastEventAt != nil && (stats.LastEventTime == nil || window.LastEventAt.After(*stats.LastEventTime)) {
		ts := window.LastEventAt.UTC()
		stats.LastEventTime = &ts
	}
	stats.RetentionPeriod = f.config.RetentionPeriod

	if tailStart := f.ephemeralFromCursor.Load(); tailStart > 0 {
		tailCount, tailOldest, tailNewest := f.journal.RangeStats(tailStart)
		stats.Count += tailCount
		if stats.OldestCursor == 0 && tailCount > 0 {
			stats.OldestCursor = tailOldest
		}
		stats.NewestCursor = maxCursor(stats.NewestCursor, tailNewest)
	}

	return stats, nil
}

func maxCursor(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// attentionEventToStored converts an AttentionEvent to StoredAttentionEvent for persistence.
func attentionEventToStored(event AttentionEvent, retention time.Duration) state.StoredAttentionEvent {
	ts := parseAttentionEventTime(event.Ts)
	var expiresAt *time.Time
	if retention > 0 {
		expiry := ts.Add(retention)
		expiresAt = &expiry
	}

	// A physical pane reference does not encode its index. Persist an explicitly
	// supplied nonzero index alongside it so replay preserves the live envelope.
	if event.Pane > 0 && strings.HasPrefix(attentionEventPaneRef(event), "%") {
		event.Details = cloneAnyMap(event.Details)
		if event.Details == nil {
			event.Details = make(map[string]any)
		}
		event.Details["pane_index"] = event.Pane
	}
	var details string
	if len(event.Details) > 0 {
		if raw, err := json.Marshal(event.Details); err == nil {
			details = string(raw)
		}
	}

	var nextActions string
	if len(event.NextActions) > 0 {
		if raw, err := json.Marshal(event.NextActions); err == nil {
			nextActions = string(raw)
		}
	}

	stored := state.StoredAttentionEvent{
		Ts:            ts,
		SessionName:   event.Session,
		Category:      string(event.Category),
		EventType:     string(event.Type),
		Source:        event.Source,
		Actionability: state.Actionability(event.Actionability),
		Severity:      state.Severity(event.Severity),
		ReasonCode:    event.ReasonCode,
		Summary:       event.Summary,
		Details:       details,
		NextActions:   nextActions,
		DedupKey:      event.DedupKey,
		DedupCount:    1,
		ExpiresAt:     expiresAt,
	}
	if paneRef := attentionEventPaneRef(event); paneRef != "" {
		stored.Pane = paneRef
	}
	return stored
}

// attentionEventFromStored converts a StoredAttentionEvent back to AttentionEvent.
func attentionEventFromStored(event state.StoredAttentionEvent) AttentionEvent {
	result := AttentionEvent{
		Cursor:        event.Cursor,
		Ts:            event.Ts.UTC().Format(time.RFC3339Nano),
		Session:       event.SessionName,
		Category:      EventCategory(event.Category),
		Type:          EventType(event.EventType),
		Source:        event.Source,
		Actionability: Actionability(event.Actionability),
		Severity:      Severity(event.Severity),
		ReasonCode:    event.ReasonCode,
		Summary:       event.Summary,
		NextActions:   []NextAction{},
		DedupKey:      event.DedupKey,
	}
	if event.Details != "" {
		if details, err := decodeAttentionDetails([]byte(event.Details)); err == nil {
			result.Details = details
		}
	}
	if trimmedPane := strings.TrimSpace(event.Pane); trimmedPane != "" {
		result.paneRef = trimmedPane
		result.Pane = attentionPaneIndexFromDetails(trimmedPane, result.Details)
	}
	if event.NextActions != "" {
		var actions []NextAction
		if err := json.Unmarshal([]byte(event.NextActions), &actions); err == nil {
			result.NextActions = sanitizeNextActions(actions)
		}
	}
	return result
}

// parseAttentionEventTime parses the timestamp from an attention event.
func parseAttentionEventTime(ts string) time.Time {
	if ts == "" {
		return time.Now().UTC()
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}
