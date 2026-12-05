package robot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assign"
	assignmentstore "github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/state"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

// AssignOptions configures work assignment analysis
type AssignOptions struct {
	Session    string   // tmux session name
	ProjectDir string   // Explicit project directory for Beads reads
	Beads      []string // Specific bead IDs to assign (empty = all ready)
	Strategy   string   // simple, balanced, speed, quality, dependency
	// Retry an empty scored plan at half its score floor. This does not
	// treat thinking or other non-idle panes as eligible; that relaxation
	// belongs to --robot-route.
	Relax bool
	Store *state.Store `json:"-"`
}

// assignStrategyDefault is the strategy used when none is requested.
// "simple" is the honest name for the historical sequential pairing
// (next ready bead -> next idle agent); every other strategy routes
// through the real planner in internal/assign. Pinned by test: changing
// this default silently changes assignment output for users who never
// pass --strategy / --dist-strategy.
const assignStrategyDefault = "simple"

// assignStrategyNames lists the valid robot assignment strategies.
var assignStrategyNames = []string{"simple", "balanced", "speed", "quality", "dependency"}

// normalizeAssignStrategy lowercases the requested strategy and applies
// the pinned default when empty.
func normalizeAssignStrategy(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return assignStrategyDefault
	}
	return s
}

// isValidAssignStrategy reports whether s is a recognized strategy name.
func isValidAssignStrategy(s string) bool {
	for _, name := range assignStrategyNames {
		if s == name {
			return true
		}
	}
	return false
}

// AssignOutput is the structured output for --robot-assign
type AssignOutput struct {
	RobotResponse
	Session            string             `json:"session"`
	Strategy           string             `json:"strategy"`
	GeneratedAt        time.Time          `json:"generated_at"`
	Relaxed            bool               `json:"relaxed"`
	RelaxedConstraints []string           `json:"relaxed_constraints"`
	OriginalScore      float64            `json:"original_score"`
	RelaxedScore       float64            `json:"relaxed_score"`
	Recommendations    []AssignRecommend  `json:"recommendations"`
	BlockedBeads       []BlockedBead      `json:"blocked_beads"`
	IdleAgents         []string           `json:"idle_agents"`
	UnassignableBeads  []UnassignableBead `json:"unassignable_beads,omitempty"`
	Summary            AssignSummary      `json:"summary"`
	AgentHints         *AssignAgentHints  `json:"_agent_hints,omitempty"`
	// WorkSourceMismatch is the STALE_WORK_COORDINATION remediation receipt.
	WorkSourceMismatch *worksource.StaleError `json:"work_source_mismatch,omitempty"`
}

// AssignRecommend is a single assignment recommendation
type AssignRecommend struct {
	Relaxation *assign.ScoreRelaxation `json:"relaxation,omitempty"`
	PaneID     string                  `json:"pane_id"`     // Stable tmux pane identity (e.g., "%12")
	PaneTarget string                  `json:"pane_target"` // Explicit window.pane topology address
	AgentType  string                  `json:"agent_type"`  // claude, codex, gemini
	Model      string                  `json:"model,omitempty"`
	AssignBead string                  `json:"assign_bead"` // Bead ID to assign
	BeadTitle  string                  `json:"bead_title"`
	Priority   string                  `json:"priority"`   // P0-P4
	Confidence float64                 `json:"confidence"` // 0.0-1.0
	Reasoning  string                  `json:"reasoning"`
}

// BlockedBead represents a bead that can't be assigned due to dependencies
type BlockedBead struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	BlockedBy []string `json:"blocked_by"`
}

// UnassignableBead represents a bead that can't be assigned for other reasons
type UnassignableBead struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

// AssignSummary provides assignment statistics
type AssignSummary struct {
	TotalAgents       int `json:"total_agents"`
	IdleAgents        int `json:"idle_agents"`
	WorkingAgents     int `json:"working_agents"`
	ReadyBeads        int `json:"ready_beads"`
	BlockedBeads      int `json:"blocked_beads"`
	Recommendations   int `json:"recommendations"`
	UnassignableBeads int `json:"unassignable_beads"`
}

// AssignAgentHints provides actionable suggestions for AI agents
type AssignAgentHints struct {
	Summary           string   `json:"summary,omitempty"`
	SuggestedCommands []string `json:"suggested_commands,omitempty"`
	Warnings          []string `json:"warnings,omitempty"`
}

// AgentStrength returns the task type affinity score for an agent/task combination.
// This delegates to the assign package's capability matrix which supports
// configuration overrides and learned score adjustments.
func AgentStrength(agentType, taskType string) float64 {
	return assign.GetAgentScoreByString(agentType, taskType)
}

// DistributeRecommendation is a simplified recommendation for distribute mode
type DistributeRecommendation struct {
	Relaxation *assign.ScoreRelaxation `json:"relaxation,omitempty"`
	BeadID     string                  `json:"bead_id"`
	Title      string                  `json:"title"`
	PaneID     string                  `json:"pane_id"`
	PaneTarget string                  `json:"pane_target"`
	AgentType  string                  `json:"agent_type"`
	Reason     string                  `json:"reason"`
	Confidence float64                 `json:"confidence"` // planner confidence in this pairing (0.0-1.0)
}

// GetAssignRecommendations returns assignment recommendations for the distribute mode.
// This is a simplified version of PrintAssign that returns data instead of printing JSON.
func GetAssignRecommendations(ctx context.Context, opts AssignOptions) ([]DistributeRecommendation, error) {
	if ctx == nil {
		return nil, fmt.Errorf("assignment recommendation context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Session == "" {
		return nil, fmt.Errorf("session name is required")
	}

	exists, err := tmux.SessionExistsContext(ctx, opts.Session)
	if err != nil {
		return nil, fmt.Errorf("check assignment session %s: %w", opts.Session, err)
	}
	if !exists {
		return nil, fmt.Errorf("session '%s' not found", opts.Session)
	}

	// Normalize strategy
	strategy := normalizeAssignStrategy(opts.Strategy)
	if !isValidAssignStrategy(strategy) {
		return nil, fmt.Errorf("invalid strategy '%s' (valid: %s)", opts.Strategy, strings.Join(assignStrategyNames, ", "))
	}

	agents, idleAgentPanes, err := observeAssignAgents(ctx, opts.Session)
	if err != nil {
		return nil, err
	}
	idleAgentPanes, err = excludeDurablyOccupiedAssignAgents(opts.Session, idleAgentPanes)
	if err != nil {
		return nil, fmt.Errorf("exclude active assignment occupancy: %w", err)
	}

	if len(idleAgentPanes) == 0 && !opts.Relax {
		return nil, nil // No idle agents
	}

	projectDir, err := assignOptionsProjectDir(opts)
	if err != nil {
		return nil, err
	}
	assignableRecommendations, err := getAssignableActionableRecommendations(ctx, projectDir, 50)
	if err != nil {
		return nil, fmt.Errorf("read actionable Beads work: %w", err)
	}
	readyBeads := filterAssignableBeadPreviewsForProject(projectDir, assignableRecommendations, 0)

	if len(readyBeads) == 0 {
		return nil, nil // No ready work
	}

	// Filter to specific beads if requested
	if len(opts.Beads) > 0 {
		beadSet := make(map[string]bool)
		for _, b := range opts.Beads {
			beadSet[b] = true
		}
		var filtered []bv.BeadPreview
		for _, b := range readyBeads {
			if beadSet[b.ID] {
				filtered = append(filtered, b)
			}
		}
		readyBeads = filtered
	}

	// Assign --relax is the score floor inside planAssignments. Do not also
	// widen this pool to thinking agents; that would undo the eligibility gate.
	candidatePanes, _, _, _, _, err := resolveAssignCandidatePool(opts.Store, opts.Session, agents, idleAgentPanes, len(readyBeads), false)
	if err != nil {
		return nil, fmt.Errorf("resolve relaxed assignment pool: %w", err)
	}
	if len(candidatePanes) == 0 {
		return nil, nil
	}

	// Generate recommendations through the strategy planner, preserving the
	// dependency graph (unblocks) signal for the graph-aware strategies.
	recs := planAssignments(agents, readyBeads, unblocksIndex(assignableRecommendations), strategy, idleAgentPanes, opts.Relax, bv.LabelAgentTypesForProject(projectDir))

	// Convert to DistributeRecommendation format
	var result []DistributeRecommendation
	for _, rec := range recs {
		result = append(result, DistributeRecommendation{
			BeadID:     rec.AssignBead,
			Title:      rec.BeadTitle,
			PaneID:     rec.PaneID,
			PaneTarget: rec.PaneTarget,
			AgentType:  rec.AgentType,
			Reason:     rec.Reasoning,
			Confidence: rec.Confidence,
			Relaxation: rec.Relaxation,
		})
	}

	return result, nil
}

// unblocksIndex extracts the dependency-graph "unblocks" signal from triage
// recommendations, keyed by bead ID, for the graph-aware planner strategies.
func unblocksIndex(recommendations []bv.TriageRecommendation) map[string][]string {
	index := make(map[string][]string, len(recommendations))
	for _, recommendation := range recommendations {
		if len(recommendation.UnblocksIDs) > 0 {
			index[recommendation.ID] = recommendation.UnblocksIDs
		}
	}
	return index
}

// GetAssign generates work assignment recommendations and returns the result.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetAssign(ctx context.Context, opts AssignOptions) (*AssignOutput, error) {
	output := &AssignOutput{
		RobotResponse:      NewRobotResponse(true),
		Session:            opts.Session,
		RelaxedConstraints: make([]string, 0),
		Recommendations:    make([]AssignRecommend, 0),
		BlockedBeads:       make([]BlockedBead, 0),
		IdleAgents:         []string{},
	}
	if ctx == nil {
		return nil, fmt.Errorf("robot assignment context is required")
	}
	if err := ctx.Err(); err != nil {
		output.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Retry the command after cancellation")
		return output, nil
	}

	if opts.Session == "" {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session name is required"),
			ErrCodeInvalidFlag,
			"Provide session name: ntm --robot-assign=myproject",
		)
		return output, nil
	}

	// Normalize and validate strategy before shelling out to tmux
	strategy := normalizeAssignStrategy(opts.Strategy)
	if !isValidAssignStrategy(strategy) {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("invalid strategy '%s'", opts.Strategy),
			ErrCodeInvalidFlag,
			"Valid strategies: "+strings.Join(assignStrategyNames, ", "),
		)
		return output, nil
	}

	exists, err := tmux.SessionExistsContext(ctx, opts.Session)
	if err != nil {
		setAssignError(output, err, "Check tmux availability")
		return output, nil
	}
	if !exists {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("session '%s' not found", opts.Session),
			ErrCodeSessionNotFound,
			"Use 'ntm list' to see available sessions",
		)
		return output, nil
	}

	output.Strategy = strategy
	output.GeneratedAt = time.Now().UTC()

	agents, idleAgentPanes, err := observeAssignAgents(ctx, opts.Session)
	if err != nil {
		setAssignError(output, fmt.Errorf("failed to observe assignment candidates: %w", err), "Retry after pane state can be observed freshly and confidently")
		return output, nil
	}
	idleAgentPanes, err = excludeDurablyOccupiedAssignAgents(opts.Session, idleAgentPanes)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to exclude active assignment occupancy: %w", err),
			ErrCodeInternalError,
			"Repair or migrate the durable assignment ledger before distributing more work",
		)
		return output, nil
	}

	output.IdleAgents = idleAgentPanes

	projectDir, err := assignOptionsProjectDir(opts)
	if err != nil {
		output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, "Provide a readable project directory for Beads")
		return output, nil
	}
	actionable, err := bv.GetActionableRecommendationsContext(ctx, projectDir, 0)
	if err != nil {
		setAssignError(output, fmt.Errorf("read actionable Beads work: %w", err), "Ensure bv and br can verify the target project's actionable work and labels")
		return output, nil
	}
	inProgress, err := bv.GetInProgressListContext(ctx, projectDir, 50)
	if err != nil {
		setAssignError(output, fmt.Errorf("read in-progress Beads work: %w", err), "Ensure br can read the target project's Beads database")
		return output, nil
	}

	// Filter to specific beads if requested
	if len(opts.Beads) > 0 {
		beadSet := make(map[string]bool)
		for _, b := range opts.Beads {
			beadSet[b] = true
		}
		var filtered []bv.TriageRecommendation
		for _, recommendation := range actionable {
			if beadSet[recommendation.ID] {
				filtered = append(filtered, recommendation)
			}
		}
		actionable = filtered
	}
	assignable, unassignable := classifyAssignableRecommendationsForProject(projectDir, actionable, 50)
	readyBeads := filterAssignableBeadPreviewsForProject(projectDir, assignable, 0)
	routing := bv.LabelAgentTypesForProject(projectDir)
	readyBeads, unroutable := withoutUnroutableAssignBeads(readyBeads, idleAssignAgents(agents, idleAgentPanes), routing)
	unassignable = append(unassignable, unroutable...)

	// Assign --relax is the score floor inside planAssignments. Do not also
	// widen this pool to thinking agents; that would undo the eligibility gate.
	candidatePanes, relaxed, relaxedConstraints, origScore, relaxedScore, err := resolveAssignCandidatePool(
		opts.Store,
		opts.Session,
		agents,
		idleAgentPanes,
		len(readyBeads),
		false,
	)
	if err != nil {
		output.RobotResponse = NewErrorResponse(
			fmt.Errorf("failed to evaluate relaxed assignment routing: %w", err),
			ErrCodeInternalError,
			"Repair or migrate the durable assignment ledger before distributing more work",
		)
		return output, nil
	}
	output.Relaxed = relaxed
	output.RelaxedConstraints = relaxedConstraints
	output.OriginalScore = origScore
	output.RelaxedScore = relaxedScore

	// Build working agents set from in-progress beads
	workingAgents := len(agents) - len(idleAgentPanes)

	// Generate recommendations through the strategy planner, preserving the
	// dependency graph (unblocks) signal for the graph-aware strategies.
	recommendations := planAssignments(agents, readyBeads, unblocksIndex(assignable), strategy, idleAgentPanes, opts.Relax, routing)
	if recommendations == nil {
		recommendations = make([]AssignRecommend, 0)
	}
	output.Recommendations = recommendations
	unassignable = append(unassignable, unassignedBeadsBeyondRecommendations(readyBeads, recommendations, len(candidatePanes))...)
	output.UnassignableBeads = unassignable

	// Add blocked beads (beads with unmet dependencies)
	blockedBeads, err := bv.GetBlockedListContext(ctx, projectDir, 20)
	if err != nil {
		setAssignError(output, fmt.Errorf("read blocked Beads work: %w", err), "Ensure br can read the target project's Beads database")
		return output, nil
	}
	output.BlockedBeads, err = resolveAssignBlockedBeads(ctx, projectDir, blockedBeads, bv.GetBeadAssignmentDetailsContext)
	if err != nil {
		setAssignError(output, err, "Ensure br can read blocked-bead dependencies")
		return output, nil
	}

	// Build summary
	output.Summary = AssignSummary{
		TotalAgents:       len(agents),
		IdleAgents:        len(idleAgentPanes),
		WorkingAgents:     workingAgents,
		ReadyBeads:        len(readyBeads),
		BlockedBeads:      len(output.BlockedBeads),
		Recommendations:   len(recommendations),
		UnassignableBeads: len(output.UnassignableBeads),
	}

	// Generate agent hints
	output.AgentHints = generateAssignHints(opts.Session, recommendations, idleAgentPanes, readyBeads, inProgress)

	return output, nil
}

func resolveAssignBlockedBeads(
	ctx context.Context,
	projectDir string,
	previews []bv.BeadPreview,
	getDetails func(context.Context, string, string) (*bv.BeadAssignmentDetails, error),
) ([]BlockedBead, error) {
	blocked := make([]BlockedBead, 0, len(previews))
	for _, preview := range previews {
		details, err := getDetails(ctx, projectDir, preview.ID)
		if err != nil {
			return nil, fmt.Errorf("read blocked bead %s details: %w", preview.ID, err)
		}
		if details == nil {
			return nil, fmt.Errorf("read blocked bead %s details: empty response", preview.ID)
		}

		title := preview.Title
		if strings.TrimSpace(details.Title) != "" {
			title = details.Title
		}
		blocked = append(blocked, BlockedBead{
			ID:        preview.ID,
			Title:     title,
			BlockedBy: append([]string{}, details.BlockedBy...),
		})
	}
	return blocked, nil
}

// staleWorkHint is the remediation for ErrCodeStaleWorkCoordination. The code
// covers more than a mid-read change (an unreadable or invalid canonical JSONL,
// an opt-in ref or clean-checkout policy), so the hint defers to the error for
// the reason; ntm never runs br to repair the tracker for the caller.
const staleWorkHint = "The work source could not be verified as one revision; the error names why. Inspect the tracker and checkout, then retry. ntm does not repair Beads state on your behalf"

// staleWorkError reports whether err is a work-source mismatch, with the code
// and hint every assignment surface returns for one.
func staleWorkError(err error) (string, string, bool) {
	if errors.Is(err, worksource.ErrStale) {
		return ErrCodeStaleWorkCoordination, staleWorkHint, true
	}
	return "", "", false
}

// staleWorkReceipt is the remediation receipt of a work-source mismatch: the
// expected and observed JSONL digest and HEAD, as far as the source layer
// recorded them. Assignment surfaces report it as work_source_mismatch.
func staleWorkReceipt(err error) *worksource.StaleError {
	var receipt *worksource.StaleError
	if errors.As(err, &receipt) {
		return receipt
	}
	return nil
}

func setAssignError(output *AssignOutput, err error, hint string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		output.RobotResponse = NewErrorResponse(err, ErrCodeTimeout, "Retry the command after cancellation")
		return
	}
	if code, staleHint, ok := staleWorkError(err); ok {
		output.RobotResponse = NewErrorResponse(err, code, staleHint)
		output.WorkSourceMismatch = staleWorkReceipt(err)
		return
	}
	if assignmentDependencyMissing(err) {
		output.RobotResponse = NewErrorResponse(err, ErrCodeDependencyMissing, hint)
		return
	}
	output.RobotResponse = NewErrorResponse(err, ErrCodeInternalError, hint)
}

// PrintAssign handles the --robot-assign command.
// This is a thin wrapper around GetAssign() for CLI output.
func PrintAssign(ctx context.Context, opts AssignOptions) error {
	output, err := GetAssign(ctx, opts)
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot assign failed")
}

// assignAgentInfo holds agent data for assignment processing
type assignAgentInfo struct {
	paneID        string
	paneIndex     int
	paneTarget    string
	agentType     string
	model         string
	state         string
	rawOutput     string
	contextUsage  float64 // Fraction of context used, from the same fresh observation.
	relaxEligible bool
}

func observeAssignAgents(ctx context.Context, session string) ([]assignAgentInfo, []string, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("assignment observation context is required")
	}
	observation, err := newRobotSessionObserver(20).Observe(ctx, session)
	if err != nil {
		return nil, nil, fmt.Errorf("observe assignment session %s: %w", session, err)
	}
	return assignAgentsFromObservation(observation, time.Now())
}

func isRelaxEligibleAssignObservation(pane statuspkg.PaneObservation, agentType string, now time.Time) bool {
	if !statuspkg.DispatchObservationIsCurrent(pane.Current.ObservedAt, now) {
		return false
	}
	if pane.Current.Freshness != statuspkg.FreshnessFresh || pane.Current.Error != "" {
		return false
	}
	if pane.Current.Confidence < statuspkg.MinimumDispatchConfidence || pane.Current.Status.BackgroundJobCount > 0 {
		return false
	}
	stateStr := strings.ToLower(strings.TrimSpace(string(pane.Current.Status.State)))
	if stateStr == strings.ToLower(string(StateThinking)) {
		return true
	}
	if pane.Current.Status.State != statuspkg.StateWorking {
		return false
	}
	if strings.TrimSpace(pane.RawOutput) == "" {
		return false
	}
	activity, err := ClassifyPaneOutputActivity(pane.Pane.ID, agentType, pane.RawOutput)
	if err != nil || activity == nil {
		return false
	}
	return activity.State == StateThinking && !activity.RateLimited && !activity.UnsubmittedInput && !activity.QueuedMessages
}

func assignAgentsFromObservation(observation statuspkg.SessionObservation, now time.Time) ([]assignAgentInfo, []string, error) {
	if !statuspkg.DispatchObservationIsCurrent(observation.ObservedAt, now) {
		return nil, nil, fmt.Errorf("assignment observation for session %s is stale", observation.Session)
	}
	agents := make([]assignAgentInfo, 0, len(observation.Panes))
	idleAgentPanes := make([]string, 0, len(observation.Panes))
	for _, pane := range observation.Panes {
		agentType := strings.ToLower(strings.TrimSpace(pane.AgentType))
		if agentType == "user" || agentType == "unknown" || agentType == "" {
			continue
		}
		paneID := strings.TrimSpace(pane.Pane.ID)
		if paneID == "" {
			return nil, nil, fmt.Errorf("assignment observation for session %s has an agent without a stable pane ID", observation.Session)
		}
		isIdle := statuspkg.DispatchObservationIsCurrent(pane.Current.ObservedAt, now) && pane.SafeToDispatch()
		relaxEligible := !isIdle && isRelaxEligibleAssignObservation(pane, agentType, now)
		agents = append(agents, assignAgentInfo{
			paneID:        paneID,
			paneIndex:     pane.Pane.PaneIndex,
			paneTarget:    pane.Pane.Physical(),
			agentType:     agentType,
			model:         detectModel(agentType, pane.PaneName),
			state:         string(pane.Current.Status.State),
			rawOutput:     pane.RawOutput,
			contextUsage:  pane.Current.Status.ContextUsage / 100,
			relaxEligible: relaxEligible,
		})
		if isIdle {
			idleAgentPanes = append(idleAgentPanes, paneID)
		}
	}
	return agents, idleAgentPanes, nil
}

func resolveAssignCandidatePool(
	store *state.Store,
	session string,
	agents []assignAgentInfo,
	idleAgentPanes []string,
	needed int,
	relax bool,
) ([]string, bool, []string, float64, float64, error) {
	occupied := make(map[string]struct{})
	if relax {
		store, err := assignmentstore.LoadStoreStrict(session)
		if err != nil {
			return nil, false, make([]string, 0), 0, 0, err
		}
		for _, current := range store.ListActive() {
			if current == nil {
				continue
			}
			paneID, err := assignmentstore.CanonicalPaneIdentity(current)
			if err != nil {
				return nil, false, make([]string, 0), 0, 0, fmt.Errorf("active assignment %s: %w", current.BeadID, err)
			}
			occupied[paneID] = struct{}{}
		}
	}
	candidates, relaxed, constraints, origScore, relaxedScore := resolveAssignCandidatePoolWithOccupied(
		agents,
		idleAgentPanes,
		occupied,
		needed,
		relax,
	)
	if relax {
		selectedPaneID := ""
		if len(candidates) > 0 {
			selectedPaneID = candidates[0]
		}
		persistRelaxedRoutingDecision(
			store,
			session,
			"robot.assign",
			StrategyLeastLoaded,
			relaxed,
			constraints,
			origScore,
			relaxedScore,
			selectedPaneID,
		)
	}
	return candidates, relaxed, constraints, origScore, relaxedScore, nil
}

func resolveAssignCandidatePoolWithOccupied(
	agents []assignAgentInfo,
	idleAgentPanes []string,
	occupied map[string]struct{},
	needed int,
	relax bool,
) ([]string, bool, []string, float64, float64) {
	idleSet := make(map[string]bool, len(idleAgentPanes))
	for _, paneID := range idleAgentPanes {
		idleSet[paneID] = true
	}

	scored := make([]ScoredAgent, 0, len(agents))
	for _, agent := range agents {
		if idleSet[agent.paneID] {
			scored = append(scored, BuildRelaxableScoredAgent(agent.paneID, agent.paneIndex, agent.agentType, StateWaiting, false, ""))
			continue
		}
		if _, isOccupied := occupied[agent.paneID]; isOccupied {
			scored = append(scored, BuildRelaxableScoredAgent(agent.paneID, agent.paneIndex, agent.agentType, StateGenerating, true, "active_assignment"))
			continue
		}
		if agent.relaxEligible {
			scored = append(scored, BuildRelaxableScoredAgent(agent.paneID, agent.paneIndex, agent.agentType, StateThinking, true, "not_idle"))
			continue
		}
		scored = append(scored, BuildRelaxableScoredAgent(agent.paneID, agent.paneIndex, agent.agentType, StateGenerating, true, "not_idle"))
	}

	router := NewRouter()
	strictRes := router.Route(scored, StrategyLeastLoaded, RoutingContext{})
	origScore := strictRes.OriginalScore
	relaxedScore := origScore
	constraints := make([]string, 0)
	candidates := append([]string(nil), idleAgentPanes...)

	if !relax || needed <= len(candidates) {
		return candidates, false, constraints, origScore, relaxedScore
	}

	relaxed := false
	for len(candidates) < needed {
		relRes := router.RouteWithRelaxation(scored, StrategyLeastLoaded, RoutingContext{
			ExcludePaneIDs: candidates,
		})
		if relRes.Selected == nil {
			break
		}
		candidates = append(candidates, relRes.Selected.PaneID)
		if relRes.Relaxed && !relaxed {
			relaxed = true
			constraints = append([]string(nil), relRes.RelaxedConstraints...)
			relaxedScore = relRes.RelaxedScore
		}
	}

	return candidates, relaxed, constraints, origScore, relaxedScore
}

func assignOptionsProjectDir(opts AssignOptions) (string, error) {
	if projectDir := strings.TrimSpace(opts.ProjectDir); projectDir != "" {
		return projectDir, nil
	}
	projectDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve assignment project directory: %w", err)
	}
	return projectDir, nil
}

// getAssignableActionableRecommendations requests the uncapped actionable set
// so filtered-out high-ranked rows cannot starve eligible work below them,
// then applies the public recommendation limit after safety gates.
func getAssignableActionableRecommendations(ctx context.Context, projectDir string, limit int) ([]bv.TriageRecommendation, error) {
	recommendations, err := bv.GetActionableRecommendationsContext(ctx, projectDir, 0)
	if err != nil {
		return nil, err
	}
	return filterAssignableActionableRecommendationsForProject(projectDir, recommendations, limit), nil
}

func filterAssignableBeadPreviewsForProject(projectDir string, recommendations []bv.TriageRecommendation, limit int) []bv.BeadPreview {
	return filterAssignableBeadPreviewsWithGate(recommendations, limit, func(label string) bool {
		return bv.IsOperatorGatedLabelForProject(projectDir, label)
	})
}

func filterAssignableBeadPreviewsWithGate(recommendations []bv.TriageRecommendation, limit int, operatorGated func(string) bool) []bv.BeadPreview {
	assignable := filterAssignableActionableRecommendationsWithGate(recommendations, limit, operatorGated)
	previews := make([]bv.BeadPreview, 0, len(assignable))
	for _, recommendation := range assignable {
		previews = append(previews, bv.BeadPreview{
			ID:       recommendation.ID,
			Title:    recommendation.Title,
			Priority: fmt.Sprintf("P%d", recommendation.Priority),
			Type:     recommendation.Type,
			Labels:   append([]string(nil), recommendation.Labels...),
		})
	}
	return previews
}

func filterAssignableActionableRecommendationsForProject(projectDir string, recommendations []bv.TriageRecommendation, limit int) []bv.TriageRecommendation {
	return filterAssignableActionableRecommendationsWithGate(recommendations, limit, func(label string) bool {
		return bv.IsOperatorGatedLabelForProject(projectDir, label)
	})
}

func filterAssignableActionableRecommendationsWithGate(recommendations []bv.TriageRecommendation, limit int, operatorGated func(string) bool) []bv.TriageRecommendation {
	filtered, _ := classifyAssignableActionableRecommendationsWithGate(recommendations, limit, operatorGated)
	return filtered
}

func classifyAssignableRecommendationsForProject(projectDir string, recommendations []bv.TriageRecommendation, limit int) ([]bv.TriageRecommendation, []UnassignableBead) {
	return classifyAssignableActionableRecommendationsWithGate(recommendations, limit, func(label string) bool {
		return bv.IsOperatorGatedLabelForProject(projectDir, label)
	})
}

// unassignedBeadsBeyondRecommendations reports ready beads the planner left
// unassigned. The planner may skip earlier beads in favor of better graph or
// capability matches, so this is keyed by bead ID rather than by position.
// idleAgents is how many idle agents the planner had: when idle agents remain
// beyond the recommendation count, the honest reason is that the planner's
// confidence gate skipped the bead, not that no agent was available.
func unassignedBeadsBeyondRecommendations(readyBeads []bv.BeadPreview, recommendations []AssignRecommend, idleAgents int) []UnassignableBead {
	if len(recommendations) >= len(readyBeads) {
		return nil
	}
	assigned := make(map[string]struct{}, len(recommendations))
	for _, recommendation := range recommendations {
		assigned[recommendation.AssignBead] = struct{}{}
	}
	reason := "no idle agent available"
	if len(recommendations) < idleAgents {
		reason = "skipped by planner: no agent matched above the confidence threshold"
	}

	unassignable := make([]UnassignableBead, 0, len(readyBeads)-len(recommendations))
	for _, bead := range readyBeads {
		if _, ok := assigned[bead.ID]; ok {
			continue
		}
		unassignable = append(unassignable, UnassignableBead{ID: bead.ID, Title: bead.Title, Reason: reason})
	}
	return unassignable
}

func classifyAssignableActionableRecommendationsWithGate(recommendations []bv.TriageRecommendation, limit int, operatorGated func(string) bool) ([]bv.TriageRecommendation, []UnassignableBead) {
	filtered := make([]bv.TriageRecommendation, 0, len(recommendations))
	unassignable := make([]UnassignableBead, 0)
	seen := make(map[string]struct{}, len(recommendations))
	for _, recommendation := range recommendations {
		beadID := strings.TrimSpace(recommendation.ID)
		if beadID == "" {
			unassignable = append(unassignable, UnassignableBead{Title: strings.TrimSpace(recommendation.Title), Reason: "missing bead ID"})
			continue
		}
		if len(recommendation.BlockedBy) > 0 {
			unassignable = append(unassignable, UnassignableBead{ID: beadID, Title: strings.TrimSpace(recommendation.Title), Reason: "blocked by " + strings.Join(recommendation.BlockedBy, ", ")})
			continue
		}

		gatedLabel := ""
		for _, label := range recommendation.Labels {
			if operatorGated(label) {
				gatedLabel = strings.TrimSpace(label)
				break
			}
		}
		if gatedLabel != "" {
			unassignable = append(unassignable, UnassignableBead{ID: beadID, Title: strings.TrimSpace(recommendation.Title), Reason: "operator-gated label: " + gatedLabel})
			continue
		}

		status := strings.ToLower(strings.TrimSpace(recommendation.Status))
		if status != "open" && status != "ready" {
			unassignable = append(unassignable, UnassignableBead{ID: beadID, Title: strings.TrimSpace(recommendation.Title), Reason: "status is " + status})
			continue
		}
		if _, duplicate := seen[beadID]; duplicate {
			unassignable = append(unassignable, UnassignableBead{ID: beadID, Title: strings.TrimSpace(recommendation.Title), Reason: "duplicate recommendation"})
			continue
		}
		if limit > 0 && len(filtered) >= limit {
			unassignable = append(unassignable, UnassignableBead{ID: beadID, Title: strings.TrimSpace(recommendation.Title), Reason: "recommendation limit reached"})
			continue
		}
		seen[beadID] = struct{}{}

		recommendation.ID = beadID
		recommendation.Title = strings.TrimSpace(recommendation.Title)
		recommendation.Type = strings.TrimSpace(recommendation.Type)
		filtered = append(filtered, recommendation)
	}
	return filtered, unassignable
}

// loadAuthoritativeAssignmentPolicy strictly loads assignment policy for the
// project that owns the Beads data and installs its merged operator-gate
// vocabulary before any automated planning or dispatch.
func loadAuthoritativeAssignmentPolicy(projectDir, globalPath string, requireGlobal bool) (*config.Config, error) {
	globalPath = strings.TrimSpace(globalPath)
	if globalPath == "" {
		globalPath = config.DefaultPath()
	}
	effective, err := config.LoadAssignmentPolicyStrict(projectDir, globalPath, requireGlobal)
	if err != nil {
		return nil, fmt.Errorf("load assignment safety policy for %s: %w", strings.TrimSpace(projectDir), err)
	}
	if err := bv.ConfigureProjectOperatorGatedLabels(projectDir, effective.Assign.OperatorGatedLabels); err != nil {
		return nil, fmt.Errorf("register assignment safety policy for %s: %w", strings.TrimSpace(projectDir), err)
	}
	if err := bv.ConfigureProjectWorkSourcePolicy(projectDir, effective.Assign.WorkSource.Policy()); err != nil {
		return nil, fmt.Errorf("register work-source policy for %s: %w", strings.TrimSpace(projectDir), err)
	}
	// Keep the legacy process policy current for non-project-aware callers.
	bv.ConfigureOperatorGatedLabels(effective.Assign.OperatorGatedLabels)
	return effective, nil
}

func excludeDurablyOccupiedAssignAgents(session string, idleAgentPanes []string) ([]string, error) {
	store, err := assignmentstore.LoadStoreStrict(session)
	if err != nil {
		return nil, err
	}
	return filterDurablyOccupiedAssignAgents(idleAgentPanes, store.ListActive())
}

func filterDurablyOccupiedAssignAgents(idleAgentPanes []string, activeAssignments []*assignmentstore.Assignment) ([]string, error) {
	occupied := make(map[string]struct{}, len(activeAssignments))
	for _, current := range activeAssignments {
		if current == nil {
			continue
		}
		paneID, err := assignmentstore.CanonicalPaneIdentity(current)
		if err != nil {
			return nil, fmt.Errorf("active assignment %s: %w", current.BeadID, err)
		}
		occupied[paneID] = struct{}{}
	}
	available := make([]string, 0, len(idleAgentPanes))
	for _, paneID := range idleAgentPanes {
		if _, active := occupied[strings.TrimSpace(paneID)]; !active {
			available = append(available, paneID)
		}
	}
	return available, nil
}

// planAssignments routes assignment planning through the requested strategy.
// The "simple" strategy is the honest name for sequential pairing (next ready
// bead -> next idle agent, no scoring). Every other strategy runs the real
// planner in internal/assign, which scores agent/bead pairs against the
// capability matrix and, for "dependency", the bead graph's unblocks fan-out.
func planAssignments(agents []assignAgentInfo, beads []bv.BeadPreview, unblocks map[string][]string, strategy string, idleAgents []string, relax bool, routing assignmentstore.LabelAgentTypes) []AssignRecommend {
	idleAgentDetails := idleAssignAgents(agents, idleAgents)
	if normalizeAssignStrategy(strategy) == "simple" {
		return sequentialAssignments(idleAgentDetails, beads, routing)
	}
	return plannerAssignments(idleAgentDetails, beads, unblocks, strategy, relax, routing)
}

// idleAssignAgents returns the details of the idle panes, in observation order.
func idleAssignAgents(agents []assignAgentInfo, idleAgents []string) []assignAgentInfo {
	idleSet := make(map[string]bool, len(idleAgents))
	for _, a := range idleAgents {
		idleSet[a] = true
	}
	var idleAgentDetails []assignAgentInfo
	for _, a := range agents {
		if idleSet[a.paneID] {
			idleAgentDetails = append(idleAgentDetails, a)
		}
	}
	return idleAgentDetails
}

// withoutUnroutableAssignBeads sets aside beads whose `[assign]
// label_agent_types` labels allow none of the idle panes (ntm#415), reporting
// each with reason no_matching_agent_type and the rule that excluded it. The
// planners enforce the rule pair by pair; this only names beads that no idle
// pane may take.
func withoutUnroutableAssignBeads(beads []bv.BeadPreview, idleAgentDetails []assignAgentInfo, routing assignmentstore.LabelAgentTypes) ([]bv.BeadPreview, []UnassignableBead) {
	if len(routing) == 0 || len(idleAgentDetails) == 0 {
		return beads, nil
	}
	kept := make([]bv.BeadPreview, 0, len(beads))
	var unroutable []UnassignableBead
	for _, bead := range beads {
		requirement := routing.Requirement(bead.Labels)
		if !requirement.Constrained() || slices.ContainsFunc(idleAgentDetails, func(candidate assignAgentInfo) bool {
			return requirement.Allows(tmux.AgentType(candidate.agentType))
		}) {
			kept = append(kept, bead)
			continue
		}
		detail := requirement.Reason()
		if len(requirement.Allowed) > 0 {
			detail += "; no idle pane has that agent type"
		}
		unroutable = append(unroutable, UnassignableBead{
			ID: bead.ID, Title: bead.Title,
			Reason: assign.SkipReasonNoMatchingAgentType + ": " + detail,
		})
	}
	return kept, unroutable
}

// sequentialAssignments implements the "simple" strategy: pair beads with
// idle agents in order, with no strategy scoring. Confidence is the raw
// capability score for the pairing and the reasoning says exactly that.
// Each bead takes the first unused idle agent its routing labels allow, so
// without routing labels bead i pairs with agent i.
func sequentialAssignments(idleAgentDetails []assignAgentInfo, beads []bv.BeadPreview, routing assignmentstore.LabelAgentTypes) []AssignRecommend {
	recommendations := make([]AssignRecommend, 0)
	used := make([]bool, len(idleAgentDetails))
	for _, bead := range beads {
		if len(recommendations) >= len(idleAgentDetails) {
			break // Every idle agent has a bead
		}
		requirement := routing.Requirement(bead.Labels)
		chosen := -1
		for index, candidate := range idleAgentDetails {
			if !used[index] && requirement.Allows(tmux.AgentType(candidate.agentType)) {
				chosen = index
				break
			}
		}
		if chosen < 0 {
			continue
		}
		used[chosen] = true
		agent := idleAgentDetails[chosen]

		confidence := calculateConfidence(agent.agentType, bead)
		reasoning := generateReasoning(agent.agentType, bead)

		recommendations = append(recommendations, AssignRecommend{
			PaneID:     agent.paneID,
			PaneTarget: agent.paneTarget,
			AgentType:  agent.agentType,
			Model:      agent.model,
			AssignBead: bead.ID,
			BeadTitle:  bead.Title,
			Priority:   bead.Priority,
			Confidence: confidence,
			Reasoning:  reasoning,
		})
	}

	return recommendations
}

// plannerAssignments routes the graph-aware strategies through the real
// planner in internal/assign and adapts its output back to the robot
// envelope, keeping at most one bead per pane (the bulk-assign contract).
func plannerAssignments(idleAgentDetails []assignAgentInfo, beads []bv.BeadPreview, unblocks map[string][]string, strategy string, relax bool, routing assignmentstore.LabelAgentTypes) []AssignRecommend {
	if len(idleAgentDetails) == 0 || len(beads) == 0 {
		return []AssignRecommend{}
	}

	agentByID := make(map[string]assignAgentInfo, len(idleAgentDetails))
	planAgents := make([]assign.Agent, 0, len(idleAgentDetails))
	for _, a := range idleAgentDetails {
		agentByID[a.paneID] = a
		planAgents = append(planAgents, assign.Agent{
			ID:           a.paneID,
			AgentType:    assign.ParseAgentType(a.agentType),
			Model:        a.model,
			Idle:         true,
			ContextUsage: a.contextUsage,
		})
	}

	previewByID := make(map[string]bv.BeadPreview, len(beads))
	planBeads := make([]assign.Bead, 0, len(beads))
	for _, b := range beads {
		previewByID[b.ID] = b
		planBeads = append(planBeads, assign.Bead{
			ID:                 b.ID,
			Title:              b.Title,
			Priority:           parsePriority(b.Priority),
			TaskType:           planTaskType(b),
			UnblocksIDs:        unblocks[b.ID],
			Labels:             append([]string(nil), b.Labels...),
			RequiredAgentTypes: routing.Requirement(b.Labels),
		})
	}

	var planned []assign.Assignment
	if relax {
		planned = assign.NewMatcher().AssignTasksWithRelaxation(planBeads, planAgents, assign.ParseStrategy(strategy))
	} else {
		planned = assign.AssignTasksFunc(planBeads, planAgents, strategy)
	}

	recommendations := make([]AssignRecommend, 0, len(planned))
	usedAgents := make(map[string]struct{}, len(planAgents))
	usedBeads := make(map[string]struct{}, len(planBeads))
	for _, p := range planned {
		agent, ok := agentByID[p.Agent.ID]
		if !ok {
			continue
		}
		if _, taken := usedAgents[p.Agent.ID]; taken {
			continue // one recommendation per pane
		}
		if _, taken := usedBeads[p.Bead.ID]; taken {
			continue
		}
		usedAgents[p.Agent.ID] = struct{}{}
		usedBeads[p.Bead.ID] = struct{}{}

		priority := fmt.Sprintf("P%d", p.Bead.Priority)
		title := p.Bead.Title
		if preview, ok := previewByID[p.Bead.ID]; ok {
			priority = preview.Priority
			title = preview.Title
		}
		recommendations = append(recommendations, AssignRecommend{
			PaneID:     agent.paneID,
			PaneTarget: agent.paneTarget,
			AgentType:  agent.agentType,
			Model:      agent.model,
			AssignBead: p.Bead.ID,
			BeadTitle:  title,
			Priority:   priority,
			Confidence: p.Confidence,
			Reasoning:  p.Reason,
			Relaxation: p.Relaxation,
		})
	}

	return recommendations
}

// planTaskType resolves the capability-matrix task type for a bead. An
// explicit bead type wins unless it is the generic "task", in which case
// the title heuristics may find something more specific.
func planTaskType(bead bv.BeadPreview) assign.TaskType {
	if t := strings.ToLower(strings.TrimSpace(bead.Type)); t != "" && t != "task" {
		return assign.ParseTaskType(t)
	}
	return assign.ParseTaskType(inferTaskType(bead))
}

// calculateConfidence determines assignment confidence for the "simple"
// strategy: the raw capability score for the agent/task pairing.
func calculateConfidence(agentType string, bead bv.BeadPreview) float64 {
	return AgentStrength(agentType, inferTaskType(bead))
}

// inferTaskType attempts to determine task type from bead metadata
func inferTaskType(bead bv.BeadPreview) string {
	title := strings.ToLower(bead.Title)

	// Check for common keywords in priority order
	// Order matters! Check specific types before generic ones.
	type rule struct {
		typ string
		kws []string
	}

	rules := []rule{
		{"bug", []string{"bug", "fix", "broken", "error", "crash"}},
		{"testing", []string{"test", "spec", "coverage"}},
		{"documentation", []string{"doc", "readme", "comment", "documentation"}},
		{"refactor", []string{"refactor", "cleanup", "improve", "consolidate"}},
		{"analysis", []string{"analyze", "investigate", "research", "design"}},
		{"feature", []string{"feature", "implement", "add", "new"}},
	}

	for _, r := range rules {
		for _, kw := range r.kws {
			if strings.Contains(title, kw) {
				return r.typ
			}
		}
	}

	return "task" // Default
}

// parsePriority converts "P0"-"P4" to integer
func parsePriority(p string) int {
	if len(p) == 2 && p[0] == 'P' {
		if n := p[1] - '0'; n <= 4 { // n is byte (unsigned), so >= 0 is always true
			return int(n)
		}
	}
	return 2 // Default to P2
}

// generateReasoning creates an honest explanation for a "simple" strategy
// assignment: sequential pairing, annotated with match and priority context.
func generateReasoning(agentType string, bead bv.BeadPreview) string {
	taskType := inferTaskType(bead)
	priority := parsePriority(bead.Priority)

	var reasons []string

	// Add task-agent match reasoning
	strength := AgentStrength(agentType, taskType)
	if strength >= 0.8 {
		reasons = append(reasons, fmt.Sprintf("%s excels at %s tasks", agentType, taskType))
	}

	// Add priority reasoning
	switch priority {
	case 0:
		reasons = append(reasons, "critical priority")
	case 1:
		reasons = append(reasons, "high priority")
	}

	// Simple strategy is sequential and does not score pairings.
	reasons = append(reasons, "simple sequential pairing (next ready bead to next idle agent)")

	return strings.Join(reasons, "; ")
}

// generateAssignHints creates actionable hints for AI agents
func generateAssignHints(session string, recs []AssignRecommend, idleAgents []string, readyBeads []bv.BeadPreview, inProgress []bv.BeadInProgress) *AssignAgentHints {
	hints := &AssignAgentHints{}

	// Build summary
	if len(recs) == 0 && len(readyBeads) == 0 {
		hints.Summary = "No work available to assign"
	} else if len(recs) == 0 && len(idleAgents) == 0 {
		hints.Summary = fmt.Sprintf("%d beads ready but no idle agents available", len(readyBeads))
	} else if len(recs) > 0 {
		hints.Summary = fmt.Sprintf("%d assignments recommended for %d idle agents", len(recs), len(idleAgents))
	}

	// Generate suggested commands
	for _, rec := range recs {
		cmd := fmt.Sprintf("ntm --robot-bulk-assign=%s --allocation='{\"%s\":\"%s\"}'", session, rec.PaneTarget, rec.AssignBead)
		hints.SuggestedCommands = append(hints.SuggestedCommands, cmd)
	}

	// Add warnings
	if len(readyBeads) > len(idleAgents) {
		diff := len(readyBeads) - len(idleAgents)
		hints.Warnings = append(hints.Warnings,
			fmt.Sprintf("%d beads won't be assigned - not enough idle agents", diff))
	}

	if len(inProgress) > 0 {
		staleCount := 0
		for _, b := range inProgress {
			if time.Since(b.UpdatedAt) > 24*time.Hour {
				staleCount++
			}
		}
		if staleCount > 0 {
			hints.Warnings = append(hints.Warnings,
				fmt.Sprintf("%d in-progress beads are stale (>24h since update)", staleCount))
		}
	}

	return hints
}
