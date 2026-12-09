//go:build unix

package tmux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPaneStreamerRealFIFOStreamsUnterminatedAndJoinsIdleShutdown(t *testing.T) {
	t.Parallel()

	fifoPath := filepath.Join(t.TempDir(), "pane_live.fifo")
	if err := createFIFO(fifoPath); err != nil {
		t.Fatalf("createFIFO: %v", err)
	}
	fifo, err := openPaneStreamFIFO(fifoPath)
	if err != nil {
		t.Fatalf("open FIFO: %v", err)
	}
	fifoFD, fifoStat := fifoDescriptorIdentity(t, fifo)
	t.Cleanup(func() { _ = fifo.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan struct{})
	events := make(chan StreamEvent, 64)
	const maxBytes = 64
	ps := NewPaneStreamer(nil, "%99", func(ev StreamEvent) {
		events <- ev
	}, PaneStreamerConfig{
		MaxBytesPerEvent:  maxBytes,
		MaxLinesPerEvent:  8,
		FlushInterval:     10 * time.Millisecond,
		FallbackPollLines: 16,
	})

	done := make(chan error, 1)
	go func() {
		done <- ps.readOutputStream(ctx, stopCh, fifo)
		close(events)
	}()

	writer, err := os.OpenFile(fifoPath, os.O_WRONLY, os.ModeNamedPipe)
	if err != nil {
		t.Fatalf("open FIFO writer: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	// 1. Unterminated prompt appears promptly without a newline.
	if _, err := writer.Write([]byte("agent> ")); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	ev1 := nextOutputEvent(t, events)
	if !ev1.Partial || ev1.ContinuesLine || strings.Join(ev1.Lines, "\n") != "agent> " {
		t.Fatalf("unexpected prompt event: %+v", ev1)
	}

	// 2. CR-based progress without newline continues the line promptly.
	if _, err := writer.Write([]byte("\rprogress 50%\rprogress 100%")); err != nil {
		t.Fatalf("write CR progress: %v", err)
	}
	ev2 := nextOutputEvent(t, events)
	if !ev2.Partial || !ev2.ContinuesLine || !strings.Contains(strings.Join(ev2.SnapshotLines, "\n"), "progress 100%") {
		t.Fatalf("unexpected CR progress event: %+v", ev2)
	}

	// 3. Large unterminated UTF-8 output stays bounded per event and valid UTF-8.
	giant := strings.Repeat("🙂a", 120) // 600 bytes > 9x maxBytes
	if _, err := writer.Write([]byte(giant)); err != nil {
		t.Fatalf("write giant output: %v", err)
	}
	var assembled strings.Builder
	for assembled.Len() < len(giant) {
		ev := nextOutputEvent(t, events)
		frag := strings.Join(ev.Lines, "\n")
		if len(frag) > maxBytes || !utf8.ValidString(frag) {
			t.Fatalf("unbounded or invalid UTF-8 fragment: len=%d valid=%v", len(frag), utf8.ValidString(frag))
		}
		if len(strings.Join(ev.SnapshotLines, "\n")) > maxBytes {
			t.Fatalf("snapshot exceeded maxBytes=%d: len=%d", maxBytes, len(strings.Join(ev.SnapshotLines, "\n")))
		}
		assembled.WriteString(frag)
	}
	if assembled.String() != giant {
		t.Fatalf("giant output mismatch: got %d bytes, want %d bytes", assembled.Len(), len(giant))
	}

	// 4. Shutting down an idle real FIFO must unblock the reader goroutine,
	// join it promptly and close the descriptor. A FIFO opened with
	// os.OpenFile on darwin stays in read(2) here (bd-9lap9).
	close(stopCh)
	_ = fifo.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("idle FIFO shutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("real FIFO shutdown left reader goroutine blocked (FIFO descriptor %d still open: %v)",
			fifoFD, fifoDescriptorOpen(fifoFD, fifoStat))
	}
	if fifoDescriptorOpen(fifoFD, fifoStat) {
		t.Fatalf("FIFO descriptor %d still open after the reader joined", fifoFD)
	}
}

// TestPaneStreamerStopReleasesIdlePipePaneReader goes through Start, tmux
// pipe-pane and runFIFOReader, lets the reader go idle inside Read, and then
// requires Stop to return, close the FIFO descriptor and end every goroutine
// the stream started. On darwin a FIFO opened with os.OpenFile sat in a
// blocking read(2) that Close could not interrupt, so Stop never returned and
// the reader goroutine and descriptor leaked (bd-9lap9).
//
// The target is a pane ID, as serve uses, so the FIFO name contains '%'; the
// directory adds '#' and '%'. tmux expands both in the pipe-pane command, and
// unescaped they sent the pane's output to some other file.
func TestPaneStreamerStopReleasesIdlePipePaneReader(t *testing.T) {
	t.Parallel()

	session := createTestSession(t)
	panes, err := GetPanes(session)
	if err != nil {
		t.Fatalf("GetPanes: %v", err)
	}
	if len(panes) == 0 {
		t.Fatal("test session has no panes")
	}
	target := panes[0].ID
	if !strings.HasPrefix(target, "%") {
		t.Fatalf("pane ID %q is not a %%N pane ID", target)
	}
	marker := fmt.Sprintf("bd9lap9_%d_%d", os.Getpid(), time.Now().UnixNano())

	events := make(chan StreamEvent, 256)
	ps := NewPaneStreamer(nil, target, func(ev StreamEvent) {
		select {
		case events <- ev:
		default:
		}
	}, PaneStreamerConfig{
		FIFODir:       filepath.Join(t.TempDir(), "streams #S %H"),
		FlushInterval: 10 * time.Millisecond,
	})

	// Goroutines inherit profiler labels from the goroutine that starts them,
	// so this label marks exactly the goroutines this stream starts.
	const labelKey = "ntm_test_pane_stream"
	var startErr error
	pprof.Do(context.Background(), pprof.Labels(labelKey, marker), func(ctx context.Context) {
		startErr = ps.Start(ctx)
	})
	if startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	// Bounded so a regression fails this test instead of hanging the package.
	t.Cleanup(func() { stopPaneStreamerWithin(ps, 5*time.Second) })
	if ps.UsingFallback() {
		t.Fatal("stream fell back to polling; the pipe-pane FIFO reader is not under test")
	}

	if err := SendKeys(target, "echo "+marker, true); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	deadline := time.After(10 * time.Second)
	var output strings.Builder
	for !strings.Contains(output.String(), marker) {
		select {
		case ev := <-events:
			if ev.IsFull {
				t.Fatalf("got a polling snapshot, want pipe-pane output: %+v", ev)
			}
			// The pane echoes keystrokes, so fragments are joined before matching.
			output.WriteString(strings.Join(ev.Lines, "\n"))
		case <-deadline:
			t.Fatalf("pane output never arrived through the pipe-pane FIFO; received %q", output.String())
		}
	}
	// Let the shell finish echoing so the reader is parked in an idle Read.
	// Bounded: a pane that never stops producing output fails the test
	// instead of hanging the package.
	const quietPeriod = 300 * time.Millisecond
	quiet := time.NewTimer(quietPeriod)
	defer quiet.Stop()
	quietDeadline := time.After(10 * time.Second)
	for idle := false; !idle; {
		select {
		case <-events:
			quiet.Reset(quietPeriod)
		case <-quiet.C:
			idle = true
		case <-quietDeadline:
			t.Fatalf("pane output did not pause for %s within 10s, so the reader never went idle", quietPeriod)
		}
	}

	ps.fifoMu.Lock()
	fifo := ps.fifo
	ps.fifoMu.Unlock()
	if fifo == nil {
		t.Fatal("reader delivered output without publishing its FIFO descriptor")
	}
	fifoFD, fifoStat := fifoDescriptorIdentity(t, fifo)
	fifoPath := ps.fifoPath
	// runFIFOReader and readOutputStream's reader goroutine.
	if n := labelledGoroutines(t, labelKey, marker); n < 2 {
		t.Fatalf("found %d labelled stream goroutines before Stop, want at least 2", n)
	}

	if !stopPaneStreamerWithin(ps, 5*time.Second) {
		t.Fatalf("Stop did not return for an idle pipe-pane stream: FIFO descriptor %d open=%v, %d stream goroutines alive",
			fifoFD, fifoDescriptorOpen(fifoFD, fifoStat), labelledGoroutines(t, labelKey, marker))
	}
	if fifoDescriptorOpen(fifoFD, fifoStat) {
		t.Fatalf("FIFO descriptor %d still open after Stop", fifoFD)
	}
	if _, err := os.Lstat(fifoPath); !os.IsNotExist(err) {
		t.Fatalf("FIFO %s not removed after Stop: %v", fifoPath, err)
	}
	// Stop joins the goroutines; each still has to return from its last
	// deferred call before it leaves the profile.
	for wait := time.Now().Add(2 * time.Second); ; {
		n := labelledGoroutines(t, labelKey, marker)
		if n == 0 {
			break
		}
		if time.Now().After(wait) {
			t.Fatalf("%d stream goroutines still alive after Stop", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The stream reader opens only a FIFO at the exact path it created: never a
// regular file or a symlink planted in its place, and never a missing path.
func TestOpenPaneStreamFIFORejectsNonFIFOs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "real.fifo")
	if err := createFIFO(fifoPath); err != nil {
		t.Fatalf("createFIFO: %v", err)
	}
	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, []byte("not a pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.fifo")
	if err := os.Symlink(fifoPath, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"regular file":    regular,
		"symlink to FIFO": link,
		"missing path":    filepath.Join(dir, "missing.fifo"),
		"directory":       dir,
	} {
		if f, err := openPaneStreamFIFO(path); err == nil {
			_ = f.Close()
			t.Errorf("%s: openPaneStreamFIFO(%q) succeeded", name, path)
		}
	}
	f, err := openPaneStreamFIFO(fifoPath)
	if err != nil {
		t.Fatalf("openPaneStreamFIFO(FIFO): %v", err)
	}
	_ = f.Close()
}

// stopPaneStreamerWithin reports whether Stop returned within d. A Stop that
// does not return is left running in its goroutine.
func stopPaneStreamerWithin(ps *PaneStreamer, d time.Duration) bool {
	stopped := make(chan struct{})
	go func() {
		ps.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		return true
	case <-time.After(d):
		return false
	}
}

// fifoDescriptorIdentity returns the descriptor number behind f and what it
// refers to, without the side effects of (*os.File).Fd.
func fifoDescriptorIdentity(t *testing.T, f *os.File) (int, syscall.Stat_t) {
	t.Helper()
	conn, err := f.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	fd := -1
	if err := conn.Control(func(raw uintptr) { fd = int(raw) }); err != nil {
		t.Fatalf("Control: %v", err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Fatalf("fstat descriptor %d: %v", fd, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		t.Fatalf("descriptor %d is not a FIFO (mode %#o)", fd, st.Mode)
	}
	return fd, st
}

// fifoDescriptorOpen reports whether fd still refers to the FIFO identified by
// want. A closed descriptor fails fstat; a number already reused by another
// open file refers to a different inode.
func fifoDescriptorOpen(fd int, want syscall.Stat_t) bool {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return false
	}
	return st.Dev == want.Dev && st.Ino == want.Ino
}

// labelledGoroutines counts live goroutines carrying the profiler label
// key=value.
func labelledGoroutines(t *testing.T, key, value string) int {
	t.Helper()
	var profile strings.Builder
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Fatalf("goroutine profile: %v", err)
	}
	total, err := countLabelledGoroutines(profile.String(), key, value)
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// countLabelledGoroutines sums the goroutine counts of the records in a debug=1
// goroutine profile that carry the label key=value. Records are separated by
// blank lines; the first one starts with the "goroutine profile: total N"
// header, which is not part of the record.
func countLabelledGoroutines(profile, key, value string) (int, error) {
	label := fmt.Sprintf("%q:%q", key, value)
	total := 0
	for _, record := range strings.Split(profile, "\n\n") {
		if strings.HasPrefix(record, "goroutine profile:") {
			_, record, _ = strings.Cut(record, "\n")
		}
		if !strings.Contains(record, "\n# labels: {") || !strings.Contains(record, label) {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(record, "%d @", &n); err != nil {
			return 0, fmt.Errorf("parse goroutine profile record %q: %w", record, err)
		}
		total += n
	}
	return total, nil
}

// The labelled record may sort first in the profile, right after its header.
func TestCountLabelledGoroutinesSkipsProfileHeader(t *testing.T) {
	t.Parallel()
	const profile = "goroutine profile: total 4\n" +
		"2 @ 0x1 0x2\n# labels: {\"ntm_test_pane_stream\":\"m1\"}\n#\t0x1\tmain.reader+0x10\t/x.go:1\n\n" +
		"1 @ 0x3\n#\t0x3\tmain.other+0x10\t/x.go:2\n\n" +
		"1 @ 0x4\n# labels: {\"ntm_test_pane_stream\":\"m1\"}\n#\t0x4\tmain.flusher+0x10\t/x.go:3\n"
	got, err := countLabelledGoroutines(profile, "ntm_test_pane_stream", "m1")
	if err != nil || got != 3 {
		t.Fatalf("countLabelledGoroutines = %d, %v; want 3 labelled goroutines", got, err)
	}
	if got, err := countLabelledGoroutines(profile, "ntm_test_pane_stream", "m2"); err != nil || got != 0 {
		t.Fatalf("countLabelledGoroutines(other marker) = %d, %v; want 0", got, err)
	}
}

func TestPaneStreamerClampsSubRuneMaxBytesPerEvent(t *testing.T) {
	t.Parallel()
	// Planted negative: sub-UTFMax byte bounds must clamp so multi-byte runes
	// cannot stall flushing.
	ps := NewPaneStreamer(nil, "%100", func(StreamEvent) {}, PaneStreamerConfig{MaxBytesPerEvent: 1})
	if ps.config.MaxBytesPerEvent < utf8.UTFMax {
		t.Fatalf("MaxBytesPerEvent = %d, want >= %d", ps.config.MaxBytesPerEvent, utf8.UTFMax)
	}
}
