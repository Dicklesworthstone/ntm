// Package watcher provides file watching with debouncing using fsnotify.
package watcher

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// ErrClosed is returned when operations are called on a closed Watcher.
var ErrClosed = errors.New("watcher: watcher is closed")

// DefaultPollInterval is used when falling back to polling.
const DefaultPollInterval = time.Second

// EventType represents the type of file system event.
type EventType uint32

const (
	// Create is triggered when a file or directory is created.
	Create EventType = 1 << iota
	// Write is triggered when a file is modified.
	Write
	// Remove is triggered when a file or directory is removed.
	Remove
	// Rename is triggered when a file or directory is renamed.
	Rename
	// Chmod is triggered when file permissions change.
	Chmod
	// All events.
	All = Create | Write | Remove | Rename | Chmod
)

// Event represents a file system event.
type Event struct {
	// Path is the absolute path to the file or directory.
	Path string
	// Type is the type of event.
	Type EventType
	// IsDir is true if the event is for a directory.
	IsDir bool
}

// eventTypeFromFsnotify converts fsnotify.Op to EventType.
func eventTypeFromFsnotify(op fsnotify.Op) EventType {
	var t EventType
	if op.Has(fsnotify.Create) {
		t |= Create
	}
	if op.Has(fsnotify.Write) {
		t |= Write
	}
	if op.Has(fsnotify.Remove) {
		t |= Remove
	}
	if op.Has(fsnotify.Rename) {
		t |= Rename
	}
	if op.Has(fsnotify.Chmod) {
		t |= Chmod
	}
	return t
}

// Handler is called when a file system event occurs.
// Multiple events may be coalesced into a single call due to debouncing.
type Handler func(events []Event)

// ErrorHandler is called when a watch error occurs: a directory that cannot be
// read or watched (that part of the tree then goes unwatched), fsnotify being
// unavailable, an event-queue overflow, or a failed poll scan.
//
// It runs on the goroutine that called Add, or on the Watcher's own event or
// poll goroutine. It may call Add. It must not call Close synchronously when
// it runs on the Watcher's goroutine: Close waits for that goroutine to exit,
// so it would block forever. Call Close from another goroutine instead (for
// example `go w.Close()`).
type ErrorHandler func(err error)

// logWatchError is the ErrorHandler a Watcher uses when the caller sets none,
// so a watch that silently stops covering part of the tree is still reported.
func logWatchError(err error) {
	slog.Warn("watcher: filesystem watch error", "error", err)
}

// fileMeta stores file metadata for poll-based change detection.
type fileMeta struct {
	ModTime time.Time
	Size    int64
	Mode    os.FileMode
	IsDir   bool
}

// Watcher watches files and directories for changes.
type Watcher struct {
	fsWatcher    *fsnotify.Watcher
	debouncer    *Debouncer
	handler      Handler
	errorHandler ErrorHandler
	eventFilter  EventType
	recursive    bool

	// Poll mode fields (for environments where fsnotify is unavailable)
	pollMode        bool
	pollInterval    time.Duration
	snapshots       map[string]fileMeta
	closeCh         chan struct{}
	forcePoll       bool
	snapshotEntries func(string, bool, func(string) bool) (map[string]fileMeta, map[string]error, error)
	// pollErrs holds, for each path a scan could not read, the error last
	// reported for it (guarded by mu). Polling meets the same unreadable
	// directory on every tick; this keeps it to one report until the error
	// changes, or clears and later recurs.
	pollErrs          map[string]string
	wg                sync.WaitGroup
	deliveryMu        sync.Mutex
	deliveryCond      *sync.Cond
	activeDeliveries  int
	closingDeliveries bool

	mu            sync.Mutex
	watchedPaths  map[string]bool
	ignorePaths   []string
	pendingEvents []Event
	closed        bool
}

// New creates a new Watcher.
// By default, all event types are watched. Use WithEventFilter to filter events.
// Use WithRecursive to watch directories recursively.
func New(handler Handler, opts ...Option) (*Watcher, error) {
	w := &Watcher{
		debouncer:       NewDebouncer(DefaultDebounceDuration),
		handler:         handler,
		eventFilter:     All,
		watchedPaths:    make(map[string]bool),
		pollInterval:    DefaultPollInterval,
		snapshotEntries: snapshotEntries,
	}
	w.deliveryCond = sync.NewCond(&w.deliveryMu)

	for _, opt := range opts {
		opt(w)
	}
	if w.errorHandler == nil {
		w.errorHandler = logWatchError
	}

	if !w.forcePoll {
		fsWatcher, err := fsnotify.NewWatcher()
		if err == nil {
			w.fsWatcher = fsWatcher
		} else {
			if w.errorHandler != nil {
				w.errorHandler(fmt.Errorf("fsnotify unavailable, using polling fallback: %w", err))
			}
			w.pollMode = true
		}
	} else {
		w.pollMode = true
	}

	if w.pollMode {
		if w.pollInterval <= 0 {
			w.pollInterval = DefaultPollInterval
		}
		w.snapshots = make(map[string]fileMeta)
		w.pollErrs = make(map[string]string)
		w.closeCh = make(chan struct{})
		w.wg.Add(1)
		go w.runPoll()
	} else {
		w.wg.Add(1)
		go w.run()
	}

	return w, nil
}

// Option configures a Watcher.
type Option func(*Watcher)

// WithDebounceDuration sets the debounce duration for coalescing events.
// Use a real time.Duration to avoid hidden unit conversions.
func WithDebounceDuration(d time.Duration) Option {
	return func(w *Watcher) {
		if d > 0 {
			w.debouncer = NewDebouncer(d)
		}
	}
}

// WithDebouncer sets a custom debouncer.
func WithDebouncer(d *Debouncer) Option {
	return func(w *Watcher) {
		if d != nil {
			w.debouncer = d
		}
	}
}

// WithEventFilter sets which event types to watch.
func WithEventFilter(filter EventType) Option {
	return func(w *Watcher) {
		w.eventFilter = filter
	}
}

// WithErrorHandler routes watch errors to handler so a surface can report them
// the way it reports its other problems. Without it, or with a nil handler,
// errors are logged as slog warnings.
func WithErrorHandler(handler ErrorHandler) Option {
	return func(w *Watcher) {
		w.errorHandler = handler
	}
}

// WithRecursive enables recursive watching of directories.
func WithRecursive(recursive bool) Option {
	return func(w *Watcher) {
		w.recursive = recursive
	}
}

// WithIgnorePaths sets patterns to ignore (matched against file/dir name).
func WithIgnorePaths(patterns []string) Option {
	return func(w *Watcher) {
		w.ignorePaths = patterns
	}
}

// WithPollInterval sets the polling interval (used when polling mode is active).
func WithPollInterval(d time.Duration) Option {
	return func(w *Watcher) {
		if d > 0 {
			w.pollInterval = d
		}
	}
}

// Add adds a path to the watcher.
// If the path is a directory and recursive is enabled, all subdirectories are also watched.
func (w *Watcher) Add(path string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}

	// For poll mode, generate the snapshot before acquiring the lock
	// to minimize lock contention time.
	var pollSnapshot map[string]fileMeta
	var pollUnreadable map[string]error
	if w.pollMode {
		pollSnapshot, pollUnreadable, err = entriesForPath(absPath, info, w.recursive, w.isIgnored)
		if err != nil {
			return err
		}
		// A root that cannot be listed is not watchable; an unreadable
		// directory below it is skipped and reported, as in fsnotify mode.
		if rootErr := pollUnreadable[absPath]; rootErr != nil {
			return rootErr
		}
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrClosed
	}

	if w.watchedPaths[absPath] {
		w.mu.Unlock()
		return nil // Already watching
	}

	if w.pollMode {
		// Merge snapshot and track watched directory paths
		for p, meta := range pollSnapshot {
			w.snapshots[p] = meta
			// In recursive mode, track all directories in watchedPaths
			// to match fsnotify mode behavior
			if w.recursive && meta.IsDir {
				w.watchedPaths[p] = true
			}
		}
		// Always add the root path
		w.watchedPaths[absPath] = true
		reports := w.notePollErrorsLocked(pollUnreadable, false)
		w.mu.Unlock()
		w.reportErrors(reports)
		return nil
	}

	if info.IsDir() && w.recursive {
		w.mu.Unlock() // Release lock for recursive add
		return w.addRecursive(absPath)
	}

	// Non-recursive or file
	if err := w.fsWatcher.Add(absPath); err != nil {
		w.mu.Unlock()
		return err
	}
	w.watchedPaths[absPath] = true
	w.mu.Unlock()

	return nil
}

// isIgnored checks if the path should be ignored.
func (w *Watcher) isIgnored(path string) bool {
	name := filepath.Base(path)
	for _, pattern := range w.ignorePaths {
		if matched, _ := filepath.Match(pattern, name); matched {
			return true
		}
	}
	return false
}

// addRecursive adds a directory and all its subdirectories to the watcher.
// Handles locking internally per directory to allow event interleaving.
func (w *Watcher) addRecursive(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// Skip directories we can't access, but continue walking
			if w.errorHandler != nil {
				w.errorHandler(fmt.Errorf("walking %s: %w", path, err))
			}
			return filepath.SkipDir
		}
		if d.IsDir() {
			// Check ignores (safe without lock as ignorePaths is immutable)
			if w.isIgnored(path) {
				return filepath.SkipDir
			}

			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				return filepath.SkipAll // Stop walking immediately on Close
			}

			if w.watchedPaths[path] {
				w.mu.Unlock()
				return nil
			}

			if err := w.fsWatcher.Add(path); err != nil {
				// Report error outside lock so handler callbacks (e.g., Close/Add) cannot deadlock.
				errHandler := w.errorHandler
				w.mu.Unlock()
				if errHandler != nil {
					errHandler(fmt.Errorf("watching %s: %w", path, err))
				}
				if addErrorCoversSubtree(err) {
					return filepath.SkipDir
				}
				return nil
			}
			w.watchedPaths[path] = true
			w.mu.Unlock()
		}
		return nil
	})
}

// addErrorCoversSubtree reports whether a failed watch on a directory also
// dooms everything below it, so the recursive walk should not descend:
//   - no read access: watching a directory needs it, as listing does, so the
//     walk would fail on the directory again and report it a second time;
//   - an exhausted inotify watch limit (ENOSPC) or descriptor limit (EMFILE,
//     ENFILE; kqueue holds one per watched entry): every directory below
//     would fail the same way, one report each.
//
// Any other failure says nothing about the subdirectories. On macOS, kqueue
// fails the watch on a directory when a single entry in it cannot be opened
// (a symlink loop gives ELOOP; an entry deleted mid-listing gives ENOENT),
// and the readable folders below must still be walked and watched.
func addErrorCoversSubtree(err error) bool {
	return errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE)
}

// Close stops the watcher and releases resources.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		w.closeDeliveries()
		w.wg.Wait()
		return nil
	}

	w.closed = true
	pollMode := w.pollMode
	closeCh := w.closeCh
	fsWatcher := w.fsWatcher
	w.mu.Unlock()

	w.closeDeliveries()
	w.debouncer.Cancel()

	var err error
	if pollMode {
		close(closeCh)
	} else if fsWatcher != nil {
		err = fsWatcher.Close()
	}

	w.wg.Wait()
	return err
}

// run processes events from fsnotify.
func (w *Watcher) run() {
	defer w.wg.Done()

	for {
		select {
		case event, ok := <-w.fsWatcher.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case err, ok := <-w.fsWatcher.Errors:
			if !ok {
				return
			}
			if w.errorHandler != nil {
				w.errorHandler(err)
			}
		}
	}
}

// runPoll processes events by periodically scanning watched paths when fsnotify is unavailable.
func (w *Watcher) runPoll() {
	defer w.wg.Done()

	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			w.pollOnce()
		case <-w.closeCh:
			return
		}
	}
}

// handleEvent processes a single fsnotify event.
func (w *Watcher) handleEvent(fsEvent fsnotify.Event) {
	// Honor WithIgnorePaths uniformly across all event types (matching pollMode).
	if w.isIgnored(fsEvent.Name) {
		return
	}

	eventType := eventTypeFromFsnotify(fsEvent.Op)

	// Check if it's a directory
	isDir := false
	if info, err := os.Stat(fsEvent.Name); err == nil {
		isDir = info.IsDir()
	}

	event := Event{
		Path:  fsEvent.Name,
		Type:  eventType,
		IsDir: isDir,
	}

	// Keep recursive watch topology current independent of delivery filtering.
	// A watcher interested only in Write events still needs Create events for
	// new subdirectories, otherwise later writes inside them are invisible.
	if w.recursive && isDir && eventType&Create != 0 {
		if err := w.addRecursive(fsEvent.Name); err != nil && w.errorHandler != nil {
			w.errorHandler(fmt.Errorf("watching new directory %s: %w", fsEvent.Name, err))
		}
	}

	// If a watched directory was removed or renamed, release its watch descriptor(s)
	// so Linux inotify watches are not leaked on renamed inodes.
	if eventType&Remove != 0 || eventType&Rename != 0 {
		w.mu.Lock()
		evicted := w.removeWatchedPathLocked(fsEvent.Name)
		if !w.closed && w.fsWatcher != nil {
			for _, p := range evicted {
				_ = w.fsWatcher.Remove(p)
			}
		}
		w.mu.Unlock()
	}

	// Filter only user-visible delivery after internal watch maintenance.
	if eventType&w.eventFilter == 0 {
		return
	}

	w.mu.Lock()
	w.pendingEvents = append(w.pendingEvents, event)
	w.mu.Unlock()

	w.triggerPendingEvents()
}

// removeWatchedPathLocked removes path and, in recursive mode, any watched
// descendants, returning the evicted paths so callers can release OS watches.
// It must be called with w.mu held.
func (w *Watcher) removeWatchedPathLocked(path string) []string {
	if !w.recursive {
		if w.watchedPaths[path] {
			delete(w.watchedPaths, path)
			return []string{path}
		}
		return nil
	}

	var evicted []string
	sep := string(os.PathSeparator)
	for watched := range w.watchedPaths {
		if watched == path || strings.HasPrefix(watched, path+sep) {
			delete(w.watchedPaths, watched)
			evicted = append(evicted, watched)
		}
	}
	return evicted
}

// pollOnce scans watched paths and emits events for changes since the last scan.
func (w *Watcher) pollOnce() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	// Snapshot the roots we intend to scan, in a fixed order (see unreadable).
	roots := make([]string, 0, len(w.watchedPaths))
	for p := range w.watchedPaths {
		roots = append(roots, p)
	}
	w.mu.Unlock()
	sort.Strings(roots)

	// Scan the filesystem (slow operation, done without lock)
	currentSnapshot := make(map[string]fileMeta)
	scannedRoots := make([]string, 0, len(roots))
	// unreadable collects every path this scan could not read, from all
	// roots. In recursive mode each directory is also a root, so one
	// unreadable directory is met once per watched ancestor, and the scans
	// may fail on it differently (a folder under a readable but not
	// searchable parent fails "open" from the parent's scan and "stat" as
	// its own root). The first error met is kept, with roots scanned in sorted
	// order, so each poll records the same error and notePollErrorsLocked
	// does not report it again as a change.
	unreadable := make(map[string]error)
	noteUnreadable := func(path string, err error) {
		if _, seen := unreadable[path]; !seen {
			unreadable[path] = err
		}
	}
	for _, root := range roots {
		entries, skipped, err := w.snapshotEntries(root, w.recursive, w.isIgnored)
		if err != nil {
			if os.IsNotExist(err) {
				// Root itself was removed: treat it as scanned so previously
				// tracked entries under it emit Remove events.
				scannedRoots = append(scannedRoots, root)
				continue
			}
			noteUnreadable(root, err)
			continue
		}
		scannedRoots = append(scannedRoots, root)
		for p, meta := range entries {
			currentSnapshot[p] = meta
		}
		for p, skipErr := range skipped {
			noteUnreadable(p, skipErr)
		}
	}
	unreadablePaths := make([]string, 0, len(unreadable))
	for p := range unreadable {
		unreadablePaths = append(unreadablePaths, p)
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	reports := w.notePollErrorsLocked(unreadable, true)
	w.mu.Unlock()
	w.reportErrors(reports)

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return
	}

	var events []Event

	// 1. Detect Creates and Updates
	for path, meta := range currentSnapshot {
		// Verify the path is still covered by current watched paths
		// (Avoid re-adding files if Remove() was called during scan)
		if !w.isWatched(path) {
			continue
		}

		prev, ok := w.snapshots[path]
		if !ok {
			if Create&w.eventFilter != 0 {
				events = append(events, Event{Path: path, Type: Create, IsDir: meta.IsDir})
			}
			w.snapshots[path] = meta
			continue
		}

		eventType := EventType(0)
		if meta.ModTime != prev.ModTime || meta.Size != prev.Size {
			eventType |= Write
		}
		if meta.Mode != prev.Mode {
			eventType |= Chmod
		}
		if eventType != 0 {
			if eventType&w.eventFilter != 0 {
				events = append(events, Event{Path: path, Type: eventType, IsDir: meta.IsDir})
			}
			w.snapshots[path] = meta
		}
	}

	// 2. Detect Removes
	// We only consider removals for paths that fall under the roots we *actually scanned*.
	// This prevents deleting entries for new roots added via Add() during the scan.
	for path, prev := range w.snapshots {
		// If it exists in current scan, it's not removed
		if _, ok := currentSnapshot[path]; ok {
			continue
		}

		// Check if this path belongs to one of the roots we successfully scanned
		// (or whose root vanished). Failed scans must not trigger spurious Remove storms,
		// and neither may a skipped unreadable subtree: its entries are unseen, not gone.
		if isPathUnderRoots(path, scannedRoots) && !isPathUnderRoots(path, unreadablePaths) {
			if Remove&w.eventFilter != 0 {
				events = append(events, Event{Path: path, Type: Remove, IsDir: prev.IsDir})
			}
			delete(w.snapshots, path)
		}
	}

	if len(events) == 0 {
		return
	}

	w.pendingEvents = append(w.pendingEvents, events...)

	w.triggerPendingEvents()
}

// notePollErrorsLocked records the paths a poll-mode scan could not read and
// returns the errors to report: those for a path with no error on record, or
// with a different one. With clearStale (a full poll of every root), a
// recorded path missing from errs was read cleanly, so it is forgotten and a
// later failure there is reported again. Call with w.mu held, and report the
// returned errors after releasing it.
func (w *Watcher) notePollErrorsLocked(errs map[string]error, clearStale bool) []error {
	if clearStale {
		for path := range w.pollErrs {
			if _, ok := errs[path]; !ok {
				delete(w.pollErrs, path)
			}
		}
	}
	paths := make([]string, 0, len(errs))
	for path := range errs {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var reports []error
	for _, path := range paths {
		err := fmt.Errorf("walking %s: %w", path, errs[path])
		if w.pollErrs[path] == err.Error() {
			continue
		}
		w.pollErrs[path] = err.Error()
		reports = append(reports, err)
	}
	return reports
}

// reportErrors passes errs to the error handler. Call it without w.mu held,
// so a handler that calls Add, or Close from the goroutine that called Add,
// does not deadlock on w.mu. It does not make Close safe on the poll
// goroutine: see ErrorHandler.
func (w *Watcher) reportErrors(errs []error) {
	if w.errorHandler == nil {
		return
	}
	for _, err := range errs {
		w.errorHandler(err)
	}
}

func (w *Watcher) triggerPendingEvents() {
	w.debouncer.Trigger(func() {
		if !w.beginDelivery() {
			return
		}
		defer w.endDelivery()

		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return
		}
		toDeliver := w.pendingEvents
		w.pendingEvents = nil
		w.mu.Unlock()

		if len(toDeliver) > 0 && w.handler != nil {
			w.handler(toDeliver)
		}
	})
}

func (w *Watcher) beginDelivery() bool {
	w.deliveryMu.Lock()
	defer w.deliveryMu.Unlock()
	if w.closingDeliveries {
		return false
	}
	w.activeDeliveries++
	return true
}

func (w *Watcher) endDelivery() {
	w.deliveryMu.Lock()
	w.activeDeliveries--
	if w.activeDeliveries == 0 {
		w.deliveryCond.Broadcast()
	}
	w.deliveryMu.Unlock()
}

func (w *Watcher) closeDeliveries() {
	w.deliveryMu.Lock()
	w.closingDeliveries = true
	for w.activeDeliveries > 0 {
		w.deliveryCond.Wait()
	}
	w.deliveryMu.Unlock()
}

// isWatched checks if path is covered by any currently watched path.
// Must be called with w.mu held.
func (w *Watcher) isWatched(path string) bool {
	// Exact match
	if w.watchedPaths[path] {
		return true
	}

	// Check if parent directory is watched (for non-recursive watching of files in a dir)
	dir := filepath.Dir(path)
	if w.watchedPaths[dir] {
		return true
	}

	// Recursive check
	if w.recursive {
		for root := range w.watchedPaths {
			if strings.HasPrefix(path, root+string(os.PathSeparator)) {
				return true
			}
		}
	}
	return false
}

// isPathUnderRoots checks if path is under any of the provided roots.
func isPathUnderRoots(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// snapshotEntries returns the current metadata for the watched root (and children if recursive).
func snapshotEntries(root string, recursive bool, isIgnored func(string) bool) (map[string]fileMeta, map[string]error, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	return entriesForPath(root, info, recursive, isIgnored)
}

// entriesForPath lists root and its children (all descendants when
// recursive). A directory that cannot be listed, or an entry that cannot be
// stat'ed, is left out and returned in unreadable with its error, and the
// scan goes on, so one unreadable subtree does not hide the rest of root. An
// unlistable directory itself stays in entries. The error result is for a
// root that could not be scanned at all.
func entriesForPath(root string, info os.FileInfo, recursive bool, isIgnored func(string) bool) (map[string]fileMeta, map[string]error, error) {
	entries := make(map[string]fileMeta)
	unreadable := make(map[string]error)

	add := func(path string, fi os.FileInfo) {
		entries[path] = fileMeta{
			ModTime: fi.ModTime(),
			Size:    fi.Size(),
			Mode:    fi.Mode(),
			IsDir:   fi.IsDir(),
		}
	}

	// Don't add if root itself is ignored (though unlikely if called explicitly)
	if isIgnored != nil && isIgnored(root) {
		return entries, unreadable, nil
	}

	add(root, info)

	if !info.IsDir() {
		return entries, unreadable, nil
	}

	if recursive {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				// d is nil only when root itself could not be lstat'ed.
				if d == nil || (path == root && os.IsNotExist(err)) {
					return err
				}
				if os.IsNotExist(err) {
					return nil
				}
				// The directory at path could not be listed. It was added
				// on its first visit; skip only what lies under it.
				unreadable[path] = err
				return filepath.SkipDir
			}
			if path == root {
				return nil
			}
			if isIgnored != nil && isIgnored(path) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			fi, statErr := d.Info()
			if statErr != nil {
				if !os.IsNotExist(statErr) {
					unreadable[path] = statErr
				}
				return nil
			}
			add(path, fi)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		return entries, unreadable, nil
	}

	// Non-recursive: include immediate children
	dirEntries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, err
		}
		// Keep whatever was read before the error.
		unreadable[root] = err
	}
	for _, d := range dirEntries {
		path := filepath.Join(root, d.Name())
		if isIgnored != nil && isIgnored(path) {
			continue
		}
		fi, statErr := d.Info()
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				unreadable[path] = statErr
			}
			continue
		}
		add(path, fi)
	}
	return entries, unreadable, nil
}
