package output

import (
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/spawnidentity"
)

// ErrorResponse is the standard JSON error format
type ErrorResponse struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
	Code    string `json:"code,omitempty"`
	Details string `json:"details,omitempty"`
	Hint    string `json:"hint,omitempty"` // Remediation hint (suggested fix command)
}

// NewError creates a new error response
func NewError(msg string) ErrorResponse {
	return ErrorResponse{Error: msg}
}

// NewErrorWithCode creates a new error response with a code
func NewErrorWithCode(code, msg string) ErrorResponse {
	return ErrorResponse{Error: msg, Code: code}
}

// NewErrorWithDetails creates a new error response with details
func NewErrorWithDetails(msg, details string) ErrorResponse {
	return ErrorResponse{Error: msg, Details: details}
}

// NewErrorFull creates a new error response with all fields
func NewErrorFull(code, msg, details, hint string) ErrorResponse {
	return ErrorResponse{Error: msg, Code: code, Details: details, Hint: hint}
}

// SuccessResponse is a simple success indicator
type SuccessResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// NewSuccess creates a success response
func NewSuccess(msg string) SuccessResponse {
	return SuccessResponse{Success: true, Message: msg}
}

// TimestampedResponse adds a timestamp to any response
type TimestampedResponse struct {
	GeneratedAt time.Time `json:"generated_at"`
}

// NewTimestamped creates a timestamped response base
func NewTimestamped() TimestampedResponse {
	return TimestampedResponse{GeneratedAt: Timestamp()}
}

// SessionResponse is the standard format for session-related output
type SessionResponse struct {
	Session  string `json:"session"`
	Exists   bool   `json:"exists"`
	Attached bool   `json:"attached,omitempty"`
}

// PaneResponse is the standard format for pane-related output
type PaneResponse struct {
	PaneID      string `json:"pane_id"`
	PaneTarget  string `json:"pane_target"`
	WindowIndex int    `json:"window_index"`
	Index       int    `json:"index"`
	Title       string `json:"title"`
	Type        string `json:"type"`              // claude, codex, gemini, user
	Variant     string `json:"variant,omitempty"` // model alias or persona name
	Persona     string `json:"persona,omitempty"` // persona name when spawned via --profile-set/--profiles (ntm#149)
	// PersonaPromptSource is the prepared system-prompt file path used to seed the
	// persona's role prompt. Lets orchestrators verify *which* prompt source landed
	// on each pane after a --profile-set launch, not just the persona's display
	// name. Empty when no persona is attached. (ntm#159)
	PersonaPromptSource string `json:"persona_prompt_source,omitempty"`
	Active              bool   `json:"active,omitempty"`
	Width               int    `json:"width,omitempty"`
	Height              int    `json:"height,omitempty"`
	Command             string `json:"command,omitempty"`
	// PaneStartedAt is the pane's creation time (RFC3339), sourced from the
	// pane shell PID's process start time, so age-based replacement policies
	// work from robot output instead of raw tmux plumbing (ntm-qvpm). Empty
	// when unknown.
	PaneStartedAt  string  `json:"pane_started_at,omitempty"`
	Status         string  `json:"status,omitempty"`          // idle, working, error
	PromptDelayMs  int64   `json:"prompt_delay_ms,omitempty"` // Stagger delay in milliseconds
	ContextTokens  int     `json:"context_tokens,omitempty"`
	ContextLimit   int     `json:"context_limit,omitempty"`
	ContextPercent float64 `json:"context_percent,omitempty"`
	ContextModel   string  `json:"context_model,omitempty"`
	// ContextSource says how the context reading was taken: "status_bar"
	// (the agent's own gauge), "transcript" (the agent's session transcript)
	// or "scrollback_estimate" (a guess from what is still on screen).
	ContextSource string `json:"context_source,omitempty"`
}

// AgentCountsResponse is the standard format for agent counts.
//
// Real agent types (claude/codex/gemini/cursor/windsurf/aider/opencode/omp/
// ollama) always emit even at 0 so consumers see a stable schema across
// sessions. Only the metadata categories (user, other) use `omitempty` —
// they're not agents per se, just fallback buckets.
type AgentCountsResponse struct {
	Claude      int `json:"claude"`
	Codex       int `json:"codex"`
	Gemini      int `json:"gemini"`
	Antigravity int `json:"antigravity"`
	Grok        int `json:"grok"`
	Ollama      int `json:"ollama"`
	Cursor      int `json:"cursor"`
	Windsurf    int `json:"windsurf"`
	Aider       int `json:"aider"`
	Opencode    int `json:"opencode"`
	Omp         int `json:"omp"`
	Pi          int `json:"pi"`
	User        int `json:"user,omitempty"`
	Other       int `json:"other,omitempty"`
	Total       int `json:"total"`
}

// StaggerConfig represents stagger settings in spawn response
type StaggerConfig struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode,omitempty"` // fixed, smart, or legacy (bare --stagger)
	IntervalMs int64  `json:"interval_ms,omitempty"`
}

// RecoverySpawnStatus reports whether configured session recovery produced
// prompt content and which optional sources degraded.
type RecoverySpawnStatus struct {
	Enabled   bool     `json:"enabled"`
	Applied   bool     `json:"applied"`
	Partial   bool     `json:"partial"`
	ErrorCode string   `json:"error_code,omitempty"`
	Warnings  []string `json:"warnings"`
	// HandoffPath identifies the local handoff included in prepared recovery.
	HandoffPath string `json:"handoff_path,omitempty"`
}

// SpawnResponse is the output format for spawn command (with agents)
type SpawnResponse struct {
	TimestampedResponse
	Session          string                              `json:"session"`
	Created          bool                                `json:"created"`
	WorkingDirectory string                              `json:"working_directory,omitempty"`
	Panes            []PaneResponse                      `json:"panes"`
	AgentCounts      AgentCountsResponse                 `json:"agent_counts"`
	Stagger          *StaggerConfig                      `json:"stagger,omitempty"`
	AgentMail        *spawnidentity.AgentMailSpawnStatus `json:"agent_mail,omitempty"`
	Recovery         *RecoverySpawnStatus                `json:"recovery,omitempty"`
	// ThreadID identifies the explicitly requested Agent Mail context included
	// in the agents' initial prompts; summary contents are never echoed here.
	ThreadID string `json:"thread_id,omitempty"`
	// ProfileSet is the --profile-set name when the session was spawned from a
	// persona set. Combined with each pane's `persona` field this gives an
	// orchestrator a deterministic persona→pane mapping (ntm#149).
	ProfileSet string `json:"profile_set,omitempty"`
	// SeatSkips lists panes that CAAM seat selection refused to launch
	// (ntm#319). Present only when [integrations.caam] seat_selection is on
	// AND a pool could not be ranked, so the response shape is unchanged for
	// every host that has not opted in.
	SeatSkips []SeatSkipResponse `json:"seat_skips,omitempty"`
}

// SeatSkipResponse reports one pane that CAAM seat selection declined to
// launch, and why (ntm#319). A skip is deliberate: an unpinned pane whose
// seat cannot be determined must not fall through to whatever the agent
// command template pins statically.
type SeatSkipResponse struct {
	AgentType string `json:"agent_type"`
	// Provider is the caam provider token whose pool could not be ranked
	// ("claude" or "codex").
	Provider string `json:"provider,omitempty"`
	Reason   string `json:"reason"`
}

// CreateResponse is the output format for create command (basic session)
type CreateResponse struct {
	TimestampedResponse
	Session          string         `json:"session"`
	Created          bool           `json:"created"`
	AlreadyExisted   bool           `json:"already_existed,omitempty"`
	WorkingDirectory string         `json:"working_directory,omitempty"`
	PaneCount        int            `json:"pane_count"`
	Panes            []PaneResponse `json:"panes,omitempty"`
}

// AddResponse is the output format for add command (adding agents to session)
type AddResponse struct {
	TimestampedResponse
	Session          string         `json:"session"`
	AddedClaude      int            `json:"added_claude"`
	AddedCodex       int            `json:"added_codex"`
	AddedGemini      int            `json:"added_gemini"`
	AddedAntigravity int            `json:"added_antigravity"`
	AddedGrok        int            `json:"added_grok"`
	AddedOllama      int            `json:"added_ollama"`
	AddedCursor      int            `json:"added_cursor"`
	AddedWindsurf    int            `json:"added_windsurf"`
	AddedAider       int            `json:"added_aider"`
	AddedOpencode    int            `json:"added_opencode"`
	AddedOmp         int            `json:"added_omp"`
	AddedPi          int            `json:"added_pi"`
	TotalAdded       int            `json:"total_added"`
	NewPanes         []PaneResponse `json:"new_panes,omitempty"`
	// AgentMail mirrors SpawnResponse.AgentMail: added panes are registered
	// with Agent Mail too, so automation can read back the pane_id -> agent
	// name mapping for panes that joined an existing session (#240).
	AgentMail *spawnidentity.AgentMailSpawnStatus `json:"agent_mail,omitempty"`
	// SeatSkips mirrors SpawnResponse.SeatSkips: panes CAAM seat selection
	// refused to launch, with the reason (ntm#319). Omitted entirely unless
	// seat_selection is on and a pool could not be ranked.
	SeatSkips []SeatSkipResponse `json:"seat_skips,omitempty"`
}

// SendResponse is the output format for send command
type SendResponse struct {
	TimestampedResponse
	Session       string `json:"session"`
	PromptPreview string `json:"prompt_preview"` // First N chars
	Targets       []int  `json:"targets"`        // Pane indices
	Delivered     int    `json:"delivered"`
	Failed        int    `json:"failed"`
	FailedPanes   []int  `json:"failed_panes,omitempty"`
}

// ListResponse is the output format for list command.
// The session list is an unbounded-growth surface (D1,
// bd-ws3-contract-breadth-psvyu.1): it supports offset/limit pagination via
// `ntm list --limit/--offset`. Count is the number of sessions in this page;
// TotalMatches is the number of sessions matching the filters before paging.
type ListResponse struct {
	TimestampedResponse
	Sessions     []SessionListItem           `json:"sessions"`
	Count        int                         `json:"count"`
	TotalMatches int                         `json:"total_matches"`
	HasMore      bool                        `json:"has_more"`
	Pagination   *robot.PaginationInfo       `json:"pagination,omitempty"`
	AgentHints   *robot.PaginationAgentHints `json:"_agent_hints,omitempty"`
}

// SessionListItem is a single session in list output
type SessionListItem struct {
	Name             string               `json:"name"`
	BaseProject      string               `json:"base_project"`
	Label            string               `json:"label,omitempty"`
	Windows          int                  `json:"windows"`
	PaneCount        int                  `json:"pane_count"`
	Attached         bool                 `json:"attached"`
	WorkingDirectory string               `json:"working_directory,omitempty"`
	AgentCounts      *AgentCountsResponse `json:"agents,omitempty"`
}

// StatusResponse is the output format for status command
type StatusResponse struct {
	TimestampedResponse
	Session           string               `json:"session"`
	Exists            bool                 `json:"exists"`
	Attached          bool                 `json:"attached"`
	WorkingDirectory  string               `json:"working_directory"`
	Panes             []PaneResponse       `json:"panes"`
	AgentCounts       AgentCountsResponse  `json:"agent_counts"`
	AgentMail         *AgentMailStatus     `json:"agent_mail,omitempty"`
	Handoff           *HandoffStatus       `json:"handoff,omitempty"`
	Assignments       []AssignmentResponse `json:"assignments,omitempty"`
	AssignmentStats   *AssignmentStats     `json:"assignment_stats,omitempty"`
	AssignmentFilters *AssignmentFilters   `json:"assignment_filters,omitempty"`
	AssignmentSummary *AssignmentSummary   `json:"assignment_summary,omitempty"`
}

// HandoffStatus represents the latest handoff for a session.
type HandoffStatus struct {
	Session    string `json:"session,omitempty"`
	Goal       string `json:"goal,omitempty"`
	Now        string `json:"now,omitempty"`
	Path       string `json:"path,omitempty"`
	AgeSeconds int64  `json:"age_seconds,omitempty"`
	Status     string `json:"status,omitempty"`
}

// AgentMailStatus represents Agent Mail integration status for a session
type AgentMailStatus struct {
	Available    bool                  `json:"available"`
	Connected    bool                  `json:"connected"`
	ServerURL    string                `json:"server_url,omitempty"`
	UnreadCount  int                   `json:"unread_count,omitempty"`
	UrgentCount  int                   `json:"urgent_count,omitempty"`
	ActiveLocks  int                   `json:"active_locks,omitempty"`
	Reservations []FileReservationInfo `json:"reservations,omitempty"`
}

// FileReservationInfo represents a file reservation summary
type FileReservationInfo struct {
	PathPattern string `json:"path_pattern"`
	AgentName   string `json:"agent_name"`
	Exclusive   bool   `json:"exclusive"`
	Reason      string `json:"reason,omitempty"`
	ExpiresIn   string `json:"expires_in,omitempty"`
}

// DepsResponse is the output format for deps command
type DepsResponse struct {
	TimestampedResponse
	AllInstalled bool              `json:"all_installed"`
	Dependencies []DependencyCheck `json:"dependencies"`
}

// DependencyCheck represents a single dependency status
type DependencyCheck struct {
	Name      string `json:"name"`
	Required  bool   `json:"required"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	// Category groups the row the way `ntm deps` text output does:
	// "Required", "AI Agents", "Recommended", "Services" or "Flywheel Tools".
	Category string `json:"category,omitempty"`
}

// VersionResponse is the output format for version command
type VersionResponse struct {
	TimestampedResponse
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	BuiltAt   string `json:"built_at,omitempty"`
	BuiltBy   string `json:"built_by,omitempty"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

// AnalyticsResponse is the output format for analytics command
type AnalyticsResponse struct {
	TimestampedResponse
	Period         string                               `json:"period"`
	Since          string                               `json:"since,omitempty"`
	Days           int                                  `json:"days,omitempty"`
	TotalSessions  int                                  `json:"total_sessions"`
	TotalAgents    int                                  `json:"total_agents"`
	TotalPrompts   int                                  `json:"total_prompts"`
	TotalCharsSent int                                  `json:"total_chars_sent"`
	TotalTokensEst int                                  `json:"total_tokens_estimated"`
	AgentBreakdown map[string]robot.AnalyticsAgentStats `json:"agent_breakdown"`
	Sessions       []robot.AnalyticsSessionSummary      `json:"sessions,omitempty"`
	ErrorCount     int                                  `json:"error_count"`
	ErrorTypes     map[string]int                       `json:"error_types,omitempty"`
	AgentCrashes   int                                  `json:"agent_crashes"`
	AgentRestarts  int                                  `json:"agent_restarts"`
}

// AssignmentResponse represents a single bead-to-agent assignment
type AssignmentResponse struct {
	BeadID      string  `json:"bead_id"`
	BeadTitle   string  `json:"bead_title"`
	Pane        int     `json:"pane"`
	AgentType   string  `json:"agent_type"`
	AgentName   string  `json:"agent_name,omitempty"`
	Status      string  `json:"status"`
	AssignedAt  string  `json:"assigned_at"`
	StartedAt   *string `json:"started_at,omitempty"`
	CompletedAt *string `json:"completed_at,omitempty"`
	FailedAt    *string `json:"failed_at,omitempty"`
	FailReason  string  `json:"fail_reason,omitempty"`
}

// AssignmentsResponse is the output format for assignment tracking
type AssignmentsResponse struct {
	TimestampedResponse
	Session     string               `json:"session"`
	Assignments []AssignmentResponse `json:"assignments"`
	Stats       AssignmentStats      `json:"stats"`
}

// AssignmentStats contains summary statistics for assignments
type AssignmentStats struct {
	Total      int `json:"total"`
	Assigned   int `json:"assigned"`
	Working    int `json:"working"`
	Completed  int `json:"completed"`
	Failed     int `json:"failed"`
	Reassigned int `json:"reassigned"`
}

// AssignmentFilters represents active filters on assignment output
type AssignmentFilters struct {
	Status    string `json:"status,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	Pane      *int   `json:"pane,omitempty"`
}

// AssignmentStatsByAgent contains per-agent-type stats
type AssignmentStatsByAgent struct {
	AgentType string `json:"agent_type"`
	Total     int    `json:"total"`
	Working   int    `json:"working"`
	Completed int    `json:"completed"`
	Failed    int    `json:"failed"`
}

// AssignmentSummary provides comprehensive summary statistics
type AssignmentSummary struct {
	Total          int                      `json:"total"`
	ByStatus       map[string]int           `json:"by_status"`
	ByAgent        []AssignmentStatsByAgent `json:"by_agent"`
	CompletionRate float64                  `json:"completion_rate"`
	AvgDurationSec float64                  `json:"avg_duration_seconds,omitempty"`
}

// InterruptPaneResult is one pane's outcome in a best-effort interrupt sweep.
type InterruptPaneResult struct {
	Pane      string `json:"pane"` // canonical pane target key (N or W.P)
	Index     int    `json:"index"`
	PaneID    string `json:"pane_id"`
	AgentType string `json:"agent_type"`
	Status    string `json:"status"` // "interrupted" | "failed"
	Error     string `json:"error,omitempty"`
}

// InterruptResponse is the output format for interrupt command.
// The sweep is best-effort: a tmux error on one pane no longer aborts the
// remaining panes (bd-ws7-docs-ux-truth-tqh3l.6). Partial failure reports
// success:false with error_code PARTIAL_INTERRUPT and per-pane results, and
// the process exits non-zero per the repo exit-code contract (partial = 1).
type InterruptResponse struct {
	TimestampedResponse
	Success       bool                  `json:"success"`
	Session       string                `json:"session"`
	Interrupted   int                   `json:"interrupted"`
	Failed        int                   `json:"failed,omitempty"`
	Skipped       int                   `json:"skipped,omitempty"`
	TargetedPanes []int                 `json:"targeted_panes,omitempty"`
	Panes         []InterruptPaneResult `json:"panes"`
	Error         string                `json:"error,omitempty"`
	ErrorCode     string                `json:"error_code,omitempty"` // PARTIAL_INTERRUPT | INTERRUPT_FAILED
}

// KillResponse is the output format for kill command
type KillResponse struct {
	TimestampedResponse
	Session string      `json:"session"`
	Killed  bool        `json:"killed"`
	Message string      `json:"message,omitempty"`
	Summary interface{} `json:"summary,omitempty"` // *summary.SessionSummary when --summarize is used
}
