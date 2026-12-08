package bv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

// symlinkedBeadsProject returns a project directory and a symlinked alias of
// it, the shape of /dp/ntm -> ~/projects/ntm or a macOS /tmp or /var path.
func symlinkedBeadsProject(t *testing.T) (real, alias string) {
	t.Helper()
	root := t.TempDir()
	real = filepath.Join(root, "real-project")
	alias = filepath.Join(root, "project-alias")
	if err := os.MkdirAll(filepath.Join(real, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	return resolved, alias
}

// bd-rh66u: assignment policy registered under a symlinked spelling of the
// project must govern the planner, which resolves the project through
// symlinks before looking its policy up.
//
// No-Claim: green proves the registry key is shared by symlinked and
// resolved spellings on this filesystem. It does not prove every caller passes
// the authoritative project, nor anything about case-insensitive aliases.
func TestProjectPolicyRegisteredThroughSymlinkReachesPlanner(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for a bound work source")
	}
	real, alias := symlinkedBeadsProject(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", real}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "test@test.com")
	git("config", "user.name", "Test")
	data := `{"id":"core","status":"open","issue_type":"task"}` + "\n" +
		`{"id":"lms","status":"open","issue_type":"task","labels":["program:lms"]}` + "\n"
	if err := os.WriteFile(filepath.Join(real, ".beads", "issues.jsonl"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".beads/issues.jsonl")
	git("commit", "-q", "-m", "tracker")

	if err := ConfigureProjectWorkSourcePolicy(alias, worksource.ProjectPolicy{ProgramLabels: []string{"program:lms"}}); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureProjectOperatorGatedLabels(alias, []string{"needs-approval"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ConfigureProjectWorkSourcePolicy(alias, worksource.ProjectPolicy{})
		_ = ConfigureProjectOperatorGatedLabels(alias, nil)
	})

	collect := func(context.Context, string, int) ([]TriageRecommendation, error) {
		return []TriageRecommendation{{ID: "core"}, {ID: "lms"}}, nil
	}
	got, err := actionableWithWorkSource(context.Background(), alias, 0, collect)
	if err != nil {
		t.Fatalf("planner through the symlinked project: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, recommendation := range got {
		ids = append(ids, recommendation.ID)
	}
	if strings.Join(ids, ",") != "lms" {
		t.Fatalf("planner returned %v; the program scope registered via %s was not applied to %s", ids, alias, real)
	}
	for _, spelling := range []string{alias, real} {
		if labels := WorkSourcePolicyForProject(spelling).ProgramLabels; len(labels) != 1 || labels[0] != "program:lms" {
			t.Fatalf("work-source policy via %s = %v, want [program:lms]", spelling, labels)
		}
		if !IsOperatorGatedLabelForProject(spelling, "needs-approval") {
			t.Fatalf("operator gate registered via the alias is not visible via %s", spelling)
		}
	}
}

// bd-n8ih2: one NTM process must not run two br subprocesses against one
// workspace at once, whichever spelling each caller used. Generic reads keep
// the caller's spelling and project-bound commands resolve symlinks, so the
// workspace gate has to be keyed by the resolved directory.
//
// No-Claim: green proves in-process serialization across spellings. It says
// nothing about other processes, which br's own --lock-timeout governs.
func TestWorkspaceGateSerializesSymlinkedAndResolvedSpellings(t *testing.T) {
	_, alias := symlinkedBeadsProject(t)
	work := t.TempDir()
	logPath := filepath.Join(work, "br.log")
	release := filepath.Join(work, "release")
	stub := filepath.Join(work, "br")
	script := "#!/bin/sh\n" +
		"case \"$*\" in *held*) tag=held ;; *) tag=read ;; esac\n" +
		"echo \"start $tag\" >> \"$BR_LOG\"\n" +
		"if [ \"$tag\" = held ]; then\n" +
		"  i=0; while [ ! -f \"$BR_RELEASE\" ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\n" +
		"fi\n" +
		"echo \"end $tag\" >> \"$BR_LOG\"\n" +
		"echo '{}'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), brCommandOverrideKey{}, brCommandOverride{
		binary: stub, env: []string{"BR_LOG=" + logPath, "BR_RELEASE=" + release},
	})
	readLog := func() []string {
		data, _ := os.ReadFile(logPath)
		return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(data)), " ", "_"))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(1)
	go func() { // ubs:ignore — the error is sent on errs and checked after wg.Wait
		defer wg.Done()
		// Project-bound: resolves the alias to the physical workspace.
		_, err := RunProjectBdContext(ctx, alias, "show", "held", "--json")
		errs <- err
	}()
	deadline := time.Now().Add(15 * time.Second)
	for len(readLog()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("project-bound br command never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	wg.Add(1)
	go func() { // ubs:ignore — the error is sent on errs and checked after wg.Wait
		defer wg.Done()
		// Generic read: keeps the caller's symlinked spelling.
		_, err := RunBdContext(ctx, alias, "show", "read", "--json")
		errs <- err
	}()
	time.Sleep(500 * time.Millisecond)
	overlapped := readLog()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("br command failed: %v", err)
		}
	}
	if strings.Join(overlapped, ",") != "start_held" {
		t.Fatalf("a read via %s started while a project-bound command held the same workspace: %v", alias, overlapped)
	}
	if got := strings.Join(readLog(), ","); got != "start_held,end_held,start_read,end_read" {
		t.Fatalf("br order = %s, want the read serialized after the held command", got)
	}
}
