package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// TestSendOutputSchemaStability ensures SendOutput structure remains stable
// Covers: ntm-qce2 - Test robot-send with target filtering and tracking
func TestSendOutputSchemaStability(t *testing.T) {
	// Test schema consistency across multiple calls
	output1 := SendOutput{
		RobotResponse:  NewRobotResponse(true),
		Session:        "test-session",
		SentAt:         time.Now().UTC(),
		Blocked:        false,
		Redaction:      RedactionSummary{Mode: "off", Findings: 0, Action: "off"},
		Warnings:       []string{},
		Targets:        []string{"0", "1", "2"},
		Successful:     []string{"0", "1"},
		Failed:         []SendError{{Pane: "2", Error: "test error"}},
		MessagePreview: "test message",
		DryRun:         false,
		WouldSendTo:    []string{},
	}

	// Serialize and deserialize to check schema stability
	data1, err := json.Marshal(output1)
	if err != nil {
		t.Fatalf("Failed to marshal SendOutput: %v", err)
	}

	var unmarshaled1 SendOutput
	if err := json.Unmarshal(data1, &unmarshaled1); err != nil {
		t.Fatalf("Failed to unmarshal SendOutput: %v", err)
	}

	// Check that required fields are present
	requiredFields := []string{
		"success", "timestamp", "session", "sent_at",
		"blocked", "redaction", "warnings",
		"targets", "successful", "failed", "message_preview",
	}

	var jsonMap map[string]interface{}
	if err := json.Unmarshal(data1, &jsonMap); err != nil {
		t.Fatalf("Failed to unmarshal to map: %v", err)
	}

	for _, field := range requiredFields {
		if _, exists := jsonMap[field]; !exists {
			t.Errorf("Required field %q missing from JSON output", field)
		}
	}

	// Check that arrays are never null
	arrayFields := []string{"warnings", "targets", "successful", "failed"}
	for _, field := range arrayFields {
		value, exists := jsonMap[field]
		if !exists {
			t.Errorf("Array field %q missing from JSON", field)
			continue
		}
		if value == nil {
			t.Errorf("Array field %q should be [] not null", field)
		}
	}
}

func TestVerifySendRenderEvidenceDistinguishesRenderedUnchangedAndUnavailable(t *testing.T) {
	panes := []tmux.Pane{{ID: "%1"}, {ID: "%2"}, {ID: "%3"}}
	keys := []string{"0", "1", "2"}
	baselines := map[string]sendRenderBaseline{
		"0": {output: "before"},
		"1": {output: "same"},
		"2": {err: errors.New("pane no longer exists")},
	}
	postCapture := func(pane tmux.Pane) (string, error) {
		switch pane.ID {
		case "%1":
			return "after", nil
		case "%2":
			return "same", nil
		default:
			return "", errors.New("capture failed")
		}
	}

	evidence := verifySendRenderEvidenceWith(panes, keys, []string{"0", "1", "2"}, baselines, postCapture, sendRenderSettle{polls: 3})
	if len(evidence) != 3 {
		t.Fatalf("evidence length = %d, want 3", len(evidence))
	}
	if !evidence[0].DeliveredAndRendered || !evidence[0].RenderChanged {
		t.Fatalf("rendered evidence = %+v, want delivered and changed", evidence[0])
	}
	if evidence[1].DeliveredAndRendered || evidence[1].RenderChanged {
		t.Fatalf("unchanged evidence = %+v, must not be treated as rendered", evidence[1])
	}
	if evidence[2].DeliveredAndRendered || evidence[2].CaptureError == "" || evidence[2].BaselineAvailable || evidence[2].RenderAvailable {
		t.Fatalf("unavailable evidence = %+v, must expose failed capture", evidence[2])
	}
	if sendRenderEvidenceComplete(evidence) {
		t.Fatal("mixed evidence must not count as complete")
	}
}

// TestVerifySendRenderEvidencePollsForLateComposerRedraw is the GH #332
// regression: a stage-only send (--enter=false) returns the moment the keys are
// written, and Claude Code redraws its composer a few ms later. A single
// post-send capture matched the baseline and reported a landed paste as
// failed; the verifier must keep re-capturing within its bounded window.
func TestVerifySendRenderEvidencePollsForLateComposerRedraw(t *testing.T) {
	panes := []tmux.Pane{{ID: "%1"}, {ID: "%2"}, {ID: "%3"}}
	keys := []string{"0", "1", "2"}
	composer := "❯ \n──────\n  ? for shortcuts"
	baselines := map[string]sendRenderBaseline{
		"0": {output: composer},
		"1": {output: composer},
		"2": {output: composer},
	}
	captures := map[string]int{}
	postCapture := func(pane tmux.Pane) (string, error) {
		captures[pane.ID]++
		switch pane.ID {
		case "%1":
			// Composer redraws with the payload on the third look.
			if captures[pane.ID] >= 3 {
				return "❯ probe\n──────\n  ? for shortcuts", nil
			}
			return composer, nil
		default:
			// %2 never renders; %3 was not delivered.
			return composer, nil
		}
	}
	var slept []time.Duration
	settle := sendRenderSettle{polls: 5, interval: 50 * time.Millisecond, sleep: func(d time.Duration) { slept = append(slept, d) }}

	evidence := verifySendRenderEvidenceWith(panes, keys, []string{"0", "1"}, baselines, postCapture, settle)
	if len(evidence) != 3 {
		t.Fatalf("evidence length = %d, want 3", len(evidence))
	}
	if !evidence[0].DeliveredAndRendered || !evidence[0].RenderChanged {
		t.Fatalf("late-redraw evidence = %+v, want delivered and rendered", evidence[0])
	}
	if captures["%1"] != 3 {
		t.Fatalf("pane %%1 captured %d times, want polling to stop once the render changed (3)", captures["%1"])
	}
	if evidence[1].DeliveredAndRendered || evidence[1].RenderChanged || !evidence[1].RenderAvailable {
		t.Fatalf("never-rendered evidence = %+v, want available but unchanged", evidence[1])
	}
	if captures["%2"] != 1+settle.polls {
		t.Fatalf("pane %%2 captured %d times, want the full bounded window (%d)", captures["%2"], 1+settle.polls)
	}
	if evidence[2].Delivered || evidence[2].DeliveredAndRendered {
		t.Fatalf("undelivered evidence = %+v, must not count as rendered", evidence[2])
	}
	if captures["%3"] != 1 {
		t.Fatalf("undelivered pane captured %d times, want a single look (no polling)", captures["%3"])
	}
	if len(slept) != settle.polls {
		t.Fatalf("slept %d times, want %d (bounded window)", len(slept), settle.polls)
	}
	if sendRenderEvidenceComplete(evidence) {
		t.Fatal("evidence with an unrendered delivered pane must not count as complete")
	}
	if !sendRenderEvidenceComplete(evidence[:1]) {
		t.Fatal("late-rendered pane alone must count as complete")
	}
}

func TestSendOutputRenderEvidenceJSON(t *testing.T) {
	output := SendOutput{
		RobotResponse: NewRobotResponse(false),
		Session:       "test-session",
		SentAt:        time.Now().UTC(),
		Targets:       []string{"0"},
		Successful:    []string{"0"},
		Failed:        []SendError{},
		Warnings:      []string{},
		RenderEvidence: []SendRenderEvidence{{
			Pane:                 "0",
			Delivered:            true,
			DeliveredAndRendered: false,
			BaselineAvailable:    true,
			RenderAvailable:      false,
			CaptureError:         "post-send capture unavailable: pane exited",
		}},
	}

	encoded, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("marshal SendOutput: %v", err)
	}
	var decoded struct {
		RenderEvidence []SendRenderEvidence `json:"render_evidence"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal SendOutput: %v", err)
	}
	if len(decoded.RenderEvidence) != 1 || decoded.RenderEvidence[0].DeliveredAndRendered || decoded.RenderEvidence[0].CaptureError == "" {
		t.Fatalf("render evidence = %+v, want unavailable non-success evidence", decoded.RenderEvidence)
	}
}

func TestRobotSendVerifyRenderRealTmux(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	session := "ntm-send-render"
	if err := tmux.CreateSession(session, ""); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() {
		if err := tmux.DefaultClient.KillSession(session); err != nil {
			t.Errorf("kill tmux session: %v", err)
		}
	})

	panes, err := tmux.GetPanes(session)
	if err != nil {
		t.Fatalf("get tmux panes: %v", err)
	}
	if len(panes) != 1 {
		t.Fatalf("pane count = %d, want one newly-created pane", len(panes))
	}

	marker := "NTM_RENDER_EVIDENCE"
	output, err := GetSend(SendOptions{
		Session:      session,
		Message:      "printf 'NTM_RENDER_EVIDENCE\\n'",
		Pane:         panes[0].ID,
		VerifyRender: true,
	})
	if err != nil {
		t.Fatalf("GetSend: %v", err)
	}
	if !output.Success {
		t.Fatalf("verify-render send failed: %+v", output)
	}
	if len(output.RenderEvidence) != 1 {
		t.Fatalf("render evidence count = %d, want 1: %+v", len(output.RenderEvidence), output)
	}
	evidence := output.RenderEvidence[0]
	if !evidence.DeliveredAndRendered || !evidence.BaselineAvailable || !evidence.RenderAvailable || !evidence.RenderChanged {
		t.Fatalf("render evidence = %+v, want complete rendered delivery", evidence)
	}

	captured, err := tmux.CapturePaneVisible(panes[0].ID)
	if err != nil {
		t.Fatalf("capture rendered pane: %v", err)
	}
	if !strings.Contains(captured, marker) {
		t.Fatalf("rendered pane output missing marker %q: %q", marker, captured)
	}
}

// TestSendOutputDeterministicOrdering ensures consistent field ordering
func TestSendOutputDeterministicOrdering(t *testing.T) {
	output := SendOutput{
		RobotResponse:  NewRobotResponse(true),
		Session:        "test-session",
		SentAt:         time.Now().UTC(),
		Blocked:        false,
		Redaction:      RedactionSummary{Mode: "off", Findings: 0, Action: "off"},
		Warnings:       []string{},
		Targets:        []string{"2", "0", "1"}, // Intentionally unordered
		Successful:     []string{"1", "0"},      // Intentionally unordered
		Failed:         []SendError{{Pane: "2", Error: "error"}},
		MessagePreview: "test message",
	}

	// Serialize multiple times and ensure consistent ordering
	var outputs []string
	for i := 0; i < 5; i++ {
		data, err := json.Marshal(output)
		if err != nil {
			t.Fatalf("Iteration %d: Failed to marshal: %v", i, err)
		}
		outputs = append(outputs, string(data))
	}

	// All serializations should be identical
	firstOutput := outputs[0]
	for i, otherOutput := range outputs[1:] {
		if otherOutput != firstOutput {
			t.Errorf("Iteration %d produced different JSON output", i+1)
		}
	}

	// Check that arrays maintain their order in JSON
	var jsonMap map[string]interface{}
	if err := json.Unmarshal([]byte(firstOutput), &jsonMap); err != nil {
		t.Fatalf("Failed to unmarshal: %v", err)
	}

	targets, _ := jsonMap["targets"].([]interface{})
	successful, _ := jsonMap["successful"].([]interface{})

	// Verify arrays preserved their order
	expectedTargets := []string{"2", "0", "1"}
	expectedSuccessful := []string{"1", "0"}

	for i, target := range targets {
		if target != expectedTargets[i] {
			t.Errorf("Targets array order changed: expected %q at position %d, got %q", expectedTargets[i], i, target)
		}
	}

	for i, success := range successful {
		if success != expectedSuccessful[i] {
			t.Errorf("Successful array order changed: expected %q at position %d, got %q", expectedSuccessful[i], i, success)
		}
	}
}

func TestApplySendMessageRedaction_WarnMode(t *testing.T) {
	input := "prefix password=hunter2hunter2 suffix\n"
	msgToSend, preview, summary, warnings, blocked := applySendMessageRedaction(input, redaction.Config{Mode: redaction.ModeWarn})
	if blocked {
		t.Fatalf("expected blocked=false")
	}
	if msgToSend != input {
		t.Fatalf("expected msgToSend to be unchanged in warn mode")
	}
	if len(warnings) == 0 {
		t.Fatalf("expected warnings in warn mode")
	}
	if summary.Action != "warn" {
		t.Fatalf("expected action=warn, got %q", summary.Action)
	}
	if summary.Findings == 0 {
		t.Fatalf("expected findings > 0")
	}
	if !strings.Contains(preview, "hunter2hunter2") {
		t.Fatalf("expected preview to include the original content in warn mode, got %q", preview)
	}
}

func TestApplySendMessageRedaction_RedactMode(t *testing.T) {
	input := "prefix password=hunter2hunter2 suffix\n"
	msgToSend, preview, summary, warnings, blocked := applySendMessageRedaction(input, redaction.Config{Mode: redaction.ModeRedact})
	if blocked {
		t.Fatalf("expected blocked=false")
	}
	if strings.Contains(msgToSend, "hunter2hunter2") {
		t.Fatalf("expected msgToSend to be redacted, got %q", msgToSend)
	}
	if !strings.Contains(msgToSend, "[REDACTED:PASSWORD:") {
		t.Fatalf("expected msgToSend to contain password placeholder, got %q", msgToSend)
	}
	if summary.Action != "redact" {
		t.Fatalf("expected action=redact, got %q", summary.Action)
	}
	if len(warnings) == 0 {
		t.Fatalf("expected warnings in redact mode")
	}
	if strings.Contains(preview, "hunter2hunter2") {
		t.Fatalf("expected preview to be redacted, got %q", preview)
	}
}

func TestApplySendMessageRedaction_BlockMode(t *testing.T) {
	input := "prefix password=hunter2hunter2 suffix\n"
	msgToSend, preview, summary, warnings, blocked := applySendMessageRedaction(input, redaction.Config{Mode: redaction.ModeBlock})
	if !blocked {
		t.Fatalf("expected blocked=true")
	}
	if msgToSend != "" {
		t.Fatalf("expected msgToSend to be empty when blocked, got %q", msgToSend)
	}
	if summary.Action != "block" {
		t.Fatalf("expected action=block, got %q", summary.Action)
	}
	if len(warnings) == 0 {
		t.Fatalf("expected warnings in block mode")
	}
	if strings.Contains(preview, "hunter2hunter2") {
		t.Fatalf("expected preview to be redacted in block mode, got %q", preview)
	}
	if !strings.Contains(preview, "[REDACTED:PASSWORD:") {
		t.Fatalf("expected preview to include placeholder in block mode, got %q", preview)
	}
}

func TestNormalizeActuationTrace_Defaults(t *testing.T) {
	trace := normalizeActuationTrace("", "", "")
	if trace.RequestID == "" {
		t.Fatal("RequestID should be populated")
	}
	if trace.CorrelationID == "" {
		t.Fatal("CorrelationID should be populated")
	}
	if trace.RequestID != trace.CorrelationID {
		t.Fatalf("expected generated request/correlation IDs to align, got request=%q correlation=%q", trace.RequestID, trace.CorrelationID)
	}
}

func TestNormalizeActuationTrace_UsesProvidedRequestID(t *testing.T) {
	trace := normalizeActuationTrace("req-abc", "", "idem-xyz")
	if trace.RequestID != "req-abc" {
		t.Fatalf("RequestID = %q, want req-abc", trace.RequestID)
	}
	if trace.CorrelationID != "req-abc" {
		t.Fatalf("CorrelationID = %q, want req-abc", trace.CorrelationID)
	}
	if trace.IdempotencyKey != "idem-xyz" {
		t.Fatalf("IdempotencyKey = %q, want idem-xyz", trace.IdempotencyKey)
	}
}

func TestGetSend_PublishesActuationOutcomeOnSessionNotFound(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	output, err := GetSend(SendOptions{
		Session:   "missing-session-for-actuation-send",
		Message:   "hello",
		RequestID: "req-send-missing",
	})
	if err != nil {
		t.Fatalf("GetSend returned error: %v", err)
	}
	if output.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("ErrorCode = %q, want %q", output.ErrorCode, ErrCodeSessionNotFound)
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 attention event, got %d", len(events))
	}
	if events[0].Category != EventCategoryActuation {
		t.Fatalf("Category = %q, want %q", events[0].Category, EventCategoryActuation)
	}
	if events[0].Type != EventTypeActuationOutcome {
		t.Fatalf("Type = %q, want %q", events[0].Type, EventTypeActuationOutcome)
	}
	if events[0].ReasonCode != "actuation_session_not_found" {
		t.Fatalf("ReasonCode = %q, want actuation_session_not_found", events[0].ReasonCode)
	}
	if got := events[0].Details["request_id"]; got != "req-send-missing" {
		t.Fatalf("request_id = %#v, want req-send-missing", got)
	}
}

func TestGetSendAndAck_PublishesActuationOutcomeOnSessionNotFound(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	output, err := GetSendAndAck(SendAndAckOptions{
		SendOptions: SendOptions{
			Session:   "missing-session-for-actuation-send-ack",
			Message:   "hello",
			RequestID: "req-send-ack-missing",
		},
	})
	if err != nil {
		t.Fatalf("GetSendAndAck returned error: %v", err)
	}
	if output.Send.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("Send.ErrorCode = %q, want %q", output.Send.ErrorCode, ErrCodeSessionNotFound)
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 attention event, got %d", len(events))
	}
	if events[0].Category != EventCategoryActuation {
		t.Fatalf("Category = %q, want %q", events[0].Category, EventCategoryActuation)
	}
	if events[0].Type != EventTypeActuationOutcome {
		t.Fatalf("Type = %q, want %q", events[0].Type, EventTypeActuationOutcome)
	}
	if events[0].ReasonCode != "actuation_session_not_found" {
		t.Fatalf("ReasonCode = %q, want actuation_session_not_found", events[0].ReasonCode)
	}
	if got := events[0].Details["request_id"]; got != "req-send-ack-missing" {
		t.Fatalf("request_id = %#v, want req-send-ack-missing", got)
	}
}

func TestGetInterrupt_PublishesActuationOutcomeOnSessionNotFound(t *testing.T) {
	feed := newTestAttentionFeed(t)
	oldFeed := GetAttentionFeed()
	SetAttentionFeed(feed)
	defer SetAttentionFeed(oldFeed)

	output, err := GetInterrupt(InterruptOptions{
		Session:   "missing-session-for-actuation-interrupt",
		RequestID: "req-interrupt-missing",
	})
	if err != nil {
		t.Fatalf("GetInterrupt returned error: %v", err)
	}
	if output.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("ErrorCode = %q, want %q", output.ErrorCode, ErrCodeSessionNotFound)
	}

	events, _, err := feed.Replay(0, 10)
	if err != nil {
		t.Fatalf("Replay returned error: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 attention event, got %d", len(events))
	}
	if events[0].Category != EventCategoryActuation {
		t.Fatalf("Category = %q, want %q", events[0].Category, EventCategoryActuation)
	}
	if events[0].Type != EventTypeActuationOutcome {
		t.Fatalf("Type = %q, want %q", events[0].Type, EventTypeActuationOutcome)
	}
	if events[0].ReasonCode != "actuation_session_not_found" {
		t.Fatalf("ReasonCode = %q, want actuation_session_not_found", events[0].ReasonCode)
	}
	if got := events[0].Details["request_id"]; got != "req-interrupt-missing" {
		t.Fatalf("request_id = %#v, want req-interrupt-missing", got)
	}
}

func TestInterruptPaneAgentTypePrefersParsedPaneType(t *testing.T) {
	pane := tmux.Pane{
		Title: "operator-notes",
		Type:  tmux.AgentCodex,
	}

	if got := interruptPaneAgentType(pane); got != "codex" {
		t.Fatalf("interruptPaneAgentType() = %q, want codex", got)
	}
}

func TestPaneAgentTypePrefersParsedPaneType(t *testing.T) {
	pane := tmux.Pane{
		Title: "operator-notes",
		Type:  tmux.AgentClaude,
	}

	if got := paneAgentType(pane); got != "claude" {
		t.Fatalf("paneAgentType() = %q, want claude", got)
	}
}

func TestSelectSendTargetsUsesParsedPaneTypeAndAliases(t *testing.T) {
	panes := []tmux.Pane{
		{Index: 0, ID: "%0", Title: "shell", Type: tmux.AgentUser},
		{Index: 1, ID: "%1", Title: "scratch", Type: tmux.AgentClaude},
		{Index: 2, ID: "%2", Title: "codex notes", Type: tmux.AgentCodex},
		{Index: 3, ID: "%3", Title: "claude_notes", Type: tmux.AgentUser},
	}

	targets, keys, err := selectSendTargets(panes, SendOptions{
		AgentTypes: []string{"cc", "cod"},
	}, map[string]bool{})
	if err != nil {
		t.Fatalf("selectSendTargets() error: %v", err)
	}

	if len(targets) != 2 {
		t.Fatalf("selectSendTargets() returned %d panes, want 2", len(targets))
	}
	if targets[0].ID != "%1" || targets[1].ID != "%2" {
		t.Fatalf("selectSendTargets() targets = [%s %s], want [%%1 %%2]", targets[0].ID, targets[1].ID)
	}
	if !reflect.DeepEqual(keys, []string{"1", "2"}) {
		t.Fatalf("selectSendTargets() keys = %v, want [1 2]", keys)
	}
}

// TestSelectSendTargetsWindowAware covers the #172 fix: on a multi-window /
// window-per-agent layout a bare --panes index selects the agent in that WINDOW
// (no broadcast, no no-op), and keys are the round-trippable "window.pane"
// address. Single-window behavior keeps the bare-index key.
func TestSelectSendTargetsWindowAware(t *testing.T) {
	// Window-per-agent layout: three windows, each a single pane at index 0.
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentUser, Title: "operator"},
		{ID: "%2", Index: 0, WindowIndex: 1, Type: tmux.AgentClaude, Title: "s__cc_1"},
		{ID: "%3", Index: 0, WindowIndex: 2, Type: tmux.AgentCodex, Title: "s__cod_1"},
	}

	// --panes=2 targets exactly the agent in window 2 (was: no-op).
	targets, keys, err := selectSendTargets(panes, SendOptions{Panes: []string{"2"}}, map[string]bool{})
	if err != nil {
		t.Fatalf("--panes=2 error: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "%3" {
		t.Fatalf("--panes=2 targets = %v, want single %%3", targets)
	}
	if !reflect.DeepEqual(keys, []string{"2.0"}) {
		t.Fatalf("--panes=2 keys = %v, want [2.0]", keys)
	}

	// --panes=1 targets exactly window 1 (was: broadcast to every window).
	targets, _, err = selectSendTargets(panes, SendOptions{Panes: []string{"1"}}, map[string]bool{})
	if err != nil {
		t.Fatalf("--panes=1 error: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "%2" {
		t.Fatalf("--panes=1 targets = %v, want single %%2 (no broadcast)", targets)
	}

	// Explicit window.pane and %N addresses resolve precisely.
	targets, _, err = selectSendTargets(panes, SendOptions{Panes: []string{"2.0"}}, map[string]bool{})
	if err != nil {
		t.Fatalf("--panes=2.0 error: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "%3" {
		t.Fatalf("--panes=2.0 targets = %v, want %%3", targets)
	}
	targets, _, err = selectSendTargets(panes, SendOptions{Panes: []string{"%2"}}, map[string]bool{})
	if err != nil {
		t.Fatalf("--panes=%%2 error: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "%2" {
		t.Fatalf("--panes=%%2 targets = %v, want %%2", targets)
	}
}

func TestSelectSendTargetsRejectsInvalidAndMissingSelectors(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentClaude},
		{ID: "%2", Index: 0, WindowIndex: 1, Type: tmux.AgentCodex},
	}

	for _, selectors := range [][]string{{"1.x"}, {"9.0"}, {"1", "9.0"}} {
		if _, _, err := selectSendTargets(panes, SendOptions{Panes: selectors}, map[string]bool{}); err == nil {
			t.Fatalf("selectSendTargets(%v) succeeded, want error", selectors)
		}
	}
}

func TestSelectSendTargetsRejectsNoMatchingTargets(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", WindowIndex: 0, Index: 0, Type: tmux.AgentUser},
		{ID: "%2", WindowIndex: 0, Index: 1, Type: tmux.AgentCodex},
	}
	tests := []struct {
		name    string
		opts    SendOptions
		exclude map[string]bool
	}{
		{name: "unmatched agent type", opts: SendOptions{AgentTypes: []string{"aider"}}, exclude: map[string]bool{}},
		{name: "selected pane excluded", opts: SendOptions{Panes: []string{"1"}}, exclude: map[string]bool{"1": true}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			targets, keys, err := selectSendTargets(panes, test.opts, test.exclude)
			if err == nil {
				t.Fatalf("selectSendTargets() = targets %v keys %v, want no-target error", targets, keys)
			}
			var dispatchErr *dispatchsvc.Error
			if !errors.As(err, &dispatchErr) || dispatchErr.Code != dispatchsvc.ErrNoTargets {
				t.Fatalf("selectSendTargets() error = %T %v, want dispatch no-target error", err, err)
			}
		})
	}
}

func TestSelectSendTargetsDeduplicatesAliasesAndSortsTopology(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%3", Index: 0, WindowIndex: 2, Type: tmux.AgentCodex},
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentClaude},
		{ID: "%2", Index: 0, WindowIndex: 1, Type: tmux.AgentClaude},
	}
	targets, keys, err := selectSendTargets(panes, SendOptions{Panes: []string{"2.0", "%3", "0.0"}}, map[string]bool{})
	if err != nil {
		t.Fatalf("selectSendTargets() error: %v", err)
	}
	if got := []string{targets[0].ID, targets[1].ID}; !reflect.DeepEqual(got, []string{"%1", "%3"}) {
		t.Fatalf("target order = %v, want [%%1 %%3]", got)
	}
	if !reflect.DeepEqual(keys, []string{"0.0", "2.0"}) {
		t.Fatalf("keys = %v, want [0.0 2.0]", keys)
	}
}

func TestSelectSendTargetsSingularPaneRequiresOnePhysicalPane(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentUser},
		{ID: "%2", Index: 0, WindowIndex: 1, Type: tmux.AgentClaude},
		{ID: "%3", Index: 1, WindowIndex: 1, Type: tmux.AgentCodex},
	}
	for _, tc := range []struct {
		name string
		pane string
		want string
	}{
		{name: "tmux id shell-significant selector", pane: "%3", want: "%3"},
		{name: "canonical window pane", pane: "1.1", want: "%3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, keys, err := selectSendTargets(panes, SendOptions{Pane: tc.pane}, map[string]bool{})
			if err != nil {
				t.Fatal(err)
			}
			if len(targets) != 1 || targets[0].ID != tc.want || !reflect.DeepEqual(keys, []string{"1.1"}) {
				t.Fatalf("targets=%+v keys=%v", targets, keys)
			}
		})
	}

	_, _, err := selectSendTargets(panes, SendOptions{Pane: "1"}, map[string]bool{})
	var selectorErr *tmux.PaneSelectorError
	if !errors.As(err, &selectorErr) || selectorErr.Kind != tmux.PaneSelectorAmbiguous {
		t.Fatalf("bare-window ambiguity = %T %v", err, err)
	}
	_, _, err = selectSendTargets(panes, SendOptions{Pane: "9.9"}, map[string]bool{})
	if !errors.As(err, &selectorErr) || selectorErr.Kind != tmux.PaneSelectorNotFound {
		t.Fatalf("not-found error = %T %v", err, err)
	}
	_, _, err = selectSendTargets(panes, SendOptions{Pane: "%3", Panes: []string{"1.1"}}, map[string]bool{})
	var dispatchErr *dispatchsvc.Error
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != dispatchsvc.ErrInvalidRequest {
		t.Fatalf("mutual-exclusion error = %T %v", err, err)
	}
}

func TestSelectSendTargetsOmittedSingularPanePreservesBroadcast(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentUser},
		{ID: "%2", Index: 1, WindowIndex: 0, Type: tmux.AgentClaude},
		{ID: "%3", Index: 2, WindowIndex: 0, Type: tmux.AgentCodex},
	}
	targets, keys, err := selectSendTargets(panes, SendOptions{}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{targets[0].ID, targets[1].ID}; !reflect.DeepEqual(got, []string{"%2", "%3"}) || !reflect.DeepEqual(keys, []string{"1", "2"}) {
		t.Fatalf("targets=%+v keys=%v", targets, keys)
	}
}

func TestParseRestartPaneKey(t *testing.T) {
	tests := []struct {
		key      string
		wantWin  int
		wantPane int
	}{
		{"2", -1, 2},   // single-window bare index -> window unknown
		{"1.0", 1, 0},  // multi-window window.pane
		{"3.2", 3, 2},  // multi-window window.pane
		{"bad", -1, 0}, // unparseable -> window unknown, pane 0
	}
	for _, tt := range tests {
		gotWin, gotPane := parseRestartPaneKey(tt.key)
		if gotWin != tt.wantWin || gotPane != tt.wantPane {
			t.Errorf("parseRestartPaneKey(%q) = (%d,%d), want (%d,%d)", tt.key, gotWin, gotPane, tt.wantWin, tt.wantPane)
		}
	}
}

// TestSendOptionsTargetFiltering tests target filtering logic
func TestSendOptionsTargetFiltering(t *testing.T) {
	tests := []struct {
		name           string
		opts           SendOptions
		availablePanes []mockPane
		expectedTarget []string
		description    string
	}{
		{
			name: "all_panes_includes_user",
			opts: SendOptions{
				All: true,
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "codex"},
			},
			expectedTarget: []string{"0", "1", "2"},
			description:    "All flag should include user and agent panes",
		},
		{
			name: "specific_panes_only",
			opts: SendOptions{
				Panes: []string{"1", "2"},
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "codex"},
				{Index: 3, Type: "gemini"},
			},
			expectedTarget: []string{"1", "2"},
			description:    "Specific pane indices should be targeted",
		},
		{
			name: "agent_type_filtering",
			opts: SendOptions{
				AgentTypes: []string{"claude"},
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "codex"},
				{Index: 3, Type: "claude"},
			},
			expectedTarget: []string{"1", "3"},
			description:    "Agent type filtering should only target matching types",
		},
		{
			name: "exclude_functionality",
			opts: SendOptions{
				All:     true,
				Exclude: []string{"0", "2"},
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "codex"},
				{Index: 3, Type: "gemini"},
			},
			expectedTarget: []string{"1", "3"},
			description:    "Exclude should remove specified panes from all selection",
		},
		{
			name: "combined_type_and_exclude",
			opts: SendOptions{
				AgentTypes: []string{"claude", "codex"},
				Exclude:    []string{"2"},
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "claude"},
				{Index: 3, Type: "codex"},
				{Index: 4, Type: "gemini"},
			},
			expectedTarget: []string{"1", "3"},
			description:    "Combined filtering should apply both type and exclude filters",
		},
		{
			name: "multiple_agent_types",
			opts: SendOptions{
				AgentTypes: []string{"claude", "gemini"},
			},
			availablePanes: []mockPane{
				{Index: 0, Type: "user"},
				{Index: 1, Type: "claude"},
				{Index: 2, Type: "codex"},
				{Index: 3, Type: "gemini"},
				{Index: 4, Type: "claude"},
			},
			expectedTarget: []string{"1", "3", "4"},
			description:    "Multiple agent types should target all matching panes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterTargets(tt.opts, tt.availablePanes)

			// Sort both expected and actual for comparison
			expectedSorted := make([]string, len(tt.expectedTarget))
			copy(expectedSorted, tt.expectedTarget)
			sort.Strings(expectedSorted)

			resultSorted := make([]string, len(result))
			copy(resultSorted, result)
			sort.Strings(resultSorted)

			if !reflect.DeepEqual(resultSorted, expectedSorted) {
				t.Errorf("filterTargets() = %v, want %v\nDescription: %s",
					resultSorted, expectedSorted, tt.description)
			}
		})
	}
}

// TestSendErrorTracking tests error tracking functionality
func TestSendErrorTracking(t *testing.T) {
	tests := []struct {
		name            string
		sendResults     []mockSendResult
		expectedSuccess []string
		expectedFailed  []SendError
		description     string
	}{
		{
			name: "all_successful",
			sendResults: []mockSendResult{
				{Pane: "0", Success: true},
				{Pane: "1", Success: true},
				{Pane: "2", Success: true},
			},
			expectedSuccess: []string{"0", "1", "2"},
			expectedFailed:  []SendError{},
			description:     "All successful sends should be tracked correctly",
		},
		{
			name: "mixed_success_failure",
			sendResults: []mockSendResult{
				{Pane: "0", Success: true},
				{Pane: "1", Success: false, Error: "connection refused"},
				{Pane: "2", Success: true},
				{Pane: "3", Success: false, Error: "pane not found"},
			},
			expectedSuccess: []string{"0", "2"},
			expectedFailed: []SendError{
				{Pane: "1", Error: "connection refused"},
				{Pane: "3", Error: "pane not found"},
			},
			description: "Mixed results should track both successes and failures",
		},
		{
			name: "all_failed",
			sendResults: []mockSendResult{
				{Pane: "0", Success: false, Error: "session not found"},
				{Pane: "1", Success: false, Error: "timeout"},
			},
			expectedSuccess: []string{},
			expectedFailed: []SendError{
				{Pane: "0", Error: "session not found"},
				{Pane: "1", Error: "timeout"},
			},
			description: "All failed sends should be tracked correctly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			success, failed := processResults(tt.sendResults)

			// Sort for comparison
			sort.Strings(success)
			sort.Strings(tt.expectedSuccess)

			sort.Slice(failed, func(i, j int) bool { return failed[i].Pane < failed[j].Pane })
			sort.Slice(tt.expectedFailed, func(i, j int) bool { return tt.expectedFailed[i].Pane < tt.expectedFailed[j].Pane })

			// Handle empty slice comparisons properly
			if len(success) == 0 && len(tt.expectedSuccess) == 0 {
				// Both empty, that's fine
			} else if !reflect.DeepEqual(success, tt.expectedSuccess) {
				t.Errorf("Successful tracking = %v, want %v\nDescription: %s",
					success, tt.expectedSuccess, tt.description)
			}

			if len(failed) == 0 && len(tt.expectedFailed) == 0 {
				// Both empty, that's fine
			} else if !reflect.DeepEqual(failed, tt.expectedFailed) {
				t.Errorf("Failed tracking = %v, want %v\nDescription: %s",
					failed, tt.expectedFailed, tt.description)
			}
		})
	}
}

// TestSendOptionsValidation tests input validation
func TestSendOptionsValidation(t *testing.T) {
	tests := []struct {
		name        string
		opts        SendOptions
		expectValid bool
		description string
	}{
		{
			name: "valid_basic_options",
			opts: SendOptions{
				Session: "test-session",
				Message: "test message",
				All:     true,
			},
			expectValid: true,
			description: "Basic valid options should pass validation",
		},
		{
			name: "empty_session",
			opts: SendOptions{
				Session: "",
				Message: "test message",
			},
			expectValid: false,
			description: "Empty session name should fail validation",
		},
		{
			name: "whitespace_session",
			opts: SendOptions{
				Session: "   ",
				Message: "test message",
			},
			expectValid: false,
			description: "Whitespace-only session name should fail validation",
		},
		{
			name: "empty_message",
			opts: SendOptions{
				Session: "test-session",
				Message: "",
				All:     true,
			},
			expectValid: true,
			description: "Empty message should be valid (some use cases)",
		},
		{
			name: "negative_delay",
			opts: SendOptions{
				Session: "test-session",
				Message: "test",
				DelayMs: -100,
				All:     true,
			},
			expectValid: false,
			description: "Negative delay should fail validation",
		},
		{
			name: "conflicting_all_and_panes",
			opts: SendOptions{
				Session: "test-session",
				Message: "test",
				All:     true,
				Panes:   []string{"1", "2"},
			},
			expectValid: false,
			description: "All flag and specific panes should not be allowed together",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isValid := validateSendOptions(tt.opts)
			if isValid != tt.expectValid {
				t.Errorf("validateSendOptions() = %v, want %v\nDescription: %s",
					isValid, tt.expectValid, tt.description)
			}
		})
	}
}

// TestSendDryRunMode tests dry-run functionality
func TestSendDryRunMode(t *testing.T) {
	opts := SendOptions{
		Session: "test-session",
		Message: "test message",
		DryRun:  true,
		All:     true,
	}

	availablePanes := []mockPane{
		{Index: 0, Type: "user"},
		{Index: 1, Type: "claude"},
		{Index: 2, Type: "codex"},
	}

	output := simulateSendDryRun(opts, availablePanes)

	// Verify dry-run specific behavior
	if !output.DryRun {
		t.Error("DryRun field should be true for dry-run mode")
	}

	expectedWouldSend := []string{"0", "1", "2"}
	if !reflect.DeepEqual(output.WouldSendTo, expectedWouldSend) {
		t.Errorf("WouldSendTo = %v, want %v", output.WouldSendTo, expectedWouldSend)
	}

	// In dry-run, no actual sends should occur
	if len(output.Successful) != 0 {
		t.Errorf("Successful should be empty in dry-run mode, got %v", output.Successful)
	}

	if len(output.Failed) != 0 {
		t.Errorf("Failed should be empty in dry-run mode, got %v", output.Failed)
	}
}

// Mock types for testing
type mockPane struct {
	Index int
	Type  string
}

type mockSendResult struct {
	Pane    string
	Success bool
	Error   string
}

// Helper functions for testing (these would need actual implementations)
func filterTargets(opts SendOptions, panes []mockPane) []string {
	var targets []string

	// Simulate target filtering logic
	for _, pane := range panes {
		paneStr := string(rune('0' + pane.Index))

		// Apply All filter
		if opts.All {
			targets = append(targets, paneStr)
			continue
		}

		// Apply specific pane filter
		if len(opts.Panes) > 0 {
			for _, targetPane := range opts.Panes {
				if targetPane == paneStr {
					targets = append(targets, paneStr)
					break
				}
			}
			continue
		}

		// Apply agent type filter
		if len(opts.AgentTypes) > 0 {
			for _, agentType := range opts.AgentTypes {
				if agentType == pane.Type {
					targets = append(targets, paneStr)
					break
				}
			}
			continue
		}
	}

	// Apply exclusions
	if len(opts.Exclude) > 0 {
		var filtered []string
		for _, target := range targets {
			excluded := false
			for _, exclude := range opts.Exclude {
				if target == exclude {
					excluded = true
					break
				}
			}
			if !excluded {
				filtered = append(filtered, target)
			}
		}
		targets = filtered
	}

	return targets
}

func processResults(results []mockSendResult) ([]string, []SendError) {
	var successful []string
	var failed []SendError

	for _, result := range results {
		if result.Success {
			successful = append(successful, result.Pane)
		} else {
			failed = append(failed, SendError{
				Pane:  result.Pane,
				Error: result.Error,
			})
		}
	}

	return successful, failed
}

func validateSendOptions(opts SendOptions) bool {
	// Session validation
	if strings.TrimSpace(opts.Session) == "" {
		return false
	}

	// Delay validation
	if opts.DelayMs < 0 {
		return false
	}

	// Conflicting options validation
	if opts.All && len(opts.Panes) > 0 {
		return false
	}

	return true
}

func simulateSendDryRun(opts SendOptions, panes []mockPane) SendOutput {
	targets := filterTargets(opts, panes)

	return SendOutput{
		RobotResponse:  NewRobotResponse(true),
		Session:        opts.Session,
		SentAt:         time.Now().UTC(),
		Blocked:        false,
		Redaction:      RedactionSummary{Mode: "off", Findings: 0, Action: "off"},
		Warnings:       []string{},
		Targets:        targets,
		Successful:     []string{},
		Failed:         []SendError{},
		MessagePreview: opts.Message,
		DryRun:         true,
		WouldSendTo:    targets,
	}
}

// TestRobotSendUsesDoubleEnter verifies the #187 delivery-protocol selection:
// agent panes with Enter requested get the double-Enter submission protocol
// (same as ntm send / palette, #94); user/unknown panes and --enter=false
// keep the single delayed-Enter path.
func TestRobotSendUsesDoubleEnter(t *testing.T) {
	tests := []struct {
		name         string
		paneType     tmux.AgentType
		resolvedType string
		sendEnter    bool
		want         bool
	}{
		{"claude pane with enter", tmux.AgentClaude, "claude", true, true},
		{"codex pane with enter", tmux.AgentCodex, "codex", true, true},
		{"gemini pane with enter", tmux.AgentGemini, "gemini", true, true},
		{"agent pane without enter", tmux.AgentClaude, "claude", false, false},
		{"user pane with enter", tmux.AgentUser, "user", true, false},
		{"unknown pane with enter", tmux.AgentUnknown, "unknown", true, false},
		{"untyped pane resolved to user", tmux.AgentUnknown, "user", true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := robotSendUsesDoubleEnter(tt.paneType, tt.resolvedType, tt.sendEnter); got != tt.want {
				t.Errorf("robotSendUsesDoubleEnter(%q, %q, %v) = %v, want %v",
					tt.paneType, tt.resolvedType, tt.sendEnter, got, tt.want)
			}
		})
	}
}

func TestRobotFinalMessageRedactorParity(t *testing.T) {
	t.Parallel()
	input := "prefix password=hunter2hunter2 suffix"
	for _, mode := range []redaction.Mode{redaction.ModeOff, redaction.ModeWarn, redaction.ModeRedact, redaction.ModeBlock} {
		t.Run(string(mode), func(t *testing.T) {
			wantMessage, wantPreview, wantSummary, wantWarnings, wantBlocked := applySendMessageRedaction(input, redaction.Config{Mode: mode})
			adapter := &robotFinalMessageRedactor{config: redaction.Config{Mode: mode}}
			target := dispatchsvc.Target{Pane: tmux.Pane{ID: "%1", Type: tmux.AgentClaude}}
			first, err := adapter.RedactFinalMessage(context.Background(), target, input)
			if err != nil {
				t.Fatal(err)
			}
			second, err := adapter.RedactFinalMessage(context.Background(), target, input)
			if err != nil {
				t.Fatal(err)
			}
			if first.Message != wantMessage || first.Blocked != wantBlocked || first.Mode != wantSummary.Mode || first.Findings != wantSummary.Findings ||
				!reflect.DeepEqual(first.Categories, wantSummary.Categories) || !reflect.DeepEqual(first.Warnings, wantWarnings) {
				t.Fatalf("adapter result = %+v, want message=%q blocked=%v summary=%+v warnings=%v", first, wantMessage, wantBlocked, wantSummary, wantWarnings)
			}
			if !reflect.DeepEqual(first, second) {
				t.Fatalf("memoized result drifted: first=%+v second=%+v", first, second)
			}
			preview, summary, warnings := adapter.outputView()
			if preview != wantPreview || !reflect.DeepEqual(summary, wantSummary) || !reflect.DeepEqual(warnings, wantWarnings) {
				t.Fatalf("output view = %q %+v %v, want %q %+v %v", preview, summary, warnings, wantPreview, wantSummary, wantWarnings)
			}
		})
	}
}

func TestRobotDispatchProtocolPlannerParity(t *testing.T) {
	t.Parallel()
	planner := robotDispatchProtocolPlanner{}
	for _, tc := range []struct {
		name       string
		pane       tmux.Pane
		submit     bool
		protocol   dispatchsvc.DeliveryProtocol
		firstDelay time.Duration
		second     time.Duration
	}{
		{name: "claude double", pane: tmux.Pane{Type: tmux.AgentClaude}, submit: true, protocol: dispatchsvc.ProtocolDoubleEnter, firstDelay: tmux.DoubleEnterFirstDelay, second: tmux.DoubleEnterSecondDelay},
		{name: "detected codex double", pane: tmux.Pane{Type: tmux.AgentUnknown, Title: "proj__cod_1"}, submit: true, protocol: dispatchsvc.ProtocolDoubleEnter, firstDelay: tmux.DoubleEnterFirstDelay, second: tmux.DoubleEnterSecondDelay},
		{name: "user single", pane: tmux.Pane{Type: tmux.AgentUser}, submit: true, protocol: dispatchsvc.ProtocolSingleEnter, firstDelay: tmux.ShellEnterDelay},
		{name: "unknown single", pane: tmux.Pane{Type: tmux.AgentUnknown}, submit: true, protocol: dispatchsvc.ProtocolSingleEnter, firstDelay: tmux.ShellEnterDelay},
		{name: "stage only", pane: tmux.Pane{Type: tmux.AgentClaude}, submit: false, protocol: dispatchsvc.ProtocolStageOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := dispatchsvc.Target{Pane: tc.pane, AgentType: tc.pane.Type}
			got, err := planner.PlanDelivery(context.Background(), target, tc.submit)
			if err != nil {
				t.Fatal(err)
			}
			if got.Protocol != tc.protocol || got.EnterDelay != tc.firstDelay || got.SecondEnterDelay != tc.second {
				t.Fatalf("plan = %+v, want protocol=%s first=%s second=%s", got, tc.protocol, tc.firstDelay, tc.second)
			}
		})
	}
}

func TestRobotDispatchServiceAdapterParity(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%3", Index: 0, WindowIndex: 2, Type: tmux.AgentClaude, Title: "proj__cc_1"},
		{ID: "%1", Index: 0, WindowIndex: 0, Type: tmux.AgentUser, Title: "operator"},
		{ID: "%2", Index: 0, WindowIndex: 1, Type: tmux.AgentUnknown, Title: "proj__cod_1"},
	}
	opts := SendOptions{Session: "proj", All: true, DelayMs: 17}
	targetPanes, keys, err := selectSendTargets(panes, opts, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys, []string{"0.0", "1.0", "2.0"}) {
		t.Fatalf("target keys = %v", keys)
	}
	var deliveries []dispatchsvc.Delivery
	var paces []dispatchsvc.Pace
	service, adapter, err := newRobotDispatchService(
		redaction.Config{Mode: redaction.ModeRedact},
		dispatchsvc.DelivererFunc(func(_ context.Context, delivery dispatchsvc.Delivery) error {
			deliveries = append(deliveries, delivery)
			return nil
		}),
		testPacerFunc(func(_ context.Context, pace dispatchsvc.Pace) error {
			paces = append(paces, pace)
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Execute(
		context.Background(),
		robotPreparedDispatchRequest(panes, targetPanes, opts, "password=hunter2hunter2", true),
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success || result.Delivered != 3 || len(deliveries) != 3 || len(paces) != 2 {
		t.Fatalf("result=%+v deliveries=%d paces=%d", result, len(deliveries), len(paces))
	}
	for i, delivery := range deliveries {
		if delivery.Target.Address != keys[i] || strings.Contains(delivery.Message, "hunter2hunter2") {
			t.Fatalf("delivery %d = %+v", i, delivery)
		}
	}
	if deliveries[0].Protocol != dispatchsvc.ProtocolSingleEnter || deliveries[0].EnterDelay != tmux.ShellEnterDelay {
		t.Fatalf("user delivery = %+v", deliveries[0])
	}
	if deliveries[1].Protocol != dispatchsvc.ProtocolDoubleEnter || deliveries[1].Target.Pane.Type != tmux.AgentUnknown {
		t.Fatalf("detected-codex delivery = %+v", deliveries[1])
	}
	if deliveries[2].Protocol != dispatchsvc.ProtocolDoubleEnter {
		t.Fatalf("claude delivery = %+v", deliveries[2])
	}
	for i, pace := range paces {
		if pace.Delay != 17*time.Millisecond || pace.Ordinal != i+1 {
			t.Fatalf("pace %d = %+v", i, pace)
		}
	}
	preview, summary, warnings := adapter.outputView()
	if strings.Contains(preview, "hunter2hunter2") || summary.Action != "redact" || summary.Findings == 0 || len(warnings) == 0 {
		t.Fatalf("redaction view = %q %+v %v", preview, summary, warnings)
	}
}

// GH#251 phase 2: a title-detected grok pane is a deliverable target, so the
// dispatch delivers to it alongside the claude pane instead of failing the
// whole batch as NOT_IMPLEMENTED.
func TestRobotDispatchDeliversToDetectedGrok(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, Type: tmux.AgentClaude, Title: "proj__cc_1"},
		{ID: "%2", Index: 1, Type: tmux.AgentUnknown, Title: "proj__grok_1"},
	}
	opts := SendOptions{Session: "proj", All: true}
	request := robotPreparedDispatchRequest(panes, panes, opts, "work", false)
	if request.Panes[1].Type != tmux.AgentGrok {
		t.Fatalf("detected Grok request type = %q, want %q", request.Panes[1].Type, tmux.AgentGrok)
	}

	var deliveries []dispatchsvc.Delivery
	service, _, err := newRobotDispatchService(
		redaction.Config{Mode: redaction.ModeOff},
		dispatchsvc.DelivererFunc(func(_ context.Context, delivery dispatchsvc.Delivery) error {
			deliveries = append(deliveries, delivery)
			return nil
		}),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Execute(context.Background(), request)
	if err != nil {
		t.Fatalf("dispatch error = %v, want nil (grok delivery is supported)", err)
	}
	if !result.Success || result.Delivered != 2 || len(deliveries) != 2 {
		t.Fatalf("result=%+v deliveries=%d, want both panes delivered", result, len(deliveries))
	}
}

func TestApplyRobotDispatchResultPreservesReceiptOrderAndErrors(t *testing.T) {
	t.Parallel()
	output := SendOutput{Successful: []string{}, Failed: []SendError{}}
	applyRobotDispatchResult(&output, dispatchsvc.Result{Receipts: []dispatchsvc.Receipt{
		{Target: dispatchsvc.Target{Address: "0.0"}, Status: dispatchsvc.ReceiptDelivered},
		{Target: dispatchsvc.Target{Address: "1.0"}, Status: dispatchsvc.ReceiptFailed, Error: "pane busy"},
		{Target: dispatchsvc.Target{Address: "2.0"}, Status: dispatchsvc.ReceiptSkipped, Error: "pacing canceled"},
		{Target: dispatchsvc.Target{Address: "3.0"}, Status: dispatchsvc.ReceiptBlocked},
	}})
	if !reflect.DeepEqual(output.Successful, []string{"0.0"}) {
		t.Fatalf("successful = %v", output.Successful)
	}
	wantFailed := []SendError{
		{Pane: "1.0", Error: "pane busy"},
		{Pane: "2.0", Error: "pacing canceled"},
		{Pane: "3.0", Error: "dispatch did not deliver to pane"},
	}
	if !reflect.DeepEqual(output.Failed, wantFailed) {
		t.Fatalf("failed = %+v, want %+v", output.Failed, wantFailed)
	}
}

func TestSelectSendTargetsPreservesDetectedTypeFilteringAndOriginalPane(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%1", Index: 0, Type: tmux.AgentUser, Title: "operator"},
		{ID: "%2", Index: 1, Type: tmux.AgentUnknown, Title: "proj__cod_1"},
	}
	targets, keys, err := selectSendTargets(panes, SendOptions{AgentTypes: []string{"codex"}}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys, []string{"1"}) || len(targets) != 1 || targets[0].ID != "%2" || targets[0].Type != tmux.AgentUnknown {
		t.Fatalf("targets=%+v keys=%v", targets, keys)
	}
}

// The send guard refuses fail-closed: a dcg verdict, an interrupted check and
// a broken check each stop dispatch with a distinct typed code.
func TestGuardSendCommandRefusalCodes(t *testing.T) {
	oldGuard := sendCommandGuard
	t.Cleanup(func() { SetSendCommandGuard(oldGuard) })
	panes := []tmux.Pane{{ID: "%1", Type: tmux.AgentCodex}}

	SetSendCommandGuard(nil)
	output := SendOutput{RobotResponse: NewRobotResponse(true)}
	if !guardSendCommand(context.Background(), &output, "git reset --hard", "s", panes, false) || !output.Success {
		t.Fatalf("no guard refused the send: %+v", output)
	}

	tests := []struct {
		name    string
		err     error
		code    string
		blocked bool
	}{
		{"dcg verdict", errors.Join(ErrSendCommandBlocked, errors.New("destroys uncommitted work")), ErrCodeDestructiveCommandBlocked, true},
		{"interrupted check", context.DeadlineExceeded, ErrCodeTimeout, false},
		{"broken check", errors.New("dcg test failed: exit status 2"), ErrCodeInternalError, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotMessage string
			SetSendCommandGuard(func(_ context.Context, message, _ string, _ []tmux.Pane) error {
				gotMessage = message
				return tt.err
			})
			output := SendOutput{RobotResponse: NewRobotResponse(true), Failed: []SendError{}}
			if guardSendCommand(context.Background(), &output, "git reset --hard", "s", panes, true) {
				t.Fatal("guard error did not refuse the send")
			}
			if gotMessage != "git reset --hard" {
				t.Fatalf("guard saw %q, want the payload", gotMessage)
			}
			if output.Success || output.ErrorCode != tt.code || output.Blocked != tt.blocked || !output.DryRun {
				t.Fatalf("output = success %v code %q blocked %v dry_run %v, want code %q blocked %v",
					output.Success, output.ErrorCode, output.Blocked, output.DryRun, tt.code, tt.blocked)
			}
			if len(output.Failed) != 1 || output.Failed[0].Pane != "guard" {
				t.Fatalf("failed = %+v, want one guard entry", output.Failed)
			}
		})
	}
}

// interactiveBashTestPane starts an interactive bash in a fresh tmux session
// of the isolated test server and waits until the shell owns its terminal.
// waitForPane polls the pane until ready holds, failing the test after 5s.
func interactiveBashTestPane(t *testing.T, ctx context.Context, prefix string) (session, paneID, dir string, waitForPane func(ready func(tmux.Pane) bool) tmux.Pane) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("terminal ownership inspection requires Linux or macOS")
	}
	testutil.RequireTmuxThrottled(t)
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("requires bash for controlled job-control transitions")
	}
	session = fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	dir = t.TempDir()
	if err := tmux.CreateSessionContext(ctx, session, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tmux.DefaultClient.KillSession(session); err != nil {
			t.Errorf("kill fixture session: %v", err)
		}
	})
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil || len(panes) != 1 {
		t.Fatalf("initial panes = %+v, %v", panes, err)
	}
	paneID = panes[0].ID
	if err := tmux.DefaultClient.RunSilentContext(ctx, "respawn-pane", "-k", "-t", tmux.ExactTarget(paneID),
		"/bin/bash", "--noprofile", "--norc", "-i"); err != nil {
		t.Fatal(err)
	}
	waitForPane = func(ready func(tmux.Pane) bool) tmux.Pane {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			current, err := tmux.GetPanesContext(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			for _, pane := range current {
				if pane.ID == paneID && ready(pane) {
					return pane
				}
			}
			if time.Now().After(deadline) {
				screen, captureErr := tmux.CapturePaneVisibleContext(ctx, paneID)
				t.Fatalf("pane never reached the required job-control state: %+v\nscreen (%v):\n%s", current, captureErr, screen)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitForPane(func(pane tmux.Pane) bool {
		tpgid, pgrp, sid, ok := process.SessionTerminalForeground(pane.PID)
		return tmux.PaneCommandIsShell(pane.Command) && ok && sid == pane.PID && tpgid > 0 && tpgid == pgrp
	})
	// Interactive bash 3.2 (macOS /bin/bash) history-expands "$!" inside
	// double quotes ("event not found") and drops the whole line. Expansion
	// happens before a line runs, so disable it on a line of its own.
	historyOff := filepath.Join(dir, "history-off")
	if err := tmux.SendKeysContext(ctx, paneID, "set +H; printf ok > "+tmux.ShellQuote(historyOff), true); err != nil {
		t.Fatal(err)
	}
	waitForPane(func(tmux.Pane) bool {
		_, err := os.Stat(historyOff)
		return err == nil
	})
	return session, paneID, dir, waitForPane
}

func TestRobotSendRefusesBackgroundAgentAtShell(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, paneID, dir, waitForPane := interactiveBashTestPane(t, ctx, "ntm-send-background")

	pidPath := filepath.Join(dir, "background.pid")
	command := "set -m; sleep 60 & printf '%s\\n' \"$!\" > " + tmux.ShellQuote(pidPath)
	if err := tmux.SendKeysContext(ctx, paneID, command, true); err != nil {
		t.Fatal(err)
	}
	var childPID int
	background := waitForPane(func(pane tmux.Pane) bool {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return false
		}
		if _, err := fmt.Sscanf(string(data), "%d", &childPID); err != nil || childPID <= 0 {
			return false
		}
		tpgid, pgrp, sid, ok := process.SessionTerminalForeground(pane.PID)
		_, childGroup, _, childOK := process.SessionTerminalForeground(childPID)
		return ok && childOK && sid == pane.PID && tpgid == pgrp && tpgid > 0 &&
			childGroup != pgrp && process.IsAlive(childPID)
	})
	child, err := os.FindProcess(childPID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Kill()
		_ = child.Release()
	})
	if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, session+"__cod_1", tmux.AgentCodex); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(dir, "unexpected-shell-input")
	message := "printf NTM_BACKGROUND_PROMPT_EXECUTED > " + tmux.ShellQuote(marker)
	for _, enter := range []bool{false, true} {
		response, err := GetSend(SendOptions{
			Context: ctx, Session: session, Pane: paneID, Message: message, Enter: &enter, ClearInput: true,
		})
		if err != nil || response == nil {
			t.Fatalf("GetSend: %+v, %v", response, err)
		}
		if response.Success || len(response.Successful) != 0 || len(response.Failed) != 1 ||
			!strings.Contains(response.Failed[0].Error, "PANE_AGENT_DEAD") {
			t.Fatalf("background agent accepted prompt input (enter=%t): %+v", enter, response)
		}
		capture, err := tmux.CapturePaneVisibleContext(ctx, paneID)
		if err != nil || strings.Contains(capture, "NTM_BACKGROUND_PROMPT_EXECUTED") {
			t.Fatalf("refused prompt still reached the terminal: %q, %v", capture, err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("refused prompt executed in the shell: %v", err)
		}
	}
	if !process.IsAlive(childPID) {
		t.Fatal("prompt refusal killed the background job")
	}

	// Deliberate input to a user pane must remain usable with background jobs.
	if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, session+"__user", tmux.AgentUser); err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(dir, "explicit-user-input")
	response, err := GetSend(SendOptions{
		Context: ctx, Session: session, Pane: paneID,
		Message: "printf allowed > " + tmux.ShellQuote(allowed),
	})
	if err != nil || response == nil || !response.Success {
		t.Fatalf("deliberate user-shell input was refused: %+v, %v", response, err)
	}
	waitForPane(func(tmux.Pane) bool {
		data, err := os.ReadFile(allowed)
		return err == nil && string(data) == "allowed"
	})

	// A real foreground job is still busy, including shell wrappers.
	if err := tmux.SendKeysContext(ctx, paneID, "fg", true); err != nil {
		t.Fatal(err)
	}
	foreground := waitForPane(func(pane tmux.Pane) bool {
		return pane.ForegroundJobRunning()
	})
	foreground.Command = "bash"
	foreground.Type = tmux.AgentCodex
	if foreground.IdleShell() || foreground.AgentCLIDead() {
		t.Fatalf("live foreground job was treated as a dead agent: %+v", foreground)
	}

	// Without job control, a foreground child shares the interactive shell's
	// group. It must not be mistaken for a background job or a shell prompt.
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	waitForPane(func(pane tmux.Pane) bool {
		tpgid, pgrp, sid, ok := process.SessionTerminalForeground(pane.PID)
		return ok && sid == background.PID && tpgid > 0 && tpgid == pgrp
	})
	if err := tmux.SendKeysContext(ctx, paneID, "set +m; sleep 60", true); err != nil {
		t.Fatal(err)
	}
	var sameGroupChild int
	sameGroup := waitForPane(func(pane tmux.Pane) bool {
		tpgid, pgrp, sid, ok := process.SessionTerminalForeground(pane.PID)
		if !ok || sid != pane.PID || tpgid <= 0 || tpgid != pgrp {
			return false
		}
		for _, pid := range process.GetChildPIDs(pane.PID, 8) {
			_, group, _, known := process.SessionTerminalForeground(pid)
			if known && group == pgrp && process.IsAlive(pid) {
				sameGroupChild = pid
				return true
			}
		}
		return false
	})
	shared, err := os.FindProcess(sameGroupChild)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = shared.Kill()
		_ = shared.Release()
	})
	sameGroup.Command = "bash"
	sameGroup.Type = tmux.AgentCodex
	if sameGroup.IdleShell() || sameGroup.AgentCLIDead() {
		t.Fatalf("same-group foreground child was mistaken for shell input: %+v", sameGroup)
	}
}

func TestRobotSendFencesDelayedSubmissionAndReplaysFailure(t *testing.T) {
	for _, transition := range []string{"agent exits to shell", "pane process replaced", "agent ownership changed"} {
		t.Run(transition, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			session, paneID, dir, waitForPane := interactiveBashTestPane(t, ctx, "ntm-send-fenced")
			// TestMain caps ordinary send delays at 2ms. This regression needs
			// the real staging-to-Enter interval to exercise the queue fence.
			client := tmux.DefaultClient
			oldDelay := client.MaxSendDelay
			client.MaxSendDelay = 0
			t.Cleanup(func() { client.MaxSendDelay = oldDelay })
			installIdempotencyBranchFeed(t)
			store := installIdempotencyBranchStore(t)
			if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, session+"__cod_1", tmux.AgentCodex); err != nil {
				t.Fatal(err)
			}
			if err := tmux.SendKeysContext(ctx, paneID, "printf '\\n› Ask Codex to do anything\\n47%% context left\\n'; cat", true); err != nil {
				t.Fatal(err)
			}
			original := waitForPane(func(pane tmux.Pane) bool { return pane.Command == "cat" })
			marker := filepath.Join(dir, "unexpected-submission")
			message := "printf NTM_FENCED_SUBMISSION > " + tmux.ShellQuote(marker)
			opts := SendOptions{
				Context: ctx, Session: session, Pane: paneID, Message: message,
				IdempotencyKey: "fenced-send", Store: store, ExplicitStore: true,
			}
			type result struct {
				output *SendOutput
				err    error
			}
			finished := make(chan result, 1)
			go func() {
				output, err := GetSend(opts)
				finished <- result{output, err}
			}()
			// The Codex protocol deliberately waits before Enter. Change the
			// target after the exact payload was staged, so a preflight-only
			// check cannot satisfy this regression.
			waitForPane(func(tmux.Pane) bool {
				capture, err := tmux.CapturePaneVisibleContext(ctx, paneID)
				return err == nil && strings.Contains(capture, "NTM_FENCED_SUBMISSION")
			})
			switch transition {
			case "agent exits to shell":
				if err := tmux.DefaultClient.SendInterruptContext(ctx, paneID); err != nil {
					t.Fatal(err)
				}
				waitForPane(func(pane tmux.Pane) bool { return pane.PID == original.PID && pane.IdleShell() })
			case "pane process replaced":
				if err := tmux.DefaultClient.RunSilentContext(ctx, "respawn-pane", "-k", "-t", paneID, "cat"); err != nil {
					t.Fatal(err)
				}
				waitForPane(func(pane tmux.Pane) bool { return pane.PID != original.PID && pane.Command == "cat" })
			case "agent ownership changed":
				if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, session+"__cc_1", tmux.AgentClaude); err != nil {
					t.Fatal(err)
				}
			}
			var first result
			select {
			case first = <-finished:
			case <-ctx.Done():
				t.Fatal("send did not settle after target identity changed")
			}
			if first.err != nil || first.output == nil || first.output.Success || len(first.output.Successful) != 0 ||
				len(first.output.Failed) != 1 || !strings.Contains(first.output.Failed[0].Error, tmux.ErrPaneIdentityChanged.Error()) {
				t.Fatalf("changed target accepted delayed submission: output=%+v error=%v", first.output, first.err)
			}
			if first.output.Operation == nil || first.output.Operation.Status != state.SendOperationCompleted {
				t.Fatalf("possibly staged send did not retain its terminal receipt: %+v", first.output.Operation)
			}
			before, err := tmux.CapturePaneVisibleContext(ctx, paneID)
			if err != nil {
				t.Fatal(err)
			}
			replay, err := GetSend(opts)
			if err != nil || replay == nil || replay.Success || replay.Operation == nil || !replay.Operation.Replayed {
				t.Fatalf("failed delivery was not replayed: output=%+v error=%v", replay, err)
			}
			after, err := tmux.CapturePaneVisibleContext(ctx, paneID)
			if err != nil || before != after {
				t.Fatalf("identical retry changed the pane: before=%q after=%q error=%v", before, after, err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("prompt executed as a shell command: %v", err)
			}
			receipt, err := GetSendReceiptForStore(store, opts.IdempotencyKey, session)
			if err != nil || receipt == nil || receipt.Outcome == nil || receipt.Outcome.Success || len(receipt.Outcome.Failed) != 1 {
				t.Fatalf("durable receipt lost the failed submission: receipt=%+v error=%v", receipt, err)
			}
		})
	}
}

// GitHub #390: a real agent backgrounded at its shell keeps wrapper, tool and
// MCP children. A job tree deeper than the bounded process walk, or with more
// children than its process cap, is still background work: the prompt must be
// refused instead of being typed into the shell that owns the terminal.
func TestRobotSendRefusesDeepOrWideBackgroundAgentTreeAtShell(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	session, paneID, dir, waitForPane := interactiveBashTestPane(t, ctx, "ntm-send-bgtree")
	if err := tmux.SetPaneAgentIdentityContext(ctx, paneID, session+"__cod_1", tmux.AgentCodex); err != nil {
		t.Fatal(err)
	}
	// Subshells cannot hand off to exec while a command follows, so each
	// level is a separate process. Job control is off inside the job, so
	// every descendant stays in the job's group; closing the tmux session
	// hangs up that whole group during cleanup. Like a background agent
	// redrawing its TUI, the job then paints a Codex composer row below the
	// shell prompt, so screen readiness alone cannot refuse the prompt and
	// only process evidence stands between it and the shell.
	const paintComposer = `sleep 0.5; printf '\n\342\200\272 Ask Codex to do anything\n'; `
	for _, job := range []struct {
		name  string
		build func(ready string) string
	}{
		{"five levels deep", func(ready string) string {
			return "( ( ( ( ( " + paintComposer + "printf ready > " + ready + "; sleep 30; : ); : ); : ); : ); : )"
		}},
		{"seventy children wide", func(ready string) string {
			return "( for i in $(seq 70); do sleep 30 & done; " + paintComposer + "printf ready > " + ready + "; wait )"
		}},
	} {
		t.Run(job.name, func(t *testing.T) {
			name := strings.ReplaceAll(job.name, " ", "-")
			pidPath := filepath.Join(dir, name+".pid")
			readyPath := filepath.Join(dir, name+".ready")
			command := "set -m; " + job.build(tmux.ShellQuote(readyPath)) + " & printf '%s\\n' \"$!\" > " + tmux.ShellQuote(pidPath)
			if err := tmux.SendKeysContext(ctx, paneID, command, true); err != nil {
				t.Fatal(err)
			}
			var leader int
			waitForPane(func(pane tmux.Pane) bool {
				if _, err := os.Stat(readyPath); err != nil {
					return false
				}
				data, err := os.ReadFile(pidPath)
				if err != nil {
					return false
				}
				if _, err := fmt.Sscanf(string(data), "%d", &leader); err != nil || leader <= 0 {
					return false
				}
				tpgid, pgrp, sid, ok := process.SessionTerminalForeground(pane.PID)
				_, jobGroup, _, jobOK := process.SessionTerminalForeground(leader)
				return ok && jobOK && sid == pane.PID && tpgid > 0 && tpgid == pgrp &&
					jobGroup != pgrp && process.IsAlive(leader)
			})

			marker := filepath.Join(dir, name+"-unexpected-shell-input")
			enter := true
			response, err := GetSend(SendOptions{
				Context: ctx, Session: session, Pane: paneID,
				Message: "printf HIT > " + tmux.ShellQuote(marker), Enter: &enter, ClearInput: true,
			})
			if err != nil || response == nil {
				t.Fatalf("GetSend: %+v, %v", response, err)
			}
			if response.Success || len(response.Successful) != 0 || len(response.Failed) != 1 ||
				!strings.Contains(response.Failed[0].Error, "PANE_AGENT_DEAD") {
				t.Fatalf("background agent job tree accepted prompt input: %+v", response)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("refused prompt executed in the shell: %v", err)
			}
			if !process.IsAlive(leader) {
				t.Fatal("prompt refusal killed the background job")
			}
		})
	}
}
