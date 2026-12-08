package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/commitlint"
	ideaplan "github.com/Dicklesworthstone/ntm/internal/ideation"
	"github.com/Dicklesworthstone/ntm/internal/robot/assurance"
)

func TestEvaluateQueueDrySyncInSync(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	mustMkdirAll(t, beadsDir)

	issuesPath := filepath.Join(beadsDir, "issues.jsonl")
	dbPath := filepath.Join(beadsDir, "beads.db")
	mustWriteFile(t, issuesPath, []byte("[]"))
	mustWriteFile(t, dbPath, []byte("sqlite"))

	now := time.Now().Add(-5 * time.Minute).UTC()
	mustChtimes(t, issuesPath, now, now)
	mustChtimes(t, dbPath, now, now)

	got := evaluateQueueDrySync(dir, 10*time.Minute)
	if !got.HasLocalBeadsDB {
		t.Fatalf("expected HasLocalBeadsDB=true")
	}
	if got.Status != "in_sync" {
		t.Fatalf("status=%q, want in_sync", got.Status)
	}
	if got.NeedsFlush {
		t.Fatalf("NeedsFlush=true, want false")
	}
}

func TestEvaluateQueueDrySyncDBNewerNeedsFlush(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	mustMkdirAll(t, beadsDir)

	issuesPath := filepath.Join(beadsDir, "issues.jsonl")
	dbPath := filepath.Join(beadsDir, "beads.db")
	mustWriteFile(t, issuesPath, []byte("[]"))
	mustWriteFile(t, dbPath, []byte("sqlite"))

	now := time.Now().UTC()
	mustChtimes(t, issuesPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	mustChtimes(t, dbPath, now, now)

	got := evaluateQueueDrySync(dir, 10*time.Minute)
	if got.Status != "beads_db_newer_than_jsonl" {
		t.Fatalf("status=%q, want beads_db_newer_than_jsonl", got.Status)
	}
	if !got.NeedsFlush {
		t.Fatalf("NeedsFlush=false, want true")
	}
}

func TestFindStaleInProgressSortAndLimit(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	inProgress := []bv.BeadInProgress{
		{ID: "bd-newer", Title: "newer", UpdatedAt: now.Add(-30 * time.Hour)},
		{ID: "bd-oldest", Title: "oldest", UpdatedAt: now.Add(-90 * time.Hour)},
		{ID: "bd-fresh", Title: "fresh", UpdatedAt: now.Add(-2 * time.Hour)},
	}

	got := findStaleInProgress(inProgress, now, 24*time.Hour, 2)
	if len(got) != 2 {
		t.Fatalf("len=%d, want 2", len(got))
	}
	if got[0].ID != "bd-oldest" || got[1].ID != "bd-newer" {
		t.Fatalf("order=%v, want [bd-oldest bd-newer]", []string{got[0].ID, got[1].ID})
	}
}

func TestBuildQueueDryRecommendationsQueueDry(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: true,
		Evidence: QueueDryEvidence{
			ActionableCount: 0,
			ReadyCount:      0,
			Sync: QueueDrySyncStatus{
				NeedsFlush: true,
				Status:     "beads_db_newer_than_jsonl",
			},
			StaleInProgress: []QueueDryStaleIssue{
				{ID: "bd-stale-1", AgeHours: 72},
			},
			Reservations: QueueDryReservations{
				Available: true,
				Count:     2,
			},
		},
	}

	recs := buildQueueDryRecommendations(report)
	got := make([]string, 0, len(recs))
	for _, rec := range recs {
		got = append(got, rec.Code)
	}
	for _, code := range []string{"flush_jsonl", "inspect_stale_in_progress", "inspect_active_reservations", "review_pass", "alerts_sweep", "seed_new_task"} {
		if !containsStringSlice(got, code) {
			t.Fatalf("missing recommendation code %q in %v", code, got)
		}
	}
}

func TestBuildQueueDryRecommendationsActionableRequiresLiveReadyQueueInspection(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: false,
		Evidence: QueueDryEvidence{
			ActionableCount: 1,
			ReadyCount:      1,
			CountsVerified:  true,
			TriageTopIDs:    []string{"bd-123", "bd-456"},
		},
	}

	recs := buildQueueDryRecommendations(report)
	if len(recs) == 0 {
		t.Fatalf("expected at least one recommendation")
	}
	if recs[len(recs)-1].Code != "inspect_ready_queue" {
		t.Fatalf("last code=%q, want inspect_ready_queue", recs[len(recs)-1].Code)
	}
	if recs[len(recs)-1].Command != "br ready --json" {
		t.Fatalf("command=%q, want live ready queue inspection", recs[len(recs)-1].Command)
	}
	if strings.Contains(recs[len(recs)-1].Command, "br update") {
		t.Fatalf("command=%q must not claim a raw triage row", recs[len(recs)-1].Command)
	}
}

func TestEvaluateQueueDryQuiescenceQueueDry(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: true,
		Evidence: QueueDryEvidence{
			ActionableCount: 0,
			ReadyCount:      0,
			CountsVerified:  true,
			Sync: QueueDrySyncStatus{
				Status: "in_sync",
			},
			Reservations: QueueDryReservations{
				Available: true,
			},
		},
	}

	got := evaluateQueueDryQuiescence(report)
	if got.State != assurance.QuiescenceQueueDry {
		t.Fatalf("State = %q, want %q", got.State, assurance.QuiescenceQueueDry)
	}
	if !got.SafeToStandDown {
		t.Fatalf("SafeToStandDown = false, want true")
	}
}

func TestEvaluateQueueDryQuiescenceBlockedByPeer(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: true,
		Evidence: QueueDryEvidence{
			InProgressCount: 1,
			CountsVerified:  true,
			Reservations: QueueDryReservations{
				Available: true,
				Count:     1,
			},
		},
	}

	got := evaluateQueueDryQuiescence(report)
	if got.State != assurance.QuiescenceBlockedByPeer {
		t.Fatalf("State = %q, want %q", got.State, assurance.QuiescenceBlockedByPeer)
	}
	if got.SafeToStandDown {
		t.Fatalf("SafeToStandDown = true, want false")
	}
	if !containsReasonCode(got.ReasonCodes, assurance.ReasonQuiescenceInProgressWork) {
		t.Fatalf("reason codes = %v, want in-progress marker", got.ReasonCodes)
	}
}

func TestEvaluateQueueDryQuiescenceUnsafeReservationUnknown(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: true,
		Evidence: QueueDryEvidence{
			ActionableCount: 0,
			ReadyCount:      0,
			CountsVerified:  true,
			Reservations: QueueDryReservations{
				Available: false,
				Error:     "Agent Mail server unavailable",
			},
		},
	}

	got := evaluateQueueDryQuiescence(report)
	if got.State != assurance.QuiescenceUnsafeToStandDown {
		t.Fatalf("State = %q, want %q", got.State, assurance.QuiescenceUnsafeToStandDown)
	}
	if got.SafeToStandDown {
		t.Fatalf("SafeToStandDown = true, want false")
	}
	if !containsReasonCode(got.ReasonCodes, assurance.ReasonReservationUnknown) {
		t.Fatalf("reason codes = %v, want reservation unknown marker", got.ReasonCodes)
	}
}

func TestEvaluateQueueDryQuiescenceUnsafeReadyWork(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: false,
		Evidence: QueueDryEvidence{
			ActionableCount: 1,
			ReadyCount:      1,
			CountsVerified:  true,
		},
	}

	got := evaluateQueueDryQuiescence(report)
	if got.State != assurance.QuiescenceUnsafeToStandDown {
		t.Fatalf("State = %q, want %q", got.State, assurance.QuiescenceUnsafeToStandDown)
	}
	if !containsReasonCode(got.ReasonCodes, assurance.ReasonQuiescenceReadyWork) {
		t.Fatalf("reason codes = %v, want ready-work marker", got.ReasonCodes)
	}
}

func TestEvaluateQueueDryQuiescenceUnsafeDirtyTracker(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		QueueDry: true,
		Evidence: QueueDryEvidence{
			CountsVerified: true,
			Sync: QueueDrySyncStatus{
				NeedsFlush: true,
			},
		},
	}

	got := evaluateQueueDryQuiescence(report)
	if got.State != assurance.QuiescenceUnsafeToStandDown {
		t.Fatalf("State = %q, want %q", got.State, assurance.QuiescenceUnsafeToStandDown)
	}
	if !containsReasonCode(got.ReasonCodes, assurance.ReasonQuiescenceTrackerDirty) {
		t.Fatalf("reason codes = %v, want tracker marker", got.ReasonCodes)
	}
}

func TestQueueDryReservationTimeoutIsInteractive(t *testing.T) {
	t.Parallel()
	// queue-dry is interactive — the operator runs `ntm work queue-dry`
	// and expects sub-second feedback. Guard the *intent* rather than
	// the literal value so future tuning (e.g. 1.5s, configurable) does
	// not break the test for no reason. The 5s ceiling matches the
	// agent-mail unhealthy-pause threshold; the >0 floor catches an
	// accidental zero (which would disable the timeout entirely).
	if queueDryReservationTimeout <= 0 {
		t.Fatalf("queueDryReservationTimeout = %s, must be positive", queueDryReservationTimeout)
	}
	if queueDryReservationTimeout >= 5*time.Second {
		t.Fatalf("queueDryReservationTimeout = %s, must be < 5s for an interactive diagnostic", queueDryReservationTimeout)
	}
}

func TestCollectQueueDryReservationsSkipsHealthPreflight(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldFetchReservations := queueDryFetchActiveReservations
	oldHealthCheck := queueDryAgentMailHealthCheck
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryFetchActiveReservations = oldFetchReservations
		queueDryAgentMailHealthCheck = oldHealthCheck
	})

	queueDryNewAgentMailClient = func(projectDir string) *agentmail.Client {
		if projectDir != "/repo" {
			t.Fatalf("projectDir=%q, want /repo", projectDir)
		}
		// If collectQueueDryReservations regresses to a health preflight,
		// this deliberately unreachable endpoint makes the test fail before
		// the reservation fetch seam can return a valid read-side snapshot.
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}

	fetchCalled := false
	queueDryFetchActiveReservations = func(ctx context.Context, client *agentmail.Client, projectKey, agentName string, allAgents bool) ([]agentmail.FileReservation, error) {
		fetchCalled = true
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("reservation lookup should have a deadline")
		}
		if projectKey != "/repo" || agentName != "" || !allAgents {
			t.Fatalf("lookup args project=%q agent=%q allAgents=%v", projectKey, agentName, allAgents)
		}
		return []agentmail.FileReservation{
			{ID: 42, AgentName: "BlueLake", PathPattern: "internal/cli/work.go"},
		}, nil
	}
	queueDryAgentMailHealthCheck = func(context.Context, *agentmail.Client) (*agentmail.HealthStatus, error) {
		t.Fatal("health check should only run after reservation lookup fails")
		return nil, nil
	}

	got := collectQueueDryReservations("/repo")
	if !fetchCalled {
		t.Fatal("reservation fetch was not called")
	}
	if !got.Available || got.Count != 1 {
		t.Fatalf("reservations=%+v, want one available reservation", got)
	}
	if len(got.Holders) != 1 || got.Holders[0] != "BlueLake" {
		t.Fatalf("holders=%v, want [BlueLake]", got.Holders)
	}
	if got.Status != "available" {
		t.Fatalf("status=%q, want available", got.Status)
	}
	if got.Coordination == nil || got.Coordination.Status != "verified" || got.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want verified and mutation allowed", got.Coordination)
	}
}

func TestCollectQueueDryReservationsTimeoutHealthOkExplainsSplit(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldFetchReservations := queueDryFetchActiveReservations
	oldHealthCheck := queueDryAgentMailHealthCheck
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryFetchActiveReservations = oldFetchReservations
		queueDryAgentMailHealthCheck = oldHealthCheck
	})

	queueDryNewAgentMailClient = func(projectDir string) *agentmail.Client {
		if projectDir != "/repo" {
			t.Fatalf("projectDir=%q, want /repo", projectDir)
		}
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	queueDryFetchActiveReservations = func(ctx context.Context, client *agentmail.Client, projectKey, agentName string, allAgents bool) ([]agentmail.FileReservation, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("reservation lookup should have a deadline")
		}
		return nil, errors.New("listing reservations: agentmail: resources/read failed: request timed out")
	}
	queueDryAgentMailHealthCheck = func(ctx context.Context, client *agentmail.Client) (*agentmail.HealthStatus, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("health check should have a deadline")
		}
		return &agentmail.HealthStatus{
			Status:      "ok",
			HealthLevel: "green",
			Recovery: &agentmail.RecoveryStatus{
				Mode:       "corrupt",
				NextAction: "Run am doctor repair --yes",
			},
		}, nil
	}

	got := collectQueueDryReservations("/repo")
	if got.Available {
		t.Fatalf("Available=true, want false while reservation listing failed: %+v", got)
	}
	if got.Status != "lookup_timeout_health_ok" {
		t.Fatalf("Status=%q, want lookup_timeout_health_ok", got.Status)
	}
	if !got.HealthReachable || got.HealthStatus != "ok" || got.HealthLevel != "green" {
		t.Fatalf("health fields=%+v, want reachable ok/green", got)
	}
	if strings.Compare(got.RecoveryMode, "corrupt") != 0 || !strings.Contains(got.RecoveryNextAction, "doctor repair") {
		t.Fatalf("recovery fields=%+v, want corrupt recovery guidance", got)
	}
	if got.Coordination == nil || !got.Coordination.ReadOnlySafe || !got.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want read-only safe diagnostics with mutation blocked", got.Coordination)
	}
	if !strings.Contains(got.Coordination.Remediation, "doctor repair") {
		t.Fatalf("remediation=%q, want recovery next action", got.Coordination.Remediation)
	}
	for _, want := range []string{"reservation lookup failed", "status=ok", "recovery mode=corrupt"} {
		if !containsWarning(got.Diagnostics, want) {
			t.Fatalf("diagnostics=%v, want %q", got.Diagnostics, want)
		}
	}

	report := QueueDryResponse{Evidence: QueueDryEvidence{Reservations: got}}
	appendQueueDryReservationWarning(&report)
	warning := strings.Join(report.Warnings, "\n")
	for _, want := range []string{"status=lookup_timeout_health_ok", "health_check=reachable", "health_status=ok", "health_level=green", "recovery_mode=corrupt", "mutation_blocked=true"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning=%q, want %q", warning, want)
		}
	}
}

func TestCollectQueueDryReservationsServerUnavailableHealthFails(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldFetchReservations := queueDryFetchActiveReservations
	oldHealthCheck := queueDryAgentMailHealthCheck
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryFetchActiveReservations = oldFetchReservations
		queueDryAgentMailHealthCheck = oldHealthCheck
	})

	queueDryNewAgentMailClient = func(string) *agentmail.Client {
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	queueDryFetchActiveReservations = func(context.Context, *agentmail.Client, string, string, bool) ([]agentmail.FileReservation, error) {
		return nil, errors.New("connect: connection refused")
	}
	queueDryAgentMailHealthCheck = func(context.Context, *agentmail.Client) (*agentmail.HealthStatus, error) {
		return nil, errors.New("health_check: connection refused")
	}

	got := collectQueueDryReservations("/repo")
	if got.Available {
		t.Fatalf("Available=true, want false: %+v", got)
	}
	if got.Status != "server_unavailable" {
		t.Fatalf("Status=%q, want server_unavailable", got.Status)
	}
	if got.HealthReachable {
		t.Fatalf("HealthReachable=true, want false")
	}
	if got.Coordination == nil || !got.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want mutation blocked when server is unavailable", got.Coordination)
	}
	if !strings.Contains(got.Coordination.Remediation, "start or restart Agent Mail") {
		t.Fatalf("remediation=%q, want restart guidance", got.Coordination.Remediation)
	}
	if !containsWarning(got.Diagnostics, "health_check failed") {
		t.Fatalf("diagnostics=%v, want health failure", got.Diagnostics)
	}
}

func TestQueueDryTriageTimeoutIsInteractive(t *testing.T) {
	t.Parallel()
	if queueDryTriageTimeout <= 0 {
		t.Fatalf("queueDryTriageTimeout = %s, must be positive", queueDryTriageTimeout)
	}
	if queueDryTriageTimeout >= 5*time.Second {
		t.Fatalf("queueDryTriageTimeout = %s, must be < 5s for an interactive diagnostic", queueDryTriageTimeout)
	}
}

func TestCollectQueueDryReportWarnsWhenTriageUnavailable(t *testing.T) {
	oldGetTriage := queueDryGetTriage
	queueDryGetTriage = func(string) (*bv.TriageResponse, error) {
		return nil, errors.New("bv timed out after 2s")
	}
	t.Cleanup(func() {
		queueDryGetTriage = oldGetTriage
	})

	report := collectQueueDryReport(t.TempDir(), "", time.Now().UTC(), 24*time.Hour, 0, 10*time.Minute, 1)

	if report.Evidence.TriageError != "bv timed out after 2s" {
		t.Fatalf("TriageError=%q, want timeout text", report.Evidence.TriageError)
	}
	if !containsWarning(report.Warnings, "bv triage unavailable: bv timed out after 2s") {
		t.Fatalf("warnings=%v, want triage timeout warning", report.Warnings)
	}
	if report.Evidence.CountsVerified {
		t.Fatalf("CountsVerified=true, want false when both Beads summary and bv triage are unavailable")
	}
	if report.QueueDry {
		t.Fatalf("QueueDry=true, want false when tracker counts are unavailable")
	}
	if report.Quiescence.SafeToStandDown {
		t.Fatalf("SafeToStandDown=true, want false when tracker counts are unavailable")
	}
	if report.Quiescence.State != assurance.QuiescenceUnsafeToStandDown {
		t.Fatalf("Quiescence.State=%q, want %q", report.Quiescence.State, assurance.QuiescenceUnsafeToStandDown)
	}
	if !containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescenceTrackerUnknown) {
		t.Fatalf("reason codes=%v, want tracker unknown", report.Quiescence.ReasonCodes)
	}
	if containsQueueDryRecommendation(report.Recommendations, "review_pass") {
		t.Fatalf("recommendations=%v, should not recommend review_pass when tracker counts are unavailable", report.Recommendations)
	}
	if !containsQueueDryRecommendation(report.Recommendations, "refresh_triage") {
		t.Fatalf("recommendations=%v, want refresh_triage when tracker counts are unavailable", report.Recommendations)
	}
}

// bd-hsh9e: without br, bv triage is the only count source, and its
// actionable_count includes in-progress beads. The counts are used (the
// verdict stays on the conservative side) and the report names the gap.
func TestCollectQueueDryReportNamesTheTriageCountGap(t *testing.T) {
	oldGetTriage := queueDryGetTriage
	t.Cleanup(func() { queueDryGetTriage = oldGetTriage })
	queueDryGetTriage = func(string) (*bv.TriageResponse, error) {
		resp := &bv.TriageResponse{}
		resp.Triage.QuickRef = bv.TriageQuickRef{ActionableCount: 1, InProgressCount: 1}
		return resp, nil
	}

	report := collectQueueDryReport(t.TempDir(), "", time.Now().UTC(), 24*time.Hour, 0, 10*time.Minute, 1)

	if !report.Evidence.CountsVerified || report.Evidence.ActionableCount != 1 || report.Evidence.InProgressCount != 1 {
		t.Fatalf("evidence = %+v, want bv's counts when br is unavailable", report.Evidence)
	}
	if report.Quiescence.SafeToStandDown || !containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescenceReadyWork) {
		t.Fatalf("quiescence = %+v, want the conservative ready_work verdict", report.Quiescence)
	}
	named := false
	for _, gap := range report.Evidence.QuiescenceGaps {
		named = named || strings.HasPrefix(gap, "ready_work: br counts unavailable")
	}
	if !named {
		t.Fatalf("quiescence gaps = %q, want the bv actionable_count gap named", report.Evidence.QuiescenceGaps)
	}
}

func TestAppendQueueDryReservationWarning(t *testing.T) {
	t.Parallel()
	report := QueueDryResponse{
		Evidence: QueueDryEvidence{
			Reservations: QueueDryReservations{
				Available: false,
				Error:     "context deadline exceeded",
			},
		},
	}

	appendQueueDryReservationWarning(&report)

	if len(report.Warnings) != 1 {
		t.Fatalf("warnings=%v, want one warning", report.Warnings)
	}
	if !strings.Contains(report.Warnings[0], "reservations_unavailable") {
		t.Fatalf("warning=%q, want reservations_unavailable marker", report.Warnings[0])
	}
	if !strings.Contains(report.Warnings[0], "context deadline exceeded") {
		t.Fatalf("warning=%q, want original error text", report.Warnings[0])
	}
}

func TestQueueDryIdeationDryQueueRendersRoadmap(t *testing.T) {
	t.Parallel()
	report := fixtureQueueDryDiagnostic(true)
	snapshot := fixtureQueueDryIdeationSnapshot()

	got := buildQueueDryIdeationReport(report, snapshot, QueueDryIdeationOptions{Requested: true})

	if got.Status != "rendered" {
		t.Fatalf("Status=%q, want rendered", got.Status)
	}
	if !got.DryRun {
		t.Fatalf("DryRun=false, want true")
	}
	if got.Roadmap == nil || got.Roadmap.RenderedCount != 1 {
		t.Fatalf("Roadmap=%+v, want one rendered candidate", got.Roadmap)
	}
	if got.Guard == nil || got.Guard.Recommendation != ideaplan.GuardRecommendationIdeate {
		t.Fatalf("Guard=%+v, want ideate", got.Guard)
	}
	if got.Creation == nil || !got.Creation.DryRun || len(got.Creation.RemainingCommands) == 0 {
		t.Fatalf("Creation=%+v, want dry-run creation preview", got.Creation)
	}
	if got.Effectiveness == nil || got.Effectiveness.CandidateGeneratedCount != 1 || got.Effectiveness.RenderedCount != 1 {
		t.Fatalf("Effectiveness=%+v, want generated/rendered counts", got.Effectiveness)
	}
	if !containsQueueDryRecommendation(got.NextActions, "inspect_dry_run_bead_preview") {
		t.Fatalf("next actions=%+v, want dry-run preview action", got.NextActions)
	}
}

func TestQueueDryIdeationNonDrySkipsWithoutForce(t *testing.T) {
	t.Parallel()
	report := fixtureQueueDryDiagnostic(false)
	report.Evidence.TriageTopIDs = []string{"bd-ready"}
	report.Recommendations = buildQueueDryRecommendations(report)

	got := skippedQueueDryIdeationReport(report, QueueDryIdeationOptions{Requested: true})

	if got.Status != "skipped_ready_work" {
		t.Fatalf("Status=%q, want skipped_ready_work", got.Status)
	}
	if got.Roadmap != nil {
		t.Fatalf("Roadmap=%+v, want nil when ready work exists", got.Roadmap)
	}
	// c86b3a3c deliberately downgraded this from claim_top_ready: a triage
	// ranking orders candidates, it does not authorize an assignment, so the
	// guidance now sends the caller to verify the live ready queue first.
	if !containsQueueDryRecommendation(got.NextActions, "inspect_ready_queue") {
		t.Fatalf("next actions=%+v, want inspect_ready_queue", got.NextActions)
	}
}

func TestQueueDryIdeationForceAllowsNonDryPreview(t *testing.T) {
	t.Parallel()
	report := fixtureQueueDryDiagnostic(false)
	snapshot := fixtureQueueDryIdeationSnapshot()
	snapshot.Queue.ActionableCount = 1
	snapshot.Queue.ReadyCount = 1

	got := buildQueueDryIdeationReport(report, snapshot, QueueDryIdeationOptions{Requested: true, Force: true})

	if got.Status != "forced_preview" {
		t.Fatalf("Status=%q, want forced_preview", got.Status)
	}
	if !got.Forced {
		t.Fatalf("Forced=false, want true")
	}
	if got.Roadmap == nil || got.Roadmap.RenderedCount != 1 {
		t.Fatalf("Roadmap=%+v, want forced preview roadmap", got.Roadmap)
	}
}

func TestQueueDryOptionalSignalsUseAdapter(t *testing.T) {
	restore := stubQueueDryCollectOptional(t, func(ctx context.Context, snapshot *ideaplan.IdeaEvidenceSnapshot, opts ideaplan.OptionalAdapterOptions) {
		if opts.ProjectDir != "/repo" {
			t.Fatalf("ProjectDir=%q, want /repo", opts.ProjectDir)
		}
		if len(opts.CASSQueries) == 0 || opts.CASSQueries[0] != "queue-dry ideation" {
			t.Fatalf("CASSQueries=%v, want queue-dry ideation", opts.CASSQueries)
		}
		if opts.CMQuery != "queue-dry ideation" {
			t.Fatalf("CMQuery=%q, want queue-dry ideation", opts.CMQuery)
		}
		snapshot.RecordSource(ideaplan.CandidateSource{ID: "cass:search", Kind: ideaplan.SourceCASS, Available: true, Evidence: []string{"cass search ok"}})
		snapshot.RecordSource(ideaplan.CandidateSource{ID: "cm:context", Kind: ideaplan.SourceCM, Available: true, Evidence: []string{"cm context ok"}})
	})
	defer restore()

	snapshot := fixtureQueueDryIdeationSnapshot()
	collectQueueDryOptionalSignals(context.Background(), &snapshot, "/repo")

	for _, want := range []string{"cass:search", "cm:context"} {
		source := findQueueDrySource(snapshot.Sources, want)
		if source == nil || !source.Available {
			t.Fatalf("source %q=%+v, want available", want, source)
		}
	}
	if containsQueueDryValidationNote(snapshot.DegradedSources, "cass:context") || containsQueueDryValidationNote(snapshot.DegradedSources, "cm:context") {
		t.Fatalf("degraded sources=%+v, did not expect hard-coded cass/cm degradation", snapshot.DegradedSources)
	}
}

func TestQueueDryIdeationDegradedOptionalSourcesContinue(t *testing.T) {
	restore := stubQueueDryCollectOptional(t, func(ctx context.Context, snapshot *ideaplan.IdeaEvidenceSnapshot, opts ideaplan.OptionalAdapterOptions) {
		snapshot.RecordSource(ideaplan.CandidateSource{
			ID:        "cass:search",
			Kind:      ideaplan.SourceCASS,
			Available: false,
			Error:     "cass not installed in PATH",
			Evidence:  []string{"missing cass"},
		})
		snapshot.RecordSource(ideaplan.CandidateSource{
			ID:        "cm:context",
			Kind:      ideaplan.SourceCM,
			Available: false,
			Error:     "cm not installed in PATH",
			Evidence:  []string{"missing cm"},
		})
	})
	defer restore()

	report := fixtureQueueDryDiagnostic(true)
	report.Evidence.Reservations = QueueDryReservations{
		Available: false,
		Error:     "Agent Mail server unavailable",
	}
	report.Warnings = []string{"reservations_unavailable: Agent Mail server unavailable"}
	snapshot := fixtureQueueDryIdeationSnapshot()
	annotateQueueDryOptionalSources(&snapshot, report)
	collectQueueDryOptionalSignals(context.Background(), &snapshot, "/repo")

	got := buildQueueDryIdeationReport(report, snapshot, QueueDryIdeationOptions{Requested: true})

	if got.Roadmap == nil || got.Roadmap.RenderedCount != 1 {
		t.Fatalf("Roadmap=%+v, want roadmap despite degraded optional sources", got.Roadmap)
	}
	for _, want := range []string{"agent_mail:reservations", "cass:search", "cm:context"} {
		if !containsWarning(got.Warnings, want) {
			t.Fatalf("warnings=%v, want degraded marker %q", got.Warnings, want)
		}
	}
	if got.Guard == nil || got.Guard.Recommendation != ideaplan.GuardRecommendationWaitForCoordination {
		t.Fatalf("Guard=%+v, want wait_for_coordination when reservations unavailable", got.Guard)
	}
}

func TestQueueDryIdeationJSONOutputContainsDryRunPreview(t *testing.T) {
	t.Parallel()
	ideationReport := buildQueueDryIdeationReport(fixtureQueueDryDiagnostic(true), fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})
	report := fixtureQueueDryDiagnostic(true)
	report.Ideation = &ideationReport

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent failed: %v", err)
	}
	got := string(data)
	for _, want := range []string{`"dry_run": true`, `"command_preview"`, "br create --dry-run", `"guard"`, `"effectiveness"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("JSON missing %q\n%s", want, got)
		}
	}
}

func TestQueueDryIdeationMarkdownOutputContainsRoadmap(t *testing.T) {
	t.Parallel()
	ideationReport := buildQueueDryIdeationReport(fixtureQueueDryDiagnostic(true), fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})
	report := fixtureQueueDryDiagnostic(true)
	report.Ideation = &ideationReport

	got := queueDryMarkdown(report)

	for _, want := range []string{"# Queue-Dry Diagnostic", "# Queue-Dry Ideation Dry Run", "queue-dry-ideation-dry-run", "Creation allowed: true", "Effectiveness generated candidates: 1", "br create --dry-run"} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdown missing %q\n%s", want, got)
		}
	}
}

func TestQueueDryIdeationDryRunCommandsDoNotMutate(t *testing.T) {
	t.Parallel()
	got := buildQueueDryIdeationReport(fixtureQueueDryDiagnostic(true), fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})
	if got.Roadmap == nil || len(got.Roadmap.CommandPreview) == 0 {
		t.Fatalf("roadmap commands empty: %+v", got.Roadmap)
	}
	for _, command := range got.Roadmap.CommandPreview {
		if !strings.Contains(command, "br create --dry-run") {
			t.Fatalf("command %q is not dry-run", command)
		}
	}
}

func TestQueueDryIdeationCreateBeadsRequiresConfirmation(t *testing.T) {
	t.Parallel()
	got := buildQueueDryIdeationReport(fixtureQueueDryDiagnostic(true), fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{
		Requested:   true,
		CreateBeads: true,
	})

	if got.Status != "creation_blocked" {
		t.Fatalf("Status=%q, want creation_blocked", got.Status)
	}
	if got.Creation == nil || got.Creation.Success {
		t.Fatalf("Creation=%+v, want blocked creation report", got.Creation)
	}
	if !containsQueueDryCreationError(got.Creation, "creation_confirmation_required") {
		t.Fatalf("Creation=%+v, want explicit confirmation error", got.Creation)
	}
	if !containsQueueDryRecommendation(got.NextActions, "resolve_creation_gate") {
		t.Fatalf("next actions=%+v, want creation gate action", got.NextActions)
	}
}

func TestQueueDryIdeationTempWorkspaceGate(t *testing.T) {
	t.Parallel()
	requireQueueDryGateCommand(t, "br")
	requireQueueDryGateCommand(t, "bv")
	requireQueueDryGateCommand(t, "git")
	optionalStub := func(ctx context.Context, snapshot *ideaplan.IdeaEvidenceSnapshot, opts ideaplan.OptionalAdapterOptions) {
		snapshot.RecordSource(ideaplan.CandidateSource{ID: "cass:search", Kind: ideaplan.SourceCASS, Available: true, Evidence: []string{"cass search fixture"}})
		snapshot.RecordSource(ideaplan.CandidateSource{ID: "cm:context", Kind: ideaplan.SourceCM, Available: true, Evidence: []string{"cm context fixture"}})
	}

	const scenarioID = "queue-dry-temp-workspace-gate"
	projectDir := t.TempDir()
	artifactPath := filepath.Join(projectDir, "queue-dry-gate-report.json")
	failurePath := filepath.Join(projectDir, "failure.txt")
	mustWriteFile(t, filepath.Join(projectDir, "AGENTS.md"), []byte("# Test agent instructions\n"))
	mustWriteFile(t, filepath.Join(projectDir, "README.md"), []byte("# Queue dry temp workspace\n"))
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "init")
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "config", "user.email", "queue-dry@example.test")
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "config", "user.name", "Queue Dry Test")
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "add", "AGENTS.md", "README.md")
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "commit", "-m", "seed queue dry fixture")
	runQueueDryGateCommand(t, projectDir, failurePath, "br", "init", "--json")

	closedID := createQueueDryGateBead(t, projectDir, failurePath, "Closed idea-wizard family")
	runQueueDryGateCommand(t, projectDir, failurePath, "br", "close", closedID, "--reason", "seeded closed family")
	runQueueDryGateCommand(t, projectDir, failurePath, "br", "sync", "--flush-only")
	if ready := queueDryGateReadyIDs(t, projectDir, failurePath); len(ready) != 0 {
		t.Fatalf("ready before dry-run=%v, want empty queue", ready)
	}

	report := collectQueueDryReport(projectDir, "", time.Now().UTC(), 24*time.Hour, 0, time.Minute, 5)
	if !report.QueueDry {
		t.Fatalf("QueueDry=false, evidence=%+v warnings=%v errors=%v", report.Evidence, report.Warnings, report.Errors)
	}
	dryRun := collectQueueDryIdeationReport(projectDir, report, QueueDryIdeationOptions{
		Requested:       true,
		PlanVersion:     scenarioID + "-dry-run",
		collectOptional: optionalStub,
	})
	if dryRun.Roadmap == nil || dryRun.Roadmap.RenderedCount == 0 {
		t.Fatalf("dry-run roadmap=%+v, want rendered candidates", dryRun.Roadmap)
	}
	if dryRun.Creation == nil || !dryRun.Creation.DryRun || len(dryRun.Creation.RemainingCommands) == 0 {
		t.Fatalf("dry-run creation=%+v, want non-mutating command preview", dryRun.Creation)
	}
	if !containsWarning(dryRun.Warnings, "agent_mail:reservations") {
		t.Fatalf("warnings=%v, want degraded Agent Mail source marker", dryRun.Warnings)
	}
	if ready := queueDryGateReadyIDs(t, projectDir, failurePath); len(ready) != 0 {
		t.Fatalf("ready after dry-run=%v, want no Beads mutation", ready)
	}

	blocked := collectQueueDryIdeationReport(projectDir, report, QueueDryIdeationOptions{
		Requested:       true,
		CreateBeads:     true,
		ConfirmCreate:   true,
		PlanVersion:     scenarioID + "-blocked-create",
		collectOptional: optionalStub,
	})
	if blocked.Status != "creation_blocked" || !containsQueueDryCreationError(blocked.Creation, "creation_blocked_by_guard") {
		t.Fatalf("blocked status=%q creation=%+v, want guard-blocked degraded creation", blocked.Status, blocked.Creation)
	}
	if ready := queueDryGateReadyIDs(t, projectDir, failurePath); len(ready) != 0 {
		t.Fatalf("ready after degraded create=%v, want no Beads mutation", ready)
	}

	creation := ideaplan.RunBeadCreation(context.Background(), queueDryGateCreationPlan(), ideaplan.BeadCreationOptions{
		ProjectDir:      projectDir,
		PlanVersion:     scenarioID + "-confirmed-create",
		CreateRequested: true,
		Confirmed:       true,
		AllowCreate:     true,
	})
	if !creation.Success || len(creation.Created) != 1 {
		t.Fatalf("creation=%+v, want one created bead and skipped duplicate", creation)
	}
	if len(creation.SkippedCandidates) != 1 {
		t.Fatalf("skipped=%v, want one duplicate candidate skipped", creation.SkippedCandidates)
	}
	readyAfterCreate := queueDryGateReadyIDs(t, projectDir, failurePath)
	if !containsStringSlice(readyAfterCreate, creation.Created[0].BeadID) {
		t.Fatalf("ready after create=%v, want created bead %s", readyAfterCreate, creation.Created[0].BeadID)
	}
	cycles := queueDryGateDependencyCycles(t, projectDir, failurePath)
	if cycles.Count != 0 {
		t.Fatalf("dependency cycles=%+v, want none", cycles)
	}
	triage := queueDryGateBVTriage(t, projectDir, failurePath)
	if triage.Triage.QuickRef.ActionableCount == 0 {
		t.Fatalf("bv actionable count=0, want created bead visible in triage")
	}
	if triage.Triage.ProjectHealth.Graph.HasCycles {
		t.Fatalf("bv graph reports cycles after controlled creation")
	}

	readyID := createQueueDryGateBead(t, projectDir, failurePath, "Existing ready work wins")
	runQueueDryGateCommand(t, projectDir, failurePath, "br", "sync", "--flush-only")
	nonDryReady := queueDryGateReadyIDs(t, projectDir, failurePath)
	if !containsStringSlice(nonDryReady, readyID) {
		t.Fatalf("ready after non-dry seed=%v, want %s", nonDryReady, readyID)
	}
	nonDryReport := queueDryGateNonDryReport(projectDir, nonDryReady)
	if nonDryReport.QueueDry {
		t.Fatalf("QueueDry=true after ready bead %s, want non-dry queue", readyID)
	}
	skipped := collectQueueDryIdeationReport(projectDir, nonDryReport, QueueDryIdeationOptions{
		Requested:       true,
		CreateBeads:     true,
		ConfirmCreate:   true,
		collectOptional: optionalStub,
	})
	if skipped.Status != "skipped_ready_work" || skipped.Creation != nil {
		t.Fatalf("skipped=%+v, want ready work to win without creation", skipped)
	}

	artifact := map[string]any{
		"scenario_id":                scenarioID,
		"command":                    "ntm work queue-dry --ideate --format=json",
		"exit_code":                  0,
		"rendered_candidate_count":   dryRun.Roadmap.RenderedCount,
		"created_bead_count":         len(creation.Created),
		"duplicate_suppressed_count": dryRun.Guard.DuplicateSuppressedCount + len(creation.SkippedCandidates),
		"artifact_path":              artifactPath,
	}
	data, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		t.Fatalf("marshal artifact: %v", err)
	}
	if err := os.WriteFile(artifactPath, data, 0644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}
	t.Logf("scenario_id=%s command=%q exit_code=0 rendered_candidate_count=%d created_bead_count=%d duplicate_suppressed_count=%d artifact=%s",
		scenarioID,
		artifact["command"],
		dryRun.Roadmap.RenderedCount,
		len(creation.Created),
		artifact["duplicate_suppressed_count"],
		artifactPath,
	)
}

// bd-rezrw: `ntm work queue-dry` must feed its stand-down verdict the
// worktree, inbox, and ownership evidence it can observe. This drives the
// cobra command in a real git + br + bv workspace; only Agent Mail is
// stubbed, through the command's own seams. The first run is the control: the
// same workspace is safe to stand down until a file is left uncommitted,
// urgent mail is left unacknowledged, or the operator holds a bead itself.
func TestWorkQueueDryStandDownReadsWorktreeMailAndOwnership(t *testing.T) {
	requireQueueDryGateCommand(t, "br")
	requireQueueDryGateCommand(t, "bv")
	requireQueueDryGateCommand(t, "git")
	const agent = "TopazDeer"

	projectDir := t.TempDir()
	failurePath := filepath.Join(t.TempDir(), "failure.txt")
	run := func(name string, args ...string) []byte {
		t.Helper()
		return runQueueDryGateCommand(t, projectDir, failurePath, name, args...)
	}
	commitAll := func() {
		t.Helper()
		run("git", "add", "-A")
		run("git", "commit", "-q", "-m", "queue-dry stand-down fixture")
	}
	mustWriteFile(t, filepath.Join(projectDir, "README.md"), []byte("# queue-dry stand-down\n"))
	run("git", "init", "-q")
	run("git", "config", "user.email", "queue-dry@example.test")
	run("git", "config", "user.name", "Queue Dry Test")
	run("br", "init", "--json")
	run("br", "sync", "--flush-only")
	commitAll()

	var inbox []agentmail.InboxMessage
	oldNewClient, oldFetchReservations, oldFetchInbox := queueDryNewAgentMailClient, queueDryFetchActiveReservations, commitReadyFetchInbox
	t.Cleanup(func() {
		queueDryNewAgentMailClient, queueDryFetchActiveReservations, commitReadyFetchInbox = oldNewClient, oldFetchReservations, oldFetchInbox
	})
	queueDryNewAgentMailClient = func(string) *agentmail.Client {
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	queueDryFetchActiveReservations = func(context.Context, *agentmail.Client, string, string, bool) ([]agentmail.FileReservation, error) {
		return nil, nil
	}
	commitReadyFetchInbox = func(_ context.Context, _ *agentmail.Client, opts agentmail.FetchInboxOptions) ([]agentmail.InboxMessage, error) {
		if opts.AgentName != agent {
			t.Errorf("inbox fetched for %q, want the --agent identity %q", opts.AgentName, agent)
		}
		return inbox, nil
	}
	t.Chdir(projectDir)

	queueDryReport := func(t *testing.T) (QueueDryResponse, string) {
		t.Helper()
		cmd := newWorkCmd()
		cmd.SetArgs([]string{"queue-dry", "--format=json", "--agent=" + agent})
		out, err := captureStdout(t, cmd.Execute)
		if err != nil {
			t.Fatalf("ntm work queue-dry: %v\n%s", err, out)
		}
		var report QueueDryResponse
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("decode queue-dry JSON: %v\n%s", err, out)
		}
		return report, out
	}
	queueDry := func(t *testing.T) QueueDryResponse {
		t.Helper()
		report, out := queueDryReport(t)
		if !report.QueueDry || !report.Evidence.Reservations.Available || !report.Evidence.Git.Available || !report.Evidence.Mail.Available {
			t.Fatalf("fixture premise: want a verified dry queue with git and Agent Mail evidence, got %s", out)
		}
		return report
	}
	assertSafe := func(t *testing.T, report QueueDryResponse) {
		t.Helper()
		if !report.Quiescence.SafeToStandDown || report.Quiescence.State != assurance.QuiescenceQueueDry {
			t.Fatalf("quiescence = %+v, want safe queue_dry (evidence %+v)", report.Quiescence, report.Evidence)
		}
	}

	t.Run("clean worktree and quiet inbox stand down", func(t *testing.T) {
		assertSafe(t, queueDry(t))
	})

	t.Run("uncommitted file blocks stand-down", func(t *testing.T) {
		mustWriteFile(t, filepath.Join(projectDir, "notes.txt"), []byte("unfinished\n"))
		report := queueDry(t)
		if report.Quiescence.SafeToStandDown || !containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescenceDirtyWorktree) {
			t.Fatalf("quiescence = %+v, want unsafe with %s (git evidence %+v)", report.Quiescence, assurance.ReasonQuiescenceDirtyWorktree, report.Evidence.Git)
		}
		commitAll()
		assertSafe(t, queueDry(t))
	})

	t.Run("urgent unacknowledged mail blocks stand-down", func(t *testing.T) {
		inbox = []agentmail.InboxMessage{{ID: 41, Subject: "hold: schema change", From: "QuietSpire", Importance: "urgent", AckRequired: true}}
		report := queueDry(t)
		if report.Quiescence.SafeToStandDown ||
			!containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescenceUrgentMail) ||
			!containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescencePendingAckMail) {
			t.Fatalf("quiescence = %+v, want unsafe with urgent_mail and pending_ack_mail (mail evidence %+v)", report.Quiescence, report.Evidence.Mail)
		}
		// Once acknowledged the same message no longer holds the swarm.
		handled := agentmail.FlexTime{Time: time.Now().UTC()}
		inbox[0].ReadAt, inbox[0].AcknowledgedAt = &handled, &handled
		assertSafe(t, queueDry(t))
		inbox = nil
	})

	// bd-hsh9e: bv's quick_ref.actionable_count includes in-progress beads
	// while `br ready` does not, so while bv answered, any in-progress bead
	// read as ready work and the in-progress states were never reached. With
	// the real bv answering, the operator's own bead is blocked_by_self, a
	// peer's is blocked_by_peer, and only open unblocked work is ready_work.
	t.Run("in-progress beads reach their own states while bv answers", func(t *testing.T) {
		bv.InvalidateTriageCache()
		t.Cleanup(bv.InvalidateTriageCache)
		id := createQueueDryGateBead(t, projectDir, failurePath, "Operator-held work")
		run("br", "update", id, "--status", "in_progress", "--assignee", agent)
		run("br", "sync", "--flush-only")
		commitAll()

		// The field condition: bv counts the claimed bead as actionable.
		triage, err := bv.GetTriageWithTimeout(projectDir, 30*time.Second)
		if err != nil || triage.Triage.QuickRef.ActionableCount != 1 || triage.Triage.QuickRef.InProgressCount != 1 {
			t.Fatalf("fixture premise: want bv to report the in-progress bead as actionable, got %+v, %v", triage, err)
		}
		bv.InvalidateTriageCache()

		report := queueDry(t)
		if report.Evidence.TriageError != "" {
			t.Fatalf("fixture premise: bv triage must answer, got %q", report.Evidence.TriageError)
		}
		if report.Evidence.ActionableCount != 0 || report.Evidence.ReadyCount != 0 || report.Evidence.InProgressCount != 1 || report.Evidence.OwnedInProgressCount != 1 ||
			report.Quiescence.State != assurance.QuiescenceBlockedBySelf || report.Quiescence.SafeToStandDown {
			t.Fatalf("actionable=%d ready=%d in_progress=%d owned=%d quiescence=%+v, want blocked_by_self",
				report.Evidence.ActionableCount, report.Evidence.ReadyCount, report.Evidence.InProgressCount, report.Evidence.OwnedInProgressCount, report.Quiescence)
		}

		run("br", "update", id, "--assignee", "QuietSpire")
		run("br", "sync", "--flush-only")
		commitAll()
		bv.InvalidateTriageCache()
		report = queueDry(t)
		if report.Evidence.OwnedInProgressCount != 0 || report.Quiescence.State != assurance.QuiescenceBlockedByPeer || report.Quiescence.SafeToStandDown {
			t.Fatalf("owned=%d quiescence=%+v, want blocked_by_peer for a peer's in-progress bead", report.Evidence.OwnedInProgressCount, report.Quiescence)
		}

		// Unclaimed work is still ready work.
		createQueueDryGateBead(t, projectDir, failurePath, "Unclaimed work")
		run("br", "sync", "--flush-only")
		commitAll()
		bv.InvalidateTriageCache()
		report, out := queueDryReport(t)
		if report.QueueDry || report.Evidence.ReadyCount != 1 || report.Quiescence.SafeToStandDown ||
			!containsReasonCode(report.Quiescence.ReasonCodes, assurance.ReasonQuiescenceReadyWork) {
			t.Fatalf("want unsafe with ready_work for an open unblocked bead, got %s", out)
		}
	})
}

func TestApplyCommitLintReportCopiesFindings(t *testing.T) {
	t.Parallel()
	report := CommitReadyResponse{
		Success: true,
		Agent:   "YellowBluff",
	}
	lintReport := commitlint.Report{
		SafeToCommit: false,
		Summary:      commitlint.Summary{Critical: 1},
		Findings: []commitlint.Finding{{
			Code:     "stale_beads_export",
			Severity: commitlint.SeverityCritical,
			Summary:  "beads export is stale",
		}},
		Notes: []string{"advisory only"},
	}

	applyCommitLintReport(&report, lintReport)

	if report.SafeToCommit {
		t.Fatalf("SafeToCommit=true, want false")
	}
	if report.Summary.Critical != 1 {
		t.Fatalf("Summary=%+v, want one critical", report.Summary)
	}
	if !containsCommitReadyFinding(report.Findings, "stale_beads_export") {
		t.Fatalf("findings=%v, want stale_beads_export", report.Findings)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("Errors=%v, want one critical status", report.Errors)
	}
}

func TestApplyCommitLintReportKeepsEmptyFindingsArray(t *testing.T) {
	t.Parallel()
	report := CommitReadyResponse{Success: true}

	applyCommitLintReport(&report, commitlint.Report{SafeToCommit: true})

	if report.Findings == nil {
		t.Fatal("Findings=nil, want empty machine-readable array")
	}
}

func TestAppendCommitReadyFindingMarksCriticalUnsafe(t *testing.T) {
	t.Parallel()
	report := CommitReadyResponse{
		Success:      true,
		SafeToCommit: true,
	}

	appendCommitReadyFinding(&report, commitlint.Finding{
		Code:     "agent_mail_unavailable",
		Severity: commitlint.SeverityCritical,
		Summary:  "Agent Mail unavailable",
	})

	if report.SafeToCommit {
		t.Fatalf("SafeToCommit=true, want false")
	}
	if report.Summary.Critical != 1 {
		t.Fatalf("Summary=%+v, want one critical", report.Summary)
	}
	if !containsCommitReadyFinding(report.Findings, "agent_mail_unavailable") {
		t.Fatalf("findings=%v, want agent_mail_unavailable", report.Findings)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("Errors=%v, want one critical status", report.Errors)
	}
}

func TestCollectCommitReadyReservationsHealthyCoordination(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldFetchReservations := queueDryFetchActiveReservations
	oldHealthCheck := queueDryAgentMailHealthCheck
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryFetchActiveReservations = oldFetchReservations
		queueDryAgentMailHealthCheck = oldHealthCheck
	})

	now := time.Now().UTC()
	queueDryNewAgentMailClient = func(projectDir string) *agentmail.Client {
		if projectDir != "/repo" {
			t.Fatalf("projectDir=%q, want /repo", projectDir)
		}
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	queueDryFetchActiveReservations = func(ctx context.Context, client *agentmail.Client, projectKey, agentName string, allAgents bool) ([]agentmail.FileReservation, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("reservation lookup should have a deadline")
		}
		if projectKey != "/repo" || agentName != "" || !allAgents {
			t.Fatalf("lookup args project=%q agent=%q allAgents=%v", projectKey, agentName, allAgents)
		}
		return []agentmail.FileReservation{{
			ID:          7,
			PathPattern: "internal/cli/work.go",
			AgentName:   "TopazDeer",
			Exclusive:   true,
			CreatedTS:   agentmail.FlexTime{Time: now},
			ExpiresTS:   agentmail.FlexTime{Time: now.Add(time.Hour)},
		}}, nil
	}
	queueDryAgentMailHealthCheck = func(context.Context, *agentmail.Client) (*agentmail.HealthStatus, error) {
		t.Fatal("health check should not run after successful reservation lookup")
		return nil, nil
	}

	views, evidence := collectCommitReadyReservations("/repo", true)
	if len(views) != 1 || views[0].AgentName != "TopazDeer" {
		t.Fatalf("views=%+v, want TopazDeer reservation", views)
	}
	if !evidence.Available || evidence.Count != 1 || evidence.Status != "available" {
		t.Fatalf("evidence=%+v, want available reservation evidence", evidence)
	}
	if evidence.Coordination == nil || evidence.Coordination.Status != "verified" || evidence.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want verified and mutation allowed", evidence.Coordination)
	}
}

func TestCollectCommitReadyReservationsTimeoutBlocksMutation(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldFetchReservations := queueDryFetchActiveReservations
	oldHealthCheck := queueDryAgentMailHealthCheck
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryFetchActiveReservations = oldFetchReservations
		queueDryAgentMailHealthCheck = oldHealthCheck
	})

	queueDryNewAgentMailClient = func(string) *agentmail.Client {
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	queueDryFetchActiveReservations = func(context.Context, *agentmail.Client, string, string, bool) ([]agentmail.FileReservation, error) {
		return nil, errors.New("listing reservations: resources/read failed: request timed out")
	}
	queueDryAgentMailHealthCheck = func(context.Context, *agentmail.Client) (*agentmail.HealthStatus, error) {
		return &agentmail.HealthStatus{
			Status:      "ok",
			HealthLevel: "green",
			Recovery: &agentmail.RecoveryStatus{
				Mode:       "degraded_read_only",
				NextAction: "Run `am doctor repair`",
			},
		}, nil
	}

	views, evidence := collectCommitReadyReservations("/repo", true)
	if len(views) != 0 {
		t.Fatalf("views=%+v, want none on lookup failure", views)
	}
	if evidence.Available || evidence.Status != "lookup_timeout_health_ok" {
		t.Fatalf("evidence=%+v, want unavailable timeout with health reachable", evidence)
	}
	if evidence.Coordination == nil || !evidence.Coordination.ReadOnlySafe || !evidence.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want read-only diagnostics with mutation blocked", evidence.Coordination)
	}
	if !strings.Contains(evidence.Coordination.Remediation, "am doctor repair") {
		t.Fatalf("remediation=%q, want recovery guidance", evidence.Coordination.Remediation)
	}
}

func TestCollectCommitReadyMailUnavailableBlocksMutation(t *testing.T) {
	oldNewClient := queueDryNewAgentMailClient
	oldHealthCheck := queueDryAgentMailHealthCheck
	oldFetchInbox := commitReadyFetchInbox
	t.Cleanup(func() {
		queueDryNewAgentMailClient = oldNewClient
		queueDryAgentMailHealthCheck = oldHealthCheck
		commitReadyFetchInbox = oldFetchInbox
	})

	queueDryNewAgentMailClient = func(string) *agentmail.Client {
		return agentmail.NewClient(agentmail.WithBaseURL("http://127.0.0.1:1/"))
	}
	commitReadyFetchInbox = func(ctx context.Context, client *agentmail.Client, opts agentmail.FetchInboxOptions) ([]agentmail.InboxMessage, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("inbox lookup should have a deadline")
		}
		if opts.ProjectKey != "/repo" || opts.AgentName != "TopazDeer" || !opts.UrgentOnly {
			t.Fatalf("opts=%+v, want urgent inbox check for TopazDeer", opts)
		}
		return nil, errors.New("fetch_inbox: connection refused")
	}
	queueDryAgentMailHealthCheck = func(context.Context, *agentmail.Client) (*agentmail.HealthStatus, error) {
		return nil, errors.New("health_check: connection refused")
	}

	views, evidence := collectCommitReadyMail("/repo", "TopazDeer")
	if len(views) != 0 {
		t.Fatalf("views=%+v, want none on inbox failure", views)
	}
	if evidence.Available || evidence.Agent != "TopazDeer" {
		t.Fatalf("evidence=%+v, want unavailable TopazDeer evidence", evidence)
	}
	if evidence.Coordination == nil || !evidence.Coordination.ReadOnlySafe || !evidence.Coordination.MutationBlocked {
		t.Fatalf("coordination=%+v, want read-only diagnostics with mutation blocked", evidence.Coordination)
	}
	if !strings.Contains(evidence.Coordination.Remediation, "start or restart Agent Mail") {
		t.Fatalf("remediation=%q, want restart guidance", evidence.Coordination.Remediation)
	}
	if !containsWarning(evidence.Diagnostics, "health_check failed") {
		t.Fatalf("diagnostics=%v, want health_check failure", evidence.Diagnostics)
	}
}

func fixtureQueueDryDiagnostic(dry bool) QueueDryResponse {
	report := QueueDryResponse{
		Success:  true,
		QueueDry: dry,
		Project:  "/repo",
		Evidence: QueueDryEvidence{
			CountsVerified: true,
			Sync: QueueDrySyncStatus{
				Status: "in_sync",
			},
			Reservations: QueueDryReservations{
				Available: true,
			},
		},
	}
	if dry {
		report.Evidence.ReadyCount = 0
		report.Evidence.ActionableCount = 0
	} else {
		report.Evidence.ReadyCount = 1
		report.Evidence.ActionableCount = 1
	}
	report.Quiescence = evaluateQueueDryQuiescence(report)
	report.Recommendations = buildQueueDryRecommendations(report)
	return report
}

func fixtureQueueDryIdeationSnapshot() ideaplan.IdeaEvidenceSnapshot {
	snapshot := ideaplan.NewIdeaEvidenceSnapshot("/repo")
	snapshot.Queue.CountsVerified = true
	snapshot.Queue.OpenCount = 0
	snapshot.Queue.ReadyCount = 0
	snapshot.Queue.ActionableCount = 0
	snapshot.Candidates = []ideaplan.IdeaCandidate{
		{
			ID:        "cli-dry-run",
			Title:     "Queue-dry CLI dry-run preview",
			Summary:   "Expose a duplicate-aware queue-dry roadmap preview through the existing work CLI.",
			Labels:    []string{"cli", "queue-dry"},
			Keywords:  []string{"cli", "operator", "queue", "dry", "test"},
			SourceIDs: []string{"manual:fixture"},
			Evidence:  []string{"queue is dry and operator requested a dry-run ideation preview"},
			Overlap: ideaplan.OverlapVerdict{
				Kind:       ideaplan.OverlapNovel,
				Confidence: 0.9,
				Evidence:   []string{"fixture candidate is intentionally novel"},
			},
		},
	}
	snapshot.RecordSource(ideaplan.CandidateSource{
		ID:        "manual:fixture",
		Kind:      ideaplan.SourceManual,
		Available: true,
		Evidence:  []string{"test fixture"},
	})
	return snapshot
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func mustChtimes(t *testing.T, path string, atime, mtime time.Time) {
	t.Helper()
	if err := os.Chtimes(path, atime, mtime); err != nil {
		t.Fatalf("Chtimes(%q): %v", path, err)
	}
}

func requireQueueDryGateCommand(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s not available: %v", name, err)
	}
}

func runQueueDryGateCommand(t *testing.T, dir, failurePath, name string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err == nil {
		return output
	}
	command := strings.TrimSpace(name + " " + strings.Join(args, " "))
	exitCode := queueDryGateExitCode(err)
	contents := strings.Join([]string{
		"command: " + command,
		"exit_code: " + strconv.Itoa(exitCode),
		"error: " + err.Error(),
		"stdout:",
		string(output),
		"stderr:",
		stderr.String(),
	}, "\n")
	if writeErr := os.WriteFile(failurePath, []byte(contents), 0644); writeErr != nil {
		t.Logf("write failure artifact %s: %v", failurePath, writeErr)
	}
	t.Fatalf("command failed: %s\nexit_code=%d\nartifact=%s\nstdout:\n%s\nstderr:\n%s", command, exitCode, failurePath, string(output), stderr.String())
	return nil
}

func queueDryGateExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func createQueueDryGateBead(t *testing.T, dir, failurePath, title string) string {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "br", "create", title, "-t", "task", "-p", "2", "--json")
	id, err := parseQueueDryGateCreatedID(output)
	if err != nil {
		t.Fatalf("parse created bead: %v\noutput:\n%s", err, string(output))
	}
	return id
}

func parseQueueDryGateCreatedID(output []byte) (string, error) {
	var issue struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &issue); err == nil && issue.ID != "" {
		return issue.ID, nil
	}
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &issues); err == nil && len(issues) > 0 && issues[0].ID != "" {
		return issues[0].ID, nil
	}
	return "", errors.New("br create JSON did not include id")
}

func queueDryGateReadyIDs(t *testing.T, dir, failurePath string) []string {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "br", "ready", "--json")
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &issues); err != nil {
		t.Fatalf("parse br ready JSON: %v\noutput:\n%s", err, string(output))
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue.ID != "" {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

type queueDryGateCycles struct {
	Count int `json:"count"`
}

func queueDryGateDependencyCycles(t *testing.T, dir, failurePath string) queueDryGateCycles {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "br", "dep", "cycles", "--json")
	var cycles queueDryGateCycles
	if err := json.Unmarshal(output, &cycles); err != nil {
		t.Fatalf("parse br dep cycles JSON: %v\noutput:\n%s", err, string(output))
	}
	return cycles
}

type queueDryGateTriage struct {
	Triage struct {
		QuickRef struct {
			ActionableCount int `json:"actionable_count"`
		} `json:"quick_ref"`
		ProjectHealth struct {
			Graph struct {
				HasCycles bool `json:"has_cycles"`
			} `json:"graph"`
		} `json:"project_health"`
	} `json:"triage"`
}

func queueDryGateBVTriage(t *testing.T, dir, failurePath string) queueDryGateTriage {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "bv", "--robot-triage")
	var triage queueDryGateTriage
	if err := json.Unmarshal(output, &triage); err != nil {
		t.Fatalf("parse bv triage JSON: %v\noutput:\n%s", err, string(output))
	}
	return triage
}

func queueDryGateNonDryReport(projectDir string, readyIDs []string) QueueDryResponse {
	report := QueueDryResponse{
		Success:  true,
		Project:  projectDir,
		QueueDry: false,
		Evidence: QueueDryEvidence{
			OpenCount:       len(readyIDs),
			ActionableCount: len(readyIDs),
			ReadyCount:      len(readyIDs),
			CountsVerified:  true,
			TriageTopIDs:    append([]string(nil), readyIDs...),
			Reservations:    QueueDryReservations{Available: true},
		},
	}
	report.Recommendations = buildQueueDryRecommendations(report)
	return report
}

func queueDryGateCreationPlan() ideaplan.RoadmapPlan {
	return ideaplan.RoadmapPlan{
		PlanID:        "queue-dry-temp-workspace-gate",
		DryRun:        true,
		Decision:      ideaplan.RankingDecisionIdeate,
		Summary:       "controlled temp workspace creation plan",
		RenderedCount: 2,
		ProposedBeads: []ideaplan.ProposedBead{
			{
				Ref:                  "${BEAD_ID_TEMP_GATE}",
				CandidateID:          "temp-workspace-gate",
				Rank:                 1,
				Score:                3.2,
				Title:                "Queue-dry temp workspace creation gate",
				IssueType:            "task",
				Priority:             2,
				Labels:               []string{"idea-wizard", "queue-dry", "testing"},
				Description:          "Validate explicit queue-dry bead creation against an isolated temp workspace.",
				AcceptanceCriteria:   []string{"created bead is visible to br ready", "bv triage reports no graph cycles"},
				VerificationCommands: []string{"br ready --json", "bv --robot-triage"},
				NonGoals:             []string{"do not write outside the temp workspace"},
				Overlap:              ideaplan.OverlapVerdict{Kind: ideaplan.OverlapNovel, Confidence: 0.9},
			},
			{
				Ref:                  "${BEAD_ID_DUPLICATE}",
				CandidateID:          "duplicate-temp-workspace-gate",
				Rank:                 2,
				Score:                1.0,
				Title:                "Duplicate temp workspace gate",
				IssueType:            "task",
				Priority:             2,
				Description:          "Duplicate candidate that must not be created.",
				AcceptanceCriteria:   []string{"duplicate candidate is skipped"},
				VerificationCommands: []string{"br ready --json"},
				Overlap:              ideaplan.OverlapVerdict{Kind: ideaplan.OverlapLikelyDuplicate, Confidence: 0.95},
			},
		},
	}
}

func containsStringSlice(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func containsReasonCode(items []assurance.ReasonCode, target assurance.ReasonCode) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func containsWarning(items []string, substr string) bool {
	for _, item := range items {
		if strings.Contains(item, substr) {
			return true
		}
	}
	return false
}

func findQueueDrySource(items []ideaplan.CandidateSource, target string) *ideaplan.CandidateSource {
	for i := range items {
		if items[i].ID == target {
			return &items[i]
		}
	}
	return nil
}

func containsQueueDryValidationNote(items []ideaplan.ValidationNote, substr string) bool {
	for _, item := range items {
		if strings.Contains(item.SourceID, substr) || strings.Contains(item.Message, substr) {
			return true
		}
	}
	return false
}

func stubQueueDryCollectOptional(t *testing.T, fn func(context.Context, *ideaplan.IdeaEvidenceSnapshot, ideaplan.OptionalAdapterOptions)) func() {
	t.Helper()
	previous := queueDryCollectOptional
	queueDryCollectOptional = fn
	return func() {
		queueDryCollectOptional = previous
	}
}

func containsQueueDryRecommendation(items []QueueDryRecommendation, target string) bool {
	for _, item := range items {
		if item.Code == target {
			return true
		}
	}
	return false
}

func containsQueueDryCreationError(report *ideaplan.BeadCreationReport, target string) bool {
	if report == nil {
		return false
	}
	for _, item := range report.Errors {
		if item.Code == target {
			return true
		}
	}
	return false
}

func containsCommitReadyFinding(items []commitlint.Finding, target string) bool {
	for _, item := range items {
		if item.Code == target {
			return true
		}
	}
	return false
}

// --- reality-bridge W1 lane B1: target-project parent resolution + truthful
// dry_run (queue-dry --create-beads). These tests use throwaway br workspaces
// under t.TempDir() and never touch this repository's own .beads database.

// bannedQueueDryParentLiteral is NTM's own historical idea-wizard epic id,
// assembled at runtime so the repo-wide grep gate for the literal stays clean
// while these tests still pin its ABSENCE from queue-dry output.
var bannedQueueDryParentLiteral = strings.Join([]string{"bd", "e7xm1"}, "-")

func newQueueDryParentWorkspace(t *testing.T) (string, string) {
	t.Helper()
	requireQueueDryGateCommand(t, "br")
	requireQueueDryGateCommand(t, "git")
	projectDir := t.TempDir()
	failurePath := filepath.Join(projectDir, "failure.txt")
	runQueueDryGateCommand(t, projectDir, failurePath, "git", "init")
	runQueueDryGateCommand(t, projectDir, failurePath, "br", "init", "--json")
	return projectDir, failurePath
}

func createQueueDryParentEpic(t *testing.T, dir, failurePath, title string) string {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "br", "create", title, "-t", "epic", "-p", "1", "--json")
	id, err := parseQueueDryGateCreatedID(output)
	if err != nil {
		t.Fatalf("parse created epic: %v\noutput:\n%s", err, string(output))
	}
	return id
}

func countQueueDryWorkspaceBeads(t *testing.T, dir, failurePath string) int {
	t.Helper()
	output := runQueueDryGateCommand(t, dir, failurePath, "br", "list", "--status", "all", "--all", "--limit", "0", "--json")
	var issues []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(output, &issues); err != nil {
		var wrapped struct {
			Issues []struct {
				ID string `json:"id"`
			} `json:"issues"`
		}
		if err := json.Unmarshal(output, &wrapped); err != nil {
			t.Fatalf("parse br list JSON: %v\noutput:\n%s", err, string(output))
		}
		return len(wrapped.Issues)
	}
	return len(issues)
}

func mustMarshalQueueDryIdeation(t *testing.T, report QueueDryIdeationReport) string {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal ideation report: %v", err)
	}
	return string(data)
}

func TestQueueDryIdeationParentDetectedFromTargetProjectEpic(t *testing.T) {
	t.Parallel()
	projectDir, failurePath := newQueueDryParentWorkspace(t)
	epicID := createQueueDryParentEpic(t, projectDir, failurePath, "Target project epic")

	report := fixtureQueueDryDiagnostic(true)
	report.Project = projectDir

	got := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})

	if got.ParentResolution == nil || got.ParentResolution.Source != ideaplan.ParentSourceDetectedEpic || got.ParentResolution.ParentID != epicID {
		t.Fatalf("parent resolution=%+v, want detected_epic %s from the TARGET project", got.ParentResolution, epicID)
	}
	if got.Roadmap == nil || got.Roadmap.ParentID != epicID {
		t.Fatalf("roadmap parent=%+v, want %s", got.Roadmap, epicID)
	}
	for _, bead := range got.Roadmap.ProposedBeads {
		if bead.Parent != epicID {
			t.Fatalf("proposed bead parent=%q, want target-project epic %s", bead.Parent, epicID)
		}
	}
	if payload := mustMarshalQueueDryIdeation(t, got); strings.Contains(payload, bannedQueueDryParentLiteral) {
		t.Fatalf("ideation report references banned NTM epic literal %q", bannedQueueDryParentLiteral)
	}
}

func TestQueueDryIdeationParentAmbiguousWithTwoOpenEpics(t *testing.T) {
	t.Parallel()
	projectDir, failurePath := newQueueDryParentWorkspace(t)
	epicA := createQueueDryParentEpic(t, projectDir, failurePath, "Epic candidate A")
	epicB := createQueueDryParentEpic(t, projectDir, failurePath, "Epic candidate B")

	report := fixtureQueueDryDiagnostic(true)
	report.Project = projectDir

	got := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})

	if got.ParentResolution == nil || got.ParentResolution.Source != ideaplan.ParentSourceAmbiguous || got.ParentResolution.ParentID != "" {
		t.Fatalf("parent resolution=%+v, want ambiguous with no parent guessed", got.ParentResolution)
	}
	if got.Roadmap == nil || got.Roadmap.ParentID != "" {
		t.Fatalf("roadmap parent=%+v, want empty parent when epics are ambiguous", got.Roadmap)
	}
	for _, bead := range got.Roadmap.ProposedBeads {
		if bead.Parent != "" {
			t.Fatalf("proposed bead parent=%q, want none when ambiguous", bead.Parent)
		}
	}
	warning := got.ParentResolution.Warning
	for _, want := range []string{epicA, epicB, "--parent"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("ambiguity warning=%q, want it to mention %q", warning, want)
		}
	}
	if !containsWarning(got.Warnings, "parent_resolution") {
		t.Fatalf("envelope warnings=%v, want the parent_resolution ambiguity warning", got.Warnings)
	}
}

func TestQueueDryIdeationParentFlagOverridesDetection(t *testing.T) {
	t.Parallel()
	projectDir, failurePath := newQueueDryParentWorkspace(t)
	createQueueDryParentEpic(t, projectDir, failurePath, "Epic that must not win A")
	createQueueDryParentEpic(t, projectDir, failurePath, "Epic that must not win B")

	report := fixtureQueueDryDiagnostic(true)
	report.Project = projectDir

	got := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{
		Requested: true,
		Parent:    "bd-flag99",
	})

	if got.ParentResolution == nil || got.ParentResolution.Source != ideaplan.ParentSourceFlag || got.ParentResolution.ParentID != "bd-flag99" {
		t.Fatalf("parent resolution=%+v, want explicit --parent flag to win", got.ParentResolution)
	}
	if got.Roadmap == nil || got.Roadmap.ParentID != "bd-flag99" {
		t.Fatalf("roadmap parent=%+v, want bd-flag99", got.Roadmap)
	}
}

func TestQueueDryIdeationDryRunReflectsWhatHappened(t *testing.T) {
	t.Parallel()
	projectDir, failurePath := newQueueDryParentWorkspace(t)
	epicID := createQueueDryParentEpic(t, projectDir, failurePath, "Truthful dry-run epic")
	rowsBefore := countQueueDryWorkspaceBeads(t, projectDir, failurePath)

	report := fixtureQueueDryDiagnostic(true)
	report.Project = projectDir

	// Without --create-beads: dry_run:true and ZERO database writes.
	preview := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{Requested: true})
	if !preview.DryRun {
		t.Fatalf("preview DryRun=false, want true when nothing was executed")
	}
	if preview.Creation == nil || len(preview.Creation.Created) != 0 {
		t.Fatalf("preview creation=%+v, want zero created beads", preview.Creation)
	}
	if rows := countQueueDryWorkspaceBeads(t, projectDir, failurePath); rows != rowsBefore {
		t.Fatalf("row count after preview=%d, want unchanged %d (dry run must not write)", rows, rowsBefore)
	}

	// Creation requested but unconfirmed: blocked, nothing executed, so the
	// envelope must still say dry_run:true instead of lying about a mutation.
	blocked := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{
		Requested:   true,
		CreateBeads: true,
	})
	if blocked.Status != "creation_blocked" || !blocked.DryRun {
		t.Fatalf("blocked status=%q DryRun=%v, want creation_blocked with truthful dry_run:true", blocked.Status, blocked.DryRun)
	}
	if rows := countQueueDryWorkspaceBeads(t, projectDir, failurePath); rows != rowsBefore {
		t.Fatalf("row count after blocked create=%d, want unchanged %d", rows, rowsBefore)
	}

	// With --create-beads --yes: dry_run:false accompanies ACTUAL creation
	// (created IDs present and the row count grew by exactly that many).
	created := buildQueueDryIdeationReport(report, fixtureQueueDryIdeationSnapshot(), QueueDryIdeationOptions{
		Requested:     true,
		CreateBeads:   true,
		ConfirmCreate: true,
	})
	if created.Creation == nil || !created.Creation.Success || len(created.Creation.Created) == 0 {
		t.Fatalf("creation=%+v, want successful bead creation", created.Creation)
	}
	if created.DryRun {
		t.Fatalf("DryRun=true after actual creation of %d bead(s), want false", len(created.Creation.Created))
	}
	rowsAfter := countQueueDryWorkspaceBeads(t, projectDir, failurePath)
	if rowsAfter != rowsBefore+len(created.Creation.Created) {
		t.Fatalf("row count after create=%d, want %d (before=%d + created=%d)", rowsAfter, rowsBefore+len(created.Creation.Created), rowsBefore, len(created.Creation.Created))
	}
	for _, bead := range created.Creation.Created {
		show := runQueueDryGateCommand(t, projectDir, failurePath, "br", "show", bead.BeadID, "--json")
		if !strings.Contains(string(show), epicID) {
			t.Fatalf("created bead %s does not reference target-project epic %s:\n%s", bead.BeadID, epicID, string(show))
		}
		if strings.Contains(string(show), bannedQueueDryParentLiteral) {
			t.Fatalf("created bead %s references banned NTM epic literal %q", bead.BeadID, bannedQueueDryParentLiteral)
		}
	}
	if payload := mustMarshalQueueDryIdeation(t, created); strings.Contains(payload, bannedQueueDryParentLiteral) {
		t.Fatalf("creation report references banned NTM epic literal %q", bannedQueueDryParentLiteral)
	}
}
