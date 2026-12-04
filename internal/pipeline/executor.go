// Package pipeline provides workflow execution for AI agent orchestration.
// executor.go implements the core execution engine for running workflows.
package pipeline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// dispatchLogSeq is a process-local sequence counter that breaks ties when
// two dispatch logs land in the same second + step ID. Combined with the
// nanosecond timestamp it makes filenames sortable and unique even under
// retry/recovery loops or rapid foreach fan-out (bd-45fs8).
var dispatchLogSeq uint64

// commandHeartbeatInterval is the cadence at which executeCommand emits
// EventCommandHeartbeat for a still-running command. Tests override this
// to make heartbeat-cadence assertions tractable. Set to <=0 to disable.
// (bd-zfdjd.7)
var commandHeartbeatInterval = 30 * time.Second

// commandStartedTestHookKey carries an optional func(pid int) in the step
// context. executeCommand calls it after cmd.Start and before the launch
// journal records the running process, so tests can deterministically fail
// that post-start save. Production contexts never carry it.
type commandStartedTestHookKey struct{}

// A scheduler joins its foreground workers before finishing, but wait:none
// commands can still own processes after their launch acknowledgements return.
// Retain the native cancellation contexts until those cleanup workers finish.
// Explicit cancellation remains immediate; only normal scope exit is deferred.
type commandCancellationScopeKey struct{}

type commandCancellationScope struct {
	parent   *commandCancellationScope
	cancel   context.CancelFunc
	mu       sync.Mutex
	retained int
	finished bool
	drained  chan struct{}
}

func withCommandCancellationScope(ctx context.Context, cancel context.CancelFunc) (context.Context, context.CancelFunc) {
	parent, _ := ctx.Value(commandCancellationScopeKey{}).(*commandCancellationScope)
	scope := &commandCancellationScope{parent: parent, cancel: cancel}
	return context.WithValue(ctx, commandCancellationScopeKey{}, scope), scope.finish
}

func (scope *commandCancellationScope) finish() {
	scope.mu.Lock()
	scope.finished = true
	cancel := scope.retained == 0
	scope.mu.Unlock()
	if cancel {
		scope.cancel()
	}
}

// wait joins this scope's cleanup workers after its foreground scheduler has
// stopped admitting commands. Caller cancellation hands control back to normal
// finalization so it can checkpoint cancellation before its final cleanup join.
// Returning from supervision does not imply that every receipt is settled.
func (scope *commandCancellationScope) wait(ctx context.Context) {
	scope.mu.Lock()
	if scope.retained == 0 {
		scope.mu.Unlock()
		return
	}
	if scope.drained == nil {
		scope.drained = make(chan struct{})
	}
	drained := scope.drained
	scope.mu.Unlock()
	select {
	case <-drained:
	case <-ctx.Done():
	}
}

// Retain every enclosing scheduler and timeout scope before returning a
// background launch. Keeping the original context chain preserves values,
// cancellation causes, and container deadlines without reparenting processes.
func retainCommandCancellationScopes(ctx context.Context) context.CancelFunc {
	var scopes []*commandCancellationScope
	for scope, _ := ctx.Value(commandCancellationScopeKey{}).(*commandCancellationScope); scope != nil; scope = scope.parent {
		scope.mu.Lock()
		scope.retained++
		scope.mu.Unlock()
		scopes = append(scopes, scope)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, scope := range scopes {
				scope.mu.Lock()
				scope.retained--
				if scope.retained == 0 && scope.drained != nil {
					close(scope.drained)
					scope.drained = nil
				}
				cancel := scope.finished && scope.retained == 0
				scope.mu.Unlock()
				if cancel {
					scope.cancel()
				}
			}
		})
	}
}

// ExecutorConfig configures the executor behavior
type ExecutorConfig struct {
	Session          string        // Required: tmux session name
	ProjectDir       string        // Optional: project root for .ntm state
	WorkflowFile     string        // Optional: workflow file path for state persistence
	DefaultTimeout   time.Duration // Default step timeout (default: 5m)
	GlobalTimeout    time.Duration // Maximum workflow runtime (default: 30m)
	ProgressInterval time.Duration // Interval for progress updates (default: 1s)
	IdleDebounce     time.Duration // Optional initial wait before idle polling (0 uses 2s default)
	IdlePollInterval time.Duration // Optional idle poll tick override (0 uses ProgressInterval)
	DryRun           bool          // If true, validate but don't execute
	Verbose          bool          // Enable verbose logging
	RunID            string        // Optional: pre-generated run ID (if empty, one is generated)
	AgentMailURL     string        // Optional: override Agent Mail base URL (empty uses default/env)
	BeadQueryRunBr   func(ctx context.Context, args []string) ([]byte, error)
	brBin            string // Optional: override br executable path while preserving real subprocess capture

	// PaneLockWait bounds how long a dispatch waits for ANOTHER ntm process to
	// release the target pane before failing the step as not-dispatched
	// (ntm#324). Zero uses DefaultPaneLockWait. Requires ProjectDir: the
	// cross-process lock lives under its .ntm state directory.
	PaneLockWait time.Duration

	// StartFromStep, when non-empty, instructs Run() to mark every transitive
	// dependency of this step as StatusSkipped and begin actual execution at
	// this step. The step ID must refer to a top-level step (not nested inside
	// a parallel, loop, or foreach body) — otherwise Run() returns an error.
	StartFromStep string

	// StartFromState, when non-nil, supplies prior step results that are copied
	// into the synthetic Skipped entries created by StartFromStep so that
	// ${steps.X.output} references in later steps resolve to the prior values.
	StartFromState *ExecutionState

	// ResumeOptions controls how Resume interprets prior persisted state.
	ResumeOptions ResumeOptions
}

// MinProgressInterval is the minimum allowed progress interval to prevent ticker panics.
// time.NewTicker requires a positive duration.
const MinProgressInterval = 100 * time.Millisecond

// DefaultExecutorConfig returns sensible defaults
func DefaultExecutorConfig(session string) ExecutorConfig {
	return ExecutorConfig{
		Session:          session,
		DefaultTimeout:   5 * time.Minute,
		GlobalTimeout:    30 * time.Minute,
		ProgressInterval: 1 * time.Second,
		DryRun:           false,
		Verbose:          false,
	}
}

// Executor runs workflows with full orchestration support
type Executor struct {
	config   ExecutorConfig
	detector status.Detector
	router   *robot.Router
	scorer   *robot.AgentScorer
	notifier *Notifier
	loopExec *LoopExecutor

	// Runtime state (reset per execution)
	state           *ExecutionState
	stateMu         sync.RWMutex // Protects state.Steps for concurrent access
	varMu           sync.RWMutex // Protects state.Variables for concurrent access
	defaults        map[string]interface{}
	limits          LimitsConfig
	tmux            TmuxClient
	paneMeta        *PaneMetadataLoader
	paneMu          sync.Mutex
	graph           *DependencyGraph
	progress        chan<- ProgressEvent
	cancelMu        sync.Mutex
	cancelFn        context.CancelFunc
	cancelRequested bool

	// backgroundCommandWG tracks WaitNone command cleanup workers. A workflow
	// return cancels those commands and joins their workers so callers never
	// observe state while cancellation persistence is still writing to disk.
	backgroundCommandWG sync.WaitGroup
	// Unsettled cleanup, an explicit timeout, or a background execution failure
	// cannot authorize success merely because a WaitNone launch returned.
	// Protected by stateMu and reset per attempt.
	backgroundCommandErrors map[string]error

	// Selector capture reservations are derived from durable receipts. Only
	// these attempt-local owners may release capacity while another selector
	// waits; interrupted starting receipts are never treated as live workers.
	// Both fields are protected by stateMu.
	selectorOutputActive map[string]selectorOutputReservation
	selectorOutputWake   chan struct{}
	stepAdmissionAttempt *stepAdmissionAttempt // Protected by stateMu; reset per attempt.

	// persistMu serializes snapshot-and-save transactions. Multiple workers may
	// checkpoint concurrently; without this lock an older snapshot whose fsync
	// finishes last can overwrite a newer state revision on disk.
	persistMu     sync.Mutex
	checkpointErr error // First save failure in this attempt; protected by persistMu.

	// adjudicatorHistory records the order in which rotate_adjudicator picked
	// adjudicator panes during this run. Each entry is the chosen pane ID;
	// rotateAdjudicator uses the gap-since-last-seen to balance assignments
	// across multiple debate items, so the history must persist across
	// foreach iterations within the run rather than being reset per step.
	adjudicatorMu      sync.Mutex
	adjudicatorHistory []string

	// foreachMaterializeMu serializes the push-substitute-pop sequence in
	// materializeForeachSteps so concurrent inner foreach materializations
	// (e.g. parallel outer + sequential inner) cannot race on the shared
	// alias keys in state.Variables (varName, loop.*, paneVariableKey).
	// Materialization is fast template substitution, not the workload
	// bottleneck — actual iteration body execution still runs in parallel
	// after materialize returns (bd-htmpq).
	foreachMaterializeMu sync.Mutex

	// paneLocks serializes tmux dispatch (capture-before → paste → wait →
	// capture-after) per pane. Two steps targeting the SAME pane must not
	// interleave prompts/output windows when top-level steps run
	// concurrently (bd-jio7h) or when two parallel groups overlap.
	paneLockMu sync.Mutex
	paneLocks  map[string]chan struct{}

	mailClients agentMailClientCache

	// Renewal and explicit release share one owner so a heartbeat cannot
	// extend a lease while its authored cleanup is settling. The heartbeat
	// lives only for this execution attempt, including its post-pipeline work.
	reservationMu         sync.Mutex
	reservationWG         sync.WaitGroup
	reservationWake       chan struct{}
	reservationStop       chan struct{}
	reservationStopOnce   sync.Once
	reservationFinalCheck bool  // Captured attempt intent, not its all-done final state.
	reservationFailure    error // Protected by stateMu; sticky within an attempt.
}

// acquirePaneLock serializes the full dispatch window against a tmux pane.
// It blocks until the pane is free or ctx is cancelled. The returned release
// func must be called exactly once; a nil error always yields a valid release.
func (e *Executor) acquirePaneLock(ctx context.Context, paneID string) (func(), error) {
	if paneID == "" {
		return func() {}, nil
	}
	e.paneLockMu.Lock()
	if e.paneLocks == nil {
		e.paneLocks = make(map[string]chan struct{})
	}
	ch, ok := e.paneLocks[paneID]
	if !ok {
		ch = make(chan struct{}, 1)
		e.paneLocks[paneID] = ch
	}
	e.paneLockMu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// NewExecutor creates a new workflow executor
func NewExecutor(config ExecutorConfig) *Executor {
	// Validate ProgressInterval to prevent ticker panics.
	// time.NewTicker requires a positive duration.
	if config.ProgressInterval < MinProgressInterval {
		config.ProgressInterval = DefaultExecutorConfig("").ProgressInterval
	}

	e := &Executor{
		config:   config,
		detector: status.NewDetector(),
		router:   robot.NewRouter(),
		scorer:   robot.NewAgentScorer(robot.DefaultRoutingConfig()),
		limits:   LimitsConfig{}.EffectiveLimits(),
		tmux:     realTmuxClient{},
	}
	e.loopExec = NewLoopExecutor(e)
	return e
}

// SetTmuxClient swaps the tmux transport used by the executor.
// Tests use this to install a deterministic in-memory tmux implementation.
func (e *Executor) SetTmuxClient(client TmuxClient) {
	if client == nil {
		client = realTmuxClient{}
	}
	e.tmux = client
	e.resetPaneMetadataLoader()
}

func (e *Executor) tmuxClient() TmuxClient {
	if e.tmux == nil {
		return realTmuxClient{}
	}
	return e.tmux
}

// Run executes a workflow with the given initial variables.
// Returns the final execution state and any fatal error.
// Progress events are sent to the provided channel if non-nil.
func (e *Executor) Run(ctx context.Context, workflow *Workflow, vars map[string]interface{}, progress chan<- ProgressEvent) (*ExecutionState, error) {
	e.resetCheckpointFailure()
	// Create cancellable context
	ctx, cancel := context.WithCancel(ctx)
	e.setCancelFunc(cancel)

	// Apply global timeout
	timeout := e.config.GlobalTimeout
	if workflow.Settings.Timeout.Duration > 0 {
		timeout = workflow.Settings.Timeout.Duration
	}
	ctx, timeoutCancel := context.WithTimeout(ctx, timeout)
	defer func() {
		timeoutCancel()
		cancel()
		e.clearCancelFunc()
		e.backgroundCommandWG.Wait()
	}()

	// Initialize execution state
	runID := e.config.RunID
	if runID == "" {
		runID = generateRunID()
	}

	e.stateMu.Lock()
	e.backgroundCommandErrors = nil
	e.resetSelectorOutputBudgetLocked()
	e.stepAdmissionAttempt = &stepAdmissionAttempt{}
	e.reservationFailure = nil
	e.reservationWake = make(chan struct{}, 1)
	e.reservationStop = make(chan struct{})
	e.reservationStopOnce = sync.Once{}
	e.reservationFinalCheck = false
	e.state = &ExecutionState{
		RunID:                    runID,
		WorkflowID:               workflow.Name,
		WorkflowFile:             e.config.WorkflowFile,
		Session:                  e.config.Session,
		Status:                   StatusRunning,
		StartedAt:                time.Now(),
		UpdatedAt:                time.Now(),
		Steps:                    make(map[string]StepResult),
		Variables:                make(map[string]interface{}),
		Errors:                   []ExecutionError{},
		ForeachState:             make(map[string]ForeachIterationState),
		ParallelState:            make(map[string]ParallelGroupState),
		InFlightSteps:            make(map[string]InFlightStepState),
		CommandEvaluationVersion: commandEvaluationVersion,
	}
	e.progress = progress
	e.stateMu.Unlock()

	// Reset run-scoped strategy state so a re-used Executor doesn't inherit
	// rotate_adjudicator history from a prior Run.
	e.resetAdjudicatorHistory()

	// Initialize variables with runtime overrides taking precedence over
	// workflow defaults, and validate declared VarType values before execution.
	preparedVars, err := PrepareWorkflowVariables(workflow, vars)
	if err != nil {
		e.stateMu.Lock()
		e.state.Status = StatusFailed
		e.state.Errors = append(e.state.Errors, ExecutionError{
			Type:      "variables",
			Message:   err.Error(),
			Timestamp: time.Now(),
			Fatal:     true,
		})
		e.stateMu.Unlock()
		return e.state, errors.Join(err, e.persistState())
	}
	e.varMu.Lock()
	e.state.Variables = preparedVars
	e.varMu.Unlock()

	e.defaults = workflow.Defaults
	e.limits = workflow.Settings.Limits.EffectiveLimits()
	e.resetPaneMetadataLoader()
	if err := e.validateStepDefinitionCapacity(workflow); err != nil {
		e.state.Status = StatusFailed
		e.state.FinishedAt = time.Now()
		return e.state, errors.Join(err, e.persistState())
	}

	if err := e.persistState(); err != nil {
		return e.state, err
	}

	// Build dependency graph
	e.graph = NewDependencyGraph(workflow)
	if errors := e.graph.Validate(); len(errors) > 0 {
		e.stateMu.Lock()
		e.state.Status = StatusFailed
		for _, err := range errors {
			e.state.Errors = append(e.state.Errors, ExecutionError{
				Type:      "dependency",
				Message:   err.Message,
				Timestamp: time.Now(),
				Fatal:     true,
			})
		}
		e.stateMu.Unlock()
		return e.state, joinCheckpointError(fmt.Errorf("workflow has dependency errors: %v", errors[0]), e.persistState())
	}

	if err := e.admitWorkflowRoots(ctx, workflow); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) && e.checkpointFailure() == nil {
			return e.finishExecution(ctx, workflow, err)
		}
		e.state.Status = StatusFailed
		e.state.FinishedAt = time.Now()
		return e.state, errors.Join(err, e.persistState())
	}
	if err := e.applyStartFrom(workflow); err != nil {
		e.stateMu.Lock()
		e.state.Status = StatusFailed
		e.state.Errors = append(e.state.Errors, ExecutionError{
			Type:      "start_from",
			Message:   err.Error(),
			Timestamp: time.Now(),
			Fatal:     true,
		})
		e.stateMu.Unlock()
		return e.state, errors.Join(err, e.persistState())
	}

	// Emit start event
	e.emitProgress("workflow_start", "", workflowProgressMessage("Starting workflow", workflow), 0)

	// Execute steps in dependency order
	stopProtection := e.startReservationProtection(ctx, workflow)
	defer stopProtection()
	err = e.executeWorkflow(ctx, workflow)

	return e.finishExecution(ctx, workflow, err)
}

// Resume continues execution from a previously persisted state.
func (e *Executor) Resume(ctx context.Context, workflow *Workflow, prior *ExecutionState, progress chan<- ProgressEvent) (*ExecutionState, error) {
	if prior == nil {
		return nil, fmt.Errorf("resume state is nil")
	}
	if e.config.ResumeOptions.MaxSelectorOutputBytesTotal < 0 {
		return prior, fmt.Errorf("max_selector_output_bytes_total must not be negative")
	}
	if e.config.ResumeOptions.MaxStepCountTotal < 0 || e.config.ResumeOptions.MaxMaterializedStepNodes < 0 {
		return prior, fmt.Errorf("max_step_count_total and max_materialized_step_nodes must not be negative")
	}

	// bd-0wzkc: reject resume of state captured for a different workflow.
	// applyResumeState marks any completed StepResult IDs as executed in the
	// new graph; if the operator passes a run ID from another pipeline,
	// matching step IDs are silently skipped and stale outputs are reused
	// even though the surrounding logic is incompatible. There is no
	// override flag here because the failure mode is silent corruption of
	// downstream variables rather than a recoverable mismatch.
	if prior.WorkflowID != "" && workflow != nil && workflow.Name != "" && prior.WorkflowID != workflow.Name {
		return nil, fmt.Errorf("resume state %q was captured for workflow %q but target workflow is %q", prior.RunID, prior.WorkflowID, workflow.Name)
	}

	e.resetCheckpointFailure()
	// Create cancellable context
	ctx, cancel := context.WithCancel(ctx)
	e.setCancelFunc(cancel)

	// Apply global timeout
	timeout := e.config.GlobalTimeout
	if workflow.Settings.Timeout.Duration > 0 {
		timeout = workflow.Settings.Timeout.Duration
	}
	ctx, timeoutCancel := context.WithTimeout(ctx, timeout)
	defer func() {
		timeoutCancel()
		cancel()
		e.clearCancelFunc()
		e.backgroundCommandWG.Wait()
	}()

	e.stateMu.Lock()
	e.backgroundCommandErrors = nil
	e.resetSelectorOutputBudgetLocked()
	e.stepAdmissionAttempt = &stepAdmissionAttempt{}
	e.reservationFailure = nil
	e.reservationWake = make(chan struct{}, 1)
	e.reservationStop = make(chan struct{})
	e.reservationStopOnce = sync.Once{}
	e.reservationFinalCheck = false
	e.state = prior
	if e.state.Steps == nil {
		e.state.Steps = make(map[string]StepResult)
	}
	e.stateMu.Unlock()

	e.varMu.Lock()
	if e.state.Variables == nil {
		e.state.Variables = make(map[string]interface{})
	}
	e.varMu.Unlock()

	// Backfill missing identity fields before resume validation. These are
	// safe to apply even if applyResumeOptions later rejects the resume —
	// the on-disk file is not refreshed (bd-0n73e) so we just leave the
	// in-memory state better-typed for the rejection error.
	e.stateMu.Lock()
	if e.state.RunID == "" {
		if e.config.RunID != "" {
			e.state.RunID = e.config.RunID
		} else {
			e.state.RunID = generateRunID()
		}
	}
	if e.state.WorkflowID == "" {
		e.state.WorkflowID = workflow.Name
	}
	if e.state.WorkflowFile == "" {
		e.state.WorkflowFile = e.config.WorkflowFile
	}
	if e.state.Session == "" {
		e.state.Session = e.config.Session
	}
	// bd-05l02: do NOT backfill StartedAt or clobber UpdatedAt yet.
	// resumeCheckpointTime falls back to StartedAt and UpdatedAt for legacy
	// state files that have no LastCheckpointAt and no child timestamps;
	// if Resume() set them to time.Now() before applyResumeOptions ran, the
	// stale-age guard would always see a fresh checkpoint. The
	// "starting to run" mutations move to after the resume validation
	// succeeds.
	e.stateMu.Unlock()

	e.progress = progress
	e.defaults = workflow.Defaults
	e.limits = resumeAttemptLimits(workflow.Settings.Limits, e.config.ResumeOptions)
	if err := e.validateStepDefinitionCapacity(workflow); err != nil {
		return prior, err
	}

	// Build dependency graph
	e.graph = NewDependencyGraph(workflow)
	if errors := e.graph.Validate(); len(errors) > 0 {
		e.stateMu.Lock()
		e.state.Status = StatusFailed
		for _, err := range errors {
			e.state.Errors = append(e.state.Errors, ExecutionError{
				Type:      "dependency",
				Message:   err.Message,
				Timestamp: time.Now(),
				Fatal:     true,
			})
		}
		e.stateMu.Unlock()
		return e.state, joinCheckpointError(fmt.Errorf("workflow has dependency errors: %v", errors[0]), e.persistState())
	}

	resumeErr := e.verifyReservationResume(ctx, workflow, e.config.ResumeOptions)
	if resumeErr != nil && ctx.Err() != nil && errors.Is(resumeErr, ctx.Err()) {
		// Cancellation during read-only lease admission is a cancelled
		// attempt, not failed protection. Run authored cleanup with the
		// original receipts intact; do not reset or prune their identities.
		// Concrete ownership and unknown-outcome errors do not match ctx.Err.
		e.stateMu.Lock()
		admissionErr := e.seedStepAdmissionsLocked(workflow, e.graph)
		e.stateMu.Unlock()
		if admissionErr != nil {
			return e.state, errors.Join(resumeErr, admissionErr)
		}
		if err := e.admitFinalizationRoots(context.WithoutCancel(ctx), workflow); err != nil {
			return e.state, errors.Join(resumeErr, err)
		}
		return e.finishExecution(ctx, workflow, resumeErr)
	}
	if resumeErr == nil {
		resumeErr = e.applyResumeOptions(workflow, e.config.ResumeOptions)
	}
	if err := resumeErr; err != nil {
		e.stateMu.Lock()
		e.state.Status = StatusFailed
		e.state.Errors = append(e.state.Errors, ExecutionError{
			Type:      "resume",
			Message:   err.Error(),
			Timestamp: time.Now(),
			Fatal:     true,
		})
		e.stateMu.Unlock()
		// bd-0n73e: applyResumeOptions failures (MaxResumeAge stale-state,
		// session mismatch, force-iter validation, roster-change policy)
		// must not rewrite LastCheckpointAt/UpdatedAt to time.Now() —
		// otherwise a stale resume rejected once would pass the same age
		// guard on the next attempt because persistState refreshed the
		// checkpoint timestamp. The error is still returned to the caller;
		// we just leave the on-disk state file untouched so subsequent
		// resume attempts see the same age the rejection just observed.
		return e.state, err
	}

	// Validate and restore retained output bindings before changing attempt
	// timestamps or persisting. Rejected receipt evidence must not refresh
	// checkpoint age, advance the graph, or authorize downstream effects.
	if err := e.applyResumeState(); err != nil {
		return e.state, fmt.Errorf("restore resume outputs: %w", err)
	}
	if err := e.admitWorkflowRoots(ctx, workflow); err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) && e.checkpointFailure() == nil {
			return e.finishExecution(ctx, workflow, err)
		}
		// This attempt has not dispatched work. An admission checkpoint
		// failure must not start authored cleanup as a side effect.
		return e.state, err
	}

	// bd-05l02: now that resume validation has accepted the prior state,
	// transition it to "running" and backfill StartedAt for runs that
	// never recorded one. applyResumeState has restored step results;
	// persistState refreshes LastCheckpointAt as part of normal checkpointing.
	e.stateMu.Lock()
	if e.state.StartedAt.IsZero() {
		e.state.StartedAt = time.Now()
	}
	e.state.Status = StatusRunning
	e.state.UpdatedAt = time.Now()
	e.state.FinishedAt = time.Time{}
	e.state.CancelledAt = nil
	e.state.CurrentStep = ""
	e.stateMu.Unlock()

	e.resetPostPipelineForMainAttempt(workflow)
	if err := e.persistState(); err != nil {
		return e.state, err
	}

	// Emit start event
	e.emitProgress("workflow_start", "", workflowProgressMessage("Resuming workflow", workflow), e.calculateProgress())

	// Execute steps in dependency order
	stopProtection := e.startReservationProtection(ctx, workflow)
	defer stopProtection()
	err := e.executeWorkflow(ctx, workflow)

	return e.finishExecution(ctx, workflow, err)
}

func (e *Executor) finalizeCancelledWorkflow(ctx context.Context, workflow *Workflow) {
	cancelledAt := time.Now()

	e.stateMu.Lock()
	e.state.Status = StatusCancelled
	if e.state.CancelledAt == nil {
		e.state.CancelledAt = &cancelledAt
	}
	e.state.UpdatedAt = cancelledAt
	if ctx.Err() == context.DeadlineExceeded {
		e.state.Errors = append(e.state.Errors, ExecutionError{
			Type:      "timeout",
			Message:   "workflow exceeded global timeout",
			Timestamp: cancelledAt,
			Fatal:     true,
		})
	}
	e.stateMu.Unlock()
	e.persistState()

	// Main sidecars retain their resources through graceful shutdown and
	// receipt persistence. Join their supervision before authored cleanup can
	// release those resources. An unresolved receipt still remains unresolved;
	// it does not suppress the independently bounded best-effort cleanup.
	e.Cancel()
	e.backgroundCommandWG.Wait()

	e.runOnCancelSteps(workflow)

	finishedAt := time.Now()
	e.stateMu.Lock()
	e.state.Status = StatusCancelled
	if e.state.CancelledAt == nil {
		e.state.CancelledAt = &cancelledAt
	}
	e.state.FinishedAt = finishedAt
	e.state.UpdatedAt = finishedAt
	e.state.CurrentStep = ""
	e.stateMu.Unlock()
}

func (e *Executor) runOnCancelSteps(workflow *Workflow) {
	if workflow == nil || len(workflow.Settings.OnCancel) == 0 {
		return
	}

	// bd-new9w: each cleanup step runs under a fresh, cancellable context
	// so that a misbehaving cleanup (slow NFS unlink, dead webhook, retry
	// loop) cannot hang the executor indefinitely. The parent ctx is
	// already cancelled at this point — using it would skip cleanup
	// entirely (the cancellation contract added in bd-o1c5e).
	cleanupTimeout := workflow.Settings.OnCancelTimeout.Duration
	if cleanupTimeout <= 0 {
		cleanupTimeout = 60 * time.Second
	}

	cleanupWorkflow := *workflow
	for i := range workflow.Settings.OnCancel {
		step := workflow.Settings.OnCancel[i]
		if step.ID == "" {
			step.ID = fmt.Sprintf("on_cancel_%d", i+1)
		}

		e.stateMu.Lock()
		e.state.CurrentStep = step.ID
		e.state.UpdatedAt = time.Now()
		e.stateMu.Unlock()

		cleanupCtx := context.WithValue(finalizationContext(context.Background()), checkpointCleanupKey{}, true)
		stepCtx, stepCancel := context.WithTimeout(cleanupCtx, cleanupTimeout)
		result := e.executeStep(withCallerPersistsSettledCommand(stepCtx, step.ID), &step, &cleanupWorkflow)
		stepCancel()
		if !e.runtimeIDAdmitted(step.ID) {
			continue
		}
		if result.FinishedAt.IsZero() {
			result.FinishedAt = time.Now()
		}

		e.stateMu.Lock()
		e.state.Steps[step.ID] = result
		e.state.UpdatedAt = time.Now()
		if result.Status == StatusFailed && result.Error != nil {
			e.state.Errors = append(e.state.Errors, ExecutionError{
				StepID:    step.ID,
				Type:      "on_cancel",
				Message:   result.Error.Message,
				Timestamp: time.Now(),
				Fatal:     false,
			})
		}
		e.stateMu.Unlock()

		if step.OutputVar != "" && result.Status == StatusCompleted {
			e.varMu.Lock()
			storeOutputVar(e.state, step.OutputVar, result.Output, result.ParsedData)
			StoreStepOutput(e.state, step.ID, result.Output, result.ParsedData)
			e.varMu.Unlock()
		}

		e.persistState()
	}
}

func (e *Executor) setCancelFunc(cancel context.CancelFunc) {
	e.cancelMu.Lock()
	e.cancelFn = cancel
	alreadyCancelled := e.cancelRequested
	e.cancelRequested = false
	e.cancelMu.Unlock()
	if alreadyCancelled && cancel != nil {
		cancel()
	}
}

func (e *Executor) clearCancelFunc() {
	e.cancelMu.Lock()
	e.cancelFn = nil
	e.cancelRequested = false
	e.cancelMu.Unlock()
}

// Cancel cancels the current execution. If called before Run or Resume installs
// its cancel function, the cancellation is latched and applied immediately on entry.
func (e *Executor) Cancel() {
	e.cancelMu.Lock()
	fn := e.cancelFn
	if fn == nil {
		e.cancelRequested = true
	}
	e.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

// validateDeclaredOutputs stat()-checks every Workflow.Outputs entry that has
// a non-empty Path after variable substitution (bd-3uqce). Missing paths are
// surfaced as slog warnings — they never flip the pipeline status. Skipped in
// dry-run (no real artifacts would be written) and when the workflow declared
// no outputs.
func (e *Executor) validateDeclaredOutputs(workflow *Workflow) {
	if workflow == nil || len(workflow.Outputs) == 0 {
		return
	}
	if e.config.DryRun {
		return
	}

	result := &OutputValidationResult{}
	for _, decl := range workflow.Outputs {
		if decl.Path == "" {
			continue
		}
		resolved := e.substituteVariables(decl.Path)
		if resolved == "" {
			continue
		}
		if _, err := os.Stat(resolved); err == nil {
			result.Found = append(result.Found, resolved)
			continue
		}
		result.Missing = append(result.Missing, resolved)
		slog.Warn("pipeline.output.missing",
			"run_id", e.runIDForLog(),
			"workflow", workflow.Name,
			"name", decl.Name,
			"path", resolved,
		)
	}

	total := len(result.Found) + len(result.Missing)
	if total == 0 {
		return
	}
	slog.Info("pipeline.outputs.validated",
		"run_id", e.runIDForLog(),
		"workflow", workflow.Name,
		"found", len(result.Found),
		"total", total,
		"summary", fmt.Sprintf("%d of %d declared outputs found", len(result.Found), total),
	)

	e.stateMu.Lock()
	e.state.OutputValidation = result
	e.stateMu.Unlock()
}

// executeWorkflow runs all steps in dependency order. Simultaneously-ready
// independent top-level steps execute concurrently (bd-jio7h), bounded by
// settings.limits.max_parallel_steps (default DefaultMaxParallelSteps).
// The scheduler goroutine is the sole graph mutator (MarkExecuted /
// MarkFailed) and the sole writer of per-step completion bookkeeping, so
// output_var storage always happens BEFORE dependents are unblocked —
// preserving deterministic variable interpolation for depends_on consumers.
func (e *Executor) executeWorkflow(ctx context.Context, workflow *Workflow) error {
	totalSteps := e.graph.Size()

	maxParallel := e.limits.MaxParallelSteps
	if maxParallel <= 0 {
		maxParallel = DefaultMaxParallelSteps
	}

	// stepCtx cancels in-flight siblings on fatal errors (fail / fail_fast /
	// retry-exhausted) without tearing down the workflow ctx used by
	// post-pipeline steps and finalization. Normal main-phase completion
	// retains sidecars until finalization cancels and joins their workers.
	stepCtx, cancelSteps := context.WithCancel(ctx)
	stepCtx, finishSteps := withCommandCancellationScope(stepCtx, cancelSteps)
	defer finishSteps()

	type stepDone struct {
		stepID string
		step   *Step
		result StepResult
	}
	done := make(chan stepDone)
	inFlight := make(map[string]bool)
	var fatalErr error

	// finishStep runs on the scheduler goroutine for every completed step:
	// records the result, stores output vars, marks the graph, persists
	// state, and applies on_error semantics. A non-nil return is fatal.
	finishStep := func(d stepDone) error {
		stepID, step, result := d.stepID, d.step, d.result
		if !e.runtimeIDAdmitted(stepID) {
			return fmt.Errorf("runtime step %q was refused before admission", stepID)
		}

		e.stateMu.Lock()
		e.state.Steps[stepID] = result
		e.stateMu.Unlock()

		// Store output in variables if configured.
		//
		// A foreach container owns its own OutputVar: storeForeachOutputVars
		// already wrote the declared aggregate shape ([]string for aggregate
		// mode, map[string]string for collect). Overwriting it here replaced
		// that with result.Output — the human summary line "Foreach completed:
		// 2/2 dispatched, ..." — so output_var_mode was dead for every foreach
		// and downstream consumers read a status string instead of the data.
		if step.OutputVar != "" && result.Status == StatusCompleted && !stepOwnsForeachOutputVar(step) {
			e.varMu.Lock()
			storeOutputVar(e.state, step.OutputVar, result.Output, result.ParsedData)
			StoreStepOutput(e.state, stepID, result.Output, result.ParsedData)
			e.varMu.Unlock()
		} else if result.Status == StatusCompleted && stepOwnsForeachOutputVar(step) {
			// The steps.<id>.* keys are still expected for a foreach container.
			e.varMu.Lock()
			StoreStepOutput(e.state, stepID, result.Output, result.ParsedData)
			e.varMu.Unlock()
		}

		// Mark as executed
		if err := e.graph.MarkExecuted(stepID); err != nil {
			return fmt.Errorf("failed to mark step %s as executed: %w", stepID, err)
		}

		e.stateMu.Lock()
		e.state.UpdatedAt = time.Now()
		e.stateMu.Unlock()
		if err := e.persistState(); err != nil {
			return err
		}

		// Mark skipped steps as failed ONLY if skipped due to failed dependencies.
		// This ensures transitive dependents are also skipped (A fails -> B skipped -> C skipped).
		// Steps skipped due to `when` conditions should NOT mark downstream as failed.
		if result.Status == StatusSkipped && e.graph.HasFailedDependency(stepID) {
			_ = e.graph.MarkFailed(stepID)
		}

		if err := e.stepAdmissionFailure(ctx); err != nil {
			return err
		}
		// Handle failure based on error action
		if result.Status == StatusFailed {
			// Mark step as failed in dependency graph
			_ = e.graph.MarkFailed(stepID)

			onError := resolveErrorAction(step.OnError, workflow.Settings.OnError)

			switch onError {
			case ErrorActionFail, ErrorActionFailFast:
				return fmt.Errorf("step %s failed: %s", stepID, result.Error.Message)
			case ErrorActionContinue:
				// Continue to next step, dependents will be skipped
			case ErrorActionRetry:
				if result.Error != nil {
					return fmt.Errorf("step %s failed after %d attempts: %s", stepID, result.Attempts, result.Error.Message)
				}
				return fmt.Errorf("step %s failed after %d attempts", stepID, result.Attempts)
			}
		}

		if result.Status == StatusCancelled {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return context.Canceled
		}

		return nil
	}

	// waitOne blocks for a single completion and folds it into shared state.
	waitOne := func() {
		d := <-done
		delete(inFlight, d.stepID)
		if err := finishStep(d); err != nil && fatalErr == nil {
			fatalErr = err
			cancelSteps()
		}
	}

scheduler:
	for fatalErr == nil {
		// Check for cancellation
		select {
		case <-ctx.Done():
			fatalErr = ctx.Err()
			cancelSteps()
			break scheduler
		default:
		}

		// Get ready steps, top-level before container-nested placeholders.
		ready := e.graph.GetReadySteps()
		sort.SliceStable(ready, func(i, j int) bool {
			_, _, insideI := findStepContainer(workflow, ready[i])
			_, _, insideJ := findStepContainer(workflow, ready[j])
			return !insideI && insideJ
		})

		dispatched := 0
		markedNested := 0
		for _, stepID := range ready {
			if inFlight[stepID] {
				continue
			}
			step, exists := e.graph.GetStep(stepID)
			if !exists {
				continue
			}
			// Steps nested inside a parallel/loop container are placeholders
			// in the flat graph: the container executes them. Mark executed
			// so container dependents unblock.
			if _, _, inside := findStepContainer(workflow, stepID); inside {
				if err := e.graph.MarkExecuted(stepID); err != nil {
					fatalErr = fmt.Errorf("failed to mark nested step %s as executed: %w", stepID, err)
					cancelSteps()
					break scheduler
				}
				markedNested++
				continue
			}
			if len(inFlight) >= maxParallel {
				continue
			}

			e.stateMu.Lock()
			e.state.CurrentStep = stepID
			e.state.UpdatedAt = time.Now()
			e.stateMu.Unlock()

			inFlight[stepID] = true
			dispatched++
			go func(s *Step) {
				result := e.executeStep(withCallerPersistsSettledCommand(stepCtx, s.ID), s, workflow)
				done <- stepDone{stepID: s.ID, step: s, result: result}
			}(step)
		}

		if markedNested > 0 {
			// Marking nested placeholders may have unblocked new ready
			// steps; rescan before blocking on completions.
			continue
		}

		if len(inFlight) == 0 {
			if dispatched == 0 {
				if e.graph.ExecutedCount() >= totalSteps {
					break // All done
				}
				// No ready steps but not all executed - something is wrong
				fatalErr = fmt.Errorf("no steps ready but workflow incomplete")
				break
			}
			continue
		}

		// Wait for one completion, then rescan for newly-unblocked steps.
		waitOne()
	}

	// Drain in-flight steps so their results are recorded and persisted
	// before returning; the first fatal error wins.
	for len(inFlight) > 0 {
		waitOne()
	}

	if fatalErr != nil {
		cancelSteps()
		// Fatal main failures have requested sidecar cancellation. Finish
		// supervision before post hooks release resources still used
		// by TERM handlers. Healthy runs retain sidecars through post hooks.
		// Use the live workflow context so actual cancellation can proceed
		// to its existing checkpoint-before-join path without another
		// WaitGroup waiter racing commands started by authored cleanup.
		stepCtx.Value(commandCancellationScopeKey{}).(*commandCancellationScope).wait(ctx)
	}
	return fatalErr
}

// resumeSuccessHookStep resumes a durable success tail before any condition,
// retry, or kind executor can repeat the body's completed effects.
func (e *Executor) resumeSuccessHookStep(ctx context.Context, step *Step, workflow *Workflow) (StepResult, bool) {
	result, found, err := e.loadSuccessHookBody(step)
	if err != nil {
		now := time.Now()
		return StepResult{
			StepID: step.ID, Status: StatusFailed, StartedAt: now, FinishedAt: now,
			Error: &StepError{Type: "recovery", Message: err.Error(), Timestamp: now},
		}, true
	}
	if !found {
		return StepResult{}, false
	}
	if e.hasUnresolvedCommandExecutionForOutcome(step, &result) || e.hasUnresolvedCommandEvaluation(step) {
		return unsettledProcessStepFailure(result, fmt.Errorf("%w for %q", errStepProcessUnsettled, step.ID)), true
	}
	if err := e.runOnSuccessSteps(ctx, step, workflow); err != nil {
		return successHookExecutionFailure(result, err), true
	}
	result.FinishedAt = time.Now()
	e.emitProgress("step_complete", step.ID,
		stepProgressMessage("Step completed", step, "success hooks resumed"), e.calculateProgress())
	return result, true
}

type callerPersistsSettledCommandKey struct{}

func withCallerPersistsSettledCommand(ctx context.Context, stepID string) context.Context {
	return context.WithValue(ctx, callerPersistsSettledCommandKey{}, stepID)
}

// executeStep runs a single step with retry logic
func (e *Executor) executeStep(ctx context.Context, step *Step, workflow *Workflow) StepResult {
	// Releasing an already-expired lease is valid cleanup. Its own identity
	// check owns admission. Reset this marker for every child so success or
	// recovery hooks cannot inherit a release parent's exemption.
	ctx = context.WithValue(ctx, reservationReleaseKey{}, step.FileReservationRelease != nil)
	result := StepResult{
		StepID:    step.ID,
		Status:    StatusPending,
		StartedAt: time.Now(),
		Attempts:  0,
	}
	deferPersist := e.canDeferAdmissionPersistForCommand(step)
	stopped, admittedNew, err := e.admitStepAndMarkInFlight(ctx, step, &result, deferPersist)
	if err != nil {
		return stepAdmissionResult(step, err)
	}
	if stopped {
		return result
	}
	if deferPersist {
		deferred := &deferredAdmissionState{admittedNew: admittedNew, pending: true}
		ctx = context.WithValue(ctx, deferredAdmissionPersistKey{}, deferred)
		defer func() {
			if deferred.pending && deferred.admittedNew {
				_ = e.persistState()
			}
		}()
	}
	defer e.clearStepInFlight(step.ID)
	if e.stopBeforeDispatch(ctx, &result) {
		if result.Status == StatusCancelled {
			result.SkipKind = SkipKindCancelledBeforeDispatch
		}
		return result
	}

	// A completed body owns its remaining success hooks even if a later
	// attempt would evaluate different conditions or retry the original work.
	if recovered, ok := e.resumeSuccessHookStep(ctx, step, workflow); ok {
		return recovered
	}

	// Check for failed dependencies (in CONTINUE mode, skip steps with failed deps)
	if e.graph.HasFailedDependency(step.ID) {
		failedDeps := e.graph.GetFailedDependencies(step.ID)
		result.Status = StatusSkipped
		result.SkipReason = fmt.Sprintf("dependency failed: %v", failedDeps)
		result.SkipKind = SkipKindFailedDependency
		result.FinishedAt = time.Now()
		e.emitProgress("step_skip", step.ID, result.SkipReason, e.calculateProgress())
		return result
	}

	// Check conditional execution. bd-ypo73: ctx-aware so foreach
	// max_rounds round overlays from withRoundOverrides reach a `when:`
	// expression on a top-level step dispatched by executeStep — including
	// loop body steps nested inside a max_rounds foreach body, where
	// loops.go calls executor.executeStep with the round-overlay ctx.
	if step.When != "" {
		skip, err := e.evaluateConditionCtx(ctx, step.When)
		if err != nil {
			result.Status = StatusFailed
			result.Error = &StepError{
				Type:      "condition",
				Message:   fmt.Sprintf("failed to evaluate when condition: %v", err),
				Timestamp: time.Now(),
			}
			result.FinishedAt = time.Now()
			return result
		}
		if skip {
			result.Status = StatusSkipped
			result.SkipReason = fmt.Sprintf("condition '%s' evaluated to false", step.When)
			result.SkipKind = SkipKindWhenCondition
			result.FinishedAt = time.Now()
			e.emitProgress("step_skip", step.ID, result.SkipReason, e.calculateProgress())
			return result
		}
	}

	// Calculate retry parameters
	maxAttempts := 1
	if resolveErrorAction(step.OnError, workflow.Settings.OnError) == ErrorActionRetry {
		maxAttempts = step.RetryCount + 1
		if maxAttempts < 1 {
			maxAttempts = 1
		}
	}

	retryDelay := step.RetryDelay.Duration
	if retryDelay == 0 {
		retryDelay = 5 * time.Second
	}

	// Execute with retries
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		result.Attempts = attempt
		result.Status = StatusRunning

		e.emitProgress("step_start", step.ID,
			stepProgressMessage("Executing step", step, fmt.Sprintf("attempt %d/%d", attempt, maxAttempts)),
			e.calculateProgress())

		// Execute the step. The kind adapter preserves its input definition
		// while resolving pane expressions for the current attempt.
		stepResult := e.executeStepOnce(ctx, step, workflow)
		startedAttempts := attempt
		if stepResult.Status == StatusCancelled && stepResult.SkipKind == SkipKindCancelledBeforeDispatch {
			// This attempt never entered its kind executor. Keep any
			// earlier attempts visible to the missing-receipt fence.
			startedAttempts--
		}
		if findStepAdmissionError(stepResult.Error) != nil {
			stepResult.Attempts = startedAttempts
			return stepResult
		}
		if stepResult.Status == StatusCompleted && len(step.OnSuccess) > 0 {
			stepResult.Attempts = startedAttempts
			if e.hasUnresolvedCommandExecutionForOutcome(step, &stepResult) || e.hasUnresolvedCommandEvaluation(step) {
				return unsettledProcessStepFailure(stepResult, fmt.Errorf("%w for %q", errStepProcessUnsettled, step.ID))
			}
			// Save the observed body before cancellation, another worker's
			// admission failure, or a success-hook effect can interrupt its tail.
			if err := e.prepareSuccessHooks(ctx, step, stepResult); err != nil {
				return successHookExecutionFailure(stepResult, err)
			}
		}
		if err := e.stepAdmissionFailure(ctx); err != nil {
			// A sibling or descendant can exhaust capacity after this body
			// finishes. Preserve its original completion/uncertainty evidence;
			// the sticky attempt error stops scheduling and fails the run.
			stepResult.Attempts = startedAttempts
			if stepResult.Status == StatusCompleted && len(step.OnSuccess) > 0 {
				return stepAdmissionExecutionFailure(stepResult, err)
			}
			return stepResult
		}

		if stepResult.Status == StatusCompleted {
			result = stepResult
			result.Attempts = attempt
			result.FinishedAt = time.Now()
			if e.hasUnresolvedCommandExecutionForOutcome(step, &result) || e.hasUnresolvedCommandEvaluation(step) {
				return unsettledProcessStepFailure(result, fmt.Errorf("%w for %q", errStepProcessUnsettled, step.ID))
			}
			// Publish canonical outputs before success hooks for every kind.
			// Named output_var merging remains the containing scheduler's job.
			e.varMu.Lock()
			StoreStepOutput(e.state, step.ID, result.Output, result.ParsedData)
			e.varMu.Unlock()
			e.emitProgress("step_complete", step.ID,
				stepProgressMessage("Step completed", step, ""), e.calculateProgress())
			// bd-w6nth.7: run OnSuccess steps after a successful parent.
			// Ordinary hook failures are logged without changing its status.
			// Interruption keeps the completed body and consumed hooks durable
			// so a later attempt finishes the tail without repeating effects.
			// Context depth bounds recursive OnSuccess chains.
			if err := e.runOnSuccessSteps(ctx, step, workflow); err != nil {
				return successHookExecutionFailure(result, err)
			}
			result.FinishedAt = time.Now()
			return result
		}

		if stepResult.Status == StatusCancelled {
			result = stepResult
			result.Attempts = startedAttempts
			if result.FinishedAt.IsZero() {
				result.FinishedAt = time.Now()
			}
			return result
		}

		if stepResult.Status == StatusSkipped {
			result = stepResult
			result.Attempts = attempt
			if result.FinishedAt.IsZero() {
				result.FinishedAt = time.Now()
			}
			e.emitProgress("step_skip", step.ID, result.SkipReason, e.calculateProgress())
			return result
		}

		// Step failed. Preserve the full failed result so structured
		// diagnostics from composite steps, partial outputs, and pane
		// metadata survive retry exhaustion and on_failure recovery.
		result = stepResult
		result.Attempts = attempt
		if e.hasUnresolvedCommandEvaluation(step) || e.hasAcceptedCommandEvaluationFailure(step) {
			// Selector uncertainty also fences its containers. An operator's
			// accepted final failure cannot change through another automatic
			// attempt; proceed directly to the normal failure policy.
			break
		}
		if delivery, ok := e.loadAgentDelivery(step.ID); ok && delivery.Status == agentDeliverySending {
			// A transport error is not proof of non-delivery. Automatic retry
			// cannot resolve this uncertainty by submitting the request again.
			break
		}
		if _, pending := e.pendingOnFailureDelivery(step); pending {
			// Recovery already crossed the delivery boundary for this failure.
			// Re-enter it without spending retries on the original command.
			break
		}
		if command, ok := e.loadCommandExecution(step.ID); ok && (command.Status != commandExecutionSettled || command.ResolutionAction != "") {
			// No retry may start another process while the original command
			// group has an unresolved outcome, or replace an operator's explicit
			// final outcome. Normal failure policy still handles that result.
			break
		}
		if send, ok := e.loadMailSend(step.ID); ok && send.Status != mailSendRejected {
			// A lost response or output parsing failure cannot authorize a
			// second message carrying the same work to the recipient.
			break
		}
		if reservation, ok := e.loadReservationStep(step.ID); ok && reservation.Status != reservationRejected {
			// Partial grants, unresolved mutations, and parsing failures are
			// not permission to acquire new leases or repeat broad releases.
			break
		}

		if attempt < maxAttempts {
			// Wait before retry
			delay := e.calculateRetryDelay(retryDelay, attempt, step.RetryBackoff)
			e.emitProgress("step_retry", step.ID,
				fmt.Sprintf("Step %s failed, retrying in %s", step.ID, delay),
				e.calculateProgress())

			select {
			case <-ctx.Done():
				result.Status = StatusCancelled
				result.FinishedAt = time.Now()
				return result
			case <-time.After(delay):
				// Continue to retry
			}
		}
	}

	result.Status = StatusFailed
	result.FinishedAt = time.Now()
	result = e.finalizeFailedStep(ctx, step, workflow, result)
	if result.Status != StatusFailed {
		return result
	}
	errorMessage := "unknown error"
	if result.Error != nil {
		errorMessage = result.Error.Message
	}
	e.emitProgress("step_error", step.ID,
		fmt.Sprintf("Step %s failed after %d attempts: %s", step.ID, result.Attempts, errorMessage),
		e.calculateProgress())

	return result
}

func (e *Executor) finalizeFailedStep(ctx context.Context, step *Step, workflow *Workflow, result StepResult) StepResult {
	if result.Status != StatusFailed || findStepAdmissionError(result.Error) != nil {
		return result
	}
	if e.stopBeforeDispatch(ctx, &result) {
		return result
	}

	result = e.executeOnFailureAction(step, result)
	if result.Status == StatusSkipped {
		e.emitProgress("step_skip", step.ID, result.SkipReason, e.calculateProgress())
		return result
	}

	result = e.executeOnFailureRecovery(ctx, step, workflow, result)
	if result.Status == StatusCompleted {
		e.emitProgress("step_complete", step.ID,
			stepProgressMessage("Step completed after on_failure recovery", step, ""), e.calculateProgress())
		return result
	}

	return result
}

// executeStepOnce executes a step once without retry logic
func (e *Executor) executeStepOnce(ctx context.Context, step *Step, workflow *Workflow) StepResult {
	// Routing may resolve pane expressions in place. Keep the immutable step
	// definition intact so recovery validates the same request before routing.
	copy := *step
	step = &copy
	result := StepResult{
		StepID:    step.ID,
		Status:    StatusRunning,
		StartedAt: time.Now(),
	}
	if e.stopBeforeDispatch(ctx, &result) {
		if result.Status == StatusCancelled {
			result.SkipKind = SkipKindCancelledBeforeDispatch
		}
		return result
	}

	// Keep composite steps inside executeStep's retry/failure tail.
	// Branch, foreach, bead-query, and mail steps already follow this path.
	if len(step.Parallel.Steps) > 0 {
		return e.executeParallel(ctx, step, workflow)
	}

	if step.Loop != nil {
		return e.executeLoop(ctx, step, workflow)
	}

	// Dispatch command steps to executeCommand.
	if step.Command != "" {
		return e.executeCommand(ctx, step, workflow)
	}

	// Dispatch template steps to executeTemplate.
	if step.Template != "" {
		return e.executeTemplate(ctx, step, workflow)
	}

	// Dispatch branch steps to resolveBranch + lookupBranch.
	if step.Branch != "" {
		return e.executeBranch(ctx, step, workflow)
	}

	// Dispatch structured br query steps.
	if step.BeadQuery != nil {
		return e.executeBeadQuery(ctx, step, workflow)
	}

	if step.Foreach != nil || step.ForeachPane != nil {
		return e.executeForeach(ctx, step, workflow)
	}

	// Agent Mail step kinds (mail_send, file_reservation_paths,
	// mail_inbox_check, file_reservation_release) execute via MCP Agent Mail
	// rather than tmux pane dispatch.
	if step.hasMailStep() {
		return e.executeMailStep(ctx, step)
	}
	stepHash, err := agentStepHash(step)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, StepKindPrompt, "recovery", err.Error(), "inspect the saved step definition", "")
		return result
	}
	if delivery, recorded := e.loadAgentDelivery(step.ID); recorded && delivery.Status != agentDeliveryNotSent && !e.config.DryRun {
		return e.executeAgentDelivery(ctx, step, workflow, StepKindPrompt, stepHash, "", "", "")
	}

	// bd-2xka8: bind pane metadata for the step's tmux pane before
	// substitution so ${pane.role}, ${pane.model}, ${pane.domain}, etc.
	// resolve against the configured pane on a normal (non-foreach) step
	// dispatch. No-op when step.Pane is unset or when an outer foreach
	// iteration has already bound pane vars.
	releasePaneVars := e.bindStepPaneMetadata(step)
	defer releasePaneVars()

	// Get prompt (from prompt or prompt_file)
	prompt, err := e.resolvePrompt(step)
	if err != nil {
		result.Status = StatusFailed
		result.Error = &StepError{
			Type:      "prompt",
			Message:   fmt.Sprintf("failed to resolve prompt: %v", err),
			Timestamp: time.Now(),
		}
		return result
	}

	// Substitute variables in prompt. bd-s2edh: use ctx-aware variant so
	// foreach max_rounds round overlays from withRoundOverrides reach
	// agent-step prompts. Without this, agent body steps inside a
	// `parallel: true + max_rounds > 1` foreach can't resolve ${round}.
	prompt, err = e.substituteVariablesStrictCtx(ctx, prompt)
	if err != nil {
		result.Status = StatusFailed
		result.Error = &StepError{
			Type:      "substitution",
			Message:   fmt.Sprintf("failed to substitute variables in prompt: %v", err),
			Timestamp: time.Now(),
		}
		return result
	}

	// Find target pane
	paneID, agentType, err := e.selectPane(ctx, step)
	if err != nil {
		result.Status = StatusFailed
		result.Error = &StepError{
			Type:      "routing",
			Message:   fmt.Sprintf("failed to select pane: %v", err),
			Timestamp: time.Now(),
		}
		return result
	}
	result.PaneUsed = paneID
	result.AgentType = agentType

	// Dry run mode - don't actually execute.
	// bd-g40ad: sanitize the post-substitution prompt before truncating —
	// ${steps.X.output} from an upstream agent can inject ANSI/OSC/C0
	// sequences (clear-screen, clipboard hijack, BEL) that would otherwise
	// reach the operator's terminal during --dry-run. Same attack class
	// bd-82zsc patched for command steps.
	if e.config.DryRun {
		result.Status = StatusCompleted
		result.Output = dryRunOutput(step, "Would execute: "+truncatePrompt(SanitizeDescriptionForTerminal(prompt), 100))
		result.FinishedAt = time.Now()
		return result
	}

	return e.executeAgentDelivery(ctx, step, workflow, StepKindPrompt, stepHash, prompt, paneID, agentType)
}

func stepRuntimeError(step *Step, kind, typ, reason, hint, details string) *StepError {
	detailParts := []string{
		"kind=" + kind,
		"step_id=" + step.ID,
		"reason=" + reason,
	}
	if hint != "" {
		detailParts = append(detailParts, "hint="+hint)
	}
	if details != "" {
		detailParts = append(detailParts, "details="+details)
	}

	return &StepError{
		Type:      typ,
		Message:   fmt.Sprintf("%s step %q failed: %s", kind, step.ID, reason),
		Details:   strings.Join(detailParts, " "),
		Timestamp: time.Now(),
	}
}

// executeCommand runs a shell command step via /bin/sh -c.
func (e *Executor) executeCommand(ctx context.Context, step *Step, workflow *Workflow) (result StepResult) {
	result = StepResult{
		StepID:    step.ID,
		Status:    StatusRunning,
		StartedAt: time.Now(),
		AgentType: "command",
	}
	stepHash, err := commandDefinitionHash(step)
	if err != nil {
		result.Status, result.FinishedAt = StatusFailed, time.Now()
		result.Error = stepRuntimeError(step, StepKindCommand, "recovery", err.Error(), "inspect the command definition", "")
		return result
	}
	if prior, ok := e.loadCommandExecution(step.ID); ok && !e.config.DryRun {
		if err := validateCommandExecution(step.ID, prior); err != nil {
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			result.Error = stepRuntimeError(step, StepKindCommand, "recovery", err.Error(), "inspect the saved command execution", "")
			return result
		}
		if prior.StepHash != stepHash {
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			result.Error = stepRuntimeError(step, StepKindCommand, "recovery", "saved command execution belongs to a different step definition", "use an explicit reset before changing a previously dispatched command", "")
			return result
		}
		if prior.Status != commandExecutionSettled {
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			result.Error = stepRuntimeError(step, StepKindCommand, "execution_unknown", uncertainCommandExecutionError(step.ID, prior.ProcessID).Error(), "inspect the saved command execution before deliberately replaying it", "")
			return result
		}
		if prior.ResolutionAction != "" {
			// The journal retains the operator's exact unparsed bytes. Interpret
			// them only after the canonical materialized StepHash check above;
			// never let an accepted nonzero exit fall through to command launch.
			e.stateMu.RLock()
			_, identityErr := commandExecutionRecoveryEntry(e.state, prior)
			e.stateMu.RUnlock()
			if identityErr != nil {
				result.Status, result.FinishedAt = StatusFailed, time.Now()
				result.Error = stepRuntimeError(step, StepKindCommand, "recovery", identityErr.Error(), "inspect the immutable command decision", "")
				return result
			}
			result = prior.Result
			result.Output = strings.TrimSpace(result.Output)
			if prior.ResolutionExitCode != 0 {
				result.Error = commandExitStepError(step, prior.ResolutionExitCode)
				return result
			}
			return e.completeCommandResult(step, result)
		}
		if prior.Result.Status == StatusCompleted && !prior.Result.RerunOnResume {
			if prior.Reconciled && prior.Result.ParsedData == nil && step.OutputParse.Type != "" && step.OutputParse.Type != "none" {
				return e.completeCommandResult(step, prior.Result)
			}
			return prior.Result
		}
		if prior.Reconciled && prior.Result.Status == StatusFailed && !prior.Result.RerunOnResume {
			e.stateMu.RLock()
			_, alreadyPublished := e.state.Steps[step.ID]
			e.stateMu.RUnlock()
			if !alreadyPublished {
				prior.Reconciled = false
				_ = e.saveCommandExecution(prior)
				return prior.Result
			}
		}
		if (!prior.Background || prior.ProcessID == 0) && prior.Result.Status == StatusFailed {
			if delivery, pending := e.pendingOnFailureDelivery(step); pending {
				if err := e.validateOnFailureDelivery(ctx, step, delivery); err != nil {
					result.Status, result.FinishedAt = StatusFailed, time.Now()
					result.Error = stepRuntimeError(step, StepKindCommand, "recovery", err.Error(), "restore the original failure recovery inputs or explicitly reset its replay scope", "")
					return result
				}
				return prior.Result
			}
		}
	} else if !e.config.DryRun {
		if delivery, exists := e.loadAgentDelivery(onFailureStepID(step.ID)); exists && delivery.Status != agentDeliveryNotSent {
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			result.Error = stepRuntimeError(step, StepKindCommand, "recovery", "failure recovery has lost its original command receipt", "restore the original command receipt or explicitly reset its replay scope", "")
			return result
		}
	}

	// Substitution and validation can fail before a launch intent exists.
	// A fallback or on_error=continue can consume this failure. Retain exact
	// live proof that this attempt started no process before either boundary.
	// Never infer that proof later from an unbound scheduler result.
	prelaunch := true
	defer func() {
		if !prelaunch || e.config.DryRun || result.Status != StatusFailed || result.Error == nil ||
			(len(step.OnFailure.Fallback) == 0 && resolveErrorAction(step.OnError, workflow.Settings.OnError) != ErrorActionContinue) {
			return
		}
		switch result.Error.Type {
		case "substitution", "validation", "limit":
		default:
			return
		}
		record := CommandExecutionState{
			Version: commandExecutionVersion, StepID: step.ID, StepHash: stepHash,
			Status: commandExecutionSettled, StartedAt: result.StartedAt, SettledAt: time.Now(), Result: result,
		}
		if deferred, _ := ctx.Value(deferredAdmissionPersistKey{}).(*deferredAdmissionState); deferred != nil {
			deferred.pending = false
		}
		if err := e.saveCommandExecution(record); err != nil {
			result.Error = stepRuntimeError(step, StepKindCommand, "checkpoint", err.Error(), "restore durable storage before recovering the failed command", "")
		}
	}()

	// bd-2xka8: bind pane metadata before substitution so ${pane.X} in the
	// command body or args resolves against the step's configured pane.
	releasePaneVars := e.bindStepPaneMetadata(step)
	defer releasePaneVars()

	expandedCmd, err := e.substituteVariablesStrictCtx(ctx, step.Command)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "substitution",
			fmt.Sprintf("failed to substitute variables in command: %v", err),
			"check that every ${var}, ${env.X}, ${steps.X.output}, and ${defaults.X} reference is defined",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}

	// bd-zfdjd.7: substitute ${X} placeholders in Stdin before piping. The
	// expanded payload is set on cmd.Stdin below, after cmd is constructed.
	expandedStdin, stdinErr := e.substituteVariablesStrictCtx(ctx, step.Stdin)
	if stdinErr != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "substitution",
			fmt.Sprintf("failed to substitute variables in stdin: %v", stdinErr),
			"check that every ${var}, ${env.X}, ${steps.X.output}, and ${defaults.X} reference in stdin is defined",
			stdinErr.Error())
		result.FinishedAt = time.Now()
		return result
	}

	// bd-1ka2t: enforce a size cap on the post-substitution Stdin payload.
	// Without this, a step that pipes ${steps.X.output} could materialize up
	// to MaxCommandStdoutBytes (default 16MB) per iteration, multiplied by
	// max_concurrent_foreach. Reject above-cap payloads with a clear error
	// pointing the author at file-based stdin.
	if stdinCap := e.limits.MaxCommandStdinBytes; stdinCap > 0 && int64(len(expandedStdin)) > stdinCap {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "limit",
			fmt.Sprintf("stdin payload (%d bytes) exceeds limits.max_command_stdin_bytes (%d bytes)", len(expandedStdin), stdinCap),
			"raise limits.max_command_stdin_bytes or pass the payload via a file path instead of piping it through stdin",
			"")
		result.FinishedAt = time.Now()
		return result
	}

	// bd-6xlxl: run pipeline substitution over Args string values so
	// `${vars.x}`, `${env.X}`, `${steps.X.output}`, etc. resolve before they
	// are exported as environment variables. Without this, args:
	// {TOKEN: "${env.API_TOKEN}"} ships the literal text instead of the
	// runtime value.
	expandedArgs, argSubErr := e.substituteCommandArgsStrictCtx(ctx, step.Args)
	if argSubErr != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "substitution",
			fmt.Sprintf("failed to substitute variables in args: %v", argSubErr),
			"check that every ${var}, ${env.X}, ${steps.X.output}, and ${defaults.X} reference in args is defined",
			argSubErr.Error())
		result.FinishedAt = time.Now()
		return result
	}

	argEnv, err := argsToEnv(expandedArgs)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "validation",
			err.Error(),
			"use POSIX-compatible arg keys when passing command args as environment variables",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}
	prelaunch = false

	if e.config.DryRun {
		// bd-ziavr: surface the substituted Stdin payload alongside the
		// command so authors dry-running a step that pipes meaningful
		// stdin (e.g. `Stdin: ${steps.A.output}`) can verify substitution
		// end-to-end without actually executing.
		// bd-82zsc: sanitize before truncating — both fields can carry
		// ${steps.X.output}/${vars.X}/${env.X} bytes that may contain
		// ANSI/OSC/C0 sequences (e.g. clear-screen, clipboard hijack)
		// which would otherwise reach the operator's terminal during
		// --dry-run, the same attack class bd-lqz30 patched for
		// description fields.
		msg := "Would execute command: " + truncatePrompt(SanitizeDescriptionForTerminal(expandedCmd), 200)
		if expandedStdin != "" {
			msg += "\n  with stdin (truncated): " + truncatePrompt(SanitizeDescriptionForTerminal(expandedStdin), 200)
		}
		result.Status = StatusCompleted
		result.Output = dryRunOutput(step, msg)
		result.FinishedAt = time.Now()
		return result
	}

	slog.Info("command step starting",
		"run_id", e.state.RunID,
		"workflow", workflow.Name,
		"step_id", step.ID,
		"agent_type", "command",
	)

	timeout := e.config.DefaultTimeout
	if step.Timeout.Duration > 0 {
		timeout = step.Timeout.Duration
	}
	timeoutCause := fmt.Errorf("command step %q timed out after %s: %w", step.ID, timeout, context.DeadlineExceeded)
	cmdCtx, cmdCancel := context.WithTimeoutCause(ctx, timeout, timeoutCause)
	cancelCommandContext := true
	defer func() {
		if cancelCommandContext {
			cmdCancel()
		}
	}()

	cmd := exec.Command("/bin/sh", "-c", expandedCmd)

	if e.config.ProjectDir != "" {
		cmd.Dir = e.config.ProjectDir
	}

	env := append(os.Environ(), argEnv...)
	cmd.Env = env

	// bd-g7cu9: bound stdout/stderr writes proactively so stderr-heavy
	// commands cannot accumulate unbounded memory while the command runs.
	// MaxCommandStderrBytes only matters when output_parse routes stderr to
	// a separate buffer; in the merged case both streams land in stdoutBuf
	// and the stdout cap covers them together.
	stdoutBuf := newCappedWriter(e.limits.MaxCommandStdoutBytes)
	var stderrBuf *cappedWriter
	if step.OutputParse.Type != "" && step.OutputParse.Type != "none" {
		stderrBuf = newCappedWriter(e.limits.MaxCommandStderrBytes)
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf
	} else {
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stdoutBuf
	}

	// bd-zfdjd.7: pipe expanded Stdin to the command. strings.NewReader
	// writes the bytes once and EOFs, which is what shells like `cat` and
	// `jq` expect for inline data. Keep the byte cap implicit — Step.Stdin
	// is bounded by workflow file size; large payloads should use file
	// paths per the schema doc.
	if expandedStdin != "" {
		cmd.Stdin = strings.NewReader(expandedStdin)
	}
	applyCommandTimingWaitDelay(cmdCtx, cmd)
	configureCommandProcessGroup(cmd)

	waitCondition := step.Wait
	if waitCondition == "" {
		waitCondition = WaitCompletion
	}

	// Explicit bounded on_cancel cleanup is allowed after storage failure
	// (checkpointCleanupKey). Preserve that existing best-effort release path;
	// ordinary command dispatch always requires a durable launch intent.
	cleanupAfterCheckpointFailure, _ := ctx.Value(checkpointCleanupKey{}).(bool)
	journalCommand := !(cleanupAfterCheckpointFailure && e.checkpointFailure() != nil)
	var exitCodeFile string
	if journalCommand && e.config.ProjectDir != "" && waitCondition != WaitNone {
		exitCodeFile = stepExitReceiptPath(e.config.ProjectDir, e.state.RunID, step.ID, result.StartedAt)
	}
	record := CommandExecutionState{
		Version:         commandExecutionVersion,
		StepID:          step.ID,
		StepHash:        stepHash,
		Status:          commandExecutionStarting,
		ContainmentTier: previewContainmentTier(cmdCtx),
		ExitCodeFile:    exitCodeFile,
		Background:      waitCondition == WaitNone,
		StartedAt:       result.StartedAt,
	}
	if journalCommand {
		if deferred, _ := ctx.Value(deferredAdmissionPersistKey{}).(*deferredAdmissionState); deferred != nil {
			deferred.pending = false
		}
		if err := e.saveCommandExecution(record); err != nil {
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			result.Error = stepRuntimeError(step, StepKindCommand, "checkpoint", err.Error(), "restore durable storage before retrying", "")
			return result
		}
	}
	// Before Start there can be no command process. After Start only the
	// owned process-group waiter can prove settlement. Persist that proof
	// before executeStep clears scheduler bookkeeping or another worker saves.
	commandSettled := true
	commandCleanupReturned := false
	defer func() {
		if !journalCommand || (!commandSettled && !commandCleanupReturned) {
			return
		}
		record.Result = result
		if commandSettled {
			record.Status, record.SettledAt = commandExecutionSettled, time.Now()
		} else {
			// Supervision ended, but termination was not proved. Persist the
			// actual failure without leaving a misleading running receipt or
			// granting the replay permission carried only by settled receipts.
			record.Status, record.SettledAt = commandExecutionUnresolved, time.Time{}
		}
		// When the direct caller (finishStep, runPostPipelineSteps,
		// runOnCancelSteps) is guaranteed to persist state immediately after
		// executeStep returns with no intervening OnSuccess hooks, fold the
		// settled command receipt and step result into that single atomic
		// checkpoint write.
		if callerStep, _ := ctx.Value(callerPersistsSettledCommandKey{}).(string); commandSettled && result.Status == StatusCompleted && len(step.OnSuccess) == 0 && callerStep == step.ID {
			if err := e.recordCommandExecutionInMemory(record); err == nil {
				return
			}
		}
		// A failed save stops the workflow through its sticky checkpoint error,
		// while retaining the actual command outcome in the returned state.
		_ = e.saveCommandExecution(record)
	}()
	if e.stopBeforeDispatch(cmdCtx, &result) {
		return result
	}
	if exitCodeFile != "" {
		_ = os.MkdirAll(filepath.Dir(exitCodeFile), 0o700)
	}
	launchMeta, err := startCommandWithContainment(cmdCtx, cmd, commandStartOptions{
		RecordLaunchMetadata: journalCommand,
		ExitCodeFile:         exitCodeFile,
		StepID:               step.ID,
		StepHash:             stepHash,
		OutputLimit:          e.limits.MaxCommandStdoutBytes,
		MergeStderr:          stderrBuf == nil,
	})
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "command", "command",
			fmt.Sprintf("start failed: %v", err),
			"check shell syntax, executable availability, and project_dir",
			err.Error())
		result.FinishedAt = time.Now()
		slog.Error("command step start failed",
			"run_id", e.state.RunID,
			"step_id", step.ID,
			"error", err,
		)
		return result
	}
	commandSettled = false
	record.Status = commandExecutionRunning
	record.ProcessID = cmd.Process.Pid
	record.LeaderPID = launchMeta.LeaderPID
	record.LeaderStartTimeTicks = launchMeta.LeaderStartTimeTicks
	record.ContainmentTier = launchMeta.Tier
	record.CgroupPath = launchMeta.CgroupPath
	record.ExitCodeFile = launchMeta.ExitCodeFile
	if hook, _ := ctx.Value(commandStartedTestHookKey{}).(func(int)); hook != nil {
		hook(cmd.Process.Pid)
	}
	if journalCommand {
		if err := e.saveCommandExecution(record); err != nil {
			// The sticky checkpoint failure has already cancelled the run,
			// so stop the owned group. The command may nevertheless have
			// finished (or written partial output) before storage failed:
			// keep its capture as in-memory evidence, as the settled path
			// does when its final save fails.
			cmdCancel()
			cleanup := waitCommandWithProcessGroupCleanup(cmdCtx, cmd)
			commandSettled = cleanup.Settled
			commandCleanupReturned = true
			result.Output = e.capturedCommandOutput(step, stdoutBuf, stderrBuf)
			result.Status, result.FinishedAt = StatusFailed, time.Now()
			cleanupErr := cleanup.Err
			if !cleanup.Settled {
				cleanupErr = errors.Join(cleanupErr, uncertainCommandExecutionError(step.ID, record.ProcessID))
			}
			var details string
			if cleanupErr != nil {
				details = cleanupErr.Error()
			}
			result.Error = stepRuntimeError(step, StepKindCommand, "checkpoint", err.Error(), "inspect the command group and restore durable storage before retrying", details)
			return result
		}
	}

	if waitCondition == WaitNone {
		startedAt := result.StartedAt
		stepID := step.ID
		workflowName := workflow.Name
		backgroundRecord := record
		backgroundCtx, backgroundCancel := ctx, context.CancelFunc(func() {})
		if step.Timeout.Duration > 0 {
			// An explicit limit belongs to the command's whole lifetime,
			// including its asynchronous group cleanup. Transfer the cancel
			// function so the synchronous launch acknowledgement cannot stop
			// the process. Unbounded sidecars retain the run lifetime instead
			// of inheriting the configured foreground default.
			backgroundCtx, backgroundCancel = cmdCtx, cmdCancel
			cancelCommandContext = false
		}
		releaseScopes := retainCommandCancellationScopes(backgroundCtx)
		e.backgroundCommandWG.Add(1)
		go func() {
			defer e.backgroundCommandWG.Done()
			defer releaseScopes()
			defer backgroundCancel()
			cleanup := waitCommandWithProcessGroupCleanup(backgroundCtx, cmd)
			// A later workflow cancellation must not erase the deadline that
			// actually stopped this command. Natural completion is still a
			// success if its deadline fires only after the waiter returned.
			// An enclosing container deadline also owns the retained sidecar
			// lifetime after that container's foreground work has completed.
			deadlineCause := context.Cause(backgroundCtx)
			timedOut := cleanup.Cancelled && errors.Is(deadlineCause, context.DeadlineExceeded)
			cleanupErr := cleanup.Err
			if !cleanup.Settled {
				// Keep the launch receipt unresolved and also carry the
				// cleanup failure into the workflow's terminal outcome. A
				// detached child can still act after this worker returns.
				cleanupErr = errors.Join(cleanupErr, uncertainCommandExecutionError(stepID, backgroundRecord.ProcessID))
			}
			if timedOut {
				cleanupErr = errors.Join(deadlineCause, cleanupErr)
			}
			// Expected workflow shutdown can stop a healthy sidecar. A natural
			// failure, including one observed before shutdown began signalling,
			// must still reach the terminal outcome without retrying background
			// work or changing the already-published launch acknowledgement.
			if !cleanup.Settled || timedOut || (!cleanup.Cancelled && cleanup.Err != nil) || cleanup.ExitBeforeSignalErr != nil {
				backgroundErr := cleanupErr
				if cleanup.Settled && !timedOut && cleanup.ExitBeforeSignalErr != nil {
					// Routine workflow shutdown must not attach its cancellation
					// sentinel to a proven earlier execution failure. The receipt
					// below still preserves every cleanup diagnostic.
					backgroundErr = cleanup.ExitBeforeSignalErr
				}
				e.stateMu.Lock()
				if e.backgroundCommandErrors == nil {
					e.backgroundCommandErrors = make(map[string]error)
				}
				e.backgroundCommandErrors[stepID] = backgroundErr
				e.stateMu.Unlock()
			}
			if journalCommand {
				finished := time.Now()
				backgroundRecord.Status, backgroundRecord.SettledAt = commandExecutionSettled, finished
				backgroundRecord.Result = StepResult{StepID: stepID, AgentType: "command", Status: StatusCompleted, StartedAt: startedAt, FinishedAt: finished}
				if !cleanup.Settled {
					backgroundRecord.Status, backgroundRecord.SettledAt = commandExecutionUnresolved, time.Time{}
				}
				if cleanup.Cancelled || cleanupErr != nil {
					backgroundRecord.Result.Status = StatusFailed
					errorType := "command"
					reason := "background command cleanup failed"
					hint := "inspect the command execution before resuming"
					if !cleanup.Settled {
						errorType = "execution_unknown"
					}
					if cleanup.Cancelled && cleanup.ExitBeforeSignalErr == nil {
						backgroundRecord.Result.Status = StatusCancelled
						errorType = "cancelled"
						if cleanupErr == nil {
							cleanupErr = context.Canceled
						}
					}
					if timedOut {
						backgroundRecord.Result.Status = StatusFailed
						errorType = "timeout"
						reason = "background command exceeded an enclosing execution deadline"
						hint = "inspect the enclosing workflow or container timeout"
						if deadlineCause == timeoutCause {
							reason = fmt.Sprintf("background command timed out after %s", timeout)
							hint = "increase step.timeout or reduce command runtime"
						}
						if !cleanup.Settled {
							hint = "inspect the command group before resuming; settlement is uncertain even though its timeout elapsed"
						}
					}
					backgroundStep := &Step{ID: stepID}
					backgroundRecord.Result.Output = e.capturedCommandOutput(backgroundStep, stdoutBuf, stderrBuf)
					backgroundRecord.Result.Error = stepRuntimeError(backgroundStep, StepKindCommand, errorType,
						reason, hint, cleanupErr.Error())
					backgroundRecord.Result.RerunOnResume = cleanup.Settled
				}
				_ = e.saveCommandExecution(backgroundRecord) // Sticky checkpoint failure cancels the run.
			}
			if !cleanup.Cancelled {
				return
			}
			slog.Warn(EventCommandCancelled,
				"run_id", e.runIDForLog(),
				"workflow", workflowName,
				"step_id", stepID,
				"agent_type", "command",
				FieldDurationMS, time.Since(startedAt).Milliseconds(),
				"bytes_captured", stdoutBuf.Len(),
				FieldSignalSent, cleanup.SignalSent,
				"timed_out", timedOut,
			)
			// bd-yrnue: the synchronous return below recorded StatusCompleted,
			// but the background process has now been killed by cancellation
			// cleanup. Mark the persisted step result for rerun so resume
			// relaunches the sidecar instead of skipping it.
			e.markFireAndForgetCancelled(stepID, workflowName)
		}()
		result.Status = StatusCompleted
		result.FinishedAt = time.Now()
		slog.Info("command step fire-and-forget",
			"run_id", e.state.RunID,
			"step_id", step.ID,
		)
		return result
	}

	// bd-zfdjd.7: emit periodic heartbeat events while the command runs so
	// operators can distinguish "still working" from "stuck" without
	// tailing stdout. The first tick fires at commandHeartbeatInterval, so
	// short commands never emit one. The interval is sampled inside the
	// goroutine but we only wait on it after closing heartbeatDone, which
	// gives the goroutine a happens-before edge to read the value (bd-48ckr).
	heartbeatDone := make(chan struct{})
	heartbeatExited := make(chan struct{})
	go func() {
		defer close(heartbeatExited)
		interval := commandHeartbeatInterval
		if interval <= 0 {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ticker.C:
				slog.Info(EventCommandHeartbeat,
					"run_id", e.runIDForLog(),
					"workflow", workflow.Name,
					"step_id", step.ID,
					"agent_type", "command",
					FieldDurationMS, time.Since(result.StartedAt).Milliseconds(),
					"bytes_captured", stdoutBuf.Len(),
				)
			}
		}
	}()

	cleanup := waitCommandWithProcessGroupCleanup(cmdCtx, cmd)
	commandSettled = cleanup.Settled
	commandCleanupReturned = true
	close(heartbeatDone)
	// bd-48ckr: wait for the heartbeat goroutine to fully exit before
	// returning so test-injected mutations (commandHeartbeatInterval,
	// slog.Default) and production cleanup never race the goroutine's
	// final select-loop iteration.
	<-heartbeatExited
	waitErr := cleanup.Err
	if !cleanup.Settled {
		waitErr = errors.Join(waitErr, uncertainCommandExecutionError(step.ID, record.ProcessID))
	}

	if cleanup.Cancelled {
		slog.Warn(EventCommandCancelled,
			"run_id", e.state.RunID,
			"workflow", workflow.Name,
			"step_id", step.ID,
			"agent_type", "command",
			FieldDurationMS, time.Since(result.StartedAt).Milliseconds(),
			"bytes_captured", stdoutBuf.Len(),
			FieldSignalSent, cleanup.SignalSent,
		)
	}
	result.Output = e.capturedCommandOutput(step, stdoutBuf, stderrBuf)

	if waitErr != nil {
		if ctx.Err() != nil {
			result.Status = StatusCancelled
			errorType := "cancelled"
			reason := "cancelled by workflow context"
			if ctx.Err() == context.DeadlineExceeded {
				errorType = "timeout"
				reason = "workflow exceeded global timeout"
			}
			result.Error = stepRuntimeError(step, "command", errorType,
				reason,
				"retry the run if cancellation was not intentional",
				waitErr.Error())
			result.FinishedAt = time.Now()
			return result
		}
		if cmdCtx.Err() == context.DeadlineExceeded {
			result.Status = StatusFailed
			result.Error = stepRuntimeError(step, "command", "timeout",
				fmt.Sprintf("timed out after %s", timeout),
				"increase step.timeout or reduce command runtime",
				waitErr.Error())
			slog.Warn("command step timed out",
				"run_id", e.state.RunID,
				"step_id", step.ID,
				"timeout", timeout,
			)
			result.FinishedAt = time.Now()
			return result
		}
		var exitErr *exec.ExitError
		if !cleanup.Settled {
			result.Status = StatusFailed
			result.Error = stepRuntimeError(step, StepKindCommand, "execution_unknown",
				"command cleanup could not verify settlement",
				"inspect the command group and its effects before deliberately replaying it", waitErr.Error())
		} else if errors.As(waitErr, &exitErr) {
			result.Status = StatusFailed
			result.Error = commandExitStepError(step, exitErr.ExitCode())
			slog.Warn("command step exited non-zero",
				"run_id", e.state.RunID,
				"step_id", step.ID,
				"exit_code", exitErr.ExitCode(),
			)
		} else {
			result.Status = StatusFailed
			result.Error = stepRuntimeError(step, "command", "command",
				fmt.Sprintf("wait failed: %v", waitErr),
				"check command process lifecycle and project_dir",
				waitErr.Error())
			slog.Error("command step failed",
				"run_id", e.state.RunID,
				"step_id", step.ID,
				"error", waitErr,
			)
		}
		result.FinishedAt = time.Now()
		return result
	}

	result = e.completeCommandResult(step, result)
	result.FinishedAt = time.Now()
	slog.Info("command step completed",
		"run_id", e.state.RunID,
		"step_id", step.ID,
	)
	return result
}

// capturedCommandOutput returns a started command's trimmed stdout capture
// (stderr too when merged), marking and logging capture truncation. Callers
// read it after the command's wait and group cleanup have returned, so it
// holds everything the command wrote before it was stopped.
func (e *Executor) capturedCommandOutput(step *Step, stdoutBuf, stderrBuf *cappedWriter) string {
	output := capturedCommandText(stdoutBuf)
	if stdoutBuf.Truncated() {
		slog.Warn("command stdout truncated",
			"run_id", e.state.RunID,
			"step_id", step.ID,
			"bytes_total", stdoutBuf.Total(),
			"limit", e.limits.MaxCommandStdoutBytes,
		)
	}
	if stderrBuf != nil && stderrBuf.Truncated() {
		slog.Warn("command stderr truncated",
			"run_id", e.state.RunID,
			"step_id", step.ID,
			"bytes_total", stderrBuf.Total(),
			"limit", e.limits.MaxCommandStderrBytes,
		)
	}
	return output
}

func commandExitStepError(step *Step, exitCode int) *StepError {
	return stepRuntimeError(step, StepKindCommand, "exit", fmt.Sprintf("exit_code=%d", exitCode),
		"inspect stdout/stderr and command arguments", fmt.Sprintf("exit_code=%d", exitCode))
}

// Live execution and operator recovery use the same output parser and warning
// policy. The caller retains its original execution or observation timestamps;
// the scheduler remains responsible for publishing named and dependent outputs.
func (e *Executor) completeCommandResult(step *Step, result StepResult) StepResult {
	if step.OutputParse.Type != "" && step.OutputParse.Type != "none" {
		parsed, err := e.parseOutput(result.Output, step.OutputParse)
		if err != nil {
			e.stateMu.Lock()
			e.state.Errors = append(e.state.Errors, ExecutionError{
				StepID:    step.ID,
				Type:      "parse",
				Message:   fmt.Sprintf("failed to parse output: %v", err),
				Timestamp: time.Now(),
				Fatal:     false,
			})
			e.stateMu.Unlock()
		} else {
			result.ParsedData = parsed
		}
	}

	result.Status = StatusCompleted
	return result
}

// executeTemplate reads a template file, substitutes <KEY> placeholders with
// step Params/Args, validates declared placeholders, and dispatches the
// rendered text to a pane. Wait/timeout behavior mirrors the prompt path.
func (e *Executor) executeTemplate(ctx context.Context, step *Step, workflow *Workflow) StepResult {
	copy := *step
	step = &copy
	result := StepResult{
		StepID:    step.ID,
		Status:    StatusRunning,
		StartedAt: time.Now(),
		AgentType: "template",
	}
	stepHash, err := agentStepHash(step)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, StepKindTemplate, "recovery", err.Error(), "inspect the saved step definition", "")
		return result
	}
	if delivery, recorded := e.loadAgentDelivery(step.ID); recorded && delivery.Status != agentDeliveryNotSent && !e.config.DryRun {
		return e.executeAgentDelivery(ctx, step, workflow, StepKindTemplate, stepHash, "", "", "")
	}

	// bd-2xka8: bind pane metadata before rendering+substitution so
	// ${pane.X} inside the template body or params resolves against the
	// step's configured pane.
	releasePaneVars := e.bindStepPaneMetadata(step)
	defer releasePaneVars()

	templatePath := e.resolveTemplatePath(step.Template)
	if templatePath == "" {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "template",
			fmt.Sprintf("template file not found: %s", step.Template),
			"place the template beside the workflow file, under project_dir, or use an absolute path",
			"")
		result.FinishedAt = time.Now()
		return result
	}

	content, err := os.ReadFile(templatePath)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "template",
			fmt.Sprintf("failed to read template: %v", err),
			"check template path permissions and project_dir",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}

	if int64(len(content)) > e.limits.MaxTemplateBytes {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "limit_exceeded",
			fmt.Sprintf("template file %s exceeds size limit (%d bytes > %d max)", step.Template, len(content), e.limits.MaxTemplateBytes),
			"raise settings.limits.max_template_bytes or split the template",
			"")
		result.FinishedAt = time.Now()
		slog.Error("pipeline.limit.exceeded",
			"run_id", e.state.RunID,
			"step_id", step.ID,
			"limit", "max_template_bytes",
			"actual", len(content),
			"max", e.limits.MaxTemplateBytes,
		)
		return result
	}

	reserved := ReservedPlaceholders(e.config.ProjectDir, e.config.Session)
	rendered, err := RenderTemplate(string(content), step.Params, step.Args, reserved)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "template",
			fmt.Sprintf("template rendering failed: %v", err),
			"provide every declared template parameter through params or args",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}

	rendered, err = e.substituteVariablesStrictCtx(ctx, rendered)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "substitution",
			fmt.Sprintf("failed to substitute variables in rendered template: %v", err),
			"check that every ${var}, ${env.X}, ${steps.X.output}, and ${defaults.X} reference in the template is defined",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}

	paneID, agentType, err := e.selectPane(ctx, step)
	if err != nil {
		result.Status = StatusFailed
		result.Error = stepRuntimeError(step, "template", "routing",
			fmt.Sprintf("failed to select pane: %v", err),
			"set exactly one of pane, agent, or route and verify panes are available",
			err.Error())
		result.FinishedAt = time.Now()
		return result
	}
	result.PaneUsed = paneID
	result.AgentType = agentType

	if e.config.DryRun {
		result.Status = StatusCompleted
		result.Output = dryRunOutput(step,
			fmt.Sprintf("Would dispatch template %s (%d chars) to pane %s", step.Template, len(rendered), paneID))
		result.FinishedAt = time.Now()
		return result
	}

	slog.Info("template step starting",
		"run_id", e.state.RunID,
		"workflow", workflow.Name,
		"step_id", step.ID,
		"agent_type", "template",
		"pane_id", paneID,
		"template", step.Template,
	)

	if workflow.Settings.DispatchLoggingEnabled() {
		e.writeDispatchLog(step.ID, rendered, dispatchLogOptions{
			Template: step.Template,
			PaneID:   paneID,
			Session:  e.config.Session,
			Params:   step.Params,
			Args:     step.Args,
		})
	}

	return e.executeAgentDelivery(ctx, step, workflow, StepKindTemplate, stepHash, rendered, paneID, agentType)
}

func (e *Executor) markTemplateCancelled(result *StepResult, step *Step, workflow *Workflow, paneID string, reason string) StepResult {
	if reason == "" {
		reason = "cancelled by workflow context"
	}
	result.Status = StatusCancelled
	result.SkipReason = reason
	result.SkipKind = SkipKindCancelled
	result.Error = stepRuntimeError(step, "template", "cancelled",
		reason,
		"retry the run if cancellation was not intentional",
		"")
	result.FinishedAt = time.Now()
	slog.Warn(EventTemplateCancelled,
		"run_id", e.runIDForLog(),
		"workflow", workflow.Name,
		"step_id", step.ID,
		"agent_type", "template",
		"pane_id", paneID,
		FieldDurationMS, result.FinishedAt.Sub(result.StartedAt).Milliseconds(),
	)
	return *result
}

// executeAgentDelivery is the shared prompt/template delivery lifecycle. The
// journal outlives InFlightSteps: cancellation stops observation, not the agent
// process in tmux, and ordinary recovery must never submit that work again.
func (e *Executor) executeAgentDelivery(ctx context.Context, step *Step, workflow *Workflow, kind, stepHash, prompt, paneID, agentType string) StepResult {
	result := StepResult{StepID: step.ID, Status: StatusRunning, StartedAt: time.Now(), PaneUsed: paneID, AgentType: agentType}
	fail := func(typ string, err error) StepResult {
		result.FinishedAt = time.Now()
		if checkpointErr := e.checkpointFailure(); checkpointErr != nil {
			err, typ = errors.Join(err, checkpointErr), "checkpoint"
		} else if ctx.Err() != nil {
			if kind == StepKindTemplate {
				return e.markTemplateCancelled(&result, step, workflow, result.PaneUsed, ctx.Err().Error())
			}
			result.Status, result.SkipKind, result.SkipReason = StatusCancelled, SkipKindCancelled, ctx.Err().Error()
			return result
		}
		result.Status = StatusFailed
		hint := "inspect the original pane and saved delivery before an intentional --mode=restart-failed or reset"
		if receipt, ok := e.loadAgentDelivery(step.ID); ok && receipt.Status == agentDeliverySending {
			hint = fmt.Sprintf("inspect the original pane and ntm pipeline recover %s; explicitly accept the exact receipt if delivery is confirmed, then resume without sending again", e.config.RunID)
		}
		if typ == "not_dispatched" {
			hint = "restore the live agent composer and retry or resume normally; no prompt was sent"
		}
		result.Error = stepRuntimeError(step, kind, typ, err.Error(), hint, err.Error())
		// A failed send or an expired wait leaves its evidence in the pane:
		// what the agent last printed and whether it reads idle or busy. Keep
		// it with the error so status and the API can show why after the pane
		// has moved on.
		if typ == "send" || typ == "timeout" {
			result.Error.PaneOutput = e.captureErrorContext(result.PaneUsed, 50)
			result.Error.AgentState = e.detectAgentState(result.PaneUsed)
		}
		return result
	}
	record, recorded := e.loadAgentDelivery(step.ID)
	if recorded {
		result.PaneUsed, result.AgentType, result.StartedAt = record.PaneID, record.AgentType, record.StartedAt
		if record.Version != agentDeliveryVersion || record.StepID != step.ID || record.Kind != kind || record.StepHash != stepHash || record.Session != e.config.Session {
			return fail("recovery", errors.New("saved agent delivery does not match this step, session, or definition; refusing to replay"))
		}
		if record.Endpoint != e.agentDeliveryEndpoint() {
			return fail("recovery", fmt.Errorf("saved agent delivery belongs to tmux endpoint %q, not %q; refusing to redirect it", record.Endpoint, e.agentDeliveryEndpoint()))
		}
		if record.Status == agentDeliverySending {
			return fail("delivery_unknown", errors.New("agent prompt delivery outcome is unknown; ordinary resume and automatic retry will not submit it again"))
		}
		if record.Status != agentDeliveryNotSent && record.Status != agentDeliveryDelivered && record.Status != agentDeliveryCompleted {
			return fail("recovery", fmt.Errorf("invalid saved agent delivery status %q", record.Status))
		}
		result.Output = record.Output
		if record.Status == agentDeliveryCompleted {
			return e.completedAgentDelivery(step, result, record.CompletedAt)
		}
		if record.Status == agentDeliveryNotSent {
			// The previous owner durably proved that it sent no prompt bytes.
			// The prompt/template adapter has rendered a fresh attempt; keep
			// its selected target instead of treating unsent work as delivered.
			recorded = false
			result.PaneUsed, result.AgentType, result.StartedAt = paneID, agentType, time.Now()
		} else {
			paneID, agentType = record.PaneID, record.AgentType
		}
	}

	release, err := e.acquirePaneLockCrossProcess(ctx, paneID)
	if err != nil {
		applyPaneLockFailure(&result, paneID, err)
		return result
	}
	defer release()
	if e.stopBeforeDispatch(ctx, &result) {
		return result
	}
	if !recorded {
		endpoint := e.agentDeliveryEndpoint()
		pane, err := e.agentDeliveryPane(ctx, paneID, 0, endpoint)
		if err != nil {
			return fail("recovery", err)
		}
		if agentType == "" {
			agentType = "unknown"
		}
		sum := sha256.Sum256([]byte(prompt))
		normalizedPrompt := status.NormalizeAgentEcho(prompt)
		echoSum := sha256.Sum256([]byte(normalizedPrompt))
		echoLength := len(normalizedPrompt)
		if echoLength > agentDeliveryMaxCaptureBytes {
			// A prompt larger than the capture window cannot provide a
			// complete repaint anchor, but retains ordinary delivery behavior.
			echoLength = 0
		}
		var piEcho status.PromptEchoFingerprint
		piEchoSupported := true
		if strings.EqualFold(strings.TrimSpace(agentType), "pi") && step.Wait != WaitNone {
			piEcho, _, piEchoSupported = status.PiPromptEcho(prompt)
		}
		record = AgentDeliveryState{
			Version: agentDeliveryVersion, StepID: step.ID, Kind: kind,
			Session: e.config.Session, Endpoint: endpoint, PaneID: paneID, PanePID: pane.PID,
			AgentType: agentType, StepHash: stepHash, PromptHash: hex.EncodeToString(sum[:]),
			PromptEchoHash:   hex.EncodeToString(echoSum[:]),
			PromptEchoLength: echoLength,
			PiPromptEchoHash: piEcho.Hash, PiPromptEchoLength: piEcho.Length,
			Status: agentDeliveryNotSent, StartedAt: time.Now(),
		}
		// Preserve positive non-delivery evidence before the preflight. An
		// unfinished step with no receipt is intentionally unsafe to replay,
		// while this phase can be retried or resumed after a pane recovers.
		if err := e.saveAgentDelivery(record); err != nil {
			return fail("checkpoint", err)
		}
		if !piEchoSupported {
			return fail("not_dispatched", errors.New("pi prompt contains Markdown whose rendered echo cannot be attributed safely; simplify the prompt before retrying"))
		}
		guardedCtx, guardErr := e.guardAgentDelivery(ctx, pane, agentType, endpoint)
		if guardErr != nil {
			return fail("not_dispatched", guardErr)
		}
		ctx = guardedCtx
		if err := e.tmuxClient().PrepareDelivery(ctx, pane, agentType); err != nil {
			return fail("not_dispatched", err)
		}
		record.BeforeOutput, err = e.captureAgentDelivery(ctx, record)
		if err != nil {
			return fail("capture", err)
		}
		// Write the uncertain attempt before transport. A failed save, paste,
		// or submission verifier never authorizes a second automatic send.
		record.Status = agentDeliverySending
		if err := e.saveAgentDelivery(record); err != nil {
			return fail("checkpoint", err)
		}
		// The intent write can take time. Refresh the last pre-transport
		// boundary so output from an earlier turn during preparation is excluded.
		boundary, err := e.captureAgentDelivery(ctx, record)
		if err != nil {
			return fail("capture", err)
		}
		if boundary != record.BeforeOutput {
			record.BeforeOutput = boundary
			if err := e.saveAgentDelivery(record); err != nil {
				return fail("checkpoint", err)
			}
		}
		if e.stopBeforeDispatch(ctx, &result) {
			return result
		}
		pane, err = e.agentDeliveryPane(ctx, record.PaneID, record.PanePID, record.Endpoint)
		if err != nil {
			return fail("recovery", err)
		}
		// Storage and boundary capture can outlast the original ready frame.
		// Check the shared gate again at the final paste boundary. Only a
		// guaranteed pre-actuation refusal may release this exact unsent
		// intent; every transport or verification failure remains uncertain.
		if err := e.tmuxClient().PrepareDelivery(ctx, pane, agentType); err != nil {
			if !dispatch.IsGuaranteedNoDeliveryActuation(err) {
				return fail("delivery_unknown", fmt.Errorf("delivery preflight did not prove non-actuation: %w", err))
			}
			if err := e.markAgentDeliveryNotSent(record); err != nil {
				return fail("checkpoint", err)
			}
			return fail("not_dispatched", err)
		}
		// Readiness itself captures the pane. Recheck the original process
		// and endpoint after those external calls so a respawn or client
		// switch during the gate cannot redirect a durably addressed send.
		pane, err = e.agentDeliveryPane(ctx, record.PaneID, record.PanePID, record.Endpoint)
		if err != nil {
			return fail("recovery", err)
		}
		if err := dispatch.RefuseDeadAgentPane(pane); err != nil {
			if err := e.markAgentDeliveryNotSent(record); err != nil {
				return fail("checkpoint", err)
			}
			return fail("not_dispatched", err)
		}
		if e.stopBeforeDispatch(ctx, &result) {
			return result
		}
		if err := e.pasteAgentPrompt(ctx, paneID, prompt); err != nil {
			return fail("send", fmt.Errorf("failed to send prompt; delivery outcome is unknown: %w", err))
		}
		if err := e.confirmSubmission(ctx, paneID, prompt, agentType); err != nil {
			return fail("send", fmt.Errorf("%s; delivery outcome is unknown", submissionFailureMessage(err)))
		}
		if _, err := e.agentDeliveryPane(ctx, record.PaneID, record.PanePID, record.Endpoint); err != nil {
			return fail("recovery", err)
		}
		record.Status, record.DeliveredAt = agentDeliveryDelivered, time.Now()
		if err := e.saveAgentDelivery(record); err != nil {
			return fail("checkpoint", err)
		}
	}
	result.PaneUsed, result.AgentType, result.StartedAt = record.PaneID, record.AgentType, record.StartedAt
	collect := func() (bool, error) {
		current, err := e.captureAgentDelivery(ctx, record)
		if errors.Is(err, errIncompleteAgentCapture) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		next, ready, err := observeAgentDelivery(record, current)
		if err != nil {
			return false, err
		}
		if next.BeforeOutput != record.BeforeOutput || next.Output != record.Output {
			if err := e.saveAgentDelivery(next); err != nil {
				return false, err
			}
		}
		record = next
		result.Output = record.Output
		return ready, nil
	}
	wait := step.Wait
	if wait == "" {
		wait = WaitCompletion
	}
	timeout := e.config.DefaultTimeout
	if step.Timeout.Duration > 0 {
		timeout = step.Timeout.Duration
	}
	switch wait {
	case WaitNone:
		// Submission itself fulfills this explicit fire-and-forget contract.
		// Do not turn the immediate prompt echo into a response or wait for one.
	case WaitTime:
		remaining := time.Until(record.DeliveredAt.Add(timeout))
		if remaining > 0 {
			timer := time.NewTimer(remaining)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return fail("cancelled", ctx.Err())
			case <-timer.C:
			}
		}
		if _, err := collect(); err != nil {
			return fail("capture", err)
		}
	case WaitCompletion, WaitIdle:
		deadline := time.Now().Add(timeout)
		remaining := timeout
		for {
			if err := e.waitForIdle(ctx, paneID, remaining, collect); err != nil {
				// Preserve partial output even when the deadline precedes the first
				// idle poll. Cancellation never starts a new uncancelled capture.
				if ctx.Err() == nil && e.checkpointFailure() == nil {
					if _, captureErr := collect(); captureErr != nil {
						err = errors.Join(err, captureErr)
					}
				}
				return fail("timeout", fmt.Errorf("waiting for the original agent delivery: %w", err))
			}
			if !strings.EqualFold(strings.TrimSpace(record.AgentType), "pi") {
				break
			}
			// The last idle observation can itself race a pi redraw. Require
			// one more complete, attributed frame before persisting success;
			// a partial frame must earn another idle streak within the same
			// original deadline, rather than extending the caller's timeout.
			ready, err := collect()
			if err != nil {
				return fail("capture", err)
			}
			if ready {
				break
			}
			remaining = time.Until(deadline)
		}
	}
	// Preserve completion before releasing pane ownership or returning to the
	// containing foreach/parallel scheduler, which may checkpoint later.
	record.Status, record.CompletedAt, record.BeforeOutput = agentDeliveryCompleted, time.Now(), ""
	if err := e.saveAgentDelivery(record); err != nil {
		return fail("checkpoint", err)
	}
	return e.completedAgentDelivery(step, result, record.CompletedAt)
}

func (e *Executor) completedAgentDelivery(step *Step, result StepResult, finished time.Time) StepResult {
	if step.Wait != WaitNone && step.OutputParse.Type != "" && step.OutputParse.Type != "none" {
		parsed, err := e.parseOutput(result.Output, step.OutputParse)
		if err != nil {
			e.stateMu.Lock()
			e.state.Errors = append(e.state.Errors, ExecutionError{StepID: step.ID, Type: "parse", Message: fmt.Sprintf("failed to parse output: %v", err), Timestamp: time.Now()})
			e.stateMu.Unlock()
		} else {
			result.ParsedData = parsed
		}
	}
	result.Status, result.FinishedAt = StatusCompleted, finished
	return result
}

func (e *Executor) agentDeliveryEndpoint() string {
	if client, ok := e.tmuxClient().(interface{ Endpoint() string }); ok {
		return client.Endpoint()
	}
	return "local"
}

// Keep the original agent identity through composer preparation, prompt input,
// and submission rescue. A successful readiness probe cannot authorize later
// keystrokes in a replacement process or on a different tmux server.
func (e *Executor) guardAgentDelivery(ctx context.Context, pane tmux.Pane, agentType, endpoint string) (context.Context, error) {
	planned := tmux.AgentType(agentType).Canonical()
	observed := pane.Type.Canonical()
	if !planned.IsRegisteredAgent() {
		planned = observed
	}
	if !planned.IsRegisteredAgent() {
		return ctx, nil
	}
	if (observed.IsRegisteredAgent() && observed != planned) ||
		(pane.RecordedType != "" && pane.RecordedType.Canonical() != planned) {
		return ctx, fmt.Errorf("agent pane %s ownership changed before delivery: %w", pane.ID, tmux.ErrPaneIdentityChanged)
	}
	// Losing a self-authored title must not downgrade an already selected
	// agent delivery into unguarded user-pane input.
	pane.Type = planned
	ctx = tmux.WithObservedPaneAgentType(ctx, pane)
	return tmux.WithPaneMutationGuard(ctx, pane.ID, pane.PID, func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.agentDeliveryEndpoint() != endpoint {
			return fmt.Errorf("tmux endpoint changed from %q before pane input; refusing to redirect delivery", endpoint)
		}
		return nil
	})
}

// Both workflow and shorthand delivery use the context-aware production
// transport so cancellation and the pane guard reach paste and Enter. Injected
// transports without that port retain their deterministic in-memory behavior.
func (e *Executor) pasteAgentPrompt(ctx context.Context, paneID, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if client, ok := e.tmuxClient().(interface {
		PasteKeysContext(context.Context, string, string, bool) error
	}); ok {
		return client.PasteKeysContext(ctx, paneID, prompt, true)
	}
	return e.tmuxClient().PasteKeys(paneID, prompt, true)
}

func (e *Executor) agentDeliveryPane(ctx context.Context, paneID string, expectedPID int, endpoint string) (tmux.Pane, error) {
	if err := ctx.Err(); err != nil {
		return tmux.Pane{}, err
	}
	if e.agentDeliveryEndpoint() != endpoint {
		return tmux.Pane{}, fmt.Errorf("tmux endpoint changed from %q; refusing to redirect saved delivery", endpoint)
	}
	var panes []tmux.Pane
	var err error
	if client, ok := e.tmuxClient().(interface {
		GetPanesContext(context.Context, string) ([]tmux.Pane, error)
	}); ok {
		panes, err = client.GetPanesContext(ctx, e.config.Session)
	} else {
		panes, err = e.tmuxClient().GetPanes(e.config.Session)
	}
	if err != nil {
		return tmux.Pane{}, err
	}
	var found *tmux.Pane
	for _, pane := range panes {
		if pane.ID == paneID {
			if found != nil {
				return tmux.Pane{}, fmt.Errorf("agent pane %s has ambiguous membership", paneID)
			}
			copy := pane
			found = &copy
		}
	}
	if err := ctx.Err(); err != nil {
		return tmux.Pane{}, err
	}
	if e.agentDeliveryEndpoint() != endpoint {
		return tmux.Pane{}, fmt.Errorf("tmux endpoint changed from %q while observing saved delivery", endpoint)
	}
	if found == nil || found.Dead || found.PID <= 0 || (expectedPID > 0 && found.PID != expectedPID) {
		return tmux.Pane{}, fmt.Errorf("agent pane %s changed process lifetime or is unavailable; refusing to redirect its saved delivery", paneID)
	}
	return *found, nil
}

var errIncompleteAgentCapture = errors.New("pi composer is incomplete or unrecognized; a complete response frame is required")

func (e *Executor) captureAgentDelivery(ctx context.Context, record AgentDeliveryState) (string, error) {
	if _, err := e.agentDeliveryPane(ctx, record.PaneID, record.PanePID, record.Endpoint); err != nil {
		return "", err
	}
	var output string
	var err error
	if client, ok := e.tmuxClient().(interface {
		CapturePaneOutputContext(context.Context, string, int) (string, error)
	}); ok {
		output, err = client.CapturePaneOutputContext(ctx, record.PaneID, 2000)
	} else {
		output, err = e.tmuxClient().CapturePaneOutput(record.PaneID, 2000)
	}
	if err != nil {
		return "", err
	}
	if len(output) > agentDeliveryMaxCaptureBytes {
		return "", fmt.Errorf("agent pane %s exceeds the %d-byte capture limit", record.PaneID, agentDeliveryMaxCaptureBytes)
	}
	if _, err := e.agentDeliveryPane(ctx, record.PaneID, record.PanePID, record.Endpoint); err != nil {
		return "", err
	}
	transcript, complete := status.AgentResponseTranscript(output, record.AgentType)
	if !complete {
		return "", errIncompleteAgentCapture
	}
	return strings.TrimRight(transcript, "\n"), nil
}

// observeAgentDelivery keeps evidence collection identical for durable and
// shorthand pipelines. A pi redraw may temporarily hide an old boundary, but
// it is never itself a response and never authorizes replacing partial output.
func observeAgentDelivery(record AgentDeliveryState, current string) (AgentDeliveryState, bool, error) {
	isPi := strings.EqualFold(strings.TrimSpace(record.AgentType), "pi")
	piEcho := status.PromptEchoFingerprint{Hash: record.PiPromptEchoHash, Length: record.PiPromptEchoLength}
	if isPi && (piEcho.Hash == "" || piEcho.Length <= 0) {
		return record, false, errors.New("saved pi delivery lacks rendered prompt identity; inspect the original pane before an intentional restart")
	}
	if isPi && (strings.TrimSpace(current) == "" || (len(current) < len(record.BeforeOutput) && strings.HasPrefix(record.BeforeOutput, current))) {
		// A blank or partly redrawn old frame cannot erase the durable
		// boundary or make prior output eligible for idle completion.
		return record, false, nil
	}
	delta, err := agentDeliveryNewOutput(record.BeforeOutput, current)
	output := record.Output
	if isPi && record.BeforeOutput == "" && output == "" {
		// A chrome-only initial capture has no transcript boundary. Startup
		// text appearing on the next frame is not itself an answer; wait for
		// the confirmed request's echo before attributing that new screen.
		recovered, ok := status.RecoverPiRepaint("", current, record.PromptEchoHash, record.PromptEchoLength, piEcho)
		if !ok {
			return record, false, nil
		}
		delta = recovered
	}
	if err != nil && isPi {
		previous := status.NormalizeAgentEcho(output)
		if previous == "" || status.MatchesAgentEcho(output, record.PromptEchoHash, record.PromptEchoLength, piEcho) {
			before := record.BeforeOutput
			if output != "" {
				// The echo may have appeared before pi cleared its old
				// history. Remove only our already-attributed suffix when
				// checking that this prompt was absent before submission.
				if !strings.HasSuffix(before, output) {
					return record, false, err
				}
				before = strings.TrimSuffix(before, output)
			}
			if recovered, ok := status.RecoverPiRepaint(before, current, record.PromptEchoHash, record.PromptEchoLength, piEcho); ok {
				delta, output, err = recovered, "", nil
			}
		}
	}
	if err != nil {
		return record, false, err
	}
	if len(output)+len(delta) > agentDeliveryMaxOutputBytes {
		return record, false, fmt.Errorf("agent response exceeds the %d-byte recovery evidence limit", agentDeliveryMaxOutputBytes)
	}
	record.BeforeOutput, record.Output = current, output+delta
	response := status.NormalizeAgentEcho(record.Output)
	echo := sha256.Sum256([]byte(response))
	echoOnly := hex.EncodeToString(echo[:]) == record.PromptEchoHash
	if isPi {
		// Even an append can contain a transformed or partly wrapped prompt.
		// A different whole-screen hash is not evidence of an answer. Require
		// one complete current echo and actual text after its last line.
		_, end, anchored := status.UniqueAgentEchoSpan(record.Output, record.PromptEchoHash, record.PromptEchoLength, piEcho)
		return record, anchored && strings.TrimSpace(record.Output[end:]) != "", nil
	}
	return record, response != "" && !echoOnly, nil
}

// A retained complete-line overlap supports normal scrollback rollover.
// A replacement screen is not evidence that the original request completed.
func agentDeliveryNewOutput(before, after string) (string, error) {
	if strings.HasPrefix(after, before) {
		return after[len(before):], nil
	}
	for i := 0; i < len(before); i++ {
		if before[i] == '\n' && i+1 < len(before) {
			suffix := before[i+1:]
			if strings.TrimSpace(suffix) != "" && strings.HasPrefix(after, suffix) {
				return after[len(suffix):], nil
			}
		}
	}
	return "", errors.New("saved agent output boundary is no longer visible; inspect the original pane before an intentional restart")
}

// resolveTemplatePath resolves a template reference to an absolute file path.
// Searches: workflow file directory, then ProjectDir, then treats it as absolute.
func (e *Executor) resolveTemplatePath(template string) string {
	if filepath.IsAbs(template) {
		if _, err := os.Stat(template); err == nil {
			return template
		}
		return ""
	}

	if e.config.WorkflowFile != "" {
		candidate := filepath.Join(filepath.Dir(e.config.WorkflowFile), template)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	if e.config.ProjectDir != "" {
		candidate := filepath.Join(e.config.ProjectDir, template)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	return ""
}

type dispatchLogOptions struct {
	Template string
	PaneID   string
	Session  string
	Params   map[string]interface{}
	Args     map[string]interface{}
}

// writeDispatchLog writes the rendered template content to session-logs/ in
// the audit format consumed by existing drift checks. Best-effort; failures are
// logged but not fatal.
func (e *Executor) writeDispatchLog(stepID, rendered string, opts ...dispatchLogOptions) {
	dir := e.config.ProjectDir
	if dir == "" {
		return
	}
	logDir := filepath.Join(dir, "session-logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		slog.Warn("failed to create session-logs dir", "run_id", e.runIDForLog(), "step_id", stepID, "error", err)
		return
	}

	var opt dispatchLogOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	// Nanosecond precision + a process-local sequence counter so two writes
	// from the same step in the same second (retry/recovery, foreach
	// fan-out, rapid repeated runs) cannot collide on a filename and silently
	// overwrite an earlier audit log (bd-45fs8). Sortable lexicographically.
	ts := time.Now().UTC().Format("20060102T150405.000000000Z")
	seq := atomic.AddUint64(&dispatchLogSeq, 1)
	filename := filepath.Join(logDir, fmt.Sprintf("dispatch-%s-%06d-%s.log", ts, seq, sanitizeDispatchLogStepID(stepID)))
	if err := os.WriteFile(filename, []byte(formatDispatchLog(opt, rendered)), 0o644); err != nil {
		slog.Warn("failed to write dispatch log", "run_id", e.runIDForLog(), "step_id", stepID, "error", err, "path", filename)
	}
}

func (e *Executor) runIDForLog() string {
	if e.state == nil {
		return ""
	}
	return e.state.RunID
}

func formatDispatchLog(opt dispatchLogOptions, rendered string) string {
	var b strings.Builder
	b.WriteString("=== Dispatch ===\n")
	fmt.Fprintf(&b, "MO: %s\n", opt.Template)
	fmt.Fprintf(&b, "Target pane: %s\n", opt.PaneID)
	fmt.Fprintf(&b, "Target session: %s\n", opt.Session)
	b.WriteString("Params:\n")
	for _, key := range sortedDispatchParamKeys(opt.Args, opt.Params) {
		fmt.Fprintf(&b, "  %s=%v\n", key, dispatchParamValue(key, opt.Args, opt.Params))
	}
	b.WriteString("=== Rendered ===\n")
	b.WriteString(rendered)
	if rendered != "" && !strings.HasSuffix(rendered, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

func sortedDispatchParamKeys(maps ...map[string]interface{}) []string {
	seen := make(map[string]bool)
	var keys []string
	for _, values := range maps {
		for key := range values {
			if seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func dispatchParamValue(key string, args, params map[string]interface{}) interface{} {
	if params != nil {
		if value, ok := params[key]; ok {
			return value
		}
	}
	if args != nil {
		return args[key]
	}
	return nil
}

func sanitizeDispatchLogStepID(stepID string) string {
	if stepID == "" {
		return "step"
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, stepID)
}

// executeParallel runs parallel sub-steps concurrently.
// Supports error modes: fail (wait all), fail_fast (cancel on first error), continue (ignore errors).
// Applies group-level timeout if step.Timeout is set.
// Coordinates agent selection to avoid using the same agent for multiple parallel steps.
func (e *Executor) executeParallel(ctx context.Context, step *Step, workflow *Workflow) StepResult {
	result := StepResult{
		StepID:    step.ID,
		Status:    StatusRunning,
		StartedAt: time.Now(),
	}

	// Determine error handling mode
	onError := resolveErrorAction(step.OnError, workflow.Settings.OnError)

	// Apply group-level timeout if specified
	if step.Timeout.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, step.Timeout.Duration)
		var finish context.CancelFunc
		ctx, finish = withCommandCancellationScope(ctx, cancel)
		defer finish()
	}

	e.emitProgress("parallel_start", step.ID,
		stepProgressMessage("Starting parallel group", step, fmt.Sprintf("%d steps, on_error=%s", len(step.Parallel.Steps), onError)),
		e.calculateProgress())
	results, scheduleErr := e.runParallelChildren(ctx, step, workflow, onError)
	if scheduleErr != nil {
		// Dependency/recovery validation and checkpoint failures must not
		// be hidden by the group's on_error: continue policy.
		result.Status = StatusFailed
		result.FinishedAt = time.Now()
		errorType := "parallel_dependency"
		if isStepAdmissionError(scheduleErr) {
			errorType = "step_limit"
		} else if errors.Is(scheduleErr, ErrCheckpointFailed) {
			errorType = "checkpoint"
		} else if errors.Is(scheduleErr, context.DeadlineExceeded) {
			errorType = "parallel_timeout"
		} else if errors.Is(scheduleErr, context.Canceled) {
			result.Status = StatusCancelled
			result.SkipKind = SkipKindCancelled
			result.SkipReason = scheduleErr.Error()
			errorType = "parallel_cancelled"
		}
		result.Error = &StepError{Type: errorType, Message: scheduleErr.Error(), Timestamp: result.FinishedAt}
		return result
	}

	// bd-vlqhu: build completionOrder deterministically from FinishedAt
	// timestamps now that all goroutines have settled. Live appending
	// during the run interleaved adopted-on-resume entries (main loop,
	// iteration order) with goroutine completions (actual finish order)
	// in a way that varied across resumes of the same persisted state, so
	// OutputVarMode=last consumers could resolve to different substeps.
	// FinishedAt ordering with substep-index tie-breaker gives the same
	// "last finished" semantics deterministically. Substeps with an empty
	// StepID (never dispatched, e.g. early fail_fast cancel) are skipped.
	completionOrder := buildParallelCompletionOrder(results)

	// Aggregate results
	completed := 0
	failed := 0
	cancelledCount := 0
	for _, r := range results {
		switch r.Status {
		case StatusCompleted:
			completed++
		case StatusFailed:
			failed++
		case StatusSkipped:
			if r.SkipKind == SkipKindFailedDependency {
				failed++
			}
		case StatusCancelled:
			cancelledCount++
		}
	}

	result.FinishedAt = time.Now()

	// Store parallel group outputs for variable access
	// Results are accessible as ${steps.parallel_group.substep_id.output}
	groupOutputs := make(map[string]interface{})
	for _, r := range results {
		groupOutputs[r.StepID] = map[string]interface{}{
			"output":      r.Output,
			"status":      string(r.Status),
			"parsed_data": r.ParsedData,
		}
	}
	result.ParsedData = groupOutputs
	e.storeParallelOutputVars(step, results, completionOrder)
	for _, child := range results {
		if cause := findStepAdmissionError(child.Error); cause != nil {
			// A refused descendant is unfinished work. Continue may handle
			// ordinary failures, but cannot checkpoint this container complete.
			result.Status = StatusFailed
			result.Error = aggregateParallelErrors(results, len(results))
			if result.Error == nil {
				return stepAdmissionExecutionFailure(result, &stepAdmissionPropagationError{message: cause.Message})
			}
			result.Error.Type = "step_limit"
			return result
		}
	}

	// Determine final status based on error mode and results.
	//
	// bd-v4u1i: handle external context.Canceled (e.g. Ctrl-C, parent workflow
	// cancel) and per-substep StatusCancelled separately from the failure
	// branch so a cancelled run does not get persisted as StatusCompleted.
	// A failed child remains a failure in fail/fail_fast mode. Continue can
	// tolerate failures, but cannot convert cancellation or an expired group
	// deadline into completion merely because another child failed first.
	switch {
	case failed > 0 && (onError != ErrorActionContinue || (ctx.Err() == nil && cancelledCount == 0)):
		aggregatedErr := aggregateParallelErrors(results, len(results))
		switch onError {
		case ErrorActionContinue:
			result.Status = StatusCompleted
			result.Output = fmt.Sprintf("Parallel group completed with %d/%d successful", completed, len(results))
			result.Error = aggregatedErr
		case ErrorActionFailFast:
			result.Status = StatusFailed
			result.Error = aggregatedErr
			if result.Error == nil {
				result.Error = &StepError{
					Type:      "parallel_fail_fast",
					Message:   fmt.Sprintf("%d failed, %d cancelled (fail_fast mode)", failed, cancelledCount),
					Timestamp: time.Now(),
				}
			}
			result.Error.Type = "parallel_fail_fast"
		default: // ErrorActionFail or ErrorActionRetry after step-level retries are exhausted
			result.Status = StatusFailed
			result.Error = aggregatedErr
			if result.Error == nil {
				result.Error = &StepError{
					Type:      "parallel",
					Message:   fmt.Sprintf("%d of %d parallel steps failed", failed, len(results)),
					Timestamp: time.Now(),
				}
			}
		}
	case ctx.Err() == context.DeadlineExceeded:
		result.Status = StatusFailed
		result.Error = &StepError{
			Type:      "parallel_timeout",
			Message:   fmt.Sprintf("parallel group timed out after %s", step.Timeout.Duration),
			Timestamp: time.Now(),
		}
	case ctx.Err() == context.Canceled || cancelledCount > 0:
		result.Status = StatusCancelled
		result.SkipKind = SkipKindCancelled
		result.SkipReason = fmt.Sprintf("parallel group cancelled (%d cancelled, %d completed of %d)",
			cancelledCount, completed, len(results))
		result.Error = &StepError{
			Type:      "parallel_cancelled",
			Message:   result.SkipReason,
			Timestamp: time.Now(),
		}
	default:
		result.Status = StatusCompleted
		result.Output = fmt.Sprintf("All %d parallel steps completed", len(results))
	}

	return result
}

// executeLoop executes a loop step and returns the result.
// Delegates to LoopExecutor for for-each, while, and times loop execution.
func (e *Executor) executeLoop(ctx context.Context, step *Step, workflow *Workflow) StepResult {
	result := StepResult{
		StepID:    step.ID,
		Status:    StatusRunning,
		StartedAt: time.Now(),
	}

	// Execute the loop
	loopResult := e.loopExec.ExecuteLoop(ctx, step, workflow)

	// Convert loop result to step result
	result.Status = loopResult.Status
	result.FinishedAt = loopResult.FinishedAt
	result.Error = loopResult.Error

	// Build output summary
	if loopResult.Status == StatusCompleted {
		result.Output = fmt.Sprintf("Loop completed: %d iterations", loopResult.Iterations)
		if loopResult.BreakReason != "" {
			result.Output += fmt.Sprintf(" (exited via %s)", loopResult.BreakReason)
		}
	}

	// Store collected data as parsed data
	if len(loopResult.Collected) > 0 {
		result.ParsedData = loopResult.Collected
	}
	if cause := findStepAdmissionError(result.Error); cause != nil {
		return stepAdmissionExecutionFailure(result, &stepAdmissionPropagationError{message: cause.Message})
	}

	return result
}

// parallelPaneSelection pins a direct parallel child's routing decision across
// retries. The shared usedPanes set spreads automatic selections across agents;
// explicit pane targets still win. A success hook or nested body has a different
// step ID and must not accidentally inherit its parent's pinned target.
type parallelPaneSelectionKey struct{}

type parallelPaneSelection struct {
	stepID    string
	usedPanes map[string]bool
	panesMu   *sync.Mutex
	once      sync.Once
	paneID    string
	agentType string
	err       error
}

// executeParallelStep uses the canonical step executor for every child kind.
// Only routing coordination is parallel-specific: commands, queries, mail,
// templates and nested containers must not enter a second prompt-only engine.
// Pane locks are acquired by the actual dispatch and released before success
// hooks, which may legitimately target the same pane as their parent.
func (e *Executor) executeParallelStep(ctx context.Context, step *Step, workflow *Workflow, usedPanes map[string]bool, panesMu *sync.Mutex) StepResult {
	selection := &parallelPaneSelection{stepID: step.ID, usedPanes: usedPanes, panesMu: panesMu}
	return e.executeStep(context.WithValue(ctx, parallelPaneSelectionKey{}, selection), step, workflow)
}

// buildParallelCompletionOrder returns the substep StepIDs in the order
// they finished, using FinishedAt as the sort key with the substep's
// position in results[] as a stable tie-breaker. Adopted-on-resume entries
// and goroutine-completed entries land at the same place across two runs
// of the same persisted state, so OutputVarMode=last consumers
// (output_var_collision.lastCompletedParallelResult) resolve to the same
// substep deterministically. Entries with an empty StepID (never
// dispatched, e.g. early fail_fast cancel) are skipped (bd-vlqhu).
func buildParallelCompletionOrder(results []StepResult) []string {
	type entry struct {
		index      int
		finishedAt time.Time
		stepID     string
	}
	entries := make([]entry, 0, len(results))
	for i, r := range results {
		if r.StepID == "" {
			continue
		}
		entries = append(entries, entry{index: i, finishedAt: r.FinishedAt, stepID: r.StepID})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].finishedAt.Equal(entries[j].finishedAt) {
			return entries[i].index < entries[j].index
		}
		return entries[i].finishedAt.Before(entries[j].finishedAt)
	})
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.stepID
	}
	return out
}

func resolveErrorAction(stepOnError, workflowOnError ErrorAction) ErrorAction {
	if stepOnError != "" {
		return stepOnError
	}
	if workflowOnError != "" {
		return workflowOnError
	}
	return ErrorActionFail
}

// resolvePaneExprCtx resolves a workflow pane expression in its iteration scope.
// Integer results retain the workflow's pane-index semantics. A physical %ID
// remains a string so it cannot be confused with a window-local index.
func (e *Executor) resolvePaneExprCtx(ctx context.Context, step *Step) error {
	if step == nil || step.Pane.Expr == "" || step.Pane.Index != 0 {
		return nil
	}
	resolved, err := e.substituteVariablesStrictCtx(ctx, step.Pane.Expr)
	if err != nil {
		return fmt.Errorf("resolve pane expression %q: %w", step.Pane.Expr, err)
	}
	resolved = strings.TrimSpace(resolved)
	if strings.HasPrefix(resolved, "%") {
		if _, err := tmux.ParsePaneSelector(resolved); err != nil {
			return err
		}
		step.Pane.Expr = resolved
		return nil
	}
	idx, err := strconv.Atoi(resolved)
	if err != nil {
		return fmt.Errorf("pane expression %q resolved to %q which is not an integer pane index: %w",
			step.Pane.Expr, resolved, err)
	}
	if idx <= 0 {
		return fmt.Errorf("pane expression %q resolved to %d; pane indices are 1-based", step.Pane.Expr, idx)
	}
	step.Pane.Index = idx
	step.Pane.Expr = ""
	return nil
}

// explicitWorkflowPane preserves the workflow language's historical meaning of
// a number (pane index) even when the session has several windows. Require a
// physical ID if more than one pane occupies that index.
func (e *Executor) explicitWorkflowPane(spec PaneSpec) (tmux.Pane, error) {
	panes, err := e.tmuxClient().GetPanes(e.config.Session)
	if err != nil {
		return tmux.Pane{}, fmt.Errorf("failed to get panes: %w", err)
	}
	if spec.Index == 0 {
		matches, err := tmux.ResolvePaneSelectors(panes, []string{spec.Expr}, true)
		if err != nil {
			return tmux.Pane{}, err
		}
		return matches[0], nil
	}
	var match *tmux.Pane
	for i := range panes {
		if panes[i].Index != spec.Index {
			continue
		}
		if match != nil {
			return tmux.Pane{}, fmt.Errorf("pane index %d is ambiguous across windows (%s, %s); specify a physical pane ID", spec.Index, match.ID, panes[i].ID)
		}
		match = &panes[i]
	}
	if match == nil {
		return tmux.Pane{}, fmt.Errorf("pane %d not found", spec.Index)
	}
	return *match, nil
}

// selectAndMarkPane selects a pane for a step and marks it as used atomically.
// This prevents race conditions where multiple parallel steps select the same agent.
func (e *Executor) selectAndMarkPane(ctx context.Context, step *Step, usedPanes map[string]bool, panesMu *sync.Mutex) (paneID string, agentType string, err error) {
	// In dry run mode, return dummy pane info
	if e.config.DryRun {
		return "dry-run-pane", "dry-run-agent", nil
	}

	// bd-6lkqr.4: resolve PaneSpec.Expr (template form like
	// ${defaults.triage_pane}) into PaneSpec.Index before looking up the
	// pane. Foreach materialization handles its own pane assignment; this
	// path covers normal step dispatch.
	// bd-s2edh: ctx variant so foreach max_rounds overlays reach
	// pane.expr substitution.
	if err := e.resolvePaneExprCtx(ctx, step); err != nil {
		return "", "", err
	}
	if !step.Pane.IsZero() {
		pane, err := e.explicitWorkflowPane(step.Pane)
		if err != nil {
			return "", "", err
		}
		panesMu.Lock()
		usedPanes[pane.ID] = true
		panesMu.Unlock()
		return pane.ID, string(pane.Type), nil
	}

	// Use ScoreAgents to get all scored agents (slow operation, do outside lock)
	agents, err := e.scorer.ScoreAgents(e.config.Session, step.Prompt)
	if err != nil {
		return "", "", fmt.Errorf("failed to score agents: %w", err)
	}

	// Filter by agent type if specified
	if step.Agent != "" {
		agents = filterAgentsByType(agents, step.Agent)
	}

	// Begin atomic selection and marking
	panesMu.Lock()
	defer panesMu.Unlock()

	// Filter out excluded agents and already-used panes
	available := make([]robot.ScoredAgent, 0, len(agents))
	for _, a := range agents {
		if !a.Excluded && !usedPanes[a.PaneID] {
			available = append(available, a)
		}
	}

	// If all agents are used, allow reuse (fall back to original list minus excluded)
	// This degrades parallelism but prevents starvation
	if len(available) == 0 {
		for _, a := range agents {
			if !a.Excluded {
				available = append(available, a)
			}
		}
	}

	if len(available) == 0 {
		return "", "", fmt.Errorf("no suitable agents found")
	}

	// Select routing strategy
	// The parser accepted step.Route against the router's own strategy set.
	strategy := robot.StrategyLeastLoaded
	if step.Route != "" {
		strategy = robot.StrategyName(step.Route)
	}

	// Route to best agent
	routeCtx := robot.RoutingContext{
		Prompt: step.Prompt,
	}
	routeResult := e.router.Route(available, strategy, routeCtx)
	if routeResult.Selected == nil {
		return "", "", fmt.Errorf("routing failed: %s", routeResult.Reason)
	}

	// Mark as used
	paneID = routeResult.Selected.PaneID
	usedPanes[paneID] = true

	return paneID, routeResult.Selected.AgentType, nil
}

// filterAgentsByType returns the scored agents whose detected type matches the
// step's requested agent type. Both sides are normalized through the shared
// alias resolver (agent.AgentType.Canonical via normalizeAgentType) before
// comparing: robot scoring reports long-form types ("claude", "codex",
// "gemini"), while pipeline steps may request either long-form names or the
// short tmux aliases ("cc", "cod", "gmi"). Comparing the raw strings meant a
// pane detected as "claude" never satisfied `agent: claude` (normalized to
// "cc"), so typed routing failed with "no suitable agents found" even though
// matching panes existed (ntm#212).
func filterAgentsByType(agents []robot.ScoredAgent, requestedType string) []robot.ScoredAgent {
	target := normalizeAgentType(requestedType)
	filtered := make([]robot.ScoredAgent, 0, len(agents))
	for _, a := range agents {
		if normalizeAgentType(a.AgentType) == target {
			filtered = append(filtered, a)
		}
	}
	return filtered
}

// selectPane finds the appropriate pane for a step
func (e *Executor) selectPane(ctx context.Context, step *Step) (paneID string, agentType string, err error) {
	if selection, ok := ctx.Value(parallelPaneSelectionKey{}).(*parallelPaneSelection); ok && selection.stepID == step.ID {
		selection.once.Do(func() {
			selection.paneID, selection.agentType, selection.err = e.selectAndMarkPane(ctx, step, selection.usedPanes, selection.panesMu)
		})
		return selection.paneID, selection.agentType, selection.err
	}
	// In dry run mode, return dummy pane info
	if e.config.DryRun {
		return "dry-run-pane", "dry-run-agent", nil
	}

	// bd-6lkqr.4: resolve PaneSpec.Expr (template form like
	// ${defaults.triage_pane}) into PaneSpec.Index before looking up the
	// pane. Mirrors selectAndMarkPane so both single and parallel dispatch
	// paths accept dynamic pane references.
	// bd-s2edh: ctx variant so foreach max_rounds round overlays reach
	// pane.expr substitution.
	if err := e.resolvePaneExprCtx(ctx, step); err != nil {
		return "", "", err
	}
	if !step.Pane.IsZero() {
		pane, err := e.explicitWorkflowPane(step.Pane)
		if err != nil {
			return "", "", err
		}
		return pane.ID, string(pane.Type), nil
	}

	// Use ScoreAgents to get all scored agents
	agents, err := e.scorer.ScoreAgents(e.config.Session, step.Prompt)
	if err != nil {
		return "", "", fmt.Errorf("failed to score agents: %w", err)
	}

	// Filter by agent type if specified
	if step.Agent != "" {
		agents = filterAgentsByType(agents, step.Agent)
	}

	// Filter out excluded agents
	available := make([]robot.ScoredAgent, 0, len(agents))
	for _, a := range agents {
		if !a.Excluded {
			available = append(available, a)
		}
	}

	if len(available) == 0 {
		return "", "", fmt.Errorf("no suitable agents found")
	}

	// Select routing strategy
	// The parser accepted step.Route against the router's own strategy set.
	strategy := robot.StrategyLeastLoaded
	if step.Route != "" {
		strategy = robot.StrategyName(step.Route)
	}

	// Route to best agent
	routeCtx := robot.RoutingContext{
		Prompt: step.Prompt,
	}
	result := e.router.Route(available, strategy, routeCtx)
	if result.Selected == nil {
		return "", "", fmt.Errorf("routing failed: %s", result.Reason)
	}

	return result.Selected.PaneID, result.Selected.AgentType, nil
}

// resolvePrompt gets the prompt content from prompt or prompt_file
func (e *Executor) resolvePrompt(step *Step) (string, error) {
	if step.Prompt != "" {
		return step.Prompt, nil
	}
	if step.PromptFile != "" {
		data, err := os.ReadFile(step.PromptFile)
		if err != nil {
			return "", fmt.Errorf("failed to read prompt file: %w", err)
		}
		return string(data), nil
	}
	return "", fmt.Errorf("step has no prompt or prompt_file")
}

// substituteVariables replaces ${var} references with values.
// Uses the Substitutor for full variable resolution including:
// - Nested field access (${vars.data.nested.field})
// - Default values (${vars.x | "default"})
// - Escaping (\${literal})
// - Loop variables (${loop.item}, ${loop.index})
// Thread-safe: acquires read locks on Variables and Steps for concurrent access during parallel execution.
func (e *Executor) substituteVariables(s string) string {
	result, _ := e.substituteVariablesStrict(s)
	return result
}

// substituteVariablesCtx is the ctx-aware form of substituteVariables.
// Errors are silently dropped (the non-strict contract) but ctx-carried
// round overrides from withRoundOverrides are respected so a body step's
// predicate / loop.items expression / on_failure recovery field nested
// inside a foreach max_rounds body can resolve ${round}/${loop.round}
// against the per-iteration overlay (bd-lwb25).
func (e *Executor) substituteVariablesCtx(ctx context.Context, s string) string {
	result, _ := e.substituteVariablesStrictCtx(ctx, s)
	return result
}

// substituteVariablesStrict runs the same substitution passes as
// substituteVariables but propagates any unresolved-reference error (missing
// env var, undefined ${vars.X}, recursion depth exceeded, etc.) to the caller.
//
// bd-bhcz7: the non-strict variant silently swallowed substitution errors,
// so command/template/prompt steps could continue with literal `${env.MISSING}`
// text instead of failing with the clear error promised by the substitution
// layer. Runtime dispatch paths must use the strict form so the failure
// surfaces on the StepResult instead of leaking unresolved placeholders into
// shell exec or agent prompts.
func (e *Executor) substituteVariablesStrict(s string) (string, error) {
	return e.substituteVariablesStrictCtx(context.Background(), s)
}

// substituteVariablesStrictCtx is the ctx-aware form of substituteVariablesStrict.
// When ctx carries round overrides (bd-2ubxp.20), they are passed to the
// Substitutor as localOverrides so per-iteration ${round}/${loop.round}
// values resolve from the call's ctx instead of shared state.Variables.
// A context without round overrides is equivalent to no overrides.
func (e *Executor) substituteVariablesStrictCtx(ctx context.Context, s string) (string, error) {
	// bd-6vp7y: canonical lock order is stateMu before varMu (matches
	// the bd-8wo27 / bd-eslpu convention).
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	e.varMu.RLock()
	defer e.varMu.RUnlock()
	sub := NewSubstitutor(e.state, e.config.Session, e.state.WorkflowID)
	sub.SetDefaults(e.defaults)
	sub.SetMaxDepth(e.limits.MaxSubstitutionDepth)
	if overrides := roundOverridesFromCtx(ctx); overrides != nil {
		sub.SetLocalOverrides(overrides)
	}
	s = e.substituteRuntimeVariables(s)
	return sub.Substitute(s)
}

func (e *Executor) substituteVariablesRetainingSealsCtx(ctx context.Context, s string) (string, error) {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	e.varMu.RLock()
	defer e.varMu.RUnlock()
	sub := NewSubstitutor(e.state, e.config.Session, e.state.WorkflowID)
	sub.SetDefaults(e.defaults)
	sub.SetMaxDepth(e.limits.MaxSubstitutionDepth)
	if overrides := roundOverridesFromCtx(ctx); overrides != nil {
		sub.SetLocalOverrides(overrides)
	}
	s = e.substituteRuntimeVariables(s)
	return sub.SubstituteRetainingSeals(s)
}

// substituteCommandArgsStrictCtx walks a step's Args map and runs the pipeline
// substitutor over every string value (and the elements of any string-valued
// slice) so `${vars.x}`, `${env.X}`, `${steps.s.output}`, and
// `${defaults.foo}` resolve before the args are exported as environment
// variables. Non-string values pass through unchanged — argValueString
// handles their conversion downstream. A missing ${env.X} reference inside
// args fails the step explicitly instead of silently shipping unresolved
// placeholders to the child shell (bd-bhcz7); returns the first substitution
// error encountered while still producing a partial map for diagnostics.
// Round overrides from ctx propagate to every per-value substitution so
// foreach max_rounds bindings (bd-2ubxp.20) resolve correctly inside Args
// under parallel: true.
func (e *Executor) substituteCommandArgsStrictCtx(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	if len(args) == 0 {
		return args, nil
	}
	out := make(map[string]interface{}, len(args))
	var firstErr error
	captureErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for k, v := range args {
		switch typed := v.(type) {
		case string:
			expanded, err := e.substituteVariablesStrictCtx(ctx, typed)
			captureErr(err)
			out[k] = expanded
		case []interface{}:
			expanded := make([]interface{}, len(typed))
			for i, item := range typed {
				if s, ok := item.(string); ok {
					exp, err := e.substituteVariablesStrictCtx(ctx, s)
					captureErr(err)
					expanded[i] = exp
				} else {
					expanded[i] = item
				}
			}
			out[k] = expanded
		default:
			out[k] = v
		}
	}
	return out, firstErr
}

// evaluateConditionCtx evaluates a when condition.
// Returns true if step should be SKIPPED.
// Uses ConditionEvaluator for comprehensive condition support:
// - Boolean truthy check
// - Equality operators (==, !=)
// - Comparison operators (>, <, >=, <=)
// - Contains operator (contains)
// - Logical operators (AND, OR, NOT)
// - Type coercion for numeric comparisons
// Thread-safe: acquires read locks on Variables and Steps for concurrent access during parallel execution.
// Round
// overrides from ctx are passed to the Substitutor so a body step's
// `when: ${round} == 2` predicate (bd-2ubxp.20) resolves against the
// caller's per-iteration round value, not whatever value happens to be in
// state.Variables when the parallel goroutine runs.
func (e *Executor) evaluateConditionCtx(ctx context.Context, condition string) (bool, error) {
	// bd-6vp7y: canonical lock order is stateMu before varMu (matches
	// the bd-8wo27 / bd-eslpu convention).
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	e.varMu.RLock()
	defer e.varMu.RUnlock()
	sub := NewSubstitutor(e.state, e.config.Session, e.state.WorkflowID)
	sub.SetDefaults(e.defaults)
	sub.SetMaxDepth(e.limits.MaxSubstitutionDepth)
	if overrides := roundOverridesFromCtx(ctx); overrides != nil {
		sub.SetLocalOverrides(overrides)
	}
	return EvaluateCondition(condition, sub)
}

// parseOutput parses step output according to the parse configuration.
// Uses the OutputParser for full parsing support including:
// - JSON parsing with embedded JSON extraction
// - YAML parsing
// - Regex with named groups
// - Line splitting
func (e *Executor) parseOutput(output string, parse OutputParse) (interface{}, error) {
	parser := NewOutputParser()
	return parser.Parse(output, parse)
}

// idleStablePolls is how many consecutive idle detections waitForIdle
// requires before declaring a step complete. Status detection is a
// screen-scrape heuristic, and a single idle reading can be a transient
// misclassification of a TUI redraw state (paste placeholders, spinner gaps,
// prompt boxes that stay rendered during work). Treating one idle poll as
// completion made `wait: completion` steps return within seconds of dispatch
// and capture pre-response screen debris as the step output (ntm#213).
const idleStablePolls = 3

// paneWidthFor returns the real tmux width of paneID, feeding the
// width-adaptive working detectors the submission verifiers use. A width that
// cannot be observed is reported as 0, which those detectors document as
// "unknown" and answer with their calibrated default budget.
func (e *Executor) paneWidthFor(paneID string) int {
	panes, err := e.tmuxClient().GetPanes(e.config.Session)
	if err != nil {
		return 0
	}
	for _, pane := range panes {
		if pane.ID == paneID {
			return pane.Width
		}
	}
	return 0
}

// confirmSubmission establishes that a prompt just pasted into paneID actually
// left the agent's composer, before any completion wait is allowed to run
// (ntm#320).
//
// Pipeline dispatch used to paste with a trailing Enter and go straight to
// waitForIdle. When the agent TUI consumed that Enter as part of the bracketed
// paste, the payload stayed in the composer and the pane read IDLE — so
// waitForIdle's consecutive-idle streak completed immediately and the step was
// reported successful with the instruction never submitted. The unattended run
// then advanced while the worker sat waiting for an operator.
//
// This reuses the same agent-appropriate verification the restart prompt path
// uses. It presses at most one bare Enter, and only when the payload is
// visibly still in the composer, so an approval dialog (which appears only
// AFTER a prompt was submitted, leaving the composer empty) is never answered
// by it. The prompt is never resent.
func (e *Executor) confirmSubmission(ctx context.Context, paneID, prompt, agentType string) error {
	return e.tmuxClient().VerifySubmission(ctx, paneID, prompt, agentType, e.paneWidthFor(paneID))
}

// submissionFailureMessage renders the operator-facing reason a dispatch was
// not delivered.
func submissionFailureMessage(err error) string {
	return fmt.Sprintf("prompt was not submitted: %v", err)
}

// waitForIdle waits for an agent to return to a *stable* idle state: the
// detector must report idle for idleStablePolls consecutive polls. Any
// non-idle reading (or detector error) resets the streak.
//
// This is only ever reached for a dispatch whose submission was confirmed:
// idleness is meaningful evidence of completion for a prompt that is actually
// running, and meaningless for one still sitting in the composer (ntm#320).
func (e *Executor) waitForIdle(ctx context.Context, paneID string, timeout time.Duration, evidence ...func() (bool, error)) error {
	pollInterval := e.config.IdlePollInterval
	if pollInterval <= 0 {
		pollInterval = e.config.ProgressInterval
		if StageIdlePollInterval > 0 && (pollInterval <= 0 || StageIdlePollInterval < pollInterval) {
			pollInterval = StageIdlePollInterval
		}
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	debounceDuration := e.config.IdleDebounce
	if debounceDuration <= 0 {
		debounceDuration = DefaultIdleDebounce
	}
	debounce := time.NewTimer(debounceDuration)
	defer debounce.Stop()

	// Initial debounce to let agent start working
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-deadline.C:
		return fmt.Errorf("timeout after %s", timeout)
	case <-debounce.C:
	}

	idleStreak := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timeout after %s", timeout)
		case <-ticker.C:
			fresh := true
			for _, observe := range evidence {
				ready, err := observe()
				if err != nil {
					return err
				}
				fresh = fresh && ready
			}
			state, err := e.detector.Detect(paneID)
			if err != nil {
				idleStreak = 0
				continue
			}
			if state.State == status.StateIdle && fresh {
				idleStreak++
				if idleStreak >= idleStablePolls {
					return nil
				}
			} else {
				idleStreak = 0
			}
		}
	}
}

// calculateRetryDelay calculates delay for a retry attempt
func (e *Executor) calculateRetryDelay(base time.Duration, attempt int, backoff string) time.Duration {
	switch backoff {
	case "exponential":
		// Exponential backoff: base * 2^(attempt-1)
		multiplier := math.Pow(2, float64(attempt-1))
		return time.Duration(float64(base) * multiplier)
	case "linear":
		// Linear backoff: base * attempt
		return base * time.Duration(attempt)
	default:
		// No backoff
		return base
	}
}

// calculateProgress returns overall workflow progress (0.0 to 1.0)
func (e *Executor) calculateProgress() float64 {
	if e.graph == nil {
		return 0.0
	}
	total := e.graph.Size()
	if total == 0 {
		return 1.0
	}
	e.stateMu.RLock()
	completed := 0
	for _, result := range e.state.Steps {
		if result.Status == StatusCompleted || result.Status == StatusFailed || result.Status == StatusSkipped || result.Status == StatusCancelled {
			completed++
		}
	}
	e.stateMu.RUnlock()
	return float64(completed) / float64(total)
}

// emitProgress sends a progress event if channel is available
func (e *Executor) emitProgress(eventType, stepID, message string, progress float64) {
	if e.progress == nil {
		return
	}

	event := ProgressEvent{
		Type:      eventType,
		StepID:    stepID,
		Message:   message,
		Progress:  progress,
		Timestamp: time.Now(),
	}

	select {
	case e.progress <- event:
	default:
		// Don't block if channel is full
	}
}

// pendingNotification carries a notification from the locked section that can
// safely read execution state to the delivery that must not hold that lock.
type pendingNotification struct {
	notifier *Notifier
	payload  NotificationPayload
}

// prepareNotification snapshots a notification while the caller holds stateMu,
// returning nil when nothing should be sent. The caller must hand the result to
// deliverNotification *after* releasing stateMu.
//
// The payload is built here because BuildPayloadFromState walks state.Steps and
// state.Errors, which is only race-free under the lock.
func (e *Executor) prepareNotification(workflow *Workflow, event NotificationEvent) *pendingNotification {
	if workflow == nil || e.state == nil {
		return nil
	}
	if !ShouldNotify(workflow.Settings, event) {
		return nil
	}

	// Fall back to the notifier the workflow's own settings describe. Until this
	// existed nothing ever called SetNotifier outside tests, so the notifier was
	// always nil here and the documented notify_channels/webhook_url settings
	// (docs/WORKFLOW_SCHEMA.md) parsed fine and then did nothing at all.
	notifier := e.notifier
	if notifier == nil {
		notifier = e.notifierForSettings(workflow.Settings)
	}
	if notifier == nil {
		return nil
	}

	return &pendingNotification{
		notifier: notifier,
		payload:  BuildPayloadFromState(e.state, workflow, event),
	}
}

// deliverNotification sends a prepared notification, best-effort.
//
// It must NOT be called with stateMu held. Desktop, webhook and mail delivery
// each leave the process under a 10s budget, and holding the state lock across
// that would stall every reader of workflow state — progress emission, status
// queries, cancellation — for as long as a slow webhook takes to answer.
//
// The timeout is deliberately built from context.Background() rather than the
// workflow context so that a failed or cancelled run still reports its outcome.
func (e *Executor) deliverNotification(pending *pendingNotification) {
	if pending == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pending.notifier.Notify(notifyCtx, pending.payload); err != nil {
		slog.Warn("pipeline notification delivery failed",
			"run_id", pending.payload.RunID,
			"workflow", pending.payload.WorkflowName,
			"event", string(pending.payload.Event),
			"error", err,
		)
		e.emitProgress("notification_error", "",
			fmt.Sprintf("Notification delivery failed for %s: %v", pending.payload.Event, err),
			e.calculateProgress())
	}
}

// notifierForSettings builds the notifier a workflow's settings describe, or nil
// when the workflow asked for no channels.
//
// Mail needs a project key, which the settings schema has no field for; Agent
// Mail defines that key as the working directory path, and this package already
// resolves the project that way elsewhere (see robot.go). If the working
// directory cannot be resolved the mail client is left nil, which notifyMail
// treats as "not configured" rather than sending into an unknown project.
func (e *Executor) notifierForSettings(settings WorkflowSettings) *Notifier {
	if len(settings.NotifyChannels) == 0 {
		return nil
	}

	notifier := NewNotifier(NotifierConfig{
		Channels:      settings.NotifyChannels,
		WebhookURL:    settings.WebhookURL,
		WebhookSecret: settings.WebhookSecret,
		MailRecipient: settings.MailRecipient,
		AgentName:     notifierSenderName,
	})
	if len(notifier.channels) == 0 {
		return nil
	}

	// Resolved from the notifier's channels rather than the raw settings so the
	// client is built only when mail is genuinely in play — NewNotifier is what
	// normalizes the "mail"/"agentmail" spellings and drops unknown names.
	if settings.MailRecipient != "" && notifier.usesChannel(ChannelMail) {
		if projectKey, err := os.Getwd(); err == nil {
			notifier.projectKey = projectKey
			notifier.mailClient = e.mailClient(projectKey)
		}
	}
	return notifier
}

func workflowProgressMessage(action string, workflow *Workflow) string {
	if workflow == nil {
		return action
	}
	message := fmt.Sprintf("%s: %s", action, workflow.Name)
	if desc := shortDescription(workflow.Description); desc != "" {
		message += ": " + desc
	}
	return message
}

func stepProgressMessage(action string, step *Step, detail string) string {
	if step == nil {
		if detail == "" {
			return action
		}
		return fmt.Sprintf("%s (%s)", action, detail)
	}
	message := fmt.Sprintf("%s %s", action, step.ID)
	if desc := shortDescription(step.Description); desc != "" {
		message += ": " + desc
	}
	if detail != "" {
		message += " (" + detail + ")"
	}
	return message
}

func dryRunOutput(step *Step, action string) string {
	return fmt.Sprintf("%s\n[DRY RUN] %s", dryRunDispatchLine(step), action)
}

func dryRunDispatchLine(step *Step) string {
	if step == nil {
		return "▶"
	}
	if desc := shortDescription(step.Description); desc != "" {
		return fmt.Sprintf("▶ [%s] %s", step.ID, desc)
	}
	return fmt.Sprintf("▶ [%s]", step.ID)
}

func shortDescription(desc string) string {
	return truncatePrompt(SanitizeDescriptionForTerminal(strings.TrimSpace(desc)), 80)
}

// SanitizeDescriptionForTerminal scrubs YAML-controlled description strings
// before they are printed to a terminal. It strips ANSI/OSC escape sequences
// (ESC … terminator) plus C0 control bytes other than tab/newline/carriage-
// return, replacing each one with `?`. This stops a workflow author from
// embedding ESC[2J, OSC 52 clipboard sequences, BEL, etc. in
// workflow.Description / step.Description and hijacking the operator's
// terminal during ntm pipeline run / dry-run output (bd-lqz30).
func SanitizeDescriptionForTerminal(desc string) string {
	if desc == "" {
		return desc
	}
	var b strings.Builder
	b.Grow(len(desc))
	runes := []rune(desc)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == 0x1B:
			// Replace the whole escape run with a single '?' so the
			// operator can see something was stripped.
			b.WriteByte('?')
			if i+1 >= len(runes) {
				break
			}
			i++
			intro := runes[i]
			switch intro {
			case '[':
				// CSI introducer: skip parameter bytes (0x30-0x3F) and
				// intermediate bytes (0x20-0x2F) until a final byte
				// (0x40-0x7E).
				for i+1 < len(runes) {
					i++
					rr := runes[i]
					if rr >= 0x40 && rr <= 0x7E {
						break
					}
				}
			case ']':
				// OSC introducer: terminate on BEL (\x07) or ST (ESC \\).
				for i+1 < len(runes) {
					i++
					rr := runes[i]
					if rr == 0x07 {
						break
					}
					if rr == 0x1B && i+1 < len(runes) && runes[i+1] == '\\' {
						i++
						break
					}
				}
			case '(', ')', '*', '+', '-', '.', '/':
				// Charset designator: consume one final byte.
				if i+1 < len(runes) {
					i++
				}
			default:
				// Plain two-byte escape (e.g. ESC c, ESC =, ESC >). intro
				// itself is the final byte and was already consumed above.
			}
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7F:
			b.WriteByte('?')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// truncatePrompt truncates a prompt for display, respecting UTF-8 boundaries.
// Ensures the returned string is at most n bytes.
func truncatePrompt(s string, n int) string {
	// Replace newlines with spaces for single-line display
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")

	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	if n <= 3 {
		return "..."[:n]
	}
	// Find the last rune boundary that allows for "..." suffix within n bytes.
	// targetLen is the max bytes for content (excluding "...")
	targetLen := n - 3
	prevI := 0
	for i := range s {
		if i > targetLen {
			// Previous position is the last safe boundary
			return s[:prevI] + "..."
		}
		prevI = i
	}
	// All rune starts fit within targetLen; use the last one
	return s[:prevI] + "..."
}

// preserveSettledUntilBodySteps retains terminal body step checkpoints (such as
// continued failures) for any until-loop iteration whose predicate receipt has
// already settled, so executeUntil can validate and restore the completed
// iteration without losing its body evidence during applyResumeState.
func preserveSettledUntilBodySteps(graph *DependencyGraph, state *ExecutionState, settledChildren map[string]bool) {
	if graph == nil || state == nil || len(state.CommandExecutions) == 0 || len(state.Steps) == 0 {
		return
	}
	for execID, record := range state.CommandExecutions {
		if record.Status != commandExecutionSettled || !strings.HasSuffix(execID, "_until") {
			continue
		}
		iterPrefix := strings.TrimSuffix(execID, "until")
		iterIdx := strings.LastIndex(iterPrefix, "_iter")
		if iterIdx <= 0 {
			continue
		}
		parentID := iterPrefix[:iterIdx]
		parentStep, ok := graph.GetStep(parentID)
		if !ok || parentStep == nil {
			parentStep, _, ok = graph.ResolveScopedRuntimeStep(parentID)
		}
		if !ok || parentStep == nil || parentStep.Loop == nil || strings.TrimSpace(parentStep.Loop.Until) == "" {
			continue
		}
		for stepID, result := range state.Steps {
			if stepID == execID || !strings.HasPrefix(stepID, iterPrefix) {
				continue
			}
			if resumeResultInFlight(state, stepID, result) || result.RerunOnResume || result.Status != StatusFailed {
				continue
			}
			if _, _, scoped := graph.ResolveScopedRuntimeStep(stepID); scoped {
				settledChildren[stepID] = true
			}
		}
	}
}

func (e *Executor) applyResumeState() error {
	if e.graph == nil {
		return nil
	}

	var rerunStepIDs []string
	// bd-gtb5p: orphan step IDs (those that fail graph.MarkExecuted because
	// the workflow definition no longer contains them) must also have their
	// flat steps.<id>.output / steps.<id>.data variables purged. Otherwise
	// downstream prompts/conditions can resolve through ghost outputs from
	// steps that aren't even in the dependency graph any more.
	var orphanStepIDs []string
	// bd-98sd7: capture (stepID, err) pairs for orphan drops so the resume
	// path emits a warning instead of silently deleting persisted step
	// results when MarkExecuted reports e.g. "unknown step" for a synthetic
	// foreach iteration ID.
	type orphanDrop struct {
		stepID string
		err    error
	}
	var orphanDrops []orphanDrop
	// bd-bllgq: rebuild canonical substitution variables for retained
	// completed/skipped steps. A persisted state file may carry Steps but
	// have an empty / partial Variables map (legacy file, trimmed dump,
	// partial write). Without rebuild, downstream steps that reference
	// ${steps.<id>.output} or the producer's output_var see undefined
	// variables and fail or stale-resolve.
	var retained []resumeOutputEvent

	e.stateMu.Lock()
	if e.state == nil {
		e.stateMu.Unlock()
		return nil
	}
	pendingHooks, consumedHooks, hookOutputs, err := prepareSuccessHookResume(e.graph, e.state)
	if err != nil {
		e.stateMu.Unlock()
		return err
	}
	consumedLoopFailures, err := prepareConsumedLoopFailures(e.graph, e.state, nil)
	if err != nil {
		e.stateMu.Unlock()
		return err
	}
	merges, settledChildren, err := prepareCompletedParallelOutputs(e.graph, e.state)
	if err != nil {
		e.stateMu.Unlock()
		return err
	}
	preserveSettledUntilBodySteps(e.graph, e.state, settledChildren)
	runID := e.state.RunID
	workflowID := e.state.WorkflowID
	for stepID, record := range e.state.CommandExecutions {
		if record.Status == commandExecutionSettled && record.Background && record.Result.RerunOnResume {
			result := e.state.Steps[stepID]
			result.StepID, result.RerunOnResume = stepID, true
			e.state.Steps[stepID] = result
		}
	}
	for stepID, result := range e.state.Steps {
		// Advisory failures already consumed by a success tail remain part
		// of its evidence. They are not independent retry work or successful
		// graph nodes; the hook journal restores any completed output bindings.
		if consumedHooks[stepID] || (consumedLoopFailures[stepID] && shouldRerunStep(result)) {
			continue
		}
		// Completed descendants of an accepted failed container still
		// contribute their output events below. Omitting them lets an older
		// producer overwrite their aliases when resume rebuilds variables.
		// In-flight evidence must win before graph completion and output
		// retention. Clearing the marker afterward is too late: it leaves
		// a completed graph node and resurrects an untrusted output alias.
		if pendingHooks[stepID] || resumeResultInFlight(e.state, stepID, result) || (shouldRerunStep(result) && !settledChildren[stepID]) {
			rerunStepIDs = append(rerunStepIDs, stepID)
			continue
		}
		var stepForOutput *Step
		if err := e.graph.MarkExecuted(stepID); err != nil {
			scopedStep, canonicalID, scoped := e.graph.ResolveScopedRuntimeStep(stepID)
			if !scoped {
				delete(e.state.Steps, stepID)
				orphanStepIDs = append(orphanStepIDs, stepID)
				orphanDrops = append(orphanDrops, orphanDrop{stepID: stepID, err: err})
				continue
			}
			stepForOutput = scopedStep
			if _, exists := e.graph.GetStep(canonicalID); exists {
				if markErr := e.graph.MarkExecuted(canonicalID); markErr != nil {
					delete(e.state.Steps, stepID)
					orphanStepIDs = append(orphanStepIDs, stepID)
					orphanDrops = append(orphanDrops, orphanDrop{stepID: stepID, err: markErr})
					continue
				}
			}
		} else {
			stepForOutput, _ = e.graph.GetStep(stepID)
		}
		if shouldRerunStep(result) {
			// A completed outer group's handled failures remain inspectable;
			// they do not become successful scalar output producers.
			continue
		}
		entry := resumeOutputEvent{
			stepID:     stepID,
			output:     result.Output,
			parsedData: result.ParsedData,
			finishedAt: result.FinishedAt,
		}
		if stepForOutput != nil && !settledChildren[stepID] {
			// The hook body checkpoint owns a foreach collection's shape.
			// Its summary string cannot replace that captured aggregate.
			_, hookBody := e.state.SuccessHooks[stepID]
			if !hookBody || !stepOwnsForeachOutputVar(stepForOutput) {
				entry.outputVar = stepForOutput.OutputVar
			}
		}
		retained = append(retained, entry)
	}
	for stepID := range e.state.InFlightSteps {
		rerunStepIDs = append(rerunStepIDs, stepID)
		delete(e.state.Steps, stepID)
	}
	e.state.InFlightSteps = nil

	for _, stepID := range rerunStepIDs {
		delete(e.state.Steps, stepID)
	}
	e.stateMu.Unlock()

	for _, stepID := range rerunStepIDs {
		e.clearStepVariables(stepID)
	}
	for _, stepID := range orphanStepIDs {
		e.clearStepVariables(stepID)
	}
	retained = append(retained, merges...)
	retained = append(retained, hookOutputs...)
	if len(retained) > 0 {
		e.varMu.Lock()
		restoreResumeOutputEvents(e.state, retained)
		e.varMu.Unlock()
	}
	for _, drop := range orphanDrops {
		slog.Warn("resume dropped persisted step result with no graph entry",
			"run_id", runID,
			"workflow", workflowID,
			"step_id", drop.stepID,
			"error", drop.err.Error(),
		)
	}
	return nil
}

func shouldRerunStep(result StepResult) bool {
	// bd-yrnue: WaitNone fire-and-forget commands killed by cancellation
	// cleanup after the synchronous Completed return must rerun on resume
	// so the background sidecar/server process is relaunched.
	if result.RerunOnResume {
		return true
	}
	switch result.Status {
	case StatusFailed, StatusCancelled, StatusRunning, StatusPending:
		return true
	case StatusSkipped:
		if result.SkipKind == SkipKindFailedDependency || strings.HasPrefix(result.SkipReason, "dependency failed") {
			return true
		}
		if result.SkipKind == SkipKindCancelled || strings.HasPrefix(result.SkipReason, "cancelled") {
			return true
		}
	}
	return result.Status == ""
}

func (e *Executor) clearStepVariables(stepID string) {
	e.varMu.Lock()
	defer e.varMu.Unlock()

	if e.state == nil || e.state.Variables == nil {
		return
	}

	delete(e.state.Variables, "steps."+stepID+".output")
	delete(e.state.Variables, "steps."+stepID+".data")

	step, ok := e.graph.GetStep(stepID)
	if !ok {
		step, _, ok = e.graph.ResolveScopedRuntimeStep(stepID)
	}
	if ok && step.OutputVar != "" {
		delete(e.state.Variables, step.OutputVar)
		delete(e.state.Variables, step.OutputVar+"_parsed")
	}
}

func (e *Executor) snapshotState() *ExecutionState {
	// Hold both varMu and stateMu across the struct copy: `snapshot := *e.state`
	// reads every field in one shot, including the Variables / ScopeStack
	// fields protected by varMu. The bd-xuxev race fix required varMu to be
	// HELD across the struct copy — not that it be acquired first.
	// bd-6vp7y aligns the acquisition order to stateMu-first, matching the
	// canonical convention bd-8wo27 / bd-eslpu enforce across the rest of
	// the executor. stateMu releases mid-function (after the state-protected
	// copies); varMu is held until function return via defer so the
	// var-protected copies below the stateMu.RUnlock() still see a
	// consistent Variables / ScopeStack snapshot.
	e.stateMu.RLock()
	e.varMu.RLock()
	defer e.varMu.RUnlock()
	if e.state == nil {
		e.stateMu.RUnlock()
		return nil
	}

	snapshot := *e.state
	snapshot.StepAdmissions = cloneStepAdmissions(e.state.StepAdmissions)
	snapshot.Errors = append([]ExecutionError(nil), e.state.Errors...)

	if e.state.Steps != nil {
		snapshot.Steps = make(map[string]StepResult, len(e.state.Steps))
		for key, value := range e.state.Steps {
			value.ParsedData = cloneInterfaceValue(value.ParsedData)
			snapshot.Steps[key] = value
		}
	}
	if e.state.ForeachState != nil {
		snapshot.ForeachState = make(map[string]ForeachIterationState, len(e.state.ForeachState))
		for key, value := range e.state.ForeachState {
			// Every reference field must be copied. The snapshot is marshaled by
			// SaveState after both mutexes are released, so any field still
			// aliasing live state can be written concurrently — and a shared map
			// makes that an unrecoverable "concurrent map iteration and map
			// write" fatal error rather than a recoverable race.
			if value.Break != nil {
				marker := *value.Break
				value.Break = &marker
			}
			value.CompletedIterationIDs = append([]string(nil), value.CompletedIterationIDs...)
			value.CollectedOutputs = append([]interface{}(nil), value.CollectedOutputs...)
			value.CollectOffsets = maps.Clone(value.CollectOffsets)
			value.CompletedRounds = maps.Clone(value.CompletedRounds)
			value.ConsumedFailures = maps.Clone(value.ConsumedFailures)
			snapshot.ForeachState[key] = value
		}
	}
	if e.state.ParallelState != nil {
		snapshot.ParallelState = make(map[string]ParallelGroupState, len(e.state.ParallelState))
		for key, value := range e.state.ParallelState {
			value.CompletedStepIDs = append([]string(nil), value.CompletedStepIDs...)
			value.FailedStepIDs = append([]string(nil), value.FailedStepIDs...)
			value.InFlightStepIDs = append([]string(nil), value.InFlightStepIDs...)
			value.ChildCheckpoints = maps.Clone(value.ChildCheckpoints)
			snapshot.ParallelState[key] = value
		}
	}
	if e.state.SuccessHooks != nil {
		snapshot.SuccessHooks = make(map[string]SuccessHookState, len(e.state.SuccessHooks))
		for key, value := range e.state.SuccessHooks {
			snapshot.SuccessHooks[key] = cloneSuccessHookState(value)
		}
	}
	if e.state.InFlightSteps != nil {
		snapshot.InFlightSteps = make(map[string]InFlightStepState, len(e.state.InFlightSteps))
		for key, value := range e.state.InFlightSteps {
			snapshot.InFlightSteps[key] = value
		}
	}
	if e.state.AgentDeliveries != nil {
		snapshot.AgentDeliveries = maps.Clone(e.state.AgentDeliveries)
	}
	if e.state.CommandExecutions != nil {
		snapshot.CommandExecutions = make(map[string]CommandExecutionState, len(e.state.CommandExecutions))
		for key, record := range e.state.CommandExecutions {
			snapshot.CommandExecutions[key] = cloneCommandExecution(record)
		}
	}
	if e.state.CommandEvaluations != nil {
		snapshot.CommandEvaluations = make(map[string]CommandEvaluationState, len(e.state.CommandEvaluations))
		for key, record := range e.state.CommandEvaluations {
			snapshot.CommandEvaluations[key] = cloneCommandEvaluation(record)
		}
	}
	if e.state.MailSends != nil {
		snapshot.MailSends = make(map[string]MailSendState, len(e.state.MailSends))
		for key, record := range e.state.MailSends {
			snapshot.MailSends[key] = cloneMailSend(record)
		}
	}
	if e.state.ReservationSteps != nil {
		snapshot.ReservationSteps = make(map[string]ReservationStepState, len(e.state.ReservationSteps))
		for key, record := range e.state.ReservationSteps {
			snapshot.ReservationSteps[key] = cloneReservationStep(record)
		}
	}
	e.stateMu.RUnlock()

	if e.state.TerminalVariables != nil {
		snapshot.TerminalVariables = maps.Clone(e.state.TerminalVariables)
	}
	if e.state.Variables != nil {
		snapshot.Variables = make(map[string]interface{}, len(e.state.Variables))
		for key, value := range e.state.Variables {
			snapshot.Variables[key] = cloneInterfaceValue(value)
		}
	}
	if e.state.ScopeStack != nil {
		snapshot.ScopeStack = make([]ScopeFrame, len(e.state.ScopeStack))
		for i, frame := range e.state.ScopeStack {
			snapshot.ScopeStack[i] = frame
			if frame.Variables != nil {
				snapshot.ScopeStack[i].Variables = make(map[string]interface{}, len(frame.Variables))
				for key, value := range frame.Variables {
					snapshot.ScopeStack[i].Variables[key] = cloneInterfaceValue(value)
				}
			}
		}
	}

	return &snapshot
}

// markFireAndForgetCancelled flags a WaitNone (fire-and-forget) command's
// persisted step result for rerun on resume. The synchronous WaitNone return
// records StatusCompleted, but if cancellation cleanup later kills the
// background process the persisted Completed status no longer reflects a live
// sidecar; without this marker, applyResumeState would skip relaunching it on
// resume. The goroutine that calls this races with executeWorkflow's write of
// the Completed result, so we briefly retry the lookup before giving up
// (bd-yrnue).
func (e *Executor) markFireAndForgetCancelled(stepID, workflowName string) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.stateMu.Lock()
		if e.state == nil {
			e.stateMu.Unlock()
			return
		}
		existing, ok := e.state.Steps[stepID]
		if ok {
			if !existing.RerunOnResume {
				existing.RerunOnResume = true
				e.state.Steps[stepID] = existing
			}
			e.stateMu.Unlock()
			e.persistState()
			return
		}
		e.stateMu.Unlock()
		if time.Now().After(deadline) {
			slog.Warn("WaitNone cleanup found no recorded step result; rerun-on-resume not flagged",
				"run_id", e.runIDForLog(),
				"workflow", workflowName,
				"step_id", stepID,
			)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// GetState returns a snapshot of the current execution state (for monitoring).
// Returns a copy to avoid racing with concurrent writers.
func (e *Executor) GetState() *ExecutionState {
	return e.snapshotState()
}

// captureErrorContext captures recent pane output for error debugging
func (e *Executor) captureErrorContext(paneID string, lines int) string {
	if paneID == "" || e.config.DryRun {
		return ""
	}
	output, err := e.tmuxClient().CapturePaneOutput(paneID, lines)
	if err != nil {
		return ""
	}
	// Truncate to reasonable size
	if len(output) > 2000 {
		output = output[len(output)-2000:]
	}
	return output
}

// detectAgentState detects the current agent state for error context
func (e *Executor) detectAgentState(paneID string) string {
	if paneID == "" || e.config.DryRun {
		return ""
	}
	state, err := e.detector.Detect(paneID)
	if err != nil {
		return "unknown"
	}
	return string(state.State)
}

// Validate validates a workflow without executing it
func (e *Executor) Validate(workflow *Workflow) ValidationResult {
	return Validate(workflow)
}

// generateRunID creates a unique run ID using timestamp and random bytes
func generateRunID() string {
	return GenerateRunID()
}

// GenerateRunID creates a unique run ID using a UTC timestamp and 2 random
// bytes encoded as 4 lowercase hex chars: run-<UTC-YYYYMMDD-HHMMSS>-<4-hex>.
// This matches the state-file naming contract documented for bd-5122b
// (bd-rkwcw fixed the missing UTC + width).
func GenerateRunID() string {
	timestamp := time.Now().UTC().Format("20060102-150405")
	randBytes := make([]byte, 2)
	if _, err := rand.Read(randBytes); err != nil {
		// Fallback to a clock-derived 4-hex if crypto/rand fails so we
		// stay inside the documented format.
		return fmt.Sprintf("run-%s-%04x", timestamp, time.Now().UTC().UnixNano()&0xffff)
	}
	return fmt.Sprintf("run-%s-%s", timestamp, hex.EncodeToString(randBytes))
}

// StartFromSkipReason is the SkipReason set on synthetic step results
// generated when --start-from skips dependency-wise prior steps.
const StartFromSkipReason = "--start-from skipped"

// findStepContainer walks workflow.Steps recursively and reports whether
// stepID lives inside a parallel/loop/foreach body. The container kind helps
// the operator understand why --start-from was rejected.
func findStepContainer(workflow *Workflow, stepID string) (parentID, kind string, inside bool) {
	if workflow == nil {
		return "", "", false
	}
	var walk func(steps []Step, parent *Step, parentKind string) bool
	walk = func(steps []Step, parent *Step, parentKind string) bool {
		for i := range steps {
			s := &steps[i]
			if parent != nil && s.ID == stepID {
				parentID = parent.ID
				kind = parentKind
				inside = true
				return true
			}
			if len(s.Parallel.Steps) > 0 {
				if walk(s.Parallel.Steps, s, "parallel") {
					return true
				}
			}
			if s.Loop != nil && len(s.Loop.Steps) > 0 {
				if walk(s.Loop.Steps, s, "loop") {
					return true
				}
			}
			if s.Foreach != nil && len(s.Foreach.Steps) > 0 {
				if walk(s.Foreach.Steps, s, "foreach") {
					return true
				}
			}
			// bd-ctz1z: ForeachPane bodies are also synthetic, per-pane
			// step expansions and must reject --start-from for the same
			// reason as Foreach bodies (not graph-indexed, no top-level
			// dependency edge). Without this branch, nested per-pane
			// body steps slipped through the rejection.
			if s.ForeachPane != nil && len(s.ForeachPane.Steps) > 0 {
				if walk(s.ForeachPane.Steps, s, "foreach_pane") {
					return true
				}
			}
		}
		return false
	}
	walk(workflow.Steps, nil, "")
	return
}

// expandContainerChildren adds the static inline children of `id`
// (parallel/loop bodies) to skipSet, recursively. Inline children share their
// parent's depends_on edges only implicitly (via the parent's graph node), so
// applyStartFrom must walk the workflow definition itself to surface them.
// Foreach/foreach_pane bodies are excluded: their persisted IDs are
// iteration-specific (e.g. <body>_iter0) and not knowable from the static
// definition alone (bd-wak1i).
func expandContainerChildren(workflow *Workflow, id string, skipSet map[string]struct{}) {
	if workflow == nil || skipSet == nil {
		return
	}
	var find func(steps []Step) *Step
	find = func(steps []Step) *Step {
		for i := range steps {
			s := &steps[i]
			if s.ID == id {
				return s
			}
			if len(s.Parallel.Steps) > 0 {
				if hit := find(s.Parallel.Steps); hit != nil {
					return hit
				}
			}
			if s.Loop != nil && len(s.Loop.Steps) > 0 {
				if hit := find(s.Loop.Steps); hit != nil {
					return hit
				}
			}
		}
		return nil
	}
	step := find(workflow.Steps)
	if step == nil {
		return
	}
	var addChildren func(steps []Step)
	addChildren = func(steps []Step) {
		for i := range steps {
			child := &steps[i]
			skipSet[child.ID] = struct{}{}
			if len(child.Parallel.Steps) > 0 {
				addChildren(child.Parallel.Steps)
			}
			if child.Loop != nil && len(child.Loop.Steps) > 0 {
				addChildren(child.Loop.Steps)
			}
		}
	}
	if len(step.Parallel.Steps) > 0 {
		addChildren(step.Parallel.Steps)
	}
	if step.Loop != nil && len(step.Loop.Steps) > 0 {
		addChildren(step.Loop.Steps)
	}
}

// applyStartFrom synthesizes Skipped step results for every transitive
// dependency of e.config.StartFromStep, copies prior outputs from
// e.config.StartFromState when available, and marks those steps executed in
// the dependency graph so e.executeWorkflow runs only at-or-after the target.
func (e *Executor) applyStartFrom(workflow *Workflow) error {
	target := e.config.StartFromStep
	if target == "" {
		return nil
	}

	// Check for nested-body containment first: foreach body steps are not
	// indexed in the dependency graph, so a graph-only lookup would misreport
	// them as "not found" instead of surfacing the foreach-body rejection.
	if parent, kind, inside := findStepContainer(workflow, target); inside {
		return fmt.Errorf("--start-from step %q is inside %s body of %q; --start-from must target a top-level step (parent: %q)", target, kind, parent, parent)
	}
	if _, ok := e.graph.GetStep(target); !ok {
		return fmt.Errorf("--start-from step %q not found in workflow", target)
	}

	// Compute transitive deps via BFS over the dependency graph.
	skipSet := make(map[string]struct{})
	queue := append([]string(nil), e.graph.GetDependencies(target)...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if _, seen := skipSet[id]; seen {
			continue
		}
		skipSet[id] = struct{}{}
		queue = append(queue, e.graph.GetDependencies(id)...)
	}

	if len(skipSet) == 0 {
		// Nothing to skip; target had no dependencies.
		return nil
	}

	// bd-wak1i: depends_on edges only reach top-level container IDs, so the
	// transitive set above misses the inline children of any skipped
	// parallel/loop group. Downstream prompts that read
	// ${steps.<child>.output} would then fall through unresolved despite
	// the prior run persisting those child results. Expand the skip set so
	// each container's static inline children are restored alongside the
	// container itself.
	containerExpansion := make([]string, 0)
	for id := range skipSet {
		containerExpansion = append(containerExpansion, id)
	}
	for _, id := range containerExpansion {
		expandContainerChildren(workflow, id, skipSet)
	}

	// Synthesize results in deterministic order so log output and persisted
	// state are reproducible across runs.
	skipped := make([]string, 0, len(skipSet))
	for id := range skipSet {
		skipped = append(skipped, id)
	}
	sort.Strings(skipped)

	now := time.Now()
	prior := e.config.StartFromState

	// bd-8wo27: canonical lock order across the pipeline executor is
	// stateMu before varMu when both must be held nested. Every other
	// call site that holds both follows this order; flipping it
	// (varMu→stateMu) reintroduces the AB-BA deadlock that bd-8wo27
	// fixed in foreach_max_rounds.resolveForeachMaxRounds.
	e.stateMu.Lock()
	e.varMu.Lock()
	for _, id := range skipped {
		result := StepResult{
			StepID:     id,
			Status:     StatusSkipped,
			SkipReason: StartFromSkipReason,
			SkipKind:   SkipKindStartFrom,
			StartedAt:  now,
			FinishedAt: now,
		}
		if prior != nil {
			if priorResult, ok := prior.Steps[id]; ok {
				result.Output = priorResult.Output
				result.ParsedData = priorResult.ParsedData
				result.PaneUsed = priorResult.PaneUsed
				result.AgentType = priorResult.AgentType
			}
		}
		e.state.Steps[id] = result

		// Make ${steps.X.output} resolvable by populating both the canonical
		// step-output path and any output_var the step declared.
		if result.Output != "" || result.ParsedData != nil {
			StoreStepOutput(e.state, id, result.Output, result.ParsedData)
			if step, ok := e.graph.GetStep(id); ok && step.OutputVar != "" {
				storeOutputVar(e.state, step.OutputVar, result.Output, result.ParsedData)
			}
		}
	}
	e.varMu.Unlock()
	e.stateMu.Unlock()

	for _, id := range skipped {
		if err := e.graph.MarkExecuted(id); err != nil {
			return fmt.Errorf("--start-from: mark %q executed: %w", id, err)
		}
	}

	slog.Info("pipeline.start_from.applied",
		"run_id", e.state.RunID,
		"workflow", workflow.Name,
		"target", target,
		"skipped_count", len(skipped),
		"with_prior_state", prior != nil,
	)
	return nil
}
