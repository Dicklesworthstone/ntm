package coordinator

import (
	"math"
	"sort"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/assign"
)

// assignmentMatchEdge is one eligible agent/task pairing. The returned matching
// contains indices into the input slice, so the caller retains the original
// recommendation, score breakdown, and dispatch metadata without reconstructing
// them from identifiers.
type assignmentMatchEdge struct {
	agentID string
	taskID  string
	score   float64
}

// maximumWeightAssignment admits the most feasible P0 tasks, then P1 through
// P4, then maximizes total score within those tier counts. Missing,
// nonpositive, and nonfinite edges are not eligible. A lower-priority task may
// use an otherwise idle agent but may never displace feasible urgent work.
//
// The coordinator and CLI allocation planner share the same residual-flow
// solver. Its augmenting paths can move earlier assignments to a different
// agent to fill a constrained task, without changing any earlier tier count.
// Runtime is O(F E log V), with F bounded by agents and E by eligible pairings.
func maximumWeightAssignment(edges []assignmentMatchEdge, priorities map[string]int) []int {
	candidates := make([]assign.PriorityTierCandidate, len(edges))
	for i, edge := range edges {
		candidates[i] = assign.PriorityTierCandidate{
			TaskID: edge.taskID, AgentID: edge.agentID,
			Priority: priorities[edge.taskID], Score: edge.score,
		}
	}
	selected := assign.SelectPriorityTierBatch(candidates)
	// Publish in canonical identity order. The caller may stably sort this
	// much smaller result by priority and score before dispatch.
	sort.Slice(selected, func(i, j int) bool {
		a, b := edges[selected[i]], edges[selected[j]]
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		return a.taskID < b.taskID
	})
	return selected
}

func validAssignmentMatchEdge(edge assignmentMatchEdge) bool {
	return strings.TrimSpace(edge.agentID) != "" && strings.TrimSpace(edge.taskID) != "" &&
		edge.score > 0 && !math.IsNaN(edge.score) && !math.IsInf(edge.score, 0)
}
