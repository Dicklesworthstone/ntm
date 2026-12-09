package robot

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/caut"
)

// =============================================================================
// CalculateHealthScore Tests
// =============================================================================

func TestCalculateHealthScore_PerfectHealth(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		IsWorking:  true,
		Confidence: 0.9,
	}

	score := CalculateHealthScore(state, nil)
	if score != 100 {
		t.Errorf("perfect health score = %d, want 100", score)
	}
}

func TestCalculateHealthScore_RateLimited(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:     "claude",
		IsRateLimited: true,
		Confidence:    0.9,
	}

	score := CalculateHealthScore(state, nil)
	// Rate limited deducts 50
	if score != 50 {
		t.Errorf("rate limited score = %d, want 50", score)
	}
}

func TestCalculateHealthScore_ErrorState(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:      "claude",
		Recommendation: "ERROR_STATE",
		Confidence:     0.9,
	}

	score := CalculateHealthScore(state, nil)
	// Error state deducts 40
	if score != 60 {
		t.Errorf("error state score = %d, want 60", score)
	}
}

func TestCalculateHealthScore_ContextLowIdle(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:    "claude",
		IsContextLow: true,
		IsIdle:       true,
		IsWorking:    false,
		Confidence:   0.9,
	}

	score := CalculateHealthScore(state, nil)
	// Context low + idle deducts 25
	if score != 75 {
		t.Errorf("context low idle score = %d, want 75", score)
	}
}

func TestCalculateHealthScore_ContextLowWorking(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:    "claude",
		IsContextLow: true,
		IsWorking:    true,
		Confidence:   0.9,
	}

	score := CalculateHealthScore(state, nil)
	// Context low + working deducts 10
	if score != 90 {
		t.Errorf("context low working score = %d, want 90", score)
	}
}

func TestCalculateHealthScore_UnknownAgent(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "unknown",
		Confidence: 0.9,
	}

	score := CalculateHealthScore(state, nil)
	// Unknown agent deducts 15
	if score != 85 {
		t.Errorf("unknown agent score = %d, want 85", score)
	}
}

func TestCalculateHealthScore_LowConfidence(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		Confidence: 0.3,
	}

	score := CalculateHealthScore(state, nil)
	// Low confidence deducts 10
	if score != 90 {
		t.Errorf("low confidence score = %d, want 90", score)
	}
}

func TestCalculateHealthScore_MultipleIssues(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:      "unknown",
		IsRateLimited:  true,
		IsContextLow:   true,
		IsIdle:         true,
		Recommendation: "ERROR_STATE",
		Confidence:     0.3,
	}

	score := CalculateHealthScore(state, nil)
	// Rate limited (-50) + error (-40) + context low idle (-25) + unknown (-15) + low conf (-10) = -40
	// Floor at 0
	if score != 0 {
		t.Errorf("multiple issues score = %d, want 0", score)
	}
}

func TestCalculateHealthScore_FloorAtZero(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:      "unknown",
		IsRateLimited:  true,
		Recommendation: "ERROR_STATE",
		Confidence:     0.1,
	}

	score := CalculateHealthScore(state, nil)
	if score < 0 {
		t.Errorf("score %d should not be negative", score)
	}
}

// =============================================================================
// HealthGrade Tests
// =============================================================================

func TestHealthGrade_ScoreBoundaries(t *testing.T) {
	tests := []struct {
		score int
		grade string
	}{
		{100, "A"},
		{95, "A"},
		{90, "A"},
		{89, "B"},
		{85, "B"},
		{80, "B"},
		{79, "C"},
		{75, "C"},
		{70, "C"},
		{69, "D"},
		{50, "D"},
		{49, "F"},
		{25, "F"},
		{0, "F"},
	}

	for _, tt := range tests {
		t.Run(tt.grade, func(t *testing.T) {
			got := HealthGrade(tt.score)
			if got != tt.grade {
				t.Errorf("HealthGrade(%d) = %q, want %q", tt.score, got, tt.grade)
			}
		})
	}
}

// =============================================================================
// CollectIssues Tests
// =============================================================================

func TestCollectIssues_RateLimited(t *testing.T) {
	state := &PaneWorkStatus{
		IsRateLimited: true,
		Confidence:    0.9,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "Rate limited") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should contain rate limit warning", issues)
	}
}

func TestCollectIssues_ErrorState(t *testing.T) {
	state := &PaneWorkStatus{
		Recommendation: "ERROR_STATE",
		Confidence:     0.9,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "error state") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should contain error state warning", issues)
	}
}

func TestCollectIssues_ContextLow(t *testing.T) {
	remaining := 15.0
	state := &PaneWorkStatus{
		IsContextLow:     true,
		ContextRemaining: &remaining,
		Confidence:       0.9,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "Context remaining") || contains(issue, "threshold") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should contain context low warning", issues)
	}
}

func TestCollectIssues_IdleAgent(t *testing.T) {
	state := &PaneWorkStatus{
		IsIdle:     true,
		Confidence: 0.9,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "idle") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should mention idle agent", issues)
	}
}

func TestCollectIssues_UnknownAgent(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "unknown",
		Confidence: 0.9,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "determine agent type") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should mention unknown agent type", issues)
	}
}

func TestCollectIssues_LowConfidence(t *testing.T) {
	state := &PaneWorkStatus{
		Confidence: 0.2,
	}

	issues := CollectIssues(state, nil)

	found := false
	for _, issue := range issues {
		if contains(issue, "confidence") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("issues %v should mention low confidence", issues)
	}
}

func TestCollectIssues_NoIssues(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		IsWorking:  true,
		Confidence: 0.9,
	}

	issues := CollectIssues(state, nil)

	if len(issues) != 0 {
		t.Errorf("expected no issues for healthy agent, got %v", issues)
	}
}

// =============================================================================
// DeriveHealthRecommendation Tests
// =============================================================================

func TestDeriveHealthRecommendation_RateLimited(t *testing.T) {
	state := &PaneWorkStatus{
		IsRateLimited: true,
		Confidence:    0.9,
	}

	rec, reason := DeriveHealthRecommendation(state, nil, 50)

	if rec != RecommendWaitForReset {
		t.Errorf("recommendation = %q, want %q", rec, RecommendWaitForReset)
	}
	if reason == "" {
		t.Error("reason should not be empty")
	}
}

func TestDeriveHealthRecommendation_ErrorState(t *testing.T) {
	state := &PaneWorkStatus{
		Recommendation: "ERROR_STATE",
		Confidence:     0.9,
	}

	rec, _ := DeriveHealthRecommendation(state, nil, 60)

	if rec != RecommendRestartUrgent {
		t.Errorf("recommendation = %q, want %q", rec, RecommendRestartUrgent)
	}
}

func TestDeriveHealthRecommendation_ContextLowIdle(t *testing.T) {
	state := &PaneWorkStatus{
		IsContextLow: true,
		IsIdle:       true,
		Confidence:   0.9,
	}

	rec, reason := DeriveHealthRecommendation(state, nil, 75)

	if rec != RecommendRestartRecommended {
		t.Errorf("recommendation = %q, want %q", rec, RecommendRestartRecommended)
	}
	if !contains(reason, "restart") {
		t.Errorf("reason %q should mention restart", reason)
	}
}

func TestDeriveHealthRecommendation_UnknownStuck(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "unknown",
		Confidence: 0.2,
	}

	rec, _ := DeriveHealthRecommendation(state, nil, 60)

	if rec != RecommendRestartUrgent {
		t.Errorf("recommendation = %q, want %q for unknown stuck agent", rec, RecommendRestartUrgent)
	}
}

func TestDeriveHealthRecommendation_HealthyWorking(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		IsWorking:  true,
		Confidence: 0.9,
	}

	rec, _ := DeriveHealthRecommendation(state, nil, 90)

	if rec != RecommendHealthy {
		t.Errorf("recommendation = %q, want %q", rec, RecommendHealthy)
	}
}

func TestDeriveHealthRecommendation_HealthyIdle(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		IsIdle:     true,
		Confidence: 0.9,
	}

	rec, reason := DeriveHealthRecommendation(state, nil, 85)

	if rec != RecommendHealthy {
		t.Errorf("recommendation = %q, want %q", rec, RecommendHealthy)
	}
	if !contains(reason, "ready for work") {
		t.Errorf("reason %q should mention ready for work", reason)
	}
}

func TestDeriveHealthRecommendation_MonitorRange(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		Confidence: 0.9,
	}

	rec, _ := DeriveHealthRecommendation(state, nil, 55)

	if rec != RecommendMonitor {
		t.Errorf("recommendation = %q, want %q for score 55", rec, RecommendMonitor)
	}
}

func TestDeriveHealthRecommendation_LowScore(t *testing.T) {
	state := &PaneWorkStatus{
		AgentType:  "claude",
		Confidence: 0.9,
	}

	rec, _ := DeriveHealthRecommendation(state, nil, 30)

	if rec != RecommendRestartRecommended {
		t.Errorf("recommendation = %q, want %q for score 30", rec, RecommendRestartRecommended)
	}
}

// =============================================================================
// Helper Function Tests
// =============================================================================

func TestHealthRecommendationConstants_Distinct(t *testing.T) {
	// Ensure all recommendation constants have distinct values
	recs := []HealthRecommendation{
		RecommendHealthy,
		RecommendMonitor,
		RecommendRestartRecommended,
		RecommendRestartUrgent,
		RecommendWaitForReset,
		RecommendSwitchAccount,
	}

	seen := make(map[HealthRecommendation]bool)
	for _, rec := range recs {
		if seen[rec] {
			t.Errorf("duplicate recommendation constant: %q", rec)
		}
		seen[rec] = true
		if string(rec) == "" {
			t.Error("recommendation constant should not be empty")
		}
	}
}

// =============================================================================
// Provider usage: the binding quota window
// =============================================================================

// Provider payloads in caut's v1 output shape. codexWeekly98 is the shape live
// caut prints for a codex subscription: a weekly window and no session window.
// geminiFlashLiteSpent is what caut makes of its tests/fixtures/gemini/quota.json
// (Pro 75%, Flash 0%, Flash-Lite 100%). claudeWeekly92OpusSpent has the
// all-models weekly window at 92% and the one-model Opus allowance spent.
const (
	codexWeekly98           = `{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z","identity":{"loginMethod":"pro"}}}`
	geminiFlashLiteSpent    = `{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`
	claudeWeekly92OpusSpent = `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":10.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":92.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"},"updatedAt":"2030-01-01T00:00:00Z"}}`
)

func cautPayload(t *testing.T, raw string) *caut.ProviderPayload {
	t.Helper()
	var payload caut.ProviderPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("unmarshal caut payload: %v", err)
	}
	return &payload
}

// Agent health reads the provider's binding window, the same one the quota
// surfaces read (caut.ProviderPayload.QuotaWindow). With codex at 98% of its
// weekly cap and no session window, a primary-only reading deducted nothing,
// raised no issue and never recommended switching account; a spent one-model
// window (gemini Flash-Lite, claude Opus) is not the account's reading.
func TestHealthScoreReadsTheBindingQuotaWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   string
		wantScore int
		wantIssue string // "" = no provider usage issue
		wantRec   HealthRecommendation
		wantWhy   string
	}{
		{
			name:      "codex weekly 98% with no session window",
			payload:   codexWeekly98,
			wantScore: 70,
			wantIssue: "Provider at 98% usage, near cap",
			wantRec:   RecommendSwitchAccount,
			wantWhy:   "Provider at 98% usage, consider account switch",
		},
		{
			name:      "claude weekly 92% over an idle session; the spent Opus allowance does not count",
			payload:   claudeWeekly92OpusSpent,
			wantScore: 85,
			wantIssue: "Provider at 92% usage, approaching limit",
			wantRec:   RecommendSwitchAccount,
			wantWhy:   "Provider at 92% usage, consider account switch",
		},
		{
			name:      "gemini reads Pro's 75%, not its spent Flash-Lite bucket",
			payload:   geminiFlashLiteSpent,
			wantScore: 95,
			wantRec:   RecommendHealthy,
			wantWhy:   "Agent working normally, account has capacity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &PaneWorkStatus{AgentType: "codex", IsWorking: true, Confidence: 0.9}
			usage := cautPayload(t, tc.payload)

			score := CalculateHealthScore(state, usage)
			if score != tc.wantScore {
				t.Errorf("CalculateHealthScore = %d, want %d", score, tc.wantScore)
			}
			var usageIssues []string
			for _, issue := range CollectIssues(state, usage) {
				if strings.HasPrefix(issue, "Provider at ") {
					usageIssues = append(usageIssues, issue)
				}
			}
			switch {
			case tc.wantIssue == "" && len(usageIssues) != 0:
				t.Errorf("CollectIssues provider issues = %q, want none", usageIssues)
			case tc.wantIssue != "" && (len(usageIssues) != 1 || usageIssues[0] != tc.wantIssue):
				t.Errorf("CollectIssues provider issues = %q, want [%q]", usageIssues, tc.wantIssue)
			}
			rec, why := DeriveHealthRecommendation(state, usage, score)
			if rec != tc.wantRec || why != tc.wantWhy {
				t.Errorf("DeriveHealthRecommendation = %q %q, want %q %q", rec, why, tc.wantRec, tc.wantWhy)
			}
		})
	}
}

// A rate-limited pane is told when the window that limits it resets: for
// codex reporting only a weekly window, that window's reset.
func TestDeriveHealthRecommendation_RateLimitedNamesTheBindingWindowReset(t *testing.T) {
	state := &PaneWorkStatus{AgentType: "codex", IsRateLimited: true, Confidence: 0.9}
	rec, why := DeriveHealthRecommendation(state, cautPayload(t, codexWeekly98), 50)
	if rec != RecommendWaitForReset || why != "Rate limited, resets at 2026-12-14T20:55:36Z" {
		t.Fatalf("DeriveHealthRecommendation = %q %q, want %q with the weekly window's reset", rec, why, RecommendWaitForReset)
	}
}
