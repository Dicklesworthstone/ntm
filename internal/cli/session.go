package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/cli/suggestions"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/kernel"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	sessionPkg "github.com/Dicklesworthstone/ntm/internal/session"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tokens"
	"github.com/Dicklesworthstone/ntm/internal/tui/icons"
	"github.com/Dicklesworthstone/ntm/internal/tui/layout"
	"github.com/Dicklesworthstone/ntm/internal/tui/theme"
)

// statusOptions holds configuration for the status command
type statusOptions struct {
	tags            []string
	showAssignments bool
	filterStatus    string
	filterAgent     string
	filterPane      int
	showSummary     bool
	watchMode       bool
	interval        time.Duration
}

// SessionListInput is the kernel input for sessions.list.
type SessionListInput struct {
	Tags    []string `json:"tags,omitempty"`
	Project string   `json:"project,omitempty"` // Filter by base project name (bd-3cu02.14)
	Limit   int      `json:"limit,omitempty"`   // Page size (0 = all)
	Offset  int      `json:"offset,omitempty"`  // Page start (D1 pagination)
}

// SessionStatusInput is the kernel input for sessions.status.
type SessionStatusInput struct {
	Session         string   `json:"session"`
	Tags            []string `json:"tags,omitempty"`
	ShowAssignments bool     `json:"show_assignments,omitempty"`
	FilterStatus    string   `json:"status,omitempty"`
	FilterAgent     string   `json:"agent,omitempty"`
	FilterPane      *int     `json:"pane,omitempty"`
	ShowSummary     bool     `json:"summary,omitempty"`
}

// SessionAttachInput is the kernel input for sessions.attach.
type SessionAttachInput struct {
	Session string `json:"session"`
}

// Context usage sources, named as --robot-context reports them.
const (
	contextSourceStatusBar  = "status_bar"
	contextSourceTranscript = "transcript"
	contextSourceEstimate   = "scrollback_estimate"
)

type paneContextUsage struct {
	Tokens  int
	Limit   int
	Percent float64
	Model   string
	Source  string
}

type contextRow struct {
	Label   string
	Percent float64
	Tokens  int
	Limit   int
	Model   string
	Source  string
}

func sessionPanePresentation(pane tmux.Pane, th theme.Theme, ic icons.IconSet) (string, string) {
	switch agentpkg.AgentType(pane.Type).Canonical() {
	case agentpkg.AgentTypeClaudeCode:
		return string(th.Claude), ic.AgentIcon(string(agentpkg.AgentTypeClaudeCode))
	case agentpkg.AgentTypeCodex:
		return string(th.Codex), ic.AgentIcon(string(agentpkg.AgentTypeCodex))
	case agentpkg.AgentTypeGemini:
		return string(th.Gemini), ic.AgentIcon(string(agentpkg.AgentTypeGemini))
	case agentpkg.AgentTypeAntigravity:
		// agy (Antigravity) gets the lavender accent (matching the semantic
		// theme palette); AgentIcon maps antigravity → the Gemini glyph.
		return string(th.Lavender), ic.AgentIcon(string(agentpkg.AgentTypeAntigravity))
	case agentpkg.AgentTypeGrok:
		return string(th.Pink), ic.AgentIcon(string(agentpkg.AgentTypeGrok))
	case agentpkg.AgentTypeOmp, agentpkg.AgentTypePi:
		// omp (Oh My Pi) and pi (Pi Agent) share the sky accent, matching the semantic palette.
		return string(th.Sky), ic.AgentIcon(string(agentpkg.AgentType(pane.Type).Canonical()))
	case agentpkg.AgentTypeOpencode:
		return string(th.Opencode), ic.AgentIcon(string(agentpkg.AgentTypeOpencode))
	case agentpkg.AgentTypeCursor:
		return string(th.Cursor), ic.AgentIcon(string(agentpkg.AgentTypeCursor))
	case agentpkg.AgentTypeWindsurf:
		return string(th.Windsurf), ic.AgentIcon(string(agentpkg.AgentTypeWindsurf))
	case agentpkg.AgentTypeAider:
		return string(th.Aider), ic.AgentIcon(string(agentpkg.AgentTypeAider))
	case agentpkg.AgentTypeOllama:
		return string(th.Ollama), ic.AgentIcon(string(agentpkg.AgentTypeOllama))
	case agentpkg.AgentTypeUser:
		return string(th.User), ic.AgentIcon(string(agentpkg.AgentTypeUser))
	default:
		return string(th.Overlay), ic.AgentIcon(string(agentpkg.AgentTypeUnknown))
	}
}

func registerSessionListKernel() {
	kernel.MustRegister(kernel.Command{
		Name:        "sessions.list",
		Description: "List tmux sessions",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "SessionListInput",
			Ref:  "cli.SessionListInput",
		},
		Output: &kernel.SchemaRef{
			Name: "SessionListResponse",
			Ref:  "output.ListResponse",
		},
		REST: &kernel.RESTBinding{
			Method: "GET",
			Path:   "/api/v1/sessions",
		},
		Examples: []kernel.Example{
			{
				Name:        "list",
				Description: "List all sessions",
				Command:     "ntm list",
			},
			{
				Name:        "list-with-tag",
				Description: "List sessions filtered by tag",
				Command:     "ntm list --tag=frontend",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  true,
	})
	kernel.MustRegisterHandler("sessions.list", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[SessionListInput]("sessions.list", input)
		if err != nil {
			return nil, err
		}
		resp, err := buildSessionListResponse(opts.Tags, opts.Project)
		if err != nil {
			return resp, err
		}
		paginateSessionList(&resp, opts.Limit, opts.Offset)
		return resp, nil
	})

	kernel.MustRegister(kernel.Command{
		Name:        "sessions.status",
		Description: "Detailed status for a session",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "SessionStatusInput",
			Ref:  "cli.SessionStatusInput",
		},
		Output: &kernel.SchemaRef{
			Name: "StatusResponse",
			Ref:  "output.StatusResponse",
		},
		REST: &kernel.RESTBinding{
			Method: "GET",
			Path:   "/api/v1/sessions/{id}/status",
		},
		Examples: []kernel.Example{
			{
				Name:        "status",
				Description: "Show session status",
				Command:     "ntm status myproject",
			},
			{
				Name:        "status-assignments",
				Description: "Show session status with assignments",
				Command:     "ntm status myproject --assignments",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  true,
	})
	kernel.MustRegisterHandler("sessions.status", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[SessionStatusInput]("sessions.status", input)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.Session) == "" {
			return nil, fmt.Errorf("session is required")
		}
		filterPane := -1
		if opts.FilterPane != nil {
			filterPane = *opts.FilterPane
		}
		statusOpts := statusOptions{
			tags:            opts.Tags,
			showAssignments: opts.ShowAssignments,
			filterStatus:    opts.FilterStatus,
			filterAgent:     opts.FilterAgent,
			filterPane:      filterPane,
			showSummary:     opts.ShowSummary,
		}
		return buildStatusResponse(ctx, opts.Session, statusOpts)
	})

	kernel.MustRegister(kernel.Command{
		Name:        "sessions.attach",
		Description: "Attach to a session",
		Category:    "sessions",
		Input: &kernel.SchemaRef{
			Name: "SessionAttachInput",
			Ref:  "cli.SessionAttachInput",
		},
		Output: &kernel.SchemaRef{
			Name: "SessionResponse",
			Ref:  "output.SessionResponse",
		},
		REST: &kernel.RESTBinding{
			Method: "POST",
			Path:   "/api/v1/sessions/{id}/attach",
		},
		Examples: []kernel.Example{
			{
				Name:        "attach",
				Description: "Attach to session",
				Command:     "ntm attach myproject",
			},
		},
		SafetyLevel: kernel.SafetySafe,
		Idempotent:  false,
	})
	kernel.MustRegisterHandler("sessions.attach", func(ctx context.Context, input any) (any, error) {
		opts, err := decodeKernelInput[SessionAttachInput]("sessions.attach", input)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(opts.Session) == "" {
			return nil, fmt.Errorf("session is required")
		}
		return buildAttachResponse(ctx, opts.Session)
	})
}

// filterAssignments filters assignments by status, agent type, and pane number.
// Empty filterStatus or filterAgent means no filtering on that field.
// filterPane < 0 means no filtering on pane.
func filterAssignments(assignments []*assignment.Assignment, filterStatus, filterAgent string, filterPane int) []*assignment.Assignment {
	if filterStatus == "" && filterAgent == "" && filterPane < 0 {
		return assignments // No filtering needed
	}

	result := make([]*assignment.Assignment, 0, len(assignments))
	for _, a := range assignments {
		// Filter by status
		if filterStatus != "" && string(a.Status) != filterStatus {
			continue
		}
		// Filter by agent type
		if filterAgent != "" && a.AgentType != filterAgent {
			continue
		}
		// Filter by pane
		if filterPane >= 0 && a.Pane != filterPane {
			continue
		}
		result = append(result, a)
	}
	return result
}

func newAttachCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "attach <session-name>",
		Aliases: []string{"a"},
		Short:   "Attach to a tmux session",
		Long: `Attach to an existing tmux session. If already inside tmux,
switches to the target session instead.

If the session doesn't exist, shows available sessions.

Examples:
  ntm attach myproject`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				// No session specified, list sessions
				return runList(nil)
			}
			return runAttach(cmd.Context(), args[0])
		},
	}

	cmd.ValidArgsFunction = completeSessionArgs

	return cmd
}

func runAttach(ctx context.Context, session string) error {
	if IsJSONOutput() {
		result, err := kernel.Run(ctx, "sessions.attach", SessionAttachInput{Session: session})
		if err != nil {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		resp, err := coerceSessionResponse(result)
		if err != nil {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return output.PrintJSON(resp)
	}

	if err := tmux.EnsureInstalled(); err != nil {
		return err
	}

	if tmux.SessionExists(session) {
		// Update Agent Mail activity (non-blocking)
		updateSessionActivity(ctx, session)
		return tmux.AttachOrSwitch(session)
	}

	sessionList, err := tmux.ListSessions()
	if err != nil {
		return err
	}

	// Prefix resolution (exact match is preferred inside resolver).
	if resolved, _, err := sessionPkg.ResolveExplicitSessionName(session, sessionList, true); err == nil {
		session = resolved
		updateSessionActivity(ctx, session)
		return tmux.AttachOrSwitch(session)
	} else {
		var re *sessionPkg.ResolveExplicitSessionNameError
		if errors.As(err, &re) && re.Kind == sessionPkg.ResolveExplicitSessionNameErrorAmbiguous {
			return err
		}
	}

	fmt.Printf("Session '%s' does not exist.\n\n", session)
	fmt.Println("Available sessions:")
	if err := runList(nil); err != nil {
		return err
	}
	fmt.Println()

	if confirm(fmt.Sprintf("Create '%s' with default settings?", session)) {
		return runCreate(session, 0)
	}

	return nil
}

func newListCmd() *cobra.Command {
	var tags []string
	var project string
	var limit, offset int
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls", "l"},
		Short:   "List all tmux sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runListPaged(tags, project, limit, offset)
		},
	}
	cmd.Flags().StringSliceVar(&tags, "tag", nil, "filter sessions by agent tag (shows session if any agent matches)")
	cmd.Flags().StringVarP(&project, "project", "p", "", "filter by base project name (shows all labeled sessions for the project)")
	cmd.Flags().IntVar(&limit, "limit", 0, "maximum sessions per page (0 = all)")
	cmd.Flags().IntVar(&offset, "offset", 0, "pagination offset (use _agent_hints.next_offset for the next page)")
	return cmd
}

func runList(tags []string, project ...string) error {
	proj := ""
	if len(project) > 0 {
		proj = project[0]
	}
	return runListPaged(tags, proj, 0, 0)
}

func runListPaged(tags []string, project string, limit, offset int) error {
	input := SessionListInput{Tags: tags, Project: project, Limit: limit, Offset: offset}
	result, err := kernel.Run(context.Background(), "sessions.list", input)
	if err != nil {
		if IsJSONOutput() {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return err
	}

	resp, err := coerceSessionListResponse(result)
	if err != nil {
		if IsJSONOutput() {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return err
	}

	if IsJSONOutput() {
		return output.PrintJSON(resp)
	}

	// Text output
	if len(resp.Sessions) == 0 {
		fmt.Println("No tmux sessions running")
		return nil
	}

	// Check terminal width for responsive output
	width, _, _ := term.GetSize(int(os.Stdout.Fd()))
	isWide := width >= 100

	// Check if any sessions have labels (bd-3cu02.6)
	hasLabels := false
	for _, s := range resp.Sessions {
		if s.Label != "" {
			hasLabels = true
			break
		}
	}

	if isWide {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		if hasLabels {
			fmt.Fprintln(w, "SESSION\tPROJECT\tLABEL\tWINDOWS\tSTATE\tAGENTS")
		} else {
			fmt.Fprintln(w, "SESSION\tWINDOWS\tSTATE\tAGENTS")
		}

		for _, s := range resp.Sessions {
			attached := "detached"
			if s.Attached {
				attached = "attached"
			}

			// Fetch agents summary
			agents := "-"
			if s.AgentCounts != nil {
				var parts []string
				if s.AgentCounts.Claude > 0 {
					parts = append(parts, fmt.Sprintf("%d CC", s.AgentCounts.Claude))
				}
				if s.AgentCounts.Codex > 0 {
					parts = append(parts, fmt.Sprintf("%d COD", s.AgentCounts.Codex))
				}
				if s.AgentCounts.Gemini > 0 {
					parts = append(parts, fmt.Sprintf("%d GMI", s.AgentCounts.Gemini))
				}
				if s.AgentCounts.Antigravity > 0 {
					parts = append(parts, fmt.Sprintf("%d AGY", s.AgentCounts.Antigravity))
				}
				if s.AgentCounts.Grok > 0 {
					parts = append(parts, fmt.Sprintf("%d Grok", s.AgentCounts.Grok))
				}
				if s.AgentCounts.Omp > 0 {
					parts = append(parts, fmt.Sprintf("%d OMP", s.AgentCounts.Omp))
				}
				if s.AgentCounts.Pi > 0 {
					parts = append(parts, fmt.Sprintf("%d Pi", s.AgentCounts.Pi))
				}
				if s.AgentCounts.Opencode > 0 {
					parts = append(parts, fmt.Sprintf("%d OC", s.AgentCounts.Opencode))
				}
				if s.AgentCounts.Ollama > 0 {
					parts = append(parts, fmt.Sprintf("%d OLL", s.AgentCounts.Ollama))
				}
				if s.AgentCounts.Cursor > 0 {
					parts = append(parts, fmt.Sprintf("%d CUR", s.AgentCounts.Cursor))
				}
				if s.AgentCounts.Windsurf > 0 {
					parts = append(parts, fmt.Sprintf("%d WND", s.AgentCounts.Windsurf))
				}
				if s.AgentCounts.Aider > 0 {
					parts = append(parts, fmt.Sprintf("%d AID", s.AgentCounts.Aider))
				}
				if s.AgentCounts.User > 0 {
					parts = append(parts, fmt.Sprintf("%d Usr", s.AgentCounts.User))
				}
				if s.AgentCounts.Other > 0 {
					parts = append(parts, fmt.Sprintf("%d Oth", s.AgentCounts.Other))
				}
				if len(parts) > 0 {
					agents = strings.Join(parts, ", ")
				}
			}

			if hasLabels {
				labelDisplay := "-"
				if s.Label != "" {
					labelDisplay = s.Label
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", s.Name, s.BaseProject, labelDisplay, s.Windows, attached, agents)
			} else {
				fmt.Fprintf(w, "%s\t%d\t%s\t%s\n", s.Name, s.Windows, attached, agents)
			}
		}
		w.Flush()
	} else {
		// Standard output for narrow screens
		for _, s := range resp.Sessions {
			attached := ""
			if s.Attached {
				attached = " (attached)"
			}
			fmt.Printf("  %s: %d windows%s\n", s.Name, s.Windows, attached)
		}
	}

	return nil
}

func coerceSessionListResponse(result any) (output.ListResponse, error) {
	switch value := result.(type) {
	case output.ListResponse:
		return value, nil
	case *output.ListResponse:
		if value != nil {
			return *value, nil
		}
		return output.ListResponse{}, fmt.Errorf("sessions.list returned nil response")
	default:
		return output.ListResponse{}, fmt.Errorf("sessions.list returned unexpected type %T", result)
	}
}

func buildSessionListResponse(tags []string, project string) (output.ListResponse, error) {
	if err := tmux.EnsureInstalled(); err != nil {
		return output.ListResponse{}, err
	}

	sessions, err := tmux.ListSessions()
	if err != nil {
		return output.ListResponse{}, err
	}

	// Optimization: fetch all panes once
	allPanes, err := tmux.GetAllPanes()
	if err != nil {
		return output.ListResponse{}, err
	}

	// Filter sessions by tag
	if len(tags) > 0 {
		var filtered []tmux.Session
		for _, s := range sessions {
			panes := allPanes[s.Name]
			// Check if any pane has matching tag
			hasTag := false
			for _, p := range panes {
				if HasAnyTag(p.Tags, tags) {
					hasTag = true
					break
				}
			}
			if hasTag {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}

	// Filter sessions by base project name (bd-3cu02.14)
	if project != "" {
		var filtered []tmux.Session
		for _, s := range sessions {
			if config.SessionBase(s.Name) == project {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}

	items := make([]output.SessionListItem, len(sessions))
	for i, s := range sessions {
		base, label := config.ParseSessionLabel(s.Name)
		item := output.SessionListItem{
			Name:             s.Name,
			BaseProject:      base,
			Label:            label,
			Windows:          s.Windows,
			Attached:         s.Attached,
			WorkingDirectory: s.Directory,
		}

		// Get panes to count agents
		panes := allPanes[s.Name]
		if len(panes) > 0 {
			item.PaneCount = len(panes)

			// Count agent types
			counts := output.AgentCountsResponse{}
			for _, p := range panes {
				incrementAgentCounts(&counts, p.Type)
			}
			item.AgentCounts = &counts
		}
		items[i] = item
	}

	// Sort by base project, then unlabeled first, then label alphabetically
	// (bd-3cu02.6), then session name as a total-order tie-break. The
	// unlabeled rule must compare BOTH sides: returning true whenever
	// items[i].Label == "" violates strict weak ordering when two unlabeled
	// sessions share a base project.
	sort.Slice(items, func(i, j int) bool {
		if items[i].BaseProject != items[j].BaseProject {
			return items[i].BaseProject < items[j].BaseProject
		}
		if (items[i].Label == "") != (items[j].Label == "") {
			return items[i].Label == ""
		}
		if items[i].Label != items[j].Label {
			return items[i].Label < items[j].Label
		}
		return items[i].Name < items[j].Name
	})

	return output.ListResponse{
		TimestampedResponse: output.NewTimestamped(),
		Sessions:            items,
		Count:               len(sessions),
		TotalMatches:        len(sessions),
	}, nil
}

// paginateSessionList applies the D1 offset/limit pagination contract
// (bd-ws3-contract-breadth-psvyu.1) to a built session list response:
// Sessions becomes one page, Count the page size, TotalMatches the pre-page
// match count, HasMore/Pagination/_agent_hints.next_offset the continuation
// state. limit<=0 with offset<=0 leaves the full list untouched.
func paginateSessionList(resp *output.ListResponse, limit, offset int) {
	if resp == nil {
		return
	}
	resp.TotalMatches = len(resp.Sessions)
	page, info := robot.ApplyPagination(resp.Sessions, robot.PaginationOptions{Limit: limit, Offset: offset})
	resp.Sessions = page
	resp.Count = len(page)
	if info != nil {
		resp.Pagination = info
		resp.HasMore = info.HasMore
		resp.AgentHints = robot.PaginationHints(info)
	}
}

func coerceStatusResponse(result any) (output.StatusResponse, error) {
	switch value := result.(type) {
	case output.StatusResponse:
		return value, nil
	case *output.StatusResponse:
		if value != nil {
			return *value, nil
		}
		return output.StatusResponse{}, fmt.Errorf("sessions.status returned nil response")
	default:
		return output.StatusResponse{}, fmt.Errorf("sessions.status returned unexpected type %T", result)
	}
}

// paneContextUsages measures every agent pane's context usage, preferring the
// agent's own accounting: omp's composer gauge, then the transcript of the
// session the pane's agent is writing (robot.ResolvePaneTranscripts, the same
// resolver --robot-context uses), and only then a scrollback estimate. The
// estimate sees only what is still on screen, so it understates any long
// session (GH #338); it is labeled as such.
func paneContextUsages(panes []tmux.Pane) map[string]paneContextUsage {
	transcripts := robot.ResolvePaneTranscripts(panes)
	usages := make(map[string]paneContextUsage, len(panes))
	for _, p := range panes {
		if usage, ok := estimatePaneContextUsage(p, transcripts[p.ID]); ok {
			usages[p.ID] = usage
		}
	}
	return usages
}

func estimatePaneContextUsage(p tmux.Pane, transcript *ntmctx.TranscriptUsage) (paneContextUsage, bool) {
	if p.Type == tmux.AgentUser {
		return paneContextUsage{}, false
	}
	if tmux.AgentType(p.Type).Canonical() == tmux.AgentOmp {
		// omp reports its own context gauge ("6%…262K") in the composer's
		// status line, which is exact where the transcript-size estimate below
		// is not, and works without knowing omp's configured model.
		if usage, ok := ompPaneContextUsage(p); ok {
			return usage, true
		}
	}
	modelName := modelNameForPane(p)
	if transcript != nil {
		return transcriptContextUsage(transcript, modelName), true
	}
	if modelName == "" {
		return paneContextUsage{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out, err := tmux.CaptureForFullContextContext(ctx, p.ID)
	if err != nil || out == "" {
		return paneContextUsage{}, false
	}

	usage := tokens.GetUsageInfo(out, modelName)
	if usage == nil {
		return paneContextUsage{}, false
	}

	return paneContextUsage{
		Tokens:  usage.EstimatedTokens,
		Limit:   usage.ContextLimit,
		Percent: usage.UsagePercent,
		Model:   usage.Model,
		Source:  contextSourceEstimate,
	}, true
}

// transcriptContextUsage turns a transcript's last usage record into a
// reading. The window is the one the transcript reports (Codex) or the
// model's; a reading over 100% means that window is wrong for this session,
// so it is capped rather than shown as more than full.
func transcriptContextUsage(t *ntmctx.TranscriptUsage, paneModel string) paneContextUsage {
	model := t.Model
	if model == "" {
		model = paneModel
	}
	limit := t.ContextWindow
	if limit <= 0 {
		limit = tokens.GetContextLimit(model)
	}
	usage := paneContextUsage{Tokens: t.Tokens, Limit: limit, Model: model, Source: contextSourceTranscript, Percent: 100}
	if limit > 0 {
		usage.Percent = min(float64(t.Tokens)*100/float64(limit), 100)
	}
	return usage
}

// ompPaneContextUsage reads the context gauge omp renders in its composer's
// status line. Tokens are derived from the gauge percentage and the window
// omp displays next to it.
func ompPaneContextUsage(p tmux.Pane) (paneContextUsage, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := tmux.CapturePaneVisibleContext(ctx, p.ID)
	if err != nil || out == "" {
		return paneContextUsage{}, false
	}
	usedPct, window, ok := agentpkg.OmpContextUsage(out)
	if !ok {
		return paneContextUsage{}, false
	}
	model := p.Variant
	if model == "" {
		model = "omp"
	}
	usage := paneContextUsage{Percent: usedPct, Limit: int(window), Model: model, Source: contextSourceStatusBar}
	if window > 0 {
		usage.Tokens = int(float64(window) * usedPct / 100)
	}
	return usage, true
}

func buildStatusResponse(ctx context.Context, session string, opts statusOptions) (output.StatusResponse, error) {
	if err := tmux.EnsureInstalled(); err != nil {
		return output.StatusResponse{}, err
	}
	resolvedSession, err := normalizeExplicitLiveSessionName(ctx, session, true)
	if err != nil {
		return output.StatusResponse{}, err
	}
	session = resolvedSession

	if !tmux.SessionExists(session) {
		return output.StatusResponse{
			TimestampedResponse: output.NewTimestamped(),
			Session:             session,
			Exists:              false,
		}, nil
	}

	panes, err := tmux.GetPanes(session)
	if err != nil {
		return output.StatusResponse{}, err
	}

	// Filter panes by tag
	if len(opts.tags) > 0 {
		var filtered []tmux.Pane
		for _, p := range panes {
			if HasAnyTag(p.Tags, opts.tags) {
				filtered = append(filtered, p)
			}
		}
		panes = filtered
	}

	dir := resolveCommandProjectDirForSession(ctx, session, false)

	// Load handoff info (best-effort)
	var handoffGoal, handoffNow, handoffStatus, handoffPath string
	var handoffAge time.Duration
	if dir != "" {
		reader := handoff.NewReader(dir)
		if goal, now, err := reader.ExtractGoalNow(session); err == nil {
			handoffGoal = goal
			handoffNow = now
		}
		if h, path, err := reader.FindLatest(session); err == nil && h != nil {
			if handoffGoal == "" {
				handoffGoal = h.Goal
			}
			if handoffNow == "" {
				handoffNow = h.Now
			}
			handoffStatus = h.Status
			handoffPath = path
			handoffAge = time.Since(h.CreatedAt)
		}
	}

	// Calculate counts
	counts := output.AgentCountsResponse{}
	for _, p := range panes {
		incrementAgentCounts(&counts, p.Type)
	}

	// Context usage per pane (best-effort; see paneContextUsages for sources)
	contextByPaneID := paneContextUsages(panes)

	// Load assignments if requested (or if filtering/summary requires them)
	var assignmentStore *assignment.AssignmentStore
	needAssignments := opts.showAssignments || opts.filterStatus != "" || opts.filterAgent != "" || opts.filterPane >= 0 || opts.showSummary
	if needAssignments {
		assignmentStore, _ = assignment.LoadStore(session)
	}

	// Check if session is attached
	attached := false
	sessions, _ := tmux.ListSessions()
	for _, s := range sessions {
		if s.Name == session {
			attached = s.Attached
			break
		}
	}

	resp := output.StatusResponse{
		TimestampedResponse: output.NewTimestamped(),
		Session:             session,
		Exists:              true,
		Attached:            attached,
		WorkingDirectory:    dir,
		AgentCounts:         counts,
	}

	if handoffGoal != "" || handoffNow != "" || handoffStatus != "" {
		handoffInfo := &output.HandoffStatus{
			Session: session,
			Goal:    handoffGoal,
			Now:     handoffNow,
			Path:    handoffPath,
			Status:  handoffStatus,
		}
		if handoffAge > 0 {
			handoffInfo.AgeSeconds = int64(handoffAge.Seconds())
		}
		resp.Handoff = handoffInfo
	}

	// Add panes
	for _, p := range panes {
		paneResp := paneResponseFromTMUX(p)
		if usage, ok := contextByPaneID[p.ID]; ok {
			paneResp.ContextTokens = usage.Tokens
			paneResp.ContextLimit = usage.Limit
			paneResp.ContextPercent = usage.Percent
			paneResp.ContextModel = usage.Model
			paneResp.ContextSource = usage.Source
		}
		resp.Panes = append(resp.Panes, paneResp)
	}

	// Add assignments if requested (with optional filtering)
	if needAssignments && assignmentStore != nil {
		assignments := assignmentStore.List()
		// Apply filters
		assignments = filterAssignments(assignments, opts.filterStatus, opts.filterAgent, opts.filterPane)
		// Include individual assignments unless --summary is used
		if !opts.showSummary {
			for _, a := range assignments {
				assignResp := output.AssignmentResponse{
					BeadID:     a.BeadID,
					BeadTitle:  a.BeadTitle,
					Pane:       a.Pane,
					AgentType:  a.AgentType,
					AgentName:  a.AgentName,
					Status:     string(a.Status),
					AssignedAt: a.AssignedAt.Format(time.RFC3339),
					FailReason: a.FailReason,
				}
				if a.StartedAt != nil {
					ts := a.StartedAt.Format(time.RFC3339)
					assignResp.StartedAt = &ts
				}
				if a.CompletedAt != nil {
					ts := a.CompletedAt.Format(time.RFC3339)
					assignResp.CompletedAt = &ts
				}
				if a.FailedAt != nil {
					ts := a.FailedAt.Format(time.RFC3339)
					assignResp.FailedAt = &ts
				}
				resp.Assignments = append(resp.Assignments, assignResp)
			}
		}
		stats := assignmentStore.Stats()
		resp.AssignmentStats = &output.AssignmentStats{
			Total:      stats.Total,
			Assigned:   stats.Assigned,
			Working:    stats.Working,
			Completed:  stats.Completed,
			Failed:     stats.Failed,
			Reassigned: stats.Reassigned,
		}
	}

	return resp, nil
}

func coerceSessionResponse(result any) (output.SessionResponse, error) {
	switch value := result.(type) {
	case output.SessionResponse:
		return value, nil
	case *output.SessionResponse:
		if value != nil {
			return *value, nil
		}
		return output.SessionResponse{}, fmt.Errorf("sessions.attach returned nil response")
	default:
		return output.SessionResponse{}, fmt.Errorf("sessions.attach returned unexpected type %T", result)
	}
}

func buildAttachResponse(ctx context.Context, session string) (output.SessionResponse, error) {
	if err := tmux.EnsureInstalled(); err != nil {
		return output.SessionResponse{}, err
	}
	resolvedSession, err := normalizeExplicitLiveSessionName(ctx, session, true)
	if err != nil {
		return output.SessionResponse{}, err
	}
	session = resolvedSession

	if !tmux.SessionExists(session) {
		return output.SessionResponse{
			Session: session,
			Exists:  false,
		}, nil
	}

	attached := false
	sessions, _ := tmux.ListSessions()
	for _, s := range sessions {
		if s.Name == session {
			attached = s.Attached
			break
		}
	}

	return output.SessionResponse{
		Session:  session,
		Exists:   true,
		Attached: attached,
	}, nil
}
func newStatusCmd() *cobra.Command {
	var tags []string
	var showAssignments bool
	var filterStatus string
	var filterAgent string
	var filterPane int
	var showSummary bool
	var watch bool
	var interval int
	cmd := &cobra.Command{
		Use:   "status <session-name>",
		Short: "Show detailed status of a session",
		Long: `Show detailed information about a session including:
- All panes with their titles and current commands
- Agent type counts (Claude, Codex, Gemini)
- Session directory
- Bead assignments (with --assignments flag)

Assignment Filtering (requires --assignments):
  --status=<status>  Filter by: assigned, working, completed, failed, reassigned
  --agent=<type>     Filter by: claude, codex, gemini
  --pane=<n>         Filter by pane number
  --summary          Show aggregated statistics only

Examples:
  ntm status myproject
  ntm status myproject --tag=frontend
  ntm status myproject --assignments
  ntm status myproject --assignments --status=working
  ntm status myproject --assignments --agent=claude
  ntm status myproject --assignments --status=failed --agent=codex
  ntm status myproject --assignments --summary
  ntm status myproject --watch`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := statusOptions{
				tags:            tags,
				showAssignments: showAssignments,
				filterStatus:    filterStatus,
				filterAgent:     filterAgent,
				filterPane:      filterPane,
				showSummary:     showSummary,
				watchMode:       watch,
				interval:        time.Duration(interval) * time.Millisecond,
			}
			return runStatus(cmd.Context(), cmd.OutOrStdout(), args[0], opts)
		},
	}
	cmd.Flags().StringSliceVar(&tags, "tag", nil, "filter panes by tag")
	cmd.Flags().BoolVar(&showAssignments, "assignments", false, "show bead-to-agent assignments")
	cmd.Flags().StringVar(&filterStatus, "status", "", "filter assignments by status (assigned, working, completed, failed, reassigned)")
	cmd.Flags().StringVar(&filterAgent, "agent", "", "filter assignments by agent type (claude, codex, gemini)")
	cmd.Flags().IntVar(&filterPane, "pane", -1, "filter assignments by pane number")
	cmd.Flags().BoolVar(&showSummary, "summary", false, "show assignment summary statistics only")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "auto-refresh display")
	cmd.Flags().IntVar(&interval, "interval", 2000, "refresh interval in milliseconds (with --watch)")
	cmd.ValidArgsFunction = completeSessionArgs
	return cmd
}

func runStatus(ctx context.Context, w io.Writer, session string, opts statusOptions) error {
	if opts.watchMode {
		return runStatusWatch(ctx, w, session, opts)
	}
	return runStatusOnce(ctx, w, session, opts)
}

func runStatusOnce(ctx context.Context, w io.Writer, session string, opts statusOptions) error {
	// Helper for JSON error output
	outputError := func(err error) error {
		if IsJSONOutput() {
			return emitJSONFailureEnvelopeWithCause(output.NewError(err.Error()), err)
		}
		return err
	}

	if IsJSONOutput() {
		var filterPane *int
		if opts.filterPane >= 0 {
			filterPane = &opts.filterPane
		}
		result, err := kernel.Run(ctx, "sessions.status", SessionStatusInput{
			Session:         session,
			Tags:            opts.tags,
			ShowAssignments: opts.showAssignments,
			FilterStatus:    opts.filterStatus,
			FilterAgent:     opts.filterAgent,
			FilterPane:      filterPane,
			ShowSummary:     opts.showSummary,
		})
		if err != nil {
			return outputError(err)
		}
		resp, err := coerceStatusResponse(result)
		if err != nil {
			return err
		}
		return output.PrintJSON(resp)
	}

	if err := tmux.EnsureInstalled(); err != nil {
		return outputError(err)
	}

	sessionInferred := false
	{
		res, err := ResolveSession(session, w)
		if err != nil {
			return outputError(err)
		}
		if res.Session == "" {
			return outputError(fmt.Errorf("session is required"))
		}
		session = res.Session
		sessionInferred = res.Inferred
	}

	if !tmux.SessionExists(session) {
		if IsJSONOutput() {
			return output.PrintJSON(output.StatusResponse{
				TimestampedResponse: output.NewTimestamped(),
				Session:             session,
				Exists:              false,
			})
		}
		return fmt.Errorf("session '%s' not found", session)
	}

	statusCtx, cancelStatus := context.WithTimeout(ctx, 6*time.Second)
	observation, err := status.NewSessionObserver(status.NewDetector()).Observe(statusCtx, session)
	cancelStatus()
	if err != nil {
		return outputError(err)
	}
	panes := make([]tmux.Pane, 0, len(observation.Panes))
	statusByPaneID := make(map[string]status.AgentStatus, len(observation.Panes))
	for _, paneObservation := range observation.Panes {
		panes = append(panes, paneObservation.Metadata)
		statusByPaneID[paneObservation.Pane.ID] = paneObservation.Current.Status
	}
	// Selector topology must reflect the FULL session, not the filtered view:
	// send resolves bare-N selectors against all panes, so a tag filter that
	// hides the other windows must not collapse displayed selectors from W.P
	// to bare indices (which send would then read as window indices).
	statusSelectorsMultiWindow := tmux.PanesSpanMultipleWindows(panes)

	// Filter panes by tag
	if len(opts.tags) > 0 {
		var filtered []tmux.Pane
		for _, p := range panes {
			if HasAnyTag(p.Tags, opts.tags) {
				filtered = append(filtered, p)
			}
		}
		panes = filtered
	}

	dir := resolveCommandProjectDirForSession(ctx, session, sessionInferred)

	// Load handoff info (best-effort)
	var handoffGoal, handoffNow, handoffStatus string
	var handoffAge time.Duration
	if dir != "" {
		reader := handoff.NewReader(dir)
		if goal, now, err := reader.ExtractGoalNow(session); err == nil {
			handoffGoal = goal
			handoffNow = now
		}
		if h, _, err := reader.FindLatest(session); err == nil && h != nil {
			if handoffGoal == "" {
				handoffGoal = h.Goal
			}
			if handoffNow == "" {
				handoffNow = h.Now
			}
			handoffStatus = h.Status
			handoffAge = time.Since(h.CreatedAt)
		}
	}

	// Calculate counts
	counts := output.AgentCountsResponse{}
	for _, p := range panes {
		incrementAgentCounts(&counts, p.Type)
	}
	ccCount := counts.Claude
	codCount := counts.Codex
	gmiCount := counts.Gemini
	agyCount := counts.Antigravity
	grokCount := counts.Grok
	ompCount := counts.Omp
	piCount := counts.Pi
	opencodeCount := counts.Opencode
	ollamaCount := counts.Ollama
	cursorCount := counts.Cursor
	windsurfCount := counts.Windsurf
	aiderCount := counts.Aider
	userCount := counts.User
	otherCount := counts.Other

	// Context usage per pane (best-effort; see paneContextUsages for sources)
	contextByPaneID := paneContextUsages(panes)

	// Load assignments if requested (or if filtering/summary requires them)
	var assignmentStore *assignment.AssignmentStore
	needAssignments := opts.showAssignments || opts.filterStatus != "" || opts.filterAgent != "" || opts.filterPane >= 0 || opts.showSummary
	if needAssignments {
		assignmentStore, _ = assignment.LoadStore(session)
	}

	// Text output
	t := theme.Current()

	// ANSI helpers
	noColor := theme.NoColorEnabled()
	reset := ""
	bold := ""
	if !noColor {
		reset = "\033[0m"
		bold = "\033[1m"
	}
	color := func(c interface{}) string {
		if noColor {
			return ""
		}
		return colorize(c)
	}

	// Colors
	primary := color(t.Primary)
	surface := color(t.Surface0)
	text := color(t.Text)
	subtext := color(t.Subtext)
	overlay := color(t.Overlay)
	success := color(t.Success)
	claude := color(t.Claude)
	codex := color(t.Codex)
	gemini := color(t.Gemini)
	antigravity := color(t.Lavender)
	ollama := color(t.Ollama)

	ic := icons.Current()

	// Detect terminal width and layout tier
	width, _, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		width = 80 // Default fallback
	}
	tier := layout.TierForWidth(width)

	fmt.Fprintln(w)

	// Header with icon
	fmt.Fprintf(w, "  %s%s%s %s%s%s%s\n", primary, ic.Session, reset, bold, session, reset, text)
	fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)
	fmt.Fprintln(w)

	// Directory info
	fmt.Fprintf(w, "  %s%s%s Directory:%s %s%s\n", subtext, ic.Folder, reset, text, dir, reset)
	fmt.Fprintf(w, "  %s%s%s Panes:%s    %d%s\n", subtext, ic.Pane, reset, text, len(panes), reset)

	// Monitor status (best-effort check via pgrep)
	monitorLabel := "not running"
	monitorColor := subtext
	if resilience.IsMonitorAlive(session) {
		monitorLabel = "running"
		monitorColor = success
	}
	fmt.Fprintf(w, "  %s Monitor:%s %s%s%s\n", subtext, reset, monitorColor, monitorLabel, reset)
	fmt.Fprintln(w)

	maxTextWidth := maxInt(width-12, 20)
	if handoffGoal != "" || handoffNow != "" || handoffStatus != "" {
		fmt.Fprintf(w, "  %sHandoff%s\n", bold, reset)
		fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)

		ageLabel := "unknown"
		if handoffAge > 0 {
			ageLabel = formatDuration(handoffAge) + " ago"
		}
		fmt.Fprintf(w, "    %sLatest:%s %s%s%s\n", subtext, reset, text, ageLabel, reset)
		if handoffStatus != "" {
			fmt.Fprintf(w, "    %sStatus:%s %s%s%s\n", subtext, reset, text, handoffStatus, reset)
		}
		if handoffGoal != "" {
			fmt.Fprintf(w, "    %sGoal:%s %s%s%s\n", subtext, reset, text, layout.TruncateWidthDefault(handoffGoal, maxTextWidth), reset)
		}
		if handoffNow != "" {
			fmt.Fprintf(w, "    %sNow:%s  %s%s%s\n", subtext, reset, text, layout.TruncateWidthDefault(handoffNow, maxTextWidth), reset)
		}
		fmt.Fprintln(w)
	}

	// Panes section
	fmt.Fprintf(w, "  %sPanes%s\n", bold, reset)
	fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)

	// Get error color for status display
	errorColor := color(t.Error)

	// The number shown for each pane is its canonical tmux selector — the
	// exact value `ntm send --pane=` accepts. Never render an enumeration
	// ordinal here: a 1-based row number silently misroutes dispatches
	// against the 0-based tmux pane index (ntm-bb87).
	multiWindow := statusSelectorsMultiWindow
	selectorWidth := 0
	for _, p := range panes {
		if l := len(p.Ref().Canonical(multiWindow)); l > selectorWidth {
			selectorWidth = l
		}
	}

	for _, p := range panes {
		typeColorKey, typeIcon := sessionPanePresentation(p, t, ic)
		typeColor := color(typeColorKey)

		selector := p.Ref().Canonical(multiWindow)
		num := fmt.Sprintf("%s%-*s%s ", overlay, selectorWidth, selector, reset)

		// The bounded session observation is shared by display and suggestions.
		agentStatus, ok := statusByPaneID[p.ID]
		if !ok {
			agentStatus = status.AgentStatus{PaneID: p.ID, PaneName: p.Title, AgentType: string(p.Type), State: status.StateUnknown}
		}
		stateIcon := agentStatus.State.Icon()
		stateColor := overlay
		stateText := ""
		switch agentStatus.State {
		case status.StateIdle:
			stateColor = overlay
			stateText = "idle"
		case status.StateWorking:
			stateColor = success
			stateText = "working"
		case status.StateError:
			stateColor = errorColor
			stateText = "error"
			if agentStatus.ErrorType != status.ErrorNone {
				stateText = string(agentStatus.ErrorType)
			}
		default:
			stateColor = overlay
			stateText = "unknown"
		}

		// Calculate columns based on tier
		var variantPart, cmdPart string
		var titleWidth int
		var variantWidth int
		var cmdWidth int

		switch {
		case tier >= layout.TierUltra:
			titleWidth = 35
			variantWidth = 15
			cmdWidth = 40
		case tier >= layout.TierWide:
			titleWidth = 25
			variantWidth = 10
			cmdWidth = 25
		case tier >= layout.TierSplit:
			titleWidth = 20
			variantWidth = 0
			cmdWidth = 15
		default: // Narrow
			titleWidth = 15
			variantWidth = 0
			cmdWidth = 10
		}

		title := layout.TruncateWidthDefault(p.Title, titleWidth)
		titlePart := fmt.Sprintf("%-*s", titleWidth, title)

		if variantWidth > 0 {
			variant := ""
			if p.Variant != "" {
				variant = layout.TruncateWidthDefault(p.Variant, variantWidth)
			}
			variantPart = fmt.Sprintf(" %s%-*s%s", subtext, variantWidth, variant, reset)
		}

		if cmdWidth > 0 {
			cmd := ""
			if p.Command != "" {
				cmd = layout.TruncateWidthDefault(p.Command, cmdWidth)
			}
			cmdPart = fmt.Sprintf(" %s%-*s%s", subtext, cmdWidth, cmd, reset)
		}

		// Pane info with status
		fmt.Fprintf(w, "  %s%s %s%s %s%s%s%s %s│%s %s%-8s%s\n",
			num,
			stateIcon,
			typeColor, typeIcon,
			titlePart,
			reset,
			variantPart,
			cmdPart,
			surface, reset,
			stateColor, stateText, reset)
	}

	fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)
	fmt.Fprintf(w, "  %sPane numbers are tmux selectors: ntm send %s --pane=<N>%s\n", subtext, session, reset)
	fmt.Fprintln(w)

	var contextRows []contextRow
	for _, p := range panes {
		usage, ok := contextByPaneID[p.ID]
		if !ok {
			continue
		}
		label := layout.TruncateWidthDefault(paneLabel(session, p), 12)
		model := layout.TruncateWidthDefault(usage.Model, 28)
		contextRows = append(contextRows, contextRow{
			Label:   label,
			Percent: usage.Percent,
			Tokens:  usage.Tokens,
			Limit:   usage.Limit,
			Model:   model,
			Source:  usage.Source,
		})
	}

	if len(contextRows) > 0 {
		sort.Slice(contextRows, func(i, j int) bool {
			return contextRows[i].Percent > contextRows[j].Percent
		})

		barWidth := 18
		if width < 110 {
			barWidth = 12
		} else if width >= 160 {
			barWidth = 24
		}

		warnColor := color(t.Warning)
		fmt.Fprintf(w, "  %sContext Usage%s\n", bold, reset)
		fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)

		for _, row := range contextRows {
			percentColor := text
			if row.Percent >= 85 {
				percentColor = errorColor
			} else if row.Percent >= 70 {
				percentColor = warnColor
			}
			percentText := fmt.Sprintf("%s%.0f%%%s", percentColor, row.Percent, reset)

			tokenInfo := ""
			if row.Limit > 0 {
				tokenInfo = fmt.Sprintf(" (%s/%s)", formatTokenCount(row.Tokens), formatTokenCount(row.Limit))
			}

			warnMark := ""
			if row.Percent >= 70 {
				warnMark = fmt.Sprintf(" %s%s%s", percentColor, ic.Warning, reset)
			}

			// Say when a reading is only a scrollback guess (GH #338): it
			// sees what is on screen, not the whole session.
			sourceMark := ""
			if row.Source == contextSourceEstimate {
				sourceMark = fmt.Sprintf(" %s(estimate)%s", subtext, reset)
			}

			bar := renderProgressBar(row.Percent, barWidth)
			fmt.Fprintf(w, "    %s%-12s%s %s of %s context%s %s%s%s\n",
				text, row.Label, reset,
				percentText, row.Model, tokenInfo, bar, warnMark, sourceMark)
		}
		fmt.Fprintln(w)
	}

	// Agent summary with icons
	fmt.Fprintf(w, "  %sAgents%s\n", bold, reset)

	if ccCount > 0 {
		fmt.Fprintf(w, "    %s%s Claude%s  %s%d instance(s)%s\n", claude, ic.Claude, reset, text, ccCount, reset)
	}
	if codCount > 0 {
		fmt.Fprintf(w, "    %s%s Codex%s   %s%d instance(s)%s\n", codex, ic.Codex, reset, text, codCount, reset)
	}
	if gmiCount > 0 {
		fmt.Fprintf(w, "    %s%s Gemini%s  %s%d instance(s)%s\n", gemini, ic.Gemini, reset, text, gmiCount, reset)
	}
	if agyCount > 0 {
		agyColorKey, agyIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentAntigravity}, t, ic)
		fmt.Fprintf(w, "    %s%s Antigravity%s %s%d instance(s)%s\n", color(agyColorKey), agyIcon, reset, text, agyCount, reset)
	}
	if grokCount > 0 {
		grokColorKey, grokIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentGrok}, t, ic)
		fmt.Fprintf(w, "    %s%s Grok%s    %s%d instance(s)%s\n", color(grokColorKey), grokIcon, reset, text, grokCount, reset)
	}
	if ompCount > 0 {
		ompColorKey, ompIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentOmp}, t, ic)
		fmt.Fprintf(w, "    %s%s OMP%s     %s%d instance(s)%s\n", color(ompColorKey), ompIcon, reset, text, ompCount, reset)
	}
	if piCount > 0 {
		piColorKey, piIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentPi}, t, ic)
		fmt.Fprintf(w, "    %s%s Pi%s      %s%d instance(s)%s\n", color(piColorKey), piIcon, reset, text, piCount, reset)
	}
	if opencodeCount > 0 {
		ocColorKey, ocIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentOpencode}, t, ic)
		fmt.Fprintf(w, "    %s%s OpenCode%s %s%d instance(s)%s\n", color(ocColorKey), ocIcon, reset, text, opencodeCount, reset)
	}
	if ollamaCount > 0 {
		fmt.Fprintf(w, "    %s%s Ollama%s %s%d instance(s)%s\n", ollama, ic.Ollama, reset, text, ollamaCount, reset)
	}
	if cursorCount > 0 {
		cursorColorKey, cursorIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentCursor}, t, ic)
		fmt.Fprintf(w, "    %s%s Cursor%s  %s%d instance(s)%s\n", color(cursorColorKey), cursorIcon, reset, text, cursorCount, reset)
	}
	if windsurfCount > 0 {
		windsurfColorKey, windsurfIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentWindsurf}, t, ic)
		fmt.Fprintf(w, "    %s%s Windsurf%s %s%d instance(s)%s\n", color(windsurfColorKey), windsurfIcon, reset, text, windsurfCount, reset)
	}
	if aiderCount > 0 {
		aiderColorKey, aiderIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentAider}, t, ic)
		fmt.Fprintf(w, "    %s%s Aider%s   %s%d instance(s)%s\n", color(aiderColorKey), aiderIcon, reset, text, aiderCount, reset)
	}
	if userCount > 0 {
		userColorKey, userIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentUser}, t, ic)
		fmt.Fprintf(w, "    %s%s User%s    %s%d pane(s)%s\n", color(userColorKey), userIcon, reset, text, userCount, reset)
	}
	if otherCount > 0 {
		otherColorKey, otherIcon := sessionPanePresentation(tmux.Pane{Type: tmux.AgentUnknown}, t, ic)
		fmt.Fprintf(w, "    %s%s Other%s   %s%d pane(s)%s\n", color(otherColorKey), otherIcon, reset, text, otherCount, reset)
	}

	totalAgents := ccCount + codCount + gmiCount + agyCount + grokCount + ompCount + piCount + opencodeCount + ollamaCount + cursorCount + windsurfCount + aiderCount + otherCount
	if totalAgents == 0 {
		fmt.Fprintf(w, "    %sNo agents running%s\n", overlay, reset)
	}

	fmt.Fprintln(w)

	// Agent Mail section
	agentMailStatus := fetchAgentMailStatus(dir)
	if agentMailStatus != nil && agentMailStatus.Available {
		mailColor := color(t.Lavender)
		lockIcon := "🔒"

		fmt.Fprintf(w, "  %sAgent Mail%s\n", bold, reset)
		fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)

		if agentMailStatus.Connected {
			fmt.Fprintf(w, "    %s✓ Connected%s to %s%s%s\n", success, reset, subtext, agentMailStatus.ServerURL, reset)
		} else {
			fmt.Fprintf(w, "    %s○ Available%s at %s%s%s\n", overlay, reset, subtext, agentMailStatus.ServerURL, reset)
		}

		if agentMailStatus.ActiveLocks > 0 {
			fmt.Fprintf(w, "    %s%s Active Locks:%s %s%d reservation(s)%s\n",
				mailColor, lockIcon, reset, text, agentMailStatus.ActiveLocks, reset)
			for _, r := range agentMailStatus.Reservations {
				lockType := "shared"
				if r.Exclusive {
					lockType = "exclusive"
				}
				fmt.Fprintf(w, "      %s• %s%s  %s%s%s (%s, %s)\n",
					subtext, text, r.PathPattern, overlay, r.AgentName, reset, lockType, r.ExpiresIn)
			}
		} else {
			fmt.Fprintf(w, "    %s%s No active file locks%s\n", overlay, lockIcon, reset)
		}

		fmt.Fprintln(w)
	}

	// Assignments section (only if requested)
	needAssignmentsDisplay := opts.showAssignments || opts.filterStatus != "" || opts.filterAgent != "" || opts.filterPane >= 0 || opts.showSummary
	if needAssignmentsDisplay && assignmentStore != nil {
		assignColor := color(t.Peach)
		beadIcon := "◆"

		fmt.Fprintf(w, "  %sAssignments%s\n", bold, reset)
		fmt.Fprintf(w, "  %s%s%s\n", surface, "─────────────────────────────────────────────────────────", reset)

		assignments := filterAssignments(assignmentStore.List(), opts.filterStatus, opts.filterAgent, opts.filterPane)

		// If --summary, skip individual listings
		if !opts.showSummary {
			if len(assignments) == 0 {
				fmt.Fprintf(w, "    %sNo active assignments%s\n", overlay, reset)
			} else {
				// Sort by pane index for consistent display
				sort.Slice(assignments, func(i, j int) bool {
					return assignments[i].Pane < assignments[j].Pane
				})

				// Build a map of pane index -> assignments for grouped display
				for _, a := range assignments {
					// Status icon and color
					var statusIcon, statusColor string
					switch a.Status {
					case assignment.StatusAssigned:
						statusIcon = "○"
						statusColor = overlay
					case assignment.StatusWorking:
						statusIcon = "▶"
						statusColor = success
					case assignment.StatusCompleted:
						statusIcon = "✓"
						statusColor = success
					case assignment.StatusFailed:
						statusIcon = "✗"
						statusColor = errorColor
					case assignment.StatusReassigned:
						statusIcon = "→"
						statusColor = subtext
					default:
						statusIcon = "?"
						statusColor = overlay
					}

					// Agent type color
					var agentColor string
					switch agentpkg.AgentType(a.AgentType).Canonical() {
					case agentpkg.AgentTypeClaudeCode:
						agentColor = claude
					case agentpkg.AgentTypeCodex:
						agentColor = codex
					case agentpkg.AgentTypeGemini:
						agentColor = gemini
					case agentpkg.AgentTypeAntigravity:
						agentColor = antigravity
					case agentpkg.AgentTypeGrok:
						agentColor = color(t.Peach)
					case agentpkg.AgentTypeCursor:
						agentColor = color(t.Cursor)
					case agentpkg.AgentTypeWindsurf:
						agentColor = color(t.Windsurf)
					case agentpkg.AgentTypeAider:
						agentColor = color(t.Aider)
					case agentpkg.AgentTypeOpencode:
						agentColor = color(t.Opencode)
					case agentpkg.AgentTypeOmp:
						agentColor = color(t.Sky)
					case agentpkg.AgentTypePi:
						agentColor = color(t.Teal)
					case agentpkg.AgentTypeOllama:
						agentColor = color(t.Ollama)
					default:
						agentColor = text
					}

					// Duration since assigned
					duration := time.Since(a.AssignedAt)
					durationStr := formatDuration(duration)

					// Truncate bead title
					title := a.BeadTitle
					if len(title) > 40 {
						title = title[:37] + "..."
					}

					fmt.Fprintf(w, "    %s%s%s %s%-8s%s %s%s %s%s%s %s(%s)%s\n",
						statusColor, statusIcon, reset,
						assignColor, beadIcon+" "+a.BeadID, reset,
						agentColor, a.AgentType, text, title, reset,
						overlay, durationStr, reset)
				}
			}
		}

		// Show stats
		stats := assignmentStore.Stats()
		if stats.Total > 0 {
			fmt.Fprintln(w)
			fmt.Fprintf(w, "    %sStats:%s %sTotal:%s %d  %sWorking:%s %d  %sCompleted:%s %d  %sFailed:%s %d\n",
				subtext, reset,
				subtext, reset, stats.Total,
				success, reset, stats.Working,
				success, reset, stats.Completed,
				errorColor, reset, stats.Failed)
		}

		fmt.Fprintln(w)
	}

	// Quick actions hint
	fmt.Fprintf(w, "  %sQuick actions:%s\n", overlay, reset)
	fmt.Fprintf(w, "    %sntm send %s --all \"prompt\"%s  %s# Broadcast to all agents%s\n",
		subtext, session, reset, overlay, reset)
	fmt.Fprintf(w, "    %sntm view %s%s                 %s# Tile all panes%s\n",
		subtext, session, reset, overlay, reset)
	fmt.Fprintf(w, "    %sntm zoom %s <n>%s             %s# Zoom pane n%s\n",
		subtext, session, reset, overlay, reset)
	fmt.Fprintln(w)

	// Contextual suggestion
	hasBeads := assignmentStore != nil && len(assignmentStore.ListActive()) > 0

	busyAgents := 0
	idleAgents := 0
	for _, p := range panes {
		if p.Type == tmux.AgentUser {
			continue
		}
		st, ok := statusByPaneID[p.ID]
		if !ok {
			continue
		}
		switch st.State {
		case status.StateWorking:
			busyAgents++
		case status.StateIdle:
			idleAgents++
		}
	}

	sugState := suggestions.State{
		SessionCount:   1, // At least this one exists
		CurrentSession: session,
		BusyAgents:     busyAgents,
		IdleAgents:     idleAgents,
		HasBeads:       hasBeads,
	}

	if suggestion := suggestions.SuggestNextCommand(sugState); suggestion != nil {
		output.SuccessFooter(output.Suggestion{
			Command:     suggestion.Command,
			Description: suggestion.Description,
		})
	}

	return nil
}

func runStatusWatch(parent context.Context, w io.Writer, session string, opts statusOptions) error {
	if opts.interval <= 0 {
		opts.interval = 2 * time.Second
	}
	opts.watchMode = false

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Handle Ctrl+C
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	go func() {
		<-sigChan
		fmt.Print("\033[?25h") // Show cursor
		cancel()
	}()

	// Hide cursor for cleaner display
	fmt.Print("\033[?25l")
	defer fmt.Print("\033[?25h")

	// ubs:ignore - ticker stopped via defer below
	ticker := time.NewTicker(opts.interval)
	defer ticker.Stop()

	firstRun := true
	for {
		if !firstRun {
			select {
			case <-ctx.Done():
				fmt.Fprintln(w, "\nWatch mode stopped.")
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

		if !firstRun {
			fmt.Print("\033[H\033[J")
		}

		if err := runStatusOnce(ctx, w, session, opts); err != nil {
			fmt.Fprintf(w, "Error: %v\n", err)
		}

		firstRun = false
	}
}

// updateSessionActivity updates the Agent Mail activity for a session.
// This is non-blocking and silently ignores errors.
func updateSessionActivity(parent context.Context, sessionName string) {
	projectKey, err := resolveExplicitProjectDirForSessionContext(parent, sessionName)
	if err != nil {
		return
	}
	projectKey = refineAgentMailProjectKey(sessionName, projectKey)
	if projectKey == "" {
		return
	}

	client := newAgentMailClient(projectKey)
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	_ = client.UpdateSessionActivity(ctx, sessionName, projectKey)
}

// fetchAgentMailStatus retrieves Agent Mail status for display in ntm status.
// Returns nil if Agent Mail is unavailable (graceful degradation).
func fetchAgentMailStatus(projectKey string) *output.AgentMailStatus {
	client := newAgentMailClient(projectKey)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Build status response
	status := &output.AgentMailStatus{
		Available: false,
		Connected: false,
		ServerURL: client.BaseURL(),
	}

	// Check if server is available
	if !client.IsAvailable() {
		return status
	}
	status.Available = true
	if strings.TrimSpace(projectKey) == "" {
		return status
	}

	// Ensure project exists
	_, err := client.EnsureProject(ctx, projectKey)
	if err != nil {
		return status
	}
	status.Connected = true

	// Fetch file reservations (locks)
	reservations, err := client.ListReservations(ctx, projectKey, "", true)
	if err == nil {
		status.ActiveLocks = len(reservations)
		for _, r := range reservations {
			expiresIn := ""
			if !r.ExpiresTS.IsZero() {
				remaining := time.Until(r.ExpiresTS.Time)
				if remaining > 0 {
					expiresIn = formatDuration(remaining)
				} else {
					expiresIn = "expired"
				}
			}
			status.Reservations = append(status.Reservations, output.FileReservationInfo{
				PathPattern: r.PathPattern,
				AgentName:   r.AgentName,
				Exclusive:   r.Exclusive,
				Reason:      r.Reason,
				ExpiresIn:   expiresIn,
			})
		}
	}

	// Note: Fetching inbox requires knowing agent names, which we don't have
	// in the general status view. This would need to iterate over all project
	// agents - deferred to ntm-161 (inbox command).

	return status
}

// formatDuration formats a duration in human-readable form
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
}

func modelNameForPane(p tmux.Pane) string {
	if p.Variant != "" {
		return p.Variant
	}
	agentType := tmux.AgentType(p.Type).Canonical()
	if cfg != nil {
		switch agentType {
		case tmux.AgentClaude:
			if cfg.Models.DefaultClaude != "" {
				return cfg.Models.DefaultClaude
			}
		case tmux.AgentCodex:
			if cfg.Models.DefaultCodex != "" {
				return cfg.Models.DefaultCodex
			}
		case tmux.AgentGemini:
			if cfg.Models.DefaultGemini != "" {
				return cfg.Models.DefaultGemini
			}
		case tmux.AgentAntigravity:
			if cfg.Models.DefaultAntigravity != "" {
				return cfg.Models.DefaultAntigravity
			}
		case tmux.AgentGrok:
			if cfg.Models.DefaultGrok != "" {
				return cfg.Models.DefaultGrok
			}
		case tmux.AgentOllama:
			if cfg.Models.DefaultOllama != "" {
				return cfg.Models.DefaultOllama
			}
		case tmux.AgentOpencode:
			if cfg.Models.DefaultOpencode != "" {
				return cfg.Models.DefaultOpencode
			}
		case tmux.AgentOmp:
			if cfg.Models.DefaultOmp != "" {
				return cfg.Models.DefaultOmp
			}
		case tmux.AgentPi:
			if cfg.Models.DefaultPi != "" {
				return cfg.Models.DefaultPi
			}
		}
	}
	// Fall back to compiled-in defaults from config.DefaultModels() so the
	// values stay in sync with the canonical defaults. (ntm#105)
	defaults := config.DefaultModels()
	switch agentType {
	case tmux.AgentClaude:
		if defaults.DefaultClaude != "" {
			return defaults.DefaultClaude
		}
		// Launch model delegated to Claude Code (ntm#334): estimate context
		// and cost against the Claude family rather than dropping them.
		return config.ClaudeEstimationModel
	case tmux.AgentCodex:
		return defaults.DefaultCodex
	case tmux.AgentGemini:
		return defaults.DefaultGemini
	case tmux.AgentAntigravity:
		return defaults.DefaultAntigravity
	case tmux.AgentGrok:
		return defaults.DefaultGrok
	case tmux.AgentOpencode:
		return defaults.DefaultOpencode
	case tmux.AgentOmp:
		return defaults.DefaultOmp
	case tmux.AgentPi:
		return defaults.DefaultPi
	case tmux.AgentOllama:
		return defaults.DefaultOllama
	default:
		return ""
	}
}

// paneLabel derives the display label for a pane via the canonical pane-title
// helper (internal/config/label.go, WS0-G6 single-definition contract).
func paneLabel(session string, pane tmux.Pane) string {
	return config.PaneDisplayLabel(session, pane.Title, pane.Index)
}

func renderProgressBar(percent float64, width int) string {
	if width <= 0 {
		return ""
	}
	if math.IsNaN(percent) || percent < 0 {
		percent = 0
	} else if math.IsInf(percent, 1) || percent > 100 {
		percent = 100
	}
	filled := int(percent / 100 * float64(width))
	if filled < 0 {
		filled = 0
	} else if filled > width {
		filled = width
	}
	empty := width - filled
	return "[" + strings.Repeat("=", filled) + strings.Repeat("-", empty) + "]"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// Monitor process detection lives in internal/resilience (shared with robot
// spawn); see resilience.IsMonitorAlive / resilience.MonitorProcessPattern.
