package dashboard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/scanner"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

func TestDashboardPaneIdentity(t *testing.T) {
	registry := persona.NewRegistry()
	registry.Add(&persona.Persona{
		Name:          "reviewer",
		FocusPatterns: []string{"internal/**", "docs/**"},
	})

	tests := []struct {
		name        string
		pane        tmux.Pane
		registry    *persona.Registry
		wantName    string
		wantPersona bool
	}{
		{
			name:        "persona variant",
			pane:        tmux.Pane{Type: tmux.AgentCodex, Variant: "reviewer"},
			registry:    registry,
			wantName:    "reviewer",
			wantPersona: true,
		},
		{
			name:     "ordinary model variant",
			pane:     tmux.Pane{Type: tmux.AgentCodex, Variant: "gpt-5.3-codex"},
			registry: registry,
			wantName: "Codex",
		},
		{
			name:     "missing registry",
			pane:     tmux.Pane{Type: tmux.AgentClaude, Variant: "reviewer"},
			wantName: "Claude",
		},
		{
			name:     "no variant",
			pane:     tmux.Pane{Type: tmux.AgentGemini},
			registry: registry,
			wantName: "Gemini",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotPersona := dashboardPaneIdentity(tc.pane, tc.registry)
			if gotName != tc.wantName {
				t.Fatalf("dashboardPaneIdentity() name = %q, want %q", gotName, tc.wantName)
			}
			if (gotPersona != nil) != tc.wantPersona {
				t.Fatalf("dashboardPaneIdentity() persona = %#v, want presence %t", gotPersona, tc.wantPersona)
			}
		})
	}
}

func TestDashboardPaneDetailShowsPersonaFocusPatterns(t *testing.T) {
	m := newTestModel(120)
	m.panes[0].Type = tmux.AgentClaude
	m.panes[0].Variant = "architect"

	rendered := status.StripANSI(m.renderPaneDetail(80))
	for _, want := range []string{"architect", "Persona:", "Focus:", "docs/**"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered persona detail missing %q:\n%s", want, rendered)
		}
	}
}

// ---------------------------------------------------------------------------
// rchStatusActive — pure function
// ---------------------------------------------------------------------------

func TestRchStatusActive(t *testing.T) {

	tests := []struct {
		name   string
		status *tools.RCHStatus
		want   bool
	}{
		{"nil status", nil, false},
		{"empty workers", &tools.RCHStatus{}, false},
		{"worker no build no queue", &tools.RCHStatus{
			Workers: []tools.RCHWorker{{Name: "w1"}},
		}, false},
		{"worker with current build", &tools.RCHStatus{
			Workers: []tools.RCHWorker{{Name: "w1", CurrentBuild: "cargo build"}},
		}, true},
		{"worker with queue", &tools.RCHStatus{
			Workers: []tools.RCHWorker{{Name: "w1", Queue: 3}},
		}, true},
		{"whitespace only build", &tools.RCHStatus{
			Workers: []tools.RCHWorker{{Name: "w1", CurrentBuild: "   \t  "}},
		}, false},
		{"multiple workers first active", &tools.RCHStatus{
			Workers: []tools.RCHWorker{
				{Name: "w1", CurrentBuild: "make"},
				{Name: "w2"},
			},
		}, true},
		{"multiple workers second active", &tools.RCHStatus{
			Workers: []tools.RCHWorker{
				{Name: "w1"},
				{Name: "w2", Queue: 1},
			},
		}, true},
		{"multiple workers none active", &tools.RCHStatus{
			Workers: []tools.RCHWorker{
				{Name: "w1", CurrentBuild: ""},
				{Name: "w2", Queue: 0},
			},
		}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rchStatusActive(tc.status)
			if got != tc.want {
				t.Errorf("rchStatusActive() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// logPanelSize — pure function with interface
// ---------------------------------------------------------------------------

type mockSizedPanel struct {
	w, h int
}

func (m mockSizedPanel) Width() int  { return m.w }
func (m mockSizedPanel) Height() int { return m.h }

func TestLogPanelSize(t *testing.T) {

	tests := []struct {
		name  string
		pname string
		panel sizedPanel
		want  string
	}{
		{"nil panel", "main", nil, "main=0x0"},
		{"zero size", "detail", mockSizedPanel{0, 0}, "detail=0x0"},
		{"normal size", "grid", mockSizedPanel{80, 24}, "grid=80x24"},
		{"large size", "output", mockSizedPanel{200, 60}, "output=200x60"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := logPanelSize(tc.pname, tc.panel)
			if got != tc.want {
				t.Errorf("logPanelSize(%q, ...) = %q, want %q", tc.pname, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// hasMetricsData — pure function
// ---------------------------------------------------------------------------

func TestHasMetricsData(t *testing.T) {

	tests := []struct {
		name string
		data panels.MetricsData
		want bool
	}{
		{"all nil", panels.MetricsData{}, false},
		{"coverage only", panels.MetricsData{Coverage: &ensemble.CoverageReport{}}, true},
		{"redundancy only", panels.MetricsData{Redundancy: &ensemble.RedundancyAnalysis{}}, true},
		{"velocity only", panels.MetricsData{Velocity: &ensemble.VelocityReport{}}, true},
		{"conflicts only", panels.MetricsData{Conflicts: &ensemble.ConflictDensity{}}, true},
		{"all set", panels.MetricsData{
			Coverage:   &ensemble.CoverageReport{},
			Redundancy: &ensemble.RedundancyAnalysis{},
			Velocity:   &ensemble.VelocityReport{},
			Conflicts:  &ensemble.ConflictDensity{},
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hasMetricsData(tc.data)
			if got != tc.want {
				t.Errorf("hasMetricsData() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// slicesEqual — pure function
// ---------------------------------------------------------------------------

func TestSlicesEqual(t *testing.T) {

	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{"both nil", nil, nil, true},
		{"both empty", []string{}, []string{}, true},
		{"nil vs empty", nil, []string{}, true},
		{"equal single", []string{"a"}, []string{"a"}, true},
		{"equal multi", []string{"a", "b", "c"}, []string{"a", "b", "c"}, true},
		{"different length", []string{"a"}, []string{"a", "b"}, false},
		{"same length different content", []string{"a", "b"}, []string{"a", "c"}, false},
		{"order matters", []string{"a", "b"}, []string{"b", "a"}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := slicesEqual(tc.a, tc.b)
			if got != tc.want {
				t.Errorf("slicesEqual(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// recordCostOutputDelta — method with pure dependencies
// ---------------------------------------------------------------------------

func TestRecordCostOutputDelta(t *testing.T) {

	t.Run("empty pane ID returns early", func(t *testing.T) {
		m := &Model{}
		m.recordCostOutputDelta("", "gpt-4", "old", "new")
		if m.costOutputTokens != nil {
			t.Error("should not init maps on empty paneID")
		}
	})

	t.Run("empty current output returns early", func(t *testing.T) {
		m := &Model{}
		m.recordCostOutputDelta("p1", "gpt-4", "old", "")
		if m.costOutputTokens != nil {
			t.Error("should not init maps on empty currentOutput")
		}
	})

	t.Run("nil maps initialized on valid input", func(t *testing.T) {
		m := &Model{}
		m.recordCostOutputDelta("p1", "gpt-4", "", "some new output here with enough tokens to register")
		if m.costOutputTokens == nil {
			t.Fatal("costOutputTokens should be initialized")
		}
		if m.costModels == nil {
			t.Fatal("costModels should be initialized")
		}
	})

	t.Run("identical output no delta", func(t *testing.T) {
		m := &Model{}
		m.recordCostOutputDelta("p1", "gpt-4", "same\ntext\n", "same\ntext\n")
		if m.costOutputTokens != nil && m.costOutputTokens["p1"] > 0 {
			t.Error("should not record tokens for identical output")
		}
	})

	t.Run("new output records tokens and model", func(t *testing.T) {
		m := &Model{
			costOutputTokens: make(map[string]int),
			costModels:       make(map[string]string),
		}
		m.recordCostOutputDelta("p1", "claude-opus", "line1\nline2\n", "line2\nline3\nline4 with more text for tokens\n")
		if m.costOutputTokens["p1"] <= 0 {
			t.Error("should have recorded positive tokens for output delta")
		}
		if m.costModels["p1"] != "claude-opus" {
			t.Errorf("costModels[p1] = %q, want %q", m.costModels["p1"], "claude-opus")
		}
	})

	t.Run("empty model name not stored", func(t *testing.T) {
		m := &Model{
			costOutputTokens: make(map[string]int),
			costModels:       make(map[string]string),
		}
		m.recordCostOutputDelta("p2", "", "old\n", "old\nnew text with tokens\n")
		if _, ok := m.costModels["p2"]; ok {
			t.Error("should not store empty model name")
		}
	})

	t.Run("tokens accumulate across calls", func(t *testing.T) {
		m := &Model{
			costOutputTokens: make(map[string]int),
			costModels:       make(map[string]string),
		}
		m.recordCostOutputDelta("p3", "gpt-4", "", "first batch of output text here\n")
		first := m.costOutputTokens["p3"]

		m.recordCostOutputDelta("p3", "gpt-4", "first batch of output text here\n", "first batch of output text here\nsecond batch of output\n")
		second := m.costOutputTokens["p3"]

		if second <= first {
			t.Errorf("tokens should accumulate: first=%d, second=%d", first, second)
		}
	})
}

// ---------------------------------------------------------------------------
// renderHealthBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderHealthBadge(t *testing.T) {

	th := theme.Current()

	tests := []struct {
		name         string
		healthStatus string
		wantEmpty    bool
		wantContains string
	}{
		{"empty status", "", true, ""},
		{"unknown status", "unknown", true, ""},
		{"unavailable", "unavailable", true, ""},
		{"unrecognized status", "bogus", true, ""},
		{"ok status", "ok", false, "healthy"},
		{"warning status", "warning", false, "drift"},
		{"critical status", "critical", false, "critical"},
		{"no baseline", "no_baseline", false, "no baseline"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{theme: th, healthStatus: tc.healthStatus}
			got := m.renderHealthBadge()
			if tc.wantEmpty && got != "" {
				t.Errorf("renderHealthBadge() = %q, want empty", got)
			}
			if !tc.wantEmpty && got == "" {
				t.Error("renderHealthBadge() returned empty, want non-empty")
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("renderHealthBadge() = %q, missing %q", got, tc.wantContains)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderScanBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderScanBadge(t *testing.T) {

	th := theme.Current()

	tests := []struct {
		name         string
		scanStatus   string
		scanTotals   scanner.ScanTotals
		wantEmpty    bool
		wantContains string
	}{
		{"empty status", "", scanner.ScanTotals{}, true, ""},
		{"unavailable", "unavailable", scanner.ScanTotals{}, true, ""},
		{"unrecognized", "bogus", scanner.ScanTotals{}, true, ""},
		{"clean no findings", "clean", scanner.ScanTotals{}, false, "scan clean"},
		{"clean with findings", "clean", scanner.ScanTotals{Critical: 1, Warning: 2, Info: 3}, false, "scan 1/2/3"},
		{"warning", "warning", scanner.ScanTotals{Warning: 5}, false, "scan 5 warn"},
		{"critical", "critical", scanner.ScanTotals{Critical: 3}, false, "scan 3 crit"},
		{"error", "error", scanner.ScanTotals{}, false, "scan error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{theme: th, scanStatus: tc.scanStatus, scanTotals: tc.scanTotals}
			got := m.renderScanBadge()
			if tc.wantEmpty && got != "" {
				t.Errorf("renderScanBadge() = %q, want empty", got)
			}
			if !tc.wantEmpty && got == "" {
				t.Error("renderScanBadge() returned empty, want non-empty")
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("renderScanBadge() = %q, missing %q", got, tc.wantContains)
			}
		})
	}
}

// The ticker's Bugs segment must report the UBS scan the dashboard actually
// received (bd-lytkc). Drives the production path: New, the ScanStatusMsg the
// scan fetch emits, and the animation tick that rebuilds the ticker.
func TestTickerBugsSegmentFollowsScanResult(t *testing.T) {
	tests := []struct {
		name   string
		status string // "" sends no scan result at all
		totals scanner.ScanTotals
		want   string
	}{
		{"no scan yet", "", scanner.ScanTotals{}, "Bugs: --"},
		{"critical and warning findings", "critical", scanner.ScanTotals{Critical: 2, Warning: 5, Info: 7}, "Bugs: 2!/5w"},
		{"warnings only", "warning", scanner.ScanTotals{Warning: 3}, "Bugs: 3w"},
		{"clean scan", "clean", scanner.ScanTotals{Info: 4}, "Bugs: OK"},
		{"scanner unavailable", "unavailable", scanner.ScanTotals{}, "Bugs: --"},
		{"scan failed", "error", scanner.ScanTotals{}, "Bugs: --"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := New("test", "")
			updated, _ := m.Update(tea.WindowSizeMsg{Width: 400, Height: 50})
			m = updated.(Model)
			if tc.status != "" {
				gen := m.nextGen(refreshScan)
				updated, _ = m.Update(ScanStatusMsg{Status: tc.status, Totals: tc.totals, Duration: time.Second, Gen: gen})
				m = updated.(Model)
			}
			updated, _ = m.Update(DashboardTickMsg(time.Now()))
			m = updated.(Model)

			ticker := status.StripANSI(m.tickerPanel.View())
			if !strings.Contains(ticker, tc.want) {
				t.Fatalf("ticker = %q, want segment %q", ticker, tc.want)
			}
		})
	}
}

// Review E5: when scanner policy disables every language the dashboard's scan
// fetch runs no scan. That is not a clean tree, so the ticker must keep the
// not-scanned "Bugs: --" instead of "Bugs: OK". Drives the production fetch
// with a configured UBS path the policy check refuses to run.
func TestScanFetchWithEveryLanguageDisabledReportsNoScan(t *testing.T) {
	dir := t.TempDir()
	ubs := filepath.Join(dir, "ubs")
	// Present so the scanner counts as installed; a run would fail loudly.
	if err := os.WriteFile(ubs, []byte("#!/bin/sh\necho 'ubs must not run when every language is disabled' >&2\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Scanner.UBSPath = ubs
	cfg.Scanner.Defaults.Languages = []string{"go"}
	cfg.Scanner.Tools.Disabled = []string{"go"}
	if _, _, err := cfg.Scanner.ResolveScanLanguages(nil, nil); !errors.Is(err, config.ErrAllScanLanguagesDisabled) {
		t.Fatalf("fixture policy must disable every language, got %v", err)
	}

	m := New("test", "")
	m.cfg = cfg
	m.projectDir = t.TempDir()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 400, Height: 50})
	m = updated.(Model)

	msg, ok := m.fetchScanStatusWithContext(context.Background())().(ScanStatusMsg)
	if !ok {
		t.Fatal("scan fetch did not return a ScanStatusMsg")
	}
	if msg.Status == "clean" || msg.Status == "" || msg.Err != nil {
		t.Fatalf("scan fetch with every language disabled = %+v, want a not-scanned status", msg)
	}
	updated, _ = m.Update(msg)
	m = updated.(Model)
	updated, _ = m.Update(DashboardTickMsg(time.Now()))
	m = updated.(Model)
	if ticker := status.StripANSI(m.tickerPanel.View()); !strings.Contains(ticker, "Bugs: --") {
		t.Fatalf("ticker = %q, want the not-scanned segment %q", ticker, "Bugs: --")
	}
	if badge := m.renderScanBadge(); strings.Contains(status.StripANSI(badge), "clean") {
		t.Fatalf("scan badge = %q claims a clean scan", badge)
	}
}

// ---------------------------------------------------------------------------
// renderAgentMailBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderAgentMailBadge(t *testing.T) {

	th := theme.Current()

	tests := []struct {
		name         string
		available    bool
		connected    bool
		locks        int
		wantEmpty    bool
		wantContains string
	}{
		{"not available", false, false, 0, true, ""},
		{"available connected no locks", true, true, 0, false, "mail"},
		{"available connected with locks", true, true, 5, false, "5 locks"},
		{"available disconnected", true, false, 0, false, "offline"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{
				theme:              th,
				agentMailAvailable: tc.available,
				agentMailConnected: tc.connected,
				agentMailLocks:     tc.locks,
			}
			got := m.renderAgentMailBadge()
			if tc.wantEmpty && got != "" {
				t.Errorf("renderAgentMailBadge() = %q, want empty", got)
			}
			if !tc.wantEmpty && got == "" {
				t.Error("renderAgentMailBadge() returned empty, want non-empty")
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("renderAgentMailBadge() = %q, missing %q", got, tc.wantContains)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderCheckpointBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderCheckpointBadge(t *testing.T) {

	th := theme.Current()

	tests := []struct {
		name         string
		count        int
		status       string
		wantEmpty    bool
		wantContains string
	}{
		{"zero count", 0, "recent", true, ""},
		{"empty status", 3, "", true, ""},
		{"none status", 3, "none", true, ""},
		{"unrecognized status", 3, "bogus", true, ""},
		{"recent", 2, "recent", false, "2 ckpt"},
		{"stale", 5, "stale", false, "5 stale"},
		{"old", 1, "old", false, "1 old"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{
				theme:            th,
				checkpointCount:  tc.count,
				checkpointStatus: tc.status,
			}
			got := m.renderCheckpointBadge()
			if tc.wantEmpty && got != "" {
				t.Errorf("renderCheckpointBadge() = %q, want empty", got)
			}
			if !tc.wantEmpty && got == "" {
				t.Error("renderCheckpointBadge() returned empty, want non-empty")
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("renderCheckpointBadge() = %q, missing %q", got, tc.wantContains)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderDCGBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderDCGBadge(t *testing.T) {

	th := theme.Current()

	tests := []struct {
		name         string
		enabled      bool
		available    bool
		blocked      int
		err          error
		wantEmpty    bool
		wantContains string
	}{
		{"not enabled", false, false, 0, nil, true, ""},
		{"enabled error", true, true, 3, errors.New("dcg failed"), false, "DCG error"},
		{"enabled not available", true, false, 0, nil, false, "DCG missing"},
		{"enabled available no blocks", true, true, 0, nil, false, "DCG"},
		{"enabled available with blocks", true, true, 3, nil, false, "DCG 3 blocked"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{
				theme:        th,
				dcgEnabled:   tc.enabled,
				dcgAvailable: tc.available,
				dcgBlocked:   tc.blocked,
				dcgError:     tc.err,
			}
			got := m.renderDCGBadge()
			if tc.wantEmpty && got != "" {
				t.Errorf("renderDCGBadge() = %q, want empty", got)
			}
			if !tc.wantEmpty && got == "" {
				t.Error("renderDCGBadge() returned empty, want non-empty")
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Errorf("renderDCGBadge() = %q, missing %q", got, tc.wantContains)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderRateLimitAlert — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderRateLimitAlert(t *testing.T) {

	th := theme.Current()

	t.Run("no rate limited panes", func(t *testing.T) {
		m := Model{
			theme: th,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "working"},
				"%2": {State: "idle"},
			},
		}
		got := m.renderRateLimitAlert()
		if got != "" {
			t.Errorf("expected empty for no rate-limited panes, got %q", got)
		}
	})

	t.Run("single rate limited pane", func(t *testing.T) {
		m := Model{
			theme:   th,
			session: "myproj",
			width:   120,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "rate_limited"},
				"%2": {State: "working"},
			},
		}
		got := m.renderRateLimitAlert()
		if got == "" {
			t.Fatal("expected non-empty alert for rate-limited pane")
		}
		if !strings.Contains(got, "Rate limit") {
			t.Errorf("expected 'Rate limit' in alert, got %q", got)
		}
		if !strings.Contains(got, "pane 1") {
			t.Errorf("expected 'pane 1' in alert, got %q", got)
		}
	})

	t.Run("multiple rate limited panes", func(t *testing.T) {
		m := Model{
			theme:   th,
			session: "myproj",
			width:   120,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
				{ID: "%3", Index: 3, Type: tmux.AgentGemini},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "rate_limited"},
				"%2": {State: "rate_limited"},
				"%3": {State: "working"},
			},
		}
		got := m.renderRateLimitAlert()
		if got == "" {
			t.Fatal("expected non-empty alert for multiple rate-limited panes")
		}
		if !strings.Contains(got, "panes") {
			t.Errorf("expected 'panes' (plural) in alert, got %q", got)
		}
	})

	t.Run("empty panes list", func(t *testing.T) {
		m := Model{theme: th}
		got := m.renderRateLimitAlert()
		if got != "" {
			t.Errorf("expected empty for no panes, got %q", got)
		}
	})

	t.Run("pane status missing", func(t *testing.T) {
		m := Model{
			theme:      th,
			panes:      []tmux.Pane{{ID: "%1", Index: 1, Type: tmux.AgentClaude}},
			paneStatus: map[string]PaneStatus{},
		}
		got := m.renderRateLimitAlert()
		if got != "" {
			t.Errorf("expected empty when pane status missing, got %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// tierLabel — pure function
// ---------------------------------------------------------------------------

func TestTierLabel(t *testing.T) {

	tests := []struct {
		name string
		tier layout.Tier
		want string
	}{
		{"narrow", layout.TierNarrow, "narrow"},
		{"split", layout.TierSplit, "split"},
		{"wide", layout.TierWide, "wide"},
		{"ultra", layout.TierUltra, "ultra"},
		{"mega", layout.TierMega, "mega"},
		{"unknown tier", layout.Tier(99), "tier-99"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tierLabel(tc.tier)
			if got != tc.want {
				t.Errorf("tierLabel(%d) = %q, want %q", tc.tier, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// normalizedHelpVerbosity — pure function
// ---------------------------------------------------------------------------

func TestNormalizeHelpVerbosity(t *testing.T) {

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", "full"},
		{"minimal", "minimal", "minimal"},
		{"MINIMAL uppercase", "MINIMAL", "minimal"},
		{"minimal with spaces", "  minimal  ", "minimal"},
		{"full", "full", "full"},
		{"unknown", "detailed", "full"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizedHelpVerbosity(tc.input)
			if got != tc.want {
				t.Errorf("normalizedHelpVerbosity(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// renderDiagnosticsBar — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderDiagnosticsBar_BranchCoverage(t *testing.T) {

	th := theme.Current()

	t.Run("default ok state", func(t *testing.T) {
		m := Model{theme: th}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "diag") {
			t.Error("expected 'diag' label in diagnostics bar")
		}
	})

	t.Run("fetching session state", func(t *testing.T) {
		m := Model{
			theme:           th,
			fetchingSession: true,
			lastPaneFetch:   time.Now().Add(-500 * time.Millisecond),
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "fetching") {
			t.Error("expected 'fetching' in session part")
		}
	})

	t.Run("session fetch latency", func(t *testing.T) {
		m := Model{
			theme:               th,
			sessionFetchLatency: 250 * time.Millisecond,
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "250ms") {
			t.Errorf("expected '250ms' latency, got %q", got)
		}
	})

	t.Run("session error overrides latency", func(t *testing.T) {
		m := Model{
			theme:               th,
			sessionFetchLatency: 100 * time.Millisecond,
			err:                 errors.New("connection failed"),
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "error") {
			t.Error("expected 'error' in session part when err is set")
		}
	})

	t.Run("fetching context state", func(t *testing.T) {
		m := Model{
			theme:            th,
			fetchingContext:  true,
			lastContextFetch: time.Now().Add(-200 * time.Millisecond),
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "fetching") {
			t.Error("expected 'fetching' in context/status part")
		}
	})

	t.Run("status fetch latency", func(t *testing.T) {
		m := Model{
			theme:              th,
			statusFetchLatency: 150 * time.Millisecond,
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "150ms") {
			t.Errorf("expected '150ms' in status part, got %q", got)
		}
	})

	t.Run("status fetch error overrides latency", func(t *testing.T) {
		m := Model{
			theme:              th,
			statusFetchLatency: 100 * time.Millisecond,
			statusFetchErr:     errors.New("timeout"),
		}
		got := m.renderDiagnosticsBar(80)
		if !strings.Contains(got, "error") {
			t.Error("expected 'error' in status part when statusFetchErr is set")
		}
	})

	t.Run("wide width shows age section", func(t *testing.T) {
		m := Model{theme: th}
		m.lastUpdated[refreshSession] = time.Now().Add(-30 * time.Second)
		got := m.renderDiagnosticsBar(120)
		if !strings.Contains(got, "age") {
			t.Error("expected 'age' section at width >= 120")
		}
		if !strings.Contains(got, "panes") {
			t.Error("expected 'panes' age label")
		}
	})

	t.Run("narrow width hides age", func(t *testing.T) {
		m := Model{theme: th}
		got := m.renderDiagnosticsBar(100)
		if strings.Contains(got, "age") {
			t.Error("should not show age section at width < 120")
		}
	})

	t.Run("age with zero timestamps shows n/a", func(t *testing.T) {
		m := Model{theme: th}
		got := m.renderDiagnosticsBar(120)
		if !strings.Contains(got, "n/a") {
			t.Error("expected 'n/a' for zero timestamps")
		}
	})
}

// ---------------------------------------------------------------------------
// renderStatsBar — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderStatsBar(t *testing.T) {

	th := theme.Current()
	ic := icons.Current()

	t.Run("minimal with no agents", func(t *testing.T) {
		m := Model{theme: th, icons: ic}
		got := m.renderStatsBar()
		if !strings.Contains(got, "0 panes") {
			t.Errorf("expected '0 panes', got %q", got)
		}
	})

	t.Run("with claude agents", func(t *testing.T) {
		m := Model{theme: th, icons: ic, claudeCount: 3}
		got := m.renderStatsBar()
		if !strings.Contains(got, "3") {
			t.Error("expected claude count '3' in stats bar")
		}
	})

	t.Run("with codex agents", func(t *testing.T) {
		m := Model{theme: th, icons: ic, codexCount: 2}
		got := m.renderStatsBar()
		if !strings.Contains(got, "2") {
			t.Error("expected codex count '2' in stats bar")
		}
	})

	t.Run("with gemini agents", func(t *testing.T) {
		m := Model{theme: th, icons: ic, geminiCount: 1}
		got := m.renderStatsBar()
		if !strings.Contains(got, "1") {
			t.Error("expected gemini count '1' in stats bar")
		}
	})

	t.Run("with grok agents", func(t *testing.T) {
		m := Model{theme: th, icons: ic, grokCount: 4}
		got := m.renderStatsBar()
		if !strings.Contains(got, "GRK 4") {
			t.Errorf("expected explicit Grok count in stats bar, got %q", got)
		}
	})

	t.Run("with user panes", func(t *testing.T) {
		m := Model{theme: th, icons: ic, userCount: 1}
		got := m.renderStatsBar()
		if !strings.Contains(got, "1") {
			t.Error("expected user count '1' in stats bar")
		}
	})

	t.Run("with all badges", func(t *testing.T) {
		m := Model{
			theme:              th,
			icons:              ic,
			claudeCount:        2,
			codexCount:         1,
			geminiCount:        1,
			grokCount:          1,
			userCount:          1,
			healthStatus:       "ok",
			scanStatus:         "clean",
			agentMailAvailable: true,
			agentMailConnected: true,
			checkpointCount:    3,
			checkpointStatus:   "recent",
			dcgEnabled:         true,
			dcgAvailable:       true,
		}
		got := m.renderStatsBar()
		if got == "" {
			t.Fatal("expected non-empty stats bar with all badges")
		}
		if !strings.Contains(got, "healthy") {
			t.Error("expected health badge in stats bar")
		}
	})
}

// ---------------------------------------------------------------------------
// renderAttentionBadge — Model method, value receiver
// ---------------------------------------------------------------------------

func TestRenderAttentionBadge(t *testing.T) {

	th := theme.Current()
	ic := icons.Current()

	t.Run("empty when no attention panel", func(t *testing.T) {
		m := Model{theme: th, icons: ic, attentionPanel: nil, attentionFeedOK: true}
		got := m.renderAttentionBadge()
		if got != "" {
			t.Errorf("expected empty badge when no attention panel, got %q", got)
		}
	})

	t.Run("empty when feed not available", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "test", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, attentionPanel: ap, attentionFeedOK: false}
		got := m.renderAttentionBadge()
		if got != "" {
			t.Errorf("expected empty badge when feed unavailable, got %q", got)
		}
	})

	t.Run("empty when no items", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData(nil, true)
		m := Model{theme: th, icons: ic, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderAttentionBadge()
		if got != "" {
			t.Errorf("expected empty badge when no items, got %q", got)
		}
	})

	t.Run("shows action required count", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "critical1", Actionability: robot.ActionabilityActionRequired},
			{Summary: "critical2", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderAttentionBadge()
		if !strings.Contains(got, "2") {
			t.Errorf("expected action count '2', got %q", got)
		}
		if !strings.Contains(got, "●") {
			t.Errorf("expected action icon ●, got %q", got)
		}
	})

	t.Run("shows interesting count", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "interesting1", Actionability: robot.ActionabilityInteresting},
			{Summary: "interesting2", Actionability: robot.ActionabilityInteresting},
			{Summary: "interesting3", Actionability: robot.ActionabilityInteresting},
		}, true)
		m := Model{theme: th, icons: ic, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderAttentionBadge()
		if !strings.Contains(got, "3") {
			t.Errorf("expected interesting count '3', got %q", got)
		}
		if !strings.Contains(got, "▲") {
			t.Errorf("expected interesting icon ▲, got %q", got)
		}
	})

	t.Run("shows both action and interesting counts", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "action", Actionability: robot.ActionabilityActionRequired},
			{Summary: "interesting1", Actionability: robot.ActionabilityInteresting},
			{Summary: "interesting2", Actionability: robot.ActionabilityInteresting},
		}, true)
		m := Model{theme: th, icons: ic, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderAttentionBadge()
		if !strings.Contains(got, "●") || !strings.Contains(got, "▲") {
			t.Errorf("expected both action and interesting icons, got %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// overlay badge attention state — renderStatsBar integration
// ---------------------------------------------------------------------------

func TestOverlayBadgeReflectsAttentionState(t *testing.T) {

	th := theme.Current()
	ic := icons.Current()

	t.Run("overlay badge calm when no attention items", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData(nil, true)
		m := Model{theme: th, icons: ic, popupMode: true, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderStatsBar()
		// Should just say "overlay" without counts
		if !strings.Contains(got, "overlay") {
			t.Errorf("expected overlay badge, got %q", got)
		}
		// Should not contain attention counts
		if strings.Contains(got, "●") || strings.Contains(got, "▲") {
			t.Errorf("did not expect attention icons in calm overlay, got %q", got)
		}
	})

	t.Run("overlay badge shows action count", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "critical", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, popupMode: true, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderStatsBar()
		// Should show overlay with action count
		if !strings.Contains(got, "overlay") {
			t.Errorf("expected overlay badge, got %q", got)
		}
		if !strings.Contains(got, "●") || !strings.Contains(got, "1") {
			t.Errorf("expected overlay badge with action count, got %q", got)
		}
	})

	t.Run("overlay badge shows interesting count when no action items", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "interesting", Actionability: robot.ActionabilityInteresting},
		}, true)
		m := Model{theme: th, icons: ic, popupMode: true, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderStatsBar()
		if !strings.Contains(got, "▲") || !strings.Contains(got, "1") {
			t.Errorf("expected overlay badge with interesting count, got %q", got)
		}
	})

	t.Run("overlay badge stays calm when feed is unavailable", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "critical", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, popupMode: true, attentionPanel: ap, attentionFeedOK: false}
		got := m.renderStatsBar()
		if !strings.Contains(got, "overlay") {
			t.Errorf("expected overlay badge, got %q", got)
		}
		if strings.Contains(got, "●") || strings.Contains(got, "▲") {
			t.Errorf("did not expect attention counts in degraded overlay badge, got %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// attention badge in non-popup stats bar
// ---------------------------------------------------------------------------

func TestStatsBarIncludesAttentionBadgeWhenNotPopup(t *testing.T) {

	th := theme.Current()
	ic := icons.Current()

	t.Run("attention badge shown in non-popup mode", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "action", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, popupMode: false, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderStatsBar()
		if !strings.Contains(got, "●") {
			t.Errorf("expected attention badge in non-popup stats bar, got %q", got)
		}
	})

	t.Run("attention badge not duplicated in popup mode", func(t *testing.T) {
		ap := panels.NewAttentionPanel()
		ap.SetData([]panels.AttentionItem{
			{Summary: "action", Actionability: robot.ActionabilityActionRequired},
		}, true)
		m := Model{theme: th, icons: ic, popupMode: true, attentionPanel: ap, attentionFeedOK: true}
		got := m.renderStatsBar()
		// Should only show overlay badge with count, not a separate attention badge
		// Count the number of ● occurrences - should be exactly 1 (in overlay badge)
		count := strings.Count(got, "●")
		if count != 1 {
			t.Errorf("expected exactly 1 action indicator in popup mode, got %d in %q", count, got)
		}
	})
}

// TestResolveCostModelForPane_Omp: omp picks its own model unless configured,
// so the cost panel prices omp panes by [models] default_omp (or a variant)
// and never borrows another vendor's pricing fallback.
func TestResolveCostModelForPane_Omp(t *testing.T) {
	m := &Model{}
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentOmp}); got != "" {
		t.Fatalf("unconfigured omp cost model = %q, want empty", got)
	}
	cfg := config.Default()
	cfg.Models.DefaultOmp = "openrouter/stealth/union-alpha"
	m.cfg = cfg
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentOmp}); got != "openrouter/stealth/union-alpha" {
		t.Fatalf("configured omp cost model = %q", got)
	}
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentOmp, Variant: "opus"}); got != "opus" {
		t.Fatalf("omp variant cost model = %q, want opus", got)
	}
}

func TestResolveCostModelForPane_Pi(t *testing.T) {
	m := &Model{}
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentPi}); got != "" {
		t.Fatalf("unconfigured pi cost model = %q, want empty", got)
	}
	cfg := config.Default()
	cfg.Models.DefaultPi = "claude-sonnet-4-6"
	m.cfg = cfg
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentPi}); got != "claude-sonnet-4-6" {
		t.Fatalf("configured pi cost model = %q, want claude-sonnet-4-6", got)
	}
	if got := m.resolveCostModelForPane(tmux.Pane{Type: tmux.AgentPi, Variant: "opus"}); got != "opus" {
		t.Fatalf("pi variant cost model = %q, want opus", got)
	}
}

func TestDashboardBackpressureBadgeAndOpencodeCount(t *testing.T) {
	th := theme.Current()
	ic := icons.Current()

	t.Run("zero panes and normal panes omit backpressure badge and diagnostics line", func(t *testing.T) {
		emptyModel := Model{theme: th, icons: ic, width: 120, height: 32}
		if got := emptyModel.renderBackpressureBadge(); got != "" {
			t.Fatalf("empty session renderBackpressureBadge() = %q, want empty", got)
		}

		normalModel := Model{
			theme:   th,
			icons:   ic,
			session: "healthy-proj",
			width:   120,
			height:  32,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "working", ContextPercent: 35},
				"%2": {State: "idle", ContextPercent: 20},
			},
		}
		normalModel.updateStats()

		if got := normalModel.renderBackpressureBadge(); got != "" {
			t.Fatalf("normal session renderBackpressureBadge() = %q, want empty", got)
		}
		statsPlain := status.StripANSI(normalModel.renderStatsBar())
		if strings.Contains(statsPlain, "BP:") {
			t.Fatalf("normal stats bar should not contain BP badge, got %q", statsPlain)
		}
		diagPlain := status.StripANSI(normalModel.renderDiagnosticsBar(120))
		if strings.Contains(diagPlain, "backpressure") {
			t.Fatalf("normal diagnostics bar should not include backpressure summary, got %q", diagPlain)
		}
	})

	t.Run("elevated backpressure renders badge and coalesce diagnostics summary", func(t *testing.T) {
		m := Model{
			theme:           th,
			icons:           ic,
			session:         "elevated-proj",
			width:           120,
			height:          32,
			showDiagnostics: true,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "stalled", ContextPercent: 85},
				"%2": {State: "working", ContextPercent: 40},
			},
		}
		m.updateStats()

		badgePlain := status.StripANSI(m.renderBackpressureBadge())
		if !strings.Contains(badgePlain, "⚡ BP: elevated") {
			t.Fatalf("elevated badge = %q, want %q", badgePlain, "⚡ BP: elevated")
		}
		statsPlain := status.StripANSI(m.renderStatsBar())
		if !strings.Contains(statsPlain, "BP: elevated") {
			t.Fatalf("stats bar missing elevated BP badge: %q", statsPlain)
		}
		diagPlain := status.StripANSI(m.renderDiagnosticsBar(120))
		for _, want := range []string{"backpressure:elevated", "decision=coalesce", "dropped_output", "queue_depth"} {
			if !strings.Contains(diagPlain, want) {
				t.Fatalf("diagnostics bar = %q, missing %q", diagPlain, want)
			}
		}
	})

	t.Run("critical backpressure renders warning badge and defer diagnostics summary", func(t *testing.T) {
		m := Model{
			theme:           th,
			icons:           ic,
			session:         "critical-proj",
			width:           120,
			height:          32,
			showDiagnostics: true,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "rate_limited", ContextPercent: 50},
				"%2": {State: "working", ContextPercent: 30},
			},
		}
		m.updateStats()

		badgePlain := status.StripANSI(m.renderBackpressureBadge())
		if !strings.Contains(badgePlain, "⚠ BP: critical") {
			t.Fatalf("critical badge = %q, want %q", badgePlain, "⚠ BP: critical")
		}
		diagPlain := status.StripANSI(m.renderDiagnosticsBar(120))
		for _, want := range []string{"backpressure:critical", "decision=defer", "slow_handler"} {
			if !strings.Contains(diagPlain, want) {
				t.Fatalf("diagnostics bar = %q, missing %q", diagPlain, want)
			}
		}
	})

	t.Run("overload backpressure renders overload badge and degrade diagnostics summary", func(t *testing.T) {
		m := Model{
			theme:           th,
			icons:           ic,
			session:         "overload-proj",
			width:           120,
			height:          32,
			showDiagnostics: true,
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, Type: tmux.AgentCodex},
				{ID: "%3", Index: 3, Type: tmux.AgentGemini},
			},
			paneStatus: map[string]PaneStatus{
				"%1": {State: "rate_limited", ContextPercent: 97},
				"%2": {State: "error", ContextPercent: 60},
				"%3": {State: "rate_limited", ContextPercent: 55},
			},
		}
		m.updateStats()

		badgePlain := status.StripANSI(m.renderBackpressureBadge())
		if !strings.Contains(badgePlain, "✗ BP: overload") {
			t.Fatalf("overload badge = %q, want %q", badgePlain, "✗ BP: overload")
		}
		diagPlain := status.StripANSI(m.renderDiagnosticsBar(120))
		for _, want := range []string{"backpressure:overload", "decision=degrade", "retry=5000ms"} {
			if !strings.Contains(diagPlain, want) {
				t.Fatalf("diagnostics bar = %q, missing %q", diagPlain, want)
			}
		}
	})

	t.Run("opencode panes tally opencodeCount and render OC in stats bar and footer status bar", func(t *testing.T) {
		m := New("oc-proj", "")
		m.width = 140
		m.height = 36
		m.panes = []tmux.Pane{
			{ID: "%1", Index: 1, Title: "oc-proj__oc_1", Type: tmux.AgentOpencode},
			{ID: "%2", Index: 2, Title: "oc-proj__oc_2", Type: tmux.AgentType("opencode")},
			{ID: "%3", Index: 3, Title: "oc-proj__cc_1", Type: tmux.AgentClaude},
		}

		m.updateStats()
		m.updateTickerData()

		if m.opencodeCount != 2 {
			t.Fatalf("opencodeCount = %d, want 2", m.opencodeCount)
		}
		if m.claudeCount != 1 {
			t.Fatalf("claudeCount = %d, want 1", m.claudeCount)
		}
		if m.userCount != 0 {
			t.Fatalf("userCount = %d, want 0 (opencode panes must not fall through to user)", m.userCount)
		}

		statsPlain := status.StripANSI(m.renderStatsBar())
		if !strings.Contains(statsPlain, "OC 2") {
			t.Fatalf("stats bar missing 'OC 2': %q", statsPlain)
		}

		footerPlain := status.StripANSI(m.renderFooterSection())
		if !strings.Contains(footerPlain, "OC:2") {
			t.Fatalf("footer status bar missing 'OC:2': %q", footerPlain)
		}
	})
}
