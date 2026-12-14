package robot

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const antigravitySurveyFixture = " How's the CLI experience so far? Help us improve:\n [1] Good  [2] Fine  [3] Bad  [0] Skip"

func TestAntigravitySurveyDialog(t *testing.T) {
	t.Parallel()
	state := classifyDialog("Completed the requested change.\n"+antigravitySurveyFixture, "antigravity")
	if state.Class != "feedback_survey" || state.InputMode != "hotkey" || len(state.Options) != 4 || !strings.Contains(state.Evidence, "Help us improve") {
		t.Fatalf("survey = %+v", state)
	}
	for i, label := range []string{"Good", "Fine", "Bad", "Skip"} {
		if state.Options[i].Label != label || state.Options[i].Number != i+1 {
			t.Fatalf("survey choice %d = %+v", i, state.Options[i])
		}
	}
	for choice, key := range map[string]string{"option-1": "1", "option-2": "2", "option-3": "3", "option-4": "0", "decline": "0", "dismiss": "0"} {
		if keys, err := resolveDialogAnswer(state, choice); err != nil || !reflect.DeepEqual(keys, []string{key}) {
			t.Errorf("%s = %v, %v, want only %q", choice, keys, err, key)
		}
	}
	if got := classifyDialog(antigravitySurveyFixture, "gemini"); got.Class != DialogNone {
		t.Fatalf("survey matched another provider: %+v", got)
	}
	for _, suffix := range []string{"\n>\n? for shortcuts", "\nesc to cancel", "\n? for shortcuts · 1 task(s) · /tasks"} {
		if got := classifyDialog(antigravitySurveyFixture+suffix, "agy"); got.Class != DialogNone {
			t.Fatalf("survey above %q is not actionable: %+v", suffix, got)
		}
	}
}

// Reported live Claude Code 2.1.333 menu in GH#404.
const claudeLSPRecommendationFixture = `Install this LSP plugin?
1. Yes, install
2. Not now
3. Never for this plugin
4. Disable all LSP recommendations`

func TestClassifyDialogClaudeLSPRecommendation(t *testing.T) {
	state := classifyDialog(claudeLSPRecommendationFixture, "claude")
	if state.Class != "lsp_recommendation" || len(state.Options) != 4 || state.InputMode != "numbered" {
		t.Fatalf("LSP recommendation = %+v, want four actionable numbered choices", state)
	}
	for _, footer := range []string{"Enter to confirm · Esc to cancel", "Enter to confirm • Esc to cancel", "Enter to confirm\n· Esc to cancel"} {
		current := classifyDialog(claudeLSPRecommendationFixture+"\n"+footer, "claude")
		keys, err := resolveDialogAnswer(current, "option-4")
		if current.Class != DialogLSPRecommendation || len(current.Options) != 4 || err != nil || !reflect.DeepEqual(keys, []string{"4", "Enter"}) {
			t.Errorf("LSP choices with footer %q = %+v, keys=%v err=%v", footer, current, keys, err)
		}
	}
	for _, choice := range []string{"option-1", "option-2", "option-3", "option-4", "decline"} {
		want := strings.TrimPrefix(choice, "option-")
		if choice == "decline" {
			want = "2"
		}
		keys, err := resolveDialogAnswer(state, choice)
		if err != nil || !reflect.DeepEqual(keys, []string{want, "Enter"}) {
			t.Errorf("%s = (%v, %v), want %s + Enter", choice, keys, err, want)
		}
	}
	if got := classifyDialog("Earlier tool output: git reset --hard\n"+claudeLSPRecommendationFixture, "claude"); got.Class != "lsp_recommendation" {
		t.Fatalf("old transcript contaminated current LSP recommendation: %+v", got)
	}
	if got := classifyDialog(claudeLSPRecommendationFixture, "codex"); got.Class == "lsp_recommendation" {
		t.Fatalf("Claude-only recommendation assigned to another provider: %+v", got)
	}
}

// The transport records every command, including rejected input. Captures are
// restricted to the visible viewport. Modes can replace a dialog before input
// or Enter, or drop cursor navigation while reporting a successful send.
func setupDialogTransport(t *testing.T, capture, agent, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("recording tmux fixture requires a POSIX shell")
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
set -eu
root="$NTM_DIALOG_TEST_ROOT"
printf '%s\n' "$*" >> "$root/calls"
case "$1" in
  has-session) ;;
  list-panes)
    cat "$root/pane"
    ;;
  capture-pane)
    [ "$*" = 'capture-pane -t %42 -p -S 0' ] || exit 91
    if [ -f "$root/answered" ] ||
       { [ "$NTM_DIALOG_TEST_MODE" = stale-before-input ] && [ -f "$root/captured" ]; } ||
       { [ "$NTM_DIALOG_TEST_MODE" = stale-before-enter ] && [ -f "$root/choice" ]; }; then
      printf 'The task has resumed.\n❯\n'
    elif [ "$NTM_DIALOG_TEST_AGENT" = antigravity ] && [ -f "$root/choice" ] && [ "$NTM_DIALOG_TEST_MODE" != dropped-down ]; then
      cat "$root/selected"
    else
      cat "$root/before"
    fi
    : > "$root/captured"
    ;;
  send-keys)
    [ "$#" -eq 4 ] && [ "$2" = -t ] && [ "$3" = %42 ] || exit 92
    case "$4" in
      1|2|3|4) printf '%s' "$4" > "$root/choice" ;;
      Down) [ "$NTM_DIALOG_TEST_AGENT" = antigravity ] || exit 93; printf down > "$root/choice" ;;
      Enter) [ -s "$root/choice" ] || [ "$NTM_DIALOG_TEST_AGENT" = antigravity ] || exit 93; : > "$root/answered" ;;
      *) exit 94 ;;
    esac
    ;;
  *) exit 95 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "before"), []byte(capture), 0o600); err != nil {
		t.Fatal(err)
	}
	selected := strings.Replace(capture, "> Yes, I trust this folder\n  No, exit", "  Yes, I trust this folder\n> No, exit", 1)
	if err := os.WriteFile(filepath.Join(dir, "selected"), []byte(selected), 0o600); err != nil {
		t.Fatal(err)
	}
	slug := map[string]string{"claude": "cc", "codex": "cod", "antigravity": "agy"}[agent]
	if slug == "" {
		t.Fatalf("unknown dialog fixture agent %q", agent)
	}
	pane := "%42_NTM_SEP_1_NTM_SEP_proj__" + slug + "_1_NTM_SEP_" + agent + "_NTM_SEP_80_NTM_SEP_30_NTM_SEP_1_NTM_SEP_123_NTM_SEP_0_NTM_SEP_" + slug + "_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[]\n"
	if err := os.WriteFile(filepath.Join(dir, "pane"), []byte(pane), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_DIALOG_TEST_ROOT", dir)
	t.Setenv("NTM_DIALOG_TEST_MODE", mode)
	t.Setenv("NTM_DIALOG_TEST_AGENT", agent)
	previous := tmux.DefaultClient
	client := tmux.NewClient("")
	client.Binary = filepath.Join(dir, "tmux")
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previous })
	return filepath.Join(dir, "calls")
}

func TestLSPDialogInspectionIsReadOnly(t *testing.T) {
	logPath := setupDialogTransport(t, claudeLSPRecommendationFixture, "claude", "")
	out, err := GetDialogs(t.Context(), "proj", []string{"%42"})
	if err != nil || out == nil || !out.Success || len(out.Panes) != 1 || out.Panes[0].Dialog.Class != "lsp_recommendation" {
		t.Fatalf("GetDialogs = (%+v, %v), want the current LSP dialog", out, err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if !strings.HasPrefix(line, "has-session ") && !strings.HasPrefix(line, "list-panes ") && line != "capture-pane -t %42 -p -S 0" {
			t.Fatalf("dialog inspection sent unexpected command: %q", line)
		}
	}
}

func TestAnswerLSPDialogUsesCurrentChoices(t *testing.T) {
	for _, tc := range []struct {
		name, choice, mode string
		dryRun, success    bool
		keys               []string
	}{
		{"install", "option-1", "", false, true, []string{"1", "Enter"}},
		{"not now", "option-2", "", false, true, []string{"2", "Enter"}},
		{"never for this plugin", "option-3", "", false, true, []string{"3", "Enter"}},
		{"disable recommendations", "option-4", "", false, true, []string{"4", "Enter"}},
		{"decline", "decline", "", false, true, []string{"2", "Enter"}},
		{"preview", "option-4", "", true, true, nil},
		{"dialog gone before input", "option-4", "stale-before-input", false, false, nil},
		{"dialog gone before enter", "option-4", "stale-before-enter", false, false, []string{"4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := setupDialogTransport(t, claudeLSPRecommendationFixture, "claude", tc.mode)
			out, err := AnswerDialog(t.Context(), AnswerDialogOptions{
				Session: "proj", Panes: []string{"%42"}, Choice: tc.choice, DryRun: tc.dryRun,
			})
			if err != nil || out == nil || out.Success != tc.success || out.Before.Class != "lsp_recommendation" {
				t.Fatalf("AnswerDialog = (%+v, %v), want success=%v", out, err, tc.success)
			}
			if !reflect.DeepEqual(out.KeysSent, tc.keys) || out.Resolved != (tc.success && !tc.dryRun) {
				t.Fatalf("answer result = %+v, want keys=%v", out, tc.keys)
			}
			if tc.dryRun && (!reflect.DeepEqual(out.PlannedKeys, []string{"4", "Enter"}) || out.After.Class != out.Before.Class) {
				t.Fatalf("dry-run plan = %+v", out)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var sent []string
			for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				switch {
				case strings.HasPrefix(line, "has-session "), strings.HasPrefix(line, "list-panes "), line == "capture-pane -t %42 -p -S 0":
				case strings.HasPrefix(line, "send-keys -t %42 "):
					sent = append(sent, strings.TrimPrefix(line, "send-keys -t %42 "))
				default:
					t.Fatalf("unexpected dialog command: %q", line)
				}
			}
			if !reflect.DeepEqual(sent, tc.keys) {
				t.Fatalf("tmux sent %v, want %v; trace:\n%s", sent, tc.keys, calls)
			}
		})
	}
}

// Live fixture captured 2026-08-04 from a real Claude Code first boot.
const trustPromptFixture = `
 Quick safety check: Is this a project you created or one you trust? (Like your
 own code, a well-known open source project, or work from your team). If not,
 take a moment to review what's in this folder first.

 Claude Code'll be able to read, edit, and execute files here.

 Security guide

 ❯ 1. Yes, I trust this folder
   2. No, exit

 Enter to confirm · Esc to cancel
`

const rateLimitFixture = `
 You've reached your usage limit for this session.

   1. Wait for the limit to reset
 ❯ 2. Use extra usage beyond the included amount
   3. Upgrade my plan
`

const destructiveConfirmFixture = `
 Claude wants to run the following command:

   git push --force origin main

 Do you want to proceed?

 ❯ 1. Yes, run it
   2. Yes, and don't ask again for git push
   3. No, and tell Claude what to do differently
`

const codexPasteLimboFixture = `
transcript line
› [Pasted text #1 +48 lines]
  send a message
`

const usageOverlayFixture = `
 Usage

 Current session: 42% used
 Weekly limit: 18% used

 esc to close
`

const claudeUsageResetFixture = `
  Running tests on the rate limit handler.
  Status · Config · Usage
  Current week (all models)
  ███░░ 42% used
  Resets Dec 5 at 3pm (UTC)
  Esc to cancel
`

// Live Claude Code 2.1.335 "/usage" frames at 110 and 46 columns (#402): the
// tabbed settings panel, whose per-model breakdown mentions a rate limit.
const claudeSettingsUsageWideFixture = `❯ /usage

──────────────────────────────────────────────────────────────────────────────────────────────────────────────
  Settings  Status   Config   Usage   Stats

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

  ←/→ to switch · r to retry · Esc to close
`

const claudeSettingsUsageNarrowFixture = `❯ /usage

──────────────────────────────────────────────
  Settings  Status   Config   Usage   Stats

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

  ←/→ to switch · r to retry · Esc to close
`

const idleClaudeFixture = `
 some transcript

 ❯ Try "refactor <filepath>"
`

func TestClassifyDialog_Fixtures(t *testing.T) {
	cases := []struct {
		name    string
		capture string
		agent   string
		want    string
	}{
		{"trust prompt", trustPromptFixture, "claude", DialogTrustPrompt},
		{"rate limit options", rateLimitFixture, "claude", DialogRateLimitOptions},
		{"destructive confirm", destructiveConfirmFixture, "claude", DialogDestructiveConfirm},
		{"codex paste limbo", codexPasteLimboFixture, "codex", DialogPasteLimbo},
		{"usage overlay", usageOverlayFixture, "claude", DialogUsageOverlay},
		{"usage reset overlay", claudeUsageResetFixture, "claude", DialogUsageOverlay},
		{"usage reset scrolled", "Resets in 3 hours\nEsc to cancel", "claude", DialogUsageOverlay},
		{"settings usage tab, wide", claudeSettingsUsageWideFixture, "claude", DialogUsageOverlay},
		{"settings usage tab, narrow", claudeSettingsUsageNarrowFixture, "claude", DialogUsageOverlay},
		{"settings usage tab dismissed", claudeSettingsUsageWideFixture + idleClaudeFixture, "claude", DialogNone},
		{"old destructive menu above usage", destructiveConfirmFixture + claudeUsageResetFixture, "claude", DialogUsageOverlay},
		{"new destructive menu below usage", claudeUsageResetFixture + destructiveConfirmFixture, "claude", DialogDestructiveConfirm},
		{"usage overlay dismissed", claudeUsageResetFixture + idleClaudeFixture, "claude", DialogNone},
		{"usage screen in another provider", claudeUsageResetFixture, "codex", DialogNone},
		{"idle composer is none", idleClaudeFixture, "claude", DialogNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyDialog(tc.capture, tc.agent)
			if got.Class != tc.want {
				t.Fatalf("classifyDialog(%s) = %s, want %s (options: %s)", tc.name, got.Class, tc.want, describeOptions(got.Options))
			}
		})
	}
}

func TestClassifyDialog_ExtractsOptionsAndSelection(t *testing.T) {
	state := classifyDialog(trustPromptFixture, "claude")
	if len(state.Options) != 2 {
		t.Fatalf("expected 2 options, got %s", describeOptions(state.Options))
	}
	if !state.Options[0].Selected || state.Options[1].Selected {
		t.Fatalf("expected option 1 selected, option 2 not: %+v", state.Options)
	}
	if !strings.Contains(state.Options[1].Label, "No, exit") {
		t.Fatalf("option 2 label = %q", state.Options[1].Label)
	}
}

func TestResolveDialogAnswer_DestructivePolicy(t *testing.T) {
	state := classifyDialog(destructiveConfirmFixture, "claude")
	if state.Class != DialogDestructiveConfirm {
		t.Fatalf("fixture must classify destructive, got %s", state.Class)
	}
	// Accept-side answers refused, whether direct or by option number.
	for _, choice := range []string{"option-1", "option-2"} {
		if _, err := resolveDialogAnswer(state, choice); err == nil || !strings.Contains(err.Error(), "POLICY_REFUSED") {
			t.Fatalf("choice %s must be POLICY_REFUSED, got err=%v", choice, err)
		}
	}
	// Decline-side allowed both ways.
	keys, err := resolveDialogAnswer(state, "option-3")
	if err != nil || len(keys) != 2 || keys[0] != "3" {
		t.Fatalf("option-3 should type 3+Enter, got %v err=%v", keys, err)
	}
	keys, err = resolveDialogAnswer(state, "decline")
	if err != nil || keys[0] != "3" {
		t.Fatalf("decline should pick option 3, got %v err=%v", keys, err)
	}
}

func TestResolveDialogAnswer_ExtraUsage(t *testing.T) {
	state := classifyDialog(rateLimitFixture, "claude")
	keys, err := resolveDialogAnswer(state, "extra-usage")
	if err != nil || keys[0] != "2" {
		t.Fatalf("extra-usage should pick option 2, got %v err=%v", keys, err)
	}
	if _, err := resolveDialogAnswer(classifyDialog(trustPromptFixture, "claude"), "extra-usage"); err == nil {
		t.Fatal("extra-usage on a trust prompt must error")
	}
}

func TestResolveDialogAnswer_DismissAndNone(t *testing.T) {
	keys, err := resolveDialogAnswer(classifyDialog(rateLimitFixture+claudeUsageResetFixture, "claude"), "dismiss")
	if err != nil || len(keys) != 1 || keys[0] != "Escape" {
		t.Fatalf("dismiss = %v err=%v", keys, err)
	}
	if _, err := resolveDialogAnswer(DialogState{Class: DialogNone}, "dismiss"); err == nil {
		t.Fatal("answering a pane with no dialog must error")
	}
}

// bd-70c00: Resolved used to be `After == None || After != Before`, so a
// dialog REPLACED by a different dialog reported resolved:true with a modal
// still blocking the pane. The caller then sent work the new dialog swallowed
// — success without verified effect, the exact failure ntm-epu6 exists to
// eliminate.
func TestApplyDialogResolution(t *testing.T) {
	tests := []struct {
		name           string
		before, after  string
		wantResolved   bool
		wantSuccess    bool
		wantFollowUp   string
		wantErrContain string
	}{
		{
			name: "dialog cleared", before: DialogDestructiveConfirm, after: DialogNone,
			wantResolved: true, wantSuccess: true,
		},
		{
			name: "same dialog still present", before: DialogTrustPrompt, after: DialogTrustPrompt,
			wantResolved: false, wantSuccess: false,
			wantErrContain: "still present",
		},
		{
			name: "answering surfaced a DIFFERENT dialog", before: DialogDestructiveConfirm, after: DialogRateLimitOptions,
			wantResolved: false, wantSuccess: false,
			wantFollowUp:   DialogRateLimitOptions,
			wantErrContain: "follow-up dialog",
		},
		{
			name: "post-answer capture failed", before: DialogTrustPrompt, after: DialogUnknown,
			wantResolved: false, wantSuccess: false,
			wantFollowUp:   DialogUnknown,
			wantErrContain: "follow-up dialog",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			out := &AnswerDialogOutput{
				RobotResponse: NewRobotResponse(true),
				Before:        DialogState{Class: tt.before},
				After:         DialogState{Class: tt.after},
			}
			applyDialogResolution(out)

			if out.Resolved != tt.wantResolved {
				t.Fatalf("Resolved = %v, want %v (before=%s after=%s)", out.Resolved, tt.wantResolved, tt.before, tt.after)
			}
			if out.Success != tt.wantSuccess {
				t.Fatalf("Success = %v, want %v", out.Success, tt.wantSuccess)
			}
			if out.FollowUpDialog != tt.wantFollowUp {
				t.Fatalf("FollowUpDialog = %q, want %q", out.FollowUpDialog, tt.wantFollowUp)
			}
			if tt.wantErrContain != "" && !strings.Contains(out.Error, tt.wantErrContain) {
				t.Fatalf("Error = %q, want it to mention %q", out.Error, tt.wantErrContain)
			}
		})
	}
}

// Live captures from GH#325, not inferred provider layouts. Claude's default
// selection is the DECLINE option and differs from Antigravity's default.
const claudeCursorTrustFixture = `
 Accessing workspace:
 /tmp/project
 Quick safety check: Is this a project you created or one you trust?
 Claude Code'll be able to read, edit, and execute files here.
 Security guide
 ❯ No, exit
   Yes, I trust this folder
 Enter to confirm · Esc to cancel
`

const antigravityCursorTrustFixture = `
Accessing workspace:
/tmp/project
Do you trust the contents of this project?
Antigravity CLI requires permission to read, edit, and execute files here.
> Yes, I trust this folder
  No, exit
  ↑/↓ Navigate · enter Confirm
`

// Captures from Codex 0.177.4 and Antigravity 1.5.30 in GH#437.
const codexFolderTrustFixture = `  Folder access
  /path/to/project

  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings
  can run code automatically, even without a model request. Continue only if you trust these files. Your trust
  decision will be saved.

› 1. Trust and continue
  2. Back to Agent Command Center

  enter continue · esc back · ⌃c quit
`

const antigravityFolderTrustFixture = `Accessing workspace:

/path/to/project

Do you trust the contents of this project?

Antigravity CLI requires permission to read, edit, and execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
                                                                                             auto · Gemini 4 Neon · high
`

func TestDialogCurrentFolderTrustFormats(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, capture, kind, mode string
		labels                    []string
		decline                   []string
	}{
		{"codex", codexFolderTrustFixture, "codex", "numbered", []string{"Trust and continue", "Back to Agent Command Center"}, []string{"2", "Enter"}},
		{"antigravity", antigravityFolderTrustFixture, "antigravity", "cursor", []string{"Yes, I trust this folder", "No, exit"}, []string{"Down", "Enter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := classifyDialog(tc.capture, tc.kind, 120)
			if state.Class != DialogTrustPrompt || state.InputMode != tc.mode || len(state.Options) != 2 || !state.Options[0].Selected || state.Options[1].Selected {
				t.Fatalf("current folder-trust menu = %+v", state)
			}
			for i, label := range tc.labels {
				if state.Options[i].Number != i+1 || state.Options[i].Label != label {
					t.Fatalf("option %d = %+v, want %q", i+1, state.Options[i], label)
				}
			}
			if keys, err := resolveDialogAnswer(state, "decline"); err != nil || !reflect.DeepEqual(keys, tc.decline) {
				t.Fatalf("decline = %v, %v, want %v", keys, err, tc.decline)
			}
			changed := strings.Replace(tc.capture, "/path/to/project", "/path/to/different-project", 1)
			if err := verifyDialogFrame(state, classifyDialog(changed, tc.kind, 120)); err == nil {
				t.Fatal("identical choices in a different workspace must require a fresh decision")
			}
			moved := strings.Replace(tc.capture, "› 1. Trust and continue\n  2. Back", "  1. Trust and continue\n› 2. Back", 1)
			if tc.kind == "antigravity" {
				moved = strings.Replace(tc.capture, "> Yes, I trust this folder\n  No, exit", "  Yes, I trust this folder\n> No, exit", 1)
			}
			if err := verifyDialogFrame(state, classifyDialog(moved, tc.kind, 120)); err != nil {
				t.Fatalf("moving the selected option changed the decision identity: %v", err)
			}
			for _, suffix := range []string{"\n› Explain this trust prompt\n? for shortcuts", "\n>\n? for shortcuts", "\nThe workspace is ready.", "\n```"} {
				if got := classifyDialog(tc.capture+suffix, tc.kind, 120); got.Class != DialogNone {
					t.Errorf("stale menu below %q became actionable: %+v", suffix, got)
				}
			}
		})
	}
	if state := classifyDialog(strings.Replace(antigravityFolderTrustFixture, "↑/↓ Navigate · enter Confirm", "", 1), "antigravity"); state.Class != DialogNone {
		t.Fatalf("a model status row cannot authorize a cursor menu by itself: %+v", state)
	}
}

func setupFolderTrustDialogTransport(t *testing.T, provider, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("recording tmux fixture requires a POSIX shell")
	}
	capture, kind, command, ready := codexFolderTrustFixture, "cod", "codex", "›\n? for shortcuts\n"
	selected := strings.Replace(capture, "› 1. Trust and continue\n  2. Back", "  1. Trust and continue\n› 2. Back", 1)
	if provider == "antigravity" {
		capture, kind, command, ready = antigravityFolderTrustFixture, "agy", "agy", ">\n? for shortcuts\n"
		selected = strings.Replace(capture, "> Yes, I trust this folder\n  No, exit", "  Yes, I trust this folder\n> No, exit", 1)
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
set -eu
root="$NTM_TRUST_DIALOG_ROOT"
mode="$NTM_TRUST_DIALOG_MODE"
printf '%s\n' "$*" >> "$root/calls"
case "$1" in
  has-session) [ "$3" = '=proj' ] || exit 90 ;;
  list-panes) cat "$root/panes" ;;
  capture-pane)
    [ "$*" = 'capture-pane -t %42 -p -S 0' ] || exit 91
    if [ -f "$root/answered" ] ||
       { [ "$mode" = stale-before-input ] && [ -f "$root/captured" ]; } ||
       { [ "$mode" = stale-before-enter ] && [ -f "$root/choice" ]; }; then
      cat "$root/ready"
    else
      frame=before
      if [ -f "$root/choice" ]; then frame="option-$(cat "$root/choice")"; fi
      if { [ "$mode" = workspace-before-input ] && [ -f "$root/captured" ]; } ||
         { [ "$mode" = workspace-before-enter ] && [ -f "$root/choice" ]; }; then
        frame="changed-$frame"
      fi
      cat "$root/$frame"
    fi
    : > "$root/captured"
    ;;
  send-keys)
    [ "$#" -eq 4 ] && [ "$2" = -t ] && [ "$3" = %42 ] || exit 92
    case "$4" in
      1|Up) printf '1' > "$root/choice" ;;
      2|Down) if [ "$mode" != dropped-navigation ]; then printf '2' > "$root/choice"; fi ;;
      Enter|Escape) : > "$root/answered" ;;
      *) exit 93 ;;
    esac
    ;;
  *) exit 94 ;;
esac
`
	for name, content := range map[string]string{
		"before": capture, "option-1": capture, "option-2": selected, "ready": ready,
		"changed-before":   strings.Replace(capture, "/path/to/project", "/path/to/different-project", 1),
		"changed-option-1": strings.Replace(capture, "/path/to/project", "/path/to/different-project", 1),
		"changed-option-2": strings.Replace(selected, "/path/to/project", "/path/to/different-project", 1),
		"panes":            fmt.Sprintf("%%42_NTM_SEP_1_NTM_SEP_proj__%s_1_NTM_SEP_%s_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_123_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[]\n", kind, command, kind),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "tmux")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TRUST_DIALOG_ROOT", dir)
	t.Setenv("NTM_TRUST_DIALOG_MODE", mode)
	previous := tmux.DefaultClient
	client := tmux.NewClient("")
	client.Binary = path
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previous })
	return filepath.Join(dir, "calls")
}

func TestCurrentFolderTrustDialogSurfaces(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	for _, provider := range []string{"codex", "antigravity"} {
		t.Run(provider+"/inspect", func(t *testing.T) {
			logPath := setupFolderTrustDialogTransport(t, provider, "")
			out, err := GetDialogs(t.Context(), "proj", []string{"%42"})
			if err != nil || out == nil || !out.Success || len(out.Panes) != 1 || out.Panes[0].Target != "%42" || out.Panes[0].Dialog.Class != DialogTrustPrompt {
				t.Fatalf("GetDialogs = %+v, %v", out, err)
			}
			if ready, reason := tmux.ComposerReadyForDelivery(t.Context(), "%42", tmux.AgentType(provider), 120); ready || reason == "" {
				t.Fatalf("trust menu permitted prompt delivery: ready=%v reason=%q", ready, reason)
			}
			capture := codexFolderTrustFixture
			if provider == "antigravity" {
				capture = antigravityFolderTrustFixture
			}
			classifier := NewStateClassifier("%42", &ClassifierConfig{AgentType: provider})
			classifier.currentState = StateWaiting
			activity, err := classifier.ClassifyWithOutput(capture)
			if err != nil || activity == nil || activity.State == StateWaiting {
				t.Fatalf("new trust menu retained a dispatchable activity state: %+v, %v", activity, err)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				if !strings.HasPrefix(line, "has-session ") && !strings.HasPrefix(line, "list-panes ") && line != "capture-pane -t %42 -p -S 0" {
					t.Fatalf("inspection or readiness sent input without a choice: %q", line)
				}
			}
		})
		for _, tc := range []struct {
			name, choice, mode string
			dryRun, success    bool
			partial            bool
		}{
			{name: "decline", choice: "decline", success: true},
			{name: "explicit trust", choice: "option-1", success: true},
			{name: "preview trust", choice: "option-1", dryRun: true, success: true},
			{name: "missing choice"},
			{name: "dialog gone before input", choice: "decline", mode: "stale-before-input"},
			{name: "different workspace before input", choice: "option-1", mode: "workspace-before-input"},
			{name: "dialog gone before enter", choice: "decline", mode: "stale-before-enter", partial: true},
			{name: "different workspace before enter", choice: "decline", mode: "workspace-before-enter", partial: true},
			{name: "lost cursor navigation", choice: "decline", mode: "dropped-navigation", partial: true},
		} {
			if tc.mode == "dropped-navigation" && provider != "antigravity" {
				continue
			}
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				logPath := setupFolderTrustDialogTransport(t, provider, tc.mode)
				planned := []string{"2", "Enter"}
				if tc.choice == "option-1" {
					planned = []string{"1", "Enter"}
				}
				if provider == "antigravity" {
					planned = []string{"Down", "Enter"}
					if tc.choice == "option-1" {
						planned = []string{"Enter"}
					}
				}
				var wantKeys []string
				if tc.success && !tc.dryRun {
					wantKeys = planned
				} else if tc.partial {
					wantKeys = planned[:1]
				}
				out, err := AnswerDialog(t.Context(), AnswerDialogOptions{Session: "proj", Panes: []string{"%42"}, Choice: tc.choice, DryRun: tc.dryRun})
				if err != nil || out == nil || out.Success != tc.success || out.Before.Class != DialogTrustPrompt || out.Target != "%42" {
					t.Fatalf("AnswerDialog = %+v, %v, want success=%v", out, err, tc.success)
				}
				if !reflect.DeepEqual(out.KeysSent, wantKeys) || out.Resolved != (tc.success && !tc.dryRun) {
					t.Fatalf("answer = %+v, want keys %v", out, wantKeys)
				}
				if tc.dryRun && (!reflect.DeepEqual(out.PlannedKeys, planned) || out.After.Class != DialogTrustPrompt) {
					t.Fatalf("dry run failed to preserve the trust gate: %+v", out)
				}
				calls, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				var sent []string
				for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
					if strings.HasPrefix(line, "send-keys -t %42 ") {
						sent = append(sent, strings.TrimPrefix(line, "send-keys -t %42 "))
					} else if !strings.HasPrefix(line, "has-session ") && !strings.HasPrefix(line, "list-panes ") && line != "capture-pane -t %42 -p -S 0" {
						t.Fatalf("unexpected dialog command: %q", line)
					}
				}
				if !reflect.DeepEqual(sent, wantKeys) {
					t.Fatalf("transport sent %v, want %v; trace:\n%s", sent, wantKeys, calls)
				}
			})
		}
	}
}

const grokHotkeyTrustFixture = `
/tmp/project
Grok Build may run or modify contents in this directory,
posing security risks.
Yes, proceed                 y
No, quit                     n
`

func TestDialogUnnumberedProviderProtocols(t *testing.T) {
	for _, tc := range []struct {
		name, capture, agent, mode, choice string
		keys                               []string
	}{
		{"claude accept is second", claudeCursorTrustFixture, "claude", "cursor", "option-2", []string{"Down", "Enter"}},
		{"claude decline is selected", claudeCursorTrustFixture, "claude", "cursor", "decline", []string{"Enter"}},
		{"bullet-separated controls", strings.ReplaceAll(claudeCursorTrustFixture, "·", "•"), "claude", "cursor", "decline", []string{"Enter"}},
		{"Escape spelling", strings.ReplaceAll(claudeCursorTrustFixture, "Esc", "Escape"), "claude", "cursor", "decline", []string{"Enter"}},
		{"controls on separate rows", strings.ReplaceAll(claudeCursorTrustFixture, " · ", "\n"), "claude", "cursor", "decline", []string{"Enter"}},
		{"antigravity decline is second", antigravityCursorTrustFixture, "antigravity", "cursor", "decline", []string{"Down", "Enter"}},
		{"antigravity accept is selected", antigravityCursorTrustFixture, "antigravity", "cursor", "option-1", []string{"Enter"}},
		{"grok accept is immediate", grokHotkeyTrustFixture, "grok", "hotkey", "option-1", []string{"y"}},
		{"grok decline is immediate", grokHotkeyTrustFixture, "grok", "hotkey", "decline", []string{"n"}},
		{"numbered still works", trustPromptFixture, "claude", "numbered", "decline", []string{"2", "Enter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := classifyDialog(tc.capture, tc.agent)
			if state.Class != DialogTrustPrompt || state.InputMode != tc.mode || len(state.Options) != 2 {
				t.Fatalf("unexpected classification: %+v", state)
			}
			for i, option := range state.Options {
				if option.Number != i+1 {
					t.Fatalf("unstable display order: %+v", state.Options)
				}
			}
			keys, err := resolveDialogAnswer(state, tc.choice)
			if err != nil || !reflect.DeepEqual(keys, tc.keys) {
				t.Fatalf("answer = %v, %v; want %v", keys, err, tc.keys)
			}
		})
	}
}

// Live captures from GH#437: Codex 0.177.4 and Antigravity CLI 1.5.30.
const codexCurrentTrustFixture = `  Folder access
  /path/to/project

  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings
  can run code automatically, even without a model request. Continue only if you trust these files. Your trust
  decision will be saved.

› 1. Trust and continue
  2. Back to Agent Command Center

  enter continue · esc back · ⌃c quit
`

const antigravityCurrentTrustFixture = `Accessing workspace:

/path/to/project

Do you trust the contents of this project?

Antigravity CLI requires permission to read, edit, and execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
                                                                                             auto · Gemini 4 Neon · high
`

func TestDialogCurrentProviderTrustPrompts(t *testing.T) {
	for _, tc := range []struct {
		name, capture, agent, mode string
		labels                     []string
		accept, decline            []string
	}{
		{"codex", codexCurrentTrustFixture, "codex", "numbered", []string{"Trust and continue", "Back to Agent Command Center"}, []string{"1", "Enter"}, []string{"2", "Enter"}},
		{"codex alias", codexCurrentTrustFixture, "cod", "numbered", []string{"Trust and continue", "Back to Agent Command Center"}, []string{"1", "Enter"}, []string{"2", "Enter"}},
		{"codex after closed historical menu", "```text\n" + codexCurrentTrustFixture + "```\n" + codexCurrentTrustFixture, "codex", "numbered", []string{"Trust and continue", "Back to Agent Command Center"}, []string{"1", "Enter"}, []string{"2", "Enter"}},
		{"later ordinary numbered menu", codexCurrentTrustFixture + "\nThe dialog changed.\n❯ 1. Trust the new folder\n  2. No, exit", "codex", "numbered", []string{"Trust the new folder", "No, exit"}, []string{"1", "Enter"}, []string{"2", "Enter"}},
		{"antigravity", antigravityCurrentTrustFixture, "antigravity", "cursor", []string{"Yes, I trust this folder", "No, exit"}, []string{"Enter"}, []string{"Down", "Enter"}},
		{"antigravity alias", antigravityCurrentTrustFixture, "agy", "cursor", []string{"Yes, I trust this folder", "No, exit"}, []string{"Enter"}, []string{"Down", "Enter"}},
		{"antigravity after closed historical menu", "~~~text\n" + antigravityCurrentTrustFixture + "~~~\n" + antigravityCurrentTrustFixture, "antigravity", "cursor", []string{"Yes, I trust this folder", "No, exit"}, []string{"Enter"}, []string{"Down", "Enter"}},
		{"cursor chevron", strings.Replace(antigravityCurrentTrustFixture, "> Yes", "› Yes", 1), "antigravity", "cursor", []string{"Yes, I trust this folder", "No, exit"}, []string{"Enter"}, []string{"Down", "Enter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := classifyDialog(tc.capture, tc.agent)
			wantOptions := []DialogOption{{Number: 1, Label: tc.labels[0], Selected: true}, {Number: 2, Label: tc.labels[1]}}
			if state.Class != DialogTrustPrompt || state.InputMode != tc.mode || !reflect.DeepEqual(state.Options, wantOptions) {
				t.Fatalf("current trust dialog = %+v, want %s with %+v", state, tc.mode, wantOptions)
			}
			for choice, want := range map[string][]string{"option-1": tc.accept, "option-2": tc.decline, "decline": tc.decline} {
				if keys, err := resolveDialogAnswer(state, choice); err != nil || !reflect.DeepEqual(keys, want) {
					t.Errorf("%s = %v, %v; want %v", choice, keys, err, want)
				}
			}
		})
	}
}

func TestDialogCurrentProviderChromeRejectsNonLiveMenus(t *testing.T) {
	const codexFooter = "enter continue · esc back · ⌃c quit"
	const navigation = "↑/↓ Navigate · enter Confirm"
	const status = "auto · Gemini 4 Neon · high"
	agyMenu := strings.SplitN(antigravityCurrentTrustFixture, "  "+navigation, 2)[0]
	for _, tc := range []struct{ name, capture, agent string }{
		{"codex stale composer", codexCurrentTrustFixture + "\n› Describe your task", "codex"},
		{"codex numbered composer", "› 1. Trust this library", "codex"},
		{"codex numbered draft", "› 1. Trust this library\n  2. No, inspect it", "codex"},
		{"codex second option marker without footer", "Trust this folder?\n  1. Trust and continue\n› 2. Back to Agent Command Center", "codex"},
		{"codex old menu above numbered composer", codexCurrentTrustFixture + "\n› 1. Trust this output", "codex"},
		{"codex old menu above numbered draft", codexCurrentTrustFixture + "\n› 1. Trust this output\n  2. No, inspect it", "codex"},
		{"codex markdown fence", "```text\n" + codexCurrentTrustFixture + "```", "codex"},
		{"codex unclosed markdown fence", "```text\n" + codexCurrentTrustFixture, "codex"},
		{"codex unclosed tilde fence", "~~~text\n" + codexCurrentTrustFixture, "codex"},
		{"codex response text", codexCurrentTrustFixture + "\nThe workspace is ready.", "codex"},
		{"codex duplicate footer", codexCurrentTrustFixture + codexFooter, "codex"},
		{"codex malformed footer", strings.Replace(codexCurrentTrustFixture, "⌃c quit", "⌃c close", 1), "codex"},
		{"codex footer with extra text", strings.Replace(codexCurrentTrustFixture, codexFooter, codexFooter+" · continue working", 1), "codex"},
		{"codex footer in claude", codexCurrentTrustFixture, "claude"},
		{"codex footer in antigravity", codexCurrentTrustFixture, "antigravity"},
		{"antigravity stale composer", antigravityCurrentTrustFixture + "\n> Describe your task", "antigravity"},
		{"antigravity markdown fence", "```text\n" + antigravityCurrentTrustFixture + "```", "antigravity"},
		{"antigravity unclosed markdown fence", "```text\n" + antigravityCurrentTrustFixture, "antigravity"},
		{"antigravity unclosed tilde fence", "~~~text\n" + antigravityCurrentTrustFixture, "antigravity"},
		{"antigravity tool result", "● Ran cat screen.txt\n  " + strings.ReplaceAll(antigravityCurrentTrustFixture, "\n", "\n  "), "antigravity"},
		{"antigravity response text", antigravityCurrentTrustFixture + "\nThe workspace is ready.", "antigravity"},
		{"antigravity status before navigation", agyMenu + status + "\n" + navigation, "antigravity"},
		{"antigravity status without navigation", agyMenu + status, "antigravity"},
		{"antigravity duplicate status", antigravityCurrentTrustFixture + status, "antigravity"},
		{"antigravity navigation after status", antigravityCurrentTrustFixture + navigation, "antigravity"},
		{"antigravity unknown effort", strings.Replace(antigravityCurrentTrustFixture, status, "auto · Gemini 4 Neon · unlimited", 1), "antigravity"},
		{"antigravity missing model", strings.Replace(antigravityCurrentTrustFixture, status, "auto · Gemini · high", 1), "antigravity"},
		{"antigravity extra status field", strings.Replace(antigravityCurrentTrustFixture, status, status+" · ready", 1), "antigravity"},
		{"antigravity status in codex", antigravityCurrentTrustFixture, "codex"},
		{"antigravity status in gemini", antigravityCurrentTrustFixture, "gemini"},
		{"antigravity status under numbered menu", strings.Replace(strings.Replace(antigravityCurrentTrustFixture, "> Yes", "> 1. Yes", 1), "  No, exit", "  2. No, exit", 1), "antigravity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if state := classifyDialog(tc.capture, tc.agent); state.Class != DialogNone {
				t.Fatalf("non-live or invalid menu is actionable: %+v", state)
			}
			if modal, active := agentpkg.LiveDecisionModal(tc.capture, agentpkg.AgentType(tc.agent), 120); active {
				t.Fatalf("non-live or invalid menu blocked delivery as %q", modal)
			}
		})
	}
}

func TestDialogCodexDeclineLabelIsExact(t *testing.T) {
	for _, label := range []string{"Back up files and delete the originals", "Back to Agent Command Center and delete files"} {
		t.Run(label, func(t *testing.T) {
			capture := strings.Replace(codexCurrentTrustFixture, "Trust and continue", label, 1)
			state := classifyDialog(capture, "codex")
			if state.Class != DialogDestructiveConfirm || declineSideLabel(label) {
				t.Fatalf("destructive Back label was treated as a decline: %+v", state)
			}
			if keys, err := resolveDialogAnswer(state, "option-1"); err == nil || !strings.Contains(err.Error(), "POLICY_REFUSED") || len(keys) != 0 {
				t.Fatalf("destructive acceptance not refused: keys=%v err=%v", keys, err)
			}
			if keys, err := resolveDialogAnswer(state, "decline"); err != nil || !reflect.DeepEqual(keys, []string{"2", "Enter"}) {
				t.Fatalf("decline = %v, %v; want the exact Back option", keys, err)
			}
		})
	}
}

func readDialogTransportCalls(t *testing.T, logPath string) (trace, sent []string) {
	t.Helper()
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	trace = strings.Split(strings.TrimSpace(string(calls)), "\n")
	for _, line := range trace {
		switch {
		case strings.HasPrefix(line, "has-session "), strings.HasPrefix(line, "list-panes "), line == "capture-pane -t %42 -p -S 0":
		case strings.HasPrefix(line, "send-keys -t %42 "):
			sent = append(sent, strings.TrimPrefix(line, "send-keys -t %42 "))
		default:
			t.Fatalf("unexpected dialog command: %q", line)
		}
	}
	return trace, sent
}

func TestCurrentTrustDialogInspectionAndPreviewAreReadOnly(t *testing.T) {
	for _, tc := range []struct {
		agent, capture, mode string
		planned              []string
	}{
		{"codex", codexCurrentTrustFixture, "numbered", []string{"2", "Enter"}},
		{"antigravity", antigravityCurrentTrustFixture, "cursor", []string{"Down", "Enter"}},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			logPath := setupDialogTransport(t, tc.capture, tc.agent, "")
			out, err := GetDialogs(t.Context(), "proj", []string{"%42"})
			if err != nil || out == nil || !out.Success || len(out.Panes) != 1 || out.Panes[0].Dialog.Class != DialogTrustPrompt || out.Panes[0].Dialog.InputMode != tc.mode || out.Panes[0].Target != "%42" {
				t.Fatalf("GetDialogs = (%+v, %v), want the current %s trust dialog", out, err, tc.agent)
			}
			answer, err := AnswerDialog(t.Context(), AnswerDialogOptions{Session: "proj", Panes: []string{"%42"}, Choice: "decline", DryRun: true})
			if err != nil || answer == nil || !answer.Success || answer.Resolved || len(answer.KeysSent) != 0 || !reflect.DeepEqual(answer.PlannedKeys, tc.planned) || answer.Before.Class != DialogTrustPrompt || !reflect.DeepEqual(answer.After, answer.Before) {
				t.Fatalf("dry-run answer = (%+v, %v), want plan %v without input", answer, err, tc.planned)
			}
			if trace, sent := readDialogTransportCalls(t, logPath); len(sent) != 0 {
				t.Fatalf("inspection or dry run sent %v; trace: %v", sent, trace)
			}
		})
	}
}

func TestAnswerCurrentTrustDialogsUsesProviderProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, agent, capture, choice, mode, wantError string
		success                                       bool
		keys                                          []string
	}{
		{"codex accept", "codex", codexCurrentTrustFixture, "option-1", "", "", true, []string{"1", "Enter"}},
		{"codex decline", "codex", codexCurrentTrustFixture, "decline", "", "", true, []string{"2", "Enter"}},
		{"antigravity accept", "antigravity", antigravityCurrentTrustFixture, "option-1", "", "", true, []string{"Enter"}},
		{"antigravity decline", "antigravity", antigravityCurrentTrustFixture, "decline", "", "", true, []string{"Down", "Enter"}},
		{"antigravity dropped Down", "antigravity", antigravityCurrentTrustFixture, "decline", "dropped-down", "requested option is not selected", false, []string{"Down"}},
		{"antigravity dialog gone before Enter", "antigravity", antigravityCurrentTrustFixture, "decline", "stale-before-enter", "dialog changed", false, []string{"Down"}},
		{"antigravity dialog gone before input", "antigravity", antigravityCurrentTrustFixture, "option-1", "stale-before-input", "dialog changed", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := setupDialogTransport(t, tc.capture, tc.agent, tc.mode)
			out, err := AnswerDialog(t.Context(), AnswerDialogOptions{Session: "proj", Panes: []string{"%42"}, Choice: tc.choice})
			if err != nil || out == nil || out.Success != tc.success || out.Resolved != tc.success || out.Before.Class != DialogTrustPrompt || !reflect.DeepEqual(out.KeysSent, tc.keys) {
				t.Fatalf("AnswerDialog = (%+v, %v), want success=%v keys=%v", out, err, tc.success, tc.keys)
			}
			if tc.wantError != "" && !strings.Contains(out.Error, tc.wantError) {
				t.Fatalf("Error = %q, want %q", out.Error, tc.wantError)
			}
			trace, sent := readDialogTransportCalls(t, logPath)
			if !reflect.DeepEqual(sent, tc.keys) {
				t.Fatalf("tmux sent %v, want %v; trace: %v", sent, tc.keys, trace)
			}
			if tc.agent == "antigravity" {
				for i, call := range trace {
					if call == "send-keys -t %42 Enter" && (i == 0 || trace[i-1] != "capture-pane -t %42 -p -S 0") {
						t.Fatalf("cursor Enter was not preceded by a fresh visible capture: %v", trace)
					}
				}
			}
		})
	}
}

func TestQuotedTrustDialogsNeverReceiveInput(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	for _, tc := range []struct{ name, agent, capture string }{
		{"codex backticks", "codex", "```text\n" + codexCurrentTrustFixture},
		{"codex tildes", "codex", "~~~text\n" + codexCurrentTrustFixture},
		{"antigravity backticks", "antigravity", "```text\n" + antigravityCurrentTrustFixture},
		{"antigravity tildes", "antigravity", "~~~text\n" + antigravityCurrentTrustFixture},
		{"antigravity tool result", "antigravity", "● Ran cat screen.txt\n  " + strings.ReplaceAll(antigravityCurrentTrustFixture, "\n", "\n  ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := setupDialogTransport(t, tc.capture, tc.agent, "")
			out, err := GetDialogs(t.Context(), "proj", []string{"%42"})
			if err != nil || out == nil || !out.Success || len(out.Panes) != 1 || out.Panes[0].Target != "%42" || out.Panes[0].Dialog.Class != DialogNone {
				t.Fatalf("quoted output became an actionable dialog: out=%+v err=%v", out, err)
			}
			answer, err := AnswerDialog(t.Context(), AnswerDialogOptions{Session: "proj", Panes: []string{"%42"}, Choice: "option-1"})
			if err != nil || answer == nil || answer.Success || answer.Resolved || answer.Before.Class != DialogNone || len(answer.KeysSent) != 0 {
				t.Fatalf("quoted output received an answer: out=%+v err=%v", answer, err)
			}
			if trace, sent := readDialogTransportCalls(t, logPath); len(sent) != 0 {
				t.Fatalf("quoted output sent %v; trace: %v", sent, trace)
			}
		})
	}
}

func TestDialogCursorNavigationUsesActualSelection(t *testing.T) {
	capture := "Usage limit reached\n  Wait for the limit to reset\n  Use extra usage\n❯ Upgrade my plan\nEnter to confirm"
	state := classifyDialog(capture, "claude")
	keys, err := resolveDialogAnswer(state, "extra-usage")
	if state.Class != DialogRateLimitOptions || err != nil || !reflect.DeepEqual(keys, []string{"Up", "Enter"}) {
		t.Fatalf("extra-usage = %v, %v, state=%+v", keys, err, state)
	}
	keys, err = resolveDialogAnswer(state, "option-1")
	if err != nil || !reflect.DeepEqual(keys, []string{"Up", "Up", "Enter"}) {
		t.Fatalf("option-1 = %v, %v", keys, err)
	}
}

func TestDialogUnnumberedRejectsNonLiveMenus(t *testing.T) {
	for _, capture := range []string{
		"We discussed trust.\nYes, that looks good\nNo, that is not necessary",
		"```text\n" + claudeCursorTrustFixture + "```",
		claudeCursorTrustFixture + "\n❯ Try refactoring a file",
		grokHotkeyTrustFixture + "\nThe workspace is ready.\n❯",
		trustPromptFixture + "\nThe job finished.\n❯",
		"trust\n1. Yes\ntext interrupting the menu\n2. No\nEnter to confirm",
		"trust\n1. Yes\n2. No\n3. Maybe\n4. A\n5. B\n6. C\n7. D\n8. E\n9. F\n10. G",
		"trust\nYes, proceed  y\nNo, quit  y",
	} {
		if state := classifyDialog(capture, "claude"); state.Class != DialogNone {
			t.Errorf("non-live/invalid menu classified as %+v: %q", state, capture)
		}
	}
}

func TestDialogUnnumberedDoesNotWeakenDestructivePolicy(t *testing.T) {
	for _, capture := range []string{
		"Run git push --force origin main?\n❯ Yes, run it\n  No, cancel\nEnter to confirm",
		"Run git reset --hard?\nYes, proceed  y\nNo, quit  n",
	} {
		state := classifyDialog(capture, "claude")
		if state.Class != DialogDestructiveConfirm {
			t.Fatalf("not classified destructive: %+v", state)
		}
		if keys, err := resolveDialogAnswer(state, "option-1"); err == nil || !strings.Contains(err.Error(), "POLICY_REFUSED") || len(keys) != 0 {
			t.Fatalf("destructive acceptance not refused: keys=%v err=%v", keys, err)
		}
		if _, err := resolveDialogAnswer(state, "decline"); err != nil {
			t.Fatalf("decline should remain possible: %v", err)
		}
	}
}

func TestDialogCursorAnswerFailsClosedWithoutUniqueSelection(t *testing.T) {
	for _, capture := range []string{
		strings.Replace(claudeCursorTrustFixture, "❯ No", "  No", 1),
		strings.Replace(claudeCursorTrustFixture, "   Yes", " ❯ Yes", 1),
	} {
		state := classifyDialog(capture, "claude")
		if state.Class != DialogTrustPrompt {
			t.Fatalf("gate must remain visible even without usable cursor: %+v", state)
		}
		if keys, err := resolveDialogAnswer(state, "option-2"); err == nil || len(keys) != 0 {
			t.Fatalf("ambiguous cursor allowed actuation: keys=%v err=%v", keys, err)
		}
	}
}

func TestDialogNewestMenuWins(t *testing.T) {
	capture := trustPromptFixture + "\nOld dialog answered\n" + claudeCursorTrustFixture
	state := classifyDialog(capture, "claude")
	if state.InputMode != "cursor" || len(state.Options) != 2 || state.Options[0].Label != "No, exit" {
		t.Fatalf("historical numbered menu displaced the live one: %+v", state)
	}
	for _, choice := range []string{"option-0", "option-3", "option-9999999999999999999999999", "approve"} {
		if keys, err := resolveDialogAnswer(state, choice); err == nil || len(keys) != 0 {
			t.Errorf("invalid choice %q actuated: keys=%v err=%v", choice, keys, err)
		}
	}
}

func TestCursorDialogRequiresVerifiedSelectionBeforeEnter(t *testing.T) {
	before := classifyDialog(claudeCursorTrustFixture, "claude")
	selected := strings.Replace(claudeCursorTrustFixture, "❯ No, exit\n   Yes, I trust this folder", "  No, exit\n ❯ Yes, I trust this folder", 1)
	if err := verifyCursorDialogSelection(before, classifyDialog(selected, "claude"), "option-2"); err != nil {
		t.Fatalf("correctly selected option refused: %v", err)
	}
	for _, capture := range []string{
		claudeCursorTrustFixture,      // dropped Down: decline remains selected
		idleClaudeFixture,             // original dialog vanished
		antigravityCursorTrustFixture, // option order changed
		strings.Replace(selected, "trust this folder", "trust a different folder", 1),
		"git reset --hard\n" + selected, // destructive follow-up
	} {
		if err := verifyCursorDialogSelection(before, classifyDialog(capture, "claude"), "option-2"); err == nil {
			t.Errorf("unverified Enter was permitted: %q", capture)
		}
	}
	if err := verifyCursorDialogSelection(before, before, "decline"); err != nil {
		t.Fatalf("already-selected decline refused: %v", err)
	}
}

func TestClassifyDialogRespectsNarrowPaneWidth(t *testing.T) {
	t.Parallel()
	// Simulate a 28-column narrow pane where hard wrapping + spacing push the
	// modal heading beyond the default 80-column 20-line gateTailBaseLines window.
	narrowLSP := strings.Join([]string{
		"Install",
		"this",
		"LSP",
		"plugin?",
		"",
		"1.",
		"Yes,",
		"install",
		"",
		"2.",
		"Not",
		"now",
		"",
		"3.",
		"Never",
		"for",
		"this",
		"plugin",
		"",
		"4.",
		"Disable",
		"all",
		"LSP",
		"recommendations",
		"",
		"Enter",
		"to",
		"confirm",
		"·",
		"Esc",
		"to",
		"cancel",
	}, "\n")
	if got0 := classifyDialog(narrowLSP, "claude", 0); got0.Class == DialogLSPRecommendation {
		t.Fatalf("expected width=0 to clip narrow %d-line LSP modal, got %+v", len(strings.Split(narrowLSP, "\n")), got0)
	}
	if got := classifyDialog(narrowLSP, "claude", 28); got.Class != DialogLSPRecommendation || len(got.Options) != 4 {
		t.Fatalf("narrow pane LSP dialog = %+v, want %s with 4 options", got, DialogLSPRecommendation)
	}

	narrowUsage := strings.Join([]string{
		"Status · Config · Usage",
		"",
		"Current session",
		"███░░░░░ 40% used",
		"Resets in 2 hours",
		"",
		"Current week (all models)",
		"████░░░░ 52% used",
		"Resets Dec 5 at 3pm (UTC)",
		"",
		"Current week (Sonnet only)",
		"██░░░░░░ 25% used",
		"Resets Dec 5 at 3pm (UTC)",
		"",
		"Extra usage",
		"Extra usage not enabled",
		"",
		"Esc to cancel",
	}, "\n")
	gotUsage := classifyDialog(narrowUsage, "claude", 28)
	if gotUsage.Class != DialogUsageOverlay || gotUsage.Evidence != "Status · Config · Usage" {
		t.Fatalf("narrow pane usage overlay = %+v, want %s with full header evidence", gotUsage, DialogUsageOverlay)
	}
}
