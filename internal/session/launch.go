package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/audit"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type savedPaneLaunch struct {
	pane      PaneState
	directory string
	spec      *tmux.AgentLaunchSpec
	plan      *resilience.AgentLaunchPlan
	delivery  string
	handoff   *tmux.LaunchEnvironment
	outcome   ResumePane
}

func closeSavedLaunches(launches []savedPaneLaunch) {
	for i := range launches {
		if launches[i].handoff != nil {
			_ = launches[i].handoff.Close()
			launches[i].handoff = nil
		}
	}
}

func sortedSavedPanes(state *SessionState) []PaneState {
	panes := append([]PaneState(nil), state.Panes...)
	sort.Slice(panes, func(i, j int) bool {
		if panes[i].WindowIndex != panes[j].WindowIndex {
			return panes[i].WindowIndex < panes[j].WindowIndex
		}
		return panes[i].Index < panes[j].Index
	})
	return panes
}

// preflightSavedLaunches pins complete commands, configuration, and private
// long-command transport for every pane before topology replacement. The
// caller's saved snapshot stays immutable. Callers must close returned launches.
func preflightSavedLaunches(ctx context.Context, name string, state *SessionState, cmds AgentCommands, cfg *config.Config, resume *ResumeOptions) ([]savedPaneLaunch, error) {
	if ctx == nil {
		return nil, errors.New("session launch preflight requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("session state is nil")
	}
	if tmux.DefaultClient.Remote != "" || state.RemoteHost != "" {
		// Replay preflight reads local provider stores, account launchers,
		// prompt files, and credential configuration. None of those checks
		// proves that an SSH target can safely launch the saved command.
		return nil, errors.New("saved-session agent relaunch over SSH is unavailable; save and relaunch agents with NTM on the target host, or use topology-only restore without --launch")
	}
	if err := ValidateAutomatedRelaunch(state); err != nil {
		return nil, err
	}
	if name == "" {
		name = state.Name
	}
	if err := tmux.ValidateSessionName(name); err != nil {
		return nil, fmt.Errorf("invalid session name: %w", err)
	}
	directory, err := restoreWorkingDirectory(ctx, state.WorkDir)
	if err != nil {
		return nil, err
	}
	panes := sortedSavedPanes(state)
	launches := make([]savedPaneLaunch, len(panes))
	committed := false
	defer func() {
		if !committed {
			closeSavedLaunches(launches)
		}
	}()
	for i, pane := range panes {
		launch := &launches[i]
		launch.pane = pane
		launch.outcome = ResumePane{Index: pane.Index, WindowIndex: pane.WindowIndex, Title: pane.Title, AgentType: pane.AgentType, Action: "skipped"}
		launch.directory, err = restorePaneDirectory(ctx, pane, directory)
		if err != nil {
			return nil, fmt.Errorf("saved pane %d.%d: %w", pane.WindowIndex, pane.Index, err)
		}
		agentType := tmux.ParsePaneAgentTypeOption(pane.AgentType)
		if pane.LaunchSpec != nil {
			if err := pane.LaunchSpec.ValidateReplay(agentType); err != nil {
				return nil, fmt.Errorf("saved pane %d.%d launch settings: %w", pane.WindowIndex, pane.Index, err)
			}
			copy := *pane.LaunchSpec
			copy.OmittedEnv = append([]string(nil), pane.LaunchSpec.OmittedEnv...)
			launch.spec = &copy
		}
		if agentType == tmux.AgentUser || agentType == tmux.AgentUnknown {
			continue
		}
		command := pane.Command
		if launch.spec != nil {
			command = launch.spec.Command
		} else if command == "" {
			command = getAgentCommand(pane.AgentType, cmds)
		}
		launch.outcome.Action = "launched"
		if resume != nil && pane.HasFreshSessionBinding() {
			provider := agentsession.ResumeProvider(pane.AgentType)
			if pane.SessionProvider != "" && pane.SessionProvider != provider {
				return nil, fmt.Errorf("saved pane %d.%d resume provider %q does not match agent %q", pane.WindowIndex, pane.Index, pane.SessionProvider, pane.AgentType)
			}
			if provider != "" {
				selector := pane.SessionID
				if provider == "pi" {
					// Pi can create a new session for a missing explicit path.
					// Resolve the saved header ID in the original store before
					// replacing topology or dispatching a resume command.
					selector, err = agentsession.ResolvePiResumeSession(ctx, pane.SessionID, command, launch.directory, pane.SessionFile)
					if err != nil {
						return nil, fmt.Errorf("saved pane %d.%d pi session: %w", pane.WindowIndex, pane.Index, err)
					}
				}
				if pane.LaunchSpec == nil && pane.Command == "" {
					command = agentsession.ResumeCommand(provider, selector, resume.PreferCASR)
				} else {
					resumeOpts := agentsession.ResumeLaunchOptions{}
					if launch.spec != nil {
						resumeOpts.SystemPromptFile = launch.spec.SystemPromptFile
					}
					command, err = agentsession.ResumeLaunchCommand(provider, selector, command, resumeOpts)
					if err != nil {
						return nil, fmt.Errorf("saved pane %d.%d native resume: %w", pane.WindowIndex, pane.Index, err)
					}
				}
				launch.outcome.Action = "resumed"
				launch.outcome.SessionID, launch.outcome.Provider = pane.SessionID, provider
			}
		}
		if command == "" {
			return nil, fmt.Errorf("saved pane %d.%d (%s) has no usable launch command; provide a configured command or use topology-only restore", pane.WindowIndex, pane.Index, pane.AgentType)
		}
		if launch.spec == nil {
			launch.spec = &tmux.AgentLaunchSpec{Version: tmux.AgentLaunchSpecVersion, AgentType: agentType, Model: pane.Model}
			// Old saves carry no envelope. Preserve their existing isolation
			// policy, then record it so the next save no longer depends on defaults.
			if agentType == tmux.AgentClaude && cfg != nil && cfg.Agents.ClaudeIsolateCredentials {
				launch.spec.ClaudeIsolateCredentials = true
				launch.spec.ClaudeTokenFile, err = swarm.ResolveClaudeSetupTokenFile(cfg.Agents.ClaudeTokenFile)
				if err != nil {
					return nil, fmt.Errorf("saved pane %d.%d Claude token file: %w", pane.WindowIndex, pane.Index, err)
				}
			}
		}
		launch.spec.Command = command
		if _, err := buildRestoreCommand(launch.directory, command); err != nil {
			return nil, fmt.Errorf("saved pane %d.%d launch command: %w", pane.WindowIndex, pane.Index, err)
		}
		launch.plan, err = resilience.PreflightAgentLaunchSpec(ctx, cfg, *launch.spec, launch.directory)
		if err != nil {
			return nil, fmt.Errorf("saved pane %d.%d launch settings: %w", pane.WindowIndex, pane.Index, err)
		}
		// Preview the exact final delivery payload (including isolation,
		// AgentMail, and account wrappers) before topology replacement so
		// commands exceeding the shell input limit preflight a private FIFO.
		preview, err := launch.plan.Preview(ctx, launch.directory, name, i)
		if err != nil {
			return nil, fmt.Errorf("saved pane %d.%d launch delivery: %w", pane.WindowIndex, pane.Index, err)
		}
		delivery, err := buildRestoreCommand(launch.directory, preview)
		if err != nil {
			return nil, fmt.Errorf("saved pane %d.%d launch command: %w", pane.WindowIndex, pane.Index, err)
		}
		launch.delivery = delivery
		if len(delivery) > tmux.MaxTypedLaunchCommandBytes {
			handoff, err := tmux.NewLaunchEnvironment(ctx, nil)
			if err != nil {
				return nil, fmt.Errorf("saved pane %d.%d private launch handoff: %w", pane.WindowIndex, pane.Index, err)
			}
			launch.handoff = handoff
		}
		launch.outcome.Command = command
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	committed = true
	return launches, nil
}

// dispatchSavedLaunches uses the physical targets obtained during topology
// creation and fences launch metadata, input, and Enter against pane process
// replacement inside tmux's command queue. A failed metadata write prevents
// dispatch, and successful panes are retained when a later pane fails. Counts
// mean command dispatch, not agent-ready.
func dispatchSavedLaunches(ctx context.Context, name string, launches []savedPaneLaunch, panes []tmux.Pane) (*ResumeResult, error) {
	result := &ResumeResult{Session: name, Panes: make([]ResumePane, len(launches))}
	var failures []error
	for i := range launches {
		launch := &launches[i]
		result.Panes[i] = launch.outcome
		outcome := &result.Panes[i]
		if launch.plan == nil {
			result.Skipped++
			continue
		}
		var err error
		if i >= len(panes) {
			err = fmt.Errorf("restored session has %d pane(s); saved pane has no target", len(panes))
		} else {
			outcome.PaneID = panes[i].ID
			var command string
			if panes[i].PID <= 0 {
				err = fmt.Errorf("pane %s has no recorded process identity before launch", panes[i].ID)
			}
			if err == nil {
				// Position is unique across windows; tmux pane indices are not.
				command, err = launch.plan.Prepare(ctx, launch.directory, name, i)
			}
			if err == nil {
				command, err = buildRestoreCommand(launch.directory, command)
			}
			if err == nil && command != launch.delivery {
				err = errors.New("saved launch preparation changed after delivery preflight; launch was withheld")
			}
			if err == nil {
				err = validateSavedLaunchTarget(ctx, name, panes[i], launch.spec.AgentType)
			}
			if err == nil {
				err = tmux.DefaultClient.SetPaneAgentTypeIfCurrentContext(ctx, panes[i].ID, panes[i].PID, launch.spec.AgentType)
			}
			guardedCtx := tmux.WithExpectedPaneAgentType(ctx, launch.spec.AgentType)
			if err == nil {
				persistedSpec := *launch.spec
				if persistedSpec.ClaudeIsolateCredentials {
					persistedSpec.ClaudeIsolationKey = strconv.Itoa(i)
				}
				err = tmux.DefaultClient.SetPaneLaunchSpecIfCurrentContext(guardedCtx, panes[i].ID, panes[i].PID, persistedSpec)
			}
			if err == nil {
				if launch.handoff != nil {
					err = launch.handoff.SendIfCurrent(guardedCtx, panes[i].ID, command, true, launch.spec.AgentType, panes[i].PID)
				} else {
					err = tmux.DefaultClient.SendKeysForAgentIfCurrentContext(guardedCtx, panes[i].ID, command, true, launch.spec.AgentType, panes[i].PID, true)
				}
			}
		}
		if launch.handoff != nil {
			_ = launch.handoff.Close()
			launch.handoff = nil
		}
		if err != nil {
			outcome.Action, outcome.Error = "failed", err.Error()
			result.Failed++
			failures = append(failures, fmt.Errorf("pane %d.%d agent dispatch: %w", launch.pane.WindowIndex, launch.pane.Index, err))
			slog.Warn("saved session pane launch failed",
				"session", name,
				"pane", outcome.PaneID,
				"window_index", outcome.WindowIndex,
				"pane_index", outcome.Index,
				"harness", outcome.AgentType,
				"error", err,
			)
		} else if outcome.Action == "resumed" {
			result.Resumed++
		} else {
			result.Launched++
		}
		_ = audit.LogEvent(name, audit.EventTypeSpawn, audit.ActorSystem, "session.restore.agent", map[string]interface{}{
			"pane_id": outcome.PaneID, "pane_index": outcome.Index, "window_index": outcome.WindowIndex,
			"agent_type": outcome.AgentType, "action": outcome.Action, "error": outcome.Error,
		}, nil)
	}
	if len(failures) != 0 {
		return result, fmt.Errorf("launched %d of %d agent(s) in session %q: %w", result.Launched+result.Resumed, result.Launched+result.Resumed+result.Failed, name, errors.Join(failures...))
	}
	return result, nil
}

func checkSavedLaunchTargetPane(panes []tmux.Pane, expected tmux.Pane, canonicalTarget tmux.AgentType) (*tmux.Pane, error) {
	for i := range panes {
		pane := &panes[i]
		if pane.ID != expected.ID {
			continue
		}
		if pane.PID != expected.PID {
			return nil, fmt.Errorf("pane %s changed process or agent identity before launch", expected.ID)
		}
		if expected.Type != tmux.AgentUnknown && expected.Type != tmux.AgentUser && pane.Type != expected.Type {
			return nil, fmt.Errorf("pane %s changed process or agent identity before launch", expected.ID)
		}
		if pane.Type != tmux.AgentUnknown && pane.Type != tmux.AgentUser &&
			canonicalTarget != tmux.AgentUnknown && canonicalTarget != tmux.AgentUser && pane.Type != canonicalTarget {
			return nil, fmt.Errorf("pane %s changed process or agent identity before launch", expected.ID)
		}
		if pane.Dead || pane.RotationToken != "" || pane.IsServicePane() {
			return nil, fmt.Errorf("pane %s is dead or claimed before launch", expected.ID)
		}
		return pane, nil
	}
	return nil, fmt.Errorf("pane %s disappeared before launch", expected.ID)
}

func validateSavedLaunchTarget(ctx context.Context, session string, expected tmux.Pane, targetType tmux.AgentType) error {
	if expected.PID <= 0 {
		return fmt.Errorf("pane %s has no recorded process identity before launch", expected.ID)
	}
	canonicalTarget := tmux.ParsePaneAgentTypeOption(string(targetType))

	// Verify presence, PID, agent type, liveness, and claims FIRST so a replaced,
	// dead, or claimed pane fails closed immediately rather than waiting 3s inside
	// ValidatePaneLaunchBaselineLiveContext.
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		return fmt.Errorf("checking restored pane identity: %w", err)
	}
	pane, err := checkSavedLaunchTargetPane(panes, expected, canonicalTarget)
	if err != nil {
		return err
	}
	if !pane.IdleShell() {
		if err := tmux.ValidatePaneLaunchBaselineLiveContext(ctx, session, expected.ID); err != nil {
			return err
		}
		panes, err = tmux.GetPanesContext(ctx, session)
		if err != nil {
			return fmt.Errorf("checking restored pane identity: %w", err)
		}
		pane, err = checkSavedLaunchTargetPane(panes, expected, canonicalTarget)
		if err != nil {
			return err
		}
		if !pane.IdleShell() {
			return fmt.Errorf("pane %s is not an idle shell before launch", expected.ID)
		}
	}
	return nil
}

// waitForFreshRestoreShells gives freshly created restore panes a brief window
// to finish interactive shell rc startup (e.g. zsh/bash init subshells) before
// validateSavedLaunchTarget enforces IdleShell(). It returns immediately when
// all target panes are already idle or if any pane's PID/liveness/ownership
// changes so fail-closed replacement guards stay immediate.
func waitForFreshRestoreShells(ctx context.Context, session string, launches []savedPaneLaunch, panes []tmux.Pane) {
	pending := make(map[string]tmux.Pane)
	for i := range launches {
		if launches[i].plan == nil || i >= len(panes) {
			continue
		}
		p := panes[i]
		if p.ID == "" || p.PID <= 0 || p.Dead || p.RotationToken != "" || p.IsServicePane() {
			continue
		}
		if !p.IdleShell() {
			pending[p.ID] = p
		}
	}
	if len(pending) == 0 {
		return
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(pending) > 0 {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		livePanes, err := tmux.GetPanesContext(ctx, session)
		if err != nil {
			return
		}
		liveByID := make(map[string]tmux.Pane, len(livePanes))
		for _, p := range livePanes {
			liveByID[p.ID] = p
		}
		for id, expected := range pending {
			cur, ok := liveByID[id]
			if !ok || cur.PID != expected.PID || cur.Dead || cur.RotationToken != "" || cur.IsServicePane() {
				// Stop waiting on replaced/dead/claimed/missing pane so
				// validateSavedLaunchTarget fails closed immediately.
				delete(pending, id)
				continue
			}
			if cur.IdleShell() {
				delete(pending, id)
			}
		}
	}
}

// RestoreWithAgents preflights every saved launch before --force can destroy an
// existing session, then restores topology and dispatches to its captured panes.
// A non-nil result with an error reports a partial launch after topology restore.
func RestoreWithAgents(ctx context.Context, state *SessionState, cmds AgentCommands, cfg *config.Config, opts RestoreOptions) (*ResumeResult, error) {
	name := opts.Name
	if name == "" && state != nil {
		name = state.Name
	}
	launches, err := preflightSavedLaunches(ctx, name, state, cmds, cfg, nil)
	if err != nil {
		return nil, err
	}
	defer closeSavedLaunches(launches)
	var result *ResumeResult
	err = restoreSession(ctx, state, opts, func(panes []tmux.Pane) error {
		waitForFreshRestoreShells(ctx, name, launches, panes)
		var launchErr error
		result, launchErr = dispatchSavedLaunches(ctx, name, launches, panes)
		return launchErr
	})
	return result, err
}
