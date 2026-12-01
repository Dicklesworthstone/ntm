package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/plugins"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func writePluginTOML(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "omp.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const ompPluginTOML = `[agent]
name = "omp"
alias = "om"
command = "omp{{if .Model}} --model {{shellQuote .Model}}{{end}}"
description = "Oh My Pi coding agent"

[agent.readiness]
working_patterns = ['⟨esc⟩']
idle_patterns = ['^\s*╰─.*─╯\s*$']
`

func TestRegisterAgentPluginTypes(t *testing.T) {
	if got := registerAgentPluginTypes(filepath.Join(t.TempDir(), "missing")); got != nil {
		t.Fatalf("missing dir must yield no plugins, got %v", got)
	}
	dir := filepath.Join(t.TempDir(), "agents")
	writePluginTOML(t, dir, ompPluginTOML)
	loaded := registerAgentPluginTypes(dir)
	if len(loaded) != 1 || loaded[0].Name != "omp" {
		t.Fatalf("loaded = %+v", loaded)
	}
	for _, name := range []string{"omp", "om"} {
		if !agentpkg.IsPluginType(agentpkg.AgentType(name)) {
			t.Fatalf("%s must be a registered plugin type", name)
		}
	}
	pp, _ := agentpkg.LookupPluginPatterns("omp")
	if len(pp.Working) != 1 || len(pp.Idle) != 1 {
		t.Fatalf("readiness patterns not registered: %+v", pp)
	}

	// An invalid pattern is reported and skipped without breaking the type.
	// Use a distinct plugin name so this assertion cannot inherit the valid
	// OMP registration from the first half of the test.
	invalidTOML := strings.NewReplacer(
		`name = "omp"`, `name = "badready"`,
		`alias = "om"`, `alias = "br"`,
		`'⟨esc⟩'`, `'('`,
	).Replace(ompPluginTOML)
	writePluginTOML(t, dir, invalidTOML)
	registerAgentPluginTypes(dir)
	if !agentpkg.IsPluginType("badready") {
		t.Fatal("a plugin with an invalid readiness pattern must still be a recognised type")
	}
	if pp, _ := agentpkg.LookupPluginPatterns("badready"); pp.Declared() {
		t.Fatal("invalid pattern set must not be partially registered")
	}
}

func TestRegisterPluginSendFlags(t *testing.T) {
	var targets SendTargets
	cmd := newSendCmd()
	p := plugins.AgentPlugin{Name: "hermes", Alias: "cc", Command: "hermes"} // alias collides with --cc
	registerPluginSendFlags(cmd, p, &targets)

	flag := cmd.Flags().Lookup("hermes")
	if flag == nil || flag.NoOptDefVal != "true" {
		t.Fatalf("--hermes must be registered as a bool-style selector, got %+v", flag)
	}
	if got := cmd.Flags().Lookup("cc").Usage; !strings.Contains(got, "Claude") {
		t.Fatalf("built-in --cc must win the collision, usage = %q", got)
	}
	if err := flag.Value.Set("true"); err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Type != AgentType("hermes") || targets[0].Variant != "" {
		t.Fatalf("targets = %+v", targets)
	}
	if !targets.MatchesPane(tmux.Pane{Type: tmux.AgentType("hermes")}) {
		t.Fatal("plugin selector must match a pane of the plugin type")
	}
	if targets.MatchesPane(tmux.Pane{Type: tmux.AgentClaude}) {
		t.Fatal("plugin selector must not match other types")
	}
}

// A configured plugin must be targetable through both public send surfaces.
// Keep the same live pane through boot, busy/error refusal, and an idle retry;
// the fake replaces only the external tmux executable, never the dispatcher.
func TestPluginSendSurfacesHonorReadinessAndAliases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture requires /bin/sh")
	}
	const pluginTOML = `[agent]
name = "SendReady"
alias = "srdy"
command = "sendready"
[agent.readiness]
idle_patterns = ['^PLUGIN READY$']
working_patterns = ['^WORKING$']
error_patterns = ['^ERROR:']
`
	const message = "continue the plugin review"
	for _, surface := range []struct {
		name, filter string
		robot, stage bool
	}{
		{name: "CLI alias", filter: "srdy"},
		{name: "robot canonical name", filter: " SendReady ", robot: true},
		{name: "robot alias staging", filter: "SRDY", robot: true, stage: true},
	} {
		t.Run(surface.name, func(t *testing.T) {
			projectRoot, logPath := workflowCommandTmuxFixture(t, "stable")
			cfg.Robot.Semantic.Stamp = false
			t.Setenv("NTM_CONFIG", filepath.Join(projectRoot, "config.toml"))
			agentsDir := filepath.Join(projectRoot, "agents")
			writePluginTOML(t, agentsDir, pluginTOML)
			registerAgentPluginTypes(agentsDir)
			for name, content := range map[string]string{
				"pane-kind": "SendReady", "pane-command": "sendready",
			} {
				if err := os.WriteFile(filepath.Join(projectRoot, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, frame := range []struct {
				name, output, wantError string
			}{
				{name: "booting", wantError: "still booting"},
				{name: "busy", output: "WORKING\nPLUGIN READY\n", wantError: "is working"},
				{name: "error", output: "ERROR: authentication failed\nPLUGIN READY\n", wantError: "declared error"},
				{name: "old ready marker", output: "PLUGIN READY\n" + strings.Repeat("Initializing...\n", 20), wantError: "idle composer not visible"},
				{name: "idle retry", output: "PLUGIN READY\n"},
			} {
				t.Run(frame.name, func(t *testing.T) {
					if err := os.WriteFile(filepath.Join(projectRoot, "pane-output"), []byte(frame.output), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(logPath, nil, 0600); err != nil {
						t.Fatal(err)
					}
					var success bool
					var delivered, failed int
					var diagnostic string
					if surface.robot {
						enter := !surface.stage
						result, err := robot.GetSend(robot.SendOptions{
							Context: t.Context(), Session: "evidence-run", AgentTypes: []string{surface.filter},
							Message: message, Enter: &enter,
						})
						if err != nil {
							t.Fatal(err)
						}
						if len(result.Targets) != 1 || result.Targets[0] != "1" {
							t.Fatalf("plugin type selector did not resolve the pane: %+v", result)
						}
						success, delivered, failed = result.Success, len(result.Successful), len(result.Failed)
						diagnostic = result.Error
						for _, failure := range result.Failed {
							diagnostic += " " + failure.Error
						}
					} else {
						cmd := newSendCmd()
						cmd.SilenceErrors, cmd.SilenceUsage = true, true
						cmd.SetOut(io.Discard)
						cmd.SetErr(io.Discard)
						cmd.SetArgs([]string{"evidence-run", message, "--" + surface.filter,
							"--no-hooks", "--no-cass", "--no-cass-check", "--force-non-interactive"})
						stdout, runErr := captureStdout(t, func() error { return cmd.ExecuteContext(t.Context()) })
						var result SendResult
						if err := json.Unmarshal([]byte(stdout), &result); err != nil {
							t.Fatalf("decode send result: %v; stdout=%q; command error=%v", err, stdout, runErr)
						}
						if frame.wantError == "" && runErr != nil {
							t.Fatal(runErr)
						}
						success, delivered, failed, diagnostic = result.Success, result.Delivered, result.Failed, result.Error
					}
					calls, err := os.ReadFile(logPath)
					if err != nil {
						t.Fatal(err)
					}
					if frame.wantError != "" {
						if success || delivered != 0 || failed != 1 || !strings.Contains(diagnostic, frame.wantError) {
							t.Fatalf("not-ready send: success=%v delivered=%d failed=%d error=%q", success, delivered, failed, diagnostic)
						}
						for _, operation := range []string{"send-keys", "load-buffer", "paste-buffer"} {
							if strings.Contains(string(calls), operation) {
								t.Fatalf("refused send actuated %s: %s", operation, calls)
							}
						}
						return
					}
					if !success || delivered != 1 || failed != 0 || strings.Count(string(calls), "send-keys -t %91 -l -- "+message+"\n") != 1 {
						t.Fatalf("idle retry did not deliver exactly once: success=%v delivered=%d failed=%d error=%q calls=%s", success, delivered, failed, diagnostic, calls)
					}
					wantEnters := 2
					if surface.stage {
						wantEnters = 0
					}
					if strings.Count(string(calls), "send-keys -t %91 Enter\n") != wantEnters {
						t.Fatalf("plugin delivery changed its submission protocol: %s", calls)
					}
				})
			}
		})
	}
}

func TestSendCmdExposesOpencodeAndGrokSelectors(t *testing.T) {
	cmd := newSendCmd()
	for _, name := range []string{"oc", "grok", "agy", "cc"} {
		f := cmd.Flags().Lookup(name)
		if f == nil || f.NoOptDefVal != "true" {
			t.Fatalf("--%s selector missing or not bool-style: %+v", name, f)
		}
	}
}

func TestPluginDepChecks(t *testing.T) {
	checks := pluginDepChecks([]plugins.AgentPlugin{
		{Name: "omp", Command: "omp{{if .Model}} --model x{{end}}"},
		{Name: "dyn", Command: "{{.Binary}}"}, // undeterminable executable: skipped
	})
	if len(checks) != 1 {
		t.Fatalf("checks = %+v, want exactly the omp probe", checks)
	}
	c := checks[0]
	if c.Name != "omp (plugin)" || c.Command != "omp" || c.Category != "AI Agents" || c.Required {
		t.Fatalf("probe = %+v", c)
	}
}

func TestDefaultDepChecksIncludesOpencode(t *testing.T) {
	found := false
	for _, c := range builtinDepChecks() {
		if c.Command == "opencode" && c.Category == "AI Agents" {
			found = true
		}
	}
	if !found {
		t.Fatal("ntm deps must probe the opencode binary")
	}
}

func TestShippedPiExposedAcrossCLISurfaces(t *testing.T) {
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	// Missing plugin directory still provides shipped Pi defaults and readiness patterns.
	missingDir := filepath.Join(t.TempDir(), "missing-agents")
	effective := registerEffectiveAgentPluginTypes(missingDir)
	hasPi := false
	for _, p := range effective {
		if p.Name == "pi" {
			hasPi = true
		}
	}
	if !hasPi {
		t.Fatalf("registerEffectiveAgentPluginTypes(%q) omitted shipped pi: %+v", missingDir, effective)
	}
	if !agentpkg.IsPluginType("pi") {
		t.Fatal("pi must be registered as a known plugin agent type")
	}
	if pp, ok := agentpkg.LookupPluginPatterns("pi"); !ok || len(pp.Idle) == 0 || len(pp.Working) == 0 {
		t.Fatalf("shipped pi readiness patterns missing: ok=%v patterns=%+v", ok, pp)
	}

	// CLI commands expose --pi out of the box.
	if f := newSpawnCmd().Flags().Lookup("pi"); f == nil {
		t.Fatal("ntm spawn missing --pi flag")
	}
	if f := newAddCmd().Flags().Lookup("pi"); f == nil {
		t.Fatal("ntm add missing --pi flag")
	}
	if f := newSendCmd().Flags().Lookup("pi"); f == nil || f.NoOptDefVal != "true" {
		t.Fatalf("ntm send missing bool-style --pi selector: %+v", f)
	}
	if f := newResumeCmd().Flags().Lookup("pi"); f == nil {
		t.Fatal("ntm resume missing --pi flag")
	}
	if f := newAdoptCmd().Flags().Lookup("pi"); f == nil {
		t.Fatal("ntm adopt missing --pi flag")
	}

	piDepCount := 0
	for _, c := range defaultDepChecks() {
		if c.Command == "pi" && c.Category == "AI Agents" {
			piDepCount++
		}
	}
	if piDepCount != 1 {
		t.Fatalf("ntm deps must probe the shipped pi binary exactly once (not duplicate built-in and plugin), got %d", piDepCount)
	}
}
