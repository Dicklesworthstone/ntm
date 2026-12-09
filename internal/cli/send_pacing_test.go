package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/coordinator"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/swarmslo"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestBuildDispatchPacingDecisionRequiresOptIn(t *testing.T) {
	t.Parallel()

	got := buildDispatchPacingDecision(t.Context(), SendOptions{}, "proj", []tmux.Pane{
		{Index: 1, Type: tmux.AgentClaude},
	})

	if got != nil {
		t.Fatalf("buildDispatchPacingDecision returned %+v, want nil without flag or injection", got)
	}
}

func TestBuildDispatchPacingDecisionUsesInjectedSignals(t *testing.T) {
	t.Parallel()

	got := buildDispatchPacingDecision(t.Context(), SendOptions{
		DispatchPacingInput: &coordinator.DispatchPacingInput{
			SLO: swarmslo.Summary{
				TimeToFirstAck: swarmslo.Distribution{Pending: 2},
			},
			// Injected so a loaded host cannot turn the stagger into a defer.
			Pressure: pressure.RobotPressure{Overall: pressure.LevelNormal.String()},
			// Injected so the builder never asks the host's tmux server about
			// a session named "proj".
			PaneHealth: []coordinator.DispatchPaneHealth{
				{PaneIndex: 1, AgentType: "cc", Healthy: true},
				{PaneIndex: 2, AgentType: "cod", Healthy: true},
			},
		},
	}, "proj", []tmux.Pane{
		{Index: 1, Type: tmux.AgentClaude},
		{Index: 2, Type: tmux.AgentCodex},
	})

	if got == nil {
		t.Fatal("buildDispatchPacingDecision returned nil, want decision")
	}
	// Every input was injected, so nothing was read or reported missing.
	if len(got.MissingSources) != 0 || got.UnhealthyCount != 0 {
		t.Fatalf("injected signals were not used: missing=%v unhealthy=%d", got.MissingSources, got.UnhealthyCount)
	}
	if strings.Compare(got.Session, "proj") != 0 {
		t.Fatalf("Session = %q, want proj", got.Session)
	}
	if got.RequestedTargets < 2 || got.RequestedTargets > 2 {
		t.Fatalf("RequestedTargets = %d, want 2", got.RequestedTargets)
	}
	if strings.Compare(string(got.Decision), string(coordinator.DispatchPacingStagger)) != 0 {
		t.Fatalf("Decision = %s, want stagger; reasons=%v", got.Decision, got.ReasonCodes)
	}
	if !sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonAckPending) ||
		!sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonMixedAgents) {
		t.Fatalf("ReasonCodes = %v, want pending ack and mixed agents", got.ReasonCodes)
	}
}

// NTM has no time-to-first-ack collector, so send names ack latency as
// unmeasured. That is not evidence that Agent Mail is down, and the decision
// must not say so. The wire values are pinned literally: they are the robot
// contract.
func TestBuildDispatchPacingDecisionNamesUnmeasuredAckLatency(t *testing.T) {
	t.Parallel()

	got := buildDispatchPacingDecision(t.Context(), SendOptions{
		DispatchPacingInput: &coordinator.DispatchPacingInput{
			Pressure:   pressure.RobotPressure{Overall: pressure.LevelNormal.String()},
			PaneHealth: []coordinator.DispatchPaneHealth{{PaneIndex: 1, AgentType: "cc", Healthy: true}},
		},
	}, "proj", []tmux.Pane{{Index: 1, Type: tmux.AgentClaude}})

	if got == nil {
		t.Fatal("buildDispatchPacingDecision returned nil, want decision")
	}
	if !slices.Equal(got.MissingSources, []string{"ack_latency"}) {
		t.Fatalf("MissingSources = %v, want exactly [ack_latency]", got.MissingSources)
	}
	if !slices.Equal(got.ReasonCodes, []coordinator.DispatchPacingReasonCode{"dispatch.ack_latency.unmeasured"}) {
		t.Fatalf("ReasonCodes = %v, want exactly [dispatch.ack_latency.unmeasured] (no dispatch.mail.missing)", got.ReasonCodes)
	}
	if got.Decision != coordinator.DispatchPacingSendNow || got.StaggerMS != 0 {
		t.Fatalf("decision = %s (stagger %dms), want send_now: an unmeasured input is advisory", got.Decision, got.StaggerMS)
	}
}

// fixedPressureProvider replaces only the /proc probe. The governor, its
// classification, the send command and the pacing reducer are production.
type fixedPressureProvider struct{ readings []pressure.Reading }

func (fixedPressureProvider) Name() string { return "fixed" }

func (p fixedPressureProvider) Read(context.Context) ([]pressure.Reading, error) {
	return p.readings, nil
}

// TestSendPaceDispatchReadsLivePressureAndPaneHealth runs `ntm send
// --pace-dispatch --dry-run` through the cobra command against a real tmux
// session holding a live agent pane and a dead one (bd-s0yuv). Pane health
// comes from the session health check; host pressure comes from the pressure
// governor fed a fixed reading, because macOS has no /proc and a real host's
// load cannot be dialled to "high" on demand.
func TestSendPaceDispatchReadsLivePressureAndPaneHealth(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	tmpDir := t.TempDir()
	oldCfg, oldJSON, oldProviders := cfg, jsonOutput, dispatchPacingPressureProviders
	t.Cleanup(func() {
		cfg, jsonOutput, dispatchPacingPressureProviders = oldCfg, oldJSON, oldProviders
	})
	cfg = newTmuxIntegrationTestConfig(tmpDir)
	cfg.Checkpoints.Enabled = false
	jsonOutput = true

	session := fmt.Sprintf("ntm-test-pace-dispatch-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, tmpDir); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })

	newAgentPane := func(title, verb, target, command string) string {
		t.Helper()
		id, err := tmux.DefaultClient.Run(verb, "-d", "-t", target, "-c", tmpDir, "-P", "-F", "#{pane_id}", command)
		if err != nil {
			t.Fatalf("%s %q: %v", verb, command, err)
		}
		id = strings.TrimSpace(id)
		if err := tmux.SetPaneTitle(id, session+title); err != nil {
			t.Fatalf("SetPaneTitle: %v", err)
		}
		return id
	}
	live := newAgentPane("__cc_1", "new-window", session, "cat")
	// remain-on-exit is on the window before the dead pane is split into it.
	// Set afterwards, the command can exit and tmux remove the pane first; an
	// instantly exiting command makes any regression of that order fail
	// every run instead of only on a loaded host.
	if err := tmux.DefaultClient.RunSilent("set-option", "-w", "-t", tmux.SessionOptionTarget(session), "remain-on-exit", "on"); err != nil {
		t.Fatalf("remain-on-exit: %v", err)
	}
	dead := newAgentPane("__cod_1", "split-window", tmux.SessionOptionTarget(session), "exit 0")
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err := tmux.DefaultClient.Run("display-message", "-p", "-t", dead, "#{pane_dead}")
		if err == nil && strings.TrimSpace(out) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane %s never died (pane_dead=%q, err=%v)", dead, out, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	paceDispatch := func(t *testing.T, readings []pressure.Reading) coordinator.DispatchPacingDecision {
		t.Helper()
		dispatchPacingPressureProviders = func() []pressure.Provider {
			return []pressure.Provider{fixedPressureProvider{readings: readings}}
		}
		cmd := newSendCmd()
		cmd.SetContext(t.Context())
		cmd.SetArgs([]string{session, "--pace-dispatch", "--dry-run", "--no-hooks", "--no-cass-check",
			"--panes=" + live + "," + dead, "pacing proof"})

		oldStdout := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = w
		runErr := cmd.Execute()
		_ = w.Close()
		os.Stdout = oldStdout
		out, readErr := io.ReadAll(r)
		_ = r.Close()
		if runErr != nil || readErr != nil {
			t.Fatalf("send --pace-dispatch: %v / %v (stdout=%q)", runErr, readErr, out)
		}
		var result SendDryRunResult
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("parse dry-run JSON: %v (stdout=%q)", err, out)
		}
		if result.DispatchPacing == nil {
			t.Fatalf("--pace-dispatch produced no dispatch_pacing: %s", out)
		}
		return *result.DispatchPacing
	}

	t.Run("high host pressure and a dead target", func(t *testing.T) {
		got := paceDispatch(t, []pressure.Reading{{Source: pressure.SourceCPU, Value: 0.85, Unit: "ratio"}})
		if got.PressureLevel != pressure.LevelHigh.String() || !sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonPressureHigh) {
			t.Fatalf("pressure not read: level=%q reasons=%v", got.PressureLevel, got.ReasonCodes)
		}
		if got.UnhealthyCount != 1 || !sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonUnhealthyPane) {
			t.Fatalf("pane health not read: unhealthy=%d reasons=%v", got.UnhealthyCount, got.ReasonCodes)
		}
		if got.Decision != coordinator.DispatchPacingStagger || got.StaggerMS < coordinator.DefaultDispatchPacingThresholds().PressureStaggerMS {
			t.Fatalf("decision = %s (stagger %dms), want pressure stagger", got.Decision, got.StaggerMS)
		}
		// Ack latency is unmeasured (reported, not read as zero); Agent Mail
		// was never consulted, so it is not reported missing.
		if strings.Join(got.MissingSources, ",") != "ack_latency" ||
			!sendPacingHasReason(got.ReasonCodes, "dispatch.ack_latency.unmeasured") ||
			sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonMailMissing) {
			t.Fatalf("ack latency must be reported unmeasured, not as zero or as an Agent Mail outage: missing=%v reasons=%v", got.MissingSources, got.ReasonCodes)
		}
	})

	t.Run("critical host pressure defers", func(t *testing.T) {
		got := paceDispatch(t, []pressure.Reading{{Source: pressure.SourceMemory, Value: 0.95, Unit: "ratio"}})
		if got.Decision != coordinator.DispatchPacingDefer || !sendPacingHasReason(got.ReasonCodes, coordinator.DispatchPacingReasonPressureCrit) {
			t.Fatalf("decision = %s reasons=%v, want defer on critical pressure", got.Decision, got.ReasonCodes)
		}
	})

	t.Run("unmeasured pressure is missing, not low", func(t *testing.T) {
		got := paceDispatch(t, nil)
		if got.PressureLevel != "unknown" || !slices.Contains(got.MissingSources, dispatchPacingSourcePressure) {
			t.Fatalf("pressure level=%q missing=%v, want unknown and named missing", got.PressureLevel, got.MissingSources)
		}
	})
}

func TestSendPacingJSONOmittedByDefault(t *testing.T) {
	t.Parallel()

	payloads := []any{
		SendResult{Success: true, Session: "proj", Targets: []string{"1"}, Delivered: 1},
		SendDryRunResult{Success: true, DryRun: true, Session: "proj", WouldSend: []SendDryRunEntry{}},
	}
	for _, payload := range payloads {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("Marshal(%T): %v", payload, err)
		}
		if strings.Contains(string(data), "dispatch_pacing") {
			t.Fatalf("JSON = %s, want dispatch_pacing omitted", data)
		}
	}
}

func TestSendPacingJSONEmitsDecisionWhenSet(t *testing.T) {
	t.Parallel()

	decision := coordinator.EvaluateDispatchPacing(coordinator.DispatchPacingInput{
		Session:          "proj",
		RequestedTargets: 2,
	})
	payloads := []any{
		SendResult{Success: true, Session: "proj", Targets: []string{"1", "2"}, Delivered: 2, DispatchPacing: &decision},
		SendDryRunResult{Success: true, DryRun: true, Session: "proj", WouldSend: []SendDryRunEntry{}, DispatchPacing: &decision},
	}
	for _, payload := range payloads {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("Marshal(%T): %v", payload, err)
		}
		if !strings.Contains(string(data), "dispatch_pacing") ||
			!strings.Contains(string(data), coordinator.DispatchPacingSchemaVersion) {
			t.Fatalf("JSON = %s, want dispatch pacing schema", data)
		}
	}
}

func sendPacingHasReason(reasons []coordinator.DispatchPacingReasonCode, want coordinator.DispatchPacingReasonCode) bool {
	for _, reason := range reasons {
		if strings.Compare(string(reason), string(want)) == 0 {
			return true
		}
	}
	return false
}

func TestIsInterruptibleAgentPane_MultiHarness(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		paneType tmux.AgentType
		want     bool
	}{
		{tmux.AgentClaude, true},
		{tmux.AgentCodex, true},
		{tmux.AgentGemini, true},
		{tmux.AgentAntigravity, true},
		{tmux.AgentType("antigravity"), true},
		{tmux.AgentGrok, true},
		{tmux.AgentType("grok-build"), true},
		{tmux.AgentOmp, true},
		{tmux.AgentType("oh-my-pi"), true},
		{tmux.AgentPi, true},
		{tmux.AgentType("pi-agent"), true},
		{tmux.AgentType("pi_agent"), true},
		{tmux.AgentOpencode, true},
		{tmux.AgentType("opencode"), true},
		{tmux.AgentCursor, true},
		{tmux.AgentWindsurf, true},
		{tmux.AgentAider, true},
		{tmux.AgentOllama, true},
		{tmux.AgentUser, false},
		{tmux.AgentUnknown, false},
		{tmux.AgentType("shell"), false},
	} {
		got := isInterruptibleAgentPane(tmux.Pane{Type: tc.paneType})
		if got != tc.want {
			t.Errorf("isInterruptibleAgentPane(%q) = %v, want %v", tc.paneType, got, tc.want)
		}
	}
}
