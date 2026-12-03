package agent

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewParser(t *testing.T) {
	p := NewParser()
	if p == nil {
		t.Fatal("NewParser returned nil")
	}
}

func TestParserClaudeLSPRecommendationSupersedesHistory(t *testing.T) {
	const modal = "Install this LSP plugin?\n1. Yes, install\n2. Not now\n3. Never for this plugin\n4. Disable all LSP recommendations"
	for _, tc := range []struct {
		name    string
		output  string
		working bool
		idle    bool
	}{
		{name: "live menu", output: modal},
		{name: "old work and prompt", output: "✻ Working… (esc to interrupt)\n❯\n" + modal},
		{name: "old limit and tool error", output: "Rate limit exceeded\n⎿ Error: previous tool failed\n" + modal},
		{name: "old background footer", output: "❯\n⏵⏵ bypass permissions on · 1 task · ↓ to manage\n" + modal},
		{name: "resumed work", output: modal + "\n✻ Working… (esc to interrupt)\n❯", working: true},
		{name: "dismissed menu", output: modal + "\n✻ Cooked for 2s\n❯", idle: true},
		{name: "ordinary mention", output: "The menu asks Install this LSP plugin?\n✻ Working… (esc to interrupt)\n❯", working: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := NewParser().ParseWithHint(tc.output, "claude")
			if err != nil {
				t.Fatal(err)
			}
			if state.Type != AgentTypeClaudeCode || state.IsWorking != tc.working || state.IsIdle != tc.idle ||
				state.IsRateLimited || state.IsInError || state.BackgroundJobCount != 0 {
				t.Fatalf("state = %+v, want working=%v idle=%v without historical errors or jobs", state, tc.working, tc.idle)
			}
			if !tc.working && !tc.idle && (len(state.WorkIndicators) != 0 || len(state.LimitIndicators) != 0) {
				t.Errorf("live modal retained historical indicators: %+v", state)
			}
		})
	}
}

func TestParser_Parse_EmptyOutput(t *testing.T) {
	p := NewParser()
	state, err := p.Parse("")

	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if state == nil {
		t.Fatal("Parse returned nil state")
	}
	if state.Type != AgentTypeUnknown {
		t.Errorf("Expected AgentTypeUnknown for empty output, got %v", state.Type)
	}
	// Empty output should have low confidence
	if state.Confidence > 0.5 {
		t.Errorf("Expected low confidence for empty output, got %f", state.Confidence)
	}
}

func TestParser_DetectAgentType_Claude(t *testing.T) {
	p := NewParser()

	outputs := []string{
		"Claude Opus 4.5 is ready",
		"Using sonnet 3.5 for this task",
		"Haiku model loaded",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeClaudeCode {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeClaudeCode)
			}
		})
	}
}

func TestParser_DetectAgentType_Codex(t *testing.T) {
	p := NewParser()

	outputs := []string{
		"47% context left · ? for shortcuts",
		"OpenAI Codex CLI ready",
		"GPT-4 turbo model",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeCodex {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeCodex)
			}
		})
	}
}

func TestParser_DetectAgentType_Gemini(t *testing.T) {
	p := NewParser()

	outputs := []string{
		"gemini-2.0-flash-preview ready",
		"YOLO mode: ON",
		"Google AI Studio connected",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeGemini {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeGemini)
			}
		})
	}
}

func TestParser_DetectAgentType_Cursor(t *testing.T) {
	t.Parallel()
	p := NewParser()

	outputs := []string{
		"Cursor AI ready to assist",
		"cursor session started",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeCursor {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeCursor)
			}
		})
	}
}

func TestParser_DetectAgentType_Windsurf(t *testing.T) {
	t.Parallel()
	p := NewParser()

	outputs := []string{
		"Windsurf IDE connected",
		"windsurf is ready",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeWindsurf {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeWindsurf)
			}
		})
	}
}

func TestParser_DetectAgentType_Aider(t *testing.T) {
	t.Parallel()
	p := NewParser()

	outputs := []string{
		"aider chat session",
		"Aider started",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeAider {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeAider)
			}
		})
	}
}

func TestParser_DetectAgentType_Ollama(t *testing.T) {
	t.Parallel()
	p := NewParser()

	outputs := []string{
		"ollama run codellama:latest",
		"ollama> ",
		"ollama serve",
	}

	for _, output := range outputs {
		t.Run(output, func(t *testing.T) {
			t.Parallel()
			agentType := p.DetectAgentType(output)
			if agentType != AgentTypeOllama {
				t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeOllama)
			}
		})
	}
}

func TestParser_DetectAgentType_OllamaMentionDoesNotFalsePositive(t *testing.T) {
	t.Parallel()
	p := NewParser()

	output := "Can we use ollama for local inference on this task?"
	agentType := p.DetectAgentType(output)
	if agentType != AgentTypeUnknown {
		t.Errorf("DetectAgentType(%q) = %v, want %v", output, agentType, AgentTypeUnknown)
	}
}

func TestParser_Parse_RateLimited_Claude(t *testing.T) {
	p := NewParser()
	output := `Claude Opus 4.5 ready
Processing your request...
You've hit your limit. Please wait and try again later.`

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeClaudeCode)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited to be true")
	}
	if len(state.LimitIndicators) == 0 {
		t.Error("Expected LimitIndicators to be populated")
	}
	if state.GetRecommendation() != RecommendRateLimitedWait {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendRateLimitedWait)
	}
}

func TestParser_Parse_Working_CodeBlock(t *testing.T) {
	p := NewParser()
	output := `Claude Opus 4.5 ready
Let me write some code for you:
` + "```go" + `
package main

func main() {
    fmt.Println("Hello, World!")
}
` + "```"

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if !state.IsWorking {
		t.Error("Expected IsWorking to be true when code block present")
	}
	if state.GetRecommendation() != RecommendDoNotInterrupt {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendDoNotInterrupt)
	}
}

func TestParser_Parse_Idle_Claude(t *testing.T) {
	p := NewParser()
	output := `Task completed successfully.
What would you like me to do next?
Human: `

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if !state.IsIdle {
		t.Error("Expected IsIdle to be true when prompt present")
	}
	if state.IsWorking {
		t.Error("Expected IsWorking to be false when idle")
	}
	if state.GetRecommendation() != RecommendSafeToRestart {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendSafeToRestart)
	}
}

// Finished-turn idle: after a turn ends, Claude replaces the live spinner with
// a glyph-led completion line ("✻ Cooked for …") and keeps the "❯ " input box
// pinned to the BOTTOM of the screen (real layout from internal/cli/outputs/).
// The completion line is the most-recent dynamic marker, so the pane is idle
// and dispatchable. (Previously this fixture encoded the WRONG layout — an
// ACTIVE spinner above the box, expecting idle — which is exactly the dangerous
// false-idle the fix removes: an active spinner above the bottom box means the
// agent is WORKING.)
func TestParser_Parse_Idle_Claude_FinishedTurnAboveBottomBox(t *testing.T) {
	p := NewParser()
	output := "● Tests pass; changes look good.\n" +
		"\n" +
		"✻ Cooked for 1m 42s\n" +
		"\n" +
		"────────────────────────────────────────\n" +
		"❯ \n" +
		"────────────────────────────────────────\n" +
		"  ⏵⏵ bypass permissions on          ·\n"
	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true when a completion line sits above the bottom-pinned box")
	}
	if state.IsWorking {
		t.Error("Expected IsWorking=false when idle")
	}
	if state.GetRecommendation() != RecommendSafeToRestart {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendSafeToRestart)
	}
}

// REAL working layout: the active spinner renders just ABOVE the bottom-pinned
// "❯ " input box while a turn is in flight. The agent is WORKING, never idle —
// regardless of the box being below the spinner. (Previously this case was
// encoded as "spinner BELOW prompt ⇒ working", which inverted the actual TUI
// geometry.)
func TestParser_Parse_Working_Claude_SpinnerAboveBottomBox(t *testing.T) {
	p := NewParser()
	output := "● Running the integration suite now.\n" +
		"\n" +
		"✻ Monitoring 17 agents… (ctrl+c to interrupt · 15m 52s · ↓ 14.4k tokens · thought for 1s)\n" +
		"  ⎿  Tip: Ask Claude to create a todo list\n" +
		"\n" +
		"────────────────────────────────────────\n" +
		"❯ \n" +
		"────────────────────────────────────────\n" +
		"  ⏵⏵ bypass permissions on          ·\n"
	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true when an active spinner sits above the bottom box")
	}
	if state.IsIdle {
		t.Error("INVARIANT: a working pane must never be classified idle")
	}
}

// Guard: queued/prefilled text after the chevron is still an idle, dispatchable
// finished-turn state — provided no active spinner is the most-recent marker.
func TestParser_Parse_Idle_Claude_QueuedTextAfterChevron(t *testing.T) {
	p := NewParser()
	output := "● Done with the previous task.\n" +
		"\n" +
		"✻ Cooked for 12m 31s\n" +
		"\n" +
		"────────────────────────────────────────\n" +
		"❯ Continue working on your assigned bead. Use bv --robot-next if you need a new task.\n" +
		"────────────────────────────────────────\n" +
		"  ⏵⏵ bypass permissions on          ·\n"
	// Real dispatch paths always pass the tmux-tracked agent type as a hint;
	// the queued-text box carries no Claude header glyph of its own.
	state, err := p.ParseWithHint(output, AgentTypeClaudeCode)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for finished turn with queued text after the chevron")
	}
	if state.IsWorking {
		t.Error("Expected IsWorking=false when idle")
	}
}

func TestParser_Parse_Codex_ContextExtraction(t *testing.T) {
	p := NewParser()
	output := `Processing your request...
Token usage: total=150,000 input=140,000 output=10,000
47% context left · ? for shortcuts
codex> `

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if state.ContextRemaining == nil {
		t.Fatal("Expected ContextRemaining to be set")
	}
	if *state.ContextRemaining != 47.0 {
		t.Errorf("ContextRemaining = %f, want 47.0", *state.ContextRemaining)
	}
	if state.TokensUsed == nil {
		t.Fatal("Expected TokensUsed to be set")
	}
	if *state.TokensUsed != 150000 {
		t.Errorf("TokensUsed = %d, want 150000", *state.TokensUsed)
	}
}

func TestParser_ParseWithHint_NormalizesAliasHints(t *testing.T) {
	t.Parallel()

	p := NewParser()
	output := `Processing your request...
Token usage: total=150,000 input=140,000 output=10,000
47% context left · ? for shortcuts
codex> `

	state, err := p.ParseWithHint(output, AgentType(" CodEx "))
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Fatalf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if state.ContextRemaining == nil || *state.ContextRemaining != 47.0 {
		t.Fatalf("ContextRemaining = %v, want 47.0", state.ContextRemaining)
	}
	if state.TokensUsed == nil || *state.TokensUsed != 150000 {
		t.Fatalf("TokensUsed = %v, want 150000", state.TokensUsed)
	}
	if !state.IsIdle {
		t.Fatal("Expected IsIdle=true for Codex prompt with alias hint")
	}
}

func TestParser_ParseWithHint_AntigravityLiveFrames(t *testing.T) {
	p := NewParser()

	idleOutput := `Antigravity

  >

  ? for shortcuts
  Gemini 4 Neon (XHigh)`
	idle, err := p.ParseWithHint(idleOutput, AgentTypeAntigravity)
	if err != nil {
		t.Fatalf("parse idle Antigravity frame: %v", err)
	}
	if !idle.IsIdle || idle.IsWorking || idle.IsInError {
		t.Fatalf("idle Antigravity frame = %+v, want idle only", idle)
	}

	workingOutput := `Antigravity
  >
  ⠹ Analyzing repository
  esc to cancel
  Gemini 4 Neon (XHigh)`
	working, err := p.ParseWithHint(workingOutput, AgentTypeAntigravity)
	if err != nil {
		t.Fatalf("parse working Antigravity frame: %v", err)
	}
	if !working.IsWorking || working.IsIdle || working.IsInError {
		t.Fatalf("working Antigravity frame = %+v, want working only", working)
	}
}

func TestParser_AntigravityQuotaRecoveryRequiresNewForegroundWork(t *testing.T) {
	const work = "esc to cancel       auto · Gemini 4 Neon · xhigh\n"
	for _, tc := range []struct {
		name string
		text string
		rate bool
	}{
		{"recovered", "Quota exceeded\n● Running command\n" + work, false},
		{"new limit", work + "Quota exceeded\n", true},
		{"background only", "Quota exceeded\n? for shortcuts · 1 task(s) · /tasks\n", true},
		{"background transcript prose", "The rate limit configuration and capacity look correct; try again after the review.\n>\n? for shortcuts · 1 task(s) · /tasks\n", false},
		{"background tool quota", "● Ran 2 commands\n  Quota exceeded\n>\n? for shortcuts · 1 task(s) · /tasks\n", false},
		{"background api wall", "[API Error: 429 RESOURCE_EXHAUSTED: retry in 60s]\n>\n? for shortcuts · 1 task(s) · /tasks\n", true},
		{"background ownerless wall after tool", "● Ran 1 command\n  docs mention rate limit\nQuota exceeded\n>\n? for shortcuts · 1 task(s) · /tasks\n", true},
		{"new idle frame", "Quota exceeded\n" + work + ">\n? for shortcuts · 0 task(s) · /tasks\n", true},
		{"exited", "Quota exceeded\n" + work + "user@host:~/demo$ ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := NewParser().ParseWithHint(tc.text, AgentTypeAntigravity)
			if err != nil {
				t.Fatal(err)
			}
			if state.IsRateLimited != tc.rate {
				t.Fatalf("rate_limited = %v, want %v: %+v", state.IsRateLimited, tc.rate, state)
			}
			if !tc.rate && (!state.IsWorking || state.IsIdle) {
				t.Fatalf("live work was not preserved: %+v", state)
			}
			if !tc.rate && len(state.LimitIndicators) != 0 {
				t.Fatalf("historical limit indicators survived the live frame: %+v", state.LimitIndicators)
			}
		})
	}
}

func TestParser_Parse_Codex_LowContext(t *testing.T) {
	p := NewParser()
	output := `Some work done...
10% context left · ? for shortcuts
codex> `

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if state.ContextRemaining == nil {
		t.Fatal("Expected ContextRemaining to be set")
	}
	if *state.ContextRemaining != 10.0 {
		t.Errorf("ContextRemaining = %f, want 10.0", *state.ContextRemaining)
	}
	if !state.IsContextLow {
		t.Error("Expected IsContextLow to be true (10% < 20% threshold)")
	}
}

func TestParser_Parse_Gemini_Memory(t *testing.T) {
	p := NewParser()
	output := `gemini-2.0-flash-preview /model | 396.8 MB
Processing request...`

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if state.Type != AgentTypeGemini {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeGemini)
	}
	if state.MemoryMB == nil {
		t.Fatal("Expected MemoryMB to be set")
	}
	if *state.MemoryMB != 396.8 {
		t.Errorf("MemoryMB = %f, want 396.8", *state.MemoryMB)
	}
}

func TestParser_Parse_WorkingWithLowContext(t *testing.T) {
	p := NewParser()
	// Realistic Codex output when actively working with low context.
	// The "? for shortcuts" status line is pushed up by several lines of output,
	// so it should NOT be in the last 5 lines that we check for idle detection.
	output := `5% context left · ? for shortcuts
This is some explanation from the agent...
And more explanation...
I'll write some code now.
Writing to file.go...
` + "```go" + `
func example() {}
` + "```"

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if !state.IsWorking {
		t.Error("Expected IsWorking to be true")
	}
	if !state.IsContextLow {
		t.Error("Expected IsContextLow to be true")
	}
	if state.GetRecommendation() != RecommendContextLowContinue {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendContextLowContinue)
	}
}

func TestParser_Parse_ANSIStripping(t *testing.T) {
	p := NewParser()
	// Include ANSI color codes
	output := "\x1b[32mClaude Opus 4.5 ready\x1b[0m\n\x1b[1;31mYou've hit your limit\x1b[0m"

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	// Should still detect patterns after stripping ANSI
	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v (ANSI codes should be stripped)", state.Type, AgentTypeClaudeCode)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited to be true (pattern should match after ANSI stripping)")
	}
}

func TestParser_Parse_RawSample(t *testing.T) {
	p := &parserImpl{config: ParserConfig{
		ContextLowThreshold: 20.0,
		SampleLength:        50,
	}}

	// Create output longer than sample length
	output := strings.Repeat("x", 100)
	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if len(state.RawSample) != 50 {
		t.Errorf("RawSample length = %d, want 50", len(state.RawSample))
	}
}

func TestParser_Parse_ConfidenceScores(t *testing.T) {
	tests := []struct {
		name          string
		output        string
		minConfidence float64
		maxConfidence float64
	}{
		{
			name:          "empty output has low confidence",
			output:        "",
			minConfidence: 0.0,
			maxConfidence: 0.3,
		},
		{
			name:          "codex with percentage has high confidence",
			output:        "OpenAI Codex\n47% context left · ? for shortcuts\ncodex> ",
			minConfidence: 0.7,
			maxConfidence: 1.0,
		},
		{
			name:          "rate limited has boosted confidence",
			output:        "Claude Opus 4.5\nYou've hit your limit",
			minConfidence: 0.6,
			maxConfidence: 1.0,
		},
	}

	p := NewParser()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, err := p.Parse(tt.output)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}

			if state.Confidence < tt.minConfidence || state.Confidence > tt.maxConfidence {
				t.Errorf("Confidence = %f, want [%f, %f]",
					state.Confidence, tt.minConfidence, tt.maxConfidence)
			}
		})
	}
}

func TestParser_Parse_ErrorDetection(t *testing.T) {
	p := NewParser()
	output := `Claude Opus 4.5 ready
error: permission denied accessing /etc/passwd
Fatal: cannot continue`

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if !state.IsInError {
		t.Error("Expected IsInError to be true")
	}
	if state.GetRecommendation() != RecommendErrorState {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendErrorState)
	}
}

func TestParser_Parse_FileOperations(t *testing.T) {
	operations := []string{
		"Writing to internal/api/handler.go",
		"Created new file test.go",
		"Modified config.yaml",
		"Reading package.json",
		"Searching for pattern",
		"Running go test ./...",
	}

	p := NewParser()
	for _, op := range operations {
		t.Run(op, func(t *testing.T) {
			output := "Claude Opus 4.5\n" + op
			state, err := p.Parse(output)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}

			if !state.IsWorking {
				t.Errorf("Expected IsWorking for %q", op)
			}
		})
	}
}

// NOTE: TestMinInt was removed because the minInt function doesn't exist.
// Go 1.21+ has a built-in min function which should be used instead.

// ============================================================================
// File-based tests using real output samples from testdata/
// ============================================================================

// loadTestData loads a test file from the testdata directory.
func loadTestData(t *testing.T, filename string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", filename))
	if err != nil {
		t.Fatalf("Failed to load test data %s: %v", filename, err)
	}
	return string(data)
}

func TestParser_FileData_ClaudeCode_Working(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cc_working.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeClaudeCode)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Claude Code")
	}
	if state.IsIdle {
		t.Error("Expected IsIdle=false for active Claude Code")
	}
	if state.GetRecommendation() != RecommendDoNotInterrupt {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendDoNotInterrupt)
	}
}

func TestParser_FileData_ClaudeCode_Idle(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cc_idle.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeClaudeCode)
	}
	// Note: This output ends with a question but no explicit prompt marker
	// The parser may detect this as either idle or unknown depending on heuristics
}

func TestParser_FileData_ClaudeCode_RateLimit(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cc_ratelimit.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeClaudeCode)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
	if state.GetRecommendation() != RecommendRateLimitedWait {
		t.Errorf("Recommendation = %v, want %v", state.GetRecommendation(), RecommendRateLimitedWait)
	}
}

func TestParser_FileData_ClaudeCode_LowContext(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cc_lowcontext.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeClaudeCode {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeClaudeCode)
	}
	if !state.IsContextLow {
		t.Error("Expected IsContextLow=true for conversation warning")
	}
}

func TestParser_FileData_Codex_Working(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cod_working.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Codex")
	}
	// Should extract token usage
	if state.TokensUsed == nil {
		t.Error("Expected TokensUsed to be set")
	} else if *state.TokensUsed != 85432 {
		t.Errorf("TokensUsed = %d, want 85432", *state.TokensUsed)
	}
}

func TestParser_FileData_Codex_Idle(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cod_idle.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if state.ContextRemaining == nil {
		t.Fatal("Expected ContextRemaining to be set for Codex")
	}
	if *state.ContextRemaining != 47.0 {
		t.Errorf("ContextRemaining = %.1f, want 47.0", *state.ContextRemaining)
	}
	if state.TokensUsed == nil {
		t.Error("Expected TokensUsed to be set")
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Codex at prompt")
	}
}

func TestParser_Parse_Codex_ChevronPromptIdle(t *testing.T) {
	p := NewParser()
	output := `OpenAI Codex CLI v1.2.3

Done reviewing the current implementation.
Token usage: total=85,432 input=80,001 output=5,431
72% context left · ? for shortcuts
› Write tests for @internal/agent/patterns.go`

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Codex chevron prompt")
	}
	if state.IsWorking {
		t.Error("Expected IsWorking=false when Codex is waiting at chevron prompt")
	}
	if state.ContextRemaining == nil {
		t.Fatal("Expected ContextRemaining to be set for Codex chevron prompt")
	}
	if *state.ContextRemaining != 72.0 {
		t.Errorf("ContextRemaining = %.1f, want 72.0", *state.ContextRemaining)
	}
}

func TestParser_FileData_Codex_RateLimit(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "cod_ratelimit.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeCodex {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCodex)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
}

func TestParser_FileData_Gemini_Working(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "gmi_working.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeGemini {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeGemini)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Gemini")
	}
	// Should extract memory
	if state.MemoryMB == nil {
		t.Error("Expected MemoryMB to be set")
	} else if *state.MemoryMB != 256.4 {
		t.Errorf("MemoryMB = %.1f, want 256.4", *state.MemoryMB)
	}
}

func TestParser_FileData_Gemini_Idle(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "gmi_idle.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeGemini {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeGemini)
	}
	if state.MemoryMB == nil {
		t.Error("Expected MemoryMB to be set")
	} else if *state.MemoryMB != 396.8 {
		t.Errorf("MemoryMB = %.1f, want 396.8", *state.MemoryMB)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Gemini at prompt")
	}
}

func TestParser_FileData_Gemini_YOLO(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "gmi_yolo.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeGemini {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeGemini)
	}
	// Test data shows deployment is complete and agent is at gemini> prompt.
	// The agent WAS working but is now idle, waiting for next command.
	// YOLO mode only affects auto-approval behavior, not working/idle detection.
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for completed deployment at gemini> prompt")
	}
}

func TestParser_FileData_Gemini_RateLimit(t *testing.T) {
	p := NewParser()
	output := loadTestData(t, "gmi_ratelimit.txt")

	state, err := p.Parse(output)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if state.Type != AgentTypeGemini {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeGemini)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
}

// TestParser_FileData_AllFiles verifies all testdata files can be parsed without error.
func TestParser_FileData_AllFiles(t *testing.T) {
	files := []string{
		"cc_working.txt",
		"cc_idle.txt",
		"cc_ratelimit.txt",
		"cc_lowcontext.txt",
		"cod_working.txt",
		"cod_idle.txt",
		"cod_ratelimit.txt",
		"gmi_working.txt",
		"gmi_idle.txt",
		"gmi_yolo.txt",
		"gmi_ratelimit.txt",
	}

	p := NewParser()
	for _, file := range files {
		t.Run(file, func(t *testing.T) {
			output := loadTestData(t, file)
			state, err := p.Parse(output)
			if err != nil {
				t.Errorf("Parse failed for %s: %v", file, err)
			}
			if state == nil {
				t.Fatalf("Parse returned nil state for %s", file)
			}
			// Every file should produce some type detection
			if state.Confidence == 0 {
				t.Errorf("Confidence is 0 for %s, expected some confidence", file)
			}
		})
	}
}

// =============================================================================
// Cursor / Windsurf / Aider state detection via ParseWithHint
// =============================================================================

func TestParser_ParseWithHint_Cursor_Working(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Analyzing your codebase...\nwriting to src/main.ts"

	state, err := p.ParseWithHint(output, AgentTypeCursor)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if state.Type != AgentTypeCursor {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeCursor)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Cursor")
	}
	if len(state.WorkIndicators) == 0 {
		t.Error("Expected WorkIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Cursor_Idle(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Done editing.\ncursor> "

	state, err := p.ParseWithHint(output, AgentTypeCursor)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Cursor at prompt")
	}
	if state.IsWorking {
		t.Error("Expected IsWorking=false when idle")
	}
}

func TestParser_ParseWithHint_Cursor_RateLimited(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Processing...\nError: rate limit exceeded. Please wait."

	state, err := p.ParseWithHint(output, AgentTypeCursor)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
	if len(state.LimitIndicators) == 0 {
		t.Error("Expected LimitIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Cursor_Error(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "error: could not connect to server\nfailed: timeout"

	state, err := p.ParseWithHint(output, AgentTypeCursor)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsInError {
		t.Error("Expected IsInError=true")
	}
}

func TestParser_ParseWithHint_Windsurf_Working(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Generating code...\nsearching for references"

	state, err := p.ParseWithHint(output, AgentTypeWindsurf)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if state.Type != AgentTypeWindsurf {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeWindsurf)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Windsurf")
	}
	if len(state.WorkIndicators) == 0 {
		t.Error("Expected WorkIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Windsurf_Idle(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Completed task.\nwindsurf> "

	state, err := p.ParseWithHint(output, AgentTypeWindsurf)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Windsurf at prompt")
	}
}

func TestParser_ParseWithHint_Windsurf_RateLimited(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Querying model...\ntoo many requests, please try again"

	state, err := p.ParseWithHint(output, AgentTypeWindsurf)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
	if len(state.LimitIndicators) == 0 {
		t.Error("Expected LimitIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Windsurf_Error(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "exception: unexpected null pointer"

	state, err := p.ParseWithHint(output, AgentTypeWindsurf)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsInError {
		t.Error("Expected IsInError=true")
	}
}

func TestParser_ParseWithHint_Aider_Working(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Applied edit to src/main.py\ncommitting changes\nrepo-map updated"

	state, err := p.ParseWithHint(output, AgentTypeAider)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if state.Type != AgentTypeAider {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeAider)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true for active Aider")
	}
	if len(state.WorkIndicators) == 0 {
		t.Error("Expected WorkIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Aider_Idle(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Changes applied.\naider> "

	state, err := p.ParseWithHint(output, AgentTypeAider)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true for Aider at prompt")
	}
}

func TestParser_ParseWithHint_Aider_RateLimited(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Sending to model...\nquota exceeded, please wait"

	state, err := p.ParseWithHint(output, AgentTypeAider)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
	if len(state.LimitIndicators) == 0 {
		t.Error("Expected LimitIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Aider_Error(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "failed: could not apply patch"

	state, err := p.ParseWithHint(output, AgentTypeAider)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsInError {
		t.Error("Expected IsInError=true")
	}
}

// =============================================================================
// Unknown agent type: collect indicators fall through default branches
// =============================================================================

func TestParser_ParseWithHint_Ollama_RateLimited(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "rate limit exceeded. Please wait and try again later."

	state, err := p.ParseWithHint(output, AgentTypeOllama)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if state.Type != AgentTypeOllama {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeOllama)
	}
	if !state.IsRateLimited {
		t.Error("Expected IsRateLimited=true")
	}
	if len(state.LimitIndicators) == 0 {
		t.Error("Expected LimitIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Ollama_Working(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "writing to main.go\n" + "```go\npackage main\n```"

	state, err := p.ParseWithHint(output, AgentTypeOllama)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if state.Type != AgentTypeOllama {
		t.Errorf("Type = %v, want %v", state.Type, AgentTypeOllama)
	}
	if !state.IsWorking {
		t.Error("Expected IsWorking=true")
	}
	if len(state.WorkIndicators) == 0 {
		t.Error("Expected WorkIndicators to be populated")
	}
}

func TestParser_ParseWithHint_Ollama_Idle(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "Done.\n> "

	state, err := p.ParseWithHint(output, AgentTypeOllama)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsIdle {
		t.Error("Expected IsIdle=true via default branch")
	}
}

func TestParser_ParseWithHint_Ollama_Error(t *testing.T) {
	t.Parallel()
	p := NewParser()
	output := "error: something broke\nfatal crash"

	state, err := p.ParseWithHint(output, AgentTypeOllama)
	if err != nil {
		t.Fatalf("ParseWithHint error: %v", err)
	}
	if !state.IsInError {
		t.Error("Expected IsInError=true for Ollama")
	}
}

func TestParser_CalculateConfidence_Clamping(t *testing.T) {
	t.Parallel()
	p := NewParser().(*parserImpl)

	t.Run("clamps above 1.0", func(t *testing.T) {
		t.Parallel()
		// Stack many boosts: ContextRemaining + TokensUsed + 3 indicators + LimitIndicators
		state := &AgentState{
			Type:             AgentTypeCodex,
			ContextRemaining: floatPtr(47.0),
			TokensUsed:       intPtr(100000),
			WorkIndicators:   []string{"a", "b", "c", "d"},
			LimitIndicators:  []string{"rate limit"},
		}
		conf := p.calculateConfidence(state)
		if conf > 1.0 {
			t.Errorf("confidence = %f, want <= 1.0", conf)
		}
		if conf != 1.0 {
			t.Errorf("confidence = %f, want exactly 1.0 (clamped)", conf)
		}
	})

	t.Run("clamps below 0.0", func(t *testing.T) {
		t.Parallel()
		// Unknown type (-0.3) + working+idle conflict (-0.2) = 0.5-0.3-0.2 = 0.0
		// But we can't get below 0 easily since base is 0.5 and max penalty is -0.5
		// Actually 0.5 - 0.3 - 0.2 = 0.0, not negative.
		// Need to find a way to go negative... base 0.5, unknown -0.3, conflict -0.2 = 0.0 exactly
		state := &AgentState{
			Type:      AgentTypeUnknown,
			IsWorking: true,
			IsIdle:    true,
		}
		conf := p.calculateConfidence(state)
		if conf < 0.0 {
			t.Errorf("confidence = %f, want >= 0.0", conf)
		}
	})

	t.Run("working+idle conflict penalty", func(t *testing.T) {
		t.Parallel()
		// Known type + working + idle should get -0.2 penalty
		state := &AgentState{
			Type:      AgentTypeClaudeCode,
			IsWorking: true,
			IsIdle:    true,
		}
		conf := p.calculateConfidence(state)
		// Base 0.5, no unknown penalty, conflict -0.2 = 0.3
		if conf != 0.3 {
			t.Errorf("confidence = %f, want 0.3 (conflict penalty)", conf)
		}
	})
}

// Test real-world-like outputs
func TestParser_RealWorldScenarios(t *testing.T) {
	p := NewParser()

	tests := []struct {
		name        string
		output      string
		wantType    AgentType
		wantWorking bool
		wantIdle    bool
		wantLimited bool
	}{
		{
			name: "claude writing file",
			output: `Claude Opus 4.5 ready
I'll help you create that function.
Writing to internal/util/helper.go
` + "```go" + `
package util

func Helper() string {
    return "hello"
}
` + "```" + `
Done!`,
			wantType:    AgentTypeClaudeCode,
			wantWorking: true,
			wantIdle:    false,
			wantLimited: false,
		},
		{
			name: "codex waiting for input",
			output: `Completed refactoring.
Token usage: total=50,000 input=45,000 output=5,000
72% context left · ? for shortcuts
codex> `,
			wantType:    AgentTypeCodex,
			wantWorking: false,
			wantIdle:    true,
			wantLimited: false,
		},
		{
			name: "gemini rate limited",
			output: `gemini-2.0-flash-preview ready
Processing...
Error: quota exceeded. Please try again in 1 minute.`,
			wantType:    AgentTypeGemini,
			wantWorking: false,
			wantIdle:    false,
			wantLimited: true,
		},
		{
			name: "cursor working on code",
			output: "Cursor AI session\nanalyzing your request\n" +
				"```typescript\nconst x = 1;\n```",
			wantType:    AgentTypeCursor,
			wantWorking: true,
			wantIdle:    false,
			wantLimited: false,
		},
		{
			name:        "windsurf idle at prompt",
			output:      "Windsurf IDE connected\nDone.\nwindsurf> ",
			wantType:    AgentTypeWindsurf,
			wantWorking: false,
			wantIdle:    true,
			wantLimited: false,
		},
		{
			name:        "aider committing changes",
			output:      "aider chat started\napplied edit to main.py\ncommitting",
			wantType:    AgentTypeAider,
			wantWorking: true,
			wantIdle:    false,
			wantLimited: false,
		},
		{
			name: "gemini thinking",
			output: `gemini-2.0-flash-preview
I am thinking about the best way to solve this...
Here is a plan:
1. First step
2. Second step`,
			wantType:    AgentTypeGemini,
			wantWorking: true,
			wantIdle:    false,
			wantLimited: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, err := p.Parse(tt.output)
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}

			if state.Type != tt.wantType {
				t.Errorf("Type = %v, want %v", state.Type, tt.wantType)
			}
			if state.IsWorking != tt.wantWorking {
				t.Errorf("IsWorking = %v, want %v", state.IsWorking, tt.wantWorking)
			}
			if state.IsIdle != tt.wantIdle {
				t.Errorf("IsIdle = %v, want %v", state.IsIdle, tt.wantIdle)
			}
			if state.IsRateLimited != tt.wantLimited {
				t.Errorf("IsRateLimited = %v, want %v", state.IsRateLimited, tt.wantLimited)
			}
		})
	}
}

// stripCaptureHeader removes the fixed preamble that internal/cli/outputs/*.txt
// capture files carry (session/pane metadata between two "═══" rules) so the
// body fed to detection matches a raw tmux capture.
func stripCaptureHeader(s string) string {
	const rule = "═══════════════════════════════════════════════════════════════\n"
	idx := strings.Index(s, rule+"\n")
	if idx >= 0 {
		rest := s[idx+1:]
		if j := strings.Index(rest, rule); j >= 0 {
			return rest[j:]
		}
	}
	return s
}

// TestClaudeActivelyWorking_RealCaptures pins the working/idle classifier to the
// REAL Claude Code layout taken from internal/cli/outputs/ captures: the "❯ "
// input box is pinned to the BOTTOM of the screen, the live spinner renders just
// ABOVE it while a turn is in flight, and a finished turn replaces the spinner
// with a glyph-led completion line. These captures are the ground truth the
// heuristics in patterns.go were derived from.
func TestClaudeActivelyWorking_RealCaptures(t *testing.T) {
	cases := []struct {
		file     string
		wantWork bool
		wantIdle bool
		desc     string
	}{
		{
			file:     "claude_working_monitor.txt",
			wantWork: true, wantIdle: false,
			desc: "active monitoring spinner above the bottom box is working",
		},
		{
			file:     "claude_working_compacting.txt",
			wantWork: true, wantIdle: false,
			desc: "active compacting spinner above the bottom box is working",
		},
		{
			file:     "claude_idle_completed.txt",
			wantWork: false, wantIdle: true,
			desc: "completion line is the most-recent dynamic marker and is idle",
		},
	}

	base := "testdata"
	p := NewParser()
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(base, c.file))
			if err != nil {
				t.Fatalf("read %s: %v", c.file, err)
			}
			body := stripCaptureHeader(string(raw))

			if got := ClaudeActivelyWorking(body, 0); got != c.wantWork {
				t.Errorf("ClaudeActivelyWorking = %v, want %v (%s)", got, c.wantWork, c.desc)
			}

			st, err := p.ParseWithHint(body, AgentTypeClaudeCode)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if st.IsWorking != c.wantWork {
				t.Errorf("IsWorking = %v, want %v (%s)", st.IsWorking, c.wantWork, c.desc)
			}
			if st.IsIdle != c.wantIdle {
				t.Errorf("IsIdle = %v, want %v (%s)", st.IsIdle, c.wantIdle, c.desc)
			}
			if c.wantWork && st.IsIdle {
				t.Errorf("INVARIANT VIOLATION: working pane classified idle (%s)", c.desc)
			}
		})
	}
}

// TestClaudeActivelyWorking exercises the shared working/idle classifier
// directly against the real Claude Code TUI layout: spinner ABOVE the
// bottom-pinned input box while a turn is in flight; a glyph-led completion line
// or "new task?" footer once the turn ends.
func TestClaudeActivelyWorking(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name:   "empty output is not working",
			output: "",
			want:   false,
		},
		{
			name: "active spinner above bottom box is working",
			output: "✻ Monitoring 17 agents… (ctrl+c to interrupt · 15m 52s · thought for 1s)\n" +
				"────────────\n❯ \n────────────\n  ⏵⏵ bypass permissions on\n",
			want: true,
		},
		{
			name: "compacting spinner is working",
			output: "✻ Compacting conversation… (ctrl+c to interrupt · 17m 50s · thought for 3s)\n" +
				"────────────\n❯ \n────────────\n",
			want: true,
		},
		{
			name:   "completion line above box is not working (finished turn)",
			output: "✻ Cooked for 1m 42s\n────────────\n❯ \n────────────\n",
			want:   false,
		},
		{
			name:   "baked completion line is not working",
			output: "✻ Baked for 44m 28s\n────────────\n❯ \n────────────\n",
			want:   false,
		},
		{
			name: "completion line AFTER a spinner wins (turn ended) ⇒ not working",
			output: "✻ Whirlpooling… (ctrl+c to interrupt · 2m 44s · thinking)\n" +
				"● final summary\n" +
				"✻ Cooked for 3m 1s\n────────────\n❯ \n",
			want: false,
		},
		{
			name: "spinner AFTER a completion line (new turn started) ⇒ working",
			output: "✻ Cooked for 3m 1s\n" +
				"● starting next step\n" +
				"✻ Churning… (ctrl+c to interrupt · 4s)\n────────────\n❯ \n",
			want: true,
		},
		{
			name: "terminal error AFTER a spinner wins ⇒ not working",
			output: "· Germinating… (5m 56s)\n" +
				"  ⎿ \u00a0Error: Exit code 1\n" +
				"     command failed\n────────────\n❯ \n",
			want: false,
		},
		{
			name: "spinner AFTER older error starts new work",
			output: "  ⎿ \u00a0Error: Exit code 1\n" +
				"· Germinating… (5m 56s)\n────────────\n❯ \n",
			want: true,
		},
		{
			name: "completion AFTER recovered error ends turn",
			output: "  ⎿ \u00a0Error: Exit code 1\n" +
				"· Germinating… (5m 56s)\n" +
				"✻ Churned for 5s\n────────────\n❯ \n",
			want: false,
		},
		{
			name: "queued compose text containing Error does not stop spinner",
			output: "· Germinating… (5m 56s)\n" +
				"────────────\n❯ Fix Error: handling in robot tail\n────────────\n",
			want: true,
		},
		{
			name: "queued compose text containing new task does not stop spinner",
			output: "· Germinating… (5m 56s)\n" +
				"────────────\n❯ Pick a new task? after this\n────────────\n",
			want: true,
		},
		{
			name: "spinner label containing Error does not stop itself",
			output: "· Repairing Error: handling… (5m 56s)\n" +
				"────────────\n❯ \n────────────\n",
			want: true,
		},
		{
			name:   "new task footer is a turn-ended marker ⇒ not working",
			output: "✻ Brewing… (ctrl+c to interrupt · 9s)\nnew task? /clear to save 12.3k tokens\n❯ \n",
			want:   false,
		},
		{
			name:   "thought for prose annotation alone is not a completion verb match",
			output: "● I thought for 14s about the design.\n❯ \n────────────\n",
			want:   false,
		},
		{
			name:   "bare idle box with no spinner is not working",
			output: "● All done.\n────────────\n❯ \n────────────\n  ⏵⏵ bypass permissions on\n",
			want:   false,
		},
		{
			name: "esc to interrupt footer alone signals in-flight work",
			output: "● calling a tool\n" +
				"  esc to interrupt\n────────────\n❯ \n",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClaudeActivelyWorking(tt.output, 0); got != tt.want {
				t.Errorf("ClaudeActivelyWorking() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaudeTimeoutBudgetAnnotationIsNotError(t *testing.T) {
	output := "  ⎿  === all_simple_paths_mark_ab\n" +
		"     (2m 9s · timeout 9m 30s)\n" +
		"· Germinating… (5m 56s)\n" +
		"────────────\n❯ \n────────────\n" +
		"  ⏵⏵ bypass permissions on\n"

	state, err := NewParser().ParseWithHint(output, AgentTypeClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	if state.IsInError {
		t.Fatalf("timeout budget annotation marked as error: %+v", state)
	}
	if !state.IsWorking || state.IsIdle {
		t.Fatalf("live timeout-budget frame state = %+v, want working", state)
	}
	if got := state.GetRecommendation(); got != RecommendDoNotInterrupt {
		t.Fatalf("recommendation = %q, want %q", got, RecommendDoNotInterrupt)
	}
}

func TestClaudeRecoveredErrorAfterCompletionIsIdle(t *testing.T) {
	for _, errorLine := range []string{
		"  ⎿ \u00a0Error: Exit code 1",
		"  ⎿ \u00a0Error: connection refused",
	} {
		output := errorLine + "\n" +
			"· Germinating… (5m 56s)\n" +
			"✻ Churned for 5s\n" +
			"────────────\n❯ \n────────────\n"

		state, err := NewParser().ParseWithHint(output, AgentTypeClaudeCode)
		if err != nil {
			t.Fatal(err)
		}
		if state.IsInError || state.IsWorking || !state.IsIdle {
			t.Fatalf("recovered Claude turn state = %+v, want idle without error", state)
		}
		if got := state.GetRecommendation(); got != RecommendSafeToRestart {
			t.Fatalf("recommendation = %q, want %q", got, RecommendSafeToRestart)
		}
	}
}

// TestClaudeActivelyWorking_NeverFalseIdleInvariant is an explicit guard that a
// genuinely-working pane (active spinner is the most-recent dynamic marker) is
// NEVER classified idle by the parser. False-idle is the dangerous failure: it
// would let a dispatcher inject a second bead into a busy agent.
func TestClaudeActivelyWorking_NeverFalseIdleInvariant(t *testing.T) {
	workingSamples := []string{
		"✻ Monitoring 17 agents… (ctrl+c to interrupt · 15m 52s · thought for 1s)\n────────────\n❯ \n────────────\n",
		"✻ Implementing real token counting for S2P… (ctrl+c to interrupt · 15m 25s · thinking)\n────────────\n❯ \n",
		"● calling a tool\n  esc to interrupt\n────────────\n❯ queued follow up text\n",
	}
	p := NewParser()
	for i, s := range workingSamples {
		st, err := p.ParseWithHint(s, AgentTypeClaudeCode)
		if err != nil {
			t.Fatalf("sample %d: parse: %v", i, err)
		}
		if !ClaudeActivelyWorking(s, 0) {
			t.Errorf("sample %d: expected ClaudeActivelyWorking=true", i)
		}
		if st.IsIdle {
			t.Errorf("sample %d: INVARIANT VIOLATION — working pane classified idle", i)
		}
		if !st.IsWorking {
			t.Errorf("sample %d: expected IsWorking=true", i)
		}
	}
}

// TestClaudeCompletionLine_AccentedVerb guards the Fix-3 widening of the
// completion-verb class from ASCII `[A-Z][a-z]+` to Unicode `\p{Lu}\p{Ll}+`.
// Claude's whimsical spinner verbs include accented forms ("Sautéed"); the é
// falls outside `[a-z]` and previously broke turn-ended recognition, leaving a
// stale active spinner higher in the capture unsuppressed so the pane was
// misclassified as still WORKING (an idle agent withheld from dispatch).
func TestClaudeCompletionLine_AccentedVerb(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		wantWorking bool
	}{
		{
			name:        "accented completion verb alone is a turn-ended marker (idle)",
			output:      "✻ Sautéed for 36s\n────────────\n❯ \n────────────\n",
			wantWorking: false,
		},
		{
			name:        "another accented verb (Flambéed) is turn-ended",
			output:      "✻ Flambéed for 1m 12s\n────────────\n❯ \n",
			wantWorking: false,
		},
		{
			name: "accented completion line AFTER a spinner wins (turn ended) ⇒ not working",
			output: "✻ Whirlpooling… (ctrl+c to interrupt · 2m 44s · thinking)\n" +
				"● final summary\n" +
				"✻ Sautéed for 3m 1s\n────────────\n❯ \n",
			wantWorking: false,
		},
		{
			name:        "plain ASCII completion verb still works (no regression)",
			output:      "✻ Cooked for 1m 42s\n────────────\n❯ \n",
			wantWorking: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClaudeActivelyWorking(tt.output, 0); got != tt.wantWorking {
				t.Errorf("ClaudeActivelyWorking() = %v, want %v", got, tt.wantWorking)
			}
			// The accented completion line must be recognized as a turn-ended
			// marker directly.
			if !claudeIsCompletionLine("✻ Sautéed for 36s") {
				t.Errorf("claudeIsCompletionLine failed to recognize accented verb")
			}
		})
	}
}

// Current Claude Code ends a turn with "· done <time>" and "· N shell(s) still
// running" after the duration; every completion line in a live swarm carried
// them (2026-10). Unrecognized, a stale spinner above the line kept the pane
// WORKING and a failed tool call above it read as a terminal error.
func TestClaudeCompletionLine_DoneAndShellSuffixes(t *testing.T) {
	for _, line := range []string{
		"✻ Crunched for 10s · done 11:09 PM · 1 shell still running",
		"✻ Worked for 42s · done 9:03 AM",
		"✻ Cogitated for 3m 12s · done 11:40 PM · 2 shells still running",
		"  ✻ Sautéed for 8s · done 10:58 PM",
	} {
		if !claudeIsCompletionLine(line) {
			t.Errorf("claudeIsCompletionLine(%q) = false, want a turn-ended marker", line)
		}
	}
	for _, line := range []string{
		"✻ Crunching… (12s · ↓ 1.2k tokens · esc to interrupt)",
		"✻ Whirlpooling… (ctrl+c to interrupt · 2m 44s · thinking)",
		"● The suite ran for 10s · done",
		"  thought for 14s · done",
	} {
		if claudeIsCompletionLine(line) {
			t.Errorf("claudeIsCompletionLine(%q) = true, want no turn-ended marker", line)
		}
	}

	stale := "✻ Whirlpooling… (ctrl+c to interrupt · 2m 44s · thinking)\n" +
		"● Summary of the change.\n" +
		"✻ Crunched for 10s · done 11:09 PM · 1 shell still running\n────────────\n❯ \n────────────\n"
	if ClaudeActivelyWorking(stale, 0) {
		t.Error("a suffixed completion line below a stale spinner must end the turn, not leave the pane WORKING")
	}
	toolFailure := "● Bash(pkill -f run_c7.sh; echo cleared)\n" +
		"  ⎿  Error: Exit code 144\n\n" +
		"✻ Crunched for 10s · done 11:09 PM · 1 shell still running\n────────────\n❯ \n"
	if got := DetectClaudeTurnState(toolFailure, 0); got != ClaudeTurnEnded {
		t.Errorf("DetectClaudeTurnState(failed tool call, then suffixed completion) = %v, want ClaudeTurnEnded", got)
	}
}

func TestBackgroundJobCount(t *testing.T) {
	const summary = "✻ Sautéed for 36s · done 11:09 PM · 2 shells still running"
	const management = "  ⏵⏵ bypass permissions on · 1 shell, 2 monitors · ↓ to manage"
	const mixedSummary = "✻ Worked for 5s · done 9:44 AM · 1 shell, 1 monitor still running"
	const agyModel = "? for shortcuts   auto · Gemini 4 Neon · xhigh"
	for _, tc := range []struct {
		name  string
		agent AgentType
		frame string
		count int
	}{
		{"claude shell", "claude", "❯\n1 shell · ↓ to manage", 1},
		{"claude tasks", "cc", "❯\n2 background tasks · ↓ to manage", 2},
		{"mixed kinds", "cc", "❯\n" + management, 3},
		{"management interrupt segment", "cc", "❯\n  ⏵⏵ bypass permissions on · 1 monitor · esc to interrupt · ↓ to manage", 1},
		{"mixed management interrupt segment", "cc", "❯\n  ⏵⏵ bypass permissions on · 1 shell, 2 monitors · esc to interrupt · ↓ to manage", 3},
		{"mode footer glyph variant", "cc", "❯\n▶▶ bypass permissions on · 1 shell · ↓ to manage", 1},
		{"wrapped mixed kinds", "cc", "❯\n1 shell, 2 background\ntasks · ↓ to manage", 3},
		{"new job kind", "cc", "2 test runners, 4 timers · ↓ to manage", 6},
		{"turn suffix only", "cc", summary + "\n────\n❯", 2},
		{"mixed turn suffix", "cc", mixedSummary + "\n────\n❯", 2},
		{"background task turn suffix", "cc", "✻ Worked for 5s · done 9:44 AM · 2 background tasks still running\n❯", 2},
		{"wrapped suffix", "cc", "✻ Cooked for 3s · done 4:02 PM\n· 1 shell still running\n❯", 1},
		{"wrapped mixed suffix", "cc", "✻ Worked for 5s · done 9:44 AM\n· 1 shell, 1 monitor still running\n❯", 2},
		{"wrapped background task suffix", "cc", "✻ Worked for 5s · done 9:44 AM\n· 2 background tasks still running\n❯", 2},
		{"mixed suffix count saturates", "cc", "✻ Worked for 5s · 1 shell, " + strings.Repeat("9", 40) + " monitors still running\n❯", math.MaxInt},
		{"wrapped suffix count saturates", "cc", "✻ Worked for 5s\n· 1 shell, " + strings.Repeat("9", 40) + " monitors still running\n❯", math.MaxInt},
		{"live count supersedes summary", "cc", summary + "\n❯\n" + management, 3},
		{"live count supersedes mixed summary", "cc", mixedSummary + "\n❯\n1 monitor · ↓ to manage", 1},
		{"mixed jobs finished while summary remains", "cc", mixedSummary + "\n❯\n⏵⏵ bypass permissions on", 0},
		{"jobs finished while summary remains", "cc", summary + "\n❯\n⏵⏵ bypass permissions on", 0},
		{"clean shortcut footer supersedes summary", "cc", summary + "\n❯\n? for shortcuts", 0},
		{"explicit zero supersedes summary", "cc", summary + "\n❯\n0 shells · ↓ to manage", 0},
		{"new completion", "cc", summary + "\n✻ Cooked for 4s\n❯", 0},
		{"new completion after mixed summary", "cc", mixedSummary + "\n✻ Worked for 13m 34s · done 5:09 AM\n  ⏵⏵ bypass permissions on (shift+tab to cycle)", 0},
		{"stale management", "cc", management + "\n❯\n⏵⏵ bypass permissions on", 0},
		{"clean footer after counted footer", "cc", management + "\n⏵⏵ bypass permissions on", 0},
		{"counted mode footer followed by shortcut hint", "cc", "❯\n" + management + "\n? for shortcuts", 3},
		{"clean mode redraw followed by shortcut hint clears jobs", "cc", "❯\n" + management + "\n⏵⏵ bypass permissions on\n? for shortcuts", 0},
		{"management and shortcut rows", "cc", "❯\n1 shell · ↓ to manage\n? for shortcuts", 1},
		{"codex terminal", "codex", "›\n1 background terminal running", 1},
		{"codex terminal above composer", "cod", "1 background terminal running · /ps to view · /stop to close\n\n› follow up", 1},
		{"codex working terminal", "cod", "• Working (0s • esc to interrupt) · 1 background terminal running · /ps to view…\n\n› follow up", 1},
		{"codex custom spinner", "cod", "• Estimating brief wait time (5m 41s • esc to interrupt) · 3 background terminals running\n› Ask Codex to do anything", 3},
		{"codex custom truncated spinner", "cod", "• Estimating brief wait time (5m 41s • esc to interrupt) · 3 background terminals ru…\n› Ask Codex to do anything", 3},
		{"codex ascii truncated spinner", "cod", "• Estimating brief wait time (5m 41s • esc to interrupt) · 3 background terminals ru...\n› Ask Codex to do anything", 3},
		{"codex prose bullet", "cod", "• Reported status · 1 background terminal running\n› Ask Codex to do anything", 0},
		{"codex truncated prose bullet", "cod", "• Reported status · 1 background terminal ru…\n› Ask Codex to do anything", 0},
		{"codex custom phrase without interrupt", "cod", "• Estimating brief wait time (5m 41s) · 3 background terminals ru…\n› Ask Codex to do anything", 0},
		{"codex wrapped footer", "cod", "›\n2 background terminals\nrunning · /ps to view", 2},
		{"agy task", "antigravity", ">\n1 task(s) · /tasks", 1},
		{"agy shortcut task", "agy", ">\n? for shortcuts · 1 task(s) · /tasks", 1},
		{"agy model footer", "agy", ">\n──────────────────────────────────────────────────\n" + agyModel + " · 1 task(s) · /tasks", 1},
		{"agy wide model footer", "agy", ">\n? for shortcuts                                          auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks", 1},
		{"agy live background command", "agy", ">\n● [23:18:51] npm ci --prefix scripts/watch-pr ... running\n" + agyModel + " · 1 task(s) · /tasks", 1},
		{"agy clean model footer", "agy", ">\n" + agyModel, 0},
		{"agy clean model redraw", "agy", ">\n" + agyModel + " · 1 task(s) · /tasks\n" + agyModel, 0},
		{"agy zero model footer", "agy", ">\n" + agyModel + " · 0 task(s) · /tasks", 0},
		{"agy zero model redraw", "agy", ">\n" + agyModel + " · 1 task(s) · /tasks\n" + agyModel + " · 0 task(s) · /tasks", 0},
		{"agy latest model count", "agy", ">\n" + agyModel + " · 1 task(s) · /tasks\n" + agyModel + " · 2 task(s) · /tasks", 2},
		{"agy styled model footer", "agy", ">\r\n\x1b[35m? for shortcuts\u00a0\u00a0auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks\x1b[0m", 1},
		{"agy styling", "agy", ">\n\x1b[35m3\u00a0tasks\x1b[0m · /tasks", 3},
		{"empty task list", "agy", ">\n0 tasks · /tasks", 0},
		{"exited cli", "cod", "1 background terminal running\nuser@host:~/demo$", 0},
		{"outside live tail", "agy", "1 task(s) · /tasks\n" + strings.Repeat("next line\n", 20), 0},
		{"transcript example", "cod", "1 background terminal running\nThe task has finished.\n›\n? for shortcuts", 0},
		{"prose", "cc", "I started 1 shell · ↓ to manage", 0},
		{"draft", "agy", "> investigate 2 tasks · /tasks", 0},
		{"wrong provider", "gmi", ">\n1 task(s) · /tasks", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := BackgroundJobCount(tc.frame, tc.agent, 0); got != tc.count {
				t.Errorf("count = %d, want %d", got, tc.count)
			}
			state, err := NewParser().ParseWithHint(tc.frame, tc.agent)
			if err != nil {
				t.Fatal(err)
			}
			if state.BackgroundJobCount != tc.count {
				t.Fatalf("parser count = %d, want %d", state.BackgroundJobCount, tc.count)
			}
			if tc.count > 0 && (!state.IsWorking || state.IsIdle || state.GetRecommendation() != RecommendDoNotInterrupt) {
				t.Errorf("parser exposed a pane with active background jobs to dispatch: %+v", state)
			}
		})
	}
}

// TestClaudeComposeBoxFooter_FreshSpawnIdle guards the Fix-5 recognition of the
// "⏵⏵" compose-box footer as an idle signal. A freshly-spawned Claude agent
// shows its init prompt prefilled (or just the "…" ellipsis) with NO completion
// line and NO "new task?" hint yet — every other turn-ended recognizer misses
// it, so the swarm never starts ("Idle Agents: 0"). The footer means the TUI is
// alive at its box; combined with !ClaudeActivelyWorking that is idle. The same
// capture WITH an active spinner must still classify working (the footer is
// permanent chrome).
func TestClaudeComposeBoxFooter_FreshSpawnIdle(t *testing.T) {
	freshSpawn := "Welcome to Claude Code\n" +
		"────────────────────────\n" +
		"❯ Continue working on your assigned bead…\n" +
		"────────────────────────\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"

	if ClaudeActivelyWorking(freshSpawn, 0) {
		t.Fatalf("fresh-spawn compose box (no spinner) must NOT be classified working")
	}
	if !ClaudeIdlePromptShowing(freshSpawn) {
		t.Errorf("fresh-spawn compose box with ⏵⏵ footer must be recognized idle")
	}

	// Even an ellipsis-only box (no prefilled text) with the footer is idle.
	ellipsisOnly := "────────────\n❯ …\n────────────\n  ⏵⏵ accept edits on\n"
	if ClaudeActivelyWorking(ellipsisOnly, 0) {
		t.Fatalf("ellipsis-only compose box must NOT be working")
	}
	if !ClaudeIdlePromptShowing(ellipsisOnly) {
		t.Errorf("ellipsis-only compose box with ⏵⏵ footer must be recognized idle")
	}

	// The SAME compose box WITH an active spinner must classify working — the
	// footer is permanent chrome and must never override active work.
	working := "✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n" +
		"────────────\n" +
		"❯ \n" +
		"────────────\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
	if !ClaudeActivelyWorking(working, 0) {
		t.Errorf("compose box with active spinner must be classified working")
	}
}

func TestCodexActivelyWorkingUsesOnlyStructuralLiveTailMarkers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{
			name: "working spinner outranks persistent prompt chrome",
			output: "\x1b[33m• Working (4m 51s • esc to interrupt)\x1b[0m\n" +
				"› queued input\n47% context left · ? for shortcuts",
			want: true,
		},
		{
			name:   "waiting for background spinner",
			output: "· Waiting for background terminal (12s)",
			want:   true,
		},
		{
			name:   "truncated interrupt hint",
			output: "running command (15s · esc to i…)",
			want:   true,
		},
		{
			name: "stale spinner outside live tail",
			output: "• Working (10s • esc to interrupt)\n" +
				strings.Repeat("completed output line\n", codexLiveTailLines+1) +
				"codex>",
		},
		{
			name:   "working word in prose is not structural",
			output: "The previous command was working correctly before completion.",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := CodexActivelyWorking(test.output, 0); got != test.want {
				t.Fatalf("CodexActivelyWorking() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestParser_PiDetectionMetricsAndState(t *testing.T) {
	t.Parallel()
	p := NewParser()

	t.Run("idle pi composer with context gauge and rate limit prose", func(t *testing.T) {
		t.Parallel()
		// Transcript prose containing literal rate-limit and error substrings
		// must never park a live pi pane while its bottom composer is visible.
		out := strings.Join([]string{
			"pi v0.67.6",
			"Discussed 429 Too Many Requests and rate limit exceeded retry backoff.",
			"Error: sample prose error line in conversation history.",
			"────────────────────",
			"",
			"────────────────────",
			"~/proj (main)",
			"↑1.2k ↓400 12.5%/200k $0.04",
		}, "\n")
		st, err := p.Parse(out)
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if st.Type != AgentTypePi {
			t.Fatalf("Type = %v, want %v", st.Type, AgentTypePi)
		}
		if !st.IsIdle || st.IsWorking || st.IsRateLimited || st.IsInError {
			t.Fatalf("state = idle:%v working:%v rateLimited:%v error:%v, want idle-only",
				st.IsIdle, st.IsWorking, st.IsRateLimited, st.IsInError)
		}
		if st.ContextRemaining == nil || *st.ContextRemaining != 87.5 {
			t.Fatalf("ContextRemaining = %v, want 87.5", st.ContextRemaining)
		}
		pct, win, ok := PiContextUsage(out)
		if !ok || pct != 12.5 || win != 200000 {
			t.Fatalf("PiContextUsage = (%v, %v, %v), want (12.5, 200000, true)", pct, win, ok)
		}
	})

	t.Run("exited pi pane with unframed 429 reports rate limit and error", func(t *testing.T) {
		t.Parallel()
		out := strings.Join([]string{
			"Error: 429 Too Many Requests — rate limit exceeded",
			"~/proj % ",
		}, "\n")
		st, err := p.ParseWithHint(out, AgentTypePi)
		if err != nil {
			t.Fatalf("ParseWithHint: %v", err)
		}
		if !st.IsRateLimited || !st.IsInError || st.IsIdle || st.IsWorking {
			t.Fatalf("state = idle:%v working:%v rateLimited:%v error:%v, want rateLimited+error only",
				st.IsIdle, st.IsWorking, st.IsRateLimited, st.IsInError)
		}
	})

	t.Run("working pi composer spinner wins over chrome", func(t *testing.T) {
		t.Parallel()
		out := strings.Join([]string{
			"── ⠋ Thinking... ───",
			"",
			"────────────────────",
			"~/proj",
			"↑2k ?/200k",
		}, "\n")
		st, err := p.ParseWithHint(out, AgentTypePi)
		if err != nil {
			t.Fatalf("ParseWithHint: %v", err)
		}
		if !st.IsWorking || st.IsIdle {
			t.Fatalf("state = working:%v idle:%v, want working=true idle=false", st.IsWorking, st.IsIdle)
		}
		if st.ContextRemaining != nil {
			t.Fatalf("ContextRemaining = %v, want nil for unknown gauge ?/200k", *st.ContextRemaining)
		}
	})

	t.Run("pi exited to shell prompt is neither idle nor working", func(t *testing.T) {
		t.Parallel()
		for _, prompt := range []string{"user@host:~/proj$ ", "root@host:~/proj# ", "bash-5.2# ", "~/proj % ", "~/proj ❯ "} {
			out := strings.Join([]string{
				"── ⠋ Thinking... ───",
				"",
				"────────────────────",
				"~/proj",
				"↑1k 5%/200k",
				prompt,
			}, "\n")
			st, err := p.ParseWithHint(out, AgentTypePi)
			if err != nil {
				t.Fatalf("ParseWithHint(%q): %v", prompt, err)
			}
			if st.IsIdle || st.IsWorking || len(st.WorkIndicators) != 0 {
				t.Fatalf("exited shell %q state = idle:%v working:%v indicators:%v, want none", prompt, st.IsIdle, st.IsWorking, st.WorkIndicators)
			}
			if st.ContextRemaining != nil {
				t.Fatalf("exited shell %q retained stale ContextRemaining=%v", prompt, *st.ContextRemaining)
			}
		}
	})
}

func TestParser_PiWorkingExitedToShellNotMisclassifiedWithShippedPlugin(t *testing.T) {
	registerShippedPiForTest(t)
	p := NewParser()
	prompts := []string{"user@host:~/proj$ ", "root@host:~/proj# ", "bash-5.2# ", "~/proj % ", "% ", "~/proj ❯ "}
	for _, prompt := range prompts {
		workingExited := strings.Join([]string{
			"── ⠋ Thinking... ───",
			"",
			"────────────────────",
			"~/proj",
			"↑1k 5%/200k",
			prompt,
		}, "\n")
		st, err := p.ParseWithHint(workingExited, AgentTypePi)
		if err != nil {
			t.Fatalf("ParseWithHint(working %q): %v", prompt, err)
		}
		if st.IsWorking || st.IsIdle || len(st.WorkIndicators) != 0 {
			t.Fatalf("exited working pi (%q) with plugin = working:%v idle:%v indicators:%v, want all false/empty", prompt, st.IsWorking, st.IsIdle, st.WorkIndicators)
		}

		idleExited := strings.Join([]string{
			"────────────────────",
			"",
			"────────────────────",
			"~/proj",
			"↑1k 5%/200k",
			prompt,
		}, "\n")
		st, err = p.ParseWithHint(idleExited, AgentTypePi)
		if err != nil {
			t.Fatalf("ParseWithHint(idle %q): %v", prompt, err)
		}
		if st.IsWorking || st.IsIdle || len(st.WorkIndicators) != 0 {
			t.Fatalf("exited idle pi (%q) with plugin = working:%v idle:%v indicators:%v, want all false/empty", prompt, st.IsWorking, st.IsIdle, st.WorkIndicators)
		}
	}
}

// GitHub #398: a Claude or Codex pane that is working, or waiting on its own
// background job, was reported rate limited because diffs, test output and
// prose above the live frame quoted "rate limit". Only a current provider
// banner may mark such a pane limited.
func TestParser_ServingClaudeCodexIgnoreRateLimitTranscript(t *testing.T) {
	t.Parallel()
	const ccTranscript = "● Update(internal/ratelimit/live.go)\n" +
		"  ⎿  42 +  if strings.Contains(msg, \"Rate limit exceeded\") {\n" +
		"  ⎿  detect_test.go:31: Rate limit exceeded, want limited\n" +
		"● The detector reports rate limited on the wrong rows.\n\n"
	const ccBox = "────────────────\n❯ \n────────────────\n"
	const codTranscript = "• Ran go test ./internal/ratelimit/\n" +
		"  └ detect_test.go:31: Rate limit exceeded, want limited\n" +
		"• The detector reports rate limited on the wrong rows.\n\n"
	const codComposer = "› Ask Codex to do anything\n"
	cases := []struct {
		name        string
		agentType   AgentType
		output      string
		wantLimited bool
		wantJobs    int
	}{
		{"claude live turn", AgentTypeClaudeCode,
			ccTranscript + "✻ Simmering… (esc to interrupt · 9m 12s · ↓ 12.3k tokens)\n\n" + ccBox + "  ⏵⏵ bypass permissions on (shift+tab to cycle)\n",
			false, 0},
		{"claude waiting on its shell", AgentTypeClaudeCode,
			ccTranscript + "✻ Churned for 6s · 1 shell still running\n\n" + ccBox + "  ⏵⏵ bypass permissions on · 1 shell · ↓ to manage\n",
			false, 1},
		{"claude banner while its shell runs", AgentTypeClaudeCode,
			"● Waiting on the test run.\n\nRate limit exceeded, retry in 60s\n\n" + ccBox + "  ⏵⏵ bypass permissions on · 1 shell · ↓ to manage\n",
			true, 1},
		{"codex live turn", AgentTypeCodex,
			codTranscript + "• Working (12s • esc to interrupt)\n\n" + codComposer,
			false, 0},
		{"codex waiting on its terminal", AgentTypeCodex,
			codTranscript + "1 background terminal running · /ps to view\n\n" + codComposer,
			false, 1},
		{"codex banner while its terminal runs", AgentTypeCodex,
			"Rate limit exceeded\n\n1 background terminal running · /ps to view\n\n" + codComposer,
			true, 1},
		{"claude idle banner keeps the broad patterns", AgentTypeClaudeCode,
			"● Done.\n\nYou've hit your limit · resets 5pm\n\n" + ccBox,
			true, 0},
	}
	p := NewParser()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := p.ParseWithHint(tc.output, tc.agentType)
			if err != nil {
				t.Fatalf("ParseWithHint: %v", err)
			}
			if st.IsRateLimited != tc.wantLimited || st.BackgroundJobCount != tc.wantJobs {
				t.Fatalf("state = {limited:%v jobs:%d working:%v indicators:%v}, want {limited:%v jobs:%d}",
					st.IsRateLimited, st.BackgroundJobCount, st.IsWorking, st.LimitIndicators, tc.wantLimited, tc.wantJobs)
			}
			if !tc.wantLimited && !st.IsWorking {
				t.Fatalf("serving pane lost its working state: %+v", st)
			}
		})
	}
}
