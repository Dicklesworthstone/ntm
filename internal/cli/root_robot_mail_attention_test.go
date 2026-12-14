package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func newAttentionMailTestCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "ntm"}
	cmd.Flags().String("attention-mail-to", "", "")
	var condition string
	cmd.Flags().StringVar(&condition, "wait-until", "idle", "")
	cmd.Flags().StringVar(&condition, "condition", "idle", "")
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestRobotAttentionMailFlagValidation(t *testing.T) {
	if rootCmd.Flags().Lookup("attention-mail-to") == nil {
		t.Fatal("root command does not expose the recipient selector")
	}
	for _, tc := range []struct {
		name, command string
		args          []string
		wantError     bool
	}{
		{name: "unchanged status", command: "robot-status"},
		{name: "attention", command: "robot-attention", args: []string{"--attention-mail-to=BlueLake"}},
		{name: "mail wait", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake", "--wait-until=mail_pending"}},
		{name: "mixed wait alias", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake", "--condition=idle, mail_ack_required"}},
		{name: "attention wait", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake", "--wait-until=attention"}},
		{name: "empty recipient", command: "robot-attention", args: []string{"--attention-mail-to="}, wantError: true},
		{name: "blank recipient", command: "robot-wait", args: []string{"--attention-mail-to=  ", "--wait-until=mail_pending"}, wantError: true},
		{name: "pane wait", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake", "--wait-until=idle"}, wantError: true},
		{name: "default wait", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake"}, wantError: true},
		{name: "unknown condition", command: "robot-wait", args: []string{"--attention-mail-to=BlueLake", "--wait-until=nonsense"}, wantError: true},
		{name: "status", command: "robot-status", args: []string{"--attention-mail-to=BlueLake"}, wantError: true},
		{name: "digest", command: "robot-digest", args: []string{"--attention-mail-to=BlueLake"}, wantError: true},
		{name: "mail listing", command: "robot-mail", args: []string{"--attention-mail-to=BlueLake"}, wantError: true},
		{name: "no robot command", args: []string{"--attention-mail-to=BlueLake"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRobotAttentionMailFlags(newAttentionMailTestCommand(t, tc.args...), tc.command)
			if (err != nil) != tc.wantError || err != nil && !strings.Contains(err.Error(), "--attention-mail-to") {
				t.Fatalf("validation = %v, want error=%t", err, tc.wantError)
			}
		})
	}
}

func TestRobotAttentionMailOptionsRemainLazyAndRetainCommandCancellation(t *testing.T) {
	cmd := newAttentionMailTestCommand(t)
	if recipient, refresh := robotAttentionMailOptions(cmd, "resolved-session"); recipient != "" || refresh != nil {
		t.Fatal("absent selector changed the existing attention behavior")
	}
	cmd = newAttentionMailTestCommand(t, "--attention-mail-to= BlueLake ")
	ctx, cancel := context.WithCancel(t.Context())
	cmd.SetContext(ctx)
	cancel()
	recipient, refresh := robotAttentionMailOptions(cmd, "resolved-session")
	if recipient != "BlueLake" || refresh == nil {
		t.Fatalf("dispatch options lost recipient or reader: %q, reader=%t", recipient, refresh != nil)
	}
	// Construction must not resolve the session or fetch mail. The callback
	// retains command cancellation even when attention passes another context.
	if _, err := refresh(t.Context(), &robot.AttentionFeed{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("reader detached from the command: %v", err)
	}
}

// Exercise real root startup, flag validation, dispatch, inbox observation and
// wake output. A standalone operator needs neither tmux nor a roster sweep.
func TestRobotAttentionMailStandaloneCommandFetchesOnlySelectedInbox(t *testing.T) {
	project := t.TempDir()
	canonical := state.CanonicalAttentionProject(project)
	var requests, inboxes atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("standalone attention made an unexpected health request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "only the selected inbox may be read", http.StatusBadRequest)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode inbox request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		args := request.Params.Arguments
		if request.Method != "tools/call" || request.Params.Name != "fetch_inbox" ||
			args["project_key"] != canonical || args["agent_name"] != "BlueLake" ||
			args["mark_read"] != false || args["include_bodies"] == true {
			t.Errorf("unexpected Agent Mail action or scope: method=%s tool=%s arguments=%v", request.Method, request.Params.Name, args)
			http.Error(w, "health, roster, registration and mutations are forbidden", http.StatusBadRequest)
			return
		}
		inboxes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID,
			"result": []any{map[string]any{
				"id": 411, "from": "GreenStone", "subject": "Selected operator needs attention",
				"read_ts": nil, "ack_required": false,
			}},
		})
	}))
	defer server.Close()
	configPath := filepath.Join(project, "config.toml")
	configText := fmt.Sprintf("[agent_mail]\nenabled = true\nurl = %q\n", server.URL+"/mcp/")
	if err := os.WriteFile(configPath, []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	seedCLIStateDB(t, filepath.Join(project, "state.db"))
	args, err := json.Marshal([]string{
		"--config=" + configPath, "--robot-format=json", "--robot-attention",
		"--attention-mail-to=BlueLake", "--attention-condition=mail_pending", "--attention-cursor=0",
		"--attention-timeout=3s", "--attention-poll=10ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRobotProcessContractHelper$")
	cmd.Dir = project
	cmd.Env = envWithOverrides(os.Environ(),
		"NTM_ROBOT_CONTRACT_ARGS="+string(args), "NTM_CONFIG=", "NTM_STATE_DIR="+project,
		"XDG_CONFIG_HOME="+filepath.Join(project, "config"), "XDG_DATA_HOME="+filepath.Join(project, "data"),
		"NTM_TMUX_BINARY="+filepath.Join(project, "tmux-not-installed"), "TMUX=",
		"AGENT_MAIL_URL=", "AGENT_MAIL_ENABLED=", "AGENT_MAIL_TOKEN=",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		t.Fatalf("standalone attention process failed: %v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	var response robot.AttentionResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode attention output: %v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	}
	if !response.Success || response.MatchedCondition != robot.WaitConditionMailPending || response.TriggerEvent == nil ||
		response.TriggerEvent.Category != robot.EventCategoryMail || response.TriggerEvent.Details["to"] != "BlueLake" ||
		response.TriggerEvent.Details["project_dir"] != canonical || response.TriggerEvent.Details["message_id"] != float64(411) {
		t.Fatalf("selected inbox did not wake the real CLI: %s", stdout.String())
	}
	if requests.Load() != 1 || inboxes.Load() != 1 {
		t.Fatalf("standalone attention made %d HTTP requests and %d inbox reads, want exactly one selected inbox read", requests.Load(), inboxes.Load())
	}
}

func TestRobotAttentionMailPollerPinsLiveProjectAndThrottlesSuccess(t *testing.T) {
	project := t.TempDir()
	canonical := state.CanonicalAttentionProject(project)
	now := time.Now()
	listed, paths, polls := 0, 0, 0
	fail := false
	feed := &robot.AttentionFeed{}
	p := &robotAttentionMailPoller{
		commandContext: t.Context(), session: "resolved-session", recipient: "BlueLake", configPath: "/selected/config.toml",
		getPanes: func(ctx context.Context, session string) ([]tmux.Pane, error) {
			listed++
			if session != "resolved-session" {
				t.Errorf("resolved session lost: %q", session)
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Error("live topology lookup lost the wait budget")
			}
			return []tmux.Pane{{ID: "%7"}}, nil
		},
		panePath: func(context.Context, string) (string, error) { paths++; return project, nil },
		projectRoot: func() string {
			t.Error("named session used the caller's directory")
			return t.TempDir()
		},
		refreshInbox: func(ctx context.Context, observed *robot.AttentionFeed, scope, recipient, configPath string) error {
			polls++
			if observed != feed || scope != canonical || recipient != "BlueLake" || configPath != "/selected/config.toml" {
				t.Errorf("wrong inbox scope/config: feed=%t project=%q recipient=%q config=%q", observed == feed, scope, recipient, configPath)
			}
			if fail {
				return errors.New("inbox unavailable")
			}
			return ctx.Err()
		},
		now: func() time.Time { return now },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, delta := range []time.Duration{0, 999 * time.Millisecond, time.Millisecond} {
		now = now.Add(delta)
		if got, err := p.refresh(ctx, feed); err != nil || got != canonical {
			t.Fatalf("refresh = %q, %v", got, err)
		}
	}
	if listed != 1 || paths != 1 || polls != 2 {
		t.Fatalf("scope was reprobed or inbox was overpolled: lists=%d paths=%d polls=%d", listed, paths, polls)
	}
	now = now.Add(time.Second)
	fail = true
	if _, err := p.refresh(ctx, feed); err == nil {
		t.Fatal("inbox failure was hidden")
	}
	fail = false
	if _, err := p.refresh(ctx, feed); err != nil || polls != 4 {
		t.Fatalf("failed poll incorrectly throttled the retry: polls=%d error=%v", polls, err)
	}
}

func TestRobotAttentionMailPollerStandaloneCanonicalProject(t *testing.T) {
	project := t.TempDir()
	alias := filepath.Join(t.TempDir(), "project-link")
	if err := os.Symlink(project, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	canonical := state.CanonicalAttentionProject(project)
	p := &robotAttentionMailPoller{
		projectRoot: func() string { return alias },
		getPanes: func(context.Context, string) ([]tmux.Pane, error) {
			t.Error("standalone recipient queried tmux")
			return nil, nil
		},
		refreshInbox: func(_ context.Context, _ *robot.AttentionFeed, scope, _, _ string) error {
			if scope != canonical {
				t.Errorf("standalone project was not canonical: %q", scope)
			}
			return nil
		},
		now: time.Now,
	}
	if got, err := p.refresh(t.Context(), &robot.AttentionFeed{}); err != nil || got != canonical {
		t.Fatalf("standalone scope = %q, %v", got, err)
	}
}

func TestRobotAttentionMailPollerRejectsUnprovenSessionScope(t *testing.T) {
	for _, kind := range []string{"missing session", "no live panes", "different projects", "unavailable path"} {
		t.Run(kind, func(t *testing.T) {
			left, right := t.TempDir(), t.TempDir()
			p := &robotAttentionMailPoller{
				session: "target",
				getPanes: func(context.Context, string) ([]tmux.Pane, error) {
					if kind == "missing session" {
						return nil, errors.New("session disappeared")
					}
					if kind == "no live panes" {
						return []tmux.Pane{{ID: "%1", Dead: true}}, nil
					}
					return []tmux.Pane{{ID: "%1"}, {ID: "%2"}}, nil
				},
				panePath: func(_ context.Context, id string) (string, error) {
					if kind == "unavailable path" {
						return "", errors.New("pane disappeared")
					}
					if id == "%1" {
						return left, nil
					}
					return right, nil
				},
				projectRoot: func() string { t.Error("failed session lookup fell back to cwd"); return left },
				refreshInbox: func(context.Context, *robot.AttentionFeed, string, string, string) error {
					t.Error("unproven project reached an inbox")
					return nil
				},
				now: time.Now,
			}
			if _, err := p.refresh(t.Context(), &robot.AttentionFeed{}); err == nil || p.project != "" {
				t.Fatalf("unproven project was accepted: project=%q error=%v", p.project, err)
			}
		})
	}
}

func TestRobotAttentionMailPollerCancelsInFlightObservations(t *testing.T) {
	for _, stage := range []string{"topology", "inbox"} {
		for _, source := range []string{"command", "wait"} {
			t.Run(stage+"/"+source, func(t *testing.T) {
				commandCtx, cancelCommand := context.WithCancel(t.Context())
				defer cancelCommand()
				waitCtx, cancelWait := context.WithCancel(t.Context())
				defer cancelWait()
				entered := make(chan struct{})
				p := &robotAttentionMailPoller{commandContext: commandCtx, session: "target", now: time.Now}
				if stage == "topology" {
					p.getPanes = func(ctx context.Context, _ string) ([]tmux.Pane, error) {
						close(entered)
						<-ctx.Done()
						return nil, ctx.Err()
					}
				} else {
					p.project = t.TempDir()
					p.refreshInbox = func(ctx context.Context, _ *robot.AttentionFeed, _, _, _ string) error {
						close(entered)
						<-ctx.Done()
						return ctx.Err()
					}
				}
				done := make(chan error, 1)
				go func() { _, err := p.refresh(waitCtx, &robot.AttentionFeed{}); done <- err }()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("reader did not reach observation")
				}
				if source == "command" {
					cancelCommand()
				} else {
					cancelWait()
				}
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) || !p.lastSuccess.IsZero() {
						t.Fatalf("canceled observation reported success: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("reader ignored cancellation")
				}
			})
		}
	}
}
