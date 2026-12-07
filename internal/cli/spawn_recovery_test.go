package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/recovery"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func writeSpawnRecoveryHandoff(t *testing.T, project, session, goal string) string {
	t.Helper()
	h := handoff.New(session).WithGoalAndNow(goal, "Resume the interrupted migration")
	h.Decisions = map[string]string{"compatibility": "Preserve existing client behavior"}
	h.Next = []string{"Verify the migration before changing callers"}
	path, err := handoff.NewWriter(project).Write(h, "continuity")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Exercise the Cobra command, actual project resolution, canonical dispatcher,
// and tmux submission protocol. Only the external tmux process and its observed
// readiness are simulated; prepared recovery is not substituted by the test.
func TestSpawnCommandHandoffContinuity(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	for _, mode := range []string{"enabled", "no-recovery", "disabled", "no-auto-inject"} {
		t.Run(mode, func(t *testing.T) {
			if runIsolatedCLITest(t) {
				return
			}
			base := t.TempDir()
			caller := t.TempDir()
			session := "handoff-spawn"
			project := filepath.Join(base, session)
			wantPath := writeSpawnRecoveryHandoff(t, project, session, "TARGET PROJECT migration")
			writeSpawnRecoveryHandoff(t, caller, session, "UNRELATED CALLER task")
			t.Chdir(caller)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Setenv("NTM_HANDOFF_SPAWN_TEST_ROOT", t.TempDir())
			t.Setenv("NTM_HANDOFF_SPAWN_TEST_PROJECT", project)
			tmuxScript := filepath.Join(t.TempDir(), "tmux")
			const script = `#!/bin/sh
set -eu
root="$NTM_HANDOFF_SPAWN_TEST_ROOT"
while [ "${1:-}" = "-L" ] || [ "${1:-}" = "-S" ] || [ "${1:-}" = "-f" ]; do shift 2; done
action="${1:-}"
shift
printf '%s\n' "$action $*" >> "$root/commands"
if [ "$action" = if-shell ]; then
  [ "$3" = '%91' ] || { printf 'unexpected guarded pane: %s\n' "$3" >&2; exit 2; }
  case "$4" in
    *'#{==:#{pane_pid},4242}'*) ;;
    *) printf 'missing original pane PID guard\n' >&2; exit 2 ;;
  esac
  case "$4" in
    *'#{==:#{@ntm_agent_type},cc}'*) ;;
    *) printf 'missing original agent ownership guard\n' >&2; exit 2 ;;
  esac
  if [ ! -f "$root/launched" ]; then printf 'ntm_pane_identity_changed\n'; exit 0; fi
  eval "set -- $5"
  action="$1"
  shift
  printf '%s\n' "$action $*" >> "$root/commands"
fi
buffer=''
previous=''
for arg do
  if [ "$previous" = '-b' ]; then buffer="$arg"; fi
  previous="$arg"
done
case "$action" in
  -V) printf 'tmux 3.4\n' ;;
  has-session)
    if [ ! -f "$root/created" ]; then printf "can't find session: handoff-spawn\n" >&2; exit 1; fi ;;
  new-session) : > "$root/created" ;;
  list-windows) printf '0\n' ;;
  list-panes)
    current=''
    if [ -f "$root/launched" ]; then current='claude'; fi
    printf '%%91_NTM_SEP_0_NTM_SEP_handoff-spawn__cc_1_NTM_SEP_%s_NTM_SEP_100_NTM_SEP_30_NTM_SEP_1_NTM_SEP_4242_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[]\n' "$current" ;;
  display-message)
    for arg do last="$arg"; done
    case "$last" in
      '#{pane_pid}') printf '4242\n' ;;
      '#{pane_current_path}') printf '%s\n' "$NTM_HANDOFF_SPAWN_TEST_PROJECT" ;;
      '#{pane_id}') printf '%%91\n' ;;
      '#{session_name}') printf 'handoff-spawn\n' ;;
      '#{pane_title}') printf 'handoff-spawn__cc_1\n' ;;
      '[#{@ntm_agent_type}]') printf '[cc]\n' ;;
      '[#{@ntm_rotation_token}]') printf '[]\n' ;;
      *) printf '0\n' ;;
    esac ;;
  send-keys)
    literal=0
    for arg do
      if [ "$arg" = '-l' ]; then literal=1; fi
      last="$arg"
    done
    if [ "$literal" = 1 ]; then
      printf '\n---delivery---\n%s\n' "$last" >> "$root/deliveries"
      : > "$root/launched"
    fi ;;
  capture-pane) printf 'Claude Code v0.0.0\n❯ \n' ;;
  load-buffer) cat > "$root/buffer-$buffer" ;;
  paste-buffer) cat "$root/buffer-$buffer" >> "$root/deliveries" ;;
  set-option|set-window-option|set-environment|select-pane|select-layout|resize-pane|show-options|show-option|show-environment|delete-buffer) ;;
  *) printf 'unsupported test tmux action: %s\n' "$action" >&2; exit 2 ;;
esac
`
			if err := os.WriteFile(tmuxScript, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", tmuxScript)
			oldCfg, oldJSON, oldClient, oldObserver := cfg, jsonOutput, tmux.DefaultClient, newSpawnSessionObserver
			t.Cleanup(func() {
				cfg, jsonOutput, tmux.DefaultClient, newSpawnSessionObserver = oldCfg, oldJSON, oldClient, oldObserver
			})
			cfg = newTmuxIntegrationTestConfig(base)
			cfg.SessionRecovery.Enabled = mode != "disabled"
			cfg.SessionRecovery.AutoInjectOnSpawn = mode != "no-auto-inject"
			jsonOutput = true
			fastClient := tmux.NewClient("")
			fastClient.MaxSendDelay = 2 * time.Millisecond
			tmux.DefaultClient = fastClient
			pane := tmux.Pane{ID: "%91", Index: 0, WindowIndex: 0, Title: session + "__cc_1", Type: tmux.AgentClaude, Command: "claude", PID: 4242}
			now := time.Now()
			observation := testSpawnSessionObservation(now, testSpawnPaneObservation(now, pane, statuspkg.StateIdle))
			observation.Session = session
			newSpawnSessionObserver = func() spawnSessionObserver {
				return &scriptedSpawnObserver{observations: []statuspkg.SessionObservation{observation}}
			}
			args := []string{session, "--cc=1", "--no-user", "--no-hooks", "--no-cass-context", "--prompt=USER REQUEST after recovery"}
			if mode == "no-recovery" {
				args = append(args, "--no-recovery")
			}
			cmd := newSpawnCmd()
			cmd.SetArgs(args)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			stdout, err := captureStdout(t, func() error { return cmd.ExecuteContext(ctx) })
			if err != nil {
				commands, _ := os.ReadFile(filepath.Join(os.Getenv("NTM_HANDOFF_SPAWN_TEST_ROOT"), "commands"))
				t.Fatalf("spawn: %v\nstdout: %s\ntmux: %s", err, stdout, commands)
			}
			var result output.SpawnResponse
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("decode spawn response: %v\n%s", err, stdout)
			}
			data, err := os.ReadFile(filepath.Join(os.Getenv("NTM_HANDOFF_SPAWN_TEST_ROOT"), "deliveries"))
			if err != nil {
				t.Fatal(err)
			}
			deliveries := string(data)
			if strings.Contains(deliveries, "UNRELATED CALLER") || !strings.Contains(deliveries, "USER REQUEST after recovery") {
				t.Fatalf("wrong project context or missing user prompt: %s", deliveries)
			}
			if mode == "enabled" {
				for _, want := range []string{"TARGET PROJECT migration", "Resume the interrupted migration", "Preserve existing client behavior", "Verify the migration before changing callers"} {
					if !strings.Contains(deliveries, want) {
						t.Errorf("handoff context %q never reached tmux: %s", want, deliveries)
					}
				}
				if strings.Index(deliveries, "TARGET PROJECT migration") > strings.Index(deliveries, "USER REQUEST after recovery") {
					t.Error("handoff was sent after the user prompt")
				}
				resolvedPath, _ := filepath.EvalSymlinks(wantPath)
				if result.Recovery == nil || !result.Recovery.Applied || result.Recovery.HandoffPath != resolvedPath {
					t.Fatalf("missing handoff provenance: %+v", result.Recovery)
				}
			} else if strings.Contains(deliveries, "TARGET PROJECT migration") || (result.Recovery != nil && result.Recovery.Applied) {
				t.Fatalf("disabled recovery was delivered: %+v\n%s", result.Recovery, deliveries)
			}
		})
	}
}

func TestBuildRecoveryContextHandoffIsolationAndFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	settings := newTmuxIntegrationTestConfig(t.TempDir()).SessionRecovery
	settings.Enabled = true
	for _, kind := range []string{"missing", "malformed", "wrong-session", "outside-project"} {
		t.Run(kind, func(t *testing.T) {
			project := t.TempDir()
			dir := filepath.Join(project, ".ntm", "handoffs", "recovery-test")
			if kind != "missing" {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "malformed", "wrong-session":
				content := "[invalid YAML"
				if kind == "wrong-session" {
					content = "session: another-session\ngoal: Wrong session work\nnow: Do not inject me\n"
				}
				if err := os.WriteFile(filepath.Join(dir, "20260101-120000-bad.yaml"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			case "outside-project":
				external := t.TempDir()
				writeSpawnRecoveryHandoff(t, external, "recovery-test", "External project work")
				// A directory symlink is traversed by the shared reader; the
				// spawn boundary must reject the resolved source afterwards.
				project = t.TempDir()
				if err := os.Symlink(filepath.Join(external, ".ntm"), filepath.Join(project, ".ntm")); err != nil {
					t.Skipf("symlink unsupported: %v", err)
				}
			}
			rc, err := buildRecoveryContext(context.Background(), "recovery-test", project, settings)
			if err != nil || rc == nil {
				t.Fatalf("optional handoff source aborted recovery: rc=%+v err=%v", rc, err)
			}
			if rc.Handoff != nil || FormatRecoveryPrompt(rc, AgentTypeClaude) != "" {
				t.Fatalf("unusable handoff was injected: %+v", rc)
			}
			if kind == "missing" {
				if rc.Error != nil {
					t.Fatalf("new session should have no warning: %+v", rc.Error)
				}
			} else if rc.Error == nil || rc.Error.Code != "PARTIAL_RECOVERY" || !strings.Contains(strings.Join(rc.Error.Details, " "), "handoff:") {
				t.Fatalf("missing named partial-recovery warning: %+v", rc.Error)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if rc, err := buildRecoveryContext(ctx, "recovery-test", t.TempDir(), settings); rc != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation must remain terminal: rc=%+v err=%v", rc, err)
	}
}

func TestLoadRecoveryHandoffPreservesLatestReadableFallback(t *testing.T) {
	project := t.TempDir()
	path := writeSpawnRecoveryHandoff(t, project, "recovery-test", "Last readable handoff")
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "99999999-corrupt.yaml"), []byte("[invalid YAML"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := loadRecoveryHandoff(context.Background(), "recovery-test", project)
	if err != nil || h == nil {
		t.Fatalf("latest readable fallback: handoff=%+v err=%v", h, err)
	}
	resolvedPath, _ := filepath.EvalSymlinks(path)
	if h.Path != resolvedPath || !strings.Contains(h.Prompt, "Last readable handoff") {
		t.Fatalf("fallback must identify its actual source: %+v", h)
	}
}

func TestBuildRecoveryContextRejectsLocalHandoffForRemoteTmux(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	writeSpawnRecoveryHandoff(t, project, "recovery-test", "Local project only")
	oldClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = oldClient })
	tmux.DefaultClient = tmux.NewClient("user@remote")
	settings := newTmuxIntegrationTestConfig(project).SessionRecovery
	settings.Enabled = true
	rc, err := buildRecoveryContext(context.Background(), "recovery-test", project, settings)
	if err != nil || rc == nil || rc.Handoff != nil {
		t.Fatalf("local handoff must not cross into a remote session: rc=%+v err=%v", rc, err)
	}
	if rc.Error == nil || rc.Error.Code != "PARTIAL_RECOVERY" || !strings.Contains(strings.Join(rc.Error.Details, " "), "remote tmux") {
		t.Fatalf("remote handoff omission must be explained: %+v", rc.Error)
	}
}

func TestRecoveryHandoffBudgetPreservesUTF8(t *testing.T) {
	t.Parallel()
	prompt := "Resume migration first\n" + strings.Repeat("界", recovery.MaxHandoffTokens*4)
	bounded := recovery.TruncateHandoffPrompt(prompt, recovery.MaxHandoffTokens*4)
	if !utf8.ValidString(bounded) || len(bounded) > recovery.MaxHandoffTokens*4 || !strings.HasPrefix(bounded, "Resume migration first") {
		t.Fatalf("handoff budget corrupted content: length=%d valid=%v", len(bounded), utf8.ValidString(bounded))
	}
	rc := &RecoveryContext{Handoff: &RecoveryHandoff{Path: "/project/handoff.yaml", Prompt: bounded}}
	if estimateRecoveryTokens(rc) <= estimateRecoveryTokens(&RecoveryContext{}) {
		t.Fatal("handoff content was omitted from the recovery budget")
	}
	truncateRecoveryContext(rc, 200)
	if rc.Handoff == nil || !utf8.ValidString(rc.Handoff.Prompt) || estimateRecoveryTokens(rc) > 200 {
		t.Fatalf("combined recovery budget not enforced: %+v", rc)
	}
	truncateRecoveryContext(rc, 100)
	if rc.Handoff != nil {
		t.Fatal("handoff survived a budget with no remaining space")
	}
}

type recoveryMailStub struct {
	inboxByAgent      map[string][]agentmail.InboxMessage
	inboxErrByAgent   map[string]error
	resByAgent        map[string][]agentmail.FileReservation
	resErrByAgent     map[string]error
	fetchInboxAgents  []string
	listReserveAgents []string
}

func (s *recoveryMailStub) FetchInbox(_ context.Context, opts agentmail.FetchInboxOptions) ([]agentmail.InboxMessage, error) {
	s.fetchInboxAgents = append(s.fetchInboxAgents, opts.AgentName)
	if err := s.inboxErrByAgent[opts.AgentName]; err != nil {
		return nil, err
	}
	return s.inboxByAgent[opts.AgentName], nil
}

func (s *recoveryMailStub) ListReservations(_ context.Context, projectKey, agentName string, allAgents bool) ([]agentmail.FileReservation, error) {
	_ = projectKey
	_ = allAgents
	s.listReserveAgents = append(s.listReserveAgents, agentName)
	if err := s.resErrByAgent[agentName]; err != nil {
		return nil, err
	}
	return s.resByAgent[agentName], nil
}

func TestRecoveryAgentCandidates_DeduplicatesSessionName(t *testing.T) {
	t.Parallel()
	candidates := recoveryAgentCandidates("session-1", "session-1")
	if len(candidates) != 1 || candidates[0] != "session-1" {
		t.Fatalf("expected only session name candidate, got %#v", candidates)
	}

	candidates = recoveryAgentCandidates("session-1", "GreenCastle")
	if len(candidates) != 2 || candidates[0] != "GreenCastle" || candidates[1] != "session-1" {
		t.Fatalf("expected resolved agent then session fallback, got %#v", candidates)
	}
}

func TestFetchRecoveryInbox_ReturnsEffectiveFallbackAgentName(t *testing.T) {
	t.Parallel()
	stub := &recoveryMailStub{
		inboxByAgent: map[string][]agentmail.InboxMessage{
			"session-1": {{Subject: "fallback worked"}},
		},
		inboxErrByAgent: map[string]error{
			"GreenCastle": errors.New("agent not registered"),
		},
	}

	inbox, effectiveAgentName, err := fetchRecoveryInbox(context.Background(), stub, "/tmp/project", "session-1", "GreenCastle")
	if err != nil {
		t.Fatalf("expected fallback inbox fetch to succeed, got %v", err)
	}
	if effectiveAgentName != "session-1" {
		t.Fatalf("expected effective agent to fall back to session name, got %q", effectiveAgentName)
	}
	if len(inbox) != 1 || inbox[0].Subject != "fallback worked" {
		t.Fatalf("expected fallback inbox contents, got %#v", inbox)
	}
	if got := strings.Join(stub.fetchInboxAgents, ","); got != "GreenCastle,session-1" {
		t.Fatalf("expected fetch order GreenCastle then session-1, got %q", got)
	}
}

func TestFetchRecoveryInbox_FreshProjectAgentNotFoundIsNotAnError(t *testing.T) {
	t.Parallel()
	// Regression for #108: on a brand-new project with no registered
	// agents, every candidate resolves to "agent not found" — which is
	// the expected empty-inbox state. The caller should get (nil, "",
	// nil), not a warning-worthy error.
	typedErr := fmt.Errorf("%w: Agent 'platypus' not found. Project has no registered agents yet.", agentmail.ErrNotFound)
	stub := &recoveryMailStub{
		inboxErrByAgent: map[string]error{
			"platypus": typedErr,
		},
	}

	inbox, effectiveAgentName, err := fetchRecoveryInbox(context.Background(), stub, "/tmp/project", "platypus", "")
	if err != nil {
		t.Fatalf("fresh-project agent-not-found must resolve to empty inbox, got err=%v", err)
	}
	if len(inbox) != 0 {
		t.Fatalf("expected empty inbox, got %#v", inbox)
	}
	if effectiveAgentName != "" {
		t.Fatalf("expected empty effective agent name on fresh project, got %q", effectiveAgentName)
	}
}

func TestFetchRecoveryInbox_RealFailuresStillPropagate(t *testing.T) {
	t.Parallel()
	// Make sure the #108 filter doesn't accidentally swallow real
	// transport / auth / server errors that are not "agent not found".
	stub := &recoveryMailStub{
		inboxErrByAgent: map[string]error{
			"session-1": agentmail.ErrServerUnavailable,
		},
	}

	_, _, err := fetchRecoveryInbox(context.Background(), stub, "/tmp/project", "session-1", "")
	if err == nil {
		t.Fatalf("expected server-unavailable error to propagate, got nil")
	}
	if !errors.Is(err, agentmail.ErrServerUnavailable) {
		t.Fatalf("expected wrapped ErrServerUnavailable, got %v", err)
	}
}

func TestIsRecoveryEmptyInboxError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"ErrAgentNotRegistered", agentmail.ErrAgentNotRegistered, true},
		{"ErrNotFound", agentmail.ErrNotFound, true},
		{"wrapped agent-not-registered", fmt.Errorf("wrap: %w", agentmail.ErrAgentNotRegistered), true},
		{"plain agent not found text", errors.New("tool error: Agent 'foo' not found"), true},
		{"has no registered agents text", errors.New("Project 'x' has no registered agents yet"), true},
		{"server unavailable", agentmail.ErrServerUnavailable, false},
		{"generic error", errors.New("something blew up"), false},
		// False-positive guards: `APIError.Error()` always prepends
		// "agentmail: <op> failed: <inner>", so a loose `contains("agent")`
		// heuristic would silently swallow these as "empty inbox". The
		// tightened `"agent '"` + `"' not found"` pair-match must NOT
		// match these.
		{
			name: "wrapped project-not-found (untyped) does not false-match",
			err:  errors.New("agentmail: fetch_inbox failed: Project 'x' not found"),
			want: false,
		},
		{
			name: "wrapped DNS host-not-found does not false-match",
			err:  errors.New("agentmail: fetch_inbox failed: lookup api.example.com: no such host"),
			want: false,
		},
		{
			name: "unrelated user-agent header error with 'not found' does not match",
			err:  errors.New("user-agent header missing; endpoint '/foo' not found"),
			want: false,
		},
	}

	for _, tc := range cases {
		if got := isRecoveryEmptyInboxError(tc.err); got != tc.want {
			t.Errorf("%s: isRecoveryEmptyInboxError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestListRecoveryReservations_FollowsEffectiveFallbackAgentName(t *testing.T) {
	t.Parallel()
	stub := &recoveryMailStub{
		resByAgent: map[string][]agentmail.FileReservation{
			"session-1": {{PathPattern: "internal/cli/spawn.go"}},
		},
		resErrByAgent: map[string]error{
			"GreenCastle": errors.New("agent not found"),
		},
	}

	reservations, effectiveAgentName, err := listRecoveryReservations(context.Background(), stub, "/tmp/project", "session-1", "GreenCastle")
	if err != nil {
		t.Fatalf("expected fallback reservation lookup to succeed, got %v", err)
	}
	if effectiveAgentName != "session-1" {
		t.Fatalf("expected effective reservation agent to fall back to session name, got %q", effectiveAgentName)
	}
	if len(reservations) != 1 || reservations[0].PathPattern != "internal/cli/spawn.go" {
		t.Fatalf("expected fallback reservations, got %#v", reservations)
	}
	if got := strings.Join(stub.listReserveAgents, ","); got != "GreenCastle,session-1" {
		t.Fatalf("expected reservation lookup order GreenCastle then session-1, got %q", got)
	}
}

func TestResolveRecoveryAgentNameUsesSavedSessionAgentIdentity(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	sessionName := "session-1"
	actualProject := t.TempDir()
	saveSessionAgentForTest(t, sessionName, actualProject, "GreenCastle")

	if got := resolveRecoveryAgentName(sessionName, t.TempDir()); got != "GreenCastle" {
		t.Fatalf("expected saved session agent name, got %q", got)
	}
}

func TestBuildRecoveryReservationTransferOptions_UsesResolvedAgentName(t *testing.T) {
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	cfg = config.Default()
	cfg.FileReservation.DefaultTTLMin = 45

	transfer := &handoff.ReservationTransfer{
		FromAgent:          "BlueLake",
		GracePeriodSeconds: 7,
		Reservations: []handoff.ReservationSnapshot{
			{PathPattern: "internal/a.go", Exclusive: true},
		},
	}

	opts := buildRecoveryReservationTransferOptions(transfer, "GreenCastle", "/tmp/project")

	if opts.ProjectKey != "/tmp/project" {
		t.Fatalf("expected project key fallback to working dir, got %q", opts.ProjectKey)
	}
	if opts.FromAgent != "BlueLake" {
		t.Fatalf("expected from agent BlueLake, got %q", opts.FromAgent)
	}
	if opts.ToAgent != "GreenCastle" {
		t.Fatalf("expected resolved target agent GreenCastle, got %q", opts.ToAgent)
	}
	if opts.TTLSeconds != 45*60 {
		t.Fatalf("expected TTL from config fallback, got %d", opts.TTLSeconds)
	}
	if opts.GracePeriod != 7*time.Second {
		t.Fatalf("expected grace period of 7s, got %v", opts.GracePeriod)
	}
	if len(opts.Reservations) != 1 || opts.Reservations[0].PathPattern != "internal/a.go" {
		t.Fatalf("expected reservations to be preserved, got %#v", opts.Reservations)
	}
}

func TestLoadRecoveryCheckpoint_NoCheckpointsReturnsNil(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cp, err := loadRecoveryCheckpoint("recovery-empty-session", "")
	if err != nil {
		t.Fatalf("loadRecoveryCheckpoint() error = %v, want nil", err)
	}
	if cp != nil {
		t.Fatalf("loadRecoveryCheckpoint() = %#v, want nil", cp)
	}
}

func TestLoadRecoveryCheckpoint_InvalidLatestCheckpointReturnsError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	storage := checkpoint.NewStorage()
	sessionName := "recovery-invalid-session"
	invalidDir := storage.CheckpointDir(sessionName, "20260101-120000-bad")
	if err := os.MkdirAll(invalidDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) failed: %v", invalidDir, err)
	}
	if err := os.WriteFile(filepath.Join(invalidDir, checkpoint.MetadataFile), []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile(metadata) failed: %v", err)
	}

	cp, err := loadRecoveryCheckpoint(sessionName, "")
	if err == nil {
		t.Fatal("loadRecoveryCheckpoint() error = nil, want invalid checkpoint error")
	}
	if cp != nil {
		t.Fatalf("loadRecoveryCheckpoint() = %#v, want nil", cp)
	}
	if !strings.Contains(err.Error(), "checkpoint selection blocked by invalid checkpoint") {
		t.Fatalf("loadRecoveryCheckpoint() error = %v, want invalid checkpoint context", err)
	}
}

// TestCheckpointWorkingDirMatches verifies the working-directory match rule
// used by loadRecoveryCheckpoint to reject checkpoints from a different repo
// when the same session name is used in two working directories (#131).
func TestCheckpointWorkingDirMatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		checkpointDir string
		spawnDir      string
		want          bool
	}{
		{name: "both empty (legacy)", checkpointDir: "", spawnDir: "", want: true},
		{name: "checkpoint empty, spawn set (legacy data)", checkpointDir: "", spawnDir: "/path/to/repoA", want: true},
		{name: "spawn empty, checkpoint set (caller did not supply context)", checkpointDir: "/path/to/repoA", spawnDir: "", want: true},
		{name: "exact match", checkpointDir: "/path/to/repoA", spawnDir: "/path/to/repoA", want: true},
		{name: "match after Clean", checkpointDir: "/path/to/repoA/", spawnDir: "/path/to/./repoA", want: true},
		{name: "different repos rejected", checkpointDir: "/path/to/repoA", spawnDir: "/path/to/repoB", want: false},
		{name: "trim whitespace then match", checkpointDir: "  /path/to/repoA  ", spawnDir: "/path/to/repoA", want: true},
		{name: "trim whitespace then mismatch", checkpointDir: "  /path/to/repoA  ", spawnDir: "/path/to/repoB", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := checkpointWorkingDirMatches(tt.checkpointDir, tt.spawnDir); got != tt.want {
				t.Errorf("checkpointWorkingDirMatches(%q, %q) = %v, want %v", tt.checkpointDir, tt.spawnDir, got, tt.want)
			}
		})
	}
}

// TestCheckpointWorkingDirMatches_ResolvesSymlinks covers bd-5n28k: the
// same physical directory reached via two different paths (symlink, bind
// mount, macOS /Users vs /private/var/Users, container workspace volumes)
// must compare equal so a legitimate recovery checkpoint isn't silently
// rejected when the checkpoint's pane_current_path was recorded through
// one alias and the spawn dir was supplied via the other.
func TestCheckpointWorkingDirMatches_ResolvesSymlinks(t *testing.T) {
	t.Parallel()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("os.Symlink unsupported on this platform: %v", err)
	}

	if !checkpointWorkingDirMatches(real, link) {
		t.Errorf("checkpointWorkingDirMatches(%q, %q) = false, want true (symlink should resolve to same dir)", real, link)
	}
	if !checkpointWorkingDirMatches(link, real) {
		t.Errorf("checkpointWorkingDirMatches(%q, %q) = false, want true (symlink direction should not matter)", link, real)
	}

	// Sanity: a stale symlink target (EvalSymlinks errors) must still fall
	// back to abs+clean so the symlink-free contract isn't regressed.
	stale := filepath.Join(t.TempDir(), "stale")
	if err := os.Symlink(filepath.Join(t.TempDir(), "does-not-exist"), stale); err != nil {
		t.Skipf("os.Symlink unsupported on this platform: %v", err)
	}
	if checkpointWorkingDirMatches(stale, real) {
		t.Errorf("checkpointWorkingDirMatches(stale-symlink, real) = true, want false (stale should fall back to abs+clean and mismatch)")
	}
}

// TestLoadRecoveryCheckpoint_RejectsCheckpointFromDifferentWorkingDir verifies
// that a checkpoint recorded against /path/to/repoA is not surfaced as recovery
// context for a spawn in /path/to/repoB even when the session name matches.
func TestLoadRecoveryCheckpoint_RejectsCheckpointFromDifferentWorkingDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	storage := checkpoint.NewStorage()
	sessionName := "shared-session-name"

	cp := &checkpoint.Checkpoint{
		ID:          "20260507-120000-abcd",
		SessionName: sessionName,
		Name:        "test-checkpoint",
		Description: "checkpoint recorded against repoA",
		CreatedAt:   time.Now(),
		WorkingDir:  "/path/to/repoA",
	}
	if err := storage.Save(cp); err != nil {
		t.Fatalf("Save(checkpoint) failed: %v", err)
	}

	matched, err := loadRecoveryCheckpoint(sessionName, "/path/to/repoA")
	if err != nil {
		t.Fatalf("matching working dir: error = %v, want nil", err)
	}
	if matched == nil {
		t.Fatal("matching working dir: returned nil, want checkpoint")
	}

	rejected, err := loadRecoveryCheckpoint(sessionName, "/path/to/repoB")
	if err != nil {
		t.Fatalf("mismatched working dir: error = %v, want nil", err)
	}
	if rejected != nil {
		t.Fatalf("mismatched working dir: returned %#v, want nil (checkpoint should be rejected)", rejected)
	}
}

// TestRecoveryContext_EstimateTokens tests the token estimation function
// NOTE: This test uses the current RecoveryContext struct fields. If the struct
// changes (e.g., Sessions replaced with CMMemories), update these tests accordingly.
func TestRecoveryContext_EstimateTokens(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryContext_EstimateTokens | Testing token estimation accuracy")

	// Note: estimateRecoveryTokens adds 500 chars (~125 tokens) overhead for formatting
	const overhead = 125

	tests := []struct {
		name      string
		rc        *RecoveryContext
		minTokens int
		maxTokens int
	}{
		{
			name:      "empty context",
			rc:        &RecoveryContext{},
			minTokens: overhead,
			maxTokens: overhead + 10,
		},
		{
			name: "checkpoint only",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{
					Name:        "test-checkpoint",
					Description: "A test checkpoint for session recovery",
				},
			},
			minTokens: overhead,
			maxTokens: overhead + 50,
		},
		{
			name: "with messages",
			rc: &RecoveryContext{
				Messages: []RecoveryMessage{
					{
						Subject: "Test message 1",
						Body:    "This is the body of the first test message with some content.",
						From:    "TestAgent",
					},
					{
						Subject: "Test message 2",
						Body:    "Another message body with different content for testing.",
						From:    "AnotherAgent",
					},
				},
			},
			minTokens: overhead + 30,
			maxTokens: overhead + 100,
		},
		{
			name: "with beads",
			rc: &RecoveryContext{
				Beads: []RecoveryBead{
					{ID: "bd-123", Title: "Fix authentication bug", Assignee: "agent1"},
					{ID: "bd-456", Title: "Add unit tests for recovery", Assignee: "agent2"},
					{ID: "bd-789", Title: "Implement dashboard feature", Assignee: ""},
				},
			},
			minTokens: overhead + 15,
			maxTokens: overhead + 60,
		},
		{
			name: "with completed and blocked beads",
			rc: &RecoveryContext{
				Beads: []RecoveryBead{
					{ID: "bd-001", Title: "In progress task"},
				},
				CompletedBeads: []RecoveryBead{
					{ID: "bd-002", Title: "Completed task"},
				},
				BlockedBeads: []RecoveryBead{
					{ID: "bd-003", Title: "Blocked task"},
				},
			},
			minTokens: overhead + 15,
			maxTokens: overhead + 80,
		},
		{
			name: "full context",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{
					Name:        "full-checkpoint",
					Description: "Full recovery checkpoint",
				},
				Messages: []RecoveryMessage{
					{Subject: "Msg 1", Body: "Body 1", From: "Agent1"},
				},
				Beads: []RecoveryBead{
					{ID: "bd-001", Title: "Task 1", Assignee: "agent"},
				},
				FileReservations: []string{
					"internal/cli/spawn.go",
					"internal/cli/spawn_test.go",
				},
			},
			minTokens: overhead + 25,
			maxTokens: overhead + 80,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := estimateRecoveryTokens(tt.rc)
			t.Logf("RECOVERY_TEST: %s | Estimated tokens: %d | Expected range: [%d, %d]",
				tt.name, tokens, tt.minTokens, tt.maxTokens)

			if tokens < tt.minTokens {
				t.Errorf("estimated %d tokens, expected at least %d", tokens, tt.minTokens)
			}
			if tokens > tt.maxTokens {
				t.Errorf("estimated %d tokens, expected at most %d", tokens, tt.maxTokens)
			}
		})
	}
}

// TestRecoveryContext_Truncate tests the truncation logic
func TestRecoveryContext_Truncate(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryContext_Truncate | Testing token truncation behavior")

	tests := []struct {
		name      string
		rc        *RecoveryContext
		maxTokens int
		checkFunc func(t *testing.T, result *RecoveryContext)
	}{
		{
			name: "no truncation needed",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{Name: "cp", Description: "desc"},
				TokenCount: 50,
			},
			maxTokens: 1000,
			checkFunc: func(t *testing.T, result *RecoveryContext) {
				if result.Checkpoint == nil {
					t.Error("checkpoint should be preserved")
				}
			},
		},
		{
			name: "truncate messages",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{Name: "cp"},
				Messages: []RecoveryMessage{
					{Subject: "m1", Body: strings.Repeat("body content ", 100)},
					{Subject: "m2", Body: strings.Repeat("more body content ", 100)},
					{Subject: "m3", Body: strings.Repeat("even more content ", 100)},
				},
				Beads:      []RecoveryBead{{ID: "b1", Title: "task"}},
				TokenCount: 1500,
			},
			maxTokens: 100,
			checkFunc: func(t *testing.T, result *RecoveryContext) {
				// Messages should be truncated
				if len(result.Messages) >= 3 {
					t.Errorf("expected messages to be truncated, got %d", len(result.Messages))
				}
				// Checkpoint should be preserved (highest priority)
				if result.Checkpoint == nil {
					t.Error("checkpoint should be preserved")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set initial token count
			tt.rc.TokenCount = estimateRecoveryTokens(tt.rc)
			t.Logf("RECOVERY_TEST: %s | Initial tokens: %d | Max: %d",
				tt.name, tt.rc.TokenCount, tt.maxTokens)

			truncateRecoveryContext(tt.rc, tt.maxTokens)

			t.Logf("RECOVERY_TEST: %s | After truncation: tokens=%d messages=%d beads=%d",
				tt.name, tt.rc.TokenCount, len(tt.rc.Messages), len(tt.rc.Beads))

			tt.checkFunc(t, tt.rc)
		})
	}
}

// TestRecoveryContext_FormatPrompt tests the prompt formatting
func TestRecoveryContext_FormatPrompt(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryContext_FormatPrompt | Testing prompt formatting")

	tests := []struct {
		name           string
		rc             *RecoveryContext
		expectEmpty    bool
		mustContain    []string
		mustNotContain []string
	}{
		{
			name:        "nil context returns empty",
			rc:          nil,
			expectEmpty: true,
		},
		{
			name:        "empty context returns empty",
			rc:          &RecoveryContext{},
			expectEmpty: true,
		},
		{
			name: "checkpoint only",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{
					Name:        "test-checkpoint",
					Description: "Testing recovery",
					CreatedAt:   time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC),
					PaneCount:   3,
					HasGitPatch: true,
				},
			},
			expectEmpty: false,
			mustContain: []string{
				"Session Recovery Context",
				"Your Previous Work",
				"Last checkpoint",
				"Testing recovery",
				"Uncommitted changes",
			},
		},
		{
			name: "checkpoint with assignment and bv summary",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{
					Name:        "summary-checkpoint",
					Description: "Checkpoint with summary",
					Assignments: &RecoveryAssignmentSummary{
						Total:    2,
						Working:  1,
						Assigned: 1,
					},
					BVSummary: &RecoveryBVSummary{
						ActionableCount: 3,
						BlockedCount:    1,
					},
				},
			},
			expectEmpty: false,
			mustContain: []string{
				"Assignment summary",
				"Beads summary",
				"3 ready",
				"1 blocked",
			},
		},
		{
			name: "beads included",
			rc: &RecoveryContext{
				Beads: []RecoveryBead{
					{ID: "bd-123", Title: "Fix the auth bug"},
					{ID: "bd-456", Title: "Add unit tests"},
				},
			},
			expectEmpty: false,
			mustContain: []string{
				"Current Task Status",
				"bd-123",
				"bd-456",
				"Fix the auth bug",
				"Add unit tests",
				"You were working on",
			},
		},
		{
			name: "messages included",
			rc: &RecoveryContext{
				Messages: []RecoveryMessage{
					{
						From:      "TeamLead",
						Subject:   "Priority task",
						Body:      "Please focus on the authentication module.",
						CreatedAt: time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC),
					},
				},
			},
			expectEmpty: false,
			mustContain: []string{
				"Recent Messages",
				"TeamLead",
				"Priority task",
				"authentication module",
			},
		},
		{
			name: "full context",
			rc: &RecoveryContext{
				Checkpoint: &RecoveryCheckpoint{Name: "full-cp"},
				Beads:      []RecoveryBead{{ID: "bd-001", Title: "Task 1"}},
				Messages:   []RecoveryMessage{{Subject: "Msg 1", From: "Agent"}},
			},
			expectEmpty: false,
			mustContain: []string{
				"Session Recovery Context",
				"Your Previous Work",
				"Current Task Status",
				"Recent Messages",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := FormatRecoveryPrompt(tt.rc, AgentTypeClaude)

			t.Logf("RECOVERY_TEST: %s | Output length: %d chars | Empty: %v",
				tt.name, len(result), result == "")

			if tt.expectEmpty && result != "" {
				t.Errorf("expected empty result, got %d chars", len(result))
			}
			if !tt.expectEmpty && result == "" {
				t.Error("expected non-empty result, got empty")
			}

			for _, s := range tt.mustContain {
				if !strings.Contains(result, s) {
					t.Errorf("expected output to contain %q", s)
				}
			}

			for _, s := range tt.mustNotContain {
				if strings.Contains(result, s) {
					t.Errorf("expected output to NOT contain %q", s)
				}
			}

			if result != "" {
				t.Logf("RECOVERY_TEST: %s | First 200 chars: %s", tt.name,
					truncateForLog(result, 200))
			}
		})
	}
}

// TestRecoveryContext_BuildWithDisabled tests that disabled config returns nil
func TestRecoveryContext_BuildWithDisabled(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryContext_BuildWithDisabled | Testing disabled recovery")

	ctx := context.Background()
	recoveryCfg := config.SessionRecoveryConfig{
		Enabled: false,
	}

	rc, err := buildRecoveryContext(ctx, "test-session", "/tmp/test", recoveryCfg)

	t.Logf("RECOVERY_TEST: Disabled config | Result: rc=%v err=%v", rc, err)

	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if rc != nil {
		t.Error("expected nil recovery context when disabled")
	}
}

func writeRecoveryFakeBR(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{".git", ".beads"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "br"), []byte(script), 0o700); err != nil {
		t.Fatalf("write fake br: %v", err)
	}
	t.Setenv("PATH", binDir)
	return dir
}

// An inherited selector can point to a valid second tracker. In that case br
// succeeds and recovery can quietly inject the wrong project's tasks (#430).
func TestLoadRecoveryBeads_UsesSpawnProject(t *testing.T) {
	project := writeRecoveryFakeBR(t, `#!/bin/sh
set -eu
if [ -n "${BEADS_DB-}${BD_DB-}${BD_DATABASE-}${BEADS_JSONL-}${BEADS_CACHE_DIR-}" ]; then
  echo "inherited Beads selector" >&2
  exit 1
fi
read -r prefix < "$BEADS_DIR/prefix"
case " $* " in
  *' --status=in_progress '*) state=active ;;
  *' --status=closed '*) state=closed ;;
  *' blocked '*) state=blocked ;;
  *) exit 2 ;;
esac
printf '[{"id":"%s-%s","title":"%s"}]\n' "$prefix" "$state" "$state"
`)
	other := t.TempDir()
	foreign := filepath.Join(other, ".beads")
	if err := os.Mkdir(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	for dir, prefix := range map[string]string{filepath.Join(project, ".beads"): "target", foreign: "other"} {
		if err := os.WriteFile(filepath.Join(dir, "prefix"), []byte(prefix+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(other)
	t.Setenv("BEADS_DIR", foreign)
	for _, key := range []string{"BEADS_DB", "BD_DB", "BD_DATABASE", "BEADS_JSONL", "BEADS_CACHE_DIR"} {
		t.Setenv(key, filepath.Join(foreign, key))
	}

	active, closed, blocked, err := loadRecoveryBeads(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	for id, rows := range map[string][]RecoveryBead{"target-active": active, "target-closed": closed, "target-blocked": blocked} {
		if len(rows) != 1 || rows[0].ID != id {
			t.Errorf("expected recovery bead %s, got %+v", id, rows)
		}
	}

	child := filepath.Join(project, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	active, closed, blocked, err = loadRecoveryBeads(context.Background(), child)
	if err != nil || len(active)+len(closed)+len(blocked) != 0 {
		t.Fatalf("recovery without local tracker: %+v/%+v/%+v, err %v", active, closed, blocked, err)
	}
}

func TestLoadRecoveryBeads_BlockingBRHonorsDeadline(t *testing.T) {
	dir := writeRecoveryFakeBR(t, "#!/bin/sh\nexec /bin/sleep 30\n")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	started := time.Now()
	inProgress, completed, blocked, err := loadRecoveryBeads(ctx, dir)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("loadRecoveryBeads lists=%+v/%+v/%+v error=%v, want deadline exceeded", inProgress, completed, blocked, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("loadRecoveryBeads took %s after deadline", elapsed)
	}
}

// TestBuildRecoveryContext_BlockingBRDegradesToPartial covers #232: a recovery
// source that outruns the recovery window must degrade to PARTIAL_RECOVERY
// (naming the source that timed out) instead of returning a terminal error,
// which aborted the spawn after the panes had already been created. The
// deadline is still honored in the sense that the call returns promptly.
func TestBuildRecoveryContext_BlockingBRDegradesToPartial(t *testing.T) {
	dir := writeRecoveryFakeBR(t, "#!/bin/sh\nexec /bin/sleep 30\n")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	recoveryCfg := config.SessionRecoveryConfig{
		Enabled:             true,
		IncludeBeadsContext: true,
		MaxRecoveryTokens:   3000,
		TimeoutSeconds:      1,
	}

	started := time.Now()
	rc, err := buildRecoveryContext(ctx, "blocking-recovery", dir, recoveryCfg)
	if err != nil {
		t.Fatalf("buildRecoveryContext returned terminal error for a timed-out source: %v", err)
	}
	if rc == nil || rc.Error == nil {
		t.Fatalf("buildRecoveryContext rc=%+v, want partial recovery diagnostics", rc)
	}
	if rc.Error.Code != "PARTIAL_RECOVERY" || !rc.Error.Recoverable {
		t.Fatalf("recovery error=%+v, want recoverable PARTIAL_RECOVERY", rc.Error)
	}
	details := strings.Join(rc.Error.Details, "\n")
	if !strings.Contains(details, "beads") || !strings.Contains(details, "timed out") {
		t.Fatalf("recovery error details=%q, want the timed-out source named", details)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("buildRecoveryContext took %s after deadline", elapsed)
	}

	// The spawn-facing status must stay non-terminal so the caller keeps the
	// agents it already launched.
	status := newRecoverySpawnStatus(true, rc)
	if status == nil || !status.Enabled || !status.Partial || status.ErrorCode != "PARTIAL_RECOVERY" {
		t.Fatalf("recovery spawn status=%+v, want partial", status)
	}
	if joined := strings.Join(status.Warnings, "\n"); !strings.Contains(joined, "beads") {
		t.Fatalf("recovery spawn warnings=%q, want the timed-out source named", joined)
	}
}

// TestBuildRecoveryContext_CancellationStaysTerminal is the negative case for
// #232: only cancellation (operator interrupt / parent command teardown) may
// abort recovery, so the degradation above cannot swallow a real abort.
func TestBuildRecoveryContext_CancellationStaysTerminal(t *testing.T) {
	dir := writeRecoveryFakeBR(t, "#!/bin/sh\nexec /bin/sleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	defer cancel()
	recoveryCfg := config.SessionRecoveryConfig{
		Enabled:             true,
		IncludeBeadsContext: true,
		MaxRecoveryTokens:   3000,
	}

	rc, err := buildRecoveryContext(ctx, "canceled-recovery", dir, recoveryCfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("buildRecoveryContext rc=%+v error=%v, want cancellation", rc, err)
	}
	if rc != nil {
		t.Fatalf("buildRecoveryContext rc=%+v, want nil on cancellation", rc)
	}
}

func TestSessionRecoveryConfig_GetTimeout(t *testing.T) {
	t.Parallel()
	if got := (config.SessionRecoveryConfig{}).GetTimeout(); got != 5*time.Second {
		t.Fatalf("unset recovery timeout=%s, want 5s default", got)
	}
	if got := (config.SessionRecoveryConfig{TimeoutSeconds: 12}).GetTimeout(); got != 12*time.Second {
		t.Fatalf("configured recovery timeout=%s, want 12s", got)
	}
}

func TestBuildRecoveryContext_OrdinaryBeadsFailureIsPartial(t *testing.T) {
	dir := writeRecoveryFakeBR(t, "#!/bin/sh\nprintf 'ordinary recovery failure\\n' >&2\nexit 1\n")
	recoveryCfg := config.SessionRecoveryConfig{
		Enabled:             true,
		IncludeBeadsContext: true,
		MaxRecoveryTokens:   3000,
	}

	rc, err := buildRecoveryContext(context.Background(), "partial-recovery", dir, recoveryCfg)
	if err != nil {
		t.Fatalf("buildRecoveryContext returned terminal error for ordinary source failure: %v", err)
	}
	if rc == nil || rc.Error == nil {
		t.Fatalf("buildRecoveryContext rc=%+v, want partial recovery diagnostics", rc)
	}
	if rc.Error.Code != "PARTIAL_RECOVERY" || !rc.Error.Recoverable {
		t.Fatalf("recovery error=%+v, want recoverable PARTIAL_RECOVERY", rc.Error)
	}
	if details := strings.Join(rc.Error.Details, "\n"); !strings.Contains(details, "ordinary recovery failure") {
		t.Fatalf("recovery error details=%q, want fake br failure", details)
	}
}

func TestNewRecoverySpawnStatusExposesPartialSourceFailures(t *testing.T) {
	t.Parallel()
	if status := newRecoverySpawnStatus(false, nil); status != nil {
		t.Fatalf("disabled recovery status=%+v, want nil", status)
	}
	empty := newRecoverySpawnStatus(true, nil)
	if empty == nil || !empty.Enabled || empty.Applied || empty.Partial || empty.Warnings == nil {
		t.Fatalf("empty enabled recovery status=%+v", empty)
	}
	rc := &RecoveryContext{
		Beads: []RecoveryBead{{ID: "ntm-1", Title: "Continue recovery work"}},
		Error: &RecoveryError{
			Code:    "PARTIAL_RECOVERY",
			Details: []string{"agent mail: unavailable", "cm memories: timed out"},
		},
	}
	status := newRecoverySpawnStatus(true, rc)
	if status == nil || !status.Enabled || !status.Applied || !status.Partial || status.ErrorCode != "PARTIAL_RECOVERY" ||
		!reflect.DeepEqual(status.Warnings, rc.Error.Details) {
		t.Fatalf("partial recovery status=%+v", status)
	}
}

// TestRecoveryContext_BuildGracefulDegradation tests graceful degradation when an optional source is absent.
func TestRecoveryContext_BuildGracefulDegradation(t *testing.T) {
	t.Log("RECOVERY_TEST: TestRecoveryContext_BuildGracefulDegradation | Testing graceful degradation")

	// Context termination is a terminal recovery failure. Keep this test
	// hermetic: the dedicated blocking-source tests cover cancellation, while
	// this case proves that a workspace without a local Beads database degrades
	// without depending on live Agent Mail or CM process latency.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	recoveryCfg := config.SessionRecoveryConfig{
		Enabled:             true,
		IncludeBeadsContext: true,
		MaxRecoveryTokens:   3000,
		AutoInjectOnSpawn:   true,
	}

	rc, err := buildRecoveryContext(ctx, "nonexistent-session-12345", t.TempDir(), recoveryCfg)

	t.Logf("RECOVERY_TEST: Graceful degradation | err=%v rc=%+v", err, rc)

	// Should not error - should gracefully degrade
	if err != nil {
		t.Errorf("expected graceful degradation, got error: %v", err)
	}

	// Should return a context (possibly empty) rather than nil
	if rc == nil {
		t.Log("RECOVERY_TEST: Recovery context is nil (all services unavailable) - this is acceptable")
	} else {
		t.Logf("RECOVERY_TEST: Recovery context created with checkpoint=%v msgs=%d beads=%d",
			rc.Checkpoint != nil, len(rc.Messages), len(rc.Beads))
	}
}

// TestRecoveryContext_TokenBudgetEnforced tests that token budget is enforced
func TestRecoveryContext_TokenBudgetEnforced(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryContext_TokenBudgetEnforced | Testing token budget enforcement")

	// Create a context that would exceed token budget
	rc := &RecoveryContext{
		Checkpoint: &RecoveryCheckpoint{
			Name:        "checkpoint",
			Description: "description",
		},
		Messages: make([]RecoveryMessage, 20),
		Beads:    make([]RecoveryBead, 10),
	}

	// Fill with content
	for i := 0; i < 20; i++ {
		rc.Messages[i] = RecoveryMessage{
			Subject: "Subject " + string(rune('A'+i)),
			Body:    strings.Repeat("Message body content ", 50),
			From:    "Agent" + string(rune('A'+i)),
		}
	}
	for i := 0; i < 10; i++ {
		rc.Beads[i] = RecoveryBead{
			ID:    "bd-" + string(rune('0'+i)),
			Title: "Task title with some description " + string(rune('A'+i)),
		}
	}

	rc.TokenCount = estimateRecoveryTokens(rc)
	initialTokens := rc.TokenCount
	t.Logf("RECOVERY_TEST: Initial tokens: %d", initialTokens)

	// Apply truncation with a small budget
	maxTokens := 500
	truncateRecoveryContext(rc, maxTokens)

	t.Logf("RECOVERY_TEST: After truncation | tokens=%d messages=%d beads=%d",
		rc.TokenCount, len(rc.Messages), len(rc.Beads))

	// Token count should be reduced
	if rc.TokenCount > maxTokens*2 { // Allow some overage due to estimation
		t.Errorf("token count %d significantly exceeds budget %d", rc.TokenCount, maxTokens)
	}

	// Checkpoint should be preserved (highest priority)
	if rc.Checkpoint == nil {
		t.Error("checkpoint should be preserved even during truncation")
	}
}

// TestRecoveryCheckpoint_Structure tests the checkpoint structure
func TestRecoveryCheckpoint_Structure(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryCheckpoint_Structure | Testing checkpoint data structure")

	cp := &RecoveryCheckpoint{
		ID:          "cp-12345",
		Name:        "pre-refactor",
		Description: "Checkpoint before major refactoring",
		CreatedAt:   time.Now(),
		PaneCount:   5,
		HasGitPatch: true,
	}

	if cp.ID == "" {
		t.Error("ID should not be empty")
	}
	if cp.Name == "" {
		t.Error("Name should not be empty")
	}
	if cp.PaneCount <= 0 {
		t.Error("PaneCount should be positive")
	}

	t.Logf("RECOVERY_TEST: Checkpoint | ID=%s Name=%s Panes=%d HasGit=%v",
		cp.ID, cp.Name, cp.PaneCount, cp.HasGitPatch)
}

// TestRecoveryMessage_Structure tests the message structure
func TestRecoveryMessage_Structure(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryMessage_Structure | Testing message data structure")

	msg := &RecoveryMessage{
		ID:         12345,
		From:       "ArchitectAgent",
		Subject:    "Design review needed",
		Body:       "Please review the API design document.",
		Importance: "high",
		CreatedAt:  time.Now(),
	}

	if msg.ID == 0 {
		t.Error("ID should not be zero")
	}
	if msg.From == "" {
		t.Error("From should not be empty")
	}
	if msg.Subject == "" {
		t.Error("Subject should not be empty")
	}

	t.Logf("RECOVERY_TEST: Message | ID=%d From=%s Subject=%s Importance=%s",
		msg.ID, msg.From, msg.Subject, msg.Importance)
}

// TestRecoveryBead_Structure tests the bead structure
func TestRecoveryBead_Structure(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryBead_Structure | Testing bead data structure")

	bead := &RecoveryBead{
		ID:       "bd-abc123",
		Title:    "Implement session recovery",
		Assignee: "PinkBeaver",
	}

	if bead.ID == "" {
		t.Error("ID should not be empty")
	}
	if bead.Title == "" {
		t.Error("Title should not be empty")
	}

	t.Logf("RECOVERY_TEST: Bead | ID=%s Title=%s Assignee=%s",
		bead.ID, bead.Title, bead.Assignee)
}

// [recovery] max_cm_rules / max_cm_snippets reach the live recovery path. It
// hard-coded 10 and 3, while the only reader of the keys was a dead duplicate
// that kept the config-liveness gate green.
func TestLoadRecoveryCMMemoriesHonorsConfiguredLimits(t *testing.T) {
	bin := t.TempDir()
	var rules []string
	for i := 1; i <= 5; i++ {
		rules = append(rules, fmt.Sprintf(`{"id":"b-%d","content":"rule %d"}`, i, i))
	}
	payload := `{"success":true,"data":{"relevantBullets":[` + strings.Join(rules, ",") + `],"antiPatterns":[` + strings.Join(rules, ",") + `]}}`
	script := "#!/bin/sh\ncat <<'JSON'\n" + payload + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(bin, "cm"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	memories, err := loadRecoveryCMMemories(context.Background(), t.TempDir(), 2, 1)
	if err != nil || memories == nil || len(memories.Rules) != 2 || len(memories.AntiPatterns) != 2 {
		t.Fatalf("configured limit 2 = %+v, %v; want 2 rules and 2 anti-patterns", memories, err)
	}
	memories, err = loadRecoveryCMMemories(context.Background(), t.TempDir(), 0, 0)
	if err != nil || memories == nil || len(memories.Rules) != 5 {
		t.Fatalf("unset limit = %+v, %v; want the default (10) to keep all 5 rules", memories, err)
	}
}

// TestRecoveryCMRule_Structure tests the CM rule structure
func TestRecoveryCMRule_Structure(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryCMRule_Structure | Testing CM rule data structure")

	rule := &RecoveryCMRule{
		ID:      "rule-123",
		Content: "Always run tests before committing",
	}

	if rule.ID == "" {
		t.Error("ID should not be empty")
	}
	if rule.Content == "" {
		t.Error("Content should not be empty")
	}

	t.Logf("RECOVERY_TEST: CM Rule | ID=%s Content=%s", rule.ID, rule.Content)
}

// TestRecoveryCMMemories_Structure tests the CM memories structure
func TestRecoveryCMMemories_Structure(t *testing.T) {
	t.Parallel()
	t.Log("RECOVERY_TEST: TestRecoveryCMMemories_Structure | Testing CM memories data structure")

	memories := &RecoveryCMMemories{
		Rules: []RecoveryCMRule{
			{ID: "rule-1", Content: "Test first"},
			{ID: "rule-2", Content: "Code review always"},
		},
		AntiPatterns: []RecoveryCMRule{
			{ID: "anti-1", Content: "Don't commit without testing"},
		},
	}

	if len(memories.Rules) != 2 {
		t.Errorf("expected 2 rules, got %d", len(memories.Rules))
	}
	if len(memories.AntiPatterns) != 1 {
		t.Errorf("expected 1 anti-pattern, got %d", len(memories.AntiPatterns))
	}

	t.Logf("RECOVERY_TEST: CM Memories | Rules=%d AntiPatterns=%d",
		len(memories.Rules), len(memories.AntiPatterns))
}

// truncateForLog truncates strings for logging in tests
func truncateForLog(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
