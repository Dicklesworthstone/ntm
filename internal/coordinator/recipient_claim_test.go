package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func runRecipientClaimBR(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "br", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("br %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, output, stderr.Bytes())
	}
	return output
}

// Keep real Beads storage and mutation paths: the rename's event history is
// the ownership proof being exercised, not an assumed familiar agent name.
func recipientClaimTestCoordinator(t *testing.T, retainedActor bool) (*SessionCoordinator, *assignmentstore.AssignmentStore, *fakeCoordinatorReservationClient, *assignmentstore.Assignment) {
	t.Helper()
	if _, err := exec.LookPath("br"); err != nil {
		t.Skip("br is not installed")
	}
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	runRecipientClaimBR(t, c.projectKey, "init", "--prefix", "ntm")
	output := runRecipientClaimBR(t, c.projectKey, "create", "--title", "Recipient-owned assignment", "--type", "task", "--json")
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &created); err != nil || created.ID == "" {
		t.Fatalf("parse real Beads fixture: %v output=%s", err, output)
	}
	current := store.Get("ntm-heartbeat")
	delete(store.Assignments, current.BeadID)
	current.BeadID = created.ID
	current.ClaimActor = assignmentstore.StableClaimActor(current.AgentName, current.IdempotencyKey)
	if retainedActor {
		// Replacing a delivered worker keeps the predecessor's exact tracker
		// actor while changing the recipient and idempotency generation.
		current.ClaimActor = assignmentstore.StableClaimActor("OriginalAgent", "predecessor-generation")
	}
	claim, err := bv.ClaimBead(t.Context(), c.projectKey, current.BeadID, current.ClaimActor)
	if err != nil {
		t.Fatalf("claim real Beads fixture: %v", err)
	}
	current.ClaimState = assignmentstore.ClaimClaimed
	current.ClaimStatus = claim.Status
	current.ClaimedAt = &claim.ClaimedAt
	current.DispatchReceiptID = "agent-mail-recipient-claim"
	store.Assignments[current.BeadID] = current
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	for i := range client.reservations {
		if client.reservations[i].ID == 941 || client.reservations[i].ID == 942 {
			client.reservations[i].Reason = "bead assignment: " + current.BeadID
		}
	}
	runRecipientClaimBR(t, c.projectKey, "update", current.BeadID, "--assignee", current.AgentName)
	c.workItemDetailsFn, c.workItemStatusFn, c.releaseWorkItemClaimFn = nil, nil, nil
	return c, store, client, store.Get(current.BeadID)
}

func TestRecipientClaimLostOwnerRecoveryRealBR(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		retainedActor bool
		newOwner      string
	}{
		{name: "delivered recipient"},
		{name: "replacement retained predecessor actor", retainedActor: true},
		{name: "new owner preserved", newOwner: "OtherAgent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, store, client, before := recipientClaimTestCoordinator(t, tc.retainedActor)
			if tc.newOwner != "" {
				runRecipientClaimBR(t, c.projectKey, "update", before.BeadID, "--assignee", tc.newOwner)
			}
			setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
				return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%97", Index: 2, Title: c.session + "__cc_2", Type: tmux.AgentClaude}}}, nil
			}, nil)
			c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
				return map[string][]tmux.Pane{c.session: {{ID: "%97", Index: 2}}}, nil
			}
			_, cycleErr := c.RunCycle(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(before.BeadID)
			details, err := bv.GetBeadAssignmentDetailsContext(t.Context(), c.projectKey, before.BeadID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.newOwner != "" {
				if cycleErr == nil || after.Status != assignmentstore.StatusWorking ||
					details.Assignee != tc.newOwner || details.Status != "in_progress" ||
					len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 || len(client.reservations) != 3 {
					t.Fatalf("lost-owner recovery changed someone else's work: assignment=%+v bead=%+v releases=%v renewals=%v err=%v", after, details, client.releaseIDs, client.renewRequests, cycleErr)
				}
				return
			}
			if cycleErr != nil || after.Status != assignmentstore.StatusFailed || after.ClearState != assignmentstore.ClearStateNone ||
				after.IdempotencyKey != before.IdempotencyKey || after.ClaimActor != before.ClaimActor ||
				after.DispatchState != assignmentstore.DispatchSent || after.DispatchReceiptID != before.DispatchReceiptID ||
				details.Assignee != "" || details.Status != "open" || len(store.ListActive()) != 0 {
				t.Fatalf("recipient claim did not recover with its delivery evidence: assignment=%+v bead=%+v err=%v", after, details, cycleErr)
			}
			if !reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) ||
				len(client.reservations) != 1 || client.reservations[0].ID != 999 || len(client.renewRequests) != 0 {
				t.Fatalf("recipient cleanup changed lease scope: releases=%v remaining=%v renewals=%v", client.releaseIDs, client.reservations, client.renewRequests)
			}
			if _, err := c.RunCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(client.releaseIDs) != 1 {
				t.Fatal("repeated observation replayed recipient claim cleanup")
			}
		})
	}
}

func TestRecipientClaimMaintenanceRealBR(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		retainedActor bool
		status        string
		newOwner      string
		wantRenewal   bool
		wantRetired   bool
	}{
		{name: "active recipient renews", status: "in_progress", wantRenewal: true},
		{name: "replacement recipient renews", status: "in_progress", retainedActor: true, wantRenewal: true},
		{name: "held recipient remains owned", status: "blocked"},
		{name: "handoff preserves new owner", status: "blocked", newOwner: "OtherAgent", wantRetired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, store, client, before := recipientClaimTestCoordinator(t, tc.retainedActor)
			args := []string{"update", before.BeadID, "--status", tc.status}
			if tc.newOwner != "" {
				args = append(args, "--assignee", tc.newOwner)
			}
			runRecipientClaimBR(t, c.projectKey, args...)
			maintenanceErr := c.MaintainAssignments(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(before.BeadID)
			details, err := bv.GetBeadAssignmentDetailsContext(t.Context(), c.projectKey, before.BeadID)
			if err != nil {
				t.Fatal(err)
			}
			wantOwner := before.AgentName
			if tc.newOwner != "" {
				wantOwner = tc.newOwner
			}
			if details.Assignee != wantOwner || details.Status != tc.status || after.ClaimActor != before.ClaimActor || after.DispatchReceiptID != before.DispatchReceiptID {
				t.Fatalf("maintenance changed claim or delivery identity: assignment=%+v bead=%+v", after, details)
			}
			if tc.wantRetired {
				if maintenanceErr != nil || after.Status != assignmentstore.StatusCompleted || len(store.ListActive()) != 0 ||
					!reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) || len(client.reservations) != 1 || client.reservations[0].ID != 999 {
					t.Fatalf("handoff did not release only the prior generation: assignment=%+v releases=%v remaining=%v err=%v", after, client.releaseIDs, client.reservations, maintenanceErr)
				}
			} else if after.Status != assignmentstore.StatusWorking || len(client.releaseIDs) != 0 || len(client.reservations) != 3 {
				t.Fatalf("recipient rename was mistaken for a handoff: assignment=%+v releases=%v err=%v", after, client.releaseIDs, maintenanceErr)
			}
			if tc.wantRenewal {
				if maintenanceErr != nil || len(client.renewRequests) != 1 || after.ReservationRenewalError != "" ||
					!after.ReservationExpiresAt.Equal(before.ReservationExpiresAt.Add(time.Hour)) ||
					!reflect.DeepEqual(client.renewRequests[0].ReservationIDs, []int{941, 942}) {
					t.Fatalf("recipient alias lost lease protection: assignment=%+v renewals=%v err=%v", after, client.renewRequests, maintenanceErr)
				}
			} else if len(client.renewRequests) != 0 || (!tc.wantRetired && maintenanceErr == nil) {
				t.Fatalf("held or handed-off work renewed unexpectedly: renewals=%v err=%v", client.renewRequests, maintenanceErr)
			}
		})
	}
}
