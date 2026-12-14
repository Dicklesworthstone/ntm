package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestRobotWaitStartupProjectionSelection(t *testing.T) {
	tests := []struct {
		name        string
		conditions  string
		mailTo      string
		withStatus  bool
		wantRefresh bool
	}{
		{name: "default idle", conditions: "idle"},
		{name: "stalled", conditions: "stalled"},
		{name: "pane mixture", conditions: "stalled,rate_limit_lifted"},
		{name: "convergence", conditions: "converged"},
		{name: "attention", conditions: "mail_pending", wantRefresh: true},
		{name: "selected recipient", conditions: "mail_pending", mailTo: "BlueLake"},
		{name: "selected recipient mixed wait", conditions: "idle,mail_pending", mailTo: "BlueLake"},
		{name: "selected recipient with status", conditions: "mail_pending", mailTo: "BlueLake", withStatus: true, wantRefresh: true},
		{name: "mixed attention", conditions: "stalled,mail_pending", wantRefresh: true},
		{name: "invalid", conditions: "stalled,unknown", wantRefresh: true},
		{name: "other projection surface", conditions: "stalled", withStatus: true, wantRefresh: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "ntm"}
			cmd.Flags().String("robot-wait", "", "")
			cmd.Flags().String("wait-until", "idle", "")
			cmd.Flags().String("attention-mail-to", "", "")
			cmd.Flags().Bool("robot-status", false, "")
			if err := cmd.Flags().Set("robot-wait", "session"); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Flags().Set("wait-until", tt.conditions); err != nil {
				t.Fatal(err)
			}
			if tt.mailTo != "" {
				if err := cmd.Flags().Set("attention-mail-to", tt.mailTo); err != nil {
					t.Fatal(err)
				}
			}
			if tt.withStatus {
				if err := cmd.Flags().Set("robot-status", "true"); err != nil {
					t.Fatal(err)
				}
			}
			if got := robotPersistenceRefreshesProjection(cmd); got != tt.wantRefresh {
				t.Fatalf("conditions %q, status %t: refresh=%t, want %t", tt.conditions, tt.withStatus, got, tt.wantRefresh)
			}
		})
	}
}

// Exercise the real root startup and wait dispatch with Agent Mail enabled.
// Counting every HTTP request also catches unnecessary health probes, not just
// inbox sweeps. Attention waits are a positive control for the same transport.
func TestRobotWaitAgentMailPolling(t *testing.T) {
	t.Parallel()
	tmuxDir, tmuxBin := writeWaitCommandTmuxStub(t)
	for _, tc := range []struct {
		name       string
		flags      []string
		wantError  string
		wantMail   bool
		cancelWait bool
	}{
		{name: "default idle"},
		{name: "pane mixture", flags: []string{"--wait-until=idle, healthy"}},
		{name: "condition alias", flags: []string{"--condition=idle"}},
		{name: "last condition wins", flags: []string{"--condition=mail_pending", "--wait-until=idle"}},
		{name: "stalled timeout", flags: []string{"--wait-until=stalled", "--any", "--timeout=150ms"}, wantError: robot.ErrCodeTimeout},
		{name: "durable pane wait", flags: []string{"--wait-id=pane-wait"}},
		{name: "cancel durable wait", cancelWait: true},
		{name: "attention", flags: []string{"--wait-until=mail_pending", "--timeout=150ms"}, wantError: robot.ErrCodeTimeout, wantMail: true},
		{name: "mixed attention alias", flags: []string{"--wait-until=idle", "--condition=idle,mail_pending", "--timeout=150ms"}, wantError: robot.ErrCodeTimeout, wantMail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			project := t.TempDir()
			var requests, inboxes atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, `{"status":"ok"}`)
					return
				}
				var request struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Name string `json:"name"`
						URI  string `json:"uri"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				var result any
				switch {
				case request.Method == "resources/read":
					text := "[]"
					if strings.HasPrefix(request.Params.URI, "resource://agents/") {
						text = `{"agents":[{"name":"BlueLake"}]}`
					}
					result = map[string]any{"contents": []map[string]string{{"text": text}}}
				case request.Params.Name == "fetch_inbox":
					inboxes.Add(1)
					result = map[string]any{"result": []any{}}
				case request.Params.Name == "ensure_project":
					result = map[string]any{"id": 1, "slug": "wait-project", "human_key": project}
				case request.Params.Name == "health_check":
					result = map[string]string{"status": "ok"}
				default:
					t.Errorf("unexpected Agent Mail request: %s %s", request.Method, request.Params.Name)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			}))
			defer server.Close()

			configPath := filepath.Join(project, "config.toml")
			configText := fmt.Sprintf("[agent_mail]\nenabled = true\nurl = %q\n", server.URL+"/mcp/")
			if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
				t.Fatal(err)
			}
			store := openFastCLIStateStore(t, filepath.Join(project, "state.db"))
			defer store.Close()
			args := []string{"--config=" + configPath, "--robot-format=json"}
			if tc.cancelWait {
				if err := store.CreateRobotWaitHandle(&state.RobotWaitHandle{ID: "cancel-wait", SessionName: "wait-project"}); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--robot-wait-cancel=cancel-wait")
			} else {
				args = append(args, "--robot-wait=wait-project", "--timeout=1s", "--poll=10ms")
			}
			args = append(args, tc.flags...)
			rawArgs, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRobotProcessContractHelper$")
			cmd.Dir = project
			cmd.Env = envWithOverrides(os.Environ(),
				"NTM_TMUX_BINARY="+tmuxBin, "NTM_CLI_WAIT_TEST_ROOT="+tmuxDir, "TMUX=",
				"NTM_ROBOT_CONTRACT_ARGS="+string(rawArgs), "NTM_CONFIG=",
				"XDG_CONFIG_HOME="+filepath.Join(project, "config"), "XDG_DATA_HOME="+filepath.Join(project, "data"),
				"AGENT_MAIL_URL=", "AGENT_MAIL_ENABLED=", "AGENT_MAIL_TOKEN=",
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			wantExit := 0
			if tc.wantError != "" {
				wantExit = 1
			}
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantExit || ctx.Err() != nil {
				t.Fatalf("wait process: %v, want exit %d; stdout=%s stderr=%s", err, wantExit, stdout.String(), stderr.String())
			}
			var response robot.RobotResponse
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
				t.Fatalf("decode wait response: %v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
			}
			if response.Success != (wantExit == 0) || response.ErrorCode != tc.wantError {
				t.Fatalf("unexpected wait response: %s", stdout.String())
			}
			if tc.wantMail {
				if inboxes.Load() == 0 {
					t.Fatalf("attention wait did not collect Agent Mail: %d HTTP requests", requests.Load())
				}
			} else if got := requests.Load(); got != 0 {
				t.Errorf("pane wait made %d unnecessary Agent Mail HTTP requests (%d inbox fetches)", got, inboxes.Load())
			}
			if tc.cancelWait {
				if canceled, err := store.IsRobotWaitHandleCanceled("cancel-wait"); err != nil || !canceled {
					t.Fatalf("durable wait canceled=%t, err=%v", canceled, err)
				}
			}
		})
	}
}

// The transport is fake; the Cobra command, pane parser, classifiers, wait
// engine, response encoding, and process-exit adapter are the real path.
func writeWaitCommandTmuxStub(t *testing.T, unreadable ...string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"panes": "%41_NTM_SEP_1_NTM_SEP_wait-project__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n" +
			"%51_NTM_SEP_1_NTM_SEP_custom-title_NTM_SEP_codex_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_1051_NTM_SEP_1_NTM_SEP_cod_NTM_SEP__NTM_SEP__NTM_SEP_0\n",
		"capture-%41": "claude >\n",
		"capture-%51": "codex >\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, pane := range unreadable {
		if err := os.WriteFile(filepath.Join(dir, "unreadable-"+pane), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const script = `#!/bin/sh
if [ -f "$NTM_CLI_WAIT_TEST_ROOT/block-$1" ]; then
  printf '%s\n' "$1" > "$NTM_CLI_WAIT_TEST_ROOT/blocked-stage"
  exec sleep 2
fi
case "$1" in
  -V) printf 'tmux 3.4\n' ;;
  list-sessions) printf 'wait-project_NTM_SEP_2_NTM_SEP_0_NTM_SEP_1700000000\n' ;;
  has-session)
    if [ "$3" != "=wait-project" ]; then
      printf "can't find session: %s\n" "$3" >&2
      exit 1
    fi
    ;;
  list-panes) cat "$NTM_CLI_WAIT_TEST_ROOT/panes" ;;
  capture-pane)
    pane="$3"
    printf '%s\n' "$pane" >> "$NTM_CLI_WAIT_TEST_ROOT/captured"
    if [ -f "$NTM_CLI_WAIT_TEST_ROOT/hold-$pane" ]; then
      printf '%s\n' "$1" > "$NTM_CLI_WAIT_TEST_ROOT/blocked-stage"
      while [ ! -f "$NTM_CLI_WAIT_TEST_ROOT/release" ]; do sleep 0.01; done
    fi
    if [ -f "$NTM_CLI_WAIT_TEST_ROOT/unreadable-$pane" ]; then
      printf "can't find pane: %s\n" "$pane" >&2
      exit 1
    fi
    cat "$NTM_CLI_WAIT_TEST_ROOT/capture-$pane"
    ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 97 ;;
esac
`
	bin := filepath.Join(dir, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return dir, bin
}

func installWaitCommandTmux(t *testing.T, unreadable ...string) string {
	t.Helper()
	dir, bin := writeWaitCommandTmuxStub(t, unreadable...)
	t.Setenv("NTM_TMUX_BINARY", bin)
	t.Setenv("NTM_CLI_WAIT_TEST_ROOT", dir)
	t.Setenv("TMUX", "")
	previous := tmux.DefaultClient
	fastClient := tmux.NewClient("")
	fastClient.MaxSendDelay = 2 * time.Millisecond
	tmux.DefaultClient = fastClient
	t.Cleanup(func() { tmux.DefaultClient = previous })
	return dir
}

func installKeyedWaitCommandTmux(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, sub := range []string{"cases", "by-target", "sessions", "staging"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const script = `#!/bin/sh
action="$1"
target=
prev=
for arg do
  if [ "$prev" = -t ]; then target="$arg"; fi
  prev="$arg"
done
lookup="${target#=}"
lookup="${lookup%%:*}"
case_dir=
if [ -n "$lookup" ] && [ -f "$NTM_CLI_WAIT_TEST_ROOT/by-target/$lookup" ]; then
  IFS= read -r case_dir < "$NTM_CLI_WAIT_TEST_ROOT/by-target/$lookup"
fi
if [ -n "$case_dir" ] && [ -f "$case_dir/block-$action" ]; then
  printf '%s\n' "$action" > "$case_dir/blocked-stage"
  exec sleep 2
fi
case "$action" in
  -V) printf 'tmux 3.4\n' ;;
  list-sessions)
    for f in "$NTM_CLI_WAIT_TEST_ROOT/sessions"/*; do
      [ -f "$f" ] && cat "$f"
    done
    exit 0
    ;;
  has-session)
    if [ -z "$case_dir" ]; then
      printf "can't find session: %s\n" "$target" >&2
      exit 1
    fi
    ;;
  list-panes)
    if [ -z "$case_dir" ]; then
      printf "can't find session: %s\n" "$target" >&2
      exit 1
    fi
    cat "$case_dir/panes"
    ;;
  capture-pane)
    if [ -z "$case_dir" ]; then
      printf "can't find pane: %s\n" "$target" >&2
      exit 1
    fi
    pane="$target"
    printf '%s\n' "$pane" >> "$case_dir/captured"
    if [ -f "$case_dir/hold-$pane" ]; then
      printf '%s\n' "$action" > "$case_dir/blocked-stage"
      while [ ! -f "$case_dir/release" ]; do sleep 0.01; done
    fi
    if [ -f "$case_dir/unreadable-$pane" ]; then
      printf "can't find pane: %s\n" "$pane" >&2
      exit 1
    fi
    cat "$case_dir/capture-$pane"
    ;;
  *) printf 'unexpected tmux command: %s\n' "$*" >&2; exit 97 ;;
esac
`
	bin := filepath.Join(root, "tmux")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", bin)
	t.Setenv("NTM_CLI_WAIT_TEST_ROOT", root)
	t.Setenv("TMUX", "")
	previous := tmux.DefaultClient
	fastClient := tmux.NewClient("")
	fastClient.MaxSendDelay = 2 * time.Millisecond
	tmux.DefaultClient = fastClient
	t.Cleanup(func() { tmux.DefaultClient = previous })
	return root
}

func registerKeyedWaitCase(t *testing.T, root, session, paneA, paneB string, unreadable ...string) string {
	t.Helper()
	caseDir := filepath.Join(root, "cases", session)
	if err := os.MkdirAll(caseDir, 0700); err != nil {
		t.Fatal(err)
	}
	panes := fmt.Sprintf("%s_NTM_SEP_1_NTM_SEP_%s__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n"+
		"%s_NTM_SEP_1_NTM_SEP_custom-title_NTM_SEP_codex_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_1051_NTM_SEP_1_NTM_SEP_cod_NTM_SEP__NTM_SEP__NTM_SEP_0\n",
		paneA, session, paneB)
	files := map[string]string{
		"panes":            panes,
		"capture-" + paneA: "claude >\n",
		"capture-" + paneB: "codex >\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(caseDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, pane := range unreadable {
		if err := os.WriteFile(filepath.Join(caseDir, "unreadable-"+pane), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeAtomic := func(subDir, name, content string) {
		t.Helper()
		tmpPath := filepath.Join(root, "staging", session+"-"+subDir+"-"+name)
		if err := os.WriteFile(tmpPath, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpPath, filepath.Join(root, subDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{session, paneA, paneB} {
		writeAtomic("by-target", key, caseDir+"\n")
	}
	writeAtomic("sessions", session, session+"_NTM_SEP_2_NTM_SEP_0_NTM_SEP_1700000000\n")
	return caseDir
}

func waitCommandHarnessInMode(t *testing.T, args ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	// Bind --json to a local variable so concurrent subtests never race on the
	// package-level jsonOutput flag; the enclosing batch phase sets jsonOutput
	// once before launching parallel subtests.
	var jsonFlag bool
	cmd := &cobra.Command{Use: "ntm", SilenceErrors: true, SilenceUsage: true}
	cmd.PersistentFlags().BoolVar(&jsonFlag, "json", false, "JSON output")
	cmd.AddCommand(newWaitCmd())
	out, diagnostics := &bytes.Buffer{}, &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(diagnostics)
	cmd.SetArgs(append([]string{"wait"}, args...))
	return cmd, out, diagnostics
}

func decodeWaitCommandResponse(t *testing.T, out *bytes.Buffer) robot.WaitResponse {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
	var response robot.WaitResponse
	if err := decoder.Decode(&response); err != nil {
		t.Fatalf("wait did not emit a JSON response: %v; output=%q", err, out.String())
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("wait emitted more than one JSON document or human text: %v; output=%q", err, out.String())
	}
	if response.Agents == nil {
		t.Fatalf("required agents array was null: %s", out.String())
	}
	return response
}

func assertWaitCommandFailure(t *testing.T, err error, written bool) {
	t.Helper()
	var processExit *robot.ProcessExitError
	if !errors.As(err, &processExit) || processExit.JSONWritten() != written || ExitCode(err) != 1 {
		t.Fatalf("wait exit = %v, want process exit1 with JSONWritten=%t", err, written)
	}
}

func startWaitCommand(t *testing.T, cmd *cobra.Command, parent context.Context) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan error, 1)
	go func() {
		done <- cmd.ExecuteContext(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("wait command did not stop during cleanup")
		}
	})
	return cancel, done
}

func awaitWaitCommandStage(t *testing.T, dir, stage string, done <-chan error) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(2 * time.Millisecond)
	defer poll.Stop()
	for {
		data, _ := os.ReadFile(filepath.Join(dir, "blocked-stage"))
		if strings.TrimSpace(string(data)) == stage {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("wait exited before blocking in %s: %v", stage, err)
		case <-deadline.C:
			t.Fatalf("wait never entered %s", stage)
		case <-poll.C:
		}
	}
}

func TestWaitCommandBatch(t *testing.T) {
	previousJSON := jsonOutput
	t.Cleanup(func() { jsonOutput = previousJSON })

	// list-sessions takes no -t target, so blocking it cannot be keyed per session.
	// Run that single cancellation stage first under its own isolated fixture.
	t.Run("CancellationInterruptsTmuxRead/list-sessions", func(t *testing.T) {
		dir := installWaitCommandTmux(t)
		if err := os.WriteFile(filepath.Join(dir, "block-list-sessions"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		jsonOutput = true
		cmd, out, _ := waitCommandHarnessInMode(t, "wait-project", "--pane=%51", "--until=idle", "--timeout=1m", "--poll=30s", "--json")
		cancel, done := startWaitCommand(t, cmd, t.Context())
		awaitWaitCommandStage(t, dir, "list-sessions", done)
		cancel()
		select {
		case err := <-done:
			assertWaitCommandFailure(t, err, true)
			response := decodeWaitCommandResponse(t, out)
			if response.Success || response.ErrorCode != "CANCELED" || !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted list-sessions became success or another failure: %+v; %v", response, err)
			}
		case <-time.After(time.Second):
			t.Fatal("wait did not interrupt its active list-sessions read")
		}
	})

	root := installKeyedWaitCommandTmux(t)
	nextCaseIdx := 0
	allocCase := func(prefix string) (session, paneA, paneB string) {
		idx := nextCaseIdx
		nextCaseIdx++
		return fmt.Sprintf("wait-%s-%d", prefix, idx), fmt.Sprintf("%%%d", 100+2*idx), fmt.Sprintf("%%%d", 101+2*idx)
	}

	t.Run("json", func(t *testing.T) {
		jsonOutput = true

		for _, stage := range []string{"has-session", "list-panes", "capture-pane"} {
			stage := stage
			session, paneA, paneB := allocCase("cancel-" + stage)
			t.Run("CancellationInterruptsTmuxRead/"+stage, func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				if err := os.WriteFile(filepath.Join(dir, "block-"+stage), nil, 0600); err != nil {
					t.Fatal(err)
				}
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--pane="+paneB, "--until=idle", "--timeout=1m", "--poll=30s", "--json")
				cancel, done := startWaitCommand(t, cmd, t.Context())
				awaitWaitCommandStage(t, dir, stage, done)
				cancel()
				select {
				case err := <-done:
					assertWaitCommandFailure(t, err, true)
					response := decodeWaitCommandResponse(t, out)
					if response.Success || response.ErrorCode != "CANCELED" || !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupted %s became success or another failure: %+v; %v", stage, response, err)
					}
				case <-time.After(time.Second):
					t.Fatalf("wait did not interrupt its active %s read", stage)
				}
			})
		}

		for _, stage := range []string{"has-session", "list-panes", "capture-pane"} {
			stage := stage
			session, paneA, paneB := allocCase("timeout-" + stage)
			t.Run("TimeoutInterruptsTmuxRead/"+stage, func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				if err := os.WriteFile(filepath.Join(dir, "block-"+stage), nil, 0600); err != nil {
					t.Fatal(err)
				}
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--pane="+paneB, "--until=idle", "--timeout=70ms", "--poll=30s", "--json")
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				start := time.Now()
				err := cmd.ExecuteContext(ctx)
				elapsed := time.Since(start)
				assertWaitCommandFailure(t, err, true)
				response := decodeWaitCommandResponse(t, out)
				if response.Success || response.ErrorCode != robot.ErrCodeTimeout || elapsed > time.Second {
					t.Fatalf("active %s read postponed or changed timeout: elapsed=%s response=%+v", stage, elapsed, response)
				}
				data, readErr := os.ReadFile(filepath.Join(dir, "blocked-stage"))
				if readErr != nil || strings.TrimSpace(string(data)) != stage {
					t.Fatalf("test did not enter the intended %s read: %q; %v", stage, data, readErr)
				}
				if stage == "capture-pane" && strings.Join(response.AgentsPending, ",") != paneB {
					t.Fatalf("first-capture timeout lost its selected physical target: %+v", response)
				}
			})
		}

		{
			session, paneA, paneB := allocCase("late-ready")
			t.Run("TimeoutRejectsLateReadyCapture", func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				if err := os.WriteFile(filepath.Join(dir, "hold-"+paneB), nil, 0600); err != nil {
					t.Fatal(err)
				}
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--pane="+paneB, "--until=idle", "--timeout=70ms", "--poll=30s", "--json")
				_, done := startWaitCommand(t, cmd, t.Context())
				awaitWaitCommandStage(t, dir, "capture-pane", done)

				// Without a deadline-aware capture, this transport eventually returns a
				// valid ready prompt, which used to publish success after the timeout.
				releaseDone := make(chan error, 1)
				release := time.AfterFunc(200*time.Millisecond, func() {
					releaseDone <- os.WriteFile(filepath.Join(dir, "release"), nil, 0600)
				})
				t.Cleanup(func() {
					if release.Stop() {
						if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
							t.Error(err)
						}
					} else if err := <-releaseDone; err != nil {
						t.Error(err)
					}
				})

				select {
				case err := <-done:
					assertWaitCommandFailure(t, err, true)
					response := decodeWaitCommandResponse(t, out)
					if response.Success || response.ErrorCode != robot.ErrCodeTimeout || strings.Join(response.AgentsPending, ",") != paneB {
						t.Fatalf("late ready capture bypassed the deadline or lost pending target: %+v; %v", response, err)
					}
				case <-time.After(time.Second):
					t.Fatal("wait did not interrupt the delayed ready capture")
				}
			})
		}

		for _, tc := range []struct {
			name    string
			flags   []string
			success bool
		}{
			{name: "all"},
			{name: "explicit all", flags: []string{"--pane=-1"}},
			{name: "any", flags: []string{"--any"}, success: true},
			{name: "count needs two", flags: []string{"--any", "--count=2"}},
		} {
			tc := tc
			session, paneA, paneB := allocCase("unreadable")
			t.Run("KeepsUnreadableTargetsPending/"+tc.name, func(t *testing.T) {
				t.Parallel()
				registerKeyedWaitCase(t, root, session, paneA, paneB, paneA)
				args := []string{session, "--until=idle", "--timeout=60ms", "--poll=30s", "--json"}
				cmd, out, diagnostics := waitCommandHarnessInMode(t, append(args, tc.flags...)...)
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				err := cmd.ExecuteContext(ctx)
				response := decodeWaitCommandResponse(t, out)
				if response.Success != tc.success || response.Session != session || response.Condition != "idle" {
					t.Fatalf("unexpected wait outcome: %+v; error=%v", response, err)
				}
				if tc.success {
					if err != nil || len(response.Agents) != 1 || response.Agents[0].Pane != paneB || response.Agents[0].State != "WAITING" {
						t.Fatalf("ANY did not accept the one observed matching agent: %+v; error=%v", response, err)
					}
				} else {
					assertWaitCommandFailure(t, err, true)
					if response.ErrorCode != robot.ErrCodeTimeout || strings.Join(response.AgentsPending, ",") != paneA {
						t.Fatalf("unreadable target was dropped from the ALL/count set: %+v", response)
					}
				}
				if diagnostics.Len() != 0 {
					t.Fatalf("JSON wait leaked diagnostics: %q", diagnostics.String())
				}
			})
		}

		{
			session, paneA, paneB := allocCase("timeout-poll")
			t.Run("TimeoutInterruptsLongPoll", func(t *testing.T) {
				t.Parallel()
				registerKeyedWaitCase(t, root, session, paneA, paneB, paneA)
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--until=idle", "--timeout=60ms", "--poll=30s", "--json")
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				start := time.Now()
				err := cmd.ExecuteContext(ctx)
				elapsed := time.Since(start)
				assertWaitCommandFailure(t, err, true)
				response := decodeWaitCommandResponse(t, out)
				if response.ErrorCode != robot.ErrCodeTimeout || elapsed > time.Second {
					t.Fatalf("poll interval postponed timeout: elapsed=%s response=%+v", elapsed, response)
				}
				if strings.Join(response.AgentsPending, ",") != paneA {
					t.Fatalf("timeout lost unreadable target evidence: %+v", response)
				}
			})
		}

		{
			session, paneA, paneB := allocCase("cancel-poll-json")
			t.Run("CancellationInterruptsLongPoll/json", func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--until=generating", "--timeout=1m", "--poll=30s", "--json")
				cancel, done := startWaitCommand(t, cmd, t.Context())
				deadline := time.After(2 * time.Second)
				poll := time.NewTicker(2 * time.Millisecond)
				defer poll.Stop()
			observing:
				for {
					select {
					case err := <-done:
						t.Fatalf("wait exited before observing both pending targets: %v", err)
					case <-deadline:
						t.Fatal("wait never observed both targets")
					case <-poll.C:
						data, _ := os.ReadFile(filepath.Join(dir, "captured"))
						if strings.Contains(string(data), paneA+"\n") && strings.Contains(string(data), paneB+"\n") {
							break observing
						}
					}
				}
				start := time.Now()
				cancel()
				select {
				case err := <-done:
					assertWaitCommandFailure(t, err, true)
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("wait lost cancellation cause: %v", err)
					}
					response := decodeWaitCommandResponse(t, out)
					if response.ErrorCode != "CANCELED" {
						t.Fatalf("wait changed cancellation into another failure: %+v", response)
					}
				case <-time.After(time.Second):
					t.Fatalf("wait ignored cancellation during its long poll (%s)", time.Since(start))
				}
			})
		}

		for _, selectorKind := range []string{"paneID", "1.1", "1"} {
			selectorKind := selectorKind
			session, paneA, paneB := allocCase("canonical")
			t.Run("CanonicalSelectorsDoNotRetargetAcrossWindows/"+selectorKind, func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB, paneA)
				selector := selectorKind
				if selector == "paneID" {
					selector = paneB
				}
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--pane="+selector, "--until=idle", "--timeout=1s", "--json")
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatalf("canonical selector %q failed: %v; %s", selector, err, out.String())
				}
				response := decodeWaitCommandResponse(t, out)
				if !response.Success || len(response.Agents) != 1 || response.Agents[0].Pane != paneB {
					t.Fatalf("canonical selector %q matched the wrong physical pane: %+v", selector, response)
				}
				data, err := os.ReadFile(filepath.Join(dir, "captured"))
				if err != nil || string(data) != paneB+"\n" {
					t.Fatalf("canonical selector captured an unselected pane: %q; %v", data, err)
				}
			})
		}

		{
			session, paneA, paneB := allocCase("legacy-single")
			t.Run("CanonicalSelectorsDoNotRetargetAcrossWindows/legacy single-window index", func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				panes := fmt.Sprintf("%s_NTM_SEP_1_NTM_SEP_%s__cc_1_NTM_SEP_claude_NTM_SEP_120_NTM_SEP_40_NTM_SEP_1_NTM_SEP_1041_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n", paneA, session)
				if err := os.WriteFile(filepath.Join(dir, "panes"), []byte(panes), 0600); err != nil {
					t.Fatal(err)
				}
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--pane=1", "--until=idle", "--timeout=1s", "--json")
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatalf("legacy --pane=1 failed: %v; %s", err, out.String())
				}
				response := decodeWaitCommandResponse(t, out)
				if len(response.Agents) != 1 || response.Agents[0].Pane != paneA {
					t.Fatalf("single-window pane index changed meaning: %+v", response)
				}
			})
		}

		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{name: "two distinct agents", args: []string{"--any", "--count=2"}, want: "both"},
			{name: "claude alias", args: []string{"--type=cc"}, want: "paneA"},
			{name: "codex alias and parsed type", args: []string{"--type=openai-codex"}, want: "paneB"},
		} {
			tc := tc
			session, paneA, paneB := allocCase("alias")
			t.Run("CountAndAgentTypeAliases/"+tc.name, func(t *testing.T) {
				t.Parallel()
				registerKeyedWaitCase(t, root, session, paneA, paneB)
				args := []string{session, "--until=idle,healthy", "--timeout=1s", "--json"}
				cmd, out, _ := waitCommandHarnessInMode(t, append(args, tc.args...)...)
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatalf("wait with %v failed: %v; %s", tc.args, err, out.String())
				}
				response := decodeWaitCommandResponse(t, out)
				var panes []string
				for _, agent := range response.Agents {
					panes = append(panes, agent.Pane)
				}
				want := paneA + "," + paneB
				if tc.want == "paneA" {
					want = paneA
				} else if tc.want == "paneB" {
					want = paneB
				}
				if !response.Success || strings.Join(panes, ",") != want {
					t.Fatalf("wait with %v matched the wrong targets: %+v (want %s)", tc.args, response, want)
				}
			})
		}

		for _, tc := range []struct {
			name    string
			missing bool
			flags   []string
			code    string
		}{
			{name: "invalid condition", flags: []string{"--until=nonsense"}, code: robot.ErrCodeInvalidFlag},
			{name: "invalid selector", flags: []string{"--pane=one.two"}, code: robot.ErrCodeInvalidFlag},
			{name: "missing pane", flags: []string{"--pane=%999"}, code: robot.ErrCodePaneNotFound},
			{name: "missing session", missing: true, code: robot.ErrCodeSessionNotFound},
			{name: "invalid type", flags: []string{"--type=nonsense"}, code: robot.ErrCodeInvalidFlag},
			{name: "zero count", flags: []string{"--any", "--count=0"}, code: robot.ErrCodeInvalidFlag},
			{name: "zero poll", flags: []string{"--poll=0"}, code: robot.ErrCodeInvalidFlag},
			{name: "negative timeout", flags: []string{"--timeout=-1s"}, code: robot.ErrCodeInvalidFlag},
			{name: "agent error", flags: []string{"--exit-on-error"}, code: "AGENT_ERROR"},
		} {
			tc := tc
			session, paneA, paneB := allocCase("failcode")
			t.Run("JSONPreservesFailureCodes/"+tc.name, func(t *testing.T) {
				t.Parallel()
				targetSession := session
				if tc.missing {
					targetSession = "missing-wait-session"
				} else {
					dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
					if tc.code == "AGENT_ERROR" {
						if err := os.WriteFile(filepath.Join(dir, "capture-"+paneA), []byte("Rate limit exceeded\n"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				args := []string{targetSession, "--timeout=1s", "--json"}
				cmd, out, diagnostics := waitCommandHarnessInMode(t, append(args, tc.flags...)...)
				err := cmd.ExecuteContext(t.Context())
				assertWaitCommandFailure(t, err, true)
				response := decodeWaitCommandResponse(t, out)
				if response.Success || response.ErrorCode != tc.code || response.Error == "" {
					t.Fatalf("failure was flattened or lost: %+v; error=%v", response, err)
				}
				if diagnostics.Len() != 0 {
					t.Fatalf("failure leaked a second diagnostic: %q", diagnostics.String())
				}
				if tc.code == "AGENT_ERROR" && (len(response.Agents) != 1 || response.Agents[0].Pane != paneA || response.Agents[0].State != "ERROR") {
					t.Fatalf("agent failure lost its originating pane: %+v", response)
				}
			})
		}

		{
			session, paneA, paneB := allocCase("precanceled")
			t.Run("CanceledBeforeSessionLookup", func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--json")
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				err := cmd.ExecuteContext(ctx)
				assertWaitCommandFailure(t, err, true)
				response := decodeWaitCommandResponse(t, out)
				if response.ErrorCode != "CANCELED" || !errors.Is(err, context.Canceled) {
					t.Fatalf("pre-canceled wait did not preserve cancellation: %+v %v", response, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "captured")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("pre-canceled wait still captured pane output: %v", err)
				}
			})
		}

		{
			session, paneA, paneB := allocCase("writer-fail")
			t.Run("JSONEncodingFailurePreservesWriterError", func(t *testing.T) {
				t.Parallel()
				registerKeyedWaitCase(t, root, session, paneA, paneB)
				cmd, _, _ := waitCommandHarnessInMode(t, session, "--pane="+paneB, "--until=idle", "--timeout=1s", "--json")
				writeErr := errors.New("wait output writer failed")
				cmd.SetOut(waitCommandFailingWriter{err: writeErr})
				err := cmd.ExecuteContext(t.Context())
				assertWaitCommandFailure(t, err, false)
				if !errors.Is(err, writeErr) {
					t.Fatalf("wait lost the actual encoding failure: %v", err)
				}
			})
		}
	})

	t.Run("human", func(t *testing.T) {
		jsonOutput = false

		{
			session, paneA, paneB := allocCase("human-cancel")
			t.Run("CancellationInterruptsLongPoll/human", func(t *testing.T) {
				t.Parallel()
				dir := registerKeyedWaitCase(t, root, session, paneA, paneB)
				cmd, out, _ := waitCommandHarnessInMode(t, session, "--until=generating", "--timeout=1m", "--poll=30s")
				cancel, done := startWaitCommand(t, cmd, t.Context())
				deadline := time.After(2 * time.Second)
				poll := time.NewTicker(2 * time.Millisecond)
				defer poll.Stop()
			observing:
				for {
					select {
					case err := <-done:
						t.Fatalf("wait exited before observing both pending targets: %v", err)
					case <-deadline:
						t.Fatal("wait never observed both targets")
					case <-poll.C:
						data, _ := os.ReadFile(filepath.Join(dir, "captured"))
						if strings.Contains(string(data), paneA+"\n") && strings.Contains(string(data), paneB+"\n") {
							break observing
						}
					}
				}
				start := time.Now()
				cancel()
				select {
				case err := <-done:
					assertWaitCommandFailure(t, err, false)
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("wait lost cancellation cause: %v", err)
					}
					if !strings.Contains(out.String(), "context canceled") {
						t.Fatalf("human wait omitted cancellation outcome: %q", out.String())
					}
				case <-time.After(time.Second):
					t.Fatalf("wait ignored cancellation during its long poll (%s)", time.Since(start))
				}
			})
		}

		{
			session, paneA, paneB := allocCase("human-output")
			t.Run("HumanOutputShowsResultAndPhysicalPane", func(t *testing.T) {
				t.Parallel()
				registerKeyedWaitCase(t, root, session, paneA, paneB, paneA)
				cmd, out, diagnostics := waitCommandHarnessInMode(t, session, "--pane=1.1", "--until=idle", "--timeout=1s")
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatalf("human wait failed: %v; %q", err, out.String())
				}
				for _, fragment := range []string{"Waiting for '" + session + "' until idle", "Condition 'idle' met", paneB + ": WAITING"} {
					if !strings.Contains(out.String(), fragment) {
						t.Fatalf("human wait omitted %q: %q", fragment, out.String())
					}
				}
				if diagnostics.Len() != 0 {
					t.Fatalf("explicit session produced unexpected diagnostics: %q", diagnostics.String())
				}
			})
		}
	})
}

type waitCommandFailingWriter struct{ err error }

func (w waitCommandFailingWriter) Write([]byte) (int, error) { return 0, w.err }
