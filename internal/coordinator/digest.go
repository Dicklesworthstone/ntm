package coordinator

import (
	"cmp"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
)

// DigestSummary contains a summary of session activity.
type DigestSummary = robot.CoordinatorDigestSummary

// AgentDigestStatus summarizes a single agent's status.
type AgentDigestStatus = robot.CoordinatorAgentDigestStatus

// WorkDigestSummary summarizes work status.
type WorkDigestSummary = robot.CoordinatorWorkDigestSummary

// GenerateDigest creates a summary of the current session state.
func (c *SessionCoordinator) GenerateDigest(ctx context.Context) DigestSummary {
	digest := c.generateAgentDigest()
	// Outside the coordinator mutex: triage may shell out.
	c.populateWorkSummary(ctx, &digest)
	// Also outside the mutex: queries Agent Mail for reservation
	// wait-for cycles (deadlock_digest.go).
	c.populateDeadlockAlerts(ctx, &digest)
	return digest
}

// generateAgentDigest builds the agent-state half of the digest under the
// coordinator read lock.
func (c *SessionCoordinator) generateAgentDigest() DigestSummary {
	c.mu.RLock()
	defer c.mu.RUnlock()

	type digestAgentRow struct {
		status  AgentDigestStatus
		paneKey string
	}

	digest := DigestSummary{
		Session:     c.session,
		GeneratedAt: time.Now(),
		AgentCount:  len(c.agents),
	}
	agentRows := make([]digestAgentRow, 0, len(c.agents))

	for paneKey, agent := range c.agents {
		agentStatus := AgentDigestStatus{
			PaneID:        agent.PaneID,
			PaneIndex:     agent.PaneIndex,
			AgentType:     agent.AgentType,
			Status:        string(agent.Status),
			ContextUsage:  agent.ContextUsage,
			ContextSource: agent.ContextSource,
			Task:          agent.CurrentTask,
		}

		// Count by status
		switch agent.Status {
		case robot.StateWaiting:
			digest.IdleCount++
			if !agent.LastActivity.IsZero() {
				agentStatus.IdleFor = formatDuration(time.Since(agent.LastActivity))
			}
		case robot.StateGenerating, robot.StateThinking:
			digest.ActiveCount++
		case robot.StateError:
			digest.ErrorCount++
			digest.Alerts = append(digest.Alerts, fmt.Sprintf("Agent %d (%s) in error state", agent.PaneIndex, agent.AgentType))
		case robot.StateStalled:
			digest.Alerts = append(digest.Alerts, fmt.Sprintf("Agent %d (%s) appears stalled", agent.PaneIndex, agent.AgentType))
		}

		if alert := contextDigestAlert(agent); alert != "" {
			digest.Alerts = append(digest.Alerts, alert)
		}

		agentRows = append(agentRows, digestAgentRow{status: agentStatus, paneKey: paneKey})
	}

	// bd-c9wr1: c.agents is a map and Go iterates maps in randomized
	// order, so two GenerateDigest calls against the same state would
	// otherwise produce different AgentStatuses orderings and
	// different Alerts sequences. Sort both for byte-stable output —
	// PaneIndex for AgentStatuses with multiple deterministic tie-breaks.
	// The final pane-key tie-break ensures a total order even when all
	// exported digest fields collide (e.g., empty/non-unique PaneID values).
	sort.Slice(agentRows, func(i, j int) bool {
		ai := agentRows[i]
		aj := agentRows[j]

		as := ai.status
		bs := aj.status

		switch byPaneIndex := cmp.Compare(as.PaneIndex, bs.PaneIndex); {
		case byPaneIndex < 0:
			return true
		case byPaneIndex > 0:
			return false
		}

		if byPaneID := strings.Compare(as.PaneID, bs.PaneID); byPaneID != 0 {
			return byPaneID < 0
		}
		if byAgentType := strings.Compare(as.AgentType, bs.AgentType); byAgentType != 0 {
			return byAgentType < 0
		}
		if byStatus := strings.Compare(as.Status, bs.Status); byStatus != 0 {
			return byStatus < 0
		}
		switch byContext := cmp.Compare(as.ContextUsage, bs.ContextUsage); {
		case byContext < 0:
			return true
		case byContext > 0:
			return false
		}
		if bySource := strings.Compare(string(as.ContextSource), string(bs.ContextSource)); bySource != 0 {
			return bySource < 0
		}
		if byIdle := strings.Compare(as.IdleFor, bs.IdleFor); byIdle != 0 {
			return byIdle < 0
		}
		if byTask := strings.Compare(as.Task, bs.Task); byTask != 0 {
			return byTask < 0
		}
		return strings.Compare(ai.paneKey, aj.paneKey) < 0
	})
	digest.AgentStatuses = make([]AgentDigestStatus, 0, len(agentRows))
	for _, row := range agentRows {
		digest.AgentStatuses = append(digest.AgentStatuses, row.status)
	}
	sort.Strings(digest.Alerts)

	return digest
}

// populateWorkSummary fills the digest's work counts from a live bv triage.
// Runs OUTSIDE the coordinator mutex: triage may shell out and must never
// stall state updates. Failures are reported in WorkSummary.Status instead of
// leaving zero-valued counts masquerading as facts (ntm-f7xz).
func (c *SessionCoordinator) populateWorkSummary(ctx context.Context, digest *DigestSummary) {
	if digest == nil {
		return
	}
	triage, err := bv.GetTriageContext(ctx, c.projectKey)
	if err != nil {
		digest.WorkSummary.Status = fmt.Sprintf("unavailable: %v", err)
		return
	}
	quickRef := triage.Triage.QuickRef
	digest.WorkSummary.PendingTasks = quickRef.ActionableCount
	digest.WorkSummary.InProgressTasks = quickRef.InProgressCount
	digest.WorkSummary.BlockedTasks = quickRef.BlockedCount
	for _, pick := range quickRef.TopPicks {
		if len(digest.WorkSummary.TopReady) >= 3 {
			break
		}
		digest.WorkSummary.TopReady = append(digest.WorkSummary.TopReady, fmt.Sprintf("%s: %s", pick.ID, pick.Title))
	}
	digest.WorkSummary.Status = "computed (completed_today not tracked by triage)"
}

// SendDigest delivers the supplied snapshot to the configured human agent.
func (c *SessionCoordinator) SendDigest(ctx context.Context, digest DigestSummary) error {
	if c.mailClient == nil {
		return fmt.Errorf("sending digest: Agent Mail is not configured")
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Format as markdown
	body := c.formatDigestMarkdown(digest)

	// Determine importance based on alerts
	importance := "normal"
	if len(digest.Alerts) > 0 {
		importance = "high"
	}
	if digest.ErrorCount > 0 {
		importance = "urgent"
	}

	// Send to human
	message := agentmail.SendMessageOptions{
		ProjectKey:  c.projectKey,
		SenderName:  c.agentName,
		To:          []string{c.config.HumanAgent},
		Subject:     fmt.Sprintf("Session Digest: %s", c.session),
		BodyMD:      body,
		Importance:  importance,
		AckRequired: false,
	}
	sent, err := c.mailClient.SendSessionMessage(ctx, c.session, message)
	if err != nil {
		return fmt.Errorf("sending digest: %w", err)
	}
	if sent == nil || sent.Count != 1 || len(sent.Deliveries) != 1 {
		return fmt.Errorf("Agent Mail did not confirm exactly one digest delivery")
	}
	delivery := sent.Deliveries[0]
	payload := delivery.Payload
	if !agentmail.ProjectKeysEquivalent(delivery.Project, message.ProjectKey) || payload == nil || payload.ID <= 0 ||
		!strings.EqualFold(payload.From, message.SenderName) || len(payload.To) != 1 || !strings.EqualFold(payload.To[0], message.To[0]) ||
		payload.Subject != message.Subject || payload.BodyMD != message.BodyMD {
		return fmt.Errorf("Agent Mail receipt does not confirm this digest for %s", message.To[0])
	}

	// Emit event
	select {
	case c.events <- CoordinatorEvent{
		Type:      EventDigestSent,
		Timestamp: time.Now(),
		Details: map[string]any{
			"agent_count":  digest.AgentCount,
			"active_count": digest.ActiveCount,
			"alert_count":  len(digest.Alerts),
			"message_id":   payload.ID,
		},
	}:
	default:
	}

	return nil
}

// formatDigestMarkdown formats a digest as markdown.
func (c *SessionCoordinator) formatDigestMarkdown(digest DigestSummary) string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf("# Session Digest: %s\n\n", digest.Session))
	sb.WriteString(fmt.Sprintf("**Generated:** %s\n\n", digest.GeneratedAt.Format(time.RFC3339)))

	// Summary stats
	sb.WriteString("## Summary\n\n")
	sb.WriteString(fmt.Sprintf("- **Total Agents:** %d\n", digest.AgentCount))
	sb.WriteString(fmt.Sprintf("- **Active:** %d\n", digest.ActiveCount))
	sb.WriteString(fmt.Sprintf("- **Idle:** %d\n", digest.IdleCount))
	if digest.ErrorCount > 0 {
		sb.WriteString(fmt.Sprintf("- **Errors:** %d ⚠️\n", digest.ErrorCount))
	}
	sb.WriteString("\n")

	// Alerts
	if len(digest.Alerts) > 0 {
		sb.WriteString("## Alerts\n\n")
		for _, alert := range digest.Alerts {
			sb.WriteString(fmt.Sprintf("- ⚠️ %s\n", alert))
		}
		sb.WriteString("\n")
	}

	// Agent statuses
	sb.WriteString("## Agent Status\n\n")
	sb.WriteString("| Pane | Type | Status | Context | Idle For |\n")
	sb.WriteString("|------|------|--------|---------|----------|\n")
	for _, agent := range digest.AgentStatuses {
		idleFor := "-"
		if agent.IdleFor != "" {
			idleFor = agent.IdleFor
		}
		sb.WriteString(fmt.Sprintf("| %d | %s | %s | %s | %s |\n",
			agent.PaneIndex, agent.AgentType, agent.Status, DigestContextText(agent), idleFor))
	}
	sb.WriteString("\n")

	// Footer
	sb.WriteString("---\n")
	sb.WriteString(fmt.Sprintf("*Coordinator: %s*\n", c.agentName))

	return sb.String()
}

// contextHighAlertPercent is the gauge reading above which the digest raises
// a context alert.
const contextHighAlertPercent = 85

// contextDigestAlert returns the digest alert for an agent's context, or ""
// for none. Only what the agent reported can raise one: a gauge reading above
// contextHighAlertPercent, or the agent's own low-context warning, which is
// how Claude Code (no gauge) says its window is filling. An agent that
// reported nothing is not 0% used and raises nothing (bd-c9zvh).
func contextDigestAlert(agent *AgentState) string {
	fraction, reported := contextUsageFraction(agent.ContextUsage, agent.ContextSource)
	switch {
	case !reported:
		return ""
	case agent.ContextSource == status.ContextSourceWarning:
		return fmt.Sprintf("Agent %d (%s) printed a low-context warning (no gauge; at least %.0f%% used)", agent.PaneIndex, agent.AgentType, fraction*100)
	case agent.ContextUsage > contextHighAlertPercent:
		return fmt.Sprintf("Agent %d (%s) context at %.0f%%", agent.PaneIndex, agent.AgentType, agent.ContextUsage)
	default:
		return ""
	}
}

// DigestContextText describes a digest row's context usage without
// presenting an unreported usage as a measurement: a gauge reading as a
// percentage, a low-context warning as the lower bound it certifies, and
// "unknown" when the agent reported nothing (bd-c9zvh). The digest mail,
// `ntm coordinator digest` and `ntm coordinator status` all render it.
func DigestContextText(agent AgentDigestStatus) string {
	fraction, reported := contextUsageFraction(agent.ContextUsage, agent.ContextSource)
	switch {
	case !reported:
		return "unknown"
	case agent.ContextSource == status.ContextSourceWarning:
		return fmt.Sprintf(">=%.0f%% (warning)", fraction*100)
	default:
		return fmt.Sprintf("%.0f%%", agent.ContextUsage)
	}
}

// formatDuration formats a duration in human-readable form.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}
