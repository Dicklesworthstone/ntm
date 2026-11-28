package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// ErrorEntry represents a single error detected in pane output
type ErrorEntry struct {
	Timestamp        time.Time `json:"timestamp"`
	Session          string    `json:"session"`
	Pane             string    `json:"pane"`
	PaneIndex        int       `json:"pane_index"`
	PaneID           string    `json:"pane_id,omitempty"`
	Line             int       `json:"line"`
	Content          string    `json:"content"`
	MatchType        string    `json:"match_type"`
	Context          []string  `json:"context,omitempty"`
	AgentType        string    `json:"agent_type,omitempty"`
	contextBefore    int
	contextBeforeSet bool
}

// ErrorsResult contains all errors found in a session
type ErrorsResult struct {
	Session     string       `json:"session"`
	Errors      []ErrorEntry `json:"errors"`
	TotalErrors int          `json:"total_errors"`
	TotalLines  int          `json:"total_lines_searched"`
	PaneCount   int          `json:"panes_searched"`
	Timestamp   time.Time    `json:"timestamp"`
}

// Text outputs the errors result as human-readable text
func (r *ErrorsResult) Text(w io.Writer) error {
	t := theme.Current()

	if len(r.Errors) == 0 {
		fmt.Fprintf(w, "%s✓%s No errors found in session '%s'\n",
			colorize(t.Success), colorize(t.Text), r.Session)
		return nil
	}

	fmt.Fprintf(w, "\n%s%d error(s)%s found in session '%s'\n\n",
		colorize(t.Error), r.TotalErrors, colorize(t.Text), r.Session)

	lastPaneKey := ""
	for i, e := range r.Errors {
		// Print pane header when pane changes
		paneKey := e.Pane
		if paneKey != lastPaneKey {
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "%s─── %s (%s) ───%s\n",
				colorize(t.Surface1), e.Pane, e.AgentType, colorize(t.Text))
			lastPaneKey = paneKey
		}

		// Print context before (if any)
		contextBefore := len(e.Context) / 2
		if e.contextBeforeSet {
			contextBefore = e.contextBefore
			if contextBefore < 0 {
				contextBefore = 0
			}
			if contextBefore > len(e.Context) {
				contextBefore = len(e.Context)
			}
		}
		for j := 0; j < contextBefore && j < len(e.Context); j++ {
			lineNum := e.Line - contextBefore + j
			if lineNum > 0 {
				fmt.Fprintf(w, "%s%d-%s %s\n",
					colorize(t.Surface1), lineNum, colorize(t.Text), e.Context[j])
			}
		}

		// Print error line with highlighting
		fmt.Fprintf(w, "%s%d:%s %s%s%s [%s]\n",
			colorize(t.Red), e.Line, colorize(t.Text),
			colorize(t.Red), e.Content, colorize(t.Text), e.MatchType)

		// Print context after (if any)
		for j := contextBefore; j < len(e.Context); j++ {
			lineNum := e.Line + j - contextBefore + 1
			fmt.Fprintf(w, "%s%d-%s %s\n",
				colorize(t.Surface1), lineNum, colorize(t.Text), e.Context[j])
		}
	}

	fmt.Fprintf(w, "\n%sSearched %d pane(s), %d line(s)%s\n",
		colorize(t.Surface1), r.PaneCount, r.TotalLines, colorize(t.Text))

	return nil
}

// JSON returns the JSON-serializable data
func (r *ErrorsResult) JSON() interface{} {
	return r
}

var errorsCommandPatterns = robot.ErrorPatternMatchers(true)

// isErrorLine checks if a line matches any canonical error pattern and returns the match type.
func isErrorLine(line string) (bool, string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return false, ""
	}
	for _, p := range errorsCommandPatterns {
		if p.Pattern.MatchString(line) {
			return true, p.MatchType
		}
	}
	return false, ""
}

// ErrorsOptions contains options for the errors operation
type ErrorsOptions struct {
	Panes        []string
	ContextLines int
	MaxLines     int
	Filter       AgentFilter
}

func newErrorsCmd() *cobra.Command {
	var (
		panes        string
		contextLines int
		maxLines     int
		filter       AgentFilter
	)

	cmd := &cobra.Command{
		Use:   "errors [session-name]",
		Short: "Show only error output from agents",
		Long: `Filter and display only error-related output from agent panes.

Searches pane output for error patterns including:
- Exception tracebacks (Python, JavaScript, Go, Rust)
- Error/FATAL/CRITICAL messages
- Build and test failures
- Non-zero exit codes
- Rate limit and context errors

Examples:
  ntm errors myproject                   # Show all errors
  ntm errors myproject --cc              # Only Claude pane errors
  ntm errors myproject --panes 1,2,3     # Specific panes only
  ntm errors myproject -C 5              # 5 lines context`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session string
			if len(args) > 0 {
				session = args[0]
			}

			// Parse pane selectors (N, W.P, or %N)
			paneSelectors, err := robot.ParsePaneSelectorsArg(panes)
			if err != nil {
				return fmt.Errorf("invalid --panes value %q: %w", panes, err)
			}

			opts := ErrorsOptions{
				Panes:        paneSelectors,
				ContextLines: contextLines,
				MaxLines:     maxLines,
				Filter:       filter,
			}

			return runErrors(session, opts)
		},
	}

	cmd.Flags().StringVar(&panes, "panes", "", "Comma-separated pane selectors to filter (N, W.P, or %N)")
	cmd.Flags().IntVarP(&contextLines, "context", "C", 2, "Lines of context before and after each error")
	cmd.Flags().IntVarP(&maxLines, "max-lines", "n", 1000, "Search last N lines per pane")
	bindAgentFilterFlags(cmd, &filter, "Show %s pane errors only")

	return cmd
}

func runErrors(session string, opts ErrorsOptions) error {
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	// Resolve session
	res, err := ResolveSession(session, os.Stdout)
	if err != nil {
		return err
	}
	if res.Session == "" {
		return nil
	}
	res.ExplainIfInferred(os.Stderr)
	session = res.Session

	if !tmux.SessionExists(session) {
		return fmt.Errorf("session '%s' not found", session)
	}

	// Get panes
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return fmt.Errorf("failed to get panes: %w", err)
	}

	// Resolve explicit pane selectors fail-closed before iterating panes.
	if len(opts.Panes) > 0 {
		selected, err := tmux.ResolvePaneSelectors(panes, opts.Panes, false)
		if err != nil {
			return err
		}
		panes = selected
	}

	// Collect errors from all matching panes
	var allErrors []ErrorEntry
	totalLines := 0
	panesSearched := 0

	for _, pane := range panes {
		// A tagged service pane is not an agent; its scrollback is service
		// logging, not agent failure (ntm#305).
		if pane.IsServicePane() {
			continue
		}

		// Apply agent filter
		if opts.Filter.IsEmpty() {
			// By default, skip user pane
			if pane.Type == tmux.AgentUser {
				continue
			}
		} else if !opts.Filter.Matches(pane.Type) {
			continue
		}

		// Capture pane output
		paneOutput, err := tmux.CapturePaneOutput(pane.ID, opts.MaxLines)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to capture pane %s: %v\n", pane.Title, err)
			continue
		}

		lines := strings.Split(paneOutput, "\n")
		totalLines += len(lines)
		panesSearched++

		// Search for errors
		for i, line := range lines {
			isError, matchType := isErrorLine(line)
			if !isError {
				continue
			}

			// Build context
			var context []string
			beforeCount := opts.ContextLines
			if beforeCount < 0 {
				beforeCount = 0
			}
			afterCount := beforeCount

			// Get lines before (clamp start to 0 so lines near the top of the
			// capture still include their preceding context lines).
			start := i - beforeCount
			if start < 0 {
				start = 0
			}
			for j := start; j < i; j++ {
				context = append(context, lines[j])
			}
			actualBefore := len(context)
			// Get lines after
			for j := i + 1; j <= i+afterCount && j < len(lines); j++ {
				context = append(context, lines[j])
			}

			allErrors = append(allErrors, ErrorEntry{
				Timestamp:        time.Now(),
				Session:          session,
				Pane:             pane.Title,
				PaneIndex:        pane.Index,
				PaneID:           pane.ID,
				Line:             i + 1, // 1-indexed
				Content:          line,
				MatchType:        matchType,
				Context:          context,
				AgentType:        detectAgentTypeFromPane(pane),
				contextBefore:    actualBefore,
				contextBeforeSet: true,
			})
		}
	}

	// Build result
	result := &ErrorsResult{
		Session:     session,
		Errors:      allErrors,
		TotalErrors: len(allErrors),
		TotalLines:  totalLines,
		PaneCount:   panesSearched,
		Timestamp:   time.Now(),
	}

	// Output result
	formatter := output.New(output.WithJSON(jsonOutput))
	return formatter.Output(result)
}
