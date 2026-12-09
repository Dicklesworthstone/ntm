package reservationsim

import (
	"testing"
	"time"
)

// stepClock is a tiny mutable Clock for tests.
type stepClock struct{ now time.Time }

func (c *stepClock) Now() time.Time          { return c.now }
func (c *stepClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newClockAt(t time.Time) *stepClock { return &stepClock{now: t} }

func anchor() time.Time { return time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC) }

// bd-zshpx: an unrelated stale lease that ages out during another
// pattern's acquire MUST NOT promote that acquire to
// OutcomeExpiredReclaimed. Only a reaped lease whose pattern
// overlapped the new acquire's pattern justifies that outcome.

// Companion to the bd-zshpx fix: when a stale lease overlapping the
// new acquire's pattern is reaped during the same call, the outcome
// must still be OutcomeExpiredReclaimed (the pre-existing semantics
// remain).

// Companion: when MULTIPLE stale leases age out during one acquire and
// only ONE of them overlaps the request, the outcome must still be
// expired_reclaimed (the overlap fired) and the unrelated reap must
// not be required for that signal.

// advisedOverlap reports whether the advisor finds the exclusive
// reservations a and b, held by different agents, overlapping; both
// recommendations must agree.
func advisedOverlap(t *testing.T, a, b string, opts ReservationAdvisorOptions) bool {
	t.Helper()
	if opts.Now.IsZero() {
		opts.Now = anchor()
	}
	rows := []ReservationRiskInput{
		{ID: 1, PathPattern: a, AgentName: "BlueLake", Exclusive: true},
		{ID: 2, PathPattern: b, AgentName: "GreenHill", Exclusive: true},
	}
	recs := AdviseReservations(rows, opts).Recommendations
	if len(recs) != 2 {
		t.Fatalf("advice for %q and %q: %d recommendations, want 2", a, b, len(recs))
	}
	first := containsReservationString(recs[0].ReasonCodes, "overlapping_reservation")
	if second := containsReservationString(recs[1].ReasonCodes, "overlapping_reservation"); second != first {
		t.Fatalf("advice for %q and %q disagrees about their overlap: %+v", a, b, recs)
	}
	return first
}

// The advisor compares patterns with the reservation semantics every surface
// shares (agentmail.ReservationsConflict). bd-wyyz2: it called
// reservationpath.MayOverlap on the raw patterns, so a padded, unclean or
// absolute spelling that Agent Mail stores and compares as the plain
// project-relative path was reported disjoint from it.
func TestPatternsOverlap_GlobMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		a, b string
		want bool
	}{
		{"a/**", "a/b/c.go", true},
		{"a/b/c.go", "a/**", true},
		{"a/**", "b/**", false},
		{"a/**", "a/**", true},
		{"a/*", "a/b", true},
		{"a/*", "a/b/c", false},
		{"*.go", "foo.go", true},
		{"foo.go", "*.go", true},
		{"foo.go", "bar.go", false},
		{"a/**", "a", true},
		{"", "a/**", false},

		// bd-6286k: bare "**" must be a catch-all just like "/**".
		// Pre-fix, patternsOverlap("**", "foo/bar.go") returned false
		// because HasSuffix("**", "/**") is false and path.Match's `*`
		// cannot cross `/`.
		{"**", "foo/bar.go", true},
		{"**", "deep/nested/file.go", true},
		{"**", "anyfile.go", true},
		{"foo/bar.go", "**", true},  // symmetric
		{"/**", "foo/bar.go", true}, // already worked — pin it

		// Reservation languages can intersect even when neither pattern
		// matches the other pattern's literal spelling.
		{"src/*/main.go", "src/service/*.go", true},
		{"src/[ab].go", "src/[bc].go", true},
		{"src/**/main.go", "src/main.go", true},
		{"*.go", "src/nested/main.go", true},
		{"src", "src/nested/main.go", true},
		{"src/[ab].go", "src/[cd].go", false},
		{"src/*.go", "src/nested/*.go", false},
		{"src/**/main.go", "other/**/main.go", false},
		{"src", "src-other/main.go", false},
		{"[broken", "src/main.go", true},
		{"", "[broken", false},

		// bd-wyyz2: Agent Mail trims a pattern when it grants it, so the
		// reservations it lists never carry surrounding whitespace; these
		// spellings were compared verbatim and reported disjoint.
		{" src/*.go", "src/main.go", true},
		{"src/file.go ", "src/file.go", true},
		// Cleaned before comparing, as both servers normalize them.
		{"src//main.go", "src/main.go", true},
		{"src/../src/main.go", "src/main.go", true},
		// An unqualified literal names that entry at any depth on the
		// Python server (gitignore), compared with the other's text.
		{"main.go", "cmd/main.go", true},
		{"main.go", "README.md", false},
	}
	for _, c := range cases {
		for _, pair := range [][2]string{{c.a, c.b}, {c.b, c.a}} {
			got := advisedOverlap(t, pair[0], pair[1], ReservationAdvisorOptions{})
			if got != c.want {
				t.Errorf("advised overlap of %q and %q = %v, want %v", pair[0], pair[1], got, c.want)
			}
		}
	}
}

// bd-wyyz2: with the project key, an absolute spelling inside the project is
// the project-relative path it names, as Agent Mail relativizes it.
func TestAdviseReservations_ProjectKeyRelativizesAbsoluteSpellings(t *testing.T) {
	t.Parallel()
	opts := ReservationAdvisorOptions{ProjectKey: "/work/repo"}
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"/work/repo/src/*.go", "src/main.go", true},
		{"/work/repo/src", "src/deep/main.go", true},
		{"/work/repo", "docs/a.md", true},
		{"/work/repo/src/*.go", "docs/a.md", false},
		{"/work/repo2/src/*.go", "src/main.go", false},
	} {
		if got := advisedOverlap(t, tc.a, tc.b, opts); got != tc.want {
			t.Errorf("advised overlap of %q and %q in %s = %v, want %v", tc.a, tc.b, opts.ProjectKey, got, tc.want)
		}
	}
	// Without the project, the absolute spelling cannot be placed in it.
	if advisedOverlap(t, "/work/repo/src/*.go", "src/main.go", ReservationAdvisorOptions{}) {
		t.Error("an absolute pattern was placed in a project the advisor was not given")
	}
}
