package ratelimit

import (
	"regexp"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// liveLimitTail bounds passive quota evidence to the bottom of the visible
// frame. A foreground turn owns the pane even when it quotes a provider error.
func liveLimitTail(visible string, agentType agent.AgentType, paneWidth int) string {
	clean := strings.TrimRight(status.StripANSI(visible), " \t\r\n")
	if clean == "" || agent.ClaudeActivelyWorking(clean, paneWidth) || agent.CodexActivelyWorking(clean, paneWidth) {
		return ""
	}
	switch agentType.Canonical() {
	case agent.AgentTypeGemini:
		if agent.GeminiActivelyWorking(clean) {
			return ""
		}
	case agent.AgentTypeAntigravity:
		if agent.AntigravityActivelyWorking(clean, paneWidth) {
			return ""
		}
		clean = agent.AntigravityOutputOutsideToolResults(clean)
	case agent.AgentTypeClaudeCode:
		// Quota percentages may be read from this modal, but a banner in
		// the transcript above it is unrelated to the usage report.
		if overlay := agent.ClaudeUsageOverlay(clean, paneWidth); overlay != "" {
			return overlay
		}
	}
	return util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, 12))
}

// Only these continuations and inert footer rows may follow an actionable
// error. A subsequent response, prompt with user input, tool result, or dialog
// supersedes it even in a short pane where both are still on screen.
var limitFrameFooter = regexp.MustCompile(`(?i)^(?:` +
	`[╭╮╰╯┌┐└┘│┃─━ \t]+|[❯›>]|codex>|gemini>|claude>|› type a message|[>*] type your message or @path/to/file|` +
	`(?:[0-9]+% context left[ \t]*·[ \t]*)?\? for shortcuts(?:[ \t]*·.*)?|[⏵▶]{2} (?:bypass permissions|accept edits) on(?: .*)?|` +
	`(?:or |please )?(?:try again (?:at|after|in)|retry (?:in|after)|wait (?:until|for))[ \t]+.+|` +
	`(?:(?:your (?:usage|limit)|after your limit) )?resets? (?:at |in )?.+|for more information, visit https?://\S+|` +
	`'[^'\n]+' (?:\.\.\. )?please retry later\]|upgrade to (?:pro|continue)\b.*|using codex, or wait for your limit to reset\.)$`)

// Claude's rate-limit dialog offers these three choices beneath the refusal.
// Accept only those choices, not a numbered menu belonging to a different dialog.
var claudeLimitOption = regexp.MustCompile(`(?i)^(?:❯[ \t]+)?[1-3]\.[ \t]+(?:wait for the limit to reset|use extra usage beyond the included amount|upgrade my plan)$`)

// LiveRateLimitBanner returns the provider's current error and its continuation
// rows, excluding preceding transcript text even when extracting retry times.
func LiveRateLimitBanner(visible string, agentType agent.AgentType, paneWidth int) string {
	tail := liveLimitTail(visible, agentType, paneWidth)
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if agent.HasExplicitRateLimitBanner(line) {
			return strings.Join(lines[i:], "\n")
		}
		if line != "" && !limitFrameFooter.MatchString(line) &&
			!(agentType.Canonical() == agent.AgentTypeClaudeCode && claudeLimitOption.MatchString(line)) {
			break
		}
	}
	return ""
}
