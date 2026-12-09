package caut

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// TestGetResetTime_NonNil verifies the non-nil branch: the reset of the
// measured primary window. caut's schema requires usedPercent on every window,
// so the window carries one.
func TestGetResetTime_NonNil(t *testing.T) {
	t.Parallel()

	now := time.Now()
	used := 10.0
	p := &ProviderPayload{
		Usage: UsageSnapshot{
			PrimaryRateWindow: &RateWindow{
				UsedPercent: &used,
				ResetsAt:    &now,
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
// most-used account-wide window caut measured, whichever of claude's or
// codex's session (primary) and weekly (secondary) slots it is in. bd-w9buu:
// real caut reports codex with only a weekly (secondary) window, which a
// primary-only reading turned into no percentage at all. claude's tertiary is
// a one-model allowance and never binds the account.
func TestQuotaWindowPicksTheMostUsedMeasuredWindow(t *testing.T) {
	t.Parallel()

	window := func(pct float64, minutes int) *RateWindow {
		return &RateWindow{UsedPercent: &pct, WindowMinutes: &minutes}
	}
	for _, tc := range []struct {
		name        string
		provider    string
		usage       UsageSnapshot
		wantPct     float64
		wantMinutes int
	}{
		{name: "weekly only", provider: "codex", usage: UsageSnapshot{SecondaryRateWindow: window(85, 10080)}, wantPct: 85, wantMinutes: 10080},
		{name: "weekly binds over an idle session window", provider: "codex", usage: UsageSnapshot{PrimaryRateWindow: window(4, 300), SecondaryRateWindow: window(98, 10080)}, wantPct: 98, wantMinutes: 10080},
		{name: "session binds over a lighter weekly window", provider: "claude", usage: UsageSnapshot{PrimaryRateWindow: window(30, 180), SecondaryRateWindow: window(15, 10080)}, wantPct: 30, wantMinutes: 180},
		{name: "claude's Opus tertiary does not bind", provider: "claude", usage: UsageSnapshot{PrimaryRateWindow: window(10, 300), SecondaryRateWindow: window(20, 10080), TertiaryRateWindow: window(70, 10080)}, wantPct: 20, wantMinutes: 10080},
		{name: "a tie keeps the earlier window", provider: "claude", usage: UsageSnapshot{PrimaryRateWindow: window(50, 300), SecondaryRateWindow: window(50, 10080)}, wantPct: 50, wantMinutes: 300},
		{name: "an unmeasured primary is skipped", provider: "codex", usage: UsageSnapshot{PrimaryRateWindow: &RateWindow{}, SecondaryRateWindow: window(0, 10080)}, wantPct: 0, wantMinutes: 10080},
		{name: "provider names are matched case-insensitively", provider: " Codex ", usage: UsageSnapshot{SecondaryRateWindow: window(98, 10080)}, wantPct: 98, wantMinutes: 10080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (&ProviderPayload{Provider: tc.provider, Usage: tc.usage}).QuotaWindow()
			if got == nil || *got.UsedPercent != tc.wantPct || *got.WindowMinutes != tc.wantMinutes {
				t.Fatalf("QuotaWindow() used = %s, want %v%% of a %d-minute window", pctString(got), tc.wantPct, tc.wantMinutes)
			}
		})
	}
}

// TestQuotaWindow_NoMeasuredWindow verifies nil when no account-wide window
// carries a used percentage, including when only model-scoped or plan-slice
// windows were measured.
func TestQuotaWindow_NoMeasuredWindow(t *testing.T) {
	t.Parallel()

	pct := func(v float64) *RateWindow { return &RateWindow{UsedPercent: &v} }
	for _, p := range []ProviderPayload{
		{Provider: "claude"},
		{Provider: "codex", Usage: UsageSnapshot{PrimaryRateWindow: &RateWindow{}, SecondaryRateWindow: &RateWindow{}}},
		// claude with only its Opus allowance measured.
		{Provider: "claude", Usage: UsageSnapshot{TertiaryRateWindow: pct(100)}},
		// gemini with Flash and Flash-Lite buckets but no Pro bucket.
		{Provider: "gemini", Usage: UsageSnapshot{SecondaryRateWindow: pct(40), TertiaryRateWindow: pct(100)}},
		// cursor's Auto/API breakdown without a plan total (caut does not
		// invent a total from the slices).
		{Provider: "cursor", Usage: UsageSnapshot{SecondaryRateWindow: pct(20), TertiaryRateWindow: pct(80)}},
	} {
		if got := p.QuotaWindow(); got != nil {
			t.Errorf("QuotaWindow() used = %s for %s, want no reading", pctString(got), p.Provider)
		}
		if got := p.UsedPercent(); got != nil {
			t.Errorf("UsedPercent() = %v for %s, want nil", *got, p.Provider)
		}
	}
}

// TestQuotaWindowPerProviderFromCautOutput reads each provider's payload in
// caut's v1 output shape and checks the binding window. The window values are
// caut's own: the claude, gemini and cursor payloads are what caut's
// normalizers produce from the fixtures in coding_agent_usage_tracker
// (claude parse_usage_response_full_data and exhausted_fable_json,
// tests/fixtures/gemini/quota.json, cursor modern_summary and
// partial_breakdowns), and the codex and second claude payloads are the
// shapes live caut printed on this host (codex weekly only; claude weekly
// plus a Fable scope). Before the fix, gemini read its spent Flash-Lite
// bucket (100%, rate limited) instead of Pro's 75%, cursor read its API slice
// over the plan total, and claude read a spent Opus allowance as the account.
func TestQuotaWindowPerProviderFromCautOutput(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		payload     string
		wantPct     *float64
		wantMinutes int
		wantReset   string
	}{
		{
			name:        "codex weekly only, at 98% (live shape)",
			payload:     `{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z","identity":{"loginMethod":"pro"}}}`,
			wantPct:     float64Ptr(98),
			wantMinutes: 10080,
			wantReset:   "2026-12-14T20:55:36Z",
		},
		{
			name:        "codex weekly at 98% binds over a 4% session",
			payload:     `{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"primary":{"usedPercent":4.0,"windowMinutes":300,"resetsAt":"2026-12-08T12:00:00Z"},"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z"}}`,
			wantPct:     float64Ptr(98),
			wantMinutes: 10080,
			wantReset:   "2026-12-14T20:55:36Z",
		},
		{
			name:        "claude session, weekly and Opus/Sonnet (caut full_data)",
			payload:     `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":18.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z","resetDescription":"in 5h"},"secondary":{"usedPercent":42.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":7.5,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"scoped":[{"label":"Sonnet","kind":"weekly_scoped","isActive":false,"window":{"usedPercent":12.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"}},{"label":"Opus","kind":"weekly_scoped","isActive":false,"window":{"usedPercent":7.5,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"}}],"updatedAt":"2030-01-01T00:00:00Z","identity":{"loginMethod":"oauth"}}}`,
			wantPct:     float64Ptr(42),
			wantMinutes: 10080,
			wantReset:   "2030-01-04T00:00:00Z",
		},
		{
			name:        "claude with its Opus allowance spent reads the weekly window",
			payload:     `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"},"scoped":[{"label":"Opus","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`,
			wantPct:     float64Ptr(56),
			wantMinutes: 10080,
			wantReset:   "2030-01-04T00:00:00Z",
		},
		{
			name:        "claude weekly only plus a Fable scope (live shape)",
			payload:     `{"provider":"claude","source":"oauth","usage":{"secondary":{"usedPercent":72.0,"windowMinutes":10080,"resetsAt":"2026-12-13T20:59:59.556704Z","resetDescription":"in 5 days"},"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"normal","isActive":false,"window":{"usedPercent":38.0,"windowMinutes":10080,"resetsAt":"2026-12-13T20:59:59.556862Z","resetDescription":"in 5 days"}}],"updatedAt":"2026-12-08T20:10:27.624617Z"}}`,
			wantPct:     float64Ptr(72),
			wantMinutes: 10080,
			wantReset:   "2026-12-13T20:59:59.556704Z",
		},
		{
			name:      "gemini Pro 75%, Flash 0%, Flash-Lite 100% (caut quota.json) reads Pro",
			payload:   `{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash","kind":"REQUESTS","isActive":false,"window":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":25.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-future-model","kind":"REQUESTS","isActive":false,"window":{"usedPercent":50.0}}],"updatedAt":"2030-01-01T00:00:00Z","identity":{"accountOrganization":"test-project","loginMethod":"oauth"}}}`,
			wantPct:   float64Ptr(75),
			wantReset: "2030-01-02T04:04:05Z",
		},
		{
			name:        "cursor plan total over its Auto and API slices (caut modern_summary)",
			payload:     `{"provider":"cursor","source":"web","usage":{"primary":{"usedPercent":0.441025641025641,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"secondary":{"usedPercent":0.36,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"tertiary":{"usedPercent":0.7111111111111111,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"updatedAt":"2026-11-15T00:00:00Z","identity":{"loginMethod":"Cursor pro"}}}`,
			wantPct:     float64Ptr(0.441025641025641),
			wantMinutes: 43200,
			wantReset:   "2026-12-01T00:00:00Z",
		},
		{
			name:    "cursor Auto/API breakdown without a total has no reading (caut partial_breakdowns)",
			payload: `{"provider":"cursor","source":"web","usage":{"secondary":{"usedPercent":20.0},"tertiary":{"usedPercent":80.0},"updatedAt":"2026-11-15T00:00:00Z","identity":{"loginMethod":"Cursor pro"}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p ProviderPayload
			if err := json.Unmarshal([]byte(tc.payload), &p); err != nil {
				t.Fatalf("unmarshal caut payload: %v", err)
			}
			got := p.QuotaWindow()
			if tc.wantPct == nil {
				if got != nil || p.UsedPercent() != nil || p.GetResetTime() != nil {
					t.Fatalf("QuotaWindow() used = %s, want no reading", pctString(got))
				}
				return
			}
			if got == nil || got.UsedPercent == nil || *got.UsedPercent != *tc.wantPct {
				t.Fatalf("QuotaWindow() used = %s, want %v%%", pctString(got), *tc.wantPct)
			}
			gotMinutes := 0
			if got.WindowMinutes != nil {
				gotMinutes = *got.WindowMinutes
			}
			if gotMinutes != tc.wantMinutes {
				t.Fatalf("QuotaWindow() minutes = %d, want %d", gotMinutes, tc.wantMinutes)
			}
			wantReset, err := time.Parse(time.RFC3339Nano, tc.wantReset)
			if err != nil {
				t.Fatal(err)
			}
			if got.ResetsAt == nil || !got.ResetsAt.Equal(wantReset) {
				t.Fatalf("QuotaWindow() reset = %v, want %s", got.ResetsAt, tc.wantReset)
			}
			// UsedPercent and GetResetTime read the same window.
			if used := p.UsedPercent(); used == nil || *used != *tc.wantPct {
				t.Fatalf("UsedPercent() = %s, want %v%%", pctString(&RateWindow{UsedPercent: used}), *tc.wantPct)
			}
			if reset := p.GetResetTime(); reset == nil || !reset.Equal(wantReset) {
				t.Fatalf("GetResetTime() = %v, want %s", reset, tc.wantReset)
			}
		})
	}
}

// bd-b4p46: once QuotaWindow stopped reading one model's allowance as the
// account's limit, nothing reported those allowances. BindingWindow names
// the window QuotaWindow reads and ScopedWindows lists the model-scoped ones,
// each with caut's own name for it: a scoped entry's label, or for a caut
// that gave no scoped list, its slot label (Provider::session_label,
// weekly_label, tertiary_label in coding_agent_usage_tracker). The payloads
// are caut's: claude's exhausted_fable_json and parse_usage_response_full_data
// fixtures, tests/fixtures/claude/rate_limit_full.json as caut printed it
// before it had a scoped list, tests/fixtures/gemini/quota.json with and
// without that list, the codex weekly-only shape live caut prints, and
// cursor's modern_summary.
func TestBindingAndScopedWindowsFromCautOutput(t *testing.T) {
	t.Parallel()

	type scoped struct {
		label, kind, severity string
		active                bool
		pct                   float64
	}
	for _, tc := range []struct {
		name         string
		payload      string
		bindingLabel string // "" when caut measured no account-wide window
		bindingKind  string
		bindingPct   float64
		scoped       []scoped
	}{
		{
			name:         "claude with its Fable allowance spent (caut exhausted_fable_json)",
			payload:      `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z","resetDescription":"in 5h"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z","resetDescription":"in 3 days"},"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z","resetDescription":"in 3 days"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`,
			bindingLabel: "Weekly",
			bindingPct:   56,
			scoped:       []scoped{{label: "Fable", kind: "weekly_scoped", severity: "critical", active: true, pct: 100}},
		},
		{
			name:         "claude session, weekly and both model allowances (caut full_data)",
			payload:      `{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":18.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z","resetDescription":"in 5h"},"secondary":{"usedPercent":42.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":7.5,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"scoped":[{"label":"Sonnet","kind":"weekly_scoped","isActive":false,"window":{"usedPercent":12.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"}},{"label":"Opus","kind":"weekly_scoped","isActive":false,"window":{"usedPercent":7.5,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"}}],"updatedAt":"2030-01-01T00:00:00Z","identity":{"loginMethod":"oauth"}}}`,
			bindingLabel: "Weekly",
			bindingPct:   42,
			scoped:       []scoped{{label: "Sonnet", kind: "weekly_scoped", pct: 12}, {label: "Opus", kind: "weekly_scoped", pct: 7.5}},
		},
		{
			name:         "claude tertiary without a scoped list reads as Opus/Sonnet (caut rate_limit_full.json)",
			payload:      `{"provider":"claude","source":"cli","usage":{"primary":{"usedPercent":30.0,"windowMinutes":180,"resetsAt":"2026-01-18T14:00:00Z","resetDescription":"resets in 2h"},"secondary":{"usedPercent":15.0,"windowMinutes":10080,"resetsAt":"2026-01-20T00:00:00Z","resetDescription":"resets Mon 12:00 AM"},"tertiary":{"usedPercent":8.0,"windowMinutes":10080,"resetsAt":"2026-01-20T00:00:00Z","resetDescription":"Opus/Sonnet tier"},"updatedAt":"2026-01-18T12:00:00Z","identity":{"accountEmail":"user@example.com","loginMethod":"oauth"}}}`,
			bindingLabel: "Session",
			bindingPct:   30,
			scoped:       []scoped{{label: "Opus/Sonnet", pct: 8}},
		},
		{
			name:         "gemini buckets (caut quota.json)",
			payload:      `{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash","kind":"REQUESTS","isActive":false,"window":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":25.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-future-model","kind":"REQUESTS","isActive":false,"window":{"usedPercent":50.0}}],"updatedAt":"2030-01-01T00:00:00Z","identity":{"accountOrganization":"test-project","loginMethod":"oauth"}}}`,
			bindingLabel: "Pro",
			bindingPct:   75,
			// The gemini-2.5-pro INPUT_TOKENS bucket (75%) is the one caut
			// copied into the Pro slot: it is the binding window, not listed
			// again (S4-N2). Pro's REQUESTS bucket is a window of its own.
			scoped: []scoped{
				{label: "gemini-2.5-flash", kind: "REQUESTS", pct: 0},
				{label: "gemini-2.5-flash-lite", kind: "REQUESTS", pct: 100},
				{label: "gemini-2.5-pro", kind: "REQUESTS", pct: 25},
				{label: "gemini-future-model", kind: "REQUESTS", pct: 50},
			},
		},
		{
			name:         "gemini slots without a scoped list read as Pro, Flash and Flash Lite",
			payload:      `{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"updatedAt":"2030-01-01T00:00:00Z"}}`,
			bindingLabel: "Pro",
			bindingPct:   75,
			// Pro is the binding window; listing its slot again showed
			// "Pro 75%" twice (S4-N2).
			scoped: []scoped{{label: "Flash", pct: 0}, {label: "Flash Lite", pct: 100}},
		},
		{
			// caut labels a gemini bucket with no modelId "All models" and
			// fills no slot with it (providers/gemini normalize_quota). It
			// covers every model, so a spent one is the account's limit, not
			// a model's (S4-N2).
			name:         "gemini All models bucket binds the account (caut normalize_quota, bucket without modelId)",
			payload:      `{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":40.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"All models","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T05:00:00Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":40.0,"resetsAt":"2030-01-02T03:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`,
			bindingLabel: "All models",
			bindingKind:  "REQUESTS",
			bindingPct:   100,
			scoped:       []scoped{{label: "gemini-2.5-pro", kind: "REQUESTS", pct: 40}},
		},
		{
			name:         "gemini with only an All models bucket",
			payload:      `{"provider":"gemini","source":"oauth","usage":{"scoped":[{"label":"All models","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":30.0}}],"updatedAt":"2030-01-01T00:00:00Z"}}`,
			bindingLabel: "All models",
			bindingKind:  "INPUT_TOKENS",
			bindingPct:   30,
		},
		{
			// A usage response whose limits[] holds only weekly_scoped
			// entries: caut fills no slot and lists the model allowance. It
			// binds Fable work only, so there is no account reading, but the
			// payload has usage data (S4-N2).
			name:    "claude with only a model allowance (caut parse_oauth_usage_response, limits[] scoped only)",
			payload: `{"provider":"claude","source":"oauth","usage":{"scoped":[{"label":"Fable","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}`,
			scoped:  []scoped{{label: "Fable", kind: "weekly_scoped", severity: "critical", active: true, pct: 100}},
		},
		{
			name:         "codex weekly only (live shape)",
			payload:      `{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z","identity":{"loginMethod":"pro"}}}`,
			bindingLabel: "Weekly",
			bindingPct:   98,
		},
		{
			name:         "cursor's Auto and API slices are plan slices, not model allowances (caut modern_summary)",
			payload:      `{"provider":"cursor","source":"web","usage":{"primary":{"usedPercent":0.441025641025641,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"secondary":{"usedPercent":0.36,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"tertiary":{"usedPercent":0.7111111111111111,"windowMinutes":43200,"resetsAt":"2026-12-01T00:00:00Z"},"updatedAt":"2026-11-15T00:00:00Z","identity":{"loginMethod":"Cursor pro"}}}`,
			bindingLabel: "Total",
			bindingPct:   0.441025641025641,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p ProviderPayload
			if err := json.Unmarshal([]byte(tc.payload), &p); err != nil {
				t.Fatalf("unmarshal caut payload: %v", err)
			}
			if !p.HasUsageData() {
				t.Fatalf("HasUsageData() = false for a payload caut measured windows for")
			}
			binding := p.BindingWindow()
			if tc.bindingLabel == "" {
				if binding != nil || p.QuotaWindow() != nil || p.UsedPercent() != nil {
					t.Fatalf("BindingWindow() = %+v, want none: no window caut reported binds the account", binding)
				}
			} else {
				if binding == nil || binding.Label != tc.bindingLabel || binding.Kind != tc.bindingKind ||
					binding.Window.UsedPercent == nil || *binding.Window.UsedPercent != tc.bindingPct {
					t.Fatalf("BindingWindow() = %+v (used %s), want %s %s at %v%%", binding, pctString(windowOf(binding)), tc.bindingLabel, tc.bindingKind, tc.bindingPct)
				}
				if binding.Window != p.QuotaWindow() {
					t.Fatalf("BindingWindow() is not the window QuotaWindow() reads")
				}
				if pct := p.UsedPercent(); pct == nil || *pct != tc.bindingPct {
					t.Fatalf("UsedPercent() = %s, want the binding window's %v%%", pctString(p.QuotaWindow()), tc.bindingPct)
				}
			}
			got := p.ScopedWindows()
			if len(got) != len(tc.scoped) {
				t.Fatalf("ScopedWindows() = %d windows %+v, want %d", len(got), got, len(tc.scoped))
			}
			for i, want := range tc.scoped {
				w := got[i]
				if w.Label != want.label || w.Kind != want.kind || w.Severity != want.severity || w.IsActive != want.active ||
					w.Window == nil || w.Window.UsedPercent == nil || *w.Window.UsedPercent != want.pct {
					t.Fatalf("ScopedWindows()[%d] = %+v (used %s), want %+v", i, w, pctString(w.Window), want)
				}
				if binding != nil && w.Window == binding.Window {
					t.Fatalf("ScopedWindows()[%d] = %+v is the binding window listed again", i, w)
				}
			}
		})
	}
}

func windowOf(w *NamedWindow) *RateWindow {
	if w == nil {
		return nil
	}
	return w.Window
}

func float64Ptr(v float64) *float64 { return &v }

// pctString renders a window's used percentage for failure messages.
func pctString(w *RateWindow) string {
	if w == nil || w.UsedPercent == nil {
		return "none"
	}
	return fmt.Sprintf("%v%%", *w.UsedPercent)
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
			// caut's has_quota counts its scoped list (S4-N2).
			name: "scoped list only",
			p: ProviderPayload{
				Usage: UsageSnapshot{
					Scoped: []ScopedWindow{{Label: "Fable", Window: RateWindow{UsedPercent: float64Ptr(100)}}},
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
