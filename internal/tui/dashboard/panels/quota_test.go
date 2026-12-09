package panels

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

func TestNewQuotaPanel(t *testing.T) {
	panel := NewQuotaPanel()
	if panel == nil {
		t.Fatal("NewQuotaPanel returned nil")
	}

	config := panel.Config()
	if config.ID != "quota" {
		t.Errorf("Expected ID 'quota', got %q", config.ID)
	}

	if config.Title != "Usage & Costs" {
		t.Errorf("Expected Title 'Usage & Costs', got %q", config.Title)
	}
}

func TestQuotaPanel_SetSize(t *testing.T) {
	panel := NewQuotaPanel()
	panel.SetSize(80, 24)

	if panel.Width() != 80 {
		t.Errorf("Expected Width 80, got %d", panel.Width())
	}

	if panel.Height() != 24 {
		t.Errorf("Expected Height 24, got %d", panel.Height())
	}
}

func TestQuotaPanel_FocusBlur(t *testing.T) {
	panel := NewQuotaPanel()

	if panel.IsFocused() {
		t.Error("Panel should not be focused initially")
	}

	panel.Focus()
	if !panel.IsFocused() {
		t.Error("Panel should be focused after Focus()")
	}

	panel.Blur()
	if panel.IsFocused() {
		t.Error("Panel should not be focused after Blur()")
	}
}

func TestQuotaPanel_SetData(t *testing.T) {
	panel := NewQuotaPanel()

	data := QuotaData{
		Status: &tools.CautStatus{
			Running:       true,
			ProviderCount: 2,
			TotalSpend:    50.00,
			QuotaPercent:  45.0,
		},
		Usages: []tools.CautUsage{
			{Provider: "claude", Cost: 30.00, TokensIn: 100000, TokensOut: 50000},
			{Provider: "openai", Cost: 20.00, TokensIn: 80000, TokensOut: 40000},
		},
		Available: true,
	}

	panel.SetData(data)

	if panel.data.Status == nil {
		t.Fatal("Expected Status to be set")
	}

	if panel.data.Status.QuotaPercent != 45.0 {
		t.Errorf("Expected QuotaPercent 45.0, got %f", panel.data.Status.QuotaPercent)
	}

	if len(panel.data.Usages) != 2 {
		t.Errorf("Expected 2 usages, got %d", len(panel.data.Usages))
	}
}

func TestQuotaPanel_HasError(t *testing.T) {
	panel := NewQuotaPanel()

	if panel.HasError() {
		t.Error("Panel should not have error initially")
	}

	panel.SetData(QuotaData{
		Error: &testError{msg: "test error"},
	})

	if !panel.HasError() {
		t.Error("Panel should have error after SetData with error")
	}
}

type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestQuotaPanel_Keybindings(t *testing.T) {
	panel := NewQuotaPanel()
	bindings := panel.Keybindings()

	if len(bindings) != 1 {
		t.Errorf("Expected 1 keybinding, got %d", len(bindings))
	}

	if bindings[0].Action != "refresh" {
		t.Errorf("Expected action 'refresh', got %q", bindings[0].Action)
	}
}

func TestQuotaPanel_View(t *testing.T) {
	panel := NewQuotaPanel()
	panel.SetSize(60, 20)

	// Test empty view
	view := panel.View()
	if view == "" {
		t.Error("View should not be empty")
	}

	// Test view with data
	panel.SetData(QuotaData{
		Status: &tools.CautStatus{
			Running:       true,
			ProviderCount: 1,
			TotalSpend:    25.00,
			QuotaPercent:  75.0,
		},
		Usages: []tools.CautUsage{
			{Provider: "claude", Cost: 25.00, TokensIn: 50000, TokensOut: 25000},
		},
		Available: true,
	})

	viewWithData := panel.View()
	if viewWithData == "" {
		t.Error("View with data should not be empty")
	}

	// View with data should be different from empty view
	if view == viewWithData {
		t.Error("View with data should differ from empty view")
	}
}

func TestQuotaPanel_ViewWarning(t *testing.T) {
	panel := NewQuotaPanel()
	panel.SetSize(60, 20)

	// Test warning state (80-95%)
	panel.SetData(QuotaData{
		Status: &tools.CautStatus{
			QuotaPercent: 85.0,
		},
		Available: true,
	})

	view := panel.View()
	// Should contain warning indicator (yellow styling would be applied)
	if view == "" {
		t.Error("View should not be empty for warning state")
	}
}

func TestQuotaPanel_ViewCritical(t *testing.T) {
	panel := NewQuotaPanel()
	panel.SetSize(60, 20)

	// Test critical state (>=95%)
	panel.SetData(QuotaData{
		Status: &tools.CautStatus{
			QuotaPercent: 97.0,
		},
		Available: true,
	})

	view := panel.View()
	// Should contain critical indicator (red styling would be applied)
	if view == "" {
		t.Error("View should not be empty for critical state")
	}
}

// bd-b4p46: each provider's line names its reading's window and lists its
// model-scoped windows most used first, so at the sidebar's narrow widths
// the spent one is the window kept, and gemini's two buckets for one model
// (caut's tests/fixtures/gemini/quota.json) are told apart by kind.
func TestQuotaPanel_ProviderLinesShowModelScopedWindowsMostUsedFirst(t *testing.T) {
	data := QuotaData{
		Status: &tools.CautStatus{
			QuotaPercent: 75,
			Providers: []tools.CautProvider{
				{Name: "claude", Enabled: true, HasQuota: true, QuotaUsed: 56},
				{Name: "gemini", Enabled: true, HasQuota: true, QuotaUsed: 75},
			},
		},
		Providers: []caut.ProviderDetail{
			{Provider: "claude", WindowLabel: "Weekly", ScopedWindows: []caut.WindowDetail{
				{Label: "Opus", Kind: "weekly_scoped", Severity: "critical", Active: true, UsedPercent: 100},
			}},
			{Provider: "gemini", WindowLabel: "Pro", ScopedWindows: []caut.WindowDetail{
				{Label: "gemini-2.5-flash", Kind: "REQUESTS", UsedPercent: 0},
				{Label: "gemini-2.5-flash-lite", Kind: "REQUESTS", UsedPercent: 100},
				{Label: "gemini-2.5-pro", Kind: "INPUT_TOKENS", UsedPercent: 75},
				{Label: "gemini-2.5-pro", Kind: "REQUESTS", UsedPercent: 25},
			}},
		},
		Available: true,
	}
	lineWith := func(view, prefix string) string {
		for _, line := range strings.Split(view, "\n") {
			if strings.Contains(line, prefix) {
				return line
			}
		}
		return ""
	}

	panel := NewQuotaPanel()
	panel.SetSize(160, 12)
	panel.SetData(data)
	wide := ansi.Strip(panel.View())
	if claude := lineWith(wide, "claude"); !strings.Contains(claude, "claude  Weekly 56%  Opus 100%") {
		t.Fatalf("claude line = %q, want its Weekly reading and the spent Opus window", claude)
	}
	gemini := lineWith(wide, "gemini  Pro 75%")
	want := "gemini  Pro 75%  gemini-2.5-flash-lite 100%  gemini-2.5-pro input_tokens 75%  gemini-2.5-pro requests 25%  gemini-2.5-flash 0%"
	if !strings.Contains(gemini, want) {
		t.Fatalf("gemini line = %q, want every bucket, most used first:\n%q", gemini, want)
	}

	panel.SetSize(50, 12)
	narrow := ansi.Strip(panel.View())
	for _, line := range strings.Split(narrow, "\n") {
		if lipgloss.Width(line) > 50 {
			t.Fatalf("line %q is wider than the 50-cell panel", line)
		}
	}
	if gemini := lineWith(narrow, "gemini  Pro 75%"); !strings.Contains(gemini, "gemini-2.5-flash-lite 100%") {
		t.Fatalf("narrow gemini line = %q, want the spent Flash-Lite bucket kept over the others", gemini)
	}
	if claude := lineWith(narrow, "claude"); !strings.Contains(claude, "Weekly 56%  Opus 100%") {
		t.Fatalf("narrow claude line = %q, want the Weekly reading and Opus", claude)
	}
}

// s4QuotaData is four providers as the poller reports them: claude at 56%
// weekly with its Opus allowance spent, codex at 98% of its weekly cap,
// cursor at 10%, and gemini's Pro reading at 75% with its Flash-Lite bucket
// spent. caut's details come alphabetically (UsageCache.GetProviderDetails).
func s4QuotaData() QuotaData {
	return QuotaData{
		Status: &tools.CautStatus{
			QuotaPercent: 98,
			Providers: []tools.CautProvider{
				{Name: "claude", Enabled: true, HasQuota: true, QuotaUsed: 56},
				{Name: "codex", Enabled: true, HasQuota: true, QuotaUsed: 98},
				{Name: "cursor", Enabled: true, HasQuota: true, QuotaUsed: 10},
				{Name: "gemini", Enabled: true, HasQuota: true, QuotaUsed: 75},
			},
		},
		Providers: []caut.ProviderDetail{
			{Provider: "claude", WindowLabel: "Weekly", ScopedWindows: []caut.WindowDetail{{Label: "Opus", Kind: "weekly_scoped", UsedPercent: 100}}},
			{Provider: "codex", WindowLabel: "Weekly"},
			{Provider: "cursor", WindowLabel: "Total"},
			{Provider: "gemini", WindowLabel: "Pro", ScopedWindows: []caut.WindowDetail{{Label: "gemini-2.5-flash-lite", Kind: "REQUESTS", UsedPercent: 100}}},
		},
		Available: true,
	}
}

// S4-R1: the panel kept h-10 rows for providers, against a body of h-4 rows,
// so in the dashboard sidebar (6 to 12 rows) it showed one provider and "+3
// more" beside two blank rows, and at 10 rows or fewer no provider at all;
// and it listed providers alphabetically, so codex at 98% of its weekly cap
// or gemini's spent bucket was the one hidden. The provider lines now take
// every row the overall reading leaves, closest to a limit first, and the
// bar, spacing and footer only rows the lines leave free.
func TestQuotaPanel_ShortPanelShowsTheProvidersClosestToALimit(t *testing.T) {
	// Most-used window first (gemini's and claude's spent buckets), ties by
	// the account reading (gemini 75% over claude 56%).
	order := []string{"gemini", "claude", "codex", "cursor"}
	for _, tc := range []struct {
		height  int
		visible int // provider lines shown
		more    int // "+N more" count, 0 for none
	}{
		{height: 6, visible: 1},
		{height: 8, visible: 2, more: 2},
		{height: 10, visible: 4},
		{height: 12, visible: 4},
		{height: 20, visible: 4},
	} {
		t.Run(fmt.Sprintf("h=%d", tc.height), func(t *testing.T) {
			panel := NewQuotaPanel()
			panel.SetSize(40, tc.height)
			panel.SetData(s4QuotaData())
			view := ansi.Strip(panel.View())
			rows := strings.Split(view, "\n")
			if len(rows) != tc.height {
				t.Fatalf("view has %d rows, want %d:\n%s", len(rows), tc.height, view)
			}
			var shown []string
			blank, moreLine := 0, ""
			for _, row := range rows[1 : len(rows)-1] {
				if lipgloss.Width(row) > 40 {
					t.Fatalf("row %q is wider than the 40-cell panel", row)
				}
				inner := strings.TrimSpace(strings.Trim(row, "│"))
				switch {
				case inner == "":
					blank++
				case strings.HasPrefix(inner, "+"):
					moreLine = inner
				default:
					for _, name := range order {
						if strings.HasPrefix(inner, name+" ") {
							shown = append(shown, name)
						}
					}
				}
			}
			if got, want := strings.Join(shown, ","), strings.Join(order[:tc.visible], ","); got != want {
				t.Fatalf("provider lines %q, want %q:\n%s", got, want, view)
			}
			if !strings.Contains(view, "98.0% used") {
				t.Fatalf("overall reading missing:\n%s", view)
			}
			if tc.more > 0 {
				if want := fmt.Sprintf("+%d more", tc.more); moreLine != want {
					t.Fatalf("count line %q, want %q:\n%s", moreLine, want, view)
				}
			} else if moreLine != "" {
				t.Fatalf("count line %q with every provider shown:\n%s", moreLine, view)
			}
			if tc.visible < len(order) && blank > 0 {
				t.Fatalf("%d blank rows while providers are cut:\n%s", blank, view)
			}
			if tc.visible == len(order) && !strings.Contains(view, "codex  Weekly 98%") {
				t.Fatalf("codex line lost its weekly reading:\n%s", view)
			}
		})
	}
}

// S4-N1: at the Mega-tier sidebar width (40 columns, 34 for a line),
// "gemini  Pro 75%  gemini-2.5-flash-lite 100%" did not fit, and the spent
// bucket, the window the comment says is always kept, became "+1 more". Its
// label is shortened from the left instead, keeping the part that tells it
// from its sibling models.
func TestQuotaPanel_SpentWindowKeptAtSidebarWidth(t *testing.T) {
	panel := NewQuotaPanel()
	panel.SetSize(40, 20)
	panel.SetData(s4QuotaData())
	view := ansi.Strip(panel.View())
	var gemini string
	for _, row := range strings.Split(view, "\n") {
		if lipgloss.Width(row) > 40 {
			t.Fatalf("row %q is wider than the 40-cell panel", row)
		}
		if strings.Contains(row, "gemini") {
			gemini = row
		}
	}
	if !strings.Contains(gemini, "gemini  Pro 75%  …-flash-lite 100%") || strings.Contains(gemini, "more") {
		t.Fatalf("gemini line = %q, want the Pro reading and the spent Flash-Lite bucket with a shortened label", gemini)
	}
}

func TestQuotaPanel_Init(t *testing.T) {
	panel := NewQuotaPanel()
	cmd := panel.Init()

	// Init should return nil (no initial command)
	if cmd != nil {
		t.Error("Init should return nil")
	}
}

func TestQuotaPanel_Update(t *testing.T) {
	panel := NewQuotaPanel()
	model, cmd := panel.Update(nil)

	if model != panel {
		t.Error("Update should return same panel")
	}

	if cmd != nil {
		t.Error("Update should return nil command")
	}
}
