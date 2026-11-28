package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/claudeconfig"
	"github.com/Dicklesworthstone/ntm/internal/health"
	"github.com/Dicklesworthstone/ntm/internal/hooks"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// ccSwarmSessionPatterns lists the tmux session-name globs NTM uses for
// Claude Code swarm panes. It is the authoritative list used both for
// pre-launch reconciliation (a stale Claude-model snapshot with no CC panes
// alive is safe to restore) and for post-shutdown "is this the last CC
// swarm?" checks (if no CC panes survive the stop, it's safe to restore).
var ccSwarmSessionPatterns = []string{"cc_agents_*"}

// snapshotClaudeModelForSwarm captures the user's pre-launch Claude Code
// model selection into a durable snapshot file iff the swarm plan includes
// at least one CC agent. Non-fatal: failure is logged but does not abort
// the swarm launch (the feature degrades gracefully — worst case the
// post-swarm restore is a no-op and the user's pre-launch model stays on
// whatever the swarm ran with, which is the status quo before this feature).
//
// Returns the snapshot path on success (so shutdown paths can Restore from
// the same location), or "" if snapshotting was skipped or failed.
func snapshotClaudeModelForSwarm(plan *swarm.SwarmPlan, logger *slog.Logger) string {
	if plan == nil || plan.TotalCC == 0 {
		return ""
	}
	settingsPath, _, err := claudeconfig.ResolveClaudeSettingsPath()
	if err != nil {
		logger.Warn("[swarm] resolve_claude_settings_path_failed", "error", err)
		return ""
	}
	snapshotPath, err := claudeconfig.ResolveSnapshotPath()
	if err != nil {
		logger.Warn("[swarm] resolve_snapshot_path_failed", "error", err)
		return ""
	}
	created, err := claudeconfig.EnsureSnapshot(settingsPath, snapshotPath)
	if err != nil {
		logger.Warn("[swarm] snapshot_claude_model_failed",
			"settings_path", settingsPath,
			"snapshot_path", snapshotPath,
			"error", err)
		return snapshotPath // return path so Restore can still try later
	}
	if created {
		logger.Info("[swarm] claude_model_snapshot_saved",
			"settings_path", settingsPath,
			"snapshot_path", snapshotPath)
	} else {
		logger.Debug("[swarm] claude_model_snapshot_already_present",
			"snapshot_path", snapshotPath)
	}
	return snapshotPath
}

// reconcileStaleClaudeModelSnapshot restores the user's pre-launch Claude
// Code model if a snapshot file is present but no CC swarm sessions are
// still alive. This covers the "swarm crashed or was killed without running
// `ntm swarm stop`" path — the next `ntm swarm ...` invocation will put the
// original model back before doing anything else.
//
// Safe to call unconditionally; all branches are no-ops when there's no
// snapshot or when CC sessions are still running.
func reconcileStaleClaudeModelSnapshot(logger *slog.Logger) {
	snapshotPath, err := claudeconfig.ResolveSnapshotPath()
	if err != nil {
		return
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		return // no snapshot present → nothing to reconcile
	}
	// A snapshot exists. Only restore if there are no surviving CC swarm
	// sessions — otherwise we'd clobber a running swarm's model injection.
	alive, err := discoverSwarmSessions(ccSwarmSessionPatterns)
	if err != nil {
		logger.Warn("[swarm] reconcile_discover_sessions_failed", "error", err)
		return
	}
	if len(alive) > 0 {
		return
	}
	if err := claudeconfig.Restore(snapshotPath); err != nil {
		logger.Warn("[swarm] reconcile_restore_failed",
			"snapshot_path", snapshotPath,
			"error", err)
		return
	}
	logger.Info("[swarm] reconciled_stale_claude_model_snapshot",
		"snapshot_path", snapshotPath)
}

// restoreClaudeModelAfterSwarmStop restores the user's pre-launch Claude
// Code model value iff no CC swarm sessions remain alive after a stop.
// Called from `ntm swarm stop` after GracefulShutdown completes. Idempotent
// and safe when no snapshot exists.
func restoreClaudeModelAfterSwarmStop(logger *slog.Logger) {
	snapshotPath, err := claudeconfig.ResolveSnapshotPath()
	if err != nil {
		return
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		return
	}
	alive, err := discoverSwarmSessions(ccSwarmSessionPatterns)
	if err != nil {
		logger.Warn("[swarm] restore_discover_sessions_failed", "error", err)
		return
	}
	if len(alive) > 0 {
		logger.Info("[swarm] claude_model_restore_deferred_cc_sessions_alive",
			"remaining", len(alive))
		return
	}
	if err := claudeconfig.Restore(snapshotPath); err != nil {
		logger.Warn("[swarm] claude_model_restore_failed",
			"snapshot_path", snapshotPath,
			"error", err)
		return
	}
	logger.Info("[swarm] claude_model_restored",
		"snapshot_path", snapshotPath)
}

func newSwarmCmd() *cobra.Command {
	var (
		scanDir           string
		projects          []string
		dryRun            bool
		remote            string
		sessionsPerType   int
		panesPerSession   int
		outputPath        string
		autoRotate        bool
		forceGlobalAuth   bool
		initialPrompt     string
		promptFile        string
		promptTemplate    string
		adaptiveDelay     bool
		verifyGeometry    bool
		geometryTolerance int
		waitReady         bool
		readyTimeout      int
	)

	cmd := &cobra.Command{
		Use:   "swarm",
		Short: "Orchestrate weighted multi-project agent swarm",
		Long: `Create and manage a weighted swarm of AI agents across multiple projects.

The swarm system allocates agents based on each project's open bead count:
  - Tier 1 (≥400 beads): Heavy allocation (e.g., 4 CC, 4 Codex, 2 Gemini)
  - Tier 2 (≥100 beads): Medium allocation (e.g., 3 CC, 3 Codex, 2 Gemini)
  - Tier 3 (<100 beads): Light allocation (e.g., 1 CC, 1 Codex, 1 Gemini)

Examples:
  ntm swarm                           # Scan /dp and create swarm
  ntm swarm --scan-dir=/projects      # Scan custom directory
  ntm swarm --dry-run                 # Preview plan without executing
  ntm swarm --json                    # Launch and return a JSON execution receipt
  ntm swarm plan --json               # Return a plan without launching
  ntm swarm --projects=foo,bar        # Only include specific projects
  ntm swarm --template=review         # Inject review marching orders after launch
  ntm swarm --verify-geometry         # Ensure uniform tiled pane geometry
  ntm swarm --remote=user@host        # Execute on remote host via SSH`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSwarm(cmd.Context(), swarmOptions{
				ScanDir:           scanDir,
				Projects:          projects,
				DryRun:            dryRun,
				Remote:            remote,
				JSONOutput:        IsJSONOutput(),
				SessionsPerType:   sessionsPerType,
				PanesPerSession:   panesPerSession,
				OutputPath:        outputPath,
				AutoRotate:        autoRotate,
				ForceGlobalAuth:   forceGlobalAuth,
				InitialPrompt:     initialPrompt,
				PromptFile:        promptFile,
				PromptTemplate:    promptTemplate,
				AdaptiveDelay:     adaptiveDelay,
				VerifyGeometry:    verifyGeometry,
				GeometryTolerance: geometryTolerance,
				WaitReady:         waitReady,
				ReadyTimeout:      readyTimeout,
			})
		},
	}

	// Set default scan dir from config or /dp
	defaultScanDir := "/dp"
	if cfg != nil && cfg.Swarm.DefaultScanDir != "" {
		defaultScanDir = cfg.Swarm.DefaultScanDir
	}
	defaultSessionsPerType := 3
	if cfg != nil && cfg.Swarm.SessionsPerType > 0 {
		defaultSessionsPerType = cfg.Swarm.SessionsPerType
	}
	defaultAutoRotate := false
	if cfg != nil {
		defaultAutoRotate = cfg.Swarm.AutoRotateAccounts
	}
	// bd-6otuk: swarm.force_global_auth_clobber used to be overwritten by the
	// flag's hard-coded false default before any read (runSwarm assigns
	// opts.ForceGlobalAuth unconditionally), so the config key was a silent
	// no-op. Seeding the flag default from config makes the key live while
	// preserving the explicit flag as the override, mirroring
	// --auto-rotate-accounts above.
	defaultForceGlobalAuth := false
	if cfg != nil {
		defaultForceGlobalAuth = cfg.Swarm.ForceGlobalAuthClobber
	}

	cmd.Flags().StringVar(&scanDir, "scan-dir", defaultScanDir, "Directory to scan for projects")
	cmd.Flags().StringSliceVar(&projects, "projects", nil, "Explicit list of project paths (comma-separated)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview plan without creating sessions")
	cmd.Flags().StringVar(&remote, "remote", "", "Remote host for SSH execution (user@host)")
	cmd.Flags().IntVar(&sessionsPerType, "sessions-per-type", defaultSessionsPerType, "Number of tmux sessions per agent type (default: 3)")
	cmd.Flags().IntVar(&panesPerSession, "panes-per-session", 0, "Max panes per session (0 = auto-calculate from total agents)")
	cmd.Flags().StringVar(&outputPath, "output", "", "Write swarm plan to JSON file (optional)")
	cmd.Flags().StringVar(&initialPrompt, "prompt", "", "Initial prompt to inject into all agents after launch")
	cmd.Flags().StringVar(&promptFile, "prompt-file", "", "File containing initial prompt (mutually exclusive with --prompt)")
	cmd.Flags().StringVar(&promptTemplate, "template", "", "Marching-orders prompt template (default, review, test, or custom name with --prompt)")
	cmd.Flags().BoolVar(&adaptiveDelay, "adaptive-delay", false, "Learn prompt stagger delays from rate-limit history")
	cmd.Flags().BoolVar(&verifyGeometry, "verify-geometry", false, "Verify and rebalance uniform pane geometry after session creation")
	cmd.Flags().IntVar(&geometryTolerance, "geometry-tolerance", 2, "Maximum allowed pane width/height delta in cells for --verify-geometry")
	cmd.Flags().BoolVar(&waitReady, "wait-ready", false, "Wait for all agents to reach idle/ready state before returning")
	cmd.Flags().IntVar(&readyTimeout, "ready-timeout", 30, "Timeout in seconds for --wait-ready (default: 30)")
	cmd.PersistentFlags().BoolVar(&autoRotate, "auto-rotate-accounts", defaultAutoRotate, "Automatically rotate accounts on usage limit hit (requires caam)")
	cmd.PersistentFlags().BoolVar(&forceGlobalAuth, "force-global-auth-clobber", defaultForceGlobalAuth, "DANGEROUS: permit automatic global ~/.codex/auth.json rotation even when live Codex panes share global auth or caam lacks the safe-restore capability; bypasses account pins (#194)")

	// Add subcommands
	cmd.AddCommand(newSwarmPlanCmd())
	cmd.AddCommand(newSwarmStatusCmd())
	cmd.AddCommand(newSwarmSendCmd())
	cmd.AddCommand(newSwarmStopCmd())
	cmd.AddCommand(newSwarmLabCmd())

	return cmd
}

type swarmOptions struct {
	ScanDir           string
	Projects          []string
	DryRun            bool
	Remote            string
	JSONOutput        bool
	SessionsPerType   int
	PanesPerSession   int
	OutputPath        string
	AutoRotate        bool
	ForceGlobalAuth   bool
	InitialPrompt     string
	PromptFile        string
	PromptTemplate    string
	AdaptiveDelay     bool
	VerifyGeometry    bool
	GeometryTolerance int
	WaitReady         bool
	ReadyTimeout      int
}

// swarmReadyTimeoutOverride allows deterministic tests to exercise the full
// --wait-ready timeout path without sleeping for a full integer second.
var swarmReadyTimeoutOverride time.Duration

// SwarmPlanOutput is the JSON output format for swarm plan
type SwarmPlanOutput struct {
	robot.RobotResponse
	ScanDir         string                      `json:"scan_dir"`
	TotalCC         int                         `json:"total_cc"`
	TotalCod        int                         `json:"total_cod"`
	TotalGmi        int                         `json:"total_gmi"`
	TotalAgy        int                         `json:"total_agy"`
	TotalAgents     int                         `json:"total_agents"`
	SessionsPerType int                         `json:"sessions_per_type"`
	PanesPerSession int                         `json:"panes_per_session"`
	Allocations     []AllocationOutput          `json:"allocations"`
	Sessions        []SessionOutput             `json:"sessions"`
	DryRun          bool                        `json:"dry_run"`
	Execution       *SwarmExecutionOutput       `json:"execution,omitempty"`
	AccountRotation *SwarmAccountRotationOutput `json:"account_rotation,omitempty"`
}

// SwarmAccountRotationOutput distinguishes the requested policy from resident
// monitors that have actually acknowledged ownership and startup.
type SwarmAccountRotationOutput struct {
	Providers     []string                     `json:"providers"`
	EligiblePanes int                          `json:"eligible_panes"`
	Declined      []SwarmRotationDecline       `json:"declined"`
	Monitors      []SwarmRotationMonitorOutput `json:"monitors"`
}

type SwarmRotationDecline struct {
	Session   string `json:"session"`
	PaneIndex int    `json:"pane_index"`
	AgentType string `json:"agent_type"`
	Reason    string `json:"reason"`
}

type SwarmRotationMonitorOutput struct {
	Session    string   `json:"session"`
	Started    bool     `json:"started"`
	PID        int      `json:"pid,omitempty"`
	Generation string   `json:"generation,omitempty"`
	PaneIDs    []string `json:"pane_ids"`
	Error      string   `json:"error,omitempty"`
}

// These seams retain the shared resident implementation while command tests
// exercise receipts without starting the Go test binary recursively.
var swarmPreflightSessionMonitor = resilience.PreflightSessionMonitor
var swarmStartSessionMonitor = resilience.StartSessionMonitor
var swarmStopSessionMonitor = resilience.StopSessionMonitor

// SwarmExecutionOutput records attempted operations separately from the desired
// allocation. It remains present on cancellation and partial launch failure.
type SwarmExecutionOutput struct {
	StartedAt        time.Time                    `json:"started_at"`
	TmuxBinary       *swarm.TmuxBinaryInfo        `json:"tmux_binary,omitempty"`
	RemoteConnection *swarm.RemoteConnectionInfo  `json:"remote_connection,omitempty"`
	Sessions         []SwarmSessionCreationOutput `json:"sessions"`
	SuccessfulPanes  int                          `json:"successful_panes"`
	FailedPanes      int                          `json:"failed_panes"`
	Launch           *swarm.BatchLaunchResult     `json:"launch,omitempty"`
	Injection        *swarm.BatchInjectionResult  `json:"injection,omitempty"`
	Geometry         []SwarmGeometryOutput        `json:"geometry,omitempty"`
	Readiness        *SwarmReadinessOutput        `json:"readiness,omitempty"`
	Interrupted      bool                         `json:"interrupted"`
	Errors           []string                     `json:"errors"`
}

type SwarmGeometryOutput struct {
	Session string                `json:"session"`
	Result  *swarm.GeometryResult `json:"result,omitempty"`
	Average *swarm.PaneGeometry   `json:"average,omitempty"`
	Error   string                `json:"error,omitempty"`
}

type SwarmSessionCreationOutput struct {
	Name              string   `json:"name"`
	Created           bool     `json:"created"`
	CreationUncertain bool     `json:"creation_uncertain,omitempty"`
	PaneIDs           []string `json:"pane_ids"`
	Error             string   `json:"error,omitempty"`
}

type SwarmReadinessOutput struct {
	Ready int `json:"ready"`
	Total int `json:"total"`
}

type AllocationOutput struct {
	Project     string `json:"project"`
	Path        string `json:"path"`
	OpenBeads   int    `json:"open_beads"`
	Tier        int    `json:"tier"`
	CCAgents    int    `json:"cc_agents"`
	CodAgents   int    `json:"cod_agents"`
	GmiAgents   int    `json:"gmi_agents"`
	AgyAgents   int    `json:"agy_agents"`
	TotalAgents int    `json:"total_agents"`
}

type SessionOutput struct {
	Name      string       `json:"name"`
	AgentType string       `json:"agent_type"`
	PaneCount int          `json:"pane_count"`
	Panes     []PaneOutput `json:"panes"`
}

type PaneOutput struct {
	Index     int    `json:"index"`
	Project   string `json:"project"`
	AgentType string `json:"agent_type"`
}

func runSwarm(ctx context.Context, opts swarmOptions) (runErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	logger := slog.Default()
	out := SwarmPlanOutput{
		RobotResponse: robot.NewRobotResponse(true),
		ScanDir:       opts.ScanDir,
		Allocations:   []AllocationOutput{},
		Sessions:      []SessionOutput{},
		DryRun:        opts.DryRun,
	}
	// Own exactly one terminal JSON document, including preflight errors and
	// execution failures. JSON selects a format; only DryRun skips execution.
	defer func() {
		if !opts.JSONOutput {
			return
		}
		if runErr != nil {
			code, hint := classifyRobotExecuteError(runErr)
			if out.ErrorCode != "" {
				code = out.ErrorCode
			}
			out.RobotResponse = robot.NewErrorResponse(runErr, code, hint)
			out.Meta = robot.NewResponseMeta("swarm").WithExitCode(1)
			out.OutputFormat = robot.FormatJSON.String()
			runErr = emitJSONFailureEnvelopeWithCause(out, runErr)
			return
		}
		out.OutputFormat = robot.FormatJSON.String()
		out.Meta = robot.NewResponseMeta("swarm").WithExitCode(0)
		runErr = printSwarmJSON(out)
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	templateResolver := swarm.NewPromptInjector()
	initialPrompt, promptSource, promptPath, err := resolveSwarmPromptWithInjector(templateResolver, opts.InitialPrompt, opts.PromptFile, opts.PromptTemplate)
	if err != nil {
		return err
	}
	if opts.GeometryTolerance < 0 {
		return fmt.Errorf("%w: --geometry-tolerance cannot be negative, got %d", errCLIInvalidInput, opts.GeometryTolerance)
	}
	if promptSource == "file" {
		logger.Info("loaded initial prompt from file", "path", promptPath, "length", len(initialPrompt))
	}
	if initialPrompt != "" {
		logger.Info("initial prompt configured",
			"source", promptSource,
			"length", len(initialPrompt),
			"preview", truncate(initialPrompt, 50),
		)
	} else {
		logger.Debug("no initial prompt configured")
	}

	// Get swarm config
	swarmCfg := cfg.Swarm
	if !swarmCfg.Enabled && !opts.DryRun {
		return fmt.Errorf("swarm orchestration is disabled in config; set swarm.enabled=true or use --dry-run")
	}
	swarmCfg.AutoRotateAccounts = opts.AutoRotate
	swarmCfg.ForceGlobalAuthClobber = opts.ForceGlobalAuth
	logger.Info("account rotation configuration",
		"auto_rotate_accounts", swarmCfg.AutoRotateAccounts,
		"force_global_auth_clobber", swarmCfg.ForceGlobalAuthClobber)

	if opts.SessionsPerType < 1 {
		return fmt.Errorf("%w: --sessions-per-type must be at least 1, got %d", errCLIInvalidInput, opts.SessionsPerType)
	}
	if opts.SessionsPerType > 10 {
		logger.Warn("high sessions-per-type may impact performance", "value", opts.SessionsPerType)
	}
	swarmCfg.SessionsPerType = opts.SessionsPerType

	if opts.PanesPerSession < 0 {
		return fmt.Errorf("%w: --panes-per-session cannot be negative, got %d", errCLIInvalidInput, opts.PanesPerSession)
	}
	if opts.PanesPerSession > 20 {
		logger.Warn("high panes-per-session may impact performance", "value", opts.PanesPerSession)
	}
	swarmCfg.PanesPerSession = opts.PanesPerSession
	if opts.PanesPerSession > 0 {
		logger.Info("session configuration", "sessions_per_type", opts.SessionsPerType, "panes_per_session", opts.PanesPerSession, "mode", "manual")
	} else {
		logger.Info("session configuration", "sessions_per_type", opts.SessionsPerType, "panes_per_session", "auto", "mode", "auto-calculate")
	}

	// Discover projects
	projects, err := discoverProjectsContext(ctx, opts.ScanDir, opts.Projects)
	if err != nil {
		return fmt.Errorf("failed to discover projects: %w", err)
	}

	if len(projects) == 0 {
		out.ErrorCode = robot.ErrCodeNotFound
		return fmt.Errorf("no projects found in %s; add a project or pass --projects", opts.ScanDir)
	}

	// Calculate allocations
	calc := swarm.NewAllocationCalculator(&swarmCfg)
	plan := calc.GenerateSwarmPlan(opts.ScanDir, projects)
	logger.Info("calculated panes per session",
		"sessions_per_type", plan.SessionsPerType,
		"panes_per_session", plan.PanesPerSession,
	)

	// A manual --panes-per-session can be too small to hold the allocation.
	// The session grid is then smaller than the agent list and the leftover
	// agents are silently dropped, while the plan still reports the full
	// count — so the operator sees "Total Agents: 20", launches, gets 6, and
	// nothing anywhere says 14 were discarded. Refuse instead, naming the
	// arithmetic, so the mismatch is fixed before any session is created.
	if plan.PlannedAgents < plan.TotalAgents {
		return fmt.Errorf(
			"--panes-per-session=%d x --sessions-per-type=%d holds %d agents per type, which cannot fit the allocation of %d agents (only %d would launch); raise --panes-per-session or --sessions-per-type, or omit --panes-per-session to size it automatically",
			plan.PanesPerSession, plan.SessionsPerType, plan.PanesPerSession*plan.SessionsPerType,
			plan.TotalAgents, plan.PlannedAgents,
		)
	}

	if opts.OutputPath != "" {
		if err := writePlanToFile(plan, opts.OutputPath); err != nil {
			return fmt.Errorf("write plan: %w", err)
		}
		logger.Info("swarm plan written", "path", opts.OutputPath)
	}

	// Build output
	out = buildSwarmPlanOutput(plan, opts.DryRun)

	// Pretty print plan
	if !opts.JSONOutput {
		printSwarmPlan(out)
	}

	if opts.DryRun {
		if !opts.JSONOutput {
			output.PrintInfo("Dry run - no sessions created")
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var rotation *swarmRotationPlan
	if opts.AutoRotate {
		rotation, err = prepareSwarmAccountRotation(ctx, plan, opts)
		if rotation != nil {
			out.AccountRotation = rotation.output
		}
		if err != nil {
			return fmt.Errorf("account rotation preflight: %w", err)
		}
	}

	staggerDelay := time.Duration(swarmCfg.StaggerDelayMs) * time.Millisecond
	if staggerDelay < 0 {
		staggerDelay = 0
	}

	// Create a tmux session orchestrator (local or remote).
	var sessOrch *swarm.SessionOrchestrator
	if opts.Remote != "" {
		sessOrch = swarm.NewRemoteSessionOrchestrator(opts.Remote)
		sessOrch.StaggerDelay = staggerDelay
		if !opts.JSONOutput {
			output.PrintInfof("Creating swarm on remote host: %s", sessOrch.RemoteHost())
		}
	} else {
		sessOrch = swarm.NewSessionOrchestrator()
		sessOrch.StaggerDelay = staggerDelay
	}

	var tmuxBinInfo *swarm.TmuxBinaryInfo
	var remoteConnInfo *swarm.RemoteConnectionInfo
	if sessOrch.IsRemote() {
		if err := sessOrch.TestConnection(); err != nil {
			return fmt.Errorf("remote connection preflight (%s): %w", sessOrch.RemoteHost(), err)
		}
		remoteConnInfo = sessOrch.GetRemoteConnectionInfo()
		if !remoteConnInfo.Connected {
			return fmt.Errorf("remote tmux verification failed on %s: %s", sessOrch.RemoteHost(), remoteConnInfo.Error)
		}
	} else {
		tmuxPath, err := sessOrch.VerifyTmuxBinary()
		if err != nil {
			return err
		}
		tmuxBinInfo = sessOrch.GetTmuxBinaryInfo()
		logger.Debug("verified local tmux binary", "path", tmuxPath, "available", tmuxBinInfo.Available)
	}

	// Derive a concrete tmux client for follow-up actions.
	tmuxClient := sessOrch.TmuxClient
	if tmuxClient == nil {
		tmuxClient = tmux.DefaultClient
	}

	cmdBuilder := swarm.NewLaunchCommandBuilder().WithLogger(logger)
	// Claude panes carry ntm's PreToolUse hooks (safety policy, dcg, rch) as
	// --settings, as spawn and add do; the `cc` alias forwards arguments. The
	// hook commands name local binaries, so a remote swarm does not get them.
	if claudeSettings := policy.ClaudeAgentLaunchSettings(cfg).Settings; claudeSettings != "" && !sessOrch.IsRemote() {
		cmdBuilder.WithAgentArgs("cc", []string{"--settings", tmux.ShellQuote(claudeSettings)})
	}

	paneLauncher := swarm.NewPaneLauncherWithClient(tmuxClient).
		WithLogger(logger).
		WithValidatePaths(!sessOrch.IsRemote()).
		WithCmdBuilder(cmdBuilder)
	// Honor each project's recorded OpenAI cooldown before launching Codex, as
	// spawn and add do. Remote project paths do not name local history files.
	paneLauncher.RateLimitHistory = !sessOrch.IsRemote()
	if rotation != nil {
		paneLauncher.BuildLaunchSpec = rotation.launchSpec
	}

	promptInjector := swarm.NewPromptInjectorWithClient(tmuxClient).
		WithLogger(logger).
		WithStaggerDelay(staggerDelay)
	promptInjector.SessionOrchestrator = sessOrch
	if opts.PromptTemplate != "" && (opts.InitialPrompt != "" || opts.PromptFile != "") {
		promptInjector.SetTemplate(strings.TrimSpace(opts.PromptTemplate), initialPrompt)
	}
	if opts.AdaptiveDelay && !sessOrch.IsRemote() {
		tracker := ratelimit.NewRateLimitTracker(opts.ScanDir)
		_ = tracker.LoadFromDir(opts.ScanDir)
		promptInjector.WithRateLimitTracker(tracker).WithAdaptiveDelay(true)
	}

	executor := &swarm.SwarmOrchestrator{
		SessionOrchestrator: sessOrch,
		PaneLauncher:        paneLauncher,
		PromptInjector:      promptInjector,
		Logger:              logger,
		StaggerDelay:        staggerDelay,
	}
	// Reconcile any stale Claude Code model snapshot from a previous swarm
	// that crashed / was killed before its shutdown path ran. Safe no-op when
	// there's nothing to reconcile (issue #110).
	reconcileStaleClaudeModelSnapshot(logger)

	// Snapshot the user's pre-launch Claude Code model selection so that
	// shutdown paths (graceful stop, crash recovery, next-launch reconcile)
	// can restore it. Non-fatal on failure (issue #110).
	_ = snapshotClaudeModelForSwarm(plan, logger)

	execResult, err := executor.Execute(ctx, plan, initialPrompt)
	out.Execution = buildSwarmExecutionOutput(execResult, err)
	if out.Execution != nil {
		out.Execution.TmuxBinary = tmuxBinInfo
		out.Execution.RemoteConnection = remoteConnInfo
	}
	if opts.VerifyGeometry && execResult != nil && execResult.Sessions != nil && out.Execution != nil {
		tolerance := opts.GeometryTolerance
		for _, createdSess := range execResult.Sessions.Sessions {
			if createdSess.Error != nil || !createdSess.Created {
				continue
			}
			geomEntry := SwarmGeometryOutput{Session: createdSess.SessionName}
			geomRes, geomErr := sessOrch.EnsureUniformGeometry(createdSess.SessionName, tolerance)
			if geomErr != nil {
				geomEntry.Error = geomErr.Error()
			} else {
				geomEntry.Result = geomRes
			}
			if avg, avgErr := sessOrch.GetAverageGeometry(createdSess.SessionName); avgErr == nil {
				geomEntry.Average = avg
			}
			out.Execution.Geometry = append(out.Execution.Geometry, geomEntry)
			if !opts.JSONOutput && geomRes != nil {
				output.PrintInfof("Session %s geometry: uniform=%t (max delta %dx%d)",
					createdSess.SessionName, geomRes.IsUniform, geomRes.MaxWidthDelta, geomRes.MaxHeightDelta)
			}
		}
	}
	if rotation != nil && execResult != nil && execResult.Launch != nil {
		if monitorErr := rotation.startMonitors(ctx, execResult.Launch); monitorErr != nil {
			out.Execution.Errors = append(out.Execution.Errors, monitorErr.Error())
			out.Execution.Interrupted = out.Execution.Interrupted || errors.Is(monitorErr, context.Canceled) || errors.Is(monitorErr, context.DeadlineExceeded)
			err = errors.Join(err, monitorErr)
		}
		if !opts.JSONOutput {
			for _, monitor := range rotation.output.Monitors {
				if monitor.Started {
					output.PrintSuccessf("Account rotation monitor ready for %s (PID %d)", monitor.Session, monitor.PID)
				} else {
					output.PrintWarningf("Account rotation monitor for %s: %s", monitor.Session, monitor.Error)
				}
			}
			for _, declined := range rotation.output.Declined {
				output.PrintWarningf("Account rotation unavailable for %s pane %d: %s", declined.Session, declined.PaneIndex, declined.Reason)
			}
		}
	}

	// Report results
	if !opts.JSONOutput && execResult != nil && execResult.Sessions != nil {
		output.PrintSuccessf("Created %d sessions with %d/%d panes",
			len(execResult.Sessions.Sessions), execResult.Sessions.SuccessfulPanes, execResult.Sessions.TotalPanes)

		if execResult.Sessions.FailedPanes > 0 {
			output.PrintWarningf("%d panes failed to create", execResult.Sessions.FailedPanes)
			for _, err := range execResult.Sessions.Errors {
				fmt.Fprintf(os.Stderr, "  %v\n", err)
			}
		}
	}

	if !opts.JSONOutput && execResult != nil && execResult.Launch != nil {
		output.PrintSuccessf("Launched agents: %d succeeded, %d failed", execResult.Launch.Successful, execResult.Launch.Failed)
		if execResult.Launch.Failed > 0 {
			output.PrintWarningf("%d agents failed to launch (see logs)", execResult.Launch.Failed)
		}
	}

	if !opts.JSONOutput && execResult != nil && initialPrompt != "" && execResult.Injection != nil {
		output.PrintSuccessf("Injected initial prompt: %d succeeded, %d failed", execResult.Injection.Successful, execResult.Injection.Failed)
		if execResult.Injection.Failed > 0 {
			output.PrintWarningf("%d panes failed prompt injection (see logs)", execResult.Injection.Failed)
		}
	}
	if err != nil {
		return err
	}
	if err := swarmExecutionFailure(execResult); err != nil {
		return err
	}

	// Phase 4 (optional): Wait for agents to reach idle/ready state.
	// This gates external callers (e.g., --robot-send) from sending prompts
	// before agents have fully initialized their TUIs.
	if opts.WaitReady && execResult.Launch != nil {
		timeout := time.Duration(opts.ReadyTimeout) * time.Second
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		if swarmReadyTimeoutOverride > 0 {
			timeout = swarmReadyTimeoutOverride
		}
		if !opts.JSONOutput {
			output.PrintInfof("Waiting for agents to reach ready state (timeout: %s)...", timeout)
		}
		ready, total := waitForSwarmAgentsReady(ctx, execResult.Launch, tmuxClient, timeout, logger)
		out.Execution.Readiness = &SwarmReadinessOutput{Ready: ready, Total: total}
		if err := ctx.Err(); err != nil {
			out.Execution.Interrupted = true
			out.Execution.Errors = append(out.Execution.Errors, err.Error())
			return err
		}
		if ready != total {
			err := fmt.Errorf("%d/%d agents reached ready state: %w", ready, total, context.DeadlineExceeded)
			out.Execution.Errors = append(out.Execution.Errors, err.Error())
			return err
		}
		if !opts.JSONOutput {
			output.PrintSuccessf("All %d agents are ready", total)
		}
	}

	return nil
}

func buildSwarmExecutionOutput(result *swarm.SwarmOrchestrationResult, cause error) *SwarmExecutionOutput {
	if result == nil {
		return nil
	}
	out := &SwarmExecutionOutput{
		StartedAt:   result.StartedAt,
		Sessions:    []SwarmSessionCreationOutput{},
		Launch:      result.Launch,
		Injection:   result.Injection,
		Interrupted: errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded),
		Errors:      []string{},
	}
	if result.Sessions != nil {
		out.SuccessfulPanes = result.Sessions.SuccessfulPanes
		out.FailedPanes = result.Sessions.FailedPanes
		for _, session := range result.Sessions.Sessions {
			created := SwarmSessionCreationOutput{
				Name:              session.SessionName,
				Created:           session.Created,
				CreationUncertain: session.CreationUncertain,
				PaneIDs:           append([]string{}, session.PaneIDs...),
			}
			if session.Error != nil {
				created.Error = session.Error.Error()
			}
			out.Sessions = append(out.Sessions, created)
		}
	}
	for _, err := range result.Errors {
		if err != nil {
			out.Errors = append(out.Errors, err.Error())
		}
	}
	if cause != nil {
		out.Errors = append(out.Errors, cause.Error())
	}
	return out
}

func swarmExecutionFailure(result *swarm.SwarmOrchestrationResult) error {
	if result == nil || result.Sessions == nil || result.Launch == nil {
		return fmt.Errorf("swarm execution did not complete")
	}
	if len(result.Errors) > 0 {
		return errors.Join(result.Errors...)
	}
	if result.Sessions.FailedPanes > 0 || result.Launch.Failed > 0 {
		return fmt.Errorf("swarm launch incomplete: %d panes failed creation, %d agents failed launch", result.Sessions.FailedPanes, result.Launch.Failed)
	}
	if result.Injection != nil && result.Injection.Failed > 0 {
		return fmt.Errorf("initial prompt injection failed for %d panes", result.Injection.Failed)
	}
	return nil
}

func resolveSwarmInitialPrompt(prompt, promptFile string) (resolved string, source string, path string, err error) {
	if prompt != "" && promptFile != "" {
		return "", "", "", fmt.Errorf("--prompt and --prompt-file are mutually exclusive")
	}
	if promptFile != "" {
		data, readErr := readBoundedPromptFile(promptFile, "prompt file")
		if readErr != nil {
			return "", "", "", fmt.Errorf("read prompt file %q: %w", promptFile, readErr)
		}
		return string(data), "file", promptFile, nil
	}
	if prompt != "" {
		return prompt, "flag", "", nil
	}
	return "", "", "", nil
}

func resolveSwarmPromptWithInjector(injector *swarm.PromptInjector, prompt, promptFile, templateName string) (resolved string, source string, path string, err error) {
	resolved, source, path, err = resolveSwarmInitialPrompt(prompt, promptFile)
	if err != nil {
		return "", "", "", err
	}
	templateName = strings.TrimSpace(templateName)
	if templateName == "" {
		return resolved, source, path, nil
	}
	if injector == nil {
		injector = swarm.NewPromptInjector()
	}
	if resolved != "" {
		injector.SetTemplate(templateName, resolved)
		return injector.GetTemplate(templateName), "template:" + templateName, path, nil
	}
	if _, ok := injector.Templates[templateName]; !ok {
		return "", "", "", fmt.Errorf("%w: unknown swarm prompt template %q (expected default, review, or test, or supply --prompt/--prompt-file to define it)", errCLIInvalidInput, templateName)
	}
	return injector.GetTemplate(templateName), "template:" + templateName, "", nil
}

// discoverProjectsContext finds projects with bead counts using BeadScanner.
func discoverProjectsContext(ctx context.Context, scanDir string, explicitProjects []string) ([]swarm.ProjectBeadCount, error) {
	var opts []swarm.BeadScannerOption

	if len(explicitProjects) > 0 {
		opts = append(opts, swarm.WithExplicitProjects(explicitProjects))
	}

	scanner := swarm.NewBeadScanner(scanDir, opts...)
	result, err := scanner.Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("scan projects: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return result.Projects, nil
}

func buildSwarmPlanOutput(plan *swarm.SwarmPlan, dryRun bool) SwarmPlanOutput {
	out := SwarmPlanOutput{
		RobotResponse:   robot.NewRobotResponse(true),
		ScanDir:         plan.ScanDir,
		TotalCC:         plan.TotalCC,
		TotalCod:        plan.TotalCod,
		TotalGmi:        plan.TotalGmi,
		TotalAgy:        plan.TotalAgy,
		TotalAgents:     plan.TotalAgents,
		SessionsPerType: plan.SessionsPerType,
		PanesPerSession: plan.PanesPerSession,
		Allocations:     make([]AllocationOutput, 0, len(plan.Allocations)),
		Sessions:        make([]SessionOutput, 0, len(plan.Sessions)),
		DryRun:          dryRun,
	}
	out.OutputFormat = robot.FormatJSON.String()

	for _, alloc := range plan.Allocations {
		out.Allocations = append(out.Allocations, AllocationOutput{
			Project:     alloc.Project.Name,
			Path:        alloc.Project.Path,
			OpenBeads:   alloc.Project.OpenBeads,
			Tier:        alloc.Project.Tier,
			CCAgents:    alloc.CCAgents,
			CodAgents:   alloc.CodAgents,
			GmiAgents:   alloc.GmiAgents,
			AgyAgents:   alloc.AgyAgents,
			TotalAgents: alloc.TotalAgents,
		})
	}

	for _, sess := range plan.Sessions {
		sessOut := SessionOutput{
			Name:      sess.Name,
			AgentType: sess.AgentType,
			PaneCount: sess.PaneCount,
			Panes:     make([]PaneOutput, 0, len(sess.Panes)),
		}
		for _, pane := range sess.Panes {
			sessOut.Panes = append(sessOut.Panes, PaneOutput{
				Index:     pane.Index,
				Project:   pane.Project,
				AgentType: pane.AgentType,
			})
		}
		out.Sessions = append(out.Sessions, sessOut)
	}

	return out
}

func printSwarmPlan(out SwarmPlanOutput) {
	printSwarmHeader("Swarm Plan")
	fmt.Printf("  Scan Directory: %s\n", out.ScanDir)
	fmt.Printf("  Total Agents:   %d (CC: %d, Codex: %d, Gemini: %d, Antigravity: %d)\n",
		out.TotalAgents, out.TotalCC, out.TotalCod, out.TotalGmi, out.TotalAgy)
	fmt.Printf("  Sessions:       %d per type, %d panes max each\n",
		out.SessionsPerType, out.PanesPerSession)
	fmt.Println()

	printSwarmHeader("Project Allocations")
	for _, alloc := range out.Allocations {
		tierStr := fmt.Sprintf("T%d", alloc.Tier)
		fmt.Printf("  %-20s [%s] %d beads → CC:%d Cod:%d Gmi:%d Agy:%d\n",
			alloc.Project, tierStr, alloc.OpenBeads,
			alloc.CCAgents, alloc.CodAgents, alloc.GmiAgents, alloc.AgyAgents)
	}
	fmt.Println()

	printSwarmHeader("Sessions")
	for _, sess := range out.Sessions {
		fmt.Printf("  %s (%d panes)\n", sess.Name, sess.PaneCount)
	}
}

func printSwarmHeader(title string) {
	fmt.Printf("\n\033[1m%s\033[0m\n", title)
}

func printSwarmJSON(v interface{}) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writePlanToFile(plan *swarm.SwarmPlan, path string) error {
	if plan == nil {
		return fmt.Errorf("plan cannot be nil")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}

	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal plan: %w", err)
	}

	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		os.Remove(tmpPath) // best-effort cleanup
		return err
	}
	defer os.Remove(tmpPath) // cleaned up if Rename fails or panics

	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return nil
}

// Subcommand: swarm plan
func newSwarmPlanCmd() *cobra.Command {
	var (
		scanDir         string
		projects        []string
		sessionsPerType int
		panesPerSession int
	)

	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Preview swarm allocation plan without executing",
		RunE: func(cmd *cobra.Command, args []string) error {
			autoRotate, err := cmd.Flags().GetBool("auto-rotate-accounts")
			if err != nil {
				return err
			}
			return runSwarm(cmd.Context(), swarmOptions{
				ScanDir:         scanDir,
				Projects:        projects,
				DryRun:          true,
				JSONOutput:      IsJSONOutput(),
				AutoRotate:      autoRotate,
				SessionsPerType: sessionsPerType,
				PanesPerSession: panesPerSession,
			})
		},
	}

	defaultScanDir := "/dp"
	if cfg != nil && cfg.Swarm.DefaultScanDir != "" {
		defaultScanDir = cfg.Swarm.DefaultScanDir
	}
	defaultSessionsPerType := 3
	if cfg != nil && cfg.Swarm.SessionsPerType > 0 {
		defaultSessionsPerType = cfg.Swarm.SessionsPerType
	}

	cmd.Flags().StringVar(&scanDir, "scan-dir", defaultScanDir, "Directory to scan for projects")
	cmd.Flags().StringSliceVar(&projects, "projects", nil, "Explicit list of project paths")
	cmd.Flags().IntVar(&sessionsPerType, "sessions-per-type", defaultSessionsPerType, "Number of tmux sessions per agent type")
	cmd.Flags().IntVar(&panesPerSession, "panes-per-session", 0, "Max panes per session (0 = auto-calculate from total agents)")

	return cmd
}

var swarmSessionRE = regexp.MustCompile(`^(cc|cod|gmi|agy)_agents_[0-9]+$`)

// Subcommand: swarm status
func newSwarmStatusCmd() *cobra.Command {
	var (
		remote            string
		verifyGeometry    bool
		rebalanceGeometry bool
		geometryTolerance int
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show current swarm status",
		RunE: func(cmd *cobra.Command, args []string) error {
			machineJSON := IsJSONOutput()
			var sessOrch *swarm.SessionOrchestrator
			if strings.TrimSpace(remote) != "" {
				sessOrch = swarm.NewRemoteSessionOrchestrator(strings.TrimSpace(remote))
			} else {
				sessOrch = swarm.NewSessionOrchestrator()
			}

			var tmuxBinInfo *swarm.TmuxBinaryInfo
			var remoteConnInfo *swarm.RemoteConnectionInfo
			if sessOrch.IsRemote() {
				if err := sessOrch.TestConnection(); err != nil {
					return err
				}
				if _, err := sessOrch.VerifyRemoteTmux(); err != nil {
					return err
				}
				remoteConnInfo = sessOrch.GetRemoteConnectionInfo()
			} else {
				if _, err := sessOrch.VerifyTmuxBinary(); err != nil {
					return err
				}
				tmuxBinInfo = sessOrch.GetTmuxBinaryInfo()
			}

			client := sessOrch.TmuxClient
			if client == nil {
				client = tmux.DefaultClient
			}
			sessions, err := client.ListSessions()
			if err != nil {
				return err
			}

			var swarmSessions []string
			for _, sess := range sessions {
				if swarmSessionRE.MatchString(sess.Name) {
					swarmSessions = append(swarmSessions, sess.Name)
				}
			}
			sort.Strings(swarmSessions)

			type swarmSessionStatus struct {
				Session         string                           `json:"session"`
				Health          *health.SessionHealth            `json:"health,omitempty"`
				Geometry        *swarm.GeometryResult            `json:"geometry,omitempty"`
				AverageGeometry *swarm.PaneGeometry              `json:"average_geometry,omitempty"`
				GeometryError   string                           `json:"geometry_error,omitempty"`
				Error           string                           `json:"error,omitempty"`
				AccountRotation *resilience.SessionMonitorStatus `json:"account_rotation,omitempty"`
				MonitorError    string                           `json:"monitor_error,omitempty"`
			}

			type swarmStatusOutput struct {
				CheckedAt        time.Time                   `json:"checked_at"`
				TmuxBinary       *swarm.TmuxBinaryInfo       `json:"tmux_binary,omitempty"`
				RemoteConnection *swarm.RemoteConnectionInfo `json:"remote_connection,omitempty"`
				Sessions         []swarmSessionStatus        `json:"sessions"`
				Summary          health.HealthSummary        `json:"summary"`
				OverallStatus    health.Status               `json:"overall_status"`
			}

			out := swarmStatusOutput{
				CheckedAt:        time.Now().UTC(),
				TmuxBinary:       tmuxBinInfo,
				RemoteConnection: remoteConnInfo,
				Sessions:         make([]swarmSessionStatus, 0, len(swarmSessions)),
				Summary:          health.HealthSummary{},
				OverallStatus:    health.StatusOK,
			}
			if len(swarmSessions) == 0 {
				if machineJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
				}
				output.PrintInfo("No swarm sessions found")
				return nil
			}

			statusSeverity := func(s health.Status) int {
				switch s {
				case health.StatusError:
					return 3
				case health.StatusWarning:
					return 2
				case health.StatusOK:
					return 1
				default:
					return 0
				}
			}

			for _, name := range swarmSessions {
				entry := swarmSessionStatus{Session: name}
				if rebalanceGeometry {
					if geomErr := sessOrch.RebalanceGeometry(name); geomErr != nil {
						entry.GeometryError = geomErr.Error()
					} else if geom, geomErr := sessOrch.EnsureUniformGeometry(name, geometryTolerance); geomErr != nil {
						entry.GeometryError = geomErr.Error()
					} else {
						entry.Geometry = geom
					}
					if avg, avgErr := sessOrch.GetAverageGeometry(name); avgErr == nil {
						entry.AverageGeometry = avg
					}
				} else if verifyGeometry {
					if geom, geomErr := sessOrch.VerifyGeometry(name, geometryTolerance); geomErr != nil {
						entry.GeometryError = geomErr.Error()
					} else {
						entry.Geometry = geom
					}
					if avg, avgErr := sessOrch.GetAverageGeometry(name); avgErr == nil {
						entry.AverageGeometry = avg
					}
				}

				if !sessOrch.IsRemote() {
					ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
					sessionHealth, err := health.CheckSession(ctx, name)
					cancel()
					monitorStatus, monitorErr := resilience.ReadSessionMonitorStatus(name)
					if monitorErr != nil && !os.IsNotExist(monitorErr) {
						entry.MonitorError = monitorErr.Error()
					} else if monitorStatus != nil && monitorStatus.AccountRotation {
						entry.AccountRotation = monitorStatus
					}
					if err != nil {
						entry.Error = err.Error()
						out.Sessions = append(out.Sessions, entry)
						continue
					}
					entry.Health = sessionHealth
					out.Summary.Total += sessionHealth.Summary.Total
					out.Summary.Healthy += sessionHealth.Summary.Healthy
					out.Summary.Warning += sessionHealth.Summary.Warning
					out.Summary.Error += sessionHealth.Summary.Error
					out.Summary.Unknown += sessionHealth.Summary.Unknown

					if statusSeverity(sessionHealth.OverallStatus) > statusSeverity(out.OverallStatus) {
						out.OverallStatus = sessionHealth.OverallStatus
					}
				}
				out.Sessions = append(out.Sessions, entry)
			}

			if machineJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			if sessOrch.IsRemote() {
				output.PrintInfof("Remote swarm host: %s", sessOrch.RemoteHost())
			} else {
				output.PrintInfof("Tmux binary: %s", sessOrch.TmuxBinaryPath())
			}
			output.PrintInfof("Swarm sessions: %d", len(out.Sessions))
			for _, sess := range out.Sessions {
				if sess.AccountRotation != nil {
					output.PrintInfof("  %s account rotation: %s (healthy:%t, PID:%d)", sess.Session, sess.AccountRotation.State, sess.AccountRotation.Healthy, sess.AccountRotation.PID)
				}
				if sess.MonitorError != "" {
					output.PrintWarningf("  %s account monitor status: %s", sess.Session, sess.MonitorError)
				}
				if sess.Geometry != nil {
					output.PrintInfof("  %s geometry: uniform=%t panes=%d max_delta=%dx%d",
						sess.Session, sess.Geometry.IsUniform, sess.Geometry.PaneCount,
						sess.Geometry.MaxWidthDelta, sess.Geometry.MaxHeightDelta)
				}
				if sess.GeometryError != "" {
					output.PrintWarningf("  %s geometry error: %s", sess.Session, sess.GeometryError)
				}
				if sess.Health == nil {
					if sess.Error != "" {
						output.PrintWarningf("  %s: error (%s)", sess.Session, sess.Error)
					}
					continue
				}
				output.PrintInfof("  %s: %s (ok:%d warn:%d err:%d unk:%d)",
					sess.Session,
					sess.Health.OverallStatus,
					sess.Health.Summary.Healthy,
					sess.Health.Summary.Warning,
					sess.Health.Summary.Error,
					sess.Health.Summary.Unknown,
				)
			}
			output.PrintInfof("Overall: %s (total:%d ok:%d warn:%d err:%d unk:%d)",
				out.OverallStatus,
				out.Summary.Total,
				out.Summary.Healthy,
				out.Summary.Warning,
				out.Summary.Error,
				out.Summary.Unknown,
			)
			return nil
		},
	}

	cmd.Flags().StringVar(&remote, "remote", "", "Remote host for SSH inspection (user@host)")
	cmd.Flags().BoolVar(&verifyGeometry, "verify-geometry", false, "Verify pane geometry uniformity for each swarm session")
	cmd.Flags().BoolVar(&rebalanceGeometry, "rebalance-geometry", false, "Reapply tiled layout and verify uniform geometry for each swarm session")
	cmd.Flags().IntVar(&geometryTolerance, "geometry-tolerance", 2, "Maximum allowed width/height delta in cells")

	return cmd
}

type SwarmSendOutput struct {
	robot.RobotResponse
	Source    string                      `json:"source"`
	PlanPath  string                      `json:"plan_path,omitempty"`
	Sessions  []string                    `json:"sessions,omitempty"`
	Injection *swarm.BatchInjectionResult `json:"injection"`
}

// Subcommand: swarm send
func newSwarmSendCmd() *cobra.Command {
	var (
		prompt          string
		promptFile      string
		promptTemplate  string
		planPath        string
		sessionPatterns []string
		remote          string
		staggerDelay    time.Duration
		adaptiveDelay   bool
		scanDir         string
	)

	defaultScanDir := "/dp"
	if cfg != nil && cfg.Swarm.DefaultScanDir != "" {
		defaultScanDir = cfg.Swarm.DefaultScanDir
	}
	defaultStagger := 300 * time.Millisecond
	if cfg != nil && cfg.Swarm.StaggerDelayMs > 0 {
		defaultStagger = time.Duration(cfg.Swarm.StaggerDelayMs) * time.Millisecond
	}

	cmd := &cobra.Command{
		Use:   "send",
		Short: "Broadcast marching orders or prompt templates to swarm panes",
		Long: `Broadcast a prompt, prompt file, or built-in marching-orders template (default, review, test)
across swarm agent panes.

When --plan is provided, targets are resolved from the saved SwarmPlan JSON (written by ntm swarm --output).
Otherwise, matching live swarm sessions are discovered and all non-user agent panes receive the prompt.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			machineJSON := IsJSONOutput()
			logger := slog.Default()

			var sessOrch *swarm.SessionOrchestrator
			if strings.TrimSpace(remote) != "" {
				sessOrch = swarm.NewRemoteSessionOrchestrator(strings.TrimSpace(remote))
			} else {
				sessOrch = swarm.NewSessionOrchestrator()
			}
			tmuxClient := sessOrch.TmuxClient
			if tmuxClient == nil {
				tmuxClient = tmux.DefaultClient
			}

			injector := swarm.NewPromptInjectorWithClient(tmuxClient).
				WithLogger(logger).
				WithStaggerDelay(staggerDelay)
			injector.SessionOrchestrator = sessOrch
			if adaptiveDelay && !sessOrch.IsRemote() {
				tracker := ratelimit.NewRateLimitTracker(scanDir)
				_ = tracker.LoadFromDir(scanDir)
				injector.WithRateLimitTracker(tracker).WithAdaptiveDelay(true)
			}

			resolvedPrompt, source, _, err := resolveSwarmPromptWithInjector(injector, prompt, promptFile, promptTemplate)
			if err != nil {
				return err
			}
			if strings.TrimSpace(resolvedPrompt) == "" {
				return fmt.Errorf("%w: specify --prompt, --prompt-file, or --template", errCLIInvalidInput)
			}

			out := SwarmSendOutput{
				RobotResponse: robot.NewRobotResponse(true),
				Source:        source,
				Sessions:      []string{},
			}

			if strings.TrimSpace(planPath) != "" {
				rawPlan, err := readBoundedPromptFile(planPath, "--plan")
				if err != nil {
					return fmt.Errorf("read swarm plan %q: %w", planPath, err)
				}
				var plan swarm.SwarmPlan
				if err := json.Unmarshal([]byte(rawPlan), &plan); err != nil {
					return fmt.Errorf("decode swarm plan %q: %w", planPath, err)
				}
				out.PlanPath = planPath
				for _, sess := range plan.Sessions {
					out.Sessions = append(out.Sessions, sess.Name)
				}

				var batchRes *swarm.BatchInjectionResult
				if strings.TrimSpace(promptTemplate) != "" && prompt == "" && promptFile == "" && ctx.Err() == nil {
					batchRes, err = injector.InjectSwarmWithTemplate(&plan, strings.TrimSpace(promptTemplate))
				} else {
					batchRes, err = injector.InjectSwarmWithContext(ctx, &plan, resolvedPrompt)
				}
				out.Injection = batchRes
				if err != nil {
					if machineJSON {
						code, hint := classifyRobotExecuteError(err)
						out.RobotResponse = robot.NewErrorResponse(err, code, hint)
						return emitJSONFailureEnvelopeWithCause(out, err)
					}
					return err
				}
			} else {
				patterns := sessionPatterns
				if len(patterns) == 0 {
					patterns = []string{"cc_agents_*", "cod_agents_*", "gmi_agents_*", "agy_agents_*"}
				}
				matched, err := discoverSwarmSessionsWithClient(tmuxClient, patterns)
				if err != nil {
					return fmt.Errorf("discovering swarm sessions: %w", err)
				}
				sort.Strings(matched)
				out.Sessions = matched

				agg := &swarm.BatchInjectionResult{
					Results: []swarm.InjectionResult{},
				}
				sendStart := time.Now()
				var sendErrs []error
				for _, sessName := range matched {
					res, sessErr := injector.InjectToSessionWithContext(ctx, sessName, resolvedPrompt)
					if res != nil {
						agg.TotalPanes += res.TotalPanes
						agg.Successful += res.Successful
						agg.Failed += res.Failed
						agg.Results = append(agg.Results, res.Results...)
					}
					if sessErr != nil {
						sendErrs = append(sendErrs, sessErr)
					}
				}
				agg.Duration = time.Since(sendStart)
				out.Injection = agg
				if len(sendErrs) > 0 {
					joined := errors.Join(sendErrs...)
					if machineJSON {
						code, hint := classifyRobotExecuteError(joined)
						out.RobotResponse = robot.NewErrorResponse(joined, code, hint)
						return emitJSONFailureEnvelopeWithCause(out, joined)
					}
					return joined
				}
			}

			if out.Injection != nil && out.Injection.Failed > 0 {
				failErr := fmt.Errorf("prompt injection failed for %d/%d panes", out.Injection.Failed, out.Injection.TotalPanes)
				if machineJSON {
					out.RobotResponse = robot.NewErrorResponse(failErr, robot.ErrCodeInternalError, "Inspect per-pane errors in injection.results")
					return emitJSONFailureEnvelopeWithCause(out, failErr)
				}
				return failErr
			}

			if machineJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			if out.Injection != nil {
				output.PrintSuccessf("Swarm prompt delivered: %d/%d panes succeeded", out.Injection.Successful, out.Injection.TotalPanes)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&prompt, "prompt", "", "Prompt text to send to swarm panes")
	cmd.Flags().StringVar(&promptFile, "prompt-file", "", "File containing prompt text")
	cmd.Flags().StringVar(&promptTemplate, "template", "", "Marching-orders template name (default, review, test)")
	cmd.Flags().StringVar(&planPath, "plan", "", "Optional SwarmPlan JSON file (from ntm swarm --output)")
	cmd.Flags().StringSliceVar(&sessionPatterns, "sessions", nil, "Session glob patterns when --plan is omitted")
	cmd.Flags().StringVar(&remote, "remote", "", "Remote host for SSH execution (user@host)")
	cmd.Flags().DurationVar(&staggerDelay, "stagger-delay", defaultStagger, "Delay between pane deliveries")
	cmd.Flags().BoolVar(&adaptiveDelay, "adaptive-delay", false, "Use adaptive rate-limit delays")
	cmd.Flags().StringVar(&scanDir, "scan-dir", defaultScanDir, "Directory containing rate-limit history for --adaptive-delay")

	return cmd
}

// Subcommand: swarm stop
func newSwarmStopCmd() *cobra.Command {
	var (
		force           bool
		timeout         time.Duration
		sessionPatterns []string
		skipConfirm     bool
	)

	cmd := &cobra.Command{
		Use:   "stop [session-pattern...]",
		Short: "Stop the swarm and destroy all sessions",
		Long: `Gracefully stop swarm agent sessions.

By default, discovers and stops all swarm sessions (cc_agents_*, cod_agents_*, gmi_agents_*, agy_agents_*).
Optionally specify session name patterns to stop specific sessions.

The graceful shutdown process:
  1. Stop resident monitors and wait for in-flight account recovery to finish
  2. Send exit signals to all agents (Ctrl+C for Claude, /exit for Codex, etc.)
  3. Wait for graceful timeout to allow agents to exit cleanly
  4. Destroy all tmux sessions

Examples:
  ntm swarm stop                    # Stop all swarm sessions gracefully
  ntm swarm stop --force            # Immediately destroy without graceful exit
  ntm swarm stop cc_agents_*        # Stop only Claude Code sessions
  ntm swarm stop --timeout=10s      # Wait 10s for graceful exit`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			machineJSON := IsJSONOutput()
			if machineJSON && !skipConfirm && !force {
				return robot.RobotError(
					fmt.Errorf("--json swarm stop requires explicit confirmation"),
					robot.ErrCodeInvalidFlag,
					"Pass --yes to confirm graceful shutdown or --force for immediate shutdown",
				)
			}

			// Determine which sessions to stop
			patterns := sessionPatterns
			if len(args) > 0 {
				patterns = args
			}

			// If no patterns specified, use default swarm session patterns
			if len(patterns) == 0 {
				patterns = []string{"cc_agents_*", "cod_agents_*", "gmi_agents_*", "agy_agents_*"}
			}

			// Discover matching sessions
			sessions, err := discoverSwarmSessions(patterns)
			if err != nil {
				return fmt.Errorf("discovering sessions: %w", err)
			}

			if len(sessions) == 0 {
				if machineJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(&swarm.ShutdownResult{})
				}
				output.PrintInfo("No swarm sessions found matching the specified patterns")
				return nil
			}

			if !machineJSON {
				output.PrintInfof("Found %d swarm session(s) to stop", len(sessions))
				for _, sess := range sessions {
					output.PrintInfof("  - %s", sess)
				}
			}

			// Confirm before destructive action (unless --yes or --force)
			if !skipConfirm && !force {
				var confirmed bool
				err := huh.NewConfirm().
					Title(fmt.Sprintf("Stop %d swarm session(s)?", len(sessions))).
					Description("This will terminate all agents in the selected sessions.").
					Affirmative("Yes, stop all").
					Negative("Cancel").
					Value(&confirmed).
					WithTheme(theme.HuhDestructiveTheme()).
					Run()
				if err != nil {
					return fmt.Errorf("confirmation dialog: %w", err)
				}
				if !confirmed {
					output.PrintInfo("Operation cancelled")
					return nil
				}
			}

			// Configure shutdown
			cfg := swarm.DefaultShutdownConfig()
			cfg.ForceKill = force
			if timeout > 0 {
				cfg.GracefulTimeout = timeout
			}

			// Run pre-shutdown command hooks (best-effort hook config load; failing
			// pre-shutdown hook without continue_on_error aborts shutdown).
			hookExec, hookLoadErr := hooks.NewExecutorFromMainConfig(cfgFile)
			if hookLoadErr != nil {
				slog.Warn("loading shutdown hooks failed", "error", hookLoadErr)
				hookExec = hooks.NewExecutor(nil)
			}
			shutdownHookCtx := hooks.ExecutionContext{
				SessionName: strings.Join(sessions, ","),
				AdditionalEnv: map[string]string{
					"NTM_SWARM_SESSIONS": strings.Join(sessions, ","),
				},
			}
			if hookExec.HasHooksForEvent(hooks.EventPreShutdown) {
				results, err := hookExec.RunHooksForEvent(ctx, hooks.EventPreShutdown, shutdownHookCtx)
				if err != nil {
					return fmt.Errorf("pre-shutdown hook failed: %w", err)
				}
				if hooks.AnyFailed(results) {
					slog.Warn("pre-shutdown hook failed with continue_on_error=true", "error", hooks.AllErrors(results))
				}
			}

			// Execute shutdown
			// Quiesce the resident owner before interrupting agents. Its stop
			// acknowledgment joins any in-flight failover, so shutdown cannot
			// race a delayed account switch or agent restart.
			if tmux.DefaultClient.Remote == "" {
				for _, session := range sessions {
					stopCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
					err := swarmStopSessionMonitor(stopCtx, session)
					cancel()
					if err != nil {
						return fmt.Errorf("stop account monitor for %s before shutdown: %w", session, err)
					}
				}
			}
			orchestrator := swarm.NewSwarmOrchestrator()
			result, err := orchestrator.GracefulShutdown(ctx, sessions, cfg)
			if err != nil {
				return fmt.Errorf("shutdown failed: %w", err)
			}

			// Run post-shutdown command hooks (warnings only; shutdown already completed).
			if hookExec.HasHooksForEvent(hooks.EventPostShutdown) {
				if results, hookErr := hookExec.RunHooksForEvent(ctx, hooks.EventPostShutdown, shutdownHookCtx); hookErr != nil {
					slog.Warn("post-shutdown hook failed", "error", hookErr)
				} else if hooks.AnyFailed(results) {
					slog.Warn("post-shutdown hook returned non-zero exit", "error", hooks.AllErrors(results))
				}
			}

			// Restore the user's pre-launch Claude Code model if no CC swarm
			// sessions remain alive. Idempotent and safe when no snapshot
			// was ever taken (issue #110).
			restoreClaudeModelAfterSwarmStop(slog.Default())

			// Output results
			if machineJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(result)
			}

			output.PrintInfof("Shutdown complete:")
			output.PrintInfof("  Sessions destroyed: %d", result.SessionsDestroyed)
			output.PrintInfof("  Panes signaled: %d", result.PanesKilled)
			output.PrintInfof("  Graceful exits: %d", result.GracefulExits)
			output.PrintInfof("  Duration: %s", result.Duration.Round(time.Millisecond))

			if len(result.Errors) > 0 {
				output.PrintWarningf("  Errors: %d", len(result.Errors))
				for _, e := range result.Errors {
					output.PrintWarningf("    - %v", e)
				}
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Force stop without graceful exit")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "Timeout for graceful exit")
	cmd.Flags().StringSliceVar(&sessionPatterns, "sessions", nil, "Session name patterns to stop")
	cmd.Flags().BoolVarP(&skipConfirm, "yes", "y", false, "Skip confirmation prompt")

	return cmd
}

// discoverSwarmSessions finds tmux sessions matching the given patterns.
func discoverSwarmSessions(patterns []string) ([]string, error) {
	return discoverSwarmSessionsWithClient(tmux.DefaultClient, patterns)
}

func discoverSwarmSessionsWithClient(client *tmux.Client, patterns []string) ([]string, error) {
	if client == nil {
		client = tmux.DefaultClient
	}

	// List all sessions
	allSessions, err := client.ListSessions()
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}

	// Match sessions against patterns
	var matched []string
	seen := make(map[string]bool)

	for _, pattern := range patterns {
		// Compile pattern as glob-like regex
		regexPattern := globToRegex(pattern)
		re, err := regexp.Compile("^" + regexPattern + "$")
		if err != nil {
			slog.Warn("invalid session pattern", "pattern", pattern, "error", err)
			continue
		}

		for _, sess := range allSessions {
			if seen[sess.Name] {
				continue
			}
			if re.MatchString(sess.Name) {
				matched = append(matched, sess.Name)
				seen[sess.Name] = true
			}
		}
	}

	return matched, nil
}

// globToRegex converts a glob pattern to a regex pattern.
func globToRegex(glob string) string {
	result := ""
	for _, c := range glob {
		switch c {
		case '*':
			result += ".*"
		case '?':
			result += "."
		case '.', '+', '^', '$', '(', ')', '[', ']', '{', '}', '|', '\\':
			result += "\\" + string(c)
		default:
			result += string(c)
		}
	}
	return result
}

// swarmAgentTypeToLong maps short swarm agent types to the long form used
// by the robot pattern library.
var swarmAgentTypeToLong = map[string]string{
	"cc":  "claude",
	"cod": "codex",
	"gmi": "gemini",
	"agy": "antigravity",
}

// waitForSwarmAgentsReady polls successfully launched panes until they
// show idle/ready state or the timeout expires.  Returns (readyCount, totalCount).
// This implements the readiness gate for --wait-ready (issue #61).
func waitForSwarmAgentsReady(ctx context.Context, launches *swarm.BatchLaunchResult, client *tmux.Client, timeout time.Duration, logger *slog.Logger) (int, int) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pollInterval := 500 * time.Millisecond

	// Collect all pane targets: "session:0.index"
	type paneInfo struct {
		target    string
		shortType string // "cc", "cod", "gmi", "agy" (for status package)
		longType  string // "claude", "codex", "gemini", "antigravity" (for robot patterns)
		ready     bool
	}
	var panes []paneInfo
	for _, launch := range launches.Results {
		if !launch.Success {
			continue
		}
		longType := swarmAgentTypeToLong[launch.AgentType]
		if longType == "" {
			longType = launch.AgentType
		}
		panes = append(panes, paneInfo{
			target:    launch.PaneTarget,
			shortType: launch.AgentType,
			longType:  longType,
		})
	}

	if len(panes) == 0 {
		return 0, 0
	}

	for ctx.Err() == nil {
		allReady := true
		for i := range panes {
			if panes[i].ready {
				continue
			}

			captured, err := client.CapturePaneOutputContext(ctx, panes[i].target, 50)
			if err != nil {
				allReady = false
				continue
			}

			// Check idle using both the status package (short types) and
			// robot pattern library (long types) for comprehensive detection.
			if status.DetectIdleFromOutput(captured, panes[i].shortType) ||
				robot.HasIdlePattern(captured, panes[i].longType) {
				panes[i].ready = true
				logger.Debug("agent ready", "pane", panes[i].target, "type", panes[i].shortType)
			} else {
				allReady = false
			}
		}

		if allReady {
			return len(panes), len(panes)
		}

		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}

	readyCount := 0
	for _, p := range panes {
		if p.ready {
			readyCount++
		}
	}
	return readyCount, len(panes)
}
