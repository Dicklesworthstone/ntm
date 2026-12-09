package robot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestNewConflictDetector(t *testing.T) {

	t.Run("nil config uses defaults", func(t *testing.T) {
		cd := NewConflictDetector(nil)
		if cd.activityWindows == nil {
			t.Error("activityWindows not initialized")
		}
	})

	t.Run("with custom config", func(t *testing.T) {
		cfg := &ConflictDetectorConfig{
			RepoPath:   "/custom/path",
			ProjectKey: "test-project",
		}
		cd := NewConflictDetector(cfg)
		if cd.repoPath != "/custom/path" {
			t.Errorf("repoPath = %v, want /custom/path", cd.repoPath)
		}
		if cd.projectKey != "test-project" {
			t.Errorf("projectKey = %v, want test-project", cd.projectKey)
		}
	})
}

func TestParseGitStatusPorcelain(t *testing.T) {

	tests := []struct {
		name   string
		output string
		want   []GitFileStatus
	}{
		{
			name:   "empty output",
			output: "",
			want:   nil,
		},
		{
			name:   "modified file",
			output: " M file.go",
			want: []GitFileStatus{
				{Path: "file.go", Status: "M", Staged: false},
			},
		},
		{
			name:   "staged file",
			output: "M  file.go",
			want: []GitFileStatus{
				{Path: "file.go", Status: "M", Staged: true},
			},
		},
		{
			name:   "untracked file",
			output: "?? newfile.go",
			want: []GitFileStatus{
				{Path: "newfile.go", Status: "??", Staged: false},
			},
		},
		{
			name:   "multiple files",
			output: " M file1.go\nA  file2.go\n?? file3.go",
			want: []GitFileStatus{
				{Path: "file1.go", Status: "M", Staged: false},
				{Path: "file2.go", Status: "A", Staged: true},
				{Path: "file3.go", Status: "??", Staged: false},
			},
		},
		{
			name:   "renamed file",
			output: "R  old.go -> new.go",
			want: []GitFileStatus{
				{Path: "new.go", Status: "R", Staged: true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseGitStatusPorcelain(tt.output, "/nonexistent")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d results, want %d", len(got), len(tt.want))
			}
			for i, g := range got {
				w := tt.want[i]
				if g.Path != w.Path || g.Status != w.Status || g.Staged != w.Staged {
					t.Errorf("result[%d] = %+v, want %+v", i, g, w)
				}
			}
		})
	}
}

// bd-53mbl: robot routing kept its own matcher (matchesPattern), which read
// patterns as written and dropped reservations with no expiry, so it named
// different holders than the pre-commit guard for the same reservation. The
// routing cache and robot-diff now ask agentmail.ReservationCoversPath and
// FileReservation.ActiveAt. The pattern cases matchesPattern was pinned on
// keep their answers, except that a glob without '/' names root entries
// only, as Agent Mail grants it (mcp-agent-mail-core pattern_overlap.rs
// compiles globs with literal_separator); matchesPattern matched it against
// basenames at any depth.
func TestReservationCacheAndRobotDiffShareTheGuardMatcher(t *testing.T) {
	const project = "/test"
	live := agentmail.FlexTime{Time: time.Now().Add(time.Hour)}
	tests := []struct {
		filePath string
		pattern  string
		expires  agentmail.FlexTime
		want     bool
	}{
		// Exact matches
		{"file.go", "file.go", live, true},
		{"dir/file.go", "dir/file.go", live, true},
		{"file.go", "other.go", live, false},

		// Directory prefix matches
		{"dir/file.go", "dir", live, true},
		{"dir/sub/file.go", "dir", live, true},
		{"other/file.go", "dir", live, false},
		{"dir/file.go", "dir/", live, true},
		{"dir/sub/file.go", "dir/", live, true},
		{"other/file.go", "dir/", live, false},

		// Glob patterns
		{"file.go", "*.go", live, true},
		{"file.txt", "*.go", live, false},
		// bd-m85oy: a glob without '/' reaches any depth, as the Python
		// server's guard reads it (the Rust server: root entries only);
		// written "./*.go" it stays at the root, as both read it.
		{"dir/file.go", "*.go", live, true},
		{"dir/sub/file.go", "*.go", live, true},
		{"dir/file.go", "./*.go", live, false},
		{"dir/file.go", "dir/*.go", live, true},
		{"dir/sub/file.go", "dir/*.go", live, false},
		{"dir/sub/nested/file.go", "dir/*/*.go", live, false},

		// Directory glob patterns
		{"internal/robot/file.go", "internal/**", live, true},
		{"internal/file.go", "internal/**", live, true},
		{"external/file.go", "internal/**", live, false},
		{"/tmp/ntm/file.go", "", live, false},

		// Spellings the guard accepts, and a reservation with no expiry.
		{"internal/robot/file.go", "/test/internal/robot/file.go", live, true},
		{"internal/robot/file.go", "/test/internal/**", live, true},
		{"internal/robot/file.go", "./internal/robot/*.go", live, true},
		{"internal/robot/file.go", "/test", live, true},
		{"./internal/robot/file.go", "internal/robot/file.go", live, true},
		{"internal/robot/file.go", "internal/**", agentmail.FlexTime{}, true},
		{"internal/robot/file.go", "/elsewhere/internal/**", live, false},
	}

	detector := NewConflictDetector(&ConflictDetectorConfig{RepoPath: project, ProjectKey: project})
	for _, tt := range tests {
		reservations := []agentmail.FileReservation{{PathPattern: tt.pattern, AgentName: "GreenCastle", Exclusive: true, ExpiresTS: tt.expires}}
		cache := NewReservationCache(nil, project, 30*time.Second)
		cache.reservations = reservations
		routed := slices.Equal(cache.GetExclusiveHoldersForPath(tt.filePath), []string{"GreenCastle"})
		diffed := slices.Equal(detector.findReservationHolders(tt.filePath, reservations), []string{"GreenCastle"})
		if routed != tt.want || diffed != tt.want {
			t.Errorf("reservation %q on %q: routing holds=%v, robot-diff holds=%v, want %v", tt.pattern, tt.filePath, routed, diffed, tt.want)
		}
	}
}

// Routing affinity scores an agent by the named files its live reservations
// cover. A reservation spelled absolute inside the project, or listed with no
// expiry, is the agent's as much as a relative live one.
func TestAffinityMatchCountsGuardCoveredReservations(t *testing.T) {
	cfg := DefaultRoutingConfig()
	cfg.AgentMail.Enabled = true
	scorer := NewAgentScorer(cfg)
	cache := NewReservationCache(nil, "/test", 30*time.Second)
	cache.reservations = []agentmail.FileReservation{
		{AgentName: "GreenCastle", PathPattern: "/test/internal/robot/*.go", Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: time.Now().Add(time.Hour)}},
		{AgentName: "GreenCastle", PathPattern: "./docs", Exclusive: true}, // no expiry: live
	}
	scorer.SetReservationCache(cache)
	scorer.MapPaneToAgent("%1", "GreenCastle")
	agent := &ScoredAgent{PaneID: "%1"}
	if got := scorer.affinityMatch(agent, "Fix internal/robot/routing.go and docs/README.md"); got != 1 {
		t.Fatalf("affinityMatch = %v, want 1: GreenCastle holds both named files", got)
	}
}

func TestContainsAny(t *testing.T) {

	tests := []struct {
		name string
		a    []string
		b    []string
		want bool
	}{
		{"empty slices", nil, nil, false},
		{"a empty", nil, []string{"x"}, false},
		{"b empty", []string{"x"}, nil, false},
		{"no overlap", []string{"a", "b"}, []string{"c", "d"}, false},
		{"one overlap", []string{"a", "b"}, []string{"b", "c"}, true},
		{"all overlap", []string{"a", "b"}, []string{"a", "b"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsAny(tt.a, tt.b); got != tt.want {
				t.Errorf("containsAny() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConflictDetector_ScoreConflict(t *testing.T) {

	tests := []struct {
		name           string
		modifiers      []string
		holders        []string
		wantConfidence float64
		wantReason     ConflictReason
	}{
		{
			name:           "multiple modifiers - high conflict",
			modifiers:      []string{"%1", "%2"},
			holders:        nil,
			wantConfidence: 0.9,
			wantReason:     ReasonConcurrentActivity,
		},
		{
			name:           "single modifier with reservation - not holder",
			modifiers:      []string{"%1"},
			holders:        []string{"AgentB"},
			wantConfidence: 0.85,
			wantReason:     ReasonReservationViolation,
		},
		{
			name:           "multiple modifiers, none holds the reservation",
			modifiers:      []string{"%0", "%1"},
			holders:        []string{"AgentB"},
			wantConfidence: 0.85,
			wantReason:     ReasonReservationViolation,
		},
		{
			name:           "multiple modifiers, one registered as the holder",
			modifiers:      []string{"%0", "%2"},
			holders:        []string{"AgentB"},
			wantConfidence: 0.9,
			wantReason:     ReasonConcurrentActivity,
		},
		{
			name:           "single modifier registered as the holder",
			modifiers:      []string{"%2"},
			holders:        []string{"AgentB"},
			wantConfidence: 0.3,
			wantReason:     ReasonConcurrentActivity,
		},
		{
			name:           "single modifier, held by the session's own identity",
			modifiers:      []string{"%1"},
			holders:        []string{"SessionLock"},
			wantConfidence: 0.3,
			wantReason:     ReasonConcurrentActivity,
		},
		{
			name:           "multiple modifiers, held by the session's own identity",
			modifiers:      []string{"%0", "%1"},
			holders:        []string{"SessionLock"},
			wantConfidence: 0.9,
			wantReason:     ReasonConcurrentActivity,
		},
		{
			name:           "no modifier, multiple holders",
			modifiers:      nil,
			holders:        []string{"AgentA", "AgentB"},
			wantConfidence: 0.75,
			wantReason:     ReasonOverlappingReservations,
		},
		{
			name:           "no modifier, no holders",
			modifiers:      nil,
			holders:        nil,
			wantConfidence: 0.6,
			wantReason:     ReasonUnclaimedModification,
		},
		{
			name:           "single modifier, no holders - normal",
			modifiers:      []string{"%1"},
			holders:        nil,
			wantConfidence: 0.4,
			wantReason:     ReasonConcurrentActivity,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Pane %2 is registered in Agent Mail as AgentB; the session
			// itself (`ntm lock <session>`) as SessionLock.
			cd := NewConflictDetector(&ConflictDetectorConfig{
				PaneAgents:   map[string]string{"%2": "AgentB"},
				SessionAgent: "SessionLock",
			})
			conflict := &DetectedConflict{
				LikelyModifiers:    tt.modifiers,
				ReservationHolders: tt.holders,
			}
			cd.scoreConflict(conflict, len(tt.modifiers), len(tt.holders))

			if conflict.Confidence != tt.wantConfidence {
				t.Errorf("Confidence = %v, want %v", conflict.Confidence, tt.wantConfidence)
			}
			if conflict.Reason != tt.wantReason {
				t.Errorf("Reason = %v, want %v", conflict.Reason, tt.wantReason)
			}
		})
	}
}

func TestConflictDetector_FindLikelyModifiers(t *testing.T) {

	cd := NewConflictDetector(nil)
	now := time.Now()

	// Record activity for two panes
	cd.RecordActivity("%1", "claude", now.Add(-2*time.Minute), now.Add(-1*time.Minute), true)
	cd.RecordActivity("%2", "codex", now.Add(-30*time.Second), now.Add(30*time.Second), true)

	tests := []struct {
		name       string
		modifiedAt time.Time
		wantCount  int
	}{
		{
			name:       "modification during pane 1 activity",
			modifiedAt: now.Add(-90 * time.Second),
			wantCount:  1,
		},
		{
			name:       "modification during pane 2 activity",
			modifiedAt: now,
			wantCount:  1,
		},
		{
			name:       "modification during both activities",
			modifiedAt: now.Add(-30 * time.Second), // within tolerance of both
			wantCount:  2,
		},
		{
			name:       "modification outside all activities",
			modifiedAt: now.Add(-10 * time.Minute),
			wantCount:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := GitFileStatus{Path: "test.go", ModifiedAt: tt.modifiedAt}
			modifiers := cd.findLikelyModifiers(file)
			if len(modifiers) != tt.wantCount {
				t.Errorf("found %d modifiers, want %d", len(modifiers), tt.wantCount)
			}
		})
	}
}

func TestConflictDetector_FindReservationHolders(t *testing.T) {

	const project = "/work/repo"
	cd := NewConflictDetector(&ConflictDetectorConfig{RepoPath: project, ProjectKey: project})
	now := time.Now()

	ftNow := agentmail.FlexTime{Time: now}
	reservations := []agentmail.FileReservation{
		{
			PathPattern: "internal/**",
			AgentName:   "AgentA",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "*.go",
			AgentName:   "AgentB",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "cmd/**",
			AgentName:   "AgentC",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(-1 * time.Hour)}, // expired
		},
		{
			PathPattern: "docs/**",
			AgentName:   "AgentD",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
			ReleasedTS:  &ftNow, // released
		},
		{
			PathPattern: "**",
			AgentName:   "Observer",
			Exclusive:   false, // shared: observe-only, never a holder
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "/work/repo/web/app.ts", // absolute inside the project
			AgentName:   "AgentE",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "./scripts/build.sh",
			AgentName:   "AgentF",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "lib/ap?.rs",
			AgentName:   "AgentG",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "/elsewhere/repo/notes.txt", // another project's path
			AgentName:   "AgentH",
			Exclusive:   true,
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(1 * time.Hour)},
		},
		{
			PathPattern: "vendor/**", // listed with no expiry: live, as in the guard
			AgentName:   "AgentI",
			Exclusive:   true,
		},
	}

	// *.go names Go files at any depth, as the Python server's guard reads
	// it (bd-m85oy reversed bd-53mbl's root-only reading), so AgentB holds
	// every Go file it covers.
	tests := []struct {
		filePath string
		want     []string
	}{
		{"internal/robot/file.go", []string{"AgentA", "AgentB"}}, // internal/** and *.go
		{"main.go", []string{"AgentB"}},                          // *.go only
		{"cmd/app/main.go", []string{"AgentB"}},                  // cmd/** expired; *.go
		{"docs/readme.md", nil},                                  // docs/** released
		{"external/lib.c", nil},                                  // only the shared ** hold
		{"web/app.ts", []string{"AgentE"}},
		{"scripts/build.sh", []string{"AgentF"}},
		{"lib/app.rs", []string{"AgentG"}},
		{"notes.txt", nil},
		{"vendor/mod/x.go", []string{"AgentB", "AgentI"}}, // *.go and vendor/**
	}

	for _, tt := range tests {
		t.Run(tt.filePath, func(t *testing.T) {
			holders := cd.findReservationHolders(tt.filePath, reservations)
			if !slices.Equal(holders, tt.want) {
				t.Errorf("holders = %v, want %v", holders, tt.want)
			}
		})
	}
}

func TestConflictDetector_DetectConflicts_Integration(t *testing.T) {
	// This test requires a git repository, skip if not in one
	if _, err := os.Stat(".git"); os.IsNotExist(err) {
		// Try parent directories
		wd, _ := os.Getwd()
		for i := 0; i < 5; i++ {
			wd = filepath.Dir(wd)
			if _, err := os.Stat(filepath.Join(wd, ".git")); err == nil {
				break
			}
			if i == 4 {
				t.Skip("not in a git repository")
			}
		}
	}

	cd := NewConflictDetector(&ConflictDetectorConfig{})
	now := time.Now()

	// Record some activity
	cd.RecordActivity("%1", "claude", now.Add(-5*time.Minute), now, true)

	// Detect conflicts (may be empty if working tree is clean)
	conflicts, err := cd.DetectConflicts(context.Background())
	if err != nil {
		t.Logf("DetectConflicts returned error (may be expected): %v", err)
		return
	}

	// Just verify the function runs without panic
	t.Logf("Detected %d potential conflicts", len(conflicts))
}

// TestGetDiffReportsReservationViolationFromAgentMail drives the --robot-diff
// handler (GetDiff) over a real tmux session and a real git repository. Agent
// Mail is an httptest server speaking the reservation resources/read protocol
// of the Rust server (rows without project_id, then a project read), because a
// test binary may not reach a developer's real server. Everything between the
// handler and that server is production code (bd-g8ihy).
func TestGetDiffReportsReservationViolationFromAgentMail(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	// os.UserConfigDir ignores XDG_CONFIG_HOME on macOS; HOME isolates the
	// session agent registry on both platforms.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "app.go"), []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "src", "app.go"), []byte("package src\n\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The one active reservation the server reports; each subtest sets it.
	var rowMu sync.Mutex
	var row map[string]any
	reserve := func(agentName, pattern string, exclusive bool) {
		rowMu.Lock()
		defer rowMu.Unlock()
		row = map[string]any{"id": 11, "agent": agentName, "path_pattern": pattern, "exclusive": exclusive,
			"reason": "bd-proof", "created_ts": "2026-01-01T00:00:00Z", "expires_ts": "2099-01-01T00:00:00Z"}
	}
	var reservationReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var req agentmail.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		params, _ := req.Params.(map[string]interface{})
		uri, _ := params["uri"].(string)
		var text string
		switch {
		case req.Method == "resources/read" && uri == "resource://project/"+url.PathEscape(repo):
			text = fmt.Sprintf(`{"id":7,"slug":"diff-proof","human_key":%q}`, repo)
		case req.Method == "resources/read" && strings.HasPrefix(uri, "resource://file_reservations/"+url.PathEscape(repo)+"?"):
			reservationReads.Add(1)
			rowMu.Lock()
			rows, _ := json.Marshal([]map[string]any{row})
			rowMu.Unlock()
			text = string(rows)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID,
				Error: &agentmail.JSONRPCError{Code: -32601, Message: "unexpected " + req.Method + " " + uri}})
			return
		}
		raw, _ := json.Marshal(map[string]any{"contents": []map[string]any{{"text": text, "mimeType": "application/json"}}})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	}))
	t.Cleanup(server.Close)
	t.Setenv("AGENT_MAIL_URL", server.URL+"/")

	session := fmt.Sprintf("ntm-test-diff-reservation-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, repo); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })
	panes, err := tmux.GetPanes(session)
	if err != nil || len(panes) != 1 {
		t.Fatalf("GetPanes = %+v, %v; want one pane", panes, err)
	}

	// diffReserved runs GetDiff with src/app.go reserved as given and returns
	// the conflict reported for it (nil when none).
	diffReserved := func(t *testing.T, agentName, pattern string, exclusive bool) (*DiffConflict, *DiffOutput) {
		t.Helper()
		reserve(agentName, pattern, exclusive)
		out, err := GetDiff(DiffOptions{Session: session, Since: 15 * time.Minute, ProjectDir: repo})
		if err != nil || out == nil || !out.Success {
			t.Fatalf("GetDiff = %+v, %v", out, err)
		}
		for i := range out.Files.PotentialConflicts {
			if out.Files.PotentialConflicts[i].File == "src/app.go" {
				return &out.Files.PotentialConflicts[i], out
			}
		}
		return nil, out
	}
	diff := func(t *testing.T, reservedBy string) (*DiffConflict, *DiffOutput) {
		t.Helper()
		return diffReserved(t, reservedBy, "src/app.go", true)
	}
	// requireReservationsJudged fails unless the run read the reservations and
	// did not skip the check, so an absent violation is a verdict rather than
	// a read that never happened.
	requireReservationsJudged := func(t *testing.T, readsBefore int32, out *DiffOutput) {
		t.Helper()
		if reservationReads.Load() == readsBefore {
			t.Fatal("robot-diff never read Agent Mail reservations")
		}
		if out.AgentHints != nil && strings.Contains(strings.Join(out.AgentHints.ConflictWarnings, "\n"), "Reservation check skipped") {
			t.Fatalf("reservation check was skipped: %v", out.AgentHints.ConflictWarnings)
		}
	}
	requireViolation := func(t *testing.T, conflict *DiffConflict, out *DiffOutput, holderName string) {
		t.Helper()
		if conflict == nil || conflict.Reason != string(ReasonReservationViolation) || conflict.Confidence < 0.85 {
			t.Fatalf("src/app.go conflict = %+v, want reservation_violation; files=%+v hints=%+v", conflict, out.Files, out.AgentHints)
		}
		if out.AgentHints == nil || !strings.Contains(strings.Join(out.AgentHints.ConflictWarnings, "\n"), "reserved by "+holderName) {
			t.Fatalf("warnings must name the holder %s: %+v", holderName, out.AgentHints)
		}
	}

	t.Run("reserved by an agent outside the session", func(t *testing.T) {
		before := reservationReads.Load()
		conflict, out := diff(t, "OtherAgent")
		requireReservationsJudged(t, before, out)
		requireViolation(t, conflict, out, "OtherAgent")
	})

	// git reports src/app.go; agents also reserve it absolute, ./-prefixed or
	// as a ?/[ glob, which `ntm locks` and the pre-commit guard both honour.
	for _, spelling := range []struct{ name, pattern string }{
		{"absolute in the project", repo + "/src/app.go"},
		{"dot-slash prefixed", "./src/app.go"},
		{"question glob", "src/ap?.go"},
		{"bracket glob", "src/[a]pp.go"},
	} {
		t.Run("reservation spelled "+spelling.name, func(t *testing.T) {
			before := reservationReads.Load()
			conflict, out := diffReserved(t, "OtherAgent", spelling.pattern, true)
			requireReservationsJudged(t, before, out)
			requireViolation(t, conflict, out, "OtherAgent")
		})
	}

	// A shared hold is observe-only, as in `ntm locks check` and the guard.
	t.Run("shared reservation by an agent outside the session", func(t *testing.T) {
		before := reservationReads.Load()
		conflict, out := diffReserved(t, "OtherAgent", "src/app.go", false)
		requireReservationsJudged(t, before, out)
		if conflict != nil && conflict.Reason == string(ReasonReservationViolation) {
			t.Fatalf("a shared reservation was reported as violated: %+v (warnings %v)", conflict, out.AgentHints)
		}
	})

	// Live run on macOS: `ntm --robot-diff` from /dp/ntm (a symlink to the
	// checkout) sent /dp/ntm as the project key and the real server answered
	// "Project not found". The server keys projects by resolved path, as this
	// fixture does.
	t.Run("checkout reached through a symlink", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "checkout-link")
		if err := os.Symlink(repo, alias); err != nil {
			t.Fatal(err)
		}
		reserve("OtherAgent", "src/app.go", true)
		out, err := GetDiff(DiffOptions{Session: session, Since: 15 * time.Minute, ProjectDir: alias})
		if err != nil || out == nil || !out.Success {
			t.Fatalf("GetDiff = %+v, %v", out, err)
		}
		var found bool
		for _, c := range out.Files.PotentialConflicts {
			found = found || (c.File == "src/app.go" && c.Reason == string(ReasonReservationViolation))
		}
		if !found {
			t.Fatalf("symlinked checkout lost the reservation check: files=%+v hints=%+v", out.Files, out.AgentHints)
		}
	})

	t.Run("reserved by the agent registered for the pane", func(t *testing.T) {
		registry := agentmail.NewSessionAgentRegistry(session, repo)
		registry.AddAgent(panes[0].Title, panes[0].ID, "HolderAgent")
		registry.SetPanePID(panes[0].ID, panes[0].PID)
		if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
			t.Fatalf("SaveSessionAgentRegistry: %v", err)
		}
		before := reservationReads.Load()
		conflict, out := diff(t, "HolderAgent")
		requireReservationsJudged(t, before, out)
		if conflict != nil && conflict.Reason == string(ReasonReservationViolation) {
			t.Fatalf("the holder's own pane was reported as violating its reservation: %+v (warnings %v)", conflict, out.AgentHints)
		}
	})

	// `ntm lock <session> <paths>` reserves under the session's own identity
	// (agent.json), not under any pane's. One recorded for another project
	// holds nothing here and must not hide a violation.
	t.Run("session identity recorded for another project", func(t *testing.T) {
		other, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := agentmail.SaveSessionAgent(session, other, &agentmail.SessionAgentInfo{AgentName: "ForeignLock", ProjectKey: other}); err != nil {
			t.Fatalf("SaveSessionAgent: %v", err)
		}
		before := reservationReads.Load()
		conflict, out := diff(t, "ForeignLock")
		requireReservationsJudged(t, before, out)
		requireViolation(t, conflict, out, "ForeignLock")
	})

	t.Run("reserved by the session's own ntm lock identity", func(t *testing.T) {
		if err := agentmail.SaveSessionAgent(session, repo, &agentmail.SessionAgentInfo{AgentName: "SessionLock", ProjectKey: repo}); err != nil {
			t.Fatalf("SaveSessionAgent: %v", err)
		}
		before := reservationReads.Load()
		conflict, out := diff(t, "SessionLock")
		requireReservationsJudged(t, before, out)
		if conflict != nil && conflict.Reason == string(ReasonReservationViolation) {
			t.Fatalf("the session's own lock was reported as violated by its pane: %+v (warnings %v)", conflict, out.AgentHints)
		}
		// The session identity covers its own panes only, not other holders.
		before = reservationReads.Load()
		conflict, out = diff(t, "OtherAgent")
		requireReservationsJudged(t, before, out)
		requireViolation(t, conflict, out, "OtherAgent")
	})

	t.Run("Agent Mail unreachable is reported, not silent", func(t *testing.T) {
		t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")
		conflict, out := diff(t, "OtherAgent")
		if conflict != nil && conflict.Reason == string(ReasonReservationViolation) {
			t.Fatalf("no reservations were readable, yet a violation was reported: %+v", conflict)
		}
		if out.AgentHints == nil || !strings.Contains(strings.Join(out.AgentHints.ConflictWarnings, "\n"), "Reservation check skipped") {
			t.Fatalf("an unreadable Agent Mail must be disclosed: %+v", out.AgentHints)
		}
	})
}

func TestExtractCodeBlocks(t *testing.T) {

	tests := []struct {
		name    string
		content string
		want    []CodeBlock
	}{
		{
			name:    "empty content",
			content: "",
			want:    nil,
		},
		{
			name:    "no code blocks",
			content: "Just some text\nwithout code blocks",
			want:    nil,
		},
		{
			name:    "single code block with language",
			content: "Some text\n```go\nfunc main() {}\n```\nMore text",
			want: []CodeBlock{
				{Language: "go", Content: "func main() {}", LineStart: 2, LineEnd: 4},
			},
		},
		{
			name:    "code block without language",
			content: "```\nplain text\n```",
			want: []CodeBlock{
				{Language: "", Content: "plain text", LineStart: 1, LineEnd: 3},
			},
		},
		{
			name:    "multiple code blocks",
			content: "```python\nprint('hello')\n```\nSome text\n```javascript\nconsole.log('hi');\n```",
			want: []CodeBlock{
				{Language: "python", Content: "print('hello')", LineStart: 1, LineEnd: 3},
				{Language: "javascript", Content: "console.log('hi');", LineStart: 5, LineEnd: 7},
			},
		},
		{
			name:    "multiline code block",
			content: "```go\npackage main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n```",
			want: []CodeBlock{
				{Language: "go", Content: "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}", LineStart: 1, LineEnd: 9},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractCodeBlocks(tt.content)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d blocks, want %d", len(got), len(tt.want))
			}
			for i, g := range got {
				w := tt.want[i]
				if g.Language != w.Language {
					t.Errorf("block[%d].Language = %q, want %q", i, g.Language, w.Language)
				}
				if g.Content != w.Content {
					t.Errorf("block[%d].Content = %q, want %q", i, g.Content, w.Content)
				}
				if g.LineStart != w.LineStart {
					t.Errorf("block[%d].LineStart = %d, want %d", i, g.LineStart, w.LineStart)
				}
				if g.LineEnd != w.LineEnd {
					t.Errorf("block[%d].LineEnd = %d, want %d", i, g.LineEnd, w.LineEnd)
				}
			}
		})
	}
}

func TestExtractFileMentions(t *testing.T) {

	tests := []struct {
		name      string
		content   string
		wantCount int
	}{
		{
			name:      "empty content",
			content:   "",
			wantCount: 0,
		},
		{
			name:      "no file paths",
			content:   "Just some regular text",
			wantCount: 0,
		},
		{
			name:      "single file path",
			content:   "Modified internal/robot/file.go",
			wantCount: 1,
		},
		{
			name:      "relative path",
			content:   "Reading ./config.yaml",
			wantCount: 1,
		},
		{
			name:      "multiple paths",
			content:   "Updated src/main.go and internal/api/handler.go",
			wantCount: 2,
		},
		{
			name:      "path with extension only",
			content:   "Check main.go for details",
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractFileMentions(tt.content)
			if len(got) != tt.wantCount {
				t.Errorf("got %d mentions, want %d: %+v", len(got), tt.wantCount, got)
			}
		})
	}
}

func TestInferFileAction(t *testing.T) {

	tests := []struct {
		line       string
		path       string
		wantAction string
		minConf    float64
	}{
		{"Created internal/robot/file.go", "internal/robot/file.go", FileActionCreated, 0.8},
		{"Creating new file", "file.go", FileActionCreated, 0.8},
		{"Modified src/main.go", "src/main.go", FileActionModified, 0.8},
		{"Updating the handler", "handler.go", FileActionModified, 0.5},
		{"Deleted old/file.go", "old/file.go", FileActionDeleted, 0.8},
		{"Reading config.yaml", "config.yaml", FileActionRead, 0.8},
		{"Some file mentioned", "file.go", FileActionUnknown, 0.0},
	}

	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			action, conf := inferFileAction(tt.line, tt.path)
			if action != tt.wantAction {
				t.Errorf("action = %q, want %q", action, tt.wantAction)
			}
			if conf < tt.minConf {
				t.Errorf("confidence = %.2f, want >= %.2f", conf, tt.minConf)
			}
		})
	}
}

func TestExtractCommands(t *testing.T) {

	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "empty content",
			content: "",
			want:    nil,
		},
		{
			name:    "no commands",
			content: "Just some text",
			want:    nil,
		},
		{
			name:    "dollar command",
			content: "$ go test ./...",
			want:    []string{"go test ./..."},
		},
		{
			name:    "percent command",
			content: "% ls -la",
			want:    []string{"ls -la"},
		},
		{
			name:    "multiple commands",
			content: "$ git status\n$ git add .\n$ git commit -m 'test'",
			want:    []string{"git status", "git add .", "git commit -m 'test'"},
		},
		{
			name:    "skip python REPL",
			content: ">>> print('hello')",
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractCommands(tt.content)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d commands, want %d", len(got), len(tt.want))
			}
			for i, g := range got {
				if g.Command != tt.want[i] {
					t.Errorf("command[%d] = %q, want %q", i, g.Command, tt.want[i])
				}
			}
		})
	}
}

func TestParseExitCode(t *testing.T) {

	tests := []struct {
		line string
		want *int
	}{
		{"exit code: 0", intPtr(0)},
		{"exit code: 1", intPtr(1)},
		{"Exit: 127", intPtr(127)},
		{"returned 0", intPtr(0)},
		{"status: 1", intPtr(1)},
		{"[0]", intPtr(0)},
		{"no exit code here", nil},
		{"", nil},
	}

	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			got := parseExitCode(tt.line)
			if tt.want == nil && got != nil {
				t.Errorf("got %d, want nil", *got)
			} else if tt.want != nil && got == nil {
				t.Errorf("got nil, want %d", *tt.want)
			} else if tt.want != nil && got != nil && *got != *tt.want {
				t.Errorf("got %d, want %d", *got, *tt.want)
			}
		})
	}
}

func intPtr(i int) *int {
	return &i
}

// =============================================================================
// countErrors
// =============================================================================

func TestCountErrors(t *testing.T) {

	tests := []struct {
		name  string
		lines []string
		want  int
	}{
		{"empty", nil, 0},
		{"no errors", []string{"ok", "success", "done"}, 0},
		{"error:", []string{"error: something went wrong"}, 1},
		{"Error!", []string{"Error! compilation failed"}, 1},
		{"failed:", []string{"build failed: exit 1"}, 1},
		{"fatal:", []string{"fatal: ref not found"}, 1},
		{"panic:", []string{"panic: nil pointer"}, 1},
		{"multiple", []string{
			"starting build",
			"error: syntax error",
			"error: undefined var",
			"panic: runtime error",
		}, 3},
		{"case insensitive", []string{"ERROR: caps", "Failed: mixed"}, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := countErrors(tt.lines)
			if got != tt.want {
				t.Errorf("countErrors() = %d, want %d", got, tt.want)
			}
		})
	}
}

// =============================================================================
// extractKeyActions
// =============================================================================

func TestExtractKeyActions(t *testing.T) {

	t.Run("empty", func(t *testing.T) {
		actions := extractKeyActions(nil, 5)
		if len(actions) != 0 {
			t.Errorf("expected empty, got %v", actions)
		}
	})

	t.Run("summary prefix", func(t *testing.T) {
		lines := []string{
			"some output",
			"Summary: Added authentication middleware",
			"more output",
		}
		actions := extractKeyActions(lines, 5)
		found := false
		for _, a := range actions {
			if strings.Contains(a, "Added authentication middleware") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected summary content, got %v", actions)
		}
	})

	t.Run("action verbs", func(t *testing.T) {
		lines := []string{
			"Created new handler for /api/users",
			"Fixed authentication bug in middleware",
			"Modified the config parser",
			"Implemented retry logic",
		}
		actions := extractKeyActions(lines, 10)
		if len(actions) < 4 {
			t.Errorf("expected at least 4 actions, got %d: %v", len(actions), actions)
		}
	})

	t.Run("respects max", func(t *testing.T) {
		lines := []string{
			"Created file1",
			"Created file2",
			"Created file3",
			"Created file4",
			"Created file5",
		}
		actions := extractKeyActions(lines, 3)
		if len(actions) > 3 {
			t.Errorf("expected max 3 actions, got %d", len(actions))
		}
	})

	t.Run("skips short lines", func(t *testing.T) {
		lines := []string{
			"ok",       // too short
			"Created.", // too short
			"Created a new file for handling authentication requests",
		}
		actions := extractKeyActions(lines, 5)
		if len(actions) != 1 {
			t.Errorf("expected 1 action (long one), got %d: %v", len(actions), actions)
		}
	})

	t.Run("priority ordering", func(t *testing.T) {
		// Priority 1 items should come before priority 2/3
		lines := []string{
			"Testing the new feature now",     // testing = priority 3
			"Fixed critical security bug",     // fixed = priority 1
			"Added helper function for utils", // added = priority 2
		}
		actions := extractKeyActions(lines, 3)
		// Fixed should appear before Testing due to priority
		fixedIdx, testingIdx := -1, -1
		for i, a := range actions {
			if strings.Contains(strings.ToLower(a), "fixed") {
				fixedIdx = i
			}
			if strings.Contains(strings.ToLower(a), "testing") {
				testingIdx = i
			}
		}
		if fixedIdx >= 0 && testingIdx >= 0 && fixedIdx > testingIdx {
			t.Errorf("fixed (priority 1) should come before testing (priority 3), got actions: %v", actions)
		}
	})
}

// =============================================================================
// cleanActionLine
// =============================================================================

func TestCleanActionLine(t *testing.T) {

	tests := []struct {
		input string
		want  string
	}{
		{"simple text", "simple text"},
		{"- bullet point", "bullet point"},
		{"* asterisk point", "asterisk point"},
		{"• unicode bullet", "unicode bullet"},
		{"1. numbered item", "numbered item"},
		{"[x] checkbox done", "checkbox done"},
		{"[ ] checkbox empty", "checkbox empty"},
		{"  leading spaces  ", "leading spaces"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := cleanActionLine(tt.input)
			if got != tt.want {
				t.Errorf("cleanActionLine(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCleanActionLine_Truncation(t *testing.T) {

	longLine := strings.Repeat("a", 100)
	result := cleanActionLine(longLine)
	if len(result) > 83 { // 80 + "..."
		t.Errorf("expected truncation, got len=%d", len(result))
	}
	if !strings.HasSuffix(result, "...") {
		t.Errorf("expected ... suffix, got %q", result)
	}
}

// =============================================================================
// formatDuration (synthesis.go version)
// =============================================================================

// =============================================================================
// FormatSessionSummaryText
// =============================================================================
