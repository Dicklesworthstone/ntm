//go:build !liveness_audit

package robot

import (
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
)

// WS0-G2 config-key liveness claims for keys consumed by internal/robot
// (bd-g2-claims-backlog-o787y). Each claim references the real function on
// the read path of the key; see internal/config/liveness.go for the
// contract. The liveness_audit tag drops this file for the dead-code gate
// (bd-ir0li).
func init() {
	// Alert thresholds: copied from cfg.Alerts into alerts.Config by
	// AlertConfigForProject (robot.go), on the GetAlerts/status/snapshot and
	// dashboard paths.
	for _, key := range []string{
		"alerts.enabled",
		"alerts.disk_low_threshold_gb",
		"alerts.bead_stale_hours",
		"alerts.resolved_prune_minutes",
	} {
		config.RegisterReader(key, AlertConfigForProject)
	}
	// Acted on (not just copied) by the context-warning check; the usage it
	// compares against comes from paneContextUsagePercents (bd-r0j1n).
	config.RegisterReader("alerts.context_warning_threshold", paneContextUsagePercents)
	// Acted on by the generator's agent_stuck check, against the quiet time
	// paneOutputQuietSince reads from the durable output sequence (bd-1f1h6).
	config.RegisterReader("alerts.agent_stuck_minutes", paneOutputQuietSince)
	// The unread count at which the refresh's swarm backlog problem and
	// --robot-inspect-coordination report mail backlog (bd-1f1h6).
	config.RegisterReader("alerts.mail_backlog_threshold", adapters.MailBacklogThreshold)
	// Disk-full trajectory horizon (disk.go).
	config.RegisterReader("alerts.disk_full_horizon_hours", attachSnapshotDisk)

	// Spawn admission control (spawn.go): only these spawn_pacing leaves are
	// consumed at runtime; the rest of the section is re-tagged as dead
	// (bd-6otuk).
	config.RegisterReader("spawn_pacing.enabled", collectSpawnAdmissionInputWithPanes)
	config.RegisterReader("spawn_pacing.max_concurrent_spawns", collectSpawnAdmissionInputWithPanes)
	config.RegisterReader("spawn_pacing.agent_caps.claude_max_concurrent", spawnAdmissionAgentLimit)
	config.RegisterReader("spawn_pacing.agent_caps.codex_max_concurrent", spawnAdmissionAgentLimit)
	config.RegisterReader("spawn_pacing.agent_caps.gemini_max_concurrent", spawnAdmissionAgentLimit)
	config.RegisterReader("spawn_pacing.agent_caps.omp_max_concurrent", spawnAdmissionAgentLimit)
	config.RegisterReader("spawn_pacing.agent_type_limits", spawnAdmissionAgentTypeLimits)

	// Swarm snapshot surface (robot.go).
	config.RegisterReader("swarm.enabled", buildSwarmSnapshot)
	config.RegisterReader("swarm.default_scan_dir", buildSwarmSnapshotPlan)

	// Agent routing/scoring weights (routing.go).
	for _, key := range []string{
		"routing.context_weight",
		"routing.state_weight",
		"routing.recency_weight",
		"routing.affinity_enabled",
		"routing.affinity_bonus",
		"routing.exclude_context_above",
		"routing.exclude_if_generating",
		"routing.exclude_if_rate_limited",
		"routing.exclude_if_error",
	} {
		config.RegisterReader(key, NewAgentScorerFromConfig)
	}

	// Bulk-assign prompt template, operator gating and label routing
	// (bulk_assign.go).
	config.RegisterReader("assign.prompt_template", GetBulkAssign)
	config.RegisterReader("assign.prompt_template_file", GetBulkAssign)
	config.RegisterReader("assign.operator_gated_labels", GetBulkAssign)
	config.RegisterReader("assign.label_agent_types", GetBulkAssign)

	// [assign.work_source] dispatch policy, registered by every assignment
	// path's policy loader and applied by the shared actionable reader
	// (assign.go loadAuthoritativeAssignmentPolicy; bulk_assign.go; spawn.go).
	for _, key := range []string{
		"assign.work_source.required_ref",
		"assign.work_source.require_clean",
		"assign.work_source.program_labels",
	} {
		config.RegisterReader(key, loadAuthoritativeAssignmentPolicy)
	}

	// Command palette entries + persisted state (tui_parity.go).
	for _, key := range []string{
		"palette.key",
		"palette.label",
		"palette.category",
		"palette.prompt",
		"palette.tags",
		"palette_state.favorites",
		"palette_state.pinned",
	} {
		config.RegisterReader(key, GetPalette)
	}

	// Model alias maps: restartModelVars → cfg.Models.AliasesFor(agentType)
	// returns each per-provider map (restart_pane.go).
	for _, key := range []string{
		"models.claude",
		"models.codex",
		"models.gemini",
		"models.grok",
		"models.ollama",
		"models.cursor",
		"models.windsurf",
		"models.aider",
		"models.opencode",
		"models.omp",
		"models.pi",
	} {
		config.RegisterReader(key, restartModelVars)
	}
	// Per-provider default model fallbacks read directly (robot.go).
	config.RegisterReader("models.default_gemini", modelNameForPane)
	config.RegisterReader("models.default_antigravity", modelNameForPane)
	config.RegisterReader("models.default_grok", modelNameForPane)
	config.RegisterReader("models.default_ollama", modelNameForPane)
	config.RegisterReader("models.default_opencode", modelNameForPane)
	config.RegisterReader("models.default_omp", modelNameForPane)
	config.RegisterReader("models.default_pi", modelNameForPane)

	// DCG status surface (dcg_status.go).
	config.RegisterReader("integrations.dcg.allow_override", resolveDCGSettings)
	config.RegisterReader("integrations.dcg.audit_log", resolveDCGSettings)

	// Safety profile echoed on the robot status/snapshot surfaces (robot.go).
	config.RegisterReader("safety.profile", newStatusOutput)

	// integrations.xf.enabled is a LIVE knob, kept while the rest of
	// [integrations.xf] was removed (bd-ws6-config-truth-ienmd.2): it gates
	// the built-in xf-search entry in GetPalette output (tui_parity.go).
	config.RegisterReader("integrations.xf.enabled", GetPalette)
}
