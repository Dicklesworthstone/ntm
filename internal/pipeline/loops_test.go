package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLoopResultStruct(t *testing.T) {
	t.Parallel()
	result := LoopResult{
		Status:      StatusCompleted,
		Iterations:  5,
		Results:     []StepResult{{StepID: "s1", Status: StatusCompleted}},
		Collected:   []interface{}{"a", "b", "c"},
		BreakReason: "",
		FinishedAt:  time.Now(),
	}

	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted, got %v", result.Status)
	}
	if result.Iterations != 5 {
		t.Errorf("expected 5 iterations, got %d", result.Iterations)
	}
	if len(result.Collected) != 3 {
		t.Errorf("expected 3 collected, got %d", len(result.Collected))
	}
}

func TestLoopResumeDoesNotRepeatConsumedFailures(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"items", "while", "times"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultExecutorConfig("loop-consumed-failure")
			cfg.ProjectDir, cfg.RunID = t.TempDir(), "run-consumed-failure"
			cfg.GlobalTimeout, cfg.DefaultTimeout = 20*time.Second, 10*time.Second
			loop := &LoopConfig{
				Collect: "outputs", MaxIterations: IntOrExpr{Value: 3},
				Steps: []Step{
					{ID: "barrier", Command: `if [ '${loop.index}' = 1 ] && [ ! -f resume ]; then printf reached > blocked; sleep 30; fi`},
					{ID: "advisory", Command: `printf '%s\n' '${loop.index}' >> effects; exit 7`, OnError: ErrorActionContinue},
					{ID: "output", Command: `printf '%s' '${loop.index}'`, OutputVar: "cursor"},
				},
			}
			switch kind {
			case "items":
				loop.Items = `["a","b","c"]`
			case "while":
				loop.While = `${vars.cursor} != "2"`
			case "times":
				loop.Times = 3
			}
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: "loop-consumed-failure", Settings: DefaultWorkflowSettings(),
				Steps: []Step{{ID: "repeat", Loop: loop}},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := NewExecutor(cfg).Run(ctx, workflow, map[string]interface{}{"cursor": "initial"}, nil)
				done <- err
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "blocked")); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("loop stopped before its second iteration: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("loop did not reach the second iteration")
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			if err := <-done; err == nil {
				t.Fatal("interrupted loop unexpectedly succeeded")
			}
			prior, err := LoadState(cfg.ProjectDir, cfg.RunID)
			if err != nil || prior.Status != StatusCancelled {
				t.Fatalf("load interrupted loop: %+v %v", prior, err)
			}
			if err := os.WriteFile(filepath.Join(cfg.ProjectDir, "resume"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			final, err := NewExecutor(cfg).ResumeWithOptions(context.Background(), workflow, prior, ResumeOptions{Mode: ResumeModeContinue}, nil)
			if err != nil || final.Status != StatusCompleted {
				t.Fatalf("resume loop: %+v %v", final, err)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "effects")); err != nil || string(data) != "0\n1\n2\n" {
				t.Errorf("resume repeated a consumed advisory command: %q %v", data, err)
			}
			if got := final.Variables["outputs"]; !reflect.DeepEqual(got, []interface{}{"0", "1", "2"}) {
				t.Errorf("collected outputs = %#v, want each iteration exactly once", got)
			}
			if got := final.Steps["repeat_iter0_advisory"].Status; got != StatusFailed {
				t.Errorf("consumed failure lost its diagnostic outcome: %q", got)
			}
		})
	}
}

func TestToInterfaceSlice(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   interface{}
		wantLen int
		wantErr bool
	}{
		{
			name:    "[]interface{}",
			input:   []interface{}{"a", "b", "c"},
			wantLen: 3,
			wantErr: false,
		},
		{
			name:    "[]string",
			input:   []string{"x", "y"},
			wantLen: 2,
			wantErr: false,
		},
		{
			name:    "[]int",
			input:   []int{1, 2, 3, 4},
			wantLen: 4,
			wantErr: false,
		},
		{
			name:    "[]float64",
			input:   []float64{1.1, 2.2},
			wantLen: 2,
			wantErr: false,
		},
		{
			name:    "comma-separated string",
			input:   "a, b, c",
			wantLen: 3,
			wantErr: false,
		},
		{
			name:    "unsupported type",
			input:   42,
			wantLen: 0,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := toInterfaceSlice(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("toInterfaceSlice() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && len(result) != tt.wantLen {
				t.Errorf("toInterfaceSlice() len = %d, want %d", len(result), tt.wantLen)
			}
		})
	}
}

func TestParseItemsString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		wantLen int
	}{
		{"empty", "", 0},
		{"single", "item", 1},
		{"comma separated", "a, b, c", 3},
		{"json array", `["x", "y", "z"]`, 3},
		{"json mixed", `[1, "two", 3]`, 3},
		{"with spaces", "  a  ,  b  ,  c  ", 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseItemsString(tt.input)
			if err != nil {
				t.Errorf("parseItemsString() error = %v", err)
				return
			}
			if len(result) != tt.wantLen {
				t.Errorf("parseItemsString() len = %d, want %d", len(result), tt.wantLen)
			}
		})
	}
}

func TestLoopExecutorNoLoopConfig(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	loopExec := NewLoopExecutor(executor)

	step := &Step{ID: "test-step", Loop: nil}
	result := loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusFailed {
		t.Errorf("expected StatusFailed for nil loop config, got %v", result.Status)
	}
	if result.Error == nil {
		t.Error("expected error for nil loop config")
	}
}

func TestLoopExecutorEmptyLoopConfig(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
	}
	loopExec := NewLoopExecutor(executor)

	step := &Step{
		ID:   "test-step",
		Loop: &LoopConfig{}, // No items, while, or times defaults to times: 0
	}
	result := loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	// Empty loop config defaults to times: 0, which completes immediately with zero iterations
	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted for empty loop config (defaults to times: 0), got %v", result.Status)
	}
	if result.Iterations != 0 {
		t.Errorf("expected 0 iterations for empty loop config, got %d", result.Iterations)
	}
}

func TestLoopContextStruct(t *testing.T) {
	t.Parallel()
	ctx := LoopContext{
		VarName: "file",
		Item:    "test.go",
		Index:   2,
		Count:   5,
		First:   false,
		Last:    false,
	}

	if ctx.VarName != "file" {
		t.Errorf("expected VarName 'file', got %q", ctx.VarName)
	}
	if ctx.Index != 2 {
		t.Errorf("expected Index 2, got %d", ctx.Index)
	}
	if ctx.First {
		t.Error("expected First to be false")
	}
}

func TestLoopControlConstants(t *testing.T) {
	t.Parallel()
	if LoopControlNone != "" {
		t.Errorf("expected LoopControlNone to be empty, got %q", LoopControlNone)
	}
	if LoopControlBreak != "break" {
		t.Errorf("expected LoopControlBreak to be 'break', got %q", LoopControlBreak)
	}
	if LoopControlContinue != "continue" {
		t.Errorf("expected LoopControlContinue to be 'continue', got %q", LoopControlContinue)
	}
}

func TestDefaultMaxIterations(t *testing.T) {
	t.Parallel()
	if DefaultMaxIterations != 100 {
		t.Errorf("expected DefaultMaxIterations to be 100, got %d", DefaultMaxIterations)
	}
}

func TestLoopConfigValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		config LoopConfig
		valid  bool
	}{
		{
			name:   "for-each loop",
			config: LoopConfig{Items: "${vars.files}", As: "file"},
			valid:  true,
		},
		{
			name:   "while loop",
			config: LoopConfig{While: "${vars.count} > 0", MaxIterations: IntOrExpr{Value: 50}},
			valid:  true,
		},
		{
			name:   "times loop",
			config: LoopConfig{Times: 5},
			valid:  true,
		},
		{
			name:   "with collect",
			config: LoopConfig{Times: 3, Collect: "results"},
			valid:  true,
		},
		{
			name:   "with delay",
			config: LoopConfig{Times: 3, Delay: Duration{Duration: time.Second}},
			valid:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Just verify struct creation doesn't panic
			_ = tt.config
		})
	}
}

func TestSetAndClearLoopVars(t *testing.T) {
	t.Parallel()
	state := &ExecutionState{
		Variables: make(map[string]interface{}),
	}

	// Set loop vars
	SetLoopVars(state, "item", "test-value", 2, 5)

	// Verify vars are set
	if state.Variables["loop.item"] != "test-value" {
		t.Errorf("expected loop.item to be 'test-value', got %v", state.Variables["loop.item"])
	}
	if state.Variables["loop.index"] != 2 {
		t.Errorf("expected loop.index to be 2, got %v", state.Variables["loop.index"])
	}
	if state.Variables["loop.count"] != 5 {
		t.Errorf("expected loop.count to be 5, got %v", state.Variables["loop.count"])
	}
	if state.Variables["loop.first"] != false {
		t.Error("expected loop.first to be false")
	}
	if state.Variables["loop.last"] != false {
		t.Error("expected loop.last to be false")
	}

	// Test first/last flags
	SetLoopVars(state, "item", "first-value", 0, 5)
	if state.Variables["loop.first"] != true {
		t.Error("expected loop.first to be true for index 0")
	}

	SetLoopVars(state, "item", "last-value", 4, 5)
	if state.Variables["loop.last"] != true {
		t.Error("expected loop.last to be true for last index")
	}

	// Clear loop vars
	ClearLoopVars(state, "item")

	if _, exists := state.Variables["loop.item"]; exists {
		t.Error("expected loop.item to be cleared")
	}
	if _, exists := state.Variables["loop.index"]; exists {
		t.Error("expected loop.index to be cleared")
	}
}

func TestLoopTimesExceedsMaxIterations(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
	}
	loopExec := NewLoopExecutor(executor)

	step := &Step{
		ID: "test-step",
		Loop: &LoopConfig{
			Times:         200,                  // Exceeds default 100
			MaxIterations: IntOrExpr{Value: 50}, // Explicit limit
		},
	}

	result := loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusFailed {
		t.Errorf("expected StatusFailed when times exceeds max_iterations, got %v", result.Status)
	}
	if result.Error == nil || result.Error.Type != "loop" {
		t.Error("expected loop error for exceeding max_iterations")
	}
}

func TestLoopMaxIterationsExprResolvesDefaults(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.defaults = map[string]interface{}{
		"hard_caps": map[string]interface{}{
			"foo": 10,
		},
	}
	executor.state = &ExecutionState{
		RunID:      "run-max-expr",
		WorkflowID: "workflow-max-expr",
		Variables: map[string]interface{}{
			"items": []interface{}{"a", "b", "c"},
		},
		Steps: make(map[string]StepResult),
	}

	step := &Step{
		ID: "max-expr-step",
		Loop: &LoopConfig{
			Items:         "${vars.items}",
			MaxIterations: IntOrExpr{Expr: "${defaults.hard_caps.foo}"},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %v, want %v; error=%v", result.Status, StatusCompleted, result.Error)
	}
	if result.Iterations != 3 {
		t.Fatalf("Iterations = %d, want 3", result.Iterations)
	}
	if got := step.Loop.MaxIterations.Value; got != 10 {
		t.Fatalf("MaxIterations.Value = %d, want 10", got)
	}
}

// TestLoopMaxIterations_ExprResolvedAboveCapClampsToDefault covers
// bd-c2l8s: a max_iterations expression that resolves above
// DefaultMaxIterations is clamped to that cap, mirroring bd-ltghx's
// resolveForeachMaxRounds. Without the clamp, a misconfigured
// `max_iterations: ${vars.from_external}` (or a typoed defaults reference
// that lands on a giant integer) would drive the loop body unbounded.
// Literal max_iterations values are NOT clamped — the workflow author
// chose them explicitly.
//
// Test strategy: use a `times` loop where times exceeds DefaultMaxIterations
// but is far below the unclamped expression value. With the clamp, the
// resolved cap collapses to DefaultMaxIterations and `times > max_iterations`
// triggers the existing fail-closed guard with a deterministic error
// message. The recorded `step.Loop.MaxIterations.Value` also reflects the
// clamped value, which is the externally observable contract.
func TestLoopMaxIterations_ExprResolvedAboveCapClampsToDefault(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.defaults = map[string]interface{}{
		"hard_caps": map[string]interface{}{
			"crazy": 999999,
		},
	}
	executor.state = &ExecutionState{
		RunID:      "run-max-clamp",
		WorkflowID: "workflow-max-clamp",
		Variables:  map[string]interface{}{},
		Steps:      make(map[string]StepResult),
	}

	step := &Step{
		ID: "max-clamp-step",
		Loop: &LoopConfig{
			Times:         500,
			MaxIterations: IntOrExpr{Expr: "${defaults.hard_caps.crazy}"},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	// Times(500) > clamped max_iterations(100) → fail-closed at the
	// times-vs-cap guard with the clamped value in the error message.
	if result.Status != StatusFailed {
		t.Fatalf("Status = %v, want %v (clamped cap should reject Times=500); error=%+v", result.Status, StatusFailed, result.Error)
	}
	if result.Error == nil || !strings.Contains(result.Error.Message, "max_iterations (100)") {
		t.Fatalf("Error.Message = %v, want it to mention max_iterations (100) (the clamped cap)", result.Error)
	}
	if got := step.Loop.MaxIterations.Value; got != DefaultMaxIterations {
		t.Fatalf("MaxIterations.Value = %d, want %d (must record clamped value)", got, DefaultMaxIterations)
	}
}

func TestLoopMaxIterationsLiteralStillWorks(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.state = &ExecutionState{
		RunID:      "run-max-literal",
		WorkflowID: "workflow-max-literal",
		Variables:  make(map[string]interface{}),
		Steps:      make(map[string]StepResult),
	}

	step := &Step{
		ID: "max-literal-step",
		Loop: &LoopConfig{
			Times:         6,
			MaxIterations: IntOrExpr{Value: 6},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Fatalf("Status = %v, want %v; error=%v", result.Status, StatusCompleted, result.Error)
	}
	if result.Iterations != 6 {
		t.Fatalf("Iterations = %d, want 6", result.Iterations)
	}
	if got := step.Loop.MaxIterations.Value; got != 6 {
		t.Fatalf("MaxIterations.Value = %d, want 6", got)
	}
}

func TestExecuteIterationLoopControlBodyRunsBeforeBreak(t *testing.T) {
	t.Parallel()
	// A loop body step that combines real work (command/template/prompt)
	// with loop_control: break must execute the body first and only break
	// AFTER the body completes. The legacy behaviour applied loop_control
	// before dispatch and silently dropped the body's side effects, which
	// foreach already fixed via bd-9yuk0; loops.go must match that contract.
	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "loop-ctrl-body",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{
				ID: "outer",
				Loop: &LoopConfig{
					Times: 5,
					Steps: []Step{
						{
							ID:          "do_then_break",
							Command:     "true",
							LoopControl: LoopControlBreak,
						},
					},
				},
			},
		},
	}

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	executor := NewExecutor(cfg)
	state, err := executor.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := state.Steps["outer_iter0_do_then_break"].Status; got != StatusCompleted {
		t.Errorf("body status = %v, want %v (body must run before break)", got, StatusCompleted)
	}
	// Loop should break after the first iteration (only iter0 body, no iter1).
	if _, ran := state.Steps["outer_iter1_do_then_break"]; ran {
		t.Error("iter1 body executed; expected break after iter0")
	}
}

func TestExecuteIterationControlOnlyStepStillBreaks(t *testing.T) {
	t.Parallel()
	// A pure control-only step (no command/template/prompt body, only
	// loop_control + optional when) must still apply the directive
	// without trying to dispatch a non-existent body. This case ensures
	// the new "execute body first" path doesn't inadvertently dispatch
	// empty steps as commands.
	workflow := &Workflow{
		SchemaVersion: SchemaVersion,
		Name:          "loop-ctrl-only",
		Settings:      DefaultWorkflowSettings(),
		Steps: []Step{
			{
				ID: "outer",
				Loop: &LoopConfig{
					Times: 3,
					Steps: []Step{
						{
							ID:          "guard",
							LoopControl: LoopControlBreak,
						},
					},
				},
			},
		},
	}

	cfg := DefaultExecutorConfig("test-session")
	cfg.DryRun = true
	executor := NewExecutor(cfg)
	state, err := executor.Run(context.Background(), workflow, nil, nil)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	// Control-only step should not produce a recorded body result.
	if _, ran := state.Steps["outer_iter0_guard"]; ran {
		t.Error("control-only guard body executed; expected pure-control fast path")
	}
	// Outer loop step itself should be completed (broke on iter0).
	if got := state.Steps["outer"].Status; got != StatusCompleted {
		t.Errorf("outer loop status = %v, want %v", got, StatusCompleted)
	}
}

func TestLoopMaxIterationsExprFailsWhenUnresolvable(t *testing.T) {
	// Safety caps must fail closed: an explicit max_iterations expression that
	// cannot resolve to a positive integer (typo, missing default, malformed
	// reference) must fail the loop step rather than silently substituting
	// DefaultMaxIterations. Falling back would let an intended lower cap turn
	// into 100 iterations — the opposite of the safety guarantee.
	var buf bytes.Buffer
	restore := capturePipelineLogs(t, &buf)
	defer restore()

	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.defaults = map[string]interface{}{}
	executor.state = &ExecutionState{
		RunID:      "run-max-fail",
		WorkflowID: "workflow-max-fail",
		Variables:  make(map[string]interface{}),
		Steps:      make(map[string]StepResult),
	}

	step := &Step{
		ID: "max-fail-step",
		Loop: &LoopConfig{
			Times:         3,
			MaxIterations: IntOrExpr{Expr: "${defaults.unknown}"},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusFailed {
		t.Fatalf("Status = %v, want %v", result.Status, StatusFailed)
	}
	if result.Error == nil {
		t.Fatalf("Error = nil, want structured StepError")
	}
	if result.Error.Type != "loop" {
		t.Errorf("Error.Type = %q, want %q", result.Error.Type, "loop")
	}
	if !strings.Contains(result.Error.Message, "loop.max_iterations") {
		t.Errorf("Error.Message = %q, want it to mention loop.max_iterations", result.Error.Message)
	}
	if result.Iterations != 0 {
		t.Errorf("Iterations = %d, want 0 (loop must not run on unresolved cap)", result.Iterations)
	}

	events := parseJSONLEvents(t, &buf)
	assertEvent(t, events, EventSubstWarn,
		FieldStepID, "max-fail-step",
		FieldSubstitutionKey, "loop.max_iterations",
	)
}

func TestLoopMaxIterationsAbsentUsesDefault(t *testing.T) {
	t.Parallel()
	// Sanity check: when max_iterations is omitted entirely (zero value), the
	// default safety cap still applies and the loop runs normally.
	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.defaults = map[string]interface{}{}
	executor.state = &ExecutionState{
		RunID:      "run-max-absent",
		WorkflowID: "workflow-max-absent",
		Variables:  make(map[string]interface{}),
		Steps:      make(map[string]StepResult),
	}

	step := &Step{
		ID: "max-absent-step",
		Loop: &LoopConfig{
			Times: 3,
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusCompleted {
		t.Fatalf("Status = %v, want %v; error=%v", result.Status, StatusCompleted, result.Error)
	}
	if result.Iterations != 3 {
		t.Fatalf("Iterations = %d, want 3", result.Iterations)
	}
	if got := step.Loop.MaxIterations.Value; got != DefaultMaxIterations {
		t.Fatalf("MaxIterations.Value = %d, want %d", got, DefaultMaxIterations)
	}
}

func TestLoopCancelledContext(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
	}
	loopExec := NewLoopExecutor(executor)

	// Create a cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	step := &Step{
		ID: "test-step",
		Loop: &LoopConfig{
			Times: 10,
		},
	}

	result := loopExec.ExecuteLoop(ctx, step, &Workflow{})

	if result.Status != StatusCancelled {
		t.Errorf("expected StatusCancelled, got %v", result.Status)
	}
}

func TestExecuteLoopIntegration(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "test-session",
		DryRun:        true, // Don't actually execute
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)

	// Initialize state
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
		Steps:     make(map[string]StepResult),
	}

	step := &Step{
		ID: "loop-step",
		Loop: &LoopConfig{
			Times: 0, // Zero iterations = immediate completion
		},
	}

	result := executor.executeLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted for zero iterations, got %v", result.Status)
	}
}

func TestNewLoopExecutor(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	loopExec := NewLoopExecutor(executor)

	if loopExec == nil {
		t.Fatal("expected non-nil LoopExecutor")
	}
	if loopExec.executor != executor {
		t.Error("expected LoopExecutor to reference the original executor")
	}
}

func TestStoreCollected(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
	}
	loopExec := NewLoopExecutor(executor)

	collected := []interface{}{"result1", "result2", "result3"}
	loopExec.storeCollected("my_results", collected)

	val, ok := executor.state.Variables["my_results"]
	if !ok {
		t.Fatal("expected my_results variable to be set")
	}
	stored, ok := val.([]interface{})
	if !ok {
		t.Fatalf("expected []interface{}, got %T", val)
	}
	if len(stored) != 3 {
		t.Errorf("expected 3 collected items, got %d", len(stored))
	}
}

func TestStoreCollected_Empty(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test"})
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
	}
	loopExec := NewLoopExecutor(executor)

	loopExec.storeCollected("empty_results", []interface{}{})

	val, ok := executor.state.Variables["empty_results"]
	if !ok {
		t.Fatal("expected empty_results variable to be set")
	}
	stored, ok := val.([]interface{})
	if !ok {
		t.Fatalf("expected []interface{}, got %T", val)
	}
	if len(stored) != 0 {
		t.Errorf("expected 0 collected items, got %d", len(stored))
	}
}

func TestExecuteWhile_DryRun_ImmediateFalse(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "test-session",
		DryRun:        true,
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{
			"condition": "false",
		},
		Steps: make(map[string]StepResult),
	}

	step := &Step{
		ID:     "while-step",
		Prompt: "While iteration",
		Loop: &LoopConfig{
			While:         "${vars.condition}",
			MaxIterations: IntOrExpr{Value: 10},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted, got %v", result.Status)
	}
	if result.Iterations != 0 {
		t.Errorf("expected 0 iterations (condition immediately false), got %d", result.Iterations)
	}
}

func TestExecuteWhile_Cancelled(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(ExecutorConfig{Session: "test", DryRun: true})
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{
			"running": "true",
		},
		Steps: make(map[string]StepResult),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	step := &Step{
		ID:     "while-cancel-step",
		Prompt: "While cancel test",
		Loop: &LoopConfig{
			While:         "${vars.running}",
			MaxIterations: IntOrExpr{Value: 100},
		},
	}

	result := executor.loopExec.ExecuteLoop(ctx, step, &Workflow{})

	if result.Status != StatusCancelled {
		t.Errorf("expected StatusCancelled, got %v", result.Status)
	}
}

func TestExecuteLoop_ForEachDryRun(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "test-session",
		DryRun:        true,
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{
			"files": []interface{}{"a.go", "b.go", "c.go"},
		},
		Steps: make(map[string]StepResult),
	}

	step := &Step{
		ID:     "foreach-step",
		Prompt: "Process ${loop.item}",
		Loop: &LoopConfig{
			Items: "${vars.files}",
			As:    "file",
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted, got %v", result.Status)
	}
	if result.Iterations != 3 {
		t.Errorf("expected 3 iterations, got %d", result.Iterations)
	}
}

func TestExecuteLoop_TimesWithCollect(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "test-session",
		DryRun:        true,
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)
	executor.state = &ExecutionState{
		Variables: make(map[string]interface{}),
		Steps:     make(map[string]StepResult),
	}

	step := &Step{
		ID:     "collect-step",
		Prompt: "Iteration ${loop.index}",
		Loop: &LoopConfig{
			Times:   3,
			Collect: "outputs",
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})

	if result.Status != StatusCompleted {
		t.Errorf("expected StatusCompleted, got %v", result.Status)
	}
	if result.Iterations != 3 {
		t.Errorf("expected 3 iterations, got %d", result.Iterations)
	}
}

// TestExecuteForEach_RecordsAndVerifiesItemsFingerprint covers bd-3awat:
// fresh foreach runs persist a fingerprint of the resolved items, and a
// resume against a divergent items list fails fast instead of silently
// applying old completion records to different items.
func TestExecuteForEach_RecordsAndVerifiesItemsFingerprint(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "fp-session",
		DryRun:        true,
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{
			"items": []interface{}{"a", "b", "c"},
		},
		Steps: make(map[string]StepResult),
	}

	step := &Step{
		ID:     "fanout",
		Prompt: "Process ${loop.item}",
		Loop: &LoopConfig{
			Items: "${vars.items}",
			As:    "item",
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusCompleted {
		t.Fatalf("first run status = %v, want completed", result.Status)
	}
	state, ok := executor.state.ForeachState["fanout"]
	if !ok {
		t.Fatalf("ForeachState[\"fanout\"] missing after first run")
	}
	if state.ItemsFingerprint == "" {
		t.Fatal("ItemsFingerprint empty after first run; expected fingerprint to be recorded")
	}
	if len(state.CompletedIterationIDs) != 3 {
		t.Fatalf("CompletedIterationIDs after first run = %#v, want 3 entries", state.CompletedIterationIDs)
	}
	originalFingerprint := state.ItemsFingerprint

	// Resume scenario: items unchanged. The legacy loop executor's resume
	// path picks up where the prior run left off; here the prior run
	// completed all iterations so no body re-runs, but verifyForeachItems
	// must accept the unchanged fingerprint.
	executor.state.Variables["items"] = []interface{}{"a", "b", "c"}
	result = executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusCompleted {
		t.Fatalf("unchanged-items resume status = %v, want completed", result.Status)
	}
	if got := executor.state.ForeachState["fanout"].ItemsFingerprint; got != originalFingerprint {
		t.Fatalf("ItemsFingerprint changed across unchanged-items resume: was %s, got %s", originalFingerprint, got)
	}

	// Drift scenario: items reordered. Index-keyed completion records
	// would silently apply iteration 0's record to a different items[0],
	// so resume must fail with a clear error.
	executor.state.Variables["items"] = []interface{}{"c", "b", "a"}
	result = executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusFailed {
		t.Fatalf("reordered-items resume status = %v, want failed", result.Status)
	}
	if result.Error == nil || !strings.Contains(result.Error.Message, "items changed since prior run") {
		t.Fatalf("reordered-items resume error = %#v, want items-changed message", result.Error)
	}

	// Drift scenario: items list shrunk to a different content. Same
	// failure path — fingerprint mismatch.
	executor.state.Variables["items"] = []interface{}{"a", "b"}
	result = executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusFailed {
		t.Fatalf("shrunk-items resume status = %v, want failed", result.Status)
	}
}

// TestExecuteForEach_ResumePreservesCollectedFromPriorIterations covers
// bd-t3q8a: a mid-loop resume must reconstruct loop.Collect outputs from
// iterations completed in the prior run before continuing, otherwise
// storeCollected at loop end overwrites the variable with only the
// resumed iterations' outputs and silently drops the prior ones.
//
// This test simulates the post-completion resume case (all iterations
// already done in a prior run): the current run should not re-execute
// any iteration body but must still write the full collected variable.
// The single-iteration-body test path requires a fully-initialized
// executor graph and is exercised separately at the helper level via
// the appendForeachCollectedOutput / loadForeachCollectedOutputs
// round-trip in TestForeachCollectedOutputsPersistRoundTrip below.
func TestExecuteForEach_ResumePreservesCollectedFromPriorIterations(t *testing.T) {
	t.Parallel()
	config := ExecutorConfig{
		Session:       "collect-resume-session",
		DryRun:        true,
		GlobalTimeout: 30 * time.Second,
	}
	executor := NewExecutor(config)
	items := []interface{}{"a", "b", "c"}
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{
			"items": items,
		},
		Steps: make(map[string]StepResult),
	}

	step := &Step{
		ID: "fanout",
		Loop: &LoopConfig{
			Items:   "${vars.items}",
			As:      "item",
			Collect: "outputs",
		},
	}

	// All iterations completed in prior run; only the fingerprint check,
	// the prepopulate-from-state path, and storeCollected should run.
	fp := computeForeachItemsFingerprint(items)
	executor.state.ForeachState = map[string]ForeachIterationState{
		"fanout": {
			StepID:                "fanout",
			Total:                 3,
			CurrentIteration:      3,
			CompletedIterationIDs: []string{"fanout_iter0", "fanout_iter1", "fanout_iter2"},
			ItemsFingerprint:      fp,
			CollectedOutputs:      []interface{}{"prior-out-0", "prior-out-1", "prior-out-2"},
		},
	}

	result := executor.loopExec.ExecuteLoop(context.Background(), step, &Workflow{})
	if result.Status != StatusCompleted {
		t.Fatalf("resume status = %v, want completed", result.Status)
	}
	if got := len(result.Collected); got != 3 {
		t.Fatalf("result.Collected length = %d, want 3 (all prior preserved): %#v", got, result.Collected)
	}
	want := []string{"prior-out-0", "prior-out-1", "prior-out-2"}
	for i, v := range want {
		if result.Collected[i] != v {
			t.Fatalf("result.Collected[%d] = %v, want %v", i, result.Collected[i], v)
		}
	}
	stored, ok := executor.state.Variables["outputs"].([]interface{})
	if !ok {
		t.Fatalf("vars[\"outputs\"] type = %T, want []interface{}", executor.state.Variables["outputs"])
	}
	if len(stored) != 3 {
		t.Fatalf("stored outputs length = %d, want 3: %#v", len(stored), stored)
	}
}

// TestForeachCollectedOutputsPersistRoundTrip exercises the bd-t3q8a
// persistence helpers directly (append + load + restore-from-prior).
// Direct helper coverage avoids the executor graph wiring required by a
// full executeStep path while still proving that successive resumes can
// rebuild the collected variable losslessly.
func TestForeachCollectedOutputsPersistRoundTrip(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(DefaultExecutorConfig("collect-helper-session"))
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{},
		Steps:     map[string]StepResult{},
	}

	if got := executor.loadForeachCollectedOutputs("fanout"); got != nil {
		t.Fatalf("load before any append = %#v, want nil", got)
	}

	executor.appendForeachCollectedOutput("fanout", "out-0")
	executor.appendForeachCollectedOutput("fanout", map[string]interface{}{"k": "v"})
	executor.appendForeachCollectedOutput("fanout", []interface{}{1.0, 2.0})

	got := executor.loadForeachCollectedOutputs("fanout")
	if len(got) != 3 {
		t.Fatalf("load after appends = %#v, want 3 entries", got)
	}
	if got[0] != "out-0" {
		t.Fatalf("entry 0 = %v, want \"out-0\"", got[0])
	}

	// load returns a copy: mutating it must not corrupt the persisted state.
	got[0] = "mutated"
	persisted := executor.state.ForeachState["fanout"].CollectedOutputs
	if persisted[0] != "out-0" {
		t.Fatalf("persisted entry 0 mutated through load() copy: %v", persisted[0])
	}

	// Other steps stay isolated.
	if got := executor.loadForeachCollectedOutputs("other"); got != nil {
		t.Fatalf("load for unknown step = %#v, want nil", got)
	}
}

// TestForceResumeIteration_TruncatesCollectedOutputs covers the
// bd-t3q8a interaction with bd-a3fwf force-iter resume: rewinding to
// iteration N must drop persisted CollectedOutputs[N:] so the rerun's
// fresh entries don't sit alongside the stale prior ones in the final
// stored variable.
func TestForceResumeIteration_TruncatesCollectedOutputs(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(DefaultExecutorConfig("force-collect-session"))
	executor.state = &ExecutionState{
		Variables: map[string]interface{}{},
		Steps:     map[string]StepResult{},
		ForeachState: map[string]ForeachIterationState{
			"fanout": {
				StepID:                "fanout",
				Total:                 4,
				CurrentIteration:      4,
				CompletedIterationIDs: []string{"fanout_iter0", "fanout_iter1", "fanout_iter2", "fanout_iter3"},
				CollectedOutputs:      []interface{}{"out0", "out1", "out2", "out3"},
			},
		},
	}

	executor.forceResumeIteration("fanout", 2)

	got := executor.state.ForeachState["fanout"].CollectedOutputs
	want := []interface{}{"out0", "out1"}
	if len(got) != len(want) {
		t.Fatalf("CollectedOutputs after force-iter to 2 = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("CollectedOutputs[%d] = %v, want %v", i, got[i], want[i])
		}
	}

	// Rewinding to iteration 0 should clear all collected entries.
	executor.state.ForeachState["fanout"] = ForeachIterationState{
		StepID:                "fanout",
		Total:                 4,
		CurrentIteration:      4,
		CompletedIterationIDs: []string{"fanout_iter0", "fanout_iter1", "fanout_iter2", "fanout_iter3"},
		CollectedOutputs:      []interface{}{"out0", "out1", "out2", "out3"},
	}
	executor.forceResumeIteration("fanout", 0)
	if got := executor.state.ForeachState["fanout"].CollectedOutputs; len(got) != 0 {
		t.Fatalf("CollectedOutputs after force-iter to 0 = %#v, want empty", got)
	}
}

// TestExecuteIteration_CompletedAllStepsSignal covers bd-vq8bc: the
// fourth return value from executeIteration must report whether every
// step in loop.Steps was processed. shouldCompleteForeachIteration uses
// it to distinguish a fully-completed iteration from a partial iteration
// cancelled mid-body — without this signal, partial iterations get
// silently marked complete and resume drops the unfinished body steps.
func TestExecuteIteration_CompletedAllStepsSignal(t *testing.T) {
	t.Parallel()
	// Pre-cancelled context: executeIteration's top-of-loop ctx check
	// triggers immediately, so completedAllSteps must be false even
	// though zero body steps have been observed.
	t.Run("cancelled before any step runs", func(t *testing.T) {
		cfg := DefaultExecutorConfig("vq8bc-test-session")
		cfg.DryRun = true
		executor := NewExecutor(cfg)
		executor.state = &ExecutionState{
			Variables: map[string]interface{}{},
			Steps:     map[string]StepResult{},
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		step := &Step{ID: "fanout"}
		loop := &LoopConfig{
			Steps: []Step{
				{ID: "first", Command: "true"},
				{ID: "second", Command: "true"},
			},
		}
		results, shouldBreak, shouldContinue, completedAll := executor.loopExec.executeIteration(ctx, step, loop, &Workflow{Settings: DefaultWorkflowSettings()}, 0)
		if completedAll {
			t.Fatal("completedAllSteps = true after pre-cancelled ctx; want false")
		}
		if shouldBreak || shouldContinue {
			t.Fatalf("shouldBreak=%v shouldContinue=%v after pre-cancellation; want both false", shouldBreak, shouldContinue)
		}
		if len(results) != 0 {
			t.Fatalf("results = %#v after pre-cancellation; want empty", results)
		}
	})

	// Clean context: every body step processes naturally so the signal
	// must report completion.
	t.Run("clean run sets completedAllSteps", func(t *testing.T) {
		cfg := DefaultExecutorConfig("vq8bc-test-session")
		cfg.DryRun = true
		executor := NewExecutor(cfg)
		executor.state = &ExecutionState{
			Variables: map[string]interface{}{},
			Steps:     map[string]StepResult{},
		}
		// graph required by executeStep; build from the workflow.
		workflow := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "vq8bc-clean",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "fanout",
					Loop: &LoopConfig{
						Times: 1,
						Steps: []Step{
							{ID: "first", Command: "true"},
							{ID: "second", Command: "true"},
						},
					},
				},
			},
		}
		executor.graph = NewDependencyGraph(workflow)
		step := &workflow.Steps[0]
		results, shouldBreak, shouldContinue, completedAll := executor.loopExec.executeIteration(context.Background(), step, step.Loop, workflow, 0)
		if !completedAll {
			t.Fatalf("completedAllSteps = false after clean run; want true (results=%#v)", results)
		}
		if shouldBreak || shouldContinue {
			t.Fatalf("shouldBreak=%v shouldContinue=%v after clean run; want both false", shouldBreak, shouldContinue)
		}
		if len(results) != 2 {
			t.Fatalf("results = %#v; want 2 entries (one per body step)", results)
		}
	})
}

// TestComputeForeachItemsFingerprint_StableAndDivergent verifies the
// fingerprint is deterministic for equivalent inputs and diverges for
// reordered or modified inputs (bd-3awat).
func TestComputeForeachItemsFingerprint_StableAndDivergent(t *testing.T) {
	t.Parallel()
	a := computeForeachItemsFingerprint([]interface{}{"x", "y", "z"})
	b := computeForeachItemsFingerprint([]interface{}{"x", "y", "z"})
	if a != b {
		t.Fatalf("fingerprint not stable for identical inputs: %s vs %s", a, b)
	}

	reordered := computeForeachItemsFingerprint([]interface{}{"z", "y", "x"})
	if reordered == a {
		t.Fatalf("fingerprint identical for reordered inputs: %s", reordered)
	}

	shrunk := computeForeachItemsFingerprint([]interface{}{"x", "y"})
	if shrunk == a {
		t.Fatalf("fingerprint identical for shrunk inputs: %s", shrunk)
	}

	emptyA := computeForeachItemsFingerprint(nil)
	emptyB := computeForeachItemsFingerprint([]interface{}{})
	if emptyA != emptyB {
		t.Fatalf("nil and empty-slice fingerprints differ: %s vs %s", emptyA, emptyB)
	}
}

func TestLoopExecutor_UntilAndResumeCheckpoints(t *testing.T) {
	t.Parallel()
	newTestExec := func(runID, wfID string) *Executor {
		cfg := DefaultExecutorConfig("test")
		executor := NewExecutor(cfg)
		executor.state = &ExecutionState{
			RunID:      runID,
			WorkflowID: wfID,
			Session:    "test",
			Status:     StatusRunning,
			Variables:  map[string]interface{}{},
			Steps:      map[string]StepResult{},
		}
		return executor
	}

	t.Run("until executes body until predicate exits 0", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		counterFile := tmp + "/count.txt"
		executor := newTestExec("run-until-1", "wf-until")
		workflow := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-until",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "poll",
					Loop: &LoopConfig{
						Until:         `[ "$(wc -l < '` + counterFile + `')" -ge 3 ]`,
						MaxIterations: IntOrExpr{Value: 10},
						Collect:       "poll_outputs",
						Steps: []Step{
							{ID: "tick", Command: `echo "tick-${loop.index}" >> '` + counterFile + `' && echo "tick-${loop.index}"`},
						},
					},
				},
			},
		}
		executor.graph = NewDependencyGraph(workflow)
		res := executor.loopExec.ExecuteLoop(context.Background(), &workflow.Steps[0], workflow)
		if res.Status != StatusCompleted {
			t.Fatalf("until loop status = %s (err=%+v), want completed", res.Status, res.Error)
		}
		if res.Iterations != 3 {
			t.Fatalf("until loop iterations = %d, want 3", res.Iterations)
		}
		if len(res.Collected) != 3 {
			t.Fatalf("until loop collected = %v, want 3 entries", res.Collected)
		}
	})

	t.Run("until fails explicitly when max_iterations reached without exit 0", func(t *testing.T) {
		t.Parallel()
		executor := newTestExec("run-until-max", "wf-until-max")
		workflow := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-until-max",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "never",
					Loop: &LoopConfig{
						Until:         "false",
						MaxIterations: IntOrExpr{Value: 2},
						Steps: []Step{
							{ID: "noop", Command: "echo ok"},
						},
					},
				},
			},
		}
		executor.graph = NewDependencyGraph(workflow)
		res := executor.loopExec.ExecuteLoop(context.Background(), &workflow.Steps[0], workflow)
		if res.Status != StatusFailed || res.Error == nil || !strings.Contains(res.Error.Message, "max_iterations") {
			t.Fatalf("expected max_iterations failure, got status=%s err=%+v", res.Status, res.Error)
		}
		if res.Iterations != 2 {
			t.Fatalf("iterations = %d, want 2", res.Iterations)
		}
	})

	t.Run("times loop resumes from persisted checkpoint skipping completed iterations", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		logFile := tmp + "/iters.log"
		executor := newTestExec("run-times-resume", "wf-times")
		// Simulate prior run completing iterations 0 and 1 before crashing.
		executor.beginForeachState("repeat", 4)
		executor.markForeachIterationCompleted("repeat", 0, 4)
		executor.appendForeachCollectedOutput("repeat", "iter-0")
		executor.markForeachIterationCompleted("repeat", 1, 4)
		executor.appendForeachCollectedOutput("repeat", "iter-1")

		workflow := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-times",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "repeat",
					Loop: &LoopConfig{
						Times:   4,
						Collect: "all_iters",
						Steps: []Step{
							{ID: "run", Command: `echo "iter-${loop.index}" >> '` + logFile + `' && echo "iter-${loop.index}"`},
						},
					},
				},
			},
		}
		executor.graph = NewDependencyGraph(workflow)
		res := executor.loopExec.ExecuteLoop(context.Background(), &workflow.Steps[0], workflow)
		if res.Status != StatusCompleted {
			t.Fatalf("resumed times loop status = %s (err=%+v), want completed", res.Status, res.Error)
		}
		if res.Iterations != 2 {
			t.Fatalf("resumed times loop ran %d iterations, want 2 (skipping 0 and 1)", res.Iterations)
		}
		if len(res.Collected) != 4 {
			t.Fatalf("resumed collected = %v, want 4 total (2 restored + 2 new)", res.Collected)
		}
	})
}

func TestUntilResumeRecoversTerminalDecisionBeforeParentCheckpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		maxIterations      int
		firstBodyContinues bool
	}{{maxIterations: 1}, {maxIterations: 3}, {maxIterations: 3, firstBodyContinues: true}} {
		t.Run(fmt.Sprintf("max_%d_continued_failure_%t", tc.maxIterations, tc.firstBodyContinues), func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			e.state.Status, e.state.Session = StatusRunning, e.config.Session
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{
					{ID: "poll", Loop: &LoopConfig{
						Until:         "printf 'predicate\\n' >> predicates; true",
						MaxIterations: IntOrExpr{Value: tc.maxIterations},
						Collect:       "ticks",
						Steps:         []Step{{ID: "tick", Command: "printf 'body\\n' >> bodies; printf 'tick'"}},
					}},
					{ID: "after", DependsOn: []string{"poll"}, Command: "printf '%s' '${vars.ticks}' > collected"},
				},
			}
			wantIterations := 1
			if tc.firstBodyContinues {
				wantIterations = 2
				workflow.Steps[0].Loop.Until = "printf 'predicate\\n' >> predicates; [ '${loop.index}' -ge 1 ]"
				workflow.Steps[0].Loop.Steps[0].Command += "; if [ '${loop.index}' -eq 0 ]; then exit 7; fi"
				workflow.Steps[0].Loop.Steps[0].OnError = ErrorActionContinue
			}
			e.graph = NewDependencyGraph(workflow)
			result := e.loopExec.ExecuteLoop(context.Background(), &workflow.Steps[0], workflow)
			if result.Status != StatusCompleted || result.Iterations != wantIterations {
				t.Fatalf("initial loop did not stop at its successful predicate: %+v", result)
			}
			// ExecuteLoop has persisted the completed iteration and predicate,
			// but the scheduler has not published the parent result. This is the
			// actual crash window that used to run an extra body (or fail at the cap).
			prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if _, published := prior.Steps["poll"]; published || len(prior.ForeachState["poll"].CompletedIterationIDs) != wantIterations {
				t.Fatalf("fixture is not between iteration and parent checkpoints: %+v", prior)
			}
			final, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
			if err != nil || final.Status != StatusCompleted || final.Steps["after"].Status != StatusCompleted {
				t.Fatalf("terminal predicate was not recovered: %+v %v", final, err)
			}
			for name, want := range map[string]string{
				"bodies": strings.Repeat("body\n", wantIterations), "predicates": strings.Repeat("predicate\n", wantIterations), "collected": `["tick"]`,
			} {
				data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, name))
				if err != nil || string(data) != want {
					t.Errorf("%s after resume = %q, %v; want %q", name, data, err, want)
				}
			}
		})
	}
}

func TestUntilResumeReusesPredicateReceiptBeforeIterationCheckpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		stopAfter          int
		iterationCompleted bool
		bodyFailure        bool
	}{{stopAfter: 1}, {stopAfter: 2}, {stopAfter: 2, iterationCompleted: true}, {stopAfter: 1, bodyFailure: true}, {stopAfter: 2, bodyFailure: true}} {
		t.Run(fmt.Sprintf("stop_after_%d_completed_%t_body_failure_%t", tc.stopAfter, tc.iterationCompleted, tc.bodyFailure), func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			e.state.Status, e.state.Session = StatusRunning, e.config.Session
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{{ID: "poll", Loop: &LoopConfig{
					Until:         fmt.Sprintf("printf 'predicate\\n' >> predicates; [ \"$(wc -l < bodies)\" -ge %d ]", tc.stopAfter),
					MaxIterations: IntOrExpr{Value: 3},
					Collect:       "ticks",
					Steps:         []Step{{ID: "tick", Command: "printf 'body\\n' >> bodies; printf 'tick'"}},
				}}},
			}
			if tc.bodyFailure {
				workflow.Steps[0].Loop.Steps[0].Command += "; exit 7"
				workflow.Steps[0].Loop.Steps[0].OnError = ErrorActionContinue
			}
			e.graph = NewDependencyGraph(workflow)
			parent := &workflow.Steps[0]
			e.beginForeachState(parent.ID, 3)
			e.markForeachIterationStarted(parent.ID, 0, 3)
			iterCtx := withLoopVars(context.Background(), "item", 0, 0, 3)
			body, broke, continued, complete := e.loopExec.executeIteration(iterCtx, parent, parent.Loop, workflow, 0)
			wantBodyStatus := StatusCompleted
			if tc.bodyFailure {
				wantBodyStatus = StatusFailed
			}
			if broke || continued || !complete || len(body) != 1 || body[0].Status != wantBodyStatus {
				t.Fatalf("first body did not complete: %+v", body)
			}
			predicate := untilPredicateStep(parent, parent.Loop, 0)
			outcome := e.executeCommand(iterCtx, &predicate, workflow)
			if (tc.stopAfter == 1 && outcome.Status != StatusCompleted) ||
				(tc.stopAfter == 2 && !untilPredicateExitedFalse(outcome)) {
				t.Fatalf("unexpected predicate fixture: %+v", outcome)
			}
			if tc.iterationCompleted {
				e.markForeachIterationCompleted(parent.ID, 0, 3)
				e.appendForeachCollectedOutput(parent.ID, body[0].Output)
				if err := e.persistState(); err != nil {
					t.Fatal(err)
				}
			}
			// Stop at either the command's settlement checkpoint or the complete
			// iteration checkpoint. A false predicate may have its own effects,
			// so executeCommand must not retry it on restart.
			prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if completed := len(prior.ForeachState["poll"].CompletedIterationIDs) != 0; completed != tc.iterationCompleted {
				t.Fatal("fixture did not stop at the expected iteration checkpoint")
			}
			final, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
			if err != nil || final.Status != StatusCompleted {
				t.Fatalf("predicate settlement resume failed: %+v %v", final, err)
			}
			for name, line := range map[string]string{"bodies": "body\n", "predicates": "predicate\n"} {
				data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, name))
				if want := strings.Repeat(line, tc.stopAfter); err != nil || string(data) != want {
					t.Errorf("%s after resume = %q, %v; want %q", name, data, err, want)
				}
			}
			wantCollected := tc.stopAfter
			if tc.bodyFailure {
				wantCollected = 0
			}
			if collected, ok := final.Variables["ticks"].([]interface{}); !ok || len(collected) != wantCollected {
				t.Fatalf("resume did not preserve collected body outputs: %#v", final.Variables["ticks"])
			}
		})
	}
}

func TestUntilPredicateFailuresStopBeforeAnotherBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		predicate string
		errorType string
		timeout   time.Duration
	}{
		{name: "undefined variable", predicate: "test '${vars.missing_predicate_input}' = ready", errorType: "substitution"},
		{name: "timeout", predicate: "sleep 60", errorType: "timeout", timeout: 800 * time.Millisecond},
		{name: "signal", predicate: "kill -TERM $$", errorType: "exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultExecutorConfig("until-failure")
			cfg.ProjectDir, cfg.GlobalTimeout = t.TempDir(), 10*time.Second
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: "until-failure", Settings: DefaultWorkflowSettings(),
				Steps: []Step{
					{ID: "poll", Timeout: Duration{Duration: tc.timeout}, Loop: &LoopConfig{
						Until: tc.predicate, MaxIterations: IntOrExpr{Value: 3},
						Steps: []Step{{ID: "tick", Command: "printf 'body\\n' >> bodies"}},
					}},
					{ID: "after", DependsOn: []string{"poll"}, Command: "printf unexpected > after"},
				},
			}
			state, err := NewExecutor(cfg).Run(context.Background(), workflow, nil, nil)
			if err == nil || state == nil || state.Status != StatusFailed {
				t.Fatalf("predicate failure did not fail the run: %+v %v", state, err)
			}
			failed := state.Steps["poll"]
			if failed.Error == nil || failed.Error.Type != tc.errorType || !strings.Contains(failed.Error.Message, "poll_iter0_until") {
				t.Fatalf("predicate error lost its type or identity: %+v", failed)
			}
			if data, err := os.ReadFile(filepath.Join(cfg.ProjectDir, "bodies")); err != nil || string(data) != "body\n" {
				t.Fatalf("failed predicate advanced the loop: %q %v", data, err)
			}
			if len(state.ForeachState["poll"].CompletedIterationIDs) != 0 {
				t.Fatal("unproved predicate was checkpointed as a completed iteration")
			}
			if _, err := os.Stat(filepath.Join(cfg.ProjectDir, "after")); !os.IsNotExist(err) {
				t.Fatalf("dependent command ran after predicate failure: %v", err)
			}
		})
	}
}

func TestUntilResumeRejectsUnprovedPreviousPredicate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*ExecutionState)
	}{
		{name: "missing receipt", mutate: func(state *ExecutionState) { delete(state.CommandExecutions, "poll_iter0_until") }},
		{name: "different definition", mutate: func(state *ExecutionState) {
			record := state.CommandExecutions["poll_iter0_until"]
			record.StepHash = strings.Repeat("a", 64)
			state.CommandExecutions[record.StepID] = record
		}},
		{name: "unsettled receipt", mutate: func(state *ExecutionState) {
			record := state.CommandExecutions["poll_iter0_until"]
			record.Status, record.ProcessID = commandExecutionRunning, 1234567
			record.SettledAt, record.Result = time.Time{}, StepResult{}
			record.ExitCodeFile, record.ContainmentTier, record.CgroupPath = "", "", ""
			record.LeaderPID, record.LeaderStartTimeTicks = 0, 0
			state.CommandExecutions[record.StepID] = record
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			e.state.Status, e.state.Session = StatusRunning, e.config.Session
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{{ID: "poll", Loop: &LoopConfig{
					Until: "printf 'predicate\\n' >> predicates; true", MaxIterations: IntOrExpr{Value: 3},
					Steps: []Step{{ID: "tick", Command: "printf 'body\\n' >> bodies"}},
				}}},
			}
			e.graph = NewDependencyGraph(workflow)
			if result := e.loopExec.ExecuteLoop(context.Background(), &workflow.Steps[0], workflow); result.Status != StatusCompleted {
				t.Fatalf("fixture loop failed: %+v", result)
			}
			prior, err := LoadState(e.config.ProjectDir, e.state.RunID)
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(prior)
			final, err := NewExecutor(e.config).Resume(context.Background(), workflow, prior, nil)
			if err == nil || (final != nil && final.Status == StatusCompleted) {
				t.Fatalf("resume trusted an unproved predicate: %+v %v", final, err)
			}
			for name, want := range map[string]string{"bodies": "body\n", "predicates": "predicate\n"} {
				data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, name))
				if err != nil || string(data) != want {
					t.Errorf("%s was repeated by rejected resume: %q %v", name, data, err)
				}
			}
		})
	}
}

func TestPipelineWaveF4Fixes(t *testing.T) {
	t.Parallel()

	t.Run("P1_early_and_concurrent_Cancel_is_race_free_and_latched", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{
			Session:       "cancel-sess",
			DryRun:        false,
			GlobalTimeout: 10 * time.Second,
		})
		// Cancel called BEFORE Run must latch and cancel immediately on Run entry.
		exec.Cancel()
		wf := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "early-cancel",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{ID: "sleep", Command: "sleep 5"},
			},
		}
		state, err := exec.Run(context.Background(), wf, nil, nil)
		if state == nil || state.Status != StatusCancelled {
			t.Fatalf("early Cancel() did not cancel Run: state=%+v err=%v", state, err)
		}
	})

	t.Run("P2_control_only_step_failed_when_reports_StatusFailed", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{Session: "p2", GlobalTimeout: 10 * time.Second})
		exec.state = &ExecutionState{
			RunID:        "run-p2",
			WorkflowID:   "wf-p2",
			Variables:    map[string]interface{}{},
			Steps:        map[string]StepResult{},
			ForeachState: map[string]ForeachIterationState{},
		}
		wf := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-p2",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "bad-when-loop",
					Loop: &LoopConfig{
						Times: 2,
						Steps: []Step{
							{ID: "guard", LoopControl: LoopControlBreak, When: "${vars.missing_var} == 1"},
						},
					},
				},
			},
		}
		exec.graph = NewDependencyGraph(wf)
		res := exec.loopExec.ExecuteLoop(context.Background(), &wf.Steps[0], wf)
		if res.Status != StatusFailed || res.Error == nil {
			t.Fatalf("failed control-only when reported status=%s err=%+v, want StatusFailed", res.Status, res.Error)
		}
	})

	t.Run("P3_retry_exhausted_step_fails_loop_instead_of_succeeding", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{Session: "p3", DefaultTimeout: 5 * time.Second, GlobalTimeout: 10 * time.Second})
		exec.state = &ExecutionState{
			RunID:        "run-p3",
			WorkflowID:   "wf-p3",
			Variables:    map[string]interface{}{},
			Steps:        map[string]StepResult{},
			ForeachState: map[string]ForeachIterationState{},
		}
		wf := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-p3",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "retry-loop",
					Loop: &LoopConfig{
						Times: 2,
						Steps: []Step{
							{ID: "fail-cmd", Command: "exit 1", OnError: ErrorActionRetry, RetryCount: 1, RetryDelay: Duration{Duration: time.Millisecond}},
						},
					},
				},
			},
		}
		exec.graph = NewDependencyGraph(wf)
		res := exec.loopExec.ExecuteLoop(context.Background(), &wf.Steps[0], wf)
		if res.Status != StatusFailed || res.Error == nil {
			t.Fatalf("retry-exhausted loop reported status=%s err=%+v, want StatusFailed", res.Status, res.Error)
		}
	})

	t.Run("P4_resumed_while_enforces_max_iterations_across_prior_progress", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{Session: "p4", DryRun: true, GlobalTimeout: 10 * time.Second})
		exec.state = &ExecutionState{
			RunID:        "run-p4",
			WorkflowID:   "wf-p4",
			Variables:    map[string]interface{}{"keep_going": true},
			Steps:        map[string]StepResult{},
			ForeachState: map[string]ForeachIterationState{},
		}
		// 2 of 3 iterations completed prior to resume.
		exec.beginForeachState("wloop", 3)
		exec.markForeachIterationCompleted("wloop", 0, 3)
		exec.markForeachIterationCompleted("wloop", 1, 3)
		wf := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-p4",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "wloop",
					Loop: &LoopConfig{
						While:         "${vars.keep_going}",
						MaxIterations: IntOrExpr{Value: 3},
						Steps:         []Step{{ID: "noop", Command: "true"}},
					},
				},
			},
		}
		exec.graph = NewDependencyGraph(wf)
		res := exec.loopExec.ExecuteLoop(context.Background(), &wf.Steps[0], wf)
		if res.Status != StatusFailed || res.Error == nil || !strings.Contains(res.Error.Message, "max_iterations") {
			t.Fatalf("resumed while loop did not fail on max_iterations: status=%s err=%+v", res.Status, res.Error)
		}
	})

	t.Run("P7_resumeCompletedForeachIteration_reconstructs_multi_round_results", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{Session: "p7", GlobalTimeout: 10 * time.Second})
		exec.state = &ExecutionState{
			RunID:      "run-p7",
			WorkflowID: "wf-p7",
			Variables:  map[string]interface{}{},
			Steps: map[string]StepResult{
				"fan_iter0_work_round1": {StepID: "fan_iter0_work_round1", Status: StatusCompleted, Output: "r1"},
				"fan_iter0_work_round2": {StepID: "fan_iter0_work_round2", Status: StatusCompleted, Output: "r2"},
			},
		}
		parent := &Step{
			ID: "fan",
			Foreach: &ForeachConfig{
				MaxRounds: IntOrExpr{Value: 2},
			},
		}
		plan := foreachIterationPlan{
			Index: 0,
			Item:  "alpha",
			Steps: []Step{{ID: "fan_iter0_work"}},
		}
		res := exec.resumeCompletedForeachIteration(context.Background(), parent, plan)
		if len(res.Results) != 2 || res.Results[0].Output != "r1" || res.Results[1].Output != "r2" {
			t.Fatalf("multi-round resumed iteration dropped round outputs: %+v", res.Results)
		}
	})

	t.Run("Pass4_cancelled_last_step_reports_StatusCancelled_and_skips_collect", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(ExecutorConfig{Session: "p4-cancel", DefaultTimeout: 5 * time.Second, GlobalTimeout: 10 * time.Second})
		exec.state = &ExecutionState{
			RunID:        "run-p4-cancel",
			WorkflowID:   "wf-p4-cancel",
			Variables:    map[string]interface{}{},
			Steps:        map[string]StepResult{},
			ForeachState: map[string]ForeachIterationState{},
		}
		wf := &Workflow{
			SchemaVersion: SchemaVersion,
			Name:          "wf-p4-cancel",
			Settings:      DefaultWorkflowSettings(),
			Steps: []Step{
				{
					ID: "cancel-loop",
					Loop: &LoopConfig{
						Times:   1,
						Collect: "collected",
						Steps: []Step{
							{ID: "slow", Command: "printf partial; sleep 5"},
						},
					},
				},
			},
		}
		exec.graph = NewDependencyGraph(wf)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		res := exec.loopExec.ExecuteLoop(ctx, &wf.Steps[0], wf)
		if res.Status != StatusCancelled {
			t.Fatalf("cancelled single-iteration loop reported status=%s err=%+v, want StatusCancelled", res.Status, res.Error)
		}
		if len(res.Collected) != 0 {
			t.Fatalf("cancelled step polluted loop.Collect: %+v", res.Collected)
		}
	})

	t.Run("Pass4_normalizeAgentType_runtime_parity_for_grok_opencode_pi", func(t *testing.T) {
		t.Parallel()
		cases := map[string]string{
			"opencode":   "oc",
			"open-code":  "oc",
			"oc":         "oc",
			"grok":       "grok",
			"grok-build": "grok",
			"pi":         "pi",
			"pi-agent":   "pi",
		}
		for in, want := range cases {
			if got := normalizeAgentType(in); got != want {
				t.Errorf("normalizeAgentType(%q) = %q, want %q", in, got, want)
			}
		}
	})
}

func TestLoopCollectionStaysWithCompletedIterations(t *testing.T) {
	t.Parallel()
	for _, dialect := range []string{"items", "while", "until", "times"} {
		t.Run(dialect, func(t *testing.T) {
			t.Parallel()
			e := newCommandTestExecutor(t)
			e.state.Status, e.state.Session = StatusRunning, e.config.Session
			loop := &LoopConfig{
				MaxIterations: IntOrExpr{Value: 8}, Collect: "values",
				Steps: []Step{{ID: "body", Command: "printf 'body\\n' >> bodies; printf value"}},
			}
			wantStatus := StatusCompleted
			switch dialect {
			case "items":
				loop.Items = "[0,1,2,3,4,5,6,7]"
			case "while":
				loop.While = "true"
				wantStatus = StatusFailed // The final safety bound stops this loop.
			case "until":
				loop.Until = "[ '${loop.index}' -eq 7 ]"
			case "times":
				loop.Times = 8
			}
			workflow := &Workflow{
				SchemaVersion: SchemaVersion, Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(),
				Steps: []Step{{ID: "collect", Loop: loop}},
			}
			e.graph = NewDependencyGraph(workflow)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan struct{})
			inconsistent := make(chan string, 1)
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					// Parallel branches can persist this same shared state at
					// any point during another loop's iteration settlement.
					e.stateMu.RLock()
					checkpoint := e.state.ForeachState["collect"]
					completed, outputs := len(checkpoint.CompletedIterationIDs), len(checkpoint.CollectedOutputs)
					e.stateMu.RUnlock()
					if completed != outputs {
						inconsistent <- fmt.Sprintf("completed=%d collected=%d", completed, outputs)
						return
					}
					runtime.Gosched()
				}
			}()
			result := e.loopExec.ExecuteLoop(ctx, &workflow.Steps[0], workflow)
			cancel()
			<-done
			select {
			case mismatch := <-inconsistent:
				t.Errorf("parallel checkpoint could lose a completed iteration's output: %s", mismatch)
			default:
			}
			if result.Status != wantStatus || result.Iterations != 8 || len(result.Collected) != 8 {
				t.Fatalf("loop did not retain all outputs: %+v", result)
			}
			checkpoint, err := LoadState(e.config.ProjectDir, e.state.RunID)
			if err != nil {
				t.Fatal(err)
			}
			progress := checkpoint.ForeachState["collect"]
			if len(progress.CompletedIterationIDs) != 8 || len(progress.CollectedOutputs) != 8 {
				t.Fatalf("durable iteration/output mismatch: %+v", progress)
			}
			for _, value := range progress.CollectedOutputs {
				if value != "value" {
					t.Fatalf("collected value changed: %#v", value)
				}
			}
			if data, err := os.ReadFile(filepath.Join(e.config.ProjectDir, "bodies")); err != nil || strings.Count(string(data), "\n") != 8 {
				t.Fatalf("body count changed while checkpointing outputs: %q (%v)", data, err)
			}
		})
	}
}

func TestUntilResumeDryRunRetainsIterationBindings(t *testing.T) {
	t.Parallel()
	e := newCommandTestExecutor(t)
	e.config.DryRun = true
	step := Step{ID: "poll", Loop: &LoopConfig{
		Until: "echo ${item}-${loop.index}", MaxIterations: IntOrExpr{Value: 1},
		Steps: []Step{{ID: "body", Command: "echo body"}},
	}}
	workflow := &Workflow{Name: e.state.WorkflowID, Settings: DefaultWorkflowSettings(), Steps: []Step{step}}
	e.graph = NewDependencyGraph(workflow)
	e.beginForeachState(step.ID, 1)
	e.markForeachIterationCompleted(step.ID, 0, 1)
	result := e.loopExec.ExecuteLoop(context.Background(), &step, workflow)
	if result.Status != StatusCompleted || result.Iterations != 0 {
		t.Fatalf("dry-run resume lost the completed iteration's bindings: %+v", result)
	}
}
