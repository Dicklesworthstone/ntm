package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/hooks"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	sessionpkg "github.com/Dicklesworthstone/ntm/internal/session"
	"github.com/Dicklesworthstone/ntm/internal/spawnidentity"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/webhook"
	"github.com/Dicklesworthstone/ntm/internal/worktrees"
)

// AddOptions configures agent addition
type AddOptions struct {
	Session          string
	Agents           AgentSpecs
	PluginMap        map[string]plugins.AgentPlugin
	PersonaMap       map[string]*persona.Persona
	CassContextQuery string
	NoCassContext    bool
	Prompt           string

	// Outcome, when non-nil, receives what the add ACTUALLY did. A composed
	// caller (ntm scale) passes emitResult=false, so it sees neither the JSON
	// response nor the terminal warnings and would otherwise have to assume
	// every requested pane launched. That assumption is wrong whenever CAAM
	// seat selection refuses a pool (ntm#319): the add succeeds, having
	// launched fewer panes than asked for, and a caller that credits the
	// requested count reports a swarm that does not exist.
	Outcome *AddOutcome
}

// AddOutcome is the machine-readable summary of one add.
type AddOutcome struct {
	// Added is the number of panes that actually launched.
	Added int
	// SeatSkips lists the panes CAAM seat selection refused, with reasons.
	SeatSkips []output.SeatSkipResponse
	// Admission is the shared fleet decision, including a refusal before any
	// panes were added. Composed scale callers retain the same evidence.
	Admission *pressure.SpawnAdmission
	// AgentMail records the Agent Mail identity registration status for the
	// panes launched by this add (nil when registration was disabled or skipped).
	AgentMail *spawnidentity.AgentMailSpawnStatus
}

// promptSendFailure distinguishes a requested prompt delivery failure from
// unrelated lifecycle errors so JSON callers can make a reliable retry
// decision without parsing human-readable text.
type promptSendFailure struct {
	err error
}

func (e *promptSendFailure) Error() string {
	if e == nil || e.err == nil {
		return "prompt delivery failed"
	}
	return e.err.Error()
}

func (e *promptSendFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func newPromptSendFailure(err error) error {
	if err == nil {
		return nil
	}
	return &promptSendFailure{err: err}
}

type agentLifecycleFailureResponse struct {
	output.TimestampedResponse
	Success         bool     `json:"success"`
	Session         string   `json:"session,omitempty"`
	Error           string   `json:"error"`
	ErrorCode       string   `json:"error_code"`
	Code            string   `json:"code"`
	PartialMutation bool     `json:"partial_mutation"`
	SessionMayExist bool     `json:"session_may_exist"`
	AffectedPaneIDs []string `json:"affected_pane_ids"`
	// AffectedWorktreePaths is present when spawn provisioned one or more
	// isolated checkouts before a later lifecycle failure.
	AffectedWorktreePaths []string                 `json:"affected_worktree_paths,omitempty"`
	Admission             *pressure.SpawnAdmission `json:"admission,omitempty"`
}

func newAgentLifecycleFailureResponse(
	err error,
	session string,
	partialMutation, sessionMayExist bool,
	affectedPaneIDs []string,
	affectedWorktreePaths []string,
) agentLifecycleFailureResponse {
	code := robot.ErrCodeInternalError
	var admissionErr *robot.SpawnAdmissionError
	var admission *pressure.SpawnAdmission
	if errors.As(err, &admissionErr) {
		admission = admissionErr.Admission
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = robot.ErrCodeTimeout
	} else {
		var promptErr *promptSendFailure
		switch {
		case errors.As(err, &promptErr):
			code = robot.ErrCodePromptSendFailed
		case errors.Is(err, errCLIInvalidInput):
			code = robot.ErrCodeInvalidFlag
		case admissionErr != nil:
			code = admissionErr.ErrorCode
		}
	}
	normalizedPaneIDs := make([]string, 0, len(affectedPaneIDs))
	seenPaneIDs := make(map[string]struct{}, len(affectedPaneIDs))
	for _, paneID := range affectedPaneIDs {
		paneID = strings.TrimSpace(paneID)
		if paneID == "" {
			continue
		}
		if _, seen := seenPaneIDs[paneID]; seen {
			continue
		}
		seenPaneIDs[paneID] = struct{}{}
		normalizedPaneIDs = append(normalizedPaneIDs, paneID)
	}
	normalizedWorktreePaths := make([]string, 0, len(affectedWorktreePaths))
	seenWorktreePaths := make(map[string]struct{}, len(affectedWorktreePaths))
	for _, worktreePath := range affectedWorktreePaths {
		worktreePath = strings.TrimSpace(worktreePath)
		if worktreePath == "" {
			continue
		}
		if _, seen := seenWorktreePaths[worktreePath]; seen {
			continue
		}
		seenWorktreePaths[worktreePath] = struct{}{}
		normalizedWorktreePaths = append(normalizedWorktreePaths, worktreePath)
	}
	return agentLifecycleFailureResponse{
		TimestampedResponse:   output.NewTimestamped(),
		Success:               false,
		Session:               session,
		Error:                 err.Error(),
		ErrorCode:             code,
		Code:                  code,
		PartialMutation:       partialMutation,
		SessionMayExist:       sessionMayExist,
		AffectedPaneIDs:       normalizedPaneIDs,
		AffectedWorktreePaths: normalizedWorktreePaths,
		Admission:             admission,
	}
}

func prepareRequiredPersonaSystemPrompt(p *persona.Persona, projectDir string) (string, error) {
	return sessionpkg.PrepareRequiredPersonaSystemPrompt(p, projectDir)
}

// opencodeCommandOrDefault returns the configured [agents] oc launch command,
// falling back to config.DefaultOpencodeCommand (a model-aware template)
// when it is unset. Centralizing this keeps the spawn, add, restart, and
// session-resume dispatch paths in lockstep so a model override is honored and
// Agent Mail registration receives a non-empty model everywhere. See ntm#193.
func opencodeCommandOrDefault(configured string) string {
	if configured == "" {
		return config.DefaultOpencodeCommand
	}
	return configured
}

func resolveAddAgentCommandTemplate(agentType AgentType, pluginMap map[string]plugins.AgentPlugin, ollamaHost string) (string, map[string]string, error) {
	switch agentType {
	case AgentTypeClaude:
		return cfg.Agents.Claude, nil, nil
	case AgentTypeCodex:
		return cfg.Agents.Codex, nil, nil
	case AgentTypeGemini:
		return cfg.Agents.Gemini, nil, nil
	case AgentTypeAntigravity:
		return cfg.Agents.Antigravity, nil, nil
	case AgentTypeGrok:
		return cfg.Agents.Grok, nil, nil
	case AgentTypeOllama:
		if ollamaHost == "" {
			return cfg.Agents.Ollama, nil, nil
		}
		return cfg.Agents.Ollama, map[string]string{"OLLAMA_HOST": ollamaHost}, nil
	case AgentTypeCursor:
		return cfg.Agents.Cursor, nil, nil
	case AgentTypeWindsurf:
		configured := ""
		if cfg != nil {
			configured = cfg.Agents.Windsurf
		}
		if err := config.ValidateWindsurfTerminalHarness(configured); err != nil {
			return "", nil, markCLIInvalidInput(err)
		}
		return configured, nil, nil
	case AgentTypeAider:
		return cfg.Agents.Aider, nil, nil
	case AgentTypeOpencode:
		// Falls back to the model-aware default when [agents] oc is unset, so
		// `ntm spawn --oc=N` and `ntm add --oc=N` behave identically and a
		// model override is honored. See ntm#193.
		return opencodeCommandOrDefault(cfg.Agents.Opencode), nil, nil
	case AgentTypeOmp:
		return config.OmpCommandOrDefault(cfg.Agents.Omp), nil, nil
	case AgentTypePi:
		if p, ok := pluginMap[string(agentType)]; ok {
			return p.Command, p.Env, nil
		}
		return plugins.ShippedPiPlugin().Command, nil, nil
	default:
		if p, ok := pluginMap[string(agentType)]; ok {
			return p.Command, p.Env, nil
		}
		return "", nil, fmt.Errorf("unknown agent type: %s", agentType)
	}
}

// validateGrokPhaseOneAdd retains the last deliberate Grok Build add refusal
// after the GH#251 phase-2 flip: persona prompt injection (the Grok Build CLI
// has no system-prompt flag or env var). --prompt and CASS context now flow
// through the grok-aware readiness/composer/verify protocol.
func validateGrokPhaseOneAdd(opts AddOptions) error {
	for _, spec := range opts.Agents {
		if spec.Count <= 0 || spec.Type != AgentTypeGrok {
			continue
		}
		if profile, ok := opts.PersonaMap[spec.Model]; ok && profile != nil {
			return errors.New("Grok Build add does not support persona prompt injection: the Grok Build CLI has no system-prompt flag or env var")
		}
	}
	return nil
}

func newAddCmd() *cobra.Command {
	var agentSpecs AgentSpecs
	var personaSpecs PersonaSpecs
	var contextQuery string
	var noCassContext bool
	var contextLimit int
	var contextDays int
	var prompt string
	var label string

	cmd := &cobra.Command{
		Use:   "add <session-name>",
		Short: "Add more agents to an existing session",
		Long: `Add additional AI agents to an existing tmux session.

		You can specify agent counts and optional model variants:
	  ntm add myproject --cc=2           # Add 2 Claude agents (default model)
	  ntm add myproject --cc=1:opus      # Add 1 Claude Opus agent
	  ntm add myproject --cod=1 --gmi=1  # Add 1 Codex, 1 Gemini

		With --label, target a labeled session:
	  ntm add myproject --label frontend --cc=1  # Add to myproject--frontend

		Persona mode:
	  Use --persona to add agents with predefined roles and system prompts.
	  Built-in personas: architect, implementer, reviewer, tester, documenter
	  ntm add myproject --persona=reviewer  # Add 1 reviewer agent

		CASS Context Injection:
	  Automatically finds relevant past sessions and injects context into new agents.
	  Use --cass-context="query" to be specific.

		Agent count syntax: N or N:model where N is count and model is optional.
		Multiple flags of the same type accumulate.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateAgentSpecModelOverrides(agentSpecs, nil); err != nil {
				return err
			}
			sessionName := args[0]

			// Validate project name unconditionally: "--" is reserved for labels.
			if err := config.ValidateProjectName(sessionName); err != nil {
				return err
			}

			// Apply and validate optional label (bd-1933u)
			if label != "" {
				if err := config.ValidateLabel(label); err != nil {
					return fmt.Errorf("invalid label: %w", err)
				}
				sessionName = config.FormatSessionName(sessionName, label)
			}
			resolvedSessionName, dir, err := resolveWorkspaceAddSetupScope(cmd.Context(), sessionName)
			if err != nil {
				return err
			}
			sessionName = resolvedSessionName

			// Update CASS config from flags
			if contextLimit > 0 {
				cfg.CASS.Context.MaxSessions = contextLimit
			}
			if contextDays > 0 {
				cfg.CASS.Context.LookbackDays = contextDays
			}

			// Load plugins (re-load here to ensure latest state and to pass map)
			// Ideally we should share this logic or load once.
			pluginsDir := filepath.Join(selectedConfigDir(), "agents")
			loadedPlugins, _ := plugins.LoadAgentPluginsWithDefaults(pluginsDir)
			pluginMap := make(map[string]plugins.AgentPlugin)
			for _, p := range loadedPlugins {
				pluginMap[p.Name] = p
				if p.Alias != "" {
					pluginMap[p.Alias] = p
				}
			}

			// Handle personas (they contribute to agentSpecs)
			personaMap := make(map[string]*persona.Persona)
			if len(personaSpecs) > 0 {
				dir, _, err = sessionpkg.GrowthProject(cmd.Context(), dir, sessionName)
				if err != nil {
					return err
				}
				resolved, err := ResolvePersonas(personaSpecs, dir)
				if err != nil {
					return err
				}
				personaAgents := FlattenPersonas(resolved)

				// Add persona agents to agentSpecs with persona name as variant
				for _, pa := range personaAgents {
					agentSpecs = append(agentSpecs, AgentSpec{
						Type:  pa.AgentType,
						Count: 1,
						Model: pa.PersonaName, // Use persona name as variant
					})
				}
				for _, r := range resolved {
					personaMap[r.Persona.Name] = r.Persona
				}

				if !IsJSONOutput() {
					fmt.Printf("Resolved %d persona agent(s)\n", len(personaAgents))
				}
			}

			opts := AddOptions{
				Session:          sessionName,
				Agents:           agentSpecs,
				PluginMap:        pluginMap,
				PersonaMap:       personaMap,
				CassContextQuery: contextQuery,
				NoCassContext:    noCassContext,
				Prompt:           prompt,
			}

			return runAdd(cmd.Context(), opts)
		},
	}

	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeClaude, &agentSpecs), "cc", "Claude agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeCodex, &agentSpecs), "cod", "Codex agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeGemini, &agentSpecs), "gmi", "Gemini agents (N or N:model)")
	cmd.Flags().Var(newDeferredAgentSpecsValue(AgentTypeAntigravity, &agentSpecs), "agy", fmt.Sprintf("Antigravity (agy) agents (N; default model %s via [models] default_antigravity)", config.AntigravityRequiredModel))
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeGrok, &agentSpecs), "grok", "Grok Build agents (N or N:model[:effort])")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeOllama, &agentSpecs), "ollama", "Ollama agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeCursor, &agentSpecs), "cursor", "Cursor agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeWindsurf, &agentSpecs), "windsurf", "Windsurf agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeAider, &agentSpecs), "aider", "Aider agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeOpencode, &agentSpecs), "oc", "Opencode agents (N or N:model)")
	cmd.Flags().Var(NewAgentSpecsValue(AgentTypeOmp, &agentSpecs), "omp", "Oh My Pi (omp) agents (N or N:model[:effort]; effort maps to omp --thinking)")
	cmd.Flags().Var(&personaSpecs, "persona", "Persona-defined agents (name or name:count)")

	// Goal label for multi-session support (bd-1933u)
	cmd.Flags().StringVarP(&label, "label", "l", "", "Goal label for multi-session support (e.g., --label frontend targets session PROJECT--frontend)")

	// CASS context flags
	cmd.Flags().StringVar(&contextQuery, "cass-context", "", "Explicit context query for CASS")
	cmd.Flags().BoolVar(&noCassContext, "no-cass-context", false, "Disable CASS context injection")
	cmd.Flags().IntVar(&contextLimit, "cass-context-limit", 0, "Max past sessions to include")
	cmd.Flags().IntVar(&contextDays, "cass-context-days", 0, "Look back N days")
	cmd.Flags().StringVar(&prompt, "prompt", "", "Prompt to initialize agents with")

	// Register plugin flags
	pluginsDir := pluginAgentsDirForArgs(os.Args[1:])
	loadedPlugins, _ := plugins.LoadAgentPluginsWithDefaults(pluginsDir)
	for _, p := range loadedPlugins {
		registerPluginAgentFlags(cmd, p, &agentSpecs)
	}

	return cmd
}

func paneTitleTypeAndIndex(title string) (string, int, bool) {
	suffix := tmux.PaneTitleSuffix(title)
	if suffix == "" {
		return "", 0, false
	}
	if idx := strings.LastIndex(suffix, "["); idx >= 0 && strings.HasSuffix(suffix, "]") {
		suffix = suffix[:idx]
	}

	parts := strings.Split(suffix, "_")
	for i, part := range parts {
		num, err := strconv.Atoi(part)
		if err != nil || num <= 0 {
			continue
		}
		typeStr := strings.Join(parts[:i], "_")
		if typeStr == "" {
			return "", 0, false
		}
		if canonical := tmux.AgentType(typeStr).Canonical(); canonical.IsValid() {
			typeStr = string(canonical)
		}
		return typeStr, num, true
	}

	return "", 0, false
}

func runAdd(ctx context.Context, opts AddOptions) error {
	return executeAdd(ctx, opts, true)
}

// addAdmissionCounts counts before Flatten allocates one entry per agent. Large
// rejected requests must reach admission without first allocating that fleet.
func addAdmissionCounts(specs AgentSpecs) (map[string]int, int, error) {
	counts := make(map[string]int)
	total, maxCount := 0, int(^uint(0)>>1)
	for _, spec := range specs {
		if spec.Count < 0 || spec.Count > maxCount-total {
			return nil, 0, markCLIInvalidInput(errors.New("requested agent count exceeds supported pane capacity or is negative"))
		}
		if spec.Count == 0 {
			continue
		}
		total += spec.Count
		counts[string(spec.Type)] += spec.Count
	}
	return counts, total, nil
}

// executeAdd performs the add workflow. Composing commands such as scale pass
// emitResult=false so the outer command remains the sole owner of terminal
// JSON output while add still returns the underlying execution error.
func executeAdd(ctx context.Context, opts AddOptions, emitResult bool) error {
	if opts.Outcome != nil {
		*opts.Outcome = AddOutcome{}
	}
	session := opts.Session
	sessionMayExist := false
	partialMutation := false
	affectedPaneIDs := []string{}
	var affectedWorktrees []string
	// Install the terminal-output policy before any validation so a direct JSON
	// invocation cannot fail without an envelope, while composed callers still
	// receive the underlying error without nested output.
	outputError := func(err error) error {
		if IsJSONOutput() && emitResult {
			response := newAgentLifecycleFailureResponse(
				err, session, partialMutation, sessionMayExist, affectedPaneIDs, affectedWorktrees,
			)
			if encodeErr := output.PrintJSON(response); encodeErr != nil {
				return errors.Join(fmt.Errorf("encode add error response: %w", encodeErr), err)
			}
			return errors.Join(jsonFailureExit(), err)
		}
		return err
	}
	if ctx == nil {
		return outputError(errors.New("add requires a command context"))
	}
	if err := ctx.Err(); err != nil {
		return outputError(fmt.Errorf("add canceled: %w", err))
	}
	requestedCounts, totalAgents, err := addAdmissionCounts(opts.Agents)
	if err != nil {
		return outputError(err)
	}
	if err := validateAgentSpecModelOverrides(opts.Agents, opts.PersonaMap); err != nil {
		return outputError(err)
	}
	if err := validateGrokPhaseOneAdd(opts); err != nil {
		return outputError(err)
	}
	// Check compact specs before hooks, without expanding rejected fleets.
	caamCompatibilityCandidates := make([]caamSeatCandidate, 0, len(opts.Agents))
	for i, spec := range opts.Agents {
		if spec.Count == 0 {
			continue
		}
		_, pinned := opts.PersonaMap[spec.Model]
		caamCompatibilityCandidates = append(caamCompatibilityCandidates, caamSeatCandidate{Index: i, Type: spec.Type, Pinned: pinned})
	}
	if err := validateCAAMSeatCompatibility(cfg, caamCompatibilityCandidates); err != nil {
		return outputError(markCLIInvalidInput(err))
	}
	for _, spec := range opts.Agents {
		if spec.Count > 0 && spec.Type == AgentTypeWindsurf {
			configured := ""
			if cfg != nil {
				configured = cfg.Agents.Windsurf
			}
			if err := config.ValidateWindsurfTerminalHarness(configured); err != nil {
				return outputError(markCLIInvalidInput(err))
			}
		}
	}

	if err := tmux.EnsureInstalled(); err != nil {
		return outputError(err)
	}

	resolvedSession, err := resolveAddSession(ctx, session)
	if err != nil {
		return outputError(err)
	}
	session = resolvedSession
	opts.Session = session

	exists, err := tmux.SessionExistsContext(ctx, session)
	if err != nil {
		return outputError(fmt.Errorf("checking session %q before add: %w", session, err))
	}
	if !exists {
		return outputError(fmt.Errorf("session '%s' does not exist (use 'ntm spawn' to create)", session))
	}
	sessionMayExist = true

	if totalAgents == 0 {
		return outputError(fmt.Errorf("no agents specified"))
	}

	dir, err := resolveWorkspaceProjectDirForExplicitSession(ctx, session)
	if err != nil {
		return outputError(err)
	}
	dir, isolated, err := sessionpkg.GrowthProject(ctx, dir, session)
	if err != nil {
		return outputError(err)
	}

	// Enable project webhooks (if configured) so add lifecycle events can fan out.
	// Best-effort: failures should not block add.
	if cfg != nil {
		redactCfg := cfg.Redaction.ToRedactionLibConfig()
		bridge, err := webhook.StartBridgeFromProjectConfig(dir, session, events.DefaultBus, &redactCfg)
		if err != nil {
			slog.Default().Debug("webhook bridge init failed", "session", session, "error", err)
		} else if bridge != nil {
			defer bridge.Close()
		}
	}

	// Initialize hook executor
	emitHuman := emitResult && !IsJSONOutput()
	hookExec, err := hooks.NewExecutorFromMainConfig(cfgFile)
	if err != nil {
		if emitHuman {
			fmt.Printf("⚠ Warning: could not load hooks config: %v\n", err)
		}
		hookExec = hooks.NewExecutor(nil)
	}

	hookCtx := hooks.ExecutionContext{
		SessionName: session,
		ProjectDir:  dir,
	}

	// Run pre-add hooks
	if hookExec.HasHooksForEvent(hooks.EventPreAdd) {
		if emitHuman {
			fmt.Println("Running pre-add hooks...")
		}
		results, err := hookExec.RunHooksForEvent(ctx, hooks.EventPreAdd, hookCtx)
		if err != nil {
			return outputError(fmt.Errorf("pre-add hooks failed: %w", err))
		}
		if hooks.AnyFailed(results) {
			slog.Warn("pre-add hook failed with continue_on_error=true", "session", session, "error", hooks.AllErrors(results))
		}
	}

	// Evaluate after pre-add hooks, which may themselves launch work, but
	// before checkpointing, per-agent expansion, index selection or splitting.
	// Retain the SAME fence as robot/HTTP spawning through the entire add loop,
	// including its prompt/readiness work. No per-agent release can authorize
	// two requests to spend the same remaining slots.
	releaseAdmission, admission, err := robot.BeginAgentAddition(ctx, session, requestedCounts, cfg)
	if opts.Outcome != nil {
		opts.Outcome.Admission = admission
	}
	if err != nil {
		return outputError(err)
	}
	defer releaseAdmission()

	if emitHuman {
		fmt.Printf("Adding %d agent(s) to session '%s'...\n", totalAgents, session)
	}

	// Auto-checkpoint before adding many agents
	if cfg.Checkpoints.Enabled && cfg.Checkpoints.BeforeAddAgents > 0 && totalAgents >= cfg.Checkpoints.BeforeAddAgents {
		if emitHuman {
			fmt.Println("Creating auto-checkpoint before adding agents...")
		}
		autoCP := checkpoint.NewAutoCheckpointer()
		cp, err := autoCP.Create(checkpoint.AutoCheckpointOptions{
			SessionName:     session,
			Reason:          checkpoint.ReasonAddAgents,
			Description:     fmt.Sprintf("before adding %d agents", totalAgents),
			ScrollbackLines: cfg.Checkpoints.ScrollbackLines,
			IncludeGit:      cfg.Checkpoints.IncludeGit,
			MaxCheckpoints:  cfg.Checkpoints.MaxAutoCheckpoints,
		})
		if err != nil {
			// Log warning but continue - auto-checkpoint is best-effort
			if emitHuman {
				fmt.Printf("⚠ Auto-checkpoint failed: %v\n", err)
			}
		} else if emitHuman {
			fmt.Printf("✓ Auto-checkpoint created: %s\n", cp.ID)
		}
	}

	// Track newly added panes for JSON output
	var newPanes []output.PaneResponse
	// Track newly added agents so they can be registered with Agent Mail after
	// the launch loop, exactly like spawn does (#240). Without this, panes
	// added to a live session never got an Agent Mail identity, so they could
	// not send or receive mail and `ntm lock` had no identity to attribute.
	var addedAgents []spawnidentity.Agent

	// Get existing panes to determine next indices
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		return outputError(err)
	}

	// Next indices come from the live topology AND the persisted registry: a
	// live pane whose title no longer parses (the agent or the user retitled
	// it) still occupies its slot, so its registry title must count, or the
	// slot is re-issued and the new pane inherits a running agent's Agent Mail
	// identity (ntm#256). The registry read is a plain file load and never
	// contacts Agent Mail; a missing registry simply contributes nothing.
	addRegistry, _ := agentmail.LoadSessionAgentRegistry(session, dir)
	maxIndices := nextPaneIndices(panes, addRegistry)

	// Resolve CASS context if enabled
	var cassContext string
	if !opts.NoCassContext && cfg.CASS.Context.Enabled {
		query := opts.CassContextQuery
		if query == "" {
			query = opts.Prompt // Use prompt if available
		}
		// Unlike spawn, we don't have a RecipeName fallback for context here easily
		// unless we assume context from session name? No, that's risky.

		if query != "" {
			cassResult, err := ResolveCassContextWithContext(ctx, query, dir)
			if err == nil {
				cassContext = cassResult
			}
		}
	}

	promptObserver := newSpawnSessionObserver()
	promptDispatcher := newCanonicalSpawnPromptDispatcher(session, promptObserver)
	dispatchAddedAgentPrompt := func(paneID, message string) error {
		if err := waitForSpawnPaneReady(
			ctx, session, paneID, spawnPromptReadyTimeout, spawnReadyPollInterval, promptObserver,
		); err != nil {
			return fmt.Errorf("waiting for added pane %s readiness: %w", paneID, err)
		}
		_, err := promptDispatcher.Dispatch(ctx, paneID, message)
		return err
	}

	// Add agents
	flatAgents := opts.Agents.Flatten()
	ccCount, codCount, gmiCount, agyCount, grokCount, ollamaCount, cursorCount, windsurfCount, aiderCount, opencodeCount, ompCount, piCount := 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0
	var rateLimitTracker *ratelimit.RateLimitTracker
	openAICooldownWaited := false
	ollamaHost := ""
	needsCodexTracker := false
	needsOllamaHost := false

	for _, agent := range flatAgents {
		switch agent.Type {
		case AgentTypeCodex:
			needsCodexTracker = true
		case AgentTypeOllama:
			needsOllamaHost = true
		}
	}

	if needsCodexTracker {
		rateLimitTracker = ratelimit.NewRateLimitTracker(dir)
		if err := rateLimitTracker.LoadFromDir(dir); err != nil && emitHuman {
			output.PrintWarningf("Failed to load rate limit history: %v", err)
		}
	}

	if needsOllamaHost {
		ollamaHost = resolveOllamaHost("")
	}

	// CAAM seat selection (ntm#319). Resolved BEFORE the first pane is split
	// so a pane whose seat cannot be determined is never created at all —
	// skipping after the split would leave an empty pane behind. Off by
	// default; a pinned pane is not offered to the planner, so its pin stands.
	seatCandidates := make([]caamSeatCandidate, 0, len(flatAgents))
	for i, agent := range flatAgents {
		_, pinned := opts.PersonaMap[agent.Model]
		seatCandidates = append(seatCandidates, caamSeatCandidate{
			Index:  i,
			Type:   agent.Type,
			Pinned: pinned,
		})
	}
	seatPlan := planCAAMSeats(ctx, cfg, dir, seatCandidates)
	var seatSkips []output.SeatSkipResponse

	var manager *worktrees.WorktreeManager
	var occupiedBranches map[string]bool
	if isolated {
		manager, err = sessionpkg.PreflightSpawnWorktrees(ctx, dir, session, nil)
		if err != nil {
			return outputError(err)
		}
		occupiedBranches, err = manager.AgentBranchNames(ctx)
		if err != nil {
			return outputError(err)
		}
	}

	// Get pane initialization delay from config (same as spawn command)
	paneInitDelay := time.Duration(cfg.Tmux.PaneInitDelayMs) * time.Millisecond
	if flag.Lookup("test.v") != nil {
		// Under `go test`, avoid the full init delay but keep a small floor
		const testPaneInitDelay = 50 * time.Millisecond
		if paneInitDelay > testPaneInitDelay {
			paneInitDelay = testPaneInitDelay
		}
	}

	for agentIdx, agent := range flatAgents {
		agentTypeStr := string(agent.Type)
		if err := ctx.Err(); err != nil {
			return outputError(fmt.Errorf("add canceled before creating %s pane: %w", agentTypeStr, err))
		}

		// Seat selection refused this pane's pool. Skip the pane — do NOT
		// create it and do NOT fall through to a static template pin — and
		// keep placing its siblings, which may be on a provider that answered.
		if reason, skipped := seatPlan.SkipReason(agentIdx); skipped {
			decision, _ := seatPlan.For(agentIdx)
			seatSkips = append(seatSkips, output.SeatSkipResponse{
				AgentType: agentTypeStr,
				Provider:  decision.Provider,
				Reason:    reason,
			})
			if emitHuman {
				output.PrintWarningf("%s", caamSeatSkipMessage(agent.Type, reason))
			}
			continue
		}

		num := maxIndices[agentTypeStr] + 1
		launchDir := dir
		var worktreePlan *sessionpkg.SpawnWorktreePlan
		var worktreeName string
		if isolated {
			num, worktreeName = sessionpkg.NextWorktreeAgent(agentTypeStr, maxIndices[agentTypeStr], occupiedBranches)
			var created []string
			worktreePlan, created, err = sessionpkg.ProvisionSpawnWorktrees(ctx, manager, []string{worktreeName})
			if len(created) > 0 {
				partialMutation = true
				affectedWorktrees = append(affectedWorktrees, created...)
			}
			if err != nil {
				return outputError(err)
			}
			if len(created) != 1 {
				return outputError(fmt.Errorf("worktree for %s already exists; retry add to select a free checkout", worktreeName))
			}
			occupiedBranches[worktreeName] = true
			launchDir = created[0]
		}
		maxIndices[agentTypeStr] = num
		paneID, err := tmux.SplitWindowContext(ctx, session, launchDir)
		if paneID != "" {
			partialMutation = true
			affectedPaneIDs = append(affectedPaneIDs, paneID)
		}
		if err != nil {
			return outputError(fmt.Errorf("creating pane: %w", err))
		}

		// Wait for pane to initialize before sending commands (fixes #37)
		if paneInitDelay > 0 {
			if err := waitContextDelay(ctx, paneInitDelay); err != nil {
				return outputError(fmt.Errorf("added pane initialization canceled: %w", err))
			}
		}

		title := tmux.FormatPaneName(session, agentTypeStr, num, agent.Model)
		if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, title, tmux.AgentType(agent.Type)); err != nil {
			return outputError(fmt.Errorf("setting pane identity: %w", err))
		}

		// Generate command
		agentCmd, envVars, err := resolveAddAgentCommandTemplate(agent.Type, opts.PluginMap, ollamaHost)
		if err != nil {
			return outputError(err)
		}

		switch agent.Type {
		case AgentTypeClaude:
			ccCount++
		case AgentTypeCodex:
			codCount++
		case AgentTypeGemini:
			gmiCount++
		case AgentTypeAntigravity:
			agyCount++
		case AgentTypeGrok:
			grokCount++
		case AgentTypeOllama:
			ollamaCount++
		case AgentTypeCursor:
			cursorCount++
		case AgentTypeWindsurf:
			windsurfCount++
		case AgentTypeAider:
			aiderCount++
		case AgentTypeOpencode:
			opencodeCount++
		case AgentTypeOmp:
			ompCount++
		case AgentTypePi:
			piCount++
		}

		// Claude Code reads hooks only from settings: the safety policy, dcg
		// and rch hooks ride on the launch command as --settings.
		var claudeLaunch policy.ClaudeAgentLaunch
		if agent.Type == AgentTypeClaude {
			claudeLaunch = policy.ClaudeAgentLaunchSettings(cfg)
			if emitHuman {
				for _, warning := range claudeLaunch.Warnings {
					output.PrintWarningf("Agent %d: %s", num, warning)
				}
			}
		}

		// Resolve model alias to full model name (falling back to the plugin's
		// declared default for bare plugin specs — see resolveAgentModel).
		resolvedModel := resolveAgentModel(agent.Type, agent.Model, opts.PluginMap)
		modelRequested := strings.TrimSpace(agent.Model) != ""
		// Reasoning effort comes from the direct spec (`--cc=N:model:effort`)
		// parsed onto the FlatAgent, and is overridden by the persona below when
		// one is attached — mirroring spawn.go's threading. Without this the
		// Claude template's `{{if .ReasoningEffort}} --effort ...{{end}}` clause
		// rendered nothing and an added pane silently launched at the CLI
		// default (ntm#195; same class as the spawn fix from ntm#188).
		resolvedReasoningEffort := agent.ReasoningEffort

		// Check if this is a persona agent and prepare system prompt
		var systemPromptFile string
		var personaName string
		if opts.PersonaMap != nil {
			if p, ok := opts.PersonaMap[agent.Model]; ok {
				personaName = p.Name
				modelRequested = strings.TrimSpace(p.Model) != ""
				if strings.TrimSpace(p.ReasoningEffort) != "" {
					resolvedReasoningEffort = p.ReasoningEffort
				}
				// Prepare system prompt file
				promptFile, err := prepareRequiredPersonaSystemPrompt(p, dir)
				if err != nil {
					return outputError(fmt.Errorf(
						"preparing system prompt for persona %s after creating pane %s: %w; the pane still exists",
						p.Name, paneID, err,
					))
				}
				systemPromptFile = promptFile
				// For persona agents, resolve the model from the persona config
				resolvedModel = resolveAgentModel(agent.Type, p.Model, opts.PluginMap)
			}
		}

		// No persona pin: take the seat CAAM ranked for this provider
		// (ntm#319). Only reached when seat_selection is on — a pinned pane
		// never gets here, because the planner records no decision for it.
		if personaName == "" {
			if seat, ok := seatPlan.Seat(agentIdx); ok {
				personaName = seat.Persona
				if p := seat.Registered; p != nil {
					if model, ok := caamSeatModelOverride(p, modelRequested); ok {
						modelRequested = true
						resolvedModel = resolveAgentModel(agent.Type, model, opts.PluginMap)
					}
					if strings.TrimSpace(p.ReasoningEffort) != "" {
						resolvedReasoningEffort = p.ReasoningEffort
					}
					promptFile, err := prepareRequiredPersonaSystemPrompt(p, dir)
					if err != nil {
						return outputError(fmt.Errorf(
							"preparing system prompt for CAAM-selected seat persona %s after creating pane %s: %w; the pane still exists",
							p.Name, paneID, err,
						))
					}
					systemPromptFile = promptFile
				} else if seat.TypeMismatch && emitHuman {
					output.PrintWarningf("%s", caamSeatTypeMismatchMessage(agent.Type, seat.Persona))
				}
			}
		}

		finalCmd, err := config.GenerateAgentCommand(agentCmd, config.AgentTemplateVars{
			Model:            resolvedModel,
			ModelAlias:       agent.Model,
			ModelRequested:   modelRequested,
			SessionName:      session,
			PaneIndex:        num,
			AgentType:        agentTypeStr,
			ProjectDir:       dir,
			SystemPromptFile: systemPromptFile,
			PersonaName:      personaName,
			ReasoningEffort:  resolvedReasoningEffort,
			ClaudeSettings:   claudeLaunch.Settings,
		})
		if err != nil {
			return outputError(fmt.Errorf("generating command for %s agent: %w", agent.Type, err))
		}
		if agentsession.ResumeProvider(agentTypeStr) == "pi" {
			finalCmd = agentsession.PinPiLaunchSession(finalCmd)
		}
		if warning := policy.LogClaudeHooksNotApplied("add", finalCmd, claudeLaunch.Settings); warning != "" {
			if emitHuman {
				output.PrintWarningf("Agent %d: %s", num, warning)
			}
		} else if len(claudeLaunch.Sources) > 0 && emitHuman {
			output.PrintInfof("Claude hooks configured for agent %d (%s)", num, strings.Join(claudeLaunch.Sources, ", "))
		}
		launchSpec, err := captureAgentLaunchSpec(agent.Type, finalCmd, resolvedModel, agent.Model, personaName, resolvedReasoningEffort, systemPromptFile, envVars)
		if err != nil {
			return outputError(fmt.Errorf("capturing %s launch specification: %w", agent.Type, err))
		}
		if seat, selected := seatPlan.Seat(agentIdx); selected {
			launchSpec.CAAMProfile = seat.Profile
		}
		if isolated {
			var injected bool
			envVars, injected = sessionpkg.ApplyWorktreeAgentMailProjectEnv(envVars, nil, dir)
			if injected {
				launchSpec.AgentMailProject = dir
			}
		}

		// Persist only the environment-free launch command. Credential
		// isolation and plugin environment are applied below for the live
		// process, but are deliberately excluded from restart metadata.
		manifestAgentCmd, err := tmux.SanitizePaneCommand(finalCmd)
		if err != nil {
			return outputError(fmt.Errorf("invalid %s resilience command: %w", agent.Type, err))
		}
		launchBinding := resilience.CaptureLaunchBinding(agentTypeStr)
		if seat, selected := seatPlan.Seat(agentIdx); selected {
			launchBinding = &resilience.LaunchBinding{Provider: agentTypeStr, Launcher: "caam", Identifier: seat.Profile}
		}

		// Per-pane Claude credential isolation (GH#237). A pane added to an
		// existing swarm joins the same subscription as the panes already in
		// it, so skipping isolation here would put the whole session back into
		// the refresh-token race that spawn set it up to avoid.
		//
		// Applied BEFORE the plugin vars so its assignments end up rightmost,
		// closest to the command: the shell keeps the LAST of two assignments
		// to the same name, so leftmost loses.
		if agent.Type == AgentTypeClaude {
			if launchSpec.ClaudeIsolateCredentials {
				launchSpec.ClaudeIsolationKey = strconv.Itoa(num)
			}
			claudeEnv, err := swarm.ProvisionClaudeIsolation(cfg, dir, session, num)
			if err != nil {
				return outputError(fmt.Errorf("isolating credentials for claude pane %d: %w", num, err))
			}
			finalCmd = claudeEnv.ApplyToCommand(finalCmd)
		}

		// Apply plugin env vars
		if len(envVars) > 0 {
			var envPrefix string
			for k, v := range envVars {
				envPrefix += fmt.Sprintf("%s=%s ", k, tmux.ShellQuote(v))
			}
			finalCmd = envPrefix + finalCmd
		}
		if seat, selected := seatPlan.Seat(agentIdx); selected {
			finalCmd, err = seat.LaunchCommand(cfg.Integrations.CAAM.BinaryPath, finalCmd)
			if err != nil {
				return outputError(fmt.Errorf("binding %s agent to selected CAAM account: %w", agent.Type, err))
			}
		}

		safeCmd, err := tmux.SanitizePaneCommand(finalCmd)
		if err != nil {
			return outputError(fmt.Errorf("invalid agent command: %w", err))
		}

		if agent.Type == AgentTypeCodex {
			var cooldown time.Duration
			cooldown, openAICooldownWaited = codexCooldownRemaining(rateLimitTracker, openAICooldownWaited)
			if cooldown > 0 {
				if emitHuman {
					output.PrintWarningf("Codex cooldown active; waiting %s before launching", ratelimit.FormatDelay(cooldown))
				}
				if err := waitContextDelay(ctx, cooldown); err != nil {
					return outputError(fmt.Errorf("codex cooldown canceled before added-agent launch: %w", err))
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return outputError(fmt.Errorf("add canceled before launching agent: %w", err))
		}

		if isolated {
			launchDir, err = worktreePlan.ResolveLaunchDir(ctx, worktreeName)
			if err != nil {
				return outputError(err)
			}
		}
		cmd, err := tmux.BuildPaneCommand(launchDir, safeCmd)
		if err != nil {
			return outputError(fmt.Errorf("building agent command: %w", err))
		}
		if err := tmux.SetPaneLaunchSpecContext(ctx, paneID, launchSpec); err != nil {
			return outputError(fmt.Errorf("recording launch specification for %s agent in pane %s: %w; the pane still exists", agent.Type, paneID, err))
		}

		if err := tmux.SendKeysContext(ctx, paneID, cmd, true); err != nil {
			launchErr := fmt.Errorf("launching agent in pane %s: %w; the pane still exists", paneID, err)
			if personaName != "" {
				launchErr = newPromptSendFailure(fmt.Errorf("sending persona %s launch prompt: %w", personaName, launchErr))
			}
			return outputError(launchErr)
		}
		// Wait until the agent CLI actually replaced the shell in the pane, for
		// every agent type, exactly as spawn does. Everything after this reads
		// the pane's foreground process: the Agent Mail badge reconciliation in
		// registerSpawnedAgents (which recorded a still-starting agent as
		// "exited", ntm#358), prompt/context delivery, and any `ntm send` issued
		// as soon as add returns (PANE_AGENT_DEAD). The stability requirement
		// also turns a CLI that exits at once into a failed add.
		if _, err := tmux.WaitForPaneProcessStartContext(ctx, session, paneID); err != nil {
			return outputError(fmt.Errorf(
				"launching %s agent in pane %s did not start a stable process: %w",
				agent.Type, paneID, err,
			))
		}
		if err := resilience.UpsertAgentConfig(session, dir, resilience.AgentConfig{
			PaneID:        paneID,
			PaneIndex:     num,
			Type:          agentTypeStr,
			Model:         agent.Model,
			Command:       manifestAgentCmd,
			LaunchBinding: launchBinding,
		}); err != nil {
			return outputError(fmt.Errorf(
				"persisting restart metadata for pane %s: %w; the pane and launched agent still exist",
				paneID, err,
			))
		}
		if rateLimitTracker != nil && agent.Type == AgentTypeCodex {
			rateLimitTracker.RecordSuccess("openai")
			if err := rateLimitTracker.SaveToDir(dir); err != nil && emitHuman {
				output.PrintWarningf("Failed to persist rate limit history: %v", err)
			}
		}

		// Gemini post-spawn setup: auto-select Pro model (shared ORI spawn engine)
		if agent.Type == AgentTypeGemini && cfg.GeminiSetup.AutoSelectProModel {
			if err := sessionpkg.RunGeminiPostSpawnSetup(ctx, cfg, paneID); err != nil {
				if emitHuman {
					fmt.Printf("⚠ Warning: Gemini Pro model setup failed: %v\n", err)
					fmt.Printf("  (Agent is running with default model. To disable auto-setup: set gemini_setup.auto_select_pro_model = false in config)\n")
				}
				// Don't fail spawn
			} else if emitHuman && cfg.GeminiSetup.Verbose {
				fmt.Printf("✓ Gemini %d configured for Pro model\n", num)
			}
		}

		// Inject CASS context if available
		if cassContext != "" {
			// Wait a bit for agent to start
			if err := waitContextDelay(ctx, 500*time.Millisecond); err != nil {
				return outputError(fmt.Errorf("CASS context injection canceled: %w", err))
			}
			if err := dispatchAddedAgentPrompt(paneID, cassContext); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return outputError(fmt.Errorf("CASS context injection canceled: %w", ctxErr))
				}
				if emitHuman {
					fmt.Printf("⚠ Warning: failed to inject context: %v\n", err)
				}
			}
		}

		// Inject user prompt if provided
		if opts.Prompt != "" {
			if err := waitContextDelay(ctx, 200*time.Millisecond); err != nil {
				return outputError(fmt.Errorf("added-agent prompt canceled: %w", err))
			}
			if err := dispatchAddedAgentPrompt(paneID, opts.Prompt); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return outputError(fmt.Errorf("added-agent prompt canceled: %w", ctxErr))
				}
				return outputError(newPromptSendFailure(fmt.Errorf(
					"sending explicit prompt to added pane %s: %w; the pane and launched agent still exist",
					paneID, err,
				)))
			}
			// Account the delivered prompt bytes: analytics chars_sent must
			// cover every send surface, including the added-pane prompt
			// (bd-ws7-docs-ux-truth-tqh3l.4).
			events.EmitPromptSend(session, 1, len(opts.Prompt), "", agentTypeStr, false)
		}

		// Emit agent_add event. `ntm add` registrations use the dedicated
		// agent_add type (NOT agent_spawn, which analytics deliberately skips
		// because spawn-created agents are already counted by the
		// session_create provider counts) so added agents are counted exactly
		// once (bd-ws7-docs-ux-truth-tqh3l.4).
		events.Emit(events.EventAgentAdd, session, events.AgentSpawnData{
			AgentType: agentTypeStr,
			Model:     resolvedModel,
			Variant:   agent.Model,
			PaneIndex: num,
		})

		events.DefaultEmitter().Emit(events.NewWebhookEvent(
			events.WebhookAgentStarted,
			session,
			paneID,
			agentTypeStr,
			fmt.Sprintf("Agent started (%s)", agentTypeStr),
			map[string]string{
				"project_dir":    dir,
				"pane_index":     fmt.Sprintf("%d", num),
				"pane_title":     title,
				"model":          agent.Model,
				"resolved_model": resolvedModel,
			},
		))

		// Track for JSON output
		newPanes = append(newPanes, output.PaneResponse{
			PaneID:  paneID,
			Title:   title,
			Type:    agentTypeStr,
			Variant: agent.Model,
			Command: cmd,
		})

		// Track for Agent Mail registration (#240)
		paneDir := ""
		if isolated {
			paneDir = launchDir
		}
		addedAgents = append(addedAgents, spawnidentity.Agent{
			PaneDir:       paneDir,
			PaneIndex:     num,
			PaneID:        paneID,
			PaneTitle:     title,
			AgentType:     agentTypeStr,
			Model:         agent.Model,
			ResolvedModel: resolvedModel,
		})
	}

	// No future launch remains. Registration and post-add hooks must not hold
	// capacity ownership; the deferred call still covers every early return.
	releaseAdmission()

	// Panes that seat selection refused were never created, so the requested
	// count is no longer the added count. Report what actually launched
	// (ntm#319) — a partially-placed add that claims the full number would
	// hide the very refusal the feature exists to make loud. Counted from the
	// panes that exist rather than by subtraction, so the number cannot drift
	// from reality. Guarded so a run with no skips is untouched.
	if len(seatSkips) > 0 {
		totalAgents = len(newPanes)
	}
	if opts.Outcome != nil {
		opts.Outcome.Added = totalAgents
		opts.Outcome.SeatSkips = seatSkips
	}

	// Register the newly added agents with Agent Mail so panes added to a live
	// session get identities and inboxes just like spawned ones (#240). The
	// helper self-guards on a disabled config or an unreachable server, and it
	// merges into the session's existing registry rather than replacing it, so
	// identities created by the original spawn are preserved.
	var agentMailStatus *spawnidentity.AgentMailSpawnStatus
	if len(addedAgents) > 0 {
		// Session-level identity first, mirroring spawn (bd-vb7s3): idempotent
		// (reuses a previously registered coordinator identity) and best-effort,
		// so it repairs sessions whose spawn ran before Agent Mail was enabled.
		registerSessionAgent(ctx, session, dir)
		agentMailStatus = registerSpawnedAgents(ctx, dir, session, addedAgents)
	}
	if opts.Outcome != nil {
		opts.Outcome.AgentMail = agentMailStatus
	}

	// Run post-add hooks
	if hookExec.HasHooksForEvent(hooks.EventPostAdd) {
		if emitHuman {
			fmt.Println("Running post-add hooks...")
		}
		if results, hookErr := hookExec.RunHooksForEvent(ctx, hooks.EventPostAdd, hookCtx); hookErr != nil {
			slog.Warn("post-add hook failed", "session", session, "error", hookErr)
		} else if hooks.AnyFailed(results) {
			slog.Warn("post-add hook returned non-zero exit", "session", session, "error", hooks.AllErrors(results))
		}
	}

	if !emitResult {
		return nil
	}

	// JSON output mode
	if IsJSONOutput() {
		livePanes, err := tmux.GetPanesContext(ctx, session)
		if err != nil {
			return outputError(fmt.Errorf("refreshing added panes for JSON output: %w", err))
		}
		liveByID := make(map[string]tmux.Pane, len(livePanes))
		for _, pane := range livePanes {
			liveByID[pane.ID] = pane
		}
		for i := range newPanes {
			pane, ok := liveByID[newPanes[i].PaneID]
			if !ok {
				return outputError(fmt.Errorf("added pane %s disappeared before JSON output", newPanes[i].PaneID))
			}
			command := newPanes[i].Command
			variant := newPanes[i].Variant
			newPanes[i] = paneResponseFromTMUX(pane)
			newPanes[i].Command = command
			newPanes[i].Variant = variant
		}
		response := output.AddResponse{
			TimestampedResponse: output.NewTimestamped(),
			Session:             session,
			AddedClaude:         ccCount,
			AddedCodex:          codCount,
			AddedGemini:         gmiCount,
			AddedAntigravity:    agyCount,
			AddedGrok:           grokCount,
			AddedOllama:         ollamaCount,
			AddedCursor:         cursorCount,
			AddedWindsurf:       windsurfCount,
			AddedAider:          aiderCount,
			AddedOpencode:       opencodeCount,
			AddedOmp:            ompCount,
			AddedPi:             piCount,
			TotalAdded:          totalAgents,
			NewPanes:            newPanes,
			AgentMail:           agentMailStatus,
			SeatSkips:           seatSkips,
		}
		return output.PrintJSON(struct {
			output.AddResponse
			Admission *pressure.SpawnAdmission `json:"admission,omitempty"`
		}{AddResponse: response, Admission: admission})
	}

	fmt.Printf("✓ Added %d agent(s) (total %d panes now)\n", totalAgents, len(panes)+totalAgents)
	warnAgentMailSpawnStatus(agentMailStatus)

	// Show "What's next?" suggestions
	output.SuccessFooter(output.AddSuggestions(session, totalAgents)...)
	return nil
}

func resolveAddSession(ctx context.Context, session string) (string, error) {
	if ctx == nil {
		return "", errors.New("add session resolution context is required")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	session = strings.TrimSpace(session)
	if session != "" {
		if err := tmux.ValidateSessionName(session); err != nil {
			return "", fmt.Errorf("invalid session name: %w", err)
		}
	}

	res, err := ResolveSessionWithOptionsContext(ctx, session, nil, SessionResolveOptions{TreatAsJSON: IsJSONOutput()})
	if err != nil {
		return "", err
	}
	if res.Session == "" {
		return "", fmt.Errorf("session is required")
	}
	return res.Session, nil
}

func resolveAddSetupScope(ctx context.Context, session string) (string, string, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		return "", "", fmt.Errorf("session is required")
	}
	if err := tmux.ValidateSessionName(session); err != nil {
		return "", "", err
	}

	resolvedSession, err := normalizeProjectScopedSessionName(ctx, session, !IsJSONOutput())
	if err != nil {
		return "", "", err
	}

	projectDir, err := resolveExplicitProjectDirForSessionContext(ctx, resolvedSession)
	if err != nil {
		return "", "", err
	}

	return resolvedSession, projectDir, nil
}

func resolveWorkspaceAddSetupScope(ctx context.Context, session string) (string, string, error) {
	resolvedSession, projectDir, err := resolveAddSetupScope(ctx, session)
	if err == nil {
		return resolvedSession, projectDir, nil
	}
	if !strings.Contains(err.Error(), "getting project root failed") {
		return "", "", err
	}

	session = strings.TrimSpace(session)
	if session == "" {
		return "", "", fmt.Errorf("session is required")
	}
	if err := tmux.ValidateSessionName(session); err != nil {
		return "", "", err
	}

	resolvedSession, err = normalizeProjectScopedSessionName(ctx, session, !IsJSONOutput())
	if err != nil {
		return "", "", err
	}

	projectDir, err = resolveWorkspaceProjectDirForExplicitSession(ctx, resolvedSession)
	if err != nil {
		return "", "", err
	}

	return resolvedSession, projectDir, nil
}
