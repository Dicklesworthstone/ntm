package robot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/codeblock"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

const (
	extractSchemaID      = "ntm:robot:extract:v1"
	extractSchemaVersion = "1.0.0"

	ExtractSchemaID      = extractSchemaID
	ExtractSchemaVersion = extractSchemaVersion
)

// ExtractOptions configures GetExtract for fenced code-block parsing from pane scrollback.
type ExtractOptions struct {
	Session     string
	Pane        string
	Language    string
	LastPane    bool
	Lines       int
	SelectBlock int
}

// ExtractOutput is the canonical robot envelope for --robot-extract and GET /api/v1/sessions/{id}/extract.
type ExtractOutput struct {
	RobotResponse
	SchemaID      string                `json:"schema_id"`
	SchemaVersion string                `json:"schema_version"`
	Session       string                `json:"session"`
	Source        string                `json:"source"`
	Language      string                `json:"language,omitempty"`
	Blocks        []codeblock.CodeBlock `json:"blocks"`
	TotalFound    int                   `json:"total_found"`
	PanesScanned  int                   `json:"panes_scanned"`
}

// GetExtract parses fenced Markdown code blocks and file-path hints from session pane scrollback.
func GetExtract(opts ExtractOptions) (*ExtractOutput, error) {
	return GetExtractContext(context.Background(), opts)
}

// GetExtractContext parses fenced code blocks respecting ctx cancellation and bounded scrollback limits.
func GetExtractContext(ctx context.Context, opts ExtractOptions) (*ExtractOutput, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionName := strings.TrimSpace(opts.Session)
	paneSpec := strings.TrimSpace(opts.Pane)
	lang := strings.TrimSpace(opts.Language)

	source := sessionName
	if paneSpec != "" && sessionName != "" {
		source = fmt.Sprintf("%s:%s", sessionName, paneSpec)
	}

	out := &ExtractOutput{
		RobotResponse: NewRobotResponse(true),
		SchemaID:      extractSchemaID,
		SchemaVersion: extractSchemaVersion,
		Session:       sessionName,
		Source:        source,
		Language:      lang,
		Blocks:        []codeblock.CodeBlock{},
	}

	if sessionName == "" {
		out.RobotResponse = NewErrorResponse(
			fmt.Errorf("session name is required"),
			ErrCodeInvalidFlag,
			"Provide session name: ntm --robot-extract=myproject",
		)
		return out, nil
	}
	if err := tmux.ValidateSessionName(sessionName); err != nil {
		out.RobotResponse = NewErrorResponse(
			fmt.Errorf("invalid session name: %w", err),
			ErrCodeInvalidFlag,
			"Pass a valid tmux session name",
		)
		return out, nil
	}
	exists, err := tmux.SessionExistsContext(ctx, sessionName)
	if err != nil {
		if ctx.Err() != nil {
			out.RobotResponse = NewErrorResponse(ctx.Err(), ErrCodeTimeout, "Request cancelled or timed out while checking session")
			return out, nil
		}
		out.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Verify tmux server availability")
		return out, nil
	}
	if !exists {
		out.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' does not exist", sessionName),
			ErrCodeSessionNotFound,
			"Use ntm --robot-status to inspect active sessions",
		)
		return out, nil
	}

	panes, err := tmux.GetPanesContext(ctx, sessionName)
	if err != nil {
		if ctx.Err() != nil {
			out.RobotResponse = NewErrorResponse(ctx.Err(), ErrCodeTimeout, "Request cancelled or timed out while listing panes")
			return out, nil
		}
		out.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to get panes: %w", err),
			ErrCodeInternalError,
			"Verify tmux session health",
		)
		return out, nil
	}

	var targetPanes []tmux.Pane
	switch {
	case opts.LastPane:
		for _, p := range panes {
			if p.Active {
				targetPanes = []tmux.Pane{p}
				break
			}
		}
		if len(targetPanes) == 0 && len(panes) > 0 {
			targetPanes = []tmux.Pane{panes[len(panes)-1]}
		}
	case paneSpec != "":
		if _, parseErr := tmux.ParsePaneSelector(paneSpec); parseErr == nil {
			selected, selErr := tmux.ResolvePaneSelectors(panes, []string{paneSpec}, true)
			if selErr != nil {
				var paneSelErr *tmux.PaneSelectorError
				if errors.As(selErr, &paneSelErr) && paneSelErr.Kind == tmux.PaneSelectorNotFound {
					out.RobotResponse = NewErrorResponse(
						fmt.Errorf("pane '%s' not found in session '%s'", paneSpec, sessionName),
						ErrCodePaneNotFound,
						"Pass a valid pane selector (N, W.P, %pane_id) or pane title substring",
					)
				} else {
					out.RobotResponse = NewErrorResponse(
						selErr,
						ErrCodeInvalidFlag,
						"Use window.pane (e.g. 1.0) or %pane_id to disambiguate panes across multiple windows",
					)
				}
				return out, nil
			}
			targetPanes = selected
		} else {
			var exactMatches []tmux.Pane
			var substrMatches []tmux.Pane
			for _, p := range panes {
				if p.Title == paneSpec {
					exactMatches = append(exactMatches, p)
				} else if strings.Contains(p.Title, paneSpec) {
					substrMatches = append(substrMatches, p)
				}
			}
			switch {
			case len(exactMatches) == 1:
				targetPanes = exactMatches
			case len(exactMatches) > 1:
				out.RobotResponse = NewErrorResponse(
					fmt.Errorf("pane title '%s' matches %d panes in session '%s'", paneSpec, len(exactMatches), sessionName),
					ErrCodeInvalidFlag,
					"Use window.pane (e.g. 1.0) or %pane_id to disambiguate duplicate pane titles",
				)
				return out, nil
			case len(substrMatches) == 1:
				targetPanes = substrMatches
			case len(substrMatches) > 1:
				out.RobotResponse = NewErrorResponse(
					fmt.Errorf("pane filter '%s' matches %d panes in session '%s'", paneSpec, len(substrMatches), sessionName),
					ErrCodeInvalidFlag,
					"Use an exact pane title, window.pane (e.g. 1.0), or %pane_id",
				)
				return out, nil
			default:
				out.RobotResponse = NewErrorResponse(
					fmt.Errorf("pane '%s' not found in session '%s'", paneSpec, sessionName),
					ErrCodePaneNotFound,
					"Pass a valid pane selector (N, W.P, %pane_id) or pane title substring",
				)
				return out, nil
			}
		}
	default:
		targetPanes = panes
	}

	lines := opts.Lines
	if lines <= 0 {
		lines = 500
	} else if lines > MaxScrollbackLines {
		lines = MaxScrollbackLines
	}

	parser := codeblock.NewParser()
	if lang != "" {
		parser = parser.WithLanguageFilter([]string{lang})
	}

	multiWindow := tmux.PanesSpanMultipleWindows(panes)
	for _, pane := range targetPanes {
		if err := ctx.Err(); err != nil {
			out.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Request cancelled or timed out while extracting code blocks")
			return out, nil
		}
		captured, err := tmux.CapturePaneOutputContext(ctx, pane.ID, lines)
		if err != nil {
			if ctx.Err() != nil {
				out.RobotResponse = NewErrorResponse(ctx.Err(), ErrCodeTimeout, "Request cancelled or timed out while capturing pane output")
				return out, nil
			}
			continue
		}
		out.PanesScanned++
		blocks := parser.Parse(captured)
		sourcePane := fmt.Sprintf("%s:.%d", sessionName, pane.Index)
		if multiWindow {
			sourcePane = fmt.Sprintf("%s:%s", sessionName, tmux.PaneTargetKey(pane, true))
		}
		for i := range blocks {
			blocks[i].SourcePane = sourcePane
		}
		out.Blocks = append(out.Blocks, blocks...)
	}

	if opts.SelectBlock > 0 {
		if opts.SelectBlock > len(out.Blocks) {
			out.RobotResponse = NewErrorResponse(
				fmt.Errorf("block %d does not exist (found %d blocks)", opts.SelectBlock, len(out.Blocks)),
				"INVALID_SELECTION",
				"Adjust --extract-select or omit it to inspect all extracted blocks",
			)
			out.TotalFound = len(out.Blocks)
			return out, nil
		}
		out.Blocks = []codeblock.CodeBlock{out.Blocks[opts.SelectBlock-1]}
	}

	out.TotalFound = len(out.Blocks)
	return out, nil
}

// PrintExtract writes the terminal JSON/TOON response for --robot-extract.
func PrintExtract(opts ExtractOptions) error {
	out, err := GetExtract(opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(out, out.RobotResponse, "robot extract failed")
}

func extractCapabilityCommand() RobotCommandInfo {
	return RobotCommandInfo{
		Name:        "extract",
		Flag:        "--robot-extract",
		Category:    "state",
		Summary:     "Extract fenced code blocks from pane output.",
		Description: "Parse fenced Markdown code blocks, language tags, and inferred target file paths from captured session pane scrollback.",
		Parameters: []RobotParameter{
			{Name: "session", Flag: "--robot-extract", Type: "string", Required: true, Description: "Target tmux session name"},
			{Name: "extract-pane", Flag: "--extract-pane", Type: "string", Required: false, Description: "Filter to a specific pane index, %pane_id, or title substring"},
			{Name: "extract-lang", Flag: "--extract-lang", Type: "string", Required: false, Description: "Filter extracted blocks by language (e.g. go, python, typescript, bash)"},
			{Name: "extract-last", Flag: "--extract-last", Type: "bool", Required: false, Default: "false", Description: "Extract only from the currently active pane"},
			{Name: "extract-select", Flag: "--extract-select", Type: "int", Required: false, Default: "0", Description: "Select a single extracted block by 1-based index"},
			{Name: "lines", Flag: "--lines", Type: "int", Required: false, Default: "500", Description: "Number of scrollback lines captured per pane"},
		},
		Examples: []string{
			"ntm --robot-extract=myproject",
			"ntm --robot-extract=myproject --extract-lang=go --lines=1000",
			"ntm --robot-extract=myproject --extract-pane=cc_1 --extract-select=1",
		},
	}
}
