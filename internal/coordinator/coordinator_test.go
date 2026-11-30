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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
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
	origGetPanesWithActivity := getPanesWithActivity
	origCaptureForHealthCheckWithCtx := captureForHealthCheckWithCtx
	t.Cleanup(func() {
		getPanesWithActivity = origGetPanesWithActivity
		captureForHealthCheckWithCtx = origCaptureForHealthCheckWithCtx
	})

	lastActivity := time.Now().Add(-1 * time.Minute).UTC()
	getPanesWithActivity = func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
		return []tmux.PaneActivity{
			{
				Pane: tmux.Pane{
					ID:    "%0",
					Index: 0,
					Title: "test-session__cc_1",
					Type:  tmux.AgentClaude,
				},
				LastActivity: lastActivity,
			},
		}, nil
	}
	captureForHealthCheckWithCtx = func(ctx context.Context, paneID string) (string, error) {
		return "", errors.New("capture failed")
	}

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.monitor = NewAgentMonitor(c.session, nil, c.projectKey)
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
	origGetPanesWithActivity := getPanesWithActivity
	origCaptureForHealthCheckWithCtx := captureForHealthCheckWithCtx
	t.Cleanup(func() {
		getPanesWithActivity = origGetPanesWithActivity
		captureForHealthCheckWithCtx = origCaptureForHealthCheckWithCtx
	})

	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, errors.New("topology failed")
	}
	captureForHealthCheckWithCtx = func(context.Context, string) (string, error) {
		t.Fatal("capture must not run after topology failure")
		return "", nil
	}

	priorObservedAt := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	priorUpdate := priorObservedAt.Add(-time.Second)
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.monitor = NewAgentMonitor(c.session, nil, c.projectKey)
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
	origGetPanesWithActivity := getPanesWithActivity
	origCaptureForHealthCheckWithCtx := captureForHealthCheckWithCtx
	t.Cleanup(func() {
		getPanesWithActivity = origGetPanesWithActivity
		captureForHealthCheckWithCtx = origCaptureForHealthCheckWithCtx
	})

	lastActivity := time.Now().Add(-time.Minute).UTC()
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return []tmux.PaneActivity{
			{Pane: tmux.Pane{ID: "%2", Index: 2, Title: "test-session__cc_2", Type: tmux.AgentClaude}, LastActivity: lastActivity},
			{Pane: tmux.Pane{ID: "%1", Index: 1, Title: "test-session__cc_1", Type: tmux.AgentClaude}, LastActivity: lastActivity},
		}, nil
	}
	captureForHealthCheckWithCtx = func(_ context.Context, paneID string) (string, error) {
		if paneID == "%1" {
			return "completed\n────────────\n❯ \n────────────", nil
		}
		return "processing a long task\n✻ Churning… (ctrl+c to interrupt · 4s)\n────────────\n❯ \n────────────", nil
	}

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.IdleThreshold = 0
	c.monitor = NewAgentMonitor(c.session, nil, c.projectKey)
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
	t.Setenv("HOME", t.TempDir())
	projectKey := t.TempDir()
	const session = "registry-identity-session"
	const paneID = "%17"
	const paneTitle = "registry-identity-session__cod_1"
	registry := agentmail.NewSessionAgentRegistry(session, projectKey)
	registry.AddAgent(paneTitle, paneID, "BlueLake")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("SaveSessionAgentRegistry: %v", err)
	}

	originalGetPanes := getPanesWithActivity
	originalCapture := captureForHealthCheckWithCtx
	t.Cleanup(func() {
		getPanesWithActivity = originalGetPanes
		captureForHealthCheckWithCtx = originalCapture
	})
	lastActivity := time.Now().Add(-time.Minute).UTC()
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return []tmux.PaneActivity{{
			Pane:         tmux.Pane{ID: paneID, Index: 1, Title: paneTitle, Type: tmux.AgentCodex},
			LastActivity: lastActivity,
		}}, nil
	}
	captureForHealthCheckWithCtx = func(context.Context, string) (string, error) {
		return "completed\n────────────\n› \n────────────", nil
	}

	c := New(session, projectKey, nil, "TestAgent")
	c.config.IdleThreshold = 0
	c.monitor = NewAgentMonitor(session, nil, projectKey)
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
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	var (
		mu         sync.Mutex
		eventsSeen []events.BusEvent
	)
	unsub := events.Subscribe("agent.idle", func(e events.BusEvent) {
		mu.Lock()
		eventsSeen = append(eventsSeen, e)
		mu.Unlock()
	})
	defer unsub()

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 2,
		AgentType: "cc",
		Status:    robot.StateWaiting,
	}
	c.emitEvent(agent, robot.StateGenerating)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(eventsSeen)
		var last events.BusEvent
		if n > 0 {
			last = eventsSeen[n-1]
		}
		mu.Unlock()

		if last != nil {
			if last.EventType() != "agent.idle" {
				t.Fatalf("EventType=%q, want %q", last.EventType(), "agent.idle")
			}
			if last.EventSession() != "test-session" {
				t.Fatalf("EventSession=%q, want %q", last.EventSession(), "test-session")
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
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("timeout waiting for agent.idle bus event")
}

func TestStartStop(t *testing.T) {
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := c.Start(ctx)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Give the monitor loop a moment to start
	time.Sleep(50 * time.Millisecond)

	c.Stop()

	// Verify stop completed without hanging
	time.Sleep(50 * time.Millisecond)
}

func TestAutoAssignCycleRunsAfterFreshMonitorUpdate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = MinPollInterval
	c.config.AutoAssign = true
	c.config.SendDigests = false

	originalGetPanes := getPanesWithActivity
	defer func() {
		getPanesWithActivity = originalGetPanes
	}()

	var mu sync.Mutex
	monitorCalls := 0
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		mu.Lock()
		monitorCalls++
		mu.Unlock()
		return nil, nil
	}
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
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = 100 * time.Millisecond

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
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, errors.New("topology unavailable")
	}

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.AutoAssign = false
	results, err := c.RunCycle(t.Context())
	if err == nil || !strings.Contains(err.Error(), "topology unavailable") {
		t.Fatalf("RunCycle() = %+v, %v; want topology observation error", results, err)
	}
	if results != nil {
		t.Fatalf("RunCycle results = %+v, want nil on observation failure", results)
	}
}

func TestMaintainAssignmentsCancelsCanonicalTopologyObservation(t *testing.T) {
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	started := make(chan struct{})
	getPanesWithActivity = func(ctx context.Context, session string) ([]tmux.PaneActivity, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := New("maintenance-cancellation", t.TempDir(), nil, "Coordinator")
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
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) {
		return nil, errors.New("initial topology unavailable")
	}

	c := New("test-session", "/tmp/test", nil, "TestAgent")
	if err := c.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "initial topology unavailable") {
		t.Fatalf("first Start() error = %v, want initial observation failure", err)
	}

	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("retry Start() failed: %v", err)
	}
	c.Stop()
}

func TestStopCancelsInFlightAssignmentAndAllowsRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	c := New("cancel-assignment", t.TempDir(), nil, "Coordinator")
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
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	entered := make(chan struct{})
	getPanesWithActivity = func(ctx context.Context, _ string) ([]tmux.PaneActivity, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := New("cancel-startup", t.TempDir(), nil, "Coordinator")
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
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	if err := c.Start(parent); err != nil {
		t.Fatalf("restart after canceled startup failed: %v", err)
	}
	c.Stop()
}

func TestRunCycleCancellationDoesNotAdmitWork(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	originalGetPanes := getPanesWithActivity
	t.Cleanup(func() { getPanesWithActivity = originalGetPanes })
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }
	c := New("cancel-before-admission", t.TempDir(), nil, "Coordinator")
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
	originalGetPanes := getPanesWithActivity
	originalClient := tmux.DefaultClient
	t.Cleanup(func() {
		getPanesWithActivity = originalGetPanes
		tmux.DefaultClient = originalClient
	})
	getPanesWithActivity = func(context.Context, string) ([]tmux.PaneActivity, error) { return nil, nil }

	for _, probe := range []string{"rotation-list", "rotation-capture", "rotation-age", "nudge-list", "nudge-capture"} {
		t.Run(probe, func(t *testing.T) {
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
				c.rotation.enqueue = func(string, string, float64) *ntmctx.PendingRotation {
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
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = MinPollInterval
	c.config.SendDigests = false

	originalGetPanes := getPanesWithActivity
	defer func() {
		getPanesWithActivity = originalGetPanes
	}()

	var calls int
	blocked := make(chan struct{})
	release := make(chan struct{})

	getPanesWithActivity = func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
		calls++
		if calls == 1 {
			return nil, nil
		}
		close(blocked)
		<-release
		return nil, nil
	}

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
	c := New("test-session", "/tmp/test", nil, "TestAgent")
	c.config.PollInterval = time.Hour
	c.config.SendDigests = false

	originalGetPanes := getPanesWithActivity
	defer func() {
		getPanesWithActivity = originalGetPanes
	}()

	blocked := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once

	getPanesWithActivity = func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
		close(blocked)
		<-release
		return nil, nil
	}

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
		PaneID:       "%1",
		PaneIndex:    1,
		AgentType:    "cod",
		Status:       robot.StateError,
		ContextUsage: 90,
		Healthy:      false,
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
	if len(digest.Alerts) == 0 {
		t.Error("expected alerts for error state and high context")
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
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	var (
		mu    sync.Mutex
		found bool
	)
	unsub := events.Subscribe("agent.busy", func(e events.BusEvent) {
		mu.Lock()
		found = true
		mu.Unlock()
	})
	defer unsub()

	agent := &AgentState{
		PaneID:    "%0",
		PaneIndex: 1,
		AgentType: "cc",
		Status:    robot.StateGenerating,
	}
	c.emitEvent(agent, robot.StateWaiting)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := found
		mu.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for agent.busy bus event")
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
	c := New("test-session", "/tmp/test", nil, "TestAgent")

	var (
		mu    sync.Mutex
		found bool
	)
	unsub := events.Subscribe("agent.recovered", func(e events.BusEvent) {
		mu.Lock()
		found = true
		mu.Unlock()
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

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := found
		mu.Unlock()
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for agent.recovered bus event")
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
		c.agents[paneID] = &AgentState{
			PaneID:       paneID,
			PaneIndex:    i,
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
