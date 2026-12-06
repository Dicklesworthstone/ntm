package auth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Orchestrator manages the restart process
type Orchestrator struct {
	cfg                 *config.Config
	authFlows           map[string]AuthFlow
	client              *tmux.Client
	lookupPane          func(context.Context, string) (tmux.Pane, error)
	verifyShell         func(context.Context, tmux.Pane) error
	inspectShell        func(context.Context, tmux.Pane) (restartShellState, error)
	snapshotProcess     func(context.Context, int) (process.SnapshotProcess, bool, error)
	newClaudeAuthFlow   func(bool) *ClaudeAuthFlow
	lifecycle           *rotation.LifecycleCoordinator
	sendKeys            func(string, string, bool) error
	sendKeysForAgent    func(string, string, bool, tmux.AgentType) error
	sendInterrupt       func(string) error
	buildPaneCommand    func(string, string) (string, error)
	sanitizePaneCommand func(string) (string, error)
	readLaunchSpec      func(context.Context, string) (*tmux.AgentLaunchSpec, error)
	setLaunchSpec       func(context.Context, string, tmux.AgentLaunchSpec) error
	promptBrowserAuth   func(string) error
	sleep               func(time.Duration)
	paneMu              sync.Mutex
	panes               map[string]tmux.Pane
	rootStarted         map[string]string
	restartChecks       map[string]RestartTargetCheck
}

type restartShellState struct {
	rootStarted       string
	foregroundPID     int
	foregroundStarted string
	idle              bool
}

// AuthFlow interface for provider-specific auth actions
type AuthFlow interface {
	InitiateAuth(context.Context, string) error
	// Add other methods as needed
}

// NewOrchestrator creates a new Orchestrator
func NewOrchestrator(cfg *config.Config) *Orchestrator {
	return newOrchestratorWithClient(cfg, tmux.DefaultClient)
}

func newOrchestratorWithClient(cfg *config.Config, client *tmux.Client) *Orchestrator {
	if cfg == nil {
		cfg = config.Default()
	}
	o := &Orchestrator{
		cfg:                 cfg,
		authFlows:           make(map[string]AuthFlow),
		client:              client,
		panes:               make(map[string]tmux.Pane),
		rootStarted:         make(map[string]string),
		restartChecks:       make(map[string]RestartTargetCheck),
		verifyShell:         client.ValidatePanePersistentShellContext,
		snapshotProcess:     process.SnapshotPIDContext,
		newClaudeAuthFlow:   NewClaudeAuthFlow,
		buildPaneCommand:    tmux.BuildPaneCommand,
		sanitizePaneCommand: tmux.SanitizePaneCommand,
		readLaunchSpec:      client.ReadPaneLaunchSpecContext,
		promptBrowserAuth: func(email string) error {
			return promptBrowserAuth(os.Stdin, os.Stdout, email)
		},
		sleep: time.Sleep,
	}
	o.inspectShell = o.inspectLocalRestartShell
	o.lookupPane = func(ctx context.Context, paneID string) (tmux.Pane, error) {
		pane, err := client.ReadDeliveryPaneContext(ctx, paneID)
		if err != nil {
			if ctx.Err() != nil {
				return tmux.Pane{}, ctx.Err()
			}
			msg := strings.ToLower(err.Error())
			if strings.Contains(msg, "disappeared") || strings.Contains(msg, "can't find pane") {
				return tmux.Pane{}, fmt.Errorf("pane %s no longer exists: %w", paneID, tmux.ErrPaneIdentityChanged)
			}
			return tmux.Pane{}, err
		}
		return pane, nil
	}
	o.sendKeys = func(paneID, keys string, enter bool) error {
		ctx, cancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
		defer cancel()
		guarded, err := o.agentInputContext(ctx, paneID)
		if err != nil {
			return err
		}
		return client.SendKeysContext(guarded, paneID, keys, enter)
	}
	o.sendInterrupt = func(paneID string) error {
		ctx, cancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
		defer cancel()
		guarded, err := o.agentInputContext(ctx, paneID)
		if err != nil {
			return err
		}
		return client.SendInterruptContext(guarded, paneID)
	}
	o.setLaunchSpec = func(ctx context.Context, paneID string, spec tmux.AgentLaunchSpec) error {
		pane, err := o.restartShell(ctx, paneID)
		if err != nil {
			return err
		}
		return client.SetPaneLaunchSpecIfCurrentContext(tmux.WithObservedPaneAgentType(ctx, pane), paneID, pane.PID, spec)
	}
	return o
}

// BindPane pins the originally selected physical pane identity into the
// orchestrator before quota rechecks, termination, or relaunch so a replacement
// pane occupying the same physical ID cannot be adopted mid-flight.
func (o *Orchestrator) BindPane(pane tmux.Pane) error {
	selector, err := tmux.ParsePaneSelector(pane.ID)
	if err != nil || selector.Kind != tmux.PaneSelectorID || pane.ID != "%"+strconv.Itoa(selector.Index) {
		return errors.New("auth restart requires an exact physical pane ID")
	}
	if pane.PID <= 0 || pane.Dead || pane.IsServicePane() || pane.RotationToken != "" {
		return fmt.Errorf("auth restart pane is unavailable or owned by another operation: %w", tmux.ErrPaneIdentityChanged)
	}
	if kind := pane.Type.Canonical(); !kind.IsValid() || kind == tmux.AgentUnknown || kind == tmux.AgentUser {
		return fmt.Errorf("auth restart target is not an agent pane: %w", tmux.ErrPaneIdentityChanged)
	}
	o.paneMu.Lock()
	defer o.paneMu.Unlock()
	if o.panes == nil {
		o.panes = make(map[string]tmux.Pane)
	}
	if previous, ok := o.panes[pane.ID]; ok {
		if previous.PID != pane.PID || previous.Type.Canonical() != pane.Type.Canonical() || previous.RecordedType != pane.RecordedType {
			return fmt.Errorf("auth restart pane identity changed: %w", tmux.ErrPaneIdentityChanged)
		}
	}
	o.panes[pane.ID] = pane
	return nil
}

func (o *Orchestrator) inspectLocalRestartShell(ctx context.Context, pane tmux.Pane) (restartShellState, error) {
	if o.client != nil && o.client.Remote != "" {
		return restartShellState{idle: pane.IdleShell()}, nil
	}
	table, err := process.SnapshotContext(ctx)
	if err != nil {
		return restartShellState{}, fmt.Errorf("inspect restart shell process tree: %w", err)
	}
	root, ok := table[pane.PID]
	if !ok || root.Started == "" || len(root.State) == 0 || strings.ContainsAny(root.State[:1], "ZXx") {
		return restartShellState{}, fmt.Errorf("restart shell process %d is no longer alive: %w", pane.PID, tmux.ErrPaneIdentityChanged)
	}
	if !tmux.PaneCommandIsShell(root.Command) {
		return restartShellState{}, fmt.Errorf("restart pane %s root process %q is no longer a shell: %w", pane.ID, root.Command, tmux.ErrPaneIdentityChanged)
	}
	idle := pane.IdleShell() && root.TPGID > 0 && root.TPGID == root.PGID && !restartRootHasLiveDescendant(table, pane.PID)
	return restartShellState{
		rootStarted:       root.Started,
		foregroundPID:     root.TPGID,
		foregroundStarted: table[root.TPGID].Started,
		idle:              idle,
	}, nil
}

func restartRootHasLiveDescendant(table map[int]process.SnapshotProcess, rootPID int) bool {
	children := make(map[int][]int)
	for pid, proc := range table {
		if pid == rootPID || proc.PPID <= 0 {
			continue
		}
		children[proc.PPID] = append(children[proc.PPID], pid)
	}
	queue := append([]int(nil), children[rootPID]...)
	visited := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if visited[pid] {
			continue
		}
		visited[pid] = true
		proc, ok := table[pid]
		if ok && len(proc.State) > 0 && !strings.ContainsAny(proc.State[:1], "ZXx") {
			return true
		}
		queue = append(queue, children[pid]...)
	}
	return false
}

// observeRestartPane pins the physical pane and its persistent shell for the
// whole restart, including an arbitrarily long browser confirmation. Never
// adopt a replacement as a fresh target halfway through the operation.
func (o *Orchestrator) observeRestartPane(ctx context.Context, paneID string) (tmux.Pane, error) {
	pane, _, err := o.observeRestartPaneState(ctx, paneID)
	return pane, err
}

func (o *Orchestrator) observeRestartPaneState(ctx context.Context, paneID string) (tmux.Pane, restartShellState, error) {
	return o.observeAuthPaneState(ctx, paneID, true)
}

// observeAuthPane keeps the original physical pane binding for both auth
// strategies. In-place login does not require a persistent shell: it also works
// with a directly launched agent and must never inspect remote PIDs locally.
func (o *Orchestrator) observeAuthPane(ctx context.Context, paneID string, requirePersistentShell bool) (tmux.Pane, error) {
	pane, _, err := o.observeAuthPaneState(ctx, paneID, requirePersistentShell)
	return pane, err
}

func (o *Orchestrator) observeAuthPaneState(ctx context.Context, paneID string, requirePersistentShell bool) (tmux.Pane, restartShellState, error) {
	if ctx == nil {
		return tmux.Pane{}, restartShellState{}, errors.New("auth context is required")
	}
	if err := ctx.Err(); err != nil {
		return tmux.Pane{}, restartShellState{}, err
	}
	selector, err := tmux.ParsePaneSelector(paneID)
	if err != nil || selector.Kind != tmux.PaneSelectorID || paneID != "%"+strconv.Itoa(selector.Index) {
		return tmux.Pane{}, restartShellState{}, errors.New("auth restart requires an exact physical pane ID")
	}
	pane, err := o.lookupPane(ctx, paneID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return tmux.Pane{}, restartShellState{}, ctxErr
	}
	if err != nil {
		return tmux.Pane{}, restartShellState{}, fmt.Errorf("observe auth restart pane: %w", err)
	}
	if pane.ID != paneID || pane.PID <= 0 || pane.Dead || pane.IsServicePane() || pane.RotationToken != "" {
		return tmux.Pane{}, restartShellState{}, fmt.Errorf("auth restart pane is unavailable or owned by another operation: %w", tmux.ErrPaneIdentityChanged)
	}
	if kind := pane.Type.Canonical(); !kind.IsValid() || kind == tmux.AgentUnknown || kind == tmux.AgentUser {
		return tmux.Pane{}, restartShellState{}, fmt.Errorf("auth restart target is not an agent pane: %w", tmux.ErrPaneIdentityChanged)
	}
	o.paneMu.Lock()
	defer o.paneMu.Unlock()
	if o.panes == nil {
		o.panes = make(map[string]tmux.Pane)
	}
	if o.rootStarted == nil {
		o.rootStarted = make(map[string]string)
	}
	if previous, ok := o.panes[paneID]; ok {
		if previous.PID != pane.PID || previous.Type.Canonical() != pane.Type.Canonical() || previous.RecordedType != pane.RecordedType {
			return tmux.Pane{}, restartShellState{}, fmt.Errorf("auth restart pane identity changed: %w", tmux.ErrPaneIdentityChanged)
		}
	}
	var shellState restartShellState
	if requirePersistentShell {
		if err := o.verifyShell(ctx, pane); err != nil {
			return tmux.Pane{}, restartShellState{}, err
		}
		if o.inspectShell != nil {
			shellState, err = o.inspectShell(ctx, pane)
			if err != nil {
				return tmux.Pane{}, restartShellState{}, err
			}
			if prevStarted, pinned := o.rootStarted[paneID]; pinned && prevStarted != "" {
				if shellState.rootStarted != prevStarted {
					return tmux.Pane{}, restartShellState{}, fmt.Errorf("auth restart shell process identity changed: %w", tmux.ErrPaneIdentityChanged)
				}
			} else if shellState.rootStarted != "" {
				o.rootStarted[paneID] = shellState.rootStarted
			}
		} else {
			shellState.idle = pane.IdleShell()
		}
	}
	o.panes[paneID] = pane
	return pane, shellState, nil
}

func (o *Orchestrator) agentInputContext(ctx context.Context, paneID string) (context.Context, error) {
	check, err := o.PreflightRestart(ctx, paneID)
	if err != nil {
		return nil, err
	}
	pane, err := o.observeRestartPane(ctx, paneID)
	if err != nil {
		return nil, err
	}
	return tmux.WithPaneMutationGuard(tmux.WithObservedPaneAgentType(ctx, pane), paneID, pane.PID, func(inputCtx context.Context) error {
		idle, err := check(inputCtx)
		if err != nil {
			return err
		}
		if idle {
			return fmt.Errorf("auth target returned to its shell before input: %w", tmux.ErrPaneIdentityChanged)
		}
		return nil
	})
}

func (o *Orchestrator) restartShell(ctx context.Context, paneID string) (tmux.Pane, error) {
	pane, shellState, err := o.observeRestartPaneState(ctx, paneID)
	if err != nil {
		return tmux.Pane{}, err
	}
	if !pane.IdleShell() || !shellState.idle {
		return tmux.Pane{}, errors.New("auth restart requires the original foreground shell")
	}
	return pane, nil
}

// reauthProcessIdentity distinguishes a replacement agent launched under the
// same shell during browser confirmation or in-place authentication.
type reauthProcessIdentity struct {
	rootStarted       string
	foregroundPID     int
	foregroundStarted string
}

func (o *Orchestrator) observeReauthProcess(ctx context.Context, pane tmux.Pane) (reauthProcessIdentity, error) {
	if o.client.Remote != "" {
		// Remote pane PIDs have no meaning in the local process table. The
		// server-scoped lease and tmux mutation guards still pin remote panes.
		return reauthProcessIdentity{}, nil
	}
	root, exists, err := o.snapshotProcess(ctx, pane.PID)
	if err != nil {
		return reauthProcessIdentity{}, fmt.Errorf("observe auth process: %w", err)
	}
	if !exists || root.Started == "" || root.State == "" || strings.ContainsAny(root.State[:1], "ZXx") || root.TPGID <= 0 {
		return reauthProcessIdentity{}, fmt.Errorf("auth process has no live terminal owner: %w", tmux.ErrPaneIdentityChanged)
	}
	if root.TPGID == root.PGID && tmux.PaneCommandIsShell(root.Command) {
		return reauthProcessIdentity{}, fmt.Errorf("auth target returned to its shell: %w", tmux.ErrPaneIdentityChanged)
	}
	foreground, exists, err := o.snapshotProcess(ctx, root.TPGID)
	if err != nil {
		return reauthProcessIdentity{}, fmt.Errorf("observe auth foreground process: %w", err)
	}
	if !exists || foreground.Started == "" || foreground.State == "" || strings.ContainsAny(foreground.State[:1], "ZXx") || foreground.PGID != root.TPGID {
		return reauthProcessIdentity{}, fmt.Errorf("auth foreground process is unavailable: %w", tmux.ErrPaneIdentityChanged)
	}
	return reauthProcessIdentity{root.Started, root.TPGID, foreground.Started}, nil
}

// ExecuteReauthStrategy logs the existing Claude process into another account
// while preserving its conversation. One caller deadline and one pane lease
// cover observation, /login, browser waiting, and the optional continuation.
func (o *Orchestrator) ExecuteReauthStrategy(ctx context.Context, paneID string, timeout time.Duration, continuation string, progress func(AuthResult)) (retErr error) {
	if ctx == nil {
		return errors.New("auth context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		return errors.New("auth timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pane, err := o.observeAuthPane(ctx, paneID, false)
	if err != nil {
		return err
	}
	if pane.Type.Canonical() != tmux.AgentClaude || strings.TrimSpace(pane.Command) == "" || (o.client.Remote != "" && pane.RunsBareShell()) {
		return fmt.Errorf("preserve-context authentication requires a running Claude pane: %w", tmux.ErrPaneIdentityChanged)
	}
	originalProcess, err := o.observeReauthProcess(ctx, pane)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fsm := o.lifecycle
	if fsm == nil {
		fsm = rotation.DefaultLifecycleCoordinator()
	}
	lease, err := fsm.AcquireForClient(o.client, paneID, "auth-reauth", "", "auth_reauth")
	if err != nil {
		return fmt.Errorf("acquire auth lifecycle lease: %w", err)
	}
	phase := rotation.StateDraining
	checkpoint := "preflight"
	mutated, completed := false, false
	defer func() {
		if completed {
			return
		}
		reason := "authentication interrupted before completion"
		if retErr != nil {
			reason = retErr.Error()
		}
		var cleanupErr error
		if mutated {
			cleanupErr = fsm.FailRecoverable(lease, checkpoint, reason, "inspect the existing Claude login and resume only after authentication succeeds")
		} else {
			cleanupErr = fsm.Abort(lease, reason)
		}
		if cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release auth lifecycle lease: %w", cleanupErr))
		}
	}()

	checkCurrent := func(checkCtx context.Context) error {
		current, err := o.observeAuthPane(checkCtx, paneID, false)
		if err != nil {
			return err
		}
		if current.Type.Canonical() != tmux.AgentClaude || strings.TrimSpace(current.Command) == "" || (o.client.Remote != "" && current.RunsBareShell()) {
			return fmt.Errorf("auth target is no longer a running Claude process: %w", tmux.ErrPaneIdentityChanged)
		}
		identity, err := o.observeReauthProcess(checkCtx, current)
		if err != nil {
			return err
		}
		if identity != originalProcess {
			return fmt.Errorf("Claude process changed during authentication: %w", tmux.ErrPaneIdentityChanged)
		}
		if err := checkCtx.Err(); err != nil {
			return err
		}
		return fsm.Transition(lease, phase, "verify_auth_target")
	}
	flow := o.newClaudeAuthFlow(o.client.Remote != "")
	guarded, err := tmux.WithPaneMutationGuard(tmux.WithObservedPaneAgentType(ctx, pane), paneID, pane.PID, func(inputCtx context.Context) error {
		if err := checkCurrent(inputCtx); err != nil {
			return err
		}
		if phase == rotation.StateVerifying {
			// A new auth prompt can appear during the continuation delay or
			// between its text and Enter. Recheck before every queued input.
			output, err := o.client.CapturePaneOutputContext(inputCtx, paneID, 30)
			if err != nil {
				return err
			}
			if err := checkCurrent(inputCtx); err != nil {
				return err
			}
			switch flow.latestAuthResult(output) {
			case AuthFailed, AuthNeedsBrowser, AuthNeedsChallenge:
				return errors.New("authentication changed before continuation; inspect the current login prompt")
			}
		}
		// A queued input can be refused or partially delivered. Once attempted,
		// keep a recovery checkpoint rather than claiming no mutation occurred.
		mutated = true
		return nil
	})
	if err != nil {
		return err
	}
	flow.sendKeys = o.client.SendKeysContext
	flow.pasteKeys = o.client.PasteKeysContext
	flow.captureOutput = func(captureCtx context.Context, target string, lines int) (string, error) {
		if target != paneID {
			return "", tmux.ErrPaneIdentityChanged
		}
		if err := checkCurrent(captureCtx); err != nil {
			return "", err
		}
		output, err := o.client.CapturePaneOutputContext(captureCtx, target, lines)
		if checkErr := checkCurrent(captureCtx); checkErr != nil {
			return "", checkErr
		}
		return output, err
	}
	checkpoint = "initiate_auth"
	if err := flow.InitiateAuth(guarded, paneID); err != nil {
		return fmt.Errorf("initiate authentication: %w", err)
	}
	if err := fsm.Transition(lease, rotation.StateHandingOff, "await_browser_auth"); err != nil {
		return err
	}
	phase = rotation.StateHandingOff
	checkpoint = "browser_auth"
	if err := flow.WaitForAuth(guarded, paneID, progress); err != nil {
		return fmt.Errorf("wait for authentication: %w", err)
	}
	if err := checkCurrent(guarded); err != nil {
		return err
	}
	if err := fsm.Transition(lease, rotation.StateVerifying, "auth_success_observed"); err != nil {
		return err
	}
	phase = rotation.StateVerifying
	checkpoint = "continuation"
	if strings.TrimSpace(continuation) != "" {
		if err := flow.SendContinuation(guarded, paneID, continuation); err != nil {
			return fmt.Errorf("send continuation: %w", err)
		}
	}
	if err := checkCurrent(guarded); err != nil {
		return err
	}
	if err := fsm.Complete(lease, "reauth_completed"); err != nil {
		return err
	}
	completed = true
	return nil
}

// RestartContext holds context for restarting an agent
type RestartContext struct {
	PaneID   string
	Provider string
	// AgentType is the canonical agent-type short form of the pane being
	// restarted (cc/cod/gmi/agy/...). It is preferred over Provider when
	// choosing the relaunch command, because several agent types can share a
	// single auth provider — notably Antigravity (agy) and the legacy Gemini
	// CLI both authenticate through Google. Optional; falls back to Provider.
	AgentType   string
	TargetEmail string
	ModelAlias  string
	SessionName string
	PaneIndex   int
	ProjectDir  string
	// ExpectedPane optionally pre-binds the originally selected tmux pane
	// identity (PID, Type, RecordedType) before lease acquisition and input so
	// a pane replaced between selection and execution is refused.
	ExpectedPane *tmux.Pane
}

// RestartTargetCheck verifies that confirmation still applies to the observed
// pane and foreground job. It reports an idle shell if the job has exited.
type RestartTargetCheck func(context.Context) (idle bool, err error)

// RestartLaunch submits an already validated replacement into its original
// foreground shell. Preparation does not stop agents or provision credentials.
type RestartLaunch func(context.Context) error

// PreflightRestart pins the restart target before the browser prompt. Repeated
// calls retain that original proof through every shutdown input; a replacement
// under the same shell must never become a fresh target midway through restart.
func (o *Orchestrator) PreflightRestart(ctx context.Context, paneID string) (RestartTargetCheck, error) {
	o.paneMu.Lock()
	pinned := o.restartChecks[paneID]
	o.paneMu.Unlock()
	if pinned != nil {
		if _, err := pinned(ctx); err != nil {
			return nil, err
		}
		return pinned, nil
	}
	observe := func(ctx context.Context) (tmux.Pane, restartShellState, reauthProcessIdentity, error) {
		var identity reauthProcessIdentity
		if ctx == nil {
			return tmux.Pane{}, restartShellState{}, identity, errors.New("auth context is required")
		}
		checkCtx, cancel := context.WithTimeout(ctx, tmux.DefaultCommandTimeout)
		defer cancel()
		pane, state, err := o.observeRestartPaneState(checkCtx, paneID)
		if err != nil {
			return pane, state, identity, err
		}
		if !pane.IdleShell() || !state.idle {
			// Empty or unreadable foreground evidence must not compare equal
			// across confirmation and authorize stopping an unverified agent.
			identity, err = o.observeReauthProcess(checkCtx, pane)
			if err != nil {
				return pane, state, identity, err
			}
		}
		return pane, state, identity, checkCtx.Err()
	}
	original, originalState, originalProcess, err := observe(ctx)
	if err != nil {
		return nil, err
	}
	check := func(ctx context.Context) (bool, error) {
		current, state, currentProcess, err := observe(ctx)
		if err != nil {
			return false, err
		}
		idle := current.IdleShell() && state.idle
		if !idle && (state != originalState || current.Command != original.Command || currentProcess != originalProcess) {
			return false, fmt.Errorf("foreground process changed during auth restart: %w", tmux.ErrPaneIdentityChanged)
		}
		return idle, ctx.Err()
	}
	o.paneMu.Lock()
	if o.restartChecks == nil {
		o.restartChecks = make(map[string]RestartTargetCheck)
	}
	pinned = o.restartChecks[paneID]
	if pinned == nil {
		o.restartChecks[paneID] = check
	}
	o.paneMu.Unlock()
	if pinned != nil {
		// Another observation won the initial binding. Validate its proof
		// outside paneMu; checks themselves acquire the pane observation lock.
		if _, err := pinned(ctx); err != nil {
			return nil, err
		}
		return pinned, nil
	}
	return check, nil
}

// ExecuteRestartStrategy confirms the browser account before stopping the agent.
// Its pane lease excludes concurrent context rotation and CAAM failover.
func (o *Orchestrator) ExecuteRestartStrategy(ctx context.Context, restart RestartContext) (retErr error) {
	if ctx == nil {
		return errors.New("auth context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateAutomatedRestartContext(restart); err != nil {
		return err
	}
	if restart.ExpectedPane != nil {
		if restart.ExpectedPane.ID != restart.PaneID {
			return fmt.Errorf("expected pane %s does not match restart target %s: %w", restart.ExpectedPane.ID, restart.PaneID, tmux.ErrPaneIdentityChanged)
		}
		if err := o.BindPane(*restart.ExpectedPane); err != nil {
			return err
		}
	}

	fsm := o.lifecycle
	var lease *rotation.LifecycleLease
	var err error
	if fsm == nil {
		fsm = rotation.DefaultLifecycleCoordinator()
		lease, err = fsm.AcquireForClient(o.client, restart.PaneID, "auth-restart", "", "auth_restart")
	} else {
		lease, err = fsm.Acquire(restart.PaneID, "auth-restart", "", "auth_restart")
	}
	if err != nil {
		return fmt.Errorf("acquire auth restart lifecycle lease: %w", err)
	}
	mutated := false
	completed := false
	fsmCheckpoint := "preflight"
	recoveryHint := "verify pane process state and retry auth restart"
	defer func() {
		if completed {
			return
		}
		reason := "unexpected abort or panic during auth restart"
		if retErr != nil {
			reason = retErr.Error()
		}
		var releaseErr error
		if mutated {
			releaseErr = fsm.FailRecoverable(lease, fsmCheckpoint, reason, recoveryHint)
		} else {
			releaseErr = fsm.Abort(lease, reason)
		}
		if releaseErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release auth lifecycle lease: %w", releaseErr))
		}
	}()

	recheckTarget, err := o.PreflightRestart(ctx, restart.PaneID)
	if err != nil {
		return fmt.Errorf("preflight auth restart: %w", err)
	}

	// Confirmation is a precondition for stopping the agent. EOF (including
	// headless stdin), read failures and incomplete lines must leave the pane
	// running and release this untouched lease back to idle.
	if err := o.PromptBrowserAuth(restart.TargetEmail); err != nil {
		return fmt.Errorf("browser auth prompt: %w", err)
	}
	launch, err := o.PrepareNewAgentSession(ctx, restart)
	if err != nil {
		return fmt.Errorf("prepare auth restart launch: %w", err)
	}

	// The operator may take arbitrarily long to confirm. Recheck the pinned
	// pane and process before sending any exit command or interrupt; a new
	// agent under the same persistent shell is not the selected session.
	idle, err := recheckTarget(ctx)
	if err != nil {
		return fmt.Errorf("recheck auth restart target: %w", err)
	}
	if !idle {
		if err := ctx.Err(); err != nil {
			return err
		}
		fsmCheckpoint = "terminate_session"
		mutated = true
		if err := o.TerminateSession(restart.PaneID, restart.Provider); err != nil {
			return fmt.Errorf("terminating session: %w", err)
		}

		fsmCheckpoint = "wait_for_shell"
		recoveryHint = "verify shell prompt in pane and retry auth restart"
		if err := o.WaitForShellPrompt(restart.PaneID, 10*time.Second); err != nil {
			return fmt.Errorf("session did not terminate: %w", err)
		}
	}

	fsmCheckpoint = "handing_off"
	recoveryHint = "verify pane lifecycle state and retry auth restart"
	if err := fsm.Transition(lease, rotation.StateHandingOff, "relaunch_confirmed"); err != nil {
		return err
	}

	// Submit the relaunch. Completion records launch submission; provider
	// startup and authentication remain observable through the agent monitors.
	fsmCheckpoint = "start_new_session"
	recoveryHint = "relaunch agent command in pane"
	launchCtx := ctx
	if mutated {
		// Once shutdown has started, finish this pane's bounded recovery even
		// if the caller cancels. Returning first would strand its idle shell.
		launchCtx = context.WithoutCancel(ctx)
	}
	mutated = true
	if err := launch(launchCtx); err != nil {
		return err
	}
	fsmCheckpoint = "verifying"
	recoveryHint = "verify pane lifecycle state"
	if err := fsm.Transition(lease, rotation.StateVerifying, "relaunch_submitted"); err != nil {
		return err
	}
	if err := fsm.Complete(lease, "auth_restart_completed"); err != nil {
		return err
	}
	completed = true
	return ctx.Err()
}

// TerminateSession stops input as soon as the original shell is foreground.
// A stale exit command or second interrupt must never reach a replacement.
func (o *Orchestrator) TerminateSession(paneID string, provider string) error {
	preflightCtx, cancelPreflight := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
	check, err := o.PreflightRestart(preflightCtx, paneID)
	cancelPreflight()
	if err != nil {
		return err
	}
	prov := rotation.GetProvider(provider)
	steps := []func() error{func() error { return o.sendInterrupt(paneID) }, func() error { return o.sendInterrupt(paneID) }}
	if prov != nil && prov.ExitCommand() != "" {
		steps = append([]func() error{func() error { return o.sendKeys(paneID, prov.ExitCommand(), true) }}, steps...)
	}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
		idle, err := check(ctx)
		cancel()
		if err != nil {
			return err
		}
		if idle {
			return nil
		}
		if err := step(); err != nil {
			// If the agent exited cleanly just before the queued live-agent
			// input ran, tmux refuses the mutation with ErrPaneIdentityChanged.
			// Reconcile against the original persistent idle shell before failing.
			if errors.Is(err, tmux.ErrPaneIdentityChanged) {
				checkCtx, checkCancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
				_, shellErr := o.restartShell(checkCtx, paneID)
				checkCancel()
				if shellErr == nil {
					return nil
				}
			}
			return fmt.Errorf("terminate auth restart agent: %w", err)
		}
		o.sleep(time.Second)
	}
	return nil
}

// WaitForShellPrompt requires live shell evidence. Provider composers and
// scrollback often end in the same characters as shell prompts.
func (o *Orchestrator) WaitForShellPrompt(paneID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		pane, shellState, err := o.observeRestartPaneState(ctx, paneID)
		if err != nil {
			return err
		}
		if pane.IdleShell() && shellState.idle {
			_, err := o.restartShell(ctx, paneID)
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// PromptBrowserAuth asks the user to confirm the browser account before the
// existing agent is stopped.
func (o *Orchestrator) PromptBrowserAuth(email string) error {
	if o.promptBrowserAuth != nil {
		return o.promptBrowserAuth(email)
	}
	return promptBrowserAuth(os.Stdin, os.Stdout, email)
}

func promptBrowserAuth(input io.Reader, output io.Writer, email string) error {
	target := strings.TrimSpace(email)
	if target == "" {
		target = "the target account"
	}

	fmt.Fprintln(output, "Browser authentication required")
	fmt.Fprintf(output, "  Switch your browser to: %s\n", target)
	fmt.Fprintln(output, "  Press ENTER to continue after the browser account is ready.")

	if _, err := bufio.NewReader(input).ReadString('\n'); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("browser account confirmation not received")
		}
		return err
	}
	return nil
}

// PrepareNewAgentSession validates the replacement while the selected agent is
// still running. The returned launch keeps those exact inputs and defers all
// credential provisioning, pane metadata and input until the shell is ready.
func (o *Orchestrator) PrepareNewAgentSession(parent context.Context, ctx RestartContext) (RestartLaunch, error) {
	if parent == nil {
		return nil, errors.New("auth launch preparation context is required")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if err := validateAutomatedRestartContext(ctx); err != nil {
		return nil, err
	}

	prov := rotation.GetProvider(ctx.Provider)
	if prov == nil {
		return nil, fmt.Errorf("unknown provider: %s", ctx.Provider)
	}
	preflight, stopPreflight := context.WithTimeout(parent, tmux.DefaultCommandTimeout)
	defer stopPreflight()
	pane, err := o.observeRestartPane(preflight, ctx.PaneID)
	if err != nil {
		return nil, err
	}
	client := o.client
	if client == nil {
		client = tmux.DefaultClient
	}
	if strings.TrimSpace(ctx.ProjectDir) == "" {
		return nil, errors.New("auth restart working directory is required")
	}
	if !filepath.IsAbs(ctx.ProjectDir) {
		return nil, errors.New("auth restart working directory must be absolute")
	}
	if client.Remote == "" {
		info, err := os.Stat(ctx.ProjectDir)
		if err != nil {
			return nil, fmt.Errorf("inspect auth restart working directory: %w", err)
		}
		if !info.IsDir() {
			return nil, errors.New("auth restart working directory is not a directory")
		}
	}

	var agentCmdTemplate string
	var agentType string
	var pluginEnv map[string]string

	// Prefer the explicit pane agent type for the relaunch command. Multiple
	// agent types can share one auth provider (agy and gemini both map to the
	// Google/Gemini provider), so selecting by prov.Name() alone would relaunch
	// an Antigravity pane with the Gemini binary and model.
	switch tmux.AgentType(ctx.AgentType).Canonical() {
	case tmux.AgentClaude:
		agentCmdTemplate, agentType = o.cfg.Agents.Claude, "cc"
	case tmux.AgentCodex:
		agentCmdTemplate, agentType = o.cfg.Agents.Codex, "cod"
	case tmux.AgentGemini:
		agentCmdTemplate, agentType = o.cfg.Agents.Gemini, "gmi"
	case tmux.AgentAntigravity:
		agentCmdTemplate, agentType = o.cfg.Agents.Antigravity, "agy"
	case tmux.AgentGrok:
		agentCmdTemplate, agentType = o.cfg.Agents.Grok, "grok"
	case tmux.AgentOllama:
		agentCmdTemplate, agentType = o.cfg.Agents.Ollama, "ollama"
	case tmux.AgentCursor:
		agentCmdTemplate, agentType = o.cfg.Agents.Cursor, "cursor"
	case tmux.AgentWindsurf:
		agentCmdTemplate, agentType = o.cfg.Agents.Windsurf, "windsurf"
	case tmux.AgentAider:
		agentCmdTemplate, agentType = o.cfg.Agents.Aider, "aider"
	case tmux.AgentOpencode:
		tmpl := o.cfg.Agents.Opencode
		if strings.TrimSpace(tmpl) == "" {
			tmpl = config.DefaultOpencodeCommand
		}
		agentCmdTemplate, agentType = tmpl, "oc"
	case tmux.AgentOmp:
		agentCmdTemplate, agentType = config.OmpCommandOrDefault(o.cfg.Agents.Omp), "omp"
	case tmux.AgentPi:
		shipped := plugins.ShippedPiPlugin()
		tmpl := shipped.Command
		pluginEnv = shipped.Env
		if loadedPlugins, err := plugins.LoadAgentPluginsWithDefaults(filepath.Join(filepath.Dir(config.DefaultPath()), "agents")); err == nil {
			for _, p := range loadedPlugins {
				if (strings.EqualFold(strings.TrimSpace(p.Name), "pi") || strings.EqualFold(strings.TrimSpace(p.Alias), "pi")) && strings.TrimSpace(p.Command) != "" {
					tmpl = p.Command
					pluginEnv = p.Env
					break
				}
			}
		}
		agentCmdTemplate, agentType = tmpl, "pi"
	default:
		// No usable agent type recorded — fall back to the auth provider name.
		switch prov.Name() {
		case "Claude":
			agentCmdTemplate, agentType = o.cfg.Agents.Claude, "cc"
		case "Codex":
			agentCmdTemplate, agentType = o.cfg.Agents.Codex, "cod"
		case "Gemini":
			agentCmdTemplate, agentType = o.cfg.Agents.Gemini, "gmi"
		default:
			return nil, fmt.Errorf("unsupported provider: %s", prov.Name())
		}
	}
	if tmux.AgentType(agentType).Canonical() != pane.Type.Canonical() {
		return nil, fmt.Errorf("auth restart command does not match the selected pane type: %w", tmux.ErrPaneIdentityChanged)
	}

	// Resolve model
	resolvedModel := o.cfg.Models.GetModelName(agentType, ctx.ModelAlias)

	// Generate command
	vars := config.AgentTemplateVars{
		Model:          resolvedModel,
		ModelAlias:     ctx.ModelAlias,
		ModelRequested: len(strings.TrimSpace(ctx.ModelAlias)) > 0,
		SessionName:    ctx.SessionName,
		PaneIndex:      ctx.PaneIndex,
		AgentType:      agentType,
		ProjectDir:     ctx.ProjectDir,
	}
	if agentType == "cc" {
		// The relaunched Claude agent keeps ntm's PreToolUse hooks.
		vars.ClaudeSettings = policy.ClaudeAgentLaunchSettings(o.cfg).Settings
	}
	agentCmd, err := config.GenerateAgentCommand(agentCmdTemplate, vars)
	if err != nil {
		return nil, fmt.Errorf("generating command: %w", err)
	}
	if len(pluginEnv) > 0 {
		keys := make([]string, 0, len(pluginEnv))
		for k := range pluginEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var envParts []string
		for _, k := range keys {
			if !isValidRestartEnvKey(k) {
				continue
			}
			envParts = append(envParts, fmt.Sprintf("%s=%s", k, tmux.ShellQuote(pluginEnv[k])))
		}
		if len(envParts) > 0 {
			agentCmd = strings.Join(envParts, " ") + " " + agentCmd
		}
	}
	policy.LogClaudeHooksNotApplied("auth-restart", agentCmd, vars.ClaudeSettings)
	// An auth restart deliberately changes the account in the current launch
	// environment. Replace any earlier pane record with this actual command;
	// retaining its old CAAM profile would undo that account switch on recovery.
	launchSpec := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentType(agentType),
		Command: agentCmd, Model: resolvedModel, ModelAlias: ctx.ModelAlias,
	}
	if agentType == "cc" && o.cfg.Agents.ClaudeIsolateCredentials {
		if client.Remote != "" {
			return nil, errors.New("Claude credential isolation for auth restart must be prepared on the remote host")
		}
		launchSpec.ClaudeIsolateCredentials = true
		launchSpec.ClaudeTokenFile, err = swarm.ResolveClaudeSetupTokenFile(o.cfg.Agents.ClaudeTokenFile)
		if err != nil {
			return nil, fmt.Errorf("capture auth restart token file reference: %w", err)
		}
	}

	// Per-pane Claude credential isolation (GH#237). Reuse the pane's recorded
	// ClaudeIsolationKey when present so restarts keep the same isolated config
	// directory instead of colliding across multi-window pane indices. When no
	// recorded key exists, key by globally unique pane ID (falling back to pane
	// index only if PaneID is empty).
	if agentType == "cc" && o.cfg.Agents.ClaudeIsolateCredentials {
		isolationKey := ""
		if o.readLaunchSpec != nil && strings.TrimSpace(ctx.PaneID) != "" {
			existing, readErr := o.readLaunchSpec(preflight, ctx.PaneID)
			if readErr != nil {
				return nil, fmt.Errorf("read auth restart isolation settings: %w", readErr)
			}
			if existing != nil {
				isolationKey = strings.TrimSpace(existing.ClaudeIsolationKey)
			}
		}
		if isolationKey == "" {
			if trimmedID := strings.TrimPrefix(strings.TrimSpace(ctx.PaneID), "%"); trimmedID != "" {
				isolationKey = "pane-" + trimmedID
			} else {
				isolationKey = strconv.Itoa(ctx.PaneIndex)
			}
		}
		launchSpec.ClaudeIsolationKey = isolationKey
	}
	plan, err := resilience.PreflightAgentLaunchSpec(preflight, o.cfg, launchSpec, ctx.ProjectDir)
	if err != nil {
		return nil, fmt.Errorf("preflight auth restart launch settings: %w", err)
	}
	preview, err := plan.PreviewInPlace(preflight, ctx.ProjectDir, ctx.SessionName, ctx.PaneIndex)
	if err != nil {
		return nil, fmt.Errorf("preview auth restart launch: %w", err)
	}

	// Sanitize and build proper shell command with cd
	safeAgentCmd, err := o.sanitizePaneCommand(preview)
	if err != nil {
		return nil, fmt.Errorf("invalid agent command: %w", err)
	}

	cmd, err := o.buildPaneCommand(ctx.ProjectDir, safeAgentCmd)
	if err != nil {
		return nil, fmt.Errorf("building pane command: %w", err)
	}
	if o.sendKeysForAgent == nil && len(cmd) > tmux.MaxTypedLaunchCommandBytes {
		if client.Remote != "" {
			return nil, errors.New("oversized auth restart launch handoff requires local tmux; run rotation on the remote host")
		}
		if err := client.PreflightRestartShellContext(preflight); err != nil {
			return nil, fmt.Errorf("preflight oversized auth restart launch: %w", err)
		}
	}
	if err := preflight.Err(); err != nil {
		return nil, err
	}
	return func(launchCtx context.Context) error {
		if launchCtx == nil {
			return errors.New("auth launch context is required")
		}
		metadataCtx, cancel := context.WithTimeout(launchCtx, 10*time.Second)
		defer cancel()
		if _, err := o.restartShell(metadataCtx, ctx.PaneID); err != nil {
			return err
		}
		prepared, err := plan.PrepareInPlace(metadataCtx, ctx.ProjectDir, ctx.SessionName, ctx.PaneIndex)
		if err != nil {
			return fmt.Errorf("prepare auth restart credentials: %w", err)
		}
		prepared, err = o.sanitizePaneCommand(prepared)
		if err != nil {
			return fmt.Errorf("invalid prepared agent command: %w", err)
		}
		prepared, err = o.buildPaneCommand(ctx.ProjectDir, prepared)
		if err != nil {
			return fmt.Errorf("building prepared pane command: %w", err)
		}
		if prepared != cmd {
			return errors.New("auth restart launch changed after preparation")
		}

		// Allocate the private transport only when launching, so an abandoned
		// confirmation or failed batch preflight owns no provisioning resources.
		var handoff *tmux.LaunchEnvironment
		if o.sendKeysForAgent == nil && len(cmd) > tmux.MaxTypedLaunchCommandBytes {
			handoff, err = client.NewLaunchEnvironment(metadataCtx, nil)
			if err != nil {
				return fmt.Errorf("prepare oversized auth restart launch handoff: %w", err)
			}
			defer handoff.Close()
		}
		if err := o.setLaunchSpec(metadataCtx, ctx.PaneID, launchSpec); err != nil {
			return fmt.Errorf("record auth restart launch settings: %w", err)
		}

		// Deliver as shell input so agent-specific paste handling cannot
		// corrupt the validated launch text.
		if o.sendKeysForAgent != nil {
			err = o.sendKeysForAgent(ctx.PaneID, cmd, true, tmux.AgentType(agentType))
		} else {
			sendCtx, stopSend := context.WithTimeout(launchCtx, tmux.DefaultCommandTimeout)
			defer stopSend()
			pane, err := o.restartShell(sendCtx, ctx.PaneID)
			if err != nil {
				return err
			}
			guardedCtx := tmux.WithObservedPaneAgentType(sendCtx, pane)
			if handoff != nil {
				err = handoff.SendIfCurrent(guardedCtx, ctx.PaneID, cmd, true, tmux.AgentUser, pane.PID)
			} else {
				err = client.SendKeysForAgentIfCurrentContext(guardedCtx, ctx.PaneID, cmd, true, tmux.AgentUser, pane.PID, true)
			}
			if err != nil {
				return err
			}
		}
		if err == nil {
			// Keep the original proof on partial or failed delivery so a retry
			// cannot adopt another agent under the same persistent shell.
			o.paneMu.Lock()
			delete(o.restartChecks, ctx.PaneID)
			o.paneMu.Unlock()
		}
		return err
	}, nil
}

func isValidRestartEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if i == 0 {
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
				return false
			}
		} else if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func validateAutomatedRestartContext(ctx RestartContext) error {
	if rotation.GetProvider(ctx.Provider) == nil {
		return fmt.Errorf("unknown provider: %s", ctx.Provider)
	}
	rawAgentType := strings.TrimSpace(ctx.AgentType)
	if rawAgentType == "" {
		rawAgentType = ctx.Provider
	}
	agentType := agent.AgentType(rawAgentType)
	if err := agentType.ValidateAutomatedRelaunch(); err != nil {
		return fmt.Errorf("agent type %s does not support automated auth restart: %w", agentType.Canonical(), err)
	}
	return nil
}
