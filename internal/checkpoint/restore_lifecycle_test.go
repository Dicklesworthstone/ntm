package checkpoint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/testutil"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type restoreFixture struct {
	dir        string
	bin        string
	client     *tmux.Client
	log        string
	ready      string
	cfgDir     string
	optionsDir string
	paneDirs   string
	count      string
	launched   string
	payload    string
	deliveries string
	launchLog  string
	topology   string
	screen     string
	captureLog string
}

func (f *restoreFixture) set(t *testing.T, key, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.cfgDir, key), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *restoreFixture) restorer(storage *Storage) *Restorer {
	var r *Restorer
	if storage == nil {
		r = NewRestorer()
	} else {
		r = NewRestorerWithStorage(storage)
	}
	r.client = f.client
	return r
}

func (f *restoreFixture) capturer(storage *Storage) *Capturer {
	var c *Capturer
	if storage == nil {
		c = NewCapturer()
	} else {
		c = NewCapturerWithStorage(storage)
	}
	c.client = f.client
	return c
}

// The fixture emits the real list-panes schema and recognized absence errors.
// Blocking a tmux subprocess proves cancellation reaches an in-flight command,
// rather than merely changing an in-memory status after all mutations finish.
func restoreLifecycleFixture(t *testing.T) *restoreFixture {
	t.Helper()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "cfg")
	optionsDir := filepath.Join(dir, "options")
	paneDirs := filepath.Join(dir, "pane-directories")
	for _, sub := range []string{cfgDir, optionsDir, paneDirs} {
		if err := os.Mkdir(sub, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f := &restoreFixture{
		dir:        dir,
		bin:        filepath.Join(dir, "tmux"),
		log:        filepath.Join(dir, "calls"),
		ready:      filepath.Join(dir, "ready"),
		cfgDir:     cfgDir,
		optionsDir: optionsDir,
		paneDirs:   paneDirs,
		count:      filepath.Join(dir, "count"),
		launched:   filepath.Join(dir, "launched"),
		payload:    filepath.Join(dir, "payload"),
		deliveries: filepath.Join(dir, "deliveries"),
		launchLog:  filepath.Join(dir, "launches"),
		topology:   filepath.Join(dir, "topology"),
		screen:     filepath.Join(dir, "screen"),
		captureLog: filepath.Join(dir, "captures"),
	}
	if err := os.WriteFile(f.screen, []byte("captured checkpoint context\n❯ \n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.set(t, "boot_captures", "0")
	f.set(t, "start_command", "claude")
	f.set(t, "agent_type", "cc")
	f.set(t, "pane_offset", "0")
	f.set(t, "start_dead", "0")

	if err := os.Symlink(restoreLifecycleStubScript, f.bin); err != nil {
		t.Fatal(err)
	}
	client := tmux.NewClient("")
	client.Binary = f.bin
	client.MaxSendDelay = 2 * time.Millisecond
	f.client = client
	return f
}

func lifecycleCheckpoint(t *testing.T, count int) *Checkpoint {
	t.Helper()
	cp := &Checkpoint{SessionName: "restore_lifecycle", WorkingDir: t.TempDir()}
	for i := 0; i < count; i++ {
		cp.Session.Panes = append(cp.Session.Panes, PaneState{Index: i, WindowIndex: 0, AgentType: "cc", Command: "claude"})
	}
	return cp
}

func TestRestoreLifecyclePreflightDoesNotReplaceSession(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	r := f.restorer(nil)
	for _, tc := range []struct {
		name string
		cp   *Checkpoint
		opts RestoreOptions
	}{
		{"empty", lifecycleCheckpoint(t, 0), RestoreOptions{Force: true}},
		{"invalid name", &Checkpoint{SessionName: "bad:name", Session: SessionState{Panes: []PaneState{{AgentType: "user"}}}}, RestoreOptions{Force: true}},
		{"invalid command", &Checkpoint{SessionName: "restore_lifecycle", Session: SessionState{Panes: []PaneState{{AgentType: "cc", Command: "claude\x00bad"}}}}, RestoreOptions{Force: true}},
		{"negative scrollback", lifecycleCheckpoint(t, 1), RestoreOptions{Force: true, ScrollbackLines: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := r.RestoreFromCheckpointContext(context.Background(), tc.cp, tc.opts); err == nil {
				t.Fatal("invalid restore request was accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.RestoreFromCheckpointContext(ctx, lifecycleCheckpoint(t, 1), RestoreOptions{Force: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancellation lost: %v", err)
	}
	if data, err := os.ReadFile(f.log); err == nil && len(data) != 0 {
		t.Fatalf("preflight failure reached tmux: %s", data)
	}
}

func TestRestoreLifecycleCancelsInFlightOperations(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"new-session", "split-window", "select-layout", "respawn-pane", "list-panes"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			f.set(t, "block", operation)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cp := lifecycleCheckpoint(t, 2)
			type outcome struct {
				result *RestoreResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				result, err := f.restorer(nil).RestoreFromCheckpointContext(ctx, cp, RestoreOptions{SkipGitCheck: true, InjectContext: true})
				done <- outcome{result, err}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(f.ready); err == nil {
					break
				}
				select {
				case out := <-done:
					t.Fatalf("restore returned before %s rendezvous: %+v, %v", operation, out.result, out.err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s did not start", operation)
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			select {
			case out := <-done:
				if !errors.Is(out.err, context.Canceled) || out.result == nil || !out.result.Interrupted {
					t.Fatalf("missing interruption/error/partial result: %+v, %v", out.result, out.err)
				}
				if out.result.ContextInjected || out.result.Stage == "completed" {
					t.Fatalf("cancelled restore claimed completion: %+v", out.result)
				}
				if operation == "select-layout" && out.result.PanesRestored != 2 {
					t.Fatalf("layout cancellation lost already created panes: %+v", out.result)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("cancellation did not stop the in-flight tmux command")
			}
			data, err := os.ReadFile(f.log)
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Fields(string(data))
			if len(calls) == 0 || calls[len(calls)-1] != operation {
				t.Fatalf("restore performed more operations after cancellation: %v", calls)
			}
			if strings.Contains(string(data), "kill-session") {
				t.Fatalf("cancelled restore destroyed partially restored session: %s", data)
			}
		})
	}
}

func TestRestoreLifecycleReportsPartialFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		operation, stage string
		panes            int
		titleIndex       int
	}{
		{"split-window", "restoring_layout", 1, -1},
		{"select-layout", "restoring_layout", 2, -1},
		{"respawn-pane", "starting_agents", 2, -1},
		{"select-pane", "creating_session", 1, 0},
		{"select-pane", "restoring_layout", 2, 1},
	} {
		t.Run(tc.stage+"/"+tc.operation, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			f.set(t, "fail", tc.operation)
			cp := lifecycleCheckpoint(t, 2)
			if tc.titleIndex >= 0 {
				cp.Session.Panes[tc.titleIndex].Title = "restore_lifecycle__cc_1"
			}
			out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{SkipGitCheck: true, InjectContext: true})
			if err == nil || out == nil || out.PanesRestored != tc.panes || out.Stage != tc.stage {
				t.Fatalf("partial failure was hidden: %+v, %v", out, err)
			}
			if out.ContextInjected || out.Interrupted {
				t.Fatalf("incorrect partial outcome: %+v", out)
			}
			calls, _ := os.ReadFile(f.log)
			if strings.Contains(string(calls), "paste-buffer") || strings.Contains(string(calls), "kill-session") {
				t.Fatalf("failed restore injected context or destroyed partial work: %s", calls)
			}
		})
	}
}

func TestRestoreLifecycleDryRunAndOperationIsolation(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	r := f.restorer(nil)
	cp := lifecycleCheckpoint(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = r.RestoreFromCheckpointContext(ctx, cp, RestoreOptions{})
	f.set(t, "exists", "1")
	out, err := r.RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{DryRun: true, Force: true})
	if err != nil || out == nil || out.Stage != "validated" || out.PanesRestored != 2 {
		t.Fatalf("operation-local cancellation leaked: %+v, %v", out, err)
	}
	calls, _ := os.ReadFile(f.log)
	if strings.TrimSpace(string(calls)) != "has-session" {
		t.Fatalf("dry run mutated tmux: %s", calls)
	}
}

func TestRestoreLifecycleCompletesRealStages(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), lifecycleCheckpoint(t, 2), RestoreOptions{SkipGitCheck: true})
	if err != nil || out == nil || out.Stage != "completed" || out.PanesRestored != 2 || out.Interrupted {
		t.Fatalf("restore failed: %+v, %v", out, err)
	}
	calls, _ := os.ReadFile(f.log)
	for _, op := range []string{"new-session", "split-window", "respawn-pane", "list-panes"} {
		if !strings.Contains(string(calls), op) {
			t.Fatalf("restore skipped %s: %s", op, calls)
		}
	}
}

func TestRestoreLaunchForegroundLifecycle(t *testing.T) {
	terminal := testutil.NewForegroundShellFixture(t)
	f := restoreLifecycleFixture(t)
	cp := lifecycleCheckpoint(t, 1)
	cp.WorkingDir = terminal.WorkDir
	cp.Session.Panes[0].WorkingDir = terminal.WorkDir
	cp.Session.Panes[0].LaunchSpec = &tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: terminal.Command,
	}
	out, err := f.restorer(nil).RestoreFromCheckpointContext(t.Context(), cp, RestoreOptions{SkipGitCheck: true})
	if err != nil || out == nil || out.Stage != "completed" {
		t.Fatalf("public restore did not prepare its launch: %+v, %v", out, err)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "launch-argv"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	wantPrefix := []string{"respawn-pane", "-k", "-c", terminal.WorkDir, "-t", "%0", "/bin/sh", "-p", "-c"}
	if len(args) != len(wantPrefix)+1 || !reflect.DeepEqual(args[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("restore did not preserve cwd and pinned shell argv: %q", args)
	}
	// Execute the exact argv emitted by the public restore at the tmux
	// boundary. This checks real PTY/process behavior without requiring a
	// tmux server or pretending a recorded transport is a live server.
	command := make([]string, len(args)-6)
	for i, arg := range args[6:] {
		command[i] = tmux.ShellQuote(arg)
	}
	if err := terminal.Start(strings.Join(command, " ")); err != nil {
		t.Fatal(err)
	}
	evidence := terminal.AssertLifecycle()
	if tmux.PaneCommandIsShell(evidence.ProviderCommand) || !tmux.PaneCommandIsShell(evidence.ShellCommand) {
		t.Fatalf("queued input cannot distinguish live provider from exited wrapper: %+v", evidence)
	}
}

func TestWaitForRestoreInterruptsDelay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForRestore(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
	if err := waitForRestore(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
}

func saveLifecycleScrollback(t *testing.T, cp *Checkpoint, contents []string) *Storage {
	t.Helper()
	cp.ID = "context-safety"
	cp.Version = CurrentVersion
	cp.CreatedAt = time.Now()
	cp.PaneCount = len(cp.Session.Panes)
	storage := NewStorageWithDir(t.TempDir())
	if err := storage.Save(cp); err != nil {
		t.Fatal(err)
	}
	for i, content := range contents {
		cp.Session.Panes[i].ID = fmt.Sprintf("%%%d", i+100)
		path, err := storage.SaveScrollback(cp.SessionName, cp.ID, cp.Session.Panes[i].ID, content)
		if err != nil {
			t.Fatal(err)
		}
		cp.Session.Panes[i].ScrollbackFile = path
	}
	// Capture saves again after writing scrollback so the artifact-integrity
	// manifest covers it; restore refuses a referenced artifact without one.
	if err := storage.Save(cp); err != nil {
		t.Fatal(err)
	}
	return storage
}

func TestRestoreLifecycleInjectsContextOnlyIntoAgents(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	cp := lifecycleCheckpoint(t, 4)
	cp.Session.Panes[0].AgentType = "user"
	cp.Session.Panes[0].Command = "bash"
	cp.Session.Panes[2].AgentType = "unknown"
	cp.Session.Panes[2].Command = "claude"
	cp.Session.Panes[3].AgentType = "unrecognized-type"
	cp.Session.Panes[3].Command = "claude"
	storage := saveLifecycleScrollback(t, cp, []string{
		"printf 'shell transcript must never run'\n",
		"Only this agent context should be delivered",
		"unknown pane transcript must never be submitted",
		"unrecognized pane transcript must never be submitted",
	})
	out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
		SkipGitCheck: true, InjectContext: true,
	})
	if err != nil || out == nil || out.Stage != "completed" || !out.ContextInjected || out.ContextPanesInjected != 1 {
		t.Fatalf("mixed pane restore failed: %+v, %v", out, err)
	}
	payload, err := os.ReadFile(f.payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), "Only this agent context") || strings.Contains(string(payload), "transcript") {
		t.Fatalf("non-agent scrollback reached transport: %s", payload)
	}
	deliveries, err := os.ReadFile(f.deliveries)
	if err != nil {
		t.Fatal(err)
	}
	for _, delivery := range strings.Split(strings.TrimSpace(string(deliveries)), "\n") {
		if !strings.Contains(delivery, "-t %1") {
			t.Fatalf("context was sent to a non-agent pane: %s", deliveries)
		}
	}
	calls, _ := os.ReadFile(f.log)
	if strings.Count(string(calls), "load-buffer") != 1 || strings.Count(string(calls), "paste-buffer") != 1 {
		t.Fatalf("expected exactly one context delivery: %s", calls)
	}
}

func TestRestoreLifecycleRechecksContextRecipient(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"shell", "dead", "empty", "starting", "retagged", "missing", "replacement", "read-error"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			f.set(t, "inject_state", state)
			cp := lifecycleCheckpoint(t, 1)
			storage := saveLifecycleScrollback(t, cp, []string{"agent context"})
			out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
				SkipGitCheck: true, InjectContext: true,
			})
			if err == nil || out == nil || out.Stage != "injecting_context" || out.ContextInjected || out.ContextPanesInjected != 0 {
				t.Fatalf("unsafe/unavailable recipient was accepted: %+v, %v", out, err)
			}
			calls, _ := os.ReadFile(f.log)
			if strings.Contains(string(calls), "load-buffer") || strings.Contains(string(calls), "paste-buffer") || strings.Contains(string(calls), "send-keys") {
				t.Fatalf("unsafe/unavailable pane received context: %s", calls)
			}
		})
	}
}

func TestRestoreLifecycleContextFollowsCreatedPaneIDs(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "inject_state", "reordered")
	cp := lifecycleCheckpoint(t, 2)
	storage := saveLifecycleScrollback(t, cp, []string{"first agent context", "second agent context"})
	out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
		SkipGitCheck: true, InjectContext: true,
	})
	if err != nil || out == nil || out.ContextPanesInjected != 2 {
		t.Fatalf("restore with reordered panes failed: %+v, %v", out, err)
	}
	deliveries, err := os.ReadFile(f.deliveries)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(deliveries)), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], "-t %0") || !strings.Contains(lines[2], "-t %1") {
		t.Fatalf("reordered pane indexes redirected saved context: %s", deliveries)
	}
}

func TestRestoreLifecycleReportsOnlyCompletedContextDeliveries(t *testing.T) {
	t.Parallel()
	t.Run("no captured agent context", func(t *testing.T) {
		t.Parallel()
		f := restoreLifecycleFixture(t)
		cp := lifecycleCheckpoint(t, 1)
		out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{SkipGitCheck: true, InjectContext: true})
		if err != nil || out == nil || out.ContextInjected || out.ContextPanesInjected != 0 {
			t.Fatalf("restore claimed a nonexistent delivery: %+v, %v", out, err)
		}
		calls, _ := os.ReadFile(f.log)
		if strings.Contains(string(calls), "load-buffer") {
			t.Fatalf("restore sent uncaptured context: %s", calls)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		t.Parallel()
		f := restoreLifecycleFixture(t)
		cp := lifecycleCheckpoint(t, 1)
		storage := saveLifecycleScrollback(t, cp, []string{"agent context"})
		out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{DryRun: true, InjectContext: true})
		if err != nil || out == nil || out.ContextInjected || out.ContextPanesInjected != 0 {
			t.Fatalf("dry run claimed delivery: %+v, %v", out, err)
		}
	})
	t.Run("partial failure", func(t *testing.T) {
		t.Parallel()
		t.Run("default fails closed at preflight even with force", func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			cp := lifecycleCheckpoint(t, 3)
			storage := saveLifecycleScrollback(t, cp, []string{"delivered agent context"})
			cp.Session.Panes[1].ScrollbackFile = "panes/missing-first.txt"
			cp.Session.Panes[2].ScrollbackFile = "panes/missing-second.txt"
			out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
				Force: true, SkipGitCheck: true, InjectContext: true,
			})
			if !errors.Is(err, ErrArtifactIntegrity) {
				t.Fatalf("expected ErrArtifactIntegrity when AllowDegradedContext is false, got: %v", err)
			}
			if out == nil || out.Stage != "validating" || out.PanesRestored != 0 || out.ContextInjected || out.ContextPanesInjected != 0 {
				t.Fatalf("restore progressed past validating without AllowDegradedContext: %+v", out)
			}
			calls, _ := os.ReadFile(f.log)
			if strings.Contains(string(calls), "new-session") || strings.Contains(string(calls), "load-buffer") {
				t.Fatalf("preflight failure mutated tmux session: %s", calls)
			}
		})

		t.Run("allow degraded context injects intact panes and reports missing pane errors", func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			cp := lifecycleCheckpoint(t, 3)
			storage := saveLifecycleScrollback(t, cp, []string{"delivered agent context"})
			cp.Session.Panes[1].ScrollbackFile = "panes/missing-first.txt"
			cp.Session.Panes[2].ScrollbackFile = "panes/missing-second.txt"
			out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
				SkipGitCheck: true, InjectContext: true, AllowDegradedContext: true,
			})
			if err == nil || out == nil || !out.ContextInjected || out.ContextPanesInjected != 1 || out.PanesRestored != 3 || out.Stage != "injecting_context" {
				t.Fatalf("partial delivery was lost: %+v, %v", out, err)
			}
			if !strings.Contains(err.Error(), "checkpoint pane 1") || !strings.Contains(err.Error(), "checkpoint pane 2") {
				t.Fatalf("restore discarded individual delivery failures: %v", err)
			}
			warnings := strings.Join(out.Warnings, "\n")
			if !strings.Contains(warnings, "panes/missing-first.txt") || !strings.Contains(warnings, "panes/missing-second.txt") {
				t.Fatalf("expected degraded context warnings for missing scrollback files, got: %v", out.Warnings)
			}
		})
	})
}

func TestRestoreLifecycleReconstructsBareRuntimeAgentLaunch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, agentType, captured, launched string
		fallback                            bool
	}{
		{"node-backed codex", "codex", "node", "codex", true},
		{"bun-backed claude", "cc", "/usr/bin/bun", "claude", true},
		{"versioned python", "aider", `"/opt/python3.13"`, "aider", true},
		{"node-backed cursor", "cursor", "node", "cursor-agent", true},
		{"node-backed pi", "pi", "node", "pi", true},
		{"pi alias without a command", "pi-agent", "", "pi", false},
		{"recorded pi launcher", "pi", `/opt/pi --model custom --thinking high`, `/opt/pi --model custom --thinking high`, false},
		{"explicit node script", "codex", `node "/opt/my agents/codex.js" --model o3`, `node "/opt/my agents/codex.js" --model o3`, false},
		{"explicit runtime flags and script", "cc", `bun --cwd "/my project" /opt/agent.js`, `bun --cwd "/my project" /opt/agent.js`, false},
		{"explicit env and script", "cc", `env FOO=bar node /opt/agent.js`, `env FOO=bar node /opt/agent.js`, false},
		{"custom launcher", "cc", `/opt/custom-launcher --fast`, `/opt/custom-launcher --fast`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			// The launched CLI is observed under its interpreter. It need not
			// retain the basename of the command that started it.
			f.set(t, "start_command", "node")
			f.set(t, "agent_type", string(agent.AgentType(tc.agentType).Canonical()))
			cp := lifecycleCheckpoint(t, 1)
			cp.Session.Panes[0].AgentType, cp.Session.Panes[0].Command = tc.agentType, tc.captured
			out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{SkipGitCheck: true})
			if err != nil || out == nil || out.Stage != "completed" {
				t.Fatalf("runtime-backed restoration failed: %+v, %v", out, err)
			}
			launches, err := os.ReadFile(f.launchLog)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(strings.TrimSpace(string(launches)), " "+tc.launched) {
				t.Fatalf("restored command changed or omitted launch argv: %s; want %s", launches, tc.launched)
			}
			fallbackWarned := false
			for _, warning := range out.Warnings {
				fallbackWarned = fallbackWarned || strings.Contains(warning, "without launch arguments")
			}
			if fallbackWarned != tc.fallback {
				t.Fatalf("fallback warning = %v, want %v: %v", fallbackWarned, tc.fallback, out.Warnings)
			}
			calls, err := os.ReadFile(f.log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(calls), "respawn-pane") != 1 {
				t.Fatalf("startup observation killed a healthy wrapped agent: %s", calls)
			}
		})
	}
}

func TestRestoreLifecyclePreservesPaneAfterUncertainStartup(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"launch error", "idle shell", "empty command", "dead process"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			switch failure {
			case "launch error":
				f.set(t, "fail", "respawn-pane")
			case "idle shell":
				f.set(t, "start_command", "bash")
			case "empty command":
				f.set(t, "start_command", "")
			case "dead process":
				f.set(t, "start_dead", "1")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			out, err := f.restorer(nil).RestoreFromCheckpointContext(ctx, lifecycleCheckpoint(t, 1), RestoreOptions{SkipGitCheck: true, InjectContext: true})
			if err == nil || out == nil || out.Stage != "starting_agents" || out.ContextInjected {
				t.Fatalf("startup failure claimed success: %+v, %v", out, err)
			}
			calls, err := os.ReadFile(f.log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(calls), "respawn-pane") != 1 || strings.Contains(string(calls), "kill-session") || strings.Contains(string(calls), "paste-buffer") {
				t.Fatalf("uncertain startup was retried destructively or received context: %s", calls)
			}
		})
	}
}

func TestCheckpointLaunchSpecRoundTripPreservesCommandAndRecoveryDirectory(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	f.set(t, "pane_offset", "100")
	f.set(t, "start_command", "node")
	if err := os.WriteFile(f.count, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude,
		Command: `node '/opt/agent tools/custom-cli.js' --model custom-v2 --effort high --system-prompt 'read all contracts'`,
		Model:   "custom-v2", ModelAlias: "architect", Persona: "architect", ReasoningEffort: "high",
		AgentMailProject: "/source project",
	}
	if err := f.client.SetPaneLaunchSpecContext(context.Background(), "%100", spec); err != nil {
		t.Fatal(err)
	}
	storage := NewStorageWithDir(t.TempDir())
	cp, err := f.capturer(storage).Create("source_session", "launch-round-trip", WithGitCapture(false), func(opts *checkpointOptions) {
		opts.captureAssignments = false
		opts.captureBVSnapshot = false
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if len(cp.Session.Panes) != 1 || cp.Session.Panes[0].Command != "node" || !reflect.DeepEqual(cp.Session.Panes[0].LaunchSpec, &spec) {
		t.Fatalf("capture lost rendered launch configuration: %+v", cp.Session.Panes)
	}
	loaded, err := storage.Load(cp.SessionName, cp.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !reflect.DeepEqual(loaded.Session.Panes[0].LaunchSpec, &spec) {
		t.Fatalf("saved metadata lost launch specification: %+v", loaded.Session.Panes[0].LaunchSpec)
	}
	original, err := json.Marshal(loaded)
	if err != nil {
		t.Fatal(err)
	}
	f.set(t, "exists", "")
	f.set(t, "pane_offset", "0")
	recoveryDir := t.TempDir()
	out, err := f.restorer(storage).RestoreFromCheckpointContext(context.Background(), loaded, RestoreOptions{
		TargetSession: "recovery_session", CustomDirectory: recoveryDir, SkipGitCheck: true,
	})
	if err != nil || out == nil || out.Stage != "completed" || out.SourceSession != "source_session" {
		t.Fatalf("restore: %+v, %v", out, err)
	}
	launches, err := os.ReadFile(f.launchLog)
	if err != nil {
		t.Fatal(err)
	}
	wantCommand := "AGENT_MAIL_PROJECT=" + tmux.ShellQuote(spec.AgentMailProject) + " " + spec.Command
	if !strings.Contains(string(launches), "-c "+recoveryDir+" -t %0 /bin/sh -p -c "+tmux.ForegroundShellCommand(wantCommand)) {
		t.Fatalf("recovery changed command/settings or ignored directory: %s", launches)
	}
	for _, warning := range out.Warnings {
		if strings.Contains(warning, "without launch arguments") {
			t.Fatalf("exact saved launch was treated as lossy runtime fallback: %s", warning)
		}
	}
	restoredSpec, err := f.client.ReadPaneLaunchSpecContext(context.Background(), "%0")
	if err != nil || !reflect.DeepEqual(restoredSpec, &spec) {
		t.Fatalf("replacement did not retain base launch metadata: %+v, %v", restoredSpec, err)
	}
	after, err := json.Marshal(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatal("alternate-session restore rewrote its source checkpoint")
	}
	again, err := storage.Load(cp.SessionName, cp.ID)
	if err != nil || !reflect.DeepEqual(again, loaded) {
		t.Fatalf("restore changed persisted source checkpoint: %+v, %v", again, err)
	}
}

func TestCheckpointCaptureRestorePreservesIndependentPaneWorktrees(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	f.set(t, "start_command", "node")
	directories := []string{t.TempDir(), t.TempDir()}
	f.set(t, "default_dir", directories[0])
	if err := os.WriteFile(f.count, []byte("2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, directory := range directories {
		paneID := fmt.Sprintf("%%%d", i)
		if err := os.WriteFile(filepath.Join(f.paneDirs, paneID), []byte(directory+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		spec := tmux.AgentLaunchSpec{Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude,
			Command: "node /opt/agents/claude.js --model saved-worktree"}
		if err := f.client.SetPaneLaunchSpecContext(t.Context(), paneID, spec); err != nil {
			t.Fatal(err)
		}
	}
	storage := NewStorageWithDir(t.TempDir())
	cp, err := f.capturer(storage).Create("worktree-source", "pane-directories", WithGitCapture(false), func(opts *checkpointOptions) {
		opts.captureAssignments = false
		opts.captureBVSnapshot = false
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	loaded, err := storage.Load(cp.SessionName, cp.ID)
	if err != nil || len(loaded.Session.Panes) != len(directories) {
		t.Fatalf("load: %+v, %v", loaded, err)
	}
	for i, pane := range loaded.Session.Panes {
		if pane.WorkingDir != directories[i] {
			t.Fatalf("pane %s cwd = %q, want %q", pane.ID, pane.WorkingDir, directories[i])
		}
	}
	before, err := json.Marshal(loaded)
	if err != nil {
		t.Fatal(err)
	}
	f.set(t, "exists", "")
	result, err := f.restorer(storage).RestoreFromCheckpointContext(t.Context(), loaded, RestoreOptions{
		TargetSession: "worktree-copy", SkipGitCheck: true,
	})
	if err != nil || result == nil || result.Stage != "completed" || result.PanesRestored != 2 {
		t.Fatalf("restore: %+v, %v", result, err)
	}
	launches, err := os.ReadFile(f.launchLog)
	if err != nil {
		t.Fatal(err)
	}
	for i, directory := range directories {
		if !strings.Contains(string(launches), fmt.Sprintf("-c %s -t %%%d /bin/sh -p -c %s", directory, i,
			tmux.ForegroundShellCommand("node /opt/agents/claude.js --model saved-worktree"))) {
			t.Fatalf("pane %d did not relaunch in its worktree: %s", i, launches)
		}
	}
	topology, err := os.ReadFile(f.topology)
	if err != nil || !strings.Contains(string(topology), "new-session -d -s worktree-copy -c "+directories[0]) ||
		!strings.Contains(string(topology), "split-window -t =worktree-copy:0 -c "+directories[1]) {
		t.Fatalf("topology collapsed pane directories: %s, %v", topology, err)
	}
	after, err := json.Marshal(loaded)
	if err != nil || string(before) != string(after) {
		t.Fatal("restore mutated its source checkpoint")
	}
}

func TestCheckpointCaptureRefusesUnreadableLivePaneDirectory(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	f.set(t, "fail_path_target", "%1")
	if err := os.WriteFile(f.count, []byte("2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	storage := NewStorageWithDir(t.TempDir())
	cp, err := f.capturer(storage).Create("unreadable-worktree", "refused", WithGitCapture(false))
	if err == nil || cp != nil || !strings.Contains(err.Error(), "pane %1 working directory") {
		t.Fatalf("capture claimed complete worktree recovery: %+v, %v", cp, err)
	}
	if saved, err := storage.List("unreadable-worktree"); err != nil || len(saved) != 0 {
		t.Fatalf("lossy checkpoint was published: %+v, %v", saved, err)
	}
}

func TestCheckpointCaptureRecordsRemoteHostWithoutLocalGit(t *testing.T) {
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	f.set(t, "default_dir", "/srv/remote-only/checkpoint")
	localGitLog := filepath.Join(f.dir, "local-git")
	if err := os.WriteFile(f.count, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const ssh = `#!/bin/sh
if [ "$1" != -- ] || [ "$2" != operator@remote.example ]; then exit 2; fi
exec /bin/sh -c "$3"
`
	git := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + tmux.ShellQuote(localGitLog) + "\nexit 1\n"
	for name, script := range map[string]string{"ssh": ssh, "git": git} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	remoteClient := tmux.NewClient("operator@remote.example")
	remoteClient.MaxSendDelay = 2 * time.Millisecond
	storage := NewStorageWithDir(t.TempDir())
	c := NewCapturerWithStorage(storage)
	c.client = remoteClient
	cp, err := c.Create("remote-source", "host-bound", WithGitCapture(true))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := storage.Load(cp.SessionName, cp.ID)
	if err != nil || loaded.RemoteHost != remoteClient.Remote || loaded.Session.Panes[0].WorkingDir != cp.WorkingDir ||
		loaded.Git.HasState() || loaded.Git.SkipReason != GitSkipRemoteHost {
		t.Fatalf("remote provenance/Git boundary lost: %+v, %v", loaded, err)
	}
	if calls, err := os.ReadFile(localGitLog); err == nil && len(calls) != 0 {
		t.Fatalf("remote checkpoint queried local Git: %s", calls)
	}
}

func TestRestorePaneDirectoryPreflightProtectsExistingSession(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"missing", "file", "control", "external relocation"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			f.set(t, "exists", "1")
			cp := lifecycleCheckpoint(t, 2)
			cp.Session.Panes[0].WorkingDir = cp.WorkingDir
			opts := RestoreOptions{Force: true, SkipGitCheck: true}
			switch kind {
			case "missing":
				cp.Session.Panes[1].WorkingDir = filepath.Join(t.TempDir(), "removed-worktree")
			case "file":
				cp.Session.Panes[1].WorkingDir = filepath.Join(t.TempDir(), "ordinary-file")
				if err := os.WriteFile(cp.Session.Panes[1].WorkingDir, []byte("not a directory"), 0600); err != nil {
					t.Fatal(err)
				}
			case "control":
				cp.Session.Panes[1].WorkingDir = cp.WorkingDir + "\tunsafe"
			case "external relocation":
				cp.Session.Panes[1].WorkingDir = t.TempDir()
				opts.CustomDirectory = t.TempDir()
			}
			if _, err := f.restorer(nil).RestoreFromCheckpointContext(t.Context(), cp, opts); !errors.Is(err, ErrWorkingDirInvalid) {
				t.Fatalf("unsafe pane directory was accepted: %v", err)
			}
			if calls, err := os.ReadFile(f.log); err == nil && len(calls) != 0 {
				t.Fatalf("pane directory refusal reached tmux: %s", calls)
			}
		})
	}
}

func TestRestoreLegacyPaneDirectoryAndRelocation(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			cp := lifecycleCheckpoint(t, 2)
			destination := t.TempDir()
			child := filepath.Join(destination, "worktrees", "agent one")
			if err := os.MkdirAll(child, 0700); err != nil {
				t.Fatal(err)
			}
			cp.Session.Panes[0].WorkingDir = cp.WorkingDir
			if !legacy {
				cp.Session.Panes[1].WorkingDir = filepath.Join(cp.WorkingDir, "worktrees", "agent one")
			}
			out, err := f.restorer(nil).RestoreFromCheckpointContext(t.Context(), cp, RestoreOptions{CustomDirectory: destination, SkipGitCheck: true})
			if err != nil || out == nil || out.Stage != "completed" {
				t.Fatalf("restore: %+v, %v", out, err)
			}
			want := child
			if legacy {
				want = destination
			}
			launches, err := os.ReadFile(f.launchLog)
			if err != nil || !strings.Contains(string(launches), "-c "+want+" -t %1 ") {
				t.Fatalf("wrong relocated/legacy pane directory: %s, %v", launches, err)
			}
		})
	}
}

func TestRestoreLaunchSpecPreflightRejectsInvalidMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*tmux.AgentLaunchSpec)
	}{
		{"unsupported version", func(spec *tmux.AgentLaunchSpec) { spec.Version++ }},
		{"provider mismatch", func(spec *tmux.AgentLaunchSpec) { spec.AgentType = tmux.AgentCodex }},
		{"empty command", func(spec *tmux.AgentLaunchSpec) { spec.Command = "" }},
		{"control character", func(spec *tmux.AgentLaunchSpec) { spec.Command = "claude\x00unsafe" }},
		{"oversized command", func(spec *tmux.AgentLaunchSpec) { spec.Command = strings.Repeat("x", 64*1024) }},
		{"omitted environment", func(spec *tmux.AgentLaunchSpec) { spec.OmittedEnv = []string{"MODEL_ENDPOINT"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := restoreLifecycleFixture(t)
			f.set(t, "exists", "1")
			// A same-named ambient variable is not proof of the original value.
			t.Setenv("MODEL_ENDPOINT", "different-endpoint")
			cp := lifecycleCheckpoint(t, 1)
			cp.Session.Panes[0].LaunchSpec = &tmux.AgentLaunchSpec{
				Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude --model saved",
			}
			tc.mutate(cp.Session.Panes[0].LaunchSpec)
			if _, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{Force: true, SkipGitCheck: true}); err == nil {
				t.Fatal("invalid launch specification was accepted")
			}
			if data, err := os.ReadFile(f.log); err == nil && len(data) != 0 {
				t.Fatalf("launch preflight failure reached tmux: %s", data)
			}
		})
	}
}

func TestCaptureLaunchSpecRejectsBrokenOrMismatchedMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"invalid encoding", "broken base64"},
		{"unknown schema", base64.StdEncoding.EncodeToString([]byte(`{"pane_id":"%0","spec":{"version":99,"agent_type":"cc","command":"claude"}}`))},
		{"wrong provider", base64.StdEncoding.EncodeToString([]byte(`{"pane_id":"%0","spec":{"version":1,"agent_type":"cod","command":"codex"}}`))},
		{"wrong physical pane", base64.StdEncoding.EncodeToString([]byte(`{"pane_id":"%99","spec":{"version":1,"agent_type":"cc","command":"claude"}}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := restoreLifecycleFixture(t)
			if err := os.WriteFile(f.count, []byte("1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.optionsDir, "%0"), []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.capturer(nil).captureSessionState("source_session"); err == nil {
				t.Fatal("capture silently downgraded a present invalid launch record")
			}
		})
	}
}

func TestCaptureLaunchSpecPreservesIncompleteEnvironmentRecord(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	if err := os.WriteFile(f.count, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude --model custom",
		OmittedEnv: []string{"CUSTOM_API_TOKEN"},
	}
	if err := f.client.SetPaneLaunchSpecContext(context.Background(), "%0", spec); err != nil {
		t.Fatal(err)
	}
	state, err := f.capturer(nil).captureSessionState("source_session")
	if err != nil || len(state.Panes) != 1 || !reflect.DeepEqual(state.Panes[0].LaunchSpec, &spec) {
		t.Fatalf("capture lost incomplete launch diagnostic: %+v, %v", state, err)
	}
}

func TestRestoreLaunchSpecPersistenceFailurePreservesSessionBeforeLaunch(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "fail_launch_metadata", "1")
	cp := lifecycleCheckpoint(t, 1)
	cp.Session.Panes[0].LaunchSpec = &tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude --model saved",
	}
	out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{SkipGitCheck: true})
	if err == nil || out == nil || out.Stage != "starting_agents" || out.PanesRestored != 1 {
		t.Fatalf("metadata failure was hidden: %+v, %v", out, err)
	}
	calls, _ := os.ReadFile(f.log)
	if strings.Contains(string(calls), "respawn-pane") || strings.Contains(string(calls), "kill-session") {
		t.Fatalf("metadata failure launched or destroyed partial recovery: %s", calls)
	}
}

func TestRestoreLaunchSpecAccountPreflightRunsBeforeForce(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	cp := lifecycleCheckpoint(t, 1)
	cp.Session.Panes[0].LaunchSpec = &tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude --model saved", CAAMProfile: "saved-profile",
	}
	cfg := config.Default()
	cfg.Integrations.CAAM.BinaryPath = "/bin/false"
	out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{Force: true, SkipGitCheck: true, Config: cfg})
	if err == nil || out == nil || out.Stage != "validating" || !strings.Contains(err.Error(), "saved-profile") {
		t.Fatalf("missing account preflight failure: %+v, %v", out, err)
	}
	if data, err := os.ReadFile(f.log); err == nil && len(data) != 0 {
		t.Fatalf("account preflight failure reached tmux: %s", data)
	}
}

func TestRestoreLaunchSpecDryRunDoesNotProvisionCredentials(t *testing.T) {
	t.Parallel()
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	cp := lifecycleCheckpoint(t, 1)
	cp.Session.Panes[0].LaunchSpec = &tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude --model saved",
		ClaudeIsolateCredentials: true,
	}
	out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{
		DryRun: true, Force: true, SkipGitCheck: true, Config: config.Default(),
	})
	if err != nil || out == nil || out.Stage != "validated" || !out.DryRun {
		t.Fatalf("credential-aware dry run failed: %+v, %v", out, err)
	}
	entries, err := os.ReadDir(cp.WorkingDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dry run created credential files in recovery directory: %v, %v", entries, err)
	}
	calls, err := os.ReadFile(f.log)
	if err != nil || strings.TrimSpace(string(calls)) != "has-session" {
		t.Fatalf("dry run mutated tmux: %s, %v", calls, err)
	}
}

func TestCheckpointLaunchSpecPreservesRegisteredPluginAgent(t *testing.T) {
	t.Parallel()
	const plugin = "checkpoint-launch-plugin"
	if err := agent.RegisterPlugin(plugin, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f := restoreLifecycleFixture(t)
	f.set(t, "agent_type", plugin)
	f.set(t, "start_command", "node")
	if err := os.WriteFile(f.count, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentType(plugin),
		Command: "node /opt/custom-plugin.js --model specialist", Model: "specialist",
	}
	if err := f.client.SetPaneLaunchSpecContext(context.Background(), "%0", spec); err != nil {
		t.Fatal(err)
	}
	state, err := f.capturer(nil).captureSessionState("plugin_session")
	if err != nil || len(state.Panes) != 1 || !reflect.DeepEqual(state.Panes[0].LaunchSpec, &spec) {
		t.Fatalf("plugin launch specification was dropped during capture: %+v, %v", state, err)
	}
	cp := &Checkpoint{SessionName: "plugin_session", WorkingDir: t.TempDir(), Session: state}
	out, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{SkipGitCheck: true})
	if err != nil || out == nil || out.Stage != "completed" {
		t.Fatalf("plugin restore failed: %+v, %v", out, err)
	}
	launches, err := os.ReadFile(f.launchLog)
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(launches)), " "+spec.Command) {
		t.Fatalf("plugin pane did not receive its saved launch command: %s, %v", launches, err)
	}
}

func TestRestoreRegisteredPluginWithoutLaunchSpecFailsBeforeForce(t *testing.T) {
	t.Parallel()
	const plugin = "checkpoint-legacy-plugin"
	if err := agent.RegisterPlugin(plugin, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f := restoreLifecycleFixture(t)
	f.set(t, "exists", "1")
	cp := lifecycleCheckpoint(t, 1)
	cp.Session.Panes[0].AgentType = plugin
	if _, err := f.restorer(nil).RestoreFromCheckpointContext(context.Background(), cp, RestoreOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "no saved launch specification") {
		t.Fatalf("legacy plugin checkpoint silently restored a shell: %v", err)
	}
	if data, err := os.ReadFile(f.log); err == nil && len(data) != 0 {
		t.Fatalf("unrecoverable plugin checkpoint reached tmux: %s", data)
	}
}
