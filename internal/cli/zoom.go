package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// SessionZoomInput is the kernel input for sessions.zoom.
type SessionZoomInput struct {
	Session string `json:"session"`
	Pane    *int   `json:"pane,omitempty"`
	Target  string `json:"target,omitempty"`
}

func registerZoomKernel() {
	kernel.MustRegister(kernel.Command{
		Name:        "sessions.zoom",
		Description: "Zoom a specific pane in a session",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "SessionZoomInput",
			Ref:  "cli.SessionZoomInput",
		},
		Output: &kernel.SchemaRef{
			Name: "SuccessResponse",
			Ref:  "output.SuccessResponse",
		},
		REST: &kernel.RESTBinding{
			Method: "POST",
			Path:   "/api/v1/sessions/{id}/zoom",
		},
		Examples: []kernel.Example{
			{
				Name:        "zoom",
				Description: "Zoom pane 0 in a session",
				Command:     "ntm zoom myproject 0",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  false,
	})
	kernel.MustRegisterHandler("sessions.zoom", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[SessionZoomInput]("sessions.zoom", input)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.Session) == "" {
			return nil, fmt.Errorf("session is required")
		}
		if opts.Pane == nil && strings.TrimSpace(opts.Target) == "" {
			return nil, fmt.Errorf("pane is required")
		}
		return buildZoomResponse(ctx, opts.Session, opts.Pane, opts.Target)
	})
}

func newZoomCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "zoom [session-name] [pane-index]",
		Aliases: []string{"z"},
		Short:   "Zoom a specific pane in a session",
		Long: `Zoom a specific pane in a tmux session and attach/switch to it.

If no session is specified:
- If inside tmux, operates on the current session
- Otherwise, shows a session selector

If no pane index is specified, shows a pane selector.

Examples:
  ntm zoom myproject 0      # Zoom pane 0
  ntm zoom myproject cc     # Zoom first Claude pane
  ntm zoom myproject        # Select pane to zoom
  ntm zoom                  # Select session and pane`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session string
			paneIdx := -1
			paneSelector := ""

			if len(args) >= 1 {
				session = args[0]
			}
			if len(args) >= 2 {
				idx, err := strconv.Atoi(args[1])
				if err != nil || idx < 0 {
					paneSelector = args[1]
				} else {
					paneIdx = idx
				}
			}

			return runZoom(cmd.OutOrStdout(), session, paneIdx, paneSelector)
		},
	}

	cmd.ValidArgsFunction = completeSessionThenPane

	return cmd
}

func runZoom(w io.Writer, session string, paneIdx int, paneSelector string) error {
	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	interactive := IsInteractive(w)
	t := theme.Current()

	// Determine target session
	res, err := ResolveSession(session, w)
	if err != nil {
		return err
	}
	if res.Session == "" {
		return nil
	}
	res.ExplainIfInferred(os.Stderr)
	session = res.Session

	if !tmux.SessionExists(session) {
		if IsJSONOutput() {
			cause := fmt.Errorf("session '%s' not found", session)
			return emitJSONFailureEnvelopeWithCause(output.NewError(cause.Error()), cause)
		}
		return fmt.Errorf("session '%s' not found", session)
	}

	target := strings.TrimSpace(paneSelector)
	if IsJSONOutput() && paneIdx < 0 && target == "" {
		cause := errors.New("pane index is required for JSON output")
		return emitJSONFailureEnvelopeWithCause(output.NewError(cause.Error()), cause)
	}

	// If no pane specified, let user select
	if paneIdx < 0 && target == "" {
		if !interactive {
			return fmt.Errorf("non-interactive environment: pane index is required for zoom")
		}
		panes, err := tmux.GetPanes(session)
		if err != nil {
			return err
		}
		if len(panes) == 0 {
			return fmt.Errorf("no panes found in session '%s'", session)
		}

		// Show pane selector
		selected, ok, err := runPaneSelector(session, panes)
		if err != nil {
			return err
		}
		if !ok {
			return nil // User cancelled
		}
		if strings.HasPrefix(selected.ID, "%") {
			target = selected.ID
		} else {
			paneIdx = selected.Index
		}
	}

	input := SessionZoomInput{
		Session: session,
		Target:  target,
	}
	if target == "" {
		input.Pane = &paneIdx
	}
	result, err := kernel.Run(context.Background(), "sessions.zoom", input)
	if err != nil {
		if IsJSONOutput() {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return err
	}

	if IsJSONOutput() {
		resp, err := coerceSuccessResponse(result, "sessions.zoom")
		if err != nil {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return output.PrintJSON(resp)
	}

	displayTarget := target
	if displayTarget == "" {
		displayTarget = strconv.Itoa(paneIdx)
	}
	fmt.Printf("%s✓%s Zoomed pane %s in '%s'\n",
		colorize(t.Success), colorize(t.Text), displayTarget, session)

	// Attach or switch to session
	return tmux.AttachOrSwitch(session)
}

func buildZoomResponse(ctx context.Context, session string, paneIdx *int, target string) (output.SuccessResponse, error) {
	if err := tmux.EnsureInstalled(); err != nil {
		return output.SuccessResponse{}, err
	}
	resolvedSession, err := normalizeExplicitLiveSessionName(ctx, session, true)
	if err != nil {
		return output.SuccessResponse{}, err
	}
	session = resolvedSession
	if !tmux.SessionExists(session) {
		return output.SuccessResponse{}, fmt.Errorf("session '%s' not found", session)
	}
	panes, err := tmux.GetPanes(session)
	if err != nil {
		return output.SuccessResponse{}, err
	}
	selected, label, err := resolveZoomTargetPane(session, panes, paneIdx, target)
	if err != nil {
		return output.SuccessResponse{}, err
	}
	if strings.HasPrefix(selected.ID, "%") {
		if err := tmux.ZoomPaneByID(selected.ID); err != nil {
			return output.SuccessResponse{}, fmt.Errorf("failed to zoom pane: %w", err)
		}
	} else if err := tmux.ZoomPane(session, selected.Index); err != nil {
		return output.SuccessResponse{}, fmt.Errorf("failed to zoom pane: %w", err)
	}
	return output.NewSuccess(fmt.Sprintf("zoomed pane %s in '%s'", label, session)), nil
}

func looksLikeMalformedPaneSelector(target string) bool {
	if target == "" {
		return false
	}
	first := target[0]
	if first == '%' || first == '-' || first == '+' || (first >= '0' && first <= '9') {
		return true
	}
	return strings.Contains(target, ".")
}

func resolveZoomTargetPane(session string, panes []tmux.Pane, paneIdx *int, target string) (tmux.Pane, string, error) {
	target = strings.TrimSpace(target)
	if target != "" {
		if selector, err := tmux.ParsePaneSelector(target); err == nil {
			var matches []tmux.Pane
			for _, p := range panes {
				switch selector.Kind {
				case tmux.PaneSelectorID:
					if p.ID == selector.PaneID {
						matches = append(matches, p)
					}
				case tmux.PaneSelectorWindowPane:
					if p.WindowIndex == selector.WindowIndex && p.Index == selector.PaneIndex {
						matches = append(matches, p)
					}
				case tmux.PaneSelectorPaneIndex:
					if p.Index == selector.Index {
						matches = append(matches, p)
					}
				}
			}
			if len(matches) == 1 {
				return matches[0], target, nil
			}
			if len(matches) > 1 {
				ids := make([]string, len(matches))
				for i, p := range matches {
					ids[i] = p.ID
				}
				return tmux.Pane{}, "", &tmux.PaneSelectorError{
					Kind: tmux.PaneSelectorAmbiguous, Selector: target, Matches: len(matches), Available: ids,
				}
			}
			return tmux.Pane{}, "", fmt.Errorf("pane %s not found in session '%s'", target, session)
		} else if looksLikeMalformedPaneSelector(target) {
			return tmux.Pane{}, "", err
		}
		normalized := normalizeAgentType(target)
		candidates := make([]tmux.Pane, 0, len(panes))
		for _, p := range panes {
			if normalizeAgentType(string(p.Type)) == normalized {
				candidates = append(candidates, p)
			}
		}
		if len(candidates) == 0 {
			return tmux.Pane{}, "", fmt.Errorf("no panes match selector %q", target)
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].WindowIndex != candidates[j].WindowIndex {
				return candidates[i].WindowIndex < candidates[j].WindowIndex
			}
			if candidates[i].Index != candidates[j].Index {
				return candidates[i].Index < candidates[j].Index
			}
			return candidates[i].ID < candidates[j].ID
		})
		return candidates[0], tmux.PaneTargetKey(candidates[0], tmux.PanesSpanMultipleWindows(panes)), nil
	}

	if paneIdx == nil {
		return tmux.Pane{}, "", fmt.Errorf("pane is required")
	}
	if *paneIdx < 0 {
		return tmux.Pane{}, "", &tmux.PaneSelectorError{
			Kind: tmux.PaneSelectorInvalid, Selector: strconv.Itoa(*paneIdx),
		}
	}
	var matches []tmux.Pane
	for _, p := range panes {
		if p.Index == *paneIdx {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		return matches[0], strconv.Itoa(*paneIdx), nil
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i, p := range matches {
			ids[i] = p.ID
		}
		return tmux.Pane{}, "", &tmux.PaneSelectorError{
			Kind: tmux.PaneSelectorAmbiguous, Selector: strconv.Itoa(*paneIdx), Matches: len(matches), Available: ids,
		}
	}
	return tmux.Pane{}, "", fmt.Errorf("pane %d not found in session '%s'", *paneIdx, session)
}

// runPaneSelector shows a simple pane selector and returns the selected pane
func zoomPanePresentation(pane tmux.Pane, th theme.Theme, ic icons.IconSet) (string, string) {
	colorKey, icon := sessionPanePresentation(pane, th, ic)
	return fmt.Sprintf("\033[38;2;%s", colorToRGB(colorKey)), icon
}

func runPaneSelector(session string, panes []tmux.Pane) (tmux.Pane, bool, error) {
	t := theme.Current()

	if len(panes) == 0 {
		return tmux.Pane{}, false, fmt.Errorf("no panes available")
	}

	// Simple numbered-list selector (no TUI dependency needed here).
	fmt.Printf("\n%sSelect pane to zoom:%s\n\n", "\033[1m", "\033[0m")

	ic := icons.Current()
	for i, p := range panes {
		typeColor, typeIcon := zoomPanePresentation(p, t, ic)

		num := i + 1
		if num <= 9 {
			fmt.Printf("  %s%d%s %s%s %s%s (%s)\n",
				"\033[38;5;245m", num, "\033[0m",
				typeColor, typeIcon, "\033[0m",
				p.Title, p.Command)
		}
	}

	fmt.Print("\nEnter number (or q to cancel): ")
	var input string
	fmt.Scanln(&input)

	if input == "q" || input == "" {
		return tmux.Pane{}, false, nil
	}

	idx, err := strconv.Atoi(input)
	if err != nil || idx < 1 || idx > len(panes) {
		return tmux.Pane{}, false, fmt.Errorf("invalid selection")
	}

	return panes[idx-1], true, nil
}
