package robot

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestLifecycleRelaunchPreservesSavedLaunch(t *testing.T) {
	t.Parallel()
	sem := make(chan struct{}, 16)
	for _, verb := range []string{"exit", "kill"} {
		for _, mode := range []string{"saved", "shell-wrapper", "legacy", "corrupt", "batch-corrupt", "omitted-env", "changed-prompt", "metadata-failure", "metadata-race", "delivery-race", "enter-race", "shell-replaced", "shell-busy", "lookup-failure", "provider-changed", "service", "dead", "post-provider-changed", "post-service", "post-dead", "delivery-failure", "cancel-before-stop", "cancel-idle", "cancel-exited", "cancel-delivery", "cancel-replaced", "cancel-busy", "cancel-batch", "cancel-recovery-timeout", "cancel-running", "cancel-direct-exited"} {
			if verb == "kill" && mode == "cancel-direct-exited" {
				continue
			}
			t.Run(verb+"/"+mode, func(t *testing.T) {
				t.Parallel()
				sem <- struct{}{}
				defer func() { <-sem }()
				root := t.TempDir()
				path := filepath.Join(root, "tmux")
				script := `#!/bin/sh
set -eu
root="$NTM_LIFECYCLE_SPEC_TEST_ROOT"
mode="$NTM_LIFECYCLE_SPEC_TEST_MODE"
printf '%s\n' "$1" >> "$root/calls"
cancel_request() {
  : > "$root/cancel"
  tries=0
  while [ ! -f "$root/cancel-observed" ]; do
    tries=$((tries + 1))
    [ "$tries" -lt 300 ] || exit 69
    sleep 0.01
  done
}
if [ "$1" = if-shell ]; then
  [ "$2" = '-F' ] && [ "$4" = '%7' ] || exit 64
  expected_pid="$NTM_LIFECYCLE_SPEC_TEST_SHELL_PID"
  if [ "$mode" = cancel-direct-exited ] && [ ! -f "$root/respawned" ]; then expected_pid="$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID"; fi
  case "$5" in
    *"#{==:#{pane_pid},$expected_pid}"*) ;;
    *) exit 65 ;;
  esac
  eval "set -- $6"
  printf '%s\n' "$1" >> "$root/calls"
  case "$1" in
    respawn-pane) printf 'respawned' > "$root/respawned"; exit 0 ;;
    set-option)
      if [ "$mode" = metadata-race ]; then printf 'ntm_pane_identity_changed\n'; exit 0; fi
      ;;
    send-keys)
      if [ "$4" = C-c ] && [ -f "$root/exited" ]; then printf 'ntm_pane_identity_changed\n'; exit 0; fi
      if [ "$4" = '-l' ] && [ "$mode" = delivery-race ]; then printf 'ntm_pane_identity_changed\n'; exit 0; fi
      if [ "$4" = Enter ] && [ "$mode" = enter-race ]; then printf 'ntm_pane_identity_changed\n'; exit 0; fi
      ;;
    *) exit 66 ;;
  esac
fi
case "$1" in
  has-session) ;;
  list-panes)
    command=claude
    pid="$NTM_LIFECYCLE_SPEC_TEST_SHELL_PID"
    agent=cc
    service=''
    dead=0
    if [ "$NTM_LIFECYCLE_SPEC_TEST_VERB" = kill ] && [ -f "$root/preflighted" ] &&
        [ "$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID" -gt 0 ] && ! kill -0 "$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID" 2>/dev/null; then
      : > "$root/exited"
      case "$mode" in
        cancel-exited|cancel-replaced|cancel-busy|cancel-batch|cancel-recovery-timeout)
          if [ ! -f "$root/cancel" ]; then cancel_request; fi
          ;;
      esac
    fi
    if [ "$NTM_LIFECYCLE_SPEC_TEST_VERB" = kill ] || [ -f "$root/exited" ]; then command=bash; fi
    if [ "$mode" = cancel-idle ]; then command=bash; fi
    if [ -f "$root/preflighted" ]; then
      if [ "$mode" = shell-replaced ]; then pid=2000000002; fi
      if [ "$mode" = provider-changed ]; then agent=cod; fi
      if [ "$mode" = service ]; then agent=''; service=cass; fi
      if [ "$mode" = dead ]; then dead=1; fi
      if [ -f "$root/shell-observed" ]; then
        if [ "$mode" = shell-busy ]; then command=claude; fi
        if [ "$mode" = lookup-failure ]; then printf 'temporary transport error\n' >&2; exit 51; fi
      fi
      if [ "$command" = bash ]; then : > "$root/shell-observed"; fi
      if [ "$mode" = cancel-idle ] && [ ! -f "$root/cancel" ]; then cancel_request; fi
    fi
    if [ -f "$root/cancel-observed" ]; then
      if [ "$mode" = cancel-replaced ]; then pid=2000000002; fi
      if [ "$mode" = cancel-busy ]; then command=claude; fi
    fi
    if [ "$mode" = cancel-direct-exited ] && [ ! -f "$root/respawned" ]; then
      pid="$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID"
      if [ -f "$root/exited" ]; then dead=1; command=''; fi
    fi
    if [ -f "$root/launched" ]; then
      command=claude
      if [ "$mode" = shell-wrapper ]; then command=sh; fi
      if [ "$mode" = post-provider-changed ]; then agent=cod; fi
      if [ "$mode" = post-service ]; then agent=''; service=cass; fi
      if [ "$mode" = post-dead ]; then dead=1; fi
    fi
    printf '%%7_NTM_SEP_1_NTM_SEP_session__cc_1_NTM_SEP_%s_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_%s_NTM_SEP__NTM_SEP_%s_NTM_SEP_%s\n' "$command" "$pid" "$agent" "$service" "$dead"
    if [ "$mode" = batch-corrupt ]; then
      printf '%%8_NTM_SEP_2_NTM_SEP_session__cc_2_NTM_SEP_claude_NTM_SEP_80_NTM_SEP_24_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n' "$NTM_LIFECYCLE_SPEC_TEST_SHELL_PID"
    fi
    if [ "$mode" = cancel-batch ]; then
      printf '%%8_NTM_SEP_2_NTM_SEP_session__cc_2_NTM_SEP_claude_NTM_SEP_80_NTM_SEP_24_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n' "$NTM_LIFECYCLE_SPEC_TEST_SECOND_PID"
    fi
    ;;
  show-options)
    if [ "${6:-}" = remain-on-exit ]; then printf 'off\n'; exit 0; fi
    if [ "$mode" = batch-corrupt ] && [ "$5" = '%8' ]; then printf 'corrupt-metadata'; exit 0; fi
    if [ "$mode" = cancel-batch ] && [ "$5" = '%8' ]; then cat "$root/second-original"; exit 0; fi
    [ "$5" = '%7' ] && [ "$6" = '@ntm_agent_launch' ] || exit 52
    : > "$root/preflighted"
    if [ "$mode" = cancel-before-stop ]; then cancel_request; fi
    if [ "$mode" = legacy ]; then printf 'invalid option: @ntm_agent_launch\n' >&2; exit 1; fi
    cat "$root/original"
    ;;
  display-message)
    [ "$4" = '%7' ] || { [ "$mode" = cancel-batch ] && [ "$4" = '%8' ]; } || exit 53
    if [ "$5" = '[#{@ntm_agent_type}]' ]; then printf '[cc]\n'; exit 0; fi
    [ "$5" = '[#{pane_current_path}]' ] || exit 53
    printf '[%s]\n' "$root"
    ;;
  set-option)
    if [ "${5:-}" = remain-on-exit ]; then exit 0; fi
    [ "$4" = '%7' ] && [ "$5" = '@ntm_agent_launch' ] || exit 54
    [ -f "$root/shell-observed" ] || exit 55
    if [ "$mode" = metadata-failure ]; then exit 56; fi
    if [ "$mode" = cancel-recovery-timeout ]; then exec sleep 60; fi
    printf '%s' "$6" > "$root/recorded"
    ;;
  send-keys)
    [ "$3" = '%7' ] || exit 57
    case "${4:-}" in
      C-c)
        [ -f "$root/preflighted" ] || exit 58
        if [ "$mode" = cancel-running ]; then cancel_request; exit 0; fi
        kill -INT "$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID"
        tries=0
        while kill -0 "$NTM_LIFECYCLE_SPEC_TEST_AGENT_PID" 2>/dev/null; do
          tries=$((tries + 1))
          [ "$tries" -lt 200 ] || exit 67
          sleep 0.01
        done
        : > "$root/exited"
        case "$mode" in
          cancel-exited|cancel-replaced|cancel-busy|cancel-batch|cancel-recovery-timeout|cancel-direct-exited) cancel_request ;;
        esac
        ;;
      -l)
        [ -f "$root/recorded" ] || exit 59
        printf '%s' "$6" > "$root/delivered"
        if [ "$mode" = cancel-delivery ]; then cancel_request; fi
        if [ "$mode" = delivery-failure ]; then printf '%s' "$6" >&2; exit 60; fi
        ;;
      Enter)
        [ -f "$root/delivered" ] || exit 61
        : > "$root/launched"
        tries=0
        while [ ! -s "$root/next-agent-ready" ]; do
          tries=$((tries + 1))
          [ "$tries" -lt 200 ] || exit 68
          sleep 0.01
        done
        ;;
      *) exit 62 ;;
    esac
    ;;
  *) exit 63 ;;
esac
`
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecycleLaunchSpecTransportHelper$")
				cmd.Env = append(os.Environ(), "NTM_TEST_TMUX_ENV_OWNED=1", "NTM_TMUX_BINARY="+path,
					"NTM_LIFECYCLE_SPEC_TEST_ROOT="+root, "NTM_LIFECYCLE_SPEC_TEST_MODE="+mode,
					"NTM_LIFECYCLE_SPEC_TEST_VERB="+verb, "HOME="+root, "NTM_CONFIG="+filepath.Join(root, "config.toml"),
					"XDG_DATA_HOME="+filepath.Join(root, "data"))
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("lifecycle metadata transport: %v\n%s", err, output)
				}
			})
		}
	}
}

func TestLifecycleLaunchSpecTransportHelper(t *testing.T) {
	root := os.Getenv("NTM_LIFECYCLE_SPEC_TEST_ROOT")
	if root == "" {
		return
	}
	lifecycleExitTimeout = 250 * time.Millisecond
	lifecyclePollInterval = 10 * time.Millisecond
	lifecycleTermGrace = 150 * time.Millisecond
	lifecycleKillGrace = 100 * time.Millisecond
	lifecycleReconcileTimeout = 250 * time.Millisecond
	tmux.DefaultClient.MaxSendDelay = 2 * time.Millisecond
	mode, verb := os.Getenv("NTM_LIFECYCLE_SPEC_TEST_MODE"), os.Getenv("NTM_LIFECYCLE_SPEC_TEST_VERB")
	agentMode := "single"
	if mode == "cancel-running" && verb == "kill" {
		agentMode = "term-resistant"
	}
	fixture := startLifecycleShellProcess(t, root, agentMode, mode != "cancel-idle")
	t.Setenv("NTM_LIFECYCLE_SPEC_TEST_SHELL_PID", strconv.Itoa(fixture.PID))
	t.Setenv("NTM_LIFECYCLE_SPEC_TEST_AGENT_PID", strconv.Itoa(fixture.AgentPID))
	modelLifecycleForeground(t, root, "spec-"+mode, fixture.PID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	afterLifecycleFile(t, filepath.Join(root, "cancel"), func() {
		if mode == "cancel-busy" {
			_, _ = fmt.Fprintln(fixture.input, lifecycleAgentCommand(filepath.Join(root, "replacement-ready"), "still-running"))
		}
		cancel()
		_ = os.WriteFile(filepath.Join(root, "cancel-observed"), nil, 0600)
	})
	if mode == "cancel-running" && verb == "kill" {
		afterLifecycleFile(t, filepath.Join(root, "agent-ready-term"), cancel)
	}
	if mode == "cancel-recovery-timeout" {
		lifecycleRelaunchRecovery = 250 * time.Millisecond
	}
	afterLifecycleFile(t, filepath.Join(root, "launched"), func() {
		_, _ = fmt.Fprintln(fixture.input, lifecycleAgentCommand(filepath.Join(root, "next-agent-ready"), "still-running"))
	})
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte("[agents]\nclaude = \"claude --model CURRENT_WRONG\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(root, "persona.md")
	prompt := []byte("Preserve this prepared persona and its expanded project context.")
	if err := os.WriteFile(promptPath, prompt, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(prompt)
	saved := tmux.AgentLaunchSpec{
		Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude,
		Command: "claude --model 'ORIGINAL_PIN' --effort high --custom 'private fixture argument' --append-system-prompt-file " + tmux.ShellQuote(promptPath),
		Model:   "ORIGINAL_PIN", Persona: "architect", ReasoningEffort: "high", SystemPromptFile: promptPath, SystemPromptSHA256: hex.EncodeToString(digest[:]),
	}
	if mode == "shell-wrapper" {
		saved.Command = "sh -c " + tmux.ShellQuote(saved.Command)
	}
	if mode == "omitted-env" {
		saved.OmittedEnv = []string{"PRIVATE_TOKEN"}
	}
	if mode == "changed-prompt" {
		if err := os.WriteFile(promptPath, []byte("Changed after the original spawn."), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(struct {
		PaneID string               `json:"pane_id"`
		Spec   tmux.AgentLaunchSpec `json:"spec"`
	}{PaneID: "%7", Spec: saved})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	if mode == "corrupt" {
		encoded = "corrupt-metadata"
	}
	if err := os.WriteFile(filepath.Join(root, "original"), []byte(encoded), 0600); err != nil {
		t.Fatal(err)
	}
	var second *lifecycleShellProcess
	if mode == "cancel-batch" {
		secondRoot := filepath.Join(root, "second")
		if err := os.Mkdir(secondRoot, 0700); err != nil {
			t.Fatal(err)
		}
		second = startLifecycleShellProcess(t, secondRoot, "single", true)
		t.Setenv("NTM_LIFECYCLE_SPEC_TEST_SECOND_PID", strconv.Itoa(second.PID))
		data, err := json.Marshal(struct {
			PaneID string               `json:"pane_id"`
			Spec   tmux.AgentLaunchSpec `json:"spec"`
		}{PaneID: "%8", Spec: saved})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "second-original"), []byte(base64.StdEncoding.EncodeToString(data)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	opts := LifecycleOptions{Session: "session", Panes: []string{"%7"}, Relaunch: true}
	if mode == "cancel-direct-exited" {
		opts.RespawnShell = true
	}
	if mode == "batch-corrupt" || mode == "cancel-batch" {
		opts.Panes = []string{"%7", "%8"}
	}
	var success bool
	var responseError string
	var results []LifecyclePaneResult
	started := time.Now()
	if verb == "exit" {
		out, err := GetExitCLI(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		success, responseError, results = out.Success, out.Error, out.Results
	} else {
		out, err := GetKillAgent(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		success, responseError, results = out.Success, out.Error, out.Results
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	calls, recorded, delivered := string(read("calls")), read("recorded"), read("delivered")
	if strings.HasPrefix(mode, "cancel-") {
		if !errors.Is(ctx.Err(), context.Canceled) || success || !strings.Contains(responseError, context.Canceled.Error()) {
			t.Fatalf("caller cancellation was lost: ctx=%v success=%t response=%q results=%+v", ctx.Err(), success, responseError, results)
		}
		if !process.IsAlive(fixture.PID) {
			t.Fatal("cancellation recovery destroyed the original shell")
		}
		switch mode {
		case "cancel-before-stop", "cancel-idle":
			if len(recorded) != 0 || len(delivered) != 0 || strings.Contains(calls, "send-keys") ||
				(fixture.AgentPID > 0 && !process.IsAlive(fixture.AgentPID)) {
				t.Fatalf("cancellation before a stop started a lifecycle mutation: results=%+v calls=%s", results, calls)
			}
			for _, result := range results {
				if result.MutationAttempted || result.Relaunched {
					t.Fatalf("untouched target was reported as changed: %+v", result)
				}
			}
			return
		case "cancel-running":
			if len(results) != 1 || results[0].Relaunched || results[0].Exited || !process.IsAlive(fixture.AgentPID) || len(recorded) != 0 {
				t.Fatalf("canceled stop escalated or restarted a surviving agent: results=%+v calls=%s", results, calls)
			}
			return
		case "cancel-replaced", "cancel-busy", "cancel-recovery-timeout":
			if len(results) != 1 || !results[0].MutationAttempted || !results[0].Exited || results[0].Relaunched || len(recorded) != 0 || len(delivered) != 0 {
				t.Fatalf("unverified or failed recovery lost the owned stop or sent replacement input: results=%+v calls=%s", results, calls)
			}
			if mode == "cancel-recovery-timeout" && time.Since(started) > 5*time.Second {
				t.Fatalf("recovery ignored its independent deadline: elapsed=%s results=%+v", time.Since(started), results)
			}
			return
		}
		if len(results) == 0 || !results[0].MutationAttempted || !results[0].Exited || !results[0].Relaunched || !results[0].ShellPreserved || results[0].Refused || results[0].VerificationFailed || len(recorded) == 0 || len(delivered) == 0 {
			t.Fatalf("canceled owned stop stranded its pane: results=%+v calls=%s", results, calls)
		}
		if !process.IsAlive(waitLifecycleAgentPID(t, filepath.Join(root, "next-agent-ready"))) || process.IsAlive(fixture.AgentPID) {
			t.Fatalf("replacement did not retain a live process after canceled rotation: results=%+v", results)
		}
		if mode == "cancel-direct-exited" && (results[0].LineageMode != "direct_exec" || results[0].Status != "respawned_shell" || results[0].ShellPID != fixture.PID || string(read("respawned")) != "respawned") {
			t.Fatalf("direct-exec cancellation did not pass through verified replacement-shell recovery: %+v", results)
		}
		if mode == "cancel-batch" {
			if len(results) != 2 || results[1].MutationAttempted || results[1].Relaunched || results[1].Exited || !results[1].Refused ||
				!process.IsAlive(second.PID) || !process.IsAlive(second.AgentPID) {
				t.Fatalf("recovery continued into a later pane: results=%+v", results)
			}
		} else if len(results) != 1 {
			t.Fatalf("single-pane recovery returned unrelated targets: %+v", results)
		}
		return
	}
	if mode == "corrupt" || mode == "batch-corrupt" || mode == "omitted-env" || mode == "changed-prompt" {
		if success || len(results) != 0 || strings.Contains(calls, "send-keys") || len(recorded) != 0 {
			t.Fatalf("failed preflight crossed quit/kill boundary: success=%t results=%+v calls=%s", success, results, calls)
		}
		return
	}
	if mode == "metadata-failure" || mode == "metadata-race" || mode == "shell-replaced" || mode == "shell-busy" || mode == "lookup-failure" || mode == "provider-changed" || mode == "service" || mode == "dead" {
		if success || len(recorded) != 0 || len(delivered) != 0 {
			t.Fatalf("unverified shell or failed metadata permitted relaunch: success=%t results=%+v calls=%s", success, results, calls)
		}
		return
	}
	if mode == "delivery-race" {
		if success || len(recorded) == 0 || len(delivered) != 0 || len(results) != 1 || results[0].Relaunched {
			t.Fatalf("replaced shell received launch text: success=%t results=%+v calls=%s", success, results, calls)
		}
		return
	}
	if len(recorded) == 0 || len(delivered) == 0 {
		t.Fatalf("metadata was not recorded before launch: results=%+v calls=%s", results, calls)
	}
	decoded, err := base64.StdEncoding.DecodeString(string(recorded))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		PaneID string               `json:"pane_id"`
		Spec   tmux.AgentLaunchSpec `json:"spec"`
	}
	if err := json.Unmarshal(decoded, &record); err != nil {
		t.Fatal(err)
	}
	if record.PaneID != "%7" {
		t.Fatalf("metadata recorded for another pane: %q", record.PaneID)
	}
	if mode == "legacy" {
		// The relaunched Claude agent keeps ntm's PreToolUse hooks (--settings).
		if !strings.HasPrefix(record.Spec.Command, "claude --model CURRENT_WRONG --settings ") || !strings.Contains(record.Spec.Command, "safety claude-hook") || string(delivered) != record.Spec.Command {
			t.Fatalf("legacy relaunch did not record the command actually sent: %+v", record.Spec)
		}
	} else if record.Spec.Command != saved.Command || record.Spec.SystemPromptSHA256 != saved.SystemPromptSHA256 || record.Spec.Persona != saved.Persona || !strings.Contains(string(delivered), saved.Command) || strings.Contains(string(delivered), "CURRENT_WRONG") {
		t.Fatal("relaunch lost the saved command, prepared persona, or model pin")
	}
	if mode == "delivery-failure" || mode == "enter-race" || strings.HasPrefix(mode, "post-") {
		if success || len(results) != 1 || results[0].Relaunched || strings.Contains(results[0].Detail, "private fixture argument") {
			t.Fatalf("failed delivery lost failure evidence or exposed command arguments: success=%t results=%+v", success, results)
		}
		return
	}
	if !success || len(results) != 1 || !results[0].Relaunched || !results[0].ShellPreserved {
		t.Fatalf("saved launch did not complete: success=%t results=%+v calls=%s", success, results, calls)
	}
}
