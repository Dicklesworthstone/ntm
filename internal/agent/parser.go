package agent

import (
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/util"
)

// parserImpl implements the Parser interface.
type parserImpl struct {
	config ParserConfig
}

// NewParser creates a parser with default configuration.
func NewParser() Parser {
	return &parserImpl{config: DefaultParserConfig()}
}

// Parse analyzes terminal output and returns structured agent state.
// It performs the following steps:
// 1. Detect agent type from output patterns
// 2. Extract quantitative metrics (context %, tokens, memory)
// 3. Detect qualitative state flags (working, idle, rate limited, error)
// 4. Calculate confidence score
// 5. Keep raw sample for debugging
func (p *parserImpl) Parse(output string) (*AgentState, error) {
	return p.ParseWithHint(output, AgentTypeUnknown)
}

// ParseWithHint analyzes terminal output with a known agent type hint.
func (p *parserImpl) ParseWithHint(output string, hint AgentType) (*AgentState, error) {
	// Strip ANSI codes for cleaner pattern matching
	cleanOutput := stripANSICodes(output)

	state := &AgentState{
		ParsedAt: time.Now().UTC(),
	}

	// Step 1: Detect agent type
	if canonicalHint := hint.Canonical(); canonicalHint.IsValid() {
		state.Type = canonicalHint
	} else if IsPluginType(canonicalHint) {
		// A registered agent plugin is a real type: keep it so its declared
		// readiness patterns drive classification (ntm#260).
		state.Type = pluginKey(string(canonicalHint))
	} else {
		state.Type = p.DetectAgentType(cleanOutput)
	}

	// Step 2: Extract metrics based on agent type
	p.extractMetrics(cleanOutput, state)

	// Step 3: Detect state flags
	p.detectStateFlags(cleanOutput, state)

	// Step 4: Calculate confidence
	state.Confidence = p.calculateConfidence(state)

	// Step 5: Keep sample for debugging (last N chars)
	state.RawSample = util.SafeSliceFromEnd(cleanOutput, p.config.SampleLength)

	return state, nil
}

// DetectAgentType identifies which agent type produced the output.
// It checks for agent-specific signatures in priority order.
func (p *parserImpl) DetectAgentType(output string) AgentType {
	// Check for explicit headers/signatures in priority order
	// Priority: Claude > Codex > Gemini (based on specificity of patterns)

	if ccHeaderPattern.MatchString(output) {
		return AgentTypeClaudeCode
	}

	// Codex has unique context percentage display
	if codContextPattern.MatchString(output) {
		return AgentTypeCodex
	}
	if codHeaderPattern.MatchString(output) {
		return AgentTypeCodex
	}

	// Grok Build has a distinctive banner/status-line signature ("Grok Build
	// 1.0.5" / "Grok 4.6 (high)").
	if grokHeaderPattern.MatchString(output) {
		return AgentTypeGrok
	}

	// Oh My Pi (omp): the welcome banner's top edge ("╭─── omp v18.2.3") on a
	// fresh screen, otherwise its structurally unique status-line composer box.
	if ompHeaderPattern.MatchString(output) || ParseOmpComposer(output).Found {
		return AgentTypeOmp
	}

	// Pi coding agent (pi): welcome banner ("pi v0.67.6" / "▀▀█ v...") or its
	// bottom-anchored horizontal-rule composer and cwd/stats footer.
	if hasPiVersionBanner(output) || ParsePiComposer(output).Found {
		return AgentTypePi
	}

	// OpenCode (oc): structural heavy-bar composer or explicit version banner.
	if _, found := ParseOpencodeComposer(output); found || ocHeaderPattern.MatchString(output) {
		return AgentTypeOpencode
	}

	// Antigravity patterns (checked before Gemini so an agy pane is not
	// misclassified as the legacy Gemini CLI; the two share other signatures).
	if agyHeaderPattern.MatchString(output) {
		return AgentTypeAntigravity
	}

	// Gemini patterns
	if gmiHeaderPattern.MatchString(output) {
		return AgentTypeGemini
	}
	if gmiYoloPattern.MatchString(output) {
		return AgentTypeGemini
	}

	// New Agents: Cursor, Windsurf, Aider
	if cursorHeaderPattern.MatchString(output) {
		return AgentTypeCursor
	}
	if windsurfHeaderPattern.MatchString(output) {
		return AgentTypeWindsurf
	}
	if aiderHeaderPattern.MatchString(output) {
		return AgentTypeAider
	}
	if ollamaHeaderPattern.MatchString(output) {
		return AgentTypeOllama
	}

	// Fallback: use pattern frequency analysis
	return p.detectByPatternFrequency(output)
}

// detectByPatternFrequency analyzes pattern matches to guess agent type.
// Used when no explicit header is found.
func (p *parserImpl) detectByPatternFrequency(output string) AgentType {
	scores := make(map[AgentType]int)

	// Check working patterns (they're the most frequent indicators)
	// We count the number of matching patterns for better granularity
	scores[AgentTypeClaudeCode] = p.countMatches(output, ccWorkingPatterns)
	scores[AgentTypeCodex] = p.countMatches(output, codWorkingPatterns)
	scores[AgentTypeGemini] = p.countMatches(output, gmiWorkingPatterns)
	if GrokActivelyWorking(output, 0) {
		scores[AgentTypeGrok]++
	}
	scores[AgentTypeOpencode] = p.countMatches(output, ocWorkingPatterns)
	if OpencodeActivelyWorking(output, 0) {
		scores[AgentTypeOpencode]++
	}
	scores[AgentTypeOmp] = p.countMatches(output, ompWorkingPatterns)
	if OmpActivelyWorking(output, 0) {
		scores[AgentTypeOmp]++
	}
	if ParsePiComposer(output).Working {
		scores[AgentTypePi]++
	}
	if AntigravityActivelyWorking(output, 0) {
		scores[AgentTypeAntigravity]++
	}
	scores[AgentTypeCursor] = p.countMatches(output, cursorWorkingPatterns)
	scores[AgentTypeWindsurf] = p.countMatches(output, windsurfWorkingPatterns)
	scores[AgentTypeAider] = p.countMatches(output, aiderWorkingPatterns)
	scores[AgentTypeOllama] = p.countMatches(output, ollamaWorkingPatterns)

	// Find highest scoring type with deterministic tie-breaking across all 12 built-in harnesses.
	// Preserve historical Claude > Codex > Gemini precedence so generic prose never reclassifies Gemini.
	priority := []AgentType{
		AgentTypeClaudeCode,
		AgentTypeCodex,
		AgentTypeGemini,
		AgentTypeOmp,
		AgentTypePi,
		AgentTypeOpencode,
		AgentTypeGrok,
		AgentTypeAntigravity,
		AgentTypeCursor,
		AgentTypeWindsurf,
		AgentTypeAider,
		AgentTypeOllama,
	}

	maxType := AgentTypeUnknown
	var maxScore int

	for _, t := range priority {
		score := scores[t]
		if score > maxScore {
			maxScore = score
			maxType = t
		}
	}

	return maxType
}

// countMatches returns the total number of pattern occurrences in the text.
func (p *parserImpl) countMatches(text string, patterns []string) int {
	count := 0
	textLower := strings.ToLower(text)
	for _, p := range patterns {
		// We count unique patterns found rather than all occurrences to avoid
		// being biased by repetitive output (like log lines).
		if strings.Contains(textLower, strings.ToLower(p)) {
			count++
		}
	}
	return count
}

// extractMetrics pulls quantitative data from output based on agent type.
func (p *parserImpl) extractMetrics(output string, state *AgentState) {
	switch state.Type {
	case AgentTypeCodex:
		// Codex gives explicit context percentage - most valuable!
		// Example: "47% context left · ? for shortcuts"
		if pct := extractFloat(codContextPattern, output); pct != nil {
			state.ContextRemaining = pct
			if *pct < p.config.ContextLowThreshold {
				state.IsContextLow = true
			}
		}

		// Also extract token count if present
		// Example: "Token usage: total=219,582 input=206,150"
		if tokens := extractInt(codTokenPattern, output); tokens != nil {
			state.TokensUsed = tokens
		}

	case AgentTypeGemini, AgentTypeAntigravity:
		// Gemini (and its successor Antigravity) show memory usage
		// Example: "gemini-3-pro-preview /model | 396.8 MB"
		if mb := extractFloat(gmiMemoryPattern, output); mb != nil {
			state.MemoryMB = mb
		}
		// Current Gemini labels context usage explicitly in its footer.
		// Convert used to remaining for routing and low-context decisions;
		// provider quota percentages must never trigger context rotation.
		if state.Type == AgentTypeGemini {
			if used, ok := GeminiContextUsage(output); ok {
				remaining := 100 - used
				state.ContextRemaining = &remaining
				state.IsContextLow = remaining < p.config.ContextLowThreshold
			}
		}

	case AgentTypeClaudeCode:
		// Claude doesn't give explicit metrics
		// We rely on warning messages instead
		if matchAny(output, ccContextWarnings) {
			state.IsContextLow = true
		}

	case AgentTypeOmp:
		// omp embeds a context gauge in the composer's status line
		// ("────6%────…262K───╮" / "6.0%/262K"): the percentage is context
		// USED, so remaining is its complement.
		if usedPct, _, ok := OmpContextUsage(output); ok {
			remaining := 100 - usedPct
			state.ContextRemaining = &remaining
			if remaining < p.config.ContextLowThreshold {
				state.IsContextLow = true
			}
		}

	case AgentTypePi:
		// pi renders a "<pct>%/<window>" context gauge in its bottom footer
		// stats row: the percentage is context USED, so remaining is 100-used.
		if usedPct, _, ok := PiContextUsage(output); ok {
			remaining := 100 - usedPct
			state.ContextRemaining = &remaining
			if remaining < p.config.ContextLowThreshold {
				state.IsContextLow = true
			}
		}

	case AgentTypeOpencode:
		// OpenCode renders a live session sidebar ("Context" / "<N> tokens" /
		// "<P>% used") in wide panes once a session is active.
		if usedPct, tokensUsed, ok := OpencodeContextUsage(output); ok {
			remaining := 100 - usedPct
			state.ContextRemaining = &remaining
			state.TokensUsed = &tokensUsed
			if remaining < p.config.ContextLowThreshold {
				state.IsContextLow = true
			}
		}

	case AgentTypeGrok, AgentTypeCursor, AgentTypeWindsurf, AgentTypeAider, AgentTypeOllama:
		// No specific metrics yet for these agents
	}
}

// detectStateFlags sets qualitative state flags based on output patterns.
func (p *parserImpl) detectStateFlags(output string, state *AgentState) {
	if (state.Type == AgentTypeClaudeCode && (ClaudeUsageOverlay(output, 0) != "" || ClaudeLSPRecommendation(output, 0) != "")) ||
		(state.Type == AgentTypeAntigravity && AntigravityFeedbackSurvey(output, 0) != "") {
		// The current modal owns input. Transcript above it can contain work verbs,
		// old prompts, and limit messages from a previous turn.
		return
	}
	state.BackgroundJobCount = BackgroundJobCount(output, state.Type, 0)
	// Rate limit detection (highest priority - agent is blocked)
	state.IsRateLimited = p.detectRateLimit(output, state.Type)
	if state.IsRateLimited {
		state.LimitIndicators = p.collectLimitIndicators(output, state.Type)
		// If rate limited, we are effectively blocked, so clear other flags
		state.IsWorking = false
		state.IsIdle = false
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// A completed foreground turn can leave jobs running while the input
	// box is visible. Protect that work from a new assignment.
	if state.BackgroundJobCount > 0 {
		state.IsWorking = true
		state.WorkIndicators = []string{"background_jobs"}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Idle detection
	// We check this BEFORE trusting IsWorking, because IsWorking patterns
	// (like "testing", "running") might still be present in the scrollback
	// even after the agent has finished and printed a prompt.
	state.IsIdle = p.detectIdle(output, state.Type)

	// Working detection
	// We always run this to collect indicators for debugging/confidence
	rawIsWorking := p.detectWorking(output, state.Type)
	if rawIsWorking {
		state.WorkIndicators = p.collectWorkIndicators(output, state.Type)
	}

	// For Claude Code the live-tail spinner is the AUTHORITATIVE working signal
	// and must win over everything else. Claude pins its "❯ " input box to the
	// bottom of the screen even while busy, so the live spinner (just above the
	// box) is the only reliable in-flight marker. ClaudeActivelyWorking inspects
	// the spinner-vs-turn-ended ordering in the live tail and is biased to
	// false-WORKING, so trusting it can never mislabel a busy agent as idle.
	if state.Type == AgentTypeClaudeCode {
		if ClaudeActivelyWorking(output, 0) {
			// Definitively working: a live spinner is the most-recent dynamic
			// marker. Idle is impossible here regardless of the box being drawn.
			state.IsWorking = true
			state.IsIdle = false
			if len(state.WorkIndicators) == 0 {
				state.WorkIndicators = []string{"claude_live_spinner"}
			}
			state.IsInError = p.detectError(output, state.Type)
			return
		}
		// No live spinner. A finished-turn idle prompt (detectIdle, already
		// gated on !ClaudeActivelyWorking) wins over loose scrollback keyword
		// matches that linger after a turn ends. Otherwise fall back to the
		// substring working heuristics so mid-stream content (code blocks, file
		// operations) with no spinner frame in the capture still reads as work.
		if state.IsIdle {
			state.IsWorking = false
		} else {
			state.IsWorking = rawIsWorking
		}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Grok Build gets the same live-tail treatment as Claude Code: its
	// bordered composer ("│ ❯ …") is permanent chrome drawn even while a turn
	// is in flight, so the braille-spinner activity line / "Esc:cancel" footer
	// hint is the authoritative working signal and must win over the
	// idle-looking composer (GH#251 phase 2, verified against grok 1.0.5).
	if state.Type == AgentTypeGrok {
		if GrokActivelyWorking(output, 0) {
			state.IsWorking = true
			state.IsIdle = false
			if len(state.WorkIndicators) == 0 {
				state.WorkIndicators = []string{"grok_live_spinner"}
			}
			state.IsInError = p.detectError(output, state.Type)
			return
		}
		if state.IsIdle {
			state.IsWorking = false
		} else {
			state.IsWorking = rawIsWorking
		}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Oh My Pi draws its bordered composer box at all times, so the in-flight
	// spinner/elapsed timer in the box's top border and the Esc-hint activity
	// line above it are the authoritative working signals and must win over
	// the idle-looking box (verified against live omp v18.2.3 captures).
	if state.Type == AgentTypeOmp {
		if OmpActivelyWorking(output, 0) {
			state.IsWorking = true
			state.IsIdle = false
			if len(state.WorkIndicators) == 0 {
				state.WorkIndicators = []string{"omp_live_spinner"}
			}
			state.IsInError = p.detectError(output, state.Type)
			return
		}
		if _, failed := OmpProviderError(output); failed {
			// A failed turn is not a completed one: the composer accepts input,
			// but the pane is waiting for a retry ("continue"), not new work.
			state.IsIdle = false
			state.IsWorking = false
			state.IsInError = true
			return
		}
		if state.IsIdle {
			state.IsWorking = false
		} else {
			state.IsWorking = rawIsWorking
		}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Pi coding agent keeps its horizontal-rule composer visible at all times;
	// the live braille spinner embedded in the top rule (or declared plugin
	// working pattern for alternate Pi versions/overrides) is authoritative and
	// must beat idle chrome.
	if state.Type == AgentTypePi {
		if rawIsWorking {
			state.IsWorking = true
			state.IsIdle = false
			if len(state.WorkIndicators) == 0 {
				state.WorkIndicators = []string{"pi_live_spinner"}
			}
			state.IsInError = p.detectError(output, state.Type)
			return
		}
		if state.IsIdle {
			state.IsWorking = false
		} else {
			state.IsWorking = rawIsWorking
		}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Antigravity keeps its composer/footer visible during work. The live
	// "esc to cancel" hint is authoritative and must beat the prompt chrome.
	if state.Type == AgentTypeAntigravity {
		if AntigravityActivelyWorking(output, 0) {
			state.IsWorking = true
			state.IsIdle = false
			if len(state.WorkIndicators) == 0 {
				state.WorkIndicators = []string{"antigravity_live_cancel"}
			}
			state.IsInError = p.detectError(output, state.Type)
			return
		}
		if state.IsIdle {
			state.IsWorking = false
		} else {
			state.IsWorking = rawIsWorking
		}
		state.IsInError = p.detectError(output, state.Type)
		return
	}

	// Conflict resolution: Prompt beats substring heuristics
	// If we see a definitive prompt at the end (IsIdle), we are not working,
	// regardless of what keywords appear in the scrollback.
	if state.IsIdle {
		state.IsWorking = false
	} else {
		state.IsWorking = rawIsWorking
	}

	// Error detection
	state.IsInError = p.detectError(output, state.Type)
}

// detectRateLimit checks if the agent hit an API usage limit.
// We scan recent output (last 50 lines) to avoid stale errors triggering state.
func piLiveChromePresent(output string, agentType AgentType) bool {
	trimmed := trimTrailingBlankLines(output)
	if hasTrailingPiShellExitPrompt(trimmed) || TrustDialogVisible(trimmed) {
		return false
	}
	if ParsePiComposer(output).Found {
		return true
	}
	if pp, ok := LookupPluginPatterns(agentType); ok && pp.Declared() {
		if PluginActivelyWorking(output, agentType, 0) {
			return true
		}
		lastLines := util.GetLastNLines(trimmed, 5)
		if idle, declared := PluginIdlePromptShowing(lastLines, agentType); declared && idle {
			return true
		}
	}
	return false
}

// providerServingRateLimit decides a Claude or Codex rate limit from the
// current frame when that frame shows the provider still serving the pane
// (#398): a live turn, or a finished turn waiting on its own background job.
// Diffs, test output and prose above such a frame routinely quote "rate
// limit" text, so only an explicit provider banner row in the live window
// counts. A live Claude turn speaks for itself, as the shared live-banner
// detector assumes. Codex can print a usage-limit banner directly above a
// "Working" row it has not cleared yet, so that banner stays blocking. decided
// is false for every other frame, which keeps the broader idle-screen patterns.
func providerServingRateLimit(output string, agentType AgentType) (limited, decided bool) {
	var serving bool
	var liveLines int
	switch agentType {
	case AgentTypeClaudeCode:
		if ClaudeActivelyWorking(output, 0) {
			return false, true
		}
		liveLines = claudeLiveTailLines
	case AgentTypeCodex:
		serving = CodexActivelyWorking(output, 0)
		liveLines = codexLiveTailLines
	default:
		return false, false
	}
	if !serving && BackgroundJobCount(output, agentType, 0) == 0 {
		return false, false
	}
	live := util.GetLastNLines(trimTrailingBlankLines(stripANSICodes(output)), liveLines)
	return HasExplicitRateLimitBanner(live), true
}

func (p *parserImpl) detectRateLimit(output string, agentType AgentType) bool {
	recentOutput := util.GetLastNLines(trimTrailingBlankLines(output), 50)
	if limited, decided := providerServingRateLimit(output, agentType); decided {
		return limited
	}

	switch agentType {
	case AgentTypeClaudeCode:
		return matchAny(recentOutput, ccRateLimitPatterns)
	case AgentTypeCodex:
		return matchAny(recentOutput, codRateLimitPatterns)
	case AgentTypeGemini:
		return len(geminiRateLimitIndicators(output)) > 0
	case AgentTypeAntigravity:
		return len(p.collectLimitIndicators(output, agentType)) > 0
	case AgentTypeCursor:
		return matchAny(recentOutput, cursorRateLimitPatterns)
	case AgentTypeWindsurf:
		return matchAny(recentOutput, windsurfRateLimitPatterns)
	case AgentTypeAider:
		return matchAny(recentOutput, aiderRateLimitPatterns)
	case AgentTypeOllama:
		return matchAny(recentOutput, ollamaRateLimitPatterns)
	case AgentTypeOpencode:
		return matchAny(recentOutput, ocRateLimitPatterns)
	case AgentTypeGrok:
		return matchAny(recentOutput, grokRateLimitPatterns)
	case AgentTypeOmp:
		// No omp rate-limit frame has been captured; transcript mentions of
		// rate limits must not park the pane (see the omp pattern notes).
		return false
	case AgentTypePi:
		// Never park a Pi pane whose composer is live on screen just because
		// transcript prose mentions rate limits. When the composer is absent
		// (e.g. Pi exited or failed with an API 429), match explicit limit lines.
		if piLiveChromePresent(output, agentType) {
			return false
		}
		return matchAny(recentOutput, piRateLimitPatterns)
	default:
		// Check all patterns for unknown type
		return matchAny(recentOutput, ccRateLimitPatterns) ||
			matchAny(recentOutput, codRateLimitPatterns) ||
			matchAny(recentOutput, gmiRateLimitPatterns) ||
			matchAny(recentOutput, grokRateLimitPatterns) ||
			matchAny(recentOutput, ocRateLimitPatterns) ||
			matchAny(recentOutput, piRateLimitPatterns) ||
			matchAny(recentOutput, cursorRateLimitPatterns) ||
			matchAny(recentOutput, windsurfRateLimitPatterns) ||
			matchAny(recentOutput, aiderRateLimitPatterns) ||
			matchAny(recentOutput, ollamaRateLimitPatterns)
	}
}

// detectWorking checks if the agent is actively producing output.
// This focuses on recent output (last 20 lines) for accuracy.
func (p *parserImpl) detectWorking(output string, agentType AgentType) bool {
	if agentType != AgentTypeUnknown && agentType != AgentTypeUser && HasTrailingShellExitPrompt(output) {
		return false
	}
	// Check recent output - recent activity is more relevant
	recentOutput := util.GetLastNLines(trimTrailingBlankLines(output), 20)

	switch agentType {
	case AgentTypeClaudeCode:
		return matchAny(recentOutput, ccWorkingPatterns)
	case AgentTypeCodex:
		return CodexActivelyWorking(output, 0) || matchAny(recentOutput, codWorkingPatterns)
	case AgentTypeGemini:
		return DetectGeminiTurn(output) == GeminiTurnWorking || matchAny(recentOutput, gmiWorkingPatterns)
	case AgentTypeAntigravity:
		return AntigravityActivelyWorking(output, 0) || matchAny(recentOutput, gmiWorkingPatterns)
	case AgentTypeCursor:
		return matchAny(recentOutput, cursorWorkingPatterns)
	case AgentTypeWindsurf:
		return matchAny(recentOutput, windsurfWorkingPatterns)
	case AgentTypeAider:
		return matchAny(recentOutput, aiderWorkingPatterns)
	case AgentTypeOllama:
		return matchAny(recentOutput, ollamaWorkingPatterns)
	case AgentTypeGrok:
		return GrokActivelyWorking(output, 0) || matchAny(recentOutput, grokWorkingPatterns)
	case AgentTypeOpencode:
		return OpencodeActivelyWorking(output, 0) || matchAny(recentOutput, ocWorkingPatterns)
	case AgentTypeOmp:
		// The composer-anchored in-flight signals are authoritative; loose
		// transcript keywords would keep a finished omp pane "working".
		return OmpActivelyWorking(output, 0)
	case AgentTypePi:
		if hasTrailingPiShellExitPrompt(output) {
			return false
		}
		// Pi's top-rule braille spinner is authoritative; fall back to declared
		// plugin working patterns for alternate Pi versions or user overrides.
		if c := ParsePiComposer(output); c.Found {
			return c.Working
		}
		if pp, ok := LookupPluginPatterns(agentType); ok && len(pp.Working) > 0 {
			return PluginActivelyWorking(output, agentType, 0)
		}
		return false
	default:
		// A registered plugin with declared Working patterns is authoritative
		// for its own type; the generic union below is for truly unknown types.
		if pp, ok := LookupPluginPatterns(agentType); ok && len(pp.Working) > 0 {
			return PluginActivelyWorking(output, agentType, 0)
		}
		// Check all patterns for unknown type
		return matchAny(recentOutput, ccWorkingPatterns) ||
			matchAny(recentOutput, codWorkingPatterns) ||
			matchAny(recentOutput, gmiWorkingPatterns) ||
			matchAny(recentOutput, grokWorkingPatterns) ||
			matchAny(recentOutput, ocWorkingPatterns) ||
			matchAny(recentOutput, ompWorkingPatterns) ||
			GrokActivelyWorking(output, 0) ||
			OpencodeActivelyWorking(output, 0) ||
			OmpActivelyWorking(output, 0) ||
			AntigravityActivelyWorking(output, 0) ||
			ParsePiComposer(output).Working ||
			matchAny(recentOutput, cursorWorkingPatterns) ||
			matchAny(recentOutput, windsurfWorkingPatterns) ||
			matchAny(recentOutput, aiderWorkingPatterns) ||
			matchAny(recentOutput, ollamaWorkingPatterns)
	}
}

// detectIdle checks if the agent is waiting for user input.
// This examines the last few lines for prompt patterns.
func (p *parserImpl) detectIdle(output string, agentType AgentType) bool {
	trimmedOutput := trimTrailingBlankLines(output)
	// Check last lines for prompt indicators.
	// Claude Code's TUI has a status bar (project path, bypass status, context %) that can be 5-8 lines below the prompt. Use a larger window for CC.
	lineCount := 5
	if agentType == AgentTypeClaudeCode {
		lineCount = 12
	}
	lastLines := util.GetLastNLines(trimmedOutput, lineCount)

	switch agentType {
	case AgentTypeClaudeCode:
		// Handle empty output with known agent type as idle
		if strings.TrimSpace(trimmedOutput) == "" {
			return true
		}
		if HasTrailingShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
			return false
		}
		// A genuinely WORKING pane is NEVER idle. Claude pins its "❯ " input
		// box to the bottom of the screen even while busy, so an empty-chevron
		// match alone is not sufficient evidence of idleness — the live spinner
		// renders just above the box. ClaudeActivelyWorking inspects the
		// relative order of the spinner vs. turn-ended markers in the live tail
		// (see patterns.go) and is biased to false-WORKING when ambiguous, so
		// gating on it here can never produce a false-idle for a busy agent.
		if ClaudeActivelyWorking(output, 0) {
			return false
		}
		// Idle when a finished-turn prompt is showing. This covers both the
		// empty chevron and the broader finished-turn footer: an input box that
		// holds queued text or an "…" ellipsis, plus the post-turn
		// "new task? /clear to save … tokens" hint. We pass the full `output`
		// (not just `lastLines`) to the footer recognizer because the box and
		// its decorative rules can exceed the bounded idle-line window.
		if matchAnyRegex(lastLines, ccIdlePatterns) {
			return true
		}
		if claudeFinishedTurnIdle(output) {
			return true
		}
		return false
	case AgentTypeCodex:
		if HasTrailingShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
			return false
		}
		// Codex keeps its chevron visible throughout a turn. Use the same
		// live-work veto as the canonical detector, including spinners above
		// the composer and truncated interrupt hints in narrow panes.
		return !CodexActivelyWorking(output, 0) && matchAnyRegex(lastLines, codIdlePatterns)
	case AgentTypeGemini:
		// The composer persists while a response runs; its live cancel hint
		// or spinner must veto idle, including when drawn above the prompt.
		return DetectGeminiTurn(output) == GeminiTurnIdle
	case AgentTypeAntigravity:
		if HasTrailingShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
			return false
		}
		if AntigravityActivelyWorking(output, 0) {
			return false
		}
		return matchAnyRegex(lastLines, agyIdlePatterns)
	case AgentTypeCursor:
		return matchAnyRegex(lastLines, cursorIdlePatterns)
	case AgentTypeWindsurf:
		return matchAnyRegex(lastLines, windsurfIdlePatterns)
	case AgentTypeAider:
		return matchAnyRegex(lastLines, aiderIdlePatterns)
	case AgentTypeOllama:
		return matchAnyRegex(lastLines, ollamaIdlePatterns)
	case AgentTypeGrok:
		// Empty output with a known grok pane reads as idle (fresh spawn),
		// mirroring the Claude arm. A live in-flight marker vetoes idle: the
		// bordered composer is permanent chrome drawn during work.
		if strings.TrimSpace(trimmedOutput) == "" {
			return true
		}
		if HasTrailingShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
			return false
		}
		if GrokActivelyWorking(output, 0) {
			return false
		}
		return matchAnyRegex(lastLines, grokIdlePatterns)
	case AgentTypeOpencode:
		// Mirrors the grok arm: a fresh pane with no output reads as idle; the
		// `esc interrupt` footer vetoes idle while a turn runs; otherwise the
		// structural heavy-bar composer or hint text is the idle signal.
		if strings.TrimSpace(trimmedOutput) == "" {
			return true
		}
		return OpencodeIdlePromptShowing(output)
	case AgentTypeOmp:
		// Unlike grok/Claude, a blank omp pane is NOT idle: omp draws nothing
		// for ~1s after launch and its composer appears in the same frame as
		// the banner, so only a visible, quiet composer box is idle evidence.
		return OmpIdlePromptShowing(output)
	case AgentTypePi:
		if hasTrailingPiShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
			return false
		}
		if c := ParsePiComposer(output); c.Found {
			return !c.Working
		}
		if pp, ok := LookupPluginPatterns(agentType); ok && pp.Declared() {
			if PluginActivelyWorking(output, agentType, 0) {
				return false
			}
			if idle, declared := PluginIdlePromptShowing(lastLines, agentType); declared {
				return idle
			}
		}
		return false
	default:
		// A registered plugin with declared readiness patterns: its Working
		// patterns veto idle, its Idle patterns decide; with no Idle patterns
		// declared fall through to the generic union (ntm#260).
		if pp, ok := LookupPluginPatterns(agentType); ok && pp.Declared() {
			if HasTrailingShellExitPrompt(trimmedOutput) || TrustDialogVisible(trimmedOutput) {
				return false
			}
			if PluginActivelyWorking(output, agentType, 0) {
				return false
			}
			if idle, declared := PluginIdlePromptShowing(lastLines, agentType); declared {
				return idle
			}
		}
		// Check all idle patterns for unknown type
		if c := ParsePiComposer(output); c.Found && !c.Working {
			return true
		}
		return matchAnyRegex(lastLines, ccIdlePatterns) ||
			matchAnyRegex(lastLines, codIdlePatterns) ||
			matchAnyRegex(lastLines, gmiIdlePatterns) ||
			(!GrokActivelyWorking(output, 0) && matchAnyRegex(lastLines, grokIdlePatterns)) ||
			OpencodeIdlePromptShowing(output) ||
			OmpIdlePromptShowing(output) ||
			matchAnyRegex(lastLines, cursorIdlePatterns) ||
			matchAnyRegex(lastLines, windsurfIdlePatterns) ||
			matchAnyRegex(lastLines, aiderIdlePatterns) ||
			matchAnyRegex(lastLines, ollamaIdlePatterns)
	}
}

// detectError checks if the agent is in an error state.
func (p *parserImpl) detectError(output string, agentType AgentType) bool {
	// Check recent output for error patterns
	recentOutput := util.GetLastNLines(trimTrailingBlankLines(output), 10)

	switch agentType {
	case AgentTypeClaudeCode:
		switch DetectClaudeTurnState(output, 0) {
		case ClaudeTurnWorking, ClaudeTurnEnded:
			return false
		case ClaudeTurnError:
			return true
		}
		return matchAny(recentOutput, ccErrorPatterns)
	case AgentTypeCodex:
		// A live turn can be repairing a tool failure or discussing an
		// earlier error. Do not recommend intervention in active work merely
		// because that transcript text is still visible. Rate-limit handling
		// remains the higher-priority blocking path in detectStateFlags.
		if CodexActivelyWorking(output, 0) {
			return false
		}
		return matchAny(recentOutput, codErrorPatterns)
	case AgentTypeAntigravity:
		if liveTail, foreground := AntigravityLiveWorkTail(output, 0); liveTail != "" {
			if foreground {
				return matchAny(util.GetLastNLines(trimTrailingBlankLines(liveTail), 10), gmiErrorPatterns)
			}
			outside := AntigravityOutputOutsideToolResults(output)
			return matchAny(util.GetLastNLines(trimTrailingBlankLines(outside), 10), gmiErrorPatterns)
		}
		return matchAny(recentOutput, gmiErrorPatterns)
	case AgentTypeGemini:
		return matchAny(recentOutput, gmiErrorPatterns)
	case AgentTypeCursor:
		return matchAny(recentOutput, cursorErrorPatterns)
	case AgentTypeWindsurf:
		return matchAny(recentOutput, windsurfErrorPatterns)
	case AgentTypeAider:
		return matchAny(recentOutput, aiderErrorPatterns)
	case AgentTypeOllama:
		return matchAny(recentOutput, ollamaErrorPatterns)
	case AgentTypeGrok:
		return matchAny(recentOutput, grokErrorPatterns)
	case AgentTypeOpencode:
		return matchAny(recentOutput, ocErrorPatterns)
	case AgentTypeOmp:
		// The dismissable provider-error block is recognised structurally
		// (framed above a quiet composer), so a block left over while a
		// retried turn runs never reads as an error.
		if _, ok := OmpProviderError(output); ok {
			return true
		}
		return matchAny(recentOutput, ompErrorPatterns)
	case AgentTypePi:
		if pp, ok := LookupPluginPatterns(agentType); ok && len(pp.Error) > 0 {
			return PluginErrorShowing(recentOutput, agentType)
		}
		if piLiveChromePresent(output, agentType) {
			return false
		}
		return matchAny(recentOutput, piErrorPatterns)
	default:
		if pp, ok := LookupPluginPatterns(agentType); ok && len(pp.Error) > 0 {
			return PluginErrorShowing(recentOutput, agentType)
		}
		// Check all patterns for unknown type
		return matchAny(recentOutput, ccErrorPatterns) ||
			matchAny(recentOutput, codErrorPatterns) ||
			matchAny(recentOutput, gmiErrorPatterns) ||
			matchAny(recentOutput, grokErrorPatterns) ||
			matchAny(recentOutput, ocErrorPatterns) ||
			matchAny(recentOutput, ompErrorPatterns) ||
			matchAny(recentOutput, piErrorPatterns) ||
			matchAny(recentOutput, cursorErrorPatterns) ||
			matchAny(recentOutput, windsurfErrorPatterns) ||
			matchAny(recentOutput, aiderErrorPatterns) ||
			matchAny(recentOutput, ollamaErrorPatterns)
	}
}

// collectLimitIndicators returns the specific patterns that matched for rate limiting.
func (p *parserImpl) collectLimitIndicators(output string, agentType AgentType) []string {
	// Focus on recent output to match detection logic
	recentOutput := util.GetLastNLines(trimTrailingBlankLines(output), 50)

	switch agentType {
	case AgentTypeClaudeCode:
		return collectMatches(recentOutput, ccRateLimitPatterns)
	case AgentTypeCodex:
		return collectMatches(recentOutput, codRateLimitPatterns)
	case AgentTypeGemini:
		return geminiRateLimitIndicators(output)
	case AgentTypeAntigravity:
		current := AntigravityRateLimitOutput(output, 0)
		recent := util.GetLastNLines(trimTrailingBlankLines(current), 50)
		indicators := collectMatches(recent, gmiRateLimitPatterns)
		if banner := agyExplicitRateLimitRe.FindString(recent); banner != "" {
			indicators = append(indicators, strings.TrimSpace(banner))
		}
		return indicators
	case AgentTypeCursor:
		return collectMatches(recentOutput, cursorRateLimitPatterns)
	case AgentTypeWindsurf:
		return collectMatches(recentOutput, windsurfRateLimitPatterns)
	case AgentTypeAider:
		return collectMatches(recentOutput, aiderRateLimitPatterns)
	case AgentTypeOllama:
		return collectMatches(recentOutput, ollamaRateLimitPatterns)
	case AgentTypeOpencode:
		return collectMatches(recentOutput, ocRateLimitPatterns)
	case AgentTypeGrok:
		return collectMatches(recentOutput, grokRateLimitPatterns)
	case AgentTypeOmp:
		return nil
	case AgentTypePi:
		if piLiveChromePresent(output, agentType) {
			return nil
		}
		return collectMatches(recentOutput, piRateLimitPatterns)
	default:
		// Collect from all for unknown type
		matches := collectMatches(recentOutput, ccRateLimitPatterns)
		matches = append(matches, collectMatches(recentOutput, codRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, gmiRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, grokRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, ocRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, piRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, cursorRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, windsurfRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, aiderRateLimitPatterns)...)
		matches = append(matches, collectMatches(recentOutput, ollamaRateLimitPatterns)...)
		return matches
	}
}

// collectWorkIndicators returns the specific patterns that matched for working state.
func (p *parserImpl) collectWorkIndicators(output string, agentType AgentType) []string {
	// Focus on recent output
	recentOutput := util.GetLastNLines(trimTrailingBlankLines(output), 20)

	switch agentType {
	case AgentTypeClaudeCode:
		return collectMatches(recentOutput, ccWorkingPatterns)
	case AgentTypeCodex:
		matches := collectMatches(recentOutput, codWorkingPatterns)
		if CodexActivelyWorking(output, 0) {
			matches = append(matches, "codex_live_activity")
		}
		return matches
	case AgentTypeGemini:
		matches := collectMatches(recentOutput, gmiWorkingPatterns)
		if DetectGeminiTurn(output) == GeminiTurnWorking {
			matches = append(matches, "gemini_live_activity")
		}
		return matches
	case AgentTypeAntigravity:
		matches := collectMatches(recentOutput, gmiWorkingPatterns)
		if AntigravityActivelyWorking(output, 0) {
			matches = append(matches, "antigravity_live_cancel")
		}
		return matches
	case AgentTypeCursor:
		return collectMatches(recentOutput, cursorWorkingPatterns)
	case AgentTypeWindsurf:
		return collectMatches(recentOutput, windsurfWorkingPatterns)
	case AgentTypeAider:
		return collectMatches(recentOutput, aiderWorkingPatterns)
	case AgentTypeOllama:
		return collectMatches(recentOutput, ollamaWorkingPatterns)
	case AgentTypeOpencode:
		return collectMatches(recentOutput, ocWorkingPatterns)
	case AgentTypeGrok:
		matches := collectMatches(recentOutput, grokWorkingPatterns)
		if len(matches) == 0 && GrokActivelyWorking(output, 0) {
			matches = []string{"grok_live_spinner"}
		}
		return matches
	case AgentTypeOmp:
		matches := collectMatches(recentOutput, ompWorkingPatterns)
		if len(matches) == 0 && OmpActivelyWorking(output, 0) {
			matches = []string{"omp_live_spinner"}
		}
		return matches
	case AgentTypePi:
		if hasTrailingPiShellExitPrompt(output) {
			return nil
		}
		c := ParsePiComposer(output)
		if c.Working || (!c.Found && PluginActivelyWorking(output, agentType, 0)) {
			return []string{"pi_live_spinner"}
		}
		return nil
	default:
		matches := collectMatches(recentOutput, ccWorkingPatterns)
		matches = append(matches, collectMatches(recentOutput, codWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, gmiWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, grokWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, ocWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, ompWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, cursorWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, windsurfWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, aiderWorkingPatterns)...)
		matches = append(matches, collectMatches(recentOutput, ollamaWorkingPatterns)...)
		return matches
	}
}

// calculateConfidence determines how confident we are in the parsed state.
// Returns a value between 0.0 (no confidence) and 1.0 (highly confident).
func (p *parserImpl) calculateConfidence(state *AgentState) float64 {
	confidence := 0.5 // Base confidence

	// Boost for explicit metrics (Codex percentage is very reliable)
	if state.ContextRemaining != nil {
		confidence += 0.25
	}
	if state.TokensUsed != nil {
		confidence += 0.05
	}

	// Boost for clear working indicators
	indicatorCount := len(state.WorkIndicators)
	if indicatorCount > 0 {
		// Up to +0.3 for multiple indicators
		confidence += 0.1 * float64(min(indicatorCount, 3))
	}

	// Boost for rate limit indicators (unambiguous)
	if len(state.LimitIndicators) > 0 {
		confidence += 0.2
	}

	// Penalty for unknown agent type
	if state.Type == AgentTypeUnknown {
		confidence -= 0.3
	}

	// Penalty for conflicting signals
	if state.IsWorking && state.IsIdle {
		confidence -= 0.2 // Something's wrong
	}

	// Clamp to [0, 1]
	if confidence > 1.0 {
		confidence = 1.0
	}
	if confidence < 0.0 {
		confidence = 0.0
	}

	return confidence
}
