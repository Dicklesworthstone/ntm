package assign

import (
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestDefaultCapabilities(t *testing.T) {
	// Verify all agent types have capabilities
	agents := []tmux.AgentType{
		tmux.AgentClaude, tmux.AgentCodex, tmux.AgentGemini,
		tmux.AgentCursor, tmux.AgentWindsurf, tmux.AgentAider, tmux.AgentOllama,
	}
	for _, agent := range agents {
		if _, ok := DefaultCapabilities[agent]; !ok {
			t.Errorf("DefaultCapabilities missing agent %s", agent)
		}
	}
}

func TestCapabilityMatrix_GetScore(t *testing.T) {
	m := NewCapabilityMatrix()

	tests := []struct {
		name    string
		agent   tmux.AgentType
		task    TaskType
		wantMin float64
		wantMax float64
	}{
		{"claude refactor", tmux.AgentClaude, TaskRefactor, 0.9, 1.0},
		{"claude analysis", tmux.AgentClaude, TaskAnalysis, 0.85, 0.95},
		{"codex bug", tmux.AgentCodex, TaskBug, 0.85, 0.95},
		{"codex feature", tmux.AgentCodex, TaskFeature, 0.85, 0.95},
		{"gemini docs", tmux.AgentGemini, TaskDocs, 0.85, 0.95},
		{"unknown task defaults to 0.5", tmux.AgentClaude, TaskType("unknown"), 0.45, 0.55},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			score := m.GetScore(tc.agent, tc.task)
			if score < tc.wantMin || score > tc.wantMax {
				t.Errorf("GetScore(%s, %s) = %f, want in range [%f, %f]",
					tc.agent, tc.task, score, tc.wantMin, tc.wantMax)
			}
		})
	}
}

// TestOmpCapabilityProfile pins omp's documented basis (the per-task midpoint
// of the Claude and Codex profiles) and that assignment ranks omp panes like
// the other profiled frontier agents instead of the 0.5 unknown default.
func TestOmpCapabilityProfile(t *testing.T) {
	m := NewCapabilityMatrix()
	tasks := []TaskType{TaskRefactor, TaskAnalysis, TaskDocs, TaskDocumentation, TaskBug, TaskFeature, TaskTesting, TaskTask, TaskChore, TaskEpic}
	for _, task := range tasks {
		claude, codex, omp := m.GetScore(tmux.AgentClaude, task), m.GetScore(tmux.AgentCodex, task), m.GetScore(tmux.AgentOmp, task)
		mid := (claude + codex) / 2
		if omp < mid-0.0051 || omp > mid+0.0051 {
			t.Errorf("omp %s = %.2f, want the claude/codex midpoint %.3f", task, omp, mid)
		}
		if omp == 0.5 {
			t.Errorf("omp %s fell back to the neutral 0.5 default", task)
		}
	}
	if got := GetAgentScoreByString("oh-my-pi", "feature"); got != 0.88 {
		t.Errorf("GetAgentScoreByString(oh-my-pi, feature) = %.2f, want 0.88", got)
	}

	// Quality assignment: omp is the best candidate over a non-frontier
	// profile, and loses to the vendor that is strongest at the task.
	matcher := NewMatcher()
	pick := func(task TaskType, agents ...Agent) tmux.AgentType {
		t.Helper()
		result := matcher.AssignTasks([]Bead{{ID: "b1", Title: string(task), TaskType: task, Priority: 2}}, agents, StrategyQuality)
		if len(result) != 1 {
			t.Fatalf("expected one assignment for %s, got %d", task, len(result))
		}
		return result[0].Agent.AgentType
	}
	omp := Agent{ID: "omp", AgentType: tmux.AgentOmp, Idle: true}
	ollama := Agent{ID: "oll", AgentType: tmux.AgentOllama, Idle: true}
	if got := pick(TaskFeature, ollama, omp); got != tmux.AgentOmp {
		t.Errorf("feature: picked %s over omp, want omp", got)
	}
	if got := pick(TaskRefactor, omp, Agent{ID: "cc", AgentType: tmux.AgentClaude, Idle: true}); got != tmux.AgentClaude {
		t.Errorf("refactor: picked %s, want claude (0.95 > omp 0.85)", got)
	}
	if got := pick(TaskRefactor, omp, Agent{ID: "cod", AgentType: tmux.AgentCodex, Idle: true}); got != tmux.AgentOmp {
		t.Errorf("refactor: picked %s, want omp (0.85 > codex 0.75)", got)
	}
}

func TestCapabilityMatrix_Clamp(t *testing.T) {
	if got := clampScore(1.5); got != 1.0 {
		t.Errorf("clampScore(1.5) = %f, want 1.0", got)
	}
	if got := clampScore(-0.5); got != 0.0 {
		t.Errorf("clampScore(-0.5) = %f, want 0.0", got)
	}
}

func TestGetAgentScoreByString(t *testing.T) {
	tests := []struct {
		agent   string
		task    string
		wantMin float64
		wantMax float64
	}{
		{"claude", "refactor", 0.9, 1.0},
		{"cc", "analysis", 0.85, 0.95},
		{"codex", "bug", 0.85, 0.95},
		{"cod", "feature", 0.85, 0.95},
		{"gemini", "docs", 0.85, 0.95},
		{"gmi", "documentation", 0.85, 0.95},
	}

	for _, tc := range tests {
		t.Run(tc.agent+"/"+tc.task, func(t *testing.T) {
			score := GetAgentScoreByString(tc.agent, tc.task)
			if score < tc.wantMin || score > tc.wantMax {
				t.Errorf("GetAgentScoreByString(%s, %s) = %f, want in range [%f, %f]",
					tc.agent, tc.task, score, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestParseAgentType(t *testing.T) {
	tests := []struct {
		input string
		want  tmux.AgentType
	}{
		{"cc", tmux.AgentClaude},
		{"claude", tmux.AgentClaude},
		{"claude-code", tmux.AgentClaude},
		{"claude_code", tmux.AgentClaude},
		{"Claude", tmux.AgentClaude},
		{"CC", tmux.AgentClaude}, // uppercase short code
		{"cod", tmux.AgentCodex},
		{"codex", tmux.AgentCodex},
		{"codex-cli", tmux.AgentCodex},
		{"openai-codex", tmux.AgentCodex},
		{"Codex", tmux.AgentCodex},
		{"COD", tmux.AgentCodex}, // uppercase short code
		{"gmi", tmux.AgentGemini},
		{"gemini", tmux.AgentGemini},
		{"gemini_cli", tmux.AgentGemini},
		{"google-gemini", tmux.AgentGemini},
		{"Gemini", tmux.AgentGemini},
		{"GMI", tmux.AgentGemini}, // uppercase short code
		{"ws", tmux.AgentWindsurf},
		{"  codex-cli  ", tmux.AgentCodex},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := ParseAgentType(tc.input)
			if got != tc.want {
				t.Errorf("ParseAgentType(%s) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseAgentTypeUnknown(t *testing.T) {
	// Unknown agent types should return the lowercased input as-is
	tests := []struct {
		input string
		want  tmux.AgentType
	}{
		{"unknown_agent", tmux.AgentType("unknown_agent")},
		{"custom", tmux.AgentType("custom")},
		{"CUSTOM", tmux.AgentType("custom")}, // lowercased
		{"my-agent", tmux.AgentType("my-agent")},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := ParseAgentType(tc.input)
			if got != tc.want {
				t.Errorf("ParseAgentType(%s) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseTaskType(t *testing.T) {
	tests := []struct {
		input string
		want  TaskType
	}{
		// Bug type - all aliases
		{"bug", TaskBug},
		{"fix", TaskBug},
		{"broken", TaskBug},
		{"error", TaskBug},
		{"crash", TaskBug},
		// Feature type - all aliases
		{"feature", TaskFeature},
		{"implement", TaskFeature},
		{"add", TaskFeature},
		{"new", TaskFeature},
		// Testing type - all aliases
		{"test", TaskTesting},
		{"testing", TaskTesting},
		{"spec", TaskTesting},
		{"coverage", TaskTesting},
		// Docs type - all aliases
		{"docs", TaskDocs},
		{"doc", TaskDocs},
		{"documentation", TaskDocs},
		{"readme", TaskDocs},
		{"comment", TaskDocs},
		// Refactor type - all aliases
		{"refactor", TaskRefactor},
		{"refactoring", TaskRefactor},
		// Analysis type - all aliases
		{"analysis", TaskAnalysis},
		{"analyze", TaskAnalysis},
		{"investigate", TaskAnalysis},
		{"research", TaskAnalysis},
		{"design", TaskAnalysis},
		// Chore type
		{"chore", TaskChore},
		// Epic type
		{"epic", TaskEpic},
		// Unknown defaults to task
		{"unknown", TaskTask},
		{"random", TaskTask},
		// Case insensitivity
		{"BUG", TaskBug},
		{"FEATURE", TaskFeature},
		{"Docs", TaskDocs},
		{"REFACTOR", TaskRefactor},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := ParseTaskType(tc.input)
			if got != tc.want {
				t.Errorf("ParseTaskType(%s) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}
}

// TestResolveTaskType pins the ladder every assignment planner types work with:
// a specific issue type, else a specific label, else the title. A type that
// says no more than "task" (the generic default, or one ParseTaskType does not
// know) must not hide the labels and title.
func TestResolveTaskType(t *testing.T) {
	tests := []struct {
		name      string
		issueType string
		labels    []string
		title     string
		want      TaskType
	}{
		{"specific type beats title", "bug", nil, "Add retry to the parser", TaskBug},
		{"type is trimmed and case-folded", " Refactor ", nil, "Add retry", TaskRefactor},
		{"chore is specific", "chore", nil, "Fix crash", TaskChore},
		{"generic task falls to label", "task", []string{"lane", "docs"}, "misc", TaskDocs},
		{"generic task falls to title", "task", nil, "Fix broken spawn crash", TaskBug},
		{"unknown type falls to label", "question", []string{" testing "}, "misc", TaskTesting},
		{"unknown type falls to title", "story", nil, "Investigate the slow sync", TaskAnalysis},
		{"no type falls to title", "", nil, "Implement the new endpoint", TaskFeature},
		{"nothing specific stays task", "question", []string{"lane"}, "misc chores galore", TaskTask},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveTaskType(tc.issueType, tc.labels, tc.title); got != tc.want {
				t.Errorf("ResolveTaskType(%q, %q, %q) = %s, want %s", tc.issueType, tc.labels, tc.title, got, tc.want)
			}
		})
	}
}

func TestGlobalMatrix(t *testing.T) {
	// Verify global matrix is accessible and functional
	gm := GlobalMatrix()
	if gm == nil {
		t.Fatal("GlobalMatrix() returned nil")
	}

	// Should match the string-based convenience accessor
	score1 := GetAgentScoreByString("claude", "refactor")
	score2 := gm.GetScore(tmux.AgentClaude, TaskRefactor)
	if score1 != score2 {
		t.Errorf("GetAgentScoreByString != GlobalMatrix().GetScore: %f vs %f", score1, score2)
	}
}

func TestDefaultCapabilities_GrokAndOpencode(t *testing.T) {
	allTasks := []TaskType{
		TaskRefactor,
		TaskAnalysis,
		TaskDocs,
		TaskDocumentation,
		TaskBug,
		TaskFeature,
		TaskTesting,
		TaskTask,
		TaskChore,
		TaskEpic,
	}

	m := NewCapabilityMatrix()
	for _, agentType := range []tmux.AgentType{tmux.AgentGrok, tmux.AgentOpencode, tmux.AgentOmp, tmux.AgentAntigravity} {
		caps, ok := DefaultCapabilities[agentType]
		if !ok {
			t.Fatalf("DefaultCapabilities missing %q", agentType)
		}
		for _, task := range allTasks {
			score, exists := caps[task]
			if !exists {
				t.Errorf("DefaultCapabilities[%s] missing task %s", agentType, task)
			}
			if score <= 0.5 || score > 1.0 {
				t.Errorf("DefaultCapabilities[%s][%s] = %f, want calibrated score in (0.5, 1.0]", agentType, task, score)
			}
			if got := m.GetScore(agentType, task); got != score {
				t.Errorf("matrix.GetScore(%s, %s) = %f, want %f", agentType, task, got, score)
			}
		}
	}
}

func TestParseAgentType_GrokAndOpencode(t *testing.T) {
	tests := []struct {
		input string
		want  tmux.AgentType
	}{
		{"grok", tmux.AgentGrok},
		{"grok-build", tmux.AgentGrok},
		{"xai-grok-build", tmux.AgentGrok},
		{"GROK", tmux.AgentGrok},
		{"oc", tmux.AgentOpencode},
		{"opencode", tmux.AgentOpencode},
		{"opencode-cli", tmux.AgentOpencode},
		{"open-code", tmux.AgentOpencode},
		{"OC", tmux.AgentOpencode},
		{"omp", tmux.AgentOmp},
		{"oh-my-pi", tmux.AgentOmp},
		{"agy", tmux.AgentAntigravity},
		{"antigravity", tmux.AgentAntigravity},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			if got := ParseAgentType(tc.input); got != tc.want {
				t.Fatalf("ParseAgentType(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if score := GetAgentScoreByString(tc.input, "feature"); score <= 0.5 {
				t.Fatalf("GetAgentScoreByString(%q, \"feature\") = %f, want > 0.5", tc.input, score)
			}
		})
	}
}
