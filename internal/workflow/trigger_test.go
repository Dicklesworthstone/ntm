package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestTriggerRegistryCreatesStandardTriggers(t *testing.T) {
	registry := NewTriggerRegistry()
	cases := []Trigger{
		{Type: TriggerFileCreated, Pattern: "*_test.go"},
		{Type: TriggerFileModified, Pattern: "*.go"},
		{Type: TriggerCommandSuccess, Command: "true"},
		{Type: TriggerCommandFailure, Command: "false"},
		{Type: TriggerAgentSays, Pattern: "done"},
		{Type: TriggerAllAgentsIdle, IdleMinutes: 1},
		{Type: TriggerManual},
		{Type: TriggerTimeElapsed, Minutes: 1},
	}
	for _, config := range cases {
		t.Run(string(config.Type), func(t *testing.T) {
			trigger, err := registry.Create(config)
			if err != nil {
				t.Fatalf("Create(%s): %v", config.Type, err)
			}
			if trigger.Type() != config.Type {
				t.Errorf("Type() = %q, want %q", trigger.Type(), config.Type)
			}
		})
	}
}

func TestTriggerRegistryRejectsMissingFactory(t *testing.T) {
	registry := NewTriggerRegistry()
	registry.Register(TriggerManual, nil)
	if _, err := registry.Create(Trigger{Type: TriggerManual}); err == nil {
		t.Fatal("Create() succeeded without a registered factory")
	}
}

func TestFileCreatedTrigger(t *testing.T) {
	dir := t.TempDir()
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileCreated, Pattern: "*_test.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	if fired, err := trigger.Check(ctx); err != nil || fired {
		t.Fatalf("Check before create = (%v, %v), want (false, nil)", fired, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "created_test.go"), []byte("package example\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(): %v", err)
	}
	waitForTrigger(t, trigger, ctx)
}

func TestFileModifiedTrigger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.go")
	if err := os.WriteFile(path, []byte("package example\n"), 0o644); err != nil {
		t.Fatalf("initial WriteFile(): %v", err)
	}
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileModified, Pattern: "*.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	if err := os.WriteFile(path, []byte("package example\n// updated\n"), 0o644); err != nil {
		t.Fatalf("updated WriteFile(): %v", err)
	}
	waitForTrigger(t, trigger, ctx)
}

func TestFileCreatedTriggerWatchesExistingNestedDirectories(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "internal", "workflow")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("create nested directory: %v", err)
	}
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileCreated, Pattern: "internal/**/*.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	if err := os.WriteFile(filepath.Join(nested, "trigger.go"), []byte("package workflow\n"), 0o644); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	waitForTrigger(t, trigger, ctx)
}

func TestFileModifiedTriggerWatchesNewNestedDirectories(t *testing.T) {
	dir := t.TempDir()
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileModified, Pattern: "internal/**/*.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	nested := filepath.Join(dir, "internal", "workflow")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("create nested directory: %v", err)
	}
	// The trigger watches the symlink-resolved project root (macOS
	// t.TempDir() is a /var -> /private/var alias).
	waitForDirectoryWatch(t, trigger, testutil.CanonicalPath(t, nested))
	path := filepath.Join(nested, "trigger.go")
	if err := os.WriteFile(path, []byte("package workflow\n"), 0o644); err != nil {
		t.Fatalf("create nested file: %v", err)
	}
	// On kqueue platforms the brand-new file's own watch registers
	// asynchronously after its Create event, so a single immediate Write can
	// land before the watch exists and never produce an event (load-dependent
	// race). Keep modifying until the watcher observes one; the assertion —
	// modifications inside a newly created nested directory fire the trigger
	// — is unchanged.
	deadline := time.Now().Add(triggerWaitDeadline)
	for revision := 0; ; revision++ {
		content := fmt.Sprintf("package workflow\n// modified %d\n", revision)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("modify nested file: %v", err)
		}
		fired, err := trigger.Check(ctx)
		if err != nil {
			t.Fatalf("Check(): %v", err)
		}
		if fired {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("trigger did not fire before deadline")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The red-green pattern: a file_modified target is created and written once
// in quick succession. On kqueue platforms the write notification can be lost
// (the new file's own watch registers asynchronously after its Create event),
// so the trigger's stat fallback must still fire — with NO further writes.
func TestFileModifiedTriggerFiresOnCreateThenSingleWrite(t *testing.T) {
	dir := t.TempDir()
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileModified, Pattern: "*.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	// One create+write: os.WriteFile creates the file and writes its content
	// immediately, before fsnotify can have watched the new file itself.
	if err := os.WriteFile(filepath.Join(dir, "fresh.go"), []byte("package example\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(): %v", err)
	}
	waitForTrigger(t, trigger, ctx)
}

// A file created empty and written later must fire via the stat fallback even
// if the write notification never arrives.
func TestFileModifiedTriggerStatFallbackDetectsLaterWrite(t *testing.T) {
	dir := t.TempDir()
	raw, err := NewTriggerRegistry().Create(Trigger{Type: TriggerFileModified, Pattern: "*.go"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	trigger := raw.(*fileTrigger)
	t.Cleanup(func() {
		if err := trigger.Stop(); err != nil {
			t.Errorf("Stop(): %v", err)
		}
	})
	ctx := &TriggerContext{ProjectRoot: dir}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	path := filepath.Join(dir, "empty.go")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("create empty file: %v", err)
	}
	// Wait until the Create event has been processed (pending or watch-based
	// firing are both acceptable observations of the event). Events are named
	// under the symlink-resolved project root.
	pendingKey := testutil.CanonicalPath(t, path)
	deadline := time.Now().Add(triggerWaitDeadline)
	for {
		trigger.mu.Lock()
		_, tracked := trigger.pending[pendingKey]
		fired := trigger.fired
		trigger.mu.Unlock()
		if tracked || fired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Create event was not observed before deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fired, err := trigger.Check(ctx); err != nil {
		t.Fatalf("Check(): %v", err)
	} else if fired {
		return // platform delivered a Write for the empty create; fine
	}
	if err := os.WriteFile(path, []byte("package example\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	waitForTrigger(t, trigger, ctx)
}

func TestFileModifiedTriggerDetectsAtomicReplacement(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	if err := os.WriteFile(path, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	trigger, err := newFileModifiedTrigger(Trigger{Pattern: "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = trigger.Stop() })
	ctx := &TriggerContext{ProjectRoot: root}
	if err := trigger.Start(ctx); err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(root, "replacement.tmp")
	if err := os.WriteFile(temporary, []byte("after!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(temporary, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, path); err != nil {
		t.Fatal(err)
	}
	// Editors commonly replace the inode instead of writing the watched file.
	// Neither the replacement's size nor its timestamp proves this change.
	waitForTrigger(t, trigger, ctx)
}

func TestFileCreatedTriggerDetectsPopulatedDirectoryMove(t *testing.T) {
	root, staging := t.TempDir(), t.TempDir()
	prepared := filepath.Join(staging, "prepared")
	if err := os.MkdirAll(filepath.Join(prepared, "deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prepared, "deep", "result.go"), []byte("package result"), 0o600); err != nil {
		t.Fatal(err)
	}
	trigger, err := newFileCreatedTrigger(Trigger{Pattern: "newdir/**/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = trigger.Stop() })
	ctx := &TriggerContext{ProjectRoot: root}
	if err := trigger.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(prepared, filepath.Join(root, "newdir")); err != nil {
		t.Fatal(err)
	}
	// No later write is made. A parent-directory notification can arrive
	// after all descendants have been populated, before their watches exist.
	if fired, err := trigger.Check(ctx); err != nil || !fired {
		t.Fatalf("populated subtree was lost: fired=%v err=%v", fired, err)
	}
}

func TestFileTriggerIgnoresSymlinksAndControlState(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	external := filepath.Join(outside, "external.go")
	if err := os.WriteFile(external, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked-directory")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(external, filepath.Join(root, "linked.go")); err != nil {
		t.Fatal(err)
	}
	trigger, err := newFileCreatedTrigger(Trigger{Pattern: "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = trigger.Stop() })
	ctx := &TriggerContext{ProjectRoot: root, FileTriggerExcludes: []string{"runtime/state"}}
	if err := trigger.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if baseline := trigger.(*fileTrigger).fileState().Baseline; len(baseline) != 0 {
		t.Fatalf("symlink targets entered baseline: %+v", baseline)
	}
	if err := os.MkdirAll(filepath.Join(root, "runtime", "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runtime", "state", "checkpoint.go"), []byte("control state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "new.go"), []byte("outside again"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fired, err := trigger.Check(ctx); err != nil || fired {
		t.Fatalf("unrelated state or outside work fired trigger: %v, %v", fired, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "runtime", "state-extra"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runtime", "state-extra", "work.go"), []byte("real work"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForTrigger(t, trigger, ctx)
}

func TestFileTriggerRejectsOversizedBaseline(t *testing.T) {
	root := t.TempDir()
	file, err := os.Create(filepath.Join(root, "huge.go"))
	if err != nil {
		t.Fatal(err)
	}
	err = file.Truncate(maxFileTriggerBytes + 1)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("prepare sparse oversized file: %v, %v", err, closeErr)
	}
	runtime, err := newFileModifiedTrigger(Trigger{Pattern: "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	trigger := runtime.(*fileTrigger)
	t.Cleanup(func() { _ = trigger.Stop() })
	if err := trigger.Start(&TriggerContext{ProjectRoot: root}); err == nil || !strings.Contains(err.Error(), "content bytes") {
		t.Fatalf("oversized baseline accepted: %v", err)
	}
	if trigger.watcher != nil || trigger.directory != nil {
		t.Fatal("failed baseline left filesystem resources open")
	}
}

func TestCommandTriggers(t *testing.T) {
	registry := NewTriggerRegistry()
	ctx := &TriggerContext{Context: context.Background(), ProjectRoot: t.TempDir()}
	success, err := registry.Create(Trigger{Type: TriggerCommandSuccess, Command: "true"})
	if err != nil {
		t.Fatalf("Create success: %v", err)
	}
	if fired, err := success.Check(ctx); err != nil || !fired {
		t.Fatalf("success trigger = (%v, %v), want (true, nil)", fired, err)
	}

	failure, err := registry.Create(Trigger{Type: TriggerCommandFailure, Command: "false"})
	if err != nil {
		t.Fatalf("Create failure: %v", err)
	}
	if fired, err := failure.Check(ctx); err != nil || !fired {
		t.Fatalf("failure trigger = (%v, %v), want (true, nil)", fired, err)
	}
	if fired, err := success.Check(&TriggerContext{ProjectRoot: ""}); err == nil || fired {
		t.Fatalf("missing project root = (%v, %v), want (false, error)", fired, err)
	}
}

func TestCommandFailureTriggerRejectsCommandLaunchErrors(t *testing.T) {
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerCommandFailure, Command: "ntm-command-that-does-not-exist"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	fired, err := trigger.Check(&TriggerContext{Context: context.Background(), ProjectRoot: t.TempDir()})
	if err == nil || fired {
		t.Fatalf("Check() for unavailable executable = (%v, %v), want (false, error)", fired, err)
	}
}

func TestAgentSaysTriggerHonorsRole(t *testing.T) {
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerAgentSays, Pattern: "(?i)approved", Role: "reviewer"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	ctx := &TriggerContext{Outputs: []AgentOutput{
		{Role: "author", Text: "approved"},
		{Role: "reviewer", Text: "needs work"},
	}}
	if fired, err := trigger.Check(ctx); err != nil || fired {
		t.Fatalf("Check non-matching role output = (%v, %v), want (false, nil)", fired, err)
	}
	ctx.Outputs[1].Text = "Approved after review"
	if fired, err := trigger.Check(ctx); err != nil || !fired {
		t.Fatalf("Check matching role output = (%v, %v), want (true, nil)", fired, err)
	}
}

func TestAllAgentsIdleTrigger(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerAllAgentsIdle, Role: "reviewer", IdleMinutes: 5})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	ctx := &TriggerContext{Now: func() time.Time { return now }, Activities: []AgentActivity{
		{Role: "reviewer", LastActivity: now.Add(-6 * time.Minute)},
		{Role: "reviewer", LastActivity: now.Add(-5 * time.Minute)},
		{Role: "author", LastActivity: now},
	}}
	if fired, err := trigger.Check(ctx); err != nil || !fired {
		t.Fatalf("all reviewers idle = (%v, %v), want (true, nil)", fired, err)
	}
	ctx.Activities[1].LastActivity = now.Add(-time.Minute)
	if fired, err := trigger.Check(ctx); err != nil || fired {
		t.Fatalf("active reviewer = (%v, %v), want (false, nil)", fired, err)
	}
}

func TestManualTriggerCoalescesAndConsumes(t *testing.T) {
	runtimeTrigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerManual, Label: "Approve"})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	trigger, ok := runtimeTrigger.(*ManualTrigger)
	if !ok {
		t.Fatalf("manual trigger type = %T", runtimeTrigger)
	}
	if trigger.Label() != "Approve" {
		t.Errorf("Label() = %q, want Approve", trigger.Label())
	}
	if !trigger.Fire() || trigger.Fire() {
		t.Fatal("Fire() should enqueue one request and coalesce the next")
	}
	if fired, err := trigger.Check(nil); err != nil || !fired {
		t.Fatalf("first Check() = (%v, %v), want (true, nil)", fired, err)
	}
	if fired, err := trigger.Check(nil); err != nil || fired {
		t.Fatalf("second Check() = (%v, %v), want (false, nil)", fired, err)
	}
}

func TestTimeElapsedTrigger(t *testing.T) {
	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	trigger, err := NewTriggerRegistry().Create(Trigger{Type: TriggerTimeElapsed, Minutes: 2})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	ctx := &TriggerContext{Now: func() time.Time { return now }}
	if fired, err := trigger.Check(ctx); err == nil || fired {
		t.Fatalf("Check before Start() = (%v, %v), want (false, error)", fired, err)
	}
	if err := trigger.Start(ctx); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	now = now.Add(2 * time.Minute)
	if fired, err := trigger.Check(ctx); err != nil || !fired {
		t.Fatalf("Check at duration = (%v, %v), want (true, nil)", fired, err)
	}
}

// triggerWaitDeadline bounds the fsnotify-backed waits below. Filesystem
// notification latency is load-dependent (multi-agent swarm hosts routinely
// run at load averages where 2s was not enough); polling returns on the
// first observation, so a generous bound only costs time on real failures.
const triggerWaitDeadline = 15 * time.Second

func waitForTrigger(t *testing.T, trigger RuntimeTrigger, ctx *TriggerContext) {
	t.Helper()
	deadline := time.Now().Add(triggerWaitDeadline)
	for time.Now().Before(deadline) {
		fired, err := trigger.Check(ctx)
		if err != nil {
			t.Fatalf("Check(): %v", err)
		}
		if fired {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("trigger did not fire before deadline")
}

func waitForDirectoryWatch(t *testing.T, trigger RuntimeTrigger, dir string) {
	t.Helper()
	file, ok := trigger.(*fileTrigger)
	if !ok {
		t.Fatalf("trigger type = %T, want *fileTrigger", trigger)
	}
	deadline := time.Now().Add(triggerWaitDeadline)
	for time.Now().Before(deadline) {
		file.mu.Lock()
		watcher := file.watcher
		file.mu.Unlock()
		if watcher != nil {
			for _, watched := range watcher.WatchList() {
				if watched == dir {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("directory %q was not watched before deadline", dir)
}
