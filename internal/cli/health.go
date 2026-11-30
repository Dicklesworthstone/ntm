package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/health"
	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

var (
	healthWatch            bool
	healthInterval         int
	healthVerbose          bool
	healthPane             string
	healthStatus           string
	healthAutoRestartStuck bool
	healthThreshold        string
	healthDryRun           bool
	healthBackpressure     bool
	healthHeatmap          bool
	healthSessionFlag      string
	healthKernelRun        = kernel.Run
)

// SessionHealthInput is the kernel input for sessions.health.
type SessionHealthInput struct {
	Session      string `json:"session"`
	Pane         *int   `json:"pane,omitempty"`
	PaneSelector string `json:"pane_selector,omitempty"`
	Status       string `json:"status,omitempty"`
	Verbose      bool   `json:"verbose,omitempty"`
}

// HealthOutput mirrors the JSON output for the health command.
type HealthOutput struct {
	*health.SessionHealth
	Error string `json:"error,omitempty"`
}

func registerHealthKernel() {
	kernel.MustRegister(kernel.Command{
		Name:        "sessions.health",
		Description: "Session health status summary",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "SessionHealthInput",
			Ref:  "cli.SessionHealthInput",
		},
		Output: &kernel.SchemaRef{
			Name: "HealthOutput",
			Ref:  "cli.HealthOutput",
		},
		REST: &kernel.RESTBinding{
			Method: "GET",
			Path:   "/api/v1/sessions/{id}/health",
		},
		Examples: []kernel.Example{
			{
				Name:        "health",
				Description: "Check session health",
				Command:     "ntm health myproject",
			},
			{
				Name:        "health-filtered",
				Description: "Check session health for a specific pane",
				Command:     "ntm health myproject --pane 1",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  true,
	})
	kernel.MustRegisterHandler("sessions.health", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[SessionHealthInput]("sessions.health", input)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.Session) == "" {
			return nil, fmt.Errorf("session is required")
		}
		return buildHealthOutput(ctx, opts)
	})
}

func newHealthCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "health [session]",
		Short: "Check health status of agents in a session",
		Long: `Check health status of all agents in a session.

Reports:
  - Process status (running/exited)
  - Activity level (active/idle/stale)
  - Uptime and restart counts
  - Detected issues (rate limits, crashes, errors)

Examples:
  ntm health myproject                          # Check health of all agents
  ntm health myproject --json                   # Output as JSON
  ntm health myproject --watch                  # Auto-refresh every 5s
  ntm health myproject --watch -i 2             # Auto-refresh every 2s
  ntm health myproject --verbose                # Show full error details
  ntm health myproject --pane 1                 # Filter to specific pane
  ntm health myproject --status ok              # Filter by status (ok/warning/error)
  ntm health myproject --auto-restart-stuck     # Detect and restart stuck agents
  ntm health myproject --auto-restart-stuck --threshold 10m --dry-run`,
		Args: cobra.MaximumNArgs(1),
		RunE: runHealth,
	}

	cmd.Flags().BoolVarP(&healthWatch, "watch", "w", false, "Auto-refresh health display")
	cmd.Flags().IntVarP(&healthInterval, "interval", "i", 5, "Refresh interval in seconds (with --watch)")
	cmd.Flags().BoolVarP(&healthVerbose, "verbose", "v", false, "Show full error details")
	cmd.Flags().StringVar(&healthPane, "pane", "", "Filter to pane selector: N (single-window), W.P, or %pane-id")
	cmd.Flags().StringVar(&healthStatus, "status", "", "Filter by status (ok, warning, error)")
	cmd.Flags().BoolVar(&healthAutoRestartStuck, "auto-restart-stuck", false, "Detect and restart agents stuck with no output")
	cmd.Flags().StringVar(&healthThreshold, "threshold", "", "Duration before considering stuck (default 5m, e.g. 10m, 300s)")
	cmd.Flags().BoolVar(&healthDryRun, "dry-run", false, "Preview stuck agents without restarting them")
	cmd.Flags().BoolVar(&healthBackpressure, "backpressure", false, "Evaluate live subsystem backpressure, coalescing recommendations, and load-shedding contract")
	cmd.Flags().BoolVar(&healthHeatmap, "heatmap", false, "Include operator backpressure heatmap buckets")
	cmd.Flags().StringVar(&healthSessionFlag, "session", "", "Target session name (optional with --backpressure/--heatmap)")
	cmd.ValidArgsFunction = completeSessionArgs
	_ = cmd.RegisterFlagCompletionFunc("pane", completePaneIndexes)

	return cmd
}

func runHealth(cmd *cobra.Command, args []string) error {
	var session string

	if len(args) > 0 {
		session = args[0]
	}
	if flagSession := strings.TrimSpace(healthSessionFlag); flagSession != "" {
		if session != "" && session != flagSession {
			return fmt.Errorf("conflicting session arguments %q and --session=%q", session, flagSession)
		}
		session = flagSession
	}

	if healthBackpressure || healthHeatmap {
		return runHealthBackpressure(cmd, session, healthHeatmap)
	}

	if cmd.Flags().Changed("pane") && strings.TrimSpace(healthPane) == "" {
		return &tmux.PaneSelectorError{
			Kind:     tmux.PaneSelectorInvalid,
			Selector: healthPane,
		}
	}

	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	res, err := ResolveSession(session, cmd.OutOrStdout())
	if err != nil {
		return err
	}
	if res.Session == "" {
		return nil
	}
	res.ExplainIfInferred(cmd.ErrOrStderr())
	session = res.Session

	// Validate interval
	if healthInterval < 1 {
		healthInterval = 1
	}
	if maxSeconds := math.MaxInt64 / int64(time.Second); int64(healthInterval) > maxSeconds {
		return fmt.Errorf("--interval %d exceeds maximum supported seconds (%d)", healthInterval, maxSeconds)
	}

	// Validate status filter
	if healthStatus != "" {
		healthStatus = strings.ToLower(healthStatus)
		if healthStatus != "ok" && healthStatus != "warning" && healthStatus != "error" {
			return fmt.Errorf("invalid status filter '%s': must be ok, warning, or error", healthStatus)
		}
	}

	// Auto-restart-stuck mode
	if healthAutoRestartStuck {
		return runAutoRestartStuck(cmd.Context(), session)
	}

	// Watch mode - continuous refresh
	if healthWatch {
		return runHealthWatch(session)
	}

	// Single check
	return runHealthOnce(session)
}

// runAutoRestartStuck detects and restarts stuck agents
func runAutoRestartStuck(ctx context.Context, session string) error {
	threshold, err := robot.ParseStuckThreshold(healthThreshold)
	if err != nil {
		return err
	}

	opts := autoRestartStuckOptions(
		session,
		threshold,
		healthDryRun,
		loadSelectedConfigOrDefault(),
	)

	if jsonOutput {
		return robot.PrintAutoRestartStuck(ctx, opts)
	}

	result, err := robot.GetAutoRestartStuck(ctx, opts)
	if err != nil {
		return err
	}
	if err := autoRestartStuckResultError(result); err != nil {
		return err
	}

	// Human-readable output
	if len(result.StuckPanes) == 0 {
		fmt.Printf("No stuck agents found (threshold: %s)\n", result.Threshold)
		return nil
	}

	if result.DryRun {
		fmt.Printf("Stuck agents detected (dry run, threshold: %s):\n", result.Threshold)
	} else {
		fmt.Printf("Stuck agents detected (threshold: %s):\n", result.Threshold)
	}
	fmt.Printf("  Stuck panes:    %v\n", result.StuckPanes)
	if len(result.Restarted) > 0 {
		fmt.Printf("  Restarted:      %v\n", result.Restarted)
	}
	if len(result.Failed) > 0 {
		fmt.Printf("  Failed:         %v\n", result.Failed)
	}
	return nil
}

func autoRestartStuckResultError(result *robot.AutoRestartStuckOutput) error {
	if result == nil {
		return errors.New("auto-restart-stuck failed: empty response")
	}
	if result.Success {
		return nil
	}
	message := strings.TrimSpace(result.Error)
	if message == "" {
		message = "auto-restart-stuck failed"
	}
	if result.ErrorCode != "" {
		return fmt.Errorf("%s (%s)", message, result.ErrorCode)
	}
	return errors.New(message)
}

func autoRestartStuckOptions(session string, threshold time.Duration, dryRun bool, cfg *config.Config) robot.AutoRestartStuckOptions {
	return robot.AutoRestartStuckOptions{
		Session:   session,
		Threshold: threshold,
		DryRun:    dryRun,
		Config:    cfg,
	}
}

// runHealthOnce performs a single health check and outputs the result
func runHealthOnce(session string) error {
	if jsonOutput {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		result, err := healthKernelRun(ctx, "sessions.health", SessionHealthInput{
			Session:      session,
			PaneSelector: healthPane,
			Status:       healthStatus,
			Verbose:      healthVerbose,
		})
		if err != nil {
			return emitHealthJSONFailure(HealthOutput{
				SessionHealth: &health.SessionHealth{Session: session},
				Error:         err.Error(),
			}, err)
		}
		output, err := coerceHealthOutput(result)
		if err != nil {
			return emitHealthJSONFailure(HealthOutput{
				SessionHealth: &health.SessionHealth{Session: session},
				Error:         err.Error(),
			}, err)
		}
		exitCode, cause := healthOutputExitResult(output)
		if cause != nil {
			output.Error = cause.Error()
		}
		if err := encodeHealthOutput(output); err != nil {
			return err
		}
		if healthWatch {
			return nil
		}
		return robot.ExitResultForCode(exitCode, cause, true)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	result, err := health.CheckSession(ctx, session)
	if err != nil {
		if _, ok := err.(*health.SessionNotFoundError); ok {
			return fmt.Errorf("session '%s' not found", session)
		}
		return err
	}

	// Apply filters. Resolve a selector against the full tmux topology before
	// narrowing health rows by stable pane ID.
	if healthPane != "" {
		paneIDs, err := resolveHealthPaneIDs(session, healthPane)
		if err != nil {
			return err
		}
		result = filterHealthResultWithPaneIDs(result, paneIDs, healthStatus)
	} else {
		result = filterHealthResultWithOptions(result, -1, healthStatus)
	}

	// Enrich with tracker data (uptime, restarts)
	enrichHealthResult(session, result)

	return renderHealthTUI(result)
}

// runHealthWatch continuously refreshes health display
func runHealthWatch(session string) error {
	// Set up signal handling for clean exit
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	ticker := time.NewTicker(time.Duration(healthInterval) * time.Second)
	defer ticker.Stop()

	// Initial display
	clearScreen()
	if err := runHealthOnce(session); err != nil {
		return err
	}

	for {
		select {
		case <-sigChan:
			fmt.Println("\nStopping health watch...")
			return nil
		case <-ticker.C:
			clearScreen()
			if err := runHealthOnce(session); err != nil {
				// Don't exit on transient errors in watch mode
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
		}
	}
}

// clearScreen clears the terminal screen for watch mode
func clearScreen() {
	fmt.Print("\033[H\033[2J")
}

func resolveHealthPaneIDs(session, selector string) (map[string]struct{}, error) {
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return nil, fmt.Errorf("getting panes: %w", err)
	}
	selected, err := tmux.ResolvePaneSelectors(panes, []string{selector}, true)
	if err != nil {
		return nil, err
	}
	return map[string]struct{}{selected[0].ID: {}}, nil
}

func resolveHealthPaneIDsByIndex(session string, paneIdx int) (map[string]struct{}, error) {
	if paneIdx < 0 {
		return nil, fmt.Errorf("invalid pane index %d: must be non-negative", paneIdx)
	}
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return nil, fmt.Errorf("getting panes: %w", err)
	}
	ordered := tmux.SortPanesByTopology(panes)
	multiWindow := tmux.PanesSpanMultipleWindows(ordered)
	var matches []tmux.Pane
	for _, p := range ordered {
		if p.Index == paneIdx {
			matches = append(matches, p)
		}
	}
	if len(matches) == 0 {
		return nil, &tmux.PaneSelectorError{
			Kind:      tmux.PaneSelectorNotFound,
			Selector:  fmt.Sprintf("%d", paneIdx),
			Available: tmux.PaneSelectorRefs(ordered, multiWindow),
		}
	}
	if len(matches) > 1 {
		return nil, &tmux.PaneSelectorError{
			Kind:      tmux.PaneSelectorAmbiguous,
			Selector:  fmt.Sprintf("%d", paneIdx),
			Matches:   len(matches),
			Available: tmux.PaneSelectorRefs(matches, true),
		}
	}
	return map[string]struct{}{matches[0].ID: {}}, nil
}

func filterHealthResultWithPaneIDs(result *health.SessionHealth, paneIDs map[string]struct{}, statusFilter string) *health.SessionHealth {
	if len(paneIDs) == 0 {
		return filterHealthResultWithOptions(result, -1, statusFilter)
	}
	filtered := &health.SessionHealth{Session: result.Session, CheckedAt: result.CheckedAt, Agents: make([]health.AgentHealth, 0), Summary: health.HealthSummary{}, OverallStatus: health.StatusOK}
	for _, agent := range result.Agents {
		if _, ok := paneIDs[agent.PaneID]; !ok {
			continue
		}
		if statusFilter != "" && strings.ToLower(string(agent.Status)) != statusFilter {
			continue
		}
		filtered.Agents = append(filtered.Agents, agent)
		filtered.Summary.Total++
		switch agent.Status {
		case health.StatusOK:
			filtered.Summary.Healthy++
		case health.StatusWarning:
			filtered.Summary.Warning++
		case health.StatusError:
			filtered.Summary.Error++
		default:
			filtered.Summary.Unknown++
		}
		if statusSeverity(agent.Status) > statusSeverity(filtered.OverallStatus) {
			filtered.OverallStatus = agent.Status
		}
	}
	return filtered
}

func filterHealthResultWithOptions(result *health.SessionHealth, paneFilter int, statusFilter string) *health.SessionHealth {
	if paneFilter < 0 && statusFilter == "" {
		return result // No filters
	}

	filtered := &health.SessionHealth{
		Session:       result.Session,
		CheckedAt:     result.CheckedAt,
		Agents:        make([]health.AgentHealth, 0),
		Summary:       health.HealthSummary{},
		OverallStatus: health.StatusOK,
	}

	for _, agent := range result.Agents {
		// Pane filter
		if paneFilter >= 0 && agent.Pane != paneFilter {
			continue
		}

		// Status filter
		if statusFilter != "" {
			statusStr := strings.ToLower(string(agent.Status))
			if statusStr != statusFilter {
				continue
			}
		}

		filtered.Agents = append(filtered.Agents, agent)

		// Update summary
		filtered.Summary.Total++
		switch agent.Status {
		case health.StatusOK:
			filtered.Summary.Healthy++
		case health.StatusWarning:
			filtered.Summary.Warning++
		case health.StatusError:
			filtered.Summary.Error++
		default:
			filtered.Summary.Unknown++
		}

		// Update overall status
		if statusSeverity(agent.Status) > statusSeverity(filtered.OverallStatus) {
			filtered.OverallStatus = agent.Status
		}
	}

	return filtered
}

// statusSeverity returns numeric severity for status comparison
func statusSeverity(s health.Status) int {
	switch s {
	case health.StatusOK:
		return 0
	case health.StatusWarning:
		return 1
	case health.StatusError:
		return 2
	default:
		return 0
	}
}

// enrichHealthResult adds each agent's uptime and recent restarts, read
// through the same sources --robot-metrics and the dashboard use: the pane
// shell's start time and the session monitor's restart records. (These came
// from an in-memory tracker nothing ever wrote to, so ntm health never showed
// an uptime or a restart.)
func enrichHealthResult(session string, result *health.SessionHealth) {
	now := time.Now()
	restarts := robot.RecentAgentRestarts(session, time.Hour, now)
	for i := range result.Agents {
		agent := &result.Agents[i]
		if n := restarts[agent.PaneID]; n > 0 {
			agent.Issues = append(agent.Issues, health.Issue{
				Type:    "restart_count",
				Message: fmt.Sprintf("%d restarts in last hour", n),
			})
		}
		if startedAt, ok := robot.PaneStartedAt(agent.ShellPID); ok {
			if uptime := int(now.Sub(startedAt).Seconds()); uptime > 0 {
				agent.UptimeSeconds = uptime
			}
		}
	}
}

func coerceHealthOutput(result any) (HealthOutput, error) {
	switch value := result.(type) {
	case HealthOutput:
		return value, nil
	case *HealthOutput:
		if value != nil {
			return *value, nil
		}
		return HealthOutput{}, fmt.Errorf("sessions.health returned nil response")
	default:
		return HealthOutput{}, fmt.Errorf("sessions.health returned unexpected type %T", result)
	}
}

func buildHealthOutput(ctx context.Context, input SessionHealthInput) (HealthOutput, error) {
	result, err := health.CheckSession(ctx, input.Session)
	if err != nil {
		if _, ok := err.(*health.SessionNotFoundError); ok {
			return HealthOutput{
				SessionHealth: &health.SessionHealth{
					Session: input.Session,
					Summary: health.HealthSummary{},
					Agents:  []health.AgentHealth{},
				},
				Error: fmt.Sprintf("session '%s' not found", input.Session),
			}, nil
		}
		return HealthOutput{}, err
	}

	statusFilter := strings.ToLower(strings.TrimSpace(input.Status))
	if statusFilter != "" && statusFilter != "ok" && statusFilter != "warning" && statusFilter != "error" {
		return HealthOutput{}, fmt.Errorf("invalid status filter '%s': must be ok, warning, or error", statusFilter)
	}

	paneSelector := strings.TrimSpace(input.PaneSelector)
	if input.PaneSelector != "" && paneSelector == "" {
		return HealthOutput{}, &tmux.PaneSelectorError{
			Kind:     tmux.PaneSelectorInvalid,
			Selector: input.PaneSelector,
		}
	}
	if paneSelector != "" && input.Pane != nil {
		return HealthOutput{}, fmt.Errorf("conflicting pane filters: PaneSelector=%q and Pane=%d", paneSelector, *input.Pane)
	}
	result = filterHealthResultWithOptions(result, -1, statusFilter)
	if paneSelector != "" {
		paneIDs, err := resolveHealthPaneIDs(input.Session, paneSelector)
		if err != nil {
			return HealthOutput{}, err
		}
		result = filterHealthResultWithPaneIDs(result, paneIDs, statusFilter)
	} else if input.Pane != nil {
		paneIDs, err := resolveHealthPaneIDsByIndex(input.Session, *input.Pane)
		if err != nil {
			return HealthOutput{}, err
		}
		result = filterHealthResultWithPaneIDs(result, paneIDs, statusFilter)
	}
	enrichHealthResult(input.Session, result)

	return HealthOutput{SessionHealth: result}, nil
}

func encodeHealthOutput(output HealthOutput) error {
	if output.SessionHealth == nil {
		output.SessionHealth = &health.SessionHealth{}
	}
	var err error
	if output.Error != "" {
		err = errors.New(output.Error)
	}
	return outputHealthJSON(output.SessionHealth, err)
}

type healthJSONResult struct {
	Success bool `json:"success"`
	*health.SessionHealth
	Error string `json:"error,omitempty"`
}

func makeHealthJSONResult(output HealthOutput) healthJSONResult {
	if output.SessionHealth == nil {
		output.SessionHealth = &health.SessionHealth{}
	}
	return healthJSONResult{
		Success:       output.Error == "",
		SessionHealth: output.SessionHealth,
		Error:         output.Error,
	}
}

func emitHealthJSONFailure(output HealthOutput, cause error) error {
	if cause != nil {
		output.Error = cause.Error()
	}
	return emitJSONFailureEnvelopeWithCause(makeHealthJSONResult(output), cause)
}

func healthOutputExitResult(output HealthOutput) (int, error) {
	if output.Error != "" {
		return 1, errors.New(output.Error)
	}
	if output.SessionHealth == nil {
		return 1, errors.New("health response did not include session health")
	}
	switch output.OverallStatus {
	case health.StatusOK:
		return 0, nil
	case health.StatusError:
		return 2, errors.New("session health status is error")
	default:
		return 1, fmt.Errorf("session health status is %s", output.OverallStatus)
	}
}

func outputHealthJSON(result *health.SessionHealth, err error) error {
	output := HealthOutput{SessionHealth: result}
	if err != nil {
		output.Error = err.Error()
	}

	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(makeHealthJSONResult(output))
}

func renderHealthTUI(result *health.SessionHealth) error {
	// Define styles
	titleStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("99"))

	okStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("42"))     // Green
	warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("214"))  // Orange
	errorStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("196")) // Red
	mutedStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("240")) // Gray

	boxStyle := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("240")).
		Padding(0, 1)

	// Status icon helper
	statusIcon := func(s health.Status) string {
		switch s {
		case health.StatusOK:
			return okStyle.Render("✓ OK")
		case health.StatusWarning:
			return warnStyle.Render("⚠ WARN")
		case health.StatusError:
			return errorStyle.Render("✗ ERROR")
		default:
			return mutedStyle.Render("? UNKNOWN")
		}
	}

	// Activity indicator
	activityStr := func(a health.ActivityLevel) string {
		switch a {
		case health.ActivityActive:
			return okStyle.Render("active")
		case health.ActivityIdle:
			return mutedStyle.Render("idle")
		case health.ActivityStale:
			return warnStyle.Render("stale")
		default:
			return mutedStyle.Render("unknown")
		}
	}

	// Uptime column: the pane incarnation's age when known, else idle time.
	formatDuration := func(uptimeSeconds, idleSeconds int) string {
		if uptimeSeconds > 0 {
			hours := uptimeSeconds / 3600
			mins := (uptimeSeconds % 3600) / 60
			if hours > 0 {
				return fmt.Sprintf("up %dh%dm", hours, mins)
			}
			return fmt.Sprintf("up %dm", mins)
		}
		if idleSeconds <= 0 {
			return "-"
		}
		mins := idleSeconds / 60
		if mins > 0 {
			return fmt.Sprintf("idle %dm", mins)
		}
		return fmt.Sprintf("idle %ds", idleSeconds)
	}

	// Build header
	fmt.Println()
	fmt.Printf("%s %s\n", titleStyle.Render("Session:"), result.Session)
	if healthWatch {
		fmt.Printf("%s %s (refreshing every %ds)\n",
			mutedStyle.Render("Checked:"),
			result.CheckedAt.Format("15:04:05"),
			healthInterval)
	}
	fmt.Println()

	// Build table header - include Uptime column
	header := fmt.Sprintf("%-6s │ %-10s │ %-10s │ %-10s │ %-12s │ %s",
		"Pane", "Agent", "Status", "Activity", "Uptime", "Issues")
	fmt.Println(mutedStyle.Render(header))
	fmt.Println(mutedStyle.Render(strings.Repeat("─", 85)))

	// Build table rows
	for _, agent := range result.Agents {
		// Format issues
		issueStr := "-"
		if len(agent.Issues) > 0 {
			var issueStrs []string
			for _, issue := range agent.Issues {
				// Skip restart_count in issues display (shown separately in uptime)
				if issue.Type == "restart_count" {
					continue
				}
				issueStrs = append(issueStrs, issue.Message)
			}
			if len(issueStrs) > 0 {
				issueStr = strings.Join(issueStrs, ", ")
			}
		}

		// Add stale timing if relevant and not already showing issues
		if agent.Activity == health.ActivityStale && agent.IdleSeconds > 0 && issueStr == "-" {
			mins := agent.IdleSeconds / 60
			if mins > 0 {
				issueStr = fmt.Sprintf("no output %dm", mins)
			}
		}

		// Format uptime/idle
		uptimeStr := formatDuration(agent.UptimeSeconds, agent.IdleSeconds)

		// Check for restart count in issues
		for _, issue := range agent.Issues {
			if issue.Type == "restart_count" {
				uptimeStr = fmt.Sprintf("%s (%s)", uptimeStr, issue.Message)
				break
			}
		}

		row := fmt.Sprintf("%-6d │ %-10s │ %-10s │ %-10s │ %-12s │ %s",
			agent.Pane,
			truncateString(agent.AgentType, 10),
			statusIcon(agent.Status),
			activityStr(agent.Activity),
			truncateString(uptimeStr, 12),
			issueStr)
		fmt.Println(row)

		// In verbose mode, show additional details
		if healthVerbose && len(agent.Issues) > 0 {
			for _, issue := range agent.Issues {
				if issue.Type == "restart_count" {
					continue // Already shown in uptime column
				}
				fmt.Printf("       │ %s: %s\n",
					mutedStyle.Render(issue.Type),
					issue.Message)
			}
		}
	}

	fmt.Println()

	// Summary box
	summary := fmt.Sprintf("Overall: %d healthy, %d warning, %d error",
		result.Summary.Healthy,
		result.Summary.Warning,
		result.Summary.Error)
	fmt.Println(boxStyle.Render(summary))
	fmt.Println()

	// Don't exit in watch mode - only set exit code on final display
	if !healthWatch {
		switch result.OverallStatus {
		case health.StatusError:
			return robot.ExitResultForCode(2, errors.New("session health status is error"), false)
		case health.StatusWarning:
			return robot.ExitResultForCode(1, errors.New("session health status is warning"), false)
		}
	}

	return nil
}

// truncateString truncates a string to maxLen runes with ellipsis if needed
func truncateString(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-1]) + "…"
}

func runHealthBackpressure(cmd *cobra.Command, session string, showHeatmap bool) error {
	out, err := robot.GetBackpressure(robot.BackpressureOptions{
		Session: strings.TrimSpace(session),
	})
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if IsJSONOutput() {
		data, marshalErr := json.MarshalIndent(out, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		_, err = fmt.Fprintln(w, string(data))
		return err
	}
	if !out.Success {
		return fmt.Errorf("%s", out.Error)
	}

	fmt.Fprintf(w, "Backpressure Decision: %s (surfaces=%d warnings=%d heatmap_buckets=%d)\n",
		out.Dashboard.Decision,
		out.Dashboard.SurfaceCount,
		out.Dashboard.WarningCount,
		out.Dashboard.HeatmapBuckets,
	)
	fmt.Fprintf(w, "Load-Shedding Contract [%s]: decision=%s action=%s",
		out.LoadShedding.SchemaVersion,
		out.LoadShedding.Decision,
		out.LoadShedding.RecommendedAction,
	)
	if out.LoadShedding.ErrorCode != "" {
		fmt.Fprintf(w, " error_code=%s", out.LoadShedding.ErrorCode)
	}
	if out.LoadShedding.RetryAfterMS > 0 {
		fmt.Fprintf(w, " retry_after_ms=%d", out.LoadShedding.RetryAfterMS)
	}
	if out.LoadShedding.DegradedSurface != "" {
		fmt.Fprintf(w, " degraded_surface=%s", out.LoadShedding.DegradedSurface)
	}
	fmt.Fprintln(w)

	if len(out.Snapshot.ReasonCodes) > 0 {
		reasons := make([]string, 0, len(out.Snapshot.ReasonCodes))
		for _, r := range out.Snapshot.ReasonCodes {
			reasons = append(reasons, string(r))
		}
		fmt.Fprintf(w, "Reason Codes: %s\n", strings.Join(reasons, ", "))
	}

	for _, surf := range out.Snapshot.Surfaces {
		target := string(surf.Surface)
		if surf.Session != "" {
			target += ":" + surf.Session
		}
		if surf.Command != "" {
			target += "(" + surf.Command + ")"
		}
		fmt.Fprintf(w, "  - %-28s decision=%-8s queue=%d/%d dropped=%d latency=%dms\n",
			target,
			surf.Decision,
			surf.QueueDepth,
			surf.QueueCapacity,
			surf.DroppedCount,
			surf.LatencyMS,
		)
	}

	if showHeatmap || !out.Heatmap.Empty {
		if out.Heatmap.Empty {
			fmt.Fprintln(w, "Operator Heatmap: empty (no overloaded surfaces)")
		} else {
			fmt.Fprintf(w, "Operator Heatmap (%d bucket(s)):\n", len(out.Heatmap.Buckets))
			for _, b := range out.Heatmap.Buckets {
				fmt.Fprintf(w, "  * [%s] severity=%s score=%d surface=%s session=%s action=%s\n",
					b.HeatmapBucket,
					b.Severity,
					b.Score,
					b.Surface,
					b.Session,
					b.RecommendedAction,
				)
			}
		}
	}

	if len(out.Snapshot.CoalescingRecommendations) > 0 {
		fmt.Fprintln(w, "Coalescing Recommendations:")
		for _, rec := range out.Snapshot.CoalescingRecommendations {
			fmt.Fprintf(w, "  - [%s] %s (%s): %s\n", rec.Surface, rec.Action, rec.Reason, rec.Hint)
		}
	}

	if len(out.Snapshot.Warnings) > 0 {
		fmt.Fprintln(w, "Source Warnings:")
		for _, warn := range out.Snapshot.Warnings {
			fmt.Fprintf(w, "  ! [%s] %s\n", warn.Surface, warn.Hint)
		}
	}
	return nil
}
