package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

func newLogsCmd() *cobra.Command {
	var panesArg string
	var follow bool
	var filter string
	var limit int
	var aggregate bool

	cmd := &cobra.Command{
		Use:   "logs <session>",
		Short: "Aggregate and filter logs from all agents",
		Long: `View aggregated logs from all agent panes in a session.

By default, shows recent logs from all agent panes. Use flags to filter
and customize the output.

Examples:
  ntm logs myproject                    # All agent logs
  ntm logs myproject --panes=1,2        # Only panes 1 and 2
  ntm logs myproject --follow           # Stream new logs
  ntm logs myproject --filter="error"   # Filter by regex pattern
  ntm logs myproject --aggregate        # Interleaved view with prefixes
  ntm logs myproject --json             # JSON output

Output Format (aggregated):
  [cc:2] 10:30:15 Starting implementation...
  [cod:3] 10:30:16 Running tests...
  [gmi:4] 10:30:17 Analyzing code...

The prefix shows agent type and pane index.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session := args[0]
			res, err := ResolveSessionWithOptions(session, cmd.OutOrStdout(), SessionResolveOptions{TreatAsJSON: IsJSONOutput()})
			if err != nil {
				return err
			}
			if res.Session == "" {
				return nil
			}
			res.ExplainIfInferred(os.Stderr)
			session = res.Session

			// Parse panes argument (N, W.P, or %N selectors)
			if cmd.Flags().Changed("panes") && strings.TrimSpace(panesArg) == "" {
				return errors.New("--panes cannot be empty")
			}
			paneSelectors, err := robot.ParsePaneSelectorsArg(panesArg)
			if err != nil {
				return err
			}

			opts := robot.LogsOptions{
				Session:       session,
				PaneSelectors: paneSelectors,
				Limit:         limit,
				Filter:        filter,
			}

			// Handle follow mode
			if follow {
				return runLogsFollow(opts)
			}

			// Handle JSON output
			if IsJSONOutput() {
				if aggregate {
					result, err := robot.GetAggregatedLogs(opts)
					if err != nil {
						return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
					}
					if !result.Success {
						cause := errors.New(result.Error)
						if result.Error == "" {
							cause = errors.New("aggregated log inspection failed")
						}
						return emitJSONFailureEnvelopeWithCause(result, cause)
					}
					return output.PrintJSON(result)
				}
				return robot.PrintLogs(opts)
			}

			// Human-readable output
			if aggregate {
				return runLogsAggregated(opts)
			}
			return runLogsPanes(opts)
		},
	}

	cmd.Flags().StringVar(&panesArg, "panes", "", "Filter to specific panes (comma-separated N, W.P, or %N)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Stream new logs continuously")
	cmd.Flags().StringVar(&filter, "filter", "", "Filter lines by regex pattern")
	cmd.Flags().IntVarP(&limit, "limit", "n", 100, "Max lines per pane")
	cmd.Flags().BoolVarP(&aggregate, "aggregate", "a", false, "Show interleaved aggregated view")

	cmd.ValidArgsFunction = completeSessionArgs

	return cmd
}

// runLogsPanes displays logs grouped by pane (default view).
func runLogsPanes(opts robot.LogsOptions) error {
	logsOutput, err := robot.GetLogs(opts)
	if err != nil {
		return err
	}

	if !logsOutput.Success {
		return fmt.Errorf("%s", logsOutput.Error)
	}

	th := theme.Current()

	// Style helpers
	headerStyle := lipgloss.NewStyle().Bold(true).Foreground(th.Primary)
	paneStyle := lipgloss.NewStyle().Bold(true).Foreground(th.Secondary)
	dimStyle := lipgloss.NewStyle().Foreground(th.Subtext)

	// Print header
	fmt.Println(headerStyle.Render(fmt.Sprintf("Logs from session: %s", logsOutput.Session)))
	fmt.Println(dimStyle.Render(fmt.Sprintf("Captured at: %s", logsOutput.CapturedAt.Format(time.RFC3339))))
	fmt.Println()

	// Print logs for each pane
	for _, paneLogs := range logsOutput.Panes {
		// Pane header
		paneHeader := fmt.Sprintf("=== Pane %d (%s) ===", paneLogs.Pane, paneLogs.AgentType)
		if paneLogs.Truncated {
			paneHeader += " [truncated]"
		}
		fmt.Println(paneStyle.Render(paneHeader))

		// Print lines
		if len(paneLogs.Lines) == 0 {
			fmt.Println(dimStyle.Render("  (no output)"))
		} else {
			for _, line := range paneLogs.Lines {
				fmt.Println("  " + line)
			}
		}
		fmt.Println()
	}

	// Summary
	fmt.Println(dimStyle.Render(fmt.Sprintf(
		"Total: %d panes, %d lines%s",
		logsOutput.Summary.TotalPanes,
		logsOutput.Summary.TotalLines,
		func() string {
			if logsOutput.Summary.TruncatedPanes > 0 {
				return fmt.Sprintf(" (%d truncated)", logsOutput.Summary.TruncatedPanes)
			}
			return ""
		}(),
	)))

	return nil
}

// runLogsAggregated displays interleaved logs with pane prefixes.
func runLogsAggregated(opts robot.LogsOptions) error {
	logsOutput, err := robot.GetAggregatedLogs(opts)
	if err != nil {
		return err
	}

	if !logsOutput.Success {
		return fmt.Errorf("%s", logsOutput.Error)
	}

	th := theme.Current()

	for _, entry := range logsOutput.Entries {
		prefix := aggregatedLogPrefix(entry.AgentType, entry.Pane, th)
		fmt.Printf("%s %s\n", prefix, entry.Line)
	}

	return nil
}

// runLogsFollow streams logs continuously.
func runLogsFollow(opts robot.LogsOptions) error {
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	if !tmux.SessionExists(opts.Session) {
		return fmt.Errorf("session '%s' not found", opts.Session)
	}

	// Create streamer
	streamOpts := robot.StreamLogsOptions{
		Session:       opts.Session,
		Panes:         opts.Panes,
		PaneSelectors: opts.PaneSelectors,
		Interval:      time.Second,
		Filter:        opts.Filter,
	}
	streamer, err := robot.NewLogsStreamer(streamOpts)
	if err != nil {
		return err
	}

	th := theme.Current()

	// Set up signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer signal.Stop(sigCh)

	// Print header
	headerStyle := lipgloss.NewStyle().Bold(true).Foreground(th.Primary)
	dimStyle := lipgloss.NewStyle().Foreground(th.Subtext)

	if !IsJSONOutput() {
		fmt.Println(headerStyle.Render(fmt.Sprintf("Following logs from session: %s", opts.Session)))
		fmt.Println(dimStyle.Render("Press Ctrl+C to stop"))
		fmt.Println()
	}

	// Do initial capture to establish baseline; fail fast on permanent pane selector errors.
	if _, err := streamer.Poll(ctx); err != nil {
		var selErr *tmux.PaneSelectorError
		if errors.As(err, &selErr) {
			return err
		}
	}

	// Stream loop
	ticker := time.NewTicker(streamOpts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if !IsJSONOutput() {
				fmt.Println()
				fmt.Println(dimStyle.Render("Stopped."))
			}
			return nil
		case <-ticker.C:
			entries, err := streamer.Poll(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil // Context cancelled, not an error
				}
				var selErr *tmux.PaneSelectorError
				if errors.As(err, &selErr) {
					return err
				}
				continue // Ignore transient errors
			}

			for _, entry := range entries {
				for _, line := range entry.NewLines {
					if IsJSONOutput() {
						// JSON output for each new line
						jsonEntry := map[string]interface{}{
							"pane":         entry.Pane,
							"window_index": entry.WindowIndex,
							"agent_type":   entry.AgentType,
							"line":         line,
							"timestamp":    entry.Timestamp.Format(time.RFC3339),
						}
						if entry.PaneID != "" {
							jsonEntry["pane_id"] = entry.PaneID
						}
						if err := json.NewEncoder(os.Stdout).Encode(jsonEntry); err != nil {
							return fmt.Errorf("encode followed log entry: %w", err)
						}
					} else {
						// Human-readable output
						prefix := aggregatedLogPrefix(entry.AgentType, entry.Pane, th)

						timestamp := lipgloss.NewStyle().
							Foreground(th.Subtext).
							Render(entry.Timestamp.Format("15:04:05"))

						fmt.Printf("%s %s %s\n", prefix, timestamp, line)
					}
				}
			}
		}
	}
}

// Helper for short agent type formatting
func shortAgentTypeLocal(agentType string) string {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return "cc"
	case agent.AgentTypeCodex:
		return "cod"
	case agent.AgentTypeGemini:
		return "gmi"
	case agent.AgentTypeAntigravity:
		return "agy"
	case agent.AgentTypeGrok:
		return "grok"
	case agent.AgentTypePi:
		return "pi"
	case agent.AgentTypeCursor:
		return "cur"
	case agent.AgentTypeWindsurf:
		return "ws"
	case agent.AgentTypeAider:
		return "aid"
	case agent.AgentTypeOpencode:
		return "oc"
	case agent.AgentTypeOmp:
		return "omp"
	case agent.AgentTypeOllama:
		return "oll"
	case agent.AgentTypeUser:
		return "usr"
	case agent.AgentTypeUnknown:
		return "unk"
	default:
		agentType = strings.TrimSpace(strings.ToLower(agentType))
		if agentType == "" {
			return "unk"
		}
		if len(agentType) > 3 {
			return agentType[:3]
		}
		return agentType
	}
}

func logsAgentTypeColor(agentType string, th theme.Theme) lipgloss.Color {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return th.Claude
	case agent.AgentTypeCodex:
		return th.Codex
	case agent.AgentTypeGemini:
		return th.Gemini
	case agent.AgentTypeAntigravity:
		return th.Lavender
	case agent.AgentTypeGrok:
		return th.Peach
	case agent.AgentTypePi:
		return th.Teal
	case agent.AgentTypeCursor:
		return th.Cursor
	case agent.AgentTypeWindsurf:
		return th.Windsurf
	case agent.AgentTypeAider:
		return th.Aider
	case agent.AgentTypeOpencode:
		return th.Opencode
	case agent.AgentTypeOmp:
		return th.Sky
	case agent.AgentTypeOllama:
		return th.Ollama
	case agent.AgentTypeUser:
		return th.User
	default:
		return th.Text
	}
}

func aggregatedLogPrefix(agentType string, pane int, th theme.Theme) string {
	return lipgloss.NewStyle().
		Foreground(logsAgentTypeColor(agentType, th)).
		Bold(true).
		Render(fmt.Sprintf("[%s:%d]", shortAgentTypeLocal(agentType), pane))
}
