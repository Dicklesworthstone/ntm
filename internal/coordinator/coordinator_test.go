package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestNewSessionCoordinator(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	if c.session != "test-session" {
		t.Errorf("expected session 'test-session', got %q", c.session)
	}
	if c.projectKey != "/tmp/test" {
		t.Errorf("expected projectKey '/tmp/test', got %q", c.projectKey)
	}
	if c.agentName != "TestAgent" {
		t.Errorf("expected agentName 'TestAgent', got %q", c.agentName)
	}
	if c.agents == nil {
		t.Error("expected agents map to be initialized")
	}
}

func TestCoordinatorCycleCancellationIsExpectedShutdown(t *testing.T) {
	t.Parallel()
	allCanceled := errors.Join(
		coordinatorPaneObservationError("%0", context.Canceled.Error()),
		coordinatorPaneObservationError("%1", context.Canceled.Error()),
	)
	if !assignmentCycleErrorIsExpectedShutdown(allCanceled) {
		t.Fatal("joined context cancellation should be treated as expected shutdown")
	}
	mixed := errors.Join(coordinatorPaneObservationError("%0", context.Canceled.Error()), errors.New("pane %1: capture failed"))
	if assignmentCycleErrorIsExpectedShutdown(mixed) {
		t.Fatal("mixed cancellation and operational failure must still be reported")
	}
	if !assignmentCycleErrorIsExpectedShutdown(fmt.Errorf("wrapped shutdown: %w", allCanceled)) {
		t.Fatal("wrapped joined cancellations should be treated as expected shutdown")
	}
	wrappedMixed := fmt.Errorf("wrapped cycle: %w", mixed)
	if assignmentCycleErrorIsExpectedShutdown(wrappedMixed) {
		t.Fatal("wrapped mixed cancellation and operational failure must still be reported")
	}
	if assignmentCycleErrorIsExpectedShutdown(errors.New("capture failed")) {
		t.Fatal("ordinary coordinator errors must not be treated as shutdown cancellation")
	}
	if assignmentCycleErrorIsExpectedShutdown(context.DeadlineExceeded) {
		t.Fatal("deadline exhaustion is operationally significant and must still be reported")
	}
}

func TestDefaultCoordinatorConfig(t *testing.T) {
	t.Parallel()
	cfg := DefaultCoordinatorConfig()

	if cfg.PollInterval != 5*time.Second {
		t.Errorf("expected PollInterval 5s, got %v", cfg.PollInterval)
	}
	if cfg.DigestInterval != 5*time.Minute {
		t.Errorf("expected DigestInterval 5m, got %v", cfg.DigestInterval)
	}
	if cfg.AutoAssign {
		t.Error("expected AutoAssign to be false by default")
	}
	if cfg.IdleThreshold != 30.0 {
		t.Errorf("expected IdleThreshold 30.0, got %f", cfg.IdleThreshold)
	}
	if cfg.ConflictNotify {
		t.Error("expected ConflictNotify to be false by default: every session monitor hosts a coordinator")
	}
	if cfg.ConflictNegotiate {
		t.Error("expected ConflictNegotiate to be false by default")
	}
}

func TestWithConfig(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	cfg := CoordinatorConfig{
		PollInterval: 10 * time.Second,
		AutoAssign:   true,
	}

	result := c.WithConfig(cfg)

	if result != c {
		t.Error("expected WithConfig to return self for chaining")
	}
	if c.config.PollInterval != 10*time.Second {
		t.Errorf("expected PollInterval 10s, got %v", c.config.PollInterval)
	}
	if !c.config.AutoAssign {
		t.Error("expected AutoAssign to be true")
	}
}

func TestGetAgents(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	// Add some agents directly for testing
	c.mu.Lock()
	c.agents["%0"] = &AgentState{
		PaneID:    "%0",
		PaneIndex: 0,
		AgentType: "cc",
		Status:    robot.StateWaiting,
		Healthy:   true,
	}
	c.agents["%1"] = &AgentState{
		PaneID:    "%1",
		PaneIndex: 1,
		AgentType: "cod",
		Status:    robot.StateGenerating,
		Healthy:   true,
	}
	c.mu.Unlock()

	agents := c.GetAgents()

	if len(agents) != 2 {
		t.Errorf("expected 2 agents, got %d", len(agents))
	}
	if agents["%0"].AgentType != "cc" {
		t.Errorf("expected agent %%0 type 'cc', got %q", agents["%0"].AgentType)
	}
	if agents["%1"].AgentType != "cod" {
		t.Errorf("expected agent %%1 type 'cod', got %q", agents["%1"].AgentType)
	}
}

func TestGetIdleAgents(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.IdleThreshold = 0 // Immediate idle for testing
	now := time.Now()

	c.mu.Lock()
	c.agents["%0"] = &AgentState{
		PaneID: "%0", Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		LastActivity: now.Add(-time.Minute), ObservedAt: now,
		ObservationFreshness: status.FreshnessFresh,
	}
	c.agents["%1"] = &AgentState{
		PaneID:       "%1",
		Status:       robot.StateGenerating, // Not idle
		Healthy:      true,
		LastActivity: time.Now(),
	}
	c.agents["%2"] = &AgentState{
		PaneID:       "%2",
		Status:       robot.StateWaiting,
		Healthy:      false, // Not healthy
		LastActivity: time.Now().Add(-1 * time.Minute),
	}
	c.agents["%3"] = &AgentState{
		PaneID: "%3", Status: robot.StateWaiting, Healthy: true, SafeToDispatch: true,
		LastActivity: now.Add(-time.Minute), ObservedAt: now.Add(-status.DispatchObservationMaxAge - time.Second),
		ObservationFreshness: status.FreshnessFresh,
	}
	c.mu.Unlock()

	idle := c.GetIdleAgents()

	if len(idle) != 1 {
		t.Errorf("expected 1 idle agent, got %d", len(idle))
	}
	if len(idle) > 0 && idle[0].PaneID != "%0" {
		t.Errorf("expected idle agent to be %%0, got %s", idle[0].PaneID)
	}
}

func TestMaybeCheckMailNudgeDefaultOffConstructsNothing(t *testing.T) {
	t.Parallel()
	// DEFAULT-OFF GUARANTEE (GH#231): with mail_nudge unset the checker is
	// never constructed — no inbox probing, no pane captures.
	c := New("mail-nudge", t.TempDir(), nil, "Coordinator")
	if c.config.MailNudge {
		t.Fatalf("mail_nudge must default to false")
	}
	c.maybeCheckMailNudge(t.Context())
	if c.mailNudge != nil {
		t.Fatalf("mail nudge checker constructed despite mail_nudge=false")
	}

	// Enabled but with no Agent Mail client there is no inbox to poll:
	// still nothing constructed.
	c.config.MailNudge = true
	c.maybeCheckMailNudge(t.Context())
	if c.mailNudge != nil {
		t.Fatalf("mail nudge checker constructed despite nil Agent Mail client")
	}
}

func TestUpdateAgentStates_CaptureFailureMarksCurrentUnavailableAndRetainsLastKnown(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "capture-failure")
	lastActivity := time.Now().Add(-1 * time.Minute).UTC()

	c := New(session, "/tmp/test", nil, "TestAgent")
	setTestMonitorObserver(c,
		func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{
				{
					Pane: tmux.Pane{
						ID:    "%0",
						Index: 0,
						Title: session + "__cc_1",
						Type:  tmux.AgentClaude,
					},
					LastActivity: lastActivity,
				},
			}, nil
		},
		func(ctx context.Context, paneID string) (string, error) {
			return "", errors.New("capture failed")
		},
	)
	c.mu.Lock()
	c.agents["%0"] = &AgentState{
		PaneID:                "%0",
		PaneIndex:             0,
		AgentType:             string(tmux.AgentClaude),
		Status:                robot.StateWaiting,
		Healthy:               true,
		SafeToDispatch:        true,
		LastActivity:          lastActivity,
		ObservedAt:            lastActivity,
		ObservationFreshness:  status.FreshnessFresh,
		ObservationConfidence: 0.95,
	}
	c.mu.Unlock()

	_ = c.updateAgentStatesContext(context.Background())

	agent := c.GetAgents()["%0"]
	if agent == nil {
		t.Fatal("expected existing agent to remain tracked when capture fails")
	}
	if agent.Status != robot.StateUnknown {
		t.Fatalf("current status = %v, want %v", agent.Status, robot.StateUnknown)
	}
	if agent.LastKnownStatus != robot.StateWaiting || !agent.LastKnownObservedAt.Equal(lastActivity) {
		t.Fatalf("last known = %v at %v, want waiting at %v", agent.LastKnownStatus, agent.LastKnownObservedAt, lastActivity)
	}
	if agent.ObservationFreshness != status.FreshnessUnavailable || agent.ObservationConfidence != 0 {
		t.Fatalf("observation quality = %q/%v, want unavailable/0", agent.ObservationFreshness, agent.ObservationConfidence)
	}
	if agent.Healthy || agent.SafeToDispatch {
		t.Fatalf("failed current observation remained healthy/dispatchable: %+v", agent)
	}
	if agent.ObservationError != "capture failed" {
		t.Fatalf("observation error = %q, want capture failed", agent.ObservationError)
	}
	if !agent.LastActivity.Equal(lastActivity) {
		t.Fatalf("last activity changed unexpectedly: got %v want %v", agent.LastActivity, lastActivity)
	}
}

func TestUpdateAgentStates_TopologyFailureInvalidatesCurrentWithoutRefreshingLastUpdate(t *testing.T) {
	t.Parallel()
	priorObservedAt := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	priorUpdate := priorObservedAt.Add(-time.Second)
	c := New(testSessionName(t, "topology-failure"), "/tmp/test", nil, "TestAgent")
	setTestMonitorObserver(c,
		func(context.Context, string) ([]tmux.PaneActivity, error) {
			return nil, errors.New("topology failed")
		},
		func(context.Context, string) (string, error) {
			t.Fatal("capture must not run after topology failure")
			return "", nil
		},
	)
	c.mu.Lock()
	c.lastUpdate = priorUpdate
	c.agents["%0"] = &AgentState{
		PaneID:                "%0",
		Status:                robot.StateWaiting,
		Healthy:               true,
		SafeToDispatch:        true,
		ObservedAt:            priorObservedAt,
		ObservationFreshness:  status.FreshnessFresh,
		ObservationConfidence: 0.95,
	}
	c.mu.Unlock()

	_ = c.updateAgentStatesContext(context.Background())

	agent := c.GetAgents()["%0"]
	if agent == nil {
		t.Fatal("topology failure must not erase tracked agent")
	}
	if agent.Status != robot.StateUnknown || agent.Healthy || agent.SafeToDispatch {
		t.Fatalf("topology failure left current state usable: %+v", agent)
	}
	if agent.LastKnownStatus != robot.StateWaiting || agent.LastKnownObservedAt != priorObservedAt {
		t.Fatalf("last-known = %q at %v, want waiting at %v", agent.LastKnownStatus, agent.LastKnownObservedAt, priorObservedAt)
	}
	if agent.ObservationFreshness != status.FreshnessUnavailable || agent.ObservationConfidence != 0 || agent.ObservationError != "topology failed" {
		t.Fatalf("topology failure quality not recorded: %+v", agent)
	}
	c.mu.RLock()
	lastUpdate := c.lastUpdate
	c.mu.RUnlock()
	if lastUpdate != priorUpdate {
		t.Fatalf("lastUpdate refreshed on failed topology: got %v want %v", lastUpdate, priorUpdate)
	}
}

func TestUpdateAgentStates_UsesFreshObservationForDispatchSafety(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "fresh-observation")
	lastActivity := time.Now().Add(-time.Minute).UTC()

	c := New(session, "/tmp/test", nil, "TestAgent")
	c.config.IdleThreshold = 0
	setTestMonitorObserver(c,
		func(context.Context, string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{
				{Pane: tmux.Pane{ID: "%2", Index: 2, Title: session + "__cc_2", Type: tmux.AgentClaude}, LastActivity: lastActivity},
				{Pane: tmux.Pane{ID: "%1", Index: 1, Title: session + "__cc_1", Type: tmux.AgentClaude}, LastActivity: lastActivity},
			}, nil
		},
		func(_ context.Context, paneID string) (string, error) {
			if paneID == "%1" {
				return "completed\n────────────\n❯ \n────────────", nil
			}
			return "processing a long task\n✻ Churning… (ctrl+c to interrupt · 4s)\n────────────\n❯ \n────────────", nil
		},
	)
	_ = c.updateAgentStatesContext(context.Background())

	idle := c.GetAgents()["%1"]
	if idle == nil || idle.Status != robot.StateWaiting || !idle.Healthy || !idle.SafeToDispatch || idle.ObservationFreshness != status.FreshnessFresh {
		t.Fatalf("idle observation not dispatch-safe: %+v", idle)
	}
	working := c.GetAgents()["%2"]
	if working == nil || working.Status != robot.StateGenerating || !working.Healthy || working.SafeToDispatch || working.ObservationFreshness != status.FreshnessFresh {
		t.Fatalf("working observation safety = %+v", working)
	}
	idleAgents := c.GetIdleAgents()
	if len(idleAgents) != 1 || idleAgents[0].PaneID != "%1" {
		t.Fatalf("idle agents = %+v, want only %%1", idleAgents)
	}
}

func TestUpdateAgentStatesLoadsPersistedAgentMailIdentity(t *testing.T) {
	t.Parallel()
	projectKey := t.TempDir()
	session := testSessionName(t, "registry-identity")
	const paneID = "%17"
	paneTitle := session + "__cod_1"
	registry := agentmail.NewSessionAgentRegistry(session, projectKey)
	registry.AddAgent(paneTitle, paneID, "BlueLake")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("SaveSessionAgentRegistry: %v", err)
	}

	lastActivity := time.Now().Add(-time.Minute).UTC()
	c := New(session, projectKey, nil, "TestAgent")
	c.config.IdleThreshold = 0
	setTestMonitorObserver(c,
		func(context.Context, string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{{
				Pane:         tmux.Pane{ID: paneID, Index: 1, Title: paneTitle, Type: tmux.AgentCodex},
				LastActivity: lastActivity,
			}}, nil
		},
		func(context.Context, string) (string, error) {
			return "completed\n────────────\n› \n────────────", nil
		},
	)
	_ = c.updateAgentStatesContext(context.Background())
	agent := c.GetAgents()[paneID]
	if agent == nil || agent.AgentMailName != "BlueLake" {
		t.Fatalf("persisted pane identity was not loaded: %+v", agent)
	}
	if idle := c.GetIdleAgents(); len(idle) != 1 || idle[0].AgentMailName != "BlueLake" {
		t.Fatalf("idle identity projection = %+v", idle)
	}
}

func TestEmitEvent_PublishesToEventsBus(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "emit-idle")
	c := New(session, "/tmp/test", nil, "TestAgent")

	eventsCh := make(chan events.BusEvent, 1)
	unsub := events.Subscribe("agent.idle", func(e events.BusEvent) {
		if e.EventSession() != session {
			return
		}
		select {
		case eventsCh <- e:
		default:
		}
	})
	defer unsub()

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 2,
		AgentType: "cc",
		Status:    robot.StateWaiting,
	}
	c.emitEvent(agent, robot.StateGenerating)

	select {
	case last := <-eventsCh:
		if last.EventType() != "agent.idle" {
			t.Fatalf("EventType=%q, want %q", last.EventType(), "agent.idle")
		}
		if last.EventSession() != session {
			t.Fatalf("EventSession=%q, want %q", last.EventSession(), session)
		}

		typed, ok := last.(busCoordinatorEvent)
		if !ok {
			t.Fatalf("event type=%T, want %T", last, busCoordinatorEvent{})
		}
		if typed.AgentID != "%0" {
			t.Fatalf("AgentID=%q, want %q", typed.AgentID, "%0")
		}
		if typed.PrevType != string(robot.StateGenerating) {
			t.Fatalf("PrevType=%q, want %q", typed.PrevType, string(robot.StateGenerating))
		}
		if typed.NewType != string(robot.StateWaiting) {
			t.Fatalf("NewType=%q, want %q", typed.NewType, string(robot.StateWaiting))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for agent.idle bus event")
	}
}

func TestStartStop(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "start-stop"), "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = 100 * time.Millisecond
	var calls atomic.Int32
	ticked := make(chan struct{})
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		if calls.Add(1) == 2 {
			close(ticked)
		}
		return nil, nil
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := c.Start(ctx)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait for the monitor loop to execute a tick after Start.
	select {
	case <-ticked:
	case <-time.After(2 * time.Second):
		c.Stop()
		t.Fatal("monitor loop did not tick")
	}

	// Verify Stop completes synchronously without hanging.
	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop hung")
	}
}

func TestAutoAssignCycleRunsAfterFreshMonitorUpdate(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "auto-assign-fresh"), t.TempDir(), nil, "TestAgent")
	c.config.PollInterval = MinPollInterval
	c.config.AutoAssign = true
	c.config.SendDigests = false

	var mu sync.Mutex
	monitorCalls := 0
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		mu.Lock()
		monitorCalls++
		mu.Unlock()
		return nil, nil
	}, nil)
	assignmentRan := make(chan int, 1)
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		mu.Lock()
		calls := monitorCalls
		mu.Unlock()
		select {
		case assignmentRan <- calls:
		default:
		}
		return nil, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer c.Stop()

	select {
	case calls := <-assignmentRan:
		if calls < 2 {
			t.Fatalf("assignment ran after %d monitor calls, want initial plus tick refresh", calls)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("auto-assignment cycle did not run")
	}
}

func TestStart_DoubleStartRejected(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "double-start"), "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = 100 * time.Millisecond
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("first Start failed: %v", err)
	}
	defer c.Stop()

	if err := c.Start(ctx); err == nil {
		t.Fatal("expected second Start to fail while coordinator is already running")
	}
}

func TestRunCyclePropagatesTopologyObservationFailure(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "topology-prop"), "/tmp/test", nil, "TestAgent")
	c.config.AutoAssign = false
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, errors.New("topology unavailable")
	}, nil)
	results, err := c.RunCycle(t.Context())
	if err == nil || !strings.Contains(err.Error(), "topology unavailable") {
		t.Fatalf("RunCycle() = %+v, %v; want topology observation error", results, err)
	}
	if results != nil {
		t.Fatalf("RunCycle results = %+v, want nil on observation failure", results)
	}
}

func TestMaintainAssignmentsCancelsCanonicalTopologyObservation(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	c := New(testSessionName(t, "maintenance-cancel"), t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c, func(ctx context.Context, session string) ([]tmux.PaneActivity, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil)
	c.workItemStatusFn = func(context.Context, string) (string, error) {
		t.Error("canceled observation continued into assignment maintenance")
		return "closed", nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.MaintainAssignments(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("canonical topology observation did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("maintenance cancellation error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("maintenance failed to cancel the canonical topology observation")
	}
}

func TestStartObservationFailureCanBeRetried(t *testing.T) {
	t.Parallel()
	var listPanes func(context.Context, string) ([]tmux.PaneActivity, error)
	listPanes = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, errors.New("initial topology unavailable")
	}

	c := New(testSessionName(t, "start-retry"), "/tmp/test", nil, "TestAgent")
	setTestMonitorObserver(c, func(ctx context.Context, session string) ([]tmux.PaneActivity, error) {
		return listPanes(ctx, session)
	}, nil)
	if err := c.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "initial topology unavailable") {
		t.Fatalf("first Start() error = %v, want initial observation failure", err)
	}

	listPanes = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("retry Start() failed: %v", err)
	}
	c.Stop()
}

func TestStopCancelsInFlightAssignmentAndAllowsRestart(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "cancel-assignment"), t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }, nil)
	c.config.PollInterval = MinPollInterval
	c.config.AutoAssign = true
	parent, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); c.Stop() })
	entered := make(chan struct{})
	exited := make(chan error, 1)
	c.assignWorkFn = func(ctx context.Context) ([]AssignmentResult, error) {
		close(entered)
		<-ctx.Done()
		exited <- ctx.Err()
		return nil, ctx.Err()
	}
	if err := c.Start(parent); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("assignment did not start")
	}
	stopped := make(chan struct{})
	go func() { c.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel and join the active assignment")
	}
	if err := <-exited; !errors.Is(err, context.Canceled) {
		t.Fatalf("assignment error = %v, want cancellation", err)
	}
	if parent.Err() != nil {
		t.Fatal("Stop canceled the caller's context")
	}
	restarted := make(chan error, 1)
	c.assignWorkFn = func(ctx context.Context) ([]AssignmentResult, error) {
		select {
		case restarted <- ctx.Err():
		default:
		}
		return nil, nil
	}
	if err := c.Start(parent); err != nil {
		t.Fatalf("restart failed: %v", err)
	}
	select {
	case err := <-restarted:
		if err != nil {
			t.Fatalf("restart reused the canceled run: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("restarted coordinator did not run assignments")
	}
	c.Stop()
}

func TestStopCancelsInitialObservation(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	var listPanes func(context.Context, string) ([]tmux.PaneActivity, error)
	listPanes = func(ctx context.Context, _ string) ([]tmux.PaneActivity, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := New(testSessionName(t, "cancel-startup"), t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c, func(ctx context.Context, session string) ([]tmux.PaneActivity, error) {
		return listPanes(ctx, session)
	}, nil)
	parent, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); c.Stop() })
	started := make(chan error, 1)
	go func() { started <- c.Start(parent) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("initial observation did not start")
	}
	stopped := make(chan struct{})
	go func() { c.Stop(); close(stopped) }()
	select {
	case err := <-started:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel the synchronous initial observation")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not join canceled startup")
	}
	if parent.Err() != nil {
		t.Fatal("Stop canceled the caller's context")
	}
	listPanes = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	if err := c.Start(parent); err != nil {
		t.Fatalf("restart after canceled startup failed: %v", err)
	}
	c.Stop()
}

func TestRunCycleCancellationDoesNotAdmitWork(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "cancel-before-admission"), t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }, nil)
	c.config.AutoAssign = true
	c.config.ConflictNotify = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
		cancel()
		return nil, nil
	}
	admitted := false
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		admitted = true
		return nil, nil
	}
	if _, err := c.RunCycle(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunCycle error = %v, want cancellation", err)
	}
	if admitted {
		t.Fatal("canceled conflict collection continued into work admission")
	}
}

func TestSendDigestCancellationStopsCollectionBeforeSending(t *testing.T) {
	// Keep triage independent of host tools; cancellation must reach the real
	// Agent Mail resource request used to prepare the outgoing digest.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	entered := make(chan struct{}, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		var rpc agentmail.JSONRPCRequest
		if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
			t.Errorf("decode Agent Mail request: %v", err)
			return
		}
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			t.Errorf("drain Agent Mail request: %v", err)
			return
		}
		if rpc.Method != "resources/read" {
			t.Errorf("unexpected mutation or fallback after digest cancellation: %s", rpc.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		entered <- struct{}{}
		<-req.Context().Done()
	}))
	t.Cleanup(server.Close)
	client := agentmail.NewClient(agentmail.WithBaseURL(server.URL))
	c := New("cancel-digest", t.TempDir(), client, "Coordinator")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	completed := make(chan error, 1)
	go func() { completed <- c.SendDigest(ctx, c.GenerateDigest(ctx)) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("digest reservation collection did not start")
	}
	cancel()
	select {
	case err := <-completed:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SendDigest error = %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("digest ignored cancellation while collecting reservations")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("digest made %d requests, want only the canceled resource read", got)
	}
}

// Stop must reach the actual tmux subprocess, including the observations
// that run after the canonical session monitor completed its own snapshot.
func TestStopCancelsAutomaticActionTmuxProbes(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("subprocess fixture requires a POSIX shell")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	if !isIsolatedCoordTestChild() {
		t.Parallel()
	}

	for _, probe := range []string{"rotation-list", "rotation-capture", "rotation-age", "nudge-list", "nudge-capture"} {
		t.Run(probe, func(t *testing.T) {
			if runIsolatedCoordTest(t) {
				return
			}
			originalClient := tmux.DefaultClient
			t.Cleanup(func() {
				tmux.DefaultClient = originalClient
			})
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			binDir := t.TempDir()
			marker := filepath.Join(binDir, "started")
			t.Setenv("NTM_COORDINATOR_PROBE_STARTED", marker)
			script := "#!/bin/sh\nprintf ready > \"$NTM_COORDINATOR_PROBE_STARTED\"\nexec " + tmux.ShellQuote(sleepPath) + " 30\n"
			if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			tmux.DefaultClient = tmux.NewClient("cancellation-probe.invalid")
			client := agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1"))
			c := New("cancel-"+probe, t.TempDir(), client, "Coordinator")
			setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }, nil)
			c.config.PollInterval = MinPollInterval
			c.config.AutoAssign = true
			var mutations atomic.Int32
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				mutations.Add(1)
				return nil, nil
			}
			if strings.HasPrefix(probe, "rotation-") {
				c.config.RotationUsageThreshold = 99
				c.rotation = newRotationChecker(c.session, c.projectKey, c.config, nil)
				c.rotation.enqueue = func(string, string, float64, []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation {
					mutations.Add(1)
					return nil
				}
				if probe != "rotation-list" {
					c.rotation.getPanes = func(context.Context, string) ([]tmux.Pane, error) {
						return []tmux.Pane{ompPane("%5", c.session+"__omp_1")}, nil
					}
				}
				if probe == "rotation-age" {
					c.rotation.restartSessionAge = time.Hour
					c.rotation.capturePane = func(context.Context, string, int) (string, error) {
						return ompGaugeCapture("", "20%"), nil
					}
				}
			} else {
				c.config.MailNudge = true
				c.mailNudge = newMailNudgeChecker(c.session, c.projectKey, c.config, client)
				if probe == "nudge-capture" {
					c.mailNudge.getPanes = func(context.Context, string) ([]tmux.Pane, error) {
						return []tmux.Pane{ccPane("%5", c.session+"__cc_1")}, nil
					}
					c.mailNudge.agentLookup = func() func(string, string) (string, bool) {
						return func(string, string) (string, bool) { return "BlueLake", true }
					}
					c.mailNudge.fetchInbox = func(context.Context, agentmail.FetchInboxOptions) ([]agentmail.InboxMessage, error) {
						return []agentmail.InboxMessage{{}}, nil
					}
					c.mailNudge.lastNudgeAt = func(string) (time.Time, bool, error) { return time.Time{}, false, nil }
					c.mailNudge.claimNudge = func(string, string, time.Time, *time.Time) (bool, error) {
						mutations.Add(1)
						return true, nil
					}
					c.mailNudge.dispatch = func(context.Context, []tmux.Pane, tmux.Pane, string) error {
						mutations.Add(1)
						return nil
					}
				}
			}
			parent, cancel := context.WithCancel(t.Context())
			t.Cleanup(func() {
				cancel()
				c.Stop()
			})
			if err := c.Start(parent); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("automatic action did not reach its tmux subprocess")
				}
				time.Sleep(5 * time.Millisecond)
			}
			stopped := make(chan struct{})
			go func() {
				c.Stop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("Stop failed to cancel the automatic action's tmux subprocess")
			}
			if got := mutations.Load(); got != 0 {
				t.Fatalf("canceled observation admitted %d later mutations", got)
			}
			if parent.Err() != nil {
				t.Fatal("Stop canceled the parent context")
			}
		})
	}
}

func TestStop_WaitsForInFlightMonitorCycle(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "stop-in-flight"), "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = MinPollInterval
	c.config.SendDigests = false

	var calls int
	blocked := make(chan struct{})
	release := make(chan struct{})

	setTestMonitorObserver(c, func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
		calls++
		if calls == 1 {
			return nil, nil
		}
		close(blocked)
		<-release
		return nil, nil
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("monitor loop did not enter blocked update cycle")
	}

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned before blocked monitor cycle was released")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not wait for blocked monitor cycle to finish")
	}
}

func TestStop_WaitsForConcurrentStartInitialization(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "stop-concurrent-start"), "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = time.Hour
	c.config.SendDigests = false

	blocked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once

	setTestMonitorObserver(c, func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
		close(blocked)
		<-release
		return nil, nil
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer releaseOnce.Do(func() { close(release) })

	startDone := make(chan error, 1)
	go func() {
		startDone <- c.Start(ctx)
	}()

	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not reach initial update")
	}

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned before concurrent Start finished initializing")
	case <-time.After(50 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case err := <-startDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v, want cancellation after joined initialization", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not finish after releasing initial update")
	}

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not wait for coordinator startup to finish")
	}
}

func TestSendDigestConfirmsDeliveryOfTheDisplayedSnapshot(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"delivered", "canonical identities", "empty", "wrong project", "wrong recipient", "wrong body"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			digest := DigestSummary{Session: "release", GeneratedAt: time.Unix(1000, 0), AgentCount: 3}
			project := t.TempDir()
			requestProject := project
			if mode == "canonical identities" {
				requestProject = filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(project, requestProject); err != nil {
					t.Skipf("cannot create project alias: %v", err)
				}
			}
			coord := New(digest.Session, requestProject, nil, "BlueLake")
			wantBody := coord.formatDigestMarkdown(digest)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var rpc struct {
					ID     any `json:"id"`
					Params struct {
						Name string            `json:"name"`
						Args agentmail.Message `json:"arguments"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
					t.Errorf("decode send: %v", err)
				}
				args := rpc.Params.Args
				if rpc.Params.Name != "send_message" || args.BodyMD != wantBody || len(args.To) != 1 || args.To[0] != coord.config.HumanAgent {
					t.Errorf("unexpected digest request: %s body=%q recipients=%v", rpc.Params.Name, args.BodyMD, args.To)
				}
				args.ID, args.From = 123, coord.agentName
				result := agentmail.SendResult{Count: 1, Deliveries: []agentmail.MessageDelivery{{Project: project, Payload: &args}}}
				switch mode {
				case "canonical identities":
					args.From = strings.ToLower(args.From)
					args.To[0] = strings.ToUpper(args.To[0])
				case "empty":
					result = agentmail.SendResult{}
				case "wrong project":
					result.Deliveries[0].Project = project + "-different"
				case "wrong recipient":
					args.To = []string{"OtherRecipient"}
				case "wrong body":
					args.BodyMD = "different snapshot"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
			}))
			defer server.Close()
			coord.mailClient = agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
			err := coord.SendDigest(t.Context(), digest)
			delivered := mode == "delivered" || mode == "canonical identities"
			if (err == nil) != delivered || requests.Load() != 1 {
				t.Fatalf("digest send returned %v after %d requests", err, requests.Load())
			}
			select {
			case event := <-coord.events:
				if !delivered || event.Type != EventDigestSent || event.Details["message_id"] != 123 {
					t.Fatalf("unexpected send event: %+v", event)
				}
			default:
				if delivered {
					t.Fatal("confirmed delivery did not emit its receipt")
				}
			}
		})
	}
}

func TestGenerateDigest(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	c.mu.Lock()
	c.agents["%0"] = &AgentState{
		PaneID:       "%0",
		PaneIndex:    0,
		AgentType:    "cc",
		Status:       robot.StateWaiting,
		ContextUsage: 50,
		Healthy:      true,
	}
	c.agents["%1"] = &AgentState{
		PaneID:        "%1",
		PaneIndex:     1,
		AgentType:     "cod",
		Status:        robot.StateError,
		ContextUsage:  90,
		ContextSource: status.ContextSourceGauge,
		Healthy:       false,
	}
	c.mu.Unlock()

	digest := c.GenerateDigest(t.Context())

	if digest.Session != "test-session" {
		t.Errorf("expected session 'test-session', got %q", digest.Session)
	}
	if digest.AgentCount != 2 {
		t.Errorf("expected AgentCount 2, got %d", digest.AgentCount)
	}
	if digest.IdleCount != 1 {
		t.Errorf("expected IdleCount 1, got %d", digest.IdleCount)
	}
	if digest.ErrorCount != 1 {
		t.Errorf("expected ErrorCount 1, got %d", digest.ErrorCount)
	}
	if !slices.Contains(digest.Alerts, "Agent 1 (cod) in error state") || !slices.Contains(digest.Alerts, "Agent 1 (cod) context at 90%") {
		t.Errorf("alerts = %q, want the error state and the 90%% gauge reading", digest.Alerts)
	}
}

// The digest read Status.ContextUsage directly, so it listed a Claude Code
// pane that reports nothing as "0%", and one that had printed its low-context
// warning as "0%" with no alert (bd-c9zvh). It now says which is which, in the
// alerts, the mailed markdown and the JSON agent statuses.
func TestDigestDescribesContextByWhatTheAgentReported(t *testing.T) {
	t.Parallel()
	c := New(testSessionName(t, "context-digest"), t.TempDir(), nil, "Coordinator")
	observeMixedContextSwarm(t, c, 40)
	digest := c.GenerateDigest(t.Context())

	// The warning certifies usage strictly above 80%: at least 81% (bd-1j9to).
	wantAlert := "Agent 3 (cc) printed a low-context warning (no gauge; at least 81% used)"
	if !slices.Contains(digest.Alerts, wantAlert) {
		t.Errorf("alerts = %q, want %q", digest.Alerts, wantAlert)
	}
	for _, alert := range digest.Alerts {
		if strings.HasPrefix(alert, "Agent 2 ") && strings.Contains(alert, "context") {
			t.Errorf("alert %q describes the context of a pane that reported none", alert)
		}
	}

	body := c.formatDigestMarkdown(digest)
	for _, row := range []string{
		"| 1 | cod | WAITING | 60% |",
		"| 2 | cc | WAITING | unknown |",
		"| 3 | cc | WAITING | >=81% (warning) |",
	} {
		if !strings.Contains(body, row) {
			t.Errorf("digest markdown lacks row %q:\n%s", row, body)
		}
	}
	if strings.Contains(body, "| 0% |") {
		t.Errorf("digest markdown presents an unreported context as 0%%:\n%s", body)
	}

	encoded, err := json.Marshal(digest.AgentStatuses)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"context_source":"gauge"`, `"context_source":"warning"`} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("digest agent statuses %s lack %s", encoded, want)
		}
	}
	if got := strings.Count(string(encoded), `"context_source"`); got != 2 {
		t.Errorf("digest agent statuses carry %d context sources, want 2 (none for the pane that reported nothing): %s", got, encoded)
	}
}

func TestFormatDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		d        time.Duration
		expected string
	}{
		{30 * time.Second, "30s"},
		{90 * time.Second, "1m"},
		{3600 * time.Second, "1h0m"},
		{3660 * time.Second, "1h1m"},
	}

	for _, tt := range tests {
		result := formatDuration(tt.d)
		if result != tt.expected {
			t.Errorf("formatDuration(%v) = %q, expected %q", tt.d, result, tt.expected)
		}
	}
}

// =============================================================================
// mapStatusToRobotState tests
// =============================================================================

func TestMapStatusToRobotState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input status.AgentState
		want  robot.AgentState
	}{
		{"idle maps to waiting", status.StateIdle, robot.StateWaiting},
		{"working maps to generating", status.StateWorking, robot.StateGenerating},
		{"error maps to error", status.StateError, robot.StateError},
		{"unknown maps to unknown", status.StateUnknown, robot.StateUnknown},
		{"arbitrary string maps to unknown", status.AgentState("something_else"), robot.StateUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mapStatusToRobotState(tt.input)
			if got != tt.want {
				t.Errorf("mapStatusToRobotState(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// =============================================================================
// formatDigestMarkdown tests
// =============================================================================

func TestFormatDigestMarkdown(t *testing.T) {
	t.Parallel()

	c := New("my-session", "/tmp/test", nil, "OrangeFox")

	now := time.Now()
	digest := DigestSummary{
		Session:     "my-session",
		GeneratedAt: now,
		AgentCount:  3,
		ActiveCount: 2,
		IdleCount:   1,
		ErrorCount:  0,
		AgentStatuses: []AgentDigestStatus{
			{PaneIndex: 0, AgentType: "cc", Status: "generating", ContextUsage: 45.0},
			{PaneIndex: 1, AgentType: "cod", Status: "waiting", ContextUsage: 30.0, IdleFor: "5m"},
			{PaneIndex: 2, AgentType: "gmi", Status: "generating", ContextUsage: 60.0},
		},
	}

	body := c.formatDigestMarkdown(digest)

	checks := []string{
		"# Session Digest: my-session",
		"**Total Agents:** 3",
		"**Active:** 2",
		"**Idle:** 1",
		"## Agent Status",
		"| Pane | Type | Status | Context | Idle For |",
		"OrangeFox",
		"cc",
		"cod",
		"gmi",
		"5m",
	}
	for _, want := range checks {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q", want)
		}
	}

	// No errors, so should NOT contain the error emoji line
	if strings.Contains(body, "⚠️") {
		t.Error("expected no error warning emoji when ErrorCount is 0")
	}
}

func TestFormatDigestMarkdown_WithErrors(t *testing.T) {
	t.Parallel()

	c := New("err-session", "/tmp/test", nil, "CoordBot")

	digest := DigestSummary{
		Session:     "err-session",
		GeneratedAt: time.Now(),
		AgentCount:  2,
		ActiveCount: 0,
		IdleCount:   1,
		ErrorCount:  1,
		AgentStatuses: []AgentDigestStatus{
			{PaneIndex: 0, AgentType: "cc", Status: "error", ContextUsage: 90.0},
		},
		Alerts: []string{"Agent 0 (cc) in error state", "Agent 0 (cc) context at 90%"},
	}

	body := c.formatDigestMarkdown(digest)

	// Verify error count appears with warning
	if !strings.Contains(body, "**Errors:** 1 ⚠️") {
		t.Error("expected error count with warning emoji")
	}

	// Verify alerts section present
	if !strings.Contains(body, "## Alerts") {
		t.Error("expected Alerts section")
	}
	if !strings.Contains(body, "Agent 0 (cc) in error state") {
		t.Error("expected error alert text")
	}
}

func TestEmitEvent_AgentBusy(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "emit-busy")
	c := New(session, "/tmp/test", nil, "TestAgent")

	found := make(chan struct{}, 1)
	unsub := events.Subscribe("agent.busy", func(e events.BusEvent) {
		if e.EventSession() != session {
			return
		}
		select {
		case found <- struct{}{}:
		default:
		}
	})
	defer unsub()

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateGenerating,
	}
	c.emitEvent(agent, robot.StateWaiting)

	select {
	case <-found:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for agent.busy bus event")
	}
}

func TestEmitEvent_AgentError(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateError,
	}
	// Should emit agent.error event (channel event)
	c.emitEvent(agent, robot.StateWaiting)

	select {
	case ev := <-c.events:
		if ev.Type != EventAgentError {
			t.Errorf("expected EventAgentError, got %v", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for error event")
	}
}

func TestEmitEvent_AgentRecovered(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "emit-recovered")
	c := New(session, "/tmp/test", nil, "TestAgent")

	found := make(chan struct{}, 1)
	unsub := events.Subscribe("agent.recovered", func(e events.BusEvent) {
		if e.EventSession() != session {
			return
		}
		select {
		case found <- struct{}{}:
		default:
		}
	})
	defer unsub()

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateStalled, // Not Waiting/Generating/Thinking/Error
	}
	// Previous was error, now stalled → recovered (not caught by earlier cases)
	c.emitEvent(agent, robot.StateError)

	select {
	case <-found:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for agent.recovered bus event")
	}
}

func TestEmitEvent_AgentRecoveredTakesPrecedenceOverIdle(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateWaiting,
	}

	c.emitEvent(agent, robot.StateError)

	select {
	case ev := <-c.events:
		if ev.Type != EventAgentRecovered {
			t.Fatalf("expected EventAgentRecovered, got %v", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for recovered event")
	}
}

func TestEmitEvent_NoEventForSameStatus(t *testing.T) {
	t.Parallel()
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateWaiting,
	}
	// Same status → default case → no event
	c.emitEvent(agent, robot.StateWaiting)

	select {
	case <-c.events:
		t.Error("should not emit event for same status")
	case <-time.After(50 * time.Millisecond):
		// Expected: no event
	}
}

func TestFormatDigestMarkdown_IdleForDash(t *testing.T) {
	t.Parallel()

	c := New("test-session", "/tmp/test", nil, "Bot")

	digest := DigestSummary{
		Session:     "test-session",
		GeneratedAt: time.Now(),
		AgentStatuses: []AgentDigestStatus{
			{PaneIndex: 0, AgentType: "cc", Status: "generating", ContextUsage: 50.0, IdleFor: ""},
		},
	}

	body := c.formatDigestMarkdown(digest)

	// Empty IdleFor should render as "-"
	if !strings.Contains(body, "| - |") {
		t.Error("expected '-' for empty IdleFor in table")
	}
}

// bd-c9wr1: GenerateDigest must produce byte-stable JSON across
// repeated calls against the same state. Pre-fix the c.agents map
// iteration was randomized and two calls returned different
// AgentStatuses orderings — sibling of bd-aj2qv (evidencebudget).
func TestGenerateDigest_StableOrderingAcrossCalls(t *testing.T) {
	t.Parallel()
	c := New("s", "/tmp/test", nil, "Agent")
	c.mu.Lock()
	for i, paneID := range []string{"%0", "%1", "%2", "%3", "%4"} {
		// A gauge reading, so each agent raises a context alert as well as
		// an error alert and the Alerts ordering covers both.
		c.agents[paneID] = &AgentState{
			PaneID:        paneID,
			PaneIndex:     i,
			AgentType:     "cc",
			Status:        robot.StateError,
			ContextUsage:  90,
			ContextSource: status.ContextSourceGauge,
		}
	}
	c.mu.Unlock()

	var prev string
	const iterations = 50
	for i := 0; i < iterations; i++ {
		d := c.GenerateDigest(t.Context())
		// Marshal both order-sensitive slices to a single byte sequence
		// so any drift in either is caught.
		b1, _ := json.Marshal(d.AgentStatuses)
		b2, _ := json.Marshal(d.Alerts)
		current := string(b1) + "|" + string(b2)
		if i == 0 {
			prev = current
			continue
		}
		if current != prev {
			t.Fatalf("digest drifted on call %d:\nprev: %s\nnow:  %s", i, prev, current)
		}
	}
}

// bd-gn576: PaneIndex can collide (e.g. panes in different windows), so
// sorting by PaneIndex alone still leaves map-order drift across calls.
// Tie-break by PaneID to keep byte-stable output in collision cases too.
func TestGenerateDigest_StableOrderingAcrossCalls_PaneIndexCollision(t *testing.T) {
	t.Parallel()
	c := New("s", "/tmp/test", nil, "Agent")
	c.mu.Lock()
	for paneID, paneIndex := range map[string]int{
		"%4": 1,
		"%2": 0,
		"%1": 0,
		"%3": 1,
	} {
		c.agents[paneID] = &AgentState{
			PaneID:       paneID,
			PaneIndex:    paneIndex,
			AgentType:    "cc",
			Status:       robot.StateError,
			ContextUsage: 90,
		}
	}
	c.mu.Unlock()

	var prev string
	const iterations = 50
	for i := 0; i < iterations; i++ {
		d := c.GenerateDigest(t.Context())
		b, _ := json.Marshal(d.AgentStatuses)
		current := string(b)
		if i == 0 {
			prev = current
			continue
		}
		if current != prev {
			t.Fatalf("digest drifted on call %d:\nprev: %s\nnow:  %s", i, prev, current)
		}
	}
}

// bd-usgd8: pane index collisions were sorted by PaneID tie-breaker, but if
// PaneID is empty/non-unique the comparator treated distinct entries as equal
// and preserved map-iteration drift. Keep ordering byte-stable with additional
// tie-breakers.
func TestGenerateDigest_StableOrderingAcrossCalls_EmptyPaneIDCollision(t *testing.T) {
	t.Parallel()
	c := New("s", "/tmp/test", nil, "Agent")
	c.mu.Lock()
	for paneKey, payload := range map[string]struct {
		index int
		typ   string
		stat  robot.AgentState
		ctx   float64
		task  string
	}{
		"%a": {index: 0, typ: "gmi", stat: robot.StateError, ctx: 80, task: "x"},
		"%b": {index: 0, typ: "cc", stat: robot.StateWaiting, ctx: 60, task: "y"},
		"%c": {index: 1, typ: "cod", stat: robot.StateGenerating, ctx: 40, task: "z"},
		"%d": {index: 1, typ: "cc", stat: robot.StateWaiting, ctx: 20, task: "w"},
	} {
		c.agents[paneKey] = &AgentState{
			PaneID:       "", // force collision on legacy tie-break key
			PaneIndex:    payload.index,
			AgentType:    payload.typ,
			Status:       payload.stat,
			ContextUsage: payload.ctx,
			CurrentTask:  payload.task,
		}
	}
	c.mu.Unlock()

	const iterations = 60
	var prev string
	for i := 0; i < iterations; i++ {
		d := c.GenerateDigest(t.Context())
		b, _ := json.Marshal(d.AgentStatuses)
		current := string(b)
		if i == 0 {
			prev = current
			continue
		}
		if current != prev {
			t.Fatalf("digest drifted on call %d:\nprev: %s\nnow:  %s", i, prev, current)
		}
	}
}

func TestGenerateDigest_StableOrderingAcrossCalls_AllSortFieldsCollide(t *testing.T) {
	t.Parallel()
	c := New("s", "/tmp/test", nil, "Agent")
	c.mu.Lock()
	for _, paneKey := range []string{"%z", "%a", "%m"} {
		c.agents[paneKey] = &AgentState{
			PaneID:       "",
			PaneIndex:    0,
			AgentType:    "cc",
			Status:       robot.StateWaiting,
			ContextUsage: 50,
			CurrentTask:  "same",
		}
	}
	c.mu.Unlock()

	const iterations = 80
	var prev string
	for i := 0; i < iterations; i++ {
		d := c.GenerateDigest(t.Context())
		b, _ := json.Marshal(d.AgentStatuses)
		current := string(b)
		if i == 0 {
			prev = current
			continue
		}
		if current != prev {
			t.Fatalf("digest drifted on call %d with full-field collision:\nprev: %s\nnow:  %s", i, prev, current)
		}
	}
}

// Auto-assign scoring reads each agent's Profile and Reservations, and the
// digest and coordinator status read CurrentTask, but Observe built AgentState
// without any of them, so persona routing, the reservation penalty and the
// current task were all inert (bd-6uy7e). Build the coordinator with its
// production constructor over a real Agent Mail client, observe the session,
// and score work the way AssignWork does.
func TestObserveFeedsPersonaReservationsAndCurrentTaskIntoScoring(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "observe-facts")
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o700); err != nil {
		t.Fatal(err)
	}
	personas := "[[personas]]\nname = \"tester\"\nagent_type = \"claude\"\ntags = [\"testing\"]\n"
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm", "personas.toml"), []byte(personas), 0o600); err != nil {
		t.Fatal(err)
	}

	// Spawn titles a persona pane <session>__cc_<n>_<persona>; tmux parses
	// the persona name into the pane variant.
	personaPane, reservedPane, busyPane := testPaneID(t), testPaneID(t), testPaneID(t)
	personaTitle, reservedTitle, busyTitle := session+"__cc_1_tester", session+"__cc_2", session+"__cc_3"
	registry := agentmail.NewSessionAgentRegistry(session, projectDir)
	registry.AddAgent(personaTitle, personaPane, "BlueLake")
	registry.AddAgent(reservedTitle, reservedPane, "GreenCastle")
	registry.AddAgent(busyTitle, busyPane, "RedStone")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("save pane registry: %v", err)
	}

	now := time.Now().UTC()
	store := assignmentstore.NewStore(session)
	store.Assignments["bd-busy"] = &assignmentstore.Assignment{
		BeadID: "bd-busy", BeadTitle: "In flight", Pane: 3, AgentType: "cc", AgentName: "RedStone",
		Status: assignmentstore.StatusWorking, AssignedAt: now.Add(-time.Hour),
		DispatchTarget: busyPane, OccupancyKey: busyPane,
	}
	// A newer generation that already finished and is only releasing its
	// leases still occupies the pane, but it is not the pane's current work.
	store.Assignments["bd-finished"] = &assignmentstore.Assignment{
		BeadID: "bd-finished", BeadTitle: "Done", Pane: 3, AgentType: "cc", AgentName: "RedStone",
		Status: assignmentstore.StatusCompleted, AssignedAt: now.Add(-time.Minute),
		ClearState: assignmentstore.ClearStateReservationReleasing, DispatchTarget: busyPane, OccupancyKey: busyPane,
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed assignment ledger: %v", err)
	}

	future := agentmail.FlexTime{Time: now.Add(time.Hour)}
	server := fakeAgentMailReservations(t, []agentmail.FileReservation{
		{ID: 1, ProjectID: 1, AgentName: "GreenCastle", PathPattern: "internal/robot/*.go", Exclusive: true, ExpiresTS: future},
		{ID: 2, ProjectID: 1, AgentName: "GreenCastle", PathPattern: "internal/robot/*.go", Exclusive: true, ExpiresTS: future},
		// Released and expired leases are no longer held.
		{ID: 3, ProjectID: 1, AgentName: "BlueLake", PathPattern: "docs/**", Exclusive: true, ExpiresTS: future,
			ReleasedTS: &agentmail.FlexTime{Time: now.Add(-time.Minute)}},
		{ID: 4, ProjectID: 1, AgentName: "BlueLake", PathPattern: "README.md", Exclusive: true,
			ExpiresTS: agentmail.FlexTime{Time: now.Add(-time.Minute)}},
	})
	t.Cleanup(server.Close)

	c := New(session, projectDir, agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/")), "Coordinator")
	setTestMonitorObserver(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
		idleSince := time.Now().Add(-time.Minute)
		return []tmux.PaneActivity{
			{Pane: tmux.Pane{ID: personaPane, Index: 1, Title: personaTitle, Type: tmux.AgentClaude, Variant: "tester"}, LastActivity: idleSince},
			{Pane: tmux.Pane{ID: reservedPane, Index: 2, Title: reservedTitle, Type: tmux.AgentClaude}, LastActivity: idleSince},
			{Pane: tmux.Pane{ID: busyPane, Index: 3, Title: busyTitle, Type: tmux.AgentClaude}, LastActivity: idleSince},
		}, nil
	}, func(context.Context, string) (string, error) { return idleCapture, nil })

	if err := c.Observe(t.Context()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	agents := c.GetAgents()
	personaAgent, reservedAgent, busyAgent := agents[personaPane], agents[reservedPane], agents[busyPane]
	if personaAgent == nil || reservedAgent == nil || busyAgent == nil {
		t.Fatalf("observation lost a pane: %+v", agents)
	}
	if personaAgent.Profile == nil || personaAgent.Profile.Name != "tester" || reservedAgent.Profile != nil || busyAgent.Profile != nil {
		t.Fatalf("profiles = %v/%v/%v, want only the persona pane to carry tester", personaAgent.Profile, reservedAgent.Profile, busyAgent.Profile)
	}
	if !slices.Equal(reservedAgent.Reservations, []string{"internal/robot/*.go"}) || personaAgent.Reservations != nil {
		t.Fatalf("reservations = %q (GreenCastle) and %q (BlueLake), want GreenCastle's one held pattern only", reservedAgent.Reservations, personaAgent.Reservations)
	}
	if busyAgent.CurrentTask != "bd-busy" || personaAgent.CurrentTask != "" || reservedAgent.CurrentTask != "" {
		t.Fatalf("current tasks = %q/%q/%q, want bd-busy on the busy pane only", personaAgent.CurrentTask, reservedAgent.CurrentTask, busyAgent.CurrentTask)
	}

	// The candidate set and scoring calls AssignWork makes after observing.
	candidates, err := filterOccupiedAgents(c.getAssignmentCandidates(), store.ListActive())
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 {
		t.Fatalf("assignment candidates = %d, want the two unoccupied idle panes", len(candidates))
	}
	rec := bv.TriageRecommendation{
		ID: "bd-tests", Title: "Add regression tests for internal/robot/health.go",
		Type: "task", Status: "open", Priority: 2, Score: 0.5,
	}
	cfg := DefaultScoreConfig()
	cfg.LabelAgentTypes = c.labelAgentTypes
	breakdowns := make(map[string]AssignmentScoreBreakdown, len(candidates))
	contextUsages := planAgentContextUsages(candidates)
	for i, candidate := range candidates {
		breakdowns[candidate.PaneID] = scoreAssignment(candidate, &rec, cfg, nil, contextUsages[i]).ScoreBreakdown
	}
	if got := breakdowns[personaPane]; got.ProfileTagBonus <= 0 || got.FileOverlapPenalty != 0 {
		t.Fatalf("persona pane breakdown = %+v, want a profile tag bonus and no reservation penalty", got)
	}
	if got := breakdowns[reservedPane]; got.ProfileTagBonus != 0 || got.FileOverlapPenalty <= 0 {
		t.Fatalf("reserved pane breakdown = %+v, want a reservation penalty and no profile bonus", got)
	}
	selected := ScoreAndSelectAssignments(candidates, []bv.TriageRecommendation{rec}, cfg, nil)
	if len(selected) != 1 || selected[0].Agent.PaneID != personaPane {
		t.Fatalf("selected %+v, want the testing bead routed to the tester persona pane %s", selected, personaPane)
	}

	// The digest and coordinator status report the busy pane's task.
	digest := c.generateAgentDigest()
	reported := ""
	for _, row := range digest.AgentStatuses {
		if row.PaneID == busyPane {
			reported = row.Task
		}
	}
	if reported != "bd-busy" {
		t.Fatalf("digest task for %s = %q, want bd-busy: %+v", busyPane, reported, digest.AgentStatuses)
	}
	statusJSON, err := json.Marshal(c.GetAgents()[busyPane])
	if err != nil || !strings.Contains(string(statusJSON), `"current_task":"bd-busy"`) {
		t.Fatalf("coordinator status agent = %s (%v), want current_task bd-busy", statusJSON, err)
	}
}

// An unreadable reservation inventory is unknown, not empty: Observe must not
// keep reporting the previous cycle's reservations as current.
func TestObserveDropsReservationsWhenInventoryIsUnreadable(t *testing.T) {
	t.Parallel()
	c, _, client := newAssignmentHeartbeatTestCoordinator(t)
	if err := c.Observe(t.Context()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	want := []string{"internal/a.go", "internal/b.go", "other.go"}
	if got := c.GetAgents()["%94"].Reservations; !slices.Equal(got, want) {
		t.Fatalf("reservations = %q, want %q", got, want)
	}
	client.inventoryErr = errors.New("agent mail unavailable")
	if err := c.Observe(t.Context()); err != nil {
		t.Fatalf("Observe with unreadable inventory: %v", err)
	}
	if got := c.GetAgents()["%94"].Reservations; got != nil {
		t.Fatalf("unreadable inventory reported stale reservations %q", got)
	}
}
