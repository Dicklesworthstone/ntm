// Package robot provides machine-readable output for AI agents.
// health.go contains the --robot-health flag implementation.
package robot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/errsig"
	ntmevents "github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// HealthOutput provides a focused project health summary for AI agents
type HealthOutput struct {
	RobotResponse
	CheckedAt time.Time `json:"checked_at"`

	// System-level health
	System SystemHealthInfo `json:"system"`

	// Agent/session health matrix
	Sessions map[string]SessionHealthInfo `json:"sessions"`

	// Alerts for detected issues
	Alerts []string `json:"alerts"`

	// Project/beads health (existing functionality)
	BvAvailable       bool                  `json:"bv_available"`
	BdAvailable       bool                  `json:"bd_available"`
	Error             string                `json:"error,omitempty"`
	DriftStatus       string                `json:"drift_status,omitempty"`
	DriftMessage      string                `json:"drift_message,omitempty"`
	TopBottlenecks    []bv.NodeScore        `json:"top_bottlenecks,omitempty"`
	TopKeystones      []bv.NodeScore        `json:"top_keystones,omitempty"`
	ReadyCount        int                   `json:"ready_count"`
	InProgressCount   int                   `json:"in_progress_count"`
	BlockedCount      int                   `json:"blocked_count"`
	NextRecommended   []RecommendedAction   `json:"next_recommended,omitempty"`
	DependencyContext *bv.DependencyContext `json:"dependency_context,omitempty"`
}

// SystemHealthInfo contains system-level health metrics
type SystemHealthInfo struct {
	TmuxOK     bool    `json:"tmux_ok"`
	DiskFreeGB float64 `json:"disk_free_gb"`
	LoadAvg    float64 `json:"load_avg"`
}

// SessionHealthInfo contains health info for a single session
type SessionHealthInfo struct {
	Healthy bool                       `json:"healthy"`
	Agents  map[string]AgentHealthInfo `json:"agents"`
}

// AgentHealthInfo contains health metrics for a single agent
type AgentHealthInfo struct {
	Responsive      bool   `json:"responsive"`
	OutputRate      string `json:"output_rate"` // "high", "medium", "low", "none"
	LastActivitySec int    `json:"last_activity_sec"`
	Issue           string `json:"issue,omitempty"`
}

// RecommendedAction is a simplified priority recommendation
type RecommendedAction struct {
	IssueID  string `json:"issue_id"`
	Title    string `json:"title"`
	Reason   string `json:"reason"`
	Priority int    `json:"priority"`
}

// noOutputThreshold is the time in seconds after which an agent is considered unresponsive
const noOutputThreshold = 300 // 5 minutes

// GetHealth collects a focused project health summary for AI agents.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetHealth() (*HealthOutput, error) {
	return GetHealthContextForProject(context.Background(), "")
}

// GetHealthContextForProject collects a focused health summary scoped to projectDir.
// When projectDir is empty, checks fall back to the current working directory.
func GetHealthContextForProject(ctx context.Context, projectDir string) (*HealthOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	projectDir = strings.TrimSpace(projectDir)

	output := &HealthOutput{
		RobotResponse: NewRobotResponse(true),
		CheckedAt:     time.Now().UTC(),
		BvAvailable:   bv.IsInstalled(),
		BdAvailable:   bv.IsBdInstalled(),
		Sessions:      make(map[string]SessionHealthInfo),
		Alerts:        []string{},
	}

	// Get system health
	output.System = getSystemHealthContext(ctx, projectDir)

	// Get agent/session health matrix
	populateAgentHealth(output)

	// Get drift status
	drift := bv.CheckDrift(projectDir)
	output.DriftStatus = drift.Status.String()
	output.DriftMessage = drift.Message

	// Get top bottlenecks (limit to 5)
	bottlenecks, err := bv.GetTopBottlenecks(projectDir, 5)
	if err == nil {
		output.TopBottlenecks = bottlenecks
	}

	// Get insights for keystones
	insights, err := bv.GetInsights(projectDir)
	if err == nil && insights != nil {
		keystones := insights.Keystones
		if len(keystones) > 5 {
			keystones = keystones[:5]
		}
		output.TopKeystones = keystones
	}

	// Get priority recommendations
	recommendations, err := bv.GetNextActions(projectDir, 5)
	if err == nil {
		for _, rec := range recommendations {
			var reason string
			if len(rec.Reasoning) > 0 {
				reason = rec.Reasoning[0]
			}
			output.NextRecommended = append(output.NextRecommended, RecommendedAction{
				IssueID:  rec.IssueID,
				Title:    rec.Title,
				Reason:   reason,
				Priority: rec.SuggestedPriority,
			})
		}
	}

	// Get dependency context (includes ready/in-progress/blocked counts)
	depCtx, err := bv.GetDependencyContext(projectDir, 5)
	if err == nil {
		output.DependencyContext = depCtx
		output.ReadyCount = depCtx.ReadyCount
		output.BlockedCount = depCtx.BlockedCount
		output.InProgressCount = len(depCtx.InProgressTasks)
	}

	return output, nil
}

// PrintHealth outputs a focused project health summary for AI consumption.
// This is a thin wrapper around GetHealth() for CLI output.
func PrintHealth() error {
	output, err := GetHealth()
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot health failed")
}

// getSystemHealthContext returns system-level health metrics for dir.
func getSystemHealthContext(ctx context.Context, dir string) SystemHealthInfo {
	info := SystemHealthInfo{
		TmuxOK: tmux.IsInstalled(),
	}

	// Get disk free space (platform-specific)
	info.DiskFreeGB = getDiskFreeGBContext(ctx, dir)

	// Get load average (platform-specific)
	info.LoadAvg = getLoadAverageContext(ctx)

	return info
}

// getDiskFreeGBContext returns the free disk space in GB for dir (or "." when empty).
func getDiskFreeGBContext(ctx context.Context, dir string) float64 {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	switch runtime.GOOS {
	case "darwin", "linux":
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// Use df command
		cmd := exec.CommandContext(probeCtx, "df", "-k", dir)
		out, err := cmd.Output()
		if err != nil {
			return -1
		}
		lines := strings.Split(string(out), "\n")
		if len(lines) < 2 {
			return -1
		}
		// Parse the second line (data line)
		fields := strings.Fields(lines[1])
		if len(fields) < 4 {
			return -1
		}
		// Field 3 is available space in KB
		availKB, err := strconv.ParseFloat(fields[3], 64)
		if err != nil {
			return -1
		}
		return availKB / (1024 * 1024) // Convert KB to GB
	default:
		return -1
	}
}

// getLoadAverageContext returns the 1-minute load average
func getLoadAverageContext(ctx context.Context) float64 {
	switch runtime.GOOS {
	case "darwin", "linux":
		// Use sysctl on macOS, /proc/loadavg on Linux
		if runtime.GOOS == "darwin" {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(probeCtx, "sysctl", "-n", "vm.loadavg")
			out, err := cmd.Output()
			if err != nil {
				return -1
			}
			// Output format: "{ 1.23 2.34 3.45 }"
			s := strings.TrimSpace(string(out))
			s = strings.TrimPrefix(s, "{ ")
			s = strings.TrimSuffix(s, " }")
			fields := strings.Fields(s)
			if len(fields) < 1 {
				return -1
			}
			load, err := strconv.ParseFloat(fields[0], 64)
			if err != nil {
				return -1
			}
			return load
		}
		// Linux: read from /proc/loadavg
		out, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return -1
		}
		fields := strings.Fields(string(out))
		if len(fields) < 1 {
			return -1
		}
		load, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return -1
		}
		return load
	default:
		return -1
	}
}

// populateAgentHealth fills in the agent health matrix for all sessions
func populateAgentHealth(output *HealthOutput) {
	if !output.System.TmuxOK {
		output.Alerts = append(output.Alerts, "tmux not available")
		return
	}

	sessions, err := tmux.ListSessions()
	if err != nil {
		output.Alerts = append(output.Alerts, fmt.Sprintf("failed to list sessions: %v", err))
		return
	}

	for _, sess := range sessions {
		sessHealth := SessionHealthInfo{
			Healthy: true,
			Agents:  make(map[string]AgentHealthInfo),
		}

		panes, err := tmux.GetPanes(sess.Name)
		if err != nil {
			output.Alerts = append(output.Alerts, fmt.Sprintf("%s: failed to get panes: %v", sess.Name, err))
			sessHealth.Healthy = false
			output.Sessions[sess.Name] = sessHealth
			continue
		}

		// Pane.Index is only unique within a window, so a bare index collides on a
		// multi-window session: window 1's pane 0 overwrote window 0's pane 0, so
		// sessions[].agents reported fewer agents than existed and the survivor's
		// health was attributed to the wrong pane. The alert below named an
		// ambiguous pane for the same reason.
		multiWindow := tmux.PanesSpanMultipleWindows(panes)

		for _, pane := range panes {
			paneKey := tmux.PaneTargetKey(pane, multiWindow)
			agentHealth := getAgentHealth(sess.Name, pane)

			sessHealth.Agents[paneKey] = agentHealth

			// Check for issues and add to alerts
			if !agentHealth.Responsive {
				sessHealth.Healthy = false
				output.Alerts = append(output.Alerts, fmt.Sprintf("%s %s: %s", sess.Name, paneKey, agentHealth.Issue))
			}
		}

		output.Sessions[sess.Name] = sessHealth
	}
}

// getAgentHealth calculates health metrics for a single agent pane
func getAgentHealth(session string, pane tmux.Pane) AgentHealthInfo {
	health := AgentHealthInfo{
		Responsive:      true,
		OutputRate:      "unknown",
		LastActivitySec: -1,
	}

	// Get pane activity time
	activityTime, err := tmux.GetPaneActivity(pane.ID)
	if err == nil {
		health.LastActivitySec = int(time.Since(activityTime).Seconds())

		// Check if unresponsive (no output for threshold time)
		if health.LastActivitySec > noOutputThreshold {
			health.Responsive = false
			health.Issue = fmt.Sprintf("no_output_%dm", noOutputThreshold/60)
		}
	}

	// Calculate output rate from recent activity
	health.OutputRate = calculateOutputRate(health.LastActivitySec)

	// Capture recent output to detect error states
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	captured, err := tmux.CapturePaneOutputContext(ctx, pane.ID, 20)
	if err == nil {
		agentType := paneAgentType(pane)
		shortAgentType := translateAgentTypeForStatus(agentType)
		state := determineStateWithWidth(captured, shortAgentType, pane.Width)

		if state == "error" {
			health.Responsive = false
			health.Issue = "error_state_detected"
		} else if agentType != string(agent.AgentTypeUser) && agentType != string(agent.AgentTypeUnknown) {
			// Interactive gate screens (bd-jf22c): trust dialogs, auth/login
			// gates, and onboarding choices leave the pane alive but unable
			// to accept work; without this it reads "responsive" forever.
			if gate, ok := agent.DetectInteractiveGate(captured, pane.Width); ok {
				health.Responsive = false
				health.Issue = fmt.Sprintf("interactive_gate: %s", gate)
			}
		}
	}

	return health
}

// calculateOutputRate determines output rate based on last activity time
func calculateOutputRate(lastActivitySec int) string {
	if lastActivitySec < 0 {
		return "unknown"
	}
	switch {
	case lastActivitySec <= 1:
		return "high" // >1 line/sec equivalent
	case lastActivitySec <= 10:
		return "medium"
	case lastActivitySec <= 60:
		return "low" // <1 line/min equivalent
	default:
		return "none"
	}
}

// =============================================================================
// Agent Health States and Activity Detection Integration
// =============================================================================
//
// Note: HealthState enum is defined in routing.go with values:
// - HealthHealthy, HealthDegraded, HealthUnhealthy, HealthRateLimited

// HealthCheck contains the result of a comprehensive health check
type HealthCheck struct {
	PaneID       string              `json:"pane_id"`
	AgentType    string              `json:"agent_type"`
	HealthState  HealthState         `json:"health_state"`
	ProcessCheck *ProcessCheckResult `json:"process_check"`
	StallCheck   *StallCheckResult   `json:"stall_check"`
	ErrorCheck   *ErrorCheckResult   `json:"error_check"`
	Confidence   float64             `json:"confidence"`
	Reason       string              `json:"reason"`
	CheckedAt    time.Time           `json:"checked_at"`
}

// ProcessCheckResult contains the result of process-level health check
type ProcessCheckResult struct {
	Running    bool   `json:"running"`
	Crashed    bool   `json:"crashed"`
	ExitStatus string `json:"exit_status,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// StallCheckResult contains the result of stall detection using activity detection
type StallCheckResult struct {
	Stalled       bool    `json:"stalled"`
	ActivityState string  `json:"activity_state"` // from StateClassifier
	Velocity      float64 `json:"velocity"`       // chars/sec
	IdleSeconds   int     `json:"idle_seconds"`
	Confidence    float64 `json:"confidence"`
	Reason        string  `json:"reason,omitempty"`
}

// ErrorCheckResult contains the result of error pattern detection
type ErrorCheckResult struct {
	HasErrors   bool `json:"has_errors"`
	RateLimited bool `json:"rate_limited"`
	// Blocked: the pane is parked on an interactive gate screen (trust
	// dialog, login gate). Deliberately NOT an error: auto-restart cannot
	// answer a dialog — the gate reappears on relaunch with the session
	// context destroyed — so this state must never feed the restart path.
	Blocked     bool     `json:"blocked,omitempty"`
	Patterns    []string `json:"patterns,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"` // suggested wait time for rate limit
	Reason      string   `json:"reason,omitempty"`
}

// healthErrorPatterns classify captured pane output into operational failure
// kinds. They are regexes, not substrings, because substring matching over the
// last 50 lines made a bare "429" — inside a SHA-256 digest the agent had
// printed — authoritative rate-limit evidence, walling off a working reviewer
// pane that every other surface reported healthy (ntm#299).
//
// The rule: a numeric code counts only in a structured position, and a
// single-word keyword counts only when it starts the line's content
// (errsig.Anchored strips TUI and log decoration first). Multi-token runtime
// signatures such as "connection refused" need neither.
var healthErrorPatterns = []struct {
	Pattern *regexp.Regexp
	Type    string
}{
	// Auth error patterns
	{regexp.MustCompile(`(?i)\bauthentication (?:failed|error)\b`), "auth_error"},
	{regexp.MustCompile(errsig.HTTPStatus("401", "unauthorized")), "auth_error"},
	{regexp.MustCompile(errsig.Anchored(`(?i:unauthorized)\b`)), "auth_error"},
	// Crash patterns
	{regexp.MustCompile(errsig.Anchored(`(?i:panic):\s`)), "crash"},
	{regexp.MustCompile(errsig.Anchored(`(?i:fatal error)\b`) + `|(?i)\bfatal error:\s*\S`), "crash"},
	{regexp.MustCompile(`(?i)\bsegmentation fault\b`), "crash"},
	{regexp.MustCompile(errsig.FatalSignalPattern), "crash"},
	{regexp.MustCompile(errsig.Anchored(`(?i:(?:stack trace|traceback))\b`)), "crash"},
	// Network error patterns
	{regexp.MustCompile(`(?i)\bconnection refused\b`), "network_error"},
	{regexp.MustCompile(`(?i)\bconnection reset\b`), "network_error"},
	{regexp.MustCompile(`(?i)\bconnection timed? ?out\b`), "network_error"},
	{regexp.MustCompile(`(?i)\bnetwork error\b`), "network_error"},
	{regexp.MustCompile(`(?i)\bnetwork (?:is )?unreachable\b`), "network_error"},
}

// CheckAgentHealthWithActivity performs a comprehensive health check using activity detection.
// pane.PID (#{pane_pid}) drives authoritative PID-based liveness checking; a
// zero PID falls back to text-based detection. pane.Width and pane.Height
// keep activity and error checks scoped to the same visible screen; zero
// dimensions retain the classifiers' fallback windows.
func CheckAgentHealthWithActivity(pane tmux.Pane, agentType string) (*HealthCheck, error) {
	check := &HealthCheck{
		PaneID:      pane.ID,
		AgentType:   agentType,
		HealthState: HealthHealthy,
		Confidence:  1.0,
		CheckedAt:   time.Now().UTC(),
	}

	// 1. Process check - is the agent still running or crashed?
	check.ProcessCheck = checkProcess(pane)

	// 2. Stall check - use activity detection for stall detection
	check.StallCheck = checkStallWithActivity(pane, agentType)

	// 3. Error check - detect error patterns
	generating := check.StallCheck.ActivityState == string(StateGenerating) && check.StallCheck.Velocity > 0
	check.ErrorCheck = checkErrors(pane, agentType, generating)

	// Calculate overall health state
	check.HealthState, check.Reason = calculateHealthState(check)

	// Calculate confidence based on checks
	check.Confidence = calculateHealthConfidence(check)

	return check, nil
}

// checkProcess checks if the agent process is running or crashed.
// pane.PID enables authoritative PID-based liveness checking when > 0.
func checkProcess(pane tmux.Pane) *ProcessCheckResult {
	result := &ProcessCheckResult{
		Running: true,
		Crashed: false,
	}
	paneID, shellPID := pane.ID, pane.PID

	// A dead pane (its own process exited; remain-on-exit kept it) still
	// reports its old #{pane_pid}, which may now name an unrelated process.
	if pane.Dead {
		result.Running = false
		result.Crashed = true
		result.Reason = "pane process exited (pane is dead)"
		return result
	}

	// PID-based liveness check (authoritative, avoids false positives). The
	// pane's root process is either the shell the agent runs under or, for a
	// pane created with the agent as its command, the agent itself (ntm#359).
	if shellPID > 0 {
		if tmux.PaneAgentAlive(shellPID) {
			return result // Running=true, agent is alive per PID check
		}
		// PID says dead — mark as crashed but continue to text patterns
		// for better diagnostics (exit code, etc.)
		result.Running = false
		result.Crashed = true
		result.Reason = "PID-based check: no living agent process"
	}

	// Capture pane output to check for exit indicators
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := tmux.CapturePaneOutputContext(ctx, paneID, 30)
	if err != nil {
		result.Reason = "failed to capture pane output"
		return result
	}

	output = stripANSI(output)
	outputLower := strings.ToLower(output)

	// Check for exit indicators
	exitPatterns := []string{
		"exit status", "exited with", "process exited",
		"connection closed", "session ended", "terminated",
	}

	for _, pattern := range exitPatterns {
		if strings.Contains(outputLower, pattern) {
			// Check if it's really a crash (shell prompt at end)
			lines := splitLines(output)
			if len(lines) > 0 {
				lastLine := strings.TrimSpace(lines[len(lines)-1])
				// If the last line looks like a shell prompt, agent may have crashed
				if lastLine == "$" || lastLine == "bash$" || lastLine == "zsh$" ||
					strings.HasSuffix(lastLine, "$") && !strings.Contains(lastLine, ">") {
					result.Running = false
					result.Crashed = true
					result.ExitStatus = pattern
					result.Reason = "detected shell prompt - agent may have crashed"
					return result
				}
			}
		}
	}

	// Check for explicit exit messages
	if strings.Contains(outputLower, "exited with code") || strings.Contains(outputLower, "exit code:") {
		result.Running = false
		result.Crashed = true
		result.Reason = "exit code detected"
		return result
	}

	// Check for bare shell prompt at end of output (agent crashed to shell)
	lines := splitLines(output)
	if len(lines) > 0 {
		lastLine := strings.TrimSpace(lines[len(lines)-1])
		// Detect common shell prompts: "$", "bash$", "zsh%", "user@host$", etc.
		// Be conservative - only match if line is very short (prompt-like)
		if len(lastLine) < 50 {
			if lastLine == "$" || lastLine == "%" ||
				strings.HasSuffix(lastLine, " $") || strings.HasSuffix(lastLine, " %") ||
				strings.HasSuffix(lastLine, "$ ") || strings.HasSuffix(lastLine, "% ") {
				result.Running = false
				result.Crashed = true
				result.ExitStatus = "shell prompt"
				result.Reason = "detected shell prompt - agent may have crashed"
			}
		}
	}

	return result
}

// checkStallWithActivity uses the StateClassifier for stall detection
func checkStallWithActivity(pane tmux.Pane, agentType string) *StallCheckResult {
	result := &StallCheckResult{
		Stalled:    false,
		Confidence: 0.5,
	}

	// Use the same geometry as the error check. Otherwise a wrapped working
	// marker can fall outside the activity window, or an off-screen rate
	// limit can make a recovered pane look stalled (#403).
	classifier := NewStateClassifier(pane.ID, &ClassifierConfig{
		AgentType:      agentType,
		PaneWidth:      pane.Width,
		PaneHeight:     pane.Height,
		StallThreshold: DefaultStallThreshold,
	})

	// Classify the current state
	activity, err := classifier.Classify()
	if err != nil {
		result.Reason = "failed to classify activity: " + err.Error()
		return result
	}

	// Extract activity state
	result.ActivityState = string(activity.State)
	result.Velocity = activity.Velocity
	result.Confidence = activity.Confidence

	// Calculate idle time from StateSince for idle-like states
	if !activity.StateSince.IsZero() {
		result.IdleSeconds = int(time.Since(activity.StateSince).Seconds())
	}

	// Check for stall conditions
	switch activity.State {
	case StateStalled:
		result.Stalled = true
		result.Reason = "agent stalled - no output for extended period"
	case StateError:
		result.Stalled = true
		result.Reason = "agent in error state"
	case StateUnknown:
		// Unknown might indicate a stall if velocity is 0
		if activity.Velocity == 0 && result.IdleSeconds > int(DefaultStallThreshold.Seconds()) {
			result.Stalled = true
			result.Reason = "unknown state with no output"
		}
	}

	return result
}

// checkErrors detects error patterns in pane output. agentType gates the
// interactive-gate scan: only real agent panes render gate screens, so
// user/unknown/empty types skip it (a user shell tailing a log that prints
// a gate phrase must not read as blocked). paneWidth feeds the
// width-adaptive gate scan; pass 0 when unknown.
func checkErrors(pane tmux.Pane, agentType string, generating bool) *ErrorCheckResult {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	frame, err := tmux.DefaultClient.CapturePaneFrameContext(ctx, pane.ID, tmux.LinesHealthCheck)
	if err != nil {
		return &ErrorCheckResult{Patterns: []string{}, Reason: "failed to capture pane output"}
	}
	return classifyPaneErrors(frame, agentType, pane.Width, pane.Height, generating)
}

func classifyPaneErrors(frame, agentType string, paneWidth, paneHeight int, generating bool) *ErrorCheckResult {
	output := stripANSI(frame)
	visible := output
	if paneHeight > 0 {
		// Blank rows belong to the screen. Clip before trimming them, or a
		// nearly empty viewport can resurrect a banner from tmux history.
		visible = util.GetLastNLines(output, paneHeight)
	}
	result := &ErrorCheckResult{Patterns: []string{}}
	if !generating {
		if banner := ratelimit.LiveRateLimitBanner(visible, agent.AgentType(agentType), paneWidth); banner != "" {
			result.RateLimited = true
			result.WaitSeconds = parseRateLimitWait(banner)
			result.Patterns = append(result.Patterns, "rate_limit")
		}
	}

	// Auth, crash and network diagnostics retain their historical lookback.
	seenPatterns := make(map[string]bool)
	for _, ep := range healthErrorPatterns {
		if !seenPatterns[ep.Type] && ep.Pattern.MatchString(output) {
			result.Patterns = append(result.Patterns, ep.Type)
			seenPatterns[ep.Type] = true
			result.HasErrors = true
		}
	}

	// Interactive gate screens (bd-jf22c): a pane parked on a modal trust /
	// login / onboarding screen is alive, produces no errors, and previously
	// read "healthy" while it could never accept work. The shared detector
	// scans only the live tail and vetoes matches while working chrome is
	// visible. Only real agent panes are scanned: user/unknown panes never
	// render gate screens, and a shell tailing a log that happens to print
	// a gate phrase must not read as blocked.
	var gate string
	var gateFound bool
	if isAIAgentPaneType(agentType) {
		gate, gateFound = agent.DetectInteractiveGate(visible, paneWidth)
		if gateFound {
			result.Patterns = append(result.Patterns, "interactive_gate")
			result.Blocked = true
		}
	}

	if result.RateLimited {
		result.HasErrors = true
		result.Reason = "rate limit detected"
	} else if gateFound {
		result.Reason = fmt.Sprintf("blocked on interactive gate screen (%q); needs a keystroke", gate)
	} else if len(result.Patterns) > 0 {
		result.Reason = fmt.Sprintf("detected: %v", result.Patterns)
	}

	return result
}

// parseRateLimitWait extracts wait time from rate limit messages
func parseRateLimitWait(output string) int {
	outputLower := strings.ToLower(output)

	// Look for common wait time indicators and extract the number
	// Patterns: "wait 60 seconds", "retry in 30s", "try again in 60s", "60 second cooldown"
	indicators := []string{
		"wait ", "retry in ", "retry after ",
		"try again in ", " second", " sec", "cooldown", "delay",
	}

	// Find any indicator and look for nearby numbers
	for _, ind := range indicators {
		idx := strings.Index(outputLower, ind)
		if idx < 0 {
			continue
		}

		// Search around the indicator for a number (before or after)
		searchStart := idx - 10
		if searchStart < 0 {
			searchStart = 0
		}
		searchEnd := idx + len(ind) + 10
		if searchEnd > len(outputLower) {
			searchEnd = len(outputLower)
		}

		region := outputLower[searchStart:searchEnd]

		// Extract numbers from the region
		var num int
		for i := 0; i < len(region); i++ {
			if region[i] >= '0' && region[i] <= '9' {
				fmt.Sscanf(region[i:], "%d", &num)
				if num > 0 && num <= 3600 { // Reasonable wait time (1 sec to 1 hour)
					return num
				}
				// Skip past this number
				for i < len(region) && region[i] >= '0' && region[i] <= '9' {
					i++
				}
			}
		}
	}
	return 0
}

// calculateHealthState determines the overall health state from all checks
func calculateHealthState(check *HealthCheck) (HealthState, string) {
	// Priority order: unhealthy > rate_limited > degraded > healthy

	// Check for crash (unhealthy)
	if check.ProcessCheck != nil && check.ProcessCheck.Crashed {
		return HealthUnhealthy, "agent crashed"
	}

	// Check for error state (unhealthy)
	if check.ErrorCheck != nil && check.ErrorCheck.HasErrors && !check.ErrorCheck.RateLimited {
		return HealthUnhealthy, "error detected: " + check.ErrorCheck.Reason
	}

	// Interactive gate (blocked): needs a human keystroke, never a restart.
	if check.ErrorCheck != nil && check.ErrorCheck.Blocked {
		return HealthBlocked, check.ErrorCheck.Reason
	}

	// Check for rate limit
	if check.ErrorCheck != nil && check.ErrorCheck.RateLimited {
		return HealthRateLimited, "rate limit detected"
	}

	// Check for stall (degraded)
	if check.StallCheck != nil && check.StallCheck.Stalled {
		return HealthDegraded, "agent stalled: " + check.StallCheck.Reason
	}

	// Check for low velocity (degraded)
	if check.StallCheck != nil && check.StallCheck.IdleSeconds > 300 { // 5 minutes
		return HealthDegraded, "agent idle for extended period"
	}

	return HealthHealthy, "all checks passed"
}

// calculateHealthConfidence determines confidence in the health assessment
func calculateHealthConfidence(check *HealthCheck) float64 {
	confidence := 1.0

	// Lower confidence if stall check has low confidence
	if check.StallCheck != nil && check.StallCheck.Confidence < 0.7 {
		confidence *= check.StallCheck.Confidence
	}

	// Lower confidence if we couldn't perform all checks
	if check.ProcessCheck == nil || check.StallCheck == nil || check.ErrorCheck == nil {
		confidence *= 0.8
	}

	return confidence
}

// =============================================================================
// Session Health API (--robot-health=SESSION)
// =============================================================================

// SessionHealthOutput is the response format for --robot-health=SESSION
type SessionHealthOutput struct {
	RobotResponse
	Session   string               `json:"session"`
	CheckedAt time.Time            `json:"checked_at"`
	Agents    []SessionAgentHealth `json:"agents"`
	// Services lists the session's tagged non-agent service panes. They carry
	// no agent health of their own and are excluded from Summary (ntm#305);
	// they are listed so a session made entirely of services reads as "two
	// services, no agents" instead of as an empty session.
	Services []SessionServicePane `json:"services,omitempty"`
	Summary  SessionHealthSummary `json:"summary"`
}

// SessionServicePane is a long-lived, non-agent service pane identified by its
// durable pane-option tag (see tmux.PaneOptionACFSService).
type SessionServicePane struct {
	Pane       int    `json:"pane"`
	PaneTarget string `json:"pane_target"`
	Name       string `json:"name"`
	Manager    string `json:"manager"`
	Command    string `json:"command,omitempty"`
}

// SessionAgentHealth contains health metrics for a single agent pane
type SessionAgentHealth struct {
	Pane int `json:"pane"`
	// PaneTarget is the unambiguous selector for this pane (%ID, or W.P on a
	// multi-window session). Pane is only unique within a window, so a bare
	// index must never be used to address a pane for mutation: the selector
	// grammar reads a bare N as *window* N when the session spans windows.
	PaneTarget       string  `json:"pane_target"`
	AgentType        string  `json:"agent_type"`
	Health           string  `json:"health"`             // healthy, degraded, unhealthy, rate_limited
	IdleSinceSeconds int     `json:"idle_since_seconds"` // seconds since last pane activity
	Restarts         int     `json:"restarts"`
	LastError        string  `json:"last_error,omitempty"`
	RateLimitCount   int     `json:"rate_limit_count"`
	BackoffRemaining int     `json:"backoff_remaining"` // seconds until ready
	Confidence       float64 `json:"confidence"`
}

// SessionHealthSummary contains aggregate health counts
type SessionHealthSummary struct {
	Total       int `json:"total"`
	Healthy     int `json:"healthy"`
	Degraded    int `json:"degraded"`
	Unhealthy   int `json:"unhealthy"`
	RateLimited int `json:"rate_limited"`
	// Blocked counts panes parked on an interactive gate screen — they
	// need a human keystroke and are never auto-restart candidates
	// (bd-jf22c / bd-qz5wk).
	Blocked int `json:"blocked"`
}

// GetSessionHealth collects per-agent health for a specific session.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetSessionHealth(session string) (*SessionHealthOutput, error) {
	output := &SessionHealthOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       session,
		CheckedAt:     time.Now().UTC(),
		Agents:        []SessionAgentHealth{},
		Summary:       SessionHealthSummary{},
	}

	// Check if session exists
	if !tmux.SessionExists(session) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' not found", session),
			ErrCodeSessionNotFound,
			"Use --robot-status to list available sessions",
		)
		return output, nil
	}

	// Get panes in the session
	panes, err := tmux.GetPanes(session)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInternalError,
			"Check tmux session state",
		)
		return output, nil
	}

	// Pane.Index is only unique within a window, so record the topology-aware
	// address too and let mutating callers address panes with that.
	multiWindow := tmux.PanesSpanMultipleWindows(panes)

	// Check health for each pane
	for _, pane := range panes {
		// A tagged service pane is not an agent — record it separately and
		// never let it reach the agent health summary (ntm#305).
		if pane.IsServicePane() {
			output.Services = append(output.Services, SessionServicePane{
				Pane:       pane.Index,
				PaneTarget: tmux.PaneTargetKey(pane, multiWindow),
				Name:       pane.Service,
				Manager:    pane.ServiceManager,
				Command:    pane.Command,
			})
			continue
		}

		agentType := detectAgentTypeFromPane(pane)
		if agentType == "user" || agentType == "unknown" {
			continue // Skip non-agent panes
		}

		agentHealth := SessionAgentHealth{
			Pane:       pane.Index,
			PaneTarget: tmux.PaneTargetKey(pane, multiWindow),
			AgentType:  agentType,
			Health:     "healthy",
		}

		// Get activity time - how long since last pane activity
		activityTime, err := tmux.GetPaneActivity(pane.ID)
		if err == nil {
			agentHealth.IdleSinceSeconds = int(time.Since(activityTime).Seconds())
		}

		// Perform comprehensive health check (the pane PID gives authoritative liveness)
		check, err := CheckAgentHealthWithActivity(pane, agentType)
		if err == nil {
			agentHealth.Confidence = check.Confidence

			// Map health state to string
			switch check.HealthState {
			case HealthHealthy:
				agentHealth.Health = "healthy"
			case HealthDegraded:
				agentHealth.Health = "degraded"
			case HealthUnhealthy:
				agentHealth.Health = "unhealthy"
				agentHealth.LastError = check.Reason
			case HealthBlocked:
				agentHealth.Health = "blocked"
				agentHealth.LastError = check.Reason
			case HealthRateLimited:
				agentHealth.Health = "rate_limited"
				agentHealth.RateLimitCount = 1
				if check.ErrorCheck != nil && check.ErrorCheck.WaitSeconds > 0 {
					agentHealth.BackoffRemaining = check.ErrorCheck.WaitSeconds
				}
			}

			// Track errors
			if check.ProcessCheck != nil && check.ProcessCheck.Crashed {
				agentHealth.Restarts++ // Track as a restart indicator
				agentHealth.LastError = check.ProcessCheck.Reason
			}
		}

		output.Agents = append(output.Agents, agentHealth)

		// Update summary
		output.Summary.Total++
		switch agentHealth.Health {
		case "healthy":
			output.Summary.Healthy++
		case "degraded":
			output.Summary.Degraded++
		case "unhealthy":
			output.Summary.Unhealthy++
		case "rate_limited":
			output.Summary.RateLimited++
		case "blocked":
			output.Summary.Blocked++
		}
	}

	return output, nil
}

// PrintSessionHealth outputs per-agent health for a specific session.
// This is a thin wrapper around GetSessionHealth() for CLI output.
func PrintSessionHealth(session string) error {
	output, err := GetSessionHealth(session)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot session health failed")
}

// detectAgentTypeFromPane determines the agent type from pane information
func detectAgentTypeFromPane(pane tmux.Pane) string {
	return agentTypeString(pane.Type)
}

// =============================================================================
// Agent Lifecycle Readings (uptime, restarts, crashes)
// =============================================================================
//
// One implementation serves every surface that reports an agent's uptime or
// its restart/crash history: --robot-metrics, `ntm health` and the
// dashboard's health badges. An in-memory HealthTracker used to back the last
// two; no code path ever wrote to it, so they never showed an uptime or a
// restart.

// PaneStartedAt is when the pane's current shell incarnation started: the
// shell PID's process start time. tmux has no per-pane creation-time format,
// and the shell PID is replaced on respawn, so this is the "current
// incarnation" age --robot-is-working reports as agent_uptime_seconds. ok is
// false when the PID is unknown or no longer running.
func PaneStartedAt(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	startedAt, err := process.StartTime(pid)
	if err != nil {
		return time.Time{}, false
	}
	return startedAt, true
}

// AgentLifecycleCounts is what the session monitor recorded for one pane.
type AgentLifecycleCounts struct {
	// Crashes counts agent_crash records: the monitor found the agent
	// process gone (exited, or its pane dead).
	Crashes int
	// Restarts counts agent_restart records: automatic restarts the monitor
	// delivered to the pane. Operator restarts (--robot-restart-pane,
	// ntm respawn) replace the pane's shell and show as a reset uptime.
	Restarts int
}

// agentLifecycleLogPath is the analytics event log the session monitor
// records crashes and restarts in, resolved per read so it follows HOME.
func agentLifecycleLogPath() string { return ntmevents.DefaultOptions().Path }

// RecordedAgentLifecycle counts the crashes and restarts the session monitor
// recorded for session's panes after since, keyed by tmux pane ID. A missing
// event log means nothing was ever recorded and is not an error. Pane IDs are
// unique only per tmux server lifetime, so callers bound since by the
// session's creation time to keep a previous same-named session's records out.
func RecordedAgentLifecycle(session string, since time.Time) (map[string]AgentLifecycleCounts, error) {
	counts := make(map[string]AgentLifecycleCounts)
	records, err := ntmevents.ReadTypesSince(agentLifecycleLogPath(), since, ntmevents.EventAgentCrash, ntmevents.EventAgentRestart)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return counts, nil
		}
		return nil, err
	}
	for _, record := range records {
		if record.Session != session {
			continue
		}
		paneID, _ := record.Data["pane_id"].(string)
		if paneID == "" {
			continue
		}
		c := counts[paneID]
		switch record.Type {
		case ntmevents.EventAgentCrash:
			c.Crashes++
		case ntmevents.EventAgentRestart:
			c.Restarts++
		}
		counts[paneID] = c
	}
	return counts, nil
}

// RecentAgentRestarts counts the automatic restarts the session monitor
// recorded for session's panes within window before now (never before the
// session's creation), keyed by pane ID; panes without one are absent. It is
// best effort for display surfaces (the dashboard's restart badges, ntm
// health's "restarts in last hour"): an unreadable log yields no counts.
func RecentAgentRestarts(session string, window time.Duration, now time.Time) map[string]int {
	since := now.Add(-window)
	if created, err := tmux.SessionCreatedAt(session); err == nil && created.After(since) {
		since = created
	}
	restarts := make(map[string]int)
	counts, err := RecordedAgentLifecycle(session, since)
	if err != nil {
		return restarts
	}
	for paneID, c := range counts {
		if c.Restarts > 0 {
			restarts[paneID] = c.Restarts
		}
	}
	return restarts
}

// SessionMonitorRecords reports whether a session monitor has run for the
// session. Only the monitor records crashes and restarts, so without one a
// zero count means "never watched", not "never crashed".
func SessionMonitorRecords(session string) bool {
	_, err := resilience.ReadSessionMonitorStatus(session)
	return err == nil
}

// =============================================================================
// Rate Limit Backoff (ntm-1ir2)
// =============================================================================
//
// Implements exponential backoff for rate-limited agents:
// - Base: 30 seconds
// - Multiplier: 2^n (where n = consecutive rate limits)
// - Max: 5 minutes
// - Clears after backoff expires and agent is healthy

const (
	// BackoffBase is the initial backoff duration
	BackoffBase = 30 * time.Second
	// BackoffMax is the maximum backoff duration
	BackoffMax = 5 * time.Minute
	// BackoffMultiplier is the exponential multiplier
	BackoffMultiplier = 2
)

// RateLimitBackoff tracks backoff state for a single agent
type RateLimitBackoff struct {
	PaneID          string    `json:"pane_id"`
	BackoffCount    int       `json:"backoff_count"` // n in 30s * 2^n
	BackoffEndsAt   time.Time `json:"backoff_ends_at"`
	LastRateLimitAt time.Time `json:"last_rate_limit_at"`
	TotalRateLimits int       `json:"total_rate_limits"` // lifetime count
}

// BackoffManager manages rate limit backoffs for all agents in a session
type BackoffManager struct {
	mu       sync.RWMutex
	backoffs map[string]*RateLimitBackoff // keyed by pane ID
	session  string
}

// NewBackoffManager creates a new backoff manager for a session
func NewBackoffManager(session string) *BackoffManager {
	return &BackoffManager{
		backoffs: make(map[string]*RateLimitBackoff),
		session:  session,
	}
}

// GetBackoffRemaining returns the time remaining in backoff (0 if not in backoff)
func (bm *BackoffManager) GetBackoffRemaining(paneID string) time.Duration {
	bm.mu.RLock()
	defer bm.mu.RUnlock()

	backoff, exists := bm.backoffs[paneID]
	if !exists {
		return 0
	}

	remaining := time.Until(backoff.BackoffEndsAt)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// GetBackoff returns the backoff state for an agent (nil if none)
func (bm *BackoffManager) GetBackoff(paneID string) *RateLimitBackoff {
	bm.mu.RLock()
	defer bm.mu.RUnlock()

	backoff, exists := bm.backoffs[paneID]
	if !exists {
		return nil
	}

	// Return a copy
	backoffCopy := *backoff
	return &backoffCopy
}

// =============================================================================
// Global Backoff Manager Registry
// =============================================================================

var (
	backoffManagerRegistry   = make(map[string]*BackoffManager)
	backoffManagerRegistryMu sync.RWMutex
)

// GetBackoffManager returns the backoff manager for a session, creating if needed
func GetBackoffManager(session string) *BackoffManager {
	backoffManagerRegistryMu.RLock()
	manager, ok := backoffManagerRegistry[session]
	backoffManagerRegistryMu.RUnlock()

	if ok {
		return manager
	}

	backoffManagerRegistryMu.Lock()
	defer backoffManagerRegistryMu.Unlock()

	// Double-check after acquiring write lock
	if manager, ok = backoffManagerRegistry[session]; ok {
		return manager
	}

	manager = NewBackoffManager(session)
	backoffManagerRegistry[session] = manager
	return manager
}

// =============================================================================
// Integration: Check Rate Limit Before Send
// =============================================================================

// =============================================================================
// Automatic Restart Manager (ntm-ebvm)
// =============================================================================
//
// Implements automatic restart for unhealthy agents with:
// - Soft restart: Ctrl+C interrupt, wait for idle prompt
// - Hard restart: Aggressive restart with agent re-launch
// - Exponential backoff between restarts
// - Max restart limit per hour
// - Context loss notification

// RestartConfig configures the restart behavior
type RestartConfig struct {
	Enabled            bool          `toml:"enabled"`
	MaxRestartsPerHour int           `toml:"max_restarts"`         // Max restarts per hour (default: 3)
	BackoffBase        time.Duration `toml:"backoff_base"`         // Base backoff (default: 30s)
	BackoffMax         time.Duration `toml:"backoff_max"`          // Max backoff (default: 5m)
	SoftRestartTimeout time.Duration `toml:"soft_restart_timeout"` // Timeout for soft restart (default: 10s)
	NotifyContextLoss  bool          `toml:"notify_on_context_loss"`
}

// RestartType indicates the type of restart performed
type RestartType string

const (
	RestartSoft RestartType = "soft"
	RestartHard RestartType = "hard"
	RestartNone RestartType = "none"
)

// RestartResult contains the result of a restart attempt
type RestartResult struct {
	Success        bool          `json:"success"`
	Type           RestartType   `json:"type"`
	PaneID         string        `json:"pane_id"`
	AgentType      string        `json:"agent_type"`
	BackoffApplied time.Duration `json:"backoff_applied"`
	ContextLost    bool          `json:"context_lost"`
	Reason         string        `json:"reason"`
	AttemptedAt    time.Time     `json:"attempted_at"`
}

// RestartManager manages automatic restarts for agents
type RestartManager struct {
	mu           sync.Mutex
	session      string
	config       RestartConfig
	restartTimes map[string][]time.Time // pane ID -> restart timestamps
	alerter      AlerterInterface       // For sending alerts
}

// AlerterInterface defines the alerting capability needed by RestartManager
type AlerterInterface interface {
	Send(ctx context.Context, alert *Alert) error
}

// =============================================================================
// Global Restart Manager Registry
// =============================================================================

var (
	restartManagerRegistry   = make(map[string]*RestartManager)
	restartManagerRegistryMu sync.RWMutex
)

// =============================================================================
// Integration: Auto-Restart Unhealthy Agents
// =============================================================================

// =============================================================================
// Auto-Restart Stuck Agents (bd-krqz)
// =============================================================================

// AutoRestartStuckOutput is the structured output for --robot-health-restart-stuck.
type AutoRestartStuckOutput struct {
	RobotResponse
	Session    string `json:"session"`
	StuckPanes []int  `json:"stuck_panes"`
	Restarted  []int  `json:"restarted"`
	Failed     []int  `json:"failed,omitempty"`
	// Skipped lists threshold-exceeding panes deliberately not restarted,
	// each with its typed health-state reason (bd-qz5wk).
	Skipped   []AutoRestartSkip `json:"skipped,omitempty"`
	Threshold string            `json:"threshold"`
	DryRun    bool              `json:"dry_run,omitempty"`
	CheckedAt string            `json:"checked_at"`
	// Warnings carries non-fatal problems the pane restarts reported, such
	// as an Agent Mail identity that could not be re-registered.
	Warnings []string `json:"warnings,omitempty"`
}

// AutoRestartStuckOptions configures the auto-restart-stuck operation.
type AutoRestartStuckOptions struct {
	Session   string         // Target session name
	Threshold time.Duration  // Duration of inactivity before considering stuck (default 5m)
	DryRun    bool           // Preview mode: report but don't restart
	Config    *config.Config // Effective caller config forwarded to pane restarts
}

// DefaultStuckThreshold is the default idle duration before a pane is considered stuck.
const DefaultStuckThreshold = 5 * time.Minute

// AutoRestartSkip records a pane that met the stuck threshold but was
// deliberately NOT restarted, with the typed reason (bd-qz5wk). Previously
// these panes were invisible: a blocked pane was protected only by accident
// (repaints keeping IdleSinceSeconds low) and the refusal reason from
// shouldAutoRestartHealthState was unreachable from this surface.
type AutoRestartSkip struct {
	Pane       int    `json:"pane"`
	PaneTarget string `json:"pane_target,omitempty"`
	Health     string `json:"health"`
	Reason     string `json:"reason"`
}

// ClassifyStuckPanes returns the panes idle past the threshold that are
// eligible for auto-restart, plus typed skips for threshold-exceeding panes
// whose health state forbids restarting (blocked: a restart cannot answer a
// gate screen; rate_limited: restarting will not lift the limit).
func ClassifyStuckPanes(agents []SessionAgentHealth, threshold time.Duration) ([]int, []AutoRestartSkip) {
	records, skipped := classifyStuckAgentRecords(agents, threshold)
	if len(records) == 0 {
		return nil, skipped
	}
	stuck := make([]int, len(records))
	for i, agent := range records {
		stuck[i] = agent.Pane
	}
	return stuck, skipped
}

func classifyStuckAgentRecords(agents []SessionAgentHealth, threshold time.Duration) ([]SessionAgentHealth, []AutoRestartSkip) {
	var stuck []SessionAgentHealth
	var skipped []AutoRestartSkip
	thresholdSec := int(threshold.Seconds())
	for _, agent := range agents {
		if agent.IdleSinceSeconds < thresholdSec {
			continue
		}
		switch agent.Health {
		case "blocked":
			skipped = append(skipped, AutoRestartSkip{
				Pane:       agent.Pane,
				PaneTarget: agent.PaneTarget,
				Health:     agent.Health,
				Reason:     "blocked on an interactive gate screen; a restart cannot answer it — needs a human keystroke",
			})
		case "rate_limited":
			reason := "rate_limited; waiting for reset"
			if agent.BackoffRemaining > 0 {
				reason = fmt.Sprintf("rate_limited; waiting for reset (backoff %ds remaining)", agent.BackoffRemaining)
			}
			skipped = append(skipped, AutoRestartSkip{
				Pane:       agent.Pane,
				PaneTarget: agent.PaneTarget,
				Health:     agent.Health,
				Reason:     reason,
			})
		default:
			stuck = append(stuck, agent)
		}
	}
	return stuck, skipped
}

// BuildAutoRestartStuckOutput constructs the output struct from health data
// and restart results. Pure function for testability.
func BuildAutoRestartStuckOutput(session string, stuckPanes []int, restarted []int, failed []int, threshold time.Duration, dryRun bool) *AutoRestartStuckOutput {
	output := &AutoRestartStuckOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       session,
		StuckPanes:    stuckPanes,
		Restarted:     restarted,
		Failed:        failed,
		Threshold:     threshold.String(),
		DryRun:        dryRun,
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if len(stuckPanes) == 0 {
		output.StuckPanes = []int{}
	}
	if len(restarted) == 0 {
		output.Restarted = []int{}
	}
	if len(failed) > 0 {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("%d of %d stuck pane restarts failed", len(failed), len(stuckPanes)),
			ErrCodeInternalError,
			"Inspect failed pane state and retry the restart explicitly",
		)
	}
	return output
}

// GetAutoRestartStuck detects stuck agent panes and optionally restarts them.
// It uses GetSessionHealth() to detect panes idle beyond the threshold,
// then calls the cancellation-aware restart engine for each stuck pane.
func GetAutoRestartStuck(ctx context.Context, opts AutoRestartStuckOptions) (*AutoRestartStuckOutput, error) {
	if opts.Threshold <= 0 {
		opts.Threshold = DefaultStuckThreshold
	}
	if ctx == nil {
		output := BuildAutoRestartStuckOutput(opts.Session, nil, nil, nil, opts.Threshold, opts.DryRun)
		output.RobotResponse = NewErrorResponse(errors.New("auto-restart-stuck context is required"), ErrCodeInternalError, "Retry the command")
		return output, nil
	}
	if err := ctx.Err(); err != nil {
		output := BuildAutoRestartStuckOutput(opts.Session, nil, nil, nil, opts.Threshold, opts.DryRun)
		output.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Retry after the cancellation or timeout condition clears")
		return output, nil
	}

	// Get current health state
	healthOutput, err := GetSessionHealth(opts.Session)
	if err != nil {
		return nil, err
	}
	if !healthOutput.Success {
		output := &AutoRestartStuckOutput{
			RobotResponse: healthOutput.RobotResponse,
			Session:       opts.Session,
			StuckPanes:    []int{},
			Restarted:     []int{},
			Threshold:     opts.Threshold.String(),
			DryRun:        opts.DryRun,
			CheckedAt:     time.Now().UTC().Format(time.RFC3339),
		}
		return output, nil
	}
	if err := ctx.Err(); err != nil {
		output := BuildAutoRestartStuckOutput(opts.Session, nil, nil, nil, opts.Threshold, opts.DryRun)
		output.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Retry after the cancellation or timeout condition clears")
		return output, nil
	}

	// Classify stuck panes; blocked/rate-limited panes past the threshold
	// become typed skips instead of restart candidates (bd-qz5wk).
	// Retain the stuck SessionAgentHealth records directly so multi-window
	// bare pane index collisions never resolve onto a healthy agent in another window.
	stuckRecords, skipped := classifyStuckAgentRecords(healthOutput.Agents, opts.Threshold)
	stuckPanes, _ := ClassifyStuckPanes(stuckRecords, opts.Threshold)
	// Preview is observational: report every candidate even when its lifecycle
	// protocol is intentionally unavailable. Capability validation belongs at
	// the actuation boundary below.
	if opts.DryRun {
		output := BuildAutoRestartStuckOutput(opts.Session, stuckPanes, nil, nil, opts.Threshold, true)
		output.Skipped = skipped
		return output, nil
	}
	if err := validateAutoRestartStuckAgents(stuckRecords, stuckPanes); err != nil {
		output := BuildAutoRestartStuckOutput(opts.Session, stuckPanes, nil, nil, opts.Threshold, opts.DryRun)
		output.Skipped = skipped
		output.RobotResponse = NewErrorResponse(err, ErrCodeNotImplemented, agent.GrokPhaseOneCapabilityHint)
		return output, nil
	}

	// Restart stuck panes using only the stuck records (never healthy siblings).
	var restartWarnings []string
	restartAndCollectWarnings := func(ctx context.Context, restartOpts RestartPaneOptions) (*RestartPaneOutput, error) {
		restartOut, err := GetRestartPaneContext(ctx, restartOpts)
		if restartOut != nil {
			restartWarnings = append(restartWarnings, restartOut.Warnings...)
		}
		return restartOut, err
	}
	restarted, failed, restartErr := restartAutoRestartStuckPanes(ctx, opts, stuckRecords, stuckPanes, restartAndCollectWarnings)
	if restartErr != nil {
		output := BuildAutoRestartStuckOutput(opts.Session, stuckPanes, restarted, failed, opts.Threshold, false)
		output.Skipped = skipped
		output.Warnings = restartWarnings
		code := ErrCodeNotImplemented
		hint := agent.GrokPhaseOneCapabilityHint
		if errors.Is(restartErr, context.Canceled) || errors.Is(restartErr, context.DeadlineExceeded) {
			code = ErrCodeTimeout
			hint = "Retry after the cancellation or timeout condition clears"
		}
		output.RobotResponse = NewErrorResponse(restartErr, code, hint)
		return output, nil
	}

	output := BuildAutoRestartStuckOutput(opts.Session, stuckPanes, restarted, failed, opts.Threshold, false)
	output.Skipped = skipped
	output.Warnings = restartWarnings
	return output, nil
}

func validateAutoRestartStuckAgents(agents []SessionAgentHealth, stuckPanes []int) error {
	stuck := make(map[int]struct{}, len(stuckPanes))
	for _, pane := range stuckPanes {
		stuck[pane] = struct{}{}
	}
	for _, health := range agents {
		if _, ok := stuck[health.Pane]; !ok {
			continue
		}
		if err := agent.AgentType(health.AgentType).ValidateAutomatedRelaunch(); err != nil {
			return fmt.Errorf("pane %d (%s): %w", health.Pane, health.AgentType, err)
		}
	}
	return nil
}

type autoRestartStuckPaneFunc func(context.Context, RestartPaneOptions) (*RestartPaneOutput, error)

func restartAutoRestartStuckPanes(ctx context.Context, opts AutoRestartStuckOptions, agents []SessionAgentHealth, stuckPanes []int, restart autoRestartStuckPaneFunc) ([]int, []int, error) {
	if ctx == nil {
		return nil, nil, errors.New("auto-restart-stuck context is required")
	}
	if err := validateAutoRestartStuckAgents(agents, stuckPanes); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// Resolve every target up front, consuming each agent at most once.
	// stuckPanes carries bare pane indices, which are WINDOW-LOCAL: on a
	// window-per-agent layout every agent sits at index 0, so resolving each
	// entry independently by first match returned window 0's target for all
	// of them. That killed and relaunched one agent N times while reporting
	// the others as restarted, leaving them stuck.
	targets := resolveAutoRestartStuckTargets(agents, stuckPanes)

	var restarted, failed []int
	for i, paneIdx := range stuckPanes {
		restartOut, restartErr := restart(ctx, autoRestartStuckPaneOptions(opts, paneIdx, targets[i]))
		if errors.Is(restartErr, context.Canceled) || errors.Is(restartErr, context.DeadlineExceeded) {
			failed = append(failed, paneIdx)
			return restarted, failed, restartErr
		}
		if restartErr != nil || restartOut == nil || !restartOut.Success || len(restartOut.Failed) > 0 {
			failed = append(failed, paneIdx)
		} else {
			restarted = append(restarted, paneIdx)
		}
		if err := ctx.Err(); err != nil {
			return restarted, failed, err
		}
	}
	return restarted, failed, nil
}

// autoRestartStuckPaneTarget returns the unambiguous selector recorded for a
// stuck pane. It falls back to the bare index only when no target was recorded,
// which is a single-window session where the two are equivalent.
func autoRestartStuckPaneTarget(agents []SessionAgentHealth, paneIdx int) string {
	for _, agent := range agents {
		if agent.Pane == paneIdx && strings.TrimSpace(agent.PaneTarget) != "" {
			return agent.PaneTarget
		}
	}
	return fmt.Sprintf("%d", paneIdx)
}

// resolveAutoRestartStuckTargets pairs each stuck pane entry with a DISTINCT
// agent's unambiguous selector, in order. Repeated bare indices are the normal
// case on a window-per-agent layout, where pane_index is 0 for every agent, so
// each occurrence must consume a different agent record rather than all
// resolving to the first match.
func resolveAutoRestartStuckTargets(agents []SessionAgentHealth, stuckPanes []int) []string {
	used := make(map[string]struct{}, len(stuckPanes))
	targets := make([]string, 0, len(stuckPanes))
	for _, paneIdx := range stuckPanes {
		target := ""
		for _, agent := range agents {
			if agent.Pane != paneIdx {
				continue
			}
			candidate := strings.TrimSpace(agent.PaneTarget)
			if candidate == "" {
				continue
			}
			if _, taken := used[candidate]; taken {
				continue
			}
			used[candidate] = struct{}{}
			target = candidate
			break
		}
		if target == "" {
			// No unconsumed record: fall back to the historical behavior so a
			// single-window session (where index and target are equivalent)
			// keeps working.
			target = autoRestartStuckPaneTarget(agents, paneIdx)
		}
		targets = append(targets, target)
	}
	return targets
}

// autoRestartStuckPaneOptions builds the restart request for one stuck pane.
//
// target must be the pane's unambiguous selector, not its bare index: the
// selector grammar resolves a bare N as *window* N on a multi-window session
// (tmux.PaneSelector.Matches), so passing an index there made respawn-pane -k
// kill every pane in an unrelated window while the response still reported the
// single index as restarted.
func autoRestartStuckPaneOptions(opts AutoRestartStuckOptions, paneIdx int, target string) RestartPaneOptions {
	if strings.TrimSpace(target) == "" {
		target = fmt.Sprintf("%d", paneIdx)
	}
	return RestartPaneOptions{
		Session: opts.Session,
		Panes:   []string{target},
		Config:  opts.Config,
	}
}

// PrintAutoRestartStuck outputs the auto-restart-stuck result as JSON.
// This is a thin wrapper around GetAutoRestartStuck() for CLI output.
func PrintAutoRestartStuck(ctx context.Context, opts AutoRestartStuckOptions) error {
	output, err := GetAutoRestartStuck(ctx, opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot auto-restart-stuck failed")
}

// ParseStuckThreshold parses a duration string for the stuck threshold.
// Accepts formats like "5m", "10m", "300s", "1h".
// Returns DefaultStuckThreshold if the input is empty.
func ParseStuckThreshold(s string) (time.Duration, error) {
	if s == "" {
		return DefaultStuckThreshold, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid threshold %q: %w (use e.g. 5m, 10m, 300s)", s, err)
	}
	if d < 30*time.Second {
		return 0, fmt.Errorf("threshold %v is too short (minimum 30s)", d)
	}
	return d, nil
}
