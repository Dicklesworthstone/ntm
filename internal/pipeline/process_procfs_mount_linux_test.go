package pipeline

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// The scanner must distinguish an actually visible procfs mount from hidden
// entries still present in mountinfo after a bind mount or remount. A hidden
// mount's hidepid setting must not disable otherwise complete group census.
func TestCommandProcfsVisibilityUsesVisibleKernelMount(t *testing.T) {
	t.Parallel()
	const accessible = "92 91 0:30 / /proc rw,nosuid,nodev,noexec - proc proc rw\n"
	const hiddenRestricted = "91 42 0:30 / /proc rw,nosuid,nodev,noexec - proc proc rw,hidepid=2\n"
	const visibleRestricted = "92 91 0:30 / /proc rw,nosuid,nodev,noexec - proc proc rw,hidepid=2\n"
	for _, tc := range []struct {
		name          string
		mountinfo     string
		visibleID     uint64
		visibleErr    error
		wantSuccess   bool
		wantLookups   int
		wantFragment  string
	}{
		{name: "hidden restricted mount before visible", mountinfo: hiddenRestricted + accessible, visibleID: 92, wantSuccess: true, wantLookups: 1},
		{name: "hidden restricted mount after visible", mountinfo: accessible + hiddenRestricted, visibleID: 92, wantSuccess: true, wantLookups: 1},
		{name: "visible mount is restricted", mountinfo: hiddenRestricted + visibleRestricted, visibleID: 92, wantLookups: 1, wantFragment: "hidepid"},
		{name: "visible mount not among entries", mountinfo: hiddenRestricted + accessible, visibleID: 93, wantLookups: 1, wantFragment: "missing"},
		{name: "kernel mount ID unavailable", mountinfo: hiddenRestricted + accessible, visibleErr: errors.New("statx denied"), wantLookups: 1, wantFragment: "statx denied"},
		{name: "kernel reports zero mount ID", mountinfo: hiddenRestricted + accessible, visibleID: 0, wantLookups: 1, wantFragment: "mount identity"},
		{name: "duplicated visible entry", mountinfo: accessible + accessible, visibleID: 92, wantLookups: 1, wantFragment: "ambiguous overlapping"},
		{name: "selected mount is not procfs", mountinfo: hiddenRestricted + strings.Replace(accessible, "- proc proc", "- tmpfs tmpfs", 1), visibleID: 92, wantLookups: 1, wantFragment: "complete procfs"},
		{name: "selected subtree not complete", mountinfo: hiddenRestricted + strings.Replace(accessible, " / /proc ", " /2 /proc ", 1), visibleID: 92, wantLookups: 1, wantFragment: "complete procfs"},
		{name: "single mount needs no statx", mountinfo: accessible, wantSuccess: true, wantLookups: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			read := func(path string) ([]byte, error) {
				switch path {
				case "/proc/self/mountinfo":
					return []byte(tc.mountinfo), nil
				case "/proc/self/status":
					return []byte(fmt.Sprintf("Name:\tntm\nNSpid:\t%d\n", os.Getpid())), nil
				default:
					return nil, fmt.Errorf("unexpected read %s", path)
				}
			}
			id := func() (uint64, error) {
				calls++
				return tc.visibleID, tc.visibleErr
			}
			fingerprint, err := readCommandProcfsVisibilityWithMountID(read, id)
			if (err == nil) != tc.wantSuccess || calls != tc.wantLookups {
				t.Fatalf("visible=%d fingerprint=%q error=%v lookups=%d, want success=%t lookups=%d",
					tc.visibleID, fingerprint, err, calls, tc.wantSuccess, tc.wantLookups)
			}
			if tc.wantSuccess {
				if !strings.HasPrefix(fingerprint, "92\x00") {
					t.Fatalf("visible mount was not selected: %q", fingerprint)
				}
			} else if tc.wantFragment != "" && !strings.Contains(err.Error(), tc.wantFragment) {
				t.Fatalf("refusal lost its cause: %v", err)
			}
		})
	}
}

// The real mount ID is authoritative even when an extra hidden /proc entry
// exists in the supplied mountinfo. The ordinary single-mount path and
// namespace proof remain unchanged. This exercises the actual statx call.
func TestCommandProcfsVisibilityResolvesRealMountAcrossShadowedEntry(t *testing.T) {
	base, err := readCommandProcfsVisibility(os.ReadFile)
	if err != nil {
		t.Skipf("host procfs cannot establish an ordinary complete census: %v", err)
	}
	visibleID, err := commandVisibleProcfsMountID()
	if err != nil {
		t.Skipf("kernel does not expose STATX_MNT_ID: %v", err)
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	shadowID := visibleID + 1
	if shadowID == 0 {
		shadowID = 1
	}
	shadow := fmt.Sprintf("%d 1 0:30 / /proc rw,nosuid - proc proc rw,hidepid=2\n", shadowID)
	read := func(path string) ([]byte, error) {
		if path == "/proc/self/mountinfo" {
			return append(append([]byte(nil), mountinfo...), []byte(shadow)...), nil
		}
		return os.ReadFile(path)
	}
	got, err := readCommandProcfsVisibility(read)
	if err != nil || got != base {
		t.Fatalf("hidden mount changed the live procfs certificate: got=%q want=%q err=%v", got, base, err)
	}
}
