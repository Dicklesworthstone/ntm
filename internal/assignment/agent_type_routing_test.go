package assignment

import (
	"reflect"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

func TestNewLabelAgentTypesNormalizesLabelsAndAliases(t *testing.T) {
	t.Parallel()

	policy := NewLabelAgentTypes(map[string][]string{
		" Fam:Neon ": {"antigravity", "agy", " "},
		"fam:neon":   {"claude"},
		"fam:sol":    {"codex", "CC"},
		"   ":        {"cc"},
		"fam:closed": {},
	})
	want := LabelAgentTypes{
		"fam:neon":   {agent.AgentTypeAntigravity, agent.AgentTypeClaudeCode},
		"fam:sol":    {agent.AgentTypeClaudeCode, agent.AgentTypeCodex},
		"fam:closed": {},
	}
	if !reflect.DeepEqual(policy, want) {
		t.Fatalf("NewLabelAgentTypes = %#v, want %#v", policy, want)
	}
	if NewLabelAgentTypes(nil) != nil || NewLabelAgentTypes(map[string][]string{" ": {"cc"}}) != nil {
		t.Fatal("an empty or all-blank map must produce no policy")
	}
}

func TestLabelAgentTypesRequirement(t *testing.T) {
	t.Parallel()

	policy := NewLabelAgentTypes(map[string][]string{
		"fam:neon":   {"agy"},
		"fam:sol":    {"cc", "cod"},
		"fam:codex":  {"cod"},
		"fam:closed": {},
	})

	tests := []struct {
		name        string
		labels      []string
		constrained bool
		allowed     []agent.AgentType
		allows      map[agent.AgentType]bool
		reason      string
	}{
		{
			name:   "unmapped labels change nothing",
			labels: []string{"backend", "p1"},
			allows: map[agent.AgentType]bool{"cc": true, "cod": true, "": true},
		},
		{
			name:        "one mapped label",
			labels:      []string{"backend", "FAM:NEON"},
			constrained: true,
			allowed:     []agent.AgentType{"agy"},
			allows:      map[agent.AgentType]bool{"agy": true, "antigravity": true, "cc": false, "": false},
			reason:      "label FAM:NEON requires agent type agy",
		},
		{
			name:        "several mapped labels intersect",
			labels:      []string{"fam:sol", "fam:codex", "fam:sol"},
			constrained: true,
			allowed:     []agent.AgentType{"cod"},
			allows:      map[agent.AgentType]bool{"codex": true, "cod": true, "cc": false},
			reason:      "labels fam:codex, fam:sol require agent type cod",
		},
		{
			name:        "disjoint labels allow nothing",
			labels:      []string{"fam:neon", "fam:sol"},
			constrained: true,
			allows:      map[agent.AgentType]bool{"agy": false, "cc": false, "cod": false},
			reason:      "labels fam:neon, fam:sol allow no common agent type",
		},
		{
			name:        "an empty list fails closed",
			labels:      []string{"fam:closed"},
			constrained: true,
			allows:      map[agent.AgentType]bool{"cc": false},
			reason:      "label fam:closed allows no agent type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requirement := policy.Requirement(tc.labels)
			if requirement.Constrained() != tc.constrained {
				t.Fatalf("Constrained=%v, want %v", requirement.Constrained(), tc.constrained)
			}
			if len(requirement.Allowed) != len(tc.allowed) || (len(tc.allowed) > 0 && !reflect.DeepEqual(requirement.Allowed, tc.allowed)) {
				t.Fatalf("Allowed = %#v, want %#v", requirement.Allowed, tc.allowed)
			}
			for agentType, want := range tc.allows {
				if got := requirement.Allows(agentType); got != want {
					t.Errorf("Allows(%q) = %v, want %v", agentType, got, want)
				}
			}
			if got := requirement.Reason(); got != tc.reason {
				t.Errorf("Reason() = %q, want %q", got, tc.reason)
			}
		})
	}

	var none LabelAgentTypes
	if none.Requirement([]string{"fam:neon"}).Constrained() {
		t.Fatal("a nil policy must not constrain any bead")
	}
}
