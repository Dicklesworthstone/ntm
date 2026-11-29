package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func snapshotFixtureProcStat(pid int) []byte {
	return []byte(fmt.Sprintf("%d (fake-sh) S 1 %d %d 0 %d 0 0 0 0 0 0 0 0 0 0 0 1 0 500\n", pid, pid, pid, pid))
}

func snapshotFixtureRoot(t *testing.T, pids ...int) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		"self/status": "State:\tR (running)\n",
		"stat":        "btime 1700000000\n",
	} {
		target := filepath.Join(root, path)
		if err := os.WriteFile(target, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, pid := range pids {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprint(pid)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprint(pid), "stat"), snapshotFixtureProcStat(pid), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestProcFSSnapshotIncompleteObservationsAreNotAbsence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process snapshots use procfs on Linux")
	}
	t.Parallel()
	for _, tc := range []struct {
		name           string
		readError      error
		malformed      bool
		wantFailure    bool
		wantFragment   string
	}{
		{name: "readable", wantFailure: false},
		{name: "vanished between readdir and open", readError: os.ErrNotExist, wantFailure: false},
		{name: "kernel ESRCH", readError: syscall.ESRCH, wantFailure: false},
		{name: "permission denied", readError: syscall.EACCES, wantFailure: true, wantFragment: "permission denied"},
		{name: "I/O error", readError: syscall.EIO, wantFailure: true, wantFragment: "input/output"},
		{name: "malformed live stat", malformed: true, wantFailure: true, wantFragment: "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := snapshotFixtureRoot(t, 4242, 5252)
			read := func(path string) ([]byte, error) {
				if path == filepath.Join(root, "5252", "stat") {
					if tc.readError != nil {
						return nil, tc.readError
					}
					if tc.malformed {
						return []byte("5252 (broken) S"), nil
					}
				}
				return os.ReadFile(path)
			}
			table, err := snapshotFromProcFSWithReader(context.Background(), root, read)
			if tc.wantFailure {
				if err == nil || table != nil || !strings.Contains(err.Error(), tc.wantFragment) {
					t.Fatalf("incomplete procfs observation gave table=%v err=%v", table, err)
				}
				return
			}
			if err != nil || len(table) != 1 && tc.readError != nil || len(table) != 2 && tc.readError == nil {
				t.Fatalf("valid snapshot table=%v err=%v", table, err)
			}
			if table[4242].PID != 4242 {
				t.Fatalf("healthy process lost from table: %v", table)
			}
			_, observed := table[5252]
			if observed != (tc.readError == nil) {
				t.Fatalf("disappearing process incorrectly observed: %v", table)
			}
		})
	}
}

func TestSnapshotPIDContextDoesNotTurnMalformedStatIntoAbsence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc fast path")
	}
	root := snapshotFixtureRoot(t, 4242)
	// A malformed live process row has no valid process identity. Running ps
	// cannot fix that local observation by simply omitting the process.
	if err := os.WriteFile(filepath.Join(root, "4242", "stat"), []byte("4242 (truncated) S"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := procRootOverride.Swap(&root)
	t.Cleanup(func() { procRootOverride.Store(before) })
	psRoot := t.TempDir()
	psCalled := filepath.Join(psRoot, "ps-called")
	script := "#!/bin/sh\nprintf called > " + psCalled + "\nprintf '4242 1 4242 4242 Ss Thu Nov 12 16:10:14 2026 fake-sh\\n'\n"
	if err := os.WriteFile(filepath.Join(psRoot, "ps"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", psRoot+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, exists, err := SnapshotPIDContext(t.Context(), 4242)
	if err == nil || exists || got.PID != 0 || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed PID row reported present or absent: %v %v %v", got, exists, err)
	}
	table, err := SnapshotContext(t.Context())
	if err == nil || table != nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed global snapshot falsely certified process absence: %v %v", table, err)
	}
	if _, err := os.Stat(psCalled); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("authoritative procfs error silently fell back to ps: %v", err)
	}
}

func TestSnapshotPIDContextDisappearedProcessIsAbsent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc fast path")
	}
	root := snapshotFixtureRoot(t, 4242)
	before := procRootOverride.Swap(&root)
	t.Cleanup(func() { procRootOverride.Store(before) })
	_, found, err := SnapshotPIDContext(t.Context(), 5252)
	if err != nil || found {
		t.Fatalf("missing process was not recognized: found=%t err=%v", found, err)
	}
}
