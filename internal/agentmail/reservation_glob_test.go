package agentmail

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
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
		if got := reservationPatternsOverlap(tc.a, tc.b); got != tc.want {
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
		// Agent Mail compiles globs with literal_separator: a glob without
		// '/' names root entries only, as when it grants reservations.
		{"unqualified glob names root entries", "main*.go", "main_test.go", true},
		{"unqualified glob stays at the root", "main*.go", "src/nested/main_test.go", false},
		{"bare recursive glob covers everything", "**", "src/nested/main_test.go", true},
		// Committing src/file.go replaces the directory holding the
		// reserved path; Agent Mail's own guard reports it.
		{"path holding a reserved path", "src/file.go/child", "src/file.go", true},
		{"directory of a recursive glob", "modules/submod/**", "modules/submod", true},
		{"reserved directory", "src", "src/file.go", true},
		{"glob characters in a reserved filename", "app/[slug]/page.tsx", "app/[slug]/page.tsx", true},
		{"glob characters in a reserved directory", "app/[slug]", "app/[slug]/page.tsx", true},
		// Agent Mail trims patterns when it grants them, so a reservation
		// asked for with whitespace is stored without it.
		{"leading space is not part of either", " src/*.go", " src/file.go", true},
		{"trailing space is not part of either", "*.go ", "file.go ", true},
		{"whitespace aliases as Agent Mail trims it", "src/file.go", " src/file.go ", true},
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
		{"unqualified glob stays at the root", "*.go", "src/app.go", false},
		{"absolute unqualified-looking glob is qualified", "/work/repo/*.go", "src/app.go", false},
		{"bare recursive glob", "**", "src/nested/app.go", true},
		{"recursive glob covers its directory", "src/**", "src", true},
		{"surrounding whitespace is trimmed", "src/app.go", " src/app.go", true},
		{"whitespace-padded pattern", "  ./src/app.go\t", "src/app.go", true},
		{"whitespace inside a name is kept", "src/app.go", "src/ app.go", false},
		{"project root query is covered", "src/app.go", "/work/repo", true},
		{"outside pattern does not cover the root query", "/other/repo/src/app.go", ".", false},
		{"empty pattern", "", "src/app.go", false},
		{"blank pattern", "   ", "src/app.go", false},
		{"blank path", "**", "  ", false},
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
		{"unqualified glob below the root", "*.go", "src/app.go", future, false},
		{"unqualified glob at the root", "*.go", "app.go", future, true},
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
