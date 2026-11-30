package watcher

import (
	"context"
	"path/filepath"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type reservationPaneBinding struct {
	facts agentmail.PaneBindingFacts
	name  string
}

func (w *FileReservationWatcher) observePaneBinding(session string, pane tmux.Pane) {
	if w.paneBindings == nil {
		return
	}
	facts := agentmail.PaneBindingFacts{SessionName: session, PaneID: pane.ID, PanePID: pane.PID}
	var name string
	if pane.RotationToken == "" {
		name = reservationPaneOwner(w.projectDir, facts)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if old, ok := w.paneBindings[pane.ID]; ok && old.facts != facts {
		// A pending edit may predate registration. Do not transfer it to
		// another process that now occupies the same tmux pane.
		if pending := w.pendingEdits[pane.ID]; pending != nil && !pending.blocked {
			delete(w.pendingEdits, pane.ID)
		}
	}
	w.paneBindings[pane.ID] = reservationPaneBinding{facts: facts, name: name}
}

// Recheck the session and project immediately before a mutation. Either
// binding can change while capture or an independent lease read is in flight.
func (w *FileReservationWatcher) verifyReservationBinding(ctx context.Context, paneID, owner string) bool {
	if owner == "" || w.resolveAgentName(paneID) != owner {
		return false
	}
	w.mu.Lock()
	facts := w.paneBindings[paneID].facts
	w.mu.Unlock()
	panes, err := w.listSessionPanes(ctx, facts.SessionName)
	if err != nil || ctx.Err() != nil {
		return false
	}
	for _, pane := range panes {
		if pane.ID == paneID {
			return pane.PID == facts.PanePID && !pane.Dead && !pane.IsServicePane() &&
				pane.Type != tmux.AgentUser && pane.RotationToken == "" && reservationPaneOwner(w.projectDir, facts) == owner
		}
	}
	return false
}

func reservationPaneOwner(project string, facts agentmail.PaneBindingFacts) string {
	if tmux.DefaultClient.Remote != "" || !filepath.IsAbs(project) || facts.SessionName == "" || facts.PaneID == "" || facts.PanePID <= 0 {
		return ""
	}
	registry, err := agentmail.LoadSessionAgentRegistry(facts.SessionName, project)
	if err != nil {
		return ""
	}
	obs := agentmail.ObservePaneIdentity([]string{project}, facts.PaneID)
	name := obs.Name
	registryVerified := false
	if registry != nil {
		if registry.SessionName != facts.SessionName {
			return ""
		}
		if assigned, ok := registry.GetAgentByID(facts.PaneID); ok {
			pid := registry.PanePID(facts.PaneID)
			if pid > 0 && pid != facts.PanePID {
				return ""
			}
			name = assigned
			registryVerified = pid == facts.PanePID
		} else if assignedPane, ok := registry.PaneIDForAgent(name); ok && assignedPane != facts.PaneID {
			// A continuation moved this identity while the old process and
			// its structured receipt were still present.
			return ""
		}
	}
	state, bound, _ := obs.Compare(name, facts)
	switch state {
	case agentmail.PaneObservationMatched:
		if bound {
			return name
		}
	case agentmail.PaneObservationLegacyUnverified, agentmail.PaneObservationMissingFile:
		// Legacy names (including the home-wide fallback) do not identify a
		// pane generation. A project/session registry with the live PID does.
		if registryVerified {
			return name
		}
	}
	return ""
}
