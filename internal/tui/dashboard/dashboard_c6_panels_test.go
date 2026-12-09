package dashboard

// Tests for the C6-wire dashboard panels: quota, ratelimit, accounts.
// [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
//
// Convention: model View()/renderSidebar() output assertions with fixture
// data (see panels/metrics_test.go / TestDashboardWorkflowToggle...). Each
// test logs the panel's data-fetch result and rendered dimensions so a blank
// panel is diagnosable from the CI log.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
)

func keyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func TestDashboardQuotaToggleShowsPanelWithFixtureData(t *testing.T) {
	oldFetch := dashboardFetchQuotaData
	defer func() { dashboardFetchQuotaData = oldFetch }()

	fixture := panels.QuotaData{
		Status: &tools.CautStatus{
			Running:      true,
			Tracking:     true,
			QuotaPercent: 82.5,
			TotalSpend:   12.34,
		},
		Usages: []tools.CautUsage{
			{Provider: "claude", RequestCount: 42, TokensIn: 9000, TokensOut: 6000, Cost: 4.2, Period: "day"},
		},
		Available: true,
	}
	dashboardFetchQuotaData = func() panels.QuotaData { return fixture }

	m := newTestModel(140)

	updated, cmd := m.Update(keyRune('$'))
	next := updated.(Model)
	if !next.showQuotaPanel {
		t.Fatal("expected '$' to show the quota panel")
	}
	if cmd == nil {
		t.Fatal("expected quota fetch command on toggle")
	}

	msg := cmd()
	quotaMsg, ok := msg.(QuotaStatusMsg)
	if !ok {
		t.Fatalf("fetch returned %T, want QuotaStatusMsg", msg)
	}
	t.Logf("quota data-fetch result: available=%v err=%v status=%+v usages=%d",
		quotaMsg.Data.Available, quotaMsg.Data.Error, quotaMsg.Data.Status, len(quotaMsg.Data.Usages))

	updated, _ = next.Update(quotaMsg)
	next = updated.(Model)

	rendered := status.StripANSI(next.renderSidebar(90, 30))
	t.Logf("quota panel rendered dimensions: %dx%d (sidebar 90x30)",
		lipgloss.Width(rendered), lipgloss.Height(rendered))

	for _, want := range []string{"Usage & Costs", "82.5% used", "$12.34 today", "claude", "15k tok", "$4.20"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("quota panel missing %q in sidebar:\n%s", want, rendered)
		}
	}

	// Toggling again hides the panel.
	updated, _ = next.Update(keyRune('$'))
	next = updated.(Model)
	if next.showQuotaPanel {
		t.Fatal("expected second '$' to hide the quota panel")
	}
	if got := status.StripANSI(next.renderSidebar(90, 30)); strings.Contains(got, "Usage & Costs") {
		t.Fatalf("quota panel still rendered after toggle off:\n%s", got)
	}
}

// bd-b4p46: the quota panel showed one overall percentage, so a spent model
// allowance (claude's Opus, a gemini model's bucket), which no longer counts
// as the account's limit, appeared nowhere in the dashboard. The panel now
// lists each provider's reading with caut's name for its window, then its
// model-scoped windows by model. Driven through the real fetch (caut's
// poller) with caut's payloads: claude's exhausted_fable_json shape with the
// spent allowance on Opus, and tests/fixtures/gemini/quota.json.
func TestDashboardQuotaPanelShowsModelScopedWindows(t *testing.T) {
	binDir := t.TempDir()
	script := `#!/bin/sh
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":0.0,"windowMinutes":300,"resetsAt":"2030-01-01T05:00:00Z"},"secondary":{"usedPercent":56.0,"windowMinutes":10080,"resetsAt":"2030-01-04T00:00:00Z"},"tertiary":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"},"scoped":[{"label":"Opus","kind":"weekly_scoped","severity":"critical","isActive":true,"window":{"usedPercent":100.0,"windowMinutes":10080,"resetsAt":"2030-01-04T19:59:59Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  gemini) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"secondary":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash","kind":"REQUESTS","isActive":false,"window":{"usedPercent":0.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}},{"label":"gemini-2.5-pro","kind":"REQUESTS","isActive":false,"window":{"usedPercent":25.0,"resetsAt":"2030-01-02T03:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"]}\n' "$provider" ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)

	m := newTestModel(140)
	updated, cmd := m.Update(keyRune('$'))
	next := updated.(Model)
	if !next.showQuotaPanel || cmd == nil {
		t.Fatal("expected '$' to show the quota panel and fetch its data")
	}
	quotaMsg, ok := cmd().(QuotaStatusMsg)
	if !ok {
		t.Fatal("quota fetch did not return a QuotaStatusMsg")
	}
	updated, _ = next.Update(quotaMsg)
	next = updated.(Model)

	rendered := status.StripANSI(next.renderSidebar(90, 60))
	lines := strings.Split(rendered, "\n")
	hasLine := func(parts ...string) bool {
		for _, line := range lines {
			matched := true
			for _, part := range parts {
				if !strings.Contains(line, part) {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
		return false
	}
	// One line per provider (the sidebar gives this panel 12 rows): the
	// reading with its window's name, then the model windows, most used
	// first, so a spent one is never the one cut off.
	for _, want := range [][]string{
		{"claude", "Weekly 56%", "Opus 100%"},
		{"gemini", "Pro 75%", "gemini-2.5-flash-lite 100%"},
	} {
		if !hasLine(want...) {
			t.Errorf("quota panel has no line with %q:\n%s", want, rendered)
		}
	}
	if !hasLine("75.0% used") {
		t.Errorf("quota panel overall reading is not the account-wide 75%% (gemini Pro):\n%s", rendered)
	}
}

// S4-R1: the sidebar gives the quota panel at most 12 rows, and the panel kept
// 2 of them for provider lines, so with four providers it showed one and "+3
// more", the providers in alphabetical order: codex at 98% of its weekly cap
// was hidden behind an idle claude. Through the real fetch (caut's poller)
// and the real sidebar, every provider now has its line, closest to a limit
// first.
func TestDashboardSidebarQuotaPanelShowsEveryProviderClosestToALimitFirst(t *testing.T) {
	binDir := t.TempDir()
	script := `#!/bin/sh
provider=
while [ $# -gt 0 ]; do
  case "$1" in --provider) provider=$2; shift 2 ;; *) shift ;; esac
done
case "$provider" in
  claude) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"claude","source":"oauth","usage":{"primary":{"usedPercent":4.0,"windowMinutes":300},"secondary":{"usedPercent":36.0,"windowMinutes":10080},"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  codex) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-12-08T08:19:40Z","command":"usage","data":[{"provider":"codex","source":"oauth","usage":{"ordinaryUsageAllowed":true,"secondary":{"usedPercent":98.0,"windowMinutes":10080,"resetsAt":"2026-12-14T20:55:36Z"},"updatedAt":"2026-12-08T08:19:40Z"}}],"errors":[]}' ;;
  cursor) echo '{"schemaVersion":"caut.v1","generatedAt":"2026-11-15T00:00:00Z","command":"usage","data":[{"provider":"cursor","source":"web","usage":{"primary":{"usedPercent":44.0,"windowMinutes":43200},"updatedAt":"2026-11-15T00:00:00Z"}}],"errors":[]}' ;;
  gemini) echo '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[{"provider":"gemini","source":"oauth","usage":{"primary":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"},"tertiary":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"},"scoped":[{"label":"gemini-2.5-flash-lite","kind":"REQUESTS","isActive":false,"window":{"usedPercent":100.0,"resetsAt":"2030-01-02T03:04:05Z"}},{"label":"gemini-2.5-pro","kind":"INPUT_TOKENS","isActive":false,"window":{"usedPercent":75.0,"resetsAt":"2030-01-02T04:04:05Z"}}],"updatedAt":"2030-01-01T00:00:00Z"}}],"errors":[]}' ;;
  *) printf '{"schemaVersion":"caut.v1","generatedAt":"2030-01-01T00:00:00Z","command":"usage","data":[],"errors":["%s: not configured"]}\n' "$provider" ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "caut"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cache := caut.GetGlobalPoller().GetCache()
	cache.Clear()
	t.Cleanup(cache.Clear)

	m := newTestModel(140)
	updated, cmd := m.Update(keyRune('$'))
	next := updated.(Model)
	if !next.showQuotaPanel || cmd == nil {
		t.Fatal("expected '$' to show the quota panel and fetch its data")
	}
	quotaMsg, ok := cmd().(QuotaStatusMsg)
	if !ok {
		t.Fatal("quota fetch did not return a QuotaStatusMsg")
	}
	updated, _ = next.Update(quotaMsg)
	next = updated.(Model)

	rendered := status.StripANSI(next.renderSidebar(90, 60))
	var order []string
	for _, line := range strings.Split(rendered, "\n") {
		for _, want := range []struct{ provider, reading string }{
			{"gemini", "Pro 75%  gemini-2.5-flash-lite 100%"},
			{"codex", "Weekly 98%"},
			{"cursor", "Total 44%"},
			{"claude", "Weekly 36%"},
		} {
			if strings.Contains(line, want.provider+"  "+want.reading) {
				order = append(order, want.provider)
			}
		}
		if strings.Contains(line, " more") {
			t.Errorf("quota panel cut a provider: %q\n%s", line, rendered)
		}
	}
	if got, want := strings.Join(order, ","), "gemini,codex,cursor,claude"; got != want {
		t.Fatalf("quota panel provider lines = %q, want %q (each provider, closest to a limit first):\n%s", got, want, rendered)
	}
	// The gemini-2.5-pro bucket is the Pro reading itself (S4-N2).
	if strings.Contains(rendered, "gemini-2.5-pro") {
		t.Errorf("quota panel lists gemini's Pro bucket beside the Pro reading it is:\n%s", rendered)
	}
}

func TestDashboardRateLimitToggleShowsPanelWithFixtureData(t *testing.T) {
	oldFetch := dashboardFetchOAuthHealth
	defer func() { dashboardFetchOAuthHealth = oldFetch }()

	fixture := []robot.AgentOAuthHealth{
		{
			Pane: 1, AgentType: "claude", Provider: "claude",
			OAuthStatus: robot.OAuthValid, RateLimitStatus: robot.RateLimitOK,
			LastActivitySec: 30,
		},
		{
			Pane: 2, AgentType: "codex", Provider: "openai",
			OAuthStatus: robot.OAuthExpired, RateLimitStatus: robot.RateLimitLimited,
			RateLimitCount: 4, CooldownRemaining: 42, LastActivitySec: 120,
		},
	}
	var gotSession string
	dashboardFetchOAuthHealth = func(session string) ([]robot.AgentOAuthHealth, error) {
		gotSession = session
		return fixture, nil
	}

	m := newTestModel(140)

	updated, cmd := m.Update(keyRune('o'))
	next := updated.(Model)
	if !next.showRateLimitPanel {
		t.Fatal("expected 'o' to show the ratelimit panel")
	}
	if cmd == nil {
		t.Fatal("expected oauth health fetch command on toggle")
	}

	msg := cmd()
	healthMsg, ok := msg.(OAuthHealthMsg)
	if !ok {
		t.Fatalf("fetch returned %T, want OAuthHealthMsg", msg)
	}
	if gotSession != next.session {
		t.Fatalf("fetch used session %q, want %q", gotSession, next.session)
	}
	t.Logf("ratelimit data-fetch result: agents=%d err=%v", len(healthMsg.Agents), healthMsg.Err)

	updated, _ = next.Update(healthMsg)
	next = updated.(Model)

	rendered := status.StripANSI(next.renderSidebar(90, 30))
	t.Logf("ratelimit panel rendered dimensions: %dx%d (sidebar 90x30)",
		lipgloss.Width(rendered), lipgloss.Height(rendered))

	for _, want := range []string{"OAuth/Rate Status", "cc-1", "cod-2", "Last=2m", "(42s)", "(4 limits)"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("ratelimit panel missing %q in sidebar:\n%s", want, rendered)
		}
	}

	updated, _ = next.Update(keyRune('o'))
	next = updated.(Model)
	if next.showRateLimitPanel {
		t.Fatal("expected second 'o' to hide the ratelimit panel")
	}
}

func TestDashboardAccountsToggleShowsPanelWithFixtureData(t *testing.T) {
	oldFetch := dashboardFetchAccountsStatus
	defer func() { dashboardFetchAccountsStatus = oldFetch }()

	fixture := &tools.CAAMStatus{
		Available:     true,
		AccountsCount: 3,
		Providers:     []string{"claude", "openai"},
		Accounts: []tools.CAAMAccount{
			{ID: "acc-1", Provider: "claude", Email: "ops@example.com", Active: true},
			{ID: "acc-2", Provider: "claude", RateLimited: true},
			{ID: "acc-3", Provider: "openai", Name: "backup", Active: true},
		},
	}
	dashboardFetchAccountsStatus = func(ctx context.Context) (*tools.CAAMStatus, error) {
		return fixture, nil
	}

	m := newTestModel(140)

	updated, cmd := m.Update(keyRune('a'))
	next := updated.(Model)
	if !next.showAccountsPanel {
		t.Fatal("expected 'a' to show the accounts panel")
	}
	if cmd == nil {
		t.Fatal("expected accounts fetch command on toggle")
	}

	msg := cmd()
	accountsMsg, ok := msg.(AccountsStatusMsg)
	if !ok {
		t.Fatalf("fetch returned %T, want AccountsStatusMsg", msg)
	}
	t.Logf("accounts data-fetch result: available=%v err=%v accounts=%d",
		accountsMsg.Data.Available, accountsMsg.Data.Error, len(fixture.Accounts))

	updated, _ = next.Update(accountsMsg)
	next = updated.(Model)

	rendered := status.StripANSI(next.renderSidebar(90, 30))
	t.Logf("accounts panel rendered dimensions: %dx%d (sidebar 90x30)",
		lipgloss.Width(rendered), lipgloss.Height(rendered))

	for _, want := range []string{"Accounts", "3 accounts (2 providers)", "ops@example.com", "[1 cooldown]"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("accounts panel missing %q in sidebar:\n%s", want, rendered)
		}
	}

	updated, _ = next.Update(keyRune('a'))
	next = updated.(Model)
	if next.showAccountsPanel {
		t.Fatal("expected second 'a' to hide the accounts panel")
	}
}

func TestDashboardAccountsToggleYieldsToHistoryPanel(t *testing.T) {
	m := newTestModel(140)
	m.focusedPanel = PanelHistory

	updated, _ := m.Update(keyRune('a'))
	next := updated.(Model)
	if next.showAccountsPanel {
		t.Fatal("expected 'a' to be owned by the focused history panel, not the accounts toggle")
	}
}

func TestDashboardC6PanelsJoinSidebarNavigation(t *testing.T) {
	m := newTestModel(140)

	// Hidden panels must not appear in the sidebar focus cycle.
	for _, ref := range m.sidebarInteractivePanels() {
		switch ref.id {
		case m.quotaPanel.Config().ID, m.rateLimitPanel.Config().ID, m.accountsPanel.Config().ID:
			t.Fatalf("panel %q registered for navigation while hidden", ref.id)
		}
	}

	m.showQuotaPanel = true
	m.showRateLimitPanel = true
	m.showAccountsPanel = true
	m.focusedPanel = PanelSidebar

	refs := m.sidebarInteractivePanels()
	visited := map[string]bool{}
	next := m
	for range refs {
		updated, _ := next.Update(keyRune('J'))
		next = updated.(Model)
		visited[next.sidebarActivePanelID()] = true
	}
	for _, id := range []string{
		m.quotaPanel.Config().ID,
		m.rateLimitPanel.Config().ID,
		m.accountsPanel.Config().ID,
	} {
		if !visited[id] {
			t.Errorf("sidebar 'J' navigation never reached panel %q (visited %v)", id, visited)
		}
	}
}

func TestDashboardHelpListsC6PanelToggles(t *testing.T) {
	if got := dashKeys.QuotaToggle.Keys(); len(got) != 1 || got[0] != "$" {
		t.Fatalf("QuotaToggle bound to %v, want [$]", got)
	}
	if got := dashKeys.RateLimitToggle.Keys(); len(got) != 1 || got[0] != "o" {
		t.Fatalf("RateLimitToggle bound to %v, want [o]", got)
	}
	if got := dashKeys.AccountsToggle.Keys(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("AccountsToggle bound to %v, want [a]", got)
	}

	// Help-text consistency: every toggle must be listed in the full help
	// overlay with its bound key.
	wantHelp := map[string]string{
		"$": dashKeys.QuotaToggle.Help().Desc,
		"o": dashKeys.RateLimitToggle.Help().Desc,
		"a": dashKeys.AccountsToggle.Help().Desc,
	}
	listed := map[string]string{}
	for _, row := range dashKeys.FullHelp() {
		for _, binding := range row {
			listed[binding.Help().Key] = binding.Help().Desc
		}
	}
	for k, desc := range wantHelp {
		if listed[k] != desc {
			t.Errorf("full help missing toggle %q (%q); got %q", k, desc, listed[k])
		}
	}
}
