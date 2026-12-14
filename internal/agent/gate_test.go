package agent

import (
	"strings"
	"testing"
)

func TestAntigravityFeedbackSurveyRequiresLiveQuietFrame(t *testing.T) {
	t.Parallel()
	const question = "How's the CLI experience so far? Help us improve:"
	const keys = "[1] Good  [2] Fine  [3] Bad  [0] Skip"
	const survey = question + "\n" + keys
	for _, tc := range []struct {
		name, capture string
		want          bool
	}{
		{"completed turn", "The tests passed.\n " + survey + "\n\n", true},
		{"wrapped ANSI", " How’s the CLI experience\r\n so far? Help us improve:\r\n \x1b[32m[1] Good\x1b[0m  [2] Fine\r\n [3] Bad  [0] Skip", true},
		{"only question", question, false},
		{"only choices", keys, false},
		{"wrong hotkey", strings.Replace(survey, "[0]", "[4]", 1), false},
		{"missing option", strings.Replace(survey, "[2] Fine", "", 1), false},
		{"quoted", "```text\n" + survey + "\n```", false},
		{"new composer", survey + "\n>\n? for shortcuts", false},
		{"new response", survey + "\nFinished", false},
		{"foreground", survey + "\nesc to cancel", false},
		{"background", survey + "\n? for shortcuts · 1 task(s) · /tasks", false},
		{"task above menu", "? for shortcuts · 1 task(s) · /tasks\n" + survey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, blocked := LiveDecisionModal(tc.capture, AgentTypeAntigravity, 28); blocked != tc.want {
				t.Fatalf("survey blocked=%v, want %v", blocked, tc.want)
			}
			if _, blocked := LiveDecisionModal(tc.capture, AgentTypeGemini, 28); blocked {
				t.Fatal("survey gated the wrong provider")
			}
			if tc.want {
				state, err := NewParser().ParseWithHint(tc.capture, AgentTypeAntigravity)
				if err != nil || state.IsWorking || state.IsIdle {
					t.Fatalf("survey state=%+v err=%v", state, err)
				}
			}
		})
	}
}

// Reported live Claude Code 2.1.333 menu in GH#404.
const claudeLSPRecommendationFixture = `Install this LSP plugin?
1. Yes, install
2. Not now
3. Never for this plugin
4. Disable all LSP recommendations`

func TestDetectInteractiveGateClaudeLSPRecommendation(t *testing.T) {
	gate, ok := DetectInteractiveGate(claudeLSPRecommendationFixture, 80)
	if !ok || gate != "lsp recommendation" {
		t.Fatalf("LSP recommendation gate = (%q, %v), want a blocking recommendation", gate, ok)
	}
}

func TestClaudeLSPRecommendationRequiresCurrentCompleteMenu(t *testing.T) {
	t.Parallel()
	selected := strings.Replace(claudeLSPRecommendationFixture, "1. Yes", "❯ 1. Yes", 1)
	wrapped := "Install this LSP\nplugin?\n1. Yes, install\n2. Not now\n3. Never for this\nplugin\n4. Disable all LSP\nrecommendations"
	for _, tc := range []struct {
		name, capture, frame string
	}{
		{"reported menu", claudeLSPRecommendationFixture, claudeLSPRecommendationFixture},
		{"selection and footer", selected + "\nEnter to confirm · Esc to cancel", selected + "\nEnter to confirm · Esc to cancel"},
		{"narrow pane", wrapped, claudeLSPRecommendationFixture},
		{"bordered ANSI menu", "╭────╮\n│ \x1b[32m" + strings.ReplaceAll(selected, "\n", "\x1b[0m │\n│ ") + "\x1b[0m │\n╰────╯", selected},
		{"old spinner above menu", "✻ Simmering… (esc to interrupt · 12s)\n" + selected, selected},
		{"old limit above menu", "You've hit your usage limit.\n" + selected, selected},
		{"new composer", selected + "\n❯ Try refactoring a file", ""},
		{"new response", selected + "\nThe requested update is complete.", ""},
		{"new work", selected + "\n✻ Working… (esc to interrupt)\n❯", ""},
		{"quoted menu", "```text\n" + selected + "\n```", ""},
		{"discussion", "We should handle the Install this LSP plugin? menu.", ""},
		{"clipped heading", strings.TrimPrefix(selected, "Install this LSP plugin?\n"), ""},
		{"partial options", strings.TrimSuffix(selected, "\n4. Disable all LSP recommendations"), ""},
		{"different menu", strings.Replace(selected, "4. Disable all LSP recommendations", "4. Delete this plugin", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeLSPRecommendation(tc.capture, 28); got != tc.frame {
				t.Fatalf("LSP frame = %q, want %q", got, tc.frame)
			}
			if tc.frame != "" {
				if gate, ok := DetectInteractiveGate(tc.capture, 28); !ok || gate != "lsp recommendation" {
					t.Fatalf("current LSP menu not blocking: gate=%q, found=%v", gate, ok)
				}
			}
		})
	}
}

// gateTrustDialogFixture mirrors the live pane content from GH#230: an
// Antigravity pane parked on the first-run workspace-trust dialog.
const gateTrustDialogFixture = `  /data/projects/agyhealth

  Do you trust the contents of this project?

  Antigravity CLI requires permission to read, edit, and execute files here.

  > Yes, I trust this folder
    No, exit

    ↑/↓ Navigate · enter Confirm
`

// gateClaudeAuthErrorFixture models a Claude pane frozen on an
// authentication-error frame after an OAuth token race during multi-spawn.
const gateClaudeAuthErrorFixture = ` ✻ Welcome to Claude Code

 Authentication Error: OAuth token has expired.

 Please run /login to re-authenticate your session.

 ❯
`

// gateCodexLoginFixture models a Codex pane parked on the device-flow login
// gate waiting for a browser that will never open in a tmux pane.
const gateCodexLoginFixture = `> Sign in with ChatGPT

  Press Enter to open browser

  Browser didn't open? Use the URL below:
  https://auth.openai.com/device?code=ABCD-1234
`

func TestDetectInteractiveGate_AntigravityTrustDialog(t *testing.T) {
	t.Parallel()
	gate, ok := DetectInteractiveGate(gateTrustDialogFixture, 0)
	if !ok {
		t.Fatal("DetectInteractiveGate did not flag the Antigravity workspace-trust dialog")
	}
	if gate != "do you trust the contents of this project" {
		t.Errorf("gate = %q, want the trust-dialog phrase", gate)
	}
}

func TestDetectInteractiveGate_ClaudeAuthErrorFrame(t *testing.T) {
	t.Parallel()
	gate, ok := DetectInteractiveGate(gateClaudeAuthErrorFixture, 0)
	if !ok {
		t.Fatal("DetectInteractiveGate did not flag the Claude authentication-error frame")
	}
	// The tightened marker list deliberately excludes generic failure
	// vocabulary like "authentication error"; the gate-screen instruction
	// line is the load-bearing phrase.
	if gate != "please run /login" {
		t.Errorf("gate = %q, want %q", gate, "please run /login")
	}
}

func TestDetectInteractiveGate_CodexBrowserLoginGate(t *testing.T) {
	t.Parallel()
	gate, ok := DetectInteractiveGate(gateCodexLoginFixture, 0)
	if !ok {
		t.Fatal("DetectInteractiveGate did not flag the Codex browser login gate")
	}
	if !strings.Contains(gate, "browser didn't open") && !strings.Contains(gate, "press enter to open browser") {
		t.Errorf("gate = %q, want a login-gate phrase", gate)
	}
}

func TestDetectInteractiveGate_CurlyApostropheNormalized(t *testing.T) {
	t.Parallel()
	fixture := "  Browser didn’t open? Use the URL below:\n  https://example.com/device\n"
	if _, ok := DetectInteractiveGate(fixture, 0); !ok {
		t.Error("DetectInteractiveGate did not normalize the typographic apostrophe")
	}
}

func TestDetectInteractiveGate_QuotedPhraseWhileClaudeWorking(t *testing.T) {
	t.Parallel()
	// A working Claude agent QUOTING a gate phrase in its transcript must not
	// be flagged: the live spinner vetoes the match.
	fixture := "● I'll add \"authentication failed\" and \"please sign in\" to the gate scanner.\n\n" +
		"✻ Simmering… (esc to interrupt · 12s)\n\n ❯\n"
	if !ClaudeActivelyWorking(fixture, 0) {
		t.Fatal("fixture must read as actively working for this test to be meaningful")
	}
	if gate, ok := DetectInteractiveGate(fixture, 0); ok {
		t.Errorf("DetectInteractiveGate flagged a working agent quoting %q", gate)
	}
}

func TestDetectInteractiveGate_QuotedPhraseWhileCodexWorking(t *testing.T) {
	t.Parallel()
	fixture := "  Updating the docs to mention the \"login required\" gate screen.\n\n" +
		"• Working (esc to interrupt)\n"
	if !CodexActivelyWorking(fixture, 0) {
		t.Fatal("fixture must read as actively working for this test to be meaningful")
	}
	if gate, ok := DetectInteractiveGate(fixture, 0); ok {
		t.Errorf("DetectInteractiveGate flagged a working Codex agent quoting %q", gate)
	}
}

func TestDetectInteractiveGate_DialogOnlyInDeepScrollback(t *testing.T) {
	t.Parallel()
	// A recovered pane: the dialog was answered and 40+ lines of normal
	// output have since scrolled it out of the live tail.
	recovered := gateTrustDialogFixture + strings.Repeat("normal agent output line\n", gateTailBaseLines+25)
	if gate, ok := DetectInteractiveGate(recovered, 0); ok {
		t.Errorf("DetectInteractiveGate flagged a dialog deep in scrollback (%q)", gate)
	}
}

func TestDetectInteractiveGate_EmptyAndCleanOutput(t *testing.T) {
	t.Parallel()
	if _, ok := DetectInteractiveGate("", 0); ok {
		t.Error("DetectInteractiveGate flagged empty content")
	}
	if _, ok := DetectInteractiveGate("$ ls\nREADME.md\n$ ", 0); ok {
		t.Error("DetectInteractiveGate flagged a plain shell transcript")
	}
}

func TestDetectInteractiveGate_NarrowPaneWindowScales(t *testing.T) {
	t.Parallel()
	// On a narrow pane the same logical screen occupies more capture rows;
	// the width-adaptive window must still reach the gate phrase when extra
	// wrapped chrome rows sit below it.
	fixture := gateTrustDialogFixture + strings.Repeat("wrapped row\n", gateTailBaseLines+5)
	if _, ok := DetectInteractiveGate(fixture, 0); ok {
		t.Fatal("phrase should be outside the base window for this test to be meaningful")
	}
	if _, ok := DetectInteractiveGate(fixture, 26); !ok {
		t.Error("DetectInteractiveGate did not scale the window for a narrow pane")
	}
}

func TestTrustDialogVisibleRequiresLiveDecisionFrame(t *testing.T) {
	t.Parallel()
	grok := "Grok Build may run or modify contents in this directory,\nposing security risks.\nYes, proceed  y\nNo, quit  n\n"
	claude := "Quick safety check: Is this a project you created or one you trust?\n❯ No, exit\n  Yes, I trust this folder\nEnter to confirm · Esc to cancel\n"
	for _, tc := range []struct {
		name, capture string
		want          bool
	}{
		{"antigravity", gateTrustDialogFixture, true},
		{"claude", claude, true},
		{"bullet-separated controls", strings.ReplaceAll(claude, "·", "•"), true},
		{"Escape spelling", strings.ReplaceAll(claude, "Esc", "Escape"), true},
		{"controls on separate rows", strings.ReplaceAll(claude, " · ", "\n"), true},
		{"wrapped middle-dot controls", strings.ReplaceAll(claude, " · ", "\n· "), true},
		{"wrapped bullet controls", strings.ReplaceAll(claude, " · ", "\n• "), true},
		{"separator cannot start controls", strings.Replace(claude, "Enter to confirm · Esc to cancel", "· Esc to cancel", 1), false},
		{"repeated continuation separator", strings.ReplaceAll(claude, " · ", "\n·· "), false},
		{"mixed continuation separators", strings.ReplaceAll(claude, " · ", "\n·• "), false},
		{"continuation must remain controls", strings.Replace(claude, " · Esc to cancel", "\n· We can press Esc to cancel after review.", 1), false},
		{"legacy Codex controls", strings.Replace(claude, "Enter to confirm · Esc to cancel", "Press enter to confirm or esc to go back", 1), true},
		{"grok hotkeys", grok, true},
		{"no visible cursor still owns input", strings.Replace(claude, "❯", " ", 1), true},
		{"numbered", strings.Replace(claude, "❯ No, exit\n  Yes", "❯ 1. No, exit\n  2. Yes", 1), true},
		{"wrapped question", strings.Replace(claude, "you created or one", "you created\nor one", 1), true},
		{"ANSI selection", strings.Replace(claude, "❯", "\x1b[32m❯\x1b[0m", 1), true},
		{"idle quote", claude + "❯ ", false},
		{"codex idle quote", claude + "› Ask Codex", false},
		{"grok idle quote", grok + "│ ❯ │", false},
		{"fenced quote", "```text\n" + claude + "```", false},
		{"normal response after menu", grok + "The workspace is ready.", false},
		{"unrelated yes no prose", "We should trust user input.\nYes, it is fine\nNo, it is not", false},
		{"not workspace trust", "Run the tests?\n❯ Yes, run\n  No, cancel\nEnter to confirm", false},
		{"no decision frame", "Do you trust this folder?", false},
		{"hotkey pair incomplete", strings.Replace(grok, "  n", "", 1), false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TrustDialogVisible(tc.capture); got != tc.want {
				t.Errorf("TrustDialogVisible = %v, want %v for %q", got, tc.want, tc.capture)
			}
		})
	}
}

// Current provider frames reported in GH#437. Codex uses U+203A for the
// selected row; Antigravity keeps its model status below the menu controls.
const codexFolderTrustGateFixture = `  Folder access
  /path/to/project

  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings
  can run code automatically, even without a model request. Continue only if you trust these files. Your trust
  decision will be saved.

› 1. Trust and continue
  2. Back to Agent Command Center

  enter continue · esc back · ⌃c quit
`

const antigravityFolderTrustGateFixture = `Accessing workspace:

/path/to/project

Do you trust the contents of this project?

Antigravity CLI requires permission to read, edit, and execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
                                                                                             auto · Gemini 4 Neon · high
`

func TestTrustDialogCurrentProviderFrames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, capture string
		kind          AgentType
	}{
		{"codex", codexFolderTrustGateFixture, AgentTypeCodex},
		{"antigravity", antigravityFolderTrustGateFixture, AgentTypeAntigravity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, capture := range []string{tc.capture, "Earlier transcript\n" + tc.capture, "\x1b[32m" + tc.capture + "\x1b[0m\n\n"} {
				if !TrustDialogVisible(capture) {
					t.Fatalf("current trust menu was not recognized: %q", capture)
				}
				if modal, active := LiveDecisionModal(capture, tc.kind, 120); !active || modal != "workspace trust dialog" {
					t.Fatalf("live modal = %q, %v", modal, active)
				}
			}
			for _, suffix := range []string{"\n› Explain this trust prompt\n? for shortcuts", "\n>\n? for shortcuts", "\nThe workspace is ready.", "\n```"} {
				if TrustDialogVisible(tc.capture + suffix) {
					t.Errorf("historical menu remained active below %q", suffix)
				}
			}
		})
	}
	for _, capture := range []string{
		codexFolderTrustGateFixture + "\n· Esc to cancel",
		antigravityFolderTrustGateFixture + "\n• Esc to cancel",
		strings.Replace(antigravityFolderTrustGateFixture, "auto · Gemini 4 Neon · high", "· auto · Gemini 4 Neon · high", 1),
		strings.Replace(antigravityFolderTrustGateFixture, "↑/↓ Navigate · enter Confirm", "", 1),
		strings.Replace(antigravityFolderTrustGateFixture, "↑/↓ Navigate · enter Confirm", "We can press enter to confirm after review.", 1),
		strings.Replace(codexFolderTrustGateFixture, "1. Trust", "2. Trust", 1),
		strings.Replace(codexFolderTrustGateFixture, "Folder access", "Here are the docs", 1),
		"› Trust this folder? Explain what this prompt means.\n? for shortcuts",
		"We discussed trust.\nYes, keep reviewing\nNo, the review is not complete\nauto · Gemini 4 Neon · high",
	} {
		if TrustDialogVisible(capture) {
			t.Errorf("incomplete menu or user draft became a trust decision: %q", capture)
		}
	}
}

func TestFolderTrustFramesBlockPromptDelivery(t *testing.T) {
	t.Parallel()
	// Reported startup screens in GH#437. The generic delivery gate must
	// agree with robot dialog inspection, before any task text can be sent.
	const codex = `  Folder access
  /path/to/project

  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings
  can run code automatically, even without a model request. Continue only if you trust these files. Your trust
  decision will be saved.

› 1. Trust and continue
  2. Back to Agent Command Center

  enter continue · esc back · ⌃c quit
`
	const antigravity = `Accessing workspace:

/path/to/project

Do you trust the contents of this project?

Antigravity CLI requires permission to read, edit, and execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
                                                                                             auto · Gemini 4 Neon · high
`
	for _, tc := range []struct {
		name, capture string
		agent         AgentType
		blocked       bool
	}{
		{"Codex 0.177.4", codex, AgentTypeCodex, true},
		{"Codex selected decline", strings.Replace(codex, "› 1. Trust and continue\n  2. Back", "  1. Trust and continue\n› 2. Back", 1), AgentTypeCodex, true},
		{"Antigravity 1.5.30", antigravity, AgentTypeAntigravity, true},
		{"Antigravity ANSI", strings.Replace(antigravity, "auto ·", "\x1b[2mauto\x1b[0m ·", 1), AgentTypeAntigravity, true},
		{"Codex resumed", codex + "\n› Ask Codex", AgentTypeCodex, false},
		{"Codex unclosed quote", "```text\n" + codex, AgentTypeCodex, false},
		{"Codex closed quote", "```text\n" + codex + "```", AgentTypeCodex, false},
		{"Antigravity resumed", antigravity + "\n>\n? for shortcuts", AgentTypeAntigravity, false},
		{"Antigravity unclosed quote", "```text\n" + antigravity, AgentTypeAntigravity, false},
		{"Antigravity tool result", "● Ran cat screen.txt\n  " + strings.ReplaceAll(antigravity, "\n", "\n  "), AgentTypeAntigravity, false},
		{"unrecognized footer", antigravity + "The model is ready.", AgentTypeAntigravity, false},
		{"missing confirmation chrome", strings.Replace(codex, "enter continue · esc back · ⌃c quit", "", 1), AgentTypeCodex, false},
		{"missing workspace heading", strings.Replace(codex, "Folder access", "Example of a menu", 1), AgentTypeCodex, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TrustDialogVisible(tc.capture); got != tc.blocked {
				t.Errorf("TrustDialogVisible = %v, want %v", got, tc.blocked)
			}
			if modal, blocked := LiveDecisionModal(tc.capture, tc.agent, 120); blocked != tc.blocked || (blocked && modal != "workspace trust dialog") {
				t.Errorf("LiveDecisionModal = (%q, %v), want blocked=%v", modal, blocked, tc.blocked)
			}
		})
	}
}

func TestDetectInteractiveGateGrokTrustMenu(t *testing.T) {
	t.Parallel()
	fixture := "Grok Build may run or modify contents in this directory,\nposing security risks.\nYes, proceed  y\nNo, quit  n"
	if gate, ok := DetectInteractiveGate(fixture, 0); !ok || gate != "workspace trust dialog" {
		t.Fatalf("Grok trust gate = %q, %v", gate, ok)
	}
	if _, ok := DetectInteractiveGate(fixture+"\n│ ❯ │", 0); ok {
		t.Fatal("Grok menu remaining above the live composer is not a gate")
	}
}

func TestClaudeUsageOverlayLiveFrame(t *testing.T) {
	t.Parallel()
	const tabs = "Status · Config · Usage\nCurrent session\n████░░ 42% used\nResets 6pm (America/New_York)"
	const footer = "\nEsc to cancel"
	for _, tc := range []struct {
		name, capture, frame string
	}{
		{"tabbed", "Session: 99%\n❯ /usage\n" + tabs + footer, tabs + footer},
		{"reset and footer in short viewport", "Resets in 3 hours" + footer, "Resets in 3 hours" + footer},
		{"extra usage footer", tabs + "\nExtra usage\nExtra usage not enabled · /extra-usage to enable" + footer,
			tabs + "\nExtra usage\nExtra usage not enabled · /extra-usage to enable" + footer},
		{"reset at bottom", tabs, tabs},
		{"legacy heading and current session without footer", "Usage\nCurrent session: 42% used", "Usage\nCurrent session: 42% used"},
		{"closed overlay", tabs + footer + "\n❯ Try testing the changes", ""},
		{"quoted frame", tabs + footer + "\n```", ""},
		{"earlier overlay above another modal", tabs + "\nPick a model" + footer, ""},
		{"different settings tab", "Status · Config · Usage\nModel: sonnet" + footer, ""},
		{"other Escape footer", "Esc to cancel", ""},
		{"older spinner above open panel", "✻ Simmering… (esc to interrupt · 12s)\n" + tabs + footer, tabs + footer},
		{"active work below panel", tabs + footer + "\n✻ Simmering… (esc to interrupt · 12s)\n❯", ""},
		// Narrow panes wrap reset times and the extra-usage hint (#402).
		{"wrapped timezone", "Status · Config · Usage\nCurrent week (all models)\n███░░ 42% used\nResets Dec 5 at 3pm\n(Europe/Berlin)" + footer,
			"Status · Config · Usage\nCurrent week (all models)\n███░░ 42% used\nResets Dec 5 at 3pm\n(Europe/Berlin)" + footer},
		{"wrapped section reset", "Status · Config · Usage\nCurrent week (all models) · Resets Dec 6\nat 4pm (America/New_York)\n45% used" + footer,
			"Status · Config · Usage\nCurrent week (all models) · Resets Dec 6\nat 4pm (America/New_York)\n45% used" + footer},
		{"wrapped extra usage hint", tabs + "\nExtra usage\nExtra usage not enabled · /extra-usage\nto enable" + footer,
			tabs + "\nExtra usage\nExtra usage not enabled · /extra-usage\nto enable" + footer},
		{"resets today", "Status · Config · Usage\nCurrent session\n███░░ 42% used\nResets today at 5pm (UTC)" + footer,
			"Status · Config · Usage\nCurrent session\n███░░ 42% used\nResets today at 5pm (UTC)" + footer},
		{"extra usage spend row", tabs + "\nExtra usage\n$7.50 / $50.00 spent · Resets Jan 1 (Europe/Berlin)" + footer,
			tabs + "\nExtra usage\n$7.50 / $50.00 spent · Resets Jan 1 (Europe/Berlin)" + footer},
		{"timezone without a reset above it", "Status · Config · Usage\nCurrent session\n███░░ 42% used\n(Europe/Berlin)" + footer, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeUsageOverlay(tc.capture, 40); got != tc.frame {
				t.Fatalf("frame = %q, want %q", got, tc.frame)
			}
		})
	}
}

// Live Claude Code 2.1.335 frames after "/usage", captured at 110 and 46
// columns (#402). The tabbed settings panel holds session totals and a
// per-model breakdown that mentions a rate limit between its quota rows and
// a tab-switching footer.
const (
	claudeSettingsUsageHeader = "❯ /usage\n\n──────────────────────────────────────────────\n"
	claudeSettingsUsageWide   = `  Settings  Status   Config   Usage   Stats

  Session
  Estimated cost:         $0.0000
  Total duration (API):   0s
  Total duration (wall):  9s
  Total code changes:     0 lines added, 0 lines removed
  Usage:                  0 input, 0 output, 0 cache read, 0 cache write

  Current week (all models)
  ███████████████████████                            46% used
  Resets Dec 6 at 4pm (America/New_York)

  What's contributing to your usage?
  Approximate · sessions on this computer only

  · Scanning local sessions…

  Per-model breakdown unavailable (rate limited until 10:03pm)

  ←/→ to switch · r to retry · Esc to close`
	claudeSettingsUsageNarrow = `  Settings  Status   Config   Usage   Stats

  Session
  Estimated cost:        $0.0000
  Total duration (API):  0s
  Total duration (wall): 9s
  Total code changes:    0 lines added, 0
  lines removed
  Usage:                 0 input, 0 output,
  0 cache read, 0 cache write

  Current week (all models) · Resets Dec 6
  at 4pm (America/New_York)
  ██████████████████▉
  45% used

  What's contributing to your usage?
  Approximate · sessions on this computer
  only

  · Scanning local sessions…

  Per-model breakdown unavailable (rate
  limited until 10:03pm)

  ←/→ to switch · r to retry · Esc to close`
)

func TestClaudeUsageOverlaySettingsPanel(t *testing.T) {
	t.Parallel()
	const statusTab = "  Settings  Status   Config   Usage   Stats\n\n  Version: 2.1.335\n  Model: Default\n\n  ←/→ to switch · Esc to close"
	for _, tc := range []struct {
		name, capture, frame string
		width                int
	}{
		{"wide live frame", claudeSettingsUsageHeader + claudeSettingsUsageWide + "\n\n\n", claudeSettingsUsageWide, 110},
		{"narrow live frame", claudeSettingsUsageHeader + claudeSettingsUsageNarrow + "\n\n", claudeSettingsUsageNarrow, 46},
		{"width unknown", claudeSettingsUsageHeader + claudeSettingsUsageNarrow, claudeSettingsUsageNarrow, 0},
		{"another settings tab", claudeSettingsUsageHeader + statusTab, "", 80},
		{"closed panel above the composer", claudeSettingsUsageHeader + claudeSettingsUsageWide + "\n❯ ", "", 110},
		{"composer inside the span", "  Settings  Status   Config   Usage   Stats\n  46% used\n❯ hello\n  ←/→ to switch · Esc to close", "", 80},
		{"plain Escape footer of another modal", "  Settings  Status   Config   Usage   Stats\n  46% used\n  Pick a model\n  Esc to close", "", 80},
		{"tab hint without Escape", "  Settings  Status   Config   Usage   Stats\n  46% used\n  ←/→ to switch", "", 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClaudeUsageOverlay(tc.capture, tc.width); got != tc.frame {
				t.Fatalf("frame = %q, want %q", got, tc.frame)
			}
			// Other gates may legitimately match the negative cases; only
			// the usage-overlay verdict is under test here.
			if gate, _ := DetectInteractiveGate(tc.capture, tc.width); (gate == "usage overlay") != (tc.frame != "") {
				t.Fatalf("DetectInteractiveGate = %q, want usage overlay=%v", gate, tc.frame != "")
			}
		})
	}
}

func TestClaudeParserUsageOverlayReplacesWorkAndLimitHistory(t *testing.T) {
	t.Parallel()
	capture := "Rate limit exceeded.\nRunning tests\n❯\nUsage\nCurrent session: 42% used\nEsc to cancel"
	state, err := NewParser().ParseWithHint(capture, AgentTypeClaudeCode)
	if err != nil || state.IsWorking || state.IsIdle || state.IsRateLimited {
		t.Fatalf("state = %+v, err = %v; want a blocked composer without live work or rate limit", state, err)
	}
}
