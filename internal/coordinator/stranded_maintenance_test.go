package coordinator

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// strandHeartbeatDispatch retains the existing exact leases and claim while
// reproducing a coordinator crash after send_message and before its receipt.
func strandHeartbeatDispatch(t *testing.T, store *assignmentstore.AssignmentStore) *assignmentstore.Assignment {
	t.Helper()
	current := store.Assignments["ntm-heartbeat"]
	startedAt := time.Now().UTC().Add(-time.Minute)
	current.DispatchState = assignmentstore.DispatchSending
	current.DispatchStartedAt = &startedAt
	current.DispatchAttempts = 1
	current.DispatchMailThread = coordinatorAssignmentThread(current.IdempotencyKey)
	current.DispatchReceiptID = ""
	current.DispatchedAt = nil
	current.PendingPrompt = "Continue the recorded assignment owned by " + current.ClaimActor
	current.PromptSHA256 = assignmentstore.PromptSHA256(current.PendingPrompt)
	current.PromptSent = ""
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	return store.Get(current.BeadID)
}

func TestRunCycleRecoversStrandedMailBeforeAdmissionAndRenewsItsLeases(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"admission paused", "planner unavailable"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			before := strandHeartbeatDispatch(t, store)
			var probes atomic.Int32
			serveRecoveryInbox(t, c, before.AgentName, []map[string]any{{
				"id": 9494, "subject": coordinatorAssignmentSubject(before.BeadID),
				"body_md": before.PendingPrompt, "thread_id": before.DispatchMailThread,
			}}, func(map[string]any) { probes.Add(1) })
			c.atomicCoordinatorFactory = func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
				t.Fatal("receipt maintenance dispatched a prompt")
				return nil
			}
			c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
				t.Fatal("a delivered assignment with a live owner lost its claim")
				return false, nil
			}
			plannerErr := errors.New("verified actionable plan is unavailable")
			plannerCalls := 0
			c.config.AutoAssign = mode == "planner unavailable"
			c.config.AssignOnlyIdle = false
			c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
				plannerCalls++
				if !c.config.AutoAssign {
					t.Fatal("paused admission consulted the planner")
				}
				return nil, plannerErr
			}

			for cycle := 0; cycle < 2; cycle++ {
				results, err := c.RunCycle(t.Context())
				if c.config.AutoAssign && !errors.Is(err, plannerErr) || !c.config.AutoAssign && err != nil || len(results) != 0 {
					t.Fatalf("cycle %d returned results=%+v err=%v", cycle, results, err)
				}
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				after := store.Get(before.BeadID)
				if after.DispatchState != assignmentstore.DispatchSent || after.DispatchReceiptID != "agent-mail-message-9494" ||
					after.PendingPrompt != "" || after.PromptSent != before.PendingPrompt || after.DispatchAttempts != before.DispatchAttempts ||
					after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor || after.OccupancyKey != before.OccupancyKey ||
					after.Status != before.Status || after.ClearState != assignmentstore.ClearStateNone || after.StrandedDispatchResolvedAt == nil {
					t.Fatalf("cycle %d did not repair the original delivery forward: %+v", cycle, after)
				}
				if after.ReservationExpiresAt == nil || !after.ReservationExpiresAt.After(time.Now().Add(time.Hour)) || after.ReservationRenewalError != "" ||
					len(client.renewRequests) != 1 || !reflect.DeepEqual(client.renewRequests[0].ReservationIDs, before.ReservationIDs) || len(client.releaseIDs) != 0 {
					t.Fatalf("cycle %d did not renew the original exact leases once: row=%+v renewals=%+v releases=%v", cycle, after, client.renewRequests, client.releaseIDs)
				}
			}
			if probes.Load() != 1 || c.config.AutoAssign && plannerCalls != 2 || !c.config.AutoAssign && plannerCalls != 0 {
				t.Fatalf("recovery replayed a probe or skipped the admission gate: probes=%d planner=%d", probes.Load(), plannerCalls)
			}
		})
	}
}

func TestMaintainAssignmentsRecoversStrandedReceiptDespiteUnavailableTopology(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	expiresAt := time.Now().UTC().Add(time.Hour)
	store.Assignments["ntm-heartbeat"].ReservationExpiresAt = &expiresAt
	before := strandHeartbeatDispatch(t, store)
	serveRecoveryInbox(t, c, before.AgentName, []map[string]any{{
		"id": 9495, "subject": coordinatorAssignmentSubject(before.BeadID),
		"body_md": before.PendingPrompt, "thread_id": before.DispatchMailThread,
	}}, nil)
	observationErr := errors.New("tmux topology is temporarily unavailable")
	setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, observationErr
	}, nil)
	c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
		t.Fatal("unavailable topology authorized claim release")
		return false, nil
	}
	if err := c.MaintainAssignments(t.Context()); !errors.Is(err, observationErr) {
		t.Fatalf("lost the independent observation error: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(before.BeadID)
	if after.DispatchState != assignmentstore.DispatchSent || after.DispatchReceiptID != "agent-mail-message-9495" ||
		after.IdempotencyKey != before.IdempotencyKey || after.OccupancyKey != before.OccupancyKey ||
		after.ClearState != assignmentstore.ClearStateNone || len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 {
		t.Fatalf("authoritative receipt recovery depended on pane availability: %+v", after)
	}
}

func TestMaintainAssignmentsRetainsInconclusiveStrandedMail(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unavailable inbox", "live owner", "unknown transport", "canceled probe"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			before := strandHeartbeatDispatch(t, store)
			if mode == "unknown transport" {
				store.Assignments[before.BeadID].DispatchMailThread = ""
				if err := store.Save(); err != nil {
					t.Fatal(err)
				}
				before = store.Get(before.BeadID)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			probes := 0
			c.dispatchDeliveryProbeFn = func(context.Context, *assignmentstore.Assignment) (assignmentstore.DispatchReceipt, bool, error) {
				probes++
				switch mode {
				case "unavailable inbox":
					return assignmentstore.DispatchReceipt{}, false, errors.New("mailbox response is incomplete")
				case "canceled probe":
					cancel()
					return assignmentstore.DispatchReceipt{}, false, context.Canceled
				case "unknown transport":
					t.Fatal("maintenance tried to infer a pane delivery from its mailbox")
				}
				return assignmentstore.DispatchReceipt{}, false, nil
			}
			c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
				t.Fatal("inconclusive evidence released the original claim")
				return false, nil
			}
			err := c.MaintainAssignments(ctx)
			if mode == "canceled probe" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("probe cancellation was lost: %v", err)
				}
			} else if err != nil {
				t.Fatalf("inconclusive evidence became a session-wide maintenance failure: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(before.BeadID)
			if !reflect.DeepEqual(before, after) || len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 {
				t.Fatalf("inconclusive delivery changed its ownership barrier: before=%+v after=%+v", before, after)
			}
			wantProbes := 1
			if mode == "unknown transport" {
				wantProbes = 0
			}
			if probes != wantProbes {
				t.Fatalf("probes=%d want=%d", probes, wantProbes)
			}
		})
	}
}

func TestMaintainAssignmentsRetiresUndeliveredStrandedMailAndRetriesCleanup(t *testing.T) {
	t.Parallel()
	c, store, client, claims := lostAssignmentCoordinator(t)
	before := strandHeartbeatDispatch(t, store)
	probes := 0
	c.dispatchDeliveryProbeFn = func(context.Context, *assignmentstore.Assignment) (assignmentstore.DispatchReceipt, bool, error) {
		probes++
		return assignmentstore.DispatchReceipt{}, false, nil
	}
	client.releaseErr = errors.New("exact lease release temporarily unavailable")
	if err := c.MaintainAssignments(t.Context()); err == nil {
		t.Fatal("interrupted retirement did not surface its cleanup error")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	interrupted := store.Get(before.BeadID)
	if interrupted.DispatchState != assignmentstore.DispatchPending || interrupted.PendingTerminalStatus != assignmentstore.StatusFailed ||
		interrupted.ClearState != assignmentstore.ClearStateReservationReleasing || interrupted.StrandedDispatchResolvedAt == nil ||
		!strings.Contains(interrupted.StrandedDispatchReason, before.AgentName) || *claims != 0 {
		t.Fatalf("non-delivery proof did not retain its exact cleanup barrier: %+v claims=%d", interrupted, *claims)
	}

	client.releaseErr = nil
	for cycle := 0; cycle < 2; cycle++ {
		if err := c.MaintainAssignments(t.Context()); err != nil {
			t.Fatalf("cleanup retry %d: %v", cycle, err)
		}
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(before.BeadID)
	if after.Status != assignmentstore.StatusFailed || after.ClearState != assignmentstore.ClearStateNone ||
		after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor || len(store.ListActive()) != 0 ||
		len(after.ReservationIDs) != 0 || *claims != 1 || probes != 1 || len(client.renewRequests) != 0 ||
		len(client.reservations) != 1 || client.reservations[0].ID != 999 {
		t.Fatalf("maintenance did not finish exactly the stranded generation: row=%+v claims=%d probes=%d leases=%v", after, *claims, probes, client.reservations)
	}
	for _, ids := range client.releaseIDs {
		if !reflect.DeepEqual(ids, before.ReservationIDs) {
			t.Fatalf("stranded cleanup widened lease scope: %v", ids)
		}
	}
}

func TestMaintainAssignmentsUnknownMailDoesNotStarveHealthyLease(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	unknownStore, request := strandedDispatchLedger(t, c.session, "ntm-unknown-mail", "%95", "RedLake")
	before := unknownStore.Get(request.BeadID)
	c.mailClient = &agentmail.Client{}
	c.dispatchDeliveryProbeFn = func(context.Context, *assignmentstore.Assignment) (assignmentstore.DispatchReceipt, bool, error) {
		return assignmentstore.DispatchReceipt{}, false, errors.New("mailbox unavailable")
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatalf("unrelated unknown send blocked maintenance: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, store.Get(request.BeadID)) || len(client.renewRequests) != 1 ||
		!reflect.DeepEqual(client.renewRequests[0].ReservationIDs, []int{941, 942}) || len(client.releaseIDs) != 0 {
		t.Fatalf("unrelated unknown send changed protection: row=%+v renewals=%+v releases=%v", store.Get(request.BeadID), client.renewRequests, client.releaseIDs)
	}
}
