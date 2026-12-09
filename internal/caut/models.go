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
	// Scoped is caut's list of model-scoped quotas (see ScopedWindow).
	Scoped   []ScopedWindow `json:"scoped,omitempty"`
	Identity *Identity      `json:"identity,omitempty"`
}

// ScopedWindow is one entry of caut's `scoped` list (UsageSnapshot::scoped,
// ScopedWindow in coding_agent_usage_tracker src/core/models.rs): an
// allowance that binds one model rather than the account as a whole, such as
// claude's weekly Opus, Sonnet or Fable allowance, each gemini model's bucket
// or a codex add-on model (Spark); caut also files cursor's shared team pool
// here. It can be spent while the account's windows are idle.
//
// One entry is not model-scoped: caut lists every gemini quota bucket here,
// and labels a bucket that names no model "All models" (providers/gemini
// normalize_quota). That bucket covers every model and fills no slot, so NTM
// reads it as an account-wide window (AccountWide).
type ScopedWindow struct {
	// Label is the model the quota is scoped to, as caut labels it ("Opus",
	// "Fable", "gemini-2.5-flash-lite", "Codex Spark Weekly", "Team pool").
	Label string `json:"label"`
	// Kind is the provider's name for the window: weekly_scoped (claude),
	// REQUESTS or INPUT_TOKENS (gemini), shared_pool (cursor).
	Kind string `json:"kind,omitempty"`
	// Severity is the provider's own grade: normal, warning or critical.
	Severity string `json:"severity,omitempty"`
	// IsActive marks the window the provider says binds the account now.
	IsActive bool       `json:"isActive,omitempty"`
	Window   RateWindow `json:"window"`
}

// cautAllModelsLabel is the label caut gives a scoped entry that names no
// model: a gemini quota bucket without a modelId (providers/gemini
// normalize_quota). claude's account-wide limits[] entries never reach the
// scoped list; caut moves them into the session and weekly slots.
const cautAllModelsLabel = "All models"

// accountWide reports whether s limits the account as a whole rather than
// one model: caut's "All models" entry.
func (s *ScopedWindow) accountWide() bool {
	return strings.EqualFold(strings.TrimSpace(s.Label), cautAllModelsLabel)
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
// normalizer). A scoped entry caut labels "All models" (a gemini bucket that
// names no model) covers the account too and competes with the slots
// (ScopedWindow.accountWide):
//
//   - claude: primary is the 5-hour session and secondary the 7-day window over
//     all models. tertiary is the 7-day Opus (else Sonnet) allowance, which
//     limits one model, not the account.
//   - codex: primary is the 5-hour session and secondary the weekly window;
//     caut moves a weekly-only reading into secondary. No tertiary.
//   - cursor: primary is the plan total. secondary and tertiary are its Auto
//     and API slices, which the total already counts.
//   - gemini: every slot is one model family's bucket (primary Pro, secondary
//     Flash, tertiary Flash-Lite). The reading is Pro's, the family NTM's
//     gemini agents run (models.default_gemini), or the "All models" bucket's
//     when that is more used. A spent Flash-Lite bucket does not stop a Pro
//     agent.
//   - any other provider: primary, the slot every caut provider fills first.
//
// caut's forecasts draw the same line: of these four providers only claude's
// and codex's secondary is forecast as an account-wide allowance
// (forecast_account_secondary), and gemini's slots as per-model summaries.
func (p *ProviderPayload) QuotaWindow() *RateWindow {
	if binding := p.BindingWindow(); binding != nil {
		return binding.Window
	}
	return nil
}

// NamedWindow is one of a provider's rate windows with caut's name for it.
type NamedWindow struct {
	// Label is caut's name for the window: its slot's label for the provider
	// ("Session", "Weekly", "Pro", "Flash Lite", "Opus/Sonnet"; see
	// windowSlotLabel), or a scoped window's own label ("Opus", "Fable").
	Label string
	// Kind, Severity and IsActive are a scoped window's (ScopedWindow).
	Kind     string
	Severity string
	IsActive bool
	Window   *RateWindow
}

// BindingWindow is the window QuotaWindow reads, named as caut names it (its
// slot's label, or "All models"): the window an account-level quota reading
// (agent health's score, the quota percentage, rate_limited) is based on. Nil
// when caut measured no account-wide window.
func (p *ProviderPayload) BindingWindow() *NamedWindow {
	var binding *NamedWindow
	consider := func(window NamedWindow) {
		if window.Window == nil || window.Window.UsedPercent == nil {
			return
		}
		if binding == nil || *window.Window.UsedPercent > *binding.Window.UsedPercent {
			binding = &window
		}
	}
	slots := p.slotWindows()
	for _, window := range slots[:p.accountWindowCount()] {
		consider(window)
	}
	for i := range p.Usage.Scoped {
		if p.Usage.Scoped[i].accountWide() {
			consider(p.scopedWindow(i))
		}
	}
	return binding
}

// scopedWindow names caut's scoped entry i by its own label.
func (p *ProviderPayload) scopedWindow(i int) NamedWindow {
	scoped := &p.Usage.Scoped[i]
	return NamedWindow{
		Label:    strings.TrimSpace(scoped.Label),
		Kind:     strings.TrimSpace(scoped.Kind),
		Severity: strings.TrimSpace(scoped.Severity),
		IsActive: scoped.IsActive,
		Window:   &scoped.Window,
	}
}

// accountWindowCount is how many of p's slot windows, in slot order, limit
// the account as a whole: primary and secondary for claude and codex, the
// primary for everyone else (gemini's Pro, cursor's plan total, and the
// providers NTM does not query). See QuotaWindow.
func (p *ProviderPayload) accountWindowCount() int {
	switch p.providerKey() {
	case "claude", "codex":
		return 2
	default:
		return 1
	}
}

func (p *ProviderPayload) providerKey() string {
	return strings.ToLower(strings.TrimSpace(p.Provider))
}

// slotWindows returns p's primary, secondary and tertiary windows, each
// named by windowSlotLabel.
func (p *ProviderPayload) slotWindows() [3]NamedWindow {
	var slots [3]NamedWindow
	for i, window := range []*RateWindow{p.Usage.PrimaryRateWindow, p.Usage.SecondaryRateWindow, p.Usage.TertiaryRateWindow} {
		slots[i] = NamedWindow{Label: windowSlotLabel(p.providerKey(), i), Window: window}
	}
	return slots
}

// cautSlotLabels is caut's name for each slot (primary, secondary, tertiary)
// of the providers NTM queries (SupportedProviders), from
// coding_agent_usage_tracker src/core/provider.rs: Provider::session_label,
// weekly_label and tertiary_label. codex has no tertiary.
var cautSlotLabels = map[string][3]string{
	"claude": {"Session", "Weekly", "Opus/Sonnet"},
	"codex":  {"Session", "Weekly", ""},
	"gemini": {"Pro", "Flash", "Flash Lite"},
	"cursor": {"Total", "Cursor", "Third Party"},
}

// windowSlotLabel is caut's name for slot (0 primary, 1 secondary, 2
// tertiary) of provider's usage (cautSlotLabels). Other providers, and a
// slot caut does not name, get the slot's own name.
func windowSlotLabel(provider string, slot int) string {
	if label := cautSlotLabels[provider][slot]; label != "" {
		return label
	}
	return [3]string{"primary", "secondary", "tertiary"}[slot]
}

// ScopedWindows lists p's model-scoped windows: each binds one model, so none
// is the account's limit, and each is named by the model as caut labels it.
// They are caut's scoped list, in caut's order, without its account-wide
// "All models" entry (BindingWindow reads that one). A caut that reported no
// scoped list still fills the slots that hold one model's allowance, and
// those are listed by caut's slot labels: claude's tertiary (Opus/Sonnet: the
// weekly Opus allowance, else Sonnet's) and gemini's Flash and Flash Lite
// buckets.
//
// The binding window is never listed again here. gemini's Pro bucket is the
// binding window (its slot, or the scoped entry caut copied into that slot),
// so it is left out. A window with no used percentage is no reading and is
// left out too.
func (p *ProviderPayload) ScopedWindows() []NamedWindow {
	binding := p.BindingWindow()
	var candidates []NamedWindow
	if len(p.Usage.Scoped) > 0 {
		for i := range p.Usage.Scoped {
			if !p.Usage.Scoped[i].accountWide() {
				candidates = append(candidates, p.scopedWindow(i))
			}
		}
	} else {
		slots := p.slotWindows()
		switch p.providerKey() {
		case "claude":
			candidates = slots[2:]
		case "gemini":
			candidates = slots[:]
		}
	}
	var out []NamedWindow
	bindingListed := false
	for _, window := range candidates {
		if window.Window == nil || window.Window.UsedPercent == nil {
			continue
		}
		if !bindingListed && p.isBindingSource(window, binding) {
			bindingListed = true
			continue
		}
		out = append(out, window)
	}
	return out
}

// isBindingSource reports whether window, a slot or a model-scoped entry of
// p, is the binding window itself: the same slot, or the gemini bucket caut
// copied into the binding slot. caut fills each gemini slot with a clone of
// the most-used bucket of that model family (providers/gemini
// normalize_quota), so that bucket has the slot's family and the same
// reading and reset. Other providers' scoped entries are allowances of their
// own, even when one reads the same as an account window.
func (p *ProviderPayload) isBindingSource(window NamedWindow, binding *NamedWindow) bool {
	if binding == nil || window.Window == nil || binding.Window == nil {
		return false
	}
	if window.Window == binding.Window {
		return true
	}
	if p.providerKey() != "gemini" {
		return false
	}
	slot := -1
	for i, slotWindow := range []*RateWindow{p.Usage.PrimaryRateWindow, p.Usage.SecondaryRateWindow, p.Usage.TertiaryRateWindow} {
		if slotWindow != nil && slotWindow == binding.Window {
			slot = i
		}
	}
	return slot >= 0 && geminiBucketSlot(window.Label) == slot && sameRateWindow(window.Window, binding.Window)
}

// geminiBucketSlot is the slot caut fills from a gemini bucket labelled
// label (0 Pro, 1 Flash, 2 Flash-Lite), or -1 for none, by caut's own test
// in providers/gemini normalize_quota.
func geminiBucketSlot(label string) int {
	lower := strings.ToLower(label)
	switch {
	case strings.Contains(lower, "flash-lite"):
		return 2
	case strings.Contains(lower, "flash"):
		return 1
	case strings.Contains(lower, "pro"):
		return 0
	default:
		return -1
	}
}

// sameRateWindow reports whether a and b carry the same reading: used
// percentage, window length and reset time.
func sameRateWindow(a, b *RateWindow) bool {
	if (a.UsedPercent == nil) != (b.UsedPercent == nil) || (a.UsedPercent != nil && *a.UsedPercent != *b.UsedPercent) {
		return false
	}
	if (a.WindowMinutes == nil) != (b.WindowMinutes == nil) || (a.WindowMinutes != nil && *a.WindowMinutes != *b.WindowMinutes) {
		return false
	}
	if (a.ResetsAt == nil) != (b.ResetsAt == nil) || (a.ResetsAt != nil && !a.ResetsAt.Equal(*b.ResetsAt)) {
		return false
	}
	return true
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

// HasUsageData reports whether caut reported any quota window for the
// provider, as caut's UsageSnapshot::has_quota does: a slot or a scoped
// entry. A claude account whose usage response lists only its model
// allowances, or a gemini account with only an "All models" bucket, has data
// though no slot is filled.
func (p *ProviderPayload) HasUsageData() bool {
	return p.Usage.PrimaryRateWindow != nil ||
		p.Usage.SecondaryRateWindow != nil ||
		p.Usage.TertiaryRateWindow != nil ||
		len(p.Usage.Scoped) > 0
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
