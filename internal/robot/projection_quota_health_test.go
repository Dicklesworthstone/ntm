package robot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

// TestRefreshPersistsFinishedSectionsWhenASourceIsLate: the aggregator waited
// for every adapter, caut's quota read only returns when its context ends
// (its cache is cold in every CLI process), and the refresh then returned the
// deadline before persisting anything: one slow source discarded the work,
// coordination and source-health observations that had finished. With caut
// answering only after the refresh's deadline, the refresh must still store
// what finished and record caut as timed out.
func TestRefreshPersistsFinishedSectionsWhenASourceIsLate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tool fixtures require /bin/sh")
	}
	if runIsolatedRobotTest(t) {
		return
	}
	project, bin := t.TempDir(), t.TempDir()
	projectionAdapterEnv(t, bin, "[alerts]\nenabled = false\n")
	slowCaut := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'caut 0.6.0'; exit 0; fi\nsleep 30\necho '{\"schemaVersion\":\"caut.v1\",\"data\":[],\"errors\":[]}'\n"
	if err := os.WriteFile(filepath.Join(bin, "caut"), []byte(slowCaut), 0o755); err != nil {
		t.Fatal(err)
	}
	oldQuotaAdapter := refreshQuotaAdapter
	refreshQuotaAdapter = newQuotaProjectionAdapter
	t.Cleanup(func() { refreshQuotaAdapter = oldQuotaAdapter })
	caut.GetGlobalPoller().GetCache().Clear()
	tools.NewCautAdapter().InvalidateAvailabilityCache()
	store := newProjectionTestStore(t)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	started := time.Now()
	err := RefreshNormalizedProjection(ctx, store, project, "")
	elapsed := time.Since(started)
	if err != nil && !strings.Contains(err.Error(), "collect tmux projection") {
		t.Logf("refresh returned %v after %v", err, elapsed)
	}
	if elapsed > 20*time.Second {
		t.Fatalf("refresh waited %v, for the late caut read", elapsed)
	}
	work, err := store.GetSourceHealth("work_coordination")
	if err != nil || work == nil {
		t.Fatalf("the finished work/coordination source was not persisted: %+v, %v", work, err)
	}
	quota, err := store.GetSourceHealth("caut")
	if err != nil || quota == nil || quota.Healthy || quota.Reason != "collection timed out" || !strings.Contains(quota.LastError, "deadline exceeded") {
		t.Fatalf("late caut source health = %+v, %v; want it recorded as timed out", quota, err)
	}
	if rows, err := store.ListFreshRuntimeQuota(""); err != nil || len(rows) != 0 {
		t.Fatalf("a timed-out quota read stored rows: %+v, %v", rows, err)
	}
}

// TestQuotaRuntimeRowKeepsNonOkGrades: the quota adapter grades a provider in
// a recorded rate-limit cooldown, measured or not, warning
// (quota:warning:rate_limit), but its runtime row was stored healthy and the
// snapshot and --robot-inspect-quota, which regrade from the row, read it as
// ok. Every surface must keep each account's grade, and nothing ungraded or
// unmeasured may read as ok.
func TestQuotaRuntimeRowKeepsNonOkGrades(t *testing.T) {
	t.Parallel()
	info := QuotaInfo{Providers: map[string]ProviderQuota{
		"claude": {UsagePercent: 40, RateLimit: &ProviderRateLimitStatus{InCooldown: true}},
		"codex":  {RateLimit: &ProviderRateLimitStatus{InCooldown: true}},
		"gemini": {UsagePercent: 30},
		"cursor": {},
	}}
	section := quotaSectionFromInfo(info, map[string]bool{"claude": true, "gemini": true})
	now := time.Now().UTC()
	rows := buildRuntimeQuotaRows(section, now, now.Add(time.Hour))
	if len(rows) != len(section.Accounts) {
		t.Fatalf("rows = %d for %d accounts", len(rows), len(section.Accounts))
	}
	graded := map[string]string{}
	for _, account := range section.Accounts {
		row := rows[runtimeQuotaKey(account.Provider, account.ID)]
		if row == nil {
			t.Fatalf("no row for %s", account.Provider)
		}
		graded[account.Provider] = account.Status
		if row.Healthy != (account.Status == "ok") {
			t.Errorf("%s graded %s (%s) stored healthy=%v", account.Provider, account.Status, account.ReasonCode, row.Healthy)
		}
		if got := snapshotQuotaReasonCode(*row); got != account.ReasonCode {
			t.Errorf("%s: snapshot regrade %s, adapter graded %s", account.Provider, got, account.ReasonCode)
		}
		if got := snapshotQuotaStatus(*row); (got == "ok") != (account.Status == "ok") {
			t.Errorf("%s: snapshot status %s, adapter graded %s", account.Provider, got, account.Status)
		}
		detail := inspectQuotaDetailFromRuntime(row)
		if (detail.Health.Status == "healthy") != (account.Status == "ok") || detail.ReasonCode != account.ReasonCode {
			t.Errorf("%s: --robot-inspect-quota health %s/%s, adapter graded %s/%s", account.Provider, detail.Health.Status, detail.ReasonCode, account.Status, account.ReasonCode)
		}
	}
	if graded["claude"] != "warning" || graded["codex"] != "warning" || graded["gemini"] != "ok" || graded["cursor"] != "warning" {
		t.Fatalf("fixture grades = %v; want the cooldown and unmeasured providers graded warning", graded)
	}
}

type projectionQuotaFixture struct {
	batch *adapters.SignalBatch
	err   error
}

func (p projectionQuotaFixture) Name() string                   { return "quota_backend" }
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
