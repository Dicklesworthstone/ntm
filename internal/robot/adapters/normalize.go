package adapters

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
)

// SignalAdapter normalizes a signal source to projection sections
type SignalAdapter interface {
	// Name returns the adapter identifier
	Name() string

	// Available returns true if the signal source is reachable
	Available(ctx context.Context) bool

	// Collect gathers current signal state. A failed collection reports its
	// error here; the aggregator turns it into the source's health.
	Collect(ctx context.Context) (*SignalBatch, error)
}

// SignalBatch contains normalized signals from a source
type SignalBatch struct {
	Source       string
	CollectedAt  time.Time
	Work         *WorkSection
	Coordination *CoordinationSection
	Quota        *QuotaSection
	Alerts       *AlertsSection
	Health       *SourceHealthSection
}

// AggregatedSignals contains merged signals from all adapters
type AggregatedSignals struct {
	CollectedAt      time.Time
	Work             *WorkSection
	Coordination     *CoordinationSection
	Quota            *QuotaSection
	Alerts           *AlertsSection
	Incidents        []IncidentItem
	Health           *SourceHealthSection
	DegradedFeatures []DegradedFeature
	CollectionErrors []error
}

// QuotaSection normalized quota information
type QuotaSection struct {
	Accounts  []AccountQuota `json:"accounts"`
	Summary   *QuotaSummary  `json:"summary,omitempty"`
	Available bool           `json:"available"`
	Reason    string         `json:"reason,omitempty"`
}

// AccountQuota per-provider quota state
type AccountQuota struct {
	ID            string     `json:"id"`
	Provider      string     `json:"provider"`
	Model         string     `json:"model,omitempty"`
	UsagePercent  *float64   `json:"usage_percent,omitempty"`
	TokensUsed    int64      `json:"tokens_used"`
	TokensLimit   int64      `json:"tokens_limit,omitempty"`
	RequestsUsed  int        `json:"requests_used"`
	RequestsLimit int        `json:"requests_limit,omitempty"`
	CostUSD       float64    `json:"cost_usd,omitempty"`
	Status        string     `json:"status"` // ok, warning, exceeded, suspended
	ReasonCode    ReasonCode `json:"reason_code"`
	ResetAt       string     `json:"reset_at,omitempty"`
	IsActive      bool       `json:"is_active"`
	IsPrimary     bool       `json:"is_primary,omitempty"`
}

// QuotaSummary aggregate quota state
type QuotaSummary struct {
	TotalAccounts         int    `json:"total_accounts"`
	HealthyAccounts       int    `json:"healthy_accounts"`
	WarningAccounts       int    `json:"warning_accounts"`
	ExceededAccounts      int    `json:"exceeded_accounts"`
	LowestTokensRemaining int64  `json:"lowest_tokens_remaining,omitempty"`
	NextReset             string `json:"next_reset,omitempty"`
}

// AlertsSection normalized alerts
type AlertsSection struct {
	Active  []AlertItem    `json:"active"`
	Summary *AlertsSummary `json:"summary,omitempty"`
	// RecentlyCleared names alerts whose absence this collection confirmed:
	// their source was checked and they were not re-detected.
	RecentlyCleared []string `json:"recently_cleared,omitempty"`
	// Coverage is the producing generation's record of which alert sources
	// it checked; nil when no generation completed in this collection.
	Coverage *alerts.Coverage `json:"-"`
}

// AlertItem normalized alert
type AlertItem struct {
	ID          string                 `json:"id"`
	Type        string                 `json:"type"`
	Severity    string                 `json:"severity"`
	Message     string                 `json:"message"`
	Session     string                 `json:"session,omitempty"`
	Pane        string                 `json:"pane,omitempty"`
	Agent       string                 `json:"agent,omitempty"`
	BeadID      string                 `json:"bead_id,omitempty"`
	ReasonCode  ReasonCode             `json:"reason_code"`
	Details     map[string]interface{} `json:"details,omitempty"`
	Count       int                    `json:"count"`
	CreatedAt   string                 `json:"created_at"`
	UpdatedAt   string                 `json:"updated_at"`
	DurationMs  int64                  `json:"duration_ms"`
	AutoClears  bool                   `json:"auto_clears"`
	Dismissable bool                   `json:"dismissable"`
}

// AlertsSummary aggregate alert state
type AlertsSummary struct {
	TotalActive int            `json:"total_active"`
	BySeverity  map[string]int `json:"by_severity"`
	ByType      map[string]int `json:"by_type"`
	OldestAlert string         `json:"oldest_alert,omitempty"`
}

// SourceHealthSection normalized source health
type SourceHealthSection struct {
	Sources  map[string]SourceInfo `json:"sources"`
	Degraded []string              `json:"degraded,omitempty"`
	AllFresh bool                  `json:"all_fresh"`
}

// SourceInfo per-source health state
type SourceInfo struct {
	Name           string     `json:"name"`
	Available      bool       `json:"available"`
	Fresh          bool       `json:"fresh"`
	ReasonCode     ReasonCode `json:"reason_code"`
	AgeMs          int64      `json:"age_ms,omitempty"`
	UpdatedAt      string     `json:"updated_at,omitempty"`
	Degraded       bool       `json:"degraded,omitempty"`
	DegradedSince  string     `json:"degraded_since,omitempty"`
	DegradedReason string     `json:"degraded_reason,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
	RetryingAt     string     `json:"retrying_at,omitempty"`
	// TimedOut marks a source whose collection ran out of its budget this
	// round: it was not refreshed, which is no reading of its health.
	TimedOut bool `json:"-"`
	// Kept marks a source this round reports from a previous round's stored
	// reading rather than its own; the stored reading keeps its own
	// freshness, so the round must not rewrite it.
	Kept bool `json:"-"`
}

// HealthSource represents a source's health state for normalization
type HealthSource struct {
	Available  bool
	Fresh      bool
	LastUpdate *time.Time
	DegradedAt time.Time
	Reason     string
	LastError  string
	// TimedOut: the collection ran out of its budget (SourceInfo.TimedOut).
	TimedOut bool
}

// SourceHealthConfig controls staleness and degradation thresholds
type SourceHealthConfig struct {
	// StaleAfter is how long before collected data is considered stale
	StaleAfter time.Duration
	// DegradedAfter is how long an error state persists before marking degraded
	DegradedAfter time.Duration
}

// DefaultSourceHealthConfig returns conservative defaults for source health
func DefaultSourceHealthConfig() SourceHealthConfig {
	return SourceHealthConfig{
		StaleAfter:    30 * time.Second,
		DegradedAfter: 60 * time.Second,
	}
}

// AdapterResult captures the outcome of an adapter collection for health computation
type AdapterResult struct {
	Name        string
	Available   bool
	CollectedAt time.Time
	Error       error
	Batch       *SignalBatch
}

// ComputeSourceHealth computes deterministic source health from adapter results.
// This is the canonical source of freshness and degradation semantics.
func ComputeSourceHealth(results []AdapterResult, config SourceHealthConfig, now time.Time) *SourceHealthSection {
	sources := make(map[string]HealthSource, len(results))

	for _, r := range results {
		source := HealthSource{
			Available: r.Available && r.Error == nil,
			Fresh:     true,
		}

		// Compute freshness from collection timestamp
		if !r.CollectedAt.IsZero() {
			source.LastUpdate = &r.CollectedAt
			age := now.Sub(r.CollectedAt)
			if age > config.StaleAfter {
				source.Fresh = false
				source.Reason = "stale: " + age.Round(time.Second).String() + " since last collection"
			}
		} else if r.Available {
			// Available but no collection timestamp means first collection pending
			source.Fresh = false
			source.Reason = "awaiting first collection"
		}

		// Handle collection errors
		if r.Error != nil {
			source.Available = false
			source.Fresh = false
			source.LastError = r.Error.Error()
			source.Reason = "collection failed"
			if errors.Is(r.Error, context.DeadlineExceeded) {
				// Its sections were not refreshed this round; whatever a
				// previous round stored keeps its own freshness deadline.
				// So does its health: a stored success still fresh stands
				// (the projection refresh keeps it).
				source.Reason = "collection timed out"
				source.TimedOut = true
			}
			source.DegradedAt = now
		}

		// Handle unavailable sources
		if !r.Available {
			source.Fresh = false
			if source.Reason == "" {
				source.Reason = "source unavailable"
			}
			if source.DegradedAt.IsZero() {
				source.DegradedAt = now
			}
		}

		sources[r.Name] = source
	}

	section := NormalizeHealth(sources)
	// A batch can also observe dependencies (for example, a provider's
	// account service). Keep those individual observations alongside the
	// health of the adapters polled directly in this round.
	for _, result := range results {
		if result.Batch == nil || result.Batch.Health == nil {
			continue
		}
		for name, info := range result.Batch.Health.Sources {
			name = strings.TrimSpace(name)
			if _, observed := section.Sources[name]; observed || name == "" {
				continue
			}
			info.Name = name
			info.Degraded = info.Degraded || !info.Available || !info.Fresh
			section.Sources[name] = info
			if info.Degraded {
				section.AllFresh = false
				section.Degraded = append(section.Degraded, name)
			}
		}
	}
	sort.Strings(section.Degraded)
	return section
}

// DegradedFeature describes a feature that is degraded due to source issues
type DegradedFeature struct {
	Feature       string   `json:"feature"`
	Reason        string   `json:"reason"`
	AffectedBy    []string `json:"affected_by"`
	Severity      string   `json:"severity"` // warning, error
	Actionability string   `json:"actionability"`
}

// ComputeDegradedFeatures determines which features are degraded based on source health.
// This provides actionable guidance about what won't work correctly.
func ComputeDegradedFeatures(health *SourceHealthSection) []DegradedFeature {
	if health == nil || health.AllFresh {
		return nil
	}

	var features []DegradedFeature

	// Map sources to dependent features
	featureDeps := map[string][]string{
		"work_coordination": {"work_section", "coordination_section", "bead_triage"},
		"tmux":              {"session_list", "agent_detection", "pane_output"},
		"caut":              {"quota_status", "account_rotation"},
		"beads":             {"work_section", "bead_triage", "dependency_graph"},
		"mail":              {"coordination_section", "agent_mail_status"},
		"alerts":            {"alerts_section", "incident_detection"},
	}

	affectedFeatures := make(map[string][]string) // feature -> affected sources

	for _, sourceName := range health.Degraded {
		if features, ok := featureDeps[sourceName]; ok {
			for _, feature := range features {
				affectedFeatures[feature] = append(affectedFeatures[feature], sourceName)
			}
		}
	}

	for feature, sources := range affectedFeatures {
		severity := "warning"
		actionability := "background"

		// Escalate if multiple sources affect the same feature
		if len(sources) > 1 {
			severity = "error"
			actionability = "action_required"
		}

		// Escalate for critical features
		switch feature {
		case "session_list", "agent_detection":
			severity = "error"
			actionability = "action_required"
		}

		features = append(features, DegradedFeature{
			Feature:       feature,
			Reason:        "dependent source(s) degraded",
			AffectedBy:    sources,
			Severity:      severity,
			Actionability: actionability,
		})
	}

	return features
}

// FormatTimestamp formats time as RFC3339
func FormatTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// NormalizeHealth transforms health sources to SourceHealthSection
func NormalizeHealth(sources map[string]HealthSource) *SourceHealthSection {
	section := &SourceHealthSection{
		Sources:  make(map[string]SourceInfo),
		Degraded: []string{},
		AllFresh: true,
	}

	for name, source := range sources {
		info := SourceInfo{
			Name:       name,
			Available:  source.Available,
			Fresh:      source.Fresh,
			ReasonCode: computeHealthReasonCode(source),
			TimedOut:   source.TimedOut,
		}

		if source.LastUpdate != nil {
			info.AgeMs = time.Since(*source.LastUpdate).Milliseconds()
			info.UpdatedAt = FormatTimestamp(*source.LastUpdate)
		}

		if !source.Available || !source.Fresh {
			section.AllFresh = false
			info.Degraded = true
			info.DegradedSince = FormatTimestamp(source.DegradedAt)
			info.DegradedReason = source.Reason
			section.Degraded = append(section.Degraded, name)
		}

		if source.LastError != "" {
			info.LastError = source.LastError
		}

		section.Sources[name] = info
	}

	return section
}

func computeHealthReasonCode(source HealthSource) ReasonCode {
	if !source.Available {
		return ReasonHealthSourceUnavailable
	}
	if !source.Fresh {
		return ReasonHealthSourceStale
	}
	if source.Reason != "" {
		return ReasonHealthSourceDegraded
	}
	return ReasonHealthOK
}

// SignalAggregator combines signals from multiple adapters
type SignalAggregator struct {
	adapters      []SignalAdapter
	mu            sync.RWMutex
	cache         map[string]*SignalBatch
	cacheTTL      time.Duration
	healthConfig  SourceHealthConfig
	adapterBudget time.Duration
}

// adapterReturnGrace is how long Collect still waits, once an adapter's
// collection context has ended, for the adapter to return what it has.
const adapterReturnGrace = 250 * time.Millisecond

// NewSignalAggregator creates a new aggregator
func NewSignalAggregator(ttl time.Duration) *SignalAggregator {
	return &SignalAggregator{
		adapters:     make([]SignalAdapter, 0),
		cache:        make(map[string]*SignalBatch),
		cacheTTL:     ttl,
		healthConfig: DefaultSourceHealthConfig(),
	}
}

// RegisterAdapter adds an adapter to the aggregator
func (a *SignalAggregator) RegisterAdapter(adapter SignalAdapter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.adapters = append(a.adapters, adapter)
}

// SetAdapterBudget bounds each adapter's collection: it runs under a context
// that ends after d (or with Collect's own context, if sooner). One slow
// source then costs only its own sections, which ComputeSourceHealth reports
// as timed out, instead of the whole round. Zero leaves only Collect's
// context.
func (a *SignalAggregator) SetAdapterBudget(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.adapterBudget = d
}

// Collect aggregates signals from all adapters and computes deterministic source health
func (a *SignalAggregator) Collect(ctx context.Context) (*AggregatedSignals, error) {
	now := time.Now()
	result := &AggregatedSignals{
		CollectedAt:  now,
		Work:         NewWorkSection(),
		Coordination: NewCoordinationSection(),
		Quota:        &QuotaSection{Accounts: []AccountQuota{}},
		Alerts:       &AlertsSection{Active: []AlertItem{}, Summary: &AlertsSummary{BySeverity: make(map[string]int), ByType: make(map[string]int)}},
		Incidents:    []IncidentItem{},
		Health:       &SourceHealthSection{Sources: make(map[string]SourceInfo)},
	}

	a.mu.RLock()
	adapters := a.adapters
	healthConfig := a.healthConfig
	budget := a.adapterBudget
	a.mu.RUnlock()

	// Collect from all adapters in parallel, capturing results for health computation
	type adapterOutcome struct {
		adapter SignalAdapter
		batch   *SignalBatch
		err     error
	}

	outcomes := make([]adapterOutcome, len(adapters))
	var wg sync.WaitGroup

	for i, adapter := range adapters {
		wg.Add(1)
		go func(idx int, ad SignalAdapter) {
			defer wg.Done()
			collectCtx, cancel := ctx, context.CancelFunc(func() {})
			if budget > 0 {
				collectCtx, cancel = context.WithTimeout(ctx, budget)
			}
			defer cancel()
			done := make(chan adapterOutcome, 1)
			go func() {
				batch, err := ad.Collect(collectCtx)
				done <- adapterOutcome{adapter: ad, batch: batch, err: err}
			}()
			select {
			case outcomes[idx] = <-done:
			case <-collectCtx.Done():
				// An adapter that ignores its context must not hold the
				// round: past a short grace it is recorded as timed out and
				// its late result, if any, is dropped.
				grace := time.NewTimer(adapterReturnGrace)
				defer grace.Stop()
				select {
				case outcomes[idx] = <-done:
				case <-grace.C:
					outcomes[idx] = adapterOutcome{adapter: ad, err: fmt.Errorf("%s: no result within its collection budget: %w", ad.Name(), collectCtx.Err())}
				}
			}
		}(i, adapter)
	}

	wg.Wait()

	// Build adapter results for health computation and merge batches
	adapterResults := make([]AdapterResult, 0, len(outcomes))
	var errs []error

	for _, outcome := range outcomes {
		// Build health result
		ar := AdapterResult{
			Name:      outcome.adapter.Name(),
			Available: outcome.adapter.Available(ctx),
			Error:     outcome.err,
			Batch:     outcome.batch,
		}
		if outcome.batch != nil {
			ar.CollectedAt = outcome.batch.CollectedAt
		}
		adapterResults = append(adapterResults, ar)

		// Track errors
		if outcome.err != nil {
			errs = append(errs, outcome.err)
		}

		// Merge batch data. Adapters return partial batches alongside typed
		// errors (a completed work section next to a timed-out coordination
		// section, #285); the completed sections must survive the error
		// instead of the whole batch being discarded. mergeSignalBatch is
		// nil-safe and only overwrites sections the batch actually carries.
		mergeSignalBatch(result, outcome.batch)
	}

	// Compute deterministic source health from adapter results
	result.Health = ComputeSourceHealth(adapterResults, healthConfig, now)
	result.DegradedFeatures = ComputeDegradedFeatures(result.Health)

	if len(errs) > 0 {
		result.CollectionErrors = errs
	}

	return result, nil
}

func mergeSignalBatch(target *AggregatedSignals, batch *SignalBatch) {
	if batch == nil {
		return
	}

	if batch.Work != nil {
		target.Work = batch.Work
	}

	if batch.Coordination != nil {
		target.Coordination = batch.Coordination
	}

	if batch.Quota != nil && batch.Quota.Available {
		target.Quota.Available = true
		target.Quota.Accounts = append(target.Quota.Accounts, batch.Quota.Accounts...)
		if batch.Quota.Summary != nil && target.Quota.Summary == nil {
			target.Quota.Summary = batch.Quota.Summary
		}
	}

	if batch.Alerts != nil {
		target.Alerts.RecentlyCleared = append(target.Alerts.RecentlyCleared, batch.Alerts.RecentlyCleared...)
		target.Alerts.Active = append(target.Alerts.Active, batch.Alerts.Active...)
		if batch.Alerts.Coverage != nil {
			target.Alerts.Coverage = batch.Alerts.Coverage
		}
		if batch.Alerts.Summary != nil {
			target.Alerts.Summary.TotalActive += batch.Alerts.Summary.TotalActive
			for k, v := range batch.Alerts.Summary.BySeverity {
				target.Alerts.Summary.BySeverity[k] += v
			}
			for k, v := range batch.Alerts.Summary.ByType {
				target.Alerts.Summary.ByType[k] += v
			}
		}
		target.Incidents = append(target.Incidents, PromoteAlerts(batch.Alerts.Active)...)
	}
}

// PromoteAlerts returns the incidents the default promotion rules raise from
// active alerts.
func PromoteAlerts(active []AlertItem) []IncidentItem {
	incidents := make([]IncidentItem, 0)
	for _, alert := range active {
		promote, reason := ShouldPromote(alert, nil)
		if !promote {
			continue
		}
		incidents = append(incidents, IncidentForAlert(alert, reason))
	}
	return incidents
}

// IncidentForAlert is the incident that promoting alert for reason yields,
// with the alert's agent and bead attached.
func IncidentForAlert(alert AlertItem, reason string) IncidentItem {
	incident := PromoteToIncident(alert, reason)
	if agent := strings.TrimSpace(alert.Agent); agent != "" {
		incident.Agents = append(incident.Agents, agent)
	}
	if beadID := strings.TrimSpace(alert.BeadID); beadID != "" {
		incident.RelatedBeads = append(incident.RelatedBeads, beadID)
	}
	return *incident
}
