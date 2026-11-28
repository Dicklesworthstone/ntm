// Package robot provides machine-readable output for AI agents.
// rano_stats.go implements the --robot-rano-stats command.
package robot

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/integrations/rano"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

// RanoStatsOptions configures the --robot-rano-stats command.
type RanoStatsOptions struct {
	PaneSelectors []string // N, W.P, or %N selectors (takes precedence over legacy Panes)
	Panes         []int    // legacy bare pane indices to include (empty = all non-control panes)
	Window        string   // time window (e.g., 5m, 1h)
	Database      string   // rano observer database ([integrations.rano] sqlite_path); empty = rano's default
}

// RanoStatsOutput represents the response from --robot-rano-stats.
type RanoStatsOutput struct {
	RobotResponse
	Window             string                   `json:"window"`
	Query              RanoStatsQuery           `json:"query"`
	Panes              map[string]RanoPaneStats `json:"panes"`
	Total              RanoTotals               `json:"total"`
	Database           string                   `json:"database,omitempty"` // observer database the counts were read from
	Measurement        string                   `json:"measurement,omitempty"`
	Attribution        string                   `json:"attribution,omitempty"`
	UnavailableMetrics []string                 `json:"unavailable_metrics,omitempty"`
}

// RanoStatsQuery captures request parameters.
type RanoStatsQuery struct {
	PanesRequested []int    `json:"panes_requested,omitempty"`
	PaneSelectors  []string `json:"pane_selectors,omitempty"`
}

// RanoPaneStats aggregates a pane's recorded connection events. rano records
// socket connect/close events, not HTTP requests or transferred bytes.
type RanoPaneStats struct {
	PaneID          string                     `json:"pane_id,omitempty"`
	WindowIndex     int                        `json:"window_index"`
	Session         string                     `json:"session"`
	PaneIndex       int                        `json:"pane_index"`
	PaneTitle       string                     `json:"pane_title"`
	AgentType       string                     `json:"agent_type,omitempty"`
	NTMIndex        int                        `json:"ntm_index,omitempty"`
	PIDs            []int                      `json:"pids,omitempty"`
	ConnectionCount int                        `json:"connection_count"`
	LastConnection  string                     `json:"last_connection,omitempty"`
	Providers       map[string]RanoProviderAgg `json:"providers,omitempty"`
}

// RanoProviderAgg counts recorded connection opens by rano's provider tag.
type RanoProviderAgg struct {
	Connections int `json:"connections"`
}

// RanoTotals aggregates totals across all panes.
type RanoTotals struct {
	ConnectionCount int `json:"connection_count"`
}

type ranoStatsAdapter interface {
	GetAvailability(context.Context) (*tools.RanoAvailability, error)
	Database() (string, error)
	GetAllProcessStatsWithWindow(context.Context, string) ([]tools.RanoProcessStats, error)
}

type ranoStatsPIDMap interface {
	RefreshContext(context.Context) error
	GetPaneForPID(int) *rano.PaneIdentity
}

// GetRanoStats returns per-pane connection counts recorded by rano.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetRanoStats(opts RanoStatsOptions) (*RanoStatsOutput, error) {
	adapter := tools.NewRanoAdapter()
	adapter.SetDatabase(opts.Database)
	return getRanoStats(opts, adapter, rano.NewPIDMap(""), collectRanoTargetPanes)
}

func getRanoStats(opts RanoStatsOptions, adapter ranoStatsAdapter, pidMap ranoStatsPIDMap,
	collectTargets func(context.Context, []tmux.PaneSelector) (map[string]tmux.Pane, error),
) (*RanoStatsOutput, error) {
	query := buildRanoStatsQuery(opts)
	selectors, selErr := parseRanoStatsSelectors(opts)
	if selErr != nil {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(selErr, ErrCodeInvalidFlag, "Use comma-separated N, W.P, or %N pane selectors (e.g., --panes=1,2.0,%7)"),
			Window:        opts.Window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
		}, nil
	}

	window, err := normalizeRanoWindow(opts.Window)
	if err != nil {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(err, ErrCodeInvalidFlag, "Invalid --rano-window (use 5m, 1h, etc.)"),
			Window:        opts.Window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	availability, err := adapter.GetAvailability(ctx)
	if err != nil {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Failed to check rano availability"),
			Window:        window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
		}, nil
	}

	if availability == nil || !availability.Available {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("rano not installed"),
				ErrCodeDependencyMissing,
				"Install rano and ensure it is on PATH",
			),
			Window: window,
			Query:  query,
			Panes:  map[string]RanoPaneStats{},
		}, nil
	}
	if !availability.Compatible {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("rano version incompatible"),
				ErrCodeDependencyMissing,
				"Update rano to a compatible version",
			),
			Window: window,
			Query:  query,
			Panes:  map[string]RanoPaneStats{},
		}, nil
	}
	if !availability.Operational {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("rano status probe failed"),
				ErrCodeDependencyMissing,
				"Run rano status and check its database; same-user observation does not require CAP_NET_ADMIN",
			),
			Window: window,
			Query:  query,
			Panes:  map[string]RanoPaneStats{},
		}, nil
	}
	if !availability.CanReadProc {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("rano cannot read /proc"),
				ErrCodePermissionDenied,
				"Ensure /proc is accessible for PID mapping",
			),
			Window: window,
			Query:  query,
			Panes:  map[string]RanoPaneStats{},
		}, nil
	}

	// Build pane filter map (keys are pane identity strings).
	targets, err := collectTargets(ctx, selectors)
	if err != nil {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Failed to list tmux panes"),
			Window:        window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
		}, nil
	}

	// Build PID mapping across sessions for attribution.
	if err := pidMap.RefreshContext(ctx); err != nil {
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(err, ErrCodeInternalError, "Failed to refresh PID map"),
			Window:        window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
		}, nil
	}

	// The database is rano's monitor output; resolution failure leaves it unnamed.
	database, _ := adapter.Database()
	stats, err := adapter.GetAllProcessStatsWithWindow(ctx, window)
	if err != nil {
		code, hint := ErrCodeInternalError, "Failed to export rano's connection history"
		if errors.Is(err, tools.ErrRanoNoDatabase) {
			// Nothing recorded is not zero traffic: report the missing source.
			code = ErrCodeDependencyMissing
			hint = "Run rano's monitor (rano --sqlite PATH) and set [integrations.rano] sqlite_path to that PATH"
		}
		return &RanoStatsOutput{
			RobotResponse: NewErrorResponse(err, code, hint),
			Window:        window,
			Query:         query,
			Panes:         map[string]RanoPaneStats{},
			Database:      database,
		}, nil
	}

	panes, total := AggregateRanoStats(stats, func(pid int) *rano.PaneIdentity {
		return pidMap.GetPaneForPID(pid)
	}, func(identity *rano.PaneIdentity) bool {
		if identity == nil {
			return false
		}
		_, ok := targets[identity.String()]
		return ok
	})

	return &RanoStatsOutput{
		RobotResponse:      NewRobotResponse(true),
		Window:             window,
		Query:              query,
		Panes:              panes,
		Total:              total,
		Database:           database,
		Measurement:        "connection_events",
		Attribution:        "current_process_tree",
		UnavailableMetrics: []string{"http_requests", "bytes_in", "bytes_out"},
	}, nil
}

// PrintRanoStats handles the --robot-rano-stats command.
// This is a thin wrapper around GetRanoStats() for CLI output.
func PrintRanoStats(opts RanoStatsOptions) error {
	output, err := GetRanoStats(opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot rano stats failed")
}

func normalizeRanoWindow(window string) (string, error) {
	if window == "" {
		return "5m", nil
	}
	if _, err := tools.RanoWindowDuration(window); err != nil {
		return "", err
	}
	return window, nil
}

func buildRanoStatsQuery(opts RanoStatsOptions) RanoStatsQuery {
	if len(opts.PaneSelectors) > 0 {
		q := RanoStatsQuery{
			PaneSelectors: append([]string(nil), opts.PaneSelectors...),
		}
		numericOnly := make([]int, 0, len(opts.PaneSelectors))
		allNumeric := true
		for _, raw := range opts.PaneSelectors {
			parsed, err := tmux.ParsePaneSelector(raw)
			if err != nil || parsed.Kind != tmux.PaneSelectorPaneIndex {
				allNumeric = false
				break
			}
			numericOnly = append(numericOnly, parsed.Index)
		}
		if allNumeric {
			q.PanesRequested = numericOnly
		}
		return q
	}
	if len(opts.Panes) > 0 {
		return RanoStatsQuery{PanesRequested: append([]int(nil), opts.Panes...)}
	}
	return RanoStatsQuery{}
}

func parseRanoStatsSelectors(opts RanoStatsOptions) ([]tmux.PaneSelector, error) {
	if len(opts.PaneSelectors) > 0 {
		selectors := make([]tmux.PaneSelector, 0, len(opts.PaneSelectors))
		for _, raw := range opts.PaneSelectors {
			parsed, err := tmux.ParsePaneSelector(raw)
			if err != nil {
				return nil, err
			}
			selectors = append(selectors, parsed)
		}
		return selectors, nil
	}
	if len(opts.Panes) > 0 {
		selectors := make([]tmux.PaneSelector, 0, len(opts.Panes))
		for _, idx := range opts.Panes {
			if idx < 0 {
				return nil, fmt.Errorf("pane index must be non-negative, got %d", idx)
			}
			parsed, err := tmux.ParsePaneSelector(strconv.Itoa(idx))
			if err != nil {
				return nil, err
			}
			selectors = append(selectors, parsed)
		}
		return selectors, nil
	}
	return nil, nil
}

func ranoPaneMatchesSelectors(pane tmux.Pane, selectors []tmux.PaneSelector) bool {
	if len(selectors) == 0 {
		return true
	}
	for _, sel := range selectors {
		switch sel.Kind {
		case tmux.PaneSelectorID:
			if pane.ID == sel.PaneID {
				return true
			}
		case tmux.PaneSelectorWindowPane:
			if pane.WindowIndex == sel.WindowIndex && pane.Index == sel.PaneIndex {
				return true
			}
		case tmux.PaneSelectorPaneIndex:
			if pane.Index == sel.Index {
				return true
			}
		}
	}
	return false
}

func collectRanoTargetPanes(ctx context.Context, selectors []tmux.PaneSelector) (map[string]tmux.Pane, error) {
	sessions, err := tmux.ListSessionsContext(ctx)
	if err != nil {
		return nil, err
	}

	targets := make(map[string]tmux.Pane)
	for _, sess := range sessions {
		panes, err := tmux.GetPanesContext(ctx, sess.Name)
		if err != nil {
			return nil, err
		}
		for _, pane := range panes {
			// Index zero is an agent in --no-user-pane sessions. Roles, not
			// physical indices, decide whether this pane is a control/service.
			if !ranoAgentPane(pane) {
				continue
			}
			if !ranoPaneMatchesSelectors(pane, selectors) {
				continue
			}
			key := paneIdentityKey(pane, sess.Name)
			targets[key] = pane
		}
	}
	return targets, nil
}

func paneIdentityKey(pane tmux.Pane, session string) string {
	if pane.ID != "" {
		return pane.ID
	}
	if pane.Title != "" {
		return pane.Title
	}
	if pane.WindowIndex > 0 {
		return fmt.Sprintf("%s:%d.%d", session, pane.WindowIndex, pane.Index)
	}
	return fmt.Sprintf("%s:%d", session, pane.Index)
}

func ranoAgentPane(pane tmux.Pane) bool {
	return !pane.Dead && !pane.IsServicePane() && pane.Type != "" &&
		pane.Type != tmux.AgentUser && pane.Type != tmux.AgentUnknown
}

// AggregateRanoStats attributes per-process connection counts to panes (keyed
// by durable pane identity) using pidLookup, keeping only panes allowPane
// accepts. It is the single pane attribution shared by --robot-rano-stats and
// the dashboard network panel.
func AggregateRanoStats(
	stats []tools.RanoProcessStats,
	pidLookup func(int) *rano.PaneIdentity,
	allowPane func(*rano.PaneIdentity) bool,
) (map[string]RanoPaneStats, RanoTotals) {
	panes := make(map[string]RanoPaneStats)
	lastConnection := make(map[string]time.Time)
	total := RanoTotals{}

	for _, stat := range stats {
		identity := pidLookup(stat.PID)
		if identity == nil || !allowPane(identity) {
			continue
		}

		key := identity.String()
		pane, exists := panes[key]
		if !exists {
			pane = RanoPaneStats{
				PaneID:      identity.PaneID,
				WindowIndex: identity.WindowIndex,
				Session:     identity.Session,
				PaneIndex:   identity.PaneIndex,
				PaneTitle:   identity.PaneTitle,
				AgentType:   string(identity.AgentType),
				NTMIndex:    identity.NTMIndex,
			}
		}

		pane.PIDs = append(pane.PIDs, stat.PID)
		pane.ConnectionCount += stat.ConnectionCount
		if len(stat.Providers) > 0 {
			if pane.Providers == nil {
				pane.Providers = make(map[string]RanoProviderAgg)
			}
			for provider, count := range stat.Providers {
				agg := pane.Providers[provider]
				agg.Connections += count
				pane.Providers[provider] = agg
			}
		}
		if at, err := time.Parse(time.RFC3339Nano, stat.LastConnection); err == nil {
			if prev, ok := lastConnection[key]; !ok || at.After(prev) {
				lastConnection[key] = at
				pane.LastConnection = stat.LastConnection
			}
		}

		panes[key] = pane
	}

	// Normalize PID ordering for stable output and compute totals.
	keys := make([]string, 0, len(panes))
	for key := range panes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		pane := panes[key]
		sort.Ints(pane.PIDs)
		panes[key] = pane
		total.ConnectionCount += pane.ConnectionCount
	}

	return panes, total
}
