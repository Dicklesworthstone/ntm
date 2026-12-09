package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/cass"
)

func TestNewGenerator(t *testing.T) {
	g := NewGenerator("/tmp/testproject")

	if g.projectDir != "/tmp/testproject" {
		t.Errorf("expected projectDir=/tmp/testproject, got %s", g.projectDir)
	}
	if g.logger == nil {
		t.Error("expected non-nil logger")
	}
}

// Test patterns for Claude agent output
func TestAnalyzeOutputClaudePatterns(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		wantGoal     string
		wantNext     string
		wantBlockers int
	}{
		{
			name:     "Claude I've completed pattern",
			input:    "I've completed implementing the authentication module.",
			wantGoal: "implementing the authentication module",
		},
		{
			name:     "Claude Done pattern",
			input:    "Done: refactored the login handler",
			wantGoal: "refactored the login handler",
		},
		{
			name:     "Claude Finished pattern",
			input:    "Finished: unit tests for the API",
			wantGoal: "unit tests for the API",
		},
		{
			name:     "Claude checkmark pattern",
			input:    "✓ Fixed the null pointer bug",
			wantGoal: "Fixed the null pointer bug",
		},
		{
			name:     "Claude successfully pattern",
			input:    "Successfully migrated the database schema.",
			wantGoal: "migrated the database schema",
		},
		{
			name:     "Claude implemented pattern",
			input:    "Implemented rate limiting for the API.",
			wantGoal: "rate limiting for the API",
		},
		{
			name:     "Next step pattern",
			input:    "Done: feature X\nNext: add tests",
			wantGoal: "feature X",
			wantNext: "add tests",
		},
		{
			name:     "TODO pattern",
			input:    "TODO: refactor the error handling",
			wantNext: "refactor the error handling",
		},
		{
			name:         "Error blocker",
			input:        "Error: connection refused to database",
			wantBlockers: 1,
		},
		{
			name:         "Multiple blockers",
			input:        "Error: first issue\nFailed: second issue\nBlocked by: third issue",
			wantBlockers: 3,
		},
	}

	g := NewGenerator("/tmp")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := g.analyzeOutput([]byte(tt.input))

			if tt.wantGoal != "" && result.accomplishment != tt.wantGoal {
				t.Errorf("accomplishment = %q, want %q", result.accomplishment, tt.wantGoal)
			}
			if tt.wantNext != "" && result.nextStep != tt.wantNext {
				t.Errorf("nextStep = %q, want %q", result.nextStep, tt.wantNext)
			}
			if tt.wantBlockers > 0 && len(result.blockers) != tt.wantBlockers {
				t.Errorf("blockers = %d, want %d", len(result.blockers), tt.wantBlockers)
			}
		})
	}
}

// Test patterns for Codex agent output
func TestAnalyzeOutputCodexPatterns(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantGoal string
	}{
		{
			name:     "Codex DONE pattern",
			input:    "[DONE] Implemented the caching layer",
			wantGoal: "Implemented the caching layer",
		},
		{
			name:     "Codex Completed task pattern",
			input:    "Completed task: user registration flow",
			wantGoal: "user registration flow",
		},
	}

	g := NewGenerator("/tmp")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := g.analyzeOutput([]byte(tt.input))

			if result.accomplishment != tt.wantGoal {
				t.Errorf("accomplishment = %q, want %q", result.accomplishment, tt.wantGoal)
			}
		})
	}
}

// Test patterns for Gemini agent output
func TestAnalyzeOutputGeminiPatterns(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantGoal string
	}{
		{
			name:     "Gemini Task complete pattern",
			input:    "Task complete: database migration",
			wantGoal: "database migration",
		},
	}

	g := NewGenerator("/tmp")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := g.analyzeOutput([]byte(tt.input))

			if result.accomplishment != tt.wantGoal {
				t.Errorf("accomplishment = %q, want %q", result.accomplishment, tt.wantGoal)
			}
		})
	}
}

func TestAnalyzeOutputDecisions(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantDecisions map[string]string
	}{
		{
			name:  "Decided to pattern",
			input: "I decided to use Redis because it's faster for our use case.",
			wantDecisions: map[string]string{
				"use Redis": "it's faster for our use case",
			},
		},
		{
			name:  "Chose over pattern",
			input: "Chose PostgreSQL over MySQL because of better JSON support.",
			wantDecisions: map[string]string{
				"PostgreSQL": "MySQL",
			},
		},
		{
			name:  "Using for pattern",
			input: "Using JWT for authentication",
			wantDecisions: map[string]string{
				"JWT": "authentication",
			},
		},
	}

	g := NewGenerator("/tmp")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := g.analyzeOutput([]byte(tt.input))

			for key, wantVal := range tt.wantDecisions {
				if got, ok := result.decisions[key]; !ok || got != wantVal {
					t.Errorf("decision[%q] = %q, want %q", key, got, wantVal)
				}
			}
		})
	}
}

func TestEnrichWithGitState(t *testing.T) {
	// Skip if not in a git repo
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)

	// Initialize git repo
	if err := os.MkdirAll(filepath.Join(tmpDir, ".git"), 0755); err != nil {
		t.Skip("could not create .git dir")
	}

	h := New("test-session").WithGoalAndNow("Goal", "Now")

	// EnrichWithGitState may fail in temp dir without real git, but shouldn't panic
	err := g.EnrichWithGitState(t.Context(), h)
	// We just verify it doesn't panic - error is expected in non-git dirs
	_ = err
}

func TestEnrichWithGitStateInGitRepo(t *testing.T) {
	// Use the actual project directory which should be a git repo
	projectDir := "/data/projects/ntm"
	if _, err := os.Stat(filepath.Join(projectDir, ".git")); err != nil {
		t.Skip("not in ntm git repo")
	}

	g := NewGenerator(projectDir)
	h := New("test-session").WithGoalAndNow("Goal", "Now")

	err := g.EnrichWithGitState(t.Context(), h)
	if err != nil {
		t.Logf("EnrichWithGitState returned error (may be expected): %v", err)
	}

	// Should have populated git_branch finding
	if h.Findings != nil {
		if branch, ok := h.Findings["git_branch"]; ok {
			if branch == "" {
				t.Error("git_branch finding should not be empty")
			}
		}
	}
}

func TestEnrichWithGitStateCanceledProbeDoesNotPoisonLaterCall(t *testing.T) {
	g := NewGenerator(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	probeCalls := 0
	g.commandOutput = func(callCtx context.Context, _ string, _ time.Duration, name string, args ...string) ([]byte, error) {
		if name != "git" {
			t.Fatalf("command = %q, want git", name)
		}
		if len(args) >= 2 && args[0] == "rev-parse" {
			probeCalls++
			if probeCalls == 1 {
				cancel()
				return nil, callCtx.Err()
			}
			return []byte("true\n"), nil
		}

		switch args[0] {
		case "diff":
			return []byte("modified.go\n"), nil
		case "ls-files":
			return []byte("created.go\n"), nil
		case "branch":
			return []byte("main\n"), nil
		case "log":
			return []byte("abc1234 test commit\n"), nil
		default:
			t.Fatalf("unexpected git args: %v", args)
			return nil, nil
		}
	}

	if err := g.EnrichWithGitState(ctx, New("first")); !errors.Is(err, context.Canceled) {
		t.Fatalf("first enrichment error = %v, want context.Canceled", err)
	}

	h := New("second")
	if err := g.EnrichWithGitState(t.Context(), h); err != nil {
		t.Fatalf("live enrichment after cancellation failed: %v", err)
	}
	if probeCalls != 2 {
		t.Fatalf("git probe calls = %d, want 2", probeCalls)
	}
	if len(h.Files.Modified) != 1 || h.Files.Modified[0] != "modified.go" {
		t.Fatalf("modified files = %v, want [modified.go]", h.Files.Modified)
	}
	if len(h.Files.Created) != 1 || h.Files.Created[0] != "created.go" {
		t.Fatalf("created files = %v, want [created.go]", h.Files.Created)
	}
	if h.Findings["git_branch"] != "main" {
		t.Fatalf("git branch = %q, want main", h.Findings["git_branch"])
	}
}

// Utility function tests

func TestParseLines(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected []string
	}{
		{
			name:     "simple lines",
			input:    []byte("line1\nline2\nline3"),
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "with empty lines",
			input:    []byte("line1\n\nline2\n\n\nline3"),
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "with whitespace",
			input:    []byte("  line1  \n\tline2\t\n  line3  "),
			expected: []string{"line1", "line2", "line3"},
		},
		{
			name:     "empty input",
			input:    []byte(""),
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseLines(tt.input)
			if len(result) != len(tt.expected) {
				t.Errorf("len = %d, want %d", len(result), len(tt.expected))
				return
			}
			for i, v := range result {
				if v != tt.expected[i] {
					t.Errorf("result[%d] = %q, want %q", i, v, tt.expected[i])
				}
			}
		})
	}
}

func TestUniqueStrings(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "with duplicates",
			input:    []string{"a", "b", "a", "c", "b"},
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "no duplicates",
			input:    []string{"a", "b", "c"},
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "empty",
			input:    []string{},
			expected: nil,
		},
		{
			name:     "all same",
			input:    []string{"a", "a", "a"},
			expected: []string{"a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := uniqueStrings(tt.input)
			if len(result) != len(tt.expected) {
				t.Errorf("len = %d, want %d", len(result), len(tt.expected))
				return
			}
			for i, v := range result {
				if v != tt.expected[i] {
					t.Errorf("result[%d] = %q, want %q", i, v, tt.expected[i])
				}
			}
		})
	}
}

func TestTruncateGen(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		max      int
		expected string
	}{
		{"short", "hello", 10, "hello"},
		{"exact", "hello", 5, "hello"},
		{"truncate", "hello world", 5, "hello"},
		{"empty", "", 5, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := truncateGen(tt.input, tt.max)
			if result != tt.expected {
				t.Errorf("truncateGen(%q, %d) = %q, want %q", tt.input, tt.max, result, tt.expected)
			}
		})
	}
}

// Benchmark tests

func BenchmarkAnalyzeOutput(b *testing.B) {
	g := NewGenerator("/tmp")
	output := []byte(`
I've completed implementing the authentication module. This included:
- Added JWT token validation
- Implemented refresh token flow
- Added rate limiting

Successfully migrated the database schema.

Next: Add comprehensive unit tests for the login flow

TODO: Update the API documentation

Error: Some edge case failed during testing
Failed: One integration test is flaky
	`)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g.analyzeOutput(output)
	}
}

// =============================================================================
// GenerateHandoff Tests
// =============================================================================

func TestGenerateHandoffBasic(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()
	no := false

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		AgentName:        "test-agent",
		AgentType:        "cc",
		PaneID:           "test__cc_1",
		Goal:             "Implemented feature X",
		Now:              "Write tests next",
		IncludeBeads:     &no,
		IncludeAgentMail: &no,
		IncludeCASS:      &no,
	}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	// Verify basic fields
	if h.Session != "test-session" {
		t.Errorf("Session = %q, want test-session", h.Session)
	}
	if h.Goal != "Implemented feature X" {
		t.Errorf("Goal = %q, want 'Implemented feature X'", h.Goal)
	}
	if h.Now != "Write tests next" {
		t.Errorf("Now = %q, want 'Write tests next'", h.Now)
	}
	if h.AgentType != "cc" {
		t.Errorf("AgentType = %q, want 'cc'", h.AgentType)
	}
	if h.PaneID != "test__cc_1" {
		t.Errorf("PaneID = %q, want 'test__cc_1'", h.PaneID)
	}

	// With explicit goal, should be marked complete
	if h.Status != StatusComplete {
		t.Errorf("Status = %q, want %q", h.Status, StatusComplete)
	}
}

func TestGenerateHandoffWithOutputAnalysis(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()
	no := false

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		Output:           []byte("I've completed implementing the auth module.\nNext: add tests"),
		IncludeBeads:     &no,
		IncludeAgentMail: &no,
		IncludeCASS:      &no,
	}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	// Should extract goal from output
	if h.Goal != "implementing the auth module" {
		t.Errorf("Goal = %q, want 'implementing the auth module'", h.Goal)
	}
}

// bd-mbcc8: a generated handoff (the next agent's first prompt) must carry
// done_this_session and next drawn from the session's assignment ledger. The
// ledger is written through the real assignment store, exactly as `ntm assign`
// and the work coordinator write it, and read back by the production generator.
func TestGenerateHandoffFillsDoneAndNextFromSessionLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const session = "handoff-ledger"
	// The tmux session started before any of this ledger's rows.
	installSessionCreatedTmux(t, time.Now().Add(-time.Hour))

	store := assignment.NewStore(session)
	mustAssign := func(beadID, title string, pane int) {
		t.Helper()
		if _, err := store.Assign(beadID, title, pane, "claude", "", "work on "+beadID); err != nil {
			t.Fatalf("Assign(%s): %v", beadID, err)
		}
	}
	mustAssign("bd-first", "Wire the scan ticker to real totals", 1)
	if err := store.MarkWorking("bd-first"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCompleted("bd-first"); err != nil {
		t.Fatal(err)
	}
	mustAssign("bd-second", "Record averted rotations", 1)
	if err := store.MarkCompleted("bd-second"); err != nil {
		t.Fatal(err)
	}
	mustAssign("bd-active", "Finish the handoff ledger", 2)
	if err := store.MarkWorking("bd-active"); err != nil {
		t.Fatal(err)
	}
	mustAssign("bd-queued", "Review the dashboard", 3)
	mustAssign("bd-broken", "Port the scanner", 4)
	if err := store.MarkFailed("bd-broken", "agent crashed"); err != nil {
		t.Fatal(err)
	}

	opts := GenerateHandoffOptions{SessionName: session, Goal: "Shipped ledger work", Now: "Pick up the active bead"}
	opts.DisableIntegrations()
	h, err := NewGenerator(t.TempDir()).GenerateHandoff(context.Background(), opts)
	if err != nil {
		t.Fatalf("GenerateHandoff: %v", err)
	}

	wantDone := []TaskRecord{
		{Task: "bd-first: Wire the scan ticker to real totals"},
		{Task: "bd-second: Record averted rotations"},
	}
	if len(h.DoneThisSession) != len(wantDone) {
		t.Fatalf("DoneThisSession = %+v, want %+v", h.DoneThisSession, wantDone)
	}
	for i := range wantDone {
		if h.DoneThisSession[i].Task != wantDone[i].Task {
			t.Fatalf("DoneThisSession[%d] = %q, want %q (all: %+v)", i, h.DoneThisSession[i].Task, wantDone[i].Task, h.DoneThisSession)
		}
	}
	wantNext := []string{
		"Continue bd-active: Finish the handoff ledger (working, pane 2)",
		"Continue bd-queued: Review the dashboard (assigned, pane 3)",
		"Retry or reassign failed bd-broken: Port the scanner (agent crashed)",
	}
	if strings.Join(h.Next, "\n") != strings.Join(wantNext, "\n") {
		t.Fatalf("Next = %q, want %q", h.Next, wantNext)
	}
	for _, w := range h.Warnings {
		if w.Source == "assignments" {
			t.Fatalf("readable ledger produced an enrichment warning: %+v", w)
		}
	}

	data, err := MarshalYAML(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"done_this_session:", "bd-first: Wire the scan ticker", "next:", "Continue bd-active"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("serialized handoff missing %q:\n%s", want, data)
		}
	}
}

// installSessionCreatedTmux points the tmux client at a stub tmux whose only
// answer is #{session_created}: created as Unix seconds, or, for a zero
// created, a failure like tmux's for a session that does not exist. The
// generator's real tmux.SessionCreatedAtContext call runs against it.
func installSessionCreatedTmux(t *testing.T, created time.Time) {
	t.Helper()
	answer := `printf "can't find session\n" >&2; exit 1`
	if !created.IsZero() {
		answer = fmt.Sprintf("printf '%%s\\n' %d; exit 0", created.Unix())
	}
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = '#{session_created}' ]; then\n    " + answer + "\n  fi\ndone\nexit 1\n"
	stub := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", stub)
}

// Review E2: the assignment ledger is keyed by session name and outlives the
// tmux session (re-spawn relies on that), so a session re-spawned under the
// same name finds the earlier incarnation's rows. Only rows whose state began
// at or after this tmux session was created are its done and next work.
func TestGenerateHandoffScopesLedgerToCurrentTmuxSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const session = "handoff-respawn"
	sessionStart := time.Now().Add(-time.Hour).Truncate(time.Second)
	installSessionCreatedTmux(t, sessionStart)
	lastWeek := sessionStart.Add(-7 * 24 * time.Hour)
	thisSession := sessionStart.Add(10 * time.Minute)

	store := assignment.NewStore(session)
	for _, row := range []struct {
		beadID, title string
		pane          int
		status        assignment.AssignmentStatus
		assignedAt    time.Time
		endedAt       time.Time // completion or failure time
	}{
		{"bd-old-done", "Finished last week", 1, assignment.StatusCompleted, lastWeek, lastWeek.Add(time.Hour)},
		{"bd-old-working", "Abandoned last week", 2, assignment.StatusWorking, lastWeek, time.Time{}},
		{"bd-old-failed", "Failed last week", 3, assignment.StatusFailed, lastWeek, lastWeek.Add(time.Hour)},
		{"bd-carried-done", "Assigned last week, finished now", 1, assignment.StatusCompleted, lastWeek, thisSession},
		{"bd-new-done", "Finished this session", 1, assignment.StatusCompleted, thisSession, thisSession.Add(time.Minute)},
		{"bd-new-working", "Working this session", 2, assignment.StatusWorking, thisSession, time.Time{}},
		{"bd-new-failed", "Failed this session", 3, assignment.StatusFailed, thisSession, thisSession.Add(time.Minute)},
	} {
		if _, err := store.Assign(row.beadID, row.title, row.pane, "claude", "", "work on "+row.beadID); err != nil {
			t.Fatalf("Assign(%s): %v", row.beadID, err)
		}
		var err error
		switch row.status {
		case assignment.StatusWorking:
			err = store.MarkWorking(row.beadID)
		case assignment.StatusCompleted:
			err = store.MarkCompleted(row.beadID)
		case assignment.StatusFailed:
			err = store.MarkFailed(row.beadID, "agent crashed")
		}
		if err != nil {
			t.Fatalf("mark %s %s: %v", row.beadID, row.status, err)
		}
		// Backdate the row to when it happened.
		a := store.Assignments[row.beadID]
		a.AssignedAt = row.assignedAt
		ended := row.endedAt
		switch row.status {
		case assignment.StatusCompleted:
			a.CompletedAt = &ended
		case assignment.StatusFailed:
			a.FailedAt = &ended
		}
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}

	opts := GenerateHandoffOptions{SessionName: session, Goal: "g", Now: "n"}
	opts.DisableIntegrations()
	h, err := NewGenerator(t.TempDir()).GenerateHandoff(context.Background(), opts)
	if err != nil {
		t.Fatalf("GenerateHandoff: %v", err)
	}
	var done []string
	for _, rec := range h.DoneThisSession {
		done = append(done, rec.Task)
	}
	wantDone := []string{
		"bd-carried-done: Assigned last week, finished now",
		"bd-new-done: Finished this session",
	}
	if strings.Join(done, "\n") != strings.Join(wantDone, "\n") {
		t.Fatalf("DoneThisSession = %q, want only this session's completions %q", done, wantDone)
	}
	wantNext := []string{
		"Continue bd-new-working: Working this session (working, pane 2)",
		"Retry or reassign failed bd-new-failed: Failed this session (agent crashed)",
	}
	if strings.Join(h.Next, "\n") != strings.Join(wantNext, "\n") {
		t.Fatalf("Next = %q, want only this session's rows %q", h.Next, wantNext)
	}
	for _, w := range h.Warnings {
		if w.Source == "assignments" {
			t.Fatalf("readable ledger and session start produced an enrichment warning: %+v", w)
		}
	}
}

// Without the running session's start the ledger cannot be scoped to it: the
// handoff reports that instead of presenting every earlier incarnation's rows
// as this session's work.
func TestGenerateHandoffReportsUnscopableSessionLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const session = "handoff-gone"
	installSessionCreatedTmux(t, time.Time{})

	store := assignment.NewStore(session)
	if _, err := store.Assign("bd-row", "Some earlier work", 1, "claude", "", "work on bd-row"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCompleted("bd-row"); err != nil {
		t.Fatal(err)
	}

	opts := GenerateHandoffOptions{SessionName: session, Goal: "g", Now: "n"}
	opts.DisableIntegrations()
	h, err := NewGenerator(t.TempDir()).GenerateHandoff(context.Background(), opts)
	if err != nil {
		t.Fatalf("GenerateHandoff: %v", err)
	}
	if len(h.DoneThisSession) != 0 || len(h.Next) != 0 {
		t.Fatalf("unscoped ledger produced work items: done=%+v next=%q", h.DoneThisSession, h.Next)
	}
	found := false
	for _, w := range h.Warnings {
		if w.Source == "assignments" && strings.Contains(w.Message, "session start") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing session start was not reported: warnings=%+v", h.Warnings)
	}
}

// A corrupt ledger must surface as an enrichment warning, never as a session
// that completed nothing and has nothing next.
func TestGenerateHandoffReportsUnreadableSessionLedger(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const session = "handoff-corrupt"
	ledger := filepath.Join(home, ".ntm", "sessions", session, "assignments.json")
	if err := os.MkdirAll(filepath.Dir(ledger), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledger, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := GenerateHandoffOptions{SessionName: session, Goal: "g", Now: "n"}
	opts.DisableIntegrations()
	h, err := NewGenerator(t.TempDir()).GenerateHandoff(context.Background(), opts)
	if err != nil {
		t.Fatalf("GenerateHandoff: %v", err)
	}
	if len(h.DoneThisSession) != 0 || len(h.Next) != 0 {
		t.Fatalf("corrupt ledger produced work items: done=%+v next=%q", h.DoneThisSession, h.Next)
	}
	found := false
	for _, w := range h.Warnings {
		if w.Source == "assignments" && strings.Contains(w.Message, "assignment ledger") {
			found = true
		}
	}
	if !found {
		t.Fatalf("corrupt ledger was not reported: warnings=%+v", h.Warnings)
	}
}

func TestGenerateHandoffExplicitGoalOverridesAnalysis(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()
	no := false

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Explicit goal",
		Output:           []byte("I've completed implementing something else.\nNext: do stuff"),
		IncludeBeads:     &no,
		IncludeAgentMail: &no,
		IncludeCASS:      &no,
	}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	// Explicit goal should override analysis
	if h.Goal != "Explicit goal" {
		t.Errorf("Goal = %q, want 'Explicit goal'", h.Goal)
	}
}

func TestGenerateHandoffWithTokenInfo(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()
	no := false

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Test goal",
		Now:              "Test now",
		TokensUsed:       80000,
		TokensMax:        100000,
		IncludeBeads:     &no,
		IncludeAgentMail: &no,
		IncludeCASS:      &no,
	}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	if h.TokensUsed != 80000 {
		t.Errorf("TokensUsed = %d, want 80000", h.TokensUsed)
	}
	if h.TokensMax != 100000 {
		t.Errorf("TokensMax = %d, want 100000", h.TokensMax)
	}
	if h.TokensPct != 80.0 {
		t.Errorf("TokensPct = %f, want 80.0", h.TokensPct)
	}
}

func TestGenerateHandoffDisableIntegrations(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	g.commandOutput = func(_ context.Context, _ string, _ time.Duration, name string, _ ...string) ([]byte, error) {
		if name == "br" {
			t.Fatalf("DisableIntegrations unexpectedly invoked br")
		}
		return nil, errors.New("not a git repo")
	}
	cassSpy := &mockCASSSearcher{installed: true}
	ctx := context.Background()

	falseVal := false
	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		AgentName:        "test-agent",
		Goal:             "Test goal",
		Now:              "Test now",
		IncludeBeads:     &falseVal,
		IncludeAgentMail: &falseVal,
		IncludeCASS:      &falseVal,
		CASSClient:       cassSpy}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	if cassSpy.calls != 0 {
		t.Fatalf("expected 0 CASS calls when DisableIntegrations() used, got %d", cassSpy.calls)
	}
	// Should not have beads, agent mail, or CASS data
	if len(h.ActiveBeads) > 0 {
		t.Errorf("expected no active beads when disabled, got %d", len(h.ActiveBeads))
	}
	if len(h.AgentMailThreads) > 0 {
		t.Errorf("expected no agent mail threads when disabled, got %d", len(h.AgentMailThreads))
	}
	if cassSpy.installChecks != 0 || cassSpy.calls != 0 || len(h.CMMemories) != 0 {
		t.Fatalf("disabled CASS was consulted: checks=%d calls=%d memories=%v", cassSpy.installChecks, cassSpy.calls, h.CMMemories)
	}
}

func TestGenerateHandoffStatusInference(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	tests := []struct {
		name        string
		output      []byte
		goal        string
		wantStatus  string
		wantOutcome string
	}{
		{
			name:        "complete with goal",
			goal:        "Completed task",
			wantStatus:  StatusComplete,
			wantOutcome: OutcomeSucceeded,
		},
		{
			name:        "blocked with errors",
			output:      []byte("Error: something failed\nFailed: another thing"),
			wantStatus:  StatusBlocked,
			wantOutcome: OutcomePartialMinus,
		},
		{
			name:        "partial without goal",
			output:      []byte("Did some work but no completion marker"),
			wantStatus:  StatusPartial,
			wantOutcome: OutcomePartialPlus,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := GenerateHandoffOptions{
				SessionName: "test",
				Goal:        tt.goal,
				Output:      tt.output}
			opts.DisableIntegrations()

			h, err := g.GenerateHandoff(ctx, opts)
			if err != nil {
				t.Fatalf("GenerateHandoff failed: %v", err)
			}

			if h.Status != tt.wantStatus {
				t.Errorf("Status = %q, want %q", h.Status, tt.wantStatus)
			}
			if h.Outcome != tt.wantOutcome {
				t.Errorf("Outcome = %q, want %q", h.Outcome, tt.wantOutcome)
			}
		})
	}
}

func TestGenerateHandoffJSONSerializable(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	opts := GenerateHandoffOptions{
		SessionName: "test-session",
		AgentName:   "test-agent",
		AgentType:   "cc",
		Goal:        "Implemented feature",
		Now:         "Write tests",
		TokensUsed:  50000,
		TokensMax:   100000}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	// Add some data to verify serialization
	h.AddDecision("architecture", "microservices")
	h.AddFinding("bottleneck", "database")
	h.ActiveBeads = []string{"bd-1234: Test bead"}
	h.AgentMailThreads = []string{"[thread-1] Test message (from: agent-a)"}

	// Should serialize to JSON without error
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("JSON marshal failed: %v", err)
	}

	// Verify it's valid JSON by unmarshaling
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("JSON unmarshal failed: %v", err)
	}

	// Verify key fields are present (Go's json.Marshal uses field names when no json tags)
	// The struct uses yaml tags, so json.Marshal uses exported field names: Session, Goal, etc.
	if parsed["Session"] != "test-session" {
		t.Errorf("Session = %v, want test-session", parsed["Session"])
	}
	if parsed["Goal"] != "Implemented feature" {
		t.Errorf("Goal = %v, want 'Implemented feature'", parsed["Goal"])
	}

	// Also verify JSON is non-empty and has expected structure
	if len(data) < 100 {
		t.Errorf("JSON output too short: %d bytes", len(data))
	}
}

func TestGenerateHandoffOptionsDefault(t *testing.T) {
	tmpDir := t.TempDir()
	// Exercise nil integration switches without querying host installations.
	t.Setenv("PATH", t.TempDir())
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	// Minimal options - should still work
	opts := GenerateHandoffOptions{
		SessionName: "minimal-session",
	}

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}

	if h.Session != "minimal-session" {
		t.Errorf("Session = %q, want minimal-session", h.Session)
	}

	// Should default to partial status when no goal
	if h.Status != StatusPartial {
		t.Errorf("Status = %q, want %q", h.Status, StatusPartial)
	}
}

func TestFetchAgentMailThreadsPrefersNewestUniqueThreadEntry(t *testing.T) {
	g := NewGenerator(t.TempDir())
	threadID := "thread-1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		result, err := json.Marshal(map[string]interface{}{
			"result": []agentmail.InboxMessage{
				{
					ID:         1,
					Subject:    "Old status",
					From:       "BlueLake",
					ThreadID:   &threadID,
					CreatedTS:  agentmail.FlexTime{Time: time.Date(2026, 3, 31, 17, 0, 0, 0, time.UTC)},
					Importance: "normal",
				},
				{
					ID:         2,
					Subject:    "Second thread",
					From:       "GreenStone",
					CreatedTS:  agentmail.FlexTime{Time: time.Date(2026, 3, 31, 18, 0, 0, 0, time.UTC)},
					Importance: "normal",
				},
				{
					ID:         3,
					Subject:    "Latest status",
					From:       "BlueLake",
					ThreadID:   &threadID,
					CreatedTS:  agentmail.FlexTime{Time: time.Date(2026, 3, 31, 19, 0, 0, 0, time.UTC)},
					Importance: "URGENT",
				},
			},
		})
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}); err != nil {
			t.Fatalf("encode response: %v", err)
		}
	}))
	defer server.Close()

	client := agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
	threads, err := g.fetchAgentMailThreads(context.Background(), client, "/data/projects/ntm", "BlueLake")
	if err != nil {
		t.Fatalf("fetchAgentMailThreads: %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("len(threads) = %d, want 2 (%v)", len(threads), threads)
	}
	if got := threads[0]; got != "⚠️ [thread-1] Latest status (from: BlueLake)" {
		t.Fatalf("threads[0] = %q, want newest urgent thread entry", got)
	}
	if got := threads[1]; got != "Second thread (from: GreenStone)" {
		t.Fatalf("threads[1] = %q, want second newest distinct thread", got)
	}
}

func TestEnrichWithAgentMailPreservesMidflightCancellation(t *testing.T) {
	tests := []struct {
		name         string
		cancelMethod string
	}{
		{name: "fetch inbox", cancelMethod: "fetch_inbox"},
		{name: "file reservations", cancelMethod: "resources/read"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reached := make(chan struct{}, 1)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Availability is probed with a cheap liveness GET before any
				// MCP tool call (ntm#295); answer it like a live server.
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"ok"}`))
					return
				}
				var req agentmail.JSONRPCRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}

				method := req.Method
				if req.Method == "tools/call" {
					if params, ok := req.Params.(map[string]interface{}); ok {
						if name, ok := params["name"].(string); ok {
							method = name
						}
					}
				}
				if method == tt.cancelMethod {
					select {
					case reached <- struct{}{}:
					default:
					}
					cancel()
				}

				var result json.RawMessage
				switch method {
				case "health_check":
					result = json.RawMessage(`{"status":"ok"}`)
				case "fetch_inbox":
					result = json.RawMessage(`[]`)
				case "resources/read":
					result = json.RawMessage(`{"contents":[{"text":"[]"}]}`)
				default:
					t.Errorf("unexpected Agent Mail method %q", method)
					result = json.RawMessage(`{}`)
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(agentmail.JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  result,
				})
			}))
			defer server.Close()

			client := agentmail.NewClient(agentmail.WithBaseURL(server.URL + "/"))
			g := NewGenerator(t.TempDir())
			err := g.enrichWithAgentMail(ctx, New("test-session"), GenerateHandoffOptions{
				AgentName:       "BlackSeal",
				ProjectKey:      t.TempDir(),
				AgentMailClient: client,
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("enrichWithAgentMail error = %v, want context.Canceled", err)
			}
			select {
			case <-reached:
			default:
				t.Fatalf("Agent Mail phase %q was not reached", tt.cancelMethod)
			}
		})
	}
}

func TestGetInProgressBeadsNoBeads(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)

	// In temp dir with no beads, should return nil
	beads, err := g.getInProgressBeads(t.Context(), "")
	if err != nil {
		t.Fatalf("getInProgressBeads failed: %v", err)
	}

	// br not available or no beads - should return nil
	if len(beads) > 0 {
		t.Logf("beads found (may be expected in dev environment): %v", beads)
	}
}

func TestGetInProgressBeadsPreservesMidflightCancellation(t *testing.T) {
	g := NewGenerator(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	g.commandOutput = func(callCtx context.Context, _ string, _ time.Duration, name string, _ ...string) ([]byte, error) {
		if name != "br" {
			t.Fatalf("command = %q, want br", name)
		}
		cancel()
		return nil, callCtx.Err()
	}

	beads, err := g.getInProgressBeads(ctx, "BlackSeal")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("getInProgressBeads error = %v, want context.Canceled", err)
	}
	if beads != nil {
		t.Fatalf("beads = %v, want nil", beads)
	}
}

type mockCASSSearcher struct {
	installed     bool
	installChecks int
	resp          *cass.SearchResponse
	err           error
	search        func(context.Context, cass.SearchOptions) (*cass.SearchResponse, error)
	calls         int
	lastOpts      cass.SearchOptions
}

func (m *mockCASSSearcher) IsInstalled() bool {
	m.installChecks++
	return m.installed
}

func (m *mockCASSSearcher) Search(ctx context.Context, opts cass.SearchOptions) (*cass.SearchResponse, error) {
	m.calls++
	m.lastOpts = opts
	if m.search != nil {
		return m.search(ctx, opts)
	}
	if m.err != nil {
		return nil, m.err
	}
	return m.resp, nil
}

func TestGenerateHandoffWithCASSProvenance(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	includeBeads := false
	includeAgentMail := false
	includeCASS := true
	line := 42
	client := &mockCASSSearcher{
		installed: true,
		resp: &cass.SearchResponse{
			Hits: []cass.SearchHit{
				{
					SourcePath: "sessions/a.jsonl",
					LineNumber: &line,
					Agent:      "claude",
					SessionID:  "sess-a",
					Score:      0.91,
					Snippet:    "Fix webhook retry ordering regression.",
				},
				{
					SourcePath: "sessions/a.jsonl",
					LineNumber: &line,
					Agent:      "claude",
					SessionID:  "sess-a",
					Score:      0.89,
					Snippet:    "Fix webhook retry ordering regression.",
				},
				{
					SourcePath: "sessions/b.jsonl",
					Agent:      "codex",
					SessionID:  "sess-b",
					Score:      0.71,
					Snippet:    "Add deterministic queue dry diagnostics.",
				},
			},
		},
	}

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Ship causality feature",
		Now:              "Write CASS-backed handoff",
		IncludeBeads:     &includeBeads,
		IncludeAgentMail: &includeAgentMail,
		IncludeCASS:      &includeCASS,
		CASSClient:       client,
	}

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("expected 1 CASS call, got %d", client.calls)
	}
	if client.lastOpts.Workspace != tmpDir {
		t.Fatalf("workspace = %q, want %q", client.lastOpts.Workspace, tmpDir)
	}
	if client.lastOpts.Since != "30d" {
		t.Fatalf("since = %q, want 30d", client.lastOpts.Since)
	}
	if len(h.CMMemories) != 2 {
		t.Fatalf("expected 2 deduped cass memories, got %d (%v)", len(h.CMMemories), h.CMMemories)
	}
	if !strings.HasPrefix(h.CMMemories[0], "cass:sessions/a.jsonl#L42 [agent=claude, session=sess-a, score=0.91]") {
		t.Fatalf("unexpected first memory: %q", h.CMMemories[0])
	}
	if !strings.HasPrefix(h.CMMemories[1], "cass:sessions/b.jsonl [agent=codex, session=sess-b, score=0.71]") {
		t.Fatalf("unexpected second memory: %q", h.CMMemories[1])
	}
	if got := h.Findings["cass_hit_count"]; got != "2" {
		t.Fatalf("cass_hit_count = %q, want 2", got)
	}
	if strings.TrimSpace(h.Findings["cass_query"]) == "" {
		t.Fatal("expected cass_query finding to be set")
	}
}

func TestGenerateHandoffCASSGracefulDegradation(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	includeBeads := false
	includeAgentMail := false
	includeCASS := true
	client := &mockCASSSearcher{
		installed: true,
		err:       cass.ErrNotInitialized,
	}

	opts := GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Ship feature",
		Now:              "Continue",
		IncludeBeads:     &includeBeads,
		IncludeAgentMail: &includeAgentMail,
		IncludeCASS:      &includeCASS,
		CASSClient:       client,
	}

	h, err := g.GenerateHandoff(ctx, opts)
	if err != nil {
		t.Fatalf("GenerateHandoff failed: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("expected 1 CASS call, got %d", client.calls)
	}
	if len(h.CMMemories) != 0 {
		t.Fatalf("expected no cass memories on degraded mode, got %v", h.CMMemories)
	}
}

type handoffCASSExecutor func(context.Context, ...string) ([]byte, error)

func (run handoffCASSExecutor) Run(ctx context.Context, args ...string) ([]byte, error) {
	return run(ctx, args...)
}

func TestGenerateHandoffDistinguishesChildAndCallerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		parentTimeout time.Duration
		childTimeout  time.Duration
		cancelParent  bool
		childError    error
		wantError     error
	}{
		{name: "child deadline preserves handoff", childTimeout: 20 * time.Millisecond},
		{name: "child cancellation preserves handoff", childTimeout: time.Second, childError: fmt.Errorf("history request canceled: %w", context.Canceled)},
		{name: "caller cancellation aborts", childTimeout: time.Second, cancelParent: true, wantError: context.Canceled},
		{name: "caller deadline aborts", parentTimeout: 20 * time.Millisecond, childTimeout: time.Second, wantError: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.parentTimeout > 0 {
				deadlineCtx, deadlineCancel := context.WithTimeout(ctx, tc.parentTimeout)
				defer deadlineCancel()
				ctx = deadlineCtx
			}
			calls := 0
			client := cass.NewClient(cass.WithTimeout(tc.childTimeout), cass.WithExecutor(handoffCASSExecutor(
				func(callCtx context.Context, args ...string) ([]byte, error) {
					calls++
					if len(args) == 0 || args[0] != "search" {
						t.Fatalf("unexpected CASS operation: %v", args)
					}
					if tc.cancelParent {
						cancel()
					}
					if tc.childError != nil {
						return nil, tc.childError
					}
					<-callCtx.Done()
					return nil, callCtx.Err()
				},
			)))
			no := false
			h, err := NewGenerator("").GenerateHandoff(ctx, GenerateHandoffOptions{
				SessionName: "source-timeout", Goal: "Implemented recovery", Now: "Continue validating recovery",
				IncludeBeads: &no, IncludeAgentMail: &no, CASSClient: client,
			})
			if calls != 1 {
				t.Fatalf("CASS calls = %d, want one real-client search", calls)
			}
			if tc.wantError != nil {
				if !errors.Is(err, tc.wantError) || h != nil {
					t.Fatalf("caller cancellation was not fatal: handoff=%+v error=%v, want %v", h, err, tc.wantError)
				}
				return
			}
			if err != nil || ctx.Err() != nil || h == nil {
				t.Fatalf("optional source aborted healthy caller: handoff=%+v error=%v parent=%v", h, err, ctx.Err())
			}
			if h.Goal != "Implemented recovery" || h.Now != "Continue validating recovery" ||
				h.Status != StatusComplete || h.Outcome != OutcomeSucceeded || len(h.CMMemories) != 0 {
				t.Fatalf("optional source changed saved work or invented history: %+v", h)
			}
			if len(h.Warnings) != 1 || h.Warnings[0].Source != "cass" || h.Warnings[0].Message == "" {
				t.Fatalf("missing source degradation evidence: %+v", h.Warnings)
			}

			projectDir := t.TempDir()
			path, err := NewWriter(projectDir).Write(h, "source-timeout")
			if err != nil {
				t.Fatalf("save degraded handoff: %v", err)
			}
			restored, err := NewReader(projectDir).Read(path)
			if err != nil || len(restored.Warnings) != 1 || restored.Warnings[0] != h.Warnings[0] || restored.Goal != h.Goal || restored.Now != h.Now {
				t.Fatalf("saved handoff lost degradation evidence: restored=%+v error=%v", restored, err)
			}
		})
	}
}

func TestGenerateHandoffMailTimeoutPreservesOtherEnrichment(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
				URI  string `json:"uri"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Errorf("decode enrichment request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var result any
		switch {
		case rpc.Method == "tools/call" && rpc.Params.Name == "fetch_inbox":
			http.Error(w, "inbox request timed out", http.StatusRequestTimeout)
			return
		case rpc.Method == "resources/read" && strings.HasPrefix(rpc.Params.URI, "resource://file_reservations/"):
			result = map[string]any{"contents": []map[string]any{{"text": `[{"id":91,"project_id":73,"agent_name":"BlueLake","path_pattern":"internal/**","exclusive":true,"reason":"implementation","created_ts":"2026-01-02T03:04:05Z","expires_ts":"2099-01-01T00:00:00Z"}]`}}}
		case rpc.Method == "resources/read" && strings.HasPrefix(rpc.Params.URI, "resource://project/"):
			result = map[string]any{"contents": []map[string]any{{"text": `{"id":73,"slug":"project","human_key":"/project"}`}}}
		default:
			t.Errorf("unexpected enrichment request: %s %+v", rpc.Method, rpc.Params)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	defer server.Close()
	no := false
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, err := NewGenerator("").GenerateHandoff(ctx, GenerateHandoffOptions{
		SessionName: "mail-timeout", AgentName: "BlueLake", ProjectKey: "/project",
		Goal: "Preserve work and reservations", Now: "Continue safely from the saved leases",
		IncludeBeads: &no, IncludeCASS: &no,
		AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL), agentmail.WithToken("")),
	})
	if err != nil || ctx.Err() != nil || h == nil {
		t.Fatalf("inbox timeout aborted handoff: handoff=%+v error=%v parent=%v", h, err, ctx.Err())
	}
	if len(h.AgentMailThreads) != 0 || h.ReservationTransfer == nil || len(h.ReservationTransfer.Reservations) != 1 || h.ReservationTransfer.Reservations[0].ID != 91 {
		t.Fatalf("inbox timeout discarded independently available reservations: %+v", h)
	}
	if len(h.Warnings) != 1 || h.Warnings[0].Source != "agent_mail_threads" {
		t.Fatalf("incomplete inbox was not distinguished from an empty inbox: %+v", h.Warnings)
	}
}

func TestGenerateHandoffPreservesCASSCancellation(t *testing.T) {
	g := NewGenerator("")
	ctx, cancel := context.WithCancel(context.Background())
	includeBeads := false
	includeAgentMail := false
	includeCASS := true
	client := &mockCASSSearcher{
		installed: true,
		search: func(callCtx context.Context, _ cass.SearchOptions) (*cass.SearchResponse, error) {
			cancel()
			return nil, callCtx.Err()
		},
	}

	h, err := g.GenerateHandoff(ctx, GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Preserve cancellation",
		Now:              "Search prior context",
		IncludeBeads:     &includeBeads,
		IncludeAgentMail: &includeAgentMail,
		IncludeCASS:      &includeCASS,
		CASSClient:       client,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GenerateHandoff error = %v, want context.Canceled", err)
	}
	if h != nil {
		t.Fatalf("handoff = %#v, want nil after cancellation", h)
	}
	if client.calls != 1 {
		t.Fatalf("CASS calls = %d, want 1", client.calls)
	}
}

func TestGenerateHandoffChildCASSTimeoutDegradesGracefully(t *testing.T) {
	tmpDir := t.TempDir()
	g := NewGenerator(tmpDir)
	ctx := context.Background()

	includeBeads := false
	includeAgentMail := false
	includeCASS := true
	client := &mockCASSSearcher{
		installed: true,
		search: func(callCtx context.Context, _ cass.SearchOptions) (*cass.SearchResponse, error) {
			childCtx, cancel := context.WithTimeout(callCtx, time.Millisecond)
			defer cancel()
			<-childCtx.Done()
			return nil, fmt.Errorf("cass search failed: %w", childCtx.Err())
		},
	}

	h, err := g.GenerateHandoff(ctx, GenerateHandoffOptions{
		SessionName:      "test-session",
		Goal:             "Resilient handoff",
		Now:              "Verify child timeout degradation",
		IncludeBeads:     &includeBeads,
		IncludeAgentMail: &includeAgentMail,
		IncludeCASS:      &includeCASS,
		CASSTimeout:      5 * time.Millisecond,
		CASSClient:       client,
	})
	if err != nil {
		t.Fatalf("GenerateHandoff unexpectedly aborted on child CASS timeout: %v", err)
	}
	if h == nil {
		t.Fatal("expected non-nil handoff on child CASS timeout")
	}
	if client.calls != 1 {
		t.Fatalf("CASS calls = %d, want 1", client.calls)
	}
	foundCASSWarning := false
	for _, w := range h.Warnings {
		if w.Source == "cass" && w.Message != "" {
			foundCASSWarning = true
			break
		}
	}
	if !foundCASSWarning {
		t.Fatalf("expected cass degradation warning, got %v", h.Warnings)
	}
}

func TestGenerateHandoffParentDeadlineExceededAborts(t *testing.T) {
	g := NewGenerator(t.TempDir())
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel()

	opts := GenerateHandoffOptions{
		SessionName: "test-session",
		Goal:        "Expired caller deadline",
		Now:         "Abort immediately",
	}
	opts.DisableIntegrations()

	h, err := g.GenerateHandoff(ctx, opts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GenerateHandoff error = %v, want context.DeadlineExceeded", err)
	}
	if h != nil {
		t.Fatalf("handoff = %#v, want nil on parent deadline exceeded", h)
	}
}

// Regression for #244: `br list --json` emits an envelope object
// ({"issues":[...],"total":N,...}), not a bare array. The old decoder
// unmarshalled straight into a slice and always failed, silently skipping
// BV enrichment.
func TestGetInProgressBeadsParsesBrEnvelopeShapes(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   []string
	}{
		{
			name:   "envelope object",
			output: `{"issues":[{"id":"ntm-1","title":"First bead"},{"id":"ntm-2","title":"Second bead"}],"total":2}`,
			want:   []string{"ntm-1: First bead", "ntm-2: Second bead"},
		},
		{
			name:   "bare array",
			output: `[{"id":"ntm-3","title":"Bare"}]`,
			want:   []string{"ntm-3: Bare"},
		},
		{
			name:   "empty envelope",
			output: `{"issues":[],"total":0}`,
			want:   nil,
		},
		{
			name:   "empty array",
			output: `[]`,
			want:   nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGenerator(t.TempDir())
			g.commandOutput = func(_ context.Context, _ string, _ time.Duration, name string, _ ...string) ([]byte, error) {
				if name != "br" {
					t.Fatalf("command = %q, want br", name)
				}
				return []byte(tc.output), nil
			}

			got, err := g.getInProgressBeads(context.Background(), "")
			if err != nil {
				t.Fatalf("getInProgressBeads error = %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("beads = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("beads[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}
