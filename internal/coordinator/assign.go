package coordinator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignpkg "github.com/Dicklesworthstone/ntm/internal/assign"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

// ScoreConfig controls how work assignments are scored.
type ScoreConfig struct {
	PreferCriticalPath      bool    // Weight critical path items higher
	PenalizeFileOverlap     bool    // Avoid assigning overlapping files
	UseAgentProfiles        bool    // Match work to agent capabilities
	BudgetAware             bool    // Consider token budgets
	ContextThreshold        float64 // Max context usage before penalizing (percentage 0-100, default 80)
	ProfileTagBoostWeight   float64 // Weight for profile tag matches (default 0.15)
	FocusPatternBoostWeight float64 // Weight for focus pattern matches (default 0.10)
	// LabelAgentTypes is a hard filter, not a weight: a recommendation whose
	// labels route it (`[assign] label_agent_types`, ntm#415) is never paired
	// with an agent of a type its labels do not allow.
	LabelAgentTypes assignmentstore.LabelAgentTypes
}

// DefaultScoreConfig returns a reasonable default configuration.
func DefaultScoreConfig() ScoreConfig {
	return ScoreConfig{
		PreferCriticalPath:  true,
		PenalizeFileOverlap: true,
		UseAgentProfiles:    true,
		BudgetAware:         true,
		ContextThreshold:    80,
	}
}

// ScoredAssignment pairs an assignment with its computed score breakdown.
type ScoredAssignment struct {
	Assignment     *WorkAssignment
	Recommendation *bv.TriageRecommendation
	Agent          *AgentState
	TotalScore     float64
	ScoreBreakdown AssignmentScoreBreakdown
}

// AssignmentScoreBreakdown shows how the score was computed.
type AssignmentScoreBreakdown struct {
	BaseScore          float64 `json:"base_score"`           // From bv triage score
	AgentTypeBonus     float64 `json:"agent_type_bonus"`     // Bonus for agent-task match
	CriticalPathBonus  float64 `json:"critical_path_bonus"`  // Bonus for critical path items
	FileOverlapPenalty float64 `json:"file_overlap_penalty"` // Penalty for file conflicts
	ContextPenalty     float64 `json:"context_penalty"`      // Penalty for high context usage
	ProfileTagBonus    float64 `json:"profile_tag_bonus"`    // Bonus for profile tag matches
	FocusPatternBonus  float64 `json:"focus_pattern_bonus"`  // Bonus for focus pattern matches
}

// WorkAssignment represents a work assignment to an agent.
type WorkAssignment struct {
	BeadID         string    `json:"bead_id"`
	BeadTitle      string    `json:"bead_title"`
	AgentPaneID    string    `json:"agent_pane_id"`
	AgentPaneIndex int       `json:"agent_pane_index"`
	AgentMailName  string    `json:"agent_mail_name,omitempty"`
	AgentType      string    `json:"agent_type"`
	AssignedAt     time.Time `json:"assigned_at"`
	Priority       int       `json:"priority"`
	Score          float64   `json:"score"`
	FilesToReserve []string  `json:"files_to_reserve,omitempty"`
}

// AssignmentResult contains the result of an assignment attempt.
type AssignmentResult struct {
	Success        bool            `json:"success"`
	Assignment     *WorkAssignment `json:"assignment,omitempty"`
	Error          string          `json:"error,omitempty"`
	Reservations   []string        `json:"reservations,omitempty"`
	MessageSent    bool            `json:"message_sent"`
	ClaimActor     string          `json:"claim_actor,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	// CASSInjection and MemoryInjection report the fresh assignment's prompt
	// enrichment, as on --robot-send; absent when not requested or when a
	// recorded intent was recovered.
	CASSInjection   *robot.CASSInjectionInfo `json:"cass_injection,omitempty"`
	MemoryInjection *robot.CMInjectionInfo   `json:"memory_injection,omitempty"`
}

// AssignWork assigns verified actionable work to idle agents.
func (c *SessionCoordinator) AssignWork(ctx context.Context) ([]AssignmentResult, error) {
	if !c.config.AutoAssign {
		return nil, nil
	}
	store, err := assignmentstore.LoadStoreStrict(c.session)
	if err != nil {
		return nil, fmt.Errorf("loading assignment ledger: %w", err)
	}
	// Reconcile before candidate and planning gates. A fully occupied session has
	// no eligible target until terminal work is retired, and an empty actionable
	// set must not leave closed assignments permanently occupying panes.
	if err := c.reconcileTerminalAssignments(ctx, store); err != nil {
		return nil, fmt.Errorf("reconciling assignment ledger: %w", err)
	}

	// Get assignment candidates according to the configured queueing policy.
	assignmentCandidates := c.getAssignmentCandidates()
	if len(assignmentCandidates) == 0 {
		return c.recoverPendingAssignments(ctx, store, assignmentCandidates), nil
	}

	// Automated assignment requires verified plan membership and live labels.
	// This gate must precede pending recovery because recovery can reserve and
	// dispatch work just like a new assignment.
	getActionableRecommendations := bv.GetActionableRecommendationsContext
	if c.actionableRecommendationsFn != nil {
		getActionableRecommendations = c.actionableRecommendationsFn
	}
	recommendations, err := bv.ReadForMutationContext(ctx, c.projectKey, func() ([]bv.TriageRecommendation, error) {
		return getActionableRecommendations(ctx, c.projectKey, 0)
	})
	if err != nil {
		return nil, fmt.Errorf("getting verified actionable recommendations: %w", err)
	}

	results := c.recoverPendingAssignments(ctx, store, assignmentCandidates)
	if len(recommendations) == 0 {
		return results, nil
	}
	activeBeads := make(map[string]struct{})
	activeAssignments := store.ListActive()
	for _, active := range activeAssignments {
		activeBeads[active.BeadID] = struct{}{}
	}
	assignmentCandidates, err = filterOccupiedAgents(assignmentCandidates, activeAssignments)
	if err != nil {
		return results, fmt.Errorf("validate occupied assignment identities: %w", err)
	}
	if len(assignmentCandidates) == 0 {
		return results, nil
	}
	filtered, terminalRecommendation, err := c.filterActionableRecommendations(ctx, recommendations, activeBeads)
	if terminalRecommendation {
		// BV can lag a tracker transition or a terminal cleanup can race the
		// source update. Do not retain a closed recommendation for the full
		// cache TTL; the next poll must be able to observe its successor.
		bv.InvalidateTriageCache()
	}
	if err != nil {
		return results, err
	}
	recommendations = filtered
	if len(recommendations) == 0 {
		return results, nil
	}

	// Score every eligible pairing, maximize admission by priority tier, then
	// optimize the selected batch's agent/task affinity, persona routing,
	// critical-path value, reservation load and context headroom (bd-v394r).
	// These preferences cannot displace feasible higher-priority work. A failed
	// attempt is not retried with another agent this cycle; the next RunCycle
	// tick re-plans from a fresh snapshot.
	scoreConfig := DefaultScoreConfig()
	scoreConfig.LabelAgentTypes = c.labelAgentTypes
	for _, scored := range ScoreAndSelectAssignments(assignmentCandidates, recommendations, scoreConfig, nil) {
		result := c.attemptAssignment(ctx, scored.Assignment, scored.Recommendation)
		results = append(results, result)

		if result.Success {
			// Emit event
			select {
			case c.events <- CoordinatorEvent{
				Type:      EventWorkAssigned,
				Timestamp: time.Now(),
				AgentID:   scored.Agent.PaneID,
				Details:   coordinatorWorkAssignedEventDetails(result, scored.Assignment, scored.Agent),
			}:
			default:
			}
		}
	}

	return results, nil
}

func coordinatorWorkAssignedEventDetails(result AssignmentResult, planned *WorkAssignment, agent *AgentState) map[string]any {
	details := map[string]any{
		"bead_id":    "",
		"bead_title": "",
		"agent_type": "",
		"score":      0.0,
	}
	if planned != nil {
		details["bead_id"] = planned.BeadID
		details["score"] = planned.Score
	}
	if agent != nil {
		details["agent_type"] = agent.AgentType
	}
	if result.Assignment != nil {
		details["bead_id"] = result.Assignment.BeadID
		details["bead_title"] = result.Assignment.BeadTitle
	}
	return details
}

const assignmentReservationRenewalLead = 15 * time.Minute

// maintainAssignments retires terminal work and renews leases belonging to
// delivered, still-owned work independently of new assignment admission. The
// file-output watcher owns a separate set of reservations and cannot maintain
// the durable assignment ledger's one-hour leases.
func (c *SessionCoordinator) maintainAssignments(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	store, err := assignmentstore.LoadStoreStrictReadOnly(c.session)
	if err != nil {
		return fmt.Errorf("load assignment maintenance ledger: %w", err)
	}
	var failures []error
	// Terminal work no longer needs protection, even when the operator has
	// paused new assignments or another task's lease cannot be renewed. Keep
	// maintaining healthy leases if one terminal cleanup needs a later retry.
	if err := c.reconcileTerminalAssignments(ctx, store); err != nil {
		failures = append(failures, fmt.Errorf("reconciling assignment ledger: %w", err))
	}
	// Resolving an existing Agent Mail send is maintenance, not admission.
	// Recover its durable receipt before lost-owner cleanup and lease renewal,
	// including while automatic assignment is paused or the planner is down.
	if err := c.reconcileStrandedDispatches(ctx, store); err != nil {
		failures = append(failures, fmt.Errorf("recovering assignment delivery evidence: %w", err))
	}
	if err := c.reconcileLostAssignments(ctx, store); err != nil {
		failures = append(failures, fmt.Errorf("recovering lost assignment owners: %w", err))
	}
	for _, current := range store.ListActive() {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if current.DispatchState != assignmentstore.DispatchSent || current.ReservationState != assignmentstore.ReservationReserved || !current.ReservationCompleted ||
			current.ClearState != assignmentstore.ClearStateNone || (current.Status != assignmentstore.StatusAssigned && current.Status != assignmentstore.StatusWorking) {
			continue
		}
		if current.ReservationRenewalError == "" && current.ReservationExpiresAt != nil && current.ReservationExpiresAt.After(time.Now().Add(assignmentReservationRenewalLead)) {
			continue
		}
		_, err := store.RefreshReservationIfCurrent(ctx, current, c.refreshAssignmentReservation)
		if err != nil {
			failures = append(failures, fmt.Errorf("reservation protection for %s is unverified; assignment retained, inspect its leases before reassigning: %w", current.BeadID, err))
		}
	}
	return errors.Join(failures...)
}

func (c *SessionCoordinator) refreshAssignmentReservation(ctx context.Context, current *assignmentstore.Assignment) (time.Time, error) {
	// A completed optional reservation with no scope has no lease to renew.
	// Recheck its durable evidence under the assignment operation lock; empty
	// handles alone cannot exempt a required, partial or legacy lease.
	if assignmentHasCompletedEmptyReservation(current) {
		return time.Time{}, nil
	}
	// Another cycle may have renewed this generation while we waited for its
	// external-operation lock. Recheck the persisted deadline under that lock.
	now := time.Now().UTC()
	if current.ReservationRenewalError == "" && current.ReservationExpiresAt != nil && current.ReservationExpiresAt.After(now.Add(assignmentReservationRenewalLead)) {
		return time.Time{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	lookup := c.workItemDetailsFn
	if lookup == nil {
		lookup = func(ctx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
			return bv.GetBeadAssignmentDetailsContext(ctx, c.projectKey, beadID)
		}
	}
	details, err := bv.ReadForMutationContext(ctx, c.projectKey, func() (*bv.BeadAssignmentDetails, error) {
		return lookup(ctx, current.BeadID)
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("read live claim before renewal: %w", err)
	}
	if details == nil || details.ID != current.BeadID {
		return time.Time{}, errors.New("live claim did not identify the assigned bead")
	}
	switch strings.ToLower(strings.TrimSpace(details.Status)) {
	case "closed", "tombstone":
		return time.Time{}, nil // Normal terminal reconciliation owns release.
	case "open", "in_progress":
	default:
		return time.Time{}, fmt.Errorf("live work status %q does not authorize renewal", details.Status)
	}
	owned, err := bv.AssignmentOwnsBeadClaim(ctx, c.projectKey, current, details.Assignee)
	if err != nil {
		return time.Time{}, fmt.Errorf("verify live claim before renewal: %w", err)
	}
	if !owned {
		return time.Time{}, fmt.Errorf("live claim owner %q differs from assignment owner %q", details.Assignee, current.ClaimActor)
	}
	target, err := assignmentstore.CanonicalPaneIdentity(current)
	if err != nil {
		return time.Time{}, err
	}
	lease := coordinatorLeaseFromAssignment(current)
	if err := c.checkAssignmentReservationOwner(ctx, current, lease, target); err != nil {
		return time.Time{}, err
	}
	port := &coordinatorAgentMailReservationPort{client: c.reservationClient, projectKey: agentmail.CanonicalProjectKey(c.projectKey)}
	projectID, err := port.ensureProject(ctx)
	if err != nil {
		return time.Time{}, err
	}
	var verifiedRows []agentmail.FileReservation
	readExpiry := func() (time.Time, error) {
		rows, err := c.reservationClient.ListReservations(ctx, port.projectKey, lease.AgentName, false)
		if err != nil {
			return time.Time{}, fmt.Errorf("read assignment lease ownership: %w", err)
		}
		expiresAt, err := verifiedAssignmentReservationExpiry(current, lease, rows, projectID, time.Now())
		if err == nil {
			verifiedRows = rows
		}
		return expiresAt, err
	}
	expiresAt, err := readExpiry()
	if err != nil {
		return time.Time{}, err
	}
	if expiresAt.After(time.Now().Add(assignmentReservationRenewalLead)) {
		// Reconcile a prior successful renewal whose response or local
		// persistence was lost, without extending the server lease twice.
		return expiresAt, nil
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	// Project and lease reads can outlast a pane observation. Refresh liveness
	// again before mutation rather than starving later agents in a slow batch.
	if err := c.checkAssignmentReservationOwner(ctx, current, lease, target); err != nil {
		return time.Time{}, err
	}
	// A partial previous renewal must not add another hour to already healthy
	// IDs on every retry. Select only the saved IDs still inside the lead window.
	if _, err := verifiedAssignmentReservationExpiry(current, lease, verifiedRows, projectID, time.Now()); err != nil {
		return time.Time{}, err
	}
	dueIDs := make([]int, 0, len(lease.ReservationIDs))
	for _, id := range lease.ReservationIDs {
		for _, row := range verifiedRows {
			if row.ID == id && !row.ExpiresTS.After(time.Now().Add(assignmentReservationRenewalLead)) {
				dueIDs = append(dueIDs, id)
				break
			}
		}
	}
	if len(dueIDs) == 0 {
		return time.Time{}, errors.New("no exact assignment reservation IDs are eligible for renewal")
	}
	_, renewalErr := c.reservationClient.RenewReservations(ctx, agentmail.RenewReservationsOptions{
		ProjectKey: port.projectKey, AgentName: lease.AgentName,
		ExtendSeconds: 3600, ReservationIDs: dueIDs,
	})
	// The active listing is the authority, including when the server committed
	// but its response was lost. A count-only receipt cannot prove protection.
	renewedExpiry, readErr := readExpiry()
	if readErr != nil {
		return time.Time{}, errors.Join(renewalErr, fmt.Errorf("verify renewed assignment leases: %w", readErr))
	}
	if !renewedExpiry.After(expiresAt) || !renewedExpiry.After(time.Now().Add(assignmentReservationRenewalLead)) {
		return time.Time{}, errors.Join(renewalErr, errors.New("renewal did not extend every assignment lease beyond the renewal window"))
	}
	return renewedExpiry, nil
}

func assignmentHasCompletedEmptyReservation(current *assignmentstore.Assignment) bool {
	if current == nil || strings.TrimSpace(current.IdempotencyKey) == "" || strings.TrimSpace(current.IntentSHA256) == "" ||
		current.ReservationRequired || current.ReservationDiscovery ||
		current.ReservationState != assignmentstore.ReservationReserved || !current.ReservationCompleted || current.ReservationError != "" ||
		current.ReservationAttempts <= 0 || current.ReservationStartedAt == nil || current.ReservationStartedAt.IsZero() ||
		len(current.ReservationInputPaths) != 0 || len(current.ReservationRequested) != 0 ||
		len(current.ReservedPaths) != 0 || len(current.ReservationIDs) != 0 || current.ReservationExpiresAt != nil ||
		current.DispatchState != assignmentstore.DispatchSent || strings.TrimSpace(current.DispatchReceiptID) == "" || current.DispatchedAt == nil || current.DispatchedAt.IsZero() ||
		strings.TrimSpace(current.AgentName) == "" || current.ReservationAgent != current.AgentName {
		return false
	}
	target, err := assignmentstore.CanonicalPaneIdentity(current)
	return err == nil && current.ReservationTarget == target && current.DispatchTarget == target && current.OccupancyKey == target
}

func (c *SessionCoordinator) checkAssignmentReservationOwner(ctx context.Context, current *assignmentstore.Assignment, lease assignmentstore.LeaseReceipt, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if current.HasPendingPaneContinuation() {
		return c.checkContinuationReservationOwner(ctx, current, lease, target)
	}
	readObserved := func() *AgentState {
		c.mu.RLock()
		defer c.mu.RUnlock()
		if pane := c.agents[target]; pane != nil {
			copy := *pane
			return &copy
		}
		return nil
	}
	observed := readObserved()
	var refreshErr error
	if observed == nil || !status.DispatchObservationIsCurrent(observed.ObservedAt, time.Now()) {
		if err := c.updateAgentStatesContext(ctx); err != nil {
			refreshErr = fmt.Errorf("refresh pane observation before reservation renewal: %w", err)
		}
		// A successful topology refresh can contain an unrelated pane's capture
		// error. The freshly installed target observation is the authorization
		// evidence; a sibling's failure must not expire its valid leases.
		observed = readObserved()
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(refreshErr, err)
	}
	if observed == nil || observed.ObservationFreshness != status.FreshnessFresh ||
		!status.DispatchObservationIsCurrent(observed.ObservedAt, time.Now()) {
		if err := c.checkMovedAssignmentReservationOwner(ctx, current, lease, target); err != nil {
			return errors.Join(refreshErr, err)
		}
		return nil
	}
	if !observed.Healthy || observed.ObservationFreshness != status.FreshnessFresh ||
		!status.DispatchObservationIsCurrent(observed.ObservedAt, time.Now()) || observed.Status == robot.StateUnknown || observed.Status == robot.StateError {
		return errors.Join(refreshErr, fmt.Errorf("pane %s has no fresh healthy agent observation", target))
	}
	if err := pendingRecoveryIdentityError(current, observed); err != nil {
		return err
	}
	// Re-read registration instead of trusting a cached AgentState after a
	// registry read failure or an agent replacement between monitor cycles.
	registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
	if err != nil {
		return fmt.Errorf("read pane identity before renewal: %w", err)
	}
	registeredName, registered := registry.GetAgent("", target)
	if !registered || lease.AgentName == "" || registeredName != lease.AgentName || registeredName != current.AgentName || lease.Target != target {
		return fmt.Errorf("pane %s no longer has the assignment's registered reservation owner", target)
	}
	return nil
}

// A physical pane can move between sessions without abandoning its work. Keep
// only that proven process's original leases alive; observing it here must not
// admit a destination session's agents into this coordinator's dispatch pool.
func (c *SessionCoordinator) checkMovedAssignmentReservationOwner(ctx context.Context, current *assignmentstore.Assignment, lease assignmentstore.LeaseReceipt, target string) error {
	if c.monitor == nil || c.monitor.observer == nil || lease.Target != target || current.ReservationTarget != target ||
		lease.AgentName == "" || lease.AgentName != current.AgentName || lease.AgentName != current.ReservationAgent {
		return errors.New("moved reservation renewal requires the original exact lease owner and target")
	}
	kind := agent.AgentType(current.AgentType).Canonical()
	if !kind.IsRegisteredAgent() {
		return fmt.Errorf("moved reservation owner %s has no registered agent type", target)
	}
	readOwnerPID := func() (int, error) {
		registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
		if err != nil || registry == nil {
			return 0, errors.Join(err, errors.New("moved reservation renewal has no original agent registry"))
		}
		if registry.SessionName != c.session || !agentmail.ProjectKeysEquivalent(registry.ProjectKey, c.projectKey) ||
			registry.PaneIDMap[target] != lease.AgentName || registry.PanePID(target) <= 0 {
			return 0, fmt.Errorf("pane %s has no exact original registered owner and process", target)
		}
		bindings := 0
		for _, name := range registry.PaneIDMap {
			if strings.EqualFold(strings.TrimSpace(name), lease.AgentName) {
				bindings++
			}
		}
		if bindings != 1 {
			return 0, errors.New("moved reservation renewal has an ambiguous original recipient binding")
		}
		return registry.PanePID(target), nil
	}
	ownerPID, err := readOwnerPID()
	if err != nil {
		return err
	}
	listPanes := c.allPanesForRecoveryFn
	if listPanes == nil {
		listPanes = tmux.GetAllPanesContext
	}
	sessions, err := listPanes(ctx)
	if err != nil {
		return fmt.Errorf("locate moved reservation owner: %w", err)
	}
	var destination string
	var located tmux.Pane
	matches := 0
	for session, panes := range sessions {
		for _, pane := range panes {
			if pane.ID == target {
				matches++
				destination, located = session, pane
			}
		}
	}
	if matches != 1 || strings.TrimSpace(destination) == "" || destination == c.session {
		return fmt.Errorf("pane %s has no unique destination outside its original session", target)
	}
	verifyProcess := func(pane tmux.Pane) error {
		command := strings.TrimSpace(pane.Command)
		if pane.ID != target || pane.PID != ownerPID || pane.Type.Canonical() != kind ||
			pane.Dead || pane.IsServicePane() || pane.RotationToken != "" ||
			command == "" || tmux.PaneCommandIsStarting(command) || tmux.PaneCommandIsShell(command) && (tmux.DefaultClient.Remote != "" || !pane.ForegroundJobRunning()) {
			return fmt.Errorf("pane %s no longer has its exact live unrotated reservation process", target)
		}
		return nil
	}
	if err := verifyProcess(located); err != nil {
		return err
	}
	observation, err := c.monitor.observer.Observe(ctx, destination)
	if err != nil {
		return fmt.Errorf("observe moved reservation owner: %w", err)
	}
	now := time.Now()
	owner, found := observation.PaneByID(target)
	if observation.Session != destination || !status.DispatchObservationIsCurrent(observation.ObservedAt, now) || !found {
		return fmt.Errorf("pane %s has no fresh unique destination observation", target)
	}
	if err := verifyProcess(owner.Metadata); err != nil {
		return err
	}
	if agent.AgentType(owner.AgentType).Canonical() != kind || owner.Current.Status.PaneID != target ||
		owner.Current.Freshness != status.FreshnessFresh || owner.Current.Error != "" || strings.TrimSpace(owner.RawOutput) == "" ||
		!owner.Current.Status.IsHealthy() || !status.DispatchObservationIsCurrent(owner.Current.ObservedAt, now) {
		return fmt.Errorf("pane %s has no fresh healthy moved reservation owner", target)
	}
	// Registry rebinding during the capture invalidates this evidence. The
	// caller repeats this whole check after reading the original lease IDs.
	if currentPID, err := readOwnerPID(); err != nil {
		return err
	} else if currentPID != ownerPID {
		return fmt.Errorf("pane %s changed its registered reservation process during observation", target)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now = time.Now()
	if !status.DispatchObservationIsCurrent(observation.ObservedAt, now) || !status.DispatchObservationIsCurrent(owner.Current.ObservedAt, now) {
		return fmt.Errorf("pane %s reservation observation expired while verifying its registry", target)
	}
	return nil
}

// A verified handoff moves the registry before the restart manifest and
// assignment snapshots. Keep its original leases alive across a failed later
// write without accepting the predecessor's title or a cached recipient name.
func (c *SessionCoordinator) checkContinuationReservationOwner(ctx context.Context, current *assignmentstore.Assignment, lease assignmentstore.LeaseReceipt, target string) error {
	continuation := current.PaneContinuation
	if c.monitor == nil || continuation.Token == "" || continuation.SourcePane != target || lease.Target != target ||
		lease.AgentName == "" || lease.AgentName != current.AgentName || lease.AgentName != current.ReservationAgent {
		return errors.New("pending reservation renewal requires the original continuation and exact lease owner")
	}
	entries, err := ctxmon.GetPendingRotationsForSessionContext(ctx, c.session)
	if err != nil {
		return fmt.Errorf("read rotation ownership before renewal: %w", err)
	}
	var pending *ctxmon.PendingRotation
	for _, entry := range entries {
		if entry.Continuation == nil || entry.ExecutionID != continuation.Token && entry.Continuation.Token != continuation.Token {
			continue
		}
		if pending != nil {
			return errors.New("pending reservation renewal has ambiguous rotation receipts")
		}
		pending = entry
	}
	if pending == nil {
		return errors.New("pending reservation renewal has no durable rotation receipt")
	}
	receipt := pending.Continuation
	if pending.ExecutionID != continuation.Token || receipt.Token != continuation.Token || pending.SelectedAction != ctxmon.ConfirmRotate ||
		pending.Remote != "" || tmux.DefaultClient.Remote != "" || pending.SessionName != c.session ||
		receipt.BeadID != current.BeadID || receipt.AssignmentKey != current.IdempotencyKey || receipt.AgentName != lease.AgentName ||
		pending.PaneID != target || receipt.Source.ID != target || pending.PanePID != receipt.Source.PID ||
		!filepath.IsAbs(receipt.RegistryProject) || !agentmail.ProjectKeysEquivalent(receipt.RegistryProject, c.projectKey) {
		return errors.New("pending reservation renewal does not match the durable rotation owner and project")
	}
	registry, err := agentmail.LoadSessionAgentRegistry(c.session, receipt.RegistryProject)
	if err != nil || registry == nil {
		return errors.Join(err, errors.New("pending reservation renewal has no verified agent registry"))
	}
	registeredTarget := ""
	bindings := 0
	for paneID, name := range registry.PaneIDMap {
		if strings.EqualFold(strings.TrimSpace(name), lease.AgentName) {
			bindings++
			registeredTarget = paneID
		}
	}
	if bindings != 1 || registry.PaneIDMap[registeredTarget] != lease.AgentName {
		return errors.New("pending reservation renewal has no unique exact recipient binding")
	}
	if registeredTarget != target && (continuation.TargetPane == "" || registeredTarget != continuation.TargetPane ||
		receipt.Replacement.ID != continuation.TargetPane || receipt.Phase != "handoff_accepted") {
		return errors.New("reservation recipient moved outside the accepted continuation")
	}
	observation, err := c.monitor.ObserveSession(ctx)
	if err != nil {
		return fmt.Errorf("observe pending reservation owner: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	if observation.Session != c.session || !status.DispatchObservationIsCurrent(observation.ObservedAt, now) {
		return errors.New("pending reservation renewal has no fresh session observation")
	}
	kind := agent.AgentType(current.AgentType).Canonical()
	verifyPane := func(expected tmux.Pane) (status.PaneObservation, error) {
		observed, ok := observation.PaneByID(expected.ID)
		if !ok || expected.PID <= 0 || observed.Metadata.ID != expected.ID || observed.Metadata.PID != expected.PID ||
			expected.RotationToken != continuation.Token || observed.Metadata.RotationToken != continuation.Token ||
			expected.Type.Canonical() != kind || observed.Metadata.Type.Canonical() != kind || observed.Metadata.IsServicePane() {
			return status.PaneObservation{}, fmt.Errorf("pane %s no longer has its exact rotation process and fence", expected.ID)
		}
		return observed, nil
	}
	source, err := verifyPane(receipt.Source)
	if err != nil {
		return err
	}
	owner := source
	if registeredTarget != target {
		owner, err = verifyPane(receipt.Replacement)
		if err != nil {
			return err
		}
	}
	// Quarantine blocks new dispatch, not lease maintenance. A retired or
	// unreadable source is acceptable after accepted handoff only while its
	// exact fenced metadata remains and the registered replacement is healthy.
	command := strings.TrimSpace(owner.Metadata.Command)
	if owner.Metadata.Dead || registry.PanePID(registeredTarget) != owner.Metadata.PID ||
		command == "" || tmux.PaneCommandIsStarting(command) || tmux.PaneCommandIsShell(command) && !owner.Metadata.ForegroundJobRunning() ||
		owner.Current.Freshness != status.FreshnessFresh || owner.Current.Error != "" ||
		!owner.Current.Status.IsHealthy() || !status.DispatchObservationIsCurrent(owner.Current.ObservedAt, now) {
		return fmt.Errorf("pane %s has no fresh healthy registered continuation owner", registeredTarget)
	}
	return nil
}

// verifiedAssignmentReservationExpiry requires the exact saved ID set and all
// its original bindings. Missing/expired leases are never reacquired here:
// another agent may already have reserved the now-unprotected files.
func verifiedAssignmentReservationExpiry(current *assignmentstore.Assignment, lease assignmentstore.LeaseReceipt, rows []agentmail.FileReservation, projectID int, now time.Time) (time.Time, error) {
	if len(lease.ReservationIDs) == 0 || len(lease.Granted) == 0 {
		return time.Time{}, errors.New("assignment lease has no exact durable IDs or paths")
	}
	wanted := make(map[int]bool, len(lease.ReservationIDs))
	for _, id := range lease.ReservationIDs {
		if id <= 0 || wanted[id] {
			return time.Time{}, fmt.Errorf("invalid or repeated assignment reservation ID %d", id)
		}
		wanted[id] = true
	}
	paths := make(map[string]bool, len(lease.Granted))
	for _, path := range lease.Granted {
		if path == "" || paths[path] {
			return time.Time{}, fmt.Errorf("empty or repeated assignment reservation path %q", path)
		}
		paths[path] = true
	}
	seen := make(map[int]bool, len(wanted))
	seenPaths := make(map[string]bool, len(paths))
	var expiresAt time.Time
	for _, row := range rows {
		if !wanted[row.ID] {
			continue
		}
		if seen[row.ID] || !paths[row.PathPattern] || seenPaths[row.PathPattern] || row.ProjectID != projectID || row.AgentName != lease.AgentName ||
			row.Reason != "bead assignment: "+current.BeadID || !row.Exclusive || row.ReleasedTS != nil || !row.ExpiresTS.After(now) {
			return time.Time{}, fmt.Errorf("reservation %d lost its exact project, owner, bead, path, or live exclusive lease binding", row.ID)
		}
		seen[row.ID], seenPaths[row.PathPattern] = true, true
		if expiresAt.IsZero() || row.ExpiresTS.Before(expiresAt) {
			expiresAt = row.ExpiresTS.Time
		}
	}
	if len(seen) != len(wanted) || len(seenPaths) != len(paths) {
		return time.Time{}, errors.New("one or more exact assignment reservations are missing; refusing to renew or reacquire partial protection")
	}
	return expiresAt, nil
}

func (c *SessionCoordinator) filterActionableRecommendations(ctx context.Context, recommendations []bv.TriageRecommendation, activeBeads map[string]struct{}) ([]bv.TriageRecommendation, bool, error) {
	filtered := make([]bv.TriageRecommendation, 0, len(recommendations))
	terminalRecommendation := false
	for _, recommendation := range recommendations {
		if _, alreadyAssigned := activeBeads[recommendation.ID]; alreadyAssigned {
			continue
		}
		live := recommendation
		var trackerStatus string
		var openChildren []string
		var err error
		switch {
		case c.workItemDetailsFn != nil:
			var details *bv.BeadAssignmentDetails
			details, err = bv.ReadForMutationContext(ctx, c.projectKey, func() (*bv.BeadAssignmentDetails, error) {
				return c.workItemDetailsFn(ctx, recommendation.ID)
			})
			if details != nil {
				trackerStatus = details.Status
				live.Title = details.Title
				live.Status = details.Status
				live.Priority = details.Priority
				live.Labels = append([]string(nil), details.Labels...)
				live.BlockedBy = append([]string(nil), details.BlockedBy...)
				live.Type = liveIssueType(details.IssueType, recommendation.Type)
				openChildren = details.OpenChildren
			}
		case c.workItemStatusFn != nil:
			trackerStatus, err = bv.ReadForMutationContext(ctx, c.projectKey, func() (string, error) {
				return c.workItemStatusFn(ctx, recommendation.ID)
			})
			live.Status = trackerStatus
		default:
			var details *bv.BeadAssignmentDetails
			details, err = bv.ReadForMutationContext(ctx, c.projectKey, func() (*bv.BeadAssignmentDetails, error) {
				return bv.GetBeadAssignmentDetailsContext(ctx, c.projectKey, recommendation.ID)
			})
			if details != nil {
				trackerStatus = details.Status
				live.Title = details.Title
				live.Status = details.Status
				live.Priority = details.Priority
				live.Labels = append([]string(nil), details.Labels...)
				live.BlockedBy = append([]string(nil), details.BlockedBy...)
				live.Type = liveIssueType(details.IssueType, recommendation.Type)
				openChildren = details.OpenChildren
			}
		}
		if err != nil {
			return nil, terminalRecommendation, fmt.Errorf("read recommendation %s status: %w", recommendation.ID, err)
		}
		switch strings.ToLower(strings.TrimSpace(trackerStatus)) {
		case "open":
			// Type evidence is part of the authorization boundary, not a
			// display field: without it the container (epic) gate below cannot
			// prove this item is implementation work. bv's actionable-plan
			// reader already refuses to emit a recommendation with no verified
			// type, so an empty one here means the evidence chain broke —
			// stop rather than dispatch, exactly as a label-coverage gap does.
			if strings.TrimSpace(live.Type) == "" {
				return nil, terminalRecommendation, fmt.Errorf(
					"recommendation %s has no verified issue type; refusing to auto-assign unverified work", recommendation.ID)
			}
			// A parent whose children are still open is a grouping node like an
			// epic: its work is dispatched through the children (ntm#414).
			if len(openChildren) > 0 {
				continue
			}
			if recommendationPassesSemanticGatesWithOperatorLabels(live, c.operatorGatedLabels) {
				filtered = append(filtered, live)
			}
		case "closed", "tombstone":
			terminalRecommendation = true
		}
	}
	return filtered, terminalRecommendation, nil
}

// liveIssueType prefers the freshly read tracker type over the planned one,
// but never lets an absent live value erase evidence the plan already proved.
func liveIssueType(live, planned string) string {
	if strings.TrimSpace(live) != "" {
		return live
	}
	return planned
}

func recommendationPassesSemanticGates(recommendation bv.TriageRecommendation) bool {
	return recommendationPassesSemanticGatesWithOperatorLabels(recommendation, bv.OperatorGatedLabels())
}

func recommendationPassesSemanticGatesWithOperatorLabels(recommendation bv.TriageRecommendation, gatedLabels []string) bool {
	status := strings.ToLower(strings.TrimSpace(recommendation.Status))
	if status != "open" && status != "ready" {
		return false
	}
	if len(recommendation.BlockedBy) > 0 {
		return false
	}
	// Container types (epic) are grouping nodes, not implementation work.
	// bv.GetActionableRecommendations populates Type specifically so this can
	// be proven, and this gate previously ignored it: `ntm coordinator run`
	// claimed, reserved, and mailed open epics into worker panes that the
	// `ntm assign` classifier refuses. Checked before the operator gate
	// because the exclusion is intrinsic to the type, not a policy that
	// labels could lift.
	if bv.IsContainerBeadType(recommendation.Type) {
		return false
	}
	for _, rawLabel := range recommendation.Labels {
		normalized := strings.ToLower(strings.TrimSpace(rawLabel))
		for _, gatedLabel := range gatedLabels {
			if normalized == strings.ToLower(strings.TrimSpace(gatedLabel)) {
				return false
			}
		}
	}
	return true
}

func (c *SessionCoordinator) recoverPendingAssignments(ctx context.Context, store *assignmentstore.AssignmentStore, candidates []*AgentState) []AssignmentResult {
	if store == nil {
		return []AssignmentResult{{Error: "assignment recovery unavailable: assignment store is not configured"}}
	}
	eligibleTargets := make(map[string]*AgentState, len(candidates))
	for _, candidate := range candidates {
		if candidate != nil && strings.TrimSpace(candidate.PaneID) != "" {
			eligibleTargets[strings.TrimSpace(candidate.PaneID)] = candidate
		}
	}
	active := store.ListActive()
	sort.Slice(active, func(i, j int) bool {
		if active[i] == nil {
			return false
		}
		if active[j] == nil {
			return true
		}
		return active[i].BeadID < active[j].BeadID
	})

	results := make([]AssignmentResult, 0)
	for _, recorded := range active {
		if recorded == nil || recorded.ClearState != assignmentstore.ClearStateNone || recorded.DispatchState == assignmentstore.DispatchSent {
			continue
		}
		work := coordinatorWorkAssignmentFromRecord(recorded)
		if recorded.DispatchState == assignmentstore.DispatchSending {
			// A stranded outcome-unknown dispatch owns its pane until external
			// evidence resolves it. See internal/coordinator/stranded_dispatch.go
			// for the gate; the default remains fail-closed (ntm#304).
			results = append(results, c.resolveStrandedDispatch(ctx, store, recorded, work))
			continue
		}
		if !coordinatorAssignmentIsRecoverable(recorded) {
			continue
		}
		if !coordinatorDispatchRetryReady(recorded, time.Now()) {
			continue
		}
		target := strings.TrimSpace(recorded.OccupancyKey)
		if target == "" {
			target = strings.TrimSpace(recorded.DispatchTarget)
		}
		candidate, eligible := eligibleTargets[target]
		if !eligible {
			results = append(results, AssignmentResult{
				Assignment: work, ClaimActor: recorded.ClaimActor, IdempotencyKey: recorded.IdempotencyKey,
				Error: fmt.Sprintf("assignment recovery target %q is not freshly eligible", target),
			})
			continue
		}
		if identityErr := pendingRecoveryIdentityError(recorded, candidate); identityErr != nil {
			results = append(results, AssignmentResult{
				Assignment: work, ClaimActor: recorded.ClaimActor, IdempotencyKey: recorded.IdempotencyKey,
				Error: identityErr.Error(),
			})
			continue
		}
		results = append(results, c.recoverPendingAssignment(ctx, store, recorded, work))
	}
	return results
}

const (
	coordinatorDispatchRetryInitial = 5 * time.Second
	coordinatorDispatchRetryMaximum = time.Minute
)

// coordinatorDispatchRetryReady spaces out retries of a dispatch that failed
// before actuation. Such a failure is safe to retry (ntm#294), but a pane whose
// composer stays stuck would otherwise be re-attempted on every cycle forever.
// DispatchStartedAt anchors the last attempt and DispatchAttempts counts them,
// both durably, so the backoff survives a coordinator restart.
//
// A row with no recorded dispatch error has not failed yet and is never held
// back.
func coordinatorDispatchRetryReady(recorded *assignmentstore.Assignment, now time.Time) bool {
	if recorded == nil || recorded.LastDispatchError == "" || recorded.DispatchStartedAt == nil {
		return true
	}
	delay := coordinatorDispatchRetryInitial
	for attempt := 1; attempt < recorded.DispatchAttempts && delay < coordinatorDispatchRetryMaximum; attempt++ {
		delay *= 2
		if delay > coordinatorDispatchRetryMaximum {
			delay = coordinatorDispatchRetryMaximum
		}
	}
	return !now.Before(recorded.DispatchStartedAt.Add(delay))
}

func pendingRecoveryIdentityError(recorded *assignmentstore.Assignment, candidate *AgentState) error {
	if recorded == nil || candidate == nil {
		return errors.New("pending assignment recovery identity is unavailable")
	}
	recordedType := agent.AgentType(strings.TrimSpace(recorded.AgentType)).Canonical()
	candidateType := agent.AgentType(strings.TrimSpace(candidate.AgentType)).Canonical()
	if recordedType != candidateType {
		return fmt.Errorf("pending assignment recovery target %s changed agent type from %s to %s", recorded.OccupancyKey, recordedType, candidateType)
	}
	recordedName := strings.TrimSpace(recorded.AgentName)
	if recordedName != "" && strings.TrimSpace(candidate.AgentMailName) != recordedName {
		return fmt.Errorf("pending assignment recovery target %s changed Agent Mail identity from %s to %s", recorded.OccupancyKey, recordedName, strings.TrimSpace(candidate.AgentMailName))
	}
	return nil
}

func coordinatorAssignmentIsRecoverable(recorded *assignmentstore.Assignment) bool {
	if recorded == nil || recorded.DispatchState != assignmentstore.DispatchPending ||
		strings.TrimSpace(recorded.IdempotencyKey) == "" || strings.TrimSpace(recorded.ClaimActor) == "" ||
		strings.TrimSpace(recorded.PendingPrompt) == "" {
		return false
	}
	switch recorded.Status {
	case assignmentstore.StatusClaiming, assignmentstore.StatusClaimed:
		return true
	default:
		return false
	}
}

func coordinatorWorkAssignmentFromRecord(recorded *assignmentstore.Assignment) *WorkAssignment {
	if recorded == nil {
		return nil
	}
	requested := append([]string(nil), recorded.ReservationInputPaths...)
	if len(requested) == 0 {
		requested = append([]string(nil), recorded.ReservationRequested...)
	}
	return &WorkAssignment{
		BeadID: recorded.BeadID, BeadTitle: recorded.BeadTitle,
		AgentPaneID: recorded.OccupancyKey, AgentPaneIndex: recorded.Pane,
		AgentMailName: recorded.AgentName, AgentType: recorded.AgentType,
		AssignedAt: recorded.AssignedAt, FilesToReserve: requested,
	}
}

func (c *SessionCoordinator) recoverPendingAssignment(ctx context.Context, store *assignmentstore.AssignmentStore, recorded *assignmentstore.Assignment, work *WorkAssignment) AssignmentResult {
	target := strings.TrimSpace(recorded.DispatchTarget)
	if target == "" {
		target = strings.TrimSpace(recorded.OccupancyKey)
	}
	occupancyKey := strings.TrimSpace(recorded.OccupancyKey)
	if occupancyKey == "" {
		occupancyKey = target
	}
	recoveredIntent := strings.TrimSpace(recorded.IntentSHA256)
	if recoveredIntent == "" {
		recoveredIntent = strings.TrimSpace(recorded.PromptSHA256)
	}
	request := assignmentstore.AtomicRequest{
		BeadID: recorded.BeadID, BeadTitle: recorded.BeadTitle,
		Target: target, OccupancyKey: occupancyKey, Pane: recorded.Pane,
		AgentType: recorded.AgentType, AgentName: recorded.AgentName,
		Actor: recorded.ClaimActor, Prompt: recorded.PendingPrompt,
		IdempotencyKey: recorded.IdempotencyKey, RecoveredIntentSHA256: recoveredIntent,
		RequireReservation:        recorded.ReservationRequired,
		AllowReservationDiscovery: recorded.ReservationDiscovery,
		// Preserve the original request identity. The atomic coordinator
		// restores discovered scope from ReservationRequested when resuming
		// acquisition; promoting it to explicit input changes the intent.
		RequestedPaths: append([]string(nil), recorded.ReservationInputPaths...), ReservationTTL: time.Hour,
	}
	return c.executeAtomicAssignment(ctx, store, work, request)
}

func (c *SessionCoordinator) reconcileTerminalAssignments(ctx context.Context, store *assignmentstore.AssignmentStore) error {
	if store == nil {
		return errors.New("assignment store is not configured")
	}
	var reconcileErrors []error
	for _, active := range store.ListForTerminalReconciliation() {
		if err := ctx.Err(); err != nil {
			reconcileErrors = append(reconcileErrors, err)
			break
		}
		if active == nil {
			continue
		}
		completed, err := c.reconcileTrackerAssignment(ctx, store, active)
		if err != nil {
			reconcileErrors = append(reconcileErrors, err)
			continue
		}
		if !completed {
			continue
		}
		// The cached recommendation can still point at the work item we just
		// retired. Refresh only after a real terminal transition so the freed
		// pane can receive newly actionable work without disabling BV caching
		// for ordinary polling cycles.
		bv.InvalidateTriageCache()
	}
	return errors.Join(reconcileErrors...)
}

func (c *SessionCoordinator) readExactTrackerStatus(ctx context.Context, project, beadID string) (string, error) {
	if c.workItemStatusFn == nil {
		return bv.GetBeadStatusForMutation(ctx, project, beadID)
	}
	return bv.ReadForMutationContext(ctx, project, func() (string, error) {
		return c.workItemStatusFn(ctx, beadID)
	})
}

func (c *SessionCoordinator) readTerminalTrackerStatus(ctx context.Context, beadID string, verifyIdentity bool) (string, error) {
	if verifyIdentity {
		return c.readExactTrackerStatus(ctx, c.projectKey, beadID)
	}
	return bv.ReadForMutationContext(ctx, c.projectKey, func() (string, error) {
		if c.workItemStatusFn != nil {
			return c.workItemStatusFn(ctx, beadID)
		}
		return bv.GetBeadStatusContext(ctx, c.projectKey, beadID)
	})
}

func (c *SessionCoordinator) reconcileTrackerAssignment(ctx context.Context, store *assignmentstore.AssignmentStore, observed *assignmentstore.Assignment) (bool, error) {
	if observed.PendingTerminalStatus == assignmentstore.StatusCompleted || observed.PendingTerminalStatus == assignmentstore.StatusFailed {
		return c.reconcileTerminalAssignment(ctx, store, observed, observed.PendingTerminalStatus, observed.PendingTerminalReason)
	}
	var trackerStatus string
	if observed.DispatchState != assignmentstore.DispatchSending {
		// Exclude ordinary live work before taking per-bead cleanup locks.
		status, err := c.readTerminalTrackerStatus(ctx, observed.BeadID, false)
		if err != nil {
			return false, fmt.Errorf("read %s status: %w", observed.BeadID, err)
		}
		trackerStatus = strings.ToLower(strings.TrimSpace(status))
		if trackerStatus != "closed" && trackerStatus != "tombstone" {
			if !assignmentMayHaveBeenHandedOff(observed, trackerStatus) {
				return false, nil
			}
			return c.reconcileHandedOffAssignment(ctx, store, observed)
		}
	}
	return c.reconcileTerminalAssignmentWith(ctx, store, observed, func(current *assignmentstore.Assignment) (*assignmentstore.Assignment, bool, error) {
		if current.HasPendingClosedBeadClear() {
			// A clear removes the exact row and increments its clear generation.
			// Keep that original operation when maintenance takes over.
			barrier, err := store.BeginClearForClosedBeadIfCurrent(ctx, current, time.Now().UTC(), c.projectKey, bv.GetBeadStatusForMutation)
			return barrier, err == nil, err
		}
		if current.DispatchState == assignmentstore.DispatchSending && (current.Status == assignmentstore.StatusFailed || current.Status == assignmentstore.StatusCompleted || closedDispatchNeedsReservationInventory(current)) {
			if current.PendingCompletionEventID != "" {
				return nil, false, nil
			}
			return store.BeginVerifiedClosedDispatchIfCurrent(ctx, current, c.projectKey, c.readExactTrackerStatus, c.completionEvents)
		}
		if trackerStatus == "" || current.DispatchState == assignmentstore.DispatchSending {
			// Verify the exact work item under its cleanup lock. A status read
			// preceding this lock cannot authorize retiring an ambiguous send.
			status, err := c.readTerminalTrackerStatus(ctx, current.BeadID, true)
			if err != nil {
				return nil, false, fmt.Errorf("read %s status: %w", current.BeadID, err)
			}
			trackerStatus = strings.ToLower(strings.TrimSpace(status))
		}
		switch trackerStatus {
		case "closed":
			if current.DispatchState == assignmentstore.DispatchSending {
				return store.BeginClosedBeadReconciliationIfCurrent(ctx, current, c.completionEvents)
			}
			status, reason := current.ClosedBeadOutcome()
			return c.beginTerminalReconciliation(ctx, store, current, status, reason)
		case "tombstone":
			return c.beginTerminalReconciliation(ctx, store, current, assignmentstore.StatusFailed, "tracker work item was tombstoned")
		default:
			return nil, false, nil
		}
	})
}

// assignmentMayHaveBeenHandedOff selects a delivered, still-owned assignment
// whose bead has left in_progress without closing. Workflows that pass a
// finished bead on (to a review or batch status, or back to open) instead of
// closing it would otherwise keep the pane, the leases and the claim until the
// bead eventually closes, possibly hours later (ntm#407). Leaving in_progress
// alone is not proof: an agent may set its own bead to blocked while it waits.
// The caller still has to prove the claim moved away from ntm's actor.
func assignmentMayHaveBeenHandedOff(observed *assignmentstore.Assignment, trackerStatus string) bool {
	if observed == nil || observed.ClearState != assignmentstore.ClearStateNone || observed.PendingTerminalStatus != "" ||
		observed.DispatchState != assignmentstore.DispatchSent || strings.TrimSpace(observed.ClaimActor) == "" ||
		strings.TrimSpace(observed.PendingCompletionEventID) != "" ||
		(observed.Status != assignmentstore.StatusAssigned && observed.Status != assignmentstore.StatusWorking) {
		return false
	}
	switch trackerStatus {
	case "", "in_progress", "closed", "tombstone":
		return false
	default:
		return true
	}
}

// reconcileHandedOffAssignment retires a delivered assignment as completed
// once the tracker shows both that its bead left in_progress and that ntm's
// claim actor no longer holds it (the assignee was cleared or changed). Both
// are rechecked with an exact read under the bead's cleanup lock. Retirement
// releases the generation's leases and frees the pane; the claim release is
// owner-guarded, so a new assignee keeps the bead.
func (c *SessionCoordinator) reconcileHandedOffAssignment(ctx context.Context, store *assignmentstore.AssignmentStore, observed *assignmentstore.Assignment) (bool, error) {
	return c.reconcileTerminalAssignmentWith(ctx, store, observed, func(current *assignmentstore.Assignment) (*assignmentstore.Assignment, bool, error) {
		lookup := c.workItemDetailsFn
		if lookup == nil {
			lookup = func(ctx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
				return bv.GetBeadAssignmentDetailsContext(ctx, c.projectKey, beadID)
			}
		}
		details, err := bv.ReadForMutationContext(ctx, c.projectKey, func() (*bv.BeadAssignmentDetails, error) {
			return lookup(ctx, current.BeadID)
		})
		if err != nil {
			return nil, false, fmt.Errorf("read %s claim: %w", current.BeadID, err)
		}
		if details == nil || details.ID != current.BeadID {
			return nil, false, fmt.Errorf("read %s claim: tracker did not identify the assigned bead", current.BeadID)
		}
		status := strings.ToLower(strings.TrimSpace(details.Status))
		assignee := strings.TrimSpace(details.Assignee)
		if !assignmentMayHaveBeenHandedOff(current, status) || assignee == strings.TrimSpace(current.ClaimActor) ||
			(strings.TrimSpace(current.AgentName) != "" && strings.EqualFold(assignee, strings.TrimSpace(current.AgentName))) {
			// A worker adopting its registered name is not proof of a handoff.
			// Keep the generation and its leases until ownership is resolved.
			return nil, false, nil
		}
		if assignee != "" {
			switch status {
			case "open", "blocked", "deferred":
				// Known nonterminal states may carry a completed handoff.
			default:
				// A custom workflow status is safe only after the claim was
				// relinquished. An unknown foreign-owner state is not proof.
				return nil, false, nil
			}
		}
		return c.beginTerminalReconciliation(ctx, store, current, assignmentstore.StatusCompleted, "")
	})
}

func (c *SessionCoordinator) reconcileTerminalAssignment(ctx context.Context, store *assignmentstore.AssignmentStore, observed *assignmentstore.Assignment, terminalStatus assignmentstore.AssignmentStatus, terminalReason string) (bool, error) {
	return c.reconcileTerminalAssignmentWith(ctx, store, observed, func(current *assignmentstore.Assignment) (*assignmentstore.Assignment, bool, error) {
		return c.beginTerminalReconciliation(ctx, store, current, terminalStatus, terminalReason)
	})
}

func (c *SessionCoordinator) beginTerminalReconciliation(ctx context.Context, store *assignmentstore.AssignmentStore, current *assignmentstore.Assignment, status assignmentstore.AssignmentStatus, reason string) (*assignmentstore.Assignment, bool, error) {
	if c.completionEvents {
		return store.BeginTerminalReconciliationWithCompletionEventIfCurrent(ctx, current, status, reason)
	}
	return store.BeginTerminalReconciliationIfCurrent(ctx, current, status, reason)
}

// begin runs against the current generation under its external cleanup
// lock, before the terminal barrier is persisted. Once a barrier exists its
// recorded outcome owns retries, including retries after the proof disappears.
func (c *SessionCoordinator) reconcileTerminalAssignmentWith(ctx context.Context, store *assignmentstore.AssignmentStore, observed *assignmentstore.Assignment, begin func(*assignmentstore.Assignment) (*assignmentstore.Assignment, bool, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cleanupUnlock, err := store.AcquireExternalCleanupLock(ctx, observed.BeadID)
	if err != nil {
		return false, fmt.Errorf("lock terminal assignment %s external cleanup: %w", observed.BeadID, err)
	}
	defer cleanupUnlock()
	if err := store.LoadStrict(); err != nil {
		return false, fmt.Errorf("refresh terminal assignment %s external cleanup: %w", observed.BeadID, err)
	}
	current := store.Get(observed.BeadID)
	if !assignmentstore.SameAssignmentOwner(observed, current) {
		return false, nil
	}
	if current.ClearState == assignmentstore.ClearStateNone && current.DispatchState != assignmentstore.DispatchSending &&
		(current.Status == assignmentstore.StatusCompleted || current.Status == assignmentstore.StatusFailed) {
		// A competing watcher may already have consumed and acknowledged the
		// completion. Its cleared outbox is not proof an event was never made;
		// do not resurrect one from an older active assignment observation.
		return false, nil
	}
	if bound := current.ClosedCleanupProject(); bound != "" {
		project, err := worksource.ResolveBeadsProjectDir(c.projectKey)
		if err != nil {
			return false, err
		}
		if project != bound {
			return false, fmt.Errorf("terminal cleanup of %s belongs to project %q", current.BeadID, bound)
		}
	}
	var barrier *assignmentstore.Assignment
	var applied bool
	if current.PendingTerminalStatus == assignmentstore.StatusCompleted || current.PendingTerminalStatus == assignmentstore.StatusFailed {
		barrier, applied, err = c.beginTerminalReconciliation(ctx, store, current, current.PendingTerminalStatus, current.PendingTerminalReason)
	} else {
		barrier, applied, err = begin(current)
	}
	if err != nil {
		return false, fmt.Errorf("begin terminal reconciliation for %s: %w", observed.BeadID, err)
	}
	if !applied {
		return false, nil
	}
	leasesReleased := barrier
	if barrier.ClearState != assignmentstore.ClearStateLeasesReleased {
		if err := c.releaseTerminalAssignmentReservations(ctx, barrier); err != nil {
			if persistErr := store.RecordClearReleaseFailed(ctx, observed.BeadID, err); persistErr != nil {
				err = errors.Join(err, persistErr)
			}
			return false, fmt.Errorf("release terminal assignment %s reservations: %w", observed.BeadID, err)
		}
		leasesReleased, err = store.RecordClearLeasesReleased(ctx, observed.BeadID)
		if err != nil {
			return false, fmt.Errorf("record terminal assignment %s lease release: %w", observed.BeadID, err)
		}
	}
	manualClear := leasesReleased.HasPendingClosedBeadClear()
	claimReleased := leasesReleased
	if manualClear || !leasesReleased.TerminalClaimReleased {
		claimActor := strings.TrimSpace(leasesReleased.ClaimActor)
		if claimActor != "" {
			releaseClaim := c.releaseWorkItemClaimFn
			if releaseClaim == nil {
				releaseClaim = func(ctx context.Context, project, _, _ string) (bool, error) {
					return bv.ReleaseAssignmentBeadClaim(ctx, project, leasesReleased)
				}
			}
			_, err := releaseClaim(ctx, c.assignmentCleanupProject(leasesReleased), observed.BeadID, claimActor)
			if err = bv.CheckAssignmentClaimRelease(leasesReleased, err); err != nil {
				if persistErr := store.RecordClearReleaseFailed(ctx, observed.BeadID, err); persistErr != nil {
					err = errors.Join(err, persistErr)
				}
				return false, fmt.Errorf("release terminal assignment %s Beads claim: %w", observed.BeadID, err)
			}
		}
		if manualClear {
			if err := store.CompleteClear(ctx, observed.BeadID); err != nil {
				return false, fmt.Errorf("complete interrupted clear of %s: %w", observed.BeadID, err)
			}
			return true, nil
		}
		claimReleased, err = store.RecordTerminalClaimReleased(ctx, observed.BeadID)
		if err != nil {
			return false, fmt.Errorf("record terminal assignment %s claim release: %w", observed.BeadID, err)
		}
	}
	if err := store.CompleteTerminalReconciliation(ctx, observed.BeadID, claimReleased.PendingTerminalStatus, claimReleased.PendingTerminalReason); err != nil {
		return false, fmt.Errorf("complete terminal reconciliation for %s: %w", observed.BeadID, err)
	}
	return true, nil
}

func closedDispatchNeedsReservationInventory(current *assignmentstore.Assignment) bool {
	if current.ReservationState == assignmentstore.ReservationReleased {
		return false
	}
	noHandles := len(current.ReservationIDs) == 0 && len(current.ReservedPaths) == 0
	if current.IdempotencyKey == "" {
		return noHandles
	}
	if !current.ReservationRequired || len(current.ReservationRequested) > 0 || len(current.ReservationInputPaths) > 0 {
		return false
	}
	if assignmentstore.ReservationOutcomeNeedsReconciliation(current) {
		return true
	}
	return noHandles && current.ReservationState != assignmentstore.ReservationFailed &&
		(current.ReservationState != assignmentstore.ReservationPending || current.ReservationAttempts != 0)
}

func (c *SessionCoordinator) assignmentCleanupProject(current *assignmentstore.Assignment) string {
	if project := current.ClosedCleanupProject(); project != "" {
		return project
	}
	return c.projectKey
}

func (c *SessionCoordinator) releaseTerminalAssignmentReservations(ctx context.Context, current *assignmentstore.Assignment) error {
	if current == nil {
		return errors.New("assignment is required")
	}
	if closedDispatchNeedsReservationInventory(current) {
		if project := current.ClosedCleanupProject(); project != "" {
			manager := assignpkg.NewFileReservationManager(c.reservationClient, project)
			_, err := manager.ReleaseByBeadIdentity(ctx, current)
			return err
		}
		return current.CheckUnboundReservationInventory()
	}
	if !current.ReservationRequired && len(current.ReservationIDs) == 0 && len(current.ReservedPaths) == 0 {
		return nil
	}

	lease := coordinatorLeaseFromAssignment(current)
	if current.ClosedCleanupProject() != "" && current.IdempotencyKey == "" {
		if current.ReservationState == assignmentstore.ReservationReleased {
			return nil
		}
		if len(lease.Granted) == 0 {
			lease.Granted = lease.Requested
		}
		return c.releaseCoordinatorLease(ctx, current, lease)
	}
	switch current.ReservationState {
	case assignmentstore.ReservationReleased, assignmentstore.ReservationFailed:
		if !assignmentstore.ReservationOutcomeNeedsReconciliation(current) {
			return nil
		}
	case assignmentstore.ReservationPending:
		if current.ReservationAttempts == 0 {
			return nil
		}
	}

	if !assignmentstore.ReservationOutcomeNeedsReconciliation(current) {
		if len(lease.ReservationIDs) > 0 || len(lease.Granted) > 0 {
			return c.releaseCoordinatorLease(ctx, current, lease)
		}
		if current.ReservationState == assignmentstore.ReservationReserved {
			return fmt.Errorf("reservation for %s is marked reserved without durable release handles", current.BeadID)
		}
		return nil
	}

	requested, err := validateCoordinatorReservationPaths(lease.Requested)
	if err != nil {
		return fmt.Errorf("reconcile reservation for %s: %w", current.BeadID, err)
	}
	lease.Requested = requested
	port := &coordinatorAgentMailReservationPort{client: c.reservationClient, projectKey: agentmail.CanonicalProjectKey(c.assignmentCleanupProject(current))}
	reconciled, err := port.ReconcileReservation(ctx, assignmentstore.ReservationRequest{
		BeadID: current.BeadID, BeadTitle: current.BeadTitle, AgentName: lease.AgentName,
		Target: lease.Target, RequestedPaths: requested, TTL: time.Hour,
	}, lease)
	if err != nil {
		return fmt.Errorf("reconcile reservation for %s: %w", current.BeadID, err)
	}
	switch reconciled.State {
	case assignmentstore.ReservationReconciliationAbsent:
		return nil
	case assignmentstore.ReservationReconciliationReserved:
		if len(reconciled.Lease.ReservationIDs) == 0 && len(reconciled.Lease.Granted) == 0 {
			return fmt.Errorf("reconcile reservation for %s returned reserved without handles", current.BeadID)
		}
		return c.releaseCoordinatorLease(ctx, current, reconciled.Lease)
	case assignmentstore.ReservationReconciliationUnknown, "":
		return fmt.Errorf("reservation outcome remains unknown for %s", current.BeadID)
	default:
		return fmt.Errorf("invalid reservation reconciliation state %q for %s", reconciled.State, current.BeadID)
	}
}

func coordinatorLeaseFromAssignment(current *assignmentstore.Assignment) assignmentstore.LeaseReceipt {
	agentName := strings.TrimSpace(current.ReservationAgent)
	if agentName == "" {
		agentName = strings.TrimSpace(current.AgentName)
	}
	target := strings.TrimSpace(current.ReservationTarget)
	if target == "" {
		target = strings.TrimSpace(current.OccupancyKey)
	}
	requested := append([]string(nil), current.ReservationRequested...)
	if len(requested) == 0 {
		requested = append([]string(nil), current.ReservationInputPaths...)
	}
	return assignmentstore.LeaseReceipt{
		AgentName: agentName, Target: target, Requested: requested,
		Granted:        append([]string(nil), current.ReservedPaths...),
		ReservationIDs: append([]int(nil), current.ReservationIDs...),
		ExpiresAt:      current.ReservationExpiresAt,
	}
}

func (c *SessionCoordinator) releaseCoordinatorLease(ctx context.Context, current *assignmentstore.Assignment, lease assignmentstore.LeaseReceipt) error {
	if c.reservationClient == nil {
		return errors.New("agent mail reservation client is not configured")
	}
	manager := assignpkg.NewFileReservationManager(c.reservationClient, c.assignmentCleanupProject(current))
	_, err := manager.ReleaseExactForBead(ctx, current, lease.ReservationIDs, lease.Granted)
	return err
}

func filterOccupiedAgents(agents []*AgentState, activeAssignments []*assignmentstore.Assignment) ([]*AgentState, error) {
	occupiedTargets := make(map[string]struct{})
	for _, active := range activeAssignments {
		if active == nil {
			continue
		}
		target, err := assignmentstore.CanonicalPaneIdentity(active)
		if err != nil {
			return nil, fmt.Errorf("active assignment %s has noncanonical pane identity: %w", active.BeadID, err)
		}
		occupiedTargets[target] = struct{}{}
	}
	filtered := make([]*AgentState, 0, len(agents))
	for _, agent := range agents {
		if agent == nil {
			continue
		}
		if _, occupied := occupiedTargets[strings.TrimSpace(agent.PaneID)]; occupied {
			continue
		}
		filtered = append(filtered, agent)
	}
	return filtered, nil
}

// attemptAssignment attempts to assign work to an agent.
func (c *SessionCoordinator) attemptAssignment(ctx context.Context, assignment *WorkAssignment, rec *bv.TriageRecommendation) AssignmentResult {
	if c.mailClient == nil {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: "assignment delivery unavailable: agent mail client is not configured"}
	}
	if assignment == nil || rec == nil || rec.ID != assignment.BeadID {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: "assignment has no matching work recommendation"}
	}
	if assignment.AgentMailName == "" {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: "assignment delivery unavailable: agent has no agent-mail identity"}
	}

	// Triage ranks work but does not carry its description. Resolve the exact
	// live write set before creating an intent: file ownership commonly appears
	// only in the bead body, and a title can instead name read-only inputs.
	// Never let a missing body or a newly added operator gate turn into an
	// unreserved assignment. Pending recovery keeps its persisted write set.
	lookup := c.workItemDetailsFn
	if lookup == nil {
		lookup = func(ctx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
			return bv.GetBeadAssignmentDetailsContext(ctx, c.projectKey, beadID)
		}
	}
	details, err := bv.ReadForMutationContext(ctx, c.projectKey, func() (*bv.BeadAssignmentDetails, error) {
		return lookup(ctx, assignment.BeadID)
	})
	if err == nil {
		err = bv.ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, bv.BeadAssignmentAuthorization{
			BeadID: assignment.BeadID, AllowUnassignedOpen: true,
			AgentType: assignment.AgentType, LabelAgentTypes: c.labelAgentTypes,
		}, c.operatorGatedLabels)
	}
	if err != nil {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: fmt.Sprintf("read live assignment scope: %v", err)}
	}
	live := *rec
	live.Title, live.Type, live.Status, live.Priority = details.Title, liveIssueType(details.IssueType, rec.Type), details.Status, details.Priority
	live.Labels = append([]string(nil), details.Labels...)
	live.BlockedBy = append([]string(nil), details.BlockedBy...)
	if strings.TrimSpace(live.Type) == "" || !recommendationPassesSemanticGatesWithOperatorLabels(live, c.operatorGatedLabels) {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: "live assignment no longer identifies eligible implementation work"}
	}
	requestedPaths := assignpkg.ReservationPathsForProjectBead(c.projectKey, details.Title, details.Description)
	if assignpkg.DeclaresOwnedPaths(details.Description) {
		if len(requestedPaths) == 0 {
			return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: assignpkg.ErrOwnedSectionHasNoPaths.Error()}
		}
		// Explicit outputs may be new files in new directories. Their declared
		// scope must not disappear merely because it does not exist yet.
		requestedPaths, err = validateCoordinatorReservationPaths(requestedPaths)
		if err != nil {
			return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: fmt.Sprintf("validate owned assignment paths: %v", err)}
		}
	} else {
		requestedPaths = repositoryReservationPaths(c.projectKey, requestedPaths)
	}
	prepared := *assignment
	prepared.BeadTitle, prepared.Priority = details.Title, details.Priority
	prepared.FilesToReserve = append([]string(nil), requestedPaths...)
	assignment, rec = &prepared, &live

	idempotencyKey, err := assignmentstore.NewAssignmentIdempotencyKey()
	if err != nil {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), Error: err.Error()}
	}
	claimActor := assignmentstore.StableClaimActor(assignment.AgentMailName, idempotencyKey)
	body := c.formatAssignmentMessage(assignment, rec, claimActor)

	store, err := assignmentstore.LoadStoreStrict(c.session)
	if err != nil {
		return AssignmentResult{Assignment: safeCoordinatorWorkProjection(assignment), ClaimActor: claimActor, IdempotencyKey: idempotencyKey, Error: fmt.Sprintf("loading assignment ledger: %v", err)}
	}
	// Enrich the fresh intent before Execute records it, so the ledger holds
	// exactly the prompt the agent receives and recoverPendingAssignment
	// replays it without querying cass or cm again.
	prompt, cassInjection, memoryInjection := robot.EnrichAssignmentPrompt(ctx, robot.AssignmentPrompt{
		Prompt: body, Title: assignment.BeadTitle, Labels: rec.Labels, AgentType: assignment.AgentType,
		Session: c.session, ProjectDir: c.projectKey,
	}, c.promptContext)
	baseIntentSHA256 := ""
	if c.promptContext.Enabled() {
		baseIntentSHA256 = assignmentstore.PromptSHA256(body)
	}
	request := assignmentstore.AtomicRequest{
		BeadID:             assignment.BeadID,
		BeadTitle:          assignment.BeadTitle,
		Target:             assignment.AgentPaneID,
		OccupancyKey:       assignment.AgentPaneID,
		Pane:               assignment.AgentPaneIndex,
		AgentType:          assignment.AgentType,
		AgentName:          assignment.AgentMailName,
		Actor:              assignment.AgentMailName,
		Prompt:             prompt,
		IdempotencyKey:     idempotencyKey,
		BaseIntentSHA256:   baseIntentSHA256,
		RequireReservation: len(requestedPaths) > 0,
		RequestedPaths:     requestedPaths,
		ReservationTTL:     time.Hour,
	}
	result := c.executeAtomicAssignment(ctx, store, assignment, request)
	result.CASSInjection, result.MemoryInjection = cassInjection, memoryInjection
	return result
}

// repositoryReservationPaths keeps path-shaped prose out of Agent Mail
// reservations. Reservation candidates are extracted from free-text bead
// titles and bodies, so they include things that merely look like paths; a
// candidate only survives if it actually resolves inside the repository. For a
// glob, its literal prefix must resolve — that is the part that names a real
// place in the tree.
//
// Relative, in-tree paths only: an absolute path or one that escapes the root
// is never a reservation this coordinator may take (ntm#302).
func repositoryReservationPaths(projectKey string, candidates []string) []string {
	root := filepath.Clean(strings.TrimSpace(projectKey))
	if root == "" || root == "." {
		return nil
	}
	seen := make(map[string]struct{}, len(candidates))
	paths := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		candidate := filepath.Clean(strings.TrimSpace(raw))
		if candidate == "" || candidate == "." || filepath.IsAbs(candidate) {
			continue
		}
		if candidate == ".." || strings.HasPrefix(candidate, ".."+string(filepath.Separator)) {
			continue
		}
		prefix := candidate
		if wildcard := strings.IndexAny(prefix, "*?["); wildcard >= 0 {
			prefix = strings.TrimRight(prefix[:wildcard], string(filepath.Separator))
			if prefix == "" {
				prefix = "."
			}
		}
		// The path itself, or — for a file the bead asks the agent to CREATE —
		// its parent directory, must exist in the repository. Requiring the
		// file itself would silently drop reservations for new files.
		if !pathExistsUnder(root, prefix) && !pathExistsUnder(root, filepath.Dir(prefix)) {
			continue
		}
		candidate = filepath.ToSlash(candidate)
		if _, duplicate := seen[candidate]; duplicate {
			continue
		}
		seen[candidate] = struct{}{}
		paths = append(paths, candidate)
	}
	return paths
}

func pathExistsUnder(root, relative string) bool {
	if relative == "" || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	_, err := os.Stat(filepath.Join(root, relative))
	return err == nil
}

func (c *SessionCoordinator) executeAtomicAssignment(ctx context.Context, store *assignmentstore.AssignmentStore, work *WorkAssignment, request assignmentstore.AtomicRequest) AssignmentResult {
	result := AssignmentResult{
		Assignment: safeCoordinatorWorkProjection(work), ClaimActor: assignmentstore.StableClaimActor(request.Actor, request.IdempotencyKey),
		IdempotencyKey: request.IdempotencyKey,
	}
	if c.mailClient == nil {
		result.Error = "assignment delivery unavailable: agent mail client is not configured"
		return result
	}
	if strings.TrimSpace(request.AgentName) == "" {
		result.Error = "assignment delivery unavailable: agent has no agent-mail identity"
		return result
	}
	atomicCoordinator := c.newAtomicAssignmentCoordinator(store)
	if c.atomicCoordinatorFactory != nil {
		atomicCoordinator = c.atomicCoordinatorFactory(store)
	}
	request.MailThread = coordinatorAssignmentThread(request.IdempotencyKey)
	atomicResult, err := atomicCoordinator.Execute(ctx, request)
	if coordinatorAtomicRecordMatchesRequest(atomicResult.Assignment, request) {
		result.Assignment = coordinatorWorkAssignmentFromRecord(atomicResult.Assignment)
	}
	result.Reservations = append([]string(nil), atomicResult.Lease.Granted...)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.MessageSent = atomicResult.Sent
	result.Success = atomicResult.Sent
	return result
}

func coordinatorAtomicRecordMatchesRequest(recorded *assignmentstore.Assignment, request assignmentstore.AtomicRequest) bool {
	return recorded != nil && recorded.BeadID == request.BeadID &&
		strings.TrimSpace(recorded.IdempotencyKey) != "" && recorded.IdempotencyKey == request.IdempotencyKey
}

func safeCoordinatorWorkProjection(work *WorkAssignment) *WorkAssignment {
	if work == nil {
		return nil
	}
	copy := *work
	copy.BeadTitle = ""
	copy.FilesToReserve = nil
	return &copy
}

type coordinatorReservationClient interface {
	EnsureProject(context.Context, string) (*agentmail.Project, error)
	ReservePaths(context.Context, agentmail.FileReservationOptions) (*agentmail.ReservationResult, error)
	ListReservations(context.Context, string, string, bool) ([]agentmail.FileReservation, error)
	ReleaseReservations(context.Context, string, string, []string, []int) (*agentmail.ReleaseReservationsResult, error)
	RenewReservations(context.Context, agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error)
}

type coordinatorAgentMailReservationPort struct {
	client     coordinatorReservationClient
	projectKey string
}

func (p *coordinatorAgentMailReservationPort) Reserve(ctx context.Context, req assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
	lease := assignmentstore.LeaseReceipt{
		AgentName: req.AgentName,
		Target:    req.Target,
		Requested: append([]string(nil), req.RequestedPaths...),
	}
	if len(req.RequestedPaths) == 0 {
		return lease, nil
	}
	if p == nil || p.client == nil {
		return lease, assignmentstore.GuaranteeNoReservation(errors.New("agent mail reservation client is not configured"))
	}
	requested, err := validateCoordinatorReservationPaths(req.RequestedPaths)
	if err != nil {
		return lease, assignmentstore.GuaranteeNoReservation(err)
	}
	lease.Requested = append([]string(nil), requested...)
	projectID, err := p.ensureProject(ctx)
	if err != nil {
		return lease, assignmentstore.GuaranteeNoReservation(err)
	}

	ttlSeconds := int(req.TTL.Seconds())
	if ttlSeconds < 60 {
		ttlSeconds = 3600
	}
	reserved, reserveErr := p.client.ReservePaths(ctx, agentmail.FileReservationOptions{
		ProjectKey: p.projectKey,
		AgentName:  req.AgentName,
		Paths:      requested,
		TTLSeconds: ttlSeconds,
		Exclusive:  true,
		Reason:     fmt.Sprintf("bead assignment: %s", req.BeadID),
	})
	if reserved == nil {
		if reserveErr != nil {
			return lease, reserveErr
		}
		return lease, assignmentstore.GuaranteeNoReservation(errors.New("agent mail returned no reservation result"))
	}

	requestedSet := make(map[string]struct{}, len(requested))
	for _, path := range requested {
		requestedSet[path] = struct{}{}
	}
	seenPaths := make(map[string]struct{}, len(reserved.Granted))
	seenIDs := make(map[int]struct{}, len(reserved.Granted))
	expectedReason := fmt.Sprintf("bead assignment: %s", req.BeadID)
	now := time.Now().UTC()
	var validationErrors []error
	for _, granted := range reserved.Granted {
		if granted.ID > 0 {
			if _, duplicate := seenIDs[granted.ID]; duplicate {
				validationErrors = append(validationErrors, fmt.Errorf("agent mail repeated reservation ID %d", granted.ID))
			} else {
				seenIDs[granted.ID] = struct{}{}
				lease.ReservationIDs = append(lease.ReservationIDs, granted.ID)
			}
		}
		expiresAt := granted.ExpiresTS.Time
		if granted.ID <= 0 || granted.ProjectID != projectID || granted.AgentName != req.AgentName || granted.Reason != expectedReason || !granted.Exclusive ||
			granted.ReleasedTS != nil || expiresAt.IsZero() || !expiresAt.After(now) {
			validationErrors = append(validationErrors, fmt.Errorf("agent mail returned invalid reservation receipt for %q", granted.PathPattern))
			continue
		}
		if _, expected := requestedSet[granted.PathPattern]; !expected {
			validationErrors = append(validationErrors, fmt.Errorf("agent mail granted unexpected path %q", granted.PathPattern))
			continue
		}
		if _, duplicate := seenPaths[granted.PathPattern]; duplicate {
			validationErrors = append(validationErrors, fmt.Errorf("agent mail granted path %q more than once", granted.PathPattern))
			continue
		}
		seenPaths[granted.PathPattern] = struct{}{}
		lease.Granted = append(lease.Granted, granted.PathPattern)
		if lease.ExpiresAt == nil || expiresAt.Before(*lease.ExpiresAt) {
			lease.ExpiresAt = &expiresAt
		}
	}
	sort.Ints(lease.ReservationIDs)
	if len(validationErrors) > 0 || reserveErr != nil {
		return lease, errors.Join(append(validationErrors, reserveErr)...)
	}
	if len(reserved.Conflicts) > 0 {
		conflictErr := fmt.Errorf("file reservation conflicts for %s", req.BeadID)
		if len(lease.ReservationIDs) == 0 {
			return lease, assignmentstore.GuaranteeNoReservation(conflictErr)
		}
		return lease, conflictErr
	}
	if len(seenPaths) != len(requestedSet) {
		grantErr := fmt.Errorf("agent mail granted %d of %d requested paths", len(seenPaths), len(requestedSet))
		if len(lease.ReservationIDs) == 0 {
			return lease, assignmentstore.GuaranteeNoReservation(grantErr)
		}
		return lease, grantErr
	}
	sort.Strings(lease.Granted)
	sort.Ints(lease.ReservationIDs)
	return lease, nil
}

func (p *coordinatorAgentMailReservationPort) ReconcileReservation(ctx context.Context, req assignmentstore.ReservationRequest, _ assignmentstore.LeaseReceipt) (assignmentstore.ReservationReconciliation, error) {
	if p == nil || p.client == nil {
		return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown}, errors.New("agent mail reservation client is not configured")
	}
	requested, err := validateCoordinatorReservationPaths(req.RequestedPaths)
	if err != nil {
		return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown}, err
	}
	projectID, err := p.ensureProject(ctx)
	if err != nil {
		return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown}, err
	}
	reservations, err := p.client.ListReservations(ctx, p.projectKey, req.AgentName, false)
	if err != nil {
		return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown}, err
	}

	requestedSet := make(map[string]struct{}, len(requested))
	for _, path := range requested {
		requestedSet[path] = struct{}{}
	}
	lease := assignmentstore.LeaseReceipt{
		AgentName: req.AgentName,
		Target:    req.Target,
		Requested: append([]string(nil), requested...),
	}
	seen := make(map[string]struct{}, len(requested))
	seenIDs := make(map[int]struct{}, len(requested))
	reason := fmt.Sprintf("bead assignment: %s", req.BeadID)
	now := time.Now().UTC()
	for _, reservation := range reservations {
		if reservation.ReleasedTS != nil || reservation.AgentName != req.AgentName || reservation.Reason != reason {
			continue
		}
		if _, wanted := requestedSet[reservation.PathPattern]; !wanted {
			continue
		}
		if reservation.ID > 0 {
			if _, duplicate := seenIDs[reservation.ID]; duplicate {
				sort.Ints(lease.ReservationIDs)
				return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown, Lease: lease}, nil
			}
			seenIDs[reservation.ID] = struct{}{}
			lease.ReservationIDs = append(lease.ReservationIDs, reservation.ID)
		}
		expiresAt := reservation.ExpiresTS.Time
		if reservation.ID <= 0 || reservation.ProjectID != projectID || !reservation.Exclusive ||
			expiresAt.IsZero() || !expiresAt.After(now) {
			sort.Ints(lease.ReservationIDs)
			return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationUnknown, Lease: lease}, nil
		}
		if _, duplicate := seen[reservation.PathPattern]; !duplicate {
			seen[reservation.PathPattern] = struct{}{}
			lease.Granted = append(lease.Granted, reservation.PathPattern)
		}
		if lease.ExpiresAt == nil || expiresAt.Before(*lease.ExpiresAt) {
			lease.ExpiresAt = &expiresAt
		}
	}
	if len(seen) == 0 {
		return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationAbsent}, nil
	}
	sort.Strings(lease.Granted)
	sort.Ints(lease.ReservationIDs)
	// Any exact durable handle proves a lease exists. The atomic coordinator
	// validates completeness and persists partial grants as release-required.
	return assignmentstore.ReservationReconciliation{State: assignmentstore.ReservationReconciliationReserved, Lease: lease}, nil
}

func (p *coordinatorAgentMailReservationPort) ensureProject(ctx context.Context) (int, error) {
	if p == nil || p.client == nil {
		return 0, errors.New("agent mail reservation client is not configured")
	}
	project, err := p.client.EnsureProject(ctx, p.projectKey)
	if err != nil {
		return 0, fmt.Errorf("ensure Agent Mail project %q: %w", p.projectKey, err)
	}
	return validatedCoordinatorAgentMailProjectID(project, p.projectKey)
}

func validatedCoordinatorAgentMailProjectID(project *agentmail.Project, projectKey string) (int, error) {
	if project == nil || project.ID <= 0 {
		return 0, fmt.Errorf("ensure Agent Mail project %q returned no durable project ID", projectKey)
	}
	expectedKey := strings.TrimSpace(projectKey)
	if expectedKey == "" {
		return 0, errors.New("agent-mail project binding requires a non-empty project key")
	}
	// Symlink-equivalent compare: Agent Mail canonicalizes project paths, so
	// the returned human key may be the resolved form of a symlinked key
	// (GH#239). Fail-closed semantics are preserved for genuinely different
	// directories.
	if humanKey := strings.TrimSpace(project.HumanKey); !agentmail.ProjectKeysEquivalent(humanKey, expectedKey) {
		return 0, fmt.Errorf("agent-mail project binding mismatch: got %q, want %q", humanKey, projectKey)
	}
	return project.ID, nil
}

func validateCoordinatorReservationPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, assignmentstore.ErrReservationPathsRequired
	}
	result := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			return nil, assignmentstore.ErrReservationPathsRequired
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, fmt.Errorf("duplicate reservation path %q", path)
		}
		seen[path] = struct{}{}
		result = append(result, path)
	}
	return result, nil
}

func (c *SessionCoordinator) newAtomicAssignmentCoordinator(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
	operatorGatedLabels := append([]string(nil), c.operatorGatedLabels...)
	claimBeadForAssignment := bv.ClaimBeadForAssignmentWithOperatorGatedLabels
	if c.claimBeadForAssignmentFn != nil {
		claimBeadForAssignment = c.claimBeadForAssignmentFn
	}
	claimPort := assignmentstore.ClaimFunc(func(ctx context.Context, beadID, actor string) (assignmentstore.ClaimReceipt, error) {
		claim, err := claimBeadForAssignment(ctx, c.projectKey, beadID, actor, operatorGatedLabels)
		if err != nil {
			switch {
			case errors.Is(err, bv.ErrBeadAssignmentIneligible):
				return assignmentstore.ClaimReceipt{}, fmt.Errorf("%w: %v", assignmentstore.ErrClaimIneligible, err)
			case errors.Is(err, bv.ErrBeadAlreadyClaimed):
				return assignmentstore.ClaimReceipt{}, fmt.Errorf("%w: %v", assignmentstore.ErrClaimConflict, err)
			}
			return assignmentstore.ClaimReceipt{}, err
		}
		return assignmentstore.ClaimReceipt{
			BeadID: claim.ID, Actor: claim.Actor, Status: claim.Status, ClaimedAt: claim.ClaimedAt,
		}, nil
	})
	reservationPort := &coordinatorAgentMailReservationPort{client: c.reservationClient, projectKey: agentmail.CanonicalProjectKey(c.projectKey)}
	dispatchPort := assignmentstore.DispatchFunc(func(ctx context.Context, req assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
		started := time.Now()
		project, err := c.mailClient.EnsureProject(ctx, c.projectKey)
		if err != nil {
			return assignmentstore.DispatchReceipt{Duration: time.Since(started)}, assignmentstore.GuaranteeNoActuation(
				fmt.Errorf("ensure Agent Mail dispatch project: %w", err),
			)
		}
		projectID, projectErr := validatedCoordinatorAgentMailProjectID(project, c.projectKey)
		if projectErr != nil {
			return assignmentstore.DispatchReceipt{Duration: time.Since(started)}, assignmentstore.GuaranteeNoActuation(
				fmt.Errorf("validate Agent Mail dispatch project: %w", projectErr),
			)
		}
		subject := coordinatorAssignmentSubject(req.BeadID)
		sent, err := c.mailClient.SendSessionMessage(ctx, c.session, agentmail.SendMessageOptions{
			ProjectKey:  c.projectKey,
			SenderName:  c.agentName,
			To:          []string{req.AgentName},
			Subject:     subject,
			BodyMD:      req.Prompt,
			ThreadID:    req.MailThread,
			Importance:  "normal",
			AckRequired: true,
		})
		receipt := assignmentstore.DispatchReceipt{Duration: time.Since(started)}
		if err != nil {
			// An explicit MCP tool-level rejection is a completed negative
			// response: the server received the request and refused to send.
			// Mark it as guaranteed no-actuation so the atomic ledger returns
			// the assignment from sending back to pending (retryable) instead
			// of stranding the bead and pane behind a permanent
			// dispatch_state="sending" barrier. Timeouts and transport
			// failures stay outcome-unknown to preserve at-most-once delivery.
			return receipt, coordinatorMailDispatchError(err)
		}
		deliveryID, receiptErr := validatedAgentMailDeliveryID(
			sent, c.projectKey, projectID, c.agentName, req.AgentName, subject, req.Prompt,
		)
		if receiptErr != nil {
			return receipt, receiptErr
		}
		receipt.DeliveryID = deliveryID
		return receipt, nil
	})
	preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, req assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
		loaded, err := config.LoadMerged(c.projectKey, config.DefaultPath())
		if err != nil {
			return assignmentstore.PromptPreflightResult{}, fmt.Errorf("load redaction policy: %w", err)
		}
		redactionConfig := loaded.Redaction.ToRedactionLibConfig()
		titleResult := redaction.ScanAndRedact(req.BeadTitle, redactionConfig)
		if titleResult.Blocked {
			return assignmentstore.PromptPreflightResult{}, fmt.Errorf("redaction policy blocked assignment title (%d findings)", len(titleResult.Findings))
		}
		for _, requestedPath := range req.RequestedPaths {
			pathResult := redaction.ScanAndRedact(requestedPath, redactionConfig)
			if len(pathResult.Findings) > 0 {
				return assignmentstore.PromptPreflightResult{}, fmt.Errorf("redaction policy blocked assignment reservation path (%d findings)", len(pathResult.Findings))
			}
		}
		dispatchResult := redaction.ScanAndRedact(req.Prompt, redactionConfig)
		if dispatchResult.Blocked {
			return assignmentstore.PromptPreflightResult{}, fmt.Errorf("redaction policy blocked assignment prompt (%d findings)", len(dispatchResult.Findings))
		}
		durableConfig := redactionConfig.DeepCopy()
		durableConfig.Mode = redaction.ModeRedact
		durablePrompt := redaction.ScanAndRedact(req.Prompt, durableConfig).Output
		durableTitle := redaction.ScanAndRedact(req.BeadTitle, durableConfig).Output
		return assignmentstore.PromptPreflightResult{
			// Agent Mail is an external durable transport. Never send a raw
			// credential merely because the local display policy is configured
			// as off; use the same forced-redacted value persisted in the ledger.
			DispatchPrompt: durablePrompt,
			DurablePrompt:  durablePrompt,
			DurableTitle:   durableTitle,
		}, nil
	})
	readLiveDetails := func(detailsCtx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		var (
			details *bv.BeadAssignmentDetails
			err     error
		)
		if c.workItemDetailsFn != nil {
			details, err = c.workItemDetailsFn(detailsCtx, beadID)
		} else {
			details, err = bv.GetBeadAssignmentDetailsContext(detailsCtx, c.projectKey, beadID)
		}
		if err != nil {
			return nil, err
		}
		if details == nil {
			return nil, errors.New("live work-item details are missing")
		}
		return details, nil
	}
	labelAgentTypes := c.labelAgentTypes
	authorizeLiveDetails := func(details *bv.BeadAssignmentDetails, request assignmentstore.AssignmentEligibilityAuthorizationRequest, routing assignmentstore.LabelAgentTypes) error {
		err := bv.ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, bv.BeadAssignmentAuthorization{
			BeadID: request.BeadID, ExpectedAssignee: request.ClaimActor,
			AllowUnassignedOpen:  request.AllowUnassignedOpen,
			AllowOwnedOpen:       request.AllowOwnedOpen,
			AllowOwnedInProgress: request.AllowOwnedInProgress,
			AgentType:            request.AgentType,
			LabelAgentTypes:      routing,
		}, operatorGatedLabels)
		if errors.Is(err, bv.ErrBeadAssignmentIneligible) {
			return fmt.Errorf("%w: %v", assignmentstore.ErrClaimIneligible, err)
		}
		return err
	}
	replacementAuthorization := assignmentstore.WorkingReplacementAuthorizationFunc(func(ctx context.Context, beadID string) (assignmentstore.WorkingReplacementAuthorization, error) {
		details, err := readLiveDetails(ctx, beadID)
		if err != nil {
			return assignmentstore.WorkingReplacementAuthorization{}, err
		}
		// Ownership proof for the working generation only; the new
		// generation's own eligibility check applies label routing.
		if err := authorizeLiveDetails(details, assignmentstore.AssignmentEligibilityAuthorizationRequest{
			BeadID: beadID, ClaimActor: details.Assignee, AllowOwnedInProgress: true,
		}, nil); err != nil {
			return assignmentstore.WorkingReplacementAuthorization{}, err
		}
		return assignmentstore.WorkingReplacementAuthorization{
			Status: details.Status, Assignee: details.Assignee,
		}, nil
	})
	return assignmentstore.NewAtomicCoordinator(store, claimPort, reservationPort, dispatchPort, preflight).
		WithWorkItemStatusPort(assignmentstore.WorkItemStatusFunc(func(statusCtx context.Context, beadID string) (string, error) {
			return bv.GetBeadStatusContext(statusCtx, c.projectKey, beadID)
		})).
		WithAssignmentEligibilityAuthorizationPort(assignmentstore.AssignmentEligibilityAuthorizationFunc(
			func(detailsCtx context.Context, request assignmentstore.AssignmentEligibilityAuthorizationRequest) error {
				details, err := readLiveDetails(detailsCtx, request.BeadID)
				if err != nil {
					return err
				}
				return authorizeLiveDetails(details, request, labelAgentTypes)
			},
		)).
		WithWorkingReplacementAuthorizationPort(replacementAuthorization)
}

// coordinatorMailDispatchError classifies an Agent Mail send failure for the
// atomic dispatch ledger. Only a typed tool-level rejection proves the server
// did not deliver; everything else (timeout, transport, decode) remains
// outcome-unknown.
func coordinatorMailDispatchError(err error) error {
	if err != nil && agentmail.IsToolRejection(err) {
		return assignmentstore.GuaranteeNoActuation(err)
	}
	return err
}

func validatedAgentMailDeliveryID(sent *agentmail.SendResult, projectKey string, projectID int, senderName, agentName, subject, body string) (string, error) {
	if sent == nil {
		return "", errors.New("agent mail returned no delivery result")
	}
	if sent.Count != 1 || len(sent.Deliveries) != 1 {
		return "", fmt.Errorf("agent mail returned count=%d deliveries=%d, want exactly one", sent.Count, len(sent.Deliveries))
	}
	payload := sent.Deliveries[0].Payload
	if payload == nil || payload.ID <= 0 {
		return "", errors.New("agent mail returned no concrete delivery receipt")
	}
	if sent.Deliveries[0].Project != projectKey {
		return "", fmt.Errorf("agent mail delivery project %q does not match %q", sent.Deliveries[0].Project, projectKey)
	}
	if payload.ProjectID != projectID {
		return "", fmt.Errorf("agent mail delivery project ID %d does not match %d", payload.ProjectID, projectID)
	}
	if payload.From != senderName {
		return "", fmt.Errorf("agent mail delivery sender %q does not match %q", payload.From, senderName)
	}
	if len(payload.To) != 1 || payload.To[0] != agentName {
		return "", fmt.Errorf("agent mail delivery recipients %v do not match [%s]", payload.To, agentName)
	}
	if payload.Subject != subject {
		return "", errors.New("agent mail delivery subject does not match the prepared assignment")
	}
	if payload.BodyMD != body {
		return "", errors.New("agent mail delivery body does not match the prepared assignment")
	}
	if payload.Importance != "normal" || !payload.AckRequired {
		return "", errors.New("agent mail delivery policy does not match the prepared assignment")
	}
	return fmt.Sprintf("%d", payload.ID), nil
}

// formatAssignmentMessage formats a work assignment message.
func (c *SessionCoordinator) formatAssignmentMessage(assignment *WorkAssignment, rec *bv.TriageRecommendation, claimActor ...string) string {
	var sb strings.Builder

	sb.WriteString("# Work Assignment\n\n")
	sb.WriteString(fmt.Sprintf("**Bead:** %s\n", assignment.BeadID))
	sb.WriteString(fmt.Sprintf("**Title:** %s\n", assignment.BeadTitle))
	sb.WriteString(fmt.Sprintf("**Priority:** P%d\n", assignment.Priority))
	sb.WriteString(fmt.Sprintf("**Score:** %.2f\n\n", assignment.Score))

	if len(rec.Reasons) > 0 {
		sb.WriteString("## Why This Task\n\n")
		for _, reason := range rec.Reasons {
			sb.WriteString(fmt.Sprintf("- %s\n", reason))
		}
		sb.WriteString("\n")
	}

	if len(rec.UnblocksIDs) > 0 {
		sb.WriteString("## Impact\n\n")
		sb.WriteString(fmt.Sprintf("Completing this will unblock %d other tasks:\n", len(rec.UnblocksIDs)))
		for _, id := range rec.UnblocksIDs {
			if sb.Len() > 1500 {
				sb.WriteString("- ...\n")
				break
			}
			sb.WriteString(fmt.Sprintf("- %s\n", id))
		}
		sb.WriteString("\n")
	}

	if len(assignment.FilesToReserve) > 0 {
		sb.WriteString("## Reserved Files\n\n")
		for _, path := range assignment.FilesToReserve {
			sb.WriteString(fmt.Sprintf("- `%s`\n", path))
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## Instructions\n\n")
	sb.WriteString("1. Review the bead with `br show " + assignment.BeadID + "`\n")
	if len(claimActor) > 0 && strings.TrimSpace(claimActor[0]) != "" {
		sb.WriteString("2. NTM already claimed this bead atomically as `" + claimActor[0] + "`; do not claim it again\n")
	} else {
		sb.WriteString("2. Verify the bead is assigned to you before editing\n")
	}
	if len(assignment.FilesToReserve) > 0 {
		sb.WriteString("3. Verify the listed file reservations before editing\n")
	} else {
		sb.WriteString("3. Reserve any files you need to edit before changing them\n")
	}
	sb.WriteString("4. Implement and test\n")
	sb.WriteString("5. Close with `br close " + assignment.BeadID + "`\n")
	sb.WriteString("6. Commit with `.beads/` changes\n\n")

	sb.WriteString("Please acknowledge this message when you begin work.\n")

	return sb.String()
}

// ScoreAndSelectAssignments fills the most feasible higher-priority work before
// optimizing total score, with each agent and task used at most once. Semantic
// gates remain in force, and the original scored records carry all dispatch
// metadata. AssignWork calls this planner every auto-assignment cycle (bd-v394r).
func ScoreAndSelectAssignments(
	idleAgents []*AgentState,
	recommendations []bv.TriageRecommendation,
	config ScoreConfig,
	existingReservations map[string][]string, // agent -> reserved file patterns
) []ScoredAssignment {
	if len(idleAgents) == 0 || len(recommendations) == 0 {
		return nil
	}

	var candidates []ScoredAssignment
	var edges []assignmentMatchEdge
	priorities := make(map[string]int, len(recommendations))

	agents := make([]*AgentState, 0, len(idleAgents))
	for _, agent := range idleAgents {
		if agent != nil && strings.TrimSpace(agent.PaneID) != "" {
			agents = append(agents, agent)
		}
	}
	contextUsages := planAgentContextUsages(agents)

	// Score all eligible agent-task combinations before selecting a batch.
	for agentIndex, agent := range agents {
		for i := range recommendations {
			rec := &recommendations[i]

			// Skip dependency- or operator-gated items even when a stale triage
			// payload ranked them highly.
			if !recommendationPassesSemanticGates(*rec) {
				continue
			}
			if !config.LabelAgentTypes.Requirement(rec.Labels).Allows(tmux.AgentType(agent.AgentType)) {
				continue
			}

			scored := scoreAssignment(agent, rec, config, existingReservations, contextUsages[agentIndex])
			edge := assignmentMatchEdge{agentID: agent.PaneID, taskID: rec.ID, score: scored.TotalScore}
			if validAssignmentMatchEdge(edge) {
				candidates = append(candidates, scored)
				edges = append(edges, edge)
				priorities[rec.ID] = rec.Priority
			}
		}
	}

	var selected []ScoredAssignment
	for _, index := range maximumWeightAssignment(edges, priorities) {
		selected = append(selected, candidates[index])
	}
	// Only the selected batch needs ordering, not every A*T candidate.
	// The solver supplies canonical identity order as the tie-break baseline.
	sortScoredAssignments(selected)
	return selected
}

// sortScoredAssignments dispatches higher-priority work first, retaining score
// and canonical identity order within each priority tier.
func sortScoredAssignments(candidates []ScoredAssignment) {
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Assignment.Priority != candidates[j].Assignment.Priority {
			return candidates[i].Assignment.Priority < candidates[j].Assignment.Priority
		}
		return candidates[i].TotalScore > candidates[j].TotalScore
	})
}

// planAgentContextUsages returns the context usage, in percent, to score for
// each agent of one assignment plan, in order. Each agent's reading goes
// through status.AgentStatus.ContextUsageFraction, so an agent that reported
// nothing about its context (Claude Code prints no gauge) is unknown rather
// than 0% used, and a low-context warning counts for the level it certifies.
// assign.PlanContextUsages then scores an unknown agent at the mean of the
// plan's measured agents, so it can neither win work for being unmeasured nor
// lose it, as on the CLI and robot assign paths (bd-c9zvh).
func planAgentContextUsages(agents []*AgentState) []float64 {
	readings := make([]assignpkg.ContextReading, len(agents))
	for i, agent := range agents {
		usage, reported := contextUsageFraction(agent.ContextUsage, agent.ContextSource)
		readings[i] = assignpkg.ContextReading{Usage: usage, Unknown: !reported}
	}
	usages := assignpkg.PlanContextUsages(readings)
	for i := range usages {
		usages[i] *= 100
	}
	return usages
}

// contextUsageFraction reads a coordinator agent's observed context usage
// (percent) and source with status.AgentStatus.ContextUsageFraction: the
// fraction of the window in use, and false when the agent reported nothing.
func contextUsageFraction(usage float64, source status.ContextSource) (float64, bool) {
	return status.AgentStatus{ContextUsage: usage, ContextSource: source}.ContextUsageFraction()
}

// scoreAssignment computes the score for a single agent-task pairing.
// contextUsage is the agent's planned context usage in percent, from
// planAgentContextUsages, never its raw ContextUsage: that reads 0 when the
// agent reported nothing about its context.
func scoreAssignment(
	agent *AgentState,
	rec *bv.TriageRecommendation,
	config ScoreConfig,
	existingReservations map[string][]string,
	contextUsage float64,
) ScoredAssignment {
	breakdown := AssignmentScoreBreakdown{
		BaseScore: rec.Score,
	}

	// Agent type matching
	if config.UseAgentProfiles {
		breakdown.AgentTypeBonus = computeAgentTypeBonus(agent.AgentType, rec)
	}

	// Profile-based routing bonuses
	if config.UseAgentProfiles && agent.Profile != nil {
		// Extract task tags from title and any available description
		taskTags := ExtractTaskTags(rec.Title, "")

		// Compute profile tag bonus based on tag overlap
		tagWeight := config.ProfileTagBoostWeight
		if tagWeight == 0 {
			tagWeight = 0.15 // Default 15% weight
		}
		breakdown.ProfileTagBonus = computeProfileTagBonus(agent.Profile, taskTags, tagWeight)

		// Extract mentioned files from task title
		mentionedFiles := ExtractMentionedFiles(rec.Title, "")

		// Compute focus pattern bonus based on file pattern matching
		patternWeight := config.FocusPatternBoostWeight
		if patternWeight == 0 {
			patternWeight = 0.10 // Default 10% weight
		}
		breakdown.FocusPatternBonus = computeFocusPatternBonus(agent.Profile, mentionedFiles, patternWeight)
	}

	// Critical path bonus
	if config.PreferCriticalPath && rec.Breakdown != nil {
		breakdown.CriticalPathBonus = computeCriticalPathBonus(rec.Breakdown)
	}

	// File overlap penalty
	// Note: computeFileOverlapPenalty falls back to agent.Reservations if map is nil
	if config.PenalizeFileOverlap {
		breakdown.FileOverlapPenalty = computeFileOverlapPenalty(agent, existingReservations)
	}

	// Context/budget penalty
	// Note: contextUsage is in percentage scale (0-100), not ratio (0-1)
	if config.BudgetAware {
		threshold := config.ContextThreshold
		if threshold == 0 {
			threshold = 80 // 80% threshold (percentage scale)
		}
		breakdown.ContextPenalty = computeContextPenalty(contextUsage, threshold)
	}

	totalScore := breakdown.BaseScore +
		breakdown.AgentTypeBonus +
		breakdown.CriticalPathBonus +
		breakdown.ProfileTagBonus +
		breakdown.FocusPatternBonus -
		breakdown.FileOverlapPenalty -
		breakdown.ContextPenalty

	return ScoredAssignment{
		Assignment: &WorkAssignment{
			BeadID:         rec.ID,
			BeadTitle:      rec.Title,
			AgentPaneID:    agent.PaneID,
			AgentPaneIndex: agent.PaneIndex,
			AgentMailName:  agent.AgentMailName,
			AgentType:      agent.AgentType,
			AssignedAt:     time.Now(),
			Priority:       rec.Priority,
			Score:          totalScore,
			FilesToReserve: ExtractMentionedFiles(rec.Title, strings.Join(rec.Reasons, " ")),
		},
		Recommendation: rec,
		Agent:          agent,
		TotalScore:     totalScore,
		ScoreBreakdown: breakdown,
	}
}

// computeAgentTypeBonus returns a bonus based on agent-task compatibility.
// Claude (cc) is better for complex tasks (epics, features), Codex (cod) for quick fixes.
func computeAgentTypeBonus(agentType string, rec *bv.TriageRecommendation) float64 {
	taskComplexity := estimateTaskComplexity(rec)

	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		// Claude excels at complex, multi-step work
		if taskComplexity >= 0.7 {
			return 0.15 // 15% bonus for complex tasks
		} else if taskComplexity <= 0.3 {
			return -0.05 // Small penalty for simple tasks (overkill)
		}
	case agent.AgentTypeCodex:
		// Codex is great for quick, focused fixes
		if taskComplexity <= 0.3 {
			return 0.15 // 15% bonus for simple tasks
		} else if taskComplexity >= 0.7 {
			return -0.1 // Penalty for complex tasks
		}
	case agent.AgentTypeGemini, agent.AgentTypeAntigravity:
		// Gemini (and its successor Antigravity) are balanced
		if taskComplexity >= 0.4 && taskComplexity <= 0.6 {
			return 0.05 // Small bonus for medium complexity
		}
	}

	return 0
}

// estimateTaskComplexity returns a 0-1 score based on task characteristics.
func estimateTaskComplexity(rec *bv.TriageRecommendation) float64 {
	complexity := 0.5 // Start with medium

	// Task type affects complexity
	switch rec.Type {
	case "epic":
		complexity += 0.3
	case "feature":
		complexity += 0.2
	case "bug":
		complexity += 0.0 // Varies
	case "task":
		complexity -= 0.1
	case "chore":
		complexity -= 0.2
	}

	// Priority affects perceived complexity (urgent items often simpler)
	if rec.Priority == 0 {
		complexity -= 0.1 // Critical items often need quick fixes
	} else if rec.Priority >= 3 {
		complexity += 0.1 // Backlog items often bigger
	}

	// Number of items unblocked indicates scope
	if len(rec.UnblocksIDs) >= 5 {
		complexity += 0.15
	} else if len(rec.UnblocksIDs) >= 3 {
		complexity += 0.1
	}

	// Clamp to 0-1
	if complexity < 0 {
		complexity = 0
	} else if complexity > 1 {
		complexity = 1
	}

	return complexity
}

// computeCriticalPathBonus gives bonus for items with high graph centrality.
func computeCriticalPathBonus(breakdown *bv.ScoreBreakdown) float64 {
	bonus := 0.0

	// High PageRank means central to the project
	if breakdown.Pagerank > 0.05 {
		bonus += breakdown.Pagerank * 2 // Up to ~0.15 bonus
	}

	// High blocker ratio means it unblocks many things
	if breakdown.BlockerRatio > 0.05 {
		bonus += breakdown.BlockerRatio * 1.5
	}

	// Time-to-impact indicates depth in critical path
	if breakdown.TimeToImpact > 0.04 {
		bonus += 0.05
	}

	return bonus
}

// computeFileOverlapPenalty penalizes agents who already have many file reservations.
func computeFileOverlapPenalty(agent *AgentState, reservations map[string][]string) float64 {
	agentReservations := reservations[agent.PaneID]
	if len(agentReservations) == 0 {
		agentReservations = agent.Reservations
	}

	// Penalty increases with number of reservations
	// This encourages spreading work across agents
	count := len(agentReservations)
	if count == 0 {
		return 0
	} else if count <= 2 {
		return 0.05
	} else if count <= 5 {
		return 0.1
	}
	return 0.2
}

// computeContextPenalty penalizes agents with high context window usage.
// Both contextUsage and threshold are in percentage scale (0-100).
func computeContextPenalty(contextUsage float64, threshold float64) float64 {
	if contextUsage <= threshold {
		return 0
	}

	// Linear penalty above threshold, normalized to score scale (0-1)
	// e.g., 10% over threshold → 0.05 penalty; 20% over → 0.10 penalty
	excess := contextUsage - threshold
	return (excess / 100) * 0.5
}

// taskTagKeywords maps keywords to profile tags for task routing.
var taskTagKeywords = map[string]string{
	// Testing keywords
	"test":      "testing",
	"tests":     "testing",
	"testing":   "testing",
	"unittest":  "testing",
	"unit test": "testing",
	"e2e":       "testing",
	"qa":        "testing",
	"coverage":  "testing",

	// Architecture keywords
	"refactor":     "architecture",
	"restructure":  "architecture",
	"redesign":     "architecture",
	"architecture": "architecture",
	"pattern":      "architecture",
	"design":       "architecture",

	// Documentation keywords
	"document":      "documentation",
	"documentation": "documentation",
	"readme":        "documentation",
	"docs":          "documentation",
	"docstring":     "documentation",
	"comment":       "documentation",

	// Implementation keywords
	"implement": "implementation",
	"add":       "implementation",
	"create":    "implementation",
	"build":     "implementation",
	"feature":   "implementation",
	"develop":   "implementation",

	// Review keywords
	"review":  "review",
	"audit":   "review",
	"inspect": "review",
	"check":   "review",

	// Bug/fix keywords
	"fix":   "bugs",
	"bug":   "bugs",
	"patch": "bugs",
	"error": "bugs",
	"crash": "bugs",
}

// ExtractTaskTags extracts relevant profile tags from task title and description.
func ExtractTaskTags(title, description string) []string {
	text := strings.ToLower(title + " " + description)
	tagSet := make(map[string]bool)

	for keyword, tag := range taskTagKeywords {
		if strings.Contains(text, keyword) {
			tagSet[tag] = true
		}
	}

	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	return tags
}

// ExtractMentionedFiles extracts local file intent from task text, preserving
// first-mention order. Links and source locations are not reservation paths:
// strip their presentation syntax before classification, but leave project
// confinement and glob validation to the authoritative reservation boundary.
func ExtractMentionedFiles(title, description string) []string {
	var files []string
	seen := make(map[string]bool)
	for _, word := range strings.Fields(title + " " + description) {
		path := normalizeAssignmentFileMention(word)
		if isFilePath(path) && !seen[path] {
			seen[path] = true
			files = append(files, path)
		}
	}
	return files
}

func normalizeAssignmentFileMention(word string) string {
	word = trimAssignmentMentionDecorations(word)
	// A Markdown link's destination is its resource. Do not mistake a remote
	// URL (or the whole "[label](URL)" token) for a repository path.
	if link := strings.Index(word, "]("); link >= 1 && strings.HasPrefix(word, "[") && strings.HasSuffix(word, ")") {
		word = trimAssignmentMentionDecorations(word[link+2 : len(word)-1])
	}
	if fragment := strings.IndexByte(word, '#'); fragment > 0 {
		base := word[:fragment]
		if assignmentMentionHasFileName(base) {
			word = base // src/file.go#L12-L20 or README.md#design
		} else if assignmentMentionDigits(word[fragment+1:]) {
			return "" // owner/repository#123 is an issue reference, not a file.
		}
	}
	// Compiler/editor locations name a file, not a file literally ending in
	// ":line:column". A Windows drive prefix is retained because its suffix
	// is not all digits. URI classification below still rejects URL schemes.
	for {
		colon := strings.LastIndexByte(word, ':')
		if colon <= 0 || !assignmentMentionDigits(word[colon+1:]) {
			break
		}
		word = word[:colon]
	}
	return word
}

func trimAssignmentMentionDecorations(word string) string {
	// Handle the common quote/emphasis/parenthesis layers without becoming a
	// Markdown parser. In particular, never strip balanced glob braces.
	for pass := 0; pass < 2; pass++ {
		word = strings.TrimRight(word, ",.;:")
		word = strings.Trim(word, "\"'`")
		for _, marker := range []string{"**", "__"} {
			if len(word) > 2*len(marker) && strings.HasPrefix(word, marker) && strings.HasSuffix(word, marker) {
				word = word[len(marker) : len(word)-len(marker)]
			}
		}
		for _, pair := range []string{"()", "[]", "<>"} {
			if assignmentMentionOuterPair(word, pair[0], pair[1]) {
				word = word[1 : len(word)-1]
				break
			}
		}
	}
	for _, pair := range []string{"()", "[]", "<>"} {
		extra := strings.Count(word, pair[1:]) - strings.Count(word, pair[:1])
		for extra > 0 && strings.HasSuffix(word, pair[1:]) {
			word = word[:len(word)-1]
			extra--
		}
	}
	return word
}

func assignmentMentionOuterPair(word string, open, close byte) bool {
	if len(word) < 2 || word[0] != open || word[len(word)-1] != close {
		return false
	}
	depth := 0
	for i := range word {
		switch word[i] {
		case open:
			depth++
		case close:
			depth--
		}
		if depth == 0 && i != len(word)-1 {
			return false // [ab]/file.go is a glob, not an outer wrapper.
		}
	}
	return depth == 0
}

func assignmentMentionDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isFilePath classifies a normalized mention, not arbitrary remote resources.
func isFilePath(s string) bool {
	if len(s) < 3 || strings.HasPrefix(s, "-") || strings.Contains(s, "=") || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.Contains(s, "://") || strings.HasPrefix(lower, "www.") || strings.HasPrefix(lower, "git@") || assignmentMentionIsURI(s) {
		return false
	}
	fileName := assignmentMentionHasFileName(s)
	// Preserve the date/quantity exclusion (ntm#302), but allow explicit
	// numeric filenames such as migrations/001_init.sql and 2026/report.md.
	if s[0] >= '0' && s[0] <= '9' && !fileName {
		return false
	}
	return fileName || strings.ContainsAny(s, "/\\*") || strings.HasPrefix(s, ".")
}

func assignmentMentionIsURI(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon < 1 {
		return false
	}
	isLetter := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	if !isLetter(s[0]) {
		return false
	}
	if colon == 1 && len(s) > 2 && (s[2] == '/' || s[2] == '\\') {
		return false // Drive-qualified local path; confinement is checked later.
	}
	for i := 1; i < colon; i++ {
		c := s[i]
		if !isLetter(c) && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func assignmentMentionHasFileName(s string) bool {
	lower := strings.ToLower(s)
	for _, extension := range []string{
		".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rs", ".md", ".yaml", ".yml", ".json", ".toml",
		".c", ".h", ".cc", ".cpp", ".hpp", ".cs", ".java", ".kt", ".kts", ".swift", ".rb", ".php",
		".sh", ".bash", ".zsh", ".sql", ".proto", ".xml", ".html", ".css", ".scss", ".vue", ".svelte",
		".mod", ".sum", ".lock", ".txt", ".ini", ".conf", ".cfg",
	} {
		if strings.HasSuffix(lower, extension) {
			return true
		}
	}
	base := s[strings.LastIndexAny(s, "/\\")+1:]
	switch base {
	case "Makefile", "GNUmakefile", "Dockerfile", "Containerfile", "Jenkinsfile", "Justfile", "README", "LICENSE", "NOTICE":
		return true
	}
	return false
}

// computeProfileTagBonus computes bonus based on matching persona tags.
func computeProfileTagBonus(profile *persona.Persona, taskTags []string, weight float64) float64 {
	if profile == nil || len(profile.Tags) == 0 || len(taskTags) == 0 {
		return 0
	}

	// Create a set of profile tags for quick lookup
	profileTags := make(map[string]bool)
	for _, tag := range profile.Tags {
		profileTags[strings.ToLower(tag)] = true
	}

	// Count matching tags
	matches := 0
	for _, tag := range taskTags {
		if profileTags[strings.ToLower(tag)] {
			matches++
		}
	}

	if matches == 0 {
		return 0
	}

	// Score based on proportion of profile tags matched
	matchRatio := float64(matches) / float64(len(profile.Tags))
	return matchRatio * weight
}

// computeFocusPatternBonus computes bonus based on file pattern matches.
func computeFocusPatternBonus(profile *persona.Persona, mentionedFiles []string, weight float64) float64 {
	if profile == nil || len(profile.FocusPatterns) == 0 || len(mentionedFiles) == 0 {
		return 0
	}

	// Count how many mentioned files match any focus pattern
	matches := 0
	for _, file := range mentionedFiles {
		for _, pattern := range profile.FocusPatterns {
			if matchFocusPattern(pattern, file) {
				matches++
				break // Count each file only once
			}
		}
	}

	if matches == 0 {
		return 0
	}

	// Score based on proportion of files matched
	matchRatio := float64(matches) / float64(len(mentionedFiles))
	return matchRatio * weight
}

// matchFocusPattern checks if a file matches a focus pattern using glob-style matching.
func matchFocusPattern(pattern, file string) bool {
	// Handle ** (any path depth)
	if strings.Contains(pattern, "**") {
		// Convert ** to regex-style matching
		parts := strings.Split(pattern, "**")
		if len(parts) == 2 {
			prefix := parts[0]
			suffix := strings.TrimPrefix(parts[1], "/")

			// File must start with prefix
			if prefix != "" && !strings.HasPrefix(file, prefix) {
				return false
			}

			// File must end with suffix (if any)
			if suffix != "" {
				// Remove leading * from suffix for extension matching
				suffix = strings.TrimPrefix(suffix, "*")
				return strings.HasSuffix(file, suffix)
			}
			return true
		}
	}

	// Use filepath.Match for simple glob patterns
	matched, err := filepath.Match(pattern, file)
	if err != nil {
		return false
	}
	return matched
}
