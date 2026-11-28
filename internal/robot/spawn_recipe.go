package robot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/recipe"
	"github.com/Dicklesworthstone/ntm/internal/session"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// A recipe supplies counts and per-instance launch specifications, not another
// spawn engine. Keys use the shared engine's agent type and per-type ordinal;
// grouping by type therefore preserves ordinary spawn's pane/name ordering.
type spawnRecipeKey struct {
	agentType string
	number    int
}

type spawnRecipeLaunch struct {
	command     string
	model       spawnLaunchModel
	environment map[string]string
}

// prepareSpawnPlugins resolves aliases and freezes installed manifests before
// recipe loading or pane mutation. A registered name alone is insufficient:
// the selected config must actually supply its launch definition.
func prepareSpawnPlugins(opts SpawnOptions) (SpawnOptions, error) {
	if len(opts.PluginAgents) == 0 && opts.Preset == "" {
		return opts, nil
	}
	path := opts.ConfigPath
	if path == "" {
		path = config.DefaultPath()
	}
	loaded, err := plugins.LoadAgentPlugins(filepath.Join(filepath.Dir(path), "agents"))
	if err != nil {
		if len(opts.PluginAgents) == 0 {
			return opts, nil // Built-in recipes do not depend on plugin files.
		}
		return opts, fmt.Errorf("load spawn agent plugins: %w", err)
	}
	definitions := make(map[string]plugins.AgentPlugin)
	definitionErrors := make(map[string]error)
	// Pi is a first-class harness backed by ShippedPiPlugin and remains
	// overridable by user-installed agents/pi.toml manifests.
	isSealedBuiltin := func(name string) bool {
		t := agentpkg.AgentType(name)
		return t.IsValid() && t.Canonical() != agentpkg.AgentTypePi
	}
	for _, plugin := range loaded {
		plugin.Name = strings.ToLower(strings.TrimSpace(plugin.Name))
		if isSealedBuiltin(plugin.Name) || plugin.Name == "unknown" {
			continue // Shipped compatibility presets never override built-ins.
		}
		if _, duplicate := definitions[plugin.Name]; duplicate {
			definitionErrors[plugin.Name] = fmt.Errorf("agent plugin name %q is ambiguous", plugin.Name)
			continue
		}
		for _, raw := range []string{plugin.Name, plugin.Alias} {
			name := strings.ToLower(strings.TrimSpace(raw))
			if name == "" || name == "unknown" || isSealedBuiltin(name) {
				continue
			}
			if previous, exists := definitions[name]; exists && previous.Name != plugin.Name {
				definitionErrors[name] = fmt.Errorf("agent plugin name or alias %q is ambiguous", name)
				continue
			}
			if err := agentpkg.RegisterPlugin(name, plugin.Readiness.IdlePatterns, plugin.Readiness.WorkingPatterns, plugin.Readiness.ErrorPatterns); err != nil {
				definitionErrors[name] = err
				// Keep the type available to recipe decoding, matching the CLI's
				// fallback. Selecting this definition still fails before launch.
				_ = agentpkg.RegisterPlugin(name, nil, nil, nil)
			}
			definitions[name] = plugin
		}
	}
	if _, exists := definitions["pi"]; !exists && definitionErrors["pi"] == nil {
		shippedPi := plugins.ShippedPiPlugin()
		if err := agentpkg.RegisterPlugin("pi", shippedPi.Readiness.IdlePatterns, shippedPi.Readiness.WorkingPatterns, shippedPi.Readiness.ErrorPatterns); err != nil {
			definitionErrors["pi"] = err
		} else {
			definitions["pi"] = shippedPi
		}
	}
	var requested map[string]PluginSpawnSpec
	if len(opts.PluginAgents) > 0 {
		requested = make(map[string]PluginSpawnSpec, len(opts.PluginAgents))
	}
	for raw, spec := range opts.PluginAgents {
		plugin, err, ok := lookupSpawnPluginDefinition(definitions, definitionErrors, raw)
		if err != nil {
			return opts, err
		}
		if !ok {
			return opts, fmt.Errorf("spawn agent plugin %q is not installed in the selected config", raw)
		}
		if _, duplicate := requested[plugin.Name]; duplicate {
			return opts, fmt.Errorf("spawn agent plugin %q was selected more than once by name or alias", plugin.Name)
		}
		requested[plugin.Name] = spec
	}
	opts.PluginAgents = requested
	opts.pluginDefinitions = definitions
	opts.pluginErrors = definitionErrors
	return opts, nil
}

// renderSpawnPlugin prepares each slot, including variables that differ by
// pane. Commands and metadata exclude environment values; the launcher sends
// those through the existing private environment transport.
func renderSpawnPlugin(opts SpawnOptions, cfg *config.Config, name string, spec PluginSpawnSpec, number int, dir string) (spawnRecipeLaunch, error) {
	if err := opts.pluginErrors[name]; err != nil {
		return spawnRecipeLaunch{}, err
	}
	plugin, ok := opts.pluginDefinitions[name]
	if !ok {
		return spawnRecipeLaunch{}, fmt.Errorf("spawn agent plugin %q has no frozen launch definition", name)
	}
	if err := tmux.ValidateLaunchEnvironment(plugin.Env); err != nil {
		return spawnRecipeLaunch{}, fmt.Errorf("plugin %s environment: %w", name, err)
	}
	model := spawnLaunchModel{ModelAlias: spec.Model, Model: spec.Model, ReasoningEffort: spec.ReasoningEffort}
	if cfg != nil {
		model.Model = cfg.Models.GetModelName(name, spec.Model)
	}
	if model.Model == "" {
		model.Model = strings.TrimSpace(plugin.Defaults.Model)
	}
	command, err := config.GenerateAgentCommand(plugin.Command, config.AgentTemplateVars{
		AgentType: name, Model: model.Model, ModelAlias: model.ModelAlias,
		ModelRequested: spec.Model != "", ReasoningEffort: spec.ReasoningEffort,
		ReasoningEffortRequested: spec.ReasoningEffort != "",
		SessionName:              opts.Session, PaneIndex: number, ProjectDir: dir,
	})
	if err != nil {
		return spawnRecipeLaunch{}, fmt.Errorf("rendering %s launch command: %w", name, err)
	}
	command, err = tmux.SanitizePaneCommand(command)
	if err != nil || strings.TrimSpace(command) == "" {
		return spawnRecipeLaunch{}, fmt.Errorf("plugin %s rendered an empty or invalid launch command", name)
	}
	return spawnRecipeLaunch{command: command, model: model, environment: plugin.Env}, nil
}

func renderSpawnPluginRequests(opts SpawnOptions, cfg *config.Config, dir string) (map[spawnRecipeKey]spawnRecipeLaunch, error) {
	var launches map[spawnRecipeKey]spawnRecipeLaunch
	if len(opts.PluginAgents) > 0 {
		launches = make(map[spawnRecipeKey]spawnRecipeLaunch)
	}
	names := make([]string, 0, len(opts.PluginAgents))
	for name := range opts.PluginAgents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := opts.PluginAgents[name]
		for number := 1; number <= spec.Count; number++ {
			launch, err := renderSpawnPlugin(opts, cfg, name, spec, number, dir)
			if err != nil {
				return nil, err
			}
			launches[spawnRecipeKey{agentType: name, number: number}] = launch
		}
	}
	return launches, nil
}

func spawnWorkingDirectory(opts SpawnOptions, cfg *config.Config) (string, error) {
	if opts.WorkingDir != "" {
		return opts.WorkingDir, nil
	}
	if cfg != nil {
		if dir := cfg.GetProjectDir(opts.Session); dir != "" {
			return dir, nil
		}
	}
	return os.Getwd()
}

// loadSpawnRecipe freezes the selected recipe before any tmux mutation. The
// existing loader owns builtin < user < project precedence and strict decoding.
// In particular, project recipes come from the launch directory, not serve's CWD.
func loadSpawnRecipe(opts SpawnOptions, cfg *config.Config) (SpawnOptions, *recipe.Recipe, error) {
	if opts.Preset == "" {
		return opts, nil, nil
	}
	name := strings.TrimSpace(opts.Preset)
	if name == "" {
		return opts, nil, errors.New("spawn preset must name a recipe")
	}
	// Adding counts to a preset is ambiguous (replace, add, or multiply).
	// Refuse rather than silently ignoring either explicit request.
	for _, spec := range opts.agentCounts() {
		if spec.count != 0 {
			return opts, nil, errors.New("spawn preset cannot be combined with explicit agent counts")
		}
	}
	dir, err := spawnWorkingDirectory(opts, cfg)
	if err != nil {
		return opts, nil, fmt.Errorf("resolve preset project: %w", err)
	}
	loader := recipe.NewLoader()
	loader.ProjectDir = dir
	selected, err := loader.Get(name)
	if err != nil {
		return opts, nil, fmt.Errorf("load spawn preset %q: %w", name, err)
	}
	expanded, err := expandSpawnRecipe(opts, selected, cfg)
	if err != nil {
		return opts, nil, err
	}
	// Reuse exactly the same directory for loading, admission, and execution.
	expanded.WorkingDir = dir
	frozen := *selected
	frozen.Agents = append([]recipe.AgentSpec(nil), selected.Agents...)
	return expanded, &frozen, nil
}

func expandSpawnRecipe(opts SpawnOptions, selected *recipe.Recipe, cfg *config.Config) (SpawnOptions, error) {
	if selected == nil {
		return opts, errors.New("spawn preset returned no recipe")
	}
	if err := selected.Validate(); err != nil {
		return opts, fmt.Errorf("invalid spawn preset: %w", err)
	}
	// Work on a value copy so failure never partially rewrites the request.
	expanded := opts
	expanded.CCCount, expanded.CodCount, expanded.GmiCount, expanded.AgyCount = 0, 0, 0, 0
	expanded.GrokCount, expanded.OmpCount, expanded.OcCount = 0, 0, 0
	expanded.OllamaCount, expanded.AiderCount, expanded.CursorCount, expanded.WindsurfCount = 0, 0, 0, 0
	expanded.PluginAgents = nil
	expanded.slotPersonas = nil
	dir, _ := spawnWorkingDirectory(opts, cfg)
	ordinals := make(map[string]int)
	total := 0
	for i, spec := range selected.Agents {
		var resolvedPersona *persona.Persona
		if pName := strings.TrimSpace(spec.Persona); pName != "" {
			slots, err := session.ResolveSpawnPersonas([]session.PersonaSpec{{Name: pName, Count: 1}}, dir)
			if err != nil {
				return opts, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, err)
			}
			if len(slots) > 0 {
				resolvedPersona = slots[0].Persona
			}
		}
		// Validate above bounds each count, but independently bound the sum
		// before addition rather than trusting Recipe.TotalAgents arithmetic.
		if spec.Count > 50-total {
			return opts, fmt.Errorf("spawn preset %q exceeds 50 agents", selected.Name)
		}
		total += spec.Count
		robotType := ""
		switch tmux.AgentType(spec.Type).Canonical() {
		case tmux.AgentClaude:
			expanded.CCCount += spec.Count
			robotType = "claude"
		case tmux.AgentCodex:
			expanded.CodCount += spec.Count
			robotType = "codex"
		case tmux.AgentGemini:
			expanded.GmiCount += spec.Count
			robotType = "gemini"
		case tmux.AgentAntigravity:
			expanded.AgyCount += spec.Count
			robotType = "antigravity"
		case tmux.AgentGrok:
			expanded.GrokCount += spec.Count
			robotType = "grok"
		case tmux.AgentOmp:
			expanded.OmpCount += spec.Count
			robotType = "omp"
		case tmux.AgentOpencode:
			expanded.OcCount += spec.Count
			robotType = "oc"
		case tmux.AgentOllama:
			expanded.OllamaCount += spec.Count
			robotType = "ollama"
		case tmux.AgentAider:
			expanded.AiderCount += spec.Count
			robotType = "aider"
		case tmux.AgentCursor:
			expanded.CursorCount += spec.Count
			robotType = "cursor"
		case tmux.AgentWindsurf:
			configured := ""
			if cfg != nil {
				configured = cfg.Agents.Windsurf
			}
			if err := config.ValidateWindsurfTerminalHarness(configured); err != nil {
				return opts, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, err)
			}
			expanded.WindsurfCount += spec.Count
			robotType = "windsurf"
		default:
			plugin, pluginErr, ok := lookupSpawnRecipePlugin(opts, spec.Type)
			if pluginErr != nil {
				return opts, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, pluginErr)
			}
			if !ok {
				return opts, fmt.Errorf("spawn preset %q agent[%d]: robot spawning does not support agent type %q", selected.Name, i, spec.Type)
			}
			if expanded.PluginAgents == nil {
				expanded.PluginAgents = make(map[string]PluginSpawnSpec)
			}
			request := expanded.PluginAgents[plugin.Name]
			if request.Model == "" && request.ReasoningEffort == "" {
				if override, ok := pluginOverrideForName(opts, plugin); ok {
					request.Model = override.Model
					request.ReasoningEffort = override.ReasoningEffort
				}
			}
			request.Count += spec.Count
			expanded.PluginAgents[plugin.Name] = request
			robotType = plugin.Name
		}
		for n := 0; n < spec.Count; n++ {
			ordinals[robotType]++
			if resolvedPersona != nil {
				if expanded.slotPersonas == nil {
					expanded.slotPersonas = make(map[spawnRecipeKey]*persona.Persona)
				}
				expanded.slotPersonas[spawnRecipeKey{agentType: robotType, number: ordinals[robotType]}] = resolvedPersona
			}
		}
	}
	expanded.Preset = selected.Name
	return expanded, nil
}

func lookupSpawnPluginDefinition(definitions map[string]plugins.AgentPlugin, definitionErrors map[string]error, rawType string) (plugins.AgentPlugin, error, bool) {
	name := strings.ToLower(strings.TrimSpace(rawType))
	if err := definitionErrors[name]; err != nil {
		return plugins.AgentPlugin{}, err, false
	}
	if plugin, ok := definitions[name]; ok {
		if err := definitionErrors[plugin.Name]; err != nil {
			return plugins.AgentPlugin{}, err, false
		}
		return plugin, nil, true
	}
	canonical := strings.ToLower(strings.TrimSpace(string(tmux.AgentType(rawType).Canonical())))
	if canonical != "" && canonical != name && canonical != string(tmux.AgentUnknown) {
		if err := definitionErrors[canonical]; err != nil {
			return plugins.AgentPlugin{}, err, false
		}
		if plugin, ok := definitions[canonical]; ok {
			if err := definitionErrors[plugin.Name]; err != nil {
				return plugins.AgentPlugin{}, err, false
			}
			return plugin, nil, true
		}
	}
	return plugins.AgentPlugin{}, nil, false
}

func lookupSpawnRecipePlugin(opts SpawnOptions, rawType string) (plugins.AgentPlugin, error, bool) {
	return lookupSpawnPluginDefinition(opts.pluginDefinitions, opts.pluginErrors, rawType)
}

func pluginOverrideForName(opts SpawnOptions, plugin plugins.AgentPlugin) (PluginSpawnSpec, bool) {
	if len(opts.PluginAgents) == 0 {
		return PluginSpawnSpec{}, false
	}
	if spec, ok := opts.PluginAgents[plugin.Name]; ok {
		return spec, true
	}
	for raw, spec := range opts.PluginAgents {
		name := strings.ToLower(strings.TrimSpace(raw))
		alias := strings.ToLower(strings.TrimSpace(plugin.Alias))
		if name == plugin.Name || (alias != "" && name == alias) {
			return spec, true
		}
		if canonical := strings.ToLower(strings.TrimSpace(string(tmux.AgentType(raw).Canonical()))); canonical == plugin.Name {
			return spec, true
		}
	}
	return PluginSpawnSpec{}, false
}

// renderSpawnRecipe runs after the authoritative assignment configuration (when
// requested) is loaded, and before admission/lifecycle mutation. Every slot is
// rendered now: a bad model/effort in the last entry cannot leave half a fleet.
// Explicit request model/effort overrides win over the recipe, independently.
func renderSpawnRecipe(opts SpawnOptions, selected *recipe.Recipe, cfg *config.Config) (map[spawnRecipeKey]spawnRecipeLaunch, error) {
	if selected == nil {
		return nil, nil
	}
	if cfg == nil {
		// Unconfigured embedding callers still need real default templates to
		// honor recipe models; naked "claude"/"codex" cannot render overrides.
		// This does not implicitly read or replace their admission configuration.
		cfg = config.Default()
	}
	launches := make(map[spawnRecipeKey]spawnRecipeLaunch)
	ordinals := make(map[string]int)
	for i, spec := range selected.Agents {
		if plugin, _, ok := lookupSpawnRecipePlugin(opts, spec.Type); ok {
			model, effort := strings.TrimSpace(spec.Model), strings.TrimSpace(spec.ReasoningEffort)
			if override, ok := pluginOverrideForName(opts, plugin); ok {
				if m := strings.TrimSpace(override.Model); m != "" {
					model = m
				}
				if e := strings.TrimSpace(override.ReasoningEffort); e != "" {
					effort = e
				}
			}
			for n := 0; n < spec.Count; n++ {
				ordinals[plugin.Name]++
				request := PluginSpawnSpec{Count: 1, Model: model, ReasoningEffort: effort}
				launch, err := renderSpawnPlugin(opts, cfg, plugin.Name, request, ordinals[plugin.Name], opts.WorkingDir)
				if err != nil {
					return nil, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, err)
				}
				launches[spawnRecipeKey{agentType: plugin.Name, number: ordinals[plugin.Name]}] = launch
			}
			continue
		}
		perType := opts
		model, effort := strings.TrimSpace(spec.Model), strings.TrimSpace(spec.ReasoningEffort)
		var modelOverride, effortOverride *string
		kind := ""
		switch tmux.AgentType(spec.Type).Canonical() {
		case tmux.AgentClaude:
			kind, modelOverride, effortOverride = "claude", &perType.CCModel, &perType.CCReasoningEffort
		case tmux.AgentCodex:
			kind, modelOverride, effortOverride = "codex", &perType.CodModel, &perType.CodReasoningEffort
		case tmux.AgentGemini:
			kind, modelOverride = "gemini", &perType.GmiModel
		case tmux.AgentAntigravity:
			kind = "antigravity"
		case tmux.AgentGrok:
			kind, modelOverride, effortOverride = "grok", &perType.GrokModel, &perType.GrokReasoningEffort
		case tmux.AgentOmp:
			kind, modelOverride, effortOverride = "omp", &perType.OmpModel, &perType.OmpReasoningEffort
		case tmux.AgentOpencode:
			kind, modelOverride = string(tmux.AgentOpencode), &perType.OcModel
		case tmux.AgentOllama:
			kind, modelOverride = "ollama", &perType.OllamaModel
		case tmux.AgentAider:
			kind, modelOverride = "aider", &perType.AiderModel
		case tmux.AgentCursor:
			kind, modelOverride = "cursor", &perType.CursorModel
		case tmux.AgentWindsurf:
			if err := config.ValidateWindsurfTerminalHarness(cfg.Agents.Windsurf); err != nil {
				return nil, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, err)
			}
			kind, modelOverride = "windsurf", &perType.WindsurfModel
		default:
			return nil, fmt.Errorf("spawn preset %q agent[%d]: unsupported robot agent type %q", selected.Name, i, spec.Type)
		}
		if (model != "" && modelOverride == nil) || (effort != "" && effortOverride == nil) {
			return nil, fmt.Errorf("spawn preset %q agent[%d]: %s does not support the supplied model/effort override", selected.Name, i, kind)
		}
		if modelOverride != nil && *modelOverride == "" {
			*modelOverride = model
		}
		if effortOverride != nil && *effortOverride == "" {
			*effortOverride = effort
		}
		commands, err := getAgentCommandsWithOverrides(cfg, perType)
		if err != nil {
			return nil, fmt.Errorf("spawn preset %q agent[%d]: %w", selected.Name, i, err)
		}
		launch := spawnRecipeLaunch{command: commands[kind], model: spawnLaunchModels(cfg, perType)[kind]}
		for n := 0; n < spec.Count; n++ {
			ordinals[kind]++
			launches[spawnRecipeKey{agentType: kind, number: ordinals[kind]}] = launch
		}
	}
	return launches, nil
}

func applySpawnRecipePreview(agents []SpawnedAgent, launches map[spawnRecipeKey]spawnRecipeLaunch) {
	ordinals := make(map[string]int)
	for i := range agents {
		kind := agents[i].Type
		if kind == "user" {
			continue
		}
		ordinals[kind]++
		if launch, ok := launches[spawnRecipeKey{agentType: kind, number: ordinals[kind]}]; ok {
			agents[i].Variant = launch.model.ModelAlias
		}
	}
}

// The final resolved model is immutable per launch. Carry it with the existing
// lifecycle context so progress/pacing/readiness decorators cannot accidentally
// replace a model-aware launcher with an unconfigured launcher. Cancellation,
// deadlines and durable job reporters are inherited from the same parent.
type spawnLaunchModelContextKey struct{}

type spawnPluginEnvironmentContextKey struct{}

type spawnLaunchPersonaContextKey struct{}

type spawnLaunchPersona struct {
	personaName      string
	systemPromptFile string
	agentMailProject string
	caamProfile      string
	caamBinary       string
	claudeLaunchEnv  *swarm.ClaudeLaunchEnv
	claudeTokenFile  string
}

func spawnLaunchPersonaFromContext(ctx context.Context) spawnLaunchPersona {
	if ctx == nil {
		return spawnLaunchPersona{}
	}
	meta, _ := ctx.Value(spawnLaunchPersonaContextKey{}).(spawnLaunchPersona)
	return meta
}

func robotKeyForAgentType(t agentpkg.AgentType) string {
	switch t.Canonical() {
	case agentpkg.AgentTypeClaudeCode:
		return "claude"
	case agentpkg.AgentTypeCodex:
		return "codex"
	case agentpkg.AgentTypeGemini:
		return "gemini"
	case agentpkg.AgentTypeAntigravity:
		return "antigravity"
	case agentpkg.AgentTypeGrok:
		return "grok"
	case agentpkg.AgentTypeOmp:
		return "omp"
	case agentpkg.AgentTypeOpencode:
		return "oc"
	case agentpkg.AgentTypeOllama:
		return "ollama"
	case agentpkg.AgentTypeAider:
		return "aider"
	case agentpkg.AgentTypeCursor:
		return "cursor"
	case agentpkg.AgentTypeWindsurf:
		return "windsurf"
	default:
		return string(t.Canonical())
	}
}

func incrementRobotSpawnCount(opts *SpawnOptions, canonical agentpkg.AgentType) string {
	key := robotKeyForAgentType(canonical)
	switch key {
	case "claude":
		opts.CCCount++
	case "codex":
		opts.CodCount++
	case "gemini":
		opts.GmiCount++
	case "antigravity":
		opts.AgyCount++
	case "grok":
		opts.GrokCount++
	case "omp":
		opts.OmpCount++
	case "oc":
		opts.OcCount++
	case "ollama":
		opts.OllamaCount++
	case "aider":
		opts.AiderCount++
	case "cursor":
		opts.CursorCount++
	case "windsurf":
		opts.WindsurfCount++
	default:
		if opts.PluginAgents == nil {
			opts.PluginAgents = make(map[string]PluginSpawnSpec)
		}
		spec := opts.PluginAgents[key]
		spec.Count++
		opts.PluginAgents[key] = spec
	}
	return key
}

// expandSpawnPersonasAndProfileSet resolves --spawn-persona and
// --spawn-profile-set through the shared ORI spawn engine
// (internal/session/spawn_engine.go), keeping robot/REST persona expansion and
// distribution validation in lockstep with `ntm spawn`.
func expandSpawnPersonasAndProfileSet(opts SpawnOptions, cfg *config.Config) (SpawnOptions, error) {
	profileSet := strings.TrimSpace(opts.ProfileSet)
	if len(opts.Personas) == 0 && profileSet == "" {
		return opts, nil
	}
	if len(opts.Personas) > 0 && profileSet != "" {
		return opts, errors.New("cannot combine --spawn-persona and --spawn-profile-set; pick one")
	}

	dir, err := spawnWorkingDirectory(opts, cfg)
	if err != nil {
		return opts, fmt.Errorf("resolve persona project directory: %w", err)
	}

	expanded := opts
	if expanded.slotPersonas == nil {
		expanded.slotPersonas = make(map[spawnRecipeKey]*persona.Persona)
	}

	if len(opts.Personas) > 0 {
		specs := make([]session.PersonaSpec, 0, len(opts.Personas))
		for _, raw := range opts.Personas {
			spec, parseErr := session.ParsePersonaSpec(raw)
			if parseErr != nil {
				return opts, parseErr
			}
			specs = append(specs, spec)
		}
		slots, resErr := session.ResolveSpawnPersonas(specs, dir)
		if resErr != nil {
			return opts, resErr
		}
		ordinals := make(map[string]int)
		for _, spec := range expanded.agentCounts() {
			if spec.count > 0 {
				ordinals[spec.agentType] = spec.count
			}
		}
		for _, slot := range slots {
			key := incrementRobotSpawnCount(&expanded, slot.AgentType)
			ordinals[key]++
			expanded.slotPersonas[spawnRecipeKey{agentType: key, number: ordinals[key]}] = slot.Persona
		}
		return expanded, nil
	}

	profiles, loadErr := session.LoadSpawnProfileList(dir, profileSet, nil)
	if loadErr != nil {
		return opts, loadErr
	}
	personaCounts := make(map[agentpkg.AgentType]int)
	for _, p := range profiles {
		if p == nil {
			continue
		}
		personaCounts[agentpkg.AgentType(p.AgentTypeFlag()).Canonical()]++
	}
	requestedCounts := make(map[agentpkg.AgentType]int)
	for _, spec := range expanded.agentCounts() {
		if spec.count > 0 {
			requestedCounts[agentpkg.AgentType(spec.agentType).Canonical()] += spec.count
		}
	}
	if len(requestedCounts) > 0 {
		if distErr := session.ValidateProfileAgentDistribution(personaCounts, requestedCounts); distErr != nil {
			return opts, distErr
		}
	} else {
		for _, p := range profiles {
			if p == nil {
				continue
			}
			incrementRobotSpawnCount(&expanded, agentpkg.AgentType(p.AgentTypeFlag()).Canonical())
		}
	}

	ordinals := make(map[string]int)
	for _, p := range profiles {
		if p == nil {
			continue
		}
		key := robotKeyForAgentType(agentpkg.AgentType(p.AgentTypeFlag()).Canonical())
		ordinals[key]++
		expanded.slotPersonas[spawnRecipeKey{agentType: key, number: ordinals[key]}] = p
	}
	expanded.ProfileSet = profileSet
	return expanded, nil
}

func spawnLaunchModelFromContext(ctx context.Context) spawnLaunchModel {
	if ctx == nil {
		return spawnLaunchModel{}
	}
	model, _ := ctx.Value(spawnLaunchModelContextKey{}).(spawnLaunchModel)
	return model
}
