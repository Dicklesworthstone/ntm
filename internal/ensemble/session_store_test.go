package ensemble

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

var (
	seededEnsembleDBOnce  sync.Once
	seededEnsembleDBImage []byte
	seededEnsembleDBErr   error
)

func seededEnsembleDBBytes(t *testing.T) []byte {
	t.Helper()
	seededEnsembleDBOnce.Do(func() {
		seedPath := filepath.Join(t.TempDir(), "seed-state.db")
		store, err := state.Open(seedPath)
		if err != nil {
			seededEnsembleDBErr = err
			return
		}
		if err := store.Migrate(); err != nil {
			_ = store.Close()
			seededEnsembleDBErr = err
			return
		}
		if _, err := store.DB().Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			_ = store.Close()
			seededEnsembleDBErr = err
			return
		}
		if err := store.Close(); err != nil {
			seededEnsembleDBErr = err
			return
		}
		seededEnsembleDBImage, seededEnsembleDBErr = os.ReadFile(seedPath)
	})
	if seededEnsembleDBErr != nil {
		t.Fatalf("seed ensemble state db image: %v", seededEnsembleDBErr)
	}
	return seededEnsembleDBImage
}

func seedEnsembleStateDB(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir seeded db dir: %v", err)
	}
	if err := os.WriteFile(dbPath, seededEnsembleDBBytes(t), 0o600); err != nil {
		t.Fatalf("write seeded db: %v", err)
	}
}

func seedDefaultStateStoreHome(t *testing.T) string {
	t.Helper()
	tmpHome := t.TempDir()
	seedEnsembleStateDB(t, filepath.Join(tmpHome, ".config", "ntm", "state.db"))
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NTM_CONFIG", "")
	resetDefaultStateStoreForTest()
	t.Cleanup(CloseDefaultStateStore)
	return tmpHome
}

func resetDefaultStateStoreForTest() {
	CloseDefaultStateStore()
	defaultStateStore = struct {
		mu    sync.Mutex
		store *StateStore
	}{}
}

func TestSessionStore_SaveLoad_DefaultPath(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	// bd-vqs4c: clear ambient XDG_CONFIG_HOME / NTM_CONFIG so DefaultPath
	// resolves through the test HOME and not whatever the CI/agent shell
	// happens to have set (an invalid NTM_CONFIG=/nonexistent/config.toml
	// caused mkdir /nonexistent: permission denied here).
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NTM_CONFIG", "")

	resetDefaultStateStoreForTest()

	session := &EnsembleSession{
		SessionName:       "default-session",
		Question:          "Question",
		Status:            EnsembleActive,
		SynthesisStrategy: StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}

	if err := SaveSession("", session); err != nil {
		t.Fatalf("SaveSession error: %v", err)
	}
	loaded, err := LoadSession("default-session")
	if err != nil {
		t.Fatalf("LoadSession error: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected loaded session")
	}
	if loaded.Question != session.Question {
		t.Fatalf("Question = %q, want %q", loaded.Question, session.Question)
	}

	resetDefaultStateStoreForTest()

	// ensure no accidental writes to real home
	if _, err := os.Stat(tmpHome); err != nil {
		t.Fatalf("temp home missing: %v", err)
	}
}

func TestSessionStore_ReopensAfterCloseDefaultStateStore(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	// bd-vqs4c: clear ambient XDG_CONFIG_HOME / NTM_CONFIG (see
	// TestSessionStore_SaveLoad_DefaultPath comment).
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NTM_CONFIG", "")

	resetDefaultStateStoreForTest()

	first := &EnsembleSession{
		SessionName:       "first-session",
		Question:          "First question",
		Status:            EnsembleReady,
		SynthesisStrategy: StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := SaveSession("", first); err != nil {
		t.Fatalf("first SaveSession error: %v", err)
	}

	CloseDefaultStateStore()

	second := &EnsembleSession{
		SessionName:       "second-session",
		Question:          "Second question",
		Status:            EnsembleReady,
		SynthesisStrategy: StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := SaveSession("", second); err != nil {
		t.Fatalf("second SaveSession after close error: %v", err)
	}

	loaded, err := LoadSession("second-session")
	if err != nil {
		t.Fatalf("LoadSession after reopen error: %v", err)
	}
	if loaded == nil || loaded.Question != second.Question {
		t.Fatalf("loaded second session = %#v, want question %q", loaded, second.Question)
	}
}

func TestSessionStore_RetriesAfterOpenFailure(t *testing.T) {
	tempRoot := t.TempDir()
	badHome := tempRoot + "/home-file"
	if err := os.WriteFile(badHome, []byte("not-a-directory"), 0o644); err != nil {
		t.Fatalf("write bad home file: %v", err)
	}

	resetDefaultStateStoreForTest()
	t.Setenv("HOME", badHome)
	// Ensure DefaultPath() falls through to HOME instead of using ambient
	// XDG_CONFIG_HOME / NTM_CONFIG that CI runners may pre-populate with a
	// valid directory (which would defeat the "invalid HOME path" scenario).
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NTM_CONFIG", "")

	bad := &EnsembleSession{
		SessionName:       "bad-open",
		Question:          "Should fail first",
		Status:            EnsembleReady,
		SynthesisStrategy: StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := SaveSession("", bad); err == nil {
		t.Fatal("expected SaveSession to fail with invalid HOME path")
	}

	goodHome := t.TempDir()
	t.Setenv("HOME", goodHome)

	good := &EnsembleSession{
		SessionName:       "good-open",
		Question:          "Should succeed second",
		Status:            EnsembleReady,
		SynthesisStrategy: StrategyConsensus,
		CreatedAt:         time.Now().UTC(),
	}
	if err := SaveSession("", good); err != nil {
		t.Fatalf("SaveSession after transient open failure error: %v", err)
	}

	loaded, err := LoadSession("good-open")
	if err != nil {
		t.Fatalf("LoadSession after transient open failure error: %v", err)
	}
	if loaded == nil || loaded.Question != good.Question {
		t.Fatalf("loaded session = %#v, want question %q", loaded, good.Question)
	}
}

func TestSessionStoreExecutionConfigSurvivesReopen(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "ensemble.db")
	seedEnsembleStateDB(t, dbPath)
	store, err := NewStateStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cases := []struct {
		name      string
		budget    BudgetConfig
		synthesis SynthesisConfig
	}{
		{
			name: "custom",
			budget: BudgetConfig{
				MaxTokensPerMode:       2750,
				MaxTotalTokens:         16000,
				SynthesisReserveTokens: 2100,
				ContextReserveTokens:   1200,
				TimeoutPerMode:         37 * time.Second,
				TotalTimeout:           11 * time.Minute,
				MaxRetries:             1,
			},
			synthesis: SynthesisConfig{
				Strategy:           StrategyAdversarial,
				MinConfidence:      0.73,
				MaxFindings:        6,
				IncludeRawOutputs:  true,
				ConflictResolution: "majority",
				IncludeExplanation: true,
				MaxSynthesisTokens: 2100,
			},
		},
		{
			name:      "explicit-zero",
			budget:    BudgetConfig{},
			synthesis: SynthesisConfig{Strategy: StrategyManual},
		},
	}
	for _, tc := range cases {
		if err := store.Save(&EnsembleSession{
			SessionName:       tc.name,
			Question:          "Preserve the effective run settings",
			Status:            EnsembleActive,
			SynthesisStrategy: tc.synthesis.Strategy,
			Budget:            &tc.budget,
			Synthesis:         &tc.synthesis,
		}); err != nil {
			t.Fatalf("save %s: %v", tc.name, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStateStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	fallbackBudget := DefaultBudgetConfig()
	fallbackSynthesis := DefaultSynthesisConfig()
	fallbackSynthesis.IncludeRawOutputs = true
	fallbackSynthesis.IncludeExplanation = true
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loaded, err := store.Load(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Budget == nil || loaded.Synthesis == nil {
				t.Fatal("configuration snapshots missing after reopen")
			}
			if got := loaded.EffectiveBudget(fallbackBudget); got != tc.budget {
				t.Fatalf("budget = %+v, want %+v", got, tc.budget)
			}
			if got := loaded.EffectiveSynthesis(fallbackSynthesis); got != tc.synthesis {
				t.Fatalf("synthesis = %+v, want %+v", got, tc.synthesis)
			}

			loaded.Status = EnsembleComplete
			loaded.SynthesisStrategy = StrategyCreative
			if err := store.Save(loaded); err != nil {
				t.Fatal(err)
			}
			reloaded, err := store.Load(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if got := reloaded.EffectiveBudget(fallbackBudget); got != tc.budget {
				t.Fatalf("status update changed budget: %+v", got)
			}
			wantSynthesis := tc.synthesis
			wantSynthesis.Strategy = StrategyCreative
			if got := reloaded.EffectiveSynthesis(fallbackSynthesis); got != wantSynthesis {
				t.Fatalf("strategy update lost settings: %+v, want %+v", got, wantSynthesis)
			}
		})
	}
}

func TestSessionStoreExecutionConfigLegacyAndCorruption(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "ensemble.db")
	seedEnsembleStateDB(t, dbPath)
	store, err := NewStateStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	raw := state.NewEnsembleStore(store.store)
	if err := raw.SaveEnsemble(&state.EnsembleSession{
		SessionName:       "legacy",
		Question:          "Created before configuration snapshots",
		Status:            "active",
		SynthesisStrategy: string(StrategyAdversarial),
	}); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Load("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Budget != nil || legacy.Synthesis != nil {
		t.Fatal("legacy session unexpectedly has configuration snapshots")
	}
	fallbackBudget := DefaultBudgetConfig()
	fallbackSynthesis := DefaultSynthesisConfig()
	if got := legacy.EffectiveBudget(fallbackBudget); got != fallbackBudget {
		t.Fatalf("legacy budget = %+v, want %+v", got, fallbackBudget)
	}
	fallbackSynthesis.Strategy = StrategyAdversarial
	if got := legacy.EffectiveSynthesis(DefaultSynthesisConfig()); got != fallbackSynthesis {
		t.Fatalf("legacy synthesis = %+v, want %+v", got, fallbackSynthesis)
	}

	cases := []struct {
		name      string
		budget    string
		synthesis string
		wantError string
	}{
		{name: "truncated-budget", budget: "{", wantError: "decode ensemble budget"},
		{name: "null-budget", budget: "null", wantError: "decode ensemble budget"},
		{name: "invalid-budget-type", budget: `{"max_total_tokens":"many"}`, wantError: "decode ensemble budget"},
		{name: "truncated-synthesis", synthesis: "{", wantError: "decode ensemble synthesis config"},
		{name: "null-synthesis", synthesis: "null", wantError: "decode ensemble synthesis config"},
		{name: "invalid-synthesis-type", synthesis: "[]", wantError: "decode ensemble synthesis config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := raw.SaveEnsemble(&state.EnsembleSession{
				SessionName:         tc.name,
				Question:            "Corrupt settings must not inherit defaults",
				Status:              "active",
				BudgetJSON:          tc.budget,
				SynthesisConfigJSON: tc.synthesis,
			}); err != nil {
				t.Fatal(err)
			}
			loaded, err := store.Load(tc.name)
			if err == nil || loaded != nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Load = (%+v, %v), want rejected configuration", loaded, err)
			}
		})
	}

	err = store.Save(&EnsembleSession{
		SessionName: "invalid-encoding",
		Question:    "Do not write a partial session",
		Status:      EnsembleActive,
		Synthesis: &SynthesisConfig{
			Strategy:      StrategyManual,
			MinConfidence: Confidence(math.NaN()),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "encode ensemble synthesis config") {
		t.Fatalf("Save invalid synthesis error = %v", err)
	}
	if _, err := store.Load("invalid-encoding"); !os.IsNotExist(err) {
		t.Fatalf("invalid configuration wrote a session: %v", err)
	}
}

// bd-egla3: ensemble state is keyed by the session name, so after a stop was
// refused because the session had been replaced, a second stop observed the
// replacement under the same name and stopped it. The first stop of an
// ensemble saved without a binding now records the session it observed; the
// binding survives a reopen of the store, a different session under the name
// is refused, and a new creation of the ensemble's session under the name
// (spawn, resume, rerun) rebinds it to the new session only.
func TestBindStopToSessionSurvivesReopenAndRefusesAReplacement(t *testing.T) {
	seedDefaultStateStoreHome(t)
	const name = "bound-ensemble"
	original := tmux.SessionLifetime{Name: name, ID: "$0", ServerPID: 4242, ServerStart: 1700000000, SocketPath: "/tmp/tmux-501/default"}
	// A restarted server reuses the name and the session ID.
	replacement := original
	replacement.ServerPID, replacement.ServerStart = 5151, 1700000600

	spawn := func() *EnsembleSession {
		t.Helper()
		state := &EnsembleSession{SessionName: name, Question: "Which session is ours?", Status: EnsembleActive, SynthesisStrategy: StrategyManual}
		if err := SaveSession(name, state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	reload := func() *EnsembleSession {
		t.Helper()
		CloseDefaultStateStore()
		state, err := LoadSession(name)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	spawn()
	first := reload()
	if first.StopBinding != nil {
		t.Fatalf("a fresh ensemble is already bound: %+v", first.StopBinding)
	}
	if err := BindStopToSession(name, first, original); err != nil {
		t.Fatalf("first stop could not bind: %v", err)
	}

	second := reload()
	if second.StopBinding == nil || *second.StopBinding != original {
		t.Fatalf("reopened binding = %+v, want %+v", second.StopBinding, original)
	}
	if err := BindStopToSession(name, second, original); err != nil {
		t.Fatalf("a retry against the same session was refused: %v", err)
	}
	err := BindStopToSession(name, second, replacement)
	if !errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(err.Error(), "server pid 4242") {
		t.Fatalf("stop of a replacement = %v, want a refusal naming the bound session", err)
	}
	if after := reload(); after.StopBinding == nil || *after.StopBinding != original || after.Status != EnsembleActive {
		t.Fatalf("a refused stop changed the durable state: %+v", after)
	}

	// Other writers load, change and save the state; the binding rides along.
	carried := reload()
	carried.Status = EnsembleStopped
	if err := SaveSession(name, carried); err != nil {
		t.Fatal(err)
	}
	if after := reload(); after.StopBinding == nil || *after.StopBinding != original {
		t.Fatalf("a load-modify-save dropped the binding: %+v", after.StopBinding)
	}

	// A new ensemble spawned under the name is a different run: saving its
	// fresh state leaves the binding alone, and creating its session binds
	// the ensemble to that session, never to the old one.
	spawn()
	if err := recordSessionCreationPending(name); err != nil {
		t.Fatal(err)
	}
	respawned := replacement
	respawned.ID = "$7"
	if err := recordCreatedSession(name, respawned); err != nil {
		t.Fatal(err)
	}
	if after := reload(); after.StopBinding == nil || *after.StopBinding != respawned {
		t.Fatalf("a new spawn under the name kept the old binding: %+v", after.StopBinding)
	}
	if err := BindStopToSession(name, reload(), original); !errors.Is(err, tmux.ErrSessionIdentityChanged) {
		t.Fatalf("stop of the previous run's session after a respawn = %v, want a refusal", err)
	}
	if err := BindStopToSession(name, reload(), respawned); err != nil {
		t.Fatalf("stop of the respawned session was refused: %v", err)
	}
}

// Review A2: the stop binding was checked against the caller's in-memory
// copy and then saved with the whole state, and every ordinary save wrote
// the binding too. A stop that loaded the state before its confirmation
// prompt could therefore bind a replacement after a concurrent stop had
// bound (and refused) it, and any stale writer could erase or rewrite a
// binding. The bind is now one conditional UPDATE, and saves never write it.
func TestBindStopToSessionIsACompareAndSetThatStaleWritersCannotUndo(t *testing.T) {
	seedDefaultStateStoreHome(t)
	const name = "bound-race"
	first := tmux.SessionLifetime{Name: name, ID: "$0", ServerPID: 100, ServerStart: 1700000000, SocketPath: "/tmp/tmux-501/default"}
	// A replacement on a restarted server reusing the name and session ID.
	second := first
	second.ServerPID, second.ServerStart = 200, 1700000600
	if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Which stop wins?", Status: EnsembleActive, SynthesisStrategy: StrategyManual}); err != nil {
		t.Fatal(err)
	}
	load := func() *EnsembleSession {
		t.Helper()
		state, err := LoadSession(name)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	durable := func() *tmux.SessionLifetime {
		t.Helper()
		CloseDefaultStateStore()
		return load().StopBinding
	}

	// Both stops load the unbound state, e.g. one before its prompt.
	interactive, robot := load(), load()
	if err := BindStopToSession(name, robot, first); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	if interactive.StopBinding != nil {
		t.Fatal("test setup: the stale copy already saw the binding")
	}
	err := BindStopToSession(name, interactive, second)
	if !errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(err.Error(), "server pid 100") {
		t.Fatalf("bind from a stale copy = %v, want a refusal naming the bound session", err)
	}
	if interactive.StopBinding == nil || *interactive.StopBinding != first {
		t.Fatalf("refused bind did not refresh the caller's copy: %+v", interactive.StopBinding)
	}
	if got := durable(); got == nil || *got != first {
		t.Fatalf("durable binding after a refused stale bind = %+v, want %+v", got, first)
	}

	// Stale whole-state saves: a copy loaded before the bind (as a spawn's or
	// a resume's local state is), and a copy carrying a binding that has
	// since been replaced.
	stale := &EnsembleSession{SessionName: name, Question: "Which stop wins?", Status: EnsembleStopped, SynthesisStrategy: StrategyManual}
	if err := SaveSession(name, stale); err != nil {
		t.Fatal(err)
	}
	if got := durable(); got == nil || *got != first {
		t.Fatalf("a save without a binding erased it: %+v", got)
	}
	stale.StopBinding = &second
	if err := SaveSession(name, stale); err != nil {
		t.Fatal(err)
	}
	if got := durable(); got == nil || *got != first {
		t.Fatalf("a save carrying another binding overwrote the stored one: %+v", got)
	}
	if after := load(); after.Status != EnsembleStopped {
		t.Fatalf("the rest of the stale save was not applied: %+v", after)
	}
}

// Review A1 and A3: a binding recorded when NTM creates the ensemble's
// session is what a stop is checked against. While the creation is pending,
// or after it failed, no session under the name is the ensemble's.
func TestCreatedSessionBindingGovernsEveryStop(t *testing.T) {
	seedDefaultStateStoreHome(t)
	const name = "created-binding"
	created := tmux.SessionLifetime{Name: name, ID: "$4", ServerPID: 300, ServerStart: 1700001000, SocketPath: "/tmp/tmux-501/default"}
	unrelated := created
	unrelated.ID = "$5"
	if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Whose session is this?", Status: EnsembleSpawning, SynthesisStrategy: StrategyManual}); err != nil {
		t.Fatal(err)
	}
	load := func() *EnsembleSession {
		t.Helper()
		CloseDefaultStateStore()
		state, err := LoadSession(name)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	if err := recordSessionCreationPending(name); err != nil {
		t.Fatal(err)
	}
	for _, observed := range []tmux.SessionLifetime{created, unrelated} {
		err := BindStopToSession(name, load(), observed)
		if !errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(err.Error(), "no record of the tmux session NTM created") {
			t.Fatalf("stop of %s while creation is pending = %v, want a refusal", observed.ID, err)
		}
	}

	if err := recordCreatedSession(name, created); err != nil {
		t.Fatal(err)
	}
	if err := BindStopToSession(name, load(), unrelated); !errors.Is(err, tmux.ErrSessionIdentityChanged) {
		t.Fatalf("first stop of unrelated work under the name = %v, want a refusal", err)
	}
	// A resume's load-modify-save of assignments keeps the binding.
	NewEnsembleManager().syncSessionAssignments(name, "Whose session is this?", StrategyManual,
		[]ModeAssignment{{ModeID: "deductive", PaneName: name + "__cc_1", AgentType: "cc", Status: AssignmentPending}})
	if err := BindStopToSession(name, load(), created); err != nil {
		t.Fatalf("stop of the session NTM created was refused: %v", err)
	}

	if err := recordCreatedSession("never-saved", created); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recording a session for an ensemble with no state = %v, want os.ErrNotExist", err)
	}
	if err := BindStopToSession("never-saved", &EnsembleSession{}, created); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("binding a stop for an ensemble with no state = %v, want os.ErrNotExist", err)
	}
}

// scriptedEnsembleTmux points m, and tmux.EnsureInstalled, at a stand-in tmux
// that appends each command line to the returned log and then runs cases, the
// body of a /bin/sh case statement on the subcommand ("$1").
func scriptedEnsembleTmux(t *testing.T, m *EnsembleManager, cases string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux requires a POSIX shell")
	}
	dir := t.TempDir()
	logPath, bin := filepath.Join(dir, "tmux.log"), filepath.Join(dir, "tmux")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + tmux.ShellQuote(logPath) + "\ncase \"$1\" in\n" + cases + "\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", bin)
	client := tmux.NewClient("")
	client.Binary = bin
	m.TmuxClient = client
	return logPath
}

// Review R2 E2-1: every creation of an ensemble's session first replaced the
// binding with the "creation pending" marker, and a creation that never ran
// left the marker behind. A resume or rerun whose has-session check failed
// transiently (SessionExists read the failure as "absent") attempted a
// creation that tmux refused, and the ensemble's own live session could never
// be stopped again. Now the existence check fails the run, and an ensemble's
// binding is replaced only by recording a session NTM created.
func TestFailedEnsembleSessionCreationKeepsTheEnsembleBound(t *testing.T) {
	const name = "kept-binding"
	bound := tmux.SessionLifetime{Name: name, ID: "$3", ServerPID: 4242, ServerStart: 1700000000, SocketPath: "/tmp/tmux-501/default"}
	other := bound
	other.ID = "$8"
	setup := func(t *testing.T) {
		t.Helper()
		seedDefaultStateStoreHome(t)
		if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Is the session still ours?", Status: EnsembleActive, SynthesisStrategy: StrategyManual}); err != nil {
			t.Fatal(err)
		}
		if err := recordCreatedSession(name, bound); err != nil {
			t.Fatal(err)
		}
	}
	stillBound := func(t *testing.T) {
		t.Helper()
		CloseDefaultStateStore()
		state, err := LoadSession(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := BindStopToSession(name, state, bound); err != nil {
			t.Fatalf("the ensemble's own session can no longer be stopped (binding %+v): %v", state.StopBinding, err)
		}
		if err := BindStopToSession(name, state, other); !errors.Is(err, tmux.ErrSessionIdentityChanged) {
			t.Fatalf("stop of another session under the name = %v, want a refusal", err)
		}
	}

	t.Run("the name is already held", func(t *testing.T) {
		setup(t)
		m := NewEnsembleManager()
		// has-session succeeds: the ensemble's session holds the name.
		logPath := scriptedEnsembleTmux(t, m, "  *) exit 0 ;;")
		orchestrator := swarm.NewSessionOrchestratorWithClient(m.TmuxClient)
		plan := &swarm.SwarmPlan{Sessions: []swarm.SessionSpec{{Name: name, AgentType: "ensemble", PaneCount: 1, Panes: []swarm.PaneSpec{{Index: 1, AgentType: "cc"}}}}}
		result, err := m.createEnsembleSession(context.Background(), orchestrator, plan)
		if err != nil || result == nil || len(result.Sessions) != 1 || result.Sessions[0].Created || result.Sessions[0].Error == nil {
			t.Fatalf("creation under a held name = %+v, %v; want a refused, never-attempted creation", result, err)
		}
		if calls, _ := os.ReadFile(logPath); strings.Contains(string(calls), "new-session") {
			t.Fatalf("a refused creation ran new-session:\n%s", calls)
		}
		stillBound(t)
	})

	t.Run("has-session fails", func(t *testing.T) {
		setup(t)
		m := NewEnsembleManager()
		logPath := scriptedEnsembleTmux(t, m, strings.Join([]string{
			"  has-session) echo 'server exited unexpectedly' >&2; exit 1 ;;",
			"  *) exit 0 ;;",
		}, "\n"))
		_, _, err := m.ensureSessionPanesForModes(context.Background(), name, t.TempDir(), "Is the session still ours?", StrategyManual, []string{"deductive"}, "cc")
		if err == nil || !strings.Contains(err.Error(), "server exited unexpectedly") {
			t.Fatalf("resume after a failed has-session = %v, want that failure", err)
		}
		if calls, _ := os.ReadFile(logPath); strings.Contains(string(calls), "new-session") || strings.Contains(string(calls), "split-window") {
			t.Fatalf("a failed existence check went on to create panes:\n%s", calls)
		}
		stillBound(t)
	})

	// Two creations under the name may overlap (spawn, resume and rerun run
	// in separate processes): one that starts after another recorded its
	// session must not unbind it.
	t.Run("another creation recorded its session first", func(t *testing.T) {
		setup(t)
		if err := recordSessionCreationPending(name); err != nil {
			t.Fatal(err)
		}
		stillBound(t)
	})
}

// Review R2 E2-4: a resume or rerun without saved state saves an "active"
// ensemble record before it creates the session, so the binding can be kept
// with it. A creation that fails must not leave that record claiming an
// active ensemble with no session.
func TestFailedRecoveredRunIsNotLeftActive(t *testing.T) {
	seedDefaultStateStoreHome(t)
	const name = "recovered-run"
	m := NewEnsembleManager()
	scriptedEnsembleTmux(t, m, strings.Join([]string{
		"  has-session) echo \"can't find session: " + name + "\" >&2; exit 1 ;;",
		"  new-session) echo 'server exited unexpectedly' >&2; exit 1 ;;",
		"  *) exit 0 ;;",
	}, "\n"))
	_, _, err := m.ensureSessionPanesForModes(context.Background(), name, t.TempDir(), "What failed?", StrategyManual, []string{"deductive"}, "cc")
	if err == nil {
		t.Fatal("a failed creation was reported as a success")
	}
	CloseDefaultStateStore()
	state, loadErr := LoadSession(name)
	if loadErr != nil {
		t.Fatalf("the recovered run's state was not saved: %v", loadErr)
	}
	if state.Status != EnsembleError || !strings.Contains(state.Error, "server exited unexpectedly") {
		t.Fatalf("failed recovered run left status %s (error %q), want error with the cause", state.Status, state.Error)
	}
}

// Review R2 E2-2: the session created for an ensemble was bound by name only
// after the whole creation (every pane split, the stagger, the layout), so a
// session killed or renamed and replaced by other work in that time was bound
// as the ensemble's, and its stops would act on that work. The binding is
// now the session new-session created, and a creation whose session no
// longer holds the name at the end fails without binding the ensemble to
// what does.
//
// bd-uco4p: the replacement also lands right after new-session returns, before
// the command that follows it, the window in which a separate observation of
// the name (display-message) saw the replacement and the ensemble was bound to
// it. The identity now comes from new-session itself (-P -F).
func TestEnsembleIsBoundToTheSessionNewSessionCreated(t *testing.T) {
	for _, tc := range []struct {
		name string
		// replaceAt is the command before which the created session is
		// renamed and other work takes its name; empty for no change.
		replaceAt string
	}{
		{name: "unchanged"},
		{name: "renamed and replaced while its panes are split", replaceAt: "split-window"},
		// new-session is followed directly by setting the history limit.
		{name: "renamed and replaced right after new-session", replaceAt: "history-limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDefaultStateStoreHome(t)
			const name = "created-lifetime"
			privateTmux := privateEnsembleTmux(t)
			q := tmux.ShellQuote

			trigger, hook := "", ""
			if tc.replaceAt != "" {
				trigger = tc.replaceAt
				hook = fmt.Sprintf("set -eu\n%s rename-session -t %s %s\n%s new-session -d -s %s /bin/sleep 600\n",
					q(privateTmux), q("="+name), q(name+"-renamed"), q(privateTmux), q(name))
			}
			race := testutil.NewTmuxRace(t, t.TempDir(), privateTmux, trigger, 1, hook)
			client := tmux.NewClient("")
			client.Binary = race.Binary
			m := NewEnsembleManager()
			m.TmuxClient = client
			orchestrator := swarm.NewSessionOrchestratorWithClient(client)
			orchestrator.StaggerDelay = 0
			project := t.TempDir()
			plan := &swarm.SwarmPlan{Sessions: []swarm.SessionSpec{{Name: name, AgentType: "ensemble", PaneCount: 2, Panes: []swarm.PaneSpec{
				{Index: 1, AgentType: "cc", Project: project},
				{Index: 2, AgentType: "cc", Project: project},
			}}}}
			if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Which session did NTM create?", Status: EnsembleSpawning, SynthesisStrategy: StrategyManual}); err != nil {
				t.Fatal(err)
			}

			_, createErr := m.createEnsembleSession(context.Background(), orchestrator, plan)
			holder, err := client.ObserveSessionLifetimeContext(context.Background(), name)
			if err != nil {
				t.Fatalf("observe what holds the name: %v", err)
			}
			CloseDefaultStateStore()
			state, err := LoadSession(name)
			if err != nil {
				t.Fatal(err)
			}

			if tc.replaceAt == "" {
				if createErr != nil {
					t.Fatalf("createEnsembleSession: %v", createErr)
				}
				if state.StopBinding == nil || *state.StopBinding != holder {
					t.Fatalf("binding %+v, want the created session %+v", state.StopBinding, holder)
				}
				if err := BindStopToSession(name, state, holder); err != nil {
					t.Fatalf("stop of the created session was refused: %v", err)
				}
				return
			}

			if ran, hookLog := race.HookRan(); !ran {
				t.Fatalf("the replacement never ran (hook log %q):\n%s", hookLog, race.CallLog(t))
			}
			out, err := exec.Command(privateTmux, "display-message", "-p", "-t", "="+name+"-renamed:", "#{session_id}").CombinedOutput()
			if err != nil {
				t.Fatalf("find the renamed session: %v: %s", err, out)
			}
			createdID := strings.TrimSpace(string(out))
			if state.StopBinding != nil && *state.StopBinding == holder {
				t.Fatalf("the ensemble was bound to the replacement %+v, not to the session it created (%s)", holder, createdID)
			}
			if err := BindStopToSession(name, state, holder); !errors.Is(err, tmux.ErrSessionIdentityChanged) {
				t.Fatalf("stop of the replacement under the name = %v, want a refusal", err)
			}
			if createErr == nil || !errors.Is(createErr, tmux.ErrSessionIdentityChanged) || !strings.Contains(createErr.Error(), createdID) {
				t.Fatalf("creation whose session %s was replaced = %v, want a refusal naming it", createdID, createErr)
			}
		})
	}
}

// bd-7z9gi / S1-F4: a rerun invalidated the run's saved synthesis and marked
// the run active before it checked the session it would add its pane to, so a
// refused rerun (other work holds the ensemble's name) lost the synthesis and
// left the run "active" with nothing running; a rerun that failed later did
// the same. ResumeRun marked a refused resume as failed. Now both check the
// session before changing anything saved; a rerun that fails after that marks
// the run error, as ResumeRun does, and the synthesis is invalidated only
// when the mode's output is replaced.
//
// The split-window that would add the pane is failed by the race hook, so no
// agent is launched into the private server.
func TestRefusedOrFailedRerunLeavesTheRunConsistent(t *testing.T) {
	for _, tc := range []struct {
		name string
		// binding is "ended" (the ensemble's session ended and other work
		// took the name) or "holder" (the ensemble's session holds it).
		binding string
		resume  bool
		// wantStatus is the run's status afterwards; it was complete.
		wantStatus EnsembleStatus
		wantErr    string
	}{
		{name: "rerun refused: another session holds the name", binding: "ended", wantStatus: EnsembleComplete, wantErr: "is bound to tmux session"},
		{name: "resume refused: another session holds the name", binding: "ended", resume: true, wantStatus: EnsembleComplete, wantErr: "is bound to tmux session"},
		{name: "rerun fails adding its pane", binding: "holder", wantStatus: EnsembleError, wantErr: "split pane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDefaultStateStoreHome(t)
			const name = "rerun-bound"
			const runID = "rerun-bound-run"
			const question = "Is the rerun's state kept?"
			privateTmux := privateEnsembleTmux(t)
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(privateTmux, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			direct := tmux.NewClient("")
			direct.Binary = privateTmux
			observe := func() tmux.SessionLifetime {
				t.Helper()
				lifetime, err := direct.ObserveSessionLifetimeContext(context.Background(), name)
				if err != nil {
					t.Fatalf("observe what holds %q: %v", name, err)
				}
				return lifetime
			}
			if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: question, Status: EnsembleComplete, SynthesisStrategy: StrategyManual}); err != nil {
				t.Fatal(err)
			}
			if tc.binding == "ended" {
				run("new-session", "-d", "-s", name, "/bin/sleep", "600")
				run("set-option", "-s", "exit-empty", "off")
				if err := recordCreatedSession(name, observe()); err != nil {
					t.Fatal(err)
				}
				run("kill-session", "-t", "="+name)
			}
			run("new-session", "-d", "-s", name, "/bin/sleep", "600")
			run("set-option", "-s", "exit-empty", "off")
			holder := observe()
			if tc.binding == "holder" {
				if err := recordCreatedSession(name, holder); err != nil {
					t.Fatal(err)
				}
			}
			holderPanes := run("list-panes", "-s", "-t", "="+name, "-F", "#{pane_id} #{pane_pid}")
			CloseDefaultStateStore()

			// A completed run with a saved synthesis and context pack.
			store, err := NewCheckpointStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := store.SaveMetadata(CheckpointMetadata{SessionName: name, Question: question, RunID: runID, Status: EnsembleComplete,
				CreatedAt: now, UpdatedAt: now, CompletedIDs: []string{"deductive"}, PendingIDs: []string{}, TotalModes: 1}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveCheckpoint(runID, ModeCheckpoint{ModeID: "deductive", Status: string(AssignmentDone), CapturedAt: now,
				Output: &ModeOutput{ModeID: "deductive", Thesis: "The first answer.", GeneratedAt: now}}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveSynthesisReport(runID, &SynthesisReport{GeneratedAt: now, Strategy: string(StrategyManual), ConsolidatedThesis: "The saved synthesis."}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveContextPack(runID, &ContextPack{Hash: "saved-context", GeneratedAt: now}); err != nil {
				t.Fatal(err)
			}

			race := testutil.NewTmuxRace(t, t.TempDir(), privateTmux, "split-window", 1, "echo split-failed-by-test\nexit 1\n")
			client := tmux.NewClient("")
			client.Binary = race.Binary
			m := NewEnsembleManager()
			m.TmuxClient = client
			if tc.resume {
				_, err = m.ResumeRun(context.Background(), store, runID, ResumeOptions{ProjectDir: t.TempDir(), AgentType: "cc", CollectTimeout: time.Second})
			} else {
				_, err = m.RerunMode(context.Background(), store, runID, "deductive", RerunModeOptions{ProjectDir: t.TempDir(), AgentType: "cc", CollectTimeout: time.Second})
			}
			calls := race.CallLog(t)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("run = %v, want an error naming %q:\n%s", err, tc.wantErr, calls)
			}
			if tc.binding == "ended" && strings.Contains(calls, "split-window") {
				t.Fatalf("a refused run added a pane to unrelated work:\n%s", calls)
			}
			if tc.binding == "holder" && !strings.Contains(calls, "split-window") {
				t.Fatalf("the rerun never tried to add its pane:\n%s", calls)
			}

			meta, err := store.LoadMetadata(runID)
			if err != nil {
				t.Fatal(err)
			}
			if meta.Status != tc.wantStatus {
				t.Errorf("run status after %s = %s, want %s", tc.name, meta.Status, tc.wantStatus)
			}
			report, err := store.LoadSynthesisReport(runID)
			if err != nil || report == nil || report.ConsolidatedThesis != "The saved synthesis." {
				t.Fatalf("the saved synthesis was lost: %+v, %v", report, err)
			}
			if now := run("list-panes", "-s", "-t", "="+name, "-F", "#{pane_id} #{pane_pid}"); observe() != holder || now != holderPanes {
				t.Fatalf("the session under the name changed: panes now %q, were %q", now, holderPanes)
			}
		})
	}
}

// privateEnsembleTmux returns a tmux wrapper for a private server: every
// command through it, race hooks' included, goes to its socket, and no user
// tmux.conf is read. Its pane shells get a home of their own, removed
// best-effort: a shell still exiting after kill-server may write its history
// there.
func privateEnsembleTmux(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux test requires a POSIX shell")
	}
	realTmux := tmux.BinaryPath()
	if _, err := exec.LookPath(realTmux); err != nil {
		t.Skip("tmux not installed")
	}
	socket := filepath.Join(testutil.ShortTmuxTempDir(t), "s")
	paneHome, err := os.MkdirTemp("", "ntm-ensemble-pane-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(paneHome) })
	privateTmux := filepath.Join(t.TempDir(), "tmux-private")
	q := tmux.ShellQuote
	wrapper := fmt.Sprintf("#!/bin/sh\nexec env HOME=%s SHELL=/bin/sh %s -f /dev/null -S %s \"$@\"\n", q(paneHome), q(realTmux), q(socket))
	if err := os.WriteFile(privateTmux, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command(privateTmux, "kill-server").Run() })
	return privateTmux
}

// bd-uco4p: when the ensemble's session name was already held, resume and
// rerun added the ensemble's panes to whatever held it, without checking the
// stop binding: after the ensemble's own session ended, unrelated work that
// took the name had its window resized and the ensemble's agents launched
// into it. Panes are now added only to the session the ensemble is bound to;
// anything else under the name is refused, untouched, with an error naming
// both sessions. An ensemble with no binding (saved before bindings were
// recorded) keeps the old behaviour.
//
// The split-window that adds a pane is failed by the race hook in every case,
// so no agent is ever launched into the private server: a logged split-window
// is the proof that panes were being added, and its failure ends the run.
//
// No-Claim: a session that replaces the bound one between the check and the
// split (or between two panes of one run) is not exercised; each pane is
// checked again before it is added, which narrows but does not close that
// window.
func TestResumeAddsPanesOnlyToTheSessionTheEnsembleIsBoundTo(t *testing.T) {
	for _, tc := range []struct {
		name string
		// binding is what the ensemble is bound to when unrelated work holds
		// its name: "ended", a session NTM created for it that has since
		// ended; "pending", none, because NTM's creation of its session did
		// not finish; "holder", the session holding the name; "none", no
		// binding at all (legacy state).
		binding    string
		wantRefuse string
	}{
		{name: "the ensemble's session ended and other work took the name", binding: "ended", wantRefuse: "is bound to tmux session"},
		{name: "the ensemble's session was never recorded", binding: "pending", wantRefuse: "no record of the tmux session NTM created"},
		{name: "the ensemble's own session holds the name", binding: "holder"},
		{name: "legacy state without a binding", binding: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDefaultStateStoreHome(t)
			const name = "resume-bound"
			privateTmux := privateEnsembleTmux(t)
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(privateTmux, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			direct := tmux.NewClient("")
			direct.Binary = privateTmux
			observe := func() tmux.SessionLifetime {
				t.Helper()
				lifetime, err := direct.ObserveSessionLifetimeContext(context.Background(), name)
				if err != nil {
					t.Fatalf("observe what holds %q: %v", name, err)
				}
				return lifetime
			}
			if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Whose session is this?", Status: EnsembleActive, SynthesisStrategy: StrategyManual}); err != nil {
				t.Fatal(err)
			}

			var ended tmux.SessionLifetime
			switch tc.binding {
			case "ended":
				run("new-session", "-d", "-s", name, "/bin/sleep", "600")
				run("set-option", "-s", "exit-empty", "off")
				ended = observe()
				if err := recordCreatedSession(name, ended); err != nil {
					t.Fatal(err)
				}
				run("kill-session", "-t", "="+name)
			case "pending":
				if err := recordSessionCreationPending(name); err != nil {
					t.Fatal(err)
				}
			}
			run("new-session", "-d", "-s", name, "/bin/sleep", "600")
			run("set-option", "-s", "exit-empty", "off")
			holder := observe()
			panesOf := func() string {
				t.Helper()
				return run("list-panes", "-s", "-t", "="+name, "-F", "#{pane_id} #{pane_pid}")
			}
			holderPanes := panesOf()
			if tc.binding == "holder" {
				if err := recordCreatedSession(name, holder); err != nil {
					t.Fatal(err)
				}
			}
			CloseDefaultStateStore()
			before, err := LoadSession(name)
			if err != nil {
				t.Fatal(err)
			}

			race := testutil.NewTmuxRace(t, t.TempDir(), privateTmux, "split-window", 1, "echo split-failed-by-test\nexit 1\n")
			client := tmux.NewClient("")
			client.Binary = race.Binary
			m := NewEnsembleManager()
			m.TmuxClient = client
			_, _, err = m.ensureSessionPanesForModes(context.Background(), name, t.TempDir(), "Whose session is this?", StrategyManual, []string{"deductive"}, "cc")
			calls := race.CallLog(t)

			if tc.wantRefuse == "" {
				if errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(calls, "split-window") {
					t.Fatalf("adding panes to %s session = %v; want them added (a split-window):\n%s", tc.binding, err, calls)
				}
				// A failing hook leaves no "fired" mark, only its log.
				if _, hookLog := race.HookRan(); !strings.Contains(hookLog, "split-failed-by-test") || err == nil {
					t.Fatalf("the failed split did not end the run: %v (hook log %q)", err, hookLog)
				}
			} else {
				if !errors.Is(err, tmux.ErrSessionIdentityChanged) || !strings.Contains(err.Error(), tc.wantRefuse) ||
					!strings.Contains(err.Error(), holder.ID) || (tc.binding == "ended" && !strings.Contains(err.Error(), ended.ID)) {
					t.Fatalf("adding panes to unrelated work under the name = %v; want a refusal naming the bound session %q and the holder %s", err, ended.ID, holder.ID)
				}
				for _, verb := range []string{"split-window", "resize-window", "set-option -p", "send-keys"} {
					if strings.Contains(calls, verb) {
						t.Fatalf("a refused resume ran %s against unrelated work:\n%s", verb, calls)
					}
				}
			}
			if now := panesOf(); observe() != holder || now != holderPanes {
				t.Fatalf("the session under the name changed: panes now %q, were %q", now, holderPanes)
			}
			CloseDefaultStateStore()
			after, err := LoadSession(name)
			if err != nil {
				t.Fatal(err)
			}
			if (before.StopBinding == nil) != (after.StopBinding == nil) || (after.StopBinding != nil && *after.StopBinding != *before.StopBinding) || after.Status != before.Status {
				t.Fatalf("adding panes changed the ensemble's binding or status: %+v -> %+v", before, after)
			}
		})
	}
}

// takeOverEnsembleName prepares the race of the bd-uinsg tests on the private
// tmux server behind privateTmux. Immediately before the nth command
// containing trigger, the ensemble's session is renamed from name to
// name+"-renamed" and other work is created under the name: its one pane is
// an idle shell titled title with the ensemble's agent type, which is what
// another ensemble run under the same name holds. send-keys always fails, so
// no agent command is typed anywhere. With remote, every command goes through
// an ssh stand-in that runs it on this host, against the same server, and
// sshCalls logs them. NTM_TMUX_BINARY is the race passthrough too, so a
// default-client step reaches the same server.
func takeOverEnsembleName(t *testing.T, privateTmux, name, title, trigger string, nth int, remote bool) (client *tmux.Client, race testutil.TmuxRace, sshCalls string) {
	t.Helper()
	q := tmux.ShellQuote
	takeover := fmt.Sprintf("set -eu\nT=%s\n\"$T\" rename-session -t %s %s\n\"$T\" new-session -d -s %s\n"+
		"\"$T\" select-pane -t %s -T %s\n\"$T\" set-option -p -t %s allow-set-title off\n\"$T\" set-option -p -t %s %s %s\n",
		q(privateTmux), q("="+name), q(name+"-renamed"), q(name),
		q("="+name+":"), q(title), q("="+name+":"), q("="+name+":"), tmux.PaneAgentTypeOption, q(string(tmux.ParsePaneAgentTypeOption("cc"))))
	noLaunch := filepath.Join(t.TempDir(), "tmux-no-send-keys")
	refuse := "#!/bin/sh\n[ \"$1\" = send-keys ] && { echo 'send-keys refused by the test' >&2; exit 1; }\nexec " + q(privateTmux) + " \"$@\"\n"
	if err := os.WriteFile(noLaunch, []byte(refuse), 0o700); err != nil {
		t.Fatal(err)
	}
	race = testutil.NewTmuxRace(t, t.TempDir(), noLaunch, trigger, nth, takeover)
	t.Setenv("NTM_TMUX_BINARY", race.Binary)
	client = tmux.NewClient("")
	client.Binary = race.Binary
	if remote {
		// ssh -- HOST COMMAND runs COMMAND here, as the remote host's shell
		// would; its tmux is the race passthrough, first on PATH.
		bin := t.TempDir()
		sshCalls = filepath.Join(bin, "ssh.calls")
		for file, script := range map[string]string{
			"tmux": "#!/bin/sh\nexec " + q(race.Binary) + " \"$@\"\n",
			"ssh":  "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + q(sshCalls) + "\n[ \"$1\" = -- ] && shift\nshift\nexec /bin/sh -c \"$1\"\n",
		} {
			if err := os.WriteFile(filepath.Join(bin, file), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		client = tmux.NewClient("ensemble-host.invalid")
	}
	return client, race, sshCalls
}

// checkEnsembleNameTakeover fails t unless the work that took name over, its
// one pane titled title, received nothing (no logged command named one of its
// panes, it holds only that pane, its window kept its size) and the agent
// launch was attempted in a pane of the ensemble's session, now under
// name+"-renamed". It returns the panes of the ensemble's session.
func checkEnsembleNameTakeover(t *testing.T, privateTmux, name, title, calls string) (ensemblePanes []string) {
	t.Helper()
	list := func(session, format string) []string {
		t.Helper()
		out, err := exec.Command(privateTmux, "list-panes", "-s", "-t", "="+session, "-F", format).CombinedOutput()
		if err != nil {
			t.Fatalf("list panes of %s: %v: %s", session, err, out)
		}
		return strings.Split(strings.TrimSpace(string(out)), "\n")
	}
	replacement := list(name, "#{pane_id}")
	ensemblePanes = list(name+"-renamed", "#{pane_id}")
	launchedInEnsemble := false
	for _, line := range strings.Split(calls, "\n") {
		fields := strings.Fields(line)
		for _, field := range fields {
			if slices.Contains(replacement, field) {
				t.Fatalf("the work now under %q (panes %v) was addressed: %q\n%s", name, replacement, line, calls)
			}
		}
		if len(fields) > 2 && fields[0] == "send-keys" && fields[1] == "-t" && slices.Contains(ensemblePanes, fields[2]) {
			launchedInEnsemble = true
		}
	}
	if len(replacement) != 1 {
		t.Fatalf("the work now under %q received panes: %v\n%s", name, replacement, calls)
	}
	if titles := list(name, "#{pane_title}"); titles[0] != title {
		t.Fatalf("the work now under %q does not hold a pane titled %q (titles %v); the takeover is not the one under test", name, title, titles)
	}
	if size := list(name, "#{window_width}x#{window_height}"); size[0] == "240x80" {
		t.Fatalf("the work now under %q was resized to %s:\n%s", name, size[0], calls)
	}
	if !launchedInEnsemble {
		t.Fatalf("no agent launch was attempted in the ensemble's session (panes %v):\n%s", ensemblePanes, calls)
	}
	return ensemblePanes
}

// bd-uinsg: once NTM had created the ensemble's session, or found the
// session the ensemble is bound to under its name, ensureSessionPanesForModes
// still resized the window, listed the panes, launched the agents and (on
// resume or rerun) split new panes by the session's name. Work that took the
// name in between (the ensemble's session renamed away and another created
// under the name, holding a pane with the ensemble's title, as another
// ensemble run would) had its window resized, received the ensemble's pane,
// had the ensemble's agent launched into its own pane, or had its panes
// returned as the ensemble's targets. Every step now addresses the ensemble's
// session by its ID, so the launch goes to the ensemble's own pane, and a run
// whose session no longer holds the name fails instead of returning another
// session's panes. The takeover lands just before the named command, after
// the last check of the binding. Each case also runs through the SSH
// transport, where the session ID must survive the remote shell.
//
// No-Claim: a session ID names one session only within one tmux server; a
// server restarted on the same socket between the check and the launch is
// not exercised.
func TestEnsembleSetupAddressesItsSessionByID(t *testing.T) {
	for _, tc := range []struct {
		name string
		// bound: the ensemble's session already holds the name and the
		// ensemble is bound to it (resume or rerun); otherwise NTM creates it.
		bound     bool
		replaceAt string
		remote    bool
	}{
		{name: "the session NTM created", replaceAt: "resize-window"},
		{name: "the session the ensemble is bound to", bound: true, replaceAt: "split-window"},
		{name: "the session NTM created, over ssh", replaceAt: "resize-window", remote: true},
		{name: "the session the ensemble is bound to, over ssh", bound: true, replaceAt: "split-window", remote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDefaultStateStoreHome(t)
			const name = "setup-by-id"
			renamed := name + "-renamed"
			privateTmux := privateEnsembleTmux(t)
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(privateTmux, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			if tc.bound {
				if err := SaveSession(name, &EnsembleSession{SessionName: name, Question: "Which session is the ensemble's?", Status: EnsembleActive, SynthesisStrategy: StrategyManual}); err != nil {
					t.Fatal(err)
				}
				run("new-session", "-d", "-s", name, "/bin/sleep", "600")
				direct := tmux.NewClient("")
				direct.Binary = privateTmux
				bound, err := direct.ObserveSessionLifetimeContext(context.Background(), name)
				if err != nil {
					t.Fatal(err)
				}
				if err := recordCreatedSession(name, bound); err != nil {
					t.Fatal(err)
				}
			}

			// The mode's pane is the first of a created session, the second of
			// a bound one (after the session's own pane).
			title := tmux.FormatPaneName(name, "cc", 1, "")
			if tc.bound {
				title = tmux.FormatPaneName(name, "cc", 2, "")
			}
			client, race, sshCalls := takeOverEnsembleName(t, privateTmux, name, title, tc.replaceAt, 1, tc.remote)
			m := NewEnsembleManager()
			m.TmuxClient = client
			_, targets, err := m.ensureSessionPanesForModes(context.Background(), name, t.TempDir(), "Which session is the ensemble's?", StrategyManual, []string{"deductive"}, "cc")
			calls := race.CallLog(t)
			if ran, hookLog := race.HookRan(); !ran {
				t.Fatalf("the replacement never ran (hook log %q):\n%s", hookLog, calls)
			}

			ensemblePanes := checkEnsembleNameTakeover(t, privateTmux, name, title, calls)
			if size := run("display-message", "-p", "-t", "="+renamed+":", "#{window_width}x#{window_height}"); size != "240x80" {
				t.Fatalf("the ensemble's session was not resized (%s):\n%s", size, calls)
			}
			if tc.bound {
				titles := run("list-panes", "-s", "-t", "="+renamed, "-F", "#{pane_title}")
				if !slices.Contains(strings.Split(titles, "\n"), title) {
					t.Fatalf("the ensemble's session did not receive the mode's pane %q (titles %q):\n%s", title, titles, calls)
				}
			}
			for target, paneID := range targets {
				if !slices.Contains(ensemblePanes, paneID) {
					t.Fatalf("target %s is pane %s, not one of the ensemble's %v:\n%s", target, paneID, ensemblePanes, calls)
				}
			}
			if err == nil || targets != nil {
				t.Fatalf("setup whose session lost its name = %v (targets %v), want a failure:\n%s", err, targets, calls)
			}
			if !tc.bound && !errors.Is(err, tmux.ErrSessionIdentityChanged) {
				t.Fatalf("setup of a created session that lost its name = %v, want tmux.ErrSessionIdentityChanged", err)
			}
			// The launch into the ensemble's own pane is what failed: the
			// test's send-keys always fails.
			if tc.bound && !strings.Contains(err.Error(), "launch agent in pane "+strconv.Quote(title)) {
				t.Fatalf("setup of a bound session that lost its name failed before its launch: %v", err)
			}
			if tc.remote {
				if transported, err := os.ReadFile(sshCalls); err != nil || !strings.Contains(string(transported), "resize-window") || !strings.Contains(string(transported), "send-keys") {
					t.Fatalf("the setup did not run over ssh: %q, %v", transported, err)
				}
			}
		})
	}
}

// bd-uinsg: after createEnsembleSession bound the ensemble to the session
// new-session created, SpawnEnsemble listed its panes and launched its agents
// by the session's name, and the launcher resolved the session's window with
// the default tmux client rather than the manager's. Work that took the name
// in between, holding a pane with the ensemble's title as another ensemble run
// under the name would, had the ensemble's agent launched into that pane. The
// panes are now listed, and the agents launched, in the created session by its
// ID, with the manager's client. The takeover lands just before the launcher
// resolves the session's window, after the panes were listed (the first
// list-windows is the creation's layout); send-keys always fails, so nothing
// is typed and the spawn ends with that launch failure. It also runs through
// the SSH transport.
func TestSpawnEnsembleLaunchesOnlyIntoTheSessionItCreated(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%t", remote), func(t *testing.T) {
			seedDefaultStateStoreHome(t)
			const name = "spawn-by-id"
			privateTmux := privateEnsembleTmux(t)
			title := tmux.FormatPaneName(name, "cc", 1, "")
			// Creating two panes runs list-windows twice (the split and the
			// layout); the third is the launcher's.
			client, race, sshCalls := takeOverEnsembleName(t, privateTmux, name, title, "list-windows", 3, remote)
			m := NewEnsembleManager()
			m.TmuxClient = client
			m.Catalog = testModeCatalog(t)
			m.Registry = NewEnsembleRegistry(nil, m.Catalog)
			_, err := m.SpawnEnsemble(context.Background(), &EnsembleConfig{
				SessionName: name,
				Question:    "Which session did NTM create?",
				Modes:       []string{"deductive", "abductive"},
				ProjectDir:  t.TempDir(),
				SkipInject:  true,
			})
			if _, statErr := os.Stat(race.Calls); statErr != nil {
				t.Fatalf("spawn ran no tmux command: %v", err)
			}
			calls := race.CallLog(t)
			if ran, hookLog := race.HookRan(); !ran {
				t.Fatalf("the replacement never ran (hook log %q); spawn = %v:\n%s", hookLog, err, calls)
			}

			checkEnsembleNameTakeover(t, privateTmux, name, title, calls)
			if err == nil || !strings.Contains(err.Error(), "launch ensemble agents") {
				t.Fatalf("spawn = %v, want the failure of its launch into its own pane (the test's send-keys always fails)", err)
			}
			if remote {
				if transported, err := os.ReadFile(sshCalls); err != nil || !strings.Contains(string(transported), "send-keys") {
					t.Fatalf("the spawn did not run over ssh: %q, %v", transported, err)
				}
			}
		})
	}
}
