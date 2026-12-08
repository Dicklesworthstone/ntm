package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/coordinator"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

type recordingAccountRotationRunner struct {
	run   func(context.Context) []coordinator.AccountFailoverDecision
	close func() error
}

func TestAccountRotationSessionIdentityRejectsMalformedEvidence(t *testing.T) {
	_, dir := accountRotationMonitorFixture(t)
	for _, name := range []string{"", ":", "$1", "%1", "cc_agents_1:0", "=cc_agents_1"} {
		if _, err := accountRotationSessionIdentity(t.Context(), name); err == nil {
			t.Fatalf("accepted ambiguous session target %q", name)
		}
	}
	for _, value := range []string{"", "0:$1:1770000000", "700:1:1770000000", "700:$1:0", "700:$1:1770000000\n700:$2:1770000000", "-1:$1:1770000000"} {
		if err := os.WriteFile(filepath.Join(dir, "identity"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := accountRotationSessionIdentity(t.Context(), "cc_agents_1"); err == nil {
			t.Fatalf("accepted identity %q", value)
		}
	}
}

func TestAccountRotationMonitorRealTmux(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("real tmux unavailable")
	}
	dir := t.TempDir()
	// Isolate the server, including its configuration and environment, from
	// any operator sessions. A spare session keeps the server PID unchanged
	// while the monitored name is replaced.
	wrapper := filepath.Join(dir, "tmux")
	socket := filepath.Join(testutil.ShortTmuxTempDir(t), "socket")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+tmux.ShellQuote(bin)+" -S "+tmux.ShellQuote(socket)+" -f /dev/null \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", wrapper)
	oldClient, oldRunner, oldPreflight, oldPoll := tmux.DefaultClient, newAccountRotationRunner, swarmPreflightAccountRotation, accountRotationPollIntervalOverride
	fastClient := tmux.NewClient("")
	fastClient.MaxSendDelay = 2 * time.Millisecond
	tmux.DefaultClient = fastClient
	accountRotationPollIntervalOverride = 25 * time.Millisecond
	t.Cleanup(func() {
		_, _ = tmux.DefaultClient.Run("kill-server")
		tmux.DefaultClient, newAccountRotationRunner, swarmPreflightAccountRotation, accountRotationPollIntervalOverride = oldClient, oldRunner, oldPreflight, oldPoll
	})
	run := func(args ...string) string {
		t.Helper()
		out, err := tmux.DefaultClient.Run(args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if _, err := tmux.DefaultClient.Run("new-session", "-d", "-s", "spare"); err != nil {
		if strings.Contains(err.Error(), "Operation not permitted") {
			t.Skipf("host prohibits tmux server sockets: %v", err)
		}
		t.Fatal(err)
	}
	run("new-session", "-d", "-s", "rotation")
	pane := run("display-message", "-p", "-t", "=rotation:", "#{pane_id}")
	run("select-pane", "-t", pane, "-T", "rotation__cc_1")
	run("set-option", "-p", "-t", pane, "@ntm_agent_type", "cc")
	identity, err := accountRotationSessionIdentity(t.Context(), "rotation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accountRotationSessionIdentity(t.Context(), "rot"); err == nil {
		t.Fatal("prefix target accepted")
	}
	manifest := &resilience.SpawnManifest{Session: "rotation", SessionIdentity: identity, ProjectDir: dir,
		Agents:          []resilience.AgentConfig{{PaneID: pane, Type: "cc", ProjectDir: dir}},
		AccountRotation: &resilience.RotationMonitorOptions{Providers: []string{"claude"}, PollSeconds: 1}}
	swarmPreflightAccountRotation = func(context.Context, config.CAAMConfig) error { return nil }
	ran, closed, ready := false, false, false
	newAccountRotationRunner = func(string, coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
		return recordingAccountRotationRunner{run: func(context.Context) []coordinator.AccountFailoverDecision { ran = true; return nil }, close: func() error { closed = true; return nil }}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = runAccountRotationMonitor(ctx, manifest, func(context.Context, io.ReadCloser) error {
		ready = true
		run("kill-session", "-t", "=rotation")
		run("new-session", "-d", "-s", "rotation")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "replaced") || !ready || ran || !closed {
		t.Fatalf("replacement lifecycle: err=%v ready=%v ran=%v closed=%v", err, ready, ran, closed)
	}
	newIdentity, err := accountRotationSessionIdentity(t.Context(), "rotation")
	if err != nil || newIdentity == identity {
		t.Fatalf("replacement identity=%q old=%q error=%v", newIdentity, identity, err)
	}
}

func (r recordingAccountRotationRunner) RunOnce(ctx context.Context) []coordinator.AccountFailoverDecision {
	if r.run == nil {
		return nil
	}
	return r.run(ctx)
}

func (r recordingAccountRotationRunner) Close() error {
	if r.close == nil {
		return nil
	}
	return r.close()
}

func accountRotationMonitorFixture(t *testing.T) (*resilience.SpawnManifest, string) {
	t.Helper()
	project, dir, _ := swarmRotationCommandFixture(t)
	t.Setenv("NTM_INTERNAL_MONITOR_GENERATION", "")
	for name, value := range map[string]string{"%41-title": "cc_agents_1__cc_1", "%41-command": "claude"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	oldRunner, oldPoll := newAccountRotationRunner, accountRotationPollIntervalOverride
	accountRotationPollIntervalOverride = 25 * time.Millisecond
	t.Cleanup(func() {
		newAccountRotationRunner = oldRunner
		accountRotationPollIntervalOverride = oldPoll
	})
	manifest := &resilience.SpawnManifest{
		Session: "cc_agents_1", SessionIdentity: "700:$1:1770000000", ProjectDir: project,
		Agents: []resilience.AgentConfig{{PaneID: "%41", PaneIndex: 7, Type: "cc", ProjectDir: project}},
		AccountRotation: &resilience.RotationMonitorOptions{
			Providers: []string{"claude"}, CAAMBinary: cfg.Integrations.CAAM.BinaryPath, PollSeconds: 1,
		},
	}
	return manifest, dir
}

// Exercise the actual hidden Cobra surface and resident ownership protocol.
// Stop is not acknowledged while the canonical checker still has work in
// flight, even after its context has been canceled.
// The internal monitor is the only process that lives as long as the session,
// so it records the timeline `ntm timeline` reads. Each observation's state
// changes become timeline events until the monitor stops.
func TestRecordSessionTimelineRecordsObservedTransitions(t *testing.T) {
	t.Parallel()
	session := fmt.Sprintf("tlrec_%d", time.Now().UnixNano())
	pane := tmux.Pane{ID: "%7", Title: session + "__cod_1", Type: tmux.AgentCodex}
	states := []statuspkg.AgentState{statuspkg.StateWorking, statuspkg.StateWorking, statuspkg.StateIdle}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	observe := func(_ context.Context, observed string) (statuspkg.SessionObservation, error) {
		if observed != session {
			t.Errorf("observed %q, want %q", observed, session)
		}
		st := states[min(calls, len(states)-1)]
		calls++
		if calls == len(states) {
			cancel()
		}
		return statuspkg.SessionObservation{Session: session, Panes: []statuspkg.PaneObservation{{
			Metadata: pane,
			Current:  statuspkg.StateObservation{Status: statuspkg.AgentStatus{PaneID: "%7", AgentType: "cod", State: st, UpdatedAt: time.Now()}},
		}}}, nil
	}

	recordSessionTimeline(ctx, session, time.Millisecond, observe, nil)

	events := state.GetGlobalTimelineTracker().GetEventsForSession(session, time.Time{})
	if calls != len(states) || len(events) != 2 || events[0].State != state.TimelineWorking || events[1].State != state.TimelineIdle {
		t.Fatalf("after %d observations, events = %+v; want working then idle", calls, events)
	}
}

func monitorAttentionObservation(session string, state statuspkg.AgentState) statuspkg.SessionObservation {
	now := time.Now().UTC()
	pane := tmux.Pane{ID: "%34", Index: 3, WindowIndex: 0, PID: 3034,
		Title: session + "__cc_3", Type: tmux.AgentClaude, Command: "claude"}
	return statuspkg.SessionObservation{
		Session: session, ObservedAt: now, Complete: true,
		Panes: []statuspkg.PaneObservation{{
			Pane: pane.Ref(), Metadata: pane, AgentType: "claude", PaneName: pane.Title,
			Current: statuspkg.StateObservation{
				Status:     statuspkg.AgentStatus{PaneID: pane.ID, AgentType: "claude", State: state, UpdatedAt: now},
				ObservedAt: now, Freshness: statuspkg.FreshnessFresh, Confidence: 0.95,
			},
		}},
	}
}

func monitorAttentionTestFeed(t *testing.T, retentionOverride ...time.Duration) *robot.AttentionFeed {
	t.Helper()
	retention := time.Hour
	if len(retentionOverride) > 0 {
		retention = retentionOverride[0]
	}
	store := openFastCLIStateStore(t, filepath.Join(t.TempDir(), "state.db"))
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: retention}, robot.WithAttentionStore(store))
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.ReleaseAttentionFeed(feed)
		store.Close()
	})
	return feed
}

func TestMonitorAttentionPreservesViewportRows(t *testing.T) {
	dir := t.TempDir()
	capture := "❯\nUnfinished output\n\n\n\n"
	topology := strings.Join([]string{
		"%34", "3", "monitor__cc_3", "claude", "80", "4", "1",
		fmt.Sprint(time.Now().Unix()), "3034", "0", "cc", "", "", "0", "[]",
	}, tmux.FieldSeparator)
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"list-panes) printf '%s\\n' \"$NTM_TEST_MONITOR_TOPOLOGY\" ;;\n" +
		"capture-pane) cat \"$NTM_TEST_MONITOR_CAPTURE\" ;;\n" +
		"*) exit 1 ;;\nesac\n"
	for name, content := range map[string]string{"tmux": script, "capture": capture} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(dir, "tmux"))
	t.Setenv("NTM_TEST_MONITOR_TOPOLOGY", topology)
	t.Setenv("NTM_TEST_MONITOR_CAPTURE", filepath.Join(dir, "capture"))
	observation, err := monitorSessionObserver().Observe(t.Context(), "monitor")
	if err != nil || len(observation.Panes) != 1 {
		t.Fatalf("monitor observation: %+v, %v", observation, err)
	}
	pane := observation.Panes[0]
	if pane.RawOutput != capture || pane.Current.Error != "" || pane.Current.Status.State == statuspkg.StateIdle {
		t.Fatalf("old prompt became visible after capture: %+v", pane)
	}
	classifier := robot.NewStateClassifier(pane.Pane.ID, &robot.ClassifierConfig{
		AgentType: pane.AgentType, PaneWidth: pane.Metadata.Width, PaneHeight: pane.Metadata.Height,
	})
	activity, err := classifier.ClassifyWithOutput(pane.RawOutput)
	if err != nil || activity.State == robot.StateWaiting {
		t.Fatalf("old prompt superseded unfinished output: %+v, %v", activity, err)
	}
}

func TestMonitorAttentionStalledGenerationWakesTendingLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// synctest starts Go's clock in 2000, while SQLite expiry GC reads
		// the kernel clock. Keep this test's fake-time events alive for both.
		store, feed, _ := monitorFailingAttentionTestFeed(t, 100*365*24*time.Hour)
		current := monitorAttentionObservation("stalled-work", statuspkg.StateUnknown)
		current.Panes[0].Current.Confidence = 0.5
		current.Panes[0].RawOutput = "Initial transcript"
		observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) { return current, nil })
		poll := func() {
			t.Helper()
			time.Sleep(time.Second)
			current.ObservedAt = time.Now()
			current.Panes[0].Current.ObservedAt = current.ObservedAt
			if _, err := observe(t.Context(), current.Session); err != nil {
				t.Fatal(err)
			}
		}
		for range 45 {
			poll()
		}
		if feed.CurrentCursor() != 0 {
			t.Fatal("unchanged initial transcript invented unfinished work")
		}
		current.Panes[0].RawOutput += strings.Repeat(" generated output", 10)
		poll()
		store.failAll = true
		for range 45 {
			poll()
		}
		if len(store.attempts) == 0 || store.attempts[0].EventType != string(robot.EventTypeAgentStalled) {
			t.Fatalf("quiet generation never published a stall: %+v", store.attempts)
		}
		original := store.attempts[0]
		// Once observed, the stall must remain deliverable even if the process
		// recovers while the attention database cannot accept writes.
		current.Panes[0].RawOutput += strings.Repeat(" resumed output", 10)
		store.failAll = false
		poll()
		rows, _, err := feed.Replay(0, 100)
		if err != nil || len(rows) != 1 || rows[0].DedupKey != original.DedupKey || rows[0].Pane != 3 ||
			rows[0].Actionability != robot.ActionabilityActionRequired || rows[0].Details["pane_id"] != "%34" {
			t.Fatalf("stall recovery lost its original durable wakeup: %+v, %v", rows, err)
		}
		var response robot.AttentionResponse
		code := -1
		raw, err := captureStdout(t, func() error {
			code = robot.PrintAttention(robot.AttentionOptions{
				Session: current.Session, Profile: "operator", Feed: feed, Store: store.Store, ExplicitStore: true,
				Timeout: time.Second, PollInterval: time.Millisecond,
			})
			return nil
		})
		if err != nil || json.Unmarshal([]byte(raw), &response) != nil || code != 0 ||
			response.TriggerEvent == nil || response.TriggerEvent.Type != robot.EventTypeAgentStalled {
			t.Fatalf("operator attention did not wake on stalled work: code=%d output=%s err=%v", code, raw, err)
		}
		for range 4 {
			current.Panes[0].RawOutput += strings.Repeat(" more progress", 10)
			poll()
		}
		for range 45 {
			poll()
		}
		rows, _, err = feed.Replay(0, 100)
		if err != nil || len(rows) != 2 || rows[0].DedupKey == rows[1].DedupKey {
			t.Fatalf("a new unfinished turn did not get a distinct stall: %+v, %v", rows, err)
		}
		current.Panes[0].Current.Status.State = statuspkg.StateIdle
		current.Panes[0].Current.Confidence = 0.95
		current.Panes[0].RawOutput += "\n❯ "
		poll()
		rows, _, err = feed.Replay(0, 100)
		if err != nil || len(rows) != 3 || rows[2].Type != robot.EventTypeAgentIdle || rows[2].Details["previous_state"] != "stalled" {
			t.Fatalf("stalled work did not announce recovered availability: %+v, %v", rows, err)
		}
	})
}

func TestMonitorAttentionStallRequiresCurrentUnfinishedWork(t *testing.T) {
	for _, scenario := range []string{"prompt", "background job", "restarted process", "resized viewport", "failed capture"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				feed := monitorAttentionTestFeed(t, 100*365*24*time.Hour)
				current := monitorAttentionObservation("stall-gates", statuspkg.StateWorking)
				current.Panes[0].RawOutput = "Initial transcript"
				observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) { return current, nil })
				poll := func() {
					t.Helper()
					time.Sleep(time.Second)
					current.Panes[0].Current.ObservedAt = time.Now()
					if _, err := observe(t.Context(), current.Session); err != nil {
						t.Fatal(err)
					}
				}
				poll()
				current.Panes[0].RawOutput += strings.Repeat(" generated output", 10)
				poll()
				switch scenario {
				case "prompt":
					current.Panes[0].RawOutput += "\n❯ "
					current.Panes[0].Current.Status.State = statuspkg.StateIdle
				case "background job":
					current.Panes[0].RawOutput += "\n↓ 1 background task · ctrl+t to show"
					current.Panes[0].Current.Status.BackgroundJobCount = 1
				case "restarted process":
					current.Panes[0].Metadata.PID++
				case "resized viewport":
					current.Panes[0].Metadata.Width = 120
				case "failed capture":
					current.Panes[0].Current.Error = "capture unavailable"
				}
				for range 45 {
					poll()
				}
				rows, _, err := feed.Replay(0, 100)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.Type == robot.EventTypeAgentStalled {
						t.Fatalf("%s produced a false stall: %+v", scenario, row)
					}
				}
			})
		})
	}
}

// Run the resident observation loop with all optional coordinator actions off,
// close its durable producer, then wake the real --robot-attention surface from
// a new reader. An unassigned handoff and a stopped turn use the same live edge;
// neither depends on ntm assign declaring the bead completed.
func TestMonitorAttentionLiveIdlePersistsAndWakesTendingLoop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	previousCfg, wasLive := cfg, busEventsPersistedLive.Load()
	t.Cleanup(func() {
		cfg = previousCfg
		busEventsPersistedLive.Store(wasLive)
	})
	cfg = config.Default()
	cfg.Coordinator.AutoAssign, cfg.Coordinator.SendDigests, cfg.Coordinator.MailNudge = false, false, false
	closeAttention, err := openDurableAttentionFeed()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeAttention != nil {
			closeAttention()
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	observe := func(context.Context, string) (statuspkg.SessionObservation, error) {
		calls++
		if calls > 7 {
			cancel()
			return statuspkg.SessionObservation{}, context.Canceled
		}
		current := monitorAttentionObservation("live-idle", statuspkg.StateIdle)
		switch calls {
		case 1, 4:
			current.Panes[0].Current.Status.State = statuspkg.StateWorking
		case 5, 6:
			// Even an inconsistent idle classification must not announce
			// availability while the live footer still reports owned jobs.
			current.Panes[0].Current.Status.BackgroundJobCount = 1
		}
		return current, nil
	}
	recordSessionTimeline(ctx, "live-idle", time.Millisecond, monitorAttentionObserver(dir, observe), nil)
	closeAttention()
	closeAttention = nil

	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	reader := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour}, robot.WithAttentionStore(store))
	t.Cleanup(reader.Stop)
	rows, _, err := reader.Replay(0, 100)
	if err != nil || len(rows) != 2 {
		t.Fatalf("live edges did not persist exactly once: events=%+v err=%v", rows, err)
	}
	for _, event := range rows {
		if event.Type != robot.EventTypeAgentIdle || event.Pane != 3 || event.Session != "live-idle" ||
			event.Actionability != robot.ActionabilityInteresting || event.Source != "session_monitor" ||
			event.Details["pane_id"] != "%34" || event.Details["pane_ref"] != "0.3" ||
			event.Details["waiting_on_own_job"] != false {
			t.Fatalf("idle event has wrong live scope or actionability: %+v", event)
		}
	}
	if rows[0].Details["previous_state"] != "working" || rows[1].Details["previous_state"] != "waiting_on_own_job" ||
		rows[0].DedupKey == rows[1].DedupKey {
		t.Fatalf("separate idle episodes or job completion were lost: %+v", rows)
	}

	var response robot.AttentionResponse
	code := -1
	raw, err := captureStdout(t, func() error {
		code = robot.PrintAttention(robot.AttentionOptions{
			Session: "live-idle", Profile: "operator", Feed: reader, Store: store, ExplicitStore: true,
			Timeout: 50 * time.Millisecond, PollInterval: time.Millisecond,
		})
		return nil
	})
	if err != nil || json.Unmarshal([]byte(raw), &response) != nil || code != 0 ||
		response.WakeReason != "attention" || response.TriggerEvent == nil || response.TriggerEvent.Type != robot.EventTypeAgentIdle {
		t.Fatalf("operator tending did not wake on live idle: code=%d output=%s err=%v", code, raw, err)
	}
	_, err = captureStdout(t, func() error {
		code = robot.PrintAttention(robot.AttentionOptions{
			SinceCursor: response.CursorInfo.EndCursor, Session: "live-idle", Profile: "operator",
			Feed: reader, Store: store, ExplicitStore: true,
			Timeout: 5 * time.Millisecond, PollInterval: time.Millisecond,
		})
		return nil
	})
	if err != nil || code != 1 {
		t.Fatalf("unchanged idle state replayed after cursor handoff: code=%d err=%v", code, err)
	}
}

func TestMonitorAttentionRejectsUnsafeIdleEvidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*statuspkg.SessionObservation)
	}{
		{"owned job", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.Status.BackgroundJobCount = 1 }},
		{"stale capture", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.Freshness = statuspkg.FreshnessStale }},
		{"failed capture", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.Error = "capture failed" }},
		{"low confidence", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.Confidence = 0.5 }},
		{"old capture", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.ObservedAt = time.Now().Add(-time.Minute) }},
		{"future capture", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.ObservedAt = time.Now().Add(time.Hour) }},
		{"missing timestamp", func(o *statuspkg.SessionObservation) { o.Panes[0].Current.ObservedAt = time.Time{} }},
		{"dead pane", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.Dead = true }},
		{"service pane", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.Service = "cass" }},
		{"rotation handoff", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.RotationToken = "rotation-token" }},
		{"missing pid", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.PID = 0 }},
		{"wrong metadata", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.ID = "%35" }},
		{"wrong index", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.Index = 4 }},
		{"wrong agent", func(o *statuspkg.SessionObservation) { o.Panes[0].AgentType = "codex" }},
		{"user pane", func(o *statuspkg.SessionObservation) { o.Panes[0].Metadata.Type = tmux.AgentUser }},
		{"wrong session", func(o *statuspkg.SessionObservation) { o.Session = "another-session" }},
		{"duplicate pane", func(o *statuspkg.SessionObservation) { o.Panes = append(o.Panes, o.Panes[0]) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			feed := monitorAttentionTestFeed(t)
			current := monitorAttentionObservation("test", statuspkg.StateWorking)
			observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) { return current, nil })
			_, _ = observe(t.Context(), "test")
			current = monitorAttentionObservation("test", statuspkg.StateIdle)
			tc.mutate(&current)
			_, _ = observe(t.Context(), "test")
			rows, _, err := feed.Replay(0, 100)
			if err != nil || len(rows) != 0 {
				t.Fatalf("unsafe idle evidence published attention: %+v %v", rows, err)
			}
		})
	}
}

func TestMonitorAttentionBaselinesRestartsAndPhysicalReplacements(t *testing.T) {
	feed := monitorAttentionTestFeed(t)
	current := monitorAttentionObservation("test", statuspkg.StateUnknown)
	current.Panes[0].Current.Confidence = 0.5
	read := func(context.Context, string) (statuspkg.SessionObservation, error) { return current, nil }
	observe := monitorAttentionObserver("", read)
	_, _ = observe(t.Context(), "test") // an uncertain startup capture is not work
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test") // already idle at startup is a baseline
	observe = monitorAttentionObserver("", read)
	_, _ = observe(t.Context(), "test") // restart must not invent a new edge
	current = monitorAttentionObservation("test", statuspkg.StateWorking)
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	current.Panes[0].Pane.ID, current.Panes[0].Metadata.ID, current.Panes[0].Current.Status.PaneID = "%35", "%35", "%35"
	_, _ = observe(t.Context(), "test") // replacement at pane index 3 is new
	current = monitorAttentionObservation("test", statuspkg.StateWorking)
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	current.Panes[0].Metadata.PID++
	_, _ = observe(t.Context(), "test") // reused ID with a new process is new
	current = statuspkg.SessionObservation{Session: "test", ObservedAt: time.Now(), Complete: true}
	_, _ = observe(t.Context(), "test") // removed panes lose their state
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	rows, _, err := feed.Replay(0, 100)
	if err != nil || len(rows) != 0 {
		t.Fatalf("startup or replacement fabricated idle transitions: %+v %v", rows, err)
	}
	current = monitorAttentionObservation("test", statuspkg.StateWorking)
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	_, _ = observe(t.Context(), "test") // same capture cannot duplicate a transition
	rows, _, err = feed.Replay(0, 100)
	if err != nil || len(rows) != 1 {
		t.Fatalf("replacement's own live idle edge was lost or repeated: %+v %v", rows, err)
	}
}

func TestMonitorAttentionPreservesTransitionsAcrossCaptureFailures(t *testing.T) {
	feed := monitorAttentionTestFeed(t)
	current := monitorAttentionObservation("test", statuspkg.StateWorking)
	var failure error
	var cancelDuringRead context.CancelFunc
	observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) {
		if cancelDuringRead != nil {
			cancelDuringRead()
		}
		return current, failure
	})
	_, _ = observe(t.Context(), "test")
	failure = errors.New("topology failed")
	current = statuspkg.SessionObservation{}
	_, _ = observe(t.Context(), "test")
	failure = nil
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateUnknown)
	current.Panes[0].Current.Freshness = statuspkg.FreshnessUnavailable
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	rows, _, err := feed.Replay(0, 100)
	if err != nil || len(rows) != 1 {
		t.Fatalf("capture failure lost or duplicated a real idle edge: %+v %v", rows, err)
	}

	current = monitorAttentionObservation("test", statuspkg.StateWorking)
	_, _ = observe(t.Context(), "test")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelDuringRead = cancel
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	if _, err := observe(ctx, "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation during capture was ignored: %v", err)
	}
	rows, _, _ = feed.Replay(0, 100)
	if len(rows) != 1 {
		t.Fatalf("canceled observer published an idle event: %+v", rows)
	}
}

type monitorFailingAttentionStore struct {
	*state.Store
	failNext bool
	failAll  bool
	failAt   int
	attempts []state.StoredAttentionEvent
}

func (s *monitorFailingAttentionStore) AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error) {
	s.attempts = append(s.attempts, *event)
	if s.failNext || s.failAll || (s.failAt > 0 && len(s.attempts) == s.failAt) {
		s.failNext = false
		return 0, errors.New("temporary attention write failure")
	}
	return s.Store.AppendAttentionEvent(event)
}

func monitorFailingAttentionTestFeed(t *testing.T, retentionOverride ...time.Duration) (*monitorFailingAttentionStore, *robot.AttentionFeed, string) {
	t.Helper()
	retention := time.Hour
	if len(retentionOverride) > 0 {
		retention = retentionOverride[0]
	}
	path := filepath.Join(t.TempDir(), "state.db")
	store := &monitorFailingAttentionStore{Store: openFastCLIStateStore(t, path)}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 64, RetentionPeriod: retention}, robot.WithAttentionStore(store))
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.ReleaseAttentionFeed(feed)
		store.Close()
	})
	return store, feed, path
}

func TestMonitorAttentionRetriesFailedDurableIdleEdge(t *testing.T) {
	store := &monitorFailingAttentionStore{
		Store: openFastCLIStateStore(t, filepath.Join(t.TempDir(), "state.db")), failNext: true,
	}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour}, robot.WithAttentionStore(store))
	robot.SetAttentionFeed(feed)
	t.Cleanup(func() {
		robot.ReleaseAttentionFeed(feed)
		store.Close()
	})
	current := monitorAttentionObservation("test", statuspkg.StateWorking)
	observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) { return current, nil })
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	if feed.CurrentCursor() != 0 {
		t.Fatal("failed durable write advertised an undeliverable event cursor")
	}
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 1 || rows[0].EventType != string(robot.EventTypeAgentIdle) {
		t.Fatalf("failed write consumed or duplicated the live edge: %+v %v", rows, err)
	}
}

// An idle edge is a historical observation once it has been captured. A failed
// write must not make delivery depend on the pane remaining idle, alive, or
// observable on the next scan.
func TestMonitorAttentionRetriesOriginalIdleAfterStateChanges(t *testing.T) {
	tests := []struct {
		name string
		next func(*statuspkg.SessionObservation) error
	}{
		{"still idle", func(*statuspkg.SessionObservation) error { return nil }},
		{"working", func(o *statuspkg.SessionObservation) error {
			o.Panes[0].Current.Status.State = statuspkg.StateWorking
			return nil
		}},
		{"own job", func(o *statuspkg.SessionObservation) error {
			o.Panes[0].Current.Status.BackgroundJobCount = 1
			return nil
		}},
		{"capture unavailable", func(o *statuspkg.SessionObservation) error {
			o.Complete = false
			o.Panes[0].Current.Status.State = statuspkg.StateUnknown
			o.Panes[0].Current.Freshness = statuspkg.FreshnessUnavailable
			o.Panes[0].Current.Error = "capture failed"
			o.Failures = []statuspkg.ObservationFailure{{PaneID: "%34", Stage: "capture", Error: "capture failed"}}
			return nil
		}},
		{"topology unavailable", func(o *statuspkg.SessionObservation) error {
			*o = statuspkg.SessionObservation{}
			return errors.New("topology failed")
		}},
		{"removed", func(o *statuspkg.SessionObservation) error {
			o.Panes = nil
			return nil
		}},
		{"process replaced", func(o *statuspkg.SessionObservation) error {
			o.Panes[0].Metadata.PID++
			return nil
		}},
		{"pane replaced", func(o *statuspkg.SessionObservation) error {
			o.Panes[0].Pane.ID = "%35"
			o.Panes[0].Metadata.ID = "%35"
			o.Panes[0].Current.Status.PaneID = "%35"
			return nil
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, feed, path := monitorFailingAttentionTestFeed(t)
			current := monitorAttentionObservation("pending-idle", statuspkg.StateWorking)
			var readErr error
			observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) {
				return current, readErr
			})
			if _, err := observe(t.Context(), "pending-idle"); err != nil {
				t.Fatal(err)
			}
			store.failNext = true
			current = monitorAttentionObservation("pending-idle", statuspkg.StateIdle)
			if _, err := observe(t.Context(), "pending-idle"); err != nil {
				t.Fatal(err)
			}
			if len(store.attempts) != 1 || feed.CurrentCursor() != 0 {
				t.Fatalf("failed idle append was lost or advertised: attempts=%+v cursor=%d", store.attempts, feed.CurrentCursor())
			}
			original := store.attempts[0]
			current = monitorAttentionObservation("pending-idle", statuspkg.StateIdle)
			readErr = tc.next(&current)
			for range 2 {
				if _, err := observe(t.Context(), "pending-idle"); !errors.Is(err, readErr) {
					t.Fatalf("retry changed the observation error: got %v, want %v", err, readErr)
				}
			}
			rows, err := store.GetAttentionEventsSince(0, 100)
			if err != nil || len(rows) != 1 || len(store.attempts) != 2 {
				t.Fatalf("later pane state lost or duplicated the pending edge: events=%+v attempts=%+v err=%v", rows, store.attempts, err)
			}
			got := rows[0]
			if !got.Ts.Equal(original.Ts) || got.DedupKey != original.DedupKey || got.Details != original.Details ||
				got.NextActions != original.NextActions || got.SessionName != "pending-idle" || got.EventType != string(robot.EventTypeAgentIdle) {
				t.Fatalf("retry replaced the original idle occurrence: got=%+v original=%+v", got, original)
			}

			if tc.name != "working" {
				return
			}
			// Read through another SQLite connection and feed, so the tending
			// primitive cannot accidentally pass using the producer's journal.
			readerStore := openFastCLIStateStore(t, path)
			reader := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour}, robot.WithAttentionStore(readerStore))
			t.Cleanup(func() {
				reader.Stop()
				readerStore.Close()
			})
			for _, profile := range []string{"operator", "debug"} {
				for _, session := range []string{"pending-idle", "", "other-session"} {
					code := -1
					raw, err := captureStdout(t, func() error {
						code = robot.PrintAttention(robot.AttentionOptions{
							Session: session, Profile: profile, Feed: reader, Store: readerStore, ExplicitStore: true,
							Timeout: 50 * time.Millisecond, PollInterval: time.Millisecond,
						})
						return nil
					})
					var response robot.AttentionResponse
					if err != nil || json.Unmarshal([]byte(raw), &response) != nil {
						t.Fatalf("profile=%s session=%q: invalid attention response %s: %v", profile, session, raw, err)
					}
					if session == "other-session" {
						if code != 1 || response.WakeReason != "timeout" || response.TriggerEvent != nil {
							t.Fatalf("profile=%s: pending event escaped session scope: code=%d output=%s", profile, code, raw)
						}
						continue
					}
					if code != 0 || response.WakeReason != "attention" || response.TriggerEvent == nil ||
						response.TriggerEvent.Type != robot.EventTypeAgentIdle || response.TriggerEvent.Session != "pending-idle" ||
						response.TriggerEvent.Ts != original.Ts.UTC().Format(time.RFC3339Nano) ||
						response.TriggerEvent.Details["attention_item_key"] != "dedup:"+original.DedupKey {
						t.Fatalf("profile=%s session=%q: durable retry did not wake tending: code=%d output=%s", profile, session, code, raw)
					}
				}
			}
		})
	}
}

func TestMonitorAttentionCanceledRetryPreservesPendingIdle(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	store, feed, _ := monitorFailingAttentionTestFeed(t)
	current := monitorAttentionObservation("test", statuspkg.StateWorking)
	reads := 0
	observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) {
		reads++
		return current, nil
	})
	_, _ = observe(t.Context(), "test")
	store.failNext = true
	current = monitorAttentionObservation("test", statuspkg.StateIdle)
	_, _ = observe(t.Context(), "test")
	if len(store.attempts) != 1 {
		t.Fatalf("expected one failed idle append, got %+v", store.attempts)
	}
	original := store.attempts[0]
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := observe(ctx, "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retry returned %v", err)
	}
	if reads != 2 || len(store.attempts) != 1 || feed.CurrentCursor() != 0 {
		t.Fatalf("canceled retry performed work: reads=%d attempts=%d cursor=%d", reads, len(store.attempts), feed.CurrentCursor())
	}
	current = monitorAttentionObservation("test", statuspkg.StateWorking)
	_, _ = observe(t.Context(), "test")
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 1 || !rows[0].Ts.Equal(original.Ts) || rows[0].DedupKey != original.DedupKey {
		t.Fatalf("cancellation consumed the pending occurrence: events=%+v err=%v", rows, err)
	}
}

func TestMonitorAttentionPartialBatchRetriesInOrderWithoutUnboundedIntake(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	store, _, _ := monitorFailingAttentionTestFeed(t)
	sample := func(agentState statuspkg.AgentState) statuspkg.SessionObservation {
		observation := monitorAttentionObservation("batch", agentState)
		first := observation.Panes[0]
		for i := 1; i < 3; i++ {
			pane := first
			pane.Metadata.ID = fmt.Sprintf("%%%d", 34+i)
			pane.Metadata.Index += i
			pane.Metadata.PID += i
			pane.Metadata.Title = fmt.Sprintf("batch__cc_%d", pane.Metadata.Index)
			pane.Pane = pane.Metadata.Ref()
			pane.PaneName = pane.Metadata.Title
			pane.Current.Status.PaneID = pane.Metadata.ID
			observation.Panes = append(observation.Panes, pane)
		}
		return observation
	}
	current := sample(statuspkg.StateWorking)
	reads := 0
	observe := monitorAttentionObserver("", func(context.Context, string) (statuspkg.SessionObservation, error) {
		reads++
		return current, nil
	})
	_, _ = observe(t.Context(), "batch")
	store.failAt = 2
	current = sample(statuspkg.StateIdle)
	originalAt := current.ObservedAt
	_, _ = observe(t.Context(), "batch")
	rows, err := store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 1 || len(store.attempts) != 2 {
		t.Fatalf("partial batch did not stop at the failed event: events=%+v attempts=%+v err=%v", rows, store.attempts, err)
	}
	firstKey, failedKey := rows[0].DedupKey, store.attempts[1].DedupKey
	store.failAll = true
	// Observation still serves timeline/recovery while persistence is down,
	// but these alternating states must not accumulate another event batch.
	const unavailableScans = 12
	for scan := range unavailableScans {
		agentState := statuspkg.StateWorking
		if scan%2 == 1 {
			agentState = statuspkg.StateIdle
		}
		current = sample(agentState)
		observed, err := observe(t.Context(), "batch")
		if err != nil || !observed.ObservedAt.Equal(current.ObservedAt) || len(observed.Panes) != 3 {
			t.Fatalf("attention outage blocked canonical observation: observation=%+v err=%v", observed, err)
		}
		if reads != scan+3 || len(store.attempts) != scan+3 || store.attempts[len(store.attempts)-1].DedupKey != failedKey {
			t.Fatalf("outage advanced the batch or retried more than once per scan: reads=%d attempts=%+v", reads, store.attempts)
		}
	}
	store.failAll = false
	current = sample(statuspkg.StateWorking)
	_, _ = observe(t.Context(), "batch")
	rows, err = store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 3 {
		t.Fatalf("recovery lost the batch or admitted outage transitions: events=%+v err=%v", rows, err)
	}
	for i, event := range rows {
		var details struct {
			PaneID string `json:"pane_id"`
		}
		if err := json.Unmarshal([]byte(event.Details), &details); err != nil {
			t.Fatal(err)
		}
		if details.PaneID != fmt.Sprintf("%%%d", 34+i) || !event.Ts.Equal(originalAt) {
			t.Fatalf("pending batch changed occurrence time or order: events=%+v", rows)
		}
	}
	if rows[0].DedupKey != firstKey || rows[1].DedupKey != failedKey {
		t.Fatalf("partial batch replayed a committed event or changed retry identity: %+v", rows)
	}
	current = sample(statuspkg.StateIdle)
	_, _ = observe(t.Context(), "batch")
	_, _ = observe(t.Context(), "batch")
	rows, err = store.GetAttentionEventsSince(0, 100)
	if err != nil || len(rows) != 6 {
		t.Fatalf("new idle episodes after recovery were lost or duplicated: events=%+v err=%v", rows, err)
	}
	for i := range 3 {
		if rows[i].DedupKey == rows[i+3].DedupKey || !rows[i+3].Ts.Equal(current.ObservedAt) {
			t.Fatalf("new idle occurrence inherited its predecessor's identity: events=%+v", rows)
		}
	}
}

func TestMonitorAttentionObservesTrackerDespitePaneCaptureFailure(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	feed := monitorAttentionTestFeed(t)
	project := t.TempDir()
	trackerDir := filepath.Join(project, ".beads")
	if err := os.Mkdir(trackerDir, 0700); err != nil {
		t.Fatal(err)
	}
	trackerPath := filepath.Join(trackerDir, "issues.jsonl")
	if err := os.WriteFile(trackerPath, []byte("{\"id\":\"self-picked\",\"status\":\"batch_pending\",\"title\":\"Handed off task\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	captured := make(chan struct{})
	var once sync.Once
	observe := monitorAttentionObserver(project, func(context.Context, string) (statuspkg.SessionObservation, error) {
		once.Do(func() { close(captured) })
		return statuspkg.SessionObservation{}, errors.New("tmux capture unavailable")
	})
	var scans int
	var scanErr error
	refresh := func(ctx context.Context) error {
		select {
		case <-captured:
		case <-ctx.Done():
			return ctx.Err()
		}
		scans++
		scanErr = robot.RefreshTrackerAttention(ctx, feed, project)
		if scans == 1 && scanErr == nil {
			scanErr = os.WriteFile(trackerPath, []byte("{\"id\":\"self-picked\",\"status\":\"closed\",\"title\":\"Handed off task\"}\n"), 0600)
		}
		if scanErr != nil || scans == 3 {
			cancel()
		}
		return scanErr
	}
	recordSessionTimeline(ctx, "test", time.Millisecond, observe, refresh)
	if scans != 3 || scanErr != nil {
		t.Fatalf("tracker completed %d scans during capture failure: %v", scans, scanErr)
	}
	rows, _, err := feed.Replay(0, 100)
	// Attention records the symlink-resolved project (macOS t.TempDir() is a
	// /var -> /private/var alias).
	if err != nil || len(rows) != 1 || rows[0].Type != robot.EventTypeBeadClosed || rows[0].Details["project_dir"] != testutil.CanonicalPath(t, project) {
		t.Fatalf("pane failure disabled durable tracker observation: %+v %v", rows, err)
	}
}

func TestMonitorAttentionPublishesIdleWhileTrackerIsBlocked(t *testing.T) {
	feed := monitorAttentionTestFeed(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	stopped := make(chan struct{})
	refresh := func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}

	const session = "slow-tracker"
	calls := 0
	observe := monitorAttentionObserver("", func(ctx context.Context, _ string) (statuspkg.SessionObservation, error) {
		select {
		case <-started:
		case <-ctx.Done():
			return statuspkg.SessionObservation{}, ctx.Err()
		}
		calls++
		switch calls {
		case 1:
			return monitorAttentionObservation(session, statuspkg.StateWorking), nil
		case 2:
			return monitorAttentionObservation(session, statuspkg.StateIdle), nil
		default:
			cancel()
			return statuspkg.SessionObservation{}, context.Canceled
		}
	})
	recordSessionTimeline(ctx, session, time.Millisecond, observe, refresh)
	select {
	case <-stopped:
	default:
		t.Fatal("timeline returned with the tracker refresh still running")
	}
	rows, _, err := feed.Replay(0, 100)
	if calls != 3 || err != nil || len(rows) != 1 || rows[0].Type != robot.EventTypeAgentIdle || rows[0].Session != session {
		t.Fatalf("pane handoff during blocked tracker scan: calls=%d events=%+v err=%v", calls, rows, err)
	}
}

func TestAccountRotationMonitorStopJoinsInFlightRecovery(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	manifest, _ := accountRotationMonitorFixture(t)
	if err := resilience.SaveManifest(manifest); err != nil {
		t.Fatal(err)
	}
	entered, canceled, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseRecovery := func() { releaseOnce.Do(func() { close(release) }) }
	newAccountRotationRunner = func(session string, options coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
		if session != manifest.Session || len(options.Targets) != 1 || options.Targets["%41"].ProjectDir != manifest.ProjectDir || options.Config == nil || !options.Config.Integrations.CAAM.AutoFailover {
			return nil, errors.New("resident lost its explicit launch scope")
		}
		return recordingAccountRotationRunner{
			run: func(ctx context.Context) []coordinator.AccountFailoverDecision {
				close(entered)
				<-ctx.Done()
				close(canceled)
				<-release
				return nil
			},
			close: func() error { close(closed); return nil },
		}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := newMonitorCmd()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{manifest.Session})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	t.Cleanup(func() {
		cancel()
		releaseRecovery()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Error("resident runner did not close")
		}
	})
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("resident exited before its first account check: %v", err)
	case <-ctx.Done():
		t.Fatal("resident did not begin account monitoring")
	}
	status, err := resilience.ReadSessionMonitorStatus(manifest.Session)
	if err != nil || status == nil || !status.Healthy || !status.AccountRotation {
		t.Fatalf("active resident status = %+v, %v", status, err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- resilience.StopSessionMonitor(ctx, manifest.Session) }()
	select {
	case <-canceled:
	case err := <-stopped:
		t.Fatalf("stop returned before cancellation reached the checker: %v", err)
	case <-ctx.Done():
		t.Fatal("stop did not cancel in-flight recovery")
	}
	select {
	case err := <-stopped:
		t.Fatalf("stop acknowledged while recovery was still in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	releaseRecovery()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("quiescent stop failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("stop did not acknowledge the joined runner")
	}
	select {
	case <-closed:
	default:
		t.Fatal("resident owner was released before its runner closed")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("monitor command returned an error after a clean stop: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("monitor command did not return after stop")
	}
}

func TestAccountRotationMonitorRequiresAuthorizationBeforeChecks(t *testing.T) {
	manifest, _ := accountRotationMonitorFixture(t)
	ran, closed := false, false
	newAccountRotationRunner = func(string, coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
		return recordingAccountRotationRunner{
			run:   func(context.Context) []coordinator.AccountFailoverDecision { ran = true; return nil },
			close: func() error { closed = true; return nil },
		}, nil
	}
	want := errors.New("parent authorization canceled")
	err := runAccountRotationMonitor(t.Context(), manifest, func(context.Context, io.ReadCloser) error { return want })
	if !errors.Is(err, want) || ran || !closed {
		t.Fatalf("authorization refusal = %v, ran=%t closed=%t", err, ran, closed)
	}
}

func TestAccountRotationMonitorRejectsChangedScopeBeforeAcknowledgment(t *testing.T) {
	for _, cause := range []string{"missing_pane", "wrong_provider", "replaced_session", "replaced_during_preflight", "empty_scope", "remote"} {
		t.Run(cause, func(t *testing.T) {
			manifest, dir := accountRotationMonitorFixture(t)
			acknowledged, ran := false, false
			newAccountRotationRunner = func(string, coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
				return recordingAccountRotationRunner{run: func(context.Context) []coordinator.AccountFailoverDecision { ran = true; return nil }}, nil
			}
			switch cause {
			case "missing_pane":
				manifest.Agents[0].PaneID = "%99"
			case "wrong_provider":
				manifest.Agents[0].Type = "cod"
			case "replaced_session":
				manifest.SessionIdentity = "700:$2:1770000001"
			case "replaced_during_preflight":
				swarmPreflightAccountRotation = func(context.Context, config.CAAMConfig) error {
					return os.WriteFile(filepath.Join(dir, "identity"), []byte("701:$1:1770000000"), 0600)
				}
			case "empty_scope":
				manifest.Agents = nil
			case "remote":
				tmux.DefaultClient.Remote = "test@host"
			}
			err := runAccountRotationMonitor(t.Context(), manifest, func(context.Context, io.ReadCloser) error { acknowledged = true; return nil })
			if err == nil || acknowledged || ran {
				t.Fatalf("changed startup scope accepted: err=%v acknowledged=%t ran=%t", err, acknowledged, ran)
			}
		})
	}
}

func TestAccountRotationMonitorPassesLiveScopeGuardToRecovery(t *testing.T) {
	manifest, dir := accountRotationMonitorFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked := false
	newAccountRotationRunner = func(_ string, options coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
		if options.ValidateScope == nil {
			t.Fatal("resident recovery has no scope guard")
		}
		return recordingAccountRotationRunner{run: func(ctx context.Context) []coordinator.AccountFailoverDecision {
			if err := options.ValidateScope(ctx); err != nil {
				t.Errorf("original session refused: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "identity"), []byte("701:$1:1770000000"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := options.ValidateScope(ctx); err == nil {
				t.Error("scope guard reused the pre-poll identity after server replacement")
			}
			checked = true
			cancel()
			return nil
		}}, nil
	}
	if err := runAccountRotationMonitor(ctx, manifest, func(context.Context, io.ReadCloser) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("recovery runner was not exercised")
	}
}

func TestAccountRotationMonitorStopsBeforeCheckingReplacementSession(t *testing.T) {
	manifest, dir := accountRotationMonitorFixture(t)
	ran, closed := false, false
	newAccountRotationRunner = func(string, coordinator.AccountFailoverOptions) (accountRotationRunner, error) {
		return recordingAccountRotationRunner{
			run:   func(context.Context) []coordinator.AccountFailoverDecision { ran = true; return nil },
			close: func() error { closed = true; return nil },
		}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := runAccountRotationMonitor(ctx, manifest, func(context.Context, io.ReadCloser) error {
		return os.WriteFile(filepath.Join(dir, "identity"), []byte("700:$2:1770000001"), 0600)
	})
	if err == nil || !strings.Contains(err.Error(), "original session was replaced") || ran || !closed {
		t.Fatalf("replacement session handling = %v, ran=%t closed=%t", err, ran, closed)
	}
}

func TestMonitorSnapshotCancellationStopsCapture(t *testing.T) {
	manifest, dir := accountRotationMonitorFixture(t)
	t.Setenv("NTM_SWARM_BLOCK", "capture-pane")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	outputs := make(map[string]string)
	go func() {
		defer close(done)
		captureSessionOutputs(ctx, manifest.Session, outputs)
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "blocked")); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatal("snapshot returned before capture began")
		case <-ctx.Done():
			t.Fatal("snapshot capture never started")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case <-done:
		if len(outputs) != 0 {
			t.Fatalf("canceled capture published output: %v", outputs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot kept the resident busy after owner cancellation")
	}
}

func TestMonitorSummarySkipsCanceledOwner(t *testing.T) {
	manifest, _ := accountRotationMonitorFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	generateEndSessionSummary(ctx, manifest.Session, map[string]string{"%41": "Finished implementation"}, manifest)
	if _, err := os.Stat(filepath.Join(manifest.ProjectDir, ".ntm", "summaries")); !os.IsNotExist(err) {
		t.Fatalf("explicit owner cancellation created summary work: %v", err)
	}
}

func TestMonitorRemoteInvocationDoesNotCreateOwnership(t *testing.T) {
	manifest, _ := accountRotationMonitorFixture(t)
	tmux.DefaultClient.Remote = "recording@host"
	cmd := newMonitorCmd()
	cmd.SetArgs([]string{manifest.Session})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "local tmux sessions") {
		t.Fatalf("remote monitor invocation was accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(resilience.ManifestDir(), "monitors")); !os.IsNotExist(err) {
		t.Fatalf("remote monitor invocation touched local ownership files: %v", err)
	}
}

// TestOpenDurableAttentionFeedPersistsBusAndActuationEvents: the internal
// monitor publishes agent lifecycle events on its process bus, and `ntm
// coordinator run` publishes actuation records on the global feed. Both used
// to stay in that process (webhooks only / an in-memory feed). Through the
// durable feed they reach the store that --robot-attention reads (bd-viwo4).
func TestOpenDurableAttentionFeedPersistsBusAndActuationEvents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	wasLive := busEventsPersistedLive.Load()
	t.Cleanup(func() { busEventsPersistedLive.Store(wasLive) })

	closeAttention, err := openDurableAttentionFeed()
	if err != nil {
		t.Fatalf("openDurableAttentionFeed: %v", err)
	}
	t.Cleanup(closeAttention)
	events.DefaultBus.PublishSync(events.NewWebhookEvent(events.WebhookAgentCrashed, "durable-attention", "2", "claude", "agent crashed", nil))
	robot.GetAttentionFeed().PublishActuation(robot.ActuationRecord{
		Session: "durable-attention",
		Action:  "rotate",
		Stage:   robot.ActuationStageRequest,
		Summary: "context rotation enqueued for durable-attention__cc_2",
	})
	closeAttention()

	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("reopen state store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	stored, err := store.GetAttentionEventsSince(0, 100)
	if err != nil {
		t.Fatalf("read attention events: %v", err)
	}
	var crash, actuation bool
	for _, event := range stored {
		if event.SessionName != "durable-attention" {
			continue
		}
		switch {
		case strings.Contains(event.Summary, "rotation enqueued"):
			actuation = true
		case event.Source == "event_bus.webhook" && event.Pane == "2" && event.Actionability == "action_required":
			crash = true // the normalizer files a crash as an agent error that needs action
		}
	}
	if !crash || !actuation {
		t.Fatalf("durable store events (crash=%v actuation=%v): %+v", crash, actuation, stored)
	}
	if !busEventsPersistedLive.Load() {
		t.Fatal("a live bus subscription must mark the process so its exit does not replay events")
	}
}

// The monitor emits its session-ended event through the async emitter right
// before it returns; closing the durable feed must not drop it.
func TestDurableAttentionFeedCloseDeliversEventsEmittedJustBefore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	wasLive := busEventsPersistedLive.Load()
	t.Cleanup(func() { busEventsPersistedLive.Store(wasLive) })

	closeAttention, err := openDurableAttentionFeed()
	if err != nil {
		t.Fatalf("openDurableAttentionFeed: %v", err)
	}
	t.Cleanup(closeAttention)
	events.DefaultEmitter().Emit(events.NewWebhookEvent(events.WebhookSessionEnded, "close-drain", "", "", "Session close-drain ended", nil))
	closeAttention()

	store, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("reopen state store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	stored, err := store.GetAttentionEventsSince(0, 100)
	if err != nil {
		t.Fatalf("read attention events: %v", err)
	}
	for _, event := range stored {
		if event.SessionName == "close-drain" && strings.Contains(event.Summary, "session ended") {
			return
		}
	}
	t.Fatalf("session-ended event emitted just before close was not stored: %+v", stored)
}

// A short-lived command's webhook events reach the durable feed at exit: the
// emitter publishes asynchronously, and the process used to exit with them
// (bd-viwo4). A process whose feed subscribed live skips the replay, so nothing
// is stored twice.
func TestPersistEmittedBusEventsStoresShortLivedCommandEvents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	wasLive := busEventsPersistedLive.Load()
	t.Cleanup(func() { busEventsPersistedLive.Store(wasLive) })
	if robotStateStore != nil || robotPersistenceFeed != nil {
		t.Fatal("robot persistence is unexpectedly open")
	}
	stored := func(session string) []state.StoredAttentionEvent {
		t.Helper()
		store, err := state.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatalf("open state store: %v", err)
		}
		defer store.Close()
		if err := store.Migrate(); err != nil {
			t.Fatalf("migrate state store: %v", err)
		}
		all, err := store.GetAttentionEventsSince(0, 100)
		if err != nil {
			t.Fatalf("read attention events: %v", err)
		}
		var rows []state.StoredAttentionEvent
		for _, event := range all {
			if event.SessionName == session {
				rows = append(rows, event)
			}
		}
		return rows
	}
	emitAndPersist := func(session string, live bool) {
		t.Helper()
		bus := events.NewEventBus(100)
		emitter := events.NewEventEmitter(bus, 16)
		busEventsPersistedLive.Store(live)
		emitter.Emit(events.NewWebhookEvent(events.WebhookBeadFailed, session, "", "", "bead failed", map[string]string{"bead_id": "bd-1"}))
		emitter.Emit(events.NewWebhookEvent(events.WebhookSessionCreated, session, "", "", "session created", nil))
		persistEmittedBusEvents(emitter, bus)
	}

	emitAndPersist("live-subscriber", true)
	if rows := stored("live-subscriber"); len(rows) != 0 {
		t.Fatalf("replayed events a live subscription already stored: %+v", rows)
	}

	emitAndPersist("plain-command", false)
	rows := stored("plain-command")
	if len(rows) != 2 || rows[0].Actionability != "action_required" || !strings.Contains(rows[0].Summary, "bead failed") || !strings.Contains(rows[1].Summary, "session created") || rows[0].Cursor >= rows[1].Cursor {
		t.Fatalf("plain command rows = %+v, want bead failed (action_required) then session created", rows)
	}

	if err := initializeRobotPersistence(context.Background(), false); err != nil {
		t.Fatalf("initializeRobotPersistence: %v", err)
	}
	t.Cleanup(closeRobotPersistence)
	emitAndPersist("robot-command", false)
	closeRobotPersistence()
	if rows := stored("robot-command"); len(rows) != 2 {
		t.Fatalf("robot command rows = %+v, want both emitted events through its persistence feed", rows)
	}
}

type shutdownRetryAttentionStore struct {
	*state.Store
	mu       sync.Mutex
	failNext bool
}

func (s *shutdownRetryAttentionStore) AppendAttentionEvent(event *state.StoredAttentionEvent) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext {
		s.failNext = false
		return 0, errors.New("temporary shutdown-test write failure")
	}
	return s.Store.AppendAttentionEvent(event)
}

func TestCloseRobotPersistenceFlushesRetryBeforeStoreClose(t *testing.T) {
	if robotStateStore != nil || robotPersistenceFeed != nil {
		t.Fatal("robot persistence is unexpectedly open")
	}
	t.Cleanup(func() {
		closeRobotPersistence()
		robot.SetAttentionFeed(nil)
	})

	path := filepath.Join(t.TempDir(), "state.db")
	store := &shutdownRetryAttentionStore{Store: openFastCLIStateStore(t, path), failNext: true}
	feedConfig := robot.DefaultAttentionFeedConfig()
	feedConfig.HeartbeatInterval = 0
	feedConfig.RetryInterval = time.Hour // Only shutdown should retry this write.
	feed := robot.NewAttentionFeed(feedConfig, robot.WithAttentionStore(store))
	robotStateStore, robotPersistenceFeed = store.Store, feed
	robot.SetAttentionFeed(feed)

	event := robot.AttentionEvent{
		Ts: time.Now().UTC().Format(time.RFC3339Nano), Session: "shutdown-retry", Pane: 3,
		Category: robot.EventCategoryAgent, Type: robot.EventTypeAgentIdle,
		Source: "shutdown_test", Actionability: robot.ActionabilityInteresting, Severity: robot.SeverityInfo,
		Summary: "agent became idle before command shutdown", DedupKey: "shutdown-retry:idle",
	}
	if appended := feed.Append(event); appended.Cursor != 0 {
		t.Fatalf("failed write advertised cursor %d", appended.Cursor)
	}
	if stats := feed.Stats(); stats.PendingWrites != 1 {
		t.Fatalf("failed write was not queued: %+v", stats)
	}

	closeRobotPersistence()
	if robotStateStore != nil || robotPersistenceFeed != nil || robotRuntime != nil {
		t.Fatal("robot persistence retained closed resources")
	}
	if _, err := feed.AppendDurable(event); !errors.Is(err, robot.ErrAttentionFeedStopped) {
		t.Fatalf("closed owner still accepts writes: %v", err)
	}

	reader, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	rows, err := reader.GetAttentionEventsSince(0, 10)
	if err != nil || len(rows) != 1 || rows[0].DedupKey != event.DedupKey || rows[0].SessionName != event.Session {
		t.Fatalf("shutdown closed SQLite before retry was durable: rows=%+v err=%v", rows, err)
	}
}

func TestCloseRobotPersistencePreservesReplacementFeed(t *testing.T) {
	if robotStateStore != nil || robotPersistenceFeed != nil {
		t.Fatal("robot persistence is unexpectedly open")
	}
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	t.Cleanup(func() {
		closeRobotPersistence()
		robot.SetAttentionFeed(nil)
	})
	if err := initializeRobotPersistence(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if robotPersistenceFeed == nil || robotPersistenceFeed != robot.PeekAttentionFeed() {
		t.Fatal("robot persistence did not retain its feed ownership")
	}
	ownedStore := robotStateStore
	replacement := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour})
	robot.SetAttentionFeed(replacement)

	closeRobotPersistence()
	closeRobotPersistence() // A repeated close must not touch the replacement.
	if robot.PeekAttentionFeed() != replacement {
		t.Fatal("closing robot persistence detached another owner's feed")
	}
	if err := ownedStore.DB().Ping(); err == nil {
		t.Fatal("robot persistence did not close its own store")
	}
	if appended := replacement.Append(robot.AttentionEvent{
		Category: robot.EventCategoryAgent, Type: robot.EventTypeAgentIdle,
		Session: "replacement", Source: "shutdown_test", Summary: "replacement remains live",
	}); appended.Cursor == 0 {
		t.Fatal("closing robot persistence stopped the replacement feed")
	}
}

func TestOpenStoreAttentionFeedClosePreservesReplacementFeed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NTM_CONFIG", filepath.Join(dir, "config.toml"))
	seedCLIStateDB(t, filepath.Join(dir, "state.db"))
	t.Cleanup(func() { robot.SetAttentionFeed(nil) })
	_, closeAttention, err := openStoreAttentionFeed()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeAttention)
	replacement := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 16, RetentionPeriod: time.Hour})
	robot.SetAttentionFeed(replacement)

	closeAttention()
	if robot.PeekAttentionFeed() != replacement {
		t.Fatal("closing an old store-backed feed detached its replacement")
	}
	if appended := replacement.Append(robot.AttentionEvent{
		Category: robot.EventCategoryAgent, Type: robot.EventTypeAgentIdle,
		Session: "replacement", Source: "shutdown_test", Summary: "replacement remains live",
	}); appended.Cursor == 0 {
		t.Fatal("closing an old store-backed feed stopped its replacement")
	}
}

func TestSummarizeMonitorRecoveryReportsDetectorCounts(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.ContextRotation.Recovery.Enabled = true
	cfg.ContextRotation.Recovery.CooldownSeconds = 30
	cri := monitorCompactionRecovery(cfg)
	if cri == nil {
		t.Fatal("expected CompactionRecoveryIntegration")
	}

	paneID := "%17"
	cri.Detector().Check("initial transcript baseline\n", "claude", paneID)
	if ev := cri.Detector().Check("initial transcript baseline\nConversation compacted\n", "claude", paneID); ev == nil {
		t.Fatal("expected compaction event detection")
	}

	summary := summarizeMonitorRecovery(cri, paneID)
	if summary.PaneCompactions != 1 || summary.SessionCompactions != 1 {
		t.Fatalf("summarizeMonitorRecovery() = %+v, want 1 pane and 1 session compaction", summary)
	}
	if summary.RecoveryCount != 0 || summary.LastRecoveryAt != "" {
		t.Fatalf("summarizeMonitorRecovery() before send = %+v, want 0 recoveries", summary)
	}
}
