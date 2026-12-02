package robot

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// =============================================================================
// Tests for calculateOutputRate
// =============================================================================

func TestCalculateOutputRate(t *testing.T) {
	tests := []struct {
		name            string
		lastActivitySec int
		expected        string
	}{
		{"negative value", -1, "unknown"},
		{"zero seconds - high rate", 0, "high"},
		{"1 second - high rate", 1, "high"},
		{"2 seconds - medium rate", 2, "medium"},
		{"5 seconds - medium rate", 5, "medium"},
		{"10 seconds - medium rate", 10, "medium"},
		{"11 seconds - low rate", 11, "low"},
		{"30 seconds - low rate", 30, "low"},
		{"60 seconds - low rate", 60, "low"},
		{"61 seconds - no output", 61, "none"},
		{"300 seconds - no output", 300, "none"},
		{"large value - no output", 3600, "none"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateOutputRate(tt.lastActivitySec)
			if got != tt.expected {
				t.Errorf("calculateOutputRate(%d) = %q, want %q", tt.lastActivitySec, got, tt.expected)
			}
		})
	}
}

func TestDetectAgentTypeFromPane(t *testing.T) {
	tests := []struct {
		name string
		pane tmux.Pane
		want string
	}{
		{name: "claude", pane: tmux.Pane{Type: tmux.AgentClaude}, want: "claude"},
		{name: "ollama", pane: tmux.Pane{Type: tmux.AgentOllama}, want: "ollama"},
		{name: "unknown", pane: tmux.Pane{Type: tmux.AgentType("mystery")}, want: "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detectAgentTypeFromPane(tt.pane); got != tt.want {
				t.Fatalf("detectAgentTypeFromPane(%+v) = %q, want %q", tt.pane, got, tt.want)
			}
		})
	}
}

// =============================================================================
// Tests for parseRateLimitWait
// =============================================================================

func TestParseRateLimitWait(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected int
	}{
		{"empty output", "", 0},
		{"no wait time", "rate limit exceeded", 0},
		{"wait X seconds", "Rate limit exceeded. Please wait 60 seconds before retrying.", 60},
		{"retry in Xs", "Error: retry in 30s", 30},
		{"retry after", "retry after 45 seconds", 45},
		{"try again in", "Please try again in 120 seconds", 120},
		{"second cooldown", "30 second cooldown in effect", 30},
		{"sec delay", "Please observe 15 sec delay", 15},
		{"mixed case", "WAIT 90 SECONDS PLEASE", 90},
		{"number before indicator", "60 second wait required", 60},
		{"large wait time capped", "wait 7200 seconds", 0}, // > 3600 is filtered out
		{"reasonable large wait", "wait 3600 seconds", 3600},
		{"multiple numbers - first valid wins", "wait 30 or 60 seconds", 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseRateLimitWait(tt.output)
			if got != tt.expected {
				t.Errorf("parseRateLimitWait(%q) = %d, want %d", tt.output, got, tt.expected)
			}
		})
	}
}

// =============================================================================
// Tests for calculateHealthState
// =============================================================================

func TestCalculateHealthState(t *testing.T) {
	tests := []struct {
		name          string
		check         *HealthCheck
		expectedState HealthState
		expectReason  string
	}{
		{
			name:          "all nil - healthy",
			check:         &HealthCheck{},
			expectedState: HealthHealthy,
			expectReason:  "all checks passed",
		},
		{
			name: "process crashed - unhealthy",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{
					Running: false,
					Crashed: true,
					Reason:  "exit code detected",
				},
			},
			expectedState: HealthUnhealthy,
			expectReason:  "agent crashed",
		},
		{
			name: "error without rate limit - unhealthy",
			check: &HealthCheck{
				ErrorCheck: &ErrorCheckResult{
					HasErrors:   true,
					RateLimited: false,
					Reason:      "auth error",
				},
			},
			expectedState: HealthUnhealthy,
			expectReason:  "error detected:",
		},
		{
			name: "rate limited",
			check: &HealthCheck{
				ErrorCheck: &ErrorCheckResult{
					HasErrors:   true,
					RateLimited: true,
					Reason:      "rate limit detected",
				},
			},
			expectedState: HealthRateLimited,
			expectReason:  "rate limit detected",
		},
		{
			name: "stalled - degraded",
			check: &HealthCheck{
				StallCheck: &StallCheckResult{
					Stalled: true,
					Reason:  "no output for extended period",
				},
			},
			expectedState: HealthDegraded,
			expectReason:  "agent stalled:",
		},
		{
			name: "extended idle - degraded",
			check: &HealthCheck{
				StallCheck: &StallCheckResult{
					Stalled:     false,
					IdleSeconds: 400, // > 300 seconds
				},
			},
			expectedState: HealthDegraded,
			expectReason:  "agent idle for extended period",
		},
		{
			name: "short idle - healthy",
			check: &HealthCheck{
				StallCheck: &StallCheckResult{
					Stalled:     false,
					IdleSeconds: 100, // < 300 seconds
				},
			},
			expectedState: HealthHealthy,
			expectReason:  "all checks passed",
		},
		{
			name: "crash takes priority over rate limit",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{
					Running: false,
					Crashed: true,
				},
				ErrorCheck: &ErrorCheckResult{
					HasErrors:   true,
					RateLimited: true,
				},
			},
			expectedState: HealthUnhealthy,
			expectReason:  "agent crashed",
		},
		{
			name: "error takes priority over rate limit",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{Running: true},
				ErrorCheck: &ErrorCheckResult{
					HasErrors:   true,
					RateLimited: false, // non-rate-limit error
				},
			},
			expectedState: HealthUnhealthy,
			expectReason:  "error detected:",
		},
		{
			name: "rate limit takes priority over stall",
			check: &HealthCheck{
				ErrorCheck: &ErrorCheckResult{
					HasErrors:   true,
					RateLimited: true,
				},
				StallCheck: &StallCheckResult{
					Stalled: true,
				},
			},
			expectedState: HealthRateLimited,
			expectReason:  "rate limit detected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotState, gotReason := calculateHealthState(tt.check)
			if gotState != tt.expectedState {
				t.Errorf("calculateHealthState() state = %v, want %v", gotState, tt.expectedState)
			}
			if tt.expectReason != "" && !containsSubstr(gotReason, tt.expectReason) {
				t.Errorf("calculateHealthState() reason = %q, want to contain %q", gotReason, tt.expectReason)
			}
		})
	}
}

// Helper for partial string matching
func containsSubstr(s, substr string) bool {
	if substr == "" {
		return true
	}
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// =============================================================================
// Tests for calculateHealthConfidence
// =============================================================================

func TestCalculateHealthConfidence(t *testing.T) {
	tests := []struct {
		name     string
		check    *HealthCheck
		expected float64
	}{
		{
			name:     "all nil checks - reduced confidence",
			check:    &HealthCheck{},
			expected: 0.8, // 1.0 * 0.8 for missing checks
		},
		{
			name: "all checks present - full confidence",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{},
				StallCheck:   &StallCheckResult{Confidence: 0.9},
				ErrorCheck:   &ErrorCheckResult{},
			},
			expected: 1.0,
		},
		{
			name: "low stall confidence",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{},
				StallCheck:   &StallCheckResult{Confidence: 0.5},
				ErrorCheck:   &ErrorCheckResult{},
			},
			expected: 0.5, // 1.0 * 0.5
		},
		{
			name: "very low stall confidence",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{},
				StallCheck:   &StallCheckResult{Confidence: 0.3},
				ErrorCheck:   &ErrorCheckResult{},
			},
			expected: 0.3, // 1.0 * 0.3
		},
		{
			name: "missing some checks with low stall confidence",
			check: &HealthCheck{
				StallCheck: &StallCheckResult{Confidence: 0.5},
			},
			expected: 0.4, // 1.0 * 0.5 * 0.8
		},
		{
			name: "stall confidence exactly at threshold",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{},
				StallCheck:   &StallCheckResult{Confidence: 0.7},
				ErrorCheck:   &ErrorCheckResult{},
			},
			expected: 1.0, // 0.7 is not < 0.7, so no reduction
		},
		{
			name: "stall confidence just below threshold",
			check: &HealthCheck{
				ProcessCheck: &ProcessCheckResult{},
				StallCheck:   &StallCheckResult{Confidence: 0.69},
				ErrorCheck:   &ErrorCheckResult{},
			},
			expected: 0.69,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateHealthConfidence(tt.check)
			// Allow small floating point differences
			if got < tt.expected-0.01 || got > tt.expected+0.01 {
				t.Errorf("calculateHealthConfidence() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// =============================================================================
// Tests for isAgentIdlePrompt
// =============================================================================

// =============================================================================
// Tests for isShellPrompt
// =============================================================================

// =============================================================================
// Tests for isAgentRunning
// =============================================================================

// =============================================================================
// Tests for getAgentCommand
// =============================================================================

// =============================================================================
// Tests for HealthCheck struct construction
// =============================================================================

func TestHealthCheckConstruction(t *testing.T) {
	check := &HealthCheck{
		PaneID:      "%1",
		AgentType:   "claude",
		HealthState: HealthHealthy,
		ProcessCheck: &ProcessCheckResult{
			Running: true,
			Crashed: false,
		},
		StallCheck: &StallCheckResult{
			Stalled:       false,
			ActivityState: "active",
			Velocity:      10.5,
			IdleSeconds:   5,
			Confidence:    0.9,
		},
		ErrorCheck: &ErrorCheckResult{
			HasErrors:   false,
			RateLimited: false,
		},
		Confidence: 0.95,
		Reason:     "all checks passed",
		CheckedAt:  time.Now().UTC(),
	}

	if check.PaneID != "%1" {
		t.Errorf("PaneID = %q, want %q", check.PaneID, "%1")
	}
	if check.AgentType != "claude" {
		t.Errorf("AgentType = %q, want %q", check.AgentType, "claude")
	}
	if check.HealthState != HealthHealthy {
		t.Errorf("HealthState = %v, want %v", check.HealthState, HealthHealthy)
	}
	if !check.ProcessCheck.Running {
		t.Error("Expected ProcessCheck.Running to be true")
	}
	if check.StallCheck.Stalled {
		t.Error("Expected StallCheck.Stalled to be false")
	}
	if check.ErrorCheck.HasErrors {
		t.Error("Expected ErrorCheck.HasErrors to be false")
	}
}

// =============================================================================
// Tests for ProcessCheckResult
// =============================================================================

func TestProcessCheckResult(t *testing.T) {
	tests := []struct {
		name    string
		result  *ProcessCheckResult
		running bool
		crashed bool
	}{
		{
			name: "running normally",
			result: &ProcessCheckResult{
				Running: true,
				Crashed: false,
			},
			running: true,
			crashed: false,
		},
		{
			name: "crashed",
			result: &ProcessCheckResult{
				Running:    false,
				Crashed:    true,
				ExitStatus: "exit code 1",
				Reason:     "exit code detected",
			},
			running: false,
			crashed: true,
		},
		{
			name: "stopped but not crashed",
			result: &ProcessCheckResult{
				Running: false,
				Crashed: false,
				Reason:  "graceful shutdown",
			},
			running: false,
			crashed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.result.Running != tt.running {
				t.Errorf("Running = %v, want %v", tt.result.Running, tt.running)
			}
			if tt.result.Crashed != tt.crashed {
				t.Errorf("Crashed = %v, want %v", tt.result.Crashed, tt.crashed)
			}
		})
	}
}

// =============================================================================
// Tests for StallCheckResult
// =============================================================================

func TestStallCheckResult(t *testing.T) {
	tests := []struct {
		name       string
		result     *StallCheckResult
		stalled    bool
		confidence float64
	}{
		{
			name: "active - not stalled",
			result: &StallCheckResult{
				Stalled:       false,
				ActivityState: "active",
				Velocity:      15.0,
				IdleSeconds:   2,
				Confidence:    0.95,
			},
			stalled:    false,
			confidence: 0.95,
		},
		{
			name: "stalled with reason",
			result: &StallCheckResult{
				Stalled:       true,
				ActivityState: "stalled",
				Velocity:      0,
				IdleSeconds:   300,
				Confidence:    0.8,
				Reason:        "no output for extended period",
			},
			stalled:    true,
			confidence: 0.8,
		},
		{
			name: "error state",
			result: &StallCheckResult{
				Stalled:       true,
				ActivityState: "error",
				Confidence:    0.9,
				Reason:        "agent in error state",
			},
			stalled:    true,
			confidence: 0.9,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.result.Stalled != tt.stalled {
				t.Errorf("Stalled = %v, want %v", tt.result.Stalled, tt.stalled)
			}
			if tt.result.Confidence != tt.confidence {
				t.Errorf("Confidence = %v, want %v", tt.result.Confidence, tt.confidence)
			}
		})
	}
}

// =============================================================================
// Tests for ErrorCheckResult
// =============================================================================

func TestErrorCheckResult(t *testing.T) {
	tests := []struct {
		name        string
		result      *ErrorCheckResult
		hasErrors   bool
		rateLimited bool
	}{
		{
			name: "no errors",
			result: &ErrorCheckResult{
				HasErrors:   false,
				RateLimited: false,
				Patterns:    []string{},
			},
			hasErrors:   false,
			rateLimited: false,
		},
		{
			name: "rate limited",
			result: &ErrorCheckResult{
				HasErrors:   true,
				RateLimited: true,
				Patterns:    []string{"rate_limit"},
				WaitSeconds: 60,
				Reason:      "rate limit detected",
			},
			hasErrors:   true,
			rateLimited: true,
		},
		{
			name: "auth error",
			result: &ErrorCheckResult{
				HasErrors:   true,
				RateLimited: false,
				Patterns:    []string{"auth_error"},
				Reason:      "detected: [auth_error]",
			},
			hasErrors:   true,
			rateLimited: false,
		},
		{
			name: "multiple errors",
			result: &ErrorCheckResult{
				HasErrors:   true,
				RateLimited: false,
				Patterns:    []string{"crash", "network_error"},
				Reason:      "detected: [crash network_error]",
			},
			hasErrors:   true,
			rateLimited: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.result.HasErrors != tt.hasErrors {
				t.Errorf("HasErrors = %v, want %v", tt.result.HasErrors, tt.hasErrors)
			}
			if tt.result.RateLimited != tt.rateLimited {
				t.Errorf("RateLimited = %v, want %v", tt.result.RateLimited, tt.rateLimited)
			}
		})
	}
}

// =============================================================================
// Tests for healthErrorPatterns coverage
// =============================================================================

func TestHealthErrorPatterns(t *testing.T) {
	// Verify the error patterns structure is populated
	if len(healthErrorPatterns) == 0 {
		t.Fatal("healthErrorPatterns should not be empty")
	}

	// Track pattern types
	types := make(map[string]int)
	for _, ep := range healthErrorPatterns {
		types[ep.Type]++
		if ep.Pattern == nil || ep.Pattern.String() == "" {
			t.Error("Found empty pattern")
		}
		if ep.Type == "" {
			t.Error("Found empty type")
		}
	}

	// Verify expected types exist
	expectedTypes := []string{"auth_error", "crash", "network_error"}
	for _, expectedType := range expectedTypes {
		if types[expectedType] == 0 {
			t.Errorf("Expected pattern type %q not found", expectedType)
		}
	}
}

// =============================================================================
// Tests for SessionHealthOutput and related structs
// =============================================================================

func TestSessionHealthOutputStruct(t *testing.T) {
	output := SessionHealthOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test-session",
		CheckedAt:     time.Now().UTC(),
		Agents: []SessionAgentHealth{
			{
				Pane:             1,
				AgentType:        "claude",
				Health:           "healthy",
				IdleSinceSeconds: 10,
				Restarts:         0,
				RateLimitCount:   0,
				BackoffRemaining: 0,
				Confidence:       0.95,
			},
		},
		Summary: SessionHealthSummary{
			Total:       1,
			Healthy:     1,
			Degraded:    0,
			Unhealthy:   0,
			RateLimited: 0,
		},
	}

	if !output.Success {
		t.Error("Expected Success to be true")
	}
	if output.Session != "test-session" {
		t.Errorf("Session = %q, want %q", output.Session, "test-session")
	}
	if len(output.Agents) != 1 {
		t.Errorf("Expected 1 agent, got %d", len(output.Agents))
	}
	if output.Summary.Total != 1 {
		t.Errorf("Summary.Total = %d, want 1", output.Summary.Total)
	}
}

func TestSessionAgentHealth(t *testing.T) {
	agent := SessionAgentHealth{
		Pane:             2,
		AgentType:        "codex",
		Health:           "degraded",
		IdleSinceSeconds: 120,
		Restarts:         1,
		LastError:        "timeout",
		RateLimitCount:   2,
		BackoffRemaining: 30,
		Confidence:       0.7,
	}

	if agent.Pane != 2 {
		t.Errorf("Pane = %d, want 2", agent.Pane)
	}
	if agent.AgentType != "codex" {
		t.Errorf("AgentType = %q, want %q", agent.AgentType, "codex")
	}
	if agent.Health != "degraded" {
		t.Errorf("Health = %q, want %q", agent.Health, "degraded")
	}
	if agent.Restarts != 1 {
		t.Errorf("Restarts = %d, want 1", agent.Restarts)
	}
	if agent.LastError != "timeout" {
		t.Errorf("LastError = %q, want %q", agent.LastError, "timeout")
	}
	if agent.BackoffRemaining != 30 {
		t.Errorf("BackoffRemaining = %d, want 30", agent.BackoffRemaining)
	}
}

func TestSessionHealthSummary(t *testing.T) {
	summary := SessionHealthSummary{
		Total:       5,
		Healthy:     2,
		Degraded:    1,
		Unhealthy:   1,
		RateLimited: 1,
	}

	if summary.Total != 5 {
		t.Errorf("Total = %d, want 5", summary.Total)
	}
	// Verify counts add up
	if summary.Healthy+summary.Degraded+summary.Unhealthy+summary.RateLimited != summary.Total {
		t.Error("Health counts don't add up to total")
	}
}

// =============================================================================
// Integration-style tests for health state calculations
// =============================================================================

func TestHealthStateTransitionScenarios(t *testing.T) {
	tests := []struct {
		name          string
		processResult *ProcessCheckResult
		stallResult   *StallCheckResult
		errorResult   *ErrorCheckResult
		expectedState HealthState
	}{
		{
			name:          "healthy agent",
			processResult: &ProcessCheckResult{Running: true},
			stallResult:   &StallCheckResult{Stalled: false, IdleSeconds: 10},
			errorResult:   &ErrorCheckResult{HasErrors: false},
			expectedState: HealthHealthy,
		},
		{
			name:          "crashed agent",
			processResult: &ProcessCheckResult{Running: false, Crashed: true},
			stallResult:   &StallCheckResult{Stalled: false},
			errorResult:   &ErrorCheckResult{HasErrors: false},
			expectedState: HealthUnhealthy,
		},
		{
			name:          "rate limited agent",
			processResult: &ProcessCheckResult{Running: true},
			stallResult:   &StallCheckResult{Stalled: false},
			errorResult:   &ErrorCheckResult{HasErrors: true, RateLimited: true, WaitSeconds: 60},
			expectedState: HealthRateLimited,
		},
		{
			name:          "stalled agent",
			processResult: &ProcessCheckResult{Running: true},
			stallResult:   &StallCheckResult{Stalled: true, Reason: "no output"},
			errorResult:   &ErrorCheckResult{HasErrors: false},
			expectedState: HealthDegraded,
		},
		{
			name:          "idle for extended period",
			processResult: &ProcessCheckResult{Running: true},
			stallResult:   &StallCheckResult{Stalled: false, IdleSeconds: 600},
			errorResult:   &ErrorCheckResult{HasErrors: false},
			expectedState: HealthDegraded,
		},
		{
			name:          "network error",
			processResult: &ProcessCheckResult{Running: true},
			stallResult:   &StallCheckResult{Stalled: false},
			errorResult:   &ErrorCheckResult{HasErrors: true, RateLimited: false, Patterns: []string{"network_error"}},
			expectedState: HealthUnhealthy,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := &HealthCheck{
				ProcessCheck: tt.processResult,
				StallCheck:   tt.stallResult,
				ErrorCheck:   tt.errorResult,
			}

			gotState, _ := calculateHealthState(check)
			if gotState != tt.expectedState {
				t.Errorf("calculateHealthState() = %v, want %v", gotState, tt.expectedState)
			}
		})
	}
}

// =============================================================================
// Tests for edge cases and boundary conditions
// =============================================================================

func TestCalculateOutputRateBoundaries(t *testing.T) {
	// Test exact boundary values
	boundaries := []struct {
		sec      int
		expected string
	}{
		{-1, "unknown"},
		{0, "high"},
		{1, "high"},
		{2, "medium"},
		{10, "medium"},
		{11, "low"},
		{60, "low"},
		{61, "none"},
	}

	for _, b := range boundaries {
		got := calculateOutputRate(b.sec)
		if got != b.expected {
			t.Errorf("calculateOutputRate(%d) = %q, want %q (boundary test)", b.sec, got, b.expected)
		}
	}
}

func TestParseRateLimitWaitEdgeCases(t *testing.T) {
	// Test edge cases
	edgeCases := []struct {
		name     string
		output   string
		expected int
	}{
		{"boundary - exactly 3600", "wait 3600 seconds", 3600},
		{"boundary - 3601 filtered", "wait 3601 seconds", 0},
		{"boundary - 1 second", "wait 1 second", 1},
		{"multiple indicators", "retry in 30s, wait 60 seconds", 30}, // First valid wins
		{"number at start of region", "30 second delay", 30},
		{"number at end of region", "delay of 45 seconds", 45},
	}

	for _, tc := range edgeCases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRateLimitWait(tc.output)
			if got != tc.expected {
				t.Errorf("parseRateLimitWait(%q) = %d, want %d", tc.output, got, tc.expected)
			}
		})
	}
}

// =============================================================================
// Tests for concurrent access patterns (smoke test)
// =============================================================================

func TestHealthCheckConcurrentAccess(t *testing.T) {
	// Create multiple health checks concurrently
	done := make(chan bool, 10)

	for i := 0; i < 10; i++ {
		go func(idx int) {
			check := &HealthCheck{
				PaneID:       "%" + string(rune('0'+idx)),
				AgentType:    "claude",
				ProcessCheck: &ProcessCheckResult{Running: true},
				StallCheck:   &StallCheckResult{Stalled: false, Confidence: 0.9},
				ErrorCheck:   &ErrorCheckResult{HasErrors: false},
			}

			// Run calculations
			state, _ := calculateHealthState(check)
			confidence := calculateHealthConfidence(check)

			// Verify results are sensible
			if state != HealthHealthy {
				t.Errorf("goroutine %d: expected HealthHealthy, got %v", idx, state)
			}
			if confidence < 0.8 {
				t.Errorf("goroutine %d: expected confidence >= 0.8, got %v", idx, confidence)
			}

			done <- true
		}(i)
	}

	// Wait for all goroutines
	for i := 0; i < 10; i++ {
		<-done
	}
}

// TestHealthErrorPatternsRejectProseAndBareNumbers is the ntm#299 regression on
// the health surface: pane output is classified with strings.Contains-style
// breadth, so a SHA-256 containing "429" used to make a working reviewer pane
// look rate-limited while every other surface reported it healthy.
func TestHealthErrorPatternsRejectProseAndBareNumbers(t *testing.T) {
	classify := func(output string) map[string]bool {
		kinds := make(map[string]bool)
		for _, kind := range classifyPaneErrors(output, "claude", 80, 24, false).Patterns {
			kinds[kind] = true
		}
		return kinds
	}

	healthy := []string{
		"6f764f0c7344e437767e61f189f493065dca56cadc7048610948be7a5d42963f",
		"reviewed 429 files and 401 tests",
		"we should handle rate limit errors and unauthorized responses later",
		"the plan mentions a stack trace helper we could add",
		"cleanup catches BaseException so the pane stays alive",
	}
	for _, output := range healthy {
		if kinds := classify(output); len(kinds) > 0 {
			t.Errorf("healthy pane output classified as %v: %q", kinds, output)
		}
	}

	failures := map[string]string{
		"HTTP/1.1 429 Too Many Requests":           "rate_limit",
		"Rate limit exceeded, retry in 60s":        "rate_limit",
		"HTTP 401 Unauthorized":                    "auth_error",
		"authentication failed for this account":   "auth_error",
		"panic: runtime error: index out of range": "crash",
		"signal SIGSEGV: segmentation violation":   "crash",
		"Traceback (most recent call last):":       "crash",
		"dial tcp: connection refused":             "network_error",
	}
	for output, want := range failures {
		if kinds := classify(output); !kinds[want] {
			t.Errorf("real failure %q classified as %v, want %s", output, kinds, want)
		}
	}
}

// TestCheckProcessPaneLiveness covers the PID verdicts behind
// --robot-health and --robot-diagnose (ntm#359): a pane whose own process is
// the agent is running without children, and a dead pane is exited even when
// its remembered #{pane_pid} now names an unrelated live process.
func TestCheckProcessPaneLiveness(t *testing.T) {
	live := exec.CommandContext(t.Context(), "sleep", "30")
	if err := live.Start(); err != nil {
		t.Fatalf("start stand-in process: %v", err)
	}
	t.Cleanup(func() {
		_ = live.Process.Kill()
		_ = live.Wait()
	})
	pid := live.Process.Pid

	if got := checkProcess(tmux.Pane{ID: "%1", PID: pid}); !got.Running || got.Crashed {
		t.Fatalf("agent-root pane = %+v, want running", got)
	}
	got := checkProcess(tmux.Pane{ID: "%1", PID: pid, Dead: true})
	if got.Running || !got.Crashed || got.Reason != "pane process exited (pane is dead)" {
		t.Fatalf("dead pane whose stale PID is live = %+v, want crashed", got)
	}
}

// A switch-account recommendation consumes both RateLimited and the overall
// health state; check both so fixing just the display cannot hide a bad input.
func TestDiagnoseLiveRateLimitEvidence(t *testing.T) {
	const banner = "Rate limit exceeded, retry in 45s"
	for _, tc := range []struct {
		name, agent, frame  string
		height              int
		generating, limited bool
	}{
		{"Claude in flight", "cc", banner + "\n✻ Simmering… (esc to interrupt · 12s)\n ❯", 24, false, false},
		{"Codex in flight", "cod", banner + "\n• Working (esc to interrupt)", 24, false, false},
		{"generating", "cc", banner, 24, true, false},
		{"prose", "cc", "Rate limit handling was changed because a test hit rate limit", 24, false, false},
		{"recovered", "cod", banner + "\nNext turn completed successfully.\n›", 24, false, false},
		{"off screen", "cc", banner + "\n ❯\n\n\n", 3, false, false},
		{"deep on screen", "cc", banner + strings.Repeat("\nnote", 20) + "\n ❯", 40, false, false},
		{"provider error", "cc", banner + "\n ❯", 24, false, true},
		{"Claude quota choices", "cc", rateLimitFixture, 24, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := classifyPaneErrors(tc.frame, tc.agent, 80, tc.height, tc.generating)
			state, _ := calculateHealthState(&HealthCheck{ErrorCheck: result})
			if result.RateLimited != tc.limited || result.HasErrors != tc.limited || (state == HealthRateLimited) != tc.limited {
				t.Fatalf("state=%s, errors=%+v; want rate limited %v", state, result, tc.limited)
			}
			if tc.name == "provider error" && result.WaitSeconds != 45 {
				t.Errorf("WaitSeconds=%d, want 45", result.WaitSeconds)
			}
		})
	}
}

// Exercise diagnosis through the real health and activity checks. Testing only
// classifyPaneErrors misses cases where the stall classifier interprets the
// same rate-limit text as an error and recommends investigating a healthy pane.
func TestDiagnoseHealthUsesPaneGeometry(t *testing.T) {
	const banner = "Rate limit exceeded, retry in 45s"
	// A queued multiline composer can put a working marker more than 16
	// physical rows from the bottom of a narrow pane without scrolling it off
	// screen. Its wrapped task text is not a provider refusal.
	queuedRows := strings.Repeat("│ queued task detail │\n", 18)
	for _, tc := range []struct {
		name          string
		agentType     tmux.AgentType
		frame         string
		width, height int
		wantHealth    HealthState
	}{
		{
			name: "Claude working", agentType: tmux.AgentClaude,
			frame: banner + "\n✻ Simmering… (esc to interrupt · 12s)\n ❯\n",
			width: 80, height: 24, wantHealth: HealthHealthy,
		},
		{
			name: "Codex working", agentType: tmux.AgentCodex,
			frame: banner + "\n• Working (esc to interrupt)\n›\n",
			width: 80, height: 24, wantHealth: HealthHealthy,
		},
		{
			name: "narrow Claude working", agentType: tmux.AgentClaude,
			frame: "✻ Simmering…\n  (esc to interrupt · 12s)\n" + queuedRows + "Rate limit handling\n ❯\n",
			width: 26, height: 40, wantHealth: HealthHealthy,
		},
		{
			name: "narrow Codex working", agentType: tmux.AgentCodex,
			frame: "• Working\n  (esc to interrupt)\n" + queuedRows + "Rate limit handling\n›\n",
			width: 26, height: 40, wantHealth: HealthHealthy,
		},
		{
			name: "Claude recovered on short screen", agentType: tmux.AgentClaude,
			frame: banner + "\nCompleted the current task.\n ❯\n\n\n",
			width: 80, height: 4, wantHealth: HealthHealthy,
		},
		{
			name: "Codex recovered on short screen", agentType: tmux.AgentCodex,
			frame: banner + "\nCompleted the current task.\n›\n\n\n",
			width: 80, height: 4, wantHealth: HealthHealthy,
		},
		{
			name: "Claude current rate limit", agentType: tmux.AgentClaude,
			frame: banner + "\n ❯\n",
			width: 80, height: 24, wantHealth: HealthRateLimited,
		},
		{
			name: "Codex current rate limit", agentType: tmux.AgentCodex,
			frame: banner + "\n›\n",
			width: 80, height: 24, wantHealth: HealthRateLimited,
		},
		{
			name: "current network failure", agentType: tmux.AgentClaude,
			frame: "dial tcp: connection refused\n ❯\n",
			width: 80, height: 24, wantHealth: HealthUnhealthy,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := tmux.DefaultClient
			t.Cleanup(func() { tmux.DefaultClient = previous })
			client := tmux.NewClient("")
			client.Binary = filepath.Join(t.TempDir(), "tmux")
			// Only the terminal transport is stubbed; no classification result
			// is injected. Preserve trailing blank rows like capture-pane does.
			script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  capture-pane) printf '%%s' %s ;;\n  *) exit 2 ;;\nesac\n", tmux.ShellQuote(tc.frame))
			if err := os.WriteFile(client.Binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			tmux.DefaultClient = client
			pane := tmux.Pane{
				ID: "%7", Index: 1, PID: os.Getpid(), Type: tc.agentType,
				Width: tc.width, Height: tc.height,
			}
			var checked *HealthCheck
			out, err := getDiagnoseWithDependencies(t.Context(), DiagnoseOptions{Session: "health-test", Pane: -1}, diagnoseDependencies{
				sessionExists: func(context.Context, string) (bool, error) { return true, nil },
				listPanes:     func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
				projectKey:    func() (string, error) { return "", nil },
				checkHealth: func(pane tmux.Pane, agentType string) (*HealthCheck, error) {
					var err error
					checked, err = CheckAgentHealthWithActivity(pane, agentType)
					return checked, err
				},
			})
			if err != nil || out == nil || !out.Success || checked == nil {
				t.Fatalf("diagnosis=%+v health=%+v err=%v", out, checked, err)
			}
			if checked.StallCheck == nil || checked.StallCheck.ActivityState == "" {
				t.Fatalf("activity check did not classify the pane: %+v", checked.StallCheck)
			}
			if checked.HealthState != tc.wantHealth {
				t.Errorf("health=%s, want %s; stall=%+v errors=%+v", checked.HealthState, tc.wantHealth, checked.StallCheck, checked.ErrorCheck)
			}
			if checked.ErrorCheck.RateLimited != (tc.wantHealth == HealthRateLimited) {
				t.Errorf("rate-limit evidence disagrees with live pane: %+v", checked.ErrorCheck)
			}
			if out.Summary.TotalPanes != 1 {
				t.Fatalf("diagnosis skipped pane: %+v", out.Summary)
			}
			switch tc.wantHealth {
			case HealthHealthy:
				if out.OverallHealth != "healthy" || out.Summary.Healthy != 1 || len(out.Recommendations) != 0 || out.AutoFixAvail {
					t.Errorf("healthy pane received a false diagnosis: %+v", out)
				}
			case HealthRateLimited:
				if checked.ErrorCheck.WaitSeconds != 45 || out.Summary.RateLimited != 1 ||
					len(out.Recommendations) != 1 || out.Recommendations[0].Status != "rate_limited" ||
					out.Recommendations[0].Action != "wait" {
					t.Errorf("current provider refusal lost its wait recommendation: health=%+v diagnosis=%+v", checked.ErrorCheck, out)
				}
			case HealthUnhealthy:
				if out.Summary.Unresponsive != 1 || out.Summary.RateLimited != 0 ||
					len(out.Recommendations) != 1 || out.Recommendations[0].Status != "unresponsive" {
					t.Errorf("non-rate-limit failure lost its diagnosis: %+v", out)
				}
			}
		})
	}
}
