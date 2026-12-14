package bv

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestParseBeadStatusOutput_Object(t *testing.T) {
	t.Parallel()

	status, err := parseBeadStatusOutput(`{"id":"bd-123","status":"in_progress"}`)
	if err != nil {
		t.Fatalf("parseBeadStatusOutput returned error: %v", err)
	}
	if status != "in_progress" {
		t.Fatalf("status = %q, want %q", status, "in_progress")
	}
}

func TestParseBeadStatusOutput_Array(t *testing.T) {
	t.Parallel()

	status, err := parseBeadStatusOutput(`[{"id":"bd-123","status":"closed"}]`)
	if err != nil {
		t.Fatalf("parseBeadStatusOutput returned error: %v", err)
	}
	if status != "closed" {
		t.Fatalf("status = %q, want %q", status, "closed")
	}
}

func TestParseBeadStatusOutput_MissingStatus(t *testing.T) {
	t.Parallel()

	_, err := parseBeadStatusOutput(`{"id":"bd-123"}`)
	if err == nil {
		t.Fatal("expected error for missing status")
	}
}

func TestParseBeadStatusOutput_InvalidJSON(t *testing.T) {
	t.Parallel()

	_, err := parseBeadStatusOutput(`{`)
	if err == nil {
		t.Fatal("expected parse error")
	}
}

func TestAssignmentReadsUseSelectedTrackerWithMatchingIDs(t *testing.T) {
	requireRealBR(t)
	selected, ids := seedRealBRDirWithOpenBeads(t, 2)
	foreign, _ := seedRealBRDirWithOpenBeads(t, 2)
	// br rejects BEADS_DIR/BEADS_JSONL spelled through a symlink (macOS
	// /var -> /private/var) as "outside .beads"; name the ambient foreign
	// tracker by its resolved path so the overrides reach br intact.
	foreign = testutil.CanonicalPath(t, foreign)
	id, dependentID := ids[0], ids[1]
	runRealBR(t, selected, "update", id, "--title", "Selected work", "--status", "in_progress", "--add-label", "backend")
	runRealBR(t, selected, "dep", "add", dependentID, id)

	foreignBeads := filepath.Join(foreign, ".beads")
	foreignDB := realBRDatabasePath(t, foreign)
	for key, value := range map[string]string{
		"BEADS_DIR": foreignBeads, "BEADS_DB": foreignDB, "BD_DB": foreignDB, "BD_DATABASE": foreignDB,
		"BEADS_JSONL": filepath.Join(foreignBeads, "issues.jsonl"), "BEADS_CACHE_DIR": foreignBeads,
	} {
		t.Setenv(key, value)
	}
	ctx := t.Context()
	details, err := GetBeadAssignmentDetailsContext(ctx, selected, id)
	if err != nil || details.Title != "Selected work" || !reflect.DeepEqual(details.Labels, []string{"backend"}) {
		t.Fatalf("selected assignment details = %+v, err = %v", details, err)
	}
	status, err := GetBeadStatusContext(ctx, selected, id)
	if err != nil || status != "in_progress" {
		t.Fatalf("selected status = %q, err = %v", status, err)
	}
	dependents, err := GetBeadBlockingDependentsContext(ctx, selected, id)
	if err != nil || len(dependents) != 1 || dependents[0].ID != dependentID {
		t.Fatalf("selected dependents = %+v, err = %v", dependents, err)
	}
	if status, err := GetBeadStatusContext(ctx, "", id); err != nil || status != "open" {
		t.Fatalf("unscoped status = %q, err = %v", status, err)
	}
	child := filepath.Join(selected, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := GetBeadAssignmentDetailsContext(ctx, child, id); err == nil {
		t.Fatal("expected an error for an explicit project without a local tracker")
	}
}

func TestParseBeadAssignmentDetailsOutput(t *testing.T) {
	t.Parallel()

	details, err := parseBeadAssignmentDetailsOutput(`[{
		"id":"ntm-target",
		"title":"Exact assignment target",
		"description":"## Owned outputs\n- ` + "`docs/out.md`" + `\n",
		"status":"open",
		"priority":2,
		"assignee":"  ExactActor  ",
		"labels":["operator-gated","backend","backend"],
		"dependencies":[
			{"id":"ntm-open-b","status":"in_progress","dependency_type":"blocks"},
			{"id":"ntm-closed","status":"closed","dependency_type":"blocks"},
			{"id":"ntm-parent","status":"open","dependency_type":"parent-child"},
			{"id":"ntm-open-a","status":"open","dependency_type":"blocks"},
			{"id":"ntm-conditional","status":"open","dependency_type":"conditional-blocks"},
			{"id":"ntm-wait","status":"open","dependency_type":"waits-for"},
			{"id":"ntm-open-a","status":"open","dependency_type":"blocks"}
		]
	}]`)
	if err != nil {
		t.Fatalf("parseBeadAssignmentDetailsOutput: %v", err)
	}
	if details.ID != "ntm-target" || details.Title != "Exact assignment target" || details.Status != "open" || details.Priority != 2 || details.Assignee != "ExactActor" {
		t.Fatalf("details=%+v", details)
	}
	// ntm#336: reservation discovery reads paths from the description.
	if want := "## Owned outputs\n- `docs/out.md`\n"; details.Description != want {
		t.Fatalf("description=%q, want %q", details.Description, want)
	}
	if want := []string{"ntm-conditional", "ntm-open-a", "ntm-open-b", "ntm-wait"}; !reflect.DeepEqual(details.BlockedBy, want) {
		t.Fatalf("blocked_by=%v, want %v", details.BlockedBy, want)
	}
	if want := []string{"backend", "operator-gated"}; !reflect.DeepEqual(details.Labels, want) {
		t.Fatalf("labels=%v, want %v", details.Labels, want)
	}
	wantDependencies := []BeadDependencyState{
		{ID: "ntm-closed", Status: "closed"},
		{ID: "ntm-conditional", Status: "open"},
		{ID: "ntm-open-a", Status: "open"},
		{ID: "ntm-open-b", Status: "in_progress"},
		{ID: "ntm-wait", Status: "open"},
	}
	if !reflect.DeepEqual(details.BlockingDependencies, wantDependencies) {
		t.Fatalf("blocking dependency snapshot=%+v, want %+v", details.BlockingDependencies, wantDependencies)
	}
}

// TestParseBeadAssignmentDetailsOutputOpenChildren pins ntm#414: `br show`
// lists a parent's children under dependents with dependency_type
// parent-child, and only the ones not yet closed hold the parent's work.
func TestParseBeadAssignmentDetailsOutputOpenChildren(t *testing.T) {
	t.Parallel()

	details, err := parseBeadAssignmentDetailsOutput(`[{
		"id":"ntm-parent",
		"title":"Track B",
		"issue_type":"task",
		"status":"open",
		"dependents":[
			{"id":"ntm-parent.3","title":"Slice 3","status":"in_progress","dependency_type":"parent-child"},
			{"id":"ntm-parent.1","title":"Slice 1","status":"open","dependency_type":"parent-child"},
			{"id":"ntm-parent.2","title":"Slice 2","status":"closed","dependency_type":"parent-child"},
			{"id":"ntm-parent.4","title":"Slice 4","status":"tombstone","dependency_type":"parent-child"},
			{"id":"ntm-follow-up","title":"Waits on Track B","status":"open","dependency_type":"blocks"}
		]
	}]`)
	if err != nil {
		t.Fatalf("parse parent: %v", err)
	}
	if want := []string{"ntm-parent.1", "ntm-parent.3"}; !reflect.DeepEqual(details.OpenChildren, want) {
		t.Fatalf("open children = %v, want %v", details.OpenChildren, want)
	}

	leaf, err := parseBeadAssignmentDetailsOutput(`[{"id":"ntm-leaf","title":"Leaf","issue_type":"task","status":"open",
		"dependents":[{"id":"ntm-parent.2","status":"closed","dependency_type":"parent-child"}]}]`)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	if len(leaf.OpenChildren) != 0 {
		t.Fatalf("parent with only closed children reported open children %v", leaf.OpenChildren)
	}
}

func TestParseBeadAssignmentDetailsOutputReadyGates(t *testing.T) {
	t.Parallel()

	details, err := parseBeadAssignmentDetailsOutput(`[{
		"id":"ntm-wisp-ready-gates",
		"title":"Not actually ready",
		"status":"open",
		"defer_until":"2099-01-01T00:00:00Z",
		"pinned":true,
		"ephemeral":true,
		"is_template":true
	}]`)
	if err != nil {
		t.Fatalf("parse ready gates: %v", err)
	}
	if details.DeferUntil == nil || details.DeferUntil.Year() != 2099 || !details.Pinned || !details.Ephemeral || !details.Template || !details.Wisp {
		t.Fatalf("ready gates=%+v", details)
	}
}

func TestParseBeadAssignmentDetailsOutputRejectsAmbiguousOrMalformedRows(t *testing.T) {
	t.Parallel()

	for name, input := range map[string]string{
		"empty array":           `[]`,
		"multiple rows":         `[{"id":"a","status":"open"},{"id":"b","status":"open"}]`,
		"missing id":            `{"status":"open"}`,
		"missing status":        `{"id":"a"}`,
		"missing dependency id": `{"id":"a","status":"open","dependencies":[{"status":"open","dependency_type":"blocks"}]}`,
		"invalid defer time":    `{"id":"a","status":"open","defer_until":"tomorrow-ish"}`,
		"invalid json":          `{`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseBeadAssignmentDetailsOutput(input); err == nil {
				t.Fatalf("parseBeadAssignmentDetailsOutput(%q) error=nil", input)
			}
		})
	}
}

func TestBeadTextReaderNarrowsLiveDetails(t *testing.T) {
	t.Parallel()

	var gotDir, gotBead string
	read := BeadTextReader(func(_ context.Context, dir, beadID string) (*BeadAssignmentDetails, error) {
		gotDir, gotBead = dir, beadID
		return &BeadAssignmentDetails{ID: beadID, Title: "Fix internal/a.go", Description: "## Owned outputs\n- internal/b.go\n"}, nil
	})
	title, description, err := read(t.Context(), "/project", "bd-1")
	if err != nil || title != "Fix internal/a.go" || description != "## Owned outputs\n- internal/b.go\n" || gotDir != "/project" || gotBead != "bd-1" {
		t.Fatalf("read = %q, %q, %v (dir %q bead %q)", title, description, err, gotDir, gotBead)
	}

	readErr := errors.New("br unavailable")
	for name, reader := range map[string]func(context.Context, string, string) (string, string, error){
		"read error": BeadTextReader(func(context.Context, string, string) (*BeadAssignmentDetails, error) { return nil, readErr }),
		"nil details": BeadTextReader(func(context.Context, string, string) (*BeadAssignmentDetails, error) {
			return nil, nil
		}),
		"no reader": BeadTextReader(nil),
	} {
		if _, _, err := reader(t.Context(), "/project", "bd-1"); err == nil {
			t.Fatalf("%s: err = nil, want a failed read", name)
		}
	}
}

func TestBlockingDependencyStatesRetainsTerminalDependencies(t *testing.T) {
	t.Parallel()

	states, err := blockingDependencyStates([]beadShowDependency{
		{ID: "ntm-open", Status: "open", DependencyType: "blocks"},
		{ID: "ntm-closed", Status: "closed", DependencyType: "conditional-blocks"},
		{ID: "ntm-tombstone", Status: "tombstone", DependencyType: "waits-for"},
		{ID: "ntm-progress", Status: "in_progress", DependencyType: "blocks"},
		{ID: "ntm-parent", Status: "open", DependencyType: "parent-child"},
		{ID: "ntm-closed", Status: "closed", DependencyType: "blocks"},
	})
	if err != nil {
		t.Fatalf("blockingDependencyStates: %v", err)
	}
	want := []BeadDependencyState{
		{ID: "ntm-closed", Status: "closed"},
		{ID: "ntm-open", Status: "open"},
		{ID: "ntm-progress", Status: "in_progress"},
		{ID: "ntm-tombstone", Status: "tombstone"},
	}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("dependency states=%+v, want %+v", states, want)
	}
}

func TestIsBlockingDependencyType(t *testing.T) {
	t.Parallel()
	for _, dependencyType := range []string{"blocks", "conditional-blocks", "waits-for", " BLOCKS "} {
		if !IsBlockingDependencyType(dependencyType) {
			t.Errorf("IsBlockingDependencyType(%q)=false, want true", dependencyType)
		}
	}
	for _, dependencyType := range []string{"", "parent-child", "relates-to", "external"} {
		if IsBlockingDependencyType(dependencyType) {
			t.Errorf("IsBlockingDependencyType(%q)=true, want false", dependencyType)
		}
	}
}

func TestBlockingDependentStatesIsUncappedAndSkipsExternalEndpoints(t *testing.T) {
	t.Parallel()
	rows := make([]beadShowDependency, 0, 106)
	for i := 0; i < 105; i++ {
		dependencyType := []string{"blocks", "conditional-blocks", "waits-for"}[i%3]
		rows = append(rows, beadShowDependency{
			ID: fmt.Sprintf("ntm-dependent-%03d", i), Title: fmt.Sprintf("Dependent %d", i),
			Status: "open", Priority: i % 5, DependencyType: dependencyType,
		})
	}
	rows = append(rows,
		beadShowDependency{ID: "external:other/repo:task", Status: "open", DependencyType: "blocks"},
		beadShowDependency{ID: "ntm-parent", Status: "open", DependencyType: "parent-child"},
	)
	states, err := blockingDependentStates(rows)
	if err != nil {
		t.Fatalf("blockingDependentStates: %v", err)
	}
	if len(states) != 105 {
		t.Fatalf("uncapped dependent count=%d, want 105", len(states))
	}
	if states[0].ID != "ntm-dependent-000" || states[104].ID != "ntm-dependent-104" || states[104].Priority != 4 {
		t.Fatalf("dependent boundary rows=%+v ... %+v", states[0], states[104])
	}
}

func TestBlockingDependencyStatesRejectsAmbiguousDependencies(t *testing.T) {
	t.Parallel()

	for name, dependencies := range map[string][]beadShowDependency{
		"missing id":     {{Status: "open", DependencyType: "blocks"}},
		"missing status": {{ID: "ntm-missing", DependencyType: "blocks"}},
		"conflicting duplicate": {
			{ID: "ntm-race", Status: "open", DependencyType: "blocks"},
			{ID: "ntm-race", Status: "closed", DependencyType: "blocks"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if states, err := blockingDependencyStates(dependencies); err == nil {
				t.Fatalf("blockingDependencyStates=%+v, want error", states)
			}
		})
	}
}

func TestParseBeadClaimOutput(t *testing.T) {
	t.Parallel()

	claim, err := parseBeadClaimOutput(`[{
		"id":"ntm-123",
		"title":"Atomic assignment",
		"status":"in_progress",
		"priority":1,
		"updated_at":"2026-07-11T12:00:00Z"
	}]`)
	if err != nil {
		t.Fatalf("parseBeadClaimOutput: %v", err)
	}
	if claim.ID != "ntm-123" || claim.Status != "in_progress" {
		t.Fatalf("claim=%+v", claim)
	}
	if claim.Title != "Atomic assignment" {
		t.Fatalf("claim title=%q", claim.Title)
	}
}

// Under a workflow capacity soft limit br wraps update --json rows as
// {"updated":[...],"warnings":[...]} (UpdateWithCapacityWarnings in br's
// update.rs); the claim succeeded and must not be reported as failed.
func TestParseBeadClaimOutputAcceptsCapacityWarningEnvelope(t *testing.T) {
	t.Parallel()

	claim, err := parseBeadClaimOutput(`{"updated":[{"id":"ntm-123","title":"Atomic assignment","status":"in_progress"}],"warnings":[{"kind":"in_progress_soft_limit","limit":3,"count":3}]}`)
	if err != nil || claim.ID != "ntm-123" || claim.Status != "in_progress" {
		t.Fatalf("parseBeadClaimOutput(envelope) = %+v, %v", claim, err)
	}
	if _, err := parseBeadClaimOutput(`{"updated":[{"id":"ntm-123","status":"open"}],"warnings":[]}`); err == nil {
		t.Fatal("an enveloped row that is not in_progress must still fail")
	}
	if _, err := parseBeadClaimOutput(`{"warnings":[]}`); err == nil {
		t.Fatal("an object without updated rows must fail")
	}
}

func TestParseBeadClaimOutputRejectsNonClaimedState(t *testing.T) {
	t.Parallel()

	if _, err := parseBeadClaimOutput(`[{"id":"ntm-123","status":"open"}]`); err == nil {
		t.Fatal("expected non-in_progress claim output to fail")
	}
	if _, err := parseBeadClaimOutput(`[]`); err == nil {
		t.Fatal("expected empty claim output to fail")
	}
}

func TestBeadClaimArgsUseAtomicPrimitive(t *testing.T) {
	t.Parallel()

	want := []string{"update", "ntm-123", "--claim", "--actor", "BlueLake/ntm-key", "--json"}
	if got := beadClaimArgs("ntm-123", "BlueLake/ntm-key"); !reflect.DeepEqual(got, want) {
		t.Fatalf("beadClaimArgs=%q, want %q", got, want)
	}
}

func TestOperatorGatedLabelsCanonicalVocabulary(t *testing.T) {
	t.Parallel()

	want := []string{
		"blocked-on-ivan",
		"blocked-on-operator",
		"business-input",
		"human-gated",
		"human-input",
		"needs-operator",
		"operator-action",
		"operator-gated",
	}
	got := OperatorGatedLabels()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OperatorGatedLabels()=%v, want %v", got, want)
	}
	for _, label := range want {
		if !IsOperatorGatedLabelInPolicy(label, nil) || !IsOperatorGatedLabelInPolicy("  "+strings.ToUpper(label)+"  ", nil) {
			t.Fatalf("canonical operator label %q was not recognized after normalization", label)
		}
	}
	for _, label := range []string{"", "backend", "operator", "blocked"} {
		if IsOperatorGatedLabelInPolicy(label, nil) {
			t.Fatalf("non-gated label %q was classified as operator gated", label)
		}
	}
	got[0] = "mutated"
	if fresh := OperatorGatedLabels(); !reflect.DeepEqual(fresh, want) {
		t.Fatalf("caller mutated canonical operator labels: %v", fresh)
	}
}

func TestProjectOperatorGatedLabelsRemainIsolatedUnderConcurrentAccess(t *testing.T) {
	t.Parallel()
	projects := []struct {
		dir   string
		gate  string
		other string
	}{
		{dir: t.TempDir(), gate: "project-alpha-approval", other: "project-beta-approval"},
		{dir: t.TempDir(), gate: "project-beta-approval", other: "project-alpha-approval"},
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(projects))
	for _, project := range projects {
		project := project
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ConfigureProjectOperatorGatedLabels(project.dir, []string{project.gate}); err != nil {
				errs <- err
				return
			}
			for i := 0; i < 1000; i++ {
				if !IsOperatorGatedLabelForProject(project.dir, project.gate) {
					errs <- fmt.Errorf("project %s lost its configured gate %s", project.dir, project.gate)
					return
				}
				if IsOperatorGatedLabelForProject(project.dir, project.other) {
					errs <- fmt.Errorf("project %s inherited unrelated gate %s", project.dir, project.other)
					return
				}
				if !IsOperatorGatedLabelForProject(project.dir, "operator-gated") {
					errs <- fmt.Errorf("project %s lost the built-in gate vocabulary", project.dir)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectOperatorGatedLabelsUseAuthoritativeRootAliases(t *testing.T) {
	originalGlobal := OperatorGatedLabels()
	ConfigureOperatorGatedLabels([]string{"global-only-gate"})
	t.Cleanup(func() { ConfigureOperatorGatedLabels(originalGlobal) })

	projectDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	nestedDir := filepath.Join(projectDir, "internal", "nested")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir nested project directory: %v", err)
	}
	if err := ConfigureProjectOperatorGatedLabels(projectDir, []string{"project-only-gate"}); err != nil {
		t.Fatalf("configure project gate: %v", err)
	}

	for _, alias := range []string{projectDir, nestedDir} {
		if !IsOperatorGatedLabelForProject(alias, "project-only-gate") {
			t.Fatalf("project gate missing through alias %q", alias)
		}
		if IsOperatorGatedLabelForProject(alias, "global-only-gate") {
			t.Fatalf("alias %q fell back to conflicting process-global policy", alias)
		}
	}

	t.Chdir(nestedDir)
	if !IsOperatorGatedLabelForProject("", "project-only-gate") {
		t.Fatal("project gate missing through empty cwd alias")
	}
	if IsOperatorGatedLabelForProject("", "global-only-gate") {
		t.Fatal("empty cwd alias fell back to conflicting process-global policy")
	}
}

func TestValidateBeadAssignmentAuthorizationAllowsExplicitStaleOwnershipState(t *testing.T) {
	t.Parallel()
	details := &BeadAssignmentDetails{ID: "ntm-stale", Status: "in_progress"}
	authorization := BeadAssignmentAuthorization{
		BeadID: "ntm-stale", AllowUnassignedInProgress: true,
	}
	if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, authorization, []string{"project-approval"}); err != nil {
		t.Fatalf("authorize unassigned in_progress stale work: %v", err)
	}

	withoutAllowance := authorization
	withoutAllowance.AllowUnassignedInProgress = false
	if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, withoutAllowance, nil); !errors.Is(err, ErrBeadAssignmentIneligible) {
		t.Fatalf("unapproved unassigned in_progress error=%v, want ineligible", err)
	}

	owned := *details
	owned.Assignee = "OtherActor"
	if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(&owned, authorization, nil); !errors.Is(err, ErrBeadAssignmentIneligible) {
		t.Fatalf("owned stale work error=%v, want ineligible", err)
	}

	gated := *details
	gated.Labels = []string{"project-approval"}
	if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(&gated, authorization, []string{"project-approval"}); !errors.Is(err, ErrBeadAssignmentIneligible) {
		t.Fatalf("gated stale work error=%v, want ineligible", err)
	}
}

// ntm#415: the live eligibility check every dispatch path runs before the
// claim refuses a pane whose agent type the bead's labels do not allow.
func TestValidateBeadAssignmentAuthorizationEnforcesLabelAgentTypes(t *testing.T) {
	t.Parallel()
	details := &BeadAssignmentDetails{ID: "ntm-routed", Status: "open", Labels: []string{"backend", "Fam:Claude"}}
	routing := assignmentstore.NewLabelAgentTypes(map[string][]string{"fam:claude": {"cc"}})
	authorization := BeadAssignmentAuthorization{BeadID: "ntm-routed", AllowUnassignedOpen: true, LabelAgentTypes: routing}

	for _, agentType := range []string{"cc", "claude"} {
		allowed := authorization
		allowed.AgentType = agentType
		if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, allowed, nil); err != nil {
			t.Fatalf("agent type %q refused: %v", agentType, err)
		}
	}

	for _, agentType := range []string{"cod", ""} {
		refused := authorization
		refused.AgentType = agentType
		err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, refused, nil)
		var eligibility *AssignmentEligibilityError
		if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibility) {
			t.Fatalf("agent type %q error=%v, want an eligibility refusal", agentType, err)
		}
		if !reflect.DeepEqual(eligibility.AgentTypeRequirement.Allowed, []agent.AgentType{agent.AgentTypeClaudeCode}) {
			t.Fatalf("agent type %q requirement=%+v", agentType, eligibility.AgentTypeRequirement)
		}
		if !strings.Contains(err.Error(), "label Fam:Claude requires agent type cc") {
			t.Fatalf("agent type %q error text %q does not name the rule", agentType, err.Error())
		}
	}

	ownership := authorization
	ownership.AgentType = "cod"
	ownership.LabelAgentTypes = nil
	if err := ValidateBeadAssignmentAuthorizationWithOperatorGatedLabels(details, ownership, nil); err != nil {
		t.Fatalf("a nil routing policy must not constrain the check: %v", err)
	}
}

// lightRealBRTestSem bounds concurrency of lightweight real-br tests so they
// do not saturate ext4 fsync/journal bandwidth while the heavier br doctor
// recovery tests run on the critical path. Always acquired and released at
// leaf test/subtest boundaries (never held across spawning t.Parallel subtests).
var lightRealBRTestSem = make(chan struct{}, 5)

func acquireLightRealBRSlot() func() {
	lightRealBRTestSem <- struct{}{}
	return func() { <-lightRealBRTestSem }
}

func TestReadAssignmentLineage(t *testing.T) {
	t.Parallel()
	shows := map[string]string{
		"child":  `{"id":"child","status":"open","dependencies":[{"id":"parent","dependency_type":"parent-child"},{"id":"done","status":"closed","dependency_type":"blocks"}]}`,
		"parent": `{"id":"parent","status":"blocked","dependencies":[{"id":"root","dependency_type":"parent-child"},{"id":"gate","status":"open","dependency_type":"blocks"}]}`,
		"root":   `{"id":"root","status":"open","dependencies":[{"id":"parent","dependency_type":"parent-child"},{"id":"gate","status":"open","dependency_type":"waits-for"},{"id":"a","status":"open","dependency_type":"conditional-blocks"}]}`,
	}
	seen := map[string]int{}
	got, err := readAssignmentLineage("child", func(id string) (string, error) {
		seen[id]++
		if seen[id] > 1 {
			t.Fatalf("revisited %q", id)
		}
		return shows[id], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "child" || !reflect.DeepEqual(got.BlockedBy, []string{"a", "gate", "parent"}) ||
		!reflect.DeepEqual(got.BlockingDependencies, []BeadDependencyState{{ID: "done", Status: "closed"}}) {
		t.Fatalf("wrong lineage or direct dependency state: %+v", got)
	}
	shows["parent"] = shows["root"]
	if _, err := readAssignmentLineage("child", func(id string) (string, error) { return shows[id], nil }); err == nil {
		t.Fatal("accepted mismatched parent response")
	}
}

func TestClaimBlockersTraverseParentGraph(t *testing.T) {
	t.Parallel()
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(filepath.Join(t.TempDir(), "graph.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE issues(id TEXT PRIMARY KEY, status TEXT, is_template INTEGER)`,
		`CREATE TABLE dependencies(issue_id TEXT, depends_on_id TEXT, type TEXT)`,
		`INSERT INTO issues VALUES ('child','open',0), ('p','blocked',0), ('root','open',0),
			('gate','open',0), ('done','closed',0), ('template','open',1)`,
		`INSERT INTO dependencies VALUES ('child','p','parent-child'), ('p','root','parent-child'),
			('root','p','parent-child'), ('p','gate','conditional-blocks'), ('root','gate','blocks'),
			('root','missing','waits-for'), ('root','done','blocks'), ('root','template','blocks')`,
	} {
		if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	got, err := loadUnresolvedAssignmentBlockers(t.Context(), tx, "child")
	if err != nil || !reflect.DeepEqual(got, []string{"gate", "missing", "p"}) {
		t.Fatalf("ancestor blockers = %v, err = %v", got, err)
	}
	if _, err := tx.ExecContext(t.Context(), `UPDATE issues SET status = 'open' WHERE id = 'p'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO issues VALUES ('missing','tombstone',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `UPDATE issues SET status = 'closed' WHERE id = 'gate'`); err != nil {
		t.Fatal(err)
	}
	if got, err := loadUnresolvedAssignmentBlockers(t.Context(), tx, "child"); err != nil || len(got) != 0 {
		t.Fatalf("cleared graph blockers = %v, err = %v", got, err)
	}
}

func TestClaimAndLiveDetailsInheritParentBlocker(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 2)
	child, parent := ids[0], ids[1]
	root := createRealBRBeadWithArgs(t, dir, "root", "--no-auto-import", "--no-auto-flush")
	gate := createRealBRBeadWithArgs(t, dir, "gate", "--no-auto-import", "--no-auto-flush")
	for _, edge := range [][3]string{{child, parent, "parent-child"}, {parent, root, "parent-child"}, {root, gate, "blocks"}} {
		runRealBR(t, dir, "dep", "add", edge[0], edge[1], "--type", edge[2], "--no-auto-import", "--no-auto-flush", "--json")
	}
	details, err := GetBeadAssignmentDetailsContext(t.Context(), dir, child)
	if err != nil || !reflect.DeepEqual(details.BlockedBy, []string{gate}) {
		t.Fatalf("live details = %+v, err = %v", details, err)
	}
	_, changed, err := claimBeadForAssignmentTransaction(t.Context(), realBRDatabasePath(t, dir), child, "AtomicActor", OperatorGatedLabels())
	var refusal *AssignmentEligibilityError
	if changed || !errors.As(err, &refusal) || !reflect.DeepEqual(refusal.UnresolvedBlockers, []string{gate}) {
		t.Fatalf("claim changed = %v, err = %v", changed, err)
	}
	assertRealBRStatusAndAssignee(t, dir, child, "open", "")
}

func TestClaimBeadForAssignmentTransactionRejectsDirectStartBlockers(t *testing.T) {
	t.Parallel()
	requireRealBR(t)

	for _, dependencyType := range []string{"blocks", "conditional-blocks", "waits-for"} {
		t.Run(dependencyType, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir, ids := seedRealBRDirWithOpenBeads(t, 2)
			targetID, blockerID := ids[0], ids[1]
			runRealBR(t, dir, "dep", "add", targetID, blockerID, "--type", dependencyType, "--no-auto-import", "--no-auto-flush", "--json")

			result, changed, err := claimBeadForAssignmentTransaction(
				t.Context(), realBRDatabasePath(t, dir), targetID, "AtomicActor", OperatorGatedLabels(),
			)
			var eligibilityErr *AssignmentEligibilityError
			if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) {
				t.Fatalf("claim result=%+v changed=%v error=%v, want typed ineligible error", result, changed, err)
			}
			if changed || eligibilityErr.BeadID != targetID || eligibilityErr.Status != "open" ||
				!reflect.DeepEqual(eligibilityErr.UnresolvedBlockers, []string{blockerID}) || len(eligibilityErr.OperatorLabels) != 0 {
				t.Fatalf("eligibility error=%+v changed=%v", eligibilityErr, changed)
			}
			assertRealBRStatusAndAssignee(t, dir, targetID, "open", "")
		})
	}
}

func TestClaimBeadForAssignmentTransactionRejectsEveryOperatorGate(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir := seedRealBRDir(t, "")
	targetID := createRealBRBeadWithArgs(t, dir, "assignment operator gate target", "--labels", strings.Join(OperatorGatedLabels(), ","), "--no-auto-import", "--no-auto-flush")

	result, changed, err := claimBeadForAssignmentTransaction(
		t.Context(), realBRDatabasePath(t, dir), targetID, "AtomicActor", OperatorGatedLabels(),
	)
	var eligibilityErr *AssignmentEligibilityError
	if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) {
		t.Fatalf("claim result=%+v changed=%v error=%v, want typed ineligible error", result, changed, err)
	}
	if changed || !reflect.DeepEqual(eligibilityErr.OperatorLabels, OperatorGatedLabels()) || len(eligibilityErr.UnresolvedBlockers) != 0 {
		t.Fatalf("eligibility error=%+v changed=%v", eligibilityErr, changed)
	}
	assertRealBRStatusAndAssignee(t, dir, targetID, "open", "")
}

func TestClaimBeadForAssignmentMirrorsStartBlockerSemantics(t *testing.T) {
	t.Parallel()
	requireRealBR(t)

	t.Run("parent-child rollup does not block start", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 2)
		parentID, childID := ids[0], ids[1]
		runRealBR(t, dir, "dep", "add", childID, parentID, "--type", "parent-child", "--no-auto-import", "--no-auto-flush", "--json")
		claim, err := ClaimBeadForAssignment(t.Context(), dir, parentID, "AtomicActor")
		if err != nil || claim.ID != parentID || claim.Status != "in_progress" {
			t.Fatalf("parent claim=%+v error=%v", claim, err)
		}
		assertRealBRStatusAndAssignee(t, dir, parentID, "in_progress", "AtomicActor")
	})

	t.Run("closed direct blocker does not block start", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 2)
		targetID, blockerID := ids[0], ids[1]
		runRealBR(t, dir, "dep", "add", targetID, blockerID, "--type", "blocks", "--no-auto-import", "--no-auto-flush", "--json")
		runRealBR(t, dir, "close", blockerID, "--reason", "test prerequisite complete", "--no-auto-import", "--no-auto-flush", "--json")
		claim, err := ClaimBeadForAssignment(t.Context(), dir, targetID, "AtomicActor")
		if err != nil || claim.ID != targetID || claim.Status != "in_progress" {
			t.Fatalf("unblocked claim=%+v error=%v", claim, err)
		}
	})
}

func TestClaimBeadForAssignmentStatusConflictAndIdempotency(t *testing.T) {
	t.Parallel()
	requireRealBR(t)

	t.Run("terminal status is ineligible", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		runRealBR(t, dir, "close", beadID, "--reason", "terminal test", "--no-auto-import", "--no-auto-flush", "--json")
		_, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "AtomicActor")
		var eligibilityErr *AssignmentEligibilityError
		if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) || eligibilityErr.Status != "closed" {
			t.Fatalf("terminal claim error=%v eligibility=%+v", err, eligibilityErr)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "closed", "")
	})

	t.Run("other owner is conflict", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		if _, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "FirstActor"); err != nil {
			t.Fatalf("first claim: %v", err)
		}
		if _, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "OtherActor"); !errors.Is(err, ErrBeadAlreadyClaimed) || errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("other-owner claim error=%v, want conflict only", err)
		}
	})

	t.Run("same owner retry is idempotent while gates remain clear", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		first, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor")
		if err != nil {
			t.Fatalf("first claim: %v", err)
		}
		second, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor")
		if err != nil || second.ID != first.ID || second.Actor != first.Actor || second.Status != "in_progress" {
			t.Fatalf("idempotent claim=%+v first=%+v error=%v", second, first, err)
		}
	})

	t.Run("same owner retry rechecks operator gates", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		if _, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor"); err != nil {
			t.Fatalf("first claim: %v", err)
		}
		runRealBR(t, dir, "update", beadID, "--add-label", "operator-gated", "--no-auto-import", "--no-auto-flush", "--json")
		_, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor")
		var eligibilityErr *AssignmentEligibilityError
		if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) ||
			!reflect.DeepEqual(eligibilityErr.OperatorLabels, []string{"operator-gated"}) {
			t.Fatalf("same-owner gated claim error=%v eligibility=%+v", err, eligibilityErr)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "StableActor")
	})

	t.Run("same owner retry rechecks blockers", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 2)
		beadID, blockerID := ids[0], ids[1]
		if _, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor"); err != nil {
			t.Fatalf("first claim: %v", err)
		}
		runRealBR(t, dir, "dep", "add", beadID, blockerID, "--type", "blocks", "--no-auto-import", "--no-auto-flush", "--json")
		_, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "StableActor")
		var eligibilityErr *AssignmentEligibilityError
		if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) ||
			!reflect.DeepEqual(eligibilityErr.UnresolvedBlockers, []string{blockerID}) {
			t.Fatalf("same-owner blocked claim error=%v eligibility=%+v", err, eligibilityErr)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "StableActor")
	})
}

func TestClaimStaleBeadForAssignmentAdoptsOnlyUnownedInProgressWork(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	const actor = "StaleRecoveryActor"
	staleUpdatedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)

	baseDir := seedRealBRDir(t, "")
	unownedInProgressID := createRealBRBeadWithArgs(t, baseDir, "unowned in-progress work", "--status", "in_progress", "--no-auto-import")
	unownedInProgressEntries, err := snapshotRealBRDirTree(baseDir)
	if err != nil {
		t.Fatalf("snapshot unowned in-progress fixture: %v", err)
	}

	execDatabase := func(t *testing.T, databasePath, query string, args ...any) {
		t.Helper()
		database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
		if err != nil {
			t.Fatalf("open Beads database: %v", err)
		}
		if _, err := database.Exec(query, args...); err != nil {
			database.Close()
			t.Fatalf("mutate Beads database: %v", err)
		}
		if err := database.Close(); err != nil {
			t.Fatalf("close Beads database: %v", err)
		}
	}
	setUpdatedAt := func(t *testing.T, databasePath, beadID string, updatedAt time.Time) {
		t.Helper()
		execDatabase(t, databasePath, "UPDATE issues SET updated_at = ? WHERE id = ?", updatedAt.Format(time.RFC3339Nano), beadID)
	}

	t.Run("open work is not stale", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		openID := ids[0]
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, openID, actor, staleUpdatedAt); !errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("open stale claim error=%v, want assignment-ineligible", err)
		}
		assertRealBRStatusAndAssignee(t, dir, openID, "open", "")
	})

	t.Run("owned in-progress work", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		ownedID := ids[0]
		if _, err := ClaimBeadForAssignment(t.Context(), dir, ownedID, "ExistingActor"); err != nil {
			t.Fatalf("seed owned in-progress work: %v", err)
		}
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, ownedID, actor, staleUpdatedAt); !errors.Is(err, ErrBeadAlreadyClaimed) {
			t.Fatalf("owned stale claim error=%v, want ownership conflict", err)
		}
		assertRealBRStatusAndAssignee(t, dir, ownedID, "in_progress", "ExistingActor")
	})

	t.Run("fresh in-progress work", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, unownedInProgressEntries)
		databasePath := realBRDatabasePath(t, dir)
		freshUpdatedAt := time.Now().UTC().Add(-23 * time.Hour).Truncate(time.Microsecond)
		setUpdatedAt(t, databasePath, unownedInProgressID, freshUpdatedAt)
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, freshUpdatedAt); !errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("fresh stale claim error=%v, want assignment-ineligible", err)
		}
		assertRealBRStatusAndAssignee(t, dir, unownedInProgressID, "in_progress", "")
	})

	t.Run("unowned stale compare-and-set and idempotent adoption", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, unownedInProgressEntries)
		databasePath := realBRDatabasePath(t, dir)
		setUpdatedAt(t, databasePath, unownedInProgressID, staleUpdatedAt)
		activityAt := time.Now().UTC()
		setUpdatedAt(t, databasePath, unownedInProgressID, activityAt)
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, staleUpdatedAt); !errors.Is(err, ErrBeadAlreadyClaimed) {
			t.Fatalf("changed stale claim error=%v, want compare-and-set conflict", err)
		}
		setUpdatedAt(t, databasePath, unownedInProgressID, staleUpdatedAt)
		first, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, staleUpdatedAt)
		if err != nil || first.ID != unownedInProgressID || first.Actor != actor || first.Status != "in_progress" {
			t.Fatalf("stale claim=%+v error=%v", first, err)
		}
		second, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, staleUpdatedAt)
		if err != nil || second.ID != first.ID || second.Actor != first.Actor || second.Status != first.Status {
			t.Fatalf("stale retry=%+v first=%+v error=%v", second, first, err)
		}
		assertRealBRStatusAndAssignee(t, dir, unownedInProgressID, "in_progress", actor)
	})

	t.Run("pinned stale work", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, unownedInProgressEntries)
		databasePath := realBRDatabasePath(t, dir)
		execDatabase(t, databasePath, "UPDATE issues SET pinned = 1, updated_at = ? WHERE id = ?", staleUpdatedAt.Format(time.RFC3339Nano), unownedInProgressID)
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, staleUpdatedAt); !errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("pinned stale claim error=%v, want assignment-ineligible", err)
		}
	})

	t.Run("operator-gated stale work", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, unownedInProgressEntries)
		runRealBR(t, dir, "update", unownedInProgressID, "--add-label", "operator-gated", "--no-auto-import", "--no-auto-flush", "--json")
		databasePath := realBRDatabasePath(t, dir)
		setUpdatedAt(t, databasePath, unownedInProgressID, staleUpdatedAt)
		if _, err := ClaimStaleBeadForAssignment(t.Context(), dir, unownedInProgressID, actor, staleUpdatedAt); !errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("operator-gated stale claim error=%v, want assignment-ineligible", err)
		}
	})

	t.Run("dependency-blocked stale work", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 2)
		blockedID, blockerID := ids[0], ids[1]
		runRealBR(t, dir, "update", blockedID, "--status", "in_progress", "--no-auto-import", "--no-auto-flush", "--json")
		runRealBR(t, dir, "dep", "add", blockedID, blockerID, "--type", "blocks", "--no-auto-import", "--no-auto-flush", "--json")
		databasePath := realBRDatabasePath(t, dir)
		setUpdatedAt(t, databasePath, blockedID, staleUpdatedAt)
		_, err := ClaimStaleBeadForAssignment(t.Context(), dir, blockedID, actor, staleUpdatedAt)
		var blockedEligibility *AssignmentEligibilityError
		if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &blockedEligibility) || !reflect.DeepEqual(blockedEligibility.UnresolvedBlockers, []string{blockerID}) {
			t.Fatalf("dependency-blocked stale claim error=%v eligibility=%+v", err, blockedEligibility)
		}
	})
}

func TestClaimBeadForAssignmentTransactionRejectsNonReadyOpenWork(t *testing.T) {
	t.Parallel()
	requireRealBR(t)

	tests := []struct {
		name       string
		updateSQL  string
		wantReason func(*AssignmentEligibilityError) bool
	}{
		{
			name:       "future deferred",
			updateSQL:  "UPDATE issues SET defer_until = '2099-01-01T00:00:00Z' WHERE id = ?",
			wantReason: func(err *AssignmentEligibilityError) bool { return err.Deferred },
		},
		{
			name:       "pinned",
			updateSQL:  "UPDATE issues SET pinned = 1 WHERE id = ?",
			wantReason: func(err *AssignmentEligibilityError) bool { return err.Pinned },
		},
		{
			name:       "ephemeral",
			updateSQL:  "UPDATE issues SET ephemeral = 1 WHERE id = ?",
			wantReason: func(err *AssignmentEligibilityError) bool { return err.Ephemeral },
		},
		{
			name:       "template",
			updateSQL:  "UPDATE issues SET is_template = 1 WHERE id = ?",
			wantReason: func(err *AssignmentEligibilityError) bool { return err.Template },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir, ids := seedRealBRDirWithOpenBeads(t, 1)
			beadID := ids[0]
			databasePath := realBRDatabasePath(t, dir)
			database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
			if err != nil {
				t.Fatalf("open Beads database: %v", err)
			}
			if _, err := database.Exec(test.updateSQL, beadID); err != nil {
				_ = database.Close()
				t.Fatalf("apply readiness gate: %v", err)
			}
			_ = database.Close()

			result, changed, err := claimBeadForAssignmentTransaction(
				t.Context(), databasePath, beadID, "AtomicActor", OperatorGatedLabels(),
			)
			var eligibilityErr *AssignmentEligibilityError
			if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) || !test.wantReason(eligibilityErr) {
				t.Fatalf("claim result=%+v changed=%v error=%v eligibility=%+v", result, changed, err, eligibilityErr)
			}
			if changed || eligibilityErr.Status != "open" || len(eligibilityErr.UnresolvedBlockers) != 0 || len(eligibilityErr.OperatorLabels) != 0 {
				t.Fatalf("eligibility error=%+v changed=%v", eligibilityErr, changed)
			}
			assertAssignmentClaimDatabaseState(t, databasePath, beadID, "open", "")

			staleUpdatedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
			database, err = sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
			if err != nil {
				t.Fatalf("reopen Beads database: %v", err)
			}
			if _, err := database.Exec("UPDATE issues SET status = 'in_progress', updated_at = ? WHERE id = ?", staleUpdatedAt.Format(time.RFC3339Nano), beadID); err != nil {
				_ = database.Close()
				t.Fatalf("prepare stale readiness gate: %v", err)
			}
			_ = database.Close()
			result, changed, err = claimBeadNonTerminalTransaction(t.Context(), databasePath, beadID, "StaleActor", staleUpdatedAt, OperatorGatedLabels())
			var staleEligibilityErr *AssignmentEligibilityError
			if !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &staleEligibilityErr) || !test.wantReason(staleEligibilityErr) {
				t.Fatalf("stale claim result=%+v changed=%v error=%v eligibility=%+v", result, changed, err, staleEligibilityErr)
			}
			if changed || staleEligibilityErr.Status != "in_progress" || len(staleEligibilityErr.UnresolvedBlockers) != 0 || len(staleEligibilityErr.OperatorLabels) != 0 {
				t.Fatalf("stale eligibility error=%+v changed=%v", staleEligibilityErr, changed)
			}
			assertAssignmentClaimDatabaseState(t, databasePath, beadID, "in_progress", "")
		})
	}

	t.Run("wisp", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := seedRealBRDir(t, "")
		databasePath := realBRDatabasePath(t, dir)
		const beadID = "unit-wisp-claim"
		database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
		if err != nil {
			t.Fatalf("open Beads database: %v", err)
		}
		if _, err := database.Exec("INSERT INTO issues (id, title, status) VALUES (?, ?, 'open')", beadID, "wisp assignment claim"); err != nil {
			_ = database.Close()
			t.Fatalf("insert wisp fixture: %v", err)
		}
		_ = database.Close()

		_, changed, err := claimBeadForAssignmentTransaction(
			t.Context(), databasePath, beadID, "AtomicActor", OperatorGatedLabels(),
		)
		var eligibilityErr *AssignmentEligibilityError
		if changed || !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &eligibilityErr) || !eligibilityErr.Wisp {
			t.Fatalf("wisp changed=%v error=%v eligibility=%+v", changed, err, eligibilityErr)
		}
		assertAssignmentClaimDatabaseState(t, databasePath, beadID, "open", "")

		staleUpdatedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
		database, err = sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
		if err != nil {
			t.Fatalf("reopen Beads database: %v", err)
		}
		if _, err := database.Exec("UPDATE issues SET status = 'in_progress', updated_at = ? WHERE id = ?", staleUpdatedAt.Format(time.RFC3339Nano), beadID); err != nil {
			_ = database.Close()
			t.Fatalf("prepare stale wisp: %v", err)
		}
		_ = database.Close()
		_, changed, err = claimBeadNonTerminalTransaction(t.Context(), databasePath, beadID, "StaleActor", staleUpdatedAt, OperatorGatedLabels())
		var staleEligibilityErr *AssignmentEligibilityError
		if changed || !errors.Is(err, ErrBeadAssignmentIneligible) || !errors.As(err, &staleEligibilityErr) || !staleEligibilityErr.Wisp {
			t.Fatalf("stale wisp changed=%v error=%v eligibility=%+v", changed, err, staleEligibilityErr)
		}
		assertAssignmentClaimDatabaseState(t, databasePath, beadID, "in_progress", "")
	})
}

func TestClaimBeadNonTerminalGuardRefusesCloseAfterReopenRead(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 1)
	beadID := ids[0]
	runRealBR(t, dir, "close", beadID, "--reason", "first close", "--no-auto-import", "--no-auto-flush", "--json")
	runRealBR(t, dir, "reopen", beadID, "--reason", "explicit reopen", "--no-auto-import", "--no-auto-flush", "--json")
	status, err := GetBeadStatus(dir, beadID)
	if err != nil || status != "open" {
		t.Fatalf("advisory reopen status=%q err=%v, want open", status, err)
	}

	// This close is the exact interleaving the old show->claim sequence lost:
	// br --claim would reopen this row. The guarded compare-and-set must not.
	runRealBR(t, dir, "close", beadID, "--reason", "concurrent close", "--no-auto-import", "--no-auto-flush", "--json")
	ctx := assignmentstore.WithNonTerminalClaimGuard(context.Background())
	_, claimErr := ClaimBead(ctx, dir, beadID, "GuardedActor")
	if !errors.Is(claimErr, ErrBeadTerminal) || !errors.Is(claimErr, ErrBeadAlreadyClaimed) {
		t.Fatalf("ClaimBead error=%v, want terminal claim refusal", claimErr)
	}
	status, err = GetBeadStatus(dir, beadID)
	if err != nil || status != "closed" {
		t.Fatalf("guarded claim final status=%q err=%v, want closed", status, err)
	}
}

func TestClaimBeadNonTerminalGuardPreservesBeadsMutationInvariants(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 2)
	const actor = "GuardedActor"
	ordinaryID, guardedID := ids[0], ids[1]
	if _, err := ClaimBead(context.Background(), dir, ordinaryID, actor); err != nil {
		t.Fatalf("ordinary ClaimBead: %v", err)
	}
	ctx := assignmentstore.WithNonTerminalClaimGuard(context.Background())
	guarded, err := ClaimBead(ctx, dir, guardedID, actor)
	if err != nil {
		t.Fatalf("guarded ClaimBead: %v", err)
	}
	if guarded.ID != guardedID || guarded.Actor != actor || guarded.Status != "in_progress" {
		t.Fatalf("guarded claim receipt=%+v", guarded)
	}

	databasePath := realBRDatabasePath(t, dir)
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
	if err != nil {
		t.Fatalf("open Beads database: %v", err)
	}
	defer database.Close()
	var ordinaryHash, guardedHash, status, assignee string
	if err := database.QueryRow("SELECT content_hash FROM issues WHERE id = ?", ordinaryID).Scan(&ordinaryHash); err != nil {
		t.Fatalf("read ordinary content hash: %v", err)
	}
	if err := database.QueryRow("SELECT content_hash, status, assignee FROM issues WHERE id = ?", guardedID).Scan(&guardedHash, &status, &assignee); err != nil {
		t.Fatalf("read guarded issue: %v", err)
	}
	if ordinaryHash == "" || guardedHash != ordinaryHash {
		tx, txErr := database.BeginTx(t.Context(), nil)
		if txErr != nil {
			t.Fatalf("begin diagnostic read: %v", txErr)
		}
		ordinaryIssue, ordinaryErr := loadGuardedClaimIssue(t.Context(), tx, ordinaryID)
		guardedIssue, guardedErr := loadGuardedClaimIssue(t.Context(), tx, guardedID)
		_ = tx.Rollback()
		t.Fatalf("guarded content hash=%q, want ordinary br hash %q; ordinary=%+v (%v) guarded=%+v (%v)", guardedHash, ordinaryHash, ordinaryIssue, ordinaryErr, guardedIssue, guardedErr)
	}
	if status != "in_progress" || assignee != actor {
		t.Fatalf("guarded durable issue status=%q assignee=%q", status, assignee)
	}
	for eventType, want := range map[string]int{"status_changed": 1, "assignee_changed": 1} {
		var count int
		if err := database.QueryRow("SELECT COUNT(*) FROM events WHERE issue_id = ? AND event_type = ?", guardedID, eventType).Scan(&count); err != nil {
			t.Fatalf("count %s events: %v", eventType, err)
		}
		if count != want {
			t.Fatalf("%s event count=%d, want %d", eventType, count, want)
		}
	}
	var dirtyCount int
	if err := database.QueryRow("SELECT COUNT(*) FROM dirty_issues WHERE issue_id = ?", guardedID).Scan(&dirtyCount); err != nil {
		t.Fatalf("count dirty markers: %v", err)
	}
	if dirtyCount != 0 {
		t.Fatalf("guarded claim left %d dirty markers after flush", dirtyCount)
	}

	jsonl, err := os.ReadFile(filepath.Join(dir, ".beads", "issues.jsonl"))
	if err != nil {
		t.Fatalf("read exported issues.jsonl: %v", err)
	}
	var exported map[string]any
	for _, line := range strings.Split(string(jsonl), "\n") {
		if !strings.Contains(line, `"id":"`+guardedID+`"`) {
			continue
		}
		if err := json.Unmarshal([]byte(line), &exported); err != nil {
			t.Fatalf("parse guarded JSONL row: %v", err)
		}
		break
	}
	if exported == nil || exported["status"] != "in_progress" || exported["assignee"] != actor {
		t.Fatalf("guarded JSONL row=%v", exported)
	}
}

func TestReleaseBeadClaimTransactionOutcomes(t *testing.T) {
	t.Parallel()
	const beadID, actor = "bd-release", "BlueLake/ntm-111111111111"
	for _, tc := range []struct {
		name       string
		status     string
		owner      string
		wantStatus string
		released   bool
		blocked    bool
	}{
		{"already unowned", "open", "", "open", false, false},
		{"owned work", "in_progress", actor, "open", true, false},
		{"held work", "blocked", actor, "blocked", true, false},
		{"closed work", "closed", actor, "closed", true, false},
		{"plain agent name", "in_progress", "BlueLake", "in_progress", false, true},
		{"new generation", "in_progress", "BlueLake/ntm-222222222222", "in_progress", false, true},
		{"foreign closed owner", "closed", "OtherAgent", "closed", false, true},
		{"unsupported owned status", "batch_pending", actor, "batch_pending", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, db := assignmentMutexFixture(t)
			mutexTx(t, db, func(tx *sql.Tx) { mutexIssueTx(t, tx, beadID, tc.status, tc.owner) })
			result, err := releaseBeadClaimTransaction(t.Context(), path, beadID, actor, nil)
			if result.Released != tc.released || errors.Is(err, ErrBeadClaimReleaseBlocked) != tc.blocked || (!tc.blocked && err != nil) {
				t.Fatalf("release result=%+v error=%v", result, err)
			}
			if tc.blocked {
				var blocked *BeadClaimReleaseBlockedError
				if !errors.As(err, &blocked) || blocked.BeadID != beadID || blocked.ExpectedActor != actor ||
					blocked.CurrentActor != tc.owner || blocked.Status != tc.status {
					t.Fatalf("release lost the transaction's ownership evidence: %v", err)
				}
			}
			var status string
			var owner sql.NullString
			if err := db.QueryRow("SELECT status, assignee FROM issues WHERE id = ?", beadID).Scan(&status, &owner); err != nil {
				t.Fatal(err)
			}
			wantOwner := tc.owner
			if tc.released {
				wantOwner = ""
			}
			if status != tc.wantStatus || owner.String != wantOwner {
				t.Fatalf("release changed the wrong state: %q/%q, want %q/%q", status, owner.String, tc.wantStatus, wantOwner)
			}
			if !tc.released {
				var events, dirty int
				if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM events), (SELECT COUNT(*) FROM dirty_issues)").Scan(&events, &dirty); err != nil {
					t.Fatal(err)
				}
				if events != 0 || dirty != 0 || result.NeedsFinalization {
					t.Fatalf("refused/no-op release mutated tracker: events=%d dirty=%d result=%+v", events, dirty, result)
				}
			}
		})
	}
}

func TestCheckAssignmentClaimReleaseRequiresRetirementProof(t *testing.T) {
	t.Parallel()
	const beadID, actor = "bd-release", "BlueLake/ntm-111111111111"
	for _, tc := range []struct {
		name   string
		status string
		owner  string
		change func(*assignmentstore.Assignment)
		allow  bool
	}{
		{name: "live foreign owner", status: "in_progress", owner: "OtherAgent"},
		{name: "live plain agent name", status: "in_progress", owner: "BlueLake"},
		{name: "held plain agent name", status: "blocked", owner: "BlueLake"},
		{name: "held case-variant plain agent name", status: "blocked", owner: " bluelake "},
		{name: "held exact claim", status: "batch_pending", owner: actor},
		{name: "unknown status cannot prove a handoff", status: "batch_pending", owner: "Reviewer"},
		{name: "missing tracker status", owner: "OtherAgent"},
		{name: "closed foreign claim", status: "closed", owner: "OtherAgent", allow: true},
		{name: "tombstoned foreign claim", status: "tombstone", owner: "OtherAgent", allow: true},
		{name: "delivered handoff", status: "blocked", owner: "Reviewer", allow: true},
		{name: "deferred handoff", status: "deferred", owner: "Reviewer", allow: true},
		{name: "reopened handoff", status: "open", owner: "Reviewer", allow: true},
		{name: "failed work is not a handoff", status: "open", owner: "Reviewer", change: func(a *assignmentstore.Assignment) { a.PendingTerminalStatus = assignmentstore.StatusFailed }},
		{name: "unsent work is not a handoff", status: "blocked", owner: "Reviewer", change: func(a *assignmentstore.Assignment) { a.DispatchState = assignmentstore.DispatchPending }},
		{name: "unknown delivery is not a handoff", status: "blocked", owner: "Reviewer", change: func(a *assignmentstore.Assignment) { a.DispatchState = assignmentstore.DispatchSending }},
		{name: "manual clear is not a handoff", status: "open", owner: "Reviewer", change: func(a *assignmentstore.Assignment) { a.PendingTerminalStatus = "" }},
		{name: "unverified recipient", status: "blocked", owner: "Reviewer", change: func(a *assignmentstore.Assignment) { a.AgentName = "" }},
		{name: "different bead", status: "closed", owner: "OtherAgent", change: func(a *assignmentstore.Assignment) { a.BeadID = "bd-other" }},
		{name: "different generation", status: "closed", owner: "OtherAgent", change: func(a *assignmentstore.Assignment) { a.ClaimActor = "BlueLake/ntm-222222222222" }},
		{name: "leases not released", status: "closed", owner: "OtherAgent", change: func(a *assignmentstore.Assignment) { a.ClearState = assignmentstore.ClearStateReservationReleasing }},
		{name: "missing barrier", status: "closed", owner: "OtherAgent", change: func(a *assignmentstore.Assignment) { a.ClearStartedAt = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC()
			barrier := &assignmentstore.Assignment{
				BeadID: beadID, AgentName: "BlueLake", ClaimActor: actor, DispatchState: assignmentstore.DispatchSent,
				ClearState: assignmentstore.ClearStateLeasesReleased, ClearStartedAt: &now,
				PendingTerminalStatus: assignmentstore.StatusCompleted,
			}
			if tc.change != nil {
				tc.change(barrier)
			}
			blocked := &BeadClaimReleaseBlockedError{BeadID: beadID, ExpectedActor: actor, CurrentActor: tc.owner, Status: tc.status}
			if err := CheckAssignmentClaimRelease(barrier, blocked); (err == nil) != tc.allow {
				t.Fatalf("retirement allowed=%t, want %t: %v", err == nil, tc.allow, err)
			}
			if err := CheckAssignmentClaimRelease(barrier, errors.Join(blocked, context.Canceled)); !errors.Is(err, context.Canceled) {
				t.Fatalf("ownership evidence swallowed a concurrent failure: %v", err)
			}
		})
	}
}

func TestReleaseBeadClaimPreservesBeadsMutationInvariants(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 2)
	const actor = "ReleaseActor"
	ordinaryID, guardedID := ids[0], ids[1]
	if _, err := ClaimBead(context.Background(), dir, ordinaryID, actor); err != nil {
		t.Fatalf("claim ordinary bead: %v", err)
	}
	if _, err := ClaimBead(context.Background(), dir, guardedID, actor); err != nil {
		t.Fatalf("claim guarded bead: %v", err)
	}
	runRealBR(t, dir, "update", ordinaryID, "--status", "open", "--assignee", "", "--actor", actor, "--no-auto-import", "--no-auto-flush", "--json")
	released, err := ReleaseBeadClaim(t.Context(), dir, guardedID, actor)
	if err != nil || !released {
		t.Fatalf("ReleaseBeadClaim() released=%v error=%v", released, err)
	}

	databasePath := realBRDatabasePath(t, dir)
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
	if err != nil {
		t.Fatalf("open Beads database: %v", err)
	}
	defer database.Close()
	var ordinaryHash, guardedHash, status string
	var assignee sql.NullString
	if err := database.QueryRow("SELECT content_hash FROM issues WHERE id = ?", ordinaryID).Scan(&ordinaryHash); err != nil {
		t.Fatalf("read ordinary released hash: %v", err)
	}
	if err := database.QueryRow("SELECT content_hash, status, assignee FROM issues WHERE id = ?", guardedID).Scan(&guardedHash, &status, &assignee); err != nil {
		t.Fatalf("read guarded released issue: %v", err)
	}
	if ordinaryHash == "" || guardedHash != ordinaryHash {
		t.Fatalf("guarded released hash=%q, want ordinary br hash %q", guardedHash, ordinaryHash)
	}
	if status != "open" || strings.TrimSpace(assignee.String) != "" {
		t.Fatalf("released issue status=%q assignee=%q", status, assignee.String)
	}
	for eventType, want := range map[string]int{"status_changed": 2, "assignee_changed": 2} {
		var count int
		if err := database.QueryRow("SELECT COUNT(*) FROM events WHERE issue_id = ? AND event_type = ?", guardedID, eventType).Scan(&count); err != nil {
			t.Fatalf("count %s events: %v", eventType, err)
		}
		if count != want {
			t.Fatalf("%s event count=%d, want %d", eventType, count, want)
		}
	}
	var dirtyCount int
	if err := database.QueryRow("SELECT COUNT(*) FROM dirty_issues WHERE issue_id = ?", guardedID).Scan(&dirtyCount); err != nil {
		t.Fatalf("count released dirty markers: %v", err)
	}
	if dirtyCount != 0 {
		t.Fatalf("released claim left %d dirty markers after flush", dirtyCount)
	}

	jsonl, err := os.ReadFile(filepath.Join(dir, ".beads", "issues.jsonl"))
	if err != nil {
		t.Fatalf("read released issues.jsonl: %v", err)
	}
	var exported map[string]any
	for _, line := range strings.Split(string(jsonl), "\n") {
		if !strings.Contains(line, `"id":"`+guardedID+`"`) {
			continue
		}
		if err := json.Unmarshal([]byte(line), &exported); err != nil {
			t.Fatalf("parse released JSONL row: %v", err)
		}
		break
	}
	assigneeValue, hasAssignee := exported["assignee"]
	if exported == nil || exported["status"] != "open" ||
		(hasAssignee && assigneeValue != nil && strings.TrimSpace(fmt.Sprint(assigneeValue)) != "") {
		t.Fatalf("released JSONL row=%v", exported)
	}
	if released, err := ReleaseBeadClaim(t.Context(), dir, guardedID, actor); err != nil || released {
		t.Fatalf("idempotent ReleaseBeadClaim() released=%v error=%v", released, err)
	}
}

func TestReleaseBeadClaimRetryFinalizesCommittedSQLiteMutation(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 1)
	const actor = "ReleaseRetryActor"
	beadID := ids[0]
	if _, err := ClaimBead(context.Background(), dir, beadID, actor); err != nil {
		t.Fatalf("claim bead: %v", err)
	}
	databasePath := realBRDatabasePath(t, dir)

	// Simulate a process loss after the SQLite CAS commits but before `br sync`
	// and content-hash repair complete.
	txnResult, err := releaseBeadClaimTransaction(t.Context(), databasePath, beadID, actor, nil)
	if err != nil || !txnResult.Released || !txnResult.NeedsFinalization || txnResult.Status != "open" {
		t.Fatalf("release transaction result=%+v error=%v", txnResult, err)
	}
	// Each inspection closes its connection: br cannot finish the recovery
	// sync while another connection to the database stays open (br 0.7.4
	// timed out after 30s with this test's idle handle held).
	inspect := func(stage string) (int, sql.NullString) {
		t.Helper()
		database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
		if err != nil {
			t.Fatalf("open Beads database: %v", err)
		}
		defer database.Close()
		var dirty int
		var contentHash sql.NullString
		if err := database.QueryRow("SELECT EXISTS(SELECT 1 FROM dirty_issues WHERE issue_id = ?), content_hash FROM issues WHERE id = ?", beadID, beadID).Scan(&dirty, &contentHash); err != nil {
			t.Fatalf("inspect %s release: %v", stage, err)
		}
		return dirty, contentHash
	}
	dirty, contentHash := inspect("interrupted")
	if dirty != 1 || contentHash.Valid {
		t.Fatalf("interrupted release dirty=%d content_hash=%q", dirty, contentHash.String)
	}

	released, err := ReleaseBeadClaim(t.Context(), dir, beadID, actor)
	if err != nil || released {
		t.Fatalf("recovery ReleaseBeadClaim() released=%v error=%v", released, err)
	}
	dirty, contentHash = inspect("finalized")
	if dirty != 0 || !contentHash.Valid || strings.TrimSpace(contentHash.String) == "" {
		t.Fatalf("finalized release dirty=%d content_hash=%q", dirty, contentHash.String)
	}
	assertRealBRStatusAndAssignee(t, dir, beadID, "open", "")
}

func TestReleaseBeadClaimLeavesDifferentOwnerAndPreservesTerminalStatus(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	const actor = "OriginalActor"

	baseDir, baseIDs := seedRealBRDirWithOpenBeads(t, 1)
	beadID := baseIDs[0]
	if _, err := ClaimBead(context.Background(), baseDir, beadID, actor); err != nil {
		t.Fatalf("claim base bead: %v", err)
	}
	claimedEntries, err := snapshotRealBRDirTree(baseDir)
	if err != nil {
		t.Fatalf("snapshot claimed fixture: %v", err)
	}

	t.Run("different owner", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, claimedEntries)
		if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, "DifferentActor"); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
			t.Fatalf("different-owner release=%v error=%v", released, err)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", actor)
	})

	for _, status := range []string{"blocked", "deferred"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir := t.TempDir()
			materializeRealBRDirTree(t, dir, claimedEntries)
			runRealBR(t, dir, "update", beadID, "--status", status, "--no-auto-import", "--no-auto-flush", "--json")
			assertRealBRStatusAndAssignee(t, dir, beadID, status, actor)
			if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, "DifferentActor"); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
				t.Fatalf("different-owner release=%v error=%v", released, err)
			}
			if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, actor); err != nil || !released {
				t.Fatalf("held release=%v error=%v", released, err)
			}
			assertRealBRStatusAndAssignee(t, dir, beadID, status, "")
		})
	}

	t.Run("terminal status", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir := t.TempDir()
		materializeRealBRDirTree(t, dir, claimedEntries)
		runRealBR(t, dir, "close", beadID, "--reason", "terminal release test", "--no-auto-import", "--no-auto-flush", "--json")
		if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, actor); err != nil || !released {
			t.Fatalf("terminal release=%v error=%v", released, err)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "closed", "")
		if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, actor); err != nil || released {
			t.Fatalf("terminal idempotent release=%v error=%v", released, err)
		}
	})
}

func TestGuardedBeadMutationsRetainProjectWithForeignTrackerOverrides(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	const actor = "ProjectBoundOwner"

	// Keep the ordinary empty database and configure a separate project
	// database. Binding must preserve metadata rather than hardcode a
	// default filename or clear the unrelated database's matching ID.
	baseTarget := seedRealBRDir(t, "")
	initialDatabase := realBRDatabasePath(t, baseTarget)
	data, err := os.ReadFile(initialDatabase)
	if err != nil {
		t.Fatal(err)
	}
	baseTargetDatabase := filepath.Join(baseTarget, ".beads", "project-custom.db")
	if err := os.WriteFile(baseTargetDatabase, data, 0o600); err != nil {
		t.Fatal(err)
	}
	baseMetadataPath := filepath.Join(baseTarget, ".beads", "metadata.json")
	metadataBytes, err := os.ReadFile(baseMetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal(metadataBytes, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["database"] = "project-custom.db"
	metadataBytes, err = json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseMetadataPath, metadataBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	claimID := createRealBRBeadWithArgs(t, baseTarget, "project-bound acquisition", "--no-auto-import", "--no-auto-flush")
	releaseID := createRealBRBeadWithArgs(t, baseTarget, "project-bound terminal release", "--status", "closed", "--assignee", actor, "--no-auto-import")
	exported, err := os.ReadFile(filepath.Join(baseTarget, ".beads", "issues.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	baseForeign := seedRealBRDir(t, "")
	baseForeignDatabase := realBRDatabasePath(t, baseForeign)
	if err := os.WriteFile(filepath.Join(baseForeign, ".beads", "issues.jsonl"), exported, 0o600); err != nil {
		t.Fatal(err)
	}
	foreignConn, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(baseForeignDatabase, "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := foreignConn.Exec("ATTACH DATABASE ? AS src", baseTargetDatabase); err != nil {
		foreignConn.Close()
		t.Fatalf("attach target db for foreign mirror: %v", err)
	}
	if _, err := foreignConn.Exec("INSERT INTO main.issues SELECT * FROM src.issues"); err != nil {
		foreignConn.Close()
		t.Fatalf("mirror issues into foreign db: %v", err)
	}
	if err := foreignConn.Close(); err != nil {
		t.Fatal(err)
	}

	targetSeedEntries, err := snapshotRealBRDirTree(baseTarget)
	if err != nil {
		t.Fatalf("snapshot target fixture: %v", err)
	}
	foreignSeedEntries, err := snapshotRealBRDirTree(baseForeign)
	if err != nil {
		t.Fatalf("snapshot foreign fixture: %v", err)
	}

	for _, corruptBeforeRelease := range []bool{false, true} {
		corruptBeforeRelease := corruptBeforeRelease
		name := "healthy database"
		if corruptBeforeRelease {
			name = "corrupt database recovery"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target, foreign := t.TempDir(), t.TempDir()
			materializeRealBRDirTree(t, target, targetSeedEntries)
			materializeRealBRDirTree(t, foreign, foreignSeedEntries)
			if !corruptBeforeRelease {
				// br info runs in the symlink-resolved project (BindBeadsCommand).
				wantTargetDatabase := filepath.Join(testutil.CanonicalPath(t, target), ".beads", "project-custom.db")
				if got := realBRDatabasePathViaBRInfo(t, target); got != wantTargetDatabase {
					t.Fatalf("configured database=%q, want %q", got, wantTargetDatabase)
				}
			}

			corruptFlag := "0"
			if corruptBeforeRelease {
				corruptFlag = "1"
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatalf("locate test binary: %v", err)
			}
			cmd := exec.CommandContext(t.Context(), exe)
			cmd.WaitDelay = 5 * time.Second
			cmd.Env = append(cleanRealBREnv(),
				"NTM_TEST_FOREIGN_TRACKER_HELPER=1",
				"NTM_TEST_FT_TARGET="+target,
				"NTM_TEST_FT_FOREIGN="+foreign,
				"NTM_TEST_FT_CLAIM_ID="+claimID,
				"NTM_TEST_FT_RELEASE_ID="+releaseID,
				"NTM_TEST_FT_ACTOR="+actor,
				"NTM_TEST_FT_FOREIGN_DB_BASE="+filepath.Base(baseForeignDatabase),
				"NTM_TEST_FT_CORRUPT="+corruptFlag,
			)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("foreign tracker override helper failed: %v\n%s", err, output)
			}
		})
	}
}

func runForeignTrackerOverrideHelper() int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		return 1
	}
	target := os.Getenv("NTM_TEST_FT_TARGET")
	foreign := os.Getenv("NTM_TEST_FT_FOREIGN")
	claimID := os.Getenv("NTM_TEST_FT_CLAIM_ID")
	releaseID := os.Getenv("NTM_TEST_FT_RELEASE_ID")
	actor := os.Getenv("NTM_TEST_FT_ACTOR")
	foreignDBBase := os.Getenv("NTM_TEST_FT_FOREIGN_DB_BASE")
	corruptBeforeRelease := os.Getenv("NTM_TEST_FT_CORRUPT") == "1"

	targetDatabase := filepath.Join(target, ".beads", "project-custom.db")
	metadataPath := filepath.Join(target, ".beads", "metadata.json")
	foreignJSONL := filepath.Join(foreign, ".beads", "issues.jsonl")
	foreignDatabase := filepath.Join(foreign, ".beads", foreignDBBase)

	exported, err := os.ReadFile(foreignJSONL)
	if err != nil {
		return fail("read foreign issues.jsonl: %v", err)
	}
	metadataBytes, err := os.ReadFile(metadataPath)
	if err != nil {
		return fail("read target metadata.json: %v", err)
	}

	if err := os.Chdir(foreign); err != nil {
		return fail("chdir foreign: %v", err)
	}
	for key, value := range map[string]string{
		"BEADS_DIR": filepath.Join(foreign, ".beads"),
		"BEADS_DB":  foreignDatabase, "BD_DB": foreignDatabase, "BD_DATABASE": foreignDatabase,
		"BEADS_JSONL": foreignJSONL, "BEADS_CACHE_DIR": filepath.Join(foreign, ".beads"),
	} {
		if err := os.Setenv(key, value); err != nil {
			return fail("setenv %s: %v", key, err)
		}
	}

	checkDBState := func(databasePath, beadID, wantStatus, wantAssignee string) error {
		database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
		if err != nil {
			return fmt.Errorf("open Beads database: %w", err)
		}
		defer database.Close()
		var status string
		var assignee sql.NullString
		if err := database.QueryRow("SELECT status, assignee FROM issues WHERE id = ?", beadID).Scan(&status, &assignee); err != nil {
			return fmt.Errorf("read assignment claim state for %s: %w", beadID, err)
		}
		if status != wantStatus || strings.TrimSpace(assignee.String) != wantAssignee {
			return fmt.Errorf("bead %s database status=%q assignee=%q, want %q/%q", beadID, status, assignee.String, wantStatus, wantAssignee)
		}
		return nil
	}

	ctx := context.Background()
	if result, err := ClaimBeadForAssignment(ctx, target, claimID, actor); err != nil || result.ID != claimID {
		return fail("project-bound acquisition=%+v err=%v", result, err)
	}
	if err := checkDBState(targetDatabase, claimID, "in_progress", actor); err != nil {
		return fail("%v", err)
	}
	if err := checkDBState(foreignDatabase, claimID, "open", ""); err != nil {
		return fail("%v", err)
	}
	if released, err := ReleaseBeadClaim(ctx, target, releaseID, "DifferentOwner"); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
		return fail("different-owner cleanup released=%v err=%v", released, err)
	}
	if err := checkDBState(targetDatabase, releaseID, "closed", actor); err != nil {
		return fail("%v", err)
	}
	if corruptBeforeRelease {
		if _, _, err := corruptRealBRBTreeRootPageErr(targetDatabase, "issues"); err != nil {
			return fail("corrupt issues root page: %v", err)
		}
	}
	if released, err := ReleaseBeadClaim(ctx, target, releaseID, actor); err != nil || !released {
		return fail("project-bound cleanup released=%v err=%v", released, err)
	}
	if err := checkDBState(targetDatabase, releaseID, "closed", ""); err != nil {
		return fail("%v", err)
	}
	if err := checkDBState(foreignDatabase, releaseID, "closed", actor); err != nil {
		return fail("%v", err)
	}
	if err := checkDBState(foreignDatabase, claimID, "open", ""); err != nil {
		return fail("%v", err)
	}
	if released, err := ReleaseBeadClaim(ctx, target, releaseID, actor); err != nil || released {
		return fail("idempotent cleanup released=%v err=%v", released, err)
	}
	foreignAfter, err := os.ReadFile(foreignJSONL)
	if err != nil || !bytes.Equal(foreignAfter, exported) {
		return fail("foreign tracker export changed during target cleanup: err=%v", err)
	}
	if got, err := os.ReadFile(metadataPath); err != nil || !bytes.Equal(got, metadataBytes) {
		return fail("project database routing changed: %s err=%v", got, err)
	}
	if os.Getenv("BEADS_DB") != foreignDatabase {
		return fail("guarded mutation changed process environment")
	}
	return 0
}

func TestGuardedBeadMutationsRejectAbsentLocalTracker(t *testing.T) {
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	for _, dir := range []string{"", child, filepath.Join(parent, "missing")} {
		for name, mutate := range map[string]func() error{
			"claim": func() error {
				_, err := ClaimBead(t.Context(), dir, "binding-same", "Owner")
				return err
			},
			"assignment claim": func() error {
				_, err := ClaimBeadForAssignment(t.Context(), dir, "binding-same", "Owner")
				return err
			},
			"stale claim": func() error {
				_, err := ClaimStaleBeadForAssignment(t.Context(), dir, "binding-same", "Owner", time.Now())
				return err
			},
			"release": func() error {
				_, err := ReleaseBeadClaim(t.Context(), dir, "binding-same", "Owner")
				return err
			},
		} {
			if err := mutate(); err == nil || (!strings.Contains(err.Error(), "explicit project") && !strings.Contains(err.Error(), "local Beads") && !strings.Contains(err.Error(), "resolve Beads")) {
				t.Errorf("%s with project %q: err=%v, want local workspace refusal", name, dir, err)
			}
		}
	}
}

// corruptRealBRIssuesRootPage overwrites the issues table's b-tree root page
// with a bogus interior-page header so the next UPDATE against issues fails
// with SQLITE_CORRUPT ("database disk image is malformed (11)") — the exact
// live signature from #227 — while leaving the file header readable. It
// returns the offset and length of the damaged page for preservation checks.
func corruptRealBRIssuesRootPage(t *testing.T, databasePath string) (int64, int64) {
	t.Helper()
	return corruptRealBRBTreeRootPage(t, databasePath, "issues")
}

func corruptRealBRBTreeRootPage(t *testing.T, databasePath, name string) (int64, int64) {
	t.Helper()
	offset, pageSize, err := corruptRealBRBTreeRootPageErr(databasePath, name)
	if err != nil {
		t.Fatal(err)
	}
	return offset, pageSize
}

func corruptRealBRBTreeRootPageErr(databasePath, name string) (int64, int64, error) {
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)"))
	if err != nil {
		return 0, 0, fmt.Errorf("open Beads database for corruption setup: %w", err)
	}
	var rootPage int64
	var pageSize int64
	if err := database.QueryRow("SELECT rootpage FROM sqlite_master WHERE name = ?", name).Scan(&rootPage); err != nil {
		database.Close()
		return 0, 0, fmt.Errorf("resolve %s root page: %w", name, err)
	}
	if err := database.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		database.Close()
		return 0, 0, fmt.Errorf("resolve page size: %w", err)
	}
	if err := database.Close(); err != nil {
		return 0, 0, fmt.Errorf("close database before corruption: %w", err)
	}
	file, err := os.OpenFile(databasePath, os.O_RDWR, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("open database file for corruption: %w", err)
	}
	defer file.Close()
	garbage := append([]byte{0x05}, bytes.Repeat([]byte{0xFF}, 100)...)
	offset := (rootPage - 1) * pageSize
	if _, err := file.WriteAt(garbage, offset); err != nil {
		return 0, 0, fmt.Errorf("corrupt %s root page: %w", name, err)
	}
	return offset, pageSize, nil
}

// TestGuardedClaimRebuildsAndRetriesOnCorruption is the #227 regression
// guard: a corrupted beads SQLite index used to surface from the guarded
// CAS-claim as a permanent "database disk image is malformed (11)" assignment
// failure, stalling the self-feeder until a human ran `br sync --rebuild`.
// The claim paths now trigger recovery themselves and retry once, including
// the verified doctor fallback when br refuses a preservation check (#365).
func TestGuardedClaimRebuildsAndRetriesOnCorruption(t *testing.T) {
	t.Parallel()
	requireRealBR(t)

	t.Run("assignment claim recovers", func(t *testing.T) {
		t.Parallel()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		databasePath := realBRDatabasePath(t, dir)
		corruptRealBRIssuesRootPage(t, databasePath)

		claim, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "RecoveryActor")
		if err != nil {
			t.Fatalf("claim across corruption: %v", err)
		}
		if claim.ID != beadID || claim.Status != "in_progress" || claim.Actor != "RecoveryActor" {
			t.Fatalf("claim=%+v, want %s in_progress by RecoveryActor", claim, beadID)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "RecoveryActor")
	})

	t.Run("nonterminal claim recovers", func(t *testing.T) {
		t.Parallel()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		corruptRealBRIssuesRootPage(t, realBRDatabasePath(t, dir))

		ctx := assignmentstore.WithNonTerminalClaimGuard(t.Context())
		claim, err := ClaimBead(ctx, dir, beadID, "RecoveryActor")
		if err != nil || claim.ID != beadID || claim.Status != "in_progress" || claim.Actor != "RecoveryActor" {
			t.Fatalf("nonterminal claim=%+v error=%v", claim, err)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "RecoveryActor")
	})

	t.Run("claim release recovers", func(t *testing.T) {
		t.Parallel()
		dir := seedRealBRDir(t, "")
		beadID := createRealBRBeadWithArgs(t, dir, "release across corruption", "--status", "in_progress", "--assignee", "RecoveryActor", "--no-auto-import")
		databasePath := realBRDatabasePath(t, dir)
		corruptRealBRIssuesRootPage(t, databasePath)

		released, err := ReleaseBeadClaim(t.Context(), dir, beadID, "RecoveryActor")
		if err != nil {
			t.Fatalf("release across corruption: %v", err)
		}
		if !released {
			t.Fatal("release across corruption returned released=false")
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "open", "")
	})

	t.Run("claim release retains a different owner after recovery", func(t *testing.T) {
		t.Parallel()
		dir := seedRealBRDir(t, "")
		beadID := createRealBRBeadWithArgs(t, dir, "different owner across corruption", "--status", "in_progress", "--assignee", "OriginalActor", "--no-auto-import")
		corruptRealBRIssuesRootPage(t, realBRDatabasePath(t, dir))
		if released, err := ReleaseBeadClaim(t.Context(), dir, beadID, "OtherActor"); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
			t.Fatalf("different-owner release=%v error=%v", released, err)
		}
		assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "OriginalActor")
	})
}

func TestGuardedClaimCorruptionRecoveryPreservesJSONLAndGuards(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	dir, blockerID, deletedID := seedRealBRDirWithExportedTombstone(t)
	gatedID := createRealBRBeadWithArgs(t, dir, "operator approval survives corruption", "--labels", "operator-gated", "--no-auto-import", "--no-auto-flush")
	closedID := createRealBRBeadWithArgs(t, dir, "closed work survives corruption", "--status", "closed", "--no-auto-import", "--no-auto-flush")
	ownedID := createRealBRBeadWithArgs(t, dir, "ownership survives corruption", "--status", "in_progress", "--assignee", "OriginalOwner", "--no-auto-import", "--no-auto-flush")
	blockedID := createRealBRBeadWithArgs(t, dir, "dependency survives corruption", "--deps", "blocks:"+blockerID, "--no-auto-import")

	jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
	before, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatalf("read authoritative JSONL before corruption: %v", err)
	}
	databasePath := realBRDatabasePath(t, dir)
	corruptRealBRIssuesRootPage(t, databasePath)

	// A real guarded claim triggers repair, then must reevaluate the operator
	// gate. No legitimate mutation or export should occur on this path.
	if _, err := ClaimBeadForAssignment(t.Context(), dir, gatedID, "RecoveryActor"); !errors.Is(err, ErrBeadAssignmentIneligible) {
		t.Fatalf("claim after recovery error=%v, want operator-gate refusal", err)
	}
	for _, test := range []struct {
		name     string
		id       string
		status   string
		assignee string
		wantErr  error
	}{
		{name: "operator gate", id: gatedID, status: "open", wantErr: ErrBeadAssignmentIneligible},
		{name: "closed", id: closedID, status: "closed", wantErr: ErrBeadAssignmentIneligible},
		{name: "tombstone", id: deletedID, status: "tombstone", wantErr: ErrBeadAssignmentIneligible},
		{name: "different owner", id: ownedID, status: "in_progress", assignee: "OriginalOwner", wantErr: ErrBeadAlreadyClaimed},
		{name: "unresolved dependency", id: blockedID, status: "open", wantErr: ErrBeadAssignmentIneligible},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ClaimBeadForAssignment(t.Context(), dir, test.id, "RecoveryActor"); !errors.Is(err, test.wantErr) {
				t.Fatalf("claim after recovery error=%v, want %v", err, test.wantErr)
			}
			assertAssignmentClaimDatabaseState(t, databasePath, test.id, test.status, test.assignee)
		})
	}
	if released, err := ReleaseBeadClaim(t.Context(), dir, ownedID, "RecoveryActor"); !errors.Is(err, ErrBeadClaimReleaseBlocked) || released {
		t.Fatalf("different-owner release after recovery=%v error=%v", released, err)
	}
	assertAssignmentClaimDatabaseState(t, databasePath, ownedID, "in_progress", "OriginalOwner")
	after, err := os.ReadFile(jsonlPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("recovery or refused claims changed authoritative JSONL: error=%v", err)
	}
}

func TestGuardedClaimCorruptionRecoveryRejectsInvalidJSONL(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 1)
	beadID := ids[0]
	databasePath := realBRDatabasePath(t, dir)
	jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
	invalidJSONL := []byte("{invalid authoritative JSONL}\n")
	if err := os.WriteFile(jsonlPath, invalidJSONL, 0o600); err != nil {
		t.Fatalf("write invalid JSONL fixture: %v", err)
	}
	pageOffset, pageSize := corruptRealBRIssuesRootPage(t, databasePath)
	damagedDatabase, err := os.ReadFile(databasePath)
	if err != nil {
		t.Fatalf("read damaged database before recovery: %v", err)
	}

	if claim, err := ClaimBeadForAssignment(t.Context(), dir, beadID, "RecoveryActor"); err == nil {
		t.Fatalf("claim=%+v, want recovery to refuse invalid authoritative JSONL", claim)
	}
	after, err := os.ReadFile(jsonlPath)
	if err != nil || !bytes.Equal(invalidJSONL, after) {
		t.Fatalf("failed recovery changed authoritative JSONL: error=%v", err)
	}
	afterDatabase, err := os.ReadFile(databasePath)
	pageEnd := pageOffset + pageSize
	// Opening the database and running doctor may update SQLite bookkeeping.
	// The damaged issues page itself must survive a refused import; replacing
	// the file with an empty database would discard the remaining evidence.
	if err != nil || int64(len(afterDatabase)) < pageEnd ||
		!bytes.Equal(damagedDatabase[pageOffset:pageEnd], afterDatabase[pageOffset:pageEnd]) {
		t.Fatalf("failed recovery changed damaged issues-page evidence: error=%v", err)
	}
}

func TestReadForMutationContextRecoversRealCorruptedRead(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	t.Run("ordinary read remains read only and executing preflight repairs", func(t *testing.T) {
		t.Parallel()
		dir := seedRealBRDir(t, "")
		beadID := createRealBRBeadWithArgs(t, dir, "operator approval required after read recovery", "--labels", "operator-gated")
		databasePath := realBRDatabasePath(t, dir)
		jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
		beforeJSONL := realBRRecoveryBytes(t, jsonlPath)
		offset, size := corruptRealBRIssuesRootPage(t, databasePath)
		damaged := realBRRecoveryBytes(t, databasePath)
		ctx, calls := traceRealBRRecovery(t, t.Context(), "")

		if _, err := GetBeadAssignmentDetailsContext(ctx, dir, beadID); err == nil || !isBeadsReadCorruptionError(err) {
			t.Fatalf("ordinary details error=%v, want structured database corruption", err)
		}
		unchanged := realBRRecoveryBytes(t, databasePath)
		if int64(len(unchanged)) < offset+size || !bytes.Equal(damaged[offset:offset+size], unchanged[offset:offset+size]) {
			t.Fatal("ordinary details read repaired the damaged issues page")
		}
		if commands := readRealBRRecoveryCalls(t, calls); strings.Contains(commands, "sync") || strings.Contains(commands, "doctor") {
			t.Fatalf("ordinary read invoked recovery: %s", commands)
		}

		reads := 0
		details, err := ReadForMutationContext(ctx, dir, func() (*BeadAssignmentDetails, error) {
			reads++
			return GetBeadAssignmentDetailsContext(ctx, dir, beadID)
		})
		if err != nil || details == nil || details.Status != "open" || reads != 2 {
			t.Fatalf("details=%+v error=%v reads=%d, want fresh open evidence after one retry", details, err, reads)
		}
		if _, err := ClaimBeadForAssignment(ctx, dir, beadID, "ReadRecoveryActor"); !errors.Is(err, ErrBeadAssignmentIneligible) {
			t.Fatalf("claim after read recovery error=%v, want preserved operator gate", err)
		}
		commands := readRealBRRecoveryCalls(t, calls)
		if strings.Count(commands, "sync --import-only --rebuild --json") != 1 || strings.Count(commands, "doctor --repair --json") != 1 {
			t.Fatalf("expected exactly one rebuild and doctor repair: %s", commands)
		}
		if !bytes.Equal(beforeJSONL, realBRRecoveryBytes(t, jsonlPath)) {
			t.Fatal("read recovery or refused claim changed authoritative JSONL")
		}
	})
	t.Run("invalid JSONL stops before rereading", func(t *testing.T) {
		t.Parallel()
		defer acquireLightRealBRSlot()()
		dir, ids := seedRealBRDirWithOpenBeads(t, 1)
		beadID := ids[0]
		databasePath := realBRDatabasePath(t, dir)
		jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
		invalid := []byte("{invalid authoritative JSONL}\n")
		if err := os.WriteFile(jsonlPath, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		offset, size := corruptRealBRIssuesRootPage(t, databasePath)
		damaged := realBRRecoveryBytes(t, databasePath)
		reads := 0
		_, err := ReadForMutationContext(t.Context(), dir, func() (*BeadAssignmentDetails, error) {
			reads++
			return GetBeadAssignmentDetailsContext(t.Context(), dir, beadID)
		})
		if err == nil || reads != 1 {
			t.Fatalf("error=%v reads=%d, want invalid source refused before retry", err, reads)
		}
		if !bytes.Equal(invalid, realBRRecoveryBytes(t, jsonlPath)) {
			t.Fatal("failed read recovery changed invalid authoritative JSONL")
		}
		after := realBRRecoveryBytes(t, databasePath)
		if int64(len(after)) < offset+size || !bytes.Equal(damaged[offset:offset+size], after[offset:offset+size]) {
			t.Fatal("failed read recovery discarded damaged issues-page evidence")
		}
	})
}

// traceRealBRRecovery delegates to the installed br, except for an optional
// doctor interception used to test failures at that process boundary.
func traceRealBRRecovery(t *testing.T, parent context.Context, doctorScript string, extraEnv ...string) (context.Context, string) {
	t.Helper()
	if sharedTraceRealBRPath == "" {
		t.Fatal("shared trace br stub was not initialized by TestMain")
	}
	realBR, err := exec.LookPath("br")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	calls := filepath.Join(stateDir, "calls")
	env := make([]string, 0, len(extraEnv)+3)
	env = append(env,
		"NTM_TEST_TRACE_REAL_BR="+realBR,
		"NTM_TEST_TRACE_CALLS="+calls,
	)
	if doctorScript != "" {
		hookPath := filepath.Join(stateDir, "doctor-hook.sh")
		if err := os.WriteFile(hookPath, []byte(doctorScript+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "NTM_TEST_TRACE_DOCTOR_HOOK="+hookPath)
	} else {
		env = append(env, "NTM_TEST_TRACE_DOCTOR_HOOK=")
	}
	env = append(env, extraEnv...)
	ctx := context.WithValue(parent, brCommandOverrideKey{}, brCommandOverride{
		binary: sharedTraceRealBRPath,
		env:    env,
	})
	return ctx, calls
}

func readRealBRRecoveryCalls(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func realBRRecoveryBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A source import may intentionally omit a local tombstone while leaving the
// deletion in SQLite. Use real br to establish that clean, non-dirty state.
func omitRealBRJSONLRow(t *testing.T, path, id string) []byte {
	t.Helper()
	var result []string
	omitted := 0
	for _, line := range strings.Split(string(realBRRecoveryBytes(t, path)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		if row.ID == id {
			omitted++
		} else {
			result = append(result, line)
		}
	}
	if omitted != 1 {
		t.Fatalf("omitted %d JSONL rows for %s, want one", omitted, id)
	}
	return []byte(strings.Join(result, "\n") + "\n")
}

func TestGuardedClaimRecoveryPreservesExportedTombstone(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	dir, beadID, deletedID := seedRealBRDirWithExportedTombstone(t)
	databasePath := realBRDatabasePath(t, dir)
	corruptRealBRIssuesRootPage(t, databasePath)
	ctx, calls := traceRealBRRecovery(t, t.Context(), "")
	if _, err := ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor"); err != nil {
		t.Fatalf("claim with exported tombstone: %v", err)
	}
	assertAssignmentClaimDatabaseState(t, databasePath, deletedID, "tombstone", "")
	assertRealBRStatusAndAssignee(t, dir, beadID, "in_progress", "RecoveryActor")
	if count := strings.Count(readRealBRRecoveryCalls(t, calls), "doctor --repair --json"); count != 1 {
		t.Fatalf("doctor invoked %d times, want one", count)
	}
}

func TestGuardedClaimRecoveryRefusesUnreadableUnflushedState(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	for _, mutation := range []string{"edit", "creation", "deletion"} {
		mutation := mutation
		t.Run("pending "+mutation, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir, ids := seedRealBRDirWithOpenBeads(t, 2)
			beadID, pendingID := ids[0], ids[1]
			switch mutation {
			case "edit":
				runRealBR(t, dir, "update", pendingID, "--title", "unflushed title", "--no-auto-import", "--no-auto-flush", "--json")
			case "creation":
				runRealBR(t, dir, "create", "--title", "unflushed creation", "--no-auto-import", "--no-auto-flush", "--json")
			case "deletion":
				runRealBR(t, dir, "delete", pendingID, "--force", "--no-auto-import", "--no-auto-flush", "--json")
			}
			databasePath := realBRDatabasePath(t, dir)
			corruptRealBRIssuesRootPage(t, databasePath)
			jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
			beforeDB, beforeJSONL := realBRRecoveryBytes(t, databasePath), realBRRecoveryBytes(t, jsonlPath)
			ctx, calls := traceRealBRRecovery(t, t.Context(), "")
			if _, err := ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor"); err == nil || !strings.Contains(err.Error(), "preservation") {
				t.Fatalf("claim with unreadable unflushed %s error=%v, want preservation refusal", mutation, err)
			}
			if strings.Contains(readRealBRRecoveryCalls(t, calls), "doctor") {
				t.Fatal("unsafe preservation refusal invoked doctor")
			}
			if !bytes.Equal(beforeDB, realBRRecoveryBytes(t, databasePath)) || !bytes.Equal(beforeJSONL, realBRRecoveryBytes(t, jsonlPath)) {
				t.Fatal("preservation refusal changed the database or JSONL")
			}
		})
	}
}

func TestGuardedClaimRecoveryRefusesCleanOmittedTombstone(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	baseDir, beadID, deletedID := seedRealBRDirWithExportedTombstone(t)
	baseJSONL := filepath.Join(baseDir, ".beads", "issues.jsonl")
	if err := os.WriteFile(baseJSONL, omitRealBRJSONLRow(t, baseJSONL, deletedID), 0600); err != nil {
		t.Fatal(err)
	}
	runRealBR(t, baseDir, "sync", "--import-only", "--json")
	baseDB := realBRDatabasePath(t, baseDir)
	assertAssignmentClaimDatabaseState(t, baseDB, deletedID, "tombstone", "")
	baseConn, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(baseDB, "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	var dirty int
	if err := baseConn.QueryRow("SELECT COUNT(*) FROM dirty_issues").Scan(&dirty); err != nil {
		baseConn.Close()
		t.Fatal(err)
	}
	var rootPage, pageSize int64
	if err := baseConn.QueryRow("SELECT rootpage FROM sqlite_master WHERE name = 'idx_issues_tombstone'").Scan(&rootPage); err != nil {
		baseConn.Close()
		t.Fatal(err)
	}
	if err := baseConn.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		baseConn.Close()
		t.Fatal(err)
	}
	if err := baseConn.Close(); err != nil {
		t.Fatal(err)
	}
	if dirty != 0 {
		t.Fatalf("fixture has %d dirty rows", dirty)
	}
	omittedSeedEntries, err := snapshotRealBRDirTree(baseDir)
	if err != nil {
		t.Fatalf("snapshot omitted-tombstone fixture: %v", err)
	}

	for _, staleIndex := range []bool{false, true} {
		staleIndex := staleIndex
		name := "intact tombstone indexes"
		if staleIndex {
			name = "stale tombstone index"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			defer acquireLightRealBRSlot()()
			dir := t.TempDir()
			materializeRealBRDirTree(t, dir, omittedSeedEntries)
			jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
			databasePath := realBRDatabasePath(t, dir)
			if staleIndex {
				// An intact full status index still sees the tombstone, but a
				// stale partial index advertises zero cells. Neither alone is proof.
				file, err := os.OpenFile(databasePath, os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, writeErr := file.WriteAt([]byte{0, 0}, (rootPage-1)*pageSize+3)
				closeErr := file.Close()
				if writeErr != nil || closeErr != nil {
					t.Fatalf("stale index: write=%v close=%v", writeErr, closeErr)
				}
			}
			corruptRealBRIssuesRootPage(t, databasePath)
			beforeDB, beforeJSONL := realBRRecoveryBytes(t, databasePath), realBRRecoveryBytes(t, jsonlPath)
			ctx, calls := traceRealBRRecovery(t, t.Context(), "")
			_, err := ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor")
			if err == nil || !strings.Contains(err.Error(), "tombstone") {
				t.Fatalf("omitted tombstone claim error=%v", err)
			}
			if staleIndex && !strings.Contains(err.Error(), "tombstone indexes disagree") {
				t.Fatalf("stale index was not detected: %v", err)
			}
			if strings.Contains(readRealBRRecoveryCalls(t, calls), "doctor") {
				t.Fatal("omitted tombstone invoked doctor")
			}
			if !bytes.Equal(beforeDB, realBRRecoveryBytes(t, databasePath)) || !bytes.Equal(beforeJSONL, realBRRecoveryBytes(t, jsonlPath)) {
				t.Fatal("omitted tombstone refusal changed the database or JSONL")
			}
		})
	}
}

func TestGuardedClaimRebuildPreservesReadableUnflushedState(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	dir, ids := seedRealBRDirWithOpenBeads(t, 2)
	beadID, editedID := ids[0], ids[1]
	deletedID := createRealBRBeadWithArgs(t, dir, "pending deletion", "--no-auto-import")
	runRealBR(t, dir, "update", editedID, "--title", "unflushed title", "--no-auto-import", "--no-auto-flush", "--json")
	runRealBR(t, dir, "delete", deletedID, "--force", "--no-auto-import", "--no-auto-flush", "--json")
	databasePath := realBRDatabasePath(t, dir)
	// Corrupt a derived event index, leaving issues and dirty markers readable.
	corruptRealBRBTreeRootPage(t, databasePath, "idx_events_issue")
	ctx, calls := traceRealBRRecovery(t, t.Context(), "")
	if _, err := ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor"); err != nil {
		t.Fatal(err)
	}
	assertAssignmentClaimDatabaseState(t, databasePath, deletedID, "tombstone", "")
	var rows []struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(runRealBR(t, dir, "show", editedID, "--json"), &rows); err != nil || len(rows) != 1 || rows[0].Title != "unflushed title" {
		t.Fatalf("pending title lost: rows=%+v error=%v", rows, err)
	}
	commands := readRealBRRecoveryCalls(t, calls)
	if !strings.Contains(commands, "sync --import-only --rebuild --json") || strings.Contains(commands, "doctor") {
		t.Fatalf("readable pending state should use primary rebuild only: %s", commands)
	}
}

func TestGuardedClaimRecoveryRejectsUnverifiedDoctorRepair(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	defer acquireLightRealBRSlot()()
	dir, ids := seedRealBRDirWithOpenBeads(t, 1)
	beadID := ids[0]
	databasePath := realBRDatabasePath(t, dir)
	corruptRealBRIssuesRootPage(t, databasePath)
	jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
	beforeDB, beforeJSONL := realBRRecoveryBytes(t, databasePath), realBRRecoveryBytes(t, jsonlPath)
	ctx, calls := traceRealBRRecovery(t, t.Context(), `printf '%s\n' '{"code":"fix_partial","exit_code":2,"repaired":true,"database_verified":false}'
exit 2`)
	if _, err := ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor"); err == nil || !strings.Contains(err.Error(), "doctor") {
		t.Fatalf("unverified repair accepted: %v", err)
	}
	commands := strings.Split(strings.TrimSpace(readRealBRRecoveryCalls(t, calls)), "\n")
	if !strings.Contains(commands[len(commands)-1], "doctor --repair --json") {
		t.Fatalf("operation continued after unverified repair: %v", commands)
	}
	if !bytes.Equal(beforeDB, realBRRecoveryBytes(t, databasePath)) || !bytes.Equal(beforeJSONL, realBRRecoveryBytes(t, jsonlPath)) {
		t.Fatal("unverified repair changed the database or JSONL")
	}
}

func TestGuardedClaimRecoveryRejectsTombstoneLostDuringDoctor(t *testing.T) {
	t.Parallel()
	requireRealBR(t)
	sourceJSONL, beadID, deletedID := sharedExportedTombstoneJSONL(t)
	dir := seedRealBRDir(t, "")
	jsonlPath := filepath.Join(dir, ".beads", "issues.jsonl")
	if err := os.WriteFile(jsonlPath, sourceJSONL, 0600); err != nil {
		t.Fatal(err)
	}
	runRealBR(t, dir, "sync", "--import-only", "--json")
	databasePath := realBRDatabasePath(t, dir)
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	var history int
	if err := database.QueryRow("SELECT COUNT(*) FROM events WHERE issue_id = ?", deletedID).Scan(&history); err != nil {
		database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if history != 0 {
		t.Fatalf("fixture tombstone has %d local history rows", history)
	}
	changedSource := filepath.Join(t.TempDir(), "changed.jsonl")
	if err := os.WriteFile(changedSource, omitRealBRJSONLRow(t, jsonlPath, deletedID), 0600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(t.TempDir(), "doctor.json")
	corruptRealBRIssuesRootPage(t, databasePath)
	ctx, calls := traceRealBRRecovery(t, t.Context(), `cp "$NTM_TEST_CHANGED_JSONL" "$NTM_TEST_JSONL"
"$real_br" "$@" > "$NTM_TEST_DOCTOR_REPORT"
result=$?
cat "$NTM_TEST_DOCTOR_REPORT"
exit "$result"`,
		"NTM_TEST_CHANGED_JSONL="+changedSource,
		"NTM_TEST_JSONL="+jsonlPath,
		"NTM_TEST_DOCTOR_REPORT="+reportPath,
	)
	_, err = ClaimBeadForAssignment(ctx, dir, beadID, "RecoveryActor")
	if err == nil || !strings.Contains(err.Error(), "lost tombstone "+deletedID) {
		t.Fatalf("tombstone disappearance was not rejected: %v", err)
	}
	// This real doctor result passes structural validation; the repaired-state
	// check must catch the loss before any guarded retry writes the active row.
	if _, err := validateBeadsDoctorRepair(string(realBRRecoveryBytes(t, reportPath)), 2); err != nil {
		t.Fatalf("fixture did not exercise a structurally accepted doctor result: %v", err)
	}
	assertAssignmentClaimDatabaseState(t, databasePath, beadID, "open", "")
	commands := strings.Split(strings.TrimSpace(readRealBRRecoveryCalls(t, calls)), "\n")
	if !strings.Contains(commands[len(commands)-1], "doctor --repair --json") {
		t.Fatalf("guarded operation retried after tombstone loss: %v", commands)
	}
	for _, pattern := range []string{"*.verification-failed.json", "*.bak"} {
		paths, err := filepath.Glob(filepath.Join(dir, ".beads", ".br_recovery", pattern))
		if err != nil || len(paths) == 0 {
			t.Fatalf("repair evidence %q missing: paths=%v error=%v", pattern, paths, err)
		}
	}
}

func TestIsBeadsDBCorruptionError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"malformed image", fmt.Errorf("compare-and-set guarded Beads claim: database disk image is malformed (11)"), true},
		{"wrapped malformed schema", fmt.Errorf("outer: %w", errors.New("malformed database schema (users)")), true},
		{"not a database", errors.New("file is not a database"), true},
		{"free-page corruption class", errors.New("database corruption detected by pager"), true},
		{"already claimed", ErrBeadAlreadyClaimed, false},
		{"generic busy", errors.New("database is locked"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isBeadsDBCorruptionError(tc.err); got != tc.want {
				t.Fatalf("isBeadsDBCorruptionError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func assertRealBRStatusAndAssignee(t *testing.T, dir, beadID, wantStatus, wantAssignee string) {
	t.Helper()
	output := runRealBR(t, dir, "show", beadID, "--no-auto-import", "--no-auto-flush", "--json")
	var rows []struct {
		Status   string `json:"status"`
		Assignee string `json:"assignee"`
	}
	if err := json.Unmarshal(output, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("parse br show for %s: rows=%v error=%v output=%s", beadID, rows, err, output)
	}
	if rows[0].Status != wantStatus || rows[0].Assignee != wantAssignee {
		t.Fatalf("bead %s status=%q assignee=%q, want %q/%q", beadID, rows[0].Status, rows[0].Assignee, wantStatus, wantAssignee)
	}
}

func assertAssignmentClaimDatabaseState(t *testing.T, databasePath, beadID, wantStatus, wantAssignee string) {
	t.Helper()
	database, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(databasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
	if err != nil {
		t.Fatalf("open Beads database: %v", err)
	}
	defer database.Close()
	var status string
	var assignee sql.NullString
	if err := database.QueryRow("SELECT status, assignee FROM issues WHERE id = ?", beadID).Scan(&status, &assignee); err != nil {
		t.Fatalf("read assignment claim state for %s: %v", beadID, err)
	}
	if status != wantStatus || strings.TrimSpace(assignee.String) != wantAssignee {
		t.Fatalf("bead %s database status=%q assignee=%q, want %q/%q", beadID, status, assignee.String, wantStatus, wantAssignee)
	}
}

type realBRSeedEntry struct {
	rel  string
	dir  bool
	perm os.FileMode
	data []byte
}

type realBRSeed struct {
	once    sync.Once
	entries []realBRSeedEntry
	err     error
}

var realBRDirSeeds sync.Map // map[string]*realBRSeed

type realBROpenBeadLevel struct {
	once    sync.Once
	entries []realBRSeedEntry
	ids     []string
	err     error
}

var sharedRealBROpenBeadLevels [3]realBROpenBeadLevel // indexed by count 1..2

type realBRExportedTombstoneSeed struct {
	once      sync.Once
	entries   []realBRSeedEntry
	jsonl     []byte
	beadID    string
	deletedID string
	err       error
}

var sharedRealBRExportedTombstoneSeed realBRExportedTombstoneSeed

func ensureRealBRExportedTombstoneSeed(t *testing.T) *realBRExportedTombstoneSeed {
	t.Helper()
	sharedRealBRExportedTombstoneSeed.once.Do(func() {
		// Build directly on the empty br-init seed (rather than waiting for
		// levels 1 and 2 to flush) so tombstone tests do not sit behind a
		// multi-level serial chain.
		baseEntries, err := ensureRealBRBaseSeedEntries("")
		if err != nil {
			sharedRealBRExportedTombstoneSeed.err = err
			return
		}
		seedDir, err := os.MkdirTemp("", "ntm-br-tombstone-seed-*")
		if err != nil {
			sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("mkdir tombstone seed dir: %w", err)
			return
		}
		defer os.RemoveAll(seedDir)
		if err := materializeRealBRDirTreeErr(seedDir, baseEntries); err != nil {
			sharedRealBRExportedTombstoneSeed.err = err
			return
		}
		ids := make([]string, 0, 2)
		for i := 1; i <= 2; i++ {
			cmd := exec.Command("br", "create", "--title", "seeded test bead", "--type", "task", "--priority", "2", "--no-auto-import", "--no-auto-flush", "--json")
			cmd.Dir = seedDir
			cmd.Env = cleanRealBREnv()
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			if err != nil {
				sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("seed tombstone br create #%d: %w\nstdout:\n%s\nstderr:\n%s", i, err, output, stderr.Bytes())
				return
			}
			var created struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(output, &created); err != nil || created.ID == "" {
				sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("parse tombstone seed br create #%d: %v\n%s", i, err, output)
				return
			}
			ids = append(ids, created.ID)
		}
		beadID, deletedID := ids[0], ids[1]
		cmd := exec.Command("br", "delete", deletedID, "--force", "--no-auto-import", "--json")
		cmd.Dir = seedDir
		cmd.Env = cleanRealBREnv()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if output, err := cmd.Output(); err != nil {
			sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("seed br delete: %w\nstdout:\n%s\nstderr:\n%s", err, output, stderr.Bytes())
			return
		}
		entries, err := snapshotRealBRDirTree(seedDir)
		if err != nil {
			sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("snapshot tombstone seed: %w", err)
			return
		}
		jsonl, err := os.ReadFile(filepath.Join(seedDir, ".beads", "issues.jsonl"))
		if err != nil {
			sharedRealBRExportedTombstoneSeed.err = fmt.Errorf("read tombstone seed jsonl: %w", err)
			return
		}
		sharedRealBRExportedTombstoneSeed.entries = entries
		sharedRealBRExportedTombstoneSeed.jsonl = jsonl
		sharedRealBRExportedTombstoneSeed.beadID = beadID
		sharedRealBRExportedTombstoneSeed.deletedID = deletedID
	})
	if sharedRealBRExportedTombstoneSeed.err != nil {
		t.Fatalf("seedRealBRDirWithExportedTombstone: %v", sharedRealBRExportedTombstoneSeed.err)
	}
	return &sharedRealBRExportedTombstoneSeed
}

func seedRealBRDirWithExportedTombstone(t *testing.T) (dir, beadID, deletedID string) {
	t.Helper()
	seed := ensureRealBRExportedTombstoneSeed(t)
	dir = t.TempDir()
	materializeRealBRDirTree(t, dir, seed.entries)
	return dir, seed.beadID, seed.deletedID
}

func sharedExportedTombstoneJSONL(t *testing.T) (jsonl []byte, beadID, deletedID string) {
	t.Helper()
	seed := ensureRealBRExportedTombstoneSeed(t)
	return append([]byte(nil), seed.jsonl...), seed.beadID, seed.deletedID
}

// seedRealBRDirWithOpenBeads materializes an isolated workspace pre-populated
// with count (1..2) genuine br-created open beads (all sharing identical
// defaults so hash-parity tests can compare them directly). Each level builds
// directly from the br-init seed with --no-auto-flush on intermediate creates
// so levels 1 and 2 initialize concurrently with only one flush each.
func seedRealBRDirWithOpenBeads(t *testing.T, count int) (string, []string) {
	t.Helper()
	if count < 1 || count > 2 {
		t.Fatalf("seedRealBRDirWithOpenBeads: unsupported count %d", count)
	}
	entries, seedIDs := ensureRealBROpenBeadLevel(t, count)
	dir := t.TempDir()
	materializeRealBRDirTree(t, dir, entries)
	return dir, append([]string(nil), seedIDs...)
}

func ensureRealBROpenBeadLevel(t *testing.T, count int) ([]realBRSeedEntry, []string) {
	t.Helper()
	level := &sharedRealBROpenBeadLevels[count]
	level.once.Do(func() {
		baseEntries, err := ensureRealBRBaseSeedEntries("")
		if err != nil {
			level.err = err
			return
		}
		seedDir, err := os.MkdirTemp("", "ntm-br-open-seed-*")
		if err != nil {
			level.err = fmt.Errorf("mkdir open bead seed dir: %w", err)
			return
		}
		defer os.RemoveAll(seedDir)
		if err := materializeRealBRDirTreeErr(seedDir, baseEntries); err != nil {
			level.err = err
			return
		}
		ids := make([]string, 0, count)
		for i := 1; i <= count; i++ {
			args := []string{"create", "--title", "seeded test bead", "--type", "task", "--priority", "2", "--no-auto-import", "--json"}
			if i < count {
				args = append(args, "--no-auto-flush")
			}
			cmd := exec.Command("br", args...)
			cmd.Dir = seedDir
			cmd.Env = cleanRealBREnv()
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := cmd.Output()
			if err != nil {
				level.err = fmt.Errorf("seed br create #%d/%d: %w\nstdout:\n%s\nstderr:\n%s", i, count, err, output, stderr.Bytes())
				return
			}
			var created struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(output, &created); err != nil || created.ID == "" {
				level.err = fmt.Errorf("parse seed br create #%d/%d: %v\n%s", i, count, err, output)
				return
			}
			ids = append(ids, created.ID)
		}
		entries, err := snapshotRealBRDirTree(seedDir)
		if err != nil {
			level.err = fmt.Errorf("snapshot seed #%d: %w", count, err)
			return
		}
		level.entries = entries
		level.ids = ids
	})
	if level.err != nil {
		t.Fatalf("seedRealBRDirWithOpenBeads(%d): %v", count, level.err)
	}
	return level.entries, level.ids
}

func cleanRealBREnv() []string {
	blocked := map[string]bool{
		"BEADS_DIR":       true,
		"BEADS_DB":        true,
		"BD_DB":           true,
		"BD_DATABASE":     true,
		"BEADS_JSONL":     true,
		"BEADS_CACHE_DIR": true,
	}
	env := os.Environ()
	clean := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if blocked[key] {
			continue
		}
		clean = append(clean, kv)
	}
	return clean
}

func snapshotRealBRDirTree(root string) ([]realBRSeedEntry, error) {
	beadsDir := filepath.Join(root, ".beads")
	var entries []realBRSeedEntry
	err := filepath.WalkDir(beadsDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(beadsDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		perm := info.Mode().Perm()
		if d.IsDir() {
			entries = append(entries, realBRSeedEntry{rel: rel, dir: true, perm: perm | 0o700})
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		entries = append(entries, realBRSeedEntry{rel: rel, perm: perm | 0o600, data: data})
		return nil
	})
	return entries, err
}

func materializeRealBRDirTreeErr(dst string, entries []realBRSeedEntry) error {
	beadsDir := filepath.Join(dst, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		return fmt.Errorf("mkdir seeded .beads: %w", err)
	}
	for _, entry := range entries {
		target := filepath.Join(beadsDir, entry.rel)
		if entry.dir {
			if err := os.MkdirAll(target, entry.perm); err != nil {
				return fmt.Errorf("mkdir seeded %s: %w", entry.rel, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir parent for %s: %w", entry.rel, err)
		}
		if err := os.WriteFile(target, entry.data, entry.perm); err != nil {
			return fmt.Errorf("write seeded %s: %w", entry.rel, err)
		}
	}
	return nil
}

func materializeRealBRDirTree(t *testing.T, dst string, entries []realBRSeedEntry) {
	t.Helper()
	if err := materializeRealBRDirTreeErr(dst, entries); err != nil {
		t.Fatal(err)
	}
}

func ensureRealBRBaseSeedEntries(prefix string) ([]realBRSeedEntry, error) {
	actual, _ := realBRDirSeeds.LoadOrStore(prefix, &realBRSeed{})
	seed := actual.(*realBRSeed)
	seed.once.Do(func() {
		seedDir, err := os.MkdirTemp("", "ntm-br-base-seed-*")
		if err != nil {
			seed.err = fmt.Errorf("mkdir br seed dir: %w", err)
			return
		}
		defer os.RemoveAll(seedDir)
		args := []string{"init"}
		if prefix != "" {
			args = append(args, "--prefix", prefix)
		}
		args = append(args, "--quiet")
		cmd := exec.Command("br", args...)
		cmd.Dir = seedDir
		cmd.Env = cleanRealBREnv()
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if output, err := cmd.Output(); err != nil {
			seed.err = fmt.Errorf("br %s: %w\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, output, stderr.Bytes())
			return
		}
		seed.entries, seed.err = snapshotRealBRDirTree(seedDir)
	})
	if seed.err != nil {
		return nil, fmt.Errorf("seedRealBRDir(%q): %w", prefix, seed.err)
	}
	return seed.entries, nil
}

func seedRealBRDir(t *testing.T, prefix string) string {
	t.Helper()
	entries, err := ensureRealBRBaseSeedEntries(prefix)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	materializeRealBRDirTree(t, dir, entries)
	return dir
}

func requireRealBR(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("br"); err != nil {
		t.Skip("br is not installed")
	}
}

func runRealBR(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("br", args...)
	cmd.Dir = dir
	cmd.Env = cleanRealBREnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("br %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, output, stderr.Bytes())
	}
	return output
}

func createRealBRBeadWithArgs(t *testing.T, dir, title string, extraArgs ...string) string {
	t.Helper()
	args := make([]string, 0, 8+len(extraArgs))
	args = append(args, "create", "--title", title, "--type", "task", "--priority", "2", "--json")
	args = append(args, extraArgs...)
	output := runRealBR(t, dir, args...)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &created); err != nil {
		t.Fatalf("parse br create output: %v\n%s", err, output)
	}
	if created.ID == "" {
		t.Fatalf("br create returned no ID: %s", output)
	}
	return created.ID
}

func realBRDatabasePath(t *testing.T, dir string) string {
	t.Helper()
	metadataPath := filepath.Join(dir, ".beads", "metadata.json")
	if data, err := os.ReadFile(metadataPath); err == nil {
		var meta struct {
			Database string `json:"database"`
		}
		if json.Unmarshal(data, &meta) == nil && strings.TrimSpace(meta.Database) != "" {
			if filepath.IsAbs(meta.Database) {
				return meta.Database
			}
			return filepath.Join(dir, ".beads", meta.Database)
		}
	}
	return realBRDatabasePathViaBRInfo(t, dir)
}

func realBRDatabasePathViaBRInfo(t *testing.T, dir string) string {
	t.Helper()
	output := runRealBR(t, dir, "info", "--json", "--no-auto-import", "--no-auto-flush")
	var info beadsWorkspaceInfo
	if err := json.Unmarshal(output, &info); err != nil {
		t.Fatalf("parse br info output: %v\n%s", err, output)
	}
	if info.DatabasePath == "" {
		t.Fatalf("br info returned no database path: %s", output)
	}
	return info.DatabasePath
}

// TestComputeBeadsContentHashGolden pins the Go reimplementation to a hash
// produced by real br 0.2.19 (export_hashes row for a bead with title
// "repro", status open, priority 2, type task, created_by jemanuel, all
// other fields empty/false). If this breaks, the field order, length-prefix
// encoding, or reserved-slot layout has drifted from
// beads_rust/src/util/hash.rs and local finalization would write wrong
// hashes into the Beads DB.
func TestComputeBeadsContentHashGolden(t *testing.T) {
	t.Parallel()
	got := computeBeadsContentHash(
		"repro", "", "", "", "",
		"open", "2", "task",
		"", "", "jemanuel", "", "",
		false, false,
	)
	const want = "0f415f66b3f6f02a4c920709887383d7cbc8978a278494611a24c3e9a588a8c2"
	if got != want {
		t.Fatalf("computeBeadsContentHash = %s, want br-produced %s", got, want)
	}
}
