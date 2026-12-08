package alerts

import (
	"strings"
	"time"
)

// AlertsOutput provides machine-readable alert information
type AlertsOutput struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Active      []Alert      `json:"active"`
	Resolved    []Alert      `json:"resolved,omitempty"`
	Summary     AlertSummary `json:"summary"`
	Config      Config       `json:"config"`
}

func generatorOwnsAlertSource(source string) bool {
	source = strings.TrimSpace(source)
	return source == "agents" || strings.HasPrefix(source, "agents:") ||
		source == stuckAlertSourceRoot || strings.HasPrefix(source, stuckAlertSourceRoot+":") ||
		source == "disk" || source == "beads"
}

func preserveUnmanagedAlertSources(active []Alert, failed []string) []string {
	preserved := make(map[string]struct{}, len(failed))
	merged := make([]string, 0, len(failed)+len(active))
	for _, source := range failed {
		if _, exists := preserved[source]; exists {
			continue
		}
		preserved[source] = struct{}{}
		merged = append(merged, source)
	}
	for _, alert := range active {
		if generatorOwnsAlertSource(alert.Source) {
			continue
		}
		if _, exists := preserved[alert.Source]; exists {
			continue
		}
		preserved[alert.Source] = struct{}{}
		merged = append(merged, alert.Source)
	}
	return merged
}

// GenerateAndTrack generates new alerts and updates the tracker
func GenerateAndTrack(cfg Config) *Tracker {
	tracker := GetGlobalTracker()
	SetGlobalTrackerConfig(cfg)

	generator := NewGenerator(cfg)
	detected, failed := generator.GenerateAll()
	if cfg.Enabled {
		failed = preserveUnmanagedAlertSources(tracker.GetActive(), failed)
	}
	tracker.Update(detected, failed)

	return tracker
}

// GetActiveAlerts returns all currently active alerts
func GetActiveAlerts(cfg Config) []Alert {
	tracker := GenerateAndTrack(cfg)
	return tracker.GetActive()
}

// ToConfigAlerts converts config.AlertsConfig to alerts.Config
func ToConfigAlerts(enabled bool, agentStuckMinutes int, diskLowThresholdGB float64, mailBacklogThreshold, beadStaleHours int, contextWarningThreshold float64, resolvedPruneMinutes int, projectsDir string) Config {
	return Config{
		Enabled:                 enabled,
		AgentStuckMinutes:       agentStuckMinutes,
		DiskLowThresholdGB:      diskLowThresholdGB,
		MailBacklogThreshold:    mailBacklogThreshold,
		BeadStaleHours:          beadStaleHours,
		ContextWarningThreshold: contextWarningThreshold,
		ResolvedPruneMinutes:    resolvedPruneMinutes,
		ProjectsDir:             projectsDir,
	}
}
