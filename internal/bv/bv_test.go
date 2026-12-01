package bv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	hermeticBVRootOnce sync.Once
	hermeticBVRootDir  string
)

func TestMain(m *testing.M) {
	// Under `go test -race`, LLVM TSAN defaults to atexit_sleep_ms=1000, causing
	// every re-exec'd helper subprocess to sleep 1s inside os.Exit. Disable only
	// the artificial teardown sleep while keeping full race detection intact.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms=") {
		if gorace == "" {
			_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
		} else {
			_ = os.Setenv("GORACE", gorace+" atexit_sleep_ms=0")
		}
	}
	if os.Getenv("NTM_TEST_FOREIGN_TRACKER_HELPER") != "" {
		os.Exit(runForeignTrackerOverrideHelper())
	}
	cleanupStubs, err := initSharedBRTestStubs()
	if err != nil {
		fmt.Fprintf(os.Stderr, "init shared br test stubs: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanupStubs()
	if hermeticBVRootDir != "" {
		_ = os.RemoveAll(hermeticBVRootDir)
	}
	os.Exit(code)
}

// testCache caches expensive bv command results to avoid repeated calls.
// Each bv command (insights, priority, plan, recipes) takes ~9-10 seconds,
// and many tests use the same data. Without caching, the full test suite
// times out because 10+ tests calling GetInsights adds up to 90+ seconds.
var testCache struct {
	once     sync.Once
	root     string
	insights *InsightsResponse
	priority *PriorityResponse
	plan     *PlanResponse
	recipes  *RecipesResponse
	err      error
}

// getCachedInsights returns cached insights or fetches them once.
// This dramatically speeds up tests that depend on GetInsights.
func getCachedInsights(t *testing.T) (*InsightsResponse, string) {
	t.Helper()
	testCache.once.Do(func() {
		testCache.root = getProjectRoot()
		if testCache.root == "" {
			return
		}
		testCache.insights, testCache.err = GetInsights(testCache.root)
		if testCache.err != nil {
			return
		}
		// Pre-fetch other commonly used data in parallel
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			testCache.priority, _ = GetPriority(testCache.root)
		}()
		go func() {
			defer wg.Done()
			testCache.plan, _ = GetPlan(testCache.root)
		}()
		go func() {
			defer wg.Done()
			testCache.recipes, _ = GetRecipes(testCache.root)
		}()
		wg.Wait()
	})

	if testCache.err != nil {
		// Skip tests when bv times out - this is expected for large projects
		// where bv -robot-insights may take longer than the default timeout
		if strings.Contains(testCache.err.Error(), "timed out") {
			t.Skipf("bv timed out (expected for large projects): %v", testCache.err)
		}
		t.Fatalf("getCachedInsights: %v", testCache.err)
	}
	return testCache.insights, testCache.root
}

func getCachedPriority(t *testing.T) (*PriorityResponse, string) {
	t.Helper()
	getCachedInsights(t) // ensures cache is populated
	if testCache.priority == nil {
		t.Skip("priority data not available")
	}
	return testCache.priority, testCache.root
}

func getCachedPlan(t *testing.T) (*PlanResponse, string) {
	t.Helper()
	getCachedInsights(t) // ensures cache is populated
	if testCache.plan == nil {
		t.Skip("plan data not available")
	}
	return testCache.plan, testCache.root
}

func getCachedRecipes(t *testing.T) (*RecipesResponse, string) {
	t.Helper()
	getCachedInsights(t) // ensures cache is populated
	if testCache.recipes == nil {
		t.Skip("recipes data not available")
	}
	return testCache.recipes, testCache.root
}

// getProjectRoot returns a hermetic git + .beads fixture directory so bv tests
// never race against live edits in the parent repository checkout.
func getProjectRoot() string {
	hermeticBVRootOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ntm-bv-hermetic-*")
		if err != nil {
			return
		}
		beadsDir := filepath.Join(dir, ".beads")
		if err := os.MkdirAll(beadsDir, 0o755); err != nil {
			_ = os.RemoveAll(dir)
			return
		}
		issues := strings.Join([]string{
			`{"id":"bd-epic-1","title":"Hermetic Epic","description":"Root epic","status":"open","priority":1,"issue_type":"epic","labels":["core"],"created_at":"2026-05-01T00:00:00Z","updated_at":"2026-05-01T00:00:00Z"}`,
			`{"id":"bd-task-1","title":"Foundation Task","description":"Unblocks downstream","status":"open","priority":1,"issue_type":"task","labels":["core","backend"],"created_at":"2026-05-01T00:01:00Z","updated_at":"2026-05-01T00:01:00Z"}`,
			`{"id":"bd-task-2","title":"Dependent Task","description":"Blocked on foundation","status":"open","priority":2,"issue_type":"task","labels":["frontend"],"dependencies":[{"issue_id":"bd-task-2","depends_on_id":"bd-task-1","type":"blocks","created_at":"2026-05-01T00:02:00Z"}],"created_at":"2026-05-01T00:02:00Z","updated_at":"2026-05-01T00:02:00Z"}`,
			`{"id":"bd-done-1","title":"Completed Task","description":"Already closed","status":"closed","priority":2,"issue_type":"bug","closed_at":"2026-05-01T01:00:00Z","created_at":"2026-05-01T00:00:00Z","updated_at":"2026-05-01T01:00:00Z"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(beadsDir, "issues.jsonl"), []byte(issues), 0o644); err != nil {
			_ = os.RemoveAll(dir)
			return
		}
		runGit := func(args ...string) bool {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			return cmd.Run() == nil
		}
		if runGit("init", "-q", "-b", "main") {
			_ = runGit("add", ".beads/issues.jsonl")
			_ = runGit("-c", "user.email=test@example.com", "-c", "user.name=Test", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "seed hermetic beads")
			_ = runGit("update-ref", "refs/remotes/origin/main", "HEAD")
		}
		hermeticBVRootDir = dir
	})
	return hermeticBVRootDir
}

func TestIsInstalled(t *testing.T) {
	t.Parallel()
	// This test verifies the function works - actual result depends on environment
	result := IsInstalled()
	t.Logf("bv installed: %v", result)
}

func TestDriftStatusString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status DriftStatus
		want   string
	}{
		{DriftOK, "OK"},
		{DriftCritical, "critical"},
		{DriftWarning, "warning"},
		{DriftNoBaseline, "no baseline"},
		{DriftStatus(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			got := tt.status.String()
			if got != tt.want {
				t.Errorf("DriftStatus(%d).String() = %q, want %q", tt.status, got, tt.want)
			}
		})
	}
}

func TestHealthSummaryAndDriftStatusJSON(t *testing.T) {
	t.Parallel()
	summary := HealthSummary{
		DriftStatus:     DriftWarning,
		DriftMessage:    "minor drift",
		TopBottleneck:   "bd-123",
		BottleneckCount: 3,
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(HealthSummary): %v", err)
	}
	s := string(raw)
	for _, want := range []string{`"drift_status":"warning"`, `"drift_message":"minor drift"`, `"top_bottleneck":"bd-123"`, `"bottleneck_count":3`} {
		if !strings.Contains(s, want) {
			t.Errorf("HealthSummary JSON = %s, want %s", s, want)
		}
	}
	for _, bad := range []string{`"DriftStatus"`, `"DriftMessage"`, `"TopBottleneck"`, `"BottleneckCount"`} {
		if strings.Contains(s, bad) {
			t.Errorf("HealthSummary JSON leaked PascalCase key %s: %s", bad, s)
		}
	}
	var decoded HealthSummary
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(HealthSummary): %v", err)
	}
	if decoded != summary {
		t.Fatalf("round-tripped HealthSummary = %+v, want %+v", decoded, summary)
	}
	// Legacy integer DriftStatus and "unknown" label must still unmarshal cleanly.
	var legacy DriftStatus
	if err := json.Unmarshal([]byte("1"), &legacy); err != nil || legacy != DriftCritical {
		t.Fatalf("Unmarshal(1) = (%v, %v), want (DriftCritical, nil)", legacy, err)
	}
	var unk DriftStatus
	if err := json.Unmarshal([]byte(`"unknown"`), &unk); err != nil || unk.String() != "unknown" {
		t.Fatalf("Unmarshal(\"unknown\") = (%v, %v), want (unknown, nil)", unk, err)
	}
	nullStatus := DriftWarning
	if err := json.Unmarshal([]byte("null"), &nullStatus); err != nil || nullStatus != DriftWarning {
		t.Fatalf("Unmarshal(null) = (%v, %v), want (DriftWarning unchanged, nil)", nullStatus, err)
	}
}

func TestCheckDrift(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	root := getProjectRoot()
	if root == "" {
		t.Skip("Project root not found (no .beads)")
	}

	result := CheckDrift(root)

	// Handle case where flag is not supported by installed version
	if strings.Contains(result.Message, "flag provided but not defined") {
		t.Skipf("bv does not support -check-drift: %s", result.Message)
	}

	t.Logf("Drift status: %s, message: %s", result.Status, result.Message)

	// Status should be one of the defined values
	switch result.Status {
	case DriftOK, DriftCritical, DriftWarning, DriftNoBaseline:
		// Valid status
	default:
		t.Errorf("Unexpected drift status: %d", result.Status)
	}
}

func TestGetInsights(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	insights, root := getCachedInsights(t)
	if root == "" {
		t.Skip("Project root not found")
	}

	t.Logf("Got %d bottlenecks", len(insights.Bottlenecks))

	// Verify structure
	for _, b := range insights.Bottlenecks {
		if b.ID == "" {
			t.Error("Bottleneck has empty ID")
		}
	}
}

func TestGetPriority(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	priority, _ := getCachedPriority(t)

	t.Logf("Got %d recommendations", len(priority.Recommendations))

	// Verify structure
	for _, r := range priority.Recommendations {
		if r.IssueID == "" {
			t.Error("Recommendation has empty IssueID")
		}
		if r.Confidence < 0 || r.Confidence > 1 {
			t.Errorf("Invalid confidence: %f", r.Confidence)
		}
	}
}

func TestGetPlan(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	plan, _ := getCachedPlan(t)

	t.Logf("Got %d tracks", len(plan.Plan.Tracks))

	// Verify structure
	for _, track := range plan.Plan.Tracks {
		if track.TrackID == "" {
			t.Error("Track has empty TrackID")
		}
		if len(track.Items) == 0 {
			t.Errorf("Track %s has no items", track.TrackID)
		}
	}
}

func TestGetRecipes(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	recipes, _ := getCachedRecipes(t)

	t.Logf("Got %d recipes", len(recipes.Recipes))

	// Should have at least the builtin recipes
	if len(recipes.Recipes) == 0 {
		t.Error("Expected at least one recipe")
	}

	// Verify structure
	for _, r := range recipes.Recipes {
		if r.Name == "" {
			t.Error("Recipe has empty name")
		}
		if r.Source == "" {
			t.Error("Recipe has empty source")
		}
	}
}

func TestGetTopBottlenecks(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	_, root := getCachedInsights(t)
	bottlenecks, err := GetTopBottlenecks(root, 3)
	if err != nil {
		t.Fatalf("GetTopBottlenecks: %v", err)
	}

	if len(bottlenecks) > 3 {
		t.Errorf("Expected at most 3 bottlenecks, got %d", len(bottlenecks))
	}

	t.Logf("Top bottlenecks: %v", bottlenecks)
}

func TestGetNextActions(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	_, root := getCachedPriority(t)
	actions, err := GetNextActions(root, 5)
	if err != nil {
		t.Fatalf("GetNextActions: %v", err)
	}

	if len(actions) > 5 {
		t.Errorf("Expected at most 5 actions, got %d", len(actions))
	}

	t.Logf("Next actions: %d items", len(actions))
}

func TestBVAccessorRejectsNegativeLimit(t *testing.T) {
	t.Parallel()
	if _, err := GetTopBottlenecks("", -1); err == nil {
		t.Fatal("GetTopBottlenecks(-1) returned no error")
	}
	if _, err := GetNextActions("", -1); err == nil {
		t.Fatal("GetNextActions(-1) returned no error")
	}
}

func TestGetHealthSummary(t *testing.T) {
	t.Parallel()
	if !IsInstalled() {
		t.Skip("bv not installed")
	}

	insights, root := getCachedInsights(t)

	// Build health summary using cached data to avoid redundant bv calls
	// Note: drift check still runs but is fast compared to insights
	drift := CheckDrift(root)

	bottleneckCount := len(insights.Bottlenecks)
	var topBottleneck string
	if bottleneckCount > 0 {
		topBottleneck = insights.Bottlenecks[0].ID
	}

	t.Logf("Health: drift=%s, bottlenecks=%d, top=%s",
		drift.Status, bottleneckCount, topBottleneck)
}

func TestNotInstalled(t *testing.T) {
	t.Parallel()
	// Test error behavior when bv is not in PATH
	// We can't easily test this without modifying PATH, so just verify the error exists
	if ErrNotInstalled == nil {
		t.Error("ErrNotInstalled should not be nil")
	}
	if ErrNoBaseline == nil {
		t.Error("ErrNoBaseline should not be nil")
	}
}

func TestGetGraphPosition(t *testing.T) {
	setGraphPositionInsights(t, &InsightsResponse{
		Bottlenecks: []NodeScore{{ID: "issue-1", Value: 0.9}},
		Keystones:   []NodeScore{{ID: "issue-1", Value: 0.8}},
		Hubs:        []NodeScore{{ID: "issue-1", Value: 0.7}},
		Authorities: []NodeScore{{ID: "issue-1", Value: 0.6}},
	}, nil)

	pos, err := GetGraphPosition("ignored", "issue-1")
	if err != nil {
		t.Fatalf("GetGraphPosition() error = %v", err)
	}
	if !pos.IsBottleneck || !pos.IsKeystone || !pos.IsHub || !pos.IsAuthority {
		t.Fatalf("GetGraphPosition() roles = %+v, want all roles", pos)
	}
	if pos.BottleneckScore != 0.9 || pos.KeystoneScore != 0.8 || pos.HubScore != 0.7 || pos.AuthorityScore != 0.6 {
		t.Fatalf("GetGraphPosition() scores = %+v", pos)
	}
}

func TestGetGraphPositionNonExistent(t *testing.T) {
	setGraphPositionInsights(t, &InsightsResponse{Bottlenecks: []NodeScore{{ID: "other", Value: 1}}}, nil)

	pos, err := GetGraphPosition("ignored", "nonexistent-issue-xyz")
	if err != nil {
		t.Fatalf("GetGraphPosition() error = %v", err)
	}

	if pos.IsBottleneck || pos.IsKeystone || pos.IsHub || pos.IsAuthority {
		t.Error("Expected nonexistent issue to have no graph roles")
	}

	if pos.Summary != "regular node" {
		t.Errorf("Summary = %q, want 'regular node'", pos.Summary)
	}
}

func TestGetGraphPositionsBatch(t *testing.T) {
	setGraphPositionInsights(t, &InsightsResponse{
		Bottlenecks: []NodeScore{{ID: "bottleneck", Value: 0.9}},
		Authorities: []NodeScore{{ID: "authority", Value: 0.4}},
	}, nil)

	positions, err := GetGraphPositionsBatch("ignored", []string{"bottleneck", "authority", "regular"})
	if err != nil {
		t.Fatalf("GetGraphPositionsBatch() error = %v", err)
	}
	if len(positions) != 3 || !positions["bottleneck"].IsBottleneck || positions["authority"].AuthorityScore != 0.4 || positions["regular"].Summary != "regular node" {
		t.Fatalf("GetGraphPositionsBatch() = %+v", positions)
	}

	setGraphPositionInsights(t, nil, errors.New("insights unavailable"))
	if _, err := GetGraphPositionsBatch("ignored", []string{"bottleneck"}); err == nil || !strings.Contains(err.Error(), "insights unavailable") {
		t.Fatalf("GetGraphPositionsBatch() error = %v, want propagated error", err)
	}
}

func setGraphPositionInsights(t *testing.T, insights *InsightsResponse, err error) {
	t.Helper()
	previous := graphPositionInsights
	graphPositionInsights = func(string) (*InsightsResponse, error) { return insights, err }
	t.Cleanup(func() { graphPositionInsights = previous })
}

func TestGeneratePositionSummary(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		pos      *GraphPosition
		contains []string
	}{
		{
			name:     "regular node",
			pos:      &GraphPosition{},
			contains: []string{"regular node"},
		},
		{
			name:     "bottleneck only",
			pos:      &GraphPosition{IsBottleneck: true},
			contains: []string{"bottleneck"},
		},
		{
			name:     "keystone only",
			pos:      &GraphPosition{IsKeystone: true},
			contains: []string{"keystone"},
		},
		{
			name:     "hub only",
			pos:      &GraphPosition{IsHub: true},
			contains: []string{"hub"},
		},
		{
			name:     "authority only",
			pos:      &GraphPosition{IsAuthority: true},
			contains: []string{"authority"},
		},
		{
			name:     "multiple roles",
			pos:      &GraphPosition{IsBottleneck: true, IsKeystone: true},
			contains: []string{"bottleneck", "keystone"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary := generatePositionSummary(tt.pos)
			for _, want := range tt.contains {
				if !containsSubstring(summary, want) {
					t.Errorf("Summary %q should contain %q", summary, want)
				}
			}
		})
	}
}

func containsSubstring(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsStr(s, substr))
}

func containsStr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func TestIsNoBeadsDBError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		stderr string
		want   bool
	}{
		{"no beads database found", "Error: no beads database found in current directory", true},
		{"use br --no-db", "Use 'br --no-db' to run without a database", true},
		{"uppercase variant", "NO BEADS DATABASE FOUND", true},
		{"mixed case", "No Beads Database Found", true},
		{"unrelated error", "connection timeout", false},
		{"empty string", "", false},
		{"partial match", "no beads", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isNoBeadsDBError(tc.stderr); got != tc.want {
				t.Errorf("isNoBeadsDBError(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestContainsString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		list  []string
		value string
		want  bool
	}{
		{"found in list", []string{"a", "b", "c"}, "b", true},
		{"not found", []string{"a", "b", "c"}, "d", false},
		{"empty list", []string{}, "a", false},
		{"nil list", nil, "a", false},
		{"empty value in list", []string{"", "a"}, "", true},
		{"single element match", []string{"x"}, "x", true},
		{"single element no match", []string{"x"}, "y", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := containsString(tc.list, tc.value); got != tc.want {
				t.Errorf("containsString(%v, %q) = %v, want %v", tc.list, tc.value, got, tc.want)
			}
		})
	}
}

// TestHasLocalBeadsDB verifies the recovery-list gating predicate. When the
// directory has no local .beads/ directory, recovery list reads must short-
// circuit empty rather than letting br walk up into a parent repo (#130).
func TestHasLocalBeadsDB(t *testing.T) {
	t.Parallel()
	t.Run("missing_beads_dir_returns_false", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if got := HasLocalBeadsDB(dir); got != false {
			t.Errorf("HasLocalBeadsDB(%q) = true, want false (no .beads/)", dir)
		}
	})

	t.Run("present_beads_dir_returns_true", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
			t.Fatalf("MkdirAll(.beads) failed: %v", err)
		}
		if got := HasLocalBeadsDB(dir); got != true {
			t.Errorf("HasLocalBeadsDB(%q) = false, want true", dir)
		}
	})

	t.Run("beads_is_a_file_returns_false", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".beads"), []byte("not a dir"), 0o600); err != nil {
			t.Fatalf("WriteFile(.beads) failed: %v", err)
		}
		if got := HasLocalBeadsDB(dir); got != false {
			t.Errorf("HasLocalBeadsDB(%q) = true, want false (.beads is a regular file)", dir)
		}
	})

	t.Run("child_without_local_db_does_not_inherit_parent", func(t *testing.T) {
		t.Parallel()
		// Reproduces #130's repro shape: parent has a .beads/ directory, child
		// does not. The child must report no local DB even though the parent has one.
		parent := t.TempDir()
		if err := os.MkdirAll(filepath.Join(parent, ".beads"), 0o755); err != nil {
			t.Fatalf("MkdirAll(parent/.beads) failed: %v", err)
		}
		child := filepath.Join(parent, "child")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatalf("MkdirAll(child) failed: %v", err)
		}
		if got := HasLocalBeadsDB(child); got != false {
			t.Errorf("HasLocalBeadsDB(%q) = true, want false (child has no .beads/, must not inherit parent's)", child)
		}
	})
}

// TestHasLocalBeadsDBChildDoesNotInheritParent is a focused regression on
// the recovery-gating predicate: a child directory of a beads-rooted parent
// must report no local DB so trust-sensitive callers refuse to surface the
// parent's rows (#130). The generic GetInProgressList / GetRecentlyCompleted
// / GetBlocked helpers intentionally preserve br's walk-up behavior for
// non-recovery callers — recovery enforcement happens at the call site
// (cli/spawn.go::loadRecoveryBeads), not in these helpers.
func TestHasLocalBeadsDBChildDoesNotInheritParent(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, ".beads"), 0o755); err != nil {
		t.Fatalf("MkdirAll(parent/.beads) failed: %v", err)
	}
	child := filepath.Join(parent, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatalf("MkdirAll(child) failed: %v", err)
	}

	if HasLocalBeadsDB(child) {
		t.Errorf("HasLocalBeadsDB(%q) = true, want false (child has no .beads/, must not inherit parent's for recovery callers)", child)
	}
	if !HasLocalBeadsDB(parent) {
		t.Errorf("HasLocalBeadsDB(%q) = false, want true (parent has .beads/)", parent)
	}
}

func TestIsNotInitialized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		msg  string
		want bool
	}{
		{"br list --json: exit status 1: no .beads directory found", true},
		{"beads workspace not initialized", true},
		{"br list: {\"error\":{\"code\":\"NOT_INITIALIZED\",\"message\":\"...\"}}", true},
		{"No beads database found in this project", true},
		{"exit status 1: run 'br init' to create a workspace", true},
		// bv's stderr, verbatim, where no .beads directory exists.
		{"bv --robot-insights: exit status 1: Error loading beads: failed to read beads directory: open /p/.beads: no such file or directory\nMake sure you are in a project initialized with 'br init'.", true},
		// bv's stderr, verbatim, for an unreadable .beads: a fault, not an
		// empty project, despite the same trailing br init hint.
		{"bv --robot-insights: exit status 1: Error loading beads: failed to inspect redirect file /p/.beads/redirect: stat /p/.beads/redirect: permission denied\nMake sure you are in a project initialized with 'br init'.", false},
		{"br list --json: exit status 1: database disk image is malformed", false},
		{"exec: \"br\": executable file not found in $PATH", false},
		{"", false},
	}
	for _, tt := range tests {
		var err error
		if tt.msg != "" {
			err = errors.New(tt.msg)
		}
		if got := IsNotInitialized(err); got != tt.want {
			t.Errorf("IsNotInitialized(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}
