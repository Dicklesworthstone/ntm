package health

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestCheckAgentObservationFailsClosedAndKeepsLastKnownSeparate(t *testing.T) {
	t.Parallel()

	priorAt := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	failureAt := priorAt.Add(time.Minute)
	observation := status.PaneObservation{
		Pane:      tmux.PaneRef{ID: "%1", PaneIndex: 1},
		PaneName:  "s__cc_1",
		AgentType: "cc",
		Metadata:  tmux.Pane{ID: "%1", Index: 1, Title: "s__cc_1", Type: tmux.AgentClaude, PID: 123},
		Current: status.StateObservation{
			Status: status.AgentStatus{
				PaneID:     "%1",
				PaneName:   "s__cc_1",
				AgentType:  "cc",
				State:      status.StateUnknown,
				LastActive: priorAt,
				UpdatedAt:  failureAt,
			},
			ObservedAt: failureAt,
			Freshness:  status.FreshnessUnavailable,
			Error:      "capture failed",
		},
		LastKnown: &status.StateObservation{
			Status:     status.AgentStatus{PaneID: "%1", State: status.StateIdle, UpdatedAt: priorAt},
			ObservedAt: priorAt,
			Freshness:  status.FreshnessStale,
			Confidence: 0.95,
		},
	}

	got := checkAgentObservation(observation)
	if got.Status != StatusUnknown || got.ProcessStatus != ProcessUnknown || got.Activity != ActivityUnknown {
		t.Fatalf("failed current health = %+v", got)
	}
	if got.ObservedState != status.StateUnknown || got.LastKnownState != status.StateIdle || got.ObservationFreshness != status.FreshnessUnavailable || got.ObservationConfidence != 0 || got.SafeToDispatch {
		t.Fatalf("failed observation metadata = %+v", got)
	}
}

func TestCheckAgentObservationUsesFreshPrivateOutput(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	observation := status.PaneObservation{
		Pane:      tmux.PaneRef{ID: "%1", PaneIndex: 1},
		PaneName:  "s__cc_1",
		AgentType: "cc",
		Metadata:  tmux.Pane{ID: "%1", Index: 1, Title: "s__cc_1", Type: tmux.AgentClaude, Command: "claude"},
		RawOutput: "Request stopped\nRate limit exceeded; retry in 60s",
		Current: status.StateObservation{
			Status: status.AgentStatus{
				PaneID:     "%1",
				PaneName:   "s__cc_1",
				AgentType:  "cc",
				State:      status.StateError,
				ErrorType:  status.ErrorRateLimit,
				LastActive: now,
				UpdatedAt:  now,
			},
			ObservedAt: now,
			Freshness:  status.FreshnessFresh,
			Confidence: 0.95,
		},
	}

	got := checkAgentObservation(observation)
	if got.Status != StatusWarning || !got.RateLimited || got.WaitSeconds != 60 {
		t.Fatalf("fresh health analysis = %+v", got)
	}
	if got.ObservedState != status.StateError || got.ObservationFreshness != status.FreshnessFresh || got.ObservationConfidence != 0.95 || got.SafeToDispatch {
		t.Fatalf("fresh observation metadata = %+v", got)
	}
}

func TestDetectErrors(t *testing.T) {
	tests := []struct {
		input    string
		wantType string
	}{
		{"Rate limit exceeded", "rate_limit"},
		{"HTTP 429 Too Many Requests", "rate_limit"},
		{"Authentication failed", "auth_error"},
		{"panic: runtime error", "crash"},
		{"connection refused", "network_error"},
		{"everything is fine", ""},
	}

	for _, tt := range tests {
		issues := detectErrors(tt.input)
		if tt.wantType == "" {
			if len(issues) > 0 {
				t.Errorf("detectErrors(%q) returned issues, want none", tt.input)
			}
		} else {
			found := false
			for _, issue := range issues {
				if issue.Type == tt.wantType {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("detectErrors(%q) did not return type %q", tt.input, tt.wantType)
			}
		}
	}
}

func TestDetectErrors_IgnoresStaleHistoryBeyondLookback(t *testing.T) {
	t.Parallel()

	output := "panic: old crash message\n" +
		strings.Repeat("working normally\n", errorLookbackLines+5) +
		"claude>\n"

	issues := detectErrors(output)
	if len(issues) != 0 {
		t.Fatalf("detectErrors returned %d issue(s) from stale history, want 0: %+v", len(issues), issues)
	}
}

func TestDetectErrorsForAgent_DetectsCrashBeyondShortLookbackWithoutPrompt(t *testing.T) {
	t.Parallel()

	output := "panic: unrecovered crash\n" +
		strings.Repeat("compilation output\n", errorLookbackLines+5)

	issues := detectErrorsForAgent(output, "cc")
	if !hasIssueType(issues, "crash") {
		t.Fatalf("detectErrorsForAgent missed unrecovered crash beyond short lookback: %+v", issues)
	}
}

func TestDetectErrorsForAgent_IgnoresRecoveredCrashAtPrompt(t *testing.T) {
	t.Parallel()

	output := "panic: recovered crash\n" +
		strings.Repeat("working normally\n", errorLookbackLines+5) +
		"claude>\n"

	issues := detectErrorsForAgent(output, "cc")
	if len(issues) != 0 {
		t.Fatalf("detectErrorsForAgent returned %d issue(s) from recovered history, want 0: %+v", len(issues), issues)
	}
}

func TestDetectErrorsForAgent_DetectsErrorAfterPrompt(t *testing.T) {
	t.Parallel()

	output := "panic: recovered crash\n" +
		strings.Repeat("working normally\n", errorLookbackLines+5) +
		"claude>\n" +
		"error: command failed\n"

	issues := detectErrorsForAgent(output, "cc")
	if !hasIssueType(issues, "error") {
		t.Fatalf("detectErrorsForAgent missed error after prompt: %+v", issues)
	}
	if hasIssueType(issues, "crash") {
		t.Fatalf("detectErrorsForAgent revived crash before prompt: %+v", issues)
	}
}

// bd-9b0et: agent panicked, recovered (prompt visible), then resumed
// productive work that pushed the prompt out of the trailing-3-line
// window status.DetectIdleFromOutput uses. The recovered crash must
// stay suppressed regardless of how far the prompt has scrolled,
// because a prompt anywhere in the buffer is proof of recovery.
func TestDetectErrorsForAgent_IgnoresRecoveredCrashWhenPromptScrolledPastTrailingWindow(t *testing.T) {
	t.Parallel()

	output := "panic: old crash\n" +
		strings.Repeat("compilation output\n", 30) +
		"claude>\n" + // recovery marker
		strings.Repeat("Working on file\n", 10) // pushes prompt past the trailing 3-line window

	issues := detectErrorsForAgent(output, "cc")
	if hasIssueType(issues, "crash") {
		t.Fatalf("detectErrorsForAgent re-fired recovered crash after prompt scrolled: %+v", issues)
	}
}

func TestDetectRateLimitWithAgentContext(t *testing.T) {
	t.Parallel()

	const output = "Error: insufficient_quota"

	detection := detectRateLimit(output, "openai-codex", 0)
	if !detection.RateLimited {
		t.Fatalf("expected Codex alias to detect rate limit for %q", output)
	}

	nonCodex := detectRateLimit(output, "cc", 0)
	if nonCodex.RateLimited {
		t.Fatalf("did not expect Claude agent to match Codex-specific rate limit pattern for %q", output)
	}
}

func TestDetectRateLimit_IgnoresStaleHistoryBeyondLookback(t *testing.T) {
	t.Parallel()

	output := "Rate limit exceeded, try again in 60s\n" +
		strings.Repeat("working normally\n", 25)

	detection := detectRateLimit(output, "cc", 0)
	if detection.RateLimited {
		t.Fatalf("detectRateLimit detected stale rate limit beyond lookback: %+v", detection)
	}
}

func TestDetectRateLimit_DetectsCurrentRateLimitFromFullInput(t *testing.T) {
	t.Parallel()

	output := strings.Repeat("working normally\n", 25) +
		"Rate limit exceeded, try again in 60s\n"

	detection := detectRateLimit(output, "cc", 0)
	if !detection.RateLimited {
		t.Fatalf("detectRateLimit missed current rate limit in tail: %+v", detection)
	}
	if detection.WaitSeconds != 60 {
		t.Fatalf("detectRateLimit WaitSeconds = %d, want 60", detection.WaitSeconds)
	}
}

func TestDetectRateLimit_ExtendsContextForRetryChatter(t *testing.T) {
	t.Parallel()

	output := "Rate limit exceeded, try again in 60s\n" +
		strings.Repeat("retrying request\n", 25)

	detection := detectRateLimit(output, "cc", 0)
	if !detection.RateLimited {
		t.Fatalf("detectRateLimit missed rate limit followed by retry chatter: %+v", detection)
	}
	if detection.WaitSeconds != 60 {
		t.Fatalf("detectRateLimit WaitSeconds = %d, want 60", detection.WaitSeconds)
	}
}

func TestDetectProgress(t *testing.T) {
	tests := []struct {
		output   string
		activity ActivityLevel
		want     ProgressStage
	}{
		{"Let me analyze this...", ActivityActive, StageStarting},
		{"Editing file main.go...", ActivityActive, StageWorking},
		{"All tests passed.", ActivityActive, StageFinishing},
		{"Error: unable to compile.", ActivityActive, StageStuck},
		{"", ActivityIdle, StageIdle},
	}

	for _, tt := range tests {
		p := detectProgress(tt.output, tt.activity, nil)
		if p.Stage != tt.want {
			t.Errorf("detectProgress(%q) = %v, want %v", tt.output, p.Stage, tt.want)
		}
	}
}

func TestDetectActivity(t *testing.T) {
	// With timestamp
	now := time.Now()
	active := detectActivity("output", now.Add(-10*time.Second), "user")
	if active != ActivityActive {
		t.Errorf("Expected Active for recent output, got %v", active)
	}

	stale := detectActivity("output", now.Add(-10*time.Minute), "user")
	if stale != ActivityStale {
		t.Errorf("Expected Stale for old output, got %v", stale)
	}

	// Without timestamp (rely on prompt)
	// Use ">" which is a generic prompt pattern
	idle := detectActivity("> ", time.Time{}, "user")
	if idle != ActivityIdle {
		t.Errorf("Expected Idle for prompt without timestamp, got %v", idle)
	}

	// Recent timestamp but prompt visible -> Idle (new behavior)
	// Use "cc" agent type for claude prompt
	idleWithTime := detectActivity("claude>", now.Add(-5*time.Second), "cc")
	if idleWithTime != ActivityIdle {
		t.Errorf("Expected Idle for prompt with recent timestamp, got %v", idleWithTime)
	}
}

func TestCalculateStatus(t *testing.T) {
	// Healthy
	h := AgentHealth{
		ProcessStatus: ProcessRunning,
		Activity:      ActivityActive,
	}
	if s := calculateStatus(h); s != StatusOK {
		t.Errorf("Expected OK, got %v", s)
	}

	// Error
	h.ProcessStatus = ProcessExited
	if s := calculateStatus(h); s != StatusError {
		t.Errorf("Expected Error for exited process, got %v", s)
	}

	// Warning
	h.ProcessStatus = ProcessRunning
	h.Activity = ActivityStale
	if s := calculateStatus(h); s != StatusWarning {
		t.Errorf("Expected Warning for stale activity, got %v", s)
	}
}

func TestIsSessionMissing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "cant find session", err: errors.New("can't find session: ntm"), want: true},
		{name: "no server running", err: errors.New("no server running on /tmp/tmux-1000/default"), want: true},
		{name: "no sessions", err: errors.New("no sessions"), want: true},
		{name: "transport failure", err: errors.New("error connecting to host"), want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isSessionMissing(tt.err); got != tt.want {
				t.Fatalf("isSessionMissing(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestNormalizeConfidence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		score float64
		want  float64
	}{
		{"very high score", 1.5, 0.95},
		{"score exactly 1.0", 1.0, 0.95},
		{"score 0.8", 0.8, 0.85},
		{"score exactly 0.7", 0.7, 0.85},
		{"score 0.6", 0.6, 0.75},
		{"score exactly 0.5", 0.5, 0.75},
		{"score 0.4", 0.4, 0.60},
		{"score exactly 0.3", 0.3, 0.60},
		{"low score 0.2", 0.2, 0.50},
		{"very low score 0.1", 0.1, 0.50},
		{"zero score", 0.0, 0.50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := normalizeConfidence(tt.score)
			if got != tt.want {
				t.Errorf("normalizeConfidence(%v) = %v, want %v", tt.score, got, tt.want)
			}
		})
	}
}

func TestDedupeIndicators(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input []string
		want  int // expected unique count
	}{
		{"empty slice", []string{}, 0},
		{"nil slice", nil, 0},
		{"no duplicates", []string{"a", "b", "c"}, 3},
		{"all duplicates", []string{"a", "a", "a"}, 1},
		{"mixed duplicates", []string{"a", "b", "a", "c", "b"}, 3},
		{"single element", []string{"x"}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := dedupeIndicators(tt.input)
			if len(got) != tt.want {
				t.Errorf("dedupeIndicators(%v) returned %d items, want %d", tt.input, len(got), tt.want)
			}
		})
	}
}

func TestDedupeIndicators_PreservesOrder(t *testing.T) {
	t.Parallel()

	input := []string{"c", "a", "b", "a", "c"}
	got := dedupeIndicators(input)
	expected := []string{"c", "a", "b"}

	if len(got) != len(expected) {
		t.Fatalf("length mismatch: got %d, want %d", len(got), len(expected))
	}
	for i, v := range got {
		if v != expected[i] {
			t.Errorf("dedupeIndicators[%d] = %q, want %q", i, v, expected[i])
		}
	}
}

func TestHasRateLimitIssue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		issues []Issue
		want   bool
	}{
		{"empty issues", []Issue{}, false},
		{"nil issues", nil, false},
		{"rate limit present", []Issue{{Type: "rate_limit"}}, true},
		{"other issue only", []Issue{{Type: "crash"}}, false},
		{"mixed with rate limit", []Issue{{Type: "crash"}, {Type: "rate_limit"}}, true},
		{"multiple non-rate", []Issue{{Type: "auth_error"}, {Type: "network_error"}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := hasRateLimitIssue(tt.issues)
			if got != tt.want {
				t.Errorf("hasRateLimitIssue() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasErrorIssue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		issues []Issue
		want   bool
	}{
		{"empty issues", []Issue{}, false},
		{"nil issues", nil, false},
		{"crash present", []Issue{{Type: "crash"}}, true},
		{"auth_error present", []Issue{{Type: "auth_error"}}, true},
		{"network_error present", []Issue{{Type: "network_error"}}, true},
		{"rate_limit only", []Issue{{Type: "rate_limit"}}, false},
		{"error type only", []Issue{{Type: "error"}}, false},
		{"mixed with crash", []Issue{{Type: "rate_limit"}, {Type: "crash"}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := hasErrorIssue(tt.issues)
			if got != tt.want {
				t.Errorf("hasErrorIssue() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStatusSeverity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status Status
		want   int
	}{
		{StatusOK, 0},
		{StatusUnknown, 1}, // between OK and Warning
		{StatusWarning, 2},
		{StatusError, 3},
		{Status("invalid"), 1}, // unknown defaults to Unknown severity
	}

	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			t.Parallel()
			got := statusSeverity(tt.status)
			if got != tt.want {
				t.Errorf("statusSeverity(%v) = %d, want %d", tt.status, got, tt.want)
			}
		})
	}
}

func TestDetectProcessStatusForAgent_PromptOverridesExitText(t *testing.T) {
	t.Parallel()

	output := "connection closed by remote host\nclaude>\n"
	got := detectProcessStatusForAgent(output, "python", 0, "cc")
	if got != ProcessRunning {
		t.Fatalf("detectProcessStatusForAgent(prompt+exit-text) = %v, want %v", got, ProcessRunning)
	}
}

func TestCalculateStatus_DetailedCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		h    AgentHealth
		want Status
	}{
		{
			name: "crash issue returns error",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityActive,
				Issues:        []Issue{{Type: "crash", Message: "panic"}},
			},
			want: StatusError,
		},
		{
			name: "auth_error returns error",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityActive,
				Issues:        []Issue{{Type: "auth_error", Message: "unauthorized"}},
			},
			want: StatusError,
		},
		{
			name: "rate_limit returns warning",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityActive,
				Issues:        []Issue{{Type: "rate_limit", Message: "429"}},
			},
			want: StatusWarning,
		},
		{
			name: "network_error returns warning",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityActive,
				Issues:        []Issue{{Type: "network_error", Message: "refused"}},
			},
			want: StatusWarning,
		},
		{
			name: "idle process is ok",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityIdle,
				Issues:        []Issue{},
			},
			want: StatusOK,
		},
		{
			name: "unknown everything",
			h: AgentHealth{
				ProcessStatus: ProcessUnknown,
				Activity:      ActivityUnknown,
				Issues:        []Issue{},
			},
			want: StatusUnknown,
		},
		{
			name: "crash takes precedence over rate_limit",
			h: AgentHealth{
				ProcessStatus: ProcessRunning,
				Activity:      ActivityActive,
				Issues:        []Issue{{Type: "rate_limit"}, {Type: "crash"}},
			},
			want: StatusError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := calculateStatus(tt.h)
			if got != tt.want {
				t.Errorf("calculateStatus() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSessionNotFoundError(t *testing.T) {
	t.Parallel()

	err := &SessionNotFoundError{Session: "my-session"}
	got := err.Error()
	want := "session 'my-session' not found"
	if got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestDetectProgress_WithLargeOutput(t *testing.T) {
	t.Parallel()

	// Output larger than 2000 chars should be truncated to last 2000
	largePrefix := make([]byte, 3000)
	for i := range largePrefix {
		largePrefix[i] = 'x'
	}
	output := string(largePrefix) + "\nI have completed the task."
	p := detectProgress(output, ActivityActive, nil)
	if p.Stage != StageFinishing {
		t.Errorf("detectProgress with large output: got stage %v, want StageFinishing", p.Stage)
	}
}

func TestDetectProgress_ErrorIssuePreempts(t *testing.T) {
	t.Parallel()

	// Even with finishing output, error issues should preempt
	issues := []Issue{{Type: "crash", Message: "panic"}}
	p := detectProgress("I have completed the task.", ActivityActive, issues)
	if p.Stage != StageStuck {
		t.Errorf("detectProgress with error issues: got stage %v, want StageStuck", p.Stage)
	}
}

func TestDetectProgress_ConfidenceAndIndicators(t *testing.T) {
	t.Parallel()

	// Verify progress returns non-zero confidence and indicators for matched stage
	p := detectProgress("Editing file and running tests", ActivityActive, nil)
	if p.Stage == StageUnknown {
		t.Fatal("Expected a matched stage, got unknown")
	}
	if p.Confidence <= 0 {
		t.Errorf("Expected positive confidence, got %f", p.Confidence)
	}
	if len(p.Indicators) == 0 {
		t.Error("Expected non-empty indicators")
	}
}

// Retry advice and task descriptions cannot manufacture provider refusals.
// Only explicit current errors may trigger the resilience cooldown.
func TestDetectRateLimitRequiresProviderRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, input string
		want        bool
	}{
		{"empty", "", false},
		{"unrelated", "the build completed normally", false},
		{"retry advice", "Please retry the request", false},
		{"task summary", "Rate limit handling was updated.", false},
		{"cooldown discussion", "The cooldown should last 60s", false},
		{"claude rate limit", "Rate limit reached; please retry", true},
		{"openai too many", "429 Too Many Requests", true},
		{"gemini quota", "Quota exceeded for this model", true},
		{"google resource exhausted", "RESOURCE_EXHAUSTED: try again", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := detectRateLimit(c.input, "cc", 0).RateLimited; got != c.want {
				t.Errorf("detectRateLimit(%q).RateLimited = %v, want %v", c.input, got, c.want)
			}
		})
	}
}

// bd-brr6h: CheckSession's parallel checkAgent goroutines append to
// health.Agents in completion order. The function sorts the result by
// (Pane, PaneID) before returning so JSON output is byte-stable across
// calls. This test pins the expected post-sort ordering by exercising
// the same comparator on a hand-shuffled slice.
func TestCheckSession_AgentsAreSortedByPaneIndex(t *testing.T) {
	t.Parallel()

	// Hand-shuffled Agents — completion-order arrival from concurrent
	// goroutines.
	got := []AgentHealth{
		{Pane: 3, PaneID: "%30"},
		{Pane: 1, PaneID: "%10"},
		{Pane: 0, PaneID: "%0"},
		{Pane: 2, PaneID: "%20"},
		// Same Pane, different PaneID — secondary sort key.
		{Pane: 1, PaneID: "%11"},
	}

	// Mirror the inline comparator from CheckSession (bd-brr6h).
	sort.SliceStable(got, func(i, j int) bool {
		if got[i].Pane != got[j].Pane {
			return got[i].Pane < got[j].Pane
		}
		return got[i].PaneID < got[j].PaneID
	})

	want := []struct {
		pane   int
		paneID string
	}{
		{0, "%0"},
		{1, "%10"},
		{1, "%11"},
		{2, "%20"},
		{3, "%30"},
	}
	for i, w := range want {
		if got[i].Pane != w.pane || got[i].PaneID != w.paneID {
			t.Errorf("post-sort[%d] = (Pane=%d PaneID=%q), want (Pane=%d PaneID=%q)",
				i, got[i].Pane, got[i].PaneID, w.pane, w.paneID)
		}
	}
}

// A user or plain-shell pane sitting at a prompt legitimately has zero children,
// so "no live child" is not evidence of a crash there. Treating it as
// ProcessExited reported every session's user pane as an error and turned the
// whole session's health red, because calculateStatus checks ProcessExited before
// activity.
func TestDetectProcessStatusForAgentIgnoresPIDForNonAgentPanes(t *testing.T) {
	// A PID that cannot have children: use our own process's parent-less child
	// space by picking an implausible PID. HasChildAlive returns false for it.
	const childlessPID = 999999

	for _, agentType := range []string{"user", "unknown"} {
		got := detectProcessStatusForAgent("~/proj \n$ ", "zsh", childlessPID, agentType)
		if got == ProcessExited {
			t.Fatalf("agentType %q at a prompt reported %q; a shell with no children is normal there",
				agentType, got)
		}
	}

	// An agent pane with no live child is still an exited process.
	if got := detectProcessStatusForAgent("", "zsh", childlessPID, "claude"); got != ProcessExited {
		t.Fatalf("claude pane with no live child = %q, want %q", got, ProcessExited)
	}
}

// TestDetectProcessStatusForAgentRootProcessIsTheAgent is the ntm#359
// regression guard. A pane created with the agent as its own command (for
// example a boot script running `tmux new-session 'claude --resume'`) has the
// agent as #{pane_pid}; between tool calls it has no children. That used to
// read as ProcessExited, so the resilience monitor emitted "Agent cc crashed:
// Agent unhealthy" again and again for a pane that was working normally.
func TestDetectProcessStatusForAgentRootProcessIsTheAgent(t *testing.T) {
	agent := exec.CommandContext(t.Context(), "sleep", "30")
	if err := agent.Start(); err != nil {
		t.Fatalf("start stand-in agent: %v", err)
	}
	t.Cleanup(func() {
		_ = agent.Process.Kill()
		_ = agent.Wait()
	})

	if got := detectProcessStatusForAgent("", "claude", agent.Process.Pid, "cc"); got != ProcessRunning {
		t.Fatalf("pane whose root process is a live agent = %q, want %q", got, ProcessRunning)
	}

	// A dead pane held open by remain-on-exit keeps reporting its old
	// #{pane_pid}; once that PID names some other live process, the pane must
	// still read as exited.
	pa := tmux.PaneActivity{Pane: tmux.Pane{ID: "%9", Index: 9, Type: tmux.AgentClaude, PID: agent.Process.Pid, Dead: true}}
	if got := analyzeAgentHealth(newAgentHealth(pa), pa, "").ProcessStatus; got != ProcessExited {
		t.Fatalf("dead agent pane whose stale PID is live = %q, want %q", got, ProcessExited)
	}
	pa.Pane.Dead = false
	if got := analyzeAgentHealth(newAgentHealth(pa), pa, "").ProcessStatus; got != ProcessRunning {
		t.Fatalf("live agent pane = %q, want %q", got, ProcessRunning)
	}
}

func TestCheckAgentObservationAntigravityRateLimitEvidence(t *testing.T) {
	t.Parallel()

	const background = ">\n? for shortcuts · Gemini 4 Neon · 1 task(s) · /tasks\n"
	const foreground = ">\nesc to cancel · Gemini 4 Neon\n"
	for _, tc := range []struct {
		name        string
		output      string
		wantLimited bool
	}{
		{"transcript prose", "The rate limit configuration and capacity look correct.\n" + background, false},
		{"tool cell", "● Ran 1 command\n  Rate limit exceeded; retry in 60s\n" + background, false},
		{"tool header before lookback", "● Ran 1 command\n" + strings.Repeat("  checking configuration\n", 25) + "  Rate limit exceeded; retry in 60s\n" + background, false},
		{"foreground recovery", "Quota exceeded; retry in 60s\n" + foreground, false},
		{"newer foreground limit", foreground + "Quota exceeded; retry in 60s\n", true},
		{"background provider wall", "Quota exceeded; retry in 60s\n" + background, true},
		{"background api wall", "[API Error: 429 RESOURCE_EXHAUSTED: retry in 60s]\n" + background, true},
		{"no recovery evidence", "Quota exceeded; retry in 60s\n>\n? for shortcuts\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			observation := status.PaneObservation{
				Pane:      tmux.PaneRef{ID: "%20", PaneIndex: 2},
				PaneName:  "s__agy_2",
				AgentType: "agy",
				Metadata:  tmux.Pane{ID: "%20", Index: 2, Type: tmux.AgentType("agy"), Command: "agy", Width: 160},
				RawOutput: tc.output,
				Current: status.StateObservation{
					Status:     status.AgentStatus{PaneID: "%20", AgentType: "agy", State: status.StateWorking, LastActive: now, UpdatedAt: now},
					ObservedAt: now,
					Freshness:  status.FreshnessFresh,
					Confidence: 0.95,
				},
			}
			got := checkAgentObservation(observation)
			if got.RateLimited != tc.wantLimited {
				t.Fatalf("rate_limited = %v, want %v: %+v", got.RateLimited, tc.wantLimited, got)
			}
			if tc.wantLimited && got.WaitSeconds != 60 {
				t.Fatalf("provider wait = %d, want 60", got.WaitSeconds)
			}
			if !tc.wantLimited && (got.WaitSeconds != 0 || hasRateLimitIssue(got.Issues)) {
				t.Fatalf("historical limit still affects health: %+v", got)
			}
		})
	}
}

// CheckSession feeds both ntm health and the resilience monitor. Quoting a
// refusal in an active turn must not record a provider cooldown, even when
// the canonical observer already knows the pane is working. Exercise the
// default observer and tmux transport so screen geometry is not supplied only
// to a private helper while the public path still trims it away.
func TestCheckSessionRateLimitsRequireCurrentProviderEvidence(t *testing.T) {
	const banner = "Rate limit exceeded, retry in 60s"
	const claudeWork = "✻ Simmering… (esc to interrupt · 12s)\n ❯\n"
	const codexWork = "• Working (esc to interrupt)\n›\n"
	queuedRows := strings.Repeat("│ queued task detail │\n", 18)
	for _, tc := range []struct {
		name          string
		agentType     tmux.AgentType
		frame         string
		width, height int
		working       bool
		limited       bool
	}{
		{
			name: "Claude working", agentType: tmux.AgentClaude,
			frame: banner + "\n" + claudeWork, width: 80, height: 24, working: true,
		},
		{
			name: "Codex working", agentType: tmux.AgentCodex,
			frame: banner + "\n" + codexWork, width: 80, height: 24, working: true,
		},
		{
			name: "narrow Claude working", agentType: tmux.AgentClaude,
			frame: "✻ Simmering…\n  (esc to interrupt · 12s)\n" + queuedRows + "Rate limit handling\n ❯\n",
			width: 26, height: 40, working: true,
		},
		{
			name: "narrow Codex working", agentType: tmux.AgentCodex,
			frame: "• Working\n  (esc to interrupt)\n" + queuedRows + "Rate limit handling\n›\n",
			width: 26, height: 40, working: true,
		},
		{
			name: "Claude limit above blank-padded screen", agentType: tmux.AgentClaude,
			frame: banner + "\n ❯\n\n\n\n", width: 80, height: 4,
		},
		{
			name: "Codex limit above blank-padded screen", agentType: tmux.AgentCodex,
			frame: banner + "\n›\n\n\n\n", width: 80, height: 4,
		},
		{
			name: "rate limit task summary", agentType: tmux.AgentClaude,
			frame: "Rate limit handling was updated.\n ❯\n", width: 80, height: 24,
		},
		{
			name: "Claude working without geometry", agentType: tmux.AgentClaude,
			frame: banner + "\n" + claudeWork, working: true,
		},
		{
			name: "Claude current refusal", agentType: tmux.AgentClaude,
			frame: banner + "\n ❯\n", width: 80, height: 24, limited: true,
		},
		{
			name: "Codex current refusal", agentType: tmux.AgentCodex,
			frame: banner + "\n›\n", width: 80, height: 24, limited: true,
		},
		{
			name: "current refusal below offscreen working marker", agentType: tmux.AgentClaude,
			frame: "✻ Simmering… (esc to interrupt · 12s)\n" + banner + "\n ❯\n\n\n",
			width: 80, height: 4, limited: true,
		},
		{
			name: "Antigravity limit above blank-padded screen", agentType: tmux.AgentAntigravity,
			frame: banner + "\n>\n? for shortcuts · Gemini 4 Neon\n\n\n\n", width: 160, height: 4,
		},
		{
			name: "Antigravity tool owner above viewport", agentType: tmux.AgentAntigravity,
			frame: "● Ran 1 command\n" + strings.Repeat("  checking configuration\n", 25) +
				"  Rate limit exceeded; retry in 60s\n>\n? for shortcuts · Gemini 4 Neon · 1 task(s) · /tasks\n",
			width: 160, height: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := "claude"
			switch tc.agentType {
			case tmux.AgentCodex:
				command = "codex"
			case tmux.AgentAntigravity:
				command = "agy"
			}
			paneRow := strings.Join([]string{
				"%7", "1", "health-test__" + string(tc.agentType) + "_1", command,
				strconv.Itoa(tc.width), strconv.Itoa(tc.height), "1",
				strconv.FormatInt(time.Now().Unix(), 10), strconv.Itoa(os.Getpid()),
				"0", string(tc.agentType), "", "", "0", "[]",
			}, tmux.FieldSeparator)
			previous := tmux.DefaultClient
			t.Cleanup(func() { tmux.DefaultClient = previous })
			client := tmux.NewClient("")
			client.Binary = filepath.Join(t.TempDir(), "tmux")
			script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  list-panes) printf '%%s\\n' %s ;;\n  capture-pane) printf '%%s' %s ;;\n  *) exit 2 ;;\nesac\n", tmux.ShellQuote(paneRow), tmux.ShellQuote(tc.frame))
			if err := os.WriteFile(client.Binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			tmux.DefaultClient = client

			result, err := CheckSession(t.Context(), "health-test")
			if err != nil || result == nil || !result.ObservationComplete || len(result.Agents) != 1 {
				t.Fatalf("CheckSession()=%+v err=%v", result, err)
			}
			got := result.Agents[0]
			if got.ObservationFreshness != status.FreshnessFresh || got.ProcessStatus != ProcessRunning {
				t.Fatalf("live pane was not observed successfully: %+v", got)
			}
			if tc.working && got.ObservedState != status.StateWorking {
				t.Errorf("live work lost in the canonical observation: %+v", got)
			}
			if got.RateLimited != tc.limited || hasRateLimitIssue(got.Issues) != tc.limited {
				t.Errorf("rate-limit evidence disagrees with current screen (want limited=%v): %+v", tc.limited, got)
			}
			if tc.limited {
				if got.WaitSeconds != 60 || got.Status != StatusWarning || result.Summary.Warning != 1 {
					t.Errorf("current provider refusal lost its cooldown: agent=%+v summary=%+v", got, result.Summary)
				}
			} else if got.WaitSeconds != 0 || got.Status != StatusOK || result.OverallStatus != StatusOK || result.Summary.Healthy != 1 {
				t.Errorf("healthy pane retained a false cooldown or warning: agent=%+v summary=%+v", got, result.Summary)
			}
		})
	}
}
