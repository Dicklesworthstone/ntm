package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func (o *Orchestrator) RegisterAuthFlow(provider string, flow AuthFlow) {
	o.authFlows[provider] = flow
}

// newRestartTestOrchestrator supplies an observed pane without consulting a
// live tmux server. The deliberately nonexistent PID cannot match a process on
// the test host; persistent-shell proof is an explicit fixture seam. Tests of
// the production tmux input guards below keep those input closures intact.
func newRestartTestOrchestrator(t *testing.T, cfg *config.Config, paneID string, typ tmux.AgentType, command string) (*Orchestrator, *tmux.Pane) {
	t.Helper()
	pane := &tmux.Pane{
		ID: paneID, PID: 1 << 30, Type: typ, RecordedType: typ,
		Title: "auth-test__" + string(typ) + "_1", Command: command,
	}
	orch := NewOrchestrator(cfg)
	orch.lifecycle = rotation.NewLifecycleCoordinator()
	orch.lookupPane = func(_ context.Context, requested string) (tmux.Pane, error) {
		if requested != pane.ID {
			return tmux.Pane{}, fmt.Errorf("unexpected pane %q, want %q", requested, pane.ID)
		}
		return *pane, nil
	}
	orch.verifyShell = func(context.Context, tmux.Pane) error { return nil }
	orch.inspectShell = func(_ context.Context, p tmux.Pane) (restartShellState, error) {
		return restartShellState{rootStarted: "fixture-start", idle: p.IdleShell()}, nil
	}
	orch.snapshotProcess = func(_ context.Context, pid int) (process.SnapshotProcess, bool, error) {
		if pid == pane.PID {
			return process.SnapshotProcess{
				PID: pid, PGID: pid, TPGID: pid + 1, State: "Ss", Command: "bash", Started: "fixture-start",
			}, true, nil
		}
		if pid == pane.PID+1 {
			return process.SnapshotProcess{
				PID: pid, PPID: pane.PID, PGID: pid, TPGID: pid, State: "S+", Command: pane.Command, Started: "fixture-agent-start",
			}, true, nil
		}
		return process.SnapshotProcess{}, false, nil
	}
	orch.readLaunchSpec = func(context.Context, string) (*tmux.AgentLaunchSpec, error) { return nil, nil }
	orch.sleep = func(time.Duration) {}
	return orch, pane
}

func startPreparedRestartForTest(t *testing.T, orch *Orchestrator, restart RestartContext) error {
	t.Helper()
	launch, err := orch.PrepareNewAgentSession(t.Context(), restart)
	if err != nil {
		return err
	}
	return launch(t.Context())
}

// =============================================================================
// NewOrchestrator
// =============================================================================

func TestNewOrchestrator(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	orch := NewOrchestrator(cfg)

	if orch == nil {
		t.Fatal("NewOrchestrator returned nil")
	}
	if orch.cfg != cfg {
		t.Error("config not stored correctly")
	}
	if orch.authFlows == nil {
		t.Error("authFlows map should be initialized")
	}
	if len(orch.authFlows) != 0 {
		t.Errorf("authFlows should be empty, got %d entries", len(orch.authFlows))
	}
	if orch.lookupPane == nil || orch.verifyShell == nil {
		t.Error("live pane and persistent-shell observations should be set")
	}
	if orch.panes == nil {
		t.Error("bound pane identities should be initialized")
	}
	if orch.sendKeys == nil {
		t.Error("sendKeys should be set")
	}
	if orch.sendInterrupt == nil {
		t.Error("sendInterrupt should be set")
	}
	if orch.buildPaneCommand == nil {
		t.Error("buildPaneCommand should be set")
	}
	if orch.sanitizePaneCommand == nil {
		t.Error("sanitizePaneCommand should be set")
	}
	if orch.setLaunchSpec == nil {
		t.Error("setLaunchSpec should be set")
	}
	if orch.promptBrowserAuth == nil {
		t.Error("promptBrowserAuth should be set")
	}
	if orch.sleep == nil {
		t.Error("sleep should be set")
	}
}

// =============================================================================
// RegisterAuthFlow
// =============================================================================

type mockAuthFlow struct{}

func (m *mockAuthFlow) InitiateAuth(context.Context, string) error { return nil }

func TestRegisterAuthFlow(t *testing.T) {
	t.Parallel()

	orch := NewOrchestrator(config.Default())

	t.Run("register single flow", func(t *testing.T) {
		flow := &mockAuthFlow{}
		orch.RegisterAuthFlow("claude", flow)
		if got, ok := orch.authFlows["claude"]; !ok {
			t.Error("flow not registered")
		} else if got != flow {
			t.Error("wrong flow stored")
		}
	})

	t.Run("register multiple flows", func(t *testing.T) {
		orch2 := NewOrchestrator(config.Default())
		orch2.RegisterAuthFlow("claude", &mockAuthFlow{})
		orch2.RegisterAuthFlow("codex", &mockAuthFlow{})
		orch2.RegisterAuthFlow("gemini", &mockAuthFlow{})
		if len(orch2.authFlows) != 3 {
			t.Errorf("got %d flows, want 3", len(orch2.authFlows))
		}
	})

	t.Run("overwrite existing flow", func(t *testing.T) {
		orch3 := NewOrchestrator(config.Default())
		flow1 := &mockAuthFlow{}
		flow2 := &mockAuthFlow{}
		orch3.RegisterAuthFlow("claude", flow1)
		orch3.RegisterAuthFlow("claude", flow2)
		if orch3.authFlows["claude"] != flow2 {
			t.Error("flow should be overwritten")
		}
		if len(orch3.authFlows) != 1 {
			t.Errorf("got %d flows, want 1", len(orch3.authFlows))
		}
	})
}

func TestOrchestratorExecuteReauthRefusesInvalidTargetsBeforeInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Orchestrator, *tmux.Pane, map[int]process.SnapshotProcess)
	}{
		{"non-Claude", func(_ *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Type = tmux.AgentCodex }},
		{"dead pane", func(_ *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Dead = true }},
		{"service pane", func(_ *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Service = "cass" }},
		{"rotation owner", func(_ *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) {
			p.RotationToken = "context-rotation"
		}},
		{"unknown foreground command", func(_ *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Command = "" }},
		{"missing local root", func(_ *Orchestrator, p *tmux.Pane, procs map[int]process.SnapshotProcess) { delete(procs, p.PID) }},
		{"missing local foreground", func(_ *Orchestrator, p *tmux.Pane, procs map[int]process.SnapshotProcess) {
			delete(procs, procs[p.PID].TPGID)
		}},
		{"root shell owns terminal", func(_ *Orchestrator, p *tmux.Pane, procs map[int]process.SnapshotProcess) {
			root := procs[p.PID]
			root.TPGID = root.PGID
			procs[p.PID] = root
		}},
		{"remote shell never probes local PID", func(o *Orchestrator, p *tmux.Pane, _ map[int]process.SnapshotProcess) {
			o.client.Remote = "test-host"
			p.Command = "bash"
			o.snapshotProcess = func(context.Context, int) (process.SnapshotProcess, bool, error) {
				t.Fatal("remote pane PID inspected locally")
				return process.SnapshotProcess{}, false, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, pane, procs, _, path := newReauthTestOrchestrator(t, "", "old output", "Login successful")
			tc.change(o, pane, procs)
			if err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", nil); err == nil {
				t.Fatal("invalid target accepted for reauthentication")
			}
			calls, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if len(calls) != 0 {
				t.Fatalf("invalid target reached tmux: %s", calls)
			}
		})
	}
}

func TestOrchestratorExecuteReauthRefusesHeldLease(t *testing.T) {
	o, _, _, _, path := newReauthTestOrchestrator(t, "", "old output", "Login successful")
	lease, err := o.lifecycle.Acquire("%42", "context-rotation", "other-operation", "context_rotation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.lifecycle.Abort(lease, "test cleanup") })
	err = o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", nil)
	if !errors.Is(err, rotation.ErrLifecycleLeaseHeld) {
		t.Fatalf("held lease = %v, want lifecycle conflict", err)
	}
	calls, readErr := os.ReadFile(path)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	if len(calls) != 0 {
		t.Fatalf("lease conflict reached auth transport: %s", calls)
	}
	state, ok := o.lifecycle.Snapshot("%42")
	if !ok || state.OwnerID != lease.OwnerID || state.OpID != lease.OpID || state.State != rotation.StateDraining {
		t.Fatalf("conflicting owner changed another operation's lease: %+v", state)
	}
}

func TestOrchestratorExecuteReauthRejectsReplacementDuringBrowserWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*tmux.Pane, map[int]process.SnapshotProcess)
	}{
		{"new pane process", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.PID++ }},
		{"new agent type", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Type = tmux.AgentCodex }},
		{"cleared recorded type", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.RecordedType = "" }},
		{"new rotation owner", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.RotationToken = "other-owner" }},
		{"pane became service", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Service = "cass" }},
		{"pane died", func(p *tmux.Pane, _ map[int]process.SnapshotProcess) { p.Dead = true }},
		{"shell generation changed", func(p *tmux.Pane, procs map[int]process.SnapshotProcess) {
			root := procs[p.PID]
			root.Started = "replacement shell"
			procs[p.PID] = root
		}},
		{"Claude generation changed under same shell", func(p *tmux.Pane, procs map[int]process.SnapshotProcess) {
			child := procs[procs[p.PID].TPGID]
			child.Started = "replacement Claude"
			procs[child.PID] = child
		}},
		{"new foreground process under same shell", func(p *tmux.Pane, procs map[int]process.SnapshotProcess) {
			root := procs[p.PID]
			child := procs[root.TPGID]
			child.PID++
			child.PGID = child.PID
			root.TPGID = child.PID
			procs[child.PID], procs[p.PID] = child, root
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, pane, procs, _, path := newReauthTestOrchestrator(t, "", "old output", "Visit https://claude.ai/login?attempt=current", "Login successful")
			progressed := false
			err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", func(result AuthResult) {
				if result.State != AuthNeedsBrowser {
					t.Fatalf("progress = %+v, want browser prompt", result)
				}
				progressed = true
				if _, conflict := o.lifecycle.Acquire("%42", "another-owner", "other-op", "context_rotation"); !errors.Is(conflict, rotation.ErrLifecycleLeaseHeld) {
					t.Fatalf("browser wait released its lease: %v", conflict)
				}
				tc.change(pane, procs)
			})
			if !progressed || !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("replacement accepted: progressed=%v err=%v", progressed, err)
			}
			calls, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.Contains(string(calls), "/login") || strings.Contains(string(calls), "continue-task") {
				t.Fatalf("unexpected auth input after replacement: %s", calls)
			}
			state, ok := o.lifecycle.Snapshot("%42")
			if !ok || state.State != rotation.StateFailedRecoverable || state.LastCheckpoint != "browser_auth" || o.lifecycle.IsActive("%42") {
				t.Fatalf("replacement cleanup = %+v, want recoverable released browser checkpoint", state)
			}
		})
	}
}

func TestOrchestratorExecuteReauthRejectsNewAuthFrameBeforeContinuation(t *testing.T) {
	for _, later := range []string{"Login failed", "Enter code:", "Visit https://claude.ai/login?attempt=new"} {
		t.Run(later, func(t *testing.T) {
			o, _, _, _, path := newReauthTestOrchestrator(t, "", "old output", "Login successful", later)
			err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", nil)
			if err == nil || !strings.Contains(err.Error(), "authentication changed") {
				t.Fatalf("new auth frame accepted for continuation: %v", err)
			}
			calls, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(calls), "continue-task") {
				t.Fatalf("continuation reached a new auth prompt: %s", calls)
			}
			state, _ := o.lifecycle.Snapshot("%42")
			if state.State != rotation.StateFailedRecoverable || state.LastCheckpoint != "continuation" || o.lifecycle.IsActive("%42") {
				t.Fatalf("continuation refusal left incorrect lifecycle state: %+v", state)
			}
		})
	}
}

func TestOrchestratorExecuteReauthRejectsAuthChangeBeforeContinuationEnter(t *testing.T) {
	o, _, _, _, path := newReauthTestOrchestrator(t, "", "old output", "Login successful", "❯", "Enter code:")
	err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", nil)
	if err == nil || !strings.Contains(err.Error(), "authentication changed") {
		t.Fatalf("new challenge before Enter was accepted: %v", err)
	}
	calls, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(calls), "continue-task") {
		t.Fatalf("fixture never reached continuation text: %s", calls)
	}
	enters := 0
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "if-shell ") && strings.Contains(line, "'Enter'") {
			enters++
		}
	}
	if enters != 1 {
		t.Fatalf("only /login should receive Enter after auth changed; got %d: %s", enters, calls)
	}
	state, _ := o.lifecycle.Snapshot("%42")
	if state.State != rotation.StateFailedRecoverable || state.LastCheckpoint != "continuation" || o.lifecycle.IsActive("%42") {
		t.Fatalf("interrupted continuation kept a live lease: %+v", state)
	}
}

func TestOrchestratorExecuteReauthSupportsDirectAgentWithoutShellProof(t *testing.T) {
	o, pane, procs, _, _ := newReauthTestOrchestrator(t, "", "old output", "Login successful")
	root := procs[pane.PID]
	root.Command = "claude"
	root.TPGID = root.PGID
	procs[pane.PID] = root
	o.verifyShell = func(context.Context, tmux.Pane) error {
		t.Fatal("in-place authentication required a persistent shell")
		return nil
	}
	if err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "", nil); err != nil {
		t.Fatalf("direct agent authentication: %v", err)
	}
}

// =============================================================================
// Foreground shell readiness
// =============================================================================

func TestWaitForShellPromptRejectsProviderComposers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		typ     tmux.AgentType
	}{
		{"Claude composer", "claude", tmux.AgentClaude},
		{"Codex composer", "codex", tmux.AgentCodex},
		{"Antigravity angle-bracket composer", "agy", tmux.AgentAntigravity},
		{"wrapped agent", "node", tmux.AgentClaude},
		{"unknown foreground process", "", tmux.AgentClaude},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch, _ := newRestartTestOrchestrator(t, config.Default(), "%42", tt.typ, tt.command)
			// Providers can display a bare '>', '$', or '%' while still owning
			// input. Readiness must come from the foreground process, without
			// depending on a particular capture or prompt spelling.
			if err := orch.WaitForShellPrompt("%42", 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("provider input must not count as a shell: %v", err)
			}
		})
	}
}

// =============================================================================
// WaitForShellPrompt
// =============================================================================

func TestWaitForShellPrompt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		commands []string
		timeout  time.Duration
		wantErr  bool
	}{
		{
			name:     "detect foreground bash immediately",
			commands: []string{"bash"},
			timeout:  time.Second,
		},
		{
			name:     "wait for agent to return to zsh",
			commands: []string{"claude", "zsh"},
			timeout:  2 * time.Second,
		},
		{
			name:     "detect foreground fish without prompt text",
			commands: []string{"fish"},
			timeout:  time.Second,
		},
		{
			name:     "timeout while provider still owns input",
			commands: []string{"claude"},
			timeout:  20 * time.Millisecond,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentClaude, tt.commands[0])
			idx := 0
			orch.lookupPane = func(context.Context, string) (tmux.Pane, error) {
				observed := *pane
				observed.Command = tt.commands[idx]
				if idx+1 < len(tt.commands) {
					idx++
				}
				return observed, nil
			}

			start := time.Now()
			err := orch.WaitForShellPrompt("%42", tt.timeout)
			duration := time.Since(start)

			if (err != nil) != tt.wantErr {
				t.Errorf("WaitForShellPrompt() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr && duration > tt.timeout {
				t.Errorf("WaitForShellPrompt() took %v, want < %v", duration, tt.timeout)
			}
		})
	}
}

func TestWaitForShellPromptReturnsObservationError(t *testing.T) {
	t.Parallel()
	orch, _ := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentClaude, "bash")
	want := errors.New("tmux server unavailable")
	orch.lookupPane = func(context.Context, string) (tmux.Pane, error) {
		return tmux.Pane{}, want
	}

	err := orch.WaitForShellPrompt("%42", time.Second)
	if !errors.Is(err, want) {
		t.Fatalf("WaitForShellPrompt() error = %v, want wrapped %v", err, want)
	}
}

func TestWaitForShellPromptRequiresPersistentShell(t *testing.T) {
	t.Parallel()
	orch, _ := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentClaude, "bash")
	want := errors.New("pane root is a script, not a persistent interactive shell")
	orch.verifyShell = func(context.Context, tmux.Pane) error { return want }
	if err := orch.WaitForShellPrompt("%42", time.Second); !errors.Is(err, want) {
		t.Fatalf("unverified shell was accepted: %v", err)
	}
}

func TestWaitForShellPromptRefusesReplacementDuringReadinessCheck(t *testing.T) {
	t.Parallel()
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentClaude, "bash")
	observations := 0
	orch.lookupPane = func(context.Context, string) (tmux.Pane, error) {
		observed := *pane
		observations++
		if observations > 1 {
			observed.PID++
		}
		return observed, nil
	}
	if err := orch.WaitForShellPrompt("%42", time.Second); !errors.Is(err, tmux.ErrPaneIdentityChanged) {
		t.Fatalf("replacement shell was adopted during readiness check: %v", err)
	}
}

// =============================================================================
// RestartContext fields
// =============================================================================

func TestRestartContextFields(t *testing.T) {
	t.Parallel()

	ctx := RestartContext{
		PaneID:      "%42",
		Provider:    "claude",
		TargetEmail: "user@example.com",
		ModelAlias:  "opus",
		SessionName: "test-session",
		PaneIndex:   3,
		ProjectDir:  "/data/projects/myapp",
	}

	if ctx.PaneID != "%42" {
		t.Errorf("PaneID = %q", ctx.PaneID)
	}
	if ctx.Provider != "claude" {
		t.Errorf("Provider = %q", ctx.Provider)
	}
	if ctx.PaneIndex != 3 {
		t.Errorf("PaneIndex = %d", ctx.PaneIndex)
	}
}

// =============================================================================
// PromptBrowserAuth
// =============================================================================

func TestPromptBrowserAuth(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	err := promptBrowserAuth(strings.NewReader("\n"), &out, "backup@example.com")
	if err != nil {
		t.Fatalf("promptBrowserAuth error: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"Browser authentication required",
		"backup@example.com",
		"Press ENTER to continue",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt output missing %q: %q", want, got)
		}
	}
}

func TestPromptBrowserAuthRequiresExplicitEnter(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	err := promptBrowserAuth(strings.NewReader(""), &out, "backup@example.com")
	if err == nil {
		t.Fatal("expected promptBrowserAuth to fail on EOF without ENTER confirmation")
	}
	if !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("promptBrowserAuth error %q missing confirmation context", err)
	}
}

func TestOrchestrator_ExecuteRestartStrategyConfirmsBeforeStopping(t *testing.T) {
	cfg := config.Default()
	cfg.Agents.Claude = "claude --model {{.Model}}"

	orch, pane := newRestartTestOrchestrator(t, cfg, "%1", tmux.AgentClaude, "claude")
	orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		return spec.Validate(tmux.AgentClaude)
	}
	orch.sleep = func(time.Duration) {}

	var events []string
	orch.sendKeys = func(paneID, keys string, enter bool) error {
		events = append(events, "exit")
		pane.Command = "bash"
		return nil
	}
	orch.sendInterrupt = func(paneID string) error {
		events = append(events, "interrupt")
		return nil
	}
	orch.promptBrowserAuth = func(email string) error {
		if email != "backup@example.com" {
			t.Errorf("prompt email = %q, want backup@example.com", email)
		}
		if pane.Command != "claude" {
			t.Errorf("agent was stopped before browser confirmation: command=%q", pane.Command)
		}
		events = append(events, "prompt")
		return nil
	}
	orch.sanitizePaneCommand = func(cmd string) (string, error) {
		return cmd, nil
	}
	orch.buildPaneCommand = func(dir, cmd string) (string, error) {
		return cmd, nil
	}
	orch.sendKeysForAgent = func(paneID, keys string, enter bool, agentType tmux.AgentType) error {
		events = append(events, "start")
		return nil
	}

	err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
		PaneID:      "%1",
		Provider:    "claude",
		TargetEmail: "backup@example.com",
		SessionName: "proj",
		PaneIndex:   1,
		ProjectDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExecuteRestartStrategy error: %v", err)
	}

	if got := strings.Join(events, ","); got != "prompt,exit,start" {
		t.Fatalf("rotation must confirm before termination and relaunch, events: %v", events)
	}
}

func TestOrchestrator_ExecuteRestartStrategyPromptFailureLeavesAgentRunning(t *testing.T) {
	t.Parallel()
	readErr := errors.New("confirmation input failed")
	for _, agent := range []struct {
		typ      tmux.AgentType
		provider string
		command  string
	}{
		{tmux.AgentClaude, "claude", "claude"},
		{tmux.AgentCodex, "openai", "codex"},
		{tmux.AgentAntigravity, "google", "antigravity"},
	} {
		for _, input := range []struct {
			name string
			read func() io.Reader
			want error
		}{
			{"EOF", func() io.Reader { return strings.NewReader("") }, nil},
			{"partial line", func() io.Reader { return strings.NewReader("ready") }, nil},
			{"read failure", func() io.Reader { return iotest.ErrReader(readErr) }, readErr},
		} {
			t.Run(agent.command+"/"+input.name, func(t *testing.T) {
				t.Parallel()
				orch, pane := newRestartTestOrchestrator(t, config.Default(), "%1", agent.typ, agent.command)
				var prompts, exits, interrupts, starts, metadata int
				orch.sendKeys = func(string, string, bool) error {
					exits++
					pane.Command = "bash"
					return nil
				}
				orch.sendInterrupt = func(string) error {
					interrupts++
					pane.Command = "bash"
					return nil
				}
				orch.promptBrowserAuth = func(email string) error {
					prompts++
					return promptBrowserAuth(input.read(), io.Discard, email)
				}
				orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error {
					metadata++
					return nil
				}
				orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
					starts++
					return nil
				}

				err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
					PaneID: pane.ID, Provider: agent.provider, AgentType: string(agent.typ),
					TargetEmail: "backup@example.com", SessionName: "proj", PaneIndex: 1,
					ProjectDir: t.TempDir(),
				})
				if err == nil || !strings.Contains(err.Error(), "browser auth prompt") {
					t.Fatalf("expected browser confirmation failure, got %v", err)
				}
				if input.want != nil && !errors.Is(err, input.want) {
					t.Errorf("confirmation error = %v, want %v", err, input.want)
				}
				if prompts != 1 || exits != 0 || interrupts != 0 || starts != 0 || metadata != 0 {
					t.Errorf("failed confirmation mutated pane: prompts=%d exits=%d interrupts=%d starts=%d metadata=%d",
						prompts, exits, interrupts, starts, metadata)
				}
				if pane.Command != agent.command {
					t.Errorf("agent was stopped on failed confirmation: command=%q", pane.Command)
				}
				state, ok := orch.lifecycle.Snapshot(pane.ID)
				if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "aborted" || orch.lifecycle.IsActive(pane.ID) {
					t.Errorf("untouched rejection must release its lease to idle: %+v", state)
				}
			})
		}
	}
}

func TestOrchestrator_ExecuteRestartStrategyUnconfirmedLeavesAgentRunning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"EOF", "", "browser account confirmation not received"},
		{"partial line", "ready", "browser account confirmation not received"},
		{"canceled at confirmation", "\n", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orch, _ := newRestartTestOrchestrator(t, config.Default(), "%1", tmux.AgentCodex, "codex")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			orch.promptBrowserAuth = func(email string) error {
				err := promptBrowserAuth(strings.NewReader(tc.input), io.Discard, email)
				if err == nil {
					cancel()
				}
				return err
			}
			orch.sendKeys = func(string, string, bool) error { t.Fatal("sent exit"); return nil }
			orch.sendInterrupt = func(string) error { t.Fatal("sent interrupt"); return nil }
			orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error { t.Fatal("wrote metadata"); return nil }
			orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error { t.Fatal("relaunched agent"); return nil }

			err := orch.ExecuteRestartStrategy(ctx, RestartContext{PaneID: "%1", Provider: "codex"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("restart error = %v, want %q", err, tc.want)
			}
			state, ok := orch.lifecycle.Snapshot("%1")
			if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "aborted" || orch.lifecycle.IsActive("%1") {
				t.Fatalf("unconfirmed restart retained a lease or recovery checkpoint: %+v", state)
			}
		})
	}
}

func TestOrchestrator_ExecuteRestartStrategyRechecksAfterBrowserAuth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*tmux.Pane)
	}{
		{"shell process replaced", func(p *tmux.Pane) { p.PID++ }},
		{"pane retagged", func(p *tmux.Pane) { p.Type = tmux.AgentCodex }},
		{"recorded type changed", func(p *tmux.Pane) { p.RecordedType = tmux.AgentCodex }},
		{"recorded type cleared", func(p *tmux.Pane) { p.RecordedType = "" }},
		{"pane quarantined", func(p *tmux.Pane) { p.RotationToken = "another-rotation" }},
		{"pane died", func(p *tmux.Pane) { p.Dead = true }},
		{"pane became service", func(p *tmux.Pane) { p.Service = "cass" }},
		{"agent resumed at its composer", func(p *tmux.Pane) { p.Command = "claude" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%12", tmux.AgentClaude, "bash")
			prompted := false
			orch.promptBrowserAuth = func(string) error {
				prompted = true
				tc.change(pane)
				return nil
			}
			metadata, starts, exits := 0, 0, 0
			orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error { metadata++; return nil }
			orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error { starts++; return nil }
			orch.sendKeys = func(string, string, bool) error { exits++; return nil }
			orch.sendInterrupt = func(string) error { exits++; return nil }
			err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
				PaneID: "%12", Provider: "claude", AgentType: "cc", TargetEmail: "backup@example.com",
				SessionName: "proj", PaneIndex: 1, ProjectDir: t.TempDir(),
			})
			if err == nil || !prompted {
				t.Fatalf("restart must refuse the change after browser confirmation: prompted=%v err=%v", prompted, err)
			}
			if metadata != 0 || starts != 0 || exits != 0 {
				t.Fatalf("unsafe restart side effects: metadata=%d starts=%d exits=%d", metadata, starts, exits)
			}
		})
	}
}

func TestOrchestrator_ExecuteRestartStrategyRechecksForegroundAfterBrowserAuth(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"replacement PID", "reused PID", "missing process", "read failure"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%12", tmux.AgentCodex, "codex")
			foregroundPID := pane.PID + 1
			foregroundStarted := "original-agent"
			confirmed := false
			readErr := errors.New("foreground process unavailable")
			orch.snapshotProcess = func(_ context.Context, pid int) (process.SnapshotProcess, bool, error) {
				if pid == pane.PID {
					return process.SnapshotProcess{
						PID: pid, PGID: pid, TPGID: foregroundPID, State: "Ss", Command: "bash", Started: "fixture-start",
					}, true, nil
				}
				if pid == foregroundPID {
					if confirmed && change == "missing process" {
						return process.SnapshotProcess{}, false, nil
					}
					if confirmed && change == "read failure" {
						return process.SnapshotProcess{}, false, readErr
					}
					return process.SnapshotProcess{
						PID: pid, PPID: pane.PID, PGID: pid, State: "S+", Command: "codex", Started: foregroundStarted,
					}, true, nil
				}
				return process.SnapshotProcess{}, false, nil
			}
			orch.promptBrowserAuth = func(string) error {
				confirmed = true
				switch change {
				case "replacement PID":
					foregroundPID++
				case "reused PID":
					foregroundStarted = "replacement-agent"
				}
				return nil
			}
			orch.sendKeys = func(string, string, bool) error {
				t.Fatal("exit sent after the selected foreground process changed")
				return nil
			}
			orch.sendInterrupt = func(string) error {
				t.Fatal("replacement agent interrupted")
				return nil
			}
			orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error {
				t.Fatal("metadata written after the selected foreground process changed")
				return nil
			}
			orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
				t.Fatal("replacement agent started after the selected foreground process changed")
				return nil
			}

			err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
				PaneID: pane.ID, Provider: "openai", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
			})
			want := tmux.ErrPaneIdentityChanged
			if change == "read failure" {
				want = readErr
			}
			if !confirmed || !errors.Is(err, want) {
				t.Fatalf("changed foreground process must reject rotation: confirmed=%v err=%v, want %v", confirmed, err, want)
			}
			state, ok := orch.lifecycle.Snapshot(pane.ID)
			if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "aborted" || orch.lifecycle.IsActive(pane.ID) {
				t.Fatalf("unmutated process recheck failure must abort to idle: %+v", state)
			}
		})
	}
}

func TestOrchestrator_ExecuteRestartStrategyAgentExitsDuringBrowserAuth(t *testing.T) {
	t.Parallel()
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%12", tmux.AgentCodex, "codex")
	orch.promptBrowserAuth = func(string) error {
		pane.Command = "bash"
		return nil
	}
	orch.sendKeys = func(string, string, bool) error {
		t.Fatal("exit command sent into the shell after the agent exited")
		return nil
	}
	orch.sendInterrupt = func(string) error {
		t.Fatal("shell interrupted after the agent exited")
		return nil
	}
	orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		return spec.Validate(tmux.AgentCodex)
	}
	orch.sanitizePaneCommand = func(command string) (string, error) { return command, nil }
	orch.buildPaneCommand = func(_, command string) (string, error) { return command, nil }
	starts := 0
	orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
		starts++
		return nil
	}

	err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
		PaneID: pane.ID, Provider: "openai", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
	})
	if err != nil || starts != 1 {
		t.Fatalf("agent that exited during confirmation must relaunch once: starts=%d err=%v", starts, err)
	}
	state, ok := orch.lifecycle.Snapshot(pane.ID)
	if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "completed" || orch.lifecycle.IsActive(pane.ID) {
		t.Fatalf("successful relaunch must complete and release its lease: %+v", state)
	}
}

func TestOrchestrator_ExecuteRestartStrategyRejectsLostShellProof(t *testing.T) {
	t.Parallel()
	orch, _ := newRestartTestOrchestrator(t, config.Default(), "%12", tmux.AgentClaude, "bash")
	confirmed := false
	want := errors.New("process observation permission denied")
	orch.verifyShell = func(context.Context, tmux.Pane) error {
		if confirmed {
			return want
		}
		return nil
	}
	orch.promptBrowserAuth = func(string) error { confirmed = true; return nil }
	orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error {
		t.Fatal("metadata written after persistent-shell evidence became unavailable")
		return nil
	}
	orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
		t.Fatal("launch sent after persistent-shell evidence became unavailable")
		return nil
	}
	err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
		PaneID: "%12", Provider: "claude", AgentType: "cc", SessionName: "proj", ProjectDir: t.TempDir(),
	})
	if !confirmed || !errors.Is(err, want) {
		t.Fatalf("lost process evidence must stop restart: confirmed=%v err=%v", confirmed, err)
	}
}

func TestPreflightRestartRechecksTheForegroundJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*restartShellState)
	}{
		{"different foreground job", func(s *restartShellState) { s.foregroundPID++ }},
		{"reused foreground PID", func(s *restartShellState) { s.foregroundStarted = "new-start" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orch, _ := newRestartTestOrchestrator(t, config.Default(), "%12", tmux.AgentCodex, "codex")
			state := restartShellState{rootStarted: "shell-start", foregroundPID: 42, foregroundStarted: "old-start"}
			orch.inspectShell = func(context.Context, tmux.Pane) (restartShellState, error) { return state, nil }
			check, err := orch.PreflightRestart(t.Context(), "%12")
			if err != nil {
				t.Fatal(err)
			}
			tc.change(&state)
			if _, err := check(t.Context()); !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("recheck of replacement Codex process = %v, want ErrPaneIdentityChanged", err)
			}
		})
	}
}

// GH#251 phase 2: grok relaunch is first-class — the restart orchestrator now
// admits grok panes through the same terminate/auth/relaunch flow as claude
// instead of refusing before any mutation.
func TestOrchestrator_GrokRestartFlowsLikeClaude(t *testing.T) {
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%9", tmux.AgentGrok, "grok")
	orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		if !strings.Contains(spec.Command, "grok") || strings.Contains(spec.Command, "claude") {
			t.Fatalf("Grok auth restart recorded a different provider command: %q", spec.Command)
		}
		return spec.Validate(tmux.AgentGrok)
	}
	calls := map[string]int{}
	orch.sendKeys = func(string, string, bool) error {
		calls["send_keys"]++
		return nil
	}
	orch.sendInterrupt = func(string) error {
		calls["interrupt"]++
		pane.Command = "bash"
		return nil
	}
	orch.promptBrowserAuth = func(string) error {
		calls["browser_prompt"]++
		return nil
	}
	orch.sanitizePaneCommand = func(command string) (string, error) {
		calls["sanitize"]++
		return command, nil
	}
	orch.buildPaneCommand = func(_, command string) (string, error) {
		calls["build"]++
		return command, nil
	}
	orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
		calls["send_for_agent"]++
		return nil
	}
	orch.sleep = func(time.Duration) {
		calls["sleep"]++
	}
	ctx := RestartContext{
		PaneID:      "%9",
		Provider:    "claude",
		AgentType:   "grok-build",
		TargetEmail: "backup@example.com",
		SessionName: "proj",
		PaneIndex:   9,
		ProjectDir:  t.TempDir(),
	}

	err := orch.ExecuteRestartStrategy(t.Context(), ctx)
	if err != nil {
		t.Fatalf("ExecuteRestartStrategy() error = %v, want grok restart to complete", err)
	}
	if errors.Is(err, agent.ErrAutomatedRelaunchNotImplemented) {
		t.Fatalf("ExecuteRestartStrategy() still returns the relaunch sentinel: %v", err)
	}
	if calls["interrupt"] == 0 {
		t.Fatalf("grok restart never terminated the old session: %v", calls)
	}
	if calls["browser_prompt"] != 1 {
		t.Fatalf("grok restart browser prompts = %d, want 1: %v", calls["browser_prompt"], calls)
	}
	if calls["send_for_agent"] != 1 {
		t.Fatalf("grok restart relaunch sends = %d, want 1: %v", calls["send_for_agent"], calls)
	}

	// The relaunch step alone also admits grok panes.
	calls = map[string]int{}
	err = startPreparedRestartForTest(t, orch, ctx)
	if err != nil {
		t.Fatalf("StartNewAgentSession() error = %v, want grok relaunch to complete", err)
	}
	if calls["send_for_agent"] != 1 {
		t.Fatalf("grok relaunch sends = %d, want 1: %v", calls["send_for_agent"], calls)
	}

	// Provider-only grok identification still passes the capability gate, but
	// an unknown auth provider must be rejected before terminating any agent
	// or asking the user to change credentials.
	calls = map[string]int{}
	ctx.AgentType = ""
	ctx.Provider = "xai-grok-build"
	pane.Command = "grok"
	err = orch.ExecuteRestartStrategy(t.Context(), ctx)
	if errors.Is(err, agent.ErrAutomatedRelaunchNotImplemented) {
		t.Fatalf("ExecuteRestartStrategy(provider-only Grok) still returns the relaunch sentinel: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("ExecuteRestartStrategy(provider-only Grok) error = %v, want unknown-provider refusal", err)
	}
	if len(calls) != 0 {
		t.Fatalf("unknown provider mutated the existing agent or began authentication: %v", calls)
	}
}

func TestOrchestrator_ExecuteRestartStrategyRejectsUnknownProviderBeforeInput(t *testing.T) {
	t.Parallel()
	orch, _ := newRestartTestOrchestrator(t, config.Default(), "%13", tmux.AgentClaude, "claude")
	orch.sendKeys = func(string, string, bool) error {
		t.Fatal("sent exit input for an unknown provider")
		return nil
	}
	orch.sendInterrupt = func(string) error {
		t.Fatal("interrupted an agent for an unknown provider")
		return nil
	}
	orch.promptBrowserAuth = func(string) error {
		t.Fatal("began authentication for an unknown provider")
		return nil
	}
	err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{PaneID: "%13", Provider: "unknown", AgentType: "cc"})
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("explicit supported agent type must not bypass provider validation: %v", err)
	}
}

func TestOrchestrator_ExecuteRestartStrategyPreflightsLaunchBeforeStopping(t *testing.T) {
	t.Setenv(swarm.ClaudeCredentialStoreEnvVar, "file")
	metadataErr := errors.New("launch metadata unavailable")
	for _, tc := range []struct {
		name      string
		configure func(*testing.T, *config.Config, *RestartContext, *Orchestrator)
		wantErr   error
	}{
		{
			name: "invalid command template",
			configure: func(_ *testing.T, cfg *config.Config, _ *RestartContext, _ *Orchestrator) {
				cfg.Agents.Claude = "claude --model {{"
			},
		},
		{
			name: "empty command",
			configure: func(_ *testing.T, cfg *config.Config, _ *RestartContext, _ *Orchestrator) {
				cfg.Agents.Claude = ""
			},
		},
		{
			name: "unsafe command",
			configure: func(_ *testing.T, cfg *config.Config, _ *RestartContext, _ *Orchestrator) {
				cfg.Agents.Claude = "claude\nexit"
			},
		},
		{
			name: "unsafe project directory",
			configure: func(_ *testing.T, _ *config.Config, restart *RestartContext, _ *Orchestrator) {
				restart.ProjectDir += "\nother"
			},
		},
		{
			name: "missing project directory",
			configure: func(_ *testing.T, _ *config.Config, restart *RestartContext, _ *Orchestrator) {
				restart.ProjectDir = filepath.Join(restart.ProjectDir, "missing")
			},
		},
		{
			name: "project path is a regular file",
			configure: func(t *testing.T, _ *config.Config, restart *RestartContext, _ *Orchestrator) {
				restart.ProjectDir = filepath.Join(restart.ProjectDir, "file")
				if err := os.WriteFile(restart.ProjectDir, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing configured token",
			configure: func(_ *testing.T, cfg *config.Config, restart *RestartContext, _ *Orchestrator) {
				cfg.Agents.ClaudeIsolateCredentials = true
				cfg.Agents.ClaudeTokenFile = filepath.Join(restart.ProjectDir, "missing-token")
			},
		},
		{
			name: "unreadable launch metadata",
			configure: func(_ *testing.T, cfg *config.Config, _ *RestartContext, orch *Orchestrator) {
				cfg.Agents.ClaudeIsolateCredentials = true
				orch.readLaunchSpec = func(context.Context, string) (*tmux.AgentLaunchSpec, error) { return nil, metadataErr }
			},
			wantErr: metadataErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			orch, pane := newRestartTestOrchestrator(t, cfg, "%21", tmux.AgentClaude, "claude")
			restart := RestartContext{
				PaneID: pane.ID, Provider: "Claude", AgentType: "cc", SessionName: "proj", ProjectDir: t.TempDir(),
			}
			tc.configure(t, cfg, &restart, orch)
			orch.promptBrowserAuth = func(string) error { return nil }
			exits, interrupts, metadata, launches := 0, 0, 0, 0
			orch.sendKeys = func(string, string, bool) error { exits++; pane.Command = "bash"; return nil }
			orch.sendInterrupt = func(string) error { interrupts++; pane.Command = "bash"; return nil }
			orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
				metadata++
				return spec.Validate(pane.Type)
			}
			orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error { launches++; return nil }
			err := orch.ExecuteRestartStrategy(t.Context(), restart)
			if err == nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("launch preflight error = %v, want failure %v", err, tc.wantErr)
			}
			if pane.Command != "claude" || exits != 0 || interrupts != 0 || metadata != 0 || launches != 0 {
				t.Fatalf("invalid relaunch stranded the original agent: command=%q exits=%d interrupts=%d metadata=%d launches=%d err=%v", pane.Command, exits, interrupts, metadata, launches, err)
			}
			state, ok := orch.lifecycle.Snapshot(pane.ID)
			if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "aborted" || orch.lifecycle.IsActive(pane.ID) {
				t.Fatalf("launch preflight failure did not release an untouched pane: %+v", state)
			}
		})
	}
}

func TestOrchestrator_ExecuteRestartStrategyCompletesStoppedPaneAfterCancellation(t *testing.T) {
	t.Parallel()
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%21", tmux.AgentCodex, "codex")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	orch.promptBrowserAuth = func(string) error { return nil }
	exits, interrupts, launches := 0, 0, 0
	orch.sendKeys = func(string, string, bool) error {
		exits++
		pane.Command = "bash"
		cancel()
		return nil
	}
	orch.sendInterrupt = func(string) error { interrupts++; return nil }
	orch.setLaunchSpec = func(metadataCtx context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		if err := metadataCtx.Err(); err != nil {
			t.Fatalf("stopped pane inherited canceled context during recovery: %v", err)
		}
		return spec.Validate(pane.Type)
	}
	orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
		launches++
		pane.Command = "codex"
		return nil
	}
	err := orch.ExecuteRestartStrategy(ctx, RestartContext{
		PaneID: pane.ID, Provider: "Codex", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
	})
	if !errors.Is(err, context.Canceled) || exits != 1 || interrupts != 0 || launches != 1 || pane.Command != "codex" {
		t.Fatalf("cancellation left stopped pane unrecovered or was swallowed: exits=%d interrupts=%d launches=%d command=%q err=%v", exits, interrupts, launches, pane.Command, err)
	}
	state, ok := orch.lifecycle.Snapshot(pane.ID)
	if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "completed" || orch.lifecycle.IsActive(pane.ID) {
		t.Fatalf("recovered pane did not complete and release its lease: %+v", state)
	}
}

// =============================================================================
// TerminateSession
// =============================================================================

func TestOrchestrator_TerminateSession(t *testing.T) {
	t.Parallel()

	t.Run("uses provider exit command and interrupts twice", func(t *testing.T) {
		t.Parallel()

		orch, _ := newRestartTestOrchestrator(t, config.Default(), "%1", tmux.AgentClaude, "claude")
		orch.sleep = func(time.Duration) {}

		var gotExit []string
		orch.sendKeys = func(paneID, keys string, enter bool) error {
			gotExit = append(gotExit, keys)
			return nil
		}

		interrupts := 0
		orch.sendInterrupt = func(paneID string) error {
			interrupts++
			return nil
		}

		if err := orch.TerminateSession("%1", "claude"); err != nil {
			t.Fatalf("TerminateSession error: %v", err)
		}
		if len(gotExit) != 1 || gotExit[0] != "/exit" {
			t.Errorf("exit commands = %v, want [/exit]", gotExit)
		}
		if interrupts != 2 {
			t.Errorf("interrupts = %d, want 2", interrupts)
		}
	})

	t.Run("unknown provider skips exit command", func(t *testing.T) {
		t.Parallel()

		orch, _ := newRestartTestOrchestrator(t, config.Default(), "%2", tmux.AgentClaude, "claude")
		orch.sleep = func(time.Duration) {}

		calledExit := false
		orch.sendKeys = func(paneID, keys string, enter bool) error {
			calledExit = true
			return nil
		}
		interrupts := 0
		orch.sendInterrupt = func(paneID string) error {
			interrupts++
			return nil
		}

		if err := orch.TerminateSession("%2", "unknown"); err != nil {
			t.Fatalf("TerminateSession error: %v", err)
		}
		if calledExit {
			t.Error("expected no exit command for unknown provider")
		}
		if interrupts != 2 {
			t.Errorf("interrupts = %d, want 2", interrupts)
		}
	})

	t.Run("interrupt error surfaces", func(t *testing.T) {
		t.Parallel()

		orch, _ := newRestartTestOrchestrator(t, config.Default(), "%3", tmux.AgentClaude, "claude")
		orch.sleep = func(time.Duration) {}

		orch.sendKeys = func(string, string, bool) error { return nil }
		want := errors.New("boom")
		orch.sendInterrupt = func(paneID string) error {
			return want
		}

		if err := orch.TerminateSession("%3", "claude"); !errors.Is(err, want) {
			t.Fatalf("interrupt error = %v, want %v", err, want)
		}
	})
}

func TestOrchestrator_TerminateSessionStopsAtForegroundShell(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		initialCommand string
		returnOnExit   bool
		wantExits      int
		wantInterrupts int
	}{
		{name: "already at shell", initialCommand: "bash"},
		{name: "exit command returns shell", initialCommand: "claude", returnOnExit: true, wantExits: 1},
		{name: "first interrupt returns shell", initialCommand: "claude", wantExits: 1, wantInterrupts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%10", tmux.AgentClaude, tc.initialCommand)
			exits, interrupts := 0, 0
			orch.sendKeys = func(string, string, bool) error {
				exits++
				if tc.returnOnExit {
					pane.Command = "bash"
				}
				return nil
			}
			orch.sendInterrupt = func(string) error {
				interrupts++
				pane.Command = "bash"
				return nil
			}
			if err := orch.TerminateSession("%10", "claude"); err != nil {
				t.Fatal(err)
			}
			if exits != tc.wantExits || interrupts != tc.wantInterrupts {
				t.Fatalf("input continued after shell became foreground: exits=%d interrupts=%d, want %d/%d", exits, interrupts, tc.wantExits, tc.wantInterrupts)
			}
		})
	}
}

func TestOrchestrator_TerminateSessionExitErrorStopsFurtherInput(t *testing.T) {
	t.Parallel()
	orch, _ := newRestartTestOrchestrator(t, config.Default(), "%10", tmux.AgentClaude, "claude")
	want := errors.New("exit command delivery refused")
	exits := 0
	orch.sendKeys = func(string, string, bool) error { exits++; return want }
	orch.sendInterrupt = func(string) error {
		t.Fatal("interrupted after exit delivery failed")
		return nil
	}
	err := orch.TerminateSession("%10", "claude")
	if !errors.Is(err, want) || exits != 1 {
		t.Fatalf("exit failure must propagate exactly once: exits=%d err=%v", exits, err)
	}
}

func TestOrchestrator_TerminateSessionRefusesReplacementBeforeInterrupt(t *testing.T) {
	t.Parallel()
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%10", tmux.AgentClaude, "claude")
	exits := 0
	orch.sendKeys = func(string, string, bool) error { exits++; pane.PID++; return nil }
	orch.sendInterrupt = func(string) error {
		t.Fatal("sent interrupt to a replacement shell")
		return nil
	}
	if err := orch.TerminateSession("%10", "claude"); !errors.Is(err, tmux.ErrPaneIdentityChanged) || exits != 1 {
		t.Fatalf("replacement must stop subsequent input: exits=%d err=%v", exits, err)
	}
}

func TestOrchestrator_TerminateSessionKeepsConfirmedForeground(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		replaceAfter   string
		reusePID       bool
		wantExits      int
		wantInterrupts int
	}{
		{name: "replacement before termination", replaceAfter: "confirmation"},
		{name: "replacement after exit", replaceAfter: "exit", wantExits: 1},
		{name: "PID reuse after exit", replaceAfter: "exit", reusePID: true, wantExits: 1},
		{name: "replacement after interrupt", replaceAfter: "interrupt", wantExits: 1, wantInterrupts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%10", tmux.AgentClaude, "claude")
			foregroundPID := pane.PID + 1
			foregroundStarted := "confirmed-agent"
			orch.inspectShell = func(context.Context, tmux.Pane) (restartShellState, error) {
				return restartShellState{rootStarted: "fixture-start", foregroundPID: foregroundPID, foregroundStarted: foregroundStarted}, nil
			}
			orch.snapshotProcess = func(_ context.Context, pid int) (process.SnapshotProcess, bool, error) {
				if pid == pane.PID {
					return process.SnapshotProcess{PID: pid, PGID: pid, TPGID: foregroundPID, State: "Ss", Command: "bash", Started: "fixture-start"}, true, nil
				}
				if pid == foregroundPID {
					return process.SnapshotProcess{PID: pid, PPID: pane.PID, PGID: pid, TPGID: pid, State: "S+", Command: "claude", Started: foregroundStarted}, true, nil
				}
				return process.SnapshotProcess{}, false, nil
			}
			replace := func() {
				if !tc.reusePID {
					foregroundPID++
				}
				foregroundStarted = "replacement-agent"
			}
			check, err := orch.PreflightRestart(t.Context(), pane.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := check(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.replaceAfter == "confirmation" {
				replace()
			}
			exits, interrupts := 0, 0
			orch.sendKeys = func(string, string, bool) error {
				exits++
				if tc.replaceAfter == "exit" {
					replace()
				}
				return nil
			}
			orch.sendInterrupt = func(string) error {
				interrupts++
				if tc.replaceAfter == "interrupt" {
					replace()
				}
				return nil
			}
			err = orch.TerminateSession(pane.ID, "claude")
			if !errors.Is(err, tmux.ErrPaneIdentityChanged) || exits != tc.wantExits || interrupts != tc.wantInterrupts {
				t.Fatalf("replacement received shutdown input: exits=%d interrupts=%d err=%v, want %d/%d and ErrPaneIdentityChanged", exits, interrupts, err, tc.wantExits, tc.wantInterrupts)
			}
		})
	}
}

func TestOrchestrator_ExecuteRestartStrategyRejectsReplacementDuringShutdown(t *testing.T) {
	t.Parallel()
	orch, pane := newRestartTestOrchestrator(t, config.Default(), "%10", tmux.AgentClaude, "claude")
	foregroundStarted := "confirmed-agent"
	snapshot := orch.snapshotProcess
	orch.snapshotProcess = func(ctx context.Context, pid int) (process.SnapshotProcess, bool, error) {
		proc, exists, err := snapshot(ctx, pid)
		if pid != pane.PID {
			proc.Started = foregroundStarted
		}
		return proc, exists, err
	}
	orch.promptBrowserAuth = func(string) error { return nil }
	exits, interrupts, launches := 0, 0, 0
	orch.sendKeys = func(string, string, bool) error {
		exits++
		foregroundStarted = "replacement-agent"
		return nil
	}
	orch.sendInterrupt = func(string) error {
		interrupts++
		pane.Command = "bash"
		return nil
	}
	orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error { return nil }
	orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error { launches++; return nil }
	err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
		PaneID: pane.ID, Provider: "Claude", AgentType: "cc", SessionName: "proj", ProjectDir: t.TempDir(),
	})
	if !errors.Is(err, tmux.ErrPaneIdentityChanged) || exits != 1 || interrupts != 0 || launches != 0 {
		t.Fatalf("shutdown replaced another agent: exits=%d interrupts=%d launches=%d err=%v", exits, interrupts, launches, err)
	}
	state, ok := orch.lifecycle.Snapshot(pane.ID)
	if !ok || state.State != rotation.StateFailedRecoverable || state.LastCheckpoint != "terminate_session" || orch.lifecycle.IsActive(pane.ID) {
		t.Fatalf("interrupted shutdown lost its recovery checkpoint or retained its lease: %+v", state)
	}
}

func TestOrchestrator_RejectsNonPhysicalPaneSelectors(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"pane-1", "1", "proj:0.1", "%1;send-keys", ""} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			orch := NewOrchestrator(config.Default())
			orch.lookupPane = func(context.Context, string) (tmux.Pane, error) {
				t.Fatal("resolved an ambiguous auth restart selector")
				return tmux.Pane{}, nil
			}
			if err := orch.TerminateSession(target, "claude"); err == nil {
				t.Fatal("ambiguous selector was accepted")
			}
		})
	}
}

// =============================================================================
// StartNewAgentSession
// =============================================================================

func TestOrchestrator_StartNewAgentSession(t *testing.T) {
	t.Parallel()

	t.Run("unknown provider", func(t *testing.T) {
		t.Parallel()

		orch := NewOrchestrator(config.Default())
		if err := startPreparedRestartForTest(t, orch, RestartContext{Provider: "unknown"}); err == nil {
			t.Fatal("expected error for unknown provider")
		}
	})

	t.Run("build and send command", func(t *testing.T) {
		t.Parallel()

		cfg := config.Default()
		cfg.Agents.Claude = "claude --model {{.Model}} --session {{.SessionName}} --pane {{.PaneIndex}}"

		orch, _ := newRestartTestOrchestrator(t, cfg, "%1", tmux.AgentClaude, "bash")
		orch.sleep = func(time.Duration) {}
		orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
			return spec.Validate(tmux.AgentClaude)
		}

		var sanitizeInput string
		orch.sanitizePaneCommand = func(cmd string) (string, error) {
			sanitizeInput = cmd
			return "sanitized-cmd", nil
		}
		var buildDir string
		var buildCmd string
		orch.buildPaneCommand = func(dir, cmd string) (string, error) {
			buildDir = dir
			buildCmd = cmd
			return "built-cmd", nil
		}
		var sent string
		var sentPane string
		var sentEnter bool
		var sentAgentType tmux.AgentType
		orch.sendKeysForAgent = func(paneID, keys string, enter bool, agentType tmux.AgentType) error {
			sentPane = paneID
			sent = keys
			sentEnter = enter
			sentAgentType = agentType
			return nil
		}

		ctx := RestartContext{
			PaneID:      "%1",
			Provider:    "claude",
			ModelAlias:  "",
			SessionName: "proj",
			PaneIndex:   2,
			ProjectDir:  t.TempDir(),
		}

		if err := startPreparedRestartForTest(t, orch, ctx); err != nil {
			t.Fatalf("StartNewAgentSession error: %v", err)
		}
		if sanitizeInput == "" {
			t.Fatal("expected sanitize to receive a command")
		}
		if !strings.Contains(sanitizeInput, "claude --model") || !strings.Contains(sanitizeInput, "proj") {
			t.Errorf("sanitize input = %q, want template fields expanded", sanitizeInput)
		}
		if buildDir != ctx.ProjectDir {
			t.Errorf("build dir = %q, want %q", buildDir, ctx.ProjectDir)
		}
		if buildCmd != "sanitized-cmd" {
			t.Errorf("build cmd = %q, want %q", buildCmd, "sanitized-cmd")
		}
		if sentPane != ctx.PaneID {
			t.Errorf("sent pane = %q, want %q", sentPane, ctx.PaneID)
		}
		if sent != "built-cmd" {
			t.Errorf("sent keys = %q, want %q", sent, "built-cmd")
		}
		if !sentEnter {
			t.Error("expected sendKeysForAgent enter=true")
		}
		if sentAgentType != tmux.AgentClaude {
			t.Errorf("sent agent type = %q, want %q", sentAgentType, tmux.AgentClaude)
		}
	})

	t.Run("sanitize error surfaces", func(t *testing.T) {
		t.Parallel()

		cfg := config.Default()
		orch, _ := newRestartTestOrchestrator(t, cfg, "%2", tmux.AgentClaude, "bash")
		want := errors.New("bad cmd")
		orch.sanitizePaneCommand = func(cmd string) (string, error) {
			return "", want
		}

		ctx := RestartContext{
			PaneID:      "%2",
			Provider:    "claude",
			SessionName: "proj",
			PaneIndex:   1,
			ProjectDir:  t.TempDir(),
		}
		if err := startPreparedRestartForTest(t, orch, ctx); !errors.Is(err, want) {
			t.Fatalf("sanitize error = %v, want %v", err, want)
		}
	})

	t.Run("build error surfaces", func(t *testing.T) {
		t.Parallel()

		cfg := config.Default()
		orch, _ := newRestartTestOrchestrator(t, cfg, "%3", tmux.AgentClaude, "bash")
		want := errors.New("build fail")
		orch.sanitizePaneCommand = func(cmd string) (string, error) {
			return "ok", nil
		}
		orch.buildPaneCommand = func(dir, cmd string) (string, error) {
			return "", want
		}

		ctx := RestartContext{
			PaneID:      "%3",
			Provider:    "claude",
			SessionName: "proj",
			PaneIndex:   1,
			ProjectDir:  t.TempDir(),
		}
		if err := startPreparedRestartForTest(t, orch, ctx); !errors.Is(err, want) {
			t.Fatalf("build error = %v, want %v", err, want)
		}
	})
}

// GH#237 / bd-uljcm: the auth restarter fires exactly when a pane has hit an
// auth or limit error — the symptom of the shared-credential cascade. If it
// relaunches without the isolated CLAUDE_CONFIG_DIR, the pane rejoins the
// rotating credential and its next refresh invalidates every other pane's
// token, so isolation would evaporate at the precise moment it was working.
func TestStartNewAgentSession_ReappliesClaudeCredentialIsolation(t *testing.T) {
	projectDir := t.TempDir()

	// Declare the file-based credential store so this exercises the isolation
	// path on every platform, including macOS where the real machine's
	// Keychain would otherwise make it fail closed and skip.
	t.Setenv(swarm.ClaudeCredentialStoreEnvVar, "file")

	cfg := config.Default()
	cfg.Agents.ClaudeIsolateCredentials = true
	cfg.Agents.ClaudeTokenFile = ""

	orch, _ := newRestartTestOrchestrator(t, cfg, "%3", tmux.AgentClaude, "bash")
	var saved tmux.AgentLaunchSpec
	orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		saved = spec
		return spec.Validate(tmux.AgentClaude)
	}
	var sent string
	orch.sanitizePaneCommand = func(cmd string) (string, error) { return cmd, nil }
	orch.buildPaneCommand = func(dir, cmd string) (string, error) { return cmd, nil }
	orch.sendKeysForAgent = func(_, cmd string, _ bool, _ tmux.AgentType) error {
		sent = cmd
		return nil
	}

	ctx := RestartContext{
		PaneID:      "%3",
		Provider:    "Claude",
		AgentType:   "cc",
		SessionName: "proj",
		PaneIndex:   2,
		ProjectDir:  projectDir,
	}
	err := startPreparedRestartForTest(t, orch, ctx)
	if err != nil {
		// On a platform where the credential is not in the config dir (macOS
		// Keychain), isolation cannot be enforced and the restart must fail
		// closed rather than silently relaunch unisolated.
		if strings.Contains(err.Error(), "per-pane isolation cannot be enforced") {
			t.Skipf("credential store is not isolable on this platform: %v", err)
		}
		t.Fatalf("StartNewAgentSession: %v", err)
	}

	if !strings.Contains(sent, "CLAUDE_CONFIG_DIR=") {
		t.Fatalf("relaunch command has no isolated config dir: %q", sent)
	}
	if !strings.Contains(sent, "claude-homes") {
		t.Fatalf("relaunch command does not point at the pane-private config dir: %q", sent)
	}
	if !saved.ClaudeIsolateCredentials || strings.Contains(saved.Command, "CLAUDE_CONFIG_DIR") {
		t.Fatalf("saved launch must reprovision isolation rather than replay its directory: %+v", saved)
	}
}

// A non-Claude relaunch must be untouched by the isolation logic.
func TestStartNewAgentSession_LeavesNonClaudeRelaunchAlone(t *testing.T) {
	cfg := config.Default()
	cfg.Agents.ClaudeIsolateCredentials = true

	orch, _ := newRestartTestOrchestrator(t, cfg, "%4", tmux.AgentCodex, "bash")
	orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
		return spec.Validate(tmux.AgentCodex)
	}
	var sent string
	orch.sanitizePaneCommand = func(cmd string) (string, error) { return cmd, nil }
	orch.buildPaneCommand = func(dir, cmd string) (string, error) { return cmd, nil }
	orch.sendKeysForAgent = func(_, cmd string, _ bool, _ tmux.AgentType) error {
		sent = cmd
		return nil
	}

	ctx := RestartContext{
		PaneID:      "%4",
		Provider:    "Codex",
		AgentType:   "cod",
		SessionName: "proj",
		PaneIndex:   1,
		ProjectDir:  t.TempDir(),
	}
	if err := startPreparedRestartForTest(t, orch, ctx); err != nil {
		t.Fatalf("StartNewAgentSession: %v", err)
	}
	if strings.Contains(sent, "CLAUDE_CONFIG_DIR") {
		t.Fatalf("codex relaunch picked up claude isolation env: %q", sent)
	}
}

func TestAuthRestartReplacesLaunchMetadataBeforeDelivery(t *testing.T) {
	t.Setenv("SHALLOW_PROFILE", "previous-account")
	for _, persistFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("persist_failure_%t", persistFails), func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.Codex = "codex --model {{.Model}}"
			orch, _ := newRestartTestOrchestrator(t, cfg, "%41", tmux.AgentCodex, "bash")
			var saved tmux.AgentLaunchSpec
			orch.setLaunchSpec = func(_ context.Context, paneID string, spec tmux.AgentLaunchSpec) error {
				if paneID != "%41" {
					t.Fatalf("recorded wrong pane %q", paneID)
				}
				saved = spec
				if persistFails {
					return errors.New("metadata unavailable")
				}
				return spec.Validate(tmux.AgentCodex)
			}
			var sent string
			orch.sendKeysForAgent = func(_ string, command string, _ bool, typ tmux.AgentType) error {
				if saved.Command == "" || typ != tmux.AgentCodex {
					t.Fatal("launched before metadata was recorded")
				}
				sent = command
				return nil
			}
			err := startPreparedRestartForTest(t, orch, RestartContext{
				PaneID: "%41", Provider: "Codex", AgentType: "cod", ModelAlias: "new-model",
				SessionName: "reauthed", PaneIndex: 1, ProjectDir: t.TempDir(),
			})
			if persistFails {
				if err == nil || !strings.Contains(err.Error(), "metadata unavailable") || sent != "" {
					t.Fatalf("persistence failure must prevent launch: sent=%q err=%v", sent, err)
				}
				return
			}
			if err != nil || sent == "" {
				t.Fatalf("auth relaunch failed: %v", err)
			}
			if saved.CAAMProfile != "" || saved.ModelAlias != "new-model" || !strings.Contains(saved.Command, "new-model") {
				t.Fatalf("saved stale account or model: %+v", saved)
			}
			if !strings.Contains(sent, saved.Command) {
				t.Fatalf("metadata differs from command sent: saved=%q sent=%q", saved.Command, sent)
			}
		})
	}
}

func TestStartNewAgentSession_PreservesClaudeIsolationKeyAndSeparatesMultiWindowPanes(t *testing.T) {
	projectDir := t.TempDir()
	t.Setenv(swarm.ClaudeCredentialStoreEnvVar, "file")

	cfg := config.Default()
	cfg.Agents.ClaudeIsolateCredentials = true
	cfg.Agents.ClaudeTokenFile = ""

	run := func(paneID string, existingKey string) (string, tmux.AgentLaunchSpec) {
		orch, _ := newRestartTestOrchestrator(t, cfg, paneID, tmux.AgentClaude, "bash")
		orch.readLaunchSpec = func(_ context.Context, gotPaneID string) (*tmux.AgentLaunchSpec, error) {
			if gotPaneID != paneID || existingKey == "" {
				return nil, nil
			}
			return &tmux.AgentLaunchSpec{
				Version:                  tmux.AgentLaunchSpecVersion,
				AgentType:                tmux.AgentClaude,
				Command:                  "claude",
				ClaudeIsolateCredentials: true,
				ClaudeIsolationKey:       existingKey,
			}, nil
		}
		var saved tmux.AgentLaunchSpec
		orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
			saved = spec
			return spec.Validate(tmux.AgentClaude)
		}
		var sent string
		orch.sanitizePaneCommand = func(cmd string) (string, error) { return cmd, nil }
		orch.buildPaneCommand = func(_, cmd string) (string, error) { return cmd, nil }
		orch.sendKeysForAgent = func(_, cmd string, _ bool, _ tmux.AgentType) error {
			sent = cmd
			return nil
		}
		err := startPreparedRestartForTest(t, orch, RestartContext{
			PaneID:      paneID,
			Provider:    "Claude",
			AgentType:   "cc",
			SessionName: "proj",
			PaneIndex:   1, // Same window-local index across windows
			ProjectDir:  projectDir,
		})
		if err != nil {
			if strings.Contains(err.Error(), "per-pane isolation cannot be enforced") {
				t.Skipf("credential store is not isolable on this platform: %v", err)
			}
			t.Fatalf("StartNewAgentSession(%s): %v", paneID, err)
		}
		return sent, saved
	}

	sentController, savedController := run("%11", "controller")
	if savedController.ClaudeIsolationKey != "controller" {
		t.Fatalf("saved ClaudeIsolationKey=%q, want %q", savedController.ClaudeIsolationKey, "controller")
	}
	if !strings.Contains(sentController, filepath.Join("claude-homes", "proj", "controller")) {
		t.Fatalf("controller relaunch did not reuse controller isolation dir: %q", sentController)
	}

	sentWin0, savedWin0 := run("%21", "")
	sentWin1, savedWin1 := run("%22", "")
	if savedWin0.ClaudeIsolationKey == savedWin1.ClaudeIsolationKey {
		t.Fatalf("multi-window panes sharing PaneIndex=1 collided on ClaudeIsolationKey %q", savedWin0.ClaudeIsolationKey)
	}
	if sentWin0 == sentWin1 {
		t.Fatalf("multi-window panes sharing PaneIndex=1 received identical CLAUDE_CONFIG_DIR: %q", sentWin0)
	}
}

// newRestartQueueClient observes the real tmux Client protocol without a tmux
// server. It rejects direct mutations and can refuse a queued mutation after
// all caller-side observations succeeded, as a concurrent pane replacement or
// ownership change would. It deliberately does not emulate tmux predicates;
// their native semantics are covered by the tmux package's integration tests.
func newRestartQueueClient(t *testing.T, reject string) (*tmux.Client, string) {
	return newRestartQueueClientForType(t, reject, "cod")
}

func newRestartQueueClientForType(t *testing.T, reject, agentType string) (*tmux.Client, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux fixture requires a POSIX shell")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	binary := filepath.Join(dir, "tmux")
	script := "#!/bin/sh\nlog=" + tmux.ShellQuote(logPath) + "\nreject=" + tmux.ShellQuote(reject) + "\nagent_type=" + tmux.ShellQuote(agentType) + `
printf '%s\n' "$*" >> "$log"
case "$1" in
  display-message)
    printf '[%s]\n' "$agent_type"
    ;;
  if-shell)
    case "$6" in
      *set-option*) kind=metadata ;;
      *send-keys*)
        case "$6" in
          *"'-l'"*) kind=input ;;
          *Enter*) kind=enter ;;
          *) kind=input ;;
        esac
        ;;
      *) exit 98 ;;
    esac
    printf 'MUTATION %s\n' "$kind" >> "$log"
    if [ "$reject" = "$kind" ]; then
      printf 'ntm_pane_identity_changed\n'
    fi
    ;;
  *)
    printf 'UNGUARDED\n' >> "$log"
    exit 97
    ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := tmux.NewClient("")
	client.Binary = binary
	client.MaxSendDelay = time.Millisecond
	return client, logPath
}

func TestAuthRestartDefaultClientGuardsQueuedLaunch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		reject      string
		wantActions []string
	}{
		{"metadata rejected", "metadata", []string{"metadata"}},
		{"launch text rejected", "input", []string{"metadata", "input"}},
		{"Enter rejected", "enter", []string{"metadata", "input", "enter"}},
		{"unchanged shell launches", "", []string{"metadata", "input", "enter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, logPath := newRestartQueueClient(t, tc.reject)
			cfg := config.Default()
			cfg.Agents.Codex = "codex"
			fixture, pane := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentCodex, "bash")
			orch := newOrchestratorWithClient(cfg, client)
			orch.lookupPane = fixture.lookupPane
			orch.verifyShell = fixture.verifyShell
			orch.inspectShell = fixture.inspectShell
			err := startPreparedRestartForTest(t, orch, RestartContext{
				PaneID: "%42", Provider: "Codex", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
			})
			if tc.reject != "" {
				if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
					t.Fatalf("queued refusal was not propagated: %v", err)
				}
			} else if err != nil {
				t.Fatalf("unchanged foreground shell failed to launch: %v", err)
			}
			data, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			var actions []string
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "MUTATION ") {
					actions = append(actions, strings.TrimPrefix(line, "MUTATION "))
				}
				if !strings.HasPrefix(line, "if-shell ") {
					continue
				}
				for _, guard := range []string{
					fmt.Sprintf("#{pane_pid},%d", pane.PID), "#{@ntm_agent_type},cod",
					"#{@ntm_rotation_token},", "#{pane_dead},0", "#{pane_current_command},bash",
				} {
					if !strings.Contains(line, guard) {
						t.Fatalf("queued launch mutation omitted %q: %s", guard, line)
					}
				}
				if strings.Contains(line, "#{!=:#{pane_current_command},}") {
					t.Fatalf("launch used an agent-input guard instead of a shell guard: %s", line)
				}
			}
			if strings.Contains(string(data), "UNGUARDED") || strings.Join(actions, ",") != strings.Join(tc.wantActions, ",") {
				t.Fatalf("mutation order = %v, want %v; calls:\n%s", actions, tc.wantActions, data)
			}
		})
	}
}

func TestAuthRestartDefaultClientGuardsExitAndInterrupt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		send func(*Orchestrator) error
	}{
		{"exit", func(o *Orchestrator) error { return o.sendKeys("%42", "/exit", true) }},
		{"interrupt", func(o *Orchestrator) error { return o.sendInterrupt("%42") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, logPath := newRestartQueueClient(t, "input")
			fixture, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentCodex, "codex")
			orch := newOrchestratorWithClient(config.Default(), client)
			orch.lookupPane = fixture.lookupPane
			orch.verifyShell = fixture.verifyShell
			orch.inspectShell = fixture.inspectShell
			orch.snapshotProcess = fixture.snapshotProcess
			if err := tc.send(orch); !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("queued %s refusal was not propagated: %v", tc.name, err)
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			calls := string(data)
			if strings.Count(calls, "MUTATION input") != 1 || strings.Contains(calls, "MUTATION enter") || strings.Contains(calls, "UNGUARDED") {
				t.Fatalf("%s continued or bypassed its queued guard:\n%s", tc.name, calls)
			}
			for _, guard := range []string{
				fmt.Sprintf("#{pane_pid},%d", pane.PID), "#{@ntm_agent_type},cod",
				"#{@ntm_rotation_token},", "#{pane_dead},0", "#{!=:#{pane_current_command},}",
			} {
				if !strings.Contains(calls, guard) {
					t.Fatalf("%s omitted queued live-agent guard %q:\n%s", tc.name, guard, calls)
				}
			}
		})
	}
}

func TestAuthRestartDefaultClientRejectsReplacementBeforeQueuedInput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		replaceAt  string
		interrupt  bool
		wantInputs int
	}{
		{name: "before exit text", replaceAt: "display-message"},
		{name: "between exit text and Enter", replaceAt: "MUTATION input", wantInputs: 1},
		{name: "before interrupt", replaceAt: "display-message", interrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, logPath := newRestartQueueClient(t, "")
			fixture, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentCodex, "codex")
			orch := newOrchestratorWithClient(config.Default(), client)
			orch.lookupPane = fixture.lookupPane
			orch.verifyShell = fixture.verifyShell
			orch.inspectShell = fixture.inspectShell
			orch.snapshotProcess = func(ctx context.Context, pid int) (process.SnapshotProcess, bool, error) {
				proc, exists, err := fixture.snapshotProcess(ctx, pid)
				if pid != pane.PID {
					data, readErr := os.ReadFile(logPath)
					if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
						return process.SnapshotProcess{}, false, readErr
					}
					if strings.Contains(string(data), tc.replaceAt) {
						proc.Started = "replacement-agent"
					}
				}
				return proc, exists, err
			}
			if _, err := orch.PreflightRestart(t.Context(), pane.ID); err != nil {
				t.Fatal(err)
			}
			var err error
			if tc.interrupt {
				err = orch.sendInterrupt(pane.ID)
			} else {
				err = orch.sendKeys(pane.ID, "/exit", true)
			}
			if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
				t.Fatalf("queued input adopted a replacement foreground process: %v", err)
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			calls := string(data)
			if strings.Count(calls, "MUTATION input") != tc.wantInputs || strings.Contains(calls, "MUTATION enter") || strings.Contains(calls, "UNGUARDED") {
				t.Fatalf("queued input continued after replacement:\n%s", calls)
			}
		})
	}
}

func TestPreflightRestartRetiresForegroundProofOnlyAfterSuccessfulLaunch(t *testing.T) {
	t.Parallel()
	for _, failDelivery := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivery_failure=%t", failDelivery), func(t *testing.T) {
			t.Parallel()
			orch, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentCodex, "codex")
			foregroundStarted := "original-agent"
			snapshot := orch.snapshotProcess
			orch.snapshotProcess = func(ctx context.Context, pid int) (process.SnapshotProcess, bool, error) {
				proc, exists, err := snapshot(ctx, pid)
				if pid != pane.PID {
					proc.Started = foregroundStarted
				}
				return proc, exists, err
			}
			if _, err := orch.PreflightRestart(t.Context(), pane.ID); err != nil {
				t.Fatal(err)
			}
			pane.Command = "bash"
			orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error { return nil }
			launchErr := errors.New("launch submission interrupted")
			orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
				pane.Command = "codex"
				foregroundStarted = "new-agent"
				if failDelivery {
					return launchErr
				}
				return nil
			}
			err := startPreparedRestartForTest(t, orch, RestartContext{
				PaneID: pane.ID, Provider: "Codex", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
			})
			if failDelivery && !errors.Is(err, launchErr) || !failDelivery && err != nil {
				t.Fatalf("launch error = %v, want delivery_failure=%t", err, failDelivery)
			}
			_, err = orch.PreflightRestart(t.Context(), pane.ID)
			if failDelivery {
				if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
					t.Fatalf("failed launch discarded its original process binding: %v", err)
				}
			} else if err != nil {
				t.Fatalf("successful launch retained an obsolete foreground binding: %v", err)
			}
		})
	}
}

func TestPrepareNewAgentSessionDefersProvisioningAndKeepsValidatedInputs(t *testing.T) {
	t.Setenv(swarm.ClaudeCredentialStoreEnvVar, "file")
	for _, cancelLaunch := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_launch=%t", cancelLaunch), func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.Claude = "claude --approved-flag"
			cfg.Agents.ClaudeIsolateCredentials = true
			cfg.Agents.ClaudeTokenFile = ""
			orch, pane := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentClaude, "claude")
			projectDir := t.TempDir()
			isolationDir := filepath.Join(projectDir, ".ntm", "claude-homes", "proj", "controller")
			orch.readLaunchSpec = func(context.Context, string) (*tmux.AgentLaunchSpec, error) {
				return &tmux.AgentLaunchSpec{
					Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude",
					ClaudeIsolateCredentials: true, ClaudeIsolationKey: "controller",
				}, nil
			}
			var saved tmux.AgentLaunchSpec
			metadata, sends := 0, 0
			orch.setLaunchSpec = func(_ context.Context, _ string, spec tmux.AgentLaunchSpec) error {
				metadata++
				saved = spec
				return spec.Validate(pane.Type)
			}
			sent := ""
			orch.sendKeysForAgent = func(_ string, command string, _ bool, _ tmux.AgentType) error {
				sends++
				sent = command
				return nil
			}
			launch, err := orch.PrepareNewAgentSession(t.Context(), RestartContext{
				PaneID: pane.ID, Provider: "Claude", AgentType: "cc", SessionName: "proj", ProjectDir: projectDir,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(isolationDir); !errors.Is(err, os.ErrNotExist) || metadata != 0 || sends != 0 || pane.Command != "claude" {
				t.Fatalf("launch preparation changed the live pane or provisioned credentials: stat=%v metadata=%d sends=%d command=%q", err, metadata, sends, pane.Command)
			}
			cfg.Agents.Claude = "claude --unapproved-flag"
			cfg.Agents.ClaudeIsolateCredentials = false
			cfg.Agents.ClaudeTokenFile = filepath.Join(projectDir, "new-missing-token")
			pane.Command = "bash"
			launchCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelLaunch {
				cancel()
			}
			err = launch(launchCtx)
			if cancelLaunch {
				if !errors.Is(err, context.Canceled) || metadata != 0 || sends != 0 {
					t.Fatalf("canceled launch reached pane mutation: metadata=%d sends=%d err=%v", metadata, sends, err)
				}
				if _, err := os.Stat(isolationDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("canceled launch provisioned credentials: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if metadata != 1 || sends != 1 || !saved.ClaudeIsolateCredentials || saved.ClaudeIsolationKey != "controller" || !strings.Contains(saved.Command, "--approved-flag") || strings.Contains(saved.Command, "--unapproved-flag") {
				t.Fatalf("prepared launch adopted changed configuration: metadata=%d sends=%d saved=%+v", metadata, sends, saved)
			}
			if !strings.Contains(sent, isolationDir) || !strings.Contains(sent, "--approved-flag") || strings.Contains(sent, "--unapproved-flag") {
				t.Fatalf("prepared delivery did not preserve validated command and isolation: %q", sent)
			}
			if info, err := os.Stat(isolationDir); err != nil || !info.IsDir() {
				t.Fatalf("successful launch did not provision its isolated directory: %v", err)
			}
		})
	}
}

func TestPrepareNewAgentSessionRejectsMismatchedAndRemoteInputs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"relative project directory", "mismatched agent type", "remote Claude isolation", "remote oversized command"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			orch, pane := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentCodex, "codex")
			restart := RestartContext{
				PaneID: pane.ID, Provider: "Codex", AgentType: "cod", SessionName: "proj", ProjectDir: t.TempDir(),
			}
			wantMessage := ""
			switch name {
			case "relative project directory":
				restart.ProjectDir = "."
				wantMessage = "must be absolute"
			case "mismatched agent type":
				restart.Provider, restart.AgentType = "Claude", "cc"
				wantMessage = "does not match"
			case "remote Claude isolation":
				pane.Type, pane.RecordedType, pane.Command = tmux.AgentClaude, tmux.AgentClaude, "claude"
				restart.Provider, restart.AgentType = "Claude", "cc"
				restart.ProjectDir = filepath.Join(restart.ProjectDir, "remote-only-project")
				cfg.Agents.ClaudeIsolateCredentials = true
				orch.client = tmux.NewClient("auth-test-host")
				wantMessage = "remote host"
			case "remote oversized command":
				restart.ProjectDir = filepath.Join(restart.ProjectDir, "remote-only-project")
				cfg.Agents.Codex = "codex --argument " + strings.Repeat("x", tmux.MaxTypedLaunchCommandBytes)
				orch.client = tmux.NewClient("auth-test-host")
				wantMessage = "requires local tmux"
			}
			orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error {
				t.Fatal("invalid launch preparation mutated pane metadata")
				return nil
			}
			launch, err := orch.PrepareNewAgentSession(t.Context(), restart)
			if err == nil || launch != nil || !strings.Contains(err.Error(), wantMessage) {
				t.Fatalf("unsupported launch preparation = %v, want %q", err, wantMessage)
			}
		})
	}
}

// newReauthTestOrchestrator keeps the production capture and queued input paths
// while supplying stable, isolated pane and foreground-process observations.
func newReauthTestOrchestrator(t *testing.T, mode string, outputs ...string) (*Orchestrator, *tmux.Pane, map[int]process.SnapshotProcess, *ClaudeAuthFlow, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux fixture requires a POSIX shell")
	}
	if len(outputs) == 0 {
		outputs = []string{""}
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for i, output := range outputs {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("output-%d", i+1)), []byte(output), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\nset -eu\nroot=" + tmux.ShellQuote(dir) + "\nmode=" + tmux.ShellQuote(mode) + fmt.Sprintf("\nlast=%d\n", len(outputs)) + `
printf '%s\n' "$*" >> "$root/calls.log"
case "$1" in
  capture-pane)
    [ "$*" = 'capture-pane -t %42 -p -S -30' ] || exit 98
    count=0
    if [ -f "$root/count" ]; then read -r count < "$root/count"; fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$root/count"
    if [ "$mode" = baseline-error ] && [ "$count" -eq 1 ]; then
      printf 'cannot capture pane\n' >&2
      exit 1
    fi
    if [ "$mode" = block ]; then exec sleep 5; fi
    if [ "$count" -gt "$last" ]; then count=$last; fi
    cat "$root/output-$count"
    ;;
  display-message)
    [ "$*" = 'display-message -p -t %42 [#{@ntm_agent_type}]' ] || exit 98
    printf '[cc]\n'
    ;;
  if-shell)
    [ "$2" = -F ] && [ "$3" = -t ] && [ "$4" = %42 ] || exit 98
    for guard in '#{pane_pid},1073741824' '#{@ntm_agent_type},cc' '#{@ntm_rotation_token},' '#{pane_dead},0' '#{!=:#{pane_current_command},}'; do
      case "$5" in *"$guard"*) ;; *) exit 98 ;; esac
    done
    case "$6" in
      *"'send-keys' '-t' '%42' '-l' '--' '/login'"*) kind=login ;;
      *"'send-keys' '-t' '%42' '-l' '--' "*) kind=continuation ;;
      "'send-keys' '-t' '%42' 'Enter'") kind=enter ;;
      *) printf 'UNGUARDED\n' >> "$root/calls.log"; exit 97 ;;
    esac
    if { [ "$mode" = text ] && [ "$kind" != enter ]; } || { [ "$mode" = enter ] && [ "$kind" = enter ]; }; then
      printf 'ntm_pane_identity_changed\n'
    else
      printf 'INPUT %s\n' "$kind" >> "$root/calls.log"
    fi
    ;;
  *)
    printf 'UNGUARDED\n' >> "$root/calls.log"
    exit 97
    ;;
esac
`
	binary := filepath.Join(dir, "tmux")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	client := tmux.NewClient("")
	client.Binary = binary
	client.MaxSendDelay = time.Millisecond
	cfg := config.Default()
	fixture, pane := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentClaude, "claude")
	orch := newOrchestratorWithClient(cfg, client)
	orch.lookupPane = fixture.lookupPane
	orch.verifyShell = fixture.verifyShell
	orch.lifecycle = fixture.lifecycle
	processes := map[int]process.SnapshotProcess{
		pane.PID:     {PID: pane.PID, PGID: pane.PID, TPGID: pane.PID + 1, Started: "root1", Command: "bash", State: "Ss"},
		pane.PID + 1: {PID: pane.PID + 1, PGID: pane.PID + 1, TPGID: pane.PID + 1, Started: "agent1", Command: "claude", State: "S+"},
	}
	orch.snapshotProcess = func(ctx context.Context, pid int) (process.SnapshotProcess, bool, error) {
		if err := ctx.Err(); err != nil {
			return process.SnapshotProcess{}, false, err
		}
		p, ok := processes[pid]
		return p, ok, nil
	}
	flow := NewClaudeAuthFlow(false)
	flow.pollInterval = time.Millisecond
	flow.wait = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	orch.newClaudeAuthFlow = func(bool) *ClaudeAuthFlow { return flow }
	return orch, pane, processes, flow, logPath
}

func TestOrchestratorExecuteReauthCompletesWithGuardedContinuation(t *testing.T) {
	o, _, _, _, path := newReauthTestOrchestrator(t, "", "Login successful\nold conversation", "Visit https://claude.ai/login?attempt=current", "Login successful")
	var progress []AuthResult
	err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", func(result AuthResult) {
		progress = append(progress, result)
		if !o.lifecycle.IsActive("%42") {
			t.Error("browser authentication lost its lifecycle lease")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(progress) != 1 || progress[0].State != AuthNeedsBrowser || progress[0].URL != "https://claude.ai/login?attempt=current" {
		t.Fatalf("browser progress = %+v", progress)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	if strings.Contains(calls, "UNGUARDED") || strings.Count(calls, "INPUT login\n") != 1 || strings.Count(calls, "INPUT continuation\n") != 1 || strings.Count(calls, "INPUT enter\n") != 2 {
		t.Fatalf("unexpected guarded auth input:\n%s", calls)
	}
	if strings.Count(calls, "capture-pane -t %42 -p -S -30\n") != 5 {
		t.Fatalf("auth did not check baseline, browser, success, and both continuation inputs:\n%s", calls)
	}
	state, ok := o.lifecycle.Snapshot("%42")
	if !ok || state.State != rotation.StateIdle || o.lifecycle.IsActive("%42") {
		t.Fatalf("successful auth retained its lease: %+v", state)
	}
}

func TestOrchestratorExecuteReauthCancellationStopsContinuation(t *testing.T) {
	for _, stage := range []string{"browser", "continuation delay"} {
		t.Run(stage, func(t *testing.T) {
			o, _, _, flow, path := newReauthTestOrchestrator(t, "", "old output", "Visit https://claude.ai/login?attempt=current", "Login successful")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			progress := func(AuthResult) {
				if stage == "browser" {
					cancel()
				}
			}
			if stage == "continuation delay" {
				flow.wait = func(context.Context, time.Duration) error {
					cancel()
					return nil // The flow must recheck even when the wait returns nil.
				}
			}
			err := o.ExecuteReauthStrategy(ctx, "%42", time.Second, "continue-task", progress)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation = %v, want context.Canceled", err)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			calls := string(data)
			if strings.Contains(calls, "continue-task") || strings.Contains(calls, "UNGUARDED") || strings.Count(calls, "INPUT login\n") != 1 || strings.Count(calls, "INPUT enter\n") != 1 {
				t.Fatalf("canceled auth sent unexpected input:\n%s", calls)
			}
			checkpoint := "browser_auth"
			if stage == "continuation delay" {
				checkpoint = "continuation"
			}
			state, ok := o.lifecycle.Snapshot("%42")
			if !ok || state.State != rotation.StateFailedRecoverable || state.LastCheckpoint != checkpoint || o.lifecycle.IsActive("%42") {
				t.Fatalf("canceled auth did not release a recoverable %s checkpoint: %+v", checkpoint, state)
			}
		})
	}
}

func TestOrchestratorExecuteReauthTimeoutCancelsBaselineCapture(t *testing.T) {
	o, _, _, _, path := newReauthTestOrchestrator(t, "block")
	started := time.Now()
	err := o.ExecuteReauthStrategy(t.Context(), "%42", time.Second, "continue-task", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked capture = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Fatalf("blocked capture ignored the auth deadline: %s", elapsed)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != "capture-pane -t %42 -p -S -30\n" {
		t.Fatalf("timed-out preflight mutated pane:\n%s", data)
	}
	state, ok := o.lifecycle.Snapshot("%42")
	if !ok || state.State != rotation.StateIdle || o.lifecycle.IsActive("%42") {
		t.Fatalf("timed-out preflight retained its lease: %+v", state)
	}
}

func TestAuthRestartShellLaunchUsesUserModeAndOversizedHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux fixture requires a POSIX shell")
	}
	t.Parallel()

	// 1. Claude and OpenCode commands containing '/' must NOT trigger
	// paste-buffer -p (bracketed paste) when delivered to a bare shell.
	for _, tc := range []struct {
		name      string
		provider  string
		agentType tmux.AgentType
	}{
		{"claude", "Claude", tmux.AgentClaude},
		{"opencode", "Claude", tmux.AgentOpencode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, logPath := newRestartQueueClientForType(t, "", string(tc.agentType))
			cfg := config.Default()
			cfg.Agents.Claude = "/usr/local/bin/claude --model {{.Model}}"
			cfg.Agents.Opencode = "/usr/local/bin/opencode --model {{.Model}}"
			fixture, _ := newRestartTestOrchestrator(t, cfg, "%42", tc.agentType, "bash")
			orch := newOrchestratorWithClient(cfg, client)
			orch.lookupPane = fixture.lookupPane
			orch.verifyShell = fixture.verifyShell
			orch.inspectShell = fixture.inspectShell

			if err := startPreparedRestartForTest(t, orch, RestartContext{
				PaneID: "%42", Provider: tc.provider, AgentType: string(tc.agentType),
				SessionName: "proj", ProjectDir: t.TempDir(),
			}); err != nil {
				t.Fatalf("StartNewAgentSession(%s): %v", tc.name, err)
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			calls := string(data)
			if strings.Contains(calls, "paste-buffer") || strings.Contains(calls, "load-buffer") {
				t.Fatalf("%s bare-shell launch triggered bracketed paste:\n%s", tc.name, calls)
			}
			if !strings.Contains(calls, "MUTATION input") || !strings.Contains(calls, "MUTATION enter") {
				t.Fatalf("%s launch did not send literal shell input + enter:\n%s", tc.name, calls)
			}
		})
	}

	// 2. Oversized launch commands (> MaxTypedLaunchCommandBytes) must preflight
	// the private FIFO handoff BEFORE setLaunchSpec mutates pane metadata.
	t.Run("oversized preflight before setLaunchSpec on remote client", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.Claude = "claude " + strings.Repeat("--flag-value-1234567890 ", 80)
		remoteClient := tmux.NewClient("remote-host")
		fixture, _ := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentClaude, "bash")
		orch := newOrchestratorWithClient(cfg, remoteClient)
		orch.lookupPane = fixture.lookupPane
		orch.verifyShell = fixture.verifyShell
		orch.inspectShell = fixture.inspectShell
		setSpecCalled := false
		orch.setLaunchSpec = func(context.Context, string, tmux.AgentLaunchSpec) error {
			setSpecCalled = true
			return nil
		}

		err := startPreparedRestartForTest(t, orch, RestartContext{
			PaneID: "%42", Provider: "Claude", AgentType: "cc",
			SessionName: "proj", ProjectDir: t.TempDir(),
		})
		if err == nil || !strings.Contains(err.Error(), "oversized auth restart launch handoff") {
			t.Fatalf("oversized remote launch err = %v, want handoff preflight error", err)
		}
		if setSpecCalled {
			t.Fatal("setLaunchSpec mutated pane metadata before oversized handoff preflight failed")
		}
	})
}

func TestAuthRestartPIDReuseAndCleanExitReconciliation(t *testing.T) {
	t.Parallel()

	t.Run("PID reuse across browser confirm refused", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		orch, pane := newRestartTestOrchestrator(t, cfg, "%42", tmux.AgentClaude, "claude")
		startedToken := "Tue Dec  1 10:00:00 2026"
		orch.inspectShell = func(_ context.Context, p tmux.Pane) (restartShellState, error) {
			return restartShellState{rootStarted: startedToken, idle: p.IdleShell()}, nil
		}
		orch.sendKeys = func(string, string, bool) error {
			pane.Command = "bash"
			return nil
		}
		orch.sendInterrupt = func(string) error { return nil }
		orch.promptBrowserAuth = func(string) error {
			// Same PID reused by a newly started shell during browser confirmation!
			startedToken = "Tue Dec  1 10:05:00 2026"
			return nil
		}
		launchCalled := false
		orch.sendKeysForAgent = func(string, string, bool, tmux.AgentType) error {
			launchCalled = true
			return nil
		}

		err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
			PaneID: "%42", Provider: "Claude", AgentType: "cc",
			SessionName: "proj", ProjectDir: t.TempDir(),
		})
		if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
			t.Fatalf("PID reuse err = %v, want ErrPaneIdentityChanged", err)
		}
		if launchCalled {
			t.Fatal("PID reuse across browser confirm still launched into recycled shell")
		}
	})

	t.Run("TerminateSession reconciles clean exit TOCTOU", func(t *testing.T) {
		t.Parallel()
		orch, pane := newRestartTestOrchestrator(t, config.Default(), "%42", tmux.AgentClaude, "claude")
		orch.sendKeys = func(string, string, bool) error {
			// Agent exited right before tmux evaluated paneMutationAgent guard.
			pane.Command = "bash"
			return tmux.ErrPaneIdentityChanged
		}
		if err := orch.TerminateSession("%42", "Claude"); err != nil {
			t.Fatalf("TerminateSession should succeed when agent exited cleanly to original shell: %v", err)
		}

		// Replacement pane (different PID) must STILL fail.
		orch2, pane2 := newRestartTestOrchestrator(t, config.Default(), "%43", tmux.AgentClaude, "claude")
		orch2.sendKeys = func(string, string, bool) error {
			pane2.PID++
			pane2.Command = "bash"
			return tmux.ErrPaneIdentityChanged
		}
		if err := orch2.TerminateSession("%43", "Claude"); !errors.Is(err, tmux.ErrPaneIdentityChanged) {
			t.Fatalf("TerminateSession accepted replaced PID: %v", err)
		}
	})

	t.Run("unmutated preflight failure aborts to idle and ExpectedPane rejects drift", func(t *testing.T) {
		t.Parallel()
		orch, pane := newRestartTestOrchestrator(t, config.Default(), "%44", tmux.AgentClaude, "claude")
		expected := *pane
		pane.PID++ // Pane replaced between CLI selection and ExecuteRestartStrategy!
		err := orch.ExecuteRestartStrategy(t.Context(), RestartContext{
			PaneID: "%44", Provider: "Claude", AgentType: "cc",
			SessionName: "proj", ProjectDir: t.TempDir(), ExpectedPane: &expected,
		})
		if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
			t.Fatalf("ExpectedPane drift err = %v, want ErrPaneIdentityChanged", err)
		}
		state, ok := orch.lifecycle.Snapshot("%44")
		if !ok || state.State != rotation.StateIdle || state.LastCheckpoint != "aborted" || orch.lifecycle.IsActive("%44") {
			t.Fatalf("unmutated preflight failure did not abort cleanly to idle: %+v", state)
		}
	})

	t.Run("restartRootHasLiveDescendant rejects stopped and live children", func(t *testing.T) {
		t.Parallel()
		liveTable := map[int]process.SnapshotProcess{
			100: {PID: 100, PPID: 1, PGID: 100, TPGID: 100, State: "Ss", Command: "bash", Started: "t0"},
			101: {PID: 101, PPID: 100, PGID: 101, TPGID: 100, State: "T", Command: "claude", Started: "t1"}, // Ctrl+Z stopped child
		}
		if !restartRootHasLiveDescendant(liveTable, 100) {
			t.Fatal("stopped (T) child was not detected as a live descendant")
		}
		zombieTable := map[int]process.SnapshotProcess{
			100: {PID: 100, PPID: 1, PGID: 100, TPGID: 100, State: "Ss", Command: "bash", Started: "t0"},
			101: {PID: 101, PPID: 100, PGID: 101, TPGID: 100, State: "Z", Command: "claude", Started: "t1"},
		}
		if restartRootHasLiveDescendant(zombieTable, 100) {
			t.Fatal("reap-pending zombie child was misclassified as a live descendant")
		}
	})
}
