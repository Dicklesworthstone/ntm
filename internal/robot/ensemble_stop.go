// Package robot provides machine-readable output for AI agents.
// ensemble_stop.go implements --robot-ensemble-stop for stopping ensembles.
package robot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/audit"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ErrCodeSessionIdentityChanged means a session name no longer resolves to
// the physical tmux session the operation is bound to: that session was
// killed or renamed away (other work may hold the name now, and a renamed
// session's agents may still run), its tmux server restarted, or NTM has no
// record of having created it (its creation failed or is still running).
// Nothing was done to whatever holds the name. Unlike SESSION_NOT_FOUND, a
// session may well exist under the name. REST maps it to 409 Conflict.
const ErrCodeSessionIdentityChanged = "SESSION_IDENTITY_CHANGED"

// EnsembleStopOptions configures --robot-ensemble-stop behavior.
type EnsembleStopOptions struct {
	Force     bool // Skip graceful shutdown
	NoCollect bool // Don't collect partial outputs
}

// EnsembleStopOutput is the structured response for --robot-ensemble-stop.
type EnsembleStopOutput struct {
	RobotResponse
	Result     EnsembleStopResult `json:"result"`
	AgentHints *AgentHints        `json:"_agent_hints,omitempty"`
}

// EnsembleStopResult contains the stop operation details.
type EnsembleStopResult struct {
	Session          string   `json:"session"`
	PrevStatus       string   `json:"prev_status"`
	FinalStatus      string   `json:"final_status"`
	Stopped          int      `json:"stopped"`
	Captured         int      `json:"captured,omitempty"`
	SavedOutputPaths []string `json:"saved_output_paths,omitempty"`
	Message          string   `json:"message,omitempty"`
}

// ensembleStopDependencies binds every tmux read and mutation after
// ObserveSession to the observed physical session, never to its name.
type ensembleStopDependencies struct {
	// SessionExists reports a failed check as an error, never as absence:
	// an absent session is marked stopped without being killed.
	SessionExists  func(context.Context, string) (bool, error)
	ObserveSession func(context.Context, string) (tmux.SessionLifetime, error)
	CaptureAndSave func(context.Context, *ensemble.EnsembleSession, tmux.SessionLifetime) ([]ensemble.CapturedOutput, error)
	GetPanes       func(context.Context, tmux.SessionLifetime) ([]tmux.Pane, error)
	SendInterrupt  func(context.Context, tmux.Pane) error
	CheckSession   func(context.Context, tmux.SessionLifetime) error
	KillSession    func(context.Context, tmux.SessionLifetime) error
	Sleep          func(time.Duration)
}

// EnsembleSessionExistsContext reports whether an ensemble's tmux session is
// live, for the CLI and robot/REST ensemble commands alike. A host without
// tmux has no sessions, so a missing tmux reads as absent; any other failed
// check is an error, never absence.
func EnsembleSessionExistsContext(ctx context.Context, session string) (bool, error) {
	if !tmux.IsInstalled() {
		return false, nil
	}
	return tmux.SessionExistsContext(ctx, session)
}

func defaultEnsembleStopDependencies() ensembleStopDependencies {
	client := tmux.DefaultClient
	return ensembleStopDependencies{
		SessionExists:  EnsembleSessionExistsContext,
		ObserveSession: client.ObserveSessionLifetimeContext,
		CaptureAndSave: func(ctx context.Context, state *ensemble.EnsembleSession, observed tmux.SessionLifetime) ([]ensemble.CapturedOutput, error) {
			return ensemble.NewOutputCapture(client).CaptureAndSaveContext(ctx, state, observed)
		},
		GetPanes: client.ListSessionLifetimePanesContext,
		// Presses the agent's interrupt KEY (Ctrl+C; Escape for omp) only if
		// the pane's process, agent identity and session lifetime are all
		// still the observed ones.
		SendInterrupt: client.SendInterruptForPaneContext,
		CheckSession:  client.CheckSessionLifetimeContext,
		KillSession:   client.KillSessionIfCurrentContext,
		Sleep:         time.Sleep,
	}
}

// GetEnsembleStop stops an ensemble and returns the result.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetEnsembleStop(session string, opts EnsembleStopOptions) (*EnsembleStopOutput, error) {
	return getEnsembleStop(session, opts, defaultEnsembleStopDependencies())
}

func getEnsembleStop(session string, opts EnsembleStopOptions, deps ensembleStopDependencies) (*EnsembleStopOutput, error) {
	correlationID := audit.NewCorrelationID()
	auditStart := time.Now()
	output := &EnsembleStopOutput{
		RobotResponse: NewRobotResponse(true),
		Result: EnsembleStopResult{
			Session: session,
		},
	}
	_ = audit.LogEvent(session, audit.EventTypeCommand, audit.ActorSystem, "ensemble.stop", map[string]interface{}{
		"phase":          "start",
		"session":        session,
		"force":          opts.Force,
		"no_collect":     opts.NoCollect,
		"correlation_id": correlationID,
	}, nil)
	defer func() {
		success := output != nil && output.Success
		payload := map[string]interface{}{
			"phase":              "finish",
			"session":            session,
			"force":              opts.Force,
			"no_collect":         opts.NoCollect,
			"stopped":            output.Result.Stopped,
			"captured":           output.Result.Captured,
			"saved_output_paths": output.Result.SavedOutputPaths,
			"final_status":       output.Result.FinalStatus,
			"message":            output.Result.Message,
			"success":            success,
			"duration_ms":        time.Since(auditStart).Milliseconds(),
			"correlation_id":     correlationID,
		}
		if output != nil && output.Error != "" {
			payload["error"] = output.Error
		}
		_ = audit.LogEvent(session, audit.EventTypeCommand, audit.ActorSystem, "ensemble.stop", payload, nil)
	}()

	if strings.TrimSpace(session) == "" {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session name is required"),
			ErrCodeInvalidFlag,
			"Provide a session name: ntm --robot-ensemble-stop=myproject",
		)
		return output, nil
	}

	ctx := context.Background()
	// A failed existence check says nothing about the session: it is reported
	// as a failure, and the ensemble's state is left as it is.
	sessionCheckFailed := func(err error) *EnsembleStopOutput {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("could not check whether ensemble session %q exists: %w", session, err),
			ErrCodeInternalError,
			"tmux could not be asked about the session; nothing was stopped and the ensemble state was not changed. Retry once tmux responds",
		)
		output.Result.FinalStatus = output.Result.PrevStatus
		output.Result.Message = "Session check failed; nothing was stopped"
		return output
	}

	state, err := ensemble.LoadSession(session)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			exists, existsErr := deps.SessionExists(ctx, session)
			if existsErr != nil {
				return sessionCheckFailed(existsErr), nil
			}
			if !exists {
				output.RobotResponse = NewErrorResponse(
					fmt.Errorf("session '%s' not found", session),
					ErrCodeSessionNotFound,
					"Use 'ntm list' to see available sessions",
				)
				return output, nil
			}
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("ensemble state not found for session '%s'", session),
				ErrCodeEnsembleNotFound,
				"No ensemble running in this session",
			)
			return output, nil
		}
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to load ensemble state: %w", err),
			ErrCodeInternalError,
			"Check state store availability",
		)
		return output, nil
	}

	output.Result.PrevStatus = state.Status.String()
	sessionLive, err := deps.SessionExists(ctx, session)
	if err != nil {
		return sessionCheckFailed(err), nil
	}

	// A failed spawn can leave a live tmux session even after state becomes terminal.
	if state.Status.IsTerminal() && !sessionLive {
		output.Result.FinalStatus = state.Status.String()
		output.Result.Message = fmt.Sprintf("Ensemble already in terminal state: %s", state.Status)
		output.AgentHints = &AgentHints{
			Summary: output.Result.Message,
		}
		return output, nil
	}

	if !sessionLive {
		state.Status = ensemble.EnsembleStopped
		if err := ensemble.SaveSession(session, state); err != nil {
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("failed to save stopped state: %w", err),
				ErrCodeInternalError,
				"State store may require manual cleanup",
			)
			output.Result.FinalStatus = output.Result.PrevStatus
			return output, nil
		}
		output.Result.FinalStatus = ensemble.EnsembleStopped.String()
		output.Result.Message = fmt.Sprintf("Ensemble session already absent; marked state stopped (previously %s)", output.Result.PrevStatus)
		output.AgentHints = &AgentHints{
			Summary: output.Result.Message,
		}
		return output, nil
	}

	// The name can be renamed away or reused by another session (possibly on
	// a restarted server) while the stop runs; bind to what it names now.
	observed, err := deps.ObserveSession(ctx, session)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to observe ensemble session: %w", err),
			ErrCodeInternalError,
			"The ensemble was left running; retry once the session can be inspected",
		)
		output.Result.FinalStatus = state.Status.String()
		output.Result.Message = "Session observation failed; ensemble was left running"
		return output, nil
	}
	ctx = tmux.WithObservedSessionLifetime(ctx, observed)

	// The durable state is keyed by the name, which other work can take over.
	// The ensemble is bound to the session NTM created for it (or, for state
	// saved before creation recorded that, to the session its first stop
	// observed); a stop refuses any other session under the name, so neither
	// unrelated work that took the name nor a replacement that made an
	// earlier stop fail can be stopped as the ensemble.
	if err := ensemble.BindStopToSession(session, state, observed); err != nil {
		code := ErrCodeInternalError
		hint := "The ensemble state could not record the session this stop acts on; nothing was killed"
		output.Result.Message = "Stop binding could not be recorded; nothing was stopped"
		if errors.Is(err, tmux.ErrSessionIdentityChanged) {
			// The ensemble's own session is no longer under the name, or
			// NTM has no record of creating it.
			code = ErrCodeSessionIdentityChanged
			hint = "The session now under this name is not the one this ensemble ran in; nothing was killed. If it should go, kill it, then re-run the stop to mark the ensemble stopped"
			output.Result.Message = "Session is not the one bound to this ensemble; nothing was stopped"
		}
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("refusing to stop ensemble session: %w", err),
			code,
			hint,
		)
		output.Result.FinalStatus = state.Status.String()
		return output, nil
	}

	// Preserve both structured results and unfinished transcripts before shutdown.
	preserveOutputs := func() bool {
		if opts.NoCollect {
			return true
		}
		capturedOutputs, err := deps.CaptureAndSave(ctx, state, observed)
		if err != nil {
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("failed to preserve partial ensemble output: %w", err),
				ErrCodeInternalError,
				"Partial outputs could not be saved; the ensemble is still running so you can retry or inspect panes",
			)
			output.Result.FinalStatus = state.Status.String()
			output.Result.Message = "Partial output preservation failed; ensemble was left running"
			return false
		}
		output.Result.Captured = len(capturedOutputs)
		for _, captured := range capturedOutputs {
			if captured.OutputPath != "" {
				output.Result.SavedOutputPaths = append(output.Result.SavedOutputPaths, captured.OutputPath)
			}
		}
		return true
	}
	if !preserveOutputs() {
		return output, nil
	}

	// An inspection failure must not turn an unknown session into a successful stop.
	panes, err := deps.GetPanes(ctx, observed)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to inspect ensemble panes: %w", err),
			ErrCodeInternalError,
			"The ensemble is still running; retry after tmux is available",
		)
		output.Result.FinalStatus = state.Status.String()
		output.Result.Message = "Pane inspection failed; ensemble was left running"
		return output, nil
	}
	stoppedCount := len(panes)

	// Graceful shutdown: send each agent its interrupt key (Ctrl+C; Escape
	// for omp). Other panes have no turn to interrupt, and the session
	// binding refuses unguarded input, so they are left to the kill.
	if !opts.Force {
		for _, pane := range panes {
			if pane.Type.Canonical().IsRegisteredAgent() {
				_ = deps.SendInterrupt(ctx, pane)
			}
		}
		if err := deps.CheckSession(ctx, observed); err != nil {
			if errors.Is(err, tmux.ErrSessionIdentityChanged) {
				output.RobotResponse = NewErrorResponse(
					fmt.Errorf("ensemble session changed after interrupts: %w", err),
					ErrCodeSessionIdentityChanged,
					"The session was removed, renamed or replaced, or its tmux server restarted; nothing was killed",
				)
				output.Result.Message = "Session identity changed; nothing was killed"
			} else {
				output.RobotResponse = NewErrorResponse(
					fmt.Errorf("could not confirm the ensemble session after interrupts: %w", err),
					ErrCodeInternalError,
					"tmux could not confirm the session after the interrupts; nothing was killed and the ensemble may still be running. Retry the stop once tmux responds",
				)
				output.Result.Message = "Session check failed; nothing was killed"
			}
			output.Result.FinalStatus = state.Status.String()
			return output, nil
		}
		deps.Sleep(5 * time.Second)
		// Agents may flush their final response after receiving the interrupt.
		if !preserveOutputs() {
			return output, nil
		}
	}

	// Kill only the observed session; a renamed, replaced or restarted
	// session is refused inside tmux's command queue.
	if err := deps.KillSession(ctx, observed); err != nil {
		code, hint := ErrCodeInternalError, "Session may require manual cleanup"
		if errors.Is(err, tmux.ErrSessionIdentityChanged) {
			code = ErrCodeSessionIdentityChanged
			hint = "The session was removed, renamed or replaced, or its tmux server restarted; nothing was killed"
		}
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to kill session: %w", err),
			code,
			hint,
		)
		output.Result.FinalStatus = state.Status.String()
		return output, nil
	}

	// Keep valid completed results, and do not report interrupted assignments as running.
	state.Status = ensemble.EnsembleStopped
	for i := range state.Assignments {
		if !state.Assignments[i].Status.IsTerminal() {
			state.Assignments[i].Status = ensemble.AssignmentError
			state.Assignments[i].Error = "ensemble stopped before a valid mode output was collected"
		}
	}
	output.Result.Stopped = stoppedCount
	output.Result.FinalStatus = ensemble.EnsembleStopped.String()
	if err := ensemble.SaveSession(session, state); err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("stopped ensemble but failed to save stopped state: %w", err),
			ErrCodeInternalError,
			"The tmux session is stopped; repair the state store before retrying",
		)
		output.Result.Message = fmt.Sprintf("Stopped %d panes, but failed to save state: %v", stoppedCount, err)
		return output, nil
	}
	output.Result.Message = fmt.Sprintf("Stopped %d panes", stoppedCount)
	if output.Result.Captured > 0 {
		output.Result.Message += fmt.Sprintf(", captured %d partial outputs", output.Result.Captured)
	}

	output.AgentHints = &AgentHints{
		Summary: output.Result.Message,
		SuggestedActions: []RobotAction{
			{
				Action:   "review",
				Target:   "partial outputs",
				Reason:   "ensemble was stopped before completion",
				Priority: 1,
			},
		},
	}

	return output, nil
}

// PrintEnsembleStop outputs ensemble stop result for a session.
func PrintEnsembleStop(session string, opts EnsembleStopOptions) error {
	output, err := GetEnsembleStop(session, opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot ensemble stop failed")
}
