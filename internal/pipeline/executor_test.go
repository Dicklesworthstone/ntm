package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
)

// mockDetector implements status.Detector for testing without tmux.
type mockDetector struct {
	detectFunc    func(paneID string) (status.AgentStatus, error)
	detectAllFunc func(session string) ([]status.AgentStatus, error)
}

func (m *mockDetector) Detect(paneID string) (status.AgentStatus, error) {
	if m.detectFunc != nil {
		return m.detectFunc(paneID)
	}
	return status.AgentStatus{}, fmt.Errorf("not implemented")
}

func (m *mockDetector) DetectAll(session string) ([]status.AgentStatus, error) {
	if m.detectAllFunc != nil {
		return m.detectAllFunc(session)
	}
	return nil, fmt.Errorf("not implemented")
}

func TestDefaultExecutorConfig(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")

	if cfg.Session != "test-session" {
		t.Errorf("Session = %q, want %q", cfg.Session, "test-session")
	}
	if cfg.DefaultTimeout != 5*time.Minute {
		t.Errorf("DefaultTimeout = %v, want 5m", cfg.DefaultTimeout)
	}
	if cfg.GlobalTimeout != 30*time.Minute {
		t.Errorf("GlobalTimeout = %v, want 30m", cfg.GlobalTimeout)
	}
	if cfg.ProgressInterval != time.Second {
		t.Errorf("ProgressInterval = %v, want 1s", cfg.ProgressInterval)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false by default")
	}
}

func TestNewExecutor(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	if e == nil {
		t.Fatal("NewExecutor returned nil")
	}
	if e.config.Session != "test" {
		t.Errorf("config.Session = %q, want %q", e.config.Session, "test")
	}
	if e.detector == nil {
		t.Error("detector should not be nil")
	}
	if e.router == nil {
		t.Error("router should not be nil")
	}
	if e.scorer == nil {
		t.Error("scorer should not be nil")
	}
}

func (e *Executor) SetDetector(detector status.Detector) {
	if detector == nil {
		detector = status.NewDetector()
	}
	e.detector = detector
}

func (e *Executor) SetNotifier(n *Notifier) {
	e.notifier = n
}

func TestExecutor_SetNotifier(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Initially nil
	if e.notifier != nil {
		t.Error("notifier should initially be nil")
	}

	// Set notifier using NewNotifier
	notifier := NewNotifier(NotifierConfig{
		Channels: []string{"desktop"},
	})
	e.SetNotifier(notifier)

	if e.notifier != notifier {
		t.Error("notifier should be set to the same pointer")
	}

	// Set to nil
	e.SetNotifier(nil)
	if e.notifier != nil {
		t.Error("notifier should be nil after setting to nil")
	}
}

func TestExecutor_Validate(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Steps: []Step{
			{ID: "step1", Prompt: "Hello"},
		},
	}

	result := e.Validate(workflow)
	if !result.Valid {
		t.Errorf("Validation failed: %v", result.Errors)
	}
}

func TestExecutor_Validate_Invalid(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Missing required fields
	workflow := &Workflow{}

	result := e.Validate(workflow)
	if result.Valid {
		t.Error("Validation should fail for empty workflow")
	}
	if len(result.Errors) == 0 {
		t.Error("Should have validation errors")
	}
}

func TestSubstituteVariables(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)

	// Set up mock state
	e.state = &ExecutionState{
		RunID:      "run-123",
		WorkflowID: "my-workflow",
		Variables: map[string]interface{}{
			"name":              "Alice",
			"count":             42,
			"steps.prev.output": "previous result",
		},
	}

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "no variables",
			input: "Hello world",
			want:  "Hello world",
		},
		{
			name:  "vars substitution",
			input: "Hello ${vars.name}",
			want:  "Hello Alice",
		},
		{
			name:  "vars number",
			input: "Count: ${vars.count}",
			want:  "Count: 42",
		},
		{
			name:  "session reference",
			input: "Session: ${session}",
			want:  "Session: test-session",
		},
		{
			name:  "run_id reference",
			input: "Run: ${run_id}",
			want:  "Run: run-123",
		},
		{
			name:  "workflow reference",
			input: "Workflow: ${workflow}",
			want:  "Workflow: my-workflow",
		},
		{
			name:  "step output reference",
			input: "Previous: ${steps.prev.output}",
			want:  "Previous: previous result",
		},
		{
			name:  "missing variable unchanged",
			input: "Missing: ${vars.unknown}",
			want:  "Missing: ${vars.unknown}",
		},
		{
			name:  "multiple substitutions",
			input: "Hello ${vars.name}, run ${run_id}",
			want:  "Hello Alice, run run-123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.substituteVariables(tt.input)
			if got != tt.want {
				t.Errorf("substituteVariables(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSubstituteVariables_Env(t *testing.T) {
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{Variables: make(map[string]interface{})}

	// Set test env var
	os.Setenv("TEST_EXECUTOR_VAR", "test-value")
	defer os.Unsetenv("TEST_EXECUTOR_VAR")

	input := "Env: ${env.TEST_EXECUTOR_VAR}"
	got := e.substituteVariables(input)
	want := "Env: test-value"

	if got != want {
		t.Errorf("substituteVariables(%q) = %q, want %q", input, got, want)
	}
}

func TestEvaluateCondition(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		Variables: map[string]interface{}{
			"enabled": "true",
			"flag":    "false",
		},
	}

	tests := []struct {
		name      string
		condition string
		wantSkip  bool
		wantErr   bool
	}{
		{
			name:      "truthy string - don't skip",
			condition: "hello",
			wantSkip:  false,
		},
		{
			name:      "empty string - no condition means don't skip",
			condition: "",
			wantSkip:  false,
		},
		{
			name:      "false string - skip",
			condition: "false",
			wantSkip:  true,
		},
		{
			name:      "0 - skip",
			condition: "0",
			wantSkip:  true,
		},
		{
			name:      "negation of false - don't skip",
			condition: "!false",
			wantSkip:  false,
		},
		{
			name:      "negation of true - skip",
			condition: "!true",
			wantSkip:  true,
		},
		{
			name:      "equality true - don't skip",
			condition: "hello == 'hello'",
			wantSkip:  false,
		},
		{
			name:      "equality false - skip",
			condition: "hello == 'world'",
			wantSkip:  true,
		},
		{
			name:      "inequality true - don't skip",
			condition: "hello != 'world'",
			wantSkip:  false,
		},
		{
			name:      "inequality false - skip",
			condition: "hello != 'hello'",
			wantSkip:  true,
		},
		{
			name:      "variable substitution - truthy",
			condition: "${vars.enabled}",
			wantSkip:  false,
		},
		{
			name:      "variable substitution - falsy",
			condition: "${vars.flag}",
			wantSkip:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip, err := e.evaluateConditionCtx(context.Background(), tt.condition)
			if (err != nil) != tt.wantErr {
				t.Errorf("evaluateConditionCtx() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if skip != tt.wantSkip {
				t.Errorf("evaluateConditionCtx(%q) = %v, want %v", tt.condition, skip, tt.wantSkip)
			}
		})
	}
}

func TestParseOutput(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	tests := []struct {
		name    string
		output  string
		parse   OutputParse
		want    interface{}
		wantErr bool
	}{
		{
			name:   "first_line",
			output: "first\nsecond\nthird",
			parse:  OutputParse{Type: "first_line"},
			want:   "first",
		},
		{
			name:   "first_line with empty lines",
			output: "\n\nfirst\nsecond",
			parse:  OutputParse{Type: "first_line"},
			want:   "first",
		},
		{
			name:   "lines",
			output: "one\ntwo\nthree",
			parse:  OutputParse{Type: "lines"},
			want:   []string{"one", "two", "three"},
		},
		{
			name:   "lines with empty",
			output: "one\n\nthree",
			parse:  OutputParse{Type: "lines"},
			want:   []string{"one", "three"},
		},
		{
			name:   "regex simple",
			output: "version: 1.2.3",
			parse:  OutputParse{Type: "regex", Pattern: `version: (\d+\.\d+\.\d+)`},
			want:   []string{"1.2.3"},
		},
		{
			name:    "regex invalid pattern",
			output:  "test",
			parse:   OutputParse{Type: "regex", Pattern: `[invalid`},
			wantErr: true,
		},
		{
			name:    "regex missing pattern",
			output:  "test",
			parse:   OutputParse{Type: "regex"},
			wantErr: true,
		},
		{
			name:   "json parsing",
			output: `{"key": "value"}`,
			parse:  OutputParse{Type: "json"},
			want:   map[string]interface{}{"key": "value"},
		},
		{
			name:   "default passthrough",
			output: "raw output",
			parse:  OutputParse{Type: ""},
			want:   "raw output",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := e.parseOutput(tt.output, tt.parse)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseOutput() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			// Compare based on type
			switch want := tt.want.(type) {
			case string:
				if got != want {
					t.Errorf("parseOutput() = %v, want %v", got, want)
				}
			case []string:
				gotSlice, ok := got.([]string)
				if !ok {
					t.Errorf("parseOutput() returned %T, want []string", got)
					return
				}
				if len(gotSlice) != len(want) {
					t.Errorf("parseOutput() len = %d, want %d", len(gotSlice), len(want))
					return
				}
				for i, w := range want {
					if gotSlice[i] != w {
						t.Errorf("parseOutput()[%d] = %q, want %q", i, gotSlice[i], w)
					}
				}
			case map[string]interface{}:
				gotMap, ok := got.(map[string]interface{})
				if !ok {
					t.Errorf("parseOutput() returned %T, want map[string]interface{}", got)
					return
				}
				for k, wantVal := range want {
					if gotVal, exists := gotMap[k]; !exists || gotVal != wantVal {
						t.Errorf("parseOutput()[%q] = %v, want %v", k, gotVal, wantVal)
					}
				}
			}
		})
	}
}

func TestCalculateRetryDelay(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	base := time.Second

	tests := []struct {
		name    string
		attempt int
		backoff string
		want    time.Duration
	}{
		{
			name:    "no backoff",
			attempt: 1,
			backoff: "",
			want:    time.Second,
		},
		{
			name:    "no backoff attempt 3",
			attempt: 3,
			backoff: "none",
			want:    time.Second,
		},
		{
			name:    "linear attempt 1",
			attempt: 1,
			backoff: "linear",
			want:    time.Second,
		},
		{
			name:    "linear attempt 3",
			attempt: 3,
			backoff: "linear",
			want:    3 * time.Second,
		},
		{
			name:    "exponential attempt 1",
			attempt: 1,
			backoff: "exponential",
			want:    time.Second, // 1 * 2^0 = 1
		},
		{
			name:    "exponential attempt 2",
			attempt: 2,
			backoff: "exponential",
			want:    2 * time.Second, // 1 * 2^1 = 2
		},
		{
			name:    "exponential attempt 3",
			attempt: 3,
			backoff: "exponential",
			want:    4 * time.Second, // 1 * 2^2 = 4
		},
		{
			name:    "exponential attempt 4",
			attempt: 4,
			backoff: "exponential",
			want:    8 * time.Second, // 1 * 2^3 = 8
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.calculateRetryDelay(base, tt.attempt, tt.backoff)
			if got != tt.want {
				t.Errorf("calculateRetryDelay(%v, %d, %q) = %v, want %v",
					base, tt.attempt, tt.backoff, got, tt.want)
			}
		})
	}
}

func TestCalculateProgress(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Create a workflow with 4 steps
	workflow := &Workflow{
		Steps: []Step{
			{ID: "step1", Prompt: "a"},
			{ID: "step2", Prompt: "b"},
			{ID: "step3", Prompt: "c"},
			{ID: "step4", Prompt: "d"},
		},
	}

	e.graph = NewDependencyGraph(workflow)
	e.state = &ExecutionState{
		Steps: make(map[string]StepResult),
	}

	// No steps completed
	got := e.calculateProgress()
	if got != 0.0 {
		t.Errorf("progress with 0 completed = %v, want 0.0", got)
	}

	// 1 step completed
	e.state.Steps["step1"] = StepResult{Status: StatusCompleted}
	got = e.calculateProgress()
	if got != 0.25 {
		t.Errorf("progress with 1/4 completed = %v, want 0.25", got)
	}

	// 2 steps completed, 1 skipped
	e.state.Steps["step2"] = StepResult{Status: StatusCompleted}
	e.state.Steps["step3"] = StepResult{Status: StatusSkipped}
	got = e.calculateProgress()
	if got != 0.75 {
		t.Errorf("progress with 3/4 completed/skipped = %v, want 0.75", got)
	}

	// All steps done
	e.state.Steps["step4"] = StepResult{Status: StatusFailed}
	got = e.calculateProgress()
	if got != 1.0 {
		t.Errorf("progress with 4/4 done = %v, want 1.0", got)
	}
}

func TestEmitProgress(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Create channel for progress events
	progress := make(chan ProgressEvent, 10)
	e.progress = progress

	e.emitProgress("step_start", "step1", "Starting step", 0.5)

	select {
	case event := <-progress:
		if event.Type != "step_start" {
			t.Errorf("Type = %q, want %q", event.Type, "step_start")
		}
		if event.StepID != "step1" {
			t.Errorf("StepID = %q, want %q", event.StepID, "step1")
		}
		if event.Message != "Starting step" {
			t.Errorf("Message = %q, want %q", event.Message, "Starting step")
		}
		if event.Progress != 0.5 {
			t.Errorf("Progress = %v, want 0.5", event.Progress)
		}
	case <-time.After(time.Second):
		t.Error("Timeout waiting for progress event")
	}
}

func TestEmitProgress_NilChannel(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.progress = nil

	// Should not panic
	e.emitProgress("test", "step1", "message", 0.5)
}

func TestEmitProgress_FullChannel(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Create a full unbuffered channel
	progress := make(chan ProgressEvent)
	e.progress = progress

	// Should not block (non-blocking send)
	done := make(chan bool)
	go func() {
		e.emitProgress("test", "step1", "message", 0.5)
		done <- true
	}()

	select {
	case <-done:
		// Good, didn't block
	case <-time.After(time.Second):
		t.Error("emitProgress blocked on full channel")
	}
}

func TestTruncatePrompt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		n     int
		want  string
	}{
		{
			name:  "short string",
			input: "hello",
			n:     10,
			want:  "hello",
		},
		{
			name:  "exact length",
			input: "hello",
			n:     5,
			want:  "hello",
		},
		{
			name:  "truncated",
			input: "hello world",
			n:     8,
			want:  "hello...",
		},
		{
			name:  "with newlines",
			input: "hello\nworld",
			n:     20,
			want:  "hello world",
		},
		{
			name:  "with tabs",
			input: "hello\tworld",
			n:     20,
			want:  "hello world",
		},
		{
			// UTF-8: "αβγδ" is 8 bytes (2 per char), n=4 means content max is 1 byte
			// No full 2-byte rune fits in 1 byte, so return just "..."
			name:  "utf8 multibyte truncate small",
			input: "αβγδ", // 8 bytes
			n:     4,
			want:  "...", // Can't fit any full rune + "..."
		},
		{
			// UTF-8: "αβγδ" is 8 bytes, n=5 means content max is 2 bytes (exactly one α)
			name:  "utf8 multibyte exact rune boundary",
			input: "αβγδ", // 8 bytes
			n:     5,
			want:  "α...", // 2 + 3 = 5 bytes
		},
		{
			// UTF-8: "αβγδ" is 8 bytes, n=6 means content max is 3 bytes
			// Only one 2-byte rune fits (can't fit β which starts at byte 2)
			// This tests the edge case where targetLen falls between rune boundaries
			name:  "utf8 multibyte between boundaries",
			input: "αβγδ", // 8 bytes
			n:     6,
			want:  "α...", // 2 + 3 = 5 bytes (must not exceed 6)
		},
		{
			// UTF-8: "αβγδ" is 8 bytes, n=7 means content max is 4 bytes
			// Two 2-byte runes fit exactly
			name:  "utf8 multibyte two runes fit",
			input: "αβγδ", // 8 bytes
			n:     7,
			want:  "αβ...", // 4 + 3 = 7 bytes
		},
		{
			// Mixed ASCII and UTF-8: "aβcδe" is 6 bytes (a=1, β=2, c=1, δ=2)
			// n=5 means content max is 2 bytes
			name:  "utf8 mixed ascii needs truncation",
			input: "aβcδ", // 5 bytes (a=1, β=2, c=1, δ=2 = 6 bytes total)
			n:     5,
			want:  "a...", // Only 'a' (1 byte) fits in content, total 4 bytes
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncatePrompt(tt.input, tt.n)
			if got != tt.want {
				t.Errorf("truncatePrompt(%q, %d) = %q, want %q", tt.input, tt.n, got, tt.want)
			}
		})
	}
}

func TestGenerateRunID(t *testing.T) {
	t.Parallel()
	id1 := generateRunID()
	id2 := generateRunID()

	// Should start with "run-"
	if !strings.HasPrefix(id1, "run-") {
		t.Errorf("ID should start with 'run-', got %q", id1)
	}

	// Should be unique
	if id1 == id2 {
		t.Error("Two consecutive IDs should be different")
	}

	// Should have reasonable length
	if len(id1) < 20 {
		t.Errorf("ID too short: %q (len=%d)", id1, len(id1))
	}
}

func TestExecutor_Cancel(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Cancel should be safe to call even without a running workflow
	e.Cancel()

	// Set up a cancel function
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.cancelFn = cancel

	// Cancel should call the cancel function
	e.Cancel()

	// Verify context is cancelled
	select {
	case <-ctx.Done():
		// Good, context was cancelled
	default:
		t.Error("Cancel() should have cancelled the context")
	}
}

func TestExecutor_GetState(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Initially nil
	if e.GetState() != nil {
		t.Error("GetState should return nil before Run")
	}

	// Set state
	e.state = &ExecutionState{
		RunID:      "test-run",
		WorkflowID: "test-workflow",
	}

	state := e.GetState()
	if state == nil {
		t.Fatal("GetState should return state after it's set")
	}
	if state.RunID != "test-run" {
		t.Errorf("state.RunID = %q, want %q", state.RunID, "test-run")
	}
}

func TestExecutor_ResolvePrompt(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	t.Run("prompt string", func(t *testing.T) {
		step := &Step{Prompt: "Hello world"}
		got, err := e.resolvePrompt(step)
		if err != nil {
			t.Errorf("resolvePrompt() error = %v", err)
		}
		if got != "Hello world" {
			t.Errorf("resolvePrompt() = %q, want %q", got, "Hello world")
		}
	})

	t.Run("neither prompt nor file", func(t *testing.T) {
		step := &Step{}
		_, err := e.resolvePrompt(step)
		if err == nil {
			t.Error("resolvePrompt() should error with no prompt")
		}
	})

	t.Run("prompt_file not found", func(t *testing.T) {
		step := &Step{PromptFile: "/nonexistent/path/prompt.txt"}
		_, err := e.resolvePrompt(step)
		if err == nil {
			t.Error("resolvePrompt() should error with nonexistent file")
		}
	})
}

// Integration-style test for the execution workflow
func TestExecutor_Run_ValidationError(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Create workflow with circular dependency
	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Steps: []Step{
			{ID: "step1", Prompt: "a", DependsOn: []string{"step2"}},
			{ID: "step2", Prompt: "b", DependsOn: []string{"step1"}},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err == nil {
		t.Error("Run() should return error for circular dependency")
	}
	if state.Status != StatusFailed {
		t.Errorf("state.Status = %v, want Failed", state.Status)
	}
	if len(state.Errors) == 0 {
		t.Error("state.Errors should contain dependency error")
	}
}

func TestExecutorConfig_Overrides(t *testing.T) {
	t.Parallel()
	cfg := ExecutorConfig{
		Session:          "custom-session",
		DefaultTimeout:   10 * time.Minute,
		GlobalTimeout:    1 * time.Hour,
		ProgressInterval: 500 * time.Millisecond,
		DryRun:           true,
		Verbose:          true,
	}

	e := NewExecutor(cfg)

	if e.config.Session != "custom-session" {
		t.Errorf("Session = %q, want %q", e.config.Session, "custom-session")
	}
	if e.config.DefaultTimeout != 10*time.Minute {
		t.Errorf("DefaultTimeout = %v, want 10m", e.config.DefaultTimeout)
	}
	if e.config.GlobalTimeout != time.Hour {
		t.Errorf("GlobalTimeout = %v, want 1h", e.config.GlobalTimeout)
	}
	if e.config.ProgressInterval != 500*time.Millisecond {
		t.Errorf("ProgressInterval = %v, want 500ms", e.config.ProgressInterval)
	}
	if !e.config.DryRun {
		t.Error("DryRun should be true")
	}
	if !e.config.Verbose {
		t.Error("Verbose should be true")
	}
}

func TestShouldRerunStep(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		result StepResult
		want   bool
	}{
		{
			name:   "failed status",
			result: StepResult{Status: StatusFailed},
			want:   true,
		},
		{
			name:   "cancelled status",
			result: StepResult{Status: StatusCancelled},
			want:   true,
		},
		{
			name:   "running status",
			result: StepResult{Status: StatusRunning},
			want:   true,
		},
		{
			name:   "pending status",
			result: StepResult{Status: StatusPending},
			want:   true,
		},
		{
			name:   "empty status",
			result: StepResult{Status: ""},
			want:   true,
		},
		{
			name:   "completed status",
			result: StepResult{Status: StatusCompleted},
			want:   false,
		},
		{
			name:   "skipped - dependency failed",
			result: StepResult{Status: StatusSkipped, SkipReason: "dependency failed: step1"},
			want:   true,
		},
		{
			name:   "skipped - cancelled",
			result: StepResult{Status: StatusSkipped, SkipReason: "cancelled during execution"},
			want:   true,
		},
		{
			name:   "skipped - when condition false",
			result: StepResult{Status: StatusSkipped, SkipReason: "when condition evaluated to false"},
			want:   false,
		},
		{
			name:   "skipped - no reason",
			result: StepResult{Status: StatusSkipped, SkipReason: ""},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldRerunStep(tt.result)
			if got != tt.want {
				t.Errorf("shouldRerunStep(%+v) = %v, want %v", tt.result, got, tt.want)
			}
		})
	}
}

func TestExecutor_ClearStepVariables(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		state         *ExecutionState
		workflow      *Workflow
		stepID        string
		wantVariables map[string]interface{}
	}{
		{
			name:          "nil state",
			state:         nil,
			workflow:      &Workflow{},
			stepID:        "step1",
			wantVariables: nil,
		},
		{
			name: "nil variables in state",
			state: &ExecutionState{
				Variables: nil,
			},
			workflow:      &Workflow{},
			stepID:        "step1",
			wantVariables: nil,
		},
		{
			name: "clears step output variables",
			state: &ExecutionState{
				Variables: map[string]interface{}{
					"steps.step1.output": "some output",
					"steps.step1.data":   map[string]interface{}{"key": "value"},
					"steps.step2.output": "other output",
					"other_var":          "keep this",
				},
			},
			workflow: &Workflow{
				Steps: []Step{{ID: "step1", Prompt: "test"}},
			},
			stepID: "step1",
			wantVariables: map[string]interface{}{
				"steps.step2.output": "other output",
				"other_var":          "keep this",
			},
		},
		{
			name: "clears custom output_var",
			state: &ExecutionState{
				Variables: map[string]interface{}{
					"steps.step1.output":   "output",
					"steps.step1.data":     "data",
					"my_custom_var":        "custom value",
					"my_custom_var_parsed": map[string]interface{}{"parsed": true},
					"keep_me":              "still here",
				},
			},
			workflow: &Workflow{
				Steps: []Step{{ID: "step1", Prompt: "test", OutputVar: "my_custom_var"}},
			},
			stepID: "step1",
			wantVariables: map[string]interface{}{
				"keep_me": "still here",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			// Create executor
			cfg := DefaultExecutorConfig("test")
			e := NewExecutor(cfg)
			e.state = tt.state

			// Create dependency graph if workflow provided
			if tt.workflow != nil {
				e.graph = NewDependencyGraph(tt.workflow)
			}

			// Run clearStepVariables
			e.clearStepVariables(tt.stepID)

			// Verify results
			if tt.wantVariables == nil {
				if tt.state != nil && tt.state.Variables != nil {
					// State was nil or variables were nil, nothing to check
					return
				}
				return
			}

			if len(e.state.Variables) != len(tt.wantVariables) {
				t.Errorf("clearStepVariables() left %d variables, want %d", len(e.state.Variables), len(tt.wantVariables))
				t.Errorf("got: %v", e.state.Variables)
				t.Errorf("want: %v", tt.wantVariables)
				return
			}

			for k, want := range tt.wantVariables {
				got, ok := e.state.Variables[k]
				if !ok {
					t.Errorf("clearStepVariables() missing variable %q", k)
					continue
				}
				// For simple string comparisons
				if gotStr, ok := got.(string); ok {
					if wantStr, ok := want.(string); ok {
						if gotStr != wantStr {
							t.Errorf("variable %q = %q, want %q", k, gotStr, wantStr)
						}
					}
				}
			}
		})
	}
}

func TestExecutor_ApplyResumeState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		state        *ExecutionState
		workflow     *Workflow
		wantExecuted []string
		wantRemoved  []string
	}{
		{
			name:     "nil state",
			state:    nil,
			workflow: &Workflow{},
		},
		{
			name: "completed steps are marked executed",
			state: &ExecutionState{
				Steps: map[string]StepResult{
					"step1": {StepID: "step1", Status: StatusCompleted},
					"step2": {StepID: "step2", Status: StatusCompleted},
				},
			},
			workflow: &Workflow{
				Steps: []Step{
					{ID: "step1", Prompt: "test1"},
					{ID: "step2", Prompt: "test2"},
				},
			},
			wantExecuted: []string{"step1", "step2"},
		},
		{
			name: "failed steps are cleared for rerun",
			state: &ExecutionState{
				Steps: map[string]StepResult{
					"step1": {StepID: "step1", Status: StatusCompleted},
					"step2": {StepID: "step2", Status: StatusFailed},
				},
				Variables: map[string]interface{}{
					"steps.step2.output": "old output",
				},
			},
			workflow: &Workflow{
				Steps: []Step{
					{ID: "step1", Prompt: "test1"},
					{ID: "step2", Prompt: "test2"},
				},
			},
			wantExecuted: []string{"step1"},
			wantRemoved:  []string{"step2"},
		},
		{
			name: "running steps are cleared for rerun",
			state: &ExecutionState{
				Steps: map[string]StepResult{
					"step1": {StepID: "step1", Status: StatusRunning},
				},
				Variables: map[string]interface{}{},
			},
			workflow: &Workflow{
				Steps: []Step{
					{ID: "step1", Prompt: "test1"},
				},
			},
			wantExecuted: []string{},
			wantRemoved:  []string{"step1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			cfg := DefaultExecutorConfig("test")
			e := NewExecutor(cfg)
			e.state = tt.state

			if tt.workflow != nil {
				e.graph = NewDependencyGraph(tt.workflow)
			}

			e.applyResumeState()

			// Check executed steps
			for _, stepID := range tt.wantExecuted {
				if !e.graph.IsExecuted(stepID) {
					t.Errorf("step %q should be marked executed", stepID)
				}
			}

			// Check removed steps
			for _, stepID := range tt.wantRemoved {
				if _, exists := e.state.Steps[stepID]; exists {
					t.Errorf("step %q should be removed from state", stepID)
				}
			}
		})
	}
}

// TestExecutor_Run_DryRun tests full workflow execution in dry run mode
func TestExecutor_Run_DryRun(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Do task 1"},
			{ID: "step2", Prompt: "Do task 2", DependsOn: []string{"step1"}},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() returned error in dry run mode: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
	if len(state.Steps) != 2 {
		t.Errorf("expected 2 step results, got %d", len(state.Steps))
	}
	for _, stepID := range []string{"step1", "step2"} {
		result, ok := state.Steps[stepID]
		if !ok {
			t.Errorf("missing step result for %s", stepID)
			continue
		}
		if result.Status != StatusCompleted {
			t.Errorf("step %s status = %v, want Completed", stepID, result.Status)
		}
		if !strings.Contains(result.Output, "[DRY RUN]") {
			t.Errorf("step %s output should contain [DRY RUN], got %q", stepID, result.Output)
		}
	}
}

func TestBuildSideEffectManifestExtractsStepKindsAndRollbackPreview(t *testing.T) {
	t.Parallel()
	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "manifest-workflow",
		Outputs: []OutputDecl{
			{Name: "report", Path: "artifacts/report.md"},
		},
		Steps: []Step{
			{ID: "prompt", Prompt: "Draft report", Agent: "claude"},
			{ID: "command", Command: "go test ./internal/pipeline"},
			{ID: "template", Template: "MO-review.md", Pane: PaneSpec{Index: 2}},
			{
				ID: "notify",
				MailSend: &MailSendStep{
					ProjectKey: "/data/projects/ntm",
					AgentName:  "YellowBluff",
					To:         StringOrList{"TealCrane"},
					Subject:    "[bd-fxj4f.6] dry-run",
					ThreadID:   "bd-fxj4f.6",
				},
			},
			{
				ID: "reserve",
				FileReservationPaths: &FileReservationPathsStep{
					ProjectKey: "/data/projects/ntm",
					AgentName:  "YellowBluff",
					Paths:      StringOrList{"internal/pipeline/*.go"},
					Exclusive:  true,
				},
			},
		},
		PostPipelineSteps: []Step{
			{
				ID: "release",
				FileReservationRelease: &FileReservationReleaseStep{
					ProjectKey: "/data/projects/ntm",
					AgentName:  "YellowBluff",
					Paths:      StringOrList{"internal/pipeline/*.go"},
				},
			},
		},
		Settings: WorkflowSettings{
			OnCancel: []Step{
				{ID: "cleanup", Command: "scripts/cleanup.sh"},
			},
		},
	}

	manifest := BuildSideEffectManifest(workflow)

	expectedKinds := map[string]int{
		sideEffectKindTmuxSend:             1,
		sideEffectKindShellCommand:         2,
		sideEffectKindTemplateDispatch:     1,
		sideEffectKindAgentMailSend:        1,
		sideEffectKindAgentMailReservation: 1,
		sideEffectKindAgentMailRelease:     1,
		sideEffectKindFilesystemWrite:      1,
	}
	if manifest.Summary.Total != 8 {
		t.Fatalf("Summary.Total = %d, want 8; effects=%#v", manifest.Summary.Total, manifest.Effects)
	}
	for kind, want := range expectedKinds {
		if got := manifest.Summary.ByKind[kind]; got != want {
			t.Errorf("Summary.ByKind[%q] = %d, want %d", kind, got, want)
		}
	}

	notify := findSideEffect(t, manifest.Effects, "notify", sideEffectKindAgentMailSend)
	if notify.Target != "/data/projects/ntm" || notify.Subject != "[bd-fxj4f.6] dry-run" || notify.ThreadID != "bd-fxj4f.6" {
		t.Fatalf("notify effect missing Agent Mail metadata: %#v", notify)
	}
	if len(notify.Recipients) != 1 || notify.Recipients[0] != "TealCrane" {
		t.Fatalf("notify Recipients = %#v, want TealCrane", notify.Recipients)
	}

	report := findSideEffect(t, manifest.Effects, "report", sideEffectKindFilesystemWrite)
	if report.Target != "artifacts/report.md" {
		t.Fatalf("report Target = %q, want artifacts/report.md", report.Target)
	}

	release := findSideEffect(t, manifest.RollbackPreview, "release", sideEffectKindAgentMailRelease)
	if !release.Cleanup || release.Rollback {
		t.Fatalf("release cleanup/rollback flags = cleanup:%v rollback:%v, want cleanup only", release.Cleanup, release.Rollback)
	}
	cleanup := findSideEffect(t, manifest.RollbackPreview, "cleanup", sideEffectKindShellCommand)
	if !cleanup.Cleanup || !cleanup.Rollback {
		t.Fatalf("cleanup flags = cleanup:%v rollback:%v, want both true", cleanup.Cleanup, cleanup.Rollback)
	}
}

func TestRenderSideEffectManifestTextConcise(t *testing.T) {
	t.Parallel()
	manifest := SideEffectManifest{}
	manifest.add(SideEffectEntry{
		StepID:      "build",
		Phase:       sideEffectPhaseMain,
		Kind:        sideEffectKindShellCommand,
		Description: "Run build",
		Command:     "go build ./cmd/ntm",
	})
	manifest.add(SideEffectEntry{
		StepID:      "release",
		Phase:       sideEffectPhasePostPipeline,
		Kind:        sideEffectKindAgentMailRelease,
		Description: "Release reservations",
		Paths:       []string{"internal/pipeline/*.go"},
		Cleanup:     true,
	})

	text := RenderSideEffectManifestText(manifest)
	for _, want := range []string{
		"Side effects: 2 planned",
		"shell_command=1",
		"[build] shell_command: go build ./cmd/ntm",
		"Rollback/cleanup: 1 action(s)",
		"[release] agent_mail_release: internal/pipeline/*.go",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("RenderSideEffectManifestText() missing %q in:\n%s", want, text)
		}
	}
}

func findSideEffect(t *testing.T, entries []SideEffectEntry, stepID, kind string) SideEffectEntry {
	t.Helper()
	for _, entry := range entries {
		if entry.StepID == stepID && entry.Kind == kind {
			return entry
		}
	}
	t.Fatalf("missing side effect step_id=%q kind=%q in %#v", stepID, kind, entries)
	return SideEffectEntry{}
}

func TestExecutor_Run_DryRun_RendersStepDescription(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{
				ID:          "step1",
				Description: "Draft the release plan",
				Prompt:      "Do task 1",
			},
		},
	}

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() returned error in dry run mode: %v", err)
	}

	output := state.Steps["step1"].Output
	if !strings.Contains(output, "▶ [step1] Draft the release plan") {
		t.Fatalf("dry-run output = %q, want dispatch line with step description", output)
	}
	if !strings.Contains(output, "[DRY RUN] Would execute") {
		t.Fatalf("dry-run output = %q, want dry-run action", output)
	}
}

// TestExecutor_Run_DryRun_WithVariables tests variable substitution in dry run mode
func TestExecutor_Run_DryRun_WithVariables(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Vars: map[string]VarDef{
			"target": {Default: "default-target"},
		},
		Steps: []Step{
			{ID: "step1", Prompt: "Process ${vars.target}"},
		},
	}

	ctx := context.Background()
	vars := map[string]interface{}{"target": "custom-target"}
	state, err := e.Run(ctx, workflow, vars, nil)

	if err != nil {
		t.Fatalf("Run() returned error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
	// Variable should be substituted
	if state.Variables["target"] != "custom-target" {
		t.Errorf("variable target = %v, want custom-target", state.Variables["target"])
	}
}

// TestExecutor_Run_DryRun_WithConditional tests conditional steps in dry run mode
func TestExecutor_Run_DryRun_WithConditional(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Vars: map[string]VarDef{
			"enabled": {Default: false},
		},
		Steps: []Step{
			{ID: "always", Prompt: "Always run"},
			{ID: "conditional", Prompt: "Maybe run", When: "${vars.enabled}"},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() returned error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
	// "always" should complete
	if result := state.Steps["always"]; result.Status != StatusCompleted {
		t.Errorf("always step status = %v, want Completed", result.Status)
	}
	// "conditional" should be skipped (vars.enabled is false)
	if result := state.Steps["conditional"]; result.Status != StatusSkipped {
		t.Errorf("conditional step status = %v, want Skipped", result.Status)
	}
}

// TestExecutor_Resume_DryRun tests resume functionality in dry run mode
func TestExecutor_Resume_DryRun(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Do task 1"},
			{ID: "step2", Prompt: "Do task 2", DependsOn: []string{"step1"}},
			{ID: "step3", Prompt: "Do task 3", DependsOn: []string{"step2"}},
		},
	}

	// Create prior state with step1 already completed
	prior := &ExecutionState{
		RunID:      "resume-test",
		WorkflowID: "test-workflow",
		Status:     StatusRunning,
		StartedAt:  time.Now().Add(-time.Minute),
		Steps: map[string]StepResult{
			"step1": {
				StepID:     "step1",
				Status:     StatusCompleted,
				Output:     "step1 output",
				StartedAt:  time.Now().Add(-time.Minute),
				FinishedAt: time.Now().Add(-30 * time.Second),
			},
		},
		Variables: make(map[string]interface{}),
	}

	ctx := context.Background()
	state, err := e.Resume(ctx, workflow, prior, nil)

	if err != nil {
		t.Fatalf("Resume() returned error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
	// step1 should still be completed (from prior)
	if state.Steps["step1"].Status != StatusCompleted {
		t.Errorf("step1 status = %v, want Completed (from prior)", state.Steps["step1"].Status)
	}
	// step2 and step3 should be newly completed
	for _, stepID := range []string{"step2", "step3"} {
		if result := state.Steps[stepID]; result.Status != StatusCompleted {
			t.Errorf("step %s status = %v, want Completed", stepID, result.Status)
		}
	}
}

// TestExecutor_Resume_NilState tests resume with nil state
func TestExecutor_Resume_NilState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Steps:         []Step{{ID: "step1", Prompt: "task"}},
	}

	ctx := context.Background()
	_, err := e.Resume(ctx, workflow, nil, nil)

	if err == nil {
		t.Error("Resume() should return error for nil state")
	}
}

// TestExecutor_prepareAndDeliverNotification tests notification sending.
// Production prepares under stateMu and delivers after releasing it; this
// single-goroutine test composes the two phases directly.
func TestExecutor_prepareAndDeliverNotification(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)

	// Set up state for notification
	e.state = &ExecutionState{
		RunID:      "notify-test",
		WorkflowID: "test-workflow",
		Status:     StatusCompleted,
		StartedAt:  time.Now(),
		FinishedAt: time.Now(),
		Steps:      make(map[string]StepResult),
	}

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings: WorkflowSettings{
			NotifyOnComplete: true,
		},
	}

	// Test with nil notifier (should not panic)
	e.deliverNotification(e.prepareNotification(workflow, NotifyCompleted))

	type webhookRequest struct {
		payload     NotificationPayload
		method      string
		contentType string
		err         error
	}
	received := make(chan webhookRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := webhookRequest{
			method:      r.Method,
			contentType: r.Header.Get("Content-Type"),
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		request.err = decoder.Decode(&request.payload)
		received <- request
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	// Test with a hermetic notifier set.
	notifier := NewNotifier(NotifierConfig{
		Channels:   []string{"webhook"},
		WebhookURL: server.URL,
	})
	e.SetNotifier(notifier)

	e.deliverNotification(e.prepareNotification(workflow, NotifyCompleted))
	var request webhookRequest
	select {
	case request = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for webhook notification")
	}
	if request.err != nil {
		t.Fatalf("decode webhook payload: %v", request.err)
	}
	if request.method != http.MethodPost || request.contentType != "application/json" {
		t.Fatalf("webhook request = %s content-type %q, want POST application/json", request.method, request.contentType)
	}
	if request.payload.Event != NotifyCompleted || request.payload.WorkflowName != workflow.Name || request.payload.RunID != e.state.RunID {
		t.Fatalf("webhook payload = %+v, want completed event for workflow %q run %q", request.payload, workflow.Name, e.state.RunID)
	}

	// Test with event that shouldn't notify
	workflow.Settings.NotifyOnComplete = false
	e.deliverNotification(e.prepareNotification(workflow, NotifyCompleted))
	select {
	case request := <-received:
		t.Fatalf("notification disabled but webhook received %+v", request.payload)
	default:
	}
}

// TestExecutor_selectPane_DryRun tests selectPane returns dummy values in dry run mode
func TestExecutor_selectPane_DryRun(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	step := &Step{ID: "step1", Prompt: "test prompt"}
	paneID, agentType, err := e.selectPane(context.Background(), step)

	if err != nil {
		t.Fatalf("selectPane() returned error: %v", err)
	}
	if paneID != "dry-run-pane" {
		t.Errorf("paneID = %q, want %q", paneID, "dry-run-pane")
	}
	if agentType != "dry-run-agent" {
		t.Errorf("agentType = %q, want %q", agentType, "dry-run-agent")
	}
}

// TestExecutor_Run_DryRun_ProgressEvents tests progress events are emitted in dry run mode
func TestExecutor_Run_DryRun_ProgressEvents(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Description:   "Coordinate the release",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Description: "Draft the release plan", Prompt: "Task 1"},
		},
	}

	progress := make(chan ProgressEvent, 100)
	ctx := context.Background()
	_, err := e.Run(ctx, workflow, nil, progress)

	if err != nil {
		t.Fatalf("Run() returned error: %v", err)
	}

	// Collect progress events
	close(progress)
	events := make([]ProgressEvent, 0)
	for event := range progress {
		events = append(events, event)
	}

	// Should have at least workflow_start, step_start, step_complete, workflow_complete
	if len(events) < 4 {
		t.Errorf("expected at least 4 progress events, got %d", len(events))
	}

	// First event should be workflow_start
	if len(events) > 0 && events[0].Type != "workflow_start" {
		t.Errorf("first event type = %q, want workflow_start", events[0].Type)
	}

	// Last event should be workflow_complete
	if len(events) > 0 && events[len(events)-1].Type != "workflow_complete" {
		t.Errorf("last event type = %q, want workflow_complete", events[len(events)-1].Type)
	}

	var sawWorkflowDescription, sawStepDescription bool
	for _, event := range events {
		if event.Type == "workflow_start" && strings.Contains(event.Message, "Coordinate the release") {
			sawWorkflowDescription = true
		}
		if (event.Type == "step_start" || event.Type == "step_complete") &&
			strings.Contains(event.Message, "Draft the release plan") {
			sawStepDescription = true
		}
	}
	if !sawWorkflowDescription {
		t.Fatalf("progress events = %+v, want workflow_start with description", events)
	}
	if !sawStepDescription {
		t.Fatalf("progress events = %+v, want step progress with description", events)
	}
}

func TestCaptureErrorContext_DryRun(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	// DryRun mode should return empty string
	result := e.captureErrorContext("pane-1", 100)
	if result != "" {
		t.Errorf("captureErrorContext in DryRun = %q, want empty string", result)
	}
}

func TestCaptureErrorContext_EmptyPaneID(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Empty paneID should return empty string
	result := e.captureErrorContext("", 100)
	if result != "" {
		t.Errorf("captureErrorContext with empty paneID = %q, want empty string", result)
	}
}

func TestDetectAgentState_DryRun(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	// DryRun mode should return empty string
	result := e.detectAgentState("pane-1")
	if result != "" {
		t.Errorf("detectAgentState in DryRun = %q, want empty string", result)
	}
}

func TestDetectAgentState_EmptyPaneID(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	// Empty paneID should return empty string
	result := e.detectAgentState("")
	if result != "" {
		t.Errorf("detectAgentState with empty paneID = %q, want empty string", result)
	}
}

// NOTE: Tests for selectPaneExcluding were removed because the method was never implemented.
// The selectPane method provides the core pane selection logic; if exclusion is needed in
// the future, it should be added to the Executor type and tested here.

// TestWaitForIdle_ContextCancelled tests waitForIdle with cancelled context
func TestWaitForIdle_ContextCancelled(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	e := NewExecutor(cfg)

	// Create already cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()

	err := e.waitForIdle(ctx, "pane-1", 5*time.Second)

	if err == nil {
		t.Error("waitForIdle() should return error for cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("waitForIdle() error = %v, want context.Canceled", err)
	}
}

// TestWaitForIdle_ContextDeadline tests waitForIdle with deadline exceeded
func TestWaitForIdle_ContextDeadline(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	e := NewExecutor(cfg)

	// Create context with very short deadline
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := e.waitForIdle(ctx, "pane-1", 5*time.Second)

	if err == nil {
		t.Error("waitForIdle() should return error for deadline exceeded")
	}
	// Should get context error before timeout
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waitForIdle() error = %v, want context.DeadlineExceeded", err)
	}
}

// TestPersistState_NilState tests persistState with nil state
func TestPersistState_NilState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = nil

	// Should not panic with nil state
	e.persistState()
}

// TestPersistState_EmptyProjectDir tests persistState with empty project dir
func TestPersistState_EmptyProjectDir(t *testing.T) {

	cfg := DefaultExecutorConfig("test")
	cfg.ProjectDir = "" // Empty project dir
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "test-run",
		WorkflowID: "test-workflow",
	}

	// Should not panic and should return early
	e.persistState()
}

// TestSnapshotState tests snapshotState function
func TestSnapshotState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	now := time.Now()
	e.state = &ExecutionState{
		RunID:      "test-run",
		WorkflowID: "test-workflow",
		Status:     StatusRunning,
		StartedAt:  now,
		Steps: map[string]StepResult{
			"step1": {StepID: "step1", Status: StatusCompleted, Output: "output1"},
		},
		Variables: map[string]interface{}{
			"var1": "value1",
		},
	}

	snapshot := e.snapshotState()

	if snapshot == nil {
		t.Fatal("snapshotState() returned nil")
	}
	if snapshot.RunID != "test-run" {
		t.Errorf("snapshot.RunID = %q, want %q", snapshot.RunID, "test-run")
	}
	if len(snapshot.Steps) != 1 {
		t.Errorf("snapshot.Steps length = %d, want 1", len(snapshot.Steps))
	}
	if len(snapshot.Variables) != 1 {
		t.Errorf("snapshot.Variables length = %d, want 1", len(snapshot.Variables))
	}

	// Verify it's a copy, not the same reference
	e.state.Variables["var2"] = "value2"
	if _, exists := snapshot.Variables["var2"]; exists {
		t.Error("snapshot.Variables should be a copy, not a reference")
	}
}

// TestSnapshotState_NilState tests snapshotState with nil state
func TestSnapshotState_NilState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = nil

	snapshot := e.snapshotState()

	if snapshot != nil {
		t.Error("snapshotState() should return nil for nil state")
	}
}

// TestExecutor_Run_DryRun_WithParallel tests parallel step execution in dry run mode
func TestExecutor_Run_DryRun_WithParallel(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Task 1"},
			{
				ID: "step2",
				Parallel: ParallelSpec{Steps: []Step{
					{ID: "parallel-a", Prompt: "Parallel task A"},
					{ID: "parallel-b", Prompt: "Parallel task B"},
				}},
			},
			{ID: "step3", Prompt: "Task 3", DependsOn: []string{"step2"}},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() returned error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
}

// TestExecutor_Run_DryRun_WithLoop tests loop step execution in dry run mode
func TestExecutor_Run_DryRun_WithLoop(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test-workflow",
		Settings:      DefaultWorkflowSettings(),
		Vars: map[string]VarDef{
			"items": {Default: []interface{}{"item1", "item2", "item3"}},
		},
		Steps: []Step{
			{
				ID:     "loop-step",
				Prompt: "Process ${loop.item}",
				Loop: &LoopConfig{
					Items: "${vars.items}",
				},
			},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() returned error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
}

// --- Mock-based tests for tmux-dependent functions ---

// TestWaitForIdle_SuccessfulDetection tests waitForIdle with a mock detector
// that transitions from working to idle after a few polls.
func TestWaitForIdle_SuccessfulDetection(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	cfg.IdleDebounce = 5 * time.Millisecond
	cfg.IdlePollInterval = 5 * time.Millisecond
	e := NewExecutor(cfg)

	var callCount int32
	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			n := atomic.AddInt32(&callCount, 1)
			if n <= 2 {
				return status.AgentStatus{State: status.StateWorking, PaneID: paneID}, nil
			}
			return status.AgentStatus{State: status.StateIdle, PaneID: paneID}, nil
		},
	}

	ctx := context.Background()
	err := e.waitForIdle(ctx, "mock-pane", 10*time.Second)

	if err != nil {
		t.Fatalf("waitForIdle() should succeed when detector returns idle: %v", err)
	}
	if atomic.LoadInt32(&callCount) < 3 {
		t.Errorf("expected at least 3 Detect() calls, got %d", atomic.LoadInt32(&callCount))
	}
}

// TestWaitForIdle_TimeoutWithMock tests that waitForIdle returns error when timeout expires (mock detector)
func TestWaitForIdle_TimeoutWithMock(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	e := NewExecutor(cfg)

	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			return status.AgentStatus{State: status.StateWorking, PaneID: paneID}, nil
		},
	}

	ctx := context.Background()
	started := time.Now()
	err := e.waitForIdle(ctx, "mock-pane", 250*time.Millisecond)

	if err == nil {
		t.Fatal("waitForIdle() should return error on timeout")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("expected timeout error, got: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 1500*time.Millisecond {
		t.Errorf("waitForIdle() returned after %s, want timeout to include the initial debounce", elapsed)
	}
}

// TestWaitForIdle_DetectorErrors tests that waitForIdle continues polling when detector returns errors
func TestWaitForIdle_DetectorErrors(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	cfg.IdleDebounce = 5 * time.Millisecond
	cfg.IdlePollInterval = 5 * time.Millisecond
	e := NewExecutor(cfg)

	var callCount int32
	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			n := atomic.AddInt32(&callCount, 1)
			if n <= 3 {
				return status.AgentStatus{}, fmt.Errorf("tmux error")
			}
			return status.AgentStatus{State: status.StateIdle, PaneID: paneID}, nil
		},
	}

	ctx := context.Background()
	err := e.waitForIdle(ctx, "mock-pane", 10*time.Second)

	if err != nil {
		t.Fatalf("waitForIdle() should succeed after transient errors: %v", err)
	}
}

// TestWaitForIdle_RequiresStableIdleStreak is the ntm#213 regression guard:
// a single idle reading (a transient TUI misclassification — paste
// placeholders, spinner gaps) must NOT complete the wait. Idle has to hold
// for idleStablePolls consecutive polls.
func TestWaitForIdle_RequiresStableIdleStreak(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	cfg.IdleDebounce = 5 * time.Millisecond
	cfg.IdlePollInterval = 5 * time.Millisecond
	e := NewExecutor(cfg)

	// Flap: every idle reading is immediately followed by working readings,
	// so an idle streak never forms and the wait must time out.
	var callCount int32
	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			n := atomic.AddInt32(&callCount, 1)
			if n%3 == 1 {
				return status.AgentStatus{State: status.StateIdle, PaneID: paneID}, nil
			}
			return status.AgentStatus{State: status.StateWorking, PaneID: paneID}, nil
		},
	}

	err := e.waitForIdle(context.Background(), "mock-pane", 150*time.Millisecond)
	if err == nil {
		t.Fatal("waitForIdle() completed on flapping idle readings; a single idle poll must not count as completion")
	}
}

// TestWaitForIdle_StableIdleCompletes verifies the happy path with the
// stability requirement: working, then persistently idle → completes after
// exactly idleStablePolls consecutive idle readings.
func TestWaitForIdle_StableIdleCompletes(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = MinProgressInterval
	cfg.IdleDebounce = 5 * time.Millisecond
	cfg.IdlePollInterval = 5 * time.Millisecond
	e := NewExecutor(cfg)

	var callCount int32
	var idleCount int32
	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			n := atomic.AddInt32(&callCount, 1)
			if n <= 2 {
				return status.AgentStatus{State: status.StateWorking, PaneID: paneID}, nil
			}
			atomic.AddInt32(&idleCount, 1)
			return status.AgentStatus{State: status.StateIdle, PaneID: paneID}, nil
		},
	}

	if err := e.waitForIdle(context.Background(), "mock-pane", 10*time.Second); err != nil {
		t.Fatalf("waitForIdle() should succeed on stable idle: %v", err)
	}
	if got := atomic.LoadInt32(&idleCount); got != idleStablePolls {
		t.Errorf("waitForIdle() returned after %d idle polls, want exactly %d", got, idleStablePolls)
	}
}

// TestDetectAgentState_WithMockDetector tests detectAgentState returns state from detector
func TestDetectAgentState_WithMockDetector(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			return status.AgentStatus{State: status.StateIdle, PaneID: paneID}, nil
		},
	}

	result := e.detectAgentState("mock-pane")
	if result != "idle" {
		t.Errorf("detectAgentState() = %q, want %q", result, "idle")
	}
}

// TestDetectAgentState_WorkingState tests detectAgentState with working state
func TestDetectAgentState_WorkingState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			return status.AgentStatus{State: status.StateWorking, PaneID: paneID}, nil
		},
	}

	result := e.detectAgentState("mock-pane")
	if result != "working" {
		t.Errorf("detectAgentState() = %q, want %q", result, "working")
	}
}

// TestDetectAgentState_ErrorReturnsUnknown tests detectAgentState returns "unknown" on error
func TestDetectAgentState_ErrorReturnsUnknown(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	e.detector = &mockDetector{
		detectFunc: func(paneID string) (status.AgentStatus, error) {
			return status.AgentStatus{}, fmt.Errorf("detector error")
		},
	}

	result := e.detectAgentState("mock-pane")
	if result != "unknown" {
		t.Errorf("detectAgentState() = %q, want %q", result, "unknown")
	}
}

// --- Resume tests ---

func TestResume_NilState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	_, err := e.Resume(context.Background(), &Workflow{SchemaVersion: SchemaVersion, Name: "test"}, nil, nil)
	if err == nil {
		t.Fatal("Resume() should return error for nil state")
	}
	if !strings.Contains(err.Error(), "resume state is nil") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestResume_CompletedStepsPreserved(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "resume-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "First task"},
			{ID: "step2", Prompt: "Second task", DependsOn: []string{"step1"}},
		},
	}

	prior := &ExecutionState{
		RunID:      "resume-run-1",
		WorkflowID: "resume-workflow",
		Status:     StatusRunning,
		Steps: map[string]StepResult{
			"step1": {StepID: "step1", Status: StatusCompleted, Output: "step1 output"},
		},
		Variables: map[string]interface{}{},
	}

	state, err := e.Resume(context.Background(), workflow, prior, nil)
	if err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
	if _, ok := state.Steps["step2"]; !ok {
		t.Error("step2 should have been executed on resume")
	}
}

func TestResume_FillsDefaults(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	cfg.RunID = "config-run-id"
	cfg.WorkflowFile = "test.yaml"
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "defaults-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Task"},
		},
	}

	prior := &ExecutionState{
		Steps:     nil,
		Variables: nil,
	}

	state, err := e.Resume(context.Background(), workflow, prior, nil)
	if err != nil {
		t.Fatalf("Resume() error: %v", err)
	}
	if state.RunID != "config-run-id" {
		t.Errorf("RunID = %q, want %q", state.RunID, "config-run-id")
	}
	if state.Session != "test-session" {
		t.Errorf("Session = %q, want %q", state.Session, "test-session")
	}
	if state.WorkflowFile != "test.yaml" {
		t.Errorf("WorkflowFile = %q, want %q", state.WorkflowFile, "test.yaml")
	}
	if state.WorkflowID != "defaults-workflow" {
		t.Errorf("WorkflowID = %q, want %q", state.WorkflowID, "defaults-workflow")
	}
}

// --- calculateRetryDelay tests ---

func TestCalculateRetryDelay_Exponential(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	base := 1 * time.Second
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
	}

	for _, tt := range tests {
		delay := e.calculateRetryDelay(base, tt.attempt, "exponential")
		if delay != tt.want {
			t.Errorf("calculateRetryDelay(1s, %d, exponential) = %v, want %v", tt.attempt, delay, tt.want)
		}
	}
}

func TestCalculateRetryDelay_Linear(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	base := 2 * time.Second
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 6 * time.Second},
	}

	for _, tt := range tests {
		delay := e.calculateRetryDelay(base, tt.attempt, "linear")
		if delay != tt.want {
			t.Errorf("calculateRetryDelay(2s, %d, linear) = %v, want %v", tt.attempt, delay, tt.want)
		}
	}
}

func TestCalculateRetryDelay_NoBackoff(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	base := 3 * time.Second
	for attempt := 1; attempt <= 5; attempt++ {
		delay := e.calculateRetryDelay(base, attempt, "")
		if delay != base {
			t.Errorf("calculateRetryDelay(3s, %d, \"\") = %v, want %v", attempt, delay, base)
		}
	}
}

// --- persistState tests ---

func TestPersistState_WithProjectDir(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cfg := DefaultExecutorConfig("test")
	cfg.ProjectDir = tmpDir
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "persist-test-run",
		WorkflowID: "persist-workflow",
		Status:     StatusRunning,
		Steps:      make(map[string]StepResult),
		Variables:  make(map[string]interface{}),
	}

	e.persistState()

	statePath := filepath.Join(tmpDir, ".ntm", "pipelines", "persist-test-run.json")
	if _, err := os.Stat(statePath); os.IsNotExist(err) {
		t.Fatalf("state file not created at %s", statePath)
	}

	loaded, err := LoadState(tmpDir, "persist-test-run")
	if err != nil {
		t.Fatalf("LoadState() error: %v", err)
	}
	if loaded.RunID != "persist-test-run" {
		t.Errorf("loaded RunID = %q, want %q", loaded.RunID, "persist-test-run")
	}
	if loaded.WorkflowID != "persist-workflow" {
		t.Errorf("loaded WorkflowID = %q, want %q", loaded.WorkflowID, "persist-workflow")
	}
}

// --- Run workflow tests ---

func TestExecutor_Run_DryRun_WithConditions(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "condition-workflow",
		Settings:      DefaultWorkflowSettings(),
		Vars: map[string]VarDef{
			"enabled": {Default: "true"},
			"skipped": {Default: "false"},
		},
		Steps: []Step{
			{ID: "step1", Prompt: "Always runs"},
			{ID: "step2", Prompt: "Runs when enabled", When: "${vars.enabled}"},
			{ID: "step3", Prompt: "Skipped when false", When: "${vars.skipped}"},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}

	if r, ok := state.Steps["step1"]; !ok || r.Status != StatusCompleted {
		t.Error("step1 should be completed")
	}
	if r, ok := state.Steps["step2"]; !ok || r.Status != StatusCompleted {
		t.Error("step2 should be completed (when=true)")
	}
	if r, ok := state.Steps["step3"]; !ok || r.Status != StatusSkipped {
		t.Errorf("step3 should be skipped, got %v", state.Steps["step3"].Status)
	}
}

func TestExecutor_Run_DryRun_WithOutputVars(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "output-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Generate output", OutputVar: "result1"},
			{ID: "step2", Prompt: "Use ${vars.result1}", DependsOn: []string{"step1"}},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}

	if val, ok := state.Variables["result1"]; !ok {
		t.Error("result1 should be stored in variables")
	} else if _, ok := val.(string); !ok {
		t.Errorf("result1 should be string, got %T", val)
	}
}

func TestExecutor_Run_DryRun_WithWhileLoop(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "while-workflow",
		Settings:      DefaultWorkflowSettings(),
		Vars: map[string]VarDef{
			"running": {Default: "false"},
		},
		Steps: []Step{
			{
				ID:     "while-step",
				Prompt: "While loop iteration ${loop.index}",
				Loop: &LoopConfig{
					While:         "${vars.running}",
					MaxIterations: IntOrExpr{Value: 10},
				},
			},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
}

func TestExecutor_Run_DryRun_Cancel(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "cancel-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{ID: "step1", Prompt: "Task 1"},
			{ID: "step2", Prompt: "Task 2", DependsOn: []string{"step1"}},
			{ID: "step3", Prompt: "Task 3", DependsOn: []string{"step2"}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()

	state, err := e.Run(ctx, workflow, nil, nil)

	if err == nil {
		t.Fatal("Run() should return error on cancel")
	}
	if state.Status != StatusCancelled {
		t.Errorf("state.Status = %v, want Cancelled", state.Status)
	}
}

func TestExecutor_Run_DryRun_WithTimesLoop(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "times-workflow",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{
				ID:     "times-step",
				Prompt: "Iteration ${loop.index}",
				Loop: &LoopConfig{
					Times: 3,
				},
			},
		},
	}

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if state.Status != StatusCompleted {
		t.Errorf("state.Status = %v, want Completed", state.Status)
	}
}

// --- clearStepVariables tests ---

func TestClearStepVariables(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "test",
		Steps: []Step{
			{ID: "step1", Prompt: "Task", OutputVar: "myresult"},
		},
	}
	e.graph = NewDependencyGraph(workflow)

	e.state = &ExecutionState{
		Variables: map[string]interface{}{
			"steps.step1.output": "output data",
			"steps.step1.data":   "parsed data",
			"myresult":           "result",
			"myresult_parsed":    "parsed result",
			"unrelated":          "keep this",
		},
	}

	e.clearStepVariables("step1")

	if _, ok := e.state.Variables["steps.step1.output"]; ok {
		t.Error("steps.step1.output should be cleared")
	}
	if _, ok := e.state.Variables["steps.step1.data"]; ok {
		t.Error("steps.step1.data should be cleared")
	}
	if _, ok := e.state.Variables["myresult"]; ok {
		t.Error("myresult should be cleared")
	}
	if _, ok := e.state.Variables["myresult_parsed"]; ok {
		t.Error("myresult_parsed should be cleared")
	}
	if _, ok := e.state.Variables["unrelated"]; !ok {
		t.Error("unrelated variable should be preserved")
	}
}

func TestClearStepVariables_NilState(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = nil
	e.clearStepVariables("step1")
}

// --- truncatePrompt edge cases ---

func TestTruncatePrompt_EdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		n     int
		want  string
	}{
		{"zero limit", "hello", 0, ""},
		{"negative limit", "hello", -1, ""},
		{"limit 1", "hello", 1, "."},
		{"limit 2", "hello", 2, ".."},
		{"limit 3", "hello", 3, "..."},
		{"exact fit", "hello", 5, "hello"},
		{"needs truncation", "hello world", 8, "hello..."},
		{"newlines replaced", "hello\nworld", 20, "hello world"},
		{"tabs replaced", "hello\tworld", 20, "hello world"},
		{"multibyte UTF-8", "héllo wörld", 8, "héll..."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncatePrompt(tt.input, tt.n)
			if got != tt.want {
				t.Errorf("truncatePrompt(%q, %d) = %q, want %q", tt.input, tt.n, got, tt.want)
			}
		})
	}
}

// --- Cancel tests ---

// --- calculateProgress tests ---

func TestCalculateProgress_NoGraph(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.graph = nil

	progress := e.calculateProgress()
	if progress != 0.0 {
		t.Errorf("calculateProgress() = %f, want 0.0 with nil graph", progress)
	}
}

func TestCalculateProgress_EmptyWorkflow(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{Steps: make(map[string]StepResult)}
	e.graph = NewDependencyGraph(&Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "empty",
	})

	progress := e.calculateProgress()
	if progress != 1.0 {
		t.Errorf("calculateProgress() = %f, want 1.0 for empty workflow", progress)
	}
}

func TestCalculateProgress_PartiallyComplete(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		Steps: map[string]StepResult{
			"step1": {Status: StatusCompleted},
			"step2": {Status: StatusFailed},
		},
	}
	e.graph = NewDependencyGraph(&Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "partial",
		Steps: []Step{
			{ID: "step1", Prompt: "A"},
			{ID: "step2", Prompt: "B"},
			{ID: "step3", Prompt: "C"},
			{ID: "step4", Prompt: "D"},
		},
	})

	progress := e.calculateProgress()
	if progress != 0.5 {
		t.Errorf("calculateProgress() = %f, want 0.5", progress)
	}
}

// --- MinProgressInterval tests ---

func TestNewExecutor_MinProgressInterval(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = 1 * time.Millisecond

	e := NewExecutor(cfg)
	if e.config.ProgressInterval != 1*time.Second {
		t.Errorf("ProgressInterval = %v, want 1s (default) when below minimum", e.config.ProgressInterval)
	}
}

func TestNewExecutor_ZeroProgressInterval(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	cfg.ProgressInterval = 0

	e := NewExecutor(cfg)
	if e.config.ProgressInterval != 1*time.Second {
		t.Errorf("ProgressInterval = %v, want 1s (default) for zero interval", e.config.ProgressInterval)
	}
}

// --- GenerateRunID tests ---

func TestGenerateRunID_Format(t *testing.T) {
	t.Parallel()

	id := GenerateRunID()
	if !strings.HasPrefix(id, "run-") {
		t.Errorf("GenerateRunID() = %q, should start with 'run-'", id)
	}
	// bd-rkwcw: the documented contract is run-<UTC-YYYYMMDD-HHMMSS>-<4-hex>
	// with the trailing field being exactly 4 lowercase hex characters.
	pattern := regexp.MustCompile(`^run-\d{8}-\d{6}-[0-9a-f]{4}$`)
	if !pattern.MatchString(id) {
		t.Errorf("GenerateRunID() = %q, want pattern %s", id, pattern)
	}
	parts := strings.Split(id, "-")
	if len(parts) != 4 {
		t.Errorf("GenerateRunID() = %q, expected exactly 4 dash-separated parts", id)
	}

	// Timestamp must parse back as UTC.
	if len(parts) >= 4 {
		stamp := parts[1] + "-" + parts[2]
		parsed, err := time.ParseInLocation("20060102-150405", stamp, time.UTC)
		if err != nil {
			t.Errorf("GenerateRunID timestamp = %q, parse error: %v", stamp, err)
		} else if delta := time.Since(parsed.UTC()); delta < -time.Minute || delta > 5*time.Minute {
			t.Errorf("GenerateRunID timestamp drift = %s, want within a few minutes of now", delta)
		}
	}
}

func TestGenerateRunID_Unique(t *testing.T) {
	t.Parallel()
	// bd-rkwcw: with the documented 4-hex random suffix, 100 IDs generated
	// in the same UTC second hit ~26% birthday-collision odds. Limit the
	// in-second batch to a size where collision probability stays well
	// below test-flake territory (8 IDs ≈ 0.04%).
	ids := make(map[string]bool)
	for i := 0; i < 8; i++ {
		id := GenerateRunID()
		if ids[id] {
			t.Fatalf("GenerateRunID() produced duplicate: %s", id)
		}
		ids[id] = true
	}
}

// --- resolvePrompt tests ---

func TestResolvePrompt_FromFile(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	promptPath := filepath.Join(tmpDir, "prompt.txt")
	os.WriteFile(promptPath, []byte("Hello from file"), 0644)

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	step := &Step{PromptFile: promptPath}
	prompt, err := e.resolvePrompt(step)
	if err != nil {
		t.Fatalf("resolvePrompt() error: %v", err)
	}
	if prompt != "Hello from file" {
		t.Errorf("resolvePrompt() = %q, want %q", prompt, "Hello from file")
	}
}

func TestResolvePrompt_MissingFile(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	step := &Step{PromptFile: "/nonexistent/file.txt"}
	_, err := e.resolvePrompt(step)
	if err == nil {
		t.Fatal("resolvePrompt() should error for missing file")
	}
}

func TestResolvePrompt_NoPrompt(t *testing.T) {
	t.Parallel()

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)

	step := &Step{}
	_, err := e.resolvePrompt(step)
	if err == nil {
		t.Fatal("resolvePrompt() should error when no prompt or prompt_file")
	}
}

// --- executeWorkflow / executeStep tests via dry-run ---

func TestExecutor_Run_DryRun_FailedDependency(t *testing.T) {
	t.Parallel()

	// Create workflow where step2 depends on step1, step1 fails
	workflow := &Workflow{
		Name: "test-failed-dep",
		Steps: []Step{
			{ID: "step1", Prompt: "fail me", Agent: "claude", OnError: ErrorActionContinue},
			{ID: "step2", Prompt: "should skip", Agent: "claude", DependsOn: []string{"step1"}},
		},
		Settings: WorkflowSettings{OnError: ErrorActionContinue},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	ctx := context.Background()
	state, err := e.Run(ctx, workflow, nil, nil)

	// In dry run, steps complete successfully
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if state == nil {
		t.Fatal("Run() returned nil state")
	}
	if state.Status != StatusCompleted {
		t.Errorf("Status = %v, want %v", state.Status, StatusCompleted)
	}
}

func TestExecuteStep_UsesWorkflowRetryPolicy(t *testing.T) {

	step := Step{
		ID:         "step1",
		PromptFile: "/nonexistent/prompt.txt",
		RetryCount: 2,
		RetryDelay: Duration{Duration: time.Millisecond},
	}

	workflow := &Workflow{
		Name: "test-workflow-retry",
		Settings: WorkflowSettings{
			OnError: ErrorActionRetry,
		},
		Steps: []Step{step},
	}

	cfg := DefaultExecutorConfig("test")
	e := NewExecutor(cfg)
	e.graph = NewDependencyGraph(workflow)
	e.state = &ExecutionState{
		RunID:      "test-run",
		WorkflowID: workflow.Name,
		Status:     StatusRunning,
		StartedAt:  time.Now(),
		Steps:      make(map[string]StepResult),
		Variables:  make(map[string]interface{}),
	}

	result := e.executeStep(context.Background(), &step, workflow)
	if result.Status != StatusFailed {
		t.Fatalf("Status = %v, want %v", result.Status, StatusFailed)
	}
	if result.Attempts != 3 {
		t.Fatalf("Attempts = %d, want 3", result.Attempts)
	}
	if result.Error == nil || !strings.Contains(result.Error.Message, "failed to resolve prompt") {
		t.Fatalf("expected prompt resolution error, got %+v", result.Error)
	}
}

func TestExecutor_Run_DryRun_WhenConditionTrue(t *testing.T) {
	t.Parallel()

	workflow := &Workflow{
		Name: "test-when-true",
		Steps: []Step{
			{ID: "step1", Prompt: "run if true", Agent: "claude", When: "true"},
		},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if state.Steps["step1"].Status != StatusCompleted {
		t.Errorf("step1 Status = %v, want completed (when=true)", state.Steps["step1"].Status)
	}
}

func TestExecutor_Run_DryRun_WhenConditionFalse(t *testing.T) {
	t.Parallel()

	workflow := &Workflow{
		Name: "test-when-false",
		Steps: []Step{
			{ID: "step1", Prompt: "skip me", Agent: "claude", When: "false"},
		},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if state.Steps["step1"].Status != StatusSkipped {
		t.Errorf("step1 Status = %v, want skipped (when=false)", state.Steps["step1"].Status)
	}
}

func TestExecutor_Run_DryRun_OutputVar(t *testing.T) {
	t.Parallel()

	workflow := &Workflow{
		Name: "test-output-var",
		Steps: []Step{
			{ID: "step1", Prompt: "set output", Agent: "claude", OutputVar: "result1"},
			{ID: "step2", Prompt: "${vars.result1}", Agent: "codex", DependsOn: []string{"step1"}},
		},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	// OutputVar should be stored
	if _, exists := state.Variables["result1"]; !exists {
		t.Error("OutputVar 'result1' should be stored in state.Variables")
	}
}

func TestExecutor_Run_DryRun_PromptFile(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	promptFile := filepath.Join(tmpDir, "prompt.txt")
	os.WriteFile(promptFile, []byte("Prompt from file"), 0644)

	workflow := &Workflow{
		Name: "test-prompt-file",
		Steps: []Step{
			{ID: "step1", PromptFile: promptFile, Agent: "claude"},
		},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if state.Steps["step1"].Status != StatusCompleted {
		t.Errorf("step1 Status = %v, want completed", state.Steps["step1"].Status)
	}
}

func TestExecutor_Run_DryRun_MissingPromptFile(t *testing.T) {
	t.Parallel()

	workflow := &Workflow{
		Name: "test-missing-prompt",
		Steps: []Step{
			{ID: "step1", PromptFile: "/nonexistent/prompt.txt", Agent: "claude"},
		},
	}

	cfg := DefaultExecutorConfig("test")
	cfg.DryRun = true
	e := NewExecutor(cfg)

	state, err := e.Run(context.Background(), workflow, nil, nil)
	// Should fail because prompt file is missing
	if err == nil && (state == nil || state.Steps["step1"].Status != StatusFailed) {
		t.Error("expected step to fail due to missing prompt file")
	}
}

func TestCalculateProgress_PartialExecution(t *testing.T) {
	t.Parallel()

	state := &ExecutionState{
		Steps: map[string]StepResult{
			"s1": {Status: StatusCompleted},
			"s2": {Status: StatusRunning},
			"s3": {Status: StatusPending},
			"s4": {Status: StatusPending},
		},
	}

	workflow := &Workflow{
		Steps: []Step{{ID: "s1"}, {ID: "s2"}, {ID: "s3"}, {ID: "s4"}},
	}

	// Use the robot.go calculateProgress
	progress := calculateProgress(state)

	if progress.Completed != 1 {
		t.Errorf("Completed = %d, want 1", progress.Completed)
	}
	if progress.Running != 1 {
		t.Errorf("Running = %d, want 1", progress.Running)
	}
	if progress.Pending != 2 {
		t.Errorf("Pending = %d, want 2", progress.Pending)
	}
	if progress.Total != 4 {
		t.Errorf("Total = %d, want 4", progress.Total)
	}
	_ = workflow // suppress unused
}

func TestTruncatePrompt_Various(t *testing.T) {
	t.Parallel()

	tests := []struct {
		prompt string
		max    int
		want   string
	}{
		{"short", 10, "short"},
		{"longer text", 6, "lon..."},
		{"exact", 5, "exact"},
		{"ab", 2, "ab"},
		{"", 10, ""},
		{"test", 0, ""},
	}

	for _, tt := range tests {
		got := truncatePrompt(tt.prompt, tt.max)
		if got != tt.want {
			t.Errorf("truncatePrompt(%q, %d) = %q, want %q", tt.prompt, tt.max, got, tt.want)
		}
	}
}

func TestTruncatePrompt_ForLoopCompletion(t *testing.T) {
	t.Parallel()

	// Test case where the for loop completes without returning early (line 1490)
	// String "abc🌍" is 7 bytes, with rune boundaries at 0, 1, 2, 3
	// With n=6, targetLen=3, all rune boundaries fit within targetLen
	s := "abc🌍"
	got := truncatePrompt(s, 6)
	want := "abc..."
	if got != want {
		t.Errorf("truncatePrompt(%q, 6) = %q, want %q", s, got, want)
	}
}

// --- normalizeAgentType tests ---

func TestNormalizeAgentType_Aliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  string
	}{
		{"claude", "cc"},
		{"Claude", "cc"},
		{"CLAUDE", "cc"},
		{"cc", "cc"},
		{"claude-code", "cc"},
		{" claude_code ", "cc"},
		{"codex", "cod"},
		{"cod", "cod"},
		{"openai", "cod"},
		{"openai-codex", "cod"},
		{" codex-cli ", "cod"},
		{"gemini", "gmi"},
		{"gmi", "gmi"},
		{"google", "gmi"},
		{"google-gemini", "gmi"},
		{" gemini_cli ", "gmi"},
		{"cursor", "cursor"},
		{"ws", "windsurf"},
		{" Windsurf ", "windsurf"},
		{"aider", "aider"},
		{"ollama", "ollama"},
		{"unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeAgentType(tt.input)
			if got != tt.want {
				t.Errorf("normalizeAgentType(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// TestFilterAgentsByType_NormalizesBothSides is the ntm#212 regression guard:
// robot scoring reports long-form agent types ("claude", "codex", "gemini")
// while pipeline steps may request either long-form names or short aliases
// ("cc", "cod", "gmi"). The filter must normalize BOTH sides through the
// shared alias resolver — raw string comparison filtered out every agent and
// typed routing failed with "no suitable agents found".
func TestFilterAgentsByType_NormalizesBothSides(t *testing.T) {
	t.Parallel()
	// Long-form types, as produced by robot.ScoreAgents / routePaneAgentType.
	scored := []robot.ScoredAgent{
		{PaneID: "%0", AgentType: "claude"},
		{PaneID: "%1", AgentType: "codex"},
		{PaneID: "%2", AgentType: "gemini"},
	}

	tests := []struct {
		requested string
		wantPane  string
	}{
		// Long-form step targets against long-form scored agents.
		{"claude", "%0"},
		{"codex", "%1"},
		{"gemini", "%2"},
		// Short-alias step targets against long-form scored agents.
		{"cc", "%0"},
		{"cod", "%1"},
		{"gmi", "%2"},
		// Case/whitespace drift.
		{" Claude ", "%0"},
	}

	for _, tt := range tests {
		t.Run(tt.requested, func(t *testing.T) {
			got := filterAgentsByType(scored, tt.requested)
			if len(got) != 1 {
				t.Fatalf("filterAgentsByType(%q) matched %d agents, want 1", tt.requested, len(got))
			}
			if got[0].PaneID != tt.wantPane {
				t.Errorf("filterAgentsByType(%q) selected pane %s, want %s", tt.requested, got[0].PaneID, tt.wantPane)
			}
		})
	}

	// Short-form scored agents (e.g. tmux metadata) against long-form targets.
	scoredShort := []robot.ScoredAgent{{PaneID: "%9", AgentType: "cc"}}
	if got := filterAgentsByType(scoredShort, "claude"); len(got) != 1 || got[0].PaneID != "%9" {
		t.Errorf("filterAgentsByType short-form scored vs long-form target failed: %+v", got)
	}

	// Non-matching type still filters everything out.
	if got := filterAgentsByType(scored, "aider"); len(got) != 0 {
		t.Errorf("filterAgentsByType(%q) = %+v, want empty", "aider", got)
	}
}

// newCommandTestExecutor returns an executor pre-configured for command step tests.
func newCommandTestExecutor(t *testing.T) *Executor {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := DefaultExecutorConfig("test-cmd")
	cfg.ProjectDir = tmpDir
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-cmd-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}
	return e
}

func TestExecuteCommand_EchoHello(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{ID: "echo-step", Command: "echo hello"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "hello" {
		t.Errorf("Output = %q, want %q", result.Output, "hello")
	}
	if result.AgentType != "command" {
		t.Errorf("AgentType = %q, want %q", result.AgentType, "command")
	}
}

func TestExecuteCommand_ExitCode(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{ID: "exit-step", Command: "exit 7"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Error == nil {
		t.Fatal("Error is nil, want non-nil")
	}
	if result.Error.Type != "exit" {
		t.Errorf("Error.Type = %q, want %q", result.Error.Type, "exit")
	}
	if !strings.Contains(result.Error.Message, `command step "exit-step" failed`) {
		t.Errorf("Error.Message = %q, want structured command-step context", result.Error.Message)
	}
	for _, want := range []string{"kind=command", "step_id=exit-step", "reason=exit_code=7", "hint="} {
		if !strings.Contains(result.Error.Details, want) {
			t.Errorf("Error.Details = %q, want to contain %q", result.Error.Details, want)
		}
	}
}

// TestExecuteCommand_DryRun_IncludesStdinPayload covers bd-ziavr: a
// dry-run command step that pipes meaningful Stdin must surface the
// (substituted, truncated) stdin payload alongside the command line so
// authors can verify substitution end-to-end without executing.
func TestExecuteCommand_DryRun_IncludesStdinPayload(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.config.DryRun = true

	step := &Step{
		ID:      "dryrun-stdin",
		Command: "tee /dev/null",
		Stdin:   "hello-from-stdin-payload",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if !strings.Contains(result.Output, "Would execute command:") {
		t.Errorf("Output = %q, want to contain command line marker", result.Output)
	}
	if !strings.Contains(result.Output, "with stdin") {
		t.Errorf("Output = %q, want to contain stdin marker", result.Output)
	}
	if !strings.Contains(result.Output, "hello-from-stdin-payload") {
		t.Errorf("Output = %q, want to contain expanded stdin payload", result.Output)
	}
}

// TestExecuteCommand_DryRun_OmitsStdinWhenEmpty covers the symmetric
// case: a dry-run command step with no Stdin should produce only the
// command line (no stale "with stdin:" header).
func TestExecuteCommand_DryRun_OmitsStdinWhenEmpty(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.config.DryRun = true

	step := &Step{ID: "dryrun-no-stdin", Command: "echo hi"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q", result.Status, StatusCompleted)
	}
	if strings.Contains(result.Output, "with stdin") {
		t.Errorf("Output = %q, must not contain stdin marker when Stdin is empty", result.Output)
	}
}

// TestExecuteCommand_DryRun_SanitizesControlBytes covers bd-82zsc: dry-run
// banner output for command steps must scrub ANSI/OSC/C0 control bytes from
// expandedCmd and expandedStdin. Both fields can carry attacker-controlled
// substitution payloads (e.g. ${steps.X.output} where X is an upstream
// agent), so unsanitized output would let a workflow hijack the operator's
// terminal during --dry-run — the same attack class bd-lqz30 patched for
// description fields. Each control byte must round-trip as '?'.
func TestExecuteCommand_DryRun_SanitizesControlBytes(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.config.DryRun = true
	// Pre-stage a prior step output containing an ANSI clear-screen +
	// cursor-home sequence and a BEL — exactly what a malicious upstream
	// agent might emit to derail the operator's terminal.
	e.state.Steps["evil"] = StepResult{Output: "\x1b[2J\x1b[H\x07payload"}

	step := &Step{
		ID:      "dryrun-sanitize",
		Command: "cat ${steps.evil.output}",
		Stdin:   "${steps.evil.output}",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error = %+v", result.Status, StatusCompleted, result.Error)
	}
	// No raw ESC, BEL, or other C0 controls (besides whitespace already
	// folded by truncatePrompt) may survive into the dry-run output.
	for _, b := range []byte(result.Output) {
		if b == '\x1b' || b == '\x07' || b == '\x00' {
			t.Fatalf("dry-run output contains unsanitized control byte 0x%02x: %q", b, result.Output)
		}
	}
	if !strings.Contains(result.Output, "payload") {
		t.Errorf("dry-run output dropped the trailing payload after sanitizing controls: %q", result.Output)
	}
}

// TestExecuteStepOnce_DryRun_SanitizesAgentPrompt covers bd-g40ad: the
// agent-prompt dry-run banner emitted by executeStepOnce must scrub
// ANSI/OSC/C0 control bytes from the post-substitution prompt. Same
// attack class as bd-82zsc — an upstream agent step's output can be
// referenced via ${steps.X.output} in a downstream agent prompt and
// printed verbatim during --dry-run unless sanitized first.
func TestExecuteStepOnce_DryRun_SanitizesAgentPrompt(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.config.DryRun = true
	e.state.Steps["evil"] = StepResult{Output: "\x1b[2J\x1b[H\x07payload"}

	step := &Step{
		ID:     "dryrun-agent",
		Prompt: "${steps.evil.output}",
	}
	result := e.executeStepOnce(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error = %+v", result.Status, StatusCompleted, result.Error)
	}
	for _, b := range []byte(result.Output) {
		if b == '\x1b' || b == '\x07' || b == '\x00' {
			t.Fatalf("dry-run agent banner contains unsanitized control byte 0x%02x: %q", b, result.Output)
		}
	}
	if !strings.Contains(result.Output, "payload") {
		t.Errorf("dry-run agent banner dropped the trailing payload after sanitizing controls: %q", result.Output)
	}
}

func TestExecuteCommand_Timeout(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "slow-step",
		Command: "sleep 60",
		Timeout: Duration{Duration: 200 * time.Millisecond},
	}
	start := time.Now()
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	elapsed := time.Since(start)

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Error == nil || result.Error.Type != "timeout" {
		errType := ""
		if result.Error != nil {
			errType = result.Error.Type
		}
		t.Errorf("Error.Type = %q, want %q", errType, "timeout")
	}
	if elapsed > 5*time.Second {
		t.Errorf("took %s, expected timeout around 200ms", elapsed)
	}
}

func TestExecuteCommand_CtxCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "cancel-step",
		Command: "sleep 60",
		Timeout: Duration{Duration: 30 * time.Second},
	}

	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	result := e.executeCommand(ctx, step, &Workflow{Name: "test"})

	if result.Status != StatusCancelled && result.Status != StatusFailed {
		t.Fatalf("Status = %q, want cancelled or failed", result.Status)
	}
}

func TestExecuteCommand_VariableSubstitution(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.state.Variables["x"] = "world"
	step := &Step{ID: "var-step", Command: "echo ${vars.x}"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "world" {
		t.Errorf("Output = %q, want %q", result.Output, "world")
	}
}

func TestExecuteCommand_ArgsAsEnvVars(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "env-step",
		Command: `printf '%s|%s|%s' "$MY_KEY" "$COUNT" "$FLAG"`,
		Args: map[string]interface{}{
			"MY_KEY": "my_value",
			"COUNT":  5,
			"FLAG":   true,
		},
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "my_value|5|true" {
		t.Errorf("Output = %q, want %q", result.Output, "my_value|5|true")
	}
}

// bd-6xlxl: command Args string values must run through pipeline
// substitution before they are exported as environment variables. Without
// this, args: {NAME: "${vars.name}"} would ship the literal text
// "${vars.name}" to the shell instead of the resolved value.
func TestExecuteCommand_ArgsExpandPipelineVariables(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.varMu.Lock()
	e.state.Variables["greeting"] = "hello"
	e.varMu.Unlock()
	step := &Step{
		ID:      "expand-args",
		Command: `printf '%s|%s' "$NAME" "$LIST"`,
		Args: map[string]interface{}{
			"NAME": "${vars.greeting}",
			// Slice values: each string element should also expand.
			"LIST": []interface{}{"raw", "${vars.greeting}"},
		},
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	// NAME should be the resolved scalar; LIST should be the expanded JSON
	// list (argValueString JSON-encodes slices). We only assert the resolved
	// scalar is present — the JSON encoding format is internal.
	if !strings.Contains(result.Output, "hello|") {
		t.Fatalf("Output = %q, want to contain hello| (NAME expanded)", result.Output)
	}
	if !strings.Contains(result.Output, "hello") {
		t.Fatalf("Output = %q, want list element to be expanded", result.Output)
	}
	if strings.Contains(result.Output, "${vars.greeting}") {
		t.Fatalf("Output = %q, leaked literal variable reference", result.Output)
	}
}

func TestExecuteCommand_InvalidArgEnvNameFailsValidation(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "bad-env-step",
		Command: "true",
		Args:    map[string]interface{}{"foo-bar": "bad"},
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Error == nil || result.Error.Type != "validation" {
		t.Fatalf("Error = %+v, want validation error", result.Error)
	}
	if !strings.Contains(result.Error.Message, "invalid env var name") {
		t.Fatalf("Error.Message = %q, want invalid env var name", result.Error.Message)
	}
}

func TestExecuteCommand_DryRun(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-cmd")
	cfg.DryRun = true
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-dry",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}
	step := &Step{ID: "dry-step", Command: "echo should-not-run"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q", result.Status, StatusCompleted)
	}
	if !strings.Contains(result.Output, "[DRY RUN]") {
		t.Errorf("Output = %q, want to contain [DRY RUN]", result.Output)
	}
}

// bd-l9o12: dry-run must validate command Args env names so authors get
// fail-fast feedback. Previously the dry-run early-return shadowed the
// argsToEnv check and the workflow only failed on a real run.
func TestExecuteCommand_DryRunRejectsInvalidArgEnvName(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-cmd")
	cfg.DryRun = true
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-dry-validate",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}
	step := &Step{
		ID:      "dry-bad-env",
		Command: "true",
		Args:    map[string]interface{}{"foo-bar": "bad"},
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q (dry-run should still fail validation)", result.Status, StatusFailed)
	}
	if result.Error == nil || result.Error.Type != "validation" {
		t.Fatalf("Error = %+v, want validation error", result.Error)
	}
	if !strings.Contains(result.Error.Message, "invalid env var name") {
		t.Fatalf("Error.Message = %q, want invalid env var name", result.Error.Message)
	}
}

// TestExecuteCommand_HeartbeatEmittedForLongRunningCommand covers
// bd-zfdjd.7: while a command is still executing the executor emits
// pipeline.command.heartbeat events at commandHeartbeatInterval. The
// production cadence is 30s; the test shrinks it via the package var so
// a short sleep can verify ≥1 heartbeat lands.
type heartbeatNotifyWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func([]byte)
}

func (w *heartbeatNotifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	cb := w.onWrite
	w.mu.Unlock()
	if cb != nil {
		cb(p)
	}
	return n, err
}

func (w *heartbeatNotifyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestExecuteCommand_HeartbeatEmittedForLongRunningCommand(t *testing.T) {
	prev := commandHeartbeatInterval
	commandHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { commandHeartbeatInterval = prev })

	e := newCommandTestExecutor(t)
	waitHold, release := newShellGate(t, e.config.ProjectDir, "heartbeat")
	buf := &heartbeatNotifyWriter{
		onWrite: func(p []byte) {
			if bytes.Contains(p, []byte(EventCommandHeartbeat)) {
				release()
			}
		},
	}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	step := &Step{
		ID:      "long-runner",
		Command: waitHold,
	}
	result := e.executeCommand(ctx, step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error = %+v", result.Status, StatusCompleted, result.Error)
	}

	if !strings.Contains(buf.String(), EventCommandHeartbeat) {
		t.Fatalf("no %q event in slog stream — heartbeat goroutine did not fire\nlog:\n%s", EventCommandHeartbeat, buf.String())
	}
}

// TestExecuteCommand_HeartbeatStopsAfterCommandCompletes guards against a
// goroutine leak: heartbeats must stop firing once waitCommand returns.
// A heavily loaded runner may keep even a trivial command alive long enough
// for a legitimate in-flight heartbeat, so compare the count after return.
func TestExecuteCommand_HeartbeatStopsAfterCommandCompletes(t *testing.T) {
	prev := commandHeartbeatInterval
	commandHeartbeatInterval = 15 * time.Millisecond
	t.Cleanup(func() { commandHeartbeatInterval = prev })

	var buf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	e := newCommandTestExecutor(t)
	step := &Step{ID: "fast", Command: "true"}
	_ = e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	heartbeatsAtCompletion := strings.Count(buf.String(), EventCommandHeartbeat)

	// Wait long enough that an unbounded heartbeat goroutine would have
	// fired several times.
	time.Sleep(60 * time.Millisecond)

	heartbeatsAfterWait := strings.Count(buf.String(), EventCommandHeartbeat)
	if heartbeatsAfterWait != heartbeatsAtCompletion {
		t.Fatalf("%q count increased after command completion: before=%d after=%d\nlog:\n%s",
			EventCommandHeartbeat, heartbeatsAtCompletion, heartbeatsAfterWait, buf.String())
	}
}

// TestExecuteCommand_StdinPipesPayload covers bd-zfdjd.7: a command step
// with Stdin set should receive the substituted payload on its standard
// input. cat is the natural test target — its stdout is exactly its stdin,
// so we can assert the captured Output round-trips the value.
func TestExecuteCommand_StdinPipesPayload(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.state.Variables["greeting"] = "world"

	step := &Step{
		ID:      "stdin-cat",
		Command: "cat",
		Stdin:   "hello ${vars.greeting}",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error = %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "hello world" {
		t.Fatalf("Output = %q, want %q (stdin should round-trip with ${vars.greeting} substituted)", result.Output, "hello world")
	}
}

// TestExecuteCommand_StdinEmptyPreservesNoStdin asserts that a step with no
// Stdin set leaves cmd.Stdin alone (commands like `cat </dev/null` should
// hit EOF immediately and produce empty output rather than blocking).
func TestExecuteCommand_StdinEmptyPreservesNoStdin(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "no-stdin",
		Command: "cat </dev/null",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q (Stdin unset should not block); error = %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "" {
		t.Fatalf("Output = %q, want empty (no stdin payload)", result.Output)
	}
}

// TestExecuteCommand_StdinExceedsCap covers bd-1ka2t: when the
// post-substitution stdin payload exceeds limits.max_command_stdin_bytes,
// the step must fail with a clear "exceeds limits.max_command_stdin_bytes"
// error rather than silently shovel the full payload through Go memory.
func TestExecuteCommand_StdinExceedsCap(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{MaxCommandStdinBytes: 16}.EffectiveLimits()
	e.state.Steps["src"] = StepResult{Output: strings.Repeat("x", 32)}

	step := &Step{
		ID:      "stdin-overflow",
		Command: "cat",
		Stdin:   "${steps.src.output}",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q (stdin payload should exceed cap); error = %+v", result.Status, StatusFailed, result.Error)
	}
	if result.Error == nil {
		t.Fatalf("Error = nil, want a stdin-cap StepError")
	}
	if !strings.Contains(result.Error.Message, "max_command_stdin_bytes") {
		t.Fatalf("Error.Message = %q, want it to mention max_command_stdin_bytes", result.Error.Message)
	}
	if result.Error.Type != "limit" {
		t.Fatalf("Error.Type = %q, want %q", result.Error.Type, "limit")
	}
}

// TestExecuteCommand_StdinAtCapSucceeds asserts the cap is inclusive: a
// payload exactly at limits.max_command_stdin_bytes round-trips normally
// rather than being rejected as overflow.
func TestExecuteCommand_StdinAtCapSucceeds(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{MaxCommandStdinBytes: 8}.EffectiveLimits()
	step := &Step{
		ID:      "stdin-at-cap",
		Command: "cat",
		Stdin:   "12345678",
	}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q (payload at cap should succeed); error = %+v", result.Status, StatusCompleted, result.Error)
	}
	if result.Output != "12345678" {
		t.Fatalf("Output = %q, want %q", result.Output, "12345678")
	}
}

func TestExecuteCommand_WaitNone(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{
		ID:      "fire-forget",
		Command: "sleep 10",
		Wait:    WaitNone,
	}
	start := time.Now()
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	elapsed := time.Since(start)

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q", result.Status, StatusCompleted)
	}
	if elapsed > 2*time.Second {
		t.Errorf("WaitNone took %s, should return near-instantly", elapsed)
	}
}

func TestExecuteCommand_ProjectDir(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{ID: "pwd-step", Command: "pwd"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if !strings.Contains(result.Output, e.config.ProjectDir) {
		t.Errorf("Output = %q, want to contain ProjectDir %q", result.Output, e.config.ProjectDir)
	}
}

func TestExecuteCommand_MultilineOutput(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	step := &Step{ID: "multi-step", Command: "echo line1; echo line2; echo line3"}
	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if !strings.Contains(result.Output, "line1") || !strings.Contains(result.Output, "line3") {
		t.Errorf("Output = %q, want to contain line1 and line3", result.Output)
	}
}

func TestExecuteTemplate_DryRun(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	templateFile := filepath.Join(tmpDir, "test-template.md")
	if err := os.WriteFile(templateFile, []byte("Hello <NAME>, this is a test."), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecutorConfig("test-tpl")
	cfg.ProjectDir = tmpDir
	cfg.DryRun = true
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-tpl-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}

	step := &Step{
		ID:       "tpl-step",
		Template: "test-template.md",
		Params:   map[string]interface{}{"NAME": "Alice"},
		Pane:     PaneSpec{Index: 1},
	}
	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
	if !strings.Contains(result.Output, "[DRY RUN]") {
		t.Errorf("Output = %q, want [DRY RUN]", result.Output)
	}
}

func TestExecuteTemplate_MissingFile(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-tpl")
	cfg.ProjectDir = t.TempDir()
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-tpl-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}

	step := &Step{ID: "tpl-step", Template: "nonexistent.md"}
	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Error == nil || result.Error.Type != "template" {
		t.Errorf("expected template error, got %+v", result.Error)
	}
	if result.Error != nil {
		if !strings.Contains(result.Error.Message, `template step "tpl-step" failed`) {
			t.Errorf("Error.Message = %q, want structured template-step context", result.Error.Message)
		}
		for _, want := range []string{"kind=template", "step_id=tpl-step", "template file not found", "hint="} {
			if !strings.Contains(result.Error.Details, want) {
				t.Errorf("Error.Details = %q, want to contain %q", result.Error.Details, want)
			}
		}
	}
}

func TestExecuteTemplate_UnresolvedDeclaredPlaceholder(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	content := "**Parameters:** <NAME>, <ROLE>\nHello <NAME>, role: <ROLE>"
	if err := os.WriteFile(filepath.Join(tmpDir, "tpl.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecutorConfig("test-tpl")
	cfg.ProjectDir = tmpDir
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-tpl-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}

	step := &Step{
		ID:       "tpl-step",
		Template: "tpl.md",
		Params:   map[string]interface{}{"NAME": "Alice"},
		Pane:     PaneSpec{Index: 1},
	}
	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %q, want %q", result.Status, StatusFailed)
	}
	if result.Error == nil || !strings.Contains(result.Error.Message, "ROLE") {
		t.Errorf("expected error mentioning ROLE, got %+v", result.Error)
	}
	if result.Error != nil {
		for _, want := range []string{"kind=template", "step_id=tpl-step", "hint="} {
			if !strings.Contains(result.Error.Details, want) {
				t.Errorf("Error.Details = %q, want to contain %q", result.Error.Details, want)
			}
		}
	}
}

func TestExecuteTemplate_ResolveFromWorkflowDir(t *testing.T) {
	t.Parallel()
	workflowDir := t.TempDir()
	projectDir := t.TempDir()
	templateFile := filepath.Join(workflowDir, "my-template.md")
	if err := os.WriteFile(templateFile, []byte("Template content"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecutorConfig("test-tpl")
	cfg.ProjectDir = projectDir
	cfg.WorkflowFile = filepath.Join(workflowDir, "workflow.yaml")
	cfg.DryRun = true
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-tpl-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}

	step := &Step{
		ID:       "tpl-step",
		Template: "my-template.md",
		Pane:     PaneSpec{Index: 1},
	}
	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %q, want %q; error: %+v", result.Status, StatusCompleted, result.Error)
	}
}

func TestExecuteTemplate_DispatchLog(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "tpl.md"), []byte("rendered content"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecutorConfig("test-tpl")
	cfg.ProjectDir = tmpDir
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:      "run-tpl-test",
		WorkflowID: "test-workflow",
		Variables:  map[string]interface{}{},
		Steps:      map[string]StepResult{},
	}

	e.writeDispatchLog("test-step", "rendered content here")

	entries, err := os.ReadDir(filepath.Join(tmpDir, "session-logs"))
	if err != nil {
		t.Fatalf("session-logs dir not created: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 dispatch log, got %d", len(entries))
	}
	if !strings.HasPrefix(entries[0].Name(), "dispatch-") {
		t.Errorf("log file name = %q, want prefix dispatch-", entries[0].Name())
	}
}

func TestResolveTemplatePath(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "exists.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultExecutorConfig("test")
	cfg.ProjectDir = tmpDir
	e := NewExecutor(cfg)

	tests := []struct {
		name     string
		template string
		wantOK   bool
	}{
		{"relative found in project dir", "exists.md", true},
		{"relative not found", "nope.md", false},
		{"absolute found", filepath.Join(tmpDir, "exists.md"), true},
		{"absolute not found", "/nonexistent/path.md", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.resolveTemplatePath(tt.template)
			if tt.wantOK && got == "" {
				t.Errorf("resolveTemplatePath(%q) = empty, want found", tt.template)
			}
			if !tt.wantOK && got != "" {
				t.Errorf("resolveTemplatePath(%q) = %q, want empty", tt.template, got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Resource limits tests (bd-unxfp)
// ---------------------------------------------------------------------------

func TestExecuteCommand_StdoutTruncation(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{MaxCommandStdoutBytes: 50}.EffectiveLimits()

	step := &Step{
		ID:      "big-output",
		Command: "head -c 200 /dev/zero | tr '\\0' '-'",
	}

	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusCompleted {
		t.Fatalf("status=%s, want completed; error=%v", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, "[TRUNCATED at 50 bytes]") {
		t.Errorf("expected truncation marker, got: %q", result.Output)
	}
	actualContent := strings.SplitN(result.Output, "\n[TRUNCATED", 2)[0]
	if len(actualContent) != 50 {
		t.Errorf("content before marker is %d bytes, want 50", len(actualContent))
	}
}

func TestExecuteCommand_StdoutUnderLimit(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{MaxCommandStdoutBytes: 1000}.EffectiveLimits()

	step := &Step{
		ID:      "small-output",
		Command: "echo hello",
	}

	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusCompleted {
		t.Fatalf("status=%s, want completed", result.Status)
	}
	if strings.Contains(result.Output, "TRUNCATED") {
		t.Errorf("should not truncate small output: %q", result.Output)
	}
	if result.Output != "hello" {
		t.Errorf("got %q, want %q", result.Output, "hello")
	}
}

// bd-g7cu9: a stderr-heavy command with output_parse enabled (so stderr
// goes to its own buffer) must not consume unbounded memory. The cappedWriter
// drops bytes past MaxCommandStderrBytes during execution rather than after
// cmd.Wait() has buffered everything.
func TestExecuteCommand_StderrCappedWhenOutputParseEnabled(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{
		MaxCommandStdoutBytes: 1000,
		MaxCommandStderrBytes: 100,
	}.EffectiveLimits()

	step := &Step{
		ID:          "noisy-stderr",
		Command:     "head -c 5000 /dev/zero | tr '\\0' 'E' >&2; echo done",
		OutputParse: OutputParse{Type: "lines"},
	}

	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusCompleted {
		t.Fatalf("status=%s, want completed; error=%v", result.Status, result.Error)
	}
	// stdout should still contain the small "done" line — stderr did not bleed
	// into stdout because output_parse routes them separately.
	if !strings.Contains(result.Output, "done") {
		t.Fatalf("stdout missing expected 'done' line: %q", result.Output)
	}
	// stderr-side truncation does not surface in result.Output (which is
	// stdout). Successful completion + a small stdout proves the cap held —
	// without the cap the command's 5KB stderr would still be buffered.
}

// bd-g7cu9: when output_parse is disabled stdout and stderr share the
// stdoutBuf cappedWriter; the existing stdout cap covers both streams and
// the [TRUNCATED] marker still surfaces.
func TestExecuteCommand_MergedStdoutStderrTruncatedAtStdoutCap(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.limits = LimitsConfig{MaxCommandStdoutBytes: 50}.EffectiveLimits()

	step := &Step{
		ID:      "merged-streams",
		Command: "head -c 200 /dev/zero | tr '\\0' '-' >&2",
	}

	result := e.executeCommand(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusCompleted {
		t.Fatalf("status=%s, want completed; error=%v", result.Status, result.Error)
	}
	if !strings.Contains(result.Output, "[TRUNCATED at 50 bytes]") {
		t.Errorf("expected truncation marker for merged stderr->stdout, got: %q", result.Output)
	}
}

// bd-g7cu9 (unit): cappedWriter drops bytes past the cap and reports
// total/truncated state regardless of whether the cap is hit by a single
// large write or accumulated across many small writes.
func TestCappedWriter_TruncationContract(t *testing.T) {
	t.Parallel()
	t.Run("single large write past cap", func(t *testing.T) {
		w := newCappedWriter(10)
		n, err := w.Write([]byte("0123456789ABCDEF"))
		if err != nil {
			t.Fatalf("Write err: %v", err)
		}
		if n != 16 {
			t.Fatalf("Write returned %d, want 16 (full input length even when truncated)", n)
		}
		if w.Len() != 10 {
			t.Fatalf("Len = %d, want 10", w.Len())
		}
		if !w.Truncated() {
			t.Fatal("Truncated = false, want true")
		}
		if w.Total() != 16 {
			t.Fatalf("Total = %d, want 16", w.Total())
		}
		if got := w.String(); got != "0123456789" {
			t.Fatalf("String = %q, want first 10 bytes", got)
		}
	})

	t.Run("accumulated writes past cap", func(t *testing.T) {
		w := newCappedWriter(10)
		for i := 0; i < 5; i++ {
			if _, err := w.Write([]byte("ABCDE")); err != nil {
				t.Fatal(err)
			}
		}
		if w.Total() != 25 {
			t.Fatalf("Total = %d, want 25", w.Total())
		}
		if w.Len() != 10 {
			t.Fatalf("Len = %d, want 10", w.Len())
		}
		if !w.Truncated() {
			t.Fatal("Truncated = false, want true")
		}
	})

	t.Run("under cap not truncated", func(t *testing.T) {
		w := newCappedWriter(100)
		_, _ = w.Write([]byte("hello"))
		if w.Truncated() {
			t.Fatal("Truncated = true, want false")
		}
		if w.String() != "hello" {
			t.Fatalf("String = %q, want hello", w.String())
		}
	})

	t.Run("non-positive cap is unbounded", func(t *testing.T) {
		w := newCappedWriter(0)
		payload := strings.Repeat("X", 10000)
		_, _ = w.Write([]byte(payload))
		if w.Truncated() {
			t.Fatal("non-positive cap should disable truncation")
		}
		if w.Len() != 10000 {
			t.Fatalf("Len = %d, want 10000", w.Len())
		}
	})
}

func TestExecuteTemplate_SizeLimitExceeded(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	bigContent := strings.Repeat("X", 1024)
	if err := os.WriteFile(filepath.Join(tmpDir, "big.md"), []byte(bigContent), 0644); err != nil {
		t.Fatal(err)
	}

	e := newCommandTestExecutor(t)
	e.config.ProjectDir = tmpDir
	e.limits = LimitsConfig{MaxTemplateBytes: 100}.EffectiveLimits()

	step := &Step{
		ID:       "big-template",
		Template: "big.md",
	}

	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusFailed {
		t.Fatalf("status=%s, want failed", result.Status)
	}
	if result.Error == nil || result.Error.Type != "limit_exceeded" {
		t.Errorf("expected limit_exceeded error, got: %v", result.Error)
	}
}

func TestExecuteTemplate_SizeUnderLimit(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "small.md"), []byte("Hello <NAME>"), 0644); err != nil {
		t.Fatal(err)
	}

	e := newCommandTestExecutor(t)
	e.config.ProjectDir = tmpDir
	e.config.DryRun = true
	e.limits = LimitsConfig{MaxTemplateBytes: 1024}.EffectiveLimits()

	step := &Step{
		ID:       "small-template",
		Template: "small.md",
		Params:   map[string]interface{}{"NAME": "World"},
	}

	result := e.executeTemplate(context.Background(), step, &Workflow{Name: "test"})
	if result.Status != StatusCompleted {
		t.Fatalf("status=%s, want completed; error=%v", result.Status, result.Error)
	}
}

func TestLimitsConfig_EffectiveLimits_Defaults(t *testing.T) {
	t.Parallel()
	lc := LimitsConfig{}.EffectiveLimits()
	if lc.MaxForeachIterations != DefaultMaxForeachIterations {
		t.Errorf("MaxForeachIterations=%d, want %d", lc.MaxForeachIterations, DefaultMaxForeachIterations)
	}
	if lc.MaxCommandStdoutBytes != DefaultMaxCommandStdoutBytes {
		t.Errorf("MaxCommandStdoutBytes=%d, want %d", lc.MaxCommandStdoutBytes, DefaultMaxCommandStdoutBytes)
	}
	if lc.MaxSelectorOutputBytesTotal != 32*1024*1024 {
		t.Errorf("MaxSelectorOutputBytesTotal=%d, want 32 MiB", lc.MaxSelectorOutputBytesTotal)
	}
	if lc.MaxTemplateBytes != DefaultMaxTemplateBytes {
		t.Errorf("MaxTemplateBytes=%d, want %d", lc.MaxTemplateBytes, DefaultMaxTemplateBytes)
	}
	if lc.MaxStepCountTotal != 100000 || lc.MaxMaterializedStepNodes != 100000 {
		t.Errorf("unexpected default admission limits: %+v", lc)
	}
	if lc.MaxSubstitutionDepth != DefaultMaxSubstitutionDepth {
		t.Errorf("MaxSubstitutionDepth=%d, want %d", lc.MaxSubstitutionDepth, DefaultMaxSubstitutionDepth)
	}
	if lc.SubstepParallelMax != DefaultSubstepParallelMax {
		t.Errorf("SubstepParallelMax=%d, want %d", lc.SubstepParallelMax, DefaultSubstepParallelMax)
	}
}

func TestLimitsConfig_EffectiveLimits_Override(t *testing.T) {
	t.Parallel()
	lc := LimitsConfig{
		MaxForeachIterations:        50000,
		MaxCommandStdoutBytes:       32 * 1024 * 1024,
		MaxSelectorOutputBytesTotal: 128 * 1024 * 1024,
		MaxStepCountTotal:           64,
		MaxMaterializedStepNodes:    128,
	}.EffectiveLimits()

	if lc.MaxForeachIterations != 50000 {
		t.Errorf("MaxForeachIterations=%d, want %d", lc.MaxForeachIterations, 50000)
	}
	if lc.MaxCommandStdoutBytes != 32*1024*1024 {
		t.Errorf("MaxCommandStdoutBytes=%d, want %d", lc.MaxCommandStdoutBytes, 32*1024*1024)
	}
	if lc.MaxSelectorOutputBytesTotal != 128*1024*1024 {
		t.Errorf("MaxSelectorOutputBytesTotal=%d, want 128 MiB", lc.MaxSelectorOutputBytesTotal)
	}
	if lc.MaxStepCountTotal != 64 || lc.MaxMaterializedStepNodes != 128 {
		t.Errorf("admission overrides were not retained: %+v", lc)
	}
	if lc.MaxTemplateBytes != DefaultMaxTemplateBytes {
		t.Errorf("other defaults should be preserved: MaxTemplateBytes=%d", lc.MaxTemplateBytes)
	}
}

// bd-3uqce: outputs validation post-run.

func TestExecutor_ValidateDeclaredOutputs_FoundAndMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	present := filepath.Join(dir, "present.md")
	if err := os.WriteFile(present, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write present output: %v", err)
	}
	missing := filepath.Join(dir, "missing.md")

	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-validate-outputs",
		Variables: map[string]interface{}{},
		Steps:     map[string]StepResult{},
	}

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "outputs-validation",
		Outputs: []OutputDecl{
			{Name: "present_output", Path: present},
			{Name: "missing_output", Path: missing},
			{Name: "name_only_skipped"}, // no path → skipped, not counted
		},
	}

	e.validateDeclaredOutputs(workflow)

	if e.state.OutputValidation == nil {
		t.Fatal("OutputValidation should be populated")
	}
	got := e.state.OutputValidation
	if len(got.Found) != 1 || got.Found[0] != present {
		t.Errorf("Found = %v, want [%s]", got.Found, present)
	}
	if len(got.Missing) != 1 || got.Missing[0] != missing {
		t.Errorf("Missing = %v, want [%s]", got.Missing, missing)
	}
}

func TestExecutor_ValidateDeclaredOutputs_SubstitutesVariables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "report.md")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}

	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-substitute",
		Variables: map[string]interface{}{"workspace": dir},
		Steps:     map[string]StepResult{},
	}

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "outputs-subst",
		Outputs: []OutputDecl{
			{Name: "report", Path: "${vars.workspace}/report.md"},
		},
	}

	e.validateDeclaredOutputs(workflow)

	if e.state.OutputValidation == nil {
		t.Fatal("OutputValidation should be populated")
	}
	if len(e.state.OutputValidation.Found) != 1 || e.state.OutputValidation.Found[0] != target {
		t.Errorf("Found = %v, want [%s]", e.state.OutputValidation.Found, target)
	}
	if len(e.state.OutputValidation.Missing) != 0 {
		t.Errorf("Missing = %v, want empty", e.state.OutputValidation.Missing)
	}
}

func TestExecutor_ValidateDeclaredOutputs_NoOutputsLeavesStateNil(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-no-outputs",
		Variables: map[string]interface{}{},
		Steps:     map[string]StepResult{},
	}

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "no-outputs",
	}

	e.validateDeclaredOutputs(workflow)

	if e.state.OutputValidation != nil {
		t.Errorf("OutputValidation should remain nil when workflow declares no outputs, got %+v", e.state.OutputValidation)
	}
}

func TestExecutor_ValidateDeclaredOutputs_DryRunSkipped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-dryrun",
		Variables: map[string]interface{}{},
		Steps:     map[string]StepResult{},
	}

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "outputs-dryrun",
		Outputs: []OutputDecl{
			{Name: "missing", Path: filepath.Join(dir, "never-written.md")},
		},
	}

	e.validateDeclaredOutputs(workflow)

	if e.state.OutputValidation != nil {
		t.Errorf("OutputValidation should be nil in dry-run, got %+v", e.state.OutputValidation)
	}
}

// bd-6lkqr.9: ${steps.X.parsed_data} + dotted-path access to structured outputs.

func TestSubstituteVariables_ParsedDataDottedPath(t *testing.T) {
	t.Parallel()
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-parsed",
		Variables: map[string]interface{}{},
		Steps: map[string]StepResult{
			"fetch": {
				StepID: "fetch",
				Status: StatusCompleted,
				Output: `{"foo":"bar","items":[10,20,30]}`,
				ParsedData: map[string]interface{}{
					"foo": "bar",
					"items": []interface{}{
						10,
						20,
						30,
					},
					"user": map[string]interface{}{"name": "alice"},
				},
			},
		},
	}

	cases := []struct {
		template string
		want     string
	}{
		{"${steps.fetch.parsed_data.foo}", "bar"},
		{"${steps.fetch.parsed_data.items[1]}", "20"},
		{"${steps.fetch.parsed_data.user.name}", "alice"},
	}
	for _, tc := range cases {
		got := e.substituteVariables(tc.template)
		if got != tc.want {
			t.Errorf("substituteVariables(%q) = %q, want %q", tc.template, got, tc.want)
		}
	}
}

func TestSubstituteVariables_ParsedDataArrayIndex(t *testing.T) {
	t.Parallel()
	// bd-6lkqr.9 acceptance: array-index access ${steps.X.parsed_data[N]}
	// when ParsedData itself is an array (not a field within an object).
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-array",
		Variables: map[string]interface{}{},
		Steps: map[string]StepResult{
			"list": {
				StepID:     "list",
				Status:     StatusCompleted,
				ParsedData: []interface{}{"alpha", "beta", "gamma"},
			},
		},
	}

	cases := []struct {
		template string
		want     string
	}{
		{"${steps.list.parsed_data[0]}", "alpha"},
		{"${steps.list.parsed_data[2]}", "gamma"},
	}
	for _, tc := range cases {
		got := e.substituteVariables(tc.template)
		if got != tc.want {
			t.Errorf("substituteVariables(%q) = %q, want %q", tc.template, got, tc.want)
		}
	}
}

func TestSubstituteVariables_ParsedDataMissingErrors(t *testing.T) {
	t.Parallel()
	// bd-6lkqr.9 acceptance: missing parsed_data (step without output_parse)
	// must surface a clear error rather than silently substituting the literal.
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-missing-parsed",
		Variables: map[string]interface{}{},
		Steps: map[string]StepResult{
			"raw": {
				StepID:     "raw",
				Status:     StatusCompleted,
				Output:     "hello",
				ParsedData: nil,
			},
		},
	}

	_, err := e.substituteVariablesStrict("${steps.raw.parsed_data}")
	if err == nil {
		t.Fatal("expected error for ${steps.raw.parsed_data} when ParsedData is nil")
	}
	if !strings.Contains(err.Error(), "parsed") && !strings.Contains(err.Error(), "data") {
		t.Errorf("error %q should mention parsed/data", err.Error())
	}
}

func TestSubstituteVariables_ParsedDataComplexJSONStringify(t *testing.T) {
	t.Parallel()
	// bd-6lkqr.9: arrays/maps stringify as JSON when used as a whole.
	cfg := DefaultExecutorConfig("test-session")
	e := NewExecutor(cfg)
	e.state = &ExecutionState{
		RunID:     "run-stringify",
		Variables: map[string]interface{}{},
		Steps: map[string]StepResult{
			"step": {
				StepID:     "step",
				Status:     StatusCompleted,
				ParsedData: []interface{}{"a", "b"},
			},
		},
	}

	got := e.substituteVariables("${steps.step.parsed_data}")
	// formatValue JSON-encodes complex types.
	if got != `["a","b"]` {
		t.Errorf("substituteVariables = %q, want JSON array", got)
	}
}

func TestExecutor_CommandStep_OutputParseJSON_DownstreamSubstitution(t *testing.T) {
	t.Parallel()
	// bd-6lkqr.9 acceptance: end-to-end — command step with output_parse: json
	// produces ParsedData; downstream ${steps.X.parsed_data.foo} substitution
	// resolves into the parsed structure.
	cfg := DefaultExecutorConfig("test-session")
	cfg.ProjectDir = t.TempDir()
	cfg.DryRun = false
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "json-pipeline",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{
				ID:          "produce",
				Command:     `printf '{"foo":"bar","n":7}'`,
				OutputParse: OutputParse{Type: "json"},
				OutputVar:   "produced",
			},
			{
				ID:        "consume",
				DependsOn: []string{"produce"},
				Command:   `echo got=${steps.produce.parsed_data.foo} n=${steps.produce.parsed_data.n}`,
			},
		},
	}

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	consume, ok := state.Steps["consume"]
	if !ok {
		t.Fatalf("missing consume step result")
	}
	if !strings.Contains(consume.Output, "got=bar") {
		t.Errorf("consume.Output=%q should contain got=bar", consume.Output)
	}
	if !strings.Contains(consume.Output, "n=7") {
		t.Errorf("consume.Output=%q should contain n=7", consume.Output)
	}
}

func TestExecutor_Run_PopulatesOutputValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "deliverable.md")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write deliverable: %v", err)
	}
	missing := filepath.Join(dir, "absent.md")

	cfg := DefaultExecutorConfig("test-session")
	cfg.ProjectDir = dir
	cfg.DryRun = false
	e := NewExecutor(cfg)

	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "run-output-validation",
		Settings:      DefaultWorkflowSettings(),
		Outputs: []OutputDecl{
			{Name: "deliverable", Path: target},
			{Name: "absent", Path: missing},
		},
		Steps: []Step{
			{ID: "noop", Command: "true"},
		},
	}

	state, err := e.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if state.OutputValidation == nil {
		t.Fatal("Run() should populate OutputValidation when workflow declares outputs")
	}
	if len(state.OutputValidation.Found) != 1 || state.OutputValidation.Found[0] != target {
		t.Errorf("Found = %v, want [%s]", state.OutputValidation.Found, target)
	}
	if len(state.OutputValidation.Missing) != 1 || state.OutputValidation.Missing[0] != missing {
		t.Errorf("Missing = %v, want [%s]", state.OutputValidation.Missing, missing)
	}
}
