package panels

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/internal/tui/components"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
	"github.com/Dicklesworthstone/ntm/internal/tui/styles"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// QuotaData holds the data for the quota panel
type QuotaData struct {
	Status *tools.CautStatus
	Usages []tools.CautUsage
	// Providers are caut's per-provider window details: the window each
	// provider's quota reading comes from and its model-scoped windows.
	Providers []caut.ProviderDetail
	Available bool
	Error     error
}

// QuotaPanel displays caut usage/quota information
type QuotaPanel struct {
	PanelBase
	data  QuotaData
	theme theme.Theme
}

// quotaConfig returns the configuration for the quota panel
func quotaConfig() PanelConfig {
	return PanelConfig{
		ID:              "quota",
		Title:           "Usage & Costs",
		Priority:        PriorityNormal,
		RefreshInterval: 30 * time.Second,
		MinWidth:        30,
		MinHeight:       6,
		Collapsible:     true,
	}
}

// NewQuotaPanel creates a new quota panel
func NewQuotaPanel() *QuotaPanel {
	return &QuotaPanel{
		PanelBase: NewPanelBase(quotaConfig()),
		theme:     theme.Current(),
	}
}

// Init implements tea.Model
func (q *QuotaPanel) Init() tea.Cmd {
	return nil
}

// Update implements tea.Model
func (q *QuotaPanel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	return q, nil
}

// SetData updates the panel data directly
func (q *QuotaPanel) SetData(data QuotaData) {
	q.data = data
	if data.Error == nil {
		q.SetLastUpdate(time.Now())
	}
}

// HasError returns true if there's an active error
func (q *QuotaPanel) HasError() bool {
	return q.data.Error != nil
}

// Keybindings returns quota panel specific shortcuts
func (q *QuotaPanel) Keybindings() []Keybinding {
	return []Keybinding{
		{
			Key:         key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
			Description: "Refresh quota data",
			Action:      "refresh",
		},
	}
}

// View renders the panel
func (q *QuotaPanel) View() string {
	t := q.theme
	w, h := q.Width(), q.Height()

	// Create border style based on focus
	borderColor := t.Surface1
	bgColor := t.Base
	if q.IsFocused() {
		borderColor = t.Primary
		bgColor = t.Surface0
	}

	boxStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(borderColor).
		Background(bgColor).
		Width(w-2).
		Height(h-2).
		Padding(0, 1)

	var content strings.Builder

	// Build header with stale/error badge if needed
	title := q.Config().Title
	if q.data.Error != nil {
		errorBadge := lipgloss.NewStyle().
			Background(t.Red).
			Foreground(t.Base).
			Bold(true).
			Padding(0, 1).
			Render("!")
		title = title + " " + errorBadge
	} else if staleBadge := components.RenderStaleBadge(q.LastUpdate(), q.Config().RefreshInterval); staleBadge != "" {
		title = title + " " + staleBadge
	}

	// Header
	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(t.Lavender).
		Border(lipgloss.NormalBorder(), false, false, true, false).
		BorderForeground(t.Surface1).
		Width(w - 4).
		Align(lipgloss.Center)

	content.WriteString(headerStyle.Render(title) + "\n")

	// Show error message if present
	if q.data.Error != nil {
		content.WriteString(components.ErrorState(q.data.Error.Error(), "Press r to retry", w-4) + "\n")
		return boxStyle.Render(FitToHeight(content.String(), h-4))
	}

	// Empty state: no data available
	if !q.data.Available && q.data.Status == nil && len(q.data.Usages) == 0 {
		content.WriteString("\n" + components.RenderEmptyState(components.EmptyStateOptions{
			Icon:        components.IconWaiting,
			Title:       "No usage data",
			Description: "caut not available",
			Width:       w - 4,
			Centered:    true,
		}))
		return boxStyle.Render(FitToHeight(content.String(), h-4))
	}

	// The body is the rows inside the border below the header. The overall
	// reading and the provider lines come first; the bar, spend, spacing and
	// freshness footer only take rows the lines leave free, so a short
	// sidebar panel (the dashboard gives it 6 to 12 rows) still shows the
	// providers closest to a limit.
	bodyRows := h - 2 - strings.Count(content.String(), "\n")
	sem := t.Semantic()

	var statusLine, bar, spend string
	if q.data.Status != nil {
		quotaPct := q.data.Status.QuotaPercent / 100.0
		if quotaPct > 1.0 {
			quotaPct = 1.0
		}

		statusKind := quotaStatusKind(q.data.Status.QuotaPercent)
		statusIcon := map[string]string{"success": "●", "warning": "⚠", "error": "!"}[statusKind]
		statusColor := sem.StatusColor(statusKind)

		statusBadge := lipgloss.NewStyle().Foreground(statusColor).Render(statusIcon)
		quotaLabel := fmt.Sprintf("%.1f%% used", q.data.Status.QuotaPercent)
		statusLine = statusBadge + " " + lipgloss.NewStyle().Foreground(t.Text).Render(quotaLabel)
		bar = styles.ProgressBar(quotaPct, w-6, "█", "░", string(statusColor))
		if q.data.Status.TotalSpend > 0 {
			spendStr := fmt.Sprintf("$%.2f today", q.data.Status.TotalSpend)
			spend = lipgloss.NewStyle().Foreground(t.Subtext).Align(lipgloss.Right).Width(w - 6).Render(spendStr)
		}
	}

	// Each provider's reading and its model-scoped windows, named as caut
	// names them, the provider closest to a limit first. A spent model window
	// (claude's Opus allowance, one gemini model's bucket) does not raise the
	// reading above, but it stops an agent pinned to that model.
	lines := q.providerWindowLines(w - 6)
	lines = append(lines, q.usageLines(w-6)...)

	footer := components.RenderFreshnessFooter(components.FreshnessOptions{
		LastUpdate:      q.LastUpdate(),
		RefreshInterval: q.Config().RefreshInterval,
		Width:           w - 4,
	})

	used := len(lines)
	if statusLine != "" {
		used++
	}
	// fits reports whether one more row fits beside every line, and takes it.
	fits := func(present bool) bool {
		if !present || used+1 > bodyRows {
			return false
		}
		used++
		return true
	}
	showSpend := fits(spend != "")
	showBar := fits(bar != "")
	showGap := fits(statusLine != "" && len(lines) > 0)
	showTop := fits(true)
	showFooter := fits(footer != "")

	listRows := bodyRows
	if statusLine != "" {
		listRows--
	}
	if len(lines) > listRows {
		switch {
		case listRows <= 0:
			lines = nil
		case listRows == 1:
			// One row: the line closest to a limit, not a count of lines.
			lines = lines[:1]
		default:
			hidden := len(lines) - (listRows - 1)
			lines = append(lines[:listRows-1:listRows-1],
				lipgloss.NewStyle().Foreground(t.Overlay).Render(fmt.Sprintf("+%d more", hidden)))
		}
	}

	if showTop {
		content.WriteString("\n")
	}
	if statusLine != "" {
		content.WriteString(statusLine + "\n")
	}
	if showBar {
		content.WriteString(bar + "\n")
	}
	if showSpend {
		content.WriteString(spend + "\n")
	}
	if showGap {
		content.WriteString("\n")
	}
	for _, line := range lines {
		content.WriteString(line + "\n")
	}
	if showFooter {
		content.WriteString(footer + "\n")
	}

	return boxStyle.Render(FitToHeight(content.String(), h-2))
}

// usageLines renders one line per caut usage record (q.data.Usages), width
// cells wide: the provider, then its tokens and cost.
func (q *QuotaPanel) usageLines(width int) []string {
	t := q.theme
	sem := t.Semantic()
	var lines []string
	for _, usage := range q.data.Usages {
		providerColor := sem.AgentColor(semanticProviderAgentKey(usage.Provider))
		if providerColor == sem.AgentUnknown {
			providerColor = t.Green
		}
		name := lipgloss.NewStyle().Foreground(providerColor).Bold(true).Render(usage.Provider)

		costStr := fmt.Sprintf("$%.2f", usage.Cost)
		tokenStr := fmt.Sprintf("%dk tok", (usage.TokensIn+usage.TokensOut)/1000)
		info := lipgloss.NewStyle().Foreground(t.Overlay).Render(tokenStr + " " + costStr)

		gap := width - lipgloss.Width(name) - lipgloss.Width(info)
		if gap < 1 {
			gap = 1
		}
		lines = append(lines, name+strings.Repeat(" ", gap)+info)
	}
	return lines
}

// quotaStatusKind grades a used percentage as the panel colors it.
func quotaStatusKind(usedPercent float64) string {
	switch {
	case usedPercent >= 95:
		return "error"
	case usedPercent >= 80:
		return "warning"
	default:
		return "success"
	}
}

// providerWindowLines renders one line per provider, width cells wide: the
// provider, its reading with caut's name for the window it comes from
// ("Weekly 56%"), then its model-scoped windows, most used first ("Opus
// 100%"), as many as fit, then how many did not. The most-used window is
// always shown; when it does not fit, its label loses its start ("…-flash-lite
// 100%"), since a model id differs from its siblings at its end. A label caut
// repeats for one provider (gemini reports a model's REQUESTS and
// INPUT_TOKENS buckets) carries its kind.
//
// Providers come closest-to-a-limit first: by their most-used window, the
// reading or any model-scoped one, then by the reading, so a provider at 98%
// of its weekly cap or with a spent model bucket is never the one cut off.
func (q *QuotaPanel) providerWindowLines(width int) []string {
	t := q.theme
	sem := t.Semantic()
	used := map[string]float64{}
	if q.data.Status != nil {
		for _, p := range q.data.Status.Providers {
			if p.HasQuota {
				used[p.Name] = p.QuotaUsed
			}
		}
	}
	labelStyle := lipgloss.NewStyle().Foreground(t.Subtext)
	moreStyle := lipgloss.NewStyle().Foreground(t.Overlay)
	segment := func(label string, usedPercent float64) string {
		pct := lipgloss.NewStyle().Foreground(sem.StatusColor(quotaStatusKind(usedPercent))).Render(fmt.Sprintf("%.0f%%", usedPercent))
		return "  " + labelStyle.Render(label+" ") + pct
	}
	more := func(n int) string { return fmt.Sprintf("  +%d more", n) }
	// shortened is line with window's segment added, its label cut from the
	// left to fit room cells, or false when not even a few label cells fit.
	shortened := func(line, label string, usedPercent float64, room int) (string, bool) {
		labelRoom := room - lipgloss.Width(line) - lipgloss.Width(segment("", usedPercent))
		if labelRoom < 4 {
			return "", false
		}
		if over := lipgloss.Width(label) - labelRoom; over > 0 {
			label = ansi.TruncateLeft(label, over+1, "…")
		}
		return line + segment(label, usedPercent), true
	}

	type providerLine struct {
		worst, reading float64
		line           string
	}
	var rows []providerLine
	for _, detail := range q.data.Providers {
		reading, measured := used[detail.Provider]
		measured = measured && detail.WindowLabel != ""
		if !measured && len(detail.ScopedWindows) == 0 {
			continue
		}
		providerColor := sem.AgentColor(semanticProviderAgentKey(detail.Provider))
		if providerColor == sem.AgentUnknown {
			providerColor = t.Green
		}
		line := lipgloss.NewStyle().Foreground(providerColor).Bold(true).Render(detail.Provider)
		row := providerLine{worst: -1, reading: -1}
		if measured {
			line += segment(detail.WindowLabel, reading)
			row.worst, row.reading = reading, reading
		}

		repeats := map[string]int{}
		for _, scoped := range detail.ScopedWindows {
			repeats[scoped.Label]++
			row.worst = max(row.worst, scoped.UsedPercent)
		}
		scoped := append([]caut.WindowDetail(nil), detail.ScopedWindows...)
		sort.SliceStable(scoped, func(i, j int) bool { return scoped[i].UsedPercent > scoped[j].UsedPercent })
		for i, window := range scoped {
			label := window.Label
			if repeats[label] > 1 && window.Kind != "" {
				label += " " + strings.ToLower(window.Kind)
			}
			next := line + segment(label, window.UsedPercent)
			rest := len(scoped) - i - 1
			reserve := 0
			if rest > 0 {
				reserve = lipgloss.Width(more(rest))
			}
			if lipgloss.Width(next)+reserve <= width {
				line = next
				continue
			}
			if i == 0 {
				// The most-used window matters most: it is shown whole if
				// it fits at all, even if the count of the rest is then cut
				// short, and otherwise with a shortened label (with the
				// count when that fits too) rather than dropped.
				if lipgloss.Width(next) <= width {
					line = next
					break
				}
				if fitted, ok := shortened(line, label, window.UsedPercent, width-reserve); ok {
					line = fitted
					if rest > 0 {
						line += moreStyle.Render(more(rest))
					}
					break
				}
				if fitted, ok := shortened(line, label, window.UsedPercent, width); ok {
					line = fitted
					break
				}
			}
			line += moreStyle.Render(more(len(scoped) - i))
			break
		}
		row.line = layout.TruncateWidthDefault(line, max(1, width))
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].worst != rows[j].worst {
			return rows[i].worst > rows[j].worst
		}
		return rows[i].reading > rows[j].reading
	})
	lines := make([]string, len(rows))
	for i, row := range rows {
		lines[i] = row.line
	}
	return lines
}
