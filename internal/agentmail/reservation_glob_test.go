package agentmail

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReservationGlobOverlapAndConcreteMembership(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"src/*/main.go", "src/service/*.go", true},
		{"src/[α-γ]*.go", "src/β?.go", true},
		{"src/*/main.go", "src/service/*.rs", false},
		{"src/*.go", "src/deep/file.go", false},
		{"src/**/test.go", "src/deep/mytest.go", true}, // A literal reservation also covers its subtree.
	} {
		if got := ReservationPatternsOverlap(tc.a, tc.b, ""); got != tc.want {
			t.Errorf("overlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if ReservationCoversPath("src/**/test.go", "src/deep/mytest.go", "") {
		t.Fatal("a concrete basename suffix was mistaken for the reserved filename")
	}
}

func TestStagedReservationGlobPolicy(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, pattern, path string
		want                bool
	}{
		{"question wildcard", "src/?/main.go", "src/a/main.go", true},
		{"Unicode class", "src/[α-γ].go", "src/β.go", true},
		{"literal brackets", "src/file1.go", "src/file[1].go", false},
		{"escaped brackets", `src/file\[1].go`, "src/file[1].go", true},
		{"literal star", "src/a.go", "src/*.go", false},
		{"escaped star", `src/\*.go`, "src/*.go", true},
		{"recursive exact basename", "src/**/test.go", "src/deep/test.go", true},
		{"recursive wrong basename", "src/**/test.go", "src/deep/mytest.go", false},
		{"qualified star", "src/*.go", "src/nested/file.go", false},
		// The Python server's guard matches gitignore-style: a glob without
		// '/' names basenames at any depth (the Rust server: root entries
		// only). NTM covers what either server covers.
		{"unqualified glob names root entries", "main*.go", "main_test.go", true},
		{"unqualified glob reaches any depth", "main*.go", "src/nested/main_test.go", true},
		{"dot-slash glob stays at the root", "./main*.go", "src/nested/main_test.go", false},
		{"bare recursive glob covers everything", "**", "src/nested/main_test.go", true},
		// Committing src/file.go replaces the directory holding the
		// reserved path; Agent Mail's own guard reports it.
		{"path holding a reserved path", "src/file.go/child", "src/file.go", true},
		{"directory of a recursive glob", "modules/submod/**", "modules/submod", true},
		{"reserved directory", "src", "src/file.go", true},
		{"glob characters in a reserved filename", "app/[slug]/page.tsx", "app/[slug]/page.tsx", true},
		{"glob characters in a reserved directory", "app/[slug]", "app/[slug]/page.tsx", true},
		// Agent Mail trims patterns when it grants them, so a reservation
		// asked for with whitespace is stored without it; a path is also
		// checked without its surrounding whitespace.
		{"leading space: trimmed pattern, path also trimmed", " src/*.go", " src/file.go", true},
		{"trailing space: trimmed pattern, path also trimmed", "*.go ", "file.go ", true},
		{"whitespace aliases as Agent Mail trims it", "src/file.go", " src/file.go ", true},
		// Whitespace is part of a filename: the path as written is checked
		// too (bd-m85oy S2-F7).
		{"a blank filename is a root entry", "**", " ", true},
		{"a leading-space directory stays relative", ".", " /x", true},
		{"a class naming a space-led directory", "[ ]src/**", " src/file.go", true},
		{"malformed is uncertain", "src/[", "unrelated/file.go", true},
		{"absolute inside the project", "/project/src/*.go", "src/file.go", true},
		{"absolute outside the project", "/elsewhere/src/*.go", "src/file.go", false},
		{"dot-slash prefix", "./src/file.go", "src/file.go", true},
		{"project root", "/project", "src/file.go", true},
		{"dot-slash project root", "./", "src/file.go", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reservations := []FileReservation{{ID: 42, AgentName: "OtherAgent", PathPattern: tc.pattern,
				Exclusive: true, ExpiresTS: FlexTime{Time: now.Add(time.Hour)}}}
			before := append([]FileReservation(nil), reservations...)
			paths := []string{tc.path}
			got := stagedReservationConflicts(reservations, "/project", "Self", paths, now)
			if (len(got) > 0) != tc.want {
				t.Fatalf("staged conflicts = %+v, want conflict %v", got, tc.want)
			}
			if len(got) > 0 && (got[0].Path != tc.path || got[0].PathPattern != tc.pattern || got[0].ReservationID != 42) {
				t.Fatalf("changed source identity in conflict: %+v", got)
			}
			if !reflect.DeepEqual(reservations, before) || paths[0] != tc.path {
				t.Fatal("mutated caller's reservation or staged filename")
			}
		})
	}
}

func TestStagedReservationOwnershipAndUnknownExpiry(t *testing.T) {
	now := time.Now().UTC()
	released := FlexTime{Time: now.Add(-time.Minute)}
	rows := []FileReservation{
		{ID: 5, AgentName: "Other", PathPattern: "src/*.go", Exclusive: true}, // unknown expiry
		{ID: 4, AgentName: "Other", PathPattern: "src/*.go", Exclusive: true, ReleasedTS: &released},
		{ID: 3, AgentName: "Other", PathPattern: "src/*.go", Exclusive: true, ExpiresTS: FlexTime{Time: now.Add(-time.Second)}},
		{ID: 2, AgentName: "Self", PathPattern: "src/*.go", Exclusive: true},
		{ID: 1, AgentName: "Other", PathPattern: "src/*.go", Exclusive: false},
		{ID: 6, AgentName: "Other", PathPattern: "src/*.go", Exclusive: true, ExpiresTS: FlexTime{Time: now.Add(time.Hour)}},
	}
	got := stagedReservationConflicts(rows, "/project", "Self", []string{"src/b.go", "src/a.go"}, now)
	wantIDs := []int{5, 6, 5, 6}
	if len(got) != len(wantIDs) {
		t.Fatalf("conflicts = %+v; only unknown/future exclusive non-self leases should block", got)
	}
	for i, id := range wantIDs {
		wantPath := "src/a.go"
		if i >= 2 {
			wantPath = "src/b.go"
		}
		if got[i].ReservationID != id || got[i].Path != wantPath {
			t.Fatalf("wrong identity/order at %d: %+v", i, got)
		}
	}
}

// ReservationCoversPath compares a git-style project-relative file with the
// spellings agents reserve under: absolute inside the project, "./"-prefixed,
// redundant separators, and the guard's ?/[ globs.
func TestReservationCoversPathProjectSpellings(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	for _, tc := range []struct {
		name, pattern, file string
		want                bool
	}{
		{"relative exact", "src/app.go", "src/app.go", true},
		{"absolute inside the project", "/work/repo/src/app.go", "src/app.go", true},
		{"absolute file against relative pattern", "src/app.go", "/work/repo/src/app.go", true},
		{"dot-slash prefix", "./src/app.go", "src/app.go", true},
		{"redundant separators", "src//./app.go", "src/app.go", true},
		{"question glob", "src/ap?.go", "src/app.go", true},
		{"bracket glob", "src/[a]pp.go", "src/app.go", true},
		{"absolute glob inside the project", "/work/repo/src/*.go", "src/app.go", true},
		{"absolute directory inside the project", "/work/repo/src", "src/app.go", true},
		{"project root covers everything", "/work/repo", "src/app.go", true},
		{"dot covers everything", "./", "src/app.go", true},
		{"absolute outside the project", "/other/repo/src/app.go", "src/app.go", false},
		{"sibling with the project as a name prefix", "/work/repo2/src/app.go", "src/app.go", false},
		{"different file", "src/ap?.go", "src/apps.go", false},
		{"qualified star stays in one directory", "src/*.go", "src/nested/app.go", false},
		{"unqualified glob names root entries", "*.go", "app.go", true},
		{"unqualified glob reaches any depth, as the Python server reads it", "*.go", "src/app.go", true},
		{"absolute unqualified-looking glob is qualified", "/work/repo/*.go", "src/app.go", false},
		{"absolute unqualified-looking glob names root entries", "/work/repo/*.go", "app.go", true},
		{"dot-slash glob is qualified", "./*.go", "src/app.go", false},
		{"trailing slash does not qualify a glob", "*.d/", "src/conf.d", true},
		{"brace alternation", "src/{app,lib}.go", "src/lib.go", true},
		{"brace alternation, other name", "src/{app,lib}.go", "src/main.go", false},
		{"brace text read literally", "src/{app,lib}.go", "src/{app,lib}.go", true},
		{"qualified brace alternation stays qualified", "{src,lib}/*.go", "deep/src/a.go", false},
		{"bare recursive glob", "**", "src/nested/app.go", true},
		{"recursive glob covers its directory", "src/**", "src", true},
		{"surrounding whitespace is trimmed", "src/app.go", " src/app.go", true},
		{"whitespace-padded pattern", "  ./src/app.go\t", "src/app.go", true},
		{"whitespace inside a name is kept", "src/app.go", "src/ app.go", false},
		{"project root query is covered", "src/app.go", "/work/repo", true},
		// bd-wyyz2: the Python server reads an absolute pattern without its
		// leading '/', so this one also names the project path
		// other/repo/src/app.go, which the root holds.
		{"outside pattern, read project-relative, is under the root query", "/other/repo/src/app.go", ".", true},
		{"absolute path outside the project is not a project path", "src/app.go", "/other/repo/src/app.go", false},
		{"empty pattern", "", "src/app.go", false},
		{"blank pattern", "   ", "src/app.go", false},
		{"empty path", "**", "", false},
		// A blank path is a filename, not an absent one (S2-F7).
		{"blank path is a root entry", "**", "  ", true},
		{"blank path under a dot reservation", ".", "  ", true},
		{"leading-space path is relative, not absolute", "/work/repo", " /x", true},
		{"leading-space path is not the absolute path", "/x", " /y", false},
	} {
		if got := ReservationCoversPath(tc.pattern, tc.file, project); got != tc.want {
			t.Errorf("%s: ReservationCoversPath(%q, %q, %q) = %v, want %v", tc.name, tc.pattern, tc.file, project, got, tc.want)
		}
	}
	// Without a project key an absolute reservation cannot be placed.
	if ReservationCoversPath("/work/repo/src/app.go", "src/app.go", "") {
		t.Error("an absolute pattern matched a relative file with no project to anchor it")
	}
}

// bd-wyyz2: the server differences ReservationCoversPath once listed as not
// followed. Each reading below is one a server applies (cited in the doc
// comment), so NTM reporting the path free let a server's guard block it.
func TestReservationCoversWhatEitherServerReads(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	for _, tc := range []struct {
		name, pattern, file string
		want                bool
	}{
		// Both servers read '\' as a directory separator; NTM's escape
		// reading is kept as well.
		{"backslash separator in a literal", `src\main.go`, "src/main.go", true},
		{"backslash separator in a glob", `src\*.go`, "src/a.go", true},
		{"backslash escape still read", `src/\*.go`, "src/*.go", true},
		{"backslash separator in a staged path", "src/*.go", `src\a.go`, true},
		{"backslash separator stays in its directory", `src\*.go`, "lib/a.go", false},
		// gitignore: a pattern written without '/' names that entry at any
		// depth, glob or not, and what lies under it.
		{"unqualified literal below the root", "main.go", "cmd/ntm/main.go", true},
		{"unqualified literal's subtree below the root", "main.go", "cmd/main.go/child", true},
		{"unqualified literal, other name", "main.go", "cmd/notmain.go", false},
		{"unqualified directory below the root", "testdata", "internal/x/testdata/a.golden", true},
		{"braces read literally at any depth", "{a,b}.go", "deep/{a,b}.go", true},
		{"dot-slash literal stays at the root", "./main.go", "cmd/main.go", false},
		{"absolute literal inside the project is qualified", "/work/repo/main.go", "cmd/main.go", false},
		// The Python server strips an absolute pattern's leading '/'.
		{"absolute glob outside the project, read project-relative", "/src/*.go", "src/a.go", true},
		{"absolute literal outside the project, read project-relative", "/src/a.go", "src/a.go", true},
		{"absolute outside the project, relative reading elsewhere", "/elsewhere/src/*.go", "src/a.go", false},
		{"absolute unqualified literal, read at any depth", "/main.go", "cmd/main.go", true},
	} {
		if got := ReservationCoversPath(tc.pattern, tc.file, project); got != tc.want {
			t.Errorf("%s: ReservationCoversPath(%q, %q, %q) = %v, want %v", tc.name, tc.pattern, tc.file, project, got, tc.want)
		}
		// A path a pattern covers always overlaps it as a pattern.
		if tc.want && !ReservationPatternsOverlap(tc.pattern, tc.file, project) {
			t.Errorf("%s: %q covers %q, but the overlap check calls them disjoint", tc.name, tc.pattern, tc.file)
		}
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`src\**`, "src/deep/a.go", true},
		{"main.go", "cmd/main.go", true},
		{"main.go", "cmd/**", false}, // Compared as Python does: with the other's text as a path.
		{"go.mod", "internal/cli", false},
		{"README.md", "AGENTS.md", false},
		{"/src/**", "src/a.go", true},
		{"/**", "deep/a.go", true}, // The repository-wide spelling the advisor once aliased.
		{"/elsewhere/**", "src/a.go", false},
	} {
		if got := ReservationPatternsOverlap(tc.a, tc.b, project); got != tc.want {
			t.Errorf("ReservationPatternsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := ReservationPatternsOverlap(tc.b, tc.a, project); got != tc.want {
			t.Errorf("reverse ReservationPatternsOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

// bd-wyyz2: on macOS and Windows a differently-cased spelling of the project
// root names the same directory (and the Rust server compares the root
// case-insensitively on Windows), so an absolute path under it is read
// project-relative there. Releases bind to ReservationPatternKey, which still
// compares the root exactly: a release is never broadened by it.
func TestReservationProjectRootCase(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	folds := runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	if got := ReservationCoversPath("/WORK/Repo/src/a.go", "src/a.go", project); got != folds {
		t.Errorf("differently-cased absolute pattern on %s: covered %v, want %v", runtime.GOOS, got, folds)
	}
	if got := ReservationCoversPath("src/a.go", "/Work/Repo/src/a.go", project); got != folds {
		t.Errorf("differently-cased absolute path on %s: covered %v, want %v", runtime.GOOS, got, folds)
	}
	if got := ReservationCoversPath("/WORK/Repo", "src/a.go", project); got != folds {
		t.Errorf("differently-cased project root on %s: covered %v, want %v", runtime.GOOS, got, folds)
	}
	if got := ReservationPatternsOverlap("/WORK/Repo/src/**", "src/a.go", project); got != folds {
		t.Errorf("differently-cased absolute glob on %s: overlap %v, want %v", runtime.GOOS, got, folds)
	}
	if ReservationCoversPath("/work/repository/src/a.go", "src/a.go", project) {
		t.Error("a sibling directory with the root as a name prefix was read as the project")
	}
	if got := ReservationPatternKey("/WORK/Repo/src/a.go", project); got != "/WORK/Repo/src/a.go" {
		t.Errorf("ReservationPatternKey = %q: the release key must keep comparing the root exactly", got)
	}
}

// bd-m85oy: CheckConflicts, behind `ntm serve`'s GET
// /api/v1/reservations/conflicts, compared patterns with its own
// reservationpath.MayOverlap call: a reservation spelled absolute inside the
// project, or "./"-prefixed, did not match the relative path it holds, so
// two agents contending for it were reported free. It now reads each pattern
// as the pre-commit guard does.
func TestCheckConflictsSharesTheGuardsSemantics(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	future := FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	for _, tc := range []struct {
		name, a, b, path string
		want             []string
	}{
		{"absolute spelling inside the project", "/work/repo/src/deep/a.go", "src/deep/*.go", "src/deep/a.go", []string{"Alpha", "Beta"}},
		{"dot-slash spelling", "./src/deep/a.go", "src/**", "src/deep/a.go", []string{"Alpha", "Beta"}},
		{"unqualified glob at any depth", "*.go", "src/deep/a.go", "src/deep/a.go", []string{"Alpha", "Beta"}},
		{"brace alternation", "src/{a,b}.go", "src/b.go", "src/b.go", []string{"Alpha", "Beta"}},
		{"rooted glob below the root", "./*.go", "src/deep/a.go", "src/deep/a.go", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows := []FileReservation{
				{ID: 1, AgentName: "Alpha", PathPattern: tc.a, Exclusive: true, ExpiresTS: future},
				{ID: 2, AgentName: "Beta", PathPattern: tc.b, Exclusive: true, ExpiresTS: future},
			}
			server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
				"list_file_reservations": func(map[string]interface{}) (interface{}, *JSONRPCError) { return rows, nil },
			}))
			defer server.Close()
			conflicts, err := NewClient(WithBaseURL(server.URL)).CheckConflicts(context.Background(), project, []string{tc.path})
			if err != nil {
				t.Fatal(err)
			}
			var holders []string
			if len(conflicts) == 1 {
				holders = conflicts[0].Holders
			}
			if len(conflicts) > 1 || !reflect.DeepEqual(holders, tc.want) {
				t.Fatalf("%q and %q on %q: conflicts %+v, want holders %v", tc.a, tc.b, tc.path, conflicts, tc.want)
			}
		})
	}
}

// bd-m85oy: the holder check and the overlap check read patterns one way. On
// macOS and Windows both Agent Mail servers compare case-insensitively, and
// so does NTM there; a path a pattern covers always overlaps it as a pattern.
func TestReservationSemanticsShareCaseAndCoverage(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	folds := runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	for _, tc := range []struct{ pattern, file string }{
		{"src/Main.go", "src/main.go"},
		{"SRC/**", "src/a/b.go"},
		{"*.GO", "deep/x.go"},
		{"/work/repo/Docs", "docs/a.md"},
	} {
		if got := ReservationCoversPath(tc.pattern, tc.file, project); got != folds {
			t.Errorf("ReservationCoversPath(%q, %q) on %s = %v, want %v", tc.pattern, tc.file, runtime.GOOS, got, folds)
		}
		if got := ReservationPatternsOverlap(tc.pattern, tc.file, project); got != folds {
			t.Errorf("ReservationPatternsOverlap(%q, %q) on %s = %v, want %v", tc.pattern, tc.file, runtime.GOOS, got, folds)
		}
	}
	patterns := []string{"*.go", "./*.go", "src/*.go", "src/**", "src", "src/{a,b}.go", "app/[slug]", "/work/repo/*.md", "**", ".", " src/a.go ", "[bad", "main*.go"}
	files := []string{"a.go", "src/a.go", "src/b.go", "src/deep/a.go", "src", "app/[slug]/page.tsx", "README.md", "docs/README.md", "main_test.go", "x/main_test.go", " ", " /x", "/work/repo/src/a.go"}
	for _, pattern := range patterns {
		for _, file := range files {
			if strings.TrimSpace(file) != file {
				continue // As a pattern, a path is trimmed; " " names no reservation.
			}
			if ReservationCoversPath(pattern, file, project) && !ReservationPatternsOverlap(pattern, file, project) {
				t.Errorf("%q covers %q, but the overlap check calls them disjoint", pattern, file)
			}
		}
	}
}

// The properties robot routing's former matcher was fuzzed on (bd-53mbl
// moved routing onto ReservationCoversPath): a path equal to its pattern is
// covered, an empty pattern covers nothing, and a directory pattern written
// with a trailing slash covers what lies under it.
func FuzzReservationCoversPath(f *testing.F) {
	for _, seed := range [][2]string{
		{"", ""},
		{"/tmp/ntm/file.go", ""},
		{"internal/robot/routing.go", "internal/robot/routing.go"},
		{"internal/robot/routing.go", "internal/robot/*.go"},
		{"internal/robot/routing.go", "internal/**"},
		{"internal/robot/routing_test.go", "internal/**/*_test.go"},
		{"dir/sub/file.go", "*.go"},
		{"dir/sub/file.go", "dir/*.go"},
		{"dir/sub/file.go", "[bad"},
		{"app/[slug]/page.tsx", "app/[slug]/page.tsx"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, file, pattern string) {
		if len(file) > 1024 || len(pattern) > 1024 {
			return
		}
		covered := ReservationCoversPath(pattern, file, "/work/repo")
		if file == pattern && strings.TrimSpace(pattern) != "" && !covered {
			t.Fatalf("ReservationCoversPath(%q, %q) = false, want a path equal to its pattern covered", pattern, file)
		}
		if strings.TrimSpace(pattern) == "" && covered {
			t.Fatalf("ReservationCoversPath(%q, %q) = true, want an empty pattern to cover nothing", pattern, file)
		}
		if strings.HasSuffix(pattern, "/") && !strings.Contains(pattern, "*") && strings.TrimSpace(pattern) == pattern &&
			strings.HasPrefix(file, pattern) && strings.TrimSpace(file) == file && !covered {
			t.Fatalf("ReservationCoversPath(%q, %q) = false, want directory prefix covered", pattern, file)
		}
	})
}

// bd-53mbl: the pre-commit guard matched reservation patterns as written, so
// an exclusive reservation spelled absolute inside the project, "./"-prefixed
// or naming the project root did not block a commit of the files it holds.
// Through the public guard API, each spelling must block its staged path,
// and a reservation with no expiry stays active.
func TestCheckStagedReservationsCoversProjectSpellings(t *testing.T) {
	t.Parallel()
	const project = "/work/repo"
	future := FlexTime{Time: time.Now().UTC().Add(time.Hour)}
	for _, tc := range []struct {
		name, pattern, staged string
		expires               FlexTime
		want                  bool
	}{
		{"absolute file inside the project", "/work/repo/src/app.go", "src/app.go", future, true},
		{"absolute glob inside the project", "/work/repo/src/*.go", "src/app.go", future, true},
		{"absolute directory inside the project", "/work/repo/src", "src/app.go", future, true},
		{"dot-slash file", "./src/app.go", "src/app.go", future, true},
		{"dot-slash glob", "./src/*.go", "src/app.go", future, true},
		{"project root", "/work/repo", "src/app.go", future, true},
		{"dot project root", ".", "src/app.go", future, true},
		{"relative glob", "src/**", "src/deep/app.go", future, true},
		{"no expiry is active", "src/app.go", "src/app.go", FlexTime{}, true},
		{"absolute outside the project", "/other/repo/src/app.go", "src/app.go", future, false},
		{"unqualified glob below the root", "*.go", "src/app.go", future, true},
		{"unqualified glob at the root", "*.go", "app.go", future, true},
		{"dot-slash glob below the root", "./*.go", "src/app.go", future, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows := []FileReservation{{ID: 9, AgentName: "Other", PathPattern: tc.pattern, Exclusive: true, ExpiresTS: tc.expires}}
			server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
				"list_file_reservations": func(map[string]interface{}) (interface{}, *JSONRPCError) { return rows, nil },
			}))
			defer server.Close()
			staged, err := NewClient(WithBaseURL(server.URL)).CheckStagedReservations(context.Background(), project, "Self", []string{tc.staged})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(staged) == 1 && staged[0].ReservationID == 9 && staged[0].Path == tc.staged; got != tc.want {
				t.Fatalf("reservation %q on staged %q: conflicts %+v, want blocked=%v", tc.pattern, tc.staged, staged, tc.want)
			}
		})
	}
}

// Exercise the real public APIs and legacy ListReservations transport, which
// may omit expiry fields. No send, reserve, renew or release tool is installed
// in this fixture, so any attempted mutation fails the test.
func TestReservationGlobsThroughAgentMailClient(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	rows := []FileReservation{
		{ID: 1, AgentName: "Alpha", PathPattern: "src/*/main.go", Exclusive: true, ExpiresTS: FlexTime{Time: now.Add(time.Hour)}},
		{ID: 2, AgentName: "Beta", PathPattern: "src/service/*.go", Exclusive: true},
		{ID: 3, AgentName: "Gamma", PathPattern: "docs/*.md", Exclusive: true, ExpiresTS: FlexTime{Time: now.Add(time.Hour)}},
	}
	server := httptest.NewServer(mockMCPHandler(t, map[string]func(map[string]interface{}) (interface{}, *JSONRPCError){
		"list_file_reservations": func(args map[string]interface{}) (interface{}, *JSONRPCError) {
			if args["project_key"] != "/project" || args["all_agents"] != true {
				t.Errorf("wrong reservation scope: %+v", args)
			}
			return rows, nil
		},
	}))
	defer server.Close()
	client := NewClient(WithBaseURL(server.URL))
	conflicts, err := client.CheckConflicts(context.Background(), "/project", []string{"src/service/main.go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 || !reflect.DeepEqual(conflicts[0].Holders, []string{"Alpha", "Beta"}) {
		t.Fatalf("mutual glob intersection missing from client result: %+v", conflicts)
	}
	staged, err := client.CheckStagedReservations(context.Background(), "/project", "Alpha", []string{"src/service/main.go", "docs/file[1].go"})
	if err != nil {
		t.Fatal(err)
	}
	if len(staged) != 1 || staged[0].ReservationID != 2 {
		t.Fatalf("public staged guard lost unknown-expiry holder or self scope: %+v", staged)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := client.CheckStagedReservations(ctx, "/project", "", []string{"src/service/main.go"}); err == nil || len(result) != 0 {
		t.Fatalf("cancelled listing became a healthy guard result: %+v, %v", result, err)
	} else if !errors.Is(err, context.Canceled) {
		// Existing transport wrappers may classify cancellation differently;
		// never require a successful empty result to accommodate that.
		t.Logf("transport retains cancellation as an error: %v", err)
	}
}
