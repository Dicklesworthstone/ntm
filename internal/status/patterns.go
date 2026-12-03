package status

import (
	"regexp"
	"strings"
	"sync"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// ansiEscapeRegex matches ANSI escape sequences for stripping
// Includes CSI sequences (with private mode ?) and OSC sequences (title setting etc)
var ansiEscapeRegex = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\a\x1b]*(\a|\x1b\\)`)

// PromptPattern defines a pattern for detecting idle state
type PromptPattern struct {
	// AgentType specifies which agent type this pattern applies to.
	// Empty string means it applies to all agent types.
	AgentType string
	// Regex is a compiled regular expression for matching (optional)
	Regex *regexp.Regexp
	// Literal is a simple string suffix to match (optional, faster than regex)
	Literal string
	// Description explains what this pattern matches (for debugging)
	Description string
}

// promptPatternsMu protects promptPatterns from concurrent access.
var promptPatternsMu sync.RWMutex

// promptPatterns contains all known prompt patterns for agent types
var promptPatterns = []PromptPattern{
	// Claude Code patterns
	{AgentType: "cc", Regex: regexp.MustCompile(`(?i)claude>?\s*$`), Description: "Claude prompt"},
	{AgentType: "cc", Regex: regexp.MustCompile(`>\s*$`), Description: "Claude simple prompt"},
	{AgentType: "cc", Regex: regexp.MustCompile(`^>\s*$`), Description: "Claude bare prompt"},
	{AgentType: "cc", Regex: regexp.MustCompile(`(?i)^claude\s*$`), Description: "Claude name only"},
	{AgentType: "cc", Regex: regexp.MustCompile(`^\s*\d+\s*>\s*$`), Description: "Claude numbered prompt"},
	{AgentType: "cc", Regex: regexp.MustCompile(`^[│┃|]\s*>\s*$`), Description: "Claude prompt with border"},
	// Claude Code TUI patterns (welcome screen)
	// NOTE: "bypass permissions on" was removed — it matches the permanent status bar,
	// causing agents to always appear idle even while actively working.
	{AgentType: "cc", Regex: regexp.MustCompile(`(?i)claude\s+code\s+v[\d.]+`), Description: "Claude Code version banner"},
	{AgentType: "cc", Regex: regexp.MustCompile(`(?i)welcome\s+back`), Description: "Claude Code welcome message"},
	{AgentType: "cc", Regex: regexp.MustCompile(`╰─>\s*$`), Description: "Claude Code arrow prompt"},
	{AgentType: "cc", Regex: regexp.MustCompile(`(?m)❯[\s\x{00a0}]*$`), Description: "Claude Code unicode angle prompt (multiline, NBSP-aware)"},

	// Codex CLI patterns
	{AgentType: "cod", Regex: regexp.MustCompile(`(?i)codex>?\s*$`), Description: "Codex prompt"},
	{AgentType: "cod", Regex: regexp.MustCompile(`^\s*(?:[│┃|]\s*)?[›»]\s*.*$`), Description: "Codex chevron prompt (\"»\" at effort ultra, optional box border, GH#273)"},

	// Gemini CLI patterns
	{AgentType: "gmi", Regex: regexp.MustCompile(`(?i)gemini>?\s*$`), Description: "Gemini prompt"},

	// Antigravity CLI patterns (GH#270)
	{AgentType: "agy", Regex: regexp.MustCompile(`(?i)^\?\s+for\s+shortcuts\b`), Description: "Antigravity shortcuts footer"},

	// Cursor patterns
	{AgentType: "cursor", Regex: regexp.MustCompile(`(?i)cursor>?\s*$`), Description: "Cursor prompt"},

	// Windsurf patterns
	{AgentType: "windsurf", Regex: regexp.MustCompile(`(?i)windsurf>?\s*$`), Description: "Windsurf prompt"},

	// Aider patterns
	{AgentType: "aider", Regex: regexp.MustCompile(`(?i)aider>?\s*$`), Description: "Aider prompt"},
	{AgentType: "aider", Regex: regexp.MustCompile(`>\s*$`), Description: "Aider simple prompt"},

	// Ollama patterns
	{AgentType: "ollama", Regex: regexp.MustCompile(`(?i)ollama>?\s*$`), Description: "Ollama prompt"},

	// Grok Build patterns (GH#251 phase 2, from live grok 1.0.5 captures).
	// The bordered composer line ("│ ❯ …  │") is permanent chrome, so
	// DetectIdleFromOutput vetoes it with agent.GrokActivelyWorking first.
	{AgentType: "grok", Regex: regexp.MustCompile(`^│\s*❯`), Description: "Grok Build bordered composer line"},
	{AgentType: "grok", Regex: regexp.MustCompile(`(?i)grok\s+build\s+\d+\.\d+`), Description: "Grok Build banner/status line"},

	// OpenCode patterns (ntm#261). The composer hint text is rendered only
	// while the prompt is empty, i.e. at idle; DetectIdleFromOutput vetoes
	// it with agent.OpencodeActivelyWorking (the `esc interrupt` footer) first.
	{AgentType: "oc", Regex: regexp.MustCompile(`(?i)\bAsk anything\b`), Description: "OpenCode empty-composer hint text"},
	{AgentType: "oc", Regex: regexp.MustCompile(`(?i)^Interrupted$`), Description: "OpenCode post-interrupt acknowledgement"},

	// Generic shell prompts (for user panes and fallback)
	// Match simple prompts like "$" or "user@host:~$ "
	// Avoid matching sentences like "cost is $" by disallowing spaces in the prefix
	// Allow no space between prefix and prompt char (e.g. user@host:~)
	{AgentType: "user", Regex: regexp.MustCompile(`^(?:[\w@:.~\-/\[\]()]+\s*)?[$%>]\s*$`), Description: "Standard shell prompt"},
	{AgentType: "user", Regex: regexp.MustCompile(`(?:^|[\w@:.~\-/\[\]()]+\s*)❯\s*$`), Description: "Fancy shell prompt (starship, etc)"},
	{AgentType: "user", Regex: regexp.MustCompile(`^\$\s*$`), Description: "Dollar prompt"},

	// Generic patterns (apply to all types as fallback)
	// Allow word>$ pattern for agent prompts like windsurf>, aider>, cursor>
	{AgentType: "", Regex: regexp.MustCompile(`(?:^|\w+)>\s*$`), Description: "Generic > prompt"},
	{AgentType: "", Regex: regexp.MustCompile(`^(?:[\w@:.~\-/\[\]()]+\s*)?[$%]\s*$`), Description: "Generic shell prompt"},
}

// StripANSI removes ANSI escape sequences from a string
func StripANSI(s string) string {
	return ansiEscapeRegex.ReplaceAllString(s, "")
}

// IsPromptLine checks if a line looks like a prompt.
// agentType can be empty to match any agent type.
func IsPromptLine(line string, agentType string) bool {
	agentType = string(agent.AgentType(agentType).Canonical())

	// Strip ANSI codes first
	line = StripANSI(line)
	line = strings.TrimSpace(line)

	if line == "" {
		return false
	}

	// Try agent-specific patterns first, then generic ones
	promptPatternsMu.RLock()
	defer promptPatternsMu.RUnlock()

	for _, p := range promptPatterns {
		// Skip patterns for other agent types
		if p.AgentType != "" && p.AgentType != agentType {
			continue
		}

		// Skip generic shell prompt patterns for known agent types.
		// A shell $ prompt in a cc/cod/gmi pane means the agent exited,
		// not that it's idle at its prompt.
		if p.AgentType == "" && p.Description == "Generic shell prompt" && knownAgentTypes[agentType] {
			continue
		}

		// Skip generic > prompt pattern when the line looks like a known agent's prompt
		// and no specific agentType was provided. Agent-specific prompts (claude>, codex>, etc.)
		// require the correct agentType to match - they shouldn't match via generic fallback.
		if p.AgentType == "" && p.Description == "Generic > prompt" && agentType == "" {
			if knownAgentPromptPrefixes.MatchString(line) {
				continue
			}
		}

		if p.Regex != nil && p.Regex.MatchString(line) {
			return true
		}
		if p.Literal != "" && strings.HasSuffix(line, p.Literal) {
			return true
		}
	}

	return false
}

// knownAgentTypes are agent types that have their own specific prompt patterns.
// Generic shell prompt detection should not apply to these.
var knownAgentTypes = map[string]bool{
	"cc":       true, // Claude Code uses "claude>" or ">" prompts
	"cod":      true, // Codex uses "codex>" prompt
	"gmi":      true, // Gemini uses "gemini>" prompt
	"agy":      true, // Antigravity uses a bare > composer, not a shell $ prompt
	"cursor":   true,
	"windsurf": true,
	"aider":    true,
	"ollama":   true,
	"grok":     true, // Grok Build renders a bordered "│ ❯" composer (GH#251)
	"oc":       true, // OpenCode renders an "Ask anything..." composer (ntm#261)
	"omp":      true, // Oh My Pi renders a status-line composer box
	"pi":       true, // Pi renders a horizontal-rule composer, not a shell $ prompt
}

// knownAgentPromptPrefixes matches prompts that belong to specific agent types.
// When agentType is empty, the generic ">" pattern should not match these.
var knownAgentPromptPrefixes = regexp.MustCompile(`(?i)^(claude|codex|gemini|cursor|windsurf|aider|ollama|opencode)>\s*$`)

// ccActiveSpinnerPatterns detect Claude Code's "actively working" indicators
// (randomized timing spinners like "Scurrying… (12s)", the extended-thinking
// line, and the explicit "Running…" spinner). When one of these appears on a
// line *below* the matched idle prompt, the agent is mid-task — its persistent
// input box is still rendered, but it is not waiting for input.
//
// Kept in sync with internal/agent.ccSpinnerActivePatterns; duplicated here to
// avoid a status -> agent dependency cycle (agent already imports nothing from
// status but the prompt-detection split keeps these packages independent).
var ccActiveSpinnerPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\S+…\s+\(`),         // Timing spinners: "Scurrying… (12s)"
	regexp.MustCompile(`·\s*thinking`),      // Extended thinking indicator
	regexp.MustCompile(`·\s*thought\s+for`), // Past thinking indicator (still active context)
	regexp.MustCompile(`Running…`),          // Explicit running spinner
	regexp.MustCompile(`esc to interrupt`),  // Footer hint shown only while a turn is in flight
}

// maxIdleScanLines bounds how many trailing non-empty lines DetectIdleFromOutput
// inspects for a prompt pattern.
//
// The previous 3-line window was too narrow for modern agent TUIs: Claude
// Code keeps a persistent footer (status bar, permission-mode hint, separator,
// input-box border, thinking-budget indicator) rendered *below* the actual
// "❯ " prompt. In narrow tiled-pane swarms (many panes per session) that footer
// pushes the prompt well past the bottom 3 lines, so a freshly-idle pane was
// misclassified as active forever — starving downstream dispatchers that key on
// the `activity == "idle"` signal.
//
// 12 mirrors the empirically-validated CC window already used by
// internal/agent.detectIdle (the CC footer is ~6–12 lines) while staying well
// short of the 50-line health capture buffer so stale scrollback prompts are
// not matched.
const maxIdleScanLines = 12

// DetectIdleFromOutput analyzes output to determine if an agent is idle.
//
// It scans up to maxIdleScanLines trailing non-empty lines for a prompt
// pattern. The wider window is necessary because agent TUIs (notably Claude
// Code) render several lines of decorative footer below the real prompt.
//
// A wider window alone is unsafe: an agent's input box (e.g. CC's "❯ ") stays
// rendered while the agent is actively working, so a naive scan would report a
// busy pane as idle. To prevent that, when a prompt is found we reject the idle
// verdict if an active-work spinner appears on a line *below* the prompt — the
// same "most recent marker wins" ordering rule used by internal/agent.detectIdle.
func DetectIdleFromOutput(output string, agentType string) bool {
	return DetectIdleFromOutputWithWidth(output, agentType, 0)
}

// DetectIdleFromOutputWithWidth analyzes output using the pane's actual column
// width so narrow-pane wrapped spinners and modal overlays are not clipped out
// of the inspection tail.
func DetectIdleFromOutputWithWidth(output string, agentType string, paneWidth int) bool {
	canonical := agent.AgentType(agentType).Canonical()
	return agent.BackgroundJobCount(output, canonical, paneWidth) == 0 && idlePromptShowingWithWidth(output, string(canonical), paneWidth)
}

func idlePromptShowingWithWidth(output, agentType string, paneWidth int) bool {
	// These composers remain visible during work. The unified detector
	// already trusts their live markers, but health checks and startup wait
	// loops also call this helper directly. A marker ABOVE the prompt must
	// veto idle here too; activeWorkBelow alone cannot protect those callers.
	if agentType == string(agent.AgentTypeCodex) && agent.CodexActivelyWorking(output, paneWidth) {
		return false
	}
	if agentType == string(agent.AgentTypeAntigravity) && agent.AntigravityActivelyWorking(output, paneWidth) {
		return false
	}

	// Gemini's current composer and quota footer need structural handling.
	// The shared classifier vetoes idle during live work or real rate limits
	// and never treats a draft or a prompt above new output as readiness.
	if agentType == string(agent.AgentTypeGemini) {
		return agent.DetectGeminiTurn(StripANSI(output)) == agent.GeminiTurnIdle
	}

	// Claude Code: the shared classifier (internal/agent.ClaudeActivelyWorking)
	// owns the working verdict and is authoritative. Claude pins its "❯ " input
	// box to the BOTTOM of the screen at all times, so an idle-prompt match
	// alone is NOT idleness — the live spinner renders just above the box. The
	// helper inspects spinner-vs-turn-ended ordering in the live tail and is
	// biased to false-WORKING, so gating on it here can never report a busy
	// Claude pane as idle.
	if agentType == string(agent.AgentTypeClaudeCode) {
		if agent.ClaudeActivelyWorking(output, paneWidth) ||
			agent.ClaudeUsageOverlay(output, paneWidth) != "" ||
			agent.ClaudeLSPRecommendation(output, paneWidth) != "" {
			return false
		}
		// Not actively working → idle iff a finished-turn prompt is showing.
		// ClaudeIdlePromptShowing recognizes the empty chevron, queued text /
		// "…" ellipsis boxes, the glyph-led completion line, and the
		// "new task?" footer — broader than the empty-chevron-only patterns.
		if agent.ClaudeIdlePromptShowing(output) {
			return true
		}
		// Fall through to the generic line-scan below so well-formed Claude
		// prompts the shared recognizer doesn't enumerate (e.g. "claude>") are
		// still caught, but without the activeWorkBelow guard — Claude work is
		// already ruled out by ClaudeActivelyWorking above.
	}

	// Grok Build: the bordered composer is permanent chrome drawn during work,
	// so the live in-flight markers (braille spinner activity line /
	// "Esc:cancel" footer hint) must veto idle first. GrokActivelyWorking is
	// biased to false-WORKING, so gating on it can never report a busy grok
	// pane as idle (GH#251 phase 2).
	if agentType == string(agent.AgentTypeGrok) && agent.GrokActivelyWorking(output, paneWidth) {
		return false
	}

	// OpenCode: the `esc interrupt` footer is drawn only while a turn runs
	// and vetoes idle; otherwise the heavy-bar composer or hint text decides.
	if agentType == string(agent.AgentTypeOpencode) {
		return agent.OpencodeIdlePromptShowing(output)
	}

	// Oh My Pi has no prompt glyph to scan for: its idle signal is the
	// structurally parsed composer box with no in-flight spinner/timer or
	// Esc-hint line and nothing rendered below it. A line scan would match
	// look-alike tool-output box borders, so the shared parser decides.
	if agentType == string(agent.AgentTypeOmp) {
		return agent.OmpIdlePromptShowing(output)
	}
	if agent.AgentType(agentType).Canonical() == agent.AgentTypePi {
		return agent.PiIdlePromptShowing(output)
	}

	// Registered plugin agents: declared Working patterns veto idle; declared
	// Idle patterns are consulted alongside the generic prompt scan (ntm#260).
	pluginPatterns, isPlugin := agent.LookupPluginPatterns(agent.AgentType(agentType))
	if isPlugin && agent.PluginActivelyWorking(output, agent.AgentType(agentType), paneWidth) {
		return false
	}
	canonical := agent.AgentType(agentType).Canonical()
	if canonical != agent.AgentTypeUser {
		if _, gated := agent.LiveDecisionModal(output, canonical, paneWidth); gated {
			return false
		}
	}
	if (knownAgentTypes[agentType] || isPlugin) && agent.HasTrailingShellExitPrompt(output) {
		return false
	}

	// Strip ANSI first for cleaner processing
	clean := StripANSI(output)

	lines := strings.Split(clean, "\n")
	if len(lines) == 0 {
		return false
	}

	linesChecked := 0
	for i := len(lines) - 1; i >= 0 && linesChecked < maxIdleScanLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		linesChecked++
		if isPlugin && len(pluginPatterns.Idle) > 0 {
			for _, re := range pluginPatterns.Idle {
				if re.MatchString(line) {
					if activeWorkBelow(lines, i) || errorBelow(lines, i) {
						return false
					}
					return true
				}
			}
		}
		if IsPromptLine(line, agentType) {
			// Guard against false idle: if the agent is actively working its
			// input box is still drawn, but a spinner sits below the prompt; or
			// if an unrecovered rate-limit/error banner rendered below an earlier
			// version header / prompt line, the prompt above it is stale.
			if activeWorkBelow(lines, i) || errorBelow(lines, i) {
				return false
			}
			return true
		}
	}

	// If there was no output at all, treat user panes as idle (empty buffer, likely waiting at prompt)
	if linesChecked == 0 && (agentType == "" || agentType == "user") {
		return true
	}
	return false
}

// activeWorkBelow reports whether any line after promptIdx (already-stripped
// `lines`) matches an active-work spinner. A spinner below the prompt means the
// most recent on-screen state is "working", so the prompt above it is stale.
func activeWorkBelow(lines []string, promptIdx int) bool {
	for j := promptIdx + 1; j < len(lines); j++ {
		line := strings.TrimSpace(lines[j])
		if line == "" {
			continue
		}
		for _, p := range ccActiveSpinnerPatterns {
			if p.MatchString(line) {
				return true
			}
		}
	}
	return false
}

// errorBelow reports whether any non-empty line rendered below promptIdx
// matches a known terminal error / rate-limit pattern. When a startup version
// banner (e.g. "Claude Code v2.1.12", "Grok Build 1.0.5") sits above an active
// rate-limit or fatal error banner with no recovered prompt below the error,
// the header above the error must not force idle classification.
func errorBelow(lines []string, promptIdx int) bool {
	if promptIdx+1 >= len(lines) {
		return false
	}
	var b strings.Builder
	for j := promptIdx + 1; j < len(lines); j++ {
		line := strings.TrimSpace(lines[j])
		if line == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	if b.Len() == 0 {
		return false
	}
	return DetectErrorInOutput(b.String()) != ErrorNone
}

// GetLastNonEmptyLine returns the last non-empty line from output
func GetLastNonEmptyLine(output string) string {
	output = StripANSI(output)
	lines := strings.Split(output, "\n")

	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}

	return ""
}
