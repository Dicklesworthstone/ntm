package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/assign"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func resolveAssignmentItemPane(panes []tmux.Pane, item AssignmentItem) (tmux.Pane, error) {
	selectors := make([]string, 0, 2)
	if paneID := strings.TrimSpace(item.PaneID); paneID != "" {
		selectors = append(selectors, paneID)
	}
	if target := strings.TrimSpace(item.PaneTarget); target != "" {
		selectors = append(selectors, target)
	}
	if len(selectors) > 0 {
		resolved, err := tmux.ResolvePaneSelectors(panes, selectors, true)
		if err != nil {
			return tmux.Pane{}, err
		}
		return resolved[0], nil
	}

	return tmux.Pane{}, &assignment.PaneIdentityMigrationError{BeadID: item.BeadID, Pane: item.Pane}
}

func resolvePendingAssignmentPane(panes []tmux.Pane, pending assignment.Assignment) (tmux.Pane, error) {
	physicalID, err := assignment.CanonicalPaneIdentity(&pending)
	if err != nil {
		return tmux.Pane{}, fmt.Errorf("pending assignment has no canonical physical pane ID: %w", err)
	}
	for _, pane := range panes {
		if pane.ID == physicalID {
			return pane, nil
		}
	}
	return tmux.Pane{}, fmt.Errorf("original physical pane %s is unavailable; refusing to transfer an atomic claim", physicalID)
}

func pendingCLIRecoveryIdentityError(projectDir, session string, pane tmux.Pane, pending assignment.Assignment, multiWindow bool) error {
	currentType := agentTypeForPane(pane)
	if currentType == "user" || currentType == "unknown" {
		return fmt.Errorf("pending atomic recovery target %s is not an agent pane (type: %s)", assignmentPaneTarget(pane), currentType)
	}
	if agent.AgentType(currentType).Canonical() != agent.AgentType(pending.AgentType).Canonical() {
		return fmt.Errorf("pending atomic recovery target %s changed agent type from %s to %s", assignmentPaneTarget(pane), pending.AgentType, currentType)
	}
	currentAgentName := assignmentAgentIdentityForPane(projectDir, session, currentType, pane, multiWindow)
	if strings.TrimSpace(pending.AgentName) != "" && currentAgentName != pending.AgentName {
		return fmt.Errorf("pending atomic recovery target %s changed Agent Mail identity from %s to %s", assignmentPaneTarget(pane), pending.AgentName, currentAgentName)
	}
	return nil
}

func executeAssignmentsEnhanced(ctx context.Context, session string, out *AssignOutputEnhanced, opts *AssignCommandOptions) error {
	if ctx == nil {
		return errors.New("assignment execution context is required")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("assignment execution canceled: %w", err)
	}
	projectDir := strings.TrimSpace(opts.ProjectDir)
	if projectDir == "" {
		var err error
		projectDir, err = resolveAssignProjectDir(ctx, session)
		if err != nil {
			return fmt.Errorf("resolve bead project for atomic claim: %w", err)
		}
		opts.ProjectDir = projectDir
	}
	// Use the same physical directory for the claim and its recovery record.
	// An alias such as --repo=current can point elsewhere after a crash.
	projectRoot, err := filepath.Abs(projectDir)
	if err != nil {
		return fmt.Errorf("resolve assignment project: %w", err)
	}
	projectDir, err = filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return fmt.Errorf("pin assignment project: %w", err)
	}
	if err := ensureAuthoritativeAssignmentPolicy(projectDir, &opts.policyProject); err != nil {
		return err
	}
	if !opts.Quiet {
		fmt.Println()
		fmt.Println("Executing assignments...")
	}

	store, err := assignment.LoadStoreStrict(session)
	if err != nil {
		return fmt.Errorf("load assignment store: %w", err)
	}

	var reservationMgr *assign.FileReservationManager
	if opts.ReserveFiles {
		amClient := newAgentMailClient(projectDir)
		if !amClient.IsAvailableContext(ctx) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return assignment.ErrReservationRequired
		}
		reservationMgr = assign.NewFileReservationManager(amClient, projectDir)
		ttlSeconds := int(opts.Timeout.Seconds()) * 2
		if ttlSeconds < 3600 {
			ttlSeconds = 3600
		}
		reservationMgr.SetTTL(ttlSeconds)
		if !opts.Quiet && opts.Verbose {
			fmt.Println("  File reservation enabled via Agent Mail")
		}
	}
	atomicCoordinator := newCLIAtomicAssignmentCoordinator(store, projectDir, reservationMgr, opts.Force || opts.Relax)
	promptContext := resolvePromptContextOptions(opts.WithCASS, opts.NoCASS, opts.WithMemory, cfg)
	activeBeads := make(map[string]struct{})
	for _, active := range store.ListActive() {
		if active != nil && strings.TrimSpace(active.BeadID) != "" {
			activeBeads[active.BeadID] = struct{}{}
		}
	}

	var successCount, failCount, reservedCount int
	out.Summary.AssignedCount = 0
	out.conflictRolledBackBeads = nil
	out.nonConflictFailureCount = 0

	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		return fmt.Errorf("failed to get panes: %w", err)
	}
	observer := newAssignSessionObserver()
	for i := range out.Assignments {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("assignment execution canceled before item %d: %w", i+1, err)
		}
		item := &out.Assignments[i]
		detailsCtx, detailsCancel := context.WithTimeout(ctx, resolveAssignTimeout(opts.Timeout))
		liveDetails, detailsErr := readBeadAssignmentDetailsForMutation(detailsCtx, projectDir, item.BeadID)
		detailsCancel()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("assignment execution canceled while validating %s: %w", item.BeadID, err)
		}
		if detailsErr != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: live bead validation: %v", item.BeadID, detailsErr))
			out.nonConflictFailureCount++
			failCount++
			continue
		}
		if skip := classifyLiveAssignmentDetailsForProject(projectDir, liveDetails, activeBeads); skip != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: live bead validation: %s", item.BeadID, skip.Reason))
			if skip.Reason == assign.SkipReasonParentWithOpenChildren {
				if !opts.Quiet {
					fmt.Printf("  Not assigning %s: it has open children (%s); their work is assigned instead\n", item.BeadID, strings.Join(liveDetails.OpenChildren, ", "))
				}
				deferRefusedBead(opts, item, skip.Reason)
			}
			out.nonConflictFailureCount++
			failCount++
			continue
		}
		item.rawBeadTitle = liveDetails.Title
		item.BeadTitle = forcedRedactedAssignmentText(liveDetails.Title)
		rawBeadTitle := liveDetails.Title

		var requestedPaths []string
		if opts.ReserveFiles {
			var reservationErr error
			requestedPaths, reservationErr = assign.ReservationPathsForProjectAssignment(projectDir, liveDetails.Title, liveDetails.Description)
			if reservationErr != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("%s: reserve files: %v", item.BeadID, reservationErr))
				if !opts.Quiet {
					fmt.Printf("  Not assigning %s: %v\n", item.BeadID, reservationErr)
				}
				deferRefusedBead(opts, item, SkipReasonNoReservablePaths)
				out.nonConflictFailureCount++
				failCount++
				continue
			}
		}

		prompt := expandPromptTemplate(item.BeadID, rawBeadTitle, opts.Template, opts.TemplateFile)

		pn, resolveErr := resolveAssignmentItemPane(panes, *item)
		if resolveErr != nil {
			failure := fmt.Sprintf("%s: resolve pane: %v", item.BeadID, resolveErr)
			out.Errors = append(out.Errors, failure)
			if !opts.Quiet {
				fmt.Printf("  Failed to assign %s to pane %s: %v\n", item.BeadID, item.PaneTarget, resolveErr)
			}
			out.nonConflictFailureCount++
			failCount++
			continue
		}
		paneID := assignmentPaneStableKey(pn)
		item.Pane = pn.Index
		item.PaneTarget = assignmentPaneTarget(pn)
		item.PaneID = pn.ID
		observeCtx, observeCancel := context.WithTimeout(ctx, resolveAssignTimeout(opts.Timeout))
		observation, observeErr := observer.Observe(observeCtx, session)
		observeCancel()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("assignment execution canceled while observing %s: %w", item.BeadID, err)
		}
		observeNow := time.Now()
		if observeErr != nil || pn.ID == "" ||
			!statuspkg.DispatchObservationIsCurrent(observation.ObservedAt, observeNow) ||
			(!observation.SafeToDispatch(pn.ID) && !(opts.Relax && isRelaxableThinkingPane(observation, pn, agentTypeForPane(pn), observeNow))) {
			if observeErr == nil {
				observeErr = fmt.Errorf("pane %s is not freshly and confidently idle", item.PaneTarget)
			}
			out.Errors = append(out.Errors, fmt.Sprintf("%s: observation gate: %v", item.BeadID, observeErr))
			if !opts.Quiet {
				fmt.Printf("  Failed to assign %s to pane %s: %v\n", item.BeadID, item.PaneTarget, observeErr)
			}
			out.nonConflictFailureCount++
			failCount++
			continue
		}

		var baseIntentSHA256 string
		prompt, baseIntentSHA256, item.CASSInjection, item.MemoryInjection = enrichAssignmentPrompt(ctx, promptContext, robot.AssignmentPrompt{
			Prompt: prompt, Title: rawBeadTitle, AgentType: item.AgentType, Session: session, ProjectDir: projectDir,
		}, item.BeadID, liveDetails, opts.Timeout)
		if !opts.Quiet {
			printAssignmentPromptContext(item.BeadID, item.CASSInjection, item.MemoryInjection)
		}

		promptForPane := stampMarchingOrders(prompt, session, pn.WindowIndex, pn.Index)

		actor := item.AgentName
		if strings.TrimSpace(actor) == "" {
			actor = fmt.Sprintf("%s-%s-pane-%d-%d", session, item.AgentType, pn.WindowIndex, pn.Index)
		}
		handoffAgent := item.AgentName
		if strings.TrimSpace(handoffAgent) == "" {
			handoffAgent = actor
		}
		idempotencyKey, keyErr := assignment.NewAssignmentIdempotencyKey()
		if keyErr != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: idempotency key: %v", item.BeadID, keyErr))
			if !opts.Quiet {
				fmt.Printf("  ✗ Failed to prepare assignment %s: %v\n", item.BeadID, keyErr)
			}
			out.nonConflictFailureCount++
			failCount++
			continue
		}
		if released, leftoverErr := releaseLeftoverTerminalReservations(ctx, store, session, item.BeadID, opts.Timeout); leftoverErr != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: release leases left by its previous assignment: %v", item.BeadID, leftoverErr))
			if !opts.Quiet {
				fmt.Printf("  Not assigning %s: its previous assignment still holds file reservations that could not be released: %v\n", item.BeadID, leftoverErr)
			}
			out.nonConflictFailureCount++
			failCount++
			continue
		} else if released && !opts.Quiet {
			fmt.Printf("  Released file reservations left by the previous assignment of %s\n", item.BeadID)
		}
		assignmentCtx, cancel := context.WithTimeout(ctx, resolveAssignTimeout(opts.Timeout))
		atomicResult, assignErr := atomicCoordinator.Execute(assignmentCtx, assignment.AtomicRequest{
			BeadID:             item.BeadID,
			BeadTitle:          rawBeadTitle,
			Target:             paneID,
			OccupancyKey:       paneID,
			Pane:               item.Pane,
			AgentType:          item.AgentType,
			AgentName:          handoffAgent,
			Actor:              actor,
			Prompt:             promptForPane,
			IdempotencyKey:     idempotencyKey,
			RollbackProject:    projectDir,
			BaseIntentSHA256:   baseIntentSHA256,
			RequireReservation: opts.ReserveFiles,
			RequestedPaths:     requestedPaths,
			ReservationTTL:     time.Hour,
		})
		cancel()
		if err := ctx.Err(); err != nil {
			if assignErr != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("%s: atomic assignment: %v", item.BeadID, assignErr))
			}
			cancelRollbackTimeout := min(resolveAssignTimeout(opts.Timeout), 5*time.Second)
			_, rollbackErr := rollbackUndeliveredAssignment(context.WithoutCancel(ctx), store, session, projectDir, item.BeadID, idempotencyKey, cancelRollbackTimeout)
			if rollbackErr != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("%s: release canceled assignment: %v", item.BeadID, rollbackErr))
			}
			return errors.Join(
				fmt.Errorf("assignment execution canceled while assigning %s: %w", item.BeadID, err),
				assignErr, rollbackErr,
			)
		}
		if assignErr != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: atomic assignment: %v", item.BeadID, assignErr))
			if !opts.Quiet {
				fmt.Printf("  Failed to assign %s to pane %s: %v\n", item.BeadID, item.PaneTarget, assignErr)
			}
			rolledBack, rollbackErr := rollbackUndeliveredAssignment(ctx, store, session, projectDir, item.BeadID, idempotencyKey, opts.Timeout)
			if rollbackErr != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("%s: release failed assignment: %v", item.BeadID, rollbackErr))
				if !opts.Quiet {
					fmt.Printf("  Could not release %s after the failed assignment (pane %s stays held; run 'ntm assign --clear %s'): %v\n", item.BeadID, item.PaneTarget, item.BeadID, rollbackErr)
				}
			} else if rolledBack && !opts.Quiet {
				fmt.Printf("  Released %s and pane %s: nothing was delivered\n", item.BeadID, item.PaneTarget)
			}
			if rolledBack && rollbackErr == nil && isReservationConflictError(assignErr) {
				out.conflictRolledBackBeads = append(out.conflictRolledBackBeads, item.BeadID)
			} else {
				out.nonConflictFailureCount++
			}
			failCount++
			if err := ctx.Err(); err != nil {
				return errors.Join(
					fmt.Errorf("assignment execution canceled while assigning %s: %w", item.BeadID, err),
					assignErr, rollbackErr,
				)
			}
			continue
		}
		if len(atomicResult.Lease.Granted) > 0 {
			reservedCount++
			if !opts.Quiet && opts.Verbose {
				fmt.Printf("    Reserved files: %v\n", atomicResult.Lease.Granted)
			}
		}
		if durable := atomicResult.Assignment; durable != nil && durable.BeadID == item.BeadID && durable.IdempotencyKey == idempotencyKey {
			item.BeadTitle = forcedRedactedAssignmentText(durable.BeadTitle)
			item.AgentType = durable.AgentType
			item.AgentName = durable.AgentName
			item.Status = string(durable.Status)
			item.AssignedAt = durable.AssignedAt.UTC().Format(time.RFC3339)
		}

		item.PromptSent = atomicResult.Sent
		activeBeads[item.BeadID] = struct{}{}
		successCount++
		out.Summary.AssignedCount = successCount

		// Cancellation after a successful send must still report the delivery.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("assignment execution canceled while assigning %s: %w", item.BeadID, err)
		}
		if !atomicResult.Replayed {
			bestEffortStampBeadLabel(projectDir, item.BeadID, session, pn.WindowIndex, pn.Index)
		}

		if !opts.Quiet {
			fmt.Printf("  Assigned %s to pane %s (%s)\n", item.BeadID, item.PaneTarget, item.AgentType)
		}
	}

	if !opts.Quiet {
		fmt.Println()
		if failCount == 0 {
			fmt.Printf("✓ Successfully assigned %d beads\n", successCount)
		} else {
			fmt.Printf("Assigned %d beads (%d failed)\n", successCount, failCount)
		}
		if reservedCount > 0 {
			fmt.Printf("  File reservations: %d beads with reserved paths\n", reservedCount)
		}
		fmt.Println("Use 'ntm status --assignments' to monitor progress.")
	}
	if failCount > 0 {
		return fmt.Errorf("%d of %d assignments failed", failCount, successCount+failCount)
	}

	return nil
}

const maxReservationConflictRefillPasses = 3

func isReservationConflictError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, agentmail.ErrReservationUnverified) ||
		errors.Is(err, assignment.ErrReservationOutcomeUnknown) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if agentmail.IsReservationConflict(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "file reservation conflict")
}

// executeAssignmentsWithConflictFallback executes the planned batch and, when a
// TOCTOU runtime reservation conflict occurs and rolls back cleanly (with no
// explicit --beads filter), excludes the conflicted bead(s) for this scan only
// and immediately refills remaining idle panes with the next eligible work.
// Non-conflict failures, unverified/failed rollbacks, and explicit --beads
// selections stay fail-closed.
func executeAssignmentsWithConflictFallback(ctx context.Context, session string, out *AssignOutputEnhanced, opts *AssignCommandOptions) error {
	execErr := executeAssignmentsEnhanced(ctx, session, out, opts)
	if out == nil || opts == nil || !opts.ReserveFiles || len(opts.BeadIDs) > 0 || ctx.Err() != nil {
		return execErr
	}
	if len(out.conflictRolledBackBeads) == 0 {
		return execErr
	}

	excluded := make(map[string]string, len(opts.excludeBeadIDs)+len(out.conflictRolledBackBeads))
	for id, reason := range opts.excludeBeadIDs {
		excluded[id] = reason
	}
	var allAssignments []AssignmentItem
	var allErrors []string
	allSkipped := append([]SkippedItem(nil), out.Skipped...)
	skippedKeys := make(map[string]struct{}, len(allSkipped))
	for _, skip := range allSkipped {
		skippedKeys[skip.BeadID+"\x00"+skip.Reason] = struct{}{}
	}
	addSkip := func(skip SkippedItem) {
		key := skip.BeadID + "\x00" + skip.Reason
		if _, exists := skippedKeys[key]; exists {
			return
		}
		skippedKeys[key] = struct{}{}
		allSkipped = append(allSkipped, skip)
	}

	nonConflictFailures := out.nonConflictFailureCount
	for _, item := range out.Assignments {
		if item.PromptSent {
			allAssignments = append(allAssignments, item)
		}
	}
	allErrors = append(allErrors, out.Errors...)
	for _, beadID := range out.conflictRolledBackBeads {
		excluded[beadID] = SkipReasonReservationConflict
		addSkip(SkippedItem{BeadID: beadID, Reason: SkipReasonReservationConflict})
	}

	for pass := 0; pass < maxReservationConflictRefillPasses; pass++ {
		if ctx.Err() != nil {
			break
		}
		retryOpts := *opts
		retryOpts.excludeBeadIDs = excluded
		if opts.Limit > 0 {
			remaining := opts.Limit - len(allAssignments)
			if remaining <= 0 {
				break
			}
			retryOpts.Limit = remaining
		}
		retryOut, planErr := getAssignOutputEnhanced(ctx, &retryOpts)
		if planErr != nil {
			allErrors = append(allErrors, fmt.Sprintf("conflict refill plan: %v", planErr))
			nonConflictFailures++
			break
		}
		if retryOut == nil {
			break
		}
		for _, skip := range retryOut.Skipped {
			addSkip(skip)
		}
		if len(retryOut.Assignments) == 0 {
			break
		}
		retryExecErr := executeAssignmentsEnhanced(ctx, session, retryOut, &retryOpts)
		nonConflictFailures += retryOut.nonConflictFailureCount
		for _, item := range retryOut.Assignments {
			if item.PromptSent {
				allAssignments = append(allAssignments, item)
			}
		}
		allErrors = append(allErrors, retryOut.Errors...)
		if retryExecErr != nil && ctx.Err() != nil {
			execErr = retryExecErr
			break
		}
		if len(retryOut.conflictRolledBackBeads) == 0 {
			break
		}
		for _, beadID := range retryOut.conflictRolledBackBeads {
			excluded[beadID] = SkipReasonReservationConflict
			addSkip(SkippedItem{BeadID: beadID, Reason: SkipReasonReservationConflict})
		}
	}

	out.Assignments = allAssignments
	out.Skipped = allSkipped
	out.Errors = allErrors
	out.Summary.AssignedCount = len(allAssignments)
	out.Summary.SkippedCount = len(allSkipped)

	if ctx.Err() != nil {
		return execErr
	}
	if nonConflictFailures > 0 {
		return fmt.Errorf("%d of %d assignments failed", nonConflictFailures, len(allAssignments)+nonConflictFailures)
	}
	return nil
}

// deferRefusedBead sets a bead refused for a reason in the bead itself aside
// for the rest of a watch's scans, so the pane goes to the next ready bead.
// Outside watch mode there is no deferral set and this does nothing.
func deferRefusedBead(opts *AssignCommandOptions, item *AssignmentItem, reason string) {
	if opts == nil || opts.beadDeferrals == nil || item == nil {
		return
	}
	until := opts.beadDeferrals.deferBead(item.BeadID, reason, time.Now(), assignBeadDeferral)
	if !opts.Quiet {
		fmt.Printf("  Skipping %s until %s so other ready beads can use pane %s\n", item.BeadID, until.Format("15:04:05"), item.PaneTarget)
	}
}

// rollbackUndeliveredAssignment undoes the generation this execution just
// started when it failed before anything reached the pane: a claim that failed
// or conflicted, a reservation that was refused or only partly granted, or a
// dispatch known not to have actuated. The planner chose this bead and pane, so
// nothing should keep holding either one: the leases and the tracker claim
// are released and the ledger row removed, the same way `ntm assign --clear`
// does it, and the next scan can plan both again (ntm#409).
//
// Only an explicit DispatchPending state authorizes rollback. A send whose
// outcome is unknown (DispatchSending), that was delivered, or that lacks a
// recognized state is never rolled back, and neither is any other generation
// of the bead. Eligibility is re-verified under AcquireExternalCleanupLock so
// a concurrent retry or clear cannot race with rollback. Compensation uses a
// context that is not cancelled with the failed attempt, so the claim cannot
// be stranded, and projectDir is forwarded so reservation release stays on
// the assignment's project. It returns true when the row was removed.
func rollbackUndeliveredAssignment(ctx context.Context, store *assignment.AssignmentStore, session, projectDir, beadID, idempotencyKey string, timeout time.Duration) (bool, error) {
	if store == nil || strings.TrimSpace(idempotencyKey) == "" {
		return false, nil
	}
	if err := store.LoadStrict(); err != nil {
		return false, fmt.Errorf("refresh assignment ledger: %w", err)
	}
	recorded := store.Get(beadID)
	if recorded == nil || recorded.IdempotencyKey != idempotencyKey || recorded.ClearState != assignment.ClearStateNone {
		return false, nil
	}
	if recorded.DispatchState != assignment.DispatchPending {
		return false, nil
	}
	if recorded.Status != assignment.StatusClaiming && recorded.Status != assignment.StatusClaimed {
		return false, nil
	}
	effectiveTimeout := resolveAssignTimeout(timeout)
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), effectiveTimeout)
	defer cancel()
	if _, err := clearStoredAssignmentWithOptions(rollbackCtx, store, session, recorded, assignmentClearOptions{
		expected:               []assignment.AssignmentStatus{assignment.StatusClaiming, assignment.StatusClaimed},
		undeliveredOnly:        true,
		expectedIdempotencyKey: idempotencyKey,
		projectDir:             projectDir,
		timeout:                effectiveTimeout,
	}); err != nil {
		if errors.Is(err, errAssignmentRollbackSkipped) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// releaseLeftoverTerminalReservations clears the bead's previous generation
// when it is already terminal but still holds lease handles, the state ledgers
// written by older ntm versions can carry. Such a row makes every new
// generation of the bead fail with "reconcile and clear assignment ... before
// starting a new generation", and nothing else retires it, so the watch
// refuses the bead on every scan (ntm#413). The row is cleared the way
// `ntm assign --clear --force` clears it: its leases are released, its claim
// is released only if it still owns the bead, and the row is removed.
//
// A terminal row whose send outcome is unknown, that awaits a completion
// acknowledgement, or that is mid-cleanup keeps its barrier; the atomic
// coordinator refuses the new generation with its own reason. It returns true
// when it cleared a row.
func releaseLeftoverTerminalReservations(ctx context.Context, store *assignment.AssignmentStore, session, beadID string, timeout time.Duration) (bool, error) {
	if store == nil {
		return false, nil
	}
	if err := store.LoadStrict(); err != nil {
		return false, fmt.Errorf("refresh assignment ledger: %w", err)
	}
	prior := store.Get(beadID)
	if prior == nil || !prior.HasUnresolvedReservation() || !assignmentStatusIsTerminalForCleanup(prior.Status) ||
		prior.DispatchState == assignment.DispatchSending || prior.ClearState != assignment.ClearStateNone ||
		prior.PendingTerminalStatus != "" || strings.TrimSpace(prior.PendingCompletionEventID) != "" {
		return false, nil
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, resolveAssignTimeout(timeout))
	defer cancel()
	if _, err := clearStoredAssignmentWithOptions(cleanupCtx, store, session, prior, assignmentClearOptions{
		force:    true,
		expected: []assignment.AssignmentStatus{assignment.StatusCompleted, assignment.StatusFailed, assignment.StatusReassigned},
	}); err != nil {
		return false, err
	}
	return true, nil
}

func newCLIAtomicReservationPort(reservationMgr *assign.FileReservationManager, projectDir string) *assign.AtomicReservationPort {
	return assign.NewAtomicReservationPort(reservationMgr, projectDir, func(discoverCtx context.Context, req assignment.ReservationRequest) []string {
		return assign.DiscoverReservationPaths(discoverCtx, projectDir, req, bv.BeadTextReader(getBeadAssignmentDetailsForAssignment))
	})
}

func newCLIAtomicAssignmentCoordinator(store *assignment.AssignmentStore, projectDir string, reservationMgr *assign.FileReservationManager, allowBusy ...bool) *assignment.AtomicCoordinator {
	operatorGatedLabels := bv.OperatorGatedLabelsForProject(projectDir)
	labelAgentTypes := bv.LabelAgentTypesForProject(projectDir)
	claimPort := assignment.ClaimFunc(func(ctx context.Context, beadID, actor string) (assignment.ClaimReceipt, error) {
		claim, err := claimBeadForAssignmentWithPolicy(ctx, projectDir, beadID, actor, operatorGatedLabels)
		if err != nil {
			switch {
			case errors.Is(err, bv.ErrBeadAssignmentIneligible):
				return assignment.ClaimReceipt{}, fmt.Errorf("%w: %v", assignment.ErrClaimIneligible, err)
			case errors.Is(err, bv.ErrBeadAlreadyClaimed):
				return assignment.ClaimReceipt{}, fmt.Errorf("%w: %v", assignment.ErrClaimConflict, err)
			}
			return assignment.ClaimReceipt{}, err
		}
		return assignment.ClaimReceipt{
			BeadID:    claim.ID,
			Actor:     claim.Actor,
			Status:    claim.Status,
			ClaimedAt: claim.ClaimedAt,
		}, nil
	})

	var reservationPort assignment.ReservationPort
	if reservationMgr != nil {
		reservationPort = newCLIAtomicReservationPort(reservationMgr, projectDir)
	}

	redactionConfig := config.Default().Redaction.ToRedactionLibConfig()
	if cfg != nil {
		redactionConfig = cfg.Redaction.ToRedactionLibConfig()
	}
	bypassIdleGate := len(allowBusy) > 0 && allowBusy[0]
	dispatchPort := &cliAtomicPaneDispatchPort{
		session:         store.SessionName,
		redactionConfig: redactionConfig,
		observer:        newAssignSessionObserver(),
		bypassIdleGate:  bypassIdleGate,
	}
	readLiveDetails := func(detailsCtx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		details, err := getBeadAssignmentDetailsForAssignment(detailsCtx, projectDir, beadID)
		if err != nil {
			return nil, err
		}
		if details == nil {
			return nil, errors.New("live work-item details are missing")
		}
		return details, nil
	}
	coordinator := assignment.NewAtomicCoordinator(store, claimPort, reservationPort, dispatchPort, dispatchPort).
		WithWorkItemStatusPort(assignment.WorkItemStatusFunc(func(statusCtx context.Context, beadID string) (string, error) {
			return getBeadStatusForAssignment(statusCtx, projectDir, beadID)
		})).
		WithAssignmentEligibilityAuthorizationPort(assignment.AssignmentEligibilityAuthorizationFunc(
			func(detailsCtx context.Context, request assignment.AssignmentEligibilityAuthorizationRequest) error {
				details, err := readLiveDetails(detailsCtx, request.BeadID)
				if err != nil {
					return err
				}
				return validateCLIAtomicAssignmentDetailsWithPolicy(details, request, operatorGatedLabels, labelAgentTypes)
			},
		)).
		WithWorkingReplacementAuthorizationPort(assignment.WorkingReplacementAuthorizationFunc(
			func(statusCtx context.Context, beadID string) (assignment.WorkingReplacementAuthorization, error) {
				details, err := readLiveDetails(statusCtx, beadID)
				if err != nil {
					return assignment.WorkingReplacementAuthorization{}, err
				}
				// Ownership proof for the working generation only; the new
				// generation's own eligibility check applies label routing.
				if err := validateCLIAtomicAssignmentDetailsWithPolicy(details, assignment.AssignmentEligibilityAuthorizationRequest{
					BeadID: beadID, ClaimActor: details.Assignee, AllowOwnedInProgress: true,
				}, operatorGatedLabels, nil); err != nil {
					return assignment.WorkingReplacementAuthorization{}, err
				}
				return assignment.WorkingReplacementAuthorization{Status: details.Status, Assignee: details.Assignee}, nil
			},
		))
	return coordinator.WithWorkingReplacementReleasePort(assignment.WorkingReplacementReleaseFunc(
		func(releaseCtx context.Context, current *assignment.Assignment) (assignment.WorkingReplacementReleaseReceipt, error) {
			released, err := releaseAssignmentLeases(releaseCtx, store.SessionName, current)
			return cliWorkingReplacementReleaseReceipt(current, released, err), err
		},
	))
}

func validateCLIAtomicAssignmentDetailsWithPolicy(details *bv.BeadAssignmentDetails, request assignment.AssignmentEligibilityAuthorizationRequest, operatorGatedLabels []string, labelAgentTypes assignment.LabelAgentTypes) error {
	err := bv.ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, bv.BeadAssignmentAuthorization{
		BeadID: request.BeadID, ExpectedAssignee: request.ClaimActor,
		AllowUnassignedOpen:  request.AllowUnassignedOpen,
		AllowOwnedOpen:       request.AllowOwnedOpen,
		AllowOwnedInProgress: request.AllowOwnedInProgress,
		AgentType:            request.AgentType,
		LabelAgentTypes:      labelAgentTypes,
	}, operatorGatedLabels)
	if errors.Is(err, bv.ErrBeadAssignmentIneligible) {
		return fmt.Errorf("%w: %v", assignment.ErrClaimIneligible, err)
	}
	return err
}

func cliWorkingReplacementReleaseReceipt(current *assignment.Assignment, released []string, releaseErr error) assignment.WorkingReplacementReleaseReceipt {
	return assign.WorkingReplacementReleaseReceipt(current, released, releaseErr)
}

type cliAtomicPaneDispatchPort struct {
	session         string
	redactionConfig redaction.Config
	observer        assignSessionObserver
	bypassIdleGate  bool
}

func (p *cliAtomicPaneDispatchPort) prepare(ctx context.Context, req assignment.DispatchRequest) (*dispatchsvc.Service, *dispatchsvc.Prepared, error) {
	panes, err := tmux.GetPanesContext(ctx, p.session)
	if err != nil {
		return nil, nil, fmt.Errorf("load dispatch topology: %w", err)
	}
	service, err := dispatchsvc.NewService(dispatchsvc.Ports{
		Redactor: shellFinalMessageRedactor(p.redactionConfig), Protocols: shellDispatchProtocolPlanner{},
		Deliverer: dispatchsvc.TMUXDeliverer{},
	})
	if err != nil {
		return nil, nil, err
	}
	prepared, err := service.Prepare(ctx, dispatchsvc.Request{
		Session: p.session, Panes: panes, Selectors: []string{req.Target}, RequireSingleSelector: true,
		IncludeUser: true, Message: req.Prompt, Submit: true, StopOnFailure: true,
	})
	if err != nil {
		return nil, prepared, err
	}
	return service, prepared, nil
}

func (p *cliAtomicPaneDispatchPort) Preflight(ctx context.Context, req assignment.DispatchRequest) (assignment.PromptPreflightResult, error) {
	titleResult := redaction.ScanAndRedact(req.BeadTitle, p.redactionConfig)
	if titleResult.Blocked {
		return assignment.PromptPreflightResult{}, &dispatchsvc.Error{
			Code: dispatchsvc.ErrRedactionBlocked,
			Err:  fmt.Errorf("assignment title blocked by redaction policy (%d findings)", len(titleResult.Findings)),
		}
	}
	for _, requestedPath := range req.RequestedPaths {
		pathResult := redaction.ScanAndRedact(requestedPath, p.redactionConfig)
		if len(pathResult.Findings) > 0 {
			return assignment.PromptPreflightResult{}, &dispatchsvc.Error{
				Code: dispatchsvc.ErrRedactionBlocked,
				Err:  fmt.Errorf("assignment reservation path blocked by redaction policy (%d findings)", len(pathResult.Findings)),
			}
		}
	}
	_, prepared, err := p.prepare(ctx, req)
	if err != nil {
		return assignment.PromptPreflightResult{}, err
	}
	dispatchPrompt, err := prepared.FinalMessageForSingleTarget()
	if err != nil {
		return assignment.PromptPreflightResult{}, err
	}
	durableConfig := p.redactionConfig.DeepCopy()
	durableConfig.Mode = redaction.ModeRedact
	durablePrompt := redaction.ScanAndRedact(req.Prompt, durableConfig).Output
	durableTitle := redaction.ScanAndRedact(req.BeadTitle, durableConfig).Output
	return assignment.PromptPreflightResult{DispatchPrompt: dispatchPrompt, DurablePrompt: durablePrompt, DurableTitle: durableTitle}, nil
}

func (p *cliAtomicPaneDispatchPort) Dispatch(ctx context.Context, req assignment.DispatchRequest) (assignment.DispatchReceipt, error) {
	started := time.Now()
	if !p.bypassIdleGate {
		observer := p.observer
		if observer == nil {
			observer = newAssignSessionObserver()
		}
		observation, observeErr := observer.Observe(ctx, p.session)
		if observeErr != nil {
			return assignment.DispatchReceipt{Duration: time.Since(started)}, assignment.GuaranteeNoActuation(
				fmt.Errorf("fresh dispatch observation for pane %s: %w", req.Target, observeErr),
			)
		}
		if !statuspkg.DispatchObservationIsCurrent(observation.ObservedAt, time.Now()) || !observation.SafeToDispatch(req.Target) {
			return assignment.DispatchReceipt{Duration: time.Since(started)}, assignment.GuaranteeNoActuation(
				fmt.Errorf("pane %s is not freshly and confidently idle at dispatch", req.Target),
			)
		}
	}
	service, prepared, prepareErr := p.prepare(ctx, req)
	if prepareErr != nil {
		return assignment.DispatchReceipt{Duration: time.Since(started)}, assignment.GuaranteeNoActuation(prepareErr)
	}
	result, dispatchErr := service.Dispatch(ctx, prepared)
	receipt := assignment.DispatchReceipt{Duration: time.Since(started)}
	if dispatchErr != nil {
		if dispatchsvc.IsGuaranteedNoDeliveryActuation(dispatchErr) {
			return receipt, assignment.GuaranteeNoActuation(dispatchErr)
		}
		return receipt, dispatchErr
	}
	delivery, err := validateSinglePaneDispatchResult(result, req.Target)
	if err != nil {
		return receipt, err
	}
	receipt.DeliveryID = assignment.DispatchDeliveryID(delivery.Target.Ref.StableKey(), string(delivery.Protocol), req.IdempotencyKey)
	return receipt, nil
}

func validateSinglePaneDispatchResult(result dispatchsvc.Result, requestedTarget string) (dispatchsvc.Receipt, error) {
	if result.Delivered != 1 || len(result.Receipts) != 1 || result.Receipts[0].Status != dispatchsvc.ReceiptDelivered {
		return dispatchsvc.Receipt{}, fmt.Errorf("dispatch delivered %d panes, want 1", result.Delivered)
	}
	delivery := result.Receipts[0]
	actualTarget := strings.TrimSpace(delivery.Target.Ref.StableKey())
	if actualTarget != strings.TrimSpace(requestedTarget) {
		return dispatchsvc.Receipt{}, fmt.Errorf("dispatch receipt target %s does not match requested pane %s", actualTarget, requestedTarget)
	}
	return delivery, nil
}

func promptTemplateSource(templateName, templateFile string) string {
	return assign.PromptTemplateSource(templateName, templateFile)
}

func renderPromptTemplate(beadID, title, template string) string {
	return assign.RenderPromptTemplate(beadID, title, template)
}

func expandPromptTemplate(beadID, title, templateName, templateFile string) string {
	return assign.ExpandPromptTemplate(beadID, title, templateName, templateFile)
}

func enrichAssignmentPrompt(
	ctx context.Context,
	opts robot.PromptContextOptions,
	request robot.AssignmentPrompt,
	beadID string,
	details *bv.BeadAssignmentDetails,
	timeout time.Duration,
) (string, string, *robot.CASSInjectionInfo, *robot.CMInjectionInfo) {
	if !opts.Enabled() {
		return request.Prompt, "", nil, nil
	}
	if details == nil {
		detailsCtx, cancel := context.WithTimeout(ctx, resolveAssignTimeout(timeout))
		details, _ = getBeadAssignmentDetailsForAssignment(detailsCtx, request.ProjectDir, beadID)
		cancel()
	}
	if details != nil {
		if strings.TrimSpace(request.Title) == "" {
			request.Title = details.Title
		}
		request.Labels, request.Description = details.Labels, details.Description
	}
	enriched, cassInjection, memoryInjection := robot.EnrichAssignmentPrompt(ctx, request, opts)
	return enriched, assignment.PromptSHA256(request.Prompt), cassInjection, memoryInjection
}

func printAssignmentPromptContext(beadID string, cassInjection *robot.CASSInjectionInfo, memoryInjection *robot.CMInjectionInfo) {
	if cassInjection != nil {
		switch {
		case cassInjection.ItemsInjected > 0:
			fmt.Printf("  CASS context injected for %s: %d item(s), ~%d tokens\n", beadID, cassInjection.ItemsInjected, cassInjection.TokensAdded)
		case cassInjection.SkippedReason != "":
			fmt.Printf("  CASS context injection skipped for %s: %s\n", beadID, cassInjection.SkippedReason)
		}
	}
	if memoryInjection != nil {
		switch {
		case memoryInjection.TokensAdded > 0:
			fmt.Printf("  CM rules injected for %s: ~%d tokens\n", beadID, memoryInjection.TokensAdded)
		case memoryInjection.SkippedReason != "":
			fmt.Printf("  CM rule injection skipped for %s: %s\n", beadID, memoryInjection.SkippedReason)
		}
	}
}
