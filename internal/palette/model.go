package palette

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/reflow/wordwrap"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/internal/tui/components"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
	"github.com/Dicklesworthstone/ntm/internal/tui/styles"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// AnimationTickMsg is used to trigger animation updates
type AnimationTickMsg time.Time

// Phase represents the current UI phase
type Phase int

const (
	PhaseCommand Phase = iota
	PhaseTarget
	PhaseEdit // edit prompt text before sending
	PhaseXFSearch
	PhaseXFResults
	PhaseSelectAgents // granular per-agent multi-select (#205)
)

// Target represents the send target
type Target int

const (
	TargetAll Target = iota
	TargetClaude
	TargetCodex
	TargetGemini
	TargetAntigravity
	TargetSelected // explicit per-pane selection (#205)
	// TargetOmp, TargetGrok, TargetOpencode, and TargetPi are appended (keys 7, 8, 9, 0) so
	// existing target values and the documented "6 = pick agents" binding stay stable.
	TargetOmp
	TargetGrok
	TargetOpencode
	TargetPi
	TargetCursor
	TargetWindsurf
	TargetAider
	TargetOllama
)

// RedactionPolicy carries the delivery and persistence policies derived from
// one loaded configuration. History additionally applies its global policy.
type RedactionPolicy struct {
	Delivery dispatch.FinalMessageRedactor
	History  *redaction.Config
}

// ReloadMsg is emitted when palette commands are reloaded from config changes.
type ReloadMsg struct {
	Commands  []config.PaletteCmd
	Redaction *RedactionPolicy
}

type paneCounts struct {
	totalAgents int
	claude      int
	codex       int
	gemini      int
	antigravity int
	omp         int
	pi          int
	grok        int
	opencode    int
	cursor      int
	windsurf    int
	aider       int
	ollama      int

	// Representative pane titles per target (best-effort, used for UI clarity).
	allSamples         []string
	claudeSamples      []string
	codexSamples       []string
	geminiSamples      []string
	antigravitySamples []string
	ompSamples         []string
	piSamples          []string
	grokSamples        []string
	opencodeSamples    []string
	cursorSamples      []string
	windsurfSamples    []string
	aiderSamples       []string
	ollamaSamples      []string
}

type paneCountsMsg struct {
	counts paneCounts
	err    error
}

type recentsMsg struct {
	keys []string
	err  error
}

type paletteStateSavedMsg struct {
	err error
}

// Model is the Bubble Tea model for the palette
type Model struct {
	ctx       context.Context
	redaction RedactionPolicy
	session   string
	commands  []config.PaletteCmd
	filtered  []config.PaletteCmd
	cursor    int
	selected  *config.PaletteCmd
	phase     Phase
	target    Target
	filter    textinput.Model
	width     int
	height    int
	sent      bool
	sentCount int
	quitting  bool
	err       error

	// Animation state
	animTick    int
	animate     bool
	showPreview bool
	showHelp    bool

	// Recents/favorites/pins
	recents          []string
	paletteState     config.PaletteState
	paletteStatePath string
	paletteStateErr  error

	// Cached target counts for target summary preview (best-effort).
	paneCounts      paneCounts
	paneCountsKnown bool
	paneCountsErr   error

	// visualOrder maps visual display position (0-indexed) to index in filtered slice.
	// This is needed because items are grouped by category, so visual order differs from slice order.
	visualOrder []int

	// Edit phase state
	editInput textarea.Model
	editDraft *string // nil until an edit is confirmed, including an empty edit
	// editNotice, when set, is shown in the edit phase (e.g. after refusing to
	// send an empty message). Cleared each time the editor is (re)entered.
	editNotice string

	// composeCmd backs the synthetic "Custom message" selection so m.selected can
	// point at a stable address when composing free text from scratch (#206).
	composeCmd config.PaletteCmd

	// XF search state
	xfQuery     textinput.Model
	xfResults   []tools.XFSearchResult
	xfCursor    int
	xfSearching bool
	xfErr       error

	// Theme and styles
	theme  theme.Theme
	styles theme.Styles
	icons  icons.IconSet

	// Computed gradient colors
	headerGradient []string
	listGradient   []string

	// Layout tier (narrow/split/wide/ultra)
	tier layout.Tier

	// Viewport for scrollable command list
	listViewport viewport.Model

	// listContentLines is the number of rendered lines in the command list.
	// Used to size the list box to its content instead of a fixed oversized
	// height that fills the whole popup (#204).
	listContentLines int

	// Granular per-agent selection state (#205). Populated when the user opens
	// the "Select agents" sub-dialog from the target phase.
	agentPanes   []tmux.Pane     // agent panes (excludes the user pane)
	agentCursor  int             // cursor position within agentPanes
	agentChecked map[string]bool // pane ID -> selected for send
}

// The palette keybindings live in keymap.go as per-phase keymaps
// (commandKeys, targetKeys, selectAgentsKeys, editKeys, xfSearchKeys,
// xfResultsKeys). Both the Update handlers and every help surface consume the
// same binding values, so help cannot advertise keys Update does not handle.

type Options struct {
	Context          context.Context
	Redaction        RedactionPolicy
	PaletteState     config.PaletteState
	PaletteStatePath string
}

// customMessageKey is the reserved key for the synthetic "Custom message"
// selection that lets the user compose a free-text prompt from scratch (#206)
// instead of only sending pre-baked commands. It is never stored in the command
// list; it is created on demand when the user presses the compose shortcut.
const customMessageKey = "custom-message"

// NewWithOptions creates a new palette model with optional persisted state wiring.
func NewWithOptions(session string, commands []config.PaletteCmd, opts Options) Model {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if opts.Redaction.Delivery == nil {
		opts.Redaction.Delivery = dispatch.AllowAllRedactor{}
	}
	ti := textinput.New()
	ti.Placeholder = "Search commands..."
	ti.Focus()
	ti.CharLimit = 50
	ti.Width = 40

	t := theme.Current()

	// Style the input with theme colors
	ti.PromptStyle = lipgloss.NewStyle().Foreground(t.Mauve)
	ti.TextStyle = lipgloss.NewStyle().Foreground(t.Text)
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(t.Overlay)
	ti.Cursor.Style = lipgloss.NewStyle().Foreground(t.Pink)

	s := theme.NewStyles(t)
	ic := icons.Current()

	// Initialize viewport for scrollable command list
	vp := viewport.New(80, 10) // Will be resized on WindowSizeMsg
	vp.Style = lipgloss.NewStyle()

	m := Model{
		ctx:          opts.Context,
		redaction:    opts.Redaction,
		session:      session,
		commands:     commands,
		filtered:     commands,
		filter:       ti,
		phase:        PhaseCommand,
		width:        80,
		height:       24,
		animate:      styles.AnimationsEnabled(),
		showPreview:  true,
		theme:        t,
		styles:       s,
		icons:        ic,
		tier:         layout.TierForWidth(80),
		listViewport: vp,
		headerGradient: []string{
			string(t.Blue),
			string(t.Lavender),
			string(t.Mauve),
		},
		listGradient: []string{
			string(t.Mauve),
			string(t.Pink),
		},
	}

	m.paletteState = opts.PaletteState
	m.paletteStatePath = opts.PaletteStatePath
	m.xfQuery = initXFQuery(t)

	// Build initial visual order mapping
	m.buildVisualOrder()
	m.syncListViewport()

	return m
}

// Init implements tea.Model
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{
		textinput.Blink,
		m.fetchPaneCounts(),
		m.fetchRecents(),
	}
	if m.animate {
		cmds = append(cmds, m.tick())
	}
	return tea.Batch(cmds...)
}

func (m Model) tick() tea.Cmd {
	// Use 250ms tick interval to minimize flicker on terminals that
	// struggle with rapid ANSI color escape re-rendering.
	return tea.Tick(time.Millisecond*250, func(t time.Time) tea.Msg {
		return AnimationTickMsg(t)
	})
}

func (m Model) fetchRecents() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		if session == "" {
			return recentsMsg{}
		}

		entries, err := history.ReadRecent(200)
		if err != nil {
			return recentsMsg{err: err}
		}

		const maxRecents = 8
		keys := make([]string, 0, maxRecents)
		seen := make(map[string]bool, maxRecents)
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.Source != history.SourcePalette || e.Session != session {
				continue
			}
			key := strings.TrimSpace(e.Template)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
			if len(keys) >= maxRecents {
				break
			}
		}

		return recentsMsg{keys: keys}
	}
}

func (m Model) savePaletteState() tea.Cmd {
	path := strings.TrimSpace(m.paletteStatePath)
	state := m.paletteState
	if path == "" {
		return nil
	}

	return func() tea.Msg {
		return paletteStateSavedMsg{err: config.UpsertPaletteState(path, state)}
	}
}

func countAgentPanes(panes []tmux.Pane) paneCounts {
	var counts paneCounts
	const (
		maxAllSamples  = 3
		maxTypeSamples = 2
	)
	addSample := func(dst *[]string, value string, max int) {
		if value == "" || len(*dst) >= max {
			return
		}
		*dst = append(*dst, value)
	}

	for _, p := range panes {
		canonical := p.Type.Canonical()
		if !isPaletteAgent(p) {
			continue
		}

		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = fmt.Sprintf("pane %d", p.Index)
		}

		counts.totalAgents++
		addSample(&counts.allSamples, title, maxAllSamples)
		switch canonical {
		case tmux.AgentClaude:
			counts.claude++
			addSample(&counts.claudeSamples, title, maxTypeSamples)
		case tmux.AgentCodex:
			counts.codex++
			addSample(&counts.codexSamples, title, maxTypeSamples)
		case tmux.AgentGemini:
			counts.gemini++
			addSample(&counts.geminiSamples, title, maxTypeSamples)
		case tmux.AgentAntigravity:
			counts.antigravity++
			addSample(&counts.antigravitySamples, title, maxTypeSamples)
		case tmux.AgentOmp:
			counts.omp++
			addSample(&counts.ompSamples, title, maxTypeSamples)
		case tmux.AgentPi:
			counts.pi++
			addSample(&counts.piSamples, title, maxTypeSamples)
		case tmux.AgentGrok:
			counts.grok++
			addSample(&counts.grokSamples, title, maxTypeSamples)
		case tmux.AgentOpencode:
			counts.opencode++
			addSample(&counts.opencodeSamples, title, maxTypeSamples)
		case tmux.AgentCursor:
			counts.cursor++
			addSample(&counts.cursorSamples, title, maxTypeSamples)
		case tmux.AgentWindsurf:
			counts.windsurf++
			addSample(&counts.windsurfSamples, title, maxTypeSamples)
		case tmux.AgentAider:
			counts.aider++
			addSample(&counts.aiderSamples, title, maxTypeSamples)
		case tmux.AgentOllama:
			counts.ollama++
			addSample(&counts.ollamaSamples, title, maxTypeSamples)
		}
	}

	return counts
}

func (m Model) fetchPaneCounts() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		if session == "" {
			return paneCountsMsg{}
		}

		panes, err := tmux.GetPanes(session)
		if err != nil {
			return paneCountsMsg{err: err}
		}

		return paneCountsMsg{counts: countAgentPanes(panes)}
	}
}

func (m Model) commandPhaseLayout() (listWidth, previewWidth int, showSplitView bool) {
	const (
		minColumnWidth  = 35
		maxListWidth    = 70
		maxPreviewWidth = 100
	)

	showSplitView = m.tier >= layout.TierSplit
	if !showSplitView {
		listWidth = m.width - 4
		previewWidth = 0
	} else {
		left, right := layout.SplitProportions(m.width)
		listWidth = left - 2
		previewWidth = right - 2

		if listWidth > maxListWidth {
			listWidth = maxListWidth
		}
		if previewWidth > maxPreviewWidth {
			previewWidth = maxPreviewWidth
		}
	}

	if listWidth < minColumnWidth {
		listWidth = minColumnWidth
	}
	if showSplitView && previewWidth < minColumnWidth {
		previewWidth = minColumnWidth
	}

	return listWidth, previewWidth, showSplitView
}

func (m Model) commandListBoxHeight() int {
	// Maximum height the list box may occupy given surrounding chrome (header,
	// filter, help bar). This is the scroll ceiling for long command lists.
	maxHeight := m.height - 14
	if maxHeight < 5 {
		maxHeight = 5
	}

	// Fit the box to its content so a short list renders a compact dialog
	// instead of a fixed, oversized box that fills the whole popup (#204).
	// The viewport is (box height - 2) tall, so a box of contentLines+2 shows
	// every line with no wasted space; taller lists are capped and scroll.
	fit := m.listContentLines + 2
	if fit < 5 {
		fit = 5
	}
	if fit > maxHeight {
		return maxHeight
	}
	return fit
}

func (m *Model) syncListViewport() {
	if m == nil {
		return
	}

	listWidth, _, _ := m.commandPhaseLayout()

	viewportWidth := listWidth - 6
	if viewportWidth < 1 {
		viewportWidth = 1
	}

	// Render the list first so we know how many lines it occupies, then size the
	// box to that content (capped) rather than to the full terminal height (#204).
	content := m.renderCommandList(max(viewportWidth+2, 1))
	m.listContentLines = strings.Count(content, "\n") + 1

	listBoxHeight := m.commandListBoxHeight()
	viewportHeight := listBoxHeight - 2
	if viewportHeight < 1 {
		viewportHeight = 1
	}

	m.listViewport.Width = viewportWidth
	m.listViewport.Height = viewportHeight
	m.listViewport.SetContent(content)
	m.ensureCursorVisible()
}

// Update implements tea.Model
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.tier = layout.TierForWidth(msg.Width)
		m.filter.Width = m.width/2 - 10
		if m.filter.Width < 20 {
			m.filter.Width = 20
		}
		m.syncListViewport()
		// Resize textarea if currently in edit phase
		if m.phase == PhaseEdit {
			editWidth := msg.Width - 8
			if editWidth < 30 {
				editWidth = 30
			}
			m.editInput.SetWidth(editWidth)

			// Recalculate height to match available vertical space.
			lines := strings.Count(m.editInput.Value(), "\n") + 3
			maxHeight := msg.Height - 14
			if maxHeight < 4 {
				maxHeight = 4
			}
			if lines > maxHeight {
				lines = maxHeight
			}
			if lines < 4 {
				lines = 4
			}
			m.editInput.SetHeight(lines)
		}
		// Force a full clear + repaint on resize (#186). In alt-screen mode the
		// renderer only repaints the new frame's lines and does not reliably
		// erase cells left by a previous, differently sized frame, which can
		// leave stale glyphs ("scrambled" UI) - especially when growing the
		// window. tea.ClearScreen guarantees a clean repaint.
		return m, tea.ClearScreen

	case AnimationTickMsg:
		if !m.animate {
			return m, nil
		}
		m.animTick++
		m.syncListViewport()
		return m, m.tick()

	case paneCountsMsg:
		if msg.err != nil {
			m.paneCountsErr = msg.err
			m.paneCountsKnown = false
			return m, nil
		}
		m.paneCounts = msg.counts
		m.paneCountsKnown = true
		m.paneCountsErr = nil
		return m, nil

	case recentsMsg:
		if msg.err == nil {
			m.recents = msg.keys
			m.buildVisualOrder()
			m.listViewport.GotoTop()
			m.syncListViewport()
		}
		return m, nil

	case paletteStateSavedMsg:
		m.paletteStateErr = msg.err
		return m, nil

	case ReloadMsg:
		if msg.Redaction != nil {
			m.redaction = *msg.Redaction
		}
		m.commands = msg.Commands
		m.updateFiltered()
		m.reconcileSelectionAfterReload()
		return m, nil

	case XFSearchResultsMsg:
		m.xfSearching = false
		if msg.Err != nil {
			m.xfErr = msg.Err
			return m, nil
		}
		m.xfErr = nil
		m.xfResults = msg.Results
		m.xfCursor = 0
		if len(msg.Results) > 0 {
			m.phase = PhaseXFResults
		} else {
			m.xfErr = fmt.Errorf("no results found for %q", msg.Query)
		}
		return m, nil

	case tea.MouseMsg:
		// Handle mouse wheel scrolling in command phase
		if m.phase == PhaseCommand && !m.showHelp {
			var cmd tea.Cmd
			m.listViewport, cmd = m.listViewport.Update(msg)
			return m, cmd
		}

	case tea.KeyMsg:
		// Help overlay: Esc or ?/F1 closes it; otherwise ignore input.
		if m.showHelp {
			if msg.String() == "esc" || key.Matches(msg, targetKeys.Help) {
				m.showHelp = false
			}
			return m, nil
		}

		// Open the help overlay with each phase's Help binding. The command
		// phase keeps the filter focused, so its binding is f1 only ('?' must
		// type into the search box); target/xf-results also accept '?'.
		switch {
		case m.phase == PhaseCommand && key.Matches(msg, commandKeys.Help):
			m.showHelp = true
			return m, nil
		case m.phase == PhaseTarget && key.Matches(msg, targetKeys.Help):
			m.showHelp = true
			return m, nil
		case m.phase == PhaseXFResults && key.Matches(msg, xfResultsKeys.Help):
			m.showHelp = true
			return m, nil
		}

		switch m.phase {
		case PhaseCommand:
			return m.updateCommandPhase(msg)
		case PhaseTarget:
			return m.updateTargetPhase(msg)
		case PhaseSelectAgents:
			return m.updateSelectAgentsPhase(msg)
		case PhaseEdit:
			return m.updateEditPhase(msg)
		case PhaseXFSearch:
			return m.updateXFSearchPhase(msg)
		case PhaseXFResults:
			return m.updateXFResultsPhase(msg)
		}
	}

	// Update filter input
	if m.phase == PhaseCommand {
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(msg)
		m.updateFiltered()
		return m, cmd
	}

	// Update edit textarea (handles cursor blink and other non-key messages)
	if m.phase == PhaseEdit {
		var cmd tea.Cmd
		m.editInput, cmd = m.editInput.Update(msg)
		return m, cmd
	}

	// Update xf query input
	if m.phase == PhaseXFSearch {
		var cmd tea.Cmd
		m.xfQuery, cmd = m.xfQuery.Update(msg)
		return m, cmd
	}

	return m, nil
}

func (m *Model) updateCommandPhase(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// When the filter input is focused, printable characters (runes and space)
	// must go to the text input first. Without this guard, single-char shortcuts
	// like 'q' (quit) and 'g' (home) swallow keystrokes that belong to the
	// search query.  Only non-printable keys (ctrl combos, arrows, esc, enter,
	// function keys, etc.) fall through to the shortcut switch below.
	if m.filter.Focused() && (msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace) {
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(msg)
		m.updateFiltered()
		return *m, cmd
	}

	switch {
	case key.Matches(msg, commandKeys.Quit):
		m.quitting = true
		return *m, tea.Quit

	case key.Matches(msg, commandKeys.Back):
		m.quitting = true
		return *m, tea.Quit

	case key.Matches(msg, commandKeys.Up):
		if len(m.visualOrder) > 0 {
			if pos := m.cursorVisualPos(); pos > 0 {
				m.cursor = m.visualOrder[pos-1]
				m.ensureCursorVisible()
			}
		}

	case key.Matches(msg, commandKeys.Down):
		if len(m.visualOrder) > 0 {
			if pos := m.cursorVisualPos(); pos < len(m.visualOrder)-1 {
				m.cursor = m.visualOrder[pos+1]
				m.ensureCursorVisible()
			}
		}

	case key.Matches(msg, commandKeys.PageUp):
		// Move cursor up by approximately one page worth of items
		if len(m.visualOrder) > 0 {
			pos := m.cursorVisualPos()
			// Estimate items per page (viewport height minus some header overhead)
			itemsPerPage := m.listViewport.Height - 4
			if itemsPerPage < 3 {
				itemsPerPage = 3
			}
			newPos := pos - itemsPerPage
			if newPos < 0 {
				newPos = 0
			}
			m.cursor = m.visualOrder[newPos]
			m.ensureCursorVisible()
		}

	case key.Matches(msg, commandKeys.PageDown):
		// Move cursor down by approximately one page worth of items
		if len(m.visualOrder) > 0 {
			pos := m.cursorVisualPos()
			itemsPerPage := m.listViewport.Height - 4
			if itemsPerPage < 3 {
				itemsPerPage = 3
			}
			newPos := pos + itemsPerPage
			if newPos >= len(m.visualOrder) {
				newPos = len(m.visualOrder) - 1
			}
			m.cursor = m.visualOrder[newPos]
			m.ensureCursorVisible()
		}

	case key.Matches(msg, commandKeys.HalfPageUp):
		// Move cursor up by half a page worth of items
		if len(m.visualOrder) > 0 {
			pos := m.cursorVisualPos()
			itemsPerHalfPage := (m.listViewport.Height - 4) / 2
			if itemsPerHalfPage < 2 {
				itemsPerHalfPage = 2
			}
			newPos := pos - itemsPerHalfPage
			if newPos < 0 {
				newPos = 0
			}
			m.cursor = m.visualOrder[newPos]
			m.ensureCursorVisible()
		}

	case key.Matches(msg, commandKeys.HalfPageDown):
		// Move cursor down by half a page worth of items
		if len(m.visualOrder) > 0 {
			pos := m.cursorVisualPos()
			itemsPerHalfPage := (m.listViewport.Height - 4) / 2
			if itemsPerHalfPage < 2 {
				itemsPerHalfPage = 2
			}
			newPos := pos + itemsPerHalfPage
			if newPos >= len(m.visualOrder) {
				newPos = len(m.visualOrder) - 1
			}
			m.cursor = m.visualOrder[newPos]
			m.ensureCursorVisible()
		}

	case key.Matches(msg, commandKeys.Home):
		// Jump to first item
		if len(m.visualOrder) > 0 {
			m.cursor = m.visualOrder[0]
			m.listViewport.GotoTop()
		}

	case key.Matches(msg, commandKeys.End):
		// Jump to last item
		if len(m.visualOrder) > 0 {
			m.cursor = m.visualOrder[len(m.visualOrder)-1]
			m.listViewport.GotoBottom()
		}

	case key.Matches(msg, commandKeys.TogglePin):
		if len(m.filtered) > 0 {
			selectedKey := strings.TrimSpace(m.filtered[m.cursor].Key)
			if selectedKey != "" {
				var added bool
				m.paletteState.Pinned, added = toggleListKey(m.paletteState.Pinned, selectedKey, true)
				if added {
					m.paletteState.Favorites = ensureListKey(m.paletteState.Favorites, selectedKey, true)
				}
				m.buildVisualOrder()
				m.syncListViewport()
				return *m, m.savePaletteState()
			}
		}

	case key.Matches(msg, commandKeys.ToggleFavorite):
		if len(m.filtered) > 0 {
			selectedKey := strings.TrimSpace(m.filtered[m.cursor].Key)
			if selectedKey != "" {
				var added bool
				m.paletteState.Favorites, added = toggleListKey(m.paletteState.Favorites, selectedKey, true)
				if !added {
					// Pinned is a subset of favorites.
					m.paletteState.Pinned = removeListKey(m.paletteState.Pinned, selectedKey)
				}
				m.buildVisualOrder()
				m.syncListViewport()
				return *m, m.savePaletteState()
			}
		}

	case key.Matches(msg, commandKeys.XFSearch):
		m.enterXFSearch()
		return *m, nil

	case key.Matches(msg, commandKeys.Compose):
		// Compose a free-text message from scratch (#206) without needing to pick
		// a pre-baked command first. Uses a synthetic selection with an empty
		// prompt and jumps straight into the editor.
		m.composeCmd = config.PaletteCmd{Key: customMessageKey, Label: "Custom message", Prompt: ""}
		m.selected = &m.composeCmd
		m.editDraft = nil
		editCmd := m.enterEditPhase()
		return *m, editCmd

	case key.Matches(msg, commandKeys.Select):
		if len(m.filtered) > 0 {
			cmd := m.filtered[m.cursor]
			if cmd.Key == "xf-search" {
				m.enterXFSearch()
				return *m, nil
			}
			m.selected = &m.filtered[m.cursor]
			m.editDraft = nil
			m.phase = PhaseTarget
		}

	// NOTE: there is deliberately no 1-9 quick-select here. The filter input is
	// always focused, so digits type into the search box; quick-select was
	// REJECTED per the recorded H3 decision (bd-ws7-docs-ux-truth-tqh3l.3).

	default:
		// Let the textinput handle it
		var cmd tea.Cmd
		m.filter, cmd = m.filter.Update(msg)
		m.updateFiltered()
		return *m, cmd
	}

	m.syncListViewport()
	return *m, nil
}

func (m *Model) updateTargetPhase(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, targetKeys.Back):
		m.phase = PhaseCommand
		m.selected = nil
		m.editDraft = nil

	case key.Matches(msg, targetKeys.Quit):
		m.quitting = true
		return *m, tea.Quit

	case key.Matches(msg, targetKeys.Edit):
		cmd := m.enterEditPhase()
		return *m, cmd

	case key.Matches(msg, targetKeys.Target1):
		m.target = TargetAll
		return m.send()

	case key.Matches(msg, targetKeys.Target2):
		m.target = TargetClaude
		return m.send()

	case key.Matches(msg, targetKeys.Target3):
		m.target = TargetCodex
		return m.send()

	case key.Matches(msg, targetKeys.Target4):
		m.target = TargetGemini
		return m.send()

	case key.Matches(msg, targetKeys.Target5):
		m.target = TargetAntigravity
		return m.send()

	case key.Matches(msg, targetKeys.TargetOmp):
		m.target = TargetOmp
		return m.send()

	case key.Matches(msg, targetKeys.TargetGrok):
		m.target = TargetGrok
		return m.send()

	case key.Matches(msg, targetKeys.TargetOpencode):
		m.target = TargetOpencode
		return m.send()

	case key.Matches(msg, targetKeys.TargetPi):
		m.target = TargetPi
		return m.send()

	case key.Matches(msg, targetKeys.TargetCursor):
		m.target = TargetCursor
		return m.send()

	case key.Matches(msg, targetKeys.TargetWindsurf):
		m.target = TargetWindsurf
		return m.send()

	case key.Matches(msg, targetKeys.TargetAider):
		m.target = TargetAider
		return m.send()

	case key.Matches(msg, targetKeys.TargetOllama):
		m.target = TargetOllama
		return m.send()

	case key.Matches(msg, targetKeys.SelectAgents):
		return m.enterSelectAgentsPhase()
	}

	return *m, nil
}

// enterSelectAgentsPhase loads the current agent panes and opens the granular
// per-agent multi-select dialog (#205). All agents start checked so the user
// can quickly deselect the few they want to exclude.
func (m *Model) enterSelectAgentsPhase() (tea.Model, tea.Cmd) {
	panes, err := tmux.GetPanes(m.session)
	if err != nil {
		m.err = err
		return *m, tea.Quit
	}

	agents := make([]tmux.Pane, 0, len(panes))
	for _, p := range panes {
		if !isPaletteAgent(p) {
			continue
		}
		agents = append(agents, p)
	}

	m.agentPanes = agents
	m.agentCursor = 0
	m.agentChecked = make(map[string]bool, len(agents))
	for _, p := range agents {
		m.agentChecked[p.ID] = true
	}
	m.phase = PhaseSelectAgents
	return *m, nil
}

// updateSelectAgentsPhase handles key events in the granular agent selector.
func (m *Model) updateSelectAgentsPhase(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, selectAgentsKeys.Back):
		m.phase = PhaseTarget
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.Quit):
		m.quitting = true
		return *m, tea.Quit

	case key.Matches(msg, selectAgentsKeys.Up):
		if m.agentCursor > 0 {
			m.agentCursor--
		}
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.Down):
		if m.agentCursor < len(m.agentPanes)-1 {
			m.agentCursor++
		}
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.Toggle):
		if m.agentCursor >= 0 && m.agentCursor < len(m.agentPanes) {
			id := m.agentPanes[m.agentCursor].ID
			m.agentChecked[id] = !m.agentChecked[id]
		}
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.All):
		for _, p := range m.agentPanes {
			m.agentChecked[p.ID] = true
		}
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.None):
		for _, p := range m.agentPanes {
			m.agentChecked[p.ID] = false
		}
		return *m, nil

	case key.Matches(msg, selectAgentsKeys.Select):
		// Only send if at least one pane is checked; otherwise stay put.
		for _, p := range m.agentPanes {
			if m.agentChecked[p.ID] {
				m.target = TargetSelected
				return m.send()
			}
		}
		return *m, nil
	}

	return *m, nil
}

// enterEditPhase opens the prompt editor, pre-populating with any existing draft.
func (m *Model) enterEditPhase() tea.Cmd {
	if m.selected == nil {
		return nil
	}
	// Clear any stale notice; the send() empty-guard re-sets it after this call.
	m.editNotice = ""
	prompt := m.selectedPrompt()

	ta := textarea.New()
	ta.SetValue(prompt)
	if strings.TrimSpace(prompt) == "" {
		ta.Placeholder = "Type your custom message…"
	}
	ta.ShowLineNumbers = false
	ta.CharLimit = 0

	editWidth := m.width - 8
	if editWidth < 30 {
		editWidth = 30
	}
	ta.SetWidth(editWidth)

	// Height: fit prompt lines, capped at available vertical space.
	lines := strings.Count(prompt, "\n") + 3
	maxHeight := m.height - 14
	if maxHeight < 4 {
		maxHeight = 4
	}
	if lines > maxHeight {
		lines = maxHeight
	}
	if lines < 4 {
		lines = 4
	}
	ta.SetHeight(lines)

	// Theme the textarea to match the palette
	t := m.theme
	ta.FocusedStyle.Base = lipgloss.NewStyle().
		BorderStyle(lipgloss.RoundedBorder()).
		BorderForeground(t.Blue)
	ta.FocusedStyle.Text = lipgloss.NewStyle().Foreground(t.Text)
	ta.FocusedStyle.Placeholder = lipgloss.NewStyle().Foreground(t.Overlay)
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle().Background(t.Surface0)
	ta.Cursor.Style = lipgloss.NewStyle().Foreground(t.Pink)

	m.editInput = ta
	m.phase = PhaseEdit
	return m.editInput.Focus()
}

// updateEditPhase handles key events in the prompt-edit phase.
func (m *Model) updateEditPhase(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch {
	case key.Matches(msg, editKeys.ConfirmEdit):
		// Save the draft and return to target selection.
		draft := m.editInput.Value()
		m.editDraft = &draft
		m.phase = PhaseTarget
		return *m, nil

	case key.Matches(msg, editKeys.Back):
		// Discard unsaved changes and return to target selection.
		m.phase = PhaseTarget
		return *m, nil

	// ctrl+c only: the textarea is focused, so a 'q' binding here would quit
	// the palette mid-prompt whenever the text contains the letter q.
	case key.Matches(msg, editKeys.Quit):
		m.quitting = true
		return *m, tea.Quit
	}

	var cmd tea.Cmd
	m.editInput, cmd = m.editInput.Update(msg)
	return *m, cmd
}

func (m *Model) reconcileSelectionAfterReload() {
	if m.selected == nil {
		return
	}

	// XF results and free-text compose selections are ephemeral rather than
	// config-backed palette items. Keep them stable across palette config reloads.
	if m.selected.Key == "xf-result" || m.selected.Key == customMessageKey {
		return
	}

	selectedKey := strings.TrimSpace(m.selected.Key)
	if selectedKey != "" {
		for i := range m.commands {
			if strings.TrimSpace(m.commands[i].Key) == selectedKey {
				m.selected = &m.commands[i]
				return
			}
		}
	}

	m.selected = nil
	m.editDraft = nil
	if m.phase == PhaseTarget || m.phase == PhaseEdit {
		m.phase = PhaseCommand
	}
}

func (m *Model) updateFiltered() {
	prevKey := ""
	if m.cursor >= 0 && m.cursor < len(m.filtered) {
		prevKey = m.filtered[m.cursor].Key
	}

	query := strings.ToLower(m.filter.Value())
	if query == "" {
		m.filtered = m.commands
	} else {
		m.filtered = nil
		for _, cmd := range m.commands {
			if strings.Contains(strings.ToLower(cmd.Label), query) ||
				strings.Contains(strings.ToLower(cmd.Key), query) ||
				strings.Contains(strings.ToLower(cmd.Category), query) {
				m.filtered = append(m.filtered, cmd)
			}
		}
	}

	// Build visual order mapping (items grouped by category)
	m.buildVisualOrder()

	// Preserve selection when filtering, if possible.
	if prevKey != "" {
		for i, cmd := range m.filtered {
			if cmd.Key == prevKey {
				m.cursor = i
				break
			}
		}
	}

	// Keep cursor in bounds
	if m.cursor >= len(m.filtered) {
		m.cursor = len(m.filtered) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	m.syncListViewport()
}

func (m Model) cursorVisualPos() int {
	for pos, idx := range m.visualOrder {
		if idx == m.cursor {
			return pos
		}
	}
	return 0
}

// visualPosToLineNum converts a visual position (index in visualOrder) to an
// approximate line number in the rendered list, accounting for section headers
// and blank lines between sections.
func (m *Model) visualPosToLineNum(pos int) int {
	if pos < 0 || len(m.visualOrder) == 0 {
		return 0
	}
	if pos >= len(m.visualOrder) {
		pos = len(m.visualOrder) - 1
	}

	// Count how many items are in pinned and recents sections
	pinnedCount := 0
	recentsCount := 0

	idxByKey := make(map[string]int, len(m.filtered))
	for i, cmd := range m.filtered {
		if cmd.Key != "" {
			idxByKey[cmd.Key] = i
		}
	}

	used := make(map[int]bool)
	for _, k := range m.paletteState.Pinned {
		if idx, ok := idxByKey[k]; ok && !used[idx] {
			used[idx] = true
			pinnedCount++
		}
	}
	for _, k := range m.recents {
		if idx, ok := idxByKey[k]; ok && !used[idx] {
			used[idx] = true
			recentsCount++
		}
	}

	// Calculate which section the position falls into and the line offset
	lineNum := 0
	itemsBeforePos := 0

	// Pinned section: header + items + blank
	if pinnedCount > 0 {
		lineNum++ // header
		if pos < pinnedCount {
			return lineNum + pos
		}
		lineNum += pinnedCount + 1 // items + blank
		itemsBeforePos = pinnedCount
	}

	// Recents section: header + items + blank
	if recentsCount > 0 {
		lineNum++ // header
		if pos < itemsBeforePos+recentsCount {
			return lineNum + (pos - itemsBeforePos)
		}
		lineNum += recentsCount + 1 // items + blank
		itemsBeforePos += recentsCount
	}

	// Category sections: exact iteration mirroring the actual render structure.
	// Each category has 1 header line + N items + 1 blank separator line.
	if pos >= itemsBeforePos {
		// Rebuild category order exactly as buildVisualOrder / renderCommandList do.
		catItems := make(map[string][]int)
		catOrder := []string{}
		for i, cmd := range m.filtered {
			if used[i] {
				continue
			}
			cat := cmd.Category
			if cat == "" {
				cat = "General"
			}
			if _, exists := catItems[cat]; !exists {
				catOrder = append(catOrder, cat)
			}
			catItems[cat] = append(catItems[cat], i)
		}

		for _, cat := range catOrder {
			count := len(catItems[cat])
			lineNum++ // category header
			if pos < itemsBeforePos+count {
				return lineNum + (pos - itemsBeforePos)
			}
			lineNum += count + 1 // items + blank separator
			itemsBeforePos += count
		}
	}

	return lineNum
}

// ensureCursorVisible scrolls the viewport if necessary to keep the cursor visible.
func (m *Model) ensureCursorVisible() {
	pos := m.cursorVisualPos()
	linePos := m.visualPosToLineNum(pos)

	if linePos < m.listViewport.YOffset {
		m.listViewport.SetYOffset(linePos)
	}

	visibleBottom := m.listViewport.YOffset + m.listViewport.Height - 2
	if linePos > visibleBottom {
		newOffset := linePos - m.listViewport.Height + 3
		if newOffset < 0 {
			newOffset = 0
		}
		m.listViewport.SetYOffset(newOffset)
	}
}

// buildVisualOrder creates a mapping from visual position to filtered index.
// Items are grouped by category, so the visual order differs from the slice order.
func (m *Model) buildVisualOrder() {
	m.visualOrder = nil
	if len(m.filtered) == 0 {
		return
	}

	// Key → index for filtered commands (keys are unique after config merge/dedupe).
	idxByKey := make(map[string]int, len(m.filtered))
	for i, cmd := range m.filtered {
		if cmd.Key != "" {
			idxByKey[cmd.Key] = i
		}
	}

	used := make(map[int]bool, len(m.filtered))
	appendKeyOrder := func(keys []string) {
		for _, k := range keys {
			idx, ok := idxByKey[k]
			if !ok || used[idx] {
				continue
			}
			used[idx] = true
			m.visualOrder = append(m.visualOrder, idx)
		}
	}

	// Pinned first, then recents, then the remaining categories.
	appendKeyOrder(m.paletteState.Pinned)
	appendKeyOrder(m.recents)

	// Group remaining by category (same logic as renderCommandList)
	categories := make(map[string][]int)
	categoryOrder := []string{}
	for i, cmd := range m.filtered {
		if used[i] {
			continue
		}
		cat := cmd.Category
		if cat == "" {
			cat = "General"
		}
		if _, exists := categories[cat]; !exists {
			categoryOrder = append(categoryOrder, cat)
		}
		categories[cat] = append(categories[cat], i)
	}

	for _, cat := range categoryOrder {
		m.visualOrder = append(m.visualOrder, categories[cat]...)
	}
}

func (m *Model) send() (tea.Model, tea.Cmd) {
	return m.sendWith(func(session string) ([]tmux.Pane, error) {
		return tmux.GetPanesContext(m.ctx, session)
	}, dispatch.TMUXDeliverer{})
}

func isPaletteAgent(p tmux.Pane) bool {
	return !p.IsServicePane() && p.Type.IsRegisteredAgent()
}

var quickTargetTypes = map[Target]tmux.AgentType{
	TargetClaude:      tmux.AgentClaude,
	TargetCodex:       tmux.AgentCodex,
	TargetGemini:      tmux.AgentGemini,
	TargetAntigravity: tmux.AgentAntigravity,
	TargetOmp:         tmux.AgentOmp,
	TargetPi:          tmux.AgentPi,
	TargetGrok:        tmux.AgentGrok,
	TargetOpencode:    tmux.AgentOpencode,
	TargetCursor:      tmux.AgentCursor,
	TargetWindsurf:    tmux.AgentWindsurf,
	TargetAider:       tmux.AgentAider,
	TargetOllama:      tmux.AgentOllama,
}

func (m *Model) sendWith(
	getPanes func(string) ([]tmux.Pane, error),
	deliverer dispatch.Deliverer,
) (tea.Model, tea.Cmd) {
	start := time.Now()
	if m.selected == nil {
		return *m, nil
	}

	prompt := m.selectedPrompt()
	// Never dispatch an empty/whitespace message, and check this BEFORE touching
	// tmux. The double-Enter submission protocol sends no text but two Enters,
	// which would submit whatever half-typed input already sits in each target
	// agent's prompt (or a blank line) across every selected pane. Reachable via
	// the ctrl+n compose flow (#206) confirmed with nothing typed, or a pre-baked
	// command edited to empty. Bounce back to the editor instead of sending.
	if strings.TrimSpace(prompt) == "" {
		editCmd := m.enterEditPhase()
		m.editNotice = "Message is empty — type something to send, or Esc to cancel."
		return *m, editCmd
	}

	panes, err := getPanes(m.session)
	if err != nil {
		m.err = err
		m.recordHistory(nil, nil, start, err)
		return *m, tea.Quit
	}

	req := dispatch.Request{Session: m.session, Message: prompt, Submit: true, StopOnFailure: true}
	for _, p := range panes {
		if isPaletteAgent(p) {
			req.Panes = append(req.Panes, p)
		}
	}
	if m.target == TargetSelected {
		// Resolve the IDs checked in the picker against the refreshed list.
		// A disappeared or ineligible recipient fails the entire selection.
		for _, p := range m.agentPanes {
			if m.agentChecked[p.ID] {
				req.Selectors = append(req.Selectors, p.ID)
			}
		}
		if len(req.Selectors) == 0 {
			m.err = fmt.Errorf("no agent panes selected")
			m.recordHistory(nil, nil, start, m.err)
			return *m, tea.Quit
		}
	} else if m.target != TargetAll {
		req.AgentFilters = []dispatch.AgentFilter{{Type: quickTargetTypes[m.target]}}
	}

	service, err := dispatch.NewService(dispatch.Ports{Redactor: m.redaction.Delivery, Deliverer: deliverer})
	var result dispatch.Result
	if err == nil {
		result, err = service.Execute(m.ctx, req)
	}
	var targetPanes, targetAgentTypes []string
	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	for _, receipt := range result.Receipts {
		if receipt.Status == dispatch.ReceiptDelivered {
			targetPanes = append(targetPanes, receipt.Target.Ref.Canonical(multiWindow))
			targetAgentTypes = append(targetAgentTypes, receipt.Target.AgentType.String())
		}
	}
	if err != nil && result.Delivered > 0 {
		err = fmt.Errorf("already delivered to pane(s) %s before failure: %w", strings.Join(targetPanes, ", "), err)
	}
	m.recordHistory(targetPanes, targetAgentTypes, start, err)
	m.err = err
	m.sent = result.Success
	m.sentCount = result.Delivered
	m.quitting = true
	return *m, tea.Quit
}

func (m *Model) selectedPrompt() string {
	if m.editDraft != nil {
		return *m.editDraft
	}
	return m.selected.Prompt
}

func (m *Model) recordHistory(targetPanes, targetAgentTypes []string, start time.Time, err error) {
	entry := history.NewEntry(m.session, targetPanes, m.selectedPrompt(), history.SourcePalette)
	entry.SetAgentTypes(targetAgentTypes)
	entry.Template = m.selected.Key
	entry.DurationMs = int(time.Since(start) / time.Millisecond)
	if err == nil {
		entry.SetSuccess()
	} else {
		entry.SetError(err)
	}
	_ = history.Append(history.RedactEntryWithConfig(entry, m.redaction.History))
}

func toggleListKey(list []string, key string, prepend bool) ([]string, bool) {
	if key == "" {
		return list, false
	}
	for i, v := range list {
		if v == key {
			// Remove
			out := make([]string, 0, len(list)-1)
			out = append(out, list[:i]...)
			out = append(out, list[i+1:]...)
			return out, false
		}
	}

	// Add
	if prepend {
		return append([]string{key}, list...), true
	}
	return append(list, key), true
}

func removeListKey(list []string, key string) []string {
	if key == "" || len(list) == 0 {
		return list
	}
	out := list[:0]
	for _, v := range list {
		if v == key {
			continue
		}
		out = append(out, v)
	}
	// out aliases list's backing array; copy to avoid surprising retention if callers append.
	return append([]string(nil), out...)
}

func ensureListKey(list []string, key string, prepend bool) []string {
	if key == "" {
		return list
	}
	for _, v := range list {
		if v == key {
			return list
		}
	}
	if prepend {
		return append([]string{key}, list...)
	}
	return append(list, key)
}

// View implements tea.Model
func (m Model) View() string {
	if m.showHelp {
		maxWidth := 70
		if m.width > 0 && m.width-4 < maxWidth {
			maxWidth = m.width - 4
		}
		if maxWidth < 20 {
			maxWidth = 20
		}

		helpOverlay := components.HelpOverlay(components.HelpOverlayOptions{
			Title:    "Palette Shortcuts",
			Sections: paletteHelpSections(),
			MaxWidth: maxWidth,
		})
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, helpOverlay)
	}

	if m.quitting {
		return m.viewQuitting()
	}

	switch m.phase {
	case PhaseCommand:
		return m.viewCommandPhase()
	case PhaseTarget:
		return m.viewTargetPhase()
	case PhaseSelectAgents:
		return m.viewSelectAgentsPhase()
	case PhaseEdit:
		return m.viewEditPhase()
	case PhaseXFSearch:
		return m.viewXFSearchPhase()
	case PhaseXFResults:
		return m.viewXFResultsPhase()
	}

	return ""
}

func (m Model) viewQuitting() string {
	t := m.theme
	ic := m.icons

	if m.err != nil {
		errorStyle := lipgloss.NewStyle().Foreground(t.Error)
		return errorStyle.Render(fmt.Sprintf("\n  %s Error: %v\n\n", ic.Cross, m.err))
	}

	if m.sent {
		// Beautiful success message with gradient
		sem := t.Semantic()
		targetName := "all agents"
		targetColor := string(t.Green)
		targetIcon := ic.All

		switch m.target {
		case TargetClaude:
			targetName = "Claude"
			targetColor = string(t.Claude)
			targetIcon = ic.Claude
		case TargetCodex:
			targetName = "Codex"
			targetColor = string(t.Codex)
			targetIcon = ic.Codex
		case TargetGemini:
			targetName = "Gemini"
			targetColor = string(t.Gemini)
			targetIcon = ic.Gemini
		case TargetAntigravity:
			targetName = "Antigravity"
			targetColor = string(t.Lavender)
			targetIcon = ic.Gemini
		case TargetOmp:
			targetName = "Oh My Pi"
			targetColor = string(sem.AgentOmp)
			targetIcon = ic.Robot
		case TargetGrok:
			targetName = "Grok"
			targetColor = string(sem.AgentGrok)
			targetIcon = ic.Robot
		case TargetOpencode:
			targetName = "OpenCode"
			targetColor = string(sem.AgentOpencode)
			targetIcon = ic.Robot
		case TargetPi:
			targetName = "Pi"
			targetColor = string(sem.AgentColor(string(agent.AgentTypePi)))
			targetIcon = ic.Robot
		case TargetCursor:
			targetName = "Cursor"
			targetColor = string(sem.AgentColor(string(agent.AgentTypeCursor)))
			targetIcon = ic.Robot
		case TargetWindsurf:
			targetName = "Windsurf"
			targetColor = string(sem.AgentColor(string(agent.AgentTypeWindsurf)))
			targetIcon = ic.Robot
		case TargetAider:
			targetName = "Aider"
			targetColor = string(sem.AgentColor(string(agent.AgentTypeAider)))
			targetIcon = ic.Robot
		case TargetOllama:
			targetName = "Ollama"
			targetColor = string(sem.AgentColor(string(agent.AgentTypeOllama)))
			targetIcon = ic.Robot
		case TargetSelected:
			targetName = "selected agents"
			targetColor = string(t.Mauve)
			targetIcon = ic.Target
		}

		checkStyle := lipgloss.NewStyle().Foreground(t.Success).Bold(true)
		labelStyle := lipgloss.NewStyle().Foreground(t.Text)
		highlightStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(targetColor)).Bold(true)
		countStyle := lipgloss.NewStyle().Foreground(t.Subtext)

		return fmt.Sprintf("\n  %s %s %s %s\n\n",
			checkStyle.Render(ic.Check),
			labelStyle.Render("Sent to"),
			highlightStyle.Render(targetIcon+" "+targetName),
			countStyle.Render(fmt.Sprintf("(%d panes)", m.sentCount)),
		)
	}

	return ""
}

func (m Model) viewCommandPhase() string {
	t := m.theme
	ic := m.icons

	var b strings.Builder

	listWidth, previewWidth, showSplitView := m.commandPhaseLayout()

	// ═══════════════════════════════════════════════════════════════
	// HEADER with animated gradient
	// ═══════════════════════════════════════════════════════════════
	b.WriteString("\n")

	// Animated title with shimmer effect
	titleText := ic.Palette + "  NTM Command Palette"
	animatedTitle := styles.Shimmer(titleText, m.animTick, m.headerGradient...)

	sessionBadge := lipgloss.NewStyle().
		Background(t.Surface0).
		Foreground(t.Text).
		Padding(0, 1).
		Render(ic.Session + " " + m.session)

	headerLine := "  " + animatedTitle + "  " + sessionBadge
	b.WriteString(headerLine + "\n")

	// Gradient divider
	b.WriteString("  " + styles.GradientDivider(m.width-4, m.headerGradient...) + "\n\n")

	// ═══════════════════════════════════════════════════════════════
	// FILTER INPUT with glow effect
	// ═══════════════════════════════════════════════════════════════
	filterBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(t.Mauve).
		Padding(0, 1).
		Width(listWidth - 4)

	searchIcon := lipgloss.NewStyle().Foreground(t.Mauve).Render(ic.Search + " ")
	filterRendered := lipgloss.NewStyle().MarginLeft(2).Render(filterBox.Render(searchIcon + m.filter.View()))
	b.WriteString(filterRendered + "\n\n")

	// ═══════════════════════════════════════════════════════════════
	// RESPONSIVE LAYOUT: Adapts to terminal width
	// ═══════════════════════════════════════════════════════════════
	listBoxHeight := m.commandListBoxHeight()

	// Render scroll indicator if content overflows
	scrollIndicator := ""
	if m.listViewport.TotalLineCount() > m.listViewport.Height {
		pct := m.listViewport.ScrollPercent() * 100
		scrollStyle := lipgloss.NewStyle().Foreground(t.Overlay)
		if pct < 1 {
			scrollIndicator = scrollStyle.Render(" ↓ scroll")
		} else if pct > 99 {
			scrollIndicator = scrollStyle.Render(" ↑ scroll")
		} else {
			scrollIndicator = scrollStyle.Render(fmt.Sprintf(" %.0f%%", pct))
		}
	}

	// List box with subtle glow - use viewport content
	listBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(t.Surface2).
		Width(listWidth-2).
		Padding(1, 1)

	var columns string
	if showSplitView {
		// Show preview alongside list on wider displays
		previewContent := m.renderPreview(previewWidth - 4)

		// Preview box with accent border
		previewBox := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(t.Blue).
			Width(previewWidth-2).
			Height(listBoxHeight).
			Padding(1, 1)

		// Join columns horizontally
		columns = lipgloss.JoinHorizontal(
			lipgloss.Top,
			listBox.Render(m.listViewport.View()+scrollIndicator),
			"  ",
			previewBox.Render(previewContent),
		)
	} else {
		// Narrow display: list only (preview shown on selection)
		columns = listBox.Render(m.listViewport.View() + scrollIndicator)
	}

	b.WriteString(columns + "\n\n")

	// ═══════════════════════════════════════════════════════════════
	// HELP BAR with styled keys
	// ═══════════════════════════════════════════════════════════════
	b.WriteString("  " + m.renderHelpBar() + "\n")

	// Center the (now content-sized) palette vertically so it reads as a compact
	// floating dialog instead of a block anchored to the top edge (#204).
	return lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Center, b.String())
}

func (m Model) renderCommandList(width int) string {
	t := m.theme
	ic := m.icons

	if len(m.filtered) == 0 {
		return components.EmptyState("No commands match your filter", width)
	}

	var lines []string
	query := strings.TrimSpace(m.filter.Value())

	// Index commands by key (keys are unique after config merge/dedupe).
	idxByKey := make(map[string]int, len(m.filtered))
	for i, cmd := range m.filtered {
		if cmd.Key != "" {
			idxByKey[cmd.Key] = i
		}
	}

	used := make(map[int]bool, len(m.filtered))
	resolveKeyOrder := func(keys []string) []int {
		out := make([]int, 0, len(keys))
		for _, k := range keys {
			idx, ok := idxByKey[k]
			if !ok || used[idx] {
				continue
			}
			used[idx] = true
			out = append(out, idx)
		}
		return out
	}

	pinned := resolveKeyOrder(m.paletteState.Pinned)
	recents := resolveKeyOrder(m.recents)

	// Remaining grouped by category.
	categories := make(map[string][]int)
	categoryOrder := []string{}
	for i, cmd := range m.filtered {
		if used[i] {
			continue
		}
		cat := cmd.Category
		if cat == "" {
			cat = "General"
		}
		if _, exists := categories[cat]; !exists {
			categoryOrder = append(categoryOrder, cat)
		}
		categories[cat] = append(categories[cat], i)
	}

	renderHeader := func(icon, title string) {
		header := strings.TrimSpace(icon + " " + title)
		lines = append(lines, styles.GradientText(header, string(t.Lavender), string(t.Mauve)))
	}

	isFavorite := func(key string) bool {
		for _, v := range m.paletteState.Favorites {
			if v == key {
				return true
			}
		}
		return false
	}
	isPinned := func(key string) bool {
		for _, v := range m.paletteState.Pinned {
			if v == key {
				return true
			}
		}
		return false
	}

	pinStyle := lipgloss.NewStyle().Foreground(t.Mauve).Bold(true)
	favStyle := lipgloss.NewStyle().Foreground(t.Yellow).Bold(true)

	renderItem := func(idx int, itemNum int) {
		cmd := m.filtered[idx]
		isSelected := idx == m.cursor

		var line strings.Builder

		// Selection indicator with animation
		if isSelected {
			pointer := styles.Shimmer(ic.Pointer, m.animTick, string(t.Pink), string(t.Mauve))
			line.WriteString(pointer + " ")
		} else {
			line.WriteString("  ")
		}

		// Number (1-9) with subtle styling
		if itemNum <= 9 {
			numStyle := lipgloss.NewStyle().
				Foreground(t.Surface2).
				Background(t.Surface0).
				Padding(0, 0)
			line.WriteString(numStyle.Render(fmt.Sprintf("%d", itemNum)) + " ")
		} else {
			line.WriteString("  ")
		}

		// Marker column (pinned or favorite)
		marker := " "
		if isPinned(cmd.Key) {
			marker = pinStyle.Render(ic.Target)
		} else if isFavorite(cmd.Key) {
			marker = favStyle.Render(ic.Star)
		}
		line.WriteString(marker + " ")

		// Item label with selection highlight
		labelBudget := width - 10
		if labelBudget < 10 {
			labelBudget = 10
		}
		label := layout.TruncateWidthDefault(cmd.Label, labelBudget)

		if isSelected {
			line.WriteString(styles.GradientText(label, string(t.Pink), string(t.Rosewater)))
		} else {
			labelStyle := lipgloss.NewStyle().Foreground(t.Text)
			matchStyle := lipgloss.NewStyle().Foreground(t.Mauve).Bold(true)
			line.WriteString(renderMatchHighlighted(label, query, labelStyle, matchStyle))
		}

		lines = append(lines, line.String())
	}

	itemNum := 0

	if len(pinned) > 0 {
		renderHeader(ic.Target, "Pinned")
		for _, idx := range pinned {
			itemNum++
			renderItem(idx, itemNum)
		}
		lines = append(lines, "")
	}

	if len(recents) > 0 {
		renderHeader(ic.Circle, "Recent")
		for _, idx := range recents {
			itemNum++
			renderItem(idx, itemNum)
		}
		lines = append(lines, "")
	}

	for _, cat := range categoryOrder {
		indices := categories[cat]
		catIcon := ic.CategoryIcon(cat)
		renderHeader(catIcon, cat)
		for _, idx := range indices {
			itemNum++
			renderItem(idx, itemNum)
		}
		lines = append(lines, "")
	}

	return strings.Join(lines, "\n")
}

func renderMatchHighlighted(text, query string, baseStyle, matchStyle lipgloss.Style) string {
	query = strings.TrimSpace(query)
	if query == "" || text == "" {
		return baseStyle.Render(text)
	}

	runes := []rune(text)
	needle := []rune(query)
	if len(needle) > len(runes) {
		return baseStyle.Render(text)
	}

	for i := 0; i <= len(runes)-len(needle); i++ {
		if strings.EqualFold(string(runes[i:i+len(needle)]), query) {
			return baseStyle.Render(string(runes[:i])) +
				matchStyle.Render(string(runes[i:i+len(needle)])) +
				baseStyle.Render(string(runes[i+len(needle):]))
		}
	}

	return baseStyle.Render(text)
}

func (m Model) renderPreview(width int) string {
	t := m.theme
	ic := m.icons

	if len(m.filtered) == 0 || m.cursor >= len(m.filtered) {
		return components.RenderState(components.StateOptions{
			Kind:    components.StateEmpty,
			Message: "Select a command to preview",
			Width:   width,
			Align:   lipgloss.Center,
		})
	}

	cmd := m.filtered[m.cursor]

	var b strings.Builder

	// Title with gradient
	titleText := ic.Send + " " + cmd.Label
	b.WriteString(styles.GradientText(titleText, string(t.Blue), string(t.Sapphire)) + "\n")
	b.WriteString(styles.GradientDivider(width, string(t.Surface2), string(t.Surface1)) + "\n\n")

	// Key + Category badges
	var badges []string
	if cmd.Key != "" {
		badges = append(badges, styles.TextBadge("key: "+cmd.Key, t.Surface0, t.Text))
	}
	if cmd.Category != "" {
		// Use the shared agent canonicalizer so newer agent categories keep their
		// dedicated badge styling instead of falling back to the generic category badge.
		canonicalCategory := agent.AgentType(cmd.Category).Canonical()
		var badge string
		if isKnownPaletteAgentCategory(canonicalCategory) {
			badge = components.RenderAgentBadge(string(canonicalCategory))
		} else {
			badge = lipgloss.NewStyle().
				Background(t.Mauve).
				Foreground(t.Base).
				Bold(true).
				Padding(0, 1).
				Render(cmd.Category)
		}
		badges = append(badges, badge)
	}
	if len(badges) > 0 {
		b.WriteString(styles.BadgeGroup(badges...) + "\n")
	}

	// Target summary + prompt metadata (reduce misfires)
	if targets := m.renderTargetSummaryBadges(); targets != "" {
		labelStyle := lipgloss.NewStyle().Foreground(t.Subtext)
		b.WriteString(labelStyle.Render("Targets: ") + targets + "\n")
	}

	lineCount := 0
	if strings.TrimSpace(cmd.Prompt) != "" {
		lineCount = strings.Count(cmd.Prompt, "\n") + 1
	}
	charCount := utf8.RuneCountInString(cmd.Prompt)
	meta := styles.BadgeGroup(
		styles.TextBadge(fmt.Sprintf("%d lines", lineCount), t.Surface0, t.Text),
		styles.TextBadge(fmt.Sprintf("%d chars", charCount), t.Surface0, t.Text),
	)
	b.WriteString(meta + "\n")

	if warn := m.renderSafetyNudges(cmd.Prompt, lineCount, charCount); warn != "" {
		b.WriteString(warn + "\n")
	}

	b.WriteString("\n")

	// Prompt content with wrapping
	promptStyle := lipgloss.NewStyle().Foreground(t.Text)
	wrapped := wordwrap.String(cmd.Prompt, width)

	// Add subtle line highlighting on the left
	lines := strings.Split(wrapped, "\n")
	for i, line := range lines {
		if i < len(lines)-1 || line != "" {
			b.WriteString(promptStyle.Render(line) + "\n")
		}
	}

	return b.String()
}

func isKnownPaletteAgentCategory(category agent.AgentType) bool {
	switch category {
	case agent.AgentTypeClaudeCode,
		agent.AgentTypeCodex,
		agent.AgentTypeGemini,
		agent.AgentTypeAntigravity,
		agent.AgentTypeGrok,
		agent.AgentTypeOmp,
		agent.AgentTypePi,
		agent.AgentTypeOpencode,
		agent.AgentTypeCursor,
		agent.AgentTypeWindsurf,
		agent.AgentTypeAider,
		agent.AgentTypeOllama,
		agent.AgentTypeUser:
		return true
	default:
		return false
	}
}

func (m Model) renderTargetSummaryBadges() string {
	t := m.theme
	sem := t.Semantic()
	ic := m.icons

	labelWithIcon := func(icon, fallback, label string, count *int) string {
		prefix := strings.TrimSpace(icon)
		if prefix == "" {
			prefix = fallback
		}
		if prefix != "" {
			prefix = prefix + " "
		}
		if count == nil {
			return prefix + label
		}
		return fmt.Sprintf("%s%s %d", prefix, label, *count)
	}

	var (
		all         *int
		claude      *int
		codex       *int
		gemini      *int
		antigravity *int
	)
	if m.paneCountsKnown {
		all = &m.paneCounts.totalAgents
		claude = &m.paneCounts.claude
		codex = &m.paneCounts.codex
		gemini = &m.paneCounts.gemini
		antigravity = &m.paneCounts.antigravity
	}

	badges := []string{
		styles.TextBadge(labelWithIcon(ic.All, "", "all", all), t.Green, t.Base),
		styles.TextBadge(labelWithIcon(ic.Claude, "", "cc", claude), t.Claude, t.Base),
		styles.TextBadge(labelWithIcon(ic.Codex, "", "cod", codex), t.Codex, t.Base),
		styles.TextBadge(labelWithIcon(ic.Gemini, "", "gmi", gemini), t.Gemini, t.Base),
		styles.TextBadge(labelWithIcon(ic.Gemini, "", "agy", antigravity), t.Lavender, t.Base),
	}
	if m.paneCountsKnown {
		if m.paneCounts.omp > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "omp", &m.paneCounts.omp), sem.AgentOmp, t.Base))
		}
		if m.paneCounts.pi > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "pi", &m.paneCounts.pi), sem.AgentColor(string(agent.AgentTypePi)), t.Base))
		}
		if m.paneCounts.grok > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "grok", &m.paneCounts.grok), sem.AgentGrok, t.Base))
		}
		if m.paneCounts.opencode > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "oc", &m.paneCounts.opencode), sem.AgentOpencode, t.Base))
		}
		if m.paneCounts.cursor > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "cursor", &m.paneCounts.cursor), sem.AgentColor(string(agent.AgentTypeCursor)), t.Base))
		}
		if m.paneCounts.windsurf > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "windsurf", &m.paneCounts.windsurf), sem.AgentColor(string(agent.AgentTypeWindsurf)), t.Base))
		}
		if m.paneCounts.aider > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "aider", &m.paneCounts.aider), sem.AgentColor(string(agent.AgentTypeAider)), t.Base))
		}
		if m.paneCounts.ollama > 0 {
			badges = append(badges, styles.TextBadge(labelWithIcon(ic.Robot, "", "ollama", &m.paneCounts.ollama), sem.AgentColor(string(agent.AgentTypeOllama)), t.Base))
		}
	}

	return styles.BadgeGroup(badges...)
}

func (m Model) samplePaneTitlesForTargetKey(key string, max int) []string {
	if !m.paneCountsKnown || max <= 0 {
		return nil
	}

	var src []string
	switch key {
	case "1":
		src = m.paneCounts.allSamples
	case "2":
		src = m.paneCounts.claudeSamples
	case "3":
		src = m.paneCounts.codexSamples
	case "4":
		src = m.paneCounts.geminiSamples
	case "5":
		src = m.paneCounts.antigravitySamples
	case "7":
		src = m.paneCounts.ompSamples
	case "8":
		src = m.paneCounts.grokSamples
	case "9":
		src = m.paneCounts.opencodeSamples
	case "0":
		src = m.paneCounts.piSamples
	case "c":
		src = m.paneCounts.cursorSamples
	case "w":
		src = m.paneCounts.windsurfSamples
	case "a":
		src = m.paneCounts.aiderSamples
	case "o":
		src = m.paneCounts.ollamaSamples
	}

	if len(src) > max {
		return src[:max]
	}
	return src
}

func (m Model) renderSafetyNudges(prompt string, lineCount, charCount int) string {
	t := m.theme
	ic := m.icons
	lower := strings.ToLower(prompt)

	warnIcon := strings.TrimSpace(ic.Warning)
	if warnIcon == "" {
		warnIcon = "!"
	}

	type warn struct {
		label string
		bg    lipgloss.Color
		fg    lipgloss.Color
	}

	var warns []warn
	add := func(label string, bg, fg lipgloss.Color) {
		warns = append(warns, warn{label: label, bg: bg, fg: fg})
	}

	// Highest-signal warnings first.
	if strings.Contains(lower, "rm -rf") ||
		strings.Contains(lower, "git reset --hard") ||
		strings.Contains(lower, "git clean -fd") ||
		strings.Contains(lower, "delete all") ||
		strings.Contains(lower, "drop table") ||
		strings.Contains(lower, "truncate") {
		add(warnIcon+" destructive", t.Error, t.Base)
	}

	if strings.Contains(lower, "sudo ") || strings.HasPrefix(lower, "sudo") {
		add(warnIcon+" sudo", t.Warning, t.Base)
	}

	if strings.Contains(lower, "curl ") ||
		strings.Contains(lower, "wget ") ||
		strings.Contains(lower, "go get ") ||
		strings.Contains(lower, "npm install") ||
		strings.Contains(lower, "pip install") ||
		strings.Contains(lower, "brew install") {
		add(warnIcon+" network", t.Warning, t.Base)
	}

	if strings.Contains(lower, "git push") ||
		strings.Contains(lower, "git commit") ||
		strings.Contains(lower, "commit and push") ||
		strings.Contains(lower, "push.") ||
		strings.Contains(lower, "push ") {
		add(warnIcon+" git", t.Warning, t.Base)
	}

	if lineCount >= 40 || charCount >= 4000 {
		add(warnIcon+" long prompt", t.Surface1, t.Text)
	}

	if len(warns) == 0 {
		return ""
	}
	if len(warns) > 3 {
		warns = warns[:3]
	}

	var badges []string
	for _, w := range warns {
		badges = append(badges, styles.TextBadge(w.label, w.bg, w.fg))
	}
	return styles.BadgeGroup(badges...)
}

// renderHelpEntries renders a keymap-generated help bar in the palette's
// standard badge style. All phase help bars go through this single renderer so
// their content stays keymap-derived (see keymap.go).
func (m Model) renderHelpEntries(entries []helpEntry) string {
	t := m.theme

	keyStyle := lipgloss.NewStyle().
		Background(t.Surface0).
		Foreground(t.Text).
		Bold(true).
		Padding(0, 1)

	descStyle := lipgloss.NewStyle().
		Foreground(t.Overlay)

	var parts []string
	for _, e := range entries {
		parts = append(parts, keyStyle.Render(e.label)+" "+descStyle.Render(e.desc))
	}

	return strings.Join(parts, "  ")
}

func (m Model) renderHelpBar() string {
	canScroll := m.tier >= layout.TierSplit && m.listViewport.TotalLineCount() > m.listViewport.Height
	return m.renderHelpEntries(commandHelpEntries(m.tier, canScroll))
}

func (m Model) viewTargetPhase() string {
	t := m.theme
	ic := m.icons

	var b strings.Builder

	// Responsive box dimensions based on layout mode
	layoutMode := styles.GetLayoutMode(m.width)
	var boxWidth int
	switch layoutMode {
	case styles.LayoutUltraWide:
		boxWidth = 80
	case styles.LayoutSpacious:
		boxWidth = 70
	case styles.LayoutDefault:
		boxWidth = 60
	default:
		boxWidth = m.width - 10
		if boxWidth < 40 {
			boxWidth = 40
		}
	}

	b.WriteString("\n")

	// ═══════════════════════════════════════════════════════════════
	// HEADER with animated gradient
	// ═══════════════════════════════════════════════════════════════
	titleText := ic.Target + "  Select Target"
	animatedTitle := styles.Shimmer(titleText, m.animTick, string(t.Blue), string(t.Mauve), string(t.Pink))
	b.WriteString("  " + animatedTitle + "\n")
	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Blue), string(t.Mauve)) + "\n\n")

	// Selected command info
	dimStyle := lipgloss.NewStyle().Foreground(t.Subtext)
	cmdBadge := lipgloss.NewStyle().
		Background(t.Surface0).
		Foreground(t.Text).
		Padding(0, 1).
		Render(m.selected.Label)

	if m.editDraft != nil {
		editedBadge := lipgloss.NewStyle().
			Foreground(t.Yellow).
			Italic(true).
			Render("(edited)")
		b.WriteString("  " + dimStyle.Render("Sending:") + " " + cmdBadge + " " + editedBadge + "\n\n")
	} else {
		b.WriteString("  " + dimStyle.Render("Sending:") + " " + cmdBadge + "\n\n")
	}

	// ═══════════════════════════════════════════════════════════════
	// TARGET OPTIONS with visual styling
	// ═══════════════════════════════════════════════════════════════
	sem := t.Semantic()
	targets := []struct {
		key     string
		icon    string
		label   string
		desc    string
		color   lipgloss.Color
		bgColor lipgloss.Color
	}{
		{"1", ic.All, "All Agents", "broadcast to all", t.Green, t.Surface0},
		{"2", ic.Claude, "Claude (cc)", "Anthropic agents", t.Claude, t.Surface0},
		{"3", ic.Codex, "Codex (cod)", "OpenAI agents", t.Codex, t.Surface0},
		{"4", ic.Gemini, "Gemini (gmi)", "Google agents (legacy)", t.Gemini, t.Surface0},
		{"5", ic.Gemini, "Antigravity (agy)", "Google agents", t.Lavender, t.Surface0},
		{"7", ic.Robot, "Oh My Pi (omp)", "omp agents", sem.AgentOmp, t.Surface0},
		{"8", ic.Robot, "Grok (grok)", "xAI Grok agents", sem.AgentGrok, t.Surface0},
		{"9", ic.Robot, "OpenCode (oc)", "OpenCode agents", sem.AgentOpencode, t.Surface0},
		{"0", ic.Robot, "Pi (pi)", "Pi agents", sem.AgentColor(string(agent.AgentTypePi)), t.Surface0},
		{"6", ic.Target, "Select agents…", "pick specific panes", t.Mauve, t.Surface0},
	}
	if m.paneCountsKnown {
		if m.paneCounts.cursor > 0 {
			targets = append(targets, struct {
				key     string
				icon    string
				label   string
				desc    string
				color   lipgloss.Color
				bgColor lipgloss.Color
			}{"c", ic.Robot, "Cursor (cursor)", "Cursor Agent CLI", sem.AgentColor(string(agent.AgentTypeCursor)), t.Surface0})
		}
		if m.paneCounts.windsurf > 0 {
			targets = append(targets, struct {
				key     string
				icon    string
				label   string
				desc    string
				color   lipgloss.Color
				bgColor lipgloss.Color
			}{"w", ic.Robot, "Windsurf (ws)", "Windsurf agents", sem.AgentColor(string(agent.AgentTypeWindsurf)), t.Surface0})
		}
		if m.paneCounts.aider > 0 {
			targets = append(targets, struct {
				key     string
				icon    string
				label   string
				desc    string
				color   lipgloss.Color
				bgColor lipgloss.Color
			}{"a", ic.Robot, "Aider (aider)", "Aider agents", sem.AgentColor(string(agent.AgentTypeAider)), t.Surface0})
		}
		if m.paneCounts.ollama > 0 {
			targets = append(targets, struct {
				key     string
				icon    string
				label   string
				desc    string
				color   lipgloss.Color
				bgColor lipgloss.Color
			}{"o", ic.Robot, "Ollama (ollama)", "Local Ollama agents", sem.AgentColor(string(agent.AgentTypeOllama)), t.Surface0})
		}
	}

	for _, target := range targets {
		// Count suffixes (best-effort)
		countSuffix := ""
		if m.paneCountsKnown {
			switch target.key {
			case "1":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.totalAgents)
			case "2":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.claude)
			case "3":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.codex)
			case "4":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.gemini)
			case "5":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.antigravity)
			case "7":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.omp)
			case "8":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.grok)
			case "9":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.opencode)
			case "0":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.pi)
			case "c":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.cursor)
			case "w":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.windsurf)
			case "a":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.aider)
			case "o":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.ollama)
			case "6":
				countSuffix = fmt.Sprintf(" (%d)", m.paneCounts.totalAgents)
			}
		}

		labelText := target.label
		if target.key == "1" {
			star := strings.TrimSpace(ic.Star)
			if star == "" {
				star = "*"
			}
			labelText = star + " " + labelText
		}

		// Key badge
		keyBadge := lipgloss.NewStyle().
			Background(target.color).
			Foreground(t.Base).
			Bold(true).
			Padding(0, 1).
			Render(target.key)

		// Icon with color
		iconStyled := lipgloss.NewStyle().
			Foreground(target.color).
			Bold(true).
			Render(target.icon)

		// Label
		labelStyle := lipgloss.NewStyle().
			Foreground(t.Text).
			Bold(true).
			Width(18)

		// Description
		descStyle := lipgloss.NewStyle().
			Foreground(t.Overlay).
			Italic(true)

		line := fmt.Sprintf("  %s  %s  %s %s",
			keyBadge,
			iconStyled,
			labelStyle.Render(labelText+countSuffix),
			descStyle.Render(target.desc))

		b.WriteString(line + "\n")

		// Representative pane samples (width-tier aware, avoid wrapping).
		maxSamples := 0
		switch {
		case m.tier >= layout.TierWide:
			if target.key == "1" {
				maxSamples = 3
			} else {
				maxSamples = 2
			}
		case m.tier >= layout.TierSplit:
			maxSamples = 1
		}

		samples := m.samplePaneTitlesForTargetKey(target.key, maxSamples)
		if len(samples) > 0 {
			sampleText := "e.g. " + strings.Join(samples, ", ")
			sampleIndent := "      "
			maxWidth := boxWidth - 2 - len(sampleIndent)
			if maxWidth < 10 {
				maxWidth = 10
			}
			sampleText = layout.TruncateWidthDefault(sampleText, maxWidth)
			sampleStyle := lipgloss.NewStyle().Foreground(t.Subtext).Italic(true)
			b.WriteString("  " + sampleIndent + sampleStyle.Render(sampleText) + "\n")
		}

		b.WriteString("\n")
	}

	// Divider
	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Surface2), string(t.Surface1)) + "\n\n")

	// Help bar
	b.WriteString("  " + m.renderTargetHelpBar() + "\n")

	// Center the compact target picker so it reads as a floating dialog rather
	// than a block pinned to the top-left of the popup (#204).
	return lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Center, b.String())
}

func (m Model) renderTargetHelpBar() string {
	return m.renderHelpEntries(targetHelpEntries())
}

// viewSelectAgentsPhase renders the granular per-agent multi-select dialog (#205).
func (m Model) viewSelectAgentsPhase() string {
	t := m.theme
	ic := m.icons

	var b strings.Builder

	// Responsive box width, mirroring the target phase.
	layoutMode := styles.GetLayoutMode(m.width)
	var boxWidth int
	switch layoutMode {
	case styles.LayoutUltraWide:
		boxWidth = 80
	case styles.LayoutSpacious:
		boxWidth = 70
	case styles.LayoutDefault:
		boxWidth = 60
	default:
		boxWidth = m.width - 10
		if boxWidth < 40 {
			boxWidth = 40
		}
	}

	b.WriteString("\n")

	titleText := ic.Target + "  Select Agents"
	animatedTitle := styles.Shimmer(titleText, m.animTick, string(t.Blue), string(t.Mauve), string(t.Pink))
	b.WriteString("  " + animatedTitle + "\n")
	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Blue), string(t.Mauve)) + "\n\n")

	// Selected command info (with edited marker).
	dimStyle := lipgloss.NewStyle().Foreground(t.Subtext)
	cmdBadge := lipgloss.NewStyle().
		Background(t.Surface0).
		Foreground(t.Text).
		Padding(0, 1).
		Render(m.selected.Label)
	if m.editDraft != nil {
		editedBadge := lipgloss.NewStyle().Foreground(t.Yellow).Italic(true).Render("(edited)")
		b.WriteString("  " + dimStyle.Render("Sending:") + " " + cmdBadge + " " + editedBadge + "\n\n")
	} else {
		b.WriteString("  " + dimStyle.Render("Sending:") + " " + cmdBadge + "\n\n")
	}

	if len(m.agentPanes) == 0 {
		b.WriteString("  " + dimStyle.Render("No agent panes in this session.") + "\n\n")
		b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Surface2), string(t.Surface1)) + "\n\n")
		b.WriteString("  " + m.renderSelectAgentsHelpBar() + "\n")
		return lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Center, b.String())
	}

	checkStyle := lipgloss.NewStyle().Foreground(t.Green).Bold(true)
	uncheckStyle := lipgloss.NewStyle().Foreground(t.Overlay)
	labelStyle := lipgloss.NewStyle().Foreground(t.Text)
	typeStyle := lipgloss.NewStyle().Foreground(t.Subtext).Italic(true)
	selectedCount := 0

	for i, p := range m.agentPanes {
		checked := m.agentChecked[p.ID]
		if checked {
			selectedCount++
		}

		// Cursor pointer.
		pointer := "  "
		if i == m.agentCursor {
			pointer = styles.Shimmer(ic.Pointer, m.animTick, string(t.Pink), string(t.Mauve)) + " "
		}

		box := uncheckStyle.Render("[ ]")
		if checked {
			box = checkStyle.Render("[x]")
		}

		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = fmt.Sprintf("pane %d", p.Index)
		}
		nameBudget := boxWidth - 20
		if nameBudget < 10 {
			nameBudget = 10
		}
		title = layout.TruncateWidthDefault(title, nameBudget)

		line := fmt.Sprintf("  %s%s  %s %s",
			pointer,
			box,
			labelStyle.Render(title),
			typeStyle.Render("("+p.Type.String()+")"))
		b.WriteString(line + "\n")
	}

	b.WriteString("\n")
	countStyle := lipgloss.NewStyle().Foreground(t.Subtext)
	b.WriteString("  " + countStyle.Render(fmt.Sprintf("%d of %d selected", selectedCount, len(m.agentPanes))) + "\n\n")

	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Surface2), string(t.Surface1)) + "\n\n")
	b.WriteString("  " + m.renderSelectAgentsHelpBar() + "\n")

	return lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Center, b.String())
}

func (m Model) renderSelectAgentsHelpBar() string {
	return m.renderHelpEntries(selectAgentsHelpEntries())
}

// viewEditPhase renders the prompt-editing screen.
func (m Model) viewEditPhase() string {
	t := m.theme
	ic := m.icons

	var b strings.Builder

	boxWidth := m.width - 6
	if boxWidth < 40 {
		boxWidth = 40
	}

	b.WriteString("\n")

	titleText := ic.Save + "  Edit Prompt"
	animatedTitle := styles.Shimmer(titleText, m.animTick, string(t.Yellow), string(t.Peach), string(t.Maroon))
	b.WriteString("  " + animatedTitle + "\n")
	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Yellow), string(t.Peach)) + "\n\n")

	dimStyle := lipgloss.NewStyle().Foreground(t.Subtext)
	cmdBadge := lipgloss.NewStyle().
		Background(t.Surface0).
		Foreground(t.Text).
		Padding(0, 1).
		Render(m.selected.Label)
	b.WriteString("  " + dimStyle.Render("Editing:") + " " + cmdBadge + "\n\n")

	if m.editNotice != "" {
		noticeStyle := lipgloss.NewStyle().Foreground(t.Peach)
		b.WriteString("  " + noticeStyle.Render(ic.Warning+"  "+m.editNotice) + "\n\n")
	}

	b.WriteString("  " + m.editInput.View() + "\n\n")

	b.WriteString("  " + styles.GradientDivider(boxWidth, string(t.Surface2), string(t.Surface1)) + "\n\n")
	b.WriteString("  " + m.renderEditHelpBar() + "\n")

	return b.String()
}

func (m Model) renderEditHelpBar() string {
	return m.renderHelpEntries(editHelpEntries())
}

// Result returns the send result after the program exits
func (m Model) Result() (sent bool, err error) {
	return m.sent, m.err
}
