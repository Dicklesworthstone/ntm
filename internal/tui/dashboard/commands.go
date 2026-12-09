package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/cass"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/history"
	"github.com/Dicklesworthstone/ntm/internal/integrations/pt"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tracker"
	"github.com/Dicklesworthstone/ntm/internal/tui/dashboard/panels"
)

const (
	attentionPanelMaxItems     = 10
	attentionPanelReplayHint   = 64
	spawnWizardProgressToastID = "spawn-wizard-progress"
)

type dashboardEditorPreset int

const (
	dashboardEditorPresetVi dashboardEditorPreset = iota
	dashboardEditorPresetVSCode
	dashboardEditorPresetZed
	dashboardEditorPresetNano
)

var dashboardRunAddAgents = func(ctx context.Context, projectDir, session string, result panels.SpawnWizardResult) (string, error) {
	cmd, err := newDashboardAddAgentsCommand(ctx, projectDir, session, result)
	if err != nil {
		return "", err
	}
	output, err := cmd.CombinedOutput()
	trimmed := strings.TrimSpace(string(output))
	if err != nil {
		if trimmed != "" {
			return trimmed, fmt.Errorf("ntm add failed (output: %s): %w", trimmed, err)
		}
		return "", fmt.Errorf("ntm add failed: %w", err)
	}
	return trimmed, nil
}

var dashboardBuildEditorCommand = buildDashboardEditorCommand
var dashboardExecProcess = tea.ExecProcess

func dashboardCurrentExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate ntm executable: %w", err)
	}
	exe = filepath.Clean(exe)
	if !filepath.IsAbs(exe) {
		return "", fmt.Errorf("ntm executable path must be absolute: %q", exe)
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "", fmt.Errorf("stat ntm executable: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("ntm executable path is a directory: %q", exe)
	}
	return exe, nil
}

func newDashboardAddAgentsCommand(ctx context.Context, projectDir, session string, result panels.SpawnWizardResult) (*exec.Cmd, error) {
	if err := tmux.ValidateSessionName(session); err != nil {
		return nil, fmt.Errorf("invalid session name: %w", err)
	}
	exe, err := dashboardCurrentExecutablePath()
	if err != nil {
		return nil, err
	}

	args := []string{"add", session}
	if result.CCCount > 0 {
		args = append(args, fmt.Sprintf("--cc=%d", result.CCCount))
	}
	if result.CodCount > 0 {
		args = append(args, fmt.Sprintf("--cod=%d", result.CodCount))
	}
	if result.GmiCount > 0 {
		args = append(args, fmt.Sprintf("--gmi=%d", result.GmiCount))
	}
	if result.AgyCount > 0 {
		args = append(args, fmt.Sprintf("--agy=%d", result.AgyCount))
	}
	if result.GrokCount > 0 {
		args = append(args, fmt.Sprintf("--grok=%d", result.GrokCount))
	}
	if result.OmpCount > 0 {
		args = append(args, fmt.Sprintf("--omp=%d", result.OmpCount))
	}
	if result.PiCount > 0 {
		args = append(args, fmt.Sprintf("--pi=%d", result.PiCount))
	}
	if result.OcCount > 0 {
		args = append(args, fmt.Sprintf("--oc=%d", result.OcCount))
	}
	if result.CursorCount > 0 {
		args = append(args, fmt.Sprintf("--cursor=%d", result.CursorCount))
	}
	if result.WindsurfCount > 0 {
		args = append(args, fmt.Sprintf("--windsurf=%d", result.WindsurfCount))
	}
	if result.AiderCount > 0 {
		args = append(args, fmt.Sprintf("--aider=%d", result.AiderCount))
	}
	if result.OllamaCount > 0 {
		args = append(args, fmt.Sprintf("--ollama=%d", result.OllamaCount))
	}
	if len(args) == 2 {
		return nil, fmt.Errorf("no agents requested")
	}

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.WaitDelay = 2 * time.Second
	if dir := strings.TrimSpace(projectDir); dir != "" {
		cmd.Dir = filepath.Clean(dir)
	}
	return cmd, nil
}

func resolveDashboardEditorSpec(editor string) (string, []string) {
	parts := strings.Fields(strings.TrimSpace(editor))
	switch resolveDashboardEditorPreset(editor) {
	case dashboardEditorPresetVSCode:
		return strings.ToLower(filepath.Base(parts[0])), []string{"-w"}
	case dashboardEditorPresetZed:
		return "zed", []string{"--wait"}
	case dashboardEditorPresetNano:
		return "nano", nil
	default:
		if len(parts) > 0 && dashboardEditorTokensSafe(parts) {
			switch base := strings.ToLower(filepath.Base(parts[0])); base {
			case "vi", "vim", "nvim", "hx", "helix", "micro", "emacs", "emacsclient", "less":
				return base, nil
			}
		}
		return "vi", nil
	}
}

func buildDashboardEditorCommand(path string) (*exec.Cmd, error) {
	editorName, prefixArgs := resolveDashboardEditorSpec(os.Getenv("EDITOR"))
	args := make([]string, 0, len(prefixArgs)+1)
	args = append(args, prefixArgs...)
	args = append(args, path)

	cmdPath, err := exec.LookPath(editorName)
	if err != nil {
		return nil, fmt.Errorf("editor not found: %w", err)
	}
	if !filepath.IsAbs(cmdPath) {
		cmdPath, err = filepath.Abs(cmdPath)
		if err != nil {
			return nil, fmt.Errorf("resolve editor path: %w", err)
		}
	}

	return exec.Command(cmdPath, args...), nil
}

func dashboardEditorTokensSafe(tokens []string) bool {
	for _, token := range tokens {
		if token == "" {
			return false
		}
		if strings.ContainsAny(token, ";&|<>`$\n\r") {
			return false
		}
	}
	return true
}

func resolveDashboardEditorPreset(editor string) dashboardEditorPreset {
	parts := strings.Fields(strings.TrimSpace(editor))
	if len(parts) == 0 || !dashboardEditorTokensSafe(parts) {
		return dashboardEditorPresetVi
	}
	switch strings.ToLower(filepath.Base(parts[0])) {
	case "code", "code-insiders", "cursor", "codium", "subl", "sublime_text", "mate":
		return dashboardEditorPresetVSCode
	case "zed":
		return dashboardEditorPresetZed
	case "vi", "vim", "nvim", "nano", "hx", "helix", "micro", "emacs", "emacsclient", "less":
		if strings.ToLower(filepath.Base(parts[0])) == "nano" {
			return dashboardEditorPresetNano
		}
		return dashboardEditorPresetVi
	default:
		return dashboardEditorPresetVi
	}
}

func resolveDashboardFilePath(projectDir, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("no file selected")
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}

	base := strings.TrimSpace(projectDir)
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve current directory: %w", err)
		}
	}
	return filepath.Clean(filepath.Join(base, path)), nil
}

func (m Model) openFileInEditor(change tracker.RecordedFileChange) tea.Cmd {
	displayPath := strings.TrimSpace(change.Change.Path)
	if change.Change.Type == tracker.FileDeleted {
		return func() tea.Msg {
			return FileOpenResultMsg{
				Path: displayPath,
				Err:  fmt.Errorf("cannot open deleted file"),
			}
		}
	}

	resolvedPath, err := resolveDashboardFilePath(m.projectDir, displayPath)
	if err != nil {
		return func() tea.Msg {
			return FileOpenResultMsg{Path: displayPath, Err: err}
		}
	}

	info, err := os.Stat(resolvedPath)
	if err != nil {
		return func() tea.Msg {
			return FileOpenResultMsg{
				Path: resolvedPath,
				Err:  fmt.Errorf("file unavailable: %w", err),
			}
		}
	}
	if info.IsDir() {
		return func() tea.Msg {
			return FileOpenResultMsg{
				Path: resolvedPath,
				Err:  fmt.Errorf("cannot open directory in editor"),
			}
		}
	}

	cmd, err := dashboardBuildEditorCommand(resolvedPath)
	if err != nil {
		return func() tea.Msg {
			return FileOpenResultMsg{Path: resolvedPath, Err: err}
		}
	}
	if projectDir := strings.TrimSpace(m.projectDir); projectDir != "" {
		cmd.Dir = projectDir
	}

	return dashboardExecProcess(cmd, func(err error) tea.Msg {
		if err == nil {
			return nil
		}
		return FileOpenResultMsg{
			Path: resolvedPath,
			Err:  fmt.Errorf("editor exited with error: %w", err),
		}
	})
}

func (m Model) runSpawnWizardAdd(result panels.SpawnWizardResult) tea.Cmd {
	session := m.session
	projectDir := m.projectDir
	added := result.TotalCount()

	return func() tea.Msg {
		if added <= 0 {
			return SpawnWizardExecResultMsg{
				Err: fmt.Errorf("no agents requested"),
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		output, err := dashboardRunAddAgents(ctx, projectDir, session, result)
		return SpawnWizardExecResultMsg{
			Added:  added,
			Output: output,
			Err:    err,
		}
	}
}

func summarizeSpawnWizardOutput(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		return line
	}
	return ""
}

// fetchBeadsCmd calls bv.GetBeadsSummary
func (m *Model) fetchBeadsCmd() tea.Cmd {
	gen := m.nextGen(refreshBeads)
	projectDir := m.projectDir
	return func() tea.Msg {
		if !bv.IsInstalled() {
			// bv not installed - return unavailable summary (not an error)
			return BeadsUpdateMsg{Summary: bv.BeadsSummary{Available: false, Reason: "bv not installed"}, Gen: gen}
		}
		summary := bv.GetBeadsSummary(projectDir, 5) // Get top 5 ready/in-progress
		// Return summary regardless of availability - let UI handle gracefully
		// "No beads" is not an error, just an unavailable state
		return BeadsUpdateMsg{Summary: *summary, Ready: summary.ReadyPreview, Gen: gen}
	}
}

// fetchAlertsCmd aggregates alerts
func (m *Model) fetchAlertsCmd() tea.Cmd {
	gen := m.nextGen(refreshAlerts)
	cfg := m.cfg
	session := m.session
	return func() tea.Msg {
		alertCfg, release := dashboardAlertConfig(cfg, m.projectDir)
		defer release()

		// Use GenerateAndTrack to benefit from lifecycle management and error handling
		activeAlerts := filterAlertsForSession(alerts.GenerateAndTrack(alertCfg).Active, session)
		return AlertsUpdateMsg{Alerts: activeAlerts, Gen: gen}
	}
}

// dashboardAlertConfig is the configuration the dashboard generates alerts
// with: the robot surfaces' (thresholds plus the transcript context-usage
// source behind context warnings) and, because the dashboard runs no
// projection refresh, the state store's per-pane output records that let a
// generation judge agent_stuck. Without the store it could never raise one.
// release closes the store once the generation is done. When the store
// cannot be opened the config judges no agent_stuck, which the generator
// then leaves as last judged.
func dashboardAlertConfig(cfg *config.Config, projectDir string) (alertCfg alerts.Config, release func()) {
	store, err := state.Open("")
	if err != nil {
		return robot.AlertConfigForProject(cfg, projectDir), func() {}
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		return robot.AlertConfigForProject(cfg, projectDir), func() {}
	}
	return robot.AlertConfigWithStore(cfg, projectDir, store), func() { _ = store.Close() }
}

func filterAlertsForSession(active []alerts.Alert, session string) []alerts.Alert {
	session = strings.TrimSpace(session)
	if session == "" || len(active) == 0 {
		return active
	}
	filtered := make([]alerts.Alert, 0, len(active))
	for _, a := range active {
		alertSession := strings.TrimSpace(a.Session)
		if alertSession == "" || alertSession == session {
			filtered = append(filtered, a)
		}
	}
	return filtered
}

func attentionEventMatchesSession(ev robot.AttentionEvent, session string) bool {
	return robot.AttentionEventMatchesSession(ev, session)
}

func attentionItemMatchesSession(item panels.AttentionItem, session string) bool {
	session = strings.TrimSpace(session)
	itemSession := strings.TrimSpace(item.SourceSession)
	return session == "" || itemSession == "" || itemSession == session
}

// fetchAttentionCmd reads attention events via the shared section model.
// This aligns dashboard attention with other renderers (JSON, markdown, terse).
func (m *Model) fetchAttentionCmd() tea.Cmd {
	gen := m.nextGen(refreshAttention)
	requestedCursor := m.requestedAttentionCursor
	session := m.session
	panes := buildAttentionPaneLookup(session, m.panes)

	return func() tea.Msg {
		// Use the shared section model for attention data, scoping to the active
		// session BEFORE truncation so foreign-session traffic cannot starve it.
		section := robot.GetDashboardAttentionSection(robot.DashboardSectionLimits(), session)

		// Check if section is omitted (feed unavailable)
		if section.IsOmitted() {
			return AttentionUpdateMsg{FeedAvailable: false, Gen: gen}
		}

		// Extract dashboard attention data from the projected section
		data, ok := section.Data.(robot.DashboardAttentionData)
		if !ok {
			return AttentionUpdateMsg{FeedAvailable: false, Gen: gen}
		}

		if !data.FeedAvailable {
			return AttentionUpdateMsg{FeedAvailable: false, Gen: gen}
		}

		// Convert events to panel items, filtering out foreign sessions (both
		// explicit ev.Session and foreign session prefixes inside pane_ref) so
		// unrelated session activity does not contaminate or mis-zoom panes.
		items := make([]panels.AttentionItem, 0, len(data.Events)+1)
		for _, ev := range data.Events {
			if !attentionEventMatchesSession(ev, session) {
				continue
			}
			item := attentionItemFromEvent(ev, panes)
			if !attentionItemMatchesSession(item, session) {
				continue
			}
			items = append(items, item)
		}

		// Handle requested cursor (for cursor navigation)
		if requested := requestedAttentionItem(robot.PeekAttentionFeed(), session, panes, requestedCursor); requested != nil &&
			!containsAttentionCursor(items, requested.Cursor) {
			items = append(items, *requested)
		}

		// Sort by actionability (action_required first) then by recency (newest first)
		sortAttentionItems(items)
		items = trimAttentionItems(items, attentionPanelMaxItems, requestedCursor)

		return AttentionUpdateMsg{
			Items:         items,
			FeedAvailable: true,
			Gen:           gen,
			Truncated:     section.IsTruncated(),
		}
	}
}

type attentionPaneLookup struct {
	session        string
	agentsByID     map[string]string
	agentsByIndex  map[int]string
	idByIndex      map[int]string
	idByWindowPane map[string]string
	indexByID      map[string]int
}

func buildAttentionPaneLookup(session string, panes []tmux.Pane) attentionPaneLookup {
	lookup := attentionPaneLookup{
		session:        strings.TrimSpace(session),
		agentsByID:     make(map[string]string, len(panes)),
		agentsByIndex:  make(map[int]string, len(panes)),
		idByIndex:      make(map[int]string, len(panes)),
		idByWindowPane: make(map[string]string, len(panes)),
		indexByID:      make(map[string]int, len(panes)),
	}
	indexCounts := make(map[int]int, len(panes))
	for _, pane := range panes {
		indexCounts[pane.Index]++
	}
	for _, pane := range panes {
		agentName := pane.Type.ProfileName()
		if agentName == "" {
			agentName = pane.Type.String()
		}
		if pane.ID != "" {
			lookup.indexByID[pane.ID] = pane.Index
			if agentName != "" {
				lookup.agentsByID[pane.ID] = agentName
			}
			lookup.idByWindowPane[fmt.Sprintf("%d.%d", pane.WindowIndex, pane.Index)] = pane.ID
		}
		if indexCounts[pane.Index] == 1 {
			if agentName != "" {
				lookup.agentsByIndex[pane.Index] = agentName
			}
			if pane.ID != "" {
				lookup.idByIndex[pane.Index] = pane.ID
			}
		}
	}
	return lookup
}

func includeAttentionEvent(ev robot.AttentionEvent) bool {
	return ev.Actionability == robot.ActionabilityActionRequired ||
		ev.Actionability == robot.ActionabilityInteresting
}

func eventHasImplicitPaneTarget(ev robot.AttentionEvent, sourceSession string) bool {
	return ev.Pane > 0 || (ev.Pane == 0 && sourceSession != "" && (ev.Category == robot.EventCategoryPane || ev.Category == robot.EventCategoryAgent))
}

func attentionItemFromEvent(ev robot.AttentionEvent, panes attentionPaneLookup) panels.AttentionItem {
	paneID := ""
	paneRef := ""
	if ev.Details != nil {
		if rawID, ok := ev.Details["pane_id"].(string); ok {
			paneID = strings.TrimSpace(rawID)
		}
		if rawRef, ok := ev.Details["pane_ref"].(string); ok {
			paneRef = strings.TrimSpace(rawRef)
		}
	}

	trimmedEvSession := strings.TrimSpace(ev.Session)
	sourceSession := trimmedEvSession
	sourcePane := -1
	if paneID != "" {
		if idx, ok := panes.indexByID[paneID]; ok {
			sourcePane = idx
		} else if eventHasImplicitPaneTarget(ev, sourceSession) {
			sourcePane = ev.Pane
		}
	} else if paneRef != "" {
		candidate := paneRef
		foreignPrefix := false
		if colon := strings.LastIndex(candidate, ":"); colon >= 0 {
			prefix := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(candidate[:colon]), "="))
			if prefix != "" {
				if sourceSession == "" {
					sourceSession = prefix
				}
				if (panes.session != "" && prefix != panes.session) || (trimmedEvSession != "" && prefix != trimmedEvSession) {
					foreignPrefix = true
				}
			}
			candidate = strings.TrimSpace(candidate[colon+1:])
		}
		if !foreignPrefix {
			if sel, err := tmux.ParsePaneSelector(candidate); err == nil {
				switch sel.Kind {
				case tmux.PaneSelectorID:
					paneID = sel.PaneID
					if idx, ok := panes.indexByID[paneID]; ok {
						sourcePane = idx
					} else if eventHasImplicitPaneTarget(ev, sourceSession) {
						sourcePane = ev.Pane
					}
				case tmux.PaneSelectorWindowPane:
					// Only bind an explicit W.P reference when that exact window.pane
					// exists; leaving sourcePane=-1 prevents falling back to a
					// different window's pane with the same bare index.
					if id, ok := panes.idByWindowPane[fmt.Sprintf("%d.%d", sel.WindowIndex, sel.PaneIndex)]; ok {
						paneID = id
						sourcePane = sel.PaneIndex
					}
				case tmux.PaneSelectorPaneIndex:
					paneID = panes.idByIndex[sel.Index]
					sourcePane = sel.Index
				}
			} else if eventHasImplicitPaneTarget(ev, sourceSession) {
				sourcePane = ev.Pane
				paneID = panes.idByIndex[ev.Pane]
			}
		}
	} else if eventHasImplicitPaneTarget(ev, sourceSession) {
		sourcePane = ev.Pane
		paneID = panes.idByIndex[ev.Pane]
	}

	item := panels.AttentionItem{
		Summary:       ev.Summary,
		Actionability: ev.Actionability,
		Timestamp:     parseAttentionTimestamp(ev.Ts),
		SourceSession: sourceSession,
		SourcePane:    sourcePane,
		SourcePaneID:  paneID,
		Cursor:        ev.Cursor,
	}
	if paneID != "" {
		if agent := panes.agentsByID[paneID]; agent != "" {
			item.SourceAgent = agent
		}
	}
	if item.SourceAgent == "" && paneID == "" && sourcePane >= 0 {
		if agent := panes.agentsByIndex[sourcePane]; agent != "" {
			item.SourceAgent = agent
		}
	}
	if item.SourceAgent == "" && ev.Details != nil {
		if agent, ok := ev.Details["agent_type"].(string); ok {
			item.SourceAgent = agent
		}
	}
	return item
}

func requestedAttentionItem(feed *robot.AttentionFeed, session string, panes attentionPaneLookup, requestedCursor int64) *panels.AttentionItem {
	if feed == nil || requestedCursor <= 0 {
		return nil
	}
	events, _, err := feed.Replay(requestedCursor-1, 1)
	if err != nil || len(events) == 0 || events[0].Cursor != requestedCursor {
		return nil
	}
	if !includeAttentionEvent(events[0]) || !attentionEventMatchesSession(events[0], session) {
		return nil
	}
	item := attentionItemFromEvent(events[0], panes)
	if !attentionItemMatchesSession(item, session) {
		return nil
	}
	return &item
}

func containsAttentionCursor(items []panels.AttentionItem, cursor int64) bool {
	for _, item := range items {
		if item.Cursor == cursor {
			return true
		}
	}
	return false
}

func trimAttentionItems(items []panels.AttentionItem, limit int, requestedCursor int64) []panels.AttentionItem {
	if limit <= 0 || len(items) <= limit {
		return items
	}

	trimmed := append([]panels.AttentionItem(nil), items[:limit]...)
	if requestedCursor <= 0 {
		return trimmed
	}

	for _, item := range trimmed {
		if item.Cursor == requestedCursor {
			return trimmed
		}
	}

	for _, item := range items[limit:] {
		if item.Cursor == requestedCursor {
			if limit == 1 {
				return []panels.AttentionItem{item}
			}
			trimmed = append(trimmed[:limit-1], item)
			sortAttentionItems(trimmed)
			return trimmed
		}
	}

	return trimmed
}

// sortAttentionItems sorts items by actionability desc, then timestamp desc.
func sortAttentionItems(items []panels.AttentionItem) {
	sort.SliceStable(items, func(i, j int) bool {
		return shouldSwapAttentionItems(items[j], items[i])
	})
}

func shouldSwapAttentionItems(a, b panels.AttentionItem) bool {
	// action_required > interesting > background
	aRank := actionabilityRank(a.Actionability)
	bRank := actionabilityRank(b.Actionability)
	if aRank != bRank {
		return aRank < bRank // Higher rank should come first
	}
	// Same actionability: newer first
	if !a.Timestamp.Equal(b.Timestamp) {
		return a.Timestamp.Before(b.Timestamp)
	}
	return a.Cursor < b.Cursor
}

func actionabilityRank(a robot.Actionability) int {
	switch a {
	case robot.ActionabilityActionRequired:
		return 3
	case robot.ActionabilityInteresting:
		return 2
	default:
		return 1
	}
}

func parseAttentionTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts
	}
	return time.Time{}
}

// fetchMetricsCmd refreshes observability metrics for the active ensemble session.
func (m *Model) fetchMetricsCmd() tea.Cmd {
	gen := m.nextGen(refreshMetrics)
	sessionName := m.session

	return func() tea.Msg {
		data, err := computeDashboardEnsembleMetrics(sessionName)
		return MetricsUpdateMsg{
			Data: data,
			Err:  err,
			Gen:  gen,
		}
	}
}

func computeDashboardEnsembleMetrics(sessionName string) (panels.MetricsData, error) {
	if strings.TrimSpace(sessionName) == "" {
		return panels.MetricsData{}, nil
	}

	sess, err := ensemble.LoadSession(sessionName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return panels.MetricsData{}, nil
		}
		return panels.MetricsData{}, err
	}
	if sess == nil {
		return panels.MetricsData{}, nil
	}

	catalog, _ := ensemble.GlobalCatalog()
	data := panels.MetricsData{
		Coverage: buildEnsembleCoverageReport(sess, catalog),
	}

	collector, collectErr := ensemble.CollectModeOutputs(sess, nil)
	if collectErr != nil || collector == nil || len(collector.Outputs) == 0 {
		return data, nil
	}

	data.Velocity = buildEnsembleVelocityReport(collector.Outputs, catalog)
	if len(collector.Outputs) >= 2 {
		data.Redundancy = ensemble.AnalyzeRedundancy(collector.Outputs, catalog)
		if auditReport, auditErr := ensemble.NewDisagreementAuditor(collector.Outputs, nil).Audit(); auditErr == nil && auditReport != nil {
			data.Conflicts = buildEnsembleConflictDensity(auditReport, len(collector.Outputs))
		}
	}

	return data, nil
}

func buildEnsembleCoverageReport(sess *ensemble.EnsembleSession, catalog *ensemble.ModeCatalog) *ensemble.CoverageReport {
	if sess == nil || catalog == nil || len(sess.Assignments) == 0 {
		return nil
	}

	allCats := ensemble.AllCategories()
	perCat := make(map[ensemble.ModeCategory]ensemble.CategoryCoverage, len(allCats))
	for _, cat := range allCats {
		perCat[cat] = ensemble.CategoryCoverage{Category: cat}
	}

	if catalog != nil {
		for _, mode := range catalog.ListModes() {
			cc := perCat[mode.Category]
			cc.TotalModes++
			perCat[mode.Category] = cc
		}
	}

	seenByCat := make(map[ensemble.ModeCategory]map[string]struct{}, len(allCats))
	for _, assignment := range sess.Assignments {
		modeID := strings.TrimSpace(assignment.ModeID)
		if modeID == "" || catalog == nil {
			continue
		}
		mode := catalog.GetMode(modeID)
		if mode == nil {
			continue
		}
		if seenByCat[mode.Category] == nil {
			seenByCat[mode.Category] = make(map[string]struct{})
		}
		if _, dup := seenByCat[mode.Category][mode.ID]; dup {
			continue
		}
		seenByCat[mode.Category][mode.ID] = struct{}{}
		cc := perCat[mode.Category]
		cc.UsedModes = append(cc.UsedModes, mode.ID)
		perCat[mode.Category] = cc
	}

	covered := 0
	var blindSpots []ensemble.ModeCategory
	for _, cat := range allCats {
		cc := perCat[cat]
		sort.Strings(cc.UsedModes)
		if cc.TotalModes > 0 {
			cc.Coverage = float64(len(cc.UsedModes)) / float64(cc.TotalModes)
		}
		if len(cc.UsedModes) > 0 {
			covered++
		} else {
			blindSpots = append(blindSpots, cat)
		}
		perCat[cat] = cc
	}

	overall := 0.0
	if len(allCats) > 0 {
		overall = float64(covered) / float64(len(allCats))
	}

	return &ensemble.CoverageReport{
		Overall:     overall,
		PerCategory: perCat,
		BlindSpots:  blindSpots,
	}
}

func buildEnsembleVelocityReport(outputs []ensemble.ModeOutput, catalog *ensemble.ModeCatalog) *ensemble.VelocityReport {
	if len(outputs) == 0 {
		return nil
	}

	entries := make([]ensemble.VelocityEntry, 0, len(outputs))
	totalTokens := 0
	totalFindings := 0
	for _, out := range outputs {
		tokens := estimateDashboardOutputTokens(out)
		findings := len(out.TopFindings)
		vel := 0.0
		if tokens > 0 {
			vel = float64(findings) * 1000.0 / float64(tokens)
		}
		modeName := out.ModeID
		if catalog != nil {
			if mode := catalog.GetMode(out.ModeID); mode != nil && mode.Name != "" {
				modeName = mode.Name
			}
		}
		entries = append(entries, ensemble.VelocityEntry{
			ModeID:         out.ModeID,
			ModeName:       modeName,
			TokensSpent:    tokens,
			FindingsCount:  findings,
			UniqueFindings: findings,
			Velocity:       vel,
		})
		totalTokens += tokens
		totalFindings += findings
	}

	overall := 0.0
	if totalTokens > 0 {
		overall = float64(totalFindings) * 1000.0 / float64(totalTokens)
	}

	var highPerformers, lowPerformers []string
	for _, e := range entries {
		if overall > 0 && e.FindingsCount > 0 && e.Velocity >= overall*1.2 {
			highPerformers = append(highPerformers, e.ModeID)
		} else if overall > 0 && (e.FindingsCount == 0 || e.Velocity < overall*0.5) {
			lowPerformers = append(lowPerformers, e.ModeID)
		}
	}
	sort.Strings(highPerformers)
	sort.Strings(lowPerformers)

	return &ensemble.VelocityReport{
		Overall:        overall,
		PerMode:        entries,
		HighPerformers: highPerformers,
		LowPerformers:  lowPerformers,
	}
}

func estimateDashboardOutputTokens(out ensemble.ModeOutput) int {
	if rawLen := len(strings.TrimSpace(out.RawOutput)); rawLen > 0 {
		tokens := rawLen / 4
		if tokens < 1 {
			return 1
		}
		return tokens
	}
	encoded, err := json.Marshal(out)
	if err != nil || len(encoded) == 0 {
		return 0
	}
	tokens := len(encoded) / 4
	if tokens < 1 {
		return 1
	}
	return tokens
}

func buildEnsembleConflictDensity(auditReport *ensemble.AuditReport, modeCount int) *ensemble.ConflictDensity {
	total := len(auditReport.Conflicts)
	pairs := 0
	if modeCount >= 2 {
		pairs = modeCount * (modeCount - 1) / 2
	}
	perPair := 0.0
	if pairs > 0 {
		perPair = float64(total) / float64(pairs)
	}

	highPairsSet := make(map[string]struct{})
	for _, conflict := range auditReport.Conflicts {
		if conflict.Severity != ensemble.ConflictHigh || len(conflict.Positions) < 2 {
			continue
		}
		topic := strings.TrimSpace(conflict.Topic)
		for i := 0; i < len(conflict.Positions); i++ {
			for j := i + 1; j < len(conflict.Positions); j++ {
				a := conflict.Positions[i].ModeID
				b := conflict.Positions[j].ModeID
				if a == "" || b == "" || a == b {
					continue
				}
				if a > b {
					a, b = b, a
				}
				label := fmt.Sprintf("%s <-> %s", a, b)
				if topic != "" {
					label = fmt.Sprintf("%s (%s)", label, topic)
				}
				highPairsSet[label] = struct{}{}
			}
		}
	}
	highPairs := make([]string, 0, len(highPairsSet))
	for pair := range highPairsSet {
		highPairs = append(highPairs, pair)
	}
	sort.Strings(highPairs)

	return &ensemble.ConflictDensity{
		TotalConflicts:      total,
		ResolvedConflicts:   0,
		UnresolvedConflicts: total,
		ConflictsPerPair:    perPair,
		HighConflictPairs:   highPairs,
		Source:              "disagreement_auditor",
	}
}

// fetchHistoryCmd reads recent history
func (m *Model) fetchHistoryCmd() tea.Cmd {
	gen := m.nextGen(refreshHistory)
	session := m.session
	return func() tea.Msg {
		entries, err := history.ReadRecent(200)
		if err != nil {
			return HistoryUpdateMsg{Err: err, Gen: gen}
		}
		if session != "" && len(entries) > 0 {
			filtered := make([]history.HistoryEntry, 0, len(entries))
			for _, e := range entries {
				if e.Session == session {
					filtered = append(filtered, e)
				}
			}
			entries = filtered
		}
		return HistoryUpdateMsg{Entries: entries, Gen: gen}
	}
}

// fetchFileChangesCmd queries tracker
func (m *Model) fetchFileChangesCmd() tea.Cmd {
	gen := m.nextGen(refreshFiles)
	// Scope to the session's project rather than the process working directory.
	// The dashboard is launched from anywhere — its project dir may come from
	// the session's overlay, not the launch directory — so the cwd-resolving
	// accessor would read the wrong project's ledger, or none, and show an
	// empty panel while the monitor was recording normally. Passing it also
	// keeps `git rev-parse` off a refresh loop.
	projectDir := m.projectDir
	return func() tea.Msg {
		// The files panel owns time-window filtering, so fetch the full
		// bounded change buffer instead of hard-capping the producer at 5m.
		changes := tracker.ChangesForProject(projectDir)
		return FileChangeMsg{Changes: changes, Gen: gen}
	}
}

// fetchCASSContextCmd searches CASS for recent context related to the session.
// We keep this generic: use the session name as the query and return top hits.
func (m *Model) fetchCASSContextCmd() tea.Cmd {
	gen := m.nextGen(refreshCass)
	session := m.session
	projectDir := strings.TrimSpace(m.projectDir)
	cfg := m.cfg

	return func() tea.Msg {
		if cfg != nil && !cfg.CASS.Enabled {
			return CASSContextMsg{Err: fmt.Errorf("cass disabled in config"), Gen: gen}
		}
		var cassOpts []cass.ClientOption
		if cfg != nil {
			if bp := strings.TrimSpace(cfg.CASS.BinaryPath); bp != "" {
				cassOpts = append(cassOpts, cass.WithBinaryPath(bp))
			}
			if cfg.CASS.Timeout > 0 {
				cassOpts = append(cassOpts, cass.WithTimeout(time.Duration(cfg.CASS.Timeout)*time.Second))
			}
		}
		client := cass.NewClient(cassOpts...)
		ctx := context.Background()

		// If CASS not installed/available, degrade gracefully.
		if !client.IsInstalled() {
			return CASSContextMsg{Err: fmt.Errorf("cass not installed"), Gen: gen}
		}

		resp, err := client.Search(ctx, cass.SearchOptions{
			Query:     session,
			Workspace: projectDir,
			Limit:     5,
		})
		if err != nil {
			return CASSContextMsg{Err: err, Gen: gen}
		}

		return CASSContextMsg{Hits: resp.Hits, Gen: gen}
	}
}

// fetchTimelineCmd loads persisted timeline events for the session.
func (m *Model) fetchTimelineCmd() tea.Cmd {
	session := m.session
	return func() tea.Msg {
		if session == "" {
			return TimelineLoadMsg{Events: nil}
		}
		persister, err := state.GetDefaultTimelinePersister()
		if err != nil {
			return TimelineLoadMsg{Err: err}
		}
		events, err := persister.LoadTimeline(session)
		if err != nil {
			return TimelineLoadMsg{Err: err}
		}
		return TimelineLoadMsg{Events: events}
	}
}

// fetchHandoffCmd fetches the latest handoff goal/now + metadata for the session.
func (m *Model) fetchHandoffCmd() tea.Cmd {
	gen := m.nextGen(refreshHandoff)
	session := m.session
	projectDir := m.projectDir

	return func() tea.Msg {
		reader := handoff.NewReader(projectDir)
		goal, now, err := reader.ExtractGoalNow(session)
		if err != nil {
			return HandoffUpdateMsg{Goal: goal, Now: now, Err: err, Gen: gen}
		}

		h, path, err := reader.FindLatest(session)
		if err != nil {
			return HandoffUpdateMsg{Goal: goal, Now: now, Path: path, Err: err, Gen: gen}
		}

		msg := HandoffUpdateMsg{
			Goal: goal,
			Now:  now,
			Path: path,
			Gen:  gen,
		}
		if h != nil {
			msg.Age = time.Since(h.CreatedAt)
			msg.Status = h.Status
		}
		return msg
	}
}

// fetchRoutingCmd fetches routing scores for all agents in the session.
func (m *Model) fetchRoutingCmd() tea.Cmd {
	gen := m.nextGen(refreshRouting)
	session := m.session
	panes := m.panes
	cfg := m.cfg

	return func() tea.Msg {
		scores := make(map[string]RoutingScore)

		// Skip if no panes
		if len(panes) == 0 {
			return RoutingUpdateMsg{Scores: scores, Gen: gen}
		}

		// Score agents using the robot package with configured [routing] settings.
		scorer := robot.NewAgentScorerFromConfig(cfg)
		scoredAgents, err := scorer.ScoreAgents(session, "")
		if err != nil {
			return RoutingUpdateMsg{Err: err, Gen: gen}
		}

		// Find the recommended agent (highest score, not excluded)
		var recommendedPaneID string
		var highestScore float64 = -1
		for _, sa := range scoredAgents {
			if !sa.Excluded && sa.Score > highestScore {
				highestScore = sa.Score
				recommendedPaneID = sa.PaneID
			}
		}

		// Map results to RoutingScore
		for _, sa := range scoredAgents {
			scores[sa.PaneID] = RoutingScore{
				Score:         sa.Score,
				IsRecommended: sa.PaneID == recommendedPaneID,
				State:         string(sa.State),
			}
		}

		return RoutingUpdateMsg{Scores: scores, Gen: gen}
	}
}

// fetchSpawnStateCmd reads spawn state from the project directory
func (m *Model) fetchSpawnStateCmd() tea.Cmd {
	gen := m.nextGen(refreshSpawn)
	projectDir := m.projectDir

	return func() tea.Msg {
		state, err := loadSpawnState(projectDir)
		if err != nil || state == nil {
			// No spawn state or error reading - return inactive
			return SpawnUpdateMsg{Data: panels.SpawnData{Active: false}, Gen: gen}
		}

		// Convert to SpawnData for the panel
		data := panels.SpawnData{
			Active:         true,
			BatchID:        state.BatchID,
			StartedAt:      state.StartedAt,
			StaggerSeconds: state.StaggerSeconds,
			TotalAgents:    state.TotalAgents,
			CompletedAt:    state.CompletedAt,
		}

		for _, p := range state.Prompts {
			data.Prompts = append(data.Prompts, panels.SpawnPromptStatus{
				Pane:        p.Pane,
				Order:       p.Order,
				ScheduledAt: p.ScheduledAt,
				Sent:        p.Sent,
				SentAt:      p.SentAt,
			})
		}

		return SpawnUpdateMsg{Data: data, Gen: gen}
	}
}

// spawnState mirrors cli.SpawnState for dashboard reading
// This avoids importing cli package which has many dependencies
type spawnState struct {
	BatchID        string              `json:"batch_id"`
	StartedAt      time.Time           `json:"started_at"`
	StaggerSeconds int                 `json:"stagger_seconds"`
	TotalAgents    int                 `json:"total_agents"`
	Prompts        []spawnPromptStatus `json:"prompts"`
	CompletedAt    time.Time           `json:"completed_at,omitempty"`
}

type spawnPromptStatus struct {
	Pane        string    `json:"pane"`
	PaneID      string    `json:"pane_id"`
	Order       int       `json:"order"`
	ScheduledAt time.Time `json:"scheduled"`
	Sent        bool      `json:"sent"`
	SentAt      time.Time `json:"sent_at,omitempty"`
}

const spawnStateCompletionGracePeriod = 5 * time.Second

// loadSpawnState reads spawn state from disk
func loadSpawnState(projectDir string) (*spawnState, error) {
	path := filepath.Join(projectDir, ".ntm", "spawn-state.json")

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // No state file
		}
		return nil, err
	}

	var state spawnState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if !state.CompletedAt.IsZero() && !state.CompletedAt.Add(spawnStateCompletionGracePeriod).After(time.Now()) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		return nil, nil
	}

	return &state, nil
}

// fetchPTHealthStatesCmd fetches process_triage health states from the global monitor
func (m *Model) fetchPTHealthStatesCmd() tea.Cmd {
	gen := m.nextGen(refreshPTHealth)
	return func() tea.Msg {
		// Get the global monitor (created lazily if needed)
		monitor := pt.GetGlobalMonitor()
		if monitor == nil {
			return PTHealthStatesMsg{States: nil, Gen: gen}
		}

		// Get current states (thread-safe copy)
		states := monitor.GetAllStates()
		return PTHealthStatesMsg{States: states, Gen: gen}
	}
}
