// Package robot provides machine-readable output for AI agents.
// health_oauth.go implements the --robot-health-oauth command for per-agent
// OAuth and rate-limit status detection. (bd-2plo3)
package robot

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// =============================================================================
// OAuth and Rate Limit Status API (bd-2plo3)
// =============================================================================

// OAuthStatus represents OAuth authentication status for an agent.
type OAuthStatus string

const (
	OAuthValid   OAuthStatus = "valid"
	OAuthExpired OAuthStatus = "expired"
	OAuthError   OAuthStatus = "error"
	OAuthUnknown OAuthStatus = "unknown"
)

// RateLimitStatus represents rate limit status for an agent.
type RateLimitStatus string

const (
	RateLimitOK      RateLimitStatus = "ok"
	RateLimitWarning RateLimitStatus = "warning" // 3+ limits in 5 minutes
	RateLimitLimited RateLimitStatus = "limited"
)

// RateLimitWarningThreshold is the number of rate limit events within the
// observation window required to escalate from OK to warning.
const RateLimitWarningThreshold = 3

// RateLimitWarningWindow is that observation window: recorded rate limits
// older than this no longer count toward a warning.
const RateLimitWarningWindow = 5 * time.Minute

// AgentOAuthHealth contains OAuth and rate limit status for a single agent.
type AgentOAuthHealth struct {
	Pane              int             `json:"pane"`
	AgentType         string          `json:"agent_type"`
	Provider          string          `json:"provider"` // claude, openai, gemini
	OAuthStatus       OAuthStatus     `json:"oauth_status"`
	OAuthError        string          `json:"oauth_error,omitempty"`
	RateLimitStatus   RateLimitStatus `json:"rate_limit_status"`
	RateLimitCount    int             `json:"rate_limit_count"`     // provider limits recorded in the last 5 minutes, at least 1 while this pane shows a refusal
	CooldownRemaining int             `json:"cooldown_remaining"`   // seconds, from the refusal this pane shows
	ResetHint         string          `json:"reset_hint,omitempty"` // provider text from the current refusal
	LastActivitySec   int             `json:"last_activity_sec"`
	ErrorCount        int             `json:"error_count"` // errors in last 5 minutes

	// RecordedCooldownRemaining is the seconds left on the cooldown the session
	// monitor recorded for this pane's provider in the project. It is
	// provider-wide, outlives the refusal that set it, and does not by itself
	// make this pane rate-limited.
	RecordedCooldownRemaining int `json:"recorded_cooldown_remaining"`
}

// OAuthHealthOutput is the response format for --robot-health-oauth=SESSION.
type OAuthHealthOutput struct {
	RobotResponse
	Session   string                       `json:"session"`
	CheckedAt time.Time                    `json:"checked_at"`
	Agents    []AgentOAuthHealth           `json:"agents"`
	Pools     map[string]OAuthProviderPool `json:"pools"`
	Summary   OAuthHealthSummary           `json:"summary"`
	// Display is the human-readable status block for TUI or log output.
	Display string `json:"display,omitempty"`
}

// OAuthProviderPool summarizes the rate-limit decision for all panes using a
// provider. HealthyPanesRemaining is intentionally pane-scoped: this command
// cannot prove which account a pane uses, so it must not mislabel pane health
// as account availability.
type OAuthProviderPool struct {
	Provider              string `json:"provider"`
	Panes                 []int  `json:"panes"`
	RateLimitedCount      int    `json:"rate_limited_count"`
	AllRateLimited        bool   `json:"all_rate_limited"`
	HealthyPanesRemaining int    `json:"healthy_panes_remaining"`
	Recommendation        string `json:"recommendation"`
	// RecordedCooldownRemaining is the longest recorded provider cooldown
	// among the pool's panes (see AgentOAuthHealth). Spawn pacing waits it
	// out; the counts and recommendation above come from the panes alone.
	RecordedCooldownRemaining int `json:"recorded_cooldown_remaining"`
}

// OAuthHealthSummary contains aggregate OAuth/rate limit status.
type OAuthHealthSummary struct {
	Total        int `json:"total"`
	OAuthValid   int `json:"oauth_valid"`
	OAuthExpired int `json:"oauth_expired"`
	OAuthError   int `json:"oauth_error"`
	// OAuthUnknown counts agents whose OAuth status could not be determined
	// from scraped pane output (no auth error, no confirming activity signal).
	// It is surfaced explicitly so "unknown" is never conflated with a healthy
	// "valid" agent: OAuthValid counts only confirmed-good agents, and
	// Total == OAuthValid+OAuthExpired+OAuthError+OAuthUnknown holds (ntm#207).
	OAuthUnknown  int `json:"oauth_unknown"`
	RateLimitOK   int `json:"rate_limit_ok"`
	RateLimitWarn int `json:"rate_limit_warn"`
	RateLimited   int `json:"rate_limited"`
}

// OAuthHealthOptions configures the health-oauth command.
type OAuthHealthOptions struct {
	Session string
}

// GetHealthOAuth collects per-agent OAuth and rate limit status for a session.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetHealthOAuth(session string) (*OAuthHealthOutput, error) {
	return GetHealthOAuthWithOptions(OAuthHealthOptions{Session: session})
}

// GetHealthOAuthWithOptions collects per-agent OAuth and rate limit status
// using the provided options.
func GetHealthOAuthWithOptions(opts OAuthHealthOptions) (*OAuthHealthOutput, error) {
	output := &OAuthHealthOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       opts.Session,
		CheckedAt:     time.Now().UTC(),
		Agents:        []AgentOAuthHealth{},
		Pools:         map[string]OAuthProviderPool{},
		Summary:       OAuthHealthSummary{},
	}

	// Check if session exists
	if !tmux.SessionExists(opts.Session) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' not found", opts.Session),
			ErrCodeSessionNotFound,
			"Use --robot-status to list available sessions",
		)
		return output, nil
	}

	// Get panes in the session
	panes, err := tmux.GetPanes(opts.Session)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInternalError,
			"Check tmux session state",
		)
		return output, nil
	}

	// Check OAuth/rate limit status for each agent pane
	recorded := sessionRateLimitTracker(opts.Session)
	for _, pane := range panes {
		agentType := detectAgentTypeFromPane(pane)
		if agentType == "user" || agentType == "unknown" {
			continue // Skip non-agent panes
		}

		agentHealth := getAgentOAuthHealth(pane, agentType, recorded)

		output.Agents = append(output.Agents, agentHealth)

		// Update summary
		output.Summary.Total++
		switch agentHealth.OAuthStatus {
		case OAuthValid:
			output.Summary.OAuthValid++
		case OAuthExpired:
			output.Summary.OAuthExpired++
		case OAuthError:
			output.Summary.OAuthError++
		case OAuthUnknown:
			output.Summary.OAuthUnknown++
		}
		switch agentHealth.RateLimitStatus {
		case RateLimitOK:
			output.Summary.RateLimitOK++
		case RateLimitWarning:
			output.Summary.RateLimitWarn++
		case RateLimitLimited:
			output.Summary.RateLimited++
		}
	}
	output.Pools = summarizeOAuthProviderPools(output.Agents)

	// Generate display string
	output.Display = FormatOAuthHealthDisplay(output)

	return output, nil
}

func summarizeOAuthProviderPools(agents []AgentOAuthHealth) map[string]OAuthProviderPool {
	pools := make(map[string]OAuthProviderPool)
	for _, agentHealth := range agents {
		provider := canonicalRobotProvider(agentHealth.Provider)
		pool := pools[provider]
		if pool.Provider == "" {
			pool.Provider = provider
			pool.Panes = []int{}
		}
		pool.Panes = append(pool.Panes, agentHealth.Pane)
		pool.RecordedCooldownRemaining = max(pool.RecordedCooldownRemaining, agentHealth.RecordedCooldownRemaining)
		if agentHealth.RateLimitStatus == RateLimitLimited {
			pool.RateLimitedCount++
		}
		if agentHealth.OAuthStatus == OAuthValid && agentHealth.RateLimitStatus != RateLimitLimited {
			pool.HealthyPanesRemaining++
		}
		pools[provider] = pool
	}

	for provider, pool := range pools {
		sort.Ints(pool.Panes)
		pool.AllRateLimited = len(pool.Panes) > 0 && pool.RateLimitedCount == len(pool.Panes)
		switch {
		case pool.AllRateLimited:
			pool.Recommendation = "rotate_provider"
		case pool.RateLimitedCount > 0:
			pool.Recommendation = "route_to_healthy_panes"
		default:
			pool.Recommendation = "continue"
		}
		pools[provider] = pool
	}
	return pools
}

// sessionRateLimitTracker loads the rate limits recorded for the session's
// project. The session monitor records each rate limit it detects in a pane
// against that pane's provider in <project>/.ntm/rate_limits.json, the same
// store spawn pacing waits on. Without a monitor manifest nothing has been
// recorded for the session, and an unreadable store is treated the same way:
// the visible frame remains the only evidence.
func sessionRateLimitTracker(session string) *ratelimit.RateLimitTracker {
	manifest, err := resilience.LoadManifest(session)
	if err != nil || manifest == nil || strings.TrimSpace(manifest.ProjectDir) == "" {
		return nil
	}
	tracker := ratelimit.NewRateLimitTracker(manifest.ProjectDir)
	if err := tracker.LoadFromDir(manifest.ProjectDir); err != nil {
		return nil
	}
	return tracker
}

// getAgentOAuthHealth determines OAuth and rate limit status for a single
// agent. recorded is the session's persisted rate-limit tracker, or nil when
// nothing was recorded for the session.
func getAgentOAuthHealth(pane tmux.Pane, agentType string, recorded *ratelimit.RateLimitTracker) AgentOAuthHealth {
	health := AgentOAuthHealth{
		Pane:            pane.Index,
		AgentType:       agentType,
		Provider:        agentTypeToProvider(agentType),
		OAuthStatus:     OAuthUnknown,
		RateLimitStatus: RateLimitOK,
	}

	// Get activity time
	activityTime, err := tmux.GetPaneActivity(pane.ID)
	if err == nil {
		health.LastActivitySec = int(time.Since(activityTime).Seconds())
	}

	// Capture recent output for OAuth/error detection
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := tmux.DefaultClient.CapturePaneFrameContext(ctx, pane.ID, 50)
	if err != nil {
		// A failed scrape cannot negate an already recorded cooldown.
		output = ""
	}

	output = stripANSI(output)
	outputLower := strings.ToLower(output)

	// Detect OAuth status from output patterns
	health.OAuthStatus, health.OAuthError = detectOAuthStatus(outputLower)

	// Transient provider refusals must belong to the visible frame. Preserve
	// blank rows until after clipping so old scrollback cannot re-enter it.
	visibleOutput := output
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeAntigravity {
		// This clears tool-owned rows without removing them, preserving both
		// ancestry from scrollback and the viewport's physical coordinates.
		visibleOutput = agent.AntigravityOutputOutsideToolResults(visibleOutput)
	}
	if pane.Height > 0 {
		visibleOutput = util.GetLastNLines(visibleOutput, pane.Height)
	}
	health.observeVisibleRateLimit(visibleOutput, pane.Width)

	// A recorded cooldown outlives the banner that caused it, and the tracker
	// is keyed by provider, not pane or account: a cooldown recorded from any
	// pane of this provider in the project is no evidence that this pane is
	// refused now, and a pane's recovery does not end it (spawn pacing keeps
	// waiting it out). Report it beside the pane's status, never as it, so
	// one refused pane cannot mark its healthy siblings limited.
	if recorded != nil {
		provider := ratelimit.NormalizeProvider(agentType)
		if remaining := recorded.CooldownRemaining(provider); remaining > 0 {
			health.RecordedCooldownRemaining = int(math.Ceil(remaining.Seconds()))
		}
		since := time.Now().Add(-RateLimitWarningWindow)
		recent := 0
		for _, event := range recorded.GetRecentEvents(provider, 0) {
			if event.Time.After(since) {
				recent++
			}
		}
		health.RateLimitCount = max(health.RateLimitCount, recent)
	}

	// Count errors in output
	health.ErrorCount = countErrorsInOutput(outputLower)

	// If rate limit count >= warning threshold, upgrade to warning
	if health.RateLimitStatus == RateLimitOK && health.RateLimitCount >= RateLimitWarningThreshold {
		health.RateLimitStatus = RateLimitWarning
	}

	return health
}

// agentTypeToProvider maps agent type to provider name.
func agentTypeToProvider(agentType string) string {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return "claude"
	case agent.AgentTypeCodex:
		return "openai"
	case agent.AgentTypeGemini, agent.AgentTypeAntigravity:
		// Antigravity (agy) authenticates through Google's OAuth, the same
		// provider as the legacy Gemini CLI.
		return "gemini"
	default:
		return "unknown"
	}
}

// detectOAuthStatus detects OAuth status from pane output.
func detectOAuthStatus(outputLower string) (OAuthStatus, string) {
	// Check for explicit authentication errors
	authErrorPatterns := []struct {
		pattern string
		status  OAuthStatus
		message string
	}{
		{"authentication failed", OAuthError, "authentication failed"},
		{"authentication error", OAuthError, "authentication error"},
		{"invalid api key", OAuthError, "invalid API key"},
		{"api key not found", OAuthError, "API key not found"},
		{"unauthorized", OAuthError, "unauthorized"},
		{"401", OAuthError, "HTTP 401"},
		{"token expired", OAuthExpired, "token expired"},
		{"session expired", OAuthExpired, "session expired"},
		{"please log in", OAuthExpired, "login required"},
		{"needs reauth", OAuthExpired, "needs reauthentication"},
		{"refresh token", OAuthExpired, "refresh token issue"},
	}

	for _, p := range authErrorPatterns {
		if strings.Contains(outputLower, p.pattern) {
			return p.status, p.message
		}
	}

	// If we see normal activity indicators, OAuth is likely valid
	validIndicators := []string{
		"thinking", "working", "reading", "writing",
		"searching", "executing", "analyzing",
	}
	for _, ind := range validIndicators {
		if strings.Contains(outputLower, ind) {
			return OAuthValid, ""
		}
	}

	return OAuthUnknown, ""
}

// observeVisibleRateLimit counts one refusal and reads its reset evidence from
// the same visible banner. Provider reset intervals can span several days.
func (health *AgentOAuthHealth) observeVisibleRateLimit(output string, paneWidth int) {
	banner := ratelimit.LiveRateLimitBanner(output, agent.AgentType(health.AgentType), paneWidth)
	if banner == "" {
		return
	}
	health.RateLimitStatus, health.RateLimitCount = RateLimitLimited, 1
	health.ResetHint = ratelimit.ExtractResetHint(banner)
	if interval, ok := strings.CutPrefix(strings.ToLower(health.ResetHint), "resets in "); ok {
		if duration, err := util.ParseDuration(interval); err == nil && duration > 0 {
			health.CooldownRemaining = int(min(duration/time.Second, time.Duration(math.MaxInt)))
		}
	}
}

// countErrorsInOutput counts error patterns in output.
func countErrorsInOutput(outputLower string) int {
	errorPatterns := []string{
		"error", "failed", "exception", "panic",
		"timeout", "connection refused",
	}

	count := 0
	for _, p := range errorPatterns {
		if strings.Contains(outputLower, p) {
			count++
		}
	}
	return count
}

// FormatOAuthHealthDisplay formats per-agent OAuth/rate-limit status
// for human-readable display (TUI or log output).
func FormatOAuthHealthDisplay(output *OAuthHealthOutput) string {
	if output == nil || len(output.Agents) == 0 {
		return "OAuth/Rate Status: (no agents)"
	}

	var b strings.Builder
	b.WriteString("OAuth/Rate Status:\n")
	for _, ag := range output.Agents {
		oauthIcon := oauthIcon(ag.OAuthStatus)
		rateLabel := rateLabel(ag.RateLimitStatus)
		lastAgo := formatLastActivity(ag.LastActivitySec)
		line := fmt.Sprintf("  %s-%d: OAuth=%s Rate=%-7s Last=%s",
			ag.AgentType, ag.Pane, oauthIcon, rateLabel, lastAgo)
		if ag.RateLimitStatus == RateLimitWarning || ag.RateLimitStatus == RateLimitLimited {
			line += fmt.Sprintf(" (rate-limit count: %d)", ag.RateLimitCount)
		}
		if ag.RecordedCooldownRemaining > 0 {
			line += fmt.Sprintf(" (recorded provider cooldown: %ds)", ag.RecordedCooldownRemaining)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// oauthIcon returns a compact icon string for the OAuth status.
func oauthIcon(s OAuthStatus) string {
	switch s {
	case OAuthValid:
		return "\u2713" // checkmark
	case OAuthExpired:
		return "EXP"
	case OAuthError:
		return "ERR"
	default:
		return "?"
	}
}

// rateLabel returns a compact label for the rate-limit status.
func rateLabel(s RateLimitStatus) string {
	switch s {
	case RateLimitOK:
		return "OK"
	case RateLimitWarning:
		return "WARN"
	case RateLimitLimited:
		return "LIMITED"
	default:
		return "?"
	}
}

// formatLastActivity converts seconds-ago into a human-readable duration.
func formatLastActivity(sec int) string {
	if sec < 0 {
		return "now"
	}
	if sec < 60 {
		return fmt.Sprintf("%ds ago", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm ago", sec/60)
	}
	return fmt.Sprintf("%dh ago", sec/3600)
}

// PrintHealthOAuth outputs per-agent OAuth and rate limit status for a session
// and returns the process exit code (0 on success, nonzero when the result
// reports success:false — see ExitCodeForResponse and ntm#207). The failure
// envelope is always emitted as JSON before returning so callers still receive
// the machine-readable payload.
func PrintHealthOAuth(session string) int {
	output, err := GetHealthOAuth(session)
	if err != nil {
		// GetHealthOAuth folds operational failures into the envelope and
		// returns a nil error; a non-nil error is an unexpected internal fault.
		response := NewErrorResponse(err, ErrCodeInternalError, "")
		return printLegacyRobotOutput(&response, response, 1, "robot OAuth health failed")
	}
	return printLegacyRobotOutput(output, output.RobotResponse, ExitCodeForResponse(output.RobotResponse), "robot OAuth health failed")
}
