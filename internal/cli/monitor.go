package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/archive"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/coordinator"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/summary"
	"github.com/Dicklesworthstone/ntm/internal/supervisor"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/webhook"
)

func newMonitorCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "internal-monitor <session>",
		Short:  "Run the resilience monitor for a session (internal use)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMonitorContext(cmd.Context(), args[0])
		},
	}
}

func runMonitorContext(parent context.Context, session string) (runErr error) {
	if tmux.DefaultClient.Remote != "" {
		return fmt.Errorf("internal monitors require local tmux sessions")
	}
	ctx, stopSignals := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	lease, err := resilience.AcquireSessionMonitor(ctx, session)
	if err != nil {
		return fmt.Errorf("acquire session monitor ownership: %w", err)
	}
	defer lease.Close()
	defer func() {
		if runErr != nil {
			lease.Fail(runErr)
		}
	}()
	ctx = lease.Context()
	// Load manifest
	manifest, err := resilience.LoadManifest(session)
	if err != nil {
		return fmt.Errorf("loading manifest: %w", err)
	}
	if manifest.AccountRotation != nil {
		return runAccountRotationMonitor(ctx, manifest, lease.ConfirmReady)
	}

	// Close the singleton ensemble state store on exit so the underlying
	// SQLite database is not leaked.
	defer ensemble.CloseDefaultStateStore()

	// Ensure session exists (retry a few times for transient tmux failures)
	const startupRetries = 3
	const startupRetryDelay = 2 * time.Second
	sessionFound := false
	for i := 0; i < startupRetries; i++ {
		exists, _ := tmux.SessionExistsContext(ctx, session)
		if ctx.Err() != nil {
			return nil
		}
		if exists {
			sessionFound = true
			break
		}
		if i < startupRetries-1 {
			fmt.Fprintf(os.Stderr, "Session '%s' not found on startup attempt %d/%d, retrying in %v...\n",
				session, i+1, startupRetries, startupRetryDelay)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(startupRetryDelay):
			}
		}
	}
	if !sessionFound {
		fmt.Fprintf(os.Stderr, "Session '%s' missing after %d startup checks (%s)\n",
			session, startupRetries, detectSessionTerminationCause(ctx, session))
		events.DefaultEmitter().Emit(events.NewWebhookEvent(
			events.WebhookSessionEnded,
			session,
			"",
			"",
			fmt.Sprintf("Session %s ended before monitor start", session),
			map[string]string{
				"project_dir": manifest.ProjectDir,
			},
		))
		// Don't delete manifest on startup failure — session may be transiently unavailable
		return fmt.Errorf("session %s ended before monitor startup", session)
	}

	// Enable project webhooks (if configured) for this session so monitor-driven
	// agent lifecycle events (crash/restart/rate_limit, etc) can fan out.
	if cfg != nil {
		redactCfg := cfg.Redaction.ToRedactionLibConfig()
		bridge, err := webhook.StartBridgeFromProjectConfig(manifest.ProjectDir, session, events.DefaultBus, &redactCfg)
		if err != nil {
			slog.Default().Debug("webhook bridge init failed", "session", session, "error", err)
		} else if bridge != nil {
			defer bridge.Close()
		}
	}

	// Agent crashed/restarted/rate-limited and session-ended events from this
	// process reach the durable attention feed, not only webhooks (bd-viwo4).
	durableAttention := false
	if closeAttention, err := openDurableAttentionFeed(); err != nil {
		slog.Default().Debug("durable attention feed unavailable", "session", session, "error", err)
	} else {
		durableAttention = true
		defer closeAttention()
	}

	// Initialize resilience monitor
	monitor := resilience.NewMonitor(session, manifest.ProjectDir, cfg, manifest.AutoRestart)

	// Register agents
	for _, agent := range manifest.Agents {
		monitor.RegisterAgentWithBinding(agent.PaneID, agent.PaneIndex, 0, agent.Type, agent.Model, agent.Command, agent.LaunchBinding)
	}

	// Start monitoring
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := lease.ConfirmReady(ctx, os.Stdin); err != nil {
		return err
	}
	monitor.Start(ctx)
	defer monitor.Stop()

	// The session's timeline lives here: this process outlives every command
	// that touches the session, so it records each agent's state transitions
	// and persists them (checkpoints while running, a final merge on exit).
	// The commands that used to own it (spawn, kill) exit long before a
	// checkpoint fires, so `ntm timeline` never had anything to show.
	compaction := monitorCompactionRecovery(cfg)
	timelineStarted := false
	if err := state.StartSessionTimeline(session); err != nil {
		slog.Default().Debug("timeline persistence unavailable", "session", session, "error", err)
	} else {
		timelineStarted = true
	}
	// Recovery and attention belong to the resident lease owner, not to an
	// open dashboard or an enabled coordinator action. Keep observing when
	// optional timeline persistence fails so live idle transitions still wake
	// --robot-attention.
	if timelineStarted || compaction != nil || durableAttention {
		recordCtx, stopRecording := context.WithCancel(ctx)
		recorded := make(chan struct{})
		observer := monitorSessionObserver()
		observe := monitorRecoveryObserver(compaction, manifest.ProjectDir, observer.Observe)
		observe = monitorAttentionObserver(manifest.ProjectDir, observe)
		var refreshTracker func(context.Context) error
		if durableAttention && manifest.ProjectDir != "" {
			feed := robot.PeekAttentionFeed()
			refreshTracker = func(ctx context.Context) error {
				return robot.RefreshTrackerAttention(ctx, feed, manifest.ProjectDir)
			}
		}
		go func() {
			defer close(recorded)
			recordSessionTimeline(recordCtx, session, timelineObservationInterval, observe, refreshTracker)
		}()
		defer func() {
			stopRecording()
			<-recorded
			if timelineStarted {
				_ = state.EndSessionTimeline(session)
			}
		}()
	}

	// Mail attention belongs to the resident monitor even without a dashboard
	// or an enabled coordinator. Reading inbox headers never consumes mail.
	if durableAttention && manifest.ProjectDir != "" {
		mailCtx, stopMail := context.WithCancel(ctx)
		mailDone := make(chan struct{})
		feed := robot.PeekAttentionFeed()
		configPath := selectedConfigPath()
		go func() {
			defer close(mailDone)
			pollMonitor(mailCtx, timelineObservationInterval, func() {
				if err := robot.RefreshMailAttention(mailCtx, feed, manifest.ProjectDir, session, configPath); err != nil && mailCtx.Err() == nil {
					slog.Default().Debug("mail attention refresh failed", "session", session, "error", err)
				}
			})
		}()
		defer func() {
			stopMail()
			<-mailDone
		}()
	}

	// Context pressure: the producer behind --robot-wait
	// --condition=context_hot (bd-13qsw). It honors [alerts] like the context
	// warning alert does, and stops before the feed closes.
	if durableAttention && cfg != nil && cfg.Alerts.Enabled && cfg.Alerts.ContextWarningThreshold > 0 {
		watchCtx, stopWatching := context.WithCancel(ctx)
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			publishContextPressure(watchCtx, session, contextPressureInterval, cfg.Alerts.ContextWarningThreshold, tmux.GetPanesContext)
		}()
		defer func() {
			stopWatching()
			<-watched
		}()
	}

	// Only an authorized owner may start auxiliary daemons. Initialization
	// above is read-only, so parent cancellation before authorization leaves
	// no detached supervisors behind.
	sup, err := supervisor.New(supervisor.Config{SessionID: session, ProjectDir: manifest.ProjectDir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize supervisor: %v\n", err)
	} else {
		defer sup.Shutdown()
		amSupervised := shouldSuperviseAgentMailDaemon()
		for _, spec := range supervisor.DefaultSpecs() {
			if ctx.Err() != nil {
				return nil
			}
			if spec.Name == "am" && !amSupervised {
				fmt.Printf("Skipping daemon: am (Agent Mail is externally managed; set [agent_mail].supervisor_enabled = true to let ntm own it)\n")
				continue
			}
			if err := sup.Start(spec); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to start daemon %s: %v\n", spec.Name, err)
			} else {
				fmt.Printf("Started daemon: %s\n", spec.Name)
			}
		}
	}

	// Initialize archiver for background CASS capture
	archiverOpts := archive.DefaultArchiverOptions(session)
	if cfg != nil {
		redactCfg := cfg.Redaction.ToRedactionLibConfig()
		archiverOpts.RedactionConfig = &redactCfg
	}
	archiver, err := archive.NewArchiver(archiverOpts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize archiver: %v\n", err)
	} else {
		fmt.Printf("Starting archiver for session %s\n", session)
		archiveDone := make(chan struct{})
		go func() {
			defer close(archiveDone)
			if err := archiver.Run(ctx); err != nil && err != context.Canceled {
				fmt.Fprintf(os.Stderr, "Archiver error: %v\n", err)
			}
		}()
		defer func() {
			cancel()
			<-archiveDone
			_ = archiver.Close()
		}()
	}

	// The session coordinator lives here for the same reason the timeline
	// does: this process outlives every command that touches the session.
	// It always maintains existing assignments' leases and runs whatever
	// persisted [coordinator] toggles enable; a foreground `ntm coordinator
	// run` or reservation-maintaining `ntm assign --watch` takes precedence.
	// It stops (joined) before the attention feed and the lease close.
	coordinatorCtx, stopCoordinator := context.WithCancel(ctx)
	coordinatorDone := make(chan struct{})
	go func() {
		defer close(coordinatorDone)
		newMonitorCoordinatorHost(session, manifest.ProjectDir).run(coordinatorCtx)
	}()
	defer func() {
		stopCoordinator()
		<-coordinatorDone
	}()

	// Poll for session existence periodically to exit if session is killed.
	// Use consecutive-miss counting to tolerate transient tmux failures.
	const maxMisses = 5 // ~25 seconds at 5s interval before giving up
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	// Snapshot output periodically to generate summary on exit
	snapshotTicker := time.NewTicker(30 * time.Second)
	defer snapshotTicker.Stop()
	lastOutputs := make(map[string]string)

	// Sample file changes so the surfaces that read tracker.GlobalFileChanges —
	// `ntm changes`, `ntm conflicts`, --robot-status, the dashboard Files panel
	// and work-coordination's FileConflicts — have something to report. Each
	// sample costs one `git status` plus a stat per dirty file.
	changeSampler := newFileChangeSampler(manifest)
	fileChangeTicker := time.NewTicker(fileChangeSampleInterval)
	defer fileChangeTicker.Stop()

	fmt.Printf("Monitoring session '%s' for resilience...\n", session)
	fmt.Println(describeFileChangeSampler(ctx, manifest))

	missCount := 0
	for {
		select {
		case <-ctx.Done():
			fmt.Println("Monitor stopping...")
			monitor.Stop()
			// Explicit stop must finish quiescing the owner. Starting fresh
			// summary work here would delay kill or forced session restore.
			return nil
		case <-ticker.C:
			exists, _ := tmux.SessionExistsContext(ctx, session)
			if ctx.Err() != nil {
				return nil
			}
			if !exists {
				missCount++
				cause := detectSessionTerminationCause(ctx, session)
				if missCount < maxMisses {
					fmt.Fprintf(os.Stderr, "Session '%s' not found (%d/%d consecutive misses, cause: %s)\n",
						session, missCount, maxMisses, cause)
					continue
				}
				// Confirmed permanently gone after maxMisses consecutive failures
				fmt.Printf("Session ended (%d consecutive misses), stopping monitor (%s)\n", missCount, cause)
				events.DefaultEmitter().Emit(events.NewWebhookEvent(
					events.WebhookSessionEnded,
					session,
					"",
					"",
					fmt.Sprintf("Session %s ended", session),
					map[string]string{
						"project_dir": manifest.ProjectDir,
					},
				))
				monitor.Stop()
				func() {
					defer func() {
						if r := recover(); r != nil {
							fmt.Fprintf(os.Stderr, "Panic in session summary generation: %v\n", r)
						}
					}()
					generateEndSessionSummary(ctx, session, lastOutputs, manifest)
				}()
				_ = resilience.DeleteManifest(session)
				return nil
			}
			// Session found — reset miss counter
			if missCount > 0 {
				fmt.Printf("Session '%s' recovered after %d miss(es)\n", session, missCount)
				missCount = 0
			}
		case <-snapshotTicker.C:
			captureSessionOutputs(ctx, session, lastOutputs)
		case <-fileChangeTicker.C:
			changeSampler.Sample(ctx)
		}
	}
}

func shouldSuperviseAgentMailDaemon() bool {
	if cfg == nil || !cfg.AgentMail.Enabled {
		return false
	}
	return cfg.AgentMail.SupervisorEnabledOrDefault()
}

type accountRotationRunner interface {
	RunOnce(context.Context) []coordinator.AccountFailoverDecision
	Close() error
}

var accountRotationPollIntervalOverride time.Duration

var newAccountRotationRunner = func(session string, options coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
	return coordinator.NewAccountFailoverMonitor(session, options)
}

var rotationSessionIdentityPattern = regexp.MustCompile(`^[1-9][0-9]*:\$[0-9]+:[1-9][0-9]*$`)

func accountRotationSessionIdentity(ctx context.Context, session string) (string, error) {
	if err := tmux.ValidateSessionName(session); err != nil {
		return "", fmt.Errorf("account rotation requires an unambiguous session name: %w", err)
	}
	// display-message needs a pane-qualified exact target. A bare =session
	// can succeed with empty output even though that session exists.
	identity, err := tmux.DefaultClient.RunContext(ctx, "display-message", "-p", "-t", tmux.SessionPaneTarget(session), "#{pid}:#{session_id}:#{session_created}")
	if err != nil {
		return "", err
	}
	identity = strings.TrimSpace(identity)
	if !rotationSessionIdentityPattern.MatchString(identity) {
		return "", fmt.Errorf("cannot establish original tmux session identity for %s", session)
	}
	return identity, nil
}

// Rotation-only monitors share the normal resident owner and stop protocol,
// while running only the canonical CAAM checker. In particular they do not
// start unrelated supervisors, automatic assignment, or crash restart loops.
func runAccountRotationMonitor(ctx context.Context, manifest *resilience.SpawnManifest, confirmReady func(context.Context, io.ReadCloser) error) error {
	if manifest == nil || manifest.AccountRotation == nil {
		return fmt.Errorf("account rotation monitor requires explicit policy")
	}
	if tmux.DefaultClient.Remote != "" {
		return fmt.Errorf("account rotation monitor requires local sessions and credentials")
	}
	if len(manifest.Agents) == 0 {
		return fmt.Errorf("account rotation monitor requires successfully launched panes")
	}
	if confirmReady == nil {
		return fmt.Errorf("account rotation monitor requires resident startup authorization")
	}
	options := manifest.AccountRotation
	effective := config.Default()
	if cfg != nil {
		copy := *cfg
		effective = &copy
	}
	effective.Integrations.CAAM.AutoFailover = true
	effective.Integrations.CAAM.BinaryPath = options.CAAMBinary
	effective.Integrations.CAAM.FailoverProviders = append([]string(nil), options.Providers...)
	effective.Integrations.CAAM.ResetHorizonMinutes = options.ResetHorizonMinutes
	targets := make(map[string]coordinator.AccountFailoverTarget, len(manifest.Agents))
	for _, agent := range manifest.Agents {
		if !filepath.IsAbs(agent.ProjectDir) {
			return fmt.Errorf("account rotation pane %s has no absolute project directory", agent.PaneID)
		}
		if _, exists := targets[agent.PaneID]; exists {
			return fmt.Errorf("duplicate account rotation pane %s", agent.PaneID)
		}
		targets[agent.PaneID] = coordinator.AccountFailoverTarget{AgentType: agent.Type, ProjectDir: agent.ProjectDir}
	}
	if err := validateAccountRotationScope(ctx, manifest, targets); err != nil {
		return err
	}
	if err := swarmPreflightAccountRotation(ctx, effective.Integrations.CAAM); err != nil {
		return err
	}
	runner, err := newAccountRotationRunner(manifest.Session, coordinator.AccountFailoverOptions{
		Config: effective, Targets: targets, ForceGlobalAuthClobber: options.ForceGlobalAuthClobber,
		ValidateScope: func(checkCtx context.Context) error {
			return validateAccountRotationScope(checkCtx, manifest, targets)
		},
	})
	if err != nil {
		return err
	}
	defer runner.Close()
	interval := time.Duration(options.PollSeconds) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	if accountRotationPollIntervalOverride > 0 {
		interval = accountRotationPollIntervalOverride
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// CAAM and runtime-store initialization may take time. Acknowledgment
	// must still refer to the original live session and its launched panes.
	if err := validateAccountRotationScope(ctx, manifest, targets); err != nil {
		return err
	}
	if err := confirmReady(ctx, os.Stdin); err != nil {
		return err
	}
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			current, err := accountRotationSessionIdentity(ctx, manifest.Session)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				misses++
				if misses >= 5 {
					return fmt.Errorf("account rotation original session unavailable: %w", err)
				}
				continue
			}
			if current != manifest.SessionIdentity {
				return fmt.Errorf("account rotation stopped because the original session was replaced")
			}
			misses = 0
			// Synchronous ticks ensure the lease is not released until every
			// in-flight account mutation and recovery has returned.
			for _, decision := range runner.RunOnce(ctx) {
				if err := json.NewEncoder(os.Stdout).Encode(decision); err != nil {
					return fmt.Errorf("record account rotation decision: %w", err)
				}
			}
		}
	}
}

func validateAccountRotationScope(ctx context.Context, manifest *resilience.SpawnManifest, targets map[string]coordinator.AccountFailoverTarget) error {
	identity, err := accountRotationSessionIdentity(ctx, manifest.Session)
	if err != nil {
		return err
	}
	if manifest.SessionIdentity == "" || identity != manifest.SessionIdentity {
		return fmt.Errorf("account rotation original session identity changed before monitor startup")
	}
	panes, err := tmux.GetPanesContext(ctx, manifest.Session)
	if err != nil {
		return err
	}
	found := 0
	for _, pane := range panes {
		target, ok := targets[pane.ID]
		if !ok {
			continue
		}
		if pane.Dead || pane.IsServicePane() || pane.Type.Canonical() != tmux.AgentType(target.AgentType).Canonical() {
			return fmt.Errorf("account rotation pane %s no longer has its launched identity", pane.ID)
		}
		found++
	}
	if found != len(targets) {
		return fmt.Errorf("account rotation found %d of %d launched panes", found, len(targets))
	}
	return nil
}

func detectSessionTerminationCause(ctx context.Context, session string) string {
	output, err := tmux.DefaultClient.RunContext(ctx, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		errMsg := err.Error()
		switch {
		case strings.Contains(errMsg, "no server running"),
			strings.Contains(errMsg, "error connecting to"),
			strings.Contains(errMsg, "No such file or directory"):
			return "tmux server not running"
		case strings.Contains(errMsg, "no sessions"):
			return "tmux reports no sessions"
		default:
			return fmt.Sprintf("tmux error: %s", errMsg)
		}
	}

	if strings.TrimSpace(output) == "" {
		return "no tmux sessions found"
	}

	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == session {
			return "session still exists (race)"
		}
	}

	return "session not found in tmux list"
}

func captureSessionOutputs(ctx context.Context, session string, lastOutputs map[string]string) {
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		return
	}
	for _, p := range panes {
		if ctx.Err() != nil {
			return
		}
		// Capture every pane with a recognized type (agents and user panes
		// alike); only untyped/unknown panes are skipped.
		if p.Type == "" || p.Type == "unknown" {
			continue
		}
		// Capture reasonable amount of context
		out, err := tmux.DefaultClient.CapturePaneOutputContext(ctx, p.ID, 1000)
		if err == nil {
			lastOutputs[p.ID] = out
		}
	}
}

func generateEndSessionSummary(ctx context.Context, session string, lastOutputs map[string]string, manifest *resilience.SpawnManifest) {
	if ctx.Err() != nil || len(lastOutputs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var outputs []summary.AgentOutput
	for _, agent := range manifest.Agents {
		if out, ok := lastOutputs[agent.PaneID]; ok {
			outputs = append(outputs, summary.AgentOutput{
				AgentID:   agent.PaneID,
				AgentType: agent.Type,
				Output:    out,
			})
		}
	}

	if len(outputs) == 0 {
		return
	}

	opts := summary.Options{
		Session:        session,
		Outputs:        outputs,
		Format:         summary.FormatHandoff, // Handoff format is good for end of session
		ProjectKey:     manifest.ProjectDir,
		ProjectDir:     manifest.ProjectDir,
		IncludeGitDiff: true,
	}

	s, err := summary.SummarizeSession(ctx, opts)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to generate session summary: %v\n", err)
		return
	}

	// Store summary
	summaryDir := filepath.Join(manifest.ProjectDir, ".ntm", "summaries")
	if err := os.MkdirAll(summaryDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create summary dir: %v\n", err)
		return
	}

	timestamp := time.Now().Format("20060102-150405")
	filename := filepath.Join(summaryDir, fmt.Sprintf("%s-%s.json", session, timestamp))
	file, err := os.Create(filename)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create summary file: %v\n", err)
		return
	}
	defer file.Close()

	if err := json.NewEncoder(file).Encode(s); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write summary file: %v\n", err)
	} else {
		fmt.Printf("Session summary saved to %s\n", filename)
	}
}

// timelineObservationInterval is how often the internal monitor samples agent
// states for the session timeline: the default resilience health-check
// cadence, so the timeline adds one pane observation per agent per check.
const timelineObservationInterval = 10 * time.Second

// contextPressureInterval is how often the internal monitor measures each agent
// pane's context usage. Usage moves a turn at a time, so a minute keeps the
// transcript reads cheap and still catches a crossing within one turn or two.
const contextPressureInterval = time.Minute

// publishContextPressure appends context_hot attention events for the session's
// agent panes at or above threshold percent until ctx ends.
func publishContextPressure(ctx context.Context, session string, every time.Duration, threshold float64, listPanes func(context.Context, string) ([]tmux.Pane, error)) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if feed := robot.GetAttentionFeed(); feed != nil {
			if panes, err := listPanes(ctx, session); err == nil {
				feed.PublishContextPressure(session, panes, threshold)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// recordSessionTimeline samples live panes independently of the canonical
// tracker. A slow tracker scan must not mask a short-lived pane transition.
// Both workers stop before the resident monitor releases its attention feed.
func recordSessionTimeline(ctx context.Context, session string, every time.Duration,
	observe func(context.Context, string) (statuspkg.SessionObservation, error),
	refreshTracker func(context.Context) error,
) {
	if refreshTracker != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			pollMonitor(ctx, every, func() {
				if err := refreshTracker(ctx); err != nil && ctx.Err() == nil {
					slog.Debug("tracker attention refresh failed", "session", session, "error", err)
				}
			})
		}()
		defer func() { <-done }()
	}

	tracker := state.GetGlobalTimelineTracker()
	pollMonitor(ctx, every, func() {
		if observation, err := observe(ctx, session); err == nil {
			for _, pane := range observation.Panes {
				tracker.RecordAgentStatus(session, pane.Metadata, pane.Current.Status)
			}
		}
	})
}

func pollMonitor(ctx context.Context, every time.Duration, sample func()) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		sample()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// monitorSessionObserver shares a geometry-preserving capture between the
// canonical state detector and the activity classifier. Trimming blank bottom
// rows first would move old scrollback markers back into the visible screen.
func monitorSessionObserver() *statuspkg.SessionObserver {
	detector := statuspkg.NewDetector()
	return statuspkg.NewSessionObserverWithDependencies(detector,
		statuspkg.DefaultSessionObserverConfig(detector.Config()), statuspkg.SessionObserverDependencies{
			CapturePane: tmux.DefaultClient.CapturePaneFrameContext,
		})
}

type monitorAttentionPane struct {
	id  string
	pid int
}

type monitorAttentionState struct {
	agentType  tmux.AgentType
	state      string
	idle       bool
	stalled    bool
	observedAt time.Time
	classifier *robot.StateClassifier
	width      int
	height     int
}

// monitorAttentionObserver publishes live availability changes using the same
// canonical observations as the timeline and recovery path. It deliberately
// does not infer task completion from an assignment: an agent can hand off a
// self-picked task or stop mid-task while the tracker remains in progress.
// Both must wake the tending loop, without asserting that the task is done.
//
// A pane's first valid sample establishes a quiet baseline, including after a
// monitor restart. Physical IDs and PIDs keep a replacement at the same pane
// index from inheriting its predecessor's state. Capture failures preserve
// known state; a successfully observed disappearance discards it.
//
// The activity classifier retains output progress across polls so an unfinished
// turn can also become stalled without depending on optional coordinator actions.
// Capture outages preserve its evidence, and process or viewport replacement
// starts a new output baseline.
//
// Delivery state is separate from observation state: once an attention edge is
// observed, its original event must survive later work, capture failures and
// pane replacement until it is durable. A failed batch pauses attention intake
// while timeline/recovery observations continue, bounding the pending events
// to one session scan rather than accumulating an outage's entire history.
func monitorAttentionObserver(projectDir string,
	observe func(context.Context, string) (statuspkg.SessionObservation, error),
) func(context.Context, string) (statuspkg.SessionObservation, error) {
	previous := make(map[monitorAttentionPane]monitorAttentionState)
	var pending []robot.AttentionEvent
	publishPending := func(ctx context.Context, feed *robot.AttentionFeed) {
		if feed == nil {
			return
		}
		for len(pending) > 0 && ctx.Err() == nil {
			event := pending[0]
			if _, err := feed.AppendDurable(event); err != nil {
				slog.Warn("agent attention event could not be persisted", "session", event.Session,
					"pane", event.Details["pane_id"], "error", err)
				return
			}
			pending[0] = robot.AttentionEvent{}
			pending = pending[1:]
		}
	}
	return func(ctx context.Context, session string) (statuspkg.SessionObservation, error) {
		if err := ctx.Err(); err != nil {
			return statuspkg.SessionObservation{}, err
		}
		feed := robot.PeekAttentionFeed()
		// Retry accepted events before collecting new evidence. In particular,
		// a failed capture or a now-working/replaced pane cannot consume the
		// only wake-up for an idle turn that was already observed.
		publishPending(ctx, feed)
		if err := ctx.Err(); err != nil {
			return statuspkg.SessionObservation{}, err
		}
		observation, err := observe(ctx, session)
		if ctx.Err() != nil {
			return observation, ctx.Err()
		}
		if err != nil || observation.Session != session || feed == nil || len(pending) != 0 {
			return observation, err
		}

		now := time.Now()
		present := make(map[monitorAttentionPane]bool, len(observation.Panes))
		counts := make(map[string]int, len(observation.Panes))
		for _, pane := range observation.Panes {
			counts[pane.Pane.ID]++
			present[monitorAttentionPane{id: pane.Pane.ID, pid: pane.Metadata.PID}] = true
		}
		for key := range previous {
			if !present[key] {
				delete(previous, key)
			}
		}
		for _, pane := range observation.Panes {
			key := monitorAttentionPane{id: pane.Pane.ID, pid: pane.Metadata.PID}
			agentType := pane.Metadata.Type.Canonical()
			current := pane.Current
			if key.id == "" || key.pid <= 0 || counts[key.id] != 1 ||
				pane.Metadata.ID != key.id || current.Status.PaneID != key.id ||
				pane.Pane.PaneIndex != pane.Metadata.Index || pane.Pane.WindowIndex != pane.Metadata.WindowIndex ||
				!agentType.IsRegisteredAgent() ||
				tmux.AgentType(pane.AgentType).Canonical() != agentType ||
				pane.Metadata.Service != "" || pane.Metadata.AgentCLIDead() || pane.Metadata.RotationToken != "" {
				// An in-place restart, ownership handoff or agent replacement
				// requires a new baseline, not an invented idle transition.
				delete(previous, key)
				continue
			}
			if current.Freshness != statuspkg.FreshnessFresh || current.Error != "" ||
				current.ObservedAt.IsZero() || current.ObservedAt.After(now) ||
				now.Sub(current.ObservedAt) > 2*timelineObservationInterval {
				continue
			}
			prior, known := previous[key]
			if known && !current.ObservedAt.After(prior.observedAt) {
				continue
			}
			if known && prior.agentType != agentType {
				prior, known = monitorAttentionState{}, false
			}
			classifier := prior.classifier
			if classifier == nil || prior.width != pane.Metadata.Width || prior.height != pane.Metadata.Height {
				classifier = robot.NewStateClassifier(key.id, &robot.ClassifierConfig{
					AgentType: string(agentType), PaneWidth: pane.Metadata.Width, PaneHeight: pane.Metadata.Height,
				})
			}
			activity, classifyErr := classifier.ClassifyWithOutput(pane.RawOutput)
			if classifyErr != nil {
				continue
			}
			// A fresh capture can have uncertain presentation while its lack of
			// output still proves a previously observed generation has stalled.
			// Preserve the last confident idle decision through such samples.
			currentState, idle := prior.state, prior.idle
			confident := statuspkg.ObservationConfidenceIsActionable(current.Confidence) && current.Status.State != statuspkg.StateUnknown
			if confident {
				currentState, idle = string(current.Status.State), pane.SafeToDispatch()
				if current.Status.BackgroundJobCount > 0 {
					currentState = "waiting_on_own_job"
				}
			} else if statuspkg.ObservationConfidenceIsActionable(activity.Confidence) {
				switch activity.State {
				case robot.StateGenerating, robot.StateThinking, robot.StateError, robot.StateWaitingOnJob, robot.StateStalled:
					currentState, idle = strings.ToLower(string(activity.State)), false
				}
			}
			stalled := activity.State == robot.StateStalled && activity.Velocity == 0 &&
				statuspkg.ObservationConfidenceIsActionable(activity.Confidence) &&
				current.Status.BackgroundJobCount == 0 && !pane.SafeToDispatch()
			next := monitorAttentionState{
				agentType: agentType, state: currentState, idle: idle, stalled: stalled, observedAt: current.ObservedAt,
				classifier: classifier, width: pane.Metadata.Width, height: pane.Metadata.Height,
			}
			becameIdle := known && prior.state != "" && confident && !prior.idle && idle
			becameStalled := known && !prior.stalled && stalled
			if !becameIdle && !becameStalled {
				previous[key] = next
				continue
			}

			transition, eventType := "idle", robot.EventTypeAgentIdle
			actionability, severity := robot.ActionabilityInteresting, robot.SeverityInfo
			if becameStalled {
				transition, currentState, next.state = "stalled", "stalled", "stalled"
				eventType, actionability, severity = robot.EventTypeAgentStalled, robot.ActionabilityActionRequired, robot.SeverityWarning
			}
			at := current.ObservedAt.UTC().Format(time.RFC3339Nano)
			paneRef := pane.Pane.Physical()
			pending = append(pending, robot.AttentionEvent{
				Ts: at, Session: session, Pane: pane.Metadata.Index,
				Category: robot.EventCategoryAgent, Type: eventType,
				Source: "session_monitor", Actionability: actionability, Severity: severity,
				ReasonCode: "monitor:state:" + transition,
				Summary:    fmt.Sprintf("agent became %s in %s pane %s", transition, session, paneRef),
				Details: map[string]any{
					"pane_id": key.id, "pane_pid": key.pid, "pane_ref": paneRef,
					"pane_index": pane.Metadata.Index, "window_index": pane.Metadata.WindowIndex,
					"agent_type": string(agentType), "project_dir": projectDir,
					"previous_state": prior.state, "current_state": currentState,
					"waiting_on_own_job": false,
				},
				NextActions: []robot.NextAction{{
					Action: "robot-tail",
					Args:   fmt.Sprintf("--robot-tail=%s --panes=%s --lines=100", tmux.ShellQuote(session), paneRef),
					Reason: "Check for a completed handoff or a stalled turn before assigning more work",
				}},
				// Each observed transition is a distinct occurrence. A later
				// working -> idle edge must surface even if the preceding one
				// was acknowledged, while steady idle samples emit nothing.
				DedupKey: fmt.Sprintf("monitor:%s:%s:%s:%d:%s", transition, session, key.id, key.pid, at),
			})
			previous[key] = next
		}
		publishPending(ctx, feed)
		return observation, nil
	}
}

// monitorCompactionRecovery binds the same recovery configuration used by the
// dashboard to the actual resident owner. A disabled or absent policy is inert.
func monitorCompactionRecovery(cfg *config.Config) *statuspkg.CompactionRecoveryIntegration {
	if cfg == nil || !cfg.ContextRotation.Recovery.Enabled {
		return nil
	}
	configured := cfg.ContextRotation.Recovery
	recovery := statuspkg.DefaultRecoveryConfig()
	if configured.CooldownSeconds > 0 {
		seconds := int64(configured.CooldownSeconds)
		if seconds > int64((1<<63-1)/time.Second) {
			recovery.Cooldown = time.Duration(1<<63 - 1)
		} else {
			recovery.Cooldown = time.Duration(seconds) * time.Second
		}
	}
	if configured.MaxRecoveriesPerPane > 0 {
		recovery.MaxRecoveries = configured.MaxRecoveriesPerPane
	}
	if configured.Prompt != "" {
		recovery.Prompt = configured.Prompt
	}
	recovery.IncludeBeadContext = configured.IncludeBeadContext
	return statuspkg.NewCompactionRecoveryIntegration(recovery)
}

type monitorCompactionRecoverer interface {
	RecoverObserved(context.Context, statuspkg.SessionObservation, string,
		func(context.Context, string) (statuspkg.SessionObservation, error)) []statuspkg.RecoveryAttempt
}

type monitorRecoveryTelemetry interface {
	Detector() *statuspkg.CompactionDetector
	Recovery() *statuspkg.RecoveryManager
}

type monitorRecoverySummary struct {
	RecoveryCount      int
	PaneCompactions    int
	SessionCompactions int
	LastRecoveryAt     string
}

func summarizeMonitorRecovery(recovery monitorCompactionRecoverer, paneID string) monitorRecoverySummary {
	var summary monitorRecoverySummary
	telemetry, ok := recovery.(monitorRecoveryTelemetry)
	if !ok || telemetry == nil {
		return summary
	}
	if detector := telemetry.Detector(); detector != nil {
		summary.PaneCompactions = len(detector.EventsForPane(paneID))
		summary.SessionCompactions = len(detector.Events())
	}
	if manager := telemetry.Recovery(); manager != nil {
		summary.RecoveryCount = manager.GetRecoveryCount(paneID)
		if last, exists := manager.GetLastRecoveryTime(paneID); exists {
			summary.LastRecoveryAt = last.UTC().Format(time.RFC3339)
		}
	}
	return summary
}

// monitorRecoveryObserver shares the timeline capture; only a pending recovery
// needs an extra fresh observation immediately before delivery. The original
// reader is supplied for that check, not this wrapper (which would recurse).
func monitorRecoveryObserver(recovery *statuspkg.CompactionRecoveryIntegration, project string,
	observe func(context.Context, string) (statuspkg.SessionObservation, error),
) func(context.Context, string) (statuspkg.SessionObservation, error) {
	if recovery == nil {
		return observe
	}
	return observeMonitorRecovery(recovery, project, observe)
}

func observeMonitorRecovery(recovery monitorCompactionRecoverer, project string,
	observe func(context.Context, string) (statuspkg.SessionObservation, error),
) func(context.Context, string) (statuspkg.SessionObservation, error) {
	return func(ctx context.Context, session string) (statuspkg.SessionObservation, error) {
		if err := ctx.Err(); err != nil {
			return statuspkg.SessionObservation{}, err
		}
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		observation, err := observe(readCtx, session)
		if err == nil && readCtx.Err() != nil {
			err = readCtx.Err()
		}
		cancel()
		if ctx.Err() != nil {
			return observation, ctx.Err()
		}
		candidate := observation
		if err != nil || observation.Session != session {
			// A failed capture is not new empty output; invalidate alignment so
			// the next successful capture cannot replay an old visible banner.
			candidate = statuspkg.SessionObservation{Session: session}
		}
		for _, attempt := range recovery.RecoverObserved(ctx, candidate, project, observe) {
			summary := summarizeMonitorRecovery(recovery, attempt.PaneID)
			if attempt.Error != "" {
				// Never log a raw delivery error: external errors may echo the
				// prompt or captured output. No automatic replay after uncertainty.
				slog.Warn("compaction recovery did not complete; inspect pane before retrying",
					"session", session,
					"pane", attempt.PaneID,
					"recovery_count", summary.RecoveryCount,
					"pane_compactions", summary.PaneCompactions,
				)
			} else if attempt.Sent {
				slog.Info("compaction recovery prompt delivered",
					"session", session,
					"pane", attempt.PaneID,
					"recovery_count", summary.RecoveryCount,
					"pane_compactions", summary.PaneCompactions,
					"session_compactions", summary.SessionCompactions,
					"last_recovery_at", summary.LastRecoveryAt,
				)
			}
		}
		return observation, err
	}
}
