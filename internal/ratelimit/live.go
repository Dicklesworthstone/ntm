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
		// A refusal below the foreground footer is newer than that turn's
		// work evidence; the shared selector preserves this ordering.
		clean = agent.AntigravityOutputOutsideToolResults(agent.AntigravityRateLimitOutput(clean, paneWidth))
	case agent.AgentTypeClaudeCode:
		// Quota percentages may be read from this modal, but a banner in
		// the transcript above it is unrelated to the usage report.
		if overlay := agent.ClaudeUsageOverlay(clean, paneWidth); overlay != "" {
			return overlay
		}
	}
	// Retry progress can keep an unresolved refusal above the short UI tail.
	// The backwards scan below admits only inert continuations within this
	// bounded context, so a newer response still supersedes the refusal.
	return util.GetLastNLines(clean, 50)
}

// Only these continuations and inert footer rows may follow an actionable
// error. A subsequent response, prompt with user input, tool result, or dialog
// supersedes it even in a short pane where both are still on screen.
var limitFrameFooter = regexp.MustCompile(`(?i)^(?:` +
	`[╭╮╰╯┌┐└┘│┃─━ \t]+|[❯›>]|codex>|gemini>|claude>|› type a message|[>*] type your message or @path/to/file|` +
	`(?:[0-9]+% context left[ \t]*·[ \t]*)?\? for shortcuts(?:[ \t]*·.*)?|[⏵▶]{2} (?:bypass permissions|accept edits) on(?: .*)?|` +
	`retrying request|` +
	`(?:or |please )?(?:try again (?:at|after|in)|retry (?:in|after)|wait (?:until|for))[ \t]+.+|` +
	`(?:(?:your (?:usage|limit)|after your limit) )?resets? (?:at |in )?.+|for more information, visit https?://\S+|` +
	`'[^'\n]+' (?:\.\.\. )?please retry later\]|upgrade to (?:pro|continue)\b.*|using codex, or wait for your limit to reset\.)$`)

// Claude's rate-limit dialog offers these three choices beneath the refusal.
// Accept only those choices, not a numbered menu belonging to a different dialog.
var claudeLimitOption = regexp.MustCompile(`(?i)^(?:❯[ \t]+)?[1-3]\.[ \t]+(?:wait for the limit to reset|use extra usage beyond the included amount|upgrade my plan)$`)

// Codex also reports structured API refusals that do not use the generic
// banner wording. Require an error prefix for terse quota codes and throughput
// limits so prose about those limits cannot become passive rate-limit evidence.
var codexLimitBanner = regexp.MustCompile(`(?i)^(?:[✕✖×■⚠!][ \t]*)?(?:` +
	`(?:\[(?:api[ \t]+)?error:[ \t]*|(?:api[ \t]+)?error:[ \t]*)(?:insufficient_quota\b|(?:tokens?|requests?)[ \t]+per[ \t]+min(?:ute)?[ \t]+(?:exceeded|limit)\b|exceeded[ \t]+(?:token|request)[ \t]+(?:limit|quota)\b)|` +
	`(?:(?:api[ \t]+)?error:[ \t]*)?(?:(?:openai|codex)[ \t]+rate[ _-]*limit[ _-]*(?:exceeded|reached|hit|triggered)\b|billing[ \t]+limit[ \t]+(?:exceeded|reached|hit)\b|usage[ \t]+cap[ \t]+(?:exceeded|reached|hit)\b|api\.openai\.com[ \t]+returned[ \t]+429\b))`)

// Antigravity's individual-quota banner is longer than an 80-column pane.
// A wrapped duration can otherwise look like unrelated output below the refusal.
// Reassemble only this complete provider message across physical row boundaries.
var agyIndividualQuota = regexp.MustCompile(`(?i)^individual quota reached\. please upgrade your subscription\. resets in (?:[0-9]+[hms])+\.?$`)

func wrappedIndividualQuota(lines []string, end, width int) string {
	row := lines[end]
	for i := end - 1; i >= 0 && len(row) < 160; i-- {
		previous := lines[i]
		// capture-pane may trim the space at the right edge.
		missing := width - len(previous)
		if missing < 0 || missing > 1 || previous == "" {
			break
		}
		row = previous + strings.Repeat(" ", missing) + row
		if agyIndividualQuota.MatchString(strings.TrimSpace(row)) {
			return row
		}
	}
	return ""
}

// LiveRateLimitBanner returns the provider's current error and its continuation
// rows, excluding preceding transcript text even when extracting retry times.
func LiveRateLimitBanner(visible string, agentType agent.AgentType, paneWidth int) string {
	tail := liveLimitTail(visible, agentType, paneWidth)
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if agent.HasExplicitRateLimitBanner(line) ||
			(agentType.Canonical() == agent.AgentTypeCodex && codexLimitBanner.MatchString(line)) {
			return strings.Join(lines[i:], "\n")
		}
		if line != "" && !limitFrameFooter.MatchString(line) &&
			!(agentType.Canonical() == agent.AgentTypeClaudeCode && claudeLimitOption.MatchString(line)) {
			if agentType.Canonical() == agent.AgentTypeAntigravity && paneWidth > 0 {
				return wrappedIndividualQuota(lines, i, paneWidth)
			}
			break
		}
	}
	return ""
}
