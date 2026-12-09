package adapters

// normalize_test.go provides unit tests for signal normalization, source health
// computation, alert processing, and degraded feature detection.
//
// Bead: bd-j9jo3.9.8

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestComputeSourceHealth_AllHealthy(t *testing.T) {
	t.Parallel()

	now := time.Now()
	results := []AdapterResult{
		{Name: "beads", Available: true, CollectedAt: now},
		{Name: "quota", Available: true, CollectedAt: now},
		{Name: "alerts", Available: true, CollectedAt: now},
	}

	config := DefaultSourceHealthConfig()
	health := ComputeSourceHealth(results, config, now)

	if health == nil {
		t.Fatal("expected non-nil health section")
	}
	if !health.AllFresh {
		t.Error("expected AllFresh=true for all healthy sources")
	}
	if len(health.Degraded) != 0 {
		t.Errorf("expected no degraded sources, got %v", health.Degraded)
	}
	if len(health.Sources) != 3 {
		t.Errorf("expected 3 sources, got %d", len(health.Sources))
	}
	for name, info := range health.Sources {
		if !info.Available {
			t.Errorf("source %s: expected Available=true", name)
		}
		if !info.Fresh {
			t.Errorf("source %s: expected Fresh=true", name)
		}
	}
	t.Logf("SOURCE_HEALTH all_fresh=%v sources=%d", health.AllFresh, len(health.Sources))
}

func TestComputeSourceHealth_OneDegraded(t *testing.T) {
	t.Parallel()

	now := time.Now()
	staleTime := now.Add(-2 * time.Minute) // stale after 30s default
	results := []AdapterResult{
		{Name: "beads", Available: true, CollectedAt: now},
		{Name: "quota", Available: true, CollectedAt: staleTime}, // stale
		{Name: "alerts", Available: true, CollectedAt: now},
	}

	config := DefaultSourceHealthConfig()
	health := ComputeSourceHealth(results, config, now)

	if health == nil {
		t.Fatal("expected non-nil health section")
	}
	if health.AllFresh {
		t.Error("expected AllFresh=false when one source is stale")
	}
	if len(health.Degraded) != 1 {
		t.Errorf("expected 1 degraded source, got %d", len(health.Degraded))
	}
	if len(health.Degraded) > 0 && health.Degraded[0] != "quota" {
		t.Errorf("expected 'quota' to be degraded, got %v", health.Degraded)
	}
	quotaInfo := health.Sources["quota"]
	if quotaInfo.Fresh {
		t.Error("expected quota source to be not fresh")
	}
	t.Logf("SOURCE_HEALTH degraded=%v stale_source=%s", health.Degraded, "quota")
}

func TestComputeSourceHealth_OneUnavailable(t *testing.T) {
	t.Parallel()

	now := time.Now()
	results := []AdapterResult{
		{Name: "beads", Available: true, CollectedAt: now},
		{Name: "quota", Available: false, Error: errors.New("connection refused"), CollectedAt: now},
		{Name: "alerts", Available: true, CollectedAt: now},
	}

	config := DefaultSourceHealthConfig()
	health := ComputeSourceHealth(results, config, now)

	if health == nil {
		t.Fatal("expected non-nil health section")
	}
	if health.AllFresh {
		t.Error("expected AllFresh=false when one source unavailable")
	}
	if len(health.Degraded) != 1 {
		t.Errorf("expected 1 degraded source, got %d", len(health.Degraded))
	}
	quotaInfo := health.Sources["quota"]
	if quotaInfo.Available {
		t.Error("expected quota source to be unavailable")
	}
	if quotaInfo.LastError == "" {
		t.Error("expected last_error to be set")
	}
	t.Logf("SOURCE_HEALTH unavailable=%v error=%s", health.Degraded, quotaInfo.LastError)
}

func TestComputeSourceHealth_AllUnavailable(t *testing.T) {
	t.Parallel()

	now := time.Now()
	results := []AdapterResult{
		{Name: "beads", Available: false, Error: errors.New("db locked")},
		{Name: "quota", Available: false, Error: errors.New("connection refused")},
	}

	config := DefaultSourceHealthConfig()
	health := ComputeSourceHealth(results, config, now)

	if health == nil {
		t.Fatal("expected non-nil health section")
	}
	if health.AllFresh {
		t.Error("expected AllFresh=false when all sources unavailable")
	}
	if len(health.Degraded) != 2 {
		t.Errorf("expected 2 degraded sources, got %d", len(health.Degraded))
	}
	t.Logf("SOURCE_HEALTH all_unavailable degraded=%v", health.Degraded)
}

func TestComputeSourceHealth_EmptyResults(t *testing.T) {
	t.Parallel()

	now := time.Now()
	results := []AdapterResult{}

	config := DefaultSourceHealthConfig()
	health := ComputeSourceHealth(results, config, now)

	if health == nil {
		t.Fatal("expected non-nil health section")
	}
	if len(health.Sources) != 0 {
		t.Errorf("expected 0 sources for empty results, got %d", len(health.Sources))
	}
	if !health.AllFresh {
		t.Error("expected AllFresh=true for empty (vacuously true)")
	}
	t.Logf("SOURCE_HEALTH empty_results sources=%d", len(health.Sources))
}

func TestComputeDegradedFeatures_Beads(t *testing.T) {
	t.Parallel()

	health := &SourceHealthSection{
		Sources:  map[string]SourceInfo{"beads": {Name: "beads", Degraded: true}},
		Degraded: []string{"beads"},
		AllFresh: false,
	}

	features := ComputeDegradedFeatures(health)

	if len(features) == 0 {
		t.Fatal("expected at least one degraded feature")
	}

	foundWorkSection := false
	for _, f := range features {
		if f.Feature == "work_section" || f.Feature == "bead_triage" || f.Feature == "dependency_graph" {
			foundWorkSection = true
			if len(f.AffectedBy) == 0 {
				t.Errorf("feature %s: expected affected_by to be non-empty", f.Feature)
			}
		}
	}
	if !foundWorkSection {
		t.Error("expected work-related feature to be degraded when beads source is degraded")
	}
	t.Logf("DEGRADED_FEATURES count=%d", len(features))
}

func TestComputeDegradedFeatures_Healthy(t *testing.T) {
	t.Parallel()

	health := &SourceHealthSection{
		Sources:  map[string]SourceInfo{"beads": {Name: "beads", Available: true, Fresh: true}},
		Degraded: []string{},
		AllFresh: true,
	}

	features := ComputeDegradedFeatures(health)

	if len(features) != 0 {
		t.Errorf("expected no degraded features for healthy status, got %d", len(features))
	}
	t.Logf("DEGRADED_FEATURES healthy_source count=%d", len(features))
}

func TestComputeDegradedFeatures_NilHealth(t *testing.T) {
	t.Parallel()

	features := ComputeDegradedFeatures(nil)

	if len(features) != 0 {
		t.Errorf("expected nil or empty slice for nil health, got %d", len(features))
	}
	t.Logf("DEGRADED_FEATURES nil_health")
}

func TestComputeDegradedFeatures_TmuxDegraded(t *testing.T) {
	t.Parallel()

	health := &SourceHealthSection{
		Sources:  map[string]SourceInfo{"tmux": {Name: "tmux", Degraded: true}},
		Degraded: []string{"tmux"},
		AllFresh: false,
	}

	features := ComputeDegradedFeatures(health)

	foundCritical := false
	for _, f := range features {
		if f.Feature == "session_list" || f.Feature == "agent_detection" {
			foundCritical = true
			if f.Severity != "error" {
				t.Errorf("feature %s: expected severity=error for critical features, got %s", f.Feature, f.Severity)
			}
		}
	}
	if !foundCritical {
		t.Error("expected critical features to be degraded when tmux source is degraded")
	}
	t.Logf("DEGRADED_FEATURES tmux_degraded count=%d", len(features))
}

func TestFormatTimestamp(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 3, 26, 15, 30, 45, 0, time.UTC)
	result := FormatTimestamp(ts)

	if result != "2026-03-26T15:30:45Z" {
		t.Errorf("expected RFC3339 format, got %s", result)
	}
	t.Logf("FORMAT_TIMESTAMP input=%v output=%s", ts, result)
}

func TestSourceHealthReasonCodes_Unavailable(t *testing.T) {
	t.Parallel()

	now := time.Now()
	config := DefaultSourceHealthConfig()

	// Test unavailable source gets correct reason code
	health := ComputeSourceHealth([]AdapterResult{
		{Name: "test", Available: false},
	}, config, now)

	if info, ok := health.Sources["test"]; !ok {
		t.Fatal("missing test source")
	} else if info.ReasonCode != ReasonHealthSourceUnavailable {
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthSourceUnavailable)
	}
	t.Logf("SOURCE_HEALTH_REASON unavailable reason_code=%s", health.Sources["test"].ReasonCode)
}

func TestSourceHealthReasonCodes_Stale(t *testing.T) {
	t.Parallel()

	now := time.Now()
	staleTime := now.Add(-2 * time.Minute)
	config := DefaultSourceHealthConfig()

	health := ComputeSourceHealth([]AdapterResult{
		{Name: "test", Available: true, CollectedAt: staleTime},
	}, config, now)

	if info, ok := health.Sources["test"]; !ok {
		t.Fatal("missing test source")
	} else if info.ReasonCode != ReasonHealthSourceStale {
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthSourceStale)
	}
	t.Logf("SOURCE_HEALTH_REASON stale reason_code=%s", health.Sources["test"].ReasonCode)
}

func TestSourceHealthReasonCodes_CollectionError(t *testing.T) {
	t.Parallel()

	now := time.Now()
	config := DefaultSourceHealthConfig()

	// When there's an error, the source becomes unavailable
	health := ComputeSourceHealth([]AdapterResult{
		{Name: "test", Available: true, Error: errors.New("timeout"), CollectedAt: now},
	}, config, now)

	if info, ok := health.Sources["test"]; !ok {
		t.Fatal("missing test source")
	} else if info.ReasonCode != ReasonHealthSourceUnavailable {
		// Collection error sets Available=false, so gets unavailable code
		t.Errorf("ReasonCode = %q, want %q", info.ReasonCode, ReasonHealthSourceUnavailable)
	}
	if info := health.Sources["test"]; info.LastError == "" {
		t.Error("expected LastError to be set")
	}
	t.Logf("SOURCE_HEALTH_REASON collection_error reason_code=%s last_error=%s",
		health.Sources["test"].ReasonCode, health.Sources["test"].LastError)
}

// budgetTestAdapter returns its batch after delay, or, when it honors its
// context, as soon as the context ends.
type budgetTestAdapter struct {
	name         string
	delay        time.Duration
	honorsCancel bool
	batch        *SignalBatch
}

func (a budgetTestAdapter) Name() string                   { return a.name }
func (a budgetTestAdapter) Available(context.Context) bool { return true }
func (a budgetTestAdapter) Collect(ctx context.Context) (*SignalBatch, error) {
	timer := time.NewTimer(a.delay)
	defer timer.Stop()
	if a.honorsCancel {
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: %w", a.name, ctx.Err())
		}
	} else {
		<-timer.C
	}
	return a.batch, nil
}

// TestAggregatorBudgetsEachAdapter: one slow source used to hold the whole
// round (Collect waited for every adapter), and the refresh then dropped
// every section. Under a budget, the finished source's sections come back
// on time and the late ones, whether they honor their context or ignore it,
// are reported as timed out in source health.
func TestAggregatorBudgetsEachAdapter(t *testing.T) {
	t.Parallel()
	pct := 12.0
	aggregator := NewSignalAggregator(0)
	aggregator.SetAdapterBudget(200 * time.Millisecond)
	aggregator.RegisterAdapter(budgetTestAdapter{name: "work_coordination", batch: &SignalBatch{
		CollectedAt: time.Now(), Coordination: &CoordinationSection{Available: true},
	}})
	aggregator.RegisterAdapter(budgetTestAdapter{name: "caut", delay: time.Minute, honorsCancel: true, batch: &SignalBatch{
		CollectedAt: time.Now(), Quota: &QuotaSection{Available: true, Accounts: []AccountQuota{{Provider: "claude", UsagePercent: &pct}}},
	}})
	aggregator.RegisterAdapter(budgetTestAdapter{name: "alerts", delay: time.Minute})

	started := time.Now()
	signals, err := aggregator.Collect(t.Context())
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("Collect waited %v for sources a minute late", elapsed)
	}
	if err != nil || signals == nil {
		t.Fatalf("Collect = %+v, %v", signals, err)
	}
	if signals.Coordination == nil || !signals.Coordination.Available {
		t.Fatalf("the finished source's section was lost: %+v", signals.Coordination)
	}
	if signals.Quota.Available || len(signals.Quota.Accounts) != 0 {
		t.Fatalf("a late source's section was merged: %+v", signals.Quota)
	}
	for _, name := range []string{"caut", "alerts"} {
		info := signals.Health.Sources[name]
		if info.Available || !info.Degraded || info.DegradedReason != "collection timed out" || !strings.Contains(info.LastError, "deadline exceeded") {
			t.Errorf("late source %s health = %+v, want timed out", name, info)
		}
	}
	if info := signals.Health.Sources["work_coordination"]; !info.Available || info.Degraded {
		t.Errorf("finished source health = %+v", info)
	}
}
