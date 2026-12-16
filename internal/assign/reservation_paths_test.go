package assign

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
)

// The bead description from ntm#336, generalized: inputs in a prose
// paragraph, outputs as backticked list items under an ownership heading.
const issue336Description = "Read README.md and docs/research-status.md.\n\n" +
	"## Owned outputs\n\n" +
	"- `docs/specification/work/inventory.md`\n" +
	"- `docs/evidence/inventory.md`\n\n" +
	"## Acceptance criteria\n\n" +
	"- Inventory the modules and cite evidence. Re-run tests/inventory_test.go.\n"

func sortedPaths(paths []string) []string {
	out := append([]string(nil), paths...)
	sort.Strings(out)
	return out
}

func ReservationPathsForBead(title, description string) []string {
	return ReservationPathsForProjectBead("", title, description)
}

func ReservationPathsForAssignment(title, description string) ([]string, error) {
	return ReservationPathsForProjectAssignment("", title, description)
}

func TestReservationPathsExcludeGitRefsBeforeClaimAndRecovery(t *testing.T) {
	const refs = "Compare origin/main against work/task-456.r1 and ./refs/heads/main. " +
		"Check `origin/work/task-123`, ./work/feature, ././origin/next and refs/tags/v1.2."
	const edits = "Edit docs/specification/work/inventory.md, pkg/refs/reader.go and originator/api.go."
	want := []string{"docs/specification/work/inventory.md", "pkg/refs/reader.go", "originator/api.go"}
	if got := ExtractFilePaths(refs, edits); !reflect.DeepEqual(got, want) {
		t.Fatalf("reservation scope = %q, want %q", got, want)
	}
	if _, err := ReservationPathsForAssignment(refs, ""); !errors.Is(err, ErrNoReservationPaths) {
		t.Fatalf("ref-only task would be claimed: %v", err)
	}
	if _, err := ReservationPathsForAssignment(edits, "## Owned files\n"+refs); !errors.Is(err, ErrOwnedSectionHasNoPaths) {
		t.Fatalf("ref-only ownership section authorized a lease: %v", err)
	}
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, "originator"), 0o755); err != nil {
		t.Fatalf("mkdir originator: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "originator", "lint"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write originator/lint: %v", err)
	}
	got := DiscoverReservationPaths(t.Context(), projectDir, assignment.ReservationRequest{BeadID: "task-refs", BeadTitle: refs},
		func(context.Context, string, string) (string, string, error) {
			return refs, edits + " Run originator/lint.", nil
		})
	wantWithScript := append(append([]string(nil), want...), "originator/lint")
	if !reflect.DeepEqual(got, wantWithScript) {
		t.Fatalf("recovered reservation scope = %q, want %q", got, wantWithScript)
	}
}

func TestReservationPathsForBeadUsesDeclaredOutputs(t *testing.T) {
	got := ReservationPathsForBead("Inventory modules and entry points", issue336Description)
	want := []string{"docs/evidence/inventory.md", "docs/specification/work/inventory.md"}
	if !reflect.DeepEqual(sortedPaths(got), want) {
		t.Fatalf("ReservationPathsForBead() = %v, want exactly the owned outputs %v", got, want)
	}
}

func TestReservationPathsForBeadSectionStyles(t *testing.T) {
	for _, tc := range []struct {
		name        string
		description string
		want        []string
	}{
		{
			name:        "label line",
			description: "Context in internal/old/legacy.go.\n\nFiles to modify:\n- internal/cli/assign.go\n- internal/bv/bv.go\n\nNotes:\n- see internal/old/other.go\n",
			want:        []string{"internal/bv/bv.go", "internal/cli/assign.go"},
		},
		{
			name:        "bold label",
			description: "Uses pkg/input.go.\n\n**Owned files**\n- `pkg/output.go`\n",
			want:        []string{"pkg/output.go"},
		},
		{
			name:        "two owned sections",
			description: "### Outputs\n- a/one.go\n### Inputs\n- a/in.go\n### Owned paths\n- a/two.go\n",
			want:        []string{"a/one.go", "a/two.go"},
		},
		{
			name:        "no declared section uses title and description",
			description: "Update `internal/api/server.go` and internal/api/routes.go",
			want:        []string{"internal/api/routes.go", "internal/api/server.go", "internal/title.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := "Refactor"
			if tc.name == "no declared section uses title and description" {
				title = "Refactor internal/title.go"
			}
			if got := sortedPaths(ReservationPathsForBead(title, tc.description)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ReservationPathsForBead() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReservationPathsForBeadDeclaredButEmptyFailsClosed(t *testing.T) {
	description := "Read internal/cli/assign.go.\n\n## Owned outputs\n\nTo be decided.\n"
	if got := ReservationPathsForBead("Fix internal/cli/assign.go", description); len(got) != 0 {
		t.Fatalf("ReservationPathsForBead() = %v; a declared ownership section with no paths must not fall back to inputs", got)
	}
}

func TestReservationPathsForAssignmentDoesNotWidenOwnedPatterns(t *testing.T) {
	owned := []string{
		".github/workflows/check.yml",
		"internal/cli/*.go",
		"assets/v1.5/templates/page.html",
		"templates/partials/header.*.html",
		"configs/env/.env-local",
	}
	description := "Read outside/input.md.\n\n## Owned outputs\n- `" + strings.Join(owned, "`\n- `") + "`"
	got, err := ReservationPathsForAssignment("Edit owned files", description)
	if err != nil || !reflect.DeepEqual(sortedPaths(got), sortedPaths(owned)) {
		t.Fatalf("reservation scope = %v, %v; want exactly %v", got, err, owned)
	}
}

func TestExtractFilePathsBacktickedAndNoFilenamePrefixGlobs(t *testing.T) {
	got := ExtractFilePaths("", "Read README.md and docs/research-status.md, then edit `docs/specification/work/inventory.md` and `.github/ci.yml`.")
	for _, want := range []string{"README.md", "docs/research-status.md", "docs/specification/work/inventory.md", ".github/ci.yml"} {
		found := false
		for _, p := range got {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %q in %v", want, got)
		}
	}
	for _, p := range got {
		switch p {
		case "docs/research-status/**/*", "docs/specification/work/inventory/**/*":
			t.Errorf("file name became a directory glob: %q (all: %v)", p, got)
		}
	}

	// Bare directory names and slash-prose must NOT widen into recursive tree globs (#420).
	dirs := ExtractFilePaths("", "Move commands to internal/cli. Touch `pkg/api` and `internal/cli/` too.")
	if len(dirs) != 0 {
		t.Errorf("bare directory mentions widened into reservation globs: %v", dirs)
	}
}

// ntm#420 follow-up: trailing-slash directories, bare directory names, prose
// slash pairs, and broad recursive tree globs quoted in prose must not become
// whole-tree exclusive leases, while explicit files, filename-scoped globs,
// verified extensionless regular files, and explicit owned-output globs stay intact.
func TestReservationPathsAvoidDirectoryWideningAndProseGlobs(t *testing.T) {
	t.Parallel()
	const repro = "Move files from `Sources/CaptureApp/` to `Tools/ResearchApp/`. " +
		"Check `Sources/AppCore`, `app/engine`, `dry-run/real`, `read/write`, `fleet/skill`, `gate/destructive`, " +
		"`Sources/*`, `Sources/**`, `Sources/**/*`, and `Sources/AppCore/**/*.swift`. " +
		"Edit `Package.swift`, `Sources/Engine/Kernel.swift`, `fixtures/*.json`, and `**/*.test.go`."

	wantWithoutProject := []string{
		"**/*.test.go",
		"Package.swift",
		"Sources/Engine/Kernel.swift",
		"fixtures/*.json",
	}
	if got := sortedPaths(ExtractFilePaths("", repro)); !reflect.DeepEqual(got, wantWithoutProject) {
		t.Fatalf("ExtractFilePaths(repro) = %v, want %v", got, wantWithoutProject)
	}

	projectDir := t.TempDir()
	for _, dir := range []string{
		"Sources/AppCore",
		"Sources/CaptureApp",
		"Sources/AppCore.framework",
		"scripts",
	} {
		if err := os.MkdirAll(filepath.Join(projectDir, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(projectDir, "scripts", "lint-check"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write scripts/lint-check: %v", err)
	}

	withScript := repro + " Run `scripts/lint-check` and inspect `Sources/AppCore.framework`."
	got, err := ReservationPathsForProjectAssignment(projectDir, "", withScript)
	if err != nil {
		t.Fatalf("ReservationPathsForProjectAssignment() unexpected error: %v", err)
	}
	wantWithProject := []string{
		"**/*.test.go",
		"Package.swift",
		"Sources/Engine/Kernel.swift",
		"fixtures/*.json",
		"scripts/lint-check",
	}
	if !reflect.DeepEqual(sortedPaths(got), wantWithProject) {
		t.Fatalf("ReservationPathsForProjectAssignment() = %v, want %v", got, wantWithProject)
	}

	// Directories and prose slash pairs alone must refuse assignment unclaimed.
	if paths, err := ReservationPathsForProjectAssignment(projectDir, "Move Sources/CaptureApp/ to Tools/ResearchApp/",
		"Review Sources/AppCore, app/engine, dry-run/real, Sources/**/*, and Sources/AppCore/**/*.swift."); !errors.Is(err, ErrNoReservationPaths) || len(paths) != 0 {
		t.Fatalf("directory/prose-only bead: got paths=%v err=%v, want ErrNoReservationPaths", paths, err)
	}

	// Explicit ## Owned outputs sections may still declare scoped recursive globs
	// while still refusing bare directories and non-existent slash-prose.
	ownedDesc := "Context mentions Sources/**/* and dry-run/real.\n\n" +
		"## Owned outputs\n" +
		"- `Sources/AppCore/**/*.swift`\n" +
		"- `scripts/lint-check`\n" +
		"- `Sources/AppCore`\n" +
		"- `Sources/CaptureApp/`\n"
	ownedGot, err := ReservationPathsForProjectAssignment(projectDir, "Update AppCore", ownedDesc)
	if err != nil {
		t.Fatalf("ReservationPathsForProjectAssignment(owned) error: %v", err)
	}
	wantOwned := []string{"Sources/AppCore/**/*.swift", "scripts/lint-check"}
	if !reflect.DeepEqual(sortedPaths(ownedGot), wantOwned) {
		t.Fatalf("owned section scope = %v, want %v", ownedGot, wantOwned)
	}
}

// ntm#371: URL paths, parent escapes and bare wildcards are never project
// files, and Agent Mail refuses the whole request if one is sent.
func TestExtractFilePathsDropsPatternsAgentMailRefuses(t *testing.T) {
	got := ExtractFilePaths("Wire `/IRRIS.asmx` entries",
		"Entries for `/IRRIS.asmx` (non-credential args) and GET /api/v1/foo.json.\n"+
			"Compare ../shared/config.toml and `/srv/app/*.go`; see `**/*` and ** here.\n"+
			"Edit internal/soap/irris.go.")
	if want := []string{"internal/soap/irris.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractFilePaths() = %v, want %v", got, want)
	}
}

// ntm#371: Agent Mail also refuses a wildcard pattern of two characters or
// fewer and one that matches everything once "." segments are dropped, so
// "A* search", a `.*` regex or `./*` must not reach the request either.
func TestExtractFilePathsDropsShortAndDotWildcards(t *testing.T) {
	got := ExtractFilePaths("Implement A* pathfinding",
		"Use A* with a heuristic, match names against `.*`, and clear `./*` first.\n"+
			"Edit internal/nav/astar.go.")
	if want := []string{"internal/nav/astar.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ExtractFilePaths() = %v, want %v", got, want)
	}
}

// GH#371: endpoint paths and other absolute references in prose are not
// project-relative reservation patterns. Reject the whole reference without
// reinterpreting a suffix as a file, while retaining the real edit surface.
func TestExtractFilePathsRejectsAbsoluteReferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		text string
		want []string
	}{
		{
			name: "SOAP endpoint",
			text: "Entries for `/IRRIS.asmx` (non-credential args):",
		},
		{
			name: "API endpoint and directory",
			text: "GET `/api/v1/foo.json` and POST /api/v1/tasks",
		},
		{
			name: "absolute files and dotfiles",
			text: "Read /tmp/output.json and `/etc/config.yaml` and `/.env`.",
		},
		{
			name: "absolute globs",
			text: "Routes `/api/**/*.json`, `/*.go`, and /var/log/*",
		},
		{
			name: "full URLs",
			text: "See https://example.test/api/foo.json and [docs](https://example.test/api/bar.json), or `file:///tmp/output.json`.",
		},
		{
			name: "scheme-relative URLs",
			text: "See `//example.test/api/foo.json` and //example.test/api/*.json",
		},
		{
			name: "Windows paths",
			text: "Read `C:/project/client.go`, `C:/project/*.go`, `C:\\project\\client.go`, and `\\\\server\\share\\client.go`.",
		},
		{
			name: "mixed endpoints and project files",
			text: "For `/IRRIS.asmx` and `/api/v1/foo.json`, update `src/soap/client.go`, fixtures/*.json, .env.local, and internal/api.",
			want: []string{".env.local", "fixtures/*.json", "src/soap/client.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, input := range []struct{ title, description string }{
				{title: tc.text},
				{description: tc.text},
			} {
				if got := sortedPaths(ExtractFilePaths(input.title, input.description)); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("ExtractFilePaths(%q, %q) = %v, want %v", input.title, input.description, got, tc.want)
				}
			}
		})
	}
}

func TestReservationPathsForAssignmentEndpointsDoNotAuthorizeUnreservedWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		description string
		wantErr     error
	}{
		{
			name:        "only endpoints",
			description: "Implement `/IRRIS.asmx` and `/api/v1/foo.json`.",
			wantErr:     ErrNoReservationPaths,
		},
		{
			name:        "owned section with only endpoints",
			description: "Read src/soap/client.go.\n\n## Owned outputs\n- `/IRRIS.asmx`\n- `/api/v1/*.json`\n",
			wantErr:     ErrOwnedSectionHasNoPaths,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, err := ReservationPathsForAssignment("Implement service", tc.description)
			if len(paths) != 0 || !errors.Is(err, tc.wantErr) {
				t.Fatalf("ReservationPathsForAssignment() = %v, %v; want no paths and %v", paths, err, tc.wantErr)
			}
		})
	}
}

// Review of 89b32d9a: the owned section must not under-reserve when it has
// its own sub-labels, a path on the heading line, or a fenced snippet with
// "# comment" lines, and a bead whose files are only in prose still reserves
// them.
func TestReservationPathsForBeadDoesNotUnderReserve(t *testing.T) {
	for _, tc := range []struct {
		name        string
		description string
		want        []string
	}{
		{
			name:        "sub-labels inside a heading section",
			description: "Read internal/old/legacy.go.\n\n## Owned outputs\nPrimary:\n- internal/cli/assign.go\nTests:\n- internal/cli/assign_test.go\n\n## Notes\n- see internal/old/other.go\n",
			want:        []string{"internal/cli/assign.go", "internal/cli/assign_test.go"},
		},
		{
			name:        "deeper heading inside a heading section",
			description: "## Owned outputs\n- a/one.go\n### Tests\n- a/one_test.go\n## Inputs\n- a/in.go\n",
			want:        []string{"a/one.go", "a/one_test.go"},
		},
		{
			name:        "path on the heading line",
			description: "Read pkg/input.go.\n\n## Owned outputs: `pkg/output.go`\n\n## Acceptance\n- tests pass\n",
			want:        []string{"pkg/output.go"},
		},
		{
			name:        "fenced comment does not end the section",
			description: "## Owned outputs\n```sh\n# regenerate\nmake gen\n```\n- gen/out.go\n## Inputs\n- gen/in.go\n",
			want:        []string{"gen/out.go"},
		},
		{
			name:        "fenced comment does not open a section",
			description: "Edit internal/api/server.go.\n```sh\n# Output\necho hi\n```\n",
			want:        []string{"internal/api/server.go"},
		},
		{
			name:        "files only in prose",
			description: "The stall detector in internal/robot/tmux_adapter.go grades shells; fix it and extend internal/robot/is_working.go so the type survives.",
			want:        []string{"internal/robot/is_working.go", "internal/robot/tmux_adapter.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sortedPaths(ReservationPathsForBead("Refactor", tc.description)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ReservationPathsForBead() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeclaresOwnedPaths(t *testing.T) {
	if !DeclaresOwnedPaths("Read a.go.\n\n## Deliverables\n- A short report\n") {
		t.Fatal("a Deliverables heading is an owned section")
	}
	if DeclaresOwnedPaths("Read a.go and edit b.go.\n```\n# Outputs\n```\n") {
		t.Fatal("a heading inside a code fence is not an owned section")
	}
}

// The pre-claim resolution every reserving assignment surface shares
// (ntm#336): the description's owned outputs count, a pathless bead is refused
// with a next step, and a declared-but-empty owned section says so rather
// than claim the bead names no files.
func TestReservationPathsForAssignment(t *testing.T) {
	paths, err := ReservationPathsForAssignment("Inventory modules and entry points", issue336Description)
	want := []string{"docs/evidence/inventory.md", "docs/specification/work/inventory.md"}
	if err != nil || !reflect.DeepEqual(sortedPaths(paths), want) {
		t.Fatalf("ReservationPathsForAssignment() = %v, %v; want the owned outputs %v", paths, err, want)
	}

	if _, err := ReservationPathsForAssignment("Think about architecture", "Consider how it should evolve."); !errors.Is(err, ErrNoReservationPaths) {
		t.Fatalf("pathless bead: err = %v, want ErrNoReservationPaths", err)
	}
	if !strings.Contains(ErrNoReservationPaths.Error(), "--reserve-files=false") {
		t.Fatalf("ErrNoReservationPaths names no opt-out: %v", ErrNoReservationPaths)
	}

	_, err = ReservationPathsForAssignment("Write the report", "Read internal/robot/robot.go.\n\n## Deliverables\n- A short written report\n")
	if !errors.Is(err, ErrOwnedSectionHasNoPaths) {
		t.Fatalf("declared-but-empty owned section: err = %v, want ErrOwnedSectionHasNoPaths", err)
	}

	prose, err := ReservationPathsForAssignment("Stop grading shells", "The stall detector in internal/robot/tmux_adapter.go grades shells; fix it there.")
	if err != nil || !reflect.DeepEqual(prose, []string{"internal/robot/tmux_adapter.go"}) {
		t.Fatalf("prose-only paths = %v, err = %v; want the prose path reserved", prose, err)
	}
}

// Port-level discovery reads the live description, keeps the request title
// when it has one, and still finds title paths when the bead is unreadable.
func TestDiscoverReservationPaths(t *testing.T) {
	var readDir, readBead string
	read := func(_ context.Context, projectDir, beadID string) (string, string, error) {
		readDir, readBead = projectDir, beadID
		return "Live title in internal/live/title.go", issue336Description, nil
	}
	request := assignment.ReservationRequest{BeadID: "ntm-336", BeadTitle: "Inventory modules and entry points"}
	got := DiscoverReservationPaths(t.Context(), "/project", request, read)
	if want := []string{"docs/evidence/inventory.md", "docs/specification/work/inventory.md"}; !reflect.DeepEqual(sortedPaths(got), want) {
		t.Fatalf("DiscoverReservationPaths() = %v, want the live owned outputs %v", got, want)
	}
	if readDir != "/project" || readBead != "ntm-336" {
		t.Fatalf("read bead %q in %q, want ntm-336 in /project", readBead, readDir)
	}

	untitled := DiscoverReservationPaths(t.Context(), "/project", assignment.ReservationRequest{BeadID: "ntm-t"},
		func(context.Context, string, string) (string, string, error) {
			return "Fix internal/live/title.go", "", nil
		})
	if !reflect.DeepEqual(untitled, []string{"internal/live/title.go"}) {
		t.Fatalf("untitled request discovered %v, want the live title path", untitled)
	}

	unreadable := DiscoverReservationPaths(t.Context(), "/project", assignment.ReservationRequest{BeadID: "ntm-u", BeadTitle: "Fix internal/req/title.go"},
		func(context.Context, string, string) (string, string, error) {
			return "Ignored internal/ignored/title.go", "Ignored internal/ignored/body.go", errors.New("br unavailable")
		})
	if !reflect.DeepEqual(unreadable, []string{"internal/req/title.go"}) {
		t.Fatalf("unreadable bead discovered %v, want the request title path", unreadable)
	}

	if none := DiscoverReservationPaths(t.Context(), "", assignment.ReservationRequest{BeadID: "ntm-n", BeadTitle: "Think"}, read); len(none) != 0 {
		t.Fatalf("no project and a pathless title discovered %v, want nothing", none)
	}
}
