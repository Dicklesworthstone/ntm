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
}

// AuthFlow interface for provider-specific auth actions
type AuthFlow interface {
	InitiateAuth(paneID string) error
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
		verifyShell:         client.ValidatePanePersistentShellContext,
		buildPaneCommand:    tmux.BuildPaneCommand,
		sanitizePaneCommand: tmux.SanitizePaneCommand,
		readLaunchSpec:      client.ReadPaneLaunchSpecContext,
		promptBrowserAuth: func(email string) error {
			return promptBrowserAuth(os.Stdin, os.Stdout, email)
		},
		sleep: time.Sleep,
	}
	o.lookupPane = func(ctx context.Context, paneID string) (tmux.Pane, error) {
		panes, err := client.GetPanesContext(ctx, paneID)
		if err != nil {
			return tmux.Pane{}, err
		}
		for _, pane := range panes {
			if pane.ID == paneID {
				return pane, nil
			}
		}
		return tmux.Pane{}, fmt.Errorf("pane %s no longer exists: %w", paneID, tmux.ErrPaneIdentityChanged)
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
	o.sendKeysForAgent = func(paneID, keys string, enter bool, agentType tmux.AgentType) error {
		ctx, cancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
		defer cancel()
		pane, err := o.restartShell(ctx, paneID)
		if err != nil {
			return err
		}
		return client.SendKeysForAgentIfCurrentContext(tmux.WithObservedPaneAgentType(ctx, pane), paneID, keys, enter, agentType, pane.PID, true)
	}
	return o
}

// observeRestartPane pins the physical pane and its persistent shell for the
// whole restart, including an arbitrarily long browser confirmation. Never
// adopt a replacement as a fresh target halfway through the operation.
func (o *Orchestrator) observeRestartPane(ctx context.Context, paneID string) (tmux.Pane, error) {
	selector, err := tmux.ParsePaneSelector(paneID)
	if err != nil || selector.Kind != tmux.PaneSelectorID || selector.Raw != paneID {
		return tmux.Pane{}, errors.New("auth restart requires an exact physical pane ID")
	}
	pane, err := o.lookupPane(ctx, paneID)
	if err != nil {
		return tmux.Pane{}, fmt.Errorf("observe auth restart pane: %w", err)
	}
	if pane.ID != paneID || pane.PID <= 0 || pane.Dead || pane.IsServicePane() || pane.RotationToken != "" {
		return tmux.Pane{}, fmt.Errorf("auth restart pane is unavailable or owned by another operation: %w", tmux.ErrPaneIdentityChanged)
	}
	if kind := pane.Type.Canonical(); !kind.IsValid() || kind == tmux.AgentUnknown || kind == tmux.AgentUser {
		return tmux.Pane{}, fmt.Errorf("auth restart target is not an agent pane: %w", tmux.ErrPaneIdentityChanged)
	}
	o.paneMu.Lock()
	defer o.paneMu.Unlock()
	if o.panes == nil {
		o.panes = make(map[string]tmux.Pane)
	}
	if previous, ok := o.panes[paneID]; ok {
		if previous.PID != pane.PID || previous.Type.Canonical() != pane.Type.Canonical() || previous.RecordedType != pane.RecordedType {
			return tmux.Pane{}, fmt.Errorf("auth restart pane identity changed: %w", tmux.ErrPaneIdentityChanged)
		}
	} else {
		if err := o.verifyShell(ctx, pane); err != nil {
			return tmux.Pane{}, err
		}
		o.panes[paneID] = pane
	}
	return pane, nil
}

func (o *Orchestrator) agentInputContext(ctx context.Context, paneID string) (context.Context, error) {
	pane, err := o.observeRestartPane(ctx, paneID)
	if err != nil {
		return nil, err
	}
	return tmux.WithPaneMutationGuard(tmux.WithObservedPaneAgentType(ctx, pane), paneID, pane.PID)
}

func (o *Orchestrator) restartShell(ctx context.Context, paneID string) (tmux.Pane, error) {
	pane, err := o.observeRestartPane(ctx, paneID)
	if err != nil {
		return tmux.Pane{}, err
	}
	if err := o.verifyShell(ctx, pane); err != nil {
		return tmux.Pane{}, err
	}
	if !pane.IdleShell() {
		return tmux.Pane{}, errors.New("auth restart requires the original foreground shell")
	}
	return pane, nil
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
}

// ExecuteRestartStrategy performs the terminate-switch-restart flow under the
// unified rotation.LifecycleCoordinator pane lease so auth restart cannot race
// with context rotation or CAAM failover on the same pane.
func (o *Orchestrator) ExecuteRestartStrategy(ctx RestartContext) error {
	if err := validateAutomatedRestartContext(ctx); err != nil {
		return err
	}

	fsm := o.lifecycle
	var lease *rotation.LifecycleLease
	var err error
	if fsm == nil {
		fsm = rotation.DefaultLifecycleCoordinator()
		lease, err = fsm.AcquireForClient(o.client, ctx.PaneID, "auth-restart", "", "auth_restart")
	} else {
		lease, err = fsm.Acquire(ctx.PaneID, "auth-restart", "", "auth_restart")
	}
	if err != nil {
		return fmt.Errorf("acquire auth restart lifecycle lease: %w", err)
	}
	leaseClosed := false
	fsmCheckpoint := "draining"
	defer func() {
		if !leaseClosed {
			_ = fsm.FailRecoverable(lease, fsmCheckpoint, "unexpected abort or panic during auth restart", "verify pane process state and retry auth restart")
		}
	}()

	// 1. Terminate existing session gracefully (draining)
	fsmCheckpoint = "terminate_session"
	if err := o.TerminateSession(ctx.PaneID, ctx.Provider); err != nil {
		_ = fsm.FailRecoverable(lease, "terminate_session", err.Error(), "verify pane process state and retry auth restart")
		leaseClosed = true
		return fmt.Errorf("terminating session: %w", err)
	}

	// 2. Wait for shell prompt (draining)
	fsmCheckpoint = "wait_for_shell"
	if err := o.WaitForShellPrompt(ctx.PaneID, 10*time.Second); err != nil {
		_ = fsm.FailRecoverable(lease, "wait_for_shell", err.Error(), "verify shell prompt in pane and retry auth restart")
		leaseClosed = true
		return fmt.Errorf("session did not terminate: %w", err)
	}

	// 3. Transition to handing_off before browser auth + relaunch
	fsmCheckpoint = "browser_auth"
	if err := fsm.Transition(lease, rotation.StateHandingOff, "browser_auth_and_relaunch"); err != nil {
		_ = fsm.FailRecoverable(lease, "handing_off", err.Error(), "verify pane lifecycle state and retry auth restart")
		leaseClosed = true
		return err
	}
	if err := o.PromptBrowserAuth(ctx.TargetEmail); err != nil {
		_ = fsm.FailRecoverable(lease, "browser_auth", err.Error(), "complete browser account switch and retry auth restart")
		leaseClosed = true
		return fmt.Errorf("browser auth prompt: %w", err)
	}

	// 4. Submit the relaunch. Completion records launch submission; provider
	// startup and authentication remain observable through the agent monitors.
	fsmCheckpoint = "start_new_session"
	if err := o.StartNewAgentSession(ctx); err != nil {
		_ = fsm.FailRecoverable(lease, "start_new_session", err.Error(), "relaunch agent command in pane")
		leaseClosed = true
		return err
	}
	fsmCheckpoint = "verifying"
	if err := fsm.Transition(lease, rotation.StateVerifying, "relaunch_submitted"); err != nil {
		_ = fsm.FailRecoverable(lease, "verifying", err.Error(), "verify pane lifecycle state")
		leaseClosed = true
		return err
	}
	completeErr := fsm.Complete(lease, "auth_restart_completed")
	if completeErr == nil {
		leaseClosed = true
	}
	return completeErr
}

// TerminateSession stops input as soon as the original shell is foreground.
// A stale exit command or second interrupt must never reach a replacement.
func (o *Orchestrator) TerminateSession(paneID string, provider string) error {
	prov := rotation.GetProvider(provider)
	steps := []func() error{func() error { return o.sendInterrupt(paneID) }, func() error { return o.sendInterrupt(paneID) }}
	if prov != nil && prov.ExitCommand() != "" {
		steps = append([]func() error{func() error { return o.sendKeys(paneID, prov.ExitCommand(), true) }}, steps...)
	}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
		pane, err := o.observeRestartPane(ctx, paneID)
		cancel()
		if err != nil {
			return err
		}
		if pane.IdleShell() {
			return nil
		}
		if err := step(); err != nil {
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
		pane, err := o.observeRestartPane(ctx, paneID)
		if err != nil {
			return err
		}
		if pane.IdleShell() {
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

// PromptBrowserAuth asks the user to switch browser accounts before restart.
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

// StartNewAgentSession launches the agent command in the pane
func (o *Orchestrator) StartNewAgentSession(ctx RestartContext) error {
	if err := validateAutomatedRestartContext(ctx); err != nil {
		return err
	}

	prov := rotation.GetProvider(ctx.Provider)
	if prov == nil {
		return fmt.Errorf("unknown provider: %s", ctx.Provider)
	}
	preflight, stopPreflight := context.WithTimeout(context.Background(), tmux.DefaultCommandTimeout)
	_, shellErr := o.restartShell(preflight, ctx.PaneID)
	stopPreflight()
	if shellErr != nil {
		return shellErr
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
			return fmt.Errorf("unsupported provider: %s", prov.Name())
		}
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
		return fmt.Errorf("generating command: %w", err)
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
		launchSpec.ClaudeIsolateCredentials = true
		launchSpec.ClaudeTokenFile, err = swarm.ResolveClaudeSetupTokenFile(o.cfg.Agents.ClaudeTokenFile)
		if err != nil {
			return fmt.Errorf("capture auth restart token file reference: %w", err)
		}
	}

	metadataCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Per-pane Claude credential isolation (GH#237). Reuse the pane's recorded
	// ClaudeIsolationKey when present so restarts keep the same isolated config
	// directory instead of colliding across multi-window pane indices. When no
	// recorded key exists, key by globally unique pane ID (falling back to pane
	// index only if PaneID is empty).
	if agentType == "cc" && o.cfg.Agents.ClaudeIsolateCredentials {
		isolationKey := ""
		if o.readLaunchSpec != nil && strings.TrimSpace(ctx.PaneID) != "" {
			if existing, readErr := o.readLaunchSpec(metadataCtx, ctx.PaneID); readErr == nil && existing != nil {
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
		claudeEnv, isoErr := swarm.ProvisionClaudeIsolationForKey(o.cfg, ctx.ProjectDir, ctx.SessionName, isolationKey)
		if isoErr != nil {
			return fmt.Errorf("isolating credentials for claude pane %s: %w", isolationKey, isoErr)
		}
		agentCmd = claudeEnv.ApplyToCommand(agentCmd)
	}

	// Sanitize and build proper shell command with cd
	safeAgentCmd, err := o.sanitizePaneCommand(agentCmd)
	if err != nil {
		return fmt.Errorf("invalid agent command: %w", err)
	}

	cmd, err := o.buildPaneCommand(ctx.ProjectDir, safeAgentCmd)
	if err != nil {
		return fmt.Errorf("building pane command: %w", err)
	}
	if err := o.setLaunchSpec(metadataCtx, ctx.PaneID, launchSpec); err != nil {
		return fmt.Errorf("record auth restart launch settings: %w", err)
	}

	// Launch agent command using the specialized robust sender
	agentTypeEnum := tmux.AgentType(agentType)
	return o.sendKeysForAgent(ctx.PaneID, cmd, true, agentTypeEnum)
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
