package coordinator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func lostAssignmentCoordinator(t *testing.T) (*SessionCoordinator, *assignmentstore.AssignmentStore, *fakeCoordinatorReservationClient, *int) {
	t.Helper()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	current := store.Assignments["ntm-heartbeat"]
	current.DispatchReceiptID = "agent-mail-message-94"
	expires := time.Now().UTC().Add(time.Hour)
	current.ReservationExpiresAt = &expires
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%97", Index: 2, Title: c.session + "__cc_2", Type: tmux.AgentClaude}}}, nil
	}, nil)
	c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
		return map[string][]tmux.Pane{c.session: {{ID: "%97", Index: 2}}}, nil
	}
	claims := new(int)
	c.releaseWorkItemClaimFn = func(_ context.Context, project, bead, actor string) (bool, error) {
		if project != c.projectKey || bead != current.BeadID || actor != current.ClaimActor {
			t.Fatalf("release changed claim ownership: project=%q bead=%q actor=%q", project, bead, actor)
		}
		for _, lease := range client.reservations {
			if lease.ID == 941 || lease.ID == 942 {
				t.Fatal("claim reopened before its exact leases were released")
			}
		}
		*claims++
		return true, nil
	}
	return c, store, client, claims
}

// pendingLostAssignmentCoordinator records the crash window after the exact
// claim and leases were saved but before transport delivery. The retained
// intent could be retried only on its original, now missing physical pane.
func pendingLostAssignmentCoordinator(t *testing.T) (*SessionCoordinator, *assignmentstore.AssignmentStore, *fakeCoordinatorReservationClient, *int) {
	t.Helper()
	c, store, client, claims := lostAssignmentCoordinator(t)
	current := store.Assignments["ntm-heartbeat"]
	claimedAt := time.Now().UTC().Add(-time.Minute)
	current.Status = assignmentstore.StatusClaimed
	current.ClaimState = assignmentstore.ClaimClaimed
	current.ClaimStatus = "in_progress"
	current.ClaimedAt = &claimedAt
	current.DispatchState = assignmentstore.DispatchPending
	current.DispatchReceiptID = ""
	current.DispatchedAt = nil
	current.PromptSent = ""
	current.PendingPrompt = "durable work that never reached its owner"
	current.PromptSHA256 = assignmentstore.PromptSHA256(current.PendingPrompt)
	current.IntentSHA256 = current.PromptSHA256
	current.ReservationInputPaths = append([]string(nil), current.ReservationRequested...)
	current.ReservationAttempts = 1
	current.ReservationStartedAt = &claimedAt
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	return c, store, client, claims
}

func TestRunCycleRetiresPendingAssignmentWhenOwnerDisappears(t *testing.T) {
	t.Parallel()
	for _, phase := range []assignmentstore.AssignmentStatus{assignmentstore.StatusClaiming, assignmentstore.StatusClaimed} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := pendingLostAssignmentCoordinator(t)
			current := store.Assignments["ntm-heartbeat"]
			current.Status = phase
			if phase == assignmentstore.StatusClaiming {
				// A lost claim response still requires the live exact actor proof.
				current.ClaimState = assignmentstore.ClaimUnknown
				current.ClaimedAt = nil
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			before := store.Get(current.BeadID)
			results, err := c.RunCycle(t.Context())
			if err != nil || len(results) != 0 {
				t.Fatalf("pending-owner maintenance results=%+v error=%v", results, err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(before.BeadID)
			if after.Status != assignmentstore.StatusFailed || !strings.Contains(after.FailReason, "undelivered assignment owner") ||
				after.DispatchState != assignmentstore.DispatchPending || after.DispatchReceiptID != "" || after.DispatchedAt != nil || after.PromptSent != "" ||
				after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor ||
				after.ClearState != assignmentstore.ClearStateNone || len(store.ListActive()) != 0 {
				t.Fatalf("pending recovery fabricated delivery or retained stranded work: %+v", after)
			}
			if *claims != 1 || !reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) ||
				len(client.reservations) != 1 || client.reservations[0].ID != 999 || len(client.renewRequests) != 0 {
				t.Fatalf("pending cleanup widened scope: claims=%d releases=%v remaining=%v", *claims, client.releaseIDs, client.reservations)
			}
			if _, err := c.RunCycle(t.Context()); err != nil || *claims != 1 || len(client.releaseIDs) != 1 {
				t.Fatalf("retired pending generation repeated cleanup: claims=%d releases=%v error=%v", *claims, client.releaseIDs, err)
			}
		})
	}
}

func TestPendingAssignmentRecoveryRecognizesKnownAbsenceOfLeases(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"not started", "known failed", "completed empty optional"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := pendingLostAssignmentCoordinator(t)
			current := store.Assignments["ntm-heartbeat"]
			current.ReservationIDs, current.ReservedPaths, current.ReservationExpiresAt = nil, nil, nil
			client.reservations = client.reservations[2:] // Only the unrelated task has a lease.
			switch phase {
			case "not started":
				current.ReservationState = assignmentstore.ReservationPending
				current.ReservationAttempts, current.ReservationStartedAt, current.ReservationCompleted = 0, nil, false
			case "known failed":
				current.ReservationState = assignmentstore.ReservationFailed
				current.ReservationCompleted = false
				current.ReservationError = "reservation rejected before acquisition"
			case "completed empty optional":
				current.ReservationRequired = false
				current.ReservationInputPaths, current.ReservationRequested = nil, nil
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.RunCycle(t.Context()); err != nil {
				t.Fatalf("retire pending intent with known absent lease: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(current.BeadID); after.Status != assignmentstore.StatusFailed || after.DispatchState != assignmentstore.DispatchPending ||
				*claims != 1 || len(client.releaseIDs) != 0 || len(client.reservations) != 1 || client.reservations[0].ID != 999 {
				t.Fatalf("no-lease recovery changed unrelated protection: assignment=%+v claims=%d releases=%v remaining=%v", after, *claims, client.releaseIDs, client.reservations)
			}
		})
	}
}

func TestPendingAssignmentRecoveryPreservesUnknownExternalOutcomes(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"unknown send", "missing dispatch state", "sent timestamp", "sent prompt", "unknown reservation", "acquiring reservation", "partial reservation", "inconsistent completed reservation", "unrecorded optional reservation", "inconsistent pending reservation"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := pendingLostAssignmentCoordinator(t)
			current := store.Assignments["ntm-heartbeat"]
			switch failure {
			case "unknown send":
				current.DispatchState = assignmentstore.DispatchSending
			case "missing dispatch state":
				current.DispatchState = ""
			case "sent timestamp":
				at := time.Now().UTC()
				current.DispatchedAt = &at
			case "sent prompt":
				current.PromptSent = current.PendingPrompt
			case "unknown reservation", "unrecorded optional reservation":
				current.ReservationState, current.ReservationCompleted = assignmentstore.ReservationUnknown, false
				if failure == "unrecorded optional reservation" {
					current.ReservationRequired = false
					current.ReservationIDs, current.ReservedPaths, current.ReservationExpiresAt = nil, nil, nil
				}
			case "acquiring reservation":
				current.ReservationState, current.ReservationCompleted = assignmentstore.ReservationReserving, false
			case "partial reservation":
				current.ReservationCompleted = false
				current.ReservationError = "partial grant requires reconciliation"
			case "inconsistent completed reservation":
				current.ReservationError = "partial grant contradicts completion"
			case "inconsistent pending reservation":
				current.ReservationState, current.ReservationCompleted = assignmentstore.ReservationPending, false
				current.ReservationIDs, current.ReservedPaths, current.ReservationExpiresAt = nil, nil, nil
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			before := store.Get(current.BeadID)
			_, _ = c.RunCycle(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(current.BeadID); !reflect.DeepEqual(before, after) || *claims != 0 || len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 {
				t.Fatalf("uncertain pending work was retired: before=%+v after=%+v claims=%d releases=%v", before, after, *claims, client.releaseIDs)
			}
		})
	}
}

func TestPendingAssignmentOwnerRecoveryWaitsForActiveSender(t *testing.T) {
	t.Parallel()
	c, store, client, claims := pendingLostAssignmentCoordinator(t)
	before := store.Get("ntm-heartbeat")
	unlock, err := store.AcquireExternalCleanupLock(t.Context(), before.BeadID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		t.Fatal("owner-loss proof ran before waiting for the sender's cleanup lock")
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.RunCycle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active sender did not fence pending cleanup: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if after := store.Get(before.BeadID); !reflect.DeepEqual(before, after) || *claims != 0 || len(client.releaseIDs) != 0 {
		t.Fatalf("pending recovery raced active dispatch: before=%+v after=%+v claims=%d releases=%v", before, after, *claims, client.releaseIDs)
	}
}

func setLostAssignmentObservation(c *SessionCoordinator, list func(context.Context, string) ([]tmux.PaneActivity, error), captureErr error) {
	c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
		ListPanes: list,
		CapturePane: func(context.Context, string, int) (string, error) {
			return idleCapture, captureErr
		},
	})
}

func setRetainedDeadAssignmentOwner(c *SessionCoordinator) []tmux.PaneActivity {
	panes := []tmux.PaneActivity{
		{Pane: tmux.Pane{ID: "%94", Index: 1, Title: c.session + "__cc_1", Type: tmux.AgentClaude, Dead: true}},
		{Pane: tmux.Pane{ID: "%97", Index: 2, Title: c.session + "__cc_2", Type: tmux.AgentClaude}},
	}
	setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		return panes, nil
	}, nil)
	c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
		return map[string][]tmux.Pane{c.session: {panes[0].Pane, panes[1].Pane}}, nil
	}
	return panes
}

func TestRunCycleRecoversDeliveredAssignmentFromRetainedDeadOwner(t *testing.T) {
	t.Parallel()
	for _, capture := range []string{"readable", "unreadable"} {
		t.Run(capture, func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := lostAssignmentCoordinator(t)
			panes := setRetainedDeadAssignmentOwner(c)
			if capture == "unreadable" {
				c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
					ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) { return panes, nil },
					CapturePane: func(_ context.Context, paneID string, _ int) (string, error) {
						if paneID == "%94" {
							return "", errors.New("retained dead pane capture unavailable")
						}
						return idleCapture, nil
					},
				})
			}
			before := store.Get("ntm-heartbeat")
			if _, err := c.RunCycle(t.Context()); err != nil {
				t.Fatalf("recover retained dead owner: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(before.BeadID)
			if after.Status != assignmentstore.StatusFailed || !strings.Contains(after.FailReason, "retained dead physical pane %94") ||
				after.DispatchState != assignmentstore.DispatchSent || after.DispatchReceiptID != before.DispatchReceiptID ||
				after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor ||
				after.ClearState != assignmentstore.ClearStateNone || len(store.ListActive()) != 0 {
				t.Fatalf("dead owner recovery lost its durable delivery evidence: %+v", after)
			}
			if *claims != 1 || !reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) ||
				len(client.reservations) != 1 || client.reservations[0].ID != 999 || len(client.renewRequests) != 0 {
				t.Fatalf("dead owner cleanup changed scope: claims=%d releases=%v remaining=%v", *claims, client.releaseIDs, client.reservations)
			}
			if _, tracked := c.GetAgents()["%94"]; tracked {
				t.Fatal("retained dead pane remained an assignment candidate")
			}
			if topology, _, ok := c.assignmentOwnerTopology(); !ok {
				t.Fatal("dead owner recovery invalidated successful physical topology")
			} else if _, present := topology["%94"]; !present {
				t.Fatal("retained dead pane disappeared from physical topology")
			}
			if _, err := c.RunCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if *claims != 1 || len(client.releaseIDs) != 1 {
				t.Fatal("repeated dead owner observation replayed cleanup")
			}
		})
	}
}

func TestRetainedDeadOwnerRecoveryRequiresCurrentExclusiveOwnership(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{
		"local topology unavailable", "revived during proof", "revived during server query",
		"moved to another session", "recipient rebound locally", "recipient rebound during server query",
		"recipient rebound in another session", "server topology unavailable", "claim owner changed", "reservation owner changed",
	} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := lostAssignmentCoordinator(t)
			panes := setRetainedDeadAssignmentOwner(c)
			current := store.Assignments["ntm-heartbeat"]
			switch failure {
			case "local topology unavailable":
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					return nil, errors.New("tmux unavailable")
				}, nil)
			case "revived during proof":
				calls := 0
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					calls++
					snapshot := append([]tmux.PaneActivity(nil), panes...)
					if calls > 1 {
						snapshot[0].Pane.Dead = false
					}
					return snapshot, nil
				}, nil)
			case "revived during server query":
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					revived := panes[0].Pane
					revived.Dead = false
					return map[string][]tmux.Pane{c.session: {revived, panes[1].Pane}}, nil
				}
			case "moved to another session":
				otherSession := testSessionName(t, "other-session")
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					return map[string][]tmux.Pane{c.session: {panes[1].Pane}, otherSession: {panes[0].Pane}}, nil
				}
			case "recipient rebound locally", "recipient rebound during server query":
				rebind := func() {
					registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
					if err != nil {
						t.Fatal(err)
					}
					// Keep the original binding to exercise the rebound-recipient guard.
					registry.PaneIDMap["%97"] = current.AgentName
					if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
						t.Fatal(err)
					}
				}
				if failure == "recipient rebound locally" {
					rebind()
				} else {
					c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
						rebind()
						return map[string][]tmux.Pane{c.session: {panes[0].Pane, panes[1].Pane}}, nil
					}
				}
			case "recipient rebound in another session":
				otherSession := testSessionName(t, "other-session")
				registry := agentmail.NewSessionAgentRegistry(otherSession, c.projectKey)
				registry.AddAgent("other-user", "%98", current.AgentName)
				if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
					t.Fatal(err)
				}
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					return map[string][]tmux.Pane{c.session: {panes[0].Pane, panes[1].Pane}, otherSession: {{ID: "%98", Type: tmux.AgentUser}}}, nil
				}
			case "server topology unavailable":
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					return nil, errors.New("global list unavailable")
				}
			case "claim owner changed":
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					return &bv.BeadAssignmentDetails{ID: current.BeadID, Status: "in_progress", Assignee: "DifferentGeneration"}, nil
				}
			case "reservation owner changed":
				current.ReservationAgent = "RedLake"
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			before := store.Get(current.BeadID)
			_, _ = c.RunCycle(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(before.BeadID); !reflect.DeepEqual(before, after) || *claims != 0 || len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 {
				t.Fatalf("unproven dead owner recovery changed ownership: before=%+v after=%+v claims=%d releases=%v", before, after, *claims, client.releaseIDs)
			}
		})
	}
}

func TestRunCycleRecoversDeliveredAssignmentFromProvenLostOwner(t *testing.T) {
	t.Parallel()
	c, store, client, claims := lostAssignmentCoordinator(t)
	before := store.Get("ntm-heartbeat")
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("recover lost assignment: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(before.BeadID)
	if after.Status != assignmentstore.StatusFailed || !strings.Contains(after.FailReason, "%94") ||
		after.DispatchState != assignmentstore.DispatchSent || after.DispatchReceiptID != before.DispatchReceiptID ||
		after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor ||
		after.ClearState != assignmentstore.ClearStateNone || len(after.ReservationIDs) != 0 ||
		len(store.ListActive()) != 0 || len(store.ListPendingCompletionEvents()) != 0 {
		t.Fatalf("lost assignment was not retired with its delivery evidence intact: %+v", after)
	}
	if *claims != 1 || len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{941, 942}) ||
		len(client.reservations) != 1 || client.reservations[0].ID != 999 || len(client.renewRequests) != 0 {
		t.Fatalf("cleanup widened scope: claims=%d releases=%v remaining=%v renewals=%v", *claims, client.releaseIDs, client.reservations, client.renewRequests)
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if *claims != 1 || len(client.releaseIDs) != 1 {
		t.Fatal("repeated observation replayed external cleanup")
	}
}

func TestLostAssignmentRecoveryRequiresCompleteOwnershipProof(t *testing.T) {
	t.Parallel()
	testLostAssignmentRecoveryRequiresCompleteOwnershipProof(t, false)
}

func TestPendingAssignmentRecoveryRequiresCompleteOwnershipProof(t *testing.T) {
	t.Parallel()
	testLostAssignmentRecoveryRequiresCompleteOwnershipProof(t, true)
}

func testLostAssignmentRecoveryRequiresCompleteOwnershipProof(t *testing.T, pending bool) {
	t.Helper()
	for _, failure := range []string{
		"topology unavailable", "empty pane identity", "repeated pane identity", "unreadable live owner", "unrecognized live owner",
		"owner returned during proof", "recipient rebound", "registry owner changed", "claim owner changed", "claim unreadable",
		"pane moved to another session", "recipient rebound in another session", "server topology unavailable", "server topology incomplete",
		"recipient rebound during server query", "recipient rebound to existing pane during server query",
		"inconsistent delivery evidence", "reservation target changed", "reservation owner changed", "reservation IDs missing",
	} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			fixture := lostAssignmentCoordinator
			if pending {
				fixture = pendingLostAssignmentCoordinator
			}
			c, store, client, claims := fixture(t)
			current := store.Assignments["ntm-heartbeat"]
			switch failure {
			case "topology unavailable":
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					return nil, errors.New("tmux unavailable")
				}, nil)
			case "empty pane identity", "repeated pane identity", "unreadable live owner", "unrecognized live owner":
				id, agentType := "%94", tmux.AgentClaude
				var captureErr error
				if failure == "empty pane identity" {
					id = ""
				}
				if failure == "unrecognized live owner" {
					agentType = tmux.AgentUser
				}
				if failure == "unreadable live owner" {
					captureErr = errors.New("capture unavailable")
				}
				panes := []tmux.PaneActivity{{Pane: tmux.Pane{ID: id, Type: agentType}}}
				if failure == "repeated pane identity" {
					panes = []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%97", Type: agentType}}, {Pane: tmux.Pane{ID: "%97", Type: agentType}}}
				}
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) { return panes, nil }, captureErr)
			case "owner returned during proof":
				calls := 0
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					calls++
					id := "%97"
					if calls > 1 {
						id = "%94"
					}
					return []tmux.PaneActivity{{Pane: tmux.Pane{ID: id, Type: tmux.AgentClaude}}}, nil
				}, nil)
			case "recipient rebound", "registry owner changed":
				registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
				if err != nil || registry == nil {
					t.Fatalf("load registry before changing owner: %+v, %v", registry, err)
				}
				registry.PaneIDMap["%94"] = current.AgentName
				if failure == "recipient rebound" {
					// Even an unrecognized live pane is evidence that this name
					// may still act on its delivered Agent Mail assignment.
					registry.PaneIDMap["%97"] = current.AgentName
					setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
						return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%97", Type: tmux.AgentUser}}}, nil
					}, nil)
				} else {
					registry.PaneIDMap["%94"] = "RedLake"
				}
				if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
					t.Fatal(err)
				}
			case "claim owner changed", "claim unreadable":
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					if failure == "claim unreadable" {
						return nil, errors.New("br unavailable")
					}
					return &bv.BeadAssignmentDetails{ID: current.BeadID, Status: "in_progress", Assignee: "DifferentGeneration"}, nil
				}
			case "pane moved to another session", "recipient rebound in another session", "server topology unavailable", "server topology incomplete":
				otherSession := testSessionName(t, "other-session")
				if failure == "recipient rebound in another session" {
					registry := agentmail.NewSessionAgentRegistry(otherSession, c.projectKey)
					registry.AddAgent("other-user", "%98", current.AgentName)
					if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
						t.Fatal(err)
					}
				}
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					if failure == "server topology unavailable" {
						return nil, errors.New("global list unavailable")
					}
					if failure == "server topology incomplete" {
						return map[string][]tmux.Pane{}, nil
					}
					id := "%98"
					if failure == "pane moved to another session" {
						id = "%94"
					}
					return map[string][]tmux.Pane{c.session: {{ID: "%97"}}, otherSession: {{ID: id}}}, nil
				}
			case "recipient rebound during server query", "recipient rebound to existing pane during server query":
				c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
					registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
					if err != nil {
						t.Fatal(err)
					}
					panes := []tmux.Pane{{ID: "%97"}}
					rebound := "%97"
					if failure == "recipient rebound during server query" {
						rebound = "%98"
						panes = append(panes, tmux.Pane{ID: rebound})
					}
					// Keep the old binding too so this exercises the fresh
					// live-recipient check, not only missing original metadata.
					registry.PaneIDMap[rebound] = current.AgentName
					if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
						t.Fatal(err)
					}
					return map[string][]tmux.Pane{c.session: panes}, nil
				}
			case "inconsistent delivery evidence":
				current.DispatchReceiptID = ""
				if pending {
					current.DispatchReceiptID = "delivery-despite-pending-state"
				}
			case "reservation target changed":
				current.ReservationTarget = "%98"
			case "reservation owner changed":
				current.ReservationAgent = "RedLake"
			case "reservation IDs missing":
				current.ReservationIDs = nil
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			before := store.Get(current.BeadID)
			_, _ = c.RunCycle(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(current.BeadID); !reflect.DeepEqual(before, after) || *claims != 0 || len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 {
				t.Fatalf("uncertain owner lost its assignment: before=%+v after=%+v claims=%d releases=%v", before, after, *claims, client.releaseIDs)
			}
		})
	}
}

func TestLostAssignmentCleanupRetryPreservesOutboxAndBlocksNewWork(t *testing.T) {
	t.Parallel()
	testLostAssignmentCleanupRetryPreservesOutboxAndBlocksNewWork(t, false)
}

func TestPendingAssignmentCleanupRetryPreservesOutboxAndBlocksNewWork(t *testing.T) {
	t.Parallel()
	testLostAssignmentCleanupRetryPreservesOutboxAndBlocksNewWork(t, true)
}

func testLostAssignmentCleanupRetryPreservesOutboxAndBlocksNewWork(t *testing.T, pending bool) {
	t.Helper()
	fixture := lostAssignmentCoordinator
	if pending {
		fixture = pendingLostAssignmentCoordinator
	}
	c, store, client, claims := fixture(t)
	c.WithCompletionEvents()
	c.config.AutoAssign = true
	client.releaseErr = errors.New("lease server unavailable")
	dispatchPasses := 0
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		dispatchPasses++
		fresh, err := assignmentstore.LoadStoreStrictReadOnly(c.session)
		if err != nil {
			t.Fatal(err)
		}
		if row := fresh.Get("ntm-heartbeat"); row.Status != assignmentstore.StatusFailed || row.ClearState != assignmentstore.ClearStateNone || *claims != 1 {
			t.Fatalf("new work admitted before cleanup completed: %+v claims=%d", row, *claims)
		}
		return nil, nil
	}
	if _, err := c.RunCycle(t.Context()); err == nil {
		t.Fatal("unreleased leases reported recovery success")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	barrier := store.Get("ntm-heartbeat")
	eventID := barrier.PendingCompletionEventID
	if barrier.PendingTerminalStatus != assignmentstore.StatusFailed || barrier.ClearState != assignmentstore.ClearStateReservationReleasing ||
		eventID == "" || dispatchPasses != 0 || *claims != 0 || len(store.ListPendingCompletionEvents()) != 0 {
		t.Fatalf("failed cleanup lost its barrier or admitted work: %+v", barrier)
	}
	failedAttempts := len(client.releaseIDs)
	client.releaseErr = nil
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		t.Fatal("retry tried to reconstruct already committed owner-loss proof")
		return nil, nil
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("resume owner loss cleanup: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	terminal := store.Get(barrier.BeadID)
	if dispatchPasses != 1 || *claims != 1 || len(client.releaseIDs) != failedAttempts+1 || terminal.PendingCompletionEventID != eventID || len(store.ListPendingCompletionEvents()) != 1 {
		t.Fatalf("cleanup retry lost or duplicated the failed completion: %+v claims=%d releases=%v", terminal, *claims, client.releaseIDs)
	}
	const consumer = "lost-owner-consumer"
	if _, claimed, err := store.ClaimPendingCompletionEvent(t.Context(), terminal.BeadID, eventID, consumer, time.Minute); err != nil || !claimed {
		t.Fatalf("claim failed completion: claimed=%t err=%v", claimed, err)
	}
	if acked, err := store.AcknowledgeCompletionEvent(t.Context(), terminal.BeadID, eventID, consumer); err != nil || !acked {
		t.Fatalf("acknowledge failed completion: acked=%t err=%v", acked, err)
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if *claims != 1 || len(client.releaseIDs) != failedAttempts+1 || len(store.ListPendingCompletionEvents()) != 0 {
		t.Fatal("later maintenance replayed cleanup or resurrected an acknowledged event")
	}
}

func TestLostAssignmentRecoveryAllowsOrdinaryAdmissionAfterCleanup(t *testing.T) {
	t.Parallel()
	testAssignmentOwnerRecoveryAllowsOrdinaryAdmission(t, false, false)
}

func TestRetainedDeadAssignmentRecoveryAllowsOrdinaryAdmissionAfterCleanup(t *testing.T) {
	t.Parallel()
	testAssignmentOwnerRecoveryAllowsOrdinaryAdmission(t, true, false)
}

func TestPendingAssignmentRecoveryAllowsOrdinaryAdmissionAfterCleanup(t *testing.T) {
	t.Parallel()
	for _, retainedDead := range []bool{false, true} {
		name := "missing owner"
		if retainedDead {
			name = "retained dead owner"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testAssignmentOwnerRecoveryAllowsOrdinaryAdmission(t, retainedDead, true)
		})
	}
}

func testAssignmentOwnerRecoveryAllowsOrdinaryAdmission(t *testing.T, retainedDead, pending bool) {
	t.Helper()
	fixture := lostAssignmentCoordinator
	if pending {
		fixture = pendingLostAssignmentCoordinator
	}
	c, store, client, claims := fixture(t)
	if retainedDead {
		setRetainedDeadAssignmentOwner(c)
	}
	c.config.AutoAssign, c.config.IdleThreshold = true, 0
	c.mailClient = &agentmail.Client{}
	registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
	if err != nil {
		t.Fatal(err)
	}
	registry.AddAgent(c.session+"__cc_2", "%97", "GreenLake")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		details := &bv.BeadAssignmentDetails{ID: "ntm-heartbeat", Title: "Recover interrupted work", IssueType: "task", Status: "in_progress", Assignee: "BlueLake:heartbeat-generation"}
		if *claims > 0 {
			details.Status, details.Assignee = "open", ""
		}
		return details, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		if *claims != 1 || len(client.releaseIDs) != 1 {
			t.Fatal("planned replacement work before ownership cleanup")
		}
		return []bv.TriageRecommendation{{ID: "ntm-heartbeat", Title: "Recover interrupted work", Type: "task", Status: "open", Score: 1}}, nil
	}
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		return successfulCoordinatorAtomicFactory("replacement-delivery")(store).
			WithWorkItemStatusPort(assignmentstore.WorkItemStatusFunc(func(context.Context, string) (string, error) {
				return "open", nil
			}))
	}
	results, err := c.RunCycle(t.Context())
	if err != nil || len(results) != 1 || !results[0].Success {
		t.Fatalf("normal admission did not recover available work: results=%+v err=%v", results, err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	current := store.Get("ntm-heartbeat")
	if current.Status != assignmentstore.StatusAssigned || current.DispatchReceiptID != "replacement-delivery" ||
		current.DispatchTarget != "%97" || current.AgentName != "GreenLake" || current.IdempotencyKey == "heartbeat-generation" {
		t.Fatalf("replacement reused the dead owner's dispatch generation: %+v", current)
	}
}

func TestLostAssignmentRecoveryCancellationAndStaleTopologyDoNotRelease(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"stale topology", "canceled proof"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			c, store, client, claims := lostAssignmentCoordinator(t)
			before := store.Get("ntm-heartbeat")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if stage == "stale topology" {
				setCoordinatorLivePanes(c, "%97")
				c.livePaneTopologyAt = time.Now().Add(-time.Hour)
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					return nil, errors.New("fresh topology unavailable")
				}, nil)
				if err := c.reconcileLostAssignments(ctx, store); err == nil {
					t.Fatal("stale topology authorized recovery without a fresh observation")
				}
			} else {
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					cancel()
					return nil, context.Canceled
				}
				if _, err := c.RunCycle(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation was lost: %v", err)
				}
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(before.BeadID); !reflect.DeepEqual(before, after) || *claims != 0 || len(client.releaseIDs) != 0 {
				t.Fatalf("unproven owner loss mutated the assignment: %+v", after)
			}
		})
	}
}

// bd-0y8oj: lost-owner recovery proves an owner's absence under a 30-second
// budget, NTM's own. The production server-wide pane listing ran with that
// budget's deadline, which tmux's process-wide circuit breaker counts as a
// wedged server when it expires: five recoveries whose budget ran out
// mid-listing refused every tmux command in the process. The listing must see
// the budget's end as a cancellation, and none may be issued once it has
// ended; a call's own timeout must still count. tmux here answers its
// version, and logs and hangs on everything else.
func TestLostOwnerFleetListingBudgetLeavesTheBreakerClosed(t *testing.T) {
	dir := t.TempDir()
	stub, calls := filepath.Join(dir, "tmux"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\ncase \"$1\" in\n  -V) echo 'tmux 3.4' ;;\n  *) echo \"$*\" >> '" + calls + "'; exec sleep 30 ;;\nesac\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	originalClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = originalClient })
	client := tmux.NewClient("")
	client.Binary = stub
	tmux.DefaultClient = client

	c, store, _, _ := lostAssignmentCoordinator(t)
	setRetainedDeadAssignmentOwner(c)
	c.allPanesForRecoveryFn = nil // the production listing
	current := store.Assignments["ntm-heartbeat"]
	// More budgets end mid-listing than the breaker's failure threshold.
	for range 6 {
		budget, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		err := c.verifyAssignmentOwnerLoss(budget, current)
		cancel()
		if err == nil {
			t.Fatal("owner loss proven although the server-wide listing never answered")
		}
	}
	logged, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(logged), "list-panes") {
		t.Fatalf("no server-wide listing was in flight when a budget ended (%v): the test exercised nothing\n%s", err, logged)
	}
	if _, err := client.RunContext(t.Context(), "-V"); err != nil {
		t.Fatalf("after recovery budgets ended mid-listing, tmux was refused: %v\nlistings:\n%s", err, logged)
	}
	// A call's own timeout is still evidence of a wedged server.
	for range 6 {
		call, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := client.RunContext(call, "list-panes")
		cancel()
		if errors.Is(err, tmux.ErrCircuitOpen) {
			break
		}
	}
	if _, err := client.RunContext(t.Context(), "-V"); !errors.Is(err, tmux.ErrCircuitOpen) {
		t.Fatalf("timed-out calls left the breaker closed: %v", err)
	}
}
