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

// Collect generates alerts, updates the process's alert tracker, and returns
// its active alerts. The generator takes no context, so a generation still
// running when ctx ends finishes in the background (it is bounded by its own
// tmux and tool timeouts) and only its tracker update survives.
func (a *AlertsAdapter) Collect(ctx context.Context) (*SignalBatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !a.config.Enabled {
		return nil, fmt.Errorf("alert generation disabled")
	}
	cfg := a.config
	done := make(chan []alerts.Alert, 1)
	go func() {
		done <- alerts.GenerateAndTrack(cfg).GetActive()
	}()
	select {
	case active := <-done:
		now := time.Now()
		return &SignalBatch{
			Source:      a.Name(),
			CollectedAt: now,
			Alerts:      NormalizeAlerts(active, now),
		}, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("collect alerts: %w", ctx.Err())
	}
}

// NormalizeAlerts maps tracker alerts onto the projection's alert section.
//
// RecentlyCleared is deliberately left empty: the tracker's resolved alerts
// carry their exact resolution times, which persistNormalizedIncidents reads
// directly. Restating them here would stamp each with this collection's time,
// overstating how recently the clear was observed and letting it outrank a
// newer active observation recorded by another process sharing the store.
func NormalizeAlerts(active []alerts.Alert, now time.Time) *AlertsSection {
	section := &AlertsSection{
		Active: make([]AlertItem, 0, len(active)),
		Summary: &AlertsSummary{
			BySeverity: make(map[string]int),
			ByType:     make(map[string]int),
		},
	}
	var oldest time.Time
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
			if oldest.IsZero() || alert.CreatedAt.Before(oldest) {
				oldest = alert.CreatedAt
			}
		}
		section.Active = append(section.Active, item)
		section.Summary.BySeverity[item.Severity]++
		section.Summary.ByType[item.Type]++
	}
	sort.SliceStable(section.Active, func(i, j int) bool { return section.Active[i].ID < section.Active[j].ID })
	section.Summary.TotalActive = len(section.Active)
	section.Summary.OldestAlert = FormatTimestamp(oldest)
	return section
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
