// Package resilience provides auto-restart and recovery functionality for agents.
package resilience

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/health"
	"github.com/Dicklesworthstone/ntm/internal/notify"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Overridable hooks for tests.
// Protected by hooksMu for concurrent access from spawned goroutines.
var (
	hooksMu                  sync.RWMutex
	sendKeysFn               func(ctx context.Context, target, keys string, enter bool) error
	buildPaneCmdFn           = tmux.BuildPaneCommand
	prepareLaunchCommandFn   = PrepareLaunchCommand
	readPaneLaunchSpecFn     = tmux.ReadPaneLaunchSpecContext
	prepareAgentLaunchSpecFn = PrepareAgentLaunchSpecInPlace
	paneWorkingDirFn         = monitorPaneWorkingDirectory
	sleepFn                  = time.Sleep
	checkSessionFn           = health.CheckSession
	monitorSessionIdentityFn = monitorSessionIdentity
	displayMessageFn         = tmux.DisplayMessage
	// isChildAliveFn answers "is the agent in this pane still running" from
	// the pane's root PID: a living child of the shell, or a root process
	// that is itself the agent (ntm#359).
	isChildAliveFn = tmux.PaneAgentAlive
	// paneIdleShellFn gates restart keystrokes: the launch line is only typed
	// into a pane whose foreground is an idle interactive shell, never into a
	// live agent's composer or another running program (ntm#359).
	paneIdleShellFn = func(pane tmux.Pane) bool { return pane.IdleShell() }
	findPaneFn      = findPaneInSession
	// recordLifecycleEventFn appends agent_crash / agent_restart records to
	// the analytics event log (30-day retention). It is the durable record
	// of what this monitor saw: the webhook and attention-feed copies of the
	// same events reach subscribers or expire within the hour, so restart and
	// crash counts read later (--robot-metrics, ntm health, the dashboard)
	// come from here.
	recordLifecycleEventFn = events.Emit
)

// defaultResilienceSendKeys fences crash auto-restart delivery against
// concurrent pane respawn/retag races and routes commands exceeding tmux's
// typed-input limit through a private FIFO handoff when the pane PID is known.
func defaultResilienceSendKeys(ctx context.Context, pane tmux.Pane, target, keys string, enter bool) error {
	if pane.PID > 0 {
		guardedCtx := tmux.WithObservedPaneAgentType(ctx, pane)
		if len(keys) > tmux.MaxTypedLaunchCommandBytes {
			handoff, err := tmux.NewLaunchEnvironment(guardedCtx, nil)
			if err != nil {
				return err
			}
			defer handoff.Close()
			return handoff.SendIfCurrent(guardedCtx, target, keys, enter, pane.Type, pane.PID)
		}
		return tmux.DefaultClient.SendKeysForAgentIfCurrentContext(guardedCtx, target, keys, enter, pane.Type, pane.PID, true)
	}
	return tmux.SendKeysContext(ctx, target, keys, enter)
}

// recordAgentLifecycle durably records one crash or restart for a pane.
func (m *Monitor) recordAgentLifecycle(eventType events.EventType, data events.AgentLifecycleData) {
	hooksMu.RLock()
	record := recordLifecycleEventFn
	hooksMu.RUnlock()
	record(eventType, m.session, data)
}

// findPaneInSession returns the current pane identity, or nil if it has left.
// Restart key injection must be gated on this: pane IDs are only unique per
// tmux server lifetime, so after a server restart (or a session teardown and
// recreation under the same name) a remembered ID can point at a pane that
// now belongs to a different agent entirely.
func findPaneInSession(ctx context.Context, session, paneID string) (*tmux.Pane, error) {
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		return nil, err
	}
	for _, pane := range panes {
		if pane.ID == paneID {
			return &pane, nil
		}
	}
	return nil, nil
}

func monitorPaneWorkingDirectory(ctx context.Context, paneID string) (string, error) {
	out, err := tmux.DefaultClient.RunContext(ctx, "display-message", "-p", "-t", tmux.ExactTarget(paneID), "#{pane_current_path}")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(out, "\n"), nil
}

func validateRestartWorkingDirectory(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("saved launch requires an absolute pane working directory")
	}
	if _, err := tmux.SanitizePaneCommand(dir); err != nil {
		return fmt.Errorf("invalid pane working directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("inspect pane working directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("pane working directory is not a directory")
	}
	return nil
}

// AgentState tracks the state of an individual agent for restart purposes
type AgentState struct {
	PaneID                   string
	PaneIndex                int
	ShellPID                 int    // Shell PID from tmux #{pane_pid} — used for PID-based liveness checks
	AgentType                string // cc, cod, gmi
	Model                    string // Model variant (opus, sonnet, etc.)
	Command                  string // Original environment-free launch command
	LaunchBinding            *LaunchBinding
	RestartCount             int
	LastCrash                time.Time
	LastRestart              time.Time // When agent was last restarted
	Healthy                  bool
	Restarting               bool      // True while a restart goroutine is actively in flight
	NextRetryAt              time.Time // Earliest time to retry auto-restart after a transient failure/refusal
	ConsecutiveRestartErrors int       // Transient restart failures/refusals since last healthy/successful restart
	ConsecutiveFailures      int       // Consecutive health check failures (for text-based debounce)
	LastFailureReason        string    // Most recent failure reason (for logging)
	RateLimited              bool      // Currently rate limited
	LastRateLimitTime        time.Time // When rate limit was last detected
	WaitSeconds              int       // Suggested wait time from rate limit message
}

// Monitor watches agent health and handles auto-restart
type Monitor struct {
	session          string
	projectDir       string
	cfg              *config.Config
	notifier         *notify.Notifier
	rateLimitTracker *ratelimit.RateLimitTracker

	autoRestart bool // Whether to automatically restart crashed agents

	lifecycleMu sync.Mutex
	mu          sync.RWMutex
	agents      map[string]*AgentState // keyed by pane ID
	// retired holds pane IDs the monitor has deliberately stopped watching
	// because the pane is verifiably gone from the session. The manifest on
	// disk still lists them — nothing prunes it — so without this, manifest
	// reconciliation would re-adopt a retired pane every tick and the monitor
	// would retry a pane that will never come back, forever.
	retired map[string]struct{}
	cancel  context.CancelFunc
	done    chan struct{}
	wg      sync.WaitGroup // Waits for background tasks on shutdown
}

// NewMonitor creates a new resilience monitor for a session
func NewMonitor(session, projectDir string, cfg *config.Config, autoRestart bool) *Monitor {
	var notifier *notify.Notifier
	if cfg.Notifications.Enabled {
		notifier = notify.NewWithRedaction(cfg.Notifications, cfg.Redaction.ToRedactionLibConfig())
	}

	var tracker *ratelimit.RateLimitTracker
	if cfg.Resilience.RateLimit.Detect {
		tracker = ratelimit.NewRateLimitTracker(projectDir)
		if err := tracker.LoadFromDir(projectDir); err != nil {
			log.Printf("[resilience] Warning: failed to load rate limit history: %v", err)
		}
	}

	return &Monitor{
		session:          session,
		projectDir:       projectDir,
		cfg:              cfg,
		notifier:         notifier,
		rateLimitTracker: tracker,
		autoRestart:      autoRestart,
		agents:           make(map[string]*AgentState),
	}
}

// RegisterAgentWithBinding registers an agent together with its persisted,
// provider-scoped launch affinity. shellPID is the tmux pane's shell PID for
// PID-based liveness checking (0 when unknown).
func (m *Monitor) RegisterAgentWithBinding(
	paneID string,
	paneIndex int,
	shellPID int,
	agentType, model, command string,
	binding *LaunchBinding,
) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.agents[paneID] = newAgentState(paneID, paneIndex, shellPID, agentType, model, command, binding)
}

// newAgentState builds the freshly-registered state for one pane. Shared by
// explicit registration and manifest reconciliation so the two cannot drift.
func newAgentState(
	paneID string,
	paneIndex int,
	shellPID int,
	agentType, model, command string,
	binding *LaunchBinding,
) *AgentState {
	return &AgentState{
		PaneID:        paneID,
		PaneIndex:     paneIndex,
		ShellPID:      shellPID,
		AgentType:     agentType,
		Model:         model,
		Command:       command,
		LaunchBinding: CloneLaunchBinding(binding),
		Healthy:       true,
	}
}

// reconcileFromManifest adopts agents that joined the session after this
// monitor process started.
//
// The monitored set is populated exactly once, externally, at process start
// (internal/cli/monitor.go registers manifest.Agents and nothing re-reads the
// manifest afterwards). `ntm add` appends the new agent to that manifest but
// has no way to reach the running monitor — there is no signal handler, no
// file watch, no reload — so a pane added to a live session was never
// health-checked and never auto-restarted, silently and permanently, until
// someone restarted the monitor by hand. That defeated the auto-restart
// guarantee for the whole session with nothing surfaced to the operator.
//
// Only panes the monitor does not already know are adopted. Re-registering a
// known pane would reset RestartCount/ConsecutiveFailures and quietly defeat
// the crash-threshold and max-restarts accounting. Departures are deliberately
// not reaped here: a pane missing from the manifest may still be alive, and
// dropping it would stop watching a running agent.
func (m *Monitor) reconcileFromManifest() {
	manifest, err := LoadManifest(m.session)
	if err != nil || manifest == nil {
		// Best effort: a missing or unreadable manifest must never stop the
		// health checks for the agents already being watched.
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, agent := range manifest.Agents {
		if agent.PaneID == "" {
			continue
		}
		if _, known := m.agents[agent.PaneID]; known {
			continue
		}
		if _, gone := m.retired[agent.PaneID]; gone {
			// Verified absent from the session and retired on purpose. The
			// manifest still lists it, so re-adopting here would resurrect the
			// binding every tick and defeat the retirement.
			continue
		}
		m.agents[agent.PaneID] = newAgentState(
			agent.PaneID, agent.PaneIndex, 0, agent.Type, agent.Model, agent.Command, agent.LaunchBinding,
		)
		log.Printf("[resilience] Adopted agent added after monitor start: pane=%s type=%s",
			agent.PaneID, agent.Type)
	}
}

// Start begins monitoring agent health in the background.
func (m *Monitor) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	childCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		cancel()
		return
	}

	m.cancel = cancel
	m.done = done
	m.mu.Unlock()

	go m.monitorLoop(childCtx, done)
}

// Stop stops the monitor gracefully.
// Safe to call even if Start() was never called.
func (m *Monitor) Stop() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	m.mu.Lock()
	cancel := m.cancel
	done := m.done
	m.cancel = nil
	m.done = nil
	m.mu.Unlock()

	if cancel == nil {
		return
	}

	cancel()
	<-done
	m.wg.Wait()

	// Every async notification has finished; release the notifier's idle
	// keep-alive connections (the client stays usable if Start runs again).
	if m.notifier != nil {
		_ = m.notifier.Close()
	}
}

// monitorLoop is the main health check loop
func (m *Monitor) monitorLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	m.mu.RLock()
	healthCheckSeconds := m.cfg.Resilience.HealthCheckSeconds
	m.mu.RUnlock()

	checkInterval := time.Duration(healthCheckSeconds) * time.Second
	if checkInterval < time.Second {
		checkInterval = 10 * time.Second // Minimum 10 seconds
	}

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Pick up agents added to this session since startup before
			// checking health, so a pane from `ntm add` is watched on the
			// very first tick after it appears.
			m.reconcileFromManifest()
			m.checkHealth(ctx)
		}
	}
}

// monitorSessionIdentity binds retirement receipts to the current tmux server
// and session generation when the manifest recorded that identity.
func monitorSessionIdentity(ctx context.Context, session string) (string, error) {
	identity, err := tmux.DefaultClient.RunContext(ctx, "display-message", "-p", "-t", tmux.SessionPaneTarget(session), "#{pid}:#{session_id}:#{session_created}")
	return strings.TrimSpace(identity), err
}

// observedPaneReplacement requires explicit transfer intent and a fresh
// observation of the exact successor process. Mere absence from the manifest
// never retires a monitored pane. An unhealthy successor still owns the role:
// its own health check reports that failure instead of blaming its predecessor.
func observedPaneReplacement(manifest *SpawnManifest, previous *AgentState, panes map[string]*health.AgentHealth, sessionIdentity string) bool {
	if manifest == nil {
		return false
	}
	receipt, ok := manifest.PaneReplacements[previous.PaneID]
	if !ok || receipt.PaneID == "" || receipt.PaneID == previous.PaneID || receipt.ShellPID <= 0 {
		return false
	}
	if receipt.SessionIdentity != manifest.SessionIdentity || (receipt.SessionIdentity != "" && receipt.SessionIdentity != sessionIdentity) {
		return false
	}
	var current *AgentConfig
	for i := range manifest.Agents {
		if manifest.Agents[i].PaneID == previous.PaneID {
			return false
		}
		if manifest.Agents[i].PaneID == receipt.PaneID {
			if current != nil {
				return false
			}
			current = &manifest.Agents[i]
		}
	}
	observed := panes[receipt.PaneID]
	if current == nil || observed == nil || observed.ObservationFreshness != status.FreshnessFresh || observed.ShellPID != receipt.ShellPID {
		return false
	}
	provider := agent.AgentType(previous.AgentType).Canonical()
	return provider != "" && agent.AgentType(current.Type).Canonical() == provider && agent.AgentType(observed.AgentType).Canonical() == provider
}

// observedPaneRemoval reports whether ntm removed the missing pane on purpose
// (#398). The receipt must belong to the current manifest and tmux server
// incarnation, and the pane must not have a restart record again; anything
// else keeps the crash report.
func observedPaneRemoval(manifest *SpawnManifest, previous *AgentState, sessionIdentity string) bool {
	if manifest == nil || previous == nil {
		return false
	}
	receipt, ok := manifest.PaneRemovals[previous.PaneID]
	if !ok {
		return false
	}
	if receipt.SessionIdentity != manifest.SessionIdentity || (receipt.SessionIdentity != "" && receipt.SessionIdentity != sessionIdentity) {
		return false
	}
	for i := range manifest.Agents {
		if manifest.Agents[i].PaneID == previous.PaneID {
			return false
		}
	}
	return true
}

// checkHealth performs a health check on all monitored agents
func (m *Monitor) checkHealth(ctx context.Context) {
	// Snapshot hooks under lock for thread-safe access
	hooksMu.RLock()
	checkFn := checkSessionFn
	isAliveFn := isChildAliveFn
	identityFn := monitorSessionIdentityFn
	hooksMu.RUnlock()

	m.mu.RLock()
	session := m.session
	m.mu.RUnlock()

	// Get health status for the session WITHOUT holding the monitor lock (slow IO)
	sessionHealth, err := checkFn(ctx, session)
	if err != nil {
		log.Printf("[resilience] health check failed: %v", err)
		return
	}

	// Read after observing health: a rotation can commit its ownership
	// transfer during the health scan, after the earlier reconciliation.
	manifest, _ := LoadManifest(session)
	var sessionIdentity string
	if manifest != nil && (len(manifest.PaneReplacements) > 0 || len(manifest.PaneRemovals) > 0) && manifest.SessionIdentity != "" {
		if identity, err := identityFn(ctx, session); err == nil {
			sessionIdentity = identity
		}
	}

	type crashEvent struct {
		agent  AgentState
		reason string
	}
	type rateLimitEvent struct {
		agent       AgentState
		waitSeconds int
	}
	type rateLimitClearEvent struct {
		agent AgentState
	}

	var crashes []crashEvent
	var retries []AgentState
	var rateLimits []rateLimitEvent
	var rateLimitClears []rateLimitClearEvent
	now := time.Now()

	m.mu.Lock()
	// Build a map of pane health by pane ID
	healthByPaneID := make(map[string]*health.AgentHealth)
	for i := range sessionHealth.Agents {
		agent := &sessionHealth.Agents[i]
		healthByPaneID[agent.PaneID] = agent
	}

	// Check each monitored agent
	for paneID, agentState := range m.agents {
		agentHealth, exists := healthByPaneID[paneID]

		if !exists {
			replaced := observedPaneReplacement(manifest, agentState, healthByPaneID, sessionIdentity)
			if replaced || observedPaneRemoval(manifest, agentState, sessionIdentity) {
				delete(m.agents, paneID)
				if m.retired == nil {
					m.retired = make(map[string]struct{})
				}
				m.retired[paneID] = struct{}{}
				if replaced {
					log.Printf("[resilience] Retired intentionally replaced pane %s", paneID)
				} else {
					log.Printf("[resilience] Retired intentionally removed pane %s", paneID)
				}
				continue
			}
			// A successful health check includes every topology row, even
			// when another pane's output capture is unavailable. Preserve
			// real disappearance alerts for those incomplete captures.
			if agentState.Healthy {
				agentState.Healthy = false
				agentState.LastCrash = time.Now()
				crashes = append(crashes, crashEvent{*agentState, "Pane no longer exists"})
			}
			continue
		}

		// Public pane indices can change after layout edits or replacement.
		// Refresh before copying state into events, but preserve the original
		// ShellPID used by restartAgent to reject a changed incarnation.
		if agentHealth.Pane >= 0 {
			agentState.PaneIndex = agentHealth.Pane
		}

		// A missing or stale capture still identifies a topology row. Its zero
		// values cannot clear an account cooldown or cancel a pending restart.
		// pane_dead comes directly from tmux and survives an unreadable screen.
		if !agentHealth.PaneDead {
			if agentHealth.Status == health.StatusUnknown || (agentHealth.ObservationFreshness != "" && agentHealth.ObservationFreshness != status.FreshnessFresh) {
				continue
			}
			if m.cfg.Resilience.RateLimit.Detect && agentHealth.RateLimited {
				if !agentState.RateLimited {
					agentState.RateLimited = true
					agentState.LastRateLimitTime = now
					agentState.WaitSeconds = agentHealth.WaitSeconds
					rateLimits = append(rateLimits, rateLimitEvent{*agentState, agentHealth.WaitSeconds})
				}
			} else if agentState.RateLimited {
				agentState.RateLimited = false
				agentState.WaitSeconds = 0
				rateLimitClears = append(rateLimitClears, rateLimitClearEvent{*agentState})
			}
		}

		if agentHealth.PaneDead || agentHealth.Status == health.StatusError ||
			agentHealth.ProcessStatus == health.ProcessExited {

			// Single PID liveness check — store result to avoid TOCTOU race.
			// The same pidAlive/pidKnown values drive both the guard and debounce.
			var pidAlive, pidKnown bool
			shellPID := agentHealth.ShellPID
			if shellPID <= 0 {
				shellPID = agentState.ShellPID
			}
			switch {
			case agentHealth.PaneDead:
				// tmux says the pane's process exited. Its remembered PID
				// may have been reused by an unrelated process, which the
				// liveness probe would mistake for a running agent.
				pidKnown = true
			case shellPID > 0:
				pidAlive = isAliveFn(shellPID)
				pidKnown = true
			}

			// PID-alive guard: agent process is actually running,
			// skip crash handling regardless of what text patterns say.
			if pidKnown && pidAlive {
				agentState.ConsecutiveFailures = 0
				log.Printf("[resilience] Agent %s: health check says unhealthy but the agent process under pane PID %d is alive — skipping crash handling (false positive avoided)",
					agentState.PaneID, shellPID)
				continue
			}

			if agentState.Healthy {
				// Ignore transient errors during startup grace period
				if !agentState.LastRestart.IsZero() && time.Since(agentState.LastRestart) < 5*time.Second {
					continue
				}

				// SAFETY: Activity is a text/timestamp heuristic and may be stale.
				// It may suppress an untrusted text-only crash signal when PID
				// liveness is unavailable, but it must never override a known-dead
				// child PID. Known-alive PIDs returned at the guard above.
				if !pidKnown && agentHealth.Activity == health.ActivityActive {
					log.Printf("[resilience] Agent %s reports error/exit but activity is active — skipping crash handler (IsWorking guard)", agentState.PaneID)
					continue
				}

				reason := "Agent unhealthy"
				if agentHealth.PaneDead {
					reason = "tmux reports that the pane process exited"
				} else if len(agentHealth.Issues) > 0 {
					reason = agentHealth.Issues[0].Message
				}
				agentState.LastFailureReason = reason

				// Debounce: PID-dead is authoritative (instant restart),
				// text-based fallback requires consecutive failures.
				threshold := m.cfg.Resilience.CrashThreshold
				if threshold <= 0 {
					threshold = 3
				}

				if pidKnown && !pidAlive {
					// PID authoritatively dead — skip debounce, restart immediately
					agentState.ConsecutiveFailures = threshold
				} else {
					// PID unavailable — text-based fallback, increment debounce
					agentState.ConsecutiveFailures++
					log.Printf("[resilience] Agent %s: text-based failure %d/%d — %s",
						agentState.PaneID, agentState.ConsecutiveFailures, threshold, reason)
				}

				if agentState.ConsecutiveFailures >= threshold {
					agentState.Healthy = false
					agentState.LastCrash = now
					agentState.ConsecutiveFailures = 0
					agentState.NextRetryAt = time.Time{}
					crashes = append(crashes, crashEvent{*agentState, reason})
				}
			} else if !agentState.Restarting && m.autoRestart &&
				agentState.RestartCount < m.cfg.Resilience.MaxRestarts &&
				!agentState.NextRetryAt.IsZero() && !now.Before(agentState.NextRetryAt) {
				agentState.Restarting = true
				agentState.NextRetryAt = time.Time{}
				retries = append(retries, *agentState)
			}
		} else {
			// Agent is healthy again
			agentState.ConsecutiveFailures = 0
			agentState.Healthy = true
			agentState.NextRetryAt = time.Time{}
			agentState.ConsecutiveRestartErrors = 0
		}
	}
	m.mu.Unlock()

	// Process events outside the lock to prevent deadlocks with the event bus
	for i := range rateLimitClears {
		m.handleRateLimitCleared(&rateLimitClears[i].agent)
	}
	for i := range rateLimits {
		m.handleRateLimit(&rateLimits[i].agent, rateLimits[i].waitSeconds)
	}
	for i := range crashes {
		m.handleCrash(ctx, &crashes[i].agent, crashes[i].reason)
	}
	for i := range retries {
		retryAgent := retries[i]
		m.wg.Add(1)
		go func(a AgentState) {
			defer m.wg.Done()
			m.restartAgent(ctx, &a)
		}(retryAgent)
	}
}

// handleRateLimit processes a detected rate limit event
func (m *Monitor) handleRateLimit(agentState *AgentState, waitSeconds int) {
	agentState.RateLimited = true
	agentState.LastRateLimitTime = time.Now()
	agentState.WaitSeconds = waitSeconds

	log.Printf("[resilience] Agent %s (pane %d, type %s) hit rate limit (wait %ds)",
		agentState.PaneID, agentState.PaneIndex, agentState.AgentType, waitSeconds)

	events.DefaultEmitter().Emit(events.NewWebhookEvent(
		events.WebhookAgentRateLimit,
		m.session,
		agentState.PaneID,
		agentState.AgentType,
		fmt.Sprintf("Agent %s hit rate limit (wait %ds)", agentState.AgentType, waitSeconds),
		map[string]string{
			"project_dir":  m.projectDir,
			"pane_index":   fmt.Sprintf("%d", agentState.PaneIndex),
			"wait_seconds": fmt.Sprintf("%d", waitSeconds),
		},
	))

	m.recordRateLimitHit(agentState.AgentType, waitSeconds)

	// Snapshot values for async operations
	session := m.session
	paneID := agentState.PaneID
	paneIndex := agentState.PaneIndex
	agentType := agentState.AgentType
	notifyEnabled := m.cfg.Resilience.RateLimit.Notify
	rotateConfig := m.cfg.Rotation

	// Run notifications and rotation triggers asynchronously
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// Send rate limit notification if enabled
		if notifyEnabled && m.notifier != nil {
			event := notify.NewRateLimitEvent(session, paneID, agentType, waitSeconds)
			if err := m.notifier.Notify(event); err != nil {
				log.Printf("[resilience] notification error: %v", err)
			}
		}

		// Trigger rotation assistance if enabled
		if rotateConfig.Enabled && rotateConfig.AutoTrigger {
			m.triggerRotationAssistance(session, paneID, paneIndex, agentType, rotateConfig)
		}
	}()
}

func (m *Monitor) handleRateLimitCleared(agentState *AgentState) {
	m.recordRateLimitSuccess(agentState.AgentType)
	log.Printf("[resilience] Agent %s rate limit cleared", agentState.PaneID)
}

func (m *Monitor) getOrCreateRateLimitTracker() *ratelimit.RateLimitTracker {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rateLimitTracker != nil {
		return m.rateLimitTracker
	}
	if !m.cfg.Resilience.RateLimit.Detect {
		return nil
	}
	tracker := ratelimit.NewRateLimitTracker(m.projectDir)
	if err := tracker.LoadFromDir(m.projectDir); err != nil {
		log.Printf("[resilience] Warning: failed to load rate limit history: %v", err)
	}
	m.rateLimitTracker = tracker
	return tracker
}

func (m *Monitor) ensureRateLimitTracker() *ratelimit.RateLimitTracker {
	return m.getOrCreateRateLimitTracker()
}

func (m *Monitor) recordRateLimitHit(agentType string, waitSeconds int) {
	tracker := m.ensureRateLimitTracker()
	if tracker == nil {
		return
	}
	provider := ratelimit.NormalizeProvider(agentType)
	tracker.RecordRateLimitWithCooldown(provider, "send", waitSeconds)

	// Persist asynchronously
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		if err := tracker.SaveToDir(m.projectDir); err != nil {
			log.Printf("[resilience] Warning: failed to persist rate limit history: %v", err)
		}
	}()
}

func (m *Monitor) recordRateLimitSuccess(agentType string) {
	tracker := m.ensureRateLimitTracker()
	if tracker == nil {
		return
	}
	provider := ratelimit.NormalizeProvider(agentType)
	tracker.RecordSuccess(provider)

	// Persist asynchronously
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		if err := tracker.SaveToDir(m.projectDir); err != nil {
			log.Printf("[resilience] Warning: failed to persist rate limit history: %v", err)
		}
	}()
}

// triggerRotationAssistance sends a notification with rotation command or auto-initiates rotation
func (m *Monitor) triggerRotationAssistance(session, paneID string, paneIndex int, agentType string, rotateConfig config.RotationConfig) {
	selector, err := tmux.ParsePaneSelector(paneID)
	if err != nil || selector.Kind != tmux.PaneSelectorID {
		log.Printf("[resilience] Cannot suggest rotation without a physical pane identity")
		return
	}
	rotateCmd := fmt.Sprintf("ntm rotate %s --pane=%s", session, selector.PaneID)

	log.Printf("[resilience] Suggesting rotation: %s", rotateCmd)

	events.DefaultEmitter().Emit(events.NewWebhookEvent(
		events.WebhookRotationNeeded,
		session,
		selector.PaneID,
		agentType,
		"Rotation recommended",
		map[string]string{
			"project_dir":   m.projectDir,
			"rotate_cmd":    rotateCmd,
			"pane_index":    fmt.Sprintf("%d", paneIndex),
			"agent_type":    agentType,
			"auto_trigger":  fmt.Sprintf("%t", rotateConfig.AutoTrigger),
			"auto_initiate": fmt.Sprintf("%t", rotateConfig.AutoInitiate),
		},
	))

	// Send rotation notification with command
	if m.notifier != nil {
		event := notify.NewRotationNeededEvent(session, paneIndex, agentType, rotateCmd)
		if err := m.notifier.Notify(event); err != nil {
			log.Printf("[resilience] notification error: %v", err)
		}
	}

	// Also display tmux message if in a tmux session
	if session != "" {
		msg := fmt.Sprintf("⚠️ Rate limit! Run: %s", rotateCmd)
		displayTmuxMessage(session, msg)
	}

	// Auto-initiate rotation if configured (aggressive mode)
	if rotateConfig.AutoInitiate {
		log.Printf("[resilience] Auto-rotation configured but currently requires user interaction. Use command: %s", rotateCmd)
		// Note: Auto-initiate is disabled in this implementation because
		// rotation requires user interaction (browser account switch).
		// Instead, we just provide the notification with command.
	}
}

// displayTmuxMessage shows a message in the tmux session
func displayTmuxMessage(session, msg string) {
	// Snapshot the function under lock for thread-safe access from spawned goroutines
	hooksMu.RLock()
	fn := displayMessageFn
	hooksMu.RUnlock()

	// tmux display-message shows a message in the status line for 10 seconds
	if err := fn(session, msg, 10000); err != nil {
		log.Printf("[resilience] tmux display-message failed: %v", err)
	}
}

// handleCrash processes a detected agent crash
func (m *Monitor) handleCrash(ctx context.Context, agent *AgentState, reason string) {
	agent.Healthy = false
	agent.LastCrash = time.Now()

	log.Printf("[resilience] Agent %s (pane %d, type %s) crashed: %s",
		agent.PaneID, agent.PaneIndex, agent.AgentType, reason)

	events.DefaultEmitter().Emit(events.NewWebhookEvent(
		events.WebhookAgentCrashed,
		m.session,
		agent.PaneID,
		agent.AgentType,
		fmt.Sprintf("Agent %s crashed: %s", agent.AgentType, reason),
		map[string]string{
			"project_dir": m.projectDir,
			"pane_index":  fmt.Sprintf("%d", agent.PaneIndex),
			"reason":      reason,
		},
	))
	m.recordAgentLifecycle(events.EventAgentCrash, events.AgentLifecycleData{
		PaneID:    agent.PaneID,
		PaneIndex: agent.PaneIndex,
		AgentType: agent.AgentType,
		Reason:    reason,
	})

	// Snapshot values for async operations
	session := m.session
	paneID := agent.PaneID
	agentType := agent.AgentType
	notifyCrash := m.cfg.Resilience.NotifyOnCrash
	notifyMax := m.cfg.Resilience.NotifyOnMaxRestarts
	maxRestarts := m.cfg.Resilience.MaxRestarts
	currentRestarts := agent.RestartCount

	// Run notifications asynchronously
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// Send crash notification if enabled
		if notifyCrash && m.notifier != nil {
			event := notify.NewAgentCrashedEvent(session, paneID, agentType)
			event.Message = fmt.Sprintf("Agent %s crashed: %s", agentType, reason)
			if err := m.notifier.Notify(event); err != nil {
				log.Printf("[resilience] notification error: %v", err)
			}
		}

		// Send max restarts notification if limit reached
		if currentRestarts >= maxRestarts && notifyMax && m.notifier != nil {
			event := notify.Event{
				Type:    notify.EventAgentError,
				Session: session,
				Pane:    paneID,
				Agent:   agentType,
				Message: fmt.Sprintf("Agent %s exceeded max restart attempts (%d)",
					agentType, maxRestarts),
			}
			if err := m.notifier.Notify(event); err != nil {
				log.Printf("[resilience] notification error: %v", err)
			}
		}
	}()

	if currentRestarts >= maxRestarts {
		events.DefaultEmitter().Emit(events.NewWebhookEvent(
			events.WebhookAgentError,
			m.session,
			agent.PaneID,
			agent.AgentType,
			fmt.Sprintf("Agent %s exceeded max restart attempts (%d)", agent.AgentType, maxRestarts),
			map[string]string{
				"project_dir":     m.projectDir,
				"pane_index":      fmt.Sprintf("%d", agent.PaneIndex),
				"restart_count":   fmt.Sprintf("%d", currentRestarts),
				"max_restarts":    fmt.Sprintf("%d", maxRestarts),
				"crash_reason":    reason,
				"auto_restart":    fmt.Sprintf("%t", m.autoRestart),
				"notify_on_crash": fmt.Sprintf("%t", notifyCrash),
			},
		))
	}

	// Offer manual respawn if auto-restart is disabled or max restarts reached
	if !m.autoRestart || agent.RestartCount >= m.cfg.Resilience.MaxRestarts {
		m.suggestManualRespawn(agent)
	}

	// Attempt restart if enabled and under the limit
	if m.autoRestart && agent.RestartCount < m.cfg.Resilience.MaxRestarts {
		if err := validateAutomatedMonitorRestart(agent.AgentType); err != nil {
			log.Printf("[resilience] Refusing to auto-restart agent %s (type %s): %v", agent.PaneID, agent.AgentType, err)
			return
		}
		m.mu.Lock()
		a := m.agents[agent.PaneID]
		if a == nil || a.Restarting {
			m.mu.Unlock()
			return
		}
		a.Restarting = true
		m.mu.Unlock()
		// Schedule restart
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.restartAgent(ctx, agent)
		}()
	} else {
		if !m.autoRestart {
			log.Printf("[resilience] Auto-restart disabled. Agent %s stopped.", agent.PaneID)
		} else {
			log.Printf("[resilience] Agent %s exceeded max restarts (%d), not restarting",
				agent.PaneID, m.cfg.Resilience.MaxRestarts)
		}
	}
}

func (m *Monitor) suggestManualRespawn(agent *AgentState) {
	if m.session == "" {
		return
	}
	selector, err := tmux.ParsePaneSelector(agent.PaneID)
	if err != nil || selector.Kind != tmux.PaneSelectorID {
		log.Printf("[resilience] Cannot suggest respawn without a physical pane identity")
		return
	}
	respawnCmd := fmt.Sprintf("ntm respawn %s --panes=%s", m.session, selector.PaneID)
	log.Printf("[resilience] Suggest manual respawn for %s: %s", agent.PaneID, respawnCmd)
	displayTmuxMessage(m.session, fmt.Sprintf("⚠️ Agent crashed (pane %d). Run: %s", agent.PaneIndex, respawnCmd))
}

func validateAutomatedMonitorRestart(agentType string) error {
	if err := agent.AgentType(agentType).ValidateAutomatedRelaunch(); err != nil {
		return fmt.Errorf("agent type %s does not support resilience auto-restart: %w", agent.AgentType(agentType).Canonical(), err)
	}
	return nil
}

// restartAgent restarts a crashed agent after the configured delay
func (m *Monitor) restartAgent(ctx context.Context, agent *AgentState) {
	var (
		currentAgent     *AgentState
		restarted        bool
		recovered        bool
		permanentRefusal bool
	)
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		a := m.agents[agent.PaneID]
		if a == nil || (currentAgent != nil && a != currentAgent) {
			return
		}
		a.Restarting = false
		if restarted || recovered || permanentRefusal || a.Healthy || ctx.Err() != nil || a.RestartCount >= m.cfg.Resilience.MaxRestarts {
			a.NextRetryAt = time.Time{}
			if restarted || recovered || a.Healthy {
				a.ConsecutiveRestartErrors = 0
			}
			return
		}
		// Transient error or temporary refusal (e.g., active RotationToken,
		// tmux lookup hiccup, or send failure): schedule exponential backoff
		// retry instead of permanently wedging on Healthy=false.
		a.ConsecutiveRestartErrors++
		backoff := time.Duration(m.cfg.Resilience.RestartDelaySeconds) * time.Second
		if backoff <= 0 {
			backoff = 5 * time.Second
		}
		for i := 1; i < a.ConsecutiveRestartErrors && backoff < 5*time.Minute; i++ {
			backoff *= 2
		}
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		a.NextRetryAt = time.Now().Add(backoff)
	}()

	if err := validateAutomatedMonitorRestart(agent.AgentType); err != nil {
		permanentRefusal = true
		log.Printf("[resilience] Refusing to restart agent %s: %v", agent.PaneID, err)
		return
	}

	delay := time.Duration(m.cfg.Resilience.RestartDelaySeconds) * time.Second
	log.Printf("[resilience] Restarting agent %s in %v...", agent.PaneID, delay)

	// Snapshot hooks under lock for thread-safe access from spawned goroutines
	hooksMu.RLock()
	buildFunc := buildPaneCmdFn
	prepareFunc := prepareLaunchCommandFn
	readSpecFunc := readPaneLaunchSpecFn
	prepareSpecFunc := prepareAgentLaunchSpecFn
	workingDirFunc := paneWorkingDirFn
	sendFunc := sendKeysFn
	isChildAliveFunc := isChildAliveFn
	paneIdleShellFunc := paneIdleShellFn
	findPaneFunc := findPaneFn
	hooksMu.RUnlock()

	select {
	case <-time.After(delay):
		// Continue
	case <-ctx.Done():
		log.Printf("[resilience] Restart cancelled for agent %s", agent.PaneID)
		return
	}

	m.mu.Lock()
	// Check if still in crashed state (could have been stopped or manually fixed)
	var ok bool
	currentAgent, ok = m.agents[agent.PaneID]
	if !ok || currentAgent.Healthy {
		m.mu.Unlock()
		return
	}
	// Copy fields while holding lock to avoid race
	agentCommand := currentAgent.Command
	launchBinding := CloneLaunchBinding(currentAgent.LaunchBinding)
	trackedAgentType := currentAgent.AgentType
	shellPID := currentAgent.ShellPID
	registeredShellPID := shellPID
	m.mu.Unlock()
	if err := validateAutomatedMonitorRestart(trackedAgentType); err != nil {
		permanentRefusal = true
		log.Printf("[resilience] Refusing to restart agent %s: %v", agent.PaneID, err)
		return
	}
	markRecovered := func() {
		recovered = true
		m.mu.Lock()
		if a := m.agents[agent.PaneID]; a == currentAgent {
			a.Healthy = true
			a.NextRetryAt = time.Time{}
			a.ConsecutiveRestartErrors = 0
		}
		m.mu.Unlock()
	}

	// Stale-binding guard: a tracked pane ID can outlive the pane it named
	// (tmux server restart, session recreated under the same name). Never
	// inject keys unless the ID is verifiably a member of our session right
	// now — and retire the binding when it is not, so the monitor stops
	// retrying a pane that will never come back.
	lookupPane := func() *tmux.Pane {
		pane, err := findPaneFunc(ctx, m.session, agent.PaneID)
		if err != nil {
			log.Printf("[resilience] Refusing to restart agent %s: cannot verify pane membership in session %s: %v", agent.PaneID, m.session, err)
			return nil
		}
		if pane == nil {
			permanentRefusal = true
			log.Printf("[resilience] Retiring stale pane binding %s: pane no longer exists in session %s", agent.PaneID, m.session)
			m.mu.Lock()
			// Remember the retirement: the pane is still listed in the
			// manifest, and manifest reconciliation would otherwise re-adopt
			// it on the next tick and undo this decision.
			if m.agents[agent.PaneID] == currentAgent {
				delete(m.agents, agent.PaneID)
				if m.retired == nil {
					m.retired = make(map[string]struct{})
				}
				m.retired[agent.PaneID] = struct{}{}
			}
			m.mu.Unlock()
			return nil
		}
		if pane.IsServicePane() || pane.Dead {
			permanentRefusal = true
			log.Printf("[resilience] Refusing to restart agent %s: destination is a service or dead pane", agent.PaneID)
			return nil
		}
		if pane.RotationToken != "" {
			log.Printf("[resilience] Refusing to restart agent %s: context rotation still owns the pane", agent.PaneID)
			return nil
		}
		return pane
	}
	livePane := lookupPane()
	if livePane == nil {
		return
	}
	// A manual respawn can replace the pane's shell while this daemon stays
	// alive. Probe the current shell, retaining the registered PID only as a
	// fallback for older observations, so a stale PID cannot block recovery.
	if livePane.PID > 0 {
		shellPID = livePane.PID
	}
	if shellPID > 0 && isChildAliveFunc(shellPID) {
		log.Printf("[resilience] Agent %s: final PID guard — process recovered during restart delay, aborting restart", agent.PaneID)
		markRecovered()
		return
	}

	// The pane option is authoritative. A manual restart can change the model,
	// persona, or account while this monitor retains its original manifest row.
	// Only an absent option is legacy; malformed or unreadable metadata must
	// never send the remembered command with silently different launch inputs.
	launchSpec, err := readSpecFunc(ctx, agent.PaneID)
	if err != nil {
		log.Printf("[resilience] Refusing to restart agent %s: cannot read launch specification: %v", agent.PaneID, err)
		return
	}
	var preparedAgentCommand string
	workDir := m.projectDir
	if launchSpec != nil {
		if err := launchSpec.ValidateReplay(tmux.AgentType(trackedAgentType)); err != nil {
			permanentRefusal = true
			log.Printf("[resilience] Refusing to restart agent %s: invalid tracked launch specification: %v", agent.PaneID, err)
			return
		}
		if err := launchSpec.Validate(livePane.Type); err != nil {
			permanentRefusal = true
			log.Printf("[resilience] Refusing to restart agent %s: live pane identity changed: %v", agent.PaneID, err)
			return
		}
		// Worktree agents run outside the session's shared project directory.
		// The saved command deliberately excludes cd, so recover the physical
		// pane's current directory rather than moving its work into that root.
		workDir, err = workingDirFunc(ctx, agent.PaneID)
		if err == nil {
			err = validateRestartWorkingDirectory(workDir)
		}
		if err != nil {
			log.Printf("[resilience] Refusing to restart agent %s: cannot preserve working directory: %v", agent.PaneID, err)
			return
		}
		preparedAgentCommand, err = prepareSpecFunc(ctx, m.cfg, *launchSpec, workDir, m.session, livePane.Index)
	} else {
		if registeredShellPID > 0 && livePane.PID > 0 && livePane.PID != registeredShellPID {
			permanentRefusal = true
			log.Printf("[resilience] Refusing to restart agent %s: changed shell has no launch specification; stale manifest cannot establish its identity", agent.PaneID)
			return
		}
		caamBinary := ""
		if m.cfg != nil {
			caamBinary = m.cfg.Integrations.CAAM.BinaryPath
		}
		var affinity LaunchAffinity
		preparedAgentCommand, affinity, err = prepareFunc(ctx, trackedAgentType, caamBinary, launchBinding, agentCommand)
		if err == nil && affinity == LaunchAffinityUnknown {
			log.Printf("[resilience] Agent %s has legacy unknown launch affinity; restarting with the current controller environment", agent.PaneID)
		}
	}
	if err != nil {
		log.Printf("[resilience] Refusing to restart agent %s: launch preflight failed: %v", agent.PaneID, err)
		return
	}
	paneCmd, err := buildFunc(workDir, preparedAgentCommand)
	if err != nil {
		log.Printf("[resilience] Refusing to restart agent %s: %v", agent.PaneID, err)
		return
	}

	// Account resolution and credential provisioning can take time. Recheck
	// the exact destination, launch inputs, and liveness before injecting keys
	// so a concurrent manual recovery wins over this pending restart.
	if ctx.Err() != nil {
		return
	}
	latestPane := lookupPane()
	if latestPane == nil {
		return
	}
	if latestPane.Index != livePane.Index || latestPane.PID != livePane.PID || latestPane.Type != livePane.Type {
		log.Printf("[resilience] Refusing to restart agent %s: pane identity changed during launch preflight", agent.PaneID)
		return
	}
	latestSpec, err := readSpecFunc(ctx, agent.PaneID)
	if err != nil || !reflect.DeepEqual(launchSpec, latestSpec) {
		log.Printf("[resilience] Refusing to restart agent %s: launch specification changed or became unreadable during preflight", agent.PaneID)
		return
	}
	if launchSpec != nil {
		latestDir, err := workingDirFunc(ctx, agent.PaneID)
		if err != nil || latestDir != workDir || validateRestartWorkingDirectory(latestDir) != nil {
			log.Printf("[resilience] Refusing to restart agent %s: working directory changed or became unavailable during preflight", agent.PaneID)
			return
		}
	}
	latestPID := latestPane.PID
	if latestPID == 0 {
		latestPID = shellPID
	}
	if latestPID > 0 && isChildAliveFunc(latestPID) {
		log.Printf("[resilience] Agent %s recovered during launch preflight, aborting restart", agent.PaneID)
		markRecovered()
		return
	}
	// The launch line is typed as keystrokes, so it may only go to an idle
	// interactive shell. Anything else in the foreground (the agent itself,
	// a modal prompt, another program) would receive it as input. Liveness
	// above is a process-tree heuristic; this check is about the actual
	// keystroke destination (ntm#359).
	if !paneIdleShellFunc(*latestPane) {
		log.Printf("[resilience] Refusing to restart agent %s: pane foreground %q is not an idle shell; not typing the launch command into it", agent.PaneID, latestPane.Command)
		return
	}
	if ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	if m.agents[agent.PaneID] != currentAgent || currentAgent.Healthy {
		m.mu.Unlock()
		return
	}
	currentAgent.RestartCount++
	attemptRestartCount := currentAgent.RestartCount
	m.mu.Unlock()

	var sendErr error
	if sendFunc != nil {
		sendErr = sendFunc(ctx, agent.PaneID, paneCmd, true)
	} else {
		sendErr = defaultResilienceSendKeys(ctx, *latestPane, agent.PaneID, paneCmd, true)
	}
	if sendErr != nil {
		log.Printf("[resilience] Failed to restart agent %s (attempt %d/%d): %v",
			agent.PaneID, attemptRestartCount, m.cfg.Resilience.MaxRestarts, sendErr)
		return
	}

	restarted = true
	m.mu.Lock()
	var finalRestartCount int
	if a := m.agents[agent.PaneID]; a == currentAgent {
		a.Healthy = true
		a.NextRetryAt = time.Time{}
		a.ConsecutiveRestartErrors = 0
		a.LastRestart = time.Now()
		a.PaneIndex = latestPane.Index
		if latestPane.PID > 0 {
			a.ShellPID = latestPane.PID
		}
		if launchSpec != nil {
			a.Command = launchSpec.Command
			a.Model = launchSpec.Model
			a.LaunchBinding = nil
			if launchSpec.CAAMProfile != "" {
				a.LaunchBinding = &LaunchBinding{
					Provider: canonicalLaunchProvider(trackedAgentType), Launcher: caamLaunchBinding, Identifier: launchSpec.CAAMProfile,
				}
			}
		}
		finalRestartCount = a.RestartCount
		log.Printf("[resilience] Agent %s restarted (attempt %d/%d)",
			agent.PaneID, a.RestartCount, m.cfg.Resilience.MaxRestarts)
	}
	m.mu.Unlock()

	events.DefaultEmitter().Emit(events.NewWebhookEvent(
		events.WebhookAgentRestarted,
		m.session,
		agent.PaneID,
		agent.AgentType,
		"Agent restarted successfully",
		map[string]string{
			"project_dir":   m.projectDir,
			"pane_index":    fmt.Sprintf("%d", agent.PaneIndex),
			"auto_restart":  fmt.Sprintf("%t", m.autoRestart),
			"restart_count": fmt.Sprintf("%d", finalRestartCount),
		},
	))
	m.recordAgentLifecycle(events.EventAgentRestart, events.AgentLifecycleData{
		PaneID:       agent.PaneID,
		PaneIndex:    latestPane.Index,
		AgentType:    agent.AgentType,
		RestartCount: finalRestartCount,
	})

	// Send restart notification
	if m.notifier != nil {
		event := notify.Event{
			Type:    notify.EventAgentRestarted,
			Session: m.session,
			Pane:    agent.PaneID,
			Agent:   agent.AgentType,
			Message: fmt.Sprintf("Agent %s restarted (attempt %d/%d)",
				agent.AgentType, finalRestartCount, m.cfg.Resilience.MaxRestarts),
			Details: map[string]string{
				"restart_count": fmt.Sprintf("%d", finalRestartCount),
				"max_restarts":  fmt.Sprintf("%d", m.cfg.Resilience.MaxRestarts),
			},
		}
		if err := m.notifier.Notify(event); err != nil {
			log.Printf("[resilience] notification error: %v", err)
		}
	}
}
