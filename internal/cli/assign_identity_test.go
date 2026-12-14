package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/spf13/cobra"
)

// TestAssignmentAgentIdentityForPanePrefersRegisteredIdentity covers GH#239
// defect 3: assign dispatch used to fabricate Session_type_index agent names
// instead of reading the spawn-time registered pane identity, so Agent Mail
// rejected reservations/deliveries with "Agent not found in project".
func TestAssignmentAgentIdentityForPanePrefersRegisteredIdentity(t *testing.T) {
	tmp := t.TempDir()
	// Force the canonical identity base dir into the sandbox. Cannot use
	// t.Parallel() alongside t.Setenv.
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectDir := t.TempDir()
	pane := tmux.Pane{ID: "%40", Index: 2, Type: tmux.AgentCodex}

	// No identity registered: synthetic fallback.
	if got := assignmentAgentIdentityForPane(projectDir, "demo", "codex", pane, false); got != "demo_codex_2" {
		t.Errorf("fallback name = %q, want %q", got, "demo_codex_2")
	}

	// Registered identity wins.
	if _, err := agentmail.WriteIdentity(projectDir, pane.ID, "GreenFalcon"); err != nil {
		t.Fatalf("WriteIdentity: %v", err)
	}
	if got := assignmentAgentIdentityForPane(projectDir, "demo", "codex", pane, false); got != "GreenFalcon" {
		t.Errorf("registered identity = %q, want %q", got, "GreenFalcon")
	}

	// Empty project dir degrades to the synthetic name (never panics).
	if got := assignmentAgentIdentityForPane("", "demo", "codex", pane, false); got != "demo_codex_2" {
		t.Errorf("empty projectDir name = %q, want %q", got, "demo_codex_2")
	}
}

func TestDirectAssignmentGenerationIdentity(t *testing.T) {
	projectDir := t.TempDir()
	opts := AssignCommandOptions{Session: "direct", ProjectDir: projectDir, Prompt: "Review the gateway"}
	intent := snapshotDirectAssignmentIntent(&opts, "ntm-direct", "%31")
	nonce := strings.Repeat("a1", 32)
	key := intent.generationKey(nonce)
	if !intent.matchesGeneration(key) || !intent.matchesGeneration(intent.idempotencyKey) {
		t.Fatal("current generation or exact legacy first generation was not recognized")
	}
	if got := assignment.StableClaimActor("worker", key); got != "worker/ntm-"+nonce[:12] {
		t.Fatalf("generation suffix changed claim identity: %q", got)
	}
	for name, malformed := range map[string]string{
		"empty":              "",
		"legacy random":      nonce,
		"short nonce":        intent.generationKey(nonce[:63]),
		"nonhex nonce":       intent.generationKey(strings.Repeat("g", 64)),
		"uppercase nonce":    intent.generationKey(strings.ToUpper(nonce)),
		"different version":  nonce + ":ntm-direct-v2:" + intent.requestFingerprint,
		"trailing component": key + ":extra",
		"prefix whitespace":  " " + key,
		"suffix whitespace":  key + " ",
		"missing nonce":      directAssignmentKeyMarker + intent.requestFingerprint,
	} {
		t.Run(name, func(t *testing.T) {
			if intent.matchesGeneration(malformed) {
				t.Fatalf("accepted malformed or unrelated generation %q", malformed)
			}
		})
	}
	for name, change := range map[string]func(*AssignCommandOptions){
		"prompt":       func(o *AssignCommandOptions) { o.Prompt += " again" },
		"force":        func(o *AssignCommandOptions) { o.Force = true },
		"relax":        func(o *AssignCommandOptions) { o.Relax = true },
		"dependencies": func(o *AssignCommandOptions) { o.IgnoreDeps = true },
		"reservation":  func(o *AssignCommandOptions) { o.ReserveFiles = true },
		"cass":         func(o *AssignCommandOptions) { o.WithCASS = true },
		"no cass":      func(o *AssignCommandOptions) { o.NoCASS = true },
		"memory":       func(o *AssignCommandOptions) { o.WithMemory = true },
		"project":      func(o *AssignCommandOptions) { o.ProjectDir = t.TempDir() },
	} {
		t.Run(name, func(t *testing.T) {
			changed := opts
			change(&changed)
			if next := snapshotDirectAssignmentIntent(&changed, "ntm-direct", "%31"); next.matchesGeneration(key) {
				t.Fatal("changed command recovered another request's generation")
			}
		})
	}
	if next := snapshotDirectAssignmentIntent(&opts, "ntm-direct", "%32"); next.matchesGeneration(key) {
		t.Fatal("another physical pane recovered the generation")
	}
	if next := snapshotDirectAssignmentIntent(&opts, "ntm-direct", "%31", 1); next.matchesGeneration(key) {
		t.Fatal("explicit clear did not retire the previous generation")
	}
	alias := filepath.Join(t.TempDir(), "project-alias")
	if err := os.Symlink(projectDir, alias); err == nil {
		aliased := opts
		aliased.ProjectDir = alias
		if next := snapshotDirectAssignmentIntent(&aliased, "ntm-direct", "%31"); !next.matchesGeneration(key) {
			t.Fatal("a symlink alias to the same project lost retry identity")
		}
	}
}

// Reopening a terminal direct assignment used to generate a random key that
// the next invocation could never recover. Exercise the command surface with
// a durable legacy receipt, then repeated reopen/refused-send/retry/replay
// cycles. The fake tmux rejects all actuation; sent replay below represents a
// receipt already persisted by a previous process, not a new delivery.
func TestDirectPaneAssignReopenedGenerationRetry(t *testing.T) {
	f := newUndeliveredAssignFixture(t, nil)
	jsonOutput = true
	const beadID = "ntm-reopened-direct"
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, BeadIDs: []string{beadID}, PaneSelector: f.pane.ID,
		Prompt: "Review the gateway", IgnoreDeps: true, Quiet: true, Timeout: 10 * time.Second,
		NoCASS: true, policyProject: f.projectDir,
	}
	intent := snapshotDirectAssignmentIntent(opts, beadID, f.pane.ID)
	previousKey := intent.idempotencyKey
	originalActor := assignment.StableClaimActor(directAssignmentActor(f.session, f.pane.ID), previousKey)
	store := assignment.NewStore(f.session)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, Pane: f.pane.Index, AgentType: "codex", Status: assignment.StatusCompleted,
		AssignedAt: time.Now().UTC(), IdempotencyKey: previousKey, ClaimActor: originalActor,
		DispatchTarget: f.pane.ID, OccupancyKey: f.pane.ID, DispatchState: assignment.DispatchSent,
		DispatchReceiptID: "legacy-completed-receipt", PromptSent: opts.Prompt,
		PromptSHA256: assignment.PromptSHA256(opts.Prompt), IntentSHA256: assignment.PromptSHA256(opts.Prompt),
	}
	if err := store.Save(); err != nil {
		t.Fatalf("seed legacy completed generation: %v", err)
	}
	run := func(wantCode string) AssignEnvelope[DirectAssignData] {
		t.Helper()
		output, runErr := captureStdout(t, func() error { return runDirectPaneAssignment(t.Context(), opts) })
		var envelope AssignEnvelope[DirectAssignData]
		if err := json.Unmarshal([]byte(output), &envelope); err != nil {
			t.Fatalf("decode direct assignment: %v\n%s", err, output)
		}
		if wantCode == "" {
			if runErr != nil || !envelope.Success || envelope.Error != nil {
				t.Fatalf("replay failed: %s (err %v)", output, runErr)
			}
		} else if !errors.Is(runErr, errJSONFailure) || envelope.Success || envelope.Error == nil || envelope.Error.Code != wantCode {
			t.Fatalf("direct assignment = %s (err %v), want %s", output, runErr, wantCode)
		}
		return envelope
	}

	seenKeys := map[string]struct{}{previousKey: {}}
	for generation, next := range []struct {
		terminal assignment.AssignmentStatus
		prompt   string
	}{
		{assignment.StatusFailed, "Review the gateway"},
		{assignment.StatusReassigned, "Review the gateway"},
		{assignment.StatusCompleted, "Review the gateway"},
		{assignment.StatusCompleted, "Review the router"},
		{assignment.StatusCompleted, "Review the gateway"},
		{assignment.StatusCompleted, "Review the router"},
	} {
		opts.Prompt = next.prompt
		intent = snapshotDirectAssignmentIntent(opts, beadID, f.pane.ID)
		installAssignContextObserver(t, f.session, f.pane, func(call int32) bool { return call > 1 })
		run("SEND_ERROR")
		pending := assignContextLedgerRow(t, f.session, beadID)
		if pending.IdempotencyKey == previousKey || !intent.matchesGeneration(pending.IdempotencyKey) ||
			pending.ClaimActor != originalActor || pending.DispatchState != assignment.DispatchPending {
			t.Fatalf("reopen %d lost the new generation or retained owner: %+v", generation, pending)
		}
		if _, reused := seenKeys[pending.IdempotencyKey]; reused {
			t.Fatalf("reopen %d reused an earlier delivery generation: %q", generation, pending.IdempotencyKey)
		}
		seenKeys[pending.IdempotencyKey] = struct{}{}
		run("SEND_ERROR")
		retried := assignContextLedgerRow(t, f.session, beadID)
		if retried.IdempotencyKey != pending.IdempotencyKey || retried.DispatchAttempts != 2 || retried.ClaimAttempts != 1 {
			t.Fatalf("identical retry did not resume generation %d: %+v", generation, retried)
		}

		// A new prompt gets recovery guidance even though reopened generations
		// intentionally retain the original generation's claim actor.
		opts.Prompt = "A different review"
		conflict := run("UNSENT_ASSIGNMENT")
		if !strings.Contains(conflict.Error.Message, "--clear") {
			t.Fatalf("changed prompt lacks recovery guidance: %+v", conflict.Error)
		}
		opts.Prompt = next.prompt
		opts.ReserveFiles = true
		run("CLAIM_CONFLICT")
		opts.ReserveFiles = false
		opts.WithMemory = true
		run("CLAIM_CONFLICT")
		opts.WithMemory = false
		if unchanged := assignContextLedgerRow(t, f.session, beadID); unchanged.IdempotencyKey != pending.IdempotencyKey || unchanged.DispatchAttempts != 2 {
			t.Fatalf("changed command mutated the pending generation: %+v", unchanged)
		}

		store, err := assignment.LoadStoreStrict(f.session)
		if err != nil {
			t.Fatal(err)
		}
		deliveryID := assignment.DispatchDeliveryID(f.pane.ID, "double_enter", pending.IdempotencyKey)
		if err := store.RecordAtomicDispatchSent(beadID, pending.IdempotencyKey, pending.PendingPrompt,
			assignment.DispatchReceipt{DeliveryID: deliveryID}, time.Now().UTC()); err != nil {
			t.Fatalf("record previous process's delivery receipt: %v", err)
		}
		replayed := run("")
		if replayed.Data == nil || replayed.Data.Assignment == nil || !replayed.Data.Assignment.PromptSent ||
			replayed.Data.Receipt == nil || replayed.Data.Receipt.Transport.DeliveryID != deliveryID {
			t.Fatalf("sent replay lost its exact receipt: %+v", replayed.Data)
		}
		if row := assignContextLedgerRow(t, f.session, beadID); row.DispatchAttempts != 2 || row.ClaimAttempts != 1 {
			t.Fatalf("sent replay repeated external work: %+v", row)
		}
		f.mu.Lock()
		claims := len(f.claimed)
		f.mu.Unlock()
		if claims != generation+1 {
			t.Fatalf("reopen/retry/replay made %d claims, want %d", claims, generation+1)
		}
		if err := store.UpdateStatus(beadID, assignment.StatusWorking); err != nil {
			t.Fatalf("observe generation %d working: %v", generation, err)
		}
		if err := store.UpdateStatus(beadID, next.terminal); err != nil {
			t.Fatalf("finish generation %d: %v", generation, err)
		}
		f.mu.Lock()
		delete(f.owners, beadID) // The tracker released the finished generation and reopened the bead.
		f.mu.Unlock()
		previousKey = pending.IdempotencyKey
	}

	// Explicit clear must still create a fresh command identity rather than
	// recovering any of the previous terminal generations.
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	prevForce := assignForce
	assignForce = true
	output, clearErr := captureStdout(t, func() error { return runClearSpecificBeads(cmd, f.session, beadID) })
	assignForce = prevForce
	if clearErr != nil {
		t.Fatalf("clear terminal assignment: %v\n%s", clearErr, output)
	}
	installAssignContextObserver(t, f.session, f.pane, func(call int32) bool { return call > 1 })
	run("SEND_ERROR")
	afterClear := assignContextLedgerRow(t, f.session, beadID)
	if intent.matchesGeneration(afterClear.IdempotencyKey) || afterClear.IdempotencyKey == previousKey {
		t.Fatalf("explicit clear reused an earlier direct request: %+v", afterClear)
	}
	run("SEND_ERROR")
}

func TestDirectPaneAssignReopenedReservationRetry(t *testing.T) {
	f := newUndeliveredAssignFixture(t, func(call int32) bool { return call > 1 })
	am := newPartialGrantAgentMail(t)
	am.grantAll = true
	t.Setenv("AGENT_MAIL_URL", am.server.URL+"/mcp/")
	jsonOutput = true
	const beadID = "ntm-reopened-reservation"
	opts := &AssignCommandOptions{
		Session: f.session, ProjectDir: f.projectDir, BeadIDs: []string{beadID}, PaneSelector: f.pane.ID,
		Template: "impl", IgnoreDeps: true, Quiet: true, Timeout: 10 * time.Second,
		NoCASS: true, ReserveFiles: true, policyProject: f.projectDir,
	}
	intent := snapshotDirectAssignmentIntent(opts, beadID, f.pane.ID)
	store := assignment.NewStore(f.session)
	store.Assignments[beadID] = &assignment.Assignment{
		BeadID: beadID, Pane: f.pane.Index, AgentType: "codex", Status: assignment.StatusFailed,
		AssignedAt: time.Now().UTC(), IdempotencyKey: intent.idempotencyKey,
		ClaimActor:     assignment.StableClaimActor(directAssignmentActor(f.session, f.pane.ID), intent.idempotencyKey),
		DispatchTarget: f.pane.ID, OccupancyKey: f.pane.ID,
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		output, err := captureStdout(t, func() error { return runDirectPaneAssignment(t.Context(), opts) })
		var envelope AssignEnvelope[DirectAssignData]
		if decodeErr := json.Unmarshal([]byte(output), &envelope); decodeErr != nil {
			t.Fatalf("decode attempt %d: %v\n%s", attempt, decodeErr, output)
		}
		if !errors.Is(err, errJSONFailure) || envelope.Error == nil || envelope.Error.Code != "SEND_ERROR" {
			t.Fatalf("attempt %d = %s (err %v), want readiness refusal", attempt, output, err)
		}
	}
	row := assignContextLedgerRow(t, f.session, beadID)
	if row.ClaimAttempts != 1 || row.ReservationAttempts != 1 || row.DispatchAttempts != 2 || len(row.ReservationIDs) != 2 {
		t.Fatalf("reopened retry changed claim or reservation generation: %+v", row)
	}
	am.mu.Lock()
	requests, active := len(am.reservationRequests), len(am.active)
	am.mu.Unlock()
	if requests != 1 || active != 2 {
		t.Fatalf("reopened retry duplicated reservations: requests=%d active=%d", requests, active)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	if output, err := captureStdout(t, func() error { return runClearSpecificBeads(cmd, f.session, beadID) }); err != nil {
		t.Fatalf("clear reopened reservation: %v\n%s", err, output)
	}
	f.assertReleased(t, beadID)
	am.mu.Lock()
	defer am.mu.Unlock()
	if len(am.active) != 0 || len(am.releasedIDs) != 2 {
		t.Fatalf("clear lost reopened leases: active=%v released=%v", am.active, am.releasedIDs)
	}
}
