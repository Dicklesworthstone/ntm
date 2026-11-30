package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/spf13/cobra"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ControllerInput is the kernel input for sessions.controller.
type ControllerInput struct {
	Session    string `json:"session"`
	AgentType  string `json:"agent_type,omitempty"`
	PromptFile string `json:"prompt_file,omitempty"`
	NoPrompt   bool   `json:"no_prompt,omitempty"`
}

// ControllerResponse is the JSON output for the controller command.
type ControllerResponse struct {
	robot.RobotResponse
	output.TimestampedResponse
	Session    string `json:"session"`
	PaneID     string `json:"pane_id"`
	PaneIndex  int    `json:"pane_index"`
	AgentType  string `json:"agent_type"`
	PromptUsed string `json:"prompt_used,omitempty"`
	AgentCount int    `json:"agent_count"`
	AgentList  string `json:"agent_list,omitempty"`
}

// Default controller prompt template
const defaultControllerPrompt = `You are the controller agent for session {{.Session}}.

Current agents in this session:
{{.AgentList}}

Your role is to coordinate work among the agents, prevent conflicts, and ensure quality.

Key responsibilities:
1. Monitor agent progress using ntm's machine-readable --robot-* commands
2. Detect and resolve conflicts between agents working on related code
3. Ensure comprehensive test coverage
4. Track overall progress toward session goals

Available coordination commands (prefer --robot-* for structured state; avoid interactive TUIs):

State inspection (read-only, safe to call in a loop; note the flag forms vary):
- ntm --robot-snapshot                                     - JSON snapshot of all sessions, agents, work, and health
- ntm --robot-status                                       - Tmux sessions, panes, and agent states (start here)
- ntm --robot-activity={{.Session}}                        - Per-agent activity states (idle/busy/error) for this session
- ntm --robot-tail={{.Session}} --panes=N --lines=50       - Capture recent output from pane N
- ntm --robot-attention --attention-session={{.Session}}   - Block until an agent needs attention (drives monitor loop)
- ntm mail inbox {{.Session}} --json                       - Check Agent Mail inbox for pending messages

Actions (mutating; use deliberately):
- ntm send {{.Session}} --pane W.P "message"               - Send to one exact pane (also accepts %pane_id; bare N is topology-dependent)
- ntm send {{.Session}} --panes=W.P,%N "message"            - Send to exact panes without window-local index collisions
- ntm --robot-send={{.Session}} --panes=N --msg="..."      - Robot equivalent with structured JSON response
- ntm --robot-interrupt={{.Session}} --panes=N             - Interrupt a pane without killing it

Do NOT use 'ntm view' from controller context — it changes the human operator's visual layout
and does not return output to you. Use --robot-tail or --robot-snapshot for inspection.

Start by calling ntm --robot-snapshot to survey the current state, then ntm --robot-attention
to wait for the first event that needs coordination.`

func registerControllerKernelAndSchemas() {
	robot.MustRegisterSchemaCommand("controller_spawn", ControllerResponse{})

	// Register sessions.controller command
	kernel.MustRegister(kernel.Command{
		Name:        "sessions.controller",
		Description: "Launch a dedicated controller agent in pane 1",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "ControllerInput",
			Ref:  "cli.ControllerInput",
		},
		Output: &kernel.SchemaRef{
			Name: "ControllerResponse",
			Ref:  "cli.ControllerResponse",
		},
		REST: &kernel.RESTBinding{
			Method: "POST",
			Path:   "/api/v1/sessions/{id}/controller",
		},
		Examples: []kernel.Example{
			{
				Name:        "controller-default",
				Description: "Launch controller with default prompt",
				Command:     "ntm controller myproject",
			},
			{
				Name:        "controller-custom",
				Description: "Launch controller with custom prompt",
				Command:     "ntm controller myproject --prompt=controller.txt",
			},
			{
				Name:        "controller-codex",
				Description: "Launch controller using Codex agent",
				Command:     "ntm controller myproject --agent-type=cod",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  false,
	})
	kernel.MustRegisterHandler("sessions.controller", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[ControllerInput]("sessions.controller", input)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.Session) == "" {
			return nil, fmt.Errorf("session is required")
		}
		return buildControllerResponse(ctx, opts)
	})
}

func classifyControllerSpawnError(err error) (string, string) {
	if err == nil {
		return robot.ErrCodeInternalError, ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not found") && strings.Contains(msg, "session"),
		strings.Contains(msg, "no sessions found"),
		strings.Contains(msg, "session is required"):
		return robot.ErrCodeSessionNotFound, "Use 'ntm list' to see available sessions"
	case strings.Contains(msg, "unknown agent type"),
		strings.Contains(msg, strings.ToLower(config.ErrCodeIDEOnlyHarness)),
		strings.Contains(msg, "invalid"),
		strings.Contains(msg, "prompt file"):
		return robot.ErrCodeInvalidFlag, "Check --controller-agent-type and --controller-prompt flags"
	default:
		return robot.ErrCodeInternalError, "Inspect tmux session health and retry --robot-controller-spawn"
	}
}

func newControllerCmd() *cobra.Command {
	var agentType string
	var promptFile string
	var noPrompt bool

	cmd := &cobra.Command{
		Use:   "controller <session>",
		Short: "Launch a dedicated controller agent in pane 1",
		Long: `Launch a controller agent in pane 1 of an existing session.

The controller agent coordinates work among other agents in the session,
prevents conflicts, and ensures quality.

By default, a Claude agent is launched with a coordination-focused prompt.
You can customize the agent type and prompt as needed.

Examples:
  ntm controller myproject                    # Default Claude controller
  ntm controller myproject --agent-type=cod   # Use Codex as controller
  ntm controller myproject --prompt=ctrl.txt  # Custom prompt from file

The default prompt includes:
  - Session name and agent list
  - Coordination responsibilities
  - Available ntm commands for monitoring

Custom prompt files support template variables:
  {{.Session}}   - Session name
  {{.AgentList}} - List of other agents in the session
  {{.ProjectDir}} - Project directory path`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := ControllerInput{
				Session:    args[0],
				AgentType:  agentType,
				PromptFile: promptFile,
				NoPrompt:   noPrompt,
			}
			return runController(cmd.Context(), opts)
		},
	}

	cmd.Flags().StringVar(&agentType, "agent-type", "cc", "Agent type: cc, cod, gmi, agy, cursor, windsurf|ws, aider, oc, or ollama")
	cmd.Flags().StringVar(&promptFile, "prompt", "", "Custom prompt file (supports template variables)")
	cmd.Flags().BoolVar(&noPrompt, "no-prompt", false, "Skip sending initial prompt")
	cmd.ValidArgsFunction = completeSessionArgs

	return cmd
}

func runController(ctx context.Context, opts ControllerInput) error {
	// Use kernel for JSON output mode
	if IsJSONOutput() {
		result, err := kernel.Run(ctx, "sessions.controller", opts)
		if err != nil {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return output.PrintJSON(result)
	}

	resp, err := buildControllerResponse(ctx, opts)
	if err != nil {
		return err
	}

	fmt.Printf("✓ Controller agent launched in session '%s'\n", resp.Session)
	fmt.Printf("  Pane: %d (%s)\n", resp.PaneIndex, resp.PaneID)
	fmt.Printf("  Agent type: %s\n", resp.AgentType)
	if resp.PromptUsed != "" {
		fmt.Printf("  Prompt: %s\n", resp.PromptUsed)
	}
	if resp.AgentCount > 0 {
		fmt.Printf("  Coordinating %d agent(s)\n", resp.AgentCount)
	}

	return nil
}

func buildControllerResponse(ctx context.Context, opts ControllerInput) (*ControllerResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	session := opts.Session

	if err := tmux.EnsureInstalled(); err != nil {
		return nil, err
	}

	{
		res, err := ResolveSession(session, nil)
		if err != nil {
			return nil, err
		}
		if res.Session == "" {
			return nil, fmt.Errorf("session is required")
		}
		session = res.Session
		opts.Session = res.Session
	}

	if !tmux.SessionExists(session) {
		return nil, fmt.Errorf("session '%s' not found", session)
	}

	// Get existing panes
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return nil, fmt.Errorf("getting panes: %w", err)
	}

	// Build agent list for prompt.
	agentList, agentCount := controllerAgentList(panes)

	// Determine agent type
	agentType := opts.AgentType
	if agentType == "" {
		agentType = "cc"
	}

	// Resolve agent type to full name
	var agentTypeFull string
	var agentCmdTemplate string
	var piPluginEnv map[string]string
	switch robot.ResolveAgentType(agentType) {
	case "claude":
		agentTypeFull = "claude"
		agentCmdTemplate = cfg.Agents.Claude
	case "codex":
		agentTypeFull = "codex"
		agentCmdTemplate = cfg.Agents.Codex
	case "gemini":
		agentTypeFull = "gemini"
		agentCmdTemplate = cfg.Agents.Gemini
	case "antigravity":
		agentTypeFull = "antigravity"
		agentCmdTemplate = cfg.Agents.Antigravity
	case "grok":
		agentTypeFull = "grok"
		agentCmdTemplate = cfg.Agents.Grok
		if strings.TrimSpace(agentCmdTemplate) == "" {
			agentCmdTemplate = config.Default().Agents.Grok
		}
	case "cursor":
		agentTypeFull = "cursor"
		agentCmdTemplate = cfg.Agents.Cursor
		if strings.TrimSpace(agentCmdTemplate) == "" {
			agentCmdTemplate = config.DefaultAgentTemplates().Cursor
		}
	case "windsurf", "ws":
		agentTypeFull = "windsurf"
		agentCmdTemplate = cfg.Agents.Windsurf
		if err := config.ValidateWindsurfTerminalHarness(agentCmdTemplate); err != nil {
			return nil, err
		}
	case "aider":
		agentTypeFull = "aider"
		agentCmdTemplate = cfg.Agents.Aider
	case "oc":
		agentTypeFull = "opencode"
		// Mirror the spawn/add dispatch fallback so model injection works on
		// restart too. See ntm#193.
		agentCmdTemplate = opencodeCommandOrDefault(cfg.Agents.Opencode)
	case "omp":
		agentTypeFull = "omp"
		agentCmdTemplate = config.OmpCommandOrDefault(cfg.Agents.Omp)
	case "pi":
		agentTypeFull = "pi"
		shipped := plugins.ShippedPiPlugin()
		agentCmdTemplate = shipped.Command
		piPluginEnv = shipped.Env
		if loaded, _ := plugins.LoadAgentPlugins(filepath.Join(selectedConfigDir(), "agents")); len(loaded) > 0 {
			for _, p := range loaded {
				if strings.EqualFold(strings.TrimSpace(p.Name), "pi") || strings.EqualFold(strings.TrimSpace(p.Alias), "pi") {
					agentCmdTemplate = p.Command
					piPluginEnv = p.Env
					break
				}
			}
		}
		if err := tmux.ValidateLaunchEnvironment(piPluginEnv); err != nil {
			return nil, fmt.Errorf("invalid pi plugin environment: %w", err)
		}
	case "ollama":
		agentTypeFull = "ollama"
		agentCmdTemplate = cfg.Agents.Ollama
	default:
		return nil, fmt.Errorf("unknown agent type: %s", agentType)
	}

	dir, err := resolveExplicitProjectDirForSessionContext(ctx, session)
	if err != nil {
		return nil, err
	}

	// Find or create the controller pane before rendering the command template
	// and provisioning Claude isolation so {{.PaneIndex}} reflects the actual
	// pane and Claude isolation never collides with agent slot 1.
	// Pane 1 is only a candidate slot: pane indices repeat per window and in a
	// spawned session pane 1 is usually a RUNNING agent. Reuse pane 1 only when
	// it is verifiably a plain shell pane in the session's first window;
	// otherwise create a fresh pane.
	var targetPaneID string
	var targetPaneIndex int
	reusable, pane1Found := controllerReusablePane(panes)
	if pane1Found {
		targetPaneID = reusable.ID
		targetPaneIndex = reusable.Index
	}

	createdPane := false
	launched := false
	defer func() {
		if createdPane && !launched && targetPaneID != "" {
			_ = tmux.KillPane(targetPaneID)
		}
	}()

	if !pane1Found {
		// Create a new pane which will become the controller pane
		newPaneID, err := tmux.SplitWindow(session, dir)
		if err != nil {
			return nil, fmt.Errorf("creating controller pane: %w", err)
		}
		createdPane = true
		targetPaneID = newPaneID

		// Get updated pane list to find the new pane's index
		updatedPanes, err := tmux.GetPanes(session)
		if err != nil {
			return nil, fmt.Errorf("getting updated panes: %w", err)
		}
		for _, p := range updatedPanes {
			if p.ID == newPaneID {
				targetPaneIndex = p.Index
				break
			}
		}
	}

	// Render the agent command template (fixes raw {{}} being sent to shell)
	vars := config.AgentTemplateVars{
		AgentType:   agentType,
		SessionName: session,
		PaneIndex:   targetPaneIndex,
		ProjectDir:  dir,
	}
	if agentTypeFull == "claude" {
		vars.ClaudeSettings = policy.ClaudeAgentLaunchSettings(cfg).Settings
	}
	agentCmd, err := config.GenerateAgentCommand(agentCmdTemplate, vars)
	if err != nil {
		return nil, fmt.Errorf("rendering agent command template: %w", err)
	}
	policy.LogClaudeHooksNotApplied("controller", agentCmd, vars.ClaudeSettings)
	launchSpec, err := captureAgentLaunchSpec(AgentType(tmux.AgentType(agentTypeFull).Canonical()), agentCmd, "", "", "", "", "", piPluginEnv)
	if err != nil {
		return nil, fmt.Errorf("capture controller launch settings: %w", err)
	}
	if len(piPluginEnv) > 0 {
		agentCmd = prependSpawnPaneEnv(agentCmd, piPluginEnv)
	}

	// Per-pane Claude credential isolation (GH#237, bd-4tz2d). Key controller
	// isolation under dedicated "controller" key so it never collides with
	// agent slot 1's isolated directory.
	if agentTypeFull == "claude" && cfg != nil && cfg.Agents.ClaudeIsolateCredentials {
		const controllerIsolationKey = "controller"
		launchSpec.ClaudeIsolationKey = controllerIsolationKey
		claudeEnv, isoErr := swarm.ProvisionClaudeIsolationForKey(cfg, dir, session, controllerIsolationKey)
		if isoErr != nil {
			return nil, fmt.Errorf("isolating credentials for claude controller pane: %w", isoErr)
		}
		agentCmd = claudeEnv.ApplyToCommand(agentCmd)
	}

	// Persist the controller provider separately from its mutable display title.
	title := tmux.FormatPaneName(session, "controller_"+agentTypeFull, 1, "")
	if err := tmux.SetPaneAgentIdentity(targetPaneID, title, tmux.AgentType(agentTypeFull)); err != nil {
		return nil, fmt.Errorf("setting controller pane identity: %w", err)
	}
	if err := tmux.SetPaneLaunchSpecContext(ctx, targetPaneID, launchSpec); err != nil {
		return nil, fmt.Errorf("record controller launch settings: %w", err)
	}

	// Launch the agent using agent-aware context-cancellable delivery.
	agentTypeEnum := tmux.AgentType(agentTypeFull)
	if err := tmux.SendKeysForAgentContext(ctx, targetPaneID, agentCmd, true, agentTypeEnum); err != nil {
		return nil, fmt.Errorf("launching agent: %w", err)
	}
	launched = true

	// Wait briefly for agent to start, honoring caller cancellation.
	timer := time.NewTimer(2 * time.Second)
	select {
	case <-ctx.Done():
		timer.Stop()
		return nil, ctx.Err()
	case <-timer.C:
	}

	// Prepare and send prompt (unless --no-prompt)
	promptUsed := ""
	if !opts.NoPrompt {
		promptContent, source, err := resolveControllerPrompt(opts, session, strings.Join(agentList, "\n"), dir)
		if err != nil {
			return nil, fmt.Errorf("resolving prompt: %w", err)
		}
		promptUsed = source

		// Send the prompt using agent-aware context-cancellable delivery.
		if err := tmux.SendKeysForAgentContext(ctx, targetPaneID, promptContent, true, agentTypeEnum); err != nil {
			return nil, fmt.Errorf("sending prompt: %w", err)
		}
	}

	return &ControllerResponse{
		RobotResponse:       robot.NewRobotResponse(true),
		TimestampedResponse: output.NewTimestamped(),
		Session:             session,
		PaneID:              targetPaneID,
		PaneIndex:           targetPaneIndex,
		AgentType:           agentTypeFull,
		PromptUsed:          promptUsed,
		AgentCount:          agentCount,
		AgentList:           strings.Join(agentList, "\n"),
	}, nil
}

// controllerReusablePane picks the pane the controller may take over: pane 1
// of the session's first window, and only when it is verifiably a plain shell
// pane. It refuses agent-typed panes and panes running anything but a bare
// shell — retitling a running agent's pane and typing the controller launch
// command into it would hijack that agent's identity and inject the command
// as a prompt.
func controllerReusablePane(panes []tmux.Pane) (tmux.Pane, bool) {
	lowestWindow := -1
	for _, p := range panes {
		if lowestWindow < 0 || p.WindowIndex < lowestWindow {
			lowestWindow = p.WindowIndex
		}
	}
	for _, p := range panes {
		if p.WindowIndex != lowestWindow || p.Index != 1 {
			continue
		}
		canonical := p.Type.Canonical()
		if (canonical == tmux.AgentUser || canonical == tmux.AgentUnknown || !canonical.IsValid()) && p.RunsBareShell() {
			return p, true
		}
		return tmux.Pane{}, false
	}
	return tmux.Pane{}, false
}

func controllerAgentList(panes []tmux.Pane) ([]string, int) {
	list := make([]string, 0, len(panes))
	count := 0
	for _, p := range panes {
		canonical := p.Type.Canonical()
		if _, supported := agentpkg.LookupHarness(canonical); supported {
			count++
			list = append(list, fmt.Sprintf("- Pane %d: %s", p.Index, canonical))
		}
	}
	return list, count
}

// resolveControllerPrompt resolves the controller prompt from file or default.
// Returns the prompt content, source description, and any error.
func resolveControllerPrompt(opts ControllerInput, session, agentList, projectDir string) (string, string, error) {
	data := struct {
		Session    string
		AgentList  string
		ProjectDir string
	}{
		Session:    session,
		AgentList:  agentList,
		ProjectDir: projectDir,
	}

	var promptTemplate string
	var source string

	if opts.PromptFile != "" {
		// Load from file with bounded 10MB cap.
		content, err := readBoundedPromptFile(opts.PromptFile, "prompt file")
		if err != nil {
			return "", "", fmt.Errorf("reading prompt file: %w", err)
		}
		promptTemplate = string(content)
		source = filepath.Base(opts.PromptFile)
	} else {
		// Use default
		promptTemplate = defaultControllerPrompt
		source = "default"
	}

	// Parse and execute template
	tmpl, err := template.New("prompt").Parse(promptTemplate)
	if err != nil {
		return "", "", fmt.Errorf("parsing prompt template: %w", err)
	}

	var buf strings.Builder
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", "", fmt.Errorf("executing prompt template: %w", err)
	}

	return buf.String(), source, nil
}
