package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/audit"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/hooks"
	"github.com/Dicklesworthstone/ntm/internal/models"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/recovery"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/session"
	"github.com/Dicklesworthstone/ntm/internal/spawnidentity"
	"github.com/Dicklesworthstone/ntm/internal/state"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
	"github.com/Dicklesworthstone/ntm/internal/worktrees"
)

// readyWordRe matches "ready" as a whole word. A bare substring check also hit
// "already", so lines like "Already up to date." read as an agent coming up.
var readyWordRe = regexp.MustCompile(`\bready\b`)

// Pre-compiled prompt patterns for isAgentReady (anchored to end of lines or output).
var promptPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^\$\s*$`), // Empty Shell prompt
	regexp.MustCompile(`(?m)^%\s*$`),  // Empty Zsh prompt
	regexp.MustCompile(`❯\s*$`),       // Modern prompts (U+276F)
	regexp.MustCompile(`›\s*$`),       // Codex prompt (U+203A) empty
	regexp.MustCompile(`(?m)^›`),      // Codex prompt with hint text
	regexp.MustCompile(`»\s*$`),       // Codex ultra-effort prompt (U+00BB) empty (GH#273)
	regexp.MustCompile(`(?m)^»`),      // Codex ultra-effort prompt with hint text (GH#273)
	regexp.MustCompile(`>\s*$`),       // Simple prompt at end of output
	regexp.MustCompile(`(?m)^>\s*$`),  // Simple prompt on its own line
}

// PluginSpawnSpec selects a registered agent plugin through the same spawn
// lifecycle, admission, readiness, and prompt-delivery path as built-in agents.
type PluginSpawnSpec struct {
	Count           int    `json:"count"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// SpawnOptions configures the robot-spawn operation.
type SpawnOptions struct {
	Session       string
	Label         string                     // Session label — constructs "{Session}--{Label}" if set
	ConfigPath    string                     // Selected global config used for authoritative assignment policy
	RequireConfig bool                       // ConfigPath was explicitly selected and must exist
	CCCount       int                        // Claude agents
	CodCount      int                        // Codex agents
	GmiCount      int                        // Gemini agents
	AgyCount      int                        // Antigravity agents
	GrokCount     int                        // Grok Build agents
	OmpCount      int                        // Oh My Pi (omp) agents
	OcCount       int                        // OpenCode (oc) agents
	OllamaCount   int                        // Ollama local agents
	AiderCount    int                        // Aider agents
	CursorCount   int                        // Cursor Agent CLI agents
	WindsurfCount int                        // Windsurf agents (refused as IDE_ONLY_HARNESS unless [agents] windsurf is overridden)
	PluginAgents  map[string]PluginSpawnSpec // Registered plugin name or alias -> request
	// Definitions are frozen from the selected config before any pane mutation.
	pluginDefinitions map[string]plugins.AgentPlugin
	pluginErrors      map[string]error
	// Per-type model/effort overrides parsed from the CLI's
	// `count[:model[:effort]]` spawn flag grammar (bd-rr8gn). Empty means the
	// configured default. Efforts exist only for the agent types whose launch
	// command has a reasoning-effort knob (cc/cod/grok/omp — see
	// config.agentTypeConsumesReasoningEffort); agy's model is hard-pinned by
	// config, so it carries no override fields at all.
	CCModel             string   // Claude model alias/name override
	CCReasoningEffort   string   // Claude reasoning-effort override
	CodModel            string   // Codex model alias/name override
	CodReasoningEffort  string   // Codex reasoning-effort override
	GmiModel            string   // Gemini model alias/name override
	GrokModel           string   // Grok Build model alias/name override
	GrokReasoningEffort string   // Grok Build reasoning-effort override
	OmpModel            string   // Oh My Pi model override (omp fuzzy-matches it); empty = omp's own default
	OmpReasoningEffort  string   // Oh My Pi --thinking level override
	OcModel             string   // OpenCode provider/model override; empty = OpenCode's own default (no effort knob: the TUI has no --variant)
	OllamaModel         string   // Ollama model override (e.g., codellama:latest)
	AiderModel          string   // Aider model override
	CursorModel         string   // Cursor Agent CLI model override
	WindsurfModel       string   // Windsurf model override (only used when [agents] windsurf is overridden to a terminal CLI)
	Preset              string   // Recipe/preset name
	Personas            []string // Persona specs ("name" or "name:count") resolved via shared spawn engine
	ProfileSet          string   // Named persona profile set resolved via shared spawn engine
	UseWorktrees        bool     // Provision isolated per-agent git worktrees via shared spawn engine
	WorktreeName        string   // Single-agent worktree directory override
	NoHooks             bool     // Disable pre-spawn and post-spawn command hooks
	NoRecovery          bool     // Disable automatic handoff context injection
	slotPersonas        map[spawnRecipeKey]*persona.Persona
	NoUserPane          bool          // Don't create user pane
	WorkingDir          string        // Override working directory
	WaitReady           bool          // Wait for agents to be ready
	ReadyTimeout        time.Duration // Timeout for ready detection
	DryRun              bool          // Preview mode: show what would happen without executing
	Safety              bool          // Fail if session already exists
	AssignWork          bool          // Enable orchestrator work assignment mode
	AssignStrategy      string        // Assignment strategy: top-n, diverse, dependency-aware, skill-matched
	CustomNames         []string      // Custom agent names (used in order, then NATO alphabet)
	RequireReservation  bool
	ReservationPaths    []string
	// Prompt is delivered to every spawned agent after the readiness wait
	// (a non-blank Prompt implies WaitReady) through the canonical robot
	// dispatch port. With AssignWork it prefixes each agent's work prompt
	// instead: one atomic delivery, because a second back-to-back dispatch
	// would be refused by the idle gate once the first prompt is running.
	Prompt string
	// StaggerMode/StaggerDelay pace prompt delivery (Prompt and AssignWork
	// prompts) between agents, resolved by ResolveSpawnStagger exactly as
	// `ntm spawn --stagger-mode/--stagger-delay`. Empty mode means none.
	StaggerMode  string
	StaggerDelay time.Duration
	// PromptContext enriches each fresh AssignWork prompt with CASS history
	// and CM rules, exactly as --robot-bulk-assign and ntm assign do, before
	// the durable intent is recorded; a recorded intent is replayed verbatim.
	PromptContext  PromptContextOptions
	AssignmentDeps *SpawnAssignmentDependencies
	LifecycleDeps  *SpawnLifecycleDependencies
}

// SpawnLifecycleDependencies exposes tmux lifecycle ports for deterministic
// terminal-contract tests. Production callers leave this nil.
type SpawnLifecycleDependencies struct {
	// AcquireAdmission fences local count-capped spawns across processes. The
	// release must tolerate repeated calls; GetSpawn also wraps injected ports.
	AcquireAdmission   func(context.Context) (func(), error)
	CollectPressure    func(context.Context) pressure.Snapshot
	IsTMUXInstalled    func() bool
	GetAllPanes        func(context.Context) (map[string][]tmux.Pane, error)
	SessionExists      func(context.Context, string) (bool, error)
	CreateSession      func(context.Context, string, string, int) error
	RecordWorktreeMode func(context.Context, string, string, bool) error
	GetPanes           func(context.Context, string) ([]tmux.Pane, error)
	SplitWindow        func(context.Context, string, string) (string, error)
	ApplyTiledLayout   func(context.Context, string) error
	LaunchAgent        func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error)
	WaitForReady       func(context.Context, *SpawnOutput, time.Duration) error
	// StartSessionMonitor is the shared manifest-writer + monitor-launcher
	// port (resilience.StartSessionMonitor in production; WS0-G6 single
	// code path with CLI spawn, bd-ws1-truth-safety-l5ddi.8).
	StartSessionMonitor func(context.Context, resilience.SpawnMonitorRequest) (*resilience.SpawnMonitorResult, error)
	// Now and Wait are the prompt-stagger clock: Now anchors and stamps the
	// delivery schedule and Wait holds a slot until it is due. Tests inject a
	// fake clock so paced delivery is asserted without real sleeps.
	Now  func() time.Time
	Wait func(context.Context, time.Duration) error
	// LoadRateLimits loads the learned rate-limit history smart stagger reads.
	LoadRateLimits func(dir string) (*ratelimit.RateLimitTracker, error)
	// CAAMSeatResolver overrides the default tools.NewCAAMAdapter() seat
	// ranker for deterministic tests. Nil uses session.PlanCAAMSeats.
	CAAMSeatResolver session.CAAMSeatResolver
	// HookExecutor overrides session.LoadSpawnHooks for deterministic tests.
	HookExecutor *hooks.Executor
	// GeminiPostSpawnSetup overrides session.RunGeminiPostSpawnSetup for
	// deterministic tests. Nil defaults to session.RunGeminiPostSpawnSetup.
	GeminiPostSpawnSetup func(context.Context, *config.Config, string) error
}

// SpawnAssignmentDependencies exposes assignment side-effect ports for focused
// tests while production uses the durable Beads, ledger, and dispatch services.
// Its prompt-dispatch ports (ListPanes, ObserveSession, DispatchDeliverer,
// DispatchPacer) also carry --spawn-prompt delivery, which uses the same
// canonical dispatch port as work assignment.
type SpawnAssignmentDependencies struct {
	LoadAssignmentPolicy             func(string, string, bool) (*config.Config, error)
	FetchActionable                  func(context.Context, string, int) ([]bv.TriageRecommendation, error)
	FetchTriage                      func(context.Context, string) (*bv.TriageResponse, error)
	AssignmentLedgerExists           func(session string) (bool, error)
	ListPanes                        func(context.Context, string) ([]tmux.Pane, error)
	LoadStore                        func(session string) (*assignment.AssignmentStore, error)
	ClaimBead                        func(context.Context, string, string, string) (bv.BeadClaimResult, error)
	ClaimBeadWithOperatorGatedLabels func(context.Context, string, string, string, []string) (bv.BeadClaimResult, error)
	GetBeadStatus                    func(context.Context, string, string) (string, error)
	GetBeadDetails                   func(context.Context, string, string) (*bv.BeadAssignmentDetails, error)
	NewIdempotencyKey                func() (string, error)
	ReservationPort                  assignment.ReservationPort
	ResolveAgentName                 func(context.Context, string, string, string, string) (string, error)
	ObserveSession                   func(context.Context, string) (statuspkg.SessionObservation, error)
	DispatchDeliverer                dispatchsvc.Deliverer
	DispatchPacer                    dispatchsvc.Pacer
}

// SpawnOutput is the structured output for --robot-spawn.
type SpawnOutput struct {
	RobotResponse
	Session    string `json:"session"`
	CreatedAt  string `json:"created_at"`
	PresetUsed string `json:"preset_used,omitempty"`
	WorkingDir string `json:"working_dir"`
	// EffectiveProjectKey is the fully symlink-resolved working directory —
	// the key Agent Mail actually registers reservations and identities under.
	//
	// It is reported separately because the two can differ: reaching a project
	// through a symlinked alias (or macOS /Users vs /private/var/Users) makes
	// NTM see one path while Agent Mail canonicalizes to another, so an
	// orchestrator that trusts working_dir queries a project key that has none
	// of its own swarm's reservations in it. That divergence is silent, and
	// AGENTS.md calls project-key mismatch the single most common source of
	// cross-tool breakage. Emitting the resolved key makes it checkable
	// (ntm-cx4e). Omitted when it is identical to working_dir.
	EffectiveProjectKey string            `json:"effective_project_key,omitempty"`
	Agents              []SpawnedAgent    `json:"agents"`
	Layout              string            `json:"layout"`
	TotalStartupMs      int64             `json:"total_startup_ms"`
	Error               string            `json:"error,omitempty"`
	DryRun              bool              `json:"dry_run,omitempty"`
	WouldCreate         []SpawnedAgent    `json:"would_create,omitempty"`
	Mode                string            `json:"mode,omitempty"`
	Assignments         []SpawnAssignment `json:"assignments,omitempty"`
	AssignStrategy      string            `json:"assign_strategy,omitempty"`
	// Stagger is the prompt pacing plan, present whenever prompts are
	// delivered (--spawn-prompt or --spawn-assign-work), including dry runs.
	Stagger *SpawnStaggerPlan `json:"stagger,omitempty"`
	// PromptDeliveries holds one --spawn-prompt outcome per agent in stagger
	// order. With --spawn-assign-work the prompt rides inside each work
	// prompt, so assignments[] carries the outcome instead.
	PromptDeliveries []SpawnPromptDelivery `json:"prompt_deliveries,omitempty"`
	Recovery         *SpawnRecovery        `json:"recovery,omitempty"`
	// WorkSourceMismatch is the STALE_WORK_COORDINATION remediation receipt.
	WorkSourceMismatch *worksource.StaleError `json:"work_source_mismatch,omitempty"`
	// Admission is the pre-spawn resource-pressure admission result.
	Admission *pressure.SpawnAdmission `json:"admission,omitempty"`
	// MonitorStarted reports whether the resilience session monitor was
	// launched for this spawn (bd-ws1-truth-safety-l5ddi.8). Monitor startup
	// is best-effort: a false value never fails the spawn; MonitorError
	// carries the cause and a degraded-event row is recorded.
	MonitorStarted bool   `json:"monitor_started"`
	MonitorError   string `json:"monitor_error,omitempty"`
	MonitorPID     int    `json:"monitor_pid,omitempty"`
	// ModelHints carries did-you-mean guidance for requested model overrides
	// that do not resolve in the model registry (e.g. "claude-opus5" →
	// "claude-opus-5"). Advisory only: unrecognized models still spawn, so
	// custom/self-hosted model IDs keep working (bd-uh7la item 6).
	ModelHints []string `json:"model_hints,omitempty"`
	// AgentMail reports the Agent Mail identity provisioned for each agent
	// pane immediately before its launch (the same coordinator and status
	// object as `ntm spawn --json`): availability, project registration,
	// registered/failed counts, and the %pane_id -> agent name map. Absent
	// when registration is disabled ([agent_mail] enabled + auto_register)
	// or no agent was launched. Agent Mail being unavailable never fails the
	// spawn; it shows up here as available=false with agents_failed.
	AgentMail *spawnidentity.AgentMailSpawnStatus `json:"agent_mail,omitempty"`
	// ProfileSet names the persona profile set when --spawn-profile-set was used.
	ProfileSet string `json:"profile_set,omitempty"`
	// SeatSkips lists panes that CAAM seat selection refused to launch when
	// [integrations.caam] seat_selection = true (ntm#319, ORI parity with CLI).
	SeatSkips []session.CAAMSeatSkip `json:"seat_skips,omitempty"`
}

func setSpawnCancellation(output *SpawnOutput, err error) {
	if output == nil || err == nil {
		return
	}
	output.Error = err.Error()
	output.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Retry the command after cancellation")
}

func setSpawnSafetyConflict(output *SpawnOutput, session string) {
	if output == nil {
		return
	}
	output.Error = fmt.Sprintf("session '%s' already exists (--spawn-safety mode prevents reuse; use 'ntm kill %s' first)", session, session)
	output.RobotResponse = NewErrorResponse(fmt.Errorf("%s", output.Error), ErrCodeInvalidFlag, "Choose a new session name or disable --spawn-safety")
}

func spawnCancellationError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func newSpawnOutput(startTime time.Time, opts SpawnOptions) *SpawnOutput {
	return &SpawnOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       opts.Session,
		CreatedAt:     startTime.UTC().Format(time.RFC3339),
		PresetUsed:    opts.Preset,
		Agents:        []SpawnedAgent{},
		Layout:        "tiled",
	}
}

// MaxSpawnAgents bounds total agents requested in a single spawn call so
// untrusted/dry-run requests cannot trigger OOM slice preallocations.
const MaxSpawnAgents = 256

func validateSpawnRequest(opts SpawnOptions) (string, error) {
	maxAgents := MaxSpawnAgents
	total := 0
	for _, spec := range opts.agentCounts() {
		if spec.count < 0 {
			return "", fmt.Errorf("--spawn-%s must be zero or greater, got %d", agentTypeShort(spec.agentType), spec.count)
		}
		if spec.count > maxAgents-total {
			return "", fmt.Errorf("requested agent count exceeds supported pane capacity (%d)", maxAgents)
		}
		total += spec.count
	}
	if total == 0 {
		return "", errors.New("no agents specified (use built-in or registered plugin spawn counts)")
	}
	if !opts.AssignWork {
		return "", nil
	}
	strategy, err := normalizeAssignStrategyStrict(opts.AssignStrategy)
	if err != nil {
		return "", err
	}
	return strategy, nil
}

// validateSpawnStagger rejects an unsupported stagger mode or an out-of-range
// stagger delay before any lifecycle side effect.
func validateSpawnStagger(opts SpawnOptions) error {
	if err := config.ValidateSpawnStaggerMode(opts.StaggerMode); err != nil {
		return fmt.Errorf("--spawn-stagger-mode %w", err)
	}
	if err := config.ValidateSpawnStaggerDelay(opts.StaggerDelay); err != nil {
		return fmt.Errorf("--spawn-stagger-delay %w", err)
	}
	return nil
}

// hasInitialPrompt reports whether a --spawn-prompt should be delivered.
func (opts SpawnOptions) hasInitialPrompt() bool {
	return strings.TrimSpace(opts.Prompt) != ""
}

// deliversPrompts reports whether the spawn delivers any prompt, and so
// paces deliveries and reports a stagger plan.
func (opts SpawnOptions) deliversPrompts() bool {
	return opts.AssignWork || opts.hasInitialPrompt()
}

func (opts SpawnOptions) readinessTimeout() time.Duration {
	if opts.ReadyTimeout > 0 {
		return opts.ReadyTimeout
	}
	return 30 * time.Second
}

// composeSpawnWorkPrompt prefixes a work-assignment prompt with the initial
// --spawn-prompt so both reach the agent in one paced, atomic delivery.
func composeSpawnWorkPrompt(initialPrompt, workPrompt string) string {
	if strings.TrimSpace(initialPrompt) == "" {
		return workPrompt
	}
	return initialPrompt + "\n\n" + workPrompt
}

// spawnAgentPaneRange returns the first pane index agents occupy and how many
// agent panes the request needs. Pane 0 is reserved for the user unless
// NoUserPane is set; agents of every type follow it positionally.
func spawnAgentPaneRange(opts SpawnOptions) (start, count int) {
	if !opts.NoUserPane {
		start = 1
	}
	count = opts.totalAgentCount()
	return start, count
}

// totalAgentCount is the number of agent panes a robot spawn requests across
// every supported type.
func (opts SpawnOptions) totalAgentCount() int {
	total := 0
	for _, spec := range opts.agentCounts() {
		total += spec.count
	}
	return total
}

type spawnAgentCount struct {
	agentType string
	count     int
}

// agentCounts preserves built-in pane ordering and appends plugin names in a
// stable order. Admission, preview, and execution consume the same inventory.
func (opts SpawnOptions) agentCounts() []spawnAgentCount {
	counts := []spawnAgentCount{
		{"claude", opts.CCCount}, {"codex", opts.CodCount},
		{"gemini", opts.GmiCount}, {"antigravity", opts.AgyCount},
		{"grok", opts.GrokCount}, {"omp", opts.OmpCount}, {"oc", opts.OcCount},
		{"ollama", opts.OllamaCount}, {"aider", opts.AiderCount},
		{"cursor", opts.CursorCount}, {"windsurf", opts.WindsurfCount},
	}
	names := make([]string, 0, len(opts.PluginAgents))
	for name := range opts.PluginAgents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		counts = append(counts, spawnAgentCount{name, opts.PluginAgents[name].Count})
	}
	return counts
}

// validateSpawnPaneBaselines preflights every agent pane of the final
// topology, for every agent type, before any launch. A reused pane that is
// already running a process would otherwise receive the launch command as
// keystrokes while send-keys reports success (#291).
func validateSpawnPaneBaselines(ctx context.Context, panes []tmux.Pane, opts SpawnOptions) error {
	start, count := spawnAgentPaneRange(opts)
	for i := 0; i < count; i++ {
		paneIndex := start + i
		if paneIndex >= len(panes) {
			return fmt.Errorf("requested agent pane %d is unavailable", i+1)
		}
		if err := tmux.ValidatePaneLaunchBaselineSettledContext(ctx, opts.Session, panes[paneIndex]); err != nil {
			return fmt.Errorf("agent pane %d: %w", i+1, err)
		}
	}
	return nil
}

// validateExistingSpawnPaneBaselines checks the panes an existing session
// already has before any new panes are split, so an occupied target refuses
// the spawn before the topology is mutated.
func validateExistingSpawnPaneBaselines(ctx context.Context, panes []tmux.Pane, opts SpawnOptions) error {
	start, count := spawnAgentPaneRange(opts)
	for i := 0; i < count; i++ {
		paneIndex := start + i
		if paneIndex >= len(panes) {
			break
		}
		if err := tmux.ValidatePaneLaunchBaselineSettledContext(ctx, opts.Session, panes[paneIndex]); err != nil {
			return fmt.Errorf("agent pane %d: %w", i+1, err)
		}
	}
	return nil
}

func spawnLifecycleDeps(custom *SpawnLifecycleDependencies) SpawnLifecycleDependencies {
	deps := SpawnLifecycleDependencies{
		AcquireAdmission: acquireLocalSpawnAdmission,
		CollectPressure: func(ctx context.Context) pressure.Snapshot {
			return collectSystemPressureSnapshot(ctx)
		},
		IsTMUXInstalled:     tmux.IsInstalled,
		GetAllPanes:         tmux.GetAllPanesContext,
		SessionExists:       tmux.SessionExistsContext,
		CreateSession:       tmux.CreateSessionWithHistoryLimitContext,
		RecordWorktreeMode:  session.RecordWorktreeMode,
		GetPanes:            tmux.GetPanesContext,
		SplitWindow:         tmux.SplitWindowContext,
		ApplyTiledLayout:    tmux.ApplyTiledLayoutContext,
		LaunchAgent:         launchAgent,
		WaitForReady:        waitForAgentsReady,
		StartSessionMonitor: resilience.StartSessionMonitor,
		Now:                 time.Now,
		Wait: func(ctx context.Context, delay time.Duration) error {
			return dispatchsvc.TimerPacer{}.Wait(ctx, dispatchsvc.Pace{Delay: delay})
		},
		LoadRateLimits:       loadSpawnRateLimits,
		GeminiPostSpawnSetup: session.RunGeminiPostSpawnSetup,
	}
	if custom == nil {
		return deps
	}
	if custom.AcquireAdmission != nil {
		deps.AcquireAdmission = custom.AcquireAdmission
	}
	if custom.CollectPressure != nil {
		deps.CollectPressure = custom.CollectPressure
	}
	if custom.IsTMUXInstalled != nil {
		deps.IsTMUXInstalled = custom.IsTMUXInstalled
	}
	if custom.GetAllPanes != nil {
		deps.GetAllPanes = custom.GetAllPanes
	}
	if custom.SessionExists != nil {
		deps.SessionExists = custom.SessionExists
	}
	if custom.CreateSession != nil {
		deps.CreateSession = custom.CreateSession
		// A simulated tmux session has no server-local options to mutate.
		deps.RecordWorktreeMode = func(context.Context, string, string, bool) error { return nil }
	}
	if custom.RecordWorktreeMode != nil {
		deps.RecordWorktreeMode = custom.RecordWorktreeMode
	}
	if custom.GetPanes != nil {
		deps.GetPanes = custom.GetPanes
	}
	if custom.SplitWindow != nil {
		deps.SplitWindow = custom.SplitWindow
	}
	if custom.ApplyTiledLayout != nil {
		deps.ApplyTiledLayout = custom.ApplyTiledLayout
	}
	if custom.LaunchAgent != nil {
		deps.LaunchAgent = custom.LaunchAgent
	}
	if custom.WaitForReady != nil {
		deps.WaitForReady = custom.WaitForReady
	}
	if custom.StartSessionMonitor != nil {
		deps.StartSessionMonitor = custom.StartSessionMonitor
	}
	if custom.Now != nil {
		deps.Now = custom.Now
	}
	if custom.Wait != nil {
		deps.Wait = custom.Wait
	}
	if custom.LoadRateLimits != nil {
		deps.LoadRateLimits = custom.LoadRateLimits
	}
	if custom.CAAMSeatResolver != nil {
		deps.CAAMSeatResolver = custom.CAAMSeatResolver
	}
	if custom.HookExecutor != nil {
		deps.HookExecutor = custom.HookExecutor
	}
	if custom.GeminiPostSpawnSetup != nil {
		deps.GeminiPostSpawnSetup = custom.GeminiPostSpawnSetup
	} else if custom.CreateSession != nil {
		// Mock-tmux unit tests inject CreateSession without live tmux panes;
		// avoid hanging 30s polling real tmux for Gemini prompts unless the
		// test supplies a GeminiPostSpawnSetup port.
		deps.GeminiPostSpawnSetup = nil
	}
	return deps
}

// SpawnRecovery distinguishes prepared handoff context from confirmed prompt
// dispatch. DeliveredTo names only panes whose prompt delivery succeeded; it
// remains empty for previews, readiness failures, and refused deliveries.
type SpawnRecovery struct {
	HandoffPath  string   `json:"handoff_path,omitempty"`  // Path to handoff file
	HandoffAge   string   `json:"handoff_age,omitempty"`   // Human-readable age
	Goal         string   `json:"goal,omitempty"`          // What previous session achieved
	Now          string   `json:"now,omitempty"`           // What this session should do
	Status       string   `json:"status,omitempty"`        // Previous session status
	Outcome      string   `json:"outcome,omitempty"`       // Previous session outcome
	InjectedText string   `json:"injected_text,omitempty"` // Prepared, bounded context filtered for reporting; consult delivered_to for dispatch evidence
	DeliveredTo  []string `json:"delivered_to"`
	Warning      string   `json:"warning,omitempty"` // Optional recovery failed; spawning can still proceed
	// Keep the source until policy has inspected it: formatting and budget
	// clipping can otherwise leave an unrecognizable prefix of a secret.
	source *recovery.HandoffContext
}

// SpawnAssignment represents a work assignment to a spawned agent.
type SpawnAssignment struct {
	Pane              string `json:"pane"` // Pane reference (e.g., "0.1")
	PaneID            string `json:"pane_id,omitempty"`
	AgentType         string `json:"agent_type"`  // claude, codex, gemini
	BeadID            string `json:"bead_id"`     // Assigned bead ID
	BeadTitle         string `json:"bead_title"`  // Bead title for context
	Priority          string `json:"priority"`    // Bead priority (P0-P4)
	Claimed           bool   `json:"claimed"`     // Whether bead was successfully claimed (marked in_progress)
	PromptSent        bool   `json:"prompt_sent"` // Whether the work prompt was sent to the agent
	ClaimActor        string `json:"claim_actor,omitempty"`
	IdempotencyKey    string `json:"idempotency_key,omitempty"`
	DispatchReceiptID string `json:"dispatch_receipt_id,omitempty"`
	ReservationIDs    []int  `json:"reservation_ids,omitempty"`
	ClaimError        string `json:"claim_error,omitempty"`   // Error during claim, if any
	PromptError       string `json:"prompt_error,omitempty"`  // Error sending prompt, if any
	AssignReason      string `json:"assign_reason,omitempty"` // Strategy rationale for this pairing (e.g. skill-matched capability score)
	DeliveredAt       string `json:"delivered_at,omitempty"`  // When this run delivered the work prompt (RFC3339Nano); see stagger.schedule
	// CASSInjection and MemoryInjection report the work prompt's enrichment,
	// as on --robot-bulk-assign. Absent when enrichment was not requested or
	// a recorded intent was replayed without re-querying.
	CASSInjection   *CASSInjectionInfo `json:"cass_injection,omitempty"`
	MemoryInjection *CMInjectionInfo   `json:"memory_injection,omitempty"`
}

// SpawnPromptDelivery is one agent's --spawn-prompt delivery outcome.
type SpawnPromptDelivery struct {
	Pane        string `json:"pane"`
	PaneID      string `json:"pane_id,omitempty"`
	AgentType   string `json:"agent_type"`
	Order       int    `json:"order"` // 1-based position in stagger.schedule
	PromptSent  bool   `json:"prompt_sent"`
	DeliveredAt string `json:"delivered_at,omitempty"` // RFC3339Nano, present when prompt_sent
	Error       string `json:"error,omitempty"`
}

// SpawnedAgent represents an agent created during spawn.
type SpawnedAgent struct {
	Pane string `json:"pane"`
	// PaneID is the stable tmux pane id (%N), the key of agent_mail.agent_map.
	PaneID string `json:"pane_id,omitempty"`
	// AgentMailName is the canonical Agent Mail identity published for the
	// pane before launch; absent when registration is disabled or failed.
	AgentMailName       string `json:"agent_mail_name,omitempty"`
	Name                string `json:"name,omitempty"`
	Type                string `json:"type"`
	Variant             string `json:"variant,omitempty"`
	Persona             string `json:"persona,omitempty"`
	CAAMProfile         string `json:"caam_profile,omitempty"`
	PersonaPromptSource string `json:"persona_prompt_source,omitempty"`
	WorktreePath        string `json:"worktree_path,omitempty"`
	Title               string `json:"title"`
	Ready               bool   `json:"ready"`
	StartupMs           int64  `json:"startup_ms"`
	CredentialIsolated  *bool  `json:"credential_isolated,omitempty"`
	Error               string `json:"error,omitempty"`
}

// paneSelector keeps a launch bound to its tmux identity after panes move or
// indices are reused. A recorded ID must never fall back to its former slot.
func (a SpawnedAgent) paneSelector() string {
	if id := strings.TrimSpace(a.PaneID); id != "" {
		return id
	}
	return a.Pane
}

func collectSpawnAdmissionInputWithPanes(
	ctx context.Context,
	opts SpawnOptions,
	cfg *config.Config,
	totalAgents, totalPanes int,
	getAllPanes func(context.Context) (map[string][]tmux.Pane, error),
) pressure.SpawnAdmissionInput {
	return collectSpawnAdmissionInputWithDeps(ctx, opts, cfg, totalAgents, totalPanes, getAllPanes, collectSystemPressureSnapshot)
}

func collectSpawnAdmissionInputWithDeps(
	ctx context.Context,
	opts SpawnOptions,
	cfg *config.Config,
	totalAgents, totalPanes int,
	getAllPanes func(context.Context) (map[string][]tmux.Pane, error),
	collectPressure func(context.Context) pressure.Snapshot,
) pressure.SpawnAdmissionInput {
	input := pressure.SpawnAdmissionInput{
		Session:         opts.Session,
		RequestedAgents: totalAgents,
		RequestedPanes:  totalPanes,
		RequestedByType: map[string]int{
			"claude": opts.CCCount, "codex": opts.CodCount,
			"gemini": opts.GmiCount, "antigravity": opts.AgyCount,
			"grok": opts.GrokCount, "omp": opts.OmpCount, "opencode": opts.OcCount,
			"ollama": opts.OllamaCount, "aider": opts.AiderCount,
			"cursor": opts.CursorCount, "windsurf": opts.WindsurfCount,
		},
		RunningByType: make(map[string]int),
	}

	for name, spec := range opts.PluginAgents {
		input.RequestedByType[name] = spec.Count
	}

	if cfg == nil || cfg.SpawnPacing.Enabled {
		input.LargeSpawnThreshold = pressure.DefaultBudget().MaxPipelineFanout
		if cfg != nil {
			if cfg.SpawnPacing.MaxConcurrentSpawns > 0 {
				input.LargeSpawnThreshold = cfg.SpawnPacing.MaxConcurrentSpawns
			}
			input.MaxAgents = spawnAdmissionAgentLimit(cfg)
			input.MaxAgentsByType = spawnAdmissionAgentTypeLimits(cfg)
		}
		if collectPressure == nil {
			collectPressure = collectSystemPressureSnapshot
		}
		input.Pressure = collectPressure(ctx)
	}

	panesBySession, err := getAllPanes(ctx)
	if err != nil {
		input.InventoryError = "enumerate tmux fleet: " + err.Error()
		return input
	}
	input.RunningSessions = len(panesBySession)
	for session, panes := range panesBySession {
		if session == opts.Session {
			input.SessionPanes = len(panes)
		}
		input.CurrentPanes += len(panes)
		for _, pane := range panes {
			if isSpawnAdmissionAgentPane(pane) {
				input.RunningAgents++
				input.RunningByType[spawnAdmissionAgentType(pane.Type)]++
			}
		}
	}
	return input
}

func spawnAdmissionAgentLimit(cfg *config.Config) int {
	if cfg == nil {
		return 0
	}
	caps := cfg.SpawnPacing.AgentCaps
	total := 0
	for _, cap := range []int{caps.ClaudeMaxConcurrent, caps.CodexMaxConcurrent, caps.GeminiMaxConcurrent, caps.OmpMaxConcurrent} {
		if cap > 0 {
			if total > int(^uint(0)>>1)-cap {
				return int(^uint(0) >> 1)
			}
			total += cap
		}
	}
	return total
}

func spawnAdmissionAgentTypeLimits(cfg *config.Config) map[string]int {
	if cfg == nil || len(cfg.SpawnPacing.AgentTypeLimits) == 0 {
		return nil
	}
	limits := make(map[string]int, len(cfg.SpawnPacing.AgentTypeLimits))
	for kind, count := range cfg.SpawnPacing.AgentTypeLimits {
		limits[kind] = count
	}
	return limits
}

// needsSpawnAdmissionFence uses the final policy (including assignment policy)
// and expanded recipe counts. Previews never acquire or create a lock file.
func needsSpawnAdmissionFence(opts SpawnOptions, cfg *config.Config) bool {
	if opts.DryRun || cfg == nil || !cfg.SpawnPacing.Enabled {
		return false
	}
	if spawnAdmissionAgentLimit(cfg) > 0 {
		return true
	}
	for _, limit := range cfg.SpawnPacing.AgentTypeLimits {
		if limit > 0 {
			return true
		}
	}
	return false
}

func acquireLocalSpawnAdmission(ctx context.Context) (func(), error) {
	if tmux.DefaultClient.Remote != "" {
		return nil, errors.New("remote tmux requires host-side admission; a local fence cannot protect a remote fleet")
	}
	return pressure.AcquireSpawnAdmission(ctx)
}

func beginSpawnAdmission(ctx context.Context, opts SpawnOptions, cfg *config.Config,
	deps SpawnLifecycleDependencies, output *SpawnOutput, totalAgents, totalPanes int,
) (func(), bool) {
	if !needsSpawnAdmissionFence(opts, cfg) {
		return func() {}, true
	}
	var release func()
	var err error
	if deps.AcquireAdmission == nil {
		err = errors.New("spawn admission ownership port is unavailable")
	} else {
		release, err = deps.AcquireAdmission(ctx)
	}
	if release != nil {
		// Even a defective injected port must not cause a double unlock or
		// leave an acquired fence behind when it returns an error.
		release = sync.OnceFunc(release)
	}
	if err == nil && release == nil {
		err = errors.New("spawn admission returned no ownership release")
	}
	if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
		if release != nil {
			release()
		}
		setSpawnCancellation(output, cancelErr)
		return nil, false
	}
	if err != nil {
		if release != nil {
			release()
		}
		reason := "spawn_admission_unavailable"
		hint := "Restore local admission locking in the shared user cache directory before retrying"
		if errors.Is(err, pressure.ErrSpawnAdmissionBusy) {
			reason = "spawn_admission_busy"
			hint = "Another local spawn is still launching; retry after it finishes"
		}
		output.Admission = &pressure.SpawnAdmission{
			Decision: pressure.SpawnAdmissionDefer, Reason: reason, Hint: hint,
			Session: opts.Session, RequestedAgents: totalAgents, RequestedPanes: totalPanes,
			AgentInventoryAvailable: false, AgentInventoryError: "fleet was not read because admission ownership was not acquired",
		}
		output.Error = fmt.Sprintf("spawn admission unavailable: %v", err)
		output.RobotResponse = NewErrorResponse(err, ErrCodeResourceBusy, hint)
		return nil, false
	}
	return release, true
}

// spawnAdmissionAgentType translates tmux's canonical short identifiers into
// the public configuration vocabulary. Keep all live/requested count keys in
// that vocabulary so aliases cannot hide existing agents from their limits.
func spawnAdmissionAgentType(kind tmux.AgentType) string {
	switch kind.Canonical() {
	case tmux.AgentClaude:
		return "claude"
	case tmux.AgentCodex:
		return "codex"
	case tmux.AgentGemini:
		return "gemini"
	case tmux.AgentAntigravity:
		return "antigravity"
	case tmux.AgentOpencode:
		return "opencode"
	default:
		return string(kind.Canonical())
	}
}

// collectSystemPressureSnapshot reads live system pressure for spawn admission.
// Injectable so unit tests stay deterministic under noisy shared-host loads.
var collectSystemPressureSnapshot = defaultCollectSystemPressureSnapshot

func defaultCollectSystemPressureSnapshot(ctx context.Context) pressure.Snapshot {
	pressureCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	g := pressure.New(pressure.Config{
		Mode:      pressure.ModeEnforce,
		Providers: []pressure.Provider{pressure.NewSystemProvider()},
	})
	return g.Refresh(pressureCtx)
}

func isSpawnAdmissionAgentPane(pane tmux.Pane) bool {
	agentType := pane.Type.Canonical()
	return agentType != "" && agentType != tmux.AgentUser
}

// GetSpawn creates a session with agents and returns structured output.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetSpawn(ctx context.Context, opts SpawnOptions, cfg *config.Config) (*SpawnOutput, error) {
	if ctx == nil {
		return nil, errors.New("robot spawn context is required")
	}
	startTime := time.Now()
	output := newSpawnOutput(startTime, opts)
	defer func() {
		recordSpawnRecoveryDeliveries(output)
		// Reporting must not rewrite the prompt before dispatch: block mode
		// still needs the original input to refuse a sensitive handoff. Use
		// the final effective policy, including assignment's project overlay.
		sanitizeSpawnRecoveryReport(output.Recovery, cfg)
	}()
	correlationID := audit.NewCorrelationID()
	auditStart := time.Now()
	auditWorkingDir := ""
	auditSessionCreated := false
	auditPanesAdded := 0

	// Validate project name unconditionally: "--" is reserved for labels.
	if err := config.ValidateProjectName(opts.Session); err != nil {
		output.RobotResponse = NewErrorResponse(err, ErrCodeInvalidFlag, "Project names cannot contain '--' (reserved as label separator)")
		output.Error = err.Error()
		return output, nil
	}
	if trimmed := strings.TrimSpace(opts.ConfigPath); trimmed != "" {
		path, err := filepath.Abs(config.ExpandHome(trimmed))
		if err != nil {
			output.Error = "cannot resolve selected spawn configuration"
			output.RobotResponse = NewErrorResponse(err, ErrCodeInvalidFlag, "Use an absolute configuration path")
			return output, nil
		}
		opts.ConfigPath = path
	}

	// Apply goal label to session name (bd-1933u)
	if opts.Label != "" {
		if err := config.ValidateLabel(opts.Label); err != nil {
			labelErr := fmt.Errorf("invalid label: %w", err)
			output.RobotResponse = NewErrorResponse(labelErr, ErrCodeInvalidFlag, "Use a valid label (alphanumeric, dash, underscore)")
			output.Error = labelErr.Error()
			return output, nil
		}
		opts.Session = config.FormatSessionName(opts.Session, opts.Label)
		output.Session = opts.Session
	}

	prepared, pluginErr := prepareSpawnPlugins(opts)
	if pluginErr != nil {
		output.Error = pluginErr.Error()
		output.RobotResponse = NewErrorResponse(pluginErr, ErrCodeInvalidFlag, "Install a valid agent preset beside the selected NTM config")
		return output, nil
	}
	opts = prepared
	expanded, selectedRecipe, recipeErr := loadSpawnRecipe(opts, cfg)
	if recipeErr != nil {
		output.Error = recipeErr.Error()
		output.RobotResponse = NewErrorResponse(recipeErr, ErrCodeInvalidFlag,
			"Choose a valid recipe without explicit counts; inspect ntm recipes show <name>")
		if strings.Contains(recipeErr.Error(), config.ErrCodeIDEOnlyHarness) {
			output.RobotResponse = NewErrorResponse(
				recipeErr,
				ErrCodeInvalidFlag,
				"Override [agents] windsurf in config.toml with a custom terminal command, or use a terminal harness in the recipe",
			)
			output.StructuredError = NewStructuredError(ErrCodeIDEOnlyHarness, recipeErr.Error()).
				WithPhase("preflight").
				WithDetails(NewErrorDetails().WithAgentType("windsurf")).
				WithRecoveryHint("Override [agents] windsurf in config.toml with a non-GUI terminal command, or replace windsurf in the recipe")
		}
		return output, nil
	}
	opts = expanded
	output.PresetUsed = opts.Preset

	expandedPersonas, personaErr := expandSpawnPersonasAndProfileSet(opts, cfg)
	if personaErr != nil {
		output.Error = personaErr.Error()
		output.RobotResponse = NewErrorResponse(personaErr, ErrCodeInvalidFlag, "Check --spawn-persona / --spawn-profile-set names and requested agent counts")
		return output, nil
	}
	opts = expandedPersonas
	output.ProfileSet = opts.ProfileSet

	if staggerErr := validateSpawnStagger(opts); staggerErr != nil {
		output.Error = staggerErr.Error()
		output.RobotResponse = NewErrorResponse(staggerErr, ErrCodeInvalidFlag,
			"Use --spawn-stagger-mode=none|fixed|smart and a --spawn-stagger-delay between 0 and 5m (e.g. 20s)")
		return output, nil
	}
	assignStrategy, validationErr := validateSpawnRequest(opts)
	if validationErr != nil {
		output.Error = validationErr.Error()
		output.RobotResponse = NewErrorResponse(validationErr, ErrCodeInvalidFlag, "Use non-negative agent counts and a supported assignment strategy")
		return output, nil
	}
	if wtOptErr := session.ValidateSpawnWorktreeOptions(opts.UseWorktrees, opts.WorktreeName, opts.totalAgentCount()); wtOptErr != nil {
		output.Error = wtOptErr.Error()
		output.RobotResponse = NewErrorResponse(wtOptErr, ErrCodeInvalidFlag, "Use --spawn-worktree-name only for single-agent spawns")
		return output, nil
	}
	if opts.WindsurfCount > 0 {
		configuredWindsurf := ""
		if cfg != nil {
			configuredWindsurf = cfg.Agents.Windsurf
		}
		if wsErr := config.ValidateWindsurfTerminalHarness(configuredWindsurf); wsErr != nil {
			output.Error = wsErr.Error()
			output.RobotResponse = NewErrorResponse(
				wsErr,
				ErrCodeInvalidFlag,
				"Override [agents] windsurf in config.toml with a custom terminal command, or spawn a terminal harness (cc, cod, agy, cursor, aider, oc, omp, ollama, pi)",
			)
			output.StructuredError = NewStructuredError(ErrCodeIDEOnlyHarness, wsErr.Error()).
				WithPhase("preflight").
				WithDetails(NewErrorDetails().WithAgentType("windsurf")).
				WithRecoveryHint("Override [agents] windsurf in config.toml with a non-GUI terminal command, or use a terminal harness")
			return output, nil
		}
	}
	// Advisory model did-you-mean: a requested model override that resolves
	// to an ID unknown to the model registry but a small edit away from a
	// known one is almost always a typo (field evidence: near-miss IDs on
	// spawn). The spawn still proceeds so custom model IDs keep working.
	output.ModelHints = spawnModelHints(cfg, opts)

	// Render launch commands up front so a model/effort override that the
	// configured launch template cannot honor fails before any tmux session or
	// pane is created (bd-rr8gn).
	commandConfig := cfg
	if selectedRecipe != nil && commandConfig == nil {
		commandConfig = config.Default()
	}
	agentCommands, agentCommandsErr := getAgentCommandsWithOverrides(commandConfig, opts)
	if agentCommandsErr != nil {
		output.Error = agentCommandsErr.Error()
		output.RobotResponse = NewErrorResponse(
			agentCommandsErr,
			ErrCodeInvalidFlag,
			"Fix the [agents] launch command template or drop the model/effort override",
		)
		return output, nil
	}
	deps := spawnLifecycleDeps(opts.LifecycleDeps)
	if err := ctx.Err(); err != nil {
		setSpawnCancellation(output, err)
		return output, nil
	}
	_ = audit.LogEvent(opts.Session, audit.EventTypeSpawn, audit.ActorSystem, "robot.spawn", map[string]interface{}{
		"phase":           "start",
		"session":         opts.Session,
		"total_agents":    opts.totalAgentCount(),
		"preset":          opts.Preset,
		"no_user_pane":    opts.NoUserPane,
		"dry_run":         opts.DryRun,
		"safety":          opts.Safety,
		"assign_work":     opts.AssignWork,
		"assign_strategy": opts.AssignStrategy,
		"initial_prompt":  opts.hasInitialPrompt(),
		"stagger_mode":    opts.StaggerMode,
		"correlation_id":  correlationID,
	}, nil)
	defer func() {
		agentsLaunched := 0
		if output != nil {
			agentsLaunched = len(output.Agents)
		}
		success := output != nil && output.Success
		payload := map[string]interface{}{
			"phase":           "finish",
			"session":         opts.Session,
			"total_agents":    opts.totalAgentCount(),
			"preset":          opts.Preset,
			"no_user_pane":    opts.NoUserPane,
			"dry_run":         opts.DryRun,
			"safety":          opts.Safety,
			"assign_work":     opts.AssignWork,
			"assign_strategy": opts.AssignStrategy,
			"session_created": auditSessionCreated,
			"panes_added":     auditPanesAdded,
			"agents_launched": agentsLaunched,
			"success":         success,
			"duration_ms":     time.Since(auditStart).Milliseconds(),
			"working_dir":     auditWorkingDir,
			"correlation_id":  correlationID,
		}
		if output != nil && output.Error != "" {
			payload["error"] = output.Error
		}
		_ = audit.LogEvent(opts.Session, audit.EventTypeSpawn, audit.ActorSystem, "robot.spawn", payload, nil)
	}()

	// Validate session name
	if err := tmux.ValidateSessionName(opts.Session); err != nil {
		output.Error = fmt.Sprintf("invalid session name: %v", err)
		output.RobotResponse = NewErrorResponse(err, ErrCodeInvalidFlag, "Use a valid tmux session name")
		return output, nil
	}

	// Check tmux availability
	if !deps.IsTMUXInstalled() {
		output.Error = "tmux is not installed"
		output.RobotResponse = NewErrorResponse(fmt.Errorf("%s", output.Error), ErrCodeDependencyMissing, "Install tmux to spawn sessions")
		return output, nil
	}

	// Safety check: fail if session already exists (when --spawn-safety is enabled)
	if opts.Safety {
		exists, err := deps.SessionExists(ctx, opts.Session)
		if err != nil {
			if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
				setSpawnCancellation(output, cancelErr)
			} else {
				output.Error = fmt.Sprintf("checking session: %v", err)
				output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux availability")
			}
			return output, nil
		}
		if exists {
			setSpawnSafetyConflict(output, opts.Session)
			return output, nil
		}
	}

	// Get working directory
	dir, dirErr := spawnWorkingDirectory(opts, cfg)
	if dirErr != nil {
		output.Error = fmt.Sprintf("could not determine working directory: %v", dirErr)
		output.RobotResponse = NewErrorResponse(dirErr, ErrCodeInternalError, "Check working directory permissions")
		return output, nil
	}
	output.WorkingDir = dir
	// Surface the key Agent Mail will actually register under whenever it
	// differs from the path NTM was given, so the divergence is checkable
	// instead of silent (ntm-cx4e).
	if canonical := agentmail.CanonicalProjectKey(dir); canonical != dir {
		output.EffectiveProjectKey = canonical
	}
	auditWorkingDir = dir

	var verifiedAssignmentPlan *bv.TriageResponse
	if opts.AssignWork {
		assignmentDeps := spawnAssignmentDeps(opts.AssignmentDeps)
		effectiveConfig, policyErr := assignmentDeps.LoadAssignmentPolicy(dir, opts.ConfigPath, opts.RequireConfig)
		if policyErr != nil {
			output.Error = fmt.Sprintf("load spawn assignment safety policy: %v", policyErr)
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("%s", output.Error),
				ErrCodeInvalidFlag,
				"Fix the selected global config and the spawn project's .ntm/config.toml",
			)
			return output, nil
		}
		cfg = effectiveConfig
		// The authoritative assignment policy replaces cfg (the serve path
		// passes cfg=nil), so launch commands must be re-rendered from the
		// merged config — otherwise serve-spawned AssignWork panes fall back
		// to hardcoded agent commands and ignore the user's [agents]/[models].
		agentCommands, agentCommandsErr = getAgentCommandsWithOverrides(cfg, opts)
		if agentCommandsErr != nil {
			output.Error = agentCommandsErr.Error()
			output.RobotResponse = NewErrorResponse(
				agentCommandsErr,
				ErrCodeInvalidFlag,
				"Fix the [agents] launch command template or drop the model/effort override",
			)
			return output, nil
		}
		operatorGatedLabels := []string(nil)
		var workSourcePolicy worksource.ProjectPolicy
		if effectiveConfig != nil {
			operatorGatedLabels = effectiveConfig.Assign.OperatorGatedLabels
			workSourcePolicy = effectiveConfig.Assign.WorkSource.Policy()
		}
		policyErr = bv.ConfigureProjectOperatorGatedLabels(dir, operatorGatedLabels)
		if policyErr == nil {
			policyErr = bv.ConfigureProjectWorkSourcePolicy(dir, workSourcePolicy)
		}
		if policyErr != nil {
			output.Error = fmt.Sprintf("register spawn assignment safety policy: %v", policyErr)
			output.RobotResponse = NewErrorResponse(
				fmt.Errorf("%s", output.Error),
				ErrCodeInvalidFlag,
				"Use an authoritative project directory for spawn assignment",
			)
			return output, nil
		}

		actionable, actionableErr := readRobotAssignmentPreflight(ctx, dir, opts.DryRun, func() ([]bv.TriageRecommendation, error) {
			return assignmentDeps.FetchActionable(ctx, dir, 0)
		})
		if actionableErr != nil {
			if cancelErr := spawnCancellationError(ctx, actionableErr); cancelErr != nil {
				setSpawnCancellation(output, cancelErr)
			} else {
				output.Error = fmt.Sprintf("verify actionable spawn work: %v", actionableErr)
				code, hint := ErrCodeInternalError, "Ensure bv plan output and live br labels are complete and valid"
				if staleCode, staleHint, ok := staleWorkError(actionableErr); ok {
					code, hint = staleCode, staleHint
				}
				output.RobotResponse = NewErrorResponse(fmt.Errorf("%s", output.Error), code, hint)
				output.WorkSourceMismatch = staleWorkReceipt(actionableErr)
			}
			return output, nil
		}
		actionable = filterAssignableActionableRecommendationsForProject(dir, actionable, 0)
		verifiedAssignmentPlan = restrictTriageToAssignable(nil, actionable)
	}

	recipeLaunches, recipeErr := renderSpawnRecipe(opts, selectedRecipe, cfg)
	if recipeErr != nil {
		output.Error = recipeErr.Error()
		output.RobotResponse = NewErrorResponse(recipeErr, ErrCodeInvalidFlag,
			"Fix the recipe's model/effort or the selected agent command templates")
		return output, nil
	}

	// Recovery is part of the first prompt, including work assignments, so it
	// shares readiness, redaction, pacing, and the final idle gate. Sending it
	// separately would start a turn before the requested work could be sent.
	recoveryCfg := config.DefaultSessionRecoveryConfig()
	if cfg != nil {
		recoveryCfg = cfg.SessionRecovery
	}
	if !opts.NoRecovery && recoveryCfg.Enabled && recoveryCfg.AutoInjectOnSpawn {
		recoveryCtx, cancelRecovery := context.WithTimeout(ctx, recoveryCfg.GetTimeout())
		prepared, recoveryErr := loadLatestHandoff(recoveryCtx, dir, opts.Session, recoveryCfg.MaxRecoveryTokens)
		cancelRecovery()
		if err := ctx.Err(); err != nil {
			setSpawnCancellation(output, err)
			return output, nil
		}
		if recoveryErr != nil {
			output.Recovery = &SpawnRecovery{DeliveredTo: []string{}, Warning: recoveryErr.Error()}
		} else if prepared != nil {
			output.Recovery = prepared
			redactCfg := config.DefaultRedactionConfig()
			if cfg != nil {
				redactCfg = cfg.Redaction
			}
			policy := redactCfg.ToRedactionLibConfig()
			if !opts.DryRun && (policy.Mode == redaction.ModeRedact || policy.Mode == redaction.ModeBlock) {
				filtered, policyErr := inspectSpawnHandoff(prepared.source, policy)
				if policyErr != nil {
					output.Error = policyErr.Error()
					output.RobotResponse = NewErrorResponse(policyErr, ErrCodePromptSendFailed,
						"Review the handoff's sensitive content or spawn with recovery explicitly suppressed")
					return output, nil
				}
				prepared.InjectedText = recovery.TruncateHandoffPrompt(
					recovery.GetInjectionForType(recovery.SessionFreshSpawn, filtered, nil),
					spawnHandoffByteBudget(recoveryCfg.MaxRecoveryTokens),
				)
			}
			if opts.hasInitialPrompt() {
				opts.Prompt = composeSpawnWorkPrompt(prepared.InjectedText, opts.Prompt)
			} else {
				opts.Prompt = prepared.InjectedText
			}
		}
	}

	totalAgents := opts.totalAgentCount()

	// Calculate total panes needed
	totalPanes := totalAgents
	if !opts.NoUserPane {
		totalPanes++
	}

	// Count and launch under ONE cross-process fence. Acquiring after the
	// inventory read would still let concurrent requests spend the same seats.
	releaseAdmission, admitted := beginSpawnAdmission(ctx, opts, cfg, deps, output, totalAgents, totalPanes)
	if !admitted {
		return output, nil
	}
	defer releaseAdmission()

	var admissionTopologyErr error
	admissionInput := collectSpawnAdmissionInputWithDeps(
		ctx, opts, cfg, totalAgents, totalPanes,
		func(callCtx context.Context) (map[string][]tmux.Pane, error) {
			panesBySession, err := deps.GetAllPanes(callCtx)
			admissionTopologyErr = err
			return panesBySession, err
		},
		deps.CollectPressure,
	)
	if cancelErr := spawnCancellationError(ctx, admissionTopologyErr); cancelErr != nil {
		setSpawnCancellation(output, cancelErr)
		return output, nil
	}
	admission := pressure.EvaluateSpawnAdmission(admissionInput)
	admission.Serialized = needsSpawnAdmissionFence(opts, cfg)
	output.Admission = &admission
	if err := ctx.Err(); err != nil {
		setSpawnCancellation(output, err)
		return output, nil
	}
	if !opts.DryRun && admission.Decision != pressure.SpawnAdmissionAdmit {
		output.Error = fmt.Sprintf("spawn admission %s: %s", admission.Decision, admission.Reason)
		hint := admission.Hint
		if hint == "" {
			hint = "Reduce requested agents or wait for resource headroom"
		}
		output.RobotResponse = NewErrorResponse(fmt.Errorf("%s", output.Error), ErrCodeResourceBusy, hint)
		return output, nil
	}
	// Plugin requests can have per-pane template variables. Freeze every
	// selected slot after resource admission but before creating or splitting
	// panes, so a later invalid template cannot leave a partially launched team.
	if selectedRecipe == nil {
		recipeLaunches, recipeErr = renderSpawnPluginRequests(opts, cfg, dir)
		if recipeErr != nil {
			output.Error = recipeErr.Error()
			output.RobotResponse = NewErrorResponse(recipeErr, ErrCodeInvalidFlag, "Fix the selected agent plugin command, environment, or model/effort override")
			return output, nil
		}
	}

	type launchRequest struct {
		agentType string
		number    int
	}
	launchRequests := make([]launchRequest, 0, totalAgents)
	for _, spec := range opts.agentCounts() {
		for i := 0; i < spec.count; i++ {
			launchRequests = append(launchRequests, launchRequest{agentType: spec.agentType, number: i + 1})
		}
	}

	// Build CAAM seat plan via shared ORI spawn engine (ntm#319, bd-rc2-track-2-harness-ori-3ydfr.2).
	// Pinned panes (--spawn-persona, --spawn-profile-set, recipe persona) are never re-ranked.
	seatCandidates := make([]session.CAAMSeatCandidate, 0, len(launchRequests))
	for i, req := range launchRequests {
		_, pinned := opts.slotPersonas[spawnRecipeKey{agentType: req.agentType, number: req.number}]
		seatCandidates = append(seatCandidates, session.CAAMSeatCandidate{
			Index:  i,
			Type:   req.agentType,
			Pinned: pinned,
		})
	}
	if err := session.ValidateCAAMSeatCompatibility(cfg, seatCandidates); err != nil {
		output.Error = err.Error()
		output.RobotResponse = NewErrorResponse(err, ErrCodeInvalidFlag, "Use Claude isolation outside inherited CAAM profiles and automatic seat selection, or disable agents.claude_isolate_credentials")
		return output, nil
	}
	var seatPlan *session.CAAMSeatPlan
	if deps.CAAMSeatResolver != nil {
		seatPlan = session.PlanCAAMSeatsWithResolver(ctx, cfg, dir, seatCandidates, deps.CAAMSeatResolver)
	} else {
		seatPlan = session.PlanCAAMSeats(ctx, cfg, dir, seatCandidates)
	}
	if err := ctx.Err(); err != nil {
		setSpawnCancellation(output, err)
		return output, nil
	}

	// Preflight isolated worktrees before hooks or session creation (ORI parity with CLI spawn).
	worktreeAgentNames := make([]string, 0, len(launchRequests))
	for _, req := range launchRequests {
		worktreeAgentNames = append(worktreeAgentNames, session.WorktreeAgentName(req.agentType, req.number, opts.WorktreeName))
	}

	// Dry-run mode: show what would happen without executing
	if opts.DryRun {
		if opts.UseWorktrees {
			if _, wtErr := session.PreflightSpawnWorktrees(ctx, dir, opts.Session, worktreeAgentNames); wtErr != nil {
				output.Error = wtErr.Error()
				output.RobotResponse = NewErrorResponse(wtErr, ErrCodeInvalidFlag, "Ensure working directory is a Git repository with at least one commit, or disable --spawn-worktrees")
				return output, nil
			}
		}
		output.DryRun = true
		output.WouldCreate = []SpawnedAgent{}

		// Initialize name map for dry-run preview
		var dryRunNameMap *AgentNameMap
		if len(opts.CustomNames) > 0 {
			dryRunNameMap = NewAgentNameMapWithCustomNames(opts.Session, opts.CustomNames)
		} else {
			dryRunNameMap = NewAgentNameMap(opts.Session)
		}

		// Build list of what would be created
		paneIdx := 0
		if !opts.NoUserPane {
			userPane := fmt.Sprintf("0.%d", paneIdx)
			output.WouldCreate = append(output.WouldCreate, SpawnedAgent{
				Pane:  userPane,
				Name:  dryRunNameMap.AssignNew("user", userPane),
				Type:  "user",
				Title: fmt.Sprintf("%s__user", opts.Session),
				Ready: true,
			})
			paneIdx++
		}

		for reqIdx, req := range launchRequests {
			if reason, skipped := seatPlan.SkipReason(reqIdx); skipped {
				decision, _ := seatPlan.For(reqIdx)
				output.SeatSkips = append(output.SeatSkips, session.CAAMSeatSkip{
					AgentType: agentTypeShort(req.agentType),
					Provider:  decision.Provider,
					Reason:    reason,
				})
				paneIdx++
				continue
			}
			pane := fmt.Sprintf("0.%d", paneIdx)
			personaName := ""
			caamProfile := ""
			if p := opts.slotPersonas[spawnRecipeKey{agentType: req.agentType, number: req.number}]; p != nil {
				personaName = p.Name
			} else if seat, ok := seatPlan.Seat(reqIdx); ok {
				personaName = seat.Persona
				caamProfile = seat.Profile
			}
			title := fmt.Sprintf("%s__%s_%d", opts.Session, agentTypeShort(req.agentType), req.number)
			if personaName != "" {
				title = tmux.FormatPaneName(opts.Session, agentTypeShort(req.agentType), req.number, personaName)
			}
			output.WouldCreate = append(output.WouldCreate, SpawnedAgent{
				Pane:        pane,
				Name:        dryRunNameMap.AssignNew(req.agentType, pane),
				Type:        req.agentType,
				Persona:     personaName,
				CAAMProfile: caamProfile,
				Title:       title,
			})
			paneIdx++
		}

		applySpawnRecipePreview(output.WouldCreate, recipeLaunches)
		if opts.deliversPrompts() {
			// Preview the per-agent delays; scheduled_at stays absent because
			// nothing is delivered.
			_, output.Stagger = planSpawnStagger(opts, dir, output.WouldCreate, deps)
		}
		output.Layout = "tiled"
		return output, nil
	}
	if err := ctx.Err(); err != nil {
		setSpawnCancellation(output, err)
		return output, nil
	}

	// Recheck immediately before lifecycle mutation. In safety mode a session
	// may have appeared while assignment and admission preflights were running.
	sessionCreated := false
	sessionExists, sessionErr := deps.SessionExists(ctx, opts.Session)
	if sessionErr != nil {
		if cancelErr := spawnCancellationError(ctx, sessionErr); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("checking session: %v", sessionErr)
			output.RobotResponse = NewErrorResponse(sessionErr, ErrCodeInternalError, "Check tmux availability")
		}
		return output, nil
	}
	if opts.Safety && sessionExists {
		setSpawnSafetyConflict(output, opts.Session)
		return output, nil
	}

	// Ensure directory exists (only for real spawns, not dry-run).
	if !opts.UseWorktrees {
		if err := os.MkdirAll(dir, 0755); err != nil {
			output.Error = fmt.Sprintf("creating directory: %v", err)
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check directory permissions")
			return output, nil
		}
	}

	// Preflight git worktrees BEFORE running hooks so hooks never run on an invalid checkout.
	wtMgr, wtPreflightErr := func() (*worktrees.WorktreeManager, error) {
		if !opts.UseWorktrees {
			return nil, nil
		}
		return session.PreflightSpawnWorktrees(ctx, dir, opts.Session, worktreeAgentNames)
	}()
	if wtPreflightErr != nil {
		output.Error = wtPreflightErr.Error()
		output.RobotResponse = NewErrorResponse(wtPreflightErr, ErrCodeInvalidFlag, "Ensure working directory is a Git repository with at least one commit, or disable --spawn-worktrees")
		return output, nil
	}

	// Load and execute pre-spawn hooks via shared ORI spawn engine.
	hookExec := deps.HookExecutor
	if hookExec == nil {
		var hookLoadErr error
		hookExec, hookLoadErr = session.LoadSpawnHooks(opts.NoHooks, opts.ConfigPath)
		if hookLoadErr != nil {
			slog.Warn("[robot.spawn] could not load hooks config", "session", opts.Session, "error", hookLoadErr)
		}
	}
	piCount := 0
	if spec, ok := opts.PluginAgents["pi"]; ok && spec.Count > 0 {
		piCount = spec.Count
	}
	hookEnv := session.SpawnHookEnv(session.SpawnHookCounts{
		CC: opts.CCCount, Cod: opts.CodCount, Gmi: opts.GmiCount, Agy: opts.AgyCount,
		Grok: opts.GrokCount, Cursor: opts.CursorCount, Windsurf: opts.WindsurfCount,
		Aider: opts.AiderCount, Opencode: opts.OcCount, Omp: opts.OmpCount,
		Pi: piCount, Ollama: opts.OllamaCount, Total: totalAgents,
	})
	if _, hookErr := session.RunPreSpawnHooks(ctx, hookExec, opts.Session, dir, hookEnv); hookErr != nil {
		if cancelErr := spawnCancellationError(ctx, hookErr); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = hookErr.Error()
			output.RobotResponse = NewErrorResponse(hookErr, ErrCodeInternalError, "Fix failing pre-spawn hook or pass --spawn-no-hooks")
		}
		return output, nil
	}

	// Provision and revalidate isolated worktrees before creating/mutating tmux session.
	var worktreePlan *session.SpawnWorktreePlan
	if opts.UseWorktrees {
		var provErr error
		worktreePlan, _, provErr = session.ProvisionSpawnWorktrees(ctx, wtMgr, worktreeAgentNames)
		if provErr != nil {
			if cancelErr := spawnCancellationError(ctx, provErr); cancelErr != nil {
				setSpawnCancellation(output, cancelErr)
			} else {
				output.Error = provErr.Error()
				output.RobotResponse = NewErrorResponse(provErr, ErrCodeInternalError, "Inspect git worktree state and retry")
			}
			return output, nil
		}
	}

	// Create session if it doesn't exist.
	if !sessionExists {
		if err := ctx.Err(); err != nil {
			setSpawnCancellation(output, err)
			return output, nil
		}
		historyLimit := tmux.DefaultHistoryLimit
		if cfg != nil && cfg.Tmux.HistoryLimit > 0 {
			historyLimit = cfg.Tmux.HistoryLimit
		}
		if err := deps.CreateSession(ctx, opts.Session, dir, historyLimit); err != nil {
			if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
				setSpawnCancellation(output, cancelErr)
			} else {
				output.Error = fmt.Sprintf("creating session: %v", err)
				output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux availability and session name")
			}
			return output, nil
		}
		sessionCreated = true
		auditSessionCreated = true
	}

	// Get current panes
	panes, err := deps.GetPanes(ctx, opts.Session)
	if err != nil {
		if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("getting panes: %v", err)
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux session state")
		}
		return output, nil
	}
	if err := validateExistingSpawnPaneBaselines(ctx, panes, opts); err != nil {
		if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("validating existing agent launch panes: %v", err)
			output.RobotResponse = NewErrorResponse(
				err,
				ErrCodeInternalError,
				"Agents only launch into idle shell panes; free the occupied pane or add agents with `ntm add <session>`",
			)
		}
		return output, nil
	}

	if err := deps.RecordWorktreeMode(ctx, opts.Session, dir, opts.UseWorktrees); err != nil {
		if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("recording session worktree mode: %v", err)
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux session state")
		}
		return output, nil
	}
	// Add more panes if needed
	existingPanes := len(panes)
	if existingPanes < totalPanes {
		toAdd := totalPanes - existingPanes
		auditPanesAdded = toAdd
		for i := 0; i < toAdd; i++ {
			if err := ctx.Err(); err != nil {
				setSpawnCancellation(output, err)
				return output, nil
			}
			if _, err := deps.SplitWindow(ctx, opts.Session, dir); err != nil {
				if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
					setSpawnCancellation(output, cancelErr)
				} else {
					output.Error = fmt.Sprintf("creating pane: %v", err)
					output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux pane layout constraints")
				}
				return output, nil
			}
		}
	}

	// Get updated pane list
	panes, err = deps.GetPanes(ctx, opts.Session)
	if err != nil {
		if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("getting panes: %v", err)
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Check tmux session state")
		}
		return output, nil
	}
	if len(panes) < totalPanes {
		output.Error = fmt.Sprintf(
			"spawn topology has %d pane(s), but %d are required for %d agent(s)",
			len(panes), totalPanes, totalAgents,
		)
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("%s", output.Error),
			ErrCodePaneNotFound,
			"Inspect tmux pane creation and retry the spawn",
		)
		return output, nil
	}
	if err := validateSpawnPaneBaselines(ctx, panes, opts); err != nil {
		output.Error = fmt.Sprintf("validating agent launch panes: %v", err)
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInternalError,
			"Agents only launch into idle shell panes; free the occupied pane or add agents with `ntm add <session>`",
		)
		return output, nil
	}

	// Apply tiled layout
	if err := deps.ApplyTiledLayout(ctx, opts.Session); err != nil {
		if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
		} else {
			output.Error = fmt.Sprintf("applying tiled layout: %v", err)
			output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Inspect tmux layout support and retry")
		}
		return output, nil
	}

	// Initialize agent name map
	var nameMap *AgentNameMap
	if len(opts.CustomNames) > 0 {
		nameMap = NewAgentNameMapWithCustomNames(opts.Session, opts.CustomNames)
	} else {
		nameMap = NewAgentNameMap(opts.Session)
	}

	// Start assigning agents (skip first pane if user pane)
	startIdx := 0
	if !opts.NoUserPane {
		startIdx = 1
		// Add user pane info
		if len(panes) > 0 {
			userPaneRef := panes[0].Ref().Physical()
			userName := nameMap.AssignNew("user", userPaneRef)
			output.Agents = append(output.Agents, SpawnedAgent{
				Pane:      userPaneRef,
				PaneID:    panes[0].ID,
				Name:      userName,
				Type:      "user",
				Title:     panes[0].Title,
				Ready:     true,
				StartupMs: 0,
			})
		}
	}

	launchErrors := make([]error, 0)
	// Map each launched agent's envelope pane address ("w.p") to the tmux
	// pane ID ("%N"). The resilience monitor matches manifest entries against
	// live pane IDs, so the manifest must carry "%N", never the physical
	// address (W1 gate finding on bd-ws1-truth-safety-l5ddi.8).
	monitorPaneIDs := make(map[string]string, len(launchRequests))
	monitorCommands := make(map[string]string, len(launchRequests))
	launchModels := spawnLaunchModels(cfg, opts)
	launch := deps.LaunchAgent
	// Spawn-scoped Agent Mail identity coordinator — the same implementation
	// `ntm spawn` uses (internal/spawnidentity). Lazily initialized: no Agent
	// Mail traffic when registration is disabled or nothing launches.
	identityOpts := spawnidentity.ConfigOptions(cfg)
	identityOpts.PreLaunch = true
	identityOpts.Reporter = spawnIdentityLog{session: opts.Session}
	identityOpts.ListPanes = deps.GetPanes
	identity := spawnidentity.New(dir, opts.Session, identityOpts)
	for i, request := range launchRequests {
		if err := ctx.Err(); err != nil {
			setSpawnCancellation(output, err)
			return output, nil
		}
		pane := panes[startIdx+i]

		// CAAM seat selection skip (shared ORI spawn engine, ntm#319): never
		// fall through to a static pin when the pool is unanswerable or empty.
		if reason, skipped := seatPlan.SkipReason(i); skipped {
			decision, _ := seatPlan.For(i)
			output.SeatSkips = append(output.SeatSkips, session.CAAMSeatSkip{
				AgentType: agentTypeShort(request.agentType),
				Provider:  decision.Provider,
				Reason:    reason,
			})
			slog.Warn("[robot.spawn] seat selection skipped pane",
				"session", opts.Session,
				"pane", pane.ID,
				"harness", request.agentType,
				"provider", decision.Provider,
				"reason", reason,
			)
			continue
		}

		command, model := agentCommands[request.agentType], launchModels[request.agentType]
		var environment map[string]string
		key := spawnRecipeKey(request)
		if spec, ok := recipeLaunches[key]; ok {
			command, model, environment = spec.command, spec.model, spec.environment
		}

		// Resolve persona pin (--spawn-persona, --spawn-profile-set, recipe persona)
		// or CAAM-selected seat persona via the shared ORI spawn engine.
		personaName := ""
		systemPromptFile := ""
		caamProfile := ""
		modelRequested := strings.TrimSpace(model.ModelAlias) != ""
		var activePersona *persona.Persona
		if pinned := opts.slotPersonas[key]; pinned != nil {
			personaName = pinned.Name
			activePersona = pinned
		} else if seat, ok := seatPlan.Seat(i); ok {
			personaName = seat.Persona
			caamProfile = seat.Profile
			if seat.Registered != nil {
				activePersona = seat.Registered
			} else if seat.TypeMismatch {
				slog.Warn(session.CAAMSeatTypeMismatchMessage(request.agentType, seat.Persona),
					"session", opts.Session,
					"pane", pane.ID,
					"harness", request.agentType,
				)
			}
		}
		if activePersona != nil {
			if pinned := opts.slotPersonas[key]; pinned != nil {
				if m := strings.TrimSpace(pinned.Model); m != "" && !modelRequested {
					modelRequested = true
					model.ModelAlias = m
					model.Model = m
					if cfg != nil {
						if resolved := cfg.Models.GetModelName(request.agentType, m); resolved != "" {
							model.Model = resolved
						}
					}
				}
			} else if m, ok := session.CAAMSeatModelOverride(activePersona, modelRequested); ok {
				modelRequested = true
				model.ModelAlias = m
				model.Model = m
				if cfg != nil {
					if resolved := cfg.Models.GetModelName(request.agentType, m); resolved != "" {
						model.Model = resolved
					}
				}
			}
			if effort := strings.TrimSpace(activePersona.ReasoningEffort); effort != "" && model.ReasoningEffort == "" {
				model.ReasoningEffort = effort
			}
			promptFile, promptErr := session.PrepareRequiredPersonaSystemPrompt(activePersona, dir)
			if promptErr != nil {
				failed := SpawnedAgent{
					Pane:    fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index),
					PaneID:  pane.ID,
					Type:    request.agentType,
					Persona: personaName,
					Title:   fmt.Sprintf("%s__%s_%d", opts.Session, agentTypeShort(request.agentType), request.number),
					Name:    nameMap.AssignNew(request.agentType, fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)),
					Error:   promptErr.Error(),
				}
				output.Agents = append(output.Agents, failed)
				launchErrors = append(launchErrors, fmt.Errorf("%s agent %d: %w", request.agentType, request.number, promptErr))
				continue
			}
			systemPromptFile = promptFile
		}
		if personaName != "" || systemPromptFile != "" {
			if rendered, renderErr := renderAgentCommandForSlot(cfg, opts, request.agentType, request.number, dir, model, modelRequested, personaName, systemPromptFile); renderErr != nil {
				failed := SpawnedAgent{
					Pane:    fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index),
					PaneID:  pane.ID,
					Type:    request.agentType,
					Persona: personaName,
					Title:   fmt.Sprintf("%s__%s_%d", opts.Session, agentTypeShort(request.agentType), request.number),
					Name:    nameMap.AssignNew(request.agentType, fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)),
					Error:   renderErr.Error(),
				}
				output.Agents = append(output.Agents, failed)
				launchErrors = append(launchErrors, fmt.Errorf("%s agent %d: %w", request.agentType, request.number, renderErr))
				continue
			} else if rendered != "" {
				command = rendered
			}
		}
		if agentsession.ResumeProvider(request.agentType) == "pi" {
			command = agentsession.PinPiLaunchSession(command)
		}
		var claudeCredIsolated *bool
		var claudeLaunchEnv *swarm.ClaudeLaunchEnv
		claudeTokenFile := ""
		if request.agentType == "claude" && cfg != nil && cfg.Agents.ClaudeIsolateCredentials {
			// Pin the token reference used by both the live launch and replay.
			// Runtime credential assignments must never become the saved command.
			isolationConfig := *cfg
			tokenFile, isoErr := swarm.ResolveClaudeSetupTokenFile(cfg.Agents.ClaudeTokenFile)
			var claudeEnv swarm.ClaudeLaunchEnv
			if isoErr == nil {
				isolationConfig.Agents.ClaudeTokenFile = tokenFile
				claudeEnv, isoErr = swarm.ProvisionClaudeIsolation(&isolationConfig, dir, opts.Session, request.number)
			}
			if isoErr != nil {
				failed := SpawnedAgent{
					Pane:   fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index),
					PaneID: pane.ID,
					Type:   request.agentType,
					Title:  fmt.Sprintf("%s__%s_%d", opts.Session, agentTypeShort(request.agentType), request.number),
					Name:   nameMap.AssignNew(request.agentType, fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)),
					Error:  isoErr.Error(),
				}
				output.Agents = append(output.Agents, failed)
				launchErrors = append(launchErrors, fmt.Errorf("%s agent %d: %w", request.agentType, request.number, isoErr))
				continue
			}
			claudeLaunchEnv = &claudeEnv
			claudeTokenFile = tokenFile
			if isolated, checkErr := swarm.NewClaudeConfigProvisioner(dir).CredentialIsolated(opts.Session, strconv.Itoa(request.number)); checkErr == nil {
				claudeCredIsolated = &isolated
			}
		}
		title := fmt.Sprintf("%s__%s_%d", opts.Session, agentTypeShort(request.agentType), request.number)
		if personaName != "" {
			title = tmux.FormatPaneName(opts.Session, agentTypeShort(request.agentType), request.number, personaName)
		}

		// Resolve isolated worktree directory at the launch boundary (ORI parity with CLI).
		launchDir := dir
		paneDir := ""
		agentMailProject := ""
		if opts.UseWorktrees {
			agentName := session.WorktreeAgentName(request.agentType, request.number, opts.WorktreeName)
			resolvedDir, wtErr := worktreePlan.ResolveLaunchDir(ctx, agentName)
			if wtErr != nil {
				failed := SpawnedAgent{
					Pane:    fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index),
					PaneID:  pane.ID,
					Type:    request.agentType,
					Persona: personaName,
					Title:   title,
					Name:    nameMap.AssignNew(request.agentType, fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)),
					Error:   wtErr.Error(),
				}
				output.Agents = append(output.Agents, failed)
				launchErrors = append(launchErrors, fmt.Errorf("%s agent %d: %w", request.agentType, request.number, wtErr))
				continue
			}
			launchDir = resolvedDir
			paneDir = resolvedDir
			var injected bool
			environment, injected = session.ApplyWorktreeAgentMailProjectEnv(environment, nil, dir)
			if injected {
				agentMailProject = dir
			}
		}

		// Publish this pane's Agent Mail identity BEFORE its agent command is
		// sent, exactly as `ntm spawn` does (gh#255): a process resolving its
		// identity during startup reads its assigned name, and reservation-
		// bearing assignment finds a canonical identity for the pane. The
		// identity is keyed by tmux pane id, so a pane without one has none.
		// Failures degrade gracefully and never block the launch.
		if pane.ID != "" {
			identity.PrepareAgent(ctx, spawnidentity.Agent{
				PaneIndex:     pane.Index,
				PaneID:        pane.ID,
				PaneTitle:     title,
				PaneDir:       paneDir,
				AgentType:     agentTypeShort(request.agentType),
				Model:         model.ModelAlias,
				ResolvedModel: model.Model,
			})
			output.AgentMail = identity.Status()
		}
		launchCtx := context.WithValue(ctx, spawnLaunchModelContextKey{}, model)
		if personaName != "" || systemPromptFile != "" || agentMailProject != "" || caamProfile != "" || claudeLaunchEnv != nil {
			caamBinary := ""
			if cfg != nil {
				caamBinary = cfg.Integrations.CAAM.BinaryPath
			}
			launchCtx = context.WithValue(launchCtx, spawnLaunchPersonaContextKey{}, spawnLaunchPersona{
				personaName:      personaName,
				systemPromptFile: systemPromptFile,
				agentMailProject: agentMailProject,
				caamProfile:      caamProfile,
				caamBinary:       caamBinary,
				claudeLaunchEnv:  claudeLaunchEnv,
				claudeTokenFile:  claudeTokenFile,
			})
		}
		if len(environment) > 0 {
			launchCtx = context.WithValue(launchCtx, spawnPluginEnvironmentContextKey{}, environment)
		}
		agent, launchErr := launch(
			launchCtx, pane, opts.Session, request.agentType, request.number, launchDir, command,
		)
		if agent.Pane == "" {
			agent.Pane = fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)
		}
		if agent.Type == "" {
			agent.Type = request.agentType
		}
		if agent.Title == "" || personaName != "" {
			agent.Title = title
		}
		if agent.Variant == "" {
			agent.Variant = model.ModelAlias
		}
		if personaName != "" {
			agent.Persona = personaName
		}
		agent.CAAMProfile = caamProfile
		if systemPromptFile != "" {
			agent.PersonaPromptSource = systemPromptFile
		}
		if opts.UseWorktrees {
			agent.WorktreePath = launchDir
		}
		monitorCommands[agent.Pane] = command
		agent.Name = nameMap.AssignNew(request.agentType, agent.Pane)
		if pane.ID != "" {
			monitorPaneIDs[agent.Pane] = pane.ID
			agent.PaneID = pane.ID
			if output.AgentMail != nil {
				agent.AgentMailName = output.AgentMail.AgentMap[pane.ID]
			}
		}
		if claudeCredIsolated != nil {
			agent.CredentialIsolated = claudeCredIsolated
		}
		if launchErr != nil && agent.Error == "" {
			agent.Error = launchErr.Error()
		}
		output.Agents = append(output.Agents, agent)
		if cancelErr := spawnCancellationError(ctx, launchErr); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
			return output, nil
		}
		if launchErr != nil {
			launchErrors = append(launchErrors, fmt.Errorf("%s agent %d: %w", request.agentType, request.number, launchErr))
			continue
		}
		// Gemini post-spawn setup via shared ORI spawn engine (auto-select Pro model).
		if request.agentType == "gemini" && cfg != nil && cfg.GeminiSetup.AutoSelectProModel && deps.GeminiPostSpawnSetup != nil {
			if err := deps.GeminiPostSpawnSetup(ctx, cfg, pane.ID); err != nil {
				slog.Warn("[robot.spawn] gemini post-spawn setup failed",
					"session", opts.Session,
					"pane", pane.ID,
					"harness", request.agentType,
					"error", err,
				)
			}
		}
	}

	// Launched panes now carry durable agent identities. Later contenders
	// recount them, including a partially successful batch. Readiness and
	// assignment do not create capacity and must not hold the fleet fence.
	releaseAdmission()

	// Every launch has been attempted: re-derive the pane badges published
	// as "starting" from the running panes (ntm#312), as `ntm spawn` does.
	// Best-effort by contract; a no-op unless badges are enabled.
	identity.ReconcileBadges(ctx)

	// Register the session-level identity `ntm lock`/`unlock`/`locks` and the
	// session coordinator act as, as `ntm spawn` does; without it a
	// robot-spawned session has no Agent Mail sender. Best-effort.
	if len(launchRequests) > 0 {
		if sessionAgent := spawnidentity.RegisterSession(ctx, dir, opts.Session, identityOpts); sessionAgent != "" && output.AgentMail != nil {
			output.AgentMail.SessionAgent = sessionAgent
		}
	}

	// Start the resilience session monitor through the shared spawn code path
	// (same manifest writer + monitor launcher as CLI spawn; WS0-G6,
	// bd-ws1-truth-safety-l5ddi.8). BEST-EFFORT: a monitor/manifest failure
	// must never fail the spawn itself — on failure the envelope carries
	// monitor_started:false plus the error, and a degraded-event row is
	// recorded so the degradation stays visible.
	startSpawnSessionMonitor(ctx, deps, output, opts, cfg, dir, monitorCommands, monitorPaneIDs)

	if len(launchErrors) > 0 {
		launchErr := errors.Join(launchErrors...)
		output.Error = fmt.Sprintf("%d of %d agent launches failed: %v", len(launchErrors), totalAgents, launchErr)
		output.RobotResponse = NewErrorResponse(
			launchErr,
			ErrCodeInternalError,
			"Inspect agents[].error; successfully launched agents remain listed",
		)
		return output, nil
	}

	// Wait for agents to be ready if requested. A --spawn-prompt is only ever
	// delivered after this readiness wait, so it implies the wait.
	if opts.WaitReady || opts.hasInitialPrompt() {
		if err := deps.WaitForReady(ctx, output, opts.readinessTimeout()); err != nil {
			if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
				setSpawnCancellation(output, cancelErr)
			} else {
				output.Error = fmt.Sprintf("waiting for agents to become ready: %v", err)
				output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Inspect agent readiness diagnostics and retry")
			}
			return output, nil
		}
	}

	// Prompt deliveries (initial prompts and work assignments) are paced on
	// one shared stagger schedule in agent launch order.
	var pacer *spawnStaggerPacer
	if opts.deliversPrompts() {
		stagger, plan := planSpawnStagger(opts, dir, output.Agents, deps)
		output.Stagger = plan
		pacer = newSpawnStaggerPacer(stagger, plan, deps)
	}

	// Orchestrator work assignment mode
	if opts.AssignWork {
		output.Mode = "orchestrator"
		output.AssignStrategy = assignStrategy
		assignments, assignmentErr := assignWorkToAgentsWithError(ctx, output, dir, output.AssignStrategy, cfg, opts, verifiedAssignmentPlan, pacer)
		output.Assignments = assignments
		ensureSpawnAssignmentCoverage(output)
		if cancelErr := spawnCancellationError(ctx, assignmentErr); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
			return output, nil
		}
		finalizeSpawnAssignmentOutput(output)
		if err := ctx.Err(); err != nil {
			setSpawnCancellation(output, err)
			return output, nil
		}
	} else if opts.hasInitialPrompt() {
		deliveries, deliveryErr := deliverSpawnInitialPrompts(
			ctx, output, opts.Session, opts.Prompt, cfg, spawnAssignmentDeps(opts.AssignmentDeps), pacer,
		)
		output.PromptDeliveries = deliveries
		if cancelErr := spawnCancellationError(ctx, deliveryErr); cancelErr != nil {
			setSpawnCancellation(output, cancelErr)
			return output, nil
		}
		finalizeSpawnPromptDeliveries(output)
	}
	if err := ctx.Err(); err != nil {
		setSpawnCancellation(output, err)
		return output, nil
	}

	// Run post-spawn hooks via shared ORI spawn engine (non-fatal warning on failure).
	if hookExec != nil && hookExec.HasHooksForEvent(hooks.EventPostSpawn) {
		paneTitles := make([]string, 0, len(output.Agents))
		for _, a := range output.Agents {
			if a.Title != "" {
				paneTitles = append(paneTitles, a.Title)
			}
		}
		if _, postErr := session.RunPostSpawnHooks(ctx, hookExec, opts.Session, dir, hookEnv, len(output.Agents), paneTitles); postErr != nil {
			slog.Warn("[robot.spawn] post-spawn hook failed", "session", opts.Session, "error", postErr)
		}
		if err := ctx.Err(); err != nil {
			setSpawnCancellation(output, err)
			return output, nil
		}
	}

	output.TotalStartupMs = time.Since(startTime).Milliseconds()

	// Update layout based on what was created
	if sessionCreated {
		output.Layout = "tiled"
	}

	return output, nil
}

// startSpawnSessionMonitor runs the shared manifest+monitor path for a robot
// spawn and records the outcome on the envelope. Best-effort by contract: it
// never returns an error to the spawn flow. On failure (other than the
// explicit disabled guard) it writes a degraded-event row to the state DB so
// the missing monitoring is operator-visible (same posture as A1's visible
// fail-open).
func startSpawnSessionMonitor(
	ctx context.Context,
	deps SpawnLifecycleDependencies,
	output *SpawnOutput,
	opts SpawnOptions,
	cfg *config.Config,
	dir string,
	commandsByPane map[string]string,
	monitorPaneIDs map[string]string,
) {
	if deps.StartSessionMonitor == nil {
		return
	}
	autoRestart := cfg != nil && cfg.Resilience.AutoRestart
	agents := make([]resilience.AgentConfig, 0, len(output.Agents))
	for _, agent := range output.Agents {
		if agent.Type == "user" || agent.Error != "" {
			continue
		}
		paneIndex := 0
		if idx := strings.LastIndex(agent.Pane, "."); idx >= 0 {
			if n, convErr := strconv.Atoi(agent.Pane[idx+1:]); convErr == nil {
				paneIndex = n
			}
		}
		// The monitor matches manifest entries against live tmux pane IDs
		// ("%N"); the envelope's physical "w.p" address never matches and
		// would make every robot-spawned agent read as crashed.
		paneID := monitorPaneIDs[agent.Pane]
		if paneID == "" {
			paneID = agent.Pane
		}
		binding := resilience.CaptureLaunchBinding(agent.Type)
		if agent.CAAMProfile != "" {
			binding = &resilience.LaunchBinding{Provider: agent.Type, Launcher: "caam", Identifier: agent.CAAMProfile}
		}
		agents = append(agents, resilience.AgentConfig{
			PaneID:        paneID,
			PaneIndex:     paneIndex,
			Type:          agent.Type,
			Model:         agent.Variant,
			Command:       commandsByPane[agent.Pane],
			LaunchBinding: binding,
		})
	}

	result, err := deps.StartSessionMonitor(ctx, resilience.SpawnMonitorRequest{
		Session:     opts.Session,
		ProjectDir:  dir,
		ConfigPath:  opts.ConfigPath,
		AutoRestart: autoRestart,
		Agents:      agents,
	})
	if err == nil && result != nil {
		output.MonitorStarted = result.MonitorStarted
		output.MonitorPID = result.MonitorPID
		slog.Info("[robot.spawn] session monitor started",
			"session", opts.Session, "pid", result.MonitorPID, "agents", len(agents))
		return
	}
	output.MonitorStarted = false
	if err == nil {
		err = errors.New("session monitor did not start")
	}
	output.MonitorError = err.Error()
	if errors.Is(err, resilience.ErrInternalMonitorDisabled) {
		// Explicitly disabled (test binary or NTM_DISABLE_INTERNAL_MONITOR):
		// not a degradation, just report it on the envelope.
		slog.Info("[robot.spawn] session monitor disabled", "session", opts.Session)
		return
	}
	slog.Warn("[robot.spawn] session monitor unavailable (spawn still succeeded)",
		"session", opts.Session, "error", err)
	recordSpawnMonitorDegraded(opts.Session, err)
}

// recordSpawnMonitorDegraded writes the visible-degradation row for a robot
// spawn whose resilience monitor could not be started.
func recordSpawnMonitorDegraded(session string, cause error) {
	store, err := state.Open("")
	if err != nil {
		slog.Warn("[robot.spawn] cannot record monitor degradation", "session", session, "error", err)
		return
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		slog.Warn("[robot.spawn] cannot record monitor degradation", "session", session, "error", err)
		return
	}
	if _, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
		Ts:            time.Now().UTC(),
		SessionName:   session,
		Category:      "alert",
		EventType:     "spawn_monitor_unavailable",
		Source:        "robot_spawn",
		Actionability: state.ActionabilityActionRequired,
		Severity:      state.SeverityWarning,
		ReasonCode:    "spawn_monitor_unavailable",
		Summary:       fmt.Sprintf("robot spawn %q has NO resilience monitoring: %v", session, cause),
		DedupKey:      "robot_spawn:monitor_unavailable:" + session,
	}); err != nil {
		slog.Warn("[robot.spawn] cannot record monitor degradation", "session", session, "error", err)
	}
}

// spawnIdentityLog routes the shared identity coordinator's diagnostics to
// the structured log: robot stdout carries only the JSON envelope, whose
// agent_mail object reports the outcome.
type spawnIdentityLog struct{ session string }

func (l spawnIdentityLog) Infof(format string, args ...any) {
	slog.Info("[robot.spawn] agent mail identity", "session", l.session, "detail", fmt.Sprintf(format, args...))
}

func (l spawnIdentityLog) Warnf(format string, args ...any) {
	slog.Warn("[robot.spawn] agent mail identity", "session", l.session, "detail", fmt.Sprintf(format, args...))
}

// PrintSpawn creates a session with agents and outputs structured JSON.
// This is a thin wrapper around GetSpawn() for CLI output.
func PrintSpawn(ctx context.Context, opts SpawnOptions, cfg *config.Config) error {
	output, err := GetSpawn(ctx, opts, cfg)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot spawn failed")
}

// launchAgent launches a single agent using the final model resolved by
// GetSpawn. Lifecycle decorators preserve that per-call context, so paced and
// journaled launches record the same specification as undecorated launches.
func launchAgent(ctx context.Context, pane tmux.Pane, session, agentType string, num int, dir, command string) (SpawnedAgent, error) {
	return launchAgentWithModel(ctx, pane, session, agentType, num, dir, command, spawnLaunchModelFromContext(ctx))
}

// launchAgentWithModel launches a single agent, recording model in the pane's
// launch specification.
func launchAgentWithModel(ctx context.Context, pane tmux.Pane, sessionName, agentType string, num int, dir, command string, model spawnLaunchModel) (SpawnedAgent, error) {
	startTime := time.Now()
	personaMeta := spawnLaunchPersonaFromContext(ctx)

	title := fmt.Sprintf("%s__%s_%d", sessionName, agentTypeShort(agentType), num)
	if personaMeta.personaName != "" {
		title = tmux.FormatPaneName(sessionName, agentTypeShort(agentType), num, personaMeta.personaName)
	}
	agent := SpawnedAgent{
		Pane:                fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index),
		PaneID:              pane.ID,
		Type:                agentType,
		Variant:             model.ModelAlias,
		Persona:             personaMeta.personaName,
		CAAMProfile:         personaMeta.caamProfile,
		PersonaPromptSource: personaMeta.systemPromptFile,
		Title:               title,
		Ready:               false,
	}
	if err := ctx.Err(); err != nil {
		agent.Error = fmt.Sprintf("launch canceled: %v", err)
		return agent, fmt.Errorf("launch canceled: %w", err)
	}
	environment, _ := ctx.Value(spawnPluginEnvironmentContextKey{}).(map[string]string)
	if personaMeta.agentMailProject != "" {
		// NTM's managed project key is reproducible from the durable envelope.
		// Explicit plugin values have no managed field and remain private.
		privateValues := make(map[string]string, len(environment))
		for name, value := range environment {
			if name != "AGENT_MAIL_PROJECT" {
				privateValues[name] = value
			}
		}
		environment = privateValues
	}
	var privateEnvironment *tmux.LaunchEnvironment
	if len(environment) > 0 {
		var err error
		privateEnvironment, err = tmux.NewLaunchEnvironment(ctx, environment)
		if err != nil {
			agent.Error = fmt.Sprintf("preparing plugin environment: %v", err)
			return agent, err
		}
		defer privateEnvironment.Close()
	}
	// Every agent type launches by typing into the pane, so every launch
	// must prove the target is an idle shell: first from the snapshot the
	// caller planned with (settle-aware, so a pane created moments ago is not
	// refused for its shell's startup children), then from a fresh tmux read
	// taken right before the pane is mutated (#291).
	if err := tmux.ValidatePaneLaunchBaselineSettledContext(ctx, sessionName, pane); err != nil {
		agent.Error = fmt.Sprintf("launching: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("launching %s: %w", agentType, err)
	}
	if err := tmux.ValidatePaneLaunchBaselineLiveContext(ctx, sessionName, pane.ID); err != nil {
		agent.Error = fmt.Sprintf("launching: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("launching %s: %w", agentType, err)
	}

	// Persist the type before launch so wrappers and self-managed TUI titles
	// cannot downgrade this known agent pane to a user shell (GH#268).
	if err := tmux.SetPaneAgentIdentityContext(ctx, pane.ID, title, tmux.AgentType(agentType)); err != nil {
		agent.Error = fmt.Sprintf("setting identity: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("setting identity: %w", err)
	}

	// Launch agent command
	safeCommand, err := tmux.SanitizePaneCommand(command)
	if err != nil {
		agent.Error = fmt.Sprintf("invalid command: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("invalid command: %w", err)
	}

	liveCommand := safeCommand
	if personaMeta.claudeLaunchEnv != nil {
		liveCommand = personaMeta.claudeLaunchEnv.ApplyToCommand(liveCommand)
	}
	if personaMeta.agentMailProject != "" {
		liveCommand = "AGENT_MAIL_PROJECT=" + tmux.ShellQuote(personaMeta.agentMailProject) + " " + liveCommand
	}
	if personaMeta.caamProfile != "" {
		seat := session.CAAMSeatDecision{Provider: session.CAAMSeatProviderForAgentType(agentType), Profile: personaMeta.caamProfile}
		liveCommand, err = seat.LaunchCommand(personaMeta.caamBinary, liveCommand)
		if err != nil {
			agent.Error = fmt.Sprintf("binding selected CAAM account: %v", err)
			return agent, err
		}
	}
	cmd, err := tmux.BuildPaneCommand(dir, liveCommand)
	if err != nil {
		agent.Error = fmt.Sprintf("building command: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("building command: %w", err)
	}
	if err := ctx.Err(); err != nil {
		agent.Error = fmt.Sprintf("launch canceled: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("launch canceled: %w", err)
	}
	claudeIsolationKey := ""
	if personaMeta.claudeLaunchEnv != nil {
		claudeIsolationKey = strconv.Itoa(num)
	}
	launchSpec := tmux.AgentLaunchSpec{
		Version:                  tmux.AgentLaunchSpecVersion,
		AgentType:                tmux.AgentType(agentType).Canonical(),
		Command:                  safeCommand,
		Model:                    model.Model,
		ModelAlias:               model.ModelAlias,
		Persona:                  personaMeta.personaName,
		ReasoningEffort:          model.ReasoningEffort,
		SystemPromptFile:         personaMeta.systemPromptFile,
		AgentMailProject:         personaMeta.agentMailProject,
		CAAMProfile:              personaMeta.caamProfile,
		ClaudeIsolateCredentials: personaMeta.claudeLaunchEnv != nil,
		ClaudeTokenFile:          personaMeta.claudeTokenFile,
		ClaudeIsolationKey:       claudeIsolationKey,
	}
	launchSpec.SystemPromptSHA256, err = session.PersonaPromptSHA256(personaMeta.systemPromptFile)
	if err != nil {
		agent.Error = fmt.Sprintf("recording persona prompt: %v", err)
		return agent, err
	}
	for name := range environment {
		launchSpec.OmittedEnv = append(launchSpec.OmittedEnv, name)
	}
	sort.Strings(launchSpec.OmittedEnv)
	if launchSpec.CAAMProfile == "" {
		if binding := resilience.CaptureLaunchBinding(agentType); binding != nil {
			launchSpec.CAAMProfile = binding.Identifier
		}
	}
	if launchSpec.CAAMProfile != "" && launchSpec.ClaudeIsolateCredentials {
		agent.Error = resilience.ErrCAAMClaudeIsolationConflict.Error()
		return agent, resilience.ErrCAAMClaudeIsolationConflict
	}
	if privateEnvironment == nil && len(cmd) > tmux.MaxTypedLaunchCommandBytes && pane.PID > 0 {
		var envErr error
		privateEnvironment, envErr = tmux.NewLaunchEnvironment(ctx, nil)
		if envErr != nil {
			agent.Error = fmt.Sprintf("preparing launch handoff: %v", envErr)
			agent.StartupMs = time.Since(startTime).Milliseconds()
			return agent, fmt.Errorf("preparing launch handoff: %w", envErr)
		}
		defer privateEnvironment.Close()
	}
	guardedCtx := tmux.WithExpectedPaneAgentType(ctx, launchSpec.AgentType)
	var specErr error
	if pane.PID > 0 {
		specErr = tmux.DefaultClient.SetPaneLaunchSpecIfCurrentContext(guardedCtx, pane.ID, pane.PID, launchSpec)
	} else {
		specErr = tmux.SetPaneLaunchSpecContext(ctx, pane.ID, launchSpec)
	}
	if specErr != nil {
		agent.Error = fmt.Sprintf("recording launch specification: %v", specErr)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("recording launch specification: %w", specErr)
	}

	// Use the guarded agent-aware context path when pane PID is known so
	// concurrent respawn/retag races cannot receive the launch command.
	var sendErr error
	if privateEnvironment != nil {
		sendErr = privateEnvironment.SendIfCurrent(guardedCtx, pane.ID, cmd, true, tmux.AgentType(agentTypeShort(agentType)), pane.PID)
	} else if pane.PID > 0 {
		sendErr = tmux.DefaultClient.SendKeysForAgentIfCurrentContext(guardedCtx, pane.ID, cmd, true, tmux.AgentType(agentTypeShort(agentType)), pane.PID, true)
	} else {
		sendErr = tmux.SendKeysForAgentContext(ctx, pane.ID, cmd, true, tmux.AgentType(agentTypeShort(agentType)))
	}
	if sendErr != nil {
		agent.Error = fmt.Sprintf("launching: %v", sendErr)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("launching: %w", sendErr)
	}
	// Every agent type: the launch only counts once a stable non-shell process
	// owns the pane, because the prompt that follows is refused while the
	// foreground is still a bare shell (PANE_AGENT_DEAD).
	if _, err := tmux.WaitForPaneProcessStartContext(ctx, sessionName, pane.ID); err != nil {
		agent.Error = fmt.Sprintf("launching: stable process did not start: %v", err)
		agent.StartupMs = time.Since(startTime).Milliseconds()
		return agent, fmt.Errorf("launching %s: stable process did not start: %w", agentType, err)
	}

	agent.StartupMs = time.Since(startTime).Milliseconds()
	return agent, nil
}

// waitForAgentsReady polls agents for ready state.
func waitForAgentsReady(ctx context.Context, output *SpawnOutput, timeout time.Duration) error {
	return waitForAgentsReadyWithCapture(ctx, output, timeout, tmux.CapturePaneOutputContext)
}

// spawnPaneLiveness reports whether a process is running under the pane's shell.
// Readiness decided from captured text alone cannot distinguish a started agent
// from a bare shell prompt, so it is corroborated with process liveness — the
// same gate the restart path applies.
var spawnPaneLiveness = func(ctx context.Context, target string) (shellPID int, childAlive bool) {
	pid, err := paneShellPIDContext(ctx, target)
	if err != nil || pid <= 0 {
		// PID unavailable: fall back to the text verdict rather than blocking a
		// spawn that may genuinely be ready.
		return 0, false
	}
	return pid, process.HasChildAlive(pid)
}

func waitForAgentsReadyWithCapture(
	ctx context.Context,
	output *SpawnOutput,
	timeout time.Duration,
	capture func(context.Context, string, int) (string, error),
) error {
	if ctx == nil {
		return errors.New("waiting for agents requires a context")
	}
	if output == nil || capture == nil {
		return errors.New("waiting for agents requires spawn output and capture dependency")
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := readyCtx.Deadline()
	pollInterval := 500 * time.Millisecond

	for {
		if err := readyCtx.Err(); err != nil {
			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			return fmt.Errorf("agents not ready before %s timeout: %w", timeout, err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("agents not ready before %s timeout: %w", timeout, context.DeadlineExceeded)
		}
		allReady := true

		for i := range output.Agents {
			if output.Agents[i].Type == "user" {
				continue // User pane is always ready
			}
			if output.Agents[i].Ready {
				continue // Already detected as ready
			}

			// Read the launched pane, not whichever pane now occupies its old
			// window/index. A removed ID remains an error until the deadline.
			target := output.Agents[i].paneSelector()
			if !strings.HasPrefix(target, "%") {
				target = fmt.Sprintf("%s:%s", output.Session, target)
			}

			// Capture pane output (50 lines to catch Claude's TUI)
			captured, err := capture(readyCtx, target, 50)
			if err != nil {
				if waitErr := readyCtx.Err(); waitErr != nil {
					if parentErr := ctx.Err(); parentErr != nil {
						return parentErr
					}
					return fmt.Errorf("agents not ready before %s timeout: %w", timeout, waitErr)
				}
				if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
					return cancelErr
				}
				allReady = false
				continue
			}

			// Check for ready indicators, then corroborate with process liveness.
			// Text alone reports a bare shell prompt as ready, so a spawn whose
			// agent CLI is missing from PATH used to return ready:true with
			// nothing running at all.
			ready := isAgentReady(captured, output.Agents[i].Type)
			if ready {
				if shellPID, childAlive := spawnPaneLiveness(readyCtx, target); shellPID > 0 && !childAlive {
					ready = false
				}
			}
			if ready {
				output.Agents[i].Ready = true
			} else {
				allReady = false
			}
		}

		if allReady {
			return nil
		}

		wait := time.Until(deadline)
		if wait > pollInterval {
			wait = pollInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-readyCtx.Done():
			timer.Stop()
			if parentErr := ctx.Err(); parentErr != nil {
				return parentErr
			}
			return fmt.Errorf("agents not ready before %s timeout: %w", timeout, readyCtx.Err())
		case <-timer.C:
		}
	}
}

// isAgentReady checks if agent output indicates ready state. Most agent types
// use the shared indicator substrings below; omp and OpenCode are decided by
// their composers.
func isAgentReady(output, agentType string) bool {
	if tmux.AgentType(agentType).Canonical() == tmux.AgentOmp {
		// omp paints nothing for ~1s after launch, then draws its banner and
		// its status-line composer box in the same frame. The box (not a
		// banner substring such as "Welcome back!") is the signal that a
		// typed prompt will land in the composer.
		return agentpkg.ParseOmpComposer(output).Found
	}
	if tmux.AgentType(agentType).Canonical() == tmux.AgentOpencode {
		// OpenCode draws its bar-framed composer (with the "Ask anything"
		// hint while empty) once the TUI accepts input. The generic
		// indicators below would also fire on the launching shell's prompt
		// or on the "OpenCode" splash, before the composer exists.
		return tmux.OpencodeComposerVisible(output) || strings.Contains(strings.ToLower(output), "ask anything")
	}
	if tmux.AgentType(agentType).Canonical() == tmux.AgentAntigravity {
		// Antigravity draws its `>` prompt above `? for shortcuts` once
		// ready to accept input; checking the composer avoids matching a
		// bare shell `>` prompt or startup splash.
		return tmux.AntigravityComposerVisible(output)
	}
	// Registered plugin composers need the same live-work veto and idle
	// patterns used by status and dispatch. Pi has no generic prompt glyph;
	// falling through below made a successfully restarted pi pane time out.
	kind := agentpkg.AgentType(agentType).Canonical()
	if patterns, registered := agentpkg.LookupPluginPatterns(kind); (!kind.IsValid() || kind == agentpkg.AgentTypePi) && registered && patterns.Declared() {
		return statuspkg.DetectIdleFromOutput(output, string(kind))
	}
	lower := strings.ToLower(output)

	// Common ready indicators (case-insensitive)
	lowerPatterns := []string{
		"claude>",
		"claude >",
		"codex>",
		"openai codex",
		"context left",
		"gemini>",
		">>>", // Python REPL
		"waiting for input",
		"how can i help",
		// Claude Code TUI indicators
		"claude code v",      // Version banner
		"welcome back",       // Greeting
		"bypass permissions", // Status line
		"try \"",             // Example prompt
		// Grok Build TUI indicators (GH#251 phase 2, live grok 1.0.5
		// captures): the welcome banner and the bottom status line both
		// carry "Grok Build  1.0.5", and the composer's bottom border
		// carries "· always-approve".
		"grok build",
		"· always-approve",
	}

	for _, pattern := range lowerPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}

	// "ready" needs a word boundary: as a bare substring it also matched
	// "already", so ordinary output such as "Already up to date." counted as an
	// agent coming up.
	if readyWordRe.MatchString(lower) {
		return true
	}

	for _, p := range promptPatterns {
		if p.MatchString(output) {
			return true
		}
	}

	return false
}

// agentTypeShort returns short form for pane naming.
func agentTypeShort(agentType string) string {
	switch tmux.AgentType(agentType).Canonical() {
	case tmux.AgentClaude:
		return "cc"
	case tmux.AgentCodex:
		return "cod"
	case tmux.AgentGemini:
		return "gmi"
	case tmux.AgentAntigravity:
		return "agy"
	case tmux.AgentGrok:
		return "grok"
	case tmux.AgentCursor:
		return "cursor"
	case tmux.AgentWindsurf:
		return "windsurf"
	case tmux.AgentAider:
		return "aider"
	case tmux.AgentOpencode:
		return "oc"
	case tmux.AgentOmp:
		return "omp"
	case tmux.AgentOllama:
		return "ollama"
	case tmux.AgentUser:
		return "user"
	default:
		return strings.TrimSpace(agentType)
	}
}

// getAgentCommandsWithOverrides returns the commands to launch each agent
// type, applying the spawn request's per-type model/effort overrides
// (`--spawn-cod=8:gpt-5.3-codex:high` style specs, bd-rr8gn). It returns an
// error only when an explicitly requested override cannot be honored — e.g.
// the configured launch command never references {{.Model}} or
// {{.ReasoningEffort}}, so the override would be silently dropped. Rendering
// problems without an override keep the raw configured command, as before.
// spawnModelHints returns did-you-mean hints for explicit model overrides
// that resolve (through config aliases) to IDs unknown to the model registry
// but within a small edit distance of a known registry ID. Advisory only —
// callers must not fail the spawn on these.
func spawnModelHints(cfg *config.Config, opts SpawnOptions) []string {
	requested := []struct{ agentType, model string }{
		{"claude", opts.CCModel},
		{"codex", opts.CodModel},
		{"gemini", opts.GmiModel},
		{"grok", opts.GrokModel},
		{"omp", opts.OmpModel},
		{"oc", opts.OcModel},
		{"aider", opts.AiderModel},
		{"cursor", opts.CursorModel},
		{"windsurf", opts.WindsurfModel},
		{"ollama", opts.OllamaModel},
	}
	if len(opts.PluginAgents) > 0 {
		pluginNames := make([]string, 0, len(opts.PluginAgents))
		for name := range opts.PluginAgents {
			pluginNames = append(pluginNames, name)
		}
		sort.Strings(pluginNames)
		for _, name := range pluginNames {
			if m := strings.TrimSpace(opts.PluginAgents[name].Model); m != "" {
				requested = append(requested, struct{ agentType, model string }{name, m})
			}
		}
	}
	var hints []string
	for _, req := range requested {
		if req.model == "" {
			continue
		}
		resolved := req.model
		if cfg != nil {
			if r := cfg.Models.GetModelName(req.agentType, req.model); r != "" {
				resolved = r
			}
		}
		if suggestion := models.SuggestModel(resolved); suggestion != "" {
			hints = append(hints, fmt.Sprintf("model %q (%s) is not in the model registry; did you mean %q? Spawning with the requested model anyway", resolved, req.agentType, suggestion))
		}
	}
	return hints
}

func agentCommandTemplates(cfg *config.Config) map[string]string {
	defaultTmpls := config.DefaultAgentTemplates()
	defaults := map[string]string{
		"claude":      "claude",
		"codex":       "codex",
		"gemini":      "gemini",
		"antigravity": "agy",
		"grok":        "grok --always-approve",
		"omp":         config.DefaultOmpCommand,
		"oc":          config.DefaultOpencodeCommand,
		"ollama":      defaultTmpls.Ollama,
		"aider":       defaultTmpls.Aider,
		"cursor":      defaultTmpls.Cursor,
		"windsurf":    config.DefaultWindsurfCommand,
	}
	if cfg != nil && cfg.Agents.Claude != "" {
		defaults["claude"] = cfg.Agents.Claude
	}
	if cfg != nil && cfg.Agents.Codex != "" {
		defaults["codex"] = cfg.Agents.Codex
	}
	if cfg != nil && cfg.Agents.Gemini != "" {
		defaults["gemini"] = cfg.Agents.Gemini
	}
	if cfg != nil && cfg.Agents.Antigravity != "" {
		defaults["antigravity"] = cfg.Agents.Antigravity
	}
	if cfg != nil && cfg.Agents.Grok != "" {
		defaults["grok"] = cfg.Agents.Grok
	}
	if cfg != nil {
		defaults["omp"] = config.OmpCommandOrDefault(cfg.Agents.Omp)
	}
	if cfg != nil && cfg.Agents.Opencode != "" {
		defaults["oc"] = cfg.Agents.Opencode
	}
	if cfg != nil && cfg.Agents.Ollama != "" {
		defaults["ollama"] = cfg.Agents.Ollama
	}
	if cfg != nil && cfg.Agents.Aider != "" {
		defaults["aider"] = cfg.Agents.Aider
	}
	if cfg != nil && cfg.Agents.Cursor != "" {
		defaults["cursor"] = cfg.Agents.Cursor
	}
	if cfg != nil && cfg.Agents.Windsurf != "" {
		defaults["windsurf"] = cfg.Agents.Windsurf
	}
	return defaults
}

func renderAgentCommandForSlot(
	cfg *config.Config,
	opts SpawnOptions,
	agentType string,
	paneIndex int,
	dir string,
	model spawnLaunchModel,
	modelRequested bool,
	personaName string,
	systemPromptFile string,
) (string, error) {
	tmpls := agentCommandTemplates(cfg)
	cmdTemplate, ok := tmpls[agentType]
	if !ok {
		if plugin, exists := opts.pluginDefinitions[agentType]; exists {
			cmdTemplate = plugin.Command
		} else {
			return "", nil
		}
	}
	// When no explicit template is configured and a system prompt is required,
	// fall back to the default template with {{.SystemPromptFile}} support.
	if cfg == nil {
		defaultTmpls := config.DefaultAgentTemplates()
		switch agentType {
		case "claude":
			cmdTemplate = defaultTmpls.Claude
		case "codex":
			cmdTemplate = defaultTmpls.Codex
		case "gemini":
			cmdTemplate = defaultTmpls.Gemini
		case "antigravity":
			cmdTemplate = defaultTmpls.Antigravity
		case "grok":
			cmdTemplate = defaultTmpls.Grok
		case "omp":
			cmdTemplate = defaultTmpls.Omp
		case "oc":
			cmdTemplate = defaultTmpls.Opencode
		case "ollama":
			cmdTemplate = defaultTmpls.Ollama
		case "aider":
			cmdTemplate = defaultTmpls.Aider
		case "cursor":
			cmdTemplate = defaultTmpls.Cursor
		case "windsurf":
			cmdTemplate = defaultTmpls.Windsurf
		}
	}
	vars := config.AgentTemplateVars{
		AgentType:        agentType,
		Model:            model.Model,
		ModelAlias:       model.ModelAlias,
		ModelRequested:   modelRequested,
		ReasoningEffort:  model.ReasoningEffort,
		SessionName:      opts.Session,
		PaneIndex:        paneIndex,
		ProjectDir:       dir,
		PersonaName:      personaName,
		SystemPromptFile: systemPromptFile,
	}
	if agentType == "claude" {
		vars.ClaudeSettings = policy.ClaudeAgentLaunchSettings(cfg).Settings
	}
	rendered, err := config.GenerateAgentCommand(cmdTemplate, vars)
	if err != nil {
		if modelRequested || model.ReasoningEffort != "" || systemPromptFile != "" {
			return "", fmt.Errorf("rendering %s launch command: %w", agentType, err)
		}
		return "", nil
	}
	return rendered, nil
}

func getAgentCommandsWithOverrides(cfg *config.Config, opts SpawnOptions) (map[string]string, error) {
	defaults := agentCommandTemplates(cfg)

	launchModels := spawnLaunchModels(cfg, opts)
	// Claude agents carry ntm's PreToolUse hooks (safety policy, dcg, rch)
	// as --settings, the only way Claude Code accepts hooks at launch.
	var claudeSettings string
	if opts.CCCount > 0 {
		claudeSettings = policy.ClaudeAgentLaunchSettings(cfg).Settings
	}
	for agentType, cmdTemplate := range defaults {
		launch := launchModels[agentType]
		vars := config.AgentTemplateVars{
			AgentType:       agentType,
			Model:           launch.Model,
			ModelAlias:      launch.ModelAlias,
			ModelRequested:  launch.ModelAlias != "",
			ReasoningEffort: launch.ReasoningEffort,
		}
		if agentType == "claude" {
			vars.ClaudeSettings = claudeSettings
		}
		rendered, err := config.GenerateAgentCommand(cmdTemplate, vars)
		if err == nil {
			policy.LogClaudeHooksNotApplied("robot-spawn", rendered, vars.ClaudeSettings)
		}
		if err != nil {
			if launch.ModelAlias != "" || launch.ReasoningEffort != "" {
				// An explicit override must not be silently dropped
				// (GenerateAgentCommand's guard errors describe exactly that).
				return nil, fmt.Errorf("rendering %s launch command: %w", agentType, err)
			}
			// On error without an override, keep the original command
			// (non-template or invalid template).
			continue
		}
		defaults[agentType] = rendered
	}

	return defaults, nil
}

// spawnLaunchModel is the model a robot-spawned agent type launches with:
// the resolved model name, the alias the request named (empty when the
// configured default applies), and the requested reasoning effort.
type spawnLaunchModel struct {
	Model           string
	ModelAlias      string
	ReasoningEffort string
}

// spawnLaunchModels resolves the launch model of every robot-spawnable agent
// type from the request's per-type overrides. The launch command is rendered
// from it and the pane's launch specification records it, so a robot-spawned
// pane reports the same model as an `ntm spawn` pane (--robot-context, GH #333).
func spawnLaunchModels(cfg *config.Config, opts SpawnOptions) map[string]spawnLaunchModel {
	overrides := map[string]struct{ model, effort string }{
		"claude":      {opts.CCModel, opts.CCReasoningEffort},
		"codex":       {opts.CodModel, opts.CodReasoningEffort},
		"gemini":      {opts.GmiModel, ""},
		"antigravity": {"", ""},
		"grok":        {opts.GrokModel, opts.GrokReasoningEffort},
		"omp":         {opts.OmpModel, opts.OmpReasoningEffort},
		"oc":          {opts.OcModel, ""},
		"ollama":      {opts.OllamaModel, ""},
		"aider":       {opts.AiderModel, ""},
		"cursor":      {opts.CursorModel, ""},
		"windsurf":    {opts.WindsurfModel, ""},
	}
	launches := make(map[string]spawnLaunchModel, len(overrides))
	for agentType, override := range overrides {
		launch := spawnLaunchModel{ModelAlias: override.model, ReasoningEffort: override.effort}
		if cfg != nil {
			// Resolve the requested (or default) model for every agent type,
			// exactly as the interactive spawn path does via ResolveModel.
			// Limiting this to grok left the others rendering with an empty
			// Model: harmless for the templates that guard with {{if .Model}},
			// but agy's template injects --model unconditionally because its
			// model is hard-pinned, so a robot-spawned agy pane launched as
			// `--model ''` and never started.
			launch.Model = cfg.Models.GetModelName(agentType, override.model)
		} else if override.model != "" {
			launch.Model = override.model
		}
		launches[agentType] = launch
	}
	return launches
}

// loadLatestHandoff uses the same project/session-bound source as CLI spawn.
// A positive configured budget can tighten the handoff's built-in ceiling;
// zero retains the CLI convention of no additional overall recovery cap.
func loadLatestHandoff(ctx context.Context, workDir, sessionName string, maxTokens int) (*SpawnRecovery, error) {
	h, err := recovery.LoadHandoff(ctx, sessionName, workDir)
	if err != nil || h == nil {
		return nil, err
	}
	prompt := recovery.TruncateHandoffPrompt(recovery.GetInjectionForType(recovery.SessionFreshSpawn, h, nil), spawnHandoffByteBudget(maxTokens))
	if prompt == "" {
		return nil, nil
	}
	return &SpawnRecovery{
		HandoffPath:  h.Path,
		HandoffAge:   recovery.HumanizeDuration(h.Age),
		Goal:         h.Goal,
		Now:          h.Now,
		Status:       h.Status,
		Outcome:      h.Outcome,
		InjectedText: prompt,
		DeliveredTo:  []string{},
		source:       h,
	}, nil
}

func spawnHandoffByteBudget(maxTokens int) int {
	if maxTokens > 0 && maxTokens < recovery.MaxHandoffTokens {
		return maxTokens * 4
	}
	return recovery.MaxHandoffTokens * 4
}

// inspectSpawnHandoff applies the shared semantic JSON scanner to the complete
// structured source before any formatter or prompt-budget truncation. A block
// or incomplete inspection is a refusal, never a sanitized execution input.
func inspectSpawnHandoff(source *recovery.HandoffContext, cfg redaction.Config) (*recovery.HandoffContext, error) {
	if source == nil {
		return nil, errors.New("handoff source is unavailable for redaction inspection")
	}
	data, err := json.Marshal(source)
	if err != nil {
		return nil, fmt.Errorf("encode handoff for redaction inspection: %w", err)
	}
	result := redaction.ScanJSONAndRedactWithLimits(string(data), cfg, redaction.DefaultScanLimits())
	if result.LimitExceeded {
		return nil, &dispatchsvc.Error{Code: dispatchsvc.ErrRedaction, Err: errors.New("handoff redaction inspection limit exceeded")}
	}
	if result.Blocked {
		return nil, &dispatchsvc.Error{Code: dispatchsvc.ErrRedactionBlocked, Err: errors.New("handoff context blocked by redaction policy")}
	}
	var filtered recovery.HandoffContext
	if err := json.Unmarshal([]byte(result.Output), &filtered); err != nil {
		return nil, &dispatchsvc.Error{Code: dispatchsvc.ErrRedaction, Err: errors.New("handoff redaction did not preserve its structured context")}
	}
	return &filtered, nil
}

// sanitizeSpawnRecoveryReport protects the observational copy returned to
// robot callers, REST, and job journals, including previews and early failures.
// Dispatch applies its own policy to the original prompt; this copy is never
// used as execution input. Metadata cannot bypass the handoff's output budget.
func sanitizeSpawnRecoveryReport(report *SpawnRecovery, cfg *config.Config) {
	if report == nil {
		return
	}
	source := report.source
	report.source = nil
	reportConfig := config.DefaultRedactionConfig()
	maxTokens := 0
	if cfg != nil {
		reportConfig = cfg.Redaction
		maxTokens = cfg.SessionRecovery.MaxRecoveryTokens
	}
	redactConfig := reportConfig.ToRedactionLibConfig()
	if redactConfig.Mode == redaction.ModeRedact || redactConfig.Mode == redaction.ModeBlock {
		redactConfig.Mode = redaction.ModeRedact
		if source != nil {
			filtered, err := inspectSpawnHandoff(source, redactConfig)
			if err != nil {
				// A plaintext rescan cannot prove that a structured source
				// rejected by inspection is safe to expose in any field.
				for _, field := range []*string{
					&report.HandoffPath, &report.HandoffAge, &report.Goal, &report.Now,
					&report.Status, &report.Outcome, &report.InjectedText,
				} {
					*field = "[Handoff report omitted: redaction inspection failed.]"
				}
			} else {
				report.HandoffPath = filtered.Path
				report.Goal, report.Now = filtered.Goal, filtered.Now
				report.Status, report.Outcome = filtered.Status, filtered.Outcome
				report.InjectedText = recovery.GetInjectionForType(recovery.SessionFreshSpawn, filtered, nil)
			}
		}
		scanner := redaction.NewScanner(redactConfig, redaction.DefaultScanLimits())
		for _, field := range []*string{
			&report.HandoffPath, &report.HandoffAge, &report.Goal, &report.Now,
			&report.Status, &report.Outcome, &report.InjectedText, &report.Warning,
		} {
			// Scan before truncating: a length cap must not turn a recognized
			// secret into an unrecognizable prefix in the report.
			result := scanner.ScanAndRedact(*field)
			if result.LimitExceeded {
				*field = "[Handoff report omitted: redaction inspection limit exceeded.]"
			} else {
				*field = result.Output
			}
		}
	}
	for _, field := range []*string{&report.Goal, &report.Now, &report.Status, &report.Outcome, &report.InjectedText, &report.Warning} {
		*field = recovery.TruncateHandoffPrompt(*field, spawnHandoffByteBudget(maxTokens))
	}
}

func recordSpawnRecoveryDeliveries(output *SpawnOutput) {
	if output.Recovery == nil || output.Recovery.InjectedText == "" {
		return
	}
	for _, delivery := range output.PromptDeliveries {
		if delivery.PromptSent {
			output.Recovery.DeliveredTo = append(output.Recovery.DeliveredTo, delivery.Pane)
		}
	}
	for _, assigned := range output.Assignments {
		// A replayed ledger row can describe a previous session's delivery.
		// Only a receipt stamped by this spawn proves its handoff was sent.
		if assigned.PromptSent && assigned.DeliveredAt != "" {
			output.Recovery.DeliveredTo = append(output.Recovery.DeliveredTo, assigned.Pane)
		}
	}
}

func normalizeAssignStrategyStrict(strategy string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(strategy))
	switch s {
	case "top-n", "topn":
		return "top-n", nil
	case "diverse":
		return "diverse", nil
	case "dependency-aware", "dependency":
		return "dependency-aware", nil
	case "skill-matched", "skill":
		return "skill-matched", nil
	case "":
		return "", errors.New("assignment strategy is required when --spawn-assign-work is enabled")
	default:
		return "", fmt.Errorf("unsupported assignment strategy %q (expected top-n, diverse, dependency-aware, or skill-matched)", strategy)
	}
}

// assignWorkToAgentsWithError claims and dispatches one work item per agent.
// Each agent's atomic claim+dispatch waits for its stagger slot (pacer; nil
// never waits) so work prompts reach agents paced like `ntm spawn` prompts,
// and opts.Prompt, when set, prefixes every work prompt.
func assignWorkToAgentsWithError(ctx context.Context, output *SpawnOutput, workDir, strategy string, cfg *config.Config, opts SpawnOptions, verifiedPlan *bv.TriageResponse, pacer *spawnStaggerPacer) ([]SpawnAssignment, error) {
	var assignments []SpawnAssignment
	if ctx == nil {
		return []SpawnAssignment{{ClaimError: "spawn assignment context is required"}}, nil
	}
	if err := ctx.Err(); err != nil {
		return []SpawnAssignment{{ClaimError: fmt.Sprintf("spawn assignment canceled: %v", err)}}, err
	}
	deps := spawnAssignmentDeps(opts.AssignmentDeps)
	session := output.Session
	requireReservation, reservationPaths := opts.RequireReservation, opts.ReservationPaths
	startupDeadline := time.Now().Add(opts.readinessTimeout())

	// Strategy slots exclude the operator pane. Keep the original indices so
	// readiness evidence updates the same launch receipt returned to the caller.
	var readyAgents []SpawnedAgent
	var launchSlots []int
	for i, agent := range output.Agents {
		if agent.Type == "user" {
			continue
		}
		readyAgents = append(readyAgents, agent)
		launchSlots = append(launchSlots, i)
	}

	if len(readyAgents) == 0 {
		return assignments, nil
	}

	// Production preflights the verified actionable plan before creating the
	// session. Focused helper tests may still inject a complete triage fixture.
	triage := verifiedPlan
	if triage == nil {
		var err error
		triage, err = deps.FetchTriage(ctx, workDir)
		if err != nil {
			wrapped := fmt.Errorf("load bv triage: %w", err)
			return spawnAgentPlanErrors(readyAgents, wrapped), spawnCancellationError(ctx, wrapped)
		}
	}
	if triage == nil {
		return spawnAgentPlanErrors(readyAgents, errors.New("load bv triage: empty response")), nil
	}
	if err := ctx.Err(); err != nil {
		return spawnAgentPlanErrors(readyAgents, fmt.Errorf("spawn assignment canceled after triage: %w", err)), err
	}

	// Get work items based on strategy
	workItems := getWorkItemsForStrategy(triage, strategy, readyAgents)
	if len(workItems) == 0 {
		ledgerExists, err := deps.AssignmentLedgerExists(session)
		if err != nil {
			wrapped := fmt.Errorf("inspect assignment ledger: %w", err)
			return spawnAgentPlanErrors(readyAgents, wrapped), spawnCancellationError(ctx, wrapped)
		}
		if !ledgerExists {
			return assignments, nil
		}
		store, err := deps.LoadStore(session)
		if err != nil {
			wrapped := fmt.Errorf("load assignment ledger for replay: %w", err)
			return spawnAgentPlanErrors(readyAgents, wrapped), spawnCancellationError(ctx, wrapped)
		}
		if err := ctx.Err(); err != nil {
			return spawnAgentPlanErrors(readyAgents, fmt.Errorf("spawn assignment canceled after replay ledger load: %w", err)), err
		}
		panes, err := deps.ListPanes(ctx, session)
		if err != nil {
			wrapped := fmt.Errorf("load pane topology for assignment replay: %w", err)
			return spawnAgentPlanErrors(readyAgents, wrapped), spawnCancellationError(ctx, wrapped)
		}
		if err := ctx.Err(); err != nil {
			return spawnAgentPlanErrors(readyAgents, fmt.Errorf("spawn assignment canceled after replay topology load: %w", err)), err
		}
		return spawnDurableAssignmentReplays(
			ctx, workDir, readyAgents, panes, store, requireReservation, reservationPaths, deps,
		)
	}

	store, err := deps.LoadStore(session)
	if err != nil {
		wrapped := fmt.Errorf("load assignment ledger: %w", err)
		return spawnAssignmentPlanErrors(readyAgents, workItems, wrapped), spawnCancellationError(ctx, wrapped)
	}
	if err := ctx.Err(); err != nil {
		return spawnAssignmentPlanErrors(readyAgents, workItems, fmt.Errorf("spawn assignment canceled after ledger load: %w", err)), err
	}
	redactionConfig := config.Default().Redaction.ToRedactionLibConfig()
	if cfg != nil {
		redactionConfig = cfg.Redaction.ToRedactionLibConfig()
	}
	dispatchPort := newRobotAtomicPaneDispatchPort(session, deps.ListPanes, deps.ObserveSession, redactionConfig, deps.DispatchDeliverer, deps.DispatchPacer)
	if deps.ClaimBeadWithOperatorGatedLabels == nil {
		return spawnAssignmentPlanErrors(readyAgents, workItems, errors.New("spawn assignment guarded claim policy is unavailable")), nil
	}
	operatorGatedLabels := []string(nil)
	var labelAgentTypes assignment.LabelAgentTypes
	if cfg != nil {
		operatorGatedLabels = append(operatorGatedLabels, cfg.Assign.OperatorGatedLabels...)
		labelAgentTypes = assignment.NewLabelAgentTypes(cfg.Assign.LabelAgentTypes)
	}
	claimPort := newRobotAtomicClaimPort(workDir, func(ctx context.Context, dir, beadID, actor string) (bv.BeadClaimResult, error) {
		return deps.ClaimBeadWithOperatorGatedLabels(ctx, dir, beadID, actor, operatorGatedLabels)
	})
	panes, err := deps.ListPanes(ctx, session)
	if err != nil {
		wrapped := fmt.Errorf("load pane topology: %w", err)
		return spawnAssignmentPlanErrors(readyAgents, workItems, wrapped), spawnCancellationError(ctx, wrapped)
	}
	if err := ctx.Err(); err != nil {
		return spawnAssignmentPlanErrors(readyAgents, workItems, fmt.Errorf("spawn assignment canceled after topology load: %w", err)), err
	}
	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	reservationPort := deps.ReservationPort
	resolveAgentName := deps.ResolveAgentName
	var terminalErr error
	stopForTerminalError := func(err error) bool {
		cancelErr := spawnCancellationError(ctx, err)
		if cancelErr == nil {
			return false
		}
		terminalErr = cancelErr
		return true
	}

	// Assign work to agents
	for _, item := range workItems {
		i := item.AgentIndex
		agent := readyAgents[i]
		if err := ctx.Err(); err != nil {
			assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i:], fmt.Errorf("spawn assignment canceled: %w", err))...)
			terminalErr = err
			break
		}
		// Hold the whole claim+dispatch until this agent's stagger slot, so the
		// claim is never held across the wait and the dispatch-time observation
		// below is fresh.
		if err := pacer.await(ctx, i); err != nil {
			assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i:], fmt.Errorf("spawn assignment stagger wait: %w", err))...)
			terminalErr = spawnCancellationError(ctx, err)
			break
		}

		spawnAssignment := SpawnAssignment{
			Pane:         agent.Pane,
			PaneID:       agent.PaneID,
			AgentType:    agent.Type,
			BeadID:       item.ID,
			BeadTitle:    item.Title,
			Priority:     fmt.Sprintf("P%d", item.Priority),
			AssignReason: item.MatchReason,
		}
		resolved, resolveErr := tmux.ResolvePaneSelectors(panes, []string{agent.paneSelector()}, true)
		if resolveErr != nil {
			spawnAssignment.ClaimError = fmt.Sprintf("resolve pane %s: %v", agent.Pane, resolveErr)
			assignments = append(assignments, spawnAssignment)
			continue
		}
		pane := resolved[0]
		spawnAssignment.Pane = pane.Ref().Canonical(multiWindow)
		spawnAssignment.PaneID = pane.ID
		target := pane.ID
		if target == "" {
			target = pane.Ref().Physical()
		}
		basePrompt := composeSpawnWorkPrompt(opts.Prompt, generateWorkPrompt(item))
		prompt := basePrompt
		agentName := ""
		idempotencyKey := ""
		baseIntentSHA256 := ""
		recoveredIntentSHA256 := ""
		// A live row recorded from this same template intent with an enriched
		// prompt is replayed or recovered with its exact recorded prompt;
		// cass and cm are never queried again for it.
		recorded := robotAtomicContextIntent(store, item.ID, target, agent.Type, basePrompt, requireReservation, reservationPaths)
		if recorded != nil {
			prompt = bulkRecoveryPrompt(recorded)
			recoveredIntentSHA256 = strings.TrimSpace(recorded.IntentSHA256)
			if recoveredIntentSHA256 == "" {
				recoveredIntentSHA256 = strings.TrimSpace(recorded.PromptSHA256)
			}
		}
		var replay *assignment.Assignment
		switch {
		case recorded != nil && recorded.DispatchState == assignment.DispatchSent:
			replay = recorded
		case recorded == nil:
			replay = robotAtomicReplayIntent(store, item.ID, target, pane.Index, agent.Type, prompt, requireReservation, reservationPaths)
		}
		if replay != nil {
			agentName = replay.AgentName
			idempotencyKey = replay.IdempotencyKey
		} else {
			observation, observeErr := deps.ObserveSession(ctx, session)
			// An assign-only spawn can reach the first claim while the agent is
			// still booting. Give just this target the remaining startup budget.
			// Recheck dispatch safety after the wait, before taking ownership.
			if remaining := time.Until(startupDeadline); observeErr == nil && !observation.SafeToDispatch(target) &&
				!agent.Ready && !opts.WaitReady && !opts.hasInitialPrompt() && remaining > 0 {
				slot := launchSlots[i]
				pending := &SpawnOutput{Session: session, WorkingDir: workDir, Agents: output.Agents[slot : slot+1 : slot+1]}
				wait := spawnLifecycleDeps(opts.LifecycleDeps).WaitForReady
				observeErr = wait(ctx, pending, remaining)
				// A single slow pane must not cancel work on healthy peers.
				// The fresh observation below decides if this pane can receive work.
				if observeErr == nil || (errors.Is(observeErr, context.DeadlineExceeded) && ctx.Err() == nil) {
					observation, observeErr = deps.ObserveSession(ctx, session)
				}
			}
			if observeErr != nil {
				spawnAssignment.ClaimError = fmt.Sprintf("observe pane %s before assignment: %v", spawnAssignment.Pane, observeErr)
				assignments = append(assignments, spawnAssignment)
				if stopForTerminalError(observeErr) {
					assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], observeErr)...)
					break
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				spawnAssignment.ClaimError = fmt.Sprintf("spawn assignment canceled after observation: %v", err)
				assignments = append(assignments, spawnAssignment)
				assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], err)...)
				terminalErr = err
				break
			}
			if !observation.SafeToDispatch(target) {
				spawnAssignment.ClaimError = fmt.Sprintf("pane %s (%s) is not safe to dispatch", spawnAssignment.Pane, target)
				assignments = append(assignments, spawnAssignment)
				continue
			}

			if recorded != nil {
				// Recover the recorded, not yet delivered, enriched intent
				// under its own identity and key.
				agentName = recorded.AgentName
				idempotencyKey = recorded.IdempotencyKey
			} else {
				agentName = strings.TrimSpace(agent.Name)
				if requireReservation {
					if reservationPort == nil {
						mailRuntime, runtimeErr := newRobotAgentMailReservationRuntime(ctx, workDir, session, nil)
						if runtimeErr != nil {
							spawnAssignment.ClaimError = runtimeErr.Error()
							assignments = append(assignments, spawnAssignment)
							if stopForTerminalError(runtimeErr) {
								assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], runtimeErr)...)
								break
							}
							continue
						}
						reservationPort = mailRuntime
						if resolveAgentName == nil {
							resolveAgentName = mailRuntime.ResolveRecipient
						}
					}
					if resolveAgentName == nil {
						spawnAssignment.ClaimError = "required reservation has no exact Agent Mail pane-identity resolver"
						assignments = append(assignments, spawnAssignment)
						continue
					}
					agentName, resolveErr = resolveAgentName(ctx, workDir, session, target, pane.Title)
					if resolveErr != nil {
						spawnAssignment.ClaimError = resolveErr.Error()
						assignments = append(assignments, spawnAssignment)
						if stopForTerminalError(resolveErr) {
							assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], resolveErr)...)
							break
						}
						continue
					}
					if err := ctx.Err(); err != nil {
						spawnAssignment.ClaimError = fmt.Sprintf("spawn assignment canceled after reservation identity resolution: %v", err)
						assignments = append(assignments, spawnAssignment)
						assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], err)...)
						terminalErr = err
						break
					}
					agentName = strings.TrimSpace(agentName)
				}
				if agentName == "" {
					spawnAssignment.ClaimError = fmt.Sprintf("pane %s (%s) has no canonical assignment identity", spawnAssignment.Pane, target)
					assignments = append(assignments, spawnAssignment)
					continue
				}
				var keyErr error
				idempotencyKey, keyErr = robotAtomicIdempotencyKey(
					store, item.ID, target, pane.Index, agent.Type, agentName, prompt,
					requireReservation, reservationPaths, deps.NewIdempotencyKey,
				)
				if keyErr != nil {
					spawnAssignment.ClaimError = keyErr.Error()
					assignments = append(assignments, spawnAssignment)
					if stopForTerminalError(keyErr) {
						assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], keyErr)...)
						break
					}
					continue
				}
				if opts.PromptContext.Enabled() && !robotAtomicLiveKey(store, item.ID, idempotencyKey) {
					// A fresh intent: enrich now, before Execute records it, so
					// the ledger hashes and persists exactly what the agent gets.
					prompt, baseIntentSHA256 = enrichSpawnWorkPrompt(ctx, deps.GetBeadDetails, workDir, session, item, agent.Type, prompt, opts.PromptContext, &spawnAssignment)
				}
			}
		}
		spawnAssignment.IdempotencyKey = idempotencyKey
		if err := ctx.Err(); err != nil {
			spawnAssignment.ClaimError = fmt.Sprintf("spawn assignment canceled before atomic claim: %v", err)
			assignments = append(assignments, spawnAssignment)
			assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], err)...)
			terminalErr = err
			break
		}
		if deps.GetBeadDetails == nil {
			spawnAssignment.ClaimError = "spawn assignment exact eligibility reader is unavailable"
			assignments = append(assignments, spawnAssignment)
			continue
		}
		coordinator := assignment.NewAtomicCoordinator(store, claimPort, reservationPort, dispatchPort, dispatchPort).
			WithWorkItemStatusPort(assignment.WorkItemStatusFunc(func(statusCtx context.Context, beadID string) (string, error) {
				if err := statusCtx.Err(); err != nil {
					return "", err
				}
				return deps.GetBeadStatus(statusCtx, workDir, beadID)
			}))
		coordinator = coordinator.WithAssignmentEligibilityAuthorizationPort(
			newRobotAtomicEligibilityAuthorizationPort(workDir, operatorGatedLabels, labelAgentTypes, deps.GetBeadDetails),
		)
		request := spawnAtomicRequest(
			item, target, pane.Index, agent.Type, agentName, prompt, idempotencyKey, requireReservation, reservationPaths,
		)
		request.BaseIntentSHA256 = baseIntentSHA256
		request.RecoveredIntentSHA256 = recoveredIntentSHA256
		result, executeErr := coordinator.Execute(ctx, request)
		if result.Assignment != nil && result.Assignment.IdempotencyKey == idempotencyKey {
			spawnAssignment.Claimed = result.Assignment.ClaimState == assignment.ClaimClaimed
			spawnAssignment.ClaimActor = result.Assignment.ClaimActor
			spawnAssignment.DispatchReceiptID = result.Assignment.DispatchReceiptID
			spawnAssignment.ReservationIDs = append([]int(nil), result.Assignment.ReservationIDs...)
		}
		if executeErr != nil {
			if spawnAssignment.Claimed {
				spawnAssignment.PromptError = executeErr.Error()
			} else {
				spawnAssignment.ClaimError = executeErr.Error()
			}
		} else {
			spawnAssignment.PromptSent = result.Sent
			if result.Sent && !result.Replayed {
				spawnAssignment.DeliveredAt = pacer.stamp()
			}
		}

		assignments = append(assignments, spawnAssignment)
		if stopForTerminalError(executeErr) {
			assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], executeErr)...)
			break
		}
		if err := ctx.Err(); err != nil {
			assignments = append(assignments, spawnAgentPlanErrors(readyAgents[i+1:], err)...)
			terminalErr = err
			break
		}
	}

	return assignments, terminalErr
}

func spawnAgentPlanErrors(agents []SpawnedAgent, err error) []SpawnAssignment {
	result := make([]SpawnAssignment, 0, len(agents))
	for _, agent := range agents {
		result = append(result, SpawnAssignment{
			Pane: agent.Pane, PaneID: agent.PaneID, AgentType: agent.Type, ClaimError: err.Error(),
		})
	}
	return result
}

func ensureSpawnAssignmentCoverage(output *SpawnOutput) {
	if output == nil {
		return
	}
	multiWindow := spawnCoverageSpansMultipleWindows(output.Agents)
	represented := make(map[string]struct{}, len(output.Assignments))
	for _, spawnAssignment := range output.Assignments {
		// Callers without IDs correlate by address. Once a launch captured
		// an ID, only that ID can prove its assignment is covered.
		represented["pane:"+spawnCoveragePaneKey(spawnAssignment.Pane, multiWindow)] = struct{}{}
		if id := strings.TrimSpace(spawnAssignment.PaneID); id != "" {
			represented["id:"+id] = struct{}{}
		}
	}
	for _, agent := range output.Agents {
		if agent.Type == "user" {
			continue
		}
		coverageKey := "pane:" + spawnCoveragePaneKey(agent.Pane, multiWindow)
		if id := strings.TrimSpace(agent.PaneID); id != "" {
			coverageKey = "id:" + id
		}
		if _, ok := represented[coverageKey]; ok {
			continue
		}
		output.Assignments = append(output.Assignments, SpawnAssignment{
			Pane:       agent.Pane,
			PaneID:     agent.PaneID,
			AgentType:  agent.Type,
			ClaimError: "no work assignment was produced for this eligible agent",
		})
		represented[coverageKey] = struct{}{}
	}
}

func spawnCoverageSpansMultipleWindows(agents []SpawnedAgent) bool {
	firstWindow := 0
	haveWindow := false
	for _, agent := range agents {
		if agent.Type == "user" {
			continue
		}
		selector, err := tmux.ParsePaneSelector(agent.Pane)
		if err != nil || selector.Kind != tmux.PaneSelectorWindowPane {
			continue
		}
		if !haveWindow {
			firstWindow = selector.WindowIndex
			haveWindow = true
			continue
		}
		if selector.WindowIndex != firstWindow {
			return true
		}
	}
	return false
}

func spawnCoveragePaneKey(raw string, multiWindow bool) string {
	selector, err := tmux.ParsePaneSelector(raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	switch selector.Kind {
	case tmux.PaneSelectorWindowPane:
		if multiWindow {
			return fmt.Sprintf("%d.%d", selector.WindowIndex, selector.PaneIndex)
		}
		return fmt.Sprint(selector.PaneIndex)
	case tmux.PaneSelectorPaneIndex:
		return fmt.Sprint(selector.Index)
	case tmux.PaneSelectorID:
		return selector.PaneID
	default:
		return strings.TrimSpace(raw)
	}
}

func finalizeSpawnAssignmentOutput(output *SpawnOutput) {
	if output == nil {
		return
	}
	ensureSpawnAssignmentCoverage(output)
	failed := 0
	for _, spawnAssignment := range output.Assignments {
		if spawnAssignment.ClaimError != "" || spawnAssignment.PromptError != "" || !spawnAssignment.Claimed || !spawnAssignment.PromptSent {
			failed++
		}
	}
	if failed == 0 {
		return
	}
	output.Error = fmt.Sprintf("%d of %d spawn work assignments failed", failed, len(output.Assignments))
	output.RobotResponse = NewErrorResponse(
		fmt.Errorf("%s", output.Error),
		"ASSIGNMENT_FAILED",
		"Inspect assignments[].claim_error and assignments[].prompt_error; failed targets were not dispatched",
	)
}

// deliverSpawnInitialPrompts sends prompt to every launched agent in stagger
// order through the canonical robot dispatch port shared with work
// assignment: robot send's final-message redaction and delivery-protocol
// planning, plus a dispatch-time re-observation that refuses any pane not
// freshly idle. It never types into a pane outside that gate; a refused pane
// is reported, and later agents still get their slot.
func deliverSpawnInitialPrompts(
	ctx context.Context,
	output *SpawnOutput,
	session, prompt string,
	cfg *config.Config,
	deps SpawnAssignmentDependencies,
	pacer *spawnStaggerPacer,
) ([]SpawnPromptDelivery, error) {
	agents := make([]SpawnedAgent, 0, len(output.Agents))
	for _, agent := range output.Agents {
		if agent.Type != "user" {
			agents = append(agents, agent)
		}
	}
	deliveries := make([]SpawnPromptDelivery, len(agents))
	for i, agent := range agents {
		deliveries[i] = SpawnPromptDelivery{Pane: agent.Pane, PaneID: agent.PaneID, AgentType: agent.Type, Order: i + 1}
	}
	failFrom := func(start int, err error) {
		for i := start; i < len(deliveries); i++ {
			deliveries[i].Error = err.Error()
		}
	}
	if deps.ListPanes == nil {
		failFrom(0, errors.New("spawn prompt topology reader is unavailable"))
		return deliveries, nil
	}
	panes, err := deps.ListPanes(ctx, session)
	if err != nil {
		wrapped := fmt.Errorf("load pane topology for spawn prompt: %w", err)
		failFrom(0, wrapped)
		return deliveries, spawnCancellationError(ctx, wrapped)
	}
	redactionConfig := config.Default().Redaction.ToRedactionLibConfig()
	if cfg != nil {
		redactionConfig = cfg.Redaction.ToRedactionLibConfig()
	}
	port := newRobotAtomicPaneDispatchPort(session, deps.ListPanes, deps.ObserveSession, redactionConfig, deps.DispatchDeliverer, deps.DispatchPacer)
	for i, agent := range agents {
		if err := pacer.await(ctx, i); err != nil {
			wrapped := fmt.Errorf("spawn prompt stagger wait: %w", err)
			failFrom(i, wrapped)
			return deliveries, spawnCancellationError(ctx, wrapped)
		}
		resolved, resolveErr := tmux.ResolvePaneSelectors(panes, []string{agent.paneSelector()}, true)
		if resolveErr != nil {
			deliveries[i].Error = fmt.Sprintf("resolve pane %s: %v", agent.Pane, resolveErr)
			continue
		}
		pane := resolved[0]
		deliveries[i].Pane = pane.Ref().Physical()
		deliveries[i].PaneID = pane.ID
		target := pane.ID
		if target == "" {
			target = pane.Ref().Physical()
		}
		if _, dispatchErr := port.Dispatch(ctx, assignment.DispatchRequest{
			Target: target, Pane: pane.Index, AgentType: agent.Type, Prompt: prompt,
		}); dispatchErr != nil {
			deliveries[i].Error = dispatchErr.Error()
			if cancelErr := spawnCancellationError(ctx, dispatchErr); cancelErr != nil {
				failFrom(i+1, cancelErr)
				return deliveries, cancelErr
			}
			continue
		}
		deliveries[i].PromptSent = true
		deliveries[i].DeliveredAt = pacer.stamp()
	}
	return deliveries, nil
}

// finalizeSpawnPromptDeliveries fails the envelope when any agent did not
// receive its --spawn-prompt; the session and every launched pane remain.
func finalizeSpawnPromptDeliveries(output *SpawnOutput) {
	if output == nil {
		return
	}
	failed := 0
	for _, delivery := range output.PromptDeliveries {
		if !delivery.PromptSent {
			failed++
		}
	}
	if failed == 0 {
		return
	}
	output.Error = fmt.Sprintf("%d of %d spawn prompt deliveries failed", failed, len(output.PromptDeliveries))
	output.RobotResponse = NewErrorResponse(
		fmt.Errorf("%s", output.Error),
		ErrCodePromptSendFailed,
		"Inspect prompt_deliveries[].error; agents with prompt_sent=false did not receive the prompt and remain running (resend with --robot-send)",
	)
}

// enrichSpawnWorkPrompt enriches one fresh work prompt with CASS history and
// CM rules through the shared EnrichAssignmentPrompt (queried by the bead's
// title, labels and description), records what happened on out, and returns
// the enriched prompt with the base prompt's checksum for the ledger.
func enrichSpawnWorkPrompt(
	ctx context.Context,
	readBead func(context.Context, string, string) (*bv.BeadAssignmentDetails, error),
	workDir, session string,
	item workItem,
	agentType, prompt string,
	promptContext PromptContextOptions,
	out *SpawnAssignment,
) (string, string) {
	request := AssignmentPrompt{
		Prompt: prompt, Title: item.Title, AgentType: agentType,
		Session: session, ProjectDir: workDir,
	}
	if readBead != nil {
		if details, err := readBead(ctx, workDir, item.ID); err == nil && details != nil {
			request.Labels, request.Description = details.Labels, details.Description
		}
	}
	enriched, cassInjection, memoryInjection := EnrichAssignmentPrompt(ctx, request, promptContext)
	out.CASSInjection, out.MemoryInjection = cassInjection, memoryInjection
	return enriched, assignment.PromptSHA256(prompt)
}

func spawnAtomicRequest(item workItem, target string, pane int, agentType, agentName, prompt, key string, requireReservation bool, reservationPaths []string) assignment.AtomicRequest {
	return assignment.AtomicRequest{
		BeadID: item.ID, BeadTitle: item.Title, Target: target, OccupancyKey: target, Pane: pane,
		AgentType: agentType, AgentName: agentName, Actor: agentName, Prompt: prompt,
		IdempotencyKey: key, RequireReservation: requireReservation, ReservationTTL: time.Hour,
		RequestedPaths: append([]string(nil), reservationPaths...),
		// Without explicit paths the shared Agent Mail port discovers the
		// bead's file scope, as --robot-bulk-assign and ntm assign do.
		AllowReservationDiscovery: requireReservation && len(reservationPaths) == 0,
	}
}

func spawnAssignmentPlanErrors(agents []SpawnedAgent, items []workItem, err error) []SpawnAssignment {
	result := make([]SpawnAssignment, 0, len(items))
	for _, item := range items {
		agent := agents[item.AgentIndex]
		result = append(result, SpawnAssignment{
			Pane: agent.Pane, PaneID: agent.PaneID, AgentType: agent.Type, BeadID: item.ID,
			BeadTitle: item.Title, Priority: fmt.Sprintf("P%d", item.Priority),
			ClaimError: err.Error(),
		})
	}
	return result
}

func spawnAssignmentLedgerExists(session string) (bool, error) {
	path := filepath.Join(assignment.StorageDir(), session, "assignments.json")
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("assignment ledger %s is not a regular file", path)
	}
	return true, nil
}

// spawnDurableAssignmentReplays reports exact completed dispatch receipts when
// the freshly verified actionable plan is empty. It never claims, reserves, or
// dispatches; the active Beads owner and durable intent must still agree.
func spawnDurableAssignmentReplays(
	ctx context.Context,
	workDir string,
	agents []SpawnedAgent,
	panes []tmux.Pane,
	store *assignment.AssignmentStore,
	requireReservation bool,
	reservationPaths []string,
	deps SpawnAssignmentDependencies,
) ([]SpawnAssignment, error) {
	if store == nil {
		return spawnAgentPlanErrors(agents, errors.New("assignment replay ledger is unavailable")), nil
	}

	durable := store.GetAll()
	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	result := make([]SpawnAssignment, 0, len(agents))
	for i, agent := range agents {
		if err := ctx.Err(); err != nil {
			wrapped := fmt.Errorf("spawn assignment replay canceled: %w", err)
			result = append(result, spawnAgentPlanErrors(agents[i:], wrapped)...)
			return result, err
		}

		resolved, err := tmux.ResolvePaneSelectors(panes, []string{agent.paneSelector()}, true)
		if err != nil {
			result = append(result, SpawnAssignment{
				Pane: agent.Pane, PaneID: agent.PaneID, AgentType: agent.Type,
				ClaimError: fmt.Sprintf("resolve pane %s for assignment replay: %v", agent.Pane, err),
			})
			continue
		}
		pane := resolved[0]
		target := strings.TrimSpace(pane.ID)
		if target == "" {
			target = pane.Ref().Physical()
		}

		candidates := make([]assignment.Assignment, 0, 1)
		for _, existing := range durable {
			if robotAtomicAssignmentTerminal(existing.Status) {
				continue
			}
			occupancy := strings.TrimSpace(existing.OccupancyKey)
			if occupancy == "" {
				occupancy = strings.TrimSpace(existing.DispatchTarget)
			}
			if strings.TrimSpace(existing.DispatchTarget) == target || occupancy == target {
				candidates = append(candidates, existing)
			}
		}
		paneRef := pane.Ref().Canonical(multiWindow)
		if len(candidates) == 0 {
			continue
		}
		if len(candidates) != 1 {
			result = append(result, SpawnAssignment{
				Pane: paneRef, PaneID: agent.PaneID, AgentType: agent.Type,
				ClaimError: fmt.Sprintf("assignment replay target %s has %d active durable records", target, len(candidates)),
			})
			continue
		}

		replay, err := spawnDurableAssignmentReplay(
			ctx, workDir, agent, pane, paneRef, target, candidates[0],
			requireReservation, reservationPaths, deps.GetBeadDetails,
		)
		if err != nil {
			result = append(result, SpawnAssignment{
				Pane: paneRef, PaneID: agent.PaneID, AgentType: agent.Type, BeadID: candidates[0].BeadID,
				BeadTitle: candidates[0].BeadTitle, ClaimError: err.Error(),
			})
			if cancelErr := spawnCancellationError(ctx, err); cancelErr != nil {
				result = append(result, spawnAgentPlanErrors(agents[i+1:], err)...)
				return result, cancelErr
			}
			continue
		}
		result = append(result, replay)
	}
	return result, nil
}

func spawnDurableAssignmentReplay(
	ctx context.Context,
	workDir string,
	agent SpawnedAgent,
	pane tmux.Pane,
	paneRef, target string,
	existing assignment.Assignment,
	requireReservation bool,
	reservationPaths []string,
	getBeadDetails func(context.Context, string, string) (*bv.BeadAssignmentDetails, error),
) (SpawnAssignment, error) {
	occupancy := strings.TrimSpace(existing.OccupancyKey)
	if occupancy == "" {
		occupancy = strings.TrimSpace(existing.DispatchTarget)
	}
	promptChecksum := assignment.PromptSHA256(existing.PromptSent)
	if (pane.ID == "" && existing.Pane != pane.Index) || strings.TrimSpace(existing.DispatchTarget) != target || occupancy != target ||
		normalizeAgentType(existing.AgentType) != normalizeAgentType(agent.Type) {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s does not match pane %s identity", existing.BeadID, target)
	}
	if strings.TrimSpace(existing.IdempotencyKey) == "" || strings.TrimSpace(existing.ClaimActor) == "" ||
		existing.ClaimState != assignment.ClaimClaimed || existing.DispatchState != assignment.DispatchSent ||
		strings.TrimSpace(existing.DispatchReceiptID) == "" {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s has no complete claim and dispatch receipt", existing.BeadID)
	}
	if existing.ReservationRequired != requireReservation ||
		!stringSlicesEqualRobot(existing.ReservationInputPaths, reservationPaths) {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s does not match the requested reservation contract", existing.BeadID)
	}
	if requireReservation && (existing.ReservationState != assignment.ReservationReserved || !existing.ReservationCompleted) {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s has no complete reservation receipt", existing.BeadID)
	}
	if existing.PromptSent == "" || strings.TrimSpace(existing.IntentSHA256) == "" ||
		strings.TrimSpace(existing.PromptSHA256) == "" || existing.PromptSHA256 != promptChecksum {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s has no verifiable sent prompt checksum", existing.BeadID)
	}
	if getBeadDetails == nil {
		return SpawnAssignment{}, errors.New("assignment replay requires an exact Beads state reader")
	}
	details, err := getBeadDetails(ctx, workDir, existing.BeadID)
	if err != nil {
		return SpawnAssignment{}, fmt.Errorf("verify durable assignment %s owner: %w", existing.BeadID, err)
	}
	if details == nil || details.ID != existing.BeadID ||
		!strings.EqualFold(strings.TrimSpace(details.Status), "in_progress") ||
		strings.TrimSpace(details.Assignee) != strings.TrimSpace(existing.ClaimActor) {
		return SpawnAssignment{}, fmt.Errorf("durable assignment %s is not owned in_progress by %s", existing.BeadID, existing.ClaimActor)
	}

	return SpawnAssignment{
		Pane:              paneRef,
		PaneID:            pane.ID,
		AgentType:         agent.Type,
		BeadID:            existing.BeadID,
		BeadTitle:         existing.BeadTitle,
		Priority:          fmt.Sprintf("P%d", details.Priority),
		Claimed:           true,
		PromptSent:        true,
		ClaimActor:        existing.ClaimActor,
		IdempotencyKey:    existing.IdempotencyKey,
		DispatchReceiptID: existing.DispatchReceiptID,
		ReservationIDs:    append([]int(nil), existing.ReservationIDs...),
	}, nil
}

func spawnAssignmentDeps(custom *SpawnAssignmentDependencies) SpawnAssignmentDependencies {
	observer := statuspkg.NewSessionObserver(statuspkg.NewDetector())
	deps := SpawnAssignmentDependencies{
		LoadAssignmentPolicy:             loadAuthoritativeAssignmentPolicy,
		FetchActionable:                  getAssignableActionableRecommendations,
		FetchTriage:                      bv.GetTriageContext,
		AssignmentLedgerExists:           spawnAssignmentLedgerExists,
		ListPanes:                        tmux.GetPanesContext,
		LoadStore:                        assignment.LoadStoreStrict,
		ClaimBead:                        bv.ClaimBeadForAssignment,
		ClaimBeadWithOperatorGatedLabels: bv.ClaimBeadForAssignmentWithOperatorGatedLabels,
		GetBeadStatus:                    bv.GetBeadStatusContext,
		GetBeadDetails:                   bv.GetBeadAssignmentDetailsContext,
		NewIdempotencyKey:                assignment.NewAssignmentIdempotencyKey,
		ObserveSession:                   observer.Observe,
		DispatchDeliverer:                dispatchsvc.TMUXDeliverer{},
	}
	if custom == nil {
		return deps
	}
	if custom.LoadAssignmentPolicy != nil {
		deps.LoadAssignmentPolicy = custom.LoadAssignmentPolicy
	}
	if custom.FetchActionable != nil {
		deps.FetchActionable = custom.FetchActionable
	}
	if custom.FetchTriage != nil {
		deps.FetchTriage = custom.FetchTriage
		if custom.FetchActionable == nil {
			// Focused helper tests inject complete triage fixtures. Production
			// always uses the verified actionable loader before session creation.
			deps.FetchActionable = func(ctx context.Context, dir string, limit int) ([]bv.TriageRecommendation, error) {
				triage, err := custom.FetchTriage(ctx, dir)
				if err != nil {
					return nil, err
				}
				if triage == nil {
					return []bv.TriageRecommendation{}, nil
				}
				return filterAssignableActionableRecommendationsForProject(dir, triage.Triage.Recommendations, limit), nil
			}
		}
	}
	if custom.AssignmentLedgerExists != nil {
		deps.AssignmentLedgerExists = custom.AssignmentLedgerExists
	}
	if custom.ListPanes != nil {
		deps.ListPanes = custom.ListPanes
	}
	if custom.LoadStore != nil {
		deps.LoadStore = custom.LoadStore
	}
	if custom.ClaimBead != nil {
		deps.ClaimBead = custom.ClaimBead
		deps.ClaimBeadWithOperatorGatedLabels = func(ctx context.Context, dir, beadID, actor string, _ []string) (bv.BeadClaimResult, error) {
			return custom.ClaimBead(ctx, dir, beadID, actor)
		}
	}
	if custom.ClaimBeadWithOperatorGatedLabels != nil {
		deps.ClaimBeadWithOperatorGatedLabels = custom.ClaimBeadWithOperatorGatedLabels
	}
	if custom.GetBeadStatus != nil {
		deps.GetBeadStatus = custom.GetBeadStatus
	}
	if custom.GetBeadDetails != nil {
		deps.GetBeadDetails = custom.GetBeadDetails
	} else if custom.ClaimBead != nil {
		// Legacy focused tests that replace the guarded claim have no live br
		// database. Production and policy-focused tests keep the exact reader.
		deps.GetBeadDetails = nil
	}
	if custom.NewIdempotencyKey != nil {
		deps.NewIdempotencyKey = custom.NewIdempotencyKey
	}
	if custom.ReservationPort != nil {
		deps.ReservationPort = custom.ReservationPort
	}
	if custom.ResolveAgentName != nil {
		deps.ResolveAgentName = custom.ResolveAgentName
	}
	if custom.ObserveSession != nil {
		deps.ObserveSession = custom.ObserveSession
	}
	if custom.DispatchDeliverer != nil {
		deps.DispatchDeliverer = custom.DispatchDeliverer
	}
	if custom.DispatchPacer != nil {
		deps.DispatchPacer = custom.DispatchPacer
	}
	return deps
}

// workItem represents a work item from triage for assignment.
type workItem struct {
	ID          string
	Title       string
	Priority    int
	Score       float64
	Type        string
	Reasons     []string
	MatchReason string // How the strategy paired this item with its agent slot (recorded in the envelope)
	AgentIndex  int    // Original ready-agent slot, including gaps when another agent is a better match
}

// getWorkItemsForStrategy returns work items based on the selected strategy.
// Items retain their original agent slot and are returned in slot order so
// sparse skill matching preserves both pane identity and stagger scheduling.
func getWorkItemsForStrategy(triage *bv.TriageResponse, strategy string, agents []SpawnedAgent) []workItem {
	count := len(agents)
	var items []workItem

	switch strategy {
	case "diverse":
		// Get a mix of different task types
		items = getDiverseWorkItems(triage, count)
	case "dependency-aware":
		// Prioritize items that unblock others
		items = getDependencyAwareItems(triage, count)
	case "skill-matched":
		// Match agent capabilities (capability matrix) to bead task types.
		return getSkillMatchedWorkItems(triage, agents)
	case "top-n":
		// Get top N recommendations by score
		items = getTopNWorkItems(triage, count)
	default:
		// Strict normalization upstream should make this unreachable. If a new
		// strategy value ever leaks through, fall back loudly instead of
		// silently pretending it ran.
		items = getTopNWorkItems(triage, count)
		for i := range items {
			items[i].MatchReason = fmt.Sprintf("strategy %q not implemented at dispatch; fell back to top-n", strategy)
		}
	}
	for i := range items {
		items[i].AgentIndex = i
	}
	return items
}

// uniqueSpawnRecommendations preserves bv's ranked order while removing
// malformed and repeated bead IDs. A duplicate cannot consume another agent
// slot or trigger a second claim; the first ranked occurrence wins. Use the
// same candidate set for every strategy, including capability matching.
func uniqueSpawnRecommendations(triage *bv.TriageResponse) []bv.TriageRecommendation {
	if triage == nil {
		return nil
	}
	recs := triage.Triage.Recommendations
	result := make([]bv.TriageRecommendation, 0, len(recs))
	seen := make(map[string]bool, len(recs))
	for _, rec := range recs {
		id := strings.TrimSpace(rec.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		rec.ID = id
		result = append(result, rec)
	}
	return result
}

func workItemFromRecommendation(rec bv.TriageRecommendation) workItem {
	return workItem{
		ID:       rec.ID,
		Title:    rec.Title,
		Priority: rec.Priority,
		Score:    rec.Score,
		Type:     rec.Type,
		Reasons:  rec.Reasons,
	}
}

// spawnTaskTypeForRecommendation resolves the capability-matrix task type for
// a triage recommendation. An explicit bead type wins unless it is the
// generic "task"; then a label naming a specific type; then title keyword
// inference (same ladder the C4 assign planners use).
func spawnTaskTypeForRecommendation(rec bv.TriageRecommendation) assign.TaskType {
	if t := strings.ToLower(strings.TrimSpace(rec.Type)); t != "" && t != "task" {
		return assign.ParseTaskType(t)
	}
	for _, label := range rec.Labels {
		if tt := assign.ParseTaskType(label); tt != assign.TaskTask {
			return tt
		}
	}
	return assign.ParseTaskType(inferTaskType(bv.BeadPreview{ID: rec.ID, Title: rec.Title, Type: rec.Type}))
}

// getSkillMatchedWorkItems uses the shared assignment optimizer to maximize
// capability across the highest-ranked feasible work. It can leave an earlier
// agent idle when a later one is a better match, and never trades an earlier
// triage recommendation for a later bead merely to improve capability scores.
func getSkillMatchedWorkItems(triage *bv.TriageResponse, agents []SpawnedAgent) []workItem {
	recs := uniqueSpawnRecommendations(triage)
	if len(recs) == 0 || len(agents) == 0 {
		return nil
	}

	beads := make([]assign.Bead, 0, len(recs))
	recommendations := make(map[string]bv.TriageRecommendation, len(recs))
	for _, rec := range recs {
		recommendations[rec.ID] = rec
		beads = append(beads, assign.Bead{
			ID: rec.ID, Title: rec.Title, Priority: rec.Priority,
			TaskType: spawnTaskTypeForRecommendation(rec), Labels: rec.Labels,
		})
	}
	workers := make([]assign.Agent, 0, len(agents))
	agentIndexes := make(map[string]int, len(agents))
	for i, agent := range agents {
		pane := strings.TrimSpace(agent.Pane)
		if _, seen := agentIndexes[pane]; seen || pane == "" {
			continue
		}
		agentIndexes[pane] = i
		workers = append(workers, assign.Agent{ID: pane, AgentType: assign.ParseAgentType(agent.Type), Idle: true})
	}

	matches := assign.NewMatcher().AssignRankedTasks(beads, workers)
	items := make([]workItem, 0, len(matches))
	for _, match := range matches {
		agentIndex := agentIndexes[match.Agent.ID]
		agent := agents[agentIndex]
		rec := recommendations[match.Bead.ID]
		minScore, maxScore := 2.0, -1.0
		for _, bead := range beads {
			score := assign.GetAgentScoreByString(agent.Type, string(bead.TaskType))
			minScore, maxScore = min(minScore, score), max(maxScore, score)
		}
		matchReason := fmt.Sprintf("skill-matched: %s capability %.2f for %s tasks; optimized across the ranked batch", agent.Type, match.Score, match.Bead.TaskType)
		if minScore == maxScore {
			matchReason = fmt.Sprintf("skill-matched: no discriminating capability signal for agent type %q (uniform score %.2f); honored triage order while optimizing the batch", agent.Type, match.Score)
		}

		reasons := append([]string(nil), rec.Reasons...)
		reasons = append(reasons, matchReason)
		items = append(items, workItem{
			ID:          rec.ID,
			Title:       rec.Title,
			Priority:    rec.Priority,
			Score:       rec.Score,
			Type:        rec.Type,
			Reasons:     reasons,
			MatchReason: matchReason,
			AgentIndex:  agentIndex,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].AgentIndex < items[j].AgentIndex })
	return items
}

// getTopNWorkItems returns the first distinct, usable triage recommendations.
// Duplicates must not occupy extra agent slots in a batch.
func getTopNWorkItems(triage *bv.TriageResponse, count int) []workItem {
	if count <= 0 {
		return nil
	}
	items := make([]workItem, 0, count)
	for _, rec := range uniqueSpawnRecommendations(triage) {
		if len(items) >= count {
			break
		}
		items = append(items, workItemFromRecommendation(rec))
	}
	return items
}

// getDiverseWorkItems first selects one distinct bead per task type, then
// fills available slots by triage rank. IDs are unique across both passes.
func getDiverseWorkItems(triage *bv.TriageResponse, count int) []workItem {
	if count <= 0 {
		return nil
	}
	recs := uniqueSpawnRecommendations(triage)
	items := make([]workItem, 0, count)
	seenTypes := make(map[string]bool)
	selected := make(map[string]bool)
	for _, rec := range recs {
		if len(items) >= count {
			break
		}
		kind := strings.ToLower(strings.TrimSpace(rec.Type))
		if seenTypes[kind] {
			continue
		}
		items = append(items, workItemFromRecommendation(rec))
		seenTypes[kind] = true
		selected[rec.ID] = true
	}
	for _, rec := range recs {
		if len(items) >= count {
			break
		}
		if selected[rec.ID] {
			continue
		}
		items = append(items, workItemFromRecommendation(rec))
		selected[rec.ID] = true
	}
	return items
}

// getDependencyAwareItems prioritizes ACTIONABLE blockers by the work they
// actually unblock, not by the order of bv's separate blocker list. A blocker
// listed both as a blocker and as a recommendation is assigned exactly once.
func getDependencyAwareItems(triage *bv.TriageResponse, count int) []workItem {
	if triage == nil || count <= 0 {
		return nil
	}
	blockers := make([]bv.BlockerToClear, 0, len(triage.Triage.BlockersToClear))
	seenBlockers := make(map[string]bool)
	for _, blocker := range triage.Triage.BlockersToClear {
		id := strings.TrimSpace(blocker.ID)
		if id == "" || !blocker.Actionable || seenBlockers[id] {
			continue
		}
		blocker.ID = id
		seenBlockers[id] = true
		blockers = append(blockers, blocker)
	}
	sort.SliceStable(blockers, func(i, j int) bool {
		return blockers[i].UnblocksCount > blockers[j].UnblocksCount
	})

	items := make([]workItem, 0, count)
	selected := make(map[string]bool, count)
	for _, blocker := range blockers {
		if len(items) >= count {
			break
		}
		items = append(items, workItem{
			ID:       blocker.ID,
			Title:    blocker.Title,
			Priority: 0,
			Score:    float64(blocker.UnblocksCount),
			Type:     "blocker",
			Reasons:  []string{fmt.Sprintf("Unblocks %d items", blocker.UnblocksCount)},
		})
		selected[blocker.ID] = true
	}

	for _, rec := range uniqueSpawnRecommendations(triage) {
		if len(items) >= count {
			break
		}
		if selected[rec.ID] {
			continue
		}
		items = append(items, workItemFromRecommendation(rec))
		selected[rec.ID] = true
	}
	return items
}

// generateWorkPrompt creates a prompt for an agent to work on a bead.
func generateWorkPrompt(item workItem) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("Work on bead %s: %s\n\n", item.ID, item.Title))
	sb.WriteString("Use `br show " + item.ID + "` to see full details.\n")
	sb.WriteString("This bead has been marked as in_progress.\n")

	if len(item.Reasons) > 0 {
		sb.WriteString("\nContext:\n")
		for _, reason := range item.Reasons {
			sb.WriteString("- " + reason + "\n")
		}
	}

	sb.WriteString("\nWhen done, close it with: `br close " + item.ID + " --reason \"Completed\"`")

	return sb.String()
}
