package caut

import (
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// Response is caut's robot-output envelope. The field names follow caut's
// published contract (schemas/caut-v1.schema.json in coding_agent_usage_tracker):
// camelCase keys, and `data` is the array of provider payloads itself.
type Response struct {
	SchemaVersion string            `json:"schemaVersion"` // "caut.v1"
	GeneratedAt   string            `json:"generatedAt"`
	Command       string            `json:"command"` // "usage"
	Data          []ProviderPayload `json:"data"`
	Errors        []string          `json:"errors"`
}

// ProviderPayload contains usage data for one provider
type ProviderPayload struct {
	Provider string        `json:"provider"`
	Account  *string       `json:"account,omitempty"`
	Source   string        `json:"source"` // "web", "cli", "oauth", ...
	Status   *StatusInfo   `json:"status,omitempty"`
	Usage    UsageSnapshot `json:"usage"`
}

// StatusInfo is the provider's status-page reading. Indicator is the
// statuspage.io grade: none, minor, major, critical, maintenance or unknown.
type StatusInfo struct {
	Indicator   string  `json:"indicator"`
	Description *string `json:"description,omitempty"`
	URL         string  `json:"url,omitempty"`
}

// Operational reports whether the status page shows the provider working:
// no incident, or only a minor one.
func (s *StatusInfo) Operational() bool {
	switch strings.ToLower(strings.TrimSpace(s.Indicator)) {
	case "major", "critical":
		return false
	default:
		return true
	}
}

// UsageSnapshot contains rate window information
type UsageSnapshot struct {
	PrimaryRateWindow   *RateWindow `json:"primary,omitempty"`
	SecondaryRateWindow *RateWindow `json:"secondary,omitempty"`
	TertiaryRateWindow  *RateWindow `json:"tertiary,omitempty"`
	Identity            *Identity   `json:"identity,omitempty"`
}

// RateWindow describes a usage rate limiting window
type RateWindow struct {
	UsedPercent      *float64   `json:"usedPercent,omitempty"`
	WindowMinutes    *int       `json:"windowMinutes,omitempty"`
	ResetsAt         *time.Time `json:"resetsAt,omitempty"`
	ResetDescription *string    `json:"resetDescription,omitempty"`
}

// Identity contains account information
type Identity struct {
	AccountEmail *string `json:"accountEmail,omitempty"`
}

// UsageResult is the processed result for NTM consumption
type UsageResult struct {
	SchemaVersion string
	Payloads      []ProviderPayload
	Errors        []string
	FetchedAt     time.Time
}

// QuotaWindow returns the window that binds the provider's account: the
// most-used of the account-wide windows caut measured for it. A weekly cap at
// 98% binds while the session window is idle, and an account caut reports with
// only a weekly window still has a reading. Ties keep the earlier window. Nil
// when no account-wide window carries a used percentage.
//
// Which slots are account-wide depends on the provider, because caut fills
// primary/secondary/tertiary per provider (coding_agent_usage_tracker:
// Provider::session_label/weekly_label/tertiary_label, and each provider's
// normalizer):
//
//   - claude: primary is the 5-hour session and secondary the 7-day window over
//     all models. tertiary is the 7-day Opus (else Sonnet) allowance, which
//     limits one model, not the account.
//   - codex: primary is the 5-hour session and secondary the weekly window;
//     caut moves a weekly-only reading into secondary. No tertiary.
//   - cursor: primary is the plan total. secondary and tertiary are its Auto
//     and API slices, which the total already counts.
//   - gemini: every slot is one model family's bucket (primary Pro, secondary
//     Flash, tertiary Flash-Lite); no window covers the account. The reading
//     is Pro's, the family NTM's gemini agents run (models.default_gemini).
//     A spent Flash-Lite bucket does not stop a Pro agent.
//   - any other provider: primary, the slot every caut provider fills first.
//
// caut's forecasts draw the same line: of these four providers only claude's
// and codex's secondary is forecast as an account-wide allowance
// (forecast_account_secondary), and gemini's slots as per-model summaries.
func (p *ProviderPayload) QuotaWindow() *RateWindow {
	var binding *RateWindow
	for _, window := range p.accountWindows() {
		if window == nil || window.UsedPercent == nil {
			continue
		}
		if binding == nil || *window.UsedPercent > *binding.UsedPercent {
			binding = window
		}
	}
	return binding
}

// accountWindows lists, in slot order, the windows caut fills for p.Provider
// that limit the account as a whole. See QuotaWindow.
func (p *ProviderPayload) accountWindows() []*RateWindow {
	switch strings.ToLower(strings.TrimSpace(p.Provider)) {
	case "claude", "codex":
		return []*RateWindow{p.Usage.PrimaryRateWindow, p.Usage.SecondaryRateWindow}
	default: // gemini (Pro), cursor (plan total), and providers NTM does not query
		return []*RateWindow{p.Usage.PrimaryRateWindow}
	}
}

// GetResetTime returns when the binding window (QuotaWindow) resets: nil when
// no account-wide window was measured or caut gave no reset time.
func (p *ProviderPayload) GetResetTime() *time.Time {
	if window := p.QuotaWindow(); window != nil {
		return window.ResetsAt
	}
	return nil
}

// UsedPercent returns the binding window's (QuotaWindow) used percentage, nil
// when caut measured no account-wide window. A primary-only reading saw no
// usage at all for a codex account at 98% of its weekly cap with no session
// window, so agent health and the monitor never flagged it.
func (p *ProviderPayload) UsedPercent() *float64 {
	if window := p.QuotaWindow(); window != nil {
		return window.UsedPercent
	}
	return nil
}

// GetResetDescription returns caut's human-readable reset description for the
// primary window (agent health reports that window as primary_window).
func (p *ProviderPayload) GetResetDescription() string {
	if p.Usage.PrimaryRateWindow == nil || p.Usage.PrimaryRateWindow.ResetDescription == nil {
		return ""
	}
	return *p.Usage.PrimaryRateWindow.ResetDescription
}

// GetAccountEmail returns the account email if available
func (p *ProviderPayload) GetAccountEmail() string {
	if p.Usage.Identity == nil || p.Usage.Identity.AccountEmail == nil {
		return ""
	}
	return *p.Usage.Identity.AccountEmail
}

// HasUsageData returns true if the payload contains any usage data
func (p *ProviderPayload) HasUsageData() bool {
	return p.Usage.PrimaryRateWindow != nil ||
		p.Usage.SecondaryRateWindow != nil ||
		p.Usage.TertiaryRateWindow != nil
}

// IsOperational returns true if the provider status indicates it's operational
func (p *ProviderPayload) IsOperational() bool {
	if p.Status == nil {
		return true // Assume operational if no status
	}
	return p.Status.Operational()
}

// AgentTypeToProvider maps NTM agent type to caut provider
func AgentTypeToProvider(agentType string) string {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return "claude"
	case agent.AgentTypeCodex:
		return "codex"
	case agent.AgentTypeGemini, agent.AgentTypeAntigravity:
		// agy (Antigravity) shares Google's auth/quota with Gemini, so for
		// provider/auth identity it reuses the gemini bucket.
		return "gemini"
	case agent.AgentTypeCursor:
		return "cursor"
	default:
		// caut has no windsurf or aider provider; asking for one is an
		// invalid-provider error, not usage data.
		return ""
	}
}

// SupportedProviders returns the caut providers NTM agents map to.
func SupportedProviders() []string {
	return []string{"claude", "codex", "gemini", "cursor"}
}
