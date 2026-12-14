package coordinator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignpkg "github.com/Dicklesworthstone/ntm/internal/assign"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type fakeCoordinatorReservationClient struct {
	project        *agentmail.Project
	ensureErr      error
	reserveResult  *agentmail.ReservationResult
	reserveErr     error
	reserveFn      func(context.Context, agentmail.FileReservationOptions) (*agentmail.ReservationResult, error)
	reservations   []agentmail.FileReservation
	listErr        error
	inventoryErr   error
	beforeList     func()
	releaseResult  *agentmail.ReleaseReservationsResult
	releaseErr     error
	releaseIDs     [][]int
	releasePaths   [][]string
	keepOnRelease  bool
	releaseStarted chan struct{}
	allowRelease   chan struct{}
	releaseOnce    sync.Once
	renewRequests  []agentmail.RenewReservationsOptions
	renewFn        func(context.Context, agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error)
}

func (f *fakeCoordinatorReservationClient) EnsureProject(_ context.Context, projectKey string) (*agentmail.Project, error) {
	if f.ensureErr != nil {
		return nil, f.ensureErr
	}
	if f.project != nil {
		copy := *f.project
		return &copy, nil
	}
	return &agentmail.Project{ID: 9, HumanKey: projectKey}, nil
}

func (f *fakeCoordinatorReservationClient) ReservePaths(ctx context.Context, opts agentmail.FileReservationOptions) (*agentmail.ReservationResult, error) {
	if f.reserveFn != nil {
		return f.reserveFn(ctx, opts)
	}
	return f.reserveResult, f.reserveErr
}

// ListReservations serves two different coordinator reads. Observe takes the
// unfiltered project inventory (no agent, all agents) every cycle to attach
// each pane's reservations (bd-6uy7e); that read reports inventoryErr and
// never runs beforeList. Every lease read that maintenance and assignment
// make still runs beforeList and reports listErr, so hooks written against
// those reads keep seeing only those reads.
func (f *fakeCoordinatorReservationClient) ListReservations(_ context.Context, _ string, agentName string, allAgents bool) ([]agentmail.FileReservation, error) {
	if agentName == "" && allAgents {
		return append([]agentmail.FileReservation(nil), f.reservations...), f.inventoryErr
	}
	return f.listLeases()
}

func (f *fakeCoordinatorReservationClient) listLeases() ([]agentmail.FileReservation, error) {
	if f.beforeList != nil {
		f.beforeList()
	}
	return append([]agentmail.FileReservation(nil), f.reservations...), f.listErr
}

func (f *fakeCoordinatorReservationClient) ReadReservationProject(ctx context.Context, key string) (*agentmail.Project, error) {
	return f.EnsureProject(ctx, key)
}

func (f *fakeCoordinatorReservationClient) ReadActiveReservations(context.Context, string) ([]agentmail.FileReservation, error) {
	return f.listLeases()
}

func (f *fakeCoordinatorReservationClient) ReleaseReservations(_ context.Context, _ string, _ string, paths []string, ids []int) (*agentmail.ReleaseReservationsResult, error) {
	if f.releaseStarted != nil {
		f.releaseOnce.Do(func() { close(f.releaseStarted) })
		<-f.allowRelease
	}
	f.releaseIDs = append(f.releaseIDs, append([]int(nil), ids...))
	f.releasePaths = append(f.releasePaths, append([]string(nil), paths...))
	if f.releaseErr != nil {
		return f.releaseResult, f.releaseErr
	}
	wantedIDs := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		wantedIDs[id] = struct{}{}
	}
	wantedPaths := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wantedPaths[path] = struct{}{}
	}
	if !f.keepOnRelease {
		remaining := f.reservations[:0]
		for _, reservation := range f.reservations {
			_, byID := wantedIDs[reservation.ID]
			_, byPath := wantedPaths[reservation.PathPattern]
			if !byID && !byPath {
				remaining = append(remaining, reservation)
			}
		}
		f.reservations = remaining
	}
	if f.releaseResult != nil {
		return f.releaseResult, nil
	}
	return &agentmail.ReleaseReservationsResult{Released: len(ids) + len(paths)}, nil
}

func (f *fakeCoordinatorReservationClient) RenewReservations(ctx context.Context, opts agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
	f.renewRequests = append(f.renewRequests, opts)
	if f.renewFn != nil {
		return f.renewFn(ctx, opts)
	}
	return &agentmail.RenewReservationsResult{}, nil
}

func newAssignmentHeartbeatTestCoordinator(t *testing.T) (*SessionCoordinator, *assignmentstore.AssignmentStore, *fakeCoordinatorReservationClient) {
	t.Helper()
	session := testSessionName(t, "lease-heartbeat")
	const beadID, owner, paneID = "ntm-heartbeat", "BlueLake", "%94"
	projectDir := t.TempDir()
	expiresAt := time.Now().UTC().Add(2 * time.Minute)
	store := assignmentstore.NewStore(session)
	store.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Long-running work", Pane: 1, AgentType: "cc", AgentName: owner,
		Status: assignmentstore.StatusWorking, AssignedAt: time.Now().UTC().Add(-58 * time.Minute), IdempotencyKey: "heartbeat-generation",
		ClaimActor: "BlueLake:heartbeat-generation", DispatchTarget: paneID, OccupancyKey: paneID, DispatchState: assignmentstore.DispatchSent,
		ReservationRequired: true, ReservationState: assignmentstore.ReservationReserved, ReservationCompleted: true,
		ReservationAgent: owner, ReservationTarget: paneID, ReservationRequested: []string{"internal/a.go", "internal/b.go"},
		ReservedPaths: []string{"internal/a.go", "internal/b.go"}, ReservationIDs: []int{941, 942}, ReservationExpiresAt: &expiresAt,
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed heartbeat assignment: %v", err)
	}
	registry := agentmail.NewSessionAgentRegistry(session, projectDir)
	registry.AddAgent(session+"__cc_1", paneID, owner)
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("save heartbeat pane registry: %v", err)
	}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{
		{ID: 941, ProjectID: 9, AgentName: owner, Reason: "bead assignment: " + beadID, PathPattern: "internal/a.go", Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: expiresAt}},
		{ID: 942, ProjectID: 9, AgentName: owner, Reason: "bead assignment: " + beadID, PathPattern: "internal/b.go", Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: expiresAt.Add(time.Minute)}},
		{ID: 999, ProjectID: 9, AgentName: owner, Reason: "another task", PathPattern: "other.go", Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: expiresAt}},
	}}
	client.renewFn = func(_ context.Context, opts agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
		for i := range client.reservations {
			for _, id := range opts.ReservationIDs {
				if client.reservations[i].ID == id {
					client.reservations[i].ExpiresTS.Time = client.reservations[i].ExpiresTS.Add(time.Duration(opts.ExtendSeconds) * time.Second)
				}
			}
		}
		return &agentmail.RenewReservationsResult{Renewed: len(opts.ReservationIDs)}, nil
	}
	c := New(session, projectDir, nil, "Coordinator")
	c.config.AutoAssign, c.config.ConflictNotify = false, false
	c.reservationClient = client
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Status: "in_progress", Assignee: "BlueLake:heartbeat-generation"}, nil
	}
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		return "in_progress", nil
	}
	c.monitor = NewAgentMonitor(session, nil, projectDir)
	c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
		ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{{Pane: tmux.Pane{ID: paneID, Index: 1, Title: session + "__cc_1", Type: tmux.AgentClaude}, LastActivity: time.Now().Add(-time.Minute)}}, nil
		},
		CapturePane: func(context.Context, string, int) (string, error) { return idleCapture, nil },
	})
	return c, store, client
}

// newPathlessAssignmentTestCoordinator exercises the real atomic receipt path:
// an optional reservation port receives no paths, records an empty receipt and
// delivers once. Maintenance must distinguish that receipt from a missing lease.
func newPathlessAssignmentTestCoordinator(t *testing.T) (*SessionCoordinator, *assignmentstore.AssignmentStore, *fakeCoordinatorReservationClient) {
	t.Helper()
	session := testSessionName(t, "pathless-maintenance")
	projectDir := t.TempDir()
	const beadID, paneID, owner = "ntm-pathless", "%94", "BlueLake"
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 991, ProjectID: 9, AgentName: owner, PathPattern: "other.go",
		Reason: "bead assignment: another-bead", Exclusive: true,
		ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New(session, projectDir, &agentmail.Client{}, "Coordinator")
	c.reservationClient = client
	c.config.AutoAssign = true
	c.config.IdleThreshold = 0
	trackerStatus, claimActor := "open", ""
	c.workItemStatusFn = func(context.Context, string) (string, error) { return trackerStatus, nil }
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{
			ID: beadID, Title: "Review the approach", IssueType: "task", Priority: 1,
			Status: trackerStatus, Assignee: claimActor,
		}, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) { return nil, nil }
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(_ context.Context, id, actor string) (assignmentstore.ClaimReceipt, error) {
			trackerStatus, claimActor = "in_progress", actor
			return assignmentstore.ClaimReceipt{BeadID: id, Actor: actor, Status: trackerStatus, ClaimedAt: time.Now().UTC()}, nil
		})
		reserve := &coordinatorAgentMailReservationPort{client: client, projectKey: agentmail.CanonicalProjectKey(projectDir)}
		dispatch := assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			return assignmentstore.DispatchReceipt{DeliveryID: "mail-pathless"}, nil
		})
		preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, req assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
			return assignmentstore.PromptPreflightResult{DispatchPrompt: req.Prompt, DurablePrompt: req.Prompt}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
	}
	work := &WorkAssignment{
		BeadID: beadID, BeadTitle: "Review the approach", AgentPaneID: paneID,
		AgentPaneIndex: 1, AgentMailName: owner, AgentType: "cc", Priority: 1,
	}
	result := c.attemptAssignment(t.Context(), work, &bv.TriageRecommendation{ID: beadID, Title: work.BeadTitle})
	if !result.Success || !result.MessageSent {
		t.Fatalf("pathless assignment: %+v", result)
	}
	store, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatal(err)
	}
	registry := agentmail.NewSessionAgentRegistry(session, projectDir)
	registry.AddAgent(session+"__cc_1", paneID, owner)
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	c.monitor = NewAgentMonitor(session, nil, projectDir)
	c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
		ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{{Pane: tmux.Pane{ID: paneID, Index: 1, Title: session + "__cc_1", Type: tmux.AgentClaude}, LastActivity: time.Now().Add(-time.Minute)}}, nil
		},
		CapturePane: func(context.Context, string, int) (string, error) { return idleCapture, nil },
	})
	// A later cycle must never replay a delivered pathless assignment.
	c.atomicCoordinatorFactory = func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		t.Fatal("delivered pathless assignment was replayed")
		return nil
	}
	return c, store, client
}

func TestRunCycleMaintainsAndCompletesPathlessAssignment(t *testing.T) {
	t.Parallel()
	c, store, client := newPathlessAssignmentTestCoordinator(t)
	before := store.Get("ntm-pathless")
	if before.ReservationRequired || len(before.ReservedPaths) != 0 || len(before.ReservationIDs) != 0 ||
		before.ReservationState != assignmentstore.ReservationReserved || !before.ReservationCompleted {
		t.Fatalf("fixture did not record a completed optional empty reservation: %+v", before)
	}
	unrelated := append([]agentmail.FileReservation(nil), client.reservations...)
	client.beforeList = func() { t.Fatal("pathless maintenance queried unrelated leases") }
	admissionPasses := 0
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		admissionPasses++
		return nil, nil
	}
	for cycle := 0; cycle < 2; cycle++ {
		if _, err := c.RunCycle(t.Context()); err != nil {
			t.Fatalf("pathless maintenance cycle %d: %v", cycle, err)
		}
	}
	if admissionPasses != 2 {
		t.Fatalf("pathless assignment blocked admission: passes=%d", admissionPasses)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if after := store.Get(before.BeadID); !reflect.DeepEqual(after, before) {
		t.Fatalf("maintenance changed the completed empty receipt:\nbefore=%+v\nafter=%+v", before, after)
	}

	// Reuse the durable receipt after a coordinator restart; no in-memory
	// exemption or extra dispatch is needed.
	restarted := New(c.session, c.projectKey, c.mailClient, c.agentName)
	restarted.monitor = c.monitor
	restarted.reservationClient = client
	restarted.workItemStatusFn = c.workItemStatusFn
	restarted.workItemDetailsFn = c.workItemDetailsFn
	if _, err := restarted.RunCycle(t.Context()); err != nil {
		t.Fatalf("pathless maintenance after restart: %v", err)
	}
	restarted.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
	claimReleases := 0
	restarted.releaseWorkItemClaimFn = func(_ context.Context, project, beadID, actor string) (bool, error) {
		if project != c.projectKey || beadID != before.BeadID || actor != before.ClaimActor {
			t.Fatalf("cleanup changed claim binding: %q %q %q", project, beadID, actor)
		}
		claimReleases++
		return true, nil
	}
	if _, err := restarted.RunCycle(t.Context()); err != nil {
		t.Fatalf("pathless completion: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	completed := store.Get(before.BeadID)
	if completed.Status != assignmentstore.StatusCompleted || completed.ClearState != assignmentstore.ClearStateNone ||
		completed.DispatchReceiptID != before.DispatchReceiptID || claimReleases != 1 || len(store.ListActive()) != 0 {
		t.Fatalf("pathless completion left a barrier or changed delivery: %+v releases=%d", completed, claimReleases)
	}
	if len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 || len(client.releasePaths) != 0 ||
		!reflect.DeepEqual(client.reservations, unrelated) {
		t.Fatalf("pathless work touched unrelated reservations: %+v", client)
	}
}

func TestRunCycleRetainsUnprovenEmptyReservation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*assignmentstore.Assignment)
	}{
		{name: "required lease", mutate: func(a *assignmentstore.Assignment) { a.ReservationRequired = true }},
		{name: "legacy generation", mutate: func(a *assignmentstore.Assignment) { a.IdempotencyKey = "" }},
		{name: "missing intent", mutate: func(a *assignmentstore.Assignment) { a.IntentSHA256 = "" }},
		{name: "discovered scope", mutate: func(a *assignmentstore.Assignment) { a.ReservationDiscovery = true }},
		{name: "input scope", mutate: func(a *assignmentstore.Assignment) { a.ReservationInputPaths = []string{"work.go"} }},
		{name: "requested scope", mutate: func(a *assignmentstore.Assignment) { a.ReservationRequested = []string{"work.go"} }},
		{name: "partial IDs", mutate: func(a *assignmentstore.Assignment) { a.ReservationIDs = []int{991} }},
		{name: "partial paths", mutate: func(a *assignmentstore.Assignment) { a.ReservedPaths = []string{"work.go"} }},
		{name: "recorded expiry", mutate: func(a *assignmentstore.Assignment) {
			at := time.Now().Add(time.Minute)
			a.ReservationExpiresAt = &at
		}},
		{name: "reservation failure", mutate: func(a *assignmentstore.Assignment) { a.ReservationError = "lease outcome unverified" }},
		{name: "no attempt", mutate: func(a *assignmentstore.Assignment) { a.ReservationAttempts = 0 }},
		{name: "missing reservation time", mutate: func(a *assignmentstore.Assignment) { a.ReservationStartedAt = nil }},
		{name: "zero reservation time", mutate: func(a *assignmentstore.Assignment) { a.ReservationStartedAt = &time.Time{} }},
		{name: "missing dispatch time", mutate: func(a *assignmentstore.Assignment) { a.DispatchedAt = nil }},
		{name: "zero dispatch time", mutate: func(a *assignmentstore.Assignment) { a.DispatchedAt = &time.Time{} }},
		{name: "missing receipt", mutate: func(a *assignmentstore.Assignment) { a.DispatchReceiptID = "" }},
		{name: "different owner", mutate: func(a *assignmentstore.Assignment) { a.ReservationAgent = "RedLake" }},
		{name: "different target", mutate: func(a *assignmentstore.Assignment) { a.ReservationTarget = "%95" }},
		{name: "different dispatch target", mutate: func(a *assignmentstore.Assignment) { a.DispatchTarget = "%95" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c, store, client := newPathlessAssignmentTestCoordinator(t)
			current := store.Get("ntm-pathless")
			test.mutate(current)
			store.Assignments[current.BeadID] = current
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("unproven lease admitted new work")
				return nil, nil
			}
			if _, err := c.RunCycle(t.Context()); err == nil {
				t.Fatal("unproven empty lease was exempted from maintenance")
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(current.BeadID)
			if after.Status != current.Status || after.DispatchState != assignmentstore.DispatchSent ||
				after.ClaimActor != current.ClaimActor || after.IdempotencyKey != current.IdempotencyKey ||
				len(store.ListActive()) != 1 || len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 || len(client.releasePaths) != 0 {
				t.Fatalf("unproven receipt lost its barrier or touched leases: %+v client=%+v", after, client)
			}
		})
	}
}

func TestRunCycleNudgesMailDespiteLeaseMaintenanceFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"maintenance", "observation", "canceled before cycle", "canceled during maintenance"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			c, _, client := newAssignmentHeartbeatTestCoordinator(t)
			client.listErr = errors.New("lease listing unavailable")
			c.config.AutoAssign, c.config.MailNudge = true, true
			c.mailClient = &agentmail.Client{}
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("failed maintenance admitted new work")
				return nil, nil
			}
			server := newMailInboxServer(t, map[string][]map[string]interface{}{"BlueLake": {unreadMessage(41)}})
			defer server.Close()
			title := c.session + "__cc_1"
			env := newMailNudgeTestEnv(t, server.URL, []tmux.Pane{ccPane("%94", title)},
				map[string]string{title: "BlueLake"}, func(string) (string, error) { return idleCapture, nil })
			c.mailNudge = env.mc
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch failure {
			case "observation":
				c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
					ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
						return nil, errors.New("topology unavailable")
					},
					CapturePane: func(context.Context, string, int) (string, error) { return idleCapture, nil },
				})
			case "canceled before cycle":
				cancel()
			case "canceled during maintenance":
				client.beforeList = cancel
			}
			if _, err := c.RunCycle(ctx); err == nil {
				t.Fatal("cycle lost the maintenance, observation or cancellation error")
			}
			wantNudges := 0
			if failure == "maintenance" {
				wantNudges = 1
			}
			if len(env.dispatch) != wantNudges {
				t.Fatalf("nudges=%v, want %d with %s failure", env.dispatch, wantNudges, failure)
			}
		})
	}
}

func TestRefreshAssignmentReservationFollowsMovedPhysicalOwner(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"working", "idle", "canonical alias", "sibling capture unavailable", "last pane moved",
		"missing registered PID", "missing registration", "recycled pane PID", "ambiguous registry",
		"agent type changed", "shell exit", "dead pane", "rotation pending", "service pane",
		"ambiguous global identity", "only matching title and index", "still in original session",
		"global topology unavailable", "destination topology unavailable", "capture unavailable", "agent error", "empty capture",
		"stale capture", "future capture", "capture PID changed", "registry changed during capture",
		"owner rebound before renewal", "process exited before renewal", "lease owner changed", "foreign lease project", "claim changed",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			current := store.Get("ntm-heartbeat")
			const destination = "moved-work"
			moved := tmux.Pane{ID: "%94", Index: 5, WindowIndex: 2, Title: "renamed active work", Type: tmux.AgentClaude, PID: 940000000, Command: "claude"}
			registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
			if err != nil || registry == nil {
				t.Fatalf("load original registry: %+v, %v", registry, err)
			}
			registry.SetPanePID(moved.ID, moved.PID)
			switch mode {
			case "missing registered PID":
				registry.SetPanePID(moved.ID, 0)
			case "missing registration":
				delete(registry.PaneIDMap, moved.ID)
			case "ambiguous registry":
				registry.PaneIDMap["%95"] = "bluelake"
			case "recycled pane PID":
				moved.PID++
			case "agent type changed":
				moved.Type = tmux.AgentCodex
			case "shell exit":
				moved.Command = "bash"
			case "dead pane":
				moved.Dead = true
			case "rotation pending":
				moved.RotationToken = "unaccepted-handoff"
			case "service pane":
				moved.Service = "cass"
			case "canonical alias":
				current.AgentType = "claude"
				store.Assignments[current.BeadID] = current
				if err := store.Save(); err != nil {
					t.Fatal(err)
				}
			case "last pane moved":
				// Moving the final pane removes its old session. A failed
				// refresh retains this stale cache entry as unavailable.
				c.agents[moved.ID] = &AgentState{
					PaneID: moved.ID, AgentType: "cc", AgentMailName: current.AgentName,
					Status: robot.StateGenerating, Healthy: true,
					ObservedAt: time.Now().Add(-time.Minute), ObservationFreshness: status.FreshnessFresh,
				}
			case "claim changed":
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					return &bv.BeadAssignmentDetails{ID: current.BeadID, Status: "in_progress", Assignee: "another-owner"}, nil
				}
			}
			if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
				t.Fatal(err)
			}
			var globalReads, destinationReads int
			var captures atomic.Int32
			c.allPanesForRecoveryFn = func(context.Context) (map[string][]tmux.Pane, error) {
				globalReads++
				switch mode {
				case "global topology unavailable":
					return nil, errors.New("global topology unavailable")
				case "ambiguous global identity":
					return map[string][]tmux.Pane{destination: {moved}, "duplicate": {moved}}, nil
				case "only matching title and index":
					replacement := moved
					replacement.ID, replacement.Index, replacement.Title = "%95", current.Pane, c.session+"__cc_1"
					return map[string][]tmux.Pane{destination: {replacement}}, nil
				case "still in original session":
					return map[string][]tmux.Pane{c.session: {moved}}, nil
				default:
					return map[string][]tmux.Pane{destination: {moved}}, nil
				}
			}
			c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
				Now: func() time.Time {
					switch mode {
					case "stale capture":
						return time.Now().Add(-time.Minute)
					case "future capture":
						return time.Now().Add(time.Minute)
					default:
						return time.Now()
					}
				},
				ListPanes: func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
					if session == c.session {
						if mode == "last pane moved" {
							return nil, errors.New("original session no longer exists")
						}
						return nil, nil
					}
					if session != destination {
						return nil, fmt.Errorf("unexpected destination %q", session)
					}
					destinationReads++
					if mode == "destination topology unavailable" {
						return nil, errors.New("destination topology unavailable")
					}
					observed := moved
					if mode == "capture PID changed" {
						observed.PID++
					}
					panes := []tmux.PaneActivity{{Pane: observed, LastActivity: time.Now().Add(-time.Minute)}}
					if mode == "empty capture" {
						// A busy window can classify an empty frame as working.
						// It is still not readable evidence for this owner.
						panes[0].LastActivity = time.Now()
					}
					if mode == "sibling capture unavailable" {
						panes = append(panes, tmux.PaneActivity{Pane: tmux.Pane{ID: "%95", Type: tmux.AgentClaude, PID: 950000000, Command: "claude"}})
					}
					return panes, nil
				},
				CapturePane: func(_ context.Context, paneID string, _ int) (string, error) {
					if paneID == "%95" {
						return "", errors.New("unrelated destination capture unavailable")
					}
					if paneID != moved.ID {
						return "", fmt.Errorf("unexpected capture target %q", paneID)
					}
					captures.Add(1)
					if mode == "capture unavailable" {
						return "", errors.New("moved pane capture unavailable")
					}
					if mode == "agent error" {
						return "Error: authentication failed. Please log in again.\n", nil
					}
					if mode == "empty capture" {
						return "", nil
					}
					if mode == "registry changed during capture" {
						registry.PaneIDMap[moved.ID] = "AnotherAgent"
						if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
							return "", err
						}
					}
					if mode == "idle" || mode == "canonical alias" {
						return idleCapture, nil
					}
					return "✻ Simmering… (esc to interrupt · 12s)\n\n ❯\n", nil
				},
			})
			leaseReads := 0
			client.beforeList = func() {
				leaseReads++
				if leaseReads != 1 {
					return
				}
				switch mode {
				case "owner rebound before renewal":
					registry.PaneIDMap[moved.ID] = "AnotherAgent"
					if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
						t.Fatal(err)
					}
				case "process exited before renewal":
					moved.Command = "bash"
				case "lease owner changed":
					client.reservations[0].AgentName = "AnotherAgent"
				case "foreign lease project":
					client.reservations[0].ProjectID++
				}
			}
			client.reserveFn = func(context.Context, agentmail.FileReservationOptions) (*agentmail.ReservationResult, error) {
				t.Error("moved owner must not acquire replacement reservations")
				return nil, errors.New("unexpected reservation acquisition")
			}
			unrelatedExpiry := client.reservations[2].ExpiresTS.Time
			applied, refreshErr := store.RefreshReservationIfCurrent(t.Context(), current, c.refreshAssignmentReservation)
			wantRenewal := mode == "working" || mode == "idle" || mode == "canonical alias" || mode == "sibling capture unavailable" || mode == "last pane moved"
			if !applied {
				t.Fatalf("renewal outcome was not persisted: %v", refreshErr)
			}
			if wantRenewal {
				if refreshErr != nil || len(client.renewRequests) != 1 || globalReads != 2 || destinationReads != 2 || captures.Load() != 2 {
					t.Fatalf("moved owner was not verified before and after lease lookup: renewal=%+v global=%d destination=%d capture=%d err=%v",
						client.renewRequests, globalReads, destinationReads, captures.Load(), refreshErr)
				}
				request := client.renewRequests[0]
				if !reflect.DeepEqual(request.ReservationIDs, current.ReservationIDs) || len(request.Paths) != 0 ||
					request.AgentName != current.AgentName || request.ExtendSeconds != 3600 || request.ProjectKey != agentmail.CanonicalProjectKey(c.projectKey) {
					t.Fatalf("moved renewal changed the original lease identity: %+v", request)
				}
			} else if refreshErr == nil || len(client.renewRequests) != 0 {
				t.Fatalf("unverified moved owner renewed: renewal=%+v err=%v", client.renewRequests, refreshErr)
			}
			if !client.reservations[2].ExpiresTS.Equal(unrelatedExpiry) || len(client.releaseIDs) != 0 {
				t.Fatal("moved renewal touched unrelated leases or released existing protection")
			}
			if mode == "last pane moved" {
				if cached := c.agents[moved.ID]; cached == nil || cached.Healthy || cached.SafeToDispatch {
					t.Fatalf("destination observation became dispatch evidence in the original session: %+v", cached)
				}
			} else if len(c.agents) != 0 {
				t.Fatalf("destination agents entered the original dispatch pool: %+v", c.agents)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(current.BeadID)
			if after == nil || after.ReservationRenewalCheckedAt == nil {
				t.Fatalf("renewal lost the original assignment or its diagnostics: %+v", after)
			}
			if wantRenewal {
				if after.ReservationRenewalError != "" || !after.ReservationExpiresAt.Equal(current.ReservationExpiresAt.Add(time.Hour)) {
					t.Fatalf("moved renewal expiry was not saved: %+v", after)
				}
			} else if after.ReservationRenewalError == "" || !after.ReservationExpiresAt.Equal(*current.ReservationExpiresAt) {
				t.Fatalf("rejected renewal changed the protected deadline or lost its diagnostic: %+v", after)
			}
			after.ReservationExpiresAt, after.ReservationRenewalCheckedAt, after.ReservationRenewalError = current.ReservationExpiresAt, current.ReservationRenewalCheckedAt, current.ReservationRenewalError
			if !reflect.DeepEqual(after, current) {
				t.Fatalf("moved renewal retargeted the assignment or changed its claim:\nwant %+v\ngot  %+v", current, after)
			}
		})
	}
}

func TestRunCycleRenewsPendingContinuationReservations(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"source before boot", "accepted partial commit", "unreadable source", "source PID changed", "replacement PID changed", "replacement token changed", "foreign target", "foreign project", "foreign generation", "unaccepted handoff", "duplicate recipient", "replacement unavailable", "shell after exit", "missing journal"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			pendingStore := ctxmon.NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
			const token = "lease-continuation"
			source := tmux.Pane{ID: "%94", Index: 2, Title: "custom predecessor title", Type: tmux.AgentClaude, PID: 940000000, Command: "node", RotationToken: token}
			replacement := tmux.Pane{ID: "%95", Index: 1, Title: "replacement title", Type: tmux.AgentClaude, PID: 950000000, Command: "node", RotationToken: token}
			current := store.Get("ntm-heartbeat")
			current.ClaimState = assignmentstore.ClaimClaimed
			current.DispatchReceiptID = "original-dispatch-receipt"
			store.Assignments[current.BeadID] = current
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			current, applied, err := store.BeginPaneContinuation(t.Context(), current, token)
			if err != nil || !applied {
				t.Fatalf("begin continuation: %v, %v", applied, err)
			}
			current, applied, err = store.BindPaneContinuation(t.Context(), current, token, assignmentstore.ReassignmentTarget{Pane: replacement.Index, DispatchTarget: replacement.ID, OccupancyKey: replacement.ID})
			if err != nil || !applied {
				t.Fatalf("bind continuation: %v, %v", applied, err)
			}
			registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
			if err != nil || registry == nil {
				t.Fatalf("load source registry: %+v, %v", registry, err)
			}
			registry.SetPanePID(source.ID, source.PID)
			if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
				t.Fatal(err)
			}
			if mode != "source before boot" {
				registry, applied, err = agentmail.RebindSessionAgentPaneContext(t.Context(), c.session, c.projectKey,
					agentmail.PaneIdentityBinding{PaneID: source.ID, PaneTitle: source.Title, PanePID: source.PID, AgentName: current.AgentName},
					agentmail.PaneIdentityBinding{PaneID: replacement.ID, PaneTitle: replacement.Title, PanePID: replacement.PID, AgentName: current.AgentName})
				if err != nil || !applied {
					t.Fatalf("commit registry before later stores: %v, %v", applied, err)
				}
			}
			receipt := &ctxmon.RotationContinuation{
				Token: token, Phase: "handoff_accepted", Source: source, Replacement: replacement,
				RegistryProject: c.projectKey, AgentName: current.AgentName, BeadID: current.BeadID, AssignmentKey: current.IdempotencyKey,
			}
			switch mode {
			case "source before boot":
				receipt.Phase = "replacement_prepared"
				replacement.Command = "bash"
			case "source PID changed":
				source.PID++
			case "replacement PID changed":
				replacement.PID++
			case "replacement token changed":
				replacement.RotationToken = "another-rotation"
			case "foreign target":
				registry.AddAgent("foreign target", "%96", current.AgentName)
				registry.SetPanePID("%96", 9600)
			case "foreign project":
				receipt.RegistryProject = t.TempDir()
			case "foreign generation":
				receipt.AssignmentKey = "another-generation"
			case "unaccepted handoff":
				receipt.Phase = "handoff_started"
			case "duplicate recipient":
				registry.PaneIDMap["%96"] = "bluelake"
				registry.SetPanePID("%96", 9600)
			case "shell after exit":
				replacement.Command = "bash"
			}
			if mode == "foreign target" || mode == "duplicate recipient" {
				if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "missing journal" {
				if err := pendingStore.Add(&ctxmon.PendingRotation{
					AgentID: "heartbeat-source", SessionName: c.session, PaneID: receipt.Source.ID, PanePID: receipt.Source.PID, PaneType: "cc",
					CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour), SelectedAction: ctxmon.ConfirmRotate,
					ExecutionState: ctxmon.RotationStateFailed, ExecutionID: token, Continuation: receipt,
				}); err != nil {
					t.Fatal(err)
				}
			}
			c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
				ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
					return []tmux.PaneActivity{{Pane: source, LastActivity: time.Now()}, {Pane: replacement, LastActivity: time.Now()}}, nil
				},
				CapturePane: func(_ context.Context, paneID string, _ int) (string, error) {
					if mode == "unreadable source" && paneID == source.ID || mode == "replacement unavailable" && paneID == replacement.ID {
						return "", errors.New("pane output unavailable")
					}
					if mode == "source before boot" && paneID == replacement.ID {
						return "$ ", nil
					}
					return idleCapture, nil
				},
			})
			unrelatedExpiry := client.reservations[2].ExpiresTS.Time
			cycleCtx := context.WithValue(t.Context(), ctxmon.PendingRotationStoreContextKey{}, pendingStore)
			_, runErr := c.RunCycle(cycleCtx)
			wantRenewal := mode == "source before boot" || mode == "accepted partial commit" || mode == "unreadable source"
			if wantRenewal {
				if len(client.renewRequests) != 1 || mode != "unreadable source" && runErr != nil {
					t.Fatalf("pending owner was not renewed: requests=%+v err=%v", client.renewRequests, runErr)
				}
				request := client.renewRequests[0]
				if !reflect.DeepEqual(request.ReservationIDs, current.ReservationIDs) || request.AgentName != current.AgentName || len(request.Paths) != 0 || request.ProjectKey != agentmail.CanonicalProjectKey(c.projectKey) {
					t.Fatalf("pending renewal widened ownership: %+v", request)
				}
			} else if len(client.renewRequests) != 0 || runErr == nil {
				t.Fatalf("unverified continuation renewed: requests=%+v err=%v", client.renewRequests, runErr)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(current.BeadID)
			if after == nil || !after.HasPendingPaneContinuation() || after.ReservationRenewalCheckedAt == nil ||
				!client.reservations[2].ExpiresTS.Equal(unrelatedExpiry) {
				t.Fatalf("renewal lost the pending barrier or touched unrelated leases: %+v", after)
			}
			if wantRenewal {
				if after.ReservationRenewalError != "" || !after.ReservationExpiresAt.Equal(current.ReservationExpiresAt.Add(time.Hour)) {
					t.Fatalf("pending renewal was not persisted: %+v", after)
				}
			} else if after.ReservationRenewalError == "" || !after.ReservationExpiresAt.Equal(*current.ReservationExpiresAt) {
				t.Fatalf("rejected renewal lost protection diagnostics: %+v", after)
			}
			after.ReservationExpiresAt, after.ReservationRenewalCheckedAt, after.ReservationRenewalError = current.ReservationExpiresAt, current.ReservationRenewalCheckedAt, current.ReservationRenewalError
			if !reflect.DeepEqual(after, current) {
				t.Fatalf("renewal moved the pending assignment or changed original ownership:\nwant %+v\ngot  %+v", current, after)
			}
		})
	}
}

func TestRunCycleRenewsAssignmentReservationsWithAutoAssignOff(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	before := store.Get("ntm-heartbeat")
	unrelatedExpiry := client.reservations[2].ExpiresTS.Time
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(client.renewRequests) != 1 {
		t.Fatalf("renew requests = %+v", client.renewRequests)
	}
	request := client.renewRequests[0]
	// Reservations are created and renewed under the canonical key (macOS
	// temp dirs sit behind /var -> /private/var).
	if !reflect.DeepEqual(request.ReservationIDs, []int{941, 942}) || len(request.Paths) != 0 || request.AgentName != "BlueLake" || request.ExtendSeconds != 3600 || request.ProjectKey != agentmail.CanonicalProjectKey(c.projectKey) {
		t.Fatalf("renewal widened ownership: %+v", request)
	}
	if !client.reservations[2].ExpiresTS.Equal(unrelatedExpiry) {
		t.Fatal("renewed an unrelated lease belonging to the same agent")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(before.BeadID)
	if after.ReservationExpiresAt == nil || !after.ReservationExpiresAt.Equal(before.ReservationExpiresAt.Add(time.Hour)) || after.ReservationRenewalError != "" || after.ReservationRenewalCheckedAt == nil || after.Status != assignmentstore.StatusWorking {
		t.Fatalf("renewal was not durably recorded: %+v", after)
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(client.renewRequests) != 1 {
		t.Fatal("renewed again while durable expiry was outside the lead window")
	}
}

func TestRunCycleMaintainsProvenAssignmentsDespiteObservationFailures(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"sibling_capture", "whole_topology", "capture_and_cleanup"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			const unknownBead, closedBead = "ntm-unobservable", "ntm-finished"
			for _, sibling := range []struct {
				bead, pane, owner string
				id                int
			}{
				{unknownBead, "%95", "RedLake", 951},
				{closedBead, "%96", "GreenLake", 961},
			} {
				row := store.Get("ntm-heartbeat")
				row.BeadID, row.AgentName, row.ReservationAgent = sibling.bead, sibling.owner, sibling.owner
				row.IdempotencyKey = sibling.bead + "-generation"
				row.ClaimActor = sibling.owner + ":" + row.IdempotencyKey
				row.DispatchTarget, row.OccupancyKey, row.ReservationTarget = sibling.pane, sibling.pane, sibling.pane
				row.ReservationRequested, row.ReservedPaths = []string{sibling.bead + ".go"}, []string{sibling.bead + ".go"}
				row.ReservationIDs = []int{sibling.id}
				store.Assignments[sibling.bead] = row
				client.reservations = append(client.reservations, agentmail.FileReservation{
					ID: sibling.id, ProjectID: 9, AgentName: sibling.owner, PathPattern: row.ReservedPaths[0],
					Reason: "bead assignment: " + sibling.bead, Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: *row.ReservationExpiresAt},
				})
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			beforeUnknown := store.Get(unknownBead)
			beforeHealthy := store.Get("ntm-heartbeat")
			registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
			if err != nil || registry == nil {
				t.Fatalf("load registry before adding sibling owner: %+v, %v", registry, err)
			}
			registry.AddAgent(c.session+"__cc_1", "%94", "BlueLake")
			registry.AddAgent(c.session+"__cc_2", "%95", "RedLake")
			if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
				t.Fatal(err)
			}
			c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
				if beadID == closedBead {
					return "closed", nil
				}
				return "in_progress", nil
			}
			c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
				return &bv.BeadAssignmentDetails{ID: beadID, Status: "in_progress", Assignee: store.Get(beadID).ClaimActor}, nil
			}
			claimReleases := 0
			c.releaseWorkItemClaimFn = func(_ context.Context, project, beadID, actor string) (bool, error) {
				if project != c.projectKey || beadID != closedBead || actor != store.Get(closedBead).ClaimActor {
					t.Fatalf("cleanup changed claim identity: %q %q %q", project, beadID, actor)
				}
				claimReleases++
				return true, nil
			}
			c.config.AutoAssign = true
			c.config.ConflictNotify = true
			c.config.ConflictNegotiate = true
			c.config.MailNudge = true
			c.config.RotationUsageThreshold = 1
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("degraded observation admitted new work")
				return nil, nil
			}
			c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
				t.Fatal("degraded observation started conflict actions")
				return nil, nil
			}
			c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
				ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
					if failure == "whole_topology" {
						return nil, errors.New("topology unavailable")
					}
					return []tmux.PaneActivity{
						{Pane: tmux.Pane{ID: "%94", Index: 1, Title: c.session + "__cc_1", Type: tmux.AgentClaude}},
						{Pane: tmux.Pane{ID: "%95", Index: 2, Title: c.session + "__cc_2", Type: tmux.AgentClaude}},
					}, nil
				},
				CapturePane: func(_ context.Context, paneID string, _ int) (string, error) {
					if paneID == "%95" {
						return "", errors.New("sibling capture unavailable")
					}
					return idleCapture, nil
				},
			})
			if failure == "capture_and_cleanup" {
				client.releaseErr = errors.New("terminal release unavailable")
			}

			results, err := c.RunCycle(t.Context())
			wantObservationError := "sibling capture unavailable"
			if failure == "whole_topology" {
				wantObservationError = "topology unavailable"
			}
			if err == nil || !strings.Contains(err.Error(), wantObservationError) || !strings.Contains(err.Error(), unknownBead) || len(results) != 0 {
				t.Fatalf("missing observation and target-maintenance errors: results=%+v err=%v", results, err)
			}
			if c.rotation != nil || c.caamFailover != nil || c.mailNudge != nil || c.conflictDetector != nil {
				t.Fatal("degraded observation started automatic agent actions")
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			healthy := store.Get("ntm-heartbeat")
			if failure == "whole_topology" {
				if len(client.renewRequests) != 0 || healthy.ReservationRenewalError == "" || !healthy.ReservationExpiresAt.Equal(*beforeHealthy.ReservationExpiresAt) {
					t.Fatalf("unavailable topology renewed an unproven owner: %+v requests=%+v", healthy, client.renewRequests)
				}
			} else if len(client.renewRequests) != 1 || !reflect.DeepEqual(client.renewRequests[0].ReservationIDs, []int{941, 942}) || healthy.ReservationRenewalError != "" || healthy.ReservationExpiresAt.Before(time.Now().Add(time.Hour)) {
				t.Fatalf("sibling failure prevented exact healthy renewal: %+v requests=%+v", healthy, client.renewRequests)
			}
			unknown := store.Get(unknownBead)
			if unknown.Status != assignmentstore.StatusWorking || unknown.ReservationRenewalError == "" ||
				!unknown.ReservationExpiresAt.Equal(*beforeUnknown.ReservationExpiresAt) ||
				!reflect.DeepEqual(unknown.ReservationIDs, beforeUnknown.ReservationIDs) || unknown.IdempotencyKey != beforeUnknown.IdempotencyKey {
				t.Fatalf("unobservable assignment lost its ownership barrier: %+v", unknown)
			}
			closed := store.Get(closedBead)
			if failure == "capture_and_cleanup" {
				if !strings.Contains(err.Error(), "exact reservations for bead "+closedBead+" remain active") ||
					!strings.Contains(closed.ClearError, "remain active") || closed.ClearState != assignmentstore.ClearStateReservationReleasing ||
					closed.PendingTerminalStatus != assignmentstore.StatusCompleted || len(closed.ReservationIDs) != 1 || claimReleases != 0 {
					t.Fatalf("cleanup error or durable retry barrier lost: %+v err=%v", closed, err)
				}
			} else if closed.Status != assignmentstore.StatusCompleted || len(closed.ReservationIDs) != 0 || claimReleases != 1 {
				t.Fatalf("observation failure prevented authoritative terminal cleanup: %+v claims=%d", closed, claimReleases)
			}
			if len(client.releaseIDs) == 0 || failure != "capture_and_cleanup" && len(client.releaseIDs) != 1 {
				t.Fatalf("unexpected terminal release attempts: %+v", client.releaseIDs)
			}
			for _, ids := range client.releaseIDs {
				if !reflect.DeepEqual(ids, []int{961}) {
					t.Fatalf("terminal cleanup widened release scope: %+v", client.releaseIDs)
				}
			}
		})
	}
}

func TestMaintainAssignmentsDoesNotStartOtherConfiguredActions(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	c.mailClient = &agentmail.Client{}
	c.config.AutoAssign, c.config.SendDigests, c.config.MailNudge = true, true, true
	c.config.ConflictNotify, c.config.ConflictNegotiate = true, true
	c.config.RotationUsageThreshold = 1
	c.ntmConfig = config.Default()
	c.ntmConfig.Integrations.CAAM.AutoFailover = true
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		t.Fatal("maintenance assigned new work")
		return nil, nil
	}
	c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
		t.Fatal("maintenance ran conflict actions")
		return nil, nil
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.started || c.rotation != nil || c.caamFailover != nil || c.mailNudge != nil || c.conflictDetector != nil {
		t.Fatal("maintenance started an unrelated subsystem")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if len(client.renewRequests) != 1 || store.Get("ntm-heartbeat").ReservationExpiresAt.Before(time.Now().Add(time.Hour)) {
		t.Fatalf("maintenance did not protect existing work: %+v", store.Get("ntm-heartbeat"))
	}
}

func TestMaintainAssignmentsCancellationDoesNotReleaseOrRenew(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"before_observation", "during_observation", "before_terminal_cleanup"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			before := store.Get("ntm-heartbeat")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			observations, statusReads := 0, 0
			c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
				ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
					observations++
					return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%94", Index: 1, Title: c.session + "__cc_1", Type: tmux.AgentClaude}}}, nil
				},
				CapturePane: func(context.Context, string, int) (string, error) {
					if stage == "during_observation" {
						cancel()
						return "", context.Canceled
					}
					return idleCapture, nil
				},
			})
			c.workItemStatusFn = func(context.Context, string) (string, error) {
				statusReads++
				cancel()
				return "closed", nil
			}
			if stage == "before_observation" {
				cancel()
			}
			if err := c.MaintainAssignments(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error=%v", err)
			}
			if stage == "before_observation" && observations != 0 || stage != "before_terminal_cleanup" && statusReads != 0 {
				t.Fatalf("work continued after cancellation: observations=%d statusReads=%d", observations, statusReads)
			}
			if len(client.releaseIDs) != 0 || len(client.renewRequests) != 0 {
				t.Fatalf("cancellation caused lease mutation: releases=%v renewals=%v", client.releaseIDs, client.renewRequests)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if after := store.Get(before.BeadID); !reflect.DeepEqual(before, after) {
				t.Fatalf("cancellation changed durable assignment: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestRunCycleRetiresTerminalAssignmentsWithAutoAssignOff(t *testing.T) {
	t.Parallel()
	for _, trackerStatus := range []string{"closed", "tombstone"} {
		t.Run(trackerStatus, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			before := store.Get("ntm-heartbeat")
			// A newly acquired lease still needs prompt release when its task
			// ends; maintenance must not wait until the renewal lead window.
			expiresAt := time.Now().UTC().Add(time.Hour)
			store.Assignments[before.BeadID].ReservationExpiresAt = &expiresAt
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			c.workItemStatusFn = func(context.Context, string) (string, error) {
				return trackerStatus, nil
			}
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("disabled auto-assignment admitted new work")
				return nil, nil
			}
			claimReleases := 0
			c.releaseWorkItemClaimFn = func(_ context.Context, projectKey, beadID, actor string) (bool, error) {
				claimReleases++
				if projectKey != c.projectKey || beadID != before.BeadID || actor != before.ClaimActor {
					t.Fatalf("claim cleanup changed ownership: project=%q bead=%q actor=%q", projectKey, beadID, actor)
				}
				return true, nil
			}

			if results, err := c.RunCycle(t.Context()); err != nil || len(results) != 0 {
				t.Fatalf("paused admission maintenance results=%+v error=%v", results, err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			wantStatus := assignmentstore.StatusCompleted
			if trackerStatus == "tombstone" {
				wantStatus = assignmentstore.StatusFailed
			}
			after := store.Get(before.BeadID)
			if after.Status != wantStatus || after.ClearState != assignmentstore.ClearStateNone ||
				after.ReservationState != assignmentstore.ReservationReleased || len(after.ReservationIDs) != 0 ||
				after.IdempotencyKey != before.IdempotencyKey || after.DispatchTarget != before.DispatchTarget || len(store.ListActive()) != 0 ||
				after.PendingCompletionEventID != "" {
				t.Fatalf("terminal assignment retained occupancy or lost its receipt: %+v", after)
			}
			if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], before.ReservationIDs) || claimReleases != 1 || len(client.renewRequests) != 0 {
				t.Fatalf("terminal cleanup effects: releases=%v claims=%d renewals=%v", client.releaseIDs, claimReleases, client.renewRequests)
			}
			if len(client.reservations) != 1 || client.reservations[0].ID != 999 {
				t.Fatalf("terminal cleanup released an unrelated task's lease: %+v", client.reservations)
			}
			if _, err := c.RunCycle(t.Context()); err != nil || len(client.releaseIDs) != 1 || claimReleases != 1 {
				t.Fatalf("completed cleanup replayed external effects: releases=%v claims=%d error=%v", client.releaseIDs, claimReleases, err)
			}
		})
	}
}

func TestMaintainAssignmentsPreservesCompletionOutboxThroughCleanupRetry(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	c.WithCompletionEvents()
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
	claimReleases := 0
	c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
		claimReleases++
		return true, nil
	}
	client.releaseErr = errors.New("release response unavailable")
	if err := c.MaintainAssignments(t.Context()); err == nil {
		t.Fatal("failed external cleanup reported success")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	barrier := store.Get("ntm-heartbeat")
	eventID := barrier.PendingCompletionEventID
	if eventID == "" || barrier.CompletionDetectedAt == nil || barrier.ClearState != assignmentstore.ClearStateReservationReleasing || len(store.ListPendingCompletionEvents()) != 0 {
		t.Fatalf("cleanup did not preserve an undeliverable pending event: %+v", barrier)
	}
	failedReleaseAttempts := len(client.releaseIDs)
	if failedReleaseAttempts == 0 || !strings.Contains(barrier.ClearError, "remain active") {
		t.Fatalf("failed cleanup did not record its unresolved leases: %+v releases=%v", barrier, client.releaseIDs)
	}
	for _, ids := range client.releaseIDs {
		if !reflect.DeepEqual(ids, []int{941, 942}) {
			t.Fatalf("cleanup retry widened release scope: %+v", client.releaseIDs)
		}
	}
	client.releaseErr = nil
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		t.Fatal("maintenance re-read a durably terminal outcome")
		return "", nil
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatalf("resume terminal cleanup: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	terminal := store.Get("ntm-heartbeat")
	if terminal.Status != assignmentstore.StatusCompleted || terminal.PendingCompletionEventID != eventID ||
		terminal.ClearState != assignmentstore.ClearStateNone || len(store.ListPendingCompletionEvents()) != 1 || claimReleases != 1 || len(client.releaseIDs) != failedReleaseAttempts+1 {
		t.Fatalf("cleanup lost or duplicated the completion event: %+v claims=%d releases=%v", terminal, claimReleases, client.releaseIDs)
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(terminal.BeadID); got.PendingCompletionEventID != eventID || len(client.releaseIDs) != failedReleaseAttempts+1 || claimReleases != 1 {
		t.Fatalf("maintenance replay repeated completion cleanup: %+v", got)
	}
	const consumer = "watch-completion-consumer"
	if _, claimed, err := store.ClaimPendingCompletionEvent(t.Context(), terminal.BeadID, eventID, consumer, time.Minute); err != nil || !claimed {
		t.Fatalf("claim completion event: claimed=%t error=%v", claimed, err)
	}
	if acknowledged, err := store.AcknowledgeCompletionEvent(t.Context(), terminal.BeadID, eventID, consumer); err != nil || !acknowledged {
		t.Fatalf("acknowledge completion event: acknowledged=%t error=%v", acknowledged, err)
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(terminal.BeadID); got.PendingCompletionEventID != "" || len(store.ListPendingCompletionEvents()) != 0 || len(client.releaseIDs) != failedReleaseAttempts+1 || claimReleases != 1 {
		t.Fatalf("maintenance resurrected an acknowledged completion: %+v", got)
	}
}

func TestMaintenanceDoesNotRecreateAcknowledgedCompletionFromStaleObservation(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	c.WithCompletionEvents()
	observed := store.Get("ntm-heartbeat")
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
	claimReleases := 0
	c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
		claimReleases++
		return true, nil
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	eventID := store.Get(observed.BeadID).PendingCompletionEventID
	if eventID == "" {
		t.Fatal("watch maintenance lost its completion event")
	}
	const consumer = "competing-watch-consumer"
	if _, claimed, err := store.ClaimPendingCompletionEvent(t.Context(), observed.BeadID, eventID, consumer, time.Minute); err != nil || !claimed {
		t.Fatalf("claim completion event: claimed=%t error=%v", claimed, err)
	}
	if acknowledged, err := store.AcknowledgeCompletionEvent(t.Context(), observed.BeadID, eventID, consumer); err != nil || !acknowledged {
		t.Fatalf("acknowledge completion event: acknowledged=%t error=%v", acknowledged, err)
	}
	// This maintenance pass captured an active generation before a competing
	// watcher completed cleanup and consumed its event under the same locks.
	if completed, err := c.reconcileTerminalAssignment(t.Context(), store, observed, assignmentstore.StatusCompleted, ""); err != nil || completed {
		t.Fatalf("stale maintenance revisited terminal generation: completed=%t err=%v", completed, err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(observed.BeadID); got.Status != assignmentstore.StatusCompleted || got.PendingCompletionEventID != "" || len(client.releaseIDs) != 1 || claimReleases != 1 {
		t.Fatalf("stale maintenance resurrected completion or repeated cleanup: %+v claims=%d releases=%v", got, claimReleases, client.releaseIDs)
	}
}

func TestObservePreservesAssignmentsWithAutomaticActionsEnabled(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	before := store.Get("ntm-heartbeat")
	c.config.AutoAssign = true
	c.config.ConflictNotify = true
	c.config.ConflictNegotiate = true
	c.config.MailNudge = true
	c.config.SendDigests = true
	c.config.RotationUsageThreshold = 1
	c.config.PollInterval = MinPollInterval
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		t.Fatal("observation inspected assignment lifecycle")
		return "closed", nil
	}
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		t.Fatal("observation admitted new work")
		return nil, nil
	}
	c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
		t.Fatal("observation ran conflict negotiation")
		return nil, nil
	}
	if err := c.Observe(t.Context()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if got := c.GetAgents()["%94"]; got == nil || !got.Healthy || got.ObservationFreshness != status.FreshnessFresh || got.AgentMailName != "BlueLake" {
		t.Fatalf("observation did not produce current agent state: %+v", got)
	}
	if c.started || c.rotation != nil || c.mailNudge != nil || c.conflictDetector != nil {
		t.Fatal("observation started background coordination")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if after := store.Get(before.BeadID); !reflect.DeepEqual(before, after) || len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 {
		t.Fatalf("observation changed durable assignment state: before=%+v after=%+v", before, after)
	}
}

func TestRunCycleMaintainsIndependentAssignmentsDespiteFailures(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"renewal", "terminal_cleanup", "both"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			const closedBead = "ntm-terminal-maintenance"
			terminal := store.Get("ntm-heartbeat")
			terminal.BeadID = closedBead
			terminal.Pane = 2
			terminal.IdempotencyKey = "terminal-maintenance-generation"
			terminal.ClaimActor = "BlueLake:terminal-maintenance-generation"
			terminal.DispatchTarget, terminal.OccupancyKey, terminal.ReservationTarget = "%95", "%95", "%95"
			terminal.ReservationRequested, terminal.ReservedPaths = []string{"finished.go"}, []string{"finished.go"}
			terminal.ReservationIDs = []int{951}
			store.Assignments[closedBead] = terminal
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			client.reservations = append(client.reservations, agentmail.FileReservation{
				ID: 951, ProjectID: 9, AgentName: "BlueLake", PathPattern: "finished.go", Exclusive: true,
				Reason: "bead assignment: " + closedBead, ExpiresTS: agentmail.FlexTime{Time: time.Now().Add(time.Hour)},
			})
			c.config.AutoAssign = true
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("maintenance failure admitted new work")
				return nil, nil
			}
			c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
				if beadID == closedBead {
					return "closed", nil
				}
				return "in_progress", nil
			}
			claimReleases := 0
			c.releaseWorkItemClaimFn = func(_ context.Context, projectKey, beadID, actor string) (bool, error) {
				claimReleases++
				if projectKey != c.projectKey || beadID != closedBead || actor != terminal.ClaimActor {
					t.Fatalf("claim cleanup changed ownership: project=%q bead=%q actor=%q", projectKey, beadID, actor)
				}
				return true, nil
			}
			failsRenewal := failure == "renewal" || failure == "both"
			failsCleanup := failure == "terminal_cleanup" || failure == "both"
			if failsRenewal {
				client.reservations[0].AgentName = "DifferentOwner"
			}
			if failsCleanup {
				client.releaseErr = errors.New("terminal release unavailable")
			}

			_, err := c.RunCycle(t.Context())
			if err == nil || failsRenewal && !strings.Contains(err.Error(), "reservation protection for ntm-heartbeat") ||
				failsCleanup && !strings.Contains(err.Error(), "release terminal assignment "+closedBead) {
				t.Fatalf("cycle did not retain every maintenance failure: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			active := store.Get("ntm-heartbeat")
			if active.Status != assignmentstore.StatusWorking || !reflect.DeepEqual(active.ReservationIDs, []int{941, 942}) {
				t.Fatalf("unrelated cleanup changed active ownership: %+v", active)
			}
			if failsRenewal {
				if active.ReservationRenewalError == "" || len(client.renewRequests) != 0 {
					t.Fatalf("uncertain reservation was renewed or lost its diagnostic: %+v", active)
				}
			} else if len(client.renewRequests) != 1 || active.ReservationExpiresAt.Before(time.Now().Add(50*time.Minute)) {
				t.Fatalf("failed terminal cleanup prevented healthy lease renewal: %+v requests=%v", active, client.renewRequests)
			}
			closed := store.Get(closedBead)
			if failsCleanup {
				if closed.ClearState != assignmentstore.ClearStateReservationReleasing || closed.ClearError == "" ||
					closed.PendingTerminalStatus != assignmentstore.StatusCompleted || !reflect.DeepEqual(closed.ReservationIDs, []int{951}) || claimReleases != 0 {
					t.Fatalf("failed cleanup lost its durable retry barrier: %+v claims=%d", closed, claimReleases)
				}
			} else if closed.Status != assignmentstore.StatusCompleted || len(closed.ReservationIDs) != 0 || claimReleases != 1 {
				t.Fatalf("failed renewal prevented terminal cleanup: %+v claims=%d", closed, claimReleases)
			}

			// Maintenance can finish after admission is disabled, resuming the
			// durable cleanup barrier without asking the tracker to reopen it.
			c.config.AutoAssign = false
			client.releaseErr = nil
			client.reservations[0].AgentName = "BlueLake"
			c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
				if beadID == closedBead {
					t.Fatal("durable terminal barrier re-read tracker status")
				}
				return "in_progress", nil
			}
			if _, err := c.RunCycle(t.Context()); err != nil {
				t.Fatalf("maintenance recovery while admission paused: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if closed := store.Get(closedBead); closed.Status != assignmentstore.StatusCompleted || closed.ClearState != assignmentstore.ClearStateNone || len(closed.ReservationIDs) != 0 || claimReleases != 1 {
				t.Fatalf("terminal maintenance recovery lost progress: %+v claims=%d", closed, claimReleases)
			}
			if active := store.Get("ntm-heartbeat"); active.Status != assignmentstore.StatusWorking || active.ReservationRenewalError != "" || active.ReservationExpiresAt.Before(time.Now().Add(50*time.Minute)) || len(store.ListActive()) != 1 {
				t.Fatalf("active maintenance recovery failed: %+v", active)
			}
		})
	}
}

func TestRunCycleReconcilesLostAssignmentRenewalResponse(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	renew := client.renewFn
	client.renewFn = func(ctx context.Context, opts agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
		_, _ = renew(ctx, opts)
		return nil, errors.New("response lost after server commit")
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("authoritative readback did not reconcile lost response: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get("ntm-heartbeat"); got.ReservationRenewalError != "" || got.ReservationExpiresAt.Before(time.Now().Add(time.Hour)) {
		t.Fatalf("lost-response recovery = %+v", got)
	}
}

func TestRunCycleRefreshesStalePaneObservationBeforeReservationRenewal(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"claim", "lease", "replacement", "unrelated_capture"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			c, _, client := newAssignmentHeartbeatTestCoordinator(t)
			observations := 0
			c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
				ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
					observations++
					if stage == "replacement" && observations > 1 {
						return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%94", Index: 1, Title: "shell", Type: tmux.AgentUser}}}, nil
					}
					if stage == "unrelated_capture" && observations > 1 {
						return []tmux.PaneActivity{
							{Pane: tmux.Pane{ID: "%94", Index: 1, Title: c.session + "__cc_1", Type: tmux.AgentClaude}},
							{Pane: tmux.Pane{ID: "%95", Index: 2, Title: c.session + "__cc_2", Type: tmux.AgentClaude}},
						}, nil
					}
					return []tmux.PaneActivity{{Pane: tmux.Pane{ID: "%94", Index: 1, Title: c.session + "__cc_1", Type: tmux.AgentClaude}, LastActivity: time.Now().Add(-time.Minute)}}, nil
				},
				CapturePane: func(_ context.Context, paneID string, _ int) (string, error) {
					if paneID == "%95" {
						return "", errors.New("unrelated capture failed during refresh")
					}
					return idleCapture, nil
				},
			})
			ageObservation := func() {
				c.mu.Lock()
				c.agents["%94"].ObservedAt = time.Now().Add(-time.Minute)
				c.mu.Unlock()
			}
			if stage == "lease" {
				client.beforeList = func() {
					ageObservation()
					client.beforeList = nil
				}
			} else {
				lookup := c.workItemDetailsFn
				c.workItemDetailsFn = func(ctx context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
					ageObservation()
					return lookup(ctx, beadID)
				}
			}
			_, err := c.RunCycle(t.Context())
			if observations != 2 {
				t.Fatalf("pane observations = %d, want a fresh observation after the slow %s read", observations, stage)
			}
			if stage == "replacement" {
				if err == nil || len(client.renewRequests) != 0 {
					t.Fatalf("renewed a lease after the pane became a user shell: requests=%v err=%v", client.renewRequests, err)
				}
			} else if err != nil || len(client.renewRequests) != 1 {
				t.Fatalf("stale batch observation prevented renewal: requests=%v err=%v", client.renewRequests, err)
			}
		})
	}
}

func TestRunCycleRetriesOnlyUnrenewedAssignmentReservationIDs(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	renew := client.renewFn
	client.renewFn = func(ctx context.Context, opts agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
		opts.ReservationIDs = []int{941}
		return renew(ctx, opts)
	}
	if _, err := c.RunCycle(t.Context()); err == nil {
		t.Fatal("partially renewed assignment was accepted")
	}
	protectedExpiry := client.reservations[0].ExpiresTS.Time
	client.renewFn = renew
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("retry of unrenewed lease: %v", err)
	}
	if len(client.renewRequests) != 2 || !reflect.DeepEqual(client.renewRequests[1].ReservationIDs, []int{942}) || !client.reservations[0].ExpiresTS.Equal(protectedExpiry) {
		t.Fatalf("retry extended an already healthy lease: %+v", client.renewRequests)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get("ntm-heartbeat"); got.ReservationRenewalError != "" || !got.ReservationExpiresAt.Equal(protectedExpiry) {
		t.Fatalf("partial renewal recovery not persisted: %+v", got)
	}
}

func TestRunCycleRetainsAssignmentAfterPartialRenewalAndRecoversByReadback(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	before := store.Get("ntm-heartbeat")
	c.config.AutoAssign = true
	assignCalls := 0
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) { assignCalls++; return nil, nil }
	client.renewFn = func(context.Context, agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
		client.reservations[0].ExpiresTS.Time = time.Now().Add(time.Hour)
		return &agentmail.RenewReservationsResult{Renewed: 2}, nil // Incorrect success count.
	}
	if _, err := c.RunCycle(t.Context()); err == nil || !strings.Contains(err.Error(), "every assignment lease") {
		t.Fatalf("partial renewal error = %v", err)
	}
	if assignCalls != 0 {
		t.Fatal("new work was assigned with uncertain reservation protection")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	failed := store.Get(before.BeadID)
	if failed.Status != assignmentstore.StatusWorking || failed.ReservationRenewalError == "" || !failed.ReservationExpiresAt.Equal(*before.ReservationExpiresAt) || !reflect.DeepEqual(failed.ReservationIDs, before.ReservationIDs) {
		t.Fatalf("failed renewal released or altered the active assignment: %+v", failed)
	}
	// The server completes the second renewal after our inconclusive response.
	client.reservations[1].ExpiresTS.Time = time.Now().Add(time.Hour)
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("readback recovery: %v", err)
	}
	if len(client.renewRequests) != 1 || assignCalls != 1 {
		t.Fatalf("recovery repeated renewal or did not resume coordination: renew=%d assign=%d", len(client.renewRequests), assignCalls)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(before.BeadID); got.ReservationRenewalError != "" || got.ReservationExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("recovery was not persisted: %+v", got)
	}
}

func TestRunCycleRejectsChangedAssignmentReservationBindings(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"project", "owner", "reason", "path", "missing", "expired", "released", "shared", "claim", "pane", "closed"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			switch kind {
			case "project":
				client.reservations[0].ProjectID++
			case "owner":
				client.reservations[0].AgentName = "OtherAgent"
			case "reason":
				client.reservations[0].Reason = "another bead"
			case "path":
				client.reservations[0].PathPattern = "unrelated.go"
			case "missing":
				client.reservations = client.reservations[1:]
			case "expired":
				client.reservations[0].ExpiresTS.Time = time.Now().Add(-time.Second)
			case "released":
				client.reservations[0].ReleasedTS = &agentmail.FlexTime{Time: time.Now()}
			case "shared":
				client.reservations[0].Exclusive = false
			case "claim":
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					return &bv.BeadAssignmentDetails{ID: "ntm-heartbeat", Status: "in_progress", Assignee: "NewOwner"}, nil
				}
			case "pane":
				registry, err := agentmail.LoadSessionAgentRegistry(c.session, c.projectKey)
				if err != nil || registry == nil {
					t.Fatalf("load registry before changing owner: %+v, %v", registry, err)
				}
				registry.AddAgent(c.session+"__cc_1", "%94", "ReplacementAgent")
				if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
					t.Fatal(err)
				}
			case "closed":
				c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
					return &bv.BeadAssignmentDetails{ID: "ntm-heartbeat", Status: "closed"}, nil
				}
			}
			_, err := c.RunCycle(t.Context())
			if kind == "closed" {
				if err != nil {
					t.Fatalf("closed work should skip renewal: %v", err)
				}
			} else if err == nil {
				t.Fatal("unsafe renewal did not fail")
			}
			if len(client.renewRequests) != 0 {
				t.Fatalf("renewed after %s changed: %+v", kind, client.renewRequests)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			got := store.Get("ntm-heartbeat")
			if got.Status != assignmentstore.StatusWorking || len(got.ReservationIDs) != 2 || (kind != "closed" && got.ReservationRenewalError == "") {
				t.Fatalf("unsafe renewal lost durable occupancy/evidence: %+v", got)
			}
		})
	}
}

func TestWorkAssignmentStruct(t *testing.T) {
	t.Parallel()
	now := time.Now()
	wa := WorkAssignment{
		BeadID:         "ntm-1234",
		BeadTitle:      "Implement feature X",
		AgentPaneID:    "%0",
		AgentMailName:  "BlueFox",
		AgentType:      "cc",
		AssignedAt:     now,
		Priority:       1,
		Score:          0.85,
		FilesToReserve: []string{"internal/feature/*.go"},
	}

	if wa.BeadID != "ntm-1234" {
		t.Errorf("expected BeadID 'ntm-1234', got %q", wa.BeadID)
	}
	if wa.Score != 0.85 {
		t.Errorf("expected Score 0.85, got %f", wa.Score)
	}
	if len(wa.FilesToReserve) != 1 {
		t.Errorf("expected 1 file to reserve, got %d", len(wa.FilesToReserve))
	}
}

func TestAssignmentResultStruct(t *testing.T) {
	t.Parallel()
	ar := AssignmentResult{
		Success:      true,
		MessageSent:  true,
		Reservations: []string{"internal/*.go"},
	}

	if !ar.Success {
		t.Error("expected Success to be true")
	}
	if !ar.MessageSent {
		t.Error("expected MessageSent to be true")
	}
	if ar.Error != "" {
		t.Error("expected empty error on success")
	}
}

func TestCoordinatorWorkAssignedEventUsesOnlyDurableTitle(t *testing.T) {
	t.Parallel()
	planned := &WorkAssignment{BeadID: "ntm-event", BeadTitle: "token=raw-secret", Score: 0.75}
	agentState := &AgentState{AgentType: "cod"}
	details := coordinatorWorkAssignedEventDetails(AssignmentResult{
		Assignment: &WorkAssignment{BeadID: "ntm-event", BeadTitle: "token=[REDACTED]"},
	}, planned, agentState)
	if details["bead_title"] != "token=[REDACTED]" || details["bead_id"] != "ntm-event" || details["agent_type"] != "cod" || details["score"] != 0.75 {
		t.Fatalf("durable event details=%+v", details)
	}
	if strings.Contains(fmt.Sprint(details), "raw-secret") {
		t.Fatalf("event details leaked planned title: %+v", details)
	}

	withoutDurable := coordinatorWorkAssignedEventDetails(AssignmentResult{}, planned, agentState)
	if withoutDurable["bead_title"] != "" || strings.Contains(fmt.Sprint(withoutDurable), "raw-secret") {
		t.Fatalf("event fallback leaked planned title: %+v", withoutDurable)
	}
}

func TestScoreAndSelectAssignmentsSkipsGatedRecommendations(t *testing.T) {
	t.Parallel()
	agent := &AgentState{
		PaneID:        "%0",
		AgentType:     "cc",
		AgentMailName: "BlueFox",
		Status:        robot.StateWaiting,
		Healthy:       true,
	}

	recs := []bv.TriageRecommendation{
		{ID: "ntm-001", Title: "Blocked Task", Status: "Blocked", Score: 0.9},
		{ID: "ntm-dependency", Title: "Dependency gated", Status: "open", BlockedBy: []string{"ntm-prerequisite"}, Score: 0.9},
		{ID: "ntm-operator", Title: "Operator gated", Status: "open", Labels: []string{"human-input"}, Score: 0.9},
		{ID: "ntm-002", Title: "Ready Task", Status: "open", Priority: 1, Score: 0.8},
		{ID: "ntm-003", Title: "Another Ready", Status: "open", Priority: 2, Score: 0.7},
	}

	selected := ScoreAndSelectAssignments([]*AgentState{agent}, recs, DefaultScoreConfig(), nil)

	if len(selected) != 1 {
		t.Fatalf("expected 1 assignment for 1 agent, got %d", len(selected))
	}
	if selected[0].Assignment.BeadID != "ntm-002" {
		t.Errorf("expected BeadID 'ntm-002' (highest-scoring ungated), got %q", selected[0].Assignment.BeadID)
	}
	if selected[0].Assignment.AgentMailName != "BlueFox" {
		t.Errorf("expected AgentMailName 'BlueFox', got %q", selected[0].Assignment.AgentMailName)
	}
}

// ntm#415: `coordinator run` matches work through ScoreAndSelectAssignments,
// which must never pair a labelled bead with a pane of a disallowed type.
func TestScoreAndSelectAssignmentsHonoursLabelAgentTypes(t *testing.T) {
	t.Parallel()
	claude := &AgentState{PaneID: "%0", AgentType: "cc", AgentMailName: "BlueFox", Status: robot.StateWaiting, Healthy: true}
	codex := &AgentState{PaneID: "%1", AgentType: "cod", AgentMailName: "RedHawk", Status: robot.StateWaiting, Healthy: true}
	recs := []bv.TriageRecommendation{
		{ID: "ntm-routed", Title: "Routed task", Status: "open", Priority: 1, Labels: []string{"Fam:Codex"}, Score: 0.9},
		{ID: "ntm-plain", Title: "Plain task", Status: "open", Priority: 2, Score: 0.5},
	}
	selectedIDs := func(selected []ScoredAssignment) map[string]string {
		ids := make(map[string]string, len(selected))
		for _, s := range selected {
			ids[s.Assignment.BeadID] = s.Agent.AgentType
		}
		return ids
	}

	unrouted := selectedIDs(ScoreAndSelectAssignments([]*AgentState{claude}, recs, DefaultScoreConfig(), nil))
	if unrouted["ntm-routed"] != "cc" {
		t.Fatalf("fixture premise: without routing the claude pane should take ntm-routed, got %v", unrouted)
	}

	config := DefaultScoreConfig()
	config.LabelAgentTypes = assignmentstore.NewLabelAgentTypes(map[string][]string{"fam:codex": {"codex"}, "fam:claude": {"cc"}})
	if got := selectedIDs(ScoreAndSelectAssignments([]*AgentState{claude}, recs, config, nil)); len(got) != 1 || got["ntm-plain"] != "cc" {
		t.Fatalf("claude-only pool selections = %v, want only ntm-plain", got)
	}
	if got := selectedIDs(ScoreAndSelectAssignments([]*AgentState{claude, codex}, recs, config, nil)); got["ntm-routed"] != "cod" || got["ntm-plain"] != "cc" {
		t.Fatalf("mixed pool selections = %v, want ntm-routed on cod and ntm-plain on cc", got)
	}

	conflicting := []bv.TriageRecommendation{{ID: "ntm-conflict", Title: "Conflicting", Status: "open", Priority: 1, Labels: []string{"fam:codex", "fam:claude"}, Score: 0.9}}
	if got := ScoreAndSelectAssignments([]*AgentState{claude, codex}, conflicting, config, nil); len(got) != 0 {
		t.Fatalf("bead with disjoint routing labels was assigned: %+v", got)
	}
}

func TestScoreAndSelectAssignmentsAllGated(t *testing.T) {
	t.Parallel()
	agent := &AgentState{
		PaneID:    "%0",
		AgentType: "cc",
	}

	recs := []bv.TriageRecommendation{
		{ID: "ntm-001", Title: "Blocked 1", Status: "Blocked", Score: 0.9},
		{ID: "ntm-002", Title: "Dependency", Status: "open", BlockedBy: []string{"ntm-prerequisite"}, Score: 0.9},
		{ID: "ntm-003", Title: "Operator", Status: "open", Labels: []string{"blocked-on-operator"}, Score: 0.9},
	}

	selected := ScoreAndSelectAssignments([]*AgentState{agent}, recs, DefaultScoreConfig(), nil)

	if len(selected) != 0 {
		t.Errorf("expected no assignments when all recommendations are gated, got %d", len(selected))
	}
}

func TestAttemptAssignmentRequiresMailClient(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	assignment := &WorkAssignment{
		BeadID:        "ntm-001",
		BeadTitle:     "Fix bug",
		AgentPaneID:   "%0",
		AgentMailName: "BlueFox",
		AgentType:     "cc",
	}
	rec := &bv.TriageRecommendation{ID: "ntm-001", Title: "Fix bug"}

	result := c.attemptAssignment(t.Context(), assignment, rec)
	if result.Success {
		t.Fatal("expected assignment to fail without mail client")
	}
	if result.MessageSent {
		t.Fatal("expected no message to be sent without mail client")
	}
	if !strings.Contains(result.Error, "mail client") {
		t.Fatalf("expected missing mail client error, got %q", result.Error)
	}
}

func TestAttemptAssignmentRequiresAgentMailIdentity(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", &agentmail.Client{}, "TestAgent")
	assignment := &WorkAssignment{
		BeadID:      "ntm-001",
		BeadTitle:   "Fix bug",
		AgentPaneID: "%0",
		AgentType:   "cc",
	}
	rec := &bv.TriageRecommendation{ID: "ntm-001", Title: "Fix bug"}

	result := c.attemptAssignment(t.Context(), assignment, rec)
	if result.Success {
		t.Fatal("expected assignment to fail without agent-mail identity")
	}
	if result.MessageSent {
		t.Fatal("expected no message to be sent without agent-mail identity")
	}
	if !strings.Contains(result.Error, "agent-mail identity") {
		t.Fatalf("expected missing identity error, got %q", result.Error)
	}
}

func TestAttemptAssignmentAtomicSuccessPersistsReceipt(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	// Reservation candidates must resolve inside the repository (ntm#302), so
	// the path this assignment reserves has to actually exist.
	if err := os.MkdirAll(filepath.Join(projectDir, "internal", "coordinator"), 0o755); err != nil {
		t.Fatalf("create repository path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "internal", "coordinator", "assign.go"), []byte("package coordinator\n"), 0o600); err != nil {
		t.Fatalf("write repository path: %v", err)
	}
	c := New(testSessionName(t, "coordinator-atomic-success"), projectDir, &agentmail.Client{}, "CoordinatorAgent")
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{
			ID: "ntm-success", Title: "Atomic coordinator success", IssueType: "task", Status: "open", Priority: 1,
			Description: "## Owned outputs\n- internal/coordinator/assign.go\n",
		}, nil
	}
	var order []string
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(_ context.Context, beadID, actor string) (assignmentstore.ClaimReceipt, error) {
			order = append(order, "claim")
			return assignmentstore.ClaimReceipt{BeadID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
		})
		reserve := assignmentstore.ReservationFunc(func(_ context.Context, request assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
			order = append(order, "reserve")
			expiresAt := time.Now().UTC().Add(time.Hour)
			return assignmentstore.LeaseReceipt{
				AgentName: request.AgentName, Target: request.Target,
				Requested: append([]string(nil), request.RequestedPaths...),
				Granted:   append([]string(nil), request.RequestedPaths...), ReservationIDs: []int{73}, ExpiresAt: &expiresAt,
			}, nil
		})
		dispatch := assignmentstore.DispatchFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			order = append(order, "dispatch")
			if request.Target != "%9" || request.AgentName != "BlueFox" || !strings.Contains(request.Prompt, "ntm-success") ||
				request.MailThread != coordinatorAssignmentThread(request.IdempotencyKey) {
				t.Fatalf("dispatch request = %+v", request)
			}
			return assignmentstore.DispatchReceipt{DeliveryID: "mail-91"}, nil
		})
		preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
			return assignmentstore.PromptPreflightResult{DispatchPrompt: request.Prompt, DurablePrompt: request.Prompt}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
	}

	work := &WorkAssignment{
		BeadID: "ntm-success", BeadTitle: "Atomic coordinator success", AgentPaneID: "%9", AgentPaneIndex: 4,
		AgentMailName: "BlueFox", AgentType: "cod", Priority: 1, Score: 0.9,
		FilesToReserve: []string{"internal/coordinator/assign.go"},
	}
	result := c.attemptAssignment(t.Context(), work, &bv.TriageRecommendation{ID: work.BeadID, Title: work.BeadTitle})
	if !result.Success || !result.MessageSent || result.Error != "" || result.ClaimActor == "" || result.IdempotencyKey == "" {
		t.Fatalf("attemptAssignment result = %+v", result)
	}
	if strings.Join(order, ",") != "claim,reserve,dispatch" || len(result.Reservations) != 1 || result.Reservations[0] != "internal/coordinator/assign.go" {
		t.Fatalf("assignment order=%v reservations=%v", order, result.Reservations)
	}
	store, err := assignmentstore.LoadStoreStrict(c.session)
	if err != nil {
		t.Fatalf("LoadStoreStrict: %v", err)
	}
	stored := store.Get(work.BeadID)
	if stored == nil || stored.DispatchState != assignmentstore.DispatchSent || stored.DispatchReceiptID != "mail-91" ||
		stored.DispatchMailThread != coordinatorAssignmentThread(result.IdempotencyKey) ||
		stored.ClaimActor != result.ClaimActor || stored.IdempotencyKey != result.IdempotencyKey || stored.OccupancyKey != "%9" {
		t.Fatalf("durable coordinator assignment = %+v", stored)
	}
}

const coordinatorContextCASSMarker = "NTM_COORDINATOR_CASS_HISTORY"

// writeCoordinatorStubCass writes a stub cass that logs each invocation and
// prints one dateless, high-scoring hit.
func writeCoordinatorStubCass(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cass.log")
	payload := `{"query":"rate limiting","total_matches":1,"hits":[{"source_path":"/home/user/.cass/sessions/gateway/session-a.jsonl",` +
		`"line_number":7,"agent":"codex","content":"` + coordinatorContextCASSMarker + ` token bucket per API key","score":0.93}]}`
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logPath + "'\ncat <<'NTM_FIXTURE_EOF'\n" + payload + "\nNTM_FIXTURE_EOF\n"
	binPath := filepath.Join(dir, "cass")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub cass: %v", err)
	}
	return binPath, logPath
}

func readCoordinatorStubLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read stub log: %v", err)
	}
	return string(data)
}

// TestAttemptAssignmentEnrichesPromptAndRecoveryReplaysRecordedPrompt proves
// coordinator auto-assign enriches the work-assignment message with CASS
// history before the durable intent is recorded, and that pending recovery
// re-delivers the recorded enriched prompt without querying cass again.
func TestAttemptAssignmentEnrichesPromptAndRecoveryReplaysRecordedPrompt(t *testing.T) {
	t.Parallel()
	cassBin, cassLog := writeCoordinatorStubCass(t)
	query := robot.DefaultCASSConfig()
	query.BinaryPath = cassBin
	query.Timeout = 10 * time.Second
	filter := robot.DefaultFilterConfig()
	filter.MinRelevance = 0
	filter.MaxAgeDays = 0
	projectDir := t.TempDir()
	c := New(testSessionName(t, "coordinator-prompt-context"), projectDir, &agentmail.Client{}, "CoordinatorAgent").
		WithPromptContext(robot.PromptContextOptions{WithCASS: true, CASSConfig: &query, FilterConfig: &filter})
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{
			ID: "ntm-context", Title: "Add rate limiting middleware", IssueType: "task", Status: "open", Priority: 1,
			Labels: []string{"gateway"},
		}, nil
	}

	refuseDispatch := true
	var dispatched []string
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(_ context.Context, beadID, actor string) (assignmentstore.ClaimReceipt, error) {
			return assignmentstore.ClaimReceipt{BeadID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
		})
		dispatch := assignmentstore.DispatchFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			if refuseDispatch {
				return assignmentstore.DispatchReceipt{}, assignmentstore.GuaranteeNoActuation(errors.New("mailbox unavailable"))
			}
			dispatched = append(dispatched, request.Prompt)
			return assignmentstore.DispatchReceipt{DeliveryID: "mail-context"}, nil
		})
		preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
			return assignmentstore.PromptPreflightResult{DispatchPrompt: request.Prompt, DurablePrompt: request.Prompt}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, nil, dispatch, preflight)
	}

	work := &WorkAssignment{
		BeadID: "ntm-context", BeadTitle: "Add rate limiting middleware", AgentPaneID: "%9", AgentPaneIndex: 4,
		AgentMailName: "BlueFox", AgentType: "cod", Priority: 1, Score: 0.9,
	}
	rec := &bv.TriageRecommendation{ID: work.BeadID, Title: work.BeadTitle, Labels: []string{"gateway"}}
	first := c.attemptAssignment(t.Context(), work, rec)
	if first.Success || first.MessageSent || first.CASSInjection == nil || first.CASSInjection.ItemsInjected == 0 {
		t.Fatalf("first attempt = %+v (cass %+v), want an enriched intent refused before delivery", first, first.CASSInjection)
	}
	// Enrichment searches globally and within the project at once
	// (cass.SearchContext), both over the bead title and labels.
	cassCalls := readCoordinatorStubLog(t, cassLog)
	var globalSearches, projectSearches int
	for _, call := range strings.Split(strings.TrimSpace(cassCalls), "\n") {
		switch {
		case !strings.HasPrefix(call, "search ") || !strings.Contains(call, "gateway"):
			globalSearches = -1
		case strings.Contains(call, "--workspace="+filepath.Clean(projectDir)+" "):
			projectSearches++
		case !strings.Contains(call, "--workspace="):
			globalSearches++
		default:
			globalSearches = -1
		}
	}
	if globalSearches != 1 || projectSearches != 1 {
		t.Fatalf("cass calls = %q, want one global and one project search over the bead title and labels", cassCalls)
	}

	store, err := assignmentstore.LoadStoreStrict(c.session)
	if err != nil {
		t.Fatalf("LoadStoreStrict: %v", err)
	}
	pending := store.Get(work.BeadID)
	if pending == nil || pending.Status != assignmentstore.StatusClaimed || pending.DispatchState != assignmentstore.DispatchPending {
		t.Fatalf("pending intent = %+v, want a claimed, undelivered row", pending)
	}
	history, body := strings.Index(pending.PendingPrompt, coordinatorContextCASSMarker), strings.Index(pending.PendingPrompt, "# Work Assignment")
	if history < 0 || body < 0 || history > body {
		t.Fatalf("recorded prompt lacks history above the assignment message:\n%s", pending.PendingPrompt)
	}
	if want := assignmentstore.PromptSHA256(c.formatAssignmentMessage(work, rec, pending.ClaimActor)); pending.BaseIntentSHA256 != want {
		t.Fatalf("base intent = %q, want the unenriched message checksum %q", pending.BaseIntentSHA256, want)
	}

	refuseDispatch = false
	recovered := c.recoverPendingAssignment(t.Context(), store, pending, coordinatorWorkAssignmentFromRecord(pending))
	if !recovered.Success || !recovered.MessageSent || recovered.IdempotencyKey != pending.IdempotencyKey {
		t.Fatalf("recovery = %+v, want key %s delivered", recovered, pending.IdempotencyKey)
	}
	if recovered.CASSInjection != nil {
		t.Fatalf("recovery re-ran enrichment: %+v", recovered.CASSInjection)
	}
	if len(dispatched) != 1 || dispatched[0] != pending.PendingPrompt {
		t.Fatalf("recovery delivered %q, want the recorded prompt", dispatched)
	}
	if calls := readCoordinatorStubLog(t, cassLog); calls != cassCalls {
		t.Fatalf("recovery queried cass again: %q", calls)
	}
}

func TestExecuteAtomicAssignmentDoesNotProjectForeignTargetOwner(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-foreign-occupant")
	store := assignmentstore.NewStore(session)
	foreign, err := store.Assign("ntm-foreign", "foreign-secret-title", 4, "cod", "OtherAgent", "foreign prompt")
	if err != nil {
		t.Fatalf("seed foreign assignment: %v", err)
	}
	foreign.IdempotencyKey = "foreign-secret-idempotency-key"
	foreign.DispatchTarget = "%9"
	foreign.OccupancyKey = "%9"
	store.Assignments[foreign.BeadID] = foreign
	if err := store.Save(); err != nil {
		t.Fatalf("persist foreign assignment: %v", err)
	}

	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(context.Context, string, string) (assignmentstore.ClaimReceipt, error) {
			t.Fatal("foreign target race reached claim")
			return assignmentstore.ClaimReceipt{}, nil
		})
		dispatch := assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			t.Fatal("foreign target race reached dispatch")
			return assignmentstore.DispatchReceipt{}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, nil, dispatch, nil)
	}
	work := &WorkAssignment{
		BeadID: "ntm-requested", BeadTitle: "requested-raw-secret", AgentPaneID: "%9", AgentPaneIndex: 4,
		AgentMailName: "BlueLake", AgentType: "cod", FilesToReserve: []string{"internal/requested/**"},
	}
	request := assignmentstore.AtomicRequest{
		BeadID: work.BeadID, BeadTitle: work.BeadTitle, Target: work.AgentPaneID, OccupancyKey: work.AgentPaneID,
		Pane: work.AgentPaneIndex, AgentType: work.AgentType, AgentName: work.AgentMailName, Actor: work.AgentMailName,
		Prompt: "requested prompt", IdempotencyKey: "requested-idempotency-key",
	}
	result := c.executeAtomicAssignment(t.Context(), store, work, request)
	if result.Error == "" || !strings.Contains(result.Error, assignmentstore.ErrTargetOccupied.Error()) {
		t.Fatalf("foreign target result=%+v", result)
	}
	if result.Assignment == nil || result.Assignment.BeadID != work.BeadID || result.Assignment.BeadTitle != "" || len(result.Assignment.FilesToReserve) != 0 {
		t.Fatalf("foreign target projected authoritative row: %+v", result.Assignment)
	}
	if strings.Contains(fmt.Sprint(result), "foreign-secret") {
		t.Fatalf("foreign target leaked owner metadata: %+v", result)
	}
}

func TestValidatedCoordinatorAgentMailProjectIDRequiresExactHumanKey(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		project    *agentmail.Project
		projectKey string
		wantOK     bool
	}{
		{name: "exact", project: &agentmail.Project{ID: 9, HumanKey: "/project"}, projectKey: "/project", wantOK: true},
		{name: "blank human key", project: &agentmail.Project{ID: 9}, projectKey: "/project"},
		{name: "wrong human key", project: &agentmail.Project{ID: 9, HumanKey: "/other"}, projectKey: "/project"},
		{name: "blank expected key", project: &agentmail.Project{ID: 9}, projectKey: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			id, err := validatedCoordinatorAgentMailProjectID(test.project, test.projectKey)
			if test.wantOK && (err != nil || id != 9) {
				t.Fatalf("validated project id=%d error=%v", id, err)
			}
			if !test.wantOK && err == nil {
				t.Fatalf("validated malformed project id=%d", id)
			}
		})
	}
}

func TestCoordinatorAtomicPreflightBlocksSensitiveReservationPathBeforeClaim(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	c := New(testSessionName(t, "coordinator-sensitive-path"), projectDir, &agentmail.Client{}, "CoordinatorAgent")
	c.reservationClient = &fakeCoordinatorReservationClient{}
	store := assignmentstore.NewStore(c.session)
	coordinator := c.newAtomicAssignmentCoordinator(store)
	_, err := coordinator.Execute(t.Context(), assignmentstore.AtomicRequest{
		BeadID: "ntm-sensitive-path", BeadTitle: "Safe title", Target: "%41", OccupancyKey: "%41",
		Pane: 1, AgentType: "cod", AgentName: "BlueLake", Actor: "BlueLake", Prompt: "safe prompt",
		IdempotencyKey: "sensitive-path-key",
		RequestedPaths: []string{"internal/" + "sk-proj-FAKEtestkey1234567890123456789012345678901234" + ".txt"},
	})
	if err == nil || !strings.Contains(err.Error(), "reservation path") {
		t.Fatalf("sensitive path preflight error=%v", err)
	}
	if stored := store.Get("ntm-sensitive-path"); stored != nil {
		t.Fatalf("sensitive path reached durable ledger: %+v", stored)
	}
}

func TestCoordinatorAtomicPolicySnapshotsRemainProjectIsolatedConcurrently(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		gateA = "project-a-approval"
		gateB = "project-b-approval"
	)

	type projectRun struct {
		name        string
		coordinator *SessionCoordinator
		ownBead     string
		crossBead   string
		ownGate     string
		crossGate   string
		claimStop   error
		claimPolicy []string
		claimMu     sync.Mutex
	}
	newProjectRun := func(name, ownGate, crossGate string) *projectRun {
		projectDir := t.TempDir()
		if err := bv.ConfigureProjectOperatorGatedLabels(projectDir, []string{ownGate}); err != nil {
			t.Fatalf("configure %s policy: %v", name, err)
		}
		run := &projectRun{
			name: name, ownBead: "ntm-" + name + "-own-gate", crossBead: "ntm-" + name + "-cross-gate",
			ownGate: ownGate, crossGate: crossGate, claimStop: errors.New(name + " claim policy captured"),
		}
		run.coordinator = New(testSessionName(t, "coordinator-policy-"+name), projectDir, &agentmail.Client{}, "CoordinatorAgent")
		run.coordinator.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
			label := run.crossGate
			if beadID == run.ownBead {
				label = run.ownGate
			}
			return &bv.BeadAssignmentDetails{ID: beadID, Status: "open", Labels: []string{label}}, nil
		}
		run.coordinator.claimBeadForAssignmentFn = func(_ context.Context, _ string, beadID, actor string, gatedLabels []string) (bv.BeadClaimResult, error) {
			run.claimMu.Lock()
			run.claimPolicy = append([]string(nil), gatedLabels...)
			run.claimMu.Unlock()
			return bv.BeadClaimResult{ID: beadID, Actor: actor}, run.claimStop
		}
		return run
	}

	runs := []*projectRun{
		newProjectRun("a", gateA, gateB),
		newProjectRun("b", gateB, gateA),
	}
	type runResult struct {
		run        *projectRun
		ownErr     error
		crossErr   error
		ownMutated bool
		policy     []string
	}
	results := make(chan runResult, len(runs))
	start := make(chan struct{})
	runProject := func(run *projectRun) {
		<-start
		execute := func(beadID, key, target string) (*assignmentstore.AssignmentStore, error) {
			store := assignmentstore.NewStore(testSessionName(t, "coordinator-policy-"+run.name+"-"+key))
			_, err := run.coordinator.newAtomicAssignmentCoordinator(store).Execute(ctx, assignmentstore.AtomicRequest{
				BeadID: beadID, BeadTitle: "Project policy isolation", Target: target, OccupancyKey: target,
				Pane: 1, AgentType: "cod", AgentName: "BlueLake", Actor: "BlueLake",
				Prompt: "verify isolated policy", IdempotencyKey: key,
			})
			return store, err
		}
		ownStore, ownErr := execute(run.ownBead, "own", "%501")
		_, crossErr := execute(run.crossBead, "cross", "%502")
		run.claimMu.Lock()
		policy := append([]string(nil), run.claimPolicy...)
		run.claimMu.Unlock()
		results <- runResult{run: run, ownErr: ownErr, crossErr: crossErr, ownMutated: ownStore.Get(run.ownBead) != nil, policy: policy}
	}
	go runProject(runs[0])
	go runProject(runs[1])
	close(start)

	containsLabel := func(labels []string, wanted string) bool {
		for _, label := range labels {
			if strings.EqualFold(strings.TrimSpace(label), wanted) {
				return true
			}
		}
		return false
	}
	for range runs {
		result := <-results
		if !errors.Is(result.ownErr, assignmentstore.ErrClaimIneligible) || result.ownMutated {
			t.Fatalf("project %s own gate error=%v mutated=%v", result.run.name, result.ownErr, result.ownMutated)
		}
		if !errors.Is(result.crossErr, result.run.claimStop) {
			t.Fatalf("project %s cross gate error=%v, want claim callback", result.run.name, result.crossErr)
		}
		if !containsLabel(result.policy, result.run.ownGate) || containsLabel(result.policy, result.run.crossGate) {
			t.Fatalf("project %s claim policy=%v, want own gate %q without %q", result.run.name, result.policy, result.run.ownGate, result.run.crossGate)
		}
		if !reflect.DeepEqual(result.policy, result.run.coordinator.operatorGatedLabels) {
			t.Fatalf("project %s preauthorization/CAS snapshots differ: claim=%v coordinator=%v", result.run.name, result.policy, result.run.coordinator.operatorGatedLabels)
		}
	}
}

func TestCoordinatorReservationPortPreservesPartialLeaseHandles(t *testing.T) {
	t.Parallel()
	client := &fakeCoordinatorReservationClient{reserveResult: &agentmail.ReservationResult{
		Granted: []agentmail.FileReservation{{
			ID: 71, PathPattern: "internal/coordinator/**", AgentName: "BlueLake", ProjectID: 9, Exclusive: true,
			ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
			Reason:    "bead assignment: ntm-partial",
		}},
		Conflicts: []agentmail.ReservationConflict{{Path: "internal/robot/**", Holders: []string{"OtherAgent"}}},
	}}
	port := &coordinatorAgentMailReservationPort{client: client, projectKey: "/project"}
	lease, err := port.Reserve(t.Context(), assignmentstore.ReservationRequest{
		BeadID: "ntm-partial", AgentName: "BlueLake", Target: "%1",
		RequestedPaths: []string{"internal/coordinator/**", "internal/robot/**"},
	})
	if err == nil || assignmentstore.IsGuaranteedNoReservation(err) {
		t.Fatalf("Reserve() error = %v, want ambiguous partial-lease failure", err)
	}
	if !reflect.DeepEqual(lease.Granted, []string{"internal/coordinator/**"}) || !reflect.DeepEqual(lease.ReservationIDs, []int{71}) {
		t.Fatalf("partial lease = %+v, want retained release handles", lease)
	}
}

func TestCoordinatorReservationPortPreservesMalformedReceiptHandle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*agentmail.FileReservation)
	}{
		{name: "missing project", mutate: func(row *agentmail.FileReservation) { row.ProjectID = 0 }},
		{name: "wrong project", mutate: func(row *agentmail.FileReservation) { row.ProjectID = 10 }},
		{name: "nonexclusive", mutate: func(row *agentmail.FileReservation) { row.Exclusive = false }},
		{name: "wrong agent", mutate: func(row *agentmail.FileReservation) { row.AgentName = "OtherAgent" }},
		{name: "wrong reason", mutate: func(row *agentmail.FileReservation) { row.Reason = "bead assignment: ntm-other" }},
		{name: "unexpected path", mutate: func(row *agentmail.FileReservation) { row.PathPattern = "internal/unexpected/**" }},
		{name: "missing expiry", mutate: func(row *agentmail.FileReservation) { row.ExpiresTS = agentmail.FlexTime{} }},
		{name: "expired", mutate: func(row *agentmail.FileReservation) {
			row.ExpiresTS = agentmail.FlexTime{Time: time.Now().UTC().Add(-time.Second)}
		}},
		{name: "released", mutate: func(row *agentmail.FileReservation) {
			released := agentmail.FlexTime{Time: time.Now().UTC()}
			row.ReleasedTS = &released
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			row := agentmail.FileReservation{
				ID: 79, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/coordinator/**", Exclusive: true,
				ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
				Reason:    "bead assignment: ntm-malformed",
			}
			test.mutate(&row)
			client := &fakeCoordinatorReservationClient{reserveResult: &agentmail.ReservationResult{Granted: []agentmail.FileReservation{row}}}
			port := &coordinatorAgentMailReservationPort{client: client, projectKey: "/project"}
			lease, err := port.Reserve(t.Context(), assignmentstore.ReservationRequest{
				BeadID: "ntm-malformed", AgentName: "BlueLake", Target: "%1", RequestedPaths: []string{"internal/coordinator/**"},
			})
			if err == nil || !reflect.DeepEqual(lease.ReservationIDs, []int{79}) {
				t.Fatalf("Reserve() lease=%+v error=%v, want retained positive handle", lease, err)
			}
		})
	}
}

func TestCoordinatorReservationPortReconcilesInterruptedLease(t *testing.T) {
	t.Parallel()
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{
		{ID: 81, PathPattern: "internal/coordinator/**", AgentName: "BlueLake", ProjectID: 9, Exclusive: true, Reason: "bead assignment: ntm-reconcile", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}},
		{ID: 82, PathPattern: "internal/robot/**", AgentName: "BlueLake", ProjectID: 9, Exclusive: true, Reason: "bead assignment: ntm-reconcile", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}},
	}}
	port := &coordinatorAgentMailReservationPort{client: client, projectKey: "/project"}
	got, err := port.ReconcileReservation(t.Context(), assignmentstore.ReservationRequest{
		BeadID: "ntm-reconcile", AgentName: "BlueLake", Target: "%1",
		RequestedPaths: []string{"internal/coordinator/**", "internal/robot/**"},
	}, assignmentstore.LeaseReceipt{})
	if err != nil {
		t.Fatalf("ReconcileReservation: %v", err)
	}
	if got.State != assignmentstore.ReservationReconciliationReserved || !reflect.DeepEqual(got.Lease.ReservationIDs, []int{81, 82}) {
		t.Fatalf("reconciliation = %+v, want complete reserved lease", got)
	}
}

func TestCoordinatorReservationPortReconcilesPartialLeaseAsKnownReserved(t *testing.T) {
	t.Parallel()
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 83, PathPattern: "internal/coordinator/**", AgentName: "BlueLake", ProjectID: 9, Exclusive: true,
		Reason: "bead assignment: ntm-partial-reconcile", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	port := &coordinatorAgentMailReservationPort{client: client, projectKey: "/project"}
	got, err := port.ReconcileReservation(t.Context(), assignmentstore.ReservationRequest{
		BeadID: "ntm-partial-reconcile", AgentName: "BlueLake", Target: "%1",
		RequestedPaths: []string{"internal/coordinator/**", "internal/robot/**"},
	}, assignmentstore.LeaseReceipt{})
	if err != nil {
		t.Fatalf("ReconcileReservation: %v", err)
	}
	if got.State != assignmentstore.ReservationReconciliationReserved || !reflect.DeepEqual(got.Lease.ReservationIDs, []int{83}) ||
		!reflect.DeepEqual(got.Lease.Granted, []string{"internal/coordinator/**"}) {
		t.Fatalf("partial reconciliation = %+v, want known reserved handles", got)
	}
}

func TestCoordinatorReservationPortReconcileMalformedReceiptRetainsHandle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*agentmail.FileReservation)
	}{
		{name: "missing project", mutate: func(row *agentmail.FileReservation) { row.ProjectID = 0 }},
		{name: "wrong project", mutate: func(row *agentmail.FileReservation) { row.ProjectID = 10 }},
		{name: "nonexclusive", mutate: func(row *agentmail.FileReservation) { row.Exclusive = false }},
		{name: "missing expiry", mutate: func(row *agentmail.FileReservation) { row.ExpiresTS = agentmail.FlexTime{} }},
		{name: "expired", mutate: func(row *agentmail.FileReservation) {
			row.ExpiresTS = agentmail.FlexTime{Time: time.Now().UTC().Add(-time.Second)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := agentmail.FileReservation{
				ID: 84, PathPattern: "internal/coordinator/**", AgentName: "BlueLake", ProjectID: 9, Exclusive: true,
				Reason: "bead assignment: ntm-malformed-reconcile", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
			}
			test.mutate(&row)
			client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{row}}
			port := &coordinatorAgentMailReservationPort{client: client, projectKey: "/project"}
			got, err := port.ReconcileReservation(t.Context(), assignmentstore.ReservationRequest{
				BeadID: "ntm-malformed-reconcile", AgentName: "BlueLake", Target: "%1", RequestedPaths: []string{"internal/coordinator/**"},
			}, assignmentstore.LeaseReceipt{})
			if err != nil {
				t.Fatalf("ReconcileReservation: %v", err)
			}
			if got.State != assignmentstore.ReservationReconciliationUnknown || !reflect.DeepEqual(got.Lease.ReservationIDs, []int{84}) {
				t.Fatalf("malformed reconciliation = %+v, want unknown with retained handle", got)
			}
		})
	}
}

func TestCoordinatorReservationPortPreflightFailureGuaranteesNoLease(t *testing.T) {
	t.Parallel()
	port := &coordinatorAgentMailReservationPort{client: &fakeCoordinatorReservationClient{}, projectKey: "/project"}
	_, err := port.Reserve(t.Context(), assignmentstore.ReservationRequest{
		AgentName: "BlueLake", RequestedPaths: []string{"internal/**", "internal/**"},
	})
	if err == nil || !assignmentstore.IsGuaranteedNoReservation(err) {
		t.Fatalf("Reserve() error = %v, want guaranteed no-reservation failure", err)
	}
}

func coordinatorReleaseBarrier(beadID, agentName string) *assignmentstore.Assignment {
	return &assignmentstore.Assignment{
		BeadID: beadID, AgentName: agentName, ClearState: assignmentstore.ClearStateReservationReleasing,
	}
}

func TestReleaseCoordinatorLeaseVerifiesAbsenceDespiteSuccessCount(t *testing.T) {
	t.Parallel()
	reservation := agentmail.FileReservation{
		ID: 91, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/coordinator/**", Exclusive: true,
		Reason: "bead assignment: ntm-release-proof", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}
	client := &fakeCoordinatorReservationClient{
		reservations:  []agentmail.FileReservation{reservation},
		releaseResult: &agentmail.ReleaseReservationsResult{Released: 1},
		keepOnRelease: true,
	}
	c := New("release-proof", "/project", nil, "Coordinator")
	c.reservationClient = client
	lease := assignmentstore.LeaseReceipt{AgentName: "BlueLake", ReservationIDs: []int{91}, Granted: []string{"internal/coordinator/**"}}
	barrier := coordinatorReleaseBarrier("ntm-release-proof", "BlueLake")
	if err := c.releaseCoordinatorLease(t.Context(), barrier, lease); err == nil || !strings.Contains(err.Error(), "remain active") {
		t.Fatalf("unverified success-count error=%v", err)
	}
	client.keepOnRelease = false
	if err := c.releaseCoordinatorLease(t.Context(), barrier, lease); err != nil {
		t.Fatalf("verified retry: %v", err)
	}
}

func TestReleaseCoordinatorLeaseNeverReleasesDifferentBeadOnSamePath(t *testing.T) {
	t.Parallel()
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{
		{ID: 92, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/shared.go", Exclusive: true, Reason: "bead assignment: ntm-old", ExpiresTS: expires},
		{ID: 93, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/shared.go", Exclusive: true, Reason: "bead assignment: ntm-new", ExpiresTS: expires},
	}}
	c := New("release-collateral", "/project", nil, "Coordinator")
	c.reservationClient = client
	if err := c.releaseCoordinatorLease(t.Context(), coordinatorReleaseBarrier("ntm-old", "BlueLake"), assignmentstore.LeaseReceipt{
		AgentName: "BlueLake", Granted: []string{"internal/shared.go"},
	}); err != nil {
		t.Fatalf("release exact old lease: %v", err)
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{92}) {
		t.Fatalf("release IDs=%v, want only old bead ID", client.releaseIDs)
	}
	if len(client.reservations) != 1 || client.reservations[0].ID != 93 {
		t.Fatalf("different-bead reservation was changed: %+v", client.reservations)
	}
}

func TestReleaseCoordinatorLeasePathOnlyRejectsDuplicateExactLeasesBeforeRelease(t *testing.T) {
	t.Parallel()
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{
		{ID: 921, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/shared.go", Exclusive: true, Reason: "bead assignment: ntm-duplicate", ExpiresTS: expires},
		{ID: 922, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/shared.go", Exclusive: true, Reason: "bead assignment: ntm-duplicate", ExpiresTS: expires},
		{ID: 923, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/unique.go", Exclusive: true, Reason: "bead assignment: ntm-duplicate", ExpiresTS: expires},
	}}
	c := New("release-duplicate", "/project", nil, "Coordinator")
	c.reservationClient = client
	err := c.releaseCoordinatorLease(t.Context(), coordinatorReleaseBarrier("ntm-duplicate", "BlueLake"), assignmentstore.LeaseReceipt{
		AgentName: "BlueLake", Granted: []string{"internal/shared.go", "internal/unique.go"},
	})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate path-only cleanup error=%v", err)
	}
	if len(client.releaseIDs) != 0 || len(client.releasePaths) != 0 || len(client.reservations) != 3 {
		t.Fatalf("ambiguous cleanup actuated release: ids=%v paths=%v reservations=%+v", client.releaseIDs, client.releasePaths, client.reservations)
	}
}

func TestReleaseCoordinatorLeaseByIDPreservesNewerGenerationForSameBead(t *testing.T) {
	t.Parallel()
	expires := agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{
		{ID: 94, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/old.go", Exclusive: true, Reason: "bead assignment: ntm-same", ExpiresTS: expires},
		{ID: 95, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/new.go", Exclusive: true, Reason: "bead assignment: ntm-same", ExpiresTS: expires},
	}}
	c := New("release-generation", "/project", nil, "Coordinator")
	c.reservationClient = client
	if err := c.releaseCoordinatorLease(t.Context(), coordinatorReleaseBarrier("ntm-same", "BlueLake"), assignmentstore.LeaseReceipt{
		AgentName: "BlueLake", ReservationIDs: []int{94}, Granted: []string{"internal/old.go"},
	}); err != nil {
		t.Fatalf("release exact prior generation: %v", err)
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{94}) {
		t.Fatalf("release IDs=%v, want only prior generation ID", client.releaseIDs)
	}
	if len(client.reservations) != 1 || client.reservations[0].ID != 95 {
		t.Fatalf("newer same-bead reservation was changed: %+v", client.reservations)
	}
}

func TestReleaseCoordinatorLeaseRecoversUniqueChangedIDForSameBeadAndPath(t *testing.T) {
	t.Parallel()
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 952, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/shared.go", Exclusive: true,
		Reason: "bead assignment: ntm-drift", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New("release-drift", "/project", nil, "Coordinator")
	c.reservationClient = client
	err := c.releaseCoordinatorLease(t.Context(), coordinatorReleaseBarrier("ntm-drift", "BlueLake"), assignmentstore.LeaseReceipt{
		AgentName: "BlueLake", ReservationIDs: []int{951}, Granted: []string{"internal/shared.go"},
	})
	if err != nil {
		t.Fatalf("changed-ID cleanup error=%v", err)
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{952}) || len(client.reservations) != 0 {
		t.Fatalf("changed-ID cleanup calls=%v reservations=%+v", client.releaseIDs, client.reservations)
	}
}

func TestReleaseCoordinatorLeaseRejectsIDPathBindingMismatch(t *testing.T) {
	t.Parallel()
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 96, ProjectID: 9, AgentName: "BlueLake", PathPattern: "internal/new.go", Exclusive: true,
		Reason: "bead assignment: ntm-mismatch", ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New("release-binding", "/project", nil, "Coordinator")
	c.reservationClient = client
	err := c.releaseCoordinatorLease(t.Context(), coordinatorReleaseBarrier("ntm-mismatch", "BlueLake"), assignmentstore.LeaseReceipt{
		AgentName: "BlueLake", ReservationIDs: []int{96}, Granted: []string{"internal/old.go"},
	})
	if err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("binding mismatch error=%v", err)
	}
	if len(client.releaseIDs) != 0 || len(client.reservations) != 1 || client.reservations[0].ID != 96 {
		t.Fatalf("mismatched reservation was changed: calls=%v reservations=%+v", client.releaseIDs, client.reservations)
	}
}

func TestAssignWorkSkipsPersistedActiveRecommendation(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-active-filter")
	store := assignmentstore.NewStore(session)
	store.Assignments["ntm-active"] = &assignmentstore.Assignment{
		BeadID: "ntm-active", BeadTitle: "Already assigned", Pane: 1,
		DispatchTarget: "%1", OccupancyKey: "%1", AgentType: "cod", AgentName: "BlueLake",
		Status: assignmentstore.StatusAssigned, AssignedAt: time.Now().UTC(), PromptSent: "work",
	}
	if err := store.Save(); err != nil {
		t.Fatalf("save canonical active assignment: %v", err)
	}
	c := New(session, t.TempDir(), nil, "CoordinatorAgent")
	c.config.AutoAssign = true
	c.config.IdleThreshold = 0
	now := time.Now().UTC()
	c.agents["%1"] = &AgentState{
		PaneID: "%1", PaneIndex: 1, AgentType: "cod", AgentMailName: "BlueLake",
		Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		LastActivity: now.Add(-time.Minute), ObservedAt: now, ObservationFreshness: status.FreshnessFresh,
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{{
			ID: "ntm-active", Title: "Already assigned", Type: "task", Status: "open", Priority: 1, Score: 1,
		}}, nil
	}
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		return "in_progress", nil
	}
	results, err := c.AssignWork(t.Context())
	if err != nil {
		t.Fatalf("AssignWork: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("active recommendation produced assignments: %+v", results)
	}
}

func TestAssignmentCandidatesHonorAssignOnlyIdle(t *testing.T) {
	t.Parallel()
	c := New("coordinator-candidate-policy", t.TempDir(), nil, "CoordinatorAgent")
	now := time.Now().UTC()
	c.config.IdleThreshold = 0
	c.agents["%1"] = &AgentState{
		PaneID: "%1", Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		ObservedAt: now, ObservationFreshness: status.FreshnessFresh,
	}
	c.agents["%2"] = &AgentState{
		PaneID: "%2", Status: robot.StateGenerating, Healthy: true, SafeToDispatch: false,
		ObservedAt: now, ObservationFreshness: status.FreshnessFresh,
	}

	c.config.AssignOnlyIdle = true
	idleOnly := c.getAssignmentCandidates()
	if len(idleOnly) != 1 || idleOnly[0].PaneID != "%1" {
		t.Fatalf("idle-only candidates = %+v, want only %%1", idleOnly)
	}

	c.config.AssignOnlyIdle = false
	allHealthy := c.getAssignmentCandidates()
	if len(allHealthy) != 2 {
		t.Fatalf("queue-enabled candidates = %+v, want both healthy current panes", allHealthy)
	}
}

func TestAssignWorkReconcilesClosedAssignmentAndReusesPane(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-reconciliation")
	store := assignmentstore.NewStore(session)
	if _, err := store.Assign("ntm-closed", "Already completed", 1, "cod", "BlueLake", "old work"); err != nil {
		t.Fatalf("seed closed assignment: %v", err)
	}

	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.config.AutoAssign = true
	c.config.AssignOnlyIdle = true
	c.config.IdleThreshold = 0
	now := time.Now().UTC()
	c.agents["%1"] = &AgentState{
		PaneID: "%1", PaneIndex: 1, AgentType: "cod", AgentMailName: "BlueLake",
		Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		LastActivity: now.Add(-time.Minute), ObservedAt: now, ObservationFreshness: status.FreshnessFresh,
	}
	c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
		if beadID == "ntm-closed" {
			return "closed", nil
		}
		return "open", nil
	}
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Fresh work", IssueType: "task", Status: "open", Priority: 1}, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{{
			ID: "ntm-new", Title: "Fresh work", Type: "task", Status: "open", Priority: 1, Score: 1,
		}}, nil
	}
	c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(_ context.Context, beadID, actor string) (assignmentstore.ClaimReceipt, error) {
			return assignmentstore.ClaimReceipt{BeadID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
		})
		reserve := assignmentstore.ReservationFunc(func(_ context.Context, request assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
			return assignmentstore.LeaseReceipt{AgentName: request.AgentName, Target: request.Target}, nil
		})
		dispatch := assignmentstore.DispatchFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			if request.Target != "%1" || request.AgentName != "BlueLake" {
				t.Fatalf("dispatch request = %+v", request)
			}
			return assignmentstore.DispatchReceipt{DeliveryID: "mail-reuse"}, nil
		})
		preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
			return assignmentstore.PromptPreflightResult{DispatchPrompt: request.Prompt, DurablePrompt: request.Prompt}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
	}

	results, err := c.AssignWork(t.Context())
	if err != nil {
		t.Fatalf("AssignWork: %v", err)
	}
	if len(results) != 1 || !results[0].Success || results[0].Assignment == nil || results[0].Assignment.BeadID != "ntm-new" {
		t.Fatalf("assignment results = %+v", results)
	}

	reloaded, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload assignment ledger: %v", err)
	}
	if closed := reloaded.Get("ntm-closed"); closed == nil || closed.Status != assignmentstore.StatusCompleted {
		t.Fatalf("reconciled assignment = %+v, want completed", closed)
	}
	if fresh := reloaded.Get("ntm-new"); fresh == nil || fresh.Status != assignmentstore.StatusAssigned || fresh.DispatchReceiptID != "mail-reuse" {
		t.Fatalf("fresh assignment = %+v", fresh)
	}
}

func TestAssignWorkReconcilesClosedAssignmentBeforeCandidateGate(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-before-candidates")
	store := assignmentstore.NewStore(session)
	if _, err := store.Assign("ntm-closed", "Already completed", 1, "cod", "BlueLake", "old work"); err != nil {
		t.Fatalf("seed closed assignment: %v", err)
	}

	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.config.AutoAssign = true
	c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
		if beadID != "ntm-closed" {
			t.Fatalf("unexpected status lookup for %s", beadID)
		}
		return "closed", nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		t.Fatal("actionable planning must not run when there are no assignment candidates")
		return nil, nil
	}

	results, err := c.AssignWork(t.Context())
	if err != nil || len(results) != 0 {
		t.Fatalf("AssignWork results=%+v err=%v, want empty success", results, err)
	}
	reloaded, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload assignment ledger: %v", err)
	}
	if closed := reloaded.Get("ntm-closed"); closed == nil || closed.Status != assignmentstore.StatusCompleted || closed.CompletedAt == nil {
		t.Fatalf("reconciled assignment = %+v, want completed before candidate gate", closed)
	}
}

func addEligibleCoordinatorAgent(c *SessionCoordinator, paneID, agentName string) {
	now := time.Now().UTC()
	c.config.AutoAssign = true
	c.config.AssignOnlyIdle = true
	c.config.IdleThreshold = 0
	c.agents[paneID] = &AgentState{
		PaneID: paneID, PaneIndex: 1, AgentType: "cod", AgentMailName: agentName,
		Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		LastActivity: now.Add(-time.Minute), ObservedAt: now, ObservationFreshness: status.FreshnessFresh,
	}
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "in_progress", nil }
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) { return nil, nil }
}

func TestAssignWorkRepairsCorruptPreclaimReadsBeforeDispatch(t *testing.T) {
	if !isIsolatedCoordTestChild() {
		t.Parallel()
	}
	for _, test := range []struct {
		name       string
		planning   bool
		verified   bool
		gated      bool
		unrelated  bool
		wantError  bool
		wantAssign bool
	}{
		{name: "planning read", planning: true, verified: true, wantAssign: true},
		{name: "live eligibility read", verified: true, wantAssign: true},
		{name: "unverified repair", planning: true, wantError: true},
		{name: "operator gate survives", verified: true, gated: true},
		{name: "unrelated error", planning: true, unrelated: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if runIsolatedCoordTest(t) {
				return
			}
			t.Setenv("HOME", t.TempDir())
			projectDir := t.TempDir()
			beadsDir := filepath.Join(projectDir, ".beads")
			if err := os.Mkdir(beadsDir, 0755); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(beadsDir, "index.db")
			database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			_, err = database.Exec(`CREATE TABLE issues (id TEXT PRIMARY KEY, status TEXT NOT NULL);
CREATE INDEX idx_issues_status ON issues(status);
CREATE INDEX idx_issues_tombstone ON issues(status) WHERE status = 'tombstone';
INSERT INTO issues VALUES ('ntm-deleted', 'tombstone');`)
			closeErr := database.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("create preservation indexes: %v, close: %v", err, closeErr)
			}
			jsonlPath := filepath.Join(beadsDir, "issues.jsonl")
			source := []byte("{\"id\":\"ntm-deleted\",\"status\":\"tombstone\"}\n")
			if err := os.WriteFile(jsonlPath, source, 0600); err != nil {
				t.Fatal(err)
			}
			binDir := t.TempDir()
			writeJSON := func(name string, value any) {
				t.Helper()
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(binDir, name+".json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeJSON("info", map[string]any{"database_path": dbPath, "jsonl_path": jsonlPath})
			code := "DATABASE_ERROR"
			if test.unrelated {
				code = "VALIDATION_ERROR"
			}
			writeJSON("read-error", map[string]any{"error": map[string]any{"code": code, "message": "Database error: database disk image is malformed"}})
			warning := "the tombstone issue IDs could not be read before the rebuild (Database error: database disk image is malformed); preservation of unflushed local state could not be established"
			writeJSON("sync", map[string]any{"error": map[string]any{
				"code": "SYNC_CONFLICT", "message": "Sync conflict: Automatic database recovery refused because unflushed-state preservation could not be established:\n- " + warning + "\nThe database was not replaced.",
			}})
			writeJSON("doctor", map[string]any{
				"exit_code": 2, "code": "fix_partial", "ok": false, "repaired": true,
				"database_verified": test.verified, "verified": false, "preservation_verified": false,
				"skipped": 0, "fk_violations_cleaned": 0, "preserved_history": []any{},
				"history_preservation_warnings": []string{}, "dirty_preservation_warnings": []string{warning},
				"verified_backups":        []any{map[string]any{"backup": filepath.Join(beadsDir, "index.db.backup")}},
				"recovery_failure_marker": filepath.Join(beadsDir, "recovery-marker"), "recovery_failure_marker_error": nil,
			})
			labels := []string{}
			if test.gated {
				labels = append(labels, "operator-only")
			}
			writeJSON("details", []any{map[string]any{"id": "ntm-recover-read", "title": "Recovered work", "status": "open", "issue_type": "task", "labels": labels}})
			script := `#!/bin/sh
set -eu
[ "$1" = "--lock-timeout" ] && [ "$2" = "5000" ] || exit 97
shift 2
printf '%s\n' "$*" >> "$NTM_COORD_RECOVERY_FIXTURE/calls"
case "$1" in
info)
  [ "$*" = "info --json --no-auto-import --no-auto-flush" ] || exit 98
  cat "$NTM_COORD_RECOVERY_FIXTURE/info.json" ;;
sync)
  [ "$*" = "sync --import-only --rebuild --json" ] || exit 98
  cat "$NTM_COORD_RECOVERY_FIXTURE/sync.json"
  exit 6 ;;
doctor)
  [ "$*" = "doctor --repair --json" ] || exit 98
  cat "$NTM_COORD_RECOVERY_FIXTURE/doctor.json"
  : > "$NTM_COORD_RECOVERY_FIXTURE/repaired"
  exit 2 ;;
ready|show)
  if [ ! -f "$NTM_COORD_RECOVERY_FIXTURE/repaired" ]; then
    cat "$NTM_COORD_RECOVERY_FIXTURE/read-error.json"
    exit 2
  fi
  cat "$NTM_COORD_RECOVERY_FIXTURE/details.json" ;;
*) exit 99 ;;
esac
`
			if err := os.WriteFile(filepath.Join(binDir, "br"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_COORD_RECOVERY_FIXTURE", binDir)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := bv.ConfigureProjectOperatorGatedLabels(projectDir, []string{"operator-only"}); err != nil {
				t.Fatal(err)
			}
			c := New("coordinator-preclaim-recovery", projectDir, &agentmail.Client{}, "CoordinatorAgent")
			addEligibleCoordinatorAgent(c, "%85", "BlueLake")
			c.workItemStatusFn = nil // Exercise real live details instead of the fixture's status stub.
			planningCalls := 0
			c.actionableRecommendationsFn = func(ctx context.Context, dir string, _ int) ([]bv.TriageRecommendation, error) {
				planningCalls++
				if test.planning {
					if _, err := bv.RunBdContext(ctx, dir, "ready", "--json"); err != nil {
						return nil, err
					}
				}
				return []bv.TriageRecommendation{{ID: "ntm-recover-read", Title: "Recovered work", Status: "open", Type: "task", Priority: 1, Score: 1}}, nil
			}
			claims, dispatches := 0, 0
			c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
				claim := assignmentstore.ClaimFunc(func(_ context.Context, id, actor string) (assignmentstore.ClaimReceipt, error) {
					claims++
					return assignmentstore.ClaimReceipt{BeadID: id, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
				})
				dispatch := assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
					dispatches++
					return assignmentstore.DispatchReceipt{DeliveryID: "recovered-read-delivery"}, nil
				})
				preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
					return assignmentstore.PromptPreflightResult{DispatchPrompt: request.Prompt, DurablePrompt: request.Prompt}, nil
				})
				return assignmentstore.NewAtomicCoordinator(store, claim, nil, dispatch, preflight).
					WithAssignmentEligibilityAuthorizationPort(assignmentstore.AssignmentEligibilityAuthorizationFunc(func(ctx context.Context, request assignmentstore.AssignmentEligibilityAuthorizationRequest) error {
						// This authorization remains a plain read, even after preflight repair.
						_, err := bv.GetBeadAssignmentDetailsContext(ctx, projectDir, request.BeadID)
						return err
					}))
			}
			results, err := c.AssignWork(t.Context())
			if (err != nil) != test.wantError {
				t.Fatalf("AssignWork results=%+v error=%v", results, err)
			}
			wantEffects := 0
			if test.wantAssign {
				wantEffects = 1
				if len(results) != 1 || !results[0].Success {
					t.Fatalf("repaired assignment results=%+v", results)
				}
			}
			if claims != wantEffects || dispatches != wantEffects {
				t.Fatalf("claims=%d dispatches=%d, want %d each", claims, dispatches, wantEffects)
			}
			calls, err := os.ReadFile(filepath.Join(binDir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			wantRepairs := 1
			if test.unrelated {
				wantRepairs = 0
			}
			if strings.Count(string(calls), "sync --import-only --rebuild --json\n") != wantRepairs || strings.Count(string(calls), "doctor --repair --json\n") != wantRepairs {
				t.Fatalf("repair calls=%s", calls)
			}
			wantPlanning := 1
			if test.planning && test.verified {
				wantPlanning = 2
			}
			if planningCalls != wantPlanning {
				t.Fatalf("planning reads=%d, want %d", planningCalls, wantPlanning)
			}
			after, err := os.ReadFile(jsonlPath)
			if err != nil || string(after) != string(source) {
				t.Fatalf("authoritative JSONL changed: %q, %v", after, err)
			}
		})
	}
}

func TestAssignWorkFailsClosedBeforePendingRecoveryWhenActionableVerificationFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
	}{
		{name: "plan", err: bv.ErrActionablePlanUnverified},
		{name: "labels", err: bv.ErrActionableLabelsUnverified},
	}

	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			session := testSessionName(t, fmt.Sprintf("coordinator-actionable-%s-failure", test.name))
			request := assignmentstore.AtomicRequest{
				BeadID:         "ntm-pending-" + test.name,
				BeadTitle:      "Pending recovery must wait for verified " + test.name,
				Target:         fmt.Sprintf("%%%d", index+81),
				OccupancyKey:   fmt.Sprintf("%%%d", index+81),
				Pane:           index + 1,
				AgentType:      "cod",
				AgentName:      "BlueLake" + test.name,
				Actor:          "BlueLake" + test.name,
				Prompt:         "pending verified recovery prompt",
				IdempotencyKey: "coordinator-actionable-" + test.name + "-key",
			}
			store := assignmentstore.NewStore(session)
			actor := assignmentstore.StableClaimActor(request.Actor, request.IdempotencyKey)
			if _, err := store.RecordAtomicIntent(request, actor, time.Now().UTC()); err != nil {
				t.Fatalf("RecordAtomicIntent: %v", err)
			}
			if _, err := store.RecordAtomicClaim(request, assignmentstore.ClaimReceipt{
				BeadID: request.BeadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("RecordAtomicClaim: %v", err)
			}

			c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
			addEligibleCoordinatorAgent(c, request.Target, request.AgentName)
			verificationCalls := 0
			c.actionableRecommendationsFn = func(_ context.Context, projectKey string, limit int) ([]bv.TriageRecommendation, error) {
				verificationCalls++
				if projectKey != c.projectKey || limit != 0 {
					t.Fatalf("actionable verification project=%q limit=%d", projectKey, limit)
				}
				return nil, fmt.Errorf("injected %s verification failure: %w", test.name, test.err)
			}
			factoryCalls := 0
			claimCalls := 0
			reserveCalls := 0
			dispatchCalls := 0
			c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
				factoryCalls++
				claim := assignmentstore.ClaimFunc(func(_ context.Context, beadID, gotActor string) (assignmentstore.ClaimReceipt, error) {
					claimCalls++
					return assignmentstore.ClaimReceipt{BeadID: beadID, Actor: gotActor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
				})
				reserve := assignmentstore.ReservationFunc(func(_ context.Context, req assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
					reserveCalls++
					return assignmentstore.LeaseReceipt{AgentName: req.AgentName, Target: req.Target}, nil
				})
				dispatch := assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
					dispatchCalls++
					return assignmentstore.DispatchReceipt{DeliveryID: "must-not-dispatch"}, nil
				})
				preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, req assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
					return assignmentstore.PromptPreflightResult{DispatchPrompt: req.Prompt, DurablePrompt: req.Prompt}, nil
				})
				return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
			}

			results, err := c.AssignWork(t.Context())
			if !errors.Is(err, test.err) || results != nil {
				t.Fatalf("AssignWork results=%+v error=%v, want typed fail-closed error", results, err)
			}
			if verificationCalls != 1 || factoryCalls != 0 || claimCalls != 0 || reserveCalls != 0 || dispatchCalls != 0 {
				t.Fatalf("calls verification=%d factory=%d claim=%d reserve=%d dispatch=%d", verificationCalls, factoryCalls, claimCalls, reserveCalls, dispatchCalls)
			}
			reloaded, err := assignmentstore.LoadStoreStrict(session)
			if err != nil {
				t.Fatalf("reload pending assignment: %v", err)
			}
			pending := reloaded.Get(request.BeadID)
			if pending == nil || pending.DispatchState != assignmentstore.DispatchPending || pending.DispatchAttempts != 0 {
				t.Fatalf("pending assignment changed across verification failure: %+v", pending)
			}
		})
	}
}

func TestAssignWorkUsesPlanOnlyVerifiedRecommendationWithoutReintroducingStaleTriageRows(t *testing.T) {
	t.Parallel()
	const (
		planOnlyID    = "ntm-plan-only"
		staleTriageID = "ntm-stale-triage-only"
	)
	c := New(testSessionName(t, "coordinator-verified-membership"), t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	addEligibleCoordinatorAgent(c, "%83", "BlueLake")
	verificationCalls := 0
	c.actionableRecommendationsFn = func(_ context.Context, projectKey string, limit int) ([]bv.TriageRecommendation, error) {
		verificationCalls++
		if projectKey != c.projectKey || limit != 0 {
			t.Fatalf("actionable verification project=%q limit=%d", projectKey, limit)
		}
		return []bv.TriageRecommendation{{
			ID: planOnlyID, Title: "Plan-only actionable work", Type: "task", Status: "open", Priority: 1, Score: 1,
		}}, nil
	}
	var detailLookups []string
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		detailLookups = append(detailLookups, beadID)
		if beadID == staleTriageID {
			t.Fatal("stale triage-only recommendation was reintroduced")
		}
		return &bv.BeadAssignmentDetails{ID: planOnlyID, Title: "Plan-only actionable work", IssueType: "task", Status: "open"}, nil
	}
	c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory("mail-plan-only")

	results, err := c.AssignWork(t.Context())
	if err != nil || len(results) != 1 || !results[0].Success || results[0].Assignment == nil || results[0].Assignment.BeadID != planOnlyID {
		t.Fatalf("AssignWork results=%+v error=%v", results, err)
	}
	if verificationCalls != 1 || !reflect.DeepEqual(detailLookups, []string{planOnlyID, planOnlyID}) {
		t.Fatalf("verification calls=%d detail lookups=%v", verificationCalls, detailLookups)
	}
}

func TestAssignWorkAppliesLiveConfiguredOperatorGateBeforeClaimAndDispatch(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	if err := bv.ConfigureProjectOperatorGatedLabels(projectDir, []string{"coordinator-approval-required"}); err != nil {
		t.Fatalf("configure project policy: %v", err)
	}

	c := New(testSessionName(t, "coordinator-live-operator-gate"), projectDir, &agentmail.Client{}, "CoordinatorAgent")
	addEligibleCoordinatorAgent(c, "%84", "BlueLake")
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{{
			ID: "ntm-live-operator-gate", Title: "Stale ungated work", Type: "task", Status: "open", Priority: 1, Score: 1,
		}}, nil
	}
	detailCalls := 0
	c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
		detailCalls++
		return &bv.BeadAssignmentDetails{
			ID: "ntm-live-operator-gate", Title: "Live gated work", IssueType: "task", Status: "open", Labels: []string{" Coordinator-Approval-Required "},
		}, nil
	}
	factoryCalls := 0
	c.atomicCoordinatorFactory = func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		factoryCalls++
		return nil
	}

	results, err := c.AssignWork(t.Context())
	if err != nil || len(results) != 0 {
		t.Fatalf("AssignWork results=%+v error=%v, want live operator gate to skip assignment", results, err)
	}
	if detailCalls != 1 || factoryCalls != 0 {
		t.Fatalf("live detail calls=%d atomic factory calls=%d", detailCalls, factoryCalls)
	}
}

// ntm#415: `coordinator run` re-reads each bead before it plans and again
// before it claims. A routing label that arrived after triage keeps the bead
// off a disallowed pane at each of those reads and at the atomic pre-claim
// check.
func TestCoordinatorLiveChecksEnforceLabelAgentTypes(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	if err := bv.ConfigureProjectLabelAgentTypes(projectDir, map[string][]string{"fam:claude": {"cc"}, "fam:codex": {"cod"}}); err != nil {
		t.Fatalf("configure project routing: %v", err)
	}

	for _, test := range []struct {
		name string
		// labels returns the live labels for the nth details read (from 1).
		labels      func(read int) []string
		wantFactory int
		wantRefusal bool
	}{
		{name: "allowed", labels: func(int) []string { return []string{"fam:codex"} }, wantFactory: 1},
		{name: "routed-before-planning", labels: func(int) []string { return []string{"Fam:Claude"} }},
		{name: "routed-before-claim", labels: func(read int) []string {
			if read == 1 {
				return nil
			}
			return []string{"Fam:Claude"}
		}, wantRefusal: true},
	} {
		c := New(testSessionName(t, "coordinator-live-routing-"+test.name), projectDir, &agentmail.Client{}, "CoordinatorAgent")
		addEligibleCoordinatorAgent(c, "%84", "BlueLake")
		c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
			return []bv.TriageRecommendation{{
				ID: "ntm-live-routing", Title: "Unlabelled at triage", Type: "task", Status: "open", Priority: 1, Score: 1,
			}}, nil
		}
		reads := 0
		c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
			reads++
			return &bv.BeadAssignmentDetails{
				ID: "ntm-live-routing", Title: "Labelled live", IssueType: "task", Status: "open", Labels: test.labels(reads),
			}, nil
		}
		factoryCalls := 0
		c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
			factoryCalls++
			// Reaching the factory is the evidence; stop at the claim.
			return assignmentstore.NewAtomicCoordinator(store,
				assignmentstore.ClaimFunc(func(context.Context, string, string) (assignmentstore.ClaimReceipt, error) {
					return assignmentstore.ClaimReceipt{}, errors.New("routing test stops before the claim")
				}),
				nil,
				assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
					t.Errorf("%s: dispatch ran", test.name)
					return assignmentstore.DispatchReceipt{}, nil
				}),
			)
		}
		results, err := c.AssignWork(t.Context())
		if err != nil {
			t.Fatalf("%s: AssignWork error=%v", test.name, err)
		}
		if factoryCalls != test.wantFactory {
			t.Fatalf("%s: atomic factory calls=%d, want %d (results %+v)", test.name, factoryCalls, test.wantFactory, results)
		}
		refused := len(results) == 1 && strings.Contains(results[0].Error, "label Fam:Claude requires agent type cc")
		if test.wantRefusal != refused || (test.wantFactory == 0 && !test.wantRefusal && len(results) != 0) {
			t.Fatalf("%s: results=%+v, want routing refusal=%t", test.name, results, test.wantRefusal)
		}
	}

	c := New(testSessionName(t, "coordinator-atomic-routing"), projectDir, &agentmail.Client{}, "CoordinatorAgent")
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Routed", IssueType: "task", Status: "open", Labels: []string{"fam:claude"}}, nil
	}
	store := assignmentstore.NewStore(c.session)
	_, err := c.newAtomicAssignmentCoordinator(store).Execute(t.Context(), assignmentstore.AtomicRequest{
		BeadID: "ntm-atomic-routing", BeadTitle: "Routed", Target: "%41", OccupancyKey: "%41",
		Pane: 1, AgentType: "cod", AgentName: "BlueLake", Actor: "BlueLake", Prompt: "routed prompt",
		IdempotencyKey: "atomic-routing-key",
	})
	if !errors.Is(err, assignmentstore.ErrClaimIneligible) || !strings.Contains(err.Error(), "label fam:claude requires agent type cc") {
		t.Fatalf("atomic pre-claim error=%v, want routing refusal", err)
	}
	if stored := store.Get("ntm-atomic-routing"); stored != nil {
		t.Fatalf("misrouted bead reached the durable ledger: %+v", stored)
	}
}

func TestAssignWorkRecoversKnownUnsentIntentWithOriginalIdentity(t *testing.T) {
	t.Parallel()
	for _, discovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("discovery=%t", discovery), func(t *testing.T) {
			t.Parallel()
			session := testSessionName(t, "coordinator-recover-pending")
			paths := []string{"internal/coordinator/assign.go"}
			request := assignmentstore.AtomicRequest{
				BeadID: "ntm-recover", BeadTitle: "Recover internal/coordinator/assign.go",
				Target: "%91", OccupancyKey: "%91", Pane: 1, AgentType: "cod", AgentName: "BlueLake",
				Actor: "BlueLake", Prompt: "durable coordinator recovery prompt", IdempotencyKey: "coordinator-recovery-key",
				RequireReservation: true, RequestedPaths: paths, ReservationTTL: time.Hour,
			}
			if discovery {
				request.RequestedPaths = nil
				request.AllowReservationDiscovery = true
			}
			store := assignmentstore.NewStore(session)
			actor := assignmentstore.StableClaimActor(request.Actor, request.IdempotencyKey)
			if _, err := store.RecordAtomicIntent(request, actor, time.Now().UTC()); err != nil {
				t.Fatalf("RecordAtomicIntent: %v", err)
			}
			if _, err := store.RecordAtomicClaim(request, assignmentstore.ClaimReceipt{
				BeadID: request.BeadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("RecordAtomicClaim: %v", err)
			}
			if err := store.RecordAtomicReservation(request.BeadID, request.IdempotencyKey, assignmentstore.ReservationFailed,
				assignmentstore.LeaseReceipt{AgentName: request.AgentName, Target: request.Target, Requested: paths},
				assignmentstore.GuaranteeNoReservation(errors.New("first reservation attempt was not granted"))); err != nil {
				t.Fatalf("RecordAtomicReservation: %v", err)
			}

			c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
			addEligibleCoordinatorAgent(c, request.Target, request.AgentName)
			claimCalls := 0
			reserveCalls := 0
			dispatchCalls := 0
			c.atomicCoordinatorFactory = func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
				claim := assignmentstore.ClaimFunc(func(context.Context, string, string) (assignmentstore.ClaimReceipt, error) {
					claimCalls++
					return assignmentstore.ClaimReceipt{}, errors.New("claim must not repeat for a claimed row")
				})
				reserve := assignmentstore.ReservationFunc(func(_ context.Context, req assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
					reserveCalls++
					if !reflect.DeepEqual(req.RequestedPaths, paths) {
						t.Fatalf("recovery reservation scope = %v, want original scope %v", req.RequestedPaths, paths)
					}
					expiresAt := time.Now().UTC().Add(time.Hour)
					return assignmentstore.LeaseReceipt{
						AgentName: req.AgentName, Target: req.Target, Requested: append([]string(nil), req.RequestedPaths...),
						Granted: append([]string(nil), req.RequestedPaths...), ReservationIDs: []int{911}, ExpiresAt: &expiresAt,
					}, nil
				})
				dispatch := assignmentstore.DispatchFunc(func(_ context.Context, req assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
					dispatchCalls++
					if req.IdempotencyKey != request.IdempotencyKey || req.Target != request.Target || req.AgentName != request.AgentName || req.Prompt != request.Prompt {
						t.Fatalf("recovery dispatch request = %+v", req)
					}
					return assignmentstore.DispatchReceipt{DeliveryID: "mail-recovered"}, nil
				})
				preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, req assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
					return assignmentstore.PromptPreflightResult{DispatchPrompt: req.Prompt, DurablePrompt: req.Prompt}, nil
				})
				return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
			}

			results, err := c.AssignWork(t.Context())
			if err != nil {
				t.Fatalf("AssignWork error = %v", err)
			}
			if len(results) != 1 || !results[0].Success || results[0].IdempotencyKey != request.IdempotencyKey || results[0].ClaimActor != actor {
				t.Fatalf("recovery results = %+v", results)
			}
			if claimCalls != 0 || reserveCalls != 1 || dispatchCalls != 1 {
				t.Fatalf("recovery side effects claim=%d reserve=%d dispatch=%d", claimCalls, reserveCalls, dispatchCalls)
			}
			recovered, err := assignmentstore.LoadStoreStrict(session)
			if err != nil {
				t.Fatalf("reload recovery ledger: %v", err)
			}
			stored := recovered.Get(request.BeadID)
			if stored == nil || stored.DispatchState != assignmentstore.DispatchSent || stored.DispatchReceiptID != "mail-recovered" || stored.IdempotencyKey != request.IdempotencyKey {
				t.Fatalf("recovered ledger = %+v", stored)
			}
			if stored.ReservationDiscovery != discovery || !reflect.DeepEqual(stored.ReservationInputPaths, request.RequestedPaths) ||
				!reflect.DeepEqual(stored.ReservationRequested, paths) {
				t.Fatalf("recovery changed original reservation intent: %+v", stored)
			}
		})
	}
}

func TestPendingRecoveryIdentityErrorRejectsReusedPaneIdentity(t *testing.T) {
	t.Parallel()
	recorded := &assignmentstore.Assignment{OccupancyKey: "%91", AgentType: "cod", AgentName: "BlueLake"}
	candidate := &AgentState{PaneID: "%91", AgentType: "codex", AgentMailName: "BlueLake"}
	if err := pendingRecoveryIdentityError(recorded, candidate); err != nil {
		t.Fatalf("matching identity: %v", err)
	}

	typeChanged := *candidate
	typeChanged.AgentType = "claude"
	if err := pendingRecoveryIdentityError(recorded, &typeChanged); err == nil || !strings.Contains(err.Error(), "changed agent type") {
		t.Fatalf("type drift error=%v", err)
	}

	nameChanged := *candidate
	nameChanged.AgentMailName = "NewAgent"
	if err := pendingRecoveryIdentityError(recorded, &nameChanged); err == nil || !strings.Contains(err.Error(), "changed Agent Mail identity") {
		t.Fatalf("name drift error=%v", err)
	}
}

func TestAssignWorkKeepsUnknownDispatchFailClosed(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-dispatch-unknown")
	request := assignmentstore.AtomicRequest{
		BeadID: "ntm-sending", BeadTitle: "Sending", Target: "%92", OccupancyKey: "%92", Pane: 1,
		AgentType: "cod", AgentName: "BlueLake", Actor: "BlueLake", Prompt: "ambiguous delivery",
		IdempotencyKey: "coordinator-sending-key",
	}
	store := assignmentstore.NewStore(session)
	actor := assignmentstore.StableClaimActor(request.Actor, request.IdempotencyKey)
	if _, err := store.RecordAtomicIntent(request, actor, time.Now().UTC()); err != nil {
		t.Fatalf("RecordAtomicIntent: %v", err)
	}
	if _, err := store.RecordAtomicClaim(request, assignmentstore.ClaimReceipt{BeadID: request.BeadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("RecordAtomicClaim: %v", err)
	}
	if err := store.RecordAtomicDispatchStarted(assignmentstore.DispatchRequest{BeadID: request.BeadID, IdempotencyKey: request.IdempotencyKey}, time.Now().UTC()); err != nil {
		t.Fatalf("RecordAtomicDispatchStarted: %v", err)
	}

	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.dispatchDeliveryProbeFn = func(context.Context, *assignmentstore.Assignment) (assignmentstore.DispatchReceipt, bool, error) {
		return assignmentstore.DispatchReceipt{}, false, errors.New("delivery evidence unavailable")
	}
	addEligibleCoordinatorAgent(c, request.Target, request.AgentName)
	c.atomicCoordinatorFactory = func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		t.Fatal("unknown dispatch must not reach an atomic retry")
		return nil
	}
	results, err := c.AssignWork(t.Context())
	if err != nil {
		t.Fatalf("AssignWork: %v", err)
	}
	if len(results) != 1 || results[0].Success || !strings.Contains(results[0].Error, assignmentstore.ErrDispatchOutcomeUnknown.Error()) {
		t.Fatalf("unknown dispatch results = %+v", results)
	}
	stored := store.Get(request.BeadID)
	if stored == nil || stored.DispatchState != assignmentstore.DispatchSending || stored.DispatchAttempts != 1 {
		t.Fatalf("unknown dispatch ledger changed = %+v", stored)
	}
}

func TestMaintainAssignmentsRetainsUnboundReservationBarrier(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"closed dispatch", "recorded acquisition"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			const beadID = "ntm-heartbeat"
			startedAt := time.Now().UTC()
			row := &assignmentstore.Assignment{
				BeadID: beadID, Pane: 1, AgentName: "BlueLake", Status: assignmentstore.StatusClaimed,
				AssignedAt: startedAt.Add(-time.Hour), ClaimActor: "BlueLake/original",
				DispatchTarget: "%94", OccupancyKey: "%94", DispatchState: assignmentstore.DispatchPending,
				ClearState: assignmentstore.ClearStateReservationReleasing, ClearStartedAt: &startedAt,
				PendingTerminalStatus: assignmentstore.StatusFailed,
			}
			if mode == "closed dispatch" {
				row.StrandedDispatchResolvedAt = &startedAt
				row.StrandedDispatchReason = "Beads confirmed this bead closed while its dispatch outcome was unknown"
			} else {
				row.ReservationState, row.ReservationCompleted = assignmentstore.ReservationReserved, true
			}
			store.Assignments[beadID] = row
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			claimCalls := 0
			c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
				claimCalls++
				return true, nil
			}
			err := c.MaintainAssignments(t.Context())
			if err == nil || !strings.Contains(err.Error(), "without a verified closure project") || claimCalls != 0 || len(client.releaseIDs) != 0 {
				t.Fatalf("unbound maintenance err=%v claims=%d leases=%v", err, claimCalls, client.releaseIDs)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if current := store.Get(beadID); current == nil || current.ClearState != assignmentstore.ClearStateReservationReleasing ||
				current.TerminalClaimReleased || current.Status != assignmentstore.StatusClaimed {
				t.Fatalf("unbound barrier advanced: %+v", current)
			}
		})
	}
}

func TestMaintenanceRecoversUndiscoveredLegacyClearReservations(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	row := store.Assignments["ntm-heartbeat"]
	row.Status, row.DispatchState = assignmentstore.StatusClaimed, assignmentstore.DispatchSending
	row.IdempotencyKey, row.ReservationState = "", ""
	row.ReservationRequired, row.ReservationCompleted = false, false
	row.ReservedPaths, row.ReservationIDs = nil, nil
	row.ReservationRequested = nil
	for i := range client.reservations {
		client.reservations[i].CreatedTS.Time = row.AssignedAt.Add(time.Minute)
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	closed := func(context.Context, string, string) (string, error) { return "closed", nil }
	if _, err := store.BeginClearForClosedBeadIfCurrent(t.Context(), store.Get(row.BeadID), time.Now().UTC(), c.projectKey, closed); err != nil {
		t.Fatal(err)
	}
	claims := 0
	c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
		claims++
		if len(client.reservations) != 1 || client.reservations[0].ID != 999 {
			t.Fatal("claim release preceded the authoritative lease cleanup")
		}
		return true, nil
	}
	c.reservationClient = New(c.session, c.projectKey, nil, "").reservationClient
	if err := c.MaintainAssignments(t.Context()); err == nil {
		t.Fatal("missing Agent Mail client allowed cleanup")
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(row.BeadID); !got.HasPendingClosedBeadClear() || got.ClearState != assignmentstore.ClearStateReservationReleasing ||
		claims != 0 || len(client.releaseIDs) != 0 || store.ClearedGeneration(row.BeadID) != 0 {
		t.Fatalf("legacy clear prematurely advanced: %+v leases=%v", got, client.releaseIDs)
	}
	c.reservationClient = client
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if store.Get(row.BeadID) != nil || store.ClearedGeneration(row.BeadID) != 1 || claims != 1 ||
		!reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) {
		t.Fatalf("legacy clear did not finish exactly once: claims=%d leases=%v", claims, client.releaseIDs)
	}
}

func TestMaintainAssignmentsSettlesClosedClaimWithMissingLeaseScope(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"legacy", "partial atomic receipt", "reservations disabled"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			c.WithCompletionEvents()
			if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			const beadID = "ntm-heartbeat"
			row := store.Assignments[beadID]
			row.Status, row.DispatchState = assignmentstore.StatusClaimed, assignmentstore.DispatchSending
			row.ReservationIDs, row.ReservedPaths, row.ReservationRequested = nil, nil, nil
			row.ReservationCompleted = false
			for i := range client.reservations {
				client.reservations[i].CreatedTS.Time = row.AssignedAt.Add(time.Minute)
			}
			switch mode {
			case "legacy":
				row.IdempotencyKey, row.ReservationState, row.ReservationRequired = "", "", false
			case "partial atomic receipt":
				row.ReservationState, row.ReservationAttempts = assignmentstore.ReservationUnknown, 1
				row.ReservationIDs, row.ReservedPaths = []int{941}, []string{"internal/a.go"}
			case "reservations disabled":
				row.ReservationState, row.ReservationRequired = assignmentstore.ReservationPending, false
				c.reservationClient = nil
			}
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
			claims := 0
			c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
				claims++
				return true, nil
			}
			if mode != "reservations disabled" {
				client.listErr = errors.New("lease inventory unavailable")
				if err := c.MaintainAssignments(t.Context()); err == nil || claims != 0 || len(client.releaseIDs) != 0 {
					t.Fatalf("unproven inventory advanced: err=%v claims=%d release=%v", err, claims, client.releaseIDs)
				}
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				barrier := store.Get(beadID)
				if barrier.ClosedCleanupProject() == "" || barrier.TerminalCleanupProject != "" || barrier.ClearState != assignmentstore.ClearStateReservationReleasing ||
					barrier.PendingTerminalStatus != assignmentstore.StatusFailed || barrier.PendingCompletionEventID == "" {
					t.Fatalf("lost the active dispatch outcome or its project: %+v", barrier)
				}
				project := c.projectKey
				c.projectKey = t.TempDir()
				if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
					t.Fatal(err)
				}
				client.listErr = nil
				if err := c.MaintainAssignments(t.Context()); err == nil || claims != 0 || len(client.releaseIDs) != 0 {
					t.Fatalf("recovery in another project: err=%v claims=%d release=%v", err, claims, client.releaseIDs)
				}
				c.projectKey = project
				c.workItemStatusFn = func(context.Context, string) (string, error) {
					t.Fatal("recovery ignored the persisted closure")
					return "", nil
				}
			}
			if err := c.MaintainAssignments(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			got := store.Get(beadID)
			if got.Status != assignmentstore.StatusFailed || got.FailedAt == nil || got.ClearState != assignmentstore.ClearStateNone || got.ClosedCleanupProject() != "" ||
				got.TerminalDispatchRetired || got.DispatchReceiptID != "" || len(store.ListPendingCompletionEvents()) != 1 || claims != 1 {
				t.Fatalf("closed unreleased claim outcome = %+v, claims=%d", got, claims)
			}
			if mode != "reservations disabled" && (!reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) || len(client.reservations) != 1 || client.reservations[0].ID != 999) {
				t.Fatalf("release=%v remaining=%v", client.releaseIDs, client.reservations)
			}
		})
	}
}

// TestMaintainAssignmentsRetiresHandedOffAssignment covers ntm#407: a worker
// that passes its finished bead on (clearing the assignee, or handing it to a
// different owner in a supported state) must not keep its pane, leases
// and claim until the bead eventually closes. Leaving in_progress alone, or
// a cleared assignee alone, is not enough evidence.
func TestMaintainAssignmentsRetiresHandedOffAssignment(t *testing.T) {
	t.Parallel()
	const beadID, actor = "ntm-heartbeat", "BlueLake:heartbeat-generation"
	for _, tc := range []struct {
		name     string
		status   string
		assignee string
		retire   bool
	}{
		{name: "custom status, assignee cleared", status: "batch_pending", assignee: "", retire: true},
		{name: "back to open, assignee cleared", status: "open", assignee: "", retire: true},
		{name: "blocked, taken by someone else", status: "blocked", assignee: "OtherAgent", retire: true},
		{name: "deferred, taken by someone else", status: "deferred", assignee: "OtherAgent", retire: true},
		{name: "custom status, still ntm's claim", status: "batch_pending", assignee: actor, retire: false},
		{name: "custom status, taken by someone else", status: "batch_pending", assignee: "OtherAgent", retire: false},
		{name: "blocked, worker's registered name", status: "blocked", assignee: "BlueLake", retire: false},
		{name: "blocked, worker's case-variant registered name", status: "blocked", assignee: " bluelake ", retire: false},
		{name: "in progress, assignee cleared", status: "in_progress", assignee: "", retire: false},
		{name: "in progress, taken by someone else", status: "in_progress", assignee: "OtherAgent", retire: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			c.WithCompletionEvents()
			if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			c.workItemStatusFn = func(context.Context, string) (string, error) { return tc.status, nil }
			c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
				return &bv.BeadAssignmentDetails{ID: beadID, Status: tc.status, Assignee: tc.assignee}, nil
			}
			var claimReleases []string
			c.releaseWorkItemClaimFn = func(_ context.Context, _ string, _ string, claimActor string) (bool, error) {
				claimReleases = append(claimReleases, claimActor)
				if tc.assignee == "" {
					return false, nil // The transaction verified an already-unowned bead.
				}
				return false, &bv.BeadClaimReleaseBlockedError{BeadID: beadID, ExpectedActor: claimActor, CurrentActor: tc.assignee, Status: tc.status}
			}

			err := c.MaintainAssignments(t.Context())
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			got := store.Get(beadID)
			if !tc.retire {
				// The lease is not renewed for a custom status, so maintenance may
				// report degraded protection; it must not retire the assignment.
				if got == nil || got.Status != assignmentstore.StatusWorking || got.ClearState != assignmentstore.ClearStateNone ||
					got.PendingTerminalStatus != "" || got.PendingCompletionEventID != "" || got.ClaimActor != actor ||
					!reflect.DeepEqual(got.ReservationIDs, []int{941, 942}) || len(store.ListActive()) != 1 ||
					len(client.releaseIDs) != 0 || len(claimReleases) != 0 {
					t.Fatalf("retired without proof (err=%v): row=%+v release=%v claims=%v", err, got, client.releaseIDs, claimReleases)
				}
				return
			}
			if err != nil {
				t.Fatalf("MaintainAssignments: %v", err)
			}
			if got.Status != assignmentstore.StatusCompleted || got.ClearState != assignmentstore.ClearStateNone ||
				len(got.ReservationIDs) != 0 || got.ReservationState != assignmentstore.ReservationReleased {
				t.Fatalf("handed-off assignment not retired: %+v", got)
			}
			if len(store.ListActive()) != 0 {
				t.Fatalf("pane still occupied: %+v", store.ListActive())
			}
			if !reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) || len(client.reservations) != 1 || client.reservations[0].ID != 999 {
				t.Fatalf("lease release = %v remaining=%v, want exactly the generation's 941 and 942", client.releaseIDs, client.reservations)
			}
			if !reflect.DeepEqual(claimReleases, []string{actor}) {
				t.Fatalf("claim releases = %v, want one guarded release for %s", claimReleases, actor)
			}
			if len(store.ListPendingCompletionEvents()) != 1 {
				t.Fatalf("watch was not told the pane is free: events=%v", store.ListPendingCompletionEvents())
			}
		})
	}
}

func TestMaintainAssignmentsRetainsChangedClaimDuringTerminalCleanup(t *testing.T) {
	t.Parallel()
	for _, recovery := range []string{"restored actor", "already unowned"} {
		t.Run(recovery, func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			c.WithCompletionEvents()
			if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			const beadID = "ntm-heartbeat"
			original := store.Get(beadID)
			if _, applied, err := store.BeginTerminalReconciliationWithCompletionEventIfCurrent(t.Context(), original, assignmentstore.StatusFailed, "lost physical pane"); err != nil || !applied {
				t.Fatalf("begin cleanup: applied=%t err=%v", applied, err)
			}
			owner := original.AgentName
			calls := 0
			c.releaseWorkItemClaimFn = func(_ context.Context, dir, id, actor string) (bool, error) {
				calls++
				if dir != c.projectKey || id != beadID || actor != original.ClaimActor {
					t.Fatalf("cleanup substituted claim authority: project=%q bead=%q actor=%q", dir, id, actor)
				}
				if owner == "" {
					return false, nil
				}
				if owner != actor {
					return false, &bv.BeadClaimReleaseBlockedError{BeadID: id, ExpectedActor: actor, CurrentActor: owner, Status: "in_progress"}
				}
				owner = ""
				return true, nil
			}
			for range 2 {
				if err := c.MaintainAssignments(t.Context()); !errors.Is(err, bv.ErrBeadClaimReleaseBlocked) {
					t.Fatalf("maintenance hid an unresolved claim: %v", err)
				}
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				row := store.Get(beadID)
				if row == nil || row.Status != assignmentstore.StatusWorking || row.ClearState != assignmentstore.ClearStateLeasesReleased ||
					row.TerminalClaimReleased || !strings.Contains(row.ClearError, original.AgentName) || len(store.ListActive()) != 1 ||
					len(store.ListPendingCompletionEvents()) != 0 || owner != original.AgentName {
					t.Fatalf("maintenance abandoned a changed claim: owner=%q row=%+v", owner, row)
				}
			}
			if !reflect.DeepEqual(client.releaseIDs, [][]int{{941, 942}}) || len(client.reservations) != 1 || client.reservations[0].ID != 999 {
				t.Fatalf("retry repeated lease cleanup or touched unrelated work: releases=%v remaining=%v", client.releaseIDs, client.reservations)
			}
			if recovery == "restored actor" {
				owner = original.ClaimActor
			} else {
				owner = ""
			}
			if err := c.MaintainAssignments(t.Context()); err != nil {
				t.Fatalf("resolved claim could not resume: %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			row := store.Get(beadID)
			if row == nil || row.Status != assignmentstore.StatusFailed || row.ClearState != assignmentstore.ClearStateNone ||
				len(store.ListActive()) != 0 || len(store.ListPendingCompletionEvents()) != 1 || calls != 3 || owner != "" {
				t.Fatalf("resolved terminal cleanup incomplete: calls=%d owner=%q row=%+v", calls, owner, row)
			}
		})
	}
}

func TestMaintainAssignmentsResumesInterruptedClosedBeadClear(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	c.WithCompletionEvents()
	const beadID = "ntm-heartbeat"
	if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	row := store.Assignments[beadID]
	row.Status = assignmentstore.StatusClaimed
	row.DispatchState = assignmentstore.DispatchSending
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}

	closed := func(context.Context, string, string) (string, error) { return "closed", nil }
	before := store.Get(beadID)
	barrier, err := store.BeginClearForClosedBeadIfCurrent(t.Context(), before, time.Now().UTC(), c.projectKey, closed)
	if err != nil {
		t.Fatal(err)
	}
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		t.Fatal("maintenance requested fresh closure evidence for an authorized clear")
		return "", nil
	}
	interrupted := errors.New("claim release interrupted")
	claims := 0
	c.releaseWorkItemClaimFn = func(_ context.Context, project, id, actor string) (bool, error) {
		if project != barrier.ClosedBeadClearProject || id != beadID || actor != before.ClaimActor {
			t.Fatalf("unexpected claim release: %q %q %q", project, id, actor)
		}
		claims++
		if claims == 1 {
			return false, interrupted
		}
		return true, nil
	}
	if err := c.MaintainAssignments(t.Context()); !errors.Is(err, interrupted) {
		t.Fatalf("first maintenance error = %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	checkpoint := store.Get(beadID)
	if !checkpoint.HasPendingClosedBeadClear() || checkpoint.ClearState != assignmentstore.ClearStateLeasesReleased ||
		!reflect.DeepEqual(client.releaseIDs, [][]int{before.ReservationIDs}) {
		t.Fatalf("interrupted clear = %+v, leases = %v", checkpoint, client.releaseIDs)
	}
	for i := 0; i < 2; i++ {
		if err := c.MaintainAssignments(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if store.Get(beadID) != nil || store.ClearedGeneration(beadID) != 1 || len(store.ListPendingCompletionEvents()) != 0 ||
		claims != 2 || len(client.releaseIDs) != 1 {
		t.Fatalf("remaining=%+v generation=%d claims=%d leases=%v", store.Get(beadID), store.ClearedGeneration(beadID), claims, client.releaseIDs)
	}
}

func TestMaintainAssignmentsRecoversClosedBeadWithUnknownDispatch(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	c.WithCompletionEvents()
	const beadID = "ntm-heartbeat"
	current := store.Assignments[beadID]
	current.Status = assignmentstore.StatusClaimed
	current.DispatchState = assignmentstore.DispatchSending
	current.DispatchAttempts = 1
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	before := store.Get(beadID)
	// A sending assignment must wait for the cleanup lock before consulting
	// the tracker, so its closure evidence cannot go stale behind a dispatch.
	reads := 0
	trackerStatus := "in_progress"
	c.workItemStatusFn = func(_ context.Context, id string) (string, error) {
		if id != beadID {
			t.Fatalf("status lookup for unrelated bead %q", id)
		}
		reads++
		return trackerStatus, nil
	}
	unlock, err := store.AcquireExternalCleanupLock(t.Context(), beadID)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	err = c.reconcileTerminalAssignments(waitCtx, store)
	cancel()
	unlock()
	if !errors.Is(err, context.DeadlineExceeded) || reads != 0 {
		t.Fatalf("status read before obtaining the cleanup lock: reads=%d err=%v", reads, err)
	}
	claimCalls := 0
	c.releaseWorkItemClaimFn = func(_ context.Context, project, id, actor string) (bool, error) {
		if project != c.projectKey || id != beadID || actor != before.ClaimActor {
			t.Fatalf("release of unrelated claim %q %q %q", project, id, actor)
		}
		claimCalls++
		if claimCalls == 1 {
			return false, errors.New("claim release interrupted")
		}
		return true, nil
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	if after := store.Get(beadID); !reflect.DeepEqual(before, after) || len(client.releaseIDs) != 0 || claimCalls != 0 || reads != 1 {
		t.Fatalf("live bead lost its sending assignment: %+v leases=%v claims=%d reads=%d", after, client.releaseIDs, claimCalls, reads)
	}

	trackerStatus = "closed"
	if err := c.MaintainAssignments(t.Context()); err == nil || !strings.Contains(err.Error(), "claim release interrupted") {
		t.Fatalf("expected interruption after releasing exact leases, got %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	checkpoint := store.Get(beadID)
	if checkpoint.ClearState != assignmentstore.ClearStateLeasesReleased || checkpoint.PendingTerminalStatus != assignmentstore.StatusFailed ||
		checkpoint.PendingCompletionEventID == "" || !reflect.DeepEqual(client.releaseIDs, [][]int{before.ReservationIDs}) {
		t.Fatalf("lost cleanup checkpoint: %+v leases=%v", checkpoint, client.releaseIDs)
	}
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		t.Fatal("retried cleanup re-read a durable closure")
		return "", nil
	}
	if err := c.MaintainAssignments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(beadID)
	if after.Status != assignmentstore.StatusFailed || after.DispatchReceiptID != "" || after.DispatchAttempts != before.DispatchAttempts ||
		after.PendingCompletionEventID != checkpoint.PendingCompletionEventID || len(store.ListPendingCompletionEvents()) != 1 ||
		len(store.ListActive()) != 0 || len(client.releaseIDs) != 1 || claimCalls != 2 {
		t.Fatalf("terminal cleanup result: %+v leases=%v claims=%d", after, client.releaseIDs, claimCalls)
	}
}

func TestMaintainAssignmentsReleasesClosedSendingBeadAfterLocalTerminalTransition(t *testing.T) {
	t.Parallel()
	for _, terminal := range []assignmentstore.AssignmentStatus{assignmentstore.StatusFailed, assignmentstore.StatusCompleted} {
		t.Run(string(terminal), func(t *testing.T) {
			t.Parallel()
			c, store, client := newAssignmentHeartbeatTestCoordinator(t)
			c.WithCompletionEvents()
			if err := os.Mkdir(filepath.Join(c.projectKey, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			project, err := filepath.EvalSymlinks(c.projectKey)
			if err != nil {
				t.Fatal(err)
			}
			const beadID = "ntm-heartbeat"
			row := store.Assignments[beadID]
			row.Status, row.DispatchState = assignmentstore.StatusClaimed, assignmentstore.DispatchSending
			row.DispatchAttempts = 1
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			if terminal == assignmentstore.StatusFailed {
				if err := store.MarkFailed(beadID, "original failure"); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := store.UpdateStatus(beadID, assignmentstore.StatusAssigned); err != nil {
					t.Fatal(err)
				}
				if err := store.MarkCompleted(beadID); err != nil {
					t.Fatal(err)
				}
			}
			before := store.Get(beadID)
			if len(store.ListActive()) != 0 {
				t.Fatal("terminal send was exposed to ordinary dispatch recovery")
			}
			trackerStatus := "in_progress"
			c.workItemStatusFn = func(context.Context, string) (string, error) { return trackerStatus, nil }
			claims := 0
			interrupted := errors.New("claim release interrupted")
			c.releaseWorkItemClaimFn = func(_ context.Context, key, id, actor string) (bool, error) {
				if id != beadID || key != project || actor != before.ClaimActor {
					t.Fatalf("unexpected claim release: project=%q id=%q actor=%q", key, id, actor)
				}
				claims++
				if claims == 1 {
					return false, interrupted
				}
				return true, nil
			}
			for _, status := range []string{"in_progress", "tombstone"} {
				trackerStatus = status
				if err := c.MaintainAssignments(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, store.Get(beadID)) || len(client.releaseIDs) != 0 || claims != 0 {
					t.Fatalf("maintenance released a sending bead with tracker status %q", status)
				}
			}

			trackerStatus = "closed"
			if terminal == assignmentstore.StatusCompleted {
				// Older clients could finish an assignment without persisting
				// its leases. An incomplete inventory must keep the outcome fenced.
				row := store.Assignments[beadID]
				row.IdempotencyKey, row.ReservationIDs, row.ReservedPaths = "", nil, nil
				row.ReservationRequested = nil
				if err := store.Save(); err != nil {
					t.Fatal(err)
				}
				client.listErr = errors.New("incomplete inventory")
				if err := c.MaintainAssignments(t.Context()); err == nil || claims != 0 || len(client.releaseIDs) != 0 {
					t.Fatalf("legacy reservations were retired without proof: err=%v releases=%v claims=%d", err, client.releaseIDs, claims)
				}
				if err := store.LoadStrict(); err != nil {
					t.Fatal(err)
				}
				if got := store.Get(beadID); got.TerminalCleanupProject != project || got.ClearState != assignmentstore.ClearStateReservationReleasing || got.Status != terminal {
					t.Fatalf("unproven legacy scope lost its terminal barrier: %+v", got)
				}
				client.listErr = nil
				for i := range client.reservations {
					client.reservations[i].CreatedTS.Time = row.AssignedAt.Add(time.Minute)
				}
			}
			if terminal == assignmentstore.StatusFailed {
				// An outbox entry from the original transition belongs to its
				// consumer, even while the send barrier still occupies the pane.
				const eventID, consumer = "original-failure-event", "watch"
				detected := time.Now().UTC()
				row := store.Assignments[beadID]
				row.PendingCompletionEventID, row.CompletionDetectedAt = eventID, &detected
				if err := store.Save(); err != nil {
					t.Fatal(err)
				}
				if err := c.MaintainAssignments(t.Context()); err != nil || claims != 0 || len(client.releaseIDs) != 0 {
					t.Fatalf("maintenance crossed the unacknowledged event: err=%v releases=%v claims=%d", err, client.releaseIDs, claims)
				}
				if _, claimed, err := store.ClaimPendingCompletionEvent(t.Context(), beadID, eventID, consumer, time.Minute); err != nil || !claimed {
					t.Fatalf("claim original completion event: claimed=%v err=%v", claimed, err)
				}
				if acked, err := store.AcknowledgeCompletionEvent(t.Context(), beadID, eventID, consumer); err != nil || !acked {
					t.Fatalf("acknowledge original completion event: acked=%v err=%v", acked, err)
				}
				before = store.Get(beadID)
			}
			stale, err := assignmentstore.LoadStoreStrict(c.session)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.MaintainAssignments(t.Context()); !errors.Is(err, interrupted) {
				t.Fatalf("expected interrupted claim release, got %v", err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			if checkpoint := store.Get(beadID); checkpoint.TerminalCleanupProject != project || checkpoint.PendingTerminalStatus != terminal ||
				checkpoint.PendingCompletionEventID != "" || checkpoint.ClearState != assignmentstore.ClearStateLeasesReleased {
				t.Fatalf("cleanup lost the original terminal outcome checkpoint: %+v", checkpoint)
			}
			if terminal == assignmentstore.StatusFailed {
				var conflict *assignmentstore.ConcurrentMutationError
				if err := stale.UpdateStatus(beadID, assignmentstore.StatusAssigned); !errors.As(err, &conflict) {
					t.Fatalf("stale retry advanced the terminal generation during cleanup: %v", err)
				}
			}
			other := t.TempDir()
			if err := os.Mkdir(filepath.Join(other, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			originalProject := c.projectKey
			c.projectKey = other
			if err := c.reconcileTerminalAssignments(t.Context(), store); err == nil || claims != 1 || len(client.releaseIDs) != 1 {
				t.Fatalf("another project resumed the checkpoint: err=%v releases=%v claims=%d", err, client.releaseIDs, claims)
			}
			c.projectKey = originalProject
			c.workItemStatusFn = func(context.Context, string) (string, error) {
				t.Fatal("durable terminal cleanup retried tracker lookup")
				return "", nil
			}
			if err := c.MaintainAssignments(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := store.LoadStrict(); err != nil {
				t.Fatal(err)
			}
			after := store.Get(beadID)
			if after.Status != before.Status || !reflect.DeepEqual(after.FailedAt, before.FailedAt) ||
				!reflect.DeepEqual(after.CompletedAt, before.CompletedAt) || after.FailReason != before.FailReason ||
				after.FailureReason != before.FailureReason || after.PendingCompletionEventID != "" ||
				!reflect.DeepEqual(after.CompletionDetectedAt, before.CompletionDetectedAt) || len(store.ListPendingCompletionEvents()) != 0 {
				t.Fatalf("cleanup rewrote or reannounced a terminal outcome: before=%+v after=%+v", before, after)
			}
			if after.DispatchState == assignmentstore.DispatchSending || after.DispatchAttempts != before.DispatchAttempts ||
				after.DispatchReceiptID != before.DispatchReceiptID || !after.TerminalDispatchRetired || after.TerminalCleanupProject != "" || after.ClearState != assignmentstore.ClearStateNone ||
				len(store.ListForTerminalReconciliation()) != 0 || len(after.ReservationIDs) != 0 ||
				!reflect.DeepEqual(client.releaseIDs, [][]int{before.ReservationIDs}) || claims != 2 {
				t.Fatalf("cleanup retained occupancy or repeated external effects: %+v releases=%v claims=%d", after, client.releaseIDs, claims)
			}
			if _, applied, err := store.BeginTerminalReconciliationWithCompletionEventIfCurrent(t.Context(), before, terminal, before.FailReason); err != nil || applied || len(store.ListPendingCompletionEvents()) != 0 {
				t.Fatalf("stale completion detector reannounced this generation: applied=%v err=%v", applied, err)
			}
		})
	}
}

func TestAssignWorkReleasesTerminalLeaseBeforePaneReuse(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-lease-release")
	const beadID = "ntm-terminal-lease"
	store := assignmentstore.NewStore(session)
	store.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Terminal lease", Pane: 1, AgentType: "cod", AgentName: "BlueLake",
		Status: assignmentstore.StatusAssigned, AssignedAt: time.Now().UTC(), IdempotencyKey: "terminal-lease-key",
		ClaimActor:     "BlueLake/terminal-lease-key",
		DispatchTarget: "%93", OccupancyKey: "%93", DispatchState: assignmentstore.DispatchSent,
		DispatchReceiptID: "mail-93", ReservationRequired: true, ReservationState: assignmentstore.ReservationReserved,
		ReservationCompleted: true, ReservationAgent: "BlueLake", ReservationTarget: "%93",
		ReservationRequested: []string{"internal/coordinator/**"}, ReservedPaths: []string{"internal/coordinator/**"}, ReservationIDs: []int{931},
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed terminal lease: %v", err)
	}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 931, AgentName: "BlueLake", PathPattern: "internal/coordinator/**", ProjectID: 9, Exclusive: true,
		Reason: "bead assignment: " + beadID, ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.reservationClient = client
	c.config.AutoAssign = true
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
	claimReleaseCalls := 0
	c.releaseWorkItemClaimFn = func(_ context.Context, projectKey, gotBeadID, actor string) (bool, error) {
		claimReleaseCalls++
		if projectKey != c.projectKey || gotBeadID != beadID || actor != "BlueLake/terminal-lease-key" {
			t.Fatalf("claim release project=%q bead=%q actor=%q", projectKey, gotBeadID, actor)
		}
		return true, nil
	}

	results, err := c.AssignWork(t.Context())
	if err != nil || len(results) != 0 {
		t.Fatalf("AssignWork results=%+v error=%v", results, err)
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{931}) {
		t.Fatalf("release IDs = %v", client.releaseIDs)
	}
	if claimReleaseCalls != 1 {
		t.Fatalf("claim release calls=%d, want 1", claimReleaseCalls)
	}
	reloaded, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload terminal ledger: %v", err)
	}
	terminal := reloaded.Get(beadID)
	if terminal == nil || terminal.Status != assignmentstore.StatusCompleted || terminal.ReservationState != assignmentstore.ReservationReleased ||
		len(terminal.ReservationIDs) != 0 || terminal.ClearState != assignmentstore.ClearStateNone || terminal.DispatchReceiptID != "mail-93" ||
		terminal.PendingCompletionEventID != "" || terminal.CompletionDetectedAt != nil || len(reloaded.ListPendingCompletionEvents()) != 0 {
		t.Fatalf("terminal lease ledger = %+v", terminal)
	}
}

func TestTerminalReconciliationSerializesExternalCleanupAcrossCoordinators(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-cleanup-lock")
	const beadID = "ntm-coordinator-terminal-cleanup-lock"
	seed := assignmentstore.NewStore(session)
	seed.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Concurrent coordinator cleanup", Pane: 1,
		AgentType: "cod", AgentName: "BlueLake", Status: assignmentstore.StatusAssigned,
		AssignedAt: time.Now().UTC(), IdempotencyKey: "coordinator-cleanup-key",
		ClaimActor: "BlueLake/coordinator-cleanup-key", DispatchTarget: "%97", OccupancyKey: "%97",
		DispatchState: assignmentstore.DispatchSent, DispatchReceiptID: "mail-97", ReservationRequired: true,
		ReservationState: assignmentstore.ReservationReserved, ReservationCompleted: true,
		ReservationAgent: "BlueLake", ReservationTarget: "%97",
		ReservationRequested: []string{"internal/coordinator/**"}, ReservedPaths: []string{"internal/coordinator/**"}, ReservationIDs: []int{971},
	}
	if err := seed.Save(); err != nil {
		t.Fatalf("seed terminal cleanup assignment: %v", err)
	}
	stores := make([]*assignmentstore.AssignmentStore, 2)
	for index := range stores {
		var err error
		stores[index], err = assignmentstore.LoadStoreStrict(session)
		if err != nil {
			t.Fatalf("load store %d: %v", index, err)
		}
	}
	releaseStarted := make(chan struct{})
	allowRelease := make(chan struct{})
	client := &fakeCoordinatorReservationClient{
		releaseStarted: releaseStarted,
		allowRelease:   allowRelease,
		reservations: []agentmail.FileReservation{{
			ID: 971, AgentName: "BlueLake", PathPattern: "internal/coordinator/**", ProjectID: 9, Exclusive: true,
			Reason: "bead assignment: " + beadID, ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
		}},
	}
	var claimReleaseCalls atomic.Int32
	coordinators := make([]*SessionCoordinator, len(stores))
	for index := range coordinators {
		coordinator := New(session, t.TempDir(), &agentmail.Client{}, fmt.Sprintf("Coordinator%d", index))
		coordinator.reservationClient = client
		coordinator.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }
		coordinator.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
			claimReleaseCalls.Add(1)
			return true, nil
		}
		coordinators[index] = coordinator
	}

	start := make(chan struct{})
	results := make(chan error, len(stores))
	for index := range stores {
		go func(index int) {
			<-start
			results <- coordinators[index].reconcileTerminalAssignments(t.Context(), stores[index])
		}(index)
	}
	close(start)
	select {
	case <-releaseStarted:
	case <-time.After(5 * time.Second):
		close(allowRelease)
		t.Fatal("coordinator cleanup did not reach external release")
	}
	close(allowRelease)
	for range stores {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent terminal reconciliation: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent terminal reconciliation remained blocked")
		}
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{971}) {
		t.Fatalf("reservation releases=%v, want one exact release", client.releaseIDs)
	}
	if got := claimReleaseCalls.Load(); got != 1 {
		t.Fatalf("claim release calls=%d, want 1", got)
	}
	terminal, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload terminal result: %v", err)
	}
	current := terminal.Get(beadID)
	if current == nil || current.Status != assignmentstore.StatusCompleted || current.ClearState != assignmentstore.ClearStateNone {
		t.Fatalf("terminal cleanup result=%+v", current)
	}
}

func TestAssignWorkRetainsTerminalBarrierUntilLeaseReleaseSucceeds(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-lease-retry")
	const beadID = "ntm-terminal-lease-retry"
	store := assignmentstore.NewStore(session)
	store.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Terminal lease retry", Pane: 1, AgentType: "cod", AgentName: "BlueLake",
		Status: assignmentstore.StatusAssigned, AssignedAt: time.Now().UTC(), IdempotencyKey: "terminal-retry-key",
		DispatchTarget: "%94", OccupancyKey: "%94", DispatchState: assignmentstore.DispatchSent,
		ReservationRequired: true, ReservationState: assignmentstore.ReservationReserved, ReservationCompleted: true,
		ReservationAgent: "BlueLake", ReservationTarget: "%94", ReservationRequested: []string{"internal/coordinator/**"},
		ReservedPaths: []string{"internal/coordinator/**"}, ReservationIDs: []int{941},
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed terminal lease retry: %v", err)
	}
	client := &fakeCoordinatorReservationClient{
		reservations: []agentmail.FileReservation{{ID: 941, AgentName: "BlueLake", PathPattern: "internal/coordinator/**", ProjectID: 9, Exclusive: true, Reason: "bead assignment: " + beadID, ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)}}},
		releaseErr:   errors.New("Agent Mail release unavailable"),
	}
	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.reservationClient = client
	c.config.AutoAssign = true
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }

	if _, err := c.AssignWork(t.Context()); err == nil || !strings.Contains(err.Error(), "remain active after 3 release attempts") {
		t.Fatalf("first terminal reconciliation error = %v", err)
	}
	failed, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload failed release ledger: %v", err)
	}
	barrier := failed.Get(beadID)
	if barrier == nil || barrier.Status != assignmentstore.StatusAssigned || barrier.ClearState != assignmentstore.ClearStateReservationReleasing ||
		barrier.ClearError == "" || !reflect.DeepEqual(barrier.ReservationIDs, []int{941}) {
		t.Fatalf("failed release barrier = %+v", barrier)
	}

	client.releaseErr = nil
	if results, err := c.AssignWork(t.Context()); err != nil || len(results) != 0 {
		t.Fatalf("terminal reconciliation retry results=%+v error=%v", results, err)
	}
	completed, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload completed release ledger: %v", err)
	}
	terminal := completed.Get(beadID)
	if terminal == nil || terminal.Status != assignmentstore.StatusCompleted || terminal.ClearState != assignmentstore.ClearStateNone || len(terminal.ReservationIDs) != 0 {
		t.Fatalf("terminal reconciliation retry ledger = %+v", terminal)
	}
}

func TestAssignWorkResumesPendingTerminalBarrierWithoutTrackerAndReleasesLeaseOnce(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-pending-terminal-resume")
	const beadID = "ntm-pending-terminal-resume"
	store := assignmentstore.NewStore(session)
	store.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Pending terminal", Pane: 1, AgentType: "cod", AgentName: "BlueLake",
		Status: assignmentstore.StatusAssigned, AssignedAt: time.Now().UTC(), IdempotencyKey: "pending-terminal-key",
		ClaimActor: "BlueLake/pending-terminal-key", DispatchTarget: "%96", OccupancyKey: "%96",
		DispatchState: assignmentstore.DispatchSent, DispatchReceiptID: "mail-96", ReservationRequired: true,
		ReservationState: assignmentstore.ReservationReserved, ReservationCompleted: true,
		ReservationRequested: []string{"internal/coordinator/pending.go"}, ReservedPaths: []string{"internal/coordinator/pending.go"}, ReservationIDs: []int{961},
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed pending terminal assignment: %v", err)
	}
	observed := store.Get(beadID)
	if _, applied, err := store.BeginTerminalReconciliationIfCurrent(t.Context(), observed, assignmentstore.StatusCompleted, ""); err != nil || !applied {
		t.Fatalf("begin pending terminal barrier applied=%v error=%v", applied, err)
	}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 961, AgentName: "BlueLake", PathPattern: "internal/coordinator/pending.go", ProjectID: 9, Exclusive: true,
		Reason: "bead assignment: " + beadID, ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.config.AutoAssign = true
	c.reservationClient = client
	statusLookups := 0
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		statusLookups++
		return "", errors.New("pending terminal barrier must not re-read tracker status")
	}
	claimCalls := 0
	c.releaseWorkItemClaimFn = func(context.Context, string, string, string) (bool, error) {
		claimCalls++
		if claimCalls == 1 {
			return false, errors.New("injected claim release interruption")
		}
		return true, nil
	}

	if _, err := c.AssignWork(t.Context()); err == nil || !strings.Contains(err.Error(), "injected claim release interruption") {
		t.Fatalf("first pending terminal reconciliation error=%v", err)
	}
	interrupted, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload interrupted terminal barrier: %v", err)
	}
	checkpoint := interrupted.Get(beadID)
	if checkpoint == nil || checkpoint.Status != assignmentstore.StatusAssigned || checkpoint.ClearState != assignmentstore.ClearStateLeasesReleased ||
		checkpoint.PendingTerminalStatus != assignmentstore.StatusCompleted || checkpoint.TerminalClaimReleased || len(checkpoint.ReservationIDs) != 0 {
		t.Fatalf("interrupted terminal checkpoint=%+v", checkpoint)
	}
	if len(client.releaseIDs) != 1 || statusLookups != 0 {
		t.Fatalf("first resume release calls=%v status lookups=%d", client.releaseIDs, statusLookups)
	}

	if results, err := c.AssignWork(t.Context()); err != nil || len(results) != 0 {
		t.Fatalf("second pending terminal reconciliation results=%+v error=%v", results, err)
	}
	if len(client.releaseIDs) != 1 || claimCalls != 2 || statusLookups != 0 {
		t.Fatalf("resumed side effects releases=%v claim=%d status lookups=%d", client.releaseIDs, claimCalls, statusLookups)
	}
	terminal, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload terminal assignment: %v", err)
	}
	completed := terminal.Get(beadID)
	if completed == nil || completed.Status != assignmentstore.StatusCompleted || completed.CompletedAt == nil ||
		completed.ClearState != assignmentstore.ClearStateNone || completed.PendingTerminalStatus != "" || len(completed.ReservationIDs) != 0 {
		t.Fatalf("resumed terminal assignment=%+v", completed)
	}
}

func TestAssignWorkReconcilesAndReleasesUnknownTerminalLease(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "coordinator-terminal-unknown-lease")
	const beadID = "ntm-terminal-unknown-lease"
	store := assignmentstore.NewStore(session)
	store.Assignments[beadID] = &assignmentstore.Assignment{
		BeadID: beadID, BeadTitle: "Unknown lease", Pane: 1, AgentType: "cod", AgentName: "BlueLake",
		Status: assignmentstore.StatusAssigned, AssignedAt: time.Now().UTC(), IdempotencyKey: "unknown-lease-key",
		DispatchTarget: "%95", OccupancyKey: "%95", DispatchState: assignmentstore.DispatchSent,
		ReservationRequired: true, ReservationState: assignmentstore.ReservationUnknown, ReservationAttempts: 1,
		ReservationAgent: "BlueLake", ReservationTarget: "%95",
		ReservationInputPaths: []string{"internal/coordinator/a.go", "internal/coordinator/b.go"},
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed unknown terminal lease: %v", err)
	}
	client := &fakeCoordinatorReservationClient{reservations: []agentmail.FileReservation{{
		ID: 951, AgentName: "BlueLake", PathPattern: "internal/coordinator/a.go", ProjectID: 9, Exclusive: true,
		Reason: "bead assignment: " + beadID, ExpiresTS: agentmail.FlexTime{Time: time.Now().UTC().Add(time.Hour)},
	}}}
	c := New(session, t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	c.reservationClient = client
	c.config.AutoAssign = true
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "closed", nil }

	if results, err := c.AssignWork(t.Context()); err != nil || len(results) != 0 {
		t.Fatalf("unknown terminal reconciliation results=%+v error=%v", results, err)
	}
	if len(client.releaseIDs) != 1 || !reflect.DeepEqual(client.releaseIDs[0], []int{951}) {
		t.Fatalf("unknown lease release IDs = %v", client.releaseIDs)
	}
	terminal, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		t.Fatalf("reload unknown terminal lease: %v", err)
	}
	if got := terminal.Get(beadID); got == nil || got.Status != assignmentstore.StatusCompleted || got.ReservationState != assignmentstore.ReservationReleased {
		t.Fatalf("unknown terminal reconciliation ledger = %+v", got)
	}
}

func TestFilterOccupiedAgentsUsesCanonicalPaneIDsAndRejectsLegacyRows(t *testing.T) {
	agents := []*AgentState{
		{PaneID: "%1", PaneIndex: 1},
		{PaneID: "%2", PaneIndex: 1},
		{PaneID: "%3", PaneIndex: 3},
	}
	got, err := filterOccupiedAgents(agents, []*assignmentstore.Assignment{{BeadID: "canonical", Pane: 1, OccupancyKey: "%1"}})
	if err != nil {
		t.Fatalf("canonical occupancy: %v", err)
	}
	if len(got) != 2 || got[0].PaneID != "%2" || got[1].PaneID != "%3" {
		t.Fatalf("eligible agents = %+v", got)
	}

	for name, legacy := range map[string]*assignmentstore.Assignment{
		"bare local index":    {BeadID: "legacy-index", Pane: 1},
		"window pane address": {BeadID: "legacy-window", Pane: 1, DispatchTarget: "1.1"},
		"invalid occupancy":   {BeadID: "legacy-occupancy", Pane: 1, OccupancyKey: "1.1"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := filterOccupiedAgents(agents, []*assignmentstore.Assignment{legacy})
			if !errors.Is(err, assignmentstore.ErrPaneIdentityMigrationRequired) || got != nil {
				t.Fatalf("noncanonical active row result=%+v error=%v, want typed migration error", got, err)
			}
		})
	}
}

func TestFilterActionableRecommendationsUsesAuthoritativeStatusWithoutMutatingCache(t *testing.T) {
	c := New("recommendation-filter", t.TempDir(), nil, "CoordinatorAgent")
	statuses := map[string]string{
		"ntm-open":        "open",
		"ntm-closed":      "closed",
		"ntm-tombstone":   "tombstone",
		"ntm-in-progress": "in_progress",
		"ntm-blocked":     "blocked",
	}
	lookups := make(map[string]int)
	c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
		lookups[beadID]++
		return statuses[beadID], nil
	}
	source := []bv.TriageRecommendation{
		{ID: "ntm-open", Title: "Open", Type: "task"},
		{ID: "ntm-active", Title: "Already active", Type: "task"},
		{ID: "ntm-closed", Title: "Closed", Type: "task"},
		{ID: "ntm-tombstone", Title: "Tombstoned", Type: "task"},
		{ID: "ntm-in-progress", Title: "Externally claimed", Type: "task"},
		{ID: "ntm-blocked", Title: "Blocked", Type: "task"},
	}
	original := append([]bv.TriageRecommendation(nil), source...)
	filtered, terminal, err := c.filterActionableRecommendations(t.Context(), source, map[string]struct{}{"ntm-active": {}})
	if err != nil {
		t.Fatalf("filterActionableRecommendations() error = %v", err)
	}
	if !terminal || len(filtered) != 1 || filtered[0].ID != "ntm-open" {
		t.Fatalf("filtered=%+v terminal=%v", filtered, terminal)
	}
	if lookups["ntm-active"] != 0 {
		t.Fatalf("active recommendation status was redundantly queried %d times", lookups["ntm-active"])
	}
	if !reflect.DeepEqual(source, original) {
		t.Fatalf("cached recommendation source mutated: got=%+v want=%+v", source, original)
	}
	filtered[0].Title = "mutated result"
	if source[0].Title != "Open" {
		t.Fatalf("filtered result aliases cached source: %+v", source[0])
	}
}

func TestFilterActionableRecommendationsFailsClosedOnStatusError(t *testing.T) {
	c := New("recommendation-filter-error", t.TempDir(), nil, "CoordinatorAgent")
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		return "", errors.New("tracker unavailable")
	}
	filtered, terminal, err := c.filterActionableRecommendations(t.Context(), []bv.TriageRecommendation{{ID: "ntm-unknown"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "read recommendation ntm-unknown status") || filtered != nil || terminal {
		t.Fatalf("filtered=%+v terminal=%v error=%v", filtered, terminal, err)
	}
}

func TestFilterActionableRecommendationsSkipsDependencyAndOperatorGates(t *testing.T) {
	t.Parallel()
	c := New("recommendation-semantic-gates", t.TempDir(), nil, "CoordinatorAgent")
	lookups := make(map[string]int)
	c.workItemStatusFn = func(_ context.Context, beadID string) (string, error) {
		lookups[beadID]++
		if beadID == "ntm-blocked" {
			return "blocked", nil
		}
		return "open", nil
	}
	source := []bv.TriageRecommendation{
		{ID: "ntm-ready", Type: "task", Status: "open"},
		{ID: "ntm-dependency", Type: "task", Status: "open", BlockedBy: []string{"ntm-prerequisite"}},
		{ID: "ntm-operator", Type: "task", Status: "open", Labels: []string{"Backend", "Operator-Gated"}},
		{ID: "ntm-blocked", Type: "task", Status: "blocked"},
	}
	filtered, terminal, err := c.filterActionableRecommendations(t.Context(), source, nil)
	if err != nil || terminal || len(filtered) != 1 || filtered[0].ID != "ntm-ready" {
		t.Fatalf("filtered=%+v terminal=%v error=%v", filtered, terminal, err)
	}
	if lookups["ntm-ready"] != 1 || lookups["ntm-dependency"] != 1 || lookups["ntm-operator"] != 1 || lookups["ntm-blocked"] != 1 {
		t.Fatalf("status lookups=%v, want one authoritative lookup per recommendation", lookups)
	}
}

// TestFilterActionableRecommendationsSkipsParentsWithOpenChildren covers
// ntm#414 for `ntm coordinator run`: a task whose children are still open is a
// grouping node like an epic; the children are dispatched instead. Once its
// children are all closed it is ordinary work again.
func TestFilterActionableRecommendationsSkipsParentsWithOpenChildren(t *testing.T) {
	t.Parallel()
	c := New("recommendation-parent-gate", t.TempDir(), nil, "CoordinatorAgent")
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		details := &bv.BeadAssignmentDetails{ID: beadID, Title: beadID, IssueType: "task", Status: "open"}
		if beadID == "ntm-parent" {
			details.OpenChildren = []string{"ntm-parent.1"}
		}
		return details, nil
	}
	source := []bv.TriageRecommendation{
		{ID: "ntm-parent", Type: "task", Status: "open"},
		{ID: "ntm-parent.1", Type: "task", Status: "open"},
		{ID: "ntm-finished-parent", Type: "task", Status: "open"},
	}
	filtered, terminal, err := c.filterActionableRecommendations(t.Context(), source, nil)
	if err != nil || terminal {
		t.Fatalf("filter: terminal=%v err=%v", terminal, err)
	}
	var ids []string
	for _, recommendation := range filtered {
		ids = append(ids, recommendation.ID)
	}
	if want := []string{"ntm-parent.1", "ntm-finished-parent"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("filtered = %v, want %v", ids, want)
	}
}

func TestRecommendationPassesSemanticGatesUsesCanonicalOperatorLabels(t *testing.T) {
	t.Parallel()

	for _, label := range bv.OperatorGatedLabels() {
		label := label
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			if recommendationPassesSemanticGates(bv.TriageRecommendation{
				ID: "ntm-operator", Status: "open", Labels: []string{"  " + strings.ToUpper(label) + "  "},
			}) {
				t.Fatalf("operator label %q passed coordinator semantic gates", label)
			}
		})
	}
}

// Containers (epics) are grouping nodes, never implementation work. The CLI
// classifier has always excluded them; the coordinator's gate did not, so
// `ntm coordinator run` claimed, reserved, and mailed open epics into worker
// panes that `ntm assign` refuses to dispatch.
func TestRecommendationPassesSemanticGatesExcludesContainerTypes(t *testing.T) {
	t.Parallel()

	for _, issueType := range []string{"epic", "EPIC", "  Epic  "} {
		issueType := issueType
		t.Run(issueType, func(t *testing.T) {
			t.Parallel()
			if recommendationPassesSemanticGates(bv.TriageRecommendation{
				ID: "ntm-container", Type: issueType, Status: "open",
			}) {
				t.Fatalf("container issue type %q passed coordinator semantic gates", issueType)
			}
		})
	}

	if !recommendationPassesSemanticGates(bv.TriageRecommendation{
		ID: "ntm-work", Type: "task", Status: "open",
	}) {
		t.Fatal("ordinary task was rejected by coordinator semantic gates")
	}
}

// Type evidence is part of the authorization boundary: without it the
// container gate cannot prove an item is implementation work, so the
// authoritative filter must stop rather than dispatch it.
func TestFilterActionableRecommendationsRefusesUnverifiedIssueType(t *testing.T) {
	t.Parallel()
	c := New("recommendation-unverified-type", t.TempDir(), nil, "CoordinatorAgent")
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "No type anywhere", Status: "open"}, nil
	}

	filtered, terminal, err := c.filterActionableRecommendations(t.Context(),
		[]bv.TriageRecommendation{{ID: "ntm-untyped", Status: "open"}}, nil)
	if err == nil {
		t.Fatalf("filtered=%+v terminal=%v, want an error for an unverifiable issue type", filtered, terminal)
	}
	if !strings.Contains(err.Error(), "no verified issue type") {
		t.Fatalf("error = %v, want it to name the missing type evidence", err)
	}
}

// A live read that omits the type must not erase evidence the plan proved.
func TestFilterActionableRecommendationsKeepsPlannedTypeWhenLiveReadOmitsIt(t *testing.T) {
	t.Parallel()
	c := New("recommendation-planned-type", t.TempDir(), nil, "CoordinatorAgent")
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Live row without a type", Status: "open"}, nil
	}

	filtered, _, err := c.filterActionableRecommendations(t.Context(),
		[]bv.TriageRecommendation{{ID: "ntm-planned", Type: "task", Status: "open"}}, nil)
	if err != nil || len(filtered) != 1 || filtered[0].Type != "task" {
		t.Fatalf("filtered=%+v error=%v, want the planned type preserved", filtered, err)
	}

	// The same path must still reject a planned container.
	filtered, _, err = c.filterActionableRecommendations(t.Context(),
		[]bv.TriageRecommendation{{ID: "ntm-planned-epic", Type: "epic", Status: "open"}}, nil)
	if err != nil || len(filtered) != 0 {
		t.Fatalf("filtered=%+v error=%v, want the planned epic excluded", filtered, err)
	}
}

func TestFilterActionableRecommendationsUsesLiveDependencyAndLabelTruth(t *testing.T) {
	t.Parallel()
	c := New("recommendation-live-gates", t.TempDir(), nil, "CoordinatorAgent")
	details := map[string]*bv.BeadAssignmentDetails{
		"ntm-ready":      {ID: "ntm-ready", Title: "Current ready", IssueType: "task", Status: "open"},
		"ntm-dependency": {ID: "ntm-dependency", Title: "Now blocked", IssueType: "task", Status: "open", BlockedBy: []string{"ntm-prerequisite"}},
		"ntm-operator":   {ID: "ntm-operator", Title: "Needs human", IssueType: "task", Status: "open", Labels: []string{"operator-gated"}},
	}
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		copy := *details[beadID]
		copy.Labels = append([]string(nil), copy.Labels...)
		copy.BlockedBy = append([]string(nil), copy.BlockedBy...)
		return &copy, nil
	}
	staleReady := []bv.TriageRecommendation{
		{ID: "ntm-ready", Title: "Stale title", Type: "task", Status: "open"},
		{ID: "ntm-dependency", Title: "Stale ready", Type: "task", Status: "open"},
		{ID: "ntm-operator", Title: "Stale ready", Type: "task", Status: "open"},
	}
	filtered, terminal, err := c.filterActionableRecommendations(t.Context(), staleReady, nil)
	if err != nil || terminal || len(filtered) != 1 || filtered[0].ID != "ntm-ready" || filtered[0].Title != "Current ready" {
		t.Fatalf("filtered=%+v terminal=%v error=%v", filtered, terminal, err)
	}
}

func TestAssignWorkDoesNotMutateSharedActionableRecommendations(t *testing.T) {
	t.Parallel()
	shared := []bv.TriageRecommendation{{
		ID: "ntm-cached", Title: "Cached recommendation", Type: "task", Status: "open", Priority: 1, Score: 1,
	}}
	original := append([]bv.TriageRecommendation(nil), shared...)

	for i, prefix := range []string{"coordinator-cache-first", "coordinator-cache-second"} {
		c := New(testSessionName(t, prefix), t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
		addEligibleCoordinatorAgent(c, fmt.Sprintf("%%%d", i+1), fmt.Sprintf("BlueLake%d", i+1))
		c.workItemStatusFn = func(context.Context, string) (string, error) { return "open", nil }
		c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: shared[0].ID, Title: shared[0].Title, IssueType: "task", Status: "open", Priority: 1}, nil
		}
		c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) { return shared, nil }
		c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory(fmt.Sprintf("mail-cache-%d", i+1))

		results, err := c.AssignWork(t.Context())
		if err != nil || len(results) != 1 || !results[0].Success {
			t.Fatalf("AssignWork cycle %d results=%+v error=%v", i+1, results, err)
		}
		if !reflect.DeepEqual(shared, original) {
			t.Fatalf("shared actionable recommendations mutated after cycle %d: got=%+v want=%+v", i+1, shared, original)
		}
	}
}

func TestAssignWorkConcurrentCyclesDoNotRaceOnSharedActionableRecommendations(t *testing.T) {
	t.Parallel()
	shared := []bv.TriageRecommendation{{
		ID: "ntm-concurrent-cache", Title: "Shared concurrent recommendation", Type: "task", Status: "open", Priority: 1, Score: 1,
	}}
	original := append([]bv.TriageRecommendation(nil), shared...)

	const workers = 8
	type outcome struct {
		results []AssignmentResult
		err     error
	}
	outcomes := make(chan outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		c := New(testSessionName(t, fmt.Sprintf("coordinator-cache-concurrent-%d", i)), t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
		addEligibleCoordinatorAgent(c, fmt.Sprintf("%%%d", i+20), fmt.Sprintf("BlueLake%d", i+20))
		c.workItemStatusFn = func(context.Context, string) (string, error) { return "open", nil }
		c.workItemDetailsFn = func(context.Context, string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: shared[0].ID, Title: shared[0].Title, IssueType: "task", Status: "open", Priority: 1}, nil
		}
		c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) { return shared, nil }
		c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory(fmt.Sprintf("mail-concurrent-%d", i))

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results, err := c.AssignWork(t.Context())
			outcomes <- outcome{results: results, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(outcomes)

	cycle := 0
	for got := range outcomes {
		cycle++
		if got.err != nil || len(got.results) != 1 || !got.results[0].Success {
			t.Fatalf("concurrent AssignWork cycle %d results=%+v error=%v", cycle, got.results, got.err)
		}
	}
	if !reflect.DeepEqual(shared, original) {
		t.Fatalf("shared actionable recommendations mutated by concurrent cycles: got=%+v want=%+v", shared, original)
	}
}

// TestAssignWorkSelectsByScoreNotFirstFit proves the bd-v394r wire: AssignWork
// plans through ScoreAndSelectAssignments, so agent/task affinity decides the
// pairing. The simple chore is listed FIRST — first-fit matching would hand it
// to whichever agent iterated first — yet the Claude agent must end up on the
// complex feature (+0.15 cc affinity) and the Codex agent on the chore (+0.15
// cod affinity), regardless of map iteration order.
func TestAssignWorkSelectsByScoreNotFirstFit(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "coordinator-score-based"), t.TempDir(), &agentmail.Client{}, "CoordinatorAgent")
	addEligibleCoordinatorAgent(c, "%1", "BlueLakeClaude")
	c.agents["%1"].AgentType = "cc"
	addEligibleCoordinatorAgent(c, "%2", "BlueLakeCodex")
	c.agents["%2"].PaneIndex = 2

	c.workItemStatusFn = func(context.Context, string) (string, error) { return "open", nil }
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		if beadID == "ntm-chore" {
			return &bv.BeadAssignmentDetails{ID: beadID, Title: "Tidy workspace", IssueType: "chore", Status: "open", Priority: 2}, nil
		}
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Ship new engine", IssueType: "feature", Status: "open", Priority: 2}, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{
			{ID: "ntm-chore", Title: "Tidy workspace", Type: "chore", Status: "open", Priority: 2, Score: 0.5},
			{ID: "ntm-feature", Title: "Ship new engine", Type: "feature", Status: "open", Priority: 2, Score: 0.5},
		}, nil
	}
	c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory("mail-score-based")

	results, err := c.AssignWork(t.Context())
	if err != nil {
		t.Fatalf("AssignWork error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 assignments, got %d: %+v", len(results), results)
	}
	beadByPane := make(map[string]string)
	for _, result := range results {
		if !result.Success || result.Assignment == nil {
			t.Fatalf("expected successful assignment, got %+v", result)
		}
		beadByPane[result.Assignment.AgentPaneID] = result.Assignment.BeadID
	}
	if beadByPane["%1"] != "ntm-feature" {
		t.Errorf("expected cc agent %%1 to receive ntm-feature (complex-task affinity), got %q", beadByPane["%1"])
	}
	if beadByPane["%2"] != "ntm-chore" {
		t.Errorf("expected cod agent %%2 to receive ntm-chore (simple-task affinity), got %q", beadByPane["%2"])
	}
}

func successfulCoordinatorAtomicFactory(deliveryID string) func(*assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
	return func(store *assignmentstore.AssignmentStore) *assignmentstore.AtomicCoordinator {
		claim := assignmentstore.ClaimFunc(func(_ context.Context, beadID, actor string) (assignmentstore.ClaimReceipt, error) {
			return assignmentstore.ClaimReceipt{BeadID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
		})
		reserve := assignmentstore.ReservationFunc(func(_ context.Context, request assignmentstore.ReservationRequest) (assignmentstore.LeaseReceipt, error) {
			return assignmentstore.LeaseReceipt{AgentName: request.AgentName, Target: request.Target}, nil
		})
		dispatch := assignmentstore.DispatchFunc(func(context.Context, assignmentstore.DispatchRequest) (assignmentstore.DispatchReceipt, error) {
			return assignmentstore.DispatchReceipt{DeliveryID: deliveryID}, nil
		})
		preflight := assignmentstore.PromptPreflightFunc(func(_ context.Context, request assignmentstore.DispatchRequest) (assignmentstore.PromptPreflightResult, error) {
			return assignmentstore.PromptPreflightResult{DispatchPrompt: request.Prompt, DurablePrompt: request.Prompt}, nil
		})
		return assignmentstore.NewAtomicCoordinator(store, claim, reserve, dispatch, preflight)
	}
}

func TestValidatedAgentMailDeliveryIDRequiresOneConcreteReceipt(t *testing.T) {
	tests := []struct {
		name string
		sent *agentmail.SendResult
		want string
	}{
		{name: "nil result"},
		{name: "zero deliveries", sent: &agentmail.SendResult{}},
		{name: "multiple deliveries", sent: &agentmail.SendResult{Count: 2, Deliveries: []agentmail.MessageDelivery{{Payload: &agentmail.Message{ID: 1}}, {Payload: &agentmail.Message{ID: 2}}}}},
		{name: "nil payload", sent: &agentmail.SendResult{Count: 1, Deliveries: []agentmail.MessageDelivery{{}}}},
		{name: "zero message id", sent: &agentmail.SendResult{Count: 1, Deliveries: []agentmail.MessageDelivery{{Payload: &agentmail.Message{}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := validatedAgentMailDeliveryID(tt.sent, "/project", 9, "Coordinator", "BlueFox", "Work Assignment: ntm-1", "body"); err == nil || got != "" {
				t.Fatalf("validatedAgentMailDeliveryID() = %q, %v; want empty error result", got, err)
			}
		})
	}

	got, err := validatedAgentMailDeliveryID(validCoordinatorSendResult(), "/project", 9, "Coordinator", "BlueFox", "Work Assignment: ntm-1", "body")
	if err != nil || got != "73" {
		t.Fatalf("valid receipt = %q, %v; want 73", got, err)
	}
}

func TestValidatedAgentMailDeliveryIDRejectsProjectAndRecipientMismatch(t *testing.T) {
	base := validCoordinatorSendResult()
	if _, err := validatedAgentMailDeliveryID(base, "/other", 9, "Coordinator", "BlueFox", "Work Assignment: ntm-1", "body"); err == nil || !strings.Contains(err.Error(), "project") {
		t.Fatalf("project mismatch error = %v", err)
	}
	if _, err := validatedAgentMailDeliveryID(base, "/project", 9, "Coordinator", "RedSeal", "Work Assignment: ntm-1", "body"); err == nil || !strings.Contains(err.Error(), "recipients") {
		t.Fatalf("recipient mismatch error = %v", err)
	}
}

func TestValidatedAgentMailDeliveryIDRejectsPayloadMismatch(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*agentmail.Message)
	}{
		{name: "project id", mutate: func(message *agentmail.Message) { message.ProjectID = 10 }},
		{name: "sender", mutate: func(message *agentmail.Message) { message.From = "OtherSender" }},
		{name: "subject", mutate: func(message *agentmail.Message) { message.Subject = "stale subject" }},
		{name: "body", mutate: func(message *agentmail.Message) { message.BodyMD = "stale body" }},
		{name: "importance", mutate: func(message *agentmail.Message) { message.Importance = "low" }},
		{name: "ack", mutate: func(message *agentmail.Message) { message.AckRequired = false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			result := validCoordinatorSendResult()
			test.mutate(result.Deliveries[0].Payload)
			if got, err := validatedAgentMailDeliveryID(result, "/project", 9, "Coordinator", "BlueFox", "Work Assignment: ntm-1", "body"); err == nil || got != "" {
				t.Fatalf("mismatch result=%q error=%v", got, err)
			}
		})
	}
}

func validCoordinatorSendResult() *agentmail.SendResult {
	return &agentmail.SendResult{
		Count: 1,
		Deliveries: []agentmail.MessageDelivery{{
			Project: "/project",
			Payload: &agentmail.Message{
				ID: 73, ProjectID: 9, From: "Coordinator", To: []string{"BlueFox"},
				Subject: "Work Assignment: ntm-1", BodyMD: "body", Importance: "normal", AckRequired: true,
			},
		}},
	}
}

func TestScoreAndSelectAssignmentsPropagatesPaneAndReservationPaths(t *testing.T) {
	agent := &AgentState{PaneID: "%9", PaneIndex: 4, AgentType: "cod", AgentMailName: "BlueFox"}
	recommendations := []bv.TriageRecommendation{{
		ID: "ntm-files", Title: "Update internal/coordinator/assign.go", Status: "open", Score: 0.8,
		Reasons: []string{"also cover internal/coordinator/assign_test.go"},
	}}
	selected := ScoreAndSelectAssignments([]*AgentState{agent}, recommendations, DefaultScoreConfig(), nil)
	if len(selected) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(selected))
	}
	assignment := selected[0].Assignment
	if assignment == nil || assignment.AgentPaneID != "%9" || assignment.AgentPaneIndex != 4 {
		t.Fatalf("assignment pane identity = %+v", assignment)
	}
	want := map[string]bool{"internal/coordinator/assign.go": true, "internal/coordinator/assign_test.go": true}
	for _, path := range assignment.FilesToReserve {
		delete(want, path)
	}
	if len(want) != 0 {
		t.Fatalf("reservation paths = %v, missing %v", assignment.FilesToReserve, want)
	}
}

func TestFormatAssignmentMessage(t *testing.T) {
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	assignment := &WorkAssignment{
		BeadID:    "ntm-1234",
		BeadTitle: "Implement feature X",
		Priority:  1,
		Score:     0.85,
	}

	rec := &bv.TriageRecommendation{
		ID:          "ntm-1234",
		Title:       "Implement feature X",
		Reasons:     []string{"High impact", "Unblocks others"},
		UnblocksIDs: []string{"ntm-2000", "ntm-2001"},
	}

	body := c.formatAssignmentMessage(assignment, rec)

	if body == "" {
		t.Error("expected non-empty message body")
	}
	if !strings.Contains(body, "# Work Assignment") {
		t.Error("expected markdown header in message")
	}
	if !strings.Contains(body, "ntm-1234") {
		t.Error("expected bead ID in message")
	}
	if !strings.Contains(body, "High impact") {
		t.Error("expected reasons in message")
	}
	if !strings.Contains(body, "br show") {
		t.Error("expected br show instruction in message")
	}
}

func TestFormatAssignmentMessageSaysClaimAlreadyOwned(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	work := &WorkAssignment{BeadID: "ntm-1234", BeadTitle: "Implement feature X"}
	rec := &bv.TriageRecommendation{ID: work.BeadID, Title: work.BeadTitle}

	body := c.formatAssignmentMessage(work, rec, "BlueLake/ntm-deadbeef")
	if !strings.Contains(body, "already claimed this bead atomically") {
		t.Fatalf("missing atomic claim handoff: %s", body)
	}
	if strings.Contains(body, "br update") {
		t.Fatalf("message tells recipient to re-claim owned work: %s", body)
	}
}

func TestDefaultScoreConfig(t *testing.T) {
	config := DefaultScoreConfig()

	if !config.PreferCriticalPath {
		t.Error("expected PreferCriticalPath to be true by default")
	}
	if !config.PenalizeFileOverlap {
		t.Error("expected PenalizeFileOverlap to be true by default")
	}
	if !config.UseAgentProfiles {
		t.Error("expected UseAgentProfiles to be true by default")
	}
	if !config.BudgetAware {
		t.Error("expected BudgetAware to be true by default")
	}
	if config.ContextThreshold != 80 {
		t.Errorf("expected ContextThreshold 80, got %f", config.ContextThreshold)
	}
}

func TestEstimateTaskComplexity(t *testing.T) {
	tests := []struct {
		name     string
		rec      *bv.TriageRecommendation
		expected float64
		minExp   float64
		maxExp   float64
	}{
		{
			name:   "epic is complex",
			rec:    &bv.TriageRecommendation{Type: "epic", Priority: 2},
			minExp: 0.7,
			maxExp: 1.0,
		},
		{
			name:   "chore is simple",
			rec:    &bv.TriageRecommendation{Type: "chore", Priority: 2},
			minExp: 0.0,
			maxExp: 0.4,
		},
		{
			name:   "feature is moderately complex",
			rec:    &bv.TriageRecommendation{Type: "feature", Priority: 2},
			minExp: 0.6,
			maxExp: 0.8,
		},
		{
			name:   "epic with many unblocks is very complex",
			rec:    &bv.TriageRecommendation{Type: "epic", Priority: 2, UnblocksIDs: []string{"a", "b", "c", "d", "e"}},
			minExp: 0.9,
			maxExp: 1.0,
		},
		{
			name:   "critical bug is simpler",
			rec:    &bv.TriageRecommendation{Type: "bug", Priority: 0},
			minExp: 0.3,
			maxExp: 0.5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			complexity := estimateTaskComplexity(tt.rec)
			if complexity < tt.minExp || complexity > tt.maxExp {
				t.Errorf("expected complexity in [%f, %f], got %f", tt.minExp, tt.maxExp, complexity)
			}
		})
	}
}

func TestComputeAgentTypeBonus(t *testing.T) {
	tests := []struct {
		name      string
		agentType string
		rec       *bv.TriageRecommendation
		wantSign  string // "positive", "negative", "zero"
	}{
		{
			name:      "claude on epic gets bonus",
			agentType: "cc",
			rec:       &bv.TriageRecommendation{Type: "epic", Priority: 2},
			wantSign:  "positive",
		},
		{
			name:      "claude on chore gets penalty",
			agentType: "claude",
			rec:       &bv.TriageRecommendation{Type: "chore", Priority: 2},
			wantSign:  "negative",
		},
		{
			name:      "claude alias on epic gets bonus",
			agentType: "claude_code",
			rec:       &bv.TriageRecommendation{Type: "epic", Priority: 2},
			wantSign:  "positive",
		},
		{
			name:      "codex on chore gets bonus",
			agentType: "cod",
			rec:       &bv.TriageRecommendation{Type: "chore", Priority: 2},
			wantSign:  "positive",
		},
		{
			name:      "codex on epic gets penalty",
			agentType: "codex",
			rec:       &bv.TriageRecommendation{Type: "epic", Priority: 2},
			wantSign:  "negative",
		},
		{
			name:      "codex alias on chore gets bonus",
			agentType: "openai-codex",
			rec:       &bv.TriageRecommendation{Type: "chore", Priority: 2},
			wantSign:  "positive",
		},
		{
			name:      "gemini on medium task neutral or small bonus",
			agentType: "gmi",
			rec:       &bv.TriageRecommendation{Type: "task", Priority: 2},
			wantSign:  "zero", // task is medium complexity
		},
		{
			name:      "gemini alias on medium task neutral or small bonus",
			agentType: "google-gemini",
			rec:       &bv.TriageRecommendation{Type: "task", Priority: 2},
			wantSign:  "zero",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bonus := computeAgentTypeBonus(tt.agentType, tt.rec)
			switch tt.wantSign {
			case "positive":
				if bonus <= 0 {
					t.Errorf("expected positive bonus, got %f", bonus)
				}
			case "negative":
				if bonus >= 0 {
					t.Errorf("expected negative bonus, got %f", bonus)
				}
			case "zero":
				if bonus < -0.05 || bonus > 0.1 {
					t.Errorf("expected near-zero bonus, got %f", bonus)
				}
			}
		})
	}
}

func TestComputeContextPenalty(t *testing.T) {
	tests := []struct {
		name         string
		contextUsage float64
		threshold    float64
		wantZero     bool
	}{
		{"below threshold", 50, 80, true},
		{"at threshold", 80, 80, true},
		{"above threshold", 90, 80, false},
		{"way above threshold", 95, 80, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			penalty := computeContextPenalty(tt.contextUsage, tt.threshold)
			if tt.wantZero && penalty != 0 {
				t.Errorf("expected zero penalty, got %f", penalty)
			}
			if !tt.wantZero && penalty <= 0 {
				t.Errorf("expected positive penalty, got %f", penalty)
			}
		})
	}

	// Verify penalty values are reasonable (normalized to 0-1 scale)
	t.Run("penalty values are reasonable", func(t *testing.T) {
		// 10% over threshold (90% usage, 80% threshold)
		penalty10 := computeContextPenalty(90, 80)
		if penalty10 < 0.04 || penalty10 > 0.06 {
			t.Errorf("10%% over threshold should give ~0.05 penalty, got %f", penalty10)
		}

		// 20% over threshold (100% usage, 80% threshold)
		penalty20 := computeContextPenalty(100, 80)
		if penalty20 < 0.09 || penalty20 > 0.11 {
			t.Errorf("20%% over threshold should give ~0.10 penalty, got %f", penalty20)
		}
	})
}

func TestComputeFileOverlapPenalty(t *testing.T) {
	tests := []struct {
		name         string
		agent        *AgentState
		reservations map[string][]string
		wantZero     bool
	}{
		{
			name:         "no reservations",
			agent:        &AgentState{PaneID: "%0"},
			reservations: nil,
			wantZero:     true,
		},
		{
			name:         "agent with reservations",
			agent:        &AgentState{PaneID: "%0", Reservations: []string{"a.go", "b.go", "c.go"}},
			reservations: nil,
			wantZero:     false,
		},
		{
			name:         "reservations in map",
			agent:        &AgentState{PaneID: "%0"},
			reservations: map[string][]string{"%0": {"x.go"}},
			wantZero:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			penalty := computeFileOverlapPenalty(tt.agent, tt.reservations)
			if tt.wantZero && penalty != 0 {
				t.Errorf("expected zero penalty, got %f", penalty)
			}
			if !tt.wantZero && penalty <= 0 {
				t.Errorf("expected positive penalty, got %f", penalty)
			}
		})
	}
}

func TestScoreAndSelectAssignmentsWithAgentReservations(t *testing.T) {
	// Test that agent.Reservations are used when existingReservations map is nil
	agents := []*AgentState{
		{PaneID: "%1", AgentType: "cc", ContextUsage: 30, Status: robot.StateWaiting},
		{PaneID: "%2", AgentType: "cc", ContextUsage: 30, Status: robot.StateWaiting, Reservations: []string{"a.go", "b.go", "c.go"}},
	}

	recommendations := []bv.TriageRecommendation{
		{ID: "ntm-001", Title: "Task", Type: "task", Status: "open", Priority: 2, Score: 0.5},
	}

	config := DefaultScoreConfig()
	results := ScoreAndSelectAssignments(agents, recommendations, config, nil) // nil reservations map

	if len(results) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(results))
	}

	// Agent %1 should get the task because %2 has reservations (penalty)
	if results[0].Agent.PaneID != "%1" {
		t.Errorf("expected agent %%1 (no reservations) to get task, got %s", results[0].Agent.PaneID)
	}

	// Verify the penalty was applied to agent %2
	// Score for %1: 0.5 base (no penalty)
	// Score for %2: 0.5 - 0.05 = 0.45 (with reservation penalty for 3 files)
	if results[0].ScoreBreakdown.FileOverlapPenalty != 0 {
		t.Errorf("expected no file overlap penalty for agent %%1, got %f", results[0].ScoreBreakdown.FileOverlapPenalty)
	}
}

func TestScoreAndSelectAssignments(t *testing.T) {
	agents := []*AgentState{
		{PaneID: "%1", AgentType: "cc", ContextUsage: 30, Status: robot.StateWaiting},
		{PaneID: "%2", AgentType: "cod", ContextUsage: 50, Status: robot.StateWaiting},
	}

	recommendations := []bv.TriageRecommendation{
		{ID: "ntm-001", Title: "Feature work", Type: "feature", Status: "open", Priority: 2, Score: 0.8},
		{ID: "ntm-002", Title: "Quick fix", Type: "chore", Status: "open", Priority: 2, Score: 0.6},
		{ID: "ntm-003", Title: "Blocked", Type: "task", Status: "blocked", Priority: 2, Score: 0.9},
		{ID: "ntm-004", Title: "Dependency gated", Type: "task", Status: "open", Priority: 1, Score: 1, BlockedBy: []string{"ntm-prerequisite"}},
		{ID: "ntm-005", Title: "Operator gated", Type: "task", Status: "open", Priority: 1, Score: 1, Labels: []string{"operator-action"}},
		// A container node ranked above everything else. Containers are
		// grouping nodes, never implementation work, so this must not
		// be dispatched no matter how highly triage scores it.
		{ID: "ntm-006", Title: "Epic container", Type: "epic", Status: "open", Priority: 0, Score: 1},
	}

	config := DefaultScoreConfig()
	results := ScoreAndSelectAssignments(agents, recommendations, config, nil)

	if len(results) != 2 {
		t.Fatalf("expected 2 assignments, got %d", len(results))
	}

	// Verify each agent got exactly one task
	agentTasks := make(map[string]string)
	for _, r := range results {
		if existing, ok := agentTasks[r.Agent.PaneID]; ok {
			t.Errorf("agent %s assigned twice: %s and %s", r.Agent.PaneID, existing, r.Assignment.BeadID)
		}
		agentTasks[r.Agent.PaneID] = r.Assignment.BeadID
	}

	// Verify blocked, gated, and container items are not assigned
	for _, r := range results {
		switch r.Assignment.BeadID {
		case "ntm-003", "ntm-004", "ntm-005", "ntm-006":
			t.Errorf("gated task %s should not be assigned", r.Assignment.BeadID)
		}
	}
}

func TestScoreAndSelectAssignmentsEmpty(t *testing.T) {
	// Empty agents
	result := ScoreAndSelectAssignments(nil, []bv.TriageRecommendation{{ID: "ntm-001"}}, DefaultScoreConfig(), nil)
	if result != nil {
		t.Error("expected nil for empty agents")
	}

	// Nil recommendations
	agents := []*AgentState{{PaneID: "%0", AgentType: "cc"}}
	result = ScoreAndSelectAssignments(agents, nil, DefaultScoreConfig(), nil)
	if result != nil {
		t.Error("expected nil for nil recommendations")
	}

	// Empty recommendations
	result = ScoreAndSelectAssignments(agents, []bv.TriageRecommendation{}, DefaultScoreConfig(), nil)
	if result != nil {
		t.Error("expected nil for empty recommendations")
	}
}

func TestComputeCriticalPathBonus(t *testing.T) {
	tests := []struct {
		name      string
		breakdown *bv.ScoreBreakdown
		wantZero  bool
	}{
		{
			name:      "low pagerank",
			breakdown: &bv.ScoreBreakdown{Pagerank: 0.01, BlockerRatio: 0.01},
			wantZero:  true,
		},
		{
			name:      "high pagerank",
			breakdown: &bv.ScoreBreakdown{Pagerank: 0.1, BlockerRatio: 0.01},
			wantZero:  false,
		},
		{
			name:      "high blocker ratio",
			breakdown: &bv.ScoreBreakdown{Pagerank: 0.01, BlockerRatio: 0.1},
			wantZero:  false,
		},
		{
			name:      "high time to impact",
			breakdown: &bv.ScoreBreakdown{Pagerank: 0.01, BlockerRatio: 0.01, TimeToImpact: 0.06},
			wantZero:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bonus := computeCriticalPathBonus(tt.breakdown)
			if tt.wantZero && bonus != 0 {
				t.Errorf("expected zero bonus, got %f", bonus)
			}
			if !tt.wantZero && bonus <= 0 {
				t.Errorf("expected positive bonus, got %f", bonus)
			}
		})
	}
}

func TestExtractTaskTags(t *testing.T) {
	tests := []struct {
		name        string
		title       string
		description string
		wantTags    []string
	}{
		{
			name:     "test-related title",
			title:    "Add unit tests for the parser",
			wantTags: []string{"testing", "implementation"}, // "add" triggers implementation
		},
		{
			name:     "architecture task",
			title:    "Refactor the API design patterns",
			wantTags: []string{"architecture"},
		},
		{
			name:     "documentation task",
			title:    "Update README with new features",
			wantTags: []string{"documentation", "implementation"}, // "feature" triggers implementation
		},
		{
			name:     "implementation task",
			title:    "Implement new feature for user auth",
			wantTags: []string{"implementation"},
		},
		{
			name:     "review task",
			title:    "Code review for PR #123",
			wantTags: []string{"review"},
		},
		{
			name:     "bug fix",
			title:    "Fix crash when loading config",
			wantTags: []string{"bugs"},
		},
		{
			name:        "multiple tags from description",
			title:       "Add tests",
			description: "Refactor the code and add documentation",
			wantTags:    []string{"testing", "architecture", "documentation", "implementation"}, // "add" triggers implementation
		},
		{
			name:     "no matching tags",
			title:    "Random task with no keywords",
			wantTags: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := ExtractTaskTags(tt.title, tt.description)
			if len(tags) != len(tt.wantTags) {
				t.Errorf("expected %d tags, got %d: %v", len(tt.wantTags), len(tags), tags)
				return
			}
			tagSet := make(map[string]bool)
			for _, tag := range tags {
				tagSet[tag] = true
			}
			for _, want := range tt.wantTags {
				if !tagSet[want] {
					t.Errorf("expected tag %q not found in %v", want, tags)
				}
			}
		})
	}
}

func TestExtractMentionedFiles(t *testing.T) {
	tests := []struct {
		name        string
		title       string
		description string
		wantFiles   []string
	}{
		{
			name:      "go file in title",
			title:     "Fix bug in internal/config/config.go",
			wantFiles: []string{"internal/config/config.go"},
		},
		{
			name:      "multiple files",
			title:     "Update cmd/main.go and internal/cli/run.go",
			wantFiles: []string{"cmd/main.go", "internal/cli/run.go"},
		},
		{
			name:      "glob pattern",
			title:     "Refactor internal/**/*.go files",
			wantFiles: []string{"internal/**/*.go"},
		},
		{
			name:        "files in description",
			title:       "Fix tests",
			description: "The tests in tests/e2e/main_test.go are failing",
			wantFiles:   []string{"tests/e2e/main_test.go"},
		},
		{
			name:      "no files mentioned",
			title:     "Improve performance of the system",
			wantFiles: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := ExtractMentionedFiles(tt.title, tt.description)
			if len(files) != len(tt.wantFiles) {
				t.Errorf("expected %d files, got %d: %v", len(tt.wantFiles), len(files), files)
				return
			}
			fileSet := make(map[string]bool)
			for _, f := range files {
				fileSet[f] = true
			}
			for _, want := range tt.wantFiles {
				if !fileSet[want] {
					t.Errorf("expected file %q not found in %v", want, files)
				}
			}
		})
	}
}

func TestIsFilePath(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"internal/config/config.go", true},
		{"cmd/main.go", true},
		{"pkg/**/*.ts", true},
		{"README.md", true},
		{".gitignore", true},
		{"hello", false},
		{"the", false},
		{"Fix", false},
		{"", false},
		{"a", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := isFilePath(tt.input)
			if got != tt.want {
				t.Errorf("isFilePath(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestMatchFocusPattern(t *testing.T) {
	tests := []struct {
		pattern string
		file    string
		want    bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "main.ts", false},
		{"internal/**", "internal/cli/run.go", true},
		{"internal/**", "cmd/main.go", false},
		{"**/*.go", "internal/config/config.go", true},
		{"**/*.go", "config.ts", false},
		{"internal/*.go", "internal/foo.go", true},
		{"internal/*.go", "internal/sub/foo.go", false},
		{"docs/**", "docs/README.md", true},
		{"tests/**", "internal/test.go", false},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.file, func(t *testing.T) {
			got := matchFocusPattern(tt.pattern, tt.file)
			if got != tt.want {
				t.Errorf("matchFocusPattern(%q, %q) = %v, want %v", tt.pattern, tt.file, got, tt.want)
			}
		})
	}
}

func TestComputeProfileTagBonus(t *testing.T) {
	tests := []struct {
		name     string
		tags     []string
		taskTags []string
		weight   float64
		wantMin  float64
		wantMax  float64
	}{
		{
			name:     "full match",
			tags:     []string{"testing", "qa"},
			taskTags: []string{"testing"},
			weight:   0.15,
			wantMin:  0.075, // 50% match * 0.15
			wantMax:  0.16,
		},
		{
			name:     "no match",
			tags:     []string{"documentation"},
			taskTags: []string{"testing"},
			weight:   0.15,
			wantMin:  0,
			wantMax:  0,
		},
		{
			name:     "multiple overlapping tags",
			tags:     []string{"testing", "qa", "quality"},
			taskTags: []string{"testing", "quality"},
			weight:   0.15,
			wantMin:  0.09, // 2/3 match * 0.15 = 0.10
			wantMax:  0.16,
		},
		{
			name:     "nil profile tags",
			tags:     nil,
			taskTags: []string{"testing"},
			weight:   0.15,
			wantMin:  0,
			wantMax:  0,
		},
		{
			name:     "empty task tags",
			tags:     []string{"testing"},
			taskTags: []string{},
			weight:   0.15,
			wantMin:  0,
			wantMax:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile := &persona.Persona{Tags: tt.tags}
			bonus := computeProfileTagBonus(profile, tt.taskTags, tt.weight)
			if bonus < tt.wantMin || bonus > tt.wantMax {
				t.Errorf("expected bonus in [%f, %f], got %f", tt.wantMin, tt.wantMax, bonus)
			}
		})
	}
}

func TestComputeFocusPatternBonus(t *testing.T) {
	tests := []struct {
		name           string
		focusPatterns  []string
		mentionedFiles []string
		weight         float64
		wantMin        float64
		wantMax        float64
	}{
		{
			name:           "match internal files",
			focusPatterns:  []string{"internal/**"},
			mentionedFiles: []string{"internal/config/config.go"},
			weight:         0.10,
			wantMin:        0.09,
			wantMax:        0.11,
		},
		{
			name:           "no match",
			focusPatterns:  []string{"docs/**"},
			mentionedFiles: []string{"internal/config/config.go"},
			weight:         0.10,
			wantMin:        0,
			wantMax:        0,
		},
		{
			name:           "partial match",
			focusPatterns:  []string{"internal/**", "docs/**"},
			mentionedFiles: []string{"internal/cli.go", "cmd/main.go"},
			weight:         0.10,
			wantMin:        0.04, // 1/2 match * 0.10
			wantMax:        0.06,
		},
		{
			name:           "nil focus patterns",
			focusPatterns:  nil,
			mentionedFiles: []string{"internal/cli.go"},
			weight:         0.10,
			wantMin:        0,
			wantMax:        0,
		},
		{
			name:           "empty mentioned files",
			focusPatterns:  []string{"internal/**"},
			mentionedFiles: []string{},
			weight:         0.10,
			wantMin:        0,
			wantMax:        0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile := &persona.Persona{FocusPatterns: tt.focusPatterns}
			bonus := computeFocusPatternBonus(profile, tt.mentionedFiles, tt.weight)
			if bonus < tt.wantMin || bonus > tt.wantMax {
				t.Errorf("expected bonus in [%f, %f], got %f", tt.wantMin, tt.wantMax, bonus)
			}
		})
	}
}

func TestScoreAssignmentWithProfile(t *testing.T) {
	// Test that profile bonuses are applied correctly in scoreAssignment
	testerProfile := &persona.Persona{
		Name:          "tester",
		Tags:          []string{"testing", "qa", "quality"},
		FocusPatterns: []string{"**/*_test.go", "tests/**"},
	}

	agent := &AgentState{
		PaneID:    "%1",
		AgentType: "cc",
		Profile:   testerProfile,
	}

	// Task that matches tester profile
	testingTask := &bv.TriageRecommendation{
		ID:    "ntm-001",
		Title: "Add unit tests for internal/config/config_test.go",
		Type:  "task",
		Score: 0.5,
	}

	// Task that doesn't match tester profile
	docTask := &bv.TriageRecommendation{
		ID:    "ntm-002",
		Title: "Update documentation in docs/README.md",
		Type:  "task",
		Score: 0.5,
	}

	config := ScoreConfig{
		UseAgentProfiles:        true,
		ProfileTagBoostWeight:   0.15,
		FocusPatternBoostWeight: 0.10,
	}

	// BudgetAware is off, so the planned context usage is not scored.
	testingResult := scoreAssignment(agent, testingTask, config, nil, 0)
	docResult := scoreAssignment(agent, docTask, config, nil, 0)

	// Testing task should have higher profile bonuses
	if testingResult.ScoreBreakdown.ProfileTagBonus <= docResult.ScoreBreakdown.ProfileTagBonus {
		t.Errorf("testing task should have higher ProfileTagBonus: testing=%f, doc=%f",
			testingResult.ScoreBreakdown.ProfileTagBonus, docResult.ScoreBreakdown.ProfileTagBonus)
	}

	if testingResult.ScoreBreakdown.FocusPatternBonus <= docResult.ScoreBreakdown.FocusPatternBonus {
		t.Errorf("testing task should have higher FocusPatternBonus: testing=%f, doc=%f",
			testingResult.ScoreBreakdown.FocusPatternBonus, docResult.ScoreBreakdown.FocusPatternBonus)
	}

	// Total score for testing task should be higher
	if testingResult.TotalScore <= docResult.TotalScore {
		t.Errorf("testing task should have higher total score: testing=%f, doc=%f",
			testingResult.TotalScore, docResult.TotalScore)
	}
}

func TestScoreAssignmentWithNilProfile(t *testing.T) {
	// Test that nil profile doesn't cause panic and results in zero bonuses
	agent := &AgentState{
		PaneID:    "%1",
		AgentType: "cc",
		Profile:   nil,
	}

	task := &bv.TriageRecommendation{
		ID:    "ntm-001",
		Title: "Add unit tests",
		Type:  "task",
		Score: 0.5,
	}

	config := ScoreConfig{
		UseAgentProfiles:        true,
		ProfileTagBoostWeight:   0.15,
		FocusPatternBoostWeight: 0.10,
	}

	result := scoreAssignment(agent, task, config, nil, 0) // BudgetAware is off

	if result.ScoreBreakdown.ProfileTagBonus != 0 {
		t.Errorf("expected zero ProfileTagBonus with nil profile, got %f", result.ScoreBreakdown.ProfileTagBonus)
	}
	if result.ScoreBreakdown.FocusPatternBonus != 0 {
		t.Errorf("expected zero FocusPatternBonus with nil profile, got %f", result.ScoreBreakdown.FocusPatternBonus)
	}
}

func TestCoordinatorMailDispatchErrorTerminalizesOnlyToolRejection(t *testing.T) {
	rejection := &agentmail.ToolRejectionError{Err: errors.New("sender is not registered")}
	if got := coordinatorMailDispatchError(rejection); !assignmentstore.IsGuaranteedNoActuation(got) {
		t.Fatalf("explicit server rejection stayed outcome-unknown: %v", got)
	}
	wrapped := fmt.Errorf("send work assignment: %w", rejection)
	if got := coordinatorMailDispatchError(wrapped); !assignmentstore.IsGuaranteedNoActuation(got) {
		t.Fatalf("wrapped server rejection stayed outcome-unknown: %v", got)
	}

	timeout := agentmail.NewAPIError("send_message", 0, agentmail.ErrTimeout)
	if got := coordinatorMailDispatchError(timeout); assignmentstore.IsGuaranteedNoActuation(got) || !errors.Is(got, agentmail.ErrTimeout) {
		t.Fatalf("ambiguous timeout was terminalized: %v", got)
	}

	transport := errors.New("connection reset by peer")
	if got := coordinatorMailDispatchError(transport); assignmentstore.IsGuaranteedNoActuation(got) {
		t.Fatalf("ambiguous transport failure was terminalized: %v", got)
	}

	if got := coordinatorMailDispatchError(nil); got != nil {
		t.Fatalf("nil error changed to %v", got)
	}
}

// TestRepositoryReservationPathsRequireRealRepositoryTargets pins ntm#302:
// reservation candidates come from free-text bead titles, so slash-bearing
// prose ("13714/2m", a date) used to become Agent Mail leases on paths that do
// not exist. Only candidates that resolve inside the repository survive.
func TestRepositoryReservationPathsRequireRealRepositoryTargets(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal", "coordinator"), 0o755); err != nil {
		t.Fatalf("create repo tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "internal", "coordinator", "assign.go"), []byte("package coordinator\n"), 0o600); err != nil {
		t.Fatalf("write repo file: %v", err)
	}

	got := repositoryReservationPaths(root, []string{
		"internal/coordinator/assign.go", // real file
		"internal/coordinator/*.go",      // glob with a real literal prefix
		"internal/coordinator/assign.go", // duplicate
		"13714/2m",                       // rate expression
		"2026/09/03",                     // date
		"internal/coordinator/new.go",    // to-be-created file: parent exists
		"docs/does-not-exist.md",         // plausible but absent
		"/etc/passwd",                    // absolute
		"../outside/file.go",             // escapes the repo
		"   ",                            // blank
	})
	want := []string{"internal/coordinator/assign.go", "internal/coordinator/*.go", "internal/coordinator/new.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repositoryReservationPaths() = %v, want %v", got, want)
	}

	if got := repositoryReservationPaths("", []string{"internal/coordinator/assign.go"}); len(got) != 0 {
		t.Fatalf("no project key must yield no reservations, got %v", got)
	}
}

// TestIsFilePathRejectsLeadingDigitProse is the extraction-side half of the
// same guard: "13714/2m" is a quantity, not a path.
func TestIsFilePathRejectsLeadingDigitProse(t *testing.T) {
	for _, s := range []string{"13714/2m", "2026/09/03", "3/4"} {
		if isFilePath(s) {
			t.Errorf("isFilePath(%q) = true, want false", s)
		}
	}
	for _, s := range []string{"internal/coordinator/assign.go", "docs/README.md", "cmd/ntm", ".github/workflows"} {
		if !isFilePath(s) {
			t.Errorf("isFilePath(%q) = false, want true", s)
		}
	}
}

// TestCoordinatorDispatchRetryBackoff pins the spacing applied to retries of a
// pre-actuation dispatch failure (ntm#294): retryable is not the same as
// retry-immediately-every-cycle.
func TestCoordinatorDispatchRetryBackoff(t *testing.T) {
	now := time.Now().UTC()
	recorded := &assignmentstore.Assignment{
		DispatchState: assignmentstore.DispatchPending, DispatchAttempts: 1,
		DispatchStartedAt: &now, LastDispatchError: "composer not ready",
	}
	if coordinatorDispatchRetryReady(recorded, now.Add(coordinatorDispatchRetryInitial-time.Millisecond)) {
		t.Fatal("first retry became eligible before the initial backoff")
	}
	if !coordinatorDispatchRetryReady(recorded, now.Add(coordinatorDispatchRetryInitial)) {
		t.Fatal("first retry did not become eligible at the initial backoff")
	}

	recorded.DispatchAttempts = 9
	if coordinatorDispatchRetryReady(recorded, now.Add(coordinatorDispatchRetryMaximum-time.Millisecond)) {
		t.Fatal("retry became eligible before the capped backoff")
	}
	if !coordinatorDispatchRetryReady(recorded, now.Add(coordinatorDispatchRetryMaximum)) {
		t.Fatal("retry did not become eligible at the capped backoff")
	}

	// A row that has not failed yet is never held back.
	if !coordinatorDispatchRetryReady(&assignmentstore.Assignment{DispatchStartedAt: &now}, now) {
		t.Fatal("a row with no recorded dispatch error must not be delayed")
	}
	if !coordinatorDispatchRetryReady(nil, now) {
		t.Fatal("a nil row must not be delayed")
	}
}

// mixedContextSwarm names the panes of a swarm whose agents report their
// context three different ways (bd-c9zvh).
type mixedContextSwarm struct {
	codex   string // Codex: its footer gauge is on screen
	unknown string // Claude Code: prints no gauge, so nothing is reported
	warned  string // Claude Code: shows its low-context warning
}

// observeMixedContextSwarm observes, through the coordinator's own session
// observer and status detector, three idle panes: Codex with
// "<codexLeft>% context left" on screen, a Claude Code pane that shows nothing
// about its context, and a Claude Code pane showing its low-context warning.
// The captures are the ones status.TestAnalyzeReportsWhereContextUsageCameFrom
// classifies as gauge, none and warning.
func observeMixedContextSwarm(t *testing.T, c *SessionCoordinator, codexLeft int) mixedContextSwarm {
	t.Helper()
	const (
		codexComposer  = "› Ask Codex to do anything\n"
		claudeComposer = "────────────\n❯ \n────────────\n"
		claudeWarning  = "Tip: This conversation is getting long. Consider starting a new conversation.\n"
	)
	swarm := mixedContextSwarm{codex: testPaneID(t), unknown: testPaneID(t), warned: testPaneID(t)}
	captures := map[string]string{
		swarm.codex:   codexComposer + fmt.Sprintf("%d%% context left\n", codexLeft),
		swarm.unknown: claudeComposer,
		swarm.warned:  claudeWarning + claudeComposer,
	}
	titles := map[string]string{
		swarm.codex:   c.session + "__cod_1",
		swarm.unknown: c.session + "__cc_2",
		swarm.warned:  c.session + "__cc_3",
	}
	registry := agentmail.NewSessionAgentRegistry(c.session, c.projectKey)
	registry.AddAgent(titles[swarm.codex], swarm.codex, "BlueLake")
	registry.AddAgent(titles[swarm.unknown], swarm.unknown, "GreenCastle")
	registry.AddAgent(titles[swarm.warned], swarm.warned, "RedStone")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("save pane registry: %v", err)
	}
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		idleSince := time.Now().Add(-time.Minute)
		return []tmux.PaneActivity{
			{Pane: tmux.Pane{ID: swarm.codex, Index: 1, Title: titles[swarm.codex], Type: tmux.AgentCodex}, LastActivity: idleSince},
			{Pane: tmux.Pane{ID: swarm.unknown, Index: 2, Title: titles[swarm.unknown], Type: tmux.AgentClaude}, LastActivity: idleSince},
			{Pane: tmux.Pane{ID: swarm.warned, Index: 3, Title: titles[swarm.warned], Type: tmux.AgentClaude}, LastActivity: idleSince},
		}, nil
	}, func(_ context.Context, paneID string) (string, error) { return captures[paneID], nil })
	c.config.AssignOnlyIdle = true
	c.config.IdleThreshold = 0
	if err := c.Observe(t.Context()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	return swarm
}

// mixedContextSwarmWork returns medium-complexity work (P2 bugs), which earns
// neither a Claude nor a Codex affinity bonus, so the context penalty is the
// only per-agent term in its scores.
func mixedContextSwarmWork(ids ...string) []bv.TriageRecommendation {
	recs := make([]bv.TriageRecommendation, 0, len(ids))
	for _, id := range ids {
		recs = append(recs, bv.TriageRecommendation{ID: id, Title: "Fix " + id, Type: "bug", Status: "open", Priority: 2, Score: 0.5})
	}
	return recs
}

func approxEqual(got, want float64) bool {
	diff := got - want
	return diff < 1e-9 && diff > -1e-9
}

// The coordinator scored Status.ContextUsage directly, so a Claude Code pane
// that printed no gauge and one that had printed its low-context warning both
// scored as 0% used and took work from a measured Codex pane at 60%
// (bd-c9zvh). Scoring now reads context the way the CLI and robot planners
// do: the warning counts for the 81% it certifies (usage strictly above 80%,
// bd-1j9to), and the unreported pane is scored at the measured panes' mean,
// 70.5%. A 50% threshold makes all three readings visible
// (TestAssignWorkScoresUnreportedContextAtMeasuredMean covers the production
// 80% threshold).
func TestScoreAndSelectAssignmentsReadsUnreportedContextAtMeasuredMean(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "context-scoring"), t.TempDir(), nil, "Coordinator")
	swarm := observeMixedContextSwarm(t, c, 40)
	candidates := c.getAssignmentCandidates()
	if len(candidates) != 3 {
		t.Fatalf("assignment candidates = %d, want the three idle panes: %+v", len(candidates), c.GetAgents())
	}
	cfg := DefaultScoreConfig()
	cfg.ContextThreshold = 50

	penalties := make(map[string]float64)
	for _, scored := range ScoreAndSelectAssignments(candidates, mixedContextSwarmWork("bd-a", "bd-b", "bd-c"), cfg, nil) {
		penalties[scored.Agent.PaneID] = scored.ScoreBreakdown.ContextPenalty
	}
	for _, want := range []struct {
		pane, name string
		penalty    float64
	}{
		{swarm.codex, "codex gauge at 60%", 0.05},
		{swarm.warned, "claude low-context warning (81%)", 0.155},
		{swarm.unknown, "claude reporting nothing (measured mean 70.5%)", 0.1025},
	} {
		if got, ok := penalties[want.pane]; !ok || !approxEqual(got, want.penalty) {
			t.Errorf("%s: context penalty = %v (scored: %v), want %v", want.name, got, ok, want.penalty)
		}
	}

	selected := ScoreAndSelectAssignments(candidates, mixedContextSwarmWork("bd-one"), cfg, nil)
	if len(selected) != 1 || selected[0].Agent.PaneID != swarm.codex {
		t.Fatalf("single task went to %+v, want the measured Codex pane %s: the Claude panes are not emptier for printing no gauge", selected, swarm.codex)
	}
}

// AssignWork, at the production score config, scored an unmeasured Claude
// pane as 0% used beside a measured Codex pane at 90% (bd-c9zvh). It is now
// scored at the measured panes' mean (90% and the warned pane's 81%: 85.5%),
// so it carries the penalty of that reading instead of none. The warned pane
// is penalized too: its warning certifies usage above the 80% threshold
// (bd-1j9to); counted as exactly 80% it scored as if it had room.
func TestAssignWorkScoresUnreportedContextAtMeasuredMean(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "context-assign"), t.TempDir(), nil, "Coordinator")
	swarm := observeMixedContextSwarm(t, c, 10)
	// Delivery goes through the fake atomic coordinator below; the client
	// only has to exist. It is set after Observe, which would otherwise read
	// reservations through it.
	c.mailClient = &agentmail.Client{}
	c.config.AutoAssign = true
	work := mixedContextSwarmWork("bd-a", "bd-b", "bd-c")
	c.workItemStatusFn = func(context.Context, string) (string, error) { return "open", nil }
	c.workItemDetailsFn = func(_ context.Context, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Fix " + beadID, IssueType: "bug", Status: "open", Priority: 2}, nil
	}
	c.actionableRecommendationsFn = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return work, nil
	}
	c.atomicCoordinatorFactory = successfulCoordinatorAtomicFactory("mail-context-mean")

	results, err := c.AssignWork(t.Context())
	if err != nil {
		t.Fatalf("AssignWork: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("AssignWork made %d assignments, want one per idle pane: %+v", len(results), results)
	}
	for _, result := range results {
		if !result.Success || result.Assignment == nil {
			t.Fatalf("assignment failed: %+v", result)
		}
	}
	// The work-assigned events carry each delivered assignment's planned score.
	scores := make(map[string]float64)
	for len(c.events) > 0 {
		if event := <-c.events; event.Type == EventWorkAssigned {
			score, _ := event.Details["score"].(float64)
			scores[event.AgentID] = score
		}
	}
	// Base 0.5 less computeContextPenalty above the default 80% threshold.
	for _, want := range []struct {
		pane, name string
		score      float64
	}{
		{swarm.codex, "codex gauge at 90%", 0.45},
		{swarm.warned, "claude low-context warning (81%)", 0.495},
		{swarm.unknown, "claude reporting nothing (measured mean 85.5%)", 0.4725},
	} {
		if got, ok := scores[want.pane]; !ok || !approxEqual(got, want.score) {
			t.Errorf("%s: assignment score = %v (assigned: %v), want %v", want.name, got, ok, want.score)
		}
	}
}

// bd-1j9to: a Claude low-context warning certifies usage strictly above 80%
// (the parser raises the flag on remaining context below 20%), but it counted
// as exactly 80%, which the coordinator's default 80% threshold does not
// penalize: it penalizes usage above the threshold. Beside a Codex pane whose
// gauge reads 80% and a Claude pane that reported nothing (scored at the
// measured mean), the warned pane, certainly the fullest, took no penalty and
// tied for work. It is penalized at the default threshold now, so it is the
// last to get work. A warning alone must still never trip the assign
// planners' availability gate (MaxContextUsage 90%) or context_high (95%).
func TestWarnedPaneIsPenalizedAtTheDefaultThresholdButNeverGated(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "context-warning"), t.TempDir(), nil, "Coordinator")
	swarm := observeMixedContextSwarm(t, c, 20)
	candidates := c.getAssignmentCandidates()
	if len(candidates) != 3 {
		t.Fatalf("assignment candidates = %d, want the three idle panes: %+v", len(candidates), c.GetAgents())
	}
	cfg := DefaultScoreConfig()
	if cfg.ContextThreshold != 80 || !cfg.BudgetAware {
		t.Fatalf("default score config = %+v, want the budget-aware 80%% threshold this test is about", cfg)
	}
	penalties := make(map[string]float64)
	for _, scored := range ScoreAndSelectAssignments(candidates, mixedContextSwarmWork("bd-a", "bd-b", "bd-c"), cfg, nil) {
		penalties[scored.Agent.PaneID] = scored.ScoreBreakdown.ContextPenalty
	}
	if penalties[swarm.warned] <= 0 || penalties[swarm.warned] <= penalties[swarm.unknown] || penalties[swarm.unknown] <= penalties[swarm.codex] {
		t.Fatalf("context penalties: warned %v, unknown %v, codex at 80%% %v; want the warned pane penalized above the threshold and most",
			penalties[swarm.warned], penalties[swarm.unknown], penalties[swarm.codex])
	}
	selected := ScoreAndSelectAssignments(candidates, mixedContextSwarmWork("bd-one", "bd-two"), cfg, nil)
	if len(selected) != 2 {
		t.Fatalf("two tasks were assigned to %d panes: %+v", len(selected), selected)
	}
	for _, scored := range selected {
		if scored.Agent.PaneID == swarm.warned {
			t.Fatalf("two tasks went to %+v: the warned pane, certainly above 80%%, took work from panes that are not", selected)
		}
	}

	var warned *AgentState
	for _, agent := range candidates {
		if agent.PaneID == swarm.warned {
			warned = agent
		}
	}
	fraction, reported := contextUsageFraction(warned.ContextUsage, warned.ContextSource)
	if !reported || fraction <= 0.80 || fraction > assignpkg.DefaultMatcherConfig().MaxContextUsage {
		t.Fatalf("warning reads as %v (reported %v), want above 80%% and within the matcher's %v availability gate",
			fraction, reported, assignpkg.DefaultMatcherConfig().MaxContextUsage)
	}
	plan := assignpkg.PlanAllocations(assignpkg.AllocationInput{
		ReadyBeads: []assignpkg.AllocationReadyBead{{ID: "bd-one", Title: "Fix bd-one", Priority: 2}},
		Agents: []assignpkg.AllocationAgent{{ID: warned.PaneID, Session: c.session, PaneID: warned.PaneID,
			AgentType: tmux.AgentClaude, Idle: true, ContextUsage: fraction}},
	})
	for _, row := range plan.Logs {
		for _, reason := range row.ReasonCodes {
			if reason == assignpkg.AllocationReasonContextHigh {
				t.Fatalf("a warning alone tripped context_high: %+v", plan)
			}
		}
	}
	if len(plan.Recommendations) != 1 {
		t.Fatalf("the warned pane was not placeable on its warning alone: %+v", plan)
	}
}
