// Package completion provides detection for when agents complete their assigned work.
package completion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

// DetectionMethod describes how completion was detected
type DetectionMethod string

const (
	// MethodBeadClosed indicates the bead was detected as closed in br
	MethodBeadClosed DetectionMethod = "bead_closed"
	// MethodTrackerHold means a delivered assignment is now gated while its pane is idle.
	MethodTrackerHold DetectionMethod = "tracker_hold"
	// MethodPatternMatch indicates completion phrase was found in output
	MethodPatternMatch DetectionMethod = "pattern_match"
	// MethodIdle indicates no activity for threshold duration
	MethodIdle DetectionMethod = "idle"
	// MethodAgentMail indicates agent sent completion message
	MethodAgentMail DetectionMethod = "agent_mail"
	// MethodPaneLost indicates the pane no longer exists
	MethodPaneLost DetectionMethod = "pane_lost"
)

// CompletionEvent represents a detected completion
type CompletionEvent struct {
	EventID       string          `json:"event_id,omitempty"`
	ConsumerToken string          `json:"-"`
	LeaseDuration time.Duration   `json:"-"`
	Pane          int             `json:"pane"`
	PaneID        string          `json:"pane_id,omitempty"`
	PaneTarget    string          `json:"pane_target,omitempty"`
	AgentType     string          `json:"agent_type"`
	BeadID        string          `json:"bead_id"`
	Method        DetectionMethod `json:"method"`
	Timestamp     time.Time       `json:"timestamp"`
	Duration      time.Duration   `json:"duration"`    // How long agent worked
	Output        string          `json:"output"`      // Last N lines (for debugging)
	IsFailed      bool            `json:"is_failed"`   // True if failure detected
	FailReason    string          `json:"fail_reason"` // Reason for failure
}

// TerminalReconciler releases the durable external handles recorded on a
// pending terminal assignment and completes its local terminal transition.
// It must return applied=true only after the ledger row is terminal.
type TerminalReconciler func(context.Context, *assignment.Assignment) (bool, error)

// DetectionConfig configures the detector behavior
type DetectionConfig struct {
	// ProjectDir is the authoritative Beads workspace for completion evidence.
	// An empty value never authorizes tracker reads from the process directory.
	ProjectDir              string
	PollInterval            time.Duration // Interval for bead status polling (default 5s)
	IdleThreshold           time.Duration // Duration of inactivity to consider complete (default 120s)
	RetryOnError            bool          // Retry failed checks (default true)
	RetryInterval           time.Duration // Time between retries (default 10s)
	MaxRetries              int           // Max retries before giving up (default 3)
	DedupWindow             time.Duration // Prevent duplicate events (default 5s)
	CompletionLeaseDuration time.Duration // Durable single-consumer lease (default 30s)
	GracefulDegrading       bool          // Fall back to lesser methods (default true)
	CaptureLines            int           // Lines to capture for pattern matching (default 50)
	consumerTokenFactory    func() (string, error)
	// IdleHoldReason lets assign --watch recheck tracker eligibility for
	// delivered work. A failed read never establishes a hold.
	IdleHoldReason func(context.Context, string, *assignment.Assignment) (string, error)
	// ReportProblem surfaces stalled holds and rejected checks to the watch
	// operator. Messages never include captured pane output or prompt text.
	ReportProblem func(*assignment.Assignment, string)
}

// DefaultConfig returns sensible default configuration
func DefaultConfig() DetectionConfig {
	return DetectionConfig{
		PollInterval:            5 * time.Second,
		IdleThreshold:           120 * time.Second,
		RetryOnError:            true,
		RetryInterval:           10 * time.Second,
		MaxRetries:              3, // Canonical default: config.RetryConfig.Completion.MaxAttempts
		DedupWindow:             5 * time.Second,
		CompletionLeaseDuration: 30 * time.Second,
		GracefulDegrading:       true,
		CaptureLines:            50,
	}
}

// CompletionDetector monitors agents for work completion
type CompletionDetector struct {
	Session     string
	Config      DetectionConfig
	Store       *assignment.AssignmentStore
	Patterns    []*regexp.Regexp // Completion patterns
	FailPattern []*regexp.Regexp // Failure patterns

	mu                 sync.RWMutex
	activityTracker    map[string]*activityState // durable pane target -> activity state
	recentEvents       map[string]time.Time      // assignment attempt key -> last event time (for dedup)
	recentProblems     map[string]time.Time
	brAvailable        *bool // nil = unknown, cached after first check
	observer           *statuspkg.SessionObserver
	terminalReconciler TerminalReconciler
	consumerToken      string
	initializationErr  error
}

// activityState tracks output activity per pane
type activityState struct {
	assignmentKey  string
	lastOutputTime time.Time
	lastOutput     string
	burstStarted   time.Time
	burstActive    bool
}

// Default completion patterns (case-insensitive)
var defaultCompletionPatterns = []string{
	`(?i)bead\s+\S+\s+complete`,
	`(?i)task\s+\S+\s+(done|finished|complete)`,
	`(?i)closing\s+bead`,
	`(?i)br\s+(close|update.*closed)`,
	`(?i)marked\s+as\s+complete`,
	`(?i)successfully\s+completed`,
	`(?i)work\s+complete`,
	`(?i)finished\s+working`,
}

var completionConsumerFallbackCounter uint64

// Default failure patterns (case-insensitive)
var defaultFailurePatterns = []string{
	`(?i)unable\s+to\s+complete`,
	`(?i)cannot\s+proceed`,
	`(?i)blocked\s+by`,
	`(?i)giving\s+up`,
	`(?i)need\s+help`,
	`(?i)failed\s+to`,
	`(?i)error:.*fatal`,
	`(?i)aborting`,
}

// NewWithConfig creates a new CompletionDetector with custom configuration
func NewWithConfig(session string, store *assignment.AssignmentStore, cfg DetectionConfig) *CompletionDetector {
	defaults := DefaultConfig()
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaults.PollInterval
	}
	if cfg.IdleThreshold <= 0 {
		cfg.IdleThreshold = defaults.IdleThreshold
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = defaults.RetryInterval
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = defaults.MaxRetries
	}
	if cfg.DedupWindow <= 0 {
		cfg.DedupWindow = defaults.DedupWindow
	}
	if cfg.CompletionLeaseDuration <= 0 {
		cfg.CompletionLeaseDuration = defaults.CompletionLeaseDuration
	}
	if cfg.CaptureLines <= 0 {
		cfg.CaptureLines = defaults.CaptureLines
	}
	// Bind relative paths once. A later working-directory change must not
	// redirect completion evidence to another checkout with the same bead ID.
	var projectErr error
	cfg.ProjectDir = strings.TrimSpace(cfg.ProjectDir)
	if cfg.ProjectDir != "" {
		cfg.ProjectDir, projectErr = filepath.Abs(cfg.ProjectDir)
		if projectErr == nil {
			cfg.ProjectDir, projectErr = filepath.EvalSymlinks(cfg.ProjectDir)
		}
		if projectErr == nil {
			var info os.FileInfo
			info, projectErr = os.Stat(cfg.ProjectDir)
			if projectErr == nil && !info.IsDir() {
				projectErr = errors.New("completion project is not a directory")
			}
		}
	}
	if raw := strings.TrimSpace(os.Getenv("NTM_TEST_COMPLETION_LEASE_DURATION")); raw != "" {
		if duration, err := time.ParseDuration(raw); err == nil && duration > 0 {
			cfg.CompletionLeaseDuration = duration
		} else {
			slog.Warn("ignoring invalid completion lease E2E override", "value", raw)
		}
	}
	consumerTokenFactory := cfg.consumerTokenFactory
	if consumerTokenFactory == nil {
		consumerTokenFactory = newCompletionConsumerToken
	}
	consumerToken, initializationErr := consumerTokenFactory()
	if projectErr != nil {
		initializationErr = errors.Join(initializationErr, fmt.Errorf("resolve completion project: %w", projectErr))
	}
	d := &CompletionDetector{
		Session:           session,
		Config:            cfg,
		Store:             store,
		activityTracker:   make(map[string]*activityState),
		recentEvents:      make(map[string]time.Time),
		observer:          statuspkg.NewSessionObserver(statuspkg.NewDetector()),
		consumerToken:     consumerToken,
		initializationErr: initializationErr,
	}

	// Compile default patterns
	for _, p := range defaultCompletionPatterns {
		if re, err := regexp.Compile(p); err == nil {
			d.Patterns = append(d.Patterns, re)
		}
	}
	for _, p := range defaultFailurePatterns {
		if re, err := regexp.Compile(p); err == nil {
			d.FailPattern = append(d.FailPattern, re)
		}
	}

	return d
}

func newCompletionConsumerToken() (string, error) {
	token, err := assignment.NewAssignmentIdempotencyKey()
	if err != nil {
		return "", fmt.Errorf("generate completion consumer token: %w", err)
	}
	return "completion/" + token, nil
}

// InitializationError reports an error that prevents this detector from
// safely acquiring durable completion-event leases.
func (d *CompletionDetector) InitializationError() error {
	if d == nil {
		return errors.New("completion detector is nil")
	}
	return d.initializationErr
}

// SetTerminalReconciler configures the external release boundary used after a
// completion event has durably established its exact-generation barrier.
func (d *CompletionDetector) SetTerminalReconciler(reconciler TerminalReconciler) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.terminalReconciler = reconciler
	d.mu.Unlock()
}

// Watch starts continuous monitoring and returns a channel of completion events.
// The channel is closed when the context is cancelled.
func (d *CompletionDetector) Watch(ctx context.Context) <-chan CompletionEvent {
	events := make(chan CompletionEvent, 10)
	if err := d.InitializationError(); err != nil {
		slog.Error("completion detector disabled because its consumer identity is unavailable", "session", d.Session, "error", err)
		close(events)
		return events
	}

	go func() {
		defer close(events)

		ticker := time.NewTicker(d.Config.PollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.checkAll(ctx, events)
			}
		}
	}()

	return events
}

// checkAll checks all active assignments for completion
func (d *CompletionDetector) checkAll(ctx context.Context, events chan<- CompletionEvent) {
	if d.InitializationError() != nil || d.Store == nil {
		return
	}

	// Reload the store from disk before scanning. The detector is handed the
	// watch loop's store instance at construction, but post-startup dispatches
	// are recorded by a SEPARATE store instance in
	// internal/cli/assign.go::executeAssignmentsEnhanced (which does its own
	// LoadStore + Assign + Save). Without reloading, the detector's in-memory
	// view is frozen at startup: it never observes anything dispatched later,
	// so it never marks those beads completed and never releases their panes —
	// stale `assigned` records pile up and permanently mark every pane busy,
	// killing the autonomous loop after ~(pane count) dispatches. Reloading
	// here makes each tick observe the current on-disk assignment state. A
	// reload failure is non-fatal — fall back to the existing in-memory view.
	if err := d.Store.Load(); err != nil {
		slog.Warn("completion detector failed to reload assignment store; using in-memory view", "session", d.Session, "error", err)
	}
	for _, terminal := range d.Store.ListPendingCompletionEvents() {
		event, eventErr := completionEventFromDurableTerminal(terminal, nil)
		if eventErr != nil {
			slog.Warn("completion detector rejected pending completion event", "bead", terminal.BeadID, "error", eventErr)
			continue
		}
		if !d.emitCompletionEvent(ctx, terminal, event, events) {
			return
		}
	}

	assignments := d.Store.ListActive()
	for _, a := range assignments {
		if assignmentHasPendingTerminalOutcome(a) {
			event := completionEventFromPendingTerminal(a)
			applied, reconcileErr := d.reconcileTerminalBarrier(ctx, a)
			if reconcileErr != nil {
				slog.Warn("failed to resume assignment terminal reconciliation", "bead", a.BeadID, "error", reconcileErr)
				d.reportProblem(a, "terminal cleanup failed; inspect the claim and reservations", time.Now())
				if ctx.Err() != nil {
					return
				}
				continue
			}
			if applied {
				terminal := d.Store.Get(a.BeadID)
				event, reconcileErr = completionEventFromDurableTerminal(terminal, event)
				if reconcileErr != nil {
					slog.Warn("completion detector rejected reconciled completion event", "bead", a.BeadID, "error", reconcileErr)
					continue
				}
				if !d.emitCompletionEvent(ctx, terminal, event, events) {
					return
				}
			}
			continue
		}
		if !assignmentEligibleForCompletionScan(a) {
			d.reportUnscannedHold(a, time.Now())
			continue
		}
		select {
		case <-ctx.Done():
			return
		default:
			event, checkErr := d.checkAssignment(ctx, a)
			if checkErr != nil {
				if ctx.Err() != nil {
					// Shutdown landed mid-check: the pane lookups failed
					// because the scan was canceled, which says nothing
					// about the assignment.
					return
				}
				slog.Warn("completion detector rejected assignment", "bead", a.BeadID, "error", checkErr)
				d.reportProblem(a, "cannot verify the assigned pane; check its identity and session", time.Now())
				continue
			}
			if event != nil {
				applied, persistErr := d.persistCompletionEvent(ctx, a, event)
				if persistErr != nil {
					slog.Warn("failed to persist assignment completion", "bead", a.BeadID, "error", persistErr)
					d.reportProblem(a, "could not record completion; check the ledger, claim and reservations", time.Now())
					if ctx.Err() != nil {
						return
					}
					continue
				}
				if !applied {
					continue
				}

				terminal := d.Store.Get(a.BeadID)
				event, persistErr = completionEventFromDurableTerminal(terminal, event)
				if persistErr != nil {
					slog.Warn("completion detector rejected persisted completion event", "bead", a.BeadID, "error", persistErr)
					continue
				}
				if !d.emitCompletionEvent(ctx, terminal, event, events) {
					return
				}
			}
		}
	}
}

// Report each distinct condition once per minute per attempt. A new owner
// of the same physical pane must not inherit a previous owner's silence.
func (d *CompletionDetector) reportProblem(a *assignment.Assignment, reason string, now time.Time) {
	if d.Config.ReportProblem == nil || a == nil {
		return
	}
	key := assignmentAttemptKey(a) + ":" + reason
	d.mu.Lock()
	if until, exists := d.recentProblems[key]; exists && now.Before(until) {
		d.mu.Unlock()
		return
	}
	if d.recentProblems == nil {
		d.recentProblems = make(map[string]time.Time)
	}
	for k, until := range d.recentProblems {
		if !now.Before(until) {
			delete(d.recentProblems, k)
		}
	}
	d.recentProblems[key] = now.Add(time.Minute)
	d.mu.Unlock()
	d.Config.ReportProblem(a, reason)
}

func (d *CompletionDetector) reportUnscannedHold(a *assignment.Assignment, now time.Time) {
	if a == nil || d.Config.ReportProblem == nil || now.Sub(a.LastOperationAt()) < d.Config.IdleThreshold {
		return
	}
	switch {
	case a.DispatchState == assignment.DispatchSending:
		d.reportProblem(a, "delivery outcome unknown; verify receipt in the pane before clearing or retrying", now)
	case a.ClearState != assignment.ClearStateNone:
		d.reportProblem(a, "unfinished cleanup; inspect reservations and resume the original clear or handoff", now)
	case a.DispatchState == assignment.DispatchPending:
		d.reportProblem(a, "delivery pending; inspect the claim and retry the original assignment or clear it", now)
	default:
		d.reportProblem(a, "delivery state unverified; inspect the assignment before clearing it", now)
	}
}

func (d *CompletionDetector) persistCompletionEvent(ctx context.Context, observed *assignment.Assignment, event *CompletionEvent) (bool, error) {
	if d == nil || d.Store == nil || observed == nil || event == nil {
		return false, nil
	}
	terminalStatus := assignment.StatusCompleted
	reason := ""
	if event.IsFailed {
		terminalStatus = assignment.StatusFailed
		reason = event.FailReason
	}
	barrier, applied, err := d.Store.BeginTerminalReconciliationWithCompletionEventIfCurrent(ctx, observed, terminalStatus, reason)
	if err != nil || !applied {
		return false, err
	}
	if barrier != nil && barrier.ClearState == assignment.ClearStateNone && barrier.Status == terminalStatus && strings.TrimSpace(barrier.PendingCompletionEventID) != "" {
		// Cleanup may have completed in an earlier process before it could create
		// the outbox entry. The store has now durably backfilled that event; there
		// is no external lease/claim work to repeat.
		return true, nil
	}
	return d.reconcileTerminalBarrier(ctx, barrier)
}

func (d *CompletionDetector) reconcileTerminalBarrier(ctx context.Context, barrier *assignment.Assignment) (bool, error) {
	if d == nil || d.Store == nil || !assignmentHasPendingTerminalOutcome(barrier) {
		return false, nil
	}
	d.mu.RLock()
	reconciler := d.terminalReconciler
	d.mu.RUnlock()
	if reconciler != nil {
		applied, err := reconciler(ctx, barrier)
		if err != nil || !applied {
			return false, err
		}
		return d.terminalReconciliationFinished(barrier.BeadID)
	}
	if terminalReconciliationNeedsExternalCleanup(barrier) {
		return false, nil
	}
	if _, err := d.Store.RecordClearLeasesReleased(ctx, barrier.BeadID); err != nil {
		return false, err
	}
	if _, err := d.Store.RecordTerminalClaimReleased(ctx, barrier.BeadID); err != nil {
		return false, err
	}
	if err := d.Store.CompleteTerminalReconciliation(ctx, barrier.BeadID, barrier.PendingTerminalStatus, barrier.PendingTerminalReason); err != nil {
		return false, err
	}
	return d.terminalReconciliationFinished(barrier.BeadID)
}

func (d *CompletionDetector) terminalReconciliationFinished(beadID string) (bool, error) {
	if err := d.Store.LoadStrict(); err != nil {
		return false, fmt.Errorf("verify terminal reconciliation for %s: %w", beadID, err)
	}
	current := d.Store.Get(beadID)
	return current != nil && (current.Status == assignment.StatusCompleted || current.Status == assignment.StatusFailed) && current.ClearState == assignment.ClearStateNone, nil
}

func terminalReconciliationNeedsExternalCleanup(current *assignment.Assignment) bool {
	if current == nil {
		return false
	}
	return current.ClosedCleanupProject() != "" || strings.TrimSpace(current.ClaimActor) != "" || current.ReservationRequired ||
		len(current.ReservationIDs) > 0 || len(current.ReservedPaths) > 0 ||
		current.ReservationState == assignment.ReservationReserving || current.ReservationState == assignment.ReservationReserved ||
		current.ReservationState == assignment.ReservationUnknown
}

func assignmentHasPendingTerminalOutcome(current *assignment.Assignment) bool {
	return current != nil && current.ClearState != assignment.ClearStateNone &&
		(current.PendingTerminalStatus == assignment.StatusCompleted || current.PendingTerminalStatus == assignment.StatusFailed)
}

func completionEventFromPendingTerminal(current *assignment.Assignment) *CompletionEvent {
	startTime := current.AssignedAt
	if current.StartedAt != nil {
		startTime = *current.StartedAt
	}
	return &CompletionEvent{
		EventID:       current.PendingCompletionEventID,
		ConsumerToken: strings.TrimSpace(current.CompletionConsumerToken),
		Pane:          current.Pane,
		PaneID:        strings.TrimSpace(current.OccupancyKey),
		PaneTarget:    strings.TrimSpace(current.DispatchTarget),
		AgentType:     current.AgentType,
		BeadID:        current.BeadID,
		Timestamp:     time.Now(),
		Duration:      time.Since(startTime),
		IsFailed:      current.PendingTerminalStatus == assignment.StatusFailed,
		FailReason:    current.PendingTerminalReason,
	}
}

func completionEventFromDurableTerminal(current *assignment.Assignment, event *CompletionEvent) (*CompletionEvent, error) {
	if current == nil {
		return nil, nil
	}
	if event == nil {
		event = &CompletionEvent{}
	}
	startTime := current.AssignedAt
	if current.StartedAt != nil {
		startTime = *current.StartedAt
	}
	paneID, err := assignment.CanonicalPaneIdentity(current)
	if err != nil {
		return nil, err
	}
	event.EventID = strings.TrimSpace(current.PendingCompletionEventID)
	event.ConsumerToken = strings.TrimSpace(current.CompletionConsumerToken)
	event.Pane = current.Pane
	event.PaneID = paneID
	event.PaneTarget = strings.TrimSpace(current.DispatchTarget)
	event.AgentType = current.AgentType
	event.BeadID = current.BeadID
	event.IsFailed = current.Status == assignment.StatusFailed
	event.FailReason = current.FailReason
	detectedAt := event.Timestamp
	if current.CompletionDetectedAt != nil {
		detectedAt = *current.CompletionDetectedAt
	} else if detectedAt.IsZero() {
		detectedAt = time.Now()
	}
	event.Timestamp = detectedAt
	event.Duration = detectedAt.Sub(startTime)
	if event.Duration < 0 {
		event.Duration = 0
	}
	return event, nil
}

func (d *CompletionDetector) emitCompletionEvent(ctx context.Context, observed *assignment.Assignment, event *CompletionEvent, events chan<- CompletionEvent) bool {
	if event == nil || observed == nil || strings.TrimSpace(event.EventID) == "" ||
		(observed.Status != assignment.StatusCompleted && observed.Status != assignment.StatusFailed) ||
		strings.TrimSpace(observed.PendingCompletionEventID) != strings.TrimSpace(event.EventID) {
		return true
	}
	now := time.Now()
	d.mu.Lock()
	recentlyEmitted := d.eventRecordedRecentlyLocked(observed, now)
	d.mu.Unlock()
	if recentlyEmitted {
		return true
	}
	claimed, acquired, claimErr := d.Store.ClaimPendingCompletionEvent(
		ctx, observed.BeadID, event.EventID, d.consumerToken, d.Config.CompletionLeaseDuration,
	)
	if claimErr != nil {
		if ctx.Err() != nil {
			return false
		}
		slog.Warn("completion detector failed to claim pending event", "bead", observed.BeadID, "event_id", event.EventID, "error", claimErr)
		return true
	}
	if !acquired {
		return true
	}
	observed = claimed
	event.ConsumerToken = d.consumerToken
	event.LeaseDuration = d.Config.CompletionLeaseDuration
	d.mu.Lock()
	if !d.recordEventLocked(observed, now) {
		d.mu.Unlock()
		return true
	}
	delete(d.activityTracker, assignmentTargetKey(observed))
	d.mu.Unlock()

	select {
	case events <- *event:
		return true
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.recentEvents, assignmentAttemptKey(observed))
		d.mu.Unlock()
		return false
	}
}

func assignmentEligibleForCompletionScan(a *assignment.Assignment) bool {
	if a == nil || a.ClearState != assignment.ClearStateNone {
		return false
	}
	return a.Status == assignment.StatusAssigned || a.Status == assignment.StatusWorking
}

// checkAssignment checks a single assignment for completion
func (d *CompletionDetector) checkAssignment(ctx context.Context, a *assignment.Assignment) (*CompletionEvent, error) {
	physicalTarget, err := assignment.CanonicalPaneIdentity(a)
	if err != nil {
		return nil, err
	}
	startTime := a.AssignedAt
	if a.StartedAt != nil {
		startTime = *a.StartedAt
	}

	// 1. Check if pane exists
	paneActivities, localInventoryErr := tmux.GetPanesWithActivityContext(ctx, d.Session)
	panes := make([]tmux.Pane, 0, len(paneActivities))
	for _, activity := range paneActivities {
		panes = append(panes, activity.Pane)
	}

	observationSession := d.Session
	pane, err := resolveAssignmentPane(d.Session, a, panes)
	if localInventoryErr != nil || err != nil {
		if errors.Is(err, assignment.ErrPaneIdentityMigrationRequired) {
			return nil, err
		}
		// Moving a pane to another session preserves its physical identity
		// and running agent. Session-local absence cannot authorize releasing
		// that agent's assignment, claim, or file reservations.
		allPanes, inventoryErr := tmux.GetAllPanesContext(ctx)
		if inventoryErr != nil {
			return nil, fmt.Errorf("verify missing assignment pane %s across tmux sessions: %w", physicalTarget, errors.Join(localInventoryErr, inventoryErr))
		}
		found := false
		for session, sessionPanes := range allPanes {
			for _, candidate := range sessionPanes {
				if candidate.ID == physicalTarget {
					if found || strings.TrimSpace(session) == "" {
						return nil, fmt.Errorf("assignment pane %s has ambiguous session ownership", physicalTarget)
					}
					pane, observationSession, found = candidate, session, true
				}
			}
		}
		if !found {
			return &CompletionEvent{
				Pane:       a.Pane,
				PaneTarget: strings.TrimSpace(a.DispatchTarget),
				AgentType:  a.AgentType,
				BeadID:     a.BeadID,
				Method:     MethodPaneLost,
				Timestamp:  time.Now(),
				Duration:   time.Since(startTime),
				IsFailed:   true,
				FailReason: fmt.Sprintf("pane target cannot be resolved safely: %v", errors.Join(localInventoryErr, err)),
			}, nil
		}
		if pane.Type.Canonical() != tmux.AgentType(a.AgentType).Canonical() {
			return nil, fmt.Errorf("assignment pane %s changed agent type from %s to %s", physicalTarget, a.AgentType, pane.Type)
		}
		// A physical pane ID survives moves, but can be reused after a tmux
		// server restart. Preserve any process/owner evidence recorded by the
		// original session instead of adopting an unrelated replacement.
		registry, registryErr := agentmail.LoadSessionAgentRegistry(d.Session, d.Config.ProjectDir)
		if registryErr != nil {
			return nil, fmt.Errorf("load original owner registry for assignment pane %s: %w", physicalTarget, registryErr)
		}
		if registry != nil {
			if expectedPID := registry.PanePID(physicalTarget); expectedPID > 0 && pane.PID != expectedPID {
				return nil, fmt.Errorf("assignment pane %s changed process from %d to %d", physicalTarget, expectedPID, pane.PID)
			}
			if owner, ok := registry.GetAgentByID(physicalTarget); ok && a.AgentName != "" && owner != a.AgentName {
				return nil, fmt.Errorf("assignment pane %s changed registered owner from %s to %s", physicalTarget, a.AgentName, owner)
			}
		}
	}
	target := pane.ID
	if target == "" {
		target = fmt.Sprintf("%s:%s", d.Session, pane.Ref().Physical())
	}

	// 2. Check bead status via br (most reliable)
	if d.isBrAvailable() {
		if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
			output, _ := tmux.CapturePaneOutputContext(ctx, target, d.Config.CaptureLines)
			return &CompletionEvent{
				Pane:       a.Pane,
				PaneID:     pane.ID,
				PaneTarget: pane.Ref().Physical(),
				AgentType:  a.AgentType,
				BeadID:     a.BeadID,
				Method:     MethodBeadClosed,
				Timestamp:  time.Now(),
				Duration:   time.Since(startTime),
				Output:     truncateOutput(output, 500),
			}, nil
		}
	}

	// 3. Capture pane output for pattern/idle detection
	output, err := tmux.CapturePaneOutputContext(ctx, target, d.Config.CaptureLines)
	if err != nil {
		// Can't capture, rely on bead polling
		return nil, nil
	}
	paneActivity := tmux.PaneActivity{Pane: pane}
	for _, activity := range paneActivities {
		if activity.Pane.ID == pane.ID {
			paneActivity = activity
			break
		}
	}
	paneObservation := d.observer.ObservePaneCapture(observationSession, paneActivity, output, nil)
	if assignmentObservationShowsWorking(a, paneObservation) {
		applied, err := d.Store.MarkWorkingIfCurrent(ctx, a)
		if err != nil {
			slog.Warn("completion detector failed to mark assignment working", "bead", a.BeadID, "pane_id", pane.ID, "error", err)
		} else if applied {
			a.Status = assignment.StatusWorking
		}
	}

	if event := d.checkIdleHold(ctx, a, startTime, paneObservation); event != nil {
		event.PaneID = pane.ID
		event.PaneTarget = pane.Ref().Physical()
		return event, nil
	}

	// 4. Failure wording is diagnostic, not proof that the current turn has
	// stopped. Prompts and old tool output routinely contain phrases such as
	// "blocked by" and "failed to" while the agent is still working. Only a
	// confirmed current error may turn that wording into immediate terminal
	// cleanup; ambiguous idle text remains subject to the idle threshold below.
	if reason := d.confirmedFailureReason(output, paneObservation); reason != "" {
		return &CompletionEvent{
			Pane:       a.Pane,
			PaneID:     pane.ID,
			PaneTarget: pane.Ref().Physical(),
			AgentType:  a.AgentType,
			BeadID:     a.BeadID,
			Method:     MethodPatternMatch,
			Timestamp:  time.Now(),
			Duration:   time.Since(startTime),
			Output:     truncateOutput(output, 500),
			IsFailed:   true,
			FailReason: reason,
		}, nil
	}

	// 5. Check for completion patterns — but ONLY as a SUCCESS when an
	// authoritative bead-closed check confirms it. The completion patterns
	// (e.g. `br\s+close`) also match the dispatch prompt's OWN ECHO: the
	// prompt text tells the agent to run `br close <id>`, so a crashed or slow
	// agent whose pane still shows the un-acted-on prompt would otherwise be
	// declared complete — silently dropping its work and (because completed
	// beads are suppressed from re-dispatch) stranding the bead forever. We
	// require br to report the bead actually closed before trusting the
	// pattern. When br is unavailable we cannot confirm, so we do NOT mark a
	// pattern-only match complete (a false completion is far worse than a
	// late one — the bead keeps getting watched and eventually times out).
	if d.matchCompletionPatterns(output) {
		if d.isBrAvailable() {
			if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
				return &CompletionEvent{
					Pane:       a.Pane,
					PaneID:     pane.ID,
					PaneTarget: pane.Ref().Physical(),
					AgentType:  a.AgentType,
					BeadID:     a.BeadID,
					Method:     MethodPatternMatch,
					Timestamp:  time.Now(),
					Duration:   time.Since(startTime),
					Output:     truncateOutput(output, 500),
				}, nil
			}
		}
		// Pattern matched but the bead is not (yet) closed: treat as not-done.
		// This is the prompt-echo case — keep watching rather than completing.
	}

	// 6. Check idle detection. An idle/stalled timeout is NOT a success: it
	// means the agent stopped producing output. If its bead is genuinely
	// closed, step 2 (or step 5) would already have reported a success this
	// tick, so reaching here with an idle timeout means the work is NOT done.
	// Re-confirm against br to be safe (the bead may have closed between the
	// step-2 check and now), then report FAILED so the pane is released and
	// the bead can be reassigned instead of being silently marked complete.
	if event := d.checkIdleWhenSafe(a, output, startTime, paneObservation); event != nil {
		event.PaneID = pane.ID
		event.PaneTarget = pane.Ref().Physical()
		if d.isBrAvailable() {
			if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
				event.Method = MethodBeadClosed
				event.IsFailed = false
				event.FailReason = ""
				return event, nil
			}
		}
		event.IsFailed = true
		event.FailReason = fmt.Sprintf("agent idle for %s with bead %s still open (stalled or crashed)", d.Config.IdleThreshold, a.BeadID)
		return event, nil
	}

	return nil, nil
}

// A tracker gate by itself cannot prove that an agent stopped working.
// Only the canonical idle observation permits early retirement. Use the
// ordinary failed-event path so the durable ledger still checks the exact
// generation and reconciles its leases and claim before freeing the pane.
func (d *CompletionDetector) checkIdleHold(ctx context.Context, a *assignment.Assignment, start time.Time, observation statuspkg.PaneObservation) *CompletionEvent {
	if d.Config.IdleHoldReason == nil || !filepath.IsAbs(d.Config.ProjectDir) ||
		!assignmentEligibleForCompletionScan(a) || a.DispatchState != assignment.DispatchSent ||
		strings.TrimSpace(a.ClaimActor) == "" || !observation.SafeToDispatch() {
		return nil
	}
	observed := observation.Current.ObservedAt
	deadline := observed.Add(statuspkg.DispatchObservationMaxAge)
	now := time.Now()
	if observed.After(now) || !now.Before(deadline) {
		return nil
	}
	checkCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	reason, err := d.Config.IdleHoldReason(checkCtx, d.Config.ProjectDir, a)
	if err != nil || reason == "" || checkCtx.Err() != nil || !time.Now().Before(deadline) {
		return nil
	}
	return &CompletionEvent{
		Pane: a.Pane, AgentType: a.AgentType, BeadID: a.BeadID,
		Method: MethodTrackerHold, Timestamp: time.Now(), Duration: time.Since(start),
		IsFailed: true, FailReason: reason,
	}
}

func assignmentObservationShowsWorking(a *assignment.Assignment, observation statuspkg.PaneObservation) bool {
	return a != nil && a.Status == assignment.StatusAssigned &&
		observation.Current.Freshness == statuspkg.FreshnessFresh &&
		observation.Current.Error == "" &&
		observation.Current.Status.State == statuspkg.StateWorking &&
		statuspkg.ObservationConfidenceIsActionable(observation.Current.Confidence)
}

func (d *CompletionDetector) confirmedFailureReason(output string, observation statuspkg.PaneObservation) string {
	current := observation.Current
	if observation.Metadata.RotationToken != "" || current.Freshness != statuspkg.FreshnessFresh ||
		current.Error != "" || current.Status.State != statuspkg.StateError ||
		current.Status.ErrorType == statuspkg.ErrorNone || !statuspkg.ObservationConfidenceIsActionable(current.Confidence) {
		return ""
	}
	return d.matchFailurePatterns(output)
}

// checkIdleWhenSafe starts and advances the inactivity timer only while the
// canonical current observation is fresh, confident, and idle. Active,
// unknown, stale, and weak-heuristic output clears the timer so unchanged
// scrollback can never fail work that SessionObserver still classifies busy.
func (d *CompletionDetector) checkIdleWhenSafe(a *assignment.Assignment, output string, startTime time.Time, observation statuspkg.PaneObservation) *CompletionEvent {
	if !observation.SafeToDispatch() {
		d.mu.Lock()
		delete(d.activityTracker, assignmentTargetKey(a))
		d.mu.Unlock()
		return nil
	}
	return d.checkIdle(a, output, startTime)
}

func assignmentAttemptKey(a *assignment.Assignment) string {
	if a == nil {
		return ""
	}
	if idempotencyKey := strings.TrimSpace(a.IdempotencyKey); idempotencyKey != "" {
		return fmt.Sprintf("%s:%s:%s", a.BeadID, assignmentTargetKey(a), idempotencyKey)
	}

	timestamp := a.AssignedAt
	if timestamp.IsZero() {
		if a.StartedAt != nil {
			timestamp = *a.StartedAt
		} else {
			return fmt.Sprintf("%s:%s", a.BeadID, assignmentTargetKey(a))
		}
	}
	return fmt.Sprintf("%s:%s:%s", a.BeadID, assignmentTargetKey(a), timestamp.UTC().Format(time.RFC3339Nano))
}

func assignmentTargetKey(a *assignment.Assignment) string {
	target, _ := assignment.CanonicalPaneIdentity(a)
	return target
}

func resolveAssignmentPane(session string, a *assignment.Assignment, panes []tmux.Pane) (tmux.Pane, error) {
	if a == nil {
		return tmux.Pane{}, fmt.Errorf("assignment is required")
	}
	target, err := assignment.CanonicalPaneIdentity(a)
	if err != nil {
		return tmux.Pane{}, err
	}
	if prefix := strings.TrimSpace(session) + ":"; target != "" && strings.HasPrefix(target, prefix) {
		target = strings.TrimPrefix(target, prefix)
	}
	resolved, err := tmux.ResolvePaneSelectors(panes, []string{target}, true)
	if err != nil {
		return tmux.Pane{}, err
	}
	return resolved[0], nil
}

func (d *CompletionDetector) pruneExpiredRecentEventsLocked(now time.Time) {
	if len(d.recentEvents) == 0 {
		return
	}
	for key, lastEvent := range d.recentEvents {
		if now.Sub(lastEvent) >= d.Config.DedupWindow {
			delete(d.recentEvents, key)
		}
	}
}

func (d *CompletionDetector) recordEventLocked(a *assignment.Assignment, now time.Time) bool {
	d.pruneExpiredRecentEventsLocked(now)
	key := assignmentAttemptKey(a)
	lastEvent, exists := d.recentEvents[key]
	if exists && now.Sub(lastEvent) < d.Config.DedupWindow {
		return false
	}
	d.recentEvents[key] = now
	return true
}

func (d *CompletionDetector) eventRecordedRecentlyLocked(a *assignment.Assignment, now time.Time) bool {
	d.pruneExpiredRecentEventsLocked(now)
	lastEvent, exists := d.recentEvents[assignmentAttemptKey(a)]
	return exists && now.Sub(lastEvent) < d.Config.DedupWindow
}

// isBrAvailable checks if the br CLI is available (cached)
func (d *CompletionDetector) isBrAvailable() bool {
	d.mu.RLock()
	if d.brAvailable != nil {
		result := *d.brAvailable
		d.mu.RUnlock()
		return result
	}
	d.mu.RUnlock()

	// Check availability
	d.mu.Lock()
	defer d.mu.Unlock()

	// Double-check after acquiring write lock
	if d.brAvailable != nil {
		return *d.brAvailable
	}

	_, err := exec.LookPath("br")
	available := err == nil
	d.brAvailable = &available

	if !available && d.Config.GracefulDegrading {
		slog.Debug("completion detector using fallback detection because br CLI is unavailable", "session", d.Session)
	}

	return available
}

// checkBeadClosed uses br CLI to check if a bead is closed
func (d *CompletionDetector) checkBeadClosed(ctx context.Context, beadID string) (bool, error) {
	if ctx == nil {
		return false, errors.New("completion tracker context is required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := d.InitializationError(); err != nil {
		return false, err
	}
	if d.Config.ProjectDir == "" {
		return false, errors.New("completion tracker requires an explicit project directory")
	}
	maxRetries := 0
	if d.Config.RetryOnError {
		maxRetries = d.Config.MaxRetries
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		closed, err := checkBeadClosedOnce(ctx, d.Config.ProjectDir, beadID)
		if err == nil {
			return closed, nil
		}
		lastErr = err
		if attempt == maxRetries {
			break
		}
		if err := waitForRetry(ctx, d.Config.RetryInterval); err != nil {
			return false, err
		}
	}

	return false, lastErr
}

func checkBeadClosedOnce(ctx context.Context, projectDir, beadID string) (bool, error) {
	if ctx == nil {
		return false, errors.New("completion tracker context is required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !filepath.IsAbs(projectDir) {
		return false, errors.New("completion tracker requires an absolute project directory")
	}
	cmd := exec.CommandContext(ctx, "br", "show", beadID, "--json")
	if err := worksource.BindBeadsCommand(cmd, projectDir); err != nil {
		return false, fmt.Errorf("bind completion tracker: %w", err)
	}
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.Output()
	if contextErr := ctx.Err(); contextErr != nil {
		return false, contextErr
	}
	if err != nil {
		return false, err
	}

	// `br show --json` includes related records such as dependents, each with
	// its own status. Searching the whole JSON text made an open assignment look
	// complete whenever any dependent was closed. Decode the returned records
	// and inspect only the requested bead's top-level record.
	var records []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(output, &records); err != nil {
		return false, fmt.Errorf("decode br show response for %q: %w", beadID, err)
	}
	for _, record := range records {
		if record.ID == beadID {
			return record.Status == "closed", nil
		}
	}
	return false, fmt.Errorf("br show response did not contain requested bead %q", beadID)
}

func waitForRetry(ctx context.Context, interval time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if interval <= 0 {
		return nil
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// matchCompletionPatterns checks output against completion patterns
func (d *CompletionDetector) matchCompletionPatterns(output string) bool {
	d.mu.RLock()
	patterns := d.Patterns
	d.mu.RUnlock()

	for _, re := range patterns {
		if re.MatchString(output) {
			return true
		}
	}
	return false
}

// matchFailurePatterns checks output against failure patterns, returns matched reason
func (d *CompletionDetector) matchFailurePatterns(output string) string {
	d.mu.RLock()
	patterns := d.FailPattern
	d.mu.RUnlock()

	for _, re := range patterns {
		if match := re.FindString(output); match != "" {
			return match
		}
	}
	return ""
}

// checkIdle detects completion via inactivity
func (d *CompletionDetector) checkIdle(a *assignment.Assignment, output string, startTime time.Time) *CompletionEvent {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := assignmentAttemptKey(a)
	targetKey := assignmentTargetKey(a)
	state, exists := d.activityTracker[targetKey]
	if !exists || state.assignmentKey != key {
		state = &activityState{
			assignmentKey:  key,
			lastOutputTime: time.Now(),
			lastOutput:     output,
			burstActive:    true, // Start active so we can detect if it never outputs anything
			burstStarted:   time.Now(),
		}
		d.activityTracker[targetKey] = state
		return nil
	}

	// Check if output changed
	if output != state.lastOutput {
		// Activity detected
		state.lastOutput = output
		state.lastOutputTime = time.Now()

		// Check for activity burst start
		if !state.burstActive {
			state.burstActive = true
			state.burstStarted = time.Now()
		}
		return nil
	}

	// Output unchanged - check for idle timeout after burst
	if state.burstActive && time.Since(state.lastOutputTime) >= d.Config.IdleThreshold {
		// Keep this attempt armed until emitCompletionEvent has claimed
		// the durable event. A failed write must not require new output
		// from the very pane that has stopped producing it.
		return &CompletionEvent{
			Pane:       a.Pane,
			PaneTarget: strings.TrimSpace(a.DispatchTarget),
			AgentType:  a.AgentType,
			BeadID:     a.BeadID,
			Method:     MethodIdle,
			Timestamp:  time.Now(),
			Duration:   time.Since(startTime),
			Output:     truncateOutput(output, 500),
		}
	}

	return nil
}

// truncateOutput limits output to maxLen characters
func truncateOutput(output string, maxLen int) string {
	if len(output) <= maxLen {
		return output
	}
	return "..." + output[len(output)-maxLen:]
}
