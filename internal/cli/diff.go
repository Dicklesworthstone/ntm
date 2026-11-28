package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/codeblock"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func newDiffCmd() *cobra.Command {
	var unified bool
	var codeOnly bool

	cmd := &cobra.Command{
		Use:   "diff [session] <pane1> <pane2>",
		Short: "Compare output from two agent panes",
		Long: `Compare outputs from different agents to see differences in approach.

You can specify panes by Index (e.g. 1) or Title (e.g. cc_1).
If session is omitted, it will be inferred from the current tmux session or project directory.

Examples:
  ntm diff myproject cc_1 cod_1
  ntm diff 1 2
  ntm diff 1 2 --unified
  ntm diff 1 2 --code-only`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session, pane1, pane2 string
			if len(args) == 3 {
				session = args[0]
				pane1 = args[1]
				pane2 = args[2]
			} else {
				pane1 = args[0]
				pane2 = args[1]
			}
			return runDiff(session, pane1, pane2, unified, codeOnly)
		},
	}

	cmd.Flags().BoolVarP(&unified, "unified", "u", false, "Show unified diff")
	cmd.Flags().BoolVar(&codeOnly, "code-only", false, "Compare only extracted code blocks")

	return cmd
}

func runDiff(session, pane1ID, pane2ID string, unified, codeOnly bool) error {
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	opts := SessionResolveOptions{}
	if IsJSONOutput() {
		opts.TreatAsJSON = true
	}
	res, err := ResolveSessionWithOptions(session, nil, opts)
	if err != nil {
		return err
	}
	if res.Session == "" {
		return fmt.Errorf("session is required")
	}
	session = res.Session

	// Resolve panes
	p1, err := resolvePane(session, pane1ID)
	if err != nil {
		return err
	}
	p2, err := resolvePane(session, pane2ID)
	if err != nil {
		return err
	}

	// Capture output (default 1000 lines)
	out1, err := tmux.CapturePaneOutput(p1.ID, 1000)
	if err != nil {
		return fmt.Errorf("capturing pane 1: %w", err)
	}
	out2, err := tmux.CapturePaneOutput(p2.ID, 1000)
	if err != nil {
		return fmt.Errorf("capturing pane 2: %w", err)
	}

	content1 := out1
	content2 := out2

	if codeOnly {
		// Parse code blocks and join them
		blocks1 := codeblock.ExtractFromText(out1)
		blocks2 := codeblock.ExtractFromText(out2)

		var b1, b2 strings.Builder
		for _, b := range blocks1 {
			b1.WriteString(fmt.Sprintf("// %s\n%s\n\n", b.Language, b.Content))
		}
		for _, b := range blocks2 {
			b2.WriteString(fmt.Sprintf("// %s\n%s\n\n", b.Language, b.Content))
		}
		content1 = b1.String()
		content2 = b2.String()
	}

	diffRes := output.ComputeDiff(p1.Title, content1, p2.Title, content2)

	if IsJSONOutput() {
		return output.PrintJSON(diffRes)
	}

	fmt.Printf("Comparing %s vs %s:\n", p1.Title, p2.Title)
	fmt.Printf("  Lines: %d vs %d\n", diffRes.LineCount1, diffRes.LineCount2)
	fmt.Printf("  Similarity: %.1f%%\n", diffRes.Similarity*100)

	if unified {
		fmt.Println("\nDiff:")
		fmt.Println(diffRes.UnifiedDiff)
	}

	return nil
}

func resolvePane(session, idOrName string) (*tmux.Pane, error) {
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return nil, err
	}

	target := strings.TrimSpace(idOrName)
	if target == "" {
		return nil, fmt.Errorf("pane selector cannot be empty")
	}

	// Prefer canonical tmux pane selectors (N, W.P, or %N) with multi-window ambiguity checks.
	if _, parseErr := tmux.ParsePaneSelector(target); parseErr == nil {
		selected, selErr := tmux.ResolvePaneSelectors(panes, []string{target}, true)
		if selErr == nil {
			matched := selected[0]
			return &matched, nil
		}
		var paneSelErr *tmux.PaneSelectorError
		if !(errors.As(selErr, &paneSelErr) && paneSelErr.Kind == tmux.PaneSelectorNotFound) {
			return nil, selErr
		}
		return nil, fmt.Errorf("pane '%s' not found in session '%s'", target, session)
	}

	// Try by Title (exact match), failing closed if duplicate titles match.
	var exact []tmux.Pane
	for _, p := range panes {
		if p.Title == target {
			exact = append(exact, p)
		}
	}
	if len(exact) == 1 {
		matched := exact[0]
		return &matched, nil
	}
	if len(exact) > 1 {
		return nil, fmt.Errorf("pane title '%s' matches %d panes in session '%s'; use W.P or %%pane_id", target, len(exact), session)
	}

	// Try by Title (suffix match, e.g. "cc_1" matches "myproject__cc_1"), failing closed if ambiguous.
	var suffix []tmux.Pane
	for _, p := range panes {
		if strings.HasSuffix(p.Title, target) {
			suffix = append(suffix, p)
		}
	}
	if len(suffix) == 1 {
		matched := suffix[0]
		return &matched, nil
	}
	if len(suffix) > 1 {
		return nil, fmt.Errorf("pane suffix '%s' matches %d panes in session '%s'; use W.P or %%pane_id", target, len(suffix), session)
	}

	return nil, fmt.Errorf("pane '%s' not found in session '%s'", target, session)
}
