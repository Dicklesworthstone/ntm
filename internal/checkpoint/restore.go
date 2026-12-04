package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Restore errors
var (
	ErrSessionExists     = errors.New("session already exists (use Force option to override)")
	ErrDirectoryNotFound = errors.New("checkpoint working directory not found")
	ErrWorkingDirInvalid = errors.New("checkpoint working directory is invalid")
	ErrNoAgentsToRestore = errors.New("checkpoint contains no agents to restore")
	ErrNilCheckpoint     = errors.New("checkpoint is nil")
)

var errWorkingDirNotDirectory = errors.New("not a directory")
var errRestoreLayoutAppearance = errors.New("restored layout appearance could not be applied")
var stopRestoreSessionMonitor = resilience.StopSessionMonitor

// RestoreOptions configures how a checkpoint is restored.
type RestoreOptions struct {
	// TargetSession restores into a different tmux session without renaming the
	// stored checkpoint. Empty uses its original session. This isolates tmux
	// state, not files: use CustomDirectory for a separate working tree.
	TargetSession string
	// Force kills any existing session with the same name
	Force bool
	// SkipGitCheck skips warning about git state mismatch
	SkipGitCheck bool
	// InjectContext sends scrollback/summary to agents after spawning
	InjectContext bool
	// AllowDegradedContext permits restoration to proceed when optional pane
	// scrollback artifacts are missing on disk (including unrecorded missing
	// scrollback references), recording structured warnings while still failing
	// closed on git artifact errors, path traversal, symlinks, version
	// mismatches, extra manifest entries, or checksum mismatches on existing files.
	AllowDegradedContext bool
	// DryRun shows what would be done without making changes
	DryRun bool
	// CustomDirectory overrides the checkpoint's working directory
	CustomDirectory string
	// ValidateWorkingDir optionally confines and canonicalizes every resolved
	// directory, including pane-specific worktrees, before any session mutation.
	ValidateWorkingDir func(string) (string, error)
	// ScrollbackLines is how many lines of scrollback to inject (0 = all captured)
	ScrollbackLines int
	// Config supplies the caller's configured account launcher. Saved commands
	// and settings remain authoritative. When nil, replay loads configuration
	// from the recovery directory only if account affinity or isolation needs it.
	Config *config.Config
}

// RestoreResult contains details about what was restored.
type RestoreResult struct {
	// SessionName is the restored session name
	SessionName string
	// SourceSession is the immutable storage namespace of the checkpoint.
	SourceSession string
	// PanesRestored is the number of panes created
	PanesRestored int
	// ContextInjected indicates that scrollback was sent to at least one agent.
	// It remains false for a dry run or when no agent has captured scrollback.
	ContextInjected bool
	// ContextPanesInjected counts completed deliveries, including on partial failure.
	ContextPanesInjected int
	// Warnings contains non-fatal issues encountered
	Warnings []string
	// DryRun indicates this was a simulation
	DryRun bool
	// Stage identifies the last attempted restoration phase, including on error.
	Stage string
	// Interrupted means cancellation stopped further work, not that prior
	// mutations were undone. A partially restored session is left for inspection.
	Interrupted bool

	// Assignments contains bead-to-agent assignment state from the checkpoint (bd-32ck).
	// Empty if no assignments were captured.
	Assignments []AssignmentSnapshot
	// BVSummary contains BV triage summary from the checkpoint (bd-32ck).
	// Nil if no BV snapshot was captured.
	BVSummary *BVSnapshot
}

// Restorer handles checkpoint restoration.
type Restorer struct {
	storage *Storage
	// client overrides tmux.DefaultClient when non-nil. Production callers
	// leave it nil; tests inject a per-test client to avoid mutating globals.
	client *tmux.Client
	// stopSessionMonitor overrides stopRestoreSessionMonitor when non-nil.
	stopSessionMonitor func(context.Context, string) error
	// ctx is set only on an operation-local copy, never on a shared Restorer.
	// This keeps one implementation for the context-aware and convenience APIs.
	ctx context.Context
	// sourceSession remains the checkpoint's storage namespace when restoring
	// into another session. Like ctx, it belongs only to an operation-local copy.
	sourceSession string
	// restoredPaneIDs pins each sorted checkpoint pane to the physical pane
	// created for it. Re-reading pane positions after a pane exits must never
	// redirect its launch command or context into a different pane.
	restoredPaneIDs []string
	// launchPlans follows sortedCheckpointPanes and belongs to this restore
	// operation. Account checks complete before --force can remove a session.
	launchPlans []*resilience.AgentLaunchPlan
	// paneDirectories follows the same sorted order and holds preflighted paths.
	paneDirectories []string
}

// NewRestorer creates a new Restorer with default storage.
func NewRestorer() *Restorer {
	return &Restorer{
		storage: NewStorage(),
	}
}

// NewRestorerWithStorage creates a Restorer with custom storage.
func NewRestorerWithStorage(storage *Storage) *Restorer {
	return &Restorer{
		storage: storage,
	}
}

// RestoreFromCheckpointContext restores a session from a loaded checkpoint
// under the caller's cancellation and deadline. Cancellation prevents
// subsequent mutations; it does not kill agents already restored or roll back
// the operator-authorized replacement of a session. On a partial failure, the
// result describes progress and the error remains fatal.
func (r *Restorer) RestoreFromCheckpointContext(ctx context.Context, cp *Checkpoint, opts RestoreOptions) (*RestoreResult, error) {
	if ctx == nil {
		return nil, errors.New("restore context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cp == nil {
		return nil, ErrNilCheckpoint
	}
	client := r.tmuxClient()
	if cp.RemoteHost != "" && cp.RemoteHost != client.Remote {
		return nil, fmt.Errorf("checkpoint belongs to SSH host %q; select the same --ssh host before restoring it", cp.RemoteHost)
	}
	if client.Remote != "" && opts.ValidateWorkingDir != nil {
		return nil, fmt.Errorf("%w: SSH checkpoint paths cannot be validated against a local project", ErrWorkingDirInvalid)
	}
	if err := tmux.ValidateSessionName(cp.SessionName); err != nil {
		return nil, fmt.Errorf("invalid checkpoint source session: %w", err)
	}
	if opts.TargetSession != "" {
		if err := tmux.ValidateSessionName(opts.TargetSession); err != nil {
			return nil, fmt.Errorf("invalid restore target session: %w", err)
		}
	}
	op := *r
	op.ctx = ctx
	op.sourceSession = cp.SessionName
	op.restoredPaneIDs = nil
	op.launchPlans = nil
	op.paneDirectories = nil
	if opts.TargetSession != "" && opts.TargetSession != cp.SessionName {
		// Never rewrite the caller's checkpoint or persist a renamed copy.
		// Pane IDs and scrollback references still identify the source artifact.
		copy := *cp
		copy.SessionName = opts.TargetSession
		copy.Session.Panes = append([]PaneState(nil), cp.Session.Panes...)
		prefix := cp.SessionName + "__"
		for i := range copy.Session.Panes {
			title := copy.Session.Panes[i].Title
			if strings.HasPrefix(title, prefix) {
				copy.Session.Panes[i].Title = opts.TargetSession + "__" + strings.TrimPrefix(title, prefix)
			}
		}
		cp = &copy
	}
	workDir := cp.WorkingDir
	if opts.CustomDirectory != "" {
		workDir = opts.CustomDirectory
	}
	var finishProgress func()
	op.ctx, finishProgress = beginRestoreProgress(ctx, RestoreProgress{
		CheckpointID: cp.ID, SourceSession: op.sourceSession, Session: cp.SessionName,
		WorkingDir: effectiveRestoreDir(workDir), PlannedPanes: len(cp.Session.Panes),
	}, opts.DryRun)
	defer finishProgress()
	return op.restoreFromCheckpoint(cp, opts)
}

func (r *Restorer) tmuxClient() *tmux.Client {
	if r != nil && r.client != nil {
		return r.client
	}
	return tmux.DefaultClient
}

func (r *Restorer) operationContext() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}

func waitForRestore(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func (r *Restorer) restoreFromCheckpoint(cp *Checkpoint, opts RestoreOptions) (result *RestoreResult, retErr error) {
	ctx := r.operationContext()
	client := r.tmuxClient()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cp == nil {
		return nil, ErrNilCheckpoint
	}
	// Validate required identity, panes, and launch commands before --force can
	// kill an existing session. An empty checkpoint is not a restore.
	if err := tmux.ValidateSessionName(cp.SessionName); err != nil {
		return nil, fmt.Errorf("invalid checkpoint session name: %w", err)
	}
	if len(cp.Session.Panes) == 0 {
		return nil, ErrNoAgentsToRestore
	}
	if opts.ScrollbackLines < 0 {
		return nil, errors.New("scrollback lines must be non-negative")
	}
	if err := validateCheckpointAutomatedRelaunch(cp); err != nil {
		return nil, err
	}
	for _, pane := range cp.Session.Panes {
		agentType := tmux.ParsePaneAgentTypeOption(pane.AgentType)
		if !agentType.IsValid() && agent.IsPluginType(agentType) && pane.LaunchSpec == nil {
			return nil, fmt.Errorf("checkpoint pane %d plugin %s has no saved launch specification; relaunch it with its configured command", pane.Index, pane.AgentType)
		}
		if pane.LaunchSpec != nil {
			if client.Remote != "" && (pane.LaunchSpec.SystemPromptFile != "" || pane.LaunchSpec.CAAMProfile != "" || pane.LaunchSpec.ClaudeIsolateCredentials) {
				return nil, fmt.Errorf("checkpoint pane %d launch settings require local prompt/account/credential preflight; run recovery on the SSH host", pane.Index)
			}
			if err := pane.LaunchSpec.ValidateReplay(agentType); err != nil {
				return nil, fmt.Errorf("checkpoint pane %d launch specification: %w", pane.Index, err)
			}
		}
		if command := restorableAgentCommand(pane); command != "" {
			if _, err := tmux.SanitizePaneCommand(command); err != nil {
				return nil, fmt.Errorf("checkpoint pane %d command: %w", pane.Index, err)
			}
			if expectedPaneCommand(command) == "" {
				return nil, fmt.Errorf("checkpoint pane %d has no executable command", pane.Index)
			}
		}
	}

	result = &RestoreResult{
		SessionName:   cp.SessionName,
		SourceSession: r.sourceSession,
		DryRun:        opts.DryRun,
		Assignments:   cp.Assignments,
		BVSummary:     cp.BVSummary,
		Stage:         "validating",
	}
	for _, pane := range cp.Session.Panes {
		if command := restorableAgentCommand(pane); command != "" && pane.LaunchSpec == nil && isBareAgentRuntimeCommand(pane.Command) {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"checkpoint pane %d captured runtime %q without launch arguments; restoring %q for agent %s",
				pane.Index, strings.TrimSpace(pane.Command), command, pane.AgentType))
		}
	}
	defer func() {
		if err := ctx.Err(); err != nil {
			retErr = errors.Join(retErr, err, context.Cause(ctx))
			if result != nil {
				result.Interrupted = true
			}
		}
	}()

	// Validate saved payloads before any replacement, launch, or context
	// injection. --force authorizes replacement, never ignoring corruption.
	warnings, err := preflightCheckpointArtifacts(ctx, r.storage, cp, r.sourceSession, opts.AllowDegradedContext)
	result.Warnings = append(result.Warnings, warnings...)
	if err != nil {
		return result, err
	}

	// Surface assignment and BV summary from checkpoint (bd-32ck)
	if len(cp.Assignments) > 0 {
		slog.Info("checkpoint contains assignments",
			"session", cp.SessionName,
			"assignment_count", len(cp.Assignments))
	}
	if cp.BVSummary != nil {
		slog.Info("checkpoint contains BV summary",
			"session", cp.SessionName,
			"actionable", cp.BVSummary.ActionableCount,
			"blocked", cp.BVSummary.BlockedCount,
			"in_progress", cp.BVSummary.InProgressCount)
	}

	// Determine working directory
	workDir := cp.WorkingDir
	if opts.CustomDirectory != "" {
		workDir = opts.CustomDirectory
	}
	if client.Remote != "" && workDir == "" {
		return result, fmt.Errorf("%w: remote checkpoint has no working directory", ErrWorkingDirInvalid)
	}
	if opts.ValidateWorkingDir != nil {
		validatedDir, err := opts.ValidateWorkingDir(workDir)
		if err != nil {
			return result, fmt.Errorf("%w: %w", ErrWorkingDirInvalid, err)
		}
		workDir = validatedDir
	}
	if workDir != "" && client.Remote == "" {
		absoluteDir, err := filepath.Abs(workDir)
		if err != nil {
			return result, fmt.Errorf("%w: %w", ErrWorkingDirInvalid, err)
		}
		workDir = absoluteDir
	}

	// Validate working directory exists and is usable.
	if workDir != "" {
		if err := validateRestoreDirectory(ctx, client, workDir); err != nil {
			if opts.DryRun {
				result.Warnings = append(result.Warnings, workingDirectoryIssue(workDir, err))
			} else {
				if errors.Is(err, os.ErrNotExist) {
					return nil, fmt.Errorf("%w: %s", ErrDirectoryNotFound, workDir)
				}
				return nil, fmt.Errorf("%w: %s: %v", ErrWorkingDirInvalid, workDir, err)
			}
		}
	}
	// Resolve every saved account/profile requirement before replacing any
	// session. This phase is read-only: private Claude directories are created
	// only when the corresponding replacement pane is ready to launch.
	restoreDir := effectiveRestoreDir(workDir)
	sortedStates := sortedCheckpointPanes(cp.Session.Panes)
	r.launchPlans = make([]*resilience.AgentLaunchPlan, len(sortedStates))
	r.paneDirectories = make([]string, len(sortedStates))
	for i, pane := range sortedStates {
		directory, err := checkpointPaneDirectory(pane.WorkingDir, cp.WorkingDir, restoreDir, opts.CustomDirectory != "", client.Remote != "")
		if err != nil {
			return result, fmt.Errorf("%w: pane %d.%d: %w", ErrWorkingDirInvalid, pane.WindowIndex, pane.Index, err)
		}
		if opts.ValidateWorkingDir != nil {
			directory, err = opts.ValidateWorkingDir(directory)
			if err != nil {
				return result, fmt.Errorf("%w: pane %d.%d: %w", ErrWorkingDirInvalid, pane.WindowIndex, pane.Index, err)
			}
		}
		if pane.WorkingDir != "" {
			if err := validateRestoreDirectory(ctx, client, directory); err != nil {
				if !opts.DryRun {
					return result, fmt.Errorf("%w: pane %d.%d: %s: %w", ErrWorkingDirInvalid, pane.WindowIndex, pane.Index, directory, err)
				}
				result.Warnings = append(result.Warnings, fmt.Sprintf("pane %d.%d: %s", pane.WindowIndex, pane.Index, workingDirectoryIssue(directory, err)))
			}
		}
		r.paneDirectories[i] = directory
		if pane.LaunchSpec == nil {
			continue
		}
		plan, err := resilience.PreflightAgentLaunchSpec(ctx, opts.Config, *pane.LaunchSpec, directory)
		if err != nil {
			return result, fmt.Errorf("checkpoint pane %d launch preflight: %w", pane.Index, err)
		}
		r.launchPlans[i] = plan
	}
	// Advisory git inspection is read-only and also precedes replacement.
	if !opts.SkipGitCheck && cp.Git.Commit != "" && workDir != "" && client.Remote == "" {
		if warning := r.checkGitState(cp, workDir); warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// Do not mistake an unavailable tmux server/probe error for absence.
	exists, err := client.SessionExistsContext(ctx, cp.SessionName)
	if err != nil {
		if !opts.DryRun || ctx.Err() != nil {
			return result, fmt.Errorf("checking existing session: %w", err)
		}
		result.Warnings = append(result.Warnings, fmt.Sprintf("could not check existing session: %v", err))
	}
	if exists {
		if !opts.Force {
			return nil, ErrSessionExists
		}
		if !opts.DryRun {
			result.Stage = "stopping_existing_session"
			if _, err := runRestoreMutation(ctx, RestoreProgress{Stage: "stop_session"}, func() (string, error) {
				// Join the existing resident's actuation before replacing its
				// session. A same-name replacement must not inherit an old
				// monitor racing recovery against the new topology.
				// Residents are local; a remote target must leave them alone.
				if client.Remote == "" {
					stopMonitor := r.stopSessionMonitor
					if stopMonitor == nil {
						stopMonitor = stopRestoreSessionMonitor
					}
					if err := stopMonitor(ctx, cp.SessionName); err != nil {
						return "", fmt.Errorf("stopping session monitor: %w", err)
					}
				}
				return "", client.RunSilentContext(ctx, "kill-session", "-t", tmux.TargetSession(cp.SessionName))
			}); err != nil {
				return result, fmt.Errorf("killing existing session: %w", err)
			}
			if err := waitForRestore(ctx, 100*time.Millisecond); err != nil {
				return result, err
			}
		} else {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("would kill existing session %q", cp.SessionName))
		}
	}
	if opts.DryRun {
		result.PanesRestored = len(cp.Session.Panes)
		result.Stage = "validated"
		return result, nil
	}

	result.Stage = "creating_session"
	if err := r.createSession(cp, restoreDir); err != nil {
		result.PanesRestored = len(r.restoredPaneIDs)
		return result, fmt.Errorf("creating session (inspect for partial creation): %w", err)
	}
	result.PanesRestored = 1
	if err := ctx.Err(); err != nil {
		return result, err
	}

	result.Stage = "restoring_layout"
	panesCreated, err := r.restoreLayout(cp, restoreDir)
	result.PanesRestored = panesCreated
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("layout restoration incomplete: %v", err))
		// Layout aesthetics are best-effort, but pane creation, identity, and
		// cancellation failures cannot be reported as a fully restored session.
		if ctx.Err() != nil || !errors.Is(err, errRestoreLayoutAppearance) {
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	result.Stage = "starting_agents"
	if err := r.restoreAgents(cp, restoreDir); err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("agent restoration incomplete: %v", err))
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	if opts.InjectContext {
		result.Stage = "injecting_context"
		injected, err := r.injectContext(cp, opts.ScrollbackLines)
		result.ContextPanesInjected = injected
		result.ContextInjected = injected > 0
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("context injection failed: %v", err))
			return result, err
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	result.Stage = "selecting_active_pane"
	if err := r.restoreActivePane(cp); err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("active pane restoration failed: %v", err))
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := reportRestoreProgress(ctx, RestoreProgress{Stage: "completed", Phase: "observed", Outcome: "succeeded"}); err != nil {
		return result, err
	}
	result.Stage = "completed"
	return result, nil
}

func validateCheckpointAutomatedRelaunch(cp *Checkpoint) error {
	for _, pane := range cp.Session.Panes {
		if err := agent.AgentType(pane.AgentType).ValidateAutomatedRelaunch(); err != nil {
			return fmt.Errorf("checkpoint pane %d (%s): %w", pane.Index, pane.AgentType, err)
		}
	}
	return nil
}

// createSession creates the initial tmux session.
func (r *Restorer) createSession(cp *Checkpoint, workDir string) error {
	ctx := r.operationContext()
	client := r.tmuxClient()
	workDir = r.restoredPaneDirectory(0, workDir)
	if _, err := runRestoreMutation(ctx, RestoreProgress{Stage: "create_session"}, func() (string, error) {
		return "", client.CreateSessionContext(ctx, cp.SessionName, workDir)
	}); err != nil {
		return err
	}
	if err := waitForRestore(ctx, 100*time.Millisecond); err != nil {
		return err
	}

	// Restore the first pane's title and durable type before relaunching it.
	panes := sortedCheckpointPanes(cp.Session.Panes)
	if len(panes) > 0 {
		if err := moveInitialWindow(ctx, client, cp.SessionName, panes[0].WindowIndex); err != nil {
			return err
		}
		livePanes, err := client.GetPanesContext(ctx, cp.SessionName)
		if err != nil {
			return fmt.Errorf("getting initial restored pane: %w", err)
		}
		if len(livePanes) != 1 || livePanes[0].ID == "" {
			return fmt.Errorf("restored session %q must have exactly one identifiable initial pane", cp.SessionName)
		}
		r.restoredPaneIDs = append(r.restoredPaneIDs, livePanes[0].ID)
		firstPane := panes[0]
		event := restorePaneProgress("pane_identified", livePanes[0].ID, firstPane)
		event.Phase, event.Outcome = "observed", "succeeded"
		if err := reportRestoreProgress(ctx, event); err != nil {
			return err
		}
		if err := setRestoredPaneIdentity(ctx, client, livePanes[0].ID, firstPane.Title, firstPane.AgentType); err != nil {
			return fmt.Errorf("setting initial restored pane identity: %w", err)
		}
	}

	return nil
}

// restoreLayout creates additional panes to match the checkpoint layout.
func (r *Restorer) restoreLayout(cp *Checkpoint, workDir string) (int, error) {
	ctx := r.operationContext()
	client := r.tmuxClient()
	paneStates := sortedCheckpointPanes(cp.Session.Panes)
	if len(paneStates) == 0 {
		return 0, nil
	}

	// First pane was created with the session, so we start at 1.
	panesCreated := 1
	lastWindowIndex := paneStates[0].WindowIndex

	for i := 1; i < len(paneStates); i++ {
		if err := ctx.Err(); err != nil {
			return panesCreated, err
		}
		paneState := paneStates[i]
		paneDir := r.restoredPaneDirectory(i, workDir)
		windowTarget := fmt.Sprintf("%s:%d", cp.SessionName, paneState.WindowIndex)
		splitWindow := paneState.WindowIndex == lastWindowIndex

		paneID, err := runRestoreMutation(ctx, restorePaneProgress("create_pane", "", paneState), func() (string, error) {
			var paneID string
			var err error
			if !splitWindow {
				paneID, err = client.RunContext(ctx,
					"new-window", "-P", "-F", "#{pane_id}",
					"-t", tmux.ExactTarget(windowTarget), "-c", paneDir,
				)
				lastWindowIndex = paneState.WindowIndex
			} else {
				paneID, err = client.RunContext(ctx,
					"split-window", "-t", tmux.ExactTarget(windowTarget), "-c", paneDir,
					"-P", "-F", "#{pane_id}",
				)
			}
			paneID = strings.TrimSpace(paneID)
			if err != nil {
				return paneID, err
			}
			if paneID == "" {
				return "", fmt.Errorf("creating pane %d returned no pane ID", i)
			}
			// Retain the successful creation even if its after-checkpoint fails.
			r.restoredPaneIDs = append(r.restoredPaneIDs, paneID)
			panesCreated++
			return paneID, nil
		})
		if err != nil {
			return panesCreated, fmt.Errorf("creating pane %d: %w", i, err)
		}

		if err := setRestoredPaneIdentity(ctx, client, paneID, paneState.Title, paneState.AgentType); err != nil {
			return panesCreated, fmt.Errorf("setting pane %d identity (pane was created): %w", i, err)
		}
		if splitWindow {
			// Balance only the window being constructed so successive splits
			// do not keep halving an already tiny active pane. Keep the physical
			// pane binding/count above even if balancing or its journal fails.
			// Captured per-window geometry is applied after all panes exist.
			if _, err := runRestoreMutation(ctx, restorePaneProgress("balance_layout", paneID, paneState), func() (string, error) {
				return paneID, client.RunSilentContext(ctx, "select-layout", "-t", tmux.ExactTarget(windowTarget), "tiled")
			}); err != nil {
				return panesCreated, fmt.Errorf("balancing window after creating pane %d: %w", i, err)
			}
		}

		if err := waitForRestore(ctx, 50*time.Millisecond); err != nil {
			return panesCreated, err
		}
	}

	// Apply captured layouts after panes exist.
	if len(cp.Session.WindowLayouts) > 0 {
		if err := r.applyWindowLayouts(cp.SessionName, cp.Session.WindowLayouts); err != nil {
			return panesCreated, fmt.Errorf("%w: applying window layouts: %w", errRestoreLayoutAppearance, err)
		}
	} else if cp.Session.Layout != "" {
		if !canRestoreLegacySessionLayout(cp.Session) {
			return panesCreated, fmt.Errorf("%w: skipping legacy single layout for multi-window checkpoint; per-window layouts are missing", errRestoreLayoutAppearance)
		}
		if err := r.applyLayout(cp.SessionName, cp.Session.Layout); err != nil {
			return panesCreated, fmt.Errorf("%w: applying layout: %w", errRestoreLayoutAppearance, err)
		}
	}

	return panesCreated, ctx.Err()
}

func setRestoredPaneIdentity(ctx context.Context, client *tmux.Client, paneID, title, rawAgentType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	agentType := tmux.ParsePaneAgentTypeOption(rawAgentType)
	if agentType == tmux.AgentUnknown || agentType == tmux.AgentUser {
		if title == "" {
			return nil
		}
		return client.RunSilentContext(ctx, "select-pane", "-t", tmux.ExactTarget(paneID), "-T", title)
	}
	return client.SetPaneAgentIdentityContext(ctx, paneID, title, agentType)
}

func (r *Restorer) restoreAgents(cp *Checkpoint, workDir string) error {
	ctx := r.operationContext()
	client := r.tmuxClient()
	panes, err := client.GetPanesContext(ctx, cp.SessionName)
	if err != nil {
		return fmt.Errorf("getting panes: %w", err)
	}

	sortedStates := sortedCheckpointPanes(cp.Session.Panes)
	livePanes := make(map[string]tmux.Pane, len(panes))
	for _, pane := range panes {
		livePanes[pane.ID] = pane
	}
	attempted := 0
	launched := 0

	for i, paneState := range sortedStates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i >= len(r.restoredPaneIDs) {
			return fmt.Errorf("restored session has %d recorded panes, expected %d", len(r.restoredPaneIDs), len(sortedStates))
		}
		paneID := r.restoredPaneIDs[i]
		livePane, ok := livePanes[paneID]
		if !ok {
			return fmt.Errorf("restored pane %s disappeared before agent launch", paneID)
		}
		if livePane.RotationToken != "" || livePane.IsServicePane() {
			return fmt.Errorf("restored pane %s is claimed before agent launch", paneID)
		}

		agentCmd := restorableAgentCommand(paneState)
		if agentCmd == "" {
			continue
		}
		paneDir := r.restoredPaneDirectory(i, workDir)
		if paneState.LaunchSpec != nil {
			if i >= len(r.launchPlans) || r.launchPlans[i] == nil {
				return fmt.Errorf("checkpoint pane %d launch specification was not preflighted", paneState.Index)
			}
			// Window-local pane indices may repeat. The sorted position gives
			// each replacement an independent credential directory.
			agentCmd, err = r.launchPlans[i].Prepare(ctx, paneDir, cp.SessionName, i+1)
			if err != nil {
				return fmt.Errorf("preparing restored pane %s launch: %w", paneID, err)
			}
			var specErr error
			if livePane.PID > 0 {
				guardedCtx := tmux.WithExpectedPaneAgentType(ctx, paneState.LaunchSpec.AgentType)
				specErr = client.SetPaneLaunchSpecIfCurrentContext(guardedCtx, paneID, livePane.PID, *paneState.LaunchSpec)
			} else {
				specErr = client.SetPaneLaunchSpecContext(ctx, paneID, *paneState.LaunchSpec)
			}
			if specErr != nil {
				return fmt.Errorf("recording restored pane %s launch specification: %w", paneID, specErr)
			}
		}

		attempted++
		if err := relaunchRestoredPane(ctx, client, cp.SessionName, paneID, paneDir, agentCmd); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("checkpoint restore: failed to relaunch pane command",
				"session", cp.SessionName,
				"pane_index", paneState.Index,
				"window_index", paneState.WindowIndex,
				"agent_type", paneState.AgentType,
				"command", agentCmd,
				"error", err)
			continue
		}
		launched++
	}

	if attempted > 0 && launched == 0 {
		return fmt.Errorf("all %d agent launch attempts failed", attempted)
	}
	if launched != attempted {
		return fmt.Errorf("launched %d of %d agent panes", launched, attempted)
	}
	return ctx.Err()
}

func relaunchRestoredPane(ctx context.Context, client *tmux.Client, sessionName, paneID, workDir, agentCmd string) error {
	safeCommand, err := tmux.SanitizePaneCommand(agentCmd)
	if err != nil {
		return err
	}

	if expectedPaneCommand(agentCmd) == "" {
		return fmt.Errorf("determine expected pane command for %q", agentCmd)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Launch once. A wrapper may exec into a different executable, and an
	// observation failure is not evidence that the process failed to start.
	// Retrying respawn-pane -k would kill that potentially healthy agent.
	if _, err := runRestoreMutation(ctx, RestoreProgress{Stage: "launch_agent", PaneID: paneID}, func() (string, error) {
		// Multiple argv bypass the user's default-shell parser. The saved
		// command is a POSIX shell program, and job control lets guarded input
		// distinguish its live provider from the shell after provider exit.
		return "", client.RunSilentContext(ctx, "respawn-pane", "-k", "-c", workDir, "-t", tmux.ExactTarget(paneID),
			"/bin/sh", "-p", "-c", tmux.ForegroundShellCommand(safeCommand))
	}); err != nil {
		return fmt.Errorf("launching pane %s (inspect before retrying): %w", paneID, err)
	}
	// Share spawn's stable process observation instead of requiring the
	// foreground executable to have the same name as its launch wrapper.
	pane, err := client.WaitForPaneProcessStartContext(ctx, sessionName, paneID)
	if err != nil {
		return fmt.Errorf("observing restored pane %s (pane was preserved): %w", paneID, err)
	}
	if pane.Dead {
		return fmt.Errorf("restored pane %s exited during startup; pane was preserved", paneID)
	}
	if err := reportRestoreProgress(ctx, RestoreProgress{Stage: "agent_started", Phase: "observed", Outcome: "succeeded", PaneID: paneID}); err != nil {
		return err
	}
	return ctx.Err()
}

func restorePaneProgress(stage, paneID string, pane PaneState) RestoreProgress {
	return RestoreProgress{
		Stage: stage, PaneID: paneID, SourcePaneID: pane.ID,
		WindowIndex: pane.WindowIndex, PaneIndex: pane.Index, AgentType: pane.AgentType,
	}
}

func expectedPaneCommand(agentCmd string) string {
	rest := strings.TrimSpace(agentCmd)
	inEnvPrefix := false
	for rest != "" {
		token, remaining := nextShellToken(rest)
		if token == "" {
			return ""
		}
		rest = strings.TrimSpace(remaining)
		baseToken := strings.ToLower(filepath.Base(trimMatchingQuotes(token)))
		if baseToken == "env" {
			inEnvPrefix = true
			continue
		}
		if baseToken == "exec" {
			continue
		}
		if inEnvPrefix && strings.HasPrefix(token, "-") {
			continue
		}
		if isShellEnvAssignment(token) {
			continue
		}
		return baseToken
	}
	return ""
}

func nextShellToken(command string) (string, string) {
	const (
		singleQuote = byte(39)
		doubleQuote = byte(34)
		backtick    = byte(96)
		backslash   = byte(92)
	)

	start := 0
	for start < len(command) && isShellWhitespace(command[start]) {
		start++
	}
	command = command[start:]
	if command == "" {
		return "", ""
	}

	inSingle := false
	inDouble := false
	inBacktick := false
	escaped := false
	commandSubstDepth := 0

	for i := 0; i < len(command); i++ {
		ch := command[i]

		if escaped {
			escaped = false
			continue
		}

		if ch == backslash && !inSingle {
			escaped = true
			continue
		}

		if inSingle {
			if ch == singleQuote {
				inSingle = false
			}
			continue
		}

		if inDouble {
			if ch == doubleQuote {
				inDouble = false
				continue
			}
		} else if inBacktick {
			if ch == backtick {
				inBacktick = false
			}
			continue
		} else {
			switch ch {
			case singleQuote:
				inSingle = true
				continue
			case doubleQuote:
				inDouble = true
				continue
			case backtick:
				inBacktick = true
				continue
			}
		}

		if !inSingle && !inBacktick && ch == '$' && i+1 < len(command) && command[i+1] == '(' {
			commandSubstDepth++
			i++
			continue
		}
		if commandSubstDepth > 0 && !inSingle && !inBacktick && ch == ')' {
			commandSubstDepth--
			continue
		}

		if commandSubstDepth == 0 && !inDouble && !inBacktick && isShellWhitespace(ch) {
			return command[:i], command[i:]
		}
	}

	return command, ""
}

func isShellWhitespace(ch byte) bool {
	return ch == ' ' || ch == byte(9) || ch == byte(10) || ch == byte(13)
}

func isShellEnvAssignment(token string) bool {
	idx := strings.IndexByte(token, '=')
	if idx <= 0 {
		return false
	}
	name := token[:idx]
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if i == 0 {
			if (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && ch != '_' {
				return false
			}
			continue
		}
		if (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}

func trimMatchingQuotes(token string) string {
	if len(token) >= 2 {
		if (token[0] == byte(39) && token[len(token)-1] == byte(39)) || (token[0] == byte(34) && token[len(token)-1] == byte(34)) {
			return token[1 : len(token)-1]
		}
	}
	return token
}

func moveInitialWindow(ctx context.Context, client *tmux.Client, sessionName string, targetWindowIndex int) error {
	if targetWindowIndex < 0 {
		return nil
	}

	currentWindowIndex, err := client.GetFirstWindowContext(ctx, sessionName)
	if err != nil {
		return fmt.Errorf("getting initial window index: %w", err)
	}
	if currentWindowIndex == targetWindowIndex {
		return nil
	}

	source := fmt.Sprintf("%s:%d", sessionName, currentWindowIndex)
	target := fmt.Sprintf("%s:%d", sessionName, targetWindowIndex)
	if err := client.RunSilentContext(ctx, "move-window", "-s", tmux.ExactTarget(source), "-t", tmux.ExactTarget(target)); err != nil {
		return fmt.Errorf("moving initial window from %s to %s: %w", source, target, err)
	}
	return nil
}

func (r *Restorer) restoreActivePane(cp *Checkpoint) error {
	ctx := r.operationContext()
	client := r.tmuxClient()
	if cp.Session.ActivePaneIndex < 0 || cp.Session.ActivePaneIndex >= len(cp.Session.Panes) {
		return nil
	}

	panes, err := client.GetPanesContext(ctx, cp.SessionName)
	if err != nil {
		return fmt.Errorf("getting panes: %w", err)
	}
	targetPane, ok := r.restoredPaneForCheckpointIndex(cp, panes, cp.Session.ActivePaneIndex)
	if !ok {
		return fmt.Errorf("saved active pane has no live restored target")
	}
	// select-pane only changes focus inside its window. new-window can leave
	// the session viewing an entirely different window. Resolve both commands
	// by the same physical pane in this session, even if windows are renumbered.
	target := tmux.ExactTarget(cp.SessionName + ":." + targetPane.ID)
	return client.RunSilentContext(ctx,
		"select-pane", "-t", target, ";", "select-window", "-t", target)
}

// applyLayout applies a tmux layout string to a session.
func (r *Restorer) applyLayout(sessionName, layout string) error {
	ctx := r.operationContext()
	client := r.tmuxClient()
	if layout == "" {
		layout = "tiled"
	}

	output, err := client.RunContext(ctx, "list-windows", "-t", tmux.TargetSession(sessionName), "-F", "#{window_index}")
	if err != nil {
		return err
	}

	for _, win := range strings.Split(strings.TrimSpace(output), "\n") {
		if win == "" {
			continue
		}
		target := fmt.Sprintf("%s:%s", sessionName, win)
		if err := client.RunSilentContext(ctx, "select-layout", "-t", tmux.ExactTarget(target), layout); err != nil {
			return err
		}
	}

	return ctx.Err()
}

func (r *Restorer) applyWindowLayouts(sessionName string, windowLayouts []WindowLayoutState) error {
	ctx := r.operationContext()
	client := r.tmuxClient()
	for _, windowLayout := range cloneWindowLayouts(windowLayouts) {
		layout := strings.TrimSpace(windowLayout.Layout)
		if layout == "" {
			layout = "tiled"
		}
		target := fmt.Sprintf("%s:%d", sessionName, windowLayout.WindowIndex)
		if err := client.RunSilentContext(ctx, "select-layout", "-t", tmux.ExactTarget(target), layout); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// injectContext sends scrollback content to restored agents.
func (r *Restorer) injectContext(cp *Checkpoint, maxLines int) (int, error) {
	ctx := r.operationContext()
	client := r.tmuxClient()
	injected := 0
	var injectionErrors []error
	for i, paneState := range cp.Session.Panes {
		if err := ctx.Err(); err != nil {
			return injected, errors.Join(append(injectionErrors, err)...)
		}
		// A user/unknown pane is restored as a shell. Its transcript is an
		// artifact to inspect, never input to submit to that shell.
		if paneState.ScrollbackFile == "" || restorableAgentCommand(paneState) == "" {
			continue
		}

		// Load scrollback content
		sourceSession := r.sourceSession
		if sourceSession == "" {
			sourceSession = cp.SessionName
		}
		content, err := r.loadPaneScrollbackForPane(sourceSession, cp.ID, paneState)
		if err != nil {
			injectionErrors = append(injectionErrors, fmt.Errorf("checkpoint pane %d scrollback: %w", paneState.Index, err))
			continue
		}

		// Truncate if maxLines specified
		if maxLines > 0 {
			content = truncateToLines(content, maxLines)
		}

		// Send as context message. The caller's context also reaches tmux's
		// buffer upload, paste, and submit delays, not just the outer loop.
		contextMsg := formatContextInjection(content, cp.CreatedAt)
		restoredIndex := restoredPaneIndexForCheckpointIndex(cp.Session.Panes, i)
		if restoredIndex < 0 || restoredIndex >= len(r.restoredPaneIDs) {
			injectionErrors = append(injectionErrors, fmt.Errorf("no restored target for checkpoint pane %d", paneState.Index))
			continue
		}
		paneID := r.restoredPaneIDs[restoredIndex]
		_, err = runRestoreMutation(ctx, restorePaneProgress("inject_context", paneID, paneState), func() (string, error) {
			// A running process may still be booting, busy, or blocked by a
			// modal. Wait after the journal flush, without typing into its UI.
			if err := waitForRestoreContextReady(ctx, client, cp.SessionName, paneID, tmux.ParsePaneAgentTypeOption(paneState.AgentType)); err != nil {
				return "", err
			}
			// Revalidate AFTER the before-checkpoint: that write can block, and
			// another process could have replaced or retagged the target meanwhile.
			panes, err := client.GetPanesContext(ctx, cp.SessionName)
			if err != nil {
				return "", fmt.Errorf("checking context target: %w", err)
			}
			targetPane, ok := r.restoredPaneForCheckpointIndex(cp, panes, i)
			if !ok {
				return "", fmt.Errorf("no restored target for checkpoint pane %d", paneState.Index)
			}
			if targetPane.Type.Canonical() != agent.AgentType(paneState.AgentType).Canonical() ||
				targetPane.Dead || targetPane.RotationToken != "" || targetPane.IsServicePane() ||
				strings.TrimSpace(targetPane.Command) == "" ||
				tmux.PaneCommandIsStarting(targetPane.Command) || targetPane.IdleShell() {
				return "", fmt.Errorf("restored pane %s is no longer a running %s agent; context was not sent", targetPane.ID, paneState.AgentType)
			}
			sendCtx := ctx
			if targetPane.PID > 0 {
				var guardErr error
				sendCtx = tmux.WithExpectedPaneAgentType(ctx, targetPane.Type)
				sendCtx, guardErr = tmux.WithPaneMutationGuard(sendCtx, targetPane.ID, targetPane.PID)
				if guardErr != nil {
					return "", fmt.Errorf("guarding context injection for pane %s: %w", targetPane.ID, guardErr)
				}
			}
			if err := client.SendBufferContext(sendCtx, targetPane.ID, contextMsg, true); err != nil {
				return "", fmt.Errorf("sending context to pane %s: %w", targetPane.ID, err)
			}
			injected++
			return targetPane.ID, nil
		})
		if err != nil {
			injectionErrors = append(injectionErrors, err)
			continue
		}
	}

	return injected, errors.Join(append(injectionErrors, ctx.Err())...)
}

func (r *Restorer) loadPaneScrollbackForPane(sessionName, checkpointID string, pane PaneState) (string, error) {
	return r.storage.LoadPaneScrollback(sessionName, checkpointID, pane)
}

// checkGitState compares current git state with checkpoint and returns a warning if different.
func (r *Restorer) checkGitState(cp *Checkpoint, workDir string) string {
	git := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(r.operationContext(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workDir
		return runGitCommand(cmd, ctx, args...)
	}
	// Check if current branch matches
	branch, err := git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "could not determine current git branch"
	}

	currentBranch := trimSpace(branch)
	if currentBranch != cp.Git.Branch {
		return fmt.Sprintf("git branch mismatch: current=%s, checkpoint=%s",
			currentBranch, cp.Git.Branch)
	}

	// Check if commit matches
	commit, err := git("rev-parse", "HEAD")
	if err != nil {
		return ""
	}

	currentCommit := trimSpace(commit)
	if currentCommit != cp.Git.Commit {
		return fmt.Sprintf("git commit mismatch: current=%s, checkpoint=%s",
			shortHash(currentCommit), shortHash(cp.Git.Commit))
	}

	return ""
}

// truncateToLines returns the last N lines of content.
func truncateToLines(content string, maxLines int) string {
	lines := splitLines(content)
	if len(lines) <= maxLines {
		return content
	}
	return joinLines(lines[len(lines)-maxLines:])
}

// splitLines splits content into lines.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// joinLines joins lines back together.
func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// trimSpace removes leading/trailing whitespace.
func trimSpace(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\n' || s[start] == '\r' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\n' || s[end-1] == '\r' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// formatContextInjection formats scrollback for injection.
func formatContextInjection(content string, checkpointTime time.Time) string {
	header := fmt.Sprintf("# Context from checkpoint (%s ago)\n\n",
		formatDuration(time.Since(checkpointTime)))
	return header + content
}

// shortHash returns the first 8 characters of a hash, or the whole string if shorter.
func shortHash(h string) string {
	if len(h) <= 8 {
		return h
	}
	return h[:8]
}

// formatDuration returns a human-readable duration.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func validateWorkingDirectory(workDir string) error {
	info, err := os.Stat(workDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errWorkingDirNotDirectory
	}
	return nil
}

func validateCheckpointDirectoryPath(directory string, remote bool) error {
	if _, err := tmux.BuildPaneCommand(directory, ":"); err != nil {
		return fmt.Errorf("invalid saved working directory: %w", err)
	}
	absolute := filepath.IsAbs(directory)
	if remote {
		absolute = path.IsAbs(directory)
	}
	if !absolute {
		return fmt.Errorf("saved working directory must be absolute: %q", directory)
	}
	return nil
}

func validateRestoreDirectory(ctx context.Context, client *tmux.Client, directory string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateCheckpointDirectoryPath(directory, client.Remote != ""); err != nil {
		return err
	}
	if client.Remote != "" {
		return client.ValidateRemoteDirectoryContext(ctx, directory)
	}
	return validateWorkingDirectory(directory)
}

// checkpointPaneDirectory preserves independent worktrees when no relocation
// was requested. Relocation keeps descendants at the same relative path, but
// refuses an external worktree rather than silently merging it into another
// checkout or continuing to use the original project.
func checkpointPaneDirectory(saved, original, target string, relocate, remote bool) (string, error) {
	if saved == "" {
		return target, nil
	}
	const workingDirToken = "${WORKING_DIR}"
	if saved == workingDirToken || strings.HasPrefix(saved, workingDirToken+"/") {
		rel := strings.TrimPrefix(strings.TrimPrefix(saved, workingDirToken), "/")
		if rel == "" {
			return target, nil
		}
		// Only canonical relative paths emitted by export may be expanded.
		// Backslashes are forbidden as well, so another platform cannot turn
		// an innocuous-looking archive entry into parent traversal.
		if strings.Contains(rel, "\\") || path.IsAbs(rel) || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") {
			return "", fmt.Errorf("invalid portable pane working directory %q", saved)
		}
		if remote {
			return path.Join(target, rel), nil
		}
		return filepath.Join(target, filepath.FromSlash(rel)), nil
	}
	if err := validateCheckpointDirectoryPath(saved, remote); err != nil {
		return "", err
	}
	if !relocate || sameCheckpointDirectory(original, target, remote) {
		return saved, nil
	}
	rel, ok := relativeCheckpointDirectory(original, saved, remote)
	if !ok {
		return "", fmt.Errorf("cannot relocate pane working directory %q outside checkpoint directory %q; restore without a directory override to preserve that worktree", saved, original)
	}
	if remote {
		return path.Join(target, rel), nil
	}
	return filepath.Join(target, rel), nil
}

func sameCheckpointDirectory(a, b string, remote bool) bool {
	if a == "" || b == "" {
		return false
	}
	if remote {
		return path.Clean(a) == path.Clean(b)
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	// A scoped server may canonicalize the selected root through a symlink;
	// that does not request relocation of external, independently saved panes.
	a, errA := filepath.EvalSymlinks(a)
	b, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && a == b
}

func relativeCheckpointDirectory(base, directory string, remote bool) (string, bool) {
	if validateCheckpointDirectoryPath(base, remote) != nil || validateCheckpointDirectoryPath(directory, remote) != nil {
		return "", false
	}
	if remote {
		base, directory = path.Clean(base), path.Clean(directory)
		if base == directory {
			return ".", true
		}
		prefix := strings.TrimSuffix(base, "/") + "/"
		if !strings.HasPrefix(directory, prefix) {
			return "", false
		}
		return strings.TrimPrefix(directory, prefix), true
	}
	rel, err := filepath.Rel(base, directory)
	within := func(rel string, err error) bool {
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	if within(rel, err) {
		return rel, true
	}
	// tmux may report the physical cwd even when the saved root uses a
	// symlink. Preserve the same descendant relationship when it can be
	// resolved; a missing original directory cannot authorize relocation.
	resolvedBase, baseErr := filepath.EvalSymlinks(base)
	resolvedDirectory, dirErr := filepath.EvalSymlinks(directory)
	if baseErr != nil || dirErr != nil {
		return "", false
	}
	rel, err = filepath.Rel(resolvedBase, resolvedDirectory)
	return rel, within(rel, err)
}

func (r *Restorer) restoredPaneDirectory(index int, fallback string) string {
	if index < len(r.paneDirectories) {
		return r.paneDirectories[index]
	}
	return fallback
}

func workingDirectoryIssue(workDir string, err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Sprintf("working directory not found: %s", workDir)
	case errors.Is(err, errWorkingDirNotDirectory):
		return fmt.Sprintf("working directory is not a directory: %s", workDir)
	default:
		return fmt.Sprintf("working directory inaccessible: %s (%v)", workDir, err)
	}
}

func effectiveRestoreDir(workDir string) string {
	if strings.TrimSpace(workDir) == "" {
		return os.TempDir()
	}
	return workDir
}

func canRestoreLegacySessionLayout(session SessionState) bool {
	return len(sessionWindowIndexesFromPanes(session.Panes)) <= 1
}

func validateSessionWindowLayouts(session SessionState) ([]string, []string) {
	windowIndexes := sessionWindowIndexesFromPanes(session.Panes)
	if len(windowIndexes) == 0 {
		return nil, nil
	}

	if len(session.WindowLayouts) == 0 {
		if session.Layout != "" && len(windowIndexes) > 1 {
			return nil, []string{"multi-window checkpoint only has a legacy single layout string; per-window layout fidelity will be lost"}
		}
		return nil, nil
	}

	validWindows := make(map[int]struct{}, len(windowIndexes))
	for _, windowIndex := range windowIndexes {
		validWindows[windowIndex] = struct{}{}
	}

	seen := make(map[int]struct{}, len(session.WindowLayouts))
	var issues []string
	for _, windowLayout := range session.WindowLayouts {
		if _, ok := seen[windowLayout.WindowIndex]; ok {
			issues = append(issues, fmt.Sprintf("duplicate window layout entry for window %d", windowLayout.WindowIndex))
			continue
		}
		seen[windowLayout.WindowIndex] = struct{}{}
		if _, ok := validWindows[windowLayout.WindowIndex]; !ok {
			issues = append(issues, fmt.Sprintf("window layout references missing window %d", windowLayout.WindowIndex))
		}
	}

	if len(windowIndexes) <= 1 {
		return issues, nil
	}
	for _, windowIndex := range windowIndexes {
		if _, ok := seen[windowIndex]; !ok {
			issues = append(issues, fmt.Sprintf("window layout missing for window %d", windowIndex))
		}
	}

	return issues, nil
}

func sortedCheckpointPanes(panes []PaneState) []PaneState {
	sorted := make([]PaneState, len(panes))
	copy(sorted, panes)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].WindowIndex != sorted[j].WindowIndex {
			return sorted[i].WindowIndex < sorted[j].WindowIndex
		}
		return sorted[i].Index < sorted[j].Index
	})
	return sorted
}

func (r *Restorer) restoredPaneForCheckpointIndex(cp *Checkpoint, panes []tmux.Pane, checkpointIndex int) (tmux.Pane, bool) {
	if checkpointIndex < 0 || checkpointIndex >= len(cp.Session.Panes) {
		return tmux.Pane{}, false
	}

	restoredIndex := restoredPaneIndexForCheckpointIndex(cp.Session.Panes, checkpointIndex)
	if restoredIndex < 0 || restoredIndex >= len(r.restoredPaneIDs) {
		return tmux.Pane{}, false
	}
	for _, pane := range panes {
		if pane.ID == r.restoredPaneIDs[restoredIndex] {
			return pane, true
		}
	}
	return tmux.Pane{}, false
}

func restoredPaneIndexForCheckpointIndex(checkpointPanes []PaneState, checkpointIndex int) int {
	if checkpointIndex < 0 || checkpointIndex >= len(checkpointPanes) {
		return -1
	}

	target := checkpointPanes[checkpointIndex]
	sorted := sortedCheckpointPanes(checkpointPanes)
	for i, candidate := range sorted {
		if sameCheckpointPane(target, candidate) {
			return i
		}
	}
	return -1
}

func sameCheckpointPane(a, b PaneState) bool {
	if a.ID != "" && b.ID != "" {
		return a.ID == b.ID
	}
	return a.WindowIndex == b.WindowIndex &&
		a.Index == b.Index &&
		a.Title == b.Title &&
		a.AgentType == b.AgentType
}

func restorableAgentCommand(pane PaneState) string {
	agentType := tmux.ParsePaneAgentTypeOption(pane.AgentType)
	if agentType == agent.AgentTypeUser || agentType == agent.AgentTypeUnknown {
		return ""
	}
	if pane.LaunchSpec != nil {
		return pane.LaunchSpec.Command
	}
	command := strings.TrimSpace(pane.Command)
	if command != "" && !looksLikeShellCommand(command) && !isBareAgentRuntimeCommand(command) {
		return command
	}

	switch agentType {
	case agent.AgentTypeClaudeCode:
		return "claude"
	case agent.AgentTypeCodex:
		return "codex"
	case agent.AgentTypeGemini:
		return "gemini"
	case agent.AgentTypeAntigravity:
		// agy's launch binary is "agy" (distinct from the gemini CLI).
		return "agy"
	case agent.AgentTypeGrok:
		// Relaunch with the official autonomous approval flag so the restored
		// pane does not block on tool approvals (GH#251 phase 2).
		return "grok --always-approve"
	case agent.AgentTypeOmp:
		// Relaunch with omp's skip-approval flag so the restored pane does
		// not block on tool approvals; omp picks its own default model.
		return "omp --auto-approve"
	case agent.AgentTypePi:
		return "pi"
	case agent.AgentTypeCursor:
		return "cursor-agent"
	case agent.AgentTypeWindsurf:
		return "windsurf"
	case agent.AgentTypeAider:
		return "aider"
	case agent.AgentTypeOpencode:
		return "opencode"
	case agent.AgentTypeOllama:
		return "ollama"
	default:
		return ""
	}
}

// Checkpoints populated from tmux retain pane_current_command, which names
// only the foreground executable. A bare interpreter is missing the script
// that made it an agent; launching it alone can open a language REPL. Explicit
// argv is different evidence and must remain intact for custom launchers.
func isBareAgentRuntimeCommand(command string) bool {
	token, remaining := nextShellToken(strings.TrimSpace(command))
	if token == "" || strings.TrimSpace(remaining) != "" {
		return false
	}
	name := strings.ToLower(filepath.Base(trimMatchingQuotes(token)))
	switch name {
	case "node", "nodejs", "bun", "deno", "npx", "npm", "python", "python2", "python3", "ruby", "perl", "uv", "uvx":
		return true
	}
	// Python processes can report their full installed minor version.
	version, python := strings.CutPrefix(name, "python")
	return python && version != "" && strings.Trim(version, "0123456789.") == ""
}

func looksLikeShellCommand(command string) bool {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}

	name := strings.ToLower(filepath.Base(fields[0]))
	switch name {
	case "sh", "bash", "zsh", "fish", "dash", "ksh", "csh", "tcsh":
		return true
	default:
		return false
	}
}
