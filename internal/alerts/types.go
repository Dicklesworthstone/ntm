// Package alerts provides alert generation and tracking for NTM.
// Alerts surface problems proactively so orchestrators can react.
package alerts

import (
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// AlertType identifies the category of alert
type AlertType string

const (
	// AlertAgentStuck indicates an agent that reads as busy (working, or a
	// state the detector cannot tell) but has produced no new output for the
	// configured duration. An agent idle at its prompt is not stuck.
	AlertAgentStuck AlertType = "agent_stuck"
	// AlertAgentCrashed indicates the agent's pane process has exited
	AlertAgentCrashed AlertType = "agent_crashed"
	// AlertAgentError indicates an error state detected in agent output
	AlertAgentError AlertType = "agent_error"
	// AlertHighCPU indicates excessive CPU consumption (reserved for future)
	AlertHighCPU AlertType = "high_cpu"
	// AlertDiskLow indicates low disk space on the system
	AlertDiskLow AlertType = "disk_low"
	// AlertBeadStale indicates an in-progress bead with no recent activity
	AlertBeadStale AlertType = "bead_stale"
	// AlertMailBacklog indicates many unread messages for an agent
	AlertMailBacklog AlertType = "mail_backlog"
	// AlertDependencyCycle indicates a cycle in bead dependencies
	AlertDependencyCycle AlertType = "dependency_cycle"
	// AlertRateLimit indicates rate limiting detected in agent output
	AlertRateLimit AlertType = "rate_limit"
	// AlertFileConflict indicates a file reservation conflict was detected
	AlertFileConflict AlertType = "file_conflict"

	// AlertContextWarning indicates an agent is approaching context threshold
	AlertContextWarning AlertType = "context_warning"
	// AlertRotationStarted indicates a context rotation has begun
	AlertRotationStarted AlertType = "rotation_started"
	// AlertRotationComplete indicates a context rotation completed successfully
	AlertRotationComplete AlertType = "rotation_complete"
	// AlertRotationFailed indicates a context rotation failed
	AlertRotationFailed AlertType = "rotation_failed"

	// AlertCompactionTriggered indicates proactive compaction was triggered
	AlertCompactionTriggered AlertType = "compaction_triggered"
	// AlertCompactionComplete indicates compaction completed successfully
	AlertCompactionComplete AlertType = "compaction_complete"
	// AlertCompactionFailed indicates compaction failed
	AlertCompactionFailed AlertType = "compaction_failed"

	// AlertQuotaWarning indicates API usage approaching quota threshold
	AlertQuotaWarning AlertType = "quota_warning"
	// AlertQuotaCritical indicates API usage at or exceeding quota
	AlertQuotaCritical AlertType = "quota_critical"
)

// Severity indicates the urgency of an alert
type Severity string

const (
	// SeverityInfo is for informational alerts
	SeverityInfo Severity = "info"
	// SeverityWarning is for conditions that may need attention
	SeverityWarning Severity = "warning"
	// SeverityError is for conditions that likely need intervention
	SeverityError Severity = "error"
	// SeverityCritical is for conditions requiring immediate action
	SeverityCritical Severity = "critical"
)

// Alert represents a detected problem condition
type Alert struct {
	// ID is a unique identifier for this alert instance
	ID string `json:"id"`
	// Type categorizes the alert
	Type AlertType `json:"type"`
	// Severity indicates urgency
	Severity Severity `json:"severity"`
	// Source indicates the origin/check that generated this alert
	Source string `json:"source,omitempty"`
	// Message is a human-readable description
	Message string `json:"message"`
	// Session is the tmux session this alert relates to (if applicable)
	Session string `json:"session,omitempty"`
	// Pane is the specific pane involved (if applicable)
	Pane string `json:"pane,omitempty"`
	// BeadID is the bead this alert relates to (if applicable)
	BeadID string `json:"bead_id,omitempty"`
	// Context provides additional structured data about the alert
	Context map[string]interface{} `json:"context,omitempty"`
	// CreatedAt is when the alert was first detected
	CreatedAt time.Time `json:"created_at"`
	// ResolvedAt is when the alert condition was no longer detected
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	// LastSeenAt is when the condition was last observed (for ongoing alerts)
	LastSeenAt time.Time `json:"last_seen_at"`
	// Count tracks how many times this alert has been refreshed
	Count int `json:"count"`
}

// Duration returns how long the alert has been active
func (a *Alert) Duration() time.Duration {
	if a.ResolvedAt != nil {
		return a.ResolvedAt.Sub(a.CreatedAt)
	}
	return time.Since(a.CreatedAt)
}

// Config holds configuration for alert thresholds
type Config struct {
	// AgentStuckMinutes is how long a busy agent may go without new output
	// before alerting
	AgentStuckMinutes int `toml:"agent_stuck_minutes" json:"agent_stuck_minutes"`
	// DiskLowThresholdGB is minimum free disk space before alerting
	DiskLowThresholdGB float64 `toml:"disk_low_threshold_gb" json:"disk_low_threshold_gb"`
	// MailBacklogThreshold is the unread count at which one agent's inbox is
	// a backlog; 0 disables the check. The generator raises no mail alert
	// itself: the projection refresh's coordination problems and
	// --robot-inspect-coordination apply it (adapters.MailBacklogThreshold).
	MailBacklogThreshold int `toml:"mail_backlog_threshold" json:"mail_backlog_threshold"`
	// BeadStaleHours is how long an in-progress bead can be inactive
	BeadStaleHours int `toml:"bead_stale_hours" json:"bead_stale_hours"`
	// ResolvedPruneMinutes is how long to keep resolved alerts
	ResolvedPruneMinutes int `toml:"resolved_prune_minutes" json:"resolved_prune_minutes"`
	// Enabled controls whether alert generation is active
	Enabled bool `toml:"enabled" json:"enabled"`
	// ProjectsDir is the base directory for projects (used for disk space check and bead analysis)
	ProjectsDir string `json:"projects_dir,omitempty"`
	// SessionFilter restricts agent checks to a specific session (runtime only)
	SessionFilter string `json:"session_filter,omitempty"`
	// ContextWarningThreshold is the context usage percentage that triggers a warning (0-100)
	ContextWarningThreshold float64 `toml:"context_warning_threshold" json:"context_warning_threshold,omitempty"`
	// PaneContextUsage reports the context-window usage percent (0-100) of a
	// session's agent panes, keyed by pane ID; panes without a reading are
	// absent. internal/robot supplies it from transcript attribution, which
	// this package cannot import (cycle via internal/context). Without it no
	// context warning is generated.
	PaneContextUsage func(session string, panes []tmux.Pane) map[string]float64 `toml:"-" json:"-"`
	// PaneOutputQuietSince folds one freshly captured pane output into the
	// pane's durable output-change record and reports the time from which
	// that output has been unchanged. ok is false when no record could be
	// read. internal/robot supplies it from the runtime store's
	// output-sequence watermarks (#246), the only pane-local activity
	// evidence that survives across processes (tmux's #{window_activity} is
	// shared by every pane in a window). Without it the generator cannot judge
	// agent_stuck_minutes, so it neither raises nor clears agent_stuck alerts.
	PaneOutputQuietSince func(session string, pane tmux.Pane, output string) (since time.Time, ok bool) `toml:"-" json:"-"`
}

// DefaultConfig returns sensible default alert thresholds
func DefaultConfig() Config {
	return Config{
		AgentStuckMinutes:       5,
		DiskLowThresholdGB:      5.0,
		MailBacklogThreshold:    10,
		BeadStaleHours:          24,
		ResolvedPruneMinutes:    60,
		Enabled:                 true,
		ContextWarningThreshold: 75.0, // Warn at 75% context usage
	}
}

// AlertSummary provides aggregate statistics about alerts
type AlertSummary struct {
	TotalActive   int            `json:"total_active"`
	TotalResolved int            `json:"total_resolved"`
	BySeverity    map[string]int `json:"by_severity"`
	ByType        map[string]int `json:"by_type"`
}
