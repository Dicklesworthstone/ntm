package agent

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/util"
	"github.com/charmbracelet/x/ansi"
)

// Claude Code (cc) patterns for state detection.
var (
	// ccRateLimitPatterns indicates the agent hit an API usage limit.
	// We use broad patterns here - false positives (waiting unnecessarily) are
	// acceptable, but false negatives (interrupting a blocked agent) are costly.
	ccRateLimitPatterns = []string{
		"you've hit your limit",
		"you.ve hit your limit",
		"rate limit exceeded",
		"rate limit",
		"too many requests",
		"please wait",
		"try again later",
		"usage limit",
		"request limit",
		"exceeded the limit",
		"exceeded your limit",
		"exceeded limit",
	}

	// ccContextWarnings indicates the agent is running low on context.
	// Claude Code doesn't give explicit percentages, so we rely on warning messages.

	ccContextWarnings = []string{
		"this conversation is getting long",
		"context limit",
		"context is at its limit",
		"running out of context",
		"conversation is getting long",
		"conversation is too long",
		"approaching the limit",
		"approaching its limit",
		"nearing capacity",
		"nearing its capacity",
	}

	// ccWorkingPatterns indicates the agent is actively producing output.
	// CRITICAL: When these patterns match, DO NOT INTERRUPT the agent.
	ccWorkingPatterns = []string{
		"```",         // Code block delimiter (most reliable indicator)
		"writing to ", // File write operation
		"created ",    // File creation
		"modified ",   // File modification
		"deleted ",    // File deletion
		"reading ",    // File read operation
		"searching ",  // Search in progress
		"running ",    // Command execution
		"executing ",  // Command execution
		"installing ", // Package installation
		"compiling",   // Compilation
		"building",    // Build process
		"testing",     // Test execution
		"fetching",    // Network operation
		"downloading", // Download operation
		"uploading",   // Upload operation
	}

	// ccIdlePatterns indicates the agent is waiting for user input.
	// When these match at the end of output, it's safe to restart or send new work.
	// NOTE: "bypass permissions on" was removed — it matches the permanent status bar,
	// causing agents to always appear idle even while actively working.
	ccIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),      // Prompt waiting for input
		regexp.MustCompile(`(?m)^>\s*$`), // Prompt line (empty prompt waiting for input)
		regexp.MustCompile(`Human:\s*$`), // Conversation mode prompt
		regexp.MustCompile(`waiting for input`),
		regexp.MustCompile(`(?m)^.{0,40}\?\s*$`), // Short question prompt (max 40 chars to avoid matching reasoning output)
		// Claude Code TUI patterns (welcome screen)
		regexp.MustCompile(`(?i)claude\s+code\s+v[\d.]+`), // Version banner
		regexp.MustCompile(`(?i)welcome\s+back`),          // Welcome message
		regexp.MustCompile(`╰─>\s*$`),                     // Arrow prompt
		regexp.MustCompile(`(?m)❯[\s\x{00a0}]*$`),         // Unicode heavy right-pointing angle prompt (multiline, NBSP-aware)
	}

	// ccSpinnerActivePatterns detect Claude Code's randomized spinner verbs
	// (e.g. "Bunning… (3s)", "Scurrying… (12s)", "Running…", "· thinking", "· thought for 5s").
	// When these match, the agent is actively working — NOT idle.
	ccSpinnerActivePatterns = []*regexp.Regexp{
		regexp.MustCompile(`\S+…\s+\(`),         // Timing spinners: "Bunning… (3s)"
		regexp.MustCompile(`·\s*thinking`),      // Extended thinking indicator
		regexp.MustCompile(`·\s*thought\s+for`), // Past thinking indicator (still active context)
		regexp.MustCompile(`Running…`),          // Explicit running spinner
	}

	// claudeActiveSpinnerLineRe matches a Claude Code *live* spinner line — the
	// status line Claude renders just above its bottom-pinned input box while a
	// turn is in flight. Derived from the scrubbed real-capture layouts tracked
	// in internal/agent/testdata/:
	//
	//   ✻ Monitoring 17 agents… (ctrl+c to interrupt · … · 15m 52s · …)
	//   ✻ Compacting conversation… (ctrl+c to interrupt · … · 17m 50s · …)
	//   ✻ Whirlpooling… (ctrl+c to interrupt · … · 2m 44s · thinking)
	//   ✢ Implementing Remaining BV Robot Modes… (ctrl+c to interrupt · …)
	//
	// The defining shape is a verb/phrase ending in the ellipsis glyph "…"
	// immediately followed by the timer/interrupt parenthetical "(". This is
	// deliberately distinct from the completion line (which has no "…(" and no
	// open paren) so the two never collide.
	claudeActiveSpinnerLineRe = regexp.MustCompile(`\S+…\s*\(`)

	// claudeInFlightHintRe matches the in-flight footer hint Claude shows only
	// while a turn is running ("ctrl+c to interrupt" / "esc to interrupt"). It is
	// a second, independent signal of active work for spinner frames that render
	// without the "…(" shape.
	claudeInFlightHintRe = regexp.MustCompile(`(?i)(ctrl\+c|esc)\s+to\s+interrupt`)

	// claudeThinkingSpinnerRe matches the extended-thinking spinner ("· thinking")
	// but NOT the past-tense annotation ("thought for 14s") which can appear as a
	// prose tail inside a finished completion summary.
	claudeThinkingSpinnerRe = regexp.MustCompile(`·\s*thinking\b`)

	// claudeCompletionLineRe matches Claude Code's turn-ended completion line.
	// Derived from real captures: glyph-led, whole-line, "<Verb> for <duration>"
	// with NO ellipsis and NO open paren. Observed verbs include Cooked, Baked,
	// Cogitated, Churned, Brewed, Worked, Crunched — Claude randomizes the verb,
	// so the regex keys on the structural "<Capitalized word> for <Nm Ns>" shape
	// behind one of the asterisk-family spinner glyphs rather than an enumerated
	// verb list.
	//
	//   ✻ Cooked for 1m 42s
	//   ✻ Baked for 44m 28s
	//   ✻ Crunched for 10s · done 11:09 PM · 1 shell still running
	//
	// Current Claude Code appends " · done <time>" and " · N shell(s) still
	// running" segments; every completion line in a live swarm (2026-10)
	// carried one, so a bare end-of-line anchor recognized none of them.
	//
	// It must NOT match an active spinner ("Whirlpooling… (… · 2m 44s …)") nor a
	// "thought for 14s" prose annotation, hence: the leading glyph + verb, the
	// literal " for ", a duration, then only "·"-separated segments that carry
	// no "(" / "…" progress decoration up to the end of the line.
	//
	// The verb class is the Unicode capitalized-word class `\p{Lu}\p{Ll}+`
	// rather than ASCII `[A-Z][a-z]+`: Claude's whimsical spinner verbs include
	// accented forms ("✻ Sautéed for 36s", "✻ Flambéed for 12s") whose é/ü/etc.
	// fall outside `[a-z]` and would break recognition of the turn-ended line —
	// leaving a stale active spinner higher in the capture unsuppressed and the
	// pane misclassified as still WORKING. `\p{Lu}` (capitalized first letter)
	// preserves the anti-prose constraint; the whole-line and duration anchors
	// are unchanged.
	claudeCompletionLineRe = regexp.MustCompile(`(?m)^\s*[✻✶✳✢✽✦*]\s+\p{Lu}\p{Ll}+\s+for\s+(?:\d+\s*[hms]\s*)+(?:·[^\n…(]*)?$`)

	// claudeNewTaskFooterRe matches the post-turn "new task?" hint Claude parks at
	// after a turn ends (often paired with a "/clear to save … tokens" line). It
	// is a turn-ended marker, not active work.
	claudeNewTaskFooterRe = regexp.MustCompile(`(?im)^\s*new\s+task\?\s*/clear\b`)

	// claudeTerminalErrorLineRe matches Claude's rendered tool-result failure
	// line. Keep this glyph-anchored so queued compose-box text or spinner labels
	// containing "Error:" cannot terminate an otherwise live turn. Claude uses
	// NBSP padding in real captures, so the post-glyph class is Unicode-aware.
	claudeTerminalErrorLineRe = regexp.MustCompile(`(?i)^\s*⎿[\s\x{00a0}]*error:`)

	// ccErrorPatterns indicates an error condition.
	ccErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
		"panic:",
		"fatal:",
		"abort:",
		"permission denied",
		"access denied",
		"connection refused",
		"timed out",
		"timeout error",
	}

	// ccHeaderPattern confirms output is from Claude Code.
	ccHeaderPattern = regexp.MustCompile(`(?i)\b(opus|claude|sonnet|haiku)\b\s*\d*\.?\d*`)
)

// Codex CLI (cod) patterns for state detection.
var (
	// codContextPattern extracts the explicit context percentage.
	// This is the most valuable metric - Codex shows "47% context left".
	// Example: "47% context left · ? for shortcuts"
	codContextPattern = regexp.MustCompile(`(\d+)%\s*context\s*left`)

	// codTokenPattern extracts token usage from response.
	// Example: "Token usage: total=219,582 input=206,150 ..."
	codTokenPattern = regexp.MustCompile(`Token usage:\s*total=(\d[\d,]*)`)

	// codRateLimitPatterns indicates the agent hit usage limits.
	codRateLimitPatterns = []string{
		"you've reached your usage limit",
		"you.ve reached your usage limit",
		// Codex's current banner phrasing (bd-wtm0w): "You've hit your
		// usage limit ... try again at <date>", plus plan-limit variants.
		// Matching is substring containment, so the bare "hit your usage
		// limit" covers both the "you've"/"you have" prefixes. This list
		// cannot delegate to internal/ratelimit (import cycle: ratelimit
		// imports agent); keep it in sync with ratelimit's canonical
		// usageLimitBannerPatterns when provider copy changes.
		"hit your usage limit",
		"usage limit reached",
		"plan limit reached",
		"rate limit exceeded",
		"rate limit",
		"quota exceeded",
		"capacity reached",
		"maximum requests",
		"too many requests",
	}

	// codWorkingPatterns indicates active output production.
	codWorkingPatterns = []string{
		"```",       // Code block
		"editing ",  // File edit
		"creating ", // File creation
		"writing ",  // File write
		"reading ",  // File read
		"running ",  // Command execution
		"$ ",        // Shell command output indicator
		"applying ", // Applying changes
		"patching ", // Patch application
		"deleting ", // File deletion
	}

	// Codex keeps its input chevron and context footer rendered while a turn is
	// active, so those idle-looking elements cannot outrank a live spinner. Keep
	// these structural markers separate from codWorkingPatterns: substring-based
	// parser hints are useful for recent output, while these markers are strong
	// enough to override the persistent prompt chrome.
	codexActiveWorkLineRe = regexp.MustCompile(`(?im)^\s*[•·◐◑◒◓⬤]\s*(?:Working|Waiting\s+for\s+background|Thinking)\b`)
	codexInterruptHintRe  = regexp.MustCompile(`(?i)esc\s+to\s+i(?:nterrupt\b|\S*…|\S*\.\.\.)`)

	// codIdlePatterns indicates waiting for input.
	codIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),                               // Standard prompt
		regexp.MustCompile(`\?\s*for\s*shortcuts`),                // Codex prompt line
		regexp.MustCompile(`codex>\s*$`),                          // Codex prompt
		regexp.MustCompile(`(?m)^\s*(?:[│┃|]\s*)?[›»](?:\s.*)?$`), // Codex chevron prompt, bare or bordered ("»" at effort ultra, GH#273)
	}

	// codErrorPatterns indicates error conditions.
	codErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
		"could not",
		"unable to",
	}

	// codHeaderPattern confirms output is from Codex CLI.
	codHeaderPattern = regexp.MustCompile(`(?i)\b(codex|openai|gpt-\d)\b`)
)

const codexLiveTailLines = 15

// Gemini CLI (gmi) patterns for state detection.
var (
	// gmiMemoryPattern extracts memory usage.
	// Less precise than Codex percentage but still useful.
	// Example: "gemini-3-pro-preview /model | 396.8 MB"
	gmiMemoryPattern = regexp.MustCompile(`/model\s*\|\s*(\d+\.?\d*)\s*MB`)

	// gmiYoloPattern detects YOLO mode status.
	// YOLO mode affects execution behavior (auto-approve commands).
	gmiYoloPattern = regexp.MustCompile(`(?i)YOLO\s*mode:\s*(ON|OFF)`)

	// gmiRateLimitPatterns indicates rate limiting.
	// Gemini is less explicit about limits, so we use broader heuristics.
	gmiRateLimitPatterns = []string{
		"quota exceeded",
		"quota",
		"limit reached",
		"rate limit",
		"try again",
		"capacity",
		"resource exhausted",
	}

	// gmiWorkingPatterns indicates active output.
	gmiWorkingPatterns = []string{
		"```",         // Code block
		"creating ",   // File creation
		"writing ",    // File write
		"executing ",  // Command execution
		"running ",    // Running command
		"generating ", // Content generation
		"analyzing ",  // Analysis
		"processing",  // General processing
		"thinking",    // Chain of thought
	}

	// gmiIdlePatterns indicates waiting for input.
	gmiIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),       // Standard prompt
		regexp.MustCompile(`gemini>\s*$`), // Gemini prompt
	}

	// gmiErrorPatterns indicates error conditions.
	gmiErrorPatterns = []string{
		"error",
		"failed",
		"exception",
		"invalid",
	}

	// gmiShellModePattern detects shell mode.
	// GOTCHA: Shell mode is triggered by "!" prefix in prompts.
	gmiShellModePattern = regexp.MustCompile(`^!\s*`)

	// gmiHeaderPattern confirms output is from Gemini CLI.
	gmiHeaderPattern = regexp.MustCompile(`(?i)(gemini.*preview|gemini-\d|google\s+ai)`)
)

// Antigravity CLI (agy) patterns for state detection. Its prompt and live-work
// footer differ from Gemini even though both providers share model/memory and
// rate-limit vocabulary (GH#270).
var (
	// agyHeaderPattern confirms output is from the Antigravity CLI.
	agyHeaderPattern = regexp.MustCompile(`(?i)antigravity`)

	// agyCancelHintRe matches the footer shown only while a turn is active.
	agyCancelHintRe   = regexp.MustCompile(`(?i)\besc\s+to\s+cancel\b`)
	agyCancelFooterRe = regexp.MustCompile(`(?i)^[ \t]*esc\s+to\s+cancel\b`)

	// The bare composer prompt is followed by shortcut/model footer lines, so
	// Gemini's end-of-buffer prompt expression cannot see it.
	agyIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\s*>\s*$`),
		regexp.MustCompile(`(?i)\?\s+for\s+shortcuts`),
	}
)

const agyLiveTailLines = 15

// Provider errors begin on their own row. Keep the historical Antigravity
// diagnostic matcher separate from the stricter HTTP evidence required to
// recommend switching accounts: a bare "429 files" is not a refusal.
const limitRowLead = `(?im)^[ \t]*(?:[✕✖×■⚠!][ \t]*)?`
const limitErrorLead = `(?:\[(?:api[ \t]+)?error:[ \t]*|(?:api[ \t]+)?error:[ \t]*)`
const limitRowMessage = `(?:api[ \t]+)?rate[ _-]*limit(?:[ _-]*(?:error|exceeded|reached|hit)|ed)\b|` +
	`(?:(?:your|individual)[ \t]+)?quota[ \t]+(?:has[ \t]+been[ \t]+)?(?:exceeded|exhausted|reached)\b|(?:you[ \t]+(?:have[ \t]+)?)?exceeded[ \t]+your[ \t]+(?:current[ \t]+)?quota\b|` +
	`you(?:['’.]ve|[ \t]+have)?[ \t]+(?:hit|reached)[ \t]+your[ \t]+(?:(?:usage|rate|plan)[ \t]+)?limits?\b|resource[ _-]*exhausted\b|too[ \t]+many[ \t]+requests\b|` +
	`(?:claude[ \t]+)?(?:usage|request|plan)[ \t]+limits?[ \t]+(?:exceeded|reached|hit)\b`

var agyExplicitRateLimitRe = regexp.MustCompile(limitRowLead + limitErrorLead + `?(?:(?:http(?:/[0-9.]+)?[ \t]+|status[ \t:=]+)?429\b|` + limitRowMessage + `)`)
var explicitRateLimitBannerRe = regexp.MustCompile(limitRowLead + `(?:` + limitErrorLead + `429\b|` + limitErrorLead + `?(?:` +
	`(?:http(?:/[0-9.]+)?[ \t]+|(?:status|error)[ \t:=]+)429\b|429[ \t:–-]+(?:too many requests|resource[ _-]exhausted|rate[ _-]limit)\b|` + limitRowMessage + `))`)

// Claude lists counted job kinds in front of the manage action. Match the
// list's grammar so new kinds and mixed lists use the same readiness rule.
const countedJobKind = `[0-9]+\s+[a-zA-Z]+(?:\s+[a-zA-Z]+)*`
const countedJobList = countedJobKind + `(?:,\s*` + countedJobKind + `)*`
const claudeJobMode = `(?:[⏵▶]{2}[^\n]*?|\? for shortcuts)`

// Codex truncates the running label to fit the terminal. Require an actual
// prefix plus an ellipsis so unrelated words do not become job evidence.
const codexJobRunning = `(?:running|(?:r|ru|run|runn|runni|runnin|running)(?:…|\.\.\.))`

var (
	jobComposerRe           = regexp.MustCompile(`(?m)^[ \t]*(?:[│┃|][ \t]*)?(?:[❯›»>](?:[ \t].*)?|codex>)[ \t]*$`)
	claudeModeFooterRe      = regexp.MustCompile(`(?m)^[ \t]*` + claudeJobMode + `[ \t]*$`)
	claudeJobFooterRe       = regexp.MustCompile(`(?m)^[ \t]*(?:` + claudeJobMode + `[ \t]*·\s*)?(` + countedJobList + `)(?:[ \t]*·[^·\n]*)*?\s*·\s*↓\s+to\s+manage(?:[ \t]*·[^\n]*)?[ \t]*$`)
	claudeJobSuffixRe       = regexp.MustCompile(`·\s*(` + countedJobList + `)\s+still\s+running\s*$`)
	claudeJobContinuationRe = regexp.MustCompile(`(?m)^[ \t]*·\s*(` + countedJobList + `)\s+still\s+running[ \t]*$`)
	// Known spinner labels remain valid; custom phrases need the live
	// interrupt hint on the same row, before the background-terminal count.
	codexJobFooterRe = regexp.MustCompile(`(?m)^[ \t]*(?:\? for shortcuts[ \t]+(?:·[ \t]*)?|[•·◐◑◒◓⬤][ \t]+(?:(?:Working|Waiting|Thinking)\b|[^\n]*\besc[ \t]+to[ \t]+interrupt\b)[^\n]*?·\s*)?([0-9]+)\s+background\s+terminals?\s+` + codexJobRunning + `(?:[ \t]*·[^\n]*)?[ \t]*$`)
	agyModeFooterRe  = regexp.MustCompile(`(?m)^[ \t]*\? for shortcuts(?:[ \t]+[^\n]*)?$`)
	agyJobFooterRe   = regexp.MustCompile(`(?m)^[ \t]*(?:\? for shortcuts[ \t]+(?:[^·\n]*·[ \t]*)*)?([0-9]+)\s+task(?:s|\(s\))?\s*·\s*/tasks(?:[ \t]*·[^\n]*)?[ \t]*$`)
)

// BackgroundJobCount reports jobs the provider still owns after returning to
// its composer. Read the newest count in the live frame; the completion
// summary and management footer can both describe the same jobs.
func BackgroundJobCount(output string, agentType AgentType, paneWidth int) int {
	agentType = agentType.Canonical()
	var footer *regexp.Regexp
	switch agentType {
	case AgentTypeClaudeCode:
		footer = claudeJobFooterRe
	case AgentTypeCodex:
		footer = codexJobFooterRe
	case AgentTypeAntigravity:
		footer = agyJobFooterRe
	default:
		return 0
	}
	clean := trimTrailingBlankLines(stripANSICodes(strings.ReplaceAll(output, "\r\n", "\n")))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, claudeLiveTailLines))
	if trailingShellExitPromptRe.MatchString(strings.TrimSpace(tail[strings.LastIndexByte(tail, '\n')+1:])) {
		return 0
	}
	tail = strings.ReplaceAll(tail, "\u00a0", " ")
	var summaryCount int
	if agentType == AgentTypeClaudeCode {
		// A fresh completion supersedes job reports from earlier turns.
		if completions := claudeCompletionLineRe.FindAllStringIndex(tail, -1); len(completions) > 0 {
			last := completions[len(completions)-1]
			if m := claudeJobSuffixRe.FindStringSubmatch(tail[last[0]:last[1]]); m != nil {
				summaryCount = countBackgroundJobs(m[1])
			}
			tail = tail[last[1]:]
		}
		// A narrow capture can place the turn's counted job list and
		// "still running" suffix on a row of their own.
		if rows := claudeJobContinuationRe.FindAllStringSubmatchIndex(tail, -1); len(rows) > 0 {
			last := rows[len(rows)-1]
			summaryCount = countBackgroundJobs(tail[last[2]:last[3]])
			tail = tail[last[1]:]
		}
	}
	// Scope controls to the current composer. Codex can put its terminal
	// footer immediately ABOVE the composer, alone or on its Working line.
	// Only whitespace separates that live row from the composer.
	if prompts := jobComposerRe.FindAllStringIndex(tail, -1); len(prompts) > 0 {
		if len(prompts) > 1 {
			summaryCount = 0
		}
		prompt := prompts[len(prompts)-1]
		before := tail[:prompt[0]]
		tail = tail[prompt[1]:]
		if agentType == AgentTypeCodex {
			before = strings.TrimRightFunc(before, unicode.IsSpace)
			if rows := footer.FindAllStringIndex(before, -1); len(rows) > 0 {
				last := rows[len(rows)-1]
				if last[1] == len(before) {
					tail = before[last[0]:] + "\n" + tail
				}
			}
		}
	}
	// Multiple mode rows can survive a redraw. Ignore counts from earlier
	// renders, but allow a separate management row beside the current mode and
	// a standalone "? for shortcuts" hint line directly beneath a "⏵⏵" mode row.
	if agentType == AgentTypeClaudeCode {
		if modes := claudeModeFooterRe.FindAllStringIndex(tail, -1); len(modes) > 0 {
			if len(modes) > 1 {
				start := modes[len(modes)-1][0]
				lastRow := strings.TrimSpace(tail[modes[len(modes)-1][0]:modes[len(modes)-1][1]])
				prevRow := strings.TrimSpace(tail[modes[len(modes)-2][0]:modes[len(modes)-2][1]])
				between := strings.TrimSpace(tail[modes[len(modes)-2][1]:modes[len(modes)-1][0]])
				if lastRow == "? for shortcuts" && between == "" &&
					(strings.HasPrefix(prevRow, "⏵⏵") || strings.HasPrefix(prevRow, "▶▶")) {
					start = modes[len(modes)-2][0]
				}
				tail = tail[start:]
			}
			summaryCount = 0
		}
	}
	if agentType == AgentTypeAntigravity {
		// The shortcut/model row is a complete status footer. Its newest
		// redraw supersedes older job counts even when it reports no jobs.
		if modes := agyModeFooterRe.FindAllStringIndex(tail, -1); len(modes) > 0 {
			tail = tail[modes[len(modes)-1][0]:]
		}
	}
	matches := footer.FindAllStringSubmatch(tail, -1)
	if len(matches) == 0 {
		return summaryCount
	}
	return countBackgroundJobs(matches[len(matches)-1][1])
}

// countBackgroundJobs sums a regex-validated count or counted job list.
func countBackgroundJobs(list string) int {
	total := 0
	for item := range strings.SplitSeq(list, ",") {
		// The regexp only captures unsigned decimal counts. Atoi saturates
		// at MaxInt on overflow; also avoid overflow summing mixed kinds.
		count, _ := strconv.Atoi(strings.Fields(item)[0])
		if count > math.MaxInt-total {
			return math.MaxInt
		}
		total += count
	}
	return total
}

// AntigravityActivelyWorking reports whether the trailing live TUI frame
// contains the provider's in-flight cancel hint.
func AntigravityActivelyWorking(output string, paneWidth int) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, agyLiveTailLines))
	return agyCancelHintRe.MatchString(tail)
}

// AntigravityLiveWorkTail returns the newest live work footer and any output
// below it. An empty tail means no authoritative work frame was found.
// foreground distinguishes an active turn's cancel footer from a background
// task footer: background jobs do not prove that a provider limit has lifted.
// Errors below the returned boundary are newer than the work evidence and
// must still be honored. A shell or trust dialog invalidates the work frame.
func AntigravityLiveWorkTail(output string, paneWidth int) (tail string, foreground bool) {
	clean := trimTrailingBlankLines(stripANSICodes(strings.ReplaceAll(output, "\r\n", "\n")))
	if HasTrailingShellExitPrompt(clean) || TrustDialogVisible(clean) {
		return "", false
	}
	live := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, agyLiveTailLines))
	lines := strings.Split(live, "\n")
	hasJobs := BackgroundJobCount(clean, AgentTypeAntigravity, paneWidth) > 0
	for i := len(lines) - 1; i >= 0; i-- {
		if agyCancelFooterRe.MatchString(lines[i]) {
			return strings.Join(lines[i:], "\n"), true
		}
		if hasJobs && agyJobFooterRe.MatchString(strings.ReplaceAll(lines[i], "\u00a0", " ")) {
			return strings.Join(lines[i:], "\n"), false
		}
		// A newer composer or idle footer supersedes an earlier cancel
		// hint, including an explicit zero-task frame after work finished.
		if matchAnyRegex(lines[i], agyIdlePatterns) {
			return "", false
		}
	}
	return "", false
}

// AntigravityRateLimitOutput selects rate-limit evidence from the current
// Antigravity frame. A newer foreground turn supersedes prior limits. Owned
// background jobs do not prove recovery, but only an explicit provider banner
// outside completed tool cells may override that live work (#398).
func AntigravityRateLimitOutput(output string, paneWidth int) string {
	liveTail, foreground := AntigravityLiveWorkTail(output, paneWidth)
	if liveTail == "" {
		return output
	}
	if foreground {
		return liveTail
	}

	outside := AntigravityOutputOutsideToolResults(output)
	recent := util.GetLastNLines(trimTrailingBlankLines(outside), 50)
	if !HasAntigravityRateLimitBanner(recent) {
		return ""
	}
	return recent
}

// HasAntigravityRateLimitBanner reports an explicit provider limit in the
// supplied evidence. Call AntigravityRateLimitOutput first when inspecting a
// full capture so historical banners cannot override a newer foreground turn.
func HasAntigravityRateLimitBanner(output string) bool {
	return agyExplicitRateLimitRe.MatchString(stripANSICodes(output))
}

// HasExplicitRateLimitBanner reports an anchored provider limit/error banner.
// Callers must first select the current frame when acting on pane output.
func HasExplicitRateLimitBanner(output string) bool {
	return explicitRateLimitBannerRe.MatchString(stripANSICodes(output))
}

// AntigravityOutputOutsideToolResults strips completed Antigravity tool cells
// ("● Ran ..." and their indented output lines) while preserving ownerless text
// so a real provider error above a background-task footer still blocks the pane
// while routine tool failures do not override live background work (#389, #394).
func AntigravityOutputOutsideToolResults(content string) string {
	clean := stripANSICodes(strings.ReplaceAll(content, "\r\n", "\n"))
	lines := strings.Split(clean, "\n")
	inTool := false
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "● Ran ") {
			inTool = true
			lines[i] = ""
			continue
		}
		if inTool && (line[0] == ' ' || line[0] == '\t') {
			lines[i] = ""
			continue
		}
		inTool = false
	}
	return strings.Join(lines, "\n")
}

// Cursor (cursor) patterns.
var (
	cursorRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
	}

	cursorWorkingPatterns = []string{
		"```",
		"writing ",
		"reading ",
		"searching ",
		"analyzing ",
		"generating ",
	}

	cursorIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),
		regexp.MustCompile(`cursor>\s*$`),
	}

	cursorErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}

	cursorHeaderPattern = regexp.MustCompile(`(?i)(cursor|cursor\s+ai)`)
)

// Windsurf (windsurf) patterns.
var (
	windsurfRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
	}

	windsurfWorkingPatterns = []string{
		"```",
		"writing ",
		"reading ",
		"searching ",
		"analyzing ",
		"generating ",
	}

	windsurfIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),
		regexp.MustCompile(`windsurf>\s*$`),
	}

	windsurfErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}

	windsurfHeaderPattern = regexp.MustCompile(`(?i)(windsurf|windsurf\s+ide)`)
)

// Aider (aider) patterns.
var (
	aiderRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
	}

	aiderWorkingPatterns = []string{
		"```",
		"applied edit",
		"committing",
		"repo-map",
		"analyzing",
		"searching",
	}

	aiderIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),
		regexp.MustCompile(`aider>\s*$`),
	}

	aiderErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}

	aiderHeaderPattern = regexp.MustCompile(`(?i)(aider|aider\s+chat)`)
)

// Grok Build (grok) patterns for state detection.
//
// Derived from live captures of the official Grok Build TUI (grok 1.0.5,
// authenticated SuperGrok session, observed at 80/120/200-column widths for
// GH#251 phase 2). The TUI renders:
//
//   - a bottom-pinned bordered composer:      │ ❯ <text>              │
//   - a status line on the composer's bottom
//     border (permanent chrome):              ─ Grok 4.6 (high) · always-approve ─╯
//   - a live activity line while a turn is
//     in flight (braille spinner + verb):     ⠹ Waiting for response… 0.7s   … [stop]
//     ⠸ Thinking… 0.0s
//     ⠙ Responding… 1.7s
//   - a footer hint that carries "Esc:cancel"
//     ONLY while a turn is in flight:         Shift+Tab:mode  │  Esc:cancel  │  Ctrl+x:shortcuts
//   - a turn-ended summary:                   Worked for 12s
//   - an interrupt acknowledgement (Ctrl+C
//     during a turn cancels it; Ctrl+C at
//     idle is a no-op):                        Turn cancelled by user in 3.0s.
//
// Like Claude Code and codex, the composer box is drawn DURING work, so the
// "❯" glyph alone is never idle evidence — GrokActivelyWorking must be
// consulted first (see detectStateFlags).
var (
	grokRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
		"usage limit",
	}

	grokWorkingPatterns = []string{
		"```",
		"writing ",
		"reading ",
		"running ",
		"executing ",
		"searching ",
		"generating ",
	}

	// grokActiveWorkLineRe matches the live activity line grok renders while a
	// turn is in flight: a braille spinner frame followed by one of the three
	// observed phase verbs and the ellipsis glyph.
	grokActiveWorkLineRe = regexp.MustCompile(`(?m)^\s*[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s*(?:Waiting for response|Thinking|Responding)…`)

	// grokCancelHintRe matches the "Esc:cancel" footer hint that grok shows
	// only while a turn is in flight (it disappears at idle) — a second,
	// independent in-flight signal for frames where the spinner line wrapped
	// or scrolled out of the live tail.
	grokCancelHintRe = regexp.MustCompile(`Esc:cancel`)

	// grokIdlePatterns indicates waiting for input. The bordered composer line
	// ("│ ❯ …") is permanent chrome; callers must gate on !GrokActivelyWorking
	// (detectStateFlags does) before trusting it as idle evidence.
	grokIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\s*│\s*❯`),               // Bordered composer line
		regexp.MustCompile(`(?m)^\s*Worked\s+for\s+\d`),   // Turn-ended summary
		regexp.MustCompile(`Turn cancelled by user`),      // Post-interrupt acknowledgement
		regexp.MustCompile(`(?i)grok\s+build\s+\d+\.\d+`), // Welcome banner (fresh spawn)
	}

	grokErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}

	// grokHeaderPattern confirms output is from the Grok Build TUI. The
	// status-line chrome ("Grok 4.6 (high) · always-approve") and the welcome
	// banner ("Grok Build  1.0.5") are both matched.
	grokHeaderPattern = regexp.MustCompile(`(?i)(grok\s+build|grok\s+\d+\.\d+\s*\()`)

	// grokStatusModelRe matches Grok Build's bottom-border model label, e.g.
	// "─ Grok 4.6 (high) · always-approve ─╯" or "─ Grok 4 Fast · … ─╯".
	grokStatusModelRe = regexp.MustCompile(`(?i)[─━]\s*Grok\s+(\d+(?:\.\d+)?(?:\s+fast|\s+mini)?)\b`)
)

// GrokStatusLineModel extracts the canonical model identifier rendered on a
// Grok Build composer's bottom border (e.g. "Grok 4.6 (high)" -> "grok-4.6"),
// or returns "" when no Grok status border is visible.
func GrokStatusLineModel(output string) string {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, grokLiveTailLines)
	matches := grokStatusModelRe.FindAllStringSubmatch(tail, -1)
	if len(matches) == 0 {
		return ""
	}
	suffix := strings.ToLower(strings.Join(strings.Fields(matches[len(matches)-1][1]), "-"))
	if suffix == "" {
		return ""
	}
	return "grok-" + suffix
}

// grokLiveTailLines bounds the live-tail window scanned for grok working
// classification. Grok pins its composer and activity line to the bottom of
// the screen, like codex, so the same budget applies.
const grokLiveTailLines = 15

// GrokActivelyWorking reports whether a Grok Build pane's trailing live window
// shows an in-flight turn: the braille spinner activity line ("⠹ Waiting for
// response… / Thinking… / Responding…") or the "Esc:cancel" footer hint, both
// of which grok renders only while a turn is running. The live window is
// width-adaptive; paneWidth is the real tmux pane width, pass 0 when unknown.
func GrokActivelyWorking(output string, paneWidth int) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, grokLiveTailLines))
	return grokActiveWorkLineRe.MatchString(tail) || grokCancelHintRe.MatchString(tail)
}

// OpenCode (oc, https://opencode.ai) patterns (ntm#261). Derived from the
// TUI source (packages/tui/src/component/prompt/index.tsx): the composer
// hint text reads `Ask anything... "<example>"` and is drawn only while
// the prompt is empty, i.e. at idle; while a turn runs the TUI renders a
// spinner plus an `esc interrupt` (after one press: `esc again to
// interrupt`) footer hint that disappears at idle.
var (
	ocRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
		"usage limit",
	}

	ocWorkingPatterns = []string{
		"esc interrupt",
		"esc again to interrupt",
	}

	// ocHeaderPattern matches explicit OpenCode footer/banner branding lines.
	ocHeaderPattern = regexp.MustCompile(`(?i)(?:•\s+OpenCode\s+\d+\.\d+|(?m:^[ \t]*opencode\s+v?\d+\.\d+))`)

	// ocInterruptHintRe matches the footer hint OpenCode shows only while a
	// turn is in flight.
	ocInterruptHintRe = regexp.MustCompile(`(?i)\besc\s+(?:again\s+to\s+)?interrupt\b`)

	// ocIdlePatterns indicates the empty composer is waiting for input.
	// Callers gate on !OpencodeActivelyWorking first (detectStateFlags does).
	ocIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bAsk anything\b`),
		regexp.MustCompile(`(?m)^\s*Interrupted\s*$`), // post-interrupt acknowledgement
	}

	ocErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}
)

// ocLiveTailLines bounds the live-tail window scanned for the OpenCode
// working veto; the footer sits at the bottom of the screen like grok's.
const ocLiveTailLines = 15

// OpencodeActivelyWorking reports whether an OpenCode pane's trailing live
// window shows an in-flight turn via the `esc interrupt` footer hint.
// paneWidth is the real tmux pane width; pass 0 when unknown.
func OpencodeActivelyWorking(output string, paneWidth int) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, ocLiveTailLines))
	return ocInterruptHintRe.MatchString(tail)
}

const (
	opencodeComposerBar         = "┃"
	opencodeComposerRule        = "╹"
	opencodePlaceholderPrefix   = "Ask anything"
	opencodeIdleTrailingMaxRows = 12
)

var (
	// These are whole native footer rows, not substrings in transcript prose.
	// The working animation contains only symbols before its interrupt hint.
	opencodeFooterLineRe    = regexp.MustCompile(`^(?:[^\p{L}\p{N}]*esc\s+(?:again\s+to\s+)?interrupt(?:\s+|$))?(?:tab\s+agents(?:\s+ctrl\+p\s+commands)?|ctrl\+p\s+commands|/commands\s+@context)?(?:\s*•\s+OpenCode\s+\d+\.\d+\.\d+(?:[-+][\w.-]+)?)?$`)
	opencodeWelcomeStatusRe = regexp.MustCompile(`^(?:/.*|~(?:/.*)?|[A-Za-z]:[\\/].*)\s{2,}\d+\.\d+\.\d+(?:[-+][\w.-]+)?$`)
	opencodePlaceholderRe   = regexp.MustCompile(`^` + opencodePlaceholderPrefix + `(?:(?:…|\.\.\.)(?:\s+(?:"[^"]*"|“[^”]*”))?)?$`)
)

// opencodeComposerFooterLive accepts only the chrome below the last composer.
// The welcome screen centers its input box well above the bottom of a tall
// pane, so a fixed row distance would reject real captures. Instead, blank
// padding is harmless and every nonblank row must belong to its native footer.
func opencodeComposerFooterLive(lines []string, rule int) bool {
	tipSeen, statusSeen, rows := false, false, 0
	for _, line := range lines[rule+1:] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rows++
		if statusSeen || rows > opencodeIdleTrailingMaxRows {
			return false
		}
		switch {
		case !tipSeen && opencodeFooterLineRe.MatchString(line):
		case !tipSeen && strings.HasPrefix(line, "● Tip "):
			tipSeen = true
		case opencodeWelcomeStatusRe.MatchString(line):
			statusSeen = true
		default:
			return false
		}
	}
	return true
}

// ParseOpencodeComposer extracts the text currently in an OpenCode (sst/opencode
// 1.18+) composer from a visible-pane capture. found is false when no live
// composer is on screen or when an interactive gate or shell-exit prompt owns
// input. The returned draft joins input rows with newlines and is empty for an
// empty composer (including one showing only the default prompt hint).
func ParseOpencodeComposer(output string) (draft string, found bool) {
	frame, found := parseOpencodeComposer(output)
	return frame.draft, found
}

// opencodeComposerFrame keeps the live frame's geometry alongside its draft.
// The sidebar reader must use the same composer and freshness evidence as
// input delivery, rather than finding unrelated accounting-shaped prose.
type opencodeComposerFrame struct {
	draft    string
	lines    []string
	firstRow int
	ruleRow  int
	rightCol int // terminal cells, exclusive
}

func parseOpencodeComposer(output string) (opencodeComposerFrame, bool) {
	clean := strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n")
	if strings.TrimSpace(clean) == "" {
		return opencodeComposerFrame{}, false
	}
	if TrustDialogVisible(clean) || HasTrailingShellExitPrompt(clean) {
		return opencodeComposerFrame{}, false
	}
	if _, gated := DetectInteractiveGate(clean, 0); gated {
		return opencodeComposerFrame{}, false
	}
	lines := strings.Split(clean, "\n")
	rule, ruleCol, ruleEnd := -1, -1, 0
	for i := len(lines) - 1; i >= 0; i-- {
		runes := []rune(strings.TrimRight(lines[i], " \t"))
		for col, r := range runes {
			if r == ' ' || r == '\t' {
				continue
			}
			if string(r) == opencodeComposerRule {
				rule, ruleCol, ruleEnd = i, col, len(runes)
			}
			break
		}
		if rule >= 0 {
			break
		}
	}
	if rule < 1 {
		return opencodeComposerFrame{}, false
	}
	if !opencodeComposerFooterLive(lines, rule) {
		return opencodeComposerFrame{}, false
	}
	var rows []string // bottom-up
	for i := rule - 1; i >= 0; i-- {
		runes := []rune(lines[i])
		if len(runes) <= ruleCol || string(runes[ruleCol]) != opencodeComposerBar {
			break
		}
		end := min(len(runes), ruleEnd)
		rows = append(rows, strings.TrimSpace(string(runes[ruleCol+1:end])))
	}
	if len(rows) == 0 {
		return opencodeComposerFrame{}, false
	}
	// rows[0] is the agent/model line; the rest, reversed, is the input box.
	input := make([]string, 0, len(rows)-1)
	for i := len(rows) - 1; i >= 1; i-- {
		if rows[i] != "" {
			input = append(input, rows[i])
		}
	}
	frame := opencodeComposerFrame{
		lines:    lines,
		firstRow: rule - len(rows),
		ruleRow:  rule,
		rightCol: ansi.StringWidth(strings.TrimRight(lines[rule], " \t")),
	}
	if len(input) != 1 || !opencodePlaceholderRe.MatchString(input[0]) {
		frame.draft = strings.Join(input, "\n")
	}
	return frame, true
}

// OpencodeIdlePromptShowing reports whether an OpenCode pane is displaying an
// idle prompt (either the 1.18+ heavy-bar composer at any viewport height or
// the earlier boxed "Ask anything" composer), gated against in-flight work,
// modal trust gates, and shell-exit prompts.
func OpencodeIdlePromptShowing(output string) bool {
	clean := strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n")
	if strings.TrimSpace(clean) == "" {
		return false
	}
	if OpencodeActivelyWorking(clean, 0) || TrustDialogVisible(clean) || HasTrailingShellExitPrompt(clean) {
		return false
	}
	if _, gated := DetectInteractiveGate(clean, 0); gated {
		return false
	}
	if _, found := ParseOpencodeComposer(clean); found {
		return true
	}
	lines := strings.Split(clean, "\n")
	checked := 0
	for i := len(lines) - 1; i >= 0 && checked < opencodeIdleTrailingMaxRows; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		checked++
		if matchAnyRegex(trimmed, ocIdlePatterns) {
			return true
		}
		// A historical composer prompt hint followed by newer output is not a
		// live input box. Only the old boxed composer's closing rule and native
		// shortcut row may sit below its prompt hint or interrupt acknowledgment.
		if !opencodeFooterLineRe.MatchString(trimmed) &&
			strings.Trim(trimmed, "╰╯└┘─━═ ") != "" {
			return false
		}
	}
	return false
}

var (
	ocSidebarHeaderRe = regexp.MustCompile(`(?:^|\s{2,})(Context)\s*$`)
	ocSidebarTokensRe = regexp.MustCompile(`(?:^|\s{2,})([\d,]+(?:\.\d+)?)\s*([kKmM])?\s+tokens\s*$`)
	ocSidebarPctRe    = regexp.MustCompile(`(?:^|\s{2,})(\d+(?:\.\d+)?)%\s+used\s*$`)
)

// OpencodeContextUsage extracts OpenCode's live right-hand session sidebar
// context block ("Context" / "<N> tokens" / "<P>% used") from a visible-pane
// capture. Its three rows must align outside the live composer's right edge,
// as in the native 1.18 capture in testdata/opencode_working.txt. Standalone
// text, transcript examples, drafts, and old frames are not usage evidence.
func OpencodeContextUsage(output string) (usedPct float64, tokensUsed int64, ok bool) {
	frame, found := parseOpencodeComposer(output)
	if !found {
		return 0, 0, false
	}
	// Require continuous rule fill after the composer corner, not a line of
	// prose beginning with the same glyph.
	rule := strings.TrimSpace(frame.lines[frame.ruleRow])
	fill := strings.TrimPrefix(rule, opencodeComposerRule)
	if fill == "" || strings.Trim(fill, "▀━") != "" {
		return 0, 0, false
	}
	firstRow := 0
	for i := frame.firstRow - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(frame.lines[i]), opencodeComposerRule) {
			// A prior frame cannot lend its sidebar to a newer composer.
			firstRow = i + 1
			break
		}
	}
	for i := firstRow; i+2 < frame.firstRow; i++ {
		header := ocSidebarHeaderRe.FindStringSubmatchIndex(frame.lines[i])
		tokens := ocSidebarTokensRe.FindStringSubmatchIndex(frame.lines[i+1])
		pct := ocSidebarPctRe.FindStringSubmatchIndex(frame.lines[i+2])
		if header == nil || tokens == nil || pct == nil {
			continue
		}
		column := -1
		aligned := true
		for offset, match := range [][]int{header, tokens, pct} {
			prefix := frame.lines[i+offset][:match[2]]
			col := ansi.StringWidth(prefix)
			// tmux's native visible capture pads with spaces. Tabs do not
			// provide a stable column, and transcript text may not extend
			// into the gap between the composer and the session sidebar.
			if strings.Contains(prefix, "\t") || col < frame.rightCol+2 ||
				ansi.StringWidth(strings.TrimRight(prefix, " ")) > frame.rightCol ||
				(column >= 0 && column != col) {
				aligned = false
				break
			}
			column = col
		}
		if !aligned {
			continue
		}
		rawTok := strings.ReplaceAll(frame.lines[i+1][tokens[2]:tokens[3]], ",", "")
		tokVal, err := strconv.ParseFloat(rawTok, 64)
		if err != nil || tokVal < 0 {
			continue
		}
		if tokens[4] >= 0 {
			switch strings.ToLower(frame.lines[i+1][tokens[4]:tokens[5]]) {
			case "k":
				tokVal *= 1000
			case "m":
				tokVal *= 1000000
			}
		}
		pctVal, err := strconv.ParseFloat(frame.lines[i+2][pct[2]:pct[3]], 64)
		if err != nil || pctVal < 0 || pctVal > 100 {
			continue
		}
		if ok {
			// Multiple apparent native gauges leave the active reading
			// ambiguous; do not choose whichever happened to be last.
			return 0, 0, false
		}
		usedPct, tokensUsed, ok = pctVal, int64(tokVal+0.5), true
	}
	return usedPct, tokensUsed, ok
}

// Oh My Pi (omp, https://omp.sh) patterns for state detection.
//
// Derived from live tmux captures of omp v18.2.3 launched as
// `omp --auto-approve`, observed at 120- and 220-column widths under all three
// symbol presets (nerd, unicode, ascii). omp renders inline (no alternate
// screen) and pins a bordered composer box to the bottom of its output. The
// top border carries the status line and the embedded context gauge; the
// bottom border doubles as the draft's last input row, and a multi-line draft
// grows the box upward with bordered continuation rows:
//
//	╭── 󰵗   Union Alpha   proj ────6%─────────────󰁨──────────262K───╮
//	│  first line of a multi-line draft                             │
//	╰─ last line of the draft                                      ─╯
//
// (unicode: "╭── π > ⬢ Union Alpha > 🗑 proj ▶────6%…┃…262K───╮";
// ascii: "+-- pi > [M] Union Alpha > [T] proj >----6%…|…262K---+" over "+- … -+").
//
// While a turn is in flight omp replaces the status-line icon with a spinner
// frame plus an elapsed timer ("╭── ⠧ 1s   Union Alpha", ascii "+-- \ 5s >",
// "1m" once past a minute) and draws an activity line directly above the box
// that opens with the Esc interrupt hint: "󱊷 Working…" (nerd), "⎋ Working…"
// (unicode), "esc Working…" (ascii). During tool calls the label becomes the
// model's intent ("󱊷 Sleeping 25 seconds") but the hint glyph stays. Both
// signals vanish the moment the turn ends, so the permanent box is idle
// evidence only once both are absent.
//
// Other verified chrome:
//   - Esc interrupts a turn and leaves "F5 to Retry" above the idle box;
//     Ctrl+C does NOT interrupt (it clears the draft, and two presses within
//     ~0.5s on an empty draft quit omp); Ctrl+D on an empty draft quits.
//   - A large bracketed paste collapses into a draft token (" #1",
//     "📄 #1", "txt #1") with a preview box above whose bottom edge reads
//     "╰ +15 lines ─╯" ("+ +15 lines -+" in ascii).
//   - Typing "/" opens the slash-command autocomplete list BELOW the box.
//   - Provider failures end the turn and render a rule-framed block directly
//     above the quiet composer, ending in "Dismissed when you send your next
//     message." (" 401 Invalid API Key" from a bad key, " server_error:
//     ERROR" from an OpenRouter failure in a live swarm pane); sending any
//     new message dismisses it and resumes. An unknown --model boots with
//     `Warning: Model "x" not found` and a prompt then fails with "Error: No
//     model selected.".
//   - No omp rate-limit frame has been captured yet, so omp has no
//     rate-limit patterns: transcript text that merely mentions rate limits
//     must not park a pane in RATE_LIMITED_WAIT. A provider 429 surfaces as a
//     provider error.
var (
	ompWorkingPatterns = []string{
		"working…",
		"interrupting…",
	}

	// ompErrorPatterns are the non-framed error lines; the framed provider
	// error block is recognised structurally (OmpProviderError).
	ompErrorPatterns = []string{
		"error: no model selected",
		"warning: model \"",
	}

	// ompHeaderPattern matches the welcome banner's top edge
	// ("╭─── omp v18.2.3 ───" / "+--- omp v18.2.3 ---").
	ompHeaderPattern = regexp.MustCompile(`(?m)^\s*(?:╭─+|\+-+)\s+omp\s+v\d+\.\d+`)

	// ompComposerTopRe matches the box composer's top border: exactly two rule
	// glyphs after the corner, whitespace, then the status line. Tool-output
	// boxes ("╭────╮"), the banner ("╭─── omp v…") and the model selector
	// ("╭─ Models ─") never have that shape.
	ompComposerTopRe = regexp.MustCompile(`^\s*(?:╭──|\+--)\s+(\S.*)$`)
	// ompComposerBottomRe matches the box composer's bottom border, which is also
	// the draft's last input row.
	ompComposerBottomRe = regexp.MustCompile(`^\s*(?:╰─|\+-)(.*?)(?:─╯|-\+)\s*$`)
	// ompComposerBandBottomRe matches the default omp 18.22+ `composer.shape: band`
	// prompt row ("  ╰─ ..." or "  +- ...") which has no closing right border.
	// Requiring whitespace or EOL immediately after `╰─`/`+-` rejects tool-output
	// box footers (`╰─── Service: … ─╯`) and paste-preview footers (`╰ +3 lines ─`).
	ompComposerBandBottomRe = regexp.MustCompile(`^\s*(?:╰─|\+-)([ \t].*)?$`)
	// ompComposerBandTopRe matches the borderless status band rendered directly
	// above the curved prompt in `composer.shape: band` ("π > model > dir ▶─1%─",
	// "⠏ 18m > model > dir ▶─14%─", plus Nerd/ASCII presets).
	ompComposerBandTopRe = regexp.MustCompile(`^\s*((?:(?:π|󰵗|omp|pi)|\S\s+\d+[smh])\s*(?:>|❯|›)\s+\S.*)$`)
	// ompComposerBandWrapRe matches a wrapped continuation of a long `band` status
	// line on narrow panes (e.g. "▶─1%───┃───1M─" or "?6 > $0.06 ▶───14%──").
	ompComposerBandWrapRe = regexp.MustCompile(`^\s*(?:▶[─\-]|─{3,}|-{3,}|.*\s(?:>|❯|›)\s+\S.*▶|.*▶[─\-]*\d{1,3}(?:\.\d+)?%)`)
	// Empty omp composers can show right-aligned shortcut hints in the bottom
	// border (GH#342) — both in `box` and `band` shapes. Match the shipped symbol
	// presets and known labels only; left-aligned text and continuation rows
	// remain real draft input.
	ompComposerBottomHintRe = regexp.MustCompile(`[ \t]{2,}(?:(?:󰘶[ \t]+󰌒|⇧⇥|Shift\+Tab)[ \t]+to change thinking effort|(?:←[ \t]*←|Left[ \t]+Left)[ \t]+to see [1-9][0-9]* running agents?)[ \t]*$`)
	// ompComposerStandaloneHintRe matches a right-aligned omp key hint that
	// wrapped onto the visual line directly below an empty `band` prompt row on
	// narrow panes.
	ompComposerStandaloneHintRe = regexp.MustCompile(`^\s*(?:(?:󰘶[ \t]+󰌒|⇧⇥|Shift\+Tab)[ \t]+to change thinking effort|(?:←[ \t]*←|Left[ \t]+Left)[ \t]+to see [1-9][0-9]* running agents?)\s*$`)
	// ompComposerRowRe matches a bordered continuation row of the draft.
	ompComposerRowRe = regexp.MustCompile(`^\s*(?:│|\|)(.*?)(?:│|\|)\s*$`)
	// ompBusyStatusRe matches the in-flight status segment: one spinner frame
	// then the elapsed timer ("⠧ 1s", "\ 5s", "⠋ 1m").
	ompBusyStatusRe = regexp.MustCompile(`^\S\s+\d+[smh]\b`)
	// ompEscHintRe matches the activity line's interrupt hint in every symbol
	// preset, plus the trailing "⟨esc⟩" form earlier omp v18 builds rendered.
	ompEscHintRe = regexp.MustCompile(`^\s*(?:󱊷|⎋|esc)\s+\S|(?:⟨esc⟩|\[esc\])\s*$|^\s*[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]\s*Working…`)
	// ompContextGaugeRe extracts the context gauge: the usage percentage and,
	// when shown, the window size that follows it separated only by rule
	// fill, dividers and icons ("────6%────┃────262K─", "6.0%/262K", and the
	// compressed "──69%󰁨262K─" a crowded status line renders). Requiring the
	// window to follow the percentage keeps a size-like token in the session
	// title ("… 10K rows") from being read as the window.
	ompContextGaugeRe = regexp.MustCompile(`(?:^|[\s─\-])(\d{1,3}(?:\.\d+)?)%(?:[^\p{L}\p{N}]*?(\d+(?:\.\d+)?)([KkMm])(?:[^\p{L}\p{N}]|$))?`)
	// ompPasteTokenRe matches a collapsed bracketed-paste token in the draft.
	ompPasteTokenRe = regexp.MustCompile(`(?:^|\s)#\d+(?:\s|$)`)
	// ompPastePreviewFooterRe matches the paste preview box's bottom edge.
	ompPastePreviewFooterRe = regexp.MustCompile(`^\s*(?:╰|\+) \+\d+ lines [─\-]`)
	// ompSteeringHeaderRe matches the pending-steering block header omp draws
	// above the activity line when a message is submitted mid-turn
	// (" Steering · 1", then "   1. <message>" rows and an edit hint).
	ompSteeringHeaderRe = regexp.MustCompile(`^\s*Steering\s+·\s+(\d+)\s*$`)
	// ompSubagentsHeaderRe matches the running-subagents panel header omp
	// draws in the HUD above the activity line while subagents run
	// (" Subagents", then "  └─ • <Name> ⟨<role>⟩ <task>…" rows).
	ompSubagentsHeaderRe = regexp.MustCompile(`^\s*Subagents\s*$`)
	// ompSubagentRowRe matches one running-subagent row under that header.
	ompSubagentRowRe = regexp.MustCompile(`^\s*(?:[├└]─|[|\\+` + "`" + `]-)\s+[•*]\s+\S`)
	// ompRuleRe matches the full-width horizontal rule that frames omp's
	// dismissable provider-error block.
	ompRuleRe = regexp.MustCompile(`^\s*(?:─{8,}|-{8,})\s*$`)
	// ompDismissedRe matches that block's footer line.
	ompDismissedRe = regexp.MustCompile(`^\s*Dismissed when you send your next message\.\s*$`)
	// ompRetryHintRe matches the "F5 to Retry" hint omp draws between a failed
	// or interrupted turn and the composer (nerd preset prefixes a glyph).
	ompRetryHintRe = regexp.MustCompile(`^\s*(?:\S\s+)?F5 to Retry\s*$`)
)

const (
	// ompComposerScanLines bounds how many trailing non-blank rows are searched
	// for the composer's bottom border. The box is bottom-pinned, but the
	// slash-command autocomplete list renders below it.
	ompComposerScanLines = 40
	// ompComposerMaxRows bounds the continuation rows walked between the
	// bottom and top borders (omp caps the editor at 18 rows).
	ompComposerMaxRows = 24
	// ompSteeringScanLines bounds how far above the composer the pending-
	// steering header is searched for (header + queued-message previews +
	// edit hint + activity line).
	ompSteeringScanLines = 16
	// ompSubagentsScanLines bounds how far above the composer the subagents
	// panel header is searched for (header + one row per running subagent +
	// steering block + activity line).
	ompSubagentsScanLines = 24
	// ompProviderErrorMaxRows bounds the error text walked between the
	// provider-error block's footer and its opening rule.
	ompProviderErrorMaxRows = 12
)

// OmpComposer is the parsed live composer box of an omp pane.
type OmpComposer struct {
	// Found: a structurally complete composer box (bottom border, bordered
	// rows, status-line top border) is visible near the bottom of the capture.
	Found bool
	// Busy: the top border carries the in-flight spinner + elapsed timer.
	Busy bool
	// EscHint: the activity line directly above the box carries the Esc
	// interrupt hint.
	EscHint bool
	// Draft is the unsubmitted composer text (rows joined by "\n"); "" when
	// the composer is empty.
	Draft string
	// PasteToken: the draft holds a collapsed bracketed-paste token ("#1")
	// with its preview box drawn above the composer.
	PasteToken bool
	// RowsBelow counts non-blank rows rendered under the box (the
	// slash-command autocomplete list, or a shell prompt after omp exited).
	RowsBelow int
	// Steering is the count from the pending-steering block ("Steering · N")
	// omp draws above the activity line after a message is submitted while a
	// turn runs; 0 when no steering is pending. Pending steering means omp
	// is busy and will act on it, so it is in-flight evidence too.
	Steering int
	// Subagents counts the rows of the running-subagents panel (" Subagents"
	// header, "└─ • <Name> …" rows) in the HUD above the composer; 0 when no
	// subagent is listed. Listed subagents are in-flight work.
	Subagents int
	// ProviderError is the first line of the dismissable provider-error block
	// ("server_error: ERROR", "401 Invalid API Key") framed by rules directly
	// above the composer, with any leading icon glyph removed; "" when no such
	// block is shown. omp clears it when the next message is sent.
	ProviderError string
	// StatusLine is the top border's text after the corner glyphs.
	StatusLine string
	// TopLine is the index (in the capture's "\n"-split lines) of the
	// composer's top border; ActivityLine is the index of the Esc-hint
	// activity line above it, or -1. Both are meaningful only when Found.
	TopLine      int
	ActivityLine int
}

// Working reports whether the composer shows an in-flight turn.
func (c OmpComposer) Working() bool {
	return c.Found && (c.Busy || c.EscHint || c.Steering > 0 || c.Subagents > 0)
}

// ParseOmpComposer locates and parses the bottom-most omp composer (`box` or
// default 18.22+ `band` shape).
func ParseOmpComposer(output string) OmpComposer {
	lines := strings.Split(stripANSICodes(output), "\n")
	nonBlankSeen := 0
	rowsBelow := 0
	var trailingNonBlank []string
	for i := len(lines) - 1; i >= 0 && nonBlankSeen < ompComposerScanLines; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		nonBlankSeen++
		if bottom := ompComposerBottomRe.FindStringSubmatch(lines[i]); bottom != nil {
			if composer, ok := parseOmpComposerAt(lines, i, bottom[1]); ok {
				composer.RowsBelow = rowsBelow
				return composer
			}
		} else if bandBottom := ompComposerBandBottomRe.FindStringSubmatch(lines[i]); bandBottom != nil {
			if composer, ok := parseOmpBandComposerAt(lines, i, bandBottom[1]); ok {
				effectiveRowsBelow := rowsBelow
				if effectiveRowsBelow == 1 && len(trailingNonBlank) == 1 && ompComposerStandaloneHintRe.MatchString(trailingNonBlank[0]) {
					effectiveRowsBelow = 0
				}
				composer.RowsBelow = effectiveRowsBelow
				return composer
			}
		}
		rowsBelow++
		trailingNonBlank = append(trailingNonBlank, lines[i])
	}
	return OmpComposer{}
}

// parseOmpComposerAt validates a candidate box bottom border at lines[bottomIdx]
// by walking up through bordered rows to a status-line top border.
func parseOmpComposerAt(lines []string, bottomIdx int, bottomText string) (OmpComposer, bool) {
	bottomText = ompComposerBottomHintRe.ReplaceAllString(bottomText, "")
	draftRows := []string{strings.TrimSpace(bottomText)}
	for j := bottomIdx - 1; j >= 0 && bottomIdx-j <= ompComposerMaxRows+1; j-- {
		line := lines[j]
		if top := ompComposerTopRe.FindStringSubmatch(line); top != nil {
			return finishOmpComposer(lines, j, strings.TrimSpace(top[1]), draftRows), true
		}
		row := ompComposerRowRe.FindStringSubmatch(line)
		if row == nil {
			return OmpComposer{}, false
		}
		draftRows = append(draftRows, strings.TrimSpace(row[1]))
	}
	return OmpComposer{}, false
}

// isOmpBandStatus reports whether status text carries structural omp band
// markers beyond a bare "π > ..." prefix (context gauge, bar fill, or multi-
// segment " > " separator chain), preventing ordinary prose from matching.
func isOmpBandStatus(status string) bool {
	if ompContextGaugeRe.MatchString(status) {
		return true
	}
	if strings.Contains(status, "▶") || strings.Contains(status, "───") || strings.Contains(status, "---") {
		return true
	}
	return strings.Count(status, " > ")+strings.Count(status, " ❯ ")+strings.Count(status, " › ") >= 2
}

// parseOmpBandComposerAt validates a candidate omp 18.22+ `composer.shape: band`
// prompt row at lines[bottomIdx] by walking upward to the flush borderless
// status band directly above it (supporting wrapped band headers and multi-line
// unbordered drafts while stopping cleanly at blank/rule/box boundaries).
func parseOmpBandComposerAt(lines []string, bottomIdx int, bottomText string) (OmpComposer, bool) {
	bottomText = ompComposerBottomHintRe.ReplaceAllString(bottomText, "")
	// Track rows above bottomIdx in bottom-up order; wrapped continuations of
	// the status band immediately below the band header are peeled off into the
	// combined StatusLine rather than treated as draft text.
	aboveRows := make([]string, 0, 4)
	for j := bottomIdx - 1; j >= 0 && bottomIdx-j <= ompComposerMaxRows+3; j-- {
		line := lines[j]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || ompRuleRe.MatchString(line) || ompComposerTopRe.MatchString(line) || ompComposerBottomRe.MatchString(line) {
			return OmpComposer{}, false
		}
		if top := ompComposerBandTopRe.FindStringSubmatch(line); top != nil {
			// Restore top-down order of rows sitting between lines[j] and bottomIdx.
			between := make([]string, len(aboveRows))
			for idx := range aboveRows {
				between[idx] = aboveRows[len(aboveRows)-1-idx]
			}
			// Absorb up to 2 wrapped continuation lines of the status band itself.
			statusParts := []string{strings.TrimSpace(top[1])}
			consumed := 0
			for consumed < len(between) && consumed < 2 && ompComposerBandWrapRe.MatchString(between[consumed]) {
				statusParts = append(statusParts, strings.TrimSpace(between[consumed]))
				consumed++
			}
			combinedStatus := strings.Join(statusParts, " ")
			if !isOmpBandStatus(combinedStatus) {
				return OmpComposer{}, false
			}
			// Remaining rows between the status band and bottomIdx are draft rows
			// (stored bottom-up to match finishOmpComposer's convention).
			draftRows := []string{strings.TrimSpace(bottomText)}
			for idx := len(between) - 1; idx >= consumed; idx-- {
				draftRows = append(draftRows, strings.TrimSpace(between[idx]))
			}
			return finishOmpComposer(lines, j, combinedStatus, draftRows), true
		}
		aboveRows = append(aboveRows, line)
	}
	return OmpComposer{}, false
}

// finishOmpComposer builds the OmpComposer summary shared by both `box` and
// `band` layouts once TopLine, StatusLine, and bottom-up draftRows are parsed.
func finishOmpComposer(lines []string, topIdx int, status string, draftRows []string) OmpComposer {
	composer := OmpComposer{
		Found:        true,
		Busy:         ompBusyStatusRe.MatchString(status),
		StatusLine:   status,
		TopLine:      topIdx,
		ActivityLine: -1,
	}
	// Rows were collected bottom-up; restore reading order and drop
	// blank leading/trailing rows so an empty composer reads as "".
	for l, r := 0, len(draftRows)-1; l < r; l, r = l+1, r-1 {
		draftRows[l], draftRows[r] = draftRows[r], draftRows[l]
	}
	composer.Draft = strings.TrimSpace(strings.Join(draftRows, "\n"))
	for k := topIdx - 1; k >= 0 && topIdx-k <= 2; k-- {
		above := lines[k]
		if strings.TrimSpace(above) == "" {
			continue
		}
		if ompEscHintRe.MatchString(above) {
			composer.EscHint = true
			composer.ActivityLine = k
		}
		break
	}
	for k := topIdx - 1; k >= 0 && topIdx-k <= ompSteeringScanLines; k-- {
		if m := ompSteeringHeaderRe.FindStringSubmatch(lines[k]); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				composer.Steering = n
			}
			break
		}
	}
	for k := topIdx - 1; k >= 0 && topIdx-k <= ompSubagentsScanLines; k-- {
		if !ompSubagentsHeaderRe.MatchString(lines[k]) {
			continue
		}
		for r := k + 1; r < topIdx && ompSubagentRowRe.MatchString(lines[r]); r++ {
			composer.Subagents++
		}
		break
	}
	composer.ProviderError = ompProviderErrorAbove(lines, topIdx)
	if composer.Draft != "" && ompPasteTokenRe.MatchString(composer.Draft) {
		for k := topIdx - 1; k >= 0 && topIdx-k <= 2; k-- {
			if ompPastePreviewFooterRe.MatchString(lines[k]) {
				composer.PasteToken = true
				break
			}
		}
	}
	return composer
}

// ompProviderErrorAbove returns the summary line of a provider-error block
// whose closing rule sits directly above the composer top border at
// lines[top], or "" when there is none. Blank rows and omp's "F5 to Retry"
// hint (live swarm capture) may sit between the rule and the composer; any
// other row means the block is history. The block must be complete: closing
// rule, "Dismissed when …" footer, error text, opening rule.
func ompProviderErrorAbove(lines []string, top int) string {
	k := top - 1
	for k >= 0 && top-k <= 4 && (strings.TrimSpace(lines[k]) == "" || ompRetryHintRe.MatchString(lines[k])) {
		k--
	}
	if k < 1 || !ompRuleRe.MatchString(lines[k]) || !ompDismissedRe.MatchString(lines[k-1]) {
		return ""
	}
	summary := ""
	for r := k - 2; r >= 0 && k-2-r < ompProviderErrorMaxRows; r-- {
		if ompRuleRe.MatchString(lines[r]) {
			if summary == "" {
				summary = "provider error"
			}
			return summary
		}
		if text := strings.TrimLeftFunc(lines[r], func(c rune) bool {
			return !unicode.IsLetter(c) && !unicode.IsDigit(c)
		}); strings.TrimSpace(text) != "" {
			summary = strings.TrimSpace(text) // walking upward: the last kept is the first row
		}
	}
	return ""
}

// OmpRetryKey is omp's retry key: pressing F5 at the "F5 to Retry" hint
// re-runs the failed or interrupted turn (verified live, omp v18.2.3).
const OmpRetryKey = "F5"

// OmpProviderErrorRecovery is the recovery guidance for an omp provider error.
const OmpProviderErrorRecovery = "retryable: press " + OmpRetryKey + " (omp's retry key) to re-run the failed turn, " +
	"or send a continue prompt (omp dismisses the error on the next message)"

// OmpProviderError reports the summary of the dismissable provider-error
// block an omp pane shows after a failed turn ("server_error: ERROR"). It
// requires the block to sit directly above a quiet composer: once any
// in-flight signal returns the turn is running again and the pane is not in
// error. Sending any new message (a "continue" prompt) dismisses the block
// and retries, so the state is retryable rather than terminal.
func OmpProviderError(output string) (string, bool) {
	c := ParseOmpComposer(output)
	if !c.Found || c.Working() || c.ProviderError == "" {
		return "", false
	}
	return c.ProviderError, true
}

// OmpActivelyWorking reports whether an omp pane shows an in-flight turn: the
// composer's top border carries the spinner + elapsed timer, the activity
// line above it carries the Esc interrupt hint, steering is pending, or the
// HUD lists running subagents. paneWidth is accepted for
// parity with the other detectors; omp's chrome is anchored to the composer
// box, not to a width-dependent tail window.
func OmpActivelyWorking(output string, _ int) bool {
	return ParseOmpComposer(output).Working()
}

// OmpIdlePromptShowing reports whether an omp pane is waiting for input: its
// composer box is the bottom-most chrome and no in-flight signal is present.
// A draft in the box still counts as idle (the agent is not working); callers
// that care about unsubmitted text inspect the composer draft separately.
func OmpIdlePromptShowing(output string) bool {
	c := ParseOmpComposer(output)
	return c.Found && !c.Working() && c.RowsBelow == 0
}

// OmpContextUsage extracts the context gauge from the composer's status line:
// the used percentage and, when rendered, the context window in tokens.
func OmpContextUsage(output string) (usedPct float64, windowTokens int64, ok bool) {
	c := ParseOmpComposer(output)
	if !c.Found {
		return 0, 0, false
	}
	m := ompContextGaugeRe.FindStringSubmatch(c.StatusLine)
	if m == nil {
		return 0, 0, false
	}
	pct, err := strconv.ParseFloat(m[1], 64)
	if err != nil || pct < 0 || pct > 100 {
		return 0, 0, false
	}
	if m[2] != "" {
		if size, err := strconv.ParseFloat(m[2], 64); err == nil {
			multiplier := 1000.0
			if strings.EqualFold(m[3], "m") {
				multiplier = 1000000.0
			}
			windowTokens = int64(size * multiplier)
		}
	}
	return pct, windowTokens, true
}

// Pi coding agent (pi) structural composer and footer patterns (ntm#361).
// Unlike omp, pi has no vertical box borders or prompt glyph: two full-width
// horizontal rules enclose the draft, anchored directly above pi's two-row
// footer (cwd row + token/context stats row, plus optional extension status).
var (
	piPlainRule         = regexp.MustCompile(`^─{4,}$`)
	piTopScrollRule     = regexp.MustCompile(`^─+ ↑ [1-9][0-9]* more ─+$`)
	piBottomScrollRule  = regexp.MustCompile(`^─+ ↓ [1-9][0-9]* more ─+$`)
	piWorkingRule       = regexp.MustCompile(`^─{2,} [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏](?: .*)? ─+$`)
	piNarrowWorkingRule = regexp.MustCompile(`^─{1,3}[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏]─*$`)
	piContextGauge      = regexp.MustCompile(`^(?:[0-9]+(?:\.[0-9]+)?%|\?)/[0-9]+(?:\.[0-9]+)?[kKMG]?$`)
	piContextGaugeParts = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)%/([0-9]+(?:\.[0-9]+)?)([kKMG])?$`)
	piUsageToken        = regexp.MustCompile(`^(?:[↑↓RW][0-9]+(?:\.[0-9]+)?[kKMG]?|CH[0-9]+(?:\.[0-9]+)?%|\$[0-9]+(?:\.[0-9]+)?)$`)
	piWindowsPath       = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	piVersionBanner     = regexp.MustCompile(`(?i)^(?:▀▀█|pi)\s+v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$`)
	piShellLaunch       = regexp.MustCompile(`^.*[$%❯>#]\s+(?:cd\s+.+\s+&&\s+)?(?:exec\s+)?(?:[^\s]+/)?pi(?:\s|$)`)
	piUserShellPromptRe = regexp.MustCompile(`^(?:[\w@:.~\-/\[\]()]+\s*)?[$%>]\s*$|^(?:[\w@:.~\-/\[\]()]+\s*)?❯\s*$`)

	// Unframed Pi crash/error/rate-limit lines (only matched when Pi's
	// bottom-anchored composer is absent so transcript prose never parks a live pane).
	piRateLimitPatterns = []string{
		"429 too many requests",
		"rate limit exceeded",
		"too many requests",
		"quota exceeded",
	}
	piErrorPatterns = []string{
		"error:",
		"api error",
		"authentication failed",
		"connection refused",
	}
)

const (
	piChromeScanLines = 40
	piComposerMaxRows = 256
)

// PiComposer describes a complete, recognizable pi editor and footer frame.
type PiComposer struct {
	Found           bool
	Working         bool
	Draft           string
	StatsLine       string
	CompletionRows  int
	TopLine         int
	TranscriptStart int
}

// ParsePiComposer parses the bottom-anchored pi editor and footer from output.
func ParsePiComposer(output string) PiComposer {
	lines := strings.Split(strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n"), "\n")
	return ParsePiComposerLines(lines)
}

// PiActivelyWorking reports whether a pi pane shows an in-flight turn: when a
// complete pi composer/footer frame is visible its top-rule spinner (including
// narrow spinners without trailing rule characters) is authoritative; otherwise,
// unless pi has exited back to a shell prompt, fall back to registered plugin
// working patterns (for partial redraws or custom pi.toml overrides).
func PiActivelyWorking(output string, paneWidth int) bool {
	if hasTrailingPiShellExitPrompt(output) {
		return false
	}
	if c := ParsePiComposer(output); c.Found {
		return c.Working
	}
	return PluginActivelyWorking(output, AgentTypePi, paneWidth)
}

// PiIdlePromptShowing reports whether a pi pane is waiting for input: its
// bottom-anchored composer and footer are visible without a working spinner,
// trust dialog, or trailing shell prompt proving pi exited.
func PiIdlePromptShowing(output string) bool {
	if hasTrailingPiShellExitPrompt(output) || TrustDialogVisible(output) {
		return false
	}
	c := ParsePiComposer(output)
	return c.Found && !c.Working
}

// ParsePiComposerLines parses a pi editor and footer over already-split lines
// (which may still carry ANSI SGR codes), preserving indices into lines so
// callers can slice transcript rows directly.
func ParsePiComposerLines(lines []string) PiComposer {
	end := len(lines)
	for end > 0 && strings.TrimSpace(stripANSICodes(lines[end-1])) == "" {
		end--
	}
	footer := -1
	for stats := end - 1; stats >= end-2 && stats >= 1; stats-- {
		if stats < end-1 && isPiUserShellPrompt(lines[end-1]) {
			continue // pi exited to a shell; this is no longer pinned chrome.
		}
		if isPiFooterCwd(lines[stats-1]) && isPiFooterStats(lines[stats]) {
			footer = stats - 1
			break
		}
	}
	if footer < 0 {
		return PiComposer{}
	}
	start := max(0, footer-piChromeScanLines)
	for bottom := footer - 1; bottom >= start; bottom-- {
		width := piRuleWidth(lines[bottom], false)
		if width == 0 {
			continue
		}
		compOK, compRows := piCompletionRows(lines[bottom+1 : footer])
		if !compOK {
			return PiComposer{}
		}
		for top := bottom - 2; top >= max(0, bottom-piComposerMaxRows); top-- {
			if piRuleWidth(lines[top], true) == width {
				topStripped := strings.TrimRight(stripANSICodes(lines[top]), " \t\r")
				draftRows := make([]string, 0, bottom-top-1)
				for _, row := range lines[top+1 : bottom] {
					draftRows = append(draftRows, strings.TrimSpace(stripANSICodes(row)))
				}
				return PiComposer{
					Found:           true,
					Working:         piWorkingRule.MatchString(topStripped) || piNarrowWorkingRule.MatchString(topStripped),
					Draft:           strings.TrimSpace(strings.Join(draftRows, "\n")),
					StatsLine:       strings.TrimSpace(stripANSICodes(lines[footer+1])),
					CompletionRows:  compRows,
					TopLine:         top,
					TranscriptStart: piTranscriptStart(lines[:top]),
				}
			}
			if strings.HasPrefix(stripANSICodes(lines[top]), "─") {
				return PiComposer{}
			}
		}
		return PiComposer{}
	}
	return PiComposer{}
}

func isPiUserShellPrompt(line string) bool {
	trimmed := strings.TrimSpace(stripANSICodes(line))
	return trimmed != "" && (piUserShellPromptRe.MatchString(trimmed) || trailingShellExitPromptRe.MatchString(trimmed))
}

// hasTrailingPiShellExitPrompt reports whether the bottom-most non-empty row of
// output is a shell prompt terminating Pi's bottom-anchored composer/footer.
// Unlike HasTrailingShellExitPrompt (shared with harnesses that themselves draw
// bare "❯"/">" prompts), Pi's live footer never ends with a shell prompt, so
// any prompt matched by isPiUserShellPrompt proves Pi exited back to the shell.
func hasTrailingPiShellExitPrompt(output string) bool {
	lines := strings.Split(strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		return isPiUserShellPrompt(lines[i])
	}
	return false
}

func piRuleWidth(line string, top bool) int {
	line = strings.TrimRight(stripANSICodes(line), " \t\r")
	width := utf8.RuneCountInString(line)
	if width < 4 {
		return 0
	}
	if piPlainRule.MatchString(line) || (!top && piBottomScrollRule.MatchString(line)) ||
		(top && (piTopScrollRule.MatchString(line) || piWorkingRule.MatchString(line) || piNarrowWorkingRule.MatchString(line))) {
		return width
	}
	return 0
}

func isPiFooterCwd(line string) bool {
	line = strings.TrimSpace(stripANSICodes(line))
	return line == "~" || strings.HasPrefix(line, "~/") || strings.HasPrefix(line, "~ (") ||
		strings.HasPrefix(line, "~ • ") || strings.HasPrefix(line, "/") ||
		strings.HasPrefix(line, "\\\\") || piWindowsPath.MatchString(line)
}

func isPiFooterStats(line string) bool {
	fields := strings.Fields(stripANSICodes(line))
	usage := false
	for i, field := range fields {
		if piContextGauge.MatchString(field) {
			return true
		}
		if usage && strings.HasPrefix(field, "(") && strings.HasSuffix(field, "%)") {
			pctText := strings.TrimSuffix(strings.TrimPrefix(field, "("), "%)")
			if _, err := strconv.ParseFloat(pctText, 64); err == nil {
				return true
			}
		}
		if piUsageToken.MatchString(field) {
			usage = true
			continue
		}
		if field == "(sub)" && i > 0 && strings.HasPrefix(fields[i-1], "$") {
			continue
		}
		return i == len(fields)-1 && strings.HasSuffix(field, "...") &&
			(usage || piUsageToken.MatchString(strings.TrimSuffix(field, "...")))
	}
	return false
}

func piCompletionRows(lines []string) (bool, int) {
	selected, nonblank, noMatch := 0, 0, false
	for _, line := range lines {
		line = stripANSICodes(line)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		nonblank++
		switch {
		case strings.HasPrefix(trimmed, "→ "):
			selected++
		case trimmed == "No matching commands":
			noMatch = true
		case !strings.HasPrefix(line, "  "):
			return false, 0
		}
	}
	ok := nonblank == 0 || (selected == 1 && !noMatch) || (nonblank == 1 && noMatch)
	return ok, nonblank
}

func piTranscriptStart(lines []string) int {
	first := 0
	for first < len(lines) && strings.TrimSpace(stripANSICodes(lines[first])) == "" {
		first++
	}
	if first >= len(lines) {
		return 0
	}
	header := first
	if piShellLaunch.MatchString(stripANSICodes(lines[first])) {
		header++
		for header < len(lines) && strings.TrimSpace(stripANSICodes(lines[header])) == "" {
			header++
		}
	}
	if header+1 < len(lines) && piVersionBanner.MatchString(strings.TrimSpace(stripANSICodes(lines[header]))) &&
		strings.Contains(strings.ToLower(stripANSICodes(lines[header+1])), "interrupt") {
		return header
	}
	return 0
}

// PiContextUsage extracts the used context percentage and window token budget
// from a pi pane's bottom-anchored footer stats row (e.g. "12.5%/200k").
// Unknown percentages ("?/200k") return ok=false.
func PiContextUsage(output string) (usedPct float64, windowTokens int64, ok bool) {
	c := ParsePiComposer(output)
	if !c.Found || c.StatsLine == "" {
		return 0, 0, false
	}
	for _, field := range strings.Fields(c.StatsLine) {
		m := piContextGaugeParts.FindStringSubmatch(field)
		if m == nil {
			continue
		}
		pct, err := strconv.ParseFloat(m[1], 64)
		if err != nil || pct < 0 || pct > 100 {
			return 0, 0, false
		}
		if size, err := strconv.ParseFloat(m[2], 64); err == nil && size > 0 {
			multiplier := 1.0
			switch strings.ToLower(m[3]) {
			case "k":
				multiplier = 1000.0
			case "m":
				multiplier = 1000000.0
			case "g":
				multiplier = 1000000000.0
			}
			windowTokens = int64(size * multiplier)
		}
		return pct, windowTokens, true
	}
	return 0, 0, false
}

func hasPiVersionBanner(output string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n"), "\n") {
		if piVersionBanner.MatchString(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

// Ollama (ollama) patterns.
var (
	ollamaRateLimitPatterns = []string{
		"rate limit",
		"too many requests",
		"quota exceeded",
	}

	ollamaWorkingPatterns = []string{
		"```",
		"pulling manifest",
		"verifying sha256 digest",
		"writing manifest",
		"removing any unused layers",
		"generating ",
		"thinking",
	}

	ollamaIdlePatterns = []*regexp.Regexp{
		regexp.MustCompile(`>\s*$`),
		regexp.MustCompile(`ollama>\s*$`),
	}

	ollamaErrorPatterns = []string{
		"error:",
		"failed:",
		"exception:",
	}

	ollamaHeaderPattern = regexp.MustCompile(`(?im)(^ollama>\s*$|\bollama\s+(run|chat|serve|pull)\b|^\s*ollama\s+cli\b)`)
)

// claudeLiveTailLines bounds the live-tail window scanned for Claude
// working/idle classification. Claude Code pins its input box to the BOTTOM of
// the screen and renders the live spinner just above it, so the most-recent
// dynamic state always lives in the last handful of lines. 16 is wide enough to
// span the spinner line, the box border rules, and the status footer while
// staying short of historical scrollback that could carry a stale spinner.
const claudeLiveTailLines = 16

// claudeIdleScanLines bounds how many trailing lines are scanned for an idle
// PROMPT pattern (as opposed to the spinner/footer live tail). It is narrower
// than claudeLiveTailLines so a stale prompt deep in scrollback is not matched,
// and matches the CC window detectIdle and status.maxIdleScanLines already use.
const claudeIdleScanLines = 12

// ClaudeTurnState describes the newest dynamic marker in a Claude Code pane.
//
// Claude Code keeps a persistent "❯ " input box pinned to the BOTTOM of the
// screen at all times, even while busy. The live activity spinner (e.g.
// "✻ Monitoring 17 agents… (ctrl+c to interrupt · 15m 52s · …)") renders just
// ABOVE that box while a turn is in flight; when the turn ends Claude replaces
// the spinner with a completion line ("✻ Cooked for 1m 42s") and/or a
// "new task?" footer. Position relative to the input box therefore tells you
// nothing — only the relative ORDER of the spinner vs. the turn-ended markers
// does.
//
// Semantics: a pane is WORKING iff an active spinner is the MOST-RECENT dynamic
// marker — i.e. no turn-ended marker (completion line or "new task?" hint) or
// terminal error appears AFTER the last spinner line within the live tail.
//
// The classifier is deliberately biased to the SAFE failure: when a spinner is
// present but ordering is ambiguous it returns true (false-WORKING). A
// dispatcher must NEVER inject a second task into a working agent, so the only
// acceptable error is to treat a maybe-idle pane as busy.
type ClaudeTurnState uint8

const (
	ClaudeTurnUnknown ClaudeTurnState = iota
	ClaudeTurnWorking
	ClaudeTurnEnded
	ClaudeTurnError
)

// DetectClaudeTurnState returns the state represented by Claude's newest
// dynamic marker in the live tail. Completion/error markers are evaluated
// after spinner markers on each line so an unexpected overlap fails closed.
//
// The live window is width-adaptive (bd-eeifh): the fixed line budget counts
// physical capture rows, so on narrow panes a wrapped spinner frame can fall
// outside it and a working pane reads idle. paneWidth is the real tmux pane
// width; pass 0 when unknown to keep the calibrated budget.
func DetectClaudeTurnState(output string, paneWidth int) ClaudeTurnState {
	if output == "" {
		return ClaudeTurnUnknown
	}
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, claudeLiveTailLines))
	if strings.TrimSpace(tail) == "" {
		return ClaudeTurnUnknown
	}

	lines := strings.Split(tail, "\n")
	latestState := ClaudeTurnUnknown
	for _, line := range lines {
		if claudeIsActiveSpinnerLine(line) {
			latestState = ClaudeTurnWorking
		}
		if claudeIsTurnEndedLine(line) {
			latestState = ClaudeTurnEnded
		}
		if claudeIsTerminalErrorLine(line) {
			latestState = ClaudeTurnError
		}
	}
	// A current modal replaced the composer. Any turn marker above it belongs
	// to the previous screen, even when the turn was waiting for this choice.
	if latestState != ClaudeTurnUnknown && (ClaudeUsageOverlay(clean, paneWidth) != "" || ClaudeLSPRecommendation(clean, paneWidth) != "") {
		return ClaudeTurnUnknown
	}
	return latestState
}

// ClaudeActivelyWorking reports whether the newest Claude turn marker is a
// live spinner rather than completion or a terminal tool-result error. The
// live window is width-adaptive (bd-eeifh); pass the real tmux pane width,
// or 0 when unknown.
func ClaudeActivelyWorking(output string, paneWidth int) bool {
	return DetectClaudeTurnState(output, paneWidth) == ClaudeTurnWorking
}

// CodexActivelyWorking reports whether Codex's trailing live window contains a
// structural in-flight marker. Codex leaves old spinner lines in scrollback and
// keeps its input chrome visible during work, so the bounded tail is required:
// matching the full capture would make completed turns appear busy forever,
// while treating the persistent chevron as idle would make active panes unsafe
// for dispatch.
//
// The live window is width-adaptive (bd-eeifh). paneWidth is the real tmux
// pane width; pass 0 when unknown to keep the calibrated budget.
func CodexActivelyWorking(output string, paneWidth int) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, util.WidthAdaptiveTailLines(paneWidth, codexLiveTailLines))
	return codexActiveWorkLineRe.MatchString(tail) || codexInterruptHintRe.MatchString(tail)
}

// claudeIsActiveSpinnerLine reports whether a single line is a live Claude
// spinner frame. A completion line ("✻ Cooked for 1m 42s") is explicitly
// excluded so it can never masquerade as active work.
func claudeIsActiveSpinnerLine(line string) bool {
	if claudeIsCompletionLine(line) {
		return false
	}
	if claudeActiveSpinnerLineRe.MatchString(line) {
		return true
	}
	if claudeInFlightHintRe.MatchString(line) {
		return true
	}
	if claudeThinkingSpinnerRe.MatchString(line) {
		return true
	}
	return false
}

// claudeIsTurnEndedLine reports whether a single line is a turn-ended marker
// (completion summary or the post-turn "new task?" hint).
func claudeIsTurnEndedLine(line string) bool {
	return claudeIsCompletionLine(line) || claudeNewTaskFooterRe.MatchString(line)
}

func claudeIsTerminalErrorLine(line string) bool {
	return claudeTerminalErrorLineRe.MatchString(line)
}

// claudeChevronBoxRe matches Claude Code's bottom-pinned input box prompt on
// its own line, whether empty ("❯ ") or holding queued/prefilled text
// ("❯ Continue working on your assigned bead…"). The chevron at line-start
// (after optional indentation) is the load-bearing signal; the existing
// ccIdlePatterns only match an EMPTY chevron, so this broadens idle recognition
// to the finished-turn-with-queued-text case.
var claudeChevronBoxRe = regexp.MustCompile(`(?m)^\s*❯(?:[\s\x{00a0}].*|[\s\x{00a0}]*)$`)

// claudeComposeBoxFooterRe matches the "⏵⏵" mode footer Claude Code renders at
// the very bottom of its compose box (e.g. "⏵⏵ bypass permissions on (shift+tab
// to cycle)" or "⏵⏵ accept edits on"). A freshly-spawned agent shows its init
// prompt prefilled in the input box — or just the "…" ellipsis indicator — with
// NO completion line and NO "new task?" hint yet, so every other turn-ended
// recognizer misses it and the swarm never starts ("Idle Agents: 0"). The
// "⏵⏵" footer proves the Claude TUI is alive at its compose box.
//
// CRITICAL: this footer is drawn DURING work too (it is permanent chrome, like
// the input box). It is therefore only a positive idle signal when combined
// with `!ClaudeActivelyWorking` — which every caller of ClaudeIdlePromptShowing
// already gates on. Used ungated it would false-idle a working pane (this is
// exactly the trap the removed "bypass permissions on" ccIdlePattern fell into).
var claudeComposeBoxFooterRe = regexp.MustCompile(`⏵⏵`)

// ClaudeIdlePromptShowing reports whether a Claude Code pane is displaying an
// idle / finished-turn prompt: the bottom-pinned input box (empty, holding
// queued text, or an "…" ellipsis), a glyph-led completion summary, or the
// post-turn "new task?" footer. It is the idle counterpart to
// ClaudeActivelyWorking and is the single shared recognizer used by every
// Claude state-detection path (parser, status, robot) so they agree.
//
// IMPORTANT: callers must gate on `!ClaudeActivelyWorking(output)` first — this
// recognizer intentionally matches the input box even while a turn is in flight
// (the box is always drawn). Used alone it would false-idle a working pane.
func ClaudeIdlePromptShowing(output string) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	if strings.TrimSpace(clean) == "" || HasTrailingShellExitPrompt(clean) || TrustDialogVisible(clean) ||
		ClaudeUsageOverlay(clean, 0) != "" || ClaudeLSPRecommendation(clean, 0) != "" {
		return false
	}
	// Bound the prompt scan to the same trailing window detectIdle uses for
	// Claude (claudeIdleScanLines) so a stale prompt deep in scrollback is not
	// matched, then check the finished-turn footer over the slightly wider live
	// tail. Empty/whitespace output is NOT a positive idle signal here: callers
	// that want "empty ⇒ idle" (parser.detectIdle) handle that explicitly.
	tail := util.GetLastNLines(clean, claudeIdleScanLines)
	if strings.TrimSpace(tail) == "" {
		return false
	}
	// Scan each trailing line for an idle prompt pattern. Joining the tail and
	// matching `>\s*$` against the whole block would miss a prompt that is not
	// the very last line (e.g. "claude>\nfollowup"), so we match per line — the
	// same line-oriented semantics the legacy prompt scan used.
	lastIdleIdx := -1
	lastBlockingErrIdx := -1
	for i, line := range strings.Split(tail, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if matchAnyRegex(line, ccIdlePatterns) {
			lastIdleIdx = i
		}
		if matchAny(line, ccRateLimitPatterns) || claudeIsTerminalErrorLine(line) {
			lastBlockingErrIdx = i
		}
	}
	if lastIdleIdx >= 0 {
		return lastIdleIdx > lastBlockingErrIdx
	}
	return claudeFinishedTurnIdle(clean)
}

// claudeFinishedTurnIdle reports whether the live tail shows a finished-turn
// idle state: the bottom input box (empty, or holding queued text / an "…"
// ellipsis) and/or the post-turn "new task?" footer. Callers must already
// have ruled out ClaudeActivelyWorking; this only broadens idle recognition
// beyond the empty-chevron-only ccIdlePatterns and never overrides a working
// verdict.
func claudeFinishedTurnIdle(output string) bool {
	clean := trimTrailingBlankLines(stripANSICodes(output))
	tail := util.GetLastNLines(clean, claudeLiveTailLines)
	if strings.TrimSpace(tail) == "" {
		return false
	}
	if claudeNewTaskFooterRe.MatchString(tail) {
		return true
	}
	if claudeCompletionLineRe.MatchString(tail) {
		return true
	}
	if claudeChevronBoxRe.MatchString(tail) {
		return true
	}
	// The "⏵⏵" compose-box footer means the Claude TUI is alive at its input
	// box. Combined with the caller's required `!ClaudeActivelyWorking` gate,
	// "box alive + no active work = idle" — this is what lets a fresh-spawn
	// capture (init prompt prefilled or just an "…" ellipsis, no spinner) start
	// the swarm. It is NOT gated here because ClaudeIdlePromptShowing's contract
	// already requires callers to have ruled out active work.
	if claudeComposeBoxFooterRe.MatchString(tail) {
		return true
	}
	return false
}

// claudeIsCompletionLine reports whether a single line is Claude's glyph-led
// turn-ended completion summary ("✻ Cooked for 16m 20s"). It rejects active
// spinner lines (which carry a "…(" progress decoration) and "thought for"
// prose annotations.
func claudeIsCompletionLine(line string) bool {
	if strings.Contains(line, "…") || strings.Contains(line, "(") {
		return false
	}
	return claudeCompletionLineRe.MatchString(line)
}

// matchAny returns true if text contains any of the patterns (case-insensitive).
func matchAny(text string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	textLower := strings.ToLower(text)
	for _, p := range patterns {
		// Optimization: patterns are already lowercase in ntm.
		if strings.Contains(textLower, p) {
			return true
		}
	}
	return false
}

// matchAnyRegex returns true if text matches any of the regex patterns.
func matchAnyRegex(text string, patterns []*regexp.Regexp) bool {
	for _, p := range patterns {
		if p.MatchString(text) {
			return true
		}
	}
	return false
}

// collectMatches returns all patterns that matched in the text.
func collectMatches(text string, patterns []string) []string {
	var matches []string
	if len(patterns) == 0 {
		return matches
	}
	textLower := strings.ToLower(text)
	for _, p := range patterns {
		// Optimization: patterns are already lowercase in ntm.
		if strings.Contains(textLower, p) {
			matches = append(matches, p)
		}
	}
	return matches
}

// extractFloat extracts the last float value from a regex match group.
// Returns nil if no match or parse error.
func extractFloat(pattern *regexp.Regexp, text string) *float64 {
	matches := pattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	match := matches[len(matches)-1]
	if len(match) < 2 {
		return nil
	}
	// Handle comma-separated numbers (e.g., "219,582")
	cleaned := strings.ReplaceAll(match[1], ",", "")
	val, err := strconv.ParseFloat(cleaned, 64)
	if err == nil {
		return &val
	}
	return nil
}

// extractInt extracts the last integer value from a regex match group.
// Returns nil if no match or parse error.
func extractInt(pattern *regexp.Regexp, text string) *int64 {
	matches := pattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	match := matches[len(matches)-1]
	if len(match) < 2 {
		return nil
	}
	// Handle comma-separated numbers
	cleaned := strings.ReplaceAll(match[1], ",", "")
	val, err := strconv.ParseInt(cleaned, 10, 64)
	if err == nil {
		return &val
	}
	return nil
}

// ansiPattern matches ANSI escape sequences.
// Matches CSI sequences (with private mode ?) and OSC sequences (title setting etc)
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\a\x1b]*(\a|\x1b\\)`)

// stripANSICodes removes ANSI escape sequences and other problematic control characters.
// This ensures pattern matching works correctly on terminal output.
func stripANSICodes(text string) string {
	// First, remove common ANSI escape sequences
	clean := ansiPattern.ReplaceAllString(text, "")

	// Second, handle carriage returns by keeping only the text after the last CR in each line.
	// This simulates the terminal's behavior of overwriting lines.
	if !strings.Contains(clean, "\r") {
		return clean
	}

	var sb strings.Builder
	sb.Grow(len(clean))

	start := 0
	for {
		newlineIdx := strings.Index(clean[start:], "\n")
		var line string
		if newlineIdx == -1 {
			line = clean[start:]
		} else {
			// CRLF ends a row. Only a CR inside the row overwrites it.
			line = strings.TrimSuffix(clean[start:start+newlineIdx], "\r")
		}

		if lastCR := strings.LastIndex(line, "\r"); lastCR != -1 {
			sb.WriteString(line[lastCR+1:])
		} else {
			sb.WriteString(line)
		}

		if newlineIdx == -1 {
			break
		}
		sb.WriteByte('\n')
		start += newlineIdx + 1
	}

	return sb.String()
}

var trailingShellExitPromptRe = regexp.MustCompile(`^(?:[\w.\-]+@[\w.\-]+:[^\s$%#]*\s*[$%#]|(?:bash|zsh|sh)(?:-[\d.]+)?[$%#]|\$)\s*$`)

// trimTrailingBlankLines removes trailing whitespace-only rows from a viewport
// capture while preserving all characters on the bottom-most non-empty row.
// Full-viewport captures on tall panes can have dozens of unused blank rows
// below an inline TUI's composer; trimming them keeps bounded live-tail scans
// anchored to the active TUI frame.
func trimTrailingBlankLines(text string) string {
	for len(text) > 0 {
		idx := strings.LastIndexByte(text, '\n')
		if idx < 0 {
			if strings.TrimSpace(text) == "" {
				return ""
			}
			return text
		}
		if strings.TrimSpace(text[idx+1:]) != "" {
			return text
		}
		text = text[:idx]
	}
	return ""
}

// HasTrailingShellExitPrompt reports whether the bottom-most non-empty row of
// output is a bare shell prompt ("$", "bash-5.2$", "user@host:~/proj$"). In an
// agent pane, a shell prompt below TUI chrome means the agent exited back to
// the parent shell; any composer rendered above it is historical scrollback.
func HasTrailingShellExitPrompt(output string) bool {
	lines := strings.Split(strings.ReplaceAll(stripANSICodes(output), "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		return trailingShellExitPromptRe.MatchString(trimmed)
	}
	return false
}

// PatternSet groups all patterns for a specific agent type.
// This makes it easier to pass around and test pattern collections.
type PatternSet struct {
	RateLimitPatterns []string
	WorkingPatterns   []string
	IdlePatterns      []*regexp.Regexp
	ErrorPatterns     []string
	ContextWarnings   []string       // Only used by Claude Code
	ContextPattern    *regexp.Regexp // Explicit context extraction (Codex)
	TokenPattern      *regexp.Regexp // Token usage extraction
	MemoryPattern     *regexp.Regexp // Memory usage (Gemini)
	HeaderPattern     *regexp.Regexp
}
