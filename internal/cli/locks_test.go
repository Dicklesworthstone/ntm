package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/reservationsim"
)

func jsonEncodeIndent(v interface{}) ([]byte, error) {
	return json.MarshalIndent(v, "", "  ")
}

func TestBuildLocksAdviceResult_AgentMailUnavailableKeepsProofMode(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	result, err := buildLocksAdviceResult(
		t.Context(),
		"proj",
		"",
		"/repo",
		nil,
		nil,
		[]string{"Agent Mail server unavailable"},
		now,
		true,
		"connection refused",
	)
	if err != nil {
		t.Fatalf("buildLocksAdviceResult() error = %v", err)
	}

	if !result.Success {
		t.Fatal("Success = false, want proof-mode success")
	}
	if result.AgentMailAvailable {
		t.Fatal("AgentMailAvailable = true, want false")
	}
	if result.Reservations.AgentMailAvailable {
		t.Fatal("reservation report AgentMailAvailable = true, want false")
	}
	if len(result.Reservations.Warnings) != 1 {
		t.Fatalf("reservation warnings = %d, want 1", len(result.Reservations.Warnings))
	}
	if result.RecommendationCount != 0 {
		t.Fatalf("RecommendationCount = %d, want 0", result.RecommendationCount)
	}
}

func TestBuildLocksAdviceResult_CombinesReservationAndWorktreeLogRows(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	result, err := buildLocksAdviceResult(
		t.Context(),
		"proj",
		"BlueLake",
		"/repo",
		[]agentmail.FileReservation{
			{
				ID:          11,
				PathPattern: "**",
				AgentName:   "BlueLake",
				Exclusive:   true,
				CreatedTS:   agentmail.FlexTime{Time: now.Add(-3 * time.Hour)},
				ExpiresTS:   agentmail.FlexTime{Time: now.Add(5 * time.Minute)},
			},
		},
		nil,
		nil,
		now,
		false,
		"",
	)
	if err != nil {
		t.Fatalf("buildLocksAdviceResult() error = %v", err)
	}

	if !result.AgentMailAvailable {
		t.Fatal("AgentMailAvailable = false, want true")
	}
	if result.RecommendationCount != 1 {
		t.Fatalf("RecommendationCount = %d, want 1", result.RecommendationCount)
	}
	if len(result.LogRows) != 1 {
		t.Fatalf("LogRows = %d, want 1", len(result.LogRows))
	}
	row := result.LogRows[0]
	if !locksTextEqual(row.Source, "reservation") || row.ReservationID != 11 || !locksTextEqual(row.PathPattern, "**") || !locksTextEqual(row.Holder, "BlueLake") {
		t.Fatalf("unexpected row: %+v", row)
	}
	if !locksTextEqual(row.Action, reservationsim.ReservationActionNarrow) && !locksTextEqual(row.Action, reservationsim.ReservationActionRenew) {
		t.Fatalf("Action = %q, want narrow or renew", row.Action)
	}
}

// bd-wyyz2: `ntm locks advise` gave the reservation advisor no project key,
// so an absolute spelling inside the project and the project-relative
// spelling of the same files were advised as disjoint.
func TestBuildLocksAdviceResult_AbsoluteSpellingInsideTheProjectOverlaps(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC)
	reservation := func(id int, pattern, agent string) agentmail.FileReservation {
		return agentmail.FileReservation{ID: id, PathPattern: pattern, AgentName: agent, Exclusive: true,
			CreatedTS: agentmail.FlexTime{Time: now.Add(-time.Minute)}, ExpiresTS: agentmail.FlexTime{Time: now.Add(time.Hour)}}
	}
	result, err := buildLocksAdviceResult(t.Context(), "proj", "", "/repo",
		[]agentmail.FileReservation{reservation(1, "/repo/src/*.go", "BlueLake"), reservation(2, "src/main.go", "GreenHill")},
		nil, nil, now, false, "")
	if err != nil {
		t.Fatalf("buildLocksAdviceResult() error = %v", err)
	}
	if len(result.Reservations.Recommendations) != 2 {
		t.Fatalf("recommendations = %+v, want 2", result.Reservations.Recommendations)
	}
	for _, rec := range result.Reservations.Recommendations {
		overlapping := false
		for _, code := range rec.ReasonCodes {
			overlapping = overlapping || locksTextEqual(code, "overlapping_reservation")
		}
		if !overlapping {
			t.Errorf("reservation %d (%s): reasons %v, want overlapping_reservation", rec.ReservationID, rec.PathPattern, rec.ReasonCodes)
		}
	}
}

func TestBuildLocksAdviceResultRejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := buildLocksAdviceResult(ctx, "proj", "", t.TempDir(), nil, nil, nil, time.Now(), false, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("buildLocksAdviceResult() error = %v, want context.Canceled", err)
	}
}

func locksTextEqual(a, b string) bool {
	return strings.Compare(a, b) == 0
}

// locksCheckBlockedBy reports whether `ntm locks check` on path, for an
// agent other than the holder, is decided by one live exclusive reservation
// of pattern held by OtherAgent.
func locksCheckBlockedBy(pattern, path, projectKey string) bool {
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)
	reservations := []agentmail.FileReservation{{ID: 7, PathPattern: pattern, AgentName: "OtherAgent",
		Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: now.Add(time.Hour)}}}
	holder := selectLocksCheckHolder(reservations, "BlueLake", path, projectKey, now)
	return holder != nil && holder.ID == 7
}

// Whether a configured reservation pattern (which may include `/`
// directory prefixes or `*`/`**` glob meta) covers a queried path decides
// `ntm locks check`. The wrapper-facing contract from ntm#127 depends on
// it being precise: false positives would tell wrappers a path is held
// when it isn't, false negatives would let wrappers proceed when they
// shouldn't. The cases run through selectLocksCheckHolder, the check's own
// decision, since the matcher is agentmail.ReservationCoversPath.
func TestLocksCheckPathMatches_ExactAndPrefixAndGlobs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		path    string
		pattern string
		want    bool
	}{
		// Exact match
		{"exact", "src/auth.rs", "src/auth.rs", true},
		// Path inside directory pattern (prefix with /)
		{"prefix_subdir", "src/auth.rs", "src", true},
		{"prefix_trailing_slash", "src/auth.rs", "src/", true},
		// Path not inside pattern
		{"unrelated", "tests/auth.rs", "src", false},
		{"sibling", "src2/auth.rs", "src", false},
		// Recursive glob
		{"recursive_glob_match", "src/auth/handler.rs", "src/**", true},
		{"recursive_glob_root_match", "src/auth.rs", "src/**", true},
		{"recursive_glob_unrelated", "tests/auth.rs", "src/**", false},
		{"recursive_glob_directory_itself", "src", "src/**", true},
		// Bare ** is the broad catch-all used by reservation tooling.
		{"bare_recursive_glob", "internal/cli/locks.go", "**", true},
		{"bare_recursive_glob_absolute", "/data/projects/foo/internal/cli/locks.go", "**", true},
		// Project root reservations normalize to "." and cover every
		// project-relative path, but not unrelated absolute paths.
		{"project_root_dot_matches_relative_child", "internal/cli/locks.go", ".", true},
		{"project_root_dot_matches_root", ".", ".", true},
		{"project_root_dot_does_not_match_outside_absolute", "/tmp/ntm/internal/cli/locks.go", ".", false},
		{"project_root_dot_does_not_match_parent_escape", "../other/repo/file.go", ".", false},
		{"project_root_dot_does_not_match_cleaned_parent_escape", "internal/../../other/repo/file.go", ".", false},
		// Suffix recursive glob
		{"suffix_recursive", "src/auth/handler.rs", "**/handler.rs", true},
		{"suffix_recursive_middle", "internal/cli/locks.go", "internal/**/*.go", true},
		{"suffix_recursive_middle_unrelated_ext", "internal/cli/locks.txt", "internal/**/*.go", false},
		{"prefix_recursive_suffix", "internal/cli/locks.go", "**/*.go", true},
		// Single-char wildcards
		{"single_segment_glob", "auth.rs", "*.rs", true},
		// bd-m85oy: an unqualified glob names basenames at any depth (the
		// Python server's reading), so it reaches src/auth.rs; a qualified
		// one still stays in its directory (below).
		{"single_segment_glob_any_depth", "src/auth.rs", "*.rs", true},
		{"single_segment_subdir_glob", "src/auth.rs", "src/*.rs", true},
		{"single_segment_subdir_glob_no_deep_crossing", "src/auth/handler.rs", "src/*.rs", false},
		// Empty pattern shouldn't match anything
		{"empty_pattern", "src/auth.rs", "", false},
		// Regression: empty pattern + absolute path must NOT match.
		// Without the explicit guard, HasPrefix("/abs/path", ""+"/")
		// would return true and incorrectly report `blocked` for
		// every absolute-path query whenever any reservation
		// somehow ended up with an empty path_pattern. This is the
		// shape that motivated the empty-pattern guard.
		{"empty_pattern_absolute_path", "/data/projects/foo", "", false},
		{"empty_pattern_root", "/", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := locksCheckBlockedBy(tc.pattern, tc.path, "")
			if got != tc.want {
				t.Fatalf("locks check of %q under reservation %q: blocked = %v, want %v",
					tc.path, tc.pattern, got, tc.want)
			}
		})
	}
}

func TestLocksComparableReservationPath_ProjectRelativeMatching(t *testing.T) {
	t.Parallel()
	projectKey := "/data/projects/ntm"
	cases := []struct {
		name        string
		path        string
		pattern     string
		wantMatch   bool
		wantPath    string
		wantPattern string
	}{
		{
			name:        "absolute_query_matches_relative_pattern",
			path:        "/data/projects/ntm/internal/cli/locks.go",
			pattern:     "internal/**",
			wantMatch:   true,
			wantPath:    "internal/cli/locks.go",
			wantPattern: "internal/**",
		},
		{
			name:        "relative_query_matches_absolute_pattern",
			path:        "internal/cli/locks.go",
			pattern:     "/data/projects/ntm/internal/**/*.go",
			wantMatch:   true,
			wantPath:    "internal/cli/locks.go",
			wantPattern: "internal/**/*.go",
		},
		{
			name:        "dotdot_query_matches_relative_pattern",
			path:        "/data/projects/ntm/internal/../go.mod",
			pattern:     "go.mod",
			wantMatch:   true,
			wantPath:    "go.mod",
			wantPattern: "go.mod",
		},
		{
			name:        "dot_segments_absolute_pattern_cleans_before_project_relative_compare",
			path:        "internal/cli/locks.go",
			pattern:     "/data/projects/ntm/./internal/cli/../cli/*.go",
			wantMatch:   true,
			wantPath:    "internal/cli/locks.go",
			wantPattern: "internal/cli/*.go",
		},
		{
			name:        "absolute_project_root_pattern_blocks_project_child",
			path:        "/data/projects/ntm/internal/cli/locks.go",
			pattern:     "/data/projects/ntm",
			wantMatch:   true,
			wantPath:    "internal/cli/locks.go",
			wantPattern: ".",
		},
		{
			name:        "absolute_project_root_pattern_blocks_project_root",
			path:        "/data/projects/ntm",
			pattern:     "/data/projects/ntm",
			wantMatch:   true,
			wantPath:    ".",
			wantPattern: ".",
		},
		{
			name:        "absolute_query_outside_project_stays_absolute",
			path:        "/tmp/ntm/internal/cli/locks.go",
			pattern:     "internal/**",
			wantMatch:   false,
			wantPath:    "/tmp/ntm/internal/cli/locks.go",
			wantPattern: "internal/**",
		},
		{
			name:        "project_root_pattern_does_not_block_outside_absolute_query",
			path:        "/tmp/ntm/internal/cli/locks.go",
			pattern:     "/data/projects/ntm",
			wantMatch:   false,
			wantPath:    "/tmp/ntm/internal/cli/locks.go",
			wantPattern: ".",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath := agentmail.ReservationPathKey(tc.path, projectKey)
			gotPattern := agentmail.ReservationPatternKey(tc.pattern, projectKey)
			if gotPath != tc.wantPath {
				t.Fatalf("comparable path = %q, want %q", gotPath, tc.wantPath)
			}
			if gotPattern != tc.wantPattern {
				t.Fatalf("comparable pattern = %q, want %q", gotPattern, tc.wantPattern)
			}
			if got := locksCheckBlockedBy(tc.pattern, tc.path, projectKey); got != tc.wantMatch {
				t.Fatalf("locks check of %q under reservation %q: blocked = %v, want %v", tc.path, tc.pattern, got, tc.wantMatch)
			}
		})
	}
}

// bd-53mbl: `ntm locks check` kept its own matcher and liveness rule. It
// read a reservation with no expiry as expired, so a legacy listing that
// omits expires_ts reported a held path as free, while the pre-commit guard
// blocked the same commit (agentmail TestCheckStagedReservationsCovers-
// ProjectSpellings pins the guard on the same spellings).
func TestSelectLocksCheckHolderAgreesWithTheGuard(t *testing.T) {
	t.Parallel()
	const project = "/data/projects/ntm"
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, pattern, path string
		expires             agentmail.FlexTime
		want                bool
	}{
		{"no expiry is active", "internal/cli/locks.go", "internal/cli/locks.go", agentmail.FlexTime{}, true},
		{"expired", "internal/cli/locks.go", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(-time.Second)}, false},
		{"absolute inside the project", project + "/internal/cli/locks.go", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, true},
		{"dot-slash glob", "./internal/cli/*.go", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, true},
		{"project root", project, "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, true},
		{"whitespace-padded reservation", " internal/cli/locks.go ", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, true},
		// bd-m85oy: as the Python server's guard reads it, at any depth.
		{"unqualified glob below the root", "*.go", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, true},
		{"dot-slash glob below the root", "./*.go", "internal/cli/locks.go", agentmail.FlexTime{Time: now.Add(time.Hour)}, false},
	} {
		reservations := []agentmail.FileReservation{{ID: 3, PathPattern: tc.pattern, AgentName: "OtherAgent", Exclusive: true, ExpiresTS: tc.expires}}
		if locked := selectLocksCheckHolder(reservations, "BlueLake", tc.path, project, now) != nil; locked != tc.want {
			t.Errorf("%s: reservation %q on %q: locks check blocked=%v, want %v", tc.name, tc.pattern, tc.path, locked, tc.want)
		}
	}
}

func TestSelectLocksCheckHolder_IgnoresSharedReservations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)
	future := agentmail.FlexTime{Time: now.Add(time.Hour)}
	reservations := []agentmail.FileReservation{
		{
			ID:          1,
			PathPattern: "internal/**",
			AgentName:   "OtherAgent",
			Exclusive:   false,
			ExpiresTS:   future,
		},
		{
			ID:          2,
			PathPattern: "internal/cli/*.go",
			AgentName:   "BlueLake",
			Exclusive:   false,
			ExpiresTS:   future,
		},
	}

	holder := selectLocksCheckHolder(reservations, "BlueLake", "internal/cli/locks.go", "/data/projects/ntm", now)
	if holder != nil {
		t.Fatalf("shared reservations must not decide locks check state; got holder %+v", *holder)
	}
}

func TestSelectLocksCheckHolder_PrefersOwnExclusiveReservation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)
	future := agentmail.FlexTime{Time: now.Add(time.Hour)}
	reservations := []agentmail.FileReservation{
		{
			ID:          1,
			PathPattern: "internal/**",
			AgentName:   "OtherAgent",
			Exclusive:   true,
			ExpiresTS:   future,
		},
		{
			ID:          2,
			PathPattern: "/data/projects/ntm/internal/cli/locks.go",
			AgentName:   "BlueLake",
			Exclusive:   true,
			ExpiresTS:   future,
		},
	}

	holder := selectLocksCheckHolder(reservations, "BlueLake", "internal/cli/locks.go", "/data/projects/ntm", now)
	if holder == nil {
		t.Fatal("holder = nil, want caller's own exclusive reservation")
	}
	if holder.ID != 2 {
		t.Fatalf("holder.ID = %d, want caller's own exclusive reservation ID 2", holder.ID)
	}
}

func TestSelectLocksCheckHolder_IgnoresInactiveReservations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 12, 12, 0, 0, 0, time.UTC)
	future := agentmail.FlexTime{Time: now.Add(time.Hour)}
	past := agentmail.FlexTime{Time: now.Add(-time.Minute)}
	releasedAt := agentmail.FlexTime{Time: now.Add(-30 * time.Second)}
	reservations := []agentmail.FileReservation{
		{
			ID:          2,
			PathPattern: "internal/**",
			AgentName:   "Expired",
			Exclusive:   true,
			ExpiresTS:   past,
		},
		{
			ID:          3,
			PathPattern: "internal/**",
			AgentName:   "Released",
			Exclusive:   true,
			ExpiresTS:   future,
			ReleasedTS:  &releasedAt,
		},
	}

	holder := selectLocksCheckHolder(reservations, "BlueLake", "internal/cli/locks.go", "/data/projects/ntm", now)
	if holder != nil {
		t.Fatalf("inactive reservations must not decide locks check state; got holder %+v", *holder)
	}

	// A reservation with no expiry is not inactive: missing expiry evidence
	// never clears an exclusive lease (bd-53mbl), as in the pre-commit guard.
	// It decides the check even behind the inactive ones.
	reservations = append(reservations, agentmail.FileReservation{
		ID:          1,
		PathPattern: "internal/**",
		AgentName:   "MissingExpiry",
		Exclusive:   true,
	})
	holder = selectLocksCheckHolder(reservations, "BlueLake", "internal/cli/locks.go", "/data/projects/ntm", now)
	if holder == nil || holder.AgentName != "MissingExpiry" {
		t.Fatalf("a reservation with no expiry must still block; got holder %+v", holder)
	}
}

// Pin the JSON envelope's contract: the four wrapper-facing fields
// (state, holder, audit_token, observed_at) are present in the
// stable shape, and `holder == null` cleanly distinguishes the
// `free` case from `held`/`blocked`. Wrappers depend on this for
// `jq '.holder == null'`-style filtering, so a future refactor
// that drops `omitempty` would break their integration silently.
func TestLocksCheckResult_FreeStateOmitsHolder(t *testing.T) {
	t.Parallel()
	observedAt := "2026-05-12T12:00:00Z"
	r := LocksCheckResult{
		Success:    true,
		Session:    "myproject",
		ProjectKey: "/data/projects/foo",
		Path:       "src/auth.rs",
		State:      "free",
		ObservedAt: observedAt,
		AuditToken: newLocksCheckAuditToken("foo", "src/auth.rs", observedAt),
	}
	bytes, err := jsonMarshalIndent(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(bytes)
	if strings.Contains(out, "\"holder\"") {
		t.Fatalf(
			"free state must omit holder field for jq filtering; got:\n%s",
			out,
		)
	}
	if !strings.Contains(out, "\"state\": \"free\"") {
		t.Fatalf("expected `\"state\": \"free\"` in output:\n%s", out)
	}
	if !strings.Contains(out, "\"audit_token\"") {
		t.Fatalf("expected audit_token field in output:\n%s", out)
	}
}

func TestLocksCheckResult_HeldStatePopulatesHolder(t *testing.T) {
	t.Parallel()
	observedAt := "2026-05-12T12:00:00Z"
	r := LocksCheckResult{
		Success:    true,
		Session:    "myproject",
		ProjectKey: "/data/projects/foo",
		Path:       "src/auth.rs",
		State:      "held",
		Holder: &LocksCheckHolder{
			Agent:         "agent-alpha",
			Reason:        "feature work",
			ExpiresAt:     "2026-05-12T13:00:00Z",
			Exclusive:     true,
			PathPattern:   "src/auth.rs",
			ReservationID: 42,
		},
		ObservedAt: observedAt,
		AuditToken: newLocksCheckAuditToken("foo", "src/auth.rs", observedAt),
	}
	bytes, err := jsonMarshalIndent(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(bytes)
	if !strings.Contains(out, "agent-alpha") {
		t.Fatalf("held state must serialize holder.agent; got:\n%s", out)
	}
	if !strings.Contains(out, "\"reservation_id\": 42") {
		t.Fatalf("held state must serialize reservation_id; got:\n%s", out)
	}
}

// S2-F6: a reservation listed with no expiry holds its path (ActiveAt), but
// `ntm locks check` reported it as expiring at 0001-01-01T00:00:00Z in both
// the JSON envelope and the terminal line. The JSON omits expires_at and the
// text says "no expiry"; a dated reservation keeps its expiry.
func TestLocksCheckHolderWithNoExpiry(t *testing.T) {
	t.Parallel()
	expires := time.Date(2026, 5, 12, 13, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		expires  agentmail.FlexTime
		wantJSON string
		wantText string
	}{
		{"no expiry", agentmail.FlexTime{}, "", "no expiry"},
		{"dated", agentmail.FlexTime{Time: expires}, `"expires_at": "2026-05-12T13:00:00Z"`, "2026-05-12T13:00:00Z"},
	} {
		reservation := agentmail.FileReservation{ID: 42, AgentName: "agent-alpha", PathPattern: "src/**", Exclusive: true, ExpiresTS: tc.expires}
		result := LocksCheckResult{Success: true, Path: "src/auth.rs", State: "blocked", Holder: newLocksCheckHolder(&reservation)}
		raw, err := jsonMarshalIndent(result)
		if err != nil {
			t.Fatal(err)
		}
		out := string(raw)
		if strings.Contains(out, "0001-01-01") || (tc.wantJSON == "") == strings.Contains(out, "expires_at") ||
			(tc.wantJSON != "" && !strings.Contains(out, tc.wantJSON)) || !strings.Contains(out, `"reservation_id": 42`) {
			t.Fatalf("%s: envelope:\n%s\nwant expires_at %q", tc.name, out, tc.wantJSON)
		}
		if got := result.Holder.expiryText(); got != tc.wantText {
			t.Fatalf("%s: terminal expiry = %q, want %q", tc.name, got, tc.wantText)
		}
	}
}

// jsonMarshalIndent serializes the LocksCheckResult envelope the
// same way the CLI does (two-space indent). Used by the
// envelope-shape tests above.
func jsonMarshalIndent(v interface{}) ([]byte, error) {
	return jsonEncodeIndent(v)
}
