package robot

import (
	"context"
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
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/recovery"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestSpawnLaunchIntervalPreservesOptionsAndPorts(t *testing.T) {
	t.Parallel()
	launchErr := errors.New("original launcher failure")
	wantAgent := SpawnedAgent{Pane: "2.3", Type: "claude", Error: launchErr.Error()}
	var calls int
	ports := &SpawnLifecycleDependencies{
		IsTMUXInstalled: func() bool { return false },
		LaunchAgent: func(ctx context.Context, pane tmux.Pane, session, agentType string, number int, dir, command string) (SpawnedAgent, error) {
			calls++
			if ctx == nil || pane.ID != "%7" || session != "paced" || agentType != "claude" || number != 3 || dir != "/project" || command != "agent-command" {
				t.Fatalf("launch arguments changed: %v %+v %q %q %d %q %q", ctx, pane, session, agentType, number, dir, command)
			}
			return wantAgent, launchErr
		},
	}
	original := SpawnOptions{Session: "paced", CCCount: 3, Safety: true, DryRun: true, LifecycleDeps: ports}
	for _, interval := range []time.Duration{-time.Second, 0} {
		got, err := WithSpawnLaunchInterval(original, interval)
		if (err != nil) != (interval < 0) || got.LifecycleDeps != ports {
			t.Fatalf("interval %v changed options or validation: %+v, %v", interval, got, err)
		}
	}
	paced, err := WithSpawnLaunchInterval(original, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if paced.LifecycleDeps == ports || paced.LifecycleDeps.IsTMUXInstalled() {
		t.Fatal("pacing mutated or discarded the original lifecycle ports")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := paced.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{ID: "%7"}, "paced", "claude", 3, "/project", "agent-command")
	if !errors.Is(err, launchErr) || !reflect.DeepEqual(got, wantAgent) || calls != 1 {
		t.Fatalf("first launch did not preserve its receipt: %+v, %v, calls=%d", got, err, calls)
	}
	// The caller's launcher remains unpaced, even after the returned copy has
	// consumed its first slot. A deadline bounds this regression if aliased.
	_, err = ports.LaunchAgent(ctx, tmux.Pane{ID: "%7"}, "paced", "claude", 3, "/project", "agent-command")
	if !errors.Is(err, launchErr) || calls != 2 || !paced.Safety || !paced.DryRun || paced.CCCount != 3 {
		t.Fatalf("caller options or launcher changed: %+v, %v, calls=%d", paced, err, calls)
	}
}

func TestSpawnLaunchIntervalSpacesAttemptsIncludingFailures(t *testing.T) {
	t.Parallel()
	const interval = 15 * time.Millisecond
	var starts []time.Time
	opts, err := WithSpawnLaunchInterval(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
		LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
			starts = append(starts, time.Now())
			return SpawnedAgent{}, errors.New("launch failed")
		},
	}}, interval)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		_, _ = opts.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{}, "paced", "claude", i+1, "", "")
	}
	if len(starts) != 3 {
		t.Fatalf("got %d launch attempts, want 3", len(starts))
	}
	for i := 1; i < len(starts); i++ {
		// The callback records just after the start boundary, so allow only
		// that tiny instrumentation gap, not an omitted inter-launch wait.
		if gap := starts[i].Sub(starts[i-1]); gap < interval-time.Millisecond {
			t.Fatalf("attempts %d and %d were only %v apart", i, i+1, gap)
		}
	}
}

func TestSpawnLaunchIntervalCancellationStopsFurtherLaunches(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	opts, err := WithSpawnLaunchInterval(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
		LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
			calls.Add(1)
			return SpawnedAgent{Pane: "0.1"}, nil
		},
	}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	launch := opts.LifecycleDeps.LaunchAgent
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := launch(ctx, tmux.Pane{}, "paced", "claude", 1, "", ""); err != nil {
		t.Fatalf("first launch was delayed: %v", err)
	}
	waitCtx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if _, err := launch(waitCtx, tmux.Pane{}, "paced", "claude", 2, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting launch ignored deadline: %v", err)
	}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := launch(cancelled, tmux.Pane{}, "paced", "claude", 3, "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled launch returned %v", err)
	}
	if _, err := launch(nil, tmux.Pane{}, "paced", "claude", 4, "", ""); err == nil {
		t.Fatal("nil context accepted")
	}
	if calls.Load() != 1 {
		t.Fatalf("cancelled requests launched %d agents, want only the first", calls.Load())
	}
}

func TestSpawnLaunchIntervalConcurrentWaitIsCancellable(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	opts, err := WithSpawnLaunchInterval(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
		LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
			calls.Add(1)
			close(entered)
			<-release
			return SpawnedAgent{}, nil
		},
	}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = opts.LifecycleDeps.LaunchAgent(context.Background(), tmux.Pane{}, "paced", "claude", 1, "", "")
	}()
	defer func() { close(release); <-done }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first launcher did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := opts.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{}, "paced", "codex", 1, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent waiter ignored cancellation: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent waiter bypassed the launch gate: calls=%d", calls.Load())
	}
}

func TestSpawnProgressRecordsLifecycleBoundaries(t *testing.T) {
	t.Parallel()
	var events []SpawnProgress
	var effects []string
	checkIntent := func(stage string) {
		t.Helper()
		if len(events) == 0 || events[len(events)-1].Stage != stage || events[len(events)-1].Phase != "started" {
			t.Fatalf("%s ran without its intent: %+v", stage, events)
		}
		effects = append(effects, stage)
	}
	ports := &SpawnLifecycleDependencies{
		CreateSession: func(_ context.Context, session, dir string, history int) error {
			checkIntent("create_session")
			if session != "progress" || dir != "/project" || history != 123 {
				t.Fatal("session arguments changed")
			}
			return nil
		},
		SplitWindow: func(context.Context, string, string) (string, error) {
			checkIntent("split_window")
			return "%7", nil
		},
		ApplyTiledLayout: func(context.Context, string) error { checkIntent("layout"); return nil },
		LaunchAgent: func(_ context.Context, pane tmux.Pane, session, kind string, number int, dir, command string) (SpawnedAgent, error) {
			checkIntent("launch_agent")
			if pane.ID != "%7" || session != "progress" || kind != "claude" || number != 2 || dir != "/project" || command != "PRIVATE-LAUNCH-COMMAND" {
				t.Fatal("launch arguments changed")
			}
			return SpawnedAgent{Title: "original"}, nil
		},
		WaitForReady: func(_ context.Context, output *SpawnOutput, _ time.Duration) error {
			checkIntent("wait_ready")
			output.Agents[0].Ready = true
			return nil
		},
		StartSessionMonitor: func(context.Context, resilience.SpawnMonitorRequest) (*resilience.SpawnMonitorResult, error) {
			checkIntent("start_monitor")
			return &resilience.SpawnMonitorResult{MonitorPID: 42}, nil
		},
	}
	original := SpawnOptions{Session: "progress", CCCount: 2, LifecycleDeps: ports}
	if WithSpawnProgress(original, nil).LifecycleDeps != ports {
		t.Fatal("nil observer changed lifecycle ports")
	}
	opts := WithSpawnProgress(original, func(event SpawnProgress) error { events = append(events, event); return nil })
	if opts.LifecycleDeps == ports || opts.Session != original.Session || opts.CCCount != original.CCCount {
		t.Fatal("observer mutated original ports or controls")
	}
	ctx := context.Background()
	deps := opts.LifecycleDeps
	if err := deps.CreateSession(ctx, "progress", "/project", 123); err != nil {
		t.Fatal(err)
	}
	if id, err := deps.SplitWindow(ctx, "progress", "/project"); err != nil || id != "%7" {
		t.Fatalf("split receipt: %q %v", id, err)
	}
	if err := deps.ApplyTiledLayout(ctx, "progress"); err != nil {
		t.Fatal(err)
	}
	agent, err := deps.LaunchAgent(ctx, tmux.Pane{ID: "%7", WindowIndex: 2, Index: 3}, "progress", "claude", 2, "/project", "PRIVATE-LAUNCH-COMMAND")
	if err != nil || agent.Title != "original" || agent.Pane != "" {
		t.Fatalf("observer changed the original launch receipt: %+v %v", agent, err)
	}
	launchEvent := events[len(events)-1]
	if launchEvent.PaneID != "%7" || launchEvent.Agent.Pane != "2.3" || launchEvent.Agent.Type != "claude" {
		t.Fatalf("observation lost durable or physical identity: %+v", launchEvent)
	}
	launchEvent.Agent.Title = "observer mutation"
	if agent.Title != "original" {
		t.Fatal("observer aliases launch receipt")
	}
	output := &SpawnOutput{Session: "progress", WorkingDir: "/project", Agents: []SpawnedAgent{{Pane: "2.3"}}}
	if err := deps.WaitForReady(ctx, output, time.Second); err != nil || !output.Agents[0].Ready {
		t.Fatalf("readiness result lost: %+v %v", output, err)
	}
	events[len(events)-1].Agents[0].Ready = false
	if !output.Agents[0].Ready {
		t.Fatal("readiness observation aliases spawn output")
	}
	result, err := deps.StartSessionMonitor(ctx, resilience.SpawnMonitorRequest{Session: "progress", ProjectDir: "/project"})
	if err != nil || result.MonitorPID != 42 || events[len(events)-1].MonitorPID != 42 {
		t.Fatalf("monitor receipt lost: %+v %v", result, err)
	}
	if len(effects) != 6 || len(events) != 12 {
		t.Fatalf("unbalanced lifecycle observations: effects=%v events=%+v", effects, events)
	}
	for i := 0; i < len(events); i += 2 {
		if events[i].Phase != "started" || events[i+1].Phase != "finished" || events[i].Stage != events[i+1].Stage {
			t.Fatalf("invalid boundary order at %d: %+v", i, events)
		}
	}
	data, err := json.Marshal(events)
	if err != nil || strings.Contains(string(data), "PRIVATE-LAUNCH-COMMAND") {
		t.Fatalf("observations contain executable parameters: %s %v", data, err)
	}
}

func TestSpawnProgressCheckpointFailureStopsLaterEffects(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"started", "finished"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			checkpointErr, launchErr := errors.New("disk full"), errors.New("launch partially failed")
			calls := 0
			opts := WithSpawnProgress(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
				LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
					calls++
					return SpawnedAgent{Pane: "0.1"}, launchErr
				},
				ApplyTiledLayout: func(context.Context, string) error { calls++; return nil },
			}}, func(event SpawnProgress) error {
				if event.Phase == phase {
					return checkpointErr
				}
				return nil
			})
			agent, err := opts.LifecycleDeps.LaunchAgent(context.Background(), tmux.Pane{ID: "%7"}, "progress", "claude", 1, "", "")
			if !errors.Is(err, checkpointErr) {
				t.Fatalf("checkpoint cause lost: %v", err)
			}
			if phase == "started" && calls != 0 {
				t.Fatal("unrecorded launch ran")
			}
			if phase == "finished" && (calls != 1 || agent.Pane != "0.1" || !errors.Is(err, launchErr)) {
				t.Fatalf("partial receipt or original error lost: %+v %v", agent, err)
			}
			before := calls
			if err := opts.LifecycleDeps.ApplyTiledLayout(context.Background(), "progress"); !errors.Is(err, checkpointErr) || calls != before {
				t.Fatalf("later effect bypassed failed observer: %v calls=%d", err, calls)
			}
		})
	}
}

func TestSpawnProgressCancellationPreservesFinishedEvidence(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var events []SpawnProgress
	opts := WithSpawnProgress(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
		LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
			cancel()
			return SpawnedAgent{Pane: "0.1"}, context.Canceled
		},
	}}, func(event SpawnProgress) error { events = append(events, event); return nil })
	agent, err := opts.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{ID: "%9"}, "progress", "claude", 1, "", "")
	if !errors.Is(err, context.Canceled) || agent.Pane != "0.1" || len(events) != 2 || events[1].Phase != "finished" || events[1].Agent.Pane != "0.1" || events[1].Error == "" {
		t.Fatalf("cancellation swallowed late effects: %+v %+v %v", agent, events, err)
	}
	_, _ = opts.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{}, "progress", "claude", 2, "", "")
	if len(events) != 2 {
		t.Fatal("cancelled next launch emitted new intent")
	}
}

func TestSpawnProgressDoesNotAnnounceLaunchDuringPacingWait(t *testing.T) {
	t.Parallel()
	var events []SpawnProgress
	opts := WithSpawnProgress(SpawnOptions{LifecycleDeps: &SpawnLifecycleDependencies{
		LaunchAgent: func(context.Context, tmux.Pane, string, string, int, string, string) (SpawnedAgent, error) {
			return SpawnedAgent{}, nil
		},
	}}, func(event SpawnProgress) error { events = append(events, event); return nil })
	opts, err := WithSpawnLaunchInterval(opts, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opts.LifecycleDeps.LaunchAgent(context.Background(), tmux.Pane{}, "progress", "claude", 1, "", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := opts.LifecycleDeps.LaunchAgent(ctx, tmux.Pane{}, "progress", "claude", 2, "", ""); !errors.Is(err, context.DeadlineExceeded) || len(events) != 2 {
		t.Fatalf("pacing wait generated false launch evidence: %+v %v", events, err)
	}
}

// staggerTestClock is a fake prompt-stagger clock: Wait advances Now instead
// of sleeping and records every requested wait.
type staggerTestClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

var staggerTestStart = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

func newStaggerTestClock() *staggerTestClock {
	return &staggerTestClock{now: staggerTestStart}
}

func (c *staggerTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *staggerTestClock) Wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = append(c.waits, delay)
	c.now = c.now.Add(delay)
	return nil
}

func (c *staggerTestClock) recordedWaits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// staggerDelivery is one prompt that reached the fake tmux deliverer.
type staggerDelivery struct {
	PaneID  string
	Message string
	At      time.Time
}

// staggerSpawnWorld is a hermetic --robot-spawn fixture: fake tmux topology,
// readiness, observation, and a recording deliverer behind the real GetSpawn,
// stagger planner, and canonical dispatch port.
type staggerSpawnWorld struct {
	session    string
	clock      *staggerTestClock
	mu         sync.Mutex
	events     []string
	deliveries []staggerDelivery
	failPane   string
	lifecycle  *SpawnLifecycleDependencies
	assignment *SpawnAssignmentDependencies
}

func newStaggerSpawnWorld(t *testing.T, session string, agentTypes ...tmux.AgentType) *staggerSpawnWorld {
	t.Helper()
	world := &staggerSpawnWorld{session: session, clock: newStaggerTestClock()}
	panes := []tmux.Pane{{ID: "%1", WindowIndex: 0, Index: 0, Title: session + "__user", Type: tmux.AgentUser}}
	perType := map[tmux.AgentType]int{}
	for i, agentType := range agentTypes {
		perType[agentType]++
		panes = append(panes, tmux.Pane{
			ID: fmt.Sprintf("%%%d", i+2), WindowIndex: 0, Index: i + 1, Type: agentType,
			Title: fmt.Sprintf("%s__%s_%d", session, agentType, perType[agentType]),
		})
	}
	world.lifecycle = testSpawnLifecycleDependencies(panes)
	world.lifecycle.WaitForReady = func(context.Context, *SpawnOutput, time.Duration) error {
		world.record("ready")
		return nil
	}
	world.lifecycle.Now = world.clock.Now
	world.lifecycle.Wait = world.clock.Wait
	world.assignment = &SpawnAssignmentDependencies{
		ListPanes: func(context.Context, string) ([]tmux.Pane, error) {
			return append([]tmux.Pane(nil), panes...), nil
		},
		ObserveSession: bulkSafeObserver(panes),
		DispatchDeliverer: dispatchsvc.DelivererFunc(func(ctx context.Context, delivery dispatchsvc.Delivery) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			world.record("deliver:" + delivery.Target.Ref.ID)
			if delivery.Target.Ref.ID == world.failPane {
				return errors.New("tmux refused the keystrokes")
			}
			world.mu.Lock()
			world.deliveries = append(world.deliveries, staggerDelivery{
				PaneID: delivery.Target.Ref.ID, Message: delivery.Message, At: world.clock.Now(),
			})
			world.mu.Unlock()
			return nil
		}),
	}
	return world
}

func (w *staggerSpawnWorld) record(event string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, event)
}

func (w *staggerSpawnWorld) options(t *testing.T) SpawnOptions {
	t.Helper()
	return SpawnOptions{
		Session: w.session, WorkingDir: t.TempDir(),
		LifecycleDeps: w.lifecycle, AssignmentDeps: w.assignment,
	}
}

func staggerAt(offset time.Duration) string {
	return staggerTestStart.Add(offset).UTC().Format(time.RFC3339Nano)
}

func writeRobotSpawnHandoff(t *testing.T, dir, session, goal string) string {
	t.Helper()
	h := handoff.New(session).WithGoalAndNow(goal, "Continue the interrupted migration")
	h.Next = []string{"Verify the migrated records before continuing"}
	path, err := handoff.NewWriter(dir).Write(h, "recovery")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Exercise the real spawn/readiness/dispatch path: prepared handoff text must
// reach each agent in the same delivery as its first task, never a second turn.
func TestGetSpawnDeliversHandoffWithInitialPrompt(t *testing.T) {
	for _, prompt := range []string{"", "Implement the next migration"} {
		t.Run(fmt.Sprintf("prompt=%t", prompt != ""), func(t *testing.T) {
			t.Parallel()
			world := newStaggerSpawnWorld(t, "handoff-prompts", tmux.AgentClaude, tmux.AgentCodex)
			opts := world.options(t)
			opts.CCCount, opts.CodCount, opts.Prompt = 1, 1, prompt
			path := writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, "Target project migration")
			out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
			if err != nil || !out.Success || out.Recovery == nil || out.Recovery.HandoffPath != path {
				t.Fatalf("spawn lost recovery: %+v, %v", out, err)
			}
			if want := []string{"ready", "deliver:%2", "deliver:%3"}; !reflect.DeepEqual(world.events, want) {
				t.Fatalf("recovery bypassed readiness or sent multiple turns: %v", world.events)
			}
			if !reflect.DeepEqual(out.Recovery.DeliveredTo, []string{"0.1", "0.2"}) || len(world.deliveries) != 2 {
				t.Fatalf("delivery evidence = %+v, actual = %+v", out.Recovery, world.deliveries)
			}
			for _, delivered := range world.deliveries {
				want := out.Recovery.InjectedText
				if prompt != "" {
					want += "\n\n" + prompt
				}
				if delivered.Message != want || !strings.Contains(delivered.Message, "Target project migration") ||
					!strings.Contains(delivered.Message, "Continue the interrupted migration") {
					t.Fatalf("handoff did not precede first task: %q", delivered.Message)
				}
			}
		})
	}
}

func TestGetSpawnHandoffHonorsRecoveryPolicy(t *testing.T) {
	for _, mode := range []string{"no-recovery", "disabled", "no-auto-inject"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			world := newStaggerSpawnWorld(t, "handoff-policy", tmux.AgentClaude)
			opts := world.options(t)
			opts.CCCount, opts.Prompt, opts.NoRecovery = 1, "Explicit task", mode == "no-recovery"
			writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, "Must not be injected")
			cfg := testSpawnConfig()
			cfg.SessionRecovery.Enabled = mode != "disabled"
			cfg.SessionRecovery.AutoInjectOnSpawn = mode != "no-auto-inject"
			out, err := GetSpawn(t.Context(), opts, cfg)
			if err != nil || !out.Success || out.Recovery != nil || len(world.deliveries) != 1 || world.deliveries[0].Message != opts.Prompt {
				t.Fatalf("recovery suppression changed explicit task: out=%+v deliveries=%+v err=%v", out, world.deliveries, err)
			}
		})
	}
}

func TestPrintSpawnHandoffReportHonorsRedactionWithoutChangingDeliveryPolicy(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	const secret = "sk-proj-FAKEtestkey1234567890123456789012345678901234"
	const custom = "CUSTOM-RECOVERY-PRIVATE-583942"
	for _, mode := range []string{"redact", "block", "warn", "off"} {
		for _, outcome := range []string{"delivery", "preview", "not-ready"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				if runIsolatedRobotTest(t) {
					return
				}
				world := newStaggerSpawnWorld(t, "handoff-report", tmux.AgentClaude)
				opts := world.options(t)
				opts.CCCount, opts.DryRun = 1, outcome == "preview"
				if outcome == "not-ready" {
					world.lifecycle.WaitForReady = func(context.Context, *SpawnOutput, time.Duration) error {
						return errors.New("agent never became ready")
					}
				}
				h := handoff.New(opts.Session).WithGoalAndNow("Completed credential setup: "+secret, "Continue migration: "+custom)
				path, err := handoff.NewWriter(opts.WorkingDir).Write(h, "report")
				if err != nil {
					t.Fatal(err)
				}
				original, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				cfg := testSpawnConfig()
				cfg.Redaction.Mode = mode
				cfg.Redaction.ExtraPatterns = map[string][]string{"RECOVERY_TOKEN": {`CUSTOM-RECOVERY-PRIVATE-[0-9]+`}}
				raw, printErr := captureStdout(t, func() error { return PrintSpawn(t.Context(), opts, cfg) })
				var out SpawnOutput
				if err := json.Unmarshal([]byte(raw), &out); err != nil {
					t.Fatalf("spawn did not emit its JSON envelope: %v", err)
				}
				wantSuccess := outcome != "not-ready" && !(mode == "block" && outcome == "delivery")
				if out.Success != wantSuccess || (printErr == nil) != wantSuccess || out.Recovery == nil {
					t.Fatalf("reporting changed the operation outcome: success=%t error=%v recovery=%+v", out.Success, printErr, out.Recovery)
				}
				protect := mode == "redact" || mode == "block"
				if protect {
					if strings.Contains(raw, secret) || strings.Contains(raw, custom) || !strings.Contains(raw, "[REDACTED:") {
						t.Fatalf("%s recovery report leaked sensitive handoff content", mode)
					}
				} else if !strings.Contains(raw, secret) || !strings.Contains(raw, custom) {
					t.Fatalf("%s reporting unexpectedly changed configured passthrough content", mode)
				}
				wantDeliveries := 0
				if outcome == "delivery" && mode != "block" {
					wantDeliveries = 1
				}
				if len(world.deliveries) != wantDeliveries || len(out.Recovery.DeliveredTo) != wantDeliveries {
					t.Fatalf("reporting bypassed delivery policy or invented a receipt: deliveries=%d recovery=%+v", len(world.deliveries), out.Recovery)
				}
				if wantDeliveries == 1 {
					message := world.deliveries[0].Message
					if mode == "redact" {
						if strings.Contains(message, secret) || strings.Contains(message, custom) || !strings.Contains(message, "[REDACTED:") {
							t.Fatal("configured dispatch redaction was bypassed")
						}
					} else if !strings.Contains(message, secret) || !strings.Contains(message, custom) {
						t.Fatal("reporting rewrote the executed prompt")
					}
				}
				retained, err := os.ReadFile(path)
				if err != nil || string(retained) != string(original) {
					t.Fatalf("reporting rewrote the source handoff: %v", err)
				}
			})
		}
	}
}

func TestSpawnHandoffTruncationCannotHideSensitiveSource(t *testing.T) {
	t.Parallel()
	const secret = "BOUNDARY-SECRET-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for _, boundary := range []struct {
		name      string
		maxTokens int
		padding   int
	}{
		{name: "configured prompt cap", maxTokens: 60, padding: 110},
		{name: "formatter field cap", maxTokens: 500, padding: 300},
	} {
		for _, mode := range []string{"redact", "block"} {
			t.Run(boundary.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				world := newStaggerSpawnWorld(t, "handoff-boundary", tmux.AgentClaude)
				opts := world.options(t)
				opts.CCCount = 1
				h := handoff.New(opts.Session).WithGoalAndNow("Continue the project", strings.Repeat("x", boundary.padding)+secret)
				if _, err := handoff.NewWriter(opts.WorkingDir).Write(h, "boundary"); err != nil {
					t.Fatal(err)
				}
				unfiltered, err := loadLatestHandoff(t.Context(), opts.WorkingDir, opts.Session, boundary.maxTokens)
				if err != nil || unfiltered == nil || !strings.Contains(unfiltered.InjectedText, "BOUNDARY-SECRET-") || strings.Contains(unfiltered.InjectedText, secret) {
					t.Fatal("fixture must split a recognized secret across the truncation boundary")
				}
				cfg := testSpawnConfig()
				cfg.SessionRecovery.MaxRecoveryTokens = boundary.maxTokens
				cfg.Redaction.Mode = mode
				cfg.Redaction.ExtraPatterns = map[string][]string{"RECOVERY_TOKEN": {`BOUNDARY-SECRET-[A-Z0-9]{36}`}}
				out, err := GetSpawn(t.Context(), opts, cfg)
				if err != nil || out.Recovery == nil || out.Success != (mode == "redact") {
					t.Fatalf("truncated handoff bypassed source policy: success=%t error=%v", out.Success, err)
				}
				encoded, err := json.Marshal(out)
				if err != nil || strings.Contains(string(encoded), "BOUNDARY-SECRET-") || !strings.Contains(out.Recovery.InjectedText, "[REDACTED:") {
					t.Fatal("recovery report exposed a truncated secret prefix")
				}
				if out.Recovery.source != nil || len(out.Recovery.InjectedText) > boundary.maxTokens*4 {
					t.Fatal("returned recovery retained its private source or escaped the prompt budget")
				}
				if mode == "block" {
					if len(world.deliveries) != 0 || len(out.Agents) != 0 || len(out.Recovery.DeliveredTo) != 0 {
						t.Fatal("blocked source launched agents or delivered a clipped secret")
					}
				} else if len(world.deliveries) != 1 || strings.Contains(world.deliveries[0].Message, "BOUNDARY-SECRET-") || !strings.Contains(world.deliveries[0].Message, "[REDACTED:") {
					t.Fatal("dispatch redacted after clipping and leaked a secret prefix")
				}
			})
		}
	}
}

func TestSpawnHandoffInspectionLimitsRefuseExecutionAndWithholdReport(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"redact", "block"} {
		for _, preview := range []bool{false, true} {
			for _, failure := range []string{"config limit", "invalid structured replacement"} {
				t.Run(fmt.Sprintf("%s/preview=%t/%s", mode, preview, failure), func(t *testing.T) {
					t.Parallel()
					world := newStaggerSpawnWorld(t, "handoff-limits", tmux.AgentClaude)
					opts := world.options(t)
					opts.CCCount, opts.DryRun = 1, preview
					writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, "PRIVATE-HANDOFF-MUST-NOT-BE-REPORTED")
					cfg := testSpawnConfig()
					cfg.Redaction.Mode = mode
					cfg.Redaction.ExtraPatterns = map[string][]string{"RECOVERY_TOKEN": make([]string, redaction.DefaultScanLimits().MaxConfigEntries+1)}
					if failure == "invalid structured replacement" {
						// This pattern replaces a JSON field boundary, so the
						// canonical scanner's output cannot become typed context.
						cfg.Redaction.ExtraPatterns = map[string][]string{"RECOVERY_TOKEN": {`"Age":[0-9]+`}}
					}
					out, err := GetSpawn(t.Context(), opts, cfg)
					if err != nil || out.Success != preview || out.Recovery == nil || len(world.deliveries) != 0 || len(out.Recovery.DeliveredTo) != 0 {
						t.Fatalf("incomplete inspection authorized execution: %+v, %v", out, err)
					}
					encoded, err := json.Marshal(out)
					if err != nil || strings.Contains(string(encoded), "PRIVATE-HANDOFF") || !strings.Contains(string(encoded), "Handoff report omitted") {
						t.Fatal("incomplete report inspection exposed unexamined source content")
					}
					for _, field := range []string{out.Recovery.HandoffPath, out.Recovery.HandoffAge, out.Recovery.Goal, out.Recovery.Now, out.Recovery.Status, out.Recovery.Outcome, out.Recovery.InjectedText} {
						if !strings.Contains(field, "Handoff report omitted") {
							t.Fatal("incomplete structured inspection fell back to unexamined metadata")
						}
					}
					if cfg.Redaction.Mode != mode || out.Recovery.source != nil {
						t.Fatal("reporting changed dispatch policy or retained its private source")
					}
				})
			}
		}
	}
}

func TestGetSpawnHandoffReceiptsReflectPartialDelivery(t *testing.T) {
	for _, failure := range []string{"refused", "cancelled", "not-ready", "preview"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			world := newStaggerSpawnWorld(t, "handoff-partial", tmux.AgentClaude, tmux.AgentClaude, tmux.AgentClaude)
			opts := world.options(t)
			opts.CCCount = 3
			writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, "Resume real work")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var want []string
			switch failure {
			case "refused":
				world.failPane = "%3"
				want = []string{"0.1", "0.3"}
			case "cancelled":
				opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, time.Minute
				world.lifecycle.Wait = func(context.Context, time.Duration) error {
					cancel()
					return context.Canceled
				}
				want = []string{"0.1"}
			case "not-ready":
				world.lifecycle.WaitForReady = func(context.Context, *SpawnOutput, time.Duration) error {
					return errors.New("agent never became ready")
				}
			case "preview":
				opts.DryRun = true
			}
			out, err := GetSpawn(ctx, opts, testSpawnConfig())
			if err != nil || out.Recovery == nil || out.Recovery.InjectedText == "" {
				t.Fatalf("missing prepared context: %+v, %v", out, err)
			}
			if out.Success != (failure == "preview") || len(out.Recovery.DeliveredTo) != len(want) || len(world.deliveries) != len(want) {
				t.Fatalf("recovery overclaimed delivery: output=%+v recovery=%+v actual=%+v", out, out.Recovery, world.deliveries)
			}
			for i, pane := range want {
				if out.Recovery.DeliveredTo[i] != pane {
					t.Fatalf("delivered_to = %v, want %v", out.Recovery.DeliveredTo, want)
				}
			}
			if out.Recovery.DeliveredTo == nil {
				t.Fatal("prepared-only recovery must encode delivered_to as [], not null")
			}
		})
	}
}

func TestGetSpawnHandoffBudgetAndHistoricalReceipts(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "handoff-budget", tmux.AgentClaude)
	opts := world.options(t)
	opts.CCCount = 1
	writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, strings.Repeat("恢复项目", 200))
	cfg := testSpawnConfig()
	cfg.SessionRecovery.MaxRecoveryTokens = 60
	out, err := GetSpawn(t.Context(), opts, cfg)
	if err != nil || !out.Success || out.Recovery == nil || len(world.deliveries) != 1 {
		t.Fatalf("bounded recovery failed: %+v, %v", out, err)
	}
	prompt := world.deliveries[0].Message
	if !utf8.ValidString(prompt) || len(prompt) > 60*4 || len(prompt) > recovery.MaxHandoffTokens*4 || !strings.Contains(prompt, "Continue the interrupted migration") {
		t.Fatalf("recovery exceeded budget or lost immediate task: %q", prompt)
	}
	for name, value := range map[string]string{"goal": out.Recovery.Goal, "now": out.Recovery.Now, "injected_text": out.Recovery.InjectedText} {
		if len(value) > 60*4 || !utf8.ValidString(value) {
			t.Fatalf("recovery metadata %s escaped the configured budget: %d bytes", name, len(value))
		}
	}
	// A durable replay confirms an old prompt, not this newly prepared handoff.
	historical := &SpawnOutput{
		Recovery:    &SpawnRecovery{InjectedText: "New handoff", DeliveredTo: []string{}},
		Assignments: []SpawnAssignment{{Pane: "0.1", PromptSent: true}},
	}
	recordSpawnRecoveryDeliveries(historical)
	if len(historical.Recovery.DeliveredTo) != 0 {
		t.Fatal("historical assignment receipt falsely confirmed a new handoff")
	}
}

func TestGetSpawnDeliveryKeepsLaunchedPaneIdentity(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, assignWork := range []bool{false, true} {
		for _, originalExists := range []bool{false, true} {
			t.Run(fmt.Sprintf("assign=%t/original=%t", assignWork, originalExists), func(t *testing.T) {
				if runIsolatedRobotTest(t) {
					return
				}
				t.Setenv("HOME", t.TempDir())
				session := fmt.Sprintf("spawn-id-%t-%t", assignWork, originalExists)
				world := newStaggerSpawnWorld(t, session, tmux.AgentClaude)
				opts := world.options(t)
				opts.CCCount, opts.Prompt = 1, "Continue the migration"
				opts.AssignWork = assignWork
				writeRobotSpawnHandoff(t, opts.WorkingDir, session, "Captured launch recovery")
				claims := 0
				if assignWork {
					opts.AssignStrategy = "top-n"
					store := assignment.NewStore(session)
					world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return testSpawnConfig(), nil }
					world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
						return []bv.TriageRecommendation{{ID: "bd-identity", Title: "Continue migration", Status: "open", Priority: 1}}, nil
					}
					world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
					world.assignment.ClaimBead = func(_ context.Context, _ string, beadID, actor string) (bv.BeadClaimResult, error) {
						claims++
						return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
					}
					world.assignment.GetBeadDetails = spawnOpenAssignmentDetails
					world.assignment.GetBeadStatus = func(context.Context, string, string) (string, error) { return "open", nil }
					world.assignment.NewIdempotencyKey = func() (string, error) { return "spawn-identity-key", nil }
				}
				world.lifecycle.WaitForReady = func(context.Context, *SpawnOutput, time.Duration) error {
					world.record("ready")
					// Another idle Claude now occupies the original 0.1 slot.
					// The launched %2 either moved to 2.7 or was removed.
					live := []tmux.Pane{
						{ID: "%1", WindowIndex: 0, Index: 0, Type: tmux.AgentUser},
						{ID: "%9", WindowIndex: 0, Index: 1, Type: tmux.AgentClaude, Title: session + "__cc_9"},
					}
					if originalExists {
						live = append(live, tmux.Pane{ID: "%2", WindowIndex: 2, Index: 7, Type: tmux.AgentClaude, Title: session + "__cc_1"})
					}
					world.assignment.ListPanes = func(context.Context, string) ([]tmux.Pane, error) {
						return append([]tmux.Pane(nil), live...), nil
					}
					world.assignment.ObserveSession = bulkSafeObserver(live)
					return nil
				}
				out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
				if err != nil || out == nil || out.Success != originalExists || out.Recovery == nil {
					t.Fatalf("spawn identity result: out=%+v err=%v", out, err)
				}
				if len(out.Agents) != 2 || out.Agents[1].PaneID != "%2" {
					t.Fatalf("launch identity was replaced: %+v", out.Agents)
				}
				if assignWork {
					if len(out.Assignments) != 1 || out.Assignments[0].PaneID != "%2" || out.Assignments[0].PromptSent != originalExists {
						t.Fatalf("assignment coverage lost launch identity: %+v", out.Assignments)
					}
					if originalExists && (out.Assignments[0].Pane != "2.7" || claims != 1) {
						t.Fatalf("moved assignment not correlated: %+v claims=%d", out.Assignments, claims)
					}
					if !originalExists && (claims != 0 || out.Assignments[0].ClaimError == "") {
						t.Fatalf("replacement caused a claim: %+v claims=%d", out.Assignments, claims)
					}
				} else if len(out.PromptDeliveries) != 1 || out.PromptDeliveries[0].PaneID != "%2" || out.PromptDeliveries[0].PromptSent != originalExists {
					t.Fatalf("prompt receipt lost launch identity: %+v", out.PromptDeliveries)
				}
				if originalExists {
					if len(world.deliveries) != 1 || world.deliveries[0].PaneID != "%2" || !strings.Contains(world.deliveries[0].Message, "Captured launch recovery") {
						t.Fatalf("handoff reached a replacement pane: %+v", world.deliveries)
					}
					if !reflect.DeepEqual(out.Recovery.DeliveredTo, []string{"2.7"}) {
						t.Fatalf("recovery receipt has stale address: %+v", out.Recovery)
					}
				} else if len(world.deliveries) != 0 || len(out.Recovery.DeliveredTo) != 0 {
					t.Fatalf("removed pane was replaced during delivery: deliveries=%+v recovery=%+v", world.deliveries, out.Recovery)
				}
			})
		}
	}
}

func TestResolveSpawnStaggerModes(t *testing.T) {
	t.Parallel()
	tracker := ratelimit.NewRateLimitTracker("")
	tracker.RecordRateLimit("anthropic", "spawn")
	learned := tracker.GetOptimalDelay("anthropic")
	claude := []string{"claude", "claude"}

	for _, tc := range []struct {
		name         string
		req          SpawnStaggerRequest
		tracker      *ratelimit.RateLimitTracker
		wantMode     string
		wantInterval time.Duration
		wantProvider string
	}{
		{name: "empty mode is none", req: SpawnStaggerRequest{Delay: time.Minute}, wantMode: "none"},
		{name: "explicit none ignores the fixed delay", req: SpawnStaggerRequest{Mode: "none", Delay: time.Minute}, wantMode: "none"},
		{name: "fixed uses the delay", req: SpawnStaggerRequest{Mode: "fixed", Delay: 20 * time.Second}, wantMode: "fixed", wantInterval: 20 * time.Second},
		{name: "fixed zero delay is unpaced", req: SpawnStaggerRequest{Mode: "fixed"}, wantMode: "fixed"},
		{name: "legacy interval applies under none", req: SpawnStaggerRequest{Mode: "none", Legacy: 90 * time.Second}, wantMode: "legacy", wantInterval: 90 * time.Second},
		{name: "explicit fixed wins over legacy", req: SpawnStaggerRequest{Mode: "fixed", Delay: 5 * time.Second, Legacy: 90 * time.Second}, wantMode: "fixed", wantInterval: 5 * time.Second},
		{name: "smart reads the learned delay", req: SpawnStaggerRequest{Mode: "smart", Legacy: 90 * time.Second}, tracker: tracker, wantMode: "smart", wantInterval: learned, wantProvider: "anthropic"},
		{name: "smart without history uses the built-in delay", req: SpawnStaggerRequest{Mode: "smart"}, wantMode: "smart", wantInterval: ratelimit.DefaultDelayAnthropic, wantProvider: "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ResolveSpawnStagger(tc.req, claude, tc.tracker)
			if got.Mode != tc.wantMode || got.Interval != tc.wantInterval || got.Provider != tc.wantProvider {
				t.Fatalf("ResolveSpawnStagger = %+v, want mode %q interval %v provider %q", got, tc.wantMode, tc.wantInterval, tc.wantProvider)
			}
			if got.Active() != (tc.wantInterval > 0) {
				t.Fatalf("Active() = %t for %+v", got.Active(), got)
			}
			for order, want := range []time.Duration{0, tc.wantInterval, 2 * tc.wantInterval, 3 * tc.wantInterval} {
				if delay := got.Delay(order); delay != want {
					t.Fatalf("Delay(%d) = %v, want %v", order, delay, want)
				}
			}
		})
	}
}

// TestResolveSpawnStaggerSmartProviderPriority pins smart mode's provider
// choice: the strictest provider present wins, and an omp-only batch uses
// omp's own bucket rather than Anthropic's learned backoff.
func TestResolveSpawnStaggerSmartProviderPriority(t *testing.T) {
	t.Parallel()
	tracker := ratelimit.NewRateLimitTracker("")
	for i := 0; i < 3; i++ {
		tracker.RecordRateLimit("anthropic", "spawn")
	}
	if tracker.GetOptimalDelay("anthropic") == tracker.GetOptimalDelay("omp") {
		t.Fatal("control: the anthropic backoff must differ from the omp bucket")
	}
	for _, tc := range []struct {
		types []string
		want  string
	}{
		{types: []string{"omp", "omp"}, want: "omp"},
		{types: []string{"cc", "omp"}, want: "anthropic"},
		{types: []string{"codex", "gemini"}, want: "openai"},
		{types: []string{"gemini", "antigravity", "omp"}, want: "google"},
		{types: []string{"agy"}, want: "google"},
		{types: []string{"opencode"}, want: "anthropic"},
	} {
		got := ResolveSpawnStagger(SpawnStaggerRequest{Mode: "smart"}, tc.types, tracker)
		if got.Provider != tc.want || got.Interval != tracker.GetOptimalDelay(tc.want) {
			t.Fatalf("types %v: smart stagger = %+v, want provider %q at %v", tc.types, got, tc.want, tracker.GetOptimalDelay(tc.want))
		}
	}
}

// TestGetSpawnDeliversInitialPromptInOrderWithFixedStagger drives
// --robot-spawn --spawn-prompt --spawn-stagger-mode=fixed through GetSpawn:
// the prompt waits for the readiness gate, reaches each agent in launch order
// through the canonical dispatch port, and consecutive deliveries are exactly
// one stagger interval apart on the injected clock.
func TestGetSpawnDeliversInitialPromptInOrderWithFixedStagger(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "stagger-prompts", tmux.AgentClaude, tmux.AgentClaude, tmux.AgentCodex)
	opts := world.options(t)
	opts.CCCount, opts.CodCount = 2, 1
	opts.Prompt = "Read AGENTS.md first"
	opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, 20*time.Second

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil || !out.Success {
		t.Fatalf("GetSpawn output=%+v err=%v", out, err)
	}

	if want := []string{"ready", "deliver:%2", "deliver:%3", "deliver:%4"}; !reflect.DeepEqual(world.events, want) {
		t.Fatalf("events = %v, want readiness before every delivery in launch order %v", world.events, want)
	}
	if want := []time.Duration{20 * time.Second, 20 * time.Second}; !reflect.DeepEqual(world.clock.recordedWaits(), want) {
		t.Fatalf("stagger waits = %v, want %v", world.clock.recordedWaits(), want)
	}
	for i, delivery := range world.deliveries {
		if want := fmt.Sprintf("%%%d", i+2); delivery.PaneID != want || delivery.Message != opts.Prompt ||
			!delivery.At.Equal(staggerTestStart.Add(time.Duration(i)*20*time.Second)) {
			t.Fatalf("delivery %d = %+v, want prompt on %s at +%ds", i, delivery, want, 20*i)
		}
	}

	plan := out.Stagger
	if plan == nil || plan.Mode != "fixed" || plan.IntervalMs != 20000 || plan.Provider != "" || plan.Warning != "" || len(plan.Schedule) != 3 {
		t.Fatalf("stagger plan = %+v", plan)
	}
	if len(out.PromptDeliveries) != 3 {
		t.Fatalf("prompt deliveries = %+v", out.PromptDeliveries)
	}
	for i := range plan.Schedule {
		offset := time.Duration(i) * 20 * time.Second
		slot, delivery := plan.Schedule[i], out.PromptDeliveries[i]
		wantPane, wantType := fmt.Sprintf("0.%d", i+1), []string{"claude", "claude", "codex"}[i]
		if slot.Pane != wantPane || slot.AgentType != wantType || slot.Order != i+1 ||
			slot.DelayMs != offset.Milliseconds() || slot.ScheduledAt != staggerAt(offset) {
			t.Fatalf("schedule[%d] = %+v, want %s/%s order %d at +%v", i, slot, wantPane, wantType, i+1, offset)
		}
		if delivery.Pane != wantPane || delivery.AgentType != wantType || delivery.Order != i+1 ||
			!delivery.PromptSent || delivery.DeliveredAt != staggerAt(offset) || delivery.Error != "" {
			t.Fatalf("prompt_deliveries[%d] = %+v", i, delivery)
		}
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"stagger":{"mode":"fixed","interval_ms":20000,"schedule":[`, `"prompt_deliveries":[`, `"scheduled_at":"2026-10-07T12:00:40Z"`, `"delivered_at":"2026-10-07T12:00:20Z"`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("envelope missing %s: %s", field, encoded)
		}
	}
}

func TestGetSpawnWithoutStaggerDeliversBackToBack(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "unpaced-prompts", tmux.AgentClaude, tmux.AgentClaude)
	opts := world.options(t)
	opts.CCCount = 2
	opts.Prompt = "start"

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil || !out.Success {
		t.Fatalf("GetSpawn output=%+v err=%v", out, err)
	}
	if len(world.clock.recordedWaits()) != 0 || len(world.deliveries) != 2 {
		t.Fatalf("unpaced spawn waited %v and delivered %+v", world.clock.recordedWaits(), world.deliveries)
	}
	if out.Stagger == nil || out.Stagger.Mode != "none" || out.Stagger.IntervalMs != 0 ||
		out.Stagger.Schedule[1].DelayMs != 0 || out.Stagger.Schedule[1].ScheduledAt != staggerAt(0) {
		t.Fatalf("unpaced plan = %+v", out.Stagger)
	}
}

// TestGetSpawnSmartStaggerUsesLearnedRateLimitDelay pins smart mode to the
// project's learned rate-limit history, and an unreadable history to the
// provider's built-in delay with a visible warning.
func TestGetSpawnSmartStaggerUsesLearnedRateLimitDelay(t *testing.T) {
	t.Parallel()
	learned := ratelimit.NewRateLimitTracker("")
	learned.RecordRateLimit("anthropic", "spawn")
	learned.RecordRateLimit("anthropic", "spawn")
	for _, tc := range []struct {
		name         string
		load         func(string) (*ratelimit.RateLimitTracker, error)
		wantInterval time.Duration
		wantWarning  string
	}{
		{
			name:         "learned history",
			load:         func(string) (*ratelimit.RateLimitTracker, error) { return learned, nil },
			wantInterval: learned.GetOptimalDelay("anthropic"),
		},
		{
			name: "unreadable history",
			load: func(string) (*ratelimit.RateLimitTracker, error) {
				return nil, errors.New("parse rate limits file: bad json")
			},
			wantInterval: ratelimit.DefaultDelayAnthropic,
			wantWarning:  "rate-limit history unavailable (parse rate limits file: bad json)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			world := newStaggerSpawnWorld(t, "smart-prompts", tmux.AgentClaude, tmux.AgentCodex)
			opts := world.options(t)
			var loadedFrom string
			world.lifecycle.LoadRateLimits = func(dir string) (*ratelimit.RateLimitTracker, error) {
				loadedFrom = dir
				return tc.load(dir)
			}
			opts.CCCount, opts.CodCount = 1, 1
			opts.Prompt = "go"
			opts.StaggerMode = config.SpawnStaggerSmart

			out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
			if err != nil || !out.Success {
				t.Fatalf("GetSpawn output=%+v err=%v", out, err)
			}
			if loadedFrom != opts.WorkingDir {
				t.Fatalf("rate-limit history loaded from %q, want the project dir %q", loadedFrom, opts.WorkingDir)
			}
			plan := out.Stagger
			if plan.Mode != "smart" || plan.Provider != "anthropic" || plan.IntervalMs != tc.wantInterval.Milliseconds() ||
				!strings.HasPrefix(plan.Warning, tc.wantWarning) || (tc.wantWarning == "") != (plan.Warning == "") {
				t.Fatalf("smart plan = %+v, want interval %v warning %q", plan, tc.wantInterval, tc.wantWarning)
			}
			if want := []time.Duration{tc.wantInterval}; !reflect.DeepEqual(world.clock.recordedWaits(), want) {
				t.Fatalf("smart waits = %v, want %v", world.clock.recordedWaits(), want)
			}
		})
	}
}

// TestGetSpawnAssignWorkPacesWorkPromptsAndCarriesInitialPrompt drives
// --robot-spawn --spawn-assign-work with a fixed stagger and --spawn-prompt:
// each agent's atomic claim+dispatch waits for its slot, and the initial
// prompt prefixes the work prompt in that single delivery.
func TestGetSpawnAssignWorkPacesWorkPromptsAndCarriesInitialPrompt(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	const session = "stagger-assign"
	world := newStaggerSpawnWorld(t, session, tmux.AgentClaude, tmux.AgentClaude)
	store := assignment.NewStore(session)
	keys := 0
	world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return testSpawnConfig(), nil }
	world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{
			{ID: "bd-one", Title: "First task", Status: "open", Priority: 1},
			{ID: "bd-two", Title: "Second task", Status: "open", Priority: 2},
		}, nil
	}
	world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
	world.assignment.ClaimBead = func(_ context.Context, _ string, beadID, actor string) (bv.BeadClaimResult, error) {
		world.record("claim:" + beadID)
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	world.assignment.GetBeadDetails = spawnOpenAssignmentDetails
	world.assignment.GetBeadStatus = func(context.Context, string, string) (string, error) { return "open", nil }
	world.assignment.NewIdempotencyKey = func() (string, error) {
		keys++
		return fmt.Sprintf("stagger-key-%d", keys), nil
	}

	opts := world.options(t)
	opts.CCCount = 2
	opts.AssignWork, opts.AssignStrategy = true, "top-n"
	opts.Prompt = "Read AGENTS.md first"
	opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, 15*time.Second
	writeRobotSpawnHandoff(t, opts.WorkingDir, opts.Session, "Migration checkpoint")

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil || !out.Success {
		t.Fatalf("GetSpawn output=%+v err=%v", out, err)
	}
	// --spawn-prompt implies the readiness wait, and the second claim waits
	// for its slot instead of being held across the stagger interval.
	if want := []string{"ready", "claim:bd-one", "deliver:%2", "claim:bd-two", "deliver:%3"}; !reflect.DeepEqual(world.events, want) {
		t.Fatalf("events = %v, want %v", world.events, want)
	}
	if want := []time.Duration{15 * time.Second}; !reflect.DeepEqual(world.clock.recordedWaits(), want) {
		t.Fatalf("stagger waits = %v, want %v", world.clock.recordedWaits(), want)
	}
	for i, bead := range []string{"bd-one", "bd-two"} {
		delivery := world.deliveries[i]
		offset := time.Duration(i) * 15 * time.Second
		if out.Recovery == nil || !strings.HasPrefix(delivery.Message, out.Recovery.InjectedText+"\n\nRead AGENTS.md first\n\nWork on bead "+bead+":") || !delivery.At.Equal(staggerTestStart.Add(offset)) {
			t.Fatalf("work delivery %d = %+v, want initial prompt + %s at +%v", i, delivery, bead, offset)
		}
		got := out.Assignments[i]
		if got.BeadID != bead || !got.Claimed || !got.PromptSent || got.DeliveredAt != staggerAt(offset) {
			t.Fatalf("assignments[%d] = %+v", i, got)
		}
		if slot := out.Stagger.Schedule[i]; slot.DelayMs != offset.Milliseconds() || slot.ScheduledAt != staggerAt(offset) {
			t.Fatalf("schedule[%d] = %+v", i, slot)
		}
	}
	if len(out.PromptDeliveries) != 0 {
		t.Fatalf("assign mode must report outcomes on assignments[], got prompt_deliveries %+v", out.PromptDeliveries)
	}
	// In assign mode delivered_to names panes the way assignments[] does
	// (docs/robot-api-design.md); a single-window session uses the bare index.
	if out.Recovery == nil || !reflect.DeepEqual(out.Recovery.DeliveredTo, []string{out.Assignments[0].Pane, out.Assignments[1].Pane}) ||
		!reflect.DeepEqual(out.Recovery.DeliveredTo, []string{"1", "2"}) {
		t.Fatalf("assignment handoff receipts = %+v", out.Recovery)
	}
}

// ntm#415: `--robot-spawn --spawn-assign-work` pairs work with panes by position,
// so the pre-claim check is what keeps a labelled bead off a pane of a
// disallowed agent type. The same spawn without routing claims and delivers.
func TestGetSpawnAssignWorkRefusesBeadRoutedToAnotherAgentType(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	for _, routed := range []bool{false, true} {
		session := fmt.Sprintf("spawn-routing-%t", routed)
		world := newStaggerSpawnWorld(t, session, tmux.AgentClaude)
		store := assignment.NewStore(session)
		policy := testSpawnConfig()
		if routed {
			policy.Assign.LabelAgentTypes = map[string][]string{"fam:codex": {"cod"}}
		}
		world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return policy, nil }
		world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
			return []bv.TriageRecommendation{{ID: "bd-routed", Title: "Routed task", Status: "open", Priority: 1}}, nil
		}
		world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
		world.assignment.ClaimBead = func(_ context.Context, _ string, beadID, actor string) (bv.BeadClaimResult, error) {
			world.record("claim:" + beadID)
			return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
		}
		world.assignment.GetBeadDetails = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: beadID, Status: "open", Labels: []string{"fam:codex"}}, nil
		}
		world.assignment.GetBeadStatus = func(context.Context, string, string) (string, error) { return "open", nil }
		world.assignment.NewIdempotencyKey = func() (string, error) { return "spawn-routing-key", nil }

		opts := world.options(t)
		opts.CCCount = 1
		opts.AssignWork, opts.AssignStrategy = true, "top-n"
		out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
		if err != nil || len(out.Assignments) != 1 {
			t.Fatalf("routed=%t: GetSpawn output=%+v err=%v", routed, out, err)
		}
		got := out.Assignments[0]
		if !routed {
			if !got.Claimed || !got.PromptSent || len(world.deliveries) != 1 {
				t.Fatalf("fixture premise: unrouted spawn should claim and deliver, got %+v deliveries=%d", got, len(world.deliveries))
			}
			continue
		}
		if got.Claimed || got.PromptSent || !strings.Contains(got.ClaimError, "label fam:codex requires agent type cod") {
			t.Fatalf("misrouted spawn assignment = %+v", got)
		}
		for _, event := range world.events {
			if strings.HasPrefix(event, "claim:") || strings.HasPrefix(event, "deliver:") {
				t.Fatalf("misrouted spawn crossed a side-effect boundary: events=%v", world.events)
			}
		}
		if row := store.Get("bd-routed"); row != nil {
			t.Fatalf("misrouted spawn wrote a ledger row: %+v", row)
		}
	}
}

// Exercise the actual --robot-spawn assignment, dispatch, ledger, and replay
// path. A planner-only test would miss a sparse match being reassigned to the
// first agent or using the wrong agent's stagger slot during delivery.
func TestGetSpawnSkillMatchedDispatchUsesOptimalAgentSlots(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name string
		recs []bv.TriageRecommendation
		want map[string]string // physical pane -> bead
	}{
		{
			name: "whole-batch",
			recs: []bv.TriageRecommendation{
				{ID: "bd-feature", Title: "Implement a feature", Type: "feature", Status: "open", Priority: 1},
				{ID: "bd-docs", Title: "Document the API", Type: "docs", Status: "open", Priority: 1},
			},
			want: map[string]string{"%2": "bd-docs", "%3": "bd-feature"},
		},
		{
			name: "later-agent-only",
			recs: []bv.TriageRecommendation{
				{ID: "bd-bug", Title: "Fix the failing request", Type: "bug", Status: "open", Priority: 0},
			},
			want: map[string]string{"%3": "bd-bug"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			t.Setenv("HOME", t.TempDir())
			session := "skill-spawn-" + tc.name
			world := newStaggerSpawnWorld(t, session, tmux.AgentClaude, tmux.AgentCodex)
			store := assignment.NewStore(session)
			claimed := make(map[string]string)
			keys := 0
			world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return testSpawnConfig(), nil }
			world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) { return tc.recs, nil }
			world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
			world.assignment.ClaimBead = func(_ context.Context, _ string, beadID, actor string) (bv.BeadClaimResult, error) {
				if _, exists := claimed[beadID]; exists {
					t.Fatalf("bead %s was claimed again", beadID)
				}
				claimed[beadID] = actor
				return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
			}
			world.assignment.GetBeadDetails = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
				for _, rec := range tc.recs {
					if rec.ID == beadID {
						details := &bv.BeadAssignmentDetails{ID: beadID, Title: rec.Title, Priority: rec.Priority, Status: "open"}
						if actor := claimed[beadID]; actor != "" {
							details.Status, details.Assignee = "in_progress", actor
						}
						return details, nil
					}
				}
				return nil, fmt.Errorf("unknown bead %s", beadID)
			}
			world.assignment.GetBeadStatus = func(_ context.Context, _ string, beadID string) (string, error) {
				if claimed[beadID] != "" {
					return "in_progress", nil
				}
				return "open", nil
			}
			world.assignment.NewIdempotencyKey = func() (string, error) {
				keys++
				return fmt.Sprintf("ranked-spawn-key-%d", keys), nil
			}
			opts := world.options(t)
			opts.CCCount, opts.CodCount = 1, 1
			opts.AssignWork, opts.AssignStrategy = true, "skill-matched"
			// The assigned composers are still starting on the first observation.
			// The later-agent-only case leaves the unmatched earlier pane unready.
			started := make(map[string]bool)
			observe := world.assignment.ObserveSession
			world.assignment.ObserveSession = func(ctx context.Context, session string) (statuspkg.SessionObservation, error) {
				obs, err := observe(ctx, session)
				for i := range obs.Panes {
					if !started[obs.Panes[i].Metadata.ID] {
						obs.Panes[i].Current = statuspkg.StateObservation{}
					}
				}
				return obs, err
			}
			world.lifecycle.WaitForReady = func(_ context.Context, pending *SpawnOutput, timeout time.Duration) error {
				if len(pending.Agents) != 1 || timeout <= 0 || timeout > 30*time.Second {
					t.Fatalf("expected a bounded wait on one matched agent: %+v, %v", pending, timeout)
				}
				id := pending.Agents[0].PaneID
				if _, matched := tc.want[id]; !matched || started[id] {
					t.Fatalf("unexpected startup wait for %q", id)
				}
				started[id] = true
				pending.Agents[0].Ready = true
				return nil
			}
			opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, 15*time.Second
			out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
			if err != nil || len(out.Assignments) != 2 {
				t.Fatalf("GetSpawn output=%+v err=%v", out, err)
			}
			// Keep the existing partial-coverage contract when there is less
			// work than spawned agents; only the unmatched agent has an error.
			if out.Success != (len(tc.want) == 2) || (!out.Success && out.ErrorCode != "ASSIGNMENT_FAILED") {
				t.Fatalf("spawn assignment coverage changed: %+v", out.RobotResponse)
			}
			if len(world.deliveries) != len(tc.want) || len(claimed) != len(tc.want) || keys != len(tc.want) {
				t.Fatalf("unexpected effects: deliveries=%+v claims=%v keys=%d", world.deliveries, claimed, keys)
			}
			for _, launched := range out.Agents {
				if launched.Type != "user" && launched.Ready != started[launched.PaneID] {
					t.Fatalf("readiness receipt disagrees with startup: %+v", launched)
				}
			}
			for _, delivery := range world.deliveries {
				beadID, expected := tc.want[delivery.PaneID]
				if !expected || !strings.Contains(delivery.Message, "Work on bead "+beadID+":") {
					t.Fatalf("work delivered to the wrong physical pane: %+v; want %v", delivery, tc.want)
				}
				offset := time.Duration(0)
				if delivery.PaneID == "%3" {
					offset = 15 * time.Second
				}
				if !delivery.At.Equal(staggerTestStart.Add(offset)) {
					t.Fatalf("delivery ignored its original agent slot: %+v, want offset %v", delivery, offset)
				}
				row := store.Get(beadID)
				if row == nil || row.DispatchTarget != delivery.PaneID || row.OccupancyKey != delivery.PaneID ||
					row.DispatchState != assignment.DispatchSent || row.PromptSent != delivery.Message {
					t.Fatalf("ledger lost selected agent identity: %+v", row)
				}
			}
			for _, result := range out.Assignments {
				paneID := "%2"
				if result.Pane == "2" {
					paneID = "%3"
				} else if result.Pane != "1" && result.Pane != "0.1" {
					t.Fatalf("unexpected public pane selector: %+v", result)
				}
				if beadID, expected := tc.want[paneID]; expected {
					if result.BeadID != beadID || !result.Claimed || !result.PromptSent || result.ClaimError != "" || result.PromptError != "" ||
						!strings.Contains(result.AssignReason, "skill-matched") {
						t.Fatalf("assignment receipt disagrees with delivery: %+v", result)
					}
				} else if result.BeadID != "" || result.Claimed || result.PromptSent || result.ClaimError == "" {
					t.Fatalf("unselected agent acquired work: %+v", result)
				}
			}
			replayed, err := assignWorkToAgentsWithError(t.Context(), out, opts.WorkingDir, "skill-matched",
				testSpawnConfig(), opts, mockTriage(tc.recs, nil), nil)
			if err != nil || len(replayed) != len(tc.want) || len(world.deliveries) != len(tc.want) || keys != len(tc.want) {
				t.Fatalf("retry changed the assignment or repeated delivery: replay=%+v deliveries=%+v keys=%d err=%v", replayed, world.deliveries, keys, err)
			}
			for _, receipt := range replayed {
				if !receipt.Claimed || !receipt.PromptSent || receipt.ClaimError != "" || receipt.PromptError != "" {
					t.Fatalf("retry failed to recover the recorded sparse match: %+v", receipt)
				}
			}
		})
	}
}

// A readiness report is only a startup hint. A busy or unidentified pane
// must still fail the dispatch check, even after a waiter reports success.
func TestGetSpawnAssignmentStartupDoesNotClaimUnsafePaneOrStopHealthyPeer(t *testing.T) {
	for _, failure := range []string{"timeout", "still unsafe"} {
		t.Run(failure, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			t.Setenv("HOME", t.TempDir())
			const session = "assignment-startup"
			world := newStaggerSpawnWorld(t, session, tmux.AgentClaude, tmux.AgentClaude)
			opts := world.options(t)
			opts.CCCount, opts.AssignWork, opts.AssignStrategy = 2, true, "top-n"
			opts.ReadyTimeout = time.Minute
			world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return testSpawnConfig(), nil }
			world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
				return []bv.TriageRecommendation{
					{ID: "bd-first", Status: "open"}, {ID: "bd-second", Status: "open"},
				}, nil
			}
			store := assignment.NewStore(session)
			world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
			var claimed []string
			world.assignment.ClaimBead = func(_ context.Context, _ string, id, actor string) (bv.BeadClaimResult, error) {
				claimed = append(claimed, id)
				return bv.BeadClaimResult{ID: id, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
			}
			world.assignment.GetBeadDetails = spawnOpenAssignmentDetails
			world.assignment.GetBeadStatus = func(context.Context, string, string) (string, error) { return "open", nil }
			world.assignment.NewIdempotencyKey = func() (string, error) { return "startup-assignment-key", nil }
			observe := world.assignment.ObserveSession
			world.assignment.ObserveSession = func(ctx context.Context, session string) (statuspkg.SessionObservation, error) {
				obs, err := observe(ctx, session)
				for i := range obs.Panes {
					if obs.Panes[i].Metadata.ID == "%2" {
						obs.Panes[i].Current = statuspkg.StateObservation{}
					}
				}
				return obs, err
			}
			waits := 0
			world.lifecycle.WaitForReady = func(_ context.Context, pending *SpawnOutput, timeout time.Duration) error {
				waits++
				if len(pending.Agents) != 1 || pending.Agents[0].PaneID != "%2" || timeout <= 0 || timeout > opts.ReadyTimeout {
					t.Fatalf("wrong startup wait: %+v %v", pending, timeout)
				}
				if failure == "timeout" {
					return context.DeadlineExceeded
				}
				pending.Agents[0].Ready = true
				return nil
			}
			out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
			if err != nil || out.Success || out.ErrorCode != "ASSIGNMENT_FAILED" || waits != 1 ||
				!reflect.DeepEqual(claimed, []string{"bd-second"}) || len(world.deliveries) != 1 || world.deliveries[0].PaneID != "%3" {
				t.Fatalf("startup failure lost partial coverage: %+v, %v, waits=%d claims=%v deliveries=%+v", out, err, waits, claimed, world.deliveries)
			}
		})
	}
}

// TestGetSpawnAssignWorkEnrichesWorkPromptAndReplaysWithoutRequery drives
// --robot-spawn --spawn-assign-work with CASS enrichment: the work prompt
// carries the bead's history before the durable intent is recorded, the
// ledger keeps the template checksum, and re-running the same assignment
// replays the recorded prompt without delivering again or re-querying cass.
func TestGetSpawnAssignWorkEnrichesWorkPromptAndReplaysWithoutRequery(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	t.Setenv("HOME", t.TempDir())
	const session = "spawn-assign-context"
	world := newStaggerSpawnWorld(t, session, tmux.AgentClaude)
	store := assignment.NewStore(session)
	var claimedBy string
	world.assignment.LoadAssignmentPolicy = func(string, string, bool) (*config.Config, error) { return testSpawnConfig(), nil }
	world.assignment.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
		return []bv.TriageRecommendation{{ID: "bd-ctx", Title: "Rate limiting middleware", Status: "open", Priority: 1}}, nil
	}
	world.assignment.LoadStore = func(string) (*assignment.AssignmentStore, error) { return store, nil }
	world.assignment.ClaimBead = func(_ context.Context, _ string, beadID, actor string) (bv.BeadClaimResult, error) {
		claimedBy = actor
		return bv.BeadClaimResult{ID: beadID, Actor: actor, Status: "in_progress", ClaimedAt: time.Now().UTC()}, nil
	}
	world.assignment.GetBeadDetails = func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		details := &bv.BeadAssignmentDetails{
			ID: beadID, Status: "open", Title: "Rate limiting middleware",
			Labels: []string{"gateway"}, Description: "Use a token bucket per API key.",
		}
		if claimedBy != "" {
			details.Status, details.Assignee = "in_progress", claimedBy
		}
		return details, nil
	}
	world.assignment.GetBeadStatus = func(context.Context, string, string) (string, error) {
		if claimedBy != "" {
			return "in_progress", nil
		}
		return "open", nil
	}
	world.assignment.NewIdempotencyKey = func() (string, error) { return "spawn-context-key", nil }
	cassBin, cassLog := writeBulkContextStub(t, "cass", bulkContextCASSFixture)

	opts := world.options(t)
	opts.CCCount = 1
	opts.AssignWork, opts.AssignStrategy = true, "top-n"
	opts.PromptContext = bulkContextOptions(cassBin, "")

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil || !out.Success || len(out.Assignments) != 1 {
		t.Fatalf("GetSpawn output=%+v err=%v", out, err)
	}
	got := out.Assignments[0]
	if !got.Claimed || !got.PromptSent || got.CASSInjection == nil || got.CASSInjection.ItemsInjected == 0 {
		t.Fatalf("assignment = %+v (cass_injection %+v), want an enriched delivered prompt", got, got.CASSInjection)
	}
	if len(world.deliveries) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(world.deliveries))
	}
	prompt := world.deliveries[0].Message
	history, task := strings.Index(prompt, bulkContextCASSMarker), strings.Index(prompt, "Work on bead bd-ctx")
	if history < 0 || task < 0 || history > task {
		t.Fatalf("delivered prompt history=%d task=%d, want the history above the work prompt:\n%s", history, task, prompt)
	}
	cassCalls := bulkContextStubCalls(t, cassLog)
	if strings.Count(cassCalls, "search") != 2 || strings.Count(cassCalls, "--workspace") != 1 || !strings.Contains(cassCalls, "gateway") || !strings.Contains(cassCalls, "bucket") {
		t.Fatalf("cass calls = %q, want two-scope (global + --workspace) search over the bead's title, labels, and description", cassCalls)
	}
	row := store.Get("bd-ctx")
	if row == nil || row.PromptSent != prompt || row.BaseIntentSHA256 == "" || row.BaseIntentSHA256 == row.IntentSHA256 {
		t.Fatalf("ledger row = %+v, want the enriched prompt recorded with its template checksum", row)
	}

	// Re-running the assignment finds the recorded intent by its template
	// checksum and replays it: no second delivery, no second cass query.
	plan := mockTriage([]bv.TriageRecommendation{{ID: "bd-ctx", Title: "Rate limiting middleware", Status: "open", Priority: 1}}, nil)
	replayed, err := assignWorkToAgentsWithError(
		t.Context(), out, opts.WorkingDir, "top-n", testSpawnConfig(), opts, plan, nil,
	)
	if err != nil || len(replayed) != 1 {
		t.Fatalf("replay assignments=%+v err=%v", replayed, err)
	}
	if r := replayed[0]; !r.PromptSent || r.IdempotencyKey != got.IdempotencyKey || r.CASSInjection != nil {
		t.Fatalf("replay = %+v, want the recorded key %s replayed without enrichment", r, got.IdempotencyKey)
	}
	if len(world.deliveries) != 1 {
		t.Fatalf("replay delivered again: %d deliveries", len(world.deliveries))
	}
	if calls := bulkContextStubCalls(t, cassLog); calls != cassCalls {
		t.Fatalf("replay queried cass again: %q", calls)
	}
}

func TestGetSpawnPromptDeliveryFailureIsReportedPerAgent(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "partial-prompts", tmux.AgentClaude, tmux.AgentClaude, tmux.AgentClaude)
	world.failPane = "%3"
	opts := world.options(t)
	opts.CCCount = 3
	opts.Prompt = "go"
	opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, time.Second

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil {
		t.Fatal(err)
	}
	if out.Success || out.ErrorCode != ErrCodePromptSendFailed || out.Error != "1 of 3 spawn prompt deliveries failed" {
		t.Fatalf("partial failure envelope = %+v", out.RobotResponse)
	}
	sent := []bool{out.PromptDeliveries[0].PromptSent, out.PromptDeliveries[1].PromptSent, out.PromptDeliveries[2].PromptSent}
	if !reflect.DeepEqual(sent, []bool{true, false, true}) || !strings.Contains(out.PromptDeliveries[1].Error, "tmux refused the keystrokes") ||
		out.PromptDeliveries[1].DeliveredAt != "" || len(out.Agents) != 4 {
		t.Fatalf("per-agent outcomes = %+v (agents %d)", out.PromptDeliveries, len(out.Agents))
	}
	if want := []time.Duration{time.Second, time.Second}; !reflect.DeepEqual(world.clock.recordedWaits(), want) {
		t.Fatalf("a failed delivery must keep later agents on schedule: waits %v", world.clock.recordedWaits())
	}
}

func TestGetSpawnStaggerWaitCancellationStopsLaterDeliveries(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "cancel-prompts", tmux.AgentClaude, tmux.AgentClaude, tmux.AgentClaude)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	world.lifecycle.Wait = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	opts := world.options(t)
	opts.CCCount = 3
	opts.Prompt = "go"
	opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, time.Minute

	out, err := GetSpawn(ctx, opts, testSpawnConfig())
	if err != nil {
		t.Fatal(err)
	}
	if out.Success || out.ErrorCode != ErrCodeTimeout || len(world.deliveries) != 1 {
		t.Fatalf("canceled stagger = %+v with deliveries %+v", out.RobotResponse, world.deliveries)
	}
	if !out.PromptDeliveries[0].PromptSent || out.PromptDeliveries[1].PromptSent || out.PromptDeliveries[2].PromptSent ||
		!strings.Contains(out.PromptDeliveries[2].Error, "canceled") {
		t.Fatalf("canceled deliveries = %+v", out.PromptDeliveries)
	}
}

// TestGetSpawnRejectsInvalidStaggerBeforeLifecycle pins INVALID_FLAG for an
// unsupported mode or an out-of-range delay before any tmux side effect.
func TestGetSpawnRejectsInvalidStaggerBeforeLifecycle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode    string
		delay   time.Duration
		wantErr string
	}{
		{mode: "adaptive", wantErr: `--spawn-stagger-mode must be one of none, fixed, or smart; got "adaptive"`},
		{mode: "fixed", delay: -time.Second, wantErr: "--spawn-stagger-delay must be between 0 and 5m0s"},
		{mode: "none", delay: config.MaxSpawnStaggerDelay + time.Second, wantErr: "--spawn-stagger-delay must be between 0 and 5m0s"},
	} {
		t.Run(tc.mode+"/"+tc.delay.String(), func(t *testing.T) {
			t.Parallel()
			var tmuxCalls atomic.Int32
			lifecycle := &SpawnLifecycleDependencies{IsTMUXInstalled: func() bool { tmuxCalls.Add(1); return true }}
			out, err := GetSpawn(t.Context(), SpawnOptions{
				Session: "invalid-stagger", CCCount: 1, Prompt: "go", WorkingDir: t.TempDir(),
				StaggerMode: tc.mode, StaggerDelay: tc.delay, LifecycleDeps: lifecycle,
			}, testSpawnConfig())
			if err != nil {
				t.Fatal(err)
			}
			if out.Success || out.ErrorCode != ErrCodeInvalidFlag || out.Error != tc.wantErr || out.Hint == "" {
				t.Fatalf("invalid stagger envelope = %+v, want INVALID_FLAG %q", out.RobotResponse, tc.wantErr)
			}
			if tmuxCalls.Load() != 0 || out.Agents == nil {
				t.Fatalf("invalid stagger reached the tmux lifecycle (%d calls)", tmuxCalls.Load())
			}
		})
	}
}

// Grok Build phase 2 (GH#251) implemented readiness and composer-gated
// delivery, so a spawn prompt for Grok agents is accepted like any other.
func TestValidateSpawnRequestAcceptsGrokSpawnPrompt(t *testing.T) {
	t.Parallel()
	if _, err := validateSpawnRequest(SpawnOptions{Session: "grok-prompt", GrokCount: 1, Prompt: "go"}); err != nil {
		t.Fatalf("validateSpawnRequest refused a Grok spawn prompt: %v", err)
	}
}

// TestGetSpawnDryRunPreviewsStaggerSchedule pins that a dry run reports the
// per-agent delays it would use without waiting, delivering, or stamping
// scheduled times.
func TestGetSpawnDryRunPreviewsStaggerSchedule(t *testing.T) {
	t.Parallel()
	world := newStaggerSpawnWorld(t, "dry-stagger", tmux.AgentClaude, tmux.AgentCodex)
	opts := world.options(t)
	opts.CCCount, opts.CodCount = 1, 1
	opts.Prompt = "go"
	opts.StaggerMode, opts.StaggerDelay = config.SpawnStaggerFixed, 25*time.Second
	opts.DryRun = true

	out, err := GetSpawn(t.Context(), opts, testSpawnConfig())
	if err != nil || !out.Success || !out.DryRun {
		t.Fatalf("dry run output=%+v err=%v", out, err)
	}
	if out.Stagger == nil || len(out.Stagger.Schedule) != 2 || out.Stagger.Schedule[1].DelayMs != 25000 ||
		out.Stagger.Schedule[0].AgentType != "claude" || out.Stagger.Schedule[1].ScheduledAt != "" {
		t.Fatalf("dry-run plan = %+v", out.Stagger)
	}
	if len(world.events) != 0 || len(world.clock.recordedWaits()) != 0 || out.PromptDeliveries != nil {
		t.Fatalf("dry run actuated: events %v waits %v deliveries %+v", world.events, world.clock.recordedWaits(), out.PromptDeliveries)
	}
}
