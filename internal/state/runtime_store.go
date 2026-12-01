// Package state provides durable SQLite-backed storage for NTM orchestration state.
// runtime_store.go implements store methods for the runtime projection layer.
//
// These methods provide typed access to runtime projections, source health,
// attention events, incidents, and audit trails. They abstract SQL details
// from consuming packages.
//
// Bead: bd-j9jo3.2.2
package state

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	DefaultRuntimeProjectionGCGrace  = 5 * time.Minute
	DefaultSourceHealthRetention     = 24 * time.Hour
	DefaultIncidentReopenWindow      = time.Hour
	DefaultResolvedIncidentRetention = 7 * 24 * time.Hour
	// DefaultSendOperationRetention bounds how long completed idempotent
	// operation receipts (send #245, interrupt) remain queryable before GC
	// prunes them.
	DefaultSendOperationRetention = 7 * 24 * time.Hour
	// DefaultOutputSeqWatermarkRetention bounds how long an untouched
	// output-sequence watermark row (#246) survives before GC prunes it.
	// Pruning is contract-safe: the next observation of that scope mints a
	// fresh epoch, which is exactly what consumers must handle anyway.
	DefaultOutputSeqWatermarkRetention = 30 * 24 * time.Hour
	// DefaultMaxAuditDecisionRows caps the durable audit_decision_log table
	// during periodic runtime GC so non-expiring decisions cannot grow without
	// bound across long-lived ntm serve/web instances.
	DefaultMaxAuditDecisionRows = 10000
)

// RuntimeGCConfig defines the bounded cleanup windows for the runtime layer.
type RuntimeGCConfig struct {
	ProjectionGracePeriod     time.Duration
	SourceHealthRetention     time.Duration
	ResolvedIncidentRetention time.Duration
	MaxAuditDecisionRows      int
}

// RuntimeGCResult captures how many rows a runtime GC pass pruned.
type RuntimeGCResult struct {
	StaleSessions           int64 `json:"stale_sessions"`
	StaleAgents             int64 `json:"stale_agents"`
	StaleWork               int64 `json:"stale_work"`
	StaleCoordination       int64 `json:"stale_coordination"`
	StaleHandoff            int64 `json:"stale_handoff"`
	StaleQuota              int64 `json:"stale_quota"`
	StaleSourceHealth       int64 `json:"stale_source_health"`
	ExpiredIncidents        int64 `json:"expired_incidents"`
	ExpiredAttentionEvents  int64 `json:"expired_attention_events"`
	ExpiredAuditEvents      int64 `json:"expired_audit_events"`
	ExpiredAuditDecisions   int64 `json:"expired_audit_decisions"`
	CompactedAuditDecisions int64 `json:"compacted_audit_decisions"`
	ExpiredSendOperations   int64 `json:"expired_send_operations"`
	ExpiredOutputSeqRows    int64 `json:"expired_output_seq_rows"`
}

func normalizeRuntimeGCConfig(cfg RuntimeGCConfig) RuntimeGCConfig {
	if cfg.ProjectionGracePeriod <= 0 {
		cfg.ProjectionGracePeriod = DefaultRuntimeProjectionGCGrace
	}
	if cfg.SourceHealthRetention <= 0 {
		cfg.SourceHealthRetention = DefaultSourceHealthRetention
	}
	if cfg.ResolvedIncidentRetention <= 0 {
		cfg.ResolvedIncidentRetention = DefaultResolvedIncidentRetention
	}
	if cfg.MaxAuditDecisionRows == 0 {
		cfg.MaxAuditDecisionRows = DefaultMaxAuditDecisionRows
	}
	return cfg
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func rowsAffected(result sql.Result, err error, label string) (int64, error) {
	if err != nil {
		return 0, fmt.Errorf("%s: %w", label, err)
	}
	affected, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return 0, fmt.Errorf("%s rows affected: %w", label, rowsErr)
	}
	return affected, nil
}

type sqlExecer interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}

func execRowsAffected(exec sqlExecer, query, label string, args ...interface{}) (int64, error) {
	result, err := exec.Exec(query, args...)
	return rowsAffected(result, err, label)
}

type incidentScanner interface {
	Scan(dest ...interface{}) error
}

type incidentQueryer interface {
	QueryRow(query string, args ...interface{}) *sql.Row
}

const incidentSelectColumns = `
		id, title, COALESCE(fingerprint, ''), COALESCE(family, ''), COALESCE(category, ''),
		status, severity, COALESCE(session_names, ''), COALESCE(agent_ids, ''),
		alert_count, event_count, first_event_cursor, last_event_cursor,
		started_at, last_event_at, acknowledged_at, COALESCE(acknowledged_by, ''),
		resolved_at, COALESCE(resolved_by, ''), muted_at, COALESCE(muted_by, ''),
		COALESCE(muted_reason, ''), COALESCE(root_cause, ''), COALESCE(resolution, ''),
		COALESCE(notes, '')`

func scanIncident(scanner incidentScanner) (*Incident, error) {
	incident := &Incident{}
	err := scanner.Scan(
		&incident.ID, &incident.Title, &incident.Fingerprint, &incident.Family, &incident.Category,
		&incident.Status, &incident.Severity, &incident.SessionNames, &incident.AgentIDs,
		&incident.AlertCount, &incident.EventCount, &incident.FirstEventCursor, &incident.LastEventCursor,
		&incident.StartedAt, &incident.LastEventAt, &incident.AcknowledgedAt, &incident.AcknowledgedBy,
		&incident.ResolvedAt, &incident.ResolvedBy, &incident.MutedAt, &incident.MutedBy,
		&incident.MutedReason, &incident.RootCause, &incident.Resolution, &incident.Notes,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return incident, nil
}

func generateIncidentID() string {
	now := time.Now().UTC()
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Sprintf("inc-%s-%d", now.Format("20060102"), now.UnixNano())
	}
	return fmt.Sprintf("inc-%s-%x", now.Format("20060102"), suffix)
}

func incidentOccurrenceDelta(incident *Incident) int {
	if incident != nil && incident.AlertCount > 0 {
		return incident.AlertCount
	}
	return 1
}

func normalizeIncidentDraft(incident *Incident, now time.Time) error {
	if incident == nil {
		return fmt.Errorf("incident is nil")
	}
	if strings.TrimSpace(incident.Fingerprint) == "" {
		return fmt.Errorf("incident fingerprint is required")
	}
	if strings.TrimSpace(incident.ID) == "" {
		incident.ID = generateIncidentID()
	}
	if incident.Status == "" {
		incident.Status = IncidentStatusOpen
	}
	if incident.StartedAt.IsZero() {
		incident.StartedAt = now
	}
	if incident.LastEventAt.IsZero() {
		incident.LastEventAt = incident.StartedAt
	}
	return nil
}

func updateIncidentOccurrence(exec sqlExecer, incidentID string, incident *Incident, reopened bool, now time.Time, reason string) error {
	notes := incident.Notes
	if reopened && strings.TrimSpace(reason) != "" {
		if notes == "" {
			notes = reason
		} else {
			notes = notes + "\n" + reason
		}
	}

	_, err := exec.Exec(`
		UPDATE incidents SET
			title = ?,
			fingerprint = ?,
			family = ?,
			category = ?,
			status = ?,
			severity = ?,
			session_names = ?,
			agent_ids = ?,
			alert_count = alert_count + ?,
			first_event_cursor = COALESCE(first_event_cursor, ?),
			last_event_cursor = CASE
				WHEN COALESCE(?, -1) > COALESCE(last_event_cursor, -1) THEN ?
				ELSE last_event_cursor
			END,
			last_event_at = ?,
			acknowledged_at = CASE WHEN ? THEN NULL ELSE acknowledged_at END,
			acknowledged_by = CASE WHEN ? THEN '' ELSE acknowledged_by END,
			resolved_at = CASE WHEN ? THEN NULL ELSE resolved_at END,
			resolved_by = CASE WHEN ? THEN '' ELSE resolved_by END,
			muted_at = CASE WHEN ? THEN NULL ELSE muted_at END,
			muted_by = CASE WHEN ? THEN '' ELSE muted_by END,
			muted_reason = CASE WHEN ? THEN '' ELSE muted_reason END,
			root_cause = CASE WHEN ? <> '' THEN ? ELSE root_cause END,
			resolution = CASE WHEN ? THEN '' ELSE resolution END,
			notes = CASE WHEN ? <> '' THEN ? ELSE notes END
		WHERE id = ?`,
		incident.Title, incident.Fingerprint, incident.Family, incident.Category, incident.Status,
		incident.Severity, incident.SessionNames, incident.AgentIDs, incidentOccurrenceDelta(incident),
		incident.FirstEventCursor,
		incident.LastEventCursor, incident.LastEventCursor,
		incident.LastEventAt,
		reopened, reopened,
		reopened, reopened,
		reopened, reopened, reopened,
		incident.RootCause, incident.RootCause,
		reopened,
		notes, notes,
		incidentID,
	)
	if err != nil {
		return fmt.Errorf("update incident occurrence: %w", err)
	}
	return nil
}

func queryOpenIncidentByFingerprint(queryer incidentQueryer, fingerprint string) (*Incident, error) {
	return scanIncident(queryer.QueryRow(`
		SELECT `+incidentSelectColumns+`
		FROM incidents
		WHERE fingerprint = ? AND fingerprint <> '' AND status NOT IN ('resolved', 'muted')
		ORDER BY last_event_at DESC, started_at DESC
		LIMIT 1`, fingerprint))
}

func queryRecentResolvedIncidentByFingerprint(queryer incidentQueryer, fingerprint string, since time.Time) (*Incident, error) {
	return scanIncident(queryer.QueryRow(`
		SELECT `+incidentSelectColumns+`
		FROM incidents
		WHERE fingerprint = ?
			AND fingerprint <> ''
			AND status IN ('resolved', 'muted')
			AND datetime(COALESCE(resolved_at, muted_at)) >= datetime(?)
		ORDER BY datetime(COALESCE(resolved_at, muted_at)) DESC, last_event_at DESC
		LIMIT 1`, fingerprint, since))
}

// =============================================================================
// Runtime Session Operations
// =============================================================================

// UpsertRuntimeSession inserts or updates a runtime session projection.
func (s *Store) UpsertRuntimeSession(sess *RuntimeSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO runtime_sessions (
			name, label, project_path, attached, window_count, pane_count,
			agent_count, active_agents, idle_agents, error_agents,
			health_status, health_reason, created_at, last_attached_at,
			last_activity_at, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			label = excluded.label,
			project_path = excluded.project_path,
			attached = excluded.attached,
			window_count = excluded.window_count,
			pane_count = excluded.pane_count,
			agent_count = excluded.agent_count,
			active_agents = excluded.active_agents,
			idle_agents = excluded.idle_agents,
			error_agents = excluded.error_agents,
			health_status = excluded.health_status,
			health_reason = excluded.health_reason,
			created_at = excluded.created_at,
			last_attached_at = excluded.last_attached_at,
			last_activity_at = excluded.last_activity_at,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		sess.Name, sess.Label, sess.ProjectPath, sess.Attached,
		sess.WindowCount, sess.PaneCount, sess.AgentCount,
		sess.ActiveAgents, sess.IdleAgents, sess.ErrorAgents,
		sess.HealthStatus, sess.HealthReason, sess.CreatedAt,
		sess.LastAttachedAt, sess.LastActivityAt, sess.CollectedAt, sess.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime session: %w", err)
	}
	return nil
}

// GetRuntimeSession retrieves a runtime session by name.
func (s *Store) GetRuntimeSession(name string) (*RuntimeSession, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sess := &RuntimeSession{}
	var attached int
	err := s.db.QueryRow(`
		SELECT name, COALESCE(label, ''), COALESCE(project_path, ''),
			attached, window_count, pane_count, agent_count, active_agents,
			idle_agents, error_agents, health_status, COALESCE(health_reason, ''),
			created_at, last_attached_at, last_activity_at, collected_at, stale_after
		FROM runtime_sessions WHERE name = ?`, name,
	).Scan(
		&sess.Name, &sess.Label, &sess.ProjectPath, &attached,
		&sess.WindowCount, &sess.PaneCount, &sess.AgentCount,
		&sess.ActiveAgents, &sess.IdleAgents, &sess.ErrorAgents,
		&sess.HealthStatus, &sess.HealthReason, &sess.CreatedAt,
		&sess.LastAttachedAt, &sess.LastActivityAt, &sess.CollectedAt, &sess.StaleAfter,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime session: %w", err)
	}
	sess.Attached = attached == 1
	return sess, nil
}

// GetFreshRuntimeSessions returns all sessions that are not stale.
func (s *Store) GetFreshRuntimeSessions() ([]RuntimeSession, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT name, COALESCE(label, ''), COALESCE(project_path, ''),
			attached, window_count, pane_count, agent_count, active_agents,
			idle_agents, error_agents, health_status, COALESCE(health_reason, ''),
			created_at, last_attached_at, last_activity_at, collected_at, stale_after
		FROM runtime_sessions
		WHERE stale_after > datetime('now')
		ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list fresh runtime sessions: %w", err)
	}
	defer rows.Close()

	var sessions []RuntimeSession
	for rows.Next() {
		var sess RuntimeSession
		var attached int
		if err := rows.Scan(
			&sess.Name, &sess.Label, &sess.ProjectPath, &attached,
			&sess.WindowCount, &sess.PaneCount, &sess.AgentCount,
			&sess.ActiveAgents, &sess.IdleAgents, &sess.ErrorAgents,
			&sess.HealthStatus, &sess.HealthReason, &sess.CreatedAt,
			&sess.LastAttachedAt, &sess.LastActivityAt, &sess.CollectedAt, &sess.StaleAfter,
		); err != nil {
			return nil, fmt.Errorf("scan runtime session: %w", err)
		}
		sess.Attached = attached == 1
		sessions = append(sessions, sess)
	}
	return sessions, rows.Err()
}

// UpsertRuntimeSession inserts or updates a runtime session projection in an existing transaction.
func (tx *Tx) UpsertRuntimeSession(sess *RuntimeSession) error {
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_sessions (
			name, label, project_path, attached, window_count, pane_count,
			agent_count, active_agents, idle_agents, error_agents,
			health_status, health_reason, created_at, last_attached_at,
			last_activity_at, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			label = excluded.label,
			project_path = excluded.project_path,
			attached = excluded.attached,
			window_count = excluded.window_count,
			pane_count = excluded.pane_count,
			agent_count = excluded.agent_count,
			active_agents = excluded.active_agents,
			idle_agents = excluded.idle_agents,
			error_agents = excluded.error_agents,
			health_status = excluded.health_status,
			health_reason = excluded.health_reason,
			created_at = excluded.created_at,
			last_attached_at = excluded.last_attached_at,
			last_activity_at = excluded.last_activity_at,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		sess.Name, sess.Label, sess.ProjectPath, sess.Attached,
		sess.WindowCount, sess.PaneCount, sess.AgentCount,
		sess.ActiveAgents, sess.IdleAgents, sess.ErrorAgents,
		sess.HealthStatus, sess.HealthReason, sess.CreatedAt,
		sess.LastAttachedAt, sess.LastActivityAt, sess.CollectedAt, sess.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime session: %w", err)
	}
	return nil
}

// DeleteRuntimeSession removes a runtime session projection in an existing transaction.
func (tx *Tx) DeleteRuntimeSession(name string) error {
	_, err := tx.tx.Exec("DELETE FROM runtime_sessions WHERE name = ?", name)
	if err != nil {
		return fmt.Errorf("delete runtime session: %w", err)
	}
	return nil
}

// ClaimRuntimeInventory records the start of a complete tmux census in the same
// transaction as its row changes. An older census that finishes later must
// never recreate sessions or panes removed by the newer observation.
func (tx *Tx) ClaimRuntimeInventory(observedAt time.Time) (bool, error) {
	result, err := tx.tx.Exec(`INSERT INTO runtime_tmux_census (id, observed_at_ns) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET observed_at_ns = excluded.observed_at_ns
		WHERE excluded.observed_at_ns > runtime_tmux_census.observed_at_ns`, observedAt.UnixNano())
	if err != nil {
		return false, fmt.Errorf("record tmux census: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// PruneRuntimeInventory removes missing sessions and panes after a complete
// tmux census. Include expired rows: session-scoped attention can look up
// project membership even after a projection's freshness deadline passes.
func (tx *Tx) PruneRuntimeInventory(sessions, agents []string, observedAt time.Time) error {
	names, err := json.Marshal(sessions)
	if err != nil {
		return err
	}
	ids, err := json.Marshal(agents)
	if err != nil {
		return err
	}
	if _, err := tx.tx.Exec(`DELETE FROM runtime_agents WHERE collected_at <= ?
		AND id NOT IN (SELECT value FROM json_each(?) WHERE type = 'text')`, observedAt, string(ids)); err != nil {
		return fmt.Errorf("prune runtime agents: %w", err)
	}
	if _, err := tx.tx.Exec(`DELETE FROM runtime_sessions WHERE collected_at <= ?
		AND name NOT IN (SELECT value FROM json_each(?) WHERE type = 'text')`, observedAt, string(names)); err != nil {
		return fmt.Errorf("prune runtime sessions: %w", err)
	}
	return nil
}

// =============================================================================
// Runtime Agent Operations
// =============================================================================

// UpsertRuntimeAgent inserts or updates a runtime agent projection.
func (s *Store) UpsertRuntimeAgent(agent *RuntimeAgent) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO runtime_agents (
			id, session_name, pane, agent_type, variant, type_confidence, type_method,
			state, state_reason, previous_state, state_changed_at,
			last_output_at, last_output_age_sec, output_tail_lines, context_percent,
			current_bead, pending_mail, agent_mail_name,
			health_status, health_reason, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			session_name = excluded.session_name,
			pane = excluded.pane,
			agent_type = excluded.agent_type,
			variant = excluded.variant,
			type_confidence = excluded.type_confidence,
			type_method = excluded.type_method,
			state = excluded.state,
			state_reason = excluded.state_reason,
			previous_state = excluded.previous_state,
			state_changed_at = excluded.state_changed_at,
			last_output_at = excluded.last_output_at,
			last_output_age_sec = excluded.last_output_age_sec,
			output_tail_lines = excluded.output_tail_lines,
			context_percent = excluded.context_percent,
			current_bead = excluded.current_bead,
			pending_mail = excluded.pending_mail,
			agent_mail_name = excluded.agent_mail_name,
			health_status = excluded.health_status,
			health_reason = excluded.health_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		agent.ID, agent.SessionName, agent.Pane, agent.AgentType, agent.Variant,
		agent.TypeConfidence, agent.TypeMethod, agent.State, agent.StateReason,
		agent.PreviousState, agent.StateChangedAt, agent.LastOutputAt,
		agent.LastOutputAgeSec, agent.OutputTailLines, agent.ContextPercent, agent.CurrentBead,
		agent.PendingMail, agent.AgentMailName, agent.HealthStatus, agent.HealthReason,
		agent.CollectedAt, agent.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime agent: %w", err)
	}
	return nil
}

// GetRuntimeAgentsBySession returns fresh agents for a session.
func (s *Store) GetRuntimeAgentsBySession(sessionName string) ([]RuntimeAgent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT id, session_name, pane, agent_type, COALESCE(variant, ''),
			type_confidence, type_method, state, COALESCE(state_reason, ''),
			COALESCE(previous_state, ''), state_changed_at, last_output_at,
			last_output_age_sec, output_tail_lines, context_percent, COALESCE(current_bead, ''),
			pending_mail, COALESCE(agent_mail_name, ''), health_status,
			COALESCE(health_reason, ''), collected_at, stale_after
		FROM runtime_agents
		WHERE session_name = ? AND stale_after > datetime('now')
		ORDER BY pane`, sessionName)
	if err != nil {
		return nil, fmt.Errorf("list runtime agents: %w", err)
	}
	defer rows.Close()

	var agents []RuntimeAgent
	for rows.Next() {
		var agent RuntimeAgent
		if err := rows.Scan(
			&agent.ID, &agent.SessionName, &agent.Pane, &agent.AgentType, &agent.Variant,
			&agent.TypeConfidence, &agent.TypeMethod, &agent.State, &agent.StateReason,
			&agent.PreviousState, &agent.StateChangedAt, &agent.LastOutputAt,
			&agent.LastOutputAgeSec, &agent.OutputTailLines, &agent.ContextPercent, &agent.CurrentBead,
			&agent.PendingMail, &agent.AgentMailName, &agent.HealthStatus,
			&agent.HealthReason, &agent.CollectedAt, &agent.StaleAfter,
		); err != nil {
			return nil, fmt.Errorf("scan runtime agent: %w", err)
		}
		agents = append(agents, agent)
	}
	return agents, rows.Err()
}

// GetRuntimeAgent retrieves a fresh runtime agent by ID.
func (s *Store) GetRuntimeAgent(id string) (*RuntimeAgent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agent := &RuntimeAgent{}
	err := s.db.QueryRow(`
		SELECT id, session_name, pane, agent_type, COALESCE(variant, ''),
			type_confidence, type_method, state, COALESCE(state_reason, ''),
			COALESCE(previous_state, ''), state_changed_at, last_output_at,
			last_output_age_sec, output_tail_lines, context_percent, COALESCE(current_bead, ''),
			pending_mail, COALESCE(agent_mail_name, ''), health_status,
			COALESCE(health_reason, ''), collected_at, stale_after
		FROM runtime_agents
		WHERE id = ?`, id,
	).Scan(
		&agent.ID, &agent.SessionName, &agent.Pane, &agent.AgentType, &agent.Variant,
		&agent.TypeConfidence, &agent.TypeMethod, &agent.State, &agent.StateReason,
		&agent.PreviousState, &agent.StateChangedAt, &agent.LastOutputAt,
		&agent.LastOutputAgeSec, &agent.OutputTailLines, &agent.ContextPercent, &agent.CurrentBead,
		&agent.PendingMail, &agent.AgentMailName, &agent.HealthStatus,
		&agent.HealthReason, &agent.CollectedAt, &agent.StaleAfter,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime agent: %w", err)
	}
	return agent, nil
}

// CreateRobotWaitHandle records an active robot wait so another CLI process
// can cancel that exact operation.
func (s *Store) CreateRobotWaitHandle(handle *RobotWaitHandle) error {
	if handle == nil || handle.ID == "" || handle.SessionName == "" {
		return fmt.Errorf("robot wait handle id and session are required")
	}
	if handle.CreatedAt.IsZero() {
		handle.CreatedAt = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO robot_wait_handles (id, session_name, created_at) VALUES (?, ?, ?)`, handle.ID, handle.SessionName, handle.CreatedAt.UTC())
	if err != nil {
		return fmt.Errorf("create robot wait handle: %w", err)
	}
	return nil
}

// ErrRobotWaitHandleChanged refuses cancellation of a different lifetime that
// reused an observed wait ID after the original handle was removed.
var ErrRobotWaitHandleChanged = errors.New("robot wait handle identity changed")

// CancelRobotWaitHandle marks exactly the observed active wait as canceled.
// It returns false when that handle is unknown or has already completed.
func (s *Store) CancelRobotWaitHandle(expected *RobotWaitHandle, canceledAt time.Time) (bool, error) {
	if expected == nil {
		return false, nil
	}
	if expected.ID == "" || expected.SessionName == "" || expected.CreatedAt.IsZero() {
		return false, fmt.Errorf("robot wait handle id, session, and creation time are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := s.db.Exec(`UPDATE robot_wait_handles SET canceled_at = ?
		WHERE id = ? AND session_name = ? AND created_at = ? AND completed_at IS NULL AND canceled_at IS NULL`,
		canceledAt.UTC(), expected.ID, expected.SessionName, expected.CreatedAt.UTC())
	if err != nil {
		return false, fmt.Errorf("cancel robot wait handle: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count canceled robot wait handle: %w", err)
	}
	if affected == 1 {
		return true, nil
	}
	current, err := s.getRobotWaitHandleLocked(expected.ID)
	if err != nil {
		return false, err
	}
	if current != nil && (current.SessionName != expected.SessionName || !current.CreatedAt.Equal(expected.CreatedAt)) {
		return false, ErrRobotWaitHandleChanged
	}
	return false, nil
}

// IsRobotWaitHandleCanceled reports whether an active wait has been canceled.
func (s *Store) IsRobotWaitHandleCanceled(id string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var canceledAt sql.NullTime
	err := s.db.QueryRow(`SELECT canceled_at FROM robot_wait_handles WHERE id = ? AND completed_at IS NULL`, id).Scan(&canceledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get robot wait handle: %w", err)
	}
	return canceledAt.Valid, nil
}

// CompleteRobotWaitHandle prevents later cancellation of a finished wait.
func (s *Store) CompleteRobotWaitHandle(id string, completedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE robot_wait_handles SET completed_at = ? WHERE id = ? AND completed_at IS NULL`, completedAt.UTC(), id)
	if err != nil {
		return fmt.Errorf("complete robot wait handle: %w", err)
	}
	return nil
}

// GetRobotWaitHandle returns one durable robot wait handle by ID, or nil when unknown.
func (s *Store) GetRobotWaitHandle(id string) (*RobotWaitHandle, error) {
	if id == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getRobotWaitHandleLocked(id)
}

func (s *Store) getRobotWaitHandleLocked(id string) (*RobotWaitHandle, error) {
	if id == "" {
		return nil, nil
	}
	return scanRobotWaitHandle(s.db.QueryRow(
		`SELECT id, session_name, created_at, canceled_at, completed_at FROM robot_wait_handles WHERE id = ?`, id,
	))
}

func scanRobotWaitHandle(row interface{ Scan(...any) error }) (*RobotWaitHandle, error) {
	var (
		h           RobotWaitHandle
		canceledAt  sql.NullTime
		completedAt sql.NullTime
	)
	err := row.Scan(&h.ID, &h.SessionName, &h.CreatedAt, &canceledAt, &completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get robot wait handle: %w", err)
	}
	if canceledAt.Valid {
		t := canceledAt.Time.UTC()
		h.CanceledAt = &t
	}
	if completedAt.Valid {
		t := completedAt.Time.UTC()
		h.CompletedAt = &t
	}
	return &h, nil
}

// GetRobotRequestRecords resolves the two durable request namespaces in one
// SQLite snapshot. Session-scoped operation IDs can collide with each other or
// with a wait ID; callers must not silently prefer the newest row or one kind.
// An empty session includes every session. Nonempty sessions never fall back.
func (s *Store) GetRobotRequestRecords(id, session string) ([]SendOperation, *RobotWaitHandle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("read robot request: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+sendOperationSelectColumns+`
		FROM send_operations WHERE operation_id = ? AND (? = '' OR session_name = ?)
		ORDER BY session_name`, id, session, session)
	if err != nil {
		return nil, nil, fmt.Errorf("read robot request operations: %w", err)
	}
	var ops []SendOperation
	for rows.Next() {
		op, err := scanSendOperation(rows)
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		ops = append(ops, *op)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	wait, err := scanRobotWaitHandle(tx.QueryRow(`SELECT id, session_name, created_at, canceled_at, completed_at
		FROM robot_wait_handles WHERE id = ? AND (? = '' OR session_name = ?)`, id, session, session))
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("finish robot request snapshot: %w", err)
	}
	return ops, wait, nil
}

// UpsertRuntimeAgent inserts or updates a runtime agent projection in an existing transaction.
func (tx *Tx) UpsertRuntimeAgent(agent *RuntimeAgent) error {
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_agents (
			id, session_name, pane, agent_type, variant, type_confidence, type_method,
			state, state_reason, previous_state, state_changed_at,
			last_output_at, last_output_age_sec, output_tail_lines, context_percent,
			current_bead, pending_mail, agent_mail_name,
			health_status, health_reason, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			session_name = excluded.session_name,
			pane = excluded.pane,
			agent_type = excluded.agent_type,
			variant = excluded.variant,
			type_confidence = excluded.type_confidence,
			type_method = excluded.type_method,
			state = excluded.state,
			state_reason = excluded.state_reason,
			previous_state = excluded.previous_state,
			state_changed_at = excluded.state_changed_at,
			last_output_at = excluded.last_output_at,
			last_output_age_sec = excluded.last_output_age_sec,
			output_tail_lines = excluded.output_tail_lines,
			context_percent = excluded.context_percent,
			current_bead = excluded.current_bead,
			pending_mail = excluded.pending_mail,
			agent_mail_name = excluded.agent_mail_name,
			health_status = excluded.health_status,
			health_reason = excluded.health_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		agent.ID, agent.SessionName, agent.Pane, agent.AgentType, agent.Variant,
		agent.TypeConfidence, agent.TypeMethod, agent.State, agent.StateReason,
		agent.PreviousState, agent.StateChangedAt, agent.LastOutputAt,
		agent.LastOutputAgeSec, agent.OutputTailLines, agent.ContextPercent, agent.CurrentBead,
		agent.PendingMail, agent.AgentMailName, agent.HealthStatus, agent.HealthReason,
		agent.CollectedAt, agent.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime agent: %w", err)
	}
	return nil
}

// DeleteRuntimeAgent removes a runtime agent projection in an existing transaction.
func (tx *Tx) DeleteRuntimeAgent(id string) error {
	_, err := tx.tx.Exec("DELETE FROM runtime_agents WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete runtime agent: %w", err)
	}
	return nil
}

// =============================================================================
// Runtime Work Operations
// =============================================================================

// UpsertRuntimeWork inserts or updates a runtime work projection.
func (s *Store) UpsertRuntimeWork(work *RuntimeWork) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO runtime_work (
			bead_id, title, title_disclosure, status, priority, bead_type, assignee, claimed_at,
			blocked_by_count, unblocks_count, labels, score, score_reason,
			collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bead_id) DO UPDATE SET
			title = excluded.title,
			title_disclosure = excluded.title_disclosure,
			status = excluded.status,
			priority = excluded.priority,
			bead_type = excluded.bead_type,
			assignee = excluded.assignee,
			claimed_at = excluded.claimed_at,
			blocked_by_count = excluded.blocked_by_count,
			unblocks_count = excluded.unblocks_count,
			labels = excluded.labels,
			score = excluded.score,
			score_reason = excluded.score_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		work.BeadID, work.Title, nullableString(work.TitleDisclosure), work.Status, work.Priority, work.BeadType,
		nullableString(work.Assignee), work.ClaimedAt, work.BlockedByCount, work.UnblocksCount,
		nullableString(work.Labels), work.Score, nullableString(work.ScoreReason),
		work.CollectedAt, work.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime work: %w", err)
	}
	return nil
}

// GetRuntimeWork retrieves a runtime work projection by bead ID.
func (s *Store) GetRuntimeWork(beadID string) (*RuntimeWork, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	work := &RuntimeWork{}
	err := s.db.QueryRow(`
		SELECT bead_id, title, COALESCE(title_disclosure, ''), status, priority, bead_type, COALESCE(assignee, ''),
			claimed_at, blocked_by_count, unblocks_count, COALESCE(labels, ''),
			score, COALESCE(score_reason, ''), collected_at, stale_after
		FROM runtime_work
		WHERE bead_id = ?`, beadID,
	).Scan(
		&work.BeadID, &work.Title, &work.TitleDisclosure, &work.Status, &work.Priority, &work.BeadType,
		&work.Assignee, &work.ClaimedAt, &work.BlockedByCount, &work.UnblocksCount,
		&work.Labels, &work.Score, &work.ScoreReason, &work.CollectedAt, &work.StaleAfter,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime work: %w", err)
	}
	return work, nil
}

// ListFreshRuntimeWork returns fresh runtime work projections, optionally filtered by status.
func (s *Store) ListFreshRuntimeWork(status string, limit int) ([]RuntimeWork, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = -1
	}

	query := `
		SELECT bead_id, title, COALESCE(title_disclosure, ''), status, priority, bead_type, COALESCE(assignee, ''),
			claimed_at, blocked_by_count, unblocks_count, COALESCE(labels, ''),
			score, COALESCE(score_reason, ''), collected_at, stale_after
		FROM runtime_work
		WHERE stale_after > datetime('now')`
	args := []interface{}{}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY priority ASC, COALESCE(score, -1) DESC, bead_id ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list runtime work: %w", err)
	}
	defer rows.Close()

	var items []RuntimeWork
	for rows.Next() {
		var work RuntimeWork
		if err := rows.Scan(
			&work.BeadID, &work.Title, &work.TitleDisclosure, &work.Status, &work.Priority, &work.BeadType,
			&work.Assignee, &work.ClaimedAt, &work.BlockedByCount, &work.UnblocksCount,
			&work.Labels, &work.Score, &work.ScoreReason, &work.CollectedAt, &work.StaleAfter,
		); err != nil {
			return nil, fmt.Errorf("scan runtime work: %w", err)
		}
		items = append(items, work)
	}
	return items, rows.Err()
}

// UpsertRuntimeWork inserts or updates a runtime work projection in an existing transaction.
func (tx *Tx) UpsertRuntimeWork(work *RuntimeWork) error {
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_work (
			bead_id, title, title_disclosure, status, priority, bead_type, assignee, claimed_at,
			blocked_by_count, unblocks_count, labels, score, score_reason,
			collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bead_id) DO UPDATE SET
			title = excluded.title,
			title_disclosure = excluded.title_disclosure,
			status = excluded.status,
			priority = excluded.priority,
			bead_type = excluded.bead_type,
			assignee = excluded.assignee,
			claimed_at = excluded.claimed_at,
			blocked_by_count = excluded.blocked_by_count,
			unblocks_count = excluded.unblocks_count,
			labels = excluded.labels,
			score = excluded.score,
			score_reason = excluded.score_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after`,
		work.BeadID, work.Title, nullableString(work.TitleDisclosure), work.Status, work.Priority, work.BeadType,
		nullableString(work.Assignee), work.ClaimedAt, work.BlockedByCount, work.UnblocksCount,
		nullableString(work.Labels), work.Score, nullableString(work.ScoreReason),
		work.CollectedAt, work.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime work: %w", err)
	}
	return nil
}

// DeleteRuntimeWork removes a runtime work projection in an existing transaction.
func (tx *Tx) DeleteRuntimeWork(beadID string) error {
	_, err := tx.tx.Exec("DELETE FROM runtime_work WHERE bead_id = ?", beadID)
	if err != nil {
		return fmt.Errorf("delete runtime work: %w", err)
	}
	return nil
}

// =============================================================================
// Runtime Coordination Operations
// =============================================================================

// UpsertRuntimeCoordination inserts or updates a runtime coordination projection.
func (s *Store) UpsertRuntimeCoordination(coord *RuntimeCoordination) error {
	return s.Transaction(func(tx *Tx) error {
		return tx.UpsertRuntimeCoordination(coord)
	})
}

// GetRuntimeCoordination retrieves one project’s inbox projection, including stale evidence.
func (s *Store) GetRuntimeCoordination(projectDir, agentName string) (*RuntimeCoordination, error) {
	projectDir = CanonicalAttentionProject(projectDir)
	if projectDir == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	coord := &RuntimeCoordination{}
	err := s.db.QueryRow(`
		SELECT project_dir, agent_name, COALESCE(session_name, ''), COALESCE(pane, ''),
			unread_count, pending_ack_count, urgent_count,
			COALESCE(last_message_subject, ''), COALESCE(last_message_subject_disclosure, ''),
			COALESCE(last_message_preview, ''), COALESCE(last_message_preview_disclosure, ''),
			last_message_at, last_sent_at, last_received_at, collected_at, stale_after
		FROM runtime_coordination
		WHERE project_dir = ? AND agent_name = ?`, projectDir, agentName,
	).Scan(
		&coord.ProjectDir, &coord.AgentName, &coord.SessionName, &coord.Pane,
		&coord.UnreadCount, &coord.PendingAckCount, &coord.UrgentCount,
		&coord.LastMessageSubject, &coord.LastMessageSubjectDisclosure,
		&coord.LastMessagePreview, &coord.LastMessagePreviewDisclosure,
		&coord.LastMessageAt, &coord.LastSentAt, &coord.LastReceivedAt,
		&coord.CollectedAt, &coord.StaleAfter,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime coordination: %w", err)
	}
	return coord, nil
}

// ListFreshRuntimeCoordination returns fresh inboxes from one project, optionally filtered by session.
func (s *Store) ListFreshRuntimeCoordination(projectDir, sessionName string) ([]RuntimeCoordination, error) {
	projectDir = CanonicalAttentionProject(projectDir)
	if projectDir == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT project_dir, agent_name, COALESCE(session_name, ''), COALESCE(pane, ''),
			unread_count, pending_ack_count, urgent_count,
			COALESCE(last_message_subject, ''), COALESCE(last_message_subject_disclosure, ''),
			COALESCE(last_message_preview, ''), COALESCE(last_message_preview_disclosure, ''),
			last_message_at, last_sent_at, last_received_at, collected_at, stale_after
		FROM runtime_coordination
		WHERE project_dir = ? AND stale_after > datetime('now')`
	args := []interface{}{projectDir}
	if sessionName != "" {
		query += ` AND session_name = ?`
		args = append(args, sessionName)
	}
	query += ` ORDER BY urgent_count DESC, unread_count DESC, agent_name ASC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list runtime coordination: %w", err)
	}
	defer rows.Close()

	var items []RuntimeCoordination
	for rows.Next() {
		var coord RuntimeCoordination
		if err := rows.Scan(
			&coord.ProjectDir, &coord.AgentName, &coord.SessionName, &coord.Pane,
			&coord.UnreadCount, &coord.PendingAckCount, &coord.UrgentCount,
			&coord.LastMessageSubject, &coord.LastMessageSubjectDisclosure,
			&coord.LastMessagePreview, &coord.LastMessagePreviewDisclosure,
			&coord.LastMessageAt, &coord.LastSentAt, &coord.LastReceivedAt,
			&coord.CollectedAt, &coord.StaleAfter,
		); err != nil {
			return nil, fmt.Errorf("scan runtime coordination: %w", err)
		}
		items = append(items, coord)
	}
	return items, rows.Err()
}

// UpsertRuntimeCoordination inserts or updates a runtime coordination projection in an existing transaction.
func (tx *Tx) UpsertRuntimeCoordination(coord *RuntimeCoordination) error {
	if coord == nil {
		return fmt.Errorf("upsert runtime coordination: nil inbox")
	}
	projectDir := CanonicalAttentionProject(coord.ProjectDir)
	if projectDir == "" || strings.TrimSpace(coord.AgentName) == "" {
		return fmt.Errorf("upsert runtime coordination: absolute project directory and agent name required")
	}
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_coordination (
			project_dir, agent_name, session_name, pane, unread_count, pending_ack_count, urgent_count,
			last_message_subject, last_message_subject_disclosure,
			last_message_preview, last_message_preview_disclosure,
			last_message_at, last_sent_at, last_received_at, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_dir, agent_name) DO UPDATE SET
			session_name = excluded.session_name,
			pane = excluded.pane,
			unread_count = excluded.unread_count,
			pending_ack_count = excluded.pending_ack_count,
			urgent_count = excluded.urgent_count,
			last_message_subject = excluded.last_message_subject,
			last_message_subject_disclosure = excluded.last_message_subject_disclosure,
			last_message_preview = excluded.last_message_preview,
			last_message_preview_disclosure = excluded.last_message_preview_disclosure,
			last_message_at = excluded.last_message_at,
			last_sent_at = excluded.last_sent_at,
			last_received_at = excluded.last_received_at,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after
		WHERE excluded.collected_at >= runtime_coordination.collected_at`,
		projectDir, coord.AgentName, nullableString(coord.SessionName), nullableString(coord.Pane),
		coord.UnreadCount, coord.PendingAckCount, coord.UrgentCount,
		nullableString(coord.LastMessageSubject), nullableString(coord.LastMessageSubjectDisclosure),
		nullableString(coord.LastMessagePreview), nullableString(coord.LastMessagePreviewDisclosure),
		coord.LastMessageAt, coord.LastSentAt, coord.LastReceivedAt,
		coord.CollectedAt, coord.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime coordination: %w", err)
	}
	return nil
}

// PruneRuntimeCoordination removes inboxes absent from a complete project census.
// A later partial observation may have already refreshed some of these rows.
func (tx *Tx) PruneRuntimeCoordination(projectDir string, agents []string, collectedAt time.Time) error {
	projectDir = CanonicalAttentionProject(projectDir)
	if projectDir == "" {
		return fmt.Errorf("prune runtime coordination: absolute project directory required")
	}
	names, err := json.Marshal(agents)
	if err != nil {
		return err
	}
	_, err = tx.tx.Exec(`DELETE FROM runtime_coordination
		WHERE project_dir = ? AND collected_at <= ?
		AND agent_name NOT IN (SELECT value FROM json_each(?) WHERE type = 'text')`,
		projectDir, collectedAt, string(names))
	if err != nil {
		return fmt.Errorf("prune runtime coordination: %w", err)
	}
	return nil
}

// =============================================================================
// Runtime Handoff Operations
// =============================================================================

// UpsertRuntimeHandoff inserts or updates the runtime handoff projection
// keyed by (session_name, working_dir). See ntm#135.
func (s *Store) UpsertRuntimeHandoff(handoff *RuntimeHandoff) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO runtime_handoff (
			session_name, working_dir, status, goal, goal_disclosure, now_text, now_disclosure,
			updated_at, active_beads, agent_mail_threads, blockers, blocker_disclosures,
			files, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_name, working_dir) DO UPDATE SET
			status = excluded.status,
			goal = excluded.goal,
			goal_disclosure = excluded.goal_disclosure,
			now_text = excluded.now_text,
			now_disclosure = excluded.now_disclosure,
			updated_at = excluded.updated_at,
			active_beads = excluded.active_beads,
			agent_mail_threads = excluded.agent_mail_threads,
			blockers = excluded.blockers,
			blocker_disclosures = excluded.blocker_disclosures,
			files = excluded.files,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after
		WHERE excluded.collected_at >= runtime_handoff.collected_at`,
		handoff.SessionName, handoff.WorkingDir, nullableString(handoff.Status), nullableString(handoff.Goal),
		nullableString(handoff.GoalDisclosure), nullableString(handoff.NowText),
		nullableString(handoff.NowDisclosure), handoff.UpdatedAt,
		nullableString(handoff.ActiveBeads), nullableString(handoff.AgentMailThreads),
		nullableString(handoff.Blockers), nullableString(handoff.BlockerDisclosures),
		nullableString(handoff.Files), handoff.CollectedAt, handoff.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime handoff: %w", err)
	}
	return nil
}

// GetRuntimeHandoff retrieves the latest fresh handoff across all projects.
func (s *Store) GetRuntimeHandoff() (*RuntimeHandoff, error) {
	return s.getRuntimeHandoff(nil)
}

// GetRuntimeHandoffForProject retrieves a handoff only from the specified project.
func (s *Store) GetRuntimeHandoffForProject(workingDir string) (*RuntimeHandoff, error) {
	workingDir = CanonicalAttentionProject(workingDir)
	if workingDir == "" {
		return nil, nil
	}
	return s.getRuntimeHandoff(&workingDir)
}

func (s *Store) getRuntimeHandoff(workingDir *string) (*RuntimeHandoff, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	handoff := &RuntimeHandoff{}
	query := `
		SELECT session_name, working_dir, COALESCE(status, ''), COALESCE(goal, ''), COALESCE(goal_disclosure, ''),
			COALESCE(now_text, ''), COALESCE(now_disclosure, ''), updated_at,
			COALESCE(active_beads, ''), COALESCE(agent_mail_threads, ''), COALESCE(blockers, ''),
			COALESCE(blocker_disclosures, ''), COALESCE(files, ''), collected_at, stale_after
		FROM runtime_handoff
		WHERE stale_after > datetime('now')
	`
	var args []interface{}
	if workingDir != nil {
		query += ` AND working_dir = ?`
		args = append(args, *workingDir)
	}
	query += ` ORDER BY COALESCE(updated_at, collected_at) DESC, collected_at DESC, session_name, working_dir LIMIT 1`
	err := s.db.QueryRow(query, args...).Scan(
		&handoff.SessionName, &handoff.WorkingDir, &handoff.Status, &handoff.Goal, &handoff.GoalDisclosure,
		&handoff.NowText, &handoff.NowDisclosure, &handoff.UpdatedAt,
		&handoff.ActiveBeads, &handoff.AgentMailThreads, &handoff.Blockers,
		&handoff.BlockerDisclosures, &handoff.Files, &handoff.CollectedAt, &handoff.StaleAfter,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime handoff: %w", err)
	}
	return handoff, nil
}

// UpsertRuntimeHandoff inserts or updates the runtime handoff projection
// (keyed by session_name + working_dir; see ntm#135) inside an existing
// transaction.
func (tx *Tx) UpsertRuntimeHandoff(handoff *RuntimeHandoff) error {
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_handoff (
			session_name, working_dir, status, goal, goal_disclosure, now_text, now_disclosure,
			updated_at, active_beads, agent_mail_threads, blockers, blocker_disclosures,
			files, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_name, working_dir) DO UPDATE SET
			status = excluded.status,
			goal = excluded.goal,
			goal_disclosure = excluded.goal_disclosure,
			now_text = excluded.now_text,
			now_disclosure = excluded.now_disclosure,
			updated_at = excluded.updated_at,
			active_beads = excluded.active_beads,
			agent_mail_threads = excluded.agent_mail_threads,
			blockers = excluded.blockers,
			blocker_disclosures = excluded.blocker_disclosures,
			files = excluded.files,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after
		WHERE excluded.collected_at >= runtime_handoff.collected_at`,
		handoff.SessionName, handoff.WorkingDir, nullableString(handoff.Status), nullableString(handoff.Goal),
		nullableString(handoff.GoalDisclosure), nullableString(handoff.NowText),
		nullableString(handoff.NowDisclosure), handoff.UpdatedAt,
		nullableString(handoff.ActiveBeads), nullableString(handoff.AgentMailThreads),
		nullableString(handoff.Blockers), nullableString(handoff.BlockerDisclosures),
		nullableString(handoff.Files), handoff.CollectedAt, handoff.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime handoff: %w", err)
	}
	return nil
}

// DeleteRuntimeHandoffsForScope reconciles a successful empty handoff read.
// A session-specific read can only clear that session within the project.
func (tx *Tx) DeleteRuntimeHandoffsForScope(workingDir, session string, observedAt time.Time) error {
	query := `DELETE FROM runtime_handoff WHERE working_dir = ? AND collected_at <= ?`
	args := []interface{}{workingDir, observedAt}
	if session != "" {
		query += ` AND session_name = ?`
		args = append(args, session)
	}
	if _, err := tx.tx.Exec(query, args...); err != nil {
		return fmt.Errorf("delete runtime handoffs for scope: %w", err)
	}
	return nil
}

// DeleteRuntimeHandoff removes ALL runtime handoff projections inside an
// existing transaction.
//
// Since ntm#135 this table is keyed on (session_name, working_dir) and can hold a
// row per scope, so this is a global truncation, not the singleton delete the
// pre-#135 callers wrote. Only use it when the caller can state authoritatively
// that no handoff exists for any scope — a full projection refresh whose source
// reported successfully. A caller that merely failed to observe a handoff must
// not call this; it would delete every other scope's row on a transient outage.
func (tx *Tx) DeleteRuntimeHandoff() error {
	_, err := tx.tx.Exec(`DELETE FROM runtime_handoff`)
	if err != nil {
		return fmt.Errorf("delete runtime handoff: %w", err)
	}
	return nil
}

// =============================================================================
// Runtime Quota Operations
// =============================================================================

// UpsertRuntimeQuota inserts or updates a runtime quota projection.
func (s *Store) UpsertRuntimeQuota(quota *RuntimeQuota) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO runtime_quota (
			provider, account, limit_hit, used_pct, used_pct_known, used_pct_source, resets_at, is_active,
			healthy, health_reason, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, account) DO UPDATE SET
			limit_hit = excluded.limit_hit,
			used_pct = excluded.used_pct,
			used_pct_known = excluded.used_pct_known,
			used_pct_source = excluded.used_pct_source,
			resets_at = excluded.resets_at,
			is_active = excluded.is_active,
			healthy = excluded.healthy,
			health_reason = excluded.health_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after
		WHERE excluded.collected_at >= runtime_quota.collected_at`,
		quota.Provider, quota.Account, quota.LimitHit, quota.UsedPct, quota.UsedPctKnown, quota.UsedPctSource, quota.ResetsAt,
		quota.IsActive, quota.Healthy, nullableString(quota.HealthReason),
		quota.CollectedAt, quota.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime quota: %w", err)
	}
	return nil
}

// GetRuntimeQuota retrieves a runtime quota projection by provider/account.
func (s *Store) GetRuntimeQuota(provider, account string) (*RuntimeQuota, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	quota := &RuntimeQuota{}
	var limitHit, usedPctKnown, isActive, healthy int
	err := s.db.QueryRow(`
		SELECT provider, account, limit_hit, used_pct, used_pct_known, COALESCE(used_pct_source, 'unknown'), resets_at, is_active,
			healthy, COALESCE(health_reason, ''), collected_at, stale_after
		FROM runtime_quota
		WHERE provider = ? AND account = ?`, provider, account,
	).Scan(
		&quota.Provider, &quota.Account, &limitHit, &quota.UsedPct, &usedPctKnown, &quota.UsedPctSource, &quota.ResetsAt,
		&isActive, &healthy, &quota.HealthReason, &quota.CollectedAt, &quota.StaleAfter,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get runtime quota: %w", err)
	}
	quota.LimitHit = limitHit == 1
	quota.UsedPctKnown = usedPctKnown == 1
	quota.IsActive = isActive == 1
	quota.Healthy = healthy == 1
	return quota, nil
}

// ListFreshRuntimeQuota returns fresh quota projections, optionally filtered by provider.
func (s *Store) ListFreshRuntimeQuota(provider string) ([]RuntimeQuota, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT provider, account, limit_hit, used_pct, used_pct_known, COALESCE(used_pct_source, 'unknown'), resets_at, is_active,
			healthy, COALESCE(health_reason, ''), collected_at, stale_after
		FROM runtime_quota
		WHERE stale_after > datetime('now')`
	args := []interface{}{}
	if provider != "" {
		query += ` AND provider = ?`
		args = append(args, provider)
	}
	query += ` ORDER BY is_active DESC, limit_hit DESC, used_pct DESC, provider ASC, account ASC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list runtime quota: %w", err)
	}
	defer rows.Close()

	var items []RuntimeQuota
	for rows.Next() {
		var quota RuntimeQuota
		var limitHit, usedPctKnown, isActive, healthy int
		if err := rows.Scan(
			&quota.Provider, &quota.Account, &limitHit, &quota.UsedPct, &usedPctKnown, &quota.UsedPctSource, &quota.ResetsAt,
			&isActive, &healthy, &quota.HealthReason, &quota.CollectedAt, &quota.StaleAfter,
		); err != nil {
			return nil, fmt.Errorf("scan runtime quota: %w", err)
		}
		quota.LimitHit = limitHit == 1
		quota.UsedPctKnown = usedPctKnown == 1
		quota.IsActive = isActive == 1
		quota.Healthy = healthy == 1
		items = append(items, quota)
	}
	return items, rows.Err()
}

// UpsertRuntimeQuota inserts or updates a runtime quota projection in an existing transaction.
func (tx *Tx) UpsertRuntimeQuota(quota *RuntimeQuota) error {
	_, err := tx.tx.Exec(`
		INSERT INTO runtime_quota (
			provider, account, limit_hit, used_pct, used_pct_known, used_pct_source, resets_at, is_active,
			healthy, health_reason, collected_at, stale_after
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(provider, account) DO UPDATE SET
			limit_hit = excluded.limit_hit,
			used_pct = excluded.used_pct,
			used_pct_known = excluded.used_pct_known,
			used_pct_source = excluded.used_pct_source,
			resets_at = excluded.resets_at,
			is_active = excluded.is_active,
			healthy = excluded.healthy,
			health_reason = excluded.health_reason,
			collected_at = excluded.collected_at,
			stale_after = excluded.stale_after
		WHERE excluded.collected_at >= runtime_quota.collected_at`,
		quota.Provider, quota.Account, quota.LimitHit, quota.UsedPct, quota.UsedPctKnown, quota.UsedPctSource, quota.ResetsAt,
		quota.IsActive, quota.Healthy, nullableString(quota.HealthReason),
		quota.CollectedAt, quota.StaleAfter,
	)
	if err != nil {
		return fmt.Errorf("upsert runtime quota: %w", err)
	}
	return nil
}

// DeleteRuntimeQuota removes a runtime quota projection in an existing transaction.
func (tx *Tx) DeleteRuntimeQuota(provider, account string) error {
	_, err := tx.tx.Exec(`DELETE FROM runtime_quota WHERE provider = ? AND account = ?`, provider, account)
	if err != nil {
		return fmt.Errorf("delete runtime quota: %w", err)
	}
	return nil
}

// GCStaleRuntimeData prunes snapshot-style rows after they have remained stale for a grace window.
func (s *Store) GCStaleRuntimeData(cfg RuntimeGCConfig) (RuntimeGCResult, error) {
	cfg = normalizeRuntimeGCConfig(cfg)
	projectionCutoff := time.Now().UTC().Add(-cfg.ProjectionGracePeriod)
	sourceHealthCutoff := time.Now().UTC().Add(-cfg.SourceHealthRetention)

	s.mu.Lock()
	defer s.mu.Unlock()

	var result RuntimeGCResult
	var err error
	if result.StaleHandoff, err = execRowsAffected(s.db, `DELETE FROM runtime_handoff WHERE stale_after < ?`, "gc stale runtime handoff", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleCoordination, err = execRowsAffected(s.db, `DELETE FROM runtime_coordination WHERE stale_after < ?`, "gc stale runtime coordination", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleWork, err = execRowsAffected(s.db, `DELETE FROM runtime_work WHERE stale_after < ?`, "gc stale runtime work", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleQuota, err = execRowsAffected(s.db, `DELETE FROM runtime_quota WHERE stale_after < ?`, "gc stale runtime quota", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleAgents, err = execRowsAffected(s.db, `DELETE FROM runtime_agents WHERE stale_after < ?`, "gc stale runtime agents", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleSessions, err = execRowsAffected(s.db, `DELETE FROM runtime_sessions WHERE stale_after < ?`, "gc stale runtime sessions", projectionCutoff); err != nil {
		return result, err
	}
	if result.StaleSourceHealth, err = execRowsAffected(s.db, `DELETE FROM source_health WHERE last_check_at < ?`, "gc stale source health", sourceHealthCutoff); err != nil {
		return result, err
	}
	return result, nil
}

// RunGC performs the bounded runtime cleanup pass used by periodic maintenance loops.
func (s *Store) RunGC(cfg RuntimeGCConfig) (RuntimeGCResult, error) {
	cfg = normalizeRuntimeGCConfig(cfg)
	result, err := s.GCStaleRuntimeData(cfg)
	if err != nil {
		return result, err
	}
	if result.ExpiredIncidents, err = s.GCResolvedIncidents(cfg.ResolvedIncidentRetention); err != nil {
		return result, err
	}
	if result.ExpiredAttentionEvents, err = s.GCExpiredEvents(); err != nil {
		return result, err
	}
	if result.ExpiredAuditEvents, err = s.GCExpiredAuditEvents(); err != nil {
		return result, err
	}
	if result.ExpiredAuditDecisions, err = s.GCExpiredAuditDecisions(); err != nil {
		return result, err
	}
	if cfg.MaxAuditDecisionRows > 0 {
		if result.CompactedAuditDecisions, err = s.CompactAuditDecisionLog(cfg.MaxAuditDecisionRows); err != nil {
			return result, err
		}
	}
	if result.ExpiredSendOperations, err = s.GCCompletedSendOperations(0); err != nil {
		return result, err
	}
	if result.ExpiredOutputSeqRows, err = s.GCStaleOutputSeqWatermarks(0); err != nil {
		return result, err
	}
	return result, nil
}

// GCStaleOutputSeqWatermarks prunes output-sequence watermark rows (#246)
// whose scope has not been observed within the retention window — dead
// sessions and replaced panes would otherwise accumulate rows forever.
// Only the output_seq watermark type is touched; velocity baselines keep
// their pre-existing lifecycle.
func (s *Store) GCStaleOutputSeqWatermarks(retention time.Duration) (int64, error) {
	if retention <= 0 {
		retention = DefaultOutputSeqWatermarkRetention
	}
	cutoff := time.Now().UTC().Add(-retention)

	s.mu.Lock()
	defer s.mu.Unlock()

	return execRowsAffected(s.db,
		`DELETE FROM output_watermarks WHERE watermark_type = 'output_seq' AND updated_at < ?`,
		"gc stale output-seq watermarks", cutoff)
}

// =============================================================================
// Source Health Operations
// =============================================================================

// UpsertSourceHealth inserts or updates a source health record.
func (s *Store) UpsertSourceHealth(health *SourceHealth) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO source_health (
			source_name, available, healthy, reason,
			last_success_at, last_failure_at, last_check_at,
			latency_ms, avg_latency_ms, version,
			consecutive_failures, last_error, last_error_code
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_name) DO UPDATE SET
			available = excluded.available,
			healthy = excluded.healthy,
			reason = excluded.reason,
			last_success_at = excluded.last_success_at,
			last_failure_at = excluded.last_failure_at,
			last_check_at = excluded.last_check_at,
			latency_ms = excluded.latency_ms,
			avg_latency_ms = excluded.avg_latency_ms,
			version = excluded.version,
			consecutive_failures = excluded.consecutive_failures,
			last_error = excluded.last_error,
			last_error_code = excluded.last_error_code
		WHERE excluded.last_check_at >= source_health.last_check_at`,
		health.SourceName, health.Available, health.Healthy, health.Reason,
		health.LastSuccessAt, health.LastFailureAt, health.LastCheckAt,
		health.LatencyMs, health.AvgLatencyMs, health.Version,
		health.ConsecutiveFailures, health.LastError, health.LastErrorCode,
	)
	if err != nil {
		return fmt.Errorf("upsert source health: %w", err)
	}
	return nil
}

// UpsertSourceHealth inserts or updates a source health record in an existing transaction.
func (tx *Tx) UpsertSourceHealth(health *SourceHealth) error {
	_, err := tx.tx.Exec(`
		INSERT INTO source_health (
			source_name, available, healthy, reason,
			last_success_at, last_failure_at, last_check_at,
			latency_ms, avg_latency_ms, version,
			consecutive_failures, last_error, last_error_code
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_name) DO UPDATE SET
			available = excluded.available,
			healthy = excluded.healthy,
			reason = excluded.reason,
			last_success_at = excluded.last_success_at,
			last_failure_at = excluded.last_failure_at,
			last_check_at = excluded.last_check_at,
			latency_ms = excluded.latency_ms,
			avg_latency_ms = excluded.avg_latency_ms,
			version = excluded.version,
			consecutive_failures = excluded.consecutive_failures,
			last_error = excluded.last_error,
			last_error_code = excluded.last_error_code
		WHERE excluded.last_check_at >= source_health.last_check_at`,
		health.SourceName, health.Available, health.Healthy, health.Reason,
		health.LastSuccessAt, health.LastFailureAt, health.LastCheckAt,
		health.LatencyMs, health.AvgLatencyMs, health.Version,
		health.ConsecutiveFailures, health.LastError, health.LastErrorCode,
	)
	if err != nil {
		return fmt.Errorf("upsert source health: %w", err)
	}
	return nil
}

// DeleteSourceHealth removes a source health record in an existing transaction.
func (tx *Tx) DeleteSourceHealth(sourceName string) error {
	_, err := tx.tx.Exec("DELETE FROM source_health WHERE source_name = ?", sourceName)
	if err != nil {
		return fmt.Errorf("delete source health: %w", err)
	}
	return nil
}

// GetSourceHealth retrieves health for a specific source.
func (s *Store) GetSourceHealth(sourceName string) (*SourceHealth, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	health := &SourceHealth{}
	var available, healthy int
	err := s.db.QueryRow(`
		SELECT source_name, available, healthy, COALESCE(reason, ''),
			last_success_at, last_failure_at, last_check_at,
			latency_ms, avg_latency_ms, COALESCE(version, ''),
			consecutive_failures, COALESCE(last_error, ''), COALESCE(last_error_code, '')
		FROM source_health WHERE source_name = ?`, sourceName,
	).Scan(
		&health.SourceName, &available, &healthy, &health.Reason,
		&health.LastSuccessAt, &health.LastFailureAt, &health.LastCheckAt,
		&health.LatencyMs, &health.AvgLatencyMs, &health.Version,
		&health.ConsecutiveFailures, &health.LastError, &health.LastErrorCode,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get source health: %w", err)
	}
	health.Available = available == 1
	health.Healthy = healthy == 1
	return health, nil
}

// GetAllSourceHealth returns health for all sources.
func (s *Store) GetAllSourceHealth() ([]SourceHealth, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT source_name, available, healthy, COALESCE(reason, ''),
			last_success_at, last_failure_at, last_check_at,
			latency_ms, avg_latency_ms, COALESCE(version, ''),
			consecutive_failures, COALESCE(last_error, ''), COALESCE(last_error_code, '')
		FROM source_health
		ORDER BY source_name`)
	if err != nil {
		return nil, fmt.Errorf("list source health: %w", err)
	}
	defer rows.Close()

	var results []SourceHealth
	for rows.Next() {
		var health SourceHealth
		var available, healthy int
		if err := rows.Scan(
			&health.SourceName, &available, &healthy, &health.Reason,
			&health.LastSuccessAt, &health.LastFailureAt, &health.LastCheckAt,
			&health.LatencyMs, &health.AvgLatencyMs, &health.Version,
			&health.ConsecutiveFailures, &health.LastError, &health.LastErrorCode,
		); err != nil {
			return nil, fmt.Errorf("scan source health: %w", err)
		}
		health.Available = available == 1
		health.Healthy = healthy == 1
		results = append(results, health)
	}
	return results, rows.Err()
}

// GetDegradedSources returns sources that are unavailable or unhealthy.
func (s *Store) GetDegradedSources() ([]SourceHealth, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT source_name, available, healthy, COALESCE(reason, ''),
			last_success_at, last_failure_at, last_check_at,
			latency_ms, avg_latency_ms, COALESCE(version, ''),
			consecutive_failures, COALESCE(last_error, ''), COALESCE(last_error_code, '')
		FROM source_health
		WHERE available = 0 OR healthy = 0
		ORDER BY source_name`)
	if err != nil {
		return nil, fmt.Errorf("list degraded sources: %w", err)
	}
	defer rows.Close()

	var results []SourceHealth
	for rows.Next() {
		var health SourceHealth
		var available, healthy int
		if err := rows.Scan(
			&health.SourceName, &available, &healthy, &health.Reason,
			&health.LastSuccessAt, &health.LastFailureAt, &health.LastCheckAt,
			&health.LatencyMs, &health.AvgLatencyMs, &health.Version,
			&health.ConsecutiveFailures, &health.LastError, &health.LastErrorCode,
		); err != nil {
			return nil, fmt.Errorf("scan degraded source: %w", err)
		}
		health.Available = available == 1
		health.Healthy = healthy == 1
		results = append(results, health)
	}
	return results, rows.Err()
}

// =============================================================================
// Attention Event Operations
// =============================================================================

// AppendAttentionEvent inserts an attention event and returns its cursor.
func (s *Store) AppendAttentionEvent(event *StoredAttentionEvent) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return appendAttentionEventExec(s.db, event)
}

// AppendAttentionEvent appends within the caller's observation transaction, so
// an event and the baseline that produced it commit or roll back together.
func (tx *Tx) AppendAttentionEvent(event *StoredAttentionEvent) (int64, error) {
	return appendAttentionEventExec(tx.tx, event)
}

func appendAttentionEventExec(exec sqlExecer, event *StoredAttentionEvent) (int64, error) {
	if event == nil {
		return 0, fmt.Errorf("append attention event: nil event")
	}
	// Store canonical project identity so SQL tails and live scope matching
	// agree even when a producer uses a symlink or a path containing "..".
	var details map[string]json.RawMessage
	if json.Unmarshal([]byte(event.Details), &details) == nil {
		var project string
		if json.Unmarshal(details["project_dir"], &project) == nil {
			if canonical := CanonicalAttentionProject(project); canonical != "" && canonical != project {
				details["project_dir"], _ = json.Marshal(canonical)
				if encoded, err := json.Marshal(details); err == nil {
					event.Details = string(encoded)
				}
			}
		}
	}
	result, err := exec.Exec(`
		INSERT INTO attention_events (
			ts, session_name, pane, category, event_type, source,
			actionability, severity, reason_code, summary, details, next_actions,
			dedup_key, dedup_count, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.Ts, event.SessionName, event.Pane, event.Category,
		event.EventType, event.Source, event.Actionability, event.Severity, event.ReasonCode,
		event.Summary, event.Details, event.NextActions,
		event.DedupKey, event.DedupCount, event.ExpiresAt,
	)
	if err != nil {
		return 0, fmt.Errorf("append attention event: %w", err)
	}

	cursor, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get event cursor: %w", err)
	}
	return cursor, nil
}

// CanonicalAttentionProject accepts only absolute project identities. Resolve
// symlinks before cleaning: link/.. need not refer to the link's parent.
func CanonicalAttentionProject(projectDir string) string {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" || !filepath.IsAbs(projectDir) {
		return ""
	}
	if realPath, err := filepath.EvalSymlinks(projectDir); err == nil {
		return realPath
	}
	return filepath.Clean(projectDir)
}

// AppendAttentionEventDeduplicated enforces a cooldown in the same transaction
// as the append. A process-local lookup cannot prevent two short-lived CLI
// processes from publishing the same event concurrently.
func (s *Store) AppendAttentionEventDeduplicated(event *StoredAttentionEvent, window time.Duration) (int64, bool, error) {
	if event == nil {
		return 0, false, fmt.Errorf("append attention event: nil event")
	}
	event.DedupKey = strings.TrimSpace(event.DedupKey)
	var cursor int64
	err := s.Transaction(func(tx *Tx) error {
		if strings.TrimSpace(event.DedupKey) != "" && window > 0 {
			var latest time.Time
			err := tx.tx.QueryRow(`SELECT ts FROM attention_events
				WHERE dedup_key = ? ORDER BY cursor DESC LIMIT 1`, event.DedupKey).Scan(&latest)
			if err != nil && err != sql.ErrNoRows {
				return fmt.Errorf("read attention cooldown: %w", err)
			}
			if err == nil && !latest.Before(event.Ts.Add(-window)) {
				return nil
			}
		}
		var err error
		cursor, err = tx.AppendAttentionEvent(event)
		return err
	})
	return cursor, cursor > 0 && err == nil, err
}

// GetAttentionEventsSince returns events with cursor > sinceCursor.
func (s *Store) GetAttentionEventsSince(sinceCursor int64, limit int) ([]StoredAttentionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	rows, err := s.db.Query(`
		SELECT cursor, ts, COALESCE(session_name, ''), COALESCE(pane, ''),
			category, event_type, source, actionability, severity, COALESCE(reason_code, ''),
			summary, COALESCE(details, ''), COALESCE(next_actions, ''),
			COALESCE(dedup_key, ''), dedup_count, expires_at
		FROM attention_events
		WHERE cursor > ?
		  AND (expires_at IS NULL OR expires_at >= datetime('now'))
		ORDER BY cursor ASC
		LIMIT ?`, sinceCursor, limit)
	if err != nil {
		return nil, fmt.Errorf("get events since cursor: %w", err)
	}
	defer rows.Close()

	var events []StoredAttentionEvent
	for rows.Next() {
		var event StoredAttentionEvent
		if err := rows.Scan(
			&event.Cursor, &event.Ts, &event.SessionName, &event.Pane,
			&event.Category, &event.EventType, &event.Source,
			&event.Actionability, &event.Severity, &event.ReasonCode, &event.Summary,
			&event.Details, &event.NextActions, &event.DedupKey,
			&event.DedupCount, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan attention event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// ReadAttentionStreamPage reads replay bounds and a bounded event page from
// one SQLite snapshot. A stream must not validate an old window and then skip
// events removed by another process's GC before its separate page query.
// Since -1 requests only the current durable boundary, with no historical rows.
func (s *Store) ReadAttentionStreamPage(sinceCursor int64, limit int) (AttentionReplayWindow, []StoredAttentionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	// Match the existing datetime('now') eligibility boundary, but bind it once
	// so window metadata and rows cannot disagree as an event expires. A single
	// SELECT also avoids _txlock=immediate reserving a writer for a read poll.
	cutoff := time.Now().UTC().Format("2006-01-02 15:04:05")
	rows, err := s.db.Query(`
		WITH replay_window AS (
			SELECT
				(SELECT MIN(cursor) FROM attention_events WHERE expires_at IS NULL OR expires_at >= ?) AS oldest,
				MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'attention_events'), 0),
					COALESCE((SELECT MAX(cursor) FROM attention_events), 0)) AS newest,
				(SELECT COUNT(*) FROM attention_events WHERE expires_at IS NULL OR expires_at >= ?) AS event_count,
				(SELECT ts FROM attention_events ORDER BY ts DESC LIMIT 1) AS last_event_at
		), page AS (
			SELECT cursor, ts, session_name, pane, category, event_type, source,
				actionability, severity, reason_code, summary, details, next_actions,
				dedup_key, dedup_count, expires_at
			FROM attention_events
			WHERE ? <> -1 AND cursor > ?
				AND (expires_at IS NULL OR expires_at >= ?)
			ORDER BY cursor ASC LIMIT ?
		)
		SELECT w.oldest, w.newest, w.event_count, w.last_event_at,
			p.cursor, p.ts, COALESCE(p.session_name, ''), COALESCE(p.pane, ''),
			COALESCE(p.category, ''), COALESCE(p.event_type, ''), COALESCE(p.source, ''),
			COALESCE(p.actionability, ''), COALESCE(p.severity, ''), COALESCE(p.reason_code, ''),
			COALESCE(p.summary, ''), COALESCE(p.details, ''), COALESCE(p.next_actions, ''),
			COALESCE(p.dedup_key, ''), COALESCE(p.dedup_count, 0), p.expires_at
		FROM replay_window w LEFT JOIN page p ON 1 = 1
		ORDER BY p.cursor ASC`, cutoff, cutoff, sinceCursor, sinceCursor, cutoff, limit)
	if err != nil {
		return AttentionReplayWindow{}, nil, fmt.Errorf("read attention stream page: %w", err)
	}
	defer rows.Close()

	var window AttentionReplayWindow
	var events []StoredAttentionEvent
	for rows.Next() {
		var oldest, cursor sql.NullInt64
		var lastEventAt, ts, expiresAt sql.NullTime
		var event StoredAttentionEvent
		if err := rows.Scan(&oldest, &window.NewestCursor, &window.EventCount, &lastEventAt,
			&cursor, &ts, &event.SessionName, &event.Pane, &event.Category, &event.EventType,
			&event.Source, &event.Actionability, &event.Severity, &event.ReasonCode,
			&event.Summary, &event.Details, &event.NextActions, &event.DedupKey,
			&event.DedupCount, &expiresAt); err != nil {
			return AttentionReplayWindow{}, nil, fmt.Errorf("scan attention stream page: %w", err)
		}
		if oldest.Valid {
			window.OldestCursor = oldest.Int64
		}
		if lastEventAt.Valid {
			last := lastEventAt.Time.UTC()
			window.LastEventAt = &last
		}
		if !cursor.Valid {
			continue // LEFT JOIN retains metadata for an empty page.
		}
		event.Cursor, event.Ts = cursor.Int64, ts.Time
		if expiresAt.Valid {
			expiry := expiresAt.Time
			event.ExpiresAt = &expiry
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return AttentionReplayWindow{}, nil, fmt.Errorf("read attention stream page rows: %w", err)
	}
	return window, events, nil
}

// GetRecentAttentionEvents returns up to limit newest non-expired attention
// events ordered by cursor DESC, optionally scoped to sessionName.
func (s *Store) GetRecentAttentionEvents(limit int, sessionName, projectDir string) ([]StoredAttentionEvent, error) {
	return s.GetRecentAttentionEventsBefore(0, limit, sessionName, projectDir)
}

// GetRecentAttentionEventsBefore returns the next descending page strictly
// below beforeCursor. Zero starts at the newest retained event.
func (s *Store) GetRecentAttentionEventsBefore(beforeCursor int64, limit int, sessionName, projectDir string) ([]StoredAttentionEvent, error) {
	projectDir = CanonicalAttentionProject(projectDir)
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	query := `
		SELECT cursor, ts, COALESCE(session_name, ''), COALESCE(pane, ''),
			category, event_type, source, actionability, severity, COALESCE(reason_code, ''),
			summary, COALESCE(details, ''), COALESCE(next_actions, ''),
			COALESCE(dedup_key, ''), dedup_count, expires_at
		FROM attention_events
		WHERE (expires_at IS NULL OR expires_at >= datetime('now'))`
	var args []any
	if beforeCursor != 0 {
		query += " AND cursor < ?"
		args = append(args, beforeCursor)
	}
	if sessionName != "" {
		query += ` AND (session_name = ? OR (COALESCE(session_name, '') = '' AND ? <> ''
			AND CASE WHEN json_valid(details) THEN json_extract(details, '$.project_dir') ELSE '' END = ?))`
		args = append(args, sessionName, projectDir, projectDir)
	}
	rows, err := s.db.Query(query+" ORDER BY cursor DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("get recent attention events: %w", err)
	}
	defer rows.Close()

	var events []StoredAttentionEvent
	for rows.Next() {
		var event StoredAttentionEvent
		if err := rows.Scan(
			&event.Cursor, &event.Ts, &event.SessionName, &event.Pane,
			&event.Category, &event.EventType, &event.Source,
			&event.Actionability, &event.Severity, &event.ReasonCode, &event.Summary,
			&event.Details, &event.NextActions, &event.DedupKey,
			&event.DedupCount, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan recent attention event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// GetLatestAttentionEventByDedupKey returns the newest non-expired attention
// event matching dedupKey (or nil, nil when none exists).
func (s *Store) GetLatestAttentionEventByDedupKey(dedupKey string) (*StoredAttentionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var event StoredAttentionEvent
	err := s.db.QueryRow(`
		SELECT cursor, ts, COALESCE(session_name, ''), COALESCE(pane, ''),
			category, event_type, source, actionability, severity, COALESCE(reason_code, ''),
			summary, COALESCE(details, ''), COALESCE(next_actions, ''),
			COALESCE(dedup_key, ''), dedup_count, expires_at
		FROM attention_events
		WHERE dedup_key = ?
		  AND (expires_at IS NULL OR expires_at >= datetime('now'))
		ORDER BY cursor DESC
		LIMIT 1`, dedupKey).Scan(
		&event.Cursor, &event.Ts, &event.SessionName, &event.Pane,
		&event.Category, &event.EventType, &event.Source,
		&event.Actionability, &event.Severity, &event.ReasonCode, &event.Summary,
		&event.Details, &event.NextActions, &event.DedupKey,
		&event.DedupCount, &event.ExpiresAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get attention event by dedup key: %w", err)
	}
	return &event, nil
}

// GetEventsForIncident returns replayable attention events linked to the given incident.
func (s *Store) GetEventsForIncident(incidentID string, limit int) ([]StoredAttentionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	rows, err := s.db.Query(`
		SELECT ae.cursor, ae.ts, COALESCE(ae.session_name, ''), COALESCE(ae.pane, ''),
			ae.category, ae.event_type, ae.source, ae.actionability, ae.severity, COALESCE(ae.reason_code, ''),
			ae.summary, COALESCE(ae.details, ''), COALESCE(ae.next_actions, ''),
			COALESCE(ae.dedup_key, ''), ae.dedup_count, ae.expires_at
		FROM incident_events ie
		JOIN attention_events ae ON ae.cursor = ie.event_cursor
		WHERE ie.incident_id = ?
		  AND (ae.expires_at IS NULL OR ae.expires_at >= datetime('now'))
		ORDER BY ae.cursor ASC
		LIMIT ?`, incidentID, limit)
	if err != nil {
		return nil, fmt.Errorf("get events for incident: %w", err)
	}
	defer rows.Close()

	var events []StoredAttentionEvent
	for rows.Next() {
		var event StoredAttentionEvent
		if err := rows.Scan(
			&event.Cursor, &event.Ts, &event.SessionName, &event.Pane,
			&event.Category, &event.EventType, &event.Source,
			&event.Actionability, &event.Severity, &event.ReasonCode, &event.Summary,
			&event.Details, &event.NextActions, &event.DedupKey,
			&event.DedupCount, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan incident attention event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// GetAttentionEventsInTimeRange returns replayable attention events between the provided timestamps.
func (s *Store) GetAttentionEventsInTimeRange(start, end time.Time, limit int) ([]StoredAttentionEvent, error) {
	return s.getAttentionEventsInTimeRange(start, end, limit, 0, nil, false)
}

// GetAttentionEventsAsOfPage reads newest observations first, breaking time
// ties by cursor. head fences out concurrent inserts, including backdated ones.
// Subsequent pages start strictly before the last row of the previous page.
func (s *Store) GetAttentionEventsAsOfPage(start, end time.Time, limit int, head int64, before *StoredAttentionEvent) ([]StoredAttentionEvent, error) {
	return s.getAttentionEventsInTimeRange(start, end, limit, head, before, true)
}

func (s *Store) getAttentionEventsInTimeRange(start, end time.Time, limit int, head int64, before *StoredAttentionEvent, asOf bool) ([]StoredAttentionEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if end.Before(start) {
		return []StoredAttentionEvent{}, nil
	}
	if limit <= 0 {
		limit = 100
	}

	query := `
		SELECT cursor, ts, COALESCE(session_name, ''), COALESCE(pane, ''),
			category, event_type, source, actionability, severity, COALESCE(reason_code, ''),
			summary, COALESCE(details, ''), COALESCE(next_actions, ''),
			COALESCE(dedup_key, ''), dedup_count, expires_at
		FROM attention_events
		WHERE ts BETWEEN ? AND ?
		  AND (expires_at IS NULL OR expires_at >= datetime('now'))`
	args := []any{start.UTC(), end.UTC()}
	if asOf {
		query += ` AND cursor <= ?`
		args = append(args, head)
		if before != nil {
			query += ` AND (ts, cursor) < (?, ?)`
			args = append(args, before.Ts.UTC(), before.Cursor)
		}
		query += ` ORDER BY ts DESC, cursor DESC`
	} else {
		query += ` ORDER BY cursor ASC`
	}
	rows, err := s.db.Query(query+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("get events in time range: %w", err)
	}
	defer rows.Close()

	var events []StoredAttentionEvent
	for rows.Next() {
		var event StoredAttentionEvent
		if err := rows.Scan(
			&event.Cursor, &event.Ts, &event.SessionName, &event.Pane,
			&event.Category, &event.EventType, &event.Source,
			&event.Actionability, &event.Severity, &event.ReasonCode, &event.Summary,
			&event.Details, &event.NextActions, &event.DedupKey,
			&event.DedupCount, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan ranged attention event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// ItemKey identifies the durable operator state shared by occurrences of this event.
func (event StoredAttentionEvent) ItemKey() string {
	if key := strings.TrimSpace(event.DedupKey); key != "" {
		return "dedup:" + key
	}
	return fmt.Sprintf("cursor:%d", event.Cursor)
}

func nullableTimePtr(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	ts := value.Time.UTC()
	return &ts
}

func scanAttentionItemState(scanner interface {
	Scan(dest ...interface{}) error
}) (*AttentionItemState, error) {
	state := &AttentionItemState{}
	var (
		acknowledgedAt  sql.NullTime
		snoozedUntil    sql.NullTime
		dismissedAt     sql.NullTime
		pinnedAt        sql.NullTime
		mutedAt         sql.NullTime
		overrideExpires sql.NullTime
		createdAt       sql.NullTime
		updatedAt       sql.NullTime
		pinned          int
		muted           int
	)
	err := scanner.Scan(
		&state.ItemKey,
		&state.DedupKey,
		&state.State,
		&state.Fingerprint,
		&state.HandledThroughCursor,
		&acknowledgedAt,
		&state.AcknowledgedBy,
		&snoozedUntil,
		&dismissedAt,
		&state.DismissedBy,
		&pinned,
		&pinnedAt,
		&state.PinnedBy,
		&muted,
		&mutedAt,
		&state.MutedBy,
		&state.OverridePriority,
		&state.OverrideReason,
		&overrideExpires,
		&state.ResurfacingPolicy,
		&createdAt,
		&updatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state.AcknowledgedAt = nullableTimePtr(acknowledgedAt)
	state.SnoozedUntil = nullableTimePtr(snoozedUntil)
	state.DismissedAt = nullableTimePtr(dismissedAt)
	state.Pinned = pinned == 1
	state.PinnedAt = nullableTimePtr(pinnedAt)
	state.Muted = muted == 1
	state.MutedAt = nullableTimePtr(mutedAt)
	state.OverrideExpiresAt = nullableTimePtr(overrideExpires)
	if createdAt.Valid {
		state.CreatedAt = createdAt.Time.UTC()
	}
	if updatedAt.Valid {
		state.UpdatedAt = updatedAt.Time.UTC()
	}
	return state, nil
}

func normalizeAttentionItemStateDraft(item *AttentionItemState, now time.Time) error {
	if item == nil {
		return fmt.Errorf("attention item state is nil")
	}
	item.ItemKey = strings.TrimSpace(item.ItemKey)
	item.DedupKey = strings.TrimSpace(item.DedupKey)
	item.Fingerprint = strings.TrimSpace(item.Fingerprint)
	if item.ItemKey == "" {
		return fmt.Errorf("attention item key is required")
	}
	if item.State == "" {
		item.State = AttentionStateNew
	}
	if item.ResurfacingPolicy == "" {
		item.ResurfacingPolicy = "on_change"
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = now
	}
	item.UpdatedAt = now
	return nil
}

func upsertAttentionItemStateExec(exec sqlExecer, item *AttentionItemState, now time.Time) error {
	if err := normalizeAttentionItemStateDraft(item, now); err != nil {
		return err
	}

	_, err := exec.Exec(`
		INSERT INTO attention_item_states (
			item_key, dedup_key, state, fingerprint, handled_through_cursor, acknowledged_at, acknowledged_by,
			snoozed_until, dismissed_at, dismissed_by,
			pinned, pinned_at, pinned_by,
			muted, muted_at, muted_by,
			override_priority, override_reason, override_expires_at,
			resurfacing_policy, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_key) DO UPDATE SET
			dedup_key = excluded.dedup_key,
			state = excluded.state,
			fingerprint = excluded.fingerprint,
			handled_through_cursor = excluded.handled_through_cursor,
			acknowledged_at = excluded.acknowledged_at,
			acknowledged_by = excluded.acknowledged_by,
			snoozed_until = excluded.snoozed_until,
			dismissed_at = excluded.dismissed_at,
			dismissed_by = excluded.dismissed_by,
			pinned = excluded.pinned,
			pinned_at = excluded.pinned_at,
			pinned_by = excluded.pinned_by,
			muted = excluded.muted,
			muted_at = excluded.muted_at,
			muted_by = excluded.muted_by,
			override_priority = excluded.override_priority,
			override_reason = excluded.override_reason,
			override_expires_at = excluded.override_expires_at,
			resurfacing_policy = excluded.resurfacing_policy,
			updated_at = excluded.updated_at`,
		item.ItemKey, item.DedupKey, item.State, item.Fingerprint, item.HandledThroughCursor, item.AcknowledgedAt, item.AcknowledgedBy,
		item.SnoozedUntil, item.DismissedAt, item.DismissedBy,
		boolToInt(item.Pinned), item.PinnedAt, item.PinnedBy,
		boolToInt(item.Muted), item.MutedAt, item.MutedBy,
		item.OverridePriority, item.OverrideReason, item.OverrideExpiresAt,
		item.ResurfacingPolicy, item.CreatedAt, item.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("upsert attention item state %q: %w", item.ItemKey, err)
	}
	return nil
}

// ResolveAttentionItemKey returns the stable operator-state key for an attention cursor.
// Recurring items use their durable dedup key; one-off items fall back to a cursor key.
func (s *Store) ResolveAttentionItemKey(cursor int64) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var dedupKey string
	err := s.db.QueryRow(`SELECT COALESCE(dedup_key, '') FROM attention_events WHERE cursor = ?`, cursor).Scan(&dedupKey)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve attention item key for cursor %d: %w", cursor, err)
	}
	return (StoredAttentionEvent{DedupKey: dedupKey, Cursor: cursor}).ItemKey(), nil
}

// GetAttentionItemState returns durable operator state for a stable attention item key.
func (s *Store) GetAttentionItemState(itemKey string) (*AttentionItemState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return getAttentionItemState(s.db.QueryRow, itemKey)
}

// GetAttentionItemState reads the state protected by this write transaction.
func (tx *Tx) GetAttentionItemState(itemKey string) (*AttentionItemState, error) {
	return getAttentionItemState(tx.tx.QueryRow, itemKey)
}

func getAttentionItemState(queryRow func(string, ...any) *sql.Row, itemKey string) (*AttentionItemState, error) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return nil, nil
	}
	state, err := scanAttentionItemState(queryRow(`
		SELECT item_key, COALESCE(dedup_key, ''), state, COALESCE(fingerprint, ''), handled_through_cursor,
			acknowledged_at, COALESCE(acknowledged_by, ''),
			snoozed_until, dismissed_at, COALESCE(dismissed_by, ''),
			pinned, pinned_at, COALESCE(pinned_by, ''),
			muted, muted_at, COALESCE(muted_by, ''),
			COALESCE(override_priority, ''), COALESCE(override_reason, ''), override_expires_at,
			COALESCE(resurfacing_policy, ''), created_at, updated_at
		FROM attention_item_states
		WHERE item_key = ?`, itemKey))
	if err != nil {
		return nil, fmt.Errorf("get attention item state %q: %w", itemKey, err)
	}
	return state, nil
}

// GetAttentionItemStateByCursor resolves and returns the durable operator state for an attention cursor.
func (s *Store) GetAttentionItemStateByCursor(cursor int64) (*AttentionItemState, error) {
	itemKey, err := s.ResolveAttentionItemKey(cursor)
	if err != nil || itemKey == "" {
		return nil, err
	}
	return s.GetAttentionItemState(itemKey)
}

// GetAttentionItemStatesForCursors loads durable operator state for a batch of attention cursors.
func (s *Store) GetAttentionItemStatesForCursors(cursors []int64) (map[int64]AttentionItemState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(cursors) == 0 {
		return map[int64]AttentionItemState{}, nil
	}

	placeholders := make([]string, 0, len(cursors))
	args := make([]any, 0, len(cursors))
	for _, cursor := range cursors {
		placeholders = append(placeholders, "?")
		args = append(args, cursor)
	}

	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT e.cursor,
			s.item_key, COALESCE(s.dedup_key, ''), s.state, COALESCE(s.fingerprint, ''), s.handled_through_cursor,
			s.acknowledged_at, COALESCE(s.acknowledged_by, ''),
			s.snoozed_until, s.dismissed_at, COALESCE(s.dismissed_by, ''),
			s.pinned, s.pinned_at, COALESCE(s.pinned_by, ''),
			s.muted, s.muted_at, COALESCE(s.muted_by, ''),
			COALESCE(s.override_priority, ''), COALESCE(s.override_reason, ''), s.override_expires_at,
			COALESCE(s.resurfacing_policy, ''), s.created_at, s.updated_at
		FROM attention_events e
		JOIN attention_item_states s
			ON s.item_key = CASE
				WHEN COALESCE(e.dedup_key, '') <> '' THEN 'dedup:' || e.dedup_key
				ELSE 'cursor:' || CAST(e.cursor AS TEXT)
			END
		WHERE e.cursor IN (%s)`, strings.Join(placeholders, ",")), args...)
	if err != nil {
		return nil, fmt.Errorf("get attention item states for cursors: %w", err)
	}
	defer rows.Close()

	results := make(map[int64]AttentionItemState)
	for rows.Next() {
		var cursor int64
		var (
			acknowledgedAt  sql.NullTime
			snoozedUntil    sql.NullTime
			dismissedAt     sql.NullTime
			pinnedAt        sql.NullTime
			mutedAt         sql.NullTime
			overrideExpires sql.NullTime
			createdAt       sql.NullTime
			updatedAt       sql.NullTime
			pinned          int
			muted           int
			state           AttentionItemState
		)
		if err := rows.Scan(
			&cursor,
			&state.ItemKey,
			&state.DedupKey,
			&state.State,
			&state.Fingerprint,
			&state.HandledThroughCursor,
			&acknowledgedAt,
			&state.AcknowledgedBy,
			&snoozedUntil,
			&dismissedAt,
			&state.DismissedBy,
			&pinned,
			&pinnedAt,
			&state.PinnedBy,
			&muted,
			&mutedAt,
			&state.MutedBy,
			&state.OverridePriority,
			&state.OverrideReason,
			&overrideExpires,
			&state.ResurfacingPolicy,
			&createdAt,
			&updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan attention item state for cursor: %w", err)
		}
		state.AcknowledgedAt = nullableTimePtr(acknowledgedAt)
		state.SnoozedUntil = nullableTimePtr(snoozedUntil)
		state.DismissedAt = nullableTimePtr(dismissedAt)
		state.Pinned = pinned == 1
		state.PinnedAt = nullableTimePtr(pinnedAt)
		state.Muted = muted == 1
		state.MutedAt = nullableTimePtr(mutedAt)
		state.OverrideExpiresAt = nullableTimePtr(overrideExpires)
		if createdAt.Valid {
			state.CreatedAt = createdAt.Time.UTC()
		}
		if updatedAt.Valid {
			state.UpdatedAt = updatedAt.Time.UTC()
		}
		results[cursor] = state
	}
	return results, rows.Err()
}

// UpsertAttentionItemState creates or updates durable operator state for an attention item.
func (s *Store) UpsertAttentionItemState(item *AttentionItemState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return upsertAttentionItemStateExec(s.db, item, time.Now().UTC())
}

// UpsertAttentionItemState creates or updates durable operator state within an existing transaction.
func (tx *Tx) UpsertAttentionItemState(item *AttentionItemState) error {
	return upsertAttentionItemStateExec(tx.tx, item, time.Now().UTC())
}

// GetAttentionReplayWindow returns the currently replayable attention-event range.
func (s *Store) GetAttentionReplayWindow() (AttentionReplayWindow, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	window := AttentionReplayWindow{}
	var oldest, newest sql.NullInt64
	var lastEventAt sql.NullTime
	err := s.db.QueryRow(`
		SELECT
			(SELECT MIN(cursor) FROM attention_events WHERE expires_at IS NULL OR expires_at >= datetime('now')),
			MAX(COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'attention_events'), 0),
				COALESCE((SELECT MAX(cursor) FROM attention_events), 0)),
			(SELECT COUNT(*) FROM attention_events WHERE expires_at IS NULL OR expires_at >= datetime('now')),
			(SELECT ts FROM attention_events ORDER BY ts DESC LIMIT 1)`,
	).Scan(&oldest, &newest, &window.EventCount, &lastEventAt)
	if err != nil {
		return AttentionReplayWindow{}, fmt.Errorf("get attention replay window: %w", err)
	}
	if oldest.Valid {
		window.OldestCursor = oldest.Int64
	}
	if newest.Valid {
		window.NewestCursor = newest.Int64
	}
	if lastEventAt.Valid {
		ts := lastEventAt.Time.UTC()
		window.LastEventAt = &ts
	}
	return window, nil
}

// GetLatestEventCursor returns the most recent event cursor.
func (s *Store) GetLatestEventCursor() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cursor sql.NullInt64
	err := s.db.QueryRow("SELECT MAX(cursor) FROM attention_events").Scan(&cursor)
	if err != nil {
		return 0, fmt.Errorf("get latest cursor: %w", err)
	}
	if !cursor.Valid {
		return 0, nil
	}
	return cursor.Int64, nil
}

// GCExpiredEvents deletes events past their expiration time.
// Returns the number of events deleted.
func (s *Store) GCExpiredEvents() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`DELETE FROM attention_events WHERE expires_at < datetime('now')`)
	return rowsAffected(result, err, "gc expired events")
}

// =============================================================================
// Incident Operations
// =============================================================================

// CreateIncident inserts a new incident.
func (s *Store) CreateIncident(incident *Incident) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO incidents (
			id, title, fingerprint, family, category, status, severity, session_names, agent_ids,
			alert_count, event_count, first_event_cursor, last_event_cursor,
			started_at, last_event_at, acknowledged_at, acknowledged_by,
			resolved_at, resolved_by, muted_at, muted_by, muted_reason,
			root_cause, resolution, notes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		incident.ID, incident.Title, incident.Fingerprint, incident.Family, incident.Category, incident.Status, incident.Severity,
		incident.SessionNames, incident.AgentIDs, incident.AlertCount,
		incident.EventCount, incident.FirstEventCursor, incident.LastEventCursor,
		incident.StartedAt, incident.LastEventAt, incident.AcknowledgedAt,
		incident.AcknowledgedBy, incident.ResolvedAt, incident.ResolvedBy,
		incident.MutedAt, incident.MutedBy, incident.MutedReason,
		incident.RootCause, incident.Resolution, incident.Notes,
	)
	if err != nil {
		return fmt.Errorf("create incident: %w", err)
	}
	return nil
}

// CreateIncident inserts a new incident in an existing transaction.
func (tx *Tx) CreateIncident(incident *Incident) error {
	_, err := tx.tx.Exec(`
		INSERT INTO incidents (
			id, title, fingerprint, family, category, status, severity, session_names, agent_ids,
			alert_count, event_count, first_event_cursor, last_event_cursor,
			started_at, last_event_at, acknowledged_at, acknowledged_by,
			resolved_at, resolved_by, muted_at, muted_by, muted_reason,
			root_cause, resolution, notes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		incident.ID, incident.Title, incident.Fingerprint, incident.Family, incident.Category, incident.Status, incident.Severity,
		incident.SessionNames, incident.AgentIDs, incident.AlertCount,
		incident.EventCount, incident.FirstEventCursor, incident.LastEventCursor,
		incident.StartedAt, incident.LastEventAt, incident.AcknowledgedAt,
		incident.AcknowledgedBy, incident.ResolvedAt, incident.ResolvedBy,
		incident.MutedAt, incident.MutedBy, incident.MutedReason,
		incident.RootCause, incident.Resolution, incident.Notes,
	)
	if err != nil {
		return fmt.Errorf("create incident: %w", err)
	}
	return nil
}

// GetIncident retrieves an incident by ID.
func (s *Store) GetIncident(id string) (*Incident, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	incident, err := scanIncident(s.db.QueryRow(`
		SELECT `+incidentSelectColumns+`
		FROM incidents WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("get incident: %w", err)
	}
	return incident, nil
}

// ListOpenIncidents returns all non-resolved incidents.
func (s *Store) ListOpenIncidents() ([]Incident, error) {
	return s.ListIncidents(false, 0)
}

// ListIncidents returns incidents ordered by started_at DESC (tiebroken by id DESC).
// When includeResolved is false, resolved and muted incidents are excluded.
// When limit > 0, at most limit rows are returned.
func (s *Store) ListIncidents(includeResolved bool, limit int) ([]Incident, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `SELECT ` + incidentSelectColumns + ` FROM incidents`
	var args []any
	if !includeResolved {
		query += ` WHERE status NOT IN ('resolved', 'muted')`
	}
	query += ` ORDER BY started_at DESC, id DESC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list incidents: %w", err)
	}
	defer rows.Close()

	var incidents []Incident
	for rows.Next() {
		incident, err := scanIncident(rows)
		if err != nil {
			return nil, fmt.Errorf("scan incident: %w", err)
		}
		incidents = append(incidents, *incident)
	}
	return incidents, rows.Err()
}

// CreateOrUpdateIncident deduplicates durable incidents by stable fingerprint.
func (s *Store) CreateOrUpdateIncident(incident *Incident) (*Incident, error) {
	now := time.Now().UTC()
	draft := *incident
	if err := normalizeIncidentDraft(&draft, now); err != nil {
		return nil, err
	}
	if draft.AlertCount <= 0 {
		draft.AlertCount = 1
	}

	var out *Incident
	err := s.Transaction(func(tx *Tx) error {
		existing, err := queryOpenIncidentByFingerprint(tx.tx, draft.Fingerprint)
		if err != nil {
			return fmt.Errorf("lookup open incident by fingerprint: %w", err)
		}
		if existing != nil {
			draft.ID = existing.ID
			draft.Status = existing.Status
			if draft.Status == "" {
				draft.Status = IncidentStatusOpen
			}
			if err := updateIncidentOccurrence(tx.tx, existing.ID, &draft, false, now, ""); err != nil {
				return err
			}
			out, err = scanIncident(tx.tx.QueryRow(`
				SELECT `+incidentSelectColumns+`
				FROM incidents WHERE id = ?`, existing.ID))
			return err
		}

		reopenable, err := queryRecentResolvedIncidentByFingerprint(tx.tx, draft.Fingerprint, now.Add(-DefaultIncidentReopenWindow))
		if err != nil {
			return fmt.Errorf("lookup reopenable incident by fingerprint: %w", err)
		}
		if reopenable != nil {
			draft.ID = reopenable.ID
			draft.Status = IncidentStatusOpen
			reopenReason := fmt.Sprintf("reopened by fingerprint recurrence at %s", now.Format(time.RFC3339))
			if err := updateIncidentOccurrence(tx.tx, reopenable.ID, &draft, true, now, reopenReason); err != nil {
				return err
			}
			out, err = scanIncident(tx.tx.QueryRow(`
				SELECT `+incidentSelectColumns+`
				FROM incidents WHERE id = ?`, reopenable.ID))
			return err
		}

		if err := tx.CreateIncident(&draft); err != nil {
			return err
		}
		out = &draft
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("create or update incident: %w", err)
	}
	return out, nil
}

// ResolveIncidentsForClearedAlerts applies explicit source recoveries atomically.
// The occurrence time and promotion provenance are checked in the UPDATE so a
// delayed poll cannot resolve a newer occurrence, a muted incident, or a manual one.
func (s *Store) ResolveIncidentsForClearedAlerts(cleared map[string]time.Time) error {
	if len(cleared) == 0 {
		return nil
	}
	return s.Transaction(func(tx *Tx) error {
		for id, at := range cleared {
			if id == "" || at.IsZero() {
				continue
			}
			prefix := "Promoted from alert " + id + ": "
			_, err := tx.tx.Exec(`UPDATE incidents
				SET status = 'resolved', resolved_at = ?, resolved_by = 'system', resolution = ?
				WHERE status NOT IN ('resolved', 'muted') AND fingerprint <> ''
				AND substr(notes, 1, length(?)) = ? AND last_event_at <= ?`,
				at.UTC(), "auto-resolved: source alert "+id+" cleared", prefix, prefix, at.UTC())
			if err != nil {
				return fmt.Errorf("resolve incidents for cleared alert %q: %w", id, err)
			}
		}
		return nil
	})
}

// UpdateIncidentStatus updates an incident's status and related fields.
func (s *Store) UpdateIncidentStatus(id string, status IncidentStatus, by string, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	var err error

	switch status {
	case IncidentStatusInvestigating:
		_, err = s.db.Exec(`UPDATE incidents SET status = ?, acknowledged_at = ?, acknowledged_by = ? WHERE id = ?`,
			status, now, by, id)
	case IncidentStatusResolved:
		_, err = s.db.Exec(`UPDATE incidents SET status = ?, resolved_at = ?, resolved_by = ?, resolution = ? WHERE id = ?`,
			status, now, by, reason, id)
	case IncidentStatusMuted:
		_, err = s.db.Exec(`UPDATE incidents SET status = ?, muted_at = ?, muted_by = ?, muted_reason = ? WHERE id = ?`,
			status, now, by, reason, id)
	default:
		_, err = s.db.Exec(`UPDATE incidents SET status = ? WHERE id = ?`, status, id)
	}

	if err != nil {
		return fmt.Errorf("update incident status: %w", err)
	}
	return nil
}

// GCResolvedIncidents prunes resolved or muted incidents beyond the bounded retention window.
func (s *Store) GCResolvedIncidents(retention time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if retention <= 0 {
		retention = DefaultResolvedIncidentRetention
	}
	cutoff := time.Now().UTC().Add(-retention)
	return execRowsAffected(
		s.db,
		`DELETE FROM incidents
		WHERE status IN ('resolved', 'muted')
			AND datetime(COALESCE(resolved_at, muted_at)) < datetime(?)`,
		"gc resolved incidents",
		cutoff,
	)
}

// LinkEventToIncident associates an attention event with an incident.
func (s *Store) LinkEventToIncident(incidentID string, eventCursor int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Insert link
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO incident_events (incident_id, event_cursor)
		VALUES (?, ?)`, incidentID, eventCursor)
	if err != nil {
		return fmt.Errorf("link event to incident: %w", err)
	}

	// Update incident counters
	_, err = s.db.Exec(`
		UPDATE incidents SET
			event_count = (SELECT COUNT(*) FROM incident_events WHERE incident_id = ?),
			first_event_cursor = COALESCE(first_event_cursor, ?),
			last_event_cursor = CASE
				WHEN COALESCE(?, -1) > COALESCE(last_event_cursor, -1) THEN ?
				ELSE last_event_cursor
			END,
			last_event_at = datetime('now')
		WHERE id = ?`, incidentID, eventCursor, eventCursor, eventCursor, incidentID)
	if err != nil {
		return fmt.Errorf("update incident counters: %w", err)
	}
	return nil
}

// =============================================================================
// Watermark Operations
// =============================================================================

// GetWatermark retrieves a watermark by type and scope.
func (s *Store) GetWatermark(watermarkType, scope string) (*OutputWatermark, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	wm := &OutputWatermark{}
	err := s.db.QueryRow(`
		SELECT watermark_type, scope, last_cursor, last_ts,
			baseline_cursor, baseline_ts, COALESCE(baseline_hash, ''),
			COALESCE(consumer, ''), created_at, updated_at
		FROM output_watermarks WHERE watermark_type = ? AND scope = ?`,
		watermarkType, scope,
	).Scan(
		&wm.WatermarkType, &wm.Scope, &wm.LastCursor, &wm.LastTs,
		&wm.BaselineCursor, &wm.BaselineTs, &wm.BaselineHash,
		&wm.Consumer, &wm.CreatedAt, &wm.UpdatedAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get watermark: %w", err)
	}
	return wm, nil
}

// SetWatermark inserts or updates a watermark.
func (s *Store) SetWatermark(wm *OutputWatermark) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO output_watermarks (
			watermark_type, scope, last_cursor, last_ts,
			baseline_cursor, baseline_ts, baseline_hash, consumer, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(watermark_type, scope) DO UPDATE SET
			last_cursor = excluded.last_cursor,
			last_ts = excluded.last_ts,
			baseline_cursor = excluded.baseline_cursor,
			baseline_ts = excluded.baseline_ts,
			baseline_hash = excluded.baseline_hash,
			consumer = excluded.consumer,
			updated_at = excluded.updated_at`,
		wm.WatermarkType, wm.Scope, wm.LastCursor, wm.LastTs,
		wm.BaselineCursor, wm.BaselineTs, wm.BaselineHash,
		wm.Consumer, wm.CreatedAt, wm.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("set watermark: %w", err)
	}
	return nil
}

// ClaimWatermark advances a watermark only while its stored last_ts still
// matches expected, and reports whether the claim succeeded.
//
// It exists for watermarks that gate an ACTION rather than merely record
// progress. Those callers read the watermark, decide, and write it back — and
// between the read and the write they do real work (a subprocess, a network
// round trip), so two processes can both read "not recently done", both pass
// their gates, and both act. A plain SetWatermark cannot detect that; this can,
// by refusing the second write.
//
// expected is the last_ts the caller read, or nil when it read no row (or a row
// with no timestamp). A false return means another writer claimed the slot
// first and the caller must not perform the action.
func (s *Store) ClaimWatermark(wm *OutputWatermark, expected *time.Time) (bool, error) {
	if wm == nil {
		return false, fmt.Errorf("claim watermark requires a watermark")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		result sql.Result
		err    error
	)
	if expected == nil {
		// Nothing was there to gate on: only an insert is correct, because a
		// row appearing now means a concurrent claimant created it.
		result, err = s.db.Exec(`
			INSERT INTO output_watermarks (
				watermark_type, scope, last_cursor, last_ts,
				baseline_cursor, baseline_ts, baseline_hash, consumer, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(watermark_type, scope) DO NOTHING`,
			wm.WatermarkType, wm.Scope, wm.LastCursor, wm.LastTs,
			wm.BaselineCursor, wm.BaselineTs, wm.BaselineHash,
			wm.Consumer, wm.CreatedAt, wm.UpdatedAt,
		)
	} else {
		result, err = s.db.Exec(`
			INSERT INTO output_watermarks (
				watermark_type, scope, last_cursor, last_ts,
				baseline_cursor, baseline_ts, baseline_hash, consumer, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(watermark_type, scope) DO UPDATE SET
				last_cursor = excluded.last_cursor,
				last_ts = excluded.last_ts,
				baseline_cursor = excluded.baseline_cursor,
				baseline_ts = excluded.baseline_ts,
				baseline_hash = excluded.baseline_hash,
				consumer = excluded.consumer,
				updated_at = excluded.updated_at
			WHERE output_watermarks.last_ts = ?`,
			wm.WatermarkType, wm.Scope, wm.LastCursor, wm.LastTs,
			wm.BaselineCursor, wm.BaselineTs, wm.BaselineHash,
			wm.Consumer, wm.CreatedAt, wm.UpdatedAt,
			*expected,
		)
	}
	if err != nil {
		return false, fmt.Errorf("claim watermark: %w", err)
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim watermark: %w", err)
	}
	return affected > 0, nil
}

// =============================================================================
// Audit Operations
// =============================================================================

func defaultAuditExpiry(class RetentionClass, now time.Time) *time.Time {
	var expires time.Time
	switch class {
	case RetentionClassStandard, "":
		expires = now.Add(7 * 24 * time.Hour)
	case RetentionClassExtended:
		expires = now.Add(30 * 24 * time.Hour)
	case RetentionClassPermanent:
		return nil
	default:
		expires = now.Add(7 * 24 * time.Hour)
	}
	return &expires
}

func nullableString(value string) interface{} {
	if value == "" {
		return nil
	}
	return value
}

func mergeKnownOrigins(existingJSON, origin string) string {
	if existingJSON == "" && origin == "" {
		return ""
	}

	seen := make(map[string]struct{})
	if existingJSON != "" {
		var existing []string
		if err := DecodeJSON(existingJSON, &existing); err == nil {
			for _, candidate := range existing {
				if candidate == "" {
					continue
				}
				seen[candidate] = struct{}{}
			}
		}
	}
	if origin != "" {
		seen[origin] = struct{}{}
	}
	if len(seen) == 0 {
		return ""
	}

	origins := make([]string, 0, len(seen))
	for candidate := range seen {
		origins = append(origins, candidate)
	}
	sort.Strings(origins)
	return EncodeJSON(origins)
}

func upsertAuditActorTx(tx *sql.Tx, event *AuditEvent, now time.Time) error {
	var existingOrigins string
	err := tx.QueryRow(`
		SELECT COALESCE(known_origins, '')
		FROM audit_actors
		WHERE actor_type = ? AND actor_id = ?`,
		event.ActorType, event.ActorID,
	).Scan(&existingOrigins)

	mergedOrigins := mergeKnownOrigins(existingOrigins, event.ActorOrigin)

	switch {
	case err == sql.ErrNoRows:
		_, err = tx.Exec(`
			INSERT INTO audit_actors (
				actor_type, actor_id, first_seen_at, last_seen_at, event_count, known_origins
			) VALUES (?, ?, ?, ?, ?, ?)`,
			event.ActorType, event.ActorID, now, now, 1, nullableString(mergedOrigins),
		)
	case err != nil:
		return fmt.Errorf("get audit actor: %w", err)
	default:
		_, err = tx.Exec(`
			UPDATE audit_actors
			SET last_seen_at = ?, event_count = event_count + 1, known_origins = ?
			WHERE actor_type = ? AND actor_id = ?`,
			now, nullableString(mergedOrigins), event.ActorType, event.ActorID,
		)
	}
	if err != nil {
		return fmt.Errorf("upsert audit actor: %w", err)
	}
	return nil
}

func recordAuditEventTx(tx *sql.Tx, event *AuditEvent, now time.Time) (int64, error) {
	result, err := tx.Exec(`
		INSERT INTO audit_events (
			ts, actor_type, actor_id, actor_origin, request_id, correlation_id,
			category, event_type, severity, entity_type, entity_id,
			previous_state, new_state, change_summary, reason, evidence,
			disclosure_state, retention_class, expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.Ts, event.ActorType, event.ActorID, event.ActorOrigin,
		event.RequestID, event.CorrelationID, event.Category, event.EventType,
		event.Severity, event.EntityType, event.EntityID, event.PreviousState,
		event.NewState, event.ChangeSummary, event.Reason, event.Evidence,
		event.DisclosureState, event.RetentionClass, event.ExpiresAt,
	)
	if err != nil {
		return 0, fmt.Errorf("record audit event: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get audit event id: %w", err)
	}
	if err := upsertAuditActorTx(tx, event, now); err != nil {
		return 0, err
	}
	return id, nil
}

// RecordAuditEvent inserts an audit event and returns its ID.
func (s *Store) RecordAuditEvent(event *AuditEvent) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if event.Ts.IsZero() {
		event.Ts = now
	}
	if event.RetentionClass == "" {
		event.RetentionClass = RetentionClassStandard
	}
	if event.ExpiresAt == nil {
		event.ExpiresAt = defaultAuditExpiry(event.RetentionClass, now)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin audit event transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	id, err := recordAuditEventTx(tx, event, now)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit audit event transaction: %w", err)
	}
	committed = true

	return id, nil
}

// RecordAuditEvent inserts an audit event within an existing transaction.
func (tx *Tx) RecordAuditEvent(event *AuditEvent) (int64, error) {
	now := time.Now().UTC()
	if event.Ts.IsZero() {
		event.Ts = now
	}
	if event.RetentionClass == "" {
		event.RetentionClass = RetentionClassStandard
	}
	if event.ExpiresAt == nil {
		event.ExpiresAt = defaultAuditExpiry(event.RetentionClass, now)
	}
	return recordAuditEventTx(tx.tx, event, now)
}

// UpsertAuditActor records display metadata for a known actor.
func (s *Store) UpsertAuditActor(actor *AuditActor) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if actor == nil {
		return fmt.Errorf("upsert audit actor: nil actor")
	}
	if actor.FirstSeenAt.IsZero() {
		actor.FirstSeenAt = time.Now().UTC()
	}
	if actor.LastSeenAt.IsZero() {
		actor.LastSeenAt = actor.FirstSeenAt
	}

	_, err := s.db.Exec(`
		INSERT INTO audit_actors (
			actor_type, actor_id, display_name, description,
			first_seen_at, last_seen_at, event_count, known_origins
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(actor_type, actor_id) DO UPDATE SET
			display_name = COALESCE(NULLIF(excluded.display_name, ''), audit_actors.display_name),
			description = COALESCE(NULLIF(excluded.description, ''), audit_actors.description),
			first_seen_at = MIN(audit_actors.first_seen_at, excluded.first_seen_at),
			last_seen_at = MAX(audit_actors.last_seen_at, excluded.last_seen_at),
			event_count = MAX(audit_actors.event_count, excluded.event_count),
			known_origins = COALESCE(NULLIF(excluded.known_origins, ''), audit_actors.known_origins)`,
		actor.ActorType, actor.ActorID, nullableString(actor.DisplayName), nullableString(actor.Description),
		actor.FirstSeenAt, actor.LastSeenAt, actor.EventCount, nullableString(actor.KnownOrigins),
	)
	if err != nil {
		return fmt.Errorf("upsert audit actor: %w", err)
	}
	return nil
}

// GetAuditActor retrieves actor metadata by actor identity.
func (s *Store) GetAuditActor(actorType, actorID string) (*AuditActor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	actor := &AuditActor{}
	err := s.db.QueryRow(`
		SELECT actor_type, actor_id, COALESCE(display_name, ''), COALESCE(description, ''),
			first_seen_at, last_seen_at, event_count, COALESCE(known_origins, '')
		FROM audit_actors
		WHERE actor_type = ? AND actor_id = ?`, actorType, actorID,
	).Scan(
		&actor.ActorType, &actor.ActorID, &actor.DisplayName, &actor.Description,
		&actor.FirstSeenAt, &actor.LastSeenAt, &actor.EventCount, &actor.KnownOrigins,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get audit actor: %w", err)
	}
	return actor, nil
}

// GetActorActivity returns audit events for a specific actor since the cutoff.
func (s *Store) GetActorActivity(actorType, actorID string, since time.Time) ([]AuditEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if since.IsZero() {
		since = time.Unix(0, 0).UTC()
	}

	rows, err := s.db.Query(`
		SELECT id, ts, actor_type, COALESCE(actor_id, ''), COALESCE(actor_origin, ''),
			COALESCE(request_id, ''), COALESCE(correlation_id, ''),
			category, event_type, severity, entity_type, entity_id,
			COALESCE(previous_state, ''), COALESCE(new_state, ''), change_summary,
			COALESCE(reason, ''), COALESCE(evidence, ''), COALESCE(disclosure_state, ''),
			retention_class, expires_at
		FROM audit_events
		WHERE actor_type = ? AND actor_id = ? AND ts >= ?
		ORDER BY ts DESC, id DESC`, actorType, actorID, since)
	if err != nil {
		return nil, fmt.Errorf("get actor activity: %w", err)
	}
	defer rows.Close()

	var events []AuditEvent
	for rows.Next() {
		var event AuditEvent
		if err := rows.Scan(
			&event.ID, &event.Ts, &event.ActorType, &event.ActorID, &event.ActorOrigin,
			&event.RequestID, &event.CorrelationID, &event.Category, &event.EventType,
			&event.Severity, &event.EntityType, &event.EntityID, &event.PreviousState,
			&event.NewState, &event.ChangeSummary, &event.Reason, &event.Evidence,
			&event.DisclosureState, &event.RetentionClass, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan actor activity: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// GetAuditHistory returns audit events for an entity.
func (s *Store) GetAuditHistory(entityType, entityID string, limit int) ([]AuditEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT id, ts, actor_type, COALESCE(actor_id, ''), COALESCE(actor_origin, ''),
			COALESCE(request_id, ''), COALESCE(correlation_id, ''),
			category, event_type, severity, entity_type, entity_id,
			COALESCE(previous_state, ''), COALESCE(new_state, ''), change_summary,
			COALESCE(reason, ''), COALESCE(evidence, ''), COALESCE(disclosure_state, ''),
			retention_class, expires_at
		FROM audit_events
		WHERE entity_type = ? AND entity_id = ?
		ORDER BY ts DESC
		LIMIT ?`, entityType, entityID, limit)
	if err != nil {
		return nil, fmt.Errorf("get audit history: %w", err)
	}
	defer rows.Close()

	var events []AuditEvent
	for rows.Next() {
		var event AuditEvent
		if err := rows.Scan(
			&event.ID, &event.Ts, &event.ActorType, &event.ActorID, &event.ActorOrigin,
			&event.RequestID, &event.CorrelationID, &event.Category, &event.EventType,
			&event.Severity, &event.EntityType, &event.EntityID, &event.PreviousState,
			&event.NewState, &event.ChangeSummary, &event.Reason, &event.Evidence,
			&event.DisclosureState, &event.RetentionClass, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// RecordAuditDecision inserts a compact decision-history record.
func recordAuditDecisionExec(exec sqlExecer, decision *AuditDecision) (int64, error) {
	if decision == nil {
		return 0, fmt.Errorf("record audit decision: nil decision")
	}
	if decision.DecisionAt.IsZero() {
		decision.DecisionAt = time.Now().UTC()
	}

	var evidenceJSON any
	if decision.Evidence != nil {
		if decision.Evidence.SchemaVersion == "" {
			decision.Evidence.SchemaVersion = "evidence_ledger.v1"
		}
		encoded, marshalErr := json.Marshal(decision.Evidence)
		if marshalErr != nil {
			return 0, fmt.Errorf("marshal decision evidence ledger: %w", marshalErr)
		}
		evidenceJSON = string(encoded)
	}

	result, err := exec.Exec(`
		INSERT INTO audit_decision_log (
			decision_type, decision_at, actor_type, actor_id,
			entity_type, entity_id, reason, evidence_json, expires_at, audit_event_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		decision.DecisionType, decision.DecisionAt, decision.ActorType, nullableString(decision.ActorID),
		decision.EntityType, decision.EntityID, nullableString(decision.Reason), evidenceJSON, decision.ExpiresAt, decision.AuditEventID,
	)
	if err != nil {
		return 0, fmt.Errorf("record audit decision: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get audit decision id: %w", err)
	}
	return id, nil
}

// RecordAuditDecision inserts a compact decision-history record.
func (s *Store) RecordAuditDecision(decision *AuditDecision) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return recordAuditDecisionExec(s.db, decision)
}

// RecordAuditDecision inserts a compact decision-history record within an existing transaction.
func (tx *Tx) RecordAuditDecision(decision *AuditDecision) (int64, error) {
	return recordAuditDecisionExec(tx.tx, decision)
}

// GetDecisionHistory returns compact decision history filtered optionally by entityType and/or entityID.
func (s *Store) GetDecisionHistory(entityType, entityID string, limit int) ([]AuditDecision, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	} else if limit > DefaultMaxAuditDecisionRows {
		limit = DefaultMaxAuditDecisionRows
	}

	entityType = strings.TrimSpace(entityType)
	entityID = strings.TrimSpace(entityID)

	query := `
		SELECT id, decision_type, decision_at, actor_type, COALESCE(actor_id, ''),
			entity_type, entity_id, COALESCE(reason, ''), COALESCE(evidence_json, ''), expires_at, audit_event_id
		FROM audit_decision_log`
	var clauses []string
	var args []any
	if entityType != "" {
		clauses = append(clauses, "entity_type = ?")
		args = append(args, entityType)
	}
	if entityID != "" {
		clauses = append(clauses, "entity_id = ?")
		args = append(args, entityID)
	}
	if len(clauses) > 0 {
		query += "\n\t\tWHERE " + strings.Join(clauses, " AND ")
	}
	query += "\n\t\tORDER BY decision_at DESC, id DESC\n\t\tLIMIT ?"
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("get decision history: %w", err)
	}
	defer rows.Close()

	decisions := make([]AuditDecision, 0)
	for rows.Next() {
		var decision AuditDecision
		var evidenceRaw string
		var auditEventID sql.NullInt64
		if err := rows.Scan(
			&decision.ID, &decision.DecisionType, &decision.DecisionAt, &decision.ActorType,
			&decision.ActorID, &decision.EntityType, &decision.EntityID, &decision.Reason,
			&evidenceRaw, &decision.ExpiresAt, &auditEventID,
		); err != nil {
			return nil, fmt.Errorf("scan audit decision: %w", err)
		}
		if evidenceRaw != "" {
			var ledger EvidenceLedger
			if err := json.Unmarshal([]byte(evidenceRaw), &ledger); err == nil {
				decision.Evidence = &ledger
			}
		}
		if auditEventID.Valid {
			decision.AuditEventID = &auditEventID.Int64
		}
		decisions = append(decisions, decision)
	}
	return decisions, rows.Err()
}

// GetRequestTrace returns all audit events for a request ID.
func (s *Store) GetRequestTrace(requestID string) ([]AuditEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT id, ts, actor_type, COALESCE(actor_id, ''), COALESCE(actor_origin, ''),
			COALESCE(request_id, ''), COALESCE(correlation_id, ''),
			category, event_type, severity, entity_type, entity_id,
			COALESCE(previous_state, ''), COALESCE(new_state, ''), change_summary,
			COALESCE(reason, ''), COALESCE(evidence, ''), COALESCE(disclosure_state, ''),
			retention_class, expires_at
		FROM audit_events
		WHERE request_id = ?
		ORDER BY ts ASC`, requestID)
	if err != nil {
		return nil, fmt.Errorf("get request trace: %w", err)
	}
	defer rows.Close()

	var events []AuditEvent
	for rows.Next() {
		var event AuditEvent
		if err := rows.Scan(
			&event.ID, &event.Ts, &event.ActorType, &event.ActorID, &event.ActorOrigin,
			&event.RequestID, &event.CorrelationID, &event.Category, &event.EventType,
			&event.Severity, &event.EntityType, &event.EntityID, &event.PreviousState,
			&event.NewState, &event.ChangeSummary, &event.Reason, &event.Evidence,
			&event.DisclosureState, &event.RetentionClass, &event.ExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// GCExpiredAuditEvents deletes expired audit events.
func (s *Store) GCExpiredAuditEvents() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		DELETE FROM audit_events
		WHERE retention_class != 'permanent' AND expires_at < datetime('now')`)
	return rowsAffected(result, err, "gc expired audit events")
}

// GCExpiredAuditDecisions deletes expired decision-history entries.
func (s *Store) GCExpiredAuditDecisions() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		DELETE FROM audit_decision_log
		WHERE expires_at IS NOT NULL AND expires_at < datetime('now')`)
	return rowsAffected(result, err, "gc expired audit decisions")
}

// CompactAuditDecisionLog keeps only the most recent maxRows decisions.
func (s *Store) CompactAuditDecisionLog(maxRows int) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if maxRows <= 0 {
		return 0, nil
	}

	result, err := s.db.Exec(`
		DELETE FROM audit_decision_log
		WHERE id NOT IN (
			SELECT id
			FROM audit_decision_log
			ORDER BY decision_at DESC, id DESC
			LIMIT ?
		)`, maxRows)
	return rowsAffected(result, err, "compact audit decision log")
}

// =============================================================================
// Projection Cleanup
// =============================================================================

// ClearStaleProjections removes projections past their staleness threshold.
func (s *Store) ClearStaleProjections(olderThan time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().UTC().Add(-olderThan)

	tables := []string{
		"runtime_sessions",
		"runtime_agents",
		"runtime_work",
		"runtime_coordination",
		"runtime_handoff",
		"runtime_quota",
	}

	for _, table := range tables {
		if !isValidTableName(table) {
			return fmt.Errorf("invalid table name: %s", table)
		}
		_, err := s.db.Exec(
			fmt.Sprintf("DELETE FROM %s WHERE stale_after < ?", table),
			cutoff,
		)
		if err != nil {
			return fmt.Errorf("clear stale %s: %w", table, err)
		}
	}
	return nil
}

// isValidTableName checks that a table name contains only alphanumeric
// characters and underscores. This is a defense-in-depth measure even though
// the table names originate from a hardcoded list.
func isValidTableName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// =============================================================================
// Helper: JSON Encoding for Details
// =============================================================================

// EncodeJSON marshals a value to JSON string, or returns empty string on error.
func EncodeJSON(v interface{}) string {
	if v == nil {
		return ""
	}
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(data)
}

// DecodeJSON unmarshals a JSON string into the provided pointer.
func DecodeJSON(data string, v interface{}) error {
	if data == "" {
		return nil
	}
	return json.Unmarshal([]byte(data), v)
}

// =============================================================================
// Send Operations (idempotent robot actuations: send #245, interrupt)
// =============================================================================

// ErrSendOperationClaimLost means the caller no longer owns an operation in
// the required phase. It must not actuate panes, discard another claim, or
// report a receipt as saved after receiving this error.
var ErrSendOperationClaimLost = errors.New("send operation claim is no longer owned in the required phase")

const sendOperationSelectColumns = `
	operation_id, session_name, kind, binding_hash, payload_sha256,
	payload_bytes, status, COALESCE(outcome_json, ''), created_at, completed_at,
	claim_token, dispatch_started_at, targets_json`

type sendOperationScanner interface {
	Scan(dest ...interface{}) error
}

func scanSendOperation(scanner sendOperationScanner) (*SendOperation, error) {
	op := &SendOperation{}
	var targetsJSON string
	err := scanner.Scan(
		&op.OperationID, &op.SessionName, &op.Kind, &op.BindingHash, &op.PayloadSHA256,
		&op.PayloadBytes, &op.Status, &op.OutcomeJSON, &op.CreatedAt, &op.CompletedAt,
		&op.ClaimToken, &op.DispatchStartedAt, &targetsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(targetsJSON), &op.Targets); err != nil {
		return nil, fmt.Errorf("decode send operation targets: %w", err)
	}
	if op.Targets == nil {
		op.Targets = []string{}
	}
	return op, nil
}

func newSendOperationClaimToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("generate send operation claim token: %w", err)
	}
	return fmt.Sprintf("%x", token), nil
}

func sendOperationTargetsJSON(targets []string) (string, error) {
	if targets == nil {
		targets = []string{}
	}
	data, err := json.Marshal(targets)
	if err != nil {
		return "", fmt.Errorf("encode send operation targets: %w", err)
	}
	return string(data), nil
}

// ClaimSendOperation atomically claims a (session, operation ID) pair for
// execution. INSERT ... ON CONFLICT makes the claim race-safe across
// processes: exactly one caller creates the row (claimed=true) and every
// other caller observes the existing row, whose kind and binding it must
// validate before deciding between replay and conflict. An empty Kind claims
// as OperationKindSend. RETURNING captures the winning claim itself instead
// of a later row that another process may have changed or replaced.
func (s *Store) ClaimSendOperation(op *SendOperation) (existing *SendOperation, claimed bool, err error) {
	if op == nil || op.OperationID == "" {
		return nil, false, fmt.Errorf("claim send operation: operation ID is required")
	}
	if op.SessionName == "" {
		return nil, false, fmt.Errorf("claim send operation: session name is required")
	}
	kind := op.Kind
	if kind == "" {
		kind = OperationKindSend
	}
	claimToken, err := newSendOperationClaimToken()
	if err != nil {
		return nil, false, err
	}
	targetsJSON, err := sendOperationTargetsJSON(op.Targets)
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	createdAt := op.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	stored, err := scanSendOperation(s.db.QueryRow(`
		INSERT INTO send_operations (
			operation_id, session_name, kind, binding_hash, payload_sha256,
			payload_bytes, status, outcome_json, created_at, claim_token, targets_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)
		ON CONFLICT (operation_id, session_name) DO NOTHING
		RETURNING `+sendOperationSelectColumns,
		op.OperationID, op.SessionName, kind, op.BindingHash, op.PayloadSHA256,
		op.PayloadBytes, SendOperationInProgress, createdAt, claimToken, targetsJSON,
	))
	if err != nil {
		return nil, false, fmt.Errorf("claim send operation: %w", err)
	}
	if stored != nil {
		return stored, true, nil
	}

	// No row was inserted, so this is an observation, never execution
	// authority. A subsequent takeover must compare its token atomically.
	stored, err = s.getSendOperationLocked(op.OperationID, op.SessionName)
	if err != nil {
		return nil, false, err
	}
	if stored == nil {
		return nil, false, fmt.Errorf("claim send operation: row vanished after claim")
	}
	return stored, false, nil
}

// TakeOverStaleSendOperation reclaims only an observed, stale attempt that
// has not crossed the durable dispatch boundary. Age alone never proves
// that no input was delivered. A fresh token fences the previous claimant;
// the atomic returned row is the successor's authority. Nil means no claim
// matched, including when another contender already won.
func (s *Store) TakeOverStaleSendOperation(operationID, sessionName, bindingHash, expectedClaimToken string, staleBefore time.Time) (*SendOperation, error) {
	if operationID == "" || sessionName == "" || expectedClaimToken == "" {
		return nil, fmt.Errorf("take over send operation: operation ID, session, and observed claim token are required")
	}
	claimToken, err := newSendOperationClaimToken()
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := scanSendOperation(s.db.QueryRow(`
		UPDATE send_operations
		SET created_at = ?, claim_token = ?
		WHERE operation_id = ? AND session_name = ? AND binding_hash = ?
			AND claim_token = ? AND status = ? AND created_at < ?
			AND dispatch_started_at IS NULL
		RETURNING `+sendOperationSelectColumns,
		time.Now().UTC(), claimToken, operationID, sessionName, bindingHash,
		expectedClaimToken, SendOperationInProgress, staleBefore.UTC(),
	))
	if err != nil {
		return nil, fmt.Errorf("take over send operation: %w", err)
	}
	return stored, nil
}

// StartSendOperation freezes the exact prepared payload digest and targets
// and records the dispatch boundary before the caller mutates any pane.
// An attempt may start only once. Any later retry must reconcile the durable
// result instead of repeating a possibly delivered actuation.
func (s *Store) StartSendOperation(op *SendOperation) (*SendOperation, error) {
	if op == nil || op.OperationID == "" || op.SessionName == "" || op.ClaimToken == "" {
		return nil, fmt.Errorf("start send operation: operation ID, session, and claim token are required")
	}
	targetsJSON, err := sendOperationTargetsJSON(op.Targets)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stored, err := scanSendOperation(s.db.QueryRow(`
		UPDATE send_operations
		SET dispatch_started_at = ?, payload_sha256 = ?, payload_bytes = ?, targets_json = ?
		WHERE operation_id = ? AND session_name = ? AND claim_token = ?
			AND status = ? AND dispatch_started_at IS NULL
		RETURNING `+sendOperationSelectColumns,
		time.Now().UTC(), op.PayloadSHA256, op.PayloadBytes, targetsJSON,
		op.OperationID, op.SessionName, op.ClaimToken, SendOperationInProgress,
	))
	if err != nil {
		return nil, fmt.Errorf("start send operation: %w", err)
	}
	if stored == nil {
		return nil, fmt.Errorf("start send operation: %w", ErrSendOperationClaimLost)
	}
	return stored, nil
}

// ReleaseSendOperation relinquishes the caller's unstarted claim after a
// preflight failure, leaving the ID retryable. Started claims and receipts
// must remain durable; an old claimant cannot release a successor's row.
func (s *Store) ReleaseSendOperation(operationID, sessionName, claimToken string) error {
	if operationID == "" || sessionName == "" || claimToken == "" {
		return fmt.Errorf("release send operation: operation ID, session, and claim token are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	affected, err := execRowsAffected(s.db, `
		DELETE FROM send_operations
		WHERE operation_id = ? AND session_name = ? AND claim_token = ?
			AND status = ? AND dispatch_started_at IS NULL`,
		"release send operation", operationID, sessionName, claimToken, SendOperationInProgress,
	)
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("release send operation: %w", ErrSendOperationClaimLost)
	}
	return nil
}

// CompleteSendOperation records the outcome of a claimed operation. The
// outcome JSON is the durable receipt returned verbatim on replays and by
// receipt queries. Failed ownership is an error, never a false success.
func (s *Store) CompleteSendOperation(operationID, sessionName, claimToken, outcomeJSON string, completedAt time.Time) error {
	if operationID == "" || sessionName == "" || claimToken == "" {
		return fmt.Errorf("complete send operation: operation ID, session, and claim token are required")
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	affected, err := execRowsAffected(s.db, `
		UPDATE send_operations
		SET status = ?, outcome_json = ?, completed_at = ?
		WHERE operation_id = ? AND session_name = ? AND claim_token = ? AND status = ?`,
		"complete send operation",
		SendOperationCompleted, outcomeJSON, completedAt.UTC(),
		operationID, sessionName, claimToken, SendOperationInProgress,
	)
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("complete send operation: %w", ErrSendOperationClaimLost)
	}
	return nil
}

// GetSendOperation returns the durable record for a (session, operation ID)
// pair, or nil when unknown.
func (s *Store) GetSendOperation(operationID, sessionName string) (*SendOperation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getSendOperationLocked(operationID, sessionName)
}

// ErrSendOperationDispatched reports that an operation already crossed the
// dispatch boundary (dispatch_started_at IS NOT NULL), so NTM cannot cancel it
// without risking lying about input already delivered to a pane.
var ErrSendOperationDispatched = errors.New("send operation already started dispatch and cannot be canceled")

// CancelSendOperation cancels the exact observed pre-dispatch claim, fencing
// out its owner via the status transition to SendOperationCanceled. The caller
// must first resolve the request's session; a bare operation ID is not unique.
// The claim token prevents a stale cancellation from canceling a replacement.
// Returns (nil, false, nil) if unknown, (op, false, nil) if already terminal,
// or (op, false, ErrSendOperationDispatched) if dispatch already started.
func (s *Store) CancelSendOperation(expected *SendOperation, canceledAt time.Time) (*SendOperation, bool, error) {
	if expected == nil || expected.OperationID == "" || expected.SessionName == "" || expected.ClaimToken == "" {
		return nil, false, fmt.Errorf("cancel send operation: operation ID, session, and observed claim token are required")
	}
	if canceledAt.IsZero() {
		canceledAt = time.Now().UTC()
	} else {
		canceledAt = canceledAt.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	target, err := s.getSendOperationLocked(expected.OperationID, expected.SessionName)
	if err != nil {
		return nil, false, err
	}
	if target == nil {
		return nil, false, nil
	}
	if target.ClaimToken != expected.ClaimToken {
		return target, false, fmt.Errorf("cancel send operation: %w", ErrSendOperationClaimLost)
	}
	if target.Status != SendOperationInProgress {
		return target, false, nil
	}
	if target.DispatchStartedAt != nil {
		return target, false, ErrSendOperationDispatched
	}

	affected, err := execRowsAffected(s.db, `
		UPDATE send_operations
		SET status = ?, completed_at = ?
		WHERE operation_id = ? AND session_name = ? AND claim_token = ?
			AND status = ? AND dispatch_started_at IS NULL`,
		"cancel send operation",
		SendOperationCanceled, canceledAt,
		target.OperationID, target.SessionName, target.ClaimToken,
		SendOperationInProgress,
	)
	if err != nil {
		return nil, false, err
	}
	if affected == 1 {
		target.Status = SendOperationCanceled
		target.CompletedAt = &canceledAt
		return target, true, nil
	}

	updated, err := s.getSendOperationLocked(target.OperationID, target.SessionName)
	if err != nil || updated == nil {
		return nil, false, err
	}
	if updated.ClaimToken != expected.ClaimToken {
		return updated, false, fmt.Errorf("cancel send operation: %w", ErrSendOperationClaimLost)
	}
	if updated.Status == SendOperationInProgress && updated.DispatchStartedAt != nil {
		return updated, false, ErrSendOperationDispatched
	}
	return updated, false, nil
}

// GCCompletedSendOperations prunes completed or canceled operation records older than
// the retention window so the receipt table stays bounded.
func (s *Store) GCCompletedSendOperations(retention time.Duration) (int64, error) {
	if retention <= 0 {
		retention = DefaultSendOperationRetention
	}
	cutoff := time.Now().UTC().Add(-retention)

	s.mu.Lock()
	defer s.mu.Unlock()

	return execRowsAffected(s.db,
		`DELETE FROM send_operations WHERE status IN (?, ?) AND completed_at < ?`,
		"gc completed send operations", SendOperationCompleted, SendOperationCanceled, cutoff)
}

func (s *Store) getSendOperationLocked(operationID, sessionName string) (*SendOperation, error) {
	op, err := scanSendOperation(s.db.QueryRow(`SELECT `+sendOperationSelectColumns+`
		FROM send_operations WHERE operation_id = ? AND session_name = ?`,
		operationID, sessionName,
	))
	if err != nil {
		return nil, fmt.Errorf("get send operation: %w", err)
	}
	return op, nil
}
