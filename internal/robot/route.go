// Package robot provides machine-readable output for AI agents and automation.
// route.go implements the --robot-route API for agent routing recommendations.
package robot

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// RoutingStateStore is the persistence port for per-session routing state
// (bd-ws1-truth-safety-l5ddi.10). *state.Store implements it. State is keyed
// by (session, filter key) so differently filtered candidate lists rotate
// independently (bd-88um4).
type RoutingStateStore interface {
	GetRoutingState(session, filterKey string) (*state.RoutingState, error)
	SaveRoutingState(*state.RoutingState) error
	// SaveRoutingStateIfUnchanged persists only while the stored row still
	// matches what this decision was routed from, reporting false when
	// another writer advanced it first. Stateful strategies need it because
	// selection is a read-modify-write spread across two store calls in
	// separate processes.
	SaveRoutingStateIfUnchanged(rs *state.RoutingState, expected *state.RoutingState) (bool, error)
	PurgeRoutingStateOlderThan(maxAge time.Duration) (int64, error)
}

// routingStateAttempts bounds the optimistic-concurrency retry. Contention is
// two operators (or two agents) dispatching to one session at the same instant,
// so a couple of attempts settles it; past that, taking the slightly unfair
// route beats spinning while the operator waits.
const routingStateAttempts = 3

// openRoutingStateStore opens (and migrates) the state DB for routing state.
// Best-effort: callers proceed without persistence when it fails. This is the
// SEND path's opener: it will write routing state, so migrating here is fine.
func openRoutingStateStore() (*state.Store, error) {
	store, err := state.Open("")
	if err != nil {
		return nil, err
	}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// openRoutingStateStoreReadOnly opens the state DB WITHOUT migrating, for the
// advisory route surface. 'ntm robot route' only READS routing state, and
// Migrate previously took the DB's exclusive write reservation (BEGIN
// IMMEDIATE) on every call — a polling swarm serialized on it, and past
// busy_timeout the open failed and routing silently degraded (bd-88um4). An
// unmigrated schema simply reads as "no routing history".
func openRoutingStateStoreReadOnly() (*state.Store, error) {
	return state.Open("")
}

// routingStateFilterKey derives the persistence key component for the filter
// set that shaped the candidate list. The rotation cursor is an index into
// the FILTERED list, so alternating sends with different --cc/--cod filters
// or --exclude sets must not share one cursor (bd-88um4). The empty key is
// the unfiltered path (and matches pre-021 legacy rows).
//
// The agent type is canonicalized through the SAME alias resolver the
// candidate filter uses (matchesAgentTypeFilter/ResolveAgentType): --type=cc,
// --type=claude, and the send path's canonical "claude" all shape the
// identical candidate list, so they must share one cursor rather than
// diverging into per-spelling rows.
func routingStateFilterKey(opts RouteOptions) string {
	agentType := strings.ToLower(strings.TrimSpace(opts.AgentType))
	if agentType == "" && len(opts.ExcludePanes) == 0 && len(opts.ExcludePaneIDs) == 0 && len(opts.ExcludePaneSelectors) == 0 {
		return ""
	}
	if agentType != "" {
		agentType = strings.ToLower(ResolveAgentType(agentType))
	}
	excludes := append([]int(nil), opts.ExcludePanes...)
	sort.Ints(excludes)
	excludes = slices.Compact(excludes)
	parts := make([]string, 0, len(excludes))
	for _, idx := range excludes {
		parts = append(parts, strconv.Itoa(idx))
	}
	key := "type=" + agentType + ";exclude=" + strings.Join(parts, ",")
	if len(opts.ExcludePaneIDs) > 0 {
		ids := append([]string(nil), opts.ExcludePaneIDs...)
		sort.Strings(ids)
		ids = slices.Compact(ids)
		key += ";exclude_ids=" + strings.Join(ids, ",")
	}
	if len(opts.ExcludePaneSelectors) > 0 {
		sels := append([]string(nil), opts.ExcludePaneSelectors...)
		sort.Strings(sels)
		sels = slices.Compact(sels)
		key += ";exclude_selectors=" + strings.Join(sels, ",")
	}
	return key
}

// routingStateTTL bounds how long a routing-state row can sit untouched
// before the send path purges it. Rows for dead sessions otherwise accumulate
// forever, and a recreated session with the same name inherits a stale
// last_agent/cursor (bd-88um4). Routing state is only a rotation hint; a week
// of inactivity means the history is worthless anyway.
const routingStateTTL = 7 * 24 * time.Hour

// routingStrategyIsStateful reports whether a strategy consumes/advances
// per-session routing history.
func routingStrategyIsStateful(strategy StrategyName) bool {
	switch strategy {
	case StrategySticky, StrategyRoundRobin, StrategyRoundRobinAvailable:
		return true
	}
	return false
}

// routeWithSessionState is the single routing entry used by both the route
// surface and the send path. It loads persisted per-session routing state
// (LastAgent + rotation cursor) into the routing context, routes, and — when
// persist is true (the send path) — advances the persisted state to the
// selected pane so sticky and round-robin are REAL across sequential CLI
// invocations (bd-ws1-truth-safety-l5ddi.10). Persistence is best-effort and
// never fails the routing decision.
func routeWithSessionState(agents []ScoredAgent, opts RouteOptions, store RoutingStateStore, persist bool) RoutingResult {
	router := NewRouter()
	filterKey := routingStateFilterKey(opts)

	baseCtx := RoutingContext{
		Prompt:         opts.Prompt,
		LastAgent:      opts.LastAgent,
		ExcludePanes:   opts.ExcludePanes,
		ExcludePaneIDs: opts.ExcludePaneIDs,
		ExplicitPane:   -1,
	}

	// Selection is a read-modify-write over the persisted cursor, so the load
	// and the guarded store have to be one attempt: if another process
	// advanced the cursor in between, this decision was made from a stale
	// cursor and must be recomputed, not dispatched (see
	// SaveRoutingStateIfUnchanged). A read-only or stateless route takes the
	// single pass below and never loops.
	var result RoutingResult
	for attempt := 1; ; attempt++ {
		ctx := baseCtx

		// The row is read whenever there is a store, even when the caller
		// supplied LastAgent and the decision will not be derived from it:
		// the guarded write below needs a baseline either way. Reading only
		// in the no-override case left that baseline nil, which turns the
		// write into an insert that the existing row rejects — so an explicit
		// --robot-route-last-agent stopped advancing the cursor at all and
		// reported contention that never happened.
		var observed *state.RoutingState
		if store != nil {
			rs, err := store.GetRoutingState(opts.Session, filterKey)
			switch {
			case err != nil:
				slog.Warn("[robot.route] cannot load persisted routing state", "session", opts.Session, "error", err)
			case rs != nil:
				observed = rs
				// An explicit LastAgent is an override: it wins over the
				// persisted one, and the stored cursor is not consulted.
				if ctx.LastAgent == "" {
					ctx.LastAgent = rs.LastAgent
					if rs.RotationCursor >= 0 {
						ctx.RotationCursor = rs.RotationCursor
						ctx.HasRotationCursor = true
					}
				}
			}
		}

		if opts.Relax {
			result = router.RouteWithRelaxation(agents, opts.Strategy, ctx)
		} else {
			result = router.Route(agents, opts.Strategy, ctx)
		}

		if !persist || store == nil || result.Selected == nil || !routingStrategyIsStateful(opts.Strategy) {
			return result
		}

		cursor := -1
		for i := range agents {
			if agents[i].PaneID == result.Selected.PaneID {
				cursor = i
				break
			}
		}
		rs := &state.RoutingState{
			SessionName:    opts.Session,
			FilterKey:      filterKey,
			LastAgent:      result.Selected.PaneID,
			RotationCursor: cursor,
		}

		stored, err := store.SaveRoutingStateIfUnchanged(rs, observed)
		switch {
		case err != nil:
			slog.Warn("[robot.route] cannot persist routing state",
				"session", opts.Session, "strategy", opts.Strategy, "error", err)
			return result
		case stored:
			slog.Info("[robot.route] routing state persisted",
				"session", opts.Session, "strategy", opts.Strategy,
				"pane_id", result.Selected.PaneID, "pane_index", result.Selected.PaneIndex,
				"rotation_cursor", cursor, "filter_key", filterKey)
			// Opportunistic TTL purge on the write path only: rows for dead
			// sessions must not accumulate forever (bd-88um4). Best-effort.
			if purged, err := store.PurgeRoutingStateOlderThan(routingStateTTL); err == nil && purged > 0 {
				slog.Debug("[robot.route] purged stale routing state rows", "purged", purged)
			}
			return result
		case attempt >= routingStateAttempts:
			// Give the caller the decision anyway: routing must not fail
			// because a peer is dispatching to the same session, and the
			// worst case is the fairness slip this guard usually prevents.
			slog.Warn("[robot.route] routing state contended; using the last selection",
				"session", opts.Session, "strategy", opts.Strategy, "attempts", attempt)
			return result
		default:
			slog.Debug("[robot.route] routing state changed under us; re-selecting",
				"session", opts.Session, "strategy", opts.Strategy, "attempt", attempt)
		}
	}
}

// RouteOptions configures the routing recommendation request.
type RouteOptions struct {
	Session              string         // Required: session name
	AgentType            string         // Optional: filter by agent type (claude/cc, codex/cod, gemini/gmi)
	Strategy             StrategyName   // Optional: routing strategy (default: least-loaded)
	ExcludePaneSelectors []string       // Optional: N, W.P, or %N pane selectors to exclude
	ExcludePanes         []int          // Optional: explicit pane indices to exclude
	ExcludePaneIDs       []string       // Optional: physical pane IDs excluded by automatic filters
	Prompt               string         // Optional: prompt for affinity matching
	LastAgent            string         // Optional: last used agent pane ID for sticky routing
	Config               *config.Config // Optional: loaded routing configuration
	NoPersist            bool           // Optional: preview only — never advance persisted routing state (e.g. send --dry-run)
	Relax                bool           // Optional: relax constraints (include THINKING agents) when primary routing finds none
	Store                *state.Store   `json:"-"` // Optional: explicit runtime projection store for relaxed routing ledger
}

// RouteOutput is the structured output for --robot-route.
type RouteOutput struct {
	RobotResponse                               // Embed standard response fields (success, timestamp, error)
	Session            string                   `json:"session"`
	Strategy           StrategyName             `json:"strategy"`
	Recommendation     *RouteRecommendation     `json:"recommendation,omitempty"`
	Candidates         []RouteCandidate         `json:"candidates"`
	Excluded           []RouteExcluded          `json:"excluded,omitempty"`
	FallbackUsed       bool                     `json:"fallback_used,omitempty"`
	Relaxed            bool                     `json:"relaxed"`
	RelaxedConstraints []string                 `json:"relaxed_constraints"`
	OriginalScore      float64                  `json:"original_score"`
	RelaxedScore       float64                  `json:"relaxed_score"`
	ReservationSummary *RouteReservationSummary `json:"reservation_summary,omitempty"`
	AgentHints         *RouteAgentHints         `json:"_agent_hints,omitempty"`
}

// RouteReservationSummary summarizes cached Agent Mail reservations when reservation affinity is active.
type RouteReservationSummary struct {
	TotalCached int      `json:"total_cached"`
	Active      int      `json:"active"`
	Holders     []string `json:"holders"`
	Patterns    []string `json:"patterns"`
}

// RouteRecommendation contains the recommended agent for routing.
type RouteRecommendation struct {
	PaneID         string  `json:"pane_id"`
	PaneIndex      int     `json:"pane_index"`
	AgentType      string  `json:"agent_type"`
	Score          float64 `json:"score"`
	Reason         string  `json:"reason"`
	ContextUsage   float64 `json:"context_usage"`
	ContextImputed bool    `json:"context_imputed,omitempty"`
	State          string  `json:"state"`
	// ReservationWarning names files in the routed message that other agents
	// hold live Agent Mail reservations for; absent when there are none or
	// reservations are not wired (affinity off).
	ReservationWarning *ReservationWarning `json:"reservation_warning,omitempty"`
}

// RouteCandidate represents an agent that was considered for routing.
type RouteCandidate struct {
	PaneID         string  `json:"pane_id"`
	PaneIndex      int     `json:"pane_index"`
	AgentType      string  `json:"agent_type"`
	Score          float64 `json:"score"`
	ContextUsage   float64 `json:"context_usage"`
	ContextImputed bool    `json:"context_imputed,omitempty"`
	State          string  `json:"state"`
	StateScore     float64 `json:"state_score"`
	RecencyScore   float64 `json:"recency_score"`
	// AffinityMatch is the fraction (0-1) of files named in the routed
	// message that this agent holds live Agent Mail reservations for;
	// absent when the agent holds none (or reservations are not wired).
	AffinityMatch float64 `json:"affinity_match,omitempty"`
}

// RouteExcluded represents an agent that was excluded from routing.
type RouteExcluded struct {
	PaneID    string `json:"pane_id"`
	PaneIndex int    `json:"pane_index"`
	AgentType string `json:"agent_type"`
	Reason    string `json:"reason"`
	State     string `json:"state,omitempty"`
}

// RouteAgentHints provides guidance for AI agents consuming route output.
type RouteAgentHints struct {
	Summary     string   `json:"summary"`
	SendCommand string   `json:"send_command,omitempty"`
	Suggestions []string `json:"suggestions,omitempty"`
}

// GetRoute executes the routing operation and returns the output data.
// Returns the output and exit code (0=success, 1=error).
func GetRoute(opts RouteOptions) (*RouteOutput, int) {
	output := &RouteOutput{
		Session:            opts.Session,
		Strategy:           opts.Strategy,
		Candidates:         []RouteCandidate{},
		Excluded:           []RouteExcluded{},
		RelaxedConstraints: make([]string, 0),
	}

	// Validate session
	if opts.Session == "" {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session name is required"),
			ErrCodeInvalidFlag,
			"Provide a session name: ntm --robot-route=mysession",
		)
		return output, 1
	}

	// Validate strategy
	if opts.Strategy == "" {
		opts.Strategy = StrategyLeastLoaded
	}
	output.Strategy = opts.Strategy

	if !IsValidStrategy(opts.Strategy) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("invalid strategy: %s", opts.Strategy),
			ErrCodeInvalidFlag,
			fmt.Sprintf("Valid strategies: %s", strings.Join(strategyNames(), ", ")),
		)
		return output, 1
	}
	if err := validateRoutePrompt(opts); err != nil {
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInvalidArgs,
			"Pass the message being routed: ntm --robot-route=SESSION --strategy=affinity --msg='...' (or --msg-file)",
		)
		return output, 1
	}
	parsedExcludeSelectors, err := parseRouteExcludeSelectors(opts.ExcludePaneSelectors)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			err,
			ErrCodeInvalidFlag,
			"Use comma-separated N, W.P, or %N pane selectors (e.g., --exclude=0,1.0,%7)",
		)
		return output, 1
	}

	// Check session exists
	if !tmux.SessionExists(opts.Session) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' not found", opts.Session),
			ErrCodeSessionNotFound,
			"Use 'ntm list' to see available sessions",
		)
		return output, 1
	}

	// Get all panes
	panes, err := tmux.GetPanes(opts.Session)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to get panes: %w", err),
			ErrCodeInternalError,
			"Check tmux session is running",
		)
		return output, 1
	}

	contextUsage := getContextUsageByPane(opts.Session)

	// Create scorer and score agents. Reservation affinity is wired
	// best-effort from Agent Mail when enabled or when the affinity strategy
	// asks for it (bd-ws2-wire-or-delete-ykmcz.3).
	scorer := NewAgentScorerFromConfig(opts.Config)
	scorer.wireReservationAffinity(opts.Config, opts.Session, opts.Strategy)
	output.ReservationSummary = summarizeRouteReservations(scorer.reservationCache)
	var agents []ScoredAgent
	allTopology := make([]ScoredAgent, 0, len(panes))

	for _, pane := range panes {
		allTopology = append(allTopology, ScoredAgent{
			PaneID:      pane.ID,
			WindowIndex: pane.WindowIndex,
			PaneIndex:   pane.Index,
		})
		agentType := routePaneAgentType(pane)
		if agentType == "" || agentType == "unknown" || agentType == "user" {
			continue
		}

		// Filter by agent type if specified
		if !matchesAgentTypeFilter(agentType, opts.AgentType) {
			continue
		}

		// Get activity state
		classifier := scorer.monitor.GetOrCreate(pane.ID)
		classifier.SetAgentType(agentType)
		classifier.setPaneDimensions(pane.Width, pane.Height)
		activity, err := classifier.Classify()
		if err != nil {
			// Add to excluded with error
			output.Excluded = append(output.Excluded, RouteExcluded{
				PaneID:    pane.ID,
				PaneIndex: pane.Index,
				AgentType: agentType,
				Reason:    fmt.Sprintf("failed to classify: %v", err),
			})
			continue
		}

		// Build scored agent from the activity classifier's authoritative state.
		agent := scoredAgentForRouting(pane, agentType, activity, contextUsage)

		// Check exclusion rules
		excluded, reason := excludeRouteAgent(scorer, &agent, pane, opts.Prompt)
		if excluded {
			agent.Excluded = true
			agent.ExcludeReason = reason
		}

		agents = append(agents, agent)
	}

	// Apply pane exclusions from options (resolving W.P / %N / N selectors against full live session topology).
	opts = resolveRouteExcludeOptions(opts, parsedExcludeSelectors, allTopology)
	if len(opts.ExcludePanes) > 0 || len(opts.ExcludePaneIDs) > 0 {
		agents = ExcludePanes(agents, opts.ExcludePanes, opts.ExcludePaneIDs)
	}
	scorer.scoreRoutingAgents(agents, opts.Prompt)

	// Build candidates and excluded lists
	for _, agent := range agents {
		if agent.Excluded {
			output.Excluded = append(output.Excluded, RouteExcluded{
				PaneID:    agent.PaneID,
				PaneIndex: agent.PaneIndex,
				AgentType: agent.AgentType,
				Reason:    agent.ExcludeReason,
				State:     string(agent.State),
			})
		} else {
			output.Candidates = append(output.Candidates, RouteCandidate{
				PaneID:         agent.PaneID,
				PaneIndex:      agent.PaneIndex,
				AgentType:      agent.AgentType,
				Score:          agent.Score,
				ContextUsage:   agent.ContextUsage,
				ContextImputed: agent.ContextImputed,
				State:          string(agent.State),
				StateScore:     agent.ScoreDetail.StateScore,
				RecencyScore:   agent.ScoreDetail.RecencyScore,
				AffinityMatch:  agent.ScoreDetail.AffinityMatch,
			})
		}
	}

	// Route with persisted per-session state loaded (advisory surface: the
	// state is read, not advanced — only real sends advance it). The
	// read-only opener skips Migrate so this path never takes the state DB's
	// exclusive write reservation (bd-88um4).
	var stateStore RoutingStateStore
	if store, err := openRoutingStateStoreReadOnly(); err == nil {
		defer store.Close()
		stateStore = store
	} else {
		slog.Warn("[robot.route] routing state store unavailable", "session", opts.Session, "error", err)
	}
	result := routeWithSessionState(agents, opts, stateStore, false)
	output.FallbackUsed = result.FallbackUsed
	output.Relaxed = result.Relaxed
	if len(result.RelaxedConstraints) > 0 {
		output.RelaxedConstraints = append([]string(nil), result.RelaxedConstraints...)
	}
	output.OriginalScore = result.OriginalScore
	output.RelaxedScore = result.RelaxedScore

	if result.Selected != nil {
		output.Recommendation = &RouteRecommendation{
			PaneID:             result.Selected.PaneID,
			PaneIndex:          result.Selected.PaneIndex,
			AgentType:          result.Selected.AgentType,
			Score:              result.Selected.Score,
			Reason:             result.Reason,
			ContextUsage:       result.Selected.ContextUsage,
			ContextImputed:     result.Selected.ContextImputed,
			State:              string(result.Selected.State),
			ReservationWarning: routeReservationWarning(scorer, opts.Prompt, result.Selected.PaneID),
		}
	}
	if opts.Relax && !opts.NoPersist {
		selectedPaneID := ""
		origScore := result.OriginalScore
		if result.Selected != nil {
			selectedPaneID = result.Selected.PaneID
			if !result.Relaxed && origScore == 0 {
				origScore = result.Selected.Score
			}
		}
		persistRelaxedRoutingDecision(
			opts.Store,
			opts.Session,
			"robot.route",
			opts.Strategy,
			result.Relaxed,
			result.RelaxedConstraints,
			origScore,
			result.RelaxedScore,
			selectedPaneID,
		)
	}

	// Add agent hints
	output.AgentHints = generateRouteHints(opts, *output)

	output.RobotResponse = NewRobotResponse(true)
	return output, 0
}

// PrintRoute outputs routing recommendation as JSON.
// Returns 0 on success, 1 on error.
func PrintRoute(opts RouteOptions) int {
	output, exitCode := GetRoute(opts)
	return printLegacyRobotOutput(output, output.RobotResponse, exitCode, "robot route failed")
}

// excludeRouteAgent applies the scorer's exclusion rules plus pane-level
// facts the scorer cannot see. A pane whose agent CLI has exited back to a
// bare shell is unroutable regardless of its classified activity state: the
// delivery layer refuses it outright (PANE_AGENT_DEAD), so recommending it
// would hand the caller a send that cannot succeed (bd-fresh-eyes-audit .8).
func excludeRouteAgent(scorer *AgentScorer, agent *ScoredAgent, pane tmux.Pane, prompt string) (bool, string) {
	// Evaluate non-relaxable pane and reservation blocks before soft scorer
	// exclusions (such as context usage) so RouteWithRelaxation cannot clear a
	// soft exclusion and route into a dead pane, bare shell, or reserved files.
	if pane.IsServicePane() {
		return true, excludeReasonServicePane
	}
	if pane.RotationToken != "" {
		return true, excludeReasonRotationPending
	}
	if reason := agentProcessBlock(pane, agent.AgentType); reason != "" {
		return true, reason
	}
	if excluded, reason := scorer.checkReservationExclusion(agent, prompt); excluded {
		return true, reason
	}
	if excluded, reason := scorer.checkExclusion(agent); excluded {
		return true, reason
	}
	return false, ""
}

func routePaneAgentType(pane tmux.Pane) string {
	if pane.IsServicePane() {
		return ""
	}
	if resolved := ResolveAgentType(string(pane.Type)); resolved != "" && resolved != "unknown" {
		return resolved
	}
	return detectAgentType(pane.Title)
}

// generateRouteHints creates helpful hints for AI agents.
func generateRouteHints(opts RouteOptions, output RouteOutput) *RouteAgentHints {
	hints := &RouteAgentHints{}

	if output.Recommendation != nil {
		rec := output.Recommendation
		hints.Summary = fmt.Sprintf("Route to %s (pane %s) with score %.1f - %s",
			rec.AgentType, rec.PaneID, rec.Score, rec.State)
		hints.SendCommand = fmt.Sprintf("ntm --robot-send=%s --panes=%s --msg='YOUR_MESSAGE'",
			opts.Session, rec.PaneID)
	} else if len(output.Candidates) == 0 {
		hints.Summary = "No agents available for routing"
		if len(output.Excluded) > 0 {
			hints.Suggestions = append(hints.Suggestions, "All agents are excluded - check exclusion reasons")
		} else {
			hints.Suggestions = append(hints.Suggestions, "No agents found in session - spawn agents first")
		}
	} else {
		hints.Summary = fmt.Sprintf("%d candidates available, but strategy returned no selection", len(output.Candidates))
	}

	if rec := output.Recommendation; rec != nil && rec.ReservationWarning != nil {
		hints.Suggestions = append(hints.Suggestions, fmt.Sprintf(
			"%s: %s reserved by %s - coordinate through Agent Mail before sending, or route to the holder",
			rec.ReservationWarning.Message, strings.Join(rec.ReservationWarning.Paths, ", "),
			strings.Join(rec.ReservationWarning.Holders, ", ")))
	}

	if output.FallbackUsed {
		if opts.Strategy == StrategyAffinity {
			hints.Suggestions = append(hints.Suggestions, "No available agent holds Agent Mail reservations for files named in the message - least-loaded fallback was used (affinity needs [agent_mail] enabled=true and a session agent registry)")
		} else {
			hints.Suggestions = append(hints.Suggestions, "Primary strategy failed - fallback was used")
		}
	}

	return hints
}

// validateRoutePrompt rejects an affinity route without the message being
// routed. Affinity matches the files a message names against Agent Mail
// reservations, so with no message it could only ever fall back to
// least-loaded — a request that cannot mean what it says fails instead of
// quietly answering a different question.
func validateRoutePrompt(opts RouteOptions) error {
	if opts.Strategy == StrategyAffinity && strings.TrimSpace(opts.Prompt) == "" {
		return fmt.Errorf("strategy %q needs the message being routed: it matches the files the message names against Agent Mail reservations", StrategyAffinity)
	}
	return nil
}

// strategyNames returns list of valid strategy names as strings.
func strategyNames() []string {
	names := GetStrategyNames()
	result := make([]string, len(names))
	for i, n := range names {
		result[i] = string(n)
	}
	return result
}

func parseRouteExcludeSelectors(raw []string) ([]tmux.PaneSelector, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	parsed := make([]tmux.PaneSelector, 0, len(raw))
	for _, s := range raw {
		sel, err := tmux.ParsePaneSelector(s)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, sel)
	}
	return parsed, nil
}

func resolveRouteExcludeOptions(opts RouteOptions, parsed []tmux.PaneSelector, agents []ScoredAgent) RouteOptions {
	if len(parsed) == 0 {
		return opts
	}
	resolved := opts
	resolved.ExcludePanes = append([]int(nil), opts.ExcludePanes...)
	resolved.ExcludePaneIDs = append([]string(nil), opts.ExcludePaneIDs...)
	resolved.ExcludePaneSelectors = nil

	seenIndices := make(map[int]struct{}, len(resolved.ExcludePanes))
	for _, idx := range resolved.ExcludePanes {
		seenIndices[idx] = struct{}{}
	}
	seenIDs := make(map[string]struct{}, len(resolved.ExcludePaneIDs))
	for _, id := range resolved.ExcludePaneIDs {
		seenIDs[id] = struct{}{}
	}
	seenUnmatched := make(map[string]struct{})
	var unmatched []string
	for _, sel := range parsed {
		switch sel.Kind {
		case tmux.PaneSelectorID:
			if _, ok := seenIDs[sel.PaneID]; !ok {
				seenIDs[sel.PaneID] = struct{}{}
				resolved.ExcludePaneIDs = append(resolved.ExcludePaneIDs, sel.PaneID)
			}
		case tmux.PaneSelectorWindowPane:
			matchedAny := false
			for _, a := range agents {
				if a.WindowIndex == sel.WindowIndex && a.PaneIndex == sel.PaneIndex && a.PaneID != "" {
					matchedAny = true
					if _, ok := seenIDs[a.PaneID]; !ok {
						seenIDs[a.PaneID] = struct{}{}
						resolved.ExcludePaneIDs = append(resolved.ExcludePaneIDs, a.PaneID)
					}
				}
			}
			if !matchedAny {
				if _, ok := seenUnmatched[sel.Raw]; !ok {
					seenUnmatched[sel.Raw] = struct{}{}
					unmatched = append(unmatched, sel.Raw)
				}
			}
		case tmux.PaneSelectorPaneIndex:
			if _, ok := seenIndices[sel.Index]; !ok {
				seenIndices[sel.Index] = struct{}{}
				resolved.ExcludePanes = append(resolved.ExcludePanes, sel.Index)
			}
		}
	}
	if len(unmatched) > 0 {
		resolved.ExcludePaneSelectors = unmatched
	}
	return resolved
}

// GetRouteRecommendation returns the routing recommendation without JSON output.
// This is used by the send command for smart routing integration.
func GetRouteRecommendation(opts RouteOptions) (*RouteRecommendation, error) {
	// Validate session
	if opts.Session == "" {
		return nil, fmt.Errorf("session name is required")
	}

	// Validate strategy
	if opts.Strategy == "" {
		opts.Strategy = StrategyLeastLoaded
	}
	if !IsValidStrategy(opts.Strategy) {
		return nil, fmt.Errorf("invalid strategy: %s", opts.Strategy)
	}
	if err := validateRoutePrompt(opts); err != nil {
		return nil, err
	}
	parsedExcludeSelectors, err := parseRouteExcludeSelectors(opts.ExcludePaneSelectors)
	if err != nil {
		return nil, err
	}

	// Check session exists
	if !tmux.SessionExists(opts.Session) {
		return nil, fmt.Errorf("session '%s' not found", opts.Session)
	}

	// Create scorer and score agents with context-bounded reservation refresh.
	// Reservation affinity is wired best-effort from Agent Mail when enabled or
	// when the affinity strategy asks for it (bd-ws2-wire-or-delete-ykmcz.3) —
	// this is the send path, so the signal influences real dispatch.
	scorer := NewAgentScorerFromConfig(opts.Config)
	scorer.wireReservationAffinity(opts.Config, opts.Session, opts.Strategy)

	ctx, cancel := context.WithTimeout(context.Background(), reservationAffinityRefreshTimeout)
	defer cancel()
	scoredAll, err := scorer.ScoreAgentsWithContext(ctx, opts.Session, opts.Prompt)
	if err != nil {
		return nil, fmt.Errorf("failed to get panes: %w", err)
	}

	agents := make([]ScoredAgent, 0, len(scoredAll))
	for _, agent := range scoredAll {
		if matchesAgentTypeFilter(agent.AgentType, opts.AgentType) {
			agents = append(agents, agent)
		}
	}

	// Apply pane exclusions from options (resolving W.P / %N / N selectors against full session topology).
	opts = resolveRouteExcludeOptions(opts, parsedExcludeSelectors, scoredAll)
	if len(opts.ExcludePanes) > 0 || len(opts.ExcludePaneIDs) > 0 {
		agents = ExcludePanes(agents, opts.ExcludePanes, opts.ExcludePaneIDs)
	}
	scorer.scoreRoutingAgents(agents, opts.Prompt)

	// Route with persisted per-session state, ADVANCING it on selection: this
	// is the send path, so sticky and round-robin must be real across
	// sequential CLI invocations (bd-ws1-truth-safety-l5ddi.10).
	var stateStore RoutingStateStore
	if store, err := openRoutingStateStore(); err == nil {
		defer store.Close()
		stateStore = store
	} else {
		slog.Warn("[robot.route] routing state store unavailable", "session", opts.Session, "error", err)
	}
	result := routeWithSessionState(agents, opts, stateStore, !opts.NoPersist)
	if opts.Relax && !opts.NoPersist {
		selectedPaneID := ""
		origScore := result.OriginalScore
		if result.Selected != nil {
			selectedPaneID = result.Selected.PaneID
			if !result.Relaxed && origScore == 0 {
				origScore = result.Selected.Score
			}
		}
		persistRelaxedRoutingDecision(
			opts.Store,
			opts.Session,
			"robot.send_route",
			opts.Strategy,
			result.Relaxed,
			result.RelaxedConstraints,
			origScore,
			result.RelaxedScore,
			selectedPaneID,
		)
	}
	if result.Selected == nil {
		return nil, nil // No agent available
	}

	return &RouteRecommendation{
		PaneID:             result.Selected.PaneID,
		PaneIndex:          result.Selected.PaneIndex,
		AgentType:          result.Selected.AgentType,
		Score:              result.Selected.Score,
		Reason:             result.Reason,
		ContextUsage:       result.Selected.ContextUsage,
		ContextImputed:     result.Selected.ContextImputed,
		State:              string(result.Selected.State),
		ReservationWarning: routeReservationWarning(scorer, opts.Prompt, result.Selected.PaneID),
	}, nil
}

// routeReservationWarning reports Agent Mail reservations that other agents
// hold on files the routed message names, so a caller sees that the pick
// would edit someone else's reserved files. It is nil when the selected
// agent is the only holder, and whenever the reservation cache was not wired
// (wireReservationAffinity: affinity enabled or the affinity strategy).
func routeReservationWarning(scorer *AgentScorer, prompt, paneID string) *ReservationWarning {
	w := scorer.CheckReservationWarning(prompt, paneID)
	if w == nil || (w.SelectedHas && len(w.Holders) == 1) {
		return nil
	}
	sort.Strings(w.Holders) // collected from a map
	return w
}

func summarizeRouteReservations(cache *ReservationCache) *RouteReservationSummary {
	if cache == nil {
		return nil
	}
	all := cache.GetAllReservations()
	now := time.Now()
	holdersSet := make(map[string]struct{})
	patternsSet := make(map[string]struct{})
	active := 0
	for _, r := range all {
		// The routing cache's liveness rule: no expiry is active.
		if !r.ActiveAt(now) {
			continue
		}
		active++
		if r.AgentName != "" {
			holdersSet[r.AgentName] = struct{}{}
		}
		if r.PathPattern != "" {
			patternsSet[r.PathPattern] = struct{}{}
		}
	}
	holders := make([]string, 0, len(holdersSet))
	for h := range holdersSet {
		holders = append(holders, h)
	}
	sort.Strings(holders)
	patterns := make([]string, 0, len(patternsSet))
	for p := range patternsSet {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns)
	return &RouteReservationSummary{
		TotalCached: len(all),
		Active:      active,
		Holders:     holders,
		Patterns:    patterns,
	}
}

func roundLedgerMetric(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10000) / 10000
}

func clampUnitLoss(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 1
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return roundLedgerMetric(v)
}

// persistRelaxedRoutingDecision writes an assign_relax AuditDecision with a
// Graveyard §0.19 EvidenceLedger into audit_decision_log so relaxed routing and
// assignment decisions are explainable via --robot-policy-decisions and
// GET /api/v1/policy/decisions.
func persistRelaxedRoutingDecision(
	store *state.Store,
	session string,
	component string,
	strategy StrategyName,
	relaxed bool,
	relaxedConstraints []string,
	origScore float64,
	relaxedScore float64,
	selectedPaneID string,
) {
	if store == nil {
		opened, err := openRoutingStateStore()
		if err != nil {
			slog.Debug("[robot.route] cannot open state store for assign_relax ledger", "session", session, "error", err)
			return
		}
		defer opened.Close()
		store = opened
	}

	var (
		action         string
		expectedLoss   map[string]float64
		chosenLoss     float64
		fallbackActive bool
		fallbackReason string
	)

	switch {
	case relaxed:
		action = "relax"
		relaxLoss := clampUnitLoss(1.0 - (relaxedScore / 100.0))
		expectedLoss = map[string]float64{
			"strict":   1.0,
			"relax":    relaxLoss,
			"withhold": 0.65,
		}
		chosenLoss = relaxLoss
		fallbackActive = true
		fallbackReason = strings.Join(relaxedConstraints, ",")
	case selectedPaneID != "":
		action = "strict"
		strictLoss := clampUnitLoss(1.0 - (origScore / 100.0))
		expectedLoss = map[string]float64{
			"strict":   strictLoss,
			"relax":    clampUnitLoss(strictLoss + 0.15),
			"withhold": 0.65,
		}
		chosenLoss = strictLoss
		fallbackActive = false
	default:
		action = "withhold"
		expectedLoss = map[string]float64{
			"strict":   1.0,
			"relax":    1.0,
			"withhold": 0.25,
		}
		chosenLoss = 0.25
		fallbackActive = true
		fallbackReason = "no_relax_eligible_candidates"
	}

	minLoss := chosenLoss
	for _, loss := range expectedLoss {
		if loss < minLoss {
			minLoss = loss
		}
	}
	regret := make(map[string]float64, len(expectedLoss))
	for act, loss := range expectedLoss {
		regret[act] = roundLedgerMetric(math.Max(0, loss-minLoss))
	}
	calibration := clampUnitLoss(1.0 - minLoss)

	decisionID := fmt.Sprintf("relax-%s-%d", strings.TrimSpace(session), time.Now().UTC().UnixNano())
	ledger := &state.EvidenceLedger{
		SchemaVersion:        "evidence_ledger.v1",
		TraceID:              session,
		DecisionID:           decisionID,
		Component:            component,
		Action:               action,
		ExpectedLossByAction: expectedLoss,
		ChosenExpectedLoss:   roundLedgerMetric(chosenLoss),
		RegretByAction:       regret,
		CalibrationScore:     calibration,
		FallbackActive:       fallbackActive,
		FallbackReason:       fallbackReason,
		TopFeatures: map[string]float64{
			"original_score":            roundLedgerMetric(origScore),
			"relaxed_score":             roundLedgerMetric(relaxedScore),
			"relaxed_constraints_count": float64(len(relaxedConstraints)),
		},
	}

	reason := fmt.Sprintf("action=%s strategy=%s pane=%s orig_score=%.2f relaxed_score=%.2f",
		action, strategy, selectedPaneID, origScore, relaxedScore)
	if fallbackReason != "" {
		reason += " (" + fallbackReason + ")"
	}
	if _, err := store.RecordAuditDecision(&state.AuditDecision{
		DecisionType: "assign_relax",
		DecisionAt:   time.Now().UTC(),
		ActorType:    "policy",
		ActorID:      component,
		EntityType:   "session",
		EntityID:     session,
		Reason:       reason,
		Evidence:     ledger,
	}); err != nil {
		slog.Warn("[robot.route] failed to record assign_relax decision", "session", session, "error", err)
	}
}
