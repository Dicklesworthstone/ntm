package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/ensemble"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestEnsembleStopOutput_JSON(t *testing.T) {
	t.Parallel()
	t.Logf("TEST: %s - starting", t.Name())

	// Test JSON marshaling of stop output
	payload := ensembleStopOutput{
		GeneratedAt: output.Timestamp(),
		Session:     "test-session",
		Success:     true,
		Message:     "Ensemble stopped: 3 panes terminated, 2 outputs captured",
		Captured:    2,
		Stopped:     3,
		Errors:      0,
		FinalStatus: "stopped",
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("JSON marshal failed: %v", err)
	}
	t.Logf("TEST: %s - JSON output:\n%s", t.Name(), string(data))

	if !strings.Contains(string(data), "test-session") {
		t.Error("JSON should contain session name")
	}
	if !strings.Contains(string(data), "stopped") {
		t.Error("JSON should contain final status")
	}

	t.Logf("TEST: %s - assertion: JSON marshaling works", t.Name())
}

func TestRenderEnsembleStopOutput_Text(t *testing.T) {
	t.Parallel()
	t.Logf("TEST: %s - starting", t.Name())

	payload := ensembleStopOutput{
		GeneratedAt: output.Timestamp(),
		Session:     "test-session",
		Success:     true,
		Message:     "Ensemble stopped: 3 panes terminated",
		Stopped:     3,
		FinalStatus: "stopped",
	}

	var buf bytes.Buffer
	err := renderEnsembleStopOutput(&buf, payload, "text", false)
	if err != nil {
		t.Fatalf("renderEnsembleStopOutput failed: %v", err)
	}

	output := buf.String()
	t.Logf("TEST: %s - text output:\n%s", t.Name(), output)

	if !strings.Contains(output, "test-session") {
		t.Error("Output should contain session name")
	}
	if !strings.Contains(output, "stopped") {
		t.Error("Output should contain status")
	}
	if !strings.Contains(output, "3 panes") {
		t.Error("Output should contain pane count")
	}

	t.Logf("TEST: %s - assertion: text rendering works", t.Name())
}

func TestRenderEnsembleStopOutput_Quiet(t *testing.T) {
	t.Parallel()
	t.Logf("TEST: %s - starting", t.Name())

	payload := ensembleStopOutput{
		GeneratedAt: output.Timestamp(),
		Session:     "test-session",
		Success:     true,
		FinalStatus: "stopped",
	}

	var buf bytes.Buffer
	err := renderEnsembleStopOutput(&buf, payload, "text", true)
	if err != nil {
		t.Fatalf("renderEnsembleStopOutput failed: %v", err)
	}

	output := buf.String()
	t.Logf("TEST: %s - quiet output: %q", t.Name(), output)

	if output != "stopped\n" {
		t.Errorf("Quiet output should be 'stopped\\n', got %q", output)
	}

	t.Logf("TEST: %s - assertion: quiet mode works", t.Name())
}

func TestRenderEnsembleStopOutput_Error(t *testing.T) {
	t.Parallel()
	t.Logf("TEST: %s - starting", t.Name())

	payload := ensembleStopOutput{
		GeneratedAt: output.Timestamp(),
		Session:     "test-session",
		Success:     false,
		Error:       "failed to kill session",
		FinalStatus: "active",
	}

	var buf bytes.Buffer
	err := renderEnsembleStopOutput(&buf, payload, "text", true)
	if err != nil {
		t.Fatalf("renderEnsembleStopOutput failed: %v", err)
	}

	output := buf.String()
	t.Logf("TEST: %s - error output: %q", t.Name(), output)

	if !strings.Contains(output, "error:") {
		t.Error("Error output should contain 'error:'")
	}

	t.Logf("TEST: %s - assertion: error handling works", t.Name())
}

func TestNewEnsembleStopCmd(t *testing.T) {
	t.Parallel()
	t.Logf("TEST: %s - starting", t.Name())

	cmd := newEnsembleStopCmd()
	if cmd == nil {
		t.Fatal("newEnsembleStopCmd returned nil")
	}

	if cmd.Use != "stop [session]" {
		t.Errorf("Use = %q, want 'stop [session]'", cmd.Use)
	}

	// Check flags exist
	flags := []string{"force", "no-collect", "quiet", "format"}
	for _, name := range flags {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("Flag --%s should exist", name)
		}
	}

	t.Logf("TEST: %s - assertion: command created with correct flags", t.Name())
}

// ensembleStopPaneFixtureArg makes the cli test binary stand in for an
// ensemble agent inside a real tmux pane (dispatched from TestMain).
const ensembleStopPaneFixtureArg = "__ensemble_stop_pane_fixture"

const (
	ensembleStopOriginalWork    = "ORIGINAL-ENSEMBLE-WORK"
	ensembleStopReplacementWork = "REPLACEMENT-WORK"
)

// runEnsembleStopPaneFixture is a real non-shell foreground process, so tmux
// and NTM's agent guards see a live agent (on macOS a #!/bin/sh fake is
// reported as its interpreter). It prints its transcript, survives its
// interrupt key as agent CLIs do, and appends one line per SIGINT to logPath
// so a test can tell exactly which panes received control keys.
func runEnsembleStopPaneFixture(logPath, transcript string) int {
	interrupts := make(chan os.Signal, 8)
	signal.Notify(interrupts, os.Interrupt)
	fmt.Printf("%s\n❯ \n", transcript)
	for range interrupts {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 1
		}
		_, writeErr := f.WriteString("SIGINT\n")
		if closeErr := f.Close(); writeErr != nil || closeErr != nil {
			return 1
		}
		fmt.Printf("INTERRUPTED %s\n❯ \n", transcript)
	}
	return 0
}

// liveEnsembleStop runs `ntm ensemble stop` against a real tmux server (the
// isolated child's private one) whose sessions run the pane fixture.
type liveEnsembleStop struct {
	session  string
	realTmux string
	exe      string
	dir      string
	race     testutil.TmuxRace
}

func newLiveEnsembleStop(t *testing.T, session string) *liveEnsembleStop {
	t.Helper()
	testutil.RequireTmux(t)
	isolateSessionAgentStorageWithStateDB(t)
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)
	oldJSON, oldGrace, oldClient := jsonOutput, ensembleStopGracePeriod, tmux.DefaultClient
	jsonOutput, ensembleStopGracePeriod = false, 300*time.Millisecond
	t.Cleanup(func() { jsonOutput, ensembleStopGracePeriod, tmux.DefaultClient = oldJSON, oldGrace, oldClient })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e := &liveEnsembleStop{session: session, realTmux: tmux.BinaryPath(), exe: exe, dir: t.TempDir()}
	// The child's private server is restarted without any user tmux.conf, so
	// the first session gets session ID $0 and pane ID %0 deterministically.
	testutil.KillTmuxServerAndWait(t, e.realTmux)
	t.Cleanup(func() { _ = exec.Command(e.realTmux, "kill-session", "-t", "="+session).Run() })
	return e
}

// tmux runs the real tmux binary, bypassing NTM and the race passthrough.
func (e *liveEnsembleStop) tmux(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command(e.realTmux, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *liveEnsembleStop) exists(session string) bool {
	return exec.Command(e.realTmux, "has-session", "-t", "="+session).Run() == nil
}

func (e *liveEnsembleStop) panePID(t *testing.T, session string) string {
	t.Helper()
	return e.tmux(t, "display-message", "-p", "-t", "="+session+":", "#{pane_pid}")
}

// startAgent creates session with one agent pane titled and tagged like an
// NTM ensemble pane, and waits until the fixture handles interrupts.
func (e *liveEnsembleStop) startAgent(t *testing.T, session, interruptLog, transcript string) {
	t.Helper()
	e.tmux(t, "-f", "/dev/null", "new-session", "-d", "-s", session, "-x", "160", "-y", "50", e.exe, ensembleStopPaneFixtureArg, interruptLog, transcript)
	// Killing the last session must not race the child's final kill-server.
	e.tmux(t, "set-option", "-s", "exit-empty", "off")
	if session != e.session {
		t.Cleanup(func() { _ = exec.Command(e.realTmux, "kill-session", "-t", "="+session).Run() })
	}
	e.tmux(t, "select-pane", "-t", "="+session+":", "-T", session+"__cc_1")
	e.tmux(t, "set-option", "-p", "-t", "="+session+":", tmux.PaneAgentTypeOption, "cc")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(e.tmux(t, "capture-pane", "-p", "-t", "="+session+":"), transcript) {
		if time.Now().After(deadline) {
			t.Fatalf("pane fixture in %s did not start", session)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *liveEnsembleStop) seedState(t *testing.T, status ensemble.EnsembleStatus) {
	t.Helper()
	now := time.Now().UTC()
	state := &ensemble.EnsembleSession{
		SessionName:       e.session,
		Question:          "Keep partial work after a stopped or interrupted run",
		Status:            status,
		SynthesisStrategy: ensemble.StrategyConsensus,
		CreatedAt:         now,
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: e.session + "__cc_1", AgentType: "cc", Status: ensemble.AssignmentActive, AssignedAt: now},
		},
	}
	if err := ensemble.SaveSession(e.session, state); err != nil {
		t.Fatal(err)
	}
}

func (e *liveEnsembleStop) loadState(t *testing.T) *ensemble.EnsembleSession {
	t.Helper()
	ensemble.CloseDefaultStateStore()
	saved, err := ensemble.LoadSession(e.session)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// raceAt routes NTM's tmux client through testutil.NewTmuxRace, which runs
// hook immediately before the nth command whose argv contains trigger.
func (e *liveEnsembleStop) raceAt(t *testing.T, trigger string, nth int, hook string) {
	t.Helper()
	e.race = testutil.NewTmuxRace(t, e.dir, e.realTmux, trigger, nth, hook)
	client := tmux.NewClient("")
	client.Binary = e.race.Binary
	tmux.DefaultClient = client
}

// replaceHook moves the observed session out of the way, either by renaming
// it or by restarting the tmux server on the same socket (where the new
// session reuses the session ID and pane ID), then starts unrelated work under
// the same name, titled like the ensemble's pane so a name-based capture would
// attribute it. The replacement's pane PID is written to pidFile.
func (e *liveEnsembleStop) replaceHook(restartServer bool, interruptLog, pidFile string) string {
	q := tmux.ShellQuote
	bin, target := q(e.realTmux), q("="+e.session+":")
	var b strings.Builder
	b.WriteString("set -eu\n")
	if restartServer {
		fmt.Fprintf(&b, "%s kill-server\nset -- %s\nuntil %s; do sleep 0.05; done\n", bin, bin, testutil.TmuxServerGoneShell)
	} else {
		fmt.Fprintf(&b, "%s rename-session -t %s %s\n", bin, q("="+e.session), q(e.session+"-renamed"))
	}
	fmt.Fprintf(&b, "%s -f /dev/null new-session -d -s %s -x 160 -y 50 %s %s %s %s\n",
		bin, q(e.session), q(e.exe), q(ensembleStopPaneFixtureArg), q(interruptLog), q(ensembleStopReplacementWork))
	fmt.Fprintf(&b, "%s set-option -s exit-empty off\n", bin)
	fmt.Fprintf(&b, "%s select-pane -t %s -T %s\n", bin, target, q(e.session+"__cc_1"))
	fmt.Fprintf(&b, "%s set-option -p -t %s %s cc\n", bin, target, tmux.PaneAgentTypeOption)
	fmt.Fprintf(&b, "i=0\nuntil %s capture-pane -p -t %s | grep -q %s; do\n  i=$((i+1)); [ \"$i\" -lt 200 ] || exit 1; sleep 0.05\ndone\n",
		bin, target, q(ensembleStopReplacementWork))
	fmt.Fprintf(&b, "%s display-message -p -t %s '#{pane_pid}' > %s\n", bin, target, q(pidFile))
	return b.String()
}

func (e *liveEnsembleStop) renameHook() string {
	q := tmux.ShellQuote
	return fmt.Sprintf("set -eu\n%s rename-session -t %s %s\n", q(e.realTmux), q("="+e.session), q(e.session+"-renamed"))
}

func (e *liveEnsembleStop) stop(t *testing.T, args ...string) (ensembleStopOutput, error) {
	t.Helper()
	var buf bytes.Buffer
	cmd := newEnsembleStopCmd()
	// As under the real root command, stdout carries only the JSON envelope.
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetOut(&buf)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{e.session, "--format=json"}, args...))
	err := cmd.ExecuteContext(t.Context())
	var out ensembleStopOutput
	if buf.Len() > 0 {
		if decodeErr := json.Unmarshal(buf.Bytes(), &out); decodeErr != nil {
			t.Fatalf("decode stop output: %v\n%s", decodeErr, buf.String())
		}
	}
	return out, err
}

func interruptCount(t *testing.T, log string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "SIGINT\n")
}

// savedEnsembleOutputs returns every transcript stop persisted for session.
func savedEnsembleOutputs(t *testing.T, session string) map[string]string {
	t.Helper()
	root := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ntm", "ensemble-outputs", session)
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, readErr := os.ReadFile(path)
		files[path] = string(data)
		return readErr
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

// TestEnsembleStopCommandPreservesPartialOutputFromLiveSessions stops a real
// ensemble session next to an unrelated live session. Graceful and force
// stop must save the agent's output, kill only the observed session through
// the queued lifetime check, and record the stop.
func TestEnsembleStopCommandPreservesPartialOutputFromLiveSessions(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name   string
		status ensemble.EnsembleStatus
		force  bool
	}{
		{name: "graceful", status: ensemble.EnsembleActive},
		{name: "force", status: ensemble.EnsembleActive, force: true},
		{name: "force after spawn failure", status: ensemble.EnsembleError, force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedCLITestPrivateTmux(t) {
				return
			}
			e := newLiveEnsembleStop(t, "ens-stop-live")
			agentLog, bystanderLog := filepath.Join(e.dir, "agent.sigint"), filepath.Join(e.dir, "bystander.sigint")
			e.startAgent(t, e.session, agentLog, ensembleStopOriginalWork)
			// Shares the name prefix, so a prefix-matched target would hit it.
			bystander := e.session + "-bystander"
			e.startAgent(t, bystander, bystanderLog, "BYSTANDER-WORK")
			bystanderPID := e.panePID(t, bystander)
			e.seedState(t, tc.status)
			e.raceAt(t, "", 0, "")

			args := []string{"--yes"}
			if tc.force {
				args = []string{"--force"}
			}
			out, err := e.stop(t, args...)
			if err != nil {
				t.Fatalf("ensemble stop failed: %v\n%+v\ncalls:\n%s", err, out, e.race.CallLog(t))
			}
			wantSaved, wantInterrupts := 2, 1
			if tc.force {
				wantSaved, wantInterrupts = 1, 0
			}
			if !out.Success || out.FinalStatus != ensemble.EnsembleStopped.String() || out.Stopped != 1 || out.Captured != 1 || len(out.SavedOutputPaths) != wantSaved {
				t.Fatalf("stop did not preserve the live ensemble: %+v", out)
			}
			for i, path := range out.SavedOutputPaths {
				raw, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(raw), ensembleStopOriginalWork) {
					t.Fatalf("saved transcript %d = %q, err=%v", i, raw, err)
				}
			}
			final, err := os.ReadFile(out.SavedOutputPaths[len(out.SavedOutputPaths)-1])
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(final), "INTERRUPTED "+ensembleStopOriginalWork); got != !tc.force {
				t.Fatalf("final transcript interrupted=%t, want %t:\n%s", got, !tc.force, final)
			}
			if got := interruptCount(t, agentLog); got != wantInterrupts {
				t.Fatalf("agent received %d interrupts, want %d", got, wantInterrupts)
			}
			if e.exists(e.session) {
				t.Fatal("observed ensemble session survived the stop")
			}
			if !e.exists(bystander) || e.panePID(t, bystander) != bystanderPID || interruptCount(t, bystanderLog) != 0 {
				t.Fatal("stop disturbed an unrelated session")
			}
			saved := e.loadState(t)
			if saved.Status != ensemble.EnsembleStopped || saved.Assignments[0].Status != ensemble.AssignmentError || saved.Assignments[0].OutputPath != out.SavedOutputPaths[len(out.SavedOutputPaths)-1] {
				t.Fatalf("reopened state lost the unfinished output: %+v", saved)
			}
			calls := e.race.CallLog(t)
			killIndex := strings.Index(calls, "kill-session")
			if strings.Count(calls, "kill-session") != 1 || killIndex < strings.LastIndex(calls, "capture-pane") ||
				!strings.HasPrefix(calls[strings.LastIndex(calls[:killIndex], "\n")+1:], "if-shell -F -t $") {
				t.Fatalf("expected captures, then one queued kill of the observed session ID:\n%s", calls)
			}
		})
	}
}

// TestEnsembleStopFencesTheObservedSessionLifetime changes the observed
// session at each point the stop acts on it: before its first pane listing,
// at the queued interrupt, during the grace period, and at the queued kill,
// by rename, by same-name replacement, and by a restarted tmux server that
// reuses the session ID, pane ID and name. Replacement work must receive
// neither a control key nor a kill, nothing it printed may be saved as the
// ensemble's output, and the durable state must not claim a stop.
func TestEnsembleStopFencesTheObservedSessionLifetime(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	for _, tc := range []struct {
		name    string
		force   bool
		trigger string
		nth     int
		// rename only, no replacement work
		renameOnly bool
		// the replacement lives on a restarted server (same socket)
		restart bool
		// interrupts the original agent received before the change
		originalInterrupts int
		// outputs saved before the change stay recorded
		savedBeforeChange bool
	}{
		{name: "replaced before first pane listing", trigger: "list-panes", nth: 1},
		{name: "server restarted before first pane listing", trigger: "list-panes", nth: 1, restart: true},
		{name: "replaced at the queued interrupt", trigger: "send-keys", nth: 1, savedBeforeChange: true},
		{name: "replaced during grace period", trigger: "list-panes", nth: 3, originalInterrupts: 1, savedBeforeChange: true},
		{name: "replaced at the queued kill", trigger: "kill-session", nth: 1, originalInterrupts: 1, savedBeforeChange: true},
		{name: "renamed at the queued kill", force: true, trigger: "kill-session", nth: 1, renameOnly: true, savedBeforeChange: true},
		{name: "server restarted at the queued kill", force: true, trigger: "kill-session", nth: 1, restart: true, savedBeforeChange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedCLITestPrivateTmux(t) {
				return
			}
			e := newLiveEnsembleStop(t, "ens-stop-fence")
			originalLog, replacementLog := filepath.Join(e.dir, "original.sigint"), filepath.Join(e.dir, "replacement.sigint")
			replacementPIDFile := filepath.Join(e.dir, "replacement.pid")
			e.startAgent(t, e.session, originalLog, ensembleStopOriginalWork)
			const identityFormat = "#{session_id} #{pane_id}"
			originalIdentity := e.tmux(t, "display-message", "-p", "-t", "="+e.session+":", identityFormat)
			e.seedState(t, ensemble.EnsembleActive)
			before := e.loadState(t)
			hook := e.replaceHook(tc.restart, replacementLog, replacementPIDFile)
			if tc.renameOnly {
				hook = e.renameHook()
			}
			e.raceAt(t, tc.trigger, tc.nth, hook)

			args := []string{"--yes"}
			if tc.force {
				args = []string{"--force"}
			}
			out, err := e.stop(t, args...)
			if ran, hookLog := e.race.HookRan(); !ran {
				t.Fatalf("session change never ran (stop err=%v, hook log=%q):\n%s", err, hookLog, e.race.CallLog(t))
			}
			if !errors.Is(err, tmux.ErrSessionIdentityChanged) {
				t.Fatalf("stop error = %v, want the session identity change; output=%+v\ncalls:\n%s", err, out, e.race.CallLog(t))
			}
			if out.Success || out.FinalStatus == ensemble.EnsembleStopped.String() {
				t.Fatalf("failed stop reported a stop: %+v", out)
			}

			if !tc.renameOnly {
				if !e.exists(e.session) {
					t.Fatal("replacement work under the ensemble's name was killed")
				}
				wantPID, err := os.ReadFile(replacementPIDFile)
				if err != nil {
					t.Fatal(err)
				}
				if got := e.panePID(t, e.session); got != strings.TrimSpace(string(wantPID)) {
					t.Fatalf("replacement pane process changed: %s -> %s", strings.TrimSpace(string(wantPID)), got)
				}
				if got := interruptCount(t, replacementLog); got != 0 {
					t.Fatalf("replacement work received %d interrupts", got)
				}
			}
			if tc.restart {
				// Only the server lifetime tells this replacement apart: its
				// name, session ID and pane ID all equal the observed ones.
				if got := e.tmux(t, "display-message", "-p", "-t", "="+e.session+":", identityFormat); got != originalIdentity {
					t.Fatalf("restarted server did not reuse the observed identity %q: %q", originalIdentity, got)
				}
			}
			if !tc.restart {
				renamed := e.session + "-renamed"
				t.Cleanup(func() { _ = exec.Command(e.realTmux, "kill-session", "-t", "="+renamed).Run() })
				if !e.exists(renamed) {
					t.Fatal("the renamed original session was killed after its identity changed")
				}
			}
			if got := interruptCount(t, originalLog); got != tc.originalInterrupts {
				t.Fatalf("original agent received %d interrupts, want %d", got, tc.originalInterrupts)
			}

			for path, raw := range savedEnsembleOutputs(t, e.session) {
				if strings.Contains(raw, ensembleStopReplacementWork) {
					t.Fatalf("replacement work was saved as ensemble output in %s", path)
				}
			}
			saved := e.loadState(t)
			if saved.Status != before.Status {
				t.Fatalf("durable status changed to %s after a refused stop", saved.Status)
			}
			assignment := saved.Assignments[0]
			if assignment.Status != ensemble.AssignmentActive || assignment.Error != "" {
				t.Fatalf("refused stop rewrote the assignment: %+v", assignment)
			}

			// bd-egla3: the durable state is keyed by the name, and the
			// replacement now holds it. Running the stop again must refuse
			// it too, touching nothing: no capture, no key, no kill.
			if !tc.renameOnly {
				again := testutil.NewTmuxRace(t, t.TempDir(), e.realTmux, "", 0, "")
				client := tmux.NewClient("")
				client.Binary = again.Binary
				tmux.DefaultClient = client
				againOut, againErr := e.stop(t, args...)
				if !errors.Is(againErr, tmux.ErrSessionIdentityChanged) || againOut.Success || againOut.FinalStatus == ensemble.EnsembleStopped.String() {
					t.Fatalf("second stop = %+v, %v; want a refusal of the replacement", againOut, againErr)
				}
				calls := again.CallLog(t)
				for _, verb := range []string{"capture-pane", "send-keys", "kill-session", "list-panes"} {
					if strings.Contains(calls, verb) {
						t.Fatalf("refused second stop ran %s against the replacement:\n%s", verb, calls)
					}
				}
				wantPID, err := os.ReadFile(replacementPIDFile)
				if err != nil {
					t.Fatal(err)
				}
				if !e.exists(e.session) || e.panePID(t, e.session) != strings.TrimSpace(string(wantPID)) || interruptCount(t, replacementLog) != 0 {
					t.Fatal("the second stop disturbed the replacement")
				}
				if again := e.loadState(t); again.Status != before.Status || again.Assignments[0].Status != ensemble.AssignmentActive {
					t.Fatalf("refused second stop rewrote durable state: %+v", again)
				}
			}

			if !tc.savedBeforeChange {
				if assignment.OutputPath != "" || len(out.SavedOutputPaths) != 0 {
					t.Fatalf("output was recorded after the session changed: %+v %+v", assignment, out)
				}
				return
			}
			if len(out.SavedOutputPaths) == 0 || assignment.OutputPath != out.SavedOutputPaths[len(out.SavedOutputPaths)-1] {
				t.Fatalf("partial output saved before the change was not kept: assignment=%+v output=%+v", assignment, out)
			}
			for _, path := range out.SavedOutputPaths {
				raw, err := os.ReadFile(path)
				if err != nil || !strings.Contains(string(raw), ensembleStopOriginalWork) {
					t.Fatalf("kept output %s = %q, err=%v", path, raw, err)
				}
			}
		})
	}
}

// setupEnsembleProjectInRealTmux makes a project the current directory and
// configures the mock ensemble agent, so `ntm ensemble` commands create the
// ensemble's tmux session sessionName on the isolated child's private server.
func setupEnsembleProjectInRealTmux(t *testing.T, sessionName string) (string, *isolatedEnsembleTmuxEnv) {
	t.Helper()
	env := setupIsolatedEnsembleTmuxEnv(t, nil)
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm", "config.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "README.md"), []byte("# Ensemble stop binding\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldCfg := cfg
	testCfg := config.Default()
	testCfg.Agents.Claude = env.AgentScript
	cfg = testCfg
	t.Cleanup(func() { cfg = oldCfg })
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projectDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
	t.Cleanup(func() { _ = exec.Command(tmux.BinaryPath(), "kill-session", "-t", "="+sessionName).Run() })
	return projectDir, env
}

// keepPrivateTmuxServerAlive stops the private server from exiting when a
// stop kills its last session, so the next command cannot race its exit.
func keepPrivateTmuxServerAlive(t *testing.T) {
	t.Helper()
	if out, err := exec.Command(tmux.BinaryPath(), "set-option", "-s", "exit-empty", "off").CombinedOutput(); err != nil {
		t.Fatalf("keep the private tmux server alive: %v: %s", err, out)
	}
}

// resumeEnsembleRunInRealTmux seeds a checkpoint run with one completed and
// one pending mode and runs `ntm ensemble resume`, so NTM itself creates the
// ensemble's tmux session and runs the pending mode there with the mock agent.
func resumeEnsembleRunInRealTmux(t *testing.T, sessionName, runID string) {
	t.Helper()
	seedPendingEnsembleRun(t, sessionName, runID)
	out, err := executeEnsembleCLICmd(t, "ensemble", "resume", runID, "--timeout=20s", "--json")
	if err != nil {
		t.Fatalf("ensemble resume: %v\n%s", err, out)
	}
	if !tmux.SessionExists(sessionName) {
		t.Fatalf("resume did not create tmux session %q:\n%s", sessionName, out)
	}
	keepPrivateTmuxServerAlive(t)
}

// seedPendingEnsembleRun sets up the project and a checkpoint run of
// sessionName with one completed and one pending mode.
func seedPendingEnsembleRun(t *testing.T, sessionName, runID string) {
	t.Helper()
	projectDir, env := setupEnsembleProjectInRealTmux(t, sessionName)
	store, err := newEnsembleCheckpointStoreForProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	seeded := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	if err := store.SaveMetadata(ensemble.CheckpointMetadata{
		RunID:        runID,
		SessionName:  sessionName,
		Question:     "Which tmux session may a stop of this ensemble act on?",
		Status:       ensemble.EnsembleActive,
		CreatedAt:    seeded,
		CompletedIDs: []string{"deductive"},
		PendingIDs:   []string{"systems-thinking"},
		TotalModes:   2,
	}); err != nil {
		t.Fatal(err)
	}
	seedCompletedModeCheckpoint(t, store, runID, "deductive", "Deductive thesis", "Deductive seeded finding", 0.88, seeded)
	writeModeYAMLResponse(t, env.ResponseDir, "systems-thinking", "Systems thesis", "Systems live finding", 0.9)
}

// TestEnsembleStopActsOnlyOnTheSessionNTMCreated covers review findings A1
// and A3. The stop binding used to be written by the first stop only, so a
// session that resume or rerun recreated under the name was refused forever
// once an earlier stop had bound the old one (A1), and the first stop bound
// and killed whatever held the name, even unrelated work that took it after
// the ensemble's own session ended (A3). Creating the session now binds the
// ensemble to it.
func TestEnsembleStopActsOnlyOnTheSessionNTMCreated(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	stopJSON := func(t *testing.T, session string, args ...string) (ensembleStopOutput, error) {
		t.Helper()
		ensemble.CloseDefaultStateStore()
		return (&liveEnsembleStop{session: session}).stop(t, args...)
	}
	stateOf := func(t *testing.T, session string) *ensemble.EnsembleSession {
		t.Helper()
		ensemble.CloseDefaultStateStore()
		saved, err := ensemble.LoadSession(session)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}

	t.Run("sessions recreated by resume and rerun are stopped", func(t *testing.T) {
		if runIsolatedCLITestPrivateTmux(t) {
			return
		}
		const session, runID = "ens-stop-recreated", "run-stop-recreated"
		resumeEnsembleRunInRealTmux(t, session, runID)

		out, err := stopJSON(t, session, "--force")
		if err != nil || !out.Success || out.FinalStatus != ensemble.EnsembleStopped.String() || tmux.SessionExists(session) {
			t.Fatalf("stop of the resumed session = %+v, %v (alive=%t)", out, err, tmux.SessionExists(session))
		}

		// rerun-mode recreates the session under the same name.
		rerunOut, err := executeEnsembleCLICmd(t, "ensemble", "rerun-mode", runID, "deductive", "--timeout=20s", "--json")
		if err != nil {
			t.Fatalf("ensemble rerun-mode: %v\n%s", err, rerunOut)
		}
		recreated, err := tmux.DefaultClient.ObserveSessionLifetimeContext(t.Context(), session)
		if err != nil {
			t.Fatalf("rerun-mode did not recreate the session: %v", err)
		}
		out, err = stopJSON(t, session, "--force")
		if err != nil || !out.Success || out.FinalStatus != ensemble.EnsembleStopped.String() {
			t.Fatalf("stop of the session rerun-mode recreated = %+v, %v; want it stopped", out, err)
		}
		if tmux.SessionExists(session) {
			t.Fatal("the recreated session survived its stop")
		}
		if saved := stateOf(t, session); saved.Status != ensemble.EnsembleStopped || saved.StopBinding == nil || *saved.StopBinding != recreated {
			t.Fatalf("after the second stop: status=%s binding=%+v, want stopped and bound to %+v", saved.Status, saved.StopBinding, recreated)
		}
	})

	t.Run("work that took the name while NTM was creating the session is refused", func(t *testing.T) {
		if runIsolatedCLITestPrivateTmux(t) {
			return
		}
		const session, runID = "ens-stop-collide", "run-stop-collide"
		seedPendingEnsembleRun(t, session, runID)
		// The run's state is saved (an earlier spawn), its session is gone.
		if err := ensemble.SaveSession(session, &ensemble.EnsembleSession{
			SessionName: session, Question: "Which tmux session may a stop of this ensemble act on?",
			Status: ensemble.EnsembleActive, SynthesisStrategy: ensemble.StrategyConsensus,
		}); err != nil {
			t.Fatal(err)
		}

		// Unrelated work takes the name between NTM's existence check and
		// its new-session, so NTM's creation of the session fails.
		realTmux := tmux.BinaryPath()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		work := &liveEnsembleStop{session: session, realTmux: realTmux, exe: exe, dir: t.TempDir()}
		q := tmux.ShellQuote
		hook := fmt.Sprintf("set -eu\n%s -f /dev/null new-session -d -s %s -x 160 -y 50 %s %s %s %s\n%s set-option -s exit-empty off\n",
			q(realTmux), q(session), q(exe), q(ensembleStopPaneFixtureArg), q(filepath.Join(work.dir, "work.sigint")), q(ensembleStopReplacementWork), q(realTmux))
		race := testutil.NewTmuxRace(t, work.dir, realTmux, "new-session", 1, hook)
		raced := tmux.NewClient("")
		raced.Binary = race.Binary
		raced.MaxSendDelay = time.Millisecond
		tmux.DefaultClient = raced
		resumeOut, err := executeEnsembleCLICmd(t, "ensemble", "resume", runID, "--timeout=20s", "--json")
		tmux.DefaultClient = tmux.NewClient("")
		if ran, hookLog := race.HookRan(); !ran || err == nil {
			t.Fatalf("resume = %v (hook ran=%t %q); want its session creation to fail:\n%s", err, ran, hookLog, resumeOut)
		}
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(work.tmux(t, "capture-pane", "-p", "-t", "="+session+":"), ensembleStopReplacementWork); {
			if time.Now().After(deadline) {
				t.Fatal("unrelated work did not start")
			}
			time.Sleep(20 * time.Millisecond)
		}
		workPID := work.panePID(t, session)

		out, err := stopJSON(t, session, "--force")
		if !errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(err.Error(), "no record of the tmux session NTM created") || out.Success {
			t.Fatalf("stop after a failed creation = %+v, %v; want a refusal", out, err)
		}
		if !work.exists(session) || work.panePID(t, session) != workPID {
			t.Fatal("the stop killed unrelated work that holds the ensemble's name")
		}
	})

	t.Run("each spawn under the name binds the session it created", func(t *testing.T) {
		if runIsolatedCLITestPrivateTmux(t) {
			return
		}
		const session = "ens-stop-respawn"
		setupEnsembleProjectInRealTmux(t, session)
		spawn := func(t *testing.T) {
			t.Helper()
			out, err := executeEnsembleCLICmd(t, "ensemble", "spawn", session, "--question=Which session may a stop act on?", "--modes=deductive,inductive", "--no-inject", "--json")
			if err != nil {
				t.Fatalf("ensemble spawn: %v\n%s", err, out)
			}
			keepPrivateTmuxServerAlive(t)
			created, err := tmux.DefaultClient.ObserveSessionLifetimeContext(t.Context(), session)
			if err != nil {
				t.Fatalf("spawn did not create the session: %v\n%s", err, out)
			}
			if saved := stateOf(t, session); saved.StopBinding == nil || *saved.StopBinding != created {
				t.Fatalf("spawned ensemble is bound to %+v, want the session the spawn created, %+v", saved.StopBinding, created)
			}
		}

		// A run spawned again under the name after a stop is a new run.
		for i := 1; i <= 2; i++ {
			spawn(t)
			out, err := stopJSON(t, session, "--force")
			if err != nil || !out.Success || out.FinalStatus != ensemble.EnsembleStopped.String() || tmux.SessionExists(session) {
				t.Fatalf("stop of spawn %d = %+v, %v (alive=%t)", i, out, err, tmux.SessionExists(session))
			}
		}

		// The spawned session ends outside NTM and unrelated work takes the
		// name before the first stop of this run.
		spawn(t)
		realTmux := tmux.BinaryPath()
		if out, err := exec.Command(realTmux, "kill-session", "-t", "="+session).CombinedOutput(); err != nil {
			t.Fatalf("end the spawned session: %v: %s", err, out)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		work := &liveEnsembleStop{session: session, realTmux: realTmux, exe: exe, dir: t.TempDir()}
		work.startAgent(t, session, filepath.Join(work.dir, "work.sigint"), ensembleStopReplacementWork)
		workPID := work.panePID(t, session)
		out, err := stopJSON(t, session, "--force")
		if !errors.Is(err, tmux.ErrSessionIdentityChanged) || out.Success {
			t.Fatalf("first stop of unrelated work under the name = %+v, %v; want a refusal", out, err)
		}
		if !work.exists(session) || work.panePID(t, session) != workPID {
			t.Fatal("the stop killed unrelated work under the ensemble's name")
		}
	})

	t.Run("work that took the name after the ensemble's session ended is refused", func(t *testing.T) {
		if runIsolatedCLITestPrivateTmux(t) {
			return
		}
		const session, runID = "ens-stop-taken", "run-stop-taken"
		resumeEnsembleRunInRealTmux(t, session, runID)
		oldGrace := ensembleStopGracePeriod
		ensembleStopGracePeriod = 300 * time.Millisecond
		t.Cleanup(func() { ensembleStopGracePeriod = oldGrace })
		before := stateOf(t, session)

		// The ensemble's session ends outside NTM, and unrelated work takes
		// the name, titled like the ensemble's pane.
		realTmux := tmux.BinaryPath()
		if out, err := exec.Command(realTmux, "kill-session", "-t", "="+session).CombinedOutput(); err != nil {
			t.Fatalf("end the ensemble's session: %v: %s", err, out)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		work := &liveEnsembleStop{session: session, realTmux: realTmux, exe: exe, dir: t.TempDir()}
		workLog := filepath.Join(work.dir, "work.sigint")
		work.startAgent(t, session, workLog, ensembleStopReplacementWork)
		workPID := work.panePID(t, session)

		out, err := stopJSON(t, session, "--yes")
		if !errors.Is(err, tmux.ErrSessionIdentityChanged) || out.Success || out.FinalStatus == ensemble.EnsembleStopped.String() {
			t.Fatalf("stop of unrelated work under the name = %+v, %v; want a refusal", out, err)
		}
		if !work.exists(session) || work.panePID(t, session) != workPID || interruptCount(t, workLog) != 0 {
			t.Fatal("the stop disturbed unrelated work under the ensemble's name")
		}
		for path, raw := range savedEnsembleOutputs(t, session) {
			if strings.Contains(raw, ensembleStopReplacementWork) {
				t.Fatalf("unrelated work was saved as ensemble output in %s", path)
			}
		}
		if after := stateOf(t, session); after.Status != before.Status {
			t.Fatalf("refused stop changed the durable status %s -> %s", before.Status, after.Status)
		}

		// Once the work is gone, nothing is under the name and the stop
		// succeeds without touching tmux (the resume left the run complete).
		work.tmux(t, "kill-session", "-t", "="+session)
		out, err = stopJSON(t, session, "--yes")
		if err != nil || !out.Success || out.FinalStatus != before.Status.String() {
			t.Fatalf("stop after the work ended = %+v, %v", out, err)
		}
	})
}

// TestEnsembleStopReportsAFailedSessionCheckAsUnconfirmed covers review
// finding A4: an error from the post-interrupt session check that is not an
// identity change (here the tmux command itself fails) was reported as the
// session having changed.
func TestEnsembleStopReportsAFailedSessionCheckAsUnconfirmed(t *testing.T) {
	if runIsolatedCLITestPrivateTmux(t) {
		return
	}
	e := newLiveEnsembleStop(t, "ens-stop-check")
	agentLog := filepath.Join(e.dir, "agent.sigint")
	e.startAgent(t, e.session, agentLog, ensembleStopOriginalWork)
	agentPID := e.panePID(t, e.session)
	e.seedState(t, ensemble.EnsembleActive)
	// The lifetime format is read by the observation before the stop acts
	// (1), by the check that closes the first capture (2), and by the check
	// after the interrupts (3); fail the third. A failing hook fails that
	// tmux command (exit 97, no tmux stderr).
	e.raceAt(t, "#{session_id}"+tmux.FieldSeparator+"#{pid}", 3, "echo check-failed\nexit 1\n")

	out, err := e.stop(t, "--yes")
	calls := e.race.CallLog(t)
	// The fixture logs the interrupt key asynchronously.
	for deadline := time.Now().Add(5 * time.Second); interruptCount(t, agentLog) == 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if _, hookLog := e.race.HookRan(); !strings.Contains(hookLog, "check-failed") || err == nil || interruptCount(t, agentLog) != 1 {
		t.Fatalf("stop = %+v, %v (hook log %q); want the session check after the interrupt to fail:\n%s", out, err, hookLog, calls)
	}
	if errors.Is(err, tmux.ErrSessionIdentityChanged) || strings.Contains(err.Error(), "changed after interrupts") ||
		!strings.Contains(err.Error(), "could not confirm") || !strings.Contains(err.Error(), "nothing was killed") {
		t.Fatalf("a failed tmux check was reported as %q; want an unconfirmed session, not a changed one", err)
	}
	if out.Success || out.FinalStatus == ensemble.EnsembleStopped.String() || strings.Contains(calls, "kill-session") {
		t.Fatalf("stop proceeded after an unconfirmed check: %+v\n%s", out, calls)
	}
	if !e.exists(e.session) || e.panePID(t, e.session) != agentPID || interruptCount(t, agentLog) != 1 {
		t.Fatal("the ensemble session was not left running after the failed check")
	}
	if saved := e.loadState(t); saved.Status != ensemble.EnsembleActive {
		t.Fatalf("durable status changed to %s after a failed check", saved.Status)
	}
}

// bd-uco4p: the stop read a failed has-session as "no session" and marked the
// live ensemble stopped in its durable state, leaving its agents running. A
// failed existence check now fails the stop and changes nothing. The race hook
// makes the real has-session exit 97 without asking the server.
func TestEnsembleStopReportsAFailedExistenceCheck(t *testing.T) {
	if runIsolatedCLITestPrivateTmux(t) {
		return
	}
	e := newLiveEnsembleStop(t, "ens-stop-exists")
	agentLog := filepath.Join(e.dir, "agent.sigint")
	e.startAgent(t, e.session, agentLog, ensembleStopOriginalWork)
	agentPID := e.panePID(t, e.session)
	e.seedState(t, ensemble.EnsembleActive)
	e.raceAt(t, "has-session", 1, "echo has-session-failed\nexit 1\n")

	out, err := e.stop(t, "--force")
	calls := e.race.CallLog(t)
	if _, hookLog := e.race.HookRan(); !strings.Contains(hookLog, "has-session-failed") || err == nil {
		t.Fatalf("stop = %+v, %v (hook log %q); want the existence check to fail the stop:\n%s", out, err, hookLog, calls)
	}
	if !strings.Contains(err.Error(), "could not check whether ensemble session") || !strings.Contains(err.Error(), "ensemble state was not changed") {
		t.Fatalf("a failed existence check was reported as %q", err)
	}
	if out.Success || out.FinalStatus != ensemble.EnsembleActive.String() {
		t.Fatalf("stop reported %+v after a failed existence check", out)
	}
	for _, verb := range []string{"capture-pane", "send-keys", "kill-session"} {
		if strings.Contains(calls, verb) {
			t.Fatalf("stop ran %s after a failed existence check:\n%s", verb, calls)
		}
	}
	if !e.exists(e.session) || e.panePID(t, e.session) != agentPID || interruptCount(t, agentLog) != 0 {
		t.Fatal("the ensemble session was disturbed after a failed existence check")
	}
	if saved := e.loadState(t); saved.Status != ensemble.EnsembleActive || saved.Assignments[0].Status != ensemble.AssignmentActive {
		t.Fatalf("a failed existence check rewrote durable state: %+v", saved)
	}
}

func TestEnsembleSynthesizeCommandReconcilesFinishedLiveModes(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	const session = "cli-live-synthesis"
	const valid = "\x60\x60\x60yaml\nmode_id: deductive\nthesis: Save completed analysis before synthesis.\nconfidence: 0.8\ntop_findings:\n  - finding: The live result is available without force or stop.\n    impact: high\n    confidence: 0.8\n\x60\x60\x60\n"
	tests := []struct {
		name       string
		transcript string
		status     ensemble.AssignmentStatus
		complete   bool
	}{
		{"finished", valid + "claude> \n", ensemble.AssignmentActive, true},
		{"still working", valid + "Thinking...\n", ensemble.AssignmentActive, false},
		{"queued with old output", valid + "claude> \n", ensemble.AssignmentPending, false},
		{"partial response", "\x60\x60\x60yaml\nthesis: Incomplete\n\x60\x60\x60\nclaude> \n", ensemble.AssignmentActive, false},
		{"wrong mode", strings.Replace(valid, "mode_id: deductive", "mode_id: inductive", 1) + "claude> \n", ensemble.AssignmentActive, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runIsolatedCLITest(t) {
				return
			}
			isolateSessionAgentStorageWithStateDB(t)
			ensemble.CloseDefaultStateStore()
			t.Cleanup(ensemble.CloseDefaultStateStore)
			oldJSON, oldConfig := jsonOutput, cfg
			jsonOutput, cfg = false, nil
			t.Cleanup(func() { jsonOutput, cfg = oldJSON, oldConfig })

			dir := t.TempDir()
			capturePath := filepath.Join(dir, "capture.txt")
			if err := os.WriteFile(capturePath, []byte(tt.transcript), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_RECONCILE_CAPTURE", capturePath)
			script := strings.Join([]string{
				"#!/bin/sh",
				"case \"$1\" in",
				"  -V) echo 'tmux 3.5a' ;;",
				"  has-session) exit 0 ;;",
				"  list-sessions) echo 'cli-live-synthesis' ;;",
				"  list-panes) printf '%s\\n' '%1_NTM_SEP_0_NTM_SEP_cli-live-synthesis__cc_1_NTM_SEP_claude_NTM_SEP_80_NTM_SEP_24_NTM_SEP_1_NTM_SEP_0_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[]' ;;",
				"  capture-pane) cat \"$NTM_RECONCILE_CAPTURE\" ;;",
				"  *) exit 1 ;;",
				"esac",
			}, "\n") + "\n"
			binPath := filepath.Join(dir, "tmux")
			if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", binPath)
			oldClient := tmux.DefaultClient
			tmux.DefaultClient = tmux.NewClient("")
			t.Cleanup(func() { tmux.DefaultClient = oldClient })

			now := time.Now().UTC()
			state := &ensemble.EnsembleSession{
				SessionName:       session,
				Question:          "Can normal synthesis collect finished live work?",
				Status:            ensemble.EnsembleActive,
				SynthesisStrategy: ensemble.StrategyManual,
				CreatedAt:         now,
				Assignments: []ensemble.ModeAssignment{
					{ModeID: "deductive", PaneName: session + "__cc_1", AgentType: "cc", Status: tt.status, AssignedAt: now},
				},
			}
			if err := ensemble.SaveSession(session, state); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			cmd := newEnsembleSynthesizeCmd()
			cmd.SetOut(&buf)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{session, "--strategy=manual", "--no-cache", "--format=json"})
			err := cmd.ExecuteContext(t.Context())
			if tt.complete {
				if err != nil {
					t.Fatalf("normal synthesis failed: %v\n%s", err, buf.String())
				}
				if !json.Valid(buf.Bytes()) || !strings.Contains(buf.String(), "The live result is available") {
					t.Fatalf("synthesis lost the completed analysis: %s", buf.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), "synthesis not ready") {
				t.Fatalf("unfinished mode became ready: err=%v output=%s", err, buf.String())
			}

			ensemble.CloseDefaultStateStore()
			saved, err := ensemble.LoadSession(session)
			if err != nil {
				t.Fatal(err)
			}
			assignment := saved.Assignments[0]
			if tt.complete {
				if assignment.Status != ensemble.AssignmentDone || assignment.CompletedAt == nil || assignment.OutputPath == "" {
					t.Fatalf("completion was not durable: %+v", assignment)
				}
				offline, err := ensemble.CollectModeOutputs(saved, nil)
				if err != nil || offline.Count() != 1 || !strings.Contains(offline.Outputs[0].Thesis, "Save completed") {
					t.Fatalf("saved analysis unavailable after reopen: %+v, %v", offline, err)
				}
			} else if assignment.Status != tt.status || assignment.CompletedAt != nil || assignment.OutputPath != "" {
				t.Fatalf("unfinished assignment changed: %+v", assignment)
			}
		})
	}
}

func TestEnsembleSynthesizeCommandUsesPersistedSettings(t *testing.T) {
	isolateSessionAgentStorageWithStateDB(t)
	ensemble.CloseDefaultStateStore()
	t.Cleanup(ensemble.CloseDefaultStateStore)
	oldJSON, oldConfig := jsonOutput, cfg
	jsonOutput, cfg = false, nil
	t.Cleanup(func() { jsonOutput, cfg = oldJSON, oldConfig })
	dir := t.TempDir()
	binPath := filepath.Join(dir, "tmux")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binPath)
	oldClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = oldClient })

	outputPath := filepath.Join(dir, "deductive.json")
	modeOutput := ensemble.ModeOutput{
		ModeID:     "deductive",
		Thesis:     "The saved run controls synthesis.",
		Confidence: 0.9,
		TopFindings: []ensemble.Finding{
			{Finding: "Use bounded retries for network delivery.", Impact: ensemble.ImpactHigh, Confidence: 0.95},
			{Finding: "Separate audit storage from status rendering.", Impact: ensemble.ImpactMedium, Confidence: 0.1},
		},
	}
	data, err := json.Marshal(modeOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	state := &ensemble.EnsembleSession{
		SessionName:       "cli-saved-synthesis-settings",
		Question:          "Preserve settings while allowing an explicit new override.",
		Status:            ensemble.EnsembleStopped,
		SynthesisStrategy: ensemble.StrategyManual,
		Budget:            &ensemble.BudgetConfig{SynthesisReserveTokens: 2000},
		Synthesis: &ensemble.SynthesisConfig{
			Strategy:      ensemble.StrategyManual,
			MinConfidence: 0.75,
			MaxFindings:   1,
		},
		Assignments: []ensemble.ModeAssignment{
			{ModeID: "deductive", PaneName: "%1", AgentType: "cc", Status: ensemble.AssignmentDone, OutputPath: outputPath},
		},
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatal(err)
	}
	ensemble.CloseDefaultStateStore()

	for _, tt := range []struct {
		name string
		args []string
		want int
	}{
		{"saved settings", nil, 1},
		{"explicit override", []string{"--min-confidence=0.1", "--max-findings=4"}, 2},
		{"explicit zero", []string{"--min-confidence=0", "--max-findings=0"}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := newEnsembleSynthesizeCmd()
			cmd.SetOut(&buf)
			cmd.SetErr(io.Discard)
			args := append([]string{state.SessionName, "--no-cache", "--format=json"}, tt.args...)
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatalf("synthesize: %v\n%s", err, buf.String())
			}
			var payload struct {
				Synthesis *ensemble.SynthesisResult `json:"synthesis"`
			}
			if err := json.Unmarshal(buf.Bytes(), &payload); err != nil || payload.Synthesis == nil {
				t.Fatalf("invalid synthesis response: %v\n%s", err, buf.String())
			}
			if len(payload.Synthesis.Findings) != tt.want {
				t.Fatalf("finding count = %d, want %d: %+v", len(payload.Synthesis.Findings), tt.want, payload.Synthesis.Findings)
			}
		})
	}

	// A synthesis cap is distinct from the allocation reserved for the step.
	// The saved cap must survive until an operator explicitly overrides it.
	state.Synthesis.MaxSynthesisTokens = 50
	modeOutput.TopFindings[0].Finding = strings.Repeat("Detailed independent evidence. ", 40)
	data, err = json.Marshal(modeOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensemble.SaveSession("", state); err != nil {
		t.Fatal(err)
	}
	ensemble.CloseDefaultStateStore()

	for _, tt := range []struct {
		name    string
		args    []string
		trimmed bool
	}{
		{"saved cap differs from reserve", nil, true},
		{"explicit unlimited cap", []string{"--budget-synthesis=0"}, false},
		{"explicit larger cap", []string{"--budget-synthesis=2000"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cmd := newEnsembleSynthesizeCmd()
			cmd.SetOut(&buf)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{state.SessionName, "--no-cache", "--format=json"}, tt.args...))
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatalf("synthesize: %v\n%s", err, buf.String())
			}
			var payload struct {
				Synthesis *ensemble.SynthesisResult `json:"synthesis"`
			}
			if err := json.Unmarshal(buf.Bytes(), &payload); err != nil || payload.Synthesis == nil {
				t.Fatalf("invalid synthesis response: %v\n%s", err, buf.String())
			}
			if len(payload.Synthesis.Findings) != 1 {
				t.Fatalf("saved findings limit changed: %+v", payload.Synthesis.Findings)
			}
			finding := payload.Synthesis.Findings[0].Finding
			if tt.trimmed {
				if len(finding) > 64 || payload.Synthesis.TokensUsed > state.Synthesis.MaxSynthesisTokens {
					t.Fatalf("saved cap was replaced by reserve: %+v", payload.Synthesis)
				}
			} else if finding != modeOutput.TopFindings[0].Finding {
				t.Fatalf("explicit cap override did not preserve the finding: %q", finding)
			}
		})
	}
}
