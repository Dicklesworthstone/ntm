package robot

import (
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const (
	excludeReasonProcessUnavailable = "agent foreground command is unavailable or starting"
	excludeReasonRotationPending    = "pane has a pending rotation handoff"
	excludeReasonServicePane        = "pane is a non-agent service"
)

// agentProcessBlock checks whether a terminal frame can describe a running
// agent. A retained frame can outlive both a CLI and the entire pane process.
func agentProcessBlock(pane tmux.Pane, agentType string) string {
	if pane.Dead {
		return excludeReasonPaneDead
	}
	if strings.TrimSpace(pane.Command) == "" || tmux.PaneCommandIsStarting(pane.Command) {
		return excludeReasonProcessUnavailable
	}
	if agentType != "" {
		pane.Type = tmux.AgentType(agentType).Canonical()
	}
	// Remote process IDs do not refer to the local process table. Use the
	// same shell-command fallback as the prompt delivery preflight.
	if tmux.DefaultClient.Remote != "" {
		pane.PID = 0
	}
	if pane.AgentCLIDead() {
		return excludeReasonAgentCLIDead
	}
	return ""
}
