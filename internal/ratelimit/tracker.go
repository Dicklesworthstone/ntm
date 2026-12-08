// Package ratelimit provides rate limit tracking and adaptive delay management for AI agents.
package ratelimit

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/util"

	"github.com/Dicklesworthstone/ntm/internal/status"
)

// Default delays per provider (initial values before learning).
const (
	DefaultDelayAnthropic = 15 * time.Second
	DefaultDelayOpenAI    = 10 * time.Second
	DefaultDelayGoogle    = 8 * time.Second

	MinDelayAnthropic = 5 * time.Second
	MinDelayOpenAI    = 3 * time.Second
	MinDelayGoogle    = 2 * time.Second

	// MaxLearnedDelay caps the adaptive delay to prevent overflow.
	// With delayIncreaseRate=1.5, uncapped growth overflows int64
	// nanoseconds after ~61 consecutive rate limits (ntm-45).
	MaxLearnedDelay = 10 * time.Minute

	// Learning parameters
	delayIncreaseRate       = 1.5 // Increase by 50% on rate limit
	delayDecreaseRate       = 0.9 // Decrease by 10% on consecutive successes
	successesBeforeDecrease = 10  // Number of consecutive successes before decreasing delay
)

// RateLimitEvent represents a rate limit occurrence.
type RateLimitEvent struct {
	Time     time.Time `json:"time"`
	Provider string    `json:"provider"`
	Action   string    `json:"action"` // "spawn" or "send"
}

// ProviderState tracks the current state for a provider.
type ProviderState struct {
	CurrentDelay       time.Duration `json:"current_delay"`
	ConsecutiveSuccess int           `json:"consecutive_success"`
	LastRateLimit      time.Time     `json:"last_rate_limit,omitempty"`
	CooldownUntil      time.Time     `json:"cooldown_until,omitempty"`
	TotalRateLimits    int           `json:"total_rate_limits"`
	TotalSuccesses     int           `json:"total_successes"`
}

// RateLimitTracker tracks rate limit events and learns optimal spawn/send timing.
type RateLimitTracker struct {
	mu      sync.RWMutex
	history map[string][]RateLimitEvent // provider -> recent events
	state   map[string]*ProviderState   // provider -> current state
	dataDir string
}

// persistedData is the JSON structure for persistence.
type persistedData struct {
	State   map[string]*ProviderState   `json:"state"`
	History map[string][]RateLimitEvent `json:"history,omitempty"`
}

// NewRateLimitTracker creates a new RateLimitTracker instance.
// If dataDir is empty, persistence is disabled.
func NewRateLimitTracker(dataDir string) *RateLimitTracker {
	return &RateLimitTracker{
		history: make(map[string][]RateLimitEvent),
		state:   make(map[string]*ProviderState),
		dataDir: dataDir,
	}
}

// getDefaultDelay returns the default delay for a provider.
func getDefaultDelay(provider string) time.Duration {
	switch provider {
	case "anthropic", "claude":
		return DefaultDelayAnthropic
	case "openai", "gpt":
		return DefaultDelayOpenAI
	case "google", "gemini":
		return DefaultDelayGoogle
	default:
		return DefaultDelayOpenAI // Default to OpenAI timing
	}
}

// getMinDelay returns the minimum delay for a provider.
func getMinDelay(provider string) time.Duration {
	switch provider {
	case "anthropic", "claude":
		return MinDelayAnthropic
	case "openai", "gpt":
		return MinDelayOpenAI
	case "google", "gemini":
		return MinDelayGoogle
	default:
		return MinDelayOpenAI
	}
}

// getOrCreateState returns the provider state, creating it if needed.
func (t *RateLimitTracker) getOrCreateState(provider string) *ProviderState {
	if s, ok := t.state[provider]; ok {
		return s
	}
	s := &ProviderState{
		CurrentDelay: getDefaultDelay(provider),
	}
	t.state[provider] = s
	return s
}

// RecordRateLimit records a rate limit event and adjusts delays.
func (t *RateLimitTracker) RecordRateLimit(provider, action string) {
	provider = NormalizeProvider(provider)
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	t.recordRateLimitLocked(provider, action, now)
}

// RecordRateLimitWithCooldown records a rate limit event and sets a cooldown window.
// If waitSeconds is <= 0, the current adaptive delay is used as the cooldown duration.
// Returns the applied cooldown duration.
func (t *RateLimitTracker) RecordRateLimitWithCooldown(provider, action string, waitSeconds int) time.Duration {
	provider = NormalizeProvider(provider)
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	state := t.recordRateLimitLocked(provider, action, now)

	// Cap waitSeconds to prevent absurdly long cooldowns from misparse
	// (e.g., ParseWaitSeconds extracting a Unix timestamp from output).
	const maxCooldownSeconds = 600 // 10 minutes
	if waitSeconds > maxCooldownSeconds {
		waitSeconds = maxCooldownSeconds
	}
	cooldown := time.Duration(waitSeconds) * time.Second
	if waitSeconds <= 0 {
		cooldown = state.CurrentDelay
	}

	cooldownUntil := now.Add(cooldown)
	if cooldownUntil.After(state.CooldownUntil) {
		state.CooldownUntil = cooldownUntil
	}

	return cooldown
}

func (t *RateLimitTracker) recordRateLimitLocked(provider, action string, now time.Time) *ProviderState {
	event := RateLimitEvent{
		Time:     now,
		Provider: provider,
		Action:   action,
	}

	// Add to history (keep last 100 events per provider)
	t.history[provider] = append(t.history[provider], event)
	if len(t.history[provider]) > 100 {
		t.history[provider] = t.history[provider][len(t.history[provider])-100:]
	}

	// Update state
	state := t.getOrCreateState(provider)
	state.LastRateLimit = now
	state.TotalRateLimits++
	state.ConsecutiveSuccess = 0 // Reset consecutive successes

	// Increase delay by 50%, capping to prevent int64 overflow (ntm-45).
	newDelayF := float64(state.CurrentDelay) * delayIncreaseRate
	if newDelayF > float64(MaxLearnedDelay) {
		state.CurrentDelay = MaxLearnedDelay
	} else {
		state.CurrentDelay = time.Duration(newDelayF)
	}
	return state
}

// RecordSuccess records a successful request.
func (t *RateLimitTracker) RecordSuccess(provider string) {
	provider = NormalizeProvider(provider)
	t.mu.Lock()
	defer t.mu.Unlock()

	state := t.getOrCreateState(provider)
	state.TotalSuccesses++
	state.ConsecutiveSuccess++

	// After 10 consecutive successes, decrease delay by 10%
	if state.ConsecutiveSuccess >= successesBeforeDecrease {
		minDelay := getMinDelay(provider)
		newDelay := time.Duration(float64(state.CurrentDelay) * delayDecreaseRate)
		if newDelay < minDelay {
			newDelay = minDelay
		}
		state.CurrentDelay = newDelay
		state.ConsecutiveSuccess = 0 // Reset counter
	}
}

// CooldownRemaining returns how much cooldown time remains for a provider.
// Returns 0 if no cooldown is active or the provider is unknown.
func (t *RateLimitTracker) CooldownRemaining(provider string) time.Duration {
	provider = NormalizeProvider(provider)
	t.mu.RLock()
	defer t.mu.RUnlock()

	state, ok := t.state[provider]
	if !ok {
		return 0
	}
	remaining := time.Until(state.CooldownUntil)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// IsInCooldown reports whether the provider is currently in a cooldown window.
func (t *RateLimitTracker) IsInCooldown(provider string) bool {
	return t.CooldownRemaining(provider) > 0
}

// ClearCooldown clears any active cooldown for a provider.
func (t *RateLimitTracker) ClearCooldown(provider string) {
	provider = NormalizeProvider(provider)
	t.mu.Lock()
	defer t.mu.Unlock()

	if state, ok := t.state[provider]; ok {
		state.CooldownUntil = time.Time{}
	}
}

// GetOptimalDelay returns the current optimal delay for a provider.
func (t *RateLimitTracker) GetOptimalDelay(provider string) time.Duration {
	provider = NormalizeProvider(provider)
	t.mu.RLock()
	defer t.mu.RUnlock()

	if state, ok := t.state[provider]; ok {
		return state.CurrentDelay
	}
	return getDefaultDelay(provider)
}

// GetProviderState returns a copy of the state for a provider.
func (t *RateLimitTracker) GetProviderState(provider string) *ProviderState {
	provider = NormalizeProvider(provider)
	t.mu.RLock()
	defer t.mu.RUnlock()

	state, ok := t.state[provider]
	if !ok {
		return nil
	}
	// Return a copy
	copy := *state
	return &copy
}

// GetAllProviders returns all tracked providers.
func (t *RateLimitTracker) GetAllProviders() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	providers := make([]string, 0, len(t.state))
	for p := range t.state {
		providers = append(providers, p)
	}
	return providers
}

// GetRecentEvents returns recent rate limit events for a provider.
func (t *RateLimitTracker) GetRecentEvents(provider string, limit int) []RateLimitEvent {
	provider = NormalizeProvider(provider)
	t.mu.RLock()
	defer t.mu.RUnlock()

	events := t.history[provider]
	if len(events) == 0 {
		return nil
	}

	if limit <= 0 || limit > len(events) {
		limit = len(events)
	}

	// Return the most recent events
	result := make([]RateLimitEvent, limit)
	copy(result, events[len(events)-limit:])
	return result
}

// Reset resets the state for a provider to defaults.
func (t *RateLimitTracker) Reset(provider string) {
	provider = NormalizeProvider(provider)
	t.mu.Lock()
	defer t.mu.Unlock()

	delete(t.state, provider)
	delete(t.history, provider)
}

// ResetAll resets all provider states.
func (t *RateLimitTracker) ResetAll() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.state = make(map[string]*ProviderState)
	t.history = make(map[string][]RateLimitEvent)
}

// LoadFromDir loads rate limit data from the .ntm directory.
func (t *RateLimitTracker) LoadFromDir(dir string) error {
	if dir == "" {
		dir = t.dataDir
	}
	if dir == "" {
		return nil // persistence disabled
	}

	path := filepath.Join(dir, ".ntm", "rate_limits.json")
	// Read without lock (IO)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // No file yet, that's fine
		}
		return fmt.Errorf("read rate limits file: %w", err)
	}

	var pd persistedData
	if err := json.Unmarshal(data, &pd); err != nil {
		return fmt.Errorf("parse rate limits file: %w", err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if pd.State != nil {
		// Sanitize loaded state: drop null entries, normalize keys, merge
		// aliases deterministically, and reset corrupted delays/cooldowns
		// that may have been persisted from an earlier overflow or hand-edited file.
		rawKeys := make([]string, 0, len(pd.State))
		for k := range pd.State {
			rawKeys = append(rawKeys, k)
		}
		sort.Strings(rawKeys)

		sanitized := make(map[string]*ProviderState, len(pd.State))
		for _, rawProvider := range rawKeys {
			ps := pd.State[rawProvider]
			if ps == nil {
				continue
			}
			provider := NormalizeProvider(rawProvider)
			if provider == "" {
				continue
			}
			if ps.CurrentDelay <= 0 || ps.CurrentDelay > time.Hour {
				ps.CurrentDelay = getDefaultDelay(provider)
			}
			if !ps.CooldownUntil.IsZero() && ps.CooldownUntil.After(time.Now().Add(time.Hour)) {
				ps.CooldownUntil = time.Time{}
			}
			if existing, ok := sanitized[provider]; ok {
				existing.TotalRateLimits += ps.TotalRateLimits
				existing.TotalSuccesses += ps.TotalSuccesses
				if ps.CurrentDelay > existing.CurrentDelay {
					existing.CurrentDelay = ps.CurrentDelay
				}
				if ps.LastRateLimit.After(existing.LastRateLimit) {
					existing.LastRateLimit = ps.LastRateLimit
					existing.ConsecutiveSuccess = ps.ConsecutiveSuccess
				} else if ps.LastRateLimit.Equal(existing.LastRateLimit) && ps.ConsecutiveSuccess < existing.ConsecutiveSuccess {
					existing.ConsecutiveSuccess = ps.ConsecutiveSuccess
				}
				if ps.CooldownUntil.After(existing.CooldownUntil) {
					existing.CooldownUntil = ps.CooldownUntil
				}
				continue
			}
			sanitized[provider] = ps
		}
		t.state = sanitized
	}

	if pd.History != nil {
		// Merge history deterministically instead of overwriting, normalizing alias keys.
		rawHistoryKeys := make([]string, 0, len(pd.History))
		for k := range pd.History {
			rawHistoryKeys = append(rawHistoryKeys, k)
		}
		sort.Strings(rawHistoryKeys)

		// Deduplicate only against the events this tracker held before the
		// load: a reload of what it saved must not double them. Events in the
		// file are distinct records, even when several panes of one provider
		// were refused within the same second.
		inMemory := make(map[string][]RateLimitEvent, len(t.history))
		for provider, events := range t.history {
			inMemory[provider] = events
		}
		for _, rawProvider := range rawHistoryKeys {
			events := pd.History[rawProvider]
			provider := NormalizeProvider(rawProvider)
			if provider == "" {
				continue
			}
			existing := append([]RateLimitEvent(nil), t.history[provider]...)
			for _, newEv := range events {
				newEv.Provider = provider
				// Same action within 1 second of an in-memory event is that event.
				duplicate := false
				for _, oldEv := range inMemory[provider] {
					if oldEv.Action == newEv.Action &&
						oldEv.Time.Sub(newEv.Time).Abs() < time.Second {
						duplicate = true
						break
					}
				}
				if !duplicate {
					existing = append(existing, newEv)
				}
			}
			// Re-sort and cap
			sort.Slice(existing, func(i, j int) bool {
				return existing[i].Time.Before(existing[j].Time)
			})
			if len(existing) > 100 {
				existing = existing[len(existing)-100:]
			}
			t.history[provider] = existing
		}
	}

	return nil
}

// SaveToDir saves rate limit data to the .ntm directory.
func (t *RateLimitTracker) SaveToDir(dir string) error {
	if dir == "" {
		dir = t.dataDir
	}
	if dir == "" {
		return nil // persistence disabled
	}

	t.mu.RLock()
	pd := persistedData{
		State:   make(map[string]*ProviderState),
		History: make(map[string][]RateLimitEvent),
	}
	// Deep copy to release lock early
	for k, v := range t.state {
		if v == nil {
			continue
		}
		val := *v
		pd.State[k] = &val
	}
	for k, v := range t.history {
		pd.History[k] = append([]RateLimitEvent(nil), v...)
	}
	t.mu.RUnlock()

	ntmDir := filepath.Join(dir, ".ntm")
	if err := os.MkdirAll(ntmDir, 0755); err != nil {
		return fmt.Errorf("create .ntm dir: %w", err)
	}

	data, err := json.MarshalIndent(pd, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal rate limits: %w", err)
	}

	path := filepath.Join(ntmDir, "rate_limits.json")
	if err := util.AtomicWriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("write rate limits file: %w", err)
	}

	return nil
}

// FormatDelay formats a duration as a human-readable string.
func FormatDelay(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%.1fm", d.Minutes())
}

// NormalizeProvider normalizes provider names and agent types to canonical
// provider forms using the declarative harness capability registry.
func NormalizeProvider(provider string) string {
	normalized := strings.ToLower(strings.TrimSpace(provider))

	if cap, ok := agent.LookupHarness(agent.AgentType(normalized)); ok && cap.Provider != "" {
		return cap.Provider
	}

	switch normalized {
	case "anthropic":
		return "anthropic"
	case "openai", "gpt", "chatgpt":
		return "openai"
	case "google":
		return "google"
	case "xai":
		return "xai"
	case "ollama":
		return "ollama"
	default:
		return normalized
	}
}

// RateLimitDetection captures a detected rate limit signal from output.
type RateLimitDetection struct {
	RateLimited bool
	WaitSeconds int
	ExitCode    int
	Source      string // "output" or "exit_code"
	AgentType   string // Agent type hint (e.g., "cod") when available
	ResetHint   string // Human-readable reset phrase (e.g., "try again at 7:00 PM"), best-effort
}

const (
	detectionSourceOutput   = "output"
	detectionSourceExitCode = "exit_code"
)

type waitPattern struct {
	re         *regexp.Regexp
	multiplier int
}

var waitTimePatterns = []waitPattern{
	{regexp.MustCompile(`(?i)retry-after[:=]\s*(\d+)`), 1},
	{regexp.MustCompile(`(?i)try\s+again\s+in\s+(\d+)\s*s`), 1},
	{regexp.MustCompile(`(?i)wait\s+(\d+)\s*(?:second|sec|s)`), 1},
	{regexp.MustCompile(`(?i)retry\s+(?:after|in)\s+(\d+)\s*(?:s|sec)`), 1},
	{regexp.MustCompile(`(?i)retry\s+(?:after|in)\s+(\d+)\s*(?:m|min|minute|minutes)`), 60},
	{regexp.MustCompile(`(?i)(\d+)\s*(?:second|sec)s?\s+(?:cooldown|delay|wait)`), 1},
	{regexp.MustCompile(`(?i)rate.?limit.*?(\d+)\s*s`), 1},
}

var exitCodePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)exit(?:\s+status|\s+code)?[:\s]+(\d+)`),
	regexp.MustCompile(`(?i)exited\s+with\s+code\s+(\d+)`),
	regexp.MustCompile(`(?i)status[:\s]+(\d+)`),
}

// maxWaitSecondsInt returns the largest whole-second value representable both
// as a platform int and as a positive time.Duration without int64 overflow.
func maxWaitSecondsInt() int {
	maxDurSec := int64(math.MaxInt64) / int64(time.Second)
	if int64(math.MaxInt) < maxDurSec {
		return math.MaxInt
	}
	return int(maxDurSec)
}

// ParseWaitSeconds extracts a suggested wait time in seconds from output.
// Returns 0 if no wait time is found.
func ParseWaitSeconds(output string) int {
	if output == "" {
		return 0
	}
	output = status.StripANSI(output)

	capSec := maxWaitSecondsInt()
	for _, pattern := range waitTimePatterns {
		if matches := pattern.re.FindStringSubmatch(output); len(matches) > 1 {
			seconds, err := strconv.Atoi(matches[1])
			if errors.Is(err, strconv.ErrRange) {
				return capSec
			}
			if err == nil && seconds > 0 {
				limit := int64(capSec) / int64(pattern.multiplier)
				if int64(seconds) >= limit {
					return capSec
				}
				return seconds * pattern.multiplier
			}
		}
	}
	return 0
}

// ParseExitCode tries to extract an exit code from output.
func ParseExitCode(output string) (int, bool) {
	if output == "" {
		return 0, false
	}
	output = status.StripANSI(output)

	for _, pattern := range exitCodePatterns {
		if matches := pattern.FindStringSubmatch(output); len(matches) > 1 {
			code, err := strconv.Atoi(matches[1])
			if err == nil {
				return code, true
			}
		}
	}
	return 0, false
}

// usageLimitBannerPatterns match provider usage-limit banners that lack the
// literal words "rate limit" and so slip past the generic detectors. They are
// deliberately anchored on limit-ish context ("usage limit", "plan limit") so
// a stray mention of "limit" in normal output (e.g. "increase the limit of
// retries") never matches. Agent-agnostic: the Codex CLI banner ("You've hit
// your usage limit. ... try again at <date>") has appeared on panes whose
// agent type was mis-hinted, so these run for every agent in DetectRateLimit.
var usageLimitBannerPatterns = []*regexp.Regexp{
	// "You've hit your usage limit" / "You have hit your usage limit" /
	// curly or straight apostrophe / OCR-ish "you.ve" variants.
	regexp.MustCompile(`(?i)\bhit\s+your\s+usage\s+limit`),
	regexp.MustCompile(`(?i)\breached\s+your\s+usage\s+limit`),
	regexp.MustCompile(`(?i)\busage\s+limits?\s+(?:reached|exceeded|hit)\b`),
	regexp.MustCompile(`(?i)\bplan\s+limits?\s+(?:reached|exceeded|hit)\b`),
	// Gemini / Google quota phrasings.
	regexp.MustCompile(`(?i)\bquota\s+(?:exceeded|exhausted|reached)\b`),
	regexp.MustCompile(`RESOURCE_EXHAUSTED`),
	// "upgrade to continue" only counts with limit/quota context nearby.
	regexp.MustCompile(`(?i)(?:usage|plan|rate)\s+limit[^\n]{0,120}upgrade\s+to\s+continue`),
}

// matchUsageLimitBanner returns true when the (ANSI-stripped) output contains
// a provider usage-limit banner.
func matchUsageLimitBanner(cleaned string) bool {
	for _, pat := range usageLimitBannerPatterns {
		if pat.MatchString(cleaned) {
			return true
		}
	}
	return false
}

// resetHintPatterns capture the human-readable reset phrase providers print
// alongside usage-limit banners, e.g. Codex's "try again at 7:00 PM" or
// Claude's "resets at 3am (America/New_York)".
var resetHintPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\btry\s+again\s+(?:at|after|on)\s+[^\n]+`),
	regexp.MustCompile(`(?i)\b(?:limit\s+)?resets?\s+(?:at|on|in)\s+[^\n]+`),
	regexp.MustCompile(`(?i)\bresets\s+\d{1,2}(?::\d{2})?\s*[ap]\.?m\.?`),
	regexp.MustCompile(`(?i)\bavailable\s+again\s+at\s+[^\n]+`),
}

// maxResetHintLen caps ExtractResetHint output so a matched line with trailing
// UI chrome cannot balloon downstream JSON payloads.
const maxResetHintLen = 120

// ExtractResetHint returns the human-readable reset phrase found in output
// (e.g. "try again at 7:00 PM"), or "" when none is present. Best-effort: the
// value is meant for display/logging, not for machine parsing.
func ExtractResetHint(content string) string {
	if content == "" {
		return ""
	}
	cleaned := status.StripANSI(content)
	for _, pat := range resetHintPatterns {
		if m := pat.FindString(cleaned); m != "" {
			m = strings.TrimSpace(m)
			m = strings.TrimRight(m, " .,;:!")
			if len(m) > maxResetHintLen {
				cut := maxResetHintLen
				for cut > 0 && !utf8.RuneStart(m[cut]) {
					cut--
				}
				m = strings.TrimSpace(m[:cut])
			}
			return m
		}
	}
	return ""
}

// DetectRateLimit inspects output for rate limit signals, including exit code 429.
func DetectRateLimit(output string) RateLimitDetection {
	detection := RateLimitDetection{
		WaitSeconds: ParseWaitSeconds(output),
		ResetHint:   ExtractResetHint(output),
	}

	if code, ok := ParseExitCode(output); ok {
		detection.ExitCode = code
		if code == 429 {
			detection.RateLimited = true
			detection.Source = detectionSourceExitCode
			return detection
		}
	}

	// Single call to detect errors
	errs := status.DetectAllErrorsInOutput(output)
	for _, et := range errs {
		if et == status.ErrorRateLimit {
			detection.RateLimited = true
			detection.Source = detectionSourceOutput
			return detection
		}
	}

	// Provider usage-limit banners (Codex "You've hit your usage limit",
	// "Plan limit reached", Gemini quota exhaustion). Checked for every
	// agent type: bd-wtm0w saw these slip through when only Claude's
	// "hit your limit" phrasing was recognized.
	if matchUsageLimitBanner(status.StripANSI(output)) {
		detection.RateLimited = true
		detection.Source = detectionSourceOutput
		return detection
	}

	return detection
}

// DetectRateLimitForAgent inspects output for rate limit signals with agent type context.
// When agentType is "cod", additional Codex-specific patterns are checked.
func DetectRateLimitForAgent(output string, agentType string) RateLimitDetection {
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeAntigravity {
		output = agent.AntigravityRateLimitOutput(output, 0)
	}
	detection := DetectRateLimit(output)
	detection.AgentType = strings.TrimSpace(agentType)

	// Already detected by generic logic
	if detection.RateLimited {
		return detection
	}

	// Preserve provider banners whose phrasing is specific to Antigravity,
	// using only the evidence selected above after any recovery boundary.
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeAntigravity &&
		agent.HasAntigravityRateLimitBanner(output) {
		detection.RateLimited = true
		detection.Source = detectionSourceOutput
		return detection
	}

	// Codex-specific patterns (only check for cod agents)
	if agent.AgentType(agentType).Canonical() == agent.AgentTypeCodex && DetectCodexRateLimit(output) {
		detection.RateLimited = true
		detection.Source = detectionSourceOutput
		return detection
	}

	return detection
}

// codexRateLimitPatterns contains patterns specific to Codex CLI rate-limit messages.
var codexRateLimitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)openai.*rate.?limit`),
	regexp.MustCompile(`(?i)codex.*rate.?limit`),
	regexp.MustCompile(`(?i)tokens?\s+per\s+min`),
	regexp.MustCompile(`(?i)requests?\s+per\s+min`),
	regexp.MustCompile(`(?i)api\.openai\.com.*429`),
	regexp.MustCompile(`(?i)insufficient_quota`),
	regexp.MustCompile(`(?i)billing.*limit|limit.*billing`),
	regexp.MustCompile(`(?i)exceeded.*(?:token|request).*(?:limit|quota)`),
	regexp.MustCompile(`(?i)(?:token|request).*(?:limit|quota).*exceeded`),
	regexp.MustCompile(`(?i)please\s+try\s+again`),
	regexp.MustCompile(`(?i)usage.*(?:cap|limit).*reached`),
	regexp.MustCompile(`(?i)RateLimitError`),
	// Codex CLI usage-limit banner variants (bd-wtm0w): "You've hit your
	// usage limit. ... try again at <date>", "You have hit your usage
	// limit", "usage limit reached", "Plan limit reached".
	regexp.MustCompile(`(?i)hit\s+your\s+usage\s+limit`),
	regexp.MustCompile(`(?i)usage\s+limits?\s+reached`),
	regexp.MustCompile(`(?i)plan\s+limits?\s+reached`),
}

// DetectCodexRateLimit checks output for Codex-specific rate limit patterns.
// This is a pure function suitable for unit testing.
func DetectCodexRateLimit(output string) bool {
	if output == "" {
		return false
	}
	cleaned := status.StripANSI(output)
	for _, pat := range codexRateLimitPatterns {
		if pat.MatchString(cleaned) {
			return true
		}
	}
	return false
}
