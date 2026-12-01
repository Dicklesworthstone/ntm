package robot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
)

type projectionQuotaFixture struct {
	batch *adapters.SignalBatch
	err   error
}

func (p projectionQuotaFixture) Name() string                   { return "quota_backend" }
func (p projectionQuotaFixture) LastError() error               { return p.err }
func (p projectionQuotaFixture) Available(context.Context) bool { return p.err == nil }
func (p projectionQuotaFixture) Collect(context.Context) (*adapters.SignalBatch, error) {
	return p.batch, p.err
}

func TestPartialRefreshPreservesIndependentQuotaAndSourceHealth(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	const window = time.Hour
	project := t.TempDir()
	collect := func(at time.Time, sources ...adapters.SignalAdapter) *adapters.AggregatedSignals {
		t.Helper()
		aggregator := adapters.NewSignalAggregator(0)
		for _, source := range sources {
			aggregator.RegisterAdapter(source)
		}
		signals, err := aggregator.Collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		signals.CollectedAt = at
		if err := persistNormalizedProjection(store, signals, nil, window); err != nil {
			t.Fatal(err)
		}
		return signals
	}
	quota := func(at time.Time, available bool, pct float64) projectionQuotaFixture {
		return projectionQuotaFixture{batch: &adapters.SignalBatch{
			CollectedAt: at,
			Quota: &adapters.QuotaSection{Available: available, Accounts: []adapters.AccountQuota{
				{Provider: "anthropic", ID: "team", UsagePercent: &pct},
			}},
		}}
	}
	first := quota(now, true, 72)
	first.batch.Health = &adapters.SourceHealthSection{Sources: map[string]adapters.SourceInfo{
		"provider_api": {Available: false, Fresh: false, LastError: "provider outage", ReasonCode: adapters.ReasonHealthSourceUnavailable},
	}}
	signals := collect(now, first)
	if !signals.Quota.Available || signals.Health.AllFresh || !signals.Health.Sources["provider_api"].Degraded {
		t.Fatalf("batch health or quota lost in aggregation: %+v, %+v", signals.Health, signals.Quota)
	}

	// This is the only adapter registered by RefreshNormalizedProjection.
	workOnly := adapters.NewWorkCoordinationAdapter(adapters.WorkCoordinationAdapterConfig{ProjectDir: project, AgentMailEnabled: false})
	signals = collect(now.Add(time.Second), workOnly)
	if signals.Quota.Available || len(signals.Quota.Accounts) != 0 {
		t.Fatalf("work-only collection claimed quota: %+v", signals.Quota)
	}

	failed := quota(now.Add(2*time.Second), false, 0)
	failed.err = errors.New("quota backend timed out")
	collect(now.Add(2*time.Second), failed)
	account, err := store.GetRuntimeQuota("anthropic", "team")
	if err != nil || account == nil || account.UsedPct != 72 || !account.CollectedAt.Equal(now) || !account.StaleAfter.Equal(now.Add(window)) {
		t.Fatalf("missing/unavailable quota overwrote the observed account: %+v, %v", account, err)
	}
	apiHealth, err := store.GetSourceHealth("provider_api")
	if err != nil || apiHealth == nil || apiHealth.Healthy || apiHealth.LastError != "provider outage" || !apiHealth.LastCheckAt.Equal(now) {
		t.Fatalf("unpolled source lost its original health: %+v, %v", apiHealth, err)
	}
	backend, err := store.GetSourceHealth("quota_backend")
	if err != nil || backend == nil || backend.Available || backend.LastError != failed.err.Error() {
		t.Fatalf("failed adapter did not publish its own health: %+v, %v", backend, err)
	}

	// An older in-flight refresh can finish after the successful recovery.
	recoveredAt := now.Add(4 * time.Second)
	collect(recoveredAt, quota(recoveredAt, true, 0))
	collect(now.Add(3*time.Second), quota(now.Add(3*time.Second), true, 99))
	collect(now.Add(3*time.Second), failed)
	account, err = store.GetRuntimeQuota("anthropic", "team")
	if err != nil || account == nil || !account.UsedPctKnown || account.UsedPct != 0 || !account.CollectedAt.Equal(recoveredAt) {
		t.Fatalf("explicit zero quota was replaced by an older reading: %+v, %v", account, err)
	}
	backend, err = store.GetSourceHealth("quota_backend")
	if err != nil || backend == nil || !backend.Healthy || !backend.LastCheckAt.Equal(recoveredAt) {
		t.Fatalf("older failure replaced recovered health: %+v, %v", backend, err)
	}
}
