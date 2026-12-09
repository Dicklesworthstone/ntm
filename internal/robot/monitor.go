// Package robot provides machine-readable output for AI agents.
// monitor.go implements the proactive monitoring loop for usage limit detection.
package robot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/caut"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// =============================================================================
// Proactive Monitor (bd-3gh5m)
// =============================================================================
//
// The Monitor runs a continuous loop that:
// 1. Captures pane output and parses agent state
// 2. Tracks context usage trends over time
// 3. Emits warnings when thresholds are crossed
// 4. Optionally queries caut for provider-level usage data
//
// Output is JSONL for easy consumption by controllers.

// Monitor runs continuous monitoring for a session.
type Monitor struct {
	config     MonitorConfig
	paneTrends map[string]*TrendTracker
	cautClient *caut.CachedClient
	output     io.Writer
	outputFile *os.File // If writing to file, we need to close it
	parser     agent.Parser
	lastCaut   time.Time
	cautCache  map[string]*caut.ProviderPayload
}

// NewMonitor creates a monitor with the given config.
func NewMonitor(config MonitorConfig) (*Monitor, error) {
	if config.CautInterval <= 0 {
		config.CautInterval = DefaultMonitorConfig().CautInterval
	}

	var output io.Writer = os.Stdout
	var outputFile *os.File

	if config.OutputFile != "" {
		f, err := os.OpenFile(config.OutputFile,
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("open output file: %w", err)
		}
		output = f
		outputFile = f
	}

	m := &Monitor{
		config:     config,
		paneTrends: make(map[string]*TrendTracker),
		output:     output,
		outputFile: outputFile,
		parser:     agent.NewParser(),
		cautCache:  make(map[string]*caut.ProviderPayload),
	}

	// Set up caut client if requested
	if config.IncludeCaut {
		client := caut.NewClient(caut.WithTimeout(30 * time.Second))
		if client.IsInstalled() {
			m.cautClient = caut.NewCachedClient(client, config.CautInterval)
		}
	}

	return m, nil
}

// Close releases resources held by the monitor.
func (m *Monitor) Close() error {
	if m.outputFile != nil {
		return m.outputFile.Close()
	}
	return nil
}

// Run starts the monitoring loop. Blocks until context is cancelled.
func (m *Monitor) Run(ctx context.Context) error {
	ticker := time.NewTicker(m.config.Interval)
	defer ticker.Stop()

	// Initial check
	if err := m.checkOnce(ctx); err != nil {
		m.emitError("Initial check failed", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := m.checkOnce(ctx); err != nil {
				m.emitError("Check failed", err)
			}
		}
	}
}

func (m *Monitor) checkOnce(ctx context.Context) error {
	// Determine panes to check
	panes, err := m.getPanesToCheck()
	if err != nil {
		return fmt.Errorf("get panes: %w", err)
	}

	// Maybe refresh caut data
	if m.cautClient != nil && time.Since(m.lastCaut) > m.config.CautInterval {
		if err := m.refreshCautData(ctx); err != nil {
			m.emitError("caut refresh failed", err)
		}
		m.lastCaut = time.Now()
	}

	// Check each pane
	for _, pane := range panes {
		if err := m.checkPane(ctx, pane); err != nil {
			m.emitError(fmt.Sprintf("check pane %d failed", pane.Index), err)
		}
	}

	return nil
}

func (m *Monitor) getPanesToCheck() ([]tmux.Pane, error) {
	selectors := monitorPaneSelectors(m.config)
	if len(selectors) == 0 {
		return m.getAgentPanes()
	}

	allPanes, err := tmux.GetPanes(m.config.Session)
	if err != nil {
		return nil, err
	}
	// Re-resolve every tick: topology can change while the monitor runs, and a
	// selector that stops resolving must surface as an error rather than
	// silently shrinking the watched set.
	return tmux.ResolvePaneSelectors(allPanes, selectors, false)
}

// monitorPaneSelectors returns the configured selectors in the shared
// N / W.P / %N grammar, converting legacy bare indices to selector N.
func monitorPaneSelectors(config MonitorConfig) []string {
	if len(config.PaneSelectors) > 0 {
		return config.PaneSelectors
	}
	if len(config.Panes) == 0 {
		return nil
	}
	selectors := make([]string, 0, len(config.Panes))
	for _, idx := range config.Panes {
		selectors = append(selectors, strconv.Itoa(idx))
	}
	return selectors
}

func (m *Monitor) getAgentPanes() ([]tmux.Pane, error) {
	allPanes, err := tmux.GetPanes(m.config.Session)
	if err != nil {
		return nil, err
	}

	var agentPanes []tmux.Pane
	controlWin, controlPane, ok := controlPaneWindowAndIndex(allPanes)
	if !ok {
		return agentPanes, nil
	}
	for _, p := range allPanes {
		// Skip only the first window's control pane unless it is a known agent pane;
		// never drop window-local pane 0 in window 1+ on multi-window sessions.
		if p.WindowIndex != controlWin || p.Index != controlPane || !paneIsDefaultControlPane(p) {
			agentPanes = append(agentPanes, p)
		}
	}
	return agentPanes, nil
}

func controlPaneWindowAndIndex(panes []tmux.Pane) (int, int, bool) {
	if len(panes) == 0 {
		return 0, 0, false
	}
	minWin := panes[0].WindowIndex
	minIdx := panes[0].Index
	for _, p := range panes[1:] {
		if p.WindowIndex < minWin || (p.WindowIndex == minWin && p.Index < minIdx) {
			minWin = p.WindowIndex
			minIdx = p.Index
		}
	}
	return minWin, minIdx, true
}

func defaultMonitorPaneIndices(panes []tmux.Pane) []int {
	controlWin, controlPane, ok := controlPaneWindowAndIndex(panes)
	if !ok {
		return nil
	}

	indices := make([]int, 0, len(panes))
	for _, p := range panes {
		if p.WindowIndex != controlWin || p.Index != controlPane || !paneIsDefaultControlPane(p) {
			indices = append(indices, p.Index)
		}
	}
	return indices
}

func (m *Monitor) trendTrackerForPane(pane tmux.Pane) *TrendTracker {
	key := pane.ID
	if key == "" {
		key = fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)
	}
	if m.paneTrends == nil {
		m.paneTrends = make(map[string]*TrendTracker)
	}
	tr, ok := m.paneTrends[key]
	if !ok {
		tr = NewTrendTracker(10)
		m.paneTrends[key] = tr
	}
	return tr
}

func (m *Monitor) checkPane(ctx context.Context, pane tmux.Pane) error {
	// Build target
	target := pane.ID
	if target == "" {
		win := pane.WindowIndex
		if win == 0 {
			firstWin, err := tmux.GetFirstWindow(m.config.Session)
			if err != nil {
				return err
			}
			win = firstWin
		}
		target = fmt.Sprintf("%s:%d.%d", m.config.Session, win, pane.Index)
	}

	// Capture output
	output, err := tmux.CapturePaneOutputContext(ctx, target, m.config.LinesCaptured)
	if err != nil {
		return err
	}

	// Parse state
	state, err := m.parser.ParseWithHint(output, pane.Type)
	if err != nil {
		return err
	}

	// Record trend sample per physical pane identity so multi-window panes
	// sharing the same pane.Index never mix context readings.
	tracker := m.trendTrackerForPane(pane)
	tracker.AddSample(pane.Index, TrendSample{
		Timestamp:        time.Now(),
		ContextRemaining: state.ContextRemaining,
	})

	// Get trend
	trend, samples := tracker.GetTrend(pane.Index)

	// Generate warnings based on context thresholds
	if state.ContextRemaining != nil {
		ctxPct := *state.ContextRemaining

		level := getWarningLevel(ctxPct, m.config)
		if level != "" {
			threshold := m.getThresholdForLevel(level)
			w := NewWarning(level, m.config.Session, pane.Index, string(state.Type),
				getWarningMessage(level, threshold),
				getSuggestedAction(level))
			w = w.WithContext(state.ContextRemaining, string(trend), samples)
			m.emitWarning(w)
		}
	}

	// Check for rate limit
	if state.IsRateLimited {
		w := NewWarning(LevelAlert, m.config.Session, pane.Index, string(state.Type),
			"Agent hit rate limit",
			"Wait for reset or switch account with caam")
		m.emitWarning(w)
	}

	// Check provider usage if caut is enabled
	if m.cautClient != nil {
		m.checkProviderUsage(pane.Index, string(state.Type))
	}

	return nil
}

// checkProviderUsage emits an alert when caut's reading for the pane's
// provider is at or above the alert threshold. The reading is the account's
// binding window (caut.ProviderPayload.UsedPercent), so a codex account at 98%
// of its weekly cap alerts even when caut reports no session window.
func (m *Monitor) checkProviderUsage(paneIndex int, agentType string) {
	provider := caut.AgentTypeToProvider(agentType)
	payload, ok := m.cautCache[provider]
	if !ok || payload == nil {
		return
	}
	if pct := payload.UsedPercent(); pct != nil && *pct >= m.config.AlertThreshold {
		w := NewWarning(LevelAlert, m.config.Session, paneIndex, agentType,
			formatProviderUsageMessage(m.config.AlertThreshold),
			"Consider caam account switch")
		w = w.WithProvider(provider, pct)
		m.emitWarning(w)
	}
}

func (m *Monitor) getThresholdForLevel(level WarningLevel) float64 {
	switch level {
	case LevelCritical:
		return m.config.CritThreshold
	case LevelWarning:
		return m.config.WarnThreshold
	case LevelInfo:
		return m.config.InfoThreshold
	default:
		return 0
	}
}

func (m *Monitor) refreshCautData(ctx context.Context) error {
	if m.cautClient == nil {
		return nil
	}

	for _, provider := range caut.SupportedProviders() {
		payload, err := m.cautClient.GetProviderUsage(ctx, provider)
		if err != nil {
			continue // Best effort
		}
		m.cautCache[provider] = payload
	}

	return nil
}

func (m *Monitor) emitWarning(w Warning) {
	data, _ := json.Marshal(w)
	fmt.Fprintln(m.output, string(data))
}

func (m *Monitor) emitError(msg string, err error) {
	w := Warning{
		Level:     LevelAlert,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Session:   m.config.Session,
		Message:   fmt.Sprintf("%s: %v", msg, err),
	}
	m.emitWarning(w)
}

// formatProviderUsageMessage formats the provider usage alert message.
func formatProviderUsageMessage(threshold float64) string {
	return fmt.Sprintf("Provider usage above %.0f%%", threshold)
}

// =============================================================================
// CLI Entry Point
// =============================================================================

// MonitorOutput is the initial response when starting the monitor.
type MonitorOutput struct {
	RobotResponse
	Session string `json:"session"`
	Panes   []int  `json:"panes"`
	// PaneRefs and Selectors are set when --panes was given: the canonical
	// address of every resolved pane and the selectors as requested.
	PaneRefs    []string      `json:"pane_refs,omitempty"`
	Selectors   []string      `json:"selectors,omitempty"`
	Interval    string        `json:"interval"`
	Thresholds  MonitorThresh `json:"thresholds"`
	CautEnabled bool          `json:"caut_enabled"`
	Message     string        `json:"message"`
}

// MonitorThresh contains the configured thresholds.
type MonitorThresh struct {
	Info     float64 `json:"info"`
	Warning  float64 `json:"warning"`
	Critical float64 `json:"critical"`
	Alert    float64 `json:"alert"`
}

// PrintMonitor starts the monitoring loop and outputs JSONL.
func PrintMonitor(config MonitorConfig) error {
	// Validate session exists
	if !tmux.SessionExists(config.Session) {
		output := MonitorOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("session '%s' not found", config.Session),
				ErrCodeSessionNotFound,
				"Use --robot-status to list available sessions",
			),
			Session: config.Session,
		}
		return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot monitor failed")
	}

	// Determine panes. Explicit selectors must all resolve before the monitor
	// starts, so a typo cannot leave it watching the wrong or no panes.
	selectors := monitorPaneSelectors(config)
	allPanes, err := tmux.GetPanes(config.Session)
	if err != nil {
		output := MonitorOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("failed to get panes: %w", err),
				ErrCodeInternalError,
				"Check tmux session health and retry",
			),
			Session: config.Session,
		}
		return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot monitor failed")
	}
	var panes []int
	var paneRefs []string
	if len(selectors) == 0 {
		panes = defaultMonitorPaneIndices(allPanes)
	} else {
		resolved, resolveErr := tmux.ResolvePaneSelectors(allPanes, selectors, false)
		if resolveErr != nil {
			output := MonitorOutput{
				RobotResponse: NewErrorResponse(
					resolveErr,
					paneSelectorRobotErrorCode(resolveErr),
					"Use comma-separated N, W.P, or %N pane selectors, e.g. --panes=1,2.0,%7",
				),
				Session: config.Session,
			}
			return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot monitor failed")
		}
		multiWindow := tmux.PanesSpanMultipleWindows(allPanes)
		panes = make([]int, 0, len(resolved))
		paneRefs = make([]string, 0, len(resolved))
		for _, pane := range resolved {
			panes = append(panes, pane.Index)
			paneRefs = append(paneRefs, tmux.PaneTargetKey(pane, multiWindow))
		}
	}

	// Create monitor
	monitor, err := NewMonitor(config)
	if err != nil {
		output := MonitorOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("failed to create monitor: %w", err),
				ErrCodeInternalError,
				"Check monitor configuration and retry",
			),
			Session: config.Session,
		}
		return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot monitor failed")
	}
	defer monitor.Close()

	// Emit initial status
	initOutput := MonitorOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       config.Session,
		Panes:         panes,
		PaneRefs:      paneRefs,
		Selectors:     selectors,
		Interval:      config.Interval.String(),
		Thresholds: MonitorThresh{
			Info:     config.InfoThreshold,
			Warning:  config.WarnThreshold,
			Critical: config.CritThreshold,
			Alert:    config.AlertThreshold,
		},
		CautEnabled: monitor.cautClient != nil,
		Message:     "Monitor started, emitting JSONL warnings...",
	}
	if err := encodeJSON(initOutput); err != nil {
		return err
	}

	// Run until interrupted
	ctx := context.Background()
	return monitor.Run(ctx)
}

// ParseIntervalArg parses a duration string like "30s", "1m", "5m".
func ParseIntervalArg(s string) (time.Duration, error) {
	if s == "" {
		return 30 * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid interval '%s': %w", s, err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("interval must be at least 1s, got %v", d)
	}
	return d, nil
}

// ParseThresholdArg parses a threshold percentage.
func ParseThresholdArg(s string, defaultVal float64) (float64, error) {
	if s == "" {
		return defaultVal, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid threshold '%s': %w", s, err)
	}
	if v < 0 || v > 100 {
		return 0, fmt.Errorf("threshold must be 0-100, got %.1f", v)
	}
	return v, nil
}
