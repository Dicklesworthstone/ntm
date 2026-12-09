package reservationpath

import (
	"fmt"
	"math/rand"
	"path"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestMayOverlap(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"src/*/main.go", "src/service/*.go", true},
		{"src/*/main.go", "src/service/*.rs", false},
		{"src/a*.go", "src/*b.go", true},
		{"src/a*.go", "src/b*.go", false},
		{"src/*/a.go", "src/*/b.go", false},
		{"src/?/main.go", "src/[a-z]/*.go", true},
		{"src/[a-c]*", "src/[d-f]*", false},
		{"src/[^a-c]*", "src/[b-d]*", true},
		{"src/[^a-c]*", "src/[a-c]*", false},
		{"src/[α-γ]*.go", "src/β?.go", true},
		{"src/[α-γ]*.go", "src/[δ-ζ]*.go", false},
		{"src/**/test?.go", "src/test1.go", true},
		{"src/**/test?.go", "src/pkg/sub/test1.go", true},
		{"src/**/test?.go", "src/pkg/*1.go", true},
		{"src/**/test?.go", "other/**/*.go", false},
		{"src/*/test?.go", "src/test1.go", true}, // src/test1.go/test2.go: literals also reserve subtrees.
		{"src/*/test?.go", "src/a/b/test1.go", false},
		{"src/**/a/**/b.go", "src/a/b.go", true},
		{"src/**/a/**/b.go", "src/x/a/y/z/b.go", true},
		{"src/**/a/**/b.go", "src/x/ab.go", true}, // src/x/ab.go/a/b.go.
		{"src/**/a", "src/beta", true},            // src/beta/a.
		{"src/*", "src/nested/file.go", false},
		{"src/**", "src/nested/file.go", true},
		{"**", "a/b/c", true},
		{"*.go", "src/sub/main.go", true},
		{"main*.go", "src/sub/main_test.go", true},
		{"?.go", "src/sub/a.go", true},
		{"*.go", "*.rs", false},
		{"src", "src/sub/main.go", true},
		{"src/", "src/sub/main.go", true},
		{"src", "src/**", true},
		{"src", "src-extra/main.go", false},
		{"src", "other", false},
		{"src/file.go", "src/file.go", true},
		{"Src/*.go", "src/*.go", FoldCase}, // Case-insensitive on macOS and Windows only.
		{`src/\*.go`, "src/?.go", true},
		{`src/\*.go`, "src/a.go", false},
		{`src/[\]\-].go`, `src/\].go`, true},
		{"src/[z-a]", "src/*", false},
		{"src/[^z-a]", "src/a", true},
		{"", "**", false},
		{"**", " \t", true}, // Whitespace is a legal filename, not an empty reservation.
	}
	for _, tc := range tests {
		t.Run(tc.a+" vs "+tc.b, func(t *testing.T) {
			t.Parallel()
			if got := MayOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("MayOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if got := MayOverlap(tc.b, tc.a); got != tc.want {
				t.Fatalf("reverse MayOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
			}
		})
	}
}

func TestMatchesKeepsConcretePathLiteral(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"src/*/main.go", "src/service/main.go", true},
		{"src/*.go", "src/file[1].go", true},
		{"src/file[1].go", "src/file[1].go", false},
		{`src/file\[1].go`, "src/file[1].go", true},
		{"src/a*.go", "src/*a.go", false},
		{"src/a*.go", "src/a*.go", true},
		{"src/**/main.go", "src/main.go", true},
		{"src/**/main.go", "src/notmain.go", false},
		{"src/*/test?.go", "src/test1.go", false},
		{"src/**/a/**/b.go", "src/x/ab.go", false},
		{"src/**/a", "src/beta", false},
		{"*.go", "deep/path/main.go", true},
		{"main*.go", "deep/path/main.go", true},
		{"main*.go", "/absolute/path/main.go", true},
		{"src/**/main.go", "src//main.go", true},
		{"src", "src/main.go", true},
		{"src", "src-else/main.go", false},
		{"src/*.go", "src/deep/main.go", false},
		{"src/[!a]", "src/!", true}, // path.Match, not shell ! negation.
		{"src/[!a]", "src/a", true},
		{"src/[!a]", "src/b", false},
		{"src/file.go", " src/file.go", false},
		{" src/*.go", " src/file.go", true},
		{"*.go", "src/file.go ", false},
		{"*.go ", "src/file.go ", true},
		{" ", " ", true},
		{" src/file.go ", " src/file.go ", true},
	} {
		if got := Matches(tc.pattern, tc.name); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

// Reservation-glob cases carried over from the coordinator package, whose
// path-match wrapper over Matches was removed; each exercises a shape not
// already pinned above.
func TestMatchesReservationGlobs(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		// Exact literals.
		{"internal/cli/coordinator.go", "internal/cli/coordinator.go", true},
		{"internal/cli/other.go", "internal/cli/coordinator.go", false},
		{"file.go", "file.go", true},

		// Single * within one segment.
		{"internal/cli/*.go", "internal/cli/coordinator.go", true},
		{"internal/cli/*.ts", "internal/cli/coordinator.go", false},

		// Multiple * segments.
		{"src/*/test/*.go", "src/app/test/main.go", true},
		{"src/*/test.go", "src/foo/bar/test.go", false},
		{"src/*/test/*.go", "src/app/other/main.go", false},

		// Trailing ** reserves the whole subtree.
		{"internal/**", "internal/cli/coordinator.go", true},
		{"internal/**", "internal/cli/subdir/file.go", true},
		{"internal/**", "external/cli/file.go", false},

		// ** followed by a literal basename.
		{"src/**/test.go", "src/foo/bar/test.go", true},
		{"src/**/test.go", "src/deep/nested/path/test.go", true},
		{"src/**/test.go", "src/foo/bar/main.go", false},
		{"src/**/test.go", "other/test.go", false},

		// ** followed by a wildcard basename.
		{"src/**/*.go", "src/foo/bar/test.go", true},
		{"src/**/*.go", "src/main.go", true},
		{"src/**/*.go", "src/foo/bar/test.ts", false},
		{"src/**/*.go", "other/main.go", false},
		{"**/*.go", "foo/bar/main.go", true},
		{"**/*.go", "main.go", true},

		// Multi-segment suffix after **.
		{"src/**/foo/*.go", "src/a/b/foo/main.go", true},
		{"src/**/foo/*.go", "src/a/b/bar/main.go", false},
		{"**/foo/bar/*.go", "main.go", false}, // path has fewer segments than the suffix

		// Directory literal reserves nested subtrees.
		{"internal/cli", "internal/cli/subdir/file.go", true},

		// bd-eebvt: a literal suffix after ** must occupy a whole basename,
		// not a fragment ("mytest.go" must not match "**/test.go").
		{"**/test.go", "mytest.go", false},
		{"**/test.go", "xtest.go", false},
		{"**/test.go", "test.go", true},
		{"**/test.go", "foo/test.go", true},
		{"**/test.go", "deep/nested/test.go", true},
	} {
		if got := Matches(tc.pattern, tc.name); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

func TestUnverifiablePatternsNeverProveDisjointness(t *testing.T) {
	for _, pattern := range []string{
		"src/[", "src/[]", "src/[a-]", "src/[-a]", "src/\\", "src/\x00", "src/\xff", strings.Repeat("x", maxPatternBytes+1),
	} {
		if !MayOverlap(pattern, "unrelated/file") || !MayOverlap("unrelated/file", pattern) || !Matches(pattern, "unrelated/file") {
			t.Errorf("unverifiable pattern %q was treated as disjoint", pattern)
		}
	}
}

func TestMatchesAgreesWithPathMatchForQualifiedGlobs(t *testing.T) {
	rng := rand.New(rand.NewSource(712991))
	terms := []string{"a", "b", "α", "β", "/", "?", "*", "[ab]", "[^b]", "[α-γ]", `\*`, `\?`, `[\]\-]`}
	alphabet := []rune("abαβ/*?]-")
	for trial := 0; trial < 5000; trial++ {
		pattern := "src/?" // Always qualified and genuinely a glob, never a subtree literal.
		for n := rng.Intn(6); n > 0; n-- {
			term := terms[rng.Intn(len(terms))]
			if term == "*" && strings.HasSuffix(pattern, "*") {
				term = "a" // ** is the documented extension, not path.Match.
			}
			pattern += term
		}
		name := "src/"
		for n := rng.Intn(8); n > 0; n-- {
			name += string(alphabet[rng.Intn(len(alphabet))])
		}
		want, err := path.Match(pattern, name)
		if err != nil {
			t.Fatalf("invalid generated pattern %q: %v", pattern, err)
		}
		// path.Match is case-sensitive: compare without the macOS and
		// Windows case folding.
		if got := matches(pattern, name, false); got != want {
			t.Fatalf("Matches(%q, %q) = %v, path.Match = %v", pattern, name, got, want)
		}
	}
}

func TestIntersectionAgainstExhaustiveFilenameOracle(t *testing.T) {
	// Every possible constrained character in these tiny patterns is in the
	// alphabet. Unrestricted wildcards can use 'a'. Six characters suffice
	// for a shortest witness for any pair in this fixed corpus.
	patterns := []string{"a/?a", "a/a?", "a/[ab]b", "a/[b]a", "b/[ab]?", "[ab]/[ab]", "[a]/[b]", "[b]/[a]", "a/[a-b]", "a/*a", "a/b*", "a/*b", "a/a*", "b/*a"}
	names := []string{""}
	level := []string{""}
	for depth := 0; depth < 6; depth++ {
		next := make([]string, 0, len(level)*3)
		for _, prefix := range level {
			for _, r := range "ab/" {
				next = append(next, prefix+string(r))
			}
		}
		names = append(names, next...)
		level = next
	}
	accepted := make([]map[string]bool, len(patterns))
	for i, pattern := range patterns {
		accepted[i] = map[string]bool{}
		for _, name := range names {
			if matched, err := path.Match(pattern, name); err != nil {
				t.Fatal(err)
			} else if matched {
				accepted[i][name] = true
			}
		}
	}
	for i, a := range patterns {
		for j, b := range patterns {
			want := false
			for name := range accepted[i] {
				if accepted[j][name] {
					want = true
					break
				}
			}
			// The oracle, path.Match, is case-sensitive.
			if got := overlap(a, b, false); got != want {
				t.Fatalf("intersection(%q, %q) = %v, exhaustive oracle = %v", a, b, got, want)
			}
		}
	}
}

func TestComplexityBudgetFailsClosed(t *testing.T) {
	// Without memoized product states, alternating stars generate exponential
	// wildcard expansions. Even the polynomial product is bounded here.
	a := "src/" + strings.Repeat("*a", 400) + "x"
	b := "src/" + strings.Repeat("*a", 400) + "y"
	if !MayOverlap(a, b) {
		t.Fatal("budget exhaustion must not be reported as proven disjointness")
	}
}

func TestConcurrentPatternComparisons(t *testing.T) {
	var wg sync.WaitGroup
	for n := 0; n < 32; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				name := fmt.Sprintf("src/pkg%d/file%d.go", n, i)
				if !Matches("src/**/*.go", name) || !MayOverlap("src/*/file?.go", "src/pkg*/*.go") {
					t.Errorf("lost overlap for %s", name)
					return
				}
			}
		}(n)
	}
	wg.Wait()
}

// The Rust Agent Mail server compiles reservation globs with {a,b}
// alternation (globset); the Python server reads braces as filename
// characters. A brace group reads as alternation, and an unbalanced brace
// stays a filename character.
func TestBraceAlternation(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"src/{a,b}.go", "src/a.go", true},
		{"src/{a,b}.go", "src/b.go", true},
		{"src/{a,b}.go", "src/c.go", false},
		{"src/{a,b}.go", "src/{a,b}.go", false}, // The literal reading is agentmail's.
		{"{src/lib,tests}/foo.rs", "src/lib/foo.rs", true},
		{"{src/lib,tests}/foo.rs", "tests/foo.rs", true},
		{"{src/lib,tests}/foo.rs", "src/foo.rs", false},
		{"src/{a,{b,c}d}.go", "src/cd.go", true},
		{"src/{a,{b,c}d}.go", "src/c.go", false},
		{"src/{*.go,*.rs}", "src/x.rs", true},
		{"src/{*.go,*.rs}", "src/x/y.rs", false},
		{"src/{,x}main.go", "src/main.go", true},
		{"src/{**/,}test.go", "src/test.go", true},
		{"src/{**/,}test.go", "src/a/b/test.go", true},
		{"{a,b}.go", "deep/b.go", true}, // A glob without '/' names basenames at any depth.
		{"src/[{]a,b}.go", "src/{a,b}.go", true},
		{`src/\{a,b}.go`, "src/{a,b}.go", true},
		{`src/\{a,b}.go`, "src/a.go", false},
		{"src/{a,b.go", "src/{a,b.go", true}, // Unbalanced: literal.
		{"src/a,b}.go", "src/a,b}.go", true},
		{"src/{a,[}.go", "unrelated", true}, // Invalid class inside: fail closed.
	} {
		if got := matches(tc.pattern, tc.name, false); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"src/{a,b}.go", "src/b*", true},
		{"src/{a,b}.go", "src/c*", false},
		{"{src,lib}/**", "lib/x/y.go", true},
		{"{src,lib}/**", "docs/**", false},
		{"src/{a,b}/main.go", "src/*/main.go", true},
	} {
		if got := overlap(tc.a, tc.b, false); got != tc.want {
			t.Errorf("MayOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := overlap(tc.b, tc.a, false); got != tc.want {
			t.Errorf("reverse MayOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

// On macOS and Windows both Agent Mail servers compare reservations
// case-insensitively (Rust: globset case_insensitive and ASCII-folded
// literals; Python's guard: core.ignorecase, which those filesystems default
// to). Folding happens before a class is negated.
func TestCaseFolding(t *testing.T) {
	for _, tc := range []struct {
		pattern, name     string
		folded, sensitive bool
	}{
		{"src/Main.go", "src/main.go", true, false},
		{"SRC", "src/a.go", true, false},
		{"src/*.GO", "src/a.go", true, false},
		{"src/[A-C].go", "src/b.go", true, false},
		{"src/[^a].go", "src/A.go", false, true},
		{"src/[^a].go", "src/b.go", true, true},
		{"src/{Alpha,beta}.go", "src/ALPHA.go", true, false},
		{"src/straße.go", "src/STRAẞE.go", true, false}, // ß and ẞ share an orbit.
		{"src/k.go", "src/K.go", true, false},           // KELVIN SIGN folds to k.
		{"*.GO", "deep/x.go", true, false},
	} {
		if got := matches(tc.pattern, tc.name, true); got != tc.folded {
			t.Errorf("folded Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.folded)
		}
		if got := matches(tc.pattern, tc.name, false); got != tc.sensitive {
			t.Errorf("case-sensitive Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.sensitive)
		}
	}
	if !overlap("src/Main*.go", "src/main_test.go", true) {
		t.Error("folded overlap missed a case alias")
	}
	if overlap("src/Main*.go", "src/main_test.go", false) {
		t.Error("case-sensitive overlap matched a case alias")
	}
	// The public API folds exactly where the servers do.
	if got := Matches("src/Main.go", "src/main.go"); got != FoldCase {
		t.Errorf("Matches on %s = %v, want %v", runtime.GOOS, got, FoldCase)
	}
	if got := MayOverlap("Docs/**", "docs/a.md"); got != FoldCase {
		t.Errorf("MayOverlap on %s = %v, want %v", runtime.GOOS, got, FoldCase)
	}
}

// A leading "./" keeps a glob without '/' at the root; Escape reads glob
// characters as filename characters, and the result covers the subtree.
func TestRootedAndEscapedPatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"*.go", "src/a.go", true},
		{"./*.go", "src/a.go", false},
		{"./*.go", "a.go", true},
		{"././*.go", "a.go", true},
		{"./src", "src/a.go", true},
		{"./", "src/a.go", true},    // The root reservation.
		{"./*.go", "./a.go", false}, // A name's "./" is a filename prefix, as before.
		{Escape("app/[slug]"), "app/[slug]/page.tsx", true},
		{Escape("app/[slug]"), "app/s", false},
		{Escape("src/{a,b}.go"), "src/{a,b}.go", true},
		{Escape("src/{a,b}.go"), "src/a.go", false},
		{Escape("*.go"), "deep/x.go", false},
		{Escape(`a\b?`), `a\b?`, true},
		{Escape("./x"), "./x", true},
		{Escape("./x"), "x", false},
	} {
		if got := matches(tc.pattern, tc.name, false); got != tc.want {
			t.Errorf("Matches(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
	if !overlap("app/*/page.tsx", Escape("app/[slug]"), false) {
		t.Error("a glob lost its overlap with a literal path's subtree")
	}
	if overlap("./*.go", "src/*.go", false) {
		t.Error("a rooted glob reached below the root")
	}
	if !overlap("./src/a.go", "src/a.go", false) {
		t.Error("a ./ spelling did not overlap its plain spelling")
	}
}
