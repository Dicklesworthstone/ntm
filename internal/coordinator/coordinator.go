// Package coordinator implements active session coordination for multi-agent workflows.
// It transforms the NTM session coordinator from a passive identity holder to an
// active coordinator that monitors agents, detects conflicts, and assigns work.
package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

var (
	getPanesWithActivity         = tmux.GetPanesWithActivityContext
	captureForHealthCheckWithCtx = tmux.CaptureForHealthCheckContext
)

// SessionCoordinator manages agent coordination for a tmux session.
type SessionCoordinator struct {
	mu sync.RWMutex

	// Identity
	session    string // tmux session name
	agentName  string // Agent Mail identity (e.g., "OrangeFox")
	projectKey string // Absolute path to working directory

	// Clients
	mailClient        *agentmail.Client
	reservationClient coordinatorReservationClient

	atomicCoordinatorFactory    func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator
	assignWorkFn                func(context.Context) ([]AssignmentResult, error)
	actionableRecommendationsFn func(context.Context, string, int) ([]bv.TriageRecommendation, error)
	workItemStatusFn            func(context.Context, string) (string, error)
	workItemDetailsFn           func(context.Context, string) (*bv.BeadAssignmentDetails, error)
	claimBeadForAssignmentFn    func(context.Context, string, string, string, []string) (bv.BeadClaimResult, error)
	releaseWorkItemClaimFn      func(context.Context, string, string, string) (bool, error)
	allPanesForRecoveryFn       func(context.Context) (map[string][]tmux.Pane, error)
	operatorGatedLabels         []string
	// labelAgentTypes is the `[assign] label_agent_types` routing policy,
	// captured with the operator gates at construction (ntm#415).
	labelAgentTypes assignmentstore.LabelAgentTypes

	// dispatchDeliveryProbeFn is the test seam for the mailbox probe that
	// decides whether a stranded dispatch actually landed (ntm#304). Nil uses
	// the real Agent Mail inbox probe.
	dispatchDeliveryProbeFn dispatchDeliveryProbe

	// Agent tracking
	agents     map[string]*AgentState
	lastUpdate time.Time

	// Physical pane topology from the most recent *successful* whole-session
	// observation: every pane tmux listed, including panes carrying no agent
	// and panes whose agent type could not be identified. This is deliberately
	// a different set from `agents`, which drops user/unknown panes and so
	// cannot answer "does this pane still exist?" (ntm#304).
	//
	// livePaneTopologyValid is false until the first successful observation and
	// is cleared again whenever a whole-session observation fails, so an
	// absence is never inferred from a snapshot we could not take.
	// deadPaneIDs records explicit pane_dead evidence from that same observation.
	// Retained dead panes remain in physical topology but cannot receive work.
	livePaneIDs           map[string]struct{}
	deadPaneIDs           map[string]struct{}
	livePaneTopologyAt    time.Time
	livePaneTopologyValid bool

	// Monitors
	monitor *AgentMonitor

	// Context rotation trigger (bd-rpmg8). Nil unless
	// config.RotationUsageThreshold > 0; created lazily on the first cycle.
	rotation *rotationChecker

	// CAAM auto-failover trigger (bd-um3uy). Nil unless
	// [integrations.caam] auto_failover is true; created lazily on the
	// first cycle.
	caamFailover *failoverChecker

	// Agent Mail idle-pane nudge trigger (GH#231). Nil unless [coordinator]
	// mail_nudge is true AND an Agent Mail client exists; created lazily on
	// the first cycle.
	mailNudge *mailNudgeChecker

	// Conflict handling (bd-ws2-wire-or-delete-ykmcz.1). The detector is
	// created lazily on the first cycle where a conflict flag is enabled;
	// detectConflictsFn is a test seam. lastConflictOutcome implements the
	// per-conflicting-pair cooldown.
	conflictDetector    *ConflictDetector
	detectConflictsFn   func(context.Context) ([]Conflict, error)
	lastConflictOutcome map[string]time.Time

	// Configuration
	config CoordinatorConfig
	// completionEvents is enabled only by a caller with a durable event
	// consumer, such as assign --watch. Standalone coordination has no such
	// consumer and must not leave unacknowledgeable completion barriers.
	completionEvents bool

	// Full NTM config, when the caller has one loaded. Only used by the
	// context rotation trigger (replacement launch commands and
	// [context_rotation] tunables); nil is fine.
	ntmConfig *config.Config

	// promptContext enriches each fresh auto-assignment with CASS history
	// and CM rules before its durable intent is recorded. The caller
	// resolves it from [cass.context] and [memory] send_injection; the zero
	// value disables enrichment.
	promptContext robot.PromptContextOptions

	// Event channel for coordination actions
	events chan CoordinatorEvent

	// Control
	run      *coordinatorRun
	started  bool
	stopping bool
}

// coordinatorRun owns one start/stop generation, including the synchronous
// initial observation. Stop cancels that observation and every background
// action before joining them. A separate wait group per generation prevents a
// retry from being joined or canceled by a previous Stop caller.
type coordinatorRun struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	finish sync.Once
}

// AgentState tracks the current state of an agent pane.
type AgentState = robot.CoordinatorAgentState

// CoordinatorConfig holds configuration for the coordinator.
type CoordinatorConfig struct {
	// Monitoring
	PollInterval   time.Duration `toml:"poll_interval"`   // How often to poll agent status (default: 5s)
	DigestInterval time.Duration `toml:"digest_interval"` // How often to send digests (default: 5m)

	// Work assignment
	AutoAssign     bool    `toml:"auto_assign"`      // Automatically assign work to idle agents
	IdleThreshold  float64 `toml:"idle_threshold"`   // Seconds of inactivity before considering idle
	AssignOnlyIdle bool    `toml:"assign_only_idle"` // Only assign to truly idle agents

	// Conflict handling
	ConflictNotify    bool `toml:"conflict_notify"`    // Notify when conflicts detected
	ConflictNegotiate bool `toml:"conflict_negotiate"` // Attempt automatic conflict resolution

	// Agent Mail
	SendDigests bool   `toml:"send_digests"` // Send periodic digests to human
	HumanAgent  string `toml:"human_agent"`  // Agent name to send digests to (default: "Human")
	MailNudge   bool   `toml:"mail_nudge"`   // Prompt idle panes that have unread Agent Mail

	// Mail nudge tunables (GH#231). These mirror the [coordinator]
	// nudge_cooldown_seconds / nudge_message config keys; the CLI populates
	// them from config.Coordinator when starting a coordinator. A
	// non-positive cooldown falls back to the fixed 60s default; an empty
	// message uses the built-in nudge prompt.
	NudgeCooldown time.Duration `toml:"-"`
	NudgeMessage  string        `toml:"-"`

	// Context rotation trigger (bd-rpmg8). These mirror the [rotation]
	// usage_percent_threshold / auto_confirm config keys (NOT [coordinator]);
	// the CLI populates them from config.Rotation when starting a coordinator.
	// Zero threshold (the default) keeps the trigger fully off: no transcript
	// probing, no new subprocess calls, no behavior change.
	RotationUsageThreshold float64 `toml:"-"`
	RotationAutoConfirm    bool    `toml:"-"`
}

// MinPollInterval is the minimum allowed poll interval to prevent ticker panics.
// time.NewTicker requires a positive duration.
const MinPollInterval = 100 * time.Millisecond

// MinDigestInterval is the minimum allowed digest interval.
const MinDigestInterval = 10 * time.Second

// DefaultCoordinatorConfig returns sensible defaults. Every action that
// messages agents or admits work is opt-in: each session monitor hosts a
// coordinator, so a default-on action would run in every spawned session.
// ConflictNotify in particular mails every holder of overlapping reservations
// project-wide (other sessions' agents included) at high importance, again
// per persisting pair after each cooldown.
func DefaultCoordinatorConfig() CoordinatorConfig {
	return CoordinatorConfig{
		PollInterval:      5 * time.Second,
		DigestInterval:    5 * time.Minute,
		AutoAssign:        false, // Disabled by default - opt-in
		IdleThreshold:     30.0,
		AssignOnlyIdle:    true,
		ConflictNotify:    false, // Disabled by default - opt-in
		ConflictNegotiate: false, // Manual resolution by default
		SendDigests:       false, // Disabled by default
		HumanAgent:        "Human",
		MailNudge:         false, // Disabled by default - prompts a pane
		NudgeCooldown:     defaultMailNudgeCooldown,
	}
}

// CoordinatorEventType represents types of coordinator events.
type CoordinatorEventType string

const (
	EventAgentIdle        CoordinatorEventType = "agent_idle"
	EventAgentBusy        CoordinatorEventType = "agent_busy"
	EventAgentError       CoordinatorEventType = "agent_error"
	EventAgentRecovered   CoordinatorEventType = "agent_recovered"
	EventConflictDetected CoordinatorEventType = "conflict_detected"
	// EventConflictReleaseRequested marks a negotiation request SENT: the
	// engine asked the losing holder to release. It is NOT proof the holder
	// complied — the reservation may stay held. The old name for this event
	// ("conflict_resolved") over-claimed exactly that, so it was renamed
	// (bd-izuqq.2); nothing currently verifies an actual release, and no
	// event asserts one.
	EventConflictReleaseRequested CoordinatorEventType = "conflict_release_requested"
	EventWorkAssigned             CoordinatorEventType = "work_assigned"
	EventDigestSent               CoordinatorEventType = "digest_sent"
	EventDigestFailed             CoordinatorEventType = "digest_failed"
)

// CoordinatorEvent represents an event from the coordinator.
type CoordinatorEvent struct {
	Type      CoordinatorEventType `json:"type"`
	Timestamp time.Time            `json:"timestamp"`
	AgentID   string               `json:"agent_id,omitempty"`
	Details   map[string]any       `json:"details,omitempty"`
}

type busCoordinatorEvent struct {
	events.BaseEvent
	AgentID  string         `json:"agent_id,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
	PrevType string         `json:"prev_status,omitempty"`
	NewType  string         `json:"new_status,omitempty"`
}

// New creates a new SessionCoordinator.
func New(session, projectKey string, mailClient *agentmail.Client, agentName string) *SessionCoordinator {
	c := &SessionCoordinator{
		session:             session,
		agentName:           agentName,
		projectKey:          projectKey,
		mailClient:          mailClient,
		operatorGatedLabels: append([]string(nil), bv.OperatorGatedLabelsForProject(projectKey)...),
		labelAgentTypes:     bv.LabelAgentTypesForProject(projectKey),
		agents:              make(map[string]*AgentState),
		config:              DefaultCoordinatorConfig(),
		events:              make(chan CoordinatorEvent, 100),
	}
	if mailClient != nil {
		c.reservationClient = mailClient
	}
	return c
}

// WithConfig sets the coordinator configuration.
func (c *SessionCoordinator) WithConfig(cfg CoordinatorConfig) *SessionCoordinator {
	c.config = cfg
	return c
}

// WithNTMConfig provides the loaded NTM config for subsystems that need more
// than CoordinatorConfig (currently only the context rotation trigger). Nil
// is accepted and keeps built-in defaults.
func (c *SessionCoordinator) WithNTMConfig(cfg *config.Config) *SessionCoordinator {
	c.ntmConfig = cfg
	return c
}

// WithPromptContext enables CASS history and CM rule enrichment of fresh
// auto-assignment prompts, using the same resolved options as --robot-send.
// Recovery of a recorded intent always replays its recorded prompt.
func (c *SessionCoordinator) WithPromptContext(opts robot.PromptContextOptions) *SessionCoordinator {
	c.promptContext = opts
	return c
}

// WithCompletionEvents preserves task completion in the assignment outbox
// before maintenance releases its leases. Only callers that consume and
// acknowledge those events may enable this option. Set it before maintenance
// starts; ordinary coordinator commands leave it disabled.
func (c *SessionCoordinator) WithCompletionEvents() *SessionCoordinator {
	c.completionEvents = true
	return c
}

// Start begins coordinator operations.
func (c *SessionCoordinator) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.run != nil {
		c.mu.Unlock()
		return errors.New("coordinator already started")
	}

	// Validate and fix interval configuration to prevent ticker panics.
	// time.NewTicker requires a positive duration.
	if c.config.PollInterval < MinPollInterval {
		c.config.PollInterval = DefaultCoordinatorConfig().PollInterval
	}
	if c.config.DigestInterval < MinDigestInterval {
		c.config.DigestInterval = DefaultCoordinatorConfig().DigestInterval
	}

	runCtx, cancel := context.WithCancel(ctx)
	run := &coordinatorRun{cancel: cancel}
	// Keep the count positive while startup may still add the worker loops.
	// Stop must join startup even when an external reader ignores cancellation.
	run.wg.Add(1)
	c.run = run
	c.started = true
	c.stopping = false
	c.mu.Unlock()

	// Perform initial update synchronously to ensure state is ready. A coordinator
	// that cannot observe its target session must not announce a healthy runtime.
	err := c.Observe(runCtx)
	if err == nil {
		err = runCtx.Err()
	}
	if err != nil {
		cancel()
		run.wg.Done()
		c.finishRun(run)
		return fmt.Errorf("initial coordinator observation: %w", err)
	}

	// Start monitoring goroutine
	run.wg.Add(1)
	go func() {
		defer run.wg.Done()
		c.monitorLoop(runCtx)
	}()

	// Start digest goroutine if enabled
	if c.config.SendDigests {
		run.wg.Add(1)
		go func() {
			defer run.wg.Done()
			c.digestLoop(runCtx)
		}()
	}
	run.wg.Done()

	return nil
}

// Stop halts coordinator operations.
func (c *SessionCoordinator) Stop() {
	c.mu.Lock()
	run := c.run
	if run == nil {
		c.mu.Unlock()
		return
	}
	c.started = false
	c.stopping = true
	run.cancel()
	c.mu.Unlock()

	c.finishRun(run)
}

func (c *SessionCoordinator) finishRun(run *coordinatorRun) {
	run.finish.Do(func() {
		run.wg.Wait()
		c.mu.Lock()
		mailNudge := c.mailNudge
		caamFailover := c.caamFailover
		c.mu.Unlock()
		if mailNudge != nil {
			_ = mailNudge.Close()
		}
		if caamFailover != nil {
			_ = caamFailover.Close()
		}
		c.mu.Lock()
		c.mailNudge = nil
		c.caamFailover = nil
		c.run = nil
		c.started = false
		c.stopping = false
		c.mu.Unlock()
	})
}

// GetAgents returns the current state of all tracked agents.
func (c *SessionCoordinator) GetAgents() map[string]*AgentState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make(map[string]*AgentState, len(c.agents))
	for k, v := range c.agents {
		agentCopy := *v
		result[k] = &agentCopy
	}
	return result
}

// GetIdleAgents returns agents that are idle and available for work.
func (c *SessionCoordinator) GetIdleAgents() []*AgentState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var idle []*AgentState
	now := time.Now()
	for _, agent := range c.agents {
		if agent.Status == robot.StateWaiting && agent.Healthy && agent.SafeToDispatch &&
			agent.ObservationFreshness == status.FreshnessFresh &&
			status.DispatchObservationIsCurrent(agent.ObservedAt, now) {
			if time.Since(agent.LastActivity).Seconds() >= c.config.IdleThreshold {
				agentCopy := *agent
				idle = append(idle, &agentCopy)
			}
		}
	}
	return idle
}

// getAssignmentCandidates applies the configured queueing policy while always
// requiring a current, healthy observation. When AssignOnlyIdle is false, busy
// agents may receive queued Agent Mail work, but stale/error panes remain
// ineligible.
func (c *SessionCoordinator) getAssignmentCandidates() []*AgentState {
	if c.config.AssignOnlyIdle {
		return c.GetIdleAgents()
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	now := time.Now()
	candidates := make([]*AgentState, 0, len(c.agents))
	for _, agent := range c.agents {
		if agent == nil || !agent.Healthy || agent.ObservationFreshness != status.FreshnessFresh ||
			!status.DispatchObservationIsCurrent(agent.ObservedAt, now) || agent.Status == robot.StateError || agent.Status == robot.StateUnknown {
			continue
		}
		agentCopy := *agent
		candidates = append(candidates, &agentCopy)
	}
	return candidates
}

// monitorLoop periodically updates agent states.
func (c *SessionCoordinator) monitorLoop(ctx context.Context) {
	ticker := time.NewTicker(c.config.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			results, err := c.RunCycle(ctx)
			c.reportAssignmentCycle(results, err)
		}
	}
}

// Observe refreshes agent state once without starting background coordination,
// sending messages, or changing assignments and reservations. Inspection
// surfaces can use it even when automatic actions are enabled in the config.
func (c *SessionCoordinator) Observe(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.monitor == nil {
		c.monitor = NewAgentMonitor(c.session, c.mailClient, c.projectKey)
	}
	c.mu.Unlock()
	return c.updateAgentStatesContext(ctx)
}

// MaintainAssignments observes the session and maintains only existing durable
// assignments. A failed pane observation does not prevent terminal cleanup or
// renewal for independently verified healthy panes. Missing or stale target
// evidence never authorizes renewal. Observation and maintenance failures are
// returned together so callers can report degraded protection without stopping
// unrelated cleanup. This entry point never starts background coordination,
// sends digests or nudges, rotates agents, or admits new work.
func (c *SessionCoordinator) MaintainAssignments(ctx context.Context) error {
	observationErr, maintenanceErr := c.observeAndMaintainAssignments(ctx)
	return errors.Join(observationErr, maintenanceErr)
}

// observeAndMaintainAssignments keeps observation failures distinct from lease
// maintenance failures. A failed lease must hold new work admission, but it
// does not invalidate a fresh pane observation used to deliver an inbox nudge.
func (c *SessionCoordinator) observeAndMaintainAssignments(ctx context.Context) (error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err, nil
	}
	observationErr := c.Observe(ctx)
	if err := ctx.Err(); err != nil {
		return errors.Join(observationErr, err), nil
	}
	return observationErr, c.maintainAssignments(ctx)
}

// RunCycle refreshes the canonical session observation, maintains existing
// assignments, and, when enabled, performs one auto-assignment pass.
func (c *SessionCoordinator) RunCycle(ctx context.Context) ([]AssignmentResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Protect existing work before potentially slow agent recovery and before
	// admitting new work. Degraded observation still permits independently
	// authorized maintenance, but blocks the other automatic actions below.
	observationErr, maintenanceErr := c.observeAndMaintainAssignments(ctx)
	if err := errors.Join(observationErr, ctx.Err()); err != nil {
		return nil, errors.Join(err, maintenanceErr)
	}
	// Assignment mail may already have been delivered before a lease became
	// unverifiable. Keep its independently gated inbox notification alive so
	// one failing ledger row cannot silence the whole session (ntm#418).
	c.maybeCheckMailNudge(ctx)
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(maintenanceErr, err)
	}
	if maintenanceErr != nil {
		// A rate-limited owner cannot renew a due lease while its health is
		// unverified. Let configured account recovery restore its native
		// conversation instead of making renewal and recovery wait for each
		// other. The checker revalidates its own pane/account evidence; new
		// work and the other automatic actions stay behind maintenance.
		c.maybeCheckCaamFailover(ctx)
		return nil, errors.Join(maintenanceErr, ctx.Err())
	}
	c.maybeCheckContextRotation(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.maybeCheckCaamFailover(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Conflict detection + negotiation behind the persisted flags
	// (bd-ws2-wire-or-delete-ykmcz.1): runs before the AutoAssign early
	// return so notify/negotiate work even when auto-assignment is off.
	c.runConflictCycle(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.config.AutoAssign {
		return nil, nil
	}
	assignWork := c.AssignWork
	if c.assignWorkFn != nil {
		assignWork = c.assignWorkFn
	}
	return assignWork(ctx)
}

// maybeCheckContextRotation runs the transcript-usage rotation trigger for
// this cycle (bd-rpmg8). DEFAULT-OFF GUARANTEE: with rotation usage threshold
// unset and [rotation] enabled=false (the default), this returns before
// constructing the checker — zero new subprocess calls and zero behavior change.
func (c *SessionCoordinator) maybeCheckContextRotation(ctx context.Context) {
	c.mu.Lock()
	thresholdsEnabled := c.ntmConfig != nil && c.ntmConfig.Rotation.Enabled &&
		(c.ntmConfig.Rotation.Thresholds.RestartIfTokensAbove > 0 || c.ntmConfig.Rotation.Thresholds.RestartIfSessionHours > 0)
	enabled := c.config.RotationUsageThreshold > 0 || thresholdsEnabled
	if !enabled {
		c.mu.Unlock()
		return
	}
	if c.rotation == nil {
		c.rotation = newRotationChecker(c.session, c.projectKey, c.config, c.ntmConfig)
	}
	checker := c.rotation
	c.mu.Unlock()

	checker.runOnce(ctx)
}

// maybeCheckCaamFailover runs the CAAM auto-failover trigger for this cycle
// (bd-um3uy). DEFAULT-OFF GUARANTEE: with [integrations.caam] auto_failover
// unset (false) — or no loaded NTM config at all — this returns before
// constructing the checker: zero caam probing, zero new subprocess calls,
// zero behavior change.
func (c *SessionCoordinator) maybeCheckCaamFailover(ctx context.Context) {
	c.mu.Lock()
	if c.ntmConfig == nil || !c.ntmConfig.Integrations.CAAM.AutoFailover {
		c.mu.Unlock()
		return
	}
	if c.caamFailover == nil {
		c.caamFailover = newFailoverChecker(c.session, c.projectKey, c.ntmConfig.Integrations.CAAM)
		if c.caamFailover != nil {
			c.caamFailover.config = c.ntmConfig
			c.caamFailover.forceGlobal = c.ntmConfig.Swarm.ForceGlobalAuthClobber
		}
	}
	checker := c.caamFailover
	c.mu.Unlock()

	checker.runOnce(ctx)
}

// maybeCheckMailNudge runs the Agent Mail idle-pane nudge trigger for this
// cycle (GH#231). DEFAULT-OFF GUARANTEE: with [coordinator] mail_nudge unset
// (false) — or no Agent Mail client at all — this returns before
// constructing the checker: zero inbox probing, zero new subprocess calls,
// zero behavior change.
func (c *SessionCoordinator) maybeCheckMailNudge(ctx context.Context) {
	c.mu.Lock()
	if !c.config.MailNudge || c.mailClient == nil {
		c.mu.Unlock()
		return
	}
	if c.mailNudge == nil {
		c.mailNudge = newMailNudgeChecker(c.session, c.projectKey, c.config, c.mailClient)
	}
	checker := c.mailNudge
	c.mu.Unlock()

	checker.runOnce(ctx)
}

func (c *SessionCoordinator) reportAssignmentCycle(results []AssignmentResult, err error) {
	if err != nil {
		if assignmentCycleErrorIsExpectedShutdown(err) {
			return
		}
		slog.Warn("coordinator auto-assignment failed", "session", c.session, "error", err)
		return
	}
	for _, result := range results {
		if !result.Success {
			beadID := ""
			if result.Assignment != nil {
				beadID = result.Assignment.BeadID
			}
			slog.Warn("coordinator work assignment failed", "session", c.session, "bead_id", beadID, "error", result.Error)
		}
	}
}

func assignmentCycleErrorIsExpectedShutdown(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !assignmentCycleErrorIsExpectedShutdown(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		child := wrapped.Unwrap()
		if child == nil {
			return false
		}
		return assignmentCycleErrorIsExpectedShutdown(child)
	}
	return errors.Is(err, context.Canceled)
}

func coordinatorPaneObservationError(paneID, message string) error {
	cause := error(errors.New(message))
	if message == context.Canceled.Error() {
		cause = context.Canceled
	}
	return fmt.Errorf("pane %s: %w", paneID, cause)
}

func (c *SessionCoordinator) updateAgentStatesContext(ctx context.Context) error {
	if c.monitor == nil {
		return errors.New("agent monitor is not configured")
	}
	observation, err := c.monitor.ObserveSession(ctx)
	if err != nil {
		c.markAgentObservationsUnavailable(observation.ObservedAt, err)
		return err
	}

	type agentUpdate struct {
		paneID    string
		paneTitle string
		paneIndex int
		agentType string
		variant   string
		status    AgentStatusResult
	}
	updates := make([]agentUpdate, 0, len(observation.Panes))
	// Physical topology is captured from every listed pane, before the
	// agent-type filter below drops user/unknown panes. A pane whose agent
	// went unrecognized still exists, and treating it as gone would be a
	// license to re-dispatch work that may already be sitting in it (ntm#304).
	livePaneIDs := make(map[string]struct{}, len(observation.Panes))
	deadPaneIDs := make(map[string]struct{})
	topologyComplete := true
	var observationErrors []error
	for _, pane := range observation.Panes {
		paneID := strings.TrimSpace(pane.Pane.ID)
		if _, duplicate := livePaneIDs[paneID]; paneID == "" || duplicate {
			topologyComplete = false
			observationErrors = append(observationErrors, fmt.Errorf("incomplete physical pane topology: empty or repeated pane ID %q", paneID))
			continue
		}
		livePaneIDs[paneID] = struct{}{}
		if pane.Metadata.Dead {
			deadPaneIDs[paneID] = struct{}{}
		}
	}
	for _, pane := range observation.Panes {
		if pane.Metadata.Dead || pane.AgentType == string(tmux.AgentUser) || pane.AgentType == string(tmux.AgentUnknown) {
			continue
		}
		state := c.monitor.resultFromPaneObservation(pane)
		updates = append(updates, agentUpdate{
			paneID:    pane.Pane.ID,
			paneTitle: pane.Metadata.Title,
			paneIndex: pane.Pane.PaneIndex,
			agentType: pane.AgentType,
			variant:   pane.Metadata.Variant,
			status:    state,
		})
		if state.Freshness != status.FreshnessFresh || state.ErrorMessage != "" {
			message := state.ErrorMessage
			if message == "" {
				message = fmt.Sprintf("observation freshness is %s", state.Freshness)
			}
			observationErrors = append(observationErrors, coordinatorPaneObservationError(pane.Pane.ID, message))
		}
	}
	registry, registryErr := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
	if registryErr != nil {
		slog.Warn("coordinator could not load Agent Mail pane registry", "session", c.session, "error", registryErr)
	}
	// Durable facts scoring and status read beside the live pane state
	// (bd-6uy7e). Each is read outside the lock and is optional: a failed
	// read leaves its field empty instead of failing the observation.
	paneVariants := make(map[string]string, len(updates))
	for _, update := range updates {
		paneVariants[update.paneID] = update.variant
	}
	profiles := c.observePaneProfiles(paneVariants)
	currentTasks := c.observePaneCurrentTasks()
	var reservations map[string][]string
	if len(updates) > 0 {
		reservations = c.observeAgentReservations(ctx)
	}

	c.mu.Lock()

	// Track which panes we've seen
	seenPanes := make(map[string]bool, len(updates))
	for _, update := range updates {
		seenPanes[update.paneID] = true
	}

	type transitionEvent struct {
		agent      *AgentState
		prevStatus robot.AgentState
	}
	var transitions []transitionEvent

	for _, update := range updates {
		// Get or create agent state
		agent, exists := c.agents[update.paneID]
		if !exists {
			agent = &AgentState{
				PaneID:    update.paneID,
				PaneIndex: update.paneIndex,
				AgentType: update.agentType,
			}
			c.agents[update.paneID] = agent
		}

		// Update state using pre-calculated status
		state := update.status
		prevStatus := agent.Status
		if state.LastKnownStatus == "" {
			switch {
			case agent.LastKnownStatus != "":
				state.LastKnownStatus = agent.LastKnownStatus
				state.LastKnownObservedAt = agent.LastKnownObservedAt
			case state.Freshness != status.FreshnessFresh && agent.ObservationFreshness == status.FreshnessFresh && agent.Status != robot.StateUnknown:
				state.LastKnownStatus = agent.Status
				state.LastKnownObservedAt = agent.ObservedAt
			}
		}
		agent.Status = state.Status
		agent.ContextUsage = state.ContextUsage
		agent.ContextSource = state.ContextSource
		agent.LastActivity = state.LastActivity
		agent.ObservedAt = state.ObservedAt
		agent.LastKnownStatus = state.LastKnownStatus
		agent.LastKnownObservedAt = state.LastKnownObservedAt
		agent.ObservationFreshness = state.Freshness
		agent.ObservationConfidence = state.Confidence
		agent.ObservationError = state.ErrorMessage
		agent.SafeToDispatch = state.SafeToDispatch
		agent.Healthy = state.Healthy
		if registry != nil {
			if agentName, ok := registry.GetAgent(update.paneTitle, update.paneID); ok {
				agent.AgentMailName = agentName
			} else {
				agent.AgentMailName = ""
			}
		}
		agent.Profile = profiles[update.paneID]
		agent.CurrentTask = currentTasks[update.paneID]
		agent.Reservations = nil
		if agent.AgentMailName != "" {
			agent.Reservations = reservations[agent.AgentMailName]
		}

		// Track events for state transitions
		if exists && prevStatus != agent.Status {
			// Copy agent state for safe event emission outside lock
			agentCopy := *agent
			transitions = append(transitions, transitionEvent{
				agent:      &agentCopy,
				prevStatus: prevStatus,
			})
		}
	}

	// Remove agents that no longer exist
	for paneID := range c.agents {
		if !seenPanes[paneID] {
			delete(c.agents, paneID)
		}
	}

	c.lastUpdate = observation.ObservedAt
	c.livePaneIDs = livePaneIDs
	c.deadPaneIDs = deadPaneIDs
	c.livePaneTopologyAt = observation.ObservedAt
	c.livePaneTopologyValid = topologyComplete
	c.mu.Unlock()

	// Emit events outside the lock to prevent deadlocks if the event bus
	// applies backpressure and blocks on the handler semaphore.
	for _, transition := range transitions {
		c.emitEvent(transition.agent, transition.prevStatus)
	}
	return errors.Join(observationErrors...)
}

// observedReservationReadTimeout bounds the Agent Mail read Observe makes on
// every poll. Agent Mail is local, so a healthy server answers well inside it;
// an unresponsive one must not consume the status and digest budgets.
const observedReservationReadTimeout = 3 * time.Second

// observePaneProfiles resolves each pane's persona the way spawn labels it: a
// persona pane carries the persona name as its title variant. Variants can
// also be model aliases, so only a name the project's merged persona registry
// knows yields a profile (the same rule as `ntm assign` and the dashboard).
func (c *SessionCoordinator) observePaneProfiles(paneVariants map[string]string) map[string]*persona.Persona {
	var registry *persona.Registry
	profiles := make(map[string]*persona.Persona)
	for paneID, variant := range paneVariants {
		name, _ := tmux.ParsePaneVariant(variant)
		if name == "" {
			continue
		}
		if registry == nil {
			loaded, err := persona.LoadRegistry(c.projectKey)
			if err != nil {
				slog.Warn("coordinator could not load persona registry", "session", c.session, "error", err)
				return nil
			}
			registry = loaded
		}
		if profile, ok := registry.Get(name); ok {
			profiles[paneID] = profile
		}
	}
	return profiles
}

// observePaneCurrentTasks maps each pane to the bead its live assignment
// targets, read from the session's durable assignment ledger without
// creating or promoting anything. Terminal generations still being cleared
// are not current work. When a pane somehow holds two live generations, the
// most recently assigned one is reported.
func (c *SessionCoordinator) observePaneCurrentTasks() map[string]string {
	store, err := assignmentstore.LoadStoreStrictReadOnly(c.session)
	if err != nil {
		slog.Warn("coordinator could not read assignment ledger", "session", c.session, "error", err)
		return nil
	}
	tasks := make(map[string]string)
	assignedAt := make(map[string]time.Time)
	for _, active := range store.ListActive() {
		switch active.Status {
		case assignmentstore.StatusClaiming, assignmentstore.StatusClaimed, assignmentstore.StatusAssigned, assignmentstore.StatusWorking:
		default:
			continue
		}
		paneID, err := assignmentstore.CanonicalPaneIdentity(active)
		if err != nil {
			continue
		}
		if current, ok := tasks[paneID]; ok {
			previous := assignedAt[paneID]
			if active.AssignedAt.Before(previous) || (active.AssignedAt.Equal(previous) && active.BeadID > current) {
				continue
			}
		}
		tasks[paneID] = active.BeadID
		assignedAt[paneID] = active.AssignedAt
	}
	return tasks
}

// observeAgentReservations returns the active file reservations in the project,
// grouped by the Agent Mail identity holding them. It returns nil when Agent
// Mail is not configured or cannot be read, and an empty map when it was read
// and holds none. Observe does not carry that distinction onto agent records:
// an agent's Reservations is nil, and omitted from JSON, both when its holder
// has none and when the inventory could not be read, so the overlap penalty
// scores an unread inventory as no reservations.
func (c *SessionCoordinator) observeAgentReservations(ctx context.Context) map[string][]string {
	if c.reservationClient == nil {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, observedReservationReadTimeout)
	defer cancel()
	rows, err := c.reservationClient.ListReservations(readCtx, agentmail.CanonicalProjectKey(c.projectKey), "", true)
	if err != nil {
		slog.Debug("coordinator could not read file reservations", "session", c.session, "error", err)
		return nil
	}
	now := time.Now()
	byAgent := make(map[string][]string)
	for _, row := range rows {
		holder, pattern := strings.TrimSpace(row.AgentName), strings.TrimSpace(row.PathPattern)
		if holder == "" || pattern == "" || !reservationActiveAt(row, now) {
			continue
		}
		byAgent[holder] = append(byAgent[holder], pattern)
	}
	for holder, patterns := range byAgent {
		slices.Sort(patterns)
		byAgent[holder] = slices.Compact(patterns)
	}
	return byAgent
}

// markAgentObservationsUnavailable makes a whole-session observation failure
// visible without stamping the prior state as current. lastUpdate intentionally
// remains the time of the last completed topology observation.
func (c *SessionCoordinator) markAgentObservationsUnavailable(observedAt time.Time, observationErr error) {
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The observation failed, so we know nothing about the current pane set.
	// Retaining the previous snapshot would let a pane that merely became
	// unobservable be read as a pane that no longer exists.
	c.livePaneIDs = nil
	c.deadPaneIDs = nil
	c.livePaneTopologyAt = time.Time{}
	c.livePaneTopologyValid = false
	for _, agent := range c.agents {
		if agent.ObservationFreshness == status.FreshnessFresh && agent.Status != robot.StateUnknown {
			agent.LastKnownStatus = agent.Status
			agent.LastKnownObservedAt = agent.ObservedAt
		}
		agent.Status = robot.StateUnknown
		agent.ObservedAt = observedAt
		agent.ObservationFreshness = status.FreshnessUnavailable
		agent.ObservationConfidence = 0
		agent.ObservationError = observationErr.Error()
		agent.SafeToDispatch = false
		agent.Healthy = false
	}
}

// emitEvent sends a coordinator event based on state transition.
func (c *SessionCoordinator) emitEvent(agent *AgentState, prevStatus robot.AgentState) {
	var eventType CoordinatorEventType

	var busType string
	switch {
	case prevStatus == robot.StateError && agent.Status != robot.StateError:
		eventType = EventAgentRecovered
		busType = "agent.recovered"
	case agent.Status == robot.StateWaiting && prevStatus != robot.StateWaiting:
		eventType = EventAgentIdle
		busType = "agent.idle"
	case agent.Status == robot.StateGenerating || agent.Status == robot.StateThinking:
		eventType = EventAgentBusy
		busType = "agent.busy"
	case agent.Status == robot.StateError:
		eventType = EventAgentError
		busType = "agent.error"
	default:
		return // No event for this transition
	}

	now := time.Now().UTC()
	details := map[string]any{
		"agent_type": agent.AgentType,
		"pane_index": agent.PaneIndex,
	}

	select {
	case c.events <- CoordinatorEvent{
		Type:      eventType,
		Timestamp: now,
		AgentID:   agent.PaneID,
		Details: map[string]any{
			"agent_type":  agent.AgentType,
			"prev_status": string(prevStatus),
			"new_status":  string(agent.Status),
			"pane_index":  agent.PaneIndex,
		},
	}:
	default:
		// Channel full, drop event
	}

	events.Publish(busCoordinatorEvent{
		BaseEvent: events.BaseEvent{
			Type:      busType,
			Timestamp: now,
			Session:   c.session,
		},
		AgentID:  agent.PaneID,
		Details:  details,
		PrevType: string(prevStatus),
		NewType:  string(agent.Status),
	})
}

// digestLoop periodically sends digest summaries.
func (c *SessionCoordinator) digestLoop(ctx context.Context) {
	ticker := time.NewTicker(c.config.DigestInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.SendDigest(ctx, c.GenerateDigest(ctx)); err != nil {
				// Emit event for observability - don't stop the loop
				select {
				case c.events <- CoordinatorEvent{
					Type:      EventDigestFailed,
					Timestamp: time.Now(),
					Details: map[string]any{
						"error": err.Error(),
					},
				}:
				default:
				}
			}
		}
	}
}
