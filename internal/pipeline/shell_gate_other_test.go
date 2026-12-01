//go:build !unix

package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newShellGate(t *testing.T, dir, name string) (waitSnippet string, release func()) {
	t.Helper()
	waitSnippet, _, release = newShellGateWithSignal(t, dir, name)
	return waitSnippet, release
}

func releaseShellGate(dir, name string) {
	safe := strings.NewReplacer("/", "_", " ", "_", ".", "_").Replace(name)
	markerPath := filepath.Join(dir, safe+".gate.done")
	tmp := markerPath + ".tmp"
	_ = os.WriteFile(tmp, []byte("go"), 0o600)
	_ = os.Rename(tmp, markerPath)
}

func newShellGateWithSignal(t *testing.T, dir, name string) (waitSnippet, signalSnippet string, release func()) {
	t.Helper()
	safe := strings.NewReplacer("/", "_", " ", "_", ".", "_").Replace(name)
	markerPath := filepath.Join(dir, safe+".gate.done")
	var once sync.Once
	release = func() {
		once.Do(func() {
			tmp := markerPath + ".tmp"
			_ = os.WriteFile(tmp, []byte("go"), 0o600)
			_ = os.Rename(tmp, markerPath)
		})
	}
	t.Cleanup(release)
	qMarker := shellSingleQuote(markerPath)
	waitSnippet = fmt.Sprintf("while [ ! -f %s ]; do sleep 0.01; done", qMarker)
	signalSnippet = fmt.Sprintf("printf go > %s", qMarker)
	return waitSnippet, signalSnippet, release
}
