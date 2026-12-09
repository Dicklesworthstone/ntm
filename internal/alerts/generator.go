package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/errsig"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Pre-compiled regexes for performance
var (
	// ansiRegex matches common ANSI escape sequences:
	// 1. CSI sequences: \x1b[ ... [a-zA-Z]
	// 2. OSC sequences: \x1b] ... \a or \x1b\
	ansiRegex = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\a\x1b]*(\a|\x1b\\)`)

	// errorPatterns decide whether a pane is generating an agent-error alert,
	// which is then promoted into aggregate session health. They therefore have
	// to distinguish a failure from a *discussion* of a failure: unanchored
	// keywords like `exception` and `timeout` turned a healthy reviewer pane
	// into three "agent_error" alerts and a degraded session while
	// --robot-health reported the same session healthy (ntm#299).
	//
	// Every pattern below is either anchored to the start of a line's content
	// (errsig.Anchored tolerates TUI/log decoration) or is a multi-token
	// runtime signature that prose does not produce.
	errorPatterns = []struct {
		pattern  *regexp.Regexp
		severity Severity
		msg      string
	}{
		{regexp.MustCompile(errsig.Anchored(`(?i:(?:[\w.-]+\s+)?[\w.-]*error)\s*:\s*\S`)), SeverityError, "Error detected in agent output"},
		{regexp.MustCompile(errsig.Anchored(`(?i:fatal(?:\s+error)?)\s*:\s*\S`)), SeverityCritical, "Fatal error in agent"},
		{regexp.MustCompile(errsig.Anchored(`(?i:panic):\s`)), SeverityCritical, "Panic in agent"},
		{regexp.MustCompile(errsig.Anchored(`(?i:failed)\b(?:\s+to\b|\s+with\b|\s*[:.]|\s*$)`)), SeverityWarning, "Operation failed in agent"},
		{regexp.MustCompile(errsig.NonzeroExitPattern), SeverityWarning, "Nonzero exit in agent output"},
		{regexp.MustCompile(errsig.Anchored(`(?i:[\w.]*exception)\s*:\s*\S`)), SeverityError, "Exception in agent"},
		{regexp.MustCompile(errsig.Anchored(`(?i:traceback)\b`)), SeverityError, "Exception traceback detected"},
		{regexp.MustCompile(errsig.Anchored(`(?i:permission denied)\b`) + `|(?i):\s*permission denied\b`), SeverityError, "Permission denied error"},
		{regexp.MustCompile(`(?i)\bconnection refused\b`), SeverityWarning, "Connection refused"},
		{regexp.MustCompile(`(?i)\b(?:connection|request|operation|read|write|handshake|dial|deadline)\s+timed?\s*out\b|(?i)\bcontext deadline exceeded\b|(?i)\bi/o timeout\b|(?i)\betimedout\b|` + errsig.Anchored(`(?i:timeout|timed\s+out)\b`)), SeverityWarning, "Timeout detected"},
		{regexp.MustCompile(errsig.FatalSignalPattern), SeverityCritical, "Fatal signal in agent"},
	}

	// rateLimitPatterns follow the same contract. A bare "429" is not evidence:
	// it appears inside SHA-256 digests, IDs and byte counts, and classifying
	// those as provider rate limits walled off working agents (ntm#299).
	rateLimitPatterns = []*regexp.Regexp{
		regexp.MustCompile(errsig.Anchored(`(?i:rate[\s_-]?limit)`) + `|(?i)\brate[\s_-]?limits?\s+(?:exceeded|reached)\b|(?i)\brate_limit_error\b|(?i)\b(?:hit|hitting|reached)\s+(?:the\s+|a\s+|your\s+)?rate[\s_-]?limit\b`),
		regexp.MustCompile(`(?i)\btoo many requests\b`),
		regexp.MustCompile(errsig.HTTPStatus("429", "too many requests", "rate limit")),
		regexp.MustCompile(`(?i)\bquota exceeded\b`),
		regexp.MustCompile(`(?i)\b(?:being|is|was|are|were|got|getting)\s+throttled\b|(?i)\bthrottl(?:ed|ing)\s+(?:detected|active|by)\b|` + errsig.Anchored(`(?i:throttl(?:ed|ing))\b`)),
	}
)

// Generator creates alerts from system state analysis
type Generator struct {
	config Config
}

// NewGenerator creates a new alert generator with the given config
func NewGenerator(cfg Config) *Generator {
	return &Generator{config: cfg}
}

// GenerateAll analyzes the current system state and returns all detected alerts
// plus a list of sources that failed to check (to prevent false resolution).
// ctx bounds every tmux, br and bv call; a check that ctx cut short reports
// its source failed rather than judging from the calls it refused.
func (g *Generator) GenerateAll(ctx context.Context) ([]Alert, []string) {
	if !g.config.Enabled {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var alerts []Alert
	var failed []string

	// Without output-change evidence this run cannot tell a quiet pane from
	// a recovered one, so it must leave agent_stuck alerts as last judged
	// rather than clear them.
	if g.config.AgentStuckMinutes > 0 && !g.judgesStuck() {
		failed = append(failed, stuckAlertSourceRoot)
	}

	// Check agent states
	if agentAlerts, failedSources, err := g.checkAgentStates(ctx); err != nil {
		failed = append(failed, "agents", stuckAlertSourceRoot)
	} else {
		alerts = append(alerts, agentAlerts...)
		if len(failedSources) > 0 {
			failed = append(failed, failedSources...)
		}
	}

	// Check disk space
	if alert, err := g.checkDiskSpace(); err != nil {
		failed = append(failed, "disk")
	} else if alert != nil {
		alerts = append(alerts, *alert)
	}

	// Check bead state
	beadAlerts, beadErr := g.checkBeadState(ctx)
	alerts = append(alerts, beadAlerts...)
	if beadErr != nil {
		failed = append(failed, "beads")
	}

	return alerts, failed
}

// DeadlineAsCancel derives a context for tmux calls made under ctx's
// deadline when that deadline is NTM's own budget (a projection refresh's, a
// collection share of it, an alert read's), not a verdict on tmux. It ends
// when ctx ends, but as a cancellation: tmux's circuit breaker counts an
// expired deadline as a sick server, so a budget that ended mid-scan, failing
// every call in flight and every call still issued, opened the process-wide
// breaker and refused the very command the refresh ran for. A deadline set on
// the derived context itself (one call's own timeout) still expires as a
// deadline, which the breaker counts. stop releases it.
func DeadlineAsCancel(ctx context.Context) (derived context.Context, stop context.CancelFunc) {
	derived, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopAfter := context.AfterFunc(ctx, cancel)
	return derived, func() {
		stopAfter()
		cancel()
	}
}

// checkAgentStates analyzes tmux panes for stuck, crashed, or error states
func (g *Generator) checkAgentStates(ctx context.Context) ([]Alert, []string, error) {
	// ctx's deadline is the caller's budget: tmux calls see its end as a
	// cancellation, and none is issued once it has ended. A capture's own
	// timeout still expires as a deadline.
	tmuxCtx, stop := DeadlineAsCancel(ctx)
	defer stop()
	sessions, err := tmux.ListSessionsContext(tmuxCtx)
	if err != nil {
		return nil, nil, err
	}

	alerts, failedSources := g.scanAgentSessions(
		sessions,
		func(session string) ([]tmux.Pane, error) {
			if err := tmuxCtx.Err(); err != nil {
				return nil, err
			}
			return tmux.GetPanesContext(tmuxCtx, session)
		},
		func(target string, lines int) (string, error) {
			if err := tmuxCtx.Err(); err != nil {
				return "", err
			}
			captureCtx, cancel := context.WithTimeout(tmuxCtx, tmux.DefaultCommandTimeout)
			defer cancel()
			return tmux.CapturePaneOutputContext(captureCtx, target, lines)
		},
	)
	// Once ctx ends every remaining listing and capture is refused, and a
	// refused capture reads as a crashed pane. None of this scan's verdicts
	// can be told apart from those, so the whole agent family is unchecked.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return alerts, failedSources, nil
}

func (g *Generator) scanAgentSessions(
	sessions []tmux.Session,
	getPanes func(string) ([]tmux.Pane, error),
	capturePaneOutput func(string, int) (string, error),
) ([]Alert, []string) {
	var alerts []Alert
	failedSources := make([]string, 0)
	failedSet := make(map[string]bool)

	for _, sess := range sessions {
		// Filter by session if configured
		if g.config.SessionFilter != "" && sess.Name != g.config.SessionFilter {
			continue
		}

		markFailed := func(source string) {
			if !failedSet[source] {
				failedSet[source] = true
				failedSources = append(failedSources, source)
			}
		}

		panes, err := getPanes(sess.Name)
		if err != nil {
			markFailed(agentAlertSource(sess.Name))
			if g.judgesStuck() {
				markFailed(stuckAlertSource(sess.Name))
			}
			slog.Warn("failed to list panes during alert generation", "session", sess.Name, "error", err)
			continue
		}

		contextUsage := g.paneContextUsage(sess.Name, panes)

		for _, pane := range panes {
			if pane.Type == tmux.AgentUser || pane.IsServicePane() {
				continue
			}
			if alert := g.contextWarning(sess.Name, pane, contextUsage); alert != nil {
				alerts = append(alerts, *alert)
			}

			// Capture pane output for analysis
			output, err := capturePaneOutput(pane.ID, 50)
			if err != nil {
				// If we can't capture, the pane may have crashed
				alerts = append(alerts, Alert{
					ID:         generateAlertID(AlertAgentCrashed, sess.Name, pane.ID),
					Type:       AlertAgentCrashed,
					Severity:   SeverityError,
					Source:     agentAlertSource(sess.Name),
					Message:    fmt.Sprintf("Cannot capture output from pane %s (may have crashed)", pane.ID),
					Session:    sess.Name,
					Pane:       pane.ID,
					CreatedAt:  time.Now(),
					LastSeenAt: time.Now(),
					Count:      1,
				})
				// Without a capture this run cannot read the pane's state
				// or output, so it keeps the last agent_stuck judgement
				// rather than raising or clearing one on no evidence.
				if g.judgesStuck() {
					markFailed(stuckAlertSource(sess.Name))
				}
				continue
			}

			if alert, observed := g.detectStuck(sess.Name, pane, output, time.Now()); alert != nil {
				alerts = append(alerts, *alert)
			} else if !observed {
				markFailed(stuckAlertSource(sess.Name))
			}

			// Strip ANSI and analyze
			cleanOutput := stripANSI(output)
			lines := strings.Split(cleanOutput, "\n")

			// Check for error patterns
			if alert := g.detectErrorState(sess.Name, pane, lines); alert != nil {
				alerts = append(alerts, *alert)
			}

			// Check for rate limiting
			if alert := g.detectRateLimit(sess.Name, pane, lines); alert != nil {
				alerts = append(alerts, *alert)
			}
		}
	}

	return alerts, failedSources
}

// paneContextUsage asks the injected usage source about one session's panes.
// It returns nil when context warnings are off: no source, or no positive
// threshold.
func (g *Generator) paneContextUsage(session string, panes []tmux.Pane) map[string]float64 {
	if g.config.PaneContextUsage == nil || g.config.ContextWarningThreshold <= 0 {
		return nil
	}
	return g.config.PaneContextUsage(session, panes)
}

// contextWarning raises a warning for an agent pane whose context usage has
// reached alerts.context_warning_threshold. It is keyed by session and pane
// under the session's agent source, so the tracker resolves it once usage
// drops (after a rotation or compaction) instead of leaving it stale.
func (g *Generator) contextWarning(session string, pane tmux.Pane, usage map[string]float64) *Alert {
	pct, ok := usage[pane.ID]
	threshold := g.config.ContextWarningThreshold
	if !ok || pct < threshold {
		return nil
	}
	label := strings.TrimSpace(pane.Title)
	if label == "" {
		label = pane.ID
	}
	now := time.Now()
	return &Alert{
		ID:       generateAlertID(AlertContextWarning, session, pane.ID),
		Type:     AlertContextWarning,
		Severity: SeverityWarning,
		Source:   agentAlertSource(session),
		Message:  fmt.Sprintf("Agent %s is at %.0f%% of its context window (warning threshold %.0f%%)", label, pct, threshold),
		Session:  session,
		Pane:     pane.ID,
		Context: map[string]interface{}{
			"context_percent":   pct,
			"threshold_percent": threshold,
		},
		CreatedAt:  now,
		LastSeenAt: now,
		Count:      1,
	}
}

func agentAlertSource(session string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return "agents"
	}
	return "agents:" + session
}

// stuckAlertSourceRoot is the source family of agent_stuck alerts. They are
// kept apart from a session's other agent alerts because only a generator
// holding output-change evidence (Config.PaneOutputQuietSince) can judge
// them; any other run reports the family unchecked, so the tracker keeps the
// last judgement instead of clearing it.
const stuckAlertSourceRoot = "agent_stuck"

func stuckAlertSource(session string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return stuckAlertSourceRoot
	}
	return stuckAlertSourceRoot + ":" + session
}

// alertScope is what a generation's verdict on one alert type depends on.
type alertScope int

const (
	// scopeHost: read from the whole tmux server and judged by rules no
	// setting changes (a failed capture, an error or rate-limit line), so
	// every project's generation reaches the same verdict.
	scopeHost alertScope = iota + 1
	// scopeHostConfigured: read from the whole tmux server but judged
	// against settings a project's [alerts] may override
	// (agent_stuck_minutes, context_warning_threshold). A generation with
	// another project's settings can miss an alert that still holds.
	scopeHostConfigured
	// scopeProject: read from the generation's own project directory (its
	// disk, its tracker).
	scopeProject
)

// periodicAlertSource names the source GenerateAll files an alert of
// alertType for session under, for the types it re-checks on every run, and
// what its verdict depends on. ok is false for types GenerateAll never raises
// (rotation, compaction and robot-published alerts), whose absence from a run
// proves nothing.
func periodicAlertSource(alertType AlertType, session string) (source string, scope alertScope, ok bool) {
	switch alertType {
	case AlertAgentStuck:
		return stuckAlertSource(session), scopeHostConfigured, true
	case AlertContextWarning:
		return agentAlertSource(session), scopeHostConfigured, true
	case AlertAgentCrashed, AlertAgentError, AlertRateLimit:
		return agentAlertSource(session), scopeHost, true
	case AlertDiskLow:
		return "disk", scopeProject, true
	case AlertBeadStale, AlertDependencyCycle:
		return "beads", scopeProject, true
	default:
		return "", 0, false
	}
}

// judgesStuck reports whether this run decides agent_stuck: the check is on
// (agent_stuck_minutes > 0) and output-change evidence was supplied.
func (g *Generator) judgesStuck() bool {
	return g.config.AgentStuckMinutes > 0 && g.config.PaneOutputQuietSince != nil
}

// detectStuck raises agent_stuck for a pane that reads as busy but whose
// output has not changed for alerts.agent_stuck_minutes.
//
// The quiet time is the pane's own: it comes from PaneOutputQuietSince,
// which compares this capture with the pane's durable output-change record,
// not from tmux's window-wide activity clock. The state is read by the same
// canonical detector the status observer behind --robot-is-working and
// assignment uses, given that quiet time as the pane's activity clock. A pane
// at its idle prompt is waiting for work, which is a normal state, not a stuck
// one; a pane in error or rate-limited already has its own alert. A pane
// parked on an interactive gate (a workspace trust dialog, Claude's /usage
// overlay or LSP recommendation, a login or onboarding screen) is waiting for
// a human answer, which a restart cannot give: the detector reads those as
// unknown, but they are not stuck either. A working or unknown state with
// frozen output is what stuck means. observed is false only when the output
// record could not be read for this pane.
func (g *Generator) detectStuck(session string, pane tmux.Pane, output string, now time.Time) (alert *Alert, observed bool) {
	if !g.judgesStuck() {
		return nil, true
	}
	minutes := g.config.AgentStuckMinutes
	since, ok := g.config.PaneOutputQuietSince(session, pane, output)
	if !ok {
		return nil, false
	}
	quiet := now.Sub(since)
	if quiet < time.Duration(minutes)*time.Minute {
		return nil, true
	}
	if _, gated := agentpkg.DetectInteractiveGate(output, pane.Width); gated {
		return nil, true
	}
	reading := status.NewDetector().AnalyzeAtWithGeometry(pane.ID, pane.Title, string(pane.Type), output, since, now, pane.Width, pane.Height)
	switch reading.State {
	case status.StateIdle, status.StateError:
		return nil, true
	}
	label := strings.TrimSpace(pane.Title)
	if label == "" {
		label = pane.ID
	}
	quietMinutes := int(quiet / time.Minute)
	return &Alert{
		ID:       generateAlertID(AlertAgentStuck, session, pane.ID),
		Type:     AlertAgentStuck,
		Severity: SeverityWarning,
		Source:   stuckAlertSource(session),
		Message:  fmt.Sprintf("Agent %s reads as %s but has produced no new output for %d min (threshold %d min)", label, reading.State, quietMinutes, minutes),
		Session:  session,
		Pane:     pane.ID,
		Context: map[string]interface{}{
			"pane_state":        string(reading.State),
			"quiet_since":       since.UTC().Format(time.RFC3339),
			"quiet_minutes":     quietMinutes,
			"threshold_minutes": minutes,
			"agent_type":        string(pane.Type),
		},
		CreatedAt:  now,
		LastSeenAt: now,
		Count:      1,
	}, true
}

// detectErrorState checks pane output for error patterns
func (g *Generator) detectErrorState(session string, pane tmux.Pane, lines []string) *Alert {
	// Claude Code prints its own tool results inline: "⎿  Error: Exit code 1"
	// for a grep with no match, compiler and test output for a failing build.
	// While a live spinner or a completed turn is the newest marker, those
	// lines are the agent's work, not the agent failing. A terminal error
	// marker, or no marker at all (the CLI exited to a shell), still alerts.
	if agentpkg.AgentType(pane.Type).Canonical() == agentpkg.AgentTypeClaudeCode {
		switch agentpkg.DetectClaudeTurnState(strings.Join(lines, "\n"), pane.Width) {
		case agentpkg.ClaudeTurnWorking, agentpkg.ClaudeTurnEnded:
			return nil
		}
	}

	// Check last N lines for patterns — return the highest-severity match
	checkLines := lines
	if len(checkLines) > 20 {
		checkLines = checkLines[len(checkLines)-20:]
	}

	var best *Alert
	bestRank := 0

	for _, line := range checkLines {
		for _, ep := range errorPatterns {
			if ep.pattern.MatchString(line) {
				rank := severityRank(ep.severity)
				if rank > bestRank {
					bestRank = rank
					best = &Alert{
						ID:         generateAlertID(AlertAgentError, session, pane.ID),
						Type:       AlertAgentError,
						Severity:   ep.severity,
						Source:     agentAlertSource(session),
						Message:    ep.msg,
						Session:    session,
						Pane:       pane.ID,
						Context:    map[string]interface{}{"matched_line": truncateString(line, 200)},
						CreatedAt:  time.Now(),
						LastSeenAt: time.Now(),
						Count:      1,
					}
				}
			}
		}
	}

	return best
}

// detectRateLimit checks for rate limiting patterns
func (g *Generator) detectRateLimit(session string, pane tmux.Pane, lines []string) *Alert {
	checkLines := lines
	if len(checkLines) > 20 {
		checkLines = checkLines[len(checkLines)-20:]
	}

	for _, line := range checkLines {
		for _, pattern := range rateLimitPatterns {
			if pattern.MatchString(line) {
				msg := "Rate limiting detected"
				guidance := ""

				// Codex-specific guidance (bd-3qoly)
				if pane.Type.Canonical() == agentpkg.AgentTypeCodex {
					msg = "Codex (OpenAI) rate limiting detected"
					guidance = "New cod launches are paused automatically. " +
						"Claude and Gemini agents continue unaffected. " +
						"Consider reducing concurrent Codex panes or waiting for quota reset. " +
						"Check throttle status with: ntm --robot-status"
				}

				ctx := map[string]interface{}{
					"matched_line": truncateString(line, 200),
					"agent_type":   string(pane.Type),
				}
				if guidance != "" {
					ctx["guidance"] = guidance
				}

				return &Alert{
					ID:         generateAlertID(AlertRateLimit, session, pane.ID),
					Type:       AlertRateLimit,
					Severity:   SeverityWarning,
					Source:     agentAlertSource(session),
					Message:    msg,
					Session:    session,
					Pane:       pane.ID,
					Context:    ctx,
					CreatedAt:  time.Now(),
					LastSeenAt: time.Now(),
					Count:      1,
				}
			}
		}
	}

	return nil
}

// checkDiskSpace is implemented in platform-specific files:
// - generator_unix.go for Unix systems (Linux, macOS, *BSD) via syscall.Statfs
// - generator_windows.go for Windows via golang.org/x/sys/windows.GetDiskFreeSpaceEx
// - generator_other.go for genuinely unsupported platforms (Plan 9, JS, wasip1)
//   where it returns (nil, nil) so the alert generator treats disk-space as healthy.

// buildDiskSpaceAlert constructs a low-disk-space Alert from a measured
// free-space figure and the path that was checked. Shared between
// platform-specific implementations of checkDiskSpace so threshold logic,
// severity selection, and Alert shape stay identical across operating systems.
//
// freeGB is the free space available to the calling user, in GB.
// checkPath is the directory or volume that was measured.
// Returns nil when free space is at or above the configured threshold.
func (g *Generator) buildDiskSpaceAlert(freeGB float64, checkPath string) *Alert {
	if freeGB >= g.config.DiskLowThresholdGB {
		return nil
	}

	severity := SeverityWarning
	if freeGB < 1.0 {
		severity = SeverityCritical
	}

	return &Alert{
		ID:       generateAlertID(AlertDiskLow, "", ""),
		Type:     AlertDiskLow,
		Severity: severity,
		Source:   "disk",
		Message:  fmt.Sprintf("Low disk space: %.1f GB remaining on %s", freeGB, checkPath),
		Context: map[string]interface{}{
			"free_gb":      freeGB,
			"threshold_gb": g.config.DiskLowThresholdGB,
			"path":         checkPath,
		},
		CreatedAt:  time.Now(),
		LastSeenAt: time.Now(),
		Count:      1,
	}
}

// checkBeadState analyzes beads for stale in-progress items and dependency cycles
func (g *Generator) checkBeadState(ctx context.Context) ([]Alert, error) {
	var (
		alerts []Alert
		errs   []error
	)

	// Check for stale in-progress beads
	staleAlerts, err := g.checkStaleBeads(ctx)
	alerts = append(alerts, staleAlerts...)
	if err != nil {
		errs = append(errs, err)
	}

	// Check for dependency cycles (use bv if available)
	cycleAlert, err := g.checkDependencyCycles(ctx)
	if cycleAlert != nil {
		alerts = append(alerts, *cycleAlert)
	}
	if err != nil {
		errs = append(errs, err)
	}

	return alerts, errors.Join(errs...)
}

func isBeadsToolUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, bv.ErrNotInstalled) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "executable file not found") ||
		strings.Contains(lower, "no .beads") ||
		strings.Contains(lower, "beads directory not found") ||
		strings.Contains(lower, "not a beads")
}

// checkStaleBeads finds in-progress beads that haven't been updated recently
func (g *Generator) checkStaleBeads(ctx context.Context) ([]Alert, error) {
	var alerts []Alert

	wd := g.config.ProjectsDir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			slog.Warn("checkStaleBeads: failed to get working directory", "error", err)
			return nil, err
		}
	}
	// Get all in-progress beads (limit 100)
	beads, err := bv.GetInProgressListContext(ctx, wd, 100)
	if err != nil {
		if isBeadsToolUnavailableError(err) {
			return nil, nil
		}
		slog.Warn("failed to check stale in-progress beads", "tool", "br", "error", err)
		return nil, err
	}

	staleThreshold := time.Duration(g.config.BeadStaleHours) * time.Hour
	now := time.Now()

	for _, bead := range beads {
		if now.Sub(bead.UpdatedAt) > staleThreshold {
			alerts = append(alerts, Alert{
				ID:       generateAlertID(AlertBeadStale, "", bead.ID),
				Type:     AlertBeadStale,
				Severity: SeverityWarning,
				Source:   "beads",
				Message:  fmt.Sprintf("Bead %s has been in_progress for >%d hours without update", bead.ID, g.config.BeadStaleHours),
				BeadID:   bead.ID,
				Context: map[string]interface{}{
					"title":        bead.Title,
					"assignee":     bead.Assignee,
					"last_updated": bead.UpdatedAt.Format(time.RFC3339),
					"hours_since":  int(now.Sub(bead.UpdatedAt).Hours()),
				},
				CreatedAt:  time.Now(),
				LastSeenAt: time.Now(),
				Count:      1,
			})
		}
	}

	return alerts, nil
}

// checkDependencyCycles uses bv to detect cycles in the dependency graph
func (g *Generator) checkDependencyCycles(ctx context.Context) (*Alert, error) {
	wd := g.config.ProjectsDir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			slog.Warn("checkDependencyCycles: failed to get working directory", "error", err)
			return nil, err
		}
	}
	// Run bv --robot-insights and check for cycles
	insights, err := bv.GetInsightsContext(ctx, wd)
	if err != nil {
		// Silently skip when bv is not installed; propagate real errors so tracker
		// treats "beads" as failed instead of falsely resolving active bead alerts.
		if isBeadsToolUnavailableError(err) {
			return nil, nil
		}
		slog.Warn("failed to check dependency cycles", "tool", "bv", "error", err)
		return nil, err
	}

	if len(insights.Cycles) > 0 {
		cycleNodes := make([]string, 0)
		for _, cycle := range insights.Cycles {
			cycleNodes = append(cycleNodes, strings.Join(cycle, " -> "))
		}

		return &Alert{
			ID:       generateAlertID(AlertDependencyCycle, "", ""),
			Type:     AlertDependencyCycle,
			Severity: SeverityError,
			Source:   "beads",
			Message:  fmt.Sprintf("Dependency cycle detected: %d cycle(s) found", len(insights.Cycles)),
			Context: map[string]interface{}{
				"cycle_count": len(insights.Cycles),
				"cycles":      cycleNodes,
			},
			CreatedAt:  time.Now(),
			LastSeenAt: time.Now(),
			Count:      1,
		}, nil
	}

	return nil, nil
}

// generateAlertID creates a deterministic ID for deduplication
func generateAlertID(alertType AlertType, session, pane string) string {
	data := fmt.Sprintf("%s:%s:%s", alertType, session, pane)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:8])
}

// stripANSI removes ANSI escape sequences from text
func stripANSI(s string) string {
	return ansiRegex.ReplaceAllString(s, "")
}

// truncateString truncates a string to maxLen bytes with ellipsis, respecting UTF-8 boundaries.
func truncateString(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return "..."[:maxLen]
	}
	// Find the last rune boundary that allows for "..." suffix within maxLen bytes.
	targetLen := maxLen - 3
	prevI := 0
	for i := range s {
		if i > targetLen {
			return s[:prevI] + "..."
		}
		prevI = i
	}
	// All rune starts fit within targetLen
	return s[:prevI] + "..."
}
