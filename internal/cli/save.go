package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

func newSaveCmd() *cobra.Command {
	var (
		outputDir string
		lines     int
		allFlag   bool
		filter    AgentFilter
	)

	cmd := &cobra.Command{
		Use:     "save [session-name]",
		Aliases: []string{"dump", "export"},
		Short:   "Save pane outputs to files",
		Long: `Save the output from session panes to individual files.

Creates timestamped files for each pane in the output directory.
Files are named: {session}_{pane-title}_{timestamp}.txt

Examples:
  ntm save myproject                    # Save all panes to ./outputs/
  ntm save myproject -o ~/logs          # Custom output directory
  ntm save myproject --cc               # Save Claude panes only
  ntm save myproject -l 5000            # Save last 5000 lines`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session string
			if len(args) > 0 {
				session = args[0]
			}

			runFilter := filter
			runFilter.All = allFlag

			// Default to all if no filter specified
			if runFilter.IsEmpty() {
				runFilter.All = true
			}

			return runSave(cmd.OutOrStdout(), session, outputDir, lines, runFilter)
		},
	}

	cmd.Flags().StringVarP(&outputDir, "output", "o", "./outputs", "Output directory")
	cmd.Flags().IntVarP(&lines, "lines", "l", 2000, "Number of lines to capture")
	cmd.Flags().BoolVar(&allFlag, "all", false, "Save from all panes")
	bindAgentFilterFlags(cmd, &filter, "Save from %s panes")
	cmd.ValidArgsFunction = completeSessionArgs

	return cmd
}

func runSave(w io.Writer, session, outputDir string, lines int, filter AgentFilter) error {
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	t := theme.Current()

	res, err := ResolveSessionWithOptions(session, w, SessionResolveOptions{TreatAsJSON: IsJSONOutput()})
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

	panes, err := tmux.GetPanes(session)
	if err != nil {
		return err
	}

	// Filter panes
	var targetPanes []tmux.Pane
	for _, p := range panes {
		if filter.Matches(p.Type) {
			targetPanes = append(targetPanes, p)
		}
	}

	if len(targetPanes) == 0 {
		return fmt.Errorf("no matching panes found")
	}

	timestamp := time.Now().Format("20060102_150405")

	type capturedOutput struct {
		path      string
		content   string
		redaction *RedactionSummary
	}

	redactCfg := redaction.DefaultConfig()
	if cfg != nil {
		redactCfg = cfg.Redaction.ToRedactionLibConfig()
	}

	captured := make([]capturedOutput, 0, len(targetPanes))
	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	titleCounts := make(map[string]int, len(targetPanes))
	for _, p := range targetPanes {
		title := SanitizeFilename(p.Title)
		if title == "" {
			title = fmt.Sprintf("pane_%d", p.Index)
		}
		titleCounts[title]++
	}
	usedPaths := make(map[string]int, len(targetPanes))

	for _, p := range targetPanes {
		output, err := tmux.CapturePaneOutput(p.ID, lines)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to capture pane %d: %v\n", p.Index, err)
			continue
		}

		// Sanitize title for filename and disambiguate colliding/multi-window panes.
		title := SanitizeFilename(p.Title)
		if title == "" {
			title = fmt.Sprintf("pane_%d", p.Index)
		}
		filePart := title
		if multiWindow || titleCounts[title] > 1 {
			filePart = fmt.Sprintf("w%d_p%d_%s", p.WindowIndex, p.Index, title)
		}

		filename := fmt.Sprintf("%s_%s_%s.txt", session, filePart, timestamp)
		if usedPaths[filename] > 0 {
			idPart := SanitizeFilename(strings.TrimPrefix(p.ID, "%"))
			if idPart != "" {
				candidate := fmt.Sprintf("%s_%s_id%s_%s.txt", session, filePart, idPart, timestamp)
				if usedPaths[candidate] == 0 {
					filename = candidate
				}
			}
			for suffix := 2; usedPaths[filename] > 0; suffix++ {
				filename = fmt.Sprintf("%s_%s_dup%d_%s.txt", session, filePart, suffix, timestamp)
			}
		}
		usedPaths[filename]++
		outputPath := filepath.Join(outputDir, filename)

		// Add header to file
		header := "═══════════════════════════════════════════════════════════════\n"
		header += fmt.Sprintf("Session: %s\n", session)
		header += fmt.Sprintf("Pane: %s (index %d)\n", p.Title, p.Index)
		header += fmt.Sprintf("Command: %s\n", p.Command)
		header += fmt.Sprintf("Captured: %s\n", time.Now().Format(time.RFC3339))
		header += fmt.Sprintf("Lines: %d\n", lines)
		header += "═══════════════════════════════════════════════════════════════\n\n"

		content := header + output
		content, redactionSummary, err := applyOutputRedaction(content, redactCfg)
		if err != nil {
			return err
		}

		captured = append(captured, capturedOutput{path: outputPath, content: content, redaction: redactionSummary})
	}

	if len(captured) == 0 {
		return fmt.Errorf("no content captured")
	}

	// Ensure output directory exists (side effects after redaction preflight).
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	savedFiles := 0
	totalFindings := 0
	totalCategories := map[string]int{}

	for _, c := range captured {
		if c.redaction != nil {
			totalFindings += c.redaction.Findings
			for cat, count := range c.redaction.Categories {
				totalCategories[cat] += count
			}
		}

		if err := util.AtomicWriteFile(c.path, []byte(c.content), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to write %s: %v\n", c.path, err)
			continue
		}

		savedFiles++
		fmt.Printf("  %s✓%s %s\n", colorize(t.Success), colorize(t.Text), c.path)
	}

	if savedFiles == 0 {
		return fmt.Errorf("no files saved")
	}

	if totalFindings > 0 {
		cats := formatRedactionCategoryCounts(totalCategories)
		switch redactCfg.Mode {
		case redaction.ModeWarn:
			fmt.Fprintf(os.Stderr, "Warning: detected %d potential secret(s) across saved outputs (%s); files are NOT modified (mode=warn)\n", totalFindings, cats)
		case redaction.ModeRedact:
			fmt.Fprintf(os.Stderr, "Redacted %d potential secret(s) across saved outputs (%s)\n", totalFindings, cats)
		}
	}

	fmt.Printf("\n%s✓%s Saved %d file(s) to %s\n",
		colorize(t.Success), colorize(t.Text), savedFiles, outputDir)

	return nil
}
