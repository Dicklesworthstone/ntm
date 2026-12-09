package watcher

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestNewWatcher(t *testing.T) {
	w, err := New(func(events []Event) {})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	// Either fsWatcher is set (fsnotify mode) or pollMode is enabled (fallback)
	if w.fsWatcher == nil && !w.pollMode {
		t.Error("fsWatcher should not be nil when not in poll mode")
	}
	if w.debouncer == nil {
		t.Error("debouncer should not be nil")
	}
	if w.eventFilter != All {
		t.Errorf("eventFilter = %v, want %v", w.eventFilter, All)
	}
}

func TestWatcherWithOptions(t *testing.T) {
	debouncer := NewDebouncer(500 * time.Millisecond)
	errorHandler := func(err error) {
		// Error handler for testing
	}

	w, err := New(
		func(events []Event) {},
		WithDebouncer(debouncer),
		WithEventFilter(Create|Write),
		WithRecursive(true),
		WithErrorHandler(errorHandler),
	)
	if err != nil {
		t.Fatalf("New() with options failed: %v", err)
	}
	defer w.Close()

	if w.debouncer != debouncer {
		t.Error("debouncer not set correctly")
	}
	if w.eventFilter != Create|Write {
		t.Errorf("eventFilter = %v, want %v", w.eventFilter, Create|Write)
	}
	if !w.recursive {
		t.Error("recursive should be true")
	}
	if w.errorHandler == nil {
		t.Error("errorHandler should not be nil")
	}
}

func TestWatcherAddRemove(t *testing.T) {
	tmpDir := t.TempDir()

	w, err := New(func(events []Event) {})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	// Add directory
	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	paths := w.WatchedPaths()
	if len(paths) != 1 {
		t.Errorf("WatchedPaths() = %v, want 1 path", paths)
	}

	// Add again should be no-op
	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() again failed: %v", err)
	}
	paths = w.WatchedPaths()
	if len(paths) != 1 {
		t.Errorf("WatchedPaths() after duplicate add = %v, want 1 path", paths)
	}
}

func TestWatcherRecursive(t *testing.T) {
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	w, err := New(
		func(events []Event) {},
		WithRecursive(true),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	paths := w.WatchedPaths()
	if len(paths) != 2 {
		t.Errorf("WatchedPaths() = %v, want 2 paths (root + subdir)", paths)
	}
}

func TestWatcherRecursiveRemove(t *testing.T) {
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	nestedFile := filepath.Join(subDir, "file.txt")
	if err := os.WriteFile(nestedFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file failed: %v", err)
	}

	tests := []struct {
		name string
		opts []Option
	}{
		{
			name: "fsnotify-or-fallback",
			opts: []Option{WithRecursive(true)},
		},
		{
			name: "polling-forced",
			opts: []Option{WithRecursive(true), WithPolling(true)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := New(func(events []Event) {}, tt.opts...)
			if err != nil {
				t.Fatalf("New() failed: %v", err)
			}
			defer w.Close()

			if err := w.Add(tmpDir); err != nil {
				t.Fatalf("Add() failed: %v", err)
			}

			paths := w.WatchedPaths()
			if len(paths) != 2 {
				t.Fatalf("WatchedPaths() = %v, want 2 paths (root + subdir)", paths)
			}
		})
	}
}

func TestWatcherRecursiveRemoveEventCleansDescendantWatchPaths(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "root")
	child := filepath.Join(root, "child")
	grandchild := filepath.Join(child, "grandchild")

	w, err := New(
		func(events []Event) {},
		WithRecursive(true),
		WithDebouncer(NewDebouncer(time.Hour)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	w.mu.Lock()
	w.watchedPaths[root] = true
	w.watchedPaths[child] = true
	w.watchedPaths[grandchild] = true
	w.mu.Unlock()

	w.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Rename})

	paths := w.WatchedPaths()
	for _, path := range paths {
		if path == child || path == grandchild {
			t.Fatalf("recursive cleanup left stale watched path %q in %v", path, paths)
		}
	}
	if len(paths) != 1 || paths[0] != root {
		t.Fatalf("expected only root to remain watched, got %v", paths)
	}
}

func TestWatcherRecursiveCreateEventAddsNestedDirectories(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	child := filepath.Join(root, "child")
	grandchild := filepath.Join(child, "grandchild")
	if err := os.MkdirAll(grandchild, 0o755); err != nil {
		t.Fatalf("mkdir nested tree failed: %v", err)
	}

	w, err := New(
		func(events []Event) {},
		WithRecursive(true),
		WithDebouncer(NewDebouncer(time.Hour)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()
	if w.pollMode {
		t.Skip("fsnotify unavailable")
	}

	w.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Create})

	paths := w.WatchedPaths()
	want := map[string]bool{
		child:      false,
		grandchild: false,
	}
	for _, path := range paths {
		if _, ok := want[path]; ok {
			want[path] = true
		}
	}
	for path, found := range want {
		if !found {
			t.Fatalf("expected recursive create to watch %q; watched paths: %v", path, paths)
		}
	}
}

func TestWatcherRecursiveTopologyMaintenanceIgnoresDeliveryFilter(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	child := filepath.Join(root, "child")
	grandchild := filepath.Join(child, "grandchild")
	if err := os.MkdirAll(grandchild, 0o755); err != nil {
		t.Fatalf("mkdir nested tree failed: %v", err)
	}

	w, err := New(
		func(events []Event) {},
		WithRecursive(true),
		WithEventFilter(Write),
		WithDebouncer(NewDebouncer(time.Hour)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()
	if w.pollMode {
		t.Skip("fsnotify unavailable")
	}

	w.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Create})

	paths := w.WatchedPaths()
	want := map[string]bool{
		child:      false,
		grandchild: false,
	}
	for _, path := range paths {
		if _, ok := want[path]; ok {
			want[path] = true
		}
	}
	for path, found := range want {
		if !found {
			t.Fatalf("write-only recursive watcher did not add %q; watched paths: %v", path, paths)
		}
	}

	w.mu.Lock()
	if len(w.pendingEvents) != 0 {
		t.Fatalf("write-only watcher queued filtered Create event: %+v", w.pendingEvents)
	}
	w.mu.Unlock()

	w.handleEvent(fsnotify.Event{Name: child, Op: fsnotify.Rename})

	paths = w.WatchedPaths()
	for _, path := range paths {
		if path == child || path == grandchild {
			t.Fatalf("write-only recursive watcher left stale watched path %q in %v", path, paths)
		}
	}
}

func TestWatcherEvents(t *testing.T) {
	tmpDir := t.TempDir()

	var mu sync.Mutex
	var receivedEvents []Event
	eventReceived := make(chan struct{}, 10)

	w, err := New(
		func(events []Event) {
			mu.Lock()
			receivedEvents = append(receivedEvents, events...)
			mu.Unlock()
			select {
			case eventReceived <- struct{}{}:
			default:
			}
		},
		WithDebouncer(NewDebouncer(50*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	// Create a file
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Wait for event
	select {
	case <-eventReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for event")
	}

	mu.Lock()
	defer mu.Unlock()

	if len(receivedEvents) == 0 {
		t.Error("expected at least one event")
		return
	}

	// Check that we got a create event
	found := false
	for _, e := range receivedEvents {
		if filepath.Base(e.Path) == "test.txt" && e.Type&Create != 0 {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected Create event for test.txt, got %+v", receivedEvents)
	}
}

func TestWatcherEventFilter(t *testing.T) {
	tmpDir := t.TempDir()

	var mu sync.Mutex
	var receivedEvents []Event
	eventReceived := make(chan struct{}, 10)

	// Only watch for Write events
	w, err := New(
		func(events []Event) {
			mu.Lock()
			receivedEvents = append(receivedEvents, events...)
			mu.Unlock()
			select {
			case eventReceived <- struct{}{}:
			default:
			}
		},
		WithEventFilter(Write),
		WithDebouncer(NewDebouncer(50*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	// Create a file (should be filtered out)
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Give it a moment for Create event to (not) be processed
	time.Sleep(200 * time.Millisecond)

	// Modify the file (should trigger Write event)
	if err := os.WriteFile(testFile, []byte("world"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Wait for event
	select {
	case <-eventReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for event")
	}

	mu.Lock()
	defer mu.Unlock()

	// Check that we only got Write events
	for _, e := range receivedEvents {
		if e.Type&Write == 0 {
			t.Errorf("expected only Write events, got %+v", e)
		}
	}
}

func TestWatcherClose(t *testing.T) {
	w, err := New(func(events []Event) {})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	// Close should succeed
	if err := w.Close(); err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	// Close again should be no-op
	if err := w.Close(); err != nil {
		t.Fatalf("Close() again failed: %v", err)
	}

	// Operations after close should return ErrClosed
	tmpDir := t.TempDir()
	if err := w.Add(tmpDir); err != ErrClosed {
		t.Errorf("Add() after close = %v, want %v", err, ErrClosed)
	}
}

func TestWatcherClose_WaitsForPollingLoopExit(t *testing.T) {
	tmpDir := t.TempDir()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once

	w, err := New(
		func(events []Event) {},
		WithPolling(true),
		WithPollInterval(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer func() {
		releaseOnce.Do(func() { close(release) })
		_ = w.Close()
	}()

	originalSnapshotEntries := w.snapshotEntries
	w.snapshotEntries = func(root string, recursive bool, isIgnored func(string) bool) (map[string]fileMeta, map[string]error, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return originalSnapshotEntries(root, recursive, isIgnored)
	}

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("polling scan did not start")
	}

	closed := make(chan struct{})
	go func() {
		if err := w.Close(); err != nil {
			t.Errorf("Close() failed: %v", err)
		}
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close() returned before in-flight polling scan finished")
	case <-time.After(50 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close() did not wait for polling loop exit")
	}
}

func TestWatcherClose_WaitsForDebouncedHandler(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "event.txt")
	if err := os.WriteFile(testFile, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once

	w, err := New(
		func(events []Event) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		},
		WithDebouncer(NewDebouncer(5*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer func() {
		releaseOnce.Do(func() { close(release) })
		_ = w.Close()
	}()

	w.handleEvent(fsnotify.Event{Name: testFile, Op: fsnotify.Write})

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("debounced handler did not start")
	}

	closed := make(chan struct{})
	go func() {
		if err := w.Close(); err != nil {
			t.Errorf("Close() failed: %v", err)
		}
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close() returned before debounced handler completed")
	case <-time.After(50 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(release) })

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close() did not wait for debounced handler completion")
	}
}

func TestEventType(t *testing.T) {
	tests := []struct {
		name       string
		eventType  EventType
		wantCreate bool
		wantWrite  bool
		wantRemove bool
	}{
		{"Create", Create, true, false, false},
		{"Write", Write, false, true, false},
		{"Remove", Remove, false, false, true},
		{"Create|Write", Create | Write, true, true, false},
		{"All", All, true, true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.eventType&Create != 0; got != tt.wantCreate {
				t.Errorf("Create = %v, want %v", got, tt.wantCreate)
			}
			if got := tt.eventType&Write != 0; got != tt.wantWrite {
				t.Errorf("Write = %v, want %v", got, tt.wantWrite)
			}
			if got := tt.eventType&Remove != 0; got != tt.wantRemove {
				t.Errorf("Remove = %v, want %v", got, tt.wantRemove)
			}
		})
	}
}

func TestWatcherNonExistentPath(t *testing.T) {
	w, err := New(func(events []Event) {})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	// Try to add non-existent path
	err = w.Add("/nonexistent/path/that/does/not/exist")
	if err == nil {
		t.Error("Add() for non-existent path should fail")
	}
}

func TestWatcherPollingCreateWriteRemove(t *testing.T) {
	tmpDir := t.TempDir()

	var mu sync.Mutex
	var received []Event

	w, err := New(
		func(events []Event) {
			mu.Lock()
			received = append(received, events...)
			mu.Unlock()
		},
		WithPolling(true),
		WithPollInterval(20*time.Millisecond),
		WithDebouncer(NewDebouncer(10*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	testFile := filepath.Join(tmpDir, "poll.txt")

	waitFor := func(cond func() bool, msg string) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := cond()
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", msg)
	}

	contains := func(path string, typ EventType) bool {
		for _, e := range received {
			if e.Path == path && e.Type&typ != 0 {
				return true
			}
		}
		return false
	}

	// Create
	if err := os.WriteFile(testFile, []byte("hello"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	waitFor(func() bool { return contains(testFile, Create) }, "create event")

	// Modify
	if err := os.WriteFile(testFile, []byte("world"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	waitFor(func() bool { return contains(testFile, Write) }, "write event")

	// Remove
	if err := os.Remove(testFile); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	waitFor(func() bool { return contains(testFile, Remove) }, "remove event")
}

func TestWatcherPollingRecursive(t *testing.T) {
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	var mu sync.Mutex
	var received []Event

	w, err := New(
		func(events []Event) {
			mu.Lock()
			received = append(received, events...)
			mu.Unlock()
		},
		WithPolling(true),
		WithRecursive(true),
		WithPollInterval(20*time.Millisecond),
		WithDebouncer(NewDebouncer(10*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	testFile := filepath.Join(subDir, "nested.txt")
	if err := os.WriteFile(testFile, []byte("hi"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	waitFor := func(cond func() bool, msg string) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := cond()
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", msg)
	}

	waitFor(func() bool {
		for _, e := range received {
			if e.Path == testFile && e.Type&Create != 0 {
				return true
			}
		}
		return false
	}, "recursive create")
}

func TestEventTypeFromFsnotify(t *testing.T) {
	tests := []struct {
		op       fsnotify.Op
		expected EventType
	}{
		{fsnotify.Create, Create},
		{fsnotify.Write, Write},
		{fsnotify.Remove, Remove},
		{fsnotify.Rename, Rename},
		{fsnotify.Chmod, Chmod},
		{fsnotify.Create | fsnotify.Write, Create | Write},
	}

	for _, tt := range tests {
		got := eventTypeFromFsnotify(tt.op)
		if got != tt.expected {
			t.Errorf("eventTypeFromFsnotify(%v) = %v, want %v", tt.op, got, tt.expected)
		}
	}
}

func TestWatcherIgnorePaths(t *testing.T) {
	tmpDir := t.TempDir()
	ignoredDir := filepath.Join(tmpDir, "ignored")
	if err := os.Mkdir(ignoredDir, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	var mu sync.Mutex
	var received []Event
	eventReceived := make(chan struct{}, 10)

	w, err := New(
		func(events []Event) {
			mu.Lock()
			received = append(received, events...)
			mu.Unlock()
			select {
			case eventReceived <- struct{}{}:
			default:
			}
		},
		WithRecursive(true),
		WithIgnorePaths([]string{"ignored"}),
		WithDebouncer(NewDebouncer(50*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer w.Close()

	if err := w.Add(tmpDir); err != nil {
		t.Fatalf("Add() failed: %v", err)
	}

	// Create file in ignored dir
	ignoredFile := filepath.Join(ignoredDir, "should_be_ignored.txt")
	if err := os.WriteFile(ignoredFile, []byte("ignored"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Create file in root (should be detected)
	rootFile := filepath.Join(tmpDir, "root.txt")
	if err := os.WriteFile(rootFile, []byte("detected"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Wait for event
	select {
	case <-eventReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for event")
	}

	mu.Lock()
	defer mu.Unlock()

	for _, e := range received {
		if e.Path == ignoredFile {
			t.Errorf("received event for ignored file: %s", e.Path)
		}
	}
}

// =============================================================================
// isPathUnderRoots — all branches (bd-4b4zf)
// =============================================================================

func TestIsPathUnderRoots_AllBranches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		path  string
		roots []string
		want  bool
	}{
		{"empty roots", "/foo/bar", nil, false},
		{"exact match", "/foo", []string{"/foo"}, true},
		{"nested path", "/foo/bar/baz", []string{"/foo"}, true},
		{"sibling path not matched", "/foobar", []string{"/foo"}, false},
		{"no match", "/bar", []string{"/foo"}, false},
		{"multiple roots match second", "/bar/baz", []string{"/foo", "/bar"}, true},
		{"multiple roots no match", "/qux", []string{"/foo", "/bar"}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := isPathUnderRoots(tc.path, tc.roots)
			if got != tc.want {
				t.Errorf("isPathUnderRoots(%q, %v) = %v, want %v", tc.path, tc.roots, got, tc.want)
			}
		})
	}
}

func TestWatcherIgnoresMatchingFileEventsAndEvictsRenamedDirWatch(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seen []Event
	w, err := New(
		func(events []Event) {
			mu.Lock()
			seen = append(seen, events...)
			mu.Unlock()
		},
		WithRecursive(true),
		WithIgnorePaths([]string{"*.log", ".git"}),
		WithDebounceDuration(10*time.Millisecond),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if err := w.Add(dir); err != nil {
		t.Fatal(err)
	}

	// Ignored file event must be dropped before debouncer dispatch.
	if err := os.WriteFile(filepath.Join(dir, "debug.log"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	foundKeep := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range seen {
			if filepath.Base(ev.Path) == "debug.log" {
				mu.Unlock()
				t.Fatalf("watcher emitted ignored file event: %+v", ev)
			}
			if filepath.Base(ev.Path) == "keep.txt" {
				foundKeep = true
			}
		}
		mu.Unlock()
		if foundKeep {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !foundKeep {
		t.Fatalf("watcher never emitted expected non-ignored file event keep.txt (seen=%+v)", seen)
	}

	// Verify removeWatchedPathLocked returns evicted paths for fsWatcher cleanup.
	w.mu.Lock()
	evicted := w.removeWatchedPathLocked(subDir)
	w.mu.Unlock()
	if len(evicted) == 0 {
		t.Fatalf("expected removeWatchedPathLocked(%q) to return evicted watch path", subDir)
	}
}

func TestPollingWatcherDetectsRemovedRootDirectory(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "watched")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "doc.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []Event
	w, err := New(
		func(ev []Event) {
			mu.Lock()
			events = append(events, ev...)
			mu.Unlock()
		},
		WithPolling(true),
		WithPollInterval(time.Hour),
		WithDebounceDuration(5*time.Millisecond),
		WithRecursive(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if err := w.Add(root); err != nil {
		t.Fatal(err)
	}

	// Remove the entire watched root directory and run one synchronous poll.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	w.pollOnce()

	foundRemoved := false
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range events {
			if ev.Path == file && ev.Type == Remove {
				foundRemoved = true
				break
			}
		}
		mu.Unlock()
		if foundRemoved {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !foundRemoved {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("pollOnce() after root removal did not emit Remove for %q (got %+v)", file, events)
	}
}

// watchLogBuffer collects slog output, which watcher goroutines may also write.
type watchLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *watchLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *watchLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A watcher built without WithErrorHandler (the palette's config watcher is
// one) discarded every watch error, so a subdirectory it could not read or
// watch went unwatched without a trace (bd-munhl). New must default to a slog
// warning.
func TestNewWithoutErrorHandlerWarnsAboutUnreadableSubdirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	var logs watchLogBuffer
	prevLogger, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		// slog.SetDefault also redirects the log package; undo both.
		slog.SetDefault(prevLogger)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})

	w, err := New(func([]Event) {}, WithRecursive(true))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s): %v", root, err)
	}

	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, locked) {
		t.Fatalf("unreadable %s was skipped without a warning; slog output: %q", locked, out)
	}
}

// watchErrorLog collects the errors a Watcher reports and the events it
// delivers; both arrive from watcher goroutines.
type watchErrorLog struct {
	mu     sync.Mutex
	errs   []string
	events []Event
}

func (l *watchErrorLog) onError(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err.Error())
}

func (l *watchErrorLog) onEvents(events []Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, events...)
}

func (l *watchErrorLog) errors() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.errs...)
}

func (l *watchErrorLog) delivered() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.events...)
}

// sawEvent waits up to a second for an event on path with type typ.
func (l *watchErrorLog) sawEvent(path string, typ EventType) bool {
	deadline := time.Now().Add(time.Second)
	for {
		l.mu.Lock()
		for _, ev := range l.events {
			if ev.Path == path && ev.Type&typ != 0 {
				l.mu.Unlock()
				return true
			}
		}
		l.mu.Unlock()
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireOneErrorNaming fails unless exactly one error was reported and it
// names path.
func requireOneErrorNaming(t *testing.T, errs []string, path, when string) {
	t.Helper()
	if len(errs) != 1 || !strings.Contains(errs[0], path) {
		t.Fatalf("%s: want exactly one error naming %s, got %d: %q", when, path, len(errs), errs)
	}
}

// In poll mode (used when fsnotify is unavailable) every watched directory
// is also scanned as a root, so one unreadable folder failed the scans of
// all its ancestors on every tick: `ntm watch --json` emitted a watch_error
// per ancestor per poll, forever, and a file created directly in the watched
// root was never delivered because the root's whole scan failed. The folder
// must be reported once and skipped, and the rest of the tree still watched.
func TestPollReportsUnreadableSubdirOnceAndKeepsWatchingTheRest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "a", "b")
	inside := filepath.Join(locked, "inside.go")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var rec watchErrorLog
	// The hour-long interval keeps the poll goroutine idle; the test runs
	// each scan itself so it can count reports per scan.
	w, err := New(rec.onEvents, WithPolling(true), WithRecursive(true),
		WithPollInterval(time.Hour), WithDebounceDuration(5*time.Millisecond), WithErrorHandler(rec.onError))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s): %v", root, err)
	}
	if got := rec.errors(); len(got) != 0 {
		t.Fatalf("premise: readable tree reported errors %q", got)
	}

	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	for range 5 {
		w.pollOnce()
	}
	requireOneErrorNaming(t, rec.errors(), locked, "five polls with a/b unreadable")

	created := filepath.Join(root, "after.go")
	if err := os.WriteFile(created, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.pollOnce()
	if !rec.sawEvent(created, Create) {
		t.Fatalf("file created in the watched root while a/b is unreadable was not delivered (events %+v)", rec.delivered())
	}
	// The file under the unreadable folder is unseen, not removed.
	if rec.sawEvent(inside, Remove) {
		t.Fatalf("%s was reported removed while its folder was only unreadable", inside)
	}

	// Readable again: nothing to report. Unreadable again: reported again.
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	w.pollOnce()
	requireOneErrorNaming(t, rec.errors(), locked, "a/b readable again")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	w.pollOnce()
	w.pollOnce()
	if got := rec.errors(); len(got) != 2 || !strings.Contains(got[1], locked) {
		t.Fatalf("a/b unreadable again: want the error reported a second time, got %q", got)
	}
}

// Adding a tree in poll mode failed outright when any folder in it was
// unreadable, though fsnotify mode skips that folder and watches the rest.
func TestPollAddSkipsUnreadableSubdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	var rec watchErrorLog
	w, err := New(rec.onEvents, WithPolling(true), WithRecursive(true),
		WithPollInterval(time.Hour), WithDebounceDuration(5*time.Millisecond), WithErrorHandler(rec.onError))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s) with an unreadable subfolder: %v", root, err)
	}
	requireOneErrorNaming(t, rec.errors(), locked, "Add")

	// The first poll meets the same folder; it was already reported.
	created := filepath.Join(root, "new.go")
	if err := os.WriteFile(created, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.pollOnce()
	requireOneErrorNaming(t, rec.errors(), locked, "first poll after Add")
	if !rec.sawEvent(created, Create) {
		t.Fatalf("file created in the watched root was not delivered (events %+v)", rec.delivered())
	}
}

// fsnotify mode reported one unreadable folder twice: once when the watch on
// it failed and again when the walk could not list it.
func TestRecursiveAddReportsUnreadableDirOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	open := filepath.Join(root, "open")
	for _, dir := range []string{locked, open} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	var rec watchErrorLog
	w, err := New(rec.onEvents, WithRecursive(true), WithErrorHandler(rec.onError))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if w.pollMode {
		t.Skip("fsnotify unavailable here; poll mode is covered by TestPollAddSkipsUnreadableSubdir")
	}
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s): %v", root, err)
	}
	requireOneErrorNaming(t, rec.errors(), locked, "Add")
	watched := false
	for _, p := range w.WatchedPaths() {
		watched = watched || p == open
	}
	if !watched {
		t.Fatalf("readable sibling %s is not watched (watched %v)", open, w.WatchedPaths())
	}
}

// On macOS, kqueue fails the watch on a directory when any one entry in it
// cannot be opened: here a symlink loop (ELOOP). That failure says nothing
// about the readable folders below, yet the walk stopped descending after
// any failed watch, so this whole tree went unwatched. On Linux the watch on
// root succeeds and the test only checks the folders are watched.
func TestRecursiveAddWatchesBelowADirWhoseWatchFailedForAnEntry(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	deeper := filepath.Join(sub, "deeper")
	if err := os.MkdirAll(deeper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}

	var rec watchErrorLog
	w, err := New(rec.onEvents, WithRecursive(true), WithErrorHandler(rec.onError))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if w.pollMode {
		t.Skip("fsnotify unavailable here; the skip-on-failed-watch rule is fsnotify-only")
	}
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s): %v", root, err)
	}
	watched := make(map[string]bool)
	for _, p := range w.WatchedPaths() {
		watched[p] = true
	}
	for _, dir := range []string{sub, deeper} {
		if !watched[dir] {
			t.Fatalf("readable %s is not watched (watched %v, errors %q)", dir, w.WatchedPaths(), rec.errors())
		}
	}
	// A failed watch on root must still be reported, not swallowed.
	if !watched[root] {
		requireOneErrorNaming(t, rec.errors(), root, "Add with root's watch failing")
	}
}

// Only a failure that also dooms the subdirectories stops the walk: no read
// access, or an exhausted watch or descriptor limit. The errors arrive
// wrapped, as fsnotify returns them.
func TestAddErrorCoversSubtree(t *testing.T) {
	wrap := func(errno syscall.Errno) error {
		return fmt.Errorf("%q: %w", "/x/entry", &fs.PathError{Op: "open", Path: "/x/entry", Err: errno})
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"permission denied", wrap(syscall.EACCES), true},
		{"operation not permitted", wrap(syscall.EPERM), true},
		{"inotify watch limit", syscall.ENOSPC, true},
		{"process descriptor limit", wrap(syscall.EMFILE), true},
		{"system descriptor limit", wrap(syscall.ENFILE), true},
		{"symlink loop in an entry", wrap(syscall.ELOOP), false},
		{"entry vanished mid-listing", wrap(syscall.ENOENT), false},
		{"other", errors.New("boom"), false},
	}
	for _, tc := range cases {
		if got := addErrorCoversSubtree(tc.err); got != tc.want {
			t.Errorf("%s (%v): addErrorCoversSubtree = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// In recursive poll mode a folder that is readable but not searchable (r--)
// is met by several roots: the scans of root and of a list a/b but cannot
// stat it, and the scan of a/b as its own root cannot stat it either. Each
// gave different error text, and the roots were scanned in map order, so
// the error kept for a/b changed from poll to poll and was reported again
// each time it changed.
func TestPollReportsANonSearchableDirOnceAcrossRoots(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	a := filepath.Join(root, "a")
	b := filepath.Join(a, "b")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}

	var rec watchErrorLog
	w, err := New(rec.onEvents, WithPolling(true), WithRecursive(true),
		WithPollInterval(time.Hour), WithDebounceDuration(5*time.Millisecond), WithErrorHandler(rec.onError))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if err := w.Add(root); err != nil {
		t.Fatalf("Add(%s): %v", root, err)
	}
	if err := os.Chmod(a, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(a, 0o755) })

	for range 40 {
		w.pollOnce()
	}
	requireOneErrorNaming(t, rec.errors(), b, "40 polls with a readable but not searchable")
}
