// Package robot provides machine-readable output for AI agents.
// capabilities.go provides the --robot-capabilities command for programmatic discovery of robot mode features.
package robot

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// HarnessCapabilitySummary exposes the declarative 12-harness matrix from
// internal/agent/capabilities.go in --robot-capabilities discovery.
type HarnessCapabilitySummary struct {
	Type                      string   `json:"type"`
	Aliases                   []string `json:"aliases,omitempty"`
	DisplayName               string   `json:"display_name"`
	Provider                  string   `json:"provider"`
	CAAMTool                  string   `json:"caam_tool,omitempty"`
	NeedsDoubleEnter          bool     `json:"needs_double_enter"`
	GracefulExit              string   `json:"graceful_exit"`
	SupportsBuiltinCompact    bool     `json:"supports_builtin_compact"`
	BuiltinCompactCommand     string   `json:"builtin_compact_command,omitempty"`
	SupportsHistoryClear      bool     `json:"supports_history_clear"`
	HistoryClearCommand       string   `json:"history_clear_command,omitempty"`
	ComposerGated             bool     `json:"composer_gated"`
	DefaultContextWindow      int      `json:"default_context_window"`
	SupportsAutomatedDelivery bool     `json:"supports_automated_delivery"`
	SupportsAutomatedRelaunch bool     `json:"supports_automated_relaunch"`
}

func capabilityHarnesses() []HarnessCapabilitySummary {
	all := agent.AllHarnesses()
	out := make([]HarnessCapabilitySummary, 0, len(all))
	for _, h := range all {
		out = append(out, HarnessCapabilitySummary{
			Type:                      string(h.Type),
			Aliases:                   h.Aliases,
			DisplayName:               h.DisplayName,
			Provider:                  h.Provider,
			CAAMTool:                  h.CAAMTool,
			NeedsDoubleEnter:          h.NeedsDoubleEnter,
			GracefulExit:              string(h.GracefulExit),
			SupportsBuiltinCompact:    h.SupportsBuiltinCompact,
			BuiltinCompactCommand:     h.BuiltinCompactCommand,
			SupportsHistoryClear:      h.SupportsHistoryClear,
			HistoryClearCommand:       h.HistoryClearCommand,
			ComposerGated:             h.ComposerGated,
			DefaultContextWindow:      h.DefaultContextWindow,
			SupportsAutomatedDelivery: h.SupportsAutomatedDelivery,
			SupportsAutomatedRelaunch: h.SupportsAutomatedRelaunch,
		})
	}
	return out
}

// CapabilitiesOutput represents the output for --robot-capabilities
type CapabilitiesOutput struct {
	RobotResponse
	Version    string                      `json:"version"`
	Commands   []RobotCommandInfo          `json:"commands"`
	Surfaces   []CapabilitySurfaceMetadata `json:"surfaces,omitempty"`
	Categories []string                    `json:"categories"`
	Harnesses  []HarnessCapabilitySummary  `json:"harnesses,omitempty"`
	Attention  *AttentionCapabilities      `json:"attention,omitempty"`
	Filter     *CapabilitiesFilter         `json:"filter,omitempty"`
	// PaginationContractViolations self-reports drift between the registry
	// and the WS0-G6 single-declaration pagination flags (schema_pagination.go).
	// Always empty on a healthy build; conformance tests enforce emptiness.
	PaginationContractViolations []string `json:"pagination_contract_violations,omitempty"`
}

// CapabilitySurfaceMetadata is the registry metadata --robot-capabilities
// publishes per surface in addition to its commands[] entry, joined by name.
//
// It deliberately omits every field the command entry already carries (flag,
// category, summary, description, formats, schema binding, sections,
// parameters, examples, transports). Surfaces used to be emitted as full
// registry descriptors, which repeated each command in its entirety: about
// 190 KB of the 431 KB full discovery payload was that second copy.
type CapabilitySurfaceMetadata struct {
	Name             string              `json:"name"`
	Paginated        *bool               `json:"paginated,omitempty"`
	PaginatedReason  string              `json:"paginated_reason,omitempty"`
	ConsumerGuidance *ConsumerGuidance   `json:"consumer_guidance,omitempty"`
	Boundedness      *BoundednessInfo    `json:"boundedness,omitempty"`
	FollowUp         *FollowUpInfo       `json:"follow_up,omitempty"`
	ActionHandoff    *ActionHandoffInfo  `json:"action_handoff,omitempty"`
	RequestSemantics *RequestSemantics   `json:"request_semantics,omitempty"`
	AttentionOps     *AttentionOpsInfo   `json:"attention_ops,omitempty"`
	Explainability   *ExplainabilityInfo `json:"explainability,omitempty"`
	Lifecycle        *LifecycleInfo      `json:"lifecycle,omitempty"`
}

// capabilitySurfaceMetadata projects registry descriptors onto the
// surface-only metadata published next to the command catalog, in the
// catalog's order.
func capabilitySurfaceMetadata(surfaces []RobotSurfaceDescriptor, commands []RobotCommandInfo) []CapabilitySurfaceMetadata {
	byName := make(map[string]RobotSurfaceDescriptor, len(surfaces))
	for _, surface := range surfaces {
		byName[surface.Name] = surface
	}
	metadata := make([]CapabilitySurfaceMetadata, 0, len(commands))
	for _, command := range commands {
		surface, ok := byName[command.Name]
		if !ok {
			continue
		}
		metadata = append(metadata, CapabilitySurfaceMetadata{
			Name:             surface.Name,
			Paginated:        surface.Paginated,
			PaginatedReason:  surface.PaginatedReason,
			ConsumerGuidance: surface.ConsumerGuidance,
			Boundedness:      surface.Boundedness,
			FollowUp:         surface.FollowUp,
			ActionHandoff:    surface.ActionHandoff,
			RequestSemantics: surface.RequestSemantics,
			AttentionOps:     surface.AttentionOps,
			Explainability:   surface.Explainability,
			Lifecycle:        surface.Lifecycle,
		})
	}
	return metadata
}

// CapabilitiesOptions limits the discovery payload to the catalog slice an
// agent needs. Filters are combined, and Compact removes verbose schema,
// transport, parameter, example, and attention metadata.
type CapabilitiesOptions struct {
	Command  string
	Category string
	Query    string
	Compact  bool
}

// CapabilitiesFilter records the normalized projection applied to a response.
type CapabilitiesFilter struct {
	Command  string `json:"command,omitempty"`
	Category string `json:"category,omitempty"`
	Query    string `json:"query,omitempty"`
	Compact  bool   `json:"compact,omitempty"`
}

// RobotCommandInfo describes a single robot command
type RobotCommandInfo struct {
	Name                    string               `json:"name"`
	Flag                    string               `json:"flag"`
	Category                string               `json:"category"`
	Summary                 string               `json:"summary,omitempty"`
	Description             string               `json:"description,omitempty"`
	Note                    string               `json:"note,omitempty"`
	Unavailable             bool                 `json:"unavailable,omitempty"`
	UnavailableReason       string               `json:"unavailable_reason,omitempty"`
	OutputFormats           []string             `json:"output_formats"`
	DefaultOutputFormat     string               `json:"default_output_format"`
	SchemaID                string               `json:"schema_id,omitempty"`
	SchemaType              string               `json:"schema_type,omitempty"`
	SchemaSource            string               `json:"schema_source"`
	SchemaUnavailableReason string               `json:"schema_unavailable_reason,omitempty"`
	Sections                []string             `json:"sections,omitempty"`
	Parameters              []RobotParameter     `json:"parameters,omitempty"`
	Examples                []string             `json:"examples,omitempty"`
	Transports              []RobotTransportInfo `json:"transports,omitempty"`
}

// RobotParameter describes a command parameter
type RobotParameter struct {
	Name        string `json:"name"`
	Flag        string `json:"flag"`
	Type        string `json:"type"` // bool, string, int, duration
	Required    bool   `json:"required"`
	Default     string `json:"default,omitempty"`
	Description string `json:"description"`
	Deprecated  bool   `json:"deprecated,omitempty"`
	ReplacedBy  string `json:"replaced_by,omitempty"`
}

var deprecatedRobotParameterReplacements = map[string]string{
	"--alerts-session": "--session", "--alerts-severity": "--severity", "--bead-limit": "--limit", "--beads-assignee": "--assignee", "--beads-limit": "--limit", "--beads-priority": "--priority", "--beads-status": "--status", "--bulk-strategy": "--strategy", "--diagnose-brief": "--brief", "--diagnose-fix": "--fix", "--dismiss-all": "--all", "--dismiss-session": "--session", "--files-limit": "--limit", "--files-window": "--window", "--inspect-code": "--code", "--inspect-index": "--index", "--inspect-lines": "--lines", "--md-compact": "--compact", "--md-max-alerts": "--max-alerts", "--md-max-beads": "--max-beads", "--md-session": "--session", "--metrics-period": "--period", "--palette-category": "--category", "--palette-search": "--search", "--palette-session": "--session", "--pipeline-background": "--background", "--pipeline-session": "--session", "--pipeline-vars": "--vars", "--replay-id": "--id", "--save-output": "--output", "--tokens-agent": "--agent", "--tokens-days": "--days", "--tokens-group-by": "--group-by", "--tokens-session": "--session", "--tokens-since": "--since", "--triage-limit": "--limit",
}

// categoryOrder defines the canonical order for categories
var categoryOrder = []string{
	"state",
	"attention",
	"ensemble",
	"control",
	"spawn",
	"beads",
	"bv",
	"cass",
	"pipeline",
	"utility",
}

// GetCapabilities collects robot mode capabilities.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetCapabilities() (*CapabilitiesOutput, error) {
	return GetCapabilitiesWithOptions(CapabilitiesOptions{})
}

// GetCapabilitiesWithOptions returns a deterministic filtered catalog.
func GetCapabilitiesWithOptions(opts CapabilitiesOptions) (*CapabilitiesOutput, error) {
	registry := GetRobotRegistry()
	normalized, err := normalizeCapabilitiesOptions(registry, opts)
	if err != nil {
		return &CapabilitiesOutput{
			RobotResponse: NewErrorResponse(err, ErrCodeInvalidFlag, "Use --robot-capabilities without filters to inspect valid commands and categories"),
			Version:       Version,
			Commands:      []RobotCommandInfo{},
			Categories:    []string{},
			Filter:        capabilitiesFilter(normalized),
		}, nil
	}

	surfaces := filterCapabilitySurfaces(registry.Surfaces, normalized)
	commands := buildCapabilitiesCommandCatalog(surfaces)
	categories := capabilityCategories(registry.Categories, commands)
	attention := DefaultAttentionCapabilities()
	surfaceMetadata := capabilitySurfaceMetadata(surfaces, commands)
	harnesses := capabilityHarnesses()
	if normalized.Compact {
		commands = compactCapabilitiesCommandCatalog(commands)
		surfaceMetadata = nil
		harnesses = nil
		attention = nil
	} else if hasCapabilitiesFilter(normalized) {
		harnesses = nil
		if !commandCatalogHasCategory(commands, "attention") {
			attention = nil
		}
	}

	return &CapabilitiesOutput{
		RobotResponse:                NewRobotResponse(true),
		Version:                      Version,
		Commands:                     commands,
		Surfaces:                     surfaceMetadata,
		Categories:                   categories,
		Harnesses:                    harnesses,
		Attention:                    attention,
		Filter:                       capabilitiesFilter(normalized),
		PaginationContractViolations: SchemaPaginationViolations(),
	}, nil
}

// PrintCapabilitiesWithOptions writes a filtered catalog and propagates a
// typed non-zero process result for invalid exact filters.
func PrintCapabilitiesWithOptions(opts CapabilitiesOptions) error {
	output, err := GetCapabilitiesWithOptions(opts)
	if err != nil {
		return err
	}
	if !output.Success {
		return EncodeErrorJSON(fmt.Errorf("%s", output.Error), output.ErrorCode, output.Hint, "robot-capabilities")
	}
	if opts.Compact && GetOutputFormat() != FormatTOON {
		// Compact discovery is a context-budget contract, so indentation must
		// not re-inflate the projection at the final stdout boundary. The
		// direct encoder still honors the arrays-never-null contract and the
		// verbosity projection, exactly like the standard encode path.
		output.OutputFormat = string(FormatJSON)
		payload := applyVerbosity(NormalizeArraysNeverNull(output), GetOutputVerbosity())
		if err := json.NewEncoder(os.Stdout).Encode(payload); err != nil {
			return fmt.Errorf("encode compact robot capabilities: %w", err)
		}
	} else {
		if err := outputJSON(output); err != nil {
			return err
		}
	}
	return ExitResultForResponse(output.RobotResponse, nil, true)
}

func normalizeCapabilitiesOptions(registry *RobotRegistry, opts CapabilitiesOptions) (CapabilitiesOptions, error) {
	opts.Command = normalizeRobotRegistryName(opts.Command)
	opts.Category = strings.ToLower(strings.TrimSpace(opts.Category))
	opts.Query = strings.ToLower(strings.TrimSpace(opts.Query))

	if opts.Command != "" {
		found := false
		for _, surface := range registry.Surfaces {
			if normalizeRobotRegistryName(surface.Name) == opts.Command || normalizeRobotRegistryName(surface.Flag) == opts.Command {
				found = true
				opts.Command = normalizeRobotRegistryName(surface.Name)
				break
			}
		}
		if !found {
			return opts, fmt.Errorf("unknown robot command %q", opts.Command)
		}
	}
	if opts.Category != "" {
		found := false
		for _, category := range registry.Categories {
			if strings.EqualFold(category, opts.Category) {
				found = true
				break
			}
		}
		if !found {
			return opts, fmt.Errorf("unknown robot category %q", opts.Category)
		}
	}
	return opts, nil
}

func hasCapabilitiesFilter(opts CapabilitiesOptions) bool {
	return opts.Command != "" || opts.Category != "" || opts.Query != "" || opts.Compact
}

func capabilitiesFilter(opts CapabilitiesOptions) *CapabilitiesFilter {
	if !hasCapabilitiesFilter(opts) {
		return nil
	}
	return &CapabilitiesFilter{
		Command:  opts.Command,
		Category: opts.Category,
		Query:    opts.Query,
		Compact:  opts.Compact,
	}
}

func filterCapabilitySurfaces(surfaces []RobotSurfaceDescriptor, opts CapabilitiesOptions) []RobotSurfaceDescriptor {
	filtered := make([]RobotSurfaceDescriptor, 0, len(surfaces))
	for _, surface := range surfaces {
		if opts.Command != "" && normalizeRobotRegistryName(surface.Name) != opts.Command && normalizeRobotRegistryName(surface.Flag) != opts.Command {
			continue
		}
		if opts.Category != "" && !strings.EqualFold(surface.Category, opts.Category) {
			continue
		}
		if opts.Query != "" && !capabilitySurfaceContains(surface, opts.Query) {
			continue
		}
		filtered = append(filtered, surface)
	}
	return cloneRobotSurfaceDescriptors(filtered)
}

func capabilitySurfaceContains(surface RobotSurfaceDescriptor, query string) bool {
	values := []string{
		surface.Name,
		surface.Flag,
		surface.Category,
		surface.Summary,
		surface.Description,
		surface.Note,
		strings.Join(surface.OutputFormats, " "),
		surface.DefaultOutputFormat,
		surface.SchemaID,
		surface.SchemaType,
		surface.SchemaSource,
		surface.SchemaUnavailableReason,
		strings.Join(surface.Sections, " "),
		strings.Join(surface.Examples, " "),
	}
	for _, parameter := range surface.Parameters {
		values = append(values, parameter.Name, parameter.Flag, parameter.Type, parameter.Description)
	}
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	return false
}

func capabilityCategories(registryCategories []string, commands []RobotCommandInfo) []string {
	present := make(map[string]struct{}, len(commands))
	for _, command := range commands {
		present[command.Category] = struct{}{}
	}
	categories := make([]string, 0, len(present))
	for _, category := range registryCategories {
		if _, ok := present[category]; ok {
			categories = append(categories, category)
		}
	}
	return categories
}

func commandCatalogHasCategory(commands []RobotCommandInfo, category string) bool {
	for _, command := range commands {
		if command.Category == category {
			return true
		}
	}
	return false
}

func compactCapabilitiesCommandCatalog(commands []RobotCommandInfo) []RobotCommandInfo {
	compact := make([]RobotCommandInfo, 0, len(commands))
	for _, command := range commands {
		compact = append(compact, RobotCommandInfo{
			Name:                    command.Name,
			Flag:                    command.Flag,
			Category:                command.Category,
			Summary:                 firstNonEmptyString(command.Summary, command.Description),
			OutputFormats:           cloneStrings(command.OutputFormats),
			DefaultOutputFormat:     command.DefaultOutputFormat,
			SchemaID:                command.SchemaID,
			SchemaType:              command.SchemaType,
			SchemaSource:            command.SchemaSource,
			SchemaUnavailableReason: command.SchemaUnavailableReason,
		})
	}
	return compact
}

func categoryIndex(cat string) int {
	for i, c := range categoryOrder {
		if c == cat {
			return i
		}
	}
	return len(categoryOrder)
}

func buildCapabilitiesCommandCatalog(surfaces []RobotSurfaceDescriptor) []RobotCommandInfo {
	commands := make([]RobotCommandInfo, 0, len(surfaces))
	for _, surface := range surfaces {
		commands = append(commands, RobotCommandInfo{
			Name:                    surface.Name,
			Flag:                    surface.Flag,
			Category:                surface.Category,
			Summary:                 surface.Summary,
			Description:             surface.Description,
			Note:                    surface.Note,
			Unavailable:             surface.Unavailable,
			UnavailableReason:       surface.UnavailableReason,
			OutputFormats:           cloneStrings(surface.OutputFormats),
			DefaultOutputFormat:     surface.DefaultOutputFormat,
			SchemaID:                surface.SchemaID,
			SchemaType:              surface.SchemaType,
			SchemaSource:            surface.SchemaSource,
			SchemaUnavailableReason: surface.SchemaUnavailableReason,
			Sections:                cloneStrings(surface.Sections),
			Parameters:              cloneRobotParameters(surface.Parameters),
			Examples:                cloneStrings(surface.Examples),
			Transports:              cloneTransports(surface.Transports),
		})
	}

	sort.Slice(commands, func(i, j int) bool {
		if commands[i].Category != commands[j].Category {
			return categoryIndex(commands[i].Category) < categoryIndex(commands[j].Category)
		}
		return commands[i].Name < commands[j].Name
	})

	return commands
}

// buildCommandRegistry returns all robot commands with their metadata.
func buildCommandRegistry() []RobotCommandInfo {
	return annotateDeprecatedRobotParameters([]RobotCommandInfo{
		// === STATE INSPECTION ===
		{
			Name:        "status",
			Flag:        "--robot-status",
			Category:    "state",
			Description: "Get tmux sessions, panes, and agent states. The primary entry point for understanding current system state.",
			Parameters: []RobotParameter{
				{Name: "robot-limit", Flag: "--robot-limit", Type: "int", Required: false, Default: "0", Description: "Max sessions to return (alias: --limit)"},
				{Name: "robot-offset", Flag: "--robot-offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset for sessions (alias: --offset)"},
			},
			Examples: []string{"ntm --robot-status"},
		},
		{
			Name:        "context",
			Flag:        "--robot-context",
			Category:    "state",
			Description: "Get context window usage estimates for all agents in a session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-context", Type: "string", Required: true, Description: "Session name to analyze"},
			},
			Examples: []string{"ntm --robot-context=myproject"},
		},
		{
			Name:        "ensemble",
			Flag:        "--robot-ensemble",
			Category:    "ensemble",
			Description: "Get ensemble state for a session including modes, status, and synthesis readiness.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-ensemble", Type: "string", Required: true, Description: "Session name to inspect"},
			},
			Examples: []string{"ntm --robot-ensemble=myproject"},
		},
		{
			Name:        "ensemble-modes",
			Flag:        "--robot-ensemble-modes",
			Category:    "ensemble",
			Description: "List available reasoning modes with filtering by category and tier.",
			Parameters: []RobotParameter{
				{Name: "category", Flag: "--category", Type: "string", Required: false, Description: "Filter by category code (A-L) or name (Formal, Heuristic, etc.)"},
				{Name: "tier", Flag: "--tier", Type: "string", Required: false, Default: "core", Description: "Filter by tier: core, advanced, experimental, all"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "50", Description: "Max modes to return"},
				{Name: "offset", Flag: "--offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset"},
			},
			Examples: []string{
				"ntm --robot-ensemble-modes",
				"ntm --robot-ensemble-modes --tier=all",
				"ntm --robot-ensemble-modes --category=Formal --tier=all",
				"ntm --robot-ensemble-modes --limit=10 --offset=20",
			},
		},
		{
			Name:        "ensemble-presets",
			Flag:        "--robot-ensemble-presets",
			Category:    "ensemble",
			Description: "List available ensemble presets with their mode configurations and budgets.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-ensemble-presets"},
		},
		{
			Name:        "ensemble-suggest",
			Flag:        "--robot-ensemble-suggest",
			Category:    "ensemble",
			Description: "Suggest the best ensemble preset for a question.",
			Parameters: []RobotParameter{
				{Name: "question", Flag: "--robot-ensemble-suggest", Type: "string", Required: true, Description: "Question or task to analyze"},
				{Name: "suggest-id-only", Flag: "--suggest-id-only", Type: "bool", Required: false, Description: "Return only the preset ID"},
			},
			Examples: []string{
				"ntm --robot-ensemble-suggest='What security issues exist?'",
				"ntm --robot-ensemble-suggest='Review architecture' --suggest-id-only",
			},
		},
		{
			Name:        "ensemble-synthesize",
			Flag:        "--robot-ensemble-synthesize",
			Category:    "ensemble",
			Description: "Synthesize completed reasoning mode outputs for an ensemble session with disagreement audit and redundancy analysis.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-ensemble-synthesize", Type: "string", Required: true, Description: "Session name to synthesize"},
				{Name: "synth-strategy", Flag: "--synth-strategy", Type: "string", Required: false, Description: "Synthesis strategy override (consensus, dialectical, adversarial, bayesian, meta-reasoning)"},
				{Name: "synth-format", Flag: "--synth-format", Type: "string", Required: false, Default: "markdown", Description: "Rendered synthesis output format: markdown, json, yaml"},
				{Name: "synth-output", Flag: "--synth-output", Type: "string", Required: false, Description: "Optional file path to persist formatted synthesis output"},
				{Name: "synth-force", Flag: "--synth-force", Type: "bool", Required: false, Description: "Synthesize available mode outputs even while other modes are pending or working"},
				{Name: "project", Flag: "--project", Type: "string", Required: false, Description: "Project directory override"},
			},
			Examples: []string{
				"ntm --robot-ensemble-synthesize=myproject",
				"ntm --robot-ensemble-synthesize=myproject --synth-strategy=dialectical --synth-format=json",
				"ntm --robot-ensemble-synthesize=myproject --synth-force --synth-output=synthesis.md",
			},
		},
		{
			Name:        "ensemble-stop",
			Flag:        "--robot-ensemble-stop",
			Category:    "ensemble",
			Description: "Stop an ensemble session and optionally collect partial output.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-ensemble-stop", Type: "string", Required: true, Description: "Session name to stop"},
				{Name: "stop-force", Flag: "--stop-force", Type: "bool", Required: false, Description: "Force stop without graceful shutdown"},
				{Name: "stop-no-collect", Flag: "--stop-no-collect", Type: "bool", Required: false, Description: "Skip partial output collection"},
			},
			Examples: []string{
				"ntm --robot-ensemble-stop=myproject",
				"ntm --robot-ensemble-stop=myproject --stop-force",
			},
		},
		{
			Name:        "snapshot",
			Flag:        "--robot-snapshot",
			Category:    "state",
			Description: "Unified state query: sessions + beads + alerts + mail. Use --since for delta snapshots.",
			Parameters: []RobotParameter{
				{Name: "since", Flag: "--since", Type: "string", Required: false, Description: "RFC3339 timestamp for delta snapshot"},
				{Name: "bead-limit", Flag: "--bead-limit", Type: "int", Required: false, Default: "5", Description: "Max beads per category"},
				{Name: "robot-limit", Flag: "--robot-limit", Type: "int", Required: false, Default: "0", Description: "Max sessions to return (alias: --limit)"},
				{Name: "robot-offset", Flag: "--robot-offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset for sessions (alias: --offset)"},
			},
			Examples: []string{
				"ntm --robot-snapshot",
				"ntm --robot-snapshot --since=2025-01-15T10:00:00Z",
			},
		},
		{
			Name:        "tail",
			Flag:        "--robot-tail",
			Category:    "state",
			Description: "Capture recent output from panes. Useful for checking agent progress or errors.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-tail", Type: "string", Required: true, Description: "Session name"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "20", Description: "Lines per pane"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "fresh", Flag: "--fresh", Type: "bool", Required: false, Description: "Force a direct live capture per pane instead of buffered observer content; per-pane capture_provenance reports 'fresh' when honored"},
			},
			Examples: []string{
				"ntm --robot-tail=myproject",
				"ntm --robot-tail=myproject --lines=50 --panes=0.1,%7",
				"ntm --robot-tail=myproject --panes=2 --fresh",
			},
		},
		{
			Name:        "is-working",
			Flag:        "--robot-is-working",
			Category:    "state",
			Description: "Check if agents are actively working, idle, rate-limited, or safe to restart. Returns per-pane recommendations and an aggregate work-state summary.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-is-working", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "verbose", Flag: "--verbose", Type: "bool", Required: false, Description: "Include raw sample output in the response"},
			},
			Examples: []string{
				"ntm --robot-is-working=myproject",
				"ntm --robot-is-working=myproject --panes=0.1,%7",
				"ntm --robot-is-working=myproject --verbose",
			},
		},
		{
			Name:        "errors",
			Flag:        "--robot-errors",
			Category:    "state",
			Description: "Filter pane output to show only errors and recent failure context.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-errors", Type: "string", Required: true, Description: "Session name"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "1000", Description: "Max lines captured per pane when no explicit value is provided"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
			},
			Examples: []string{
				"ntm --robot-errors=myproject --lines=100",
				"ntm --robot-errors=myproject --lines=100 --type=claude",
			},
		},
		{
			Name:        "agent-health",
			Flag:        "--robot-agent-health",
			Category:    "state",
			Description: "Run a comprehensive per-agent health check using local state and provider data.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-agent-health", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "20", Description: "Lines captured per pane for analysis"},
				{Name: "no-caut", Flag: "--no-caut", Type: "bool", Required: false, Description: "Skip caut provider queries for faster local-only checks"},
				{Name: "verbose", Flag: "--verbose", Type: "bool", Required: false, Description: "Include raw sample output in the response"},
			},
			Examples: []string{
				"ntm --robot-agent-health=myproject",
				"ntm --robot-agent-health=myproject --panes=0.1,%7 --verbose",
			},
		},
		{
			Name:        "health-oauth",
			Flag:        "--robot-health-oauth",
			Category:    "state",
			Description: "Get per-agent OAuth and rate-limit status for a session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-health-oauth", Type: "string", Required: true, Description: "Session name"},
			},
			Examples: []string{"ntm --robot-health-oauth=myproject"},
		},
		{
			Name:        "logs",
			Flag:        "--robot-logs",
			Category:    "state",
			Description: "Get aggregated logs from agent panes.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-logs", Type: "string", Required: true, Description: "Session name"},
				{Name: "logs-panes", Flag: "--logs-panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to filter"},
				{Name: "logs-limit", Flag: "--logs-limit", Type: "int", Required: false, Default: "100", Description: "Max lines returned per pane"},
			},
			Examples: []string{
				"ntm --robot-logs=myproject",
				"ntm --robot-logs=myproject --logs-panes=1,2 --logs-limit=50",
			},
		},
		{
			Name:        "monitor",
			Flag:        "--robot-monitor",
			Category:    "state",
			Description: "Start proactive JSONL monitoring for context and provider-usage limits.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-monitor", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "interval", Flag: "--interval", Type: "string", Required: false, Default: "30s", Description: "Polling interval"},
				{Name: "warn-threshold", Flag: "--warn-threshold", Type: "string", Required: false, Default: "25", Description: "Context percentage for warning level"},
				{Name: "crit-threshold", Flag: "--crit-threshold", Type: "string", Required: false, Default: "15", Description: "Context percentage for critical level"},
				{Name: "info-threshold", Flag: "--info-threshold", Type: "string", Required: false, Default: "40", Description: "Context percentage for info level"},
				{Name: "alert-threshold", Flag: "--alert-threshold", Type: "string", Required: false, Default: "80", Description: "Provider usage percentage for alert level"},
				{Name: "include-caut", Flag: "--include-caut", Type: "bool", Required: false, Description: "Include caut provider usage data"},
				{Name: "output", Flag: "--output", Type: "string", Required: false, Description: "Output file path for JSONL warnings"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "100", Description: "Lines captured per pane for health sampling"},
			},
			Examples: []string{
				"ntm --robot-monitor=myproject --interval=30s",
				"ntm --robot-monitor=myproject --panes=2,3 --output=/tmp/monitor.jsonl",
			},
		},
		{
			Name:        "watch-bead",
			Flag:        "--robot-watch-bead",
			Category:    "state",
			Description: "Capture recent mentions of a bead across panes and report current bead status.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-watch-bead", Type: "string", Required: true, Description: "Session name"},
				{Name: "bead", Flag: "--bead", Type: "string", Required: true, Description: "Bead ID to track"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "200", Description: "Lines captured per pane"},
				{Name: "interval", Flag: "--interval", Type: "string", Required: false, Default: "30s", Description: "Status polling interval"},
			},
			Examples: []string{
				"ntm --robot-watch-bead=myproject --bead=bd-abc123",
				"ntm --robot-watch-bead=myproject --bead=bd-abc123 --panes=2,3 --lines=300 --interval=45s",
			},
		},
		{
			Name:        "inspect-pane",
			Flag:        "--robot-inspect-pane",
			Category:    "state",
			Description: "Detailed pane inspection with state detection and optional code block parsing.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-inspect-pane", Type: "string", Required: true, Description: "Session name (or SESSION:SELECTOR)"},
				{Name: "pane", Flag: "--pane", Type: "string", Required: false, Description: "Singular N, W.P, or %N pane selector"},
				{Name: "inspect-index", Flag: "--inspect-index", Type: "int", Required: false, Default: "0", Description: "Pane index to inspect"},
				{Name: "inspect-lines", Flag: "--inspect-lines", Type: "int", Required: false, Default: "100", Description: "Lines to capture"},
				{Name: "inspect-code", Flag: "--inspect-code", Type: "bool", Required: false, Description: "Parse code blocks from output"},
			},
			Examples: []string{"ntm --robot-inspect-pane=myproject --inspect-index=1 --inspect-code"},
		},
		{
			Name:        "inspect-session",
			Flag:        "--robot-inspect-session",
			Category:    "state",
			Description: "Projection-backed session drill-down with stable session and agent detail.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-inspect-session", Type: "string", Required: true, Description: "Session name"},
			},
			Examples: []string{"ntm --robot-inspect-session=myproject"},
		},
		{
			Name:        "inspect-agent",
			Flag:        "--robot-inspect-agent",
			Category:    "state",
			Description: "Projection-backed agent drill-down with stable runtime agent identity.",
			Parameters: []RobotParameter{
				{Name: "agent_id", Flag: "--robot-inspect-agent", Type: "string", Required: true, Description: "Runtime agent id in SESSION:PANE form"},
			},
			Examples: []string{"ntm --robot-inspect-agent=myproject:%1"},
		},
		{
			Name:        "inspect-work",
			Flag:        "--robot-inspect-work",
			Category:    "state",
			Description: "Projection-backed work-item drill-down with stable bead identity.",
			Parameters: []RobotParameter{
				{Name: "bead_id", Flag: "--robot-inspect-work", Type: "string", Required: true, Description: "Bead id from snapshot/work surfaces"},
			},
			Examples: []string{"ntm --robot-inspect-work=bd-j9jo3.6.6"},
		},
		{
			Name:        "inspect-coordination",
			Flag:        "--robot-inspect-coordination",
			Category:    "state",
			Description: "Projection-backed coordination drill-down keyed by Agent Mail identity.",
			Parameters: []RobotParameter{
				{Name: "agent_name", Flag: "--robot-inspect-coordination", Type: "string", Required: true, Description: "Agent Mail identity / coordination key"},
			},
			Examples: []string{"ntm --robot-inspect-coordination=BlueLake"},
		},
		{
			Name:        "inspect-quota",
			Flag:        "--robot-inspect-quota",
			Category:    "state",
			Description: "Projection-backed quota drill-down keyed by provider/account.",
			Parameters: []RobotParameter{
				{Name: "quota_id", Flag: "--robot-inspect-quota", Type: "string", Required: true, Description: "Provider/account identity, e.g. claude/default (anthropic/default also accepted)"},
			},
			Examples: []string{"ntm --robot-inspect-quota=claude/default"},
		},
		{
			Name:        "inspect-incident",
			Flag:        "--robot-inspect-incident",
			Category:    "state",
			Description: "Store-backed incident drill-down keyed by stable incident id.",
			Parameters: []RobotParameter{
				{Name: "incident_id", Flag: "--robot-inspect-incident", Type: "string", Required: true, Description: "Incident id from snapshot/attention surfaces"},
			},
			Examples: []string{"ntm --robot-inspect-incident=inc_20260323_abc123"},
		},
		{
			Name:        "incident-resolve",
			Flag:        "--robot-incident-resolve",
			Category:    "state",
			Description: "Mark a store-backed incident resolved with an audit note (idempotent).",
			Parameters: []RobotParameter{
				{Name: "incident_id", Flag: "--robot-incident-resolve", Type: "string", Required: true, Description: "Incident id from snapshot/attention surfaces"},
				{Name: "incident-note", Flag: "--incident-note", Type: "string", Required: false, Description: "Resolution note recorded in the incident audit trail"},
			},
			Examples: []string{"ntm --robot-incident-resolve=inc_20260323_abc123 --incident-note='root cause fixed in abc123'"},
		},
		{
			Name:        "files",
			Flag:        "--robot-files",
			Category:    "state",
			Description: "Get file changes with agent attribution and conflict detection.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-files", Type: "string", Required: false, Description: "Optional session filter"},
				{Name: "files-window", Flag: "--files-window", Type: "string", Required: false, Default: "15m", Description: "Time window: 5m, 15m, 1h, all"},
				{Name: "files-limit", Flag: "--files-limit", Type: "int", Required: false, Default: "100", Description: "Max changes to return"},
			},
			Examples: []string{"ntm --robot-files=myproject --files-window=1h"},
		},
		{
			Name:        "metrics",
			Flag:        "--robot-metrics",
			Category:    "state",
			Description: "Per-agent session metrics: prompts received, crashes and restarts in the period; current context tokens, context percent and uptime. Fields no source measured for the call are listed in unmeasured.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-metrics", Type: "string", Required: false, Description: "Optional session filter"},
				{Name: "metrics-period", Flag: "--metrics-period", Type: "string", Required: false, Default: "24h", Description: "Period bounding prompt, crash and restart counts: 1h, 24h, 7d, all (any duration such as 30m)"},
				{Name: "disk-attribution", Flag: "--disk-attribution", Type: "bool", Required: false, Default: "false", Description: "Include per-pane build-dir disk sizes (bounded du of target/, node_modules/, .venv/, dist/ under each agent pane's cwd)"},
			},
			Examples: []string{"ntm --robot-metrics=myproject --metrics-period=7d", "ntm --robot-metrics --disk-attribution"},
		},
		{
			Name:        "activity",
			Flag:        "--robot-activity",
			Category:    "state",
			Description: "Get agent activity state (idle/busy/error) for all agents in a session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-activity", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors"},
				{Name: "activity-type", Flag: "--activity-type", Type: "string", Required: false, Description: "Comma-separated agent types to filter: claude, codex, antigravity, grok, omp, gemini"},
			},
			Examples: []string{
				"ntm --robot-activity=myproject --activity-type=claude",
				"ntm --robot-activity=myproject --panes=0.1,%7 --activity-type=claude,grok",
			},
		},
		{
			Name:        "productivity",
			Flag:        "--robot-productivity",
			Category:    "state",
			Summary:     "Check swarm commit/Beads/test convergence.",
			Description: "Return attributable commit, Beads, and live build/test evidence for whether a swarm should continue or has converged.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-productivity", Type: "string", Required: true, Description: "Session name"},
				{Name: "productivity-window", Flag: "--productivity-window", Type: "duration", Required: false, Default: "30m", Description: "Observation window for attributable commits and Beads updates"},
			},
			Examples: []string{
				"ntm --robot-productivity=myproject --productivity-window=1h",
			},
		},
		{
			Name:        "dashboard",
			Flag:        "--robot-dashboard",
			Category:    "state",
			Description: "Dashboard summary as markdown or JSON.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-dashboard"},
		},
		{
			Name:        "terse",
			Flag:        "--robot-terse",
			Category:    "state",
			Description: "Single-line encoded state for minimal token usage.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-terse"},
		},
		{
			Name:        "markdown",
			Flag:        "--robot-markdown",
			Category:    "state",
			Description: "System state as markdown tables.",
			Parameters: []RobotParameter{
				{Name: "md-compact", Flag: "--md-compact", Type: "bool", Required: false, Description: "Ultra-compact markdown with abbreviations"},
				{Name: "md-session", Flag: "--md-session", Type: "string", Required: false, Description: "Filter to one session"},
				{Name: "md-max-beads", Flag: "--md-max-beads", Type: "int", Required: false, Description: "Max beads per category"},
				{Name: "md-max-alerts", Flag: "--md-max-alerts", Type: "int", Required: false, Description: "Max alerts to show"},
			},
			Examples: []string{"ntm --robot-markdown --md-compact --md-session=myproject"},
		},
		{
			Name:        "health",
			Flag:        "--robot-health",
			Category:    "state",
			Description: "Get session or project health status.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-health", Type: "string", Required: false, Description: "Session for per-agent health, empty for project health"},
			},
			Examples: []string{"ntm --robot-health=myproject"},
		},
		{
			Name:        "diagnose",
			Flag:        "--robot-diagnose",
			Category:    "state",
			Description: "Comprehensive health check with fix recommendations.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-diagnose", Type: "string", Required: true, Description: "Session name"},
				{Name: "diagnose-fix", Flag: "--diagnose-fix", Type: "bool", Required: false, Description: "Attempt auto-fix for fixable issues"},
				{Name: "diagnose-brief", Flag: "--diagnose-brief", Type: "bool", Required: false, Description: "Minimal output (summary only)"},
				{Name: "diagnose-pane", Flag: "--diagnose-pane", Type: "string", Required: false, Description: "Diagnose specific pane only (N, W.P, or %N)"},
			},
			Examples: []string{"ntm --robot-diagnose=myproject --diagnose-fix"},
		},
		{
			Name:        "health-restart-stuck",
			Flag:        "--robot-health-restart-stuck",
			Category:    "state",
			Description: "Detect and restart agents stuck with no output for N minutes.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-health-restart-stuck", Type: "string", Required: true, Description: "Session name"},
				{Name: "stuck-threshold", Flag: "--stuck-threshold", Type: "duration", Required: false, Default: "5m", Description: "Duration before considering agent stuck (e.g. 5m, 10m, 300s)"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Report stuck panes without restarting"},
			},
			Examples: []string{
				"ntm --robot-health-restart-stuck=myproject",
				"ntm --robot-health-restart-stuck=myproject --stuck-threshold=10m --dry-run",
			},
		},
		{
			Name:        "pane-address",
			Flag:        "--robot-pane-address",
			Category:    "state",
			Summary:     "Resolve canonical and stable pane selectors.",
			Description: "Per-pane addressing cards: the canonical selector send/tail accept, the stable tmux %pane_id (immune to base-index and renumbering), physical topology, and a ready-to-paste tmux target.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-pane-address", Type: "string", Required: true, Description: "Session name"},
			},
			Examples: []string{
				"ntm --robot-pane-address=myproject",
			},
		},
		{
			Name:        "probe",
			Flag:        "--robot-probe",
			Category:    "state",
			Description: "Active pane responsiveness probe using keystroke or interrupt methods.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-probe", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to probe. W.P and %N name exactly one pane. On a multi-window session a bare index selects a WINDOW (the shared convention used by send/interrupt/restart-pane/is-working) and every pane in it is probed; on a single-window session it is the window-local pane index. Each result carries pane_ref with the exact window.pane address probed."},
				{Name: "probe-method", Flag: "--probe-method", Type: "string", Required: false, Default: "keystroke_echo", Description: "Probe method: keystroke_echo, interrupt_test, wake_ping (responsiveness + still_rate_limited + tail_sample in one call; agent panes only)"},
				{Name: "probe-timeout", Flag: "--probe-timeout", Type: "int", Required: false, Default: "5000", Description: "Probe timeout in milliseconds"},
				{Name: "probe-aggressive", Flag: "--probe-aggressive", Type: "bool", Required: false, Description: "Fallback to interrupt_test if keystroke_echo fails"},
			},
			Examples: []string{
				"ntm --robot-probe=myproject",
				"ntm --robot-probe=myproject --panes=2 --probe-method=interrupt_test",
				"ntm --robot-probe=myproject --panes=2 --probe-method=wake_ping",
			},
		},
		{
			Name:        "diff",
			Flag:        "--robot-diff",
			Category:    "state",
			Description: "Compare agent activity and file changes over time.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-diff", Type: "string", Required: true, Description: "Session name"},
				{Name: "since", Flag: "--since", Type: "string", Required: false, Default: "15m", Description: "Duration or RFC3339 timestamp to look back from"},
			},
			Examples: []string{
				"ntm --robot-diff=myproject --since=10m",
				"ntm --robot-diff=myproject --since=2026-03-22T03:50:00Z",
			},
		},
		{
			Name:        "summary",
			Flag:        "--robot-summary",
			Category:    "state",
			Description: "Get session activity summary with agent metrics.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-summary", Type: "string", Required: true, Description: "Session name"},
				{Name: "since", Flag: "--since", Type: "string", Required: false, Default: "30m", Description: "Duration or RFC3339 timestamp to look back from"},
			},
			Examples: []string{
				"ntm --robot-summary=myproject --since=1h",
				"ntm --robot-summary=myproject --since=2026-03-22T03:50:00Z",
			},
		},
		{
			Name:        "handoff",
			Flag:        "--robot-handoff",
			Category:    "state",
			Summary:     "Inspect or create session continuity handoffs.",
			Description: "Inspect or create session Goal/Now continuity handoffs with deterministic 4-dimension quality scores and ledger metadata.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-handoff", Type: "string", Required: true, Description: "Session name, or 'all' / '*' to list recent handoffs across sessions"},
				{Name: "handoff-create", Flag: "--handoff-create", Type: "bool", Required: false, Default: "false", Description: "Create and persist a new session handoff"},
				{Name: "handoff-auto", Flag: "--handoff-auto", Type: "bool", Required: false, Default: "false", Description: "Auto-generate handoff from session output and git/beads state when creating"},
				{Name: "handoff-goal", Flag: "--handoff-goal", Type: "string", Required: false, Description: "What this session accomplished (required for manual --handoff-create)"},
				{Name: "handoff-now", Flag: "--handoff-now", Type: "string", Required: false, Description: "What the next session should do first (required for manual --handoff-create)"},
				{Name: "handoff-description", Flag: "--handoff-description", Type: "string", Required: false, Description: "Optional short slug for handoff filename"},
				{Name: "handoff-limit", Flag: "--handoff-limit", Type: "int", Required: false, Default: "10", Description: "Max handoffs to return"},
				{Name: "handoff-project-dir", Flag: "--handoff-project-dir", Type: "string", Required: false, Description: "Explicit absolute project directory"},
			},
			Examples: []string{
				"ntm --robot-handoff=myproject",
				"ntm --robot-handoff=all --handoff-limit=5",
				"ntm --robot-handoff=myproject --handoff-create --handoff-goal='Implemented auth' --handoff-now='Add integration tests'",
				"ntm --robot-handoff=myproject --handoff-create --handoff-auto",
			},
		},
		{
			Name:        "analytics",
			Flag:        "--robot-analytics",
			Category:    "state",
			Summary:     "Get session, harness, and error analytics.",
			Description: "Get aggregated session, harness, prompt, token, and error analytics.",
			Parameters: []RobotParameter{
				{Name: "analytics-days", Flag: "--analytics-days", Type: "int", Required: false, Default: "30", Description: "Number of days of event history for --robot-analytics"},
				{Name: "analytics-since", Flag: "--analytics-since", Type: "string", Required: false, Description: "Cutoff date (YYYY-MM-DD or RFC3339) for --robot-analytics"},
				{Name: "analytics-sessions", Flag: "--analytics-sessions", Type: "bool", Required: false, Default: "false", Description: "Include per-session breakdown in --robot-analytics"},
			},
			Examples: []string{
				"ntm --robot-analytics",
				"ntm --robot-analytics --analytics-days=7 --analytics-sessions",
				"ntm --robot-analytics --analytics-since=2026-01-01",
			},
		},
		{
			Name:        "audit",
			Flag:        "--robot-audit",
			Category:    "state",
			Summary:     "Query and verify tamper-evident audit logs.",
			Description: "Query, search, list, verify, or inspect projection source health for tamper-evident audit logs.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-audit", Type: "string", Required: false, Default: "all", Description: "Session name to inspect or verify, or 'all' / omit for global list/search"},
				{Name: "audit-action", Flag: "--audit-action", Type: "string", Required: false, Description: "Audit action: list, show, search, verify, sources (auto-inferred when omitted)"},
				{Name: "audit-search", Flag: "--audit-search", Type: "string", Required: false, Description: "Regex pattern to search across audit logs"},
				{Name: "audit-verify", Flag: "--audit-verify", Type: "bool", Required: false, Default: "false", Description: "Verify tamper-evident hash chain integrity"},
				{Name: "audit-sources", Flag: "--audit-sources", Type: "bool", Required: false, Default: "false", Description: "Query runtime projection data-source health from state store"},
				{Name: "audit-type", Flag: "--audit-type", Type: "string", Required: false, Description: "Filter by event type (comma-separated: command,spawn,send,response,error,state_change)"},
				{Name: "audit-actor", Flag: "--audit-actor", Type: "string", Required: false, Description: "Filter by actor (comma-separated: user,agent,system)"},
				{Name: "audit-since", Flag: "--audit-since", Type: "string", Required: false, Description: "Filter entries since time (RFC3339, YYYY-MM-DD, or duration like 1h, 7d)"},
				{Name: "audit-days", Flag: "--audit-days", Type: "int", Required: false, Default: "30", Description: "Number of days to search when --audit-since is omitted"},
				{Name: "audit-limit", Flag: "--audit-limit", Type: "int", Required: false, Default: "50", Description: "Maximum entries or log files per page"},
				{Name: "audit-offset", Flag: "--audit-offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset"},
			},
			Examples: []string{
				"ntm --robot-audit",
				"ntm --robot-audit=myproject --audit-limit=25",
				"ntm --robot-audit --audit-search=spawn --audit-days=7",
				"ntm --robot-audit=myproject --audit-verify",
				"ntm --robot-audit --audit-sources",
			},
		},
		{
			Name:        "timeline",
			Flag:        "--robot-timeline",
			Category:    "state",
			Summary:     "Inspect persisted session timelines and stats.",
			Description: "List persisted session timelines, inspect a session timeline with transition stats, or compute aggregate storage statistics.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-timeline", Type: "string", Required: false, Default: "all", Description: "Session ID to inspect, or 'all' / 'list' / 'stats' / omit"},
				{Name: "timeline-action", Flag: "--timeline-action", Type: "string", Required: false, Description: "Timeline action: list, show, stats (auto-inferred when omitted)"},
				{Name: "timeline-events", Flag: "--timeline-events", Type: "bool", Required: false, Default: "false", Description: "Include full state-transition event rows when showing a session timeline"},
				{Name: "timeline-stats", Flag: "--timeline-stats", Type: "bool", Required: false, Default: "false", Description: "Show aggregate storage and agent statistics across all persisted timelines"},
				{Name: "timeline-limit", Flag: "--timeline-limit", Type: "int", Required: false, Default: "20", Description: "Maximum saved timelines to return when listing"},
			},
			Examples: []string{
				"ntm --robot-timeline",
				"ntm --robot-timeline=myproject --timeline-events",
				"ntm --robot-timeline --timeline-stats",
			},
		},
		{
			Name:        "doctor",
			Flag:        "--robot-doctor",
			Category:    "state",
			Summary:     "Run ecosystem and invariant health checks.",
			Description: "Validate NTM ecosystem health, tools, dependencies, daemons, configuration, invariants, and optional shared-resource contention.",
			Parameters: []RobotParameter{
				{Name: "doctor-contention", Flag: "--doctor-contention", Type: "bool", Required: false, Default: "false", Description: "Include shared-resource process contention scan"},
				{Name: "doctor-verbose", Flag: "--doctor-verbose", Type: "bool", Required: false, Default: "false", Description: "Include verbose tool adapter diagnostics"},
			},
			Examples: []string{
				"ntm --robot-doctor",
				"ntm --robot-doctor --doctor-contention",
				"ntm --robot-doctor --doctor-verbose",
			},
		},

		// === ATTENTION FEED (Operator Loop) ===
		{
			Name:        "events",
			Flag:        "--robot-events",
			Category:    "attention",
			Description: "Raw event replay from the attention feed. Returns events since the specified cursor with pagination support. Use this for full event history or debugging; prefer --robot-digest or --robot-attention for operator loops.",
			Parameters: []RobotParameter{
				{Name: "since-cursor", Flag: "--since-cursor", Type: "int", Required: false, Default: "0", Description: "Replay events after this cursor (0 = all)"},
				{Name: "events-limit", Flag: "--events-limit", Type: "int", Required: false, Default: "100", Description: "Max events to return"},
				{Name: "events-incident", Flag: "--events-incident", Type: "string", Required: false, Description: "Bounded historical replay around a durable incident ID"},
				{Name: "events-as-of", Flag: "--events-as-of", Type: "string", Required: false, Description: "Bounded historical reconstruction at or before an RFC3339 timestamp"},
				{Name: "events-window-before", Flag: "--events-window-before", Type: "duration", Required: false, Default: "5m", Description: "Context before incident start for incident replay"},
				{Name: "events-window-after", Flag: "--events-window-after", Type: "duration", Required: false, Default: "1m", Description: "Context after incident end for incident replay"},
				{Name: "events-category", Flag: "--events-category", Type: "string", Required: false, Description: "Filter by event category"},
				{Name: "events-session", Flag: "--events-session", Type: "string", Required: false, Description: "Filter by session name"},
				{Name: "events-actionability", Flag: "--events-actionability", Type: "string", Required: false, Description: "Filter by actionability level"},
				{Name: "profile", Flag: "--profile", Type: "string", Required: false, Default: "operator", Description: "Attention profile: operator, debug, minimal, alerts"},
			},
			Examples: []string{
				"ntm --robot-events",
				"ntm --robot-events --since-cursor=42 --events-limit=50",
				"ntm --robot-events --events-incident=inc-20260322-abc --events-window-before=5m --events-window-after=1m",
				"ntm --robot-events --events-as-of=2026-03-22T03:50:00Z --events-limit=25",
				"ntm --robot-events --events-category=agent --events-actionability=action_required",
				"ntm --robot-events --profile=debug",
			},
		},
		{
			Name:        "digest",
			Flag:        "--robot-digest",
			Category:    "attention",
			Description: "Aggregated summary of recent attention events. Returns counts, top items, and category breakdown without waiting. Use for quick status checks; prefer --robot-attention for blocking operator loops.",
			Parameters: []RobotParameter{
				{Name: "profile", Flag: "--profile", Type: "string", Required: false, Default: "operator", Description: "Attention profile: operator, debug, minimal, alerts"},
			},
			Examples: []string{
				"ntm --robot-digest",
				"ntm --robot-digest --profile=minimal",
			},
		},
		{
			Name:        "attention",
			Flag:        "--robot-attention",
			Category:    "attention",
			Description: "The canonical tending primitive: wait until attention is needed, then return a digest with wake reason and next cursor. This is the one obvious way to implement an operator loop. Combines wait + digest semantics with cursor handoff for mechanical replay.",
			Parameters: []RobotParameter{
				{Name: "attention-cursor", Flag: "--attention-cursor", Type: "int", Required: false, Default: "0", Description: "Wait for attention after this cursor"},
				{Name: "attention-session", Flag: "--attention-session", Type: "string", Required: false, Description: "Filter to a specific session"},
				{Name: "attention-mail-to", Flag: "--attention-mail-to", Type: "string", Required: false, Description: "Observe one Agent Mail recipient directly and filter mail events to that recipient in the verified session project, or current project for standalone attention"},
				{Name: "attention-timeout", Flag: "--attention-timeout", Type: "string", Required: false, Default: "5m", Description: "Maximum wait time before returning"},
				{Name: "attention-poll", Flag: "--attention-poll", Type: "string", Required: false, Default: "1s", Description: "Polling interval"},
				{Name: "profile", Flag: "--profile", Type: "string", Required: false, Default: "operator", Description: "Attention profile: operator, debug, minimal, alerts"},
				{Name: "attention-condition", Flag: "--attention-condition", Type: "string", Required: false, Default: "attention", Description: "Which condition to wait for: attention, action_required, mail_pending"},
			},
			Examples: []string{
				"ntm --robot-attention",
				"ntm --robot-attention --attention-cursor=42 --attention-timeout=2m",
				"ntm --robot-attention --attention-session=proj --profile=debug --attention-condition=action_required",
				"ntm --robot-attention --attention-mail-to=BlueLake --attention-condition=mail_pending --attention-cursor=-1",
			},
		},

		// === AGENT CONTROL ===
		{
			Name:        "send",
			Flag:        "--robot-send",
			Category:    "control",
			Description: "Send message to panes atomically. Supports type filtering and tracking.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-send", Type: "string", Required: true, Description: "Session name"},
				{Name: "msg", Flag: "--msg", Type: "string", Required: true, Description: "Message content to send (or use --msg-file)"},
				{Name: "msg-file", Flag: "--msg-file", Type: "string", Required: false, Description: "Read message content from file"},
				{Name: "enter", Flag: "--enter", Type: "bool", Required: false, Description: "Send Enter after paste (default true). Alias: --submit"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type: claude|cc, codex|cod, gemini|gmi, antigravity|agy, grok, omp, oc, cursor, windsurf, aider"},
				{Name: "all", Flag: "--all", Type: "bool", Required: false, Description: "Include user pane (default: agents only)"},
				{Name: "pane", Flag: "--pane", Type: "string", Required: false, Description: "Resolve exactly one N, W.P, or %N pane selector (mutually exclusive with --panes)"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Filter to a set of N, W.P, or %N pane selectors"},
				{Name: "exclude", Flag: "--exclude", Type: "string", Required: false, Description: "Exclude N, W.P, or %N pane selectors"},
				{Name: "delay-ms", Flag: "--delay-ms", Type: "int", Required: false, Description: "Delay between sends (ms)"},
				{Name: "clear-input", Flag: "--clear-input", Type: "bool", Required: false, Description: "Clear residual composer text (agent-specific keys, verified) before typing; recommended after interrupts on codex panes"},
				{Name: "verify-render", Flag: "--verify-render", Type: "bool", Required: false, Description: "Capture bounded before/after output and require rendered delivery evidence"},
				{Name: "with-memory", Flag: "--with-memory", Type: "bool", Required: false, Description: "Inject relevant CM (cass-memory) rules above the message before sending; degrades gracefully when cm is unavailable. Injection metadata is reported as memory_injection"},
				{Name: "track", Flag: "--track", Type: "bool", Required: false, Description: "Combined send+ack: wait for response"},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "30s", Description: "Max wait time when --track is enabled"},
				{Name: "poll", Flag: "--poll", Type: "string", Required: false, Default: "500ms", Description: "Poll interval when --track is enabled"},
				{Name: "op-id", Flag: "--op-id", Type: "string", Required: false, Description: "Durable idempotent operation ID, scoped per session: identical retries replay the recorded outcome without re-sending; conflicting reuse is rejected (IDEMPOTENCY_CONFLICT); per-target admission receipts are returned and queryable via --robot-send-receipt. Not supported with --track"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{
				"ntm --robot-send=proj --msg='Fix auth' --type=claude",
				"ntm --robot-send=proj --msg='Fix auth' --pane=%3",
				"ntm --robot-send=proj --msg-file=/tmp/prompt.txt --type=codex",
				"ntm --robot-send=proj --msg='draft' --enter=false",
				"ntm --robot-send=proj --msg='hello' --track --timeout=30s",
				"ntm --robot-send=proj --msg='deploy' --op-id=deploy-42",
				"ntm --robot-send=proj --msg='Fix auth' --with-memory",
			},
		},
		{
			Name:        "send-receipt",
			Flag:        "--robot-send-receipt",
			Category:    "control",
			Summary:     "Query durable idempotent send/interrupt receipt.",
			Description: "Query the durable receipt of an idempotent --robot-send or --robot-interrupt by operation ID: operation kind, payload digest, byte count, per-target admission states, and the recorded outcome (outcome for sends, interrupt_outcome for interrupts). Receipts survive caller timeouts and crashes.",
			Parameters: []RobotParameter{
				{Name: "operation-id", Flag: "--robot-send-receipt", Type: "string", Required: true, Description: "Operation ID supplied via --op-id to --robot-send or --robot-interrupt (or a REST Idempotency-Key)"},
				{Name: "session", Flag: "--session", Type: "string", Required: false, Description: "Original session; required when the operation ID exists in multiple sessions"},
			},
			Examples: []string{
				"ntm --robot-send-receipt=deploy-42",
			},
		},
		{
			Name:        "action-status",
			Flag:        "--robot-action-status",
			Category:    "control",
			Summary:     "Inspect durable robot operation or wait state.",
			Description: "Inspect the current lifecycle state of any durable robot operation (--op-id / Idempotency-Key) or active --robot-wait handle by request ID: source, kind, status, terminal/cancellable flags, timestamps, and recorded outcome.",
			Parameters: []RobotParameter{
				{Name: "request-id", Flag: "--robot-action-status", Type: "string", Required: false, Description: "Request/operation ID (or pass via --request-id)"},
				{Name: "request-id-flag", Flag: "--request-id", Type: "string", Required: false, Description: "Explicit request/operation ID selector"},
				{Name: "session", Flag: "--session", Type: "string", Required: false, Description: "Original session; ambiguous IDs are refused instead of selecting a newer request"},
			},
			Examples: []string{
				"ntm --robot-action-status=deploy-42",
				"ntm --robot-action-status --request-id=wait-7",
			},
		},
		{
			Name:        "wait-request",
			Flag:        "--robot-wait-request",
			Category:    "control",
			Summary:     "Wait for a durable robot operation to finish.",
			Description: "Block until a durable robot operation or wait handle reaches a terminal state (completed or canceled), or return TIMEOUT when --timeout elapses.",
			Parameters: []RobotParameter{
				{Name: "request-id", Flag: "--robot-wait-request", Type: "string", Required: false, Description: "Request/operation ID (or pass via --request-id)"},
				{Name: "request-id-flag", Flag: "--request-id", Type: "string", Required: false, Description: "Explicit request/operation ID selector"},
				{Name: "session", Flag: "--session", Type: "string", Required: false, Description: "Original session; a running wait stays bound to its initially resolved request"},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "30s", Description: "Maximum wait time before returning TIMEOUT"},
				{Name: "poll", Flag: "--poll", Type: "string", Required: false, Default: "100ms", Description: "Poll interval while waiting"},
			},
			Examples: []string{
				"ntm --robot-wait-request=deploy-42 --timeout=30s",
				"ntm --robot-wait-request --request-id=wait-7 --timeout=10s --poll=100ms",
			},
		},
		{
			Name:        "cancel-request",
			Flag:        "--robot-cancel-request",
			Category:    "control",
			Description: "Cancel a pre-dispatch durable operation claim or an active --robot-wait handle by request ID. Safely refuses with REQUEST_ALREADY_DISPATCHED once pane actuation has begun, or REQUEST_NOT_CANCELLABLE when already terminal.",
			Parameters: []RobotParameter{
				{Name: "request-id", Flag: "--robot-cancel-request", Type: "string", Required: false, Description: "Request/operation ID (or pass via --request-id)"},
				{Name: "request-id-flag", Flag: "--request-id", Type: "string", Required: false, Description: "Explicit request/operation ID selector"},
				{Name: "session", Flag: "--session", Type: "string", Required: false, Description: "Original session; ambiguous IDs are refused before any cancellation"},
			},
			Examples: []string{
				"ntm --robot-cancel-request=deploy-42",
				"ntm --robot-cancel-request --request-id=wait-7",
			},
		},
		{
			Name:        "ack",
			Flag:        "--robot-ack",
			Category:    "control",
			Description: "Watch for agent responses after sending a message.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-ack", Type: "string", Required: true, Description: "Session name"},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "30s", Description: "Max wait time (e.g., 30s, 500ms, 1m)"},
				{Name: "poll", Flag: "--poll", Type: "string", Required: false, Default: "500ms", Description: "Poll interval"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Filter by N, W.P, or %N pane selectors"},
			},
			Examples: []string{"ntm --robot-ack=proj --panes=0.1,%7 --timeout=60s"},
		},
		{
			Name:        "interrupt",
			Flag:        "--robot-interrupt",
			Category:    "control",
			Description: "Send Ctrl+C to stop agents, optionally send a new task.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-interrupt", Type: "string", Required: true, Description: "Session name"},
				{Name: "msg", Flag: "--msg", Type: "string", Required: false, Description: "New task to send after Ctrl+C"},
				{Name: "all", Flag: "--all", Type: "bool", Required: false, Description: "Interrupt all panes including the user pane"},
				{Name: "force", Flag: "--force", Type: "bool", Required: false, Description: "Send Ctrl+C even if an agent already appears ready"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Filter by N, W.P, or %N pane selectors"},
				{Name: "no-wait", Flag: "--no-wait", Type: "bool", Required: false, Description: "Return immediately after Ctrl+C without closed-loop verification"},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "10s", Description: "Max wait for ready state after interrupt"},
				{Name: "op-id", Flag: "--op-id", Type: "string", Required: false, Description: "Durable idempotent operation ID, scoped per session and shared with --robot-send: claimed before any Ctrl+C, so an identical retry (same panes/all/force/message) replays the recorded outcome without interrupting or re-sending the task; conflicting reuse is rejected (IDEMPOTENCY_CONFLICT); the receipt is queryable via --robot-send-receipt"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{
				"ntm --robot-interrupt=proj --msg='Stop and fix bug'",
				"ntm --robot-interrupt=proj --panes=1.0,%7 --force --timeout=15s",
				"ntm --robot-interrupt=proj --msg='Stop and fix bug' --op-id=retask-42",
			},
		},
		{
			Name:        "overlay",
			Flag:        "--robot-overlay",
			Category:    "control",
			Description: "Open the dashboard overlay for human handoff from an agent or operator loop. Runs inside tmux, can resolve the current session automatically, and can pre-focus the attention panel on a specific cursor.",
			Parameters: []RobotParameter{
				{Name: "overlay-session", Flag: "--overlay-session", Type: "string", Required: false, Description: "Session to open. Defaults to the current tmux session when omitted."},
				{Name: "overlay-cursor", Flag: "--overlay-cursor", Type: "int", Required: false, Default: "0", Description: "Pre-focus the overlay attention panel on this cursor"},
				{Name: "overlay-no-wait", Flag: "--overlay-no-wait", Type: "bool", Required: false, Description: "Return after launch instead of blocking until the popup is dismissed"},
			},
			Examples: []string{
				"ntm --robot-overlay --overlay-session=myproject",
				"ntm --robot-overlay --overlay-cursor=42 --overlay-no-wait",
			},
		},
		{
			Name:        "restart-pane",
			Flag:        "--robot-restart-pane",
			Category:    "control",
			Description: "Restart pane processes with tmux respawn-pane -k, optionally scoped by pane or agent type.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-restart-pane", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to restart"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter restart targets by agent type"},
				{Name: "all", Flag: "--all", Type: "bool", Required: false, Description: "Include the user pane when no explicit pane filter is provided"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Validate saved launch dependencies and explicit recovery environment, then preview restart targets without executing"},
				{Name: "restart-bead", Flag: "--restart-bead", Type: "string", Required: false, Description: "Bead id to assign after the restart and use for the synthesized prompt"},
				{Name: "restart-prompt", Flag: "--restart-prompt", Type: "string", Required: false, Description: "Explicit prompt to send after restart; overrides the bead template"},
				{Name: "restart-model", Flag: "--restart-model", Type: "string", Required: false, Description: "Relaunch with a model override using the spawn variant grammar (model or model@effort); claude/codex/gemini panes only, validated before any respawn"},
				{Name: "restart-agent-args", Flag: "--restart-agent-args", Type: "string", Required: false, Description: "Raw arguments appended to the relaunch command after configured args (last-flag-wins)"},
				{Name: "restart-env-file", Flag: "--restart-env-file", Type: "string", Required: false, Description: "Private JSON file supplying exactly the saved launch's omitted environment names for one explicitly selected agent pane; values are never persisted or inferred from ambient environment"},
				{Name: "restart-refresh-launch", Flag: "--restart-refresh-launch", Type: "bool", Required: false, Description: "Render one explicitly selected agent pane's saved launch from its current template, dropping old command-only arguments. Dry-run reports launch_refresh.command_changed without revealing either command."},
				{Name: "restart-working-dir", Flag: "--restart-working-dir", Type: "string", Required: false, Description: "Expected absolute working directory of the replacement process after relaunch for one explicitly selected agent pane whose launcher intentionally changes directories; pre-respawn checks still require the original directory."},
			},
			Examples: []string{
				"ntm --robot-restart-pane=proj --panes=1,2",
				"ntm --robot-restart-pane=proj --type=claude --dry-run",
				"ntm --robot-restart-pane=proj --panes=2 --restart-bead=bd-abc12",
				"ntm --robot-restart-pane=proj --panes=2 --restart-model=gpt-5.6-terra@high",
				"ntm --robot-restart-pane=proj --panes=%7 --restart-env-file=/private/recovery.json --dry-run",
				"ntm --robot-restart-pane=proj --panes=%7 --restart-refresh-launch --dry-run",
				"ntm --robot-restart-pane=proj --panes=%7 --restart-working-dir=/path/to/next-run --dry-run",
			},
		},
		{
			Name:        "exit-cli",
			Flag:        "--robot-exit-cli",
			Category:    "control",
			Description: "Gracefully exit agent CLIs beneath a verified persistent interactive shell. Refuses direct-exec panes before input; reports original process state separately from pane presence and observation failures.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-exit-cli", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors (default: all agent panes)"},
				{Name: "relaunch", Flag: "--relaunch", Type: "bool", Required: false, Description: "Relaunch the agent CLI in the preserved shell and verify boot"},
				{Name: "respawn-shell", Flag: "--respawn-shell", Type: "bool", Required: false, Description: "Replace an exited direct-exec root agent with a fresh interactive shell in the same cwd"},
				{Name: "allow-pane-close", Flag: "--allow-pane-close", Type: "bool", Required: false, Description: "Permit a direct-exec root agent pane to close cleanly upon graceful exit"},
			},
			Examples: []string{
				"ntm --robot-exit-cli=proj --panes=1",
				"ntm --robot-exit-cli=proj --panes=2 --relaunch",
			},
		},
		{
			Name:        "kill-agent",
			Flag:        "--robot-kill-agent",
			Category:    "control",
			Description: "SIGTERM-then-SIGKILL observed agent process lifetimes beneath a verified persistent shell, preserving pane and shell. Cancellation or failed observations stop escalation; structured results distinguish process exit from pane preservation.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-kill-agent", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors (default: all agent panes)"},
				{Name: "relaunch", Flag: "--relaunch", Type: "bool", Required: false, Description: "Relaunch the agent CLI in the preserved shell and verify boot"},
			},
			Examples: []string{
				"ntm --robot-kill-agent=proj --panes=2",
				"ntm --robot-kill-agent=proj --panes=2 --relaunch",
			},
		},
		{
			Name:        "kill-pane",
			Flag:        "--robot-kill-pane",
			Category:    "control",
			Description: "Remove specific panes from a session; the session and sibling panes survive (recovery-ladder Rung 6). Refuses to remove every pane or the user pane without --force.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-kill-pane", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: true, Description: "Comma-separated N, W.P, or %N pane selectors (explicit selection required)"},
				{Name: "force", Flag: "--force", Type: "bool", Required: false, Description: "Allow removing the user pane"},
			},
			Examples: []string{
				"ntm --robot-kill-pane=proj --panes=2",
				"ntm --robot-kill-pane=proj --panes=0 --force",
			},
		},
		{
			Name:        "dialogs",
			Flag:        "--robot-dialogs",
			Category:    "state",
			Summary:     "Classify interactive prompts and dialogs in panes.",
			Description: "Classify in-pane interactive dialogs per pane (trust_prompt, rate_limit_options, usage_overlay, lsp_recommendation, paste_limbo, destructive_confirm, unknown_dialog) with the extracted option list.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-dialogs", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors (default: all agent panes)"},
			},
			Examples: []string{"ntm --robot-dialogs=proj"},
		},
		{
			Name:        "answer-dialog",
			Flag:        "--robot-answer-dialog",
			Category:    "control",
			Description: "Answer a classified dialog by label, verified after the keystrokes. Hard policy: accept-side choices on destructive confirms are refused (POLICY_REFUSED).",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-answer-dialog", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: true, Description: "Exactly one pane selector"},
				{Name: "choice", Flag: "--choice", Type: "string", Required: true, Description: "decline | extra-usage | dismiss | option-K"},
			},
			Examples: []string{
				"ntm --robot-answer-dialog=proj --panes=1 --choice=decline",
				"ntm --robot-answer-dialog=proj --panes=2 --choice=extra-usage",
			},
		},
		{
			Name:        "smart-restart",
			Flag:        "--robot-smart-restart",
			Category:    "control",
			Description: "Safely restart panes after checking whether agents are actively working.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-smart-restart", Type: "string", Required: true, Description: "Session name"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to restart"},
				{Name: "force", Flag: "--force", Type: "bool", Required: false, Description: "Force restart even if an agent appears to be working"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview the restart plan without executing"},
				{Name: "prompt", Flag: "--prompt", Type: "string", Required: false, Description: "Prompt to send after the restart"},
				{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "20", Description: "Lines captured per pane for safety checks"},
				{Name: "verbose", Flag: "--verbose", Type: "bool", Required: false, Description: "Include extra debugging details in the response"},
				{Name: "hard-kill", Flag: "--hard-kill", Type: "bool", Required: false, Description: "Use kill -9 fallback if the normal exit sequence fails"},
				{Name: "hard-kill-only", Flag: "--hard-kill-only", Type: "bool", Required: false, Description: "Skip the normal exit sequence and go straight to kill -9"},
			},
			Examples: []string{
				"ntm --robot-smart-restart=myproject --panes=0.1,%7",
				"ntm --robot-smart-restart=myproject --dry-run --prompt='resume work'",
				"ntm --robot-smart-restart=myproject --panes=2 --hard-kill",
			},
		},
		{
			Name:        "wait",
			Flag:        "--robot-wait",
			Category:    "control",
			Description: "Wait for pane-state, attention-feed, or evidence-backed convergence conditions and return a machine-usable wake result.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-wait", Type: "string", Required: true, Description: "Session name"},
				{Name: "wait-until", Flag: "--wait-until", Type: "string", Required: false, Default: "idle", Description: "Wait condition: idle, complete, generating, healthy, stalled, rate_limited (fires when a pane BECOMES limited), rate_limit_lifted (returns once every target pane is clear of the wall), agent_ready (CLI booted and responsive after relaunch/respawn), converged (requires consecutive complete productivity observations), attention, action_required, mail_pending, mail_ack_required, context_hot, reservation_conflict, file_conflict, session_changed, pane_changed. bead_orphaned remains deliberately unsupported."},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "5m", Description: "Maximum wait time"},
				{Name: "poll", Flag: "--poll", Type: "string", Required: false, Default: "2s", Description: "Polling interval"},
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Filter by N, W.P, or %N pane selectors"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
				{Name: "attention-cursor", Flag: "--attention-cursor", Type: "int", Required: false, Default: "0", Description: "Cursor handoff for attention-feed wait conditions"},
				{Name: "attention-mail-to", Flag: "--attention-mail-to", Type: "string", Required: false, Description: "Observe one Agent Mail recipient directly and limit mail events to that recipient in the verified session project"},
				{Name: "profile", Flag: "--profile", Type: "string", Required: false, Default: "operator", Description: "Attention profile for attention-feed wait conditions"},
				{Name: "any", Flag: "--any", Type: "bool", Required: false, Description: "Wait for ANY agent instead of ALL"},
				{Name: "wait-exit-on-error", Flag: "--wait-exit-on-error", Type: "bool", Required: false, Description: "Exit immediately if ERROR state detected"},
				{Name: "wait-transition", Flag: "--wait-transition", Type: "bool", Required: false, Description: "Require pane-state conditions to leave and re-enter the target state before returning"},
				{Name: "wait-id", Flag: "--wait-id", Type: "string", Required: false, Description: "Durable handle that can be canceled by --robot-wait-cancel"},
				{Name: "productivity-window", Flag: "--productivity-window", Type: "duration", Required: false, Default: "30m", Description: "Observation window for convergence evidence"},
				{Name: "converged-streak", Flag: "--converged-streak", Type: "int", Required: false, Default: "3", Description: "Consecutive converged observations required before waking"},
			},
			Examples: []string{
				"ntm --robot-wait=proj --wait-until=idle",
				"ntm --robot-wait=proj --wait-until=action_required --attention-cursor=42 --profile=operator",
				"ntm --robot-wait=proj --wait-until=idle --wait-transition --timeout=2m --panes=0.1,%7",
				"ntm --robot-wait=proj --wait-until=converged --productivity-window=1h --converged-streak=3",
			},
		},
		{
			Name:        "wait-cancel",
			Flag:        "--robot-wait-cancel",
			Category:    "control",
			Description: "Cancel one active robot wait by its durable wait handle.",
			Parameters: []RobotParameter{
				{Name: "wait-id", Flag: "--robot-wait-cancel", Type: "string", Required: true, Description: "Wait handle supplied to --robot-wait"},
			},
			Examples: []string{
				"ntm --robot-wait-cancel=deployment-idle",
			},
		},
		{
			Name:        "route",
			Flag:        "--robot-route",
			Category:    "control",
			Description: "Get routing recommendation for work distribution.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-route", Type: "string", Required: true, Description: "Session name"},
				{Name: "strategy", Flag: "--strategy", Type: "string", Required: false, Default: "least-loaded", Description: "Strategy: least-loaded, first-available, round-robin, round-robin-available, random, sticky, explicit, affinity (prefers the holder of Agent Mail reservations on files the message names; falls back to least-loaded)"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
				{Name: "exclude", Flag: "--exclude", Type: "string", Required: false, Description: "Exclude panes using comma-separated N, W.P, or %N selectors"},
				{Name: "last-agent", Flag: "--last-agent", Type: "string", Required: false, Description: "Pane ID (%N) of the previously routed agent; anchors sticky and round-robin rotation across stateless invocations"},
				{Name: "msg", Flag: "--msg", Type: "string", Required: false, Description: "Message being routed (or --msg-file); its file paths drive reservation affinity. Required with --strategy=affinity"},
				{Name: "relax", Flag: "--relax", Type: "bool", Required: false, Default: "false", Description: "Relax routing constraints to include THINKING agents when no idle candidate qualifies"},
			},
			Examples: []string{
				"ntm --robot-route=proj --strategy=least-loaded --type=claude --exclude=0",
				"ntm --robot-route=proj --strategy=round-robin --last-agent=%7",
				"ntm --robot-route=proj --strategy=affinity --msg='Fix internal/auth/session.go'",
				"ntm --robot-route=proj --strategy=least-loaded --relax",
			},
		},
		{
			Name:        "assign",
			Flag:        "--robot-assign",
			Category:    "control",
			Description: "Get work distribution recommendations for assigning beads to agents.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-assign", Type: "string", Required: true, Description: "Session name"},
				{Name: "beads", Flag: "--beads", Type: "string", Required: false, Description: "Specific bead IDs to assign (comma-separated)"},
				{Name: "strategy", Flag: "--strategy", Type: "string", Required: false, Default: "simple", Description: "Strategy: simple (sequential pairing), balanced, speed, quality, dependency"},
				{Name: "relax", Flag: "--relax", Type: "bool", Required: false, Default: "false", Description: "Retry an empty scored assignment plan with half its minimum score; preserve availability, context, occupancy, and bead safety gates. Each fallback recommendation includes relaxation provenance. Has no effect on simple sequential pairing. On --robot-route the same flag includes THINKING agents when idle agents are insufficient"},
			},
			Examples: []string{
				"ntm --robot-assign=proj --strategy=speed --beads=bd-abc,bd-xyz",
				"ntm --robot-assign=proj --strategy=quality --relax",
				"ntm --robot-assign=proj --strategy=balanced --relax",
			},
		},
		{
			Name:        "bulk-assign",
			Flag:        "--robot-bulk-assign",
			Category:    "control",
			Description: "Bulk assign beads across idle agents using bv triage or an explicit pane-to-bead map.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-bulk-assign", Type: "string", Required: true, Description: "Session name"},
				{Name: "from-bv", Flag: "--from-bv", Type: "bool", Required: false, Description: "Select beads from bv triage"},
				{Name: "allocation", Flag: "--allocation", Type: "string", Required: false, Description: "Explicit pane-to-bead allocation JSON"},
				{Name: "bulk-strategy", Flag: "--bulk-strategy", Type: "string", Required: false, Default: "impact", Description: "Selection strategy when using --from-bv"},
				{Name: "skip", Flag: "--skip", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to skip"},
				{Name: "template", Flag: "--template", Type: "string", Required: false, Description: "Custom prompt template file"},
				{Name: "bulk-parallel", Flag: "--bulk-parallel", Type: "bool", Required: false, Description: "Execute independent assignment attempts concurrently and join all workers before returning"},
				{Name: "bulk-stagger", Flag: "--bulk-stagger", Type: "duration", Required: false, Default: "0s", Description: "Delay between sequential assignment attempts"},
				{Name: "reserve-files", Flag: "--reserve-files", Type: "bool", Required: false, Default: "true", Description: "Reserve each bead's file scope in Agent Mail after its claim and before dispatch, as ntm assign does: --reservation-paths when given, otherwise the paths named in the bead's title and description. A bead naming no files, or an unavailable Agent Mail, refuses that assignment unclaimed (RESERVATION_REQUIRED); assignments[].reservation reports the scope. --reserve-files=false opts out"},
				{Name: "reservation-paths", Flag: "--reservation-paths", Type: "string", Required: false, Description: "Comma-separated project-relative globs reserved instead of the paths discovered from each bead"},
				{Name: "with-cass", Flag: "--with-cass", Type: "bool", Required: false, Description: "Inject relevant CASS session history above each fresh assignment prompt, queried by the bead's title, labels, and description (default from [cass.context] enabled); degrades gracefully when cass is unavailable. Reported per assignment as cass_injection"},
				{Name: "no-cass", Flag: "--no-cass", Type: "bool", Required: false, Description: "Disable CASS history injection, overriding [cass.context] enabled=true"},
				{Name: "with-memory", Flag: "--with-memory", Type: "bool", Required: false, Description: "Inject relevant CM (cass-memory) rules above each fresh assignment prompt (default from [memory] send_injection); degrades gracefully when cm is unavailable. Reported per assignment as memory_injection"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview assignments without sending prompts"},
			},
			Examples: []string{
				"ntm --robot-bulk-assign=proj --from-bv --bulk-parallel",
				"ntm --robot-bulk-assign=proj --allocation='{\"0.1\":\"bd-abc\"}' --skip=%7 --dry-run",
				"ntm --robot-bulk-assign=proj --from-bv --with-cass --with-memory",
			},
		},

		// === SPAWN ===
		{
			Name:        "spawn",
			Flag:        "--robot-spawn",
			Category:    "spawn",
			Description: "Create session with agents and optionally wait for readiness or assign initial work.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-spawn", Type: "string", Required: true, Description: "Session name to create"},
				{Name: "spawn-cc", Flag: "--spawn-cc", Type: "string", Required: false, Description: "Claude agents: count[:model[:effort]] (effort also as model@effort), e.g. 2 or 2:opus:high"},
				{Name: "spawn-cod", Flag: "--spawn-cod", Type: "string", Required: false, Description: "Codex agents: count[:model[:effort]] (effort also as model@effort), e.g. 1 or 8:gpt-5.3-codex:high"},
				{Name: "spawn-gmi", Flag: "--spawn-gmi", Type: "string", Required: false, Description: "Gemini agents (legacy): count[:model]"},
				{Name: "spawn-agy", Flag: "--spawn-agy", Type: "string", Required: false, Description: "Antigravity (agy) agents: count (model is pinned by config)"},
				{Name: "spawn-grok", Flag: "--spawn-grok", Type: "string", Required: false, Description: "Grok Build agents: count[:model[:effort]]"},
				{Name: "spawn-omp", Flag: "--spawn-omp", Type: "string", Required: false, Description: "Oh My Pi (omp) agents: count[:model[:effort]] (effort maps to omp --thinking; no model = omp's own configured default)"},
				{Name: "spawn-oc", Flag: "--spawn-oc", Type: "string", Required: false, Description: "OpenCode (oc) agents: count[:model], model as provider/model (no model = OpenCode's own default; no effort knob)"},
				{Name: "spawn-ollama", Flag: "--spawn-ollama", Type: "string", Required: false, Description: "Ollama local agents: count[:model] (default model: codellama:latest)"},
				{Name: "spawn-aider", Flag: "--spawn-aider", Type: "string", Required: false, Description: "Aider agents: count[:model]"},
				{Name: "spawn-cursor", Flag: "--spawn-cursor", Type: "string", Required: false, Description: "Cursor Agent CLI (cursor-agent) agents: count[:model]"},
				{Name: "spawn-windsurf", Flag: "--spawn-windsurf", Type: "string", Required: false, Description: "Windsurf agents: count[:model] (requires non-GUI [agents] windsurf override)"},
				{Name: "spawn-pi", Flag: "--spawn-pi", Type: "string", Required: false, Description: "Pi coding agent (pi) agents: count[:model[:effort]] (effort maps to pi --thinking; no model = pi's own configured default)"},
				{Name: "spawn-preset", Flag: "--spawn-preset", Type: "string", Required: false, Description: "Use recipe preset instead of counts"},
				{Name: "spawn-persona", Flag: "--spawn-persona", Type: "string", Required: false, Description: "Persona-defined agents (name or name:count, comma-separated/repeatable)"},
				{Name: "spawn-profile-set", Flag: "--spawn-profile-set", Type: "string", Required: false, Description: "Predefined persona profile set (e.g. backend-team, review-team)"},
				{Name: "spawn-worktrees", Flag: "--spawn-worktrees", Type: "bool", Required: false, Description: "Enable isolated git worktree per spawned agent"},
				{Name: "spawn-worktree-name", Flag: "--spawn-worktree-name", Type: "string", Required: false, Description: "Override worktree directory name (single-agent spawns only)"},
				{Name: "spawn-no-hooks", Flag: "--spawn-no-hooks", Type: "bool", Required: false, Description: "Disable pre-spawn and post-spawn command hooks"},
				{Name: "spawn-no-recovery", Flag: "--spawn-no-recovery", Type: "bool", Required: false, Description: "Disable automatic session handoff injection. Otherwise enabled recovery prefixes the initial prompt or assignment after readiness; recovery.delivered_to reports confirmed dispatches"},
				{Name: "spawn-no-user", Flag: "--spawn-no-user", Type: "bool", Required: false, Description: "Skip user pane creation"},
				{Name: "spawn-wait", Flag: "--spawn-wait", Type: "bool", Required: false, Description: "Wait for agents to show ready state before returning"},
				{Name: "timeout", Flag: "--timeout", Type: "string", Required: false, Default: "30s", Description: "Max wait for ready state when --spawn-wait is enabled"},
				{Name: "spawn-dir", Flag: "--spawn-dir", Type: "string", Required: false, Description: "Working directory for session"},
				{Name: "spawn-label", Flag: "--spawn-label", Type: "string", Required: false, Description: "Goal label for multi-session support (creates SESSION--LABEL)"},
				{Name: "spawn-assign-work", Flag: "--spawn-assign-work", Type: "bool", Required: false, Description: "Claim and assign ready work during spawn. Each fresh work prompt is enriched like --robot-bulk-assign (--with-cass/--no-cass/--with-memory over [cass.context]/[memory]) and reported per assignment as cass_injection/memory_injection"},
				{Name: "strategy", Flag: "--strategy", Type: "string", Required: false, Default: "top-n", Description: "Assignment strategy when --spawn-assign-work is enabled: top-n, diverse, dependency-aware, skill-matched"},
				{Name: "spawn-prompt", Flag: "--spawn-prompt", Type: "string", Required: false, Description: "Initial prompt delivered to every agent after the readiness wait (implies --spawn-wait) through robot send's dispatch path; prefixes each work prompt with --spawn-assign-work. Outcomes in prompt_deliveries[]"},
				{Name: "spawn-prompt-file", Flag: "--spawn-prompt-file", Type: "string", Required: false, Description: "Read the --spawn-prompt text from a file, or stdin with '-'"},
				{Name: "spawn-stagger-mode", Flag: "--spawn-stagger-mode", Type: "string", Required: false, Description: "Pace prompt delivery between agents: none, fixed, or smart (learned rate-limit delay); default [spawn] stagger_mode, else none. Plan in stagger.schedule[]"},
				{Name: "spawn-stagger-delay", Flag: "--spawn-stagger-delay", Type: "duration", Required: false, Description: "Interval between consecutive agents for --spawn-stagger-mode=fixed (0-5m); default [spawn] stagger_delay, else 30s"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{
				"ntm --robot-spawn=myproject --spawn-cc=2 --spawn-cod=1 --spawn-wait --timeout=30s",
				"ntm --robot-spawn=myproject --spawn-cod=8:gpt-5.3-codex:high",
				"ntm --robot-spawn=myproject --spawn-grok=1",
				"ntm --robot-spawn=myproject --spawn-omp=8 --spawn-no-user --spawn-wait",
				"ntm --robot-spawn=myproject --spawn-oc=2:opencode/big-pickle --spawn-wait",
				"ntm --robot-spawn=myproject --spawn-pi=2 --spawn-cursor=1 --spawn-aider=1 --spawn-ollama=1:qwen2.5-coder:32b",
				"ntm --robot-spawn=myproject --spawn-preset=standard",
				"ntm --robot-spawn=myproject --spawn-label=frontend --spawn-cc=3",
				"ntm --robot-spawn=myproject --spawn-assign-work --strategy=dependency-aware",
				"ntm --robot-spawn=myproject --spawn-cc=3 --spawn-prompt='Read AGENTS.md, then pick ready work' --spawn-stagger-mode=fixed --spawn-stagger-delay=90s",
			},
		},
		{
			Name:        "agent-names",
			Flag:        "--robot-agent-names",
			Category:    "state",
			Description: "Get stable agent-name mappings for a session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-agent-names", Type: "string", Required: true, Description: "Session name"},
			},
			Examples: []string{"ntm --robot-agent-names=myproject"},
		},
		{
			Name:        "controller-spawn",
			Flag:        "--robot-controller-spawn",
			Category:    "spawn",
			Description: "Launch a controller agent pane inside an existing session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-controller-spawn", Type: "string", Required: true, Description: "Session name"},
				{Name: "controller-agent-type", Flag: "--controller-agent-type", Type: "string", Required: false, Default: "cc", Description: "Controller agent type: cc, cod, gmi"},
				{Name: "controller-prompt", Flag: "--controller-prompt", Type: "string", Required: false, Description: "Custom initial prompt file"},
				{Name: "controller-no-prompt", Flag: "--controller-no-prompt", Type: "bool", Required: false, Description: "Skip sending the initial prompt"},
			},
			Examples: []string{
				"ntm --robot-controller-spawn=proj",
				"ntm --robot-controller-spawn=proj --controller-agent-type=cod --controller-no-prompt",
			},
		},
		{
			Name:        "context-inject",
			Flag:        "--robot-context-inject",
			Category:    "control",
			Description: "Inject project context files such as AGENTS.md and README.md into agent panes.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-context-inject", Type: "string", Required: true, Description: "Session name"},
				{Name: "inject-files", Flag: "--inject-files", Type: "string", Required: false, Description: "Comma-separated files to inject"},
				{Name: "inject-max-bytes", Flag: "--inject-max-bytes", Type: "int", Required: false, Default: "0", Description: "Max content size in bytes (0 = unlimited)"},
				{Name: "inject-all", Flag: "--inject-all", Type: "bool", Required: false, Description: "Include the user pane"},
				{Name: "pane", Flag: "--pane", Type: "string", Required: false, Description: "Inject only into a specific pane using N, W.P, or %N selector (multi-window safe; conflicts with --inject-pane)"},
				{Name: "inject-pane", Flag: "--inject-pane", Type: "int", Required: false, Default: "-1", Description: "Legacy bare pane index to inject; rejected if ambiguous across windows"},
				{Name: "inject-dry-run", Flag: "--inject-dry-run", Type: "bool", Required: false, Description: "Preview without sending content"},
			},
			Examples: []string{
				"ntm --robot-context-inject=myproject",
				"ntm --robot-context-inject=myproject --inject-files=AGENTS.md,README.md --inject-dry-run",
			},
		},
		{
			Name:              "ensemble_spawn",
			Flag:              "--robot-ensemble-spawn",
			Category:          "ensemble",
			Description:       "Spawn a reasoning ensemble session with mode assignments.",
			Unavailable:       !ensembleSpawnAvailable,
			UnavailableReason: ensembleSpawnUnavailableReason,
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-ensemble-spawn", Type: "string", Required: true, Description: "Session name to create"},
				{Name: "preset", Flag: "--preset", Type: "string", Required: false, Description: "Ensemble preset name (required unless --modes is set)"},
				{Name: "modes", Flag: "--modes", Type: "string", Required: false, Description: "Explicit mode IDs or codes (comma-separated)"},
				{Name: "question", Flag: "--question", Type: "string", Required: true, Description: "Question for the ensemble to analyze"},
				{Name: "agents", Flag: "--agents", Type: "string", Required: false, Description: "Agent mix (e.g., cc=2,cod=1,gmi=1)"},
				{Name: "assignment", Flag: "--assignment", Type: "string", Required: false, Default: "affinity", Description: "Assignment strategy: round-robin, affinity, category, explicit"},
				{Name: "allow-advanced", Flag: "--allow-advanced", Type: "bool", Required: false, Description: "Allow advanced/experimental modes"},
				{Name: "budget-total", Flag: "--budget-total", Type: "int", Required: false, Description: "Override total token budget"},
				{Name: "budget-per-agent", Flag: "--budget-per-agent", Type: "int", Required: false, Description: "Override per-agent token cap"},
				{Name: "no-cache", Flag: "--no-cache", Type: "bool", Required: false, Description: "Bypass context pack cache"},
				{Name: "project", Flag: "--project", Type: "string", Required: false, Description: "Project directory override"},
			},
			Examples: []string{
				"ntm --robot-ensemble-spawn=myproject --preset=project-diagnosis --question='Review architecture'",
				"ntm --robot-ensemble-spawn=myproject --modes=A1,B13 --allow-advanced --question='Analyze risks'",
			},
		},
		{
			Name:        "recipes",
			Flag:        "--robot-recipes",
			Category:    "spawn",
			Description: "List available spawn recipes/presets.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-recipes"},
		},

		// === BEADS MANAGEMENT ===
		{
			Name:        "beads-list",
			Flag:        "--robot-beads-list",
			Category:    "beads",
			Description: "List beads with filtering options.",
			Parameters: []RobotParameter{
				{Name: "beads-status", Flag: "--beads-status", Type: "string", Required: false, Description: "Filter by status: open, in_progress, closed, blocked"},
				{Name: "beads-priority", Flag: "--beads-priority", Type: "string", Required: false, Description: "Filter by priority: 0-4 or P0-P4"},
				{Name: "beads-assignee", Flag: "--beads-assignee", Type: "string", Required: false, Description: "Filter by assignee"},
				{Name: "beads-type", Flag: "--beads-type", Type: "string", Required: false, Description: "Filter by type: task, bug, feature, epic, chore"},
				{Name: "beads-limit", Flag: "--beads-limit", Type: "int", Required: false, Default: "20", Description: "Max beads to return"},
			},
			Examples: []string{"ntm --robot-beads-list --beads-status=open --beads-priority=1"},
		},
		{
			Name:        "bead-claim",
			Flag:        "--robot-bead-claim",
			Category:    "beads",
			Description: "Claim a bead for work.",
			Parameters: []RobotParameter{
				{Name: "bead-id", Flag: "--robot-bead-claim", Type: "string", Required: true, Description: "Bead ID to claim"},
				{Name: "bead-assignee", Flag: "--bead-assignee", Type: "string", Required: false, Description: "Assignee name"},
			},
			Examples: []string{"ntm --robot-bead-claim=bd-abc123 --bead-assignee=agent1"},
		},
		{
			Name:        "bead-create",
			Flag:        "--robot-bead-create",
			Category:    "beads",
			Description: "Create a new bead.",
			Parameters: []RobotParameter{
				{Name: "bead-title", Flag: "--bead-title", Type: "string", Required: true, Description: "Title for new bead"},
				{Name: "bead-type", Flag: "--bead-type", Type: "string", Required: false, Default: "task", Description: "Type: task, bug, feature, epic, chore"},
				{Name: "bead-priority", Flag: "--bead-priority", Type: "int", Required: false, Default: "2", Description: "Priority 0-4 (0=critical, 4=backlog)"},
				{Name: "bead-description", Flag: "--bead-description", Type: "string", Required: false, Description: "Description"},
				{Name: "bead-labels", Flag: "--bead-labels", Type: "string", Required: false, Description: "Comma-separated labels"},
				{Name: "bead-depends-on", Flag: "--bead-depends-on", Type: "string", Required: false, Description: "Comma-separated dependency bead IDs"},
			},
			Examples: []string{"ntm --robot-bead-create --bead-title='Fix auth bug' --bead-type=bug --bead-priority=1"},
		},
		{
			Name:        "bead-show",
			Flag:        "--robot-bead-show",
			Category:    "beads",
			Description: "Show bead details.",
			Parameters: []RobotParameter{
				{Name: "bead-id", Flag: "--robot-bead-show", Type: "string", Required: true, Description: "Bead ID to show"},
			},
			Examples: []string{"ntm --robot-bead-show=bd-abc123"},
		},
		{
			Name:        "bead-close",
			Flag:        "--robot-bead-close",
			Category:    "beads",
			Description: "Close a bead.",
			Parameters: []RobotParameter{
				{Name: "bead-id", Flag: "--robot-bead-close", Type: "string", Required: true, Description: "Bead ID to close"},
				{Name: "bead-close-reason", Flag: "--bead-close-reason", Type: "string", Required: false, Description: "Reason for closing"},
			},
			Examples: []string{"ntm --robot-bead-close=bd-abc123 --bead-close-reason='Completed'"},
		},

		// === BV INTEGRATION ===
		{
			Name:        "plan",
			Flag:        "--robot-plan",
			Category:    "bv",
			Description: "Get bv execution plan with parallelizable tracks.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-plan"},
		},
		{
			Name:        "triage",
			Flag:        "--robot-triage",
			Category:    "bv",
			Description: "Get bv triage analysis with recommendations, quick wins, and blockers.",
			Parameters: []RobotParameter{
				{Name: "triage-limit", Flag: "--triage-limit", Type: "int", Required: false, Default: "10", Description: "Max recommendations per category"},
			},
			Examples: []string{"ntm --robot-triage --triage-limit=20"},
		},
		{
			Name:        "graph",
			Flag:        "--robot-graph",
			Category:    "bv",
			Description: "Get dependency graph insights.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-graph"},
		},
		{
			Name:        "forecast",
			Flag:        "--robot-forecast",
			Category:    "bv",
			Description: "Get ETA predictions from bv.",
			Parameters: []RobotParameter{
				{Name: "target", Flag: "--robot-forecast", Type: "string", Required: true, Description: "Issue ID or 'all'"},
			},
			Examples: []string{"ntm --robot-forecast=bd-123", "ntm --robot-forecast=all"},
		},
		{
			Name:        "suggest",
			Flag:        "--robot-suggest",
			Category:    "bv",
			Description: "Get hygiene suggestions from bv.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-suggest"},
		},
		{
			Name:        "impact",
			Flag:        "--robot-impact",
			Category:    "bv",
			Description: "Get file impact analysis from bv.",
			Parameters: []RobotParameter{
				{Name: "file", Flag: "--robot-impact", Type: "string", Required: true, Description: "File path to analyze"},
			},
			Examples: []string{"ntm --robot-impact=internal/cli/root.go"},
		},
		{
			Name:        "search",
			Flag:        "--robot-search",
			Category:    "bv",
			Description: "Run semantic search against beads via bv.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-search", Type: "string", Required: true, Description: "Search query"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "20", Description: "Max results"},
			},
			Examples: []string{"ntm --robot-search='auth error' --limit=10"},
		},
		{
			Name:        "label-attention",
			Flag:        "--robot-label-attention",
			Category:    "bv",
			Description: "Get attention-ranked labels from bv.",
			Parameters: []RobotParameter{
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "10", Description: "Max labels to return"},
			},
			Examples: []string{"ntm --robot-label-attention --limit=20"},
		},
		{
			Name:        "label-flow",
			Flag:        "--robot-label-flow",
			Category:    "bv",
			Description: "Get cross-label dependency flow from bv.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-label-flow"},
		},
		{
			Name:        "label-health",
			Flag:        "--robot-label-health",
			Category:    "bv",
			Description: "Get per-label health metrics from bv.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-label-health"},
		},
		{
			Name:        "file-beads",
			Flag:        "--robot-file-beads",
			Category:    "bv",
			Description: "Get bead mappings for a file from bv.",
			Parameters: []RobotParameter{
				{Name: "file", Flag: "--robot-file-beads", Type: "string", Required: true, Description: "File path to analyze"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "10", Description: "Max bead mappings"},
			},
			Examples: []string{"ntm --robot-file-beads=internal/cli/root.go --limit=10"},
		},
		{
			Name:        "file-hotspots",
			Flag:        "--robot-file-hotspots",
			Category:    "bv",
			Description: "Get file hotspot analysis from bv.",
			Parameters: []RobotParameter{
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "10", Description: "Max hotspots"},
			},
			Examples: []string{"ntm --robot-file-hotspots --limit=10"},
		},
		{
			Name:        "file-relations",
			Flag:        "--robot-file-relations",
			Category:    "bv",
			Description: "Get file co-change relations from bv.",
			Parameters: []RobotParameter{
				{Name: "file", Flag: "--robot-file-relations", Type: "string", Required: true, Description: "File path to analyze"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "10", Description: "Max relations"},
				{Name: "threshold", Flag: "--threshold", Type: "float", Required: false, Default: "0.0", Description: "Minimum relation weight"},
			},
			Examples: []string{"ntm --robot-file-relations=internal/cli/root.go --limit=10"},
		},

		// === CASS INTEGRATION ===
		{
			Name:        "cass-search",
			Flag:        "--robot-cass-search",
			Category:    "cass",
			Description: "Search past agent conversations.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-cass-search", Type: "string", Required: true, Description: "Search query"},
			},
			Examples: []string{"ntm --robot-cass-search='authentication error'"},
		},
		{
			Name:        "cass-context",
			Flag:        "--robot-cass-context",
			Category:    "cass",
			Description: "Get relevant past context for a task.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-cass-context", Type: "string", Required: true, Description: "Task description"},
			},
			Examples: []string{"ntm --robot-cass-context='how to implement auth'"},
		},
		{
			Name:        "cass-status",
			Flag:        "--robot-cass-status",
			Category:    "cass",
			Description: "Get CASS health and statistics.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-cass-status"},
		},
		{
			Name:        "cass-insights",
			Flag:        "--robot-cass-insights",
			Category:    "cass",
			Description: "Get CASS session counts per agent and workspace over a recent window.",
			Parameters: []RobotParameter{
				{Name: "since", Flag: "--since", Type: "string", Required: false, Default: "7d", Description: "Window to aggregate, e.g. 7d, 30d"},
			},
			Examples: []string{"ntm --robot-cass-insights", "ntm --robot-cass-insights --since=30d"},
		},

		// === PIPELINE ===
		{
			Name:        "sequence",
			Flag:        "--robot-sequence",
			Category:    "pipeline",
			Description: "Manage durable per-pane prompt sequences.",
			Parameters: []RobotParameter{
				{Name: "name", Flag: "--robot-sequence", Type: "string", Required: true, Description: "Sequence name"},
				{Name: "action", Flag: "--sequence-action", Type: "string", Required: false, Default: "next", Description: "Sequence action: create, next, or advance"},
				{Name: "pane", Flag: "--sequence-pane", Type: "string", Required: false, Description: "Stable pane ID or canonical pane address; required for next and advance"},
				{Name: "steps", Flag: "--sequence-steps", Type: "string", Required: false, Description: "JSON array of ordered prompts; required for create"},
			},
			Examples: []string{
				"ntm --robot-sequence=review --sequence-action=create --sequence-steps='[\"inspect\",\"challenge\"]'",
				"ntm --robot-sequence=review --sequence-pane=%7",
				"ntm --robot-sequence=review --sequence-action=advance --sequence-pane=%7",
			},
		},
		{
			Name:        "pipeline-run",
			Flag:        "--robot-pipeline-run",
			Category:    "pipeline",
			Description: "Run a workflow pipeline.",
			Parameters: []RobotParameter{
				{Name: "workflow", Flag: "--robot-pipeline-run", Type: "string", Required: true, Description: "Workflow file path"},
				{Name: "pipeline-session", Flag: "--pipeline-session", Type: "string", Required: true, Description: "Tmux session for execution"},
				{Name: "pipeline-vars", Flag: "--pipeline-vars", Type: "string", Required: false, Description: "JSON variables for pipeline"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Validate without executing"},
				{Name: "pipeline-background", Flag: "--pipeline-background", Type: "bool", Required: false, Description: "Run in background"},
			},
			Examples: []string{"ntm --robot-pipeline-run=workflow.yaml --pipeline-session=proj --dry-run"},
		},
		{
			Name:        "pipeline-status",
			Flag:        "--robot-pipeline",
			Category:    "pipeline",
			Description: "Get pipeline status.",
			Parameters: []RobotParameter{
				{Name: "run-id", Flag: "--robot-pipeline", Type: "string", Required: true, Description: "Pipeline run ID"},
			},
			Examples: []string{"ntm --robot-pipeline=run-20241230-123456-abcd"},
		},
		{
			Name:        "pipeline-list",
			Flag:        "--robot-pipeline-list",
			Category:    "pipeline",
			Description: "List all tracked pipelines.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-pipeline-list"},
		},
		{
			Name:        "pipeline-cancel",
			Flag:        "--robot-pipeline-cancel",
			Category:    "pipeline",
			Description: "Cancel a running pipeline.",
			Parameters: []RobotParameter{
				{Name: "run-id", Flag: "--robot-pipeline-cancel", Type: "string", Required: true, Description: "Pipeline run ID to cancel"},
			},
			Examples: []string{"ntm --robot-pipeline-cancel=run-20241230-123456-abcd"},
		},

		// === UTILITY ===
		{
			Name:        "help",
			Flag:        "--robot-help",
			Category:    "utility",
			Description: "Get human-readable AI agent help documentation.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-help"},
		},
		{
			Name:        "version",
			Flag:        "--robot-version",
			Category:    "utility",
			Description: "Get ntm version, commit, and build info.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-version"},
		},
		{
			Name:        "capabilities",
			Flag:        "--robot-capabilities",
			Category:    "utility",
			Description: "Discover robot commands, optionally filtered or projected into a compact token-efficient catalog.",
			Parameters: []RobotParameter{
				{Name: "capability-command", Flag: "--capability-command", Type: "string", Required: false, Description: "Exact command name or flag"},
				{Name: "capability-category", Flag: "--capability-category", Type: "string", Required: false, Description: "Exact category"},
				{Name: "capability-search", Flag: "--capability-search", Type: "string", Required: false, Description: "Case-insensitive metadata search"},
				{Name: "capability-compact", Flag: "--capability-compact", Type: "bool", Required: false, Default: "false", Description: "Omit verbose surface, parameter, example, transport, and attention metadata"},
			},
			Examples: []string{
				"ntm --robot-capabilities --capability-compact",
				"ntm --robot-capabilities --capability-command=send --capability-compact",
				"ntm --robot-capabilities --capability-category=control",
				"ntm --robot-capabilities --capability-search=interrupt",
			},
		},
		{
			Name:        "schema",
			Flag:        "--robot-schema",
			Category:    "utility",
			Description: "Generate JSON Schema for a robot response type. Use TYPE=all to emit every available schema.",
			Parameters: []RobotParameter{
				{Name: "type", Flag: "--robot-schema", Type: "string", Required: true, Description: "Schema type name or all"},
			},
			Examples: []string{
				"ntm --robot-schema=status",
				"ntm --robot-schema=all",
			},
		},
		{
			Name:        "docs",
			Flag:        "--robot-docs",
			Category:    "utility",
			Description: "Get documentation for a topic in JSON format. Topics: quickstart, commands, examples, exit-codes.",
			Parameters: []RobotParameter{
				{Name: "topic", Flag: "--robot-docs", Type: "string", Required: false, Default: "", Description: "Documentation topic. Empty returns topic index."},
			},
			Examples: []string{
				"ntm --robot-docs=\"\"",
				"ntm --robot-docs=quickstart",
				"ntm --robot-docs=exit-codes",
			},
		},
		{
			Name:        "tools",
			Flag:        "--robot-tools",
			Category:    "utility",
			Description: "Get tool inventory and health status.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-tools"},
		},
		{
			Name:        "acfs-status",
			Flag:        "--robot-acfs-status",
			Category:    "utility",
			Description: "Get setup status via ACFS (core tool availability).",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-acfs-status"},
		},
		{
			Name:        "setup-status",
			Flag:        "--robot-setup",
			Category:    "utility",
			Description: "Alias for --robot-acfs-status.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-setup"},
		},
		{
			Name:        "default-prompts",
			Flag:        "--robot-default-prompts",
			Category:    "utility",
			Description: "Get configured per-agent-type default prompts.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-default-prompts"},
		},
		{
			Name:        "profile-list",
			Flag:        "--robot-profile-list",
			Category:    "utility",
			Description: "List saved session profiles.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-profile-list"},
		},
		{
			Name:        "profile-show",
			Flag:        "--robot-profile-show",
			Category:    "utility",
			Description: "Show a saved session profile by name.",
			Parameters: []RobotParameter{
				{Name: "profile", Flag: "--robot-profile-show", Type: "string", Required: true, Description: "Profile name"},
			},
			Examples: []string{"ntm --robot-profile-show=myproject"},
		},
		{
			Name:        "jfp-status",
			Flag:        "--robot-jfp-status",
			Category:    "utility",
			Description: "Get JeffreysPrompts (JFP) health status.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-jfp-status"},
		},
		{
			Name:        "jfp-list",
			Flag:        "--robot-jfp-list",
			Category:    "utility",
			Description: "List JFP prompts (optionally filtered by category/tag).",
			Parameters: []RobotParameter{
				{Name: "category", Flag: "--category", Type: "string", Required: false, Description: "Filter by category"},
				{Name: "tag", Flag: "--tag", Type: "string", Required: false, Description: "Filter by tag"},
			},
			Examples: []string{"ntm --robot-jfp-list", "ntm --robot-jfp-list --category=debugging"},
		},
		{
			Name:        "jfp-search",
			Flag:        "--robot-jfp-search",
			Category:    "utility",
			Description: "Search JFP prompts by query.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-jfp-search", Type: "string", Required: true, Description: "Search query"},
			},
			Examples: []string{"ntm --robot-jfp-search='debugging'"},
		},
		{
			Name:        "jfp-show",
			Flag:        "--robot-jfp-show",
			Category:    "utility",
			Description: "Show a JFP prompt by ID.",
			Parameters: []RobotParameter{
				{Name: "id", Flag: "--robot-jfp-show", Type: "string", Required: true, Description: "Prompt ID"},
			},
			Examples: []string{"ntm --robot-jfp-show=prompt-123"},
		},
		{
			Name:        "jfp-suggest",
			Flag:        "--robot-jfp-suggest",
			Category:    "utility",
			Description: "Get JFP prompt suggestions for a task.",
			Parameters: []RobotParameter{
				{Name: "task", Flag: "--robot-jfp-suggest", Type: "string", Required: true, Description: "Task description"},
			},
			Examples: []string{"ntm --robot-jfp-suggest='build a REST API'"},
		},
		{
			Name:        "jfp-categories",
			Flag:        "--robot-jfp-categories",
			Category:    "utility",
			Description: "List JFP categories with counts.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-jfp-categories"},
		},
		{
			Name:        "jfp-tags",
			Flag:        "--robot-jfp-tags",
			Category:    "utility",
			Description: "List JFP tags with counts.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-jfp-tags"},
		},
		{
			Name:        "jfp-bundles",
			Flag:        "--robot-jfp-bundles",
			Category:    "utility",
			Description: "List JFP bundles.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-jfp-bundles"},
		},
		{
			Name:        "jfp-export",
			Flag:        "--robot-jfp-export",
			Category:    "utility",
			Description: "Export JFP prompt(s) by ID.",
			Parameters: []RobotParameter{
				{Name: "ids", Flag: "--robot-jfp-export", Type: "string", Required: true, Description: "Prompt ID(s), comma-separated"},
				{Name: "format", Flag: "--jfp-format", Type: "string", Required: false, Description: "Export format (skill or md)"},
			},
			Examples: []string{"ntm --robot-jfp-export=prompt-123", "ntm --robot-jfp-export=prompt-123 --jfp-format=md"},
		},
		{
			Name:        "jfp-update",
			Flag:        "--robot-jfp-update",
			Category:    "utility",
			Description: "Update JFP registry cache.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-jfp-update"},
		},
		{
			Name:        "ms-search",
			Flag:        "--robot-ms-search",
			Category:    "utility",
			Description: "Search Meta Skill catalog.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-ms-search", Type: "string", Required: true, Description: "Search query"},
			},
			Examples: []string{"ntm --robot-ms-search='commit workflow'"},
		},
		{
			Name:        "ms-show",
			Flag:        "--robot-ms-show",
			Category:    "utility",
			Description: "Show Meta Skill details by ID.",
			Parameters: []RobotParameter{
				{Name: "id", Flag: "--robot-ms-show", Type: "string", Required: true, Description: "Skill ID"},
			},
			Examples: []string{"ntm --robot-ms-show=commit-and-release"},
		},
		{
			Name:        "dcg-status",
			Flag:        "--robot-dcg-status",
			Category:    "utility",
			Description: "Show DCG status and configuration.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-dcg-status"},
		},
		{
			Name:        "dcg-check",
			Flag:        "--robot-dcg-check",
			Category:    "utility",
			Description: "Preflight a shell command via DCG (no execution). Aliases: --robot-guard, --cmd.",
			Parameters: []RobotParameter{
				{Name: "command", Flag: "--command", Type: "string", Required: true, Description: "Shell command to preflight"},
			},
			Examples: []string{"ntm --robot-dcg-check --command='rm -rf /tmp'"},
		},
		{
			Name:        "preflight",
			Flag:        "--robot-preflight",
			Category:    "utility",
			Description: "Lint and validate a prompt for secrets, destructive commands, PII, and oversize limits before sending.",
			Parameters: []RobotParameter{
				{Name: "prompt", Flag: "--robot-preflight", Type: "string", Required: false, Description: "Prompt text to validate (or omit when using --preflight-file)"},
				{Name: "preflight-strict", Flag: "--preflight-strict", Type: "bool", Required: false, Default: "false", Description: "Escalate all preflight warnings to blocking errors"},
				{Name: "preflight-file", Flag: "--preflight-file", Type: "string", Required: false, Description: "Read prompt text from file path, or '-' for stdin"},
			},
			Examples: []string{
				"ntm --robot-preflight='fix the bug in auth.go'",
				"ntm --robot-preflight='rm -rf /tmp/cache' --preflight-strict",
				"ntm --robot-preflight --preflight-file=prompt.txt",
			},
		},
		{
			Name:        "safety-simulate",
			Flag:        "--robot-safety-simulate",
			Category:    "utility",
			Description: "Simulate a multi-step command plan against the NTM safety policy without executing any command.",
			Parameters: []RobotParameter{
				{Name: "command", Flag: "--command", Type: "string", Required: false, Description: "Single command to simulate"},
				{Name: "step", Flag: "--step", Type: "string", Required: false, Description: "Command step to simulate; repeat for multi-step plans"},
			},
			Examples: []string{
				"ntm --robot-safety-simulate --command='git reset --hard HEAD~1'",
				"ntm --robot-safety-simulate --step='git status' --step='git reset --hard HEAD~1'",
			},
		},
		{
			Name:        "policy-decisions",
			Flag:        "--robot-policy-decisions",
			Category:    "utility",
			Description: "List durable policy and operator audit decisions from the runtime state store.",
			Parameters: []RobotParameter{
				{Name: "entity_type", Flag: "--policy-entity-type", Type: "string", Required: false, Description: "Filter decisions by entity type (e.g. attention_item, approval)"},
				{Name: "entity_id", Flag: "--policy-entity-id", Type: "string", Required: false, Description: "Filter decisions by entity ID"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Description: "Maximum decisions to return (default 100)"},
			},
			Examples: []string{
				"ntm --robot-policy-decisions",
				"ntm --robot-policy-decisions --policy-entity-type=attention_item --limit=25",
			},
		},
		{
			Name:        "slb-pending",
			Flag:        "--robot-slb-pending",
			Category:    "utility",
			Description: "List pending SLB approval requests.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-slb-pending"},
		},
		{
			Name:        "slb-approve",
			Flag:        "--robot-slb-approve",
			Category:    "utility",
			Description: "Approve an SLB request by ID, signed by the reviewer session in SLB_SESSION_ID/SLB_SESSION_KEY.",
			Parameters: []RobotParameter{
				{Name: "id", Flag: "--robot-slb-approve", Type: "string", Required: true, Description: "Request ID"},
			},
			Examples: []string{"ntm --robot-slb-approve=req-123"},
		},
		{
			Name:        "slb-deny",
			Flag:        "--robot-slb-deny",
			Category:    "utility",
			Description: "Reject an SLB request by ID, signed by the reviewer session in SLB_SESSION_ID/SLB_SESSION_KEY.",
			Parameters: []RobotParameter{
				{Name: "id", Flag: "--robot-slb-deny", Type: "string", Required: true, Description: "Request ID"},
				{Name: "reason", Flag: "--reason", Type: "string", Required: true, Description: "Rejection reason (slb requires one)"},
			},
			Examples: []string{"ntm --robot-slb-deny=req-123 --reason='Too risky'"},
		},
		{
			Name:        "ru-sync",
			Flag:        "--robot-ru-sync",
			Category:    "utility",
			Description: "Run ru sync and return JSON summary.",
			Parameters: []RobotParameter{
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{
				"ntm --robot-ru-sync",
				"ntm --robot-ru-sync --dry-run",
			},
		},
		{
			Name:        "giil-fetch",
			Flag:        "--robot-giil-fetch",
			Category:    "utility",
			Description: "Download image from share URL via giil and return JSON metadata.",
			Parameters: []RobotParameter{
				{Name: "url", Flag: "--robot-giil-fetch", Type: "string", Required: true, Description: "Share URL (iCloud, Dropbox, Google Photos, Google Drive)"},
			},
			Examples: []string{
				"ntm --robot-giil-fetch=https://share.icloud.com/photos/abc123",
			},
		},
		{
			Name:        "env",
			Flag:        "--robot-env",
			Category:    "utility",
			Description: "Get environment details for agent operation for a session or the global environment.",
			Parameters: []RobotParameter{
				{Name: "target", Flag: "--robot-env", Type: "string", Required: true, Description: "Session name or global"},
			},
			Examples: []string{
				"ntm --robot-env=myproject",
				"ntm --robot-env=global",
			},
		},
		{
			Name:        "mail-check",
			Flag:        "--robot-mail-check",
			Category:    "utility",
			Description: "Check Agent Mail inboxes with filtering by project, agent, thread, or urgency.",
			Parameters: []RobotParameter{
				{Name: "mail-project", Flag: "--mail-project", Type: "string", Required: true, Description: "Project name for the mail check"},
				{Name: "mail-agent", Flag: "--mail-agent", Type: "string", Required: false, Description: "Filter to a specific agent inbox; omit to aggregate project agents"},
				{Name: "thread", Flag: "--thread", Type: "string", Required: false, Description: "Filter to a specific thread"},
				{Name: "mail-status", Flag: "--mail-status", Type: "string", Required: false, Description: "Filter by read status: read, unread, all"},
				{Name: "include-bodies", Flag: "--include-bodies", Type: "bool", Required: false, Description: "Include full message bodies"},
				{Name: "urgent-only", Flag: "--urgent-only", Type: "bool", Required: false, Description: "Only show urgent/high-priority messages"},
				{Name: "mail-verbose", Flag: "--mail-verbose", Type: "bool", Required: false, Description: "Include extra diagnostic detail"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "20", Description: "Max messages to return (deprecated alias: --cass-limit)"},
				{Name: "mail-offset", Flag: "--mail-offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset"},
				{Name: "since", Flag: "--since", Type: "string", Required: false, Description: "Filter to messages since date (YYYY-MM-DD; deprecated alias: --cass-since)"},
				{Name: "mail-until", Flag: "--mail-until", Type: "string", Required: false, Description: "Filter to messages before a date"},
			},
			Examples: []string{
				"ntm --robot-mail-check --mail-project=myproject",
				"ntm --robot-mail-check --mail-project=myproject --mail-agent=cc_1 --urgent-only",
				"ntm --robot-mail-check --mail-project=myproject --since=2025-01-01 --limit=20",
			},
		},
		{
			Name:        "support-bundle",
			Flag:        "--robot-support-bundle",
			Category:    "utility",
			Description: "Generate a support bundle with diagnostic state, logs, and optional redaction controls.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-support-bundle", Type: "string", Required: false, Description: "Optional session name; omit and use --all for every session"},
				{Name: "bundle-output", Flag: "--bundle-output", Type: "string", Required: false, Description: "Output file path"},
				{Name: "bundle-format", Flag: "--bundle-format", Type: "string", Required: false, Default: "zip", Description: "Archive format: zip or tar.gz"},
				{Name: "bundle-since", Flag: "--bundle-since", Type: "string", Required: false, Description: "Only include content newer than this duration"},
				{Name: "bundle-lines", Flag: "--bundle-lines", Type: "int", Required: false, Default: "1000", Description: "Max scrollback lines per pane"},
				{Name: "bundle-max-size", Flag: "--bundle-max-size", Type: "int", Required: false, Default: "100", Description: "Max bundle size in MB"},
				{Name: "bundle-redact", Flag: "--bundle-redact", Type: "string", Required: false, Default: "redact", Description: "Redaction mode: off, warn, redact, block"},
				{Name: "all", Flag: "--all", Type: "bool", Required: false, Description: "Include all sessions"},
				{Name: "allow-secret", Flag: "--allow-secret", Type: "bool", Required: false, Description: "Allow persistence when redaction policy would otherwise block it"},
			},
			Examples: []string{
				"ntm --robot-support-bundle=myproject",
				"ntm --robot-support-bundle --all --bundle-output=/tmp/debug.zip",
			},
		},
		{
			Name:        "rano-stats",
			Flag:        "--robot-rano-stats",
			Category:    "utility",
			Description: "Get per-agent network stats via rano.",
			Parameters: []RobotParameter{
				{Name: "panes", Flag: "--panes", Type: "string", Required: false, Description: "Comma-separated N, W.P, or %N pane selectors to filter (applies across sessions)"},
				{Name: "rano-window", Flag: "--rano-window", Type: "duration", Required: false, Default: "5m", Description: "Time window for stats (e.g., 5m, 1h)"},
			},
			Examples: []string{
				"ntm --robot-rano-stats",
				"ntm --robot-rano-stats --panes=2,3 --rano-window=10m",
			},
		},
		{
			Name:        "rch-status",
			Flag:        "--robot-rch-status",
			Category:    "utility",
			Description: "Get RCH status summary including worker counts.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-rch-status"},
		},
		{
			Name:        "proxy-status",
			Flag:        "--robot-proxy-status",
			Category:    "utility",
			Description: "Get rust_proxy daemon status, route metrics, and failover history.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-proxy-status"},
		},
		{
			Name:        "rch-workers",
			Flag:        "--robot-rch-workers",
			Category:    "utility",
			Description: "List RCH workers with status details.",
			Parameters: []RobotParameter{
				{Name: "worker", Flag: "--worker", Type: "string", Required: false, Description: "Filter to a specific worker name"},
			},
			Examples: []string{
				"ntm --robot-rch-workers",
				"ntm --robot-rch-workers --worker=builder-1",
			},
		},
		{
			Name:        "quota-status",
			Flag:        "--robot-quota-status",
			Category:    "utility",
			Description: "Show caut quota status for all providers.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-quota-status"},
		},
		{
			Name:        "quota-check",
			Flag:        "--robot-quota-check",
			Category:    "utility",
			Description: "Check caut quota for a specific provider.",
			Parameters: []RobotParameter{
				{Name: "provider", Flag: "--provider", Type: "string", Required: true, Description: "Provider to check (alias: --quota-check-provider)"},
			},
			Examples: []string{
				"ntm --robot-quota-check --provider=claude",
			},
		},
		{
			Name:        "account-status",
			Flag:        "--robot-account-status",
			Category:    "utility",
			Description: "Show CAAM account status, optionally filtered to one provider.",
			Parameters: []RobotParameter{
				{Name: "provider", Flag: "--provider", Type: "string", Required: false, Description: "Filter to a specific provider (alias: --account-status-provider)"},
			},
			Examples: []string{
				"ntm --robot-account-status",
				"ntm --robot-account-status --provider=claude",
			},
		},
		{
			Name:        "accounts-list",
			Flag:        "--robot-accounts-list",
			Category:    "utility",
			Description: "List CAAM accounts, optionally filtered to one provider.",
			Parameters: []RobotParameter{
				{Name: "provider", Flag: "--provider", Type: "string", Required: false, Description: "Filter to a specific provider (alias: --accounts-list-provider)"},
			},
			Examples: []string{
				"ntm --robot-accounts-list",
				"ntm --robot-accounts-list --provider=claude",
			},
		},
		{
			Name:        "switch-account",
			Flag:        "--robot-switch-account",
			Category:    "utility",
			Description: "Switch the active CAAM account globally for a provider.",
			Parameters: []RobotParameter{
				{Name: "target", Flag: "--robot-switch-account", Type: "string", Required: true, Description: "Provider or provider:account"},
			},
			Examples: []string{
				"ntm --robot-switch-account=claude",
				"ntm --robot-switch-account=claude:work",
			},
		},
		{
			Name:        "xf-search",
			Flag:        "--robot-xf-search",
			Category:    "utility",
			Description: "Search the X/Twitter archive through xf.",
			Parameters: []RobotParameter{
				{Name: "query", Flag: "--robot-xf-search", Type: "string", Required: true, Description: "Search query"},
				{Name: "xf-limit", Flag: "--xf-limit", Type: "int", Required: false, Default: "20", Description: "Max results to return"},
				{Name: "xf-mode", Flag: "--xf-mode", Type: "string", Required: false, Description: "Search mode: lexical, semantic, hybrid (xf default), two-tier"},
				{Name: "xf-sort", Flag: "--xf-sort", Type: "string", Required: false, Description: "Sort order: relevance (xf default), date, date-desc, engagement"},
			},
			Examples: []string{
				"ntm --robot-xf-search='error handling patterns'",
				"ntm --robot-xf-search='quota failures' --xf-limit=50 --xf-sort=date",
			},
		},
		{
			Name:        "xf-status",
			Flag:        "--robot-xf-status",
			Category:    "utility",
			Description: "Get XF installation and index health.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-xf-status"},
		},
		{
			Name:        "alerts",
			Flag:        "--robot-alerts",
			Category:    "utility",
			Description: "List active alerts with filtering.",
			Parameters: []RobotParameter{
				{Name: "alerts-severity", Flag: "--alerts-severity", Type: "string", Required: false, Description: "Filter by severity: info, warning, error, critical"},
				{Name: "alerts-type", Flag: "--alerts-type", Type: "string", Required: false, Description: "Filter by alert type"},
				{Name: "alerts-session", Flag: "--alerts-session", Type: "string", Required: false, Description: "Filter by session"},
			},
			Examples: []string{"ntm --robot-alerts --alerts-severity=critical"},
		},
		{
			Name:        "dismiss-alert",
			Flag:        "--robot-dismiss-alert",
			Category:    "utility",
			Description: "Dismiss an alert.",
			Parameters: []RobotParameter{
				{Name: "alert-id", Flag: "--robot-dismiss-alert", Type: "string", Required: false, Description: "Alert ID to dismiss; omit when using --dismiss-all"},
				{Name: "dismiss-session", Flag: "--dismiss-session", Type: "string", Required: false, Description: "Scope dismissal to session"},
				{Name: "dismiss-all", Flag: "--dismiss-all", Type: "bool", Required: false, Description: "Dismiss all matching alerts"},
			},
			Examples: []string{"ntm --robot-dismiss-alert=alert-abc123", "ntm --robot-dismiss-alert --dismiss-all"},
		},
		{
			Name:        "palette",
			Flag:        "--robot-palette",
			Category:    "utility",
			Description: "Query palette commands.",
			Parameters: []RobotParameter{
				{Name: "palette-session", Flag: "--palette-session", Type: "string", Required: false, Description: "Filter recents to session"},
				{Name: "palette-category", Flag: "--palette-category", Type: "string", Required: false, Description: "Filter by category"},
				{Name: "palette-search", Flag: "--palette-search", Type: "string", Required: false, Description: "Search commands"},
			},
			Examples: []string{"ntm --robot-palette --palette-category=quick"},
		},
		{
			Name:        "history",
			Flag:        "--robot-history",
			Category:    "utility",
			Description: "Get command history for a session.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-history", Type: "string", Required: true, Description: "Session name"},
				{Name: "pane", Flag: "--pane", Type: "string", Required: false, Description: "Filter by an N, W.P, or %N pane selector"},
				{Name: "type", Flag: "--type", Type: "string", Required: false, Description: "Filter by agent type"},
				{Name: "last", Flag: "--last", Type: "int", Required: false, Description: "Show last N entries"},
				{Name: "since", Flag: "--since", Type: "string", Required: false, Description: "Show entries since time"},
				{Name: "stats", Flag: "--stats", Type: "bool", Required: false, Description: "Show statistics instead of entries"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "0", Description: "Max history entries to return"},
				{Name: "offset", Flag: "--offset", Type: "int", Required: false, Default: "0", Description: "Pagination offset for history entries"},
			},
			Examples: []string{
				"ntm --robot-history=myproject --last=10",
				"ntm --robot-history=myproject --since=1h --type=claude",
			},
		},
		{
			Name:        "causality",
			Flag:        "--robot-causality",
			Category:    "utility",
			Summary:     "Get unified causality timeline for a session.",
			Description: "Get unified causality timeline across audit, Agent Mail, and pipeline/session state. Count semantics: total=post-dedupe pre-filter events, available=post-filter pre-limit events, filtered=returned events.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-causality", Type: "string", Required: true, Description: "Session name"},
				{Name: "causality-project", Flag: "--causality-project", Type: "string", Required: false, Description: "Project path override for Agent Mail and pipeline state lookup"},
				{Name: "causality-agent", Flag: "--causality-agent", Type: "string", Required: false, Description: "Agent Mail identity for inbox reads"},
				{Name: "causality-bead", Flag: "--causality-bead", Type: "string", Required: false, Description: "Filter by bead/thread id"},
				{Name: "causality-pane", Flag: "--causality-pane", Type: "string", Required: false, Description: "Filter by pane id/index"},
				{Name: "causality-type", Flag: "--causality-type", Type: "string", Required: false, Description: "Filter by normalized event type"},
				{Name: "causality-chain", Flag: "--causality-chain", Type: "string", Required: false, Description: "Filter by correlation/chain id"},
				{Name: "causality-since", Flag: "--causality-since", Type: "string", Required: false, Description: "Lower time bound (duration or RFC3339)"},
				{Name: "causality-until", Flag: "--causality-until", Type: "string", Required: false, Description: "Upper time bound (duration or RFC3339)"},
				{Name: "causality-limit", Flag: "--causality-limit", Type: "int", Required: false, Default: "200", Description: "Max events to return"},
			},
			Examples: []string{
				"ntm --robot-causality=myproject --causality-bead=bd-2mb03.4",
				"ntm --robot-causality=myproject --causality-since=1h --causality-type=reservation_active",
			},
		},
		{
			Name:        "replay",
			Flag:        "--robot-replay",
			Category:    "utility",
			Description: "Replay command from history.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-replay", Type: "string", Required: true, Description: "Session name"},
				{Name: "replay-id", Flag: "--replay-id", Type: "string", Required: true, Description: "History entry ID to replay"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{"ntm --robot-replay=myproject --replay-id=1735830245123-a1b2c3d4 --dry-run"},
		},
		{
			Name:        "tokens",
			Flag:        "--robot-tokens",
			Category:    "utility",
			Description: "Get token usage analytics.",
			Parameters: []RobotParameter{
				{Name: "tokens-days", Flag: "--tokens-days", Type: "int", Required: false, Default: "30", Description: "Days to analyze"},
				{Name: "tokens-since", Flag: "--tokens-since", Type: "string", Required: false, Description: "Analyze since date"},
				{Name: "tokens-group-by", Flag: "--tokens-group-by", Type: "string", Required: false, Default: "agent", Description: "Grouping: agent, model, day, week, month"},
				{Name: "tokens-session", Flag: "--tokens-session", Type: "string", Required: false, Description: "Filter to session"},
				{Name: "tokens-agent", Flag: "--tokens-agent", Type: "string", Required: false, Description: "Filter to agent type"},
			},
			Examples: []string{"ntm --robot-tokens --tokens-days=7 --tokens-group-by=model"},
		},
		{
			Name:        "save",
			Flag:        "--robot-save",
			Category:    "utility",
			Description: "Save session state for later restore.",
			Parameters: []RobotParameter{
				{Name: "session", Flag: "--robot-save", Type: "string", Required: true, Description: "Session name"},
				{Name: "save-output", Flag: "--save-output", Type: "string", Required: false, Description: "Output file path"},
			},
			Examples: []string{"ntm --robot-save=proj --save-output=backup.json"},
		},
		{
			Name:        "restore",
			Flag:        "--robot-restore",
			Category:    "utility",
			Description: "Restore session from saved state.",
			Parameters: []RobotParameter{
				{Name: "path", Flag: "--robot-restore", Type: "string", Required: true, Description: "Path to save file"},
				{Name: "dry-run", Flag: "--dry-run", Type: "bool", Required: false, Description: "Preview without executing"},
			},
			Examples: []string{"ntm --robot-restore=backup.json --dry-run"},
		},
		{
			Name:        "mail",
			Flag:        "--robot-mail",
			Category:    "utility",
			Description: "Get Agent Mail state.",
			Parameters:  []RobotParameter{},
			Examples:    []string{"ntm --robot-mail"},
		},
		{
			Name:        "ubs-scan",
			Flag:        "--robot-ubs-scan",
			Category:    "utility",
			Summary:     "Run UBS static bug analysis.",
			Description: "Run UBS static bug analysis across a directory, single file, git-staged files, or working-tree diff.",
			Parameters: []RobotParameter{
				{Name: "path", Flag: "--robot-ubs-scan", Type: "string", Required: false, Description: "Optional directory path to scan (or pass --scan-path)"},
				{Name: "scan-path", Flag: "--scan-path", Type: "string", Required: false, Description: "Directory path to scan (defaults to current working directory)"},
				{Name: "scan-file", Flag: "--scan-file", Type: "string", Required: false, Description: "Single file path to scan incrementally"},
				{Name: "scan-staged", Flag: "--scan-staged", Type: "bool", Required: false, Default: "false", Description: "Scan only git-staged files"},
				{Name: "scan-diff", Flag: "--scan-diff", Type: "bool", Required: false, Default: "false", Description: "Scan only modified working-tree files"},
				{Name: "scan-only", Flag: "--scan-only", Type: "string", Required: false, Description: "Comma-separated languages to include (e.g. go,ts)"},
				{Name: "scan-exclude", Flag: "--scan-exclude", Type: "string", Required: false, Description: "Comma-separated languages to exclude"},
				{Name: "scan-fail-on-warning", Flag: "--scan-fail-on-warning", Type: "bool", Required: false, Default: "false", Description: "Mark summary.healthy=false when warnings are present"},
				{Name: "scan-timeout", Flag: "--scan-timeout", Type: "duration", Required: false, Default: "1m0s", Description: "Timeout for UBS execution"},
				{Name: "limit", Flag: "--limit", Type: "int", Required: false, Default: "10", Description: "Maximum prioritized items in triage_preview"},
			},
			Examples: []string{
				"ntm --robot-ubs-scan --scan-staged",
				"ntm --robot-ubs-scan --scan-diff",
				"ntm --robot-ubs-scan --scan-file=internal/cli/scan.go",
				"ntm --robot-ubs-scan=./internal/robot --scan-only=go",
			},
		},
		backpressureCapabilityCommand(),
		swarmLabCapabilityCommand(),
		scaleCapabilityCommand(),
		rebalanceCapabilityCommand(),
		reviewQueueCapabilityCommand(),
		coordinatorCapabilityCommand(),
		webhookOutboxCapabilityCommand(),
		adoptCapabilityCommand(),
		redactCapabilityCommand(),
		hooksCapabilityCommand(),
		personasCapabilityCommand(),
		savedSessionsCapabilityCommand(),
		mappingCapabilityCommand(),
		workflowsCapabilityCommand(),
		sessionTemplatesCapabilityCommand(),
		grepCapabilityCommand(),
		extractCapabilityCommand(),
		validateCapabilityCommand(),
		pluginsCapabilityCommand(),
		modelsCapabilityCommand(),
	})
}

func annotateDeprecatedRobotParameters(commands []RobotCommandInfo) []RobotCommandInfo {
	for commandIndex := range commands {
		for parameterIndex := range commands[commandIndex].Parameters {
			parameter := &commands[commandIndex].Parameters[parameterIndex]
			if replacement, ok := deprecatedRobotParameterReplacements[parameter.Flag]; ok {
				parameter.Deprecated = true
				parameter.ReplacedBy = replacement
			}
		}
	}

	return commands
}
