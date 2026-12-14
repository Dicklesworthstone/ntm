package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/auth"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/quota"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/spf13/cobra"
)

// Exercise the public command against the actual rotation engine and recording
// tmux transport. The default coordinator policy requires manual confirmation;
// successful JSON must correspond to a submitted operation, not dequeuing it.
func TestContextConfirmCommandExecutesPersistedChoice(t *testing.T) {
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	// Each mode runs in its own isolated child process so server-wide probes
	// and package-global state never collide while every subtest runs in
	// parallel across cores.
	runSingleMode := func(t *testing.T, mode string, parallel bool, sharedRoot string, idx int) {
		t.Helper()
		recovery := strings.HasPrefix(mode, "recover-")
		const transcriptSessionID = "confirm-session"
		sourcePID := 123
		var root, stageDir, workDir, session, agentID, oldPane, newPane, oldNumStr, newNumStr, pendingPath string
		if !parallel {
			root = t.TempDir()
			stageDir = root
			workDir = filepath.Join(root, "project")
			session = "demo"
			oldNumStr, newNumStr = "1", "99"
			oldPane, newPane = "%1", "%99"
			agentID = "demo__cc_1"
			pendingPath = filepath.Join(root, "pending.jsonl")
		} else {
			root = filepath.Join(sharedRoot, "cases", mode)
			stageDir = filepath.Join(sharedRoot, "staging-"+mode)
			workDir = filepath.Join(root, "project")
			session = "demo-" + mode
			oldNum := 10 + 2*idx
			newNum := 11 + 2*idx
			oldNumStr, newNumStr = strconv.Itoa(oldNum), strconv.Itoa(newNum)
			oldPane, newPane = "%"+oldNumStr, "%"+newNumStr
			agentID = session + "__cc_1"
			pendingPath = filepath.Join(root, "pending.jsonl")
		}
		if err := os.MkdirAll(filepath.Join(stageDir, "project"), 0700); err != nil {
			t.Fatal(err)
		}
		effectiveMode := mode
		if recovery {
			// Submission happened, but the transport lost its acknowledgement.
			// Recovery must use the original execution without resending work.
			effectiveMode = "handoff-unknown"
		}
		transcript := filepath.Join(os.Getenv("HOME"), ".claude", "projects", ctxmon.MungeProjectPath(workDir), transcriptSessionID+".jsonl")
		if !parallel {
			t.Setenv("HOME", root)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
			t.Setenv("NTM_CONFIRM_ROOT", root)
			t.Setenv("NTM_CONFIRM_WORKDIR", workDir)
			t.Setenv("NTM_CONFIRM_MODE", effectiveMode)
			stub := filepath.Join(root, "tmux")
			if err := os.WriteFile(stub, []byte(contextConfirmTmuxFixture), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", stub)
			transcript = filepath.Join(root, ".claude", "projects", ctxmon.MungeProjectPath(workDir), transcriptSessionID+".jsonl")
			if mode == "compact" {
				// The source pane was launched with a persona, recorded the
				// way spawn records it: the pane-bound launch specification.
				t.Setenv("NTM_CONFIRM_LAUNCH_RECORD", encodeConfirmLaunchRecord(t, "%1", tmux.AgentLaunchSpec{
					Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude, Command: "claude",
					Model: "claude-opus-4", Persona: confirmCompactPersona,
				}))
			}
		}
		if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
			t.Fatal(err)
		}
		// Provider accounting timestamps establish freshness; file mtimes
		// alone must not make old token usage authorize compaction.
		past := time.Now().Add(-time.Second)
		baseline := `{"sessionId":"` + transcriptSessionID + `","timestamp":"` + past.UTC().Format(time.RFC3339Nano) + `","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":150000}}}`
		if err := os.WriteFile(transcript, []byte(baseline+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(transcript, past, past); err != nil {
			t.Fatal(err)
		}
		compactedLine := `{"sessionId":"` + transcriptSessionID + `","timestamp":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","type":"assistant","message":{"model":"claude-opus-4","usage":{"input_tokens":30000}}}`
		if mode == "compact" {
			sourcePID = startConfirmClaudeSession(t, root, workDir, transcriptSessionID)
			usage, ok := ctxmon.ProcessTranscriptUsage(t.Context(), "cc", sourcePID)
			if !ok || usage.Path != transcript || usage.ProviderSessionID != transcriptSessionID || usage.Tokens != 150000 {
				t.Fatalf("compaction fixture has no exact native baseline: %+v", usage)
			}
		}
		writeCaseFile := func(name, content string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if !parallel {
			t.Setenv("NTM_CONFIRM_SOURCE_PID", strconv.Itoa(sourcePID))
			t.Setenv("NTM_CONFIRM_TRANSCRIPT", transcript)
			t.Setenv("NTM_CONFIRM_COMPACTED_LINE", compactedLine)
			oldCfg, oldJSON, oldClient := cfg, jsonOutput, tmux.DefaultClient
			oldStore, oldHistory := ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore
			oldRotDelay := ctxmon.MaxRotationDelay
			fastClient := tmux.NewClient("")
			fastClient.MaxSendDelay = 1 * time.Millisecond
			cfg, jsonOutput, tmux.DefaultClient = config.Default(), true, fastClient
			ctxmon.MaxRotationDelay = 1 * time.Millisecond
			if cfg.Rotation.AutoConfirm {
				t.Fatal("fixture must exercise manual confirmation with default auto-confirm disabled")
			}
			if !cfg.ContextRotation.TryCompactFirst {
				t.Fatal("fixture must preserve the default automatic compaction preference")
			}
			if mode == "compact" {
				// The pending request (75%) is due under this threshold, so
				// the compaction to 15% averts it. Under the default 95% it
				// was never due and compaction averts nothing.
				cfg.ContextRotation.RotateThreshold = 0.70
			}
			ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(pendingPath)
			ctxmon.DefaultRotationHistoryStore = ctxmon.NewRotationHistoryStore()
			t.Cleanup(func() {
				cfg, jsonOutput, tmux.DefaultClient = oldCfg, oldJSON, oldClient
				ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore = oldStore, oldHistory
				ctxmon.MaxRotationDelay = oldRotDelay
			})
		} else {
			for name, val := range map[string]string{
				"mode":       effectiveMode,
				"workdir":    workDir,
				"session":    session,
				"agent_id":   agentID,
				"oldnum":     oldNumStr,
				"newnum":     newNumStr,
				"source-pid": strconv.Itoa(sourcePID),
				"transcript": transcript,
				"compacted":  compactedLine,
			} {
				if err := os.WriteFile(filepath.Join(stageDir, name), []byte(val+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Publish by-target entries atomically before atomically renaming the
			// fully populated case directory into cases/<mode>.
			for _, key := range []string{session, oldPane, newPane} {
				tmpTarget := filepath.Join(sharedRoot, "by-target-tmp-"+mode+"-"+key)
				if err := os.WriteFile(tmpTarget, []byte(root+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmpTarget, filepath.Join(sharedRoot, "by-target", key)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(stageDir, root); err != nil {
				t.Fatal(err)
			}
		}
		caseStore := ctxmon.DefaultPendingRotationStore
		if parallel {
			caseStore = ctxmon.NewPendingRotationStoreWithPath(pendingPath)
		}
		withCaseStore := func(ctx context.Context) context.Context {
			if !parallel {
				return ctx
			}
			return context.WithValue(ctx, ctxmon.PendingRotationStoreContextKey{}, caseStore)
		}
		pending := &ctxmon.PendingRotation{AgentID: agentID, SessionName: session, PaneID: oldPane, PanePID: sourcePID, PaneType: "cc", WorkDir: workDir, ContextPercent: 75, CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour)}
		if err := caseStore.Add(pending); err != nil {
			t.Fatal(err)
		}
		tracked := mode == "rotate-assigned" || mode == "rotate-unregistered" || mode == "manifest-race" || mode == "handoff-unknown" || recovery
		registered := tracked && mode != "rotate-unregistered"
		var originalAssignment *assignment.Assignment
		var originalManifest *resilience.SpawnManifest
		if tracked {
			now := time.Now().UTC()
			originalAssignment = &assignment.Assignment{
				BeadID: "bd-rotation", BeadTitle: "Continue durable scheduling", Pane: 1, AgentType: "claude", AgentName: "local-pane-1",
				Status: assignment.StatusWorking, AssignedAt: now, StartedAt: &now,
				IdempotencyKey: "original-generation", ClaimActor: "original-claim-actor", ClaimState: assignment.ClaimClaimed,
				ClaimStatus: "in_progress", ClaimedAt: &now, DispatchState: assignment.DispatchSent,
				DispatchTarget: oldPane, OccupancyKey: oldPane, DispatchReceiptID: "original-delivery-receipt", DispatchedAt: &now,
				PromptSent: "Continue durable scheduling", PromptSHA256: strings.Repeat("a", 64), IntentSHA256: strings.Repeat("b", 64),
			}
			if registered {
				expires := now.Add(time.Hour)
				originalAssignment.AgentName = "BlueLake"
				originalAssignment.ReservationRequired = true
				originalAssignment.ReservationState = assignment.ReservationReserved
				originalAssignment.ReservationCompleted = true
				originalAssignment.ReservationAgent, originalAssignment.ReservationTarget = "BlueLake", oldPane
				originalAssignment.ReservationRequested = []string{"internal/scheduler.go"}
				originalAssignment.ReservedPaths = []string{"internal/scheduler.go"}
				originalAssignment.ReservationIDs, originalAssignment.ReservationExpiresAt = []int{41}, &expires
				registry := agentmail.NewSessionAgentRegistry(session, workDir)
				registry.AddAgent(pending.AgentID, oldPane, "BlueLake")
				registry.SetPanePID(oldPane, 123)
				registry.SetRegistrationToken("BlueLake", "original-registration-token")
				if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
					t.Fatal(err)
				}
				identityPath := agentmail.CanonicalIdentityPath(workDir, newPane)
				if !parallel {
					t.Setenv("NTM_CONFIRM_IDENTITY", identityPath)
				} else {
					writeCaseFile("identity", identityPath)
				}
			}
			store := assignment.NewStore(session)
			store.Assignments[originalAssignment.BeadID] = originalAssignment
			if err := store.Save(); err != nil {
				t.Fatal(err)
			}
			assignmentsPath := filepath.Join(assignment.StorageDir(), session, "assignments.json")
			if !parallel {
				t.Setenv("NTM_CONFIRM_ASSIGNMENTS", assignmentsPath)
			} else {
				writeCaseFile("assignments", assignmentsPath)
			}
			originalManifest = &resilience.SpawnManifest{Session: session, ProjectDir: workDir, AutoRestart: true, ConfigPath: "/operator-config.toml",
				Agents: []resilience.AgentConfig{{PaneID: oldPane, PaneIndex: 1, ProjectDir: workDir, Type: "claude", Model: "claude-opus-4", Command: "claude --original-model"}}}
			if err := resilience.SaveManifest(originalManifest); err != nil {
				t.Fatal(err)
			}
			if mode == "manifest-race" {
				changed := *originalManifest
				changed.Agents = append([]resilience.AgentConfig(nil), originalManifest.Agents...)
				changed.Agents[0].Command = "concurrently changed launch command"
				encoded, err := json.Marshal(changed)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(root, "changed-manifest.json")
				if err := os.WriteFile(path, encoded, 0600); err != nil {
					t.Fatal(err)
				}
				manifestPath := filepath.Join(resilience.ManifestDir(), session+".json")
				if !parallel {
					t.Setenv("NTM_CONFIRM_CHANGED_MANIFEST", path)
					t.Setenv("NTM_CONFIRM_MANIFEST", manifestPath)
				} else {
					writeCaseFile("changed-manifest-path", path)
					writeCaseFile("manifest-path", manifestPath)
				}
			}
		}
		assertCommittedOwnership := func() {
			t.Helper()
			store, err := assignment.LoadStoreStrict(session)
			if err != nil {
				t.Fatal(err)
			}
			current := store.Get(originalAssignment.BeadID)
			if current == nil || current.DispatchTarget != newPane || current.OccupancyKey != newPane || current.Pane != 1 || current.PaneContinuation == nil || current.PaneContinuation.CompletedAt == nil {
				t.Fatalf("physical assignment ownership did not continue: %+v", current)
			}
			if registered && current.ReservationTarget != newPane {
				t.Fatalf("lease ownership remained on predecessor: %+v", current)
			}
			current.Pane, current.DispatchTarget, current.OccupancyKey, current.ReservationTarget = originalAssignment.Pane, originalAssignment.DispatchTarget, originalAssignment.OccupancyKey, originalAssignment.ReservationTarget
			current.PaneContinuation = nil
			if !reflect.DeepEqual(current, originalAssignment) {
				t.Fatalf("rotation changed task generation, claim, lease, or delivery evidence:\n got %+v\nwant %+v", current, originalAssignment)
			}
			manifest, err := resilience.LoadManifest(session)
			if err != nil || len(manifest.Agents) != 1 || manifest.Agents[0].PaneID != newPane || manifest.Agents[0].PaneIndex != 1 || !manifest.AutoRestart || manifest.ConfigPath != originalManifest.ConfigPath || manifest.Agents[0].Command != originalManifest.Agents[0].Command {
				t.Fatalf("restart ownership or operator policy changed: %+v, %v", manifest, err)
			}
			if registered {
				registry, err := agentmail.LoadSessionAgentRegistry(session, workDir)
				if err != nil || registry == nil || registry.PaneIDMap[newPane] != "BlueLake" || registry.PaneIDMap[oldPane] != "" || registry.PanePID(newPane) != 321 || registry.RegistrationToken("BlueLake") != "original-registration-token" {
					t.Fatalf("Agent Mail identity did not follow the process: %+v, %v", registry, err)
				}
			}
			for _, suffix := range []string{oldNumStr, newNumStr} {
				if suffix == oldNumStr {
					if _, err := os.Stat(filepath.Join(root, "retired")); err != nil {
						t.Fatal("committed rotation did not retire its predecessor")
					}
					continue
				}
				if data, err := os.ReadFile(filepath.Join(root, "token."+suffix)); err != nil || len(data) != 0 {
					t.Fatalf("replacement remained quarantined after durable commit: %q, %v", data, err)
				}
			}
		}
		action := "rotate"
		if mode == "compact" || mode == "cross-session" {
			action = "compact"
		}
		run := func(ctx context.Context, extra ...string) (ConfirmRotationResult, error) {
			command := newRotateContextConfirmCmd()
			// Match the production root policy when exercising the command
			// directly: failures retain one parseable JSON outcome.
			command.SilenceUsage, command.SilenceErrors = rootCmd.SilenceUsage, rootCmd.SilenceErrors
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(new(bytes.Buffer))
			command.SetArgs(append([]string{pending.AgentID, "--action=" + action}, extra...))
			err := command.ExecuteContext(withCaseStore(ctx))
			var result ConfirmRotationResult
			if decodeErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &result); decodeErr != nil {
				t.Fatalf("confirmation did not emit structured outcome: %v, command error=%v, output=%q", decodeErr, err, out.String())
			}
			return result, err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if mode == "canceled" {
			cancel()
		}
		result, err := run(ctx)
		commands, _ := os.ReadFile(filepath.Join(root, "commands"))
		log := string(commands)
		if tracked && !strings.Contains(log, "OWNERSHIP_BEFORE_LAUNCH") {
			t.Fatalf("replacement boot did not observe its durable assignment barrier and original identity:\n%s", log)
		}
		wantSuccess := strings.HasPrefix(mode, "rotate") || mode == "compact"
		if wantSuccess != result.Success || wantSuccess && err != nil || !wantSuccess && err == nil {
			t.Fatalf("confirmation success=%v, err=%v, result=%+v\n%s", wantSuccess, err, result, log)
		}
		stored, getErr := caseStore.Get(pending.AgentID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if wantSuccess {
			if stored != nil || result.Rotation == nil {
				t.Fatalf("successful operation did not persist acknowledgment: %+v / %+v", result, stored)
			}
			if strings.HasPrefix(mode, "rotate") {
				if strings.Contains(log, "/compact") {
					t.Fatalf("explicit rotation was replaced by automatic compaction:\n%s", log)
				}
				payload, readErr := os.ReadFile(filepath.Join(root, "delivered"))
				if readErr != nil || !strings.Contains(string(payload), "Continue durable scheduler implementation") || result.Rotation.NewPaneID != newPane {
					t.Fatalf("replacement did not receive source handoff: %+v, %v, %q", result, readErr, payload)
				}
				deliveredAt, retiredAt := strings.Index(log, "HANDOFF_DELIVERED"), strings.Index(log, "kill-pane -t "+oldPane)
				if deliveredAt < 0 || retiredAt < 0 || deliveredAt > retiredAt {
					t.Fatalf("source retired before handoff submission:\n%s", log)
				}
				if tracked {
					assertCommittedOwnership()
				}
			} else if !strings.Contains(log, "/compact") || strings.Contains(log, "/clear") || strings.Contains(log, "split-window") || strings.Contains(log, "kill-pane") {
				t.Fatalf("compact failed to preserve native context:\n%s", log)
			}
			before := len(commands)
			replayed, replayErr := run(t.Context())
			after, _ := os.ReadFile(filepath.Join(root, "commands"))
			if replayErr != nil || !replayed.Success || len(after) != before {
				t.Fatalf("repeated confirmation executed again: %+v, %v\n%s", replayed, replayErr, after)
			}
			if mode == "compact" {
				usage, ok := ctxmon.ProcessTranscriptUsage(t.Context(), "cc", sourcePID)
				if !ok || usage.Path != transcript || usage.ProviderSessionID != transcriptSessionID || usage.Tokens != 30000 {
					t.Fatalf("successful compaction did not reduce the same native session: %+v", usage)
				}
				assertCompactionAvertedInStats(t, session, pending.AgentID, confirmCompactPersona)
			}
		} else {
			if stored == nil {
				t.Fatal("failed confirmation consumed request")
			}
			if mode == "launch-failure" && (!strings.Contains(result.Message, "failed to spawn replacement") || !strings.Contains(log, "split-window") || strings.Contains(log, "HANDOFF_DELIVERED") || strings.Contains(log, "kill-pane")) {
				t.Fatalf("launch failure did not preserve the summarized predecessor: %+v\n%s", result, log)
			}
			if mode == "canceled" && (stored.SelectedAction != "" || len(commands) != 0) {
				t.Fatalf("pre-canceled command changed state: %+v\n%s", stored, commands)
			}
			if mode != "launch-failure" && mode != "manifest-race" && mode != "handoff-unknown" && !recovery && (strings.Contains(log, "send-keys") || strings.Contains(log, "paste-buffer") || strings.Contains(log, "kill-pane")) {
				t.Fatalf("unsafe or canceled confirmation delivered input:\n%s", log)
			}
			if mode == "manifest-race" || mode == "handoff-unknown" || recovery {
				if strings.Contains(log, "kill-pane") || stored.Continuation == nil || stored.Continuation.Replacement.ID != newPane {
					t.Fatalf("partial continuation lost its recovery source: %+v\n%s", stored, log)
				}
				store, loadErr := assignment.LoadStoreStrict(session)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				current := store.Get(originalAssignment.BeadID)
				if current == nil || current.DispatchTarget != oldPane || !current.HasPendingPaneContinuation() || current.PaneContinuation.TargetPane != newPane || current.IdempotencyKey != originalAssignment.IdempotencyKey {
					t.Fatalf("partial handoff released or replaced assignment ownership: %+v", current)
				}
				for _, suffix := range []string{oldNumStr, newNumStr} {
					if data, readErr := os.ReadFile(filepath.Join(root, "token."+suffix)); readErr != nil || strings.TrimSpace(string(data)) != stored.ExecutionID {
						t.Fatalf("partial handoff lost pane %s quarantine: %q, %v", suffix, data, readErr)
					}
				}
				if mode == "manifest-race" {
					if stored.Continuation.Phase != "handoff_accepted" {
						t.Fatalf("accepted handoff was not recoverable: %+v", stored.Continuation)
					}
					if err := resilience.SaveManifest(originalManifest); err != nil {
						t.Fatal(err)
					}
					recovered, recoverErr := run(t.Context(), "--retry")
					if recoverErr != nil || !recovered.Success {
						t.Fatalf("verified handoff did not resume ownership finalization: %+v, %v", recovered, recoverErr)
					}
					assertCommittedOwnership()
					after, _ := os.ReadFile(filepath.Join(root, "commands"))
					if strings.Count(string(after), "HANDOFF_DELIVERED") != 1 || strings.Count(string(after), "split-window ") != 1 {
						t.Fatalf("ownership recovery replayed launch or task delivery:\n%s", after)
					}
				} else {
					before := len(commands)
					for _, extra := range [][]string{{"--retry"}, {"--action=ignore", "--retry"}} {
						repeated, repeatErr := run(t.Context(), extra...)
						if repeatErr == nil || repeated.Success {
							t.Fatalf("unknown handoff allowed replay or unsafe ignore: %+v, %v", repeated, repeatErr)
						}
					}
					after, _ := os.ReadFile(filepath.Join(root, "commands"))
					if len(after) != before {
						t.Fatalf("unknown handoff retry performed more tmux operations:\n%s", after)
					}
					if recovery {
						accepted := exerciseContextRotationRecovery(t, mode, parallel, root, pendingPath, caseStore, session, oldPane, newPane, oldNumStr, newNumStr, stored, originalAssignment, originalManifest)
						if accepted {
							assertCommittedOwnership()
						} else {
							before, _ := os.ReadFile(filepath.Join(root, "commands"))
							replayed, replayErr := run(t.Context())
							after, _ := os.ReadFile(filepath.Join(root, "commands"))
							if replayErr != nil || !replayed.Success || !strings.Contains(replayed.Message, "aborted") || strings.Contains(replayed.Message, "compaction") || !bytes.Equal(before, after) {
								t.Fatalf("confirmation misreported or repeated operator abort: %+v, %v\n%s", replayed, replayErr, after)
							}
						}
					}
				}
			}
		}
	}

	for _, seqMode := range []string{"recover-accept", "compact", "cross-session"} {
		seqMode := seqMode
		t.Run(seqMode, func(t *testing.T) {
			if runIsolatedCLITest(t) {
				return
			}
			runSingleMode(t, seqMode, false, "", 0)
		})
	}

	var sharedRoot string
	targetName := os.Getenv(isolatedCLITestTargetEnv)
	needsKeyedSetup := isIsolatedCLITestChild() &&
		!strings.HasSuffix(targetName, "/recover-accept") &&
		!strings.HasSuffix(targetName, "/compact") &&
		!strings.HasSuffix(targetName, "/cross-session")
	if needsKeyedSetup {
		sharedRoot = t.TempDir()
		if err := os.MkdirAll(filepath.Join(sharedRoot, "by-target"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sharedRoot, "cases"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(sharedRoot, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(sharedRoot, "cache"))
		t.Setenv("NTM_CONFIRM_CASES_ROOT", sharedRoot)
		keyedStub := filepath.Join(sharedRoot, "tmux")
		if err := os.WriteFile(keyedStub, []byte(contextConfirmKeyedTmuxFixture), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("NTM_TMUX_BINARY", keyedStub)
		oldCfg, oldJSON, oldClient := cfg, jsonOutput, tmux.DefaultClient
		oldStore, oldHistory := ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore
		oldRotDelay := ctxmon.MaxRotationDelay
		fastClient := tmux.NewClient("")
		fastClient.MaxSendDelay = 1 * time.Millisecond
		cfg, jsonOutput, tmux.DefaultClient = config.Default(), true, fastClient
		ctxmon.MaxRotationDelay = 1 * time.Millisecond
		if cfg.Rotation.AutoConfirm {
			t.Fatal("fixture must exercise manual confirmation with default auto-confirm disabled")
		}
		if !cfg.ContextRotation.TryCompactFirst {
			t.Fatal("fixture must preserve the default automatic compaction preference")
		}
		ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(filepath.Join(sharedRoot, "pending.jsonl"))
		ctxmon.DefaultRotationHistoryStore = ctxmon.NewRotationHistoryStore()
		t.Cleanup(func() {
			cfg, jsonOutput, tmux.DefaultClient = oldCfg, oldJSON, oldClient
			ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore = oldStore, oldHistory
			ctxmon.MaxRotationDelay = oldRotDelay
		})
	}

	parallelModes := []string{
		"rotate", "rotate-assigned", "rotate-unregistered", "manifest-race", "handoff-unknown",
		"recover-abort", "recover-abort-kill-retry", "recover-abort-absence-retry",
		"recover-accept-manifest-race", "recover-accept-source-jobs", "recover-changed-pid",
		"launch-failure", "changed-pid", "busy", "canceled",
	}
	for i, mode := range parallelModes {
		i, mode := i, mode
		t.Run(mode, func(t *testing.T) {
			if runIsolatedCLITest(t) {
				return
			}
			runSingleMode(t, mode, true, sharedRoot, i)
		})
	}
}

// Drive recovery through the registered public subcommand, after a real
// confirmation has reached an uncertain transport boundary.
func exerciseContextRotationRecovery(t *testing.T, mode string, parallel bool, root, pendingPath string, caseStore *ctxmon.PendingRotationStore, session, oldPane, newPane, oldNumStr, newNumStr string, pending *ctxmon.PendingRotation, original *assignment.Assignment, manifest *resilience.SpawnManifest) bool {
	t.Helper()
	const reason = "Inspected both panes and chose the recorded recovery action"
	executionID := pending.ExecutionID
	if executionID == "" || pending.Continuation == nil || pending.Continuation.Phase != "handoff_started" {
		t.Fatalf("fixture did not produce an uncertain durable execution: %+v", pending)
	}
	run := func(ctx context.Context, token, action, explanation string) (RecoverRotationResult, error) {
		t.Helper()
		command := newRotateContextCmd()
		command.SilenceUsage, command.SilenceErrors = true, true
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs([]string{"recover", pending.AgentID, "--execution-id=" + token, "--action=" + action, "--reason=" + explanation})
		if parallel && caseStore != nil {
			ctx = context.WithValue(ctx, ctxmon.PendingRotationStoreContextKey{}, caseStore)
		}
		err := command.ExecuteContext(ctx)
		var result RecoverRotationResult
		if decodeErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &result); decodeErr != nil {
			t.Fatalf("recovery did not emit one structured outcome: %v, command error=%v, output=%q", decodeErr, err, out.String())
		}
		return result, err
	}
	assertFenced := func() {
		t.Helper()
		store, err := assignment.LoadStoreStrict(session)
		if err != nil {
			t.Fatal(err)
		}
		current := store.Get(original.BeadID)
		if current == nil || current.DispatchTarget != oldPane || !current.HasPendingPaneContinuation() || current.IdempotencyKey != original.IdempotencyKey {
			t.Fatalf("failed recovery released the original assignment: %+v", current)
		}
		for _, suffix := range []string{oldNumStr, newNumStr} {
			data, err := os.ReadFile(filepath.Join(root, "token."+suffix))
			if err != nil || strings.TrimSpace(string(data)) != executionID {
				t.Fatalf("failed recovery lost pane %s quarantine: %q, %v", suffix, data, err)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "retired")); !os.IsNotExist(err) {
			t.Fatalf("failed recovery retired the original: %v", err)
		}
	}

	if mode == "recover-accept" {
		text, err := captureStdout(t, func() error {
			command := newRotateContextCmd()
			command.SetArgs([]string{"pending"})
			return command.ExecuteContext(t.Context())
		})
		var visible PendingRotationsResult
		if err != nil || json.Unmarshal([]byte(text), &visible) != nil || len(visible.Pending) != 1 {
			t.Fatalf("pending command did not expose recoverable execution: %v, %s", err, text)
		}
		info := visible.Pending[0]
		if info.ExecutionID != executionID || info.ContinuationPhase != "handoff_started" || info.SourcePaneID != oldPane || info.SourcePanePID != 123 || info.ReplacementPaneID != newPane || info.ReplacementPanePID != 321 || info.RetryAllowed || !reflect.DeepEqual(info.RecoveryActions, []ctxmon.RotationResolutionAction{ctxmon.RotationResolutionAccept, ctxmon.RotationResolutionAbort}) {
			t.Fatalf("pending command gave incomplete or unsafe recovery guidance: %+v", info)
		}
		if strings.Contains(text, "original-registration-token") || strings.Contains(text, "claude --original-model") || strings.Contains(text, "/operator-config.toml") {
			t.Fatalf("pending output disclosed private launch or registry state: %s", text)
		}
		before, _ := os.ReadFile(filepath.Join(root, "commands"))
		journalBefore, err := os.ReadFile(pendingPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []struct{ token, action, explanation string }{
			{"stale-execution", "accept", reason},
			{executionID, "accept", "  "},
			{executionID, "rotate", reason},
		} {
			result, err := run(t.Context(), invalid.token, invalid.action, invalid.explanation)
			if err == nil || result.Success {
				t.Fatalf("invalid recovery request succeeded: %+v, %v", result, err)
			}
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		result, err := run(canceled, executionID, "accept", reason)
		if err == nil || result.Success {
			t.Fatalf("pre-canceled recovery succeeded: %+v, %v", result, err)
		}
		after, _ := os.ReadFile(filepath.Join(root, "commands"))
		journalAfter, _ := os.ReadFile(pendingPath)
		if !bytes.Equal(before, after) || !bytes.Equal(journalBefore, journalAfter) {
			t.Fatalf("invalid or canceled recovery changed execution state:\n%s", after)
		}
	}

	accepted := !strings.HasPrefix(mode, "recover-abort")
	action := "abort"
	opposite := "accept"
	if accepted {
		action, opposite = opposite, action
	}
	setToggle := func(envKey, fileName, val string) {
		t.Helper()
		if !parallel {
			t.Setenv(envKey, val)
			return
		}
		targetPath := filepath.Join(root, fileName)
		tmpPath := targetPath + ".tmp"
		if err := os.WriteFile(tmpPath, []byte(val), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpPath, targetPath); err != nil {
			t.Fatal(err)
		}
	}
	switch mode {
	case "recover-accept-source-jobs":
		setToggle("NTM_CONFIRM_SOURCE_JOBS", "source-jobs", "1")
	case "recover-abort-kill-retry":
		setToggle("NTM_CONFIRM_KILL_FAILURE", "kill-failure", "1")
	case "recover-abort-absence-retry":
		setToggle("NTM_CONFIRM_KEEP_REPLACEMENT", "keep-replacement", "1")
	case "recover-changed-pid":
		setToggle("NTM_CONFIRM_REPLACEMENT_PID", "replacement-pid", "654")
	case "recover-accept-manifest-race":
		changed := *manifest
		changed.Agents = append([]resilience.AgentConfig(nil), manifest.Agents...)
		changed.Agents[0].Command = "concurrently changed launch command"
		if err := resilience.SaveManifest(&changed); err != nil {
			t.Fatal(err)
		}
	}
	if mode != "recover-accept" && mode != "recover-abort" {
		result, err := run(t.Context(), executionID, action, reason)
		if err == nil || result.Success {
			t.Fatalf("recovery ignored a changed process or incomplete side effect: %+v, %v", result, err)
		}
		assertFenced()
		if mode == "recover-accept-source-jobs" && !strings.Contains(result.Message, "background jobs") {
			t.Fatalf("recovery declined for the wrong reason: %+v", result)
		}
		if mode == "recover-changed-pid" {
			commands, _ := os.ReadFile(filepath.Join(root, "commands"))
			if strings.Contains(string(commands), "kill-pane") {
				t.Fatalf("recovery killed a changed process:\n%s", commands)
			}
		}
		setToggle("NTM_CONFIRM_KILL_FAILURE", "kill-failure", "")
		setToggle("NTM_CONFIRM_SOURCE_JOBS", "source-jobs", "")
		setToggle("NTM_CONFIRM_KEEP_REPLACEMENT", "keep-replacement", "")
		setToggle("NTM_CONFIRM_REPLACEMENT_PID", "replacement-pid", "")
		if mode == "recover-accept-manifest-race" {
			if err := resilience.SaveManifest(manifest); err != nil {
				t.Fatal(err)
			}
		}
	}
	result, err := run(t.Context(), executionID, action, reason)
	if err != nil || !result.Success || result.Rotation == nil || result.ExecutionID != executionID || string(result.Rotation.ResolutionAction) != action {
		t.Fatalf("explicit recovery did not complete: %+v, %v", result, err)
	}
	journal, err := os.ReadFile(pendingPath)
	if err != nil {
		t.Fatal(err)
	}
	var durable ctxmon.StoredPendingRotation
	foundDurable := false
	for _, line := range bytes.Split(bytes.TrimSpace(journal), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var candidate ctxmon.StoredPendingRotation
		if uerr := json.Unmarshal(line, &candidate); uerr != nil {
			t.Fatalf("corrupt pending journal line %q: %v", line, uerr)
		}
		if candidate.AgentID == pending.AgentID {
			durable = candidate
			foundDurable = true
		}
	}
	if !foundDurable || durable.Continuation == nil || durable.Continuation.Resolution == nil || durable.Continuation.Resolution.Reason != reason || durable.Continuation.Resolution.RecordedAt.IsZero() || string(durable.Continuation.Resolution.Action) != action || durable.ExecutionID != executionID || durable.ExecutionState != ctxmon.RotationStateCompleted {
		t.Fatalf("operator decision or execution was not durable: found=%t %+v", foundDurable, durable)
	}
	if !accepted {
		if result.Rotation.State != ctxmon.RotationStateAborted || result.Rotation.NewPaneID != "" || result.Rotation.OldPaneID != oldPane {
			t.Fatalf("abort receipt claimed a completed replacement: %+v", result.Rotation)
		}
		store, err := assignment.LoadStoreStrict(session)
		if err != nil || !reflect.DeepEqual(store.Get(original.BeadID), original) {
			t.Fatalf("abort changed the original task, claim, or lease: %+v, %v", store, err)
		}
		currentManifest, err := resilience.LoadManifest(session)
		if err != nil || !reflect.DeepEqual(currentManifest, manifest) {
			t.Fatalf("abort changed restart ownership: %+v, %v", currentManifest, err)
		}
		registry, err := agentmail.LoadSessionAgentRegistry(session, pending.WorkDir)
		if err != nil || registry == nil || registry.PaneIDMap[oldPane] != "BlueLake" || registry.PanePID(oldPane) != 123 || registry.PaneIDMap[newPane] != "" || registry.RegistrationToken("BlueLake") != "original-registration-token" {
			t.Fatalf("abort changed the original registered identity: %+v, %v", registry, err)
		}
		if _, err := os.Stat(filepath.Join(root, "replacement-retired")); err != nil {
			t.Fatalf("abort completed without stopping the replacement: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "retired")); !os.IsNotExist(err) {
			t.Fatalf("abort retired the original: %v", err)
		}
		if token, err := os.ReadFile(filepath.Join(root, "token."+oldNumStr)); err != nil || len(token) != 0 {
			t.Fatalf("abort did not release the original after replacement removal: %q, %v", token, err)
		}
	}
	before, _ := os.ReadFile(filepath.Join(root, "commands"))
	if strings.Count(string(before), "HANDOFF_DELIVERED") != 1 || strings.Count(string(before), "split-window ") != 1 {
		t.Fatalf("recovery relaunched an agent or resent its handoff:\n%s", before)
	}
	replayed, replayErr := run(t.Context(), executionID, action, reason)
	if replayErr != nil || !reflect.DeepEqual(replayed.Rotation, result.Rotation) {
		t.Fatalf("same recovery decision did not replay its saved result: %+v, %v", replayed, replayErr)
	}
	for _, invalid := range []struct{ action, explanation string }{{opposite, reason}, {action, "rewrite the original decision"}} {
		conflict, err := run(t.Context(), executionID, invalid.action, invalid.explanation)
		if err == nil || conflict.Success {
			t.Fatalf("completed operator decision was mutable: %+v, %v", conflict, err)
		}
	}
	after, _ := os.ReadFile(filepath.Join(root, "commands"))
	if !bytes.Equal(before, after) {
		t.Fatalf("replaying or contradicting a completed decision performed more effects:\n%s", after)
	}
	return accepted
}

// A narrow terminal can omit every handoff marker even though the agent has
// completed its reply. Exercise the public confirmation command with a real
// process/session binding and the production transcript reader. A transcript
// in the right directory, or markers in a user/tool record, cannot retire the
// only agent that still owns the original context.
func TestContextConfirmCommandUsesBoundTranscriptSummary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Claude session records require Linux process start-time verification")
	}
	if !isIsolatedCLITestChild() {
		t.Parallel()
	}
	var sharedRoot string
	if isIsolatedCLITestChild() {
		sharedRoot = t.TempDir()
		for _, sub := range []string{"cases", "by-target"} {
			if err := os.MkdirAll(filepath.Join(sharedRoot, sub), 0700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(sharedRoot, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(sharedRoot, "cache"))
		t.Setenv("NTM_CONFIRM_CASES_ROOT", sharedRoot)
		keyedStub := filepath.Join(sharedRoot, "tmux")
		if err := os.WriteFile(keyedStub, []byte(contextConfirmKeyedTmuxFixture), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("NTM_TMUX_BINARY", keyedStub)

		oldCfg, oldJSON, oldClient := cfg, jsonOutput, tmux.DefaultClient
		oldStore, oldHistory := ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore
		oldDelay := ctxmon.MaxRotationDelay
		fastClient := tmux.NewClient("")
		fastClient.MaxSendDelay = 1 * time.Millisecond
		cfg, jsonOutput, tmux.DefaultClient = config.Default(), true, fastClient
		ctxmon.MaxRotationDelay = 1 * time.Millisecond
		ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(filepath.Join(sharedRoot, "pending.jsonl"))
		ctxmon.DefaultRotationHistoryStore = ctxmon.NewRotationHistoryStore()
		t.Cleanup(func() {
			cfg, jsonOutput, tmux.DefaultClient = oldCfg, oldJSON, oldClient
			ctxmon.DefaultPendingRotationStore, ctxmon.DefaultRotationHistoryStore = oldStore, oldHistory
			ctxmon.MaxRotationDelay = oldDelay
		})
	}

	cases := []struct {
		name      string
		bound     bool
		kind      string
		sessionID string
	}{
		{name: "assistant_reply", bound: true, kind: "assistant", sessionID: "11111111-1111-4111-8111-111111111111"},
		{name: "unbound_transcript", kind: "assistant", sessionID: "22222222-2222-4222-8222-222222222222"},
		{name: "user_message", bound: true, kind: "user", sessionID: "33333333-3333-4333-8333-333333333333"},
		{name: "tool_payload", bound: true, kind: "tool", sessionID: "44444444-4444-4444-8444-444444444444"},
	}
	for idx, tc := range cases {
		idx, tc := idx, tc
		t.Run(tc.name, func(t *testing.T) {
			if runIsolatedCLITest(t) {
				return
			}
			oldNum := 50 + idx*2
			newNum := oldNum + 1
			oldNumStr := strconv.Itoa(oldNum)
			newNumStr := strconv.Itoa(newNum)
			oldPane := "%" + oldNumStr
			newPane := "%" + newNumStr
			session := "demo-transcript-" + tc.name
			agentID := session + "__cc_1"
			caseDir := filepath.Join(sharedRoot, "cases", tc.name)
			stageDir := filepath.Join(sharedRoot, "staging-"+tc.name)
			workDir := filepath.Join(caseDir, "project")
			if err := os.MkdirAll(filepath.Join(stageDir, "project"), 0700); err != nil {
				t.Fatal(err)
			}
			transcript := filepath.Join(sharedRoot, ".claude", "projects", ctxmon.MungeProjectPath(workDir), tc.sessionID+".jsonl")
			if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(transcript, []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			exe, exeErr := os.Executable()
			if exeErr != nil {
				t.Fatalf("resolve test executable: %v", exeErr)
			}
			process := exec.CommandContext(t.Context(), exe, "-test.run=^TestContextConfirmTranscriptAgentProcess$")
			process.Args[0] = "claude"
			process.WaitDelay = 5 * time.Second
			process.Env = append(os.Environ(), "NTM_CONFIRM_AGENT_HELPER=1")
			var helperStderr bytes.Buffer
			process.Stderr = &helperStderr
			readyPipe, pipeErr := process.StdoutPipe()
			if pipeErr != nil {
				t.Fatal(pipeErr)
			}
			if startErr := process.Start(); startErr != nil {
				t.Fatal(startErr)
			}
			t.Cleanup(func() {
				_ = process.Process.Kill()
				_ = process.Wait()
			})
			// Wait until the helper finishes execve/create_elf_tables and enters
			// Go user code so /proc/<pid>/cmdline is guaranteed populated under load.
			var readyBuf [1]byte
			if _, readErr := io.ReadFull(readyPipe, readyBuf[:]); readErr != nil || readyBuf[0] != 'R' {
				t.Fatalf("wait for transcript agent helper readiness: err=%v byte=%q stderr=%s", readErr, readyBuf[0], helperStderr.String())
			}
			pid := process.Process.Pid
			if tc.bound {
				stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
				if err != nil {
					t.Fatal(err)
				}
				end := bytes.LastIndexByte(stat, ')')
				if end < 0 {
					t.Fatalf("missing process command in stat: %q", stat)
				}
				fields := strings.Fields(string(stat[end+1:]))
				if len(fields) < 20 {
					t.Fatalf("missing process start time in stat: %q", stat)
				}
				record, err := json.Marshal(map[string]any{"pid": pid, "sessionId": tc.sessionID, "cwd": workDir, "procStart": fields[19]})
				if err != nil {
					t.Fatal(err)
				}
				sessions := filepath.Join(sharedRoot, ".claude", "sessions")
				if err := os.MkdirAll(sessions, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sessions, strconv.Itoa(pid)+".json"), record, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for name, val := range map[string]string{
				"session":         session,
				"agent_id":        agentID,
				"oldnum":          oldNumStr,
				"newnum":          newNumStr,
				"mode":            "transcript",
				"workdir":         workDir,
				"source-pid":      strconv.Itoa(pid),
				"transcript":      transcript,
				"transcript-kind": tc.kind,
				"session-id":      tc.sessionID,
			} {
				if err := os.WriteFile(filepath.Join(stageDir, name), []byte(val+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, key := range []string{session, oldPane, newPane} {
				tmpTarget := filepath.Join(sharedRoot, "by-target-tmp-"+tc.name+"-"+key)
				if err := os.WriteFile(tmpTarget, []byte(caseDir+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmpTarget, filepath.Join(sharedRoot, "by-target", key)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(stageDir, caseDir); err != nil {
				t.Fatal(err)
			}
			binding := agentsession.DiscoverProcessSession(t.Context(), "cc", pid)
			if tc.bound && (binding == nil || binding.Source != agentsession.DiscoverySourceProcessTree || binding.SessionID != tc.sessionID || binding.SourcePath != transcript) {
				t.Fatalf("fixture has no exact live transcript binding: %+v", binding)
			}
			if !tc.bound && binding != nil {
				t.Fatalf("unbound fixture unexpectedly discovered a session: %+v", binding)
			}

			caseStore := ctxmon.NewPendingRotationStoreWithPath(filepath.Join(caseDir, "pending.jsonl"))
			pending := &ctxmon.PendingRotation{AgentID: agentID, SessionName: session, PaneID: oldPane, PanePID: pid, PaneType: "cc", WorkDir: workDir, ContextPercent: 75, CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour)}
			if err := caseStore.Add(pending); err != nil {
				t.Fatal(err)
			}
			command := newRotateContextConfirmCmd()
			command.SilenceUsage, command.SilenceErrors = true, true
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(new(bytes.Buffer))
			command.SetArgs([]string{pending.AgentID, "--action=rotate"})
			wantSuccess := tc.bound && tc.kind == "assistant"
			var ctx context.Context
			var cancel context.CancelFunc
			stopCancelWatcher := make(chan struct{})
			var cancelWatcherDone chan struct{}
			if wantSuccess {
				ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
			} else {
				ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
				commandsPath := filepath.Join(caseDir, "commands")
				cancelWatcherDone = make(chan struct{})
				go func() {
					defer close(cancelWatcherDone)
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					for {
						if data, readErr := os.ReadFile(commandsPath); readErr == nil {
							if _, after, ok := strings.Cut(string(data), "TRANSCRIPT_SUMMARY_WRITTEN"); ok && strings.Count(after, "capture-pane") >= 2 {
								cancel()
								return
							}
						}
						select {
						case <-stopCancelWatcher:
							return
						case <-ctx.Done():
							return
						case <-ticker.C:
						}
					}
				}()
			}
			defer func() {
				close(stopCancelWatcher)
				cancel()
				if cancelWatcherDone != nil {
					<-cancelWatcherDone
				}
			}()
			err := command.ExecuteContext(context.WithValue(ctx, ctxmon.PendingRotationStoreContextKey{}, caseStore))
			var result ConfirmRotationResult
			if decodeErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &result); decodeErr != nil {
				t.Fatalf("invalid command outcome: %v, error=%v, output=%q", decodeErr, err, out.String())
			}
			commands, _ := os.ReadFile(filepath.Join(caseDir, "commands"))
			log := string(commands)
			if !strings.Contains(log, "TRANSCRIPT_SUMMARY_WRITTEN") {
				t.Fatalf("command never requested a fresh transcript-only summary: %+v, %v\n%s", result, err, log)
			}
			stored, getErr := caseStore.Get(pending.AgentID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if wantSuccess {
				if err != nil || !result.Success || result.Rotation == nil || result.Rotation.NewPaneID != newPane || stored != nil {
					t.Fatalf("exact assistant reply did not complete rotation: %+v, %v; pending=%+v\n%s", result, err, stored, log)
				}
				payload, readErr := os.ReadFile(filepath.Join(caseDir, "delivered"))
				if readErr != nil || !strings.Contains(string(payload), "Continue transcript-bound recovery") || !strings.Contains(string(payload), "Original context is preserved in the transcript.") {
					t.Fatalf("replacement did not receive exact source transcript: %q, %v", payload, readErr)
				}
				deliveredAt, retiredAt := strings.Index(log, "HANDOFF_DELIVERED"), strings.Index(log, "kill-pane -t "+oldPane)
				if deliveredAt < 0 || retiredAt < 0 || deliveredAt > retiredAt {
					t.Fatalf("original was retired before the transcript handoff: %s", log)
				}
			} else if err == nil || result.Success || stored == nil || !strings.Contains(result.Message, "waiting for handoff summary") || strings.Contains(log, "split-window") || strings.Contains(log, "kill-pane") || strings.Contains(log, "HANDOFF_DELIVERED") {
				t.Fatalf("untrusted transcript affected original or replacement: %+v, %v; pending=%+v\n%s", result, err, stored, log)
			}
		})
	}
}

// S3-F3: `rotate context confirm --action=compact` on a request raised by
// session age sent /compact, rewrote the conversation and then reported the
// rotation still due: compaction can never resolve session age. It is refused
// before any pane is touched, with the actions that can resolve it, exits
// non-zero, and leaves the request open for them. Not parallel: it redirects
// the package-level pending store.
func TestContextConfirmCompactRefusesASessionAgeRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	original := ctxmon.DefaultPendingRotationStore
	ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(path)
	t.Cleanup(func() { ctxmon.DefaultPendingRotationStore = original })
	timeout := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	stored := `{"agent_id":"demo__cc_1","session_name":"demo","pane_id":"%1","context_percent":40,"created_at":"2026-12-01T00:00:00Z","timeout_at":"` + timeout + `","work_dir":"/work","trigger":"session_age","trigger_threshold":8}` + "\n"
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var out bytes.Buffer
	cmd.SetOut(&out)

	err := runContextRotationConfirm(cmd, "demo__cc_1", "compact", 30, false)
	if !errors.Is(err, errJSONFailure) {
		t.Fatalf("confirm --action=compact of a session-age request returned %v, want the failure exit", err)
	}
	if text := out.String(); !strings.Contains(text, "refusing to compact") || !strings.Contains(text, "session age") ||
		!strings.Contains(text, "choose rotate, postpone or ignore") {
		t.Fatalf("output = %q, want the refusal and the actions that can resolve the request", text)
	}
	pending, err := ctxmon.DefaultPendingRotationStore.Get("demo__cc_1")
	if err != nil || pending == nil || pending.SelectedAction != "" || pending.ExecutionState != "" {
		t.Fatalf("request after the refusal = %+v (%v), want it open for another action", pending, err)
	}
}

// startConfirmClaudeSession reuses the transcript agent subprocess so the
// public compaction command observes a real PID, lifetime, and native session.
func startConfirmClaudeSession(t *testing.T, home, workDir, sessionID string) int {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Claude native session records require Linux or macOS process identity")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	process := exec.CommandContext(t.Context(), exe, "-test.run=^TestContextConfirmTranscriptAgentProcess$")
	process.Args[0] = "claude"
	process.Dir = workDir
	process.WaitDelay = 5 * time.Second
	process.Env = append(os.Environ(), "NTM_CONFIRM_AGENT_HELPER=1")
	var helperStderr bytes.Buffer
	process.Stderr = &helperStderr
	readyPipe, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	})
	var ready [1]byte
	if _, err := io.ReadFull(readyPipe, ready[:]); err != nil || ready[0] != 'R' {
		t.Fatalf("wait for native Claude fixture: err=%v byte=%q stderr=%s", err, ready[0], helperStderr.String())
	}
	pid := process.Process.Pid
	var procStart string
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			t.Fatal(err)
		}
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 {
			t.Fatalf("missing process command in stat: %q", stat)
		}
		fields := strings.Fields(string(stat[end+1:]))
		if len(fields) < 20 {
			t.Fatalf("missing process start time in stat: %q", stat)
		}
		procStart = fields[19]
	} else {
		probe := exec.CommandContext(t.Context(), "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
		probe.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
		started, err := probe.Output()
		if err != nil {
			t.Fatal(err)
		}
		procStart = strings.TrimSpace(string(started))
	}
	record, err := json.Marshal(map[string]any{
		"pid": pid, "sessionId": sessionID, "cwd": workDir, "procStart": procStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, strconv.Itoa(pid)+".json"), record, 0600); err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestContextConfirmTranscriptAgentProcess(t *testing.T) {
	if os.Getenv("NTM_CONFIRM_AGENT_HELPER") != "1" {
		return
	}
	// Signal readiness so the parent observes a fully exec'd /proc/<pid>/cmdline.
	_, _ = os.Stdout.WriteString("R")
	// The parent owns this subprocess and stops it after the public CLI check.
	// Its argv and live /proc start time provide the real provider binding.
	time.Sleep(time.Minute)
}

// confirmCompactPersona is the persona the "compact" fixture's source pane was
// launched with.
const confirmCompactPersona = "architect"

// encodeConfirmLaunchRecord produces the @ntm_agent_launch option value
// tmux.SetPaneLaunchSpecContext stores: a pane-bound record, JSON then base64.
func encodeConfirmLaunchRecord(t *testing.T, paneID string, spec tmux.AgentLaunchSpec) string {
	t.Helper()
	if err := spec.Validate(spec.AgentType); err != nil {
		t.Fatalf("fixture launch spec is invalid: %v", err)
	}
	data, err := json.Marshal(struct {
		PaneID string               `json:"pane_id"`
		Spec   tmux.AgentLaunchSpec `json:"spec"`
	}{PaneID: paneID, Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(data)
}

// assertCompactionAvertedInStats checks bd-z92f0 after a real
// `rotate context confirm --action=compact` whose compaction resolved the
// request: the averted rotation is recorded once, with its compaction and the
// source persona, and `rotate context stats` reports it in the compaction and
// by-profile sections (JSON and text).
func assertCompactionAvertedInStats(t *testing.T, session, agentID, persona string) {
	t.Helper()
	records, err := ctxmon.DefaultRotationHistoryStore.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("averted rotation produced %d history records (replay must not add one), want 1: %+v", len(records), records)
	}
	rec := records[0]
	// No replacement took over, so the averted record is written with success
	// false and counts as neither a successful nor a failed rotation.
	if !rec.Averted || rec.Success || !rec.CompactionTried || rec.CompactionResult != "success" ||
		rec.CompactionMethod != string(ctxmon.CompactionBuiltin) || rec.Profile != persona ||
		rec.SessionName != session || rec.AgentID != agentID || rec.AgentType != "claude" ||
		rec.Method != ctxmon.RotationThresholdExceeded || rec.NewPaneID != "" {
		t.Fatalf("averted rotation record = %+v", rec)
	}
	if rec.ContextAfter <= 0 || rec.ContextAfter >= rec.ContextBefore {
		t.Fatalf("averted rotation did not record measured compaction usage: before=%.1f after=%.1f", rec.ContextBefore, rec.ContextAfter)
	}

	oldJSON := jsonOutput
	defer func() { jsonOutput = oldJSON }()
	jsonOutput = true
	raw, err := captureStdout(t, runContextRotationStats)
	if err != nil {
		t.Fatalf("rotate context stats --json: %v", err)
	}
	var stats ctxmon.RotationStats
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("stats JSON %q: %v", raw, err)
	}
	if stats.TotalRotations != 0 || stats.SuccessCount != 0 || stats.AvertedRotations != 1 ||
		stats.CompactionAttempts != 1 || stats.CompactionSuccesses != 1 ||
		stats.RotationsByProfile[persona] != 1 || stats.RotationsByAgentType["claude"] != 1 {
		t.Fatalf("stats after an averted rotation = %+v", stats)
	}

	jsonOutput = false
	text, err := captureStdout(t, runContextRotationStats)
	if err != nil {
		t.Fatalf("rotate context stats: %v", err)
	}
	for _, want := range []string{
		"Total rotations:      0",
		"Averted (compaction): 1",
		"Compaction:",
		"Attempts:           1",
		"Successes:          1",
		"Rotations averted:  1",
		"By profile:",
		persona + ":",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stats text missing %q:\n%s", want, text)
		}
	}
}

const contextConfirmTmuxFixture = `#!/bin/sh
printf '%s\n' "$*" >> "$NTM_CONFIRM_ROOT/commands"
target=
previous=
for value do
  if [ "$previous" = -t ]; then target="$value"; fi
  previous="$value"
done
ready() { printf 'Welcome to Claude Code\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n'; }
case "$1" in
  list-windows) printf '0\n' ;;
  has-session) exit 0 ;;
  display-message)
    case "$*" in
      *'#{socket_path}'*)
        printf '%s\t31415\tcontext-confirm-test\t%s\n' "$NTM_CONFIRM_ROOT/tmux.sock" "$target"
        ;;
      *'#{@ntm_rotation_token}'*)
        tok=
        if [ -f "$NTM_CONFIRM_ROOT/token.${target#%}" ]; then IFS= read -r tok < "$NTM_CONFIRM_ROOT/token.${target#%}"; fi
        printf '[%s]\n' "$tok"
        ;;
      *) printf '%s\n' "$NTM_CONFIRM_WORKDIR" ;;
    esac
    ;;
  if-shell)
    for value do
      case "$value" in
        'set-option -p -u '*) : > "$NTM_CONFIRM_ROOT/token.${target#%}" ;;
        'set-option -p -t '*) printf '%s' "${value##* }" > "$NTM_CONFIRM_ROOT/token.${target#%}" ;;
      esac
    done
    ;;
  list-panes)
    prefix=
    case "$*" in *' -a '*) prefix=demo_NTM_SEP_ ;; esac
    if [ ! -f "$NTM_CONFIRM_ROOT/retired" ]; then
      pid=${NTM_CONFIRM_SOURCE_PID:-123}
      if [ "$NTM_CONFIRM_MODE" = changed-pid ]; then pid=456; fi
      index=1
      if [ -f "$NTM_CONFIRM_ROOT/created" ] && [ ! -f "$NTM_CONFIRM_ROOT/replacement-retired" ]; then index=2; fi
      token=
      if [ -f "$NTM_CONFIRM_ROOT/token.1" ]; then IFS= read -r token < "$NTM_CONFIRM_ROOT/token.1"; fi
      printf '%s%%1_NTM_SEP_%s_NTM_SEP_demo__cc_1_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$prefix" "$index" "$pid" "$token"
    fi
    if [ -f "$NTM_CONFIRM_ROOT/created" ] && [ ! -f "$NTM_CONFIRM_ROOT/replacement-retired" ]; then
      command=bash
      if [ -f "$NTM_CONFIRM_ROOT/launched" ]; then command=node; fi
      token=
      if [ -f "$NTM_CONFIRM_ROOT/token.99" ]; then IFS= read -r token < "$NTM_CONFIRM_ROOT/token.99"; fi
      printf '%s%%99_NTM_SEP_1_NTM_SEP_demo__cc_1_NTM_SEP_%s_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$prefix" "$command" "${NTM_CONFIRM_REPLACEMENT_PID:-321}" "$token"
    fi
    if [ -n "$prefix" ] && [ "$NTM_CONFIRM_MODE" = cross-session ]; then
      printf 'other_NTM_SEP_%%2_NTM_SEP_1_NTM_SEP_other__cc_1_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_456_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n'
    fi
    ;;
  capture-pane)
    if [ "$NTM_CONFIRM_MODE" = busy ]; then
      printf 'Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on\n'
    elif [ "$target" = '%99' ] && [ -f "$NTM_CONFIRM_ROOT/delivered" ]; then
      printf 'Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on\n'
    else
      if [ "$target" = '%1' ] && [ -f "$NTM_CONFIRM_ROOT/summary" ]; then cat "$NTM_CONFIRM_ROOT/summary"; fi
      ready
    fi
    ;;
  load-buffer) cat > "$NTM_CONFIRM_ROOT/buffer" ;;
  paste-buffer)
    if [ "$target" = '%1' ]; then
      start_marker=$(sed -n 's/.*\(NTM_START_[A-Za-z0-9]*\).*/\1/p' "$NTM_CONFIRM_ROOT/buffer")
      end_marker=$(sed -n 's/.*\(NTM_END_[A-Za-z0-9]*\).*/\1/p' "$NTM_CONFIRM_ROOT/buffer")
      if [ "$NTM_CONFIRM_MODE" = transcript ]; then
        text="$start_marker\n## Current Task\nContinue transcript-bound recovery\n## Progress\nOriginal context is preserved in the transcript.\n## Next Steps\nVerify the continuation.\n$end_marker"
        case "$NTM_CONFIRM_TRANSCRIPT_KIND" in
          user) printf '{"type":"user","sessionId":"%s","message":{"role":"user","content":[{"type":"text","text":"%s"}]}}\n' "$NTM_CONFIRM_SESSION_ID" "$text" >> "$NTM_CONFIRM_TRANSCRIPT" ;;
          tool) printf '{"type":"assistant","sessionId":"%s","message":{"role":"assistant","content":[{"type":"tool_use","id":"fixture","name":"Read","input":{"text":"%s"}}]}}\n' "$NTM_CONFIRM_SESSION_ID" "$text" >> "$NTM_CONFIRM_TRANSCRIPT" ;;
          *) printf '{"type":"assistant","sessionId":"%s","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}\n' "$NTM_CONFIRM_SESSION_ID" "$text" >> "$NTM_CONFIRM_TRANSCRIPT" ;;
        esac
        printf 'TRANSCRIPT_SUMMARY_WRITTEN\n' >> "$NTM_CONFIRM_ROOT/commands"
      else
        printf '%s\n' "$start_marker" > "$NTM_CONFIRM_ROOT/summary"
        printf '## Current Task\nContinue durable scheduler implementation\n## Progress\nScheduling state is persisted.\n## Next Steps\nAdd recovery tests.\n' >> "$NTM_CONFIRM_ROOT/summary"
        printf '%s\n' "$end_marker" >> "$NTM_CONFIRM_ROOT/summary"
      fi
    else
      cat "$NTM_CONFIRM_ROOT/buffer" > "$NTM_CONFIRM_ROOT/delivered"
      printf 'HANDOFF_DELIVERED\n' >> "$NTM_CONFIRM_ROOT/commands"
      if [ "$NTM_CONFIRM_MODE" = manifest-race ]; then cp "$NTM_CONFIRM_CHANGED_MANIFEST" "$NTM_CONFIRM_MANIFEST"; fi
      if [ "$NTM_CONFIRM_MODE" = handoff-unknown ]; then exit 1; fi
    fi
    ;;
  show-options)
    if [ -n "$NTM_CONFIRM_LAUNCH_RECORD" ]; then printf '%s\n' "$NTM_CONFIRM_LAUNCH_RECORD"; exit 0; fi
    printf 'invalid option: @ntm_agent_launch\n' >&2; exit 1 ;;
  split-window)
    if [ "$NTM_CONFIRM_MODE" = launch-failure ]; then exit 1; fi
    printf '1' > "$NTM_CONFIRM_ROOT/created"
    printf '%%99\n'
    ;;
  send-keys)
    case "$*" in
      *'/compact'*) printf '%s\n' "$NTM_CONFIRM_COMPACTED_LINE" > "$NTM_CONFIRM_TRANSCRIPT" ;;
    esac
    if [ "$target" = '%99' ]; then
      if [ ! -f "$NTM_CONFIRM_ROOT/launched" ] && [ -n "$NTM_CONFIRM_ASSIGNMENTS" ]; then
        [ -s "$NTM_CONFIRM_ROOT/token.1" ] && [ -s "$NTM_CONFIRM_ROOT/token.99" ] || exit 1
        grep -q '"target_pane": "%99"' "$NTM_CONFIRM_ASSIGNMENTS" || exit 1
        if [ -n "$NTM_CONFIRM_IDENTITY" ]; then
          [ -f "$NTM_CONFIRM_IDENTITY" ] && [ "$(cat "$NTM_CONFIRM_IDENTITY")" = BlueLake ] || exit 1
        fi
        printf 'OWNERSHIP_BEFORE_LAUNCH\n' >> "$NTM_CONFIRM_ROOT/commands"
      fi
      printf '1' > "$NTM_CONFIRM_ROOT/launched"
    fi
    ;;
  kill-pane)
    if [ "$target" = '%1' ]; then printf '1' > "$NTM_CONFIRM_ROOT/retired"; fi
    if [ "$target" = '%99' ]; then
      if [ "$NTM_CONFIRM_KILL_FAILURE" = 1 ]; then exit 1; fi
      if [ "$NTM_CONFIRM_KEEP_REPLACEMENT" != 1 ]; then printf '1' > "$NTM_CONFIRM_ROOT/replacement-retired"; fi
    fi
    ;;
esac
`

const contextConfirmKeyedTmuxFixture = `#!/bin/sh
target=
bufname=
previous=
for value do
  if [ "$previous" = -t ]; then target="$value"; fi
  if [ "$previous" = -b ]; then bufname="$value"; fi
  previous="$value"
done
ready() { printf 'Welcome to Claude Code\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n'; }
read_val() {
  if [ -f "$1" ]; then IFS= read -r _rv < "$1"; printf '%s' "$_rv"; fi
}
case "$1" in
  -V)
    echo 'tmux 3.4'
    exit 0
    ;;
  load-buffer)
    cat > "$NTM_CONFIRM_CASES_ROOT/buf-${bufname:-default}"
    exit 0
    ;;
  delete-buffer)
    exit 0
    ;;
esac
lookup_key="${target#=}"
lookup_key="${lookup_key%%:*}"
case_dir=
if [ -n "$lookup_key" ] && [ -f "$NTM_CONFIRM_CASES_ROOT/by-target/$lookup_key" ]; then
  IFS= read -r case_dir < "$NTM_CONFIRM_CASES_ROOT/by-target/$lookup_key"
fi
if [ -n "$case_dir" ] && [ -d "$case_dir" ]; then
  printf '%s\n' "$*" >> "$case_dir/commands"
fi
emit_case_panes() {
  _cd="$1"
  _all="$2"
  [ -f "$_cd/session" ] || return 0
  _sess=$(read_val "$_cd/session")
  _agent=$(read_val "$_cd/agent_id")
  _oldnum=$(read_val "$_cd/oldnum")
  _newnum=$(read_val "$_cd/newnum")
  _mode=$(read_val "$_cd/mode")
  _prefix=
  if [ "$_all" = 1 ]; then _prefix="${_sess}_NTM_SEP_"; fi
  if [ ! -f "$_cd/retired" ]; then
    _pid=$(read_val "$_cd/source-pid")
    if [ -z "$_pid" ]; then _pid=123; fi
    if [ "$_mode" = changed-pid ]; then _pid=456; fi
    _idx=1
    if [ -f "$_cd/created" ] && [ ! -f "$_cd/replacement-retired" ]; then _idx=2; fi
    _tok=$(read_val "$_cd/token.${_oldnum}")
    printf '%s%%%s_NTM_SEP_%s_NTM_SEP_%s_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$_prefix" "$_oldnum" "$_idx" "$_agent" "$_pid" "$_tok"
  fi
  if [ -f "$_cd/created" ] && [ ! -f "$_cd/replacement-retired" ]; then
    _cmd=bash
    if [ -f "$_cd/launched" ]; then _cmd=node; fi
    _tok=$(read_val "$_cd/token.${_newnum}")
    _rpid=$(read_val "$_cd/replacement-pid")
    if [ -z "$_rpid" ]; then _rpid=321; fi
    printf '%s%%%s_NTM_SEP_1_NTM_SEP_%s_NTM_SEP_%s_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_%s_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0_NTM_SEP_[%s]\n' "$_prefix" "$_newnum" "$_agent" "$_cmd" "$_rpid" "$_tok"
  fi
  if [ "$_all" = 1 ] && [ "$_mode" = cross-session ]; then
    printf 'other_NTM_SEP_%%2_NTM_SEP_1_NTM_SEP_other__cc_1_NTM_SEP_node_NTM_SEP_120_NTM_SEP_40_NTM_SEP_0_NTM_SEP_456_NTM_SEP_0_NTM_SEP_cc_NTM_SEP__NTM_SEP__NTM_SEP_0\n'
  fi
}
case "$1" in
  list-windows) printf '0\n'; exit 0 ;;
  has-session)
    [ -n "$case_dir" ] && [ -d "$case_dir" ] || exit 1
    exit 0
    ;;
  list-panes)
    case " $* " in
      *' -a '*)
        for _d in "$NTM_CONFIRM_CASES_ROOT/cases"/*; do
          [ -d "$_d" ] && emit_case_panes "$_d" 1
        done
        exit 0
        ;;
    esac
    ;;
esac
if [ -z "$case_dir" ] || [ ! -d "$case_dir" ]; then
  exit 2
fi
case "$1" in
  display-message)
    case "$*" in
      *'#{socket_path}'*)
        printf '%s\t31415\tcontext-confirm-test\t%s\n' "$NTM_CONFIRM_CASES_ROOT/tmux.sock" "$target"
        ;;
      *'#{@ntm_rotation_token}'*)
        tok=$(read_val "$case_dir/token.${target#%}")
        printf '[%s]\n' "$tok"
        ;;
      *)
        printf '%s\n' "$(read_val "$case_dir/workdir")"
        ;;
    esac
    ;;
  if-shell)
    for value do
      _tok_tmp="$case_dir/.token.${target#%}.$$.tmp"
      case "$value" in
        'set-option -p -u '*) : > "$_tok_tmp" && mv -f "$_tok_tmp" "$case_dir/token.${target#%}" ;;
        'set-option -p -t '*) printf '%s' "${value##* }" > "$_tok_tmp" && mv -f "$_tok_tmp" "$case_dir/token.${target#%}" ;;
      esac
    done
    ;;
  list-panes)
    emit_case_panes "$case_dir" 0
    ;;
  capture-pane)
    _mode=$(read_val "$case_dir/mode")
    _oldnum=$(read_val "$case_dir/oldnum")
    _newnum=$(read_val "$case_dir/newnum")
    if [ "$target" = "%${_oldnum}" ] && [ "$(read_val "$case_dir/source-jobs")" = 1 ]; then
      printf '❯\n⏵⏵ bypass permissions on · 1 shell, 1 monitor · ↓ to manage\n'
    elif [ "$_mode" = busy ]; then
      printf 'Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on\n'
    elif [ "$target" = "%${_newnum}" ] && [ -f "$case_dir/delivered" ]; then
      printf 'Welcome to Claude Code\n✻ Sautéing… (ctrl+c to interrupt · 12s · thinking)\n────────────────────────\n❯ \n────────────────────────\n  ⏵⏵ bypass permissions on\n'
    else
      if [ "$target" = "%${_oldnum}" ] && [ -f "$case_dir/summary" ]; then cat "$case_dir/summary"; fi
      ready
    fi
    ;;
  paste-buffer)
    _mode=$(read_val "$case_dir/mode")
    _oldnum=$(read_val "$case_dir/oldnum")
    _buf="$NTM_CONFIRM_CASES_ROOT/buf-${bufname:-default}"
    if [ "$target" = "%${_oldnum}" ]; then
      start_marker=$(sed -n 's/.*\(NTM_START_[A-Za-z0-9]*\).*/\1/p' "$_buf")
      end_marker=$(sed -n 's/.*\(NTM_END_[A-Za-z0-9]*\).*/\1/p' "$_buf")
      if [ "$_mode" = transcript ]; then
        _tkind=$(read_val "$case_dir/transcript-kind")
        _tsid=$(read_val "$case_dir/session-id")
        _tpath=$(read_val "$case_dir/transcript")
        text="$start_marker\n## Current Task\nContinue transcript-bound recovery\n## Progress\nOriginal context is preserved in the transcript.\n## Next Steps\nVerify the continuation.\n$end_marker"
        case "$_tkind" in
          user) printf '{"type":"user","sessionId":"%s","message":{"role":"user","content":[{"type":"text","text":"%s"}]}}\n' "$_tsid" "$text" >> "$_tpath" ;;
          tool) printf '{"type":"assistant","sessionId":"%s","message":{"role":"assistant","content":[{"type":"tool_use","id":"fixture","name":"Read","input":{"text":"%s"}}]}}\n' "$_tsid" "$text" >> "$_tpath" ;;
          *) printf '{"type":"assistant","sessionId":"%s","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}\n' "$_tsid" "$text" >> "$_tpath" ;;
        esac
        printf 'TRANSCRIPT_SUMMARY_WRITTEN\n' >> "$case_dir/commands"
      else
        printf '%s\n' "$start_marker" > "$case_dir/summary"
        printf '## Current Task\nContinue durable scheduler implementation\n## Progress\nScheduling state is persisted.\n## Next Steps\nAdd recovery tests.\n' >> "$case_dir/summary"
        printf '%s\n' "$end_marker" >> "$case_dir/summary"
      fi
    else
      cat "$_buf" > "$case_dir/delivered"
      printf 'HANDOFF_DELIVERED\n' >> "$case_dir/commands"
      if [ "$_mode" = manifest-race ]; then
        cp "$(read_val "$case_dir/changed-manifest-path")" "$(read_val "$case_dir/manifest-path")"
      fi
      if [ "$_mode" = handoff-unknown ]; then exit 1; fi
    fi
    ;;
  show-options) printf 'invalid option: @ntm_agent_launch\n' >&2; exit 1 ;;
  split-window)
    _mode=$(read_val "$case_dir/mode")
    _newnum=$(read_val "$case_dir/newnum")
    if [ "$_mode" = launch-failure ]; then exit 1; fi
    printf '1' > "$case_dir/created"
    printf '%%%s\n' "$_newnum"
    ;;
  send-keys)
    _newnum=$(read_val "$case_dir/newnum")
    case "$*" in
      *'/compact'*) printf '%s\n' "$(read_val "$case_dir/compacted")" > "$(read_val "$case_dir/transcript")" ;;
    esac
    if [ "$target" = "%${_newnum}" ]; then
      _asgn=$(read_val "$case_dir/assignments")
      if [ ! -f "$case_dir/launched" ] && [ -n "$_asgn" ]; then
        _oldnum=$(read_val "$case_dir/oldnum")
        [ -s "$case_dir/token.${_oldnum}" ] && [ -s "$case_dir/token.${_newnum}" ] || exit 1
        grep -q "\"target_pane\": \"%${_newnum}\"" "$_asgn" || exit 1
        _ident=$(read_val "$case_dir/identity")
        if [ -n "$_ident" ]; then
          [ -f "$_ident" ] && [ "$(cat "$_ident")" = BlueLake ] || exit 1
        fi
        printf 'OWNERSHIP_BEFORE_LAUNCH\n' >> "$case_dir/commands"
      fi
      printf '1' > "$case_dir/launched"
    fi
    ;;
  kill-pane)
    _oldnum=$(read_val "$case_dir/oldnum")
    _newnum=$(read_val "$case_dir/newnum")
    if [ "$target" = "%${_oldnum}" ]; then printf '1' > "$case_dir/retired"; fi
    if [ "$target" = "%${_newnum}" ]; then
      if [ "$(read_val "$case_dir/kill-failure")" = 1 ]; then exit 1; fi
      if [ "$(read_val "$case_dir/keep-replacement")" != 1 ]; then printf '1' > "$case_dir/replacement-retired"; fi
    fi
    ;;
  select-pane|set-option|resize-pane|rename-window|select-layout)
    ;;
  *)
    echo "unexpected tmux action: $*" >&2
    exit 2
    ;;
esac
`

type rotateTestOrchestrator struct {
	terminateErr   error
	waitErr        error
	startErr       error
	startErrors    map[string]error
	prompt         func(string) error
	preflight      func(context.Context, string) (auth.RestartTargetCheck, error)
	prepareLaunch  func(context.Context, auth.RestartContext) (auth.RestartLaunch, error)
	afterTerminate func(string)
	afterWait      func(string)
	afterStart     func(auth.RestartContext)
	terminated     int
	waited         int
	prompted       int
	started        int
	prepared       []auth.RestartContext
	restarts       []auth.RestartContext
}

func (o *rotateTestOrchestrator) BindPane(tmux.Pane) error { return nil }

func (o *rotateTestOrchestrator) PreflightRestart(ctx context.Context, paneID string) (auth.RestartTargetCheck, error) {
	if o.preflight != nil {
		return o.preflight(ctx, paneID)
	}
	return func(context.Context) (bool, error) { return false, nil }, nil
}

func (o *rotateTestOrchestrator) TerminateSession(paneID, _ string) error {
	o.terminated++
	if o.afterTerminate != nil {
		o.afterTerminate(paneID)
	}
	return o.terminateErr
}

func (o *rotateTestOrchestrator) WaitForShellPrompt(paneID string, _ time.Duration) error {
	o.waited++
	if o.afterWait != nil {
		o.afterWait(paneID)
	}
	return o.waitErr
}

func (o *rotateTestOrchestrator) PromptBrowserAuth(email string) error {
	o.prompted++
	if o.prompt != nil {
		return o.prompt(email)
	}
	return nil
}

func (o *rotateTestOrchestrator) PrepareNewAgentSession(ctx context.Context, restart auth.RestartContext) (auth.RestartLaunch, error) {
	o.prepared = append(o.prepared, restart)
	if o.prepareLaunch != nil {
		return o.prepareLaunch(ctx, restart)
	}
	return func(launchCtx context.Context) error {
		if err := launchCtx.Err(); err != nil {
			return err
		}
		return o.StartNewAgentSession(restart)
	}, nil
}

func (o *rotateTestOrchestrator) StartNewAgentSession(ctx auth.RestartContext) error {
	o.started++
	o.restarts = append(o.restarts, ctx)
	if o.afterStart != nil {
		o.afterStart(ctx)
	}
	if err := o.startErrors[ctx.PaneID]; err != nil {
		return err
	}
	return o.startErr
}

func TestRotateCmdValidation(t *testing.T) {
	tests := []struct {
		name                     string
		args                     []string
		flags                    map[string]string
		wantError                string
		wantErrorAny             []string
		skipIfAutoSelectPossible bool // Skip if exactly one session is running (auto-select applies)
	}{
		{
			name:                     "missing session and not in tmux",
			args:                     []string{},
			wantError:                "session",
			skipIfAutoSelectPossible: true, // Session auto-selected when only one exists
		},
		{
			name: "missing pane index",
			args: []string{"mysession"},
			wantErrorAny: []string{
				"pane index required",
				"session", // session may not exist in shared tmux environment
			},
		},
		{
			name: "dry run requires valid session/pane",
			args: []string{"mysession"},
			flags: map[string]string{
				"pane":    "0",
				"dry-run": "true",
			},
			// Dry run still needs to look up pane info, which fails without tmux
			wantErrorAny: []string{
				"getting panes",
				"session", // session may not exist in shared tmux environment
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Change to a temp dir to prevent CWD-based session inference
			tmpDir := t.TempDir()
			oldWd, _ := os.Getwd()
			if err := os.Chdir(tmpDir); err != nil {
				t.Fatalf("chdir failed: %v", err)
			}
			defer os.Chdir(oldWd)

			// Unset TMUX env var to prevent auto-detection from environment
			oldTmux := os.Getenv("TMUX")
			os.Unsetenv("TMUX")
			defer os.Setenv("TMUX", oldTmux)

			if tt.skipIfAutoSelectPossible && sessionAutoSelectPossible() {
				t.Skip("Skipping: exactly one tmux session running (auto-selection applies)")
			}

			cmd := newRotateCmd()
			// Redirect output to buffer to ensure non-interactive mode
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)

			// Set args
			if len(tt.args) > 0 {
				cmd.SetArgs(tt.args)
			} else {
				cmd.SetArgs([]string{})
			}

			// Set flags
			for k, v := range tt.flags {
				_ = cmd.Flags().Set(k, v)
			}

			// Execute
			err := cmd.Execute()

			if tt.wantError != "" || len(tt.wantErrorAny) > 0 {
				if err == nil {
					if tt.wantError != "" {
						t.Errorf("expected error containing %q, got nil", tt.wantError)
					} else {
						t.Errorf("expected error containing one of %q, got nil", tt.wantErrorAny)
					}
				} else if !errorMatchesAny(err.Error(), append(tt.wantErrorAny, tt.wantError)) {
					if tt.wantError != "" {
						t.Errorf("expected error containing %q, got %q", tt.wantError, err.Error())
					} else {
						t.Errorf("expected error containing one of %q, got %q", tt.wantErrorAny, err.Error())
					}
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestRotatePreserveContextRejectsUnsafeFlagsBeforeScanning(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		flags      []string
	}{
		{"batch", "--all-limited", []string{"--all-limited"}},
		{"batch preview", "--all-limited", []string{"--all-limited", "--dry-run"}},
		{"forced", "--force", []string{"--force"}},
		{"forced preview", "--force", []string{"--force", "--dry-run"}},
		{"zero timeout", "--timeout must be positive", []string{"--timeout=0"}},
		{"negative timeout", "--timeout must be positive", []string{"--timeout=-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callsPath := setupQuotaCommandTransport(t, []quotaCommandPane{{index: 1, agentType: tmux.AgentClaude}})
			cmd := newRotateCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{"scan", "--pane=1", "--preserve-context"}, tc.flags...))
			if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("rotation error = %v, want %q", err, tc.want)
			}
			calls, err := os.ReadFile(callsPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 0 {
				t.Fatalf("invalid rotation reached tmux: %s", calls)
			}
		})
	}
}

func TestRotateCanceledCommandDoesNotScan(t *testing.T) {
	callsPath := setupQuotaCommandTransport(t, []quotaCommandPane{{index: 1, agentType: tmux.AgentClaude}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := newRotateCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"scan", "--pane=1", "--preserve-context"})
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("rotation error = %v, want context cancellation", err)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("canceled rotation reached tmux: %s", calls)
	}
}

type reauthRotationTestOrchestrator func(context.Context, string, time.Duration, string, func(auth.AuthResult)) error

func (f reauthRotationTestOrchestrator) ExecuteReauthStrategy(ctx context.Context, paneID string, timeout time.Duration, continuation string, progress func(auth.AuthResult)) error {
	return f(ctx, paneID, timeout, continuation, progress)
}

func TestRotatePreserveContextCommandUsesCallerContext(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		cancel       bool
	}{
		{"success with default continuation", "", false},
		{"cancellation with configured continuation", "Resume the original task safely.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupQuotaCommandTransport(t, []quotaCommandPane{{index: 1, agentType: tmux.AgentClaude}})
			previousFactory, previousCfg := newReauthRotationOrchestrator, cfg
			t.Cleanup(func() {
				newReauthRotationOrchestrator, cfg = previousFactory, previousCfg
			})
			cfg = &config.Config{}
			cfg.Rotation.ContinuationPrompt = tc.prompt
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			calls := 0
			newReauthRotationOrchestrator = func(gotCfg *config.Config) reauthRotationOrchestrator {
				if gotCfg != cfg {
					t.Fatal("rotation did not use the active configuration")
				}
				return reauthRotationTestOrchestrator(func(gotCtx context.Context, paneID string, timeout time.Duration, continuation string, progress func(auth.AuthResult)) error {
					calls++
					if gotCtx != ctx || paneID != "%1" || timeout != 7*time.Second {
						t.Fatalf("rotation changed caller context or target: ctx=%v pane=%q timeout=%s", gotCtx == ctx, paneID, timeout)
					}
					wantPrompt := tc.prompt
					if wantPrompt == "" {
						wantPrompt = rotation.GetProvider("claude").ContinuationPrompt()
					}
					if continuation != wantPrompt || progress == nil {
						t.Fatalf("continuation = %q, want %q; progress callback missing = %v", continuation, wantPrompt, progress == nil)
					}
					if tc.cancel {
						cancel()
						return gotCtx.Err()
					}
					return nil
				})
			}
			cmd := newRotateCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"scan", "--pane=1", "--preserve-context", "--timeout=7"})
			out, err := captureStdout(t, func() error { return cmd.ExecuteContext(ctx) })
			if tc.cancel {
				if !errors.Is(err, context.Canceled) || strings.Contains(out, "Re-auth complete!") {
					t.Fatalf("canceled re-auth reported completion: err=%v output=%s", err, out)
				}
			} else if err != nil || !strings.Contains(out, "Re-auth complete!") {
				t.Fatalf("re-auth did not report success: err=%v output=%s", err, out)
			}
			if calls != 1 {
				t.Fatalf("re-auth engine invoked %d times, want one", calls)
			}
		})
	}
}

func errorMatchesAny(err string, matches []string) bool {
	for _, match := range matches {
		if match == "" {
			continue
		}
		if strings.Contains(err, match) {
			return true
		}
	}
	return false
}

func TestQuotaProviderForAgentType_CanonicalizesAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		agentType tmux.AgentType
		want      quota.Provider
		ok        bool
	}{
		{name: "claude alias", agentType: tmux.AgentType("claude_code"), want: quota.ProviderClaude, ok: true},
		{name: "codex alias", agentType: tmux.AgentType("openai-codex"), want: quota.ProviderCodex, ok: true},
		{name: "gemini alias", agentType: tmux.AgentType("google-gemini"), want: quota.ProviderGemini, ok: true},
		{name: "omp is reported, not skipped", agentType: tmux.AgentType("oh-my-pi"), want: quota.ProviderOmp, ok: true},
		{name: "unsupported cursor", agentType: tmux.AgentCursor, ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := quotaProviderForAgentType(tt.agentType)
			if ok != tt.ok {
				t.Fatalf("quotaProviderForAgentType(%q) ok = %v, want %v", tt.agentType, ok, tt.ok)
			}
			if got != tt.want {
				t.Fatalf("quotaProviderForAgentType(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

func TestNormalizedProviderName_CanonicalizesFallbacks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		agentType tmux.AgentType
		want      string
	}{
		{name: "claude alias", agentType: tmux.AgentType("claude_code"), want: "claude"},
		{name: "codex alias", agentType: tmux.AgentType("openai-codex"), want: "codex"},
		{name: "gemini alias", agentType: tmux.AgentType("google-gemini"), want: "gemini"},
		{name: "windsurf short alias", agentType: tmux.AgentType("ws"), want: "windsurf"},
		{name: "unknown falls back raw", agentType: tmux.AgentType("mystery"), want: "mystery"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizedProviderName(tt.agentType); got != tt.want {
				t.Fatalf("normalizedProviderName(%q) = %q, want %q", tt.agentType, got, tt.want)
			}
		})
	}
}

func TestResolveRotationProjectDirRejectsWorkspaceFallbackForExplicitSession(t *testing.T) {
	isolateSessionAgentStorage(t)
	session := "ntm-rotate-explicit-missing-project-test"

	origCfg := cfg
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		cfg = origCfg
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	projectsBase := t.TempDir()
	cfg = &config.Config{ProjectsBase: projectsBase}

	cwdRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwdRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwdRepo); err != nil {
		t.Fatal(err)
	}

	_, err := resolveRotationProjectDir(t.Context(), session, false)
	if err == nil {
		t.Fatal("expected missing session project error")
	}
	if !strings.Contains(err.Error(), "getting project root failed") {
		t.Fatalf("expected project root error, got %v", err)
	}
}

func TestResolveRotationProjectDirAllowsWorkspaceFallbackForInferredSession(t *testing.T) {
	isolateSessionAgentStorage(t)

	origCfg := cfg
	origDir, _ := os.Getwd()
	t.Cleanup(func() {
		cfg = origCfg
		if err := os.Chdir(origDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	projectsBase := canonicalTempDir(t)
	cfg = &config.Config{ProjectsBase: projectsBase}

	cwdRepo := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(cwdRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwdRepo); err != nil {
		t.Fatal(err)
	}

	got, err := resolveRotationProjectDir(t.Context(), "ntm", true)
	if err != nil {
		t.Fatalf("resolveRotationProjectDir() error = %v", err)
	}
	if got != cwdRepo {
		t.Fatalf("resolveRotationProjectDir() = %q, want %q", got, cwdRepo)
	}
}

func setupRotateAllLimitedTest(t *testing.T, panes []tmux.Pane, orch *rotateTestOrchestrator) string {
	t.Helper()
	isolateSessionAgentStorage(t)

	previousGetPanes := rotateGetPanes
	previousRead := rotateReadVisibleQuota
	previousOrchestrator := newRotateOrchestrator
	previousCfg := cfg
	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rotateGetPanes = previousGetPanes
		rotateReadVisibleQuota = previousRead
		newRotateOrchestrator = previousOrchestrator
		cfg = previousCfg
		if err := os.Chdir(previousDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})

	workspace := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workspace); err != nil {
		t.Fatal(err)
	}
	cfg = config.Default()
	cfg.ProjectsBase = canonicalTempDir(t)
	// Expose the fake server's physical identity to the real shared lifecycle
	// coordinator. All other requests still fail, including explicit-session
	// project resolution; no test consults a developer's tmux.
	serverDir := t.TempDir()
	stub := filepath.Join(serverDir, "tmux")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = display-message ] && [ \"$2\" = -p ] && [ \"$3\" = -t ] && [ \"$5\" = '#{socket_path}\t#{pid}\t#{host}\t#{pane_id}' ]; then\n" +
		"  printf '%s\\t31415\\tbatch-rotation-test\\t%s\\n' " + tmux.ShellQuote(filepath.Join(serverDir, "server.sock")) + " \"$4\"\n" +
		"  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", stub)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(serverDir, "cache"))
	rotateGetPanes = func(string) ([]tmux.Pane, error) {
		return append([]tmux.Pane(nil), panes...), nil
	}
	rotateReadVisibleQuota = func(context.Context, tmux.Pane, quota.Provider) (*quota.QuotaInfo, error) {
		return &quota.QuotaInfo{IsLimited: true}, nil
	}
	newRotateOrchestrator = func(*config.Config) rotationOrchestrator { return orch }
	return workspace
}

func TestRotateAllLimitedStopsBeforeRelaunchWhenTerminationFails(t *testing.T) {
	orch := &rotateTestOrchestrator{terminateErr: errors.New("interrupt failed")}
	setupRotateAllLimitedTest(t, []tmux.Pane{{ID: "%11", PID: 40011, Index: 1, Title: "limited", Type: tmux.AgentClaude}}, orch)

	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if err == nil || !strings.Contains(err.Error(), "terminate limited pane 1 (%11)") {
		t.Fatalf("rotateAllLimited() error = %v, want termination context", err)
	}
	if orch.terminated != 1 || orch.waited != 0 || orch.prompted != 1 || orch.started != 0 {
		t.Fatalf("orchestrator calls = terminate:%d wait:%d prompt:%d start:%d, want 1:0:1:0", orch.terminated, orch.waited, orch.prompted, orch.started)
	}
}

func TestRotateAllLimitedFinishesStoppedPaneAfterCancellation(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%7801", PID: 47801, Index: 1, Title: "first", Type: tmux.AgentClaude},
		{ID: "%7802", PID: 47802, Index: 2, Title: "second", Type: tmux.AgentCodex},
	}
	orch := &rotateTestOrchestrator{}
	setupRotateAllLimitedTest(t, panes, orch)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	orch.afterTerminate = func(paneID string) {
		if paneID != panes[0].ID {
			t.Fatalf("cancellation stopped another pane: %s", paneID)
		}
		cancel()
	}

	err := rotateAllLimited(ctx, "proj", "backup@example.com", false, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("rotation returned %v, want caller cancellation after recovery", err)
	}
	if orch.terminated != 1 || orch.waited != 1 || orch.prompted != 1 ||
		len(orch.restarts) != 1 || orch.restarts[0].PaneID != panes[0].ID {
		t.Fatalf("cancellation stranded the stopped pane or stopped its sibling: %+v", orch)
	}
	fsm := rotation.DefaultLifecycleCoordinator()
	completed, _ := fsm.Snapshot(panes[0].ID)
	untouched, _ := fsm.Snapshot(panes[1].ID)
	if completed.State != rotation.StateIdle || completed.LastCheckpoint != "completed" ||
		untouched.State != rotation.StateIdle || untouched.LastCheckpoint != "aborted" ||
		fsm.IsActive(panes[0].ID) || fsm.IsActive(panes[1].ID) {
		t.Fatalf("cancellation confused recovered and untouched panes: %+v / %+v", completed, untouched)
	}
}

func TestRotateAllLimitedPreparesRelaunchesBeforeStopping(t *testing.T) {
	for i, tc := range []struct {
		name      string
		wantError string
	}{
		{name: "later pane model cannot be preserved", wantError: "model override"},
		{name: "later pane template becomes invalid during confirmation", wantError: "generating command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7820+2*i), PID: 47820 + 2*i, Index: 1, Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7821+2*i), PID: 47821 + 2*i, Index: 2, Type: tmux.AgentCodex},
			}
			if tc.wantError == "model override" {
				panes[1].Variant = "fast"
			}
			orch := &rotateTestOrchestrator{}
			workspace := setupRotateAllLimitedTest(t, panes, orch)
			switch tc.wantError {
			case "model override":
				cfg.Agents.Codex = "codex"
			case "generating command":
				orch.prompt = func(string) error {
					cfg.Agents.Codex = "codex {{.Model"
					return nil
				}
			}
			// Render real templates inside the preparation seam while keeping
			// process observations isolated. The later pane's configuration
			// error must prevent the first pane from ever reaching shutdown.
			orch.prepareLaunch = func(ctx context.Context, restart auth.RestartContext) (auth.RestartLaunch, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				template := cfg.Agents.Claude
				if restart.AgentType == string(tmux.AgentCodex) {
					template = cfg.Agents.Codex
				}
				_, err := config.GenerateAgentCommand(template, config.AgentTemplateVars{
					AgentType: restart.AgentType, Model: cfg.Models.GetModelName(restart.AgentType, restart.ModelAlias),
					ModelAlias: restart.ModelAlias, ModelRequested: restart.ModelAlias != "",
					SessionName: restart.SessionName, PaneIndex: restart.PaneIndex, ProjectDir: restart.ProjectDir,
				})
				if err != nil {
					return nil, fmt.Errorf("generating command: %w", err)
				}
				return func(launchCtx context.Context) error {
					if err := launchCtx.Err(); err != nil {
						return err
					}
					return orch.StartNewAgentSession(restart)
				}, nil
			}
			// Exercise Cobra's real --all-limited path and session resolution.
			stub := filepath.Join(t.TempDir(), "tmux")
			sessionRow := strings.Join([]string{"proj", "1", "0", "1700000000", workspace}, tmux.FieldSeparator)
			script := "#!/bin/sh\nif [ \"$1\" = list-sessions ]; then\n" +
				"  printf '%s\\n' " + tmux.ShellQuote(sessionRow) + "\n  exit 0\nfi\n" +
				"exec " + tmux.ShellQuote(os.Getenv("NTM_TMUX_BINARY")) + " \"$@\"\n"
			if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", stub)
			cmd := newRotateCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--all-limited", "--account=backup@example.com"})
			err := cmd.ExecuteContext(t.Context())
			wantTarget := fmt.Sprintf("prepare limited pane %d (%s)", panes[1].Index, panes[1].ID)
			if err == nil || !strings.Contains(err.Error(), wantTarget) ||
				!strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("rotation error = %v, want %s preparation failure (%s)", err, wantTarget, tc.wantError)
			}
			if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 1 || orch.started != 0 ||
				len(orch.prepared) != len(panes) {
				t.Fatalf("invalid relaunch stranded agents or escaped preparation: %+v", orch)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			for _, pane := range panes {
				snapshot, ok := fsm.Snapshot(pane.ID)
				if !ok || snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "aborted" || fsm.IsActive(pane.ID) {
					t.Fatalf("preparation failure retained untouched pane %s: %+v", pane.ID, snapshot)
				}
			}
		})
	}
}

func TestRotateAllLimitedRejectsMissingPreparedLaunch(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%7841", PID: 47841, Index: 1, Type: tmux.AgentClaude},
		{ID: "%7842", PID: 47842, Index: 2, Type: tmux.AgentCodex},
	}
	orch := &rotateTestOrchestrator{}
	setupRotateAllLimitedTest(t, panes, orch)
	orch.prepareLaunch = func(_ context.Context, restart auth.RestartContext) (auth.RestartLaunch, error) {
		if restart.PaneID == panes[1].ID {
			return nil, nil
		}
		return func(context.Context) error { return orch.StartNewAgentSession(restart) }, nil
	}
	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if err == nil || !strings.Contains(err.Error(), "returned no relaunch") ||
		orch.terminated != 0 || orch.waited != 0 || orch.prompted != 1 || orch.started != 0 {
		t.Fatalf("missing relaunch reached pane mutation: err=%v calls=%+v", err, orch)
	}
	for _, pane := range panes {
		if rotation.DefaultLifecycleCoordinator().IsActive(pane.ID) {
			t.Fatalf("missing launch retained pane %s lifecycle lease", pane.ID)
		}
	}
}

func TestRotateAllLimitedStopsBeforeRelaunchWhenShellIsNotReady(t *testing.T) {
	orch := &rotateTestOrchestrator{waitErr: errors.New("shell still running")}
	setupRotateAllLimitedTest(t, []tmux.Pane{{ID: "%12", PID: 40012, Index: 2, Title: "limited", Type: tmux.AgentCodex}}, orch)

	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if err == nil || !strings.Contains(err.Error(), "wait for shell prompt in limited pane 2 (%12)") {
		t.Fatalf("rotateAllLimited() error = %v, want shell-readiness context", err)
	}
	if orch.terminated != 1 || orch.waited != 1 || orch.prompted != 1 || orch.started != 0 {
		t.Fatalf("orchestrator calls = terminate:%d wait:%d prompt:%d start:%d, want 1:1:1:0", orch.terminated, orch.waited, orch.prompted, orch.started)
	}
}

func TestRotateAllLimitedKeepsOtherAgentsRunningWhenShellIsNotReady(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%10", PID: 40010, Index: 1, Type: tmux.AgentCodex},
		{ID: "%12", PID: 40012, Index: 2, Type: tmux.AgentCodex},
		{ID: "%15", PID: 40015, Index: 3, Type: tmux.AgentClaude},
	}
	orch := &rotateTestOrchestrator{}
	orch.afterWait = func(id string) {
		if id == "%12" {
			orch.waitErr = errors.New("shell still running")
		}
	}
	setupRotateAllLimitedTest(t, panes, orch)

	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if err == nil || !strings.Contains(err.Error(), "wait for shell prompt in limited pane 2 (%12)") {
		t.Fatalf("rotateAllLimited() error = %v, want shell-readiness context", err)
	}
	if orch.terminated != 2 || orch.waited != 2 || orch.prompted != 1 || len(orch.restarts) != 1 || orch.restarts[0].PaneID != "%10" {
		t.Fatalf("waiting for the second pane affected the first or third: %+v", orch)
	}
	fsm := rotation.DefaultLifecycleCoordinator()
	for i, checkpoint := range []string{"completed", "wait_for_shell", "aborted"} {
		state, ok := fsm.Snapshot(panes[i].ID)
		if !ok || state.LastCheckpoint != checkpoint || fsm.IsActive(panes[i].ID) {
			t.Fatalf("pane %s lifecycle = %+v, want %s", panes[i].ID, state, checkpoint)
		}
	}
}

func TestRotateAllLimitedReportsRestartFailure(t *testing.T) {
	restartErr := errors.New("relaunch failed")
	orch := &rotateTestOrchestrator{startErr: restartErr}
	panes := []tmux.Pane{
		{ID: "%13", PID: 40013, Index: 3, Title: "limited claude", Type: tmux.AgentClaude},
		{ID: "%14", PID: 40014, Index: 4, Title: "limited codex", Type: tmux.AgentCodex},
	}
	setupRotateAllLimitedTest(t, panes, orch)

	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if !errors.Is(err, restartErr) {
		t.Fatalf("rotateAllLimited() error = %v, want wrapped %v", err, restartErr)
	}
	if orch.terminated != 2 || orch.waited != 2 || orch.prompted != 1 || orch.started != 2 {
		t.Fatalf("orchestrator calls = terminate:%d wait:%d prompt:%d start:%d, want 2:2:1:2", orch.terminated, orch.waited, orch.prompted, orch.started)
	}
	for _, pane := range panes {
		snapshot, ok := rotation.DefaultLifecycleCoordinator().Snapshot(pane.ID)
		if !ok || snapshot.State != rotation.StateFailedRecoverable || snapshot.LastCheckpoint != "start_new_session" {
			t.Fatalf("failed restart for %s lost its recovery checkpoint: %+v", pane.ID, snapshot)
		}
	}
}

func TestRotateAllLimitedResolvesProjectBeforeStoppingAgents(t *testing.T) {
	orch := &rotateTestOrchestrator{}
	setupRotateAllLimitedTest(t, []tmux.Pane{{ID: "%7001", PID: 47001, Index: 1, Title: "limited", Type: tmux.AgentClaude}}, orch)

	err := rotateAllLimited(t.Context(), "ntm-rotation-missing-project-test", "backup@example.com", false, false)
	if err == nil || !strings.Contains(err.Error(), "getting project root failed") {
		t.Fatalf("rotateAllLimited() error = %v, want unavailable project", err)
	}
	if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 0 || orch.started != 0 {
		t.Fatalf("unresolved workspace stopped agents: %+v", orch)
	}
}

func TestRotateAllLimitedPreflightsEntireTargetBatch(t *testing.T) {
	tests := []struct {
		name   string
		change func([]tmux.Pane)
	}{
		{name: "missing physical identity", change: func(panes []tmux.Pane) { panes[1].ID = "" }},
		{name: "duplicate physical identity", change: func(panes []tmux.Pane) { panes[1].ID = panes[0].ID }},
		{name: "missing root pid", change: func(panes []tmux.Pane) { panes[1].PID = 0 }},
		{name: "dead pane", change: func(panes []tmux.Pane) { panes[1].Dead = true }},
		{name: "pending context rotation", change: func(panes []tmux.Pane) { panes[1].RotationToken = "rotation-in-flight" }},
		{name: "unsupported auth provider", change: func(panes []tmux.Pane) { panes[1].Type = tmux.AgentOmp }},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7020+2*i), PID: 47020 + 2*i, Index: 1, Title: "first", Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7021+2*i), PID: 47021 + 2*i, Index: 2, Title: "second", Type: tmux.AgentCodex},
			}
			tt.change(panes)
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, panes, orch)

			if err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true); err == nil {
				t.Fatal("unsafe target batch was accepted")
			}
			if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 0 || orch.started != 0 {
				t.Fatalf("failed preflight partially stopped the batch: %+v", orch)
			}
		})
	}
}

func TestRotateAllLimitedRejectsChangedProcessesBeforeInput(t *testing.T) {
	preflightErr := errors.New("process snapshot unavailable")
	for i, tt := range []struct {
		name       string
		stage      string
		target     int
		wantPrompt int
	}{
		{name: "later pane preflight fails", stage: "preflight", target: 1},
		{name: "later pane has no guard", stage: "missing guard", target: 1},
		{name: "first agent replaced during confirmation", stage: "prompt", target: 0, wantPrompt: 1},
		{name: "later agent replaced during confirmation", stage: "prompt", target: 1, wantPrompt: 1},
		{name: "agent replaced during final quota read", stage: "quota", target: 0, wantPrompt: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7700+2*i), PID: 47700 + 2*i, Index: 1, Title: "first", Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7701+2*i), PID: 47701 + 2*i, Index: 2, Title: "second", Type: tmux.AgentCodex},
			}
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, panes, orch)
			generations := map[string]int{panes[0].ID: 1, panes[1].ID: 1}
			prepared := 0
			target := panes[tt.target].ID
			assertBounded := func(ctx context.Context) {
				t.Helper()
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > tmux.DefaultCommandTimeout {
					t.Fatalf("process inspection must have a bounded caller context: deadline=%v", deadline)
				}
			}
			orch.preflight = func(ctx context.Context, paneID string) (auth.RestartTargetCheck, error) {
				assertBounded(ctx)
				prepared++
				if paneID == target {
					switch tt.stage {
					case "preflight":
						return nil, preflightErr
					case "missing guard":
						return nil, nil
					}
				}
				original := generations[paneID]
				return func(ctx context.Context) (bool, error) {
					assertBounded(ctx)
					if generations[paneID] != original {
						return false, tmux.ErrPaneIdentityChanged
					}
					return false, nil
				}, nil
			}
			orch.prompt = func(string) error {
				if prepared != len(panes) {
					t.Fatalf("confirmation started before all process identities were captured: %d", prepared)
				}
				if tt.stage == "prompt" {
					generations[target]++
				}
				return nil
			}
			reads := make(map[string]int)
			rotateReadVisibleQuota = func(_ context.Context, pane tmux.Pane, _ quota.Provider) (*quota.QuotaInfo, error) {
				reads[pane.ID]++
				if tt.stage == "quota" && pane.ID == target && reads[pane.ID] == 2 {
					generations[target]++
				}
				return &quota.QuotaInfo{IsLimited: true}, nil
			}

			err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
			switch tt.stage {
			case "preflight":
				if !errors.Is(err, preflightErr) {
					t.Fatalf("rotateAllLimited() error = %v, want preflight failure", err)
				}
			case "missing guard":
				if err == nil || !strings.Contains(err.Error(), "no process guard") {
					t.Fatalf("rotateAllLimited() error = %v, want missing process guard", err)
				}
			default:
				if !errors.Is(err, tmux.ErrPaneIdentityChanged) {
					t.Fatalf("rotateAllLimited() error = %v, want changed process refusal", err)
				}
			}
			if orch.terminated != 0 || orch.waited != 0 || orch.prompted != tt.wantPrompt || orch.started != 0 {
				t.Fatalf("unsafe process batch reached agent input: %+v", orch)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			for _, pane := range panes {
				snapshot, ok := fsm.Snapshot(pane.ID)
				if !ok || snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "aborted" || fsm.IsActive(pane.ID) {
					t.Fatalf("changed process left untouched pane %s claimed: %+v", pane.ID, snapshot)
				}
			}
		})
	}
}

func TestRotateAllLimitedHonorsCancellationAtActuationBoundaries(t *testing.T) {
	tests := []struct {
		stage      string
		terminated int
		waited     int
		prompted   int
		started    int
	}{
		{stage: "before scan"},
		{stage: "quota"},
		{stage: "preflight"},
		{stage: "prompt", prompted: 1},
		{stage: "launch preparation", prompted: 1},
		{stage: "process recheck", prompted: 1},
		{stage: "terminate", terminated: 1, waited: 1, prompted: 1, started: 1},
		{stage: "wait", terminated: 1, waited: 1, prompted: 1, started: 1},
		{stage: "start", terminated: 1, waited: 1, prompted: 1, started: 1},
	}
	for i, tt := range tests {
		t.Run(tt.stage, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7100+2*i), PID: 47100 + 2*i, Index: 1, Title: "first", Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7101+2*i), PID: 47101 + 2*i, Index: 2, Title: "second", Type: tmux.AgentCodex},
			}
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, panes, orch)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tt.stage {
			case "before scan":
				cancel()
			case "quota":
				rotateReadVisibleQuota = func(context.Context, tmux.Pane, quota.Provider) (*quota.QuotaInfo, error) {
					cancel()
					return &quota.QuotaInfo{IsLimited: true}, nil
				}
			case "preflight":
				orch.preflight = func(context.Context, string) (auth.RestartTargetCheck, error) {
					cancel()
					return func(context.Context) (bool, error) { return false, nil }, nil
				}
			case "process recheck":
				orch.preflight = func(context.Context, string) (auth.RestartTargetCheck, error) {
					return func(context.Context) (bool, error) { cancel(); return false, nil }, nil
				}
			case "launch preparation":
				orch.prepareLaunch = func(context.Context, auth.RestartContext) (auth.RestartLaunch, error) {
					cancel()
					return func(context.Context) error { return nil }, nil
				}
			case "terminate":
				orch.afterTerminate = func(string) { cancel() }
			case "wait":
				orch.afterWait = func(string) { cancel() }
			case "prompt":
				orch.prompt = func(string) error {
					cancel()
					return nil
				}
			case "start":
				orch.afterStart = func(auth.RestartContext) { cancel() }
			}

			err := rotateAllLimited(ctx, "proj", "backup@example.com", false, true)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("rotateAllLimited() error = %v, want context cancellation", err)
			}
			if orch.terminated != tt.terminated || orch.waited != tt.waited || orch.prompted != tt.prompted || orch.started != tt.started {
				t.Fatalf("orchestrator calls = terminate:%d wait:%d prompt:%d start:%d, want %d:%d:%d:%d", orch.terminated, orch.waited, orch.prompted, orch.started, tt.terminated, tt.waited, tt.prompted, tt.started)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			for _, pane := range panes {
				if fsm.IsActive(pane.ID) {
					t.Fatalf("cancellation left pane %s lifecycle active", pane.ID)
				}
				if tt.stage == "preflight" || tt.stage == "prompt" || tt.stage == "launch preparation" || tt.stage == "process recheck" {
					snapshot, ok := fsm.Snapshot(pane.ID)
					if !ok || snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "aborted" {
						t.Fatalf("cancellation during %s did not release untouched pane %s: %+v", tt.stage, pane.ID, snapshot)
					}
				}
			}
			if tt.stage == "terminate" || tt.stage == "wait" || tt.stage == "start" {
				completed, _ := fsm.Snapshot(panes[0].ID)
				unstarted, _ := fsm.Snapshot(panes[1].ID)
				if completed.State != rotation.StateIdle || completed.LastCheckpoint != "completed" ||
					unstarted.State != rotation.StateIdle || unstarted.LastCheckpoint != "aborted" {
					t.Fatalf("cancellation lost completed or pending relaunch evidence: %+v / %+v", completed, unstarted)
				}
			}
		})
	}
}

func TestRotateAllLimitedLeaseConflictLeavesOtherOwnerUntouched(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%7201", PID: 47201, Index: 1, Title: "first", Type: tmux.AgentClaude},
		{ID: "%7202", PID: 47202, Index: 2, Title: "second", Type: tmux.AgentCodex},
	}
	orch := &rotateTestOrchestrator{}
	setupRotateAllLimitedTest(t, panes, orch)
	fsm := rotation.DefaultLifecycleCoordinator()
	held, err := fsm.Acquire(panes[1].ID, "context-rotator-test", t.Name(), "context_rotation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fsm.Abort(held, "test cleanup"); err != nil {
			t.Errorf("release test lease: %v", err)
		}
	})

	err = rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if !errors.Is(err, rotation.ErrLifecycleLeaseHeld) {
		t.Fatalf("rotateAllLimited() error = %v, want lifecycle ownership conflict", err)
	}
	if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 0 || orch.started != 0 {
		t.Fatalf("ownership conflict partially stopped the batch: %+v", orch)
	}
	first, _ := fsm.Snapshot(panes[0].ID)
	second, _ := fsm.Snapshot(panes[1].ID)
	if first.State != rotation.StateIdle || first.LastCheckpoint != "aborted" {
		t.Fatalf("unmutated batch lease was not released: %+v", first)
	}
	if second.State != rotation.StateDraining || second.Token != held.Token || second.OwnerID != held.OwnerID {
		t.Fatalf("batch conflict disturbed another lifecycle owner: %+v", second)
	}
}

func TestRotateAllLimitedRequiresExplicitBrowserConfirmation(t *testing.T) {
	for i, tt := range []struct {
		name       string
		input      string
		closeInput bool
	}{
		{name: "headless EOF"},
		{name: "partial line", input: "confirmed without newline"},
		{name: "read failure", closeInput: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7300+3*i), PID: 47300 + 3*i, Index: 1, Title: "limited claude", Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7301+3*i), PID: 47301 + 3*i, Index: 2, Title: "limited codex", Type: tmux.AgentCodex},
				{ID: "%" + strconv.Itoa(7302+3*i), PID: 47302 + 3*i, Index: 3, Title: "limited antigravity", Type: tmux.AgentAntigravity},
			}
			orch := &rotateTestOrchestrator{}
			workspace := setupRotateAllLimitedTest(t, panes, orch)
			// Route through Cobra's --all-limited entry point with one discoverable
			// session, retaining the fixture's physical-pane lease transport.
			stub := filepath.Join(t.TempDir(), "tmux")
			sessionRow := strings.Join([]string{"proj", "1", "0", "1700000000", workspace}, tmux.FieldSeparator)
			script := "#!/bin/sh\nif [ \"$1\" = list-sessions ]; then\n" +
				"  printf '%s\\n' " + tmux.ShellQuote(sessionRow) + "\n  exit 0\nfi\n" +
				"exec " + tmux.ShellQuote(os.Getenv("NTM_TMUX_BINARY")) + " \"$@\"\n"
			if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", stub)
			// Exercise the production confirmation reader. Missing ENTER and
			// unreadable stdin must both leave the entire batch running.
			orch.prompt = auth.NewOrchestrator(config.Default()).PromptBrowserAuth
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			previousStdin := os.Stdin
			t.Cleanup(func() {
				os.Stdin = previousStdin
				_ = reader.Close()
				_ = writer.Close()
			})
			if _, err := writer.WriteString(tt.input); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			os.Stdin = reader
			if tt.closeInput {
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
			}

			cmd := newRotateCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--all-limited", "--account=backup@example.com"})
			err = cmd.ExecuteContext(t.Context())
			if tt.closeInput {
				if !errors.Is(err, os.ErrClosed) {
					t.Fatalf("rotateAllLimited() error = %v, want stdin read failure", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "confirmation not received") {
				t.Fatalf("rotateAllLimited() error = %v, want explicit confirmation failure", err)
			}
			if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 1 || orch.started != 0 {
				t.Fatalf("unconfirmed browser account stopped agents: %+v", orch)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			for _, pane := range panes {
				snapshot, ok := fsm.Snapshot(pane.ID)
				if !ok || snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "aborted" || fsm.IsActive(pane.ID) {
					t.Fatalf("confirmation failure retained ownership of untouched pane %s: %+v", pane.ID, snapshot)
				}
			}
		})
	}
}

func TestRotateAllLimitedSharesLifecycleThroughSuccessfulBatch(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%7401", PID: 47401, Index: 1, Title: "first", Type: tmux.AgentClaude},
		{ID: "%7402", PID: 47402, Index: 2, Title: "second", Type: tmux.AgentCodex},
	}
	orch := &rotateTestOrchestrator{}
	workspace := setupRotateAllLimitedTest(t, panes, orch)
	// A piped ENTER is explicit confirmation too; no TTY is required.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousStdin := os.Stdin
	t.Cleanup(func() {
		os.Stdin = previousStdin
		_ = reader.Close()
		_ = writer.Close()
	})
	if _, err := writer.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdin = reader
	prompt := auth.NewOrchestrator(config.Default()).PromptBrowserAuth
	fsm := rotation.DefaultLifecycleCoordinator()
	assertState := func(paneID string, want rotation.LifecycleState) {
		t.Helper()
		snapshot, ok := fsm.Snapshot(paneID)
		if !ok || snapshot.State != want || snapshot.Kind != "auth_restart" {
			t.Fatalf("pane %s lifecycle = %+v, want %s auth_restart", paneID, snapshot, want)
		}
	}
	var events []string
	orch.prepareLaunch = func(_ context.Context, restart auth.RestartContext) (auth.RestartLaunch, error) {
		assertState(restart.PaneID, rotation.StateDraining)
		if orch.prompted != 1 || orch.terminated != 0 || orch.started != 0 {
			t.Fatalf("prepared %s after mutation or before confirmation: %+v", restart.PaneID, orch)
		}
		events = append(events, "prepare:"+restart.PaneID)
		return func(launchCtx context.Context) error {
			if err := launchCtx.Err(); err != nil {
				return err
			}
			return orch.StartNewAgentSession(restart)
		}, nil
	}
	orch.afterTerminate = func(paneID string) {
		assertState(paneID, rotation.StateDraining)
		if orch.prompted != 1 || len(orch.prepared) != len(panes) || orch.started != orch.terminated-1 {
			t.Fatalf("stopped %s out of order: %+v", paneID, orch)
		}
		events = append(events, "terminate:"+paneID)
	}
	orch.afterWait = func(paneID string) {
		assertState(paneID, rotation.StateDraining)
		events = append(events, "wait:"+paneID)
	}
	orch.afterStart = func(restart auth.RestartContext) {
		assertState(restart.PaneID, rotation.StateHandingOff)
		events = append(events, "start:"+restart.PaneID)
	}
	orch.prompt = func(email string) error {
		if email != "backup@example.com" {
			t.Fatalf("confirmation target = %q", email)
		}
		for _, p := range panes {
			assertState(p.ID, rotation.StateDraining)
		}
		events = append(events, "prompt")
		return prompt(email)
	}

	if err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true); err != nil {
		t.Fatal(err)
	}
	if orch.terminated != 2 || orch.waited != 2 || orch.prompted != 1 || orch.started != 2 {
		t.Fatalf("successful batch calls = %+v", orch)
	}
	wantEvents := []string{"prompt", "prepare:%7401", "prepare:%7402", "terminate:%7401", "wait:%7401", "start:%7401", "terminate:%7402", "wait:%7402", "start:%7402"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("batch rotation order = %v, want %v", events, wantEvents)
	}
	for i, restart := range orch.restarts {
		if restart.PaneID != panes[i].ID || restart.ProjectDir != workspace ||
			restart.AgentType != string(panes[i].Type.Canonical()) {
			t.Fatalf("relaunch changed target or workspace: %+v", restart)
		}
		snapshot, _ := fsm.Snapshot(restart.PaneID)
		if snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "completed" {
			t.Fatalf("successful relaunch retained lifecycle ownership: %+v", snapshot)
		}
	}
}

func TestRotateAllLimitedRechecksTargetAfterConfirmation(t *testing.T) {
	for _, tt := range []struct {
		name string
		idle bool
		err  error
	}{
		{name: "exited agent", idle: true},
		{name: "replacement agent", err: tmux.ErrPaneIdentityChanged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pane := tmux.Pane{ID: "%7440", PID: 47440, Index: 1, Type: tmux.AgentCodex}
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, []tmux.Pane{pane}, orch)
			rechecked := false
			orch.preflight = func(_ context.Context, id string) (auth.RestartTargetCheck, error) {
				if id != pane.ID || orch.prompted != 0 {
					t.Fatalf("preflight ran for %s after %d prompts", id, orch.prompted)
				}
				return func(context.Context) (bool, error) {
					if orch.prompted != 1 {
						t.Fatalf("recheck ran after %d prompts", orch.prompted)
					}
					rechecked = true
					return tt.idle, tt.err
				}, nil
			}
			err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
			if !errors.Is(err, tt.err) {
				t.Fatalf("unexpected rotation result: %v", err)
			}
			if !rechecked || orch.terminated != 0 || orch.started != 0 {
				t.Fatalf("rechecked = %t, calls = %+v", rechecked, orch)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			snapshot, ok := fsm.Snapshot(pane.ID)
			if !ok || snapshot.LastCheckpoint != "aborted" || fsm.IsActive(pane.ID) {
				t.Fatalf("recheck left a lease or recovery checkpoint: %+v", snapshot)
			}
		})
	}
}

func TestRotateAllLimitedRechecksQuotaAfterBrowserConfirmation(t *testing.T) {
	for i, mode := range []string{"limit cleared", "quota unreadable"} {
		t.Run(mode, func(t *testing.T) {
			panes := []tmux.Pane{
				{ID: "%" + strconv.Itoa(7600+2*i), PID: 47600 + 2*i, Index: 1, Title: "first", Type: tmux.AgentClaude},
				{ID: "%" + strconv.Itoa(7601+2*i), PID: 47601 + 2*i, Index: 2, Title: "second", Type: tmux.AgentCodex},
			}
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, panes, orch)
			confirmed := false
			orch.prompt = func(string) error { confirmed = true; return nil }
			reads := make(map[string]int)
			rotateReadVisibleQuota = func(_ context.Context, pane tmux.Pane, _ quota.Provider) (*quota.QuotaInfo, error) {
				reads[pane.ID]++
				if !confirmed {
					return &quota.QuotaInfo{IsLimited: true}, nil
				}
				if mode == "quota unreadable" {
					return nil, errors.New("pane quota no longer readable")
				}
				return &quota.QuotaInfo{IsLimited: false}, nil
			}

			if err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true); err != nil {
				t.Fatalf("rotateAllLimited() error = %v", err)
			}
			if orch.terminated != 0 || orch.waited != 0 || orch.prompted != 1 || orch.started != 0 {
				t.Fatalf("batch stopped panes without current quota evidence after confirmation: %+v", orch)
			}
			fsm := rotation.DefaultLifecycleCoordinator()
			for _, pane := range panes {
				if reads[pane.ID] != 2 {
					t.Fatalf("pane %s quota was not rechecked after confirmation: reads=%d", pane.ID, reads[pane.ID])
				}
				snapshot, ok := fsm.Snapshot(pane.ID)
				if !ok || snapshot.State != rotation.StateIdle || snapshot.LastCheckpoint != "aborted" || fsm.IsActive(pane.ID) {
					t.Fatalf("ineligible pane %s retained lifecycle ownership: %+v", pane.ID, snapshot)
				}
			}
		})
	}
}

func TestRotateAllLimitedPreservesMixedRestartOutcomes(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%7501", PID: 47501, Index: 1, Title: "first", Type: tmux.AgentClaude},
		{ID: "%7502", PID: 47502, Index: 2, Title: "second", Type: tmux.AgentCodex},
	}
	restartErr := errors.New("first pane command failed")
	orch := &rotateTestOrchestrator{startErrors: map[string]error{panes[0].ID: restartErr}}
	setupRotateAllLimitedTest(t, panes, orch)

	err := rotateAllLimited(t.Context(), "proj", "backup@example.com", false, true)
	if !errors.Is(err, restartErr) || orch.started != 2 {
		t.Fatalf("batch did not preserve the first failure and attempt the second restart: err=%v, starts=%d", err, orch.started)
	}
	fsm := rotation.DefaultLifecycleCoordinator()
	failed, _ := fsm.Snapshot(panes[0].ID)
	completed, _ := fsm.Snapshot(panes[1].ID)
	if failed.State != rotation.StateFailedRecoverable || failed.LastCheckpoint != "start_new_session" {
		t.Fatalf("failed restart lost its recovery state: %+v", failed)
	}
	if completed.State != rotation.StateIdle || completed.LastCheckpoint != "completed" {
		t.Fatalf("unrelated restart failure changed the completed pane: %+v", completed)
	}
}

// Use the production quota reader and record its actual tmux commands. This
// catches a scan that opens a menu even if it later reports the right count.
func TestRotateAllLimitedObservesPanesWithoutInput(t *testing.T) {
	for _, mode := range []string{"dry_run", "live"} {
		t.Run(mode, func(t *testing.T) {
			dryRun := mode == "dry_run"
			panes := []tmux.Pane{
				{ID: "%31", PID: 40031, Index: 0, Type: tmux.AgentUser},
				{ID: "%32", PID: 40032, Index: 1, Type: tmux.AgentClaude},
				{ID: "%33", PID: 40033, Index: 2, Type: tmux.AgentAntigravity},
				{ID: "%34", PID: 40034, Index: 3, Type: tmux.AgentCodex},
				{ID: "%35", PID: 40035, Index: 4, Type: tmux.AgentClaude},
				{ID: "%36", PID: 40036, Index: 5, Type: tmux.AgentClaude},
				{ID: "%37", PID: 40037, Index: 6, Type: tmux.AgentOmp},
				{ID: "%38", PID: 40038, Index: 7, Type: tmux.AgentGemini},
			}
			orch := &rotateTestOrchestrator{}
			setupRotateAllLimitedTest(t, panes, orch)
			rotateReadVisibleQuota = quota.ReadVisibleQuota
			cfg.Rotation.AutoOpenBrowser = false

			dir := t.TempDir()
			logPath := filepath.Join(dir, "commands")
			t.Setenv("ROTATE_TRACE", logPath)
			t.Setenv("ROTATE_CAPTURES", dir)
			t.Setenv("ROTATE_SERVER", os.Getenv("NTM_TMUX_BINARY"))
			stub := filepath.Join(dir, "tmux")
			const recordingTmux = `#!/bin/sh
echo "$*" >> "$ROTATE_TRACE"
case "$1" in
 capture-pane) cat "$ROTATE_CAPTURES/$3" ;;
 *) exec "$ROTATE_SERVER" "$@" ;;
esac
`
			if err := os.WriteFile(stub, []byte(recordingTmux), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("NTM_TMUX_BINARY", stub)
			writeCapture := func(id, output string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, id), []byte(output), 0600); err != nil {
					t.Fatal(err)
				}
			}
			const limited = "You've hit your usage limit. Try again at 7:00 PM."
			const busy = "✻ Monitoring agents… (ctrl+c to interrupt · 15m 52s · thought for 1s)\n────────────\n❯ \n────────────"
			writeCapture("%32", limited+"\n"+busy)
			writeCapture("%33", limited+"\nProcessing file changes\nesc to cancel")
			// %38 fails capture. A failed read must never become an OK reading.
			writeCapture("%34", limited)
			writeCapture("%35", "Current session: 99% used\nprior tool output\nUsage\nCurrent session: 82% used\nEsc to cancel")
			writeCapture("%36", "Usage\nCurrent session\n████░ 97% used\nEsc to cancel")
			orch.afterTerminate = func(id string) {
				if id != "%34" {
					t.Fatalf("unexpected termination of %s", id)
				}
			}
			orch.prompt = func(string) error {
				// Work resumes while the operator changes browser account.
				writeCapture("%36", busy)
				return nil
			}
			out, err := captureStdout(t, func() error {
				return rotateAllLimited(t.Context(), "proj", "backup@example.com", dryRun, true)
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"Found 2 limited panes", "WARNING (usage 82%)", "no current quota evidence", "Error:", quota.OmpQuotaUnsupported} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in report:\n%s", want, out)
				}
			}
			trace, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var captures []string
			for _, line := range strings.Split(strings.TrimSpace(string(trace)), "\n") {
				if !dryRun && strings.HasPrefix(line, "display-message ") {
					continue // The live rotation coordinator reads physical lease identity.
				}
				captures = append(captures, line)
			}
			var want []string
			ids := []string{"%32", "%33", "%34", "%35", "%36", "%38"}
			if !dryRun {
				ids = append(ids, "%34", "%36")
			}
			for _, id := range ids {
				want = append(want, "capture-pane -t "+id+" -p -S 0")
			}
			if !reflect.DeepEqual(captures, want) {
				t.Fatalf("tmux commands = %q, want %q", captures, want)
			}
			if dryRun {
				if orch.terminated+orch.waited+orch.prompted+orch.started != 0 {
					t.Fatalf("dry run actuated a pane: %+v", orch)
				}
			} else if orch.terminated != 1 || orch.waited != 1 || orch.prompted != 1 || len(orch.restarts) != 1 || orch.restarts[0].PaneID != "%34" {
				t.Fatalf("only the pane with persistent live evidence should rotate: %+v", orch)
			}
		})
	}
}
