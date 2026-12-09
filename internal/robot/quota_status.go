package robot

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/quota"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

func init() {
	MustRegisterSchemaPagination("quota_status", SchemaPaginationFlag{
		Reason: "bounded: one entry per configured provider with capped recent rate-limit window",
	})
	MustRegisterSchemaPagination("quota_check", SchemaPaginationFlag{
		Reason: "bounded: single-provider quota detail with capped recent rate-limit window",
	})
}

// QuotaStatusOutput represents the response from --robot-quota-status
type QuotaStatusOutput struct {
	RobotResponse
	Quota QuotaInfo `json:"quota"`
}

// ProviderRateLimitStatus summarizes adaptive rate-limit and cooldown state for a provider.
type ProviderRateLimitStatus struct {
	InCooldown         bool                       `json:"in_cooldown"`
	CooldownRemainingS int                        `json:"cooldown_remaining_sec,omitempty"`
	CurrentDelayMs     int64                      `json:"current_delay_ms"`
	TotalRateLimits    int                        `json:"total_rate_limits"`
	TotalSuccesses     int                        `json:"total_successes"`
	LastRateLimit      string                     `json:"last_rate_limit,omitempty"`
	RecentEvents       []ratelimit.RateLimitEvent `json:"recent_events,omitempty"`
}

// QuotaInfo contains quota and usage information from caut
type QuotaInfo struct {
	LastUpdated    string                             `json:"last_updated"`
	CacheUpdates   int64                              `json:"cache_updates,omitempty"`
	CautAvailable  bool                               `json:"caut_available"`
	Providers      map[string]ProviderQuota           `json:"providers"`
	RateLimits     map[string]ProviderRateLimitStatus `json:"rate_limits,omitempty"`
	TotalCostToday float64                            `json:"total_cost_today_usd"`
	TotalCostMonth float64                            `json:"total_cost_month_usd,omitempty"`
	HasWarning     bool                               `json:"has_warning"`
	HasCritical    bool                               `json:"has_critical"`
}

// ProviderQuota contains quota information for a single provider
type ProviderQuota struct {
	UsagePercent     float64 `json:"usage_percent"`
	RequestsUsed     int     `json:"requests_used,omitempty"`
	RequestsLimit    int     `json:"requests_limit,omitempty"`
	TokensUsed       int64   `json:"tokens_used,omitempty"`
	TokensLimit      int64   `json:"tokens_limit,omitempty"`
	CostUSD          float64 `json:"cost_usd"`
	ResetAt          string  `json:"reset_at,omitempty"`
	ResetDescription string  `json:"reset_description,omitempty"`
	AccountEmail     string  `json:"account_email,omitempty"`
	// WindowLabel is caut's name for the window UsagePercent, WindowMinutes
	// and the reset come from when caut measured it: the provider's binding,
	// account-wide window ("Weekly", "Session", gemini's "Pro", cursor's
	// "Total").
	WindowLabel   string `json:"window_label,omitempty"`
	WindowMinutes int    `json:"window_minutes,omitempty"`
	HasUsageData  bool   `json:"has_usage_data,omitempty"`
	RateLimited   bool   `json:"rate_limited,omitempty"`
	// ScopedWindows are caut's model-scoped windows for the provider, each
	// named by its model ("Opus", "gemini-2.5-flash-lite"). They bind one
	// model, not the account: UsagePercent, Status and RateLimited ignore
	// them, but an agent pinned to a model whose window is spent cannot work.
	ScopedWindows []caut.WindowDetail      `json:"scoped_windows,omitempty"`
	RateLimit     *ProviderRateLimitStatus `json:"rate_limit,omitempty"`
	// Status grades UsagePercent: "ok", "warning" or "critical". It is
	// "unknown" when neither caut nor caam measured a percentage for the
	// provider; UsagePercent is then 0 because nothing was read, not because
	// the account is idle.
	Status string `json:"status"`
}

// quotaStatusUnknown grades a provider whose usage percentage nobody measured.
const quotaStatusUnknown = "unknown"

// QuotaCheckOutput represents the response from --robot-quota-check
type QuotaCheckOutput struct {
	RobotResponse
	Provider string        `json:"provider"`
	Quota    ProviderQuota `json:"quota"`
}

// canonicalRobotProvider folds every spelling of a provider onto the one key
// the robot surfaces report it under.
//
// Codex is the case that bit ntm#319. ntm stores Codex accounts under the
// provider id "openai" (caamProviderForNTM), caam's own limits command calls
// it "codex", and the agent type is "cod" — so a controller filtering with
// --provider=codex matched nothing and got available_accounts=0 on a host with
// three healthy Codex seats. All of those spellings now resolve to the same
// key. "openai" stays the canonical value so existing consumers of the
// accounts map keep reading the key they already read.
func canonicalRobotProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "anthropic", "cc":
		return "claude"
	case "gemini", "gmi", "google", "google-ai", "google_gemini", "google-gemini", "antigravity", "agy":
		return "gemini"
	case "openai", "codex", "cod", "chatgpt", "openai-codex", "openai_codex":
		return "openai"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

// canonicalRobotAccountProvider names the caam account pool a provider's
// logins live in. It differs from canonicalRobotProvider for Antigravity
// only: agy counts against the Gemini quota bucket, but caam keeps its logins
// under a separate tool, "agy", with its own credential files (the OAuth
// token under ~/.gemini/antigravity-cli). Activating a gemini profile never
// changes which account agy runs as (#388).
func canonicalRobotAccountProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "antigravity", "agy":
		return "agy"
	default:
		return canonicalRobotProvider(provider)
	}
}

// validateRobotAccountProvider resolves an account-surface provider argument
// (switch, list, status) to its caam account pool.
func validateRobotAccountProvider(provider string) (string, error) {
	trimmed := strings.TrimSpace(provider)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("invalid provider %q: must not begin with '-'", provider)
	}
	canonical := canonicalRobotAccountProvider(trimmed)
	switch canonical {
	case "claude", "openai", "gemini", "agy":
		return canonical, nil
	default:
		return "", fmt.Errorf("unsupported provider %q (supported: claude, openai, gemini, agy)", provider)
	}
}

func quotaLookupProvider(provider string) string {
	switch canonicalRobotProvider(provider) {
	case "claude":
		return "anthropic"
	default:
		return canonicalRobotProvider(provider)
	}
}

// cautQuotaRefreshTimeout bounds the caut read a quota query may trigger.
const cautQuotaRefreshTimeout = 25 * time.Second

// refreshCautQuotaCache refills caut's usage cache when it is stale, so quota
// queries report what caut measures instead of an empty cache.
func refreshCautQuotaCache(poller *caut.UsagePoller) {
	ctx, cancel := context.WithTimeout(context.Background(), cautQuotaRefreshTimeout)
	defer cancel()
	poller.RefreshIfStale(ctx, caut.MaxAge)
}

// GetQuotaStatus returns quota status information.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetQuotaStatus() (*QuotaStatusOutput, error) {
	return GetQuotaStatusForProject("")
}

// GetQuotaStatusForProject returns quota status information with rate-limit
// tracker overlays loaded from projectDir (or the current working directory when empty).
func GetQuotaStatusForProject(projectDir string) (*QuotaStatusOutput, error) {
	quotaInfo, _, cacheErr := collectQuotaInfo(projectDir, true)
	if cacheErr != nil {
		output := &QuotaStatusOutput{
			RobotResponse: NewErrorResponse(cacheErr, ErrCodeInternalError, "caut polling error - data may be stale"),
			Quota:         quotaInfo,
		}
		// Still include the data even with error
		output.Success = true // Partial success
		return output, nil
	}

	return &QuotaStatusOutput{
		RobotResponse: NewRobotResponse(true),
		Quota:         quotaInfo,
	}, nil
}

// collectQuotaInfo is the one quota read behind --robot-quota-status and the
// runtime projection's quota rows: caut's usage cache (refilled when stale),
// caut's provider details, optionally caam's live subscription windows, and
// the project's rate-limit tracker overlay. The error is caut's last polling
// error; the data it accompanies is still the best available reading.
//
// cautMeasured names the providers whose usage percent caut actually
// reported (an account-wide window, the binding one; a one-model window such
// as gemini's Flash-Lite bucket is not the account's reading). Elsewhere
// a zero percent means no reading, and such a provider is graded "unknown",
// never "ok". It does not cover percentages the caam overlay fills in.
//
// Its budgets are its own, never a caller's deadline: the caut refill and
// availability probe write process-wide caches, and a read cut short by an
// impatient caller would be recorded there as caut's own failure. Callers
// that must answer sooner wait on it instead (quotaProjectionAdapter).
//
// liveSeatWindows runs `caam limits`, which reaches provider APIs and may take
// most of a minute (caam allows itself 60s). Interactive quota queries pay
// that; the projection refresh, which runs before robot commands on a 10s
// budget, does not.
func collectQuotaInfo(projectDir string, liveSeatWindows bool) (info QuotaInfo, cautMeasured map[string]bool, err error) {
	poller := caut.GetGlobalPoller()
	refreshCautQuotaCache(poller)
	cache := poller.GetCache()

	snap := cache.Snapshot()

	// Check if caut is available
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	adapter := tools.NewCautAdapter()
	available := adapter.IsAvailable(ctx)

	quotaInfo := QuotaInfo{
		LastUpdated:   FormatTimestamp(snap.LastUpdated),
		CacheUpdates:  cache.GetUpdateCount(),
		CautAvailable: available,
		Providers:     make(map[string]ProviderQuota),
	}
	cautMeasured = make(map[string]bool)

	// Get cached status
	status := snap.Status
	if status != nil {
		quotaInfo.TotalCostToday = status.TotalSpend

		// Check for warnings/critical based on overall quota
		if status.QuotaPercent >= 95.0 {
			quotaInfo.HasCritical = true
		} else if status.QuotaPercent >= 80.0 {
			quotaInfo.HasWarning = true
		}

		// Add per-provider quota info from status
		for _, p := range status.Providers {
			if !p.Enabled {
				continue
			}
			providerName := canonicalRobotProvider(p.Name)
			providerQuota := ProviderQuota{Status: quotaStatusUnknown}
			if p.HasQuota {
				cautMeasured[providerName] = true
				providerQuota.UsagePercent = p.QuotaUsed
				providerQuota.Status = getQuotaStatus(p.QuotaUsed)
			}

			quotaInfo.Providers[providerName] = providerQuota

			// Track warning/critical at provider level
			if p.QuotaUsed >= 95.0 {
				quotaInfo.HasCritical = true
			} else if p.QuotaUsed >= 80.0 {
				quotaInfo.HasWarning = true
			}
		}
	}

	// Merge rate-window and identity details captured from caut payloads
	for _, detail := range snap.ProviderDetails {
		providerName := canonicalRobotProvider(detail.Provider)
		providerQuota, exists := quotaInfo.Providers[providerName]
		if !exists {
			providerQuota = ProviderQuota{Status: quotaStatusUnknown}
		}
		applyCautProviderDetail(&providerQuota, detail)
		if detail.RateLimited {
			quotaInfo.HasCritical = true
		}
		quotaInfo.Providers[providerName] = providerQuota
	}

	// Add usage data from cache
	for _, usage := range snap.Usage {
		providerName := canonicalRobotProvider(usage.Provider)
		providerQuota, exists := quotaInfo.Providers[providerName]
		if !exists {
			providerQuota = ProviderQuota{Status: quotaStatusUnknown}
		}

		providerQuota.RequestsUsed = usage.RequestCount
		providerQuota.TokensUsed = usage.TokensIn + usage.TokensOut
		providerQuota.CostUSD = usage.Cost

		quotaInfo.Providers[providerName] = providerQuota
	}

	// Overlay CAAM's live subscription windows (ntm#319).
	//
	// Everything above reads only caut's poller cache, which covers API-key
	// spend. A subscription seat (Claude Max, ChatGPT Pro) has no caut usage
	// row at all, so on a host where `caam limits` answers happily this
	// surface still reported providers:{} — the controller could see
	// caut_available:true and conclude there were no windows to respect.
	// caut's numbers stay authoritative where it has them; caam only fills
	// what caut left blank.
	//
	// Deliberately NOT the ctx above: that one is a 5-second budget for a
	// local availability probe, while `caam limits` queries provider APIs and
	// caam allows itself 60s for them. Inheriting the 5s would make every
	// overlay call time out and the fix silently do nothing in production
	// while stubbed tests still passed.
	if liveSeatWindows {
		limitsCtx, limitsCancel := context.WithTimeout(context.Background(), caamLimitsOverlayTimeout)
		defer limitsCancel()
		applyLiveProviderQuota(limitsCtx, &quotaInfo)
	}

	overlayDir := strings.TrimSpace(projectDir)
	if overlayDir == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			overlayDir = wd
		}
	}
	if overlayDir != "" {
		applyRateLimitTrackerOverlay(overlayDir, &quotaInfo)
	}

	// Check for cache errors
	if errTime, err := cache.GetLastError(); err != nil && !errTime.IsZero() {
		return quotaInfo, cautMeasured, err
	}
	return quotaInfo, cautMeasured, nil
}

// caamLimitsOverlayTimeout bounds the live-window overlay on the robot status
// surfaces. `caam limits` reaches provider APIs and caam allows itself 60s for
// them, so the budget has to be generous — but these are interactive robot
// commands, so it is not caam's full 75s ceiling either. Exceeding it is
// reported as an unreadable pool, never as a healthy one.
const caamLimitsOverlayTimeout = 30 * time.Second

// quotaStatusLimitsProviders are the providers whose subscription windows caam
// can read. Kept explicit so the overlay never shells out for a provider caam
// would reject.
var quotaStatusLimitsProviders = []string{"claude", "openai"}

// quotaStatusLimitsProbe reads one provider's ranked live quota. It is a
// variable so tests can supply a pool without a caam binary or credentials.
var quotaStatusLimitsProbe = func(ctx context.Context, provider string) (*tools.CAAMLimitsResult, error) {
	return tools.NewCAAMAdapter().Limits(ctx, tools.CAAMLimitsOptions{
		Provider: provider,
		Rank:     tools.CAAMRankEarliestResetHeadroom,
	})
}

// applyLiveProviderQuota merges CAAM's subscription windows into the quota
// map. It reports the worst-off eligible seat per provider — the binding
// constraint on new work — and never overwrites a figure caut already
// supplied.
func applyLiveProviderQuota(ctx context.Context, quotaInfo *QuotaInfo) {
	if quotaInfo == nil {
		return
	}
	if quotaInfo.Providers == nil {
		quotaInfo.Providers = make(map[string]ProviderQuota)
	}

	for _, provider := range quotaStatusLimitsProviders {
		applyLiveProviderQuotaFor(ctx, quotaInfo, provider)
	}
}

// applyLiveProviderQuotaFor merges one caam-readable provider's subscription
// windows into quotaInfo; see applyLiveProviderQuota.
func applyLiveProviderQuotaFor(ctx context.Context, quotaInfo *QuotaInfo, provider string) {
	if quotaInfo.Providers == nil {
		quotaInfo.Providers = make(map[string]ProviderQuota)
	}
	result, err := quotaStatusLimitsProbe(ctx, provider)
	if err != nil && result == nil {
		// Nothing readable for this provider. Silence here is correct:
		// most hosts have no caam seats at all, and an error row per
		// provider would make a normal install look broken.
		// --robot-account-status carries the per-provider limits_error for
		// operators who do use caam.
		return
	}
	if result == nil || len(result.Profiles) == 0 {
		return
	}

	// The seat that governs new work: caam's top-ranked eligible profile,
	// falling back to the highest utilization on record when nothing is
	// eligible, because "every seat is at its cap" is the single most
	// important thing this surface can report.
	var governing *tools.CAAMRankedProfile
	for i := range result.Profiles {
		p := &result.Profiles[i]
		if p.Eligible && p.Rank == 1 {
			governing = p
			break
		}
	}
	if governing == nil {
		for i := range result.Profiles {
			p := &result.Profiles[i]
			if governing == nil || p.UsedPercent > governing.UsedPercent {
				governing = p
			}
		}
	}
	if governing == nil {
		return
	}

	key := canonicalRobotProvider(provider)
	quota, exists := quotaInfo.Providers[key]
	// caut owns the number when it measured one, including a measured 0%;
	// caam fills only a provider caut did not measure (absent, or graded
	// unknown).
	if !exists || quota.Status == quotaStatusUnknown {
		quota.UsagePercent = float64(governing.UsedPercent)
		quota.Status = getQuotaStatus(quota.UsagePercent)
	}
	if quota.ResetAt == "" && governing.ResetsAt != nil {
		quota.ResetAt = FormatTimestamp(*governing.ResetsAt)
	}
	quotaInfo.Providers[key] = quota

	if quota.UsagePercent >= 95.0 {
		quotaInfo.HasCritical = true
	} else if quota.UsagePercent >= 80.0 {
		quotaInfo.HasWarning = true
	}
}

// PrintQuotaStatus handles the --robot-quota-status command.
// This is a thin wrapper around GetQuotaStatus() for CLI output.
func PrintQuotaStatus() error {
	output, err := GetQuotaStatus()
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot quota status failed")
}

// GetQuotaCheck returns quota check for a specific provider.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetQuotaCheck(provider string) (*QuotaCheckOutput, error) {
	return GetQuotaCheckForProject(provider, "")
}

// GetQuotaCheckForProject returns quota check for a specific provider with
// rate-limit tracker overlays loaded from projectDir (or CWD when empty).
func GetQuotaCheckForProject(provider, projectDir string) (*QuotaCheckOutput, error) {
	if provider == "" {
		return &QuotaCheckOutput{
			RobotResponse: NewErrorResponse(
				nil,
				ErrCodeInvalidFlag,
				"Specify a provider with --provider=<name> (alias: --quota-check-provider)",
			),
			Provider: provider,
		}, nil
	}
	switch canonical := agent.AgentType(strings.TrimSpace(provider)).Canonical(); canonical {
	case agent.AgentTypeOmp, agent.AgentTypePi:
		// omp and pi are harnesses over arbitrary providers with no quota API;
		// say so (exit 2, skip gracefully) instead of "provider not found".
		unsupportedHint := quota.OmpQuotaUnsupported
		if canonical == agent.AgentTypePi {
			unsupportedHint = quota.PiQuotaUnsupported
		}
		return &QuotaCheckOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("%s exposes no quota API", canonical),
				ErrCodeNotImplemented,
				fmt.Sprintf("%s: %s", canonical, unsupportedHint),
			),
			Provider: string(canonical),
			Quota:    ProviderQuota{Status: "unsupported"},
		}, nil
	}
	canonicalProvider := canonicalRobotProvider(provider)
	lookupProvider := quotaLookupProvider(provider)

	// caut's cache first: usage counters, then its quota percentage.
	poller := caut.GetGlobalPoller()
	refreshCautQuotaCache(poller)
	cache := poller.GetCache()
	info := QuotaInfo{Providers: make(map[string]ProviderQuota)}
	if usage := cache.GetUsage(lookupProvider); usage != nil {
		info.Providers[canonicalProvider] = ProviderQuota{
			RequestsUsed: usage.RequestCount,
			TokensUsed:   usage.TokensIn + usage.TokensOut,
			CostUSD:      usage.Cost,
			Status:       quotaStatusUnknown,
		}
	}
	if status := cache.GetStatus(); status != nil {
		for _, p := range status.Providers {
			if quotaLookupProvider(p.Name) == lookupProvider {
				quota, exists := info.Providers[canonicalProvider]
				if !exists {
					quota.Status = quotaStatusUnknown
				}
				if p.HasQuota {
					quota.UsagePercent = p.QuotaUsed
					quota.Status = getQuotaStatus(p.QuotaUsed)
				}
				info.Providers[canonicalProvider] = quota
				break
			}
		}
	}
	for _, detail := range cache.GetProviderDetails() {
		if canonicalRobotProvider(detail.Provider) == canonicalProvider {
			pq, exists := info.Providers[canonicalProvider]
			if !exists {
				pq = ProviderQuota{Status: quotaStatusUnknown}
			}
			applyCautProviderDetail(&pq, detail)
			info.Providers[canonicalProvider] = pq
			break
		}
	}

	// Then the same CAAM subscription-window overlay --robot-quota-status
	// applies (ntm#319), for this provider only: a seat that status lists
	// must not be "not found" here.
	for _, limitsProvider := range quotaStatusLimitsProviders {
		if canonicalRobotProvider(limitsProvider) != canonicalProvider {
			continue
		}
		limitsCtx, limitsCancel := context.WithTimeout(context.Background(), caamLimitsOverlayTimeout)
		applyLiveProviderQuotaFor(limitsCtx, &info, limitsProvider)
		limitsCancel()
	}

	overlayDir := strings.TrimSpace(projectDir)
	if overlayDir == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			overlayDir = wd
		}
	}
	if overlayDir != "" {
		applyRateLimitTrackerOverlay(overlayDir, &info)
	}

	providerQuota, found := info.Providers[canonicalProvider]
	if !found {
		if rl, ok := info.RateLimits[canonicalProvider]; ok && rl.InCooldown {
			rlCopy := rl
			providerQuota = ProviderQuota{
				Status:    "warning",
				RateLimit: &rlCopy,
			}
			found = true
		}
	}
	if !found {
		return &QuotaCheckOutput{
			RobotResponse: NewErrorResponse(
				nil,
				ErrCodeNotFound,
				"No quota data for provider '"+canonicalProvider+"' from caut or caam. Use --robot-quota-status to see available providers.",
			),
			Provider: canonicalProvider,
		}, nil
	}
	return &QuotaCheckOutput{
		RobotResponse: NewRobotResponse(true),
		Provider:      canonicalProvider,
		Quota:         providerQuota,
	}, nil
}

// PrintQuotaCheck handles the --robot-quota-check command.
// This is a thin wrapper around GetQuotaCheck() for CLI output.
func PrintQuotaCheck(provider string) error {
	output, err := GetQuotaCheck(provider)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot quota check failed")
}

// getQuotaStatus returns the status string based on usage percentage
func getQuotaStatus(usagePercent float64) string {
	switch {
	case usagePercent >= 95.0:
		return "critical"
	case usagePercent >= 80.0:
		return "warning"
	default:
		return "ok"
	}
}

func applyCautProviderDetail(pq *ProviderQuota, detail caut.ProviderDetail) {
	if pq == nil {
		return
	}
	if detail.AccountEmail != "" {
		pq.AccountEmail = detail.AccountEmail
	}
	if detail.WindowLabel != "" {
		pq.WindowLabel = detail.WindowLabel
	}
	if detail.WindowMinutes > 0 {
		pq.WindowMinutes = detail.WindowMinutes
	}
	if len(detail.ScopedWindows) > 0 {
		pq.ScopedWindows = detail.ScopedWindows
	}
	if detail.HasUsageData {
		pq.HasUsageData = true
	}
	if detail.RateLimited {
		pq.RateLimited = true
		pq.Status = "critical"
	}
	if pq.ResetAt == "" && detail.ResetAt != "" {
		pq.ResetAt = detail.ResetAt
	}
	if pq.ResetDescription == "" && detail.ResetDescription != "" {
		pq.ResetDescription = detail.ResetDescription
	}
}

func applyRateLimitTrackerOverlay(dir string, quotaInfo *QuotaInfo) {
	if quotaInfo == nil || strings.TrimSpace(dir) == "" {
		return
	}
	tracker := ratelimit.NewRateLimitTracker(dir)
	if err := tracker.LoadFromDir(dir); err != nil {
		return
	}
	providers := tracker.GetAllProviders()
	if len(providers) == 0 {
		return
	}
	sort.Strings(providers)
	if quotaInfo.RateLimits == nil {
		quotaInfo.RateLimits = make(map[string]ProviderRateLimitStatus, len(providers))
	}
	for _, provider := range providers {
		state := tracker.GetProviderState(provider)
		if state == nil {
			continue
		}
		inCooldown := tracker.IsInCooldown(provider)
		remaining := tracker.CooldownRemaining(provider)
		events := tracker.GetRecentEvents(provider, 5)
		rlStatus := ProviderRateLimitStatus{
			InCooldown:         inCooldown,
			CooldownRemainingS: int(remaining.Round(time.Second).Seconds()),
			CurrentDelayMs:     state.CurrentDelay.Milliseconds(),
			TotalRateLimits:    state.TotalRateLimits,
			TotalSuccesses:     state.TotalSuccesses,
			RecentEvents:       events,
		}
		if !state.LastRateLimit.IsZero() {
			rlStatus.LastRateLimit = FormatTimestamp(state.LastRateLimit)
		}
		key := canonicalRobotProvider(provider)
		quotaInfo.RateLimits[key] = rlStatus
		if inCooldown {
			quotaInfo.HasWarning = true
		}
		if pq, exists := quotaInfo.Providers[key]; exists {
			rlCopy := rlStatus
			pq.RateLimit = &rlCopy
			// An active cooldown is a measured warning, whether or not a
			// usage percentage was read.
			if inCooldown && (pq.Status == "ok" || pq.Status == quotaStatusUnknown) {
				pq.Status = "warning"
			}
			quotaInfo.Providers[key] = pq
		}
	}
}

// quotaProjectionAdapter feeds the runtime projection's quota rows (the
// snapshot's quota section, --robot-inspect-quota) from the read
// --robot-quota-status serves. Before it, those rows had no producer and both
// surfaces were always empty.
type quotaProjectionAdapter struct {
	projectDir string
}

// newQuotaProjectionAdapter returns nil when caut is not installed. The
// refresh then has no quota source it can afford to poll (caam's live windows
// are left to --robot-quota-status, see collectQuotaInfo), and an adapter that
// could only fail would mark every quota-less host degraded.
func newQuotaProjectionAdapter(projectDir string) *quotaProjectionAdapter {
	if _, installed := tools.NewCautAdapter().Detect(); !installed {
		return nil
	}
	return &quotaProjectionAdapter{projectDir: projectDir}
}

// Name keys the adapter's source health; "caut" is the source the degraded
// feature map ties to quota_status and account_rotation.
func (a *quotaProjectionAdapter) Name() string {
	return "caut"
}

// Available reports whether a collection can run; caut's presence was
// established when the adapter was built.
func (a *quotaProjectionAdapter) Available(ctx context.Context) bool {
	return ctx == nil || ctx.Err() == nil
}

// Collect reads quota through collectQuotaInfo, without caam's live windows.
// That read keeps its own budgets; when ctx ends first the adapter reports
// the deadline and the read completes in the background, leaving its result
// in caut's cache for the next refresh.
func (a *quotaProjectionAdapter) Collect(ctx context.Context) (*adapters.SignalBatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	type reading struct {
		info     QuotaInfo
		measured map[string]bool
		err      error
	}
	done := make(chan reading, 1)
	go func() {
		info, measured, err := collectQuotaInfo(a.projectDir, false)
		done <- reading{info: info, measured: measured, err: err}
	}()
	select {
	case got := <-done:
		batch := &adapters.SignalBatch{
			Source:      a.Name(),
			CollectedAt: time.Now(),
			Quota:       quotaSectionFromInfo(got.info, got.measured),
		}
		if got.err != nil {
			return batch, fmt.Errorf("caut quota read: %w", got.err)
		}
		return batch, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("collect quota: %w", ctx.Err())
	}
}

// quotaSectionFromInfo maps the per-provider quota reading onto projection
// accounts. The reading is per provider, so each provider is one account,
// named by caut's account email when caut reports one and by the provider
// otherwise (--robot-inspect-quota=claude/claude). Only a percentage caut
// measured is projected as known (see collectQuotaInfo).
func quotaSectionFromInfo(info QuotaInfo, measured map[string]bool) *adapters.QuotaSection {
	section := &adapters.QuotaSection{Accounts: []adapters.AccountQuota{}}
	for _, provider := range sortedMapKeys(info.Providers) {
		pq := info.Providers[provider]
		account := adapters.AccountQuota{
			ID:            robotFirstNonEmpty(pq.AccountEmail, provider),
			Provider:      provider,
			TokensUsed:    pq.TokensUsed,
			TokensLimit:   pq.TokensLimit,
			RequestsUsed:  pq.RequestsUsed,
			RequestsLimit: pq.RequestsLimit,
			CostUSD:       pq.CostUSD,
			ResetAt:       pq.ResetAt,
		}
		// Without any measured window caut leaves the percentage at zero;
		// that is no reading, not an idle account.
		if measured[provider] {
			pct := pq.UsagePercent
			account.UsagePercent = &pct
		}
		account.Status, account.ReasonCode = quotaAccountState(pq, account.UsagePercent != nil)
		section.Accounts = append(section.Accounts, account)
	}
	section.Available = len(section.Accounts) > 0
	if !section.Available {
		section.Reason = "caut reported no provider quota"
	}
	section.Summary = snapshotQuotaSummary(section.Accounts)
	return section
}

// quotaAccountState grades one provider reading in the projection's quota
// vocabulary. Only a measured percentage can make it critical or exceeded,
// and only a measured one can call it ok: without one the quota is
// unavailable, whatever the provider's status field defaulted to.
func quotaAccountState(pq ProviderQuota, usageKnown bool) (string, adapters.ReasonCode) {
	switch {
	case usageKnown && pq.UsagePercent >= 100:
		return "exceeded", adapters.ReasonQuotaExceededTokens
	case pq.RateLimited || (usageKnown && pq.UsagePercent >= 95):
		return "critical", adapters.ReasonQuotaCriticalTokens
	case usageKnown && pq.UsagePercent >= 80:
		return "warning", adapters.ReasonQuotaWarningTokens
	case pq.RateLimit != nil && pq.RateLimit.InCooldown:
		return "warning", adapters.ReasonQuotaWarningRateLimit
	case !usageKnown:
		return "warning", adapters.ReasonQuotaUnavailable
	default:
		return "ok", adapters.ReasonQuotaOK
	}
}
