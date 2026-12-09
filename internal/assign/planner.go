package assign

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// LegacyPlanBead is the normalized bead input for non-allocation strategies
// (round-robin, quality, speed, dependency, and legacy balanced fallback).
type LegacyPlanBead struct {
	ID       string
	Title    string
	Priority string
	// Type and Labels are the verified tracker issue type and labels; every
	// strategy types the work from them before the title (ResolveTaskType).
	Type   string
	Labels []string
	// UnblocksIDs are the beads this one unblocks when completed; the
	// dependency strategy ranks on how many there are.
	UnblocksIDs []string
	// RequiredAgentTypes is the `[assign] label_agent_types` requirement
	// (ntm#415). Every strategy skips panes it does not allow.
	RequiredAgentTypes assignment.AgentTypeRequirement
}

func (b LegacyPlanBead) taskType() TaskType {
	return ResolveTaskType(b.Type, b.Labels, b.Title)
}

// LegacyPlanAgent is the normalized pane candidate for legacy strategy planning.
type LegacyPlanAgent struct {
	Pane      tmux.Pane
	AgentType string
	AgentName string
}

// LegacyPlanOptions configures PlanLegacyStrategy.
type LegacyPlanOptions struct {
	Strategy   string
	AssignedAt string
	Session    string
	// InitialCounts and InitialLastAssigned optionally seed balanced load
	// tracking from active assignments in the session store.
	InitialCounts       map[string]int
	InitialLastAssigned map[string]time.Time
}

// LegacyPlanItem is one planned assignment emitted by PlanLegacyStrategy.
type LegacyPlanItem struct {
	BeadID     string
	BeadTitle  string
	Pane       int
	PaneTarget string
	PaneID     string
	AgentType  string
	AgentName  string
	Status     string
	AssignedAt string
	Score      float64
	Reasoning  string
}

// DetectAgentTypeFromTitle determines the canonical CLI agent type from a tmux
// pane title.
func DetectAgentTypeFromTitle(title string) string {
	title = strings.ToLower(title)

	if idx := strings.LastIndex(title, "__"); idx >= 0 && idx+2 < len(title) {
		typePart := title[idx+2:]
		if underscore := strings.IndexByte(typePart, '_'); underscore >= 0 {
			typePart = typePart[:underscore]
		}
		switch agent.AgentType(typePart).Canonical() {
		case agent.AgentTypeClaudeCode:
			return "claude"
		case agent.AgentTypeCodex:
			return "codex"
		case agent.AgentTypeGemini:
			return "gemini"
		case agent.AgentTypeAntigravity:
			return "antigravity"
		case agent.AgentTypeCursor:
			return "cursor"
		case agent.AgentTypeWindsurf:
			return "windsurf"
		case agent.AgentTypeAider:
			return "aider"
		case agent.AgentTypeOpencode:
			return "oc"
		case agent.AgentTypeGrok:
			return "grok"
		case agent.AgentTypeOmp:
			return "omp"
		case agent.AgentTypePi:
			return "pi"
		case agent.AgentTypeOllama:
			return "ollama"
		case agent.AgentTypeUser:
			return "user"
		}
	}

	switch {
	case strings.Contains(title, "claude"):
		return "claude"
	case strings.Contains(title, "codex"):
		return "codex"
	case strings.Contains(title, "antigravity"):
		return "antigravity"
	case strings.Contains(title, "gemini"):
		return "gemini"
	case strings.Contains(title, "grok"):
		return "grok"
	case strings.Contains(title, "oh-my-pi") || strings.Contains(title, "__omp_") || strings.HasSuffix(title, "__omp") || strings.HasPrefix(title, "omp_") || title == "omp":
		return "omp"
	case strings.Contains(title, "cursor"):
		return "cursor"
	case strings.Contains(title, "windsurf"):
		return "windsurf"
	case strings.Contains(title, "aider"):
		return "aider"
	case strings.Contains(title, "opencode"):
		return "oc"
	case strings.Contains(title, "ollama"):
		return "ollama"
	case strings.Contains(title, "__pi_") || strings.HasSuffix(title, "__pi") || strings.HasPrefix(title, "pi_") || title == "pi":
		return "pi"
	case strings.Contains(title, "user"):
		return "user"
	}
	return "unknown"
}

// DetectModelFromTitle extracts a known model variant token from a pane title.
func DetectModelFromTitle(title string) string {
	title = strings.ToLower(title)
	if strings.Contains(title, "opus") {
		return "opus"
	}
	if strings.Contains(title, "sonnet") {
		return "sonnet"
	}
	if strings.Contains(title, "haiku") {
		return "haiku"
	}
	return ""
}

// ParsePriorityString converts "P0"-"P4" to an integer priority, defaulting to 2.
func ParsePriorityString(p string) int {
	if len(p) == 2 && p[0] == 'P' {
		if n := p[1] - '0'; n <= 4 {
			return int(n)
		}
	}
	return 2
}

// ResolveTaskType types a bead for the capability matrix from its verified
// tracker evidence: the issue type when it names a specific kind of work, else
// a label that does, else the title's keywords. "task" is the tracker's
// generic default, and a type ParseTaskType does not know (a project's own
// "question" or "story") says no more than "task" does, so neither overrides
// the labels or the title. Every assignment planner types work this way.
func ResolveTaskType(issueType string, labels []string, title string) TaskType {
	if explicit := ParseTaskType(strings.TrimSpace(issueType)); explicit != TaskTask {
		return explicit
	}
	for _, label := range labels {
		if labelled := ParseTaskType(strings.TrimSpace(label)); labelled != TaskTask {
			return labelled
		}
	}
	return InferTaskType(title)
}

// InferTaskType infers a canonical TaskType from a bead title. It is the last
// rung of ResolveTaskType, for work whose tracker type and labels are generic.
func InferTaskType(title string) TaskType {
	lower := strings.ToLower(title)
	rules := []struct {
		typ TaskType
		kws []string
	}{
		{TaskBug, []string{"bug", "fix", "broken", "error", "crash"}},
		{TaskTesting, []string{"test", "spec", "coverage"}},
		{TaskDocumentation, []string{"doc", "readme", "comment"}},
		{TaskRefactor, []string{"refactor", "cleanup", "improve", "consolidate"}},
		{TaskAnalysis, []string{"analyze", "investigate", "research", "design"}},
		{TaskFeature, []string{"feature", "implement", "add", "new"}},
	}
	for _, r := range rules {
		for _, kw := range r.kws {
			if strings.Contains(lower, kw) {
				return r.typ
			}
		}
	}
	return TaskTask
}

func canonicalPlannerAgentName(agentType string) string {
	switch agent.AgentType(agentType).Canonical() {
	case agent.AgentTypeClaudeCode:
		return "claude"
	case agent.AgentTypeCodex:
		return "codex"
	case agent.AgentTypeGemini:
		return "gemini"
	case agent.AgentTypeAntigravity:
		return "antigravity"
	case agent.AgentTypeGrok:
		return "grok"
	case agent.AgentTypeOmp:
		return "omp"
	case agent.AgentTypePi:
		return "pi"
	case agent.AgentTypeOpencode:
		return "oc"
	case agent.AgentTypeCursor:
		return "cursor"
	case agent.AgentTypeWindsurf:
		return "windsurf"
	case agent.AgentTypeAider:
		return "aider"
	case agent.AgentTypeOllama:
		return "ollama"
	default:
		return strings.ToLower(strings.TrimSpace(agentType))
	}
}

// CalculateMatchConfidence scores how well agentType matches work of taskType
// under the requested assignment strategy.
func CalculateMatchConfidence(agentType string, taskType TaskType, priority, strategy string) float64 {
	baseConfidence := 0.7
	if taskType == TaskDocs {
		taskType = TaskDocumentation // the table below names documentation work once
	}
	canonical := canonicalPlannerAgentName(agentType)

	strengths := map[string]map[string]float64{
		"claude":      {"analysis": 0.9, "refactor": 0.9, "documentation": 0.8, "feature": 0.8, "bug": 0.7},
		"codex":       {"feature": 0.9, "bug": 0.8, "task": 0.8, "refactor": 0.6},
		"gemini":      {"documentation": 0.9, "analysis": 0.8, "feature": 0.8},
		"antigravity": {"analysis": 0.9, "refactor": 0.85, "feature": 0.85, "bug": 0.8, "documentation": 0.85},
		"grok":        {"analysis": 0.85, "feature": 0.8, "bug": 0.8, "refactor": 0.75},
		"omp":         {"analysis": 0.8, "refactor": 0.75, "documentation": 0.75, "feature": 0.85, "bug": 0.75, "task": 0.75},
		"pi":          {"feature": 0.85, "bug": 0.8, "refactor": 0.8, "analysis": 0.8, "task": 0.75},
		"oc":          {"feature": 0.8, "bug": 0.8, "refactor": 0.75, "task": 0.75},
		"cursor":      {"feature": 0.8, "refactor": 0.8, "bug": 0.75},
		"windsurf":    {"feature": 0.8, "refactor": 0.75, "bug": 0.75},
		"aider":       {"refactor": 0.85, "bug": 0.8, "feature": 0.75},
		"ollama":      {"task": 0.75, "documentation": 0.75, "bug": 0.7},
	}

	if agentStrengths, ok := strengths[canonical]; ok {
		if strength, ok := agentStrengths[string(taskType)]; ok {
			baseConfidence = strength
		}
	}

	switch strategy {
	case "speed":
		baseConfidence = (baseConfidence + 0.9) / 2
	case "dependency":
		if ParsePriorityString(priority) <= 1 {
			baseConfidence = min(baseConfidence+0.1, 0.95)
		}
	}

	return baseConfidence
}

// BuildReasoning constructs a concise human-readable explanation for pairing an
// agent type with a bead under the given strategy.
func BuildReasoning(agentType, beadTitle, priorityStr, strategy string) string {
	var reasons []string

	title := strings.ToLower(beadTitle)
	priority := ParsePriorityString(priorityStr)
	canonical := canonicalPlannerAgentName(agentType)

	switch {
	case canonical == "claude" && (strings.Contains(title, "refactor") || strings.Contains(title, "analyze")):
		reasons = append(reasons, "Claude excels at analysis/refactoring")
	case canonical == "codex" && (strings.Contains(title, "feature") || strings.Contains(title, "implement")):
		reasons = append(reasons, "Codex excels at implementations")
	case canonical == "gemini" && strings.Contains(title, "doc"):
		reasons = append(reasons, "Gemini excels at documentation")
	case canonical == "antigravity" && (strings.Contains(title, "analyze") || strings.Contains(title, "refactor") || strings.Contains(title, "feature")):
		reasons = append(reasons, "Antigravity excels at multi-step analysis and implementation")
	case canonical == "grok" && (strings.Contains(title, "analyze") || strings.Contains(title, "bug") || strings.Contains(title, "fix")):
		reasons = append(reasons, "Grok excels at rapid analysis and bug triage")
	case (canonical == "omp" || canonical == "pi") && (strings.Contains(title, "feature") || strings.Contains(title, "implement") || strings.Contains(title, "fix")):
		reasons = append(reasons, fmt.Sprintf("%s excels at iterative coding workflows", strings.ToUpper(canonical)))
	}

	switch priority {
	case 0:
		reasons = append(reasons, "critical priority")
	case 1:
		reasons = append(reasons, "high priority")
	}

	switch strategy {
	case "balanced":
		reasons = append(reasons, "balanced workload")
	case "speed":
		reasons = append(reasons, "optimizing for speed")
	case "quality":
		reasons = append(reasons, "optimizing for quality")
	case "dependency":
		reasons = append(reasons, "prioritizing unblocks")
	}

	if len(reasons) == 0 {
		return "available agent matched to available work"
	}

	return strings.Join(reasons, "; ")
}

// EstimateBeadResourceCost estimates normalized [0,1] compute cost for a bead.
func EstimateBeadResourceCost(title string, taskType TaskType) float64 {
	lower := strings.ToLower(title)
	if strings.Contains(lower, "performance") ||
		strings.Contains(lower, "load") ||
		strings.Contains(lower, "large") ||
		strings.Contains(lower, "swarm") ||
		strings.Contains(lower, "benchmark") {
		return 0.80
	}
	switch taskType {
	case TaskBug, TaskDocs, TaskDocumentation, TaskTesting, TaskChore:
		return 0.35
	case TaskFeature, TaskRefactor, TaskAnalysis:
		return 0.65
	default:
		return 0.50
	}
}

// EstimateAgentResourceHeadroom computes normalized [0,1] headroom from context
// usage, scrollback backlog, and active assignments.
func EstimateAgentResourceHeadroom(contextUsage float64, scrollback string, activeAssignments int) float64 {
	contextPenalty := ClampScore(contextUsage) * 0.35
	backlogPenalty := ScrollbackBacklog(scrollback) * 0.25
	activePenalty := min(float64(max(activeAssignments, 0))*0.20, 0.60)
	return ClampScore(1.0 - contextPenalty - backlogPenalty - activePenalty)
}

// ContextReading is one pane's context usage as its agent reported it.
type ContextReading struct {
	// Usage is the fraction [0,1] of the context window in use.
	Usage float64
	// Unknown reports that the agent showed nothing about its context, so
	// Usage is not a measurement.
	Unknown bool
}

// PlanContextUsages returns the context usage to score for each pane of one
// plan, in reading order.
//
// Most agents print no context gauge (Claude Code, Grok, Cursor, ...), and
// gauge agents only while their footer is on screen, so a plan routinely mixes
// measured and unknown panes. Scoring unknown as 0% would give every such pane
// full context headroom and let it take work from a measured pane only for
// being unmeasured. An unknown pane is therefore scored at the mean of the
// measured readings in the same plan, which leaves it neutral against them;
// when nothing is measured every pane scores 0% and context does not move the
// ranking. Callers mark imputed values so the planners' context-full gates
// apply to measurements only. A measured value outside [0,1] (NaN included)
// passes through for the planners' context_invalid gate but is left out of
// the mean.
func PlanContextUsages(readings []ContextReading) []float64 {
	sum, measured := 0.0, 0
	for _, reading := range readings {
		if !reading.Unknown && reading.Usage >= 0 && reading.Usage <= 1 {
			sum += reading.Usage
			measured++
		}
	}
	imputed := 0.0
	if measured > 0 {
		imputed = sum / float64(measured)
	}
	usages := make([]float64, len(readings))
	for i, reading := range readings {
		usages[i] = reading.Usage
		if reading.Unknown {
			usages[i] = imputed
		}
	}
	return usages
}

// ScrollbackBacklog estimates normalized [0,1] pane scrollback pressure.
func ScrollbackBacklog(scrollback string) float64 {
	if scrollback == "" {
		return 0
	}
	linePressure := min(float64(strings.Count(scrollback, "\n"))/800.0, 1.0)
	bytePressure := min(float64(len(scrollback))/200000.0, 1.0)
	return max(linePressure, bytePressure)
}

// PressureAgentHeadroom translates a system pressure level string to an agent
// admission headroom count.
func PressureAgentHeadroom(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "elevated":
		return 2
	default:
		return 8
	}
}

// ClampScore constrains score to [0, 1].
func ClampScore(score float64) float64 {
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// PlanLegacyStrategy plans assignments using the explicit strategy selector
// (round-robin, quality, speed, dependency, or balanced fallback).
func PlanLegacyStrategy(agents []LegacyPlanAgent, beads []LegacyPlanBead, opts LegacyPlanOptions) []LegacyPlanItem {
	beads = slices.Clone(beads)
	slices.SortStableFunc(beads, func(a, b LegacyPlanBead) int {
		return cmp.Compare(ParsePriorityString(a.Priority), ParsePriorityString(b.Priority))
	})
	var items []LegacyPlanItem
	assignedAt := opts.AssignedAt
	if assignedAt == "" {
		assignedAt = time.Now().UTC().Format(time.RFC3339)
	}
	defaultStatus := string(assignment.StatusAssigned)

	switch strings.ToLower(opts.Strategy) {
	case "round-robin":
		// The cursor advances past each pane that receives a bead, so without
		// routing labels this is exactly bead i -> pane i mod n. A routed bead
		// takes the next pane its labels allow, and gets none if no pane does.
		next := 0
		for _, bead := range beads {
			if len(agents) == 0 {
				break
			}
			chosen := -1
			for offset := range len(agents) {
				index := (next + offset) % len(agents)
				if bead.RequiredAgentTypes.Allows(tmux.AgentType(agents[index].AgentType)) {
					chosen = index
					break
				}
			}
			if chosen < 0 {
				continue
			}
			next = chosen + 1
			slot := len(items) + 1
			ag := agents[chosen]
			items = append(items, LegacyPlanItem{
				BeadID:     bead.ID,
				BeadTitle:  bead.Title,
				Pane:       ag.Pane.Index,
				PaneTarget: ag.Pane.Ref().Physical(),
				PaneID:     ag.Pane.ID,
				AgentType:  ag.AgentType,
				AgentName:  ag.AgentName,
				Status:     defaultStatus,
				AssignedAt: assignedAt,
				Score:      1.0,
				Reasoning:  fmt.Sprintf("round-robin slot %d → agent %d", slot, chosen),
			})
		}

	case "quality":
		usedAgents := make(map[string]bool)
		for _, bead := range beads {
			var bestAgent *LegacyPlanAgent
			var bestScore float64

			for i := range agents {
				if usedAgents[agents[i].Pane.Ref().StableKey()] || !bead.RequiredAgentTypes.Allows(tmux.AgentType(agents[i].AgentType)) {
					continue
				}
				score := GetAgentScoreByString(agents[i].AgentType, string(bead.taskType()))
				if score > bestScore {
					bestScore = score
					bestAgent = &agents[i]
				}
			}

			if bestAgent != nil {
				items = append(items, LegacyPlanItem{
					BeadID:     bead.ID,
					BeadTitle:  bead.Title,
					Pane:       bestAgent.Pane.Index,
					PaneTarget: bestAgent.Pane.Ref().Physical(),
					PaneID:     bestAgent.Pane.ID,
					AgentType:  bestAgent.AgentType,
					AgentName:  bestAgent.AgentName,
					Status:     defaultStatus,
					AssignedAt: assignedAt,
					Score:      bestScore,
					Reasoning:  BuildReasoning(bestAgent.AgentType, bead.Title, bead.Priority, "quality"),
				})
				usedAgents[bestAgent.Pane.Ref().StableKey()] = true
			}
		}

	case "speed":
		usedAgents := make(map[string]bool)
		for _, bead := range beads {
			for i := range agents {
				if usedAgents[agents[i].Pane.Ref().StableKey()] || !bead.RequiredAgentTypes.Allows(tmux.AgentType(agents[i].AgentType)) {
					continue
				}
				score := CalculateMatchConfidence(agents[i].AgentType, bead.taskType(), bead.Priority, "speed")
				items = append(items, LegacyPlanItem{
					BeadID:     bead.ID,
					BeadTitle:  bead.Title,
					Pane:       agents[i].Pane.Index,
					PaneTarget: agents[i].Pane.Ref().Physical(),
					PaneID:     agents[i].Pane.ID,
					AgentType:  agents[i].AgentType,
					AgentName:  agents[i].AgentName,
					Status:     defaultStatus,
					AssignedAt: assignedAt,
					Score:      score,
					Reasoning:  BuildReasoning(agents[i].AgentType, bead.Title, bead.Priority, "speed"),
				})
				usedAgents[agents[i].Pane.Ref().StableKey()] = true
				break
			}
		}

	case "dependency":
		// Within a priority level, the bead that unblocks the most downstream
		// work picks its pane first, so it is the one assigned when panes run out.
		slices.SortStableFunc(beads, func(a, b LegacyPlanBead) int {
			if byPriority := cmp.Compare(ParsePriorityString(a.Priority), ParsePriorityString(b.Priority)); byPriority != 0 {
				return byPriority
			}
			return cmp.Compare(len(b.UnblocksIDs), len(a.UnblocksIDs))
		})
		usedAgents := make(map[string]bool)
		for _, bead := range beads {
			var bestAgent *LegacyPlanAgent
			var bestScore float64

			for i := range agents {
				if usedAgents[agents[i].Pane.Ref().StableKey()] || !bead.RequiredAgentTypes.Allows(tmux.AgentType(agents[i].AgentType)) {
					continue
				}
				score := CalculateMatchConfidence(agents[i].AgentType, bead.taskType(), bead.Priority, "dependency")
				if score > bestScore {
					bestScore = score
					bestAgent = &agents[i]
				}
			}

			if bestAgent != nil {
				reasoning := BuildReasoning(bestAgent.AgentType, bead.Title, bead.Priority, "dependency")
				if unblocks := len(bead.UnblocksIDs); unblocks > 0 {
					reasoning = fmt.Sprintf("unblocks %d items; %s", unblocks, reasoning)
				}
				items = append(items, LegacyPlanItem{
					BeadID:     bead.ID,
					BeadTitle:  bead.Title,
					Pane:       bestAgent.Pane.Index,
					PaneTarget: bestAgent.Pane.Ref().Physical(),
					PaneID:     bestAgent.Pane.ID,
					AgentType:  bestAgent.AgentType,
					AgentName:  bestAgent.AgentName,
					Status:     defaultStatus,
					AssignedAt: assignedAt,
					Score:      bestScore,
					Reasoning:  reasoning,
				})
				usedAgents[bestAgent.Pane.Ref().StableKey()] = true
			}
		}

	default: // balanced
		agentAssignCounts := make(map[string]int, len(opts.InitialCounts))
		for k, v := range opts.InitialCounts {
			agentAssignCounts[k] = v
		}
		agentLastAssigned := make(map[string]time.Time, len(opts.InitialLastAssigned))
		for k, v := range opts.InitialLastAssigned {
			agentLastAssigned[k] = v
		}

		for _, bead := range beads {
			var bestAgent *LegacyPlanAgent
			var bestScore float64
			minAssigns := int(^uint(0) >> 1)
			var leastRecentTime time.Time

			for i := range agents {
				if !bead.RequiredAgentTypes.Allows(tmux.AgentType(agents[i].AgentType)) {
					continue
				}
				paneKey := agents[i].Pane.Ref().StableKey()
				count := agentAssignCounts[paneKey]
				score := CalculateMatchConfidence(agents[i].AgentType, bead.taskType(), bead.Priority, "balanced")
				lastAssign := agentLastAssigned[paneKey]

				shouldPick := false
				if count < minAssigns {
					shouldPick = true
				} else if count == minAssigns {
					if score > bestScore {
						shouldPick = true
					} else if score == bestScore {
						if bestAgent == nil {
							shouldPick = true
						} else if lastAssign.IsZero() && !leastRecentTime.IsZero() {
							shouldPick = true
						} else if !lastAssign.IsZero() && !leastRecentTime.IsZero() && lastAssign.Before(leastRecentTime) {
							shouldPick = true
						} else if lastAssign.Equal(leastRecentTime) && agents[i].Pane.Ref().Physical() < bestAgent.Pane.Ref().Physical() {
							shouldPick = true
						}
					}
				}

				if shouldPick {
					minAssigns = count
					bestScore = score
					bestAgent = &agents[i]
					leastRecentTime = lastAssign
				}
			}

			if bestAgent != nil {
				items = append(items, LegacyPlanItem{
					BeadID:     bead.ID,
					BeadTitle:  bead.Title,
					Pane:       bestAgent.Pane.Index,
					PaneTarget: bestAgent.Pane.Ref().Physical(),
					PaneID:     bestAgent.Pane.ID,
					AgentType:  bestAgent.AgentType,
					AgentName:  bestAgent.AgentName,
					Status:     defaultStatus,
					AssignedAt: assignedAt,
					Score:      bestScore,
					Reasoning:  BuildReasoning(bestAgent.AgentType, bead.Title, bead.Priority, "balanced"),
				})
				bestKey := bestAgent.Pane.Ref().StableKey()
				agentAssignCounts[bestKey]++
				agentLastAssigned[bestKey] = time.Now()
			}
		}
	}

	return items
}
