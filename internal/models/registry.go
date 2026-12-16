// Package models provides a single canonical registry for AI model metadata,
// including context window limits and token budgets. All consumers of model
// context limits should import from this package rather than maintaining their
// own copies.
package models

import (
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// DefaultContextLimit is the fallback when a model is not recognized.
const DefaultContextLimit = 128000

// DefaultAntigravityModel is the default display model identifier for the
// Antigravity CLI (agy). XHigh is Neon's top tier; agy rejects --effort for
// it, so the tier lives in the model name.
const DefaultAntigravityModel = "Gemini 4 Neon (XHigh)"

// dateSuffixRe strips date suffixes like -20260101 from model names.
var dateSuffixRe = regexp.MustCompile(`-\d{8}$`)

// ContextLimits maps canonical model names to their context window sizes in tokens.
// These are approximate values based on published specifications.
var ContextLimits = map[string]int{
	// Anthropic Claude models. Current models default to a 1M window; each
	// is listed explicitly so the longest-prefix fallback can never resolve
	// a newer point release to an older 200K sibling (claude-opus-4-8 to
	// claude-opus-4, claude-sonnet-5-5 to claude-sonnet-5). GH #338: a 200K
	// window made 1M sessions read as over-full.
	"claude-fable-5":    1000000,
	"claude-fable-5-1":  1000000,
	"claude-mythos-5":   1000000,
	"claude-mythos-5-1": 1000000,
	"claude-opus-5":     1000000,
	"claude-opus-5-5":   1000000,
	"claude-opus-4-8":   1000000,
	"claude-opus-4-7":   1000000,
	"claude-opus-4-6":   1000000,
	"claude-sonnet-5":   1000000,
	"claude-sonnet-5-5": 1000000,
	"claude-sonnet-4-6": 1000000,
	"claude-sonnet-4":   200000,
	"claude-sonnet-4-5": 200000,
	"claude-opus-4":     200000,
	"claude-opus-4-5":   200000,
	"claude-haiku":      200000,
	"claude-haiku-4-5":  200000,
	"claude-3-opus":     200000,
	"claude-3-sonnet":   200000,
	"claude-3-haiku":    200000,
	"claude-3.5-sonnet": 200000,
	"claude-3-5-sonnet": 200000,
	"claude-3.5-haiku":  200000,
	"claude-3-5-haiku":  200000,

	// OpenAI models
	"gpt-4":       128000,
	"gpt-4-turbo": 128000,
	"gpt-4o":      128000,
	"gpt-4o-mini": 128000,
	"gpt-5":       256000,
	"gpt-5-codex": 256000,
	"gpt-5.1":     256000,
	"gpt-5.3":     256000,
	"o1":          128000,
	"o1-mini":     128000,
	"o1-preview":  128000,
	"o3":          200000,
	"o3-mini":     200000,
	"o4-mini":     128000,

	// Google Gemini models
	"gemini-2.0-flash":      1000000,
	"gemini-2.0-flash-lite": 1000000,
	"gemini-1.5-pro":        1000000,
	"gemini-1.5-flash":      1000000,
	"gemini-3-pro-preview":  1000000,
	"gemini-3-flash":        1000000,
	// Gemini 4 Argon: 1M per Artificial Analysis; Google had not published
	// the input limit when agy was pinned to it (2026-10-13).
	"gemini-4-argon": 1000000,
	// Gemini 4 Neon: agy pin since 2026-11-19. Google has not published the
	// input limit; 1M keeps agy's budget unchanged from the Argon pin.
	"gemini-4-neon": 1000000,
	"gemini-pro":    32000,

	// xAI Grok models
	"grok-4":      256000,
	"grok-4-6":    256000,
	"grok-4.6":    256000,
	"grok-4-fast": 2000000,
	"grok-3":      131072,
	"grok-3-mini": 131072,
	"grok-2":      131072,

	// Common local / Ollama models
	"llama3":    128000,
	"codellama": 16384,
}

// Aliases maps short names and common variants to canonical model names.
var Aliases = map[string]string{
	// Claude aliases
	"opus":          "claude-opus-4",
	"opus-4":        "claude-opus-4",
	"opus-4.5":      "claude-opus-4-5",
	"opus-4.6":      "claude-opus-4-6",
	"opus-5":        "claude-opus-5",
	"sonnet-5":      "claude-sonnet-5",
	"fable":         "claude-fable-5",
	"fable-5":       "claude-fable-5",
	"claude-opus":   "claude-opus-4",
	"claude-sonnet": "claude-sonnet-4",
	"sonnet":        "claude-sonnet-4",
	"sonnet-4":      "claude-sonnet-4",
	"sonnet-3.5":    "claude-3.5-sonnet",
	"sonnet-4.5":    "claude-sonnet-4-5",
	"sonnet-4.6":    "claude-sonnet-4-6",
	"haiku":         "claude-haiku",
	"haiku-3":       "claude-haiku",
	"haiku-4.5":     "claude-haiku-4-5",

	// OpenAI aliases
	"gpt4":       "gpt-4",
	"gpt4o":      "gpt-4o",
	"gpt4-turbo": "gpt-4-turbo",
	"gpt5":       "gpt-5",
	"codex":      "gpt-5-codex",

	// Gemini & Antigravity aliases
	"gemini":                "gemini-2.0-flash",
	"pro":                   "gemini-1.5-pro",
	"flash":                 "gemini-2.0-flash",
	"flash2":                "gemini-2.0-flash",
	"ultra":                 "gemini-2.0-flash",
	"gemini-flash":          "gemini-2.0-flash",
	"gemini-ultra":          "gemini-2.0-flash",
	"gemini 4 argon (high)":  "gemini-4-argon",
	"gemini-4-argon-high":    "gemini-4-argon",
	"gemini 4 neon (xhigh)":  "gemini-4-neon",
	"gemini-4-neon-xhigh":    "gemini-4-neon",
	"gemini 4 neon (high)":   "gemini-4-neon",
	"gemini-4-neon-high":     "gemini-4-neon",
	"gemini 4 neon (medium)": "gemini-4-neon",
	"gemini-4-neon-medium":   "gemini-4-neon",
	"gemini 4 neon (low)":    "gemini-4-neon",
	"gemini-4-neon-low":      "gemini-4-neon",

	// Grok aliases
	"grok": "grok-4",
}

var (
	registryMu       sync.RWMutex
	sortedKeys       []string
	configuredLimits = make(map[string]bool)
)

// rebuildSortedKeysLocked rebuilds the sortedKeys slice.
// Must be called with registryMu.Lock() held.
func rebuildSortedKeysLocked() {
	keys := make([]string, 0, len(ContextLimits))
	for k := range ContextLimits {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return len(keys[i]) > len(keys[j])
	})
	sortedKeys = keys
}

// ApplyOverrides merges user-provided context limit overrides into the
// built-in registry. Overrides take precedence over built-in values.
// Safe to call concurrently with GetContextLimit.
func ApplyOverrides(overrides map[string]int) {
	if len(overrides) == 0 {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()

	for model, limit := range overrides {
		model = strings.ToLower(strings.TrimSpace(model))
		if model == "" {
			slog.Warn("ignoring context limit override with an empty model")
			continue
		}
		if limit <= 0 {
			// A non-positive limit is a division-by-zero waiting to happen in
			// every usage-percentage computation, and the resulting NaN/+Inf
			// cannot be JSON-encoded — which took down whole robot responses.
			// Ignore the override and keep the built-in value.
			slog.Warn("ignoring non-positive context limit override",
				"model", model, "limit", limit)
			continue
		}
		ContextLimits[model] = limit
		configuredLimits[model] = true
	}

	// Force rebuild of sorted keys cache
	rebuildSortedKeysLocked()
}

// HasConfiguredLimit distinguishes an operator-supplied window from the
// provisional budget used for display on models such as Gemini 4 Neon.
// Only the model itself or its canonical alias is explicit enough here.
func HasConfiguredLimit(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	registryMu.RLock()
	defer registryMu.RUnlock()
	if _, exact := ContextLimits[model]; !exact {
		model = Aliases[model]
	}
	return configuredLimits[model] && ContextLimits[model] > 0
}

// GetContextLimit returns the context window limit for a model identifier.
// Resolution order:
//  1. Exact match in ContextLimits
//  2. Alias resolution → exact match
//  3. Strip date suffix (e.g., -20260101) → exact match
//  4. Longest-prefix match in ContextLimits
//  5. Repeat for the model after each provider namespace (e.g.,
//     openrouter/anthropic/claude-opus-4-6 → anthropic/claude-opus-4-6
//     → claude-opus-4-6), keeping qualified overrides ahead of the fallback
//  6. DefaultContextLimit fallback
func GetContextLimit(model string) int {
	if limit, ok := LookupContextLimit(model); ok {
		return limit
	}
	return DefaultContextLimit
}

// KnownModel reports whether a model identifier resolves to a real registry
// value through the same rules GetContextLimit uses, including provider
// namespaces. The default limit is not evidence of a known model.
func KnownModel(model string) bool {
	_, ok := LookupContextLimit(model)
	return ok
}

// LookupContextLimit resolves a model through the canonical registry without
// inventing capacity for an unknown model. It returns (0, false) when no
// positive window is known. Admission and automatic actions must use this
// result instead of treating GetContextLimit's display fallback as evidence.
// Provider namespaces are stripped only during lookup, never from stored or
// native identity.
func LookupContextLimit(model string) (int, bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return 0, false
	}
	// An empty namespace or leaf is not a provider-qualified model. In
	// particular, do not turn "provider//model" into a known model by
	// repeatedly discarding invalid path segments.
	for _, part := range strings.Split(model, "/") {
		if part == "" || strings.TrimSpace(part) != part {
			return 0, false
		}
	}

	registryMu.RLock()
	// Check if sortedKeys needs initialization
	if sortedKeys == nil {
		registryMu.RUnlock()
		registryMu.Lock()
		if sortedKeys == nil {
			rebuildSortedKeysLocked()
		}
		registryMu.Unlock()
		registryMu.RLock()
	}
	defer registryMu.RUnlock()

	for {
		if limit, ok := lookupModelLocked(model); ok {
			if limit <= 0 {
				return 0, false
			}
			return limit, true
		}
		_, unqualified, qualified := strings.Cut(model, "/")
		if !qualified {
			return 0, false
		}
		model = unqualified
	}
}

// lookupModelLocked resolves one spelling without changing its namespace.
// registryMu must be held and sortedKeys initialized by the caller.
func lookupModelLocked(lower string) (int, bool) {

	// 1. Exact match
	if limit, ok := ContextLimits[lower]; ok {
		return limit, true
	}

	// 2. Alias resolution
	if canonical, ok := Aliases[lower]; ok {
		if limit, ok := ContextLimits[canonical]; ok {
			return limit, true
		}
	}

	// 3. Strip date suffix
	stripped := dateSuffixRe.ReplaceAllString(lower, "")
	if stripped != lower {
		if limit, ok := ContextLimits[stripped]; ok {
			return limit, true
		}
		if canonical, ok := Aliases[stripped]; ok {
			if limit, ok := ContextLimits[canonical]; ok {
				return limit, true
			}
		}
	}

	// 4. Longest-prefix match within this namespace. A model-like provider
	// name such as "gpt-4/unknown" must not resolve to the provider's prefix.
	for _, key := range sortedKeys {
		if strings.HasPrefix(lower, key) && !strings.Contains(lower[len(key):], "/") {
			return ContextLimits[key], true
		}
	}

	return 0, false
}

// SuggestModel returns the canonical registry identifier closest to an
// unrecognized model ID within a small edit distance, or "" when the ID is
// already known or no confident match exists. Field evidence shows agents
// mistyping near-miss model IDs on spawn (e.g. "claude-opus5"); a
// did-you-mean pointing at the real registry ID saves a discovery
// round-trip. Alias matches resolve to their canonical name.
func SuggestModel(model string) string {
	if model == "" || KnownModel(model) {
		return ""
	}
	registryMu.RLock()
	defer registryMu.RUnlock()

	lower := strings.ToLower(model)
	best := ""
	bestDist := len(lower)/3 + 2 // confidence bound scales with length
	// A suggestion that rewrites the whole input is noise, not a near miss:
	// without this cap, "x" suggested "o1" (distance 2 ≥ the entire input).
	if bestDist >= len(lower) {
		bestDist = len(lower) - 1
	}
	if bestDist < 1 {
		return ""
	}
	bestPrefix := -1
	bestSuffix := -1
	consider := func(candidate, canonical string) {
		d := editDistance(lower, candidate)
		if d > bestDist {
			return
		}
		// Ties break toward the candidate sharing the longest prefix with
		// the guess, then the longest suffix ("claude-opus5" should suggest
		// claude-opus-5, not the equally distant "claude-opus" alias), then
		// lexicographically for deterministic output across map iteration
		// orders.
		p := 0
		for p < len(lower) && p < len(candidate) && lower[p] == candidate[p] {
			p++
		}
		s := 0
		for s < len(lower) && s < len(candidate) && lower[len(lower)-1-s] == candidate[len(candidate)-1-s] {
			s++
		}
		better := d < bestDist
		if !better && d == bestDist {
			switch {
			case p != bestPrefix:
				better = p > bestPrefix
			case s != bestSuffix:
				better = s > bestSuffix
			default:
				better = best == "" || canonical < best
			}
		}
		if better {
			bestDist = d
			bestPrefix = p
			bestSuffix = s
			best = canonical
		}
	}
	for key := range ContextLimits {
		consider(key, key)
	}
	for alias, canonical := range Aliases {
		if _, ok := ContextLimits[canonical]; ok {
			consider(alias, canonical)
		}
	}
	return best
}

// editDistance is a plain O(len(a)*len(b)) Levenshtein distance over bytes;
// model IDs are short ASCII so this is cheap.
func editDistance(a, b string) int {
	if a == b {
		return 0
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(min(curr[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// agentTypeBudgetPct defines the fraction of an available context window
// allocated to one pack. It leaves headroom and applies each agent's
// conservative pack-size policy; it is not a maximum session occupancy.
var agentTypeBudgetPct = map[string]int{
	"cc":       90, // Claude: 90% of limit (well-documented system prompt overhead)
	"cod":      94, // Codex: 94% of limit
	"gmi":      10, // Gemini: 10% of 1M (still 100K tokens, avoids excessive context)
	"agy":      10, // Antigravity (Gemini successor): mirrors Gemini's budget
	"grok":     85, // Grok Build
	"oc":       85, // OpenCode
	"omp":      78, // Oh My Pi (conservative 78% pack budget)
	"pi":       85, // Pi
	"cursor":   85, // Cursor
	"windsurf": 85, // Windsurf
	"aider":    85, // Aider
	"ollama":   90, // Ollama
}

// agentTypeDefaultModels maps agent types to their default model for budget calculation.
var agentTypeDefaultModels = map[string]string{
	"cc":       "claude-opus-4",
	"cod":      "gpt-5-codex",
	"gmi":      "gemini-2.0-flash",
	"agy":      "gemini-4-neon", // Antigravity default: Gemini 4 Neon (XHigh)
	"grok":     "grok-4",
	"oc":       "claude-sonnet-4",
	"omp":      "claude-sonnet-4",
	"pi":       "claude-sonnet-4",
	"cursor":   "claude-3.5-sonnet",
	"windsurf": "claude-3.5-sonnet",
	"aider":    "claude-3.5-sonnet",
	"ollama":   "llama3",
}

// GetTokenBudget returns the safe working token budget for an agent type.
// This is derived from the model's context limit and a per-agent-type
// overhead percentage.
func GetTokenBudget(agentType string) int {
	budget, err := GetTokenBudgetForModel(agentType, "", 0)
	if err != nil {
		return 0
	}
	return budget
}

// GetTokenBudgetForModel sizes a context pack for the actual target window.
// A positive reported window takes precedence over the model registry. An
// explicit unknown model requires a reported window instead of silently using
// the registry fallback. Empty model/window inputs retain the agent defaults.
// The percentage limits the pack size, not the session's total occupancy.
func GetTokenBudgetForModel(agentType, model string, contextWindow int) (int, error) {
	if contextWindow < 0 {
		return 0, fmt.Errorf("context window must be nonnegative, got %d", contextWindow)
	}
	agentType = string(agent.AgentType(agentType).Canonical())
	model = strings.ToLower(strings.TrimSpace(model))
	if contextWindow == 0 {
		if model == "" {
			var ok bool
			model, ok = agentTypeDefaultModels[agentType]
			if !ok {
				return 100000, nil
			}
		} else if !KnownModel(model) {
			return 0, fmt.Errorf("unknown model %q: provide an explicit context window", model)
		}
		contextWindow = GetContextLimit(model)
	}
	pct, ok := agentTypeBudgetPct[agentType]
	if !ok {
		pct = 78
	}
	// Divide before multiplying: even a valid int-sized custom window must
	// not overflow or become negative during percentage allocation.
	budget := contextWindow/100*pct + contextWindow%100*pct/100
	if budget <= 0 {
		return 0, fmt.Errorf("context window %d leaves no working token budget", contextWindow)
	}
	return budget, nil
}
