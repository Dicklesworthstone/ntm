package robot

import (
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// TestDetermineState tests the determineState function for all possible agent states
// Covers: ntm-k5pv - Test robot-status JSON output for all agent states
func TestDetermineState(t *testing.T) {
	tests := []struct {
		name          string
		output        string
		agentType     string
		expectedState string
		description   string
	}{
		// Error state tests - using actual patterns from internal/status/errors.go
		{
			name:          "error_panic",
			output:        "panic: runtime error: index out of range\n",
			agentType:     "claude",
			expectedState: "error",
			description:   "Go panic should be detected as error state",
		},
		{
			name:          "error_python_traceback",
			output:        "Traceback (most recent call last):\n  File \"test.py\", line 1, in <module>\n    import nonexistent\nModuleNotFoundError: No module named 'nonexistent'\n",
			agentType:     "codex",
			expectedState: "error",
			description:   "Python traceback should be detected as error state",
		},
		{
			name:          "error_segmentation_fault",
			output:        "Segmentation fault (core dumped)\n",
			agentType:     "gemini",
			expectedState: "error",
			description:   "Segmentation fault should be detected as error state",
		},
		{
			name:          "error_fatal",
			output:        "FATAL: database connection failed\n",
			agentType:     "claude",
			expectedState: "error",
			description:   "FATAL error should be detected as error state",
		},
		{
			name:          "error_generic_prefix",
			output:        "Error: file not found\n",
			agentType:     "codex",
			expectedState: "error",
			description:   "Error prefix should be detected as error state",
		},

		// Idle state tests - claude agent (using translated type "cc")
		{
			name:          "idle_claude_simple_prompt",
			output:        "> ",
			agentType:     "claude",
			expectedState: "idle",
			description:   "Claude simple prompt should be detected as idle state",
		},
		{
			name:          "idle_claude_named_prompt",
			output:        "claude> ",
			agentType:     "claude",
			expectedState: "idle",
			description:   "Claude named prompt should be detected as idle state",
		},
		{
			name:          "idle_claude_numbered_prompt",
			output:        "  5  > ",
			agentType:     "claude",
			expectedState: "idle",
			description:   "Claude numbered prompt should be detected as idle state",
		},

		// Idle state tests - codex agent (using translated type "cod")
		{
			name:          "idle_codex_prompt",
			output:        "codex> ",
			agentType:     "codex",
			expectedState: "idle",
			description:   "Codex prompt should be detected as idle state",
		},

		// Idle state tests - gemini agent (using translated type "gmi")
		{
			name:          "idle_gemini_prompt",
			output:        "gemini> ",
			agentType:     "gemini",
			expectedState: "idle",
			description:   "Gemini prompt should be detected as idle state",
		},

		// Idle state tests - user panes
		{
			name:          "idle_user_empty",
			output:        "",
			agentType:     "",
			expectedState: "idle",
			description:   "Empty output for user pane should be detected as idle state",
		},
		{
			name:          "idle_user_whitespace",
			output:        "   \n  \t  ",
			agentType:     "user",
			expectedState: "idle",
			description:   "Whitespace-only output for user pane should be detected as idle state",
		},
		{
			name:          "idle_bash_prompt",
			output:        "$ ",
			agentType:     "",
			expectedState: "idle",
			description:   "Bash prompt should be detected as idle state",
		},

		// Active state tests
		{
			name:          "active_claude_thinking",
			output:        "I'm analyzing the code structure to understand the dependencies...",
			agentType:     "claude",
			expectedState: "active",
			description:   "Claude actively working should be detected as active state",
		},
		{
			name:          "active_codex_generating",
			output:        "// Generating function implementation\nfunction processData(input) {\n  // Processing...",
			agentType:     "codex",
			expectedState: "active",
			description:   "Codex generating code should be detected as active state",
		},
		{
			name:          "active_gemini_processing",
			output:        "Processing your request... analyzing data patterns...",
			agentType:     "gemini",
			expectedState: "active",
			description:   "Gemini processing should be detected as active state",
		},
		{
			name:          "active_command_running",
			output:        "installing dependencies...\nfetching packages...",
			agentType:     "claude",
			expectedState: "active",
			description:   "Command execution output should be detected as active state",
		},
		{
			name:          "active_multiline_output",
			output:        "Line 1 of processing\nLine 2 of processing\nLine 3 of processing\n",
			agentType:     "codex",
			expectedState: "active",
			description:   "Multiline output should be detected as active state",
		},

		// Edge cases
		{
			name:          "edge_unknown_agent_type",
			output:        "Some output text",
			agentType:     "unknown",
			expectedState: "active",
			description:   "Unknown agent type with output should default to active state",
		},
		{
			name:          "edge_empty_output_non_user",
			output:        "",
			agentType:     "claude",
			expectedState: "active",
			description:   "Empty output for non-user agent should default to active state",
		},
		{
			name:          "edge_ansi_codes",
			output:        "\033[32mGreen text\033[0m\nSome output",
			agentType:     "claude",
			expectedState: "active",
			description:   "Output with ANSI codes should be detected as active state",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := determineState(tt.output, tt.agentType)
			if result != tt.expectedState {
				t.Errorf("determineState(%q, %q) = %q, want %q\nDescription: %s",
					tt.output, tt.agentType, result, tt.expectedState, tt.description)
			}
		})
	}
}

// An input box can be visible while the provider still owns background work.
// Context, health, snapshot, and swarm readiness all consume this verdict.
func TestPaneStateWithOwnedJobs(t *testing.T) {
	const claudeSummary = "✻ Worked for 5s · done 9:44 AM · 1 shell, 1 monitor still running"
	const codexPrompt = "› Ask Codex to do anything\n47% context left"
	const agyFooter = "? for shortcuts   auto · Gemini 4 Neon · xhigh"
	for _, tc := range []struct {
		name, kind, frame, want string
	}{
		{"claude completed foreground", "cc", claudeSummary + "\n❯", "active"},
		{"claude clean redraw", "claude", claudeSummary + "\n❯\n? for shortcuts", "idle"},
		{"codex terminal", "cod", "1 background terminal running\n" + codexPrompt, "active"},
		{"codex clean redraw", "codex", codexPrompt, "idle"},
		{"antigravity task", "agy", ">\n" + agyFooter + " · 1 task(s) · /tasks", "active"},
		{"antigravity zero tasks", "antigravity", ">\n" + agyFooter + " · 0 task(s) · /tasks", "idle"},
		{"rate limit with owned terminal", "codex", "Rate limit exceeded\n1 background terminal running\n" + codexPrompt, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := determineState(tc.frame, tc.kind); got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
			if got := IsPaneOutputIdle(tc.frame, tc.kind); got != (tc.want == "idle") {
				t.Errorf("idle = %t for %s", got, tc.want)
			}
		})
	}
}

// TestTranslateAgentTypeForStatus tests the agent type translation
func TestTranslateAgentTypeForStatus(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"claude", "cc"},
		{" Claude ", "cc"},
		{"claude_code", "cc"},
		{"codex", "cod"},
		{"CODEX", "cod"},
		{"codex-cli", "cod"},
		{"gemini", "gmi"},
		{" GemInI ", "gmi"},
		{"gemini_cli", "gmi"},
		{"unknown", ""},
		{"", ""},
		{"user", "user"},
		{"cursor", "cursor"},
		{"windsurf", "windsurf"},
		{"ws", "windsurf"},
		{"aider", "aider"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := translateAgentTypeForStatus(tt.input)
			if result != tt.expected {
				t.Errorf("translateAgentTypeForStatus(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// TestDetermineStateErrorConditions tests error detection logic specifically
func TestDetermineStateErrorConditions(t *testing.T) {
	// Only include error patterns that are actually detected by the status package
	errorOutputs := []string{
		"Error: file not found",             // ErrorGeneric - "Error:" prefix
		"FATAL: database connection failed", // ErrorCrash - "FATAL:" literal
		"Segmentation fault",                // ErrorCrash - literal match
		"panic: runtime error",              // ErrorCrash - "panic:" literal
	}

	agentTypes := []string{"claude", "codex", "gemini", "user", ""}

	for _, output := range errorOutputs {
		for _, agentType := range agentTypes {
			prefix := output
			if len(prefix) > 10 {
				prefix = prefix[:10]
			}
			t.Run("error_"+strings.ReplaceAll(prefix, " ", "_")+"_"+agentType, func(t *testing.T) {
				result := determineState(output, agentType)
				if result != "error" {
					t.Errorf("determineState(%q, %q) = %q, want %q", output, agentType, result, "error")
				}
			})
		}
	}
}

func TestDetermineStateLiveBusyPrecedence(t *testing.T) {
	tests := []struct {
		name      string
		agentType string
		output    string
		want      string
	}{
		{
			name: "live claude spinner wins over timeout budget and prompt chrome",
			output: "  ⎿  === all_simple_paths_mark_ab\n" +
				"     (2m 9s · timeout 9m 30s)\n" +
				"· Germinating… (5m 56s)\n" +
				"❯\n",
			want: "active",
		},
		{
			name: "new live spinner wins over older real error",
			output: "  ⎿ \u00a0Error: Exit code 1\n" +
				"· Germinating… (5m 56s)\n" +
				"❯\n",
			want: "active",
		},
		{
			name: "queued new-task text below spinner remains active",
			output: "· Germinating… (5m 56s)\n" +
				"────────────\n❯ Pick a new task? after this\n────────────\n",
			want: "active",
		},
		{
			name: "completion after spinner remains idle",
			output: "✻ Germinating… (ctrl+c to interrupt · 5s)\n" +
				"✻ Churned for 5s\n" +
				"❯\n",
			want: "idle",
		},
		{
			name: "completion after recovered error remains idle",
			output: "  ⎿ \u00a0Error: Exit code 1\n" +
				"· Germinating… (5m 56s)\n" +
				"✻ Churned for 5s\n" +
				"❯\n",
			want: "idle",
		},
		{
			name: "completion after recovered connection error remains idle",
			output: "  ⎿ \u00a0Error: connection refused\n" +
				"· Germinating… (5m 56s)\n" +
				"✻ Churned for 5s\n" +
				"❯\n",
			want: "idle",
		},
		{
			name: "completion followed by shell prompt means agent exited",
			output: "✻ Churned for 5s\n" +
				"$ ",
			want: "active",
		},
		{
			name: "current error after older spinner remains error",
			output: "· Germinating… (5m 56s)\n" +
				"  ⎿ \u00a0Error: Exit code 1\n" +
				"     current command failed\n❯\n",
			want: "error",
		},
		{
			name:      "codex current error wins over position-blind working text",
			agentType: "codex",
			output: "Error: current command failed\n" +
				"• Working (4s · esc to interrupt)\n" +
				"codex>\n",
			want: "error",
		},
		{
			name: "claude usage limit remains error after completion marker",
			output: "  ⎿ \u00a0You've hit your limit · resets 6am (America/New_York)\n" +
				"     /upgrade to increase your usage limit.\n" +
				"✻ Churned for 5s\n❯\n",
			want: "error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentType := tt.agentType
			if agentType == "" {
				agentType = "claude"
			}
			if got := determineState(tt.output, agentType); got != tt.want {
				t.Fatalf("determineState() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDetermineStateIdleConditions tests idle detection logic specifically
func TestDetermineStateIdleConditions(t *testing.T) {
	idleTests := []struct {
		output     string
		agentType  string
		shouldIdle bool
	}{
		// Should be idle - using actual prompt patterns
		{"$ ", "", true},             // Generic shell prompt
		{"> ", "claude", true},       // Claude simple prompt
		{"codex> ", "codex", true},   // Codex named prompt
		{"gemini> ", "gemini", true}, // Gemini named prompt
		{">>> ", "", true},           // Python REPL prompt
		{"", "user", true},           // Empty user pane
		{"   ", "", true},            // Whitespace only in user/generic pane
		{"\n\n", "user", true},       // Newlines only in user pane

		// Claude Code TUI patterns (version banner, welcome)
		// NOTE: "bypass permissions on" is no longer an idle indicator — it's the
		// permanent status bar that stays visible during active work.
		{"Claude Code v1.0.31\nwelcome back\n", "claude", true},              // Welcome screen
		{"Claude Code v2.0.0\n", "claude", true},                             // Version banner alone
		{"welcome back\n", "claude", true},                                   // Welcome message
		{"some output\nClaude Code v1.0.31\nwelcome back\n", "claude", true}, // Mixed with scrollback
		{"❯ \n", "claude", true},                                             // Unicode prompt

		// Should NOT be idle (active instead)
		{"$ ls\nfile1.txt\nfile2.txt", "", false}, // Command with output
		{"$ ", "claude", false},                   // Agent shell prompt means exited, not idle
		{"$ ", "codex", false},                    // Same for codex panes
		{"Processing...", "claude", false},        // Claude working
		{"function test() {", "codex", false},     // Codex generating code
		{"Hello world", "gemini", false},          // Gemini output
	}

	for _, tt := range idleTests {
		t.Run("idle_"+strings.ReplaceAll(tt.output, " ", "_")+"_"+tt.agentType, func(t *testing.T) {
			result := determineState(tt.output, tt.agentType)
			expectedState := "active"
			if tt.shouldIdle {
				expectedState = "idle"
			}
			if result != expectedState {
				t.Errorf("determineState(%q, %q) = %q, want %q", tt.output, tt.agentType, result, expectedState)
			}
		})
	}
}

func TestDeterminePaneStatePrefersPaneTypeOverTitleFallbacks(t *testing.T) {
	tests := []struct {
		name         string
		pane         tmux.Pane
		output       string
		detectedType string
		want         string
	}{
		{
			name:         "agent shell prompt is not idle just because title is generic",
			pane:         tmux.Pane{Type: tmux.AgentClaude, Title: "notes"},
			output:       "$ ",
			detectedType: "unknown",
			want:         "active",
		},
		{
			name:         "enhanced detection type feeds state classification",
			pane:         tmux.Pane{Type: tmux.AgentUnknown, Title: "terminal"},
			output:       "codex> ",
			detectedType: "codex",
			want:         "idle",
		},
		{
			name:         "user pane remains idle at shell prompt",
			pane:         tmux.Pane{Type: tmux.AgentUser, Title: "shell"},
			output:       "$ ",
			detectedType: "unknown",
			want:         "idle",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := determinePaneState(tt.pane, tt.output, tt.detectedType); got != tt.want {
				t.Fatalf("determinePaneState(%+v, %q, %q) = %q, want %q", tt.pane, tt.output, tt.detectedType, got, tt.want)
			}
		})
	}
}

// TestDetermineStateDeterminism ensures consistent results for the same input
func TestDetermineStateDeterminism(t *testing.T) {
	testCases := []struct {
		output    string
		agentType string
	}{
		{"Error: something went wrong", "claude"},
		{"Human: hello", "claude"},
		{"Processing data...", "codex"},
		{"", "user"},
		{"$ ", ""},
	}

	for _, tc := range testCases {
		// Run the same test multiple times
		var results []string
		for i := 0; i < 10; i++ {
			results = append(results, determineState(tc.output, tc.agentType))
		}

		// Ensure all results are the same
		firstResult := results[0]
		for i, result := range results {
			if result != firstResult {
				t.Errorf("determineState is not deterministic: run %d returned %q, expected %q", i, result, firstResult)
			}
		}
	}
}

func TestLiveDecisionModalsNeverClassifyAsIdleOrWaiting(t *testing.T) {
	t.Parallel()
	usageFrame := "Claude Code v2.1.0\n❯\nStatus · Config · Usage\nCurrent session\n███░░░░░ 40% used\nResets in 2 hours\nEsc to cancel"
	narrowLSP := "Claude Code v2.1.0\n❯\nInstall\nthis\nLSP\nplugin?\n\n1.\nYes,\ninstall\n\n2.\nNot\nnow\n\n3.\nNever\nfor\nthis\nplugin\n\n4.\nDisable\nall\nLSP\nrecommendations\n\nEnter\nto\nconfirm\n·\nEsc\nto\ncancel"
	trustFrame := "Claude Code v2.1.0\nQuick safety check: Is this a project you created or one you trust?\n❯ 1. Yes, I trust this folder\n  2. No, exit\nEnter to confirm · Esc to cancel"

	for _, tc := range []struct {
		name   string
		output string
		width  int
	}{
		{"claude usage overlay", usageFrame, 120},
		{"claude narrow lsp modal", narrowLSP, 28},
		{"claude trust dialog", trustFrame, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := determineStateWithWidth(tc.output, "claude", tc.width); got == "idle" {
				t.Fatalf("determineStateWithWidth = %q, want non-idle for modal-trapped pane", got)
			}
			sc := NewStateClassifier("modal-test", &ClassifierConfig{
				AgentType: "claude",
				PaneWidth: tc.width,
			})
			// Seed aged silence (> stallThreshold) AND prior WAITING hysteresis so
			// both classifyState's idle_no_output fallback and applyHysteresis are exercised.
			sc.currentState = StateWaiting
			sc.stateSince = time.Now()
			sc.velocityTracker.LastCapture = tc.output
			sc.velocityTracker.LastCaptureAt = time.Now().Add(-2 * time.Minute)
			act, err := sc.classifyInternal(&VelocitySample{Velocity: 0})
			if err != nil {
				t.Fatalf("classifyInternal: %v", err)
			}
			if act.State == StateWaiting {
				t.Fatalf("StateClassifier state = %s, want non-WAITING for modal-trapped pane (aged silence + prior WAITING)", act.State)
			}
		})
	}
}
