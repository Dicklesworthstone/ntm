package dashboard

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
)

// TestRecentOutputKeepsDashboardInsideTerminal guards the Recent Output width.
// The markdown renderer pads every line to its wrap width, and it used to wrap
// to the split layout's detail column at every tier. In the ultra and mega
// layouts that is wider than the detail column, so the detail panel grew and
// pushed the panels to its right past the edge of the terminal (at 280 columns
// the detail panel drew 161 columns for a 140-column slot).
func TestRecentOutputKeepsDashboardInsideTerminal(t *testing.T) {
	output := strings.Repeat("The rotation ledger records each handoff phase before acting on it. ", 12)
	widths := []int{150, layout.WideViewThreshold + 20, 280, layout.MegaWideViewThreshold + 20}
	// Render as a color terminal does. Without a TTY glamour falls back to plain
	// text, whose padded lines wrap harmlessly inside the panel; the styled lines a
	// real terminal gets are what widened it.
	t.Setenv("CLICOLOR_FORCE", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("NO_COLOR", "")
	for _, width := range widths {
		m := newBenchModel(width, 50, 7)
		m.initRenderer(m.detailContentWidth())
		p := m.panes[m.cursor]
		m.agentStatuses[p.ID] = status.AgentStatus{PaneID: p.ID, LastOutput: output}

		// The layout itself, not View(): View clamps every line to the terminal,
		// which is how the overflow showed up as a sidebar with no right border.
		var out string
		switch {
		case m.tier >= layout.TierMega:
			out = m.renderMegaLayout()
		case m.tier >= layout.TierUltra:
			out = m.renderUltraLayout()
		default:
			out = m.renderSplitView()
		}
		if !strings.Contains(out, "rotation ledger") {
			t.Fatalf("width=%d (%s): the Recent Output did not render; the test would prove nothing", width, tierLabel(m.tier))
		}
		for i, line := range strings.Split(out, "\n") {
			if w := lipgloss.Width(line); w > width {
				t.Fatalf("width=%d (%s): line %d is %d columns wide (overflows by %d):\n%q", width, tierLabel(m.tier), i, w, w-width, line)
			}
		}
	}
}

// TestUltraSidebarPanelsFitTerminalWidth populates the sidebar panels GH#327
// named (Attention, Activity & Locks, Network Activity, RCH Build Offload)
// with over-long content and asserts the ultra layout still never renders a
// line wider than the terminal.
func TestUltraSidebarPanelsFitTerminalWidth(t *testing.T) {
	long := strings.Repeat("Ack required from CoralCedar: Contact request needs a decision now. ", 5)
	ranoErr := errors.New("rano stats failed: exit status 1: error: Unexpected argument '--json' found; run with --help for the full usage of this subcommand")
	for _, width := range []int{layout.UltraWideViewThreshold, 280, layout.MegaWideViewThreshold - 1} {
		m := newBenchModel(width, 50, 12)
		m.attentionItems = []panels.AttentionItem{
			{Summary: long, Timestamp: time.Now(), SourcePane: 3, SourceAgent: "claude"},
			{Summary: strings.Repeat("x", 400), Timestamp: time.Now(), SourcePane: 4, SourceAgent: "codex"},
		}
		m.attentionFeedOK = true
		m.attentionPanel.SetData(m.attentionItems, true)
		m.agentMailLockInfo = []AgentMailLockInfo{{
			PathPattern: strings.Repeat("thrivalist-proxyapp/src/very/deep/path/", 6) + "file.go",
			AgentName:   "thrivalist-proxyapp__cc_1_claude-opus-4-8-no-thinking-extra-long",
			ExpiresIn:   "59m",
		}}
		m.ranoNetworkPanel.SetData(panels.RanoNetworkPanelData{Loaded: true, Enabled: true, Error: ranoErr})
		m.rchPanel.SetData(panels.RCHPanelData{Loaded: true, Enabled: true, Error: errors.New(long)})
		for key, st := range m.paneStatus {
			st.State = "error"
			m.paneStatus[key] = st
		}

		out := m.renderUltraLayout()
		if out == "" {
			t.Fatalf("width=%d rendered nothing", width)
		}
		maxWidth := 0
		for i, line := range strings.Split(out, "\n") {
			w := lipgloss.Width(line)
			if w > maxWidth {
				maxWidth = w
			}
			if w > width {
				t.Fatalf("width=%d: line %d is %d columns wide (overflows by %d):\n%q", width, i, w, w-width, line)
			}
		}
		t.Logf("terminal=%d widest line=%d", width, maxWidth)
	}
}
