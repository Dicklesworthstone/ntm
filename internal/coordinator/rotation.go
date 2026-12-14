// Package coordinator: rotation.go wires the context rotation engine into the
// coordinator tick (bd-rpmg8).
//
// When [rotation] usage_percent_threshold is > 0, every coordinator cycle
// compares each agent pane's TRANSCRIPT-SOURCED context usage — ground truth
// read from the agent CLI's own session transcript (or the native context
// gauges rendered by Oh My Pi and OpenCode), never
// scrollback estimates (that minimum-confidence gate is fixed by design, not
// configurable) — against the threshold. Panes above it get a pending
// rotation enqueued through internal/context's existing pending/confirm
// machinery (the same storage `ntm rotate context pending/confirm` reads);
// with [rotation] auto_confirm = true the pending rotation is executed
// immediately via the existing Rotator.ConfirmRotation path.
//
// Safety gates, all mandatory and checked at fire time on a fresh capture:
// the pane must not be actively working, rate-limited, showing an interactive
// gate, or holding unsubmitted composer input / queued messages. Every skip
// is logged with its reason and published to the attention feed.
package coordinator

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/models"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// rotationCaptureLines is how much fresh pane tail is captured for the
// fire-time safety gates. The working/gate/composer detectors all operate on
// bounded tails, so a moderate capture is sufficient and cheap.
const rotationCaptureLines = 100

// Bound the entire attribution pass, including target directory and process
// lookups before any server-wide fallback. Optional context measurement must
// not keep a coordinator cycle waiting indefinitely on an unresponsive pane.
const rotationAttributionTimeout = 2 * time.Second

// rotationDecision records one trigger decision for logging and tests.
type rotationDecision struct {
	PaneID        string  // tmux pane ID (%N)
	AgentID       string  // canonical agent ID (pane title, e.g. sess__cc_1)
	Action        string  // "enqueued", "auto_confirmed", "auto_confirm_failed", "skipped"
	TriggerReason string  // the first trigger that fired: "usage_percent", "tokens_above", "session_age"
	SkipReason    string  // populated when Action == "skipped"
	UsagePct      float64 // transcript-sourced usage percentage
	Tokens        int     // evidence: transcript context occupancy tokens
	Limit         int     // evidence: context window (transcript-reported or models registry)
	Source        string  // evidence: transcript file path
	Confidence    string  // evidence: transcript freshness confidence ("high"/"medium")

	// Triggers is every trigger that fired, in the order of TriggerReason's
	// list, with the threshold each crossed; the request records all of them.
	Triggers []ntmctx.RotationTriggerHit
}

// rotationChecker performs the per-tick transcript-usage rotation check. All
// collaborators are injectable for tests; production wiring is installed by
// newRotationChecker.
type rotationChecker struct {
	session     string
	workDir     string
	threshold   float64
	autoConfirm bool

	// [rotation.thresholds] restart triggers (WS6-wire,
	// bd-ws6-config-truth-ienmd.1). Active only while the transcript-usage
	// checker itself is enabled (usage_percent_threshold > 0); zero disables
	// the individual trigger.
	restartTokensAbove float64       // rotation.thresholds.restart_if_tokens_above
	restartSessionAge  time.Duration // rotation.thresholds.restart_if_session_hours

	// Per-pane rotation timestamps so session_age measures time since the pane's
	// last rotation rather than looping forever against an old tmux session_created.
	paneRotatedAt     map[string]time.Time
	lastPaneRotatedAt func(session, paneID, agentID string) (time.Time, bool)

	rotator    *ntmctx.Rotator
	ctxMonitor *ntmctx.ContextMonitor
	forecaster *ntmctx.ExhaustionForecaster

	// Seams (default to real implementations).
	lifecycle *rotation.LifecycleCoordinator
	getPanes  func(context.Context, string) ([]tmux.Pane, error)
	allPanes  func(context.Context) (map[string][]tmux.Pane, error)
	paneCwd   func(paneID string) (string, bool)
	// Fleet probes share one deadline instead of multiplying command timeouts.
	paneCwdContext      func(context.Context, string) (string, bool)
	processUsage        func(agentType string, panePID int) (*ntmctx.TranscriptUsage, bool)
	processUsageContext func(context.Context, string, int) (*ntmctx.TranscriptUsage, bool)
	// An injected reader owns workspace attribution for providers that permit
	// it. Claude always requires process binding, including with an injected
	// reader. Production checks the entire tmux server for other providers.
	transcriptUsage func(agentType, cwd string) (*ntmctx.TranscriptUsage, bool)
	capturePane     func(context.Context, string, int) (string, error)
	contextLimit    func(model string) (int, bool)
	sessionCreated  func(context.Context, string) (time.Time, bool)
	storedPending   func(agentID string) (*ntmctx.PendingRotation, error)
	enqueue         func(agentID, paneID string, usagePct float64, triggers []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation
	confirm         func(ctx context.Context, agentID string) ntmctx.RotationResult
	publish         func(record robot.ActuationRecord)
	publishForecast func(event robot.AttentionEvent)
	now             func() time.Time
}

// newRotationChecker builds a production checker, or nil when rotation is
// disabled (RotationUsageThreshold <= 0 and [rotation] enabled=false or all
// thresholds <= 0). ntmCfg may be nil; it is only used for the replacement-
// agent launch commands and context rotation tunables.
func newRotationChecker(session, workDir string, coordCfg CoordinatorConfig, ntmCfg *config.Config) *rotationChecker {
	rotCfg := config.DefaultContextRotationConfig()
	var thresholds config.RotationThresholds
	if ntmCfg != nil {
		rotCfg = ntmCfg.ContextRotation
		// DefaultRotationConfig ships non-zero RestartIfTokensAbove (100000) and
		// RestartIfSessionHours (8) with Enabled=false. Gate threshold triggers
		// strictly on Rotation.Enabled so configuring usage_percent_threshold
		// alone does not silently activate the disabled 100k-token / 8h defaults.
		if ntmCfg.Rotation.Enabled {
			thresholds = ntmCfg.Rotation.Thresholds
		}
	}
	if coordCfg.RotationUsageThreshold <= 0 &&
		thresholds.RestartIfTokensAbove <= 0 &&
		thresholds.RestartIfSessionHours <= 0 {
		return nil
	}
	// The checker decides eligibility itself and only uses the Rotator's
	// pending/confirm machinery and rotation path.

	ctxMonitor := ntmctx.NewContextMonitor(ntmctx.DefaultMonitorConfig())
	rotator := ntmctx.NewRotator(ntmctx.RotatorConfig{
		Monitor: ctxMonitor,
		Spawner: ntmctx.NewDefaultPaneSpawner(ntmCfg),
		Config:  rotCfg,
	})

	rc := &rotationChecker{
		session:     session,
		workDir:     workDir,
		threshold:   coordCfg.RotationUsageThreshold,
		autoConfirm: coordCfg.RotationAutoConfirm,
		// [rotation.thresholds] restart triggers ride the same enqueue/confirm
		// machinery (WS6-wire): tokens above restart_if_tokens_above or a
		// session older than restart_if_session_hours also trigger rotation.
		restartTokensAbove: thresholds.RestartIfTokensAbove,
		restartSessionAge:  time.Duration(thresholds.RestartIfSessionHours) * time.Hour,
		rotator:            rotator,
		ctxMonitor:         ctxMonitor,
		getPanes:           tmux.GetPanesContext,
		sessionCreated: func(ctx context.Context, session string) (time.Time, bool) {
			created, err := tmux.SessionCreatedAtContext(ctx, session)
			return created, err == nil
		},
		lastPaneRotatedAt: func(session, paneID, agentID string) (time.Time, bool) {
			records, err := ntmctx.NewRotationHistoryStore().ReadForSession(session)
			if err != nil {
				return time.Time{}, false
			}
			var latest time.Time
			for _, rec := range records {
				// An averted request kept the original conversation, so it
				// does not restart the pane's session age.
				if !rec.Success || rec.Averted {
					continue
				}
				if (agentID != "" && (rec.AgentID == agentID || rec.NewAgentID == agentID)) ||
					(paneID != "" && (rec.AgentID == paneID || rec.NewPaneID == paneID)) {
					if rec.Timestamp.After(latest) {
						latest = rec.Timestamp
					}
				}
			}
			return latest, !latest.IsZero()
		},
		processUsageContext: ntmctx.ProcessTranscriptUsage,
		// ctx carries the attribution budget, NTM's own deadline. tmux sees
		// its end as a cancellation: its process-wide circuit breaker counts
		// an expired deadline as a wedged server, so a fleet too large to
		// measure in time failed the probe in flight and, five ticks later,
		// refused every tmux command in the process.
		paneCwdContext: func(ctx context.Context, paneID string) (string, bool) {
			tmuxCtx, stop := alerts.DeadlineAsCancel(ctx)
			defer stop()
			cwd, err := tmux.DefaultClient.RunContext(tmuxCtx, "display-message", "-p", "-t", tmux.ExactTarget(paneID), "#{pane_current_path}")
			cwd = strings.TrimSpace(cwd)
			return cwd, err == nil && cwd != ""
		},
		capturePane: func(ctx context.Context, paneID string, _ int) (string, error) {
			tmuxCtx, stop := alerts.DeadlineAsCancel(ctx)
			defer stop()
			// A historical composer or sidebar in scrollback is not a live
			// readiness signal or a current native context measurement.
			return tmux.CapturePaneVisibleContext(tmuxCtx, paneID)
		},
		contextLimit:  models.LookupContextLimit,
		storedPending: ntmctx.GetPendingRotationByID,
		publish: func(record robot.ActuationRecord) {
			robot.GetAttentionFeed().PublishActuation(record)
		},
		publishForecast: func(event robot.AttentionEvent) {
			robot.GetAttentionFeed().Append(event)
		},
		now: time.Now,
	}
	rc.enqueue = func(agentID, paneID string, usagePct float64, triggers []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation {
		return rc.rotator.EnqueuePendingRotation(rc.session, agentID, paneID, usagePct, triggers, rc.workDir)
	}
	rc.confirm = func(ctx context.Context, agentID string) ntmctx.RotationResult {
		return rc.rotator.ConfirmRotationContext(ctx, agentID, ntmctx.ConfirmRotate, 0)
	}
	return rc
}

// runOnce executes one rotation check pass and returns the decisions made.
// Panes without an unambiguous transcript-sourced usage reading are ignored
// entirely (the fixed minimum-confidence gate). Below-threshold panes may
// publish advisory forecasts, but forecasts never trigger rotation.
func (rc *rotationChecker) runOnce(ctx context.Context) []rotationDecision {
	if rc == nil || (rc.threshold <= 0 && rc.restartTokensAbove <= 0 && rc.restartSessionAge <= 0) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	panes, err := rc.getPanes(ctx, rc.session)
	if err != nil {
		rc.reportContextForecasts(nil, nil)
		slog.Warn("context rotation check could not list panes",
			"session", rc.session, "error", err)
		return nil
	}

	usages := rc.resolvePaneTranscriptsContext(ctx, panes)
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	rc.reportContextForecasts(panes, usages)
	if len(usages) == 0 {
		return nil
	}

	// Deterministic order for logs and tests.
	ordered := make([]tmux.Pane, 0, len(panes))
	for _, pane := range panes {
		if _, ok := usages[pane.ID]; ok {
			ordered = append(ordered, pane)
		}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	var decisions []rotationDecision
	for _, pane := range ordered {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if decision, acted := rc.checkPane(ctx, pane, usages[pane.ID]); acted {
			decisions = append(decisions, decision)
		}
	}
	return decisions
}

// contextWindow admits only nonnegative native accounting with a reported
// positive window or a recognized registry model. The default display window
// is not evidence for a rotation or a forecast. Freshness remains a separate
// consumer policy: an idle, process-bound transcript may retain valid occupancy
// even when it is too old to establish a growth trend.
func (rc *rotationChecker) contextWindow(usage *ntmctx.TranscriptUsage) (int, bool) {
	if usage == nil || usage.WindowEstimated || usage.Tokens < 0 || usage.ContextWindow < 0 {
		return 0, false
	}
	if usage.ContextWindow > 0 {
		return usage.ContextWindow, true
	}
	if rc.contextLimit == nil {
		return 0, false
	}
	limit, known := rc.contextLimit(usage.Model)
	if !known || limit <= 0 {
		return 0, false
	}
	return limit, true
}

// checkPane evaluates one pane's transcript usage against the threshold and,
// when exceeded, runs the safety gates and enqueues/auto-confirms a rotation.
// The bool result reports whether a decision (enqueue/confirm/skip) was made.
func (rc *rotationChecker) checkPane(ctx context.Context, pane tmux.Pane, usage *ntmctx.TranscriptUsage) (rotationDecision, bool) {
	now := rc.now()

	// Native windows take precedence; unknown capacity cannot authorize
	// replacement, including the token-count and session-age triggers.
	limit, known := rc.contextWindow(usage)
	if !known {
		return rotationDecision{}, false
	}
	pct := float64(usage.Tokens) / float64(limit) * 100
	if pct > 100 {
		// An over-100% reading means the registry window for this model is
		// wrong; cap at the safe rotation-triggering ceiling.
		pct = 100
	}
	// Trigger evaluation: transcript usage percent is the primary trigger;
	// the [rotation.thresholds] restart knobs add two more (WS6-wire,
	// bd-ws6-config-truth-ienmd.1): absolute transcript tokens above
	// restart_if_tokens_above, and session age above
	// restart_if_session_hours. Each individual trigger is disabled at zero.
	//
	// Every trigger is evaluated and the request records each one that fired
	// with its threshold, so the rotator judges a compaction against all of
	// them rather than against context_rotation.rotate_threshold or only the
	// first. Recording only the first let a request raised by usage and by
	// session age be compacted, which can never reset the session's age.
	var triggers []ntmctx.RotationTriggerHit
	if rc.threshold > 0 && pct > rc.threshold {
		triggers = append(triggers, ntmctx.RotationTriggerHit{Trigger: ntmctx.RotationTriggerUsagePercent, Threshold: rc.threshold})
	}
	if rc.restartTokensAbove > 0 && float64(usage.Tokens) > rc.restartTokensAbove {
		triggers = append(triggers, ntmctx.RotationTriggerHit{Trigger: ntmctx.RotationTriggerTokensAbove, Threshold: rc.restartTokensAbove})
	}
	if rc.restartSessionAge > 0 && rc.sessionCreated != nil {
		if created, ok := rc.sessionCreated(ctx, rc.session); ok {
			ageStart := created
			if rotated := rc.effectivePaneRotatedAt(pane.ID, pane.Title); rotated.After(ageStart) {
				ageStart = rotated
			}
			if now.Sub(ageStart) > rc.restartSessionAge {
				triggers = append(triggers, ntmctx.RotationTriggerHit{Trigger: ntmctx.RotationTriggerSessionAge, Threshold: rc.restartSessionAge.Hours()})
			}
		}
	}
	if len(triggers) == 0 {
		return rotationDecision{}, false
	}
	triggerReason := string(triggers[0].Trigger)

	decision := rotationDecision{
		PaneID:        pane.ID,
		AgentID:       pane.Title,
		TriggerReason: triggerReason,
		Triggers:      triggers,
		UsagePct:      pct,
		Tokens:        usage.Tokens,
		Limit:         limit,
		Source:        rotationUsageSource(usage),
		Confidence:    ntmctx.TranscriptConfidence(usage.UpdatedAt, now),
	}
	if (pane.Type.Canonical() == agent.AgentTypeGemini || pane.Type.Canonical() == agent.AgentTypeAntigravity) &&
		(usage.UpdatedAt.IsZero() || usage.UpdatedAt.After(now) || decision.Confidence != "high") {
		// Metadata writes do not refresh an earlier accounting timestamp.
		decision.Action = "skipped"
		decision.SkipReason = "stale_transcript"
		rc.reportSkip(decision)
		return decision, true
	}

	if strings.TrimSpace(pane.Title) == "" {
		decision.Action = "skipped"
		decision.SkipReason = "missing_pane_title"
		rc.reportSkip(decision)
		return decision, true
	}

	// Recovery in another process may have completed a request cached by this
	// checker. Reconcile against the durable journal before honoring the cache,
	// retaining completed receipts and all other agents' pending requests.
	var cached *ntmctx.PendingRotation
	if rc.rotator != nil {
		cached = rc.rotator.GetPendingRotation(decision.AgentID)
	}
	if rc.storedPending != nil {
		stored, err := rc.storedPending(decision.AgentID)
		if ctx.Err() != nil {
			return rotationDecision{}, false
		}
		if err != nil {
			decision.Action = "skipped"
			decision.SkipReason = "pending_rotation_unavailable"
			rc.reportSkip(decision)
			return decision, true
		}
		if rc.rotator != nil && !rc.rotator.ReconcilePendingRotation(decision.AgentID, cached, stored) {
			// A local confirmation changed the cache during the read. Leave
			// that owner's state alone and observe it on the next cycle.
			return rotationDecision{}, false
		}
		if stored != nil {
			return rotationDecision{}, false
		}
	} else if cached != nil && !cached.IsExpired() {
		return rotationDecision{}, false
	}
	fsm := rc.lifecycle
	if fsm == nil {
		fsm = rotation.DefaultLifecycleCoordinator()
	}
	if fsm.IsActive(pane.ID) {
		if snap, ok := fsm.Snapshot(pane.ID); ok {
			slog.Info("context rotation skipped because pane lifecycle lease is held",
				"session", rc.session, "pane", pane.ID, "agent", decision.AgentID,
				"holder_kind", snap.Kind, "holder_owner", snap.OwnerID, "holder_state", string(snap.State))
		}
		decision.Action = "skipped"
		decision.SkipReason = "lifecycle_lease_held"
		rc.reportSkip(decision)
		return decision, true
	}

	// Fire-time safety gates on a FRESH capture. A pane we cannot observe is
	// a pane we must not rotate.
	captured, err := rc.capturePane(ctx, pane.ID, rotationCaptureLines)
	if ctx.Err() != nil {
		return rotationDecision{}, false
	}
	if err != nil {
		decision.Action = "skipped"
		decision.SkipReason = "capture_failed"
		rc.reportSkip(decision)
		return decision, true
	}
	if reason := rotationSafetySkipReason(captured, pane); reason != "" {
		decision.Action = "skipped"
		decision.SkipReason = reason
		rc.reportSkip(decision)
		return decision, true
	}
	if pane.Type.Canonical() == agent.AgentTypeOpencode && usage.Path == "" {
		// The sidebar can change between measurement and actuation after a
		// compaction or conversation switch. Require the freshly observed
		// native accounting to agree before replacing this conversation.
		fresh, ok := ntmctx.OpencodeStatusBarUsage(captured, 0, rc.now())
		if !ok || fresh.Tokens != usage.Tokens || fresh.ContextWindow != usage.ContextWindow {
			decision.Action = "skipped"
			decision.SkipReason = "context_usage_changed"
			rc.reportSkip(decision)
			return decision, true
		}
	}
	if pane.Type.Canonical() == agent.AgentTypeClaudeCode {
		// /clear, compaction, or a process restart can invalidate the reading
		// while the idle composer is being captured. Rebind before creating a
		// durable request, including token-count and session-age requests.
		probe, cancel := context.WithTimeout(ctx, rotationAttributionTimeout)
		fresh := rc.claudeUsage(probe, pane)
		cancel()
		if ctx.Err() != nil {
			return rotationDecision{}, false
		}
		if fresh == nil || fresh.Path != usage.Path || fresh.ProviderSessionID != usage.ProviderSessionID ||
			fresh.Tokens != usage.Tokens || fresh.Model != usage.Model || fresh.ContextWindow != usage.ContextWindow ||
			fresh.WindowEstimated != usage.WindowEstimated || !fresh.UpdatedAt.Equal(usage.UpdatedAt) {
			decision.Action = "skipped"
			decision.SkipReason = "context_usage_changed"
			rc.reportSkip(decision)
			return decision, true
		}
	}

	if pane.Type.Canonical() == agent.AgentTypeAntigravity {
		// A checkpoint or conversation switch between the first reading
		// and the idle composer invalidates the proposed rotation.
		probe, cancel := context.WithTimeout(ctx, rotationAttributionTimeout)
		fresh := rc.antigravityUsage(probe, pane)
		cancel()
		if fresh == nil || fresh.Path != usage.Path || fresh.ProviderSessionID != usage.ProviderSessionID ||
			fresh.Tokens != usage.Tokens || fresh.Model != usage.Model || fresh.ContextWindow != usage.ContextWindow ||
			!fresh.UpdatedAt.Equal(usage.UpdatedAt) || ntmctx.TranscriptConfidence(fresh.UpdatedAt, rc.now()) != "high" {
			decision.Action = "skipped"
			decision.SkipReason = "context_usage_changed"
			rc.reportSkip(decision)
			return decision, true
		}
	}

	// An idle composer can coincide with a claim, dispatch or cleanup in
	// progress. Defer before creating a durable request: a failed confirmation
	// would otherwise require an explicit retry even after delivery (#425).
	// The rotator rechecks ownership under the target lock at execution time.
	if pane.RotationToken != "" {
		decision.SkipReason = "rotation_fenced"
	} else if ledger, err := assignment.LoadStoreStrictReadOnly(rc.session); err != nil {
		decision.SkipReason = "assignment_ledger_unavailable"
	} else if _, err := ledger.PreflightPaneContinuation(pane.ID); err != nil {
		decision.SkipReason = "assignment_not_ready"
	}
	if ctx.Err() != nil {
		return rotationDecision{}, false
	}
	if decision.SkipReason != "" {
		decision.Action = "skipped"
		rc.reportSkip(decision)
		return decision, true
	}

	pending := rc.enqueue(decision.AgentID, pane.ID, pct, triggers)
	decision.Action = "enqueued"
	slog.Info("context rotation enqueued from transcript usage",
		"session", rc.session, "pane", pane.ID, "agent", decision.AgentID,
		"trigger", triggerReason, "triggers", rotationTriggerNames(triggers),
		"usage_percent", pct, "threshold", rc.threshold,
		"tokens", usage.Tokens, "limit", limit,
		"source", usage.Path, "confidence", decision.Confidence,
		"auto_confirm", rc.autoConfirm)
	rc.publishDecision(robot.ActuationRecord{
		Stage:          robot.ActuationStageRequest,
		Targets:        []string{decision.AgentID},
		Summary:        fmt.Sprintf("context rotation enqueued for %s: %s", decision.AgentID, rc.triggerSummary(decision)),
		ReasonCode:     "context_rotation_enqueued",
		MessagePreview: rotationEvidence(decision),
		Severity:       robot.SeverityInfo,
	})

	if !rc.autoConfirm || pending == nil {
		return decision, true
	}

	// Auto-confirm executes through the existing confirm path. The rotator's
	// monitor must know the agent so rotateAgent can resolve its state.
	if rc.ctxMonitor != nil {
		rc.ctxMonitor.RegisterAgent(decision.AgentID, pane.ID, usage.Model)
		rc.ctxMonitor.SetAgentType(decision.AgentID, string(pane.Type.Canonical()))
	}
	result := rc.confirm(ctx, decision.AgentID)
	if result.Success {
		decision.Action = "auto_confirmed"
		// Only a replacement restarts the pane's session-age clock. A
		// confirmation that compaction resolved (aborted, no new pane) kept
		// the same conversation and process: restarting the clock there
		// suppressed a due session_age trigger for another full period.
		if strings.TrimSpace(result.NewPaneID) != "" {
			rc.recordPaneRotation(pane.ID, decision.AgentID, result.NewPaneID, result.NewAgentID, rc.now())
		}
		slog.Info("context rotation auto-confirmed",
			"session", rc.session, "agent", decision.AgentID,
			"new_agent", result.NewAgentID, "new_pane", result.NewPaneID,
			"state", string(result.State))
	} else {
		decision.Action = "auto_confirm_failed"
		slog.Warn("context rotation auto-confirm failed",
			"session", rc.session, "agent", decision.AgentID,
			"state", string(result.State), "error", result.Error)
	}
	severity := robot.SeverityInfo
	resultWord := "completed"
	if !result.Success {
		severity = robot.SeverityWarning
		resultWord = "failed"
	}
	rc.publishDecision(robot.ActuationRecord{
		Stage:          robot.ActuationStageOutcome,
		Targets:        []string{decision.AgentID},
		Summary:        fmt.Sprintf("context rotation auto-confirm %s for %s (state=%s)", resultWord, decision.AgentID, result.State),
		ReasonCode:     "context_rotation_auto_confirm",
		MessagePreview: rotationEvidence(decision),
		Result:         resultWord,
		Error:          result.Error,
		Severity:       severity,
	})
	return decision, true
}

func (rc *rotationChecker) recordPaneRotation(oldPaneID, oldAgentID, newPaneID, newAgentID string, at time.Time) {
	if rc == nil || at.IsZero() {
		return
	}
	if rc.paneRotatedAt == nil {
		rc.paneRotatedAt = make(map[string]time.Time)
	}
	for _, key := range []string{oldPaneID, oldAgentID, newPaneID, newAgentID} {
		if strings.TrimSpace(key) != "" && at.After(rc.paneRotatedAt[key]) {
			rc.paneRotatedAt[key] = at
		}
	}
}

func (rc *rotationChecker) effectivePaneRotatedAt(paneID, agentID string) time.Time {
	var latest time.Time
	if rc.paneRotatedAt != nil {
		if t := rc.paneRotatedAt[paneID]; t.After(latest) {
			latest = t
		}
		if t := rc.paneRotatedAt[agentID]; t.After(latest) {
			latest = t
		}
	}
	if rc.lastPaneRotatedAt != nil {
		if t, ok := rc.lastPaneRotatedAt(rc.session, paneID, agentID); ok && t.After(latest) {
			latest = t
		}
	}
	return latest
}

// reportSkip logs and publishes a safety-gate (or observability) skip.
func (rc *rotationChecker) reportSkip(decision rotationDecision) {
	slog.Info("context rotation skipped by safety gate",
		"session", rc.session, "pane", decision.PaneID, "agent", decision.AgentID,
		"reason", decision.SkipReason,
		"usage_percent", decision.UsagePct, "threshold", rc.threshold,
		"tokens", decision.Tokens, "limit", decision.Limit,
		"source", decision.Source, "confidence", decision.Confidence)
	target := decision.AgentID
	if target == "" {
		target = decision.PaneID
	}
	rc.publishDecision(robot.ActuationRecord{
		Stage:          robot.ActuationStageOutcome,
		Targets:        []string{target},
		Summary:        fmt.Sprintf("context rotation for %s skipped: %s (%s)", target, decision.SkipReason, rc.triggerSummary(decision)),
		ReasonCode:     "context_rotation_safety_skip",
		MessagePreview: rotationEvidence(decision),
		Blocked:        true,
		Severity:       robot.SeverityInfo,
	})
}

// triggerSummary describes every trigger that fired for a decision.
func (rc *rotationChecker) triggerSummary(decision rotationDecision) string {
	parts := make([]string, 0, len(decision.Triggers))
	for _, hit := range decision.Triggers {
		switch hit.Trigger {
		case ntmctx.RotationTriggerTokensAbove:
			parts = append(parts, fmt.Sprintf("transcript tokens %d > threshold %.0f", decision.Tokens, hit.Threshold))
		case ntmctx.RotationTriggerSessionAge:
			parts = append(parts, fmt.Sprintf("session age > threshold %s", time.Duration(hit.Threshold*float64(time.Hour))))
		default:
			parts = append(parts, fmt.Sprintf("transcript usage %.1f%% > threshold %.1f%%", decision.UsagePct, hit.Threshold))
		}
	}
	return strings.Join(parts, "; ")
}

// rotationTriggerNames lists the triggers that fired, for logs.
func rotationTriggerNames(triggers []ntmctx.RotationTriggerHit) []string {
	names := make([]string, len(triggers))
	for i, hit := range triggers {
		names[i] = string(hit.Trigger)
	}
	return names
}

// publishDecision fills the shared actuation-record fields and publishes to
// the attention feed.
func (rc *rotationChecker) publishDecision(record robot.ActuationRecord) {
	if rc.publish == nil {
		return
	}
	record.Session = rc.session
	record.Action = "context_rotation"
	record.Source = "coordinator.rotation"
	record.Method = "transcript_usage"
	record.Actionability = robot.ActionabilityInteresting
	rc.publish(record)
}

// rotationEvidence renders the triggering evidence (tokens, limit, source
// path, confidence) for attention-feed consumers.
// rotationUsageSource names a usage reading's evidence: the transcript path,
// or "status_bar" for an agent-rendered gauge reading (which has no file).
func rotationUsageSource(usage *ntmctx.TranscriptUsage) string {
	if usage.Path == "" {
		return "status_bar"
	}
	return usage.Path
}

func rotationEvidence(d rotationDecision) string {
	return fmt.Sprintf("usage=%.1f%% tokens=%d limit=%d source=%s confidence=%s",
		d.UsagePct, d.Tokens, d.Limit, d.Source, d.Confidence)
}

// rotationSafetySkipReason applies the mandatory fire-time safety gates to a
// fresh capture and returns a non-empty machine-readable reason when the pane
// must not be rotated:
//
//  1. working            — the agent is mid-turn or owns running background jobs
//  2. rate_limited       — the pane shows rate-limit output
//  3. interactive_gate   — a login/trust/permission dialog is on screen
//  4. unsubmitted_input  — the composer holds typed-but-unsent text
//  5. queued_messages    — the TUI reports queued unsubmitted messages
//
// This gate admits only agent types with an authoritative live working
// detector; every other type is refused outright rather than typed into while
// its state is unknown. Context rotation itself reaches this gate for Claude
// Code, Codex, Gemini, Antigravity, Pi, Oh My Pi, and OpenCode panes.
// The mail nudge loop also uses the capture-based detectors for Grok Build.
func rotationSafetySkipReason(captured string, pane tmux.Pane) string {
	canonical := pane.Type.Canonical()
	if agent.BackgroundJobCount(captured, canonical, pane.Width) > 0 {
		return "working"
	}
	switch canonical {
	case agent.AgentTypeClaudeCode:
		if agent.ClaudeActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypeCodex:
		if agent.CodexActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypeGemini:
		// Unlike absence of a spinner, an observed empty live composer is
		// positive readiness evidence. Unknown or modal frames fail closed.
		switch agent.DetectGeminiTurn(captured) {
		case agent.GeminiTurnWorking:
			return "working"
		case agent.GeminiTurnRateLimited:
			return "rate_limited"
		case agent.GeminiTurnIdle:
		default:
			return "unknown_agent_state"
		}
	case agent.AgentTypeGrok:
		if agent.GrokActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypeOmp:
		// omp's composer-anchored detector (spinner+timer, Esc-hint line,
		// pending steering) is authoritative; composer inspection below
		// parses the same box for unsubmitted drafts.
		if agent.OmpActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypeAntigravity:
		if agent.AntigravityActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypeOpencode:
		if agent.OpencodeActivelyWorking(captured, pane.Width) {
			return "working"
		}
	case agent.AgentTypePi:
		if agent.ParsePiComposer(captured).Working {
			return "working"
		}
	default:
		return "unsupported_agent_type"
	}

	if ratelimit.DetectRateLimitForAgent(captured, string(canonical)).RateLimited {
		return "rate_limited"
	}

	if gate, found := agent.DetectInteractiveGate(captured, pane.Width); found {
		return "interactive_gate:" + gate
	}

	composer := tmux.InspectComposer(captured, canonical)
	switch canonical {
	case agent.AgentTypeOpencode, agent.AgentTypeAntigravity, agent.AgentTypePi:
		// Absence of a working marker is not readiness evidence. These
		// harnesses must positively expose their current composer, including
		// its native footer, before an unattended action can type into it.
		if !composer.MarkerVisible {
			return "unknown_agent_state"
		}
	}
	if composer.HoldsText {
		return "unsubmitted_input"
	}
	if canonical == agent.AgentTypePi && agent.ParsePiComposer(captured).CompletionRows > 0 {
		return "interactive_gate:completion_menu"
	}
	if composer.QueuedMessages {
		return "queued_messages"
	}

	return ""
}

// processTranscriptUsage reads only the session identified by this pane's
// local process tree. The same deadline and remote-host checks apply during
// initial attribution and the final check before creating a rotation request.
func (rc *rotationChecker) processTranscriptUsage(ctx context.Context, agentType string, panePID int) (*ntmctx.TranscriptUsage, bool) {
	if panePID <= 0 || ctx.Err() != nil || (tmux.DefaultClient != nil && tmux.DefaultClient.Remote != "") {
		return nil, false
	}
	var usage *ntmctx.TranscriptUsage
	var ok bool
	if rc.processUsage != nil {
		usage, ok = rc.processUsage(agentType, panePID)
	} else if rc.processUsageContext != nil {
		usage, ok = rc.processUsageContext(ctx, agentType, panePID)
	}
	return usage, ok && usage != nil && ctx.Err() == nil
}

// Antigravity has no workspace fallback. Only its running process can
// identify the conversation, and its provisional model budget cannot justify
// replacing it. A positive [models.context_limits] override supplies capacity.
func (rc *rotationChecker) antigravityUsage(ctx context.Context, pane tmux.Pane) *ntmctx.TranscriptUsage {
	usage, ok := rc.processTranscriptUsage(ctx, "antigravity", pane.PID)
	if !ok || usage.ProviderSessionID == "" || usage.Path == "" || usage.WindowEstimated {
		return nil
	}
	return usage
}

// claudeUsage admits only the running Claude process's own transcript.
// A unique managed pane cannot establish ownership of a shared project store:
// standalone sessions and other tmux servers can write there too.
func (rc *rotationChecker) claudeUsage(ctx context.Context, pane tmux.Pane) *ntmctx.TranscriptUsage {
	usage, ok := rc.processTranscriptUsage(ctx, "claude", pane.PID)
	if !ok || usage.Path == "" || usage.WindowEstimated {
		return nil
	}
	return usage
}

// resolvePaneTranscriptsContext correlates panes with their agent CLI's own
// session transcripts, returning usage keyed by pane ID. Claude requires a
// live per-process session binding and never uses workspace correlation. A
// missing binding or unavailable own transcript leaves the pane unmeasured.
//
// Other transcript providers use ntmctx.AttributePaneTranscripts, preferring
// exact process readings and allowing workspace fallback only with a complete,
// unambiguous server inventory.
//
// Oh My Pi panes are read from their own composer-border context gauge first
// (ntmctx.OmpStatusBarUsage, the same reading robot's snapshot and context
// views prefer): it is the agent's own live accounting and belongs to the
// captured pane by construction.
// OpenCode uses its visible context sidebar with a recognizable current
// composer. Missing/unknown native capacity never falls back to a guessed
// model window, another pane's transcript, or the scrollback estimator.
func (rc *rotationChecker) resolvePaneTranscriptsContext(ctx context.Context, panes []tmux.Pane) map[string]*ntmctx.TranscriptUsage {
	if ctx == nil {
		ctx = context.Background()
	}
	// The attribution budget is NTM's own, not a verdict on tmux: the
	// production tmux probes it bounds see its end as a cancellation (see
	// newRotationChecker and budgetedFleetPanes).
	ctx, cancel := context.WithTimeout(ctx, rotationAttributionTimeout)
	defer cancel()
	refs := make([]ntmctx.PaneTranscriptRef, 0, len(panes))
	gauges := make(map[string]*ntmctx.TranscriptUsage)
	remote := tmux.DefaultClient != nil && tmux.DefaultClient.Remote != ""
	for _, pane := range panes {
		if ctx.Err() != nil {
			break
		}
		if pane.Dead || pane.IsServicePane() {
			continue
		}
		var agentType string
		switch pane.Type.Canonical() {
		case agent.AgentTypeClaudeCode:
			if usage := rc.claudeUsage(ctx, pane); usage != nil {
				gauges[pane.ID] = usage
				// Preserve this target through fallback for other providers,
				// without exposing a PID or cwd for weaker attribution.
				refs = append(refs, ntmctx.PaneTranscriptRef{PaneID: pane.ID, AgentType: "claude"})
			}
			continue
		case agent.AgentTypeCodex:
			agentType = "codex"
		case agent.AgentTypeGemini:
			agentType = "gemini"
		case agent.AgentTypeAntigravity:
			if usage := rc.antigravityUsage(ctx, pane); usage != nil {
				gauges[pane.ID] = usage
			}
			continue
		case agent.AgentTypeOmp:
			// omp renders its own context accounting in the composer border.
			// That reading is attributed to this pane by construction, so it
			// needs no cwd correlation and survives the shared-directory swarm
			// layout that leaves transcripts ambiguous.
			if rc.capturePane != nil {
				if captured, err := rc.capturePane(ctx, pane.ID, rotationCaptureLines); err == nil {
					if usage, ok := ntmctx.OmpStatusBarUsage(captured, rc.now()); ok {
						gauges[pane.ID] = usage
					}
				}
			}
			agentType = "omp"
		case agent.AgentTypePi:
			// pi renders its own context accounting in the footer stats row
			// ("12.5%/200k") and also writes session transcripts under ~/.pi.
			// Prefer the pane-local gauge (surviving shared-directory swarms),
			// and fall back to server-scoped transcript correlation otherwise.
			if rc.capturePane != nil {
				if captured, err := rc.capturePane(ctx, pane.ID, rotationCaptureLines); err == nil {
					if usage, ok := ntmctx.PiStatusBarUsage(captured, rc.now()); ok {
						gauges[pane.ID] = usage
					}
				}
			}
			agentType = "pi"
		case agent.AgentTypeOpencode:
			if rc.capturePane != nil {
				if captured, err := rc.capturePane(ctx, pane.ID, rotationCaptureLines); err == nil &&
					tmux.InspectComposer(captured, agent.AgentTypeOpencode).MarkerVisible {
					if usage, ok := ntmctx.OpencodeStatusBarUsage(captured, 0, rc.now()); ok {
						gauges[pane.ID] = usage
						// Keep the target identity through server-scoped fallback
						// for other harnesses, without a PID/cwd to correlate.
						refs = append(refs, ntmctx.PaneTranscriptRef{PaneID: pane.ID, AgentType: "opencode"})
					}
				}
			}
			// OpenCode has no supported transcript source here. Never add its
			// workspace/process to correlation or borrow another harness's files.
			continue
		default:
			// Other agent CLIs have no known transcript locations; the fixed
			// transcript-only confidence gate excludes them.
			continue
		}
		if remote {
			continue // A captured gauge is remote evidence; local files/PIDs are not.
		}
		var cwd string
		if rc.paneCwdContext != nil {
			cwd, _ = rc.paneCwdContext(ctx, pane.ID)
		} else if rc.paneCwd != nil {
			cwd, _ = rc.paneCwd(pane.ID)
		}
		refs = append(refs, ntmctx.PaneTranscriptRef{PaneID: pane.ID, AgentType: agentType, PID: pane.PID, Cwd: cwd})
	}
	if ctx.Err() != nil {
		return gauges
	}
	processLookup := func(agentType string, panePID int) (*ntmctx.TranscriptUsage, bool) {
		return rc.processTranscriptUsage(ctx, agentType, panePID)
	}
	known := ntmctx.AttributePaneTranscripts(refs, gauges, processLookup, nil)
	if rc.transcriptUsage != nil {
		return ntmctx.AttributePaneTranscripts(refs, known, nil, func(agentType, cwd string) (*ntmctx.TranscriptUsage, bool) {
			if agentType == "claude" {
				return nil, false
			}
			return rc.transcriptUsage(agentType, cwd)
		})
	}
	return rc.resolveServerScopedTranscripts(ctx, refs, known)
}

// budgetedFleetPanes is the production server-wide pane inventory taken
// under an NTM budget: rotation attribution's, and lost-owner recovery's
// (verifyAssignmentOwnerLoss). ctx carries the budget; tmux sees its end as a
// cancellation, as the production cwd and capture probes do, and no listing
// is issued once it has ended.
func budgetedFleetPanes(ctx context.Context) (map[string][]tmux.Pane, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tmuxCtx, stop := alerts.DeadlineAsCancel(ctx)
	defer stop()
	return tmux.GetAllPanesContext(tmuxCtx)
}

// resolveServerScopedTranscripts adds only workspace readings proven unique in
// a complete, fresh server inventory. A different session shares the same native
// transcript store; a local-session count cannot prove ownership. Exact process
// readings and pane-local gauges survive an unavailable inventory, but never
// remove a peer from the ambiguity count. No other session's transcript is read.
// Claude is excluded: a tmux inventory cannot rule out unmanaged Claude
// processes sharing the same transcript store, so it cannot prove ownership.
func (rc *rotationChecker) resolveServerScopedTranscripts(ctx context.Context, targets []ntmctx.PaneTranscriptRef, known map[string]*ntmctx.TranscriptUsage) map[string]*ntmctx.TranscriptUsage {
	needed := make(map[string]bool)
	for _, target := range targets {
		if known[target.PaneID] == nil && agent.AgentType(target.AgentType).Canonical() != agent.AgentTypeClaudeCode {
			needed[target.AgentType] = true
		}
	}
	if len(needed) == 0 {
		return known
	}
	ctx, cancel := context.WithTimeout(ctx, rotationAttributionTimeout)
	defer cancel()
	list := rc.allPanes
	if list == nil {
		list = budgetedFleetPanes
	}
	inventory, err := list(ctx)
	if err != nil || ctx.Err() != nil {
		return known
	}
	physical := make(map[string]tmux.Pane)
	for _, panes := range inventory {
		for _, pane := range panes {
			previous, exists := physical[pane.ID]
			if exists &&
				(previous.PID != pane.PID || previous.Type.Canonical() != pane.Type.Canonical() || previous.Dead != pane.Dead || previous.Service != pane.Service) {
				return known // Conflicting observations are not a complete inventory.
			}
			if pane.ID == "" || (!exists && len(physical) >= 4096) || ctx.Err() != nil {
				return known
			}
			physical[pane.ID] = pane
		}
	}
	ids := make([]string, 0, len(physical))
	for id := range physical {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type scopeKey struct{ provider, cwd string }
	refs := make([]ntmctx.PaneTranscriptRef, 0, len(physical))
	uncertain := make(map[string]bool)
	eligible := make(map[scopeKey]string) // canonical group -> original target cwd
	targetByID := make(map[string]ntmctx.PaneTranscriptRef, len(targets))
	for _, target := range targets {
		targetByID[target.PaneID] = target
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return known
		}
		pane := physical[id]
		if pane.Dead || pane.IsServicePane() {
			continue
		}
		provider := ""
		switch pane.Type.Canonical() {
		case agent.AgentTypeCodex:
			provider = "codex"
		case agent.AgentTypeGemini:
			provider = "gemini"
		case agent.AgentTypeOmp:
			provider = "omp"
		case agent.AgentTypePi:
			provider = "pi"
		}
		if !needed[provider] {
			continue
		}
		var cwd string
		var ok bool
		if rc.paneCwdContext != nil {
			cwd, ok = rc.paneCwdContext(ctx, id)
		} else if rc.paneCwd != nil {
			cwd, ok = rc.paneCwd(id)
		}
		canonical, pathErr := filepath.EvalSymlinks(cwd)
		if !ok || !filepath.IsAbs(cwd) || pathErr != nil {
			uncertain[provider] = true // Unknown cwd may overlap any target of this type.
			continue
		}
		canonical = filepath.Clean(canonical)
		refs = append(refs, ntmctx.PaneTranscriptRef{PaneID: id, AgentType: provider, PID: pane.PID, Cwd: canonical})
		target, isTarget := targetByID[id]
		targetCwd, targetErr := filepath.EvalSymlinks(target.Cwd)
		if isTarget && target.PID == pane.PID && target.AgentType == provider && targetErr == nil && filepath.Clean(targetCwd) == canonical {
			eligible[scopeKey{provider, canonical}] = target.Cwd
		}
	}
	result := ntmctx.AttributePaneTranscripts(refs, known, nil, func(provider, cwd string) (*ntmctx.TranscriptUsage, bool) {
		original, ok := eligible[scopeKey{provider, cwd}]
		if !ok || uncertain[provider] || ctx.Err() != nil {
			return nil, false
		}
		return ntmctx.LatestAgentTranscriptUsage(provider, original, time.Time{})
	})
	if ctx.Err() != nil {
		return known
	}
	for id := range result {
		if _, isTarget := targetByID[id]; !isTarget {
			delete(result, id)
		}
	}
	return result
}
