//go:build unix

package pipeline

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// newShellGate creates a deadlock-free O_RDWR POSIX FIFO gate in dir so shell
// test fixtures block on a single builtin `read` instead of spawning `/bin/sleep`
// every 10-20ms (which triggers host-wide `/proc/stat` process-birth churn).
func newShellGate(t *testing.T, dir, name string) (waitSnippet string, release func()) {
	t.Helper()
	waitSnippet, _, release = newShellGateWithSignal(t, dir, name)
	return waitSnippet, release
}

func releaseShellGate(dir, name string) {
	safe := strings.NewReplacer("/", "_", " ", "_", ".", "_").Replace(name)
	markerPath := filepath.Join(dir, safe+".gate.done")
	fifoPath := filepath.Join(dir, safe+".gate.fifo")
	tmp := markerPath + ".tmp"
	_ = os.WriteFile(tmp, []byte("go"), 0o600)
	_ = os.Rename(tmp, markerPath)
	if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_, _ = f.Write(bytes.Repeat([]byte{'\n'}, 256))
		_ = f.Close()
	}
}

func newShellGateWithSignal(t *testing.T, dir, name string) (waitSnippet, signalSnippet string, release func()) {
	t.Helper()
	safe := strings.NewReplacer("/", "_", " ", "_", ".", "_").Replace(name)
	markerPath := filepath.Join(dir, safe+".gate.done")
	fifoPath := filepath.Join(dir, safe+".gate.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifoPath, err)
	}
	f, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open fifo %s: %v", fifoPath, err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			tmp := markerPath + ".tmp"
			_ = os.WriteFile(tmp, []byte("go"), 0o600)
			_ = os.Rename(tmp, markerPath)
			_, _ = f.Write(bytes.Repeat([]byte{'\n'}, 256))
		})
	}
	t.Cleanup(func() {
		release()
		_ = f.Close()
	})
	qMarker := shellSingleQuote(markerPath)
	qFifo := shellSingleQuote(fifoPath)
	waitSnippet = fmt.Sprintf("{ [ -f %s ] || read _ < %s; }", qMarker, qFifo)
	signalSnippet = fmt.Sprintf("{ printf go > %s && printf '\\n\\n\\n\\n\\n\\n\\n\\n' > %s; }", qMarker, qFifo)
	return waitSnippet, signalSnippet, release
}
