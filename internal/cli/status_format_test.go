package cli

import (
	"errors"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

func TestFormatDuration(t *testing.T) {

	tests := []struct {
		name string
		in   time.Duration
		want string
	}{
		{name: "seconds", in: 45 * time.Second, want: "45s"},
		{name: "minutes", in: 5 * time.Minute, want: "5m"},
		{name: "hours+minutes", in: 2*time.Hour + 15*time.Minute, want: "2h15m"},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := formatDuration(tc.in); got != tc.want {
				t.Errorf("formatDuration(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPaneLabel(t *testing.T) {

	session := "myproject"
	pane := tmux.Pane{Index: 2, Title: "myproject__cc_2"}
	if got := paneLabel(session, pane); got != "cc_2" {
		t.Errorf("paneLabel trimmed prefix = %q, want %q", got, "cc_2")
	}

	pane.Title = "custom-title"
	if got := paneLabel(session, pane); got != "custom-title" {
		t.Errorf("paneLabel custom title = %q, want %q", got, "custom-title")
	}

	pane.Title = "   "
	if got := paneLabel(session, pane); got != "pane 2" {
		t.Errorf("paneLabel empty title = %q, want %q", got, "pane 2")
	}
}

func TestRenderProgressBar(t *testing.T) {

	if got := renderProgressBar(50, 0); got != "" {
		t.Errorf("renderProgressBar width 0 = %q, want empty", got)
	}

	bar := renderProgressBar(-10, 4)
	if bar != "[----]" {
		t.Errorf("renderProgressBar negative percent = %q, want %q", bar, "[----]")
	}

	bar = renderProgressBar(150, 3)
	if bar != "[===]" {
		t.Errorf("renderProgressBar >100 percent = %q, want %q", bar, "[===]")
	}

	bar = renderProgressBar(50, 4)
	if bar != "[==--]" {
		t.Errorf("renderProgressBar 50%% = %q, want %q", bar, "[==--]")
	}
}

func TestModelNameForPane(t *testing.T) {
	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })

	cfg = nil

	defaults := config.DefaultModels()
	// The built-in Claude launch model is delegated to Claude Code (ntm#334);
	// estimates still run against the Claude family instead of vanishing.
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentClaude}); got != config.ClaudeEstimationModel {
		t.Errorf("default claude model = %q, want %q", got, config.ClaudeEstimationModel)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentCodex}); got != defaults.DefaultCodex {
		t.Errorf("default codex model = %q, want %q", got, defaults.DefaultCodex)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentGemini}); got != defaults.DefaultGemini {
		t.Errorf("default gemini model = %q, want %q", got, defaults.DefaultGemini)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentGrok}); got != defaults.DefaultGrok {
		t.Errorf("default grok model = %q, want %q", got, defaults.DefaultGrok)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentOllama}); got != defaults.DefaultOllama {
		t.Errorf("default ollama model = %q, want %q", got, defaults.DefaultOllama)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentUser}); got != "" {
		t.Errorf("default user model = %q, want empty", got)
	}

	cfg = config.Default()
	cfg.Models.DefaultClaude = "claude-test"
	cfg.Models.DefaultCodex = "codex-test"
	cfg.Models.DefaultGemini = "gemini-test"
	cfg.Models.DefaultGrok = "grok-test"
	cfg.Models.DefaultOllama = "ollama-test"

	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentClaude}); got != "claude-test" {
		t.Errorf("cfg claude model = %q", got)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentCodex}); got != "codex-test" {
		t.Errorf("cfg codex model = %q", got)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentGemini}); got != "gemini-test" {
		t.Errorf("cfg gemini model = %q", got)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentType("xai-grok-build")}); got != "grok-test" {
		t.Errorf("cfg grok alias model = %q", got)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentOllama}); got != "ollama-test" {
		t.Errorf("cfg ollama model = %q", got)
	}

	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentClaude, Variant: "custom-variant"}); got != "custom-variant" {
		t.Errorf("variant override = %q", got)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentType("ollama"), Variant: "mistral"}); got != "mistral" {
		t.Errorf("ollama variant override = %q", got)
	}
}

func TestSessionPanePresentationCanonicalizesAliases(t *testing.T) {

	th := theme.CatppuccinMocha
	ic := icons.ASCII

	tests := []struct {
		name      string
		agentType tmux.AgentType
		wantColor string
		wantIcon  string
	}{
		{name: "claude alias", agentType: tmux.AgentType("claude_code"), wantColor: string(th.Claude), wantIcon: ic.Claude},
		{name: "codex alias", agentType: tmux.AgentType("openai-codex"), wantColor: string(th.Codex), wantIcon: ic.Codex},
		{name: "gemini alias", agentType: tmux.AgentType("google-gemini"), wantColor: string(th.Gemini), wantIcon: ic.Gemini},
		{name: "grok alias", agentType: tmux.AgentType("xai-grok-build"), wantColor: string(th.Pink), wantIcon: ic.Robot},
		{name: "cursor", agentType: tmux.AgentCursor, wantColor: string(th.Cursor), wantIcon: ic.Cursor},
		{name: "windsurf alias", agentType: tmux.AgentType("ws"), wantColor: string(th.Windsurf), wantIcon: ic.Windsurf},
		{name: "aider", agentType: tmux.AgentAider, wantColor: string(th.Aider), wantIcon: ic.Aider},
		{name: "ollama", agentType: tmux.AgentOllama, wantColor: string(th.Ollama), wantIcon: ic.Ollama},
		{name: "user", agentType: tmux.AgentUser, wantColor: string(th.User), wantIcon: ic.Terminal},
		{name: "unknown", agentType: tmux.AgentType("mystery"), wantColor: string(th.Overlay), wantIcon: ic.Robot},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gotColor, gotIcon := sessionPanePresentation(tmux.Pane{Type: tc.agentType}, th, ic)
			if gotColor != tc.wantColor {
				t.Fatalf("sessionPanePresentation(%q) color = %q, want %q", tc.agentType, gotColor, tc.wantColor)
			}
			if gotIcon != tc.wantIcon {
				t.Fatalf("sessionPanePresentation(%q) icon = %q, want %q", tc.agentType, gotIcon, tc.wantIcon)
			}
		})
	}
}

func TestModelNameForPaneCanonicalizesAliases(t *testing.T) {

	oldCfg := cfg
	cfg = nil
	t.Cleanup(func() { cfg = oldCfg })

	aliasDefaults := config.DefaultModels()
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentType("claude_code")}); got != config.ClaudeEstimationModel {
		t.Fatalf("claude alias model = %q, want %q", got, config.ClaudeEstimationModel)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentType("openai-codex")}); got != aliasDefaults.DefaultCodex {
		t.Fatalf("codex alias model = %q, want %q", got, aliasDefaults.DefaultCodex)
	}
	if got := modelNameForPane(tmux.Pane{Type: tmux.AgentType("google-gemini")}); got != aliasDefaults.DefaultGemini {
		t.Fatalf("gemini alias model = %q, want %q", got, aliasDefaults.DefaultGemini)
	}
}

func TestZoomPanePresentationCanonicalizesAliases(t *testing.T) {

	th := theme.CatppuccinMocha
	ic := icons.ASCII

	tests := []struct {
		name      string
		agentType tmux.AgentType
		wantColor string
		wantIcon  string
	}{
		{name: "codex alias", agentType: tmux.AgentType("openai-codex"), wantColor: colorize(string(th.Codex)), wantIcon: ic.Codex},
		{name: "cursor", agentType: tmux.AgentCursor, wantColor: colorize(string(th.Cursor)), wantIcon: ic.Cursor},
		{name: "windsurf alias", agentType: tmux.AgentType("ws"), wantColor: colorize(string(th.Windsurf)), wantIcon: ic.Windsurf},
		{name: "aider", agentType: tmux.AgentAider, wantColor: colorize(string(th.Aider)), wantIcon: ic.Aider},
		{name: "user", agentType: tmux.AgentUser, wantColor: colorize(string(th.User)), wantIcon: ic.Terminal},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			gotColor, gotIcon := zoomPanePresentation(tmux.Pane{Type: tc.agentType}, th, ic)
			if gotColor != tc.wantColor {
				t.Fatalf("zoomPanePresentation(%q) color = %q, want %q", tc.agentType, gotColor, tc.wantColor)
			}
			if gotIcon != tc.wantIcon {
				t.Fatalf("zoomPanePresentation(%q) icon = %q, want %q", tc.agentType, gotIcon, tc.wantIcon)
			}
		})
	}
}

// paneIsController must classify by agent type, never pane index (ntm-qgjx):
// tmux indices are base-index dependent and the user shell sits at index 0 on
// default configs.
func TestPaneIsControllerByTypeNotIndex(t *testing.T) {
	cases := []struct {
		name string
		pane tmux.Pane
		want bool
	}{
		{"user pane at base-0 index", tmux.Pane{Index: 0, Type: tmux.AgentUser}, true},
		{"user pane at base-1 index", tmux.Pane{Index: 1, Type: tmux.AgentUser}, true},
		{"agent pane at index 1 is not controller", tmux.Pane{Index: 1, Type: tmux.AgentClaude}, false},
		{"agent pane at index 0 is not controller", tmux.Pane{Index: 0, Type: tmux.AgentCodex}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := paneIsController(tc.pane); got != tc.want {
				t.Errorf("paneIsController(%+v) = %v, want %v", tc.pane, got, tc.want)
			}
		})
	}
}

// GH #338: a pane whose agent's transcript was resolved reports what that
// transcript measured, not a scrollback guess; no pane capture is needed.
func TestEstimatePaneContextUsagePrefersTheTranscript(t *testing.T) {
	pane := tmux.Pane{ID: "%9", Type: tmux.AgentClaude, Variant: "claude-opus-4"}
	usage, ok := estimatePaneContextUsage(pane, &ntmctx.TranscriptUsage{Tokens: 108_000, Model: "claude-opus-4", ContextWindow: 200_000})
	if !ok || usage.Source != contextSourceTranscript || usage.Tokens != 108_000 || usage.Percent != 54 || usage.Limit != 200_000 {
		t.Fatalf("usage = %+v, %v; want the transcript's 108K of 200K (54%%)", usage, ok)
	}
}

func TestTranscriptContextUsage(t *testing.T) {
	// The window a transcript reports wins.
	if got := transcriptContextUsage(&ntmctx.TranscriptUsage{Tokens: 50_000, Model: "gpt-5-codex", ContextWindow: 200_000}, "pane-model"); got.Percent != 25 || got.Limit != 200_000 || got.Model != "gpt-5-codex" {
		t.Errorf("reported window: %+v, want 25%% of 200K under the transcript's model", got)
	}
	// Otherwise the model's window; the pane's model fills a missing name.
	limit := tokens.GetContextLimit("claude-opus-4")
	if got := transcriptContextUsage(&ntmctx.TranscriptUsage{Tokens: limit / 4}, "claude-opus-4"); got.Limit != limit || got.Model != "claude-opus-4" || got.Percent != 25 {
		t.Errorf("model window: %+v, want 25%% of %d", got, limit)
	}
	// Over 100% means the window is wrong, not that the context overflowed.
	if got := transcriptContextUsage(&ntmctx.TranscriptUsage{Tokens: 500_000, ContextWindow: 200_000}, ""); got.Percent != 100 {
		t.Errorf("over-full reading = %v%%, want capped at 100", got.Percent)
	}
}

func TestResolveZoomTargetPaneMultiWindow(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%10", WindowIndex: 0, Index: 0, Type: tmux.AgentUser},
		{ID: "%11", WindowIndex: 0, Index: 1, Type: tmux.AgentCodex},
		{ID: "%20", WindowIndex: 1, Index: 0, Type: tmux.AgentClaude},
		{ID: "%21", WindowIndex: 1, Index: 2, Type: tmux.AgentPi},
	}

	// Exact window.pane selector selects window 1 pane 2.
	got, label, err := resolveZoomTargetPane("proj", panes, nil, "1.2")
	if err != nil || got.ID != "%21" || label != "1.2" {
		t.Fatalf("resolveZoomTargetPane(1.2) = (%+v, %q, %v), want %%21", got, label, err)
	}

	// Physical pane ID %20 selects window 1 pane 0 unambiguously.
	got, label, err = resolveZoomTargetPane("proj", panes, nil, "%20")
	if err != nil || got.ID != "%20" || label != "%20" {
		t.Fatalf("resolveZoomTargetPane(%%20) = (%+v, %q, %v), want %%20", got, label, err)
	}

	// Bare index 0 repeats across window 0 and window 1 -> ambiguous error.
	zero := 0
	_, _, err = resolveZoomTargetPane("proj", panes, &zero, "")
	var selErr *tmux.PaneSelectorError
	if !errors.As(err, &selErr) || selErr.Kind != tmux.PaneSelectorAmbiguous {
		t.Fatalf("resolveZoomTargetPane(bare 0) err = %v, want PaneSelectorAmbiguous", err)
	}

	// Unique bare index 2 resolves unambiguously even in window 1.
	two := 2
	got, _, err = resolveZoomTargetPane("proj", panes, &two, "")
	if err != nil || got.ID != "%21" {
		t.Fatalf("resolveZoomTargetPane(bare 2) = (%+v, %v), want %%21", got, err)
	}

	// Agent type selector "cc" resolves Claude pane in window 1 by physical ID.
	got, _, err = resolveZoomTargetPane("proj", panes, nil, "cc")
	if err != nil || got.ID != "%20" {
		t.Fatalf("resolveZoomTargetPane(cc) = (%+v, %v), want %%20", got, err)
	}

	// Negative pane indices and malformed selector-shaped targets must return
	// PaneSelectorInvalid (HTTP 400) rather than falling through to 404.
	neg := -1
	_, _, err = resolveZoomTargetPane("proj", panes, &neg, "")
	if !errors.As(err, &selErr) || selErr.Kind != tmux.PaneSelectorInvalid {
		t.Fatalf("resolveZoomTargetPane(pane=-1) err = %v, want PaneSelectorInvalid", err)
	}
	for _, malformed := range []string{"-1", "%", "%abc", "1.abc", "1abc"} {
		_, _, err = resolveZoomTargetPane("proj", panes, nil, malformed)
		if !errors.As(err, &selErr) || selErr.Kind != tmux.PaneSelectorInvalid {
			t.Fatalf("resolveZoomTargetPane(%q) err = %v, want PaneSelectorInvalid", malformed, err)
		}
	}
}
