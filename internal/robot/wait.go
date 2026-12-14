// Package robot provides machine-readable output for AI agents and automation.
// wait.go implements the --robot-wait command for waiting on agent states.
package robot

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// WaitOptions configures the robot wait operation.
type WaitOptions struct {
	Session            string
	Condition          string // idle, complete, generating, healthy, attention, action_required, etc.
	Timeout            time.Duration
	PollInterval       time.Duration
	PaneSelectors      []string               // N, W.P, or %N selectors; empty = all agent panes
	PaneIndices        []int                  // Legacy bare pane indices for internal callers
	AgentType          string                 // Empty = all types
	WaitForAny         bool                   // If true, wait for ANY; otherwise wait for ALL
	ExitOnError        bool                   // If true, exit immediately on ERROR state
	CountN             int                    // With WaitForAny, wait for at least N agents (default 1)
	RequireTransition  bool                   // If true, agents must leave and return to target state
	SinceCursor        int64                  // Attention-based conditions only fire for events after this cursor
	SinceCursorSet     bool                   // True when the caller explicitly supplied SinceCursor, including zero
	Profile            string                 // Filter profile for attention-based conditions (operator, debug, minimal, alerts)
	MailTo             string                 // Optional mail recipient within this session's verified project
	RefreshMail        AttentionMailRefresher `json:"-"`
	WaitID             string                 // Optional durable handle that another CLI process can cancel
	ProductivityWindow time.Duration
	ConvergedStreak    int
}

// WaitResponse is the JSON output for --robot-wait.
type WaitResponse struct {
	RobotResponse
	Session       string  `json:"session"`
	Condition     string  `json:"condition"`
	WaitedSeconds float64 `json:"waited_seconds"`
	TimedOut      bool    `json:"timed_out,omitempty"`
	WaitID        string  `json:"wait_id,omitempty"`
	// agents is a required array and must survive the timeout path too, where
	// only AgentsPending used to be set.
	Agents        []WaitAgentInfo `json:"agents"`
	AgentsPending []string        `json:"agents_pending,omitempty"`

	// WakePayload contains details about what triggered the wakeup (for attention conditions).
	WakePayload *WaitWakePayload `json:"wake_payload,omitempty"`

	// CursorInfo provides cursor handoff for attention-based conditions.
	CursorInfo *WaitCursorInfo `json:"cursor_info,omitempty"`

	// Productivity contains the final evidence observation when waiting for convergence.
	Productivity      *ProductivityOutput `json:"productivity,omitempty"`
	ConvergenceStreak int                 `json:"convergence_streak,omitempty"`
}

// WaitCancelResponse is the structured result of canceling a durable wait handle.
type WaitCancelResponse struct {
	RobotResponse
	WaitID   string `json:"wait_id"`
	Canceled bool   `json:"canceled"`
}

// WaitWakePayload describes what triggered the wait to complete (for attention conditions).
type WaitWakePayload struct {
	// MatchedCondition is the specific condition that triggered the wake.
	MatchedCondition string `json:"matched_condition"`

	// TriggerEvent is the attention event that caused the wake (if applicable).
	TriggerEvent *AttentionEvent `json:"trigger_event,omitempty"`

	// TriggerCount is the count of events matching the condition (for aggregates).
	TriggerCount int `json:"trigger_count,omitempty"`

	// Details provides condition-specific context.
	Details map[string]any `json:"details,omitempty"`
}

// WaitCursorInfo provides cursor handoff information for follow-up commands.
type WaitCursorInfo struct {
	// ObservedCursor is the cursor value when the condition was detected.
	ObservedCursor int64 `json:"observed_cursor"`

	// NextCursor is the cursor to use for follow-up commands.
	NextCursor int64 `json:"next_cursor"`

	// OldestCursor is the oldest cursor still available in the feed.
	OldestCursor int64 `json:"oldest_cursor,omitempty"`
}

// WaitAgentInfo describes an agent's state when the wait completed or timed out.
type WaitAgentInfo struct {
	Pane      string `json:"pane"`
	State     string `json:"state"`
	MetAt     string `json:"met_at,omitempty"` // RFC3339 timestamp
	AgentType string `json:"agent_type,omitempty"`
}

// Wait condition constants - pane-based conditions
const (
	WaitConditionIdle       = "idle"
	WaitConditionComplete   = "complete"
	WaitConditionGenerating = "generating"
	WaitConditionHealthy    = "healthy"
	WaitConditionStalled    = "stalled"
	// WaitConditionRateLimited fires when a pane BECOMES rate-limited (the
	// classifier detects rate-limit patterns in its output). To sleep until
	// a rate-limit wall lifts, use WaitConditionRateLimitLifted — several
	// operator docs historically taught rate_limited with inverted
	// semantics, producing automations that resumed a swarm at the exact
	// moment it hit the wall (ntm-xh9t).
	WaitConditionRateLimited = "rate_limited"
	// WaitConditionRateLimitLifted is met for a pane when it is NOT
	// rate-limited; the wait returns once every target pane is clear.
	WaitConditionRateLimitLifted = "rate_limit_lifted"
	// WaitConditionAgentReady is met when the pane's agent CLI is booted and
	// responsive — at its own prompt or actively working. It replaces the
	// documented "sleep 8-10 after relaunch" folklore (ntm-3a9i): after a
	// manual relaunch or respawn, `--robot-wait --wait-until=agent_ready
	// --panes=N` blocks until the CLI reaches a classified agent state.
	// Bare shells stay pending: generic shell prompts are excluded from
	// agent-typed panes by the pattern library, so a dead CLI classifies as
	// UNKNOWN, not ready.
	WaitConditionAgentReady = "agent_ready"
	WaitConditionConverged  = "converged"
)

// Wait condition constants - attention-based conditions (require --attention-cursor)
const (
	WaitConditionAttention           = "attention"
	WaitConditionActionRequired      = "action_required"
	WaitConditionMailPending         = "mail_pending"
	WaitConditionMailAckRequired     = "mail_ack_required"
	WaitConditionContextHot          = "context_hot"
	WaitConditionReservationConflict = "reservation_conflict"
	WaitConditionFileConflict        = "file_conflict"
	WaitConditionSessionChanged      = "session_changed"
	WaitConditionPaneChanged         = "pane_changed"
)

// CompleteIdleThreshold is the time without activity to consider "complete".
const CompleteIdleThreshold = 5 * time.Second

// GetWaitContext executes the wait operation while honoring caller cancellation.
// The CLI and HTTP transports pass their request context so disconnects and
// interrupt signals stop pending polling instead of waiting for the full timeout.
func GetWaitContext(ctx context.Context, opts WaitOptions) (*WaitResponse, int) {
	if ctx == nil {
		ctx = context.Background()
	}
	startTime := time.Now()
	if err := ctx.Err(); err != nil {
		return waitContextCanceledResponse(opts, startTime, err), 1
	}
	if opts.AgentType != "" {
		rawAgentType := strings.TrimSpace(opts.AgentType)
		canonical := agent.AgentType(rawAgentType).Canonical()
		if (!canonical.IsValid() && !agent.IsPluginType(canonical)) || canonical == agent.AgentTypeUser {
			return &WaitResponse{
				RobotResponse: NewErrorResponse(
					fmt.Errorf("invalid agent type %q", rawAgentType),
					ErrCodeInvalidFlag,
					"Use a supported agent type such as claude, codex, gemini, or agy",
				),
				Session:   opts.Session,
				Condition: opts.Condition,
				Agents:    []WaitAgentInfo{},
			}, 1
		}
		opts.AgentType = ResolveAgentType(rawAgentType)
	}

	// Bound lookup, polling, and captures by both caller cancellation and the
	// wait's own deadline. The caller's cancellation takes precedence.
	deadline := startTime.Add(opts.Timeout)
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	defer cancelWait()

	var hasAttention, hasConvergence bool
	var attentionCursor int64
	attentionStartCursor := opts.SinceCursor
	if !opts.SinceCursorSet {
		attentionStartCursor = -1
	}
	var convergenceState ConvergenceState
	var lastProductivity *ProductivityOutput
	var lastPending []string
	var lastAttentionResult *AttentionConditionResult

	// Every interrupted read and result publication uses the same response
	// path, so a late observation cannot turn a timeout into success.
	interruptionResponse := func() *WaitResponse {
		if err := ctx.Err(); err != nil {
			resp := waitContextCanceledResponse(opts, startTime, err)
			if hasAttention {
				resp.CursorInfo = &WaitCursorInfo{ObservedCursor: attentionStartCursor, NextCursor: attentionStartCursor}
			}
			return resp
		}
		if time.Now().Before(deadline) {
			return nil
		}
		resp := &WaitResponse{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("timeout after %v", opts.Timeout),
				ErrCodeTimeout,
				"Try increasing --timeout or check agent status with --robot-activity",
			),
			Session:       opts.Session,
			Condition:     opts.Condition,
			WaitedSeconds: time.Since(startTime).Seconds(),
			TimedOut:      true,
			Agents:        []WaitAgentInfo{},
			AgentsPending: append([]string(nil), lastPending...),
		}
		if hasAttention {
			// No wake payload was delivered. A composed wait may have retained
			// only some of its witnesses; retry must be able to recover them.
			resp.CursorInfo = &WaitCursorInfo{ObservedCursor: attentionStartCursor, NextCursor: attentionStartCursor}
			if lastAttentionResult != nil {
				resp.CursorInfo.OldestCursor = lastAttentionResult.OldestCursor
			}
		}
		if hasConvergence {
			resp.Productivity = lastProductivity
			resp.ConvergenceStreak = convergenceState.ConvergedStreak
		}
		return resp
	}

	// Validate session exists. SessionExists is intentionally a convenience
	// boolean for callers that do not need diagnostics; wait is an API surface
	// and must preserve a tmux control-plane failure instead of misreporting it
	// as a missing session.
	exists, err := tmux.SessionExistsContext(waitCtx, opts.Session)
	if response := interruptionResponse(); response != nil {
		return response, 1
	}
	if err != nil {
		return &WaitResponse{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("check session %q: %w", opts.Session, err),
				ErrCodeInternalError,
				"Check tmux is running and the session is accessible, then retry",
			),
			Session:   opts.Session,
			Condition: opts.Condition,
		}, 1
	}
	if !exists {
		return &WaitResponse{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("session '%s' not found", opts.Session),
				ErrCodeSessionNotFound,
				"Use 'ntm list' to see available sessions",
			),
			Session:   opts.Session,
			Condition: opts.Condition,
		}, 1
	}

	// Validate condition — check for unsupported conditions with specific guidance
	if !isValidWaitCondition(opts.Condition) {
		hint := "Valid conditions: idle, complete, generating, healthy, stalled, rate_limited, " +
			"attention, action_required, mail_pending, mail_ack_required, context_hot, " +
			"reservation_conflict, file_conflict, session_changed, pane_changed"
		errMsg := fmt.Sprintf("invalid condition '%s'", opts.Condition)

		// Provide specific guidance for known unsupported conditions
		if isUnsupportedWaitCondition(opts.Condition) {
			hint = fmt.Sprintf("Condition '%s' is deliberately unsupported. "+
				"Use --robot-capabilities to see rationale.", opts.Condition)
			errMsg = fmt.Sprintf("unsupported condition '%s'", opts.Condition)
		}

		return &WaitResponse{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("%s", errMsg),
				ErrCodeInvalidFlag,
				hint,
			),
			Session:   opts.Session,
			Condition: opts.Condition,
		}, 1
	}
	var waitStore *state.Store
	waitID := strings.TrimSpace(opts.WaitID)
	if waitID != "" {
		store, err := state.Open("")
		if err != nil {
			return waitStoreErrorResponse(opts, waitID, err), 1
		}
		if err := store.Migrate(); err != nil {
			_ = store.Close()
			return waitStoreErrorResponse(opts, waitID, err), 1
		}
		if err := store.CreateRobotWaitHandle(&state.RobotWaitHandle{ID: waitID, SessionName: opts.Session}); err != nil {
			_ = store.Close()
			return waitStoreErrorResponse(opts, waitID, err), 1
		}
		waitStore = store
		defer func() {
			_ = waitStore.CompleteRobotWaitHandle(waitID, time.Now().UTC())
			_ = waitStore.Close()
		}()
	}

	// Parse conditions once and split pane, attention, and convergence semantics.
	// Mixed waits are ANDed across all requested surfaces.
	conditions := strings.Split(opts.Condition, ",")
	paneConditions, attentionConditions, convergenceConditions := splitWaitConditions(conditions)
	hasAttention = len(attentionConditions) > 0
	hasConvergence = len(convergenceConditions) > 0
	attentionState := attentionWaitState{mailTo: strings.TrimSpace(opts.MailTo)}
	if strings.TrimSpace(opts.Session) != "" && (attentionState.mailTo != "" || attentionWaitNeedsProjectScope(attentionConditions)) {
		attentionState.resolveProject = func() (string, error) {
			panes, err := tmux.GetPanesContext(waitCtx, opts.Session)
			if err != nil {
				return "", err
			}
			return ResolveLiveSessionProjectContext(waitCtx, opts.Session, panes, PaneCurrentPathContext)
		}
	}
	mailReadFailure := func(err error, cursor int64) *WaitResponse {
		return &WaitResponse{
			RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Retry from the returned attention cursor after Agent Mail is available"),
			Session:       opts.Session,
			Condition:     opts.Condition,
			WaitedSeconds: time.Since(startTime).Seconds(),
			WaitID:        waitID,
			Agents:        []WaitAgentInfo{},
			CursorInfo:    &WaitCursorInfo{ObservedCursor: cursor, NextCursor: cursor},
		}
	}
	mailRefreshed := false
	if hasAttention && opts.RefreshMail != nil && (!opts.SinceCursorSet || opts.SinceCursor == -1) {
		// A start-from-now wait must publish existing unread mail before
		// taking its baseline, including when no resident monitor has run.
		attentionCursor = opts.SinceCursor
		err := attentionState.refreshMail(waitCtx, GetAttentionFeed(), opts.RefreshMail)
		if response := interruptionResponse(); response != nil {
			return response, 1
		}
		if err != nil {
			return mailReadFailure(err, attentionStartCursor), 1
		}
		mailRefreshed = true
	}
	attentionCursor, err = initialAttentionWaitCursor(opts, hasAttention)
	if response := interruptionResponse(); response != nil {
		return response, 1
	}
	if err != nil {
		return &WaitResponse{
			RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Retry the wait after attention storage is available"),
			Session:       opts.Session,
			Condition:     opts.Condition,
			WaitedSeconds: time.Since(startTime).Seconds(),
			WaitID:        waitID,
			Agents:        []WaitAgentInfo{},
			CursorInfo:    &WaitCursorInfo{ObservedCursor: attentionCursor, NextCursor: attentionCursor},
		}, 1
	}
	// A failed wait has not delivered its partial witnesses. Retrying from
	// this resolved start lets composed conditions rebuild that evidence.
	attentionStartCursor = attentionCursor

	// Set default count for --any mode
	if opts.WaitForAny && opts.CountN <= 0 {
		opts.CountN = 1
	}

	// respawn-pane keeps the physical pane ID while replacing its process.
	// Velocity, hysteresis and stall evidence belong to one process lifetime.
	type observedProcess struct {
		pid        int
		agentType  string
		classifier *StateClassifier
	}
	processes := make(map[string]observedProcess)

	// Track state transitions when RequireTransition is enabled
	// Key: paneID, Value: true if agent was in target state at start AND has since left it
	sawTransition := make(map[string]bool)
	initiallyInTarget := make(map[string]bool)

	for {
		if response := interruptionResponse(); response != nil {
			return response, 1
		}
		if waitStore != nil {
			canceled, err := waitStore.IsRobotWaitHandleCanceled(waitID)
			if err != nil {
				return waitStoreErrorResponse(opts, waitID, err), 1
			}
			if canceled {
				return &WaitResponse{
					RobotResponse: NewErrorResponse(fmt.Errorf("wait %q was canceled", waitID), "CANCELED", "Start a new --robot-wait when ready"),
					Session:       opts.Session,
					Condition:     opts.Condition,
					WaitedSeconds: time.Since(startTime).Seconds(),
					WaitID:        waitID,
					Agents:        []WaitAgentInfo{},
				}, 1
			}
		}

		var activities []*AgentActivity
		var unobservedPanes []string
		needPaneState := len(paneConditions) > 0 || opts.ExitOnError || opts.RequireTransition || len(waitPaneSelectors(opts)) > 0
		if needPaneState {
			panes, err := tmux.GetPanesContext(waitCtx, opts.Session)
			if response := interruptionResponse(); response != nil {
				return response, 1
			}
			if err != nil {
				return &WaitResponse{
					RobotResponse: NewErrorResponse(
						fmt.Errorf("failed to list panes: %w", err),
						ErrCodeInternalError,
						"",
					),
					Session:   opts.Session,
					Condition: opts.Condition,
				}, 1
			}

			filteredPanes, filterErr := resolveWaitPanes(panes, opts)
			if filterErr != nil {
				return &WaitResponse{
					RobotResponse: NewErrorResponse(
						filterErr,
						paneSelectorRobotErrorCode(filterErr),
						"Use --robot-status or --robot-is-working to inspect canonical pane addresses",
					),
					Session:   opts.Session,
					Condition: opts.Condition,
				}, 1
			}
			if len(filteredPanes) == 0 {
				return &WaitResponse{
					RobotResponse: NewErrorResponse(
						fmt.Errorf("no panes match the filter criteria"),
						ErrCodePaneNotFound,
						"Check --panes (or deprecated --wait-panes) and --type (or deprecated --wait-type) filters",
					),
					Session:   opts.Session,
					Condition: opts.Condition,
				}, 1
			}

			// A timeout during the first capture must retain the selected
			// physical targets, even before a complete poll can classify them.
			lastPending = make([]string, 0, len(filteredPanes))
			for _, pane := range filteredPanes {
				lastPending = append(lastPending, pane.ID)
			}
			for _, pane := range filteredPanes {
				if response := interruptionResponse(); response != nil {
					return response, 1
				}
				at := waitPaneAgentType(pane)
				process, seen := processes[pane.ID]
				replaced := seen && (process.pid != pane.PID || process.agentType != at)
				block := agentProcessBlock(pane, at)
				if opts.RequireTransition && (block == excludeReasonPaneDead || block == excludeReasonAgentCLIDead || replaced) {
					// A process exit is observed evidence of leaving an agent
					// condition. A failed capture alone never proves a transition.
					recordWaitTargetState(pane.ID, false, initiallyInTarget, sawTransition)
				}
				if block != "" {
					// Keep the physical target in ALL/count/error gates without
					// classifying an exited agent's scrollback as live work.
					unobservedPanes = append(unobservedPanes, pane.ID)
					processes[pane.ID] = observedProcess{pid: pane.PID, agentType: at}
					continue
				}
				if process.classifier == nil || replaced {
					process = observedProcess{
						pid: pane.PID, agentType: at,
						classifier: NewStateClassifier(pane.ID, &ClassifierConfig{AgentType: at}),
					}
					processes[pane.ID] = process
				}
				classifier := process.classifier
				classifier.setPaneDimensions(pane.Width, pane.Height)
				// Preserve the classifier's 20-line capture and three-second
				// per-pane bound while also honoring this wait's context.
				captureCtx, cancelCapture := context.WithTimeout(waitCtx, 3*time.Second)
				output, captureErr := tmux.DefaultClient.CaptureActivityFrameContext(captureCtx, pane.ID)
				cancelCapture()
				if response := interruptionResponse(); response != nil {
					return response, 1
				}
				if captureErr != nil {
					unobservedPanes = append(unobservedPanes, pane.ID)
					continue
				}
				activity, err := classifier.ClassifyWithOutput(output)
				if err != nil || activity == nil {
					// A failed observation is not evidence that this target is
					// ready. Keep it pending instead of shrinking the ALL set.
					unobservedPanes = append(unobservedPanes, pane.ID)
					continue
				}
				activities = append(activities, activity)
			}

			if response := interruptionResponse(); response != nil {
				return response, 1
			}
			if opts.RequireTransition && len(paneConditions) > 0 {
				recordWaitTransitions(activities, paneConditions, initiallyInTarget, sawTransition)
			}

			if opts.ExitOnError {
				for _, a := range activities {
					if a.State == StateError {
						elapsed := time.Since(startTime)
						return &WaitResponse{
							RobotResponse: NewErrorResponse(
								fmt.Errorf("agent error detected in pane '%s'", a.PaneID),
								"AGENT_ERROR",
								"Check agent output with --robot-tail",
							),
							Session:       opts.Session,
							Condition:     opts.Condition,
							WaitedSeconds: elapsed.Seconds(),
							Agents: []WaitAgentInfo{{
								Pane:      a.PaneID,
								State:     string(a.State),
								AgentType: a.AgentType,
							}},
						}, 1
					}
				}
			}
		}

		paneMet, matching, pending := checkWaitPaneObservations(
			activities, unobservedPanes, opts, paneConditions, initiallyInTarget, sawTransition,
		)
		lastPending = pending

		attentionMet := !hasAttention
		if hasAttention {
			if !mailRefreshed && attentionState.completed == nil {
				err := attentionState.refreshMail(waitCtx, GetAttentionFeed(), opts.RefreshMail)
				if response := interruptionResponse(); response != nil {
					return response, 1
				}
				if err != nil {
					return mailReadFailure(err, attentionStartCursor), 1
				}
			}
			mailRefreshed = false
			// Event predicates latch once witnessed; pane and convergence
			// predicates below must still hold in the current poll. Do not
			// consume later events while waiting for those live predicates.
			lastAttentionResult = checkAttentionConditionsWithState(attentionConditions, attentionCursor, opts.Session, opts.Profile, &attentionState)
			if response := interruptionResponse(); response != nil {
				return response, 1
			}
			if lastAttentionResult != nil && lastAttentionResult.CursorExpired != nil {
				cursorErr := lastAttentionResult.CursorExpired
				details := cursorErr.ToDetails()
				return &WaitResponse{
					RobotResponse: NewErrorResponse(
						cursorErr,
						ErrCodeCursorExpired,
						details.ResyncCommand,
					),
					Session:   opts.Session,
					Condition: opts.Condition,
					CursorInfo: &WaitCursorInfo{
						ObservedCursor: attentionStartCursor,
						NextCursor:     attentionStartCursor,
						OldestCursor:   details.EarliestCursor,
					},
				}, 1
			}
			if lastAttentionResult != nil && lastAttentionResult.ReplayError != nil {
				return &WaitResponse{
					RobotResponse: NewErrorResponse(lastAttentionResult.ReplayError, ErrCodeInternalError, "Retry from the returned attention cursor after storage is available"),
					Session:       opts.Session,
					Condition:     opts.Condition,
					WaitedSeconds: time.Since(startTime).Seconds(),
					WaitID:        waitID,
					Agents:        []WaitAgentInfo{},
					CursorInfo: &WaitCursorInfo{
						ObservedCursor: attentionStartCursor,
						NextCursor:     attentionStartCursor,
						OldestCursor:   lastAttentionResult.OldestCursor,
					},
				}, 1
			}
			attentionMet = lastAttentionResult != nil && lastAttentionResult.Met
			if lastAttentionResult != nil {
				// Replay is bounded. Advance only through the events actually
				// scanned, so later pages are observed without skipping a tail that
				// arrived after the replay limit was reached.
				attentionCursor = lastAttentionResult.NextCursor
			}
		}

		convergenceMet := !hasConvergence
		if hasConvergence {
			productivity, err := GetProductivity(ProductivityOptions{
				Session: opts.Session,
				Window:  opts.ProductivityWindow,
			})
			if err != nil {
				productivity = &ProductivityOutput{
					RobotResponse:  NewErrorResponse(err, ErrCodeInternalError, "Retry after checking tmux, git, and Beads availability"),
					Session:        opts.Session,
					Panes:          []ProductivityPane{},
					BuildProcesses: []BuildProcess{},
				}
			}
			lastProductivity = productivity
			if productivity.Success {
				convergenceState, convergenceMet = AdvanceConvergenceState(convergenceState, productivity, opts.ConvergedStreak)
			} else {
				convergenceState, convergenceMet = AdvanceConvergenceState(convergenceState, nil, opts.ConvergedStreak)
			}
		}

		// A late read or predicate evaluation cannot publish success after
		// cancellation or the wait deadline.
		if response := interruptionResponse(); response != nil {
			return response, 1
		}
		if attentionMet && paneMet && convergenceMet {
			elapsed := time.Since(startTime)
			return &WaitResponse{
				RobotResponse:     NewRobotResponse(true),
				Session:           opts.Session,
				Condition:         opts.Condition,
				WaitedSeconds:     elapsed.Seconds(),
				Agents:            matching,
				WakePayload:       buildWaitWakePayload(lastAttentionResult),
				CursorInfo:        buildWaitCursorInfo(lastAttentionResult),
				Productivity:      lastProductivity,
				ConvergenceStreak: convergenceState.ConvergedStreak,
			}, 0
		}

		// Both the caller and this wait's deadline interrupt a long poll.
		// The next loop iteration reports either through the shared path above.
		waitForPollOrCancellation(waitCtx, opts.PollInterval)
	}
}

func waitContextCanceledResponse(opts WaitOptions, startTime time.Time, err error) *WaitResponse {
	if err == nil {
		err = context.Canceled
	}
	return &WaitResponse{
		RobotResponse: NewErrorResponse(err, "CANCELED", "Start a new --robot-wait when ready"),
		Session:       opts.Session,
		Condition:     opts.Condition,
		WaitedSeconds: time.Since(startTime).Seconds(),
		WaitID:        strings.TrimSpace(opts.WaitID),
		Agents:        []WaitAgentInfo{},
	}
}

func waitForPollOrCancellation(ctx context.Context, interval time.Duration) bool {
	if interval <= 0 {
		select {
		case <-ctx.Done():
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func waitStoreErrorResponse(opts WaitOptions, waitID string, err error) *WaitResponse {
	return &WaitResponse{
		RobotResponse: NewErrorResponse(fmt.Errorf("manage wait handle: %w", err), ErrCodeInternalError, "Retry after checking NTM state storage"),
		Session:       opts.Session,
		Condition:     opts.Condition,
		WaitID:        waitID,
		Agents:        []WaitAgentInfo{},
	}
}

// GetWaitCancel cancels one active wait by its durable handle.
func GetWaitCancel(waitID string) (*WaitCancelResponse, int) {
	waitID = strings.TrimSpace(waitID)
	if waitID == "" {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(fmt.Errorf("wait id is required"), ErrCodeInvalidFlag, "Pass --robot-wait-cancel=WAIT_ID"), WaitID: waitID}, 1
	}
	store, err := state.Open("")
	if err != nil {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(fmt.Errorf("open wait storage: %w", err), ErrCodeInternalError, "Retry after checking NTM state storage"), WaitID: waitID}, 1
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(); err != nil {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(fmt.Errorf("migrate wait storage: %w", err), ErrCodeInternalError, "Retry after checking NTM state storage"), WaitID: waitID}, 1
	}
	handle, err := store.GetRobotWaitHandle(waitID)
	if err != nil {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Retry after checking NTM state storage"), WaitID: waitID}, 1
	}
	canceled, err := store.CancelRobotWaitHandle(handle, time.Now().UTC())
	if err != nil {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Retry after checking NTM state storage"), WaitID: waitID}, 1
	}
	if !canceled {
		return &WaitCancelResponse{RobotResponse: NewErrorResponse(fmt.Errorf("active wait %q was not found", waitID), "WAIT_NOT_FOUND", "Use the wait id returned by --robot-wait"), WaitID: waitID}, 1
	}
	return &WaitCancelResponse{RobotResponse: NewRobotResponse(true), WaitID: waitID, Canceled: true}, 0
}

func initialAttentionWaitCursor(opts WaitOptions, hasAttention bool) (int64, error) {
	if !hasAttention || (opts.SinceCursorSet && opts.SinceCursor != -1) {
		return opts.SinceCursor, nil
	}
	// Omitted and explicit -1 cursors mean "wait for new attention". Resolve
	// that boundary from the authoritative replay source once, including any
	// read error. An explicitly supplied zero still replays retained history.
	_, cursor, err := GetAttentionFeed().Replay(-1, 1)
	if err != nil {
		return -1, err
	}
	return cursor, nil
}

// PrintWaitContext executes --robot-wait with cancellation-aware polling.
func PrintWaitContext(ctx context.Context, opts WaitOptions) int {
	resp, exitCode := GetWaitContext(ctx, opts)
	return printLegacyRobotOutput(resp, resp.RobotResponse, exitCode, "robot wait failed")
}

// PrintWaitCancel executes --robot-wait-cancel and outputs its JSON response.
func PrintWaitCancel(waitID string) int {
	resp, exitCode := GetWaitCancel(waitID)
	return printLegacyRobotOutput(resp, resp.RobotResponse, exitCode, "robot wait cancel failed")
}

// isUnsupportedWaitCondition checks if the condition is a known unsupported
// condition that was deliberately considered and rejected. This provides
// better error messages than a generic "invalid condition" for conditions
// that operators might reasonably try.
func isUnsupportedWaitCondition(condition string) bool {
	parts := strings.Split(condition, ",")
	for _, part := range parts {
		p := strings.TrimSpace(part)
		for _, uc := range UnsupportedConditions() {
			if p == uc.Name {
				return true
			}
		}
	}
	return false
}

// isValidWaitCondition checks if the condition string is valid.
func isValidWaitCondition(condition string) bool {
	// Handle composed conditions (comma-separated)
	parts := strings.Split(condition, ",")
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if !isSingleValidWaitCondition(p) {
			return false
		}
	}
	return len(parts) > 0
}

// isSingleValidWaitCondition checks if a single condition name is valid.
func isSingleValidWaitCondition(condition string) bool {
	switch condition {
	// Pane-based conditions
	case WaitConditionIdle, WaitConditionComplete, WaitConditionGenerating, WaitConditionHealthy,
		WaitConditionStalled, WaitConditionRateLimited, WaitConditionRateLimitLifted,
		WaitConditionAgentReady, WaitConditionConverged:
		return true
	// Attention-based conditions
	case WaitConditionAttention, WaitConditionActionRequired, WaitConditionMailPending,
		WaitConditionMailAckRequired, WaitConditionContextHot, WaitConditionReservationConflict,
		WaitConditionFileConflict, WaitConditionSessionChanged, WaitConditionPaneChanged:
		return true
	default:
		return false
	}
}

// isAttentionBasedCondition returns true if the condition requires the attention feed.
func isAttentionBasedCondition(condition string) bool {
	switch condition {
	case WaitConditionAttention, WaitConditionActionRequired, WaitConditionMailPending,
		WaitConditionMailAckRequired, WaitConditionContextHot, WaitConditionReservationConflict,
		WaitConditionFileConflict, WaitConditionSessionChanged, WaitConditionPaneChanged:
		return true
	default:
		return false
	}
}

func splitWaitConditions(conditions []string) ([]string, []string, []string) {
	paneConditions := make([]string, 0, len(conditions))
	attentionConditions := make([]string, 0, len(conditions))
	convergenceConditions := make([]string, 0, 1)
	for _, condition := range conditions {
		trimmed := strings.TrimSpace(condition)
		if trimmed == "" {
			continue
		}
		if isAttentionBasedCondition(trimmed) {
			attentionConditions = append(attentionConditions, trimmed)
			continue
		}
		if trimmed == WaitConditionConverged {
			convergenceConditions = append(convergenceConditions, trimmed)
			continue
		}
		paneConditions = append(paneConditions, trimmed)
	}
	return paneConditions, attentionConditions, convergenceConditions
}

func waitPaneSelectors(opts WaitOptions) []string {
	if len(opts.PaneSelectors) > 0 {
		return append([]string(nil), opts.PaneSelectors...)
	}
	selectors := make([]string, 0, len(opts.PaneIndices))
	for _, index := range opts.PaneIndices {
		selectors = append(selectors, strconv.Itoa(index))
	}
	return selectors
}

// resolveWaitPanes resolves canonical selectors, then applies agent filters.
func resolveWaitPanes(panes []tmux.Pane, opts WaitOptions) ([]tmux.Pane, error) {
	candidates := tmux.SortPanesByTopology(panes)
	if selectors := waitPaneSelectors(opts); len(selectors) > 0 {
		resolved, err := tmux.ResolvePaneSelectors(candidates, selectors, false)
		if err != nil {
			return nil, err
		}
		candidates = resolved
	}

	var result []tmux.Pane
	for _, pane := range candidates {
		if pane.IsServicePane() {
			continue
		}
		agentType := waitPaneAgentType(pane)
		if agentType == "" || agentType == "unknown" || agentType == "user" {
			continue
		}

		// Filter by agent type
		if !matchesAgentTypeFilter(agentType, opts.AgentType) {
			continue
		}

		result = append(result, pane)
	}

	return result, nil
}

func waitPaneAgentType(pane tmux.Pane) string {
	if resolved := ResolveAgentType(string(pane.Type)); resolved != "" && resolved != "unknown" {
		return resolved
	}
	return detectAgentType(pane.Title)
}

// checkWaitConditionMetWithTransition is like checkWaitConditionMet but handles
// RequireTransition mode. When RequireTransition is true, agents that were in
// the target state initially must leave and return to that state before being
// considered as matching.
func checkWaitConditionMetWithTransition(
	activities []*AgentActivity,
	opts WaitOptions,
	conditions []string,
	initiallyInTarget map[string]bool,
	sawTransition map[string]bool,
) (bool, []WaitAgentInfo, []string) {
	if len(activities) == 0 {
		return false, nil, nil
	}

	var matchingAgents []WaitAgentInfo
	var pendingAgents []string

	now := time.Now()

	for _, activity := range activities {
		meetsCondition := meetsAllWaitConditions(activity, conditions)

		// For RequireTransition mode, check if agent needs to have transitioned
		if opts.RequireTransition && initiallyInTarget[activity.PaneID] {
			// Agent was in target state at start - only count as matching if it
			// has since left the target state and come back
			if !sawTransition[activity.PaneID] {
				// Agent hasn't left target state yet - still pending
				pendingAgents = append(pendingAgents, activity.PaneID)
				continue
			}
			// Agent has transitioned - now check if it's back in target state
			if !meetsCondition {
				pendingAgents = append(pendingAgents, activity.PaneID)
				continue
			}
		} else if !meetsCondition {
			// Normal case or agent wasn't initially in target state
			pendingAgents = append(pendingAgents, activity.PaneID)
			continue
		}

		// Agent meets condition (and transition requirement if applicable)
		matchingAgents = append(matchingAgents, WaitAgentInfo{
			Pane:      activity.PaneID,
			State:     string(activity.State),
			MetAt:     FormatTimestamp(now),
			AgentType: activity.AgentType,
		})
	}

	// Determine if condition is met based on --any vs ALL
	if opts.WaitForAny {
		return len(matchingAgents) >= opts.CountN, matchingAgents, pendingAgents
	}

	return len(pendingAgents) == 0 && len(matchingAgents) > 0, matchingAgents, pendingAgents
}

// meetsAllWaitConditions checks if an activity meets all specified conditions.
func meetsAllWaitConditions(activity *AgentActivity, conditions []string) bool {
	for _, cond := range conditions {
		c := strings.TrimSpace(cond)
		if !meetsSingleWaitCondition(activity, c) {
			return false
		}
	}
	return true
}

// meetsSingleWaitCondition checks if an activity meets a single pane-based condition.
// Attention-based conditions are handled separately via checkAttentionCondition.
func meetsSingleWaitCondition(activity *AgentActivity, condition string) bool {
	switch condition {
	case WaitConditionIdle:
		return activity.State == StateWaiting

	case WaitConditionComplete:
		// Must be waiting AND no recent output
		if activity.State != StateWaiting {
			return false
		}
		// Check last output time - must be older than threshold
		if activity.LastOutput.IsZero() {
			return true // No output recorded = complete
		}
		return time.Since(activity.LastOutput) >= CompleteIdleThreshold

	case WaitConditionGenerating:
		return activity.State == StateGenerating

	case WaitConditionHealthy:
		// Not ERROR and not STALLED
		return activity.State != StateError && activity.State != StateStalled

	case WaitConditionStalled:
		return activity.State == StateStalled

	case WaitConditionRateLimited:
		// RateLimited is set by the StateClassifier when it detects known
		// rate-limit patterns (rate_limit_text, http_429, too_many_requests,
		// quota_exceeded) in the pane output.  The classifier categorises
		// these as StateError, but we check the flag directly so the wait
		// condition fires regardless of the state enum.
		return activity.RateLimited

	case WaitConditionRateLimitLifted:
		// Met when the pane is NOT rate-limited. Because the wait requires
		// every target pane to match, `--wait-until=rate_limit_lifted`
		// blocks while any pane shows the wall and returns once the whole
		// target set is clear — the "sleep until the wall drops" semantics
		// operators actually want (ntm-xh9t). Invoked when nothing is
		// limited, it returns immediately (condition already true).
		return !activity.RateLimited

	case WaitConditionAgentReady:
		// Ready means the CLI is booted, including while it is working
		// in the foreground or monitoring its own background job.
		// UNKNOWN (bare shell / still booting), ERROR, and STALLED stay
		// pending. Rate-limited panes are not ready: the CLI is up but
		// cannot accept work.
		if activity.RateLimited {
			return false
		}
		switch activity.State {
		case StateWaiting, StateWaitingOnJob, StateThinking, StateGenerating:
			return true
		default:
			return false
		}

	default:
		// Attention-based conditions don't apply to individual pane activity
		return false
	}
}

// =============================================================================
// Attention-Based Condition Checking
// =============================================================================

// AttentionConditionResult holds the result of checking attention-based conditions.
type AttentionConditionResult struct {
	Met            bool
	Condition      string
	TriggerEvent   *AttentionEvent
	TriggerCount   int
	Details        map[string]any
	ObservedCursor int64
	NextCursor     int64
	OldestCursor   int64
	CursorExpired  *CursorExpiredError
	ReplayError    error
}

type singleAttentionConditionMatch struct {
	Condition    string
	TriggerEvent *AttentionEvent
	TriggerCount int
}

func newAttentionConditionResult(condition string, observedCursor, nextCursor, oldestCursor int64) *AttentionConditionResult {
	return &AttentionConditionResult{
		Condition:      condition,
		ObservedCursor: observedCursor,
		NextCursor:     nextCursor,
		OldestCursor:   oldestCursor,
		Details:        make(map[string]any),
	}
}

// checkAttentionConditionsWithState preserves witnesses across bounded replay
// pages for a single wait. The stateless wrapper keeps one-shot checks isolated.
func checkAttentionConditionsWithState(conditions []string, sinceCursor int64, session, profile string, waitState *attentionWaitState) *AttentionConditionResult {
	return checkAttentionConditionsWithFeedAndState(GetAttentionFeed(), conditions, sinceCursor, session, profile, waitState)
}

// Only predicates that can consume project-wide events need live project
// resolution when the durable runtime inventory has not observed the session.
func attentionWaitNeedsProjectScope(conditions []string) bool {
	for _, condition := range conditions {
		switch strings.TrimSpace(condition) {
		case WaitConditionAttention, WaitConditionActionRequired,
			WaitConditionMailPending, WaitConditionMailAckRequired,
			WaitConditionReservationConflict, WaitConditionFileConflict:
			return true
		}
	}
	return false
}

func checkAttentionConditionsWithFeedAndState(feed *AttentionFeed, conditions []string, sinceCursor int64, session, profile string, waitState *attentionWaitState) *AttentionConditionResult {
	if waitState != nil && waitState.completed != nil {
		// Preserve the original cursor handoff while a mixed wait is still
		// waiting for live pane/convergence predicates. Later events belong
		// to the next consumer, and retention cannot erase a witnessed event.
		return waitState.completed
	}
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return nil
	}

	stats := feed.Stats()
	result := newAttentionConditionResult("", sinceCursor, sinceCursor, stats.OldestCursor)
	scope, err := feed.Scope(session)
	if err != nil {
		result.ReplayError = err
		return result
	}
	if scope.Session != "" && scope.ProjectDir == "" && waitState != nil && waitState.resolveProject != nil {
		if waitState.verifiedProjectDir == "" {
			project, err := waitState.resolveProject()
			if err != nil {
				result.ReplayError = fmt.Errorf("resolve attention project for session %q: %w", scope.Session, err)
				return result
			}
			waitState.verifiedProjectDir = canonicalAttentionProject(project)
			if waitState.verifiedProjectDir == "" {
				result.ReplayError = fmt.Errorf("resolve attention project for session %q: %w", scope.Session, ErrSessionProjectNotFound)
				return result
			}
		}
		scope.ProjectDir = waitState.verifiedProjectDir
	}
	mailTo := ""
	if waitState != nil {
		mailTo = strings.TrimSpace(waitState.mailTo)
		if mailTo != "" {
			if waitState.verifiedProjectDir == "" && waitState.resolveProject != nil {
				project, err := waitState.resolveProject()
				if err != nil {
					result.ReplayError = fmt.Errorf("resolve recipient mail project: %w", err)
					return result
				}
				waitState.verifiedProjectDir = canonicalAttentionProject(project)
			}
			if project := waitState.verifiedProjectDir; project != "" {
				if scope.ProjectDir != "" && scope.ProjectDir != project {
					result.ReplayError = errors.New("recipient mail project disagrees with session inventory")
					return result
				}
				scope.ProjectDir = project
			}
			if scope.ProjectDir == "" {
				result.ReplayError = errors.New("recipient mail requires a verified project directory")
				return result
			}
			waitState.verifiedProjectDir = scope.ProjectDir
		}
	}

	// A failed read consumes nothing. In particular, the oldest retained
	// cursor is resync metadata, not an event the caller has inspected.
	events, newestCursor, err := feed.Replay(sinceCursor, 1000)
	if err != nil {
		var cursorErr *CursorExpiredError
		if errors.As(err, &cursorErr) {
			result.CursorExpired = cursorErr
			result.OldestCursor = cursorErr.EarliestCursor
		} else {
			result.ReplayError = err
		}
		return result
	}
	result.NextCursor = newestCursor
	if len(events) > 0 {
		// Replay returns the feed's live newest cursor even when its limit
		// truncates the returned page. The continuation must instead use the
		// final event we actually inspected.
		result.NextCursor = events[len(events)-1].Cursor
	}

	result.Details["raw_event_count"] = len(events)

	// Recipient names are project-local. A same-named recipient in another
	// project must never wake this wait, including a standalone supervisor.
	if session != "" || mailTo != "" {
		filtered := make([]AttentionEvent, 0)
		for _, ev := range events {
			if scope.Matches(ev) && attentionEventMatchesMailRecipient(ev, mailTo, scope.ProjectDir) {
				filtered = append(filtered, ev)
			}
		}
		events = filtered
	}
	events = filterAttentionEventsByProfile(events, profile)
	events = filterVisibleAttentionEvents(events)

	result.Details["scanned_event_count"] = len(events)
	if session != "" {
		result.Details["session"] = session
	}
	if profile != "" {
		result.Details["profile"] = profile
	}
	if mailTo != "" {
		result.Details["mail_to"] = mailTo
		result.Details["project_dir"] = scope.ProjectDir
	}

	if waitState == nil {
		waitState = &attentionWaitState{}
	}
	return waitState.observe(conditions, events, result)
}

// checkSingleAttentionCondition checks a single attention-based condition.
func checkSingleAttentionCondition(condition string, events []AttentionEvent) *singleAttentionConditionMatch {
	count := 0
	var firstMatch *AttentionEvent

	for i := range events {
		if !attentionEventMatchesWaitCondition(condition, events[i]) {
			continue
		}
		count++
		if firstMatch == nil {
			matched := cloneAttentionEvent(events[i])
			firstMatch = &matched
		}
	}

	if firstMatch == nil {
		return nil
	}

	return &singleAttentionConditionMatch{
		Condition:    condition,
		TriggerEvent: firstMatch,
		TriggerCount: count,
	}
}

func attentionEventMatchesWaitCondition(condition string, event AttentionEvent) bool {
	switch condition {
	case WaitConditionAttention:
		return attentionActionabilityRank(event.Actionability) >= attentionActionabilityRank(ActionabilityInteresting)
	case WaitConditionActionRequired:
		return event.Actionability == ActionabilityActionRequired
	case WaitConditionMailPending:
		return event.Category == EventCategoryMail && event.Type == EventTypeMailReceived
	case WaitConditionMailAckRequired:
		return event.Category == EventCategoryMail && event.Type == EventTypeMailAckRequired
	case WaitConditionContextHot:
		return attentionEventSignal(event) == attentionSignalContextHot
	case WaitConditionReservationConflict:
		return attentionEventSignal(event) == attentionSignalReservationConflict || isReservationConflictAttentionEvent(event)
	case WaitConditionFileConflict:
		return attentionEventSignal(event) == attentionSignalFileConflict || isFileConflictAttentionEvent(event)
	case WaitConditionSessionChanged:
		return attentionEventSignal(event) == attentionSignalSessionChanged
	case WaitConditionPaneChanged:
		return attentionEventSignal(event) == attentionSignalPaneChanged
	default:
		return false
	}
}

func attentionEventSignal(event AttentionEvent) string {
	if signal := attentionStringDetail(event.Details, "signal"); signal != "" {
		return signal
	}
	signal, _, _ := deriveAttentionSignal(event)
	return signal
}

func buildWaitWakePayload(result *AttentionConditionResult) *WaitWakePayload {
	if result == nil || !result.Met {
		return nil
	}
	return &WaitWakePayload{
		MatchedCondition: result.Condition,
		TriggerEvent:     result.TriggerEvent,
		TriggerCount:     result.TriggerCount,
		Details:          result.Details,
	}
}

func buildWaitCursorInfo(result *AttentionConditionResult) *WaitCursorInfo {
	if result == nil {
		return nil
	}
	return &WaitCursorInfo{
		ObservedCursor: result.ObservedCursor,
		NextCursor:     result.NextCursor,
		OldestCursor:   result.OldestCursor,
	}
}
