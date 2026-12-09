package assign

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Strategy represents work assignment strategies.
type Strategy string

const (
	// StrategyBalanced spreads work evenly across agents.
	StrategyBalanced Strategy = "balanced"
	// StrategySpeed assigns to any available agent quickly.
	StrategySpeed Strategy = "speed"
	// StrategyQuality optimizes capability scores across the priority-ordered batch.
	StrategyQuality Strategy = "quality"
	// StrategyDependency prioritizes blockers and dependency chains.
	StrategyDependency Strategy = "dependency"
	// StrategyRoundRobin distributes work evenly across agents in round-robin fashion.
	StrategyRoundRobin Strategy = "round-robin"
)

// ParseStrategy converts a string to Strategy with validation.
func ParseStrategy(s string) Strategy {
	switch strings.ToLower(s) {
	case "balanced":
		return StrategyBalanced
	case "speed":
		return StrategySpeed
	case "quality":
		return StrategyQuality
	case "dependency":
		return StrategyDependency
	case "round-robin", "roundrobin", "rr":
		return StrategyRoundRobin
	default:
		return StrategyBalanced // Default
	}
}

// Bead represents a work item to be assigned.
type Bead struct {
	ID          string   // Unique identifier (e.g., "bd-1tv6")
	Title       string   // Human-readable title
	Priority    int      // 0-4 (P0 = critical, P4 = low)
	TaskType    TaskType // Inferred or explicit task type
	UnblocksIDs []string // IDs of items this unblocks when completed
	Labels      []string // Additional labels/tags
	// RequiredAgentTypes is the `[assign] label_agent_types` requirement
	// (ntm#415). Every strategy skips agents it does not allow, whatever
	// their score or the relaxation in force.
	RequiredAgentTypes assignment.AgentTypeRequirement
}

// Agent represents an available worker agent.
type Agent struct {
	ID           string         // Unique identifier (pane ID or name)
	AgentType    tmux.AgentType // cc, cod, gmi
	Model        string         // Specific model if known
	ContextUsage float64        // 0.0-1.0 (how much context is used)
	Idle         bool           // Whether agent is idle and available
	CurrentTask  string         // ID of current task if not idle
	Assignments  int            // Number of tasks already assigned this session
	// ContextImputed marks a ContextUsage the agent never reported, filled in
	// by PlanContextUsages. It is scored, but not held to MaxContextUsage.
	ContextImputed bool
}

// Assignment represents a recommended bead-to-agent assignment.
type Assignment struct {
	Bead       Bead             `json:"bead"`
	Agent      Agent            `json:"agent"`
	Score      float64          `json:"score"`      // Combined score (0.0-1.0)
	Reason     string           `json:"reason"`     // Human-readable explanation
	Confidence float64          `json:"confidence"` // Confidence in this assignment (0.0-1.0)
	Relaxation *ScoreRelaxation `json:"relaxation,omitempty"`
}

// ScoreRelaxation records an explicit opt-in lowering of a preference floor.
// Scores themselves do not change, and availability and safety constraints
// remain in force. Keeping both values makes that distinction machine-readable.
type ScoreRelaxation struct {
	RelaxedConstraints []string `json:"relaxed_constraints"`
	OriginalScore      float64  `json:"original_score"`
	RelaxedScore       float64  `json:"relaxed_score"`
	OriginalThreshold  float64  `json:"original_threshold"`
	RelaxedThreshold   float64  `json:"relaxed_threshold"`
}

func scoreRelaxation(score, threshold float64) *ScoreRelaxation {
	return &ScoreRelaxation{
		RelaxedConstraints: []string{"minimum_assignment_score"},
		OriginalScore:      score, RelaxedScore: score,
		OriginalThreshold: threshold, RelaxedThreshold: threshold / 2,
	}
}

// MatcherConfig configures the assignment algorithm.
type MatcherConfig struct {
	MaxContextUsage float64 // Maximum context usage to consider agent available (default: 0.9)
	MinConfidence   float64 // Minimum confidence to include in results (default: 0.3)
}

// DefaultMatcherConfig returns sensible defaults.
func DefaultMatcherConfig() MatcherConfig {
	return MatcherConfig{
		MaxContextUsage: 0.9,
		MinConfidence:   0.3,
	}
}

// Matcher performs bead-to-agent assignment.
type Matcher struct {
	matrix *CapabilityMatrix
	config MatcherConfig
}

// NewMatcher creates a new Matcher with the global capability matrix.
func NewMatcher() *Matcher {
	return &Matcher{
		matrix: GlobalMatrix(),
		config: DefaultMatcherConfig(),
	}
}

// AssignTasks matches beads to agents based on the specified strategy.
// Returns assignments in priority order (dependency ties prefer more unblocks).
func (m *Matcher) AssignTasks(beads []Bead, agents []Agent, strategy Strategy) []Assignment {
	if len(beads) == 0 || len(agents) == 0 {
		return nil
	}

	// Filter to available agents
	available := m.filterAvailableAgents(agents)
	if len(available) == 0 {
		return nil
	}

	// Sort beads by priority (P0 first) for consistent processing
	sortedBeads := make([]Bead, len(beads))
	copy(sortedBeads, beads)
	sort.SliceStable(sortedBeads, func(i, j int) bool {
		return sortedBeads[i].Priority < sortedBeads[j].Priority
	})

	// Apply strategy-specific assignment
	switch strategy {
	case StrategySpeed:
		return m.assignSpeed(sortedBeads, available)
	case StrategyQuality:
		return m.assignQuality(sortedBeads, available)
	case StrategyDependency:
		return m.assignDependency(sortedBeads, available)
	case StrategyRoundRobin:
		return m.assignRoundRobin(sortedBeads, available)
	default: // StrategyBalanced
		return m.assignBalanced(sortedBeads, available)
	}
}

// AssignRankedTasks optimizes capability across a caller-ranked batch. The
// supplied bead order is authoritative (for example, BV triage ranking), so
// numeric priority is retained as metadata rather than used to re-sort it.
// Earlier feasible beads take precedence over later ones; each bead and
// available worker occurs once. The ordinary context and confidence gates
// still apply, and neither input slice is modified.
func (m *Matcher) AssignRankedTasks(beads []Bead, agents []Agent) []Assignment {
	return m.assignPriorityBatch(beads, m.filterAvailableAgents(agents), false)
}

// AssignTasksWithRelaxation preserves the strict plan whenever it can place
// any work. Only a wholly empty plan retries with half the confidence floor;
// idle state, context limits, caller filters, and the chosen strategy remain
// unchanged. The receiver and caller-owned inputs are never modified.
func (m *Matcher) AssignTasksWithRelaxation(beads []Bead, agents []Agent, strategy Strategy) []Assignment {
	strict := m.AssignTasks(beads, agents, strategy)
	if len(strict) != 0 || !(m.config.MinConfidence > 0) || math.IsInf(m.config.MinConfidence, 0) {
		return strict
	}
	relaxed := *m
	relaxed.config.MinConfidence /= 2
	assignments := relaxed.AssignTasks(beads, agents, strategy)
	threshold := m.config.MinConfidence
	if strategy == StrategySpeed {
		threshold *= 0.5
	}
	for i := range assignments {
		assignments[i].Relaxation = scoreRelaxation(assignments[i].Score, threshold)
		assignments[i].Reason += fmt.Sprintf("; explicitly relaxed minimum assignment score from %.3f to %.3f", threshold, threshold/2)
	}
	return assignments
}

// filterAvailableAgents returns agents that are idle and have sufficient context.
func (m *Matcher) filterAvailableAgents(agents []Agent) []Agent {
	var available []Agent
	for _, agent := range agents {
		if agent.Idle && agent.ContextUsage >= 0 && (agent.ContextImputed || agent.ContextUsage <= m.config.MaxContextUsage) {
			available = append(available, agent)
		}
	}
	return available
}

// assignBalanced spreads work evenly across agents.
func (m *Matcher) assignBalanced(beads []Bead, agents []Agent) []Assignment {
	var assignments []Assignment
	agentAssignCounts := make(map[string]int)

	// Initialize counts from existing assignments
	for _, agent := range agents {
		agentAssignCounts[agent.ID] = agent.Assignments
	}

	for _, bead := range beads {
		// Find agent with lowest assignment count that has good capability
		var bestAgent *Agent
		bestScore := -1.0
		minAssignments := int(^uint(0) >> 1) // Max int

		for i := range agents {
			agent := &agents[i]
			if !bead.RequiredAgentTypes.Allows(agent.AgentType) {
				continue
			}
			score := m.scoreAgentForBead(agent, &bead)
			// Balance only among eligible agents. Selecting the least-loaded
			// agent first and rejecting it afterward can strand every bead
			// even while a qualified agent is idle. The positive comparison
			// also rejects NaN scores rather than letting them win by load.
			if !(score >= m.config.MinConfidence) {
				continue
			}

			// Prefer agents with fewer assignments, then by score
			assignCount := agentAssignCounts[agent.ID]
			if assignCount < minAssignments || (assignCount == minAssignments && score > bestScore) {
				minAssignments = assignCount
				bestScore = score
				bestAgent = agent
			}
		}

		if bestAgent != nil && bestScore >= m.config.MinConfidence {
			assignments = append(assignments, Assignment{
				Bead:       bead,
				Agent:      *bestAgent,
				Score:      bestScore,
				Confidence: bestScore,
				Reason:     m.buildReason(bestAgent, &bead, "balanced workload distribution"),
			})
			agentAssignCounts[bestAgent.ID]++
		}
	}

	return assignments
}

// assignSpeed assigns to any available agent as quickly as possible.
func (m *Matcher) assignSpeed(beads []Bead, agents []Agent) []Assignment {
	var assignments []Assignment
	usedAgents := make(map[string]bool)

	for _, bead := range beads {
		// Find first available agent with acceptable score
		for i := range agents {
			agent := &agents[i]
			if usedAgents[agent.ID] || !bead.RequiredAgentTypes.Allows(agent.AgentType) {
				continue
			}

			score := m.scoreAgentForBead(agent, &bead)
			// Speed strategy has lower threshold
			minScore := m.config.MinConfidence * 0.5

			if score >= minScore {
				// Boost confidence slightly since we're optimizing for speed
				confidence := (score + 0.9) / 2

				assignments = append(assignments, Assignment{
					Bead:       bead,
					Agent:      *agent,
					Score:      score,
					Confidence: confidence,
					Reason:     m.buildReason(agent, &bead, "optimizing for speed"),
				})
				usedAgents[agent.ID] = true
				break
			}
		}
	}

	return assignments
}

// assignQuality optimizes the whole batch without sacrificing bead priority.
func (m *Matcher) assignQuality(beads []Bead, agents []Agent) []Assignment {
	return m.assignPriorityBatch(beads, agents, false)
}

// assignDependency prioritizes blockers and dependency chains.
func (m *Matcher) assignDependency(beads []Bead, agents []Agent) []Assignment {
	sortedBeads := append([]Bead(nil), beads...)
	sort.SliceStable(sortedBeads, func(i, j int) bool {
		if sortedBeads[i].Priority != sortedBeads[j].Priority {
			return sortedBeads[i].Priority < sortedBeads[j].Priority
		}
		return len(sortedBeads[i].UnblocksIDs) > len(sortedBeads[j].UnblocksIDs)
	})
	return m.assignPriorityBatch(sortedBeads, agents, true)
}

// assignPriorityBatch builds only eligible edges; optimization never relaxes
// the confidence gate or assigns two tasks to the same physical worker.
func (m *Matcher) assignPriorityBatch(beads []Bead, agents []Agent, dependency bool) []Assignment {
	type pair struct{ bead, agent int }
	var pairs []pair
	var edges []priorityBatchEdge
	seenBeads := make(map[string]bool)
	for beadIndex, bead := range beads {
		if seenBeads[bead.ID] {
			continue
		}
		seenBeads[bead.ID] = true
		for agentIndex, agent := range agents {
			if !bead.RequiredAgentTypes.Allows(agent.AgentType) {
				continue
			}
			score := m.scoreAgentForBead(&agent, &bead)
			if !(score >= 0 && score <= 1) {
				continue
			}
			if dependency {
				if bead.Priority <= 1 {
					score = min(score+0.1, 1.0)
				}
				if len(bead.UnblocksIDs) > 0 {
					score = min(score+min(float64(len(bead.UnblocksIDs))*0.05, 0.15), 1.0)
				}
			}
			if !(score > 0 && score >= m.config.MinConfidence) {
				continue
			}
			pairs = append(pairs, pair{bead: beadIndex, agent: agentIndex})
			edges = append(edges, priorityBatchEdge{bead: bead.ID, worker: agent.ID, score: score})
		}
	}
	var assignments []Assignment
	for _, index := range selectPriorityBatch(edges) {
		bead, agent := beads[pairs[index].bead], agents[pairs[index].agent]
		reason := "optimizing for quality across the batch"
		if dependency {
			reason = "prioritizing dependency unblocking"
			if len(bead.UnblocksIDs) > 0 {
				reason = fmt.Sprintf("unblocks %d items; %s", len(bead.UnblocksIDs), reason)
			}
		}
		score := edges[index].score
		assignments = append(assignments, Assignment{
			Bead: bead, Agent: agent, Score: score, Confidence: score,
			Reason: m.buildReason(&agent, &bead, reason),
		})
	}
	return assignments
}

// assignRoundRobin distributes work evenly across agents in round-robin fashion.
// Each bead is assigned to agents in order, cycling back to the first agent after the last.
// This ensures even distribution: 12 beads / 4 agents = 3, 3, 3, 3
// With uneven counts, first agents get +1: 13 beads / 4 agents = 4, 3, 3, 3
// Beads are assigned in BV priority order (already sorted by caller), so:
// - Agent 1 gets: bead 1, 5, 9, 13...
// - Agent 2 gets: bead 2, 6, 10, 14...
// - Agent 3 gets: bead 3, 7, 11, 15...
// - Agent 4 gets: bead 4, 8, 12, 16...
// Score is 1.0 for all assignments since round-robin doesn't score.
func (m *Matcher) assignRoundRobin(beads []Bead, agents []Agent) []Assignment {
	if len(agents) == 0 {
		return nil
	}

	assignments := make([]Assignment, 0, len(beads))
	numAgents := len(agents)

	// The cursor advances past each agent that receives a bead, so without
	// routing labels this is exactly bead i -> agent i mod n. A routed bead
	// takes the next agent its labels allow, and gets none if no agent does.
	next := 0
	for _, bead := range beads {
		chosen := -1
		for offset := range numAgents {
			index := (next + offset) % numAgents
			if bead.RequiredAgentTypes.Allows(agents[index].AgentType) {
				chosen = index
				break
			}
		}
		if chosen < 0 {
			continue
		}
		next = chosen + 1
		agent := agents[chosen]
		assignments = append(assignments, Assignment{
			Bead:       bead,
			Agent:      agent,
			Score:      1.0, // Round-robin assigns all equally
			Confidence: 1.0, // Deterministic assignment
			Reason:     fmt.Sprintf("round-robin assignment: bead %d → agent %d (%s)", len(assignments)+1, chosen+1, agent.AgentType),
		})
	}

	return assignments
}

// scoreAgentForBead computes a combined score for an agent-bead pair.
// Formula: capability_score * (1 - context_usage)
func (m *Matcher) scoreAgentForBead(agent *Agent, bead *Bead) float64 {
	capabilityScore := m.matrix.GetScore(agent.AgentType, bead.TaskType)
	availabilityFactor := 1.0 - agent.ContextUsage

	return capabilityScore * availabilityFactor
}

// buildReason creates a human-readable explanation for an assignment.
func (m *Matcher) buildReason(agent *Agent, bead *Bead, strategyNote string) string {
	var parts []string

	// Add capability reasoning
	capScore := m.matrix.GetScore(agent.AgentType, bead.TaskType)
	if capScore >= 0.85 {
		parts = append(parts, fmt.Sprintf("%s excels at %s tasks (%.0f%%)", agent.AgentType, bead.TaskType, capScore*100))
	} else if capScore >= 0.7 {
		parts = append(parts, fmt.Sprintf("%s is good at %s tasks (%.0f%%)", agent.AgentType, bead.TaskType, capScore*100))
	}

	// Add priority reasoning
	switch bead.Priority {
	case 0:
		parts = append(parts, "critical priority")
	case 1:
		parts = append(parts, "high priority")
	}

	// Add context usage if significant
	if agent.ContextUsage >= 0.5 {
		if agent.ContextImputed {
			parts = append(parts, fmt.Sprintf("context unreported, scored at the measured panes' mean %.0f%%", agent.ContextUsage*100))
		} else {
			parts = append(parts, fmt.Sprintf("context %.0f%% used", agent.ContextUsage*100))
		}
	}

	// Add strategy note
	parts = append(parts, strategyNote)

	if len(parts) == 0 {
		return "available agent matched to available work"
	}

	return strings.Join(parts, "; ")
}

// AssignTasksFunc is the function signature matching the bead requirements.
// This is a convenience wrapper around Matcher.AssignTasks.
func AssignTasksFunc(beads []Bead, agents []Agent, strategy string) []Assignment {
	m := NewMatcher()
	return m.AssignTasks(beads, agents, ParseStrategy(strategy))
}
