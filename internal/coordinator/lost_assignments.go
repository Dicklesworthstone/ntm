package coordinator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/status"
)

// reconcileLostAssignments recovers delivered work whose bound physical pane
// has disappeared or is explicitly dead in a successful complete topology.
// A busy, stalled, unhealthy, or unreadable live pane is still an owner.
// Delivery remains recorded as sent; this is task failure, never evidence that
// the old prompt may be replayed. Normal admission can claim the reopened task
// only after the existing exact-lease and exact-claim cleanup barrier finishes.
func (c *SessionCoordinator) reconcileLostAssignments(ctx context.Context, store *assignmentstore.AssignmentStore) error {
	var failures []error
	for _, current := range store.ListActive() {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if current == nil || current.ClearState != assignmentstore.ClearStateNone ||
			current.DispatchState != assignmentstore.DispatchSent ||
			(current.Status != assignmentstore.StatusAssigned && current.Status != assignmentstore.StatusWorking) {
			continue
		}
		target, err := assignmentstore.CanonicalPaneIdentity(current)
		if err != nil {
			// Legacy identities cannot prove which physical pane disappeared.
			continue
		}
		// This snapshot only selects a possible loss. Slow tracker cleanup
		// may have aged it; authorization always obtains fresh topology again.
		panes, _, complete := c.assignmentOwnerTopology()
		if !complete {
			continue
		}
		if dead, exists := panes[target]; exists && !dead {
			continue
		}
		ownerLoss := "lost physical pane"
		if panes[target] {
			ownerLoss = "has retained dead physical pane"
		}
		reason := fmt.Sprintf("delivered assignment owner %s %s %s; exact ownership verified before recovery", current.AgentName, ownerLoss, target)
		retired, err := c.reconcileTerminalAssignmentWith(ctx, store, current, func(owner *assignmentstore.Assignment) (*assignmentstore.Assignment, bool, error) {
			if err := c.verifyLostAssignmentOwner(ctx, owner); err != nil {
				return nil, false, fmt.Errorf("authorize terminal assignment %s: %w", owner.BeadID, err)
			}
			return c.beginTerminalReconciliation(ctx, store, owner, assignmentstore.StatusFailed, reason)
		})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if retired {
			bv.InvalidateTriageCache()
		}
	}
	return errors.Join(failures...)
}

// assignmentOwnerTopology returns every observed physical pane with its
// explicit dead flag. Missing dead evidence always means a present owner.
// The snapshot shares the complete-topology validity and freshness boundary.
func (c *SessionCoordinator) assignmentOwnerTopology() (map[string]bool, time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.livePaneTopologyValid {
		return nil, time.Time{}, false
	}
	panes := make(map[string]bool, len(c.livePaneIDs))
	for paneID := range c.livePaneIDs {
		_, dead := c.deadPaneIDs[paneID]
		panes[paneID] = dead
	}
	return panes, c.livePaneTopologyAt, true
}

func (c *SessionCoordinator) verifyLostAssignmentOwner(ctx context.Context, current *assignmentstore.Assignment) error {
	if current.DispatchState != assignmentstore.DispatchSent || strings.TrimSpace(current.DispatchReceiptID) == "" ||
		strings.TrimSpace(current.IdempotencyKey) == "" || strings.TrimSpace(current.ClaimActor) == "" || strings.TrimSpace(current.AgentName) == "" {
		return errors.New("lost owner recovery requires a durable delivery receipt, generation, recipient, and claim actor")
	}
	return c.verifyAssignmentOwnerLoss(ctx, current)
}

// verifyAssignmentOwnerLoss is shared by delivered-owner recovery and a
// stranded dispatch whose mailbox probe found no delivery. Neither path may
// release ownership based only on a missing pane in this session: tmux moves
// retain physical pane identities, and an Agent Mail name can be rebound.
// Callers hold the assignment's external cleanup lock while obtaining this
// fresh proof and persisting the terminal barrier.
func (c *SessionCoordinator) verifyAssignmentOwnerLoss(ctx context.Context, current *assignmentstore.Assignment) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if current == nil || strings.TrimSpace(current.IdempotencyKey) == "" ||
		strings.TrimSpace(current.ClaimActor) == "" || strings.TrimSpace(current.AgentName) == "" {
		return errors.New("owner recovery requires a durable generation, recipient, and claim actor")
	}
	target, err := assignmentstore.CanonicalPaneIdentity(current)
	if err != nil {
		return err
	}
	if current.ReservationRequired || len(current.ReservationIDs) > 0 || len(current.ReservedPaths) > 0 {
		if current.ReservationState != assignmentstore.ReservationReserved || !current.ReservationCompleted ||
			current.ReservationAgent != current.AgentName || current.ReservationTarget != target ||
			len(current.ReservationIDs) == 0 || len(current.ReservedPaths) == 0 {
			return errors.New("lost owner recovery requires the assignment's exact reservation owner, target, IDs, and paths")
		}
	}
	lookup := c.workItemDetailsFn
	if lookup == nil {
		lookup = func(ctx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
			return bv.GetBeadAssignmentDetailsContext(ctx, c.projectKey, beadID)
		}
	}
	details, err := lookup(ctx, current.BeadID)
	if err != nil {
		return fmt.Errorf("read lost assignment claim: %w", err)
	}
	if details == nil || details.ID != current.BeadID || strings.TrimSpace(details.Assignee) != current.ClaimActor {
		return errors.New("lost assignment no longer has its exact Beads claim owner")
	}
	switch strings.ToLower(strings.TrimSpace(details.Status)) {
	case "open", "in_progress":
	default:
		return fmt.Errorf("live work status %q does not authorize lost owner recovery", details.Status)
	}

	// Refresh after acquiring the cleanup lock and after the claim lookup. An
	// unrelated capture failure may coexist with complete topology; a failed
	// list must invalidate it. Never use eligible agents as a topology proxy.
	//
	// The 30-second budget is NTM's own, not a verdict on tmux: the
	// observation's tmux calls see its end as a cancellation, which tmux's
	// process-wide circuit breaker does not count (an expired deadline counts
	// as a wedged server), and none is issued once it has ended.
	if err := ctx.Err(); err != nil {
		return err
	}
	observeCtx, stopObserving := alerts.DeadlineAsCancel(ctx)
	observationErr := c.Observe(observeCtx)
	stopObserving()
	if err := ctx.Err(); err != nil {
		return errors.Join(observationErr, err)
	}
	panes, observedAt, complete := c.assignmentOwnerTopology()
	if !complete || !status.DispatchObservationIsCurrent(observedAt, time.Now()) {
		return errors.Join(observationErr, errors.New("lost assignment has no fresh complete pane topology"))
	}
	if dead, exists := panes[target]; exists && !dead {
		return fmt.Errorf("assignment target %s is still live; owner loss is not proven", target)
	}
	registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
	if err != nil {
		return fmt.Errorf("read lost assignment owner registry: %w", err)
	}
	if registry == nil || strings.TrimSpace(registry.PaneIDMap[target]) != current.AgentName {
		return fmt.Errorf("missing pane %s no longer has its recorded Agent Mail owner %s", target, current.AgentName)
	}
	for paneID, owner := range registry.PaneIDMap {
		if !strings.EqualFold(strings.TrimSpace(owner), strings.TrimSpace(current.AgentName)) {
			continue
		}
		// Only the recorded, proven-dead target may retain its old binding.
		// Any other present binding still blocks recovery, even if unrecognized.
		if paneID == target {
			continue
		}
		if _, alive := panes[paneID]; alive {
			return fmt.Errorf("assignment recipient %s is still bound to live pane %s", current.AgentName, paneID)
		}
	}

	// Moving a pane to another session preserves the running agent. Prove
	// absence from the entire tmux server as well, and reject an Agent Mail
	// recipient rebound in another live session for this same project.
	listAll := c.allPanesForRecoveryFn
	if listAll == nil {
		// The same budget: a cancellation to tmux, and no listing once it
		// has ended.
		listAll = budgetedFleetPanes
	}
	allObservedAt := time.Now()
	allPanes, err := listAll(ctx)
	if err != nil {
		return fmt.Errorf("verify lost owner across tmux sessions: %w", err)
	}
	if len(allPanes[c.session]) == 0 {
		return errors.New("server-wide topology did not confirm the observed assignment session")
	}
	confirmedLocalPanes := make(map[string]bool, len(allPanes[c.session]))
	for session, sessionPanes := range allPanes {
		if strings.TrimSpace(session) == "" {
			return errors.New("server-wide topology has an unnamed session")
		}
		// Registration can change during the server-wide query, including
		// rebinding the recipient to an already-listed local pane. Re-read
		// every registry after that query instead of reusing the earlier one.
		sessionRegistry, err := agentmail.LoadSessionAgentRegistry(session, c.projectKey)
		if err != nil {
			return fmt.Errorf("read possible owner binding in session %s: %w", session, err)
		}
		if session == c.session && (sessionRegistry == nil || strings.TrimSpace(sessionRegistry.PaneIDMap[target]) != current.AgentName) {
			return errors.New("original Agent Mail binding changed during owner-loss verification")
		}
		for _, pane := range sessionPanes {
			if strings.TrimSpace(pane.ID) == "" {
				return errors.New("server-wide topology has an unidentified pane")
			}
			if pane.ID == target && (session != c.session || !pane.Dead) {
				return fmt.Errorf("assignment target %s still exists in session %s", target, session)
			}
			if session == c.session {
				confirmedLocalPanes[pane.ID] = pane.Dead
			}
			if pane.ID == target {
				// The same retained dead target is not a rebound recipient.
				continue
			}
			if sessionRegistry != nil {
				owner, registered := sessionRegistry.GetAgent(pane.Title, pane.ID)
				if registered && strings.EqualFold(strings.TrimSpace(owner), strings.TrimSpace(current.AgentName)) {
					return fmt.Errorf("assignment recipient %s is still bound to pane %s in session %s", current.AgentName, pane.ID, session)
				}
			}
		}
	}
	if len(confirmedLocalPanes) != len(panes) {
		return errors.New("assignment session topology changed during owner-loss verification")
	}
	for paneID, dead := range panes {
		if serverDead, confirmed := confirmedLocalPanes[paneID]; !confirmed || serverDead != dead {
			return errors.New("assignment session topology or pane liveness changed during owner-loss verification")
		}
	}
	if !status.DispatchObservationIsCurrent(allObservedAt, time.Now()) {
		return errors.New("server-wide owner-loss observation is no longer current")
	}
	return ctx.Err()
}
