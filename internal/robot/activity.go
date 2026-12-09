// Package robot provides machine-readable output for AI agents and automation.
// activity.go implements output velocity tracking for agent activity detection.
package robot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// liveThinkingWindowLines is the number of trailing lines from a pane
// capture that are considered the "live" view for thinking-pattern
// evaluation. CategoryThinking matches outside this window are treated
// as historical scrollback and ignored. 15 lines is large enough to
// contain the full codex spinner frame (bullet + progress + chevron +
// context bar) even when the pane is rendering multi-line content, but
// small enough that a 1-hour-old "• Working" bullet from a completed
// tool call cannot mask the agent's current idle state.
const liveThinkingWindowLines = 15

// WatermarkStore is the interface for persisting velocity baselines across restarts.
type WatermarkStore interface {
	GetWatermark(watermarkType, scope string) (*state.OutputWatermark, error)
	SetWatermark(wm *state.OutputWatermark) error
}

// WatermarkTypeVelocity is the watermark type used for velocity tracker baselines.
const WatermarkTypeVelocity = "velocity"

// WatermarkTypeActivityState is the watermark type that records when a pane
// entered the activity state it is currently in. A StateClassifier is
// per-process state, so a one-shot `ntm activity` always reported a state that
// had "just" started; the watermark is what makes state age survive separate
// invocations.
const WatermarkTypeActivityState = "activity_state"

// ObserveActivityState reconciles one classified pane state against its durable
// watermark and returns the time that state was first observed.
//
// scope must identify a single pane LIFETIME — session, tmux pane ID, and the
// pane's PID — so a recycled tmux pane ID cannot inherit the age of whatever
// ran there before.
//
// A nil store degrades to the observation time. Store errors are returned so a
// caller can fall back to its in-process classifier result instead of failing
// an otherwise healthy query; the returned time is always usable.
func ObserveActivityState(store WatermarkStore, scope string, activityState AgentState, observedAt time.Time) (time.Time, error) {
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	observedAt = observedAt.UTC()
	if store == nil {
		return observedAt, nil
	}

	previous, err := store.GetWatermark(WatermarkTypeActivityState, scope)
	if err != nil {
		return observedAt, err
	}
	// Same state as last time, with a watermark that is not in the future:
	// keep the original entry time so duration grows across invocations.
	if previous != nil &&
		previous.Consumer == string(activityState) &&
		previous.LastTs != nil &&
		!previous.LastTs.After(observedAt) {
		return previous.LastTs.UTC(), nil
	}

	createdAt := observedAt
	if previous != nil && !previous.CreatedAt.IsZero() {
		createdAt = previous.CreatedAt
	}
	stateSince := observedAt
	if err := store.SetWatermark(&state.OutputWatermark{
		WatermarkType: WatermarkTypeActivityState,
		Scope:         scope,
		LastTs:        &stateSince,
		Consumer:      string(activityState),
		CreatedAt:     createdAt,
		UpdatedAt:     observedAt,
	}); err != nil {
		return observedAt, err
	}
	return stateSince, nil
}

// VelocitySample represents a single velocity measurement at a point in time.
type VelocitySample struct {
	Timestamp  time.Time `json:"timestamp"`
	CharsAdded int       `json:"chars_added"`
	Velocity   float64   `json:"velocity"` // chars/sec
}

// VelocityTracker tracks output velocity for a single pane.
// It maintains a sliding window of samples for smoothed velocity calculation.
// When a WatermarkStore is provided, baselines persist across NTM restarts.
type VelocityTracker struct {
	PaneID        string           `json:"pane_id"`
	Samples       []VelocitySample `json:"samples"`     // circular buffer, last N samples
	MaxSamples    int              `json:"max_samples"` // size of circular buffer
	LastCapture   string           `json:"-"`           // previous capture (not serialized)
	LastCaptureAt time.Time        `json:"last_capture_at"`
	lastOutputAt  time.Time        // most recent capture that added output; independent of sample retention
	hasCapture    bool             // distinguishes an observed empty pane from an unrestored baseline

	// Persistence (optional)
	store             WatermarkStore `json:"-"` // optional store for restart-safe baselines
	baselineHash      string         `json:"-"` // SHA256 of LastCapture for detecting buffer resets
	baselineRuneCount int            `json:"-"` // rune count of LastCapture at baseline (for restart)

	mu sync.Mutex
}

// VelocityTrackerOption configures a VelocityTracker.
type VelocityTrackerOption func(*VelocityTracker)

// WithWatermarkStore configures the tracker to persist baselines to the store.
// On initialization, it restores LastCaptureAt from the stored watermark.
// On each update, it persists the new baseline for restart safety.
func WithWatermarkStore(store WatermarkStore) VelocityTrackerOption {
	return func(vt *VelocityTracker) {
		vt.store = store
	}
}

// DefaultMaxSamples is the default number of samples to keep in the sliding window.
const DefaultMaxSamples = 10

// NewVelocityTracker creates a new velocity tracker for a pane.
func NewVelocityTracker(paneID string, opts ...VelocityTrackerOption) *VelocityTracker {
	vt := &VelocityTracker{
		PaneID:     paneID,
		Samples:    make([]VelocitySample, 0, DefaultMaxSamples),
		MaxSamples: DefaultMaxSamples,
	}
	for _, opt := range opts {
		opt(vt)
	}
	vt.restoreFromStore()
	return vt
}

// restoreFromStore loads the baseline from persistent storage if available.
// Called during construction; gracefully degrades if store unavailable or no prior data.
func (vt *VelocityTracker) restoreFromStore() {
	if vt.store == nil {
		return
	}

	wm, err := vt.store.GetWatermark(WatermarkTypeVelocity, vt.PaneID)
	if err != nil || wm == nil {
		// No prior baseline or store error - start fresh
		return
	}

	// Restore the timestamp, hash, and rune count (not the actual content - we can't recover that)
	if wm.LastTs != nil {
		vt.LastCaptureAt = *wm.LastTs
	}
	vt.baselineHash = wm.BaselineHash
	// BaselineCursor stores the rune count for restart-safe delta computation
	if wm.BaselineCursor != nil {
		vt.baselineRuneCount = int(*wm.BaselineCursor)
	}
}

// persistToStore saves the current baseline to persistent storage.
// Called after each update; best-effort (failures are silently ignored).
func (vt *VelocityTracker) persistToStore() {
	if vt.store == nil {
		return
	}

	now := time.Now()
	runeCount := int64(utf8.RuneCountInString(vt.LastCapture))
	var lastTs *time.Time
	if !vt.LastCaptureAt.IsZero() {
		ts := vt.LastCaptureAt
		lastTs = &ts
	}
	wm := &state.OutputWatermark{
		WatermarkType:  WatermarkTypeVelocity,
		Scope:          vt.PaneID,
		LastCursor:     0, // Not used for velocity tracking
		LastTs:         lastTs,
		BaselineCursor: &runeCount, // Store rune count for restart-safe delta
		BaselineHash:   vt.baselineHash,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// Best-effort persistence - don't block on errors
	_ = vt.store.SetWatermark(wm)
}

// computeContentHash returns a truncated SHA256 hash of the content.
// Used to detect buffer resets/shrinks across restarts.
func computeContentHash(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:8]) // 16 hex chars = 64 bits, sufficient for detection
}

// Update captures the current pane output and calculates velocity.
// It compares the new output to the previous capture to determine chars added.
// Returns the new sample and any error from capture.
func (vt *VelocityTracker) Update() (*VelocitySample, error) {
	// Capture current pane output BEFORE locking to avoid blocking readers
	// PaneID is immutable after creation, so safe to read without lock
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	output, err := tmux.DefaultClient.CaptureActivityFrameContext(ctx, vt.PaneID)
	if err != nil {
		return nil, err
	}
	return vt.UpdateWithOutput(output)
}

// UpdateWithOutput calculates velocity from pre-captured output.
// Use this when you've already captured the pane content externally.
func (vt *VelocityTracker) UpdateWithOutput(output string) (*VelocitySample, error) {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	now := time.Now()

	// Strip ANSI escape sequences before counting
	cleanOutput := status.StripANSI(output)
	currentHash := computeContentHash(cleanOutput)
	currentRunes := utf8.RuneCountInString(cleanOutput)

	// Determine previousRunes, accounting for restart and first-sample scenarios
	var previousRunes int
	var isBaselineEstablishment bool
	if !vt.hasCapture && vt.LastCapture == "" {
		// No in-memory LastCapture - either first sample ever or post-restart
		isBaselineEstablishment = true
		if vt.baselineHash != "" {
			// Post-restart: we have persisted baseline
			if currentHash == vt.baselineHash {
				// Content unchanged since last persist - use stored rune count
				previousRunes = vt.baselineRuneCount
			} else {
				// Buffer was reset/scrolled - treat as fresh baseline, no delta
				previousRunes = currentRunes
			}
		} else {
			// Truly first sample (no store or no prior data) - establish baseline, no delta
			previousRunes = currentRunes
		}
	} else {
		previousRunes = utf8.RuneCountInString(vt.LastCapture)
	}

	// A bounded capture can scroll while keeping the same size, or even
	// shrink when a long old line leaves the viewport. Count the new tail
	// after the overlap rather than treating net buffer growth as output.
	charsAdded := currentRunes - previousRunes
	if !isBaselineEstablishment {
		charsAdded = capturedOutputRunesAdded(vt.LastCapture, cleanOutput)
	}
	if charsAdded < 0 {
		charsAdded = 0
	}

	// Calculate velocity (chars/sec)
	var velocity float64
	if !vt.LastCaptureAt.IsZero() && !isBaselineEstablishment {
		// Don't compute velocity on first sample or across restart boundary
		elapsed := now.Sub(vt.LastCaptureAt).Seconds()
		if elapsed > 0 {
			velocity = float64(charsAdded) / elapsed
		}
	}

	sample := VelocitySample{
		Timestamp:  now,
		CharsAdded: charsAdded,
		Velocity:   velocity,
	}

	// Add sample to circular buffer
	vt.addSampleLocked(sample)
	if charsAdded > 0 {
		vt.lastOutputAt = now
	}

	// Update last capture state
	vt.LastCapture = cleanOutput
	vt.LastCaptureAt = now
	vt.hasCapture = true
	vt.baselineHash = currentHash
	vt.baselineRuneCount = currentRunes

	// Persist to store (best-effort)
	vt.persistToStore()

	return &sample, nil
}

// addSampleLocked adds a sample to the circular buffer.
// Must be called with mu held.
func (vt *VelocityTracker) addSampleLocked(sample VelocitySample) {
	if len(vt.Samples) >= vt.MaxSamples {
		// Remove oldest sample (shift left)
		copy(vt.Samples, vt.Samples[1:])
		vt.Samples = vt.Samples[:len(vt.Samples)-1]
	}
	vt.Samples = append(vt.Samples, sample)
}

// LastOutputAge returns the duration since the last output was added.
// Returns 0 if no captures have been made.
func (vt *VelocityTracker) LastOutputAge() time.Duration {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	return vt.lastOutputAgeLocked()
}

// lastOutputAgeLocked returns age without locking (caller must hold lock).
func (vt *VelocityTracker) lastOutputAgeLocked() time.Duration {
	if vt.LastCaptureAt.IsZero() {
		return 0
	}
	if !vt.lastOutputAt.IsZero() {
		return time.Since(vt.lastOutputAt)
	}

	// Find the last sample that had output
	for i := len(vt.Samples) - 1; i >= 0; i-- {
		if vt.Samples[i].CharsAdded > 0 {
			return time.Since(vt.Samples[i].Timestamp)
		}
	}

	// No output in any sample - return time since OLDEST sample
	// This approximates "how long we've been monitoring without seeing output"
	// Note: This is limited by MaxSamples buffer size
	if len(vt.Samples) > 0 {
		return time.Since(vt.Samples[0].Timestamp)
	}

	return time.Since(vt.LastCaptureAt)
}

// LastOutputTime returns the timestamp of the most recent output.
// Returns zero time if no output has been captured.
func (vt *VelocityTracker) LastOutputTime() time.Time {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if !vt.lastOutputAt.IsZero() {
		return vt.lastOutputAt
	}

	// Find the last sample that had output
	for i := len(vt.Samples) - 1; i >= 0; i-- {
		if vt.Samples[i].CharsAdded > 0 {
			return vt.Samples[i].Timestamp
		}
	}

	return time.Time{}
}

// VelocityManager manages velocity trackers for multiple panes.
type VelocityManager struct {
	trackers map[string]*VelocityTracker
	store    WatermarkStore // optional: passed to new trackers
	mu       sync.RWMutex
}

// VelocityManagerOption configures a VelocityManager.
type VelocityManagerOption func(*VelocityManager)

// =============================================================================
// Durable output-change sequence (#246)
// =============================================================================

// WatermarkTypeOutputSeq is the watermark type for the durable per-pane
// output-change sequence. For rows of this type the generic watermark
// columns are used as follows:
//
//	LastCursor   — the output sequence (advances by 1 per detected change)
//	BaselineHash — truncated SHA-256 of the last cleaned capture (private;
//	               never exposed to consumers)
//	Consumer     — the opaque epoch for this scope, minted when the row is
//	               first created; a new row (state DB reset/rebuild, pane
//	               scope recreation) mints a new epoch
//	LastTs       — when the sequence last advanced
const WatermarkTypeOutputSeq = "output_seq"

// OutputSequenceInfo is the privacy-preserving output-change signal exposed
// on activity/status surfaces. It proves an agent produced new terminal
// output since a prior observation without revealing pane content or a
// content digest.
//
// Contract:
//   - Sequence advances monotonically when NTM detects a real output change
//     for the scope, and stays stable across repeated observations that see
//     no change.
//   - Sequences are only comparable within the same Epoch. A new epoch means
//     the durable scope was recreated (state store reset, pane replacement);
//     consumers must discard prior sequence state instead of comparing.
//   - ChangedAt is when the sequence last advanced (RFC 3339); empty until
//     the first detected change in this epoch.
type OutputSequenceInfo struct {
	Epoch     string `json:"epoch"`
	Sequence  int64  `json:"sequence"`
	ChangedAt string `json:"changed_at,omitempty"`

	// advanced records whether THIS observation moved the sequence, i.e. the
	// pane tail differs from what the previous observer (possibly another
	// process) saw. Internal: it feeds the status classifier's output
	// evidence (#288) and is not part of the wire schema.
	advanced bool
}

// outputSeqScope builds the durable watermark scope for a pane. The tmux
// pane ID alone can alias across tmux server restarts, so the session name
// is included; residual aliasing at worst reports one spurious change
// (sequence advance), never a missed one.
func outputSeqScope(sessionName, paneID string) string {
	return sessionName + "|" + paneID
}

// newOutputEpoch mints an opaque epoch identifier.
func newOutputEpoch() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Fallback: a nanosecond timestamp still satisfies "changes when
		// the scope is recreated" with overwhelming probability.
		return strconv.FormatInt(time.Now().UTC().UnixNano(), 16)
	}
	return hex.EncodeToString(buf[:])
}

// advanceOutputSequence records one observation of a pane's cleaned content
// hash and returns the scope's current output sequence, advancing it when
// the content changed since the previous durable observation.
//
// The first observation for a scope establishes the baseline at sequence 0
// with a fresh epoch: creating a scope is not a detected change. A nil store
// returns (nil, nil) so callers degrade gracefully when no runtime
// projection store is configured.
//
// Concurrency: the read-modify-write is not transactional across processes.
// Two concurrent observers may collapse two rapid changes into one sequence
// advance; the sequence still never moves backward and never advances
// without a real change, which is the load-bearing half of the contract.
func advanceOutputSequence(store WatermarkStore, scope, contentHash string, observedAt time.Time) (*OutputSequenceInfo, error) {
	if store == nil {
		return nil, nil
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}

	wm, err := store.GetWatermark(WatermarkTypeOutputSeq, scope)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if wm == nil || wm.Consumer == "" {
		created := &state.OutputWatermark{
			WatermarkType: WatermarkTypeOutputSeq,
			Scope:         scope,
			LastCursor:    0,
			BaselineHash:  contentHash,
			Consumer:      newOutputEpoch(),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := store.SetWatermark(created); err != nil {
			return nil, err
		}
		return &OutputSequenceInfo{Epoch: created.Consumer, Sequence: 0}, nil
	}

	info := &OutputSequenceInfo{Epoch: wm.Consumer, Sequence: wm.LastCursor}
	if wm.LastTs != nil {
		info.ChangedAt = wm.LastTs.UTC().Format(time.RFC3339)
	}
	if wm.BaselineHash == contentHash {
		// No change: leave the row alone except for a coarse liveness touch.
		// UpdatedAt drives GC retention, so an alive-but-idle scope must
		// refresh it occasionally or a month of pure idleness would prune
		// the row and spuriously rotate the epoch. Once per day bounds the
		// write amplification to one upsert per scope per day.
		if now.Sub(wm.UpdatedAt) > 24*time.Hour {
			wm.UpdatedAt = now
			_ = store.SetWatermark(wm)
		}
		return info, nil
	}

	changedAt := observedAt.UTC()
	wm.LastCursor++
	wm.BaselineHash = contentHash
	wm.LastTs = &changedAt
	wm.UpdatedAt = now
	if err := store.SetWatermark(wm); err != nil {
		return nil, err
	}
	info.Sequence = wm.LastCursor
	info.ChangedAt = changedAt.Format(time.RFC3339)
	info.advanced = true
	return info, nil
}

// outputSeqHashLines is how many trailing lines feed the output-sequence
// hash. Multiple surfaces observe the same scope with different capture
// depths (status uses a 20-line detection capture, activity uses the
// observer's deeper RawOutput); hashing only the shared trailing window
// keeps their baselines identical so the sequence never advances on an
// idle pane merely because a different surface looked at it.
const outputSeqHashLines = 20

// outputSeqContentHash normalizes raw pane content into the durable
// output-sequence fingerprint: ANSI stripped, trailing whitespace trimmed,
// last outputSeqHashLines lines only.
func outputSeqContentHash(rawContent string) string {
	clean := strings.TrimRight(status.StripANSI(rawContent), " \t\r\n")
	return computeContentHash(lastNLines(clean, outputSeqHashLines))
}

// outputQuietScope is a pane's quiet-time record, the evidence behind
// alerts.agent_stuck_minutes: the output-sequence watermark machinery (and
// its GC) under a scope of its own, because its hash (outputQuietContentHash)
// ignores changes the output sequence counts. tmux session names cannot
// contain ':', so this scope never collides with an outputSeqScope.
func outputQuietScope(sessionName, paneID string) string {
	return "quiet:" + outputSeqScope(sessionName, paneID)
}

var (
	// liveTurnLineRe matches the turn-status line a running agent turn
	// redraws on every frame, by the in-flight hint only that line carries:
	// Claude's and Codex's "esc to interrupt" / "ctrl+c to interrupt"
	// (Codex's truncated "esc to i…"), and Gemini's "(esc to cancel, 12s)".
	// A "<verb>… (" shape alone is not enough: a running tool's own line has
	// it too ("⎿ Running… (2m 3s)"), and a tool whose timer still ticks is
	// visible progress, so it must keep the pane from reading as quiet.
	liveTurnLineRe = regexp.MustCompile(`(?i)\b(?:esc|ctrl\+c)\s+to\s+(?:i(?:nterrupt\b|\S*…|\S*\.\.\.)|cancel\b)`)
	// liveTurnGlyphRe matches the animated spinner glyph leading such a line
	// (Claude's ✻ ✶ ✳ ✢ · ✽, Codex's • and Codex's and Gemini's braille
	// frames).
	liveTurnGlyphRe = regexp.MustCompile(`^(\s*)[^\p{L}\p{N}\s(]`)
	// liveTurnElapsedRe matches the elapsed-time counters on such a line
	// ("12s", "4m 51s", "1h 2m", "thought for 3s").
	liveTurnElapsedRe = regexp.MustCompile(`\b(?:\d+h(?:\s*\d+m)?(?:\s*\d+s)?|\d+m(?:\s*\d+s)?|\d+s)\b`)
)

// outputQuietContentHash is outputSeqContentHash with a running turn's
// animation taken out: on each turn-status line (liveTurnLineRe), the spinner
// glyph and the elapsed-time counters that change on every capture while
// nothing else does. A turn frozen on a stalled stream then hashes the same
// from capture to capture; new output, a moving token count, a running
// tool's own ticking timer or the turn ending still change it. A turn-status
// line drawn without its hint (a pane too narrow for it) is not recognized,
// so its timer keeps the pane from reading as quiet.
func outputQuietContentHash(rawContent string) string {
	clean := strings.TrimRight(status.StripANSI(rawContent), " \t\r\n")
	lines := strings.Split(lastNLines(clean, outputSeqHashLines), "\n")
	for i, line := range lines {
		if !liveTurnLineRe.MatchString(line) {
			continue
		}
		line = liveTurnGlyphRe.ReplaceAllString(line, "${1}*")
		lines[i] = liveTurnElapsedRe.ReplaceAllString(line, "<t>")
	}
	return computeContentHash(strings.Join(lines, "\n"))
}

// observeOutputSequenceWithStore hashes the normalized tail of raw pane content,
// then advances the durable output sequence for the pane's scope using the
// explicitly injected store. Errors and a nil store degrade to nil.
func observeOutputSequenceWithStore(store *state.Store, sessionName, paneID, rawContent string, observedAt time.Time) *OutputSequenceInfo {
	if store == nil {
		return nil
	}
	info, err := advanceOutputSequence(store, outputSeqScope(sessionName, paneID), outputSeqContentHash(rawContent), observedAt)
	if err != nil {
		return nil
	}
	return info
}

// =============================================================================
// State Classification
// =============================================================================

// Velocity thresholds for state classification
const (
	// VelocityHighThreshold indicates active generation (chars/sec)
	VelocityHighThreshold = 10.0

	// VelocityMediumThreshold indicates some activity
	VelocityMediumThreshold = 2.0

	// VelocityIdleThreshold below this is considered idle
	VelocityIdleThreshold = 1.0

	// DefaultStallThreshold is the default duration to consider stalled
	DefaultStallThreshold = 30 * time.Second

	// DefaultHysteresisDuration is the minimum time a state must be stable
	DefaultHysteresisDuration = 2 * time.Second

	// MaxStateHistory is the maximum number of state transitions to keep
	MaxStateHistory = 20
)

// StateTransition records a state change for debugging.
type StateTransition struct {
	From       AgentState `json:"from"`
	To         AgentState `json:"to"`
	At         time.Time  `json:"at"`
	Confidence float64    `json:"confidence"`
	Trigger    string     `json:"trigger"` // what caused the transition
}

// AgentActivity represents the current activity state of an agent pane.
type AgentActivity struct {
	PaneID           string            `json:"pane_id"`
	AgentType        string            `json:"agent_type"` // "claude", "codex", "gemini", "*"
	State            AgentState        `json:"state"`
	Confidence       float64           `json:"confidence"` // 0.0-1.0
	Velocity         float64           `json:"velocity"`   // current chars/sec
	StateSince       time.Time         `json:"state_since"`
	DetectedPatterns []string          `json:"detected_patterns,omitempty"`
	LastOutput       time.Time         `json:"last_output,omitempty"`
	StateHistory     []StateTransition `json:"state_history,omitempty"`

	// Hysteresis tracking - prevents rapid state flapping
	PendingState AgentState `json:"pending_state,omitempty"`
	PendingSince time.Time  `json:"pending_since,omitempty"`

	// RateLimited indicates the agent has hit provider rate limits.
	RateLimited bool `json:"rate_limited,omitempty"`

	// BackgroundJobCount is current footer evidence and can coexist with a foreground turn.
	BackgroundJobCount int `json:"background_job_count,omitempty"`

	// Composer work is independent of output activity: a waiting agent can
	// still hold an unsent draft or an already queued follow-up.
	UnsubmittedInput bool `json:"unsubmitted_input,omitempty"`
	QueuedMessages   bool `json:"queued_messages,omitempty"`
}

// StateClassifier combines velocity and pattern signals to classify agent state.
type StateClassifier struct {
	velocityTracker    *VelocityTracker
	patternLibrary     *PatternLibrary
	agentType          string
	paneWidth          int
	paneHeight         int
	stallThreshold     time.Duration
	hysteresisDuration time.Duration

	// Current state tracking
	currentState      AgentState
	stateSince        time.Time
	stateHistory      []StateTransition
	lastPatterns      []string
	lastOutputContent string
	// generationPending remembers output-producing work across quiet UNKNOWN
	// samples. Hysteresis can leave GENERATING long before the stall deadline,
	// so currentState alone cannot tell whether more output was expected.
	generationPending bool

	// Hysteresis
	pendingState AgentState
	pendingSince time.Time

	mu sync.Mutex
}

// ClassifierConfig holds configuration for state classification.
type ClassifierConfig struct {
	AgentType string
	// PaneWidth is the real tmux pane width; used to widen the live tail
	// window on narrow panes (bd-eeifh). Zero keeps the calibrated budget.
	PaneWidth int
	// PaneHeight is the real tmux pane height. When set, transient state
	// markers are classified from the pane's VISIBLE screen only: a capture
	// includes scrollback, so on a short pane a spinner that scrolled off
	// hours ago otherwise stays inside the "live tail" forever.
	PaneHeight         int
	StallThreshold     time.Duration
	HysteresisDuration time.Duration
	PatternLibrary     *PatternLibrary
	WatermarkStore     WatermarkStore // optional: for restart-safe velocity baselines
}

// NewStateClassifier creates a new state classifier for a pane.
func NewStateClassifier(paneID string, cfg *ClassifierConfig) *StateClassifier {
	if cfg == nil {
		cfg = &ClassifierConfig{}
	}

	patternLib := cfg.PatternLibrary
	if patternLib == nil {
		patternLib = DefaultLibrary
	}

	stallThreshold := cfg.StallThreshold
	if stallThreshold <= 0 {
		stallThreshold = DefaultStallThreshold
	}

	hysteresis := cfg.HysteresisDuration
	if hysteresis <= 0 {
		hysteresis = DefaultHysteresisDuration
	}

	// Create velocity tracker with optional store for restart-safe baselines
	var vtOpts []VelocityTrackerOption
	if cfg.WatermarkStore != nil {
		vtOpts = append(vtOpts, WithWatermarkStore(cfg.WatermarkStore))
	}

	return &StateClassifier{
		velocityTracker:    NewVelocityTracker(paneID, vtOpts...),
		patternLibrary:     patternLib,
		agentType:          cfg.AgentType,
		paneWidth:          cfg.PaneWidth,
		paneHeight:         cfg.PaneHeight,
		stallThreshold:     stallThreshold,
		hysteresisDuration: hysteresis,
		currentState:       StateUnknown,
		stateSince:         time.Now(),
		stateHistory:       make([]StateTransition, 0, MaxStateHistory),
	}
}

// Classify analyzes current pane output and returns the agent's activity state.
func (sc *StateClassifier) Classify() (*AgentActivity, error) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	// Update velocity tracker
	sample, err := sc.velocityTracker.Update()
	if err != nil {
		return nil, err
	}

	return sc.classifyInternal(sample)
}

// ClassifyWithOutput analyzes provided pane output and returns the agent's activity state.
// Use this to avoid redundant tmux captures.
func (sc *StateClassifier) ClassifyWithOutput(output string) (*AgentActivity, error) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	// Update velocity tracker with provided output
	sample, err := sc.velocityTracker.UpdateWithOutput(output)
	if err != nil {
		return nil, err
	}

	return sc.classifyInternal(sample)
}

func (sc *StateClassifier) classifyInternal(sample *VelocitySample) (*AgentActivity, error) {
	// Get current content for pattern matching
	content := sc.velocityTracker.LastCapture
	velocity := sample.Velocity

	// Detect patterns across the full capture. DetectedPatterns in the
	// returned activity still reports every match so the UI surface is
	// unchanged.
	var detectedPatterns []string
	matches := sc.patternLibrary.Match(content, sc.agentType)
	for _, m := range matches {
		detectedPatterns = append(detectedPatterns, m.Pattern)
	}
	sc.lastPatterns = detectedPatterns
	sc.lastOutputContent = content

	// CategoryThinking patterns are re-evaluated against only the live
	// tail of the buffer. Agent UIs (notably codex) leave historical
	// "• Working (Xm Xs)" bullets in scrollback after tool calls finish,
	// so matching them anywhere in the capture would falsely keep a
	// long-idle pane in THINKING state. Dropping stale thinking matches
	// lets classifyState fall through to the correct idle/unknown path.
	//
	// CategoryError matches are filtered with the same live-window logic
	// when a current idle or authoritative provider work signal is present in
	// the live tail:
	// stale "failed" or "api error" text high in scrollback must not pin a
	// pane to ERROR after its TUI has visibly moved on. Fresh errors inside
	// the live tail still classify as ERROR.
	// The live window can never be larger than what is actually on screen:
	// capture-pane returns scrollback too, so a fixed tail on a short pane
	// keeps a long-gone spinner permanently "live".
	visibleContent := content
	if sc.paneHeight > 0 {
		visibleContent = util.GetLastNLines(content, sc.paneHeight)
	}
	// Blank tmux rows count toward geometry, but are not conversation
	// history. Clip to the screen first, then find its active tail.
	visibleContent = strings.TrimRight(visibleContent, " \t\r\n")
	liveContent := lastNLines(visibleContent, util.WidthAdaptiveTailLines(sc.paneWidth, liveThinkingWindowLines))
	liveMatches := sc.patternLibrary.Match(liveContent, sc.agentType)
	effectiveMatches := filterCategoryToLive(matches, liveMatches, CategoryThinking)
	// An off-screen prompt from an earlier turn cannot end the current
	// generation. Keep welcome screens and composers anywhere on the real
	// viewport, including near the top of a largely blank pane. Without
	// pane geometry the same bounded tail used for thinking is our live view.
	idleContent := visibleContent
	if sc.paneHeight <= 0 {
		idleContent = liveContent
	}
	if len(idleContent) < len(content) && slices.ContainsFunc(effectiveMatches, func(m PatternMatch) bool { return m.Category == CategoryIdle }) {
		idleMatches := liveMatches
		if len(idleContent) != len(liveContent) {
			idleMatches = sc.patternLibrary.MatchByCategory(idleContent, sc.agentType, CategoryIdle)
		}
		effectiveMatches = filterCategoryToLive(effectiveMatches, idleMatches, CategoryIdle)
	}
	effectiveMatches = filterErrorToLiveWithCurrentSignal(effectiveMatches, liveMatches)
	// Quoting a provider refusal during a live Claude/Codex turn cannot
	// establish a limit. Otherwise the stall check turns that same evidence
	// into ERROR even after the health check rejects it (#403).
	kind := agent.AgentType(sc.agentType).Canonical()
	if isRateLimitPatternMatch(effectiveMatches) &&
		((kind == agent.AgentTypeClaudeCode && agent.ClaudeActivelyWorking(visibleContent, sc.paneWidth)) ||
			(kind == agent.AgentTypeCodex && agent.CodexActivelyWorking(visibleContent, sc.paneWidth))) {
		effectiveMatches = slices.DeleteFunc(slices.Clone(effectiveMatches), func(m PatternMatch) bool {
			return m.Category == CategoryError && rateLimitPatternNames[m.Pattern]
		})
	}
	effectiveMatches = filterClaudeToolOutputErrors(effectiveMatches, visibleContent, sc.agentType, sc.paneWidth)
	effectiveMatches = filterCodexConversationErrors(sc.patternLibrary, effectiveMatches, visibleContent, sc.agentType)
	effectiveMatches = filterAntigravityToolOutputErrors(sc.patternLibrary, effectiveMatches, visibleContent, sc.agentType, sc.paneWidth)
	effectiveMatches = reconcileClaudeLiveness(effectiveMatches, visibleContent, sc.agentType, sc.paneWidth)
	_, liveModal := agent.LiveDecisionModal(visibleContent, kind, sc.paneWidth)
	if liveModal {
		effectiveMatches = slices.DeleteFunc(slices.Clone(effectiveMatches), func(m PatternMatch) bool {
			return m.Category == CategoryIdle
		})
	}
	for _, m := range effectiveMatches {
		if m.Pattern == claudeFinishedTurnPattern {
			detectedPatterns = append(detectedPatterns, m.Pattern)
		}
	}

	// Calculate proposed state and confidence
	proposedState, confidence, trigger := sc.classifyState(velocity, effectiveMatches)
	if liveModal && proposedState == StateWaiting {
		// Silence past stallThreshold must never promote a pane parked on a live
		// interactive modal to WAITING/ready-for-work.
		proposedState, confidence, trigger = StateUnknown, 0.50, "live_decision_modal"
	}

	jobCount := agent.BackgroundJobCount(visibleContent, kind, sc.paneWidth)
	switch {
	case jobCount > 0 || proposedState == StateWaiting || proposedState == StateThinking || proposedState == StateError:
		// Current prompt, thinking, error and owned-job evidence supersede the
		// earlier generation. Silence alone does not: UNKNOWN must preserve
		// the pending work, and STALLED must remain until real recovery.
		sc.generationPending = false
	case proposedState == StateGenerating:
		sc.generationPending = true
	}
	var finalState AgentState
	if jobCount > 0 {
		// A newly appeared footer must block dispatch on this very poll, even
		// if hysteresis would retain a previous WAITING state. Preserve a
		// concurrent live foreground turn or error.
		if proposedState != StateThinking && proposedState != StateError {
			proposedState, confidence, trigger = StateWaitingOnJob, 0.95, "background_jobs"
		}
		finalState = sc.transitionNow(proposedState, confidence, trigger)
	} else if liveModal && sc.currentState == StateWaiting {
		// A newly opened decision modal must immediately leave WAITING instead
		// of letting hysteresis keep the pane dispatchable.
		finalState = sc.transitionNow(proposedState, confidence, trigger)
	} else {
		finalState = sc.applyHysteresis(proposedState, confidence, trigger)
	}

	// Check whether any matched pattern is a rate-limit indicator so the
	// RateLimited flag on AgentActivity is set from real pattern evidence.
	// We scan `effectiveMatches` rather than `matches` so the flag stays
	// consistent with the state classification: when filterErrorToLiveWithCurrentSignal
	// drops a stale rate-limit pattern that scrolled above a current idle
	// prompt, the pane is no longer rate-limited and downstream consumers
	// (`internal/health/health.go`, `internal/resilience/monitor.go`) must
	// not continue to gate on a recovered pane as if it were still throttled.
	// `DetectedPatterns` deliberately keeps the unfiltered view because it
	// is an observability surface, not a state predicate.
	rateLimited := isRateLimitPatternMatch(effectiveMatches)
	composer := tmux.InspectComposer(visibleContent, tmux.AgentType(sc.agentType))

	// Build result
	activity := &AgentActivity{
		PaneID:             sc.velocityTracker.PaneID,
		AgentType:          sc.agentType,
		State:              finalState,
		Confidence:         confidence,
		Velocity:           velocity,
		StateSince:         sc.stateSince,
		DetectedPatterns:   detectedPatterns,
		StateHistory:       sc.getHistoryCopy(),
		LastOutput:         sc.velocityTracker.LastOutputTime(),
		RateLimited:        rateLimited,
		BackgroundJobCount: jobCount,
		UnsubmittedInput:   composer.HoldsText,
		QueuedMessages:     composer.QueuedMessages,
	}

	return activity, nil
}

// rateLimitPatternNames lists the pattern names from defaultPatterns() that
// indicate API rate-limiting. Keeping this as a set allows O(1) lookup when
// scanning pattern matches from the classifier.
var rateLimitPatternNames = map[string]bool{
	"rate_limit_text":     true,
	"http_429":            true,
	"too_many_requests":   true,
	"quota_exceeded":      true,
	"usage_limit_hit":     true,
	"usage_limit_reached": true,
}

// isRateLimitPatternMatch returns true if any PatternMatch corresponds to a
// known rate-limit pattern.  This bridges the gap between the generic
// CategoryError classification and the explicit RateLimited flag that wait
// conditions and health surfaces depend on.
// filterClaudeToolOutputErrors drops error matches from a Claude pane whose
// newest turn marker is a live spinner or a completed turn. Claude prints its
// own tool results inline ("⎿  Error: Exit code 1", compiler and test output),
// and the generic error patterns cannot tell those from the agent failing; the
// ordering-aware turn parser can. Rate-limit banners are kept: they are the
// provider talking, and their own live-window rules decide them.
func filterClaudeToolOutputErrors(matches []PatternMatch, content, agentType string, paneWidth int) []PatternMatch {
	if normalizeAgentType(agentType) != "claude" {
		return matches
	}
	switch agent.DetectClaudeTurnState(content, paneWidth) {
	case agent.ClaudeTurnWorking, agent.ClaudeTurnEnded:
	default:
		return matches
	}
	out := make([]PatternMatch, 0, len(matches))
	for _, m := range matches {
		if m.Category == CategoryError && !rateLimitPatternNames[m.Pattern] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// filterCodexConversationErrors drops error matches that only Codex's
// conversation transcript produced while its composer is on screen (#387).
// An assistant reply or tool result that quotes "ERROR: ..." or "exited with
// status 1" from a hook or build is output, not Codex failing, yet it pinned
// an idle pane to ERROR, so --robot-wait --wait-until=idle never returned
// (and a working pane read ERROR instead of THINKING). Codex renders its own
// failures outside the conversation cells (the "■" error cell, banners), so
// an error pattern that still matches once those cells are removed keeps
// ERROR, as do rate-limit banners, a dialog and a shell prompt after the
// agent exited.
func filterCodexConversationErrors(lib *PatternLibrary, matches []PatternMatch, content, agentType string) []PatternMatch {
	if lib == nil || normalizeAgentType(agentType) != "codex" {
		return matches
	}
	candidate := false
	for _, m := range matches {
		if m.Category == CategoryError && !rateLimitPatternNames[m.Pattern] {
			candidate = true
			break
		}
	}
	if !candidate || !tmux.ComposerVisibleForDelivery(content, tmux.AgentCodex) {
		return matches
	}
	ownErrors := make(map[string]bool)
	for _, m := range lib.MatchByCategory(codexOutputOutsideConversation(content), agentType, CategoryError) {
		ownErrors[m.Pattern] = true
	}
	out := make([]PatternMatch, 0, len(matches))
	for _, m := range matches {
		if m.Category == CategoryError && !rateLimitPatternNames[m.Pattern] && !ownErrors[m.Pattern] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// codexOutputOutsideConversation blanks Codex's conversation cells: assistant
// and tool cells (a "•" line at column 0) and user or composer cells ("›" or
// "»"), each with the indented lines that continue it. Every other column-0
// line starts text Codex renders itself. Indented lines with no cell above
// them in the capture are kept, so a capture that starts mid-cell fails
// closed.
func codexOutputOutsideConversation(content string) string {
	lines := strings.Split(content, "\n")
	inConversation := false
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if inConversation {
				lines[i] = ""
			}
			continue
		}
		inConversation = strings.HasPrefix(line, "•") || strings.HasPrefix(line, "›") || strings.HasPrefix(line, "»")
		if inConversation {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// filterAntigravityToolOutputErrors distinguishes completed tool failures from
// an agent that has stopped working (#389). The live cancel footer proves a
// later foreground turn is running even when the error remains in the same
// 15-line window. Background tasks provide weaker evidence: completed tool
// results and rate-limit prose are excluded, but provider limit banners stay
// blocking. Crash, authentication, trust and custom error patterns survive.
func filterAntigravityToolOutputErrors(lib *PatternLibrary, matches []PatternMatch, content, agentType string, paneWidth int) []PatternMatch {
	if lib == nil || normalizeAgentType(agentType) != "antigravity" {
		return matches
	}
	current, foreground := agent.AntigravityLiveWorkTail(content, paneWidth)
	if current == "" {
		return matches
	}
	if !foreground {
		current = agent.AntigravityOutputOutsideToolResults(content)
	}
	currentErrors := make(map[string]bool)
	for _, m := range lib.MatchByCategory(current, agentType, CategoryError) {
		if !rateLimitPatternNames[m.Pattern] {
			currentErrors[m.Pattern] = true
		}
	}
	// The built-in rate-limit patterns use the same evidence as health and
	// is-working. A running background job does not make transcript prose or
	// completed tool output authoritative provider-limit evidence.
	limitOutput := agent.AntigravityRateLimitOutput(content, paneWidth)
	for _, m := range lib.MatchByCategory(limitOutput, agentType, CategoryError) {
		if rateLimitPatternNames[m.Pattern] {
			currentErrors[m.Pattern] = true
		}
	}
	out := make([]PatternMatch, 0, len(matches))
	for _, m := range matches {
		toolError := m.Pattern == "failed_text" || m.Pattern == "nonzero_exit" || m.Pattern == "api_error"
		knownLimit := rateLimitPatternNames[m.Pattern]
		if m.Category == CategoryError && (toolError || knownLimit) && !currentErrors[m.Pattern] {
			continue
		}
		out = append(out, m)
	}
	return out
}

// claudeFinishedTurnPattern names the idle evidence reconcileClaudeLiveness
// contributes for a Claude pane at its input box after a finished turn.
const claudeFinishedTurnPattern = "claude_finished_turn"

// reconcileClaudeLiveness makes a Claude pane's activity agree with the
// ordering-aware liveness rule dispatch already trusts (IsLiveBusy defers to
// agent.ClaudeActivelyWorking). Without it, idle Claude panes classified
// UNKNOWN, or THINKING on a stale spinner frame, while --robot-is-working
// called them idle.
//
// Thinking matches are dropped only on positive evidence that the turn is
// over: a completion line is Claude's newest marker, which Claude prints only
// after the turn ends. Absent that, generic thinking evidence stays, so an
// unrecognized spinner variant still fails closed as busy. The finished-turn
// layouts the generic prompt pattern misses (the input box holding queued
// text, the "⏵⏵" footer) count as idle evidence whenever no live spinner is
// Claude's newest marker, the gating ClaudeIdlePromptShowing requires.
func reconcileClaudeLiveness(matches []PatternMatch, content, agentType string, paneWidth int) []PatternMatch {
	if normalizeAgentType(agentType) != "claude" || agent.ClaudeActivelyWorking(content, paneWidth) {
		return matches
	}
	turnEnded := agent.DetectClaudeTurnState(content, paneWidth) == agent.ClaudeTurnEnded
	out := make([]PatternMatch, 0, len(matches)+1)
	hasIdle := false
	for _, m := range matches {
		if m.Category == CategoryThinking && turnEnded {
			continue
		}
		hasIdle = hasIdle || m.Category == CategoryIdle
		out = append(out, m)
	}
	if !hasIdle && agent.ClaudeIdlePromptShowing(content) {
		out = append(out, PatternMatch{Pattern: claudeFinishedTurnPattern, Category: CategoryIdle, State: StateWaiting})
	}
	return out
}

func isRateLimitPatternMatch(matches []PatternMatch) bool {
	for _, m := range matches {
		if rateLimitPatternNames[m.Pattern] {
			return true
		}
	}
	return false
}

// IsLiveBusy returns true when the trailing live-window of `scrollback`
// contains any thinking-category pattern for `agentType`. This is a single-
// snapshot heuristic — it cannot detect velocity-based GENERATING states
// (those need two timestamped samples) — but it is the canonical way to ask
// "would `--robot-activity` classify this pane as THINKING right now?"
// using only the data that is cheap to capture from a tmux pane.
//
// Callers in the assign/dispatch path use this to honor live pane state
// when deciding whether a pane is safe to dispatch to: legacy idle/working
// scrollback parsers can miss in-flight work that came from another driver
// (`ntm send`, an external orchestrator, manual operator) because the
// internal assignment ledger has no record of it. The live-window check
// closes that gap by reading the same surface that `--robot-activity` uses.
//
// The live window is width-adaptive (bd-eeifh): the fixed
// liveThinkingWindowLines budget counts physical capture rows, so on a
// ~26-column pane a wrapped spinner frame scrolls out of the window and an
// actively-working pane reads idle. paneWidth is the real tmux pane width;
// pass 0 when unknown.
func IsLiveBusy(scrollback string, agentType string, paneWidth int) bool {
	if scrollback == "" {
		return false
	}

	// Claude panes: defer to the ordering-aware classifier instead of a
	// position-blind CategoryThinking match. Claude pins its input box to the
	// bottom and renders the live spinner just above it; when a turn ends it
	// REPLACES the spinner with a completion line ("✻ Churned for 6s") but a
	// STALE spinner ("· Thundering… (4s)") can still sit ABOVE that completion
	// line within the live window. A bare CategoryThinking match would see the
	// stale spinner and report busy — overriding the correct idle verdict — so
	// the dispatcher sees 0 idle agents after every burst and the swarm stalls
	// with ready work waiting. agent.ClaudeActivelyWorking checks the relative
	// ORDER of the most-recent spinner vs. the most-recent turn-ended marker and
	// is the single source of truth for Claude liveness; routing Claude through
	// it keeps IsLiveBusy in agreement with the rest of the Claude detection
	// layer (parser, status, ClaudeIdlePromptShowing).
	if normalizeAgentType(agentType) == "claude" {
		return agent.ClaudeActivelyWorking(scrollback, paneWidth)
	}
	// omp: the composer-anchored structural parser is the single source of
	// truth (spinner+timer, Esc-hint line, pending steering), shared with the
	// parser, status, and delivery layers.
	if normalizeAgentType(agentType) == "omp" {
		return agent.OmpActivelyWorking(scrollback, paneWidth)
	}

	live := lastNLines(scrollback, util.WidthAdaptiveTailLines(paneWidth, liveThinkingWindowLines))
	if live == "" {
		return false
	}
	matches := DefaultLibrary.MatchByCategory(live, agentType, CategoryThinking)
	return len(matches) > 0
}

// isAIAgentLiveBusy applies the live-window classifier only to known AI panes.
// IsLiveBusy intentionally exposes wildcard thinking patterns, so callers must
// not apply it to user or unknown panes where ordinary shell output can match.
// paneWidth is the real tmux pane width (bd-eeifh); pass 0 when unknown.
func isAIAgentLiveBusy(scrollback, agentType string, paneWidth int) bool {
	if !isAIAgentPaneType(agentType) {
		return false
	}
	return IsLiveBusy(scrollback, string(agent.AgentType(agentType).Canonical()), paneWidth)
}

// isAIAgentPaneType reports whether agentType names an AI agent pane: a
// built-in agent type or a registered agent plugin (ntm#260). User, unknown
// and unrecognized types are not agent panes.
func isAIAgentPaneType(agentType string) bool {
	canonicalType := agent.AgentType(agentType).Canonical()
	if canonicalType == agent.AgentTypeUser || canonicalType == agent.AgentTypeUnknown {
		return false
	}
	return canonicalType.IsValid() || agent.IsPluginType(canonicalType)
}

// lastNLines returns the last n non-empty-slice lines of s, preserving
// their original order and the trailing newline structure. If s has
// fewer than n lines it is returned unchanged. The scan is intentionally
// cheap (single strings.Split) because it runs on every classifier tick.
func lastNLines(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

// filterCategoryToLive retains a transient pattern only when the same pattern
// is present in the live frame. Other categories retain their own scope rules.
func filterCategoryToLive(full, live []PatternMatch, category PatternCategory) []PatternMatch {
	stale := func(m PatternMatch) bool {
		return m.Category == category && !slices.ContainsFunc(live, func(l PatternMatch) bool {
			return l.Category == category && l.Pattern == m.Pattern
		})
	}
	if !slices.ContainsFunc(full, stale) {
		return full
	}
	return slices.DeleteFunc(slices.Clone(full), stale)
}

// filterErrorToLiveWithCurrentSignal drops CategoryError matches from `full` whose
// pattern name is not also present in `live`, but only when `live` contains a
// current-state signal: an idle prompt or an allowlisted provider-specific
// thinking marker that is only rendered while a turn is in flight.
// That combination proves the TUI has visibly moved past historical error text.
// Fresh errors still match in `live` and survive the filter as ERROR. When no
// current-state signal is present, `full` is returned unchanged so an ambiguous
// pane fails closed.
//
// Plain-text error patterns (failed_text, api_error, exception, …) are the
// load-bearing instances of this false positive because their regexes match
// raw substrings ("failed", "error:", "exception:") that linger in
// scrollback long after the offending operation completed. The filter is
// pattern-agnostic though — it applies to every CategoryError match that
// exists in `full` but not in `live` once a fresh current-state signal is
// observed, including rate-limit, auth, network, and crash patterns.
func filterErrorToLiveWithCurrentSignal(full, live []PatternMatch) []PatternMatch {
	// Fast path: no error matches at all → nothing to filter.
	hasError := false
	for _, m := range full {
		if m.Category == CategoryError {
			hasError = true
			break
		}
	}
	if !hasError {
		return full
	}
	// Only debounce when the live tail supplies positive current-state
	// evidence. Without this guard a pane that merely rolled an error past
	// the live window could silently lose the error while stalled.
	hasLiveCurrentSignal := false
	for _, m := range live {
		if m.Category == CategoryIdle || isAuthoritativeLiveWorkPattern(m.Pattern) {
			hasLiveCurrentSignal = true
			break
		}
	}
	if !hasLiveCurrentSignal {
		return full
	}
	// Build the set of error-pattern names that are still in the live tail.
	// Any CategoryError match in `full` whose name is in this set is fresh
	// and must keep ERROR priority; the rest are stale scrollback artifacts.
	liveError := make(map[string]struct{}, len(live))
	for _, m := range live {
		if m.Category == CategoryError {
			liveError[m.Pattern] = struct{}{}
		}
	}
	allLive := true
	for _, m := range full {
		if m.Category == CategoryError {
			if _, ok := liveError[m.Pattern]; !ok {
				allLive = false
				break
			}
		}
	}
	if allLive {
		return full
	}
	out := make([]PatternMatch, 0, len(full))
	for _, m := range full {
		if m.Category == CategoryError {
			if _, ok := liveError[m.Pattern]; !ok {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// isAuthoritativeLiveWorkPattern is deliberately an allowlist. Generic
// thinking matches such as "processing..." or a braille glyph can occur in
// ordinary output and are not strong enough evidence to discard an error from
// the wider capture. These provider-specific patterns describe TUI chrome that
// is documented to exist only during an active turn.
func isAuthoritativeLiveWorkPattern(name string) bool {
	switch name {
	case "codex_working",
		"codex_waiting_background",
		"codex_esc_interrupt",
		"codex_thinking_bullet",
		"agy_esc_cancel",
		"grok_spinner_phase",
		"grok_esc_cancel",
		"omp_status_timer",
		"omp_esc_hint",
		"omp_steering",
		"omp_subagents",
		// A plugin's declared Working patterns are, by contract, chrome its
		// TUI renders only while a turn is in flight (ntm#260).
		pluginWorkingPattern:
		return true
	default:
		return false
	}
}

// classifyState determines state based on velocity and patterns.
// Returns state, confidence, and trigger description.
func (sc *StateClassifier) classifyState(velocity float64, matches []PatternMatch) (AgentState, float64, string) {
	// Error patterns take priority
	for _, m := range matches {
		if m.Category == CategoryError {
			return StateError, 0.95, "error_pattern:" + m.Pattern
		}
	}

	// Thinking indicators are positive evidence of active work and must
	// outrank any co-present idle-prompt pattern. Several agent UIs keep
	// rendering their prompt/input chrome (codex chevron, context status
	// line) in the scrollback even while the agent is busy processing a
	// tool call, so an idle-prompt match in that situation is UI noise
	// rather than a waiting signal. When a dedicated thinking pattern is
	// visible (e.g. "• Working", "esc to interrupt", spinner glyphs) we
	// trust it over the presence of a prompt line.
	for _, m := range matches {
		if m.Category == CategoryThinking {
			return StateThinking, 0.80, "thinking_pattern:" + m.Pattern
		}
	}

	// Check for idle prompt with low velocity
	hasIdlePrompt := false
	for _, m := range matches {
		if m.Category == CategoryIdle {
			hasIdlePrompt = true
			break
		}
	}

	if hasIdlePrompt && velocity < VelocityIdleThreshold {
		return StateWaiting, 0.90, "idle_prompt"
	}

	// High velocity = generating
	if velocity > VelocityHighThreshold {
		return StateGenerating, 0.85, "high_velocity"
	} else if velocity > VelocityMediumThreshold {
		return StateGenerating, 0.70, "medium_velocity"
	}

	// Stall detection (no output when expected)
	lastOutputAge := sc.velocityTracker.LastOutputAge()
	if velocity == 0 && lastOutputAge > sc.stallThreshold {
		if sc.generationPending {
			return StateStalled, 0.75, "stalled_after_generating"
		}
		return StateWaiting, 0.60, "idle_no_output"
	}

	// Default to unknown
	return StateUnknown, 0.50, "insufficient_signals"
}

func (sc *StateClassifier) transitionNow(proposed AgentState, confidence float64, trigger string) AgentState {
	if sc.currentState != proposed {
		sc.recordTransition(sc.currentState, proposed, confidence, trigger)
		sc.currentState = proposed
		sc.stateSince = time.Now()
	}
	sc.pendingState = ""
	sc.pendingSince = time.Time{}
	return proposed
}

// applyHysteresis prevents rapid state flapping.
// ERROR transitions immediately; other states require stability.
func (sc *StateClassifier) applyHysteresis(proposed AgentState, confidence float64, trigger string) AgentState {
	now := time.Now()

	// ERROR state transitions immediately (safety)
	if proposed == StateError {
		return sc.transitionNow(proposed, confidence, trigger)
	}

	// First classification - transition immediately to establish baseline
	// This ensures single-shot queries (like PrintActivity) get useful results
	// rather than always returning UNKNOWN due to hysteresis delay
	if len(sc.stateHistory) == 0 && sc.currentState == StateUnknown && proposed != StateUnknown {
		return sc.transitionNow(proposed, confidence, trigger)
	}

	// If state matches current, reset pending
	if proposed == sc.currentState {
		sc.pendingState = ""
		sc.pendingSince = time.Time{}
		return sc.currentState
	}

	// If this is a new pending state, start tracking
	if proposed != sc.pendingState {
		sc.pendingState = proposed
		sc.pendingSince = now
		return sc.currentState
	}

	// Check if pending state has been stable long enough
	if now.Sub(sc.pendingSince) >= sc.hysteresisDuration {
		return sc.transitionNow(proposed, confidence, trigger)
	}

	// Not stable long enough, keep current state
	return sc.currentState
}

// recordTransition adds a state transition to history.
func (sc *StateClassifier) recordTransition(from, to AgentState, confidence float64, trigger string) {
	transition := StateTransition{
		From:       from,
		To:         to,
		At:         time.Now(),
		Confidence: confidence,
		Trigger:    trigger,
	}

	// Add to history, keeping max size
	if len(sc.stateHistory) >= MaxStateHistory {
		copy(sc.stateHistory, sc.stateHistory[1:])
		sc.stateHistory = sc.stateHistory[:MaxStateHistory-1]
	}
	sc.stateHistory = append(sc.stateHistory, transition)
}

// getHistoryCopy returns a copy of state history.
func (sc *StateClassifier) getHistoryCopy() []StateTransition {
	result := make([]StateTransition, len(sc.stateHistory))
	copy(result, sc.stateHistory)
	return result
}

// SetAgentType sets the agent type for pattern matching.
func (sc *StateClassifier) SetAgentType(agentType string) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.agentType = agentType
}

func (sc *StateClassifier) setPaneDimensions(width, height int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.paneWidth = width
	sc.paneHeight = height
}

// ActivityMonitor manages state classifiers for multiple panes.
type ActivityMonitor struct {
	classifiers map[string]*StateClassifier
	config      *ClassifierConfig
	mu          sync.RWMutex
}

// NewActivityMonitor creates a new activity monitor.
func NewActivityMonitor(cfg *ClassifierConfig) *ActivityMonitor {
	return &ActivityMonitor{
		classifiers: make(map[string]*StateClassifier),
		config:      cfg,
	}
}

// GetOrCreate returns the classifier for a pane, creating one if needed.
func (am *ActivityMonitor) GetOrCreate(paneID string) *StateClassifier {
	am.mu.Lock()
	defer am.mu.Unlock()

	if classifier, ok := am.classifiers[paneID]; ok {
		return classifier
	}

	cfg := am.config
	if cfg == nil {
		cfg = &ClassifierConfig{}
	}

	classifier := NewStateClassifier(paneID, cfg)
	am.classifiers[paneID] = classifier
	return classifier
}
