package robot

import (
	"reflect"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestAssignAgentsToPanes_VariantPriority(t *testing.T) {
	// Setup agents
	// AgentA: Pro model (older)
	// AgentB: Sonnet model (newer)
	now := time.Now()
	agentA := agentmail.Agent{
		Name:        "AgentA",
		Model:       "pro",
		InceptionTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)},
	}
	agentB := agentmail.Agent{
		Name:        "AgentB",
		Model:       "sonnet",
		InceptionTS: agentmail.FlexTime{Time: now.Add(-1 * time.Hour)},
	}
	agents := []agentmail.Agent{agentA, agentB}

	// Setup panes
	// Pane 1: No variant (generic)
	// Pane 2: Variant "pro"
	panes := []ntmPaneInfo{
		{Key: "%1", Label: "cc_1", Variant: ""},
		{Key: "%2", Label: "cc_2", Variant: "pro"},
	}

	// Expected: cc_2 gets AgentA (pro), cc_1 gets AgentB
	expected := map[string]string{
		"%2": "AgentA",
		"%1": "AgentB",
	}

	mapping := assignAgentsToPanes(panes, agents)

	if !reflect.DeepEqual(mapping, expected) {
		t.Errorf("Assignment mismatch.\nGot: %v\nWant: %v", mapping, expected)
	}
}

func TestResolveAgentsForSessionUsesPaneIDForCustomTitles(t *testing.T) {
	now := time.Now()
	agents := []agentmail.Agent{
		{
			Name:        "BlueLake",
			Program:     "claude-code",
			InceptionTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)},
		},
		{
			Name:        "GreenStone",
			Program:     "claude-code",
			InceptionTS: agentmail.FlexTime{Time: now.Add(-1 * time.Hour)},
		},
	}

	panes := []tmux.Pane{
		{ID: "%1", Index: 1, NTMIndex: 0, Type: tmux.AgentClaude, Title: "notes"},
		{ID: "%2", Index: 2, NTMIndex: 0, Type: tmux.AgentClaude, Title: "logs"},
	}

	mapping := resolveAgentsForSession(panes, agents)
	if len(mapping) != 2 {
		t.Fatalf("mapping len = %d, want 2 (%v)", len(mapping), mapping)
	}
	if mapping["%1"] != "BlueLake" {
		t.Fatalf("mapping[%%1] = %q, want %q", mapping["%1"], "BlueLake")
	}
	if mapping["%2"] != "GreenStone" {
		t.Fatalf("mapping[%%2] = %q, want %q", mapping["%2"], "GreenStone")
	}
}

func TestResolveAgentsForSessionSupportsCursorPanes(t *testing.T) {
	now := time.Now()
	agents := []agentmail.Agent{
		{
			Name:        "SilverField",
			Program:     "cursor",
			InceptionTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)},
		},
		{
			Name:        "AmberRiver",
			Program:     "cursor",
			InceptionTS: agentmail.FlexTime{Time: now.Add(-1 * time.Hour)},
		},
	}

	panes := []tmux.Pane{
		{ID: "%7", Index: 7, NTMIndex: 1, Type: tmux.AgentCursor, Title: "proj__cursor_1"},
		{ID: "%8", Index: 8, NTMIndex: 2, Type: tmux.AgentCursor, Title: "proj__cursor_2"},
	}

	mapping := resolveAgentsForSession(panes, agents)
	if len(mapping) != 2 {
		t.Fatalf("mapping len = %d, want 2 (%v)", len(mapping), mapping)
	}
	if mapping["%7"] != "SilverField" {
		t.Fatalf("mapping[%%7] = %q, want %q", mapping["%7"], "SilverField")
	}
	if mapping["%8"] != "AmberRiver" {
		t.Fatalf("mapping[%%8] = %q, want %q", mapping["%8"], "AmberRiver")
	}
}

func TestProjectPaneRosterUsesSessionAndProcessBindings(t *testing.T) {
	project, other := t.TempDir(), t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	agents := []agentmail.Agent{{Name: "BlueLake", Program: "claude-code"}, {Name: "GreenStone", Program: "claude-code"}}
	panes := []tmux.Pane{
		{ID: "%1", PID: 701, Type: tmux.AgentClaude, NTMIndex: 1},
		{ID: "%2", PID: 702, Type: tmux.AgentClaude, NTMIndex: 2},
	}
	sessions := []tmux.Session{{Name: "alpha", Directory: project}, {Name: "foreign", Directory: other}, {Name: "unknown"}}
	r := newProjectPaneRoster(project, sessions, agents)
	if len(r.forSession("foreign", panes)) != 0 || len(r.forSession("unknown", panes)) != 0 {
		t.Fatal("attached a project's inboxes to a foreign or unverified session")
	}
	if got := r.forSession("alpha", panes); len(got) != 2 {
		t.Fatalf("single unmanaged session lost legacy pane matching: %v", got)
	}
	sessions = append(sessions, tmux.Session{Name: "beta", Directory: project})
	r = newProjectPaneRoster(project, sessions, agents)
	if len(r.forSession("alpha", panes)) != 0 || len(r.forSession("beta", panes)) != 0 {
		t.Fatal("type matching assigned one project roster across multiple sessions")
	}
	registry := agentmail.NewSessionAgentRegistry("alpha", project)
	registry.AddAgent("alpha__cc_1", "%1", "GreenStone")
	registry.SetPanePID("%1", 701)
	registry.AddAgent("alpha__cc_2", "%2", "BlueLake")
	registry.SetPanePID("%2", 100) // tmux reused this pane ID
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	if got := r.forSession("alpha", panes); !reflect.DeepEqual(got, map[string]string{"%1": "GreenStone"}) {
		t.Fatalf("registry attribution after pane reuse: %v", got)
	}
}

func TestNormalizedProgramTypeSupportsModernAgents(t *testing.T) {
	tests := []struct {
		program string
		want    string
	}{
		{program: "cursor", want: "cursor"},
		{program: "windsurf", want: "windsurf"},
		{program: "aider", want: "aider"},
		{program: "ollama", want: "ollama"},
		{program: "mystery-cli", want: "unknown"},
	}

	for _, tt := range tests {
		if got := normalizedProgramType(tt.program); got != tt.want {
			t.Fatalf("normalizedProgramType(%q) = %q, want %q", tt.program, got, tt.want)
		}
	}
}
