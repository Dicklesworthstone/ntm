package swarm

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// PaneLauncher handles agent launching with directory setup.
// It ensures agents are launched in the correct project directory context.
type PaneLauncher struct {
	// TmuxClient for sending commands to panes.
	// If nil, the default tmux client is used.
	TmuxClient *tmux.Client

	// SessionOrchestrator for cached session targeting.
	SessionOrchestrator *SessionOrchestrator

	// CmdBuilder generates agent launch commands.
	// If nil, a default builder is created.
	CmdBuilder *LaunchCommandBuilder

	// BuildLaunchSpec supplies a preflighted command and its durable settings.
	// The command uses the same identity checks and launch path as CmdBuilder.
	// A nil result retains CmdBuilder's ordinary command and environment.
	BuildLaunchSpec func(session string, pane PaneSpec) (*tmux.AgentLaunchSpec, error)

	// CDDelay lets a fresh shell settle before changing directory and launching.
	// Default: 100ms
	CDDelay time.Duration

	// ValidatePaths determines whether to check project paths exist.
	// Default: true
	ValidatePaths bool

	// Logger for structured logging.
	Logger *slog.Logger

	// RateLimitHistory gates each Codex launch on its pane project's persisted
	// OpenAI cooldown (<project>/.ntm/rate_limits.json, which that project's
	// resilience monitor records) and counts the launch back into it, as ntm
	// spawn and ntm add do for their project.
	RateLimitHistory bool

	trackersMu sync.Mutex
	trackers   map[string]*ratelimit.RateLimitTracker
}

// NewPaneLauncher creates a new PaneLauncher with default settings.
func NewPaneLauncher() *PaneLauncher {
	return &PaneLauncher{
		TmuxClient:          nil,
		SessionOrchestrator: NewSessionOrchestrator(),
		CmdBuilder:          nil,
		CDDelay:             100 * time.Millisecond,
		ValidatePaths:       true,
		Logger:              slog.Default(),
	}
}

// NewPaneLauncherWithClient creates a PaneLauncher with a custom tmux client.
func NewPaneLauncherWithClient(client *tmux.Client) *PaneLauncher {
	return &PaneLauncher{
		TmuxClient:          client,
		SessionOrchestrator: NewSessionOrchestratorWithClient(client),
		CmdBuilder:          nil,
		CDDelay:             100 * time.Millisecond,
		ValidatePaths:       true,
		Logger:              slog.Default(),
	}
}

// WithCmdBuilder sets a custom launch command builder.
func (pl *PaneLauncher) WithCmdBuilder(builder *LaunchCommandBuilder) *PaneLauncher {
	pl.CmdBuilder = builder
	return pl
}

// WithValidatePaths sets whether to validate project paths exist.
func (pl *PaneLauncher) WithValidatePaths(validate bool) *PaneLauncher {
	pl.ValidatePaths = validate
	return pl
}

// WithLogger sets a custom logger.
func (pl *PaneLauncher) WithLogger(logger *slog.Logger) *PaneLauncher {
	pl.Logger = logger
	return pl
}

// rateLimitTracker returns the persisted rate-limit tracker for a pane's
// project, loading it on first use, or nil when RateLimitHistory is off. A
// swarm spans projects and each keeps its own history: a single tracker would
// gate on another project's cooldown and save its state over this one's.
func (pl *PaneLauncher) rateLimitTracker(project string) *ratelimit.RateLimitTracker {
	if !pl.RateLimitHistory || strings.TrimSpace(project) == "" {
		return nil
	}
	pl.trackersMu.Lock()
	defer pl.trackersMu.Unlock()
	if tracker, ok := pl.trackers[project]; ok {
		return tracker
	}
	tracker := ratelimit.NewRateLimitTracker(project)
	if err := tracker.LoadFromDir(project); err != nil {
		pl.logger().Warn("[PaneLauncher] rate_limit_history_unreadable",
			"project", filepath.Base(project),
			"error", err)
	}
	if pl.trackers == nil {
		pl.trackers = make(map[string]*ratelimit.RateLimitTracker)
	}
	pl.trackers[project] = tracker
	return tracker
}

// codexCooldown is how long a Codex launch into paneSpec's project must wait
// for that project's recorded OpenAI cooldown; zero for other agents. The
// cooldown is an absolute deadline, so once waited out it reads as zero and
// later panes of the same project do not wait again.
func (pl *PaneLauncher) codexCooldown(paneSpec PaneSpec) time.Duration {
	if !isCodexProvider(paneSpec.AgentType) {
		return 0
	}
	tracker := pl.rateLimitTracker(paneSpec.Project)
	if tracker == nil {
		return 0
	}
	return tracker.CooldownRemaining("openai")
}

// tmuxClient returns the configured tmux client or the default client.
func (pl *PaneLauncher) tmuxClient() *tmux.Client {
	if pl.TmuxClient != nil {
		return pl.TmuxClient
	}
	return tmux.DefaultClient
}

// cmdBuilder returns the configured command builder or creates a default one.
func (pl *PaneLauncher) cmdBuilder() *LaunchCommandBuilder {
	if pl.CmdBuilder != nil {
		return pl.CmdBuilder
	}
	return NewLaunchCommandBuilder()
}

// logger returns the configured logger or the default logger.
func (pl *PaneLauncher) logger() *slog.Logger {
	if pl.Logger != nil {
		return pl.Logger
	}
	return slog.Default()
}

func (pl *PaneLauncher) sessionOrchestrator() *SessionOrchestrator {
	if pl.SessionOrchestrator != nil {
		return pl.SessionOrchestrator
	}
	return NewSessionOrchestrator()
}

// resolveSessionTargeting resolves the window and base pane index of target,
// a session name or session ID.
func (pl *PaneLauncher) resolveSessionTargeting(ctx context.Context, target string) (swarmSessionTargeting, bool) {
	if target == "" {
		return swarmSessionTargeting{}, false
	}

	targeting, err := pl.sessionOrchestrator().resolveTargeting(ctx, target)
	if err != nil {
		pl.logger().Warn("[PaneLauncher] session_targeting_resolve_failed",
			"session", target,
			"error", err)
		return swarmSessionTargeting{}, false
	}

	return targeting, true
}

// PaneLaunchResult represents the result of launching an agent in a pane.
type PaneLaunchResult struct {
	SessionName string        `json:"session_name"`
	PaneIndex   int           `json:"pane_index"`
	PaneTarget  string        `json:"pane_target"`
	AgentType   string        `json:"agent_type"`
	Project     string        `json:"project"`
	Command     string        `json:"command"`
	Success     bool          `json:"success"`
	Error       string        `json:"error,omitempty"`
	Duration    time.Duration `json:"duration"`
}

// LaunchAgentInPaneTarget sets up and launches an agent in a specific pane.
// It changes to the project directory before launching the agent.
//
// target is the tmux session the pane is looked up and revalidated in; an
// empty target is sessionName. A caller that must act only on the session it
// created or is bound to passes that session's ID (tmux.SessionLifetime.ID):
// the name can be taken over by other work at any time, and a session that
// took it, even one holding panes with the same titles, never receives the
// launch. sessionName still names the pane (its title, as the session was
// set up) and the launch spec.
func (pl *PaneLauncher) LaunchAgentInPaneTarget(ctx context.Context, sessionName, target string, paneSpec PaneSpec) (*PaneLaunchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if target == "" {
		target = sessionName
	}

	start := time.Now()
	result := &PaneLaunchResult{
		SessionName: sessionName,
		PaneIndex:   paneSpec.Index,
		AgentType:   paneSpec.AgentType,
		Project:     paneSpec.Project,
	}

	// Check for context cancellation
	select {
	case <-ctx.Done():
		result.Success = false
		result.Error = ctx.Err().Error()
		result.Duration = time.Since(start)
		return result, ctx.Err()
	default:
	}

	// Validate the project path before telling the pane to cd there. A plain
	// os.Stat check accepts regular files, after which the shell reports a failed
	// cd but the agent still launches from its previous directory.
	if pl.ValidatePaths && paneSpec.Project != "" {
		if err := ValidateProjectPath(paneSpec.Project); err != nil {
			pl.logger().Error("[PaneLauncher] project_path_invalid",
				"project", paneSpec.Project,
				"error", err)
			result.Success = false
			result.Error = fmt.Sprintf("project path %s: %v", paneSpec.Project, err)
			result.Duration = time.Since(start)
			return result, fmt.Errorf("project path %s: %w", paneSpec.Project, err)
		}
	}

	client := pl.tmuxClient()
	fail := func(err error) (*PaneLaunchResult, error) {
		result.Error = err.Error()
		result.Duration = time.Since(start)
		return result, err
	}
	targeting, ok := pl.resolveSessionTargeting(ctx, target)
	if !ok {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		return fail(fmt.Errorf("cannot resolve launch session %q (%s)", sessionName, target))
	}
	panes, err := client.GetPanesContext(ctx, target)
	if err != nil {
		return fail(fmt.Errorf("resolve launch pane: %w", err))
	}
	// Match the identity assigned during creation, then pin every subsequent
	// operation to its physical ID. Pane reordering must not launch into a
	// different project or an already running agent.
	title := pl.sessionOrchestrator().formatPaneTitle(sessionName, paneSpec)
	paneTarget := ""
	for _, pane := range panes {
		if pane.WindowIndex != targeting.WindowIndex || pane.Title != title {
			continue
		}
		if paneTarget != "" {
			return fail(fmt.Errorf("ambiguous launch pane identity %q", title))
		}
		if pane.Dead || pane.IsServicePane() || pane.Type.Canonical() != tmux.AgentType(paneSpec.AgentType).Canonical() {
			return fail(fmt.Errorf("pane %s no longer has the planned agent identity", pane.ID))
		}
		if err := client.ValidatePaneLaunchBaselineSettledContext(ctx, target, pane); err != nil {
			return fail(err)
		}
		paneTarget = pane.ID
	}
	if paneTarget == "" {
		return fail(fmt.Errorf("launch pane %q was not found", title))
	}
	result.PaneTarget = paneTarget

	launchCmd := pl.cmdBuilder().BuildLaunchCommand(paneSpec, paneSpec.Project)
	durableCmd := launchCmd
	durableCmd.Env = nil
	spec := tmux.AgentLaunchSpec{
		Version:     tmux.AgentLaunchSpecVersion,
		AgentType:   tmux.AgentType(paneSpec.AgentType),
		Command:     durableCmd.ToShellCommand(),
		CAAMProfile: strings.TrimSpace(os.Getenv("SHALLOW_PROFILE")),
	}
	for _, entry := range launchCmd.Env {
		if key, _, found := strings.Cut(entry, "="); found {
			spec.OmittedEnv = append(spec.OmittedEnv, key)
		}
	}
	sort.Strings(spec.OmittedEnv)
	if pl.BuildLaunchSpec != nil {
		override, err := pl.BuildLaunchSpec(sessionName, paneSpec)
		if err != nil {
			return fail(fmt.Errorf("prepare launch command: %w", err))
		}
		if override != nil {
			spec = *override
			launchCmd = LaunchCommand{Binary: spec.Command, AgentType: paneSpec.AgentType, WorkDir: paneSpec.Project}
		}
	}
	if err := client.SetPaneLaunchSpecContext(ctx, paneTarget, spec); err != nil {
		return fail(fmt.Errorf("record launch command: %w", err))
	}
	// Execution receipts and logs omit runtime environment values just like
	// the durable record. The actual launch below still applies them.
	result.Command = spec.Command

	pl.logger().Info("[PaneLauncher] launch_start",
		"session", sessionName,
		"session_target", target,
		"pane_index", paneSpec.Index,
		"pane_target", paneTarget,
		"project", paneSpec.Project,
		"agent_type", paneSpec.AgentType)

	if cdDelay := capSwarmDelay(client, pl.CDDelay); cdDelay > 0 {
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(cdDelay):
		}
	}

	// Bind the directory change and launch in one shell command. A failed cd
	// must never start an agent in the shell's previous project.
	shellCmd := launchCmd.ToShellCommand()
	if paneSpec.Project != "" {
		shellCmd, err = tmux.BuildPaneCommand(paneSpec.Project, shellCmd)
		if err != nil {
			return fail(err)
		}
	}
	live, err := client.GetPanesContext(ctx, target)
	if err != nil {
		return fail(fmt.Errorf("revalidate launch pane: %w", err))
	}
	found := false
	for _, pane := range live {
		if pane.ID != paneTarget {
			continue
		}
		found = true
		if pane.Dead || pane.IsServicePane() || pane.Title != title || pane.Type.Canonical() != spec.AgentType.Canonical() {
			return fail(fmt.Errorf("pane %s changed identity before launch", paneTarget))
		}
		if err := client.ValidatePaneLaunchBaselineSettledContext(ctx, target, pane); err != nil {
			return fail(err)
		}
	}
	if !found {
		return fail(fmt.Errorf("pane %s disappeared before launch", paneTarget))
	}

	if err := client.SendKeysContext(ctx, paneTarget, shellCmd, true); err != nil {
		pl.logger().Error("[PaneLauncher] launch_failed",
			"pane_target", paneTarget,
			"command", result.Command,
			"error", err)
		result.Success = false
		result.Error = fmt.Sprintf("launch agent: %v", err)
		result.Duration = time.Since(start)
		return result, fmt.Errorf("launch agent: %w", err)
	}

	if isCodexProvider(paneSpec.AgentType) {
		if tracker := pl.rateLimitTracker(paneSpec.Project); tracker != nil {
			tracker.RecordSuccess("openai")
			if err := tracker.SaveToDir(paneSpec.Project); err != nil {
				pl.logger().Warn("[PaneLauncher] tracker_persist_failed",
					"provider", "openai",
					"error", err)
			}
		}
	}

	result.Success = true
	result.Duration = time.Since(start)

	pl.logger().Info("[PaneLauncher] launch_success",
		"session", sessionName,
		"pane_target", paneTarget,
		"agent_type", paneSpec.AgentType,
		"project", filepath.Base(paneSpec.Project),
		"command", result.Command,
		"duration", result.Duration)

	return result, nil
}

// BatchLaunchResult contains the results of launching multiple agents.
type BatchLaunchResult struct {
	TotalPanes int                `json:"total_panes"`
	Successful int                `json:"successful"`
	Failed     int                `json:"failed"`
	Results    []PaneLaunchResult `json:"results"`
	Duration   time.Duration      `json:"duration"`
	Errors     []error            `json:"-"`
}

// LaunchSession launches agents in all panes of a session spec, looking the
// panes up under the session's name (LaunchSessionTarget with the name as the
// target). It handles staggered launching to avoid rate limits.
func (pl *PaneLauncher) LaunchSession(ctx context.Context, sessionSpec SessionSpec, staggerDelay time.Duration) (*BatchLaunchResult, error) {
	return pl.LaunchSessionTarget(ctx, sessionSpec, sessionSpec.Name, staggerDelay)
}

// LaunchSessionTarget launches agents in all panes of a session spec, looking
// the panes up in target (see LaunchAgentInPaneTarget): pass the session ID
// of the session that was created for the spec so that other work taking its
// name meanwhile receives no launch. It handles staggered launching to avoid
// rate limits.
func (pl *PaneLauncher) LaunchSessionTarget(ctx context.Context, sessionSpec SessionSpec, target string, staggerDelay time.Duration) (*BatchLaunchResult, error) {
	start := time.Now()
	result := &BatchLaunchResult{
		TotalPanes: len(sessionSpec.Panes),
		Results:    make([]PaneLaunchResult, 0, len(sessionSpec.Panes)),
	}

	pl.logger().Info("[PaneLauncher] session_launch_start",
		"session", sessionSpec.Name,
		"session_target", target,
		"pane_count", len(sessionSpec.Panes))

	for i, paneSpec := range sessionSpec.Panes {
		// Stagger launches (skip delay for first pane)
		if stagger := capSwarmDelay(pl.tmuxClient(), staggerDelay); i > 0 && stagger > 0 {
			select {
			case <-ctx.Done():
				result.Duration = time.Since(start)
				return result, ctx.Err()
			case <-time.After(stagger):
			}
		}

		if cooldown := pl.codexCooldown(paneSpec); cooldown > 0 {
			pl.logger().Info("[PaneLauncher] codex_cooldown_wait",
				"session", sessionSpec.Name,
				"project", filepath.Base(paneSpec.Project),
				"cooldown", ratelimit.FormatDelay(cooldown))
			select {
			case <-ctx.Done():
				result.Duration = time.Since(start)
				return result, ctx.Err()
			case <-time.After(cooldown):
			}
		}

		launchResult, err := pl.LaunchAgentInPaneTarget(ctx, sessionSpec.Name, target, paneSpec)
		if err != nil {
			result.Failed++
			result.Errors = append(result.Errors, err)
		} else {
			result.Successful++
		}
		result.Results = append(result.Results, *launchResult)
	}

	result.Duration = time.Since(start)

	pl.logger().Info("[PaneLauncher] session_launch_complete",
		"session", sessionSpec.Name,
		"successful", result.Successful,
		"failed", result.Failed,
		"duration", result.Duration)

	return result, nil
}

// LaunchSwarm launches agents in all sessions of a swarm plan.
func (pl *PaneLauncher) LaunchSwarm(ctx context.Context, plan *SwarmPlan, staggerDelay time.Duration) (*BatchLaunchResult, error) {
	if plan == nil {
		return nil, fmt.Errorf("plan cannot be nil")
	}

	start := time.Now()
	// Count the panes this launch will actually attempt, not the plan's agent
	// allocation. Successful/Failed are accumulated over plan.Sessions, so
	// sourcing TotalPanes from TotalAgents made the result inconsistent with
	// itself whenever the session grid held fewer panes than the allocation:
	// TotalPanes=20, Successful=6, Failed=0, and no error anywhere.
	totalPanes := 0
	for _, sessionSpec := range plan.Sessions {
		totalPanes += len(sessionSpec.Panes)
	}
	result := &BatchLaunchResult{
		TotalPanes: totalPanes,
		Results:    make([]PaneLaunchResult, 0, totalPanes),
	}

	pl.logger().Info("[PaneLauncher] swarm_launch_start",
		"total_sessions", len(plan.Sessions),
		"total_agents", plan.TotalAgents)

	isFirstSession := true
	for _, sessionSpec := range plan.Sessions {
		if stagger := capSwarmDelay(pl.tmuxClient(), staggerDelay); !isFirstSession && stagger > 0 {
			select {
			case <-ctx.Done():
				result.Duration = time.Since(start)
				return result, ctx.Err()
			case <-time.After(stagger):
			}
		}

		sessionResult, err := pl.LaunchSession(ctx, sessionSpec, staggerDelay)
		if sessionResult != nil {
			result.Successful += sessionResult.Successful
			result.Failed += sessionResult.Failed
			result.Results = append(result.Results, sessionResult.Results...)
			result.Errors = append(result.Errors, sessionResult.Errors...)
		}

		if err != nil {
			// Context cancelled - stop launching
			if ctx.Err() != nil {
				result.Duration = time.Since(start)
				return result, ctx.Err()
			}
		}
		isFirstSession = false
	}

	result.Duration = time.Since(start)

	pl.logger().Info("[PaneLauncher] swarm_launch_complete",
		"successful", result.Successful,
		"failed", result.Failed,
		"duration", result.Duration)

	return result, nil
}

// GetPaneTargetWithWindow formats the tmux target string "session:window.pane"
// using the pane's explicit window index rather than guessing window 1.
func GetPaneTargetWithWindow(sessionName string, windowIndex, paneIndex int) string {
	return formatPaneTargetWithWindow(sessionName, windowIndex, paneIndex)
}

// ValidateProjectPath checks if a project path exists and is a directory.
func ValidateProjectPath(path string) error {
	if path == "" {
		return nil // Empty path is allowed
	}

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("path does not exist: %s", path)
		}
		return fmt.Errorf("cannot access path %s: %w", path, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("path is not a directory: %s", path)
	}

	return nil
}

func isCodexProvider(agentType string) bool {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeCodex:
		return true
	default:
		switch strings.ToLower(strings.TrimSpace(agentType)) {
		case "openai", "gpt":
			return true
		}
		return false
	}
}
