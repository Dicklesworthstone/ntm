package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecuteCommandRetryPolicyRetriesExitCodeFailure(t *testing.T) {
	t.Parallel()
	executor := newCommandTestExecutor(t)
	attemptsPath := filepath.Join(executor.config.ProjectDir, "retry-attempts.txt")
	workflow := &Workflow{
		Name:     "command-retry",
		Settings: DefaultWorkflowSettings(),
		Steps: []Step{{
			ID:         "retry_exit",
			Command:    `printf 'attempt\n' >> retry-attempts.txt; exit 7`,
			OnError:    ErrorActionRetry,
			RetryCount: 3,
			RetryDelay: Duration{Duration: time.Millisecond},
		}},
	}
	executor.graph = NewDependencyGraph(workflow)

	result := executor.executeStep(context.Background(), &workflow.Steps[0], workflow)
	if result.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Attempts != 4 {
		t.Fatalf("attempts = %d, want initial attempt plus 3 retries", result.Attempts)
	}
	if result.Error == nil || result.Error.Type != "exit" {
		t.Fatalf("error = %#v, want exit error", result.Error)
	}
	if !strings.Contains(result.Error.Details, "exit_code=7") {
		t.Fatalf("error details = %q, want exit_code=7", result.Error.Details)
	}

	content, err := os.ReadFile(attemptsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) returned error: %v", attemptsPath, err)
	}
	if got := strings.Count(string(content), "attempt\n"); got != 4 {
		t.Fatalf("recorded attempts = %d, want 4; content = %q", got, content)
	}
}

func TestExecuteCommandContextCancellationReturnsCancelled(t *testing.T) {
	t.Parallel()
	executor := newCommandTestExecutor(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	step := &Step{
		ID:      "cancel_command",
		Command: "printf started > started; sleep 60",
		Timeout: Duration{Duration: 30 * time.Second},
	}

	// Cancel only once the command is really running. A fixed delay raced the
	// durable launch journal on loaded hosts: a cancel that lands before
	// dispatch takes the separate skip-before-start path, which never starts
	// the command and so carries no cancelled step error.
	started := filepath.Join(executor.config.ProjectDir, "started")
	go func() {
		defer cancel()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(started); err == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	result := executor.executeCommand(ctx, step, &Workflow{Name: "command-cancel"})
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("command never started before cancellation: %v", err)
	}
	if result.Status != StatusCancelled {
		t.Fatalf("status = %q, want %q; error = %#v", result.Status, StatusCancelled, result.Error)
	}
	if result.Error == nil || result.Error.Type != "cancelled" {
		t.Fatalf("error = %#v, want cancelled error", result.Error)
	}
}

func TestCommandReceiptRecoversResultBeforeSchedulerCheckpoint(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	workflow := &Workflow{
		SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "produce", Command: `printf 'once\n' >> effects; printf '{"answer":42}'`, OutputVar: "produced", OutputParse: OutputParse{Type: "json"}},
			{ID: "consume", DependsOn: []string{"produce"}, Command: `printf '%s' '${steps.produce.data.answer}' > dependent`},
		},
	}
	e.state.Status, e.state.Session = StatusRunning, e.config.Session
	e.state.InFlightSteps = map[string]InFlightStepState{"produce": {StepID: "produce", Kind: StepKindCommand, StartedAt: time.Now()}}
	result := e.executeCommand(context.Background(), &workflow.Steps[0], workflow)
	if result.Status != StatusCompleted {
		t.Fatalf("command did not complete: %+v", result)
	}
	// The command has returned but its caller has not recorded the StepResult.
	// Load precisely the checkpoint written by the command's settlement path.
	prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := prior.Steps["produce"]; exists {
		t.Fatal("fixture already has the scheduler checkpoint")
	}
	final, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
	if err != nil || final.Status != StatusCompleted {
		t.Fatalf("receipt recovery failed: %+v %v", final, err)
	}
	if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
		t.Fatalf("receipt recovery repeated the command: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "dependent")); err != nil || string(data) != "42" {
		t.Fatalf("receipt recovery lost parsed output used by a dependent: %q %v", data, err)
	}
	if final.Variables["produced"] != `{"answer":42}` {
		t.Fatalf("receipt recovery lost the named output: %#v", final.Variables)
	}
}

func TestCommandLaunchRequiresDurableIntent(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	blockCheckpointPath(t, e)
	step := Step{ID: "must-not-start", Command: "printf started > effects"}
	result := e.executeCommand(context.Background(), &step, &Workflow{Name: e.state.WorkflowID})
	if result.Status != StatusFailed || result.Error == nil || result.Error.Type != "checkpoint" || !errors.Is(e.checkpointFailure(), ErrCheckpointFailed) {
		t.Fatalf("command ignored an unwritable launch journal: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(e.config.ProjectDir, "effects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran without a durable intent: %v", err)
	}
}

func TestCommandResumeRejectsUnknownEvidenceBeforeExplicitReset(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := Step{ID: "command", Command: "printf once >> effects"}
	workflow := &Workflow{Name: e.state.WorkflowID, Steps: []Step{step}}
	if result := e.executeCommand(context.Background(), &step, workflow); result.Status != StatusCompleted {
		t.Fatalf("command failed: %+v", result)
	}
	prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
	if err != nil {
		t.Fatal(err)
	}
	record := prior.CommandExecutions[step.ID]
	record.Status = "future-unknown"
	prior.CommandExecutions[step.ID] = record
	if err := SaveState(e.config.ProjectDir, prior); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, prior.RunID))
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewExecutor(e.config).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{Reset: true}, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("explicit reset erased unrecognized evidence: %v", err)
	}
	after, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, prior.RunID))
	if err != nil || string(before) != string(after) {
		t.Fatal("rejected reset changed the saved command evidence")
	}
	if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err != nil || string(data) != "once" {
		t.Fatalf("rejected reset repeated work: %q %v", data, err)
	}
}

func TestCommandUnresolvedReceiptRequiresFailureEvidence(t *testing.T) {
	t.Parallel()
	started := time.Now().Add(-time.Second)
	record := CommandExecutionState{
		Version: commandExecutionVersion, StepID: "work", StepHash: strings.Repeat("a", 64),
		Status: commandExecutionUnresolved, ProcessID: 123, StartedAt: started,
		Result: StepResult{
			StepID: "work", AgentType: "command", Status: StatusFailed,
			StartedAt: started, FinishedAt: time.Now(), Output: "partial output",
			Error: &StepError{Type: "execution_unknown", Message: "group observation failed", Details: "injected census failure"},
		},
	}
	for _, status := range []ExecutionStatus{StatusFailed, StatusCancelled} {
		candidate := cloneCommandExecution(record)
		candidate.Result.Status = status
		if err := validateCommandExecution(candidate.StepID, candidate); err != nil {
			t.Fatalf("valid %s cleanup evidence rejected: %v", status, err)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CommandExecutionState)
	}{
		{"success", func(r *CommandExecutionState) { r.Result.Status = StatusCompleted }},
		{"still running", func(r *CommandExecutionState) { r.Result.Status = StatusRunning }},
		{"settlement claim", func(r *CommandExecutionState) { r.SettledAt = time.Now() }},
		{"missing process", func(r *CommandExecutionState) { r.ProcessID = 0 }},
		{"missing failure", func(r *CommandExecutionState) { r.Result.Error = nil }},
		{"empty failure", func(r *CommandExecutionState) { r.Result.Error.Message = "" }},
		{"missing finish", func(r *CommandExecutionState) { r.Result.FinishedAt = time.Time{} }},
		{"reversed lifetime", func(r *CommandExecutionState) { r.Result.FinishedAt = started.Add(-time.Second) }},
		{"different launch", func(r *CommandExecutionState) { r.Result.StartedAt = started.Add(time.Millisecond) }},
		{"different step", func(r *CommandExecutionState) { r.Result.StepID = "other" }},
		{"different executor", func(r *CommandExecutionState) { r.Result.AgentType = "agent" }},
		{"replay permission", func(r *CommandExecutionState) { r.Result.RerunOnResume = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cloneCommandExecution(record)
			tc.mutate(&candidate)
			if err := validateCommandExecution(candidate.StepID, candidate); err == nil {
				t.Fatalf("accepted inconsistent unresolved cleanup evidence: %+v", candidate)
			}
		})
	}
}

func TestCommandUnresolvedReceiptBlocksReplayAndSupportsOperatorRecovery(t *testing.T) {
	t.Parallel()
	for _, status := range []ExecutionStatus{StatusFailed, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			cfg, workflow, prior, output := commandOperatorRecoveryFixture(t, 0, "direct")
			running := commandOperatorRecoveryEntry(t, cfg)
			record := prior.CommandExecutions[running.StepID]
			// The fixture really ran the original command once and joined it.
			// Model an ended supervisor that could not prove its cleanup; its
			// partial result must never become a substitute for that proof.
			record.Status = commandExecutionUnresolved
			record.Result = StepResult{
				StepID: record.StepID, AgentType: "command", Status: status,
				StartedAt: record.StartedAt, FinishedAt: time.Now(), Output: output[:5],
				Error: &StepError{Type: "execution_unknown", Message: "command group could not be observed", Details: "injected final census failure"},
			}
			prior.Status = status
			prior.CommandExecutions[record.StepID] = record
			prior.Steps[record.StepID] = record.Result
			delete(prior.InFlightSteps, record.StepID)
			if err := SaveState(cfg.ProjectDir, prior); err != nil {
				t.Fatal(err)
			}
			saved, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			durable := saved.CommandExecutions[record.StepID]
			if durable.Status != commandExecutionUnresolved || !durable.SettledAt.IsZero() ||
				durable.Result.Status != status || durable.Result.Output != output[:5] ||
				durable.Result.Error == nil || durable.Result.Error.Details != "injected final census failure" {
				t.Fatalf("lost unresolved command evidence across checkpoint round trip: %+v", durable)
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			if _, err := NewExecutor(cfg).Resume(context.Background(), workflow, saved, nil); err == nil || !strings.Contains(err.Error(), "unresolved launch") {
				t.Fatalf("ordinary resume accepted an unresolved terminal receipt: %v", err)
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("rejected resume rewrote unresolved cleanup evidence")
			}
			retry := NewExecutor(cfg)
			retry.state, retry.graph = saved, NewDependencyGraph(workflow)
			result := retry.executeStep(context.Background(), &workflow.Steps[0], workflow)
			if result.Attempts != 1 || result.Status != StatusFailed || result.Error == nil || result.Error.Type != "execution_unknown" {
				t.Fatalf("automatic retry accepted an unresolved terminal receipt: %+v", result)
			}
			entry := commandOperatorRecoveryEntry(t, cfg)
			if entry.Status != commandExecutionUnresolved || !entry.CanAccept || entry.ReceiptToken != running.ReceiptToken {
				t.Fatalf("ended supervision changed the command identity or hid recovery: %+v", entry)
			}
			accepted, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID,
				entry.StepID, entry.ReceiptToken, "Verified the original group ended and recovered its complete output", 0, output)
			if err != nil || accepted.Replayed || accepted.Command.Status != commandExecutionSettled {
				t.Fatalf("explicit recovery of unresolved supervision failed: %+v %v", accepted, err)
			}
			resolved, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg.ProjectDir, "resume-allowed"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(cfg).Resume(context.Background(), workflow, resolved, nil)
			if err != nil || final.Status != StatusCompleted || final.Steps[entry.StepID].Output != strings.TrimSpace(output) {
				t.Fatalf("resume did not use the explicitly accepted complete outcome: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
				t.Fatalf("receipt reconciliation replayed original work: %q %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "dependent")); err != nil || string(data) != "42" {
				t.Fatalf("dependent consumed partial unresolved output: %q %v", data, err)
			}
		})
	}
}

func TestLegacyFailedCommandResumeCannotReplayLiveEffects(t *testing.T) {
	t.Parallel()
	for _, status := range []ExecutionStatus{StatusFailed, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			cfg := DefaultExecutorConfig("legacy-command")
			cfg.ProjectDir, cfg.RunID = t.TempDir(), "run-legacy-command"
			step := Step{ID: "work", Command: `printf 'once\n' >> effects
if [ -f replay-allowed ]; then printf replayed > replayed; exit 0; fi
printf ready > ready
read proceed
printf finished > original-finished
`}
			workflow := &Workflow{SchemaVersion: SchemaVersion, Name: "legacy-command", Settings: DefaultWorkflowSettings(), Steps: []Step{step}}
			frozen, path, err := SnapshotWorkflow(context.Background(), cfg.ProjectDir, workflow)
			if err != nil {
				t.Fatal(err)
			}
			cfg.WorkflowFile = path
			input, release, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = input.Close(); _ = release.Close() })
			original := exec.Command("/bin/sh", "-c", step.Command)
			original.Dir, original.Stdin = cfg.ProjectDir, input
			configureCommandProcessGroup(original)
			started := time.Now()
			if err := original.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			t.Cleanup(func() {
				_ = release.Close()
				_ = original.Process.Kill()
				if !waited {
					_ = original.Wait()
				}
			})
			awaitCommandCancellationFile(t, filepath.Join(cfg.ProjectDir, "ready"), "ready")
			// Older waiters could return a failed/cancelled scheduler result
			// without stopping their command group. Keep the original work
			// alive after its real side effect while saving that legacy shape.
			finished := time.Now()
			prior := &ExecutionState{
				RunID: cfg.RunID, WorkflowID: workflow.Name, WorkflowFile: path, Session: cfg.Session,
				Status: status, StartedAt: started, FinishedAt: finished, LastCheckpointAt: finished,
				Steps: map[string]StepResult{step.ID: {
					StepID: step.ID, AgentType: "command", Status: status, StartedAt: started, FinishedAt: finished,
					Error: &StepError{Type: "command", Message: "legacy process observation failed"},
				}},
				Variables: map[string]interface{}{},
			}
			if err := SaveState(cfg.ProjectDir, prior); err != nil {
				t.Fatal(err)
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			prior, err = LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			// If preflight admits a replay, it finishes immediately instead
			// of blocking on the fixture's independently owned input pipe.
			if err := os.WriteFile(filepath.Join(cfg.ProjectDir, "replay-allowed"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewExecutor(cfg).Resume(context.Background(), frozen, prior, nil); err == nil || !strings.Contains(err.Error(), "unresolved launch") {
				t.Fatalf("legacy terminal failure authorized replay of live work: %v", err)
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("refused legacy resume rewrote the original checkpoint")
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
				t.Fatalf("ordinary resume duplicated the original side effect: %q %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "replayed")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("ordinary resume dispatched another command: %v", err)
			}
			if _, err := release.WriteString("finish\n"); err != nil {
				t.Fatal(err)
			}
			waited = true
			if err := original.Wait(); err != nil {
				t.Fatalf("refused recovery damaged the original healthy process: %v", err)
			}
			awaitCommandCancellationFile(t, filepath.Join(cfg.ProjectDir, "original-finished"), "finished")
			// The old group has now actually ended. An operator's explicit
			// restart remains the authorization to repeat its prior effect.
			prior, err = LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(cfg).ResumeWithOptions(context.Background(), frozen, prior, ResumeOptions{Mode: ResumeModeRestartFailed}, nil)
			if err != nil || final == nil || final.Status != StatusCompleted {
				t.Fatalf("explicit legacy restart failed after stopping the original work: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\nonce\n" {
				t.Fatalf("explicit restart did not repeat work exactly once: %q %v", data, err)
			}
		})
	}
}

func TestCommandSettledTerminalFailureStillAllowsOrdinaryResume(t *testing.T) {
	t.Parallel()
	for _, status := range []ExecutionStatus{StatusFailed, StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			e.config.RunID = e.state.RunID
			e.state.Session = e.config.Session
			command := "printf 'once\\n' >> effects; if [ -f allow ]; then printf complete; exit 0; fi; exit 7"
			if status == StatusCancelled {
				command = "printf 'once\\n' >> effects; if [ -f allow ]; then printf complete; exit 0; fi; printf ready > ready; exec sleep 30"
			}
			step := Step{ID: "work", Command: command}
			workflow := &Workflow{SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(), Steps: []Step{step}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan StepResult, 1)
			go func() { done <- e.executeCommand(ctx, &step, workflow) }()
			if status == StatusCancelled {
				awaitCommandCancellationFile(t, filepath.Join(e.config.ProjectDir, "ready"), "ready")
				cancel()
			}
			var first StepResult
			select {
			case first = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("original command did not finish its owned cleanup")
			}
			if first.Status != status {
				t.Fatalf("fixture did not reach its terminal outcome: %+v", first)
			}
			e.state.Status, e.state.Steps[step.ID] = status, first
			if err := e.persistState(); err != nil {
				t.Fatal(err)
			}
			prior, err := LoadState(e.config.ProjectDir, e.config.RunID)
			if err != nil {
				t.Fatal(err)
			}
			receipt := prior.CommandExecutions[step.ID]
			if receipt.Status != commandExecutionSettled || receipt.Result.Status != status || receipt.SettledAt.IsZero() {
				t.Fatalf("fixture lacks real settlement evidence: %+v", receipt)
			}
			if err := os.WriteFile(filepath.Join(e.config.ProjectDir, "allow"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
			if err != nil || final == nil || final.Status != StatusCompleted || final.Steps[step.ID].Output != "complete" {
				t.Fatalf("proven-settled failure lost ordinary retry behavior: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err != nil || string(data) != "once\nonce\n" {
				t.Fatalf("settled failure was not retried exactly once: %q %v", data, err)
			}
		})
	}
}

func TestLegacyBackgroundRerunMarkerRequiresSettlementEvidence(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := Step{ID: "sidecar", Command: "sleep 30", Wait: WaitNone}
	workflow := &Workflow{Name: e.state.WorkflowID, Steps: []Step{step}}
	e.state.Steps[step.ID] = StepResult{StepID: step.ID, AgentType: "command", Status: StatusCompleted, RerunOnResume: true}
	if err := e.applyResumeOptions(workflow, ResumeOptions{}); err == nil || !strings.Contains(err.Error(), "unresolved launch") {
		t.Fatalf("legacy background rerun marker substituted for settlement: %v", err)
	}
	if err := e.applyResumeOptions(workflow, ResumeOptions{Mode: ResumeModeRestartFailed}); err != nil {
		t.Fatalf("explicit legacy sidecar replay was refused: %v", err)
	}
}

func TestCommandResumeProtectsLiveWaitNoneAfterSchedulerCompletion(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := Step{ID: "sidecar", Command: "sleep 60", Wait: WaitNone}
	workflow := &Workflow{Name: e.state.WorkflowID, Steps: []Step{step}}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		e.backgroundCommandWG.Wait()
	}()
	result := e.executeCommand(ctx, &step, workflow)
	if result.Status != StatusCompleted {
		t.Fatalf("WaitNone did not dispatch: %+v", result)
	}
	e.state.Steps[step.ID] = result
	if err := e.persistState(); err != nil {
		t.Fatal(err)
	}
	prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prior.InFlightSteps) != 0 || prior.Steps[step.ID].Status != StatusCompleted {
		t.Fatal("fixture has not reached synchronous WaitNone completion")
	}
	checker := NewExecutor(e.config)
	checker.state = prior
	if err := checker.applyResumeOptions(workflow, ResumeOptions{}); err == nil || !strings.Contains(err.Error(), "unresolved launch") {
		t.Fatalf("completed scheduler bookkeeping hid a live command: %v", err)
	}
	cancel()
	e.backgroundCommandWG.Wait()
	if err := checker.applyResumeOptions(workflow, ResumeOptions{Mode: ResumeModeRestartFailed}); err != nil {
		t.Fatalf("explicit replay was rejected after stopping the old work: %v", err)
	}
	if _, exists := checker.state.CommandExecutions[step.ID]; exists || !shouldRerunStep(checker.state.Steps[step.ID]) {
		t.Fatal("explicit replay retained the live receipt or skipped the completed WaitNone leaf")
	}
}

func TestCommandReplayCannotEraseWorkBehindCompletedContainer(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"parallel", "foreach_rounds"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			body := Step{ID: "sidecar", Command: "printf 'once\\n' >> effects; sleep 60", Wait: WaitNone}
			// A parallel group's return cancels its child contexts. Keep it
			// alive until the sidecar has actually produced its external effect.
			waitLines := func(targetExpr string) string {
				return fmt.Sprintf(`while :; do n=0; if [ -f effects ]; then while IFS= read -r _; do n=$((n+1)); done < effects; fi; [ "$n" -ge %s ] && break; sleep 0.05; done`, targetExpr)
			}
			ready := Step{ID: "ready", Command: `expected=1; if [ -f allow ]; then expected=2; fi; ` + waitLines(`"$expected"`)}
			group := Step{ID: "group", Parallel: ParallelSpec{Steps: []Step{body, ready}}}
			perRun := 1
			if kind == "foreach_rounds" {
				perRun = 2
				group = Step{ID: "group", Foreach: &ForeachConfig{Items: "${vars.items}", MaxRounds: IntOrExpr{Value: 2}, Steps: []Step{body}}}
			}
			workflow := &Workflow{SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(), Steps: []Step{
				group,
				{ID: "gate", DependsOn: []string{"group"}, Command: waitLines(fmt.Sprintf("%d", perRun)) + "; if [ ! -f allow ]; then exit 7; fi; " + waitLines(fmt.Sprintf("%d", 2*perRun))},
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			initial, err := NewExecutor(e.config).Run(ctx, workflow, map[string]interface{}{"items": []interface{}{"item"}}, nil)
			if err == nil || initial.Status != StatusFailed || initial.Steps["group"].Status != StatusCompleted {
				t.Fatalf("fixture did not complete the container before failing: %+v %v", initial, err)
			}
			prior, err := LoadState(e.config.ProjectDir, initial.RunID)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, initial.RunID))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := NewExecutor(e.config).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{Mode: ResumeModeRestartFailed}, nil); err == nil || !strings.Contains(err.Error(), "cannot replay command") {
				t.Fatalf("leaf-only replay silently skipped its completed container: %v", err)
			}
			after, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, initial.RunID))
			if err != nil || string(before) != string(after) {
				t.Fatal("rejected leaf replay erased command receipts or container progress")
			}
			if err := os.WriteFile(filepath.Join(e.config.ProjectDir, "allow"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			prior, err = LoadState(e.config.ProjectDir, initial.RunID)
			if err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(e.config).ResumeWithOptions(ctx, workflow, prior, ResumeOptions{Reset: true}, nil)
			if err != nil || final.Status != StatusCompleted {
				t.Fatalf("explicit whole-run replay failed: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err != nil || strings.Count(string(data), "once\n") != 2*perRun {
				t.Fatalf("explicit replay did not repeat the nested work exactly once: %q %v", data, err)
			}
		})
	}
}

func TestCommandCleanupRunsForEveryResumedAttempt(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"direct", "parallel", "foreach_rounds", "success_foreach_rounds"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			cleanup := Step{ID: "release", Command: `printf 'released\n' >> cleanups`}
			perAttempt := 1
			switch kind {
			case "parallel":
				cleanup = Step{ID: "cleanup_group", Parallel: ParallelSpec{Steps: []Step{cleanup}}}
			case "foreach_rounds", "success_foreach_rounds":
				perAttempt = 2
				cleanup = Step{ID: "cleanup_group", Foreach: &ForeachConfig{Items: "${vars.resources}", MaxRounds: IntOrExpr{Value: 2}, Steps: []Step{cleanup}}}
				if kind == "success_foreach_rounds" {
					cleanup = Step{ID: "cleanup_start", Command: "true", OnSuccess: []Step{cleanup}}
				}
			}
			workflow := &Workflow{SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{{ID: "work", Command: `printf 'acquired\n' >> attempts; sleep 60`}},
			}
			workflow.Settings.OnCancel = []Step{cleanup}
			workflow.Settings.OnCancelTimeout = Duration{Duration: 5 * time.Second}
			attemptsPath := filepath.Join(e.config.ProjectDir, "attempts")
			cancelWhenAcquired := func(wantCount int) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				go func() {
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if data, rErr := os.ReadFile(attemptsPath); rErr == nil && strings.Count(string(data), "acquired\n") >= wantCount {
								cancel()
								return
							}
						}
					}
				}()
				return ctx, cancel
			}
			ctx, cancel := cancelWhenAcquired(1)
			initial, err := NewExecutor(e.config).Run(ctx, workflow, map[string]interface{}{"resources": []interface{}{"resource"}}, nil)
			cancel()
			if err == nil || initial == nil || initial.Status != StatusCancelled {
				t.Fatalf("initial attempt did not cancel: %+v %v", initial, err)
			}
			prior, err := LoadState(e.config.ProjectDir, initial.RunID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel = cancelWhenAcquired(2)
			resumed, err := NewExecutor(e.config).Resume(ctx, workflow, prior, nil)
			cancel()
			if err == nil || resumed == nil || resumed.Status != StatusCancelled {
				t.Fatalf("resumed attempt did not cancel: %+v %v", resumed, err)
			}
			if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "attempts")); err != nil || strings.Count(string(data), "acquired\n") != 2 {
				t.Fatalf("work did not reacquire its resource on resume: %q %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "cleanups")); err != nil || strings.Count(string(data), "released\n") != 2*perAttempt {
				t.Fatalf("each cancelled attempt must run its cleanup: %q %v", data, err)
			}
		})
	}
}

func TestCommandResumePreservesUnresolvedCleanup(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	cleanup := Step{ID: "release", Command: "sleep 60", Wait: WaitNone}
	workflow := &Workflow{Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(), Steps: []Step{{ID: "work", Command: "printf unsafe > effects"}}}
	workflow.Settings.OnCancel = []Step{cleanup}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		e.backgroundCommandWG.Wait()
	}()
	result := e.executeCommand(ctx, &cleanup, workflow)
	if result.Status != StatusCompleted {
		t.Fatalf("cleanup did not launch: %+v", result)
	}
	e.state.Steps[cleanup.ID] = result
	if err := e.persistState(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, e.state.RunID))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []ResumeMode{ResumeModeContinue, ResumeModeRestartFailed} {
		prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewExecutor(e.config).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{Mode: mode}, nil); err == nil {
			t.Fatalf("%s forgot an unresolved cleanup process", mode)
		}
		after, err := os.ReadFile(pipelineStatePath(e.config.ProjectDir, e.state.RunID))
		if err != nil || string(before) != string(after) {
			t.Fatalf("%s changed unresolved cleanup evidence", mode)
		}
	}
	if _, err := os.Stat(filepath.Join(e.config.ProjectDir, "effects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume dispatched while old cleanup was unresolved: %v", err)
	}
}

func TestCommandCleanupResetPreservesMainNamespaceCollision(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	workflow := &Workflow{SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(), Steps: []Step{
		{ID: "cleanup_group_release", Command: `printf 'once\n' >> main_effects`},
		{ID: "gate", DependsOn: []string{"cleanup_group_release"}, Command: "test -f allow"},
	}}
	workflow.Settings.OnCancel = []Step{{ID: "cleanup_group", Parallel: ParallelSpec{Steps: []Step{
		{ID: "release", Command: "printf released > cleanup_effects"},
	}}}}
	if validation := Validate(workflow); !validation.Valid {
		t.Fatalf("fixture must use an accepted workflow namespace: %+v", validation.Errors)
	}
	initial, err := NewExecutor(e.config).Run(context.Background(), workflow, nil, nil)
	if err == nil || initial.Status != StatusFailed {
		t.Fatalf("fixture did not fail its gate: %+v %v", initial, err)
	}
	prior, err := LoadState(e.config.ProjectDir, initial.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.config.ProjectDir, "allow"), []byte("allow"), 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
	if err != nil || resumed.Status != StatusCompleted {
		t.Fatalf("resume failed: %+v %v", resumed, err)
	}
	if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "main_effects")); err != nil || string(data) != "once\n" {
		t.Fatalf("cleanup namespace erased and repeated completed main work: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(e.config.ProjectDir, "cleanup_effects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup unexpectedly ran without cancellation: %v", err)
	}
}

// Capture the real running journal while a command waits after performing its
// external effect. Let the group finish, then restore that captured checkpoint
// to model losing the final settlement write, without fabricating launch data or
// leaving an orphan process. Direct execution also permits testing an actual
// nonzero result without the original scheduler consuming its retry budget.
func commandOperatorRecoveryFixture(t *testing.T, exitCode int, layout string, configure ...func(*Workflow)) (ExecutorConfig, *Workflow, *ExecutionState, string) {
	t.Helper()
	e := newCommandTestExecutor(t)
	e.config.RunID = e.state.RunID
	waitRelease, release := newShellGate(t, e.config.ProjectDir, "release")
	output := " \n{\"answer\":42}\n"
	produce := Step{ID: "produce", Command: fmt.Sprintf("printf 'once\\n' >> effects; %s; printf ' \\n{\"answer\":42}\\n'; exit %d", waitRelease, exitCode),
		OutputVar: "produced", OutputParse: OutputParse{Type: "json"}, OnError: ErrorActionRetry, RetryCount: 2, RetryDelay: Duration{Duration: time.Millisecond}}
	workflow := &Workflow{SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings()}
	workflow.Settings.Limits.MaxCommandStdoutBytes = 64
	dependency := "produce"
	switch layout {
	case "foreach":
		dependency = "group"
		workflow.Steps = []Step{{ID: dependency, Foreach: &ForeachConfig{Items: "${vars.items}", Steps: []Step{produce}}}}
	case "parallel":
		dependency = "group"
		workflow.Steps = []Step{{ID: dependency, Parallel: ParallelSpec{Steps: []Step{produce}}}}
	case "branch":
		dependency = "route"
		workflow.Steps = []Step{{ID: dependency, Branch: "$(printf b)", Branches: map[string]interface{}{
			"a": []Step{{ID: "produce", Prompt: "Must not send this unselected alternative", Pane: PaneSpec{Index: 1}}},
			"b": []Step{produce},
		}}}
	case "post":
		workflow.Steps = []Step{{ID: "main", Command: "true"}}
		workflow.PostPipelineSteps = []Step{produce}
	default:
		workflow.Steps = []Step{produce}
	}
	consumer := Step{ID: "consume", DependsOn: []string{dependency}, Command: "test -f resume-allowed && printf done > dependent"}
	if layout == "direct" {
		consumer.Command = "test -f resume-allowed && printf '%s' '${steps.produce.data.answer}' > dependent"
	}
	if layout != "post" {
		workflow.Steps = append(workflow.Steps, consumer)
	}
	for _, update := range configure {
		update(workflow)
	}
	frozen, path, err := SnapshotWorkflow(context.Background(), e.config.ProjectDir, workflow)
	if err != nil {
		t.Fatal(err)
	}
	e.config.WorkflowFile = path
	e.state.WorkflowFile, e.state.Session, e.state.Status, e.state.StartedAt = path, e.config.Session, StatusRunning, time.Now()
	e.state.InFlightSteps = map[string]InFlightStepState{"produce": {StepID: "produce", Kind: StepKindCommand, StartedAt: time.Now()}}
	e.graph, e.limits = NewDependencyGraph(frozen), frozen.Settings.Limits.EffectiveLimits()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		if layout == "direct" {
			result := e.executeCommand(ctx, &frozen.Steps[0], frozen)
			if (exitCode == 0 && result.Status != StatusCompleted) || (exitCode != 0 && result.Status != StatusFailed) {
				done <- fmt.Errorf("unexpected original command outcome: %+v", result)
				return
			}
			done <- nil
			return
		}
		_, err := e.Run(ctx, frozen, map[string]interface{}{"items": []interface{}{"only"}}, nil)
		done <- err
	}()
	var captured *ExecutionState
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := LoadState(e.config.ProjectDir, e.config.RunID)
		if err == nil {
			for _, record := range saved.CommandExecutions {
				if record.Status == commandExecutionRunning {
					if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err == nil && string(data) == "once\n" {
						captured = saved
					}
				}
			}
		}
		if captured != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if captured == nil {
		t.Fatal("original command never published its running receipt and effect")
	}
	release()
	select {
	case err := <-done:
		if layout == "direct" && err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("original command group did not finish")
	}
	if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
		t.Fatalf("fixture must perform its effect exactly once: %q %v", data, err)
	}
	if err := SaveState(e.config.ProjectDir, captured); err != nil {
		t.Fatal(err)
	}
	return e.config, frozen, captured, output
}

func commandOperatorRecoveryEntry(t *testing.T, cfg ExecutorConfig) CommandExecutionRecoveryEntry {
	t.Helper()
	inspection, err := InspectCommandExecutionRecovery(context.Background(), cfg.ProjectDir, cfg.RunID)
	if err != nil || len(inspection.Commands) != 1 {
		t.Fatalf("inspect command recovery: %+v %v", inspection, err)
	}
	return inspection.Commands[0]
}

func commandOperatorRecoveryBytes(t *testing.T, cfg ExecutorConfig) []byte {
	t.Helper()
	data, err := os.ReadFile(pipelineStatePath(cfg.ProjectDir, cfg.RunID))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCommandOperatorRecoveryPublishesOnlyOnResume(t *testing.T) {
	t.Parallel()
	for _, layout := range []string{"direct", "foreach", "parallel", "branch", "post"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			cfg, workflow, prior, output := commandOperatorRecoveryFixture(t, 0, layout)
			before := commandOperatorRecoveryBytes(t, cfg)
			entry := commandOperatorRecoveryEntry(t, cfg)
			if !entry.CanAccept || entry.Status != commandExecutionRunning || entry.ProcessID <= 0 || len(entry.ReceiptToken) != 64 {
				t.Fatalf("original command not recoverable: %+v", entry)
			}
			encoded, err := json.Marshal(entry)
			if err != nil || bytes.Contains(encoded, []byte("answer")) || bytes.Contains(encoded, []byte("printf")) || bytes.Contains(encoded, []byte("step_hash")) {
				t.Fatalf("inspection exposed command payload: %s %v", encoded, err)
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("read-only inspection changed checkpoint")
			}
			const reason = "Verified the original command group ended and its complete result"
			accepted, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, reason, 0, output)
			if err != nil || accepted.Replayed || accepted.Command.ExitCode == nil || *accepted.Command.ExitCode != 0 || accepted.Command.OutputBytes != len(output) {
				t.Fatalf("accept command result: %+v %v", accepted, err)
			}
			saved, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil || saved.Status != prior.Status || saved.Steps[entry.StepID].Status == StatusCompleted || saved.Variables["produced"] != nil {
				t.Fatalf("acceptance published provisional scheduler output: %+v %v", saved, err)
			}
			record := saved.CommandExecutions[entry.StepID]
			if record.Result.Output != output || record.Result.ParsedData != nil || record.ResolutionOutputHash == "" {
				t.Fatalf("acceptance lost exact raw evidence: %+v", record)
			}
			if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "dependent")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acceptance executed dependent work: %v", err)
			}
			acceptedBytes := commandOperatorRecoveryBytes(t, cfg)
			replayed, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, reason, 0, output)
			if err != nil || !replayed.Replayed || !bytes.Equal(acceptedBytes, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatalf("exact acceptance did not replay unchanged: %+v %v", replayed, err)
			}
			if err := os.WriteFile(filepath.Join(cfg.ProjectDir, "resume-allowed"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(cfg).Resume(context.Background(), workflow, saved, nil)
			if err != nil || final.Status != StatusCompleted {
				t.Fatalf("normal resume did not consume operator outcome: %+v %v", final, err)
			}
			if got := final.Steps[entry.StepID]; got.Status != StatusCompleted || got.Output != strings.TrimSpace(output) || got.ParsedData == nil {
				t.Fatalf("normal parser/result path was bypassed: %+v", got)
			}
			want := "done"
			if layout == "direct" {
				want = "42"
				if final.Variables["produced"] != strings.TrimSpace(output) {
					t.Fatalf("named output missing: %#v", final.Variables)
				}
			}
			if layout != "post" {
				if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "dependent")); err != nil || string(data) != want {
					t.Fatalf("dependent did not receive recovered output: %q %v", data, err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
				t.Fatalf("resume repeated original command side effects: %q %v", data, err)
			}
			completed := commandOperatorRecoveryBytes(t, cfg)
			replayed, err = AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, reason, 0, output)
			if err != nil || !replayed.Replayed || !replayed.Command.ResolvedAt.Equal(accepted.Command.ResolvedAt) || !bytes.Equal(completed, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatalf("completed decision lost immutable replay: %+v %v", replayed, err)
			}
		})
	}
}

func TestCommandOperatorRecoveryAcceptedFailureDoesNotRetry(t *testing.T) {
	t.Parallel()
	cfg, workflow, _, output := commandOperatorRecoveryFixture(t, 7, "direct")
	entry := commandOperatorRecoveryEntry(t, cfg)
	if _, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, "Verified the group ended with exit 7", 7, output); err != nil {
		t.Fatal(err)
	}
	prior, err := LoadState(cfg.ProjectDir, cfg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	final, err := NewExecutor(cfg).Resume(context.Background(), workflow, prior, nil)
	if err == nil || final.Status != StatusFailed {
		t.Fatalf("accepted exit failure became success: %+v %v", final, err)
	}
	result := final.Steps[entry.StepID]
	if result.Attempts != 1 || result.Error == nil || result.Error.Type != "exit" ||
		result.Error.Message != `command step "produce" failed: exit_code=7` ||
		result.Error.Details != "kind=command step_id=produce reason=exit_code=7 hint=inspect stdout/stderr and command arguments details=exit_code=7" ||
		result.Output != strings.TrimSpace(output) || result.ParsedData != nil {
		t.Fatalf("accepted failure did not retain normal command semantics: %+v", result)
	}
	if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
		t.Fatalf("automatic retry repeated the accepted command: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "dependent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted failure ran its dependent: %v", err)
	}
}

func TestCommandOperatorRecoveryRefusalsPreserveCheckpoint(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"stale receipt", "live owner", "background", "terminal step", "completed container", "completed iteration", "missing workflow", "output limit", "changed reason", "changed output", "changed exit", "canceled context"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			layout := "direct"
			if scenario == "completed container" || scenario == "completed iteration" {
				layout = "foreach"
			}
			cfg, _, prior, output := commandOperatorRecoveryFixture(t, 0, layout)
			entry := commandOperatorRecoveryEntry(t, cfg)
			reason, exitCode, token := "Verified the group ended", 0, entry.ReceiptToken
			ctx := context.Background()
			switch scenario {
			case "stale receipt":
				if token[0] == '0' {
					token = "1" + token[1:]
				} else {
					token = "0" + token[1:]
				}
			case "live owner":
				owner, err := AcquireRunControl(ctx, cfg.ProjectDir, cfg.RunID)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(owner.Close)
				if err := os.WriteFile(pipelineStatePath(cfg.ProjectDir, cfg.RunID), []byte("not a checkpoint"), 0600); err != nil {
					t.Fatal(err)
				}
			case "background":
				record := prior.CommandExecutions[entry.StepID]
				record.Background = true
				prior.CommandExecutions[entry.StepID] = record
				if err := SaveState(cfg.ProjectDir, prior); err != nil {
					t.Fatal(err)
				}
				entry = commandOperatorRecoveryEntry(t, cfg)
				token = entry.ReceiptToken
			case "terminal step", "completed container":
				id := entry.StepID
				if scenario == "completed container" {
					id = "group"
				}
				prior.Steps[id] = StepResult{StepID: id, Status: StatusCompleted, FinishedAt: time.Now()}
				if err := SaveState(cfg.ProjectDir, prior); err != nil {
					t.Fatal(err)
				}
				entry = commandOperatorRecoveryEntry(t, cfg)
			case "completed iteration":
				progress := prior.ForeachState["group"]
				progress.CompletedIterationIDs = []string{"group_iter0"}
				prior.ForeachState["group"] = progress
				if err := SaveState(cfg.ProjectDir, prior); err != nil {
					t.Fatal(err)
				}
				entry = commandOperatorRecoveryEntry(t, cfg)
			case "missing workflow":
				if err := os.Rename(prior.WorkflowFile, prior.WorkflowFile+".unavailable"); err != nil {
					t.Fatal(err)
				}
				entry = commandOperatorRecoveryEntry(t, cfg)
			case "output limit":
				output = strings.Repeat("x", 65)
			case "changed reason", "changed output", "changed exit":
				if _, err := AcceptCommandExecutionContext(ctx, cfg.ProjectDir, cfg.RunID, entry.StepID, token, reason, exitCode, output); err != nil {
					t.Fatal(err)
				}
				if scenario == "changed reason" {
					reason += " differently"
				}
				if scenario == "changed output" {
					output = strings.TrimSpace(output)
				}
				if scenario == "changed exit" {
					exitCode = 7
				}
			case "canceled context":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			switch scenario {
			case "background", "terminal step", "completed container", "completed iteration", "missing workflow":
				if entry.CanAccept || entry.RefusalReason == "" {
					t.Fatalf("unsupported receipt advertised acceptance: %+v", entry)
				}
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			_, err := AcceptCommandExecutionContext(ctx, cfg.ProjectDir, cfg.RunID, entry.StepID, token, reason, exitCode, output)
			if err == nil {
				t.Fatal("unsafe command acceptance succeeded")
			}
			if scenario == "live owner" && !errors.Is(err, ErrRunAlreadyOwned) {
				t.Fatalf("ownership did not precede checkpoint loading: %v", err)
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("refused command recovery changed the checkpoint")
			}
		})
	}
}

func TestCommandOperatorRecoveryRetainsSessionIdentity(t *testing.T) {
	t.Parallel()
	cfg, workflow, _, output := commandOperatorRecoveryFixture(t, 0, "direct")
	entry := commandOperatorRecoveryEntry(t, cfg)
	if _, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, "Verified the complete result", 0, output); err != nil {
		t.Fatal(err)
	}
	prior, err := LoadState(cfg.ProjectDir, cfg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	before := commandOperatorRecoveryBytes(t, cfg)
	cfg.Session = "replacement-session"
	_, err = NewExecutor(cfg).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{OnRosterChange: ResumeRosterProceed}, nil)
	if err == nil || !strings.Contains(err.Error(), "explicit reset") {
		t.Fatalf("resume rebound immutable command receipt to another session: %v", err)
	}
	if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
		t.Fatal("refused roster change rewrote original decision")
	}
}

func TestCommandOperatorRecoveryRejectsCorruptResolutionBeforeReset(t *testing.T) {
	t.Parallel()
	for _, corrupt := range []string{"output", "parsed data", "token", "exit code", "timestamp"} {
		t.Run(corrupt, func(t *testing.T) {
			cfg, workflow, _, output := commandOperatorRecoveryFixture(t, 0, "direct")
			entry := commandOperatorRecoveryEntry(t, cfg)
			if _, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID, entry.StepID, entry.ReceiptToken, "Verified the complete result", 0, output); err != nil {
				t.Fatal(err)
			}
			prior, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			record := prior.CommandExecutions[entry.StepID]
			switch corrupt {
			case "output":
				record.Result.Output += "changed"
			case "parsed data":
				record.Result.ParsedData = map[string]interface{}{"unverified": true}
			case "token":
				record.ResolutionToken = strings.Repeat("0", 64)
			case "exit code":
				record.ResolutionExitCode = 7
			case "timestamp":
				record.ResolvedAt = record.ResolvedAt.Add(time.Second)
			}
			prior.CommandExecutions[entry.StepID] = record
			if err := SaveState(cfg.ProjectDir, prior); err != nil {
				t.Fatal(err)
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			if _, err := InspectCommandExecutionRecovery(context.Background(), cfg.ProjectDir, cfg.RunID); err == nil {
				t.Fatal("inspection accepted corrupt operator evidence")
			}
			if _, err := NewExecutor(cfg).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{Reset: true}, nil); err == nil {
				t.Fatal("explicit reset erased invalid operator evidence")
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("rejected corrupt state was rewritten")
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
				t.Fatalf("corrupt recovery repeated command: %q %v", data, err)
			}
		})
	}
}

func TestControlledPipelineHandledProcessFailuresRemainCompleted(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires /bin/sh")
	}
	root := t.TempDir()
	workflow := &Workflow{SchemaVersion: SchemaVersion, Name: "handled-process-failures", Settings: DefaultWorkflowSettings(), Steps: []Step{
		{ID: "command", Command: "printf 'once\\n' >> command-effects; exit 7", OnError: ErrorActionContinue},
		{ID: "selector", Branch: "$(printf 'once\\n' >> selector-effects; exit 7)", OnError: ErrorActionContinue,
			Branches: map[string]interface{}{"unused": []Step{{ID: "body", Command: "printf unexpected > body-effects"}}}},
		{ID: "independent", Command: "printf 'once\\n' >> independent-effects; printf continued"},
	}}
	cfg := DefaultExecutorConfig(workflow.Name)
	cfg.ProjectDir, cfg.RunID = root, "run-handled-process-failures"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	final, err := RunControlledPipeline(ctx, workflow, nil, cfg, nil)
	if err != nil || final == nil || final.Status != StatusCompleted || final.Steps["independent"].Output != "continued" {
		t.Fatalf("handled settled process failures prevented completion: %+v %v", final, err)
	}
	prior, err := LoadState(root, cfg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	record := prior.CommandExecutions["command"]
	if record.Status != commandExecutionSettled || record.Result.Status != StatusFailed ||
		record.Result.Error == nil || record.Result.Error.Type != "exit" || !strings.Contains(record.Result.Error.Details, "exit_code=7") {
		t.Fatalf("handled command failure lost its settled exit outcome: %+v", record)
	}
	if prior.Steps["selector"].Status != StatusFailed || len(prior.CommandEvaluations) != 0 {
		t.Fatalf("known failed selector retained uncertain launch evidence: %+v", prior)
	}
	for _, name := range []string{"command-effects", "selector-effects", "independent-effects"} {
		if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != "once\n" {
			t.Fatalf("handled process failure interrupted or repeated %s: %q %v", name, data, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "body-effects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed selector dispatched a branch body: %v", err)
	}
	// A handled, proven-settled failure is legitimate completion. Recovery
	// must not replace its known outcome or reclassify the completed run.
	before := commandOperatorRecoveryBytes(t, cfg)
	token, err := commandExecutionReceiptToken(prior, record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptCommandExecutionContext(ctx, root, cfg.RunID, "command", token, "Verified the known command outcome", 7, ""); err == nil {
		t.Fatal("recovery accepted a command that already had a native settled outcome")
	}
	if _, err := AcceptCommandEvaluationContext(ctx, root, cfg.RunID, "selector", strings.Repeat("a", 64), "Verified the known selector outcome", 7, nil); err == nil {
		t.Fatal("recovery replaced a known failed selector without an unfinished receipt")
	}
	if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
		t.Fatal("refused recovery reclassified legitimate handled completion")
	}
}

func TestCommandOperatorRecoveryReopensPrematureCompletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		unresolved bool
		status     ExecutionStatus
		exitCode   int
	}{
		{"running_failed_success", false, StatusFailed, 0},
		{"running_cancelled_failure", false, StatusCancelled, 7},
		{"unresolved_failed_failure", true, StatusFailed, 7},
		{"unresolved_cancelled_success", true, StatusCancelled, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, workflow, prior, output := commandOperatorRecoveryFixture(t, tc.exitCode, "direct")
			original := commandOperatorRecoveryEntry(t, cfg)
			finished := time.Now().UTC()
			result := StepResult{StepID: "produce", AgentType: "command", Status: tc.status,
				StartedAt: prior.CommandExecutions["produce"].StartedAt, FinishedAt: finished,
				Error: &StepError{Type: "execution_unknown", Message: "original process settlement was not observed"}}
			if tc.unresolved {
				record := prior.CommandExecutions["produce"]
				record.Status, record.Result = commandExecutionUnresolved, result
				prior.CommandExecutions["produce"] = record
			}
			// The real original command has ended. Reproduce the contradictory
			// checkpoint older finalizers could publish after a handled failure.
			prior.Status, prior.FinishedAt, prior.UpdatedAt = StatusCompleted, finished, finished
			prior.Steps["produce"] = result
			prior.Steps["consume"] = StepResult{StepID: "consume", Status: StatusSkipped, SkipKind: SkipKindFailedDependency}
			delete(prior.InFlightSteps, "produce")
			prior.Variables["retained"] = "unrelated value"
			if err := SaveState(cfg.ProjectDir, prior); err != nil {
				t.Fatal(err)
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			entry := commandOperatorRecoveryEntry(t, cfg)
			if !entry.CanAccept || entry.ReceiptToken != original.ReceiptToken || !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatalf("false workflow completion hid or changed its unfinished command: %+v", entry)
			}
			const reason = "Verified the original command and descendants ended and recovered its complete outcome"
			accepted, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID,
				entry.StepID, entry.ReceiptToken, reason, tc.exitCode, output)
			if err != nil || accepted.Replayed || accepted.Command.ReceiptToken != entry.ReceiptToken {
				t.Fatalf("recover falsely completed command: %+v %v", accepted, err)
			}
			saved, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Status != StatusFailed || !saved.FinishedAt.Equal(finished) ||
				!saved.UpdatedAt.Equal(accepted.Command.ResolvedAt) || !saved.LastCheckpointAt.Equal(prior.LastCheckpointAt) ||
				saved.Steps["produce"].Status != tc.status || saved.Steps["consume"].Status != StatusSkipped ||
				saved.Variables["retained"] != "unrelated value" || saved.Variables["produced"] != nil {
				t.Fatalf("acceptance changed scheduler evidence or did not repair terminal status: %+v", saved)
			}
			if len(saved.Errors) != len(prior.Errors)+1 {
				t.Fatalf("status repair did not add one audit diagnostic: %+v", saved.Errors)
			}
			diagnostic := saved.Errors[len(saved.Errors)-1]
			if diagnostic.Type != "recovery" || diagnostic.StepID != entry.StepID || !diagnostic.Fatal ||
				!diagnostic.Timestamp.Equal(accepted.Command.ResolvedAt) || !strings.Contains(diagnostic.Message, "unsettled") || !strings.Contains(diagnostic.Message, "resume") {
				t.Fatalf("status repair lost its reason: %+v", diagnostic)
			}
			if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "dependent")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acceptance dispatched dependent work: %v", err)
			}
			if err := os.WriteFile(filepath.Join(cfg.ProjectDir, "resume-allowed"), []byte("allow"), 0600); err != nil {
				t.Fatal(err)
			}
			resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer resumeCancel()
			final, err := NewExecutor(cfg).Resume(resumeCtx, workflow, saved, nil)
			if tc.exitCode == 0 {
				if err != nil || final.Status != StatusCompleted {
					t.Fatalf("verified command could not resume after status repair: %+v %v", final, err)
				}
				if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "dependent")); err != nil || string(data) != "42" {
					t.Fatalf("accepted command output was not published normally: %q %v", data, err)
				}
			} else if err == nil || final.Status != StatusFailed || final.Steps["produce"].Error == nil || final.Steps["produce"].Error.Type != "exit" {
				t.Fatalf("accepted unsuccessful command lost its failure: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "once\n" {
				t.Fatalf("recovery repeated original effects: %q %v", data, err)
			}
			before = commandOperatorRecoveryBytes(t, cfg)
			again, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID,
				entry.StepID, entry.ReceiptToken, reason, tc.exitCode, output)
			if err != nil || !again.Replayed || !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatalf("repeating acceptance reopened a finished outcome: %+v %v", again, err)
			}
		})
	}
}

func TestCommandOperatorRecoveryPrematureCompletionRetainsOtherUncertainty(t *testing.T) {
	t.Parallel()
	cfg, workflow, prior, output := commandOperatorRecoveryFixture(t, 0, "direct")
	entry := commandOperatorRecoveryEntry(t, cfg)
	prior.Status = StatusCompleted
	prior.Steps[entry.StepID] = StepResult{StepID: entry.StepID, Status: StatusFailed}
	delete(prior.InFlightSteps, entry.StepID)
	// An intent checkpoint is ambiguous even when it has no recorded PID.
	// Accepting the producer must not erase another command's replay fence.
	hash, err := commandDefinitionHash(&workflow.Steps[1])
	if err != nil {
		t.Fatal(err)
	}
	other := CommandExecutionState{Version: commandExecutionVersion, StepID: "consume", StepHash: hash,
		Status: commandExecutionStarting, StartedAt: time.Now().UTC()}
	prior.CommandExecutions[other.StepID] = other
	prior.Steps[other.StepID] = StepResult{StepID: other.StepID, Status: StatusFailed}
	if err := SaveState(cfg.ProjectDir, prior); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID,
		entry.StepID, entry.ReceiptToken, "Verified only the original producer group ended", 0, output); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadState(cfg.ProjectDir, cfg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(other)
	got, _ := json.Marshal(saved.CommandExecutions[other.StepID])
	if saved.Status != StatusFailed || !bytes.Equal(want, got) {
		t.Fatalf("acceptance changed unrelated launch evidence: %+v", saved)
	}
	before := commandOperatorRecoveryBytes(t, cfg)
	if _, err := NewExecutor(cfg).Resume(context.Background(), workflow, saved, nil); err == nil || !strings.Contains(err.Error(), `command step "consume" has an unresolved launch`) {
		t.Fatalf("one acceptance bypassed a second uncertain launch: %v", err)
	}
	if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
		t.Fatal("refused resume changed another command's unresolved checkpoint")
	}
}

func TestCommandOperatorRecoveryPrematureCompletionRefusalsPreserveState(t *testing.T) {
	t.Parallel()
	for _, status := range []ExecutionStatus{StatusCompleted, StatusSkipped, StatusPending, StatusRunning, ""} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			cfg, _, prior, output := commandOperatorRecoveryFixture(t, 0, "direct")
			entry := commandOperatorRecoveryEntry(t, cfg)
			prior.Status = StatusCompleted
			prior.Steps[entry.StepID] = StepResult{StepID: entry.StepID, Status: status}
			if err := SaveState(cfg.ProjectDir, prior); err != nil {
				t.Fatal(err)
			}
			before := commandOperatorRecoveryBytes(t, cfg)
			entry = commandOperatorRecoveryEntry(t, cfg)
			if entry.CanAccept {
				t.Fatalf("completed workflow without an unsuccessful source advertised recovery: %+v", entry)
			}
			if _, err := AcceptCommandExecutionContext(context.Background(), cfg.ProjectDir, cfg.RunID,
				entry.StepID, entry.ReceiptToken, "Verified the original command ended", 0, output); err == nil {
				t.Fatal("acceptance replaced potentially consumed output")
			}
			if !bytes.Equal(before, commandOperatorRecoveryBytes(t, cfg)) {
				t.Fatal("refused recovery changed workflow status or command evidence")
			}
		})
	}
}

func TestUntilPredicateOperatorRecoveryResumesWithoutRepeatingEffects(t *testing.T) {
	t.Parallel()
	for _, exitCode := range []int{0, 7} {
		t.Run(fmt.Sprintf("exit_%d", exitCode), func(t *testing.T) {
			t.Parallel()
			executor := newCommandTestExecutor(t)
			executor.config.RunID = executor.state.RunID
			waitRelease, release := newShellGate(t, executor.config.ProjectDir, "release")
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: executor.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{
					{ID: "poll", Loop: &LoopConfig{
						Until:         fmt.Sprintf("printf 'predicate\\n' >> predicates; %s; if [ \"$(wc -l < bodies)\" -ge 2 ]; then exit 0; fi; exit %d", waitRelease, exitCode),
						MaxIterations: IntOrExpr{Value: 2},
						Collect:       "values",
						Steps:         []Step{{ID: "body", Command: "printf 'body\\n' >> bodies; printf retained"}},
					}},
					{ID: "consume", DependsOn: []string{"poll"}, Command: "printf consumed > dependent"},
				},
			}
			frozen, path, err := SnapshotWorkflow(context.Background(), executor.config.ProjectDir, workflow)
			if err != nil {
				t.Fatal(err)
			}
			executor.config.WorkflowFile = path
			executor.state.WorkflowFile, executor.state.Session = path, executor.config.Session
			executor.state.Status, executor.state.StartedAt = StatusRunning, time.Now()
			executor.graph, executor.limits = NewDependencyGraph(frozen), frozen.Settings.Limits.EffectiveLimits()
			parent := &frozen.Steps[0]
			executor.beginForeachState(parent.ID, 2)
			executor.markForeachIterationStarted(parent.ID, 0, 2)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			body, shouldBreak, _, complete := executor.loopExec.executeIteration(ctx, parent, parent.Loop, frozen, 0)
			if shouldBreak || !complete || len(body) != 1 || body[0].Status != StatusCompleted {
				t.Fatalf("initial body failed: %+v", body)
			}

			// Capture the real running predicate after its body has settled,
			// then let the entire native process group finish before acceptance.
			predicate := untilPredicateStep(parent, parent.Loop, 0)
			done := make(chan StepResult, 1)
			go func() { done <- executor.executeCommand(ctx, &predicate, frozen) }()
			var captured *ExecutionState
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				prior, err := LoadState(executor.config.ProjectDir, executor.config.RunID)
				if err == nil && prior.CommandExecutions[predicate.ID].Status == commandExecutionRunning {
					if data, err := os.ReadFile(filepath.Join(executor.config.ProjectDir, "predicates")); err == nil && string(data) == "predicate\n" {
						captured = prior
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
			if captured == nil {
				t.Fatal("predicate did not publish its running receipt and effect")
			}
			release()
			select {
			case result := <-done:
				want := StatusCompleted
				if exitCode != 0 {
					want = StatusFailed
				}
				if result.Status != want || (exitCode != 0 && (result.Error == nil || result.Error.Type != "exit")) {
					t.Fatalf("initial predicate did not settle with exit %d: %+v", exitCode, result)
				}
				if exitCode != 0 && result.Error.Message != commandExitStepError(&predicate, exitCode).Message {
					t.Fatalf("original predicate had a different exit outcome: %+v", result)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("original predicate group did not finish")
			}
			if err := SaveState(executor.config.ProjectDir, captured); err != nil {
				t.Fatal(err)
			}
			entry := commandOperatorRecoveryEntry(t, executor.config)
			if entry.StepID != predicate.ID || !entry.CanAccept || entry.Status != commandExecutionRunning {
				t.Fatalf("until predicate was not exposed for operator recovery: %+v", entry)
			}

			// Structural recognition must not relax the existing protection
			// for an iteration that has already consumed its result.
			originalProgress := captured.ForeachState[parent.ID]
			completed := originalProgress
			completed.CompletedIterationIDs = []string{loopIterationID(parent.ID, 0)}
			completed.CurrentIteration = 1
			captured.ForeachState[parent.ID] = completed
			if err := SaveState(executor.config.ProjectDir, captured); err != nil {
				t.Fatal(err)
			}
			beforeRefusal := commandOperatorRecoveryBytes(t, executor.config)
			refused := commandOperatorRecoveryEntry(t, executor.config)
			if refused.CanAccept {
				t.Fatalf("completed iteration advertised replaceable predicate evidence: %+v", refused)
			}
			const reason = "Verified the original predicate group ended and its final exit status"
			if _, err := AcceptCommandExecutionContext(context.Background(), executor.config.ProjectDir, executor.config.RunID,
				predicate.ID, entry.ReceiptToken, reason, exitCode, ""); err == nil {
				t.Fatal("operator acceptance replaced a consumed iteration decision")
			}
			if !bytes.Equal(beforeRefusal, commandOperatorRecoveryBytes(t, executor.config)) {
				t.Fatal("refused predicate acceptance changed its checkpoint")
			}
			captured.ForeachState[parent.ID] = originalProgress
			if err := SaveState(executor.config.ProjectDir, captured); err != nil {
				t.Fatal(err)
			}

			accepted, err := AcceptCommandExecutionContext(context.Background(), executor.config.ProjectDir, executor.config.RunID,
				predicate.ID, entry.ReceiptToken, reason, exitCode, "")
			if err != nil || accepted == nil || accepted.Replayed || accepted.Command.ExitCode == nil || *accepted.Command.ExitCode != exitCode {
				t.Fatalf("accept predicate outcome: %+v %v", accepted, err)
			}
			acceptedBytes := commandOperatorRecoveryBytes(t, executor.config)
			repeated, err := AcceptCommandExecutionContext(context.Background(), executor.config.ProjectDir, executor.config.RunID,
				predicate.ID, entry.ReceiptToken, reason, exitCode, "")
			if err != nil || repeated == nil || !repeated.Replayed || !bytes.Equal(acceptedBytes, commandOperatorRecoveryBytes(t, executor.config)) {
				t.Fatalf("repeated predicate acceptance changed its decision: %+v %v", repeated, err)
			}
			if _, err := os.Stat(filepath.Join(executor.config.ProjectDir, "dependent")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("acceptance dispatched dependent work: %v", err)
			}
			prior, err := LoadState(executor.config.ProjectDir, executor.config.RunID)
			if err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(executor.config).Resume(context.Background(), frozen, prior, nil)
			if err != nil || final == nil || final.Status != StatusCompleted {
				t.Fatalf("resume did not consume accepted predicate: %+v %v", final, err)
			}
			wantCount := 1
			if exitCode != 0 {
				wantCount = 2
			}
			for _, name := range []string{"bodies", "predicates"} {
				data, err := os.ReadFile(filepath.Join(executor.config.ProjectDir, name))
				if err != nil || strings.Count(string(data), "\n") != wantCount {
					t.Fatalf("accepted predicate repeated or skipped %s: %q (%v), want %d effects", name, data, err, wantCount)
				}
			}
			values, ok := final.Variables["values"].([]interface{})
			if !ok || len(values) != wantCount {
				t.Fatalf("recovery lost or duplicated collected body output: %#v", final.Variables["values"])
			}
			for _, value := range values {
				if value != "retained" {
					t.Fatalf("recovery changed collected body output: %#v", values)
				}
			}
			record := final.CommandExecutions[predicate.ID]
			if record.ResolutionToken != entry.ReceiptToken || record.ResolutionExitCode != exitCode || record.Result.Error != nil {
				t.Fatalf("resume changed immutable operator evidence: %+v", record)
			}
			if data, err := os.ReadFile(filepath.Join(executor.config.ProjectDir, "dependent")); err != nil || string(data) != "consumed" {
				t.Fatalf("settled loop did not release its dependent: %q (%v)", data, err)
			}
		})
	}
}
