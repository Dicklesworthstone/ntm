package assignment

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// LabelAgentTypes is the `[assign] label_agent_types` routing policy
// (ntm#415): a work item carrying a mapped label may be dispatched only to a
// pane whose agent type is listed for that label. Keys are normalized labels
// (trimmed, lowercased); values are sorted canonical agent types. Labels
// without an entry constrain nothing, and the zero value routes nothing.
//
// Every planner and every dispatch path applies the same policy, so a bead is
// never handed to a pane of an agent family that would refuse it.
type LabelAgentTypes map[string][]agent.AgentType

// NewLabelAgentTypes normalizes a configured label map. Blank labels and
// blank agent-type entries are dropped, and aliases resolve to the canonical
// type, so "claude" and "cc" name the same harness. Two spellings of one
// label (case or surrounding space) merge. A label whose list is empty after
// normalization is kept and allows no agent type: routing fails closed rather
// than silently dropping a rule (config validation rejects such entries).
func NewLabelAgentTypes(raw map[string][]string) LabelAgentTypes {
	if len(raw) == 0 {
		return nil
	}
	policy := make(LabelAgentTypes, len(raw))
	for rawLabel, rawTypes := range raw {
		label := normalizeRoutingLabel(rawLabel)
		if label == "" {
			continue
		}
		types := policy[label]
		if types == nil {
			types = []agent.AgentType{}
		}
		for _, rawType := range rawTypes {
			if strings.TrimSpace(rawType) == "" {
				continue
			}
			canonical := CanonicalRoutingAgentType(rawType)
			if !slices.Contains(types, canonical) {
				types = append(types, canonical)
			}
		}
		slices.Sort(types)
		policy[label] = types
	}
	if len(policy) == 0 {
		return nil
	}
	return policy
}

// CanonicalRoutingAgentType resolves an agent type or alias to the lowercase
// canonical form label routing compares.
func CanonicalRoutingAgentType(raw string) agent.AgentType {
	return agent.AgentType(strings.ToLower(string(agent.AgentType(raw).Canonical())))
}

func normalizeRoutingLabel(label string) string {
	return strings.ToLower(strings.TrimSpace(label))
}

// AgentTypeRequirement is what a work item's labels demand of the pane that
// receives it under a LabelAgentTypes policy.
type AgentTypeRequirement struct {
	// Labels are the item's mapped labels as written on the item, sorted.
	Labels []string
	// Allowed are the canonical agent types every mapped label permits. It is
	// empty while Labels is not when the labels share no agent type.
	Allowed []agent.AgentType
}

// Requirement returns the hard agent-type requirement for an item carrying
// labels. Several mapped labels must all be satisfied, so their allowed sets
// intersect; labels whose sets are disjoint leave no allowed agent type.
func (p LabelAgentTypes) Requirement(labels []string) AgentTypeRequirement {
	var requirement AgentTypeRequirement
	if len(p) == 0 {
		return requirement
	}
	var allowed []agent.AgentType
	seen := make(map[string]struct{}, len(labels))
	for _, raw := range labels {
		label := normalizeRoutingLabel(raw)
		types, mapped := p[label]
		if !mapped {
			continue
		}
		if _, duplicate := seen[label]; duplicate {
			continue
		}
		seen[label] = struct{}{}
		requirement.Labels = append(requirement.Labels, strings.TrimSpace(raw))
		if len(seen) == 1 {
			allowed = slices.Clone(types)
			continue
		}
		allowed = slices.DeleteFunc(allowed, func(candidate agent.AgentType) bool {
			return !slices.Contains(types, candidate)
		})
	}
	if len(requirement.Labels) == 0 {
		return AgentTypeRequirement{}
	}
	slices.Sort(requirement.Labels)
	requirement.Allowed = allowed
	return requirement
}

// Constrained reports whether any mapped label applies.
func (r AgentTypeRequirement) Constrained() bool {
	return len(r.Labels) > 0
}

// Allows reports whether a pane of agentType may receive the item. An
// unconstrained requirement allows every agent type; a blank or unknown
// agent type never satisfies a constrained one.
func (r AgentTypeRequirement) Allows(agentType agent.AgentType) bool {
	if !r.Constrained() {
		return true
	}
	if strings.TrimSpace(string(agentType)) == "" {
		return false
	}
	return slices.Contains(r.Allowed, CanonicalRoutingAgentType(string(agentType)))
}

// Reason explains a constrained requirement to operators, for example
// "label fam:neon requires agent type agy" or "labels a, b allow no common
// agent type". It is empty for an unconstrained requirement.
func (r AgentTypeRequirement) Reason() string {
	if !r.Constrained() {
		return ""
	}
	labels := strings.Join(r.Labels, ", ")
	if len(r.Allowed) == 0 {
		if len(r.Labels) > 1 {
			return fmt.Sprintf("labels %s allow no common agent type", labels)
		}
		return fmt.Sprintf("label %s allows no agent type", labels)
	}
	types := make([]string, 0, len(r.Allowed))
	for _, allowed := range r.Allowed {
		types = append(types, string(allowed))
	}
	if len(r.Labels) > 1 {
		return fmt.Sprintf("labels %s require agent type %s", labels, strings.Join(types, " or "))
	}
	return fmt.Sprintf("label %s requires agent type %s", labels, strings.Join(types, " or "))
}
