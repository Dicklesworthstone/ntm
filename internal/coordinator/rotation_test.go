package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ntmctx "github.com/Dicklesworthstone/ntm/internal/context"
	processutil "github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// --- transcript fixtures (seeded under a temp HOME, mirroring
// internal/context/transcript_test.go) -------------------------------------

// claudeUsageLine builds a realistic Claude Code assistant transcript entry.
func claudeUsageLine(model string, input, cacheCreate, cacheRead, output int) string {
	return fmt.Sprintf(`{"parentUuid":"x","cwd":"/Users/x/proj","sessionId":"abc","type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"%s","usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}},"timestamp":"2026-08-14T00:00:00.000Z"}`,
		model, input, cacheCreate, cacheRead, output)
}

// seedClaudeTranscript writes a Claude transcript for cwd under home.
func seedClaudeTranscript(t *testing.T, home, cwd string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Start an actual Claude-named process so the production process-tree reader
// verifies the session record against a live PID and its OS start time.
func startRotationClaudeProcess(t *testing.T, cwd string, files ...*os.File) (int, string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Claude process records require Linux or macOS start times")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep unavailable")
	}
	path := filepath.Join(t.TempDir(), "claude")
	if runtime.GOOS == "darwin" {
		// Preserve the platform binary's signature while naming argv[0].
		if err := os.Symlink(sleepPath, path); err != nil {
			t.Fatal(err)
		}
	} else {
		data, err := os.ReadFile(sleepPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(path, "60")
	cmd.Dir, cmd.ExtraFiles = cwd, files
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for {
		argv := processutil.GetCmdlineContext(t.Context(), pid)
		if len(argv) > 0 && filepath.Base(argv[0]) == "claude" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d did not expose its Claude command", pid)
		}
		time.Sleep(time.Millisecond)
	}
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			t.Fatal(err)
		}
		end := strings.LastIndexByte(string(data), ')')
		if end < 0 {
			t.Fatalf("invalid process stat: %q", data)
		}
		fields := strings.Fields(string(data[end+1:]))
		if len(fields) < 20 {
			t.Fatalf("incomplete process stat for %d", pid)
		}
		return pid, fields[19] // Linux stat field 22, after the process name.
	}
	ps := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	ps.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	started, err := ps.Output()
	if err != nil {
		t.Fatal(err)
	}
	return pid, strings.TrimSpace(string(started))
}

func writeRotationClaudeRecord(t *testing.T, home, cwd string, pid int, sessionID, procStart string) {
	t.Helper()
	writeRotationClaudeSessionRecord(t, home, pid, pid, sessionID, cwd, procStart)
}

func seedRotationClaudeSession(t *testing.T, home, cwd, sessionID string, tokens int, updated time.Time) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	line := fmt.Sprintf("{\"type\":\"assistant\",\"cwd\":%q,\"sessionId\":%q,\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"model\":\"claude-opus-4-6\",\"usage\":{\"input_tokens\":%d}}}\n",
		cwd, sessionID, updated.UTC().Format(time.RFC3339Nano), tokens)
	if err := os.WriteFile(path, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, updated, updated); err != nil {
		t.Fatal(err)
	}
	return path
}

// seedCodexTranscript writes a Codex rollout transcript for cwd under home.
func seedCodexTranscript(t *testing.T, home, cwd string, totalTokens, contextWindow int) string {
	t.Helper()
	dir := filepath.Join(home, ".codex", "sessions", "2026", "08", "14")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-test.jsonl")
	lines := []string{
		fmt.Sprintf(`{"timestamp":"2026-08-14T02:33:59.696Z","type":"session_meta","payload":{"session_id":"019f","cwd":%q,"model_provider":"openai"}}`, cwd),
		`{"timestamp":"2026-08-14T02:34:00.000Z","type":"turn_context","payload":{"cwd":"/x","model":"gpt-5.6-sol"}}`,
		fmt.Sprintf(`{"timestamp":"2026-08-14T02:34:06.831Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":0,"reasoning_output_tokens":0,"total_tokens":%d},"model_context_window":%d}}}`,
			totalTokens, totalTokens, contextWindow),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// redirectPendingStore isolates the global pending rotation store for a test.
func redirectPendingStore(t *testing.T) *ntmctx.PendingRotationStore {
	t.Helper()
	orig := ntmctx.DefaultPendingRotationStore
	store := ntmctx.NewPendingRotationStoreWithPath(filepath.Join(t.TempDir(), "pending.jsonl"))
	ntmctx.DefaultPendingRotationStore = store
	t.Cleanup(func() { ntmctx.DefaultPendingRotationStore = orig })
	return store
}

// rotationTestEnv wires a rotationChecker with a real Rotator (real
// pending/confirm storage machinery) plus fake tmux collaborators: fake pane
// lists, fake pane cwds, and fake capture strings for the safety gates.
// Transcript usage flows through real native parsers against fixtures under
// a temp HOME. Claude fixtures bind an exact path through the process seam.
type rotationTestEnv struct {
	rc        *rotationChecker
	published []robot.ActuationRecord
	confirmed []string
}

func newRotationTestEnv(t *testing.T, threshold float64, autoConfirm bool, panes []tmux.Pane, cwds map[string]string, captures map[string]string, captureErrs map[string]error) *rotationTestEnv {
	t.Helper()
	rotCfg := config.DefaultContextRotationConfig()
	rotCfg.ConfirmTimeoutSec = 300

	ctxMonitor := ntmctx.NewContextMonitor(ntmctx.DefaultMonitorConfig())
	rotator := ntmctx.NewRotator(ntmctx.RotatorConfig{
		Monitor: ctxMonitor,
		Config:  rotCfg,
	})

	env := &rotationTestEnv{}
	rc := &rotationChecker{
		lifecycle:   rotation.NewLifecycleCoordinator(),
		session:     "rotsess",
		workDir:     "/work",
		threshold:   threshold,
		autoConfirm: autoConfirm,
		rotator:     rotator,
		ctxMonitor:  ctxMonitor,
		getPanes: func(context.Context, string) ([]tmux.Pane, error) {
			return panes, nil
		},
		paneCwd: func(paneID string) (string, bool) {
			cwd, ok := cwds[paneID]
			return cwd, ok
		},
		transcriptUsage: func(agentType, cwd string) (*ntmctx.TranscriptUsage, bool) {
			return ntmctx.LatestAgentTranscriptUsage(agentType, cwd, time.Time{})
		},
		capturePane: func(_ context.Context, paneID string, lines int) (string, error) {
			if err, ok := captureErrs[paneID]; ok {
				return "", err
			}
			return captures[paneID], nil
		},
		contextLimit: func(model string) (int, bool) {
			// Deterministic recognized window for the decision table; the
			// transcript-window path is exercised by the Codex fixtures.
			return 200000, true
		},
		storedPending: ntmctx.GetPendingRotationByID,
		publish: func(record robot.ActuationRecord) {
			env.published = append(env.published, record)
		},
		now: time.Now,
	}
	rc.enqueue = func(agentID, paneID string, usagePct float64, triggers []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation {
		return rc.rotator.EnqueuePendingRotation(rc.session, agentID, paneID, usagePct, triggers, rc.workDir)
	}
	rc.confirm = func(_ context.Context, agentID string) ntmctx.RotationResult {
		env.confirmed = append(env.confirmed, agentID)
		return ntmctx.RotationResult{
			Success:    true,
			OldAgentID: agentID,
			NewAgentID: agentID,
			State:      ntmctx.RotationStateCompleted,
			Timestamp:  time.Now(),
		}
	}
	env.rc = rc
	return env
}

// bindTranscript supplies one explicit process-to-transcript binding while
// retaining the real parser and pending/confirm machinery.
func (env *rotationTestEnv) bindTranscript(panePID int, path string) {
	env.rc.processUsage = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
		if pid != panePID {
			return nil, false
		}
		usage, err := ntmctx.ReadLatestTranscriptUsage(path)
		return usage, err == nil && usage != nil
	}
}

func ccPane(id, title string) tmux.Pane {
	return tmux.Pane{ID: id, Title: title, Type: tmux.AgentClaude, Width: 120}
}

func codPane(id, title string) tmux.Pane {
	return tmux.Pane{ID: id, Title: title, Type: tmux.AgentCodex, Width: 120}
}

// idleCapture is a fresh capture of an idle agent pane: no live spinner, no
// rate limit chatter, no interactive gate, empty composer.
const idleCapture = "● Done. All tests pass.\n\n❯ \n"

func TestRotationCheckerContinuesAfterExternalLegacyAbort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := redirectPendingStore(t)
	cwd := "/Users/x/legacy-rotation"
	seedCodexTranscript(t, home, cwd, 240000, 258400)
	pane := codPane(testPaneID(t), "rotsess__cod_1")
	pane.PID = 123
	captures := map[string]string{pane.ID: "› \n"}
	env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane},
		map[string]string{pane.ID: cwd}, captures, nil)
	now := time.Now().UTC()
	failed := &ntmctx.PendingRotation{
		AgentID: pane.Title, SessionName: env.rc.session, PaneID: pane.ID,
		PanePID: pane.PID, PaneType: string(pane.Type), WorkDir: cwd,
		ContextPercent: 95, CreatedAt: now.Add(-2 * time.Hour), TimeoutAt: now.Add(-time.Hour),
		SelectedAction: ntmctx.ConfirmRotate, ExecutionState: ntmctx.RotationStateFailed,
		ExecutionID: "legacy-failed-execution",
		Result: &ntmctx.RotationResult{
			OldAgentID: pane.Title, OldPaneID: pane.ID, NewPaneID: "%999",
			Method: ntmctx.RotationThresholdExceeded, State: ntmctx.RotationStateFailed,
			Error: "legacy handoff failed", Timestamp: now.Add(-time.Hour),
		},
	}
	unrelated := &ntmctx.PendingRotation{
		AgentID: "rotsess__cod_9", SessionName: env.rc.session, PaneID: "%888",
		CreatedAt: now, TimeoutAt: now.Add(time.Hour),
		SelectedAction: ntmctx.ConfirmRotate, ExecutionState: ntmctx.RotationStateFailed,
		ExecutionID: "unrelated-failed-execution",
		Result: &ntmctx.RotationResult{
			OldAgentID: "rotsess__cod_9", OldPaneID: "%888",
			State: ntmctx.RotationStateFailed, Error: "unrelated failure",
		},
	}
	for _, pending := range []*ntmctx.PendingRotation{failed, unrelated} {
		if err := store.Add(pending); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.rc.rotator.LoadPendingFromStore(); err != nil {
		t.Fatal(err)
	}
	otherCached := env.rc.rotator.GetPendingRotation(unrelated.AgentID)
	otherBefore, err := json.Marshal(ntmctx.FromPendingRotation(otherCached))
	if err != nil {
		t.Fatal(err)
	}
	if decisions := env.rc.runOnce(t.Context()); len(decisions) != 0 || len(env.confirmed) != 0 {
		t.Fatalf("failed legacy request did not fence rotation: %+v, confirmations=%v", decisions, env.confirmed)
	}

	const reason = "inspected historical replacement; retain the original worker"
	resolved := ntmctx.ResolvePendingRotationContext(t.Context(), failed.AgentID, failed.ExecutionID,
		ntmctx.RotationResolutionAbort, reason, config.Default())
	if !resolved.Success || resolved.State != ntmctx.RotationStateAborted || resolved.NewPaneID != "" {
		t.Fatalf("legacy recovery failed: %+v", resolved)
	}

	// Refresh the stale cache while a draft prevents a fresh enqueue. The
	// completed receipt must remain available for an idempotent recovery retry.
	captures[pane.ID] = "› inspect before resuming\n"
	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].Action != "skipped" || decisions[0].SkipReason != "unsubmitted_input" {
		t.Fatalf("recovered request still blocked the next safety check: %+v", decisions)
	}
	if env.rc.rotator.GetPendingRotation(failed.AgentID) != nil || len(env.confirmed) != 0 {
		t.Fatalf("stale cache survived recovery or bypassed the draft gate: confirmations=%v", env.confirmed)
	}
	replayed, release, err := store.BeginResolution(t.Context(), failed.AgentID, failed.ExecutionID,
		ntmctx.RotationResolutionAbort, reason)
	if err != nil {
		t.Fatalf("cache refresh removed the durable recovery receipt: %v", err)
	}
	release()
	if replayed.ExecutionState != ntmctx.RotationStateCompleted || replayed.Result == nil ||
		!replayed.Result.Success || replayed.Result.State != ntmctx.RotationStateAborted {
		t.Fatalf("completed recovery receipt changed: %+v", replayed)
	}
	if env.rc.rotator.GetPendingRotation(unrelated.AgentID) != otherCached {
		t.Fatal("refresh changed another agent's cached request")
	}
	otherStored, err := store.Get(unrelated.AgentID)
	if err != nil || otherStored == nil {
		t.Fatalf("refresh lost another agent's durable request: %+v, %v", otherStored, err)
	}
	otherAfter, err := json.Marshal(ntmctx.FromPendingRotation(otherStored))
	if err != nil {
		t.Fatal(err)
	}
	if string(otherAfter) != string(otherBefore) {
		t.Fatalf("recovery or refresh changed an unrelated request:\n got %s\nwant %s", otherAfter, otherBefore)
	}

	captures[pane.ID] = "› \n"
	decisions = env.rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].Action != "auto_confirmed" || len(env.confirmed) != 1 {
		t.Fatalf("next eligible rotation did not run: %+v, confirmations=%v", decisions, env.confirmed)
	}
	fresh, err := store.Get(failed.AgentID)
	if err != nil || fresh == nil || fresh.ExecutionID != "" || fresh.ExecutionState != "" ||
		!fresh.CreatedAt.After(failed.CreatedAt) {
		t.Fatalf("next rotation reused the retired execution: %+v, %v", fresh, err)
	}
}

func TestRotationCheckerDefersWhenPendingJournalCannotBeRead(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			store := redirectPendingStore(t)
			cwd := "/Users/x/unreadable-rotation"
			seedCodexTranscript(t, home, cwd, 240000, 258400)
			pane := codPane(testPaneID(t), "rotsess__cod_1")
			env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane},
				map[string]string{pane.ID: cwd}, map[string]string{pane.ID: "› \n"}, nil)
			if cached {
				pending := &ntmctx.PendingRotation{
					AgentID: pane.Title, SessionName: env.rc.session, PaneID: pane.ID,
					CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour),
					SelectedAction: ntmctx.ConfirmRotate, ExecutionState: ntmctx.RotationStateFailed,
					ExecutionID: "cached-failed-execution",
					Result: &ntmctx.RotationResult{
						OldAgentID: pane.Title, OldPaneID: pane.ID, State: ntmctx.RotationStateFailed,
					},
				}
				if err := store.Add(pending); err != nil {
					t.Fatal(err)
				}
				if err := env.rc.rotator.LoadPendingFromStore(); err != nil {
					t.Fatal(err)
				}
			}
			before := env.rc.rotator.GetPendingRotation(pane.Title)
			env.rc.storedPending = func(string) (*ntmctx.PendingRotation, error) {
				return nil, errors.New("pending journal unavailable")
			}
			captures := 0
			env.rc.capturePane = func(context.Context, string, int) (string, error) {
				captures++
				return "› \n", nil
			}
			decisions := env.rc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "skipped" ||
				decisions[0].SkipReason != "pending_rotation_unavailable" {
				t.Fatalf("unreadable journal did not stop rotation: %+v", decisions)
			}
			if captures != 0 || len(env.confirmed) != 0 {
				t.Fatalf("unreadable journal reached actuation checks: captures=%d, confirmations=%v", captures, env.confirmed)
			}
			if env.rc.rotator.GetPendingRotation(pane.Title) != before {
				t.Fatal("read failure erased or replaced cached recovery evidence")
			}
			persisted, err := store.Get(pane.Title)
			if err != nil || cached && persisted == nil || !cached && persisted != nil {
				t.Fatalf("read failure changed durable pending state: %+v, %v", persisted, err)
			}
		})
	}
}

func TestRotationCheckerPreservesNewerPendingExecution(t *testing.T) {
	for _, cacheChangesDuringRead := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache_changes_during_read=%t", cacheChangesDuringRead), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			store := redirectPendingStore(t)
			cwd := "/Users/x/newer-rotation"
			seedCodexTranscript(t, home, cwd, 240000, 258400)
			pane := codPane(testPaneID(t), "rotsess__cod_1")
			env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane},
				map[string]string{pane.ID: cwd}, map[string]string{pane.ID: "› \n"}, nil)
			older := &ntmctx.PendingRotation{
				AgentID: pane.Title, SessionName: env.rc.session, PaneID: pane.ID,
				CreatedAt: time.Now(), TimeoutAt: time.Now().Add(time.Hour),
				SelectedAction: ntmctx.ConfirmRotate, ExecutionState: ntmctx.RotationStateFailed,
				ExecutionID: "older-execution",
				Result: &ntmctx.RotationResult{
					OldAgentID: pane.Title, OldPaneID: pane.ID, State: ntmctx.RotationStateFailed,
				},
			}
			if err := store.Add(older); err != nil {
				t.Fatal(err)
			}
			if err := env.rc.rotator.LoadPendingFromStore(); err != nil {
				t.Fatal(err)
			}
			// Another process completes the old request and starts a new one.
			// The checker deliberately retains its older cached execution.
			if err := store.FinishConfirmation(t.Context(), older, ntmctx.RotationResult{
				Success: true, OldAgentID: pane.Title, OldPaneID: pane.ID, State: ntmctx.RotationStateAborted,
			}); err != nil {
				t.Fatal(err)
			}
			newer := *older
			newer.ExecutionID = "newer-execution"
			if err := store.Add(&newer); err != nil {
				t.Fatal(err)
			}
			if cacheChangesDuringRead {
				env.rc.storedPending = func(string) (*ntmctx.PendingRotation, error) {
					// Model a local owner publishing the new cache entry after
					// the checker observed the old one, while its read returns
					// an older snapshot in which the request had completed.
					if err := env.rc.rotator.LoadPendingFromStore(); err != nil {
						return nil, err
					}
					return nil, nil
				}
			}
			if decisions := env.rc.runOnce(t.Context()); len(decisions) != 0 || len(env.confirmed) != 0 {
				t.Fatalf("newer execution was overwritten or confirmed: %+v, confirmations=%v", decisions, env.confirmed)
			}
			current := env.rc.rotator.GetPendingRotation(pane.Title)
			if current == nil || current.ExecutionID != newer.ExecutionID {
				t.Fatalf("cache refresh lost the newer execution: %+v", current)
			}
			persisted, err := store.Get(pane.Title)
			if err != nil || persisted == nil || persisted.ExecutionID != newer.ExecutionID {
				t.Fatalf("cache refresh changed the durable execution: %+v, %v", persisted, err)
			}
		})
	}
}

func TestRotationCheckerDefersUntilAssignmentDelivery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	pending := redirectPendingStore(t)
	cwd := "/Users/x/rotation"
	seedCodexTranscript(t, home, cwd, 240000, 258400)
	pane := codPane(testPaneID(t), "rotsess__cod_1")
	panes := []tmux.Pane{pane}
	env := newRotationTestEnv(t, 80, true, panes, map[string]string{pane.ID: cwd}, map[string]string{pane.ID: "› \n"}, nil)
	ledger := assignment.NewStore(env.rc.session)
	row := &assignment.Assignment{
		BeadID: "bd-rotation", AgentType: "codex", AgentName: "BlueLake", AssignedAt: time.Now().UTC(),
		Status: assignment.StatusClaimed, IdempotencyKey: "generation", ClaimState: assignment.ClaimClaimed,
		ClaimActor: "BlueLake/ntm-generation", OccupancyKey: pane.ID, DispatchTarget: pane.ID,
		DispatchState: assignment.DispatchPending, PendingPrompt: "continue",
	}
	ledger.Assignments[row.BeadID] = row
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}
	checkDeferred := func(reason string) {
		t.Helper()
		decisions := env.rc.runOnce(t.Context())
		if len(decisions) != 1 || decisions[0].Action != "skipped" || decisions[0].SkipReason != reason || len(env.confirmed) != 0 {
			t.Fatalf("wanted %s before enqueue, got decisions=%+v confirmed=%v", reason, decisions, env.confirmed)
		}
		if got, err := pending.Get(pane.Title); err != nil || got != nil || env.rc.rotator.GetPendingRotation(pane.Title) != nil {
			t.Fatalf("deferred rotation left pending state: %+v, %v", got, err)
		}
	}
	checkDeferred("assignment_not_ready")
	if err := ledger.RecordAtomicDispatchStarted(assignment.DispatchRequest{
		BeadID: row.BeadID, IdempotencyKey: row.IdempotencyKey, Target: pane.ID,
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	checkDeferred("assignment_not_ready")
	if err := ledger.RecordAtomicDispatchSent(row.BeadID, row.IdempotencyKey, "continue", assignment.DispatchReceipt{DeliveryID: "delivered"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	panes[0].RotationToken = "other-rotation"
	checkDeferred("rotation_fenced")
	panes[0].RotationToken = ""
	if got := env.rc.runOnce(t.Context()); len(got) != 1 || got[0].Action != "auto_confirmed" || len(env.confirmed) != 1 {
		t.Fatalf("delivery did not release the rotation: %+v, confirmations=%v", got, env.confirmed)
	}
}

func TestRotationCheckerDefersOwnedJobsUntilNewestFooterClears(t *testing.T) {
	for _, tc := range []struct {
		name    string
		busy    string
		cleared string
	}{
		{
			name:    "claude",
			busy:    "✻ Worked for 5s · done 9:44 AM · 1 shell, 1 monitor still running\n❯\n⏵⏵ bypass permissions on · 1 shell, 1 monitor · ↓ to manage\n",
			cleared: "⏵⏵ bypass permissions on\n",
		},
		{
			name:    "codex",
			busy:    "1 background terminal running · /ps to view · /stop to close\n\n› \n",
			cleared: "0 background terminals running\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			store := redirectPendingStore(t)
			cwd := "/Users/x/" + tc.name
			pane := tmux.Pane{ID: testPaneID(t), Title: "rotsess__" + tc.name + "_1", Type: tmux.AgentType(tc.name), PID: 101, Width: 120}
			var transcript string
			if tc.name == "claude" {
				transcript = seedClaudeTranscript(t, home, cwd, claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528))
			} else {
				seedCodexTranscript(t, home, cwd, 240000, 258400)
			}
			captures := map[string]string{pane.ID: tc.busy}
			env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane}, map[string]string{pane.ID: cwd}, captures, nil)
			if transcript != "" {
				env.bindTranscript(pane.PID, transcript)
			}

			decisions := env.rc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "skipped" || decisions[0].SkipReason != "working" || len(env.confirmed) != 0 {
				t.Fatalf("rotation interrupted owned jobs: decisions=%+v confirmed=%v", decisions, env.confirmed)
			}
			if pending, err := store.Get(pane.Title); err != nil || pending != nil {
				t.Fatalf("busy pane acquired a pending rotation: pending=%+v err=%v", pending, err)
			}

			// The newest footer clears the count even while the old job report
			// remains visible. It does not clear a current provider limit.
			captures[pane.ID] = tc.busy + tc.cleared + "Error: rate limit exceeded. Please retry later.\n"
			decisions = env.rc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "skipped" || decisions[0].SkipReason != "rate_limited" || len(env.confirmed) != 0 {
				t.Fatalf("clearing jobs bypassed provider limit: decisions=%+v confirmed=%v", decisions, env.confirmed)
			}

			captures[pane.ID] = tc.busy + tc.cleared
			decisions = env.rc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "auto_confirmed" || len(env.confirmed) != 1 || env.confirmed[0] != pane.Title {
				t.Fatalf("finished jobs did not release rotation: decisions=%+v confirmed=%v", decisions, env.confirmed)
			}
		})
	}
}

// TestRotationChecker_DecisionTable exercises the trigger and every mandatory
// safety gate against real transcript fixtures and fake capture strings.
func TestRotationChecker_DecisionTable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := "/Users/x/proj"

	// Claude fixture: 1 + 1312 + 170000 + 1528 = 172841 tokens.
	// Against the fixed 200000 registry window: 86.4% usage.
	transcriptPath := seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528))
	const wantTokens = 1 + 1312 + 170000 + 1528

	workingCapture := "✻ Simmering… (esc to interrupt · 12s)\n\n ❯\n"
	rateLimitCapture := "Error: rate limit exceeded. Please try again later.\n\n❯ \n"
	gateCapture := "  Browser didn't open? Use the URL below:\n  https://auth.example.com/device\n"
	composerCapture := "● Done.\n\n❯ fix the failing test in foo_test.go\n"
	queuedCapture := "● Done.\n\n❯ \n  Press up to edit queued messages\n"

	cases := []struct {
		name        string
		threshold   float64
		capture     string
		captureErr  error
		wantAction  string
		wantSkip    string
		wantPending bool
	}{
		{name: "below threshold is untouched", threshold: 95, capture: idleCapture, wantAction: "", wantPending: false},
		{name: "above threshold idle pane enqueues", threshold: 80, capture: idleCapture, wantAction: "enqueued", wantPending: true},
		{name: "working pane is skipped", threshold: 80, capture: workingCapture, wantAction: "skipped", wantSkip: "working"},
		{name: "rate limited pane is skipped", threshold: 80, capture: rateLimitCapture, wantAction: "skipped", wantSkip: "rate_limited"},
		{name: "gated pane is skipped", threshold: 80, capture: gateCapture, wantAction: "skipped", wantSkip: "interactive_gate:"},
		{name: "unsubmitted composer input is skipped", threshold: 80, capture: composerCapture, wantAction: "skipped", wantSkip: "unsubmitted_input"},
		{name: "queued messages are skipped", threshold: 80, capture: queuedCapture, wantAction: "skipped", wantSkip: "queued_messages"},
		{name: "capture failure is skipped", threshold: 80, captureErr: errors.New("boom"), wantAction: "skipped", wantSkip: "capture_failed"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := redirectPendingStore(t)
			pane := ccPane("%7", "rotsess__cc_1")
			pane.PID = 101
			env := newRotationTestEnv(t, tc.threshold, false,
				[]tmux.Pane{pane},
				map[string]string{"%7": cwd},
				map[string]string{"%7": tc.capture},
				map[string]error{},
			)
			env.bindTranscript(pane.PID, transcriptPath)
			if tc.captureErr != nil {
				env.rc.capturePane = func(context.Context, string, int) (string, error) { return "", tc.captureErr }
			}

			decisions := env.rc.runOnce(t.Context())
			for _, d := range decisions {
				t.Logf("decision: %+v", d)
			}

			if tc.wantAction == "" {
				if len(decisions) != 0 {
					t.Fatalf("decisions = %+v, want none", decisions)
				}
				if len(env.published) != 0 {
					t.Fatalf("published = %+v, want none", env.published)
				}
				return
			}

			if len(decisions) != 1 {
				t.Fatalf("got %d decisions, want 1: %+v", len(decisions), decisions)
			}
			d := decisions[0]
			if d.Action != tc.wantAction {
				t.Fatalf("action = %q, want %q (decision %+v)", d.Action, tc.wantAction, d)
			}
			if tc.wantSkip != "" && !strings.HasPrefix(d.SkipReason, tc.wantSkip) {
				t.Fatalf("skip reason = %q, want prefix %q", d.SkipReason, tc.wantSkip)
			}

			// Evidence must be transcript-sourced.
			if d.Tokens != wantTokens {
				t.Errorf("evidence tokens = %d, want %d", d.Tokens, wantTokens)
			}
			if d.Limit != 200000 {
				t.Errorf("evidence limit = %d, want 200000", d.Limit)
			}
			if d.Source != transcriptPath {
				t.Errorf("evidence source = %q, want %q", d.Source, transcriptPath)
			}
			if d.Confidence == "" {
				t.Error("evidence confidence is empty")
			}
			wantPct := float64(wantTokens) / 200000 * 100
			if d.UsagePct < wantPct-0.01 || d.UsagePct > wantPct+0.01 {
				t.Errorf("usage pct = %.3f, want %.3f", d.UsagePct, wantPct)
			}

			// Every decision must reach the attention feed with evidence.
			if len(env.published) != 1 {
				t.Fatalf("published %d records, want 1: %+v", len(env.published), env.published)
			}
			rec := env.published[0]
			if rec.Action != "context_rotation" || rec.Session != "rotsess" {
				t.Errorf("published record = %+v", rec)
			}
			if !strings.Contains(rec.MessagePreview, fmt.Sprintf("tokens=%d", wantTokens)) ||
				!strings.Contains(rec.MessagePreview, "limit=200000") ||
				!strings.Contains(rec.MessagePreview, "source="+transcriptPath) ||
				!strings.Contains(rec.MessagePreview, "confidence=") {
				t.Errorf("published evidence missing fields: %q", rec.MessagePreview)
			}

			// Pending storage must match the CLI 'rotate context pending' surface.
			stored, err := store.Get("rotsess__cc_1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantPending {
				if stored == nil {
					t.Fatal("no stored pending rotation after enqueue")
				}
				if stored.PaneID != "%7" || stored.SessionName != "rotsess" {
					t.Errorf("stored pending = %+v", stored)
				}
				if env.rc.rotator.GetPendingRotation("rotsess__cc_1") == nil {
					t.Error("rotator lost in-memory pending rotation")
				}
			} else if stored != nil {
				t.Errorf("unexpected stored pending rotation: %+v", stored)
			}

			if len(env.confirmed) != 0 {
				t.Errorf("auto-confirm fired with auto_confirm=false: %v", env.confirmed)
			}
		})
	}
}

// TestRotationChecker_CodexTranscriptWindow verifies the Codex path: the
// transcript-reported context window (not the models registry) sets the limit.
func TestRotationChecker_CodexTranscriptWindow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/codexproj"
	path := seedCodexTranscript(t, home, cwd, 240000, 258400) // 92.9%

	pane := codPane("%3", "rotsess__cod_1")
	env := newRotationTestEnv(t, 80, false,
		[]tmux.Pane{pane},
		map[string]string{"%3": cwd},
		map[string]string{"%3": idleCapture},
		nil,
	)
	// The registry seam would report a wrong window; the transcript's own
	// window must win.
	env.rc.contextLimit = func(string) (int, bool) {
		t.Error("registry consulted despite transcript window")
		return 1, true
	}

	decisions := env.rc.runOnce(t.Context())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	if len(decisions) != 1 || decisions[0].Action != "enqueued" {
		t.Fatalf("decisions = %+v, want one enqueued", decisions)
	}
	if decisions[0].Limit != 258400 || decisions[0].Tokens != 240000 {
		t.Errorf("evidence = %+v, want tokens=240000 limit=258400", decisions[0])
	}
	if decisions[0].Source != path {
		t.Errorf("source = %q, want %q", decisions[0].Source, path)
	}
}

// TestRotationChecker_AmbiguousCwdIsIgnored verifies the fixed ambiguity rule
// (mirroring robot's resolvePaneTranscripts): when two same-type panes share
// one cwd, neither is attributed a transcript and the trigger never fires.
func TestRotationChecker_AmbiguousCwdIsIgnored(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/proj"
	seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 190000, 1528))

	env := newRotationTestEnv(t, 50, false,
		[]tmux.Pane{ccPane("%1", "rotsess__cc_1"), ccPane("%2", "rotsess__cc_2")},
		map[string]string{"%1": cwd, "%2": cwd},
		map[string]string{"%1": idleCapture, "%2": idleCapture},
		nil,
	)
	env.rc.processUsage = nil // Neither worker has a proven session binding.

	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 0 {
		t.Fatalf("decisions = %+v, want none for ambiguous cwd attribution", decisions)
	}
	if len(env.published) != 0 {
		t.Fatalf("published = %+v, want none", env.published)
	}
}

// TestRotationChecker_SharedCwdPanesBindThroughTheirProcess verifies that in
// the swarm layout (several Claude panes in one directory, where the cwd rule
// must stay silent) a pane whose agent process names its own session is still
// judged, from exactly that transcript, while its unbound sibling is not
// handed the directory's newest transcript.
func TestRotationChecker_SharedCwdPanesBindThroughTheirProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/proj"
	// The directory's newest transcript (95.4%) belongs to neither reading.
	seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 190000, 1528))
	boundPath := filepath.Join(t.TempDir(), "bound-session.jsonl")
	if err := os.WriteFile(boundPath, []byte(claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	bound, unbound := ccPane("%1", "rotsess__cc_1"), ccPane("%2", "rotsess__cc_2")
	bound.PID, unbound.PID = 101, 102
	env := newRotationTestEnv(t, 50, false,
		[]tmux.Pane{bound, unbound},
		map[string]string{"%1": cwd, "%2": cwd},
		map[string]string{"%1": idleCapture, "%2": idleCapture},
		nil,
	)
	env.rc.processUsage = func(agentType string, panePID int) (*ntmctx.TranscriptUsage, bool) {
		if agentType != "claude" || panePID != 101 {
			return nil, false
		}
		usage, err := ntmctx.ReadLatestTranscriptUsage(boundPath)
		return usage, err == nil && usage != nil
	}

	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 1 {
		t.Fatalf("decisions = %+v, want exactly the bound pane judged", decisions)
	}
	d := decisions[0]
	if d.PaneID != "%1" || d.Action != "enqueued" || d.Source != boundPath || d.Tokens != 1+1312+170000+1528 {
		t.Fatalf("decision = %+v, want %%1 enqueued from %s with 172841 tokens", d, boundPath)
	}

	// Production wiring binds through the process tree too (with caller context propagation).
	prod := newRotationChecker("rotsess", t.TempDir(), CoordinatorConfig{RotationUsageThreshold: 50}, nil)
	if prod == nil || (prod.processUsage == nil && prod.processUsageContext == nil) {
		t.Fatal("production rotation checker has no process-session binding")
	}
}

// #440: the only managed Claude pane does not own the shared directory's
// newest transcript. A standalone supervisor in a user pane can write it.
// Exercise the production PID/start-time binding, native reader and durable
// enqueue path, including the reverse usage readings that must still rotate
// the worker when its own conversation is full.
func TestRotationCheckerClaudeRequiresOwnProcessSession(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		workerTokens, supervisorTokens int
		binding                        string
		peer                           bool
		wantAction, wantSkip           string
	}{
		{name: "newer full supervisor cannot rotate low worker", workerTokens: 20000, supervisorTokens: 900000},
		{name: "full worker rotates despite newer low supervisor", workerTokens: 900000, supervisorTokens: 20000, wantAction: "auto_confirmed"},
		{name: "bound worker with managed and unmanaged peers", workerTokens: 900000, supervisorTokens: 20000, peer: true, wantAction: "auto_confirmed"},
		{name: "unbound worker with standalone supervisor", workerTokens: 20000, supervisorTokens: 900000, binding: "missing"},
		{name: "injected workspace reader cannot authorize unbound worker", workerTokens: 20000, supervisorTokens: 900000, binding: "injected"},
		{name: "reused pid record cannot authorize worker", workerTokens: 20000, supervisorTokens: 900000, binding: "stale"},
		{name: "bound transcript has not been created", supervisorTokens: 900000, binding: "no transcript"},
		{name: "session switches before enqueue", workerTokens: 900000, supervisorTokens: 20000, binding: "switch", wantAction: "skipped", wantSkip: "context_usage_changed"},
		{name: "binding disappears before enqueue", workerTokens: 900000, supervisorTokens: 20000, binding: "invalidated", wantAction: "skipped", wantSkip: "context_usage_changed"},
		{name: "compaction changes accounting before enqueue", workerTokens: 900000, supervisorTokens: 20000, binding: "compacted", wantAction: "skipped", wantSkip: "context_usage_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			store := redirectPendingStore(t)
			workerPID, workerStart := startRotationClaudeProcess(t, cwd)
			supervisorPID, supervisorStart := startRotationClaudeProcess(t, cwd)
			const workerSession = "11111111-1111-4111-8111-111111111111"
			const supervisorSession = "22222222-2222-4222-8222-222222222222"
			const nextSession = "33333333-3333-4333-8333-333333333333"
			now := time.Now()
			workerPath := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd), workerSession+".jsonl")
			if tc.binding != "no transcript" {
				workerPath = seedRotationClaudeSession(t, home, cwd, workerSession, tc.workerTokens, now.Add(-2*time.Minute))
			}
			supervisorPath := seedRotationClaudeSession(t, home, cwd, supervisorSession, tc.supervisorTokens, now.Add(-time.Minute))
			writeRotationClaudeRecord(t, home, cwd, supervisorPID, supervisorSession, supervisorStart)
			if tc.binding != "missing" && tc.binding != "injected" {
				start := workerStart
				if tc.binding == "stale" {
					start += "0"
				}
				writeRotationClaudeRecord(t, home, cwd, workerPID, workerSession, start)
			}
			// Verify the misleading directory heuristic is actually reachable.
			if latest, ok := ntmctx.LatestAgentTranscriptUsage("claude", cwd, time.Time{}); !ok || latest.Path != supervisorPath {
				t.Fatalf("fixture did not make the standalone supervisor newest: %+v, %t", latest, ok)
			}
			worker := ccPane("%1", "bound-session__cc_1")
			worker.PID = workerPID
			panes := []tmux.Pane{worker}
			if tc.peer {
				peerPID, peerStart := startRotationClaudeProcess(t, cwd)
				seedRotationClaudeSession(t, home, cwd, nextSession, 10000, now.Add(-3*time.Minute))
				writeRotationClaudeRecord(t, home, cwd, peerPID, nextSession, peerStart)
				peer := ccPane("%3", "bound-session__cc_2")
				peer.PID = peerPID
				panes = append(panes, peer)
			}
			rc := newRotationChecker("bound-session", cwd, CoordinatorConfig{RotationUsageThreshold: 80, RotationAutoConfirm: true}, nil)
			rc.lifecycle = rotation.NewLifecycleCoordinator()
			rc.getPanes = func(context.Context, string) ([]tmux.Pane, error) { return panes, nil }
			rc.paneCwdContext = func(context.Context, string) (string, bool) { return cwd, true }
			rc.allPanes = func(context.Context) (map[string][]tmux.Pane, error) {
				return map[string][]tmux.Pane{
					"bound-session":      panes,
					"supervisor-session": {{ID: "%2", PID: supervisorPID, Type: tmux.AgentUser}},
				}, nil
			}
			if tc.binding == "injected" {
				rc.transcriptUsage = func(string, string) (*ntmctx.TranscriptUsage, bool) {
					t.Error("unbound Claude reached a workspace-only reader")
					return ntmctx.LatestAgentTranscriptUsage("claude", cwd, time.Time{})
				}
			}
			rc.capturePane = func(context.Context, string, int) (string, error) {
				switch tc.binding {
				case "switch":
					seedRotationClaudeSession(t, home, cwd, nextSession, tc.workerTokens, now)
					writeRotationClaudeRecord(t, home, cwd, workerPID, nextSession, workerStart)
				case "invalidated":
					writeRotationClaudeRecord(t, home, cwd, workerPID, workerSession, workerStart+"0")
				case "compacted":
					seedRotationClaudeSession(t, home, cwd, workerSession, 20000, now)
				}
				return idleCapture, nil
			}
			confirmed := 0
			rc.confirm = func(context.Context, string) ntmctx.RotationResult {
				confirmed++
				return ntmctx.RotationResult{Success: true, State: ntmctx.RotationStateCompleted}
			}
			rc.publish, rc.publishForecast = nil, nil
			decisions := rc.runOnce(t.Context())
			if tc.wantAction == "" {
				if len(decisions) != 0 {
					t.Fatalf("unproven or low worker usage triggered rotation: %+v", decisions)
				}
			} else if len(decisions) != 1 || decisions[0].Action != tc.wantAction || decisions[0].SkipReason != tc.wantSkip ||
				decisions[0].PaneID != worker.ID || decisions[0].Source != workerPath || decisions[0].Tokens != tc.workerTokens || decisions[0].Limit != 1000000 {
				t.Fatalf("decisions = %+v, want only worker's own %s reading (%d tokens), action=%s skip=%s", decisions, workerPath, tc.workerTokens, tc.wantAction, tc.wantSkip)
			}
			pending, err := store.Get(worker.Title)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantAction == "auto_confirmed" {
				if pending == nil || confirmed != 1 {
					t.Fatalf("bound worker did not reach durable enqueue and confirmation: pending=%+v confirms=%d", pending, confirmed)
				}
			} else if pending != nil || confirmed != 0 {
				t.Fatalf("unsafe worker rotation persisted: pending=%+v confirms=%d", pending, confirmed)
			}
		})
	}
}

func writeRotationClaudeTranscript(t *testing.T, home, cwd, id string, tokens int, at time.Time) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	data := fmt.Sprintf("{\"type\":\"assistant\",\"cwd\":%q,\"sessionId\":%q,\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"model\":\"claude-opus-4\",\"usage\":{\"input_tokens\":%d}}}\n", cwd, id, at.UTC().Format(time.RFC3339Nano), tokens)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeRotationClaudeSessionRecord(t *testing.T, home string, pid, recordedPID int, id, cwd, start string) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"pid": recordedPID, "sessionId": id, "cwd": cwd, "procStart": start, "kind": "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// GH #440: the sole managed worker can share its transcript store with a
// standalone supervisor. Exercise production process discovery and native
// parsing through the tick, with a newer foreign transcript also genuinely
// open in the worker. Session ownership is never injected.
func TestRotationCheckerClaudeSessionBinding(t *testing.T) {
	for _, fallback := range []string{"server_inventory", "injected_workspace_reader"} {
		t.Run(fallback, func(t *testing.T) {
			for _, tc := range []struct {
				name               string
				worker, supervisor int
				binding, change    string
				mixed              bool
				wantAction         string
			}{
				{name: "low worker newer high supervisor", worker: 20000, supervisor: 180000},
				{name: "high worker newer low supervisor", worker: 180000, supervisor: 20000, wantAction: "auto_confirmed"},
				{name: "bound worker survives other provider fallback", worker: 180000, supervisor: 20000, mixed: true, wantAction: "auto_confirmed"},
				{name: "missing own metadata", worker: 20000, supervisor: 180000, binding: "missing"},
				{name: "stale process start", worker: 20000, supervisor: 180000, binding: "stale"},
				{name: "wrong process id", worker: 20000, supervisor: 180000, binding: "wrong_pid"},
				{name: "missing own transcript", worker: 20000, supervisor: 180000, binding: "missing_transcript"},
				{name: "unknown pane process", worker: 20000, supervisor: 180000, binding: "unknown_pid"},
				{name: "session changed during capture", worker: 180000, supervisor: 180000, change: "session", wantAction: "skipped"},
				{name: "compacted during capture", worker: 180000, supervisor: 180000, change: "compaction", wantAction: "skipped"},
				{name: "binding lost during capture", worker: 180000, supervisor: 180000, change: "lost", wantAction: "skipped"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					home, cwd := t.TempDir(), t.TempDir()
					t.Setenv("HOME", home)
					t.Setenv("USERPROFILE", home)
					originalClient := tmux.DefaultClient
					tmux.DefaultClient = tmux.NewClient("")
					t.Cleanup(func() { tmux.DefaultClient = originalClient })
					pending := redirectPendingStore(t)
					const workerID = "11111111-1111-4111-8111-111111111111"
					const supervisorID = "22222222-2222-4222-8222-222222222222"
					const clearedID = "33333333-3333-4333-8333-333333333333"
					now := time.Now()
					workerPath := filepath.Join(home, ".claude", "projects", ntmctx.MungeProjectPath(cwd), workerID+".jsonl")
					if tc.binding != "missing_transcript" {
						writeRotationClaudeTranscript(t, home, cwd, workerID, tc.worker, now.Add(-2*time.Minute))
					}
					supervisorPath := writeRotationClaudeTranscript(t, home, cwd, supervisorID, tc.supervisor, now.Add(-time.Minute))
					foreign, err := os.Open(supervisorPath)
					if err != nil {
						t.Fatal(err)
					}
					defer foreign.Close()
					workerPID, workerStart := startRotationClaudeProcess(t, cwd, foreign)
					supervisorPID, supervisorStart := startRotationClaudeProcess(t, cwd)
					writeRotationClaudeSessionRecord(t, home, supervisorPID, supervisorPID, supervisorID, cwd, supervisorStart)
					if tc.binding != "missing" {
						pid, start := workerPID, workerStart
						if tc.binding == "wrong_pid" {
							pid++
						}
						if tc.binding == "stale" {
							start += "0"
						}
						writeRotationClaudeSessionRecord(t, home, workerPID, pid, workerID, cwd, start)
					}
					if latest, ok := ntmctx.LatestAgentTranscriptUsage("claude", cwd, time.Time{}); !ok || latest.Path != supervisorPath || latest.Tokens != tc.supervisor {
						t.Fatalf("fixture must expose the newer supervisor transcript: %+v, found=%t", latest, ok)
					}
					session := testSessionName(t, "claude-binding")
					pane := ccPane(testPaneID(t), session+"__cc_1")
					pane.PID = workerPID
					if tc.binding == "unknown_pid" {
						pane.PID = 0
					}
					panes := []tmux.Pane{pane}
					if tc.mixed {
						panes = append(panes, codPane("%441", session+"__cod_1"))
					}
					env := newRotationTestEnv(t, 60, true, panes, nil, nil, nil)
					env.rc.session, env.rc.workDir = session, cwd
					env.rc.processUsageContext = ntmctx.ProcessTranscriptUsage
					if tc.binding != "" {
						// Other triggers must not rescue an unproven binding.
						env.rc.restartTokensAbove, env.rc.restartSessionAge = 1, time.Hour
						env.rc.sessionCreated = func(context.Context, string) (time.Time, bool) {
							return now.Add(-2 * time.Hour), true
						}
					}
					cwdReads, fleetReads, workspaceReads, captures := 0, 0, 0, 0
					env.rc.paneCwd = func(id string) (string, bool) {
						cwdReads++
						return cwd, true
					}
					env.rc.allPanes = func(context.Context) (map[string][]tmux.Pane, error) {
						fleetReads++
						return map[string][]tmux.Pane{
							session:                 panes,
							"standalone-supervisor": {{ID: "%440", PID: supervisorPID, Type: tmux.AgentUser, Width: 120}},
						}, nil
					}
					env.rc.transcriptUsage = nil
					if fallback == "injected_workspace_reader" {
						env.rc.transcriptUsage = func(provider, cwd string) (*ntmctx.TranscriptUsage, bool) {
							workspaceReads++
							if provider == "claude" {
								t.Error("Claude binding used the workspace reader")
							}
							return ntmctx.LatestAgentTranscriptUsage(provider, cwd, time.Time{})
						}
					}
					env.rc.capturePane = func(context.Context, string, int) (string, error) {
						captures++
						switch tc.change {
						case "session":
							writeRotationClaudeTranscript(t, home, cwd, clearedID, tc.worker, time.Now())
							writeRotationClaudeSessionRecord(t, home, workerPID, workerPID, clearedID, cwd, workerStart)
						case "compaction":
							writeRotationClaudeTranscript(t, home, cwd, workerID, 20000, time.Now())
						case "lost":
							writeRotationClaudeSessionRecord(t, home, workerPID, workerPID, workerID, cwd, workerStart+"0")
						}
						return idleCapture, nil
					}

					decisions := env.rc.runOnce(t.Context())
					if tc.mixed && (cwdReads == 0 || (fallback == "server_inventory" && fleetReads == 0) || (fallback == "injected_workspace_reader" && workspaceReads == 0)) {
						t.Fatalf("mixed-provider fixture missed fallback: cwd=%d fleet=%d reader=%d", cwdReads, fleetReads, workspaceReads)
					}
					stored, err := pending.Get(pane.Title)
					if err != nil {
						t.Fatal(err)
					}
					if tc.wantAction == "" {
						if len(decisions) != 0 || len(env.confirmed) != 0 || stored != nil || captures != 0 || len(env.published) != 0 {
							t.Fatalf("unproven or below-threshold session triggered rotation: decisions=%+v confirmed=%v pending=%+v captures=%d", decisions, env.confirmed, stored, captures)
						}
						return
					}
					if len(decisions) != 1 || decisions[0].Action != tc.wantAction || captures != 1 {
						t.Fatalf("decisions=%+v captures=%d, want one %s decision", decisions, captures, tc.wantAction)
					}
					if d := decisions[0]; d.PaneID != pane.ID || d.Source != workerPath || d.Tokens != tc.worker || d.Limit != 200000 {
						t.Fatalf("rotation used another session's evidence: %+v, want %s", d, workerPath)
					}
					if tc.wantAction == "skipped" {
						if decisions[0].SkipReason != "context_usage_changed" || stored != nil || len(env.confirmed) != 0 || env.rc.rotator.GetPendingRotation(pane.Title) != nil {
							t.Fatalf("changed session authorized rotation: decisions=%+v confirmed=%v pending=%+v", decisions, env.confirmed, stored)
						}
						return
					}
					if stored == nil || stored.PaneID != pane.ID || stored.SessionName != session || len(env.confirmed) != 1 || env.confirmed[0] != pane.Title || len(env.published) != 2 {
						t.Fatalf("bound high worker did not reach pending/confirm: confirmed=%v pending=%+v published=%+v", env.confirmed, stored, env.published)
					}
				})
			}
		})
	}
}

// bd-z92f0: rotation history now records requests that compaction averted. The
// production checker's session-age clock must restart only at a real rotation,
// because an averted request kept the original conversation.
func TestRotationCheckerSessionAgeIgnoresAvertedRotations(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const session, agentID, paneID = "agesess", "agesess__cc_1", "%1"
	prod := newRotationChecker(session, t.TempDir(), CoordinatorConfig{RotationUsageThreshold: 50}, nil)
	if prod == nil || prod.lastPaneRotatedAt == nil {
		t.Fatal("production rotation checker has no rotation-history clock")
	}

	store := ntmctx.NewRotationHistoryStore()
	rotatedAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	if err := store.Append(&ntmctx.RotationRecord{ID: "rot-real", Timestamp: rotatedAt, SessionName: session,
		AgentID: agentID, NewAgentID: agentID, NewPaneID: paneID, AgentType: "claude", Method: ntmctx.RotationThresholdExceeded, Success: true}); err != nil {
		t.Fatal(err)
	}
	compaction := &ntmctx.CompactionResult{Success: true, Method: ntmctx.CompactionBuiltin, UsageBefore: 90, UsageAfter: 20}
	averted := ntmctx.NewAvertedRotationRecord(time.Now().Add(-time.Minute), session, agentID, "cc", "", ntmctx.RotationThresholdExceeded, 90, compaction)
	if err := store.Append(averted); err != nil {
		t.Fatal(err)
	}
	// Earlier builds of the averted feature wrote averted requests with
	// success true; the history file may still hold them.
	legacy := *averted
	legacy.ID, legacy.Timestamp, legacy.Success = "rot-legacy-averted", time.Now().Add(-30*time.Second), true
	if err := store.Append(&legacy); err != nil {
		t.Fatal(err)
	}

	got, ok := prod.lastPaneRotatedAt(session, paneID, agentID)
	if !ok || !got.Equal(rotatedAt) {
		t.Fatalf("lastPaneRotatedAt = %v, %v; want the real rotation at %v, not an averted request (%v, legacy %v)", got, ok, rotatedAt, averted.Timestamp, legacy.Timestamp)
	}
}

// ompGaugeCapture renders a live Oh My Pi composer (captured from omp v18.2.3,
// unicode symbol preset) whose border gauge reports pct of a 262K window.
// spinner is "" for an idle pane or e.g. "⠧ 1s > " for a running turn.
func ompGaugeCapture(spinner, pct string) string {
	return " ok\n\n" +
		"╭── " + spinner + "⬢ Union Alpha > 🗑 omp-probe ▶─────" + pct + "─────────────────────────────────────────────────────────┃──────────262K───╮\n" +
		"╰─                                                                                                                    ─╯\n"
}

func ompPane(id, title string) tmux.Pane {
	return tmux.Pane{ID: id, Title: title, Type: tmux.AgentOmp, Width: 120}
}

// Preserve the real 200-column OpenCode session viewport's sidebar/composer
// geometry. Only the in-flight hint, accounting values, and held draft vary.
func opencodeGaugeCapture(t *testing.T, draft, tokens, pct string) string {
	t.Helper()
	data, err := os.ReadFile("../agent/testdata/opencode_working.txt")
	if err != nil {
		t.Fatal(err)
	}
	capture := strings.NewReplacer("0 tokens", tokens+" tokens", "0% used", pct+"% used",
		"⬝⬝⬝⬝■■■■  esc interrupt", "").Replace(string(data))
	if draft != "" {
		capture = strings.Replace(capture, "  ┃\n  ┃\n  ┃  Build",
			"  ┃  "+strings.ReplaceAll(draft, "\n", "\n  ┃  ")+"\n  ┃\n  ┃  Build", 1)
	}
	return capture
}

func TestRotationChecker_OpenCodeNativeGauge(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%t", remote), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			store := redirectPendingStore(t)
			originalRemote := tmux.DefaultClient.Remote
			t.Cleanup(func() { tmux.DefaultClient.Remote = originalRemote })
			tmux.DefaultClient.Remote = ""
			if remote {
				tmux.DefaultClient.Remote = "remote.example"
			}
			panes := []tmux.Pane{
				{ID: "%25", Title: "rotsess__oc_1", Type: tmux.AgentOpencode, Width: 200},
				{ID: "%26", Title: "rotsess__oc_2", Type: tmux.AgentOpencode, Width: 200},
				{ID: "%27", Title: "rotsess__oc_3", Type: tmux.AgentOpencode, Width: 200},
			}
			env := newRotationTestEnv(t, 80, false, panes, nil, map[string]string{
				"%25": opencodeGaugeCapture(t, "", "180,000", "90"),
				"%26": opencodeGaugeCapture(t, "", "40,000", "20"),
				"%27": opencodeGaugeCapture(t, "", "190,000", "95") + "  esc interrupt\n",
			}, nil)
			env.rc.contextLimit = func(string) (int, bool) {
				t.Error("OpenCode native accounting used a guessed model window")
				return 0, false
			}
			env.rc.paneCwd = func(string) (string, bool) {
				t.Error("OpenCode native accounting consulted a workspace transcript")
				return "", false
			}
			env.rc.processUsage = func(string, int) (*ntmctx.TranscriptUsage, bool) {
				t.Error("OpenCode native accounting consulted a process transcript")
				return nil, false
			}
			decisions := env.rc.runOnce(t.Context())
			t.Logf("remote=%t decisions=%+v published=%+v", remote, decisions, env.published)
			if len(decisions) != 2 || decisions[0].PaneID != "%25" || decisions[0].Action != "enqueued" ||
				decisions[1].PaneID != "%27" || decisions[1].SkipReason != "working" {
				t.Fatalf("native gauge decisions = %+v", decisions)
			}
			if d := decisions[0]; d.Tokens != 180000 || d.Limit != 200000 || d.UsagePct != 90 || d.Source != "status_bar" {
				t.Fatalf("native evidence = %+v", d)
			}
			pending, err := store.Get("rotsess__oc_1")
			if err != nil || pending == nil || pending.PaneID != "%25" {
				t.Fatalf("pending rotation = %+v, %v", pending, err)
			}
		})
	}
}

func TestRotationChecker_OpenCodeGaugeAdmission(t *testing.T) {
	idle := opencodeGaugeCapture(t, "", "180,000", "90")
	noGauge := strings.Replace(idle, "Context", "Telemetry unavailable", 1)
	for _, tc := range []struct {
		name, initial, latest string
		wantReason            string
	}{
		{name: "no native capacity", initial: opencodeGaugeCapture(t, "", "0", "0")},
		{name: "percentage alone", initial: strings.Replace(idle, "180,000 tokens", "context measurement unavailable", 1)},
		{name: "stale composer", initial: idle + "new unframed output\nnew unframed output\nnew unframed output\n"},
		{name: "quoted transcript gauge", initial: "Context\n180,000 tokens\n90% used\n" + noGauge},
		{name: "indented transcript gauge", initial: strings.Repeat(" ", 120) + "Context\n" + strings.Repeat(" ", 120) + "180,000 tokens\n" + strings.Repeat(" ", 120) + "90% used\n" + noGauge},
		{name: "quoted draft gauge", initial: strings.Replace(opencodeGaugeCapture(t, "Context\n180,000 tokens\n90% used", "180,000", "90"), "Context", "Telemetry unavailable", 1)},
		{name: "misaligned native gauge", initial: strings.Replace(idle, "180,000 tokens", " 180,000 tokens", 1)},
		{name: "prior conversation gauge", initial: idle + noGauge},
		{name: "held draft", initial: opencodeGaugeCapture(t, "do not discard", "180,000", "90"), wantReason: "unsubmitted_input"},
		{name: "changed conversation", initial: idle, latest: opencodeGaugeCapture(t, "", "10,000", "5"), wantReason: "context_usage_changed"},
		{name: "native accounting disappeared", initial: idle, latest: strings.Replace(idle, "180,000 tokens", "context measurement unavailable", 1), wantReason: "context_usage_changed"},
		{name: "started working", initial: idle, latest: idle + "  esc interrupt\n", wantReason: "working"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := redirectPendingStore(t)
			pane := tmux.Pane{ID: "%28", Title: "rotsess__oc_1", Type: tmux.AgentOpencode, Width: 200}
			env := newRotationTestEnv(t, 80, false, []tmux.Pane{pane}, nil, nil, nil)
			captures := 0
			env.rc.capturePane = func(context.Context, string, int) (string, error) {
				captures++
				if captures > 1 && tc.latest != "" {
					return tc.latest, nil
				}
				return tc.initial, nil
			}
			decisions := env.rc.runOnce(t.Context())
			t.Logf("initial=%q latest=%q decisions=%+v", tc.initial, tc.latest, decisions)
			if tc.wantReason == "" {
				if len(decisions) != 0 {
					t.Fatalf("unproven native accounting triggered rotation: %+v", decisions)
				}
			} else if len(decisions) != 1 || decisions[0].Action != "skipped" || decisions[0].SkipReason != tc.wantReason {
				t.Fatalf("decisions = %+v, want skipped/%s", decisions, tc.wantReason)
			}
			if pending, err := store.Get(pane.Title); err != nil || pending != nil {
				t.Fatalf("unsafe rotation persisted: pending=%+v error=%v", pending, err)
			}
		})
	}
}

func TestRotationChecker_OpenCodeGaugeSurvivesOtherProviderAttribution(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	redirectPendingStore(t)
	originalRemote := tmux.DefaultClient.Remote
	t.Cleanup(func() { tmux.DefaultClient.Remote = originalRemote })
	tmux.DefaultClient.Remote = ""
	cwd := t.TempDir()
	panes := []tmux.Pane{
		{ID: "%32", Title: "rotsess__oc_1", Type: tmux.AgentOpencode, Width: 200},
		codPane("%33", "rotsess__cod_1"),
	}
	env := newRotationTestEnv(t, 80, false, panes, map[string]string{"%33": cwd}, map[string]string{
		"%32": opencodeGaugeCapture(t, "", "180,000", "90"), "%33": idleCapture,
	}, nil)
	env.rc.transcriptUsage = nil // Exercise the production server-scoped fallback.
	env.rc.allPanes = func(context.Context) (map[string][]tmux.Pane, error) {
		return map[string][]tmux.Pane{"rotsess": panes}, nil
	}
	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].PaneID != "%32" || decisions[0].Action != "enqueued" {
		t.Fatalf("other provider attribution discarded OpenCode's own gauge: %+v", decisions)
	}
}

func TestRotationChecker_OpenCodeAutoConfirm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	redirectPendingStore(t)
	pane := tmux.Pane{ID: "%29", Title: "rotsess__oc_1", Type: tmux.AgentOpencode, Width: 200}
	env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane}, nil,
		map[string]string{pane.ID: opencodeGaugeCapture(t, "", "180,000", "90")}, nil)
	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].Action != "auto_confirmed" || len(env.confirmed) != 1 || env.confirmed[0] != pane.Title {
		t.Fatalf("OpenCode did not reach existing confirm path: decisions=%+v confirmed=%v", decisions, env.confirmed)
	}
	if len(env.published) != 2 || env.published[0].ReasonCode != "context_rotation_enqueued" || env.published[1].ReasonCode != "context_rotation_auto_confirm" {
		t.Fatalf("rotation request/outcome evidence = %+v", env.published)
	}
	if state := env.rc.ctxMonitor.GetState(pane.Title); state == nil {
		t.Fatal("OpenCode was not registered with the rotator monitor")
	}
}

// Pi renders its own context gauge in the footer ("90%/200k" in the fixture),
// so that reading is measured, pane-attributed evidence and may rotate the
// pane (see TestRotationPiGaugeAndServerScopedTranscript). Without a bound
// planner log, Antigravity cannot borrow a workspace reading.
func TestRotationChecker_NoInventedAntigravityUsage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	redirectPendingStore(t)

	panes := []tmux.Pane{
		{ID: "%30", Title: "rotsess__pi_1", Type: tmux.AgentPi, PID: 101, Width: 120},
		{ID: "%31", Title: "rotsess__agy_1", Type: tmux.AgentAntigravity, PID: 102, Width: 120},
	}
	env := newRotationTestEnv(t, 80, true, panes, nil, map[string]string{
		"%30": piNudgeCapture("", false),
		"%31": antigravityNudgeCapture("", false),
	}, nil)
	env.rc.processUsage = func(provider string, pid int) (*ntmctx.TranscriptUsage, bool) {
		if provider != "antigravity" || pid != 102 {
			t.Fatalf("unexpected process lookup for %s/%d", provider, pid)
		}
		return nil, false
	}
	env.rc.paneCwd = func(id string) (string, bool) {
		if id == "%31" {
			t.Fatal("Antigravity attempted cwd attribution")
		}
		return "", false
	}
	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].PaneID != "%30" || decisions[0].Source != "status_bar" {
		t.Fatalf("decisions = %+v, want only the pi pane, from its footer gauge", decisions)
	}
	for _, id := range env.confirmed {
		if id != "rotsess__pi_1" {
			t.Fatalf("unknown native usage triggered rotation: confirmed=%v", env.confirmed)
		}
	}
	for _, rec := range env.published {
		for _, target := range rec.Targets {
			if target != "rotsess__pi_1" {
				t.Fatalf("unknown native usage triggered rotation: published=%+v", env.published)
			}
		}
	}
}

func TestRotationCheckerAntigravityRequiresStableAccounting(t *testing.T) {
	for _, tc := range []struct{ name, action, reason string }{
		{"bound", "enqueued", ""},
		{"no identity", "", ""},
		{"estimated window", "", ""},
		{"stale", "skipped", "stale_transcript"},
		{"checkpoint", "skipped", "context_usage_changed"},
		{"changed conversation", "skipped", "context_usage_changed"},
		{"working", "skipped", "working"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			redirectPendingStore(t)
			pane := tmux.Pane{ID: "%31", Title: "rotsess__agy_1", Type: tmux.AgentAntigravity, PID: 102, Width: 120}
			env := newRotationTestEnv(t, 80, false, []tmux.Pane{pane}, nil, map[string]string{
				"%31": antigravityNudgeCapture("", tc.name == "working"),
			}, nil)
			now := time.Now().UTC()
			reads := 0
			env.rc.processUsage = func(provider string, pid int) (*ntmctx.TranscriptUsage, bool) {
				if provider != "antigravity" || pid != pane.PID {
					t.Fatalf("unexpected process lookup %s/%d", provider, pid)
				}
				reads++
				u := &ntmctx.TranscriptUsage{
					Path: "/store/brain/active/.system_generated/logs/transcript.jsonl", ProviderSessionID: "active",
					Model: "gemini-4-neon-xhigh", Tokens: 164000, UpdatedAt: now,
				}
				switch tc.name {
				case "no identity":
					u.ProviderSessionID = ""
				case "estimated window":
					u.WindowEstimated = true
				case "stale":
					u.UpdatedAt = now.Add(-time.Hour)
				case "checkpoint":
					if reads > 1 {
						return nil, false
					}
				case "changed conversation":
					if reads > 1 {
						u.ProviderSessionID = "other"
					}
				}
				return u, true
			}
			decisions := env.rc.runOnce(t.Context())
			if tc.action == "" {
				if len(decisions) != 0 {
					t.Fatalf("invented rotation: %+v", decisions)
				}
			} else if len(decisions) != 1 || decisions[0].Action != tc.action || decisions[0].SkipReason != tc.reason ||
				decisions[0].UsagePct != 82 {
				t.Fatalf("rotation decisions = %+v, want %s/%s at 82%%", decisions, tc.action, tc.reason)
			}
		})
	}
}

func TestRotationChecker_PiStatusBarGauge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)

	panes := []tmux.Pane{
		{ID: "%32", Title: "rotsess__pi_idle", Type: tmux.AgentPi, Width: 120},
		{ID: "%33", Title: "rotsess__pi_busy", Type: tmux.AgentPi, Width: 120},
		{ID: "%34", Title: "rotsess__pi_unknown", Type: tmux.AgentPi, Width: 120},
	}
	env := newRotationTestEnv(t, 80, false, panes, nil, map[string]string{
		"%32": piNudgeCapture("", false),
		"%33": piNudgeCapture("", true),
		"%34": piNoGaugeCapture("", false),
	}, nil)
	env.rc.processUsage = func(string, int) (*ntmctx.TranscriptUsage, bool) { return nil, false }
	env.rc.transcriptUsage = func(string, string) (*ntmctx.TranscriptUsage, bool) { return nil, false }

	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 2 {
		t.Fatalf("decisions = %+v, want idle 90%% pane enqueued and busy 90%% pane skipped", decisions)
	}
	got := map[string]rotationDecision{}
	for _, d := range decisions {
		got[d.PaneID] = d
	}
	if idle := got["%32"]; idle.Action != "enqueued" || idle.Tokens != 180000 || idle.Limit != 200000 || idle.Source != "status_bar" {
		t.Errorf("idle 90%% Pi decision = %+v, want enqueued tokens=180000 limit=200000 source=status_bar", idle)
	}
	if busy := got["%33"]; busy.Action != "skipped" || busy.SkipReason != "working" {
		t.Errorf("busy Pi decision = %+v, want skipped:working", busy)
	}
	if _, ok := got["%34"]; ok {
		t.Errorf("no-gauge Pi pane must not trigger rotation: %+v", got["%34"])
	}
}

// TestRotationChecker_OmpStatusBarGauge verifies omp panes are triggered from
// their own composer-border context gauge: the reading is pane-attributed, so
// two omp panes sharing one cwd (the swarm layout that leaves transcripts
// ambiguous) are still judged individually, with omp's own window as the
// limit and "status_bar" as the evidence source. A running turn is refused by
// the omp working detector at fire time.
func TestRotationChecker_OmpStatusBarGauge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/ompswarm"

	env := newRotationTestEnv(t, 80, false,
		[]tmux.Pane{ompPane("%5", "rotsess__omp_1"), ompPane("%6", "rotsess__omp_2"), ompPane("%7", "rotsess__omp_3")},
		map[string]string{"%5": cwd, "%6": cwd, "%7": cwd},
		map[string]string{
			"%5": ompGaugeCapture("", "91%"),
			"%6": ompGaugeCapture("", "20%"),
			"%7": ompGaugeCapture("⠧ 1s > ", "95%"),
		},
		nil,
	)
	env.rc.contextLimit = func(string) (int, bool) {
		t.Error("registry consulted despite omp's own window")
		return 1, true
	}

	decisions := env.rc.runOnce(t.Context())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	if len(decisions) != 2 {
		t.Fatalf("decisions = %+v, want the 91%% pane enqueued and the busy 95%% pane skipped", decisions)
	}
	got := map[string]rotationDecision{}
	for _, d := range decisions {
		got[d.PaneID] = d
	}
	idle := got["%5"]
	if idle.Action != "enqueued" || idle.Limit != 262000 || idle.Tokens != 238420 || idle.Source != "status_bar" {
		t.Errorf("idle 91%% pane decision = %+v, want enqueued tokens=238420 limit=262000 source=status_bar", idle)
	}
	if busy := got["%7"]; busy.Action != "skipped" || busy.SkipReason != "working" {
		t.Errorf("busy pane decision = %+v, want skipped:working", busy)
	}
	if _, ok := got["%6"]; ok {
		t.Errorf("20%% pane must stay below the threshold: %+v", got["%6"])
	}
}

// TestRotationChecker_AutoConfirm verifies auto_confirm executes through the
// confirm path after enqueueing, and that the rotator's monitor knows the
// agent.
func TestRotationChecker_AutoConfirm(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := redirectPendingStore(t)
	cwd := "/Users/x/proj"
	transcript := seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528))

	pane := ccPane("%7", "rotsess__cc_1")
	pane.PID = 101
	env := newRotationTestEnv(t, 80, true,
		[]tmux.Pane{pane},
		map[string]string{"%7": cwd},
		map[string]string{"%7": idleCapture},
		nil,
	)
	env.bindTranscript(pane.PID, transcript)

	decisions := env.rc.runOnce(t.Context())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	if len(decisions) != 1 || decisions[0].Action != "auto_confirmed" {
		t.Fatalf("decisions = %+v, want one auto_confirmed", decisions)
	}
	if len(env.confirmed) != 1 || env.confirmed[0] != "rotsess__cc_1" {
		t.Fatalf("confirmed = %v, want [rotsess__cc_1]", env.confirmed)
	}
	// Enqueue request + confirm outcome must both be published.
	if len(env.published) != 2 {
		t.Fatalf("published %d records, want 2: %+v", len(env.published), env.published)
	}
	if env.published[0].ReasonCode != "context_rotation_enqueued" ||
		env.published[1].ReasonCode != "context_rotation_auto_confirm" {
		t.Errorf("reason codes = %q, %q", env.published[0].ReasonCode, env.published[1].ReasonCode)
	}
	if state := env.rc.ctxMonitor.GetState("rotsess__cc_1"); state == nil {
		t.Error("agent not registered in rotator monitor before confirm")
	}
	// The pending entry stays owned by the confirm path (faked here), so the
	// store still holds it; a real ConfirmRotation removes it.
	if stored, err := store.Get("rotsess__cc_1"); err != nil || stored == nil {
		t.Fatalf("stored pending = %v, %v; want enqueued entry", stored, err)
	}
}

// TestRotationChecker_ExistingPendingNotRepublished verifies a pending
// rotation is not re-enqueued or re-published every tick.
func TestRotationChecker_ExistingPendingNotRepublished(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/proj"
	transcript := seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528))

	pane := ccPane("%7", "rotsess__cc_1")
	pane.PID = 101
	env := newRotationTestEnv(t, 80, false,
		[]tmux.Pane{pane},
		map[string]string{"%7": cwd},
		map[string]string{"%7": idleCapture},
		nil,
	)
	env.bindTranscript(pane.PID, transcript)

	first := env.rc.runOnce(t.Context())
	if len(first) != 1 || first[0].Action != "enqueued" {
		t.Fatalf("first pass = %+v, want one enqueued", first)
	}
	second := env.rc.runOnce(t.Context())
	if len(second) != 0 {
		t.Fatalf("second pass = %+v, want none while pending exists", second)
	}
	if len(env.published) != 1 {
		t.Fatalf("published %d records, want 1", len(env.published))
	}
}

// TestRotationChecker_StorePendingFromAnotherProcess verifies the checker
// respects pending rotations another process wrote to the shared store.
func TestRotationChecker_StorePendingFromAnotherProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	redirectPendingStore(t)
	cwd := "/Users/x/proj"
	transcript := seedClaudeTranscript(t, home, cwd,
		claudeUsageLine("claude-opus-4-6", 1, 1312, 170000, 1528))

	if err := ntmctx.AddPendingRotation(&ntmctx.PendingRotation{
		AgentID:     "rotsess__cc_1",
		SessionName: "rotsess",
		PaneID:      "%7",
		CreatedAt:   time.Now(),
		TimeoutAt:   time.Now().Add(5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	pane := ccPane("%7", "rotsess__cc_1")
	pane.PID = 101
	env := newRotationTestEnv(t, 80, false,
		[]tmux.Pane{pane},
		map[string]string{"%7": cwd},
		map[string]string{"%7": idleCapture},
		nil,
	)
	env.bindTranscript(pane.PID, transcript)

	decisions := env.rc.runOnce(t.Context())
	if len(decisions) != 0 {
		t.Fatalf("decisions = %+v, want none when store already holds a pending rotation", decisions)
	}
}

// TestRunCycle_RotationTriggerGating is the integration-shaped tick test: the
// coordinator cycle invokes the rotation checker exactly when the threshold is
// configured, and never touches it otherwise (default-off guarantee).
func TestRunCycle_RotationTriggerGating(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "rot-tick")
	c := New(session, t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c,
		func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{
				{
					Pane: tmux.Pane{
						ID:    "%0",
						Index: 0,
						Title: session + "__cc_1",
						Type:  tmux.AgentClaude,
					},
					LastActivity: time.Now().UTC(),
				},
			}, nil
		},
		func(_ context.Context, paneID string) (string, error) {
			return idleCapture, nil
		},
	)

	calls := 0
	c.rotation = &rotationChecker{
		session:   session,
		threshold: 90,
		getPanes: func(context.Context, string) ([]tmux.Pane, error) {
			calls++
			return nil, nil
		},
	}

	// Threshold 0 (default): the checker must never run.
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 0 {
		t.Fatalf("rotation checker ran %d times with threshold 0, want 0", calls)
	}

	// Threshold configured: the tick runs the checker once per cycle.
	c.config.RotationUsageThreshold = 90
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 1 {
		t.Fatalf("rotation checker ran %d times, want 1", calls)
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 2 {
		t.Fatalf("rotation checker ran %d times after two cycles, want 2", calls)
	}
}

// TestMaybeCheckContextRotation_DefaultOffBuildsNothing pins the default-off
// guarantee at the construction level: no checker object is ever created when
// the threshold is unset.
func TestMaybeCheckContextRotation_DefaultOffBuildsNothing(t *testing.T) {
	t.Parallel()
	c := New("rot-off", t.TempDir(), nil, "Coordinator")
	c.maybeCheckContextRotation(t.Context())
	if c.rotation != nil {
		t.Fatal("rotation checker constructed despite threshold 0")
	}

	// Even with config.Default() attached (which ships non-zero
	// RestartIfTokensAbove=100000 and RestartIfSessionHours=8 with Enabled=false),
	// rotation must remain strictly off.
	cDefault := New("rot-default-off", t.TempDir(), nil, "Coordinator")
	cDefault.WithNTMConfig(config.Default())
	cDefault.maybeCheckContextRotation(t.Context())
	if cDefault.rotation != nil {
		t.Fatal("rotation checker constructed for config.Default() with Rotation.Enabled=false")
	}

	// Explicitly enabling [rotation] with threshold-only triggers (UsagePercentThreshold=0)
	// must construct the checker and render accurate trigger summaries.
	enabledCfg := config.Default()
	enabledCfg.Rotation.Enabled = true
	cEnabled := New("rot-enabled-thresholds", t.TempDir(), nil, "Coordinator")
	cEnabled.WithNTMConfig(enabledCfg)
	checker := newRotationChecker(cEnabled.session, cEnabled.projectKey, cEnabled.config, cEnabled.ntmConfig)
	if checker == nil {
		t.Fatal("expected rotation checker when Rotation.Enabled=true with threshold triggers")
	}
	tokensHit := ntmctx.RotationTriggerHit{Trigger: ntmctx.RotationTriggerTokensAbove, Threshold: checker.restartTokensAbove}
	ageHit := ntmctx.RotationTriggerHit{Trigger: ntmctx.RotationTriggerSessionAge, Threshold: checker.restartSessionAge.Hours()}
	if got := checker.triggerSummary(rotationDecision{TriggerReason: "tokens_above", Triggers: []ntmctx.RotationTriggerHit{tokensHit}, Tokens: 120000}); !strings.Contains(got, "120000") || strings.Contains(got, "0.0%") {
		t.Fatalf("unexpected tokens_above summary: %q", got)
	}
	if got := checker.triggerSummary(rotationDecision{TriggerReason: "session_age", Triggers: []ntmctx.RotationTriggerHit{ageHit}}); !strings.Contains(got, "session age") || strings.Contains(got, "0.0%") {
		t.Fatalf("unexpected session_age summary: %q", got)
	}
	// bd-1j9to: every trigger that fired is described.
	if got := checker.triggerSummary(rotationDecision{TriggerReason: "tokens_above", Triggers: []ntmctx.RotationTriggerHit{tokensHit, ageHit}, Tokens: 120000}); !strings.Contains(got, "transcript tokens 120000 > threshold 100000") || !strings.Contains(got, "session age > threshold 8h0m0s") {
		t.Fatalf("summary of two triggers = %q, want both described", got)
	}
}

func TestRotationCheckerProductionCapacityEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, model, kind string
		tokens, window    int
		age               time.Duration
		wantLimit         int
	}{
		{name: "unknown model never uses display fallback", model: "private-provider/new-model", tokens: 190000},
		{name: "missing model has unknown capacity", tokens: 190000},
		{name: "known model resolves registry", model: "claude-opus-4", tokens: 190000, wantLimit: 200000},
		{name: "qualified known model resolves registry", model: "anthropic/claude-opus-4-6", tokens: 950000, wantLimit: 1000000},
		{name: "unknown model with reported window", model: "private-provider/new-model", kind: "codex", tokens: 190000, window: 200000, wantLimit: 200000},
		{name: "reported window without model", kind: "codex", tokens: 190000, window: 200000, wantLimit: 200000},
		{name: "idle process bound occupancy remains usable", model: "claude-opus-4", tokens: 190000, age: ntmctx.TranscriptFreshness + time.Minute, wantLimit: 200000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := redirectPendingStore(t)
			now := time.Now().UTC().Add(-time.Second)
			stamp := now.Add(-tc.age).Format(time.RFC3339Nano)
			path := filepath.Join(t.TempDir(), "native.jsonl")
			pane := ccPane("%7", "rotsess__cc_1")
			pane.PID = 101
			data := fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":%q,\"message\":{\"role\":\"assistant\",\"model\":%q,\"usage\":{\"input_tokens\":%d}}}\n",
				stamp, tc.model, tc.tokens)
			if tc.kind == "codex" {
				pane = codPane("%7", "rotsess__cod_1")
				pane.PID = 101
				data = fmt.Sprintf("{\"type\":\"turn_context\",\"payload\":{\"model\":%q}}\n{\"type\":\"event_msg\",\"timestamp\":%q,\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":%d,\"total_tokens\":%d},\"model_context_window\":%d}}}\n",
					tc.model, stamp, tc.tokens, tc.tokens, tc.window)
			}
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane},
				map[string]string{"%7": "/work"}, map[string]string{"%7": idleCapture}, nil)
			// Exercise the real configured resolver, native parser, tick,
			// pending store, and auto-confirm boundary. Only process binding
			// and terminal actuation are injected.
			production := newRotationChecker("rotsess", "/work", CoordinatorConfig{
				RotationUsageThreshold: 80, RotationAutoConfirm: true,
			}, nil)
			env.rc.contextLimit = production.contextLimit
			env.rc.now = func() time.Time { return now }
			reads := 0
			env.rc.processUsage = func(_ string, pid int) (*ntmctx.TranscriptUsage, bool) {
				if pid != pane.PID {
					t.Fatalf("read accounting for wrong process: %d", pid)
				}
				reads++
				usage, err := ntmctx.ReadLatestTranscriptUsage(path)
				if err != nil || usage == nil || usage.Model != tc.model || usage.Tokens != tc.tokens {
					t.Fatalf("native accounting fixture = %+v, %v", usage, err)
				}
				return usage, true
			}

			decisions := env.rc.runOnce(t.Context())
			wantReads := 1
			if tc.wantLimit > 0 && tc.kind != "codex" {
				wantReads = 2 // Claude is rebound after the fresh composer capture.
			}
			if reads != wantReads {
				t.Fatalf("native process accounting reads = %d, want %d", reads, wantReads)
			}
			pending, err := store.Get(pane.Title)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLimit == 0 {
				if len(decisions) != 0 || len(env.confirmed) != 0 || pending != nil || len(env.published) != 0 {
					t.Fatalf("unknown capacity authorized rotation: decisions=%+v confirmed=%v pending=%+v", decisions, env.confirmed, pending)
				}
				return
			}
			if len(decisions) != 1 || decisions[0].Action != "auto_confirmed" ||
				decisions[0].Limit != tc.wantLimit || len(env.confirmed) != 1 || pending == nil {
				t.Fatalf("verified capacity did not rotate: decisions=%+v confirmed=%v pending=%+v", decisions, env.confirmed, pending)
			}
			if tc.age > ntmctx.TranscriptFreshness && decisions[0].Confidence != "medium" {
				t.Fatalf("idle accounting freshness was misreported: %+v", decisions[0])
			}
		})
	}
}

func TestRotationCheckerInvalidAccountingCannotUseOtherTriggers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tokens, limit int
		known         bool
	}{
		{name: "negative occupancy", tokens: -1, known: true},
		{name: "negative reported window", tokens: 190000, limit: -1, known: true},
		{name: "fallback without recognition", tokens: 190000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := redirectPendingStore(t)
			pane := ccPane("%7", "rotsess__cc_1")
			pane.PID = 101
			env := newRotationTestEnv(t, 80, true, []tmux.Pane{pane},
				map[string]string{"%7": "/work"}, map[string]string{"%7": idleCapture}, nil)
			env.rc.processUsage = func(string, int) (*ntmctx.TranscriptUsage, bool) {
				return &ntmctx.TranscriptUsage{
					Path: "/native/session.jsonl", Model: "claude-opus-4",
					Tokens: tc.tokens, ContextWindow: tc.limit, UpdatedAt: time.Now(),
				}, true
			}
			env.rc.contextLimit = func(string) (int, bool) { return 200000, tc.known }
			env.rc.restartTokensAbove = 1
			env.rc.restartSessionAge = time.Hour
			env.rc.sessionCreated = func(context.Context, string) (time.Time, bool) { return time.Now().Add(-2 * time.Hour), true }
			if decisions := env.rc.runOnce(t.Context()); len(decisions) != 0 || len(env.confirmed) != 0 {
				t.Fatalf("invalid accounting authorized another trigger: %+v, confirmed=%v", decisions, env.confirmed)
			}
			if pending, err := store.Get(pane.Title); err != nil || pending != nil {
				t.Fatalf("invalid accounting persisted rotation: %+v, %v", pending, err)
			}
		})
	}
}

func TestRotationTranscriptObservationsHonorCancellation(t *testing.T) {
	originalClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = originalClient })
	tmux.DefaultClient = tmux.NewClient("")
	for _, stage := range []string{"cwd", "fleet"} {
		t.Run(stage, func(t *testing.T) {
			cwd := t.TempDir()
			entered := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pane := codPane("%5", "cancel-observation__cod_1")
			pane.PID = 101
			rc := &rotationChecker{
				lifecycle: rotation.NewLifecycleCoordinator(),
				session:   "cancel-observation", threshold: 90,
				getPanes: func(context.Context, string) ([]tmux.Pane, error) {
					return []tmux.Pane{pane}, nil
				},
				paneCwd: func(string) (string, bool) {
					t.Error("rotation used the non-context cwd reader")
					return cwd, true
				},
				paneCwdContext: func(probeCtx context.Context, _ string) (string, bool) {
					if stage == "cwd" {
						close(entered)
						<-probeCtx.Done()
						return "", false
					}
					return cwd, true
				},
				processUsageContext: func(context.Context, string, int) (*ntmctx.TranscriptUsage, bool) {
					return nil, false
				},
				allPanes: func(probeCtx context.Context) (map[string][]tmux.Pane, error) {
					if stage == "fleet" {
						close(entered)
						<-probeCtx.Done()
					}
					return nil, probeCtx.Err()
				},
				now: time.Now,
			}
			done := make(chan []rotationDecision, 1)
			go func() { done <- rc.runOnce(ctx) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("rotation did not reach the expected observation")
			}
			cancel()
			select {
			case decisions := <-done:
				if len(decisions) != 0 {
					t.Fatalf("canceled observation produced decisions: %+v", decisions)
				}
			case <-time.After(time.Second):
				t.Fatal("rotation observation detached from caller cancellation")
			}
		})
	}
}

// bd-e6a3z: a request records the check that raised it and that check's
// threshold, so the rotator judges compaction against what raised it instead
// of context_rotation.rotate_threshold. Exercises the production enqueue path
// (newRotationChecker's rotator and the persistent pending store).
func TestRotationCheckerRecordsTriggerAndThreshold(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name          string
		tokens        int           // of a 200k window
		age           time.Duration // since the tmux session was created
		wantThreshold string
	}{
		{"usage_percent", 170000, time.Hour, `"trigger":"usage_percent","trigger_threshold":80`},
		{"tokens_above", 150000, time.Hour, `"trigger":"tokens_above","trigger_threshold":120000`},
		{"session_age", 50000, 10 * time.Hour, `"trigger":"session_age","trigger_threshold":8`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pending.jsonl")
			original := ntmctx.DefaultPendingRotationStore
			ntmctx.DefaultPendingRotationStore = ntmctx.NewPendingRotationStoreWithPath(path)
			t.Cleanup(func() { ntmctx.DefaultPendingRotationStore = original })

			cfg := config.Default()
			cfg.Rotation.Enabled = true
			cfg.Rotation.Thresholds.RestartIfTokensAbove = 120000
			cfg.Rotation.Thresholds.RestartIfSessionHours = 8
			session := testSessionName(t, "trigger")
			rc := newRotationChecker(session, t.TempDir(), CoordinatorConfig{RotationUsageThreshold: 80}, cfg)
			if rc == nil {
				t.Fatal("rotation checker not built")
			}
			pane := ccPane(testPaneID(t), session+"__cc_1")
			pane.PID = 101
			cwd := t.TempDir()
			rc.lifecycle = rotation.NewLifecycleCoordinator()
			rc.getPanes = func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil }
			rc.paneCwdContext = func(context.Context, string) (string, bool) { return cwd, true }
			rc.processUsageContext = func(context.Context, string, int) (*ntmctx.TranscriptUsage, bool) {
				return &ntmctx.TranscriptUsage{Path: "/native/worker.jsonl", Tokens: tc.tokens, ContextWindow: 200000, UpdatedAt: now}, true
			}
			rc.capturePane = func(context.Context, string, int) (string, error) { return idleCapture, nil }
			rc.sessionCreated = func(context.Context, string) (time.Time, bool) { return now.Add(-tc.age), true }
			rc.lastPaneRotatedAt = func(string, string, string) (time.Time, bool) { return time.Time{}, false }
			rc.publish, rc.publishForecast = nil, nil

			decisions := rc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "enqueued" || decisions[0].TriggerReason != tc.name {
				t.Fatalf("decisions = %+v, want one %s request", decisions, tc.name)
			}
			stored, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(stored), tc.wantThreshold) {
				t.Fatalf("stored request does not record %s:\n%s", tc.wantThreshold, stored)
			}
		})
	}
}

// bd-b1b6m: the attribution budget is NTM's own. When it ended with a cwd
// probe, capture or fleet listing in flight, tmux saw an expired deadline,
// which its circuit breaker counts as a wedged server: five such ticks
// refused every tmux command in the process. The production probes must hand
// tmux the budget's end as a cancellation. A call's own timeout must still
// count. tmux here answers its version and hangs on everything else.
func TestRotationTmuxProbesDoNotTripTheBreakerWhenTheBudgetEnds(t *testing.T) {
	stub := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ncase \"$1\" in\n  -V) echo 'tmux 3.4' ;;\n  *) exec sleep 30 ;;\nesac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	originalClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = originalClient })
	rc := newRotationChecker("budget-probe", t.TempDir(), CoordinatorConfig{RotationUsageThreshold: 80}, nil)
	if rc == nil {
		t.Fatal("rotation checker not built")
	}
	for _, probe := range []struct {
		name string
		run  func(context.Context)
	}{
		{"cwd", func(ctx context.Context) { rc.paneCwdContext(ctx, "%1") }},
		{"capture", func(ctx context.Context) { _, _ = rc.capturePane(ctx, "%1", rotationCaptureLines) }},
		{"fleet", func(ctx context.Context) {
			// The production fleet listing, reached through a provider that
			// permits server-scoped workspace attribution.
			targets := []ntmctx.PaneTranscriptRef{{PaneID: "%1", AgentType: "codex", PID: 101, Cwd: t.TempDir()}}
			rc.resolveServerScopedTranscripts(ctx, targets, map[string]*ntmctx.TranscriptUsage{})
		}},
	} {
		t.Run(probe.name, func(t *testing.T) {
			client := tmux.NewClient("")
			client.Binary = stub
			tmux.DefaultClient = client
			// More budgets end mid-probe than the breaker's failure threshold.
			for range 6 {
				budget, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				probe.run(budget)
				cancel()
			}
			if _, err := client.RunContext(t.Context(), "-V"); err != nil {
				t.Fatalf("after attribution budgets ended mid-probe, tmux was refused: %v", err)
			}
			// A call's own timeout is still evidence of a wedged server.
			for range 6 {
				call, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				_, err := client.RunContext(call, "list-panes")
				cancel()
				if errors.Is(err, tmux.ErrCircuitOpen) {
					break
				}
			}
			if _, err := client.RunContext(t.Context(), "-V"); !errors.Is(err, tmux.ErrCircuitOpen) {
				t.Fatalf("timed-out calls left the breaker closed: %v", err)
			}
		})
	}
}

func TestRotationChecker_UsageThresholdDoesNotLeakDisabledThresholdsAndSessionAgeResetsAfterRotation(t *testing.T) {
	t.Parallel()
	// 1. Setting UsagePercentThreshold alone with Rotation.Enabled=false must NOT
	// activate DefaultRotationConfig's 100k-token or 8h session-age defaults.
	cfg := config.Default()
	cfg.Rotation.Enabled = false
	coordCfg := CoordinatorConfig{RotationUsageThreshold: 85}
	checker := newRotationChecker("sess", t.TempDir(), coordCfg, cfg)
	if checker == nil {
		t.Fatal("expected rotation checker when RotationUsageThreshold > 0")
	}
	if checker.restartTokensAbove != 0 || checker.restartSessionAge != 0 {
		t.Fatalf("disabled Rotation.Thresholds leaked into usage-threshold checker: tokens=%v age=%v",
			checker.restartTokensAbove, checker.restartSessionAge)
	}

	// 2. Rotating a pane on session_age must reset that pane's age baseline so
	// subsequent cycles do not enter an infinite rotation thrash loop.
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	sessionCreated := now.Add(-10 * time.Hour)
	confirmCalls := 0
	session := testSessionName(t, "sess-age")
	pane := ccPane(testPaneID(t), session+"__cc_1")
	pane.PID = 101
	rc := &rotationChecker{
		lifecycle:         rotation.NewLifecycleCoordinator(),
		session:           session,
		restartSessionAge: 8 * time.Hour,
		autoConfirm:       true,
		getPanes:          func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
		paneCwd:           func(string) (string, bool) { return "/tmp/proj", true },
		sessionCreated:    func(context.Context, string) (time.Time, bool) { return sessionCreated, true },
		processUsage: func(string, int) (*ntmctx.TranscriptUsage, bool) {
			return &ntmctx.TranscriptUsage{Path: "/native/worker.jsonl", Tokens: 1000, ContextWindow: 200000, UpdatedAt: now}, true
		},
		capturePane:   func(context.Context, string, int) (string, error) { return "claude> ", nil },
		storedPending: func(string) (*ntmctx.PendingRotation, error) { return nil, nil },
		enqueue: func(agentID, paneID string, usagePct float64, triggers []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation {
			return &ntmctx.PendingRotation{AgentID: agentID, PaneID: paneID, ContextPercent: usagePct, Triggers: triggers}
		},
		confirm: func(context.Context, string) ntmctx.RotationResult {
			confirmCalls++
			return ntmctx.RotationResult{Success: true, NewAgentID: pane.Title, NewPaneID: pane.ID}
		},
		now: func() time.Time { return now },
	}

	// Cycle 1: pane is >8h old -> rotates once.
	first := rc.runOnce(context.Background())
	if len(first) != 1 || first[0].Action != "auto_confirmed" || first[0].TriggerReason != "session_age" {
		t.Fatalf("cycle 1 decisions = %+v, want 1 auto_confirmed session_age", first)
	}
	// Cycle 2 (5 minutes later): session_created is still >8h old, but pane just rotated -> MUST NOT re-rotate.
	now = now.Add(5 * time.Minute)
	second := rc.runOnce(context.Background())
	if len(second) != 0 || confirmCalls != 1 {
		t.Fatalf("cycle 2 re-triggered session_age loop: decisions=%+v confirmCalls=%d", second, confirmCalls)
	}
}

// S3-F1: an auto-confirmed request that compaction resolved (the rotator's
// compaction-first path: aborted, no replacement pane) kept the same
// conversation and process, but the checker recorded it as a pane rotation.
// That restarted the pane's session-age clock, so a pane that reached
// restart_if_session_hours an hour later went another full period without
// its session_age trigger.
func TestRotationCheckerCompactionResolvedAutoConfirmKeepsTheSessionAgeClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	// 7.5h old: under the 8h restart_if_session_hours on the first cycle.
	sessionCreated := now.Add(-7*time.Hour - 30*time.Minute)
	tokens := 170000 // 85% of 200k: over the 80% usage threshold
	session := testSessionName(t, "s3-age")
	pane := ccPane(testPaneID(t), session+"__cc_1")
	pane.PID = 101
	var enqueued [][]ntmctx.RotationTriggerHit
	confirmCalls := 0
	rc := &rotationChecker{
		lifecycle:         rotation.NewLifecycleCoordinator(),
		session:           session,
		threshold:         80,
		restartSessionAge: 8 * time.Hour,
		autoConfirm:       true,
		getPanes:          func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
		paneCwd:           func(string) (string, bool) { return "/tmp/proj", true },
		sessionCreated:    func(context.Context, string) (time.Time, bool) { return sessionCreated, true },
		processUsage: func(string, int) (*ntmctx.TranscriptUsage, bool) {
			return &ntmctx.TranscriptUsage{Path: "/native/worker.jsonl", Tokens: tokens, ContextWindow: 200000, UpdatedAt: now}, true
		},
		capturePane:   func(context.Context, string, int) (string, error) { return idleCapture, nil },
		storedPending: func(string) (*ntmctx.PendingRotation, error) { return nil, nil },
		enqueue: func(agentID, paneID string, usagePct float64, triggers []ntmctx.RotationTriggerHit) *ntmctx.PendingRotation {
			enqueued = append(enqueued, triggers)
			return &ntmctx.PendingRotation{AgentID: agentID, PaneID: paneID, ContextPercent: usagePct, Triggers: triggers}
		},
		confirm: func(context.Context, string) ntmctx.RotationResult {
			confirmCalls++
			if confirmCalls == 1 {
				// rotateAgentContext's result when compaction-first resolved
				// the request: no replacement.
				tokens = 100000
				return ntmctx.RotationResult{Success: true, State: ntmctx.RotationStateAborted, Error: "compaction succeeded, rotation not needed"}
			}
			return ntmctx.RotationResult{Success: true, State: ntmctx.RotationStateCompleted, NewAgentID: pane.Title, NewPaneID: pane.ID}
		},
		now: func() time.Time { return now },
	}

	first := rc.runOnce(context.Background())
	if len(first) != 1 || first[0].TriggerReason != "usage_percent" || first[0].Action != "auto_confirmed" {
		t.Fatalf("cycle 1 = %+v, want one auto-confirmed usage_percent request", first)
	}
	// An hour later the session is 8.5h old and compaction kept it.
	now = now.Add(time.Hour)
	second := rc.runOnce(context.Background())
	if len(second) != 1 || second[0].TriggerReason != "session_age" || second[0].Action != "auto_confirmed" {
		t.Fatalf("cycle 2 = %+v (pane rotated at %v), want session_age: compaction kept the 8.5h-old conversation",
			second, rc.effectivePaneRotatedAt(pane.ID, pane.Title))
	}
	// A real replacement does restart the clock.
	now = now.Add(5 * time.Minute)
	if third := rc.runOnce(context.Background()); len(third) != 0 || confirmCalls != 2 {
		t.Fatalf("cycle 3 = %+v (confirm calls %d), want nothing right after a replacement", third, confirmCalls)
	}
	want := [][]ntmctx.RotationTriggerHit{
		{{Trigger: ntmctx.RotationTriggerUsagePercent, Threshold: 80}},
		{{Trigger: ntmctx.RotationTriggerSessionAge, Threshold: 8}},
	}
	if fmt.Sprint(enqueued) != fmt.Sprint(want) {
		t.Fatalf("requests raised by %v, want %v", enqueued, want)
	}
}

// bd-1j9to: the checker evaluated usage, then tokens, then session age, and
// recorded only the first that fired, so a request raised by usage and by
// session age was judged as a usage request and compacted. It now records
// every trigger that fired, with its threshold, through the production
// enqueue path; the first remains the decision's reason and is repeated as
// the stored single trigger for builds that read only that.
func TestRotationCheckerRecordsEveryTriggerThatFired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.jsonl")
	original := ntmctx.DefaultPendingRotationStore
	ntmctx.DefaultPendingRotationStore = ntmctx.NewPendingRotationStoreWithPath(path)
	t.Cleanup(func() { ntmctx.DefaultPendingRotationStore = original })

	now := time.Now()
	cfg := config.Default()
	cfg.Rotation.Enabled = true
	cfg.Rotation.Thresholds.RestartIfTokensAbove = 120000
	cfg.Rotation.Thresholds.RestartIfSessionHours = 8
	session := testSessionName(t, "every-trigger")
	rc := newRotationChecker(session, t.TempDir(), CoordinatorConfig{RotationUsageThreshold: 80}, cfg)
	if rc == nil {
		t.Fatal("rotation checker not built")
	}
	pane := ccPane(testPaneID(t), session+"__cc_1")
	pane.PID = 101
	cwd := t.TempDir()
	rc.lifecycle = rotation.NewLifecycleCoordinator()
	rc.getPanes = func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil }
	rc.paneCwdContext = func(context.Context, string) (string, bool) { return cwd, true }
	// 170k of 200k: 85% (over 80%) and over 120k tokens, in a 10h-old session.
	rc.processUsageContext = func(context.Context, string, int) (*ntmctx.TranscriptUsage, bool) {
		return &ntmctx.TranscriptUsage{Path: "/native/worker.jsonl", Tokens: 170000, ContextWindow: 200000, UpdatedAt: now}, true
	}
	rc.capturePane = func(context.Context, string, int) (string, error) { return idleCapture, nil }
	rc.sessionCreated = func(context.Context, string) (time.Time, bool) { return now.Add(-10 * time.Hour), true }
	rc.lastPaneRotatedAt = func(string, string, string) (time.Time, bool) { return time.Time{}, false }
	var published []robot.ActuationRecord
	rc.publish = func(record robot.ActuationRecord) { published = append(published, record) }
	rc.publishForecast = nil

	decisions := rc.runOnce(t.Context())
	if len(decisions) != 1 || decisions[0].Action != "enqueued" || decisions[0].TriggerReason != "usage_percent" {
		t.Fatalf("decisions = %+v, want one request led by usage_percent", decisions)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Triggers []struct {
			Trigger   string  `json:"trigger"`
			Threshold float64 `json:"threshold"`
		} `json:"triggers"`
		Trigger          string  `json:"trigger"`
		TriggerThreshold float64 `json:"trigger_threshold"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(stored))), &request); err != nil {
		t.Fatalf("stored request %q: %v", stored, err)
	}
	got := make([]string, len(request.Triggers))
	for i, hit := range request.Triggers {
		got[i] = fmt.Sprintf("%s@%g", hit.Trigger, hit.Threshold)
	}
	if want := "usage_percent@80 tokens_above@120000 session_age@8"; strings.Join(got, " ") != want ||
		request.Trigger != "usage_percent" || request.TriggerThreshold != 80 {
		t.Fatalf("stored triggers = %v (single %s@%g), want %s with usage_percent@80 as the single trigger:\n%s",
			got, request.Trigger, request.TriggerThreshold, want, stored)
	}
	if len(published) == 0 || !strings.Contains(published[0].Summary, "transcript usage 85.0% > threshold 80.0%") ||
		!strings.Contains(published[0].Summary, "transcript tokens 170000 > threshold 120000") ||
		!strings.Contains(published[0].Summary, "session age > threshold 8h0m0s") {
		t.Fatalf("published request = %+v, want every trigger in its summary", published)
	}
}
