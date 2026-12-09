package adapters

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
)

// AlertsAdapter runs the alert generator and publishes the tracker's active
// alerts as the batch's AlertsSection. It is the producer the aggregator's
// incident promotion (mergeSignalBatch) reads: without it every refresh
// carried an empty section and no alert ever became an incident.
type AlertsAdapter struct {
	config alerts.Config
}

// NewAlertsAdapter constructs an adapter over the alert generator configured
// by cfg (thresholds plus the evidence sources internal/robot injects).
func NewAlertsAdapter(cfg alerts.Config) *AlertsAdapter {
	return &AlertsAdapter{config: cfg}
}

// Name returns the adapter identifier; source health and degraded features
// ("alerts" -> alerts_section, incident_detection) are keyed by it.
func (a *AlertsAdapter) Name() string {
	return "alerts"
}

// Available reports whether a collection can run. The generator reads local
// state (tmux, disk, the tracker) and reports its own failed checks, so it is
// available whenever alerting is enabled and the caller has not given up.
func (a *AlertsAdapter) Available(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return a.config.Enabled
}

// Collect generates alerts under ctx, updates the process's alert tracker,
// and returns its active alerts with the generation's coverage. A generation
// that ctx cut short still returns what it judged (the checks it could not
// finish are unchecked in its coverage) together with ctx's error; one that
// could not start, because another generation that does not serve this
// configuration ran until ctx ended, returns only the error.
func (a *AlertsAdapter) Collect(ctx context.Context) (*SignalBatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !a.config.Enabled {
		return nil, fmt.Errorf("alert generation disabled")
	}
	generation, err := alerts.Generate(ctx, a.config)
	if generation == nil {
		return nil, fmt.Errorf("collect alerts: %w", err)
	}
	now := time.Now()
	section := NormalizeAlerts(generation.Active, now)
	section.Coverage = generation.Coverage
	batch := &SignalBatch{Source: a.Name(), CollectedAt: now, Alerts: section}
	if err != nil {
		return batch, fmt.Errorf("collect alerts: generation cut short: %w", err)
	}
	return batch, nil
}

// NormalizeAlerts maps tracker alerts onto the projection's alert section.
//
// RecentlyCleared is left empty here: the tracker's resolved alerts carry
// their exact resolution times, which persistNormalizedIncidents reads
// directly. Restating them here would stamp each with this collection's time,
// overstating how recently the clear was observed and letting it outrank a
// newer active observation recorded by another process sharing the store.
// Only the projection refresh's occurrence record fills it, with alerts whose
// absence this very collection confirmed.
func NormalizeAlerts(active []alerts.Alert, now time.Time) *AlertsSection {
	section := &AlertsSection{Active: make([]AlertItem, 0, len(active))}
	for _, alert := range active {
		item := AlertItem{
			ID:          alert.ID,
			Type:        string(alert.Type),
			Severity:    string(alert.Severity),
			Message:     alert.Message,
			Session:     alert.Session,
			Pane:        alert.Pane,
			BeadID:      alert.BeadID,
			ReasonCode:  alertReasonCode(alert.Type),
			Details:     alert.Context,
			Count:       alert.Count,
			CreatedAt:   FormatTimestamp(alert.CreatedAt),
			UpdatedAt:   FormatTimestamp(alert.LastSeenAt),
			AutoClears:  alerts.IsPeriodicSource(alert.Source),
			Dismissable: true,
		}
		if !alert.CreatedAt.IsZero() {
			item.DurationMs = now.Sub(alert.CreatedAt).Milliseconds()
		}
		section.Active = append(section.Active, item)
	}
	SortAndSummarizeAlerts(section)
	return section
}

// SortAndSummarizeAlerts orders the section's active alerts by ID and
// recomputes its summary from them.
func SortAndSummarizeAlerts(section *AlertsSection) {
	if section == nil {
		return
	}
	sort.SliceStable(section.Active, func(i, j int) bool { return section.Active[i].ID < section.Active[j].ID })
	summary := &AlertsSummary{
		TotalActive: len(section.Active),
		BySeverity:  make(map[string]int),
		ByType:      make(map[string]int),
	}
	var oldest time.Time
	for _, item := range section.Active {
		summary.BySeverity[item.Severity]++
		summary.ByType[item.Type]++
		if created, err := time.Parse(time.RFC3339, item.CreatedAt); err == nil && (oldest.IsZero() || created.Before(oldest)) {
			oldest = created
		}
	}
	summary.OldestAlert = FormatTimestamp(oldest)
	section.Summary = summary
}

// alertReasonCode classifies a tracker alert type in the projection's
// reason-code vocabulary. Types without a dedicated code (dependency cycles,
// quota, robot-published families) keep their own name under alert:other.
func alertReasonCode(alertType alerts.AlertType) ReasonCode {
	switch alertType {
	case alerts.AlertAgentStuck:
		return ReasonAlertAgentStuck
	case alerts.AlertAgentCrashed:
		return ReasonAlertAgentCrashed
	case alerts.AlertAgentError:
		return ReasonAlertAgentError
	case alerts.AlertRateLimit:
		return ReasonAlertAgentRateLimited
	case alerts.AlertContextWarning:
		return ReasonAlertAgentContext
	case alerts.AlertDiskLow:
		return ReasonAlertSystemDiskLow
	case alerts.AlertHighCPU:
		return ReasonAlertSystemCPUHigh
	case alerts.AlertBeadStale:
		return ReasonAlertBeadStale
	case alerts.AlertMailBacklog:
		return ReasonAlertMailBacklog
	case alerts.AlertFileConflict:
		return ReasonAlertConflictFile
	case alerts.AlertRotationStarted:
		return ReasonAlertRotationStarted
	case alerts.AlertRotationComplete:
		return ReasonAlertRotationComplete
	case alerts.AlertRotationFailed:
		return ReasonAlertRotationFailed
	case alerts.AlertCompactionTriggered:
		return ReasonAlertCompactionTriggered
	case alerts.AlertCompactionComplete:
		return ReasonAlertCompactionComplete
	case alerts.AlertCompactionFailed:
		return ReasonAlertCompactionFailed
	default:
		return ReasonCode("alert:other:" + strings.TrimSpace(string(alertType)))
	}
}
