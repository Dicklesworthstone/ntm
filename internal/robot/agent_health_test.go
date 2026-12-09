package robot

import (
	"encoding/json"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/caut"
	"github.com/Dicklesworthstone/ntm/internal/integrations/pt"
)

func TestPrintAgentHealthFailureForcesJSONUnderTOON(t *testing.T) {
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatTOON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	var exitCode int
	stdout, err := captureStdout(t, func() error {
		exitCode = PrintAgentHealth(AgentHealthOptions{
			Session: "ntm-agent-health-missing-session-toon",
		})
		return nil
	})
	if err != nil {
		t.Fatalf("capture PrintAgentHealth: %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("PrintAgentHealth() exit code = %d, want 1", exitCode)
	}

	var response AgentHealthOutput
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		t.Fatalf("PrintAgentHealth failure is not JSON: %v\noutput=%q", err, stdout)
	}
	if response.Success || response.ErrorCode != ErrCodeSessionNotFound || response.OutputFormat != string(FormatJSON) {
		t.Fatalf("PrintAgentHealth response = %+v, want SESSION_NOT_FOUND JSON failure", response.RobotResponse)
	}
}

func TestCalculateHealthScore(t *testing.T) {
	tests := []struct {
		name          string
		localState    *PaneWorkStatus
		providerUsage *caut.ProviderPayload
		wantMin       int
		wantMax       int
	}{
		{
			name: "perfect health - working agent, no issues",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.95,
			},
			providerUsage: nil,
			wantMin:       100,
			wantMax:       100,
		},
		{
			name: "rate limited - major deduction",
			localState: &PaneWorkStatus{
				AgentType:     "cc",
				IsRateLimited: true,
				Confidence:    0.9,
			},
			providerUsage: nil,
			wantMin:       50,
			wantMax:       50,
		},
		{
			name: "context low while idle",
			localState: &PaneWorkStatus{
				AgentType:    "cc",
				IsIdle:       true,
				IsContextLow: true,
				Confidence:   0.85,
			},
			providerUsage: nil,
			wantMin:       75,
			wantMax:       75,
		},
		{
			name: "context low while working",
			localState: &PaneWorkStatus{
				AgentType:    "cc",
				IsWorking:    true,
				IsContextLow: true,
				Confidence:   0.85,
			},
			providerUsage: nil,
			wantMin:       90,
			wantMax:       90,
		},
		{
			name: "unknown agent type",
			localState: &PaneWorkStatus{
				AgentType:  "unknown",
				IsIdle:     true,
				Confidence: 0.7,
			},
			providerUsage: nil,
			wantMin:       85,
			wantMax:       85,
		},
		{
			name: "low confidence",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsIdle:     true,
				Confidence: 0.3,
			},
			providerUsage: nil,
			wantMin:       90,
			wantMax:       90,
		},
		{
			name: "provider at moderate usage",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(65.0),
			wantMin:       95,
			wantMax:       95,
		},
		{
			name: "provider approaching limit",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(85.0),
			wantMin:       85,
			wantMax:       85,
		},
		{
			name: "provider near cap",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(96.0),
			wantMin:       70,
			wantMax:       70,
		},
		{
			name: "multiple issues - rate limited + provider near cap",
			localState: &PaneWorkStatus{
				AgentType:     "cc",
				IsRateLimited: true,
				Confidence:    0.9,
			},
			providerUsage: makeProviderUsage(98.0),
			wantMin:       20,
			wantMax:       20,
		},
		{
			name: "error state",
			localState: &PaneWorkStatus{
				AgentType:      "cc",
				Recommendation: "ERROR_STATE",
				Confidence:     0.8,
			},
			providerUsage: nil,
			wantMin:       60,
			wantMax:       60,
		},
		{
			name: "floor at zero",
			localState: &PaneWorkStatus{
				AgentType:      "unknown",
				IsRateLimited:  true,
				IsContextLow:   true,
				Recommendation: "ERROR_STATE",
				Confidence:     0.2,
			},
			providerUsage: makeProviderUsage(99.0),
			wantMin:       0,
			wantMax:       0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CalculateHealthScore(tt.localState, tt.providerUsage)
			if got < tt.wantMin || got > tt.wantMax {
				t.Errorf("CalculateHealthScore() = %d, want [%d, %d]", got, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestHealthGrade(t *testing.T) {
	tests := []struct {
		score int
		want  string
	}{
		{100, "A"},
		{95, "A"},
		{90, "A"},
		{89, "B"},
		{80, "B"},
		{79, "C"},
		{70, "C"},
		{69, "D"},
		{50, "D"},
		{49, "F"},
		{0, "F"},
	}

	for _, tt := range tests {
		got := HealthGrade(tt.score)
		if got != tt.want {
			t.Errorf("HealthGrade(%d) = %q, want %q", tt.score, got, tt.want)
		}
	}
}

func TestCollectIssues(t *testing.T) {
	tests := []struct {
		name          string
		localState    *PaneWorkStatus
		providerUsage *caut.ProviderPayload
		wantContains  []string
		wantMinCount  int
	}{
		{
			name: "no issues",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: nil,
			wantContains:  []string{},
			wantMinCount:  0,
		},
		{
			name: "rate limited",
			localState: &PaneWorkStatus{
				AgentType:     "cc",
				IsRateLimited: true,
				Confidence:    0.9,
			},
			providerUsage: nil,
			wantContains:  []string{"Rate limited"},
			wantMinCount:  1,
		},
		{
			name: "context low",
			localState: &PaneWorkStatus{
				AgentType:        "cc",
				IsContextLow:     true,
				ContextRemaining: floatPtr(15.0),
				Confidence:       0.9,
			},
			providerUsage: nil,
			wantContains:  []string{"Context remaining"},
			wantMinCount:  1,
		},
		{
			name: "idle agent",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsIdle:     true,
				Confidence: 0.9,
			},
			providerUsage: nil,
			wantContains:  []string{"idle"},
			wantMinCount:  1,
		},
		{
			name: "unknown agent",
			localState: &PaneWorkStatus{
				AgentType:  "unknown",
				Confidence: 0.7,
			},
			providerUsage: nil,
			wantContains:  []string{"agent type"},
			wantMinCount:  1,
		},
		{
			name: "low confidence",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				Confidence: 0.3,
			},
			providerUsage: nil,
			wantContains:  []string{"Low confidence"},
			wantMinCount:  1,
		},
		{
			name: "provider near cap",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(97.0),
			wantContains:  []string{"97%", "near cap"},
			wantMinCount:  1,
		},
		{
			name: "multiple issues",
			localState: &PaneWorkStatus{
				AgentType:     "unknown",
				IsRateLimited: true,
				IsContextLow:  true,
				Confidence:    0.3,
			},
			providerUsage: makeProviderUsage(95.0),
			wantMinCount:  4, // rate limited, context low, unknown type, low confidence
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CollectIssues(tt.localState, tt.providerUsage)

			if len(got) < tt.wantMinCount {
				t.Errorf("CollectIssues() returned %d issues, want at least %d", len(got), tt.wantMinCount)
			}

			for _, want := range tt.wantContains {
				found := false
				for _, issue := range got {
					if healthContainsSubstr(issue, want) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("CollectIssues() missing issue containing %q, got %v", want, got)
				}
			}
		})
	}
}

func TestDeriveHealthRecommendation(t *testing.T) {
	tests := []struct {
		name          string
		localState    *PaneWorkStatus
		providerUsage *caut.ProviderPayload
		healthScore   int
		wantRec       HealthRecommendation
	}{
		{
			name: "healthy working agent",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.95,
			},
			providerUsage: nil,
			healthScore:   100,
			wantRec:       RecommendHealthy,
		},
		{
			name: "rate limited",
			localState: &PaneWorkStatus{
				AgentType:     "cc",
				IsRateLimited: true,
				Confidence:    0.9,
			},
			providerUsage: nil,
			healthScore:   50,
			wantRec:       RecommendWaitForReset,
		},
		{
			name: "error state",
			localState: &PaneWorkStatus{
				AgentType:      "cc",
				Recommendation: "ERROR_STATE",
				Confidence:     0.8,
			},
			providerUsage: nil,
			healthScore:   60,
			wantRec:       RecommendRestartUrgent,
		},
		{
			name: "provider at 90%+",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(92.0),
			healthScore:   85,
			wantRec:       RecommendSwitchAccount,
		},
		{
			name: "low context and idle",
			localState: &PaneWorkStatus{
				AgentType:        "cc",
				IsIdle:           true,
				IsContextLow:     true,
				ContextRemaining: floatPtr(10.0),
				Confidence:       0.85,
			},
			providerUsage: nil,
			healthScore:   75,
			wantRec:       RecommendRestartRecommended,
		},
		{
			name: "moderate health score",
			localState: &PaneWorkStatus{
				AgentType:  "cc",
				IsWorking:  true,
				Confidence: 0.9,
			},
			providerUsage: makeProviderUsage(75.0),
			healthScore:   55,
			wantRec:       RecommendMonitor,
		},
		{
			name: "unknown stuck agent",
			localState: &PaneWorkStatus{
				AgentType:  "unknown",
				Confidence: 0.2,
			},
			providerUsage: nil,
			healthScore:   65,
			wantRec:       RecommendRestartUrgent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRec, _ := DeriveHealthRecommendation(tt.localState, tt.providerUsage, tt.healthScore)
			if gotRec != tt.wantRec {
				t.Errorf("DeriveHealthRecommendation() = %q, want %q", gotRec, tt.wantRec)
			}
		})
	}
}

func TestHealthRecommendationConstants(t *testing.T) {
	// Verify all recommendation constants are distinct
	recs := []HealthRecommendation{
		RecommendHealthy,
		RecommendMonitor,
		RecommendRestartRecommended,
		RecommendRestartUrgent,
		RecommendWaitForReset,
		RecommendSwitchAccount,
	}

	seen := make(map[HealthRecommendation]bool)
	for _, r := range recs {
		if seen[r] {
			t.Errorf("duplicate recommendation: %q", r)
		}
		seen[r] = true
	}
}

func TestDefaultAgentHealthOptions(t *testing.T) {
	opts := DefaultAgentHealthOptions()

	if opts.LinesCaptured != 100 {
		t.Errorf("LinesCaptured = %d, want 100", opts.LinesCaptured)
	}
	if !opts.IncludeCaut {
		t.Error("IncludeCaut should default to true")
	}
	if opts.CautTimeout == 0 {
		t.Error("CautTimeout should have a non-zero default")
	}
	if opts.Verbose {
		t.Error("Verbose should default to false")
	}
}

func TestPTAvailabilityRequiresRunningMonitor(t *testing.T) {
	tests := []struct {
		name            string
		enabled         bool
		binaryAvailable bool
		monitorRunning  bool
		wantStatus      PTAvailability
		wantAvailable   bool
	}{
		{name: "disabled", wantStatus: PTAvailabilityDisabled},
		{name: "binary unavailable", enabled: true, wantStatus: PTAvailabilityUnavailable},
		{name: "monitor not running", enabled: true, binaryAvailable: true, wantStatus: PTAvailabilityMonitorNotRunning},
		{name: "monitor running", enabled: true, binaryAvailable: true, monitorRunning: true, wantStatus: PTAvailabilityAvailable, wantAvailable: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotStatus, gotAvailable := ptAvailability(test.enabled, test.binaryAvailable, test.monitorRunning)
			if gotStatus != test.wantStatus || gotAvailable != test.wantAvailable {
				t.Fatalf("ptAvailability() = (%q, %t), want (%q, %t)", gotStatus, gotAvailable, test.wantStatus, test.wantAvailable)
			}
		})
	}
}

func TestAgentHealthOutputEmitsPTMonitorStatus(t *testing.T) {
	encoded, err := json.Marshal(AgentHealthOutput{PTStatus: PTAvailabilityMonitorNotRunning})
	if err != nil {
		t.Fatalf("marshal AgentHealthOutput: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal AgentHealthOutput: %v", err)
	}
	if got := decoded["pt_status"]; got != string(PTAvailabilityMonitorNotRunning) {
		t.Fatalf("pt_status = %#v, want %q", got, PTAvailabilityMonitorNotRunning)
	}
}

func TestPaneObservationUsableForHealthFailsClosed(t *testing.T) {
	tests := []struct {
		name string
		work PaneWorkStatus
		want bool
	}{
		{
			name: "fresh known state",
			work: PaneWorkStatus{ObservationFreshness: "fresh", ObservationState: "idle"},
			want: true,
		},
		{
			name: "fresh unknown state",
			work: PaneWorkStatus{ObservationFreshness: "fresh", ObservationState: "unknown"},
		},
		{
			name: "unavailable current state",
			work: PaneWorkStatus{ObservationFreshness: "unavailable", ObservationState: "unknown"},
		},
		{
			name: "fresh source with classification error",
			work: PaneWorkStatus{ObservationFreshness: "fresh", ObservationState: "idle", ObservationError: "parse failed"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := paneObservationUsableForHealth(test.work); got != test.want {
				t.Fatalf("paneObservationUsableForHealth() = %v, want %v", got, test.want)
			}
		})
	}
}

// TestAgentHealthKeepsInteractiveGateVerdictUnderLiveModal: a trust or login
// gate is a live modal, which the canonical detector leaves in the unknown
// state. agent-health must still route that pane to MANUAL_INTERVENTION with
// the gate text, as is-working does, but only from a fresh, error-free frame.
func TestAgentHealthKeepsInteractiveGateVerdictUnderLiveModal(t *testing.T) {
	gated := PaneWorkStatus{
		ObservationFreshness: "fresh",
		ObservationState:     "unknown",
		IndicatorBasis:       "interactive_gate",
		Recommendation:       "MANUAL_INTERVENTION",
		RecommendationReason: `Blocked on interactive gate screen ("do you trust the contents of this project"); needs a keystroke before the pane can accept work`,
	}
	if paneObservationUsableForHealth(gated) {
		t.Fatalf("precondition: a live-modal observation is not generally usable")
	}
	got := PaneHealthStatus{Issues: []string{}}
	applyHealthVerdict(&got, gated, nil)
	if got.Recommendation != string(RecommendManualIntervention) || got.RecommendationReason != gated.RecommendationReason {
		t.Fatalf("applyHealthVerdict(gated) = %q %q, want MANUAL_INTERVENTION with the gate text", got.Recommendation, got.RecommendationReason)
	}

	for name, work := range map[string]PaneWorkStatus{
		"stale gated frame":      {ObservationFreshness: "unavailable", ObservationState: "unknown", IndicatorBasis: "interactive_gate"},
		"gated frame with error": {ObservationFreshness: "fresh", ObservationState: "unknown", IndicatorBasis: "interactive_gate", ObservationError: "capture failed"},
		"unknown frame, no gate": {ObservationFreshness: "fresh", ObservationState: "unknown"},
		"other indicator basis":  {ObservationFreshness: "fresh", ObservationState: "unknown", IndicatorBasis: "provider_error"},
	} {
		got := PaneHealthStatus{Issues: []string{}}
		applyHealthVerdict(&got, work, nil)
		if got.Recommendation != string(RecommendMonitor) || got.HealthScore != 0 {
			t.Fatalf("applyHealthVerdict(%s) = %q score %d, want MONITOR score 0", name, got.Recommendation, got.HealthScore)
		}
	}
}

func TestConvertProviderUsage(t *testing.T) {
	// Test nil input
	if got := convertProviderUsage(nil); got != nil {
		t.Error("convertProviderUsage(nil) should return nil")
	}

	// Test basic conversion
	usedPct := 67.5
	windowMins := 480
	payload := &caut.ProviderPayload{
		Provider: "claude",
		Source:   "web",
		Usage: caut.UsageSnapshot{
			PrimaryRateWindow: &caut.RateWindow{
				UsedPercent:   &usedPct,
				WindowMinutes: &windowMins,
			},
		},
	}

	got := convertProviderUsage(payload)
	if got == nil {
		t.Fatal("convertProviderUsage returned nil for valid payload")
	}

	if got.Provider != "claude" {
		t.Errorf("Provider = %q, want 'claude'", got.Provider)
	}
	if got.Source != "web" {
		t.Errorf("Source = %q, want 'web'", got.Source)
	}
	if got.PrimaryWindow == nil {
		t.Fatal("PrimaryWindow should not be nil")
	}
	if got.PrimaryWindow.UsedPercent == nil || *got.PrimaryWindow.UsedPercent != 67.5 {
		t.Errorf("UsedPercent = %v, want 67.5", got.PrimaryWindow.UsedPercent)
	}
	if got.PrimaryWindow.WindowMinutes == nil || *got.PrimaryWindow.WindowMinutes != 480 {
		t.Errorf("WindowMinutes = %v, want 480", got.PrimaryWindow.WindowMinutes)
	}
}

// bd-b4p46: agent health's provider_usage showed only primary_window, so a
// score read from the weekly window (the binding one) had no visible basis,
// and a spent model allowance appeared nowhere. primary_window stays as it
// was; quota_window names the window the score reads, and scoped_windows
// lists the model-scoped ones by model. The payload is caut's
// exhausted_fable_json shape: session 10%, weekly 92%, Fable spent.
//
// S4-N3: the window the score reads was served as binding_window, an
// object, while --robot-account-status and caam's limits serve
// binding_window as a string label. One robot field name must not carry two
// types, so agent health names it quota_window and has no binding_window.
func TestConvertProviderUsageNamesTheBindingAndScopedWindows(t *testing.T) {
	payload := cautPayload(t, `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":10.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z","resetDescription":"in 5h"},"secondary":{"usedPercent":92.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z","resetDescription":"in 3 days"},"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z","resetDescription":"in 3 days"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`)

	raw, err := json.Marshal(convertProviderUsage(payload))
	if err != nil {
		t.Fatal(err)
	}
	type window struct {
		Label            string   `json:"label"`
		Kind             string   `json:"kind"`
		Severity         string   `json:"severity"`
		Active           bool     `json:"active"`
		UsedPercent      *float64 `json:"used_percent"`
		WindowMinutes    *int     `json:"window_minutes"`
		ResetsAt         string   `json:"resets_at"`
		ResetDescription string   `json:"reset_description"`
	}
	var served struct {
		PrimaryWindow *window  `json:"primary_window"`
		QuotaWindow   *window  `json:"quota_window"`
		ScopedWindows []window `json:"scoped_windows"`
	}
	if err := json.Unmarshal(raw, &served); err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["binding_window"]; ok {
		t.Fatalf("provider_usage = %s, want no binding_window: --robot-account-status serves that name as a string", raw)
	}
	pct := func(w *window) float64 {
		if w == nil || w.UsedPercent == nil {
			return -1
		}
		return *w.UsedPercent
	}
	minutes := func(w *window) int {
		if w == nil || w.WindowMinutes == nil {
			return -1
		}
		return *w.WindowMinutes
	}

	if p := served.PrimaryWindow; pct(p) != 10 || minutes(p) != 300 || p.ResetDescription != "in 5h" || p.Label != "" {
		t.Fatalf("primary_window = %s, want the session window unchanged", raw)
	}
	if b := served.QuotaWindow; b == nil || b.Label != "Weekly" || pct(b) != 92 || minutes(b) != 10080 ||
		b.ResetsAt != "2030-01-04T00:00:00Z" || b.ResetDescription != "in 3 days" {
		t.Fatalf("quota_window = %s, want the Weekly window at 92%% with its reset", raw)
	}
	if score := CalculateHealthScore(&PaneWorkStatus{AgentType: "claude", IsWorking: true, Confidence: 0.9}, payload); score != 85 {
		t.Fatalf("CalculateHealthScore = %d, want 85: the score reads the 92%% binding window it names", score)
	}
	if len(served.ScopedWindows) != 1 {
		t.Fatalf("scoped_windows = %s, want the Fable allowance", raw)
	}
	if f := served.ScopedWindows[0]; f.Label != "Fable" || f.Kind != "weekly_scoped" || f.Severity != "critical" || !f.Active ||
		pct(&f) != 100 || minutes(&f) != 10080 || f.ResetsAt != "2030-01-04T19:59:59Z" {
		t.Fatalf("scoped window = %+v, want caut's spent Fable allowance", f)
	}
}

func TestUpdateProviderSummary(t *testing.T) {
	summary := make(map[string]ProviderStats)

	// First update
	payload1 := makeProviderUsage(60.0)
	updateProviderSummary(summary, "claude", payload1, "0.2")

	if stats, ok := summary["claude"]; !ok {
		t.Error("claude should be in summary")
	} else {
		if stats.Accounts != 1 {
			t.Errorf("Accounts = %d, want 1", stats.Accounts)
		}
		if stats.AvgUsedPercent != 60.0 {
			t.Errorf("AvgUsedPercent = %f, want 60.0", stats.AvgUsedPercent)
		}
		if len(stats.PanesUsing) != 1 || stats.PanesUsing[0] != "0.2" {
			t.Errorf("PanesUsing = %v, want [0.2]", stats.PanesUsing)
		}
	}

	// Second update - same provider, different pane
	payload2 := makeProviderUsage(80.0)
	updateProviderSummary(summary, "claude", payload2, "1.2")

	stats := summary["claude"]
	if stats.Accounts != 2 {
		t.Errorf("Accounts = %d, want 2", stats.Accounts)
	}
	if stats.AvgUsedPercent != 70.0 { // (60 + 80) / 2
		t.Errorf("AvgUsedPercent = %f, want 70.0", stats.AvgUsedPercent)
	}
	if len(stats.PanesUsing) != 2 {
		t.Errorf("PanesUsing = %v, want [2, 3]", stats.PanesUsing)
	}

	// Duplicate pane should not add
	updateProviderSummary(summary, "claude", payload1, "0.2")
	if len(summary["claude"].PanesUsing) != 2 {
		t.Errorf("Duplicate pane should not be added, got %v", summary["claude"].PanesUsing)
	}
}

func TestFindPTState_NormalizesAgentAliases(t *testing.T) {

	claudeState := &pt.AgentState{Classification: pt.ClassUseful}
	codexState := &pt.AgentState{Classification: pt.ClassStuck}
	geminiState := &pt.AgentState{Classification: pt.ClassUseful}
	windsurfState := &pt.AgentState{Classification: pt.ClassUnknown}
	ollamaState := &pt.AgentState{Classification: pt.ClassUseful}

	states := map[string]*pt.AgentState{
		"proj__cc_1":       claudeState,
		"proj__cod_2":      codexState,
		"proj__gmi_3":      geminiState,
		"proj__windsurf_4": windsurfState,
		"proj__ollama_5":   ollamaState,
	}

	tests := []struct {
		name      string
		pane      string
		agentType string
		want      *pt.AgentState
	}{
		{"claude alias", "1", "claude_code", claudeState},
		{"codex alias", "2", " openai-codex ", codexState},
		{"gemini alias", "3", "google-gemini", geminiState},
		{"windsurf alias", "4", "ws", windsurfState},
		{"ollama canonical", "5", "ollama", ollamaState},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := findPTState(states, "proj", tc.pane, tc.agentType)
			if got != tc.want {
				t.Fatalf("findPTState(..., %q) = %#v, want %#v", tc.agentType, got, tc.want)
			}
		})
	}
}

// Helper functions for tests

func makeProviderUsage(usedPercent float64) *caut.ProviderPayload {
	return &caut.ProviderPayload{
		Provider: "claude",
		Source:   "web",
		Usage: caut.UsageSnapshot{
			PrimaryRateWindow: &caut.RateWindow{
				UsedPercent: &usedPercent,
			},
		},
	}
}

func floatPtr(f float64) *float64 {
	return &f
}

func healthContainsSubstr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
