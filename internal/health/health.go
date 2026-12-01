// Package health provides agent health checking and status detection.
package health

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// Status represents the overall health status of an agent
type Status string

const (
	StatusOK      Status = "ok"      // Agent is healthy and working
	StatusWarning Status = "warning" // Agent may have issues (stale, near rate limit)
	StatusError   Status = "error"   // Agent has errors (crashed, rate limited)
	StatusUnknown Status = "unknown" // Cannot determine status
)

// ActivityLevel represents how active the agent is
type ActivityLevel string

const (
	ActivityActive  ActivityLevel = "active"  // Content changed recently (< 30s)
	ActivityIdle    ActivityLevel = "idle"    // No change, but process running (prompt visible)
	ActivityStale   ActivityLevel = "stale"   // No change for extended period (> 5m)
	ActivityUnknown ActivityLevel = "unknown" // Cannot determine
)

// ProcessStatus represents the process state
type ProcessStatus string

const (
	ProcessRunning ProcessStatus = "running" // Process is alive
	ProcessExited  ProcessStatus = "exited"  // Process has exited
	ProcessUnknown ProcessStatus = "unknown" // Cannot determine
)

// Issue represents a detected problem
type Issue struct {
	Type    string `json:"type"`    // error_type identifier
	Message string `json:"message"` // Human-readable description
}

// ProgressStage represents what phase of work an agent is in
type ProgressStage string

const (
	StageStarting  ProgressStage = "starting"  // Agent beginning work
	StageWorking   ProgressStage = "working"   // Agent actively working
	StageFinishing ProgressStage = "finishing" // Agent wrapping up
	StageStuck     ProgressStage = "stuck"     // Agent blocked or erroring
	StageIdle      ProgressStage = "idle"      // Agent waiting for input
	StageUnknown   ProgressStage = "unknown"   // Cannot determine
)

// Progress represents the detected work progress of an agent
type Progress struct {
	Stage          ProgressStage `json:"stage"`             // Current progress stage
	Confidence     float64       `json:"confidence"`        // 0.0-1.0 confidence in detection
	Indicators     []string      `json:"indicators"`        // What patterns were detected
	TimeInStageSec int           `json:"time_in_stage_sec"` // Seconds in current stage
	StageChangedAt *time.Time    `json:"stage_changed_at"`  // When stage last changed
}

// AgentHealth contains health information for a single agent
type AgentHealth struct {
	Pane                  int                         `json:"pane"`                     // Pane index
	PaneID                string                      `json:"pane_id"`                  // Full pane ID
	AgentType             string                      `json:"agent_type"`               // claude, codex, gemini, user, unknown
	Status                Status                      `json:"status"`                   // Overall health status
	ProcessStatus         ProcessStatus               `json:"process_status"`           // Process running state
	Activity              ActivityLevel               `json:"activity"`                 // Activity level
	LastActivity          *time.Time                  `json:"last_activity"`            // Last activity timestamp
	IdleSeconds           int                         `json:"idle_seconds"`             // Seconds since last activity
	Issues                []Issue                     `json:"issues"`                   // Detected issues
	RateLimited           bool                        `json:"rate_limited"`             // True if agent hit rate limit
	WaitSeconds           int                         `json:"wait_seconds"`             // Suggested wait time (if rate limited)
	Progress              *Progress                   `json:"progress"`                 // Detected work progress
	ShellPID              int                         `json:"shell_pid"`                // Shell PID from tmux pane
	PaneDead              bool                        `json:"pane_dead,omitempty"`      // pane_dead: the pane's process exited (remain-on-exit); ShellPID is stale and may name an unrelated process
	UptimeSeconds         int                         `json:"uptime_seconds,omitempty"` // Age of the pane's shell incarnation (set by ntm health; absent when unreadable)
	ObservedState         status.AgentState           `json:"observed_state"`
	LastKnownState        status.AgentState           `json:"last_known_state,omitempty"`
	ObservationFreshness  status.ObservationFreshness `json:"observation_freshness"`
	ObservationConfidence float64                     `json:"observation_confidence"`
	SafeToDispatch        bool                        `json:"safe_to_dispatch"`
}

// SessionHealth contains health information for an entire session
type SessionHealth struct {
	Session             string                      `json:"session"`        // Session name
	CheckedAt           time.Time                   `json:"checked_at"`     // When check was performed
	Agents              []AgentHealth               `json:"agents"`         // Per-agent health
	Summary             HealthSummary               `json:"summary"`        // Aggregate summary
	OverallStatus       Status                      `json:"overall_status"` // Worst status among all agents
	ObservationComplete bool                        `json:"observation_complete"`
	ObservationFailures []status.ObservationFailure `json:"observation_failures"`
}

// HealthSummary provides aggregate statistics
type HealthSummary struct {
	Total   int `json:"total"`   // Total agents
	Healthy int `json:"healthy"` // Agents with OK status
	Warning int `json:"warning"` // Agents with warning status
	Error   int `json:"error"`   // Agents with error status
	Unknown int `json:"unknown"` // Agents with unknown status
}

const (
	// Keep detection windows small so stale historical messages don't dominate
	// health classification once an agent has recovered and is back at prompt.
	rateLimitLookbackLines     = 20
	rateLimitContextLines      = 50
	errorLookbackLines         = 20
	criticalErrorLookbackLines = 50
	processExitLookbackLines   = 12
	// blockingPromptLookbackLines bounds the live-tail window scanned for
	// modal first-run dialogs (e.g. Antigravity's workspace-trust prompt).
	// The window is deliberately small: a dialog that has scrolled up into
	// history was answered, only a dialog still sitting at the bottom of the
	// pane is actually blocking it.
	blockingPromptLookbackLines = 25
)

// CheckSession performs health checks on all agents in a session
func CheckSession(ctx context.Context, session string) (*SessionHealth, error) {
	observation, err := status.NewSessionObserver(status.NewDetector()).Observe(ctx, session)
	if err != nil {
		if isSessionMissing(err) {
			return nil, &SessionNotFoundError{Session: session}
		}
		return nil, err
	}

	health := &SessionHealth{
		Session:             session,
		CheckedAt:           observation.ObservedAt,
		Agents:              make([]AgentHealth, 0, len(observation.Panes)),
		Summary:             HealthSummary{},
		OverallStatus:       StatusOK,
		ObservationComplete: observation.Complete,
		ObservationFailures: append([]status.ObservationFailure{}, observation.Failures...),
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8) // Limit concurrent tmux checks to 8

	for _, paneObservation := range observation.Panes {
		wg.Add(1)
		go func(paneObservation status.PaneObservation) {
			defer wg.Done()

			select {
			case sem <- struct{}{}: // Acquire token
			case <-ctx.Done():
				return
			}

			// Ensure token is released even if checkAgent panics
			defer func() { <-sem }()

			agentHealth := checkAgentObservation(paneObservation)

			mu.Lock()
			defer mu.Unlock()

			health.Agents = append(health.Agents, agentHealth)

			// Update summary
			health.Summary.Total++
			switch agentHealth.Status {
			case StatusOK:
				health.Summary.Healthy++
			case StatusWarning:
				health.Summary.Warning++
			case StatusError:
				health.Summary.Error++
			default:
				health.Summary.Unknown++
			}

			// Update overall status (worst wins)
			if statusSeverity(agentHealth.Status) > statusSeverity(health.OverallStatus) {
				health.OverallStatus = agentHealth.Status
			}
		}(paneObservation)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// bd-brr6h: parallel checkAgent goroutines append to health.Agents
	// in completion order, not source order. Sort by (Pane, PaneID) so
	// two CheckSession calls against the same pane set produce byte-
	// stable JSON output downstream — sibling of bd-c9wr1.
	sort.SliceStable(health.Agents, func(i, j int) bool {
		if health.Agents[i].Pane != health.Agents[j].Pane {
			return health.Agents[i].Pane < health.Agents[j].Pane
		}
		return health.Agents[i].PaneID < health.Agents[j].PaneID
	})

	return health, nil
}

func isSessionMissing(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "can't find session") ||
		strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "no sessions")
}

func checkAgentObservation(observation status.PaneObservation) AgentHealth {
	pa := tmux.PaneActivity{
		Pane:         observation.Metadata,
		LastActivity: observation.Current.Status.LastActive,
	}
	agent := newAgentHealth(pa)
	agent.ObservedState = observation.Current.Status.State
	agent.ObservationFreshness = observation.Current.Freshness
	agent.ObservationConfidence = observation.Current.Confidence
	agent.SafeToDispatch = observation.SafeToDispatch()
	if observation.LastKnown != nil {
		agent.LastKnownState = observation.LastKnown.Status.State
	}
	if observation.Current.Freshness != status.FreshnessFresh {
		return agent
	}
	return analyzeAgentHealth(agent, pa, observation.RawOutput)
}

func newAgentHealth(pa tmux.PaneActivity) AgentHealth {
	agent := AgentHealth{
		Pane:          pa.Pane.Index,
		PaneID:        pa.Pane.ID,
		AgentType:     string(pa.Pane.Type),
		Status:        StatusUnknown,
		ProcessStatus: ProcessUnknown,
		Activity:      ActivityUnknown,
		Issues:        []Issue{},
		ShellPID:      pa.Pane.PID,
		PaneDead:      pa.Pane.Dead,
	}

	// Set last activity
	if !pa.LastActivity.IsZero() {
		agent.LastActivity = &pa.LastActivity
		agent.IdleSeconds = int(time.Since(pa.LastActivity).Seconds())
	}
	return agent
}

func analyzeAgentHealth(agent AgentHealth, pa tmux.PaneActivity, output string) AgentHealth {
	// Check for rate limit and parse wait time (preferred authoritative source)
	detection := detectRateLimit(output, string(pa.Pane.Type), pa.Pane.Width)
	if detection.RateLimited {
		agent.Issues = append(agent.Issues, Issue{Type: "rate_limit", Message: "Rate limit detected"})
		agent.RateLimited = true
		agent.WaitSeconds = detection.WaitSeconds
	}

	// Check for other error patterns (skipping rate limit since we already checked)
	otherIssues := detectErrorsForAgent(output, string(pa.Pane.Type))
	for _, issue := range otherIssues {
		if issue.Type != "rate_limit" {
			agent.Issues = append(agent.Issues, issue)
		}
	}

	// Check for modal blocking prompts (e.g. the Antigravity workspace-trust
	// dialog). A pane parked on one of these is alive and looks "OK" by every
	// other signal, but it is waiting on a keystroke and will never accept
	// work — the worst failure mode for an unattended swarm (GH#230).
	if issue, ok := detectBlockingPrompt(output, string(pa.Pane.Type)); ok {
		agent.Issues = append(agent.Issues, issue)
	}

	// Generic interactive-gate screens (bd-jf22c): trust dialogs, auth/login
	// gates, and first-run onboarding choices that are not covered by the
	// exact agent-type-gated signatures above. Skip when the specific
	// signature already flagged the same dialog so the pane is not reported
	// twice for one screen.
	if !hasIssueType(agent.Issues, "trust_prompt") {
		if issue, ok := detectInteractiveGateIssue(output, string(pa.Pane.Type), pa.Pane.Width); ok {
			agent.Issues = append(agent.Issues, issue)
		}
	}

	// Determine activity level
	agent.Activity = detectActivity(output, pa.LastActivity, string(pa.Pane.Type))

	// Determine process status using PID-based check (preferred) with text
	// fallback. A dead agent pane (held open by remain-on-exit) has exited
	// whatever its stale #{pane_pid} names now: that PID may already belong to
	// an unrelated process.
	if pa.Pane.Dead && paneRunsAgent(string(pa.Pane.Type)) {
		agent.ProcessStatus = ProcessExited
	} else {
		agent.ProcessStatus = detectProcessStatusForAgent(output, pa.Pane.Command, pa.Pane.PID, string(pa.Pane.Type))
	}

	// Detect work progress
	agent.Progress = detectProgress(output, agent.Activity, agent.Issues)

	// Calculate overall status
	agent.Status = calculateStatus(agent)

	return agent
}

func detectRateLimit(output string, agentType string, paneWidth int) ratelimit.RateLimitDetection {
	// Select evidence before truncating the capture: a completed tool cell
	// may begin above the lookback window and own every apparent error in it.
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeAntigravity {
		output = agent.AntigravityRateLimitOutput(output, paneWidth)
	}
	recentOutput := util.GetLastNLines(output, rateLimitLookbackLines)
	detection := ratelimit.DetectRateLimitForAgent(recentOutput, agentType)
	if detection.RateLimited || !hasRateLimitChatter(recentOutput) {
		return detection
	}

	contextOutput := util.GetLastNLines(output, rateLimitContextLines)
	contextDetection := ratelimit.DetectRateLimitForAgent(contextOutput, agentType)
	if contextDetection.RateLimited {
		return contextDetection
	}
	return detection
}

// detectErrors scans output for error patterns
func detectErrors(output string) []Issue {
	var issues []Issue
	output = util.GetLastNLines(output, errorLookbackLines)
	errorTypes := status.DetectAllErrorsInOutput(output)

	for _, et := range errorTypes {
		issue, ok := issueForErrorType(et)
		if !ok {
			continue
		}
		issues = append(issues, issue)
	}

	return issues
}

func detectErrorsForAgent(output string, agentType string) []Issue {
	postPrompt, hasPrompt := outputAfterMostRecentPrompt(output, agentType)
	scanOutput := output
	if hasPrompt {
		// Any prompt anywhere in the buffer marks recovery — only scan
		// what came AFTER it. Crashes prior to that prompt have been
		// recovered, even if the agent has since produced new output
		// that pushes the prompt out of the trailing-3-line window.
		scanOutput = postPrompt
	}

	issues := detectErrors(scanOutput)
	if agentType == "" || hasPrompt {
		return issues
	}

	// No prompt seen anywhere in the buffer → the agent never recovered.
	// Escalate the crash window so a panic that scrolled past the normal
	// 20-line lookback (e.g. compilation noise) is still reported.
	criticalOutput := util.GetLastNLines(output, criticalErrorLookbackLines)
	for _, et := range status.DetectAllErrorsInOutput(criticalOutput) {
		if et != status.ErrorCrash || hasIssueType(issues, "crash") {
			continue
		}
		issue, ok := issueForErrorType(et)
		if ok {
			issues = append(issues, issue)
		}
	}

	return issues
}

// blockingPromptSignature describes a modal, keystroke-gated dialog that
// parks an otherwise-healthy pane forever. Each marker must appear in the
// pane's live tail (last blockingPromptLookbackLines lines) for the signature
// to match, which keeps stale scrollback from re-flagging an answered dialog.
type blockingPromptSignature struct {
	agentType agent.AgentType // canonical agent type the dialog belongs to
	issueType string          // Issue.Type identifier
	message   string          // human-readable Issue.Message
	markers   []string        // all must be present in the live tail
}

// blockingPromptSignatures lists known first-run modal dialogs, keyed by the
// agent CLI that renders them. The Antigravity workspace-trust dialog is the
// canonical case (GH#230): `--dangerously-skip-permissions` auto-approves
// tool calls but does NOT suppress this dialog, which gates the whole session
// before any tool call happens.
var blockingPromptSignatures = []blockingPromptSignature{
	{
		agentType: agent.AgentTypeAntigravity,
		issueType: "trust_prompt",
		message:   "Blocked on workspace-trust prompt (needs a keystroke; pane will never accept work)",
		markers: []string{
			"Do you trust the contents of this project?",
			"Yes, I trust this folder",
		},
	},
}

// detectBlockingPrompt reports whether the pane's live tail shows a known
// modal blocking dialog for this agent type. Matching is agent-type-gated so
// a Claude pane that merely *prints* the Antigravity dialog text (e.g. while
// editing this file) is not flagged.
func detectBlockingPrompt(output, agentType string) (Issue, bool) {
	canonical := agent.AgentType(agentType).Canonical()
	tail := status.StripANSI(util.GetLastNLines(output, blockingPromptLookbackLines))
	for _, sig := range blockingPromptSignatures {
		if sig.agentType != canonical {
			continue
		}
		matched := true
		for _, marker := range sig.markers {
			if !strings.Contains(tail, marker) {
				matched = false
				break
			}
		}
		if matched {
			return Issue{Type: sig.issueType, Message: sig.message}, true
		}
	}
	return Issue{}, false
}

// detectInteractiveGateIssue is the generic sibling of detectBlockingPrompt
// (bd-jf22c): it recognizes the family of modal gate screens — trust dialogs,
// auth/login gates, onboarding choices — via the shared
// agent.DetectInteractiveGate detector. Only real agent panes are
// checked: a user shell that greps this repo (or an agent transcript pasted
// into a plain pane) legitimately prints these phrases. The detector itself
// scans only the live tail and vetoes matches while working chrome is
// visible; the residual risk (an idle agent quoting a gate phrase in its
// final lines) is documented on DetectInteractiveGate.
func detectInteractiveGateIssue(output, agentType string, paneWidth int) (Issue, bool) {
	trimmed := strings.TrimSpace(agentType)
	canonical := agent.AgentType(trimmed).Canonical()
	if trimmed == "" || canonical == agent.AgentTypeUser || canonical == agent.AgentTypeUnknown {
		return Issue{}, false
	}
	gate, ok := agent.DetectInteractiveGate(output, paneWidth)
	if !ok {
		return Issue{}, false
	}
	return Issue{
		Type:    "interactive_gate",
		Message: "Blocked on interactive gate screen (" + strconv.Quote(gate) + "); needs a keystroke before the pane can accept work",
	}, true
}

// promptScanLineBudget caps how many tail lines outputAfterMostRecentPrompt
// will scan when looking for a recovery prompt. A typical tmux capture is a
// few hundred lines; 1024 covers realistic scrollback without making
// per-pane health checks expensive on giant buffers.
const promptScanLineBudget = 1024

// outputAfterMostRecentPrompt returns the slice of output that follows the
// last prompt line in the buffer, plus a flag indicating whether such a
// prompt was found. The scan is bounded to the last promptScanLineBudget
// non-empty lines so a panic-and-recover-and-resume buffer of any practical
// size still detects the recovery marker. Returns (output, false) when
// agentType is empty or no prompt is found.
func outputAfterMostRecentPrompt(output string, agentType string) (string, bool) {
	if agentType == "" {
		return output, false
	}
	lines := strings.Split(status.StripANSI(output), "\n")
	linesChecked := 0
	for i := len(lines) - 1; i >= 0 && linesChecked < promptScanLineBudget; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		linesChecked++
		if status.IsPromptLine(line, agentType) {
			return strings.Join(lines[i+1:], "\n"), true
		}
	}
	return output, false
}

func issueForErrorType(et status.ErrorType) (Issue, bool) {
	switch et {
	case status.ErrorRateLimit:
		return Issue{Type: "rate_limit", Message: "Rate limit detected"}, true
	case status.ErrorCrash:
		return Issue{Type: "crash", Message: "Agent crashed"}, true
	case status.ErrorAuth:
		return Issue{Type: "auth_error", Message: "Authentication error"}, true
	case status.ErrorConnection:
		return Issue{Type: "network_error", Message: "Network error"}, true
	case status.ErrorGeneric:
		return Issue{Type: "error", Message: "Error detected"}, true
	default:
		return Issue{}, false
	}
}

func hasIssueType(issues []Issue, issueType string) bool {
	for _, issue := range issues {
		if issue.Type == issueType {
			return true
		}
	}
	return false
}

// hasRateLimitChatter is the cheap pre-filter that gates the
// detectRateLimit second-chance scan over the larger 50-line context
// window. The keyword list intentionally covers (a) generic
// throttling phrases and (b) the explicit phrasings used by the major
// agent CLIs (claude/cc, codex/cod, gemini/gmi) so we don't miss a
// rate-limit signal that scrolled out of the trailing 20 lines.
//
// New markers should follow the existing form (lowercased, substring
// safe, agent-CLI agnostic). Avoid adding terms so generic they
// match arbitrary chatter (e.g. "wait" alone).
func hasRateLimitChatter(output string) bool {
	cleaned := strings.ToLower(status.StripANSI(output))
	for _, marker := range []string{
		"retry",
		"try again",
		"cooldown",
		"throttl",
		"rate limit",
		"rate exceeded",
		"quota",
		"too many requests",
		"resource exhausted",
	} {
		if strings.Contains(cleaned, marker) {
			return true
		}
	}
	return false
}

// hasRateLimitIssue checks if any issue indicates a rate limit
func hasRateLimitIssue(issues []Issue) bool {
	for _, issue := range issues {
		if issue.Type == "rate_limit" {
			return true
		}
	}
	return false
}

// progressPatterns define indicators for each progress stage
var progressPatterns = map[ProgressStage][]struct {
	Pattern   *regexp.Regexp
	Indicator string
	Weight    float64 // How much this contributes to confidence
}{
	StageStarting: {
		{regexp.MustCompile(`(?i)^(Let me|I'll|I will|Starting|Beginning)`), "planning_phrase", 0.3},
		{regexp.MustCompile(`(?i)(read|reading|search|searching|looking|exploring)`), "exploration", 0.2},
		{regexp.MustCompile(`(?i)(understand|analyzing|reviewing|checking)`), "analysis", 0.2},
		{regexp.MustCompile(`(?i)(plan|approach|strategy)`), "planning", 0.3},
	},
	StageWorking: {
		{regexp.MustCompile(`(?i)(edit|editing|writing|creating|implementing)`), "file_edits", 0.4},
		{regexp.MustCompile("```"), "code_blocks", 0.3},
		{regexp.MustCompile(`(?i)(running|testing|building|compiling)`), "execution", 0.3},
		{regexp.MustCompile(`(?i)(adding|removing|changing|updating|modifying)`), "modifications", 0.3},
		{regexp.MustCompile(`(?i)(function|class|struct|type|const|var)`), "code_content", 0.2},
	},
	StageFinishing: {
		{regexp.MustCompile(`(?i)(done|complete|finished|completed|success)`), "completion_phrase", 0.4},
		{regexp.MustCompile(`(?i)(summary|in summary|to summarize)`), "summary", 0.3},
		{regexp.MustCompile(`(?i)(commit|committed|push|pushed)`), "git_actions", 0.4},
		{regexp.MustCompile(`(?i)(all tests pass|tests passed|build succeeded)`), "success_report", 0.4},
		{regexp.MustCompile(`(?i)(ready for|you can now|feel free to)`), "handoff", 0.3},
	},
	StageStuck: {
		{regexp.MustCompile(`(?i)(error|failed|cannot|unable|problem)`), "error_phrase", 0.4},
		{regexp.MustCompile(`(?i)(help|question|clarify|unclear|confused)`), "needs_help", 0.3},
		{regexp.MustCompile(`(?i)(stuck|blocked|waiting|need more)`), "blocked_phrase", 0.4},
		{regexp.MustCompile(`(?i)(retry|retrying|trying again)`), "retry_attempt", 0.3},
		{regexp.MustCompile(`(?i)\?$`), "question_mark", 0.2},
	},
}

// detectProgress analyzes pane output to determine work progress stage
func detectProgress(output string, activity ActivityLevel, issues []Issue) *Progress {
	progress := &Progress{
		Stage:      StageUnknown,
		Confidence: 0.0,
		Indicators: []string{},
	}

	// If agent is idle at prompt, it's in idle stage
	if activity == ActivityIdle {
		progress.Stage = StageIdle
		progress.Confidence = 0.9
		progress.Indicators = []string{"idle_prompt"}
		return progress
	}

	// Check for stuck indicators first (errors, rate limits)
	if hasRateLimitIssue(issues) || hasErrorIssue(issues) {
		progress.Stage = StageStuck
		progress.Confidence = 0.8
		progress.Indicators = []string{"error_detected"}
		return progress
	}

	// Score each stage based on pattern matches
	stageScores := make(map[ProgressStage]float64)
	stageIndicators := make(map[ProgressStage][]string)

	// Only analyze the last portion of output (most recent context)
	recentOutput := util.SafeSliceFromEnd(output, 2000)

	for stage, patterns := range progressPatterns {
		for _, p := range patterns {
			if p.Pattern.MatchString(recentOutput) {
				stageScores[stage] += p.Weight
				stageIndicators[stage] = append(stageIndicators[stage], p.Indicator)
			}
		}
	}

	// Find stage with highest score using deterministic stage order on ties.
	bestStage := StageUnknown
	bestScore := 0.0

	for _, stage := range []ProgressStage{StageStarting, StageWorking, StageFinishing, StageStuck} {
		score := stageScores[stage]
		if score > bestScore {
			bestScore = score
			bestStage = stage
		}
	}

	// Set progress based on best match
	if bestScore > 0.2 { // Minimum threshold for detection
		progress.Stage = bestStage
		progress.Confidence = normalizeConfidence(bestScore)
		progress.Indicators = dedupeIndicators(stageIndicators[bestStage])
	}

	return progress
}

// hasErrorIssue checks if any issue indicates an error (crash, auth, network)
func hasErrorIssue(issues []Issue) bool {
	for _, issue := range issues {
		if issue.Type == "crash" || issue.Type == "auth_error" || issue.Type == "network_error" || issue.Type == "interactive_gate" || issue.Type == "trust_prompt" {
			return true
		}
	}
	return false
}

// normalizeConfidence converts raw score to 0.0-1.0 range
func normalizeConfidence(score float64) float64 {
	// Scores above 1.0 get capped, lower scores are proportional
	if score >= 1.0 {
		return 0.95
	}
	if score >= 0.7 {
		return 0.85
	}
	if score >= 0.5 {
		return 0.75
	}
	if score >= 0.3 {
		return 0.60
	}
	return 0.50
}

// dedupeIndicators removes duplicate indicators
func dedupeIndicators(indicators []string) []string {
	seen := make(map[string]bool)
	result := []string{}
	for _, ind := range indicators {
		if !seen[ind] {
			seen[ind] = true
			result = append(result, ind)
		}
	}
	return result
}

// detectActivity determines the activity level of an agent
func detectActivity(output string, lastActivity time.Time, agentType string) ActivityLevel {
	// Check last activity timestamp
	// If lastActivity is zero (not set), we can't determine idle time reliably
	var idleTime time.Duration
	if lastActivity.IsZero() {
		// No activity timestamp available - will rely on prompt detection
		idleTime = 0
	} else {
		idleTime = time.Since(lastActivity)
	}

	// Check for idle prompt using status package
	hasIdlePrompt := status.DetectIdleFromOutput(output, agentType)

	// Determine activity level
	// If we don't have reliable timing (idleTime == 0 from zero lastActivity),
	// use prompt detection as the primary signal
	if hasIdlePrompt {
		return ActivityIdle
	}

	if idleTime == 0 {
		return ActivityUnknown
	}

	if idleTime < 5*time.Minute {
		return ActivityActive
	}
	// Stale if > 5 minutes with no activity
	return ActivityStale
}

// paneRunsAgent reports whether a pane is expected to have an agent process
// running under its shell. A user or unrecognized pane is not, so its shell
// having no children is normal rather than evidence of a crash. An empty
// agentType means "caller did not say", which the PID-based path historically
// treated as an agent pane; keep that so detectProcessStatus is unchanged.
func paneRunsAgent(agentType string) bool {
	switch agent.AgentType(strings.TrimSpace(agentType)).Canonical() {
	case agent.AgentTypeUser, agent.AgentTypeUnknown:
		return strings.TrimSpace(agentType) == ""
	default:
		return true
	}
}

func detectProcessStatusForAgent(output string, command string, shellPID int, agentType string) ProcessStatus {
	// Primary: PID-based liveness check (reliable, no false positives).
	//
	// This only holds for a pane that is supposed to be running an agent. A user
	// or plain-shell pane sitting at a prompt legitimately has zero children, so
	// treating "no live child" as an exited process reported every session's user
	// pane as a crashed process and turned the whole session's health red.
	// calculateStatus checks ProcessExited before activity, so there was no later
	// chance to recover.
	//
	// The pane's root process is either the shell the agent was typed into
	// (a living agent is a living child) or, for a pane created with the agent
	// as its own command, the agent itself; tmux.PaneAgentAlive covers both
	// (ntm#359).
	if shellPID > 0 && paneRunsAgent(agentType) {
		if tmux.PaneAgentAlive(shellPID) {
			return ProcessRunning
		}
		// No living agent: the shell has no child, or the root process is gone.
		return ProcessExited
	}

	// If the pane is clearly at prompt for this agent type, treat as running.
	// This prevents stale text like "connection closed" from forcing exited.
	if status.DetectIdleFromOutput(output, agentType) {
		return ProcessRunning
	}

	// Fallback: text-based detection when PID is unavailable.
	exitPatterns := []string{
		"exit status", "exited with", "process exited",
		"connection closed", "session ended",
	}

	outputLower := strings.ToLower(util.GetLastNLines(output, processExitLookbackLines))
	for _, pattern := range exitPatterns {
		if strings.Contains(outputLower, pattern) {
			return ProcessExited
		}
	}

	// If command is empty or shell-like, assume running
	if command == "" || strings.Contains(command, "bash") || strings.Contains(command, "zsh") || strings.Contains(command, "sh") {
		return ProcessRunning
	}

	// Default to running if no exit indicators
	return ProcessRunning
}

// calculateStatus determines overall status from all factors
func calculateStatus(agent AgentHealth) Status {
	// Error status if any critical issues. trust_prompt / interactive_gate are
	// critical: the pane is parked on a modal dialog and will never do work
	// until a human (or an explicit policy) answers it (GH#230, bd-jf22c).
	for _, issue := range agent.Issues {
		if issue.Type == "crash" || issue.Type == "auth_error" || issue.Type == "trust_prompt" || issue.Type == "interactive_gate" {
			return StatusError
		}
	}

	// Error if process exited
	if agent.ProcessStatus == ProcessExited {
		return StatusError
	}

	// Warning if rate limited
	for _, issue := range agent.Issues {
		if issue.Type == "rate_limit" || issue.Type == "network_error" {
			return StatusWarning
		}
	}

	// Warning if stale
	if agent.Activity == ActivityStale {
		return StatusWarning
	}

	// OK if we got here
	if agent.ProcessStatus == ProcessRunning || agent.Activity == ActivityActive || agent.Activity == ActivityIdle {
		return StatusOK
	}

	return StatusUnknown
}

// statusSeverity returns numeric severity for status comparison.
// Higher values indicate worse status.
func statusSeverity(s Status) int {
	switch s {
	case StatusOK:
		return 0
	case StatusUnknown:
		return 1
	case StatusWarning:
		return 2
	case StatusError:
		return 3
	default:
		return 1 // unknown defaults to between OK and Warning
	}
}

// SessionNotFoundError is returned when session doesn't exist
type SessionNotFoundError struct {
	Session string
}

func (e *SessionNotFoundError) Error() string {
	return "session '" + e.Session + "' not found"
}
