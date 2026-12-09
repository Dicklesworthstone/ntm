// Package dashboard provides a stunning visual session dashboard
package dashboard

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/list"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/reflow/wordwrap"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/approval"
	"github.com/Dicklesworthstone/ntm/internal/audit"
	"github.com/Dicklesworthstone/ntm/internal/backpressure"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/clipboard"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/cost"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	ntmevents "github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/health"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/integrations/caut"
	"github.com/Dicklesworthstone/ntm/internal/integrations/rano"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/pipeline"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/scanner"
	sessionPkg "github.com/Dicklesworthstone/ntm/internal/session"
	"github.com/Dicklesworthstone/ntm/internal/state"
	status "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/internal/tui/components"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
	"github.com/Dicklesworthstone/ntm/internal/tui/styles"
	synthtui "github.com/Dicklesworthstone/ntm/internal/tui/synthesizer"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
	"github.com/Dicklesworthstone/ntm/internal/util"
	"github.com/Dicklesworthstone/ntm/internal/watcher"
	"github.com/Dicklesworthstone/ntm/internal/workflow"
	"github.com/Dicklesworthstone/ntm/internal/worktrees"
)

func (m *Model) handleWindowSize(msg tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	prevWidth := m.width
	prevTier := m.tier

	width := msg.Width
	height := msg.Height
	if width < 1 {
		width = 1
	}
	if height < 1 {
		height = 1
	}

	m.width = width
	m.height = height
	m.tier = layout.TierForWidthWithHysteresis(width, prevTier)

	m.cycleFocus(0)

	if m.renderer != nil {
		m.initRenderer(m.detailContentWidth())
	}

	if prevWidth != m.width {
		m.renderedOutputCache = make(map[string]string)
		// Update help model width for responsive rendering
		m.helpModel.Width = width - 4
	}

	searchW := int(float64(width) * 0.6)
	searchH := int(float64(height) * 0.6)
	if searchW < 20 {
		searchW = 20
	}
	if searchH < 10 {
		searchH = 10
	}
	m.cassSearch.SetSize(searchW, searchH)

	modesW := m.width - 10
	modesH := m.height - 6
	if modesW < 30 {
		modesW = 30
	}
	if modesH < 10 {
		modesH = 10
	}
	m.ensembleModes.SetSize(modesW, modesH)

	// The spawn wizard's forms ask for the window size on Init and lay out
	// against it, so the overlay must see resizes as well as the new bounds.
	var wizardCmd tea.Cmd
	if m.spawnWizard != nil {
		m.spawnWizard.SetSize(width, height)
		wizardCmd = m.forwardToSpawnWizard(msg)
	}

	m.resizePanelsForLayout()

	if dashboardDebugEnabled(m) {
		contentHeight := contentHeightFor(m.height)
		log.Printf("[dashboard] resize width=%d height=%d contentHeight=%d tier=%s",
			m.width, m.height, contentHeight, tierLabel(m.tier))
		log.Printf("[dashboard] panels %s %s %s %s %s %s %s %s",
			logPanelSize("beads", m.beadsPanel),
			logPanelSize("alerts", m.alertsPanel),
			logPanelSize("metrics", m.metricsPanel),
			logPanelSize("history", m.historyPanel),
			logPanelSize("files", m.filesPanel),
			logPanelSize("timeline", m.timelinePanel),
			logPanelSize("cass", m.cassPanel),
			logPanelSize("spawn", m.spawnPanel),
		)
	}

	if prevTier != m.tier && dashboardDebugEnabled(m) {
		log.Printf("[dashboard] tier transition %s -> %s (width=%d height=%d)",
			tierLabel(prevTier), tierLabel(m.tier), m.width, m.height)
	}

	// Force a full clear + repaint on every resize (#186). In alt-screen mode
	// the renderer's resize repaint only re-emits the new frame's lines; it
	// erases each line to the right and the area below only when the new frame
	// has *fewer* lines. Cells painted by the previous (differently sized) frame
	// that fall outside the new frame's footprint - common when growing the
	// window, or shrinking then growing - are not guaranteed to be erased,
	// leaving stale glyphs ("scrambled" UI). tea.ClearScreen issues a hard
	// EraseEntireScreen before the next render, guaranteeing a clean repaint.
	return *m, tea.Batch(tea.ClearScreen, wizardCmd)
}

func (m Model) subscribeToConfig() tea.Cmd {
	sub := m.configSub
	done := m.configWatcher.doneChan()
	return func() tea.Msg {
		if sub == nil {
			return nil
		}
		select {
		case <-done:
			return nil
		case cfg, ok := <-sub:
			if !ok {
				return nil
			}
			return ConfigReloadMsg{Config: cfg}
		}
	}
}

// applyConfig makes cfg the dashboard's effective configuration: the values
// background fetches consult (rano polling and its interval, Agent Mail,
// model names, compaction recovery) plus theme, icons and help verbosity.
// It runs for the initial load before the program starts and again on every
// ConfigReloadMsg from the file watcher. Until the initial call existed,
// m.cfg stayed nil - and every "enabled unless configured" default applied -
// until the user edited a config file while the dashboard was open (#317).
func (m *Model) applyConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	m.cfg = cfg
	m.helpVerbosity = normalizedHelpVerbosity(cfg.HelpVerbosity)
	// Update theme: the configured name becomes the process-wide fallback so
	// panels built later agree with it; an explicit NTM_THEME still wins.
	theme.SetConfigured(cfg.Theme)
	m.theme = theme.Current()
	// Reload icons (if dependent on config in future, pass cfg)
	m.icons = icons.Current()

	// Follow integrations.rano.poll_interval_ms (default 1000ms).
	if cfg.Integrations.Rano.PollIntervalMs > 0 {
		m.ranoNetworkRefreshInterval = time.Duration(cfg.Integrations.Rano.PollIntervalMs) * time.Millisecond
	}

	// Re-initialize an existing renderer with the new theme colors. Before
	// the deferred startup init has produced one there is nothing to
	// rebuild; that init reads m.theme when it runs, so it picks the
	// configured theme up on its own.
	if m.renderer != nil {
		m.initRenderer(m.detailContentWidth())
	}

	// If help verbosity changed, ensure focused panel remains valid.
	m.cycleFocus(0)
}

func (m Model) tick() tea.Cmd {
	interval := m.getTickInterval()
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return DashboardTickMsg(t)
	})
}

func (m Model) toastHistoryShortcutAvailable() bool {
	if m.focusedPanel == PanelBeads {
		return false
	}
	if m.focusedPanel == PanelSidebar && m.timelinePanel != nil &&
		m.sidebarActivePanelID() == m.timelinePanel.Config().ID {
		return false
	}
	return true
}

// getTickInterval returns the appropriate tick interval based on activity state
func (m Model) getTickInterval() time.Duration {
	baseTick := m.baseTick
	if baseTick == 0 {
		baseTick = 100 * time.Millisecond
	}
	idleTick := m.idleTick
	if idleTick == 0 {
		idleTick = 500 * time.Millisecond
	}

	// Use fast tick during spring-driven animations for smooth motion.
	if (m.toasts != nil && m.toasts.IsAnimating()) ||
		(m.dashboardSprings != nil && m.dashboardSprings.IsAnimating()) ||
		m.localPerfAnimating() {
		// ~60 FPS for smooth spring animation
		return 16 * time.Millisecond
	}

	switch m.activityState {
	case StateIdle:
		return idleTick
	default:
		return baseTick
	}
}

const velocityHistoryLimit = 30

func (m *Model) recordVelocitySnapshot() {
	if m == nil {
		return
	}

	total := 0.0
	byTypeTotals := make(map[string]float64)
	for _, pane := range m.panes {
		ps, ok := m.paneStatus[paneStatusKey(pane)]
		if !ok || ps.TokenVelocity <= 0 {
			continue
		}
		total += ps.TokenVelocity
		byTypeTotals[string(pane.Type)] += ps.TokenVelocity
	}

	m.aggregateVelocityHistory = appendVelocitySample(m.aggregateVelocityHistory, total, velocityHistoryLimit)
	if m.velocityByType == nil {
		m.velocityByType = make(map[string][]float64)
	}

	// Only track agent types that have actual velocity data (avoid allocating for all 9 types).
	// Also append zero samples to types that previously had data but are now idle.
	for key, val := range byTypeTotals {
		m.velocityByType[key] = appendVelocitySample(m.velocityByType[key], val, velocityHistoryLimit)
	}
	for key := range m.velocityByType {
		if _, reported := byTypeTotals[key]; !reported {
			m.velocityByType[key] = appendVelocitySample(m.velocityByType[key], 0, velocityHistoryLimit)
		}
	}
}

// paneTokenVelocity returns the genuine fresh-token rate (tokens/minute) for a
// pane, derived from the change in its token count since the previous sample.
//
// It stashes the latest (count, timestamp) per pane in m.velocityByPaneID and
// compares against the prior sample via tokenVelocityRate. The first observation
// of a pane (or any window where the count did not grow) yields 0, so an idle
// swarm produces a flat ~0 reading and a flat sparkline; the value only climbs
// when fresh tokens actually appear. This replaces the old
// snapshot-size/repaint-age formula that spiked on every redraw at rest.
func (m *Model) paneTokenVelocity(st status.AgentStatus) float64 {
	if m == nil {
		return 0
	}
	if m.velocityByPaneID == nil {
		m.velocityByPaneID = make(map[string]velocitySample)
	}

	now := time.Now()
	tokensNow := statusTokenCount(st)

	// Panes are keyed by ID; without one we cannot persist a prior sample, so we
	// have no window to rate against and must report 0 (never a snapshot spike).
	if st.PaneID == "" {
		return 0
	}

	prev, hasPrev := m.velocityByPaneID[st.PaneID]
	rate := tokenVelocityRate(prev, hasPrev, tokensNow, now)
	m.velocityByPaneID[st.PaneID] = velocitySample{tokens: tokensNow, sampledAt: now}
	return rate
}

func appendVelocitySample(history []float64, sample float64, limit int) []float64 {
	history = append(history, sample)
	if limit > 0 && len(history) > limit {
		history = history[len(history)-limit:]
	}
	return history
}

func (m Model) currentAggregateVelocity() float64 {
	if len(m.aggregateVelocityHistory) > 0 {
		return m.aggregateVelocityHistory[len(m.aggregateVelocityHistory)-1]
	}

	total := 0.0
	for _, ps := range m.paneStatus {
		total += ps.TokenVelocity
	}
	return total
}

func clearPaneHealthDetails(ps PaneStatus) PaneStatus {
	ps.HealthStatus = ""
	ps.HealthIssues = nil
	ps.RestartCount = 0
	ps.UptimeSeconds = 0
	return ps
}

func clearPaneLiveStatus(ps PaneStatus) PaneStatus {
	ps.State = ""
	ps.TokenVelocity = 0
	ps.LocalTokensPerSecond = 0
	ps.LocalTotalTokens = 0
	ps.LocalLastLatency = 0
	ps.LocalAvgLatency = 0
	ps.LocalMemoryBytes = 0
	ps.LocalTPSHistory = nil
	return ps
}

func (m *Model) clearAllPaneHealthDetails() {
	for idx, ps := range m.paneStatus {
		m.paneStatus[idx] = clearPaneHealthDetails(ps)
	}
}

func (m *Model) clearAllPaneLiveStatus() {
	for idx, ps := range m.paneStatus {
		m.paneStatus[idx] = clearPaneLiveStatus(ps)
	}
	m.agentStatuses = make(map[string]status.AgentStatus)
	m.paneObservations = make(map[string]status.PaneObservation)
}

func (m *Model) applyOllamaMemorySnapshot(memory map[string]int64) {
	if len(memory) == 0 {
		m.ollamaModelMemory = nil
	} else {
		m.ollamaModelMemory = make(map[string]int64, len(memory))
		for modelName, bytes := range memory {
			m.ollamaModelMemory[modelName] = bytes
		}
	}

	for _, pane := range m.panes {
		if pane.Type != tmux.AgentOllama {
			continue
		}
		key := paneStatusKey(pane)
		ps := m.paneStatus[key]
		ps.LocalMemoryBytes = 0
		if m.ollamaModelMemory != nil && pane.Variant != "" {
			if mem, ok := m.ollamaModelMemory[pane.Variant]; ok {
				ps.LocalMemoryBytes = mem
			}
		}
		m.paneStatus[key] = ps
	}
}

// fetchHealthStatus performs the health check via bv
func (m Model) fetchHealthStatus() tea.Cmd {
	return func() tea.Msg {
		if !bv.IsInstalled() {
			return HealthCheckMsg{
				Status:  "unavailable",
				Message: "bv not installed",
			}
		}

		result := bv.CheckDrift(m.projectDir)
		var status string
		switch result.Status {
		case bv.DriftOK:
			status = "ok"
		case bv.DriftWarning:
			status = "warning"
		case bv.DriftCritical:
			status = "critical"
		case bv.DriftNoBaseline:
			status = "no_baseline"
		default:
			status = "unknown"
		}

		return HealthCheckMsg{
			Status:  status,
			Message: result.Message,
		}
	}
}

func (m *Model) fetchScanStatusWithContext(ctx context.Context) tea.Cmd {
	gen := m.nextGen(refreshScan)
	projectDir := strings.TrimSpace(m.projectDir)
	if projectDir == "" {
		projectDir = "."
	}
	var baseScannerCfg *config.ScannerConfig
	if m.cfg != nil {
		copied := m.cfg.Scanner
		baseScannerCfg = &copied
	}
	return func() tea.Msg {
		scanCfg, cfgErr := config.LoadProjectScannerConfig(projectDir, baseScannerCfg)
		if cfgErr != nil {
			slog.Warn("dashboard scanner config load failed; using defaults", "dir", projectDir, "error", cfgErr)
			if fallback, fbErr := config.LoadProjectScannerConfig("", baseScannerCfg); fbErr == nil {
				scanCfg = fallback
			} else {
				scanCfg = baseScannerCfg
			}
		}
		if !scanner.IsAvailableWithConfig(scanCfg) {
			return ScanStatusMsg{Status: "unavailable", Gen: gen}
		}

		if ctx == nil {
			ctx = context.Background()
		}

		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		opts := scanner.ScanOptions{
			DiffOnly: true,
			Timeout:  15 * time.Second,
		}
		if scanCfg != nil {
			langs, excludes, policyErr := scanCfg.ResolveScanLanguages(opts.Languages, opts.ExcludeLanguages)
			if errors.Is(policyErr, config.ErrAllScanLanguagesDisabled) {
				// Policy disabled every language, so no scan ran: there is
				// no result, which is not a clean tree.
				return ScanStatusMsg{Status: "unavailable", Gen: gen}
			}
			if policyErr != nil {
				return ScanStatusMsg{Status: "error", Err: policyErr, Gen: gen}
			}
			opts.Languages = langs
			opts.ExcludeLanguages = excludes
		}

		start := time.Now()
		result, err := scanner.QuickScanWithConfig(ctx, projectDir, opts, scanCfg)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				if errors.Is(ctxErr, context.Canceled) {
					return ScanStatusMsg{Err: ctxErr, Gen: gen}
				}
				return ScanStatusMsg{Status: "error", Err: ctxErr, Gen: gen}
			}
			if errors.Is(err, context.Canceled) {
				return ScanStatusMsg{Err: err, Gen: gen}
			}
			return ScanStatusMsg{Status: "error", Err: err, Gen: gen}
		}
		if result == nil {
			return ScanStatusMsg{Status: "unavailable", Gen: gen}
		}

		status := "clean"
		switch {
		case result.Totals.Critical > 0:
			status = "critical"
		case result.Totals.Warning > 0:
			status = "warning"
		}

		dur := result.Duration
		if dur == 0 {
			dur = time.Since(start)
		}

		return ScanStatusMsg{
			Status:   status,
			Totals:   result.Totals,
			Duration: dur,
			Gen:      gen,
		}
	}
}

// ranoNetworkWindow is how far back the network panel counts recorded connections.
const ranoNetworkWindow = 5 * time.Minute

// fetchRanoNetworkStats reads per-agent connection activity from rano's
// observer database (best-effort). A missing database or failed export is
// surfaced as the panel's error, never shown as zero traffic.
func (m *Model) fetchRanoNetworkStats() tea.Cmd {
	gen := m.nextGen(refreshRanoNetwork)
	cfg := m.cfg
	session := m.session

	return func() tea.Msg {
		data := panels.RanoNetworkPanelData{
			Loaded: true,
			Window: ranoNetworkWindow,
		}

		enabled := true
		pollInterval := 1 * time.Second
		database := config.DefaultRanoConfig().SQLitePath
		if cfg != nil {
			enabled = cfg.Integrations.Rano.Enabled
			if cfg.Integrations.Rano.PollIntervalMs > 0 {
				pollInterval = time.Duration(cfg.Integrations.Rano.PollIntervalMs) * time.Millisecond
			}
			database = cfg.Integrations.Rano.SQLitePath
		}
		data.Enabled = enabled
		data.PollInterval = pollInterval

		if !enabled {
			return RanoNetworkUpdateMsg{Data: data, Gen: gen}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		adapter := tools.NewRanoAdapter()
		adapter.SetDatabase(database)
		availability, err := adapter.GetAvailability(ctx)
		if err != nil {
			data.Error = err
			return RanoNetworkUpdateMsg{Data: data, Gen: gen}
		}

		if availability != nil {
			data.Available = availability.Available && availability.Compatible && availability.Operational && availability.CanReadProc
			if availability.Version.Raw != "" {
				data.Version = availability.Version.String()
			}
		}

		if !data.Available {
			return RanoNetworkUpdateMsg{Data: data, Gen: gen}
		}

		// Refresh PID mapping so we can attribute process stats to panes/agents.
		pidMap := rano.NewPIDMap(session)
		if err := pidMap.RefreshContext(ctx); err != nil {
			data.Error = err
			return RanoNetworkUpdateMsg{Data: data, Gen: gen}
		}

		allStats, err := adapter.GetAllProcessStatsWithWindow(ctx, ranoNetworkWindow.String())
		if err != nil {
			data.Error = err
			return RanoNetworkUpdateMsg{Data: data, Gen: gen}
		}

		panes, total := robot.AggregateRanoStats(allStats, pidMap.GetPaneForPID, func(identity *rano.PaneIdentity) bool {
			return identity.AgentType != "" && identity.AgentType != tmux.AgentUser && identity.AgentType != tmux.AgentUnknown
		})
		data.Rows = ranoNetworkRows(panes)
		data.TotalConnections = total.ConnectionCount

		return RanoNetworkUpdateMsg{Data: data, Gen: gen}
	}
}

// ranoNetworkRows converts robot pane aggregates into panel rows, ordered by
// label then pane identity (the panel still prioritizes recency in View).
func ranoNetworkRows(panes map[string]robot.RanoPaneStats) []panels.RanoNetworkRow {
	keys := make([]string, 0, len(panes))
	for key := range panes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	rows := make([]panels.RanoNetworkRow, 0, len(panes))
	for _, key := range keys {
		pane := panes[key]
		label := pane.PaneTitle
		if label == "" {
			label = key
		}
		row := panels.RanoNetworkRow{
			Label:       label,
			AgentType:   pane.AgentType,
			Connections: pane.ConnectionCount,
		}
		if at, err := time.Parse(time.RFC3339Nano, pane.LastConnection); err == nil {
			row.LastConnection = at
		}
		if len(pane.Providers) > 0 {
			row.Providers = make(map[string]int, len(pane.Providers))
			for provider, agg := range pane.Providers {
				row.Providers[provider] = agg.Connections
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Label < rows[j].Label })
	return rows
}

// fetchRCHStatus fetches the current RCH status.
func (m *Model) fetchRCHStatus() tea.Cmd {
	gen := m.nextGen(refreshRCH)
	cfg := m.cfg

	return func() tea.Msg {
		data := panels.RCHPanelData{
			Loaded: true,
		}

		enabled := true
		if cfg != nil {
			enabled = cfg.Integrations.RCH.Enabled
		}
		data.Enabled = enabled

		if !enabled {
			return RCHStatusUpdateMsg{Data: data, Gen: gen}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		adapter := tools.NewRCHAdapter()
		availability, err := adapter.GetAvailability(ctx)
		if err != nil {
			data.Error = err
			return RCHStatusUpdateMsg{Data: data, Gen: gen}
		}

		if availability != nil {
			data.Available = availability.Available && availability.Compatible
			if availability.Version.Raw != "" {
				data.Version = availability.Version.String()
			}
		}

		if !data.Available {
			return RCHStatusUpdateMsg{Data: data, Gen: gen}
		}

		status, err := adapter.GetStatus(ctx)
		if err != nil {
			data.Error = err
			return RCHStatusUpdateMsg{Data: data, Gen: gen}
		}
		data.Status = status

		return RCHStatusUpdateMsg{Data: data, Gen: gen}
	}
}

// fetchDCGStatus fetches the current DCG status
func (m *Model) fetchDCGStatus() tea.Cmd {
	gen := m.nextGen(refreshDCG)
	cfg := m.cfg

	return func() tea.Msg {
		// Check if DCG is enabled in config
		enabled := false
		if cfg != nil {
			enabled = cfg.Integrations.DCG.Enabled
		}

		// Get availability from the DCG adapter
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		adapter := tools.NewDCGAdapter()
		availability, err := adapter.GetAvailability(ctx)

		msg := DCGStatusUpdateMsg{
			Enabled: enabled,
			Gen:     gen,
		}

		if err != nil {
			msg.Err = err
			return msg
		}

		if availability != nil {
			msg.Available = availability.Available && availability.Compatible
			if availability.Version.Major > 0 || availability.Version.Minor > 0 || availability.Version.Patch > 0 {
				msg.Version = availability.Version.String()
			}
		}

		// Blocked count is not yet available from the audit log.
		// When bv --robot-triage provides blocked_count in quick_ref,
		// wire it here via the bv client.

		return msg
	}
}

// fetchPendingRotations fetches pending rotation confirmations for the session
func (m *Model) fetchPendingRotations() tea.Cmd {
	gen := m.nextGen(refreshPendingRotations)
	session := m.session
	return func() tea.Msg {
		pending, err := ctxmon.GetPendingRotationsForSession(session)
		return PendingRotationsUpdateMsg{
			Pending: pending,
			Err:     err,
			Gen:     gen,
		}
	}
}

func (m *Model) newAgentMailClient(projectKey string) *agentmail.Client {
	if projectKey == "" {
		return nil
	}
	var opts []agentmail.Option
	opts = append(opts, agentmail.WithProjectKey(projectKey))
	if m.cfg != nil {
		if !m.cfg.AgentMail.Enabled {
			return nil
		}
		opts = append(opts, agentmail.ConfigOptions(m.cfg.AgentMail.URL, m.cfg.AgentMail.Token)...)
	}
	return agentmail.NewClient(opts...)
}

func resolveAgentMailProjectKey(sessionName, projectDir string) string {
	projectKey := util.BestProjectDir(projectDir, util.ResolveProjectDir(""))
	if strings.TrimSpace(sessionName) == "" {
		return projectKey
	}

	if registry, err := agentmail.LoadBestSessionAgentRegistry(sessionName, projectKey); err == nil && registry != nil {
		projectKey = util.BestProjectDir(projectKey, registry.ProjectKey)
	}
	if info, err := agentmail.LoadBestSessionAgent(sessionName, projectKey); err == nil && info != nil {
		projectKey = util.BestProjectDir(projectKey, info.ProjectKey)
	}

	return projectKey
}

// fetchAgentMailStatus fetches Agent Mail data (locks, connection status)
func (m *Model) fetchAgentMailStatus() tea.Cmd {
	gen := m.nextGen(refreshAgentMail)
	projectKey := resolveAgentMailProjectKey(m.session, m.projectDir)
	return func() tea.Msg {
		if projectKey == "" {
			return AgentMailUpdateMsg{Available: false, Gen: gen}
		}

		client := m.newAgentMailClient(projectKey)
		if client == nil {
			return AgentMailUpdateMsg{Available: false, Gen: gen}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Check availability via HTTP
		if !client.IsAvailable() {
			// Fallback: check if archive directory exists
			// This detects Agent Mail running via MCP stdio protocol (not HTTP)
			archiveFound := agentmail.HasArchiveForProject(projectKey)
			return AgentMailUpdateMsg{
				Available:    false,
				ArchiveFound: archiveFound,
				Gen:          gen,
			}
		}

		// Ensure project exists
		_, err := client.EnsureProject(ctx, projectKey)
		if err != nil {
			return AgentMailUpdateMsg{Available: true, Connected: false, Gen: gen}
		}

		// Fetch file reservations
		var lockInfo []AgentMailLockInfo
		reservations, err := client.ListReservations(ctx, projectKey, "", true)
		if err == nil {
			for _, r := range reservations {
				expiresIn := ""
				if !r.ExpiresTS.IsZero() {
					remaining := time.Until(r.ExpiresTS.Time)
					if remaining > 0 {
						if remaining < time.Minute {
							expiresIn = fmt.Sprintf("%ds", int(remaining.Seconds()))
						} else if remaining < time.Hour {
							expiresIn = fmt.Sprintf("%dm", int(remaining.Minutes()))
						} else {
							expiresIn = fmt.Sprintf("%dh%dm", int(remaining.Hours()), int(remaining.Minutes())%60)
						}
					} else {
						expiresIn = "expired"
					}
				}
				lockInfo = append(lockInfo, AgentMailLockInfo{
					PathPattern: r.PathPattern,
					AgentName:   r.AgentName,
					Exclusive:   r.Exclusive,
					ExpiresIn:   expiresIn,
				})
			}
		}

		return AgentMailUpdateMsg{
			Available: true,
			Connected: true,
			Locks:     len(lockInfo),
			LockInfo:  lockInfo,
			Gen:       gen,
		}
	}
}

// fetchAgentMailInboxes polls inbox summaries for all registered agents in this session.
func (m *Model) fetchAgentMailInboxes() tea.Cmd {
	gen := m.nextGen(refreshAgentMailInbox)
	projectKey := resolveAgentMailProjectKey(m.session, m.projectDir)
	sessionName := m.session
	panes := append([]tmux.Pane(nil), m.panes...)

	return func() tea.Msg {
		if projectKey == "" || sessionName == "" {
			return AgentMailInboxSummaryMsg{Gen: gen}
		}

		client := m.newAgentMailClient(projectKey)
		if client == nil || !client.IsAvailable() {
			return AgentMailInboxSummaryMsg{Gen: gen}
		}

		registry, err := agentmail.LoadBestSessionAgentRegistry(sessionName, projectKey)
		if err != nil {
			return AgentMailInboxSummaryMsg{Err: err, Gen: gen}
		}
		if registry == nil {
			return AgentMailInboxSummaryMsg{ProjectKey: projectKey, AgentMap: map[string]string{}, Gen: gen}
		}

		agentMap := make(map[string]string)
		for _, pane := range panes {
			if pane.Type == tmux.AgentUser {
				continue
			}
			if name, ok := registry.GetAgent(pane.Title, pane.ID); ok {
				agentMap[pane.ID] = name
			}
		}

		if len(agentMap) == 0 {
			return AgentMailInboxSummaryMsg{ProjectKey: projectKey, AgentMap: agentMap, Gen: gen}
		}

		type job struct {
			paneID    string
			agentName string
		}
		type result struct {
			paneID string
			inbox  []agentmail.InboxMessage
			err    error
		}

		inboxes := make(map[string][]agentmail.InboxMessage, len(agentMap))
		var firstErr error
		var mu sync.Mutex
		jobs := make(chan job)
		results := make(chan result, len(agentMap))
		workerCount := 4
		if len(agentMap) < workerCount {
			workerCount = len(agentMap)
		}

		var wg sync.WaitGroup
		for i := 0; i < workerCount; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobs {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					msgs, err := client.FetchInbox(ctx, agentmail.FetchInboxOptions{
						ProjectKey:    projectKey,
						AgentName:     j.agentName,
						UrgentOnly:    false,
						Limit:         5,
						IncludeBodies: false,
					})
					cancel()
					results <- result{paneID: j.paneID, inbox: msgs, err: err}
				}
			}()
		}

		go func() {
			for paneID, agentName := range agentMap {
				jobs <- job{paneID: paneID, agentName: agentName}
			}
			close(jobs)
			wg.Wait()
			close(results)
		}()

		var inboxErrors map[string]error
		for res := range results {
			if res.err != nil {
				if firstErr == nil {
					firstErr = res.err
				}
				if inboxErrors == nil {
					inboxErrors = make(map[string]error)
				}
				inboxErrors[res.paneID] = res.err
				continue
			}
			mu.Lock()
			inboxes[res.paneID] = res.inbox
			mu.Unlock()
		}

		return AgentMailInboxSummaryMsg{
			ProjectKey:  projectKey,
			Inboxes:     inboxes,
			InboxErrors: inboxErrors,
			AgentMap:    agentMap,
			Err:         firstErr,
			Gen:         gen,
		}
	}
}

// Drop old delivery IDs only for inboxes successfully read in this sweep.
// Omitted recipients may still have unchanged actionable mail when they return.
func (m *Model) pruneMailDeliveries(project string, summary AgentMailInboxSummaryMsg) {
	if len(m.seenMailDeliveries) <= 1024 || len(summary.Inboxes) == 0 {
		return
	}
	observed := make(map[string]map[int]struct{}, len(summary.Inboxes))
	for paneID, inbox := range summary.Inboxes {
		recipient := strings.ToLower(summary.AgentMap[paneID])
		if recipient == "" {
			continue
		}
		ids := observed[recipient]
		if ids == nil {
			ids = make(map[int]struct{}, len(inbox))
			observed[recipient] = ids
		}
		for _, message := range inbox {
			ids[message.ID] = struct{}{}
		}
	}
	for delivery := range m.seenMailDeliveries {
		if ids, ok := observed[delivery.recipient]; ok && delivery.project == project {
			if _, present := ids[delivery.id]; !present {
				delete(m.seenMailDeliveries, delivery)
			}
		}
	}
}

// fetchAgentMailInboxDetails fetches message bodies for a single agent.
func (m *Model) fetchAgentMailInboxDetails(pane tmux.Pane) tea.Cmd {
	gen := m.nextGen(refreshAgentMailInboxDetail)
	projectKey := resolveAgentMailProjectKey(m.session, m.projectDir)
	sessionName := m.session
	paneID := pane.ID
	paneTitle := pane.Title

	return func() tea.Msg {
		if projectKey == "" || sessionName == "" {
			return AgentMailInboxDetailMsg{PaneID: paneID, Skipped: true, Gen: gen}
		}

		client := m.newAgentMailClient(projectKey)
		if client == nil || !client.IsAvailable() {
			return AgentMailInboxDetailMsg{PaneID: paneID, Skipped: true, Gen: gen}
		}

		registry, err := agentmail.LoadBestSessionAgentRegistry(sessionName, projectKey)
		if err != nil {
			return AgentMailInboxDetailMsg{PaneID: paneID, Err: err, Gen: gen}
		}
		if registry == nil {
			return AgentMailInboxDetailMsg{PaneID: paneID, Skipped: true, Gen: gen}
		}

		agentName, ok := registry.GetAgent(paneTitle, paneID)
		if !ok {
			return AgentMailInboxDetailMsg{PaneID: paneID, Skipped: true, Gen: gen}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		msgs, err := client.FetchInbox(ctx, agentmail.FetchInboxOptions{
			ProjectKey:    projectKey,
			AgentName:     agentName,
			UrgentOnly:    false,
			Limit:         5,
			IncludeBodies: true,
		})
		cancel()

		return AgentMailInboxDetailMsg{
			PaneID:   paneID,
			Messages: msgs,
			Err:      err,
			Gen:      gen,
		}
	}
}

func cloneInboxMessages(msgs []agentmail.InboxMessage) []agentmail.InboxMessage {
	return append([]agentmail.InboxMessage(nil), msgs...)
}

func (m *Model) hydrateInboxBodies(msgs []agentmail.InboxMessage) []agentmail.InboxMessage {
	hydrated := cloneInboxMessages(msgs)
	for i := range hydrated {
		if m.agentMailInboxBodyKnown[hydrated[i].ID] {
			hydrated[i].BodyMD = m.agentMailInboxBodyCache[hydrated[i].ID]
		}
	}
	return hydrated
}

func mergeInboxBodies(base, detail []agentmail.InboxMessage) []agentmail.InboxMessage {
	if len(base) == 0 {
		return nil
	}
	if len(detail) == 0 {
		return cloneInboxMessages(base)
	}

	detailByID := make(map[int]string, len(detail))
	for _, msg := range detail {
		detailByID[msg.ID] = msg.BodyMD
	}

	merged := cloneInboxMessages(base)
	for i := range merged {
		if body, ok := detailByID[merged[i].ID]; ok {
			merged[i].BodyMD = body
		}
	}

	return merged
}

func (m *Model) rememberInboxBodies(msgs []agentmail.InboxMessage) {
	for _, msg := range msgs {
		m.agentMailInboxBodyKnown[msg.ID] = true
		m.agentMailInboxBodyCache[msg.ID] = msg.BodyMD
	}
}

func (m *Model) selectedPaneInboxDetailCmd() tea.Cmd {
	if !m.showInboxDetails || m.cursor < 0 || m.cursor >= len(m.panes) {
		return nil
	}

	pane := m.panes[m.cursor]
	msgs := m.agentMailInbox[pane.ID]
	if len(msgs) == 0 {
		return nil
	}

	for _, msg := range msgs {
		if !m.agentMailInboxBodyKnown[msg.ID] {
			return m.fetchAgentMailInboxDetails(pane)
		}
	}

	return nil
}

func renderInboxBodyPreview(body string, width int) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	if width < 12 {
		width = 12
	}
	wrapped := wordwrap.String(trimmed, width)
	return strings.TrimRight(truncateToHeight(wrapped, 3), "\n")
}

// fetchCheckpointStatus fetches checkpoint status for the session
func (m *Model) fetchCheckpointStatus() tea.Cmd {
	gen := m.nextGen(refreshCheckpoint)
	session := m.session
	return func() tea.Msg {
		storage := checkpoint.NewStorage()
		checkpoints, err := storage.List(session)
		if err != nil {
			return CheckpointUpdateMsg{
				Status: "none",
				Err:    err,
				Gen:    gen,
			}
		}

		if len(checkpoints) == 0 {
			return CheckpointUpdateMsg{
				Count:  0,
				Status: "none",
				Gen:    gen,
			}
		}

		// Latest is first (sorted by creation time, newest first)
		latest := checkpoints[0]
		age := latest.Age()

		// Determine status based on age
		var status string
		switch {
		case age < 30*time.Minute:
			status = "recent"
		case age < 1*time.Hour:
			status = "stale"
		default:
			status = "old"
		}

		return CheckpointUpdateMsg{
			Count:     len(checkpoints),
			Latest:    latest,
			LatestAge: age,
			Status:    status,
			Gen:       gen,
		}
	}
}

// createCheckpointCmd creates a new checkpoint for the session
func (m Model) createCheckpointCmd() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		capturer := checkpoint.NewCapturer()
		cp, err := capturer.Create(session, "dashboard")
		if err != nil {
			return CheckpointCreatedMsg{Err: err}
		}
		return CheckpointCreatedMsg{Checkpoint: cp}
	}
}

// RotationConfirmResultMsg is sent after a rotation confirmation action completes.
type RotationConfirmResultMsg struct {
	AgentID string
	Action  ctxmon.ConfirmAction
	Success bool
	Message string
	Err     error
}

// executeRotationConfirmAction executes a rotation confirmation action.
func (m Model) executeRotationConfirmAction(agentID string, action ctxmon.ConfirmAction) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		result := ctxmon.ConfirmPendingRotationContext(ctx, agentID, action, 30, false, m.cfg)
		message := result.Error
		if result.Success {
			message = fmt.Sprintf("%s completed for %s", action, agentID)
		}

		return RotationConfirmResultMsg{
			AgentID: agentID,
			Action:  action,
			Success: result.Success,
			Message: message,
		}
	}
}

// Helper struct to carry output data
type PaneOutputData struct {
	PaneID       string
	PaneIndex    int
	LastActivity time.Time
	Output       string
	AgentType    string
	Observation  status.PaneObservation
}

type SessionDataWithOutputMsg struct {
	Panes             []tmux.Pane
	Outputs           []PaneOutputData
	Duration          time.Duration
	NextCaptureCursor int
	MetadataOnly      bool
	FocusedOnly       bool
	Err               error
	Gen               uint64
}

type sidebarPanelRef struct {
	id    string
	panel panels.Panel
}

func (m Model) sidebarInteractivePanels() []sidebarPanelRef {
	refs := make([]sidebarPanelRef, 0, 6)

	if m.rotationConfirmPanel != nil && (m.rotationConfirmPanel.HasPending() || m.rotationConfirmPanel.HasError()) {
		refs = append(refs, sidebarPanelRef{
			id:    m.rotationConfirmPanel.Config().ID,
			panel: m.rotationConfirmPanel,
		})
	}
	if m.metricsPanel != nil && (m.metricsError != nil || hasMetricsData(m.metricsData)) {
		refs = append(refs, sidebarPanelRef{
			id:    m.metricsPanel.Config().ID,
			panel: m.metricsPanel,
		})
	}
	if m.historyPanel != nil && (len(m.cmdHistory) > 0 || m.historyError != nil) {
		refs = append(refs, sidebarPanelRef{
			id:    m.historyPanel.Config().ID,
			panel: m.historyPanel,
		})
	}
	if m.filesPanel != nil && (len(m.fileChanges) > 0 || m.fileChangesError != nil) {
		refs = append(refs, sidebarPanelRef{
			id:    m.filesPanel.Config().ID,
			panel: m.filesPanel,
		})
	}
	if m.cassPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.cassPanel.Config().ID,
			panel: m.cassPanel,
		})
	}
	// C6-wire panels join focus cycling only while toggled visible.
	// [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
	if m.showWorkflowPanel && m.workflowPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.workflowPanel.Config().ID,
			panel: m.workflowPanel,
		})
	}
	if m.showQuotaPanel && m.quotaPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.quotaPanel.Config().ID,
			panel: m.quotaPanel,
		})
	}
	if m.showRateLimitPanel && m.rateLimitPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.rateLimitPanel.Config().ID,
			panel: m.rateLimitPanel,
		})
	}
	if m.showAccountsPanel && m.accountsPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.accountsPanel.Config().ID,
			panel: m.accountsPanel,
		})
	}
	// Operational dashboard panels join focus cycling while toggled visible.
	// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]
	if m.showPipelinesPanel && m.pipelinesPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.pipelinesPanel.Config().ID,
			panel: m.pipelinesPanel,
		})
	}
	if m.showApprovalsPanel && m.approvalsPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.approvalsPanel.Config().ID,
			panel: m.approvalsPanel,
		})
	}
	if m.showWorktreesPanel && m.worktreesPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.worktreesPanel.Config().ID,
			panel: m.worktreesPanel,
		})
	}
	if m.showMailInboxPanel && m.mailInboxPanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.mailInboxPanel.Config().ID,
			panel: m.mailInboxPanel,
		})
	}
	if m.timelinePanel != nil {
		refs = append(refs, sidebarPanelRef{
			id:    m.timelinePanel.Config().ID,
			panel: m.timelinePanel,
		})
	}

	return refs
}

func (m Model) sidebarActivePanelID() string {
	refs := m.sidebarInteractivePanels()
	if len(refs) == 0 {
		return ""
	}
	for _, ref := range refs {
		if ref.id == m.sidebarActivePanel {
			return ref.id
		}
	}
	return refs[0].id
}

func (m Model) sidebarActivePanelRef() (sidebarPanelRef, bool) {
	activeID := m.sidebarActivePanelID()
	if activeID == "" {
		return sidebarPanelRef{}, false
	}
	for _, ref := range m.sidebarInteractivePanels() {
		if ref.id == activeID {
			return ref, true
		}
	}
	return sidebarPanelRef{}, false
}

func (m *Model) cycleSidebarActivePanel(dir int) bool {
	refs := m.sidebarInteractivePanels()
	if len(refs) == 0 {
		m.sidebarActivePanel = ""
		return false
	}
	if dir == 0 {
		m.sidebarActivePanel = m.sidebarActivePanelID()
		return false
	}
	if len(refs) == 1 {
		m.sidebarActivePanel = refs[0].id
		return false
	}

	currentID := m.sidebarActivePanelID()
	currentIndex := 0
	for i, ref := range refs {
		if ref.id == currentID {
			currentIndex = i
			break
		}
	}

	nextIndex := (currentIndex + dir + len(refs)) % len(refs)
	m.sidebarActivePanel = refs[nextIndex].id
	return true
}

func sidebarPanelMatchesKey(msg tea.KeyMsg, ref sidebarPanelRef) bool {
	for _, kb := range ref.panel.Keybindings() {
		if key.Matches(msg, kb.Key) {
			return true
		}
	}
	return false
}

func (m *Model) activateSidebarPanelForKey(msg tea.KeyMsg) bool {
	refs := m.sidebarInteractivePanels()
	if len(refs) == 0 {
		m.sidebarActivePanel = ""
		return false
	}

	currentID := m.sidebarActivePanelID()
	for _, ref := range refs {
		if ref.id == currentID && sidebarPanelMatchesKey(msg, ref) {
			return false
		}
	}

	var matches []string
	for _, ref := range refs {
		if sidebarPanelMatchesKey(msg, ref) {
			matches = append(matches, ref.id)
		}
	}

	if len(matches) == 1 && matches[0] != currentID {
		m.sidebarActivePanel = matches[0]
		return true
	}

	return false
}

func (m *Model) syncSidebarPanelFocusState() {
	var activePanel panels.Panel
	if m.focusedPanel == PanelSidebar {
		if ref, ok := m.sidebarActivePanelRef(); ok {
			m.sidebarActivePanel = ref.id
			activePanel = ref.panel
		}
	} else if m.focusedPanel == PanelHistory && m.historyPanel != nil {
		activePanel = m.historyPanel
	}

	syncPanel := func(p panels.Panel) {
		if p == activePanel {
			p.Focus()
			return
		}
		p.Blur()
	}

	if m.rotationConfirmPanel != nil {
		syncPanel(m.rotationConfirmPanel)
	}
	if m.ranoNetworkPanel != nil {
		syncPanel(m.ranoNetworkPanel)
	}
	if m.rchPanel != nil {
		syncPanel(m.rchPanel)
	}
	if m.costPanel != nil {
		syncPanel(m.costPanel)
	}
	if m.metricsPanel != nil {
		syncPanel(m.metricsPanel)
	}
	if m.historyPanel != nil {
		syncPanel(m.historyPanel)
	}
	if m.filesPanel != nil {
		syncPanel(m.filesPanel)
	}
	if m.cassPanel != nil {
		syncPanel(m.cassPanel)
	}
	if m.workflowPanel != nil {
		syncPanel(m.workflowPanel)
	}
	if m.quotaPanel != nil {
		syncPanel(m.quotaPanel)
	}
	if m.rateLimitPanel != nil {
		syncPanel(m.rateLimitPanel)
	}
	if m.accountsPanel != nil {
		syncPanel(m.accountsPanel)
	}
	if m.pipelinesPanel != nil {
		syncPanel(m.pipelinesPanel)
	}
	if m.approvalsPanel != nil {
		syncPanel(m.approvalsPanel)
	}
	if m.worktreesPanel != nil {
		syncPanel(m.worktreesPanel)
	}
	if m.mailInboxPanel != nil {
		syncPanel(m.mailInboxPanel)
	}
	if m.timelinePanel != nil {
		syncPanel(m.timelinePanel)
	}
}

func (m *Model) fetchSessionDataWithOutputs() tea.Cmd {
	return m.fetchSessionDataWithOutputsCtx(context.Background())
}

func (m Model) fetchWorkflowState() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		store, err := workflow.DefaultStateStore()
		if err != nil {
			return WorkflowStateMsg{Err: err}
		}
		state, err := store.Load(session)
		return WorkflowStateMsg{State: state, Err: err}
	}
}

// C6-wire panel data fetchers. [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
// Package-level indirection follows the dashboardRunAddAgents pattern so tests
// can substitute deterministic fixtures without touching tmux/caut/caam.

// dashboardQuotaRefreshTimeout bounds the caut read a quota-panel refresh may
// trigger; the fetch runs off the UI loop.
const dashboardQuotaRefreshTimeout = 25 * time.Second

var dashboardFetchQuotaData = func() panels.QuotaData {
	poller := caut.GetGlobalPoller()
	ctx, cancel := context.WithTimeout(context.Background(), dashboardQuotaRefreshTimeout)
	defer cancel()
	poller.RefreshIfStale(ctx, caut.MaxAge)
	cache := poller.GetCache()
	if cache == nil {
		return panels.QuotaData{Available: false}
	}
	quotaStatus := cache.GetStatus()
	usages := cache.GetAllUsage()
	_, err := cache.GetLastError()
	return panels.QuotaData{
		Status:    quotaStatus,
		Usages:    usages,
		Providers: cache.GetProviderDetails(),
		Available: quotaStatus != nil || len(usages) > 0,
		Error:     err,
	}
}

var dashboardFetchOAuthHealth = func(session string) ([]robot.AgentOAuthHealth, error) {
	out, err := robot.GetHealthOAuth(session)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, nil
	}
	if !out.Success {
		return nil, fmt.Errorf("oauth health unavailable: %s", out.Error)
	}
	return out.Agents, nil
}

var dashboardFetchAccountsStatus = func(ctx context.Context) (*tools.CAAMStatus, error) {
	return tools.NewCAAMAdapter().GetStatus(ctx)
}

// fetchQuotaStatus reads caut usage data from the global poller cache.
func (m Model) fetchQuotaStatus() tea.Cmd {
	return func() tea.Msg {
		return QuotaStatusMsg{Data: dashboardFetchQuotaData()}
	}
}

// fetchOAuthHealth collects per-agent OAuth/rate-limit health for the session.
func (m Model) fetchOAuthHealth() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		agents, err := dashboardFetchOAuthHealth(session)
		return OAuthHealthMsg{Agents: agents, Err: err}
	}
}

// fetchAccountsStatus queries CAAM for account/rotation status.
func (m Model) fetchAccountsStatus() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		caamStatus, err := dashboardFetchAccountsStatus(ctx)
		if err != nil {
			return AccountsStatusMsg{Data: panels.AccountsData{Available: false, Error: err}}
		}
		return AccountsStatusMsg{Data: panels.AccountsData{
			Status:    caamStatus,
			Available: caamStatus != nil && caamStatus.Available,
		}}
	}
}

// Operational panel data fetchers and action executors.
// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]

var dashboardFetchPipelinesData = func(projectDir string) panels.PipelinesData {
	runs, warnings, err := pipeline.ListPipelineSnapshots(projectDir)
	return panels.PipelinesData{
		Runs:     runs,
		Warnings: warnings,
		Error:    err,
	}
}

var dashboardCancelPipeline = func(ctx context.Context, projectDir, runID string) error {
	return pipeline.RequestRunCancellation(ctx, projectDir, runID)
}

var dashboardFetchApprovalsData = func() panels.ApprovalsData {
	store, err := state.Open("")
	if err != nil {
		return panels.ApprovalsData{Available: false, Error: err}
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		return panels.ApprovalsData{Available: false, Error: err}
	}
	pending, err := store.ListPendingApprovals()
	if err != nil {
		return panels.ApprovalsData{Available: true, Error: err}
	}
	return panels.ApprovalsData{
		Pending:   pending,
		Available: true,
	}
}

var dashboardDecideApproval = func(ctx context.Context, approvalID string, approve bool, approver string) error {
	store, err := state.Open("")
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		return err
	}
	engine := approval.New(store, nil, nil, approval.DefaultConfig())
	if approve {
		if err := engine.Approve(ctx, approvalID, approver); err != nil {
			return err
		}
	} else {
		if err := engine.Deny(ctx, approvalID, approver, "denied via dashboard"); err != nil {
			return err
		}
	}

	if appr, checkErr := engine.Check(ctx, approvalID); checkErr == nil && appr != nil {
		actorID := strings.TrimSpace(approver)
		if actorID == "" {
			actorID = "unknown"
		}
		eventType := "approval.denied"
		auditAction := "approval.deny"
		summary := fmt.Sprintf("denied %s on %s", appr.Action, appr.Resource)
		reason := appr.DeniedReason
		if approve {
			eventType = "approval.approved"
			auditAction = "approval.approve"
			summary = fmt.Sprintf("approved %s on %s", appr.Action, appr.Resource)
			reason = appr.Reason
		}
		_ = store.UpsertAuditActor(&state.AuditActor{
			ActorType:    "user",
			ActorID:      actorID,
			DisplayName:  actorID,
			KnownOrigins: `["dashboard"]`,
		})
		_, _ = store.RecordAuditEvent(&state.AuditEvent{
			ActorType:     "user",
			ActorID:       actorID,
			ActorOrigin:   "dashboard",
			CorrelationID: appr.CorrelationID,
			Category:      "actuation",
			EventType:     eventType,
			Severity:      state.SeverityInfo,
			EntityType:    "approval",
			EntityID:      appr.ID,
			PreviousState: string(state.ApprovalPending),
			NewState:      string(appr.Status),
			ChangeSummary: summary,
			Reason:        reason,
			Evidence: state.EncodeJSON(map[string]interface{}{
				"action":       appr.Action,
				"resource":     appr.Resource,
				"requested_by": appr.RequestedBy,
				"requires_slb": appr.RequiresSLB,
			}),
		})
		_ = audit.LogEvent("", audit.EventTypeStateChange, audit.ActorUser, auditAction, map[string]interface{}{
			"approval_id":  approvalID,
			"action":       appr.Action,
			"resource":     appr.Resource,
			"requested_by": appr.RequestedBy,
			"decided_by":   actorID,
			"origin":       "dashboard",
			"requires_slb": appr.RequiresSLB,
			"reason":       reason,
		}, nil)
	}
	return nil
}

var dashboardFetchWorktreesCheckpointsData = func(ctx context.Context, projectDir, session string) panels.WorktreesCheckpointsData {
	data := panels.WorktreesCheckpointsData{}
	if strings.TrimSpace(projectDir) != "" && strings.TrimSpace(session) != "" {
		mgr := worktrees.NewManager(projectDir, session)
		wts, err := mgr.ListWorktrees(ctx)
		if err != nil {
			data.WorktreeError = err
		} else {
			data.GitAvailable = true
			data.Worktrees = wts
		}
	}
	if strings.TrimSpace(session) != "" {
		cps, err := checkpoint.NewStorage().List(session)
		if err != nil {
			data.CheckpointError = err
		} else {
			data.Checkpoints = cps
		}
	}
	return data
}

var dashboardRestoreCheckpoint = func(ctx context.Context, session, checkpointID string) (string, error) {
	storage := checkpoint.NewStorage()
	cp, err := storage.Load(session, checkpointID)
	if err != nil {
		return "", err
	}
	// Restoring from inside the live dashboard targets a non-destructive copy
	// name so restoring a checkpoint of the active session does not always fail
	// with ErrSessionExists or destroy the live session under the operator.
	baseTarget := dashboardRestoreTargetName(session, checkpointID)
	targetSession := baseTarget
	for attempt := 2; attempt <= 100; attempt++ {
		exists, existsErr := tmux.SessionExistsContext(ctx, targetSession)
		if existsErr != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			break
		}
		if !exists {
			break
		}
		targetSession = fmt.Sprintf("%s-%d", baseTarget, attempt)
	}
	_, err = checkpoint.NewRestorerWithStorage(storage).RestoreFromCheckpointContext(ctx, cp, checkpoint.RestoreOptions{
		TargetSession: targetSession,
		InjectContext: true,
	})
	if err != nil {
		return "", err
	}
	return targetSession, nil
}

func dashboardRestoreTargetName(session, checkpointID string) string {
	trimmed := strings.TrimSpace(checkpointID)
	var cleaned strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			cleaned.WriteRune(r)
		}
	}
	sanitized := strings.Trim(cleaned.String(), "-_")
	if sanitized == "" {
		return fmt.Sprintf("%s-restored-copy", session)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(trimmed))
	digest := fmt.Sprintf("%08x", h.Sum32())
	runes := []rune(sanitized)
	if len(runes) > 16 {
		sanitized = strings.TrimRight(string(runes[:16]), "-_")
	}
	if sanitized == "" {
		return fmt.Sprintf("%s-restored-%s", session, digest)
	}
	return fmt.Sprintf("%s-restored-%s-%s", session, sanitized, digest)
}

func dashboardCurrentApprover() string {
	if user := strings.TrimSpace(os.Getenv("NTM_USER")); user != "" {
		return user
	}
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		return user
	}
	return "dashboard"
}

func (m Model) fetchPipelinesStatus() tea.Cmd {
	projectDir := m.projectDir
	return func() tea.Msg {
		return PipelinesStatusMsg{Data: dashboardFetchPipelinesData(projectDir)}
	}
}

func (m Model) cancelPipelineCmd(runID string) tea.Cmd {
	projectDir := m.projectDir
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := dashboardCancelPipeline(ctx, projectDir, runID)
		return PipelineCancelResultMsg{RunID: runID, Err: err}
	}
}

func (m Model) fetchApprovalsStatus() tea.Cmd {
	return func() tea.Msg {
		return ApprovalsStatusMsg{Data: dashboardFetchApprovalsData()}
	}
}

func (m Model) decideApprovalCmd(approvalID string, approve bool) tea.Cmd {
	approver := dashboardCurrentApprover()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := dashboardDecideApproval(ctx, approvalID, approve, approver)
		return ApprovalDecisionResultMsg{ApprovalID: approvalID, Approve: approve, Err: err}
	}
}

func (m Model) fetchWorktreesCheckpoints() tea.Cmd {
	projectDir := m.projectDir
	session := m.session
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return WorktreesCheckpointsMsg{
			Data: dashboardFetchWorktreesCheckpointsData(ctx, projectDir, session),
		}
	}
}

func (m Model) restoreCheckpointCmd(checkpointID string) tea.Cmd {
	session := m.session
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		targetSession, err := dashboardRestoreCheckpoint(ctx, session, checkpointID)
		return CheckpointRestoreResultMsg{CheckpointID: checkpointID, TargetSession: targetSession, Err: err}
	}
}

func (m *Model) syncMailInboxPanel() {
	if m.mailInboxPanel == nil {
		return
	}
	items := make([]panels.MailInboxItem, 0)
	for paneID, msgs := range m.agentMailInbox {
		agentName := m.agentMailAgents[paneID]
		for _, msg := range msgs {
			items = append(items, panels.MailInboxItem{
				AgentName: agentName,
				PaneID:    paneID,
				Message:   msg,
			})
		}
	}
	var firstErr error
	if len(m.agentMailInboxErrors) > 0 {
		errPanes := make([]string, 0, len(m.agentMailInboxErrors))
		for paneID, err := range m.agentMailInboxErrors {
			if err != nil {
				errPanes = append(errPanes, paneID)
			}
		}
		sort.Strings(errPanes)
		if len(errPanes) > 0 {
			firstErr = m.agentMailInboxErrors[errPanes[0]]
		}
	}
	if firstErr == nil {
		firstErr = m.agentMailInboxSummaryErr
	}
	m.mailInboxPanel.SetData(panels.MailInboxData{
		Items:     items,
		Available: m.agentMailAvailable || m.agentMailConnected || len(items) > 0,
		Error:     firstErr,
	})
}

// activeOperationalPanel returns the toggled operational panel that should be
// surfaced directly in narrow/split views where the ultra sidebar is absent.
func (m Model) activeOperationalPanel() panels.Panel {
	candidates := []struct {
		show  bool
		panel panels.Panel
	}{
		{m.showPipelinesPanel, m.pipelinesPanel},
		{m.showApprovalsPanel, m.approvalsPanel},
		{m.showWorktreesPanel, m.worktreesPanel},
		{m.showMailInboxPanel, m.mailInboxPanel},
		{m.showWorkflowPanel, m.workflowPanel},
		{m.showQuotaPanel, m.quotaPanel},
		{m.showRateLimitPanel, m.rateLimitPanel},
		{m.showAccountsPanel, m.accountsPanel},
	}
	for _, c := range candidates {
		if c.show && c.panel != nil && c.panel.Config().ID == m.sidebarActivePanel {
			return c.panel
		}
	}
	for _, c := range candidates {
		if c.show && c.panel != nil {
			return c.panel
		}
	}
	return nil
}

func (m Model) renderOperationalPanel(panel panels.Panel, width, height int) string {
	if panel == nil || width <= 0 || height <= 0 {
		return ""
	}
	panel.Focus()
	panel.SetSize(width, height)
	return renderBoundedPanelView(panel, height)
}

// accountsToggleShortcutAvailable reports whether the global 'a' accounts
// toggle may fire; it yields to the history panel, which claims 'a' for its
// agent filter when focused.
func (m Model) accountsToggleShortcutAvailable() bool {
	if m.focusedPanel == PanelHistory {
		return false
	}
	if m.focusedPanel == PanelSidebar && m.historyPanel != nil &&
		m.sidebarActivePanelID() == m.historyPanel.Config().ID {
		return false
	}
	return true
}

func (m *Model) requestSessionFetch(cancelInFlight bool) tea.Cmd {
	m.sessionFetchPending = true

	if m.fetchingSession {
		if cancelInFlight && m.sessionFetchCancel != nil {
			m.sessionFetchCancel()
		}
		return nil
	}

	return m.startSessionFetch()
}

func (m *Model) startSessionFetch() tea.Cmd {
	if m.fetchingSession || !m.sessionFetchPending {
		return nil
	}

	m.sessionFetchPending = false
	m.fetchingSession = true
	m.lastPaneFetch = time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	m.sessionFetchCancel = cancel

	cmd := m.fetchSessionDataWithOutputsCtx(ctx)
	if cmd == nil {
		cancel()
		return nil
	}
	return func() tea.Msg {
		defer cancel()
		return cmd()
	}
}

func (m *Model) finishSessionFetch() tea.Cmd {
	m.fetchingSession = false
	if m.sessionFetchCancel != nil {
		m.sessionFetchCancel()
		m.sessionFetchCancel = nil
	}

	return m.startSessionFetch()
}

func (m *Model) requestStatusesFetch() tea.Cmd {
	m.contextFetchPending = true

	if m.fetchingContext {
		return nil
	}

	return m.startStatusesFetch()
}

func (m *Model) startStatusesFetch() tea.Cmd {
	if m.fetchingContext || !m.contextFetchPending {
		return nil
	}

	m.contextFetchPending = false
	m.fetchingContext = true
	m.lastContextFetch = time.Now()

	return m.fetchStatuses()
}

func (m *Model) finishStatusesFetch() tea.Cmd {
	m.fetchingContext = false
	return m.startStatusesFetch()
}

func (m *Model) requestScanFetch(cancelInFlight bool) tea.Cmd {
	m.scanFetchPending = true

	if m.fetchingScan {
		if cancelInFlight && m.scanFetchCancel != nil {
			m.scanFetchCancel()
		}
		return nil
	}

	return m.startScanFetch()
}

func (m *Model) startScanFetch() tea.Cmd {
	if m.fetchingScan || !m.scanFetchPending {
		return nil
	}

	m.scanFetchPending = false
	m.fetchingScan = true

	ctx, cancel := context.WithCancel(context.Background())
	m.scanFetchCancel = cancel

	cmd := m.fetchScanStatusWithContext(ctx)
	if cmd == nil {
		cancel()
		return nil
	}
	return func() tea.Msg {
		defer cancel()
		return cmd()
	}
}

func (m *Model) finishScanFetch() tea.Cmd {
	m.fetchingScan = false
	if m.scanFetchCancel != nil {
		m.scanFetchCancel()
		m.scanFetchCancel = nil
	}

	return m.startScanFetch()
}

func (m *Model) fullRefresh(cancelInFlight bool) []tea.Cmd {
	var cmds []tea.Cmd
	now := time.Now()

	if cmd := m.requestSessionFetch(cancelInFlight); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.requestStatusesFetch(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.requestScanFetch(cancelInFlight); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if !m.fetchingBeads {
		m.fetchingBeads = true
		m.lastBeadsFetch = now
		cmds = append(cmds, m.fetchBeadsCmd())
	}
	if !m.fetchingAlerts {
		m.fetchingAlerts = true
		m.lastAlertsFetch = now
		cmds = append(cmds, m.fetchAlertsCmd())
	}
	if !m.fetchingAttention {
		m.fetchingAttention = true
		m.lastAttentionFetch = now
		cmds = append(cmds, m.fetchAttentionCmd())
	}
	if !m.fetchingMetrics {
		m.fetchingMetrics = true
		cmds = append(cmds, m.fetchMetricsCmd())
	}
	if !m.fetchingRouting {
		m.fetchingRouting = true
		cmds = append(cmds, m.fetchRoutingCmd())
	}
	if !m.fetchingHistory {
		m.fetchingHistory = true
		m.lastHistoryFetch = now
		cmds = append(cmds, m.fetchHistoryCmd())
	}
	if !m.fetchingFileChanges {
		m.fetchingFileChanges = true
		m.lastFileChangesFetch = now
		cmds = append(cmds, m.fetchFileChangesCmd())
	}
	if !m.fetchingCassContext {
		m.fetchingCassContext = true
		m.lastCassContextFetch = now
		cmds = append(cmds, m.fetchCASSContextCmd())
	}
	if !m.fetchingCheckpoint {
		m.fetchingCheckpoint = true
		m.lastCheckpointFetch = now
		cmds = append(cmds, m.fetchCheckpointStatus())
	}
	if !m.fetchingHandoff {
		m.fetchingHandoff = true
		m.lastHandoffFetch = now
		cmds = append(cmds, m.fetchHandoffCmd())
	}
	if !m.fetchingSpawn {
		m.fetchingSpawn = true
		m.lastSpawnFetch = now
		cmds = append(cmds, m.fetchSpawnStateCmd())
	}
	if !m.fetchingPTHealth {
		m.fetchingPTHealth = true
		cmds = append(cmds, m.fetchPTHealthStatesCmd())
	}
	if !m.fetchingMailInbox {
		m.fetchingMailInbox = true
		m.lastMailInboxFetch = now
		cmds = append(cmds, m.fetchAgentMailInboxes())
	}
	if !m.fetchingPendingRot {
		m.fetchingPendingRot = true
		m.lastPendingFetch = now
		cmds = append(cmds, m.fetchPendingRotations())
	}

	// Refresh visible C6 and operational sidebar panels when requested via 'r'.
	if m.showWorkflowPanel && !m.fetchingWorkflow {
		m.fetchingWorkflow = true
		cmds = append(cmds, m.fetchWorkflowState())
	}
	if m.showQuotaPanel && !m.fetchingQuota {
		m.fetchingQuota = true
		cmds = append(cmds, m.fetchQuotaStatus())
	}
	if m.showRateLimitPanel && !m.fetchingOAuthHealth {
		m.fetchingOAuthHealth = true
		cmds = append(cmds, m.fetchOAuthHealth())
	}
	if m.showAccountsPanel && !m.fetchingAccounts {
		m.fetchingAccounts = true
		cmds = append(cmds, m.fetchAccountsStatus())
	}
	if m.showPipelinesPanel && !m.fetchingPipelines {
		m.fetchingPipelines = true
		cmds = append(cmds, m.fetchPipelinesStatus())
	}
	if m.showApprovalsPanel && !m.fetchingApprovals {
		m.fetchingApprovals = true
		cmds = append(cmds, m.fetchApprovalsStatus())
	}
	if m.showWorktreesPanel && !m.fetchingWorktrees {
		m.fetchingWorktrees = true
		cmds = append(cmds, m.fetchWorktreesCheckpoints())
	}

	// Agent mail status is light enough to refresh on demand.
	cmds = append(cmds, m.fetchAgentMailStatus())

	return cmds
}

func (m *Model) fetchSessionDataWithOutputsCtx(ctx context.Context) tea.Cmd {
	gen := m.nextGen(refreshSession)
	outputLines := m.paneOutputLines
	budget := m.paneOutputCaptureBudget
	startCursor := m.paneOutputCaptureCursor
	lastCaptured := copyTimeMap(m.paneOutputLastCaptured)
	metadataOnly := !m.initialPaneSnapshotDone
	focusedOnly := m.initialPaneSnapshotDone && !m.initialFocusedPaneHydrationDone
	if metadataOnly {
		// The first visible frame only needs pane metadata. Defer capture-pane work
		// until immediately after first paint to minimize startup latency.
		budget = 0
	} else if focusedOnly {
		// Hydrate only the selected pane before kicking off broader warmup so the
		// first meaningful detail view is not competing with background probes.
		budget = 1
	}

	selectedPaneID := ""
	if m.cursor >= 0 && m.cursor < len(m.panes) {
		selectedPaneID = m.panes[m.cursor].ID
	}

	session := m.session
	observer := m.observer

	return func() tea.Msg {
		start := time.Now()
		if ctx == nil {
			ctx = context.Background()
		}

		panesWithActivity, err := tmux.GetPanesWithActivityContext(ctx, session)
		if err != nil {
			return SessionDataWithOutputMsg{Err: err, Duration: time.Since(start), Gen: gen}
		}

		panes := make([]tmux.Pane, 0, len(panesWithActivity))
		for _, pane := range panesWithActivity {
			panes = append(panes, pane.Pane)
		}

		plan := planPaneCaptures(panesWithActivity, selectedPaneID, lastCaptured, budget, startCursor)

		// Parallelize output capture
		type captureResult struct {
			pane   tmux.PaneActivity
			output string
			err    error
		}

		resultsCh := make(chan captureResult, len(plan.Targets))
		for _, pane := range plan.Targets {
			go func(p tmux.PaneActivity) {
				capCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()

				out, err := tmux.CapturePaneOutputContext(capCtx, p.Pane.ID, outputLines)
				resultsCh <- captureResult{pane: p, output: out, err: err}
			}(pane)
		}

		var outputs []PaneOutputData
		for i := 0; i < len(plan.Targets); i++ {
			select {
			case res := <-resultsCh:
				if res.err != nil && ctx.Err() != nil {
					return SessionDataWithOutputMsg{Err: ctx.Err(), Duration: time.Since(start), Gen: gen}
				}
				observation := observer.ObservePaneCapture(session, res.pane, res.output, res.err)
				safeOutput := res.output
				if res.err != nil {
					safeOutput = ""
				}
				outputs = append(outputs, PaneOutputData{
					PaneID:       res.pane.Pane.ID,
					PaneIndex:    res.pane.Pane.Index,
					LastActivity: res.pane.LastActivity,
					Output:       safeOutput,
					AgentType:    string(res.pane.Pane.Type), // Simplified mapping
					Observation:  observation,
				})
			case <-ctx.Done():
				return SessionDataWithOutputMsg{Err: ctx.Err(), Duration: time.Since(start), Gen: gen}
			}
		}

		if err := ctx.Err(); err != nil {
			return SessionDataWithOutputMsg{Err: err, Duration: time.Since(start), Gen: gen}
		}

		return SessionDataWithOutputMsg{
			Panes:             panes,
			Outputs:           outputs,
			Duration:          time.Since(start),
			NextCaptureCursor: plan.NextCursor,
			MetadataOnly:      metadataOnly,
			FocusedOnly:       focusedOnly,
			Gen:               gen,
		}
	}
}

type paneCapturePlan struct {
	Targets    []tmux.PaneActivity
	NextCursor int
}

func planPaneCaptures(panes []tmux.PaneActivity, selectedPaneID string, lastCaptured map[string]time.Time, budget int, startCursor int) paneCapturePlan {
	var candidates []tmux.PaneActivity
	for _, pane := range panes {
		if pane.Pane.Type == tmux.AgentUser {
			continue
		}
		candidates = append(candidates, pane)
	}

	if budget <= 0 || len(candidates) == 0 {
		next := 0
		if len(candidates) > 0 {
			next = startCursor % len(candidates)
			if next < 0 {
				next = 0
			}
		}
		return paneCapturePlan{Targets: nil, NextCursor: next}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Pane.Index < candidates[j].Pane.Index
	})

	if startCursor < 0 {
		startCursor = 0
	}
	startCursor = startCursor % len(candidates)

	selected := make(map[string]struct{}, budget)
	var targets []tmux.PaneActivity

	if selectedPaneID != "" {
		for _, pane := range candidates {
			if pane.Pane.ID == selectedPaneID {
				selected[pane.Pane.ID] = struct{}{}
				targets = append(targets, pane)
				budget--
				break
			}
		}
	}

	type captureCandidate struct {
		pane tmux.PaneActivity
	}

	var needs []captureCandidate
	if budget > 0 {
		for _, pane := range candidates {
			if _, ok := selected[pane.Pane.ID]; ok {
				continue
			}

			last, ok := lastCaptured[pane.Pane.ID]
			if !ok || pane.LastActivity.After(last) {
				needs = append(needs, captureCandidate{pane: pane})
			}
		}
	}

	sort.Slice(needs, func(i, j int) bool {
		if needs[i].pane.LastActivity.Equal(needs[j].pane.LastActivity) {
			return needs[i].pane.Pane.Index < needs[j].pane.Pane.Index
		}
		return needs[i].pane.LastActivity.After(needs[j].pane.LastActivity)
	})

	for _, c := range needs {
		if budget <= 0 {
			break
		}
		if _, ok := selected[c.pane.Pane.ID]; ok {
			continue
		}
		selected[c.pane.Pane.ID] = struct{}{}
		targets = append(targets, c.pane)
		budget--
	}

	rrSteps := 0
	for budget > 0 && rrSteps < len(candidates) {
		idx := (startCursor + rrSteps) % len(candidates)
		pane := candidates[idx]
		rrSteps++
		if _, ok := selected[pane.Pane.ID]; ok {
			continue
		}
		selected[pane.Pane.ID] = struct{}{}
		targets = append(targets, pane)
		budget--
	}

	nextCursor := startCursor
	if rrSteps > 0 {
		nextCursor = (startCursor + rrSteps) % len(candidates)
	}

	return paneCapturePlan{Targets: targets, NextCursor: nextCursor}
}

func copyTimeMap(src map[string]time.Time) map[string]time.Time {
	if len(src) == 0 {
		return nil
	}

	copied := make(map[string]time.Time, len(src))
	for k, v := range src {
		copied[k] = v
	}
	return copied
}

// fetchStatuses runs unified status detection across all panes
func (m *Model) fetchStatuses() tea.Cmd {
	gen := m.nextGen(refreshStatus)
	observer := m.observer
	session := m.session
	return func() tea.Msg {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		observation, err := observer.Observe(ctx, session)
		duration := time.Since(start)
		observedAt := observation.ObservedAt
		if observedAt.IsZero() {
			observedAt = time.Now()
		}
		if err != nil {
			return StatusUpdateMsg{Observation: observation, Time: observedAt, Duration: duration, Err: err, Gen: gen}
		}
		return StatusUpdateMsg{Observation: observation, Time: observedAt, Duration: duration, Gen: gen}
	}
}

// fetchHealthCmd fetches health status for all agents in the session
func (m *Model) fetchHealthCmd() tea.Cmd {
	gen := m.nextGen(refreshHealth)
	session := m.session
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Get health check from health package
		sessionHealth, err := health.CheckSession(ctx, session)
		if err != nil {
			return HealthUpdateMsg{Health: nil, Err: err, Gen: gen}
		}

		// Restarts and uptime come from the readers --robot-metrics and
		// ntm health use: the session monitor's restart records and the
		// pane shell's start time.
		now := time.Now()
		restarts := robot.RecentAgentRestarts(session, time.Hour, now)

		// Build health info map
		healthMap := make(map[string]PaneHealthInfo)
		for _, agent := range sessionHealth.Agents {
			info := PaneHealthInfo{
				Status: string(agent.Status),
			}

			// Collect issues
			for _, issue := range agent.Issues {
				info.Issues = append(info.Issues, issue.Message)
			}

			if !agent.PaneDead && agent.ShellPID > 0 {
				if startedAt, ok := robot.PaneStartedAt(agent.ShellPID); ok {
					info.Uptime = int(now.Sub(startedAt).Seconds())
				}
			}
			info.RestartCount = restarts[agent.PaneID]

			healthMap[agent.PaneID] = info
		}

		return HealthUpdateMsg{Health: healthMap, Err: nil, Gen: gen}
	}
}

func (m *Model) fetchEnsembleModesData() tea.Cmd {
	sessionName := m.session
	panes := make([]tmux.Pane, len(m.panes))
	copy(panes, m.panes)

	return func() tea.Msg {
		sess, err := ensemble.LoadSession(sessionName)
		if errors.Is(err, os.ErrNotExist) {
			sess = nil
			err = nil
		}

		catalog, catErr := ensemble.GlobalCatalog()
		if catErr != nil {
			catalog = nil
		}

		return EnsembleModesDataMsg{
			SessionName: sessionName,
			Session:     sess,
			Catalog:     catalog,
			Panes:       panes,
			Err:         err,
		}
	}
}

// Update implements tea.Model
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// If the ensemble modes overlay is active, consume keyboard input there and skip global shortcuts.
	if m.showEnsembleModes {
		if _, ok := msg.(tea.KeyMsg); ok {
			var cmd tea.Cmd
			m.ensembleModes, cmd = m.ensembleModes.Update(msg)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			return m, tea.Batch(cmds...)
		}
	}

	// Handle CASS search updates
	passToSearch := true
	if _, ok := msg.(tea.KeyMsg); ok && !m.showCassSearch {
		passToSearch = false
	}

	if passToSearch {
		var cmd tea.Cmd
		m.cassSearch, cmd = m.cassSearch.Update(msg)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	switch msg := msg.(type) {
	case CassSelectMsg:
		m.showCassSearch = false
		m.healthMessage = fmt.Sprintf("Selected: %s", msg.Hit.Title)
		return m, tea.Batch(cmds...)

	case synthtui.CloseMsg:
		m.showEnsembleModes = false
		return m, nil

	case synthtui.RefreshMsg:
		cmds = append(cmds, m.fetchEnsembleModesData())
		return m, tea.Batch(cmds...)

	case synthtui.ZoomMsg:
		var (
			pane      tmux.Pane
			ok        bool
			ambiguous bool
		)
		if msg.PaneID != "" {
			pane, ok = m.paneByID(msg.PaneID)
		} else {
			pane, ok, ambiguous = m.uniquePaneByIndex(msg.PaneIndex)
		}
		if ambiguous {
			m.healthMessage = "Source pane is ambiguous across windows"
			return m, nil
		}
		if !ok {
			if msg.PaneID != "" {
				m.healthMessage = "Source pane no longer available"
				return m, nil
			}
			pane = tmux.Pane{Index: msg.PaneIndex}
		}
		return m, m.handlePaneZoom(pane)

	case EnsembleModesDataMsg:
		m.ensembleModes.SetData(msg.SessionName, msg.Session, msg.Catalog, msg.Panes, msg.Err)
		return m, nil

	case panels.ReplayMsg:
		// Handle replay request from history panel
		return m, m.executeReplay(msg.Entry)

	case panels.TimelineSelectMsg:
		m.selectPaneByTimelineAgent(msg.AgentID)
		m.healthMessage = fmt.Sprintf("Timeline: %s (%s @ %s)", msg.AgentID, msg.State, msg.Time.Format("15:04:05"))
		if m.toasts != nil {
			m.toasts.Push(components.Toast{
				ID:      "timeline-select",
				Message: m.healthMessage,
				Level:   components.ToastInfo,
			})
		}
		return m, nil

	case panels.MarkerSelectMsg:
		m.selectPaneByTimelineAgent(msg.Marker.AgentID)
		summary := fmt.Sprintf("Marker [%s] %s @ %s", msg.Marker.Type, msg.Marker.AgentID, msg.Marker.Timestamp.Format("15:04:05"))
		if trimmed := strings.TrimSpace(msg.Marker.Message); trimmed != "" {
			summary += ": " + trimmed
		}
		m.healthMessage = summary
		if m.toasts != nil {
			m.toasts.Push(components.Toast{
				ID:      "timeline-marker-select",
				Message: summary,
				Level:   components.ToastInfo,
			})
		}
		return m, nil

	case dashboardReplayResultMsg:
		if msg.Err != nil {
			m.healthMessage = "Replay failed: " + msg.Err.Error()
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "history-replay-failed",
					Message: m.healthMessage,
					Level:   components.ToastError,
				})
			}
			return m, nil
		}
		m.healthMessage = "Prompt replayed"
		if m.toasts != nil {
			m.toasts.Push(components.Toast{
				ID:      "history-replay-complete",
				Message: m.healthMessage,
				Level:   components.ToastSuccess,
			})
		}
		return m, nil

	case panels.OpenFileMsg:
		return m, m.openFileInEditor(msg.Change)

	case panels.CopyMsg:
		clip, err := clipboard.New()
		if err != nil {
			m.healthMessage = fmt.Sprintf("Clipboard unavailable: %v", err)
			return m, nil
		}
		if err := clip.Copy(msg.Text); err != nil {
			m.healthMessage = fmt.Sprintf("Copy failed: %v", err)
			return m, nil
		}
		m.healthMessage = "Copied prompt to clipboard"
		return m, nil

	case FileOpenResultMsg:
		if msg.Err != nil {
			target := strings.TrimSpace(msg.Path)
			if target == "" {
				target = "selected file"
			} else {
				target = filepath.Base(target)
			}
			m.healthMessage = fmt.Sprintf("Open failed for %s: %v", target, msg.Err)
		}
		return m, nil

	// [tui-upgrade: bd-uz09d] Handle spawn wizard completion
	case panels.SpawnWizardDoneMsg:
		m.showSpawnWizard = false
		m.spawnWizard = nil
		if msg.Cancelled {
			m.healthMessage = "Spawn cancelled"
			return m, nil
		}
		if !msg.Result.Confirmed {
			m.healthMessage = "Spawn cancelled"
			return m, nil
		}
		total := msg.Result.TotalCount()
		m.healthMessage = fmt.Sprintf("Adding %d agent(s)...", total)
		if m.toasts != nil {
			m.toasts.PushPersistent(spawnWizardProgressToastID, m.healthMessage, components.ToastInfo)
		}
		return m, m.runSpawnWizardAdd(msg.Result)

	case SpawnWizardExecResultMsg:
		if m.toasts != nil {
			m.toasts.Dismiss(spawnWizardProgressToastID)
		}
		if msg.Err != nil {
			m.healthMessage = msg.Err.Error()
			if summary := summarizeSpawnWizardOutput(msg.Output); summary != "" {
				m.healthMessage = summary
			}
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "spawn-failed",
					Message: m.healthMessage,
					Level:   components.ToastError,
				})
			}
			return m, nil
		}

		m.healthMessage = fmt.Sprintf("Added %d agent(s)", msg.Added)
		if summary := summarizeSpawnWizardOutput(msg.Output); summary != "" {
			m.healthMessage = summary
		}
		if m.toasts != nil {
			m.toasts.Push(components.Toast{
				ID:      "spawn-complete",
				Message: fmt.Sprintf("Added %d agent(s)", msg.Added),
				Level:   components.ToastSuccess,
			})
		}
		return m, tea.Batch(m.fullRefresh(true)...)

	case BeadsUpdateMsg:
		if !m.acceptUpdate(refreshBeads, msg.Gen) {
			return m, nil
		}
		m.fetchingBeads = false
		m.beadsError = msg.Err
		if msg.Err == nil {
			m.beadsSummary = msg.Summary
			m.beadsReady = msg.Ready
			m.markUpdated(refreshBeads, time.Now())
		}
		m.beadsPanel.SetData(m.beadsSummary, m.beadsReady, m.beadsError)
		return m, nil

	case AlertsUpdateMsg:
		if !m.acceptUpdate(refreshAlerts, msg.Gen) {
			return m, nil
		}
		m.fetchingAlerts = false
		m.alertsError = msg.Err
		if msg.Err == nil {
			// Build set of previous alert IDs to detect truly new alerts
			prevIDs := make(map[string]struct{}, len(m.activeAlerts))
			for _, a := range m.activeAlerts {
				prevIDs[a.ID] = struct{}{}
			}
			m.activeAlerts = msg.Alerts
			m.markUpdated(refreshAlerts, time.Now())
			// Push toasts only for alerts not seen in the previous update
			if m.toasts != nil {
				for _, a := range msg.Alerts {
					if _, existed := prevIDs[a.ID]; existed {
						continue
					}
					level := components.ToastInfo
					switch a.Severity {
					case alerts.SeverityCritical:
						level = components.ToastError
					case alerts.SeverityWarning:
						level = components.ToastWarning
					}
					m.toasts.Push(components.Toast{
						ID:      "alert-" + a.ID,
						Message: a.Message,
						Level:   level,
					})
				}
			}
		}
		m.alertsPanel.SetData(m.activeAlerts, m.alertsError)
		m.refreshBackpressure()
		return m, nil

	case AttentionUpdateMsg:
		if !m.acceptUpdate(refreshAttention, msg.Gen) {
			return m, nil
		}
		m.fetchingAttention = false
		m.attentionItems = msg.Items
		m.attentionFeedOK = msg.FeedAvailable
		m.markUpdated(refreshAttention, time.Now())
		m.attentionPanel.SetData(m.attentionItems, m.attentionFeedOK)
		m.applyRequestedAttentionCursor()
		return m, nil

	case FileConflictMsg:
		// Add the conflict to the conflicts panel
		m.conflictsPanel.AddConflict(msg.Conflict)
		if m.toasts != nil {
			m.toasts.Push(components.Toast{
				ID:      "conflict-" + msg.Conflict.Path,
				Message: "File conflict: " + msg.Conflict.Path,
				Level:   components.ToastWarning,
			})
		}
		return m, nil

	case panels.ConflictActionResultMsg:
		// Handle conflict action result
		if msg.Err != nil {
			// Log error but don't block. It must ALSO surface in the UI: with
			// the default policy (automation.force_release=approval) the
			// Force action is refused for everyone (bd-2y2on), and a refusal
			// visible only in a log file makes the keybinding look broken.
			log.Printf("[Dashboard] Conflict action error: %v", msg.Err)
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "conflict-action-" + msg.Conflict.Path,
					Message: fmt.Sprintf("Conflict action %s failed: %v", msg.Action, msg.Err),
					Level:   components.ToastError,
				})
			}
		}
		// Remove the conflict from the panel if action was successful or dismissed
		if msg.Err == nil {
			m.conflictsPanel.RemoveConflict(msg.Conflict.Path, msg.Conflict.RequestorAgent)
		}
		return m, nil

	case SpawnUpdateMsg:
		if !m.acceptUpdate(refreshSpawn, msg.Gen) {
			return m, nil
		}
		m.fetchingSpawn = false
		m.spawnPanel.SetData(msg.Data)
		m.markUpdated(refreshSpawn, time.Now())

		if m.toasts != nil && msg.Data.BatchID != "" {
			toastID := "spawn-batch-" + msg.Data.BatchID
			total := len(msg.Data.Prompts)
			if total <= 0 {
				total = msg.Data.TotalAgents
			}
			progress := 0.0
			if msg.Data.IsComplete() {
				progress = 1.0
			} else if total > 0 {
				progress = float64(msg.Data.SentCount()) / float64(total)
			}
			if !m.toasts.UpdateProgress(toastID, progress) && msg.Data.Active && !msg.Data.IsComplete() {
				m.toasts.PushProgress(
					toastID,
					fmt.Sprintf("Spawning %s (%d/%d sent)", m.session, msg.Data.SentCount(), maxInt(total, 1)),
					progress,
				)
			}
		}

		// Adaptive polling: faster when spawn is active for smooth countdown display,
		// slower when idle to reduce CPU/render churn
		wasActive := m.spawnActive
		m.spawnActive = msg.Data.Active && !msg.Data.IsComplete()

		// Only adjust interval if not overridden by env var (check if it's one of the defaults)
		if m.spawnRefreshInterval == SpawnIdleRefreshInterval || m.spawnRefreshInterval == SpawnActiveRefreshInterval {
			if m.spawnActive {
				m.spawnRefreshInterval = SpawnActiveRefreshInterval
			} else if wasActive && !m.spawnActive {
				// Spawn just completed - switch back to idle rate
				m.spawnRefreshInterval = SpawnIdleRefreshInterval
			}
		}
		return m, nil

	case PTHealthStatesMsg:
		if !m.acceptUpdate(refreshPTHealth, msg.Gen) {
			return m, nil
		}
		m.fetchingPTHealth = false
		m.healthStates = msg.States
		m.markUpdated(refreshPTHealth, time.Now())
		return m, nil

	case MetricsUpdateMsg:
		if !m.acceptUpdate(refreshMetrics, msg.Gen) {
			return m, nil
		}
		m.fetchingMetrics = false
		if msg.Err != nil && errors.Is(msg.Err, context.Canceled) {
			return m, nil
		}
		m.metricsError = msg.Err
		if msg.Err != nil {
			m.metricsData = panels.MetricsData{}
		} else {
			m.metricsData = msg.Data
			m.markUpdated(refreshMetrics, time.Now())
		}
		m.metricsPanel.SetData(m.metricsData, m.metricsError)
		return m, nil

	case HistoryUpdateMsg:
		if !m.acceptUpdate(refreshHistory, msg.Gen) {
			return m, nil
		}
		m.fetchingHistory = false
		if msg.Err != nil && errors.Is(msg.Err, context.Canceled) {
			return m, nil
		}
		m.historyError = msg.Err
		if msg.Err != nil {
			m.cmdHistory = nil
		} else {
			m.cmdHistory = msg.Entries
			m.markUpdated(refreshHistory, time.Now())
		}
		m.historyPanel.SetEntries(m.cmdHistory, m.historyError)
		return m, nil

	case FileChangeMsg:
		if !m.acceptUpdate(refreshFiles, msg.Gen) {
			return m, nil
		}
		m.fetchingFileChanges = false
		if msg.Err != nil && errors.Is(msg.Err, context.Canceled) {
			return m, nil
		}
		m.fileChangesError = msg.Err
		if msg.Err != nil {
			m.fileChanges = nil
		} else {
			m.fileChanges = msg.Changes
			m.markUpdated(refreshFiles, time.Now())
		}
		if m.filesPanel != nil {
			m.filesPanel.SetData(m.fileChanges, m.fileChangesError)
		}
		return m, nil

	case CASSContextMsg:
		if !m.acceptUpdate(refreshCass, msg.Gen) {
			return m, nil
		}
		m.fetchingCassContext = false
		m.cassError = msg.Err
		if msg.Err != nil {
			m.cassContext = nil
		} else {
			m.cassContext = msg.Hits
		}
		if m.cassPanel != nil {
			m.cassPanel.SetData(m.cassContext, m.cassError)
		}
		if msg.Err == nil {
			m.markUpdated(refreshCass, time.Now())
		}
		return m, nil

	case TimelineLoadMsg:
		if msg.Err != nil {
			if m.timelinePanel != nil {
				m.timelinePanel.SetData(panels.TimelineData{}, msg.Err)
			}
			return m, nil
		}
		if len(msg.Events) == 0 || m.session == "" {
			return m, nil
		}
		tracker := state.GetGlobalTimelineTracker()
		if len(tracker.GetEventsForSession(m.session, time.Time{})) == 0 {
			for _, event := range msg.Events {
				tracker.RecordEvent(event)
			}
		}
		m.refreshTimelinePanel()
		return m, nil

	case RoutingUpdateMsg:
		if !m.acceptUpdate(refreshRouting, msg.Gen) {
			return m, nil
		}
		m.fetchingRouting = false
		m.routingError = msg.Err
		if msg.Err == nil && msg.Scores != nil {
			m.routingScores = msg.Scores
			m.markUpdated(refreshRouting, time.Now())
		}
		return m, nil

	case tea.WindowSizeMsg:
		updated, cmd := m.handleWindowSize(msg)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		return updated, tea.Batch(cmds...)

	case DashboardTickMsg:
		// Only increment animation tick when not in reduce motion mode
		if !m.reduceMotion {
			m.animTick++
		}

		if m.dashboardSprings != nil {
			m.dashboardSprings.Tick()
		}
		m.tickLocalPerfAnimations()

		// Check for idle state transition (fixes #32 - reduce tick rate when idle)
		now := time.Now()
		idleTimeout := m.idleTimeout
		if idleTimeout == 0 {
			idleTimeout = 5 * time.Second
		}
		if !m.lastActivity.IsZero() && time.Since(m.lastActivity) > idleTimeout {
			m.activityState = StateIdle
		}

		// Update ticker panel with current data and animation tick
		m.updateTickerData()

		// Prune expired toasts
		if m.toasts != nil {
			m.toasts.Tick()
		}

		// Drive staggered refreshes on the animation ticker to avoid a single heavy burst.
		// Honor refreshPaused across both core sources and operational/C6 panels.
		if !m.refreshPaused {
			cmds = append(cmds, m.scheduleRefreshes(now)...)
			if m.showWorkflowPanel && !m.fetchingWorkflow && now.Sub(m.lastWorkflowFetch) >= 2*time.Second {
				m.fetchingWorkflow = true
				cmds = append(cmds, m.fetchWorkflowState())
			}
			// C6-wire panels refresh only while visible, at their configured
			// cadence. On error, slow panels (quota 30s, accounts) retry faster
			// (5s) so recovery is visible; ratelimit already polls at 5s, so it
			// instead backs off to 2x to avoid hammering a failing source.
			// [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
			if m.showQuotaPanel && m.quotaPanel != nil && !m.fetchingQuota {
				interval := m.quotaPanel.Config().RefreshInterval
				if m.quotaPanel.HasError() {
					interval = 5 * time.Second
				}
				if now.Sub(m.lastQuotaFetch) >= interval {
					m.fetchingQuota = true
					cmds = append(cmds, m.fetchQuotaStatus())
				}
			}
			if m.showRateLimitPanel && m.rateLimitPanel != nil && !m.fetchingOAuthHealth {
				interval := m.rateLimitPanel.Config().RefreshInterval
				if m.rateLimitPanel.HasError() {
					interval = 2 * interval
				}
				if now.Sub(m.lastOAuthFetch) >= interval {
					m.fetchingOAuthHealth = true
					cmds = append(cmds, m.fetchOAuthHealth())
				}
			}
			if m.showAccountsPanel && m.accountsPanel != nil && !m.fetchingAccounts {
				interval := m.accountsPanel.Config().RefreshInterval
				if m.accountsPanel.HasError() {
					interval = 5 * time.Second
				}
				if now.Sub(m.lastAccountsFetch) >= interval {
					m.fetchingAccounts = true
					cmds = append(cmds, m.fetchAccountsStatus())
				}
			}
			// Operational dashboard panels refresh only while visible.
			// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]
			if m.showPipelinesPanel && m.pipelinesPanel != nil && !m.fetchingPipelines {
				interval := m.pipelinesPanel.Config().RefreshInterval
				if m.pipelinesPanel.HasError() {
					interval = 2 * interval
				}
				if now.Sub(m.lastPipelinesFetch) >= interval {
					m.fetchingPipelines = true
					cmds = append(cmds, m.fetchPipelinesStatus())
				}
			}
			if m.showApprovalsPanel && m.approvalsPanel != nil && !m.fetchingApprovals {
				interval := m.approvalsPanel.Config().RefreshInterval
				if m.approvalsPanel.HasError() {
					interval = 2 * interval
				}
				if now.Sub(m.lastApprovalsFetch) >= interval {
					m.fetchingApprovals = true
					cmds = append(cmds, m.fetchApprovalsStatus())
				}
			}
			if m.showWorktreesPanel && m.worktreesPanel != nil && !m.fetchingWorktrees {
				interval := m.worktreesPanel.Config().RefreshInterval
				if m.worktreesPanel.HasError() {
					interval = 5 * time.Second
				}
				if now.Sub(m.lastWorktreesFetch) >= interval {
					m.fetchingWorktrees = true
					cmds = append(cmds, m.fetchWorktreesCheckpoints())
				}
			}
		}

		cmds = append(cmds, m.tick())
		return m, tea.Batch(cmds...)

	case WorkflowStateMsg:
		m.fetchingWorkflow = false
		m.lastWorkflowFetch = time.Now()
		m.workflowState = msg.State
		m.workflowError = msg.Err
		if m.workflowPanel != nil {
			m.workflowPanel.SetData(panels.WorkflowPanelData{State: msg.State}, msg.Err)
		}
		return m, nil

	// C6-wire panel data arrivals. [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
	case QuotaStatusMsg:
		m.fetchingQuota = false
		m.lastQuotaFetch = time.Now()
		if m.quotaPanel != nil {
			m.quotaPanel.SetData(msg.Data)
		}
		return m, nil

	case OAuthHealthMsg:
		m.fetchingOAuthHealth = false
		m.lastOAuthFetch = time.Now()
		if m.rateLimitPanel != nil {
			m.rateLimitPanel.SetData(msg.Agents, msg.Err)
		}
		return m, nil

	case AccountsStatusMsg:
		m.fetchingAccounts = false
		m.lastAccountsFetch = time.Now()
		if m.accountsPanel != nil {
			m.accountsPanel.SetData(msg.Data)
		}
		return m, nil

	// Operational panel data arrivals and action results.
	// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]
	case PipelinesStatusMsg:
		m.fetchingPipelines = false
		m.lastPipelinesFetch = time.Now()
		if m.pipelinesPanel != nil {
			m.pipelinesPanel.SetData(msg.Data)
		}
		return m, nil

	case panels.PipelineCancelActionMsg:
		return m, m.cancelPipelineCmd(msg.RunID)

	case PipelineCancelResultMsg:
		if msg.Err != nil {
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "pipeline-cancel-failed-" + msg.RunID,
					Message: fmt.Sprintf("Cancel pipeline %s failed: %v", msg.RunID, msg.Err),
					Level:   components.ToastError,
				})
			}
		} else {
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "pipeline-cancel-ok-" + msg.RunID,
					Message: fmt.Sprintf("Cancellation requested for %s", msg.RunID),
					Level:   components.ToastSuccess,
				})
			}
		}
		if m.showPipelinesPanel && !m.fetchingPipelines {
			m.fetchingPipelines = true
			return m, m.fetchPipelinesStatus()
		}
		return m, nil

	case ApprovalsStatusMsg:
		m.fetchingApprovals = false
		m.lastApprovalsFetch = time.Now()
		if m.approvalsPanel != nil {
			m.approvalsPanel.SetData(msg.Data)
		}
		return m, nil

	case panels.ApprovalDecisionActionMsg:
		return m, m.decideApprovalCmd(msg.ApprovalID, msg.Approve)

	case ApprovalDecisionResultMsg:
		verb := "Denied"
		if msg.Approve {
			verb = "Approved"
		}
		if msg.Err != nil {
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "approval-decision-failed-" + msg.ApprovalID,
					Message: fmt.Sprintf("%s %s failed: %v", verb, msg.ApprovalID, msg.Err),
					Level:   components.ToastError,
				})
			}
		} else {
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "approval-decision-ok-" + msg.ApprovalID,
					Message: fmt.Sprintf("%s approval %s", verb, msg.ApprovalID),
					Level:   components.ToastSuccess,
				})
			}
		}
		if m.showApprovalsPanel && !m.fetchingApprovals {
			m.fetchingApprovals = true
			return m, m.fetchApprovalsStatus()
		}
		return m, nil

	case WorktreesCheckpointsMsg:
		m.fetchingWorktrees = false
		m.lastWorktreesFetch = time.Now()
		if m.worktreesPanel != nil {
			m.worktreesPanel.SetData(msg.Data)
		}
		return m, nil

	case panels.WorktreeCheckpointActionMsg:
		switch msg.Action {
		case "save":
			return m, m.createCheckpointCmd()
		case "restore":
			if msg.CheckpointID != "" {
				return m, m.restoreCheckpointCmd(msg.CheckpointID)
			}
		}
		return m, nil

	case CheckpointRestoreResultMsg:
		if msg.Err != nil {
			if m.toasts != nil {
				m.toasts.Push(components.Toast{
					ID:      "checkpoint-restore-failed-" + msg.CheckpointID,
					Message: fmt.Sprintf("Restore checkpoint %s failed: %v", msg.CheckpointID, msg.Err),
					Level:   components.ToastError,
				})
			}
		} else {
			if m.toasts != nil {
				toastMsg := fmt.Sprintf("Restored checkpoint %s", msg.CheckpointID)
				if msg.TargetSession != "" {
					toastMsg = fmt.Sprintf("Restored checkpoint %s -> %s", msg.CheckpointID, msg.TargetSession)
				}
				m.toasts.Push(components.Toast{
					ID:      "checkpoint-restore-ok-" + msg.CheckpointID,
					Message: toastMsg,
					Level:   components.ToastSuccess,
				})
			}
		}
		if m.showWorktreesPanel && !m.fetchingWorktrees {
			m.fetchingWorktrees = true
			return m, m.fetchWorktreesCheckpoints()
		}
		return m, nil

	case RefreshMsg:
		// Trigger a coordinated refresh across subsystems (coalesced to avoid pile-up).
		return m, tea.Batch(m.fullRefresh(false)...)

	case SessionDataWithOutputMsg:
		if !m.acceptUpdate(refreshSession, msg.Gen) {
			return m, nil
		}
		followUp := m.finishSessionFetch()
		m.sessionFetchLatency = msg.Duration

		if msg.Err != nil {
			// Ignore coalescing cancellations; we'll immediately re-fetch if pending.
			if !errors.Is(msg.Err, context.Canceled) {
				m.err = msg.Err
			}
			return m, followUp
		}

		// Track activity when new pane output arrives (fixes #32)
		if len(msg.Outputs) > 0 {
			m.lastActivity = time.Now()
			m.activityState = StateActive
		}

		m.err = nil
		m.lastRefresh = time.Now()
		m.markUpdated(refreshSession, time.Now())

		{
			prevSelectedID := ""
			if m.cursor >= 0 && m.cursor < len(m.panes) {
				prevSelectedID = m.panes[m.cursor].ID
			}

			m.panes = tmux.SortPanesByTopology(msg.Panes)
			if m.historyPanel != nil {
				m.historyPanel.SetPanes(m.panes)
			}

			// Retain status only for panes still present. Stable tmux pane IDs keep
			// state attached to the same physical pane across index/window moves.
			newPaneStatus := make(map[string]PaneStatus, len(m.panes))
			for _, p := range m.panes {
				key := paneStatusKey(p)
				if ps, ok := m.paneStatus[key]; ok {
					newPaneStatus[key] = ps
				}
			}
			m.paneStatus = newPaneStatus

			m.updateStats()
			m.paneOutputCaptureCursor = msg.NextCaptureCursor

			if prevSelectedID != "" {
				for i := range m.panes {
					if m.panes[i].ID == prevSelectedID {
						m.cursor = i
						break
					}
				}
			}
			if len(m.panes) > 0 && m.cursor >= len(m.panes) {
				m.cursor = len(m.panes) - 1
			}
			if m.cursor < 0 {
				m.cursor = 0
			}

			if m.paneOutputCache == nil {
				m.paneOutputCache = make(map[string]string)
			}
			if m.paneOutputLastCaptured == nil {
				m.paneOutputLastCaptured = make(map[string]time.Time)
			}
			if m.renderedOutputCache == nil {
				m.renderedOutputCache = make(map[string]string)
			}

			// Cleanup caches for stale panes
			validPaneIDs := make(map[string]bool, len(m.panes))
			for _, p := range m.panes {
				validPaneIDs[p.ID] = true
			}
			for id := range m.paneOutputCache {
				if !validPaneIDs[id] {
					delete(m.paneOutputCache, id)
				}
			}
			for id := range m.paneOutputLastCaptured {
				if !validPaneIDs[id] {
					delete(m.paneOutputLastCaptured, id)
				}
			}
			for id := range m.renderedOutputCache {
				if !validPaneIDs[id] {
					delete(m.renderedOutputCache, id)
				}
			}
			for id := range m.paneObservations {
				if !validPaneIDs[id] {
					delete(m.paneObservations, id)
				}
			}
			for id := range m.localPerfByPaneID {
				if !validPaneIDs[id] {
					delete(m.localPerfByPaneID, id)
				}
			}
			for id := range m.velocityByPaneID {
				if !validPaneIDs[id] {
					delete(m.velocityByPaneID, id)
				}
			}
			for id := range m.agentStatuses {
				if !validPaneIDs[id] {
					delete(m.agentStatuses, id)
				}
			}
			for id := range m.routingScores {
				if !validPaneIDs[id] {
					delete(m.routingScores, id)
				}
			}
			for id := range m.costInputTokens {
				if !validPaneIDs[id] {
					delete(m.costInputTokens, id)
				}
			}
			for id := range m.costOutputTokens {
				if !validPaneIDs[id] {
					delete(m.costOutputTokens, id)
				}
			}
			for id := range m.costModels {
				if !validPaneIDs[id] {
					delete(m.costModels, id)
				}
			}
			for id := range m.costLastCosts {
				if !validPaneIDs[id] {
					delete(m.costLastCosts, id)
				}
			}
			if len(m.agentMailInboxBodyCache) > 512 {
				activeMailIDs := make(map[int]struct{})
				for _, msgs := range m.agentMailInbox {
					for _, mm := range msgs {
						activeMailIDs[mm.ID] = struct{}{}
					}
				}
				for id := range m.agentMailInboxBodyCache {
					if _, ok := activeMailIDs[id]; !ok {
						delete(m.agentMailInboxBodyCache, id)
						delete(m.agentMailInboxBodyKnown, id)
					}
				}
			}

			// Process compaction checks, context tracking, AND live status updates
			timelineUpdated := false
			for _, data := range msg.Outputs {
				prevOutput := ""
				if data.PaneID != "" {
					prevOutput = m.paneOutputCache[data.PaneID]
				}

				// Find the pane to get the variant
				var currentPane tmux.Pane
				found := false
				for _, p := range m.panes {
					if p.ID == data.PaneID {
						currentPane = p
						found = true
						break
					}
				}
				if !found {
					continue
				}

				// Map agent type and pane variant to canonical context/cost model names.
				statusAgentType := data.Observation.AgentType
				effectivePane := currentPane
				if rawType := tmux.AgentType(data.AgentType).Canonical(); rawType != "" && rawType != tmux.AgentUnknown {
					effectivePane.Type = rawType
				}
				modelName := m.resolveContextModelForPane(effectivePane)
				costModelName := m.resolveCostModelForPane(effectivePane)

				// Compute delta once (used for cost + local perf).
				delta := ""
				deltaTokens := 0
				if data.PaneID != "" && data.Output != "" {
					delta = tailDelta(prevOutput, data.Output)
					if delta != "" {
						deltaTokens = cost.EstimateTokens(delta)
					}
				}

				// Record estimated output delta tokens for cost tracking BEFORE updating caches.
				if data.PaneID != "" && data.Output != "" {
					m.recordCostOutputDelta(data.PaneID, costModelName, prevOutput, data.Output)
				}

				// Update output caches after cost tracking
				if data.PaneID != "" && data.Observation.Current.Freshness == status.FreshnessFresh {
					m.paneOutputCache[data.PaneID] = data.Output
					if !data.LastActivity.IsZero() {
						m.paneOutputLastCaptured[data.PaneID] = data.LastActivity
					}
				}

				// Get or create pane status
				paneKey := paneStatusKey(currentPane)
				ps := m.paneStatus[paneKey]

				// Local agent performance (Ollama): best-effort token rate + latency tracking.
				// This is based on output deltas and prompt history timestamps, not on Ollama's
				// API token counters, because local panes are typically launched via `ollama run`.
				if isLocalAgentType(statusAgentType) && data.PaneID != "" {
					tr := m.ensureLocalPerfTracker(data.PaneID)
					if tr != nil && deltaTokens > 0 && !data.LastActivity.IsZero() {
						tr.addOutputDelta(data.LastActivity, deltaTokens)
					}
					if tr != nil {
						tps, total, lastLat, avgLat := tr.snapshot()
						ps.LocalTokensPerSecond = tps
						ps.LocalTotalTokens = total
						ps.LocalLastLatency = lastLat
						ps.LocalAvgLatency = avgLat
						ps.LocalTPSHistory = tr.animatedTPSHistory()
					}

					// Refresh /api/ps memory occasionally and map by model name (pane variant).
					if found && currentPane.Variant != "" {
						if cmd := m.refreshOllamaPSIfNeeded(time.Now()); cmd != nil {
							cmds = append(cmds, cmd)
						}
						if m.ollamaModelMemory != nil {
							if mem, ok := m.ollamaModelMemory[currentPane.Variant]; ok {
								ps.LocalMemoryBytes = mem
							}
						}
					}
				}

				// Apply the same canonical observation used by full status refreshes;
				// the capture command has already incorporated it into the persistent
				// observer's current/last-known state machine.
				st := data.Observation.Current.Status

				state := string(st.State)
				// Rate limit check
				if st.State == status.StateError && st.ErrorType == status.ErrorRateLimit {
					state = "rate_limited"
				} else if ps.LastCompaction != nil && state != string(status.StateError) {
					state = "compacted"
				}
				ps.State = state
				ps.TokenVelocity = m.paneTokenVelocity(st)
				m.agentStatuses[st.PaneID] = st
				m.paneObservations[st.PaneID] = data.Observation
				if m.recordTimelineStatus(currentPane, st) {
					timelineUpdated = true
				}

				// Calculate context usage
				if data.Output != "" && modelName != "" {
					contextInfo := tokens.GetUsageInfo(data.Output, modelName)
					ps.ContextTokens = contextInfo.EstimatedTokens
					ps.ContextLimit = contextInfo.ContextLimit
					ps.ContextPercent = contextInfo.UsagePercent
					ps.ContextModel = modelName

					// [tui-upgrade: bd-3btd6] Update context history ring buffer for sparkline
					const maxHistoryLen = 12
					ps.ContextHistory = append(ps.ContextHistory, contextInfo.UsagePercent)
					if len(ps.ContextHistory) > maxHistoryLen {
						ps.ContextHistory = ps.ContextHistory[len(ps.ContextHistory)-maxHistoryLen:]
					}
				}

				// Compaction display — gated by [context_rotation.recovery]
				// enabled per issue #113 (m.cfg == nil before the first
				// ConfigReloadMsg runs with the default, enabled). The
				// dashboard only shows the banner; the session monitor owns
				// the recovery prompt (bd-xa7ry), so any number of open
				// dashboards never adds a sender.
				var event *status.CompactionEvent
				if data.Observation.Current.Freshness == status.FreshnessFresh && (m.cfg == nil || m.cfg.ContextRotation.Recovery.Enabled) {
					event = m.compaction.Check(data.Output, statusAgentType, paneKey)
				}

				if event != nil {
					now := time.Now()
					ps.LastCompaction = &now
					ps.State = "compacted"
				}

				m.paneStatus[paneKey] = ps
			}
			if cmd := m.rebuildPaneList(); cmd != nil {
				cmds = append(cmds, cmd)
			}
			m.recordVelocitySnapshot()
			if timelineUpdated {
				m.refreshTimelinePanel()
			}

			// Refresh cost panel from prompt history + accumulated output deltas.
			now := time.Now()
			m.updateCostFromPrompts(now)
			m.refreshCostPanel(now)
		}

		warmupCmds := append([]tea.Cmd{followUp}, cmds...)
		if msg.MetadataOnly {
			m.initialPaneSnapshotDone = true
			if cmd := m.requestSessionFetch(false); cmd != nil {
				warmupCmds = append(warmupCmds, cmd)
			}
			if cmd := m.startRendererInit(); cmd != nil {
				warmupCmds = append(warmupCmds, cmd)
			}
			if cmd := m.startConfigWatcher(); cmd != nil {
				warmupCmds = append(warmupCmds, cmd)
			}
			return m, tea.Batch(warmupCmds...)
		}

		if msg.FocusedOnly {
			m.initialFocusedPaneHydrationDone = true
			if cmd := m.requestSessionFetch(false); cmd != nil {
				warmupCmds = append(warmupCmds, cmd)
			}
		}

		if m.startupWarmupDone {
			return m, tea.Batch(warmupCmds...)
		}
		m.startupWarmupDone = true

		now := time.Now()
		if cmd := m.startRendererInit(); cmd != nil {
			warmupCmds = append(warmupCmds, cmd)
		}
		if cmd := m.startConfigWatcher(); cmd != nil {
			warmupCmds = append(warmupCmds, cmd)
		}
		if cmd := m.requestStatusesFetch(); cmd != nil {
			warmupCmds = append(warmupCmds, cmd)
		}
		warmupCmds = append(warmupCmds, m.fetchTimelineCmd())
		if m.healthStatus == "unknown" && m.healthMessage == "" {
			warmupCmds = append(warmupCmds, m.fetchHealthStatus())
		}
		warmupCmds = append(warmupCmds, m.fetchAgentMailStatus())
		if !m.fetchingMailInbox {
			m.fetchingMailInbox = true
			m.lastMailInboxFetch = now
			warmupCmds = append(warmupCmds, m.fetchAgentMailInboxes())
		}
		if !m.fetchingPTHealth {
			m.fetchingPTHealth = true
			warmupCmds = append(warmupCmds, m.fetchPTHealthStatesCmd())
		}
		if !m.fetchingPendingRot {
			m.fetchingPendingRot = true
			m.lastPendingFetch = now
			warmupCmds = append(warmupCmds, m.fetchPendingRotations())
		}
		if !m.fetchingCheckpoint {
			m.fetchingCheckpoint = true
			m.lastCheckpointFetch = now
			warmupCmds = append(warmupCmds, m.fetchCheckpointStatus())
		}
		if !m.fetchingHandoff {
			m.fetchingHandoff = true
			m.lastHandoffFetch = now
			warmupCmds = append(warmupCmds, m.fetchHandoffCmd())
		}
		if !m.fetchingSpawn {
			m.fetchingSpawn = true
			m.lastSpawnFetch = now
			warmupCmds = append(warmupCmds, m.fetchSpawnStateCmd())
		}

		return m, tea.Batch(warmupCmds...)

	case StatusUpdateMsg:
		if !m.acceptUpdate(refreshStatus, msg.Gen) {
			return m, nil
		}
		followUp := m.finishStatusesFetch()
		m.statusFetchLatency = msg.Duration
		m.statusFetchErr = msg.Err
		paneByID := make(map[string]tmux.Pane)
		for _, p := range m.panes {
			paneByID[p.ID] = p
		}

		// Best-effort refresh of Ollama /api/ps, only if we have any local panes.
		hasOllama := false
		for _, p := range m.panes {
			if p.Type.Canonical() == tmux.AgentOllama {
				hasOllama = true
				break
			}
		}
		if hasOllama {
			if cmd := m.refreshOllamaPSIfNeeded(msg.Time); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}

		// Status refreshes are authoritative. Clear the previous live-status snapshot
		// before applying the latest detector results so errors/partial responses do
		// not leave stale activity badges, output, or token velocity visible.
		m.clearAllPaneLiveStatus()

		timelineUpdated := false
		for _, paneObservation := range msg.Observation.Panes {
			st := paneObservation.Current.Status
			pane, ok := paneByID[st.PaneID]
			if !ok {
				continue
			}

			paneKey := paneStatusKey(pane)
			ps := m.paneStatus[paneKey]
			state := string(st.State)

			// Rate limit should be shown with special indicator
			if st.State == status.StateError && st.ErrorType == status.ErrorRateLimit {
				state = "rate_limited"
			} else if ps.LastCompaction != nil && state != string(status.StateError) {
				// Compaction warning should override idle/working but not errors
				state = "compacted"
			}
			ps.State = state

			// Pre-calculate token velocity
			ps.TokenVelocity = m.paneTokenVelocity(st)

			// Local perf snapshot + memory enrichment (Ollama panes only).
			if pane.Type.Canonical() == tmux.AgentOllama {
				if tr := m.ensureLocalPerfTracker(st.PaneID); tr != nil {
					tps, total, lastLat, avgLat := tr.snapshot()
					ps.LocalTokensPerSecond = tps
					ps.LocalTotalTokens = total
					ps.LocalLastLatency = lastLat
					ps.LocalAvgLatency = avgLat
					ps.LocalTPSHistory = tr.animatedTPSHistory()
				}
				if hasOllama && m.ollamaModelMemory != nil && pane.Variant != "" {
					if mem, ok := m.ollamaModelMemory[pane.Variant]; ok {
						ps.LocalMemoryBytes = mem
					}
				}
			}

			m.paneStatus[paneKey] = ps
			m.agentStatuses[st.PaneID] = st
			m.paneObservations[st.PaneID] = paneObservation
			if m.recordTimelineStatus(pane, st) {
				timelineUpdated = true
			}

			// Cache expensive markdown rendering
			if st.LastOutput != "" && m.renderer != nil {
				rendered, err := m.renderer.Render(st.LastOutput)
				if err == nil {
					if m.renderedOutputCache == nil {
						m.renderedOutputCache = make(map[string]string)
					}
					m.renderedOutputCache[st.PaneID] = rendered
				}
			}
		}
		m.recordVelocitySnapshot()
		if timelineUpdated {
			m.refreshTimelinePanel()
		}
		if msg.Err == nil {
			m.markUpdated(refreshStatus, msg.Time)
		}
		m.lastRefresh = msg.Time
		m.refreshBackpressure()
		if cmd := m.rebuildPaneList(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// Also refresh health data after status update.
		cmds = append(cmds, followUp, m.fetchHealthCmd())
		return m, tea.Batch(cmds...)

	case HealthUpdateMsg:
		if !m.acceptUpdate(refreshHealth, msg.Gen) {
			return m, nil
		}
		m.clearAllPaneHealthDetails()
		if msg.Err != nil || msg.Health == nil {
			m.refreshBackpressure()
			return m, m.rebuildPaneList()
		}

		// Build physical-pane lookup for the current topology.
		paneByID := make(map[string]tmux.Pane)
		for _, p := range m.panes {
			paneByID[p.ID] = p
		}

		// Apply the latest authoritative health snapshot.
		for paneID, healthInfo := range msg.Health {
			pane, ok := paneByID[paneID]
			if !ok {
				continue
			}

			paneKey := paneStatusKey(pane)
			ps := m.paneStatus[paneKey]
			ps.HealthStatus = healthInfo.Status
			ps.HealthIssues = healthInfo.Issues
			ps.RestartCount = healthInfo.RestartCount
			ps.UptimeSeconds = healthInfo.Uptime
			m.paneStatus[paneKey] = ps
		}
		m.refreshBackpressure()
		return m, m.rebuildPaneList()

	case ConfigReloadMsg:
		if msg.Config != nil {
			m.applyConfig(msg.Config)
		}
		return m, m.subscribeToConfig()

	case ConfigWatcherReadyMsg:
		if msg.Err == nil && msg.Closer != nil {
			if msg.installed {
				if m.configWatcher.isClosed() {
					return m, nil
				}
			} else if !m.configWatcher.installCloser(msg.Closer) {
				return m, nil
			}
			return m, m.subscribeToConfig()
		}
		return m, nil

	case RendererReadyMsg:
		if msg.Renderer != nil {
			m.renderer = msg.Renderer
			m.renderedOutputCache = make(map[string]string)
		}
		return m, nil

	case HealthCheckMsg:
		m.healthStatus = msg.Status
		m.healthMessage = msg.Message
		return m, nil

	case ScanStatusMsg:
		if !m.acceptUpdate(refreshScan, msg.Gen) {
			return m, nil
		}
		followUp := m.finishScanFetch()
		if msg.Err != nil && errors.Is(msg.Err, context.Canceled) {
			return m, followUp
		}

		// Only update badge state if the scan actually produced a new result.
		if msg.Status != "" {
			m.scanStatus = msg.Status
			m.scanTotals = msg.Totals
			m.scanDuration = msg.Duration
			m.markUpdated(refreshScan, time.Now())
		}
		return m, followUp

	case OllamaPSResultMsg:
		m.fetchingOllamaPS = false
		m.ollamaPSError = msg.Err
		if msg.Err != nil {
			m.applyOllamaMemorySnapshot(nil)
		} else {
			m.applyOllamaMemorySnapshot(msg.Memory)
		}
		return m, nil

	case AgentMailUpdateMsg:
		if !m.acceptUpdate(refreshAgentMail, msg.Gen) {
			return m, nil
		}
		m.agentMailAvailable = msg.Available
		m.agentMailConnected = msg.Connected
		m.agentMailArchiveFound = msg.ArchiveFound
		if msg.Available && msg.Connected {
			m.agentMailLocks = msg.Locks
			m.agentMailLockInfo = append([]AgentMailLockInfo(nil), msg.LockInfo...)
		} else {
			m.agentMailLocks = 0
			m.agentMailLockInfo = nil
		}
		m.markUpdated(refreshAgentMail, time.Now())
		m.syncMailInboxPanel()
		return m, nil

	case AgentMailInboxSummaryMsg:
		if !m.acceptUpdate(refreshAgentMailInbox, msg.Gen) {
			return m, nil
		}
		now := time.Now()
		m.fetchingMailInbox = false
		m.lastMailInboxFetch = now
		project := agentmail.CanonicalProjectKey(msg.ProjectKey)
		m.agentMailInbox = make(map[string][]agentmail.InboxMessage, len(msg.Inboxes))
		m.agentMailInboxErrors = make(map[string]error, len(msg.InboxErrors))
		for paneID, err := range msg.InboxErrors {
			if err != nil {
				m.agentMailInboxErrors[paneID] = err
			}
		}
		if len(m.agentMailInboxErrors) > 0 {
			m.agentMailInboxSummaryErr = nil
		} else {
			m.agentMailInboxSummaryErr = msg.Err
		}
		for paneID, inbox := range msg.Inboxes {
			m.agentMailInbox[paneID] = m.hydrateInboxBodies(inbox)
		}
		m.agentMailAgents = make(map[string]string, len(msg.AgentMap))
		for paneID, agentName := range msg.AgentMap {
			m.agentMailAgents[paneID] = agentName
		}

		// Each summary is authoritative for the current unread badge state.
		for idx, ps := range m.paneStatus {
			ps.MailUnread = 0
			ps.MailUrgent = 0
			m.paneStatus[idx] = ps
		}

		// Build physical-pane lookup for the current topology.
		paneByID := make(map[string]tmux.Pane)
		for _, p := range m.panes {
			paneByID[p.ID] = p
		}

		// Calculate totals and update per-pane status.
		// Partial fetch failures still contribute successful fresh results instead
		// of leaving the previous summary visible.
		unread := 0
		urgent := 0
		attentionFeed := robot.GetAttentionFeed()
		for paneID, msgs := range m.agentMailInbox {
			paneUnread := 0
			paneUrgent := 0
			toAgent := m.agentMailAgents[paneID]
			recipient := strings.ToLower(toAgent)
			for _, mm := range msgs {
				if mm.ReadAt == nil {
					paneUnread++
					if strings.EqualFold(mm.Importance, "urgent") {
						paneUrgent++
					}
				} else if !mm.PendingAck() {
					continue
				}

				delivery := mailDelivery{project, recipient, mm.ID}
				if _, seen := m.seenMailDeliveries[delivery]; seen {
					continue
				}
				m.seenMailDeliveries[delivery] = struct{}{}
				threadID := ""
				if mm.ThreadID != nil {
					threadID = *mm.ThreadID
				}
				if mm.PendingAck() {
					attentionFeed.PublishMailAckRequired(msg.ProjectKey, mm.From, toAgent, mm.Subject, mm.ID, threadID)
				} else {
					attentionFeed.PublishMailPending(msg.ProjectKey, mm.From, toAgent, mm.Subject, mm.ID, threadID)
				}
			}
			unread += paneUnread
			urgent += paneUrgent

			if pane, ok := paneByID[paneID]; ok {
				paneKey := paneStatusKey(pane)
				ps := m.paneStatus[paneKey]
				ps.MailUnread = paneUnread
				ps.MailUrgent = paneUrgent
				m.paneStatus[paneKey] = ps
			}
		}
		m.pruneMailDeliveries(project, msg)
		m.agentMailUnread = unread
		m.agentMailUrgent = urgent
		m.markUpdated(refreshAgentMailInbox, now)
		m.syncMailInboxPanel()
		m.refreshBackpressure()
		return m, m.selectedPaneInboxDetailCmd()

	case AgentMailInboxDetailMsg:
		if !m.acceptUpdate(refreshAgentMailInboxDetail, msg.Gen) {
			return m, nil
		}
		if msg.Skipped {
			return m, nil
		}
		if msg.Err != nil {
			m.agentMailInboxErrors[msg.PaneID] = msg.Err
		} else {
			delete(m.agentMailInboxErrors, msg.PaneID)
			m.rememberInboxBodies(msg.Messages)
			m.agentMailInbox[msg.PaneID] = mergeInboxBodies(m.agentMailInbox[msg.PaneID], msg.Messages)
			m.markUpdated(refreshAgentMailInboxDetail, time.Now())
		}
		m.syncMailInboxPanel()
		return m, nil

	case panels.MailInboxPreviewRequestMsg:
		if msg.PaneID == "" || m.agentMailInboxBodyKnown[msg.MessageID] {
			return m, nil
		}
		for _, pane := range m.panes {
			if pane.ID == msg.PaneID {
				return m, m.fetchAgentMailInboxDetails(pane)
			}
		}
		return m, nil

	case CheckpointUpdateMsg:
		if !m.acceptUpdate(refreshCheckpoint, msg.Gen) {
			return m, nil
		}
		m.fetchingCheckpoint = false
		m.lastCheckpointFetch = time.Now()
		if msg.Err != nil {
			m.checkpointError = msg.Err
			// Clear stale data on error
			m.checkpointCount = 0
			m.checkpointStatus = "none"
			m.latestCheckpoint = nil
		} else {
			m.checkpointCount = msg.Count
			m.latestCheckpoint = msg.Latest
			m.checkpointStatus = msg.Status
			m.checkpointError = nil
			m.markUpdated(refreshCheckpoint, time.Now())
		}
		return m, nil

	case RanoNetworkUpdateMsg:
		if !m.acceptUpdate(refreshRanoNetwork, msg.Gen) {
			return m, nil
		}
		m.fetchingRanoNetwork = false
		m.lastRanoNetworkFetch = time.Now()
		if m.ranoNetworkPanel != nil {
			m.ranoNetworkPanel.SetData(msg.Data)
		}
		if msg.Data.Error == nil {
			m.markUpdated(refreshRanoNetwork, time.Now())
		}
		return m, nil

	case RCHStatusUpdateMsg:
		if !m.acceptUpdate(refreshRCH, msg.Gen) {
			return m, nil
		}
		m.fetchingRCH = false
		m.lastRCHFetch = time.Now()
		if m.rchPanel != nil {
			m.rchPanel.SetData(msg.Data)
		}
		if msg.Data.Error == nil {
			m.markUpdated(refreshRCH, time.Now())
		}
		wasActive := m.rchActive
		m.rchActive = rchStatusActive(msg.Data.Status)
		if m.rchRefreshInterval == RCHIdleRefreshInterval || m.rchRefreshInterval == RCHActiveRefreshInterval {
			if m.rchActive {
				m.rchRefreshInterval = RCHActiveRefreshInterval
			} else if wasActive && !m.rchActive {
				m.rchRefreshInterval = RCHIdleRefreshInterval
			}
		}
		return m, nil

	case DCGStatusUpdateMsg:
		if !m.acceptUpdate(refreshDCG, msg.Gen) {
			return m, nil
		}
		m.fetchingDCG = false
		m.lastDCGFetch = time.Now()
		m.dcgEnabled = msg.Enabled
		if msg.Err != nil {
			m.dcgAvailable = false
			m.dcgVersion = ""
			m.dcgBlocked = 0
			m.dcgLastBlocked = ""
			m.dcgError = msg.Err
		} else {
			m.dcgAvailable = msg.Available
			m.dcgVersion = msg.Version
			m.dcgBlocked = msg.Blocked
			m.dcgLastBlocked = msg.LastBlocked
			m.dcgError = nil
			m.markUpdated(refreshDCG, time.Now())
		}
		return m, nil

	case PendingRotationsUpdateMsg:
		if !m.acceptUpdate(refreshPendingRotations, msg.Gen) {
			return m, nil
		}
		m.fetchingPendingRot = false
		m.lastPendingFetch = time.Now()
		m.pendingRotationsErr = msg.Err
		if msg.Err != nil {
			m.pendingRotations = nil
		} else {
			m.pendingRotations = msg.Pending
			m.markUpdated(refreshPendingRotations, time.Now())
		}
		// Update the panel with the new data
		if m.rotationConfirmPanel != nil {
			m.rotationConfirmPanel.SetData(m.pendingRotations, m.pendingRotationsErr)
		}
		m.refreshBackpressure()
		return m, nil

	case panels.RotationConfirmActionMsg:
		// Handle rotation confirmation action from the panel
		return m, m.executeRotationConfirmAction(msg.AgentID, msg.Action)

	case RotationConfirmResultMsg:
		// Handle the result of a rotation confirmation action
		if msg.Err != nil {
			m.healthMessage = fmt.Sprintf("Rotation action failed: %v", msg.Err)
		} else if !msg.Success {
			m.healthMessage = msg.Message
		} else {
			m.healthMessage = msg.Message
		}
		// Refresh the pending rotations list
		return m, m.fetchPendingRotations()

	case HandoffUpdateMsg:
		if !m.acceptUpdate(refreshHandoff, msg.Gen) {
			return m, nil
		}
		m.fetchingHandoff = false
		m.lastHandoffFetch = time.Now()
		m.handoffError = msg.Err
		m.handoffGoal = msg.Goal
		m.handoffNow = msg.Now
		m.handoffAge = msg.Age
		m.handoffPath = msg.Path
		m.handoffStatus = msg.Status
		if msg.Err == nil {
			m.markUpdated(refreshHandoff, time.Now())
		}
		return m, nil

	case CheckpointCreatedMsg:
		if msg.Err != nil {
			m.checkpointError = msg.Err
		} else {
			// Refresh checkpoint status after creation
			m.latestCheckpoint = msg.Checkpoint
			m.checkpointCount++
			m.checkpointStatus = "recent"
			m.checkpointError = nil
		}
		if m.showWorktreesPanel && !m.fetchingWorktrees {
			m.fetchingWorktrees = true
			return m, m.fetchWorktreesCheckpoints()
		}
		return m, nil

	case tea.MouseMsg:
		// Track activity for adaptive tick rate
		m.lastActivity = time.Now()
		m.activityState = StateActive

		// Log mouse events in debug mode
		if os.Getenv("NTM_DEBUG") == "1" {
			log.Printf("mouse: button=%d x=%d y=%d action=%v", msg.Button, msg.X, msg.Y, msg.Action)
		}

		// Handle mouse wheel for scrolling pane selection
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			if m.cursor > 0 {
				m.cursor--
				m.paneList.Select(m.cursor)
			}
			return m, m.selectedPaneInboxDetailCmd()
		case tea.MouseButtonWheelDown:
			if m.cursor < len(m.panes)-1 {
				m.cursor++
				m.paneList.Select(m.cursor)
			}
			return m, m.selectedPaneInboxDetailCmd()
		case tea.MouseButtonLeft:
			if msg.Action == tea.MouseActionPress {
				// Click to dismiss toasts (individual toast hit-testing)
				if m.toasts != nil && m.toasts.Count() > 0 {
					headerHeight := lipgloss.Height(m.renderHeaderSection())
					footerHeight := lipgloss.Height(m.renderFooterSection())
					toastMetrics := m.toastRenderMetrics(headerHeight, footerHeight)
					contentHeight := m.contentHeightBudget(headerHeight, footerHeight, toastMetrics.height)
					toastTop := headerHeight + contentHeight
					toastBottom := toastTop + toastMetrics.height

					if toastMetrics.width > 0 &&
						msg.X >= toastMetrics.left &&
						msg.X < toastMetrics.left+toastMetrics.width &&
						msg.Y >= toastTop &&
						msg.Y < toastBottom {
						// Find which toast was clicked based on Y position within the rendered stack.
						toastID := m.toasts.ToastAtPosition(msg.Y - toastTop)
						if toastID != "" {
							m.toasts.Dismiss(toastID)
						} else {
							// Click in toast area but not on a specific toast - dismiss all
							m.toasts.DismissAll()
						}
						return m, nil
					}
				}
				// Click on pane list to select (left side of dashboard)
				if msg.X < m.width/4 && msg.Y > 3 {
					// Map Y position to pane index (rough heuristic)
					paneIndex := (msg.Y - 4) / 2
					if paneIndex >= 0 && paneIndex < len(m.panes) {
						m.setFocusedPanel(PanelPaneList)
						m.cursor = paneIndex
						m.paneList.Select(m.cursor)
						return m, m.selectedPaneInboxDetailCmd()
					}
				}
			}
		}
		return m, nil

	case tea.KeyMsg:
		// Track activity for adaptive tick rate (fixes #32)
		m.lastActivity = time.Now()
		m.activityState = StateActive
		paneListKeyHandled := false

		// Handle help overlay: Esc or ? closes it
		if m.showHelp {
			if msg.String() == "esc" || msg.String() == "?" {
				m.showHelp = false
			}
			return m, nil
		}

		if m.showToastHistory {
			if msg.String() == "esc" || key.Matches(msg, dashKeys.ToastHistory) {
				m.showToastHistory = false
				return m, nil
			}
			if msg.String() == "c" && m.toasts != nil {
				m.toasts.ClearHistory()
				return m, nil
			}
			if key.Matches(msg, dashKeys.ToastDismiss) && m.toasts != nil {
				m.toasts.DismissNewest()
				return m, nil
			}
			return m, nil
		}

		// [tui-upgrade: bd-uz09d] Handle spawn wizard overlay input
		if m.showSpawnWizard && m.spawnWizard != nil {
			updated, cmd := m.spawnWizard.Update(msg)
			m.spawnWizard = updated.(*panels.SpawnWizard)
			cmds = append(cmds, cmd)
			return m, tea.Batch(cmds...)
		}

		if m.showCassSearch {
			if msg.String() == "esc" {
				m.showCassSearch = false
			}
			return m, tea.Batch(cmds...)
		}

		// When the history panel's full-prompt preview overlay is open (either as
		// its own focused panel or hosted inside PanelSidebar in TierUltra), route
		// keys directly to it before popupMode Esc / global toggles so q/esc close
		// the preview instead of closing the popup or shifting focus.
		if m.historyPanel != nil && m.historyPanel.IsPreviewOpen() &&
			(m.focusedPanel == PanelHistory ||
				(m.focusedPanel == PanelSidebar && m.sidebarActivePanelID() == m.historyPanel.Config().ID)) {
			if !m.historyPanel.IsFocused() {
				m.historyPanel.Focus()
			}
			_, cmd := m.historyPanel.Update(msg)
			return m, cmd
		}

		// When the timeline panel's marker detail overlay is open inside the
		// sidebar, route keys directly to it before popupMode Esc / sidebar J/K /
		// global toggles so Esc/q dismiss the overlay instead of exiting.
		if m.timelinePanel != nil && m.timelinePanel.IsOverlayOpen() &&
			m.focusedPanel == PanelSidebar && m.sidebarActivePanelID() == m.timelinePanel.Config().ID {
			if !m.timelinePanel.IsFocused() {
				m.timelinePanel.Focus()
			}
			_, cmd := m.timelinePanel.Update(msg)
			return m, cmd
		}

		// Popup mode: Escape closes the overlay (exits cleanly)
		if m.popupMode && msg.String() == "esc" {
			return m, m.exitPopupOverlay()
		}

		if m.focusedPanel == PanelSidebar {
			switch msg.String() {
			case "J":
				m.cycleSidebarActivePanel(1)
				m.syncSidebarPanelFocusState()
				return m, nil
			case "K":
				m.cycleSidebarActivePanel(-1)
				m.syncSidebarPanelFocusState()
				return m, nil
			}
			m.activateSidebarPanelForKey(msg)
			m.syncSidebarPanelFocusState()
		}

		if m.focusedPanel == PanelSidebar && m.rotationConfirmPanel != nil &&
			m.sidebarActivePanelID() == m.rotationConfirmPanel.Config().ID &&
			m.rotationConfirmPanel.HasPending() {
			switch msg.String() {
			case "r", "c", "i", "p":
				var cmd tea.Cmd
				_, cmd = m.rotationConfirmPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
				return m, tea.Batch(cmds...)
			}
		}

		if m.focusedPanel == PanelSidebar && m.metricsPanel != nil &&
			m.sidebarActivePanelID() == m.metricsPanel.Config().ID {
			switch strings.ToLower(msg.String()) {
			case "c", "r", "v", "x":
				var cmd tea.Cmd
				_, cmd = m.metricsPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
				return m, tea.Batch(cmds...)
			}
		}

		if m.focusedPanel == PanelConflicts && m.conflictsPanel != nil {
			switch msg.String() {
			case "1", "2", "3":
				var cmd tea.Cmd
				_, cmd = m.conflictsPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
				return m, tea.Batch(cmds...)
			}
		}

		if key.Matches(msg, dashKeys.ViewToggle) && m.focusedPanel == PanelPaneList && m.tier >= layout.TierSplit {
			if !m.showTableView {
				m.paneList.ResetFilter()
			}
			m.showTableView = !m.showTableView
			if m.showTableView && m.paneTable == nil {
				m.paneTable = components.NewPaneTable(m.theme)
			}
			m.paneList.Select(m.cursor)
			return m, nil
		}

		if !m.showTableView && m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering {
			var cmd tea.Cmd
			m.paneList, cmd = m.paneList.Update(msg)
			m.syncCursorFromPaneList()
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			if cmd := m.selectedPaneInboxDetailCmd(); cmd != nil {
				cmds = append(cmds, cmd)
			}
			if len(cmds) > 0 {
				return m, tea.Batch(cmds...)
			}
			return m, nil
		}

		if key.Matches(msg, dashKeys.ToastHistory) && m.toastHistoryShortcutAvailable() {
			m.showToastHistory = !m.showToastHistory
			return m, nil
		}

		if key.Matches(msg, dashKeys.WorkflowToggle) {
			m.showWorkflowPanel = !m.showWorkflowPanel
			if m.showWorkflowPanel {
				if m.workflowPanel != nil {
					m.sidebarActivePanel = m.workflowPanel.Config().ID
				}
				if m.tier >= layout.TierUltra {
					m.setFocusedPanel(PanelSidebar)
				} else {
					m.setFocusedPanel(PanelDetail)
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingWorkflow {
					m.fetchingWorkflow = true
					return m, m.fetchWorkflowState()
				}
			} else {
				m.syncSidebarPanelFocusState()
				if m.focusedPanel == PanelSidebar && len(m.sidebarInteractivePanels()) == 0 {
					m.syncFocusRing()
				}
			}
			return m, nil
		}
		if m.showWorkflowPanel && m.workflowPanel != nil && m.workflowPanel.HasData() &&
			m.focusedOperationalPanelForKeys() == m.workflowPanel &&
			msg.String() == "enter" {
			_, cmd := m.workflowPanel.Update(msg)
			return m, cmd
		}

		// C6-wire panel toggles: quota ('$'), oauth/rate status ('o'),
		// accounts ('a'). [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
		if key.Matches(msg, dashKeys.QuotaToggle) {
			m.showQuotaPanel = !m.showQuotaPanel
			if m.showQuotaPanel {
				if m.quotaPanel != nil {
					m.sidebarActivePanel = m.quotaPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingQuota {
					m.fetchingQuota = true
					return m, m.fetchQuotaStatus()
				}
			} else {
				m.syncSidebarPanelFocusState()
			}
			return m, nil
		}
		if key.Matches(msg, dashKeys.RateLimitToggle) {
			m.showRateLimitPanel = !m.showRateLimitPanel
			if m.showRateLimitPanel {
				if m.rateLimitPanel != nil {
					m.sidebarActivePanel = m.rateLimitPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingOAuthHealth {
					m.fetchingOAuthHealth = true
					return m, m.fetchOAuthHealth()
				}
			} else {
				m.syncSidebarPanelFocusState()
			}
			return m, nil
		}
		if key.Matches(msg, dashKeys.AccountsToggle) && m.accountsToggleShortcutAvailable() {
			m.showAccountsPanel = !m.showAccountsPanel
			if m.showAccountsPanel {
				if m.accountsPanel != nil {
					m.sidebarActivePanel = m.accountsPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingAccounts {
					m.fetchingAccounts = true
					return m, m.fetchAccountsStatus()
				}
			} else {
				m.syncSidebarPanelFocusState()
			}
			return m, nil
		}

		// Operational dashboard panel toggles: Pipelines ('P'), Safety & Approvals ('S'),
		// Worktrees & Checkpoints ('W'), Agent Mail Inbox ('I').
		// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]
		if key.Matches(msg, dashKeys.PipelinesToggle) {
			m.showPipelinesPanel = !m.showPipelinesPanel
			if m.showPipelinesPanel {
				if m.pipelinesPanel != nil {
					m.sidebarActivePanel = m.pipelinesPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingPipelines {
					m.fetchingPipelines = true
					return m, m.fetchPipelinesStatus()
				}
			}
			m.syncSidebarPanelFocusState()
			return m, nil
		}
		if key.Matches(msg, dashKeys.ApprovalsToggle) {
			m.showApprovalsPanel = !m.showApprovalsPanel
			if m.showApprovalsPanel {
				if m.approvalsPanel != nil {
					m.sidebarActivePanel = m.approvalsPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingApprovals {
					m.fetchingApprovals = true
					return m, m.fetchApprovalsStatus()
				}
			}
			m.syncSidebarPanelFocusState()
			return m, nil
		}
		if key.Matches(msg, dashKeys.WorktreesToggle) {
			m.showWorktreesPanel = !m.showWorktreesPanel
			if m.showWorktreesPanel {
				if m.worktreesPanel != nil {
					m.sidebarActivePanel = m.worktreesPanel.Config().ID
				}
				m.syncSidebarPanelFocusState()
				if !m.fetchingWorktrees {
					m.fetchingWorktrees = true
					return m, m.fetchWorktreesCheckpoints()
				}
			}
			m.syncSidebarPanelFocusState()
			return m, nil
		}
		if key.Matches(msg, dashKeys.MailInboxToggle) {
			m.showMailInboxPanel = !m.showMailInboxPanel
			if m.showMailInboxPanel {
				if m.mailInboxPanel != nil {
					m.sidebarActivePanel = m.mailInboxPanel.Config().ID
				}
				m.syncMailInboxPanel()
				m.syncSidebarPanelFocusState()
				if !m.fetchingMailInbox {
					m.fetchingMailInbox = true
					m.lastMailInboxFetch = time.Now()
					return m, m.fetchAgentMailInboxes()
				}
			}
			m.syncSidebarPanelFocusState()
			return m, nil
		}

		// Route panel-owned action keys before global shortcuts intercept 'c' or 'enter'
		// when one of the 4 operational panels owns focus (or is surfaced in split/narrow view).
		if activeOp := m.focusedOperationalPanelForKeys(); activeOp != nil {
			switch msg.String() {
			case "j", "k", "up", "down", "x", "y", "c", "enter":
				activeOp.Focus()
				_, cmd := activeOp.Update(msg)
				return m, cmd
			}
		}

		// [tui-upgrade: bd-uz09d] Open spawn wizard with ctrl+w.
		if key.Matches(msg, dashKeys.SpawnWizard) {
			m.showSpawnWizard = true
			m.spawnWizard = panels.NewSpawnWizard(m.session, m.width, m.height)
			return m, m.spawnWizard.Init()
		}

		switch {
		case key.Matches(msg, dashKeys.NextPanel):
			m.cycleFocus(1)
			return m, nil

		case key.Matches(msg, dashKeys.PrevPanel):
			m.cycleFocus(-1)
			return m, nil
		case key.Matches(msg, dashKeys.CassSearch):
			m.showCassSearch = true
			searchW := int(float64(m.width) * 0.6)
			searchH := int(float64(m.height) * 0.6)
			m.cassSearch.SetSize(searchW, searchH)
			cmds = append(cmds, m.cassSearch.Init())
			return m, tea.Batch(cmds...)

		case key.Matches(msg, dashKeys.EnsembleModes):
			m.showEnsembleModes = true
			m.showCassSearch = false
			m.showHelp = false

			modesW := m.width - 10
			modesH := m.height - 6
			if modesW < 30 {
				modesW = 30
			}
			if modesH < 10 {
				modesH = 10
			}
			m.ensembleModes.SetSize(modesW, modesH)

			cmds = append(cmds, m.ensembleModes.Init(), m.fetchEnsembleModesData())
			return m, tea.Batch(cmds...)

		case key.Matches(msg, dashKeys.Help):
			m.showHelp = !m.showHelp
			return m, nil
		case key.Matches(msg, dashKeys.Diagnostics):
			if m.focusedPanel == PanelHistory && m.historyPanel != nil && msg.String() == "ctrl+d" {
				_, cmd := m.historyPanel.Update(msg)
				return m, cmd
			}
			m.showDiagnostics = !m.showDiagnostics
			return m, nil
		case key.Matches(msg, dashKeys.ScanToggle):
			m.scanDisabled = !m.scanDisabled
			return m, nil

		case key.Matches(msg, dashKeys.Quit):
			m.quitting = true
			// In popup mode, ensure no post-quit action (clean close).
			if m.popupMode {
				m.postQuitAction = nil
			}
			m.cleanup()
			return m, tea.Quit

		case key.Matches(msg, dashKeys.Up):
			if m.focusedPanel == PanelPaneList || m.focusedPanel == PanelDetail {
				paneListKeyHandled = m.focusedPanel == PanelPaneList
				if m.cursor > 0 {
					m.cursor--
					m.paneList.Select(m.cursor)
					if m.paneTable != nil {
						m.paneTable.Select(m.cursor)
					}
					if cmd := m.selectedPaneInboxDetailCmd(); cmd != nil {
						cmds = append(cmds, cmd)
					}
				}
			}

		case key.Matches(msg, dashKeys.Down):
			if m.focusedPanel == PanelPaneList || m.focusedPanel == PanelDetail {
				paneListKeyHandled = m.focusedPanel == PanelPaneList
				if m.cursor < len(m.panes)-1 {
					m.cursor++
					m.paneList.Select(m.cursor)
					if m.paneTable != nil {
						m.paneTable.Select(m.cursor)
					}
					if cmd := m.selectedPaneInboxDetailCmd(); cmd != nil {
						cmds = append(cmds, cmd)
					}
				}
			}

		case key.Matches(msg, dashKeys.Refresh):
			// Manual refresh (coalesced; cancels in-flight where supported)
			return m, tea.Batch(m.fullRefresh(true)...)

		case key.Matches(msg, dashKeys.ContextRefresh):
			// Force context refresh (same as regular refresh but with user intent to see context)
			return m, tea.Batch(m.fullRefresh(true)...)

		case key.Matches(msg, dashKeys.Pause):
			m.refreshPaused = !m.refreshPaused
			if !m.refreshPaused {
				return m, tea.Batch(m.fullRefresh(true)...)
			}
			return m, nil

		case key.Matches(msg, dashKeys.MailRefresh):
			// Refresh Agent Mail data
			cmds := []tea.Cmd{m.fetchAgentMailStatus()}
			if !m.fetchingMailInbox {
				m.fetchingMailInbox = true
				m.lastMailInboxFetch = time.Now()
				cmds = append(cmds, m.fetchAgentMailInboxes())
			}
			return m, tea.Batch(cmds...)

		case key.Matches(msg, dashKeys.InboxToggle):
			m.showInboxDetails = !m.showInboxDetails
			if m.showInboxDetails {
				return m, m.selectedPaneInboxDetailCmd()
			}
			return m, nil

		case key.Matches(msg, dashKeys.Checkpoint):
			// Create a new checkpoint for the session
			return m, m.createCheckpointCmd()

		case key.Matches(msg, dashKeys.ToastDismiss):
			if m.toasts != nil {
				m.toasts.DismissNewest()
			}
			return m, nil

		case key.Matches(msg, dashKeys.Zoom):
			if (m.focusedPanel == PanelPaneList || m.focusedPanel == PanelDetail) && len(m.panes) > 0 && m.cursor < len(m.panes) {
				return m, m.handlePaneZoom(m.panes[m.cursor])
			}
			// Zoom-to-source for attention panel items
			if m.focusedPanel == PanelAttention && m.attentionPanel != nil {
				if item := m.attentionPanel.SelectedItem(); item != nil {
					return m, m.handleAttentionZoom(*item)
				}
			}

		// Number quick-select
		case key.Matches(msg, dashKeys.Num1):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(1); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num2):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(2); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num3):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(3); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num4):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(4); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num5):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(5); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num6):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(6); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num7):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(7); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num8):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(8); cmd != nil {
				cmds = append(cmds, cmd)
			}
		case key.Matches(msg, dashKeys.Num9):
			paneListKeyHandled = m.focusedPanel == PanelPaneList && m.paneList.FilterState() == list.Filtering
			if cmd := m.selectByNumber(9); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		switch m.focusedPanel {
		case PanelPaneList:
			if !paneListKeyHandled && !m.showTableView {
				var cmd tea.Cmd
				m.paneList, cmd = m.paneList.Update(msg)
				m.syncCursorFromPaneList()
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
				if cmd := m.selectedPaneInboxDetailCmd(); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}

		case PanelHistory:
			if m.historyPanel != nil {
				var cmd tea.Cmd
				_, cmd = m.historyPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		case PanelSidebar:
			if ref, ok := m.sidebarActivePanelRef(); ok {
				var cmd tea.Cmd
				_, cmd = ref.panel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		case PanelBeads:
			if m.beadsPanel != nil {
				var cmd tea.Cmd
				_, cmd = m.beadsPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		case PanelAlerts:
			if m.alertsPanel != nil {
				var cmd tea.Cmd
				_, cmd = m.alertsPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		case PanelAttention:
			if m.attentionPanel != nil {
				var cmd tea.Cmd
				_, cmd = m.attentionPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		case PanelConflicts:
			if m.conflictsPanel != nil {
				var cmd tea.Cmd
				_, cmd = m.conflictsPanel.Update(msg)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		}

	}

	// The spawn wizard's huh forms complete through their own internal
	// messages (next-field, next-group, field refreshes), which the forms
	// return as commands rather than receiving as key presses. Key input is
	// routed to the overlay in the tea.KeyMsg branch above; every other
	// message the switch did not consume must still reach the open wizard or
	// the form never advances (#318).
	if cmd := m.forwardToSpawnWizard(msg); cmd != nil {
		cmds = append(cmds, cmd)
	}

	if len(cmds) > 0 {
		return m, tea.Batch(cmds...)
	}
	return m, nil
}

// forwardToSpawnWizard delivers a non-key message to the open spawn wizard
// and returns the command it produced. Key presses are handled by the
// dedicated tea.KeyMsg branch in Update and are never forwarded twice; with
// no wizard open the message is ignored. The wizard's own completion message
// closes the overlay before Update reaches this point, so a finished form is
// never fed its own SpawnWizardDoneMsg and cannot re-trigger the spawn.
func (m *Model) forwardToSpawnWizard(msg tea.Msg) tea.Cmd {
	if !m.showSpawnWizard || m.spawnWizard == nil {
		return nil
	}
	if _, isKey := msg.(tea.KeyMsg); isKey {
		return nil
	}
	updated, cmd := m.spawnWizard.Update(msg)
	if wizard, ok := updated.(*panels.SpawnWizard); ok {
		m.spawnWizard = wizard
	}
	return cmd
}

func (m *Model) selectByNumber(n int) tea.Cmd {
	idx := n - 1
	if idx >= 0 && idx < len(m.panes) {
		m.cursor = idx
		if m.paneList.Index() != m.cursor {
			m.paneList.Select(m.cursor)
		}
		if m.paneTable != nil {
			m.paneTable.Select(m.cursor)
		}
		return m.selectedPaneInboxDetailCmd()
	}
	return nil
}

func (m *Model) cycleFocus(dir int) {
	if dir == 0 {
		m.syncFocusRing()
		return
	}

	m.refreshFocusRing()

	previous := m.focusedPanel
	if dir > 0 {
		m.focusRing.Next()
	} else {
		m.focusRing.Prev()
	}

	current := m.focusRing.Current()
	if current.ID == "" {
		return
	}

	m.focusedPanel = current.Panel
	m.syncSidebarPanelFocusState()
	m.syncFocusAnimations()
	if previous != m.focusedPanel {
		logFocusf("focus: %s -> %s", panelIDString(previous), current.ID)
	}
}

func (m *Model) updateStats() {
	m.claudeCount = 0
	m.codexCount = 0
	m.geminiCount = 0
	m.grokCount = 0
	m.ompCount = 0
	m.piCount = 0
	m.opencodeCount = 0
	m.antigravityCount = 0
	m.cursorCount = 0
	m.windsurfCount = 0
	m.aiderCount = 0
	m.ollamaCount = 0
	m.userCount = 0

	for _, p := range m.panes {
		switch p.Type.Canonical() {
		case tmux.AgentClaude:
			m.claudeCount++
		case tmux.AgentCodex:
			m.codexCount++
		case tmux.AgentGemini:
			m.geminiCount++
		case tmux.AgentGrok:
			m.grokCount++
		case tmux.AgentOmp:
			m.ompCount++
		case tmux.AgentPi:
			m.piCount++
		case tmux.AgentOpencode:
			m.opencodeCount++
		case tmux.AgentAntigravity:
			m.antigravityCount++
		case tmux.AgentCursor:
			m.cursorCount++
		case tmux.AgentWindsurf:
			m.windsurfCount++
		case tmux.AgentAider:
			m.aiderCount++
		case tmux.AgentOllama:
			m.ollamaCount++
		default:
			m.userCount++
		}
	}
	m.refreshBackpressure()
}

func (m *Model) refreshBackpressure() {
	m.backpressure = m.computeBackpressureSnapshot()
}

func backpressureDecisionRank(d backpressure.Decision) int {
	switch d {
	case backpressure.DecisionCoalesce:
		return 1
	case backpressure.DecisionDefer:
		return 2
	case backpressure.DecisionDegrade:
		return 3
	default:
		return 0
	}
}

func (m Model) effectiveBackpressure() backpressure.BackpressureSnapshot {
	if len(m.panes) == 0 {
		return backpressure.BackpressureSnapshot{
			Success:  true,
			Decision: backpressure.DecisionOK,
		}
	}
	live := m.computeBackpressureSnapshot()
	if backpressureDecisionRank(m.backpressure.Decision) > backpressureDecisionRank(live.Decision) {
		return m.backpressure
	}
	return live
}

func (m Model) computeBackpressureSnapshot() backpressure.BackpressureSnapshot {
	if len(m.panes) == 0 {
		return backpressure.BackpressureSnapshot{
			Success:  true,
			Decision: backpressure.DecisionOK,
		}
	}

	thresholds := backpressure.DefaultThresholds()

	captureLatencyMS := m.sessionFetchLatency.Milliseconds()
	if statusMS := m.statusFetchLatency.Milliseconds(); statusMS > captureLatencyMS {
		captureLatencyMS = statusMS
	}

	var rateLimitedPanes, errorPanes, stalledOrWarnPanes int
	var maxContextPct float64
	for _, p := range m.panes {
		ps, hasPS := m.paneStatus[paneStatusKey(p)]
		st, hasAS := m.agentStatuses[p.ID]

		stateStr := strings.ToLower(strings.TrimSpace(ps.State))
		switch {
		case stateStr == "rate_limited" || (hasAS && st.State == status.StateError && st.ErrorType == status.ErrorRateLimit):
			rateLimitedPanes++
		case stateStr == "error" || ps.HealthStatus == "error" || (hasAS && st.State == status.StateError):
			errorPanes++
		case stateStr == "stalled" || stateStr == "compacted" || ps.HealthStatus == "warning":
			stalledOrWarnPanes++
		}
		if hasPS && ps.ContextPercent > maxContextPct {
			maxContextPct = ps.ContextPercent
		}
	}

	var critAlerts, warnAlerts int
	for _, a := range m.activeAlerts {
		switch a.Severity {
		case alerts.SeverityCritical:
			critAlerts++
		case alerts.SeverityWarning:
			warnAlerts++
		}
	}

	droppedSignal := int64(stalledOrWarnPanes + warnAlerts)
	if m.agentMailUrgent > 0 {
		droppedSignal++
	}

	inputs := make([]backpressure.SurfaceInput, 0, 3)
	inputs = append(inputs, backpressure.SurfaceInput{
		Surface:       backpressure.SurfaceTmuxCapture,
		Session:       m.session,
		Command:       "pane-capture",
		QueueDepth:    len(m.panes),
		QueueCapacity: thresholds.QueueDepthCritical,
		DroppedCount:  droppedSignal,
		LatencyMS:     captureLatencyMS,
		SourceLoaded:  true,
	})

	faultWeight := rateLimitedPanes + errorPanes + critAlerts + len(m.pendingRotations)
	var healthLatencyMS int64
	switch {
	case faultWeight >= 3 || (len(m.panes) >= 2 && (rateLimitedPanes+errorPanes) == len(m.panes)):
		healthLatencyMS = thresholds.LatencyCriticalMS
	case faultWeight >= 1:
		healthLatencyMS = thresholds.LatencyWarnMS
	}
	if maxContextPct > 0 || healthLatencyMS > 0 {
		inputs = append(inputs, backpressure.SurfaceInput{
			Surface:       backpressure.SurfaceProfiler,
			Session:       m.session,
			Command:       "pane-health",
			QueueDepth:    int(maxContextPct),
			QueueCapacity: 100,
			LatencyMS:     healthLatencyMS,
			SourceLoaded:  true,
		})
	}

	if ntmevents.DefaultBus != nil {
		inflight, semUsed, semCap := ntmevents.DefaultBus.QueueMetrics()
		busDepth := inflight
		if semUsed > busDepth {
			busDepth = semUsed
		}
		inputs = append(inputs, backpressure.SurfaceInput{
			Surface:       backpressure.SurfaceRobot,
			Session:       m.session,
			Command:       "event-bus",
			QueueDepth:    busDepth,
			QueueCapacity: semCap,
			SourceLoaded:  true,
		})
	}

	return backpressure.Evaluate(inputs, backpressure.SnapshotOptions{
		Thresholds: thresholds,
	})
}

func (m *Model) seedInitialPanes(panesWithActivity []tmux.PaneActivity) {
	if len(panesWithActivity) == 0 {
		return
	}

	seeded := make([]tmux.Pane, 0, len(panesWithActivity))
	for _, pane := range panesWithActivity {
		seeded = append(seeded, pane.Pane)
	}
	m.panes = tmux.SortPanesByTopology(seeded)
	if m.historyPanel != nil {
		m.historyPanel.SetPanes(m.panes)
	}
	m.initialPaneSnapshotDone = true
	m.updateStats()
	_ = m.rebuildPaneList()
	m.lastRefresh = time.Now()
}

// updateTickerData updates the ticker panel with current dashboard data
func (m *Model) updateTickerData() {
	// Count active agents (those with any known status, not just "working")
	// "Active" means status has been determined - could be working, idle, error, or compacted
	// This gives a more accurate picture than only counting actively working agents
	activeAgents := 0
	for _, ps := range m.paneStatus {
		// Count as active if state is known (non-empty)
		// Empty or missing state means status detection hasn't run yet
		if ps.State != "" {
			activeAgents++
		}
	}
	// Fallback: if no panes have determined status yet but we have panes, count agent panes
	// (excludes user panes which are type "user" or empty)
	// Note: We check activeAgents==0 rather than len(paneStatus)==0 because paneStatus
	// may have entries with empty State when status detection is still pending
	if activeAgents == 0 && len(m.panes) > 0 {
		// Status detection hasn't populated yet; show total agents as placeholder
		// This prevents showing "0/17" when we simply haven't fetched status yet
		activeAgents = m.claudeCount + m.codexCount + m.geminiCount + m.grokCount + m.ompCount + m.piCount + m.opencodeCount + m.antigravityCount + m.cursorCount + m.windsurfCount + m.aiderCount + m.ollamaCount
	}

	// Count alerts by severity
	var critAlerts, warnAlerts, infoAlerts int
	for _, a := range m.activeAlerts {
		switch a.Severity {
		case alerts.SeverityCritical:
			critAlerts++
		case alerts.SeverityWarning:
			warnAlerts++
		default:
			infoAlerts++
		}
	}

	// The ticker's bug counts come from the same UBS scan result the scan
	// badge renders. Only a completed scan has counts: an unavailable
	// scanner, a failed scan, or no scan yet stays "Bugs: --" rather than
	// claiming a clean tree.
	bugsScanned := false
	switch m.scanStatus {
	case "clean", "warning", "critical":
		bugsScanned = true
	}

	// Build ticker data from dashboard state
	data := panels.TickerData{
		TotalAgents:      len(m.panes),
		ActiveAgents:     activeAgents,
		ClaudeCount:      m.claudeCount,
		CodexCount:       m.codexCount,
		GeminiCount:      m.geminiCount,
		GrokCount:        m.grokCount,
		OmpCount:         m.ompCount,
		PiCount:          m.piCount,
		OpencodeCount:    m.opencodeCount,
		AntigravityCount: m.antigravityCount,
		CursorCount:      m.cursorCount,
		WindsurfCount:    m.windsurfCount,
		AiderCount:       m.aiderCount,
		OllamaCount:      m.ollamaCount,
		UserCount:        m.userCount,
		CriticalAlerts:   critAlerts,
		WarningAlerts:    warnAlerts,
		InfoAlerts:       infoAlerts,
		ReadyBeads:       m.beadsSummary.Ready,
		InProgressBeads:  m.beadsSummary.InProgress,
		BlockedBeads:     m.beadsSummary.Blocked,
		UnreadMessages:   m.agentMailUnread,
		ActiveLocks:      m.agentMailLocks,
		MailConnected:    m.agentMailConnected,
		MailAvailable:    m.agentMailAvailable,
		MailArchiveFound: m.agentMailArchiveFound,
		CheckpointCount:  m.checkpointCount,
		CheckpointStatus: m.checkpointStatus,
		BugsCritical:     m.scanTotals.Critical,
		BugsWarning:      m.scanTotals.Warning,
		BugsInfo:         m.scanTotals.Info,
		BugsScanned:      bugsScanned,
	}

	m.tickerPanel.SetData(data)
	m.tickerPanel.SetAnimTick(m.animTick)
}

func (m Model) renderPaneGrid() string {
	t := m.theme
	ic := m.icons

	var lines []string

	// Calculate adaptive card dimensions based on terminal width
	// Uses beads_viewer-inspired algorithm with min/max constraints
	const (
		minCardWidth = 22 // Minimum usable card width
		maxCardWidth = 45 // Maximum card width for readability
		cardGap      = 2  // Gap between cards
	)

	availableWidth := m.width - 4 // Account for margins
	cardWidth, cardsPerRow := styles.AdaptiveCardDimensions(availableWidth, minCardWidth, maxCardWidth, cardGap)

	// In grid mode (used below Split threshold), show more detail when card width allows it.
	showExtendedInfo := cardWidth >= 24

	rows := BuildPaneTableRows(m.panes, m.agentStatuses, m.paneStatus, &m.beadsSummary, m.fileChanges, m.healthStates, m.animTick, t)
	if summary := activitySummaryLine(rows, t); summary != "" {
		lines = append(lines, "  "+summary)
	}
	contextRanks := m.computeContextRanks()

	// Compact grids often render many panes that share identical visual fragments
	// (status badges, model badges, context bars, token labels). Cache those pure
	// sub-render results for this pass so we only pay the lipgloss/style cost once
	// per unique input tuple.
	type badgeCacheKey struct {
		text       string
		bg         string
		fg         string
		style      styles.BadgeStyle
		bold       bool
		showIcon   bool
		fixedWidth int
	}
	badgeCache := make(map[badgeCacheKey]string, 16)
	cachedTextBadge := func(text string, bgColor, fgColor lipgloss.Color, opt styles.BadgeOptions) string {
		key := badgeCacheKey{
			text:       text,
			bg:         string(bgColor),
			fg:         string(fgColor),
			style:      opt.Style,
			bold:       opt.Bold,
			showIcon:   opt.ShowIcon,
			fixedWidth: opt.FixedWidth,
		}
		if rendered, ok := badgeCache[key]; ok {
			return rendered
		}
		rendered := styles.TextBadge(text, bgColor, fgColor, opt)
		badgeCache[key] = rendered
		return rendered
	}

	type styledTextCacheKey struct {
		text   string
		fg     string
		bold   bool
		italic bool
	}
	type styledTextStyleKey struct {
		fg     string
		bold   bool
		italic bool
	}
	styledTextCache := make(map[styledTextCacheKey]string, 24)
	styledTextStyleCache := make(map[styledTextStyleKey]lipgloss.Style, 8)
	styledTextStyle := func(fg lipgloss.Color, bold, italic bool) lipgloss.Style {
		key := styledTextStyleKey{
			fg:     string(fg),
			bold:   bold,
			italic: italic,
		}
		if style, ok := styledTextStyleCache[key]; ok {
			return style
		}
		style := lipgloss.NewStyle().Foreground(fg)
		if bold {
			style = style.Bold(true)
		}
		if italic {
			style = style.Italic(true)
		}
		styledTextStyleCache[key] = style
		return style
	}
	cachedStyledText := func(text string, fg lipgloss.Color, bold, italic bool) string {
		key := styledTextCacheKey{
			text:   text,
			fg:     string(fg),
			bold:   bold,
			italic: italic,
		}
		if rendered, ok := styledTextCache[key]; ok {
			return rendered
		}
		rendered := styledTextStyle(fg, bold, italic).Render(text)
		styledTextCache[key] = rendered
		return rendered
	}

	type contextBarCacheKey struct {
		percent float64
		width   int
	}
	contextBarCache := make(map[contextBarCacheKey]string, 8)
	cachedContextBar := func(percent float64, width int) string {
		key := contextBarCacheKey{percent: percent, width: width}
		if rendered, ok := contextBarCache[key]; ok {
			return rendered
		}
		rendered := m.renderContextBar(percent, width)
		contextBarCache[key] = rendered
		return rendered
	}

	type cardStyleKey struct {
		borderColor string
		selected    bool
	}
	cardBaseStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		Width(cardWidth).
		Padding(0, 1)
	cardStyleCache := make(map[cardStyleKey]lipgloss.Style, 8)
	cachedCardStyle := func(borderColor lipgloss.Color, selected bool) lipgloss.Style {
		key := cardStyleKey{
			borderColor: string(borderColor),
			selected:    selected,
		}
		if style, ok := cardStyleCache[key]; ok {
			return style
		}
		style := cardBaseStyle.BorderForeground(borderColor)
		if selected {
			style = style.Background(t.Surface0)
		}
		cardStyleCache[key] = style
		return style
	}

	activityBadgeCache := make(map[string]string, 8)
	cachedActivityBadge := func(state string) string {
		if badge, ok := activityBadgeCache[state]; ok {
			return badge
		}
		label, color := activityLabelAndColor(state, t)
		if label == "" {
			activityBadgeCache[state] = ""
			return ""
		}
		badge := cachedTextBadge(label, color, t.Base, styles.BadgeOptions{
			Style:    styles.BadgeStyleCompact,
			Bold:     true,
			ShowIcon: false,
		})
		activityBadgeCache[state] = badge
		return badge
	}

	var cards []string

	for i, p := range m.panes {
		row := rows[i]
		isSelected := i == m.cursor
		ps, hasPaneStatus := m.paneStatus[paneStatusKey(p)]

		// Determine card colors based on semantic agent palette
		sem := t.Semantic()
		borderColor := t.Green
		if p.Type.IsValid() {
			borderColor = sem.AgentColor(string(p.Type))
		}
		iconColor := borderColor
		agentIcon := ic.AgentIcon(string(p.Type))
		if p.Type.Canonical() == tmux.AgentUser || !p.Type.IsValid() {
			agentIcon = ic.User
		}

		// Selection highlight
		if isSelected {
			borderColor = t.Pink
		}

		// Pulse border for active/working panes (if not selected)
		if !isSelected && row.Status == "working" && m.animTick > 0 {
			borderColor = styles.Pulse(string(borderColor), m.animTick)
		}

		// Build card content
		var cardContent strings.Builder

		// Header line with icon and title
		statusIcon := "•"
		statusColor := sem.StatusColor(row.Status)
		switch row.Status {
		case "working":
			statusIcon = WorkingSpinnerFrame(m.animTick)
			statusColor = sem.StatusSuccess
		case "idle":
			statusIcon = "○"
			statusColor = sem.StatusPending
		case "error":
			statusIcon = "✗"
			statusColor = sem.StatusError
		case "compacted":
			statusIcon = "⚠"
			statusColor = t.Peach
		case "rate_limited":
			statusIcon = "⏳"
			statusColor = t.Maroon
		}
		statusStyled := cachedStyledText(statusIcon, statusColor, true, false)

		iconStyled := cachedStyledText(agentIcon, iconColor, true, false)
		// A pane title carries the persona name for profile-driven spawns. Resolve
		// it for the dashboard while preserving the agent type as the fallback for
		// ordinary model variants and panes without a persona.
		profileName, _ := dashboardPaneIdentityForProject(p, m.projectDir)
		profileStyled := cachedStyledText(profileName, t.Text, true, false)
		cardContent.WriteString(statusStyled + " " + iconStyled + " " + profileStyled + "\n")

		// Index badge + compact badges
		numBadge := cachedStyledText("#"+row.Address, t.Overlay, false, false)
		cardContent.WriteString(numBadge)
		if p.Variant != "" {
			label := layout.TruncateWidthDefault(p.Variant, 12)
			modelBadge := cachedTextBadge(label, iconColor, t.Base, styles.BadgeOptions{
				Style:    styles.BadgeStyleCompact,
				Bold:     false,
				ShowIcon: false,
			})
			cardContent.WriteByte(' ')
			cardContent.WriteString(modelBadge)
		}
		if showExtendedInfo {
			if rank, ok := contextRanks[paneStatusKey(p)]; ok && rank > 0 {
				rankBadge := cachedTextBadge(fmt.Sprintf("rank%d", rank), t.Mauve, t.Base, styles.BadgeOptions{
					Style:    styles.BadgeStyleCompact,
					Bold:     false,
					ShowIcon: false,
				})
				cardContent.WriteByte(' ')
				cardContent.WriteString(rankBadge)
			}
		}
		cardContent.WriteByte('\n')

		// Bead + activity badges (best-effort)
		if row.CurrentBead != "" {
			beadID := row.CurrentBead
			if parts := strings.SplitN(row.CurrentBead, ": ", 2); len(parts) > 0 {
				beadID = parts[0]
			}
			beadBadge := cachedTextBadge(beadID, t.Mauve, t.Base, styles.BadgeOptions{
				Style:    styles.BadgeStyleCompact,
				Bold:     false,
				ShowIcon: false,
			})
			cardContent.WriteString(beadBadge + "\n")
		}

		wroteActivityBadge := false
		if badge := cachedActivityBadge(row.Status); badge != "" {
			cardContent.WriteString(badge)
			wroteActivityBadge = true
		}
		if row.FileChanges > 0 {
			if wroteActivityBadge {
				cardContent.WriteByte(' ')
			}
			cardContent.WriteString(cachedTextBadge(fmt.Sprintf("Δ%d", row.FileChanges), t.Blue, t.Base, styles.BadgeOptions{
				Style:    styles.BadgeStyleCompact,
				Bold:     false,
				ShowIcon: false,
			}))
			wroteActivityBadge = true
		}
		if row.TokenVelocity > 0 && showExtendedInfo {
			if wroteActivityBadge {
				cardContent.WriteByte(' ')
			}
			cardContent.WriteString(styles.TokenVelocityBadge(row.TokenVelocity, styles.BadgeOptions{
				Style:    styles.BadgeStyleCompact,
				Bold:     false,
				ShowIcon: true,
			}))
			wroteActivityBadge = true
		}
		if wroteActivityBadge {
			cardContent.WriteByte('\n')
		}

		// Mail badges
		if hasPaneStatus && ps.MailUnread > 0 {
			label := fmt.Sprintf("✉ %d new", ps.MailUnread)
			if ps.MailUrgent > 0 {
				label = fmt.Sprintf("✉ %d new (%d urgent)", ps.MailUnread, ps.MailUrgent)
			}

			style := t.Green
			if ps.MailUrgent > 0 {
				style = t.Red
			}

			mailBadge := cachedTextBadge(label, style, t.Base, styles.BadgeOptions{
				Style:    styles.BadgeStyleCompact,
				Bold:     ps.MailUrgent > 0,
				ShowIcon: false,
			})
			cardContent.WriteString(mailBadge + "\n")
		}

		// Health badges - show warning/error status and restart count
		if hasPaneStatus {
			// Health status badge
			switch ps.HealthStatus {
			case "warning":
				healthBadge := cachedTextBadge("⚠ WARN", t.Yellow, t.Base, styles.BadgeOptions{
					Style:    styles.BadgeStyleCompact,
					Bold:     true,
					ShowIcon: false,
				})
				cardContent.WriteString(healthBadge + "\n")
			case "error":
				healthBadge := cachedTextBadge("✗ ERR", t.Red, t.Base, styles.BadgeOptions{
					Style:    styles.BadgeStyleCompact,
					Bold:     true,
					ShowIcon: false,
				})
				cardContent.WriteString(healthBadge + "\n")
			}

			// Restart count badge
			if ps.RestartCount > 0 {
				restartBadge := cachedTextBadge(fmt.Sprintf("↻%d", ps.RestartCount), t.Peach, t.Base, styles.BadgeOptions{
					Style:    styles.BadgeStyleCompact,
					Bold:     false,
					ShowIcon: false,
				})
				cardContent.WriteString(restartBadge + "\n")
			}

			// Show first health issue as tooltip
			if len(ps.HealthIssues) > 0 && showExtendedInfo {
				issue := layout.TruncateWidthDefault(ps.HealthIssues[0], maxInt(cardWidth-4, 10))
				healthBadge := cachedStyledText(issue, t.Overlay, false, true)
				cardContent.WriteString(healthBadge + "\n")
			}
		}

		// Size info - on wide displays show more detail
		if showExtendedInfo {
			cardContent.WriteString(cachedStyledText(fmt.Sprintf("%dx%d cols×rows", p.Width, p.Height), t.Subtext, false, false) + "\n")
		} else {
			cardContent.WriteString(cachedStyledText(fmt.Sprintf("%dx%d", p.Width, p.Height), t.Subtext, false, false) + "\n")
		}

		// Command running (if any) - only when there is room
		if p.Command != "" && showExtendedInfo {
			cmd := layout.TruncateWidthDefault(p.Command, maxInt(cardWidth-4, 8))
			cardContent.WriteString(cachedStyledText(cmd, t.Overlay, false, true))
		}

		// Context usage bar (best-effort; show in grid when available)
		if hasPaneStatus && ps.ContextLimit > 0 {
			cardContent.WriteString("\n")
			// Show token counts in extended view (e.g., "142.5K / 200K")
			if showExtendedInfo && ps.ContextTokens > 0 {
				tokenInfo := formatTokenDisplay(ps.ContextTokens, ps.ContextLimit)
				cardContent.WriteString(cachedStyledText(tokenInfo, t.Subtext, false, false) + "\n")
			}
			contextBar := cachedContextBar(ps.ContextPercent, cardWidth-4)
			cardContent.WriteString(contextBar)
		}

		// Rotation in-progress indicator
		if hasPaneStatus && ps.IsRotating {
			cardContent.WriteString("\n")
			rotateIcon := styles.Shimmer("🔄", m.animTick, string(t.Blue), string(t.Sapphire), string(t.Blue))
			cardContent.WriteString(rotateIcon + cachedStyledText(" Rotating...", t.Blue, true, false))
		} else if hasPaneStatus && ps.RotatedAt != nil {
			// Show "rotated Xm ago" indicator for recently rotated agents
			elapsed := time.Since(*ps.RotatedAt)
			if elapsed < 5*time.Minute {
				cardContent.WriteString("\n")
				cardContent.WriteString(cachedStyledText(fmt.Sprintf("↻ rotated %s ago", formatRelativeTime(elapsed)), t.Overlay, false, true))
			}
		}

		// Compaction indicator
		if hasPaneStatus && ps.LastCompaction != nil {
			cardContent.WriteString("\n")
			cardContent.WriteString(cachedStyledText("⚠ compacted", t.Warning, true, false))
		}

		// Create card box
		cards = append(cards, cachedCardStyle(borderColor, isSelected).Render(cardContent.String()))
	}

	// Arrange cards in rows
	for i := 0; i < len(cards); i += cardsPerRow {
		end := i + cardsPerRow
		if end > len(cards) {
			end = len(cards)
		}
		row := lipgloss.JoinHorizontal(lipgloss.Top, cards[i:end]...)
		lines = append(lines, "  "+row)
	}

	return strings.Join(lines, "\n")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func contentHeightFor(total int) int {
	contentHeight := total - 14
	if contentHeight < 5 {
		contentHeight = 5
	}
	return contentHeight
}

func (m Model) focusedPanelHandlesOwnHeight() bool {
	switch m.focusedPanel {
	case PanelBeads:
		return m.beadsPanel != nil && m.beadsPanel.HandlesOwnHeight()
	case PanelAlerts:
		return m.alertsPanel != nil && m.alertsPanel.HandlesOwnHeight()
	case PanelAttention:
		return m.attentionPanel != nil && m.attentionPanel.HandlesOwnHeight()
	case PanelMetrics:
		return m.metricsPanel != nil && m.metricsPanel.HandlesOwnHeight()
	case PanelHistory:
		return m.historyPanel != nil && m.historyPanel.HandlesOwnHeight()
	default:
		return false
	}
}

// truncateToHeight truncates content to fit within maxLines.
// If the content has more lines than maxLines, it truncates and optionally
// shows a "more" indicator. This is needed because lipgloss's Height/MaxHeight
// don't actually truncate content - they're CSS-like properties for layout.
func truncateToHeight(content string, maxLines int) string {
	if maxLines <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) <= maxLines {
		return content
	}
	// Truncate to maxLines
	return strings.Join(lines[:maxLines], "\n")
}

func renderBoundedPanelView(p panels.Panel, maxLines int) string {
	view := p.View()
	if p.HandlesOwnHeight() || maxLines <= 0 {
		return view
	}
	return truncateToHeight(view, maxLines)
}

func (m Model) sidebarHasError() bool {
	return (m.costPanel != nil && m.costPanel.HasError()) ||
		(m.metricsPanel != nil && m.metricsPanel.HasError()) ||
		(m.historyPanel != nil && m.historyPanel.HasError()) ||
		(m.filesPanel != nil && m.filesPanel.HasError()) ||
		(m.cassPanel != nil && m.cassPanel.HasError()) ||
		(m.timelinePanel != nil && m.timelinePanel.HasError())
}

func dashboardDebugEnabled(m *Model) bool {
	if m != nil && m.showDiagnostics {
		return true
	}
	// Check NTM_TUI_DEBUG (preferred), NTM_DEBUG (global), or NTM_DASH_DEBUG (legacy alias)
	for _, envVar := range []string{"NTM_TUI_DEBUG", "NTM_DEBUG", "NTM_DASH_DEBUG"} {
		value := strings.TrimSpace(os.Getenv(envVar))
		if value == "" {
			continue
		}
		switch strings.ToLower(value) {
		case "1", "true", "yes", "on":
			return true
		}
	}
	return false
}

func (m Model) dashboardHelpOptions() components.DashboardHelpOptions {
	opts := components.DashboardHelpOptionsFrom(m.helpVerbosity, dashboardDebugEnabled(&m))
	opts.PopupMode = m.popupMode
	return opts
}

func (m *Model) visiblePanelsForHelpVerbosity() []PanelID {
	opts := m.dashboardHelpOptions()
	if opts.Verbosity == components.DashboardHelpVerbosityMinimal {
		// Minimal: core panels only (activity/status).
		if m.tier >= layout.TierSplit {
			return []PanelID{PanelPaneList, PanelDetail}
		}
		return []PanelID{PanelPaneList}
	}

	// Full/debug: responsive panel set based on tier.
	switch {
	case m.tier >= layout.TierMega:
		// Use PanelConflicts instead of PanelAlerts when conflicts are present.
		// Include PanelAttention between alerts and sidebar.
		if m.conflictsPanel.HasConflicts() {
			return []PanelID{PanelPaneList, PanelDetail, PanelBeads, PanelConflicts, PanelAttention, PanelSidebar}
		}
		return []PanelID{PanelPaneList, PanelDetail, PanelBeads, PanelAlerts, PanelAttention, PanelSidebar}
	case m.tier >= layout.TierUltra:
		// Include PanelAttention at TierUltra and above.
		return []PanelID{PanelPaneList, PanelDetail, PanelAttention, PanelSidebar}
	case m.tier >= layout.TierWide:
		// Show attention panel at TierWide (visible between split and ultra).
		return []PanelID{PanelPaneList, PanelDetail, PanelAttention}
	case m.tier >= layout.TierSplit:
		return []PanelID{PanelPaneList, PanelDetail, PanelAttention}
	default:
		return []PanelID{PanelPaneList}
	}
}

func normalizedHelpVerbosity(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "minimal":
		return "minimal"
	default:
		return "full"
	}
}

type sizedPanel interface {
	Width() int
	Height() int
}

func logPanelSize(name string, panel sizedPanel) string {
	if panel == nil {
		return fmt.Sprintf("%s=0x0", name)
	}
	return fmt.Sprintf("%s=%dx%d", name, panel.Width(), panel.Height())
}

func tierLabel(tier layout.Tier) string {
	switch tier {
	case layout.TierNarrow:
		return "narrow"
	case layout.TierSplit:
		return "split"
	case layout.TierWide:
		return "wide"
	case layout.TierUltra:
		return "ultra"
	case layout.TierMega:
		return "mega"
	default:
		return fmt.Sprintf("tier-%d", int(tier))
	}
}

func (m *Model) resizeSidebarPanels(width, height int) {
	if m.spawnPanel != nil {
		m.spawnPanel.SetSize(width, height)
	}
	if m.costPanel != nil {
		m.costPanel.SetSize(width, height)
	}
	if m.rchPanel != nil {
		m.rchPanel.SetSize(width, height)
	}
	if m.metricsPanel != nil {
		m.metricsPanel.SetSize(width, height)
	}
	if m.historyPanel != nil {
		m.historyPanel.SetSize(width, height)
	}
	if m.filesPanel != nil {
		m.filesPanel.SetSize(width, height)
	}
	if m.timelinePanel != nil {
		m.timelinePanel.SetSize(width, height)
	}
	if m.cassPanel != nil {
		m.cassPanel.SetSize(width, height)
	}
	if m.quotaPanel != nil {
		m.quotaPanel.SetSize(width, height)
	}
	if m.rateLimitPanel != nil {
		m.rateLimitPanel.SetSize(width, height)
	}
	if m.accountsPanel != nil {
		m.accountsPanel.SetSize(width, height)
	}
	if m.pipelinesPanel != nil {
		m.pipelinesPanel.SetSize(width, height)
	}
	if m.approvalsPanel != nil {
		m.approvalsPanel.SetSize(width, height)
	}
	if m.worktreesPanel != nil {
		m.worktreesPanel.SetSize(width, height)
	}
	if m.mailInboxPanel != nil {
		m.mailInboxPanel.SetSize(width, height)
	}
}

func (m *Model) resizePanelsForLayout() {
	contentHeight := contentHeightFor(m.height)
	panelHeight := maxInt(contentHeight-2, 0)

	switch {
	case m.tier >= layout.TierMega:
		_, _, p3, p4, p5, p6 := layout.MegaProportions6(m.width)
		p3Inner := maxInt(p3-4, 0)
		p4Inner := maxInt(p4-4, 0)
		p5Inner := maxInt(p5-4, 0)
		p6Inner := maxInt(p6-4, 0)

		if m.beadsPanel != nil {
			m.beadsPanel.SetSize(p3Inner, panelHeight)
		}
		if m.alertsPanel != nil {
			m.alertsPanel.SetSize(p4Inner, panelHeight)
		}
		if m.attentionPanel != nil {
			m.attentionPanel.SetSize(p5Inner, panelHeight)
		}
		m.resizeSidebarPanels(p6Inner, panelHeight)

	case m.tier >= layout.TierUltra:
		_, _, rightWidth := layout.UltraProportions(m.width)
		rightWidth = maxInt(rightWidth-2, 0)
		sidebarWidth := maxInt(rightWidth-4, 0)
		if m.attentionPanel != nil {
			m.attentionPanel.SetSize(sidebarWidth, minInt(maxInt(panelHeight/3, m.attentionPanel.Config().MinHeight), 10))
		}
		m.resizeSidebarPanels(sidebarWidth, panelHeight)
		if m.beadsPanel != nil {
			m.beadsPanel.SetSize(0, 0)
		}
		if m.alertsPanel != nil {
			m.alertsPanel.SetSize(0, 0)
		}

	default:
		m.resizeSidebarPanels(0, 0)
		if m.beadsPanel != nil {
			m.beadsPanel.SetSize(0, 0)
		}
		if m.alertsPanel != nil {
			m.alertsPanel.SetSize(0, 0)
		}
		if m.attentionPanel != nil {
			if m.tier >= layout.TierSplit {
				_, rightWidth := layout.SplitProportions(m.width)
				m.attentionPanel.SetSize(maxInt(rightWidth-4, 0), panelHeight)
			} else {
				m.attentionPanel.SetSize(0, 0)
			}
		}
	}

	if m.tickerPanel != nil {
		m.tickerPanel.SetSize(maxInt(m.width-4, 0), maxInt(m.tickerPanel.GetHeight(), 1))
	}
}

func refreshDue(last time.Time, interval time.Duration) bool {
	if interval <= 0 {
		return false
	}
	if last.IsZero() {
		return true
	}
	return time.Since(last) >= interval
}

func tailDelta(prev, current string) string {
	if current == "" {
		return ""
	}
	if prev == "" {
		curLines := strings.Split(current, "\n")
		if len(curLines) > 0 && curLines[len(curLines)-1] == "" {
			curLines = curLines[:len(curLines)-1]
		}
		if len(curLines) == 0 {
			return ""
		}
		return strings.Join(curLines, "\n")
	}
	if prev == current {
		return ""
	}

	prevLines := strings.Split(prev, "\n")
	curLines := strings.Split(current, "\n")
	if len(prevLines) > 0 && prevLines[len(prevLines)-1] == "" {
		prevLines = prevLines[:len(prevLines)-1]
	}
	if len(curLines) > 0 && curLines[len(curLines)-1] == "" {
		curLines = curLines[:len(curLines)-1]
	}
	if len(curLines) == 0 {
		return ""
	}

	maxOverlap := len(prevLines)
	if len(curLines) < maxOverlap {
		maxOverlap = len(curLines)
	}

	overlap := 0
	for k := maxOverlap; k > 0; k-- {
		if slicesEqual(prevLines[len(prevLines)-k:], curLines[:k]) {
			overlap = k
			break
		}
	}

	deltaLines := curLines[overlap:]
	if len(deltaLines) == 0 {
		return ""
	}
	return strings.Join(deltaLines, "\n")
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (m *Model) recordCostOutputDelta(paneID, modelName, prevOutput, currentOutput string) {
	if paneID == "" || currentOutput == "" {
		return
	}
	if m.costOutputTokens == nil {
		m.costOutputTokens = make(map[string]int)
	}
	if m.costModels == nil {
		m.costModels = make(map[string]string)
	}

	delta := tailDelta(prevOutput, currentOutput)
	if delta == "" {
		return
	}

	deltaTokens := cost.EstimateTokens(delta)
	if deltaTokens <= 0 {
		return
	}
	m.costOutputTokens[paneID] += deltaTokens
	if modelName != "" {
		m.costModels[paneID] = modelName
	}
}

func (m *Model) updateCostFromPrompts(now time.Time) {
	if m.session == "" {
		return
	}
	if !m.costLastPromptRead.IsZero() && now.Sub(m.costLastPromptRead) < CostPromptRefreshInterval {
		return
	}
	m.costLastPromptRead = now

	if m.costInputTokens == nil {
		m.costInputTokens = make(map[string]int)
	}

	history, err := sessionPkg.LoadPromptHistory(m.session)
	if err != nil {
		m.costError = err
		return
	}

	lastTs := m.costLastPromptTimestamp
	maxTs := lastTs

	for _, entry := range history.Prompts {
		if !entry.Timestamp.After(lastTs) {
			continue
		}

		promptTokens := cost.EstimateTokens(entry.Content)
		if promptTokens <= 0 {
			if entry.Timestamp.After(maxTs) {
				maxTs = entry.Timestamp
			}
			continue
		}

		for _, target := range entry.Targets {
			target = strings.TrimSpace(target)
			if target == "" {
				continue
			}

			if strings.EqualFold(target, "all") {
				for _, p := range m.panes {
					if p.Type.Canonical() == tmux.AgentUser {
						continue
					}
					m.costInputTokens[p.ID] += promptTokens
					if p.Type.Canonical() == tmux.AgentOllama {
						if tr := m.ensureLocalPerfTracker(p.ID); tr != nil {
							tr.addPrompt(entry.Timestamp)
						}
					}
				}
				continue
			}

			var matched *tmux.Pane
			if sel, selErr := tmux.ParsePaneSelector(target); selErr == nil {
				switch sel.Kind {
				case tmux.PaneSelectorID:
					for i := range m.panes {
						if m.panes[i].ID == sel.PaneID {
							matched = &m.panes[i]
							break
						}
					}
				case tmux.PaneSelectorWindowPane:
					for i := range m.panes {
						if m.panes[i].WindowIndex == sel.WindowIndex && m.panes[i].Index == sel.PaneIndex {
							matched = &m.panes[i]
							break
						}
					}
				case tmux.PaneSelectorPaneIndex:
					// Resolve bare pane index only when unique across windows so a
					// legacy single-window target never maps to window N.
					count := 0
					for i := range m.panes {
						if m.panes[i].Index == sel.Index {
							matched = &m.panes[i]
							count++
						}
					}
					if count != 1 {
						matched = nil
					}
				}
			}
			if matched == nil {
				continue
			}
			pane := *matched
			if pane.Type.Canonical() == tmux.AgentUser {
				continue
			}
			m.costInputTokens[pane.ID] += promptTokens
			if pane.Type.Canonical() == tmux.AgentOllama {
				if tr := m.ensureLocalPerfTracker(pane.ID); tr != nil {
					tr.addPrompt(entry.Timestamp)
				}
			}
		}

		if entry.Timestamp.After(maxTs) {
			maxTs = entry.Timestamp
		}
	}

	if maxTs.After(lastTs) {
		m.costLastPromptTimestamp = maxTs
	}
	m.costError = nil
}

func (m *Model) resolveContextModelForPane(pane tmux.Pane) string {
	if model := m.resolveCostModelForPane(pane); model != "" {
		return model
	}
	switch pane.Type.Canonical() {
	case tmux.AgentCursor, tmux.AgentWindsurf, tmux.AgentAider, tmux.AgentPi:
		return string(pane.Type.Canonical())
	default:
		return ""
	}
}

func (m *Model) resolveCostModelForPane(pane tmux.Pane) string {
	if pane.Variant != "" {
		return pane.Variant
	}

	switch pane.Type.Canonical() {
	case tmux.AgentClaude:
		if m.cfg != nil && m.cfg.Models.DefaultClaude != "" {
			return m.cfg.Models.DefaultClaude
		}
		return config.ClaudeEstimationModel
	case tmux.AgentCodex:
		if m.cfg != nil && m.cfg.Models.DefaultCodex != "" {
			return m.cfg.Models.DefaultCodex
		}
		return "gpt-4"
	case tmux.AgentGemini:
		if m.cfg != nil && m.cfg.Models.DefaultGemini != "" {
			return m.cfg.Models.DefaultGemini
		}
		return "gemini-2.0-flash"
	case tmux.AgentAntigravity:
		if m.cfg != nil && m.cfg.Models.DefaultAntigravity != "" {
			return m.cfg.Models.DefaultAntigravity
		}
		if m.cfg != nil && m.cfg.Models.DefaultGemini != "" {
			return m.cfg.Models.DefaultGemini
		}
		return config.AntigravityRequiredModel
	case tmux.AgentGrok:
		if m.cfg != nil {
			return m.cfg.Models.DefaultGrok
		}
		return ""
	case tmux.AgentOmp:
		// omp chooses its own model when none is configured, so there is no
		// safe hardcoded pricing fallback.
		if m.cfg != nil {
			return m.cfg.Models.DefaultOmp
		}
		return ""
	case tmux.AgentPi:
		if m.cfg != nil {
			return m.cfg.Models.DefaultPi
		}
		return ""
	case tmux.AgentOpencode:
		if m.cfg != nil {
			return m.cfg.Models.DefaultOpencode
		}
		return ""
	case tmux.AgentOllama:
		if m.cfg != nil {
			return m.cfg.Models.DefaultOllama
		}
		return ""
	default:
		return ""
	}
}

func (m *Model) refreshCostPanel(now time.Time) {
	if m.costPanel == nil {
		return
	}
	if m.costInputTokens == nil {
		m.costInputTokens = make(map[string]int)
	}
	if m.costOutputTokens == nil {
		m.costOutputTokens = make(map[string]int)
	}
	if m.costModels == nil {
		m.costModels = make(map[string]string)
	}
	if m.costLastCosts == nil {
		m.costLastCosts = make(map[string]float64)
	}

	var rows []panels.CostAgentRow
	var total float64

	for _, p := range m.panes {
		if p.Type == tmux.AgentUser {
			continue
		}

		modelName := m.costModels[p.ID]
		if modelName == "" {
			modelName = m.resolveCostModelForPane(p)
			if modelName != "" {
				m.costModels[p.ID] = modelName
			}
		}

		inputTokens := m.costInputTokens[p.ID]
		outputTokens := m.costOutputTokens[p.ID]

		pricing, pricingMatch := cost.GetModelPricingInfo(modelName)
		costUSD := (float64(inputTokens)/1000.0)*pricing.InputPer1K + (float64(outputTokens)/1000.0)*pricing.OutputPer1K
		total += costUSD

		prevCost := m.costLastCosts[p.ID]
		delta := costUSD - prevCost
		trend := panels.CostTrendFlat
		if delta > 0.001 {
			trend = panels.CostTrendUp
		} else if delta < -0.001 {
			trend = panels.CostTrendDown
		}
		m.costLastCosts[p.ID] = costUSD

		rows = append(rows, panels.CostAgentRow{
			PaneTitle:    p.Title,
			Model:        modelName,
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			CostUSD:      costUSD,
			Trend:        trend,
			PricingMatch: pricingMatch,
		})
	}

	lastHour := m.updateCostSnapshots(now, total)

	data := panels.CostPanelData{
		Agents:          rows,
		SessionTotalUSD: total,
		LastHourUSD:     lastHour,
		DailyBudgetUSD:  m.costDailyBudgetUSD,
		BudgetUsedUSD:   total,
	}

	m.costData = data
	m.costPanel.SetData(data, m.costError)
}

func (m *Model) updateCostSnapshots(now time.Time, total float64) float64 {
	if m.costSnapshots == nil {
		m.costSnapshots = make([]costSnapshot, 0, 128)
	}

	if len(m.costSnapshots) == 0 || total != m.costSnapshots[len(m.costSnapshots)-1].TotalUSD {
		m.costSnapshots = append(m.costSnapshots, costSnapshot{At: now, TotalUSD: total})
	}

	cutoff := now.Add(-1 * time.Hour)
	pruneIdx := 0
	for pruneIdx < len(m.costSnapshots) && m.costSnapshots[pruneIdx].At.Before(cutoff) {
		pruneIdx++
	}
	if pruneIdx > 0 {
		m.costSnapshots = m.costSnapshots[pruneIdx:]
	}

	if len(m.costSnapshots) == 0 {
		return 0
	}

	delta := total - m.costSnapshots[0].TotalUSD
	if delta < 0 {
		return 0
	}
	return delta
}

func (m *Model) recordTimelineStatus(pane tmux.Pane, st status.AgentStatus) bool {
	if m.timelinePanel == nil || m.session == "" {
		return false
	}
	return state.GetGlobalTimelineTracker().RecordAgentStatus(m.session, pane, st)
}

func (m *Model) refreshTimelinePanel() {
	if m.timelinePanel == nil || m.session == "" {
		return
	}

	tracker := state.GetGlobalTimelineTracker()
	events := tracker.GetEventsForSession(m.session, time.Time{})
	markers := tracker.GetMarkersForSession(m.session, time.Time{}, time.Time{})
	data := panels.TimelineData{
		Events:  events,
		Markers: markers,
		Stats:   tracker.Stats(),
	}
	m.timelinePanel.SetData(data, nil)
}

func (m *Model) scheduleRefreshes(now time.Time) []tea.Cmd {
	var cmds []tea.Cmd

	paneDue := refreshDue(m.lastPaneFetch, m.paneRefreshInterval)
	contextDue := refreshDue(m.lastContextFetch, m.contextRefreshInterval)

	if paneDue {
		if cmd := m.requestSessionFetch(false); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	wasFetchingContext := m.fetchingContext
	if contextDue {
		if cmd := m.requestStatusesFetch(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	if contextDue && !wasFetchingContext {
		if !m.fetchingMetrics {
			m.fetchingMetrics = true
			cmds = append(cmds, m.fetchMetricsCmd())
		}
		if !m.fetchingRouting {
			m.fetchingRouting = true
			cmds = append(cmds, m.fetchRoutingCmd())
		}
		if !m.fetchingHistory {
			m.fetchingHistory = true
			cmds = append(cmds, m.fetchHistoryCmd())
		}
		if !m.fetchingFileChanges {
			m.fetchingFileChanges = true
			cmds = append(cmds, m.fetchFileChangesCmd())
		}
		// Refresh Agent Mail status along with context updates.
		cmds = append(cmds, m.fetchAgentMailStatus())
	}

	if !m.scanDisabled && refreshDue(m.lastScanFetch, m.scanRefreshInterval) && !m.fetchingScan {
		m.lastScanFetch = now
		if cmd := m.requestScanFetch(false); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	if refreshDue(m.lastMailInboxFetch, m.mailInboxRefreshInterval) && !m.fetchingMailInbox {
		m.fetchingMailInbox = true
		m.lastMailInboxFetch = now
		cmds = append(cmds, m.fetchAgentMailInboxes())
	}

	if refreshDue(m.lastAlertsFetch, m.alertsRefreshInterval) && !m.fetchingAlerts {
		m.fetchingAlerts = true
		m.lastAlertsFetch = now
		cmds = append(cmds, m.fetchAlertsCmd())
	}

	if refreshDue(m.lastAttentionFetch, m.attentionRefreshInterval) && !m.fetchingAttention {
		m.fetchingAttention = true
		m.lastAttentionFetch = now
		cmds = append(cmds, m.fetchAttentionCmd())
	}

	if refreshDue(m.lastBeadsFetch, m.beadsRefreshInterval) && !m.fetchingBeads {
		m.fetchingBeads = true
		m.lastBeadsFetch = now
		cmds = append(cmds, m.fetchBeadsCmd())
	}

	if refreshDue(m.lastCassContextFetch, m.cassContextRefreshInterval) && !m.fetchingCassContext {
		m.fetchingCassContext = true
		m.lastCassContextFetch = now
		cmds = append(cmds, m.fetchCASSContextCmd())
	}

	if refreshDue(m.lastCheckpointFetch, m.checkpointRefreshInterval) && !m.fetchingCheckpoint {
		m.fetchingCheckpoint = true
		m.lastCheckpointFetch = now
		cmds = append(cmds, m.fetchCheckpointStatus())
	}

	if refreshDue(m.lastHandoffFetch, m.handoffRefreshInterval) && !m.fetchingHandoff {
		m.fetchingHandoff = true
		m.lastHandoffFetch = now
		cmds = append(cmds, m.fetchHandoffCmd())
	}

	if refreshDue(m.lastRanoNetworkFetch, m.ranoNetworkRefreshInterval) && !m.fetchingRanoNetwork {
		m.fetchingRanoNetwork = true
		m.lastRanoNetworkFetch = now
		cmds = append(cmds, m.fetchRanoNetworkStats())
	}

	if refreshDue(m.lastRCHFetch, m.rchRefreshInterval) && !m.fetchingRCH {
		m.fetchingRCH = true
		m.lastRCHFetch = now
		cmds = append(cmds, m.fetchRCHStatus())
	}

	if refreshDue(m.lastDCGFetch, m.dcgRefreshInterval) && !m.fetchingDCG {
		m.fetchingDCG = true
		m.lastDCGFetch = now
		cmds = append(cmds, m.fetchDCGStatus())
	}

	return cmds
}

func rchStatusActive(status *tools.RCHStatus) bool {
	if status == nil {
		return false
	}
	for _, worker := range status.Workers {
		if strings.TrimSpace(worker.CurrentBuild) != "" {
			return true
		}
		if worker.Queue > 0 {
			return true
		}
	}
	return false
}

// ═══════════════════════════════════════════════════════════════════════════
// SPLIT VIEW RENDERING (for wide terminals ≥110 cols)
// Inspired by beads_viewer's responsive layout patterns
// ═══════════════════════════════════════════════════════════════════════════

// renderSplitView renders a two-panel layout: pane list (left) + detail (right)
func (m Model) renderSplitView() string {
	t := m.theme
	leftWidth, rightWidth := layout.SplitProportions(m.width)
	// The dashboard UI uses a left margin (2) plus inter-panel gap (1);
	// trim the rightmost panel so the total rendered width stays within the terminal.
	rightWidth = maxInt(rightWidth-3, 0)

	// Calculate content height (leave room for header/footer)
	contentHeight := contentHeightFor(m.height)

	listBorder := m.focusBorderColor(t.Surface1, PanelPaneList)
	detailBorder := m.focusBorderColor(t.Pink, PanelDetail, PanelAttention)

	// Build left panel (pane list)
	listContent := m.renderPaneList(leftWidth - 4) // -4 for borders/padding
	listPanel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(listBorder).
		Width(leftWidth).
		Height(contentHeight).
		MaxHeight(contentHeight).
		Padding(0, 1).
		Render(listContent)

	// Build right panel (tab bar + focused content)
	tabBar := m.renderPanelTabBar(rightWidth - 4)
	detailContent := m.renderSplitPrimaryPanel(rightWidth-4, contentHeight-2)
	rightContent := tabBar + "\n" + detailContent
	detailPanel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(detailBorder). // Accent color for detail
		Width(rightWidth).
		Height(contentHeight).
		MaxHeight(contentHeight).
		Padding(0, 1).
		Render(rightContent)

	// Join panels horizontally with gap
	gap := panelGap(contentHeight)
	return indentDashboardLayout(lipgloss.JoinHorizontal(lipgloss.Top, listPanel, gap, detailPanel))
}

// renderUltraLayout renders a three-panel layout: Agents | Detail | Sidebar
func (m Model) renderUltraLayout() string {
	t := m.theme
	leftWidth, centerWidth, rightWidth := layout.UltraProportions(m.width)
	// The dashboard UI uses a left margin (2) plus inter-panel gaps (2×1=2);
	// trim the rightmost panel so the total rendered width stays within the terminal.
	rightWidth = maxInt(rightWidth-4, 0)

	contentHeight := contentHeightFor(m.height)

	listBorder := m.focusBorderColor(t.Surface1, PanelPaneList)
	detailBorder := m.focusBorderColor(t.Pink, PanelDetail)
	sidebarBorder := m.focusBorderColor(t.Lavender, PanelSidebar, PanelAttention)

	listContent := m.renderPaneList(leftWidth - 4)
	listPanel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(listBorder).
		Width(leftWidth).
		Height(contentHeight).
		MaxHeight(contentHeight).
		Padding(0, 1).
		Render(listContent)

	tabBar := m.renderPanelTabBar(centerWidth - 4)
	detailContent := m.renderPaneDetail(centerWidth - 4)
	centerContent := tabBar + "\n" + detailContent
	detailPanel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(detailBorder).
		Width(centerWidth).
		Height(contentHeight).
		MaxHeight(contentHeight).
		Padding(0, 1).
		Render(centerContent)

	sidebarContent := m.renderSidebar(rightWidth-4, contentHeight-2)
	sidebarPanel := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(sidebarBorder).
		Width(rightWidth).
		Height(contentHeight).
		MaxHeight(contentHeight).
		Padding(0, 1).
		Render(sidebarContent)

	gap := panelGap(contentHeight)
	return indentDashboardLayout(lipgloss.JoinHorizontal(lipgloss.Top, listPanel, gap, detailPanel, gap, sidebarPanel))
}

func (m Model) renderSidebar(width, height int) string {
	t := m.theme
	var lines []string

	if width <= 0 {
		return ""
	}

	activeSidebarID := ""
	if m.focusedPanel == PanelSidebar {
		activeSidebarID = m.sidebarActivePanelID()
	}
	m.syncSidebarPanelFocusState()

	// Keep the sidebar compact by only embedding the attention panel when it is
	// actively relevant. Split/wide layouts render attention in the primary
	// detail slot when focused; ultra layouts surface it here when focused or
	// when actionable items exist. Mega has a dedicated attention column.
	if m.tier < layout.TierMega &&
		m.attentionPanel != nil &&
		height >= m.attentionPanel.Config().MinHeight &&
		(m.focusedPanel == PanelAttention || m.attentionPanel.HasItems()) {
		panelHeight := m.attentionPanel.Config().MinHeight
		if m.focusedPanel == PanelAttention || m.attentionPanel.HasItems() {
			panelHeight = maxInt(panelHeight, height/3)
			if panelHeight > 10 {
				panelHeight = 10
			}
		}
		if panelHeight > height {
			panelHeight = height
		}
		lines = append(lines, m.renderAttentionPanel(width, panelHeight), "")
	}

	if m.rotationConfirmPanel != nil && height > 0 &&
		(m.rotationConfirmPanel.HasPending() || m.rotationConfirmPanel.HasError()) {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.rotationConfirmPanel.Config().MinHeight {
			if panelHeight > 12 {
				panelHeight = 12
			}
			if activeSidebarID == m.rotationConfirmPanel.Config().ID {
				m.rotationConfirmPanel.Focus()
			}
			m.rotationConfirmPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.rotationConfirmPanel, panelHeight), "")
		}
	}

	if m.showWorkflowPanel && m.workflowPanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := height - used - 1
		if panelHeight >= m.workflowPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			m.workflowPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.workflowPanel, panelHeight), "")
		}
	}

	// C6-wire panels: quota, ratelimit, accounts render in the sidebar while
	// toggled visible. [reality-bridge: bd-ws2-wire-or-delete-ykmcz.6]
	if m.showQuotaPanel && m.quotaPanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := height - used - 1
		if panelHeight >= m.quotaPanel.Config().MinHeight {
			if panelHeight > 12 {
				panelHeight = 12
			}
			if activeSidebarID == m.quotaPanel.Config().ID {
				m.quotaPanel.Focus()
			}
			m.quotaPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.quotaPanel, panelHeight), "")
		}
	}
	if m.showRateLimitPanel && m.rateLimitPanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := height - used - 1
		if panelHeight >= m.rateLimitPanel.Config().MinHeight {
			if panelHeight > 12 {
				panelHeight = 12
			}
			if activeSidebarID == m.rateLimitPanel.Config().ID {
				m.rateLimitPanel.Focus()
			}
			m.rateLimitPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.rateLimitPanel, panelHeight), "")
		}
	}
	if m.showAccountsPanel && m.accountsPanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := height - used - 1
		if panelHeight >= m.accountsPanel.Config().MinHeight {
			if panelHeight > 12 {
				panelHeight = 12
			}
			if activeSidebarID == m.accountsPanel.Config().ID {
				m.accountsPanel.Focus()
			}
			m.accountsPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.accountsPanel, panelHeight), "")
		}
	}

	// Operational dashboard panels render in the sidebar while toggled visible.
	// [reality-bridge: bd-rc2-track-2-harness-ori-3ydfr.8]
	for _, op := range []struct {
		show  bool
		panel panels.Panel
	}{
		{m.showPipelinesPanel, m.pipelinesPanel},
		{m.showApprovalsPanel, m.approvalsPanel},
		{m.showWorktreesPanel, m.worktreesPanel},
		{m.showMailInboxPanel, m.mailInboxPanel},
	} {
		if !op.show || op.panel == nil || height <= 0 {
			continue
		}
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := height - used - 1
		if panelHeight >= op.panel.Config().MinHeight {
			if panelHeight > 12 {
				panelHeight = 12
			}
			if activeSidebarID == op.panel.Config().ID {
				op.panel.Focus()
			}
			op.panel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(op.panel, panelHeight), "")
		}
	}

	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(t.Text).
		BorderStyle(lipgloss.NormalBorder()).
		BorderBottom(true).
		BorderForeground(t.Surface1).
		Width(width).
		Padding(0, 1)

	lines = append(lines, headerStyle.Render("Activity & Locks"))
	lines = append(lines, "")

	// Spawn progress (only show if active)
	if m.spawnPanel != nil && m.spawnPanel.IsActive() {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		panelHeight := 8 // Fixed height for spawn panel
		if height-used > panelHeight {
			m.spawnPanel.SetSize(width, panelHeight)
			lines = append(lines, renderBoundedPanelView(m.spawnPanel, panelHeight))
			lines = append(lines, "")
		}
	}

	if len(m.agentMailLockInfo) > 0 {
		lines = append(lines, lipgloss.NewStyle().Foreground(t.Lavender).Bold(true).Render("Active Locks"))
		for _, lock := range m.agentMailLockInfo {
			lines = append(lines, fmt.Sprintf("🔒 %s", layout.TruncateWidthDefault(lock.PathPattern, width-4)))
			lines = append(lines, lipgloss.NewStyle().Foreground(t.Subtext).Render(fmt.Sprintf("  by %s (%s)", lock.AgentName, lock.ExpiresIn)))
		}
		lines = append(lines, "")
	} else {
		lines = append(lines, lipgloss.NewStyle().Foreground(t.Overlay).Italic(true).Render("No active locks"))
		lines = append(lines, "")
	}

	// Scan status
	if m.scanStatus != "" && m.scanStatus != "unavailable" {
		lines = append(lines, lipgloss.NewStyle().Foreground(t.Blue).Bold(true).Render("Scan Status"))
		lines = append(lines, m.renderScanBadge())
	}

	// Rano network activity (best-effort, height-gated)
	if m.ranoNetworkPanel != nil && height > 0 && m.ranoNetworkPanel.HasData() {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.ranoNetworkPanel.Config().MinHeight {
			if panelHeight > 16 {
				panelHeight = 16
			}
			m.ranoNetworkPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.ranoNetworkPanel, panelHeight))
		}
	}

	// RCH build offload status (best-effort, height-gated)
	if m.rchPanel != nil && height > 0 && m.rchPanel.HasData() {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.rchPanel.Config().MinHeight {
			if panelHeight > 18 {
				panelHeight = 18
			}
			m.rchPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.rchPanel, panelHeight))
		}
	}

	// Cost tracking (best-effort, height-gated)
	if m.costPanel != nil && height > 0 && (m.costPanel.HasData() || m.costPanel.HasError() || m.costDailyBudgetUSD > 0) {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.costPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			m.costPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.costPanel, panelHeight))
		}
	}

	// Metrics (best-effort, height-gated)
	if m.metricsPanel != nil && height > 0 && (m.metricsError != nil || m.metricsPanel.HasError() || hasMetricsData(m.metricsData)) {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.metricsPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			if activeSidebarID == m.metricsPanel.Config().ID {
				m.metricsPanel.Focus()
			}
			m.metricsPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.metricsPanel, panelHeight))
		}
	}

	// Command history (best-effort, height-gated)
	if m.historyPanel != nil && height > 0 && (len(m.cmdHistory) > 0 || m.historyError != nil || m.historyPanel.HasError()) {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.historyPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			if activeSidebarID == m.historyPanel.Config().ID {
				m.historyPanel.Focus()
			}
			m.historyPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.historyPanel, panelHeight))
		}
	}

	// File activity (best-effort, height-gated)
	if m.filesPanel != nil && height > 0 && (len(m.fileChanges) > 0 || m.fileChangesError != nil || m.filesPanel.HasError()) {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.filesPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			if activeSidebarID == m.filesPanel.Config().ID {
				m.filesPanel.Focus()
			}
			m.filesPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.filesPanel, panelHeight))
		}
	}

	// CASS context (best-effort, height-gated)
	if m.cassPanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.cassPanel.Config().MinHeight {
			if panelHeight > 14 {
				panelHeight = 14
			}
			if activeSidebarID == m.cassPanel.Config().ID {
				m.cassPanel.Focus()
			}
			m.cassPanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.cassPanel, panelHeight))
		}
	}

	// Timeline panel (best-effort, height-gated; appended last to avoid crowding)
	if m.timelinePanel != nil && height > 0 {
		used := lipgloss.Height(strings.Join(lines, "\n"))
		spacer := 1
		panelHeight := height - used - spacer
		if panelHeight >= m.timelinePanel.Config().MinHeight {
			if panelHeight > 16 {
				panelHeight = 16
			}
			if activeSidebarID == m.timelinePanel.Config().ID {
				m.timelinePanel.Focus()
			}
			m.timelinePanel.SetSize(width, panelHeight)
			lines = append(lines, "", renderBoundedPanelView(m.timelinePanel, panelHeight))
		}
	}

	// Ensure stable height by padding the sidebar to fill allocated space
	content := strings.Join(lines, "\n")
	return panels.FitToHeight(content, height)
}

// renderMegaLayout renders a six-panel layout: Agents | Detail | Beads | Alerts | Attention | Activity
func (m Model) renderMegaLayout() string {
	t := m.theme
	p1, p2, p3, p4, p5, p6 := layout.MegaProportions6(m.width)
	// The dashboard UI uses a left margin (2) plus inter-panel gaps (5×1=5);
	// trim the rightmost panel so the total rendered width stays within the terminal.
	p6 = maxInt(p6-7, 0)
	p1Inner := maxInt(p1-4, 0)
	p2Inner := maxInt(p2-4, 0)
	p3Inner := maxInt(p3-4, 0)
	p4Inner := maxInt(p4-4, 0)
	p5Inner := maxInt(p5-4, 0)
	p6Inner := maxInt(p6-4, 0)

	contentHeight := contentHeightFor(m.height)

	listBorder := m.focusBorderColor(t.Surface1, PanelPaneList)
	detailBorder := m.focusBorderColor(t.Pink, PanelDetail)
	beadsBorder := m.focusBorderColor(t.Green, PanelBeads)
	alertsBorder := m.focusBorderColor(t.Red, PanelAlerts, PanelConflicts)
	conflictsBorder := m.focusBorderColor(t.Red, PanelConflicts)
	attentionBorder := m.focusBorderColor(t.Yellow, PanelAttention)
	sidebarBorder := m.focusBorderColor(t.Lavender, PanelSidebar)

	panel1 := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(listBorder).
		Width(p1).Height(contentHeight).MaxHeight(contentHeight).
		Padding(0, 1).
		Render(m.renderPaneList(p1Inner))

	megaTabBar := m.renderPanelTabBar(p2Inner)
	panel2 := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(detailBorder).
		Width(p2).Height(contentHeight).MaxHeight(contentHeight).
		Padding(0, 1).
		Render(megaTabBar + "\n" + m.renderPaneDetail(p2Inner))

	panel3 := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(beadsBorder).
		Width(p3).Height(contentHeight).MaxHeight(contentHeight).
		Padding(0, 1).
		Render(m.renderBeadsPanel(p3Inner, contentHeight-2))

	// Panel 4: Alerts or Conflicts (conflicts take priority when present)
	var panel4 string
	if m.conflictsPanel.HasConflicts() {
		panel4 = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(conflictsBorder).
			Width(p4).Height(contentHeight).MaxHeight(contentHeight).
			Padding(0, 1).
			Render(m.renderConflictsPanel(p4Inner, contentHeight-2))
	} else {
		panel4 = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(alertsBorder).
			Width(p4).Height(contentHeight).MaxHeight(contentHeight).
			Padding(0, 1).
			Render(m.renderAlertsPanel(p4Inner, contentHeight-2))
	}

	// Panel 5: Attention feed (always visible in mega layout)
	panel5 := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(attentionBorder).
		Width(p5).Height(contentHeight).MaxHeight(contentHeight).
		Padding(0, 1).
		Render(m.renderAttentionPanel(p5Inner, contentHeight-2))

	// Panel 6: Sidebar (activity, locks, metrics, history)
	panel6 := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(sidebarBorder).
		Width(p6).Height(contentHeight).MaxHeight(contentHeight).
		Padding(0, 1).
		Render(m.renderSidebar(p6Inner, contentHeight-2))

	gap := panelGap(contentHeight)
	return indentDashboardLayout(lipgloss.JoinHorizontal(lipgloss.Top, panel1, gap, panel2, gap, panel3, gap, panel4, gap, panel5, gap, panel6))
}

// panelGap returns a single-character-wide vertical spacer between dashboard panels.
func panelGap(height int) string {
	if height <= 0 {
		return " "
	}
	lines := make([]string, height+2) // +2 for border top/bottom
	for i := range lines {
		lines[i] = " "
	}
	return strings.Join(lines, "\n")
}

func indentDashboardLayout(content string) string {
	if content == "" {
		return ""
	}
	return lipgloss.NewStyle().PaddingLeft(2).Render(content)
}

func (m Model) renderBeadsPanel(width, height int) string {
	m.beadsPanel.SetSize(width, height)
	if m.focusedPanel == PanelBeads {
		m.beadsPanel.Focus()
	} else {
		m.beadsPanel.Blur()
	}
	return m.beadsPanel.View()
}

func (m Model) renderAlertsPanel(width, height int) string {
	m.alertsPanel.SetSize(width, height)
	if m.focusedPanel == PanelAlerts {
		m.alertsPanel.Focus()
	} else {
		m.alertsPanel.Blur()
	}
	return m.alertsPanel.View()
}

func (m Model) renderAttentionPanel(width, height int) string {
	m.attentionPanel.SetSize(width, height)
	if m.focusedPanel == PanelAttention {
		m.attentionPanel.Focus()
	} else {
		m.attentionPanel.Blur()
	}
	return m.attentionPanel.View()
}

func (m Model) renderSplitPrimaryPanel(width, height int) string {
	if m.focusedPanel == PanelAttention && m.attentionPanel != nil {
		return m.renderAttentionPanel(width, height)
	}
	if activeOp := m.activeOperationalPanel(); activeOp != nil {
		return m.renderOperationalPanel(activeOp, width, height)
	}
	return m.renderPaneDetail(width)
}

func isInteractiveOperationalPanelID(id string) bool {
	switch id {
	case "pipelines", "approvals", "worktrees_checkpoints", "mail_inbox", "workflow":
		return true
	default:
		return false
	}
}

func (m Model) focusedOperationalPanelForKeys() panels.Panel {
	if m.focusedPanel == PanelSidebar {
		if ref, ok := m.sidebarActivePanelRef(); ok && isInteractiveOperationalPanelID(ref.id) {
			return ref.panel
		}
		return nil
	}
	if m.tier < layout.TierUltra {
		active := m.activeOperationalPanel()
		if active == nil || !isInteractiveOperationalPanelID(active.Config().ID) {
			return nil
		}
		// In split view, operational panels render inside PanelDetail while
		// PanelPaneList and bottom panels remain independently focusable.
		// In narrow view (< TierSplit), the active operational panel replaces
		// the primary pane grid when focused on the primary pane view.
		if m.tier >= layout.TierSplit {
			if m.focusedPanel != PanelDetail {
				return nil
			}
			return active
		}
		if m.focusedPanel == PanelPaneList || m.focusedPanel == PanelDetail {
			return active
		}
	}
	return nil
}

func (m Model) renderConflictsPanel(width, height int) string {
	m.conflictsPanel.SetSize(width, height)
	if m.focusedPanel == PanelConflicts {
		m.conflictsPanel.Focus()
	} else {
		m.conflictsPanel.Blur()
	}
	return m.conflictsPanel.View()
}

func hasMetricsData(data panels.MetricsData) bool {
	return data.Coverage != nil || data.Redundancy != nil || data.Velocity != nil || data.Conflicts != nil
}

// renderPaneList renders a compact list of panes with status indicators.
// Uses bubbles/list for rendering with fuzzy filtering support.
func (m *Model) renderPaneList(width int) string {
	t := m.theme
	var lines []string

	// Activity summary line (computed from items for consistency)
	rows := BuildPaneTableRows(m.panes, m.agentStatuses, m.paneStatus, &m.beadsSummary, m.fileChanges, m.healthStates, m.animTick, t)
	if summary := activitySummaryLine(rows, t); summary != "" {
		lines = append(lines, " "+summary)
	}

	if m.showTableView && m.tier >= layout.TierSplit && m.paneTable != nil {
		tableRows := make([]components.PaneTableRow, 0, len(rows))
		for _, row := range rows {
			model := row.Model
			if model == "" {
				model = row.ModelVariant
			}
			tableRows = append(tableRows, components.PaneTableRow{
				PaneIndex:   row.Index,
				PaneAddress: row.Address,
				Type:        row.Type,
				Status:      row.Status,
				ContextPct:  row.ContextPct,
				Model:       model,
				Command:     row.Command,
			})
		}

		tableHeight := len(tableRows) + 1
		if tableHeight < 2 {
			tableHeight = 2
		}
		m.paneTable.SetSize(width, tableHeight)
		m.paneTable.SetRows(tableRows)
		m.paneTable.Select(m.cursor)
		lines = append(lines, m.paneTable.View())
		return strings.Join(lines, "\n")
	}

	// Calculate layout dimensions
	dims := CalculateLayout(width, 1)

	// Header row
	lines = append(lines, RenderTableHeader(dims, t))

	// Update delegate dimensions and tick for this render
	m.paneDelegate.SetDims(dims)
	m.paneDelegate.SetTick(m.animTick)
	m.paneList.SetDelegate(m.paneDelegate)

	// Size the list to hold every pane. bubbles/list spends part of its height on
	// its own filter and status lines (and rows can be two lines tall in wide
	// layouts), so a height of len(m.panes) showed only the first few panes with
	// pagination hidden. Start from the rows' height and grow until one page holds
	// every visible item; the chrome is a few lines, so the loop is short.
	rowHeight := m.paneDelegate.Height() + m.paneDelegate.Spacing()
	listHeight := len(m.panes) * rowHeight
	if listHeight < 1 {
		listHeight = 1
	}
	m.paneList.SetSize(width, listHeight)
	for grow := 0; grow < 8 && m.paneList.Paginator.PerPage < len(m.paneList.VisibleItems()); grow++ {
		listHeight++
		m.paneList.SetSize(width, listHeight)
	}

	// Sync cursor with list selection
	if m.paneList.Index() != m.cursor && m.cursor < len(m.panes) {
		m.paneList.Select(m.cursor)
	}

	// Use bubbles/list View() for the pane rows
	lines = append(lines, m.paneList.View())

	return strings.Join(lines, "\n")
}

// computeContextRanks returns a 1-based rank per physical pane based on context usage (desc).
// Ties share the same rank.
func (m Model) computeContextRanks() map[string]int {
	type pair struct {
		key string
		pct float64
	}

	var pairs []pair
	for _, p := range m.panes {
		key := paneStatusKey(p)
		if ps, ok := m.paneStatus[key]; ok {
			pairs = append(pairs, pair{key: key, pct: ps.ContextPercent})
		}
	}

	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i].pct > pairs[j].pct
	})

	ranks := make(map[string]int, len(pairs))
	prevPct := -1.0
	currentRank := 0
	for i, pr := range pairs {
		if prevPct < 0 || pr.pct < prevPct {
			currentRank = i + 1
			prevPct = pr.pct
		}
		ranks[pr.key] = currentRank
	}
	return ranks
}

// dashboardPaneIdentity returns the display identity for a pane and, when its
// title variant names a known persona, that persona's configuration. Variants
// can also be model aliases, so only a registry match changes the type-based
// fallback label.
func dashboardPaneIdentity(p tmux.Pane, registry *persona.Registry) (string, *persona.Persona) {
	if registry != nil && strings.TrimSpace(p.Variant) != "" {
		if profile, ok := registry.Get(p.Variant); ok {
			return profile.Name, profile
		}
	}
	return p.Type.ProfileName(), nil
}

// dashboardPaneIdentityForProject resolves a pane's variant through the
// project's merged persona registry. A broken or unavailable persona file
// must not make the dashboard unusable, so it deliberately falls back to the
// agent type identifier.
func dashboardPaneIdentityForProject(p tmux.Pane, projectDir string) (string, *persona.Persona) {
	registry, err := persona.LoadRegistry(projectDir)
	if err != nil {
		return p.Type.ProfileName(), nil
	}
	return dashboardPaneIdentity(p, registry)
}

// renderPaneDetail renders detailed info for the selected pane
func (m Model) renderPaneDetail(width int) string {
	t := m.theme
	ic := m.icons

	if len(m.panes) == 0 || m.cursor >= len(m.panes) {
		emptyStyle := lipgloss.NewStyle().Foreground(t.Overlay).Italic(true)
		return emptyStyle.Render("No pane selected")
	}

	p := m.panes[m.cursor]
	ps := m.paneStatus[paneStatusKey(p)]
	var lines []string

	profileName, panePersona := dashboardPaneIdentityForProject(p, m.projectDir)

	// Header with profile name as primary identifier
	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(t.Text).
		BorderStyle(lipgloss.NormalBorder()).
		BorderBottom(true).
		BorderForeground(t.Surface1).
		Width(width-2).
		Padding(0, 1)
	lines = append(lines, headerStyle.Render(profileName))
	lines = append(lines, "")

	// Info grid
	labelStyle := lipgloss.NewStyle().Foreground(t.Subtext).Width(12)
	valueStyle := lipgloss.NewStyle().Foreground(t.Text)

	// Type badge
	sem := t.Semantic()
	typeColor := t.Green
	if p.Type.IsValid() {
		typeColor = sem.AgentColor(string(p.Type))
	}
	typeIcon := ic.AgentIcon(string(p.Type))
	if p.Type.Canonical() == tmux.AgentUser || !p.Type.IsValid() {
		typeIcon = ic.User
	}
	typeLabel := p.Type.DisplayName()
	if !p.Type.IsValid() {
		typeLabel = p.Type.ProfileName()
	}
	typeBadge := lipgloss.NewStyle().
		Background(typeColor).
		Foreground(t.Base).
		Bold(true).
		Padding(0, 1).
		Render(typeIcon + " " + typeLabel)
	lines = append(lines, labelStyle.Render("Agent Type:")+typeBadge)
	if panePersona != nil {
		personaBadge := lipgloss.NewStyle().
			Background(t.Surface1).
			Foreground(t.Text).
			Bold(true).
			Padding(0, 1).
			Render(panePersona.Name)
		lines = append(lines, labelStyle.Render("Persona:")+personaBadge)
		if len(panePersona.FocusPatterns) > 0 {
			lines = append(lines, labelStyle.Render("Focus:")+valueStyle.Render(strings.Join(panePersona.FocusPatterns, ", ")))
		}
	}

	// Index
	lines = append(lines, labelStyle.Render("Index:")+valueStyle.Render(fmt.Sprintf("%d", p.Index)))

	// Pane ID (secondary identifier)
	lines = append(lines, labelStyle.Render("Pane ID:")+valueStyle.Render(p.Title))

	// Dimensions
	lines = append(lines, labelStyle.Render("Size:")+valueStyle.Render(fmt.Sprintf("%d × %d", p.Width, p.Height)))

	// Variant/Model
	if p.Variant != "" {
		variantBadge := lipgloss.NewStyle().
			Background(t.Surface1).
			Foreground(t.Text).
			Padding(0, 1).
			Render(p.Variant)
		lines = append(lines, labelStyle.Render("Model:")+variantBadge)
	}

	lines = append(lines, "")

	// Context usage section
	if ps.ContextLimit > 0 {
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Context Usage"))
		lines = append(lines, "")

		// Large context bar
		barWidth := width - 10
		if barWidth < 10 {
			barWidth = 10
		} else if barWidth > 50 {
			barWidth = 50
		}
		contextBar := m.renderContextBar(ps.ContextPercent, barWidth)
		lines = append(lines, "  "+contextBar)

		// Stats
		statsStyle := lipgloss.NewStyle().Foreground(t.Subtext)
		lines = append(lines, statsStyle.Render(fmt.Sprintf(
			"  %d / %d tokens (%.1f%%)",
			ps.ContextTokens, ps.ContextLimit, ps.ContextPercent,
		)))
		lines = append(lines, "")

		// Legend for thresholds (kept compact and ASCII-safe)
		legend := lipgloss.JoinHorizontal(
			lipgloss.Top,
			lipgloss.NewStyle().Foreground(t.Green).Render("green<40%"),
			lipgloss.NewStyle().Foreground(t.Blue).Render("  blue<60%"),
			lipgloss.NewStyle().Foreground(t.Yellow).Render("  yellow<80%"),
			lipgloss.NewStyle().Foreground(t.Red).Render("  red≥80%"),
		)
		lines = append(lines, "  "+legend)
		lines = append(lines, "")
	}

	// Status section
	lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Status"))
	lines = append(lines, "")

	statusState := ps.State
	if statusState == "" || statusState == "unknown" {
		if st, ok := m.agentStatuses[p.ID]; ok && st.State != status.StateUnknown {
			statusState = st.State.String()
		}
	}
	statusText := statusState
	if statusText == "" {
		statusText = "unknown"
		statusState = statusText
	}
	var statusColor lipgloss.Color
	var statusIcon string
	switch statusState {
	case "working":
		// Animated spinner for working state
		statusIcon = WorkingSpinnerFrame(m.animTick)
		statusColor = t.Green
	case "idle":
		statusIcon = "○"
		statusColor = t.Yellow
	case "error":
		statusIcon = "✗"
		statusColor = t.Red
	case "compacted":
		statusIcon = "⚠"
		statusColor = t.Peach
	default:
		statusIcon = "•"
		statusColor = t.Overlay
	}
	lines = append(lines, "  "+lipgloss.NewStyle().Foreground(statusColor).Render(statusIcon+" "+statusText))

	// Project Health (if warning/critical)
	if m.healthStatus == "warning" || m.healthStatus == "critical" {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Yellow).Render("Project Health"))
		lines = append(lines, "")
		msg := wordwrap.String(m.healthMessage, width-4)
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(t.Warning).Render(msg))
	}

	// Global Locks (TierWide+)
	if m.tier >= layout.TierWide && len(m.agentMailLockInfo) > 0 {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Active Locks"))
		lines = append(lines, "")
		for i, lock := range m.agentMailLockInfo {
			if i >= 5 {
				lines = append(lines, fmt.Sprintf("  ...and %d more", len(m.agentMailLockInfo)-5))
				break
			}
			lines = append(lines, fmt.Sprintf("  🔒 %s (%s)", layout.TruncateWidthDefault(lock.PathPattern, 20), lock.AgentName))
		}
	}

	// Compaction warning
	if ps.LastCompaction != nil {
		lines = append(lines, "")
		warnStyle := lipgloss.NewStyle().Foreground(t.Peach).Bold(true)
		lines = append(lines, warnStyle.Render("  ⚠ Context compaction detected"))
	}

	// Command (if running)
	if p.Command != "" {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Command"))
		lines = append(lines, "")
		cmdStyle := lipgloss.NewStyle().
			Foreground(t.Overlay).
			Italic(true).
			Width(width - 6)
		lines = append(lines, "  "+cmdStyle.Render(p.Command))
	}

	// Recent Output (rendered with glamour)
	if st, ok := m.agentStatuses[p.ID]; ok && st.LastOutput != "" && m.renderer != nil {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Recent Output"))
		lines = append(lines, "")

		// Use cached rendering if available (cache is populated in Update, not here)
		if cached, ok := m.renderedOutputCache[p.ID]; ok {
			lines = append(lines, cached)
		} else {
			// Fallback: render on demand but don't cache here (View must be pure)
			// The Update handler will populate the cache on the next status update
			rendered, err := m.renderer.Render(st.LastOutput)
			if err == nil {
				lines = append(lines, rendered)
			} else {
				lines = append(lines, layout.TruncateWidthDefault(st.LastOutput, 500))
			}
		}
	}

	// Inbox
	msgs, hasInbox := m.agentMailInbox[p.ID]
	inboxErr, hasInboxErr := m.agentMailInboxErrors[p.ID]
	if (hasInbox && len(msgs) > 0) || hasInboxErr {
		lines = append(lines, "")
		lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(t.Lavender).Render("Inbox"))
		lines = append(lines, "")

		if hasInboxErr {
			prefix := "inbox error: "
			if m.showInboxDetails && len(msgs) > 0 {
				prefix = "detail error: "
			}
			errLine := layout.TruncateWidthDefault(prefix+inboxErr.Error(), width-4)
			lines = append(lines, lipgloss.NewStyle().Foreground(t.Red).Render("  "+errLine))
			lines = append(lines, "")
		}

		count := 0
		for _, msg := range msgs {
			if count >= 5 {
				break
			}
			icon := "•"
			style := t.Text
			if msg.ReadAt == nil && strings.EqualFold(msg.Importance, "urgent") {
				icon = "!"
				style = t.Red
			} else if msg.PendingAck() {
				icon = "!"
				style = t.Yellow
			} else if msg.ReadAt == nil {
				icon = "*"
				style = t.Green
			}

			subjectText := msg.Subject
			if msg.PendingAck() {
				subjectText += " [ACK]"
			}
			subject := layout.TruncateWidthDefault(subjectText, width-4)
			lines = append(lines, lipgloss.NewStyle().Foreground(style).Render(fmt.Sprintf("  %s %s", icon, subject)))
			if m.showInboxDetails {
				preview := renderInboxBodyPreview(msg.BodyMD, width-6)
				detailStyle := lipgloss.NewStyle().Foreground(t.Subtext)
				switch {
				case preview != "":
					for _, line := range strings.Split(preview, "\n") {
						lines = append(lines, detailStyle.Render("    "+line))
					}
				case m.agentMailInboxBodyKnown[msg.ID]:
					lines = append(lines, detailStyle.Render("    (empty body)"))
				default:
					lines = append(lines, detailStyle.Render("    (body pending refresh)"))
				}
			}
			count++
		}
		if len(msgs) > 5 {
			lines = append(lines, lipgloss.NewStyle().Foreground(t.Subtext).Render(fmt.Sprintf("  ...and %d more", len(msgs)-5)))
		}
	}

	return strings.Join(lines, "\n")
}

func activitySummaryLine(rows []PaneTableRow, t theme.Theme) string {
	if len(rows) == 0 {
		return ""
	}

	counts := make(map[string]int)
	for _, row := range rows {
		state := row.Status
		if state == "" {
			state = "unknown"
		}
		counts[state]++
	}

	var badges []string
	badges = append(badges, activityCountBadge("working", counts["working"], t))
	badges = append(badges, activityCountBadge("idle", counts["idle"], t))
	badges = append(badges, activityCountBadge("error", counts["error"], t))
	badges = append(badges, activityCountBadge("compacted", counts["compacted"], t))
	badges = append(badges, activityCountBadge("rate_limited", counts["rate_limited"], t))
	badges = append(badges, activityCountBadge("unknown", counts["unknown"], t))

	var compactBadges []string
	for _, badge := range badges {
		if badge != "" {
			compactBadges = append(compactBadges, badge)
		}
	}
	if len(compactBadges) == 0 {
		return ""
	}

	label := lipgloss.NewStyle().Foreground(t.Subtext).Bold(true)
	return label.Render("Activity:") + " " + strings.Join(compactBadges, " ")
}

func (m *Model) ensureDashboardConflictAgent(ctx context.Context, client *agentmail.Client, projectKey string) string {
	agentName := m.session + "_dashboard"
	_, err := client.RegisterAgent(ctx, agentmail.RegisterAgentOptions{
		ProjectKey:      projectKey,
		Program:         "ntm-dashboard",
		Model:           "local",
		Name:            agentName,
		TaskDescription: "Dashboard conflict resolution",
	})
	if err != nil {
		log.Printf("[ConflictAction] Warning: could not register dashboard agent %s: %v", agentName, err)
		// Continue anyway - the agent may already be registered or the server may accept the operation.
	}
	return agentName
}

// handleConflictAction handles user actions on file reservation conflicts.
// It integrates with Agent Mail to send messages or force-release reservations.
func (m *Model) handleConflictAction(conflict watcher.FileConflict, action watcher.ConflictAction) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Get project key from project directory or current working directory
	projectKey := resolveAgentMailProjectKey(m.session, m.projectDir)
	if projectKey == "" {
		var err error
		projectKey, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("failed to get project directory: %w", err)
		}
	}

	switch action {
	case watcher.ConflictActionWait:
		// Wait action: nothing to do, user will wait for reservation to expire
		log.Printf("[ConflictAction] Waiting for reservation to expire: %s (held by %v)", conflict.Path, conflict.Holders)
		return nil

	case watcher.ConflictActionRequest:
		client := m.newAgentMailClient(projectKey)
		if client == nil {
			return fmt.Errorf("Agent Mail is disabled or unavailable")
		}
		// Request action: send a message to the holder requesting handoff
		if len(conflict.Holders) == 0 {
			return fmt.Errorf("no holders to request handoff from")
		}

		agentName := m.ensureDashboardConflictAgent(ctx, client, projectKey)

		// Send handoff request to each holder
		for _, holder := range conflict.Holders {
			subject := fmt.Sprintf("Handoff Request: %s", conflict.Path)
			body := fmt.Sprintf("**File Handoff Request**\n\n"+
				"Agent `%s` needs to edit the file:\n"+
				"```\n%s\n```\n\n"+
				"You currently hold the reservation for this file.\n"+
				"Please release the reservation when you're done editing, or confirm you're still actively working on it.\n\n"+
				"*Sent via NTM Dashboard conflict resolution*",
				conflict.RequestorAgent, conflict.Path)

			_, err := client.SendMessage(ctx, agentmail.SendMessageOptions{
				ProjectKey:  projectKey,
				SenderName:  agentName,
				To:          []string{holder},
				Subject:     subject,
				BodyMD:      body,
				Importance:  "high",
				AckRequired: true,
			})
			if err != nil {
				log.Printf("[ConflictAction] Failed to send handoff request to %s: %v", holder, err)
				return fmt.Errorf("failed to send handoff request to %s: %w", holder, err)
			}
			log.Printf("[ConflictAction] Sent handoff request to %s for %s", holder, conflict.Path)
		}
		return nil

	case watcher.ConflictActionForce:
		// bd-2y2on: honor automation.force_release here too — the dashboard
		// must not be a bypass around the CLI approval gate
		// (internal/cli/force_release_gate.go). Load the target session's
		// project policy rather than the launcher's CWD policy.
		var (
			pol  *policy.Policy
			perr error
		)
		if projectKey != "" {
			pol, perr = policy.LoadForProject(projectKey)
		} else {
			pol, perr = policy.LoadOrDefault()
		}
		if perr != nil {
			return fmt.Errorf("cannot load policy for force-release gate: %w", perr)
		}
		if fr := pol.ForceReleasePolicy(); fr != "auto" {
			return fmt.Errorf("force-release blocked by policy (automation.force_release=%s); use `ntm locks force-release` for the approval workflow", fr)
		}

		// Force action: force-release the reservation via Agent Mail
		if len(conflict.HolderReservationIDs) == 0 {
			return fmt.Errorf("no reservation IDs available for force-release")
		}
		client := m.newAgentMailClient(projectKey)
		if client == nil {
			return fmt.Errorf("Agent Mail is disabled or unavailable")
		}
		agentName := m.ensureDashboardConflictAgent(ctx, client, projectKey)

		// Force-release each reservation
		for _, reservationID := range conflict.HolderReservationIDs {
			result, err := client.ForceReleaseReservation(ctx, agentmail.ForceReleaseOptions{
				ProjectKey:     projectKey,
				AgentName:      agentName,
				ReservationID:  reservationID,
				Note:           fmt.Sprintf("Force-released by %s via NTM dashboard", conflict.RequestorAgent),
				NotifyPrevious: true,
			})
			if err != nil {
				log.Printf("[ConflictAction] Failed to force-release reservation %d: %v", reservationID, err)
				return fmt.Errorf("failed to force-release reservation %d: %w", reservationID, err)
			}
			log.Printf("[ConflictAction] Force-released reservation %d: success=%v", reservationID, result.Success)
		}
		return nil

	case watcher.ConflictActionDismiss:
		// Dismiss action: just remove the notification (handled by the panel)
		log.Printf("[ConflictAction] Dismissed conflict notification: %s", conflict.Path)
		return nil

	default:
		return fmt.Errorf("unknown conflict action: %v", action)
	}
}

type dashboardReplayClient interface {
	GetPanes(session string) ([]tmux.Pane, error)
	SendKeys(target, keys string, enter bool) error
}

type dashboardReplayResultMsg struct {
	Entry history.HistoryEntry
	Err   error
}

func failedDashboardReplayResult(session string, entry history.HistoryEntry, err error) dashboardReplayResultMsg {
	entry.Session = session
	entry.Source = history.SourceReplay
	entry.Success = false
	entry.Error = err.Error()
	return dashboardReplayResultMsg{Entry: entry, Err: err}
}

// executeReplay executes a replay of a history entry.
func (m Model) executeReplay(entry history.HistoryEntry) tea.Cmd {
	return m.executeReplayWithClient(entry, tmux.DefaultClient)
}

func (m Model) executeReplayWithClient(entry history.HistoryEntry, client dashboardReplayClient) tea.Cmd {
	return func() tea.Msg {
		panes, err := client.GetPanes(m.session)
		if err != nil {
			err = fmt.Errorf("resolve replay targets: %w", err)
			return failedDashboardReplayResult(m.session, entry, err)
		}

		var targetPanes []tmux.Pane
		if len(entry.Targets) > 0 {
			targetPanes, err = tmux.ResolvePaneSelectors(panes, entry.Targets, false)
			if err != nil {
				err = fmt.Errorf("resolve replay targets: %w", err)
				return failedDashboardReplayResult(m.session, entry, err)
			}
		} else {
			// HistoryPanel displays empty Targets as "all": target all agent
			// panes in the session rather than recording a no-op success.
			for _, pane := range panes {
				if pane.Type == "" || pane.Type == tmux.AgentUser || pane.Type == tmux.AgentUnknown ||
					pane.Dead || pane.AgentCLIDead() || pane.IsServicePane() ||
					agent.AgentType(pane.Type).ValidateAutomatedPromptDelivery() != nil {
					continue
				}
				targetPanes = append(targetPanes, pane)
			}
			if len(targetPanes) == 0 {
				return failedDashboardReplayResult(m.session, entry, fmt.Errorf("no agent panes available in session %q for replay", m.session))
			}
		}
		for _, pane := range targetPanes {
			if strings.TrimSpace(pane.ID) == "" {
				err = fmt.Errorf("replay target %s has no stable tmux pane ID", pane.Ref().Physical())
				return failedDashboardReplayResult(m.session, entry, err)
			}
			if pane.Dead {
				err = fmt.Errorf("replay target %s is a dead pane", pane.Ref().Physical())
				return failedDashboardReplayResult(m.session, entry, err)
			}
			if pane.AgentCLIDead() {
				err = fmt.Errorf("replay target %s agent CLI has exited to a bare shell", pane.Ref().Physical())
				return failedDashboardReplayResult(m.session, entry, err)
			}
			if pane.IsServicePane() {
				err = fmt.Errorf("replay target %s is a service pane", pane.Ref().Physical())
				return failedDashboardReplayResult(m.session, entry, err)
			}
			if err := agent.AgentType(pane.Type).ValidateAutomatedPromptDelivery(); err != nil {
				err = fmt.Errorf("replay target %s is %s: %w", pane.Ref().Physical(), pane.Type.ProfileName(), err)
				return failedDashboardReplayResult(m.session, entry, err)
			}
		}

		replayEntry := history.NewEntry(m.session, entry.Targets, entry.Prompt, history.SourceReplay)
		replayEntry.SetAgentTypes(entry.AgentTypes)
		if entry.Template != "" {
			replayEntry.Template = entry.Template
		}

		for _, pane := range targetPanes {
			if err := client.SendKeys(pane.ID, entry.Prompt, true); err != nil {
				log.Printf("[Replay] Failed to send to target %s: %v", pane.ID, err)
				replayEntry.SetError(fmt.Errorf("failed to send to target %s: %w", pane.ID, err))
			}
		}

		if replayEntry.Error == "" {
			replayEntry.SetSuccess()
		}

		if err := history.Append(replayEntry); err != nil {
			log.Printf("[Replay] Failed to append replay entry to history: %v", err)
		}

		var replayErr error
		if replayEntry.Error != "" {
			replayErr = errors.New(replayEntry.Error)
		}
		return dashboardReplayResultMsg{Entry: *replayEntry, Err: replayErr}
	}
}

// Run, RunPopup, RunWithOptions, RunOptions, mouseEnabled moved to run.go
