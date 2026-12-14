package agent

// gate.go implements shared interactive-gate-screen detection (bd-jf22c).
//
// An "interactive gate" is a modal screen an agent CLI renders that blocks all
// work until a human answers it with a keystroke: first-run trust dialogs
// (e.g. Antigravity's "Do you trust the contents of this project?"), auth /
// login gates (OAuth token races during multi-spawn leave panes frozen on an
// authentication-error frame), and onboarding choice screens (Claude's
// first-run theme picker). A pane parked on one of these is alive by every
// process-level signal, so health surfaces historically reported it
// "✓ OK / active" while it could never accept work.

import (
	"regexp"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/util"
)

// gateTailBaseLines bounds the live-tail window scanned for gate screens at
// the ~80-column reference width. The window is deliberately small: a gate
// screen is only blocking while it is still sitting at the BOTTOM of the
// pane. A dialog that has scrolled up into history was answered (or the CLI
// recovered past it), so matching deep scrollback would re-flag a healthy
// pane forever.
const gateTailBaseLines = 20

// interactiveGateMarkers lists lowercase substrings that identify known
// blocking gate screens. Matching is case-insensitive against the pane's
// live tail (curly apostrophes normalized to ASCII). Order is most-specific
// first so the returned gate text is the most descriptive match.
//
// Keep entries specific enough that ordinary agent transcript chatter cannot
// contain them as running prose; see DetectInteractiveGate for the
// residual-risk discussion.
var interactiveGateMarkers = []string{
	// Trust / workspace dialogs (Antigravity, VS Code-style CLIs).
	"do you trust the contents of this project",
	"do you trust the files in this folder",
	"trust this workspace",
	"trust this folder",

	// Auth / login gates (Claude /login, Codex device flow, OAuth races).
	// Only phrases that appear on the GATE SCREEN itself belong here.
	// Generic failure vocabulary ("authentication error", "session
	// expired", "enter to confirm") is deliberately excluded: those strings
	// occur constantly in ordinary agent output (error logs the agent is
	// reading, codex's normal approval modal "Press enter to confirm or esc
	// to go back"), and a gate verdict drives restart-urgency downstream —
	// a false positive here kills a healthy pane and its context.
	"browser didn't open? use the url below",
	"press enter to open browser",
	"select login method",
	"please run /login",
	"run claude login",
	"paste the code from the browser",

	// Onboarding / first-run choice gates (Claude theme picker etc.).
	"choose the text style that looks best",
	"select your theme to get started",
}

// gateQuoteNormalizer maps typographic apostrophes to ASCII so markers like
// "browser didn't open?" match however the CLI renders them.
var gateQuoteNormalizer = strings.NewReplacer("‘", "'", "’", "'")

// DetectInteractiveGate reports whether the pane's live tail shows a known
// interactive gate screen (trust dialog, auth/login gate, onboarding choice)
// and, if so, which gate phrase matched.
//
// The live window is width-adaptive (see util.WidthAdaptiveTailLines):
// capture rows are hard-wrapped at the pane width, so narrow panes need a
// proportionally larger row budget to cover the same logical screen.
// paneWidth is the real tmux pane width; pass 0 when unknown to keep the
// calibrated budget.
//
// False-positive mitigation: an agent DISCUSSING one of these phrases (for
// example while editing this very file, or summarizing an auth failure it
// just recovered from) could match. Two guards narrow that window:
//
//  1. live-tail-only matching — phrases in deep scrollback never match; and
//  2. working-chrome veto — when the pane shows a live Claude spinner or
//     Codex in-flight marker, the agent is demonstrably mid-turn, so a gate
//     phrase in the tail is transcript text, not a modal screen.
//
// Residual risk (accepted): an IDLE agent whose final transcript lines quote
// a gate phrase verbatim in the last ~20 rows will be flagged until new
// output scrolls the quote away. That trade is deliberate — a false "blocked"
// on an idle pane costs an operator one glance, while a false "healthy" on a
// gated pane silently stalls an unattended swarm.
func DetectInteractiveGate(content string, paneWidth int) (gate string, found bool) {
	if strings.TrimSpace(content) == "" {
		return "", false
	}
	if ClaudeUsageOverlay(content, paneWidth) != "" {
		return "usage overlay", true
	}
	if ClaudeLSPRecommendation(content, paneWidth) != "" {
		return "lsp recommendation", true
	}
	if AntigravityFeedbackSurvey(content, paneWidth) != "" {
		return "Antigravity feedback survey", true
	}
	if ClaudeActivelyWorking(content, paneWidth) || CodexActivelyWorking(content, paneWidth) {
		return "", false
	}
	clean := trimTrailingBlankLines(stripANSICodes(content))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, gateTailBaseLines))
	if strings.TrimSpace(tail) == "" {
		return "", false
	}
	normalized := strings.ToLower(gateQuoteNormalizer.Replace(tail))
	for _, marker := range interactiveGateMarkers {
		if strings.Contains(normalized, marker) {
			return marker, true
		}
	}
	// Grok's workspace gate never says "trust". Require its actual decision
	// frame, rather than adding generic "security risks" prose as a marker.
	if TrustDialogVisible(clean) {
		return "workspace trust dialog", true
	}
	return "", false
}

// LiveDecisionModal reports whether content ends on a live, structurally
// verified interactive modal that owns keyboard input. Restrict provider
// menus to their own CLI so quoted output cannot block a different harness.
func LiveDecisionModal(content string, agentType AgentType, paneWidth int) (modal string, active bool) {
	if strings.TrimSpace(content) == "" {
		return "", false
	}
	canonical := agentType.Canonical()
	if canonical == AgentTypeAntigravity && AntigravityFeedbackSurvey(content, paneWidth) != "" {
		return "feedback survey", true
	}
	if canonical == AgentTypeClaudeCode || canonical == "" || canonical == AgentTypeUnknown {
		if ClaudeUsageOverlay(content, paneWidth) != "" {
			return "usage overlay", true
		}
		if ClaudeLSPRecommendation(content, paneWidth) != "" {
			return "lsp recommendation", true
		}
	}
	if TrustDialogVisible(trimTrailingBlankLines(content), canonical) {
		return "workspace trust dialog", true
	}
	return "", false
}

var (
	claudeUsageTabs    = regexp.MustCompile(`(?i)^(?:settings:?\s+)?status[ ·\t]+config[ ·\t]+usage\b`)
	claudeUsageSection = regexp.MustCompile(`(?i)^(current session|current week(?:\s*\([^)]*\))?|weekly limit|extra usage)(?::?\s+[0-9]+(?:\.[0-9]+)?%\s*(?:used)?)?:?$`)
	claudeUsageMeter   = regexp.MustCompile(`(?i)^[▁-▏░▒▓▰▱ ━─]*[0-9]+(?:\.[0-9]+)?%\s+used$`)
	claudeUsageReset   = regexp.MustCompile(`(?i)^resets[: ]+(?:(?:in|at|on)\s+)?(?:[0-9]|(?:today|tomorrow|mon(?:day)?|tue(?:sday)?|wed(?:nesday)?|thu(?:rsday)?|fri(?:day)?|sat(?:urday)?|sun(?:day)?)\b|[a-z]{3,9}\s+[0-9])`)
	// A section heading carrying its reset time, as narrow panels render it:
	// "Current week (all models) · Resets Dec 6".
	claudeUsageSectionReset = regexp.MustCompile(`(?i)^(current session|current week(?:\s*\([^)]*\))?|weekly limit|extra usage)\s*·\s*resets\b`)
	// Extra-usage spend in place of a percentage meter: "$7.50 / $50.00 spent".
	claudeUsageSpent = regexp.MustCompile(`(?i)^\p{Sc}\s*[0-9][0-9,]*(?:\.[0-9]+)?\s*/\s*\p{Sc}\s*[0-9][0-9,]*(?:\.[0-9]+)?\s+spent\b`)
	// The wrapped tail of a reset time on a narrow pane: "at 4pm
	// (America/New_York)" or just "(Europe/Berlin)".
	claudeUsageResetWrap = regexp.MustCompile(`(?i)^(?:at\s+[0-9][0-9:.]*\s*(?:am|pm)?\s*)?\([a-z][a-z0-9_+-]*(?:/[a-z0-9_+-]+)*\)$`)
)

// claudeUsageRow trims panel borders and indentation from one captured row.
func claudeUsageRow(line string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "│╭╮╰╯─"))
}

// claudeUsageRowAbove returns the nearest non-blank row above lines[i].
func claudeUsageRowAbove(lines []string, i int) string {
	for j := i - 1; j >= 0; j-- {
		if row := claudeUsageRow(lines[j]); row != "" {
			return row
		}
	}
	return ""
}

// claudeUsageEvidence reports rows that only the Usage tab renders.
func claudeUsageEvidence(row string) bool {
	return claudeUsageSection.MatchString(row) || claudeUsageSectionReset.MatchString(row) ||
		claudeUsageMeter.MatchString(row) || claudeUsageReset.MatchString(row) || claudeUsageSpent.MatchString(row)
}

// ClaudeUsageOverlay returns only the rows of a live /usage panel, or "".
func ClaudeUsageOverlay(content string, paneWidth int) string {
	if frame := claudeCompactUsageOverlay(content, paneWidth); frame != "" {
		return frame
	}
	return claudeSettingsUsagePanel(content)
}

// claudeCompactUsageOverlay recognizes the compact panel, built only from
// quota rows. An Escape hint belongs to many dialogs. Require quota UI
// alongside it, or a section/meter ending in a reset row when a short viewport
// clips the hint. Stop at the first unrelated row so earlier limits cannot
// enter the reading.
func claudeCompactUsageOverlay(content string, paneWidth int) string {
	tail := util.GetLastNLines(trimTrailingBlankLines(content), util.WidthAdaptiveTailLines(paneWidth, gateTailBaseLines))
	lines := strings.Split(stripANSICodes(tail), "\n")
	first := len(lines)
	var footer, section, meter, reset, usageHeading bool
scan:
	for i := len(lines) - 1; i >= 0; i-- {
		row := claudeUsageRow(lines[i])
		switch {
		case row == "":
			continue
		case strings.EqualFold(row, "Esc to cancel"), strings.EqualFold(row, "Esc to close"):
			if first != len(lines) {
				break scan
			}
			footer = true
		case strings.EqualFold(row, "Usage"), claudeUsageTabs.MatchString(row):
			usageHeading = strings.EqualFold(row, "Usage")
			first = i
			break scan
		case claudeUsageSection.MatchString(row):
			section = true
		case claudeUsageSectionReset.MatchString(row):
			section, reset = true, true
		case strings.HasPrefix(strings.ToLower(row), "extra usage not enabled"),
			strings.HasPrefix(strings.ToLower(row), "extra usage is not enabled"):
			// This explanatory row sits between the last section and Escape.
			// It can bridge those rows but never identifies the panel alone.
		case strings.EqualFold(row, "to enable") &&
			strings.HasPrefix(strings.ToLower(claudeUsageRowAbove(lines, i)), "extra usage"):
			// The same explanation wrapped on a narrow pane.
		case claudeUsageResetWrap.MatchString(row):
			// Only the wrapped tail of a reset or spend row; a bare
			// parenthetical anywhere else is unrelated transcript.
			above := claudeUsageRowAbove(lines, i)
			if !claudeUsageReset.MatchString(above) && !claudeUsageSectionReset.MatchString(above) &&
				!claudeUsageSpent.MatchString(above) {
				break scan
			}
		case claudeUsageMeter.MatchString(row):
			meter = true
		case claudeUsageSpent.MatchString(row):
			meter = true
			reset = reset || strings.Contains(strings.ToLower(row), "resets")
		case claudeUsageReset.MatchString(row):
			reset = true
		default:
			break scan
		}
		first = i
	}
	// A standalone Usage heading is specific to this panel. The shared
	// Settings tab bar alone cannot distinguish Usage from Status or Config.
	if (footer && (usageHeading || section || meter || reset)) ||
		((usageHeading || reset) && (section || meter)) {
		return strings.Join(lines[first:], "\n")
	}
	return ""
}

// claudeSettingsPanelRows bounds the upward search from the settings footer
// to its tab bar. The Usage tab adds session totals, per-model breakdowns and
// wrapped rows on narrow panes, so it is taller than the compact window.
const claudeSettingsPanelRows = 80

// claudeSettingsUsagePanel recognizes the tabbed settings panel with its
// Usage tab selected (Claude Code 2.1: "Settings  Status  Config  Usage
// Stats" above "←/→ to switch · r to retry · Esc to close"). The tab bar and
// the tab-switching footer delimit the panel, so its body may hold rows the
// compact scan does not know, such as session totals or a per-model breakdown
// "unavailable (rate limited until 10:03pm)". The footer must be the last row
// and the body must show quota rows, so another tab, a closed panel below a
// composer, or a different modal is not reported.
func claudeSettingsUsagePanel(content string) string {
	tail := util.GetLastNLines(trimTrailingBlankLines(content), claudeSettingsPanelRows)
	lines := strings.Split(stripANSICodes(tail), "\n")
	bottom := len(lines) - 1
	for bottom >= 0 && claudeUsageRow(lines[bottom]) == "" {
		bottom--
	}
	if bottom < 0 || !claudeSettingsFooter(claudeUsageRow(lines[bottom])) {
		return ""
	}
	evidence := false
	for i := bottom - 1; i >= 0; i-- {
		row := claudeUsageRow(lines[i])
		switch {
		case row == "":
		case claudeUsageTabs.MatchString(row):
			if !evidence {
				return ""
			}
			return strings.Join(lines[i:bottom+1], "\n")
		case strings.HasPrefix(row, "❯"), claudeSettingsFooter(row), claudeEscapeHint(row):
			// A composer or another modal's footer inside the span means
			// these rows are not one live panel.
			return ""
		case claudeUsageEvidence(row):
			evidence = true
		}
	}
	return ""
}

// claudeSettingsFooter matches the settings panel footer: a tab-switching hint
// and an Escape hint among its "·"-separated segments.
func claudeSettingsFooter(row string) bool {
	var tabs, escape bool
	for _, segment := range strings.Split(row, "·") {
		segment = strings.ToLower(strings.TrimSpace(segment))
		tabs = tabs || strings.HasSuffix(segment, " to switch")
		escape = escape || segment == "esc to close" || segment == "esc to cancel"
	}
	return tabs && escape
}

// claudeEscapeHint matches a standalone Escape footer row of any modal.
func claudeEscapeHint(row string) bool {
	return strings.EqualFold(row, "Esc to cancel") || strings.EqualFold(row, "Esc to close")
}

var antigravitySurveyFrame = regexp.MustCompile(`(?:^|\n)[ \t]*(How['’]s\s+the\s+CLI\s+experience\s+so\s+far\?\s+Help\s+us\s+improve:)\s+` +
	`(\[1\]\s+Good\s+\[2\]\s+Fine\s+\[3\]\s+Bad\s+\[0\]\s+Skip)\s*$`)

// AntigravityFeedbackSurvey returns the question and its displayed hotkeys
// as two normalized rows. The same text appears during running commands
// (#389): only the complete menu at the end of a quiet frame owns input.
func AntigravityFeedbackSurvey(content string, paneWidth int) string {
	tail := util.GetLastNLines(trimTrailingBlankLines(content), util.WidthAdaptiveTailLines(paneWidth, gateTailBaseLines))
	if !strings.Contains(tail, "Skip") {
		return ""
	}
	match := antigravitySurveyFrame.FindStringSubmatch(strings.ReplaceAll(stripANSICodes(tail), "\u00a0", " "))
	if match == nil || AntigravityActivelyWorking(tail, paneWidth) || BackgroundJobCount(tail, AgentTypeAntigravity, paneWidth) > 0 {
		return ""
	}
	return strings.Join(strings.Fields(match[1]), " ") + "\n" + strings.Join(strings.Fields(match[2]), " ")
}

var claudeLSPRecommendationFrame = regexp.MustCompile(`(?i)(?:^|\n)(install\s+this\s+lsp\s+plugin\?)\s+` +
	`((?:[❯>]\s*)?1\.\s+yes,\s+install)\s+` +
	`((?:[❯>]\s*)?2\.\s+not\s+now)\s+` +
	`((?:[❯>]\s*)?3\.\s+never\s+for\s+this\s+plugin)\s+` +
	`((?:[❯>]\s*)?4\.\s+disable\s+all\s+lsp\s+recommendations)` +
	`(?:\s+(enter\s+to\s+confirm(?:\s*[·•]\s*esc\s+to\s+cancel)?|esc\s+to\s+cancel))?\s*$`)

// ClaudeLSPRecommendation returns the current LSP installation decision frame.
// Require its heading and all four choices at the end of the visible capture;
// a mention, a partial menu, or a menu above a newer composer is not actionable.
// Normalize borders, ANSI colors and hard wraps so every surface uses the same
// evidence and option labels, including on narrow panes.
func ClaudeLSPRecommendation(content string, paneWidth int) string {
	tail := util.GetLastNLines(trimTrailingBlankLines(content), util.WidthAdaptiveTailLines(paneWidth, gateTailBaseLines))
	var rows []string
	for _, row := range strings.Split(stripANSICodes(tail), "\n") {
		row = strings.TrimSpace(strings.Trim(strings.TrimSpace(row), "│┃╭╮╰╯┌┐└┘─━"))
		if row != "" {
			rows = append(rows, row)
		}
	}
	match := claudeLSPRecommendationFrame.FindStringSubmatch(strings.Join(rows, "\n"))
	if match == nil {
		return ""
	}
	frame := make([]string, 0, len(match)-1)
	for _, row := range match[1:] {
		if row != "" {
			frame = append(frame, strings.Join(strings.Fields(row), " "))
		}
	}
	return strings.Join(frame, "\n")
}

var (
	trustDialogChoicePattern = regexp.MustCompile(`(?i)^\s*([❯›>]\s*)?(?:([1-9])\.\s+)?(yes\b.*|no\b.*|trust and continue|back to agent command center)\s*$`)
	trustDialogHotkeyPattern = regexp.MustCompile(`(?i)[\t ]{2,}([yn])\s*$`)
	dialogControlFooter      = regexp.MustCompile(`(?i)^(?:press\s+)?` + dialogControlHint + `(?:\s*(?:[·•]|\bor\b)\s*` + dialogControlHint + `)*$`)
	// Provider chrome observed in GH#437. Match complete rows so ordinary
	// response text cannot keep an old menu actionable.
	codexDialogFooterPattern       = regexp.MustCompile(`^enter\s+continue\s*·\s*esc\s+back\s*·\s*⌃c\s+quit$`)
	antigravityDialogStatusPattern = regexp.MustCompile(`^auto\s*·\s*gemini\s+[\p{L}\p{N}][\p{L}\p{N} ._-]*\s*·\s*(?:minimal|low|medium|high|xhigh)$`)
)

const dialogControlHint = `(?:enter(?:\s+to)?\s+(?:confirm|continue)|esc(?:ape)?(?:\s+to)?\s+(?:cancel|(?:go\s+)?back)|↑/↓(?:\s+to)?\s+navigate)`

// ValidateDialogFooter checks every visible row after an option block. It is
// shared by delivery guards and robot dialog inspection so both require the
// same live controls. Provider status chrome is unique and terminal; it never
// substitutes for controls or validates another provider's menu.
func ValidateDialogFooter(lines []string, provider AgentType, inputMode string) (found, valid bool) {
	navigationFooter, terminalChromeSeen := false, false
	provider = provider.Canonical()
	for _, line := range lines {
		text := strings.ToLower(strings.TrimSpace(stripANSICodes(line)))
		if text == "" {
			continue
		}
		if terminalChromeSeen {
			return false, false
		}
		controlText := text
		if strings.HasPrefix(controlText, "·") || strings.HasPrefix(controlText, "•") {
			// Narrow panes may wrap a separator onto the next control row.
			// It cannot begin a footer, repeat, or prefix provider status.
			if !found {
				return false, false
			}
			if strings.HasPrefix(controlText, "·") {
				controlText = strings.TrimPrefix(controlText, "·")
			} else {
				controlText = strings.TrimPrefix(controlText, "•")
			}
			controlText = strings.TrimSpace(controlText)
		}
		navigation := strings.Contains(controlText, "↑/↓") && strings.Contains(controlText, "navigate")
		legacyControl := (strings.Contains(controlText, "enter") && strings.Contains(controlText, "confirm")) ||
			(strings.Contains(controlText, "esc") && strings.Contains(controlText, "cancel")) || navigation
		if legacyControl && dialogControlFooter.MatchString(controlText) {
			found = true
			navigationFooter = navigationFooter || navigation
			continue
		}
		if provider == AgentTypeCodex && codexDialogFooterPattern.MatchString(text) {
			found, terminalChromeSeen = true, true
			continue
		}
		if provider == AgentTypeAntigravity && inputMode == "cursor" && navigationFooter &&
			antigravityDialogStatusPattern.MatchString(text) {
			terminalChromeSeen = true
			continue
		}
		return false, false
	}
	return found, true
}

// DialogPrefixHasOpenFence reports whether the rows before an option block
// leave a Markdown code fence open. Quoted terminal output cannot own input;
// closed historical fences above a new menu are allowed.
func DialogPrefixHasOpenFence(lines []string) bool {
	fence := ""
	for _, row := range lines {
		row = strings.TrimSpace(row)
		for _, marker := range []string{"```", "~~~"} {
			if strings.HasPrefix(row, marker) {
				if fence == marker {
					fence = ""
				} else if fence == "" {
					fence = marker
				}
				break
			}
		}
	}
	return fence != ""
}

// TrustDialogVisible reports a live workspace-trust decision frame, not just
// a trust phrase in a transcript. Unlike the advisory health detector above,
// this predicate is strict enough to gate prompt delivery: a current yes/no
// menu must end the capture and show confirmation chrome or explicit y/n
// hotkeys. A new composer, a response, or a closing Markdown fence below the
// menu proves it is history and never blocks delivery.
//
// No choice is made here. A menu without a selected cursor still owns input,
// and therefore still blocks a normal send, even if it cannot yet be answered
// safely by --robot-answer-dialog. This also covers agent families for which
// the generic composer readiness check has no known composer glyph.
func TrustDialogVisible(content string, providers ...AgentType) bool {
	// A completed tool may print an entire trust screen. Its indented output
	// does not own input, even when it is the last text in the viewport.
	lines := strings.Split(strings.TrimSpace(AntigravityOutputOutsideToolResults(content)), "\n")
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if trustDialogChoicePattern.MatchString(lines[i]) {
			last = i
			break
		}
	}
	if last < 0 {
		return false
	}
	yes, no, trustContinue, commandCenter := false, false, false, false
	numbered, unnumbered, firstNumber := false, false, 0
	choices, hotkeys := 0, 0
	first := len(lines)
	for i := last; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		match := trustDialogChoicePattern.FindStringSubmatch(line)
		if match == nil {
			break
		}
		first = i
		choices++
		if choices > 9 {
			return false
		}
		if match[2] != "" {
			number := int(match[2][0] - '0')
			if unnumbered || (numbered && number != firstNumber-1) {
				return false
			}
			numbered, firstNumber = true, number
		} else {
			if numbered {
				return false
			}
			unnumbered = true
		}
		decision := strings.ToLower(strings.TrimSpace(match[3]))
		yes = yes || strings.HasPrefix(decision, "yes")
		no = no || strings.HasPrefix(decision, "no")
		trustContinue = trustContinue || decision == "trust and continue"
		commandCenter = commandCenter || decision == "back to agent command center"
		if key := trustDialogHotkeyPattern.FindStringSubmatch(line); key != nil &&
			strings.EqualFold(key[1], decision[:1]) {
			hotkeys++
		}
	}
	if (!yes || !no) && (!trustContinue || !commandCenter) {
		return false
	}
	// A still-open code fence makes this quoted output, not a live modal.
	// Closed fences above the current dialog are ordinary transcript history.
	if DialogPrefixHasOpenFence(lines[:first]) {
		return false
	}
	// Collapse hard wraps in the explanatory text, so narrow panes retain
	// the same trust evidence as a full-width capture. Never match arbitrary
	// "trust" or "security" words from source code or agent discussion.
	header := strings.ToLower(strings.Join(strings.Fields(strings.Join(lines[:first], "\n")), " "))
	provider := AgentTypeUnknown
	if len(providers) > 0 {
		provider = providers[0].Canonical()
	} else if trustContinue && commandCenter && strings.Contains(header, "folder access") {
		provider = AgentTypeCodex
	} else if strings.Contains(header, "antigravity cli requires permission") {
		provider = AgentTypeAntigravity
	}
	mode := "cursor"
	if numbered {
		mode = "numbered"
	} else if hotkeys == choices {
		mode = "hotkey"
	}
	confirm, valid := ValidateDialogFooter(lines[last+1:], provider, mode)
	if !valid || (!confirm && hotkeys != choices) || (numbered && firstNumber != 1) {
		return false
	}
	if trustContinue || commandCenter {
		return choices == 2 && trustContinue && commandCenter &&
			strings.Contains(header, "folder access") && strings.Contains(header, "trust this folder?")
	}
	for _, marker := range []string{
		"is this a project you created or one you trust",
		"do you trust the contents of this project",
		"do you trust the files in this folder",
		"do you trust this folder",
		"trust this workspace",
	} {
		if strings.Contains(header, marker) {
			return true
		}
	}
	return strings.Contains(header, "grok build may run or modify contents") &&
		strings.Contains(header, "security risks")
}
