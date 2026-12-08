package caut

import (
	"testing"
	"time"
)

// TestGetResetTime_NonNil verifies the non-nil PrimaryRateWindow branch.
func TestGetResetTime_NonNil(t *testing.T) {
	t.Parallel()

	now := time.Now()
	p := &ProviderPayload{
		Usage: UsageSnapshot{
			PrimaryRateWindow: &RateWindow{
				ResetsAt: &now,
			},
		},
	}

	got := p.GetResetTime()
	if got == nil {
		t.Fatal("expected non-nil reset time")
	}
	if !got.Equal(now) {
		t.Errorf("GetResetTime() = %v, want %v", got, now)
	}
}

// TestQuotaWindowPicksTheMostUsedMeasuredWindow pins the binding window: the
// most-used window caut measured, whichever slot it is in. bd-w9buu: real
// caut reports codex with only a weekly (secondary) window, which a
// primary-only reading turned into no percentage at all.
func TestQuotaWindowPicksTheMostUsedMeasuredWindow(t *testing.T) {
	t.Parallel()

	window := func(pct float64, minutes int) *RateWindow {
		return &RateWindow{UsedPercent: &pct, WindowMinutes: &minutes}
	}
	for _, tc := range []struct {
		name        string
		usage       UsageSnapshot
		wantPct     float64
		wantMinutes int
	}{
		{name: "weekly only", usage: UsageSnapshot{SecondaryRateWindow: window(85, 10080)}, wantPct: 85, wantMinutes: 10080},
		{name: "weekly binds over an idle session window", usage: UsageSnapshot{PrimaryRateWindow: window(4, 300), SecondaryRateWindow: window(98, 10080)}, wantPct: 98, wantMinutes: 10080},
		{name: "session binds over a lighter weekly window", usage: UsageSnapshot{PrimaryRateWindow: window(30, 180), SecondaryRateWindow: window(15, 10080)}, wantPct: 30, wantMinutes: 180},
		{name: "tertiary binds", usage: UsageSnapshot{PrimaryRateWindow: window(10, 300), SecondaryRateWindow: window(20, 10080), TertiaryRateWindow: window(70, 10080)}, wantPct: 70, wantMinutes: 10080},
		{name: "a tie keeps the earlier window", usage: UsageSnapshot{PrimaryRateWindow: window(50, 300), SecondaryRateWindow: window(50, 10080)}, wantPct: 50, wantMinutes: 300},
		{name: "an unmeasured primary is skipped", usage: UsageSnapshot{PrimaryRateWindow: &RateWindow{}, SecondaryRateWindow: window(0, 10080)}, wantPct: 0, wantMinutes: 10080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (&ProviderPayload{Usage: tc.usage}).QuotaWindow()
			if got == nil || *got.UsedPercent != tc.wantPct || *got.WindowMinutes != tc.wantMinutes {
				t.Fatalf("QuotaWindow() = %+v, want %v%% of a %d-minute window", got, tc.wantPct, tc.wantMinutes)
			}
		})
	}
}

// TestQuotaWindow_NoMeasuredWindow verifies nil when no window carries a
// used percentage.
func TestQuotaWindow_NoMeasuredWindow(t *testing.T) {
	t.Parallel()

	for _, usage := range []UsageSnapshot{{}, {PrimaryRateWindow: &RateWindow{}, SecondaryRateWindow: &RateWindow{}}} {
		if got := (&ProviderPayload{Usage: usage}).QuotaWindow(); got != nil {
			t.Errorf("QuotaWindow() = %+v for %+v, want nil", got, usage)
		}
	}
}

// TestGetResetDescription_NilSubFields tests the intermediate nil branches.
func TestGetResetDescription_NilSubFields(t *testing.T) {
	t.Parallel()

	// PrimaryRateWindow non-nil but ResetDescription nil
	p := &ProviderPayload{
		Usage: UsageSnapshot{
			PrimaryRateWindow: &RateWindow{},
		},
	}
	if got := p.GetResetDescription(); got != "" {
		t.Errorf("GetResetDescription() = %q, want empty", got)
	}
}

// TestGetAccountEmail_IdentityNonNil_EmailNil tests Identity present but email nil.
func TestGetAccountEmail_IdentityNonNil_EmailNil(t *testing.T) {
	t.Parallel()

	p := &ProviderPayload{
		Usage: UsageSnapshot{
			Identity: &Identity{},
		},
	}
	if got := p.GetAccountEmail(); got != "" {
		t.Errorf("GetAccountEmail() = %q, want empty", got)
	}
}

// TestGetAccountEmail_NilIdentity verifies both nil paths.
func TestGetAccountEmail_NilIdentity(t *testing.T) {
	t.Parallel()

	p := &ProviderPayload{Usage: UsageSnapshot{}}
	if got := p.GetAccountEmail(); got != "" {
		t.Errorf("GetAccountEmail() = %q, want empty", got)
	}
}

// TestIsOperational_NonNilStatus tests the non-nil Status branch.
func TestIsOperational_NonNilStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		indicator string
		want      bool
	}{
		{"no incident", "none", true},
		{"major outage", "major", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &ProviderPayload{
				Status: &StatusInfo{Indicator: tt.indicator},
			}
			if got := p.IsOperational(); got != tt.want {
				t.Errorf("IsOperational() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestAgentTypeToProvider_AllCases covers all switch cases; windsurf and aider
// have no caut provider.
func TestAgentTypeToProvider_AllCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentType string
		want      string
	}{
		{"cc", "claude"},
		{"claude", "claude"},
		{"claude-code", "claude"},
		{"claude_code", "claude"},
		{"cod", "codex"},
		{"codex", "codex"},
		{"codex-cli", "codex"},
		{"openai", "codex"},
		{"openai-codex", "codex"},
		{"gmi", "gemini"},
		{"gemini", "gemini"},
		{"gemini-cli", "gemini"},
		{"google", "gemini"},
		{"google-gemini", "gemini"},
		{"cursor", "cursor"},
		{"ws", ""},
		{"windsurf", ""},
		{"aider", ""},
		{"unknown", ""},
		{"", ""},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			t.Parallel()
			if got := AgentTypeToProvider(tt.agentType); got != tt.want {
				t.Errorf("AgentTypeToProvider(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

// TestUsedPercent_NilUsedPercent tests the non-nil RateWindow but nil UsedPercent path.
func TestUsedPercent_NilUsedPercent(t *testing.T) {
	t.Parallel()

	p := &ProviderPayload{
		Usage: UsageSnapshot{
			PrimaryRateWindow: &RateWindow{},
		},
	}
	if got := p.UsedPercent(); got != nil {
		t.Errorf("UsedPercent() = %v, want nil", got)
	}
}

// TestHasUsageData_SecondaryAndTertiary tests non-primary rate window branches.
func TestHasUsageData_SecondaryAndTertiary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		p    ProviderPayload
		want bool
	}{
		{
			name: "secondary only",
			p: ProviderPayload{
				Usage: UsageSnapshot{
					SecondaryRateWindow: &RateWindow{},
				},
			},
			want: true,
		},
		{
			name: "tertiary only",
			p: ProviderPayload{
				Usage: UsageSnapshot{
					TertiaryRateWindow: &RateWindow{},
				},
			},
			want: true,
		},
		{
			name: "all nil",
			p:    ProviderPayload{Usage: UsageSnapshot{}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.p.HasUsageData(); got != tt.want {
				t.Errorf("HasUsageData() = %v, want %v", got, tt.want)
			}
		})
	}
}
