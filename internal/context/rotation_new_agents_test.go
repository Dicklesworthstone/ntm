package context

import (
	stdcontext "context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// claudeSettingsArg matches the single-quoted --settings JSON a Claude launch
// carries, including the shell's escaped form of an embedded single quote.
var claudeSettingsArg = regexp.MustCompile(`--settings '(?:[^']|'\\'')*'`)

func TestDeriveAgentTypeFromID_NewAgents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentID string
		want    string
	}{
		{"myproject__cursor_1", "cursor"},
		{"myproject__windsurf_2", "windsurf"},
		{"myproject__ws_2", "windsurf"},
		{"myproject__aider_3", "aider"},
		{"myproject__ollama_4", "ollama"},
		{"myproject__oc_1", "opencode"},
		{"myproject__grok_2", "grok"},
		{"myproject__agy_1", "antigravity"},
		{"myproject__cursor_1_variant", "cursor"},
	}

	for _, tt := range tests {
		t.Run(tt.agentID, func(t *testing.T) {
			got := deriveAgentTypeFromID(tt.agentID)
			if got != tt.want {
				t.Errorf("deriveAgentTypeFromID(%q) = %q, want %q", tt.agentID, got, tt.want)
			}
		})
	}
}

func TestAgentTypeShort_NewAgents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentType string
		want      string
	}{
		{"cursor", "cursor"},
		{"windsurf", "windsurf"},
		{"ws", "windsurf"},
		{"aider", "aider"},
		{"ollama", "ollama"},
		{"opencode", "oc"},
		{"oc", "oc"},
		{"grok", "grok"},
		{"antigravity", "agy"},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			got := agentTypeShort(tt.agentType)
			if got != tt.want {
				t.Errorf("agentTypeShort(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

func TestAgentTypeLong_NewAgents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		shortType string
		want      string
	}{
		{"cursor", "cursor"},
		{"windsurf", "windsurf"},
		{"ws", "windsurf"},
		{"aider", "aider"},
		{"ollama", "ollama"},
		{"oc", "opencode"},
		{"opencode", "opencode"},
		{"grok", "grok"},
		{"agy", "antigravity"},
	}

	for _, tt := range tests {
		t.Run(tt.shortType, func(t *testing.T) {
			got := agentTypeLong(tt.shortType)
			if got != tt.want {
				t.Errorf("agentTypeLong(%q) = %q, want %q", tt.shortType, got, tt.want)
			}
		})
	}
}

func TestDefaultPaneSpawnerGetAgentCommand_NewAgents(t *testing.T) {
	t.Parallel()

	// Without config
	spawner := NewDefaultPaneSpawner(nil)
	defaults := config.DefaultAgentTemplates()

	tests := []struct {
		agentType string
		want      string
	}{
		{"cursor", defaults.Cursor},
		{"windsurf", defaults.Windsurf},
		{"ws", defaults.Windsurf},
		{"aider", defaults.Aider},
		{"ollama", defaults.Ollama},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			got := spawner.getAgentCommand(tt.agentType)
			if got != tt.want {
				t.Errorf("getAgentCommand(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

func TestDefaultPaneSpawner_RestoresLaunchSpec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
		variant   string
		nilConfig bool
		want      []string
	}{
		{"claude_model_effort", "claude", "opus@high", false, []string{"claude --dangerously-skip-permissions", "--model '" + config.DefaultModels().Claude["opus"] + "'", "--effort 'high'", "--settings ", "safety claude-hook"}},
		{"custom_codex_model", "codex", "private_model_2026@medium", false, []string{"codex --dangerously-bypass-approvals-and-sandbox", "-m 'private_model_2026'", "model_reasoning_effort='medium'"}},
		{"bare_custom_model", "codex", "private-model", false, []string{"-m 'private-model'"}},
		{"default_without_config", "codex", "", true, []string{"codex --dangerously-bypass-approvals-and-sandbox", "-m '" + config.DefaultCodexModel + "'"}},
		{"cursor_cli_without_config", "cursor", "", true, []string{"cursor-agent --yolo"}},
		{"omp_model_effort", "omp", "private-model@high", true, []string{"omp --auto-approve", "--model 'private-model'", "--thinking 'high'"}},
		{"opencode_cli", "oc", "custom-model", true, []string{"opencode", "'custom-model'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, logPath := setupRotationTmux(t)
			cfg := config.Default()
			if tc.nilConfig {
				cfg = nil
			}
			spawner := NewDefaultPaneSpawner(cfg)
			paneID, err := spawner.SpawnAgent("test", tc.agentType, 7, tc.variant, workDir)
			if err != nil {
				t.Fatalf("SpawnAgent() error = %v", err)
			}
			if paneID != "%99" {
				t.Fatalf("SpawnAgent() pane = %q, want %%99", paneID)
			}
			commands, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(commands)
			// The hooks JSON a Claude launch carries ends in "}}" by nature;
			// look for template markers everywhere else.
			if bare := claudeSettingsArg.ReplaceAllString(log, "--settings <json>"); strings.Contains(bare, "{{") || strings.Contains(bare, "}}") {
				t.Errorf("unrendered template reached tmux: %s", log)
			}
			for _, want := range tc.want {
				if !strings.Contains(log, want) {
					t.Errorf("launch missing %q:\n%s", want, log)
				}
			}
			if !strings.Contains(log, "test__"+agentTypeShort(tc.agentType)+"_7") {
				t.Errorf("replacement title lost logical agent index: %s", log)
			}
		})
	}
}

func TestDefaultPaneSpawner_RestoresPersona(t *testing.T) {
	workDir, logPath := setupRotationTmux(t)
	if err := os.MkdirAll(filepath.Join(workDir, ".ntm"), 0755); err != nil {
		t.Fatal(err)
	}
	personaConfig := `[[personas]]
name = "rotation-reviewer"
agent_type = "codex"
model = "private-model"
reasoning_effort = "high"
system_prompt = "Review changes against the project's correctness requirements."
`
	if err := os.WriteFile(filepath.Join(workDir, ".ntm", "personas.toml"), []byte(personaConfig), 0644); err != nil {
		t.Fatal(err)
	}
	spawner := NewDefaultPaneSpawner(config.Default())
	if _, err := spawner.SpawnAgent("test", "codex", 1, "rotation-reviewer", workDir); err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-m 'private-model'", "model_reasoning_effort='high'", "CODEX_SYSTEM_PROMPT="} {
		if !strings.Contains(string(commands), want) {
			t.Errorf("persona launch missing %q:\n%s", want, commands)
		}
	}
	if strings.Contains(string(commands), "-m 'rotation-reviewer'") {
		t.Errorf("persona name was launched as a model: %s", commands)
	}
	var launch *tmux.AgentLaunchSpec
	for _, line := range strings.Split(string(commands), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "set-option" || !strings.Contains(line, tmux.PaneLaunchSpecOption+" ") {
			continue
		}
		encoded, err := base64.StdEncoding.DecodeString(fields[len(fields)-1])
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			PaneID string               `json:"pane_id"`
			Spec   tmux.AgentLaunchSpec `json:"spec"`
		}
		if err := json.Unmarshal(encoded, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.PaneID != "%99" {
			t.Fatalf("persona launch was bound to another physical pane: %+v", saved)
		}
		launch = &saved.Spec
	}
	if launch == nil || launch.Persona != "rotation-reviewer" || !filepath.IsAbs(launch.SystemPromptFile) {
		t.Fatalf("persona launch lost its durable prompt binding: %+v", launch)
	}
	prompt, err := os.ReadFile(launch.SystemPromptFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(prompt)) != "Review changes against the project's correctness requirements." || launch.SystemPromptSHA256 != fmt.Sprintf("%x", sha256.Sum256(prompt)) {
		t.Fatalf("persona launch did not preserve exact prepared prompt content and digest: %+v, %q", launch, prompt)
	}
	if !strings.Contains(launch.Command, "cat "+tmux.ShellQuote(launch.SystemPromptFile)) || !strings.Contains(string(commands), launch.Command) {
		t.Fatalf("actual launch did not use the durably recorded persona prompt: %+v\n%s", launch, commands)
	}
}

func TestDefaultPaneSpawner_ReplaysDurableLaunchInsteadOfTitleOrCurrentConfig(t *testing.T) {
	workDir, logPath := setupRotationTmux(t)
	t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
	worktree := filepath.Join(workDir, "agent worktree")
	if err := os.MkdirAll(worktree, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROTATION_PREDECESSOR_CWD", worktree)
	spec := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude,
		Command: "/custom/agent-wrapper --model 'private-model' --effort high --persona 'creation-time persona'",
		Model:   "private-model", Persona: "architect", ReasoningEffort: "high",
	}
	record, err := json.Marshal(struct {
		PaneID string               `json:"pane_id"`
		Spec   tmux.AgentLaunchSpec `json:"spec"`
	}{PaneID: "%1", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROTATION_LAUNCH_SPEC", base64.StdEncoding.EncodeToString(record))
	cfg := config.Default()
	cfg.Agents.Claude = "invalid current template {{.Missing"
	spawner := NewDefaultPaneSpawner(cfg)
	original := tmux.Pane{ID: "%1", PID: 123, Title: "test__cc_1_architect", Type: tmux.AgentClaude, Command: "node", Variant: "architect"}
	pane, err := spawner.SpawnReplacementContext(stdcontext.Background(), "test", original, 1, workDir, nil)
	if err != nil || pane.ID != "%99" || pane.PID != 321 {
		t.Fatalf("replacement = %+v, %v", pane, err)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(commands), spec.Command) || strings.Contains(string(commands), "invalid current template") {
		t.Fatalf("launch did not preserve exact creation command:\n%s", commands)
	}
	if !strings.Contains(string(commands), "split-window -b -t %1 ") || !strings.Contains(string(commands), "select-layout -t %99 tiled") {
		t.Fatalf("replacement did not preserve its predecessor's physical window and pane slot:\n%s", commands)
	}
	if !strings.Contains(string(commands), "-c "+worktree) || !strings.Contains(string(commands), "cd "+tmux.ShellQuote(worktree)) {
		t.Fatalf("replacement lost its predecessor's worktree in favor of caller directory %s:\n%s", workDir, commands)
	}
	foundRecord := false
	for _, line := range strings.Split(string(commands), "\n") {
		if !strings.Contains(line, tmux.PaneLaunchSpecOption+" ") {
			continue
		}
		fields := strings.Fields(line)
		if fields[0] != "set-option" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(fields[len(fields)-1])
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			PaneID string               `json:"pane_id"`
			Spec   tmux.AgentLaunchSpec `json:"spec"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.PaneID != "%99" || saved.Spec.Command != spec.Command || saved.Spec.Persona != "architect" {
			t.Fatalf("replacement saved incorrect launch metadata: %+v", saved)
		}
		foundRecord = true
	}
	if !foundRecord {
		t.Fatal("replacement lost durable launch metadata")
	}
}

func TestDefaultPaneSpawner_LegacyIsolationRecordsAbsoluteTokenReference(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	tokenFile := filepath.Join(workDir, "setup-token")
	if err := os.WriteFile(tokenFile, []byte("test-token-reference-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Agents.ClaudeIsolateCredentials = true
	cfg.Agents.ClaudeTokenFile = "setup-token"
	spec, err := NewDefaultPaneSpawner(cfg).agentLaunchSpec("test", "claude", 1, "", workDir)
	if err != nil {
		t.Fatalf("legacy launch specification: %v", err)
	}
	if !spec.ClaudeIsolateCredentials || spec.ClaudeTokenFile != tokenFile {
		t.Fatalf("token reference = %q, isolation=%v; want %q", spec.ClaudeTokenFile, spec.ClaudeIsolateCredentials, tokenFile)
	}
	if err := spec.ValidateReplay(tmux.AgentClaude); err != nil {
		t.Fatalf("resolved token reference is not replayable: %v", err)
	}
	if strings.Contains(spec.Command, "test-token-reference-only") {
		t.Fatal("token value leaked into durable command")
	}
}

func TestDefaultPaneSpawner_RejectsUnreadableOrIncompleteLaunchBeforeReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		encoded string
		readErr bool
		want    string
	}{
		{"corrupt", "invalid base64", false, "reading original launch settings"},
		{"read_failure", "", true, "reading original launch settings"},
		{"wrong_provider", base64.StdEncoding.EncodeToString([]byte(`{"pane_id":"%1","spec":{"version":1,"agent_type":"cod","command":"codex"}}`)), false, "does not match"},
		{"omitted_environment", base64.StdEncoding.EncodeToString([]byte(`{"pane_id":"%1","spec":{"version":1,"agent_type":"cc","command":"claude","omitted_env":["API_KEY"]}}`)), false, "API_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, logPath := setupRotationTmux(t)
			t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
			t.Setenv("ROTATION_LAUNCH_SPEC", tc.encoded)
			if tc.readErr {
				t.Setenv("ROTATION_SPEC_ERROR", "1")
			}
			spawner := NewDefaultPaneSpawner(config.Default())
			original := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node"}
			pane, err := spawner.SpawnReplacementContext(stdcontext.Background(), "test", original, 1, workDir, nil)
			if err == nil || pane.ID != "" || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("replacement = %+v, %v; want %q", pane, err, tc.want)
			}
			commands, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(commands), "split-window") || strings.Contains(string(commands), "send-keys") {
				t.Fatalf("invalid launch metadata mutated tmux:\n%s", commands)
			}
		})
	}
}

func TestDefaultPaneSpawner_ObservesReadinessAndHandoffSubmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterShell bool
		wantErr    string
	}{
		{name: "working_after_submission"},
		{name: "agent_exits_during_delivery", afterShell: true, wantErr: "exited during handoff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, logPath := setupRotationTmux(t)
			t.Setenv("ROTATION_RECORD_DELIVERY", "1")
			t.Setenv("ROTATION_READY_CAPTURE", rotationReadyClaudeScreen)
			t.Setenv("ROTATION_AFTER_CAPTURE", "Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on")
			if tc.afterShell {
				t.Setenv("ROTATION_AFTER_SHELL", "1")
			}
			for suffix, value := range map[string]string{".type": "cc", ".title": "test__cc_1", ".launched": "1"} {
				if err := os.WriteFile(logPath+suffix, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			spawner := NewDefaultPaneSpawner(config.Default())
			expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"}
			err := spawner.DeliverHandoffContext(stdcontext.Background(), "test", expected, "Handoff context: continue the durable scheduler task.", nil)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("handoff error = %v, want %q", err, tc.wantErr)
			}
			commands, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(commands), "\n")
			capturesBeforePaste := 0
			for _, line := range lines {
				if strings.HasPrefix(line, "paste-buffer ") {
					break
				}
				if strings.HasPrefix(line, "capture-pane ") {
					capturesBeforePaste++
				}
			}
			if capturesBeforePaste < 2 || !strings.Contains(string(commands), "paste-buffer") || strings.Contains(string(commands), "kill-pane") {
				t.Fatalf("handoff skipped stable readiness or retired a pane directly:\n%s", commands)
			}
		})
	}
}

// A provider can acquire jobs while the beforeSubmit journal write is blocked.
// The transport must refuse the paste and preserve that process on cleanup.
func TestDefaultRotationTransportPreservesJobsStartedBeforeHandoff(t *testing.T) {
	_, logPath := setupRotationTmux(t)
	t.Setenv("ROTATION_CAPTURE", rotationReadyClaudeScreen)
	for suffix, value := range map[string]string{".type": "cc", ".title": "test__cc_1", ".launched": "1"} {
		if err := os.WriteFile(logPath+suffix, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expected := tmux.Pane{ID: "%99", PID: 321, Type: tmux.AgentClaude, Command: "node"}
	spawner := NewDefaultPaneSpawner(config.Default())
	err := spawner.DeliverHandoffContext(t.Context(), "test", expected, "Continue the scheduler task", func(stdcontext.Context) error {
		t.Setenv("ROTATION_CAPTURE", "❯\n⏵⏵ bypass permissions on · 1 shell, 1 monitor · ↓ to manage\n")
		return nil
	})
	if err == nil || !handoffNotSubmitted(err) || !strings.Contains(err.Error(), "background jobs") {
		t.Fatalf("handoff should have been declined before input: %v", err)
	}
	if err := spawner.KillRotationPaneContext(t.Context(), "test", expected); err == nil {
		t.Fatal("cleanup retired a replacement with live jobs")
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "paste-buffer") || strings.Contains(string(commands), "kill-pane") {
		t.Fatalf("busy rotation pane was mutated:\n%s", commands)
	}
	t.Setenv("ROTATION_CAPTURE", rotationReadyClaudeScreen)
	if err := spawner.KillRotationPaneContext(t.Context(), "test", expected); err != nil {
		t.Fatalf("retirement after jobs finish: %v", err)
	}
}

func TestConfirmRotationDefaultTransportPreservesSourceOnSummaryEcho(t *testing.T) {
	workDir, logPath := setupRotationTmux(t)
	t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
	t.Setenv("ROTATION_CAPTURE_REQUEST", "1")
	t.Setenv("ROTATION_READY_CAPTURE", rotationReadyClaudeScreen)
	const agentID = "test__cc_1_architect"
	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent(agentID, "%1", "claude-opus-4")
	monitor.RecordMessage(agentID, 1000, 1000)
	original := *monitor.GetState(agentID)
	cfg := config.DefaultContextRotationConfig()
	cfg.TryCompactFirst = false
	r := NewRotator(RotatorConfig{
		Monitor: monitor, Spawner: NewDefaultPaneSpawner(config.Default()), Config: cfg,
		Summary: NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: 600 * time.Millisecond}),
	})
	r.EnqueuePendingRotation("test", agentID, "%1", 95, nil, workDir)
	result := r.ConfirmRotationContext(stdcontext.Background(), agentID, ConfirmRotate, 0)
	if result.Success || !strings.Contains(result.Error, "complete handoff summary") || !strings.Contains(result.Error, "original agent preserved") {
		t.Fatalf("summary echo result = %+v", result)
	}
	if current := monitor.GetState(agentID); current == nil || *current != original {
		t.Fatalf("summary echo reset original monitor: %+v", current)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "split-window") || strings.Contains(string(commands), "kill-pane") {
		t.Fatalf("summary echo replaced the source:\n%s", commands)
	}
}

// bd-3g318: TestConfirmRotationDefaultTransportPreservesSourceOnSummaryEcho
// failed on a loaded host with "observe pane %1: context deadline exceeded" or
// "capture original agent handoff response: context deadline exceeded". The
// summary wait's budget had ended while a tmux observation was in flight, and
// the wait reported the interrupted observation instead of its own outcome
// (no complete handoff summary arrived in time). The same budget reached tmux
// as an expired deadline, which tmux's circuit breaker counts as a wedged
// server (bd-b1b6m). Both waits must report their own end and hand tmux a
// cancellation. Each observation here blocks until the budget ends, so the
// interruption is certain rather than load-dependent.
func TestRotationWaitsReportTheirBudgetWhenItEndsMidObservation(t *testing.T) {
	expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node"}
	for _, stage := range []string{"summary_list", "summary_capture", "ready_list", "ready_capture"} {
		t.Run(stage, func(t *testing.T) {
			var observed error
			block := func(ctx stdcontext.Context) error {
				<-ctx.Done()
				observed = ctx.Err()
				return ctx.Err()
			}
			list := func(ctx stdcontext.Context, _ string) ([]tmux.Pane, error) {
				if strings.HasSuffix(stage, "_list") {
					return nil, block(ctx)
				}
				return []tmux.Pane{expected}, nil
			}
			visible := func(ctx stdcontext.Context, _ string) (string, error) {
				if stage == "ready_capture" {
					return "", block(ctx)
				}
				return rotationReadyClaudeScreen, nil
			}
			output := func(ctx stdcontext.Context, _ string, _ int) (string, error) {
				if stage == "summary_capture" {
					return "", block(ctx)
				}
				return "", nil
			}

			var err error
			want := "did not become ready"
			if strings.HasPrefix(stage, "summary") {
				summary := NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: 50 * time.Millisecond})
				_, err = waitForRotationSummary(t.Context(), "test", "test__cc_1", expected, summary, "NTM_START_x", "NTM_END_x", time.Millisecond, list, output, visible, nil)
				want = "original agent did not return a complete handoff summary"
			} else {
				_, err = waitForRotationReady(t.Context(), "test", expected, 50*time.Millisecond, time.Millisecond, list, visible)
			}
			if err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, stdcontext.DeadlineExceeded) {
				t.Fatalf("wait error = %v, want %q ending in the wait's deadline", err, want)
			}
			if !errors.Is(observed, stdcontext.Canceled) || tmux.ClassifyCommandError(observed).Infrastructure {
				t.Fatalf("the wait's budget reached tmux as %v; want a cancellation the circuit breaker does not count", observed)
			}
		})
	}
}

// S3-F4: when a wait's budget ends, the wait reports its own outcome and its
// own error (bd-3g318), but it dropped what it had found by then. A
// compaction whose readiness wait ran out reported only "original agent did
// not become ready for compaction: context deadline exceeded", without the
// readiness wait's last reason (the pane was still at a shell), and a handoff
// summary whose final readiness check ran out lost the reason the same way.
// The reason is kept, and the error still ends in the wait's deadline.
func TestRotationWaitsKeepWhatTheyFoundWhenTheBudgetEnds(t *testing.T) {
	t.Run("compaction readiness", func(t *testing.T) {
		atShell := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "zsh"}
		list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{atShell}, nil }
		capture := func(stdcontext.Context, string) (string, error) { return rotationReadyClaudeScreen, nil }
		send := func(stdcontext.Context, string, string, bool) error {
			t.Fatal("compaction was submitted to a pane that never became ready")
			return nil
		}
		usage := func(stdcontext.Context, string, *TranscriptUsage) (*TranscriptUsage, error) {
			t.Fatal("usage read before the pane became ready")
			return nil, nil
		}
		compactor := NewCompactor(NewContextMonitor(DefaultMonitorConfig()), CompactorConfig{})
		result := runNativeCompaction(t.Context(), "test", atShell, CompactionCommand{Command: "/compact", Method: CompactionBuiltin}, compactor,
			50*time.Millisecond, time.Millisecond, list, capture, send, usage)
		if result == nil || result.Success || !strings.Contains(result.Error, "original agent did not become ready for compaction") ||
			!strings.Contains(result.Error, "pane is still at a shell or has no foreground command") ||
			!strings.HasSuffix(result.Error, stdcontext.DeadlineExceeded.Error()) {
			t.Fatalf("compaction result = %+v, want the wait's outcome with the reason it was still waiting", result)
		}
	})
	t.Run("handoff summary readiness", func(t *testing.T) {
		expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node"}
		list := func(stdcontext.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{expected}, nil }
		// The summary is complete, but the input prompt never returns.
		output := func(stdcontext.Context, string, int) (string, error) {
			return "NTM_START_x\n## CURRENT TASK\nrotate the agent\n## PROGRESS\nsummary written\nNTM_END_x\n", nil
		}
		visible := func(stdcontext.Context, string) (string, error) { return "", nil }
		summary := NewSummaryGenerator(SummaryGeneratorConfig{PromptTimeout: 50 * time.Millisecond})
		_, err := waitForRotationSummary(t.Context(), "test", "test__cc_1", expected, summary, "NTM_START_x", "NTM_END_x", time.Millisecond, list, output, visible, nil)
		if err == nil || !strings.Contains(err.Error(), "original agent did not return a complete handoff summary") ||
			!strings.Contains(err.Error(), "agent has not drawn its input prompt") || !errors.Is(err, stdcontext.DeadlineExceeded) {
			t.Fatalf("summary wait error = %v, want the wait's outcome with the reason it was still waiting, ending in its deadline", err)
		}
	})
	t.Run("readiness seen once", func(t *testing.T) {
		// The prompt is ready on the first observation; the next one is
		// interrupted by the budget. The reason read "" ("did not become
		// ready: : context deadline exceeded").
		expected := tmux.Pane{ID: "%1", PID: 123, Type: tmux.AgentClaude, Command: "node"}
		lists := 0
		list := func(ctx stdcontext.Context, _ string) ([]tmux.Pane, error) {
			if lists++; lists > 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []tmux.Pane{expected}, nil
		}
		visible := func(stdcontext.Context, string) (string, error) { return rotationReadyClaudeScreen, nil }
		_, err := waitForRotationReady(t.Context(), "test", expected, 50*time.Millisecond, time.Millisecond, list, visible)
		if err == nil || !strings.Contains(err.Error(), "did not become ready: the input prompt was observed but has not held across observations") ||
			!errors.Is(err, stdcontext.DeadlineExceeded) {
			t.Fatalf("readiness wait error = %v, want the reason it was still waiting, ending in its deadline", err)
		}
	})
}

func TestNativeCompactionRejectsProviderInAnotherSession(t *testing.T) {
	workDir, logPath := setupRotationTmux(t)
	t.Setenv("HOME", workDir)
	t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
	t.Setenv("ROTATION_GLOBAL_CONFLICT", "1")
	t.Setenv("ROTATION_CAPTURE", rotationReadyClaudeScreen)
	transcript := filepath.Join(workDir, ".claude", "projects", MungeProjectPath(workDir), "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte(`{"type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":150000}}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1_architect", "%1", "claude-opus-4")
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: NewDefaultPaneSpawner(config.Default()), Config: config.DefaultContextRotationConfig()})
	result := r.tryCompactionContext(t.Context(), "test", "test__cc_1_architect", "%1", tmux.AgentClaude)
	if result == nil || result.Success || !strings.Contains(result.Error, "compaction requires a proven worker binding") {
		t.Fatalf("unbound Claude attribution = %+v", result)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "list-panes -a") || strings.Contains(string(commands), "send-keys") || strings.Contains(string(commands), "paste-buffer") {
		t.Fatalf("unbound transcript allowed attribution or compaction input:\n%s", commands)
	}
}

// TestNativeCompactionBindsThroughTheAgentProcess verifies the swarm layout
// that the directory rule must refuse (another Claude pane, in another
// session, shares the project directory) still compacts when the pane's own
// agent process names its session transcript: the baseline and the
// post-compaction reading both come from exactly that transcript.
func TestNativeCompactionBindsThroughTheAgentProcess(t *testing.T) {
	workDir, logPath := setupRotationTmux(t)
	t.Setenv("HOME", workDir)
	t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
	t.Setenv("ROTATION_GLOBAL_CONFLICT", "1")
	t.Setenv("ROTATION_CAPTURE", rotationReadyClaudeScreen)
	transcript := filepath.Join(workDir, ".claude", "projects", MungeProjectPath(workDir), "bound-session.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	// Native accounting timestamps, rather than file mtimes, establish freshness.
	written := time.Now().Add(-5 * time.Second)
	if err := os.WriteFile(transcript, []byte(`{"timestamp":"`+written.UTC().Format(time.RFC3339Nano)+`","sessionId":"bound-session","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":150000}}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The baseline must predate the compaction's own write.
	if err := os.Chtimes(transcript, written, written); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROTATION_COMPACTED_TRANSCRIPT", transcript)
	t.Setenv("ROTATION_COMPACTED_LINE", `{"timestamp":"`+time.Now().UTC().Format(time.RFC3339Nano)+`","sessionId":"bound-session","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":30000}}}`)

	original := paneProcessTranscriptUsage
	t.Cleanup(func() { paneProcessTranscriptUsage = original })
	reads := 0
	paneProcessTranscriptUsage = func(ctx stdcontext.Context, agentType string, panePID int) (*TranscriptUsage, bool) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("process transcript discovery lost the compaction deadline")
		}
		if agentType != "claude" || panePID != 123 {
			return nil, false
		}
		reads++
		usage, err := ReadLatestTranscriptUsage(transcript)
		if usage != nil {
			usage.ProviderSessionID = "bound-session"
		}
		return usage, err == nil && usage != nil
	}

	monitor := NewContextMonitor(DefaultMonitorConfig())
	monitor.RegisterAgent("test__cc_1_architect", "%1", "claude-opus-4")
	r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: NewDefaultPaneSpawner(config.Default()), Config: config.DefaultContextRotationConfig()})
	ctx, cancel := stdcontext.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result := r.tryCompactionContext(ctx, "test", "test__cc_1_architect", "%1", tmux.AgentClaude)
	if result == nil || !result.Success || result.Method != CompactionBuiltin || result.TokensBefore != 150000 || result.TokensAfter != 30000 {
		t.Fatalf("process-bound compaction = %+v, want builtin success 150000 -> 30000", result)
	}
	if reads < 4 {
		t.Fatalf("compaction did not rebind before input and both stable outcome reads: %d", reads)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "list-panes -a") {
		t.Fatalf("an exact process binding still fell back to directory attribution:\n%s", commands)
	}
}

func TestNativeCompactionRejectsChangedClaudeBinding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		changeAfter int
		missing     bool
		wantSubmit  bool
	}{
		{name: "session changes before input", changeAfter: 1},
		{name: "session changes after input", changeAfter: 2, wantSubmit: true},
		{name: "binding disappears after input", changeAfter: 2, missing: true, wantSubmit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, logPath := setupRotationTmux(t)
			t.Setenv("ROTATION_ORIGINAL_PRESENT", "1")
			t.Setenv("ROTATION_CAPTURE", rotationReadyClaudeScreen)
			transcript := filepath.Join(workDir, "bound-session.jsonl")
			before := fmt.Sprintf(`{"timestamp":%q,"sessionId":"bound-session","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":150000}}}`,
				time.Now().Add(-5*time.Second).UTC().Format(time.RFC3339Nano))
			if err := os.WriteFile(transcript, []byte(before+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ROTATION_COMPACTED_TRANSCRIPT", transcript)
			t.Setenv("ROTATION_COMPACTED_LINE", fmt.Sprintf(`{"timestamp":%q,"sessionId":"bound-session","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":30000}}}`,
				time.Now().UTC().Format(time.RFC3339Nano)))

			original := paneProcessTranscriptUsage
			t.Cleanup(func() { paneProcessTranscriptUsage = original })
			reads := 0
			paneProcessTranscriptUsage = func(ctx stdcontext.Context, agentType string, panePID int) (*TranscriptUsage, bool) {
				if agentType != "claude" || panePID != 123 {
					t.Fatalf("unexpected compaction attribution: %s pid=%d", agentType, panePID)
				}
				reads++
				if reads > tc.changeAfter && tc.missing {
					return nil, false
				}
				reading, err := ReadLatestTranscriptUsage(transcript)
				if reading != nil {
					reading.ProviderSessionID = "bound-session"
					if reads > tc.changeAfter {
						// The physical pane and transcript pathname stay fixed.
						reading.ProviderSessionID = "another-session"
					}
				}
				return reading, err == nil && reading != nil
			}

			monitor := NewContextMonitor(DefaultMonitorConfig())
			monitor.RegisterAgent("test__cc_1_architect", "%1", "claude-opus-4")
			r := NewRotator(RotatorConfig{Monitor: monitor, Spawner: NewDefaultPaneSpawner(config.Default()), Config: config.DefaultContextRotationConfig()})
			ctx, cancel := stdcontext.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result := r.tryCompactionContext(ctx, "test", "test__cc_1_architect", "%1", tmux.AgentClaude)
			if result == nil || result.Success || reads <= tc.changeAfter {
				t.Fatalf("changed native binding accepted: result=%+v reads=%d", result, reads)
			}
			if !tc.wantSubmit && !strings.Contains(result.Error, "session changed") {
				t.Fatalf("pre-input failure did not identify the session change: %+v", result)
			}
			commands, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			submitted := strings.Contains(string(commands), "/compact")
			if submitted != tc.wantSubmit || strings.Contains(string(commands), "list-panes -a") {
				t.Fatalf("compaction input=%v, want %v; commands:\n%s", submitted, tc.wantSubmit, commands)
			}
		})
	}
}

func TestDefaultPaneSpawner_RejectsInvalidLaunchBeforePaneCreation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		variant string
		wantErr string
	}{
		{"invalid_template", "codex {{.Missing", "", "preparing replacement agent"},
		{"dropped_model", "codex --default", "private-model", "model override"},
		{"dropped_effort", "codex -m {{shellQuote .Model}}", "private-model@high", "reasoning effort"},
		{"empty_template", "{{if false}}codex{{end}}", "", "rendered empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, logPath := setupRotationTmux(t)
			cfg := config.Default()
			cfg.Agents.Codex = tc.command
			spawner := NewDefaultPaneSpawner(cfg)
			paneID, err := spawner.SpawnAgent("test", "codex", 1, tc.variant, workDir)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("SpawnAgent() = %q, %v, want error containing %q", paneID, err, tc.wantErr)
			}
			if _, err := os.Stat(logPath); !os.IsNotExist(err) {
				t.Fatalf("tmux was invoked before invalid launch was rejected: %v", err)
			}
		})
	}
}

func TestDefaultPaneSpawner_RejectsAmbiguousPersonaVariant(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
		variant   string
		alias     string
		model     string
	}{
		{name: "default_architect_alias", agentType: "claude", variant: "architect"},
		{name: "custom_alias", agentType: "codex", variant: "rotation-reviewer", alias: "rotation-reviewer", model: "selected-model"},
		{name: "custom_full_model", agentType: "codex", variant: "rotation-reviewer", alias: "custom", model: "rotation-reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, logPath := setupRotationTmux(t)
			cfg := config.Default()
			if tc.alias != "" {
				cfg.Models.Codex[tc.alias] = tc.model
				if err := os.MkdirAll(filepath.Join(workDir, ".ntm"), 0755); err != nil {
					t.Fatal(err)
				}
				const conflictingPersona = `[[personas]]
name = "rotation-reviewer"
agent_type = "codex"
model = "different-persona-model"
system_prompt = "This prompt must not be injected into a model-only agent."
`
				if err := os.WriteFile(filepath.Join(workDir, ".ntm", "personas.toml"), []byte(conflictingPersona), 0644); err != nil {
					t.Fatal(err)
				}
			}
			spawner := NewDefaultPaneSpawner(cfg)
			paneID, err := spawner.SpawnAgent("test", tc.agentType, 1, tc.variant, workDir)
			if err == nil || !strings.Contains(err.Error(), "ambiguous replacement variant") {
				t.Fatalf("SpawnAgent() = %q, %v, want explicit ambiguity error", paneID, err)
			}
			if _, err := os.Stat(logPath); !os.IsNotExist(err) {
				t.Fatalf("tmux was invoked for an ambiguous launch selection: %v", err)
			}
		})
	}
}

// Exercise the production PaneSpawner against a recording tmux executable so
// tests cover the command actually sent to the pane, including preflight order.
func setupRotationTmux(t *testing.T) (workDir, logPath string) {
	t.Helper()
	workDir = t.TempDir()
	originalPending, originalHistory := DefaultPendingRotationStore, DefaultRotationHistoryStore
	DefaultPendingRotationStore = NewPendingRotationStoreWithPath(filepath.Join(workDir, "pending.jsonl"))
	DefaultRotationHistoryStore = NewRotationHistoryStoreWithPath(filepath.Join(workDir, "rotations.jsonl"))
	t.Cleanup(func() {
		DefaultPendingRotationStore, DefaultRotationHistoryStore = originalPending, originalHistory
	})
	logPath = filepath.Join(workDir, "tmux.log")
	stub := filepath.Join(workDir, "tmux")
	const script = `#!/bin/sh
printf '%s\n' "$*" >> "$ROTATION_TMUX_LOG"
target=
previous=
for value do
  if [ "$previous" = -t ]; then target="$value"; fi
  previous="$value"
done
token_file="$ROTATION_TMUX_LOG.token.${target#%}"
case "$1" in
  list-windows) printf '0\n' ;;
  split-window) printf '%%99\n' ;;
  display-message)
    case "$*" in
      *'#{socket_path}'*) printf '%s\t4242\trotation-fixture\t%s\n' "$ROTATION_TMUX_LOG.socket" "$target" ;;
      *'#{@ntm_rotation_token}'*) printf '['; if [ -f "$token_file" ]; then cat "$token_file"; fi; printf ']\n' ;;
      *'#{pane_current_path}'*) printf '%s\n' "$ROTATION_PREDECESSOR_CWD" ;;
      *) printf '0\n' ;;
    esac
    ;;
  if-shell)
    for value do
      case "$value" in
        'set-option -p -u '*) : > "$token_file" ;;
        'set-option -p -t '*) printf '%s' "${value##* }" > "$token_file" ;;
      esac
    done
    ;;
  select-pane)
    for value do last="$value"; done
    printf '%s' "$last" > "$ROTATION_TMUX_LOG.title"
    ;;
  set-option)
    case "$*" in
      *'@ntm_agent_type '*)
        for value do last="$value"; done
        printf '%s' "$last" > "$ROTATION_TMUX_LOG.type"
        ;;
    esac
    ;;
  list-panes)
    prefix=
    case " $* " in *' -a '*) prefix=test_NTM_SEP_ ;; esac
    if [ "$ROTATION_ORIGINAL_PRESENT" = 1 ]; then
      token=
      if [ -f "$ROTATION_TMUX_LOG.token.1" ]; then token=$(cat "$ROTATION_TMUX_LOG.token.1"); fi
      printf '%s%%1_NTM_SEP_1_NTM_SEP_test__cc_1_architect_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_123_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$prefix" "$token"
    fi
    if [ -n "$prefix" ] && [ "$ROTATION_GLOBAL_CONFLICT" = 1 ]; then
      printf 'other_NTM_SEP_%%2_NTM_SEP_1_NTM_SEP_other__cc_1_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_456_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n'
    fi
    if [ -f "$ROTATION_TMUX_LOG.type" ]; then
      agent_type=$(cat "$ROTATION_TMUX_LOG.type")
      title=$(cat "$ROTATION_TMUX_LOG.title")
      command=bash
      if [ -f "$ROTATION_TMUX_LOG.launched" ]; then command=node; fi
      if [ "$ROTATION_AFTER_SHELL" = 1 ] && [ -f "$ROTATION_TMUX_LOG.handoff" ]; then command=bash; fi
      token=
      if [ -f "$ROTATION_TMUX_LOG.token.99" ]; then token=$(cat "$ROTATION_TMUX_LOG.token.99"); fi
      printf '%s%%99_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_%s_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_321_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$prefix" "$title" "$command" "$agent_type" "$token"
    fi
    ;;
  capture-pane)
    if [ "$ROTATION_CAPTURE_REQUEST" = 1 ]; then
      if [ -f "$ROTATION_TMUX_LOG.buffer" ]; then
        cat "$ROTATION_TMUX_LOG.buffer"
      else
        printf '%s\n' "$ROTATION_READY_CAPTURE"
      fi
    elif [ "$ROTATION_RECORD_DELIVERY" = 1 ]; then
      if [ -f "$ROTATION_TMUX_LOG.handoff" ]; then
        printf '%s\n' "$ROTATION_AFTER_CAPTURE"
      else
        printf '%s\n' "$ROTATION_READY_CAPTURE"
      fi
    else
      printf '%s\n' "$ROTATION_CAPTURE"
    fi
    ;;
  send-keys)
    if [ -n "$ROTATION_COMPACTED_TRANSCRIPT" ]; then printf '%s\n' "$ROTATION_COMPACTED_LINE" >> "$ROTATION_COMPACTED_TRANSCRIPT"; fi
    ;;
  load-buffer) cat > "$ROTATION_TMUX_LOG.buffer" ;;
  paste-buffer)
    if [ "$ROTATION_RECORD_DELIVERY" = 1 ]; then printf '1' > "$ROTATION_TMUX_LOG.handoff"; fi
    ;;
  show-options)
    if [ "$ROTATION_SPEC_ERROR" = 1 ]; then exit 1; fi
    if [ -z "$ROTATION_LAUNCH_SPEC" ]; then
      printf 'invalid option: @ntm_agent_launch\n' >&2
      exit 1
    fi
    printf '%s\n' "$ROTATION_LAUNCH_SPEC"
    ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", stub)
	t.Setenv("ROTATION_TMUX_LOG", logPath)
	t.Setenv("ROTATION_PREDECESSOR_CWD", workDir)
	t.Setenv("HOME", workDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(workDir, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(workDir, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(workDir, "cache"))
	return workDir, logPath
}

func TestRotationPromptReady_AntigravityAndOpencode(t *testing.T) {
	t.Parallel()

	agyPane := tmux.Pane{ID: "%10", Type: tmux.AgentAntigravity, Command: "agy-locked", Width: 120}
	agyIdle := "Antigravity\n\n  >\n\n  ? for shortcuts\n  Gemini 4 Neon (XHigh)\n"
	if ready, reason := rotationPromptReady(agyIdle, agyPane); !ready {
		t.Fatalf("rotationPromptReady(agyIdle) = false (%q), want true", reason)
	}
	agyDraft := "Antigravity\n\n  > unsubmitted draft\n\n  ? for shortcuts\n  Gemini 4 Neon (XHigh)\n"
	if ready, _ := rotationPromptReady(agyDraft, agyPane); ready {
		t.Fatal("rotationPromptReady(agyDraft) = true, want false for unsubmitted draft")
	}

	ocPane := tmux.Pane{ID: "%11", Type: tmux.AgentOpencode, Command: "opencode", Width: 120}
	ocIdle := "  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Big Pickle\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n"
	if ready, reason := rotationPromptReady(ocIdle, ocPane); !ready {
		t.Fatalf("rotationPromptReady(ocIdle) = false (%q), want true", reason)
	}
}

func TestRotationPromptReady_CodexPathContainingClaude_GH381(t *testing.T) {
	t.Parallel()

	// Exact capture from GH #381: Codex pane whose CWD contains "claude-501".
	codexPane := tmux.Pane{ID: "%4", Type: tmux.AgentCodex, Command: "codex", Width: 120}
	codexWithClaudePath := "  • spawn-proof-7731\n" +
		"    Worked for 4s • 13:39\n" +
		"  › Ask Codex to do anything\n" +
		"    GPT-6-Astra xhigh · /private/tmp/claude-501/ntm-trial/work/lane1 · Reply with spawn-proof-7731\n"
	if ready, reason := rotationPromptReady(codexWithClaudePath, codexPane); !ready {
		t.Fatalf("GH #381: rotationPromptReady rejected Codex pane with 'claude' in CWD: %q", reason)
	}

	// Negative 1: actual foreground process swap to claude MUST still be rejected.
	swappedPane := tmux.Pane{ID: "%4", Type: tmux.AgentCodex, Command: "claude", Width: 120}
	if ready, reason := rotationPromptReady(codexWithClaudePath, swappedPane); ready || !strings.Contains(reason, "foreground command") {
		t.Fatalf("expected foreground command mismatch rejection, got ready=%v reason=%q", ready, reason)
	}

	// Negative 2: Codex pane whose Codex composer disappeared and now shows Claude's composer MUST still be rejected.
	claudeCapture := "Claude Code v2.1\n\n❯ \n  ? for shortcuts\n"
	if ready, reason := rotationPromptReady(claudeCapture, codexPane); ready {
		t.Fatalf("expected rejection when Codex composer is absent and Claude UI is visible, got ready=true reason=%q", reason)
	}
}

func TestCompletedRotationSummary_CodexBulletPrefix_GH380(t *testing.T) {
	t.Parallel()

	start := "NTM_START_N5XLID4TISOEO5GU"
	end := "NTM_END_N5XLID4TISOEO5GU"

	// Exact capture from GH #380 (Codex CLI 0.170.0 prefixes first response line with "• ").
	codexCapture := "Begin your completed response with `" + start + "` on its own line and end it with `" + end + "` on its own line.\n\n" +
		"  • " + start + "\n" +
		"    ## CURRENT TASK\n" +
		"    Provide this handoff summary. There is no unfinished task.\n" +
		"    ## PROGRESS\n" +
		"    Completed audit of rotation markers.\n" +
		"    ## BLOCKERS\n" +
		"    None.\n" +
		"    " + end + "\n" +
		"    Worked for 9s • 13:40\n" +
		"  › Ask Codex to do anything\n"

	body := completedRotationSummary(codexCapture, start, end)
	if body == "" {
		t.Fatal("GH #380: completedRotationSummary returned empty for Codex '• NTM_START_...' capture")
	}
	if !strings.Contains(body, "## CURRENT TASK") || !strings.Contains(body, "## PROGRESS") {
		t.Fatalf("extracted body missing expected sections:\n%s", body)
	}
	parsed := NewSummaryGenerator(SummaryGeneratorConfig{}).ParseAgentResponse("lane3__cod_1", "codex", "lane3", body)
	if parsed.CurrentTask != "Provide this handoff summary. There is no unfinished task." || parsed.Progress != "Completed audit of rotation markers." ||
		len(parsed.Blockers) != 1 || parsed.Blockers[0] != "None." {
		t.Fatalf("Codex indentation merged distinct handoff sections: %+v", parsed)
	}
	nested := "  • " + start + "\n    ## CURRENT TASK\n    Continue review.\n    ## PROGRESS\n    - Parent\n      - Nested\n    " + end + "\n"
	if got := completedRotationSummary(nested, start, end); !strings.Contains(got, "\n- Parent\n  - Nested") {
		t.Fatalf("removing terminal indentation changed nested content: %q", got)
	}

	// ANSI-colored & alternative bullet prefixes (● , ⏺ , ▸ ) also parse cleanly.
	ansiCapture := "\x1b[1m  ⏺ " + start + "\x1b[0m\n## CURRENT TASK\nShip fix\n## PROGRESS\nDone\n\x1b[2m  • " + end + "\x1b[0m\n"
	if got := completedRotationSummary(ansiCapture, start, end); !strings.Contains(got, "Ship fix") {
		t.Fatalf("ANSI/bullet capture failed to extract summary: %q", got)
	}

	// Negative: echoed prompt instructions alone MUST NOT match.
	echoOnly := "HANDOFF SUMMARY REQUIRED\nBegin your completed response with `" + start + "` on its own line and end it with `" + end + "` on its own line.\n"
	if got := completedRotationSummary(echoOnly, start, end); got != "" {
		t.Fatalf("echoed instructions falsely matched as completed summary: %q", got)
	}
}

// TestMR1_RotationPromptReady_PathInvariance is a metamorphic proof (MR-1) that
// injecting arbitrary foreign-agent keyword tokens into pane paths or scrollback
// never causes rotationPromptReady to misidentify an authenticated pane whose
// declared pane.Type, foreground pane.Command, and structural composer agree.
func TestMR1_RotationPromptReady_PathInvariance(t *testing.T) {
	t.Parallel()

	poisonTokens := []string{
		"/private/tmp/claude-501/work",
		"/Users/dev/codex-cli/repo",
		"/srv/gemini-2.5-pro/logs",
		"/opt/antigravity/agy/cache",
		"/home/ci/opencode-build",
		"/tmp/oh-my-pi/omp-session",
		"/var/tmp/cursor-agent/run",
		"/tmp/windsurf/aider/ollama/grok",
	}

	fixtures := []struct {
		name  string
		pane  tmux.Pane
		frame func(poisonPath string) string
	}{
		{
			name: "codex",
			pane: tmux.Pane{ID: "%4", Type: tmux.AgentCodex, Command: "codex", Width: 140},
			frame: func(poison string) string {
				return "  • done\n  › Ask Codex to do anything\n    GPT-6 xhigh · " + poison + " · 85% left\n"
			},
		},
		{
			name: "claude",
			pane: tmux.Pane{ID: "%5", Type: tmux.AgentClaude, Command: "claude", Width: 140},
			frame: func(poison string) string {
				return "Working in " + poison + "\n\n❯ \n  ? for shortcuts\n"
			},
		},
		{
			name: "antigravity",
			pane: tmux.Pane{ID: "%10", Type: tmux.AgentAntigravity, Command: "agy-locked", Width: 140},
			frame: func(poison string) string {
				return "Antigravity cwd=" + poison + "\n\n  >\n\n  ? for shortcuts\n  Gemini 4 Neon\n"
			},
		},
		{
			name: "opencode",
			pane: tmux.Pane{ID: "%11", Type: tmux.AgentOpencode, Command: "opencode", Width: 140},
			frame: func(poison string) string {
				return "cwd: " + poison + "\n  ┃\n  ┃  Ask anything…\n  ┃\n  ┃  Build · Big Pickle\n  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀\n"
			},
		},
	}

	for _, fx := range fixtures {
		for _, poison := range poisonTokens {
			capture := fx.frame(poison)
			if ready, reason := rotationPromptReady(capture, fx.pane); !ready {
				t.Errorf("MR-1 violation (%s with poison %q): rotationPromptReady = false (%q), want true", fx.name, poison, reason)
			}
		}
	}
}

// FuzzCompletedRotationSummary_BulletAndANSIInvariance fuzzes rotation summary
// extraction across arbitrary ANSI escapes, response bullet prefixes, and noise.
func FuzzCompletedRotationSummary_BulletAndANSIInvariance(f *testing.F) {
	f.Add("• ", "\x1b[1m", "## CURRENT TASK\nFinish audit\n## PROGRESS\nDone", "  ")
	f.Add("⏺ ", "\x1b[38;5;245m", "## CURRENT TASK\nFix bug", "\t")
	f.Add("", "", "plain summary body", "")

	f.Fuzz(func(t *testing.T, bullet, ansiPrefix, body, indent string) {
		const start = "NTM_START_FUZZTOKEN1234"
		const end = "NTM_END_FUZZTOKEN1234"
		// Ensure the fuzzed body itself does not accidentally contain markers.
		cleanBody := strings.ReplaceAll(strings.ReplaceAll(body, start, ""), end, "")
		capture := "Instructions: wrap with `" + start + "` and `" + end + "`\n" +
			indent + ansiPrefix + bullet + start + "\x1b[0m\n" +
			cleanBody + "\n" +
			indent + end + "\n"
		// Must never panic on arbitrary inputs.
		_ = completedRotationSummary(capture, start, end)

		// MR-2 invariant: for recognized agent bullets and non-empty body,
		// wrapping with ANSI SGR must preserve extraction.
		allowedBullets := map[string]bool{"": true, "• ": true, "● ": true, "⏺ ": true, "▸ ": true, "▪ ": true, "◦ ": true, "◆ ": true}
		if allowedBullets[bullet] && strings.TrimSpace(cleanBody) != "" &&
			!strings.ContainsAny(indent, "\r\n") && strings.TrimSpace(indent) == "" {
			plainCap := "Prompt\n" + indent + bullet + start + "\n" + cleanBody + "\n" + indent + end + "\n"
			sgrCap := "Prompt\n" + indent + "\x1b[1;36m" + bullet + start + "\x1b[0m\n" + cleanBody + "\n" + indent + "\x1b[2m" + end + "\x1b[0m\n"
			if gotPlain, gotSGR := completedRotationSummary(plainCap, start, end), completedRotationSummary(sgrCap, start, end); gotPlain != gotSGR {
				t.Fatalf("MR-2 ANSI invariance failed: plain=%q sgr=%q", gotPlain, gotSGR)
			}
		}
	})
}

func TestDefaultPaneSpawner_PiCommandTemplateRendersOverrides(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("NTM_CONFIG", "")

	spawner := &DefaultPaneSpawner{config: config.Default()}
	got := spawner.getAgentCommand("pi")
	wantDefault := plugins.ShippedPiPlugin().Command
	if got != wantDefault {
		t.Fatalf("getAgentCommand(pi) = %q, want shipped template %q", got, wantDefault)
	}
	rendered, err := config.GenerateAgentCommand(got, config.AgentTemplateVars{
		Model:           "claude-sonnet-4-6",
		ModelRequested:  true,
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatalf("GenerateAgentCommand(pi): %v", err)
	}
	if !strings.Contains(rendered, "--model") || !strings.Contains(rendered, "claude-sonnet-4-6") || !strings.Contains(rendered, "--thinking") {
		t.Fatalf("rendered pi rotation command = %q, want --model and --thinking flags", rendered)
	}

	// Custom agents/pi.toml without [agent.env] must be honored and replayable.
	agentsDir := filepath.Join(filepath.Dir(config.DefaultPath()), "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanToml := "[agent]\nname = \"pi\"\ncommand = \"pi-custom {{if .Model}}--model {{shellQuote .Model}}{{end}}\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "pi.toml"), []byte(cleanToml), 0o600); err != nil {
		t.Fatal(err)
	}
	if gotCustom := spawner.getAgentCommand("pi"); !strings.HasPrefix(gotCustom, "pi-custom ") {
		t.Fatalf("getAgentCommand(pi) with override = %q, want pi-custom prefix", gotCustom)
	}
	cleanSpec, err := spawner.agentLaunchSpec("sess", "pi", 1, "", t.TempDir())
	if err != nil {
		t.Fatalf("agentLaunchSpec(pi clean): %v", err)
	}
	if !strings.HasPrefix(cleanSpec.Command, "pi-custom") || len(cleanSpec.OmittedEnv) != 0 {
		t.Fatalf("clean pi spec = %+v, want pi-custom command with no omitted env", cleanSpec)
	}
	if err := cleanSpec.ValidateReplay(tmux.AgentPi); err != nil {
		t.Fatalf("clean pi spec ValidateReplay: %v", err)
	}

	// Custom agents/pi.toml with [agent.env] must NEVER bake plaintext env values
	// into durable AgentLaunchSpec.Command; instead it records keys in OmittedEnv
	// so automatic replay fails closed per internal/tmux/launch_spec.go.
	envToml := "[agent]\nname = \"pi\"\ncommand = \"pi-custom {{if .Model}}--model {{shellQuote .Model}}{{end}}\"\n\n[agent.env]\nPI_CUSTOM_ENDPOINT = \"http://127.0.0.1:8080\"\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "pi.toml"), []byte(envToml), 0o600); err != nil {
		t.Fatal(err)
	}
	envSpec, err := spawner.agentLaunchSpec("sess", "pi", 1, "", t.TempDir())
	if err != nil {
		t.Fatalf("agentLaunchSpec(pi env): %v", err)
	}
	if strings.Contains(envSpec.Command, "http://127.0.0.1:8080") || strings.Contains(envSpec.Command, "PI_CUSTOM_ENDPOINT") {
		t.Fatalf("rotation spec.Command leaked plugin env into durable metadata: %q", envSpec.Command)
	}
	if len(envSpec.OmittedEnv) != 1 || envSpec.OmittedEnv[0] != "PI_CUSTOM_ENDPOINT" {
		t.Fatalf("rotation spec.OmittedEnv = %v, want [PI_CUSTOM_ENDPOINT]", envSpec.OmittedEnv)
	}
	if err := envSpec.ValidateReplay(tmux.AgentPi); err == nil || !strings.Contains(err.Error(), "PI_CUSTOM_ENDPOINT") {
		t.Fatalf("rotation spec with plugin env ValidateReplay = %v, want refusal citing PI_CUSTOM_ENDPOINT", err)
	}
}

func TestRotationPromptReady_PiWorkingAndCompletionPopup(t *testing.T) {
	t.Parallel()
	const rule = "────────────────────────────────────────────────────────────────"
	const footer = "~/projects/demo (main)\n↑4.4k ↓380 R2.1k $0.013 2.6%/1.0M (auto)  claude-sonnet-4"
	pane := tmux.Pane{ID: "%9", Index: 1, Type: tmux.AgentPi, Command: "pi", Width: 80}

	idle := "Done.\n" + rule + "\n \n" + rule + "\n" + footer
	if ok, reason := rotationPromptReady(idle, pane); !ok {
		t.Fatalf("idle pi pane rejected: %q", reason)
	}

	narrowWorking := "Working...\n───⠹\n \n────\n" + footer
	if ok, reason := rotationPromptReady(narrowWorking, pane); ok {
		t.Fatalf("narrow working pi pane unexpectedly marked ready")
	} else if !strings.Contains(reason, "processing") {
		t.Fatalf("narrow working pi reason = %q, want processing turn", reason)
	}

	openCompletion := "Ready.\n" + rule + "\n \n" + rule + "\n → /model    Select a model\n   /models   Configure available models\n   (1/2)\n" + footer
	if ok, reason := rotationPromptReady(openCompletion, pane); ok {
		t.Fatalf("pi pane with open completion popup unexpectedly marked ready")
	} else if !strings.Contains(reason, "completion") {
		t.Fatalf("pi open completion reason = %q, want open completion list", reason)
	}
}
