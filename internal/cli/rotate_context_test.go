package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/config"
	ctxmon "github.com/Dicklesworthstone/ntm/internal/context"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type fakeContextPaneSpawner struct {
	panes       []tmux.Pane
	spawnedID   string
	spawnCalls  int
	killedPanes []string
	sentKeys    []string
	sentBuffers []string
}

func (f *fakeContextPaneSpawner) SpawnAgent(session, agentType string, index int, variant string, workDir string) (string, error) {
	f.spawnCalls++
	if f.spawnedID == "" {
		f.spawnedID = "%2"
	}
	return f.spawnedID, nil
}

func (f *fakeContextPaneSpawner) KillPane(paneID string) error {
	f.killedPanes = append(f.killedPanes, paneID)
	return nil
}

func (f *fakeContextPaneSpawner) SendKeys(paneID, text string, enter bool) error {
	f.sentKeys = append(f.sentKeys, paneID+":"+text)
	return nil
}

func (f *fakeContextPaneSpawner) SendBuffer(paneID, text string, enter bool) error {
	f.sentBuffers = append(f.sentBuffers, paneID+":"+text)
	return nil
}

func (f *fakeContextPaneSpawner) GetPanes(session string) ([]tmux.Pane, error) {
	out := make([]tmux.Pane, len(f.panes))
	copy(out, f.panes)
	return out, nil
}

func isolateContextRotationStores(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("NTM_DIR", filepath.Join(root, ".ntm"))

	oldPending := ctxmon.DefaultPendingRotationStore
	oldHistory := ctxmon.DefaultRotationHistoryStore
	oldJSON := jsonOutput
	oldCfg := cfg

	pendingPath := filepath.Join(root, "pending.jsonl")
	ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(pendingPath)
	ctxmon.DefaultRotationHistoryStore = ctxmon.NewRotationHistoryStore()
	jsonOutput = false
	cfg = nil

	t.Cleanup(func() {
		ctxmon.DefaultPendingRotationStore = oldPending
		ctxmon.DefaultRotationHistoryStore = oldHistory
		jsonOutput = oldJSON
		cfg = oldCfg
	})

	return pendingPath
}

func TestRotateContextRecoverLegacyFailedRecord(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	pendingPath := isolateContextRotationStores(t)
	root := filepath.Dir(pendingPath)
	jsonOutput = true
	const agentID, executionID, reason = "demo__cod_1", "legacy-execution-1", "inspected original worker and historical replacement; keep current ownership"
	// These records intentionally omit continuation and continuation_manifest,
	// as the pre-upgrade journal in #439 did. The old replacement ID may now
	// identify an unrelated process; it is not a usable ownership receipt.
	const legacyJournal = `{"agent_id":"demo__cod_1","session_name":"demo","pane_id":"%1","pane_pid":123,"pane_type":"codex","context_percent":71.11,"created_at":"2026-12-02T20:59:40Z","timeout_at":"2026-12-02T21:00:40Z","selected_action":"rotate","execution_state":"failed","execution_id":"legacy-execution-1","result":{"success":false,"old_agent_id":"demo__cod_1","old_pane_id":"%1","new_pane_id":"%99","method":"threshold_exceeded","state":"failed","duration":1000000000,"error":"replacement launch failed: new pane was no longer an idle shell","timestamp":"2026-12-02T20:59:41Z"}}
{"agent_id":"demo__cod_2","session_name":"demo","pane_id":"%2","context_percent":70.11,"created_at":"2026-12-02T20:59:40Z","timeout_at":"2026-12-02T21:00:40Z","selected_action":"rotate","execution_state":"failed","execution_id":"legacy-execution-2","result":{"success":false,"old_agent_id":"demo__cod_2","old_pane_id":"%2","new_pane_id":"%100","method":"threshold_exceeded","state":"failed","duration":1000000000,"error":"assignment ownership could not be verified","timestamp":"2026-12-02T20:59:41Z"}}
{"agent_id":"other__cc_1","session_name":"other","pane_id":"%3","context_percent":90,"created_at":"2026-12-02T20:59:40Z","timeout_at":"2026-12-02T21:00:40Z","selected_action":"rotate","execution_state":"failed","execution_id":"legacy-execution-3","result":{"success":false,"old_agent_id":"other__cc_1","old_pane_id":"%3","new_pane_id":"%101","method":"threshold_exceeded","state":"failed","duration":1000000000,"error":"replacement failed","timestamp":"2026-12-02T20:59:41Z"}}
`
	if err := os.WriteFile(pendingPath, []byte(legacyJournal), 0600); err != nil {
		t.Fatal(err)
	}
	readJournal := func() map[string]ctxmon.StoredPendingRotation {
		t.Helper()
		data, err := os.ReadFile(pendingPath)
		if err != nil {
			t.Fatal(err)
		}
		entries := make(map[string]ctxmon.StoredPendingRotation)
		for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			var entry ctxmon.StoredPendingRotation
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatal(err)
			}
			entries[entry.AgentID] = entry
		}
		return entries
	}
	originalEntries := readJournal()
	stub := filepath.Join(root, "tmux")
	if err := os.WriteFile(stub, []byte(contextConfirmTmuxFixture), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_CONFIRM_ROOT", root)
	t.Setenv("NTM_CONFIRM_REPLACEMENT_PID", "987")
	oldClient := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	tmux.DefaultClient.Binary = stub
	t.Cleanup(func() { tmux.DefaultClient = oldClient })
	assignmentStore := assignment.NewStore("demo")
	assignmentStore.Assignments["bd-current"] = &assignment.Assignment{
		BeadID: "bd-current", AgentName: "BlueLake", AgentType: "codex", Pane: 1,
		Status: assignment.StatusWorking, AssignedAt: time.Now().UTC(), IdempotencyKey: "original-assignment",
		ClaimState: assignment.ClaimClaimed, ClaimActor: "BlueLake/ntm-original", OccupancyKey: "%1",
		DispatchTarget: "%1", DispatchState: assignment.DispatchSent, DispatchReceiptID: "original-delivery",
		ReservationRequired: true, ReservationCompleted: true, ReservationState: assignment.ReservationReserved,
		ReservationIDs: []int{71}, ReservedPaths: []string{"internal/auth/**"},
	}
	if err := assignmentStore.Save(); err != nil {
		t.Fatal(err)
	}
	assignmentPath := filepath.Join(assignment.StorageDir(), "demo", "assignments.json")
	claimPath := filepath.Join(root, "project", ".beads", "issues.jsonl")
	if err := os.MkdirAll(filepath.Dir(claimPath), 0700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		claimPath:                       "{\"id\":\"bd-current\",\"status\":\"in_progress\",\"assignee\":\"BlueLake/ntm-original\"}\n",
		filepath.Join(root, "token.1"):  "current-original-worker",
		filepath.Join(root, "token.99"): "unrelated-live-worker",
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preserved := make(map[string][]byte)
	for _, path := range []string{assignmentPath, claimPath, filepath.Join(root, "token.1"), filepath.Join(root, "token.99")} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		preserved[path] = data
	}
	for _, args := range [][]string{{"cancel", agentID}, {"clear", "--pending", "--force"}} {
		command := newRotateContextCmd()
		command.SetOut(new(bytes.Buffer))
		command.SetErr(new(bytes.Buffer))
		command.SetArgs(args)
		if err := command.ExecuteContext(t.Context()); err == nil {
			t.Fatalf("ordinary command bypassed unresolved execution: %v", args)
		}
	}
	pendingOutput, err := captureStdout(t, func() error {
		command := newRotateContextCmd()
		command.SetArgs([]string{"pending"})
		return command.ExecuteContext(t.Context())
	})
	var visible PendingRotationsResult
	if err != nil || json.Unmarshal([]byte(pendingOutput), &visible) != nil || visible.Count != 3 {
		t.Fatalf("pending command did not expose legacy failures: %v, %s", err, pendingOutput)
	}
	for _, entry := range visible.Pending {
		if !entry.RecoveryRecordOnly || !reflect.DeepEqual(entry.RecoveryActions, []ctxmon.RotationResolutionAction{ctxmon.RotationResolutionAbort}) ||
			entry.RetryAllowed || entry.ContinuationPhase != "" || entry.ReplacementPaneID != "" {
			t.Fatalf("pending output invented a verified continuation: %+v", entry)
		}
	}
	var pendingText bytes.Buffer
	if err := visible.Text(&pendingText); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Legacy failed execution: abort retires this record only; no pane or claim is verified or changed.",
		"Recorded replacement ID: %99 (unverified; may have been reused).",
		"recover " + agentID + " --execution-id=" + executionID + " --action=abort --reason=<operator-note>",
	} {
		if !strings.Contains(pendingText.String(), want) {
			t.Fatalf("pending text lacks %q:\n%s", want, pendingText.String())
		}
	}
	run := func(token, action, explanation string) (RecoverRotationResult, error) {
		t.Helper()
		command := newRotateContextCmd()
		command.SilenceUsage, command.SilenceErrors = true, true
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs([]string{"recover", agentID, "--execution-id=" + token, "--action=" + action, "--reason=" + explanation})
		err := command.ExecuteContext(t.Context())
		var result RecoverRotationResult
		if decodeErr := json.Unmarshal(out.Bytes(), &result); decodeErr != nil {
			t.Fatalf("recover did not emit one structured result: %v, command=%v, output=%s", decodeErr, err, out.String())
		}
		return result, err
	}
	for _, request := range []struct {
		token, action, reason string
	}{
		{"stale-execution", "abort", reason},
		{executionID, "accept", reason},
		{executionID, "abort", "  "},
	} {
		if result, err := run(request.token, request.action, request.reason); err == nil || result.Success {
			t.Fatalf("invalid recovery was accepted: request=%+v result=%+v, %v", request, result, err)
		}
		if after, err := os.ReadFile(pendingPath); err != nil || !bytes.Equal(after, []byte(legacyJournal)) {
			t.Fatalf("invalid recovery changed the pending journal: %v", err)
		}
	}
	missingReason := newRotateContextCmd()
	missingReason.SilenceUsage, missingReason.SilenceErrors = true, true
	missingReason.SetOut(new(bytes.Buffer))
	missingReason.SetErr(new(bytes.Buffer))
	missingReason.SetArgs([]string{"recover", agentID, "--execution-id=" + executionID, "--action=abort"})
	if err := missingReason.ExecuteContext(t.Context()); err == nil {
		t.Fatal("recovery accepted a missing operator reason")
	}
	if after, err := os.ReadFile(pendingPath); err != nil || !bytes.Equal(after, []byte(legacyJournal)) {
		t.Fatalf("recovery with missing reason changed the pending journal: %v", err)
	}
	result, err := run(executionID, "abort", reason)
	if err != nil || !result.Success || result.Rotation == nil || !result.Rotation.RecordOnly || result.Rotation.State != ctxmon.RotationStateAborted ||
		result.Rotation.NewPaneID != "" || result.Rotation.OldPaneID != "%1" ||
		!strings.Contains(result.Message, "no pane or claim was verified or changed") {
		t.Fatalf("legacy abort did not report its exact effects: %+v, %v", result, err)
	}
	entries := readJournal()
	resolved := entries[agentID]
	original := originalEntries[agentID]
	if len(entries) != 3 || resolved.ExecutionState != ctxmon.RotationStateCompleted || resolved.ExecutionID != executionID ||
		resolved.Continuation != nil || resolved.ContinuationManifest != nil || resolved.LegacyAbort == nil ||
		resolved.LegacyAbort.Resolution.Reason != reason || resolved.LegacyAbort.FailedResult != *original.Result {
		t.Fatalf("legacy abort lost its original failure or explicit decision: %+v", resolved)
	}
	for id, entry := range originalEntries {
		if id != agentID && !reflect.DeepEqual(entries[id], entry) {
			t.Fatalf("legacy abort changed unrelated pending rotation %s", id)
		}
	}
	completedJournal, err := os.ReadFile(pendingPath)
	if err != nil {
		t.Fatal(err)
	}
	ctxmon.DefaultPendingRotationStore = ctxmon.NewPendingRotationStoreWithPath(pendingPath)
	if replayed, err := run(executionID, "abort", reason); err != nil || !reflect.DeepEqual(replayed.Rotation, result.Rotation) {
		t.Fatalf("same decision did not replay the saved legacy outcome: %+v, %v", replayed, err)
	}
	for _, request := range []struct {
		action, reason string
	}{{"accept", reason}, {"abort", "changed reason"}} {
		if replayed, err := run(executionID, request.action, request.reason); err == nil || replayed.Success {
			t.Fatalf("completed recovery decision could be changed: %+v, %v", replayed, err)
		}
	}
	jsonOutput = false
	for _, args := range [][]string{
		{"recover", agentID, "--execution-id=" + executionID, "--action=abort", "--reason=" + reason},
		{"confirm", agentID, "--action=rotate"},
	} {
		command := newRotateContextCmd()
		command.SilenceUsage, command.SilenceErrors = true, true
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs(args)
		if err := command.ExecuteContext(t.Context()); err != nil || !strings.Contains(out.String(), result.Message) {
			t.Fatalf("completed recovery text misreported the saved outcome: args=%v err=%v\n%s", args, err, out.String())
		}
	}
	jsonOutput = true
	if after, err := os.ReadFile(pendingPath); err != nil || !bytes.Equal(after, completedJournal) {
		t.Fatalf("replay or a conflicting decision changed the completed recovery: %v", err)
	}
	spawner := &fakeContextPaneSpawner{panes: []tmux.Pane{{ID: "%1", PID: 123, Index: 1, Title: agentID, Type: tmux.AgentCodex}}}
	rotator := ctxmon.NewRotator(ctxmon.RotatorConfig{Spawner: spawner})
	if err := rotator.LoadPendingFromStore(); err != nil || rotator.GetPendingRotation(agentID) != nil {
		t.Fatalf("resolved legacy entry still occupies its worker: %v", err)
	}
	fresh := rotator.EnqueuePendingRotation("demo", agentID, "%1", 92, nil, filepath.Join(root, "project"))
	stored, err := ctxmon.GetPendingRotationByID(agentID)
	if err != nil || fresh == nil || stored == nil || stored.ExecutionID != "" || stored.Result != nil || stored.LegacyAbort != nil || stored.PanePID != 123 {
		t.Fatalf("original worker is not eligible for its next rotation: %+v, %v", stored, err)
	}
	newJournal, _ := os.ReadFile(pendingPath)
	if result, err := run(executionID, "abort", reason); err == nil || result.Success {
		t.Fatalf("old execution ID retired a new request: %+v, %v", result, err)
	}
	after, _ := os.ReadFile(pendingPath)
	if !bytes.Equal(newJournal, after) {
		t.Fatal("stale recovery changed the new pending request")
	}
	for path, before := range preserved {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("record-only abort changed worker, claim, or reservation state at %s: %v", path, err)
		}
	}
	if commands, err := os.ReadFile(filepath.Join(root, "commands")); err == nil && len(commands) != 0 || err != nil && !os.IsNotExist(err) {
		t.Fatalf("legacy recovery acted on historical pane IDs: %q, %v", commands, err)
	}
}

func TestRotateContextClearPending_ClearsAndRefusesUnresolved(t *testing.T) {
	pendingPath := isolateContextRotationStores(t)

	now := time.Now()
	if err := ctxmon.AddPendingRotation(&ctxmon.PendingRotation{
		AgentID:        "demo__cc_1",
		SessionName:    "demo",
		PaneID:         "%1",
		ContextPercent: 84.0,
		CreatedAt:      now,
		TimeoutAt:      now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("AddPendingRotation(demo__cc_1): %v", err)
	}
	if err := ctxmon.AddPendingRotation(&ctxmon.PendingRotation{
		AgentID:        "demo__cod_2",
		SessionName:    "demo",
		PaneID:         "%2",
		ContextPercent: 88.0,
		CreatedAt:      now,
		TimeoutAt:      now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("AddPendingRotation(demo__cod_2): %v", err)
	}

	var out bytes.Buffer
	cmd := newRotateContextCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"clear", "--pending", "--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("clear --pending --force failed: %v", err)
	}
	if !strings.Contains(out.String(), "Cleared pending rotation store (2 queued entries)") {
		t.Fatalf("unexpected clear output: %q", out.String())
	}
	if _, statErr := os.Stat(pendingPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected pending store file to be removed, stat err=%v", statErr)
	}

	// Now verify refusal when an in-progress confirmation exists.
	if err := ctxmon.AddPendingRotation(&ctxmon.PendingRotation{
		AgentID:        "demo__cc_3",
		SessionName:    "demo",
		PaneID:         "%3",
		ContextPercent: 91.0,
		CreatedAt:      now,
		TimeoutAt:      now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("AddPendingRotation(demo__cc_3): %v", err)
	}
	_, release, err := ctxmon.DefaultPendingRotationStore.BeginConfirmation(context.Background(), "demo__cc_3", ctxmon.ConfirmRotate, false)
	if err != nil {
		t.Fatalf("BeginConfirmation: %v", err)
	}
	release()

	out.Reset()
	refuseCmd := newRotateContextCmd()
	refuseCmd.SetOut(&out)
	refuseCmd.SetErr(&out)
	refuseCmd.SetArgs([]string{"clear", "--pending", "--force"})
	err = refuseCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "cannot clear unresolved confirmation for demo__cc_3") {
		t.Fatalf("expected unresolved confirmation refusal, got err=%v", err)
	}
}

func TestRotateContextCancelCmd_CancelsQueuedAndReportsRemaining(t *testing.T) {
	isolateContextRotationStores(t)

	now := time.Now()
	for _, id := range []string{"demo__cc_1", "demo__cc_2"} {
		if err := ctxmon.AddPendingRotation(&ctxmon.PendingRotation{
			AgentID:        id,
			SessionName:    "demo",
			PaneID:         "%1",
			ContextPercent: 82.5,
			CreatedAt:      now,
			TimeoutAt:      now.Add(15 * time.Minute),
		}); err != nil {
			t.Fatalf("AddPendingRotation(%s): %v", id, err)
		}
	}

	jsonOutput = true
	var out bytes.Buffer
	cmd := newRotateContextCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"cancel", "demo__cc_1"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("cancel demo__cc_1 failed: %v", err)
	}

	var parsed CancelRotationResult
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("decode CancelRotationResult: %v (raw=%q)", err, out.String())
	}
	if !parsed.Success || !parsed.Cancelled || parsed.RemainingPending != 1 {
		t.Fatalf("unexpected CancelRotationResult: %+v", parsed)
	}
	if gone, err := ctxmon.GetPendingRotationByID("demo__cc_1"); err != nil || gone != nil {
		t.Fatalf("expected demo__cc_1 removed from store, got entry=%+v err=%v", gone, err)
	}

	// Missing agent returns an error.
	jsonOutput = false
	out.Reset()
	missingCmd := newRotateContextCmd()
	missingCmd.SetOut(&out)
	missingCmd.SetErr(&out)
	missingCmd.SetArgs([]string{"cancel", "demo__cc_99"})
	if err := missingCmd.Execute(); err == nil || !strings.Contains(err.Error(), "no pending rotation found") {
		t.Fatalf("expected missing pending error, got %v", err)
	}

	// Claiming demo__cc_2 into in_progress state blocks naive cancel and directs operator to recover.
	_, release, err := ctxmon.DefaultPendingRotationStore.BeginConfirmation(context.Background(), "demo__cc_2", ctxmon.ConfirmRotate, false)
	if err != nil {
		t.Fatalf("BeginConfirmation(demo__cc_2): %v", err)
	}
	release()

	out.Reset()
	inFlightCmd := newRotateContextCmd()
	inFlightCmd.SetOut(&out)
	inFlightCmd.SetErr(&out)
	inFlightCmd.SetArgs([]string{"cancel", "demo__cc_2"})
	if err := inFlightCmd.Execute(); err == nil || !strings.Contains(err.Error(), "unresolved confirmation") {
		t.Fatalf("expected unresolved confirmation refusal, got %v", err)
	}
	if !strings.Contains(out.String(), "ntm rotate context recover") {
		t.Fatalf("expected recovery guidance in output, got %q", out.String())
	}
}

func TestRotateContextManualCmd_CompactionSkipAndFullManualRotate(t *testing.T) {
	isolateContextRotationStores(t)
	oldRotDelay := ctxmon.MaxRotationDelay
	ctxmon.MaxRotationDelay = 5 * time.Millisecond
	t.Cleanup(func() { ctxmon.MaxRotationDelay = oldRotDelay })
	workDir := t.TempDir()
	// Supply a deterministic fake tmux server identity for the shared
	// DefaultLifecycleCoordinator lease without consulting any host tmux server.
	serverDir := t.TempDir()
	stub := filepath.Join(serverDir, "tmux")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = display-message ] && [ \"$2\" = -p ] && [ \"$3\" = -t ] && [ \"$5\" = '#{socket_path}\t#{pid}\t#{host}\t#{pane_id}' ]; then\n" +
		"  printf '%s\\t31415\\tmanual-rotate-test\\t%s\\n' " + tmux.ShellQuote(filepath.Join(serverDir, "server.sock")) + " \"$4\"\n" +
		"  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", stub)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(serverDir, "cache"))

	t.Run("compaction_reduces_below_threshold_skips_rotation", func(t *testing.T) {
		isolateContextRotationStores(t)
		spawner := &fakeContextPaneSpawner{
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Title: "demo__cc_1", Type: tmux.AgentClaude},
			},
		}
		deps := rotateContextManualDeps{
			resolve:    func(_ context.Context, name string) (string, error) { return name, nil },
			projectDir: func(_ context.Context, _ string) (string, error) { return workDir, nil },
			spawner:    spawner,
			seedMonitor: func(_ context.Context, monitor *ctxmon.ContextMonitor, session, agentID string) (string, string, error) {
				monitor.RegisterAgentWithTranscript(agentID, "%1", "claude-sonnet-4", "claude", session, "")
				monitor.UpdateFromRobotMode(agentID, `status line {"context_used": 170000, "context_limit": 200000}`)
				return "%1", "claude", nil
			},
			refreshAfterCompact: func(_ context.Context, monitor *ctxmon.ContextMonitor, _, agentID, _ string) {
				monitor.UpdateFromRobotMode(agentID, `status line {"context_used": 90000, "context_limit": 200000}`)
			},
			sourcePersona: func(_ context.Context, paneID string) (string, error) {
				if paneID != "%1" {
					t.Fatalf("persona read for pane %q, want %%1", paneID)
				}
				return "architect", nil
			},
		}

		jsonOutput = false
		var out bytes.Buffer
		cmd := newRotateContextManualCmdWithDeps(&deps)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"demo", "demo__cc_1", "--compact-first", "--if-needed"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("manual --compact-first --if-needed failed: %v", err)
		}

		rendered := out.String()
		for _, want := range []string{
			"✓ Compaction successful",
			"Usage: 85.0% → 45.0%",
			"Pre-Rotation Check: rotate=false",
			"Replacement rotation skipped for demo__cc_1",
		} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("expected output to contain %q, got:\n%s", want, rendered)
			}
		}
		if spawner.spawnCalls != 0 {
			t.Fatalf("expected 0 replacement spawns when compaction succeeded, got %d", spawner.spawnCalls)
		}
		if len(spawner.sentKeys) != 1 || spawner.sentKeys[0] != "%1:/compact" {
			t.Fatalf("expected builtin /compact sent to %%1, got %v", spawner.sentKeys)
		}
		// bd-z92f0: the averted rotation is recorded with its compaction and
		// the pane's persona.
		records, err := ctxmon.DefaultRotationHistoryStore.ReadAll()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if len(records) != 1 {
			t.Fatalf("expected 1 averted rotation record, got %+v", records)
		}
		rec := records[0]
		// An averted request replaced no agent: success is false, averted true.
		if !rec.Averted || rec.Success || rec.Method != ctxmon.RotationManual || rec.Profile != "architect" ||
			!rec.CompactionTried || rec.CompactionResult != "success" || rec.CompactionMethod != string(ctxmon.CompactionBuiltin) ||
			rec.AgentType != "claude" || rec.ContextBefore != 85 || rec.ContextAfter != 45 {
			t.Fatalf("averted manual rotation record = %+v", rec)
		}
	})

	// Review E1(b): --if-needed compacts whenever usage reaches the warn
	// threshold, but a rotation was due only at the rotate threshold. Compacting
	// an agent already under it averted nothing and must not be recorded as
	// averted. A plain manual rotation replaces the agent whatever its usage,
	// so a compaction that skips it did avert it.
	for _, tc := range []struct {
		name          string
		loadConfig    bool // config.Default(): rotate_threshold 0.95, try_compact_first on
		args          []string
		before, after int
		wantAverted   bool
	}{
		// The reviewer's case: --if-needed takes compact-first and the 95%
		// threshold from config; the agent is at 85%.
		{"if_needed_with_config_compacts_agent_under_threshold", true, []string{"--if-needed"}, 170000, 90000, false},
		{"if_needed_compacts_agent_under_flag_threshold", false, []string{"--compact-first", "--if-needed"}, 150000, 60000, false},
		{"explicit_manual_rotation_averted_by_compaction", false, []string{"--compact-first"}, 150000, 60000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateContextRotationStores(t)
			if tc.loadConfig {
				cfg = config.Default()
				if cfg.ContextRotation.RotateThreshold != 0.95 || !cfg.ContextRotation.TryCompactFirst {
					t.Fatalf("fixture expects the default 0.95 threshold with compact-first, got %+v", cfg.ContextRotation)
				}
			}
			spawner := &fakeContextPaneSpawner{panes: []tmux.Pane{{ID: "%1", Index: 1, Title: "demo__cc_1", Type: tmux.AgentClaude}}}
			deps := rotateContextManualDeps{
				resolve:    func(_ context.Context, name string) (string, error) { return name, nil },
				projectDir: func(_ context.Context, _ string) (string, error) { return workDir, nil },
				spawner:    spawner,
				seedMonitor: func(_ context.Context, monitor *ctxmon.ContextMonitor, session, agentID string) (string, string, error) {
					monitor.RegisterAgentWithTranscript(agentID, "%1", "claude-sonnet-4", "claude", session, "")
					monitor.UpdateFromRobotMode(agentID, fmt.Sprintf(`status line {"context_used": %d, "context_limit": 200000}`, tc.before))
					return "%1", "claude", nil
				},
				refreshAfterCompact: func(_ context.Context, monitor *ctxmon.ContextMonitor, _, agentID, _ string) {
					monitor.UpdateFromRobotMode(agentID, fmt.Sprintf(`status line {"context_used": %d, "context_limit": 200000}`, tc.after))
				},
				sourcePersona: func(_ context.Context, _ string) (string, error) { return "architect", nil },
			}

			jsonOutput = false
			var out bytes.Buffer
			cmd := newRotateContextManualCmdWithDeps(&deps)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append([]string{"demo", "demo__cc_1"}, tc.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatalf("manual %v failed: %v\n%s", tc.args, err, out.String())
			}
			if !strings.Contains(out.String(), "✓ Compaction successful") || !strings.Contains(out.String(), "Replacement rotation skipped for demo__cc_1") ||
				spawner.spawnCalls != 0 || len(spawner.sentKeys) != 1 || spawner.sentKeys[0] != "%1:/compact" {
				t.Fatalf("expected a successful compaction and a skipped rotation: spawns=%d keys=%v\n%s", spawner.spawnCalls, spawner.sentKeys, out.String())
			}

			records, err := ctxmon.DefaultRotationHistoryStore.ReadAll()
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !tc.wantAverted {
				if len(records) != 0 {
					t.Fatalf("compaction of an agent under the rotate threshold was recorded: %+v", records)
				}
				return
			}
			if len(records) != 1 {
				t.Fatalf("expected 1 averted manual rotation record, got %+v", records)
			}
			rec := records[0]
			if !rec.Averted || rec.Success || rec.Method != ctxmon.RotationManual || rec.Profile != "architect" ||
				rec.ContextBefore != 75 || rec.ContextAfter != 30 {
				t.Fatalf("averted manual rotation record = %+v", rec)
			}
		})
	}

	t.Run("insufficient_compaction_rotation_records_prior_compaction", func(t *testing.T) {
		isolateContextRotationStores(t)
		spawner := &fakeContextPaneSpawner{
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Title: "demo__cc_1", Type: tmux.AgentClaude},
			},
			spawnedID: "%9",
		}
		deps := rotateContextManualDeps{
			resolve:    func(_ context.Context, name string) (string, error) { return name, nil },
			projectDir: func(_ context.Context, _ string) (string, error) { return workDir, nil },
			spawner:    spawner,
			seedMonitor: func(_ context.Context, monitor *ctxmon.ContextMonitor, session, agentID string) (string, string, error) {
				monitor.RegisterAgentWithTranscript(agentID, "%1", "claude-sonnet-4", "claude", session, "")
				monitor.UpdateFromRobotMode(agentID, `status line {"context_used": 176000, "context_limit": 200000}`)
				return "%1", "claude", nil
			},
			refreshAfterCompact: func(_ context.Context, monitor *ctxmon.ContextMonitor, _, agentID, _ string) {
				monitor.UpdateFromRobotMode(agentID, `status line {"context_used": 172000, "context_limit": 200000}`)
			},
			sourcePersona: func(_ context.Context, _ string) (string, error) { return "architect", nil },
		}

		jsonOutput = false
		var out bytes.Buffer
		cmd := newRotateContextManualCmdWithDeps(&deps)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"demo", "demo__cc_1", "--compact-first"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("manual --compact-first rotate failed: %v\n%s", err, out.String())
		}
		if spawner.spawnCalls != 1 {
			t.Fatalf("expected rotation to proceed after insufficient compaction, spawns=%d\n%s", spawner.spawnCalls, out.String())
		}
		records, err := ctxmon.DefaultRotationHistoryStore.ReadAll()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if len(records) != 1 {
			t.Fatalf("expected 1 rotation record, got %+v", records)
		}
		rec := records[0]
		if rec.Averted || !rec.Success || rec.Method != ctxmon.RotationManual || rec.Profile != "architect" ||
			!rec.CompactionTried || rec.CompactionResult != "failed" {
			t.Fatalf("rotation-after-compaction record = %+v", rec)
		}
	})

	t.Run("full_manual_rotate_records_history_and_formats_display", func(t *testing.T) {
		isolateContextRotationStores(t)
		spawner := &fakeContextPaneSpawner{
			panes: []tmux.Pane{
				{ID: "%1", Index: 1, Title: "demo__cc_1", Type: tmux.AgentClaude},
			},
			spawnedID: "%9",
		}
		deps := rotateContextManualDeps{
			resolve:    func(_ context.Context, name string) (string, error) { return name, nil },
			projectDir: func(_ context.Context, _ string) (string, error) { return workDir, nil },
			spawner:    spawner,
			seedMonitor: func(_ context.Context, monitor *ctxmon.ContextMonitor, session, agentID string) (string, string, error) {
				monitor.RegisterAgentWithTranscript(agentID, "%1", "claude-sonnet-4", "claude", session, "")
				monitor.UpdateFromRobotMode(agentID, `status line {"context_used": 176000, "context_limit": 200000}`)
				return "%1", "claude", nil
			},
		}

		jsonOutput = false
		var out bytes.Buffer
		cmd := newRotateContextManualCmdWithDeps(&deps)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"demo", "demo__cc_1"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("manual rotate failed: %v", err)
		}

		rendered := out.String()
		for _, want := range []string{
			"✓ Rotation completed",
			"Old Agent: demo__cc_1",
			"Method: manual",
			"State: completed",
			"Recorded history event: demo__cc_1 → demo__cc_1 (88.0% → 0.0%)",
		} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("expected output to contain %q, got:\n%s", want, rendered)
			}
		}
		if spawner.spawnCalls != 1 {
			t.Fatalf("expected 1 replacement spawn, got %d", spawner.spawnCalls)
		}
		if len(spawner.killedPanes) != 1 || spawner.killedPanes[0] != "%1" {
			t.Fatalf("expected old pane %%1 killed, got %v", spawner.killedPanes)
		}
		records, err := ctxmon.DefaultRotationHistoryStore.ReadRecent(10)
		if err != nil {
			t.Fatalf("ReadRecent: %v", err)
		}
		if len(records) != 1 || !records[0].Success || records[0].Method != ctxmon.RotationManual {
			t.Fatalf("expected 1 persisted manual rotation record, got %+v", records)
		}
	})
}

// Review E3/E6: an averted request is neither a rotation nor a failure. Earlier
// builds of the averted feature wrote it with success true, this build with
// success false; `rotate context history --failed` must list neither encoding,
// both must display as averted, and the list footer must not call history
// entries rotations.
func TestRotateContextHistorySeparatesAvertedRequests(t *testing.T) {
	isolateContextRotationStores(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i, rec := range []ctxmon.RotationRecord{
		{ID: "rot-ok", SessionName: "demo", AgentID: "demo__cc_1", Method: ctxmon.RotationThresholdExceeded, Success: true},
		{ID: "rot-failed", SessionName: "demo", AgentID: "demo__cc_2", Method: ctxmon.RotationThresholdExceeded, FailureReason: "spawn failed"},
		// This build's encoding: no replacement took over.
		{ID: "rot-averted", SessionName: "demo", AgentID: "demo__cc_3", Method: ctxmon.RotationThresholdExceeded, Averted: true, CompactionTried: true, CompactionResult: "success"},
		// The encoding earlier builds of the averted feature wrote.
		{ID: "rot-averted-legacy", SessionName: "demo", AgentID: "demo__cc_4", Method: ctxmon.RotationThresholdExceeded, Success: true, Averted: true, CompactionTried: true, CompactionResult: "success"},
	} {
		rec.Timestamp = now.Add(time.Duration(i) * time.Second)
		if err := ctxmon.DefaultRotationHistoryStore.Append(&rec); err != nil {
			t.Fatal(err)
		}
	}

	jsonOutput = true
	for name, args := range map[string][]string{"all sessions": nil, "one session": {"demo"}} {
		raw, err := captureStdout(t, func() error { return runContextRotationHistory(args, 20, true) })
		if err != nil {
			t.Fatalf("%s: history --failed: %v", name, err)
		}
		var got RotationHistoryResult
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s: history JSON %q: %v", name, raw, err)
		}
		if len(got.Records) != 1 || got.Records[0].ID != "rot-failed" || got.TotalCount != 1 {
			t.Fatalf("%s: history --failed = %+v, want only the failed rotation", name, got)
		}
	}

	records, err := ctxmon.DefaultRotationHistoryStore.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := (&RotationHistoryResult{Records: records, TotalCount: 9, Showing: len(records)}).Text(&text); err != nil {
		t.Fatal(err)
	}
	rendered := text.String()
	if n := strings.Count(rendered, "averted by compaction"); n != 2 {
		t.Fatalf("history shows %d averted rows, want both encodings shown as averted:\n%s", n, rendered)
	}
	if !strings.Contains(rendered, "Showing 4 of 9 history entries (rotations and compaction-averted requests).") ||
		strings.Contains(rendered, "rotations. Use --last") {
		t.Fatalf("history footer does not label entries correctly:\n%s", rendered)
	}
}

// bd-ugapx: `rotate context pending` (text) showed neither the checks that
// raised a request nor the outcome of the last action taken on it. Confirming
// a session-age request with compaction is refused and reopens the request
// with that outcome kept as its last result, which only the JSON's
// last_error carried; an operator reading the text saw a plain open request
// and could only learn why by trying compaction again. Both are now shown,
// for requests with recorded triggers and for one stored by a build that
// recorded a single trigger.
func TestRotateContextPendingTextShowsTriggersAndLastResult(t *testing.T) {
	isolateContextRotationStores(t)
	now := time.Now()
	for _, pending := range []*ctxmon.PendingRotation{
		{
			AgentID: "demo__cc_1", SessionName: "demo", PaneID: "%1", ContextPercent: 42,
			CreatedAt: now, TimeoutAt: now.Add(10 * time.Minute),
			Triggers: []ctxmon.RotationTriggerHit{
				{Trigger: ctxmon.RotationTriggerSessionAge, Threshold: 12},
				{Trigger: ctxmon.RotationTriggerUsagePercent, Threshold: 80},
			},
		},
		{
			AgentID: "demo__cod_2", SessionName: "demo", PaneID: "%2", ContextPercent: 51,
			CreatedAt: now, TimeoutAt: now.Add(10 * time.Minute),
			Trigger: ctxmon.RotationTriggerTokensAbove, TriggerThreshold: 150000,
		},
	} {
		if err := ctxmon.AddPendingRotation(pending); err != nil {
			t.Fatalf("AddPendingRotation(%s): %v", pending.AgentID, err)
		}
	}

	refused := ctxmon.ConfirmPendingRotationContext(t.Context(), "demo__cc_1", ctxmon.ConfirmCompact, 0, false, nil)
	if refused.Success || !refused.RotationDue || !strings.Contains(refused.Error, "refusing to compact") {
		t.Fatalf("compacting a session-age request = %+v, want a refusal that leaves it due", refused)
	}

	runPending := func() string {
		t.Helper()
		out, err := captureStdout(t, func() error {
			cmd := newRotateContextCmd()
			cmd.SetArgs([]string{"pending"})
			return cmd.ExecuteContext(t.Context())
		})
		if err != nil {
			t.Fatalf("rotate context pending: %v\n%s", err, out)
		}
		return out
	}
	text := runPending()
	block := func(agentID string) string {
		t.Helper()
		_, rest, found := strings.Cut(text, " "+agentID+"\n")
		if !found {
			t.Fatalf("pending text has no entry for %s:\n%s", agentID, text)
		}
		entry, _, _ := strings.Cut(rest, "Agent:")
		return entry
	}

	age := block("demo__cc_1")
	if !strings.Contains(age, "  Triggers: session_age (session older than 12h), usage_percent (usage above 80%)\n") {
		t.Fatalf("session-age request does not show what raised it:\n%s", age)
	}
	if !strings.Contains(age, "  Last result: pending, rotation still due at ") || !strings.Contains(age, ": "+refused.Error+"\n") {
		t.Fatalf("session-age request does not show its refused compaction (%q) as its last result:\n%s", refused.Error, age)
	}
	legacy := block("demo__cod_2")
	if !strings.Contains(legacy, "  Triggers: tokens_above (more than 150000 tokens)\n") {
		t.Fatalf("single-trigger request does not show its recorded trigger:\n%s", legacy)
	}
	if strings.Contains(legacy, "Last result") {
		t.Fatalf("a request no action was taken on shows a last result:\n%s", legacy)
	}

	// The JSON carries the same: the triggers and the whole last result.
	jsonOutput = true
	var decoded struct {
		Pending []map[string]any `json:"pending"`
	}
	if raw := runPending(); json.Unmarshal([]byte(raw), &decoded) != nil || len(decoded.Pending) != 2 {
		t.Fatalf("pending JSON = %q", raw)
	}
	for _, entry := range decoded.Pending {
		triggers, _ := entry["triggers"].([]any)
		result, _ := entry["last_result"].(map[string]any)
		switch entry["agent_id"] {
		case "demo__cc_1":
			if len(triggers) != 2 || result == nil || result["rotation_due"] != true || result["error"] != refused.Error || entry["last_error"] != refused.Error {
				t.Fatalf("session-age request JSON lacks its triggers or last result: %+v", entry)
			}
		case "demo__cod_2":
			if len(triggers) != 1 || result != nil {
				t.Fatalf("single-trigger request JSON = %+v, want its one trigger and no result", entry)
			}
		}
	}
}
