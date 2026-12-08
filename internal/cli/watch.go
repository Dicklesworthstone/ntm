package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
	"github.com/Dicklesworthstone/ntm/internal/watcher"
)

func newWatchCmd() *cobra.Command {
	var (
		filterClaude      bool
		filterCodex       bool
		filterGemini      bool
		filterAntigravity bool
		filterGrok        bool
		filterCursor      bool
		filterWindsurf    bool
		filterAider       bool
		filterOpencode    bool
		filterOmp         bool
		filterPi          bool
		filterOllama      bool
		filterPane        string
		activityOnly      bool
		tailLines         int
		noColor           bool
		noTimestamps      bool
		pollInterval      string
		watchBead         string
		watchPattern      string
		watchCommand      string
	)

	cmd := &cobra.Command{
		Use:     "watch [session-name]",
		Aliases: []string{"w"},
		Short:   "Stream agent output or watch files to trigger commands",
		Long: `Watch mode streams agent output or monitors files.

1. Stream output (default):
   Monitor agent activity without attaching to the tmux session.

2. File watcher:
   Monitor file changes and trigger commands in the session.

Examples:
  ntm watch myproject              # Stream all panes
  ntm watch myproject --cc         # Only Claude agents
  ntm watch myproject --bead=bd-123 # Track mentions/status for one bead
  ntm watch myproject --pattern="*.go" --command="go test ./..." # Run tests on change`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session string
			if len(args) > 0 {
				session = args[0]
			}

			interval, err := parseWatchInterval(pollInterval)
			if err != nil {
				return err
			}

			opts := watchOptions{
				filterClaude:      filterClaude,
				filterCodex:       filterCodex,
				filterGemini:      filterGemini,
				filterAntigravity: filterAntigravity,
				filterGrok:        filterGrok,
				filterCursor:      filterCursor,
				filterWindsurf:    filterWindsurf,
				filterAider:       filterAider,
				filterOpencode:    filterOpencode,
				filterOmp:         filterOmp,
				filterPi:          filterPi,
				filterOllama:      filterOllama,
				filterPane:        filterPane,
				activityOnly:      activityOnly,
				tailLines:         tailLines,
				noColor:           noColor,
				noTimestamps:      noTimestamps,
				pollInterval:      interval,
				watchBead:         watchBead,
				intervalSet:       cmd.Flags().Changed("interval"),
				watchPattern:      watchPattern,
				watchCommand:      watchCommand,
			}

			return runWatch(cmd.Context(), session, opts)
		},
	}

	cmd.Flags().BoolVar(&filterClaude, "cc", false, "Only watch Claude agents")
	cmd.Flags().BoolVar(&filterCodex, "cod", false, "Only watch Codex agents")
	cmd.Flags().BoolVar(&filterGemini, "gmi", false, "Only watch Gemini agents")
	cmd.Flags().BoolVar(&filterAntigravity, "agy", false, "Only watch Antigravity agents")
	cmd.Flags().BoolVar(&filterGrok, "grok", false, "Only watch Grok Build agents")
	cmd.Flags().BoolVar(&filterCursor, "cursor", false, "Only watch Cursor agents")
	cmd.Flags().BoolVar(&filterWindsurf, "windsurf", false, "Only watch Windsurf agents")
	cmd.Flags().BoolVar(&filterAider, "aider", false, "Only watch Aider agents")
	cmd.Flags().BoolVar(&filterOpencode, "oc", false, "Only watch OpenCode (oc) agents")
	cmd.Flags().BoolVar(&filterOmp, "omp", false, "Only watch Oh My Pi (omp) agents")
	cmd.Flags().BoolVar(&filterPi, "pi", false, "Only watch Pi Coding Agent (pi) agents")
	cmd.Flags().BoolVar(&filterOllama, "ollama", false, "Only watch Ollama agents")
	cmd.Flags().StringVar(&filterPane, "pane", "", "Watch specific pane (by name or index)")
	cmd.Flags().BoolVar(&activityOnly, "activity", false, "Only print when new output appears")
	cmd.Flags().IntVar(&tailLines, "tail", 20, "Start with last N lines of output")
	cmd.Flags().BoolVar(&noColor, "no-color", false, "Disable colors")
	cmd.Flags().BoolVar(&noTimestamps, "no-timestamps", false, "Disable timestamps")
	cmd.Flags().StringVar(&pollInterval, "interval", "250ms", "Poll interval (e.g. 250ms, 2s, or integer milliseconds)")
	cmd.Flags().StringVar(&watchBead, "bead", "", "Track mentions of a bead ID across agent panes")
	cmd.Flags().StringVar(&watchPattern, "pattern", "", "File pattern to watch (e.g. '*.go')")
	cmd.Flags().StringVar(&watchCommand, "command", "", "Command to send to agent on change")
	cmd.ValidArgsFunction = completeSessionArgs
	_ = cmd.RegisterFlagCompletionFunc("pane", completePaneIndexes)

	return cmd
}

type watchOptions struct {
	filterClaude      bool
	filterCodex       bool
	filterGemini      bool
	filterAntigravity bool
	filterGrok        bool
	filterCursor      bool
	filterWindsurf    bool
	filterAider       bool
	filterOpencode    bool
	filterOmp         bool
	filterPi          bool
	filterOllama      bool
	filterPane        string
	activityOnly      bool
	tailLines         int
	noColor           bool
	noTimestamps      bool
	pollInterval      time.Duration
	watchBead         string
	intervalSet       bool
	watchPattern      string
	watchCommand      string
}

func runWatch(parent context.Context, session string, opts watchOptions) error {
	if parent == nil {
		return fmt.Errorf("watch requires a command context")
	}
	if err := parent.Err(); err != nil {
		return fmt.Errorf("watch canceled: %w", err)
	}
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	res, err := ResolveSession(session, os.Stdout)
	if err != nil {
		return err
	}
	if res.Session == "" {
		return nil
	}
	res.ExplainIfInferred(os.Stderr)
	session = res.Session

	exists, err := tmux.SessionExistsContext(parent, session)
	if err != nil {
		return fmt.Errorf("checking watch session: %w", err)
	}
	if !exists {
		return fmt.Errorf("session '%s' not found", session)
	}

	// Setup context with cancellation
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Handle Ctrl+C
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-sigChan:
			if !IsJSONOutput() {
				fmt.Println("\n\nWatch mode stopped.")
			}
			cancel()
		case <-done:
		}
	}()

	// Get theme for colors
	t := theme.Current()

	// File watching mode
	if opts.watchPattern != "" && opts.watchBead != "" {
		return fmt.Errorf("--pattern and --bead cannot be used together")
	}
	watchProjectDir := ""
	if opts.watchPattern != "" || opts.watchBead != "" {
		watchProjectDir, err = resolveWatchProjectDir(ctx, session, res.Inferred)
		if err != nil {
			return err
		}
	}
	if opts.watchPattern != "" {
		return runFileWatch(ctx, session, watchProjectDir, opts, t)
	}
	if opts.watchBead != "" {
		return runBeadWatch(ctx, session, watchProjectDir, opts, t)
	}

	// Start watching
	return watchLoop(ctx, session, opts, t)
}

// paneState tracks the state of a pane for diffing
type paneState struct {
	lastOutput string
}

// watchJSONFrame is one NDJSON event on the `ntm watch --json` stream.
// Every frame is a single compact JSON object terminated by a newline.
// Previously `ntm watch` had no --json handling at all and painted the
// human stream regardless (bd-ws7-docs-ux-truth-tqh3l.4).
type watchJSONFrame struct {
	Event     string   `json:"event"` // watch_started | pane_output | bead_mention | bead_status | file_change | dispatch | dispatch_error | watch_error
	Timestamp string   `json:"timestamp"`
	Session   string   `json:"session"`
	Pane      string   `json:"pane,omitempty"`
	PaneID    string   `json:"pane_id,omitempty"`
	AgentType string   `json:"agent_type,omitempty"`
	Lines     []string `json:"lines,omitempty"`
	Bead      string   `json:"bead,omitempty"`
	Text      string   `json:"text,omitempty"`
	Status    string   `json:"status,omitempty"`
	Path      string   `json:"path,omitempty"`
	Delivered int      `json:"delivered,omitempty"`
	Failed    int      `json:"failed,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// emitWatchJSONFrame stamps and writes one NDJSON frame to stdout.
func emitWatchJSONFrame(frame watchJSONFrame) {
	frame.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	_ = json.NewEncoder(os.Stdout).Encode(frame)
}

// watchPaneLabel matches the human stream's pane prefix.
func watchPaneLabel(pane tmux.Pane) string {
	if pane.Title != "" {
		return pane.Title
	}
	return fmt.Sprintf("pane-%d", pane.Index)
}

func watchLoop(ctx context.Context, session string, opts watchOptions, t theme.Theme) error {
	paneStates := make(map[string]*paneState)
	firstRun := true

	// Print header (NDJSON mode announces the stream instead of chrome)
	if IsJSONOutput() {
		emitWatchJSONFrame(watchJSONFrame{Event: "watch_started", Session: session})
	} else if !opts.noColor {
		header := lipgloss.NewStyle().
			Bold(true).
			Foreground(t.Blue).
			Render(fmt.Sprintf("Watching session: %s", session))
		fmt.Printf("\n%s\n", header)
		fmt.Println(lipgloss.NewStyle().Foreground(t.Overlay).Render("Press Ctrl+C to stop\n"))
	} else {
		fmt.Printf("\nWatching session: %s\n", session)
		fmt.Println("Press Ctrl+C to stop")
	}

	ticker := time.NewTicker(opts.pollInterval)
	defer ticker.Stop()

	for {
		// Initial run proceeds immediately; subsequent runs wait for the poll interval.
		if !firstRun {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
		}

		// Get panes
		panes, err := tmux.GetPanesContext(ctx, session)
		if err != nil {
			return fmt.Errorf("failed to get panes: %w", err)
		}

		// Filter panes
		filteredPanes := filterPanes(panes, opts)

		// Process each pane
		for _, pane := range filteredPanes {
			paneKey := pane.ID

			// Initialize state if needed
			if paneStates[paneKey] == nil {
				paneStates[paneKey] = &paneState{}
			}
			state := paneStates[paneKey]

			// Capture output
			lines := opts.tailLines
			if !firstRun {
				lines = 100 // Capture more to find diff
			}
			output, err := tmux.CapturePaneOutputContext(ctx, pane.ID, lines)
			if err != nil {
				if opts.activityOnly {
					continue
				}
				return fmt.Errorf("failed to capture pane output: %w", err)
			}

			// Compute diff
			newOutput := computeDiff(state.lastOutput, output)
			if newOutput == "" && opts.activityOnly {
				continue
			}

			// On first run, show tail
			if firstRun && output != "" {
				emitWatchPaneOutput(session, pane, output, opts, t)
				state.lastOutput = output
				continue
			}

			// Print new output if any
			if newOutput != "" {
				emitWatchPaneOutput(session, pane, newOutput, opts, t)
				state.lastOutput = output
			}
		}

		firstRun = false
	}
}

func resolveWatchProjectDir(ctx context.Context, session string, inferred bool) (string, error) {
	if dir := strings.TrimSpace(resolveCommandProjectDirForSession(ctx, session, inferred)); dir != "" {
		return dir, nil
	}
	if inferred {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(cwd) != "" {
			return cwd, nil
		}
	}
	return "", fmt.Errorf("getting project root failed")
}

func watchEventMatchesPattern(pattern, watchRoot, eventPath string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if strings.Contains(pattern, string(os.PathSeparator)) || strings.Contains(pattern, "/") {
		rootAbs, err := filepath.Abs(watchRoot)
		if err != nil {
			return false
		}
		eventAbs, err := filepath.Abs(eventPath)
		if err != nil {
			return false
		}
		rel, err := filepath.Rel(rootAbs, eventAbs)
		if err != nil {
			return false
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return false
		}
		matched, _ := filepath.Match(filepath.ToSlash(pattern), filepath.ToSlash(rel))
		return matched
	}
	matched, _ := filepath.Match(pattern, filepath.Base(eventPath))
	return matched
}

func runBeadWatch(ctx context.Context, session, projectDir string, opts watchOptions, t theme.Theme) error {
	mentionRE, err := beadMentionRegexp(opts.watchBead)
	if err != nil {
		return err
	}

	statusPoll := 30 * time.Second
	if opts.intervalSet {
		statusPoll = opts.pollInterval
	}

	if IsJSONOutput() {
		emitWatchJSONFrame(watchJSONFrame{Event: "watch_started", Session: session, Bead: opts.watchBead})
	} else if !opts.noColor {
		header := lipgloss.NewStyle().
			Bold(true).
			Foreground(t.Blue).
			Render(fmt.Sprintf("Watching bead %s in session: %s", opts.watchBead, session))
		fmt.Printf("\n%s\n", header)
		fmt.Println(lipgloss.NewStyle().Foreground(t.Overlay).Render("Press Ctrl+C to stop\n"))
	} else {
		fmt.Printf("\nWatching bead %s in session: %s\n", opts.watchBead, session)
		fmt.Println("Press Ctrl+C to stop")
	}

	paneStates := make(map[string]*paneState)
	ticker := time.NewTicker(opts.pollInterval)
	defer ticker.Stop()

	lastStatus := ""
	lastStatusCheck := time.Time{}
	firstRun := true

	for {
		if !firstRun {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return nil
			default:
			}
		}

		panes, err := tmux.GetPanesContext(ctx, session)
		if err != nil {
			return fmt.Errorf("failed to get panes: %w", err)
		}
		filteredPanes := filterPanes(panes, opts)

		for _, pane := range filteredPanes {
			if pane.Type == tmux.AgentUser {
				continue
			}

			if paneStates[pane.ID] == nil {
				paneStates[pane.ID] = &paneState{}
			}
			state := paneStates[pane.ID]

			output, err := tmux.CapturePaneOutputContext(ctx, pane.ID, 200)
			if err != nil {
				continue
			}

			diff := output
			if state.lastOutput != "" {
				diff = computeDiff(state.lastOutput, output)
			}
			state.lastOutput = output

			if diff == "" {
				continue
			}
			for _, mention := range extractBeadMentions(diff, mentionRE) {
				if IsJSONOutput() {
					emitWatchJSONFrame(watchJSONFrame{
						Event:     "bead_mention",
						Session:   session,
						Pane:      watchPaneLabel(pane),
						PaneID:    pane.ID,
						AgentType: tmux.AgentType(pane.Type).Canonical().String(),
						Bead:      opts.watchBead,
						Text:      mention,
					})
					continue
				}
				printBeadMention(pane, mention, opts, t)
			}
		}

		if lastStatusCheck.IsZero() || time.Since(lastStatusCheck) >= statusPoll {
			status, statusErr := bv.GetBeadStatus(projectDir, opts.watchBead)
			if statusErr != nil {
				status = "unknown"
			}
			if status != lastStatus {
				if IsJSONOutput() {
					frame := watchJSONFrame{
						Event:   "bead_status",
						Session: session,
						Bead:    opts.watchBead,
						Status:  status,
					}
					if statusErr != nil {
						frame.Error = statusErr.Error()
					}
					emitWatchJSONFrame(frame)
				} else {
					printBeadStatus(status, statusErr, opts, t)
				}
				lastStatus = status
			}
			lastStatusCheck = time.Now()
		}

		firstRun = false
	}
}

func (opts watchOptions) agentFilter() AgentFilter {
	return AgentFilter{
		Claude:      opts.filterClaude,
		Codex:       opts.filterCodex,
		Gemini:      opts.filterGemini,
		Antigravity: opts.filterAntigravity,
		Grok:        opts.filterGrok,
		Cursor:      opts.filterCursor,
		Windsurf:    opts.filterWindsurf,
		Aider:       opts.filterAider,
		Opencode:    opts.filterOpencode,
		Omp:         opts.filterOmp,
		Pi:          opts.filterPi,
		Ollama:      opts.filterOllama,
	}
}

func filterPanes(panes []tmux.Pane, opts watchOptions) []tmux.Pane {
	af := opts.agentFilter()
	// If no filters, return all panes
	if af.IsEmpty() && opts.filterPane == "" {
		return panes
	}

	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	var filtered []tmux.Pane
	for _, p := range panes {
		// Filter by specific pane
		if opts.filterPane != "" {
			if p.Title == opts.filterPane || tmux.PaneMatchesSelector(p, opts.filterPane, multiWindow) {
				filtered = append(filtered, p)
			}
			continue
		}

		// Filter by agent type
		if matchesLegacySendTypeFilter(p, opts.filterClaude, opts.filterCodex, opts.filterGemini) ||
			af.Matches(p.Type) {
			filtered = append(filtered, p)
		}
	}

	return filtered
}

func computeDiff(old, new string) string {
	if old == "" {
		return new
	}

	oldLines := strings.Split(old, "\n")
	newLines := strings.Split(new, "\n")

	// Find where old output ends in new output
	// Look for the last line of old output in new output
	if len(oldLines) == 0 {
		return new
	}

	lastOld := strings.TrimSpace(oldLines[len(oldLines)-1])
	if lastOld == "" && len(oldLines) > 1 {
		lastOld = strings.TrimSpace(oldLines[len(oldLines)-2])
	}

	// Find this line in new output
	startIdx := -1
	for i := len(newLines) - 1; i >= 0; i-- {
		if strings.TrimSpace(newLines[i]) == lastOld {
			startIdx = i + 1
			break
		}
	}

	if startIdx < 0 || startIdx >= len(newLines) {
		// Couldn't find overlap, just check if output changed
		if old == new {
			return ""
		}
		// Return all new content
		return new
	}

	// Return only new lines
	newContent := strings.Join(newLines[startIdx:], "\n")
	return strings.TrimRight(newContent, "\n")
}

// emitWatchPaneOutput routes one new-output chunk to the active surface:
// an NDJSON pane_output frame under --json, the styled text stream otherwise.
func emitWatchPaneOutput(session string, pane tmux.Pane, output string, opts watchOptions, t theme.Theme) {
	if output == "" {
		return
	}
	if IsJSONOutput() {
		lines := make([]string, 0)
		for _, line := range strings.Split(output, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			return
		}
		emitWatchJSONFrame(watchJSONFrame{
			Event:     "pane_output",
			Session:   session,
			Pane:      watchPaneLabel(pane),
			PaneID:    pane.ID,
			AgentType: tmux.AgentType(pane.Type).Canonical().String(),
			Lines:     lines,
		})
		return
	}
	printPaneOutput(pane, output, opts, t)
}

func printPaneOutput(pane tmux.Pane, output string, opts watchOptions, t theme.Theme) {
	if output == "" {
		return
	}

	// Create prefix style based on agent type
	prefixColor := paneOutputPrefixColor(pane.Type, t)

	// Build prefix
	prefix := pane.Title
	if prefix == "" {
		prefix = fmt.Sprintf("pane-%d", pane.Index)
	}

	timestamp := ""
	if !opts.noTimestamps {
		timestamp = time.Now().Format("15:04:05")
	}

	// Print each line with prefix
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		if opts.noColor {
			if timestamp != "" {
				fmt.Printf("[%s %s] %s\n", prefix, timestamp, line)
			} else {
				fmt.Printf("[%s] %s\n", prefix, line)
			}
		} else {
			prefixStyle := lipgloss.NewStyle().
				Foreground(prefixColor).
				Bold(true)

			timeStyle := lipgloss.NewStyle().
				Foreground(t.Overlay)

			if timestamp != "" {
				fmt.Printf("%s %s %s\n",
					prefixStyle.Render(fmt.Sprintf("[%s", prefix)),
					timeStyle.Render(timestamp+"]"),
					line)
			} else {
				fmt.Printf("%s %s\n",
					prefixStyle.Render(fmt.Sprintf("[%s]", prefix)),
					line)
			}
		}
	}
}

func paneOutputPrefixColor(agentType tmux.AgentType, t theme.Theme) lipgloss.Color {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return t.Claude
	case agent.AgentTypeCodex:
		return t.Codex
	case agent.AgentTypeGemini:
		return t.Gemini
	case agent.AgentTypeAntigravity:
		return t.Lavender
	case agent.AgentTypeGrok:
		return t.Peach
	case agent.AgentTypeCursor:
		return t.Cursor
	case agent.AgentTypeWindsurf:
		return t.Windsurf
	case agent.AgentTypeAider:
		return t.Aider
	case agent.AgentTypeOpencode:
		return t.Opencode
	case agent.AgentTypeOmp:
		return t.Sky
	case agent.AgentTypePi:
		return t.Teal
	case agent.AgentTypeOllama:
		return t.Ollama
	case agent.AgentTypeUser:
		return t.User
	default:
		return t.Green
	}
}

func runFileWatch(ctx context.Context, session, watchRoot string, opts watchOptions, t theme.Theme) error {
	if opts.watchCommand == "" {
		return fmt.Errorf("--command is required with --pattern")
	}
	if ctx == nil {
		return fmt.Errorf("file watch requires a command context")
	}
	promptService, err := dispatchsvc.NewService(dispatchsvc.Ports{
		Redactor:  shellFinalMessageRedactor(activeShellDispatchRedactionConfig()),
		Protocols: shellDispatchProtocolPlanner{},
		Deliverer: dispatchsvc.TMUXDeliverer{},
		Lifecycle: dispatchsvc.LifecycleHooks{
			AfterReceipt: func(_ context.Context, delivery dispatchsvc.Delivery, receipt dispatchsvc.Receipt) {
				if receipt.Status == dispatchsvc.ReceiptDelivered {
					addTimelinePromptMarker(session, delivery.Target.Pane, delivery.Message)
				}
			},
		},
	})
	if err != nil {
		return fmt.Errorf("preparing file-watch prompt dispatch: %w", err)
	}

	if IsJSONOutput() {
		emitWatchJSONFrame(watchJSONFrame{
			Event:   "watch_started",
			Session: session,
			Path:    watchRoot,
			Text:    opts.watchPattern,
		})
	} else {
		fmt.Printf("\nWatching files matching '%s' in %s...\n", opts.watchPattern, watchRoot)
		fmt.Printf("Will run command: %s\n", opts.watchCommand)
		fmt.Println("Press Ctrl+C to stop")
	}

	handler := func(events []watcher.Event) {
		if ctx.Err() != nil {
			return
		}
		matched := false
		for _, e := range events {
			if watchEventMatchesPattern(opts.watchPattern, watchRoot, e.Path) {
				matched = true
				if IsJSONOutput() {
					emitWatchJSONFrame(watchJSONFrame{Event: "file_change", Session: session, Path: e.Path})
				} else if !opts.noColor {
					fmt.Printf("File changed: %s\n", e.Path)
				}
				break
			}
		}

		if matched {
			// Determine targets
			panes, err := tmux.GetPanesContext(ctx, session)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if IsJSONOutput() {
					emitWatchJSONFrame(watchJSONFrame{Event: "dispatch_error", Session: session, Error: fmt.Sprintf("getting panes: %v", err)})
				} else {
					fmt.Printf("Error getting panes: %v\n", err)
				}
				return
			}

			targets := selectWatchCommandTargets(panes, opts)
			if len(targets) == 0 {
				if IsJSONOutput() {
					emitWatchJSONFrame(watchJSONFrame{Event: "dispatch_error", Session: session, Error: "no target agents found"})
				} else {
					fmt.Println("No target agents found")
				}
				return
			}

			if !IsJSONOutput() {
				fmt.Printf("Triggering command on %d pane(s)...\n", len(targets))
			}
			result, dispatchErr := dispatchWatchCommand(ctx, promptService, session, panes, targets, opts.watchCommand)
			if ctx.Err() != nil {
				return
			}
			if dispatchErr != nil && !IsJSONOutput() {
				fmt.Printf("File-watch dispatch completed with failures: %v\n", dispatchErr)
			}
			delivered, failed := 0, 0
			for _, receipt := range result.Receipts {
				if receipt.Status == dispatchsvc.ReceiptFailed || receipt.Status == dispatchsvc.ReceiptBlocked {
					failed++
					if IsJSONOutput() {
						emitWatchJSONFrame(watchJSONFrame{
							Event:   "dispatch_error",
							Session: session,
							PaneID:  receipt.Target.Ref.ID,
							Error:   receipt.Error,
						})
					} else {
						fmt.Printf("Failed to send to pane %s: %s\n", receipt.Target.Ref.ID, receipt.Error)
					}
				} else if receipt.Status == dispatchsvc.ReceiptDelivered {
					delivered++
				}
			}
			if IsJSONOutput() {
				emitWatchJSONFrame(watchJSONFrame{
					Event:     "dispatch",
					Session:   session,
					Text:      opts.watchCommand,
					Delivered: delivered,
					Failed:    failed,
				})
			}
		}
	}

	// A directory the watcher cannot read or watch is skipped, so changes under
	// it never trigger the command. Say so on the stream instead of dropping it.
	reportWatchError := func(err error) {
		if IsJSONOutput() {
			emitWatchJSONFrame(watchJSONFrame{Event: "watch_error", Session: session, Error: err.Error()})
		} else {
			fmt.Printf("File watch error: %v\n", err)
		}
	}

	w, err := watcher.New(handler,
		watcher.WithErrorHandler(reportWatchError),
		watcher.WithRecursive(true),
		watcher.WithPollInterval(opts.pollInterval),
		watcher.WithIgnorePaths([]string{
			".git",
			"node_modules",
			"dist",
			"build",
			"vendor",
			"coverage",
			"__pycache__",
			".venv",
			".idea",
			".vscode",
		}),
	)
	if err != nil {
		return fmt.Errorf("failed to create watcher: %w", err)
	}
	defer w.Close()

	if err := w.Add(watchRoot); err != nil {
		return fmt.Errorf("failed to watch directory: %w", err)
	}

	<-ctx.Done()
	return nil
}

func selectWatchCommandTargets(panes []tmux.Pane, opts watchOptions) []tmux.Pane {
	candidates := filterPanes(panes, opts)
	explicitPane := strings.TrimSpace(opts.filterPane) != ""
	targets := make([]tmux.Pane, 0, len(candidates))
	for _, p := range candidates {
		if p.IsServicePane() {
			continue
		}
		if !explicitPane && p.Type.Canonical() == tmux.AgentUser {
			continue
		}
		targets = append(targets, p)
	}
	return targets
}

func dispatchWatchCommand(ctx context.Context, service *dispatchsvc.Service, session string, panes, targets []tmux.Pane, message string) (dispatchsvc.Result, error) {
	includeUser := false
	safeTargets := make([]tmux.Pane, 0, len(targets))
	for _, p := range targets {
		if p.IsServicePane() {
			continue
		}
		if p.Type.Canonical() == tmux.AgentUser {
			includeUser = true
		}
		safeTargets = append(safeTargets, p)
	}
	if len(safeTargets) == 0 {
		return dispatchsvc.Result{}, fmt.Errorf("no target panes")
	}
	return service.Execute(ctx, dispatchsvc.Request{
		Session:       session,
		Panes:         panes,
		Selectors:     shellDispatchSelectors(safeTargets),
		IncludeUser:   includeUser,
		Message:       message,
		Submit:        true,
		StopOnFailure: false,
	})
}

func parseWatchInterval(raw string) (time.Duration, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 250 * time.Millisecond, nil
	}
	if millis, err := strconv.Atoi(value); err == nil {
		if millis <= 0 {
			return 0, fmt.Errorf("--interval must be positive")
		}
		if int64(millis) > math.MaxInt64/int64(time.Millisecond) {
			return 0, fmt.Errorf("--interval %q exceeds maximum supported duration", raw)
		}
		return time.Duration(millis) * time.Millisecond, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid --interval %q: use duration (e.g. 250ms, 2s) or integer milliseconds", raw)
	}
	if interval <= 0 {
		return 0, fmt.Errorf("--interval must be positive")
	}
	return interval, nil
}

func beadMentionRegexp(beadID string) (*regexp.Regexp, error) {
	id := strings.TrimSpace(beadID)
	if id == "" {
		return nil, fmt.Errorf("--bead is required")
	}
	pattern := fmt.Sprintf(`(?i)\b%s\b`, regexp.QuoteMeta(id))
	return regexp.Compile(pattern)
}

func extractBeadMentions(output string, mentionRE *regexp.Regexp) []string {
	lines := strings.Split(output, "\n")
	mentions := make([]string, 0)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if mentionRE.MatchString(trimmed) {
			mentions = append(mentions, trimmed)
		}
	}
	return mentions
}

func printBeadMention(pane tmux.Pane, line string, opts watchOptions, t theme.Theme) {
	timestamp := ""
	if !opts.noTimestamps {
		timestamp = time.Now().Format("15:04:05")
	}
	prefix := pane.Title
	if prefix == "" {
		prefix = fmt.Sprintf("pane-%d", pane.Index)
	}

	if opts.noColor {
		if timestamp != "" {
			fmt.Printf("[%s] [%s] mention: %s\n", timestamp, prefix, line)
		} else {
			fmt.Printf("[%s] mention: %s\n", prefix, line)
		}
		return
	}

	timeStyle := lipgloss.NewStyle().Foreground(t.Overlay)
	prefixStyle := lipgloss.NewStyle().Foreground(t.Blue).Bold(true)
	if timestamp != "" {
		fmt.Printf("%s %s mention: %s\n",
			timeStyle.Render("["+timestamp+"]"),
			prefixStyle.Render("["+prefix+"]"),
			line)
	} else {
		fmt.Printf("%s mention: %s\n", prefixStyle.Render("["+prefix+"]"), line)
	}
}

func printBeadStatus(status string, statusErr error, opts watchOptions, t theme.Theme) {
	timestamp := ""
	if !opts.noTimestamps {
		timestamp = time.Now().Format("15:04:05")
	}
	message := fmt.Sprintf("bead status: %s", status)
	if statusErr != nil {
		message = fmt.Sprintf("%s (lookup error: %v)", message, statusErr)
	}

	if opts.noColor {
		if timestamp != "" {
			fmt.Printf("[%s] %s\n", timestamp, message)
		} else {
			fmt.Println(message)
		}
		return
	}

	statusStyle := lipgloss.NewStyle().Foreground(t.Green).Bold(true)
	timeStyle := lipgloss.NewStyle().Foreground(t.Overlay)
	if timestamp != "" {
		fmt.Printf("%s %s\n", timeStyle.Render("["+timestamp+"]"), statusStyle.Render(message))
	} else {
		fmt.Println(statusStyle.Render(message))
	}
}
