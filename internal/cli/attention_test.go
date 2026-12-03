package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

func seedTestAttentionStore(t *testing.T) (*state.Store, int64) {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("NTM_STATE_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("HOME", xdg)

	store := openFastCLIStateStore(t, "")

	cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
		Ts:            time.Now().UTC(),
		SessionName:   "proj-alpha",
		Pane:          "2",
		Category:      "alert",
		EventType:     "agent_stuck",
		Source:        "health_monitor",
		Actionability: state.ActionabilityActionRequired,
		Severity:      state.SeverityWarning,
		Summary:       "Agent cc_2 stuck for 120s",
		DedupKey:      "alert:agent_stuck:pane-def456",
	})
	if err != nil {
		store.Close()
		t.Fatalf("AppendAttentionEvent: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, cursor
}

func execAttentionCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newAttentionCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestAttentionCLIListSessionIncludesVerifiedProjectEvents(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	t.Setenv("NTM_CONFIG", "")
	store, sessionCursor := seedTestAttentionStore(t)
	project, otherProject := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "proj-alpha", ProjectPath: project, HealthStatus: state.HealthStatusHealthy,
		CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var projectCursor int64
	for _, fixture := range []struct {
		summary string
		session string
		project string
	}{
		{summary: "same project mail", project: project},
		{summary: "other project mail", project: otherProject},
		{summary: "unattributed global mail"},
		{summary: "sibling session mail", session: "proj-sibling", project: project},
	} {
		var details string
		if fixture.project != "" {
			raw, err := json.Marshal(map[string]string{"project_dir": fixture.project})
			if err != nil {
				t.Fatal(err)
			}
			details = string(raw)
		}
		cursor, err := store.AppendAttentionEvent(&state.StoredAttentionEvent{
			Ts: now, SessionName: fixture.session, Category: "mail", EventType: "mail.ack_required",
			Source: "test", Actionability: state.ActionabilityActionRequired, Severity: state.SeverityWarning,
			Summary: fixture.summary, Details: details,
		})
		if err != nil {
			t.Fatal(err)
		}
		if fixture.summary == "same project mail" {
			projectCursor = cursor
		}
	}
	out, err := execAttentionCLI(t, "list", "--session", "proj-alpha", "--robot")
	if err != nil {
		t.Fatalf("session attention list failed: %v\n%s", err, out)
	}
	var response AttentionListResponse
	if err := json.Unmarshal([]byte(out), &response); err != nil {
		t.Fatalf("decode session attention list: %v\n%s", err, out)
	}
	if !response.Success || response.Count != 2 || len(response.Items) != 2 {
		t.Fatalf("session list must contain exact-session and verified-project events only: %+v", response)
	}
	if response.Items[0].Cursor != projectCursor || response.Items[0].Session != "" || response.Items[1].Cursor != sessionCursor {
		t.Fatalf("session list lost project membership or newest-first order: %+v", response.Items)
	}
}

func TestAttentionCLILifecycle_ListAckSnoozePinDismissRestore(t *testing.T) {
	store, cursor := seedTestAttentionStore(t)
	cursorRef := fmt.Sprintf("%d", cursor)

	// 1. Initial list surfaces the item in "new" state with non-null items slice.
	out, err := execAttentionCLI(t, "list", "--robot")
	if err != nil {
		t.Fatalf("attention list --robot error: %v\noutput: %s", err, out)
	}
	var listResp AttentionListResponse
	if err := json.Unmarshal([]byte(out), &listResp); err != nil {
		t.Fatalf("decode list JSON: %v\nraw: %s", err, out)
	}
	if !listResp.Success || listResp.Count != 1 || len(listResp.Items) != 1 {
		t.Fatalf("expected 1 surfaced item, got %+v", listResp)
	}
	if listResp.Items[0].State != string(state.AttentionStateNew) {
		t.Fatalf("expected initial state new, got %q", listResp.Items[0].State)
	}

	// 2. Acknowledge by item key (exercises docs/robot-contract-examples.md syntax).
	out, err = execAttentionCLI(t, "ack", "alert:agent_stuck:pane-def456", "--robot", "--reason", "investigating pane 2")
	if err != nil {
		t.Fatalf("attention ack --robot error: %v\noutput: %s", err, out)
	}
	var mutResp AttentionMutationResponse
	if err := json.Unmarshal([]byte(out), &mutResp); err != nil {
		t.Fatalf("decode ack JSON: %v\nraw: %s", err, out)
	}
	if !mutResp.Success || mutResp.CurrentState != string(state.AttentionStateAcknowledged) {
		t.Fatalf("expected acknowledged state, got %+v", mutResp)
	}

	// 3. Snooze by cursor with relative duration (+45m) hides it from default list.
	out, err = execAttentionCLI(t, "snooze", cursorRef, "--until", "+45m", "--robot")
	if err != nil {
		t.Fatalf("attention snooze error: %v\noutput: %s", err, out)
	}
	out, err = execAttentionCLI(t, "list", "--robot")
	if err != nil {
		t.Fatalf("attention list after snooze error: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &listResp); err != nil {
		t.Fatalf("decode list after snooze: %v", err)
	}
	if listResp.Items == nil {
		t.Fatal("items slice must serialize as [] and never null")
	}
	if listResp.Count != 0 {
		t.Fatalf("expected snoozed item hidden from default list, got %d", listResp.Count)
	}

	// 4. Pinning overrides snooze hiding so pinned items always surface.
	if _, err := execAttentionCLI(t, "pin", cursorRef, "--robot"); err != nil {
		t.Fatalf("attention pin error: %v", err)
	}
	out, _ = execAttentionCLI(t, "list", "--robot")
	_ = json.Unmarshal([]byte(out), &listResp)
	if listResp.Count != 1 || !listResp.Items[0].Pinned {
		t.Fatalf("expected pinned item to surface, got %+v", listResp)
	}

	// 5. Unpin + dismiss + restore round-trip verified in durable SQLite store.
	if _, err := execAttentionCLI(t, "unpin", cursorRef, "--robot"); err != nil {
		t.Fatalf("attention unpin error: %v", err)
	}
	if _, err := execAttentionCLI(t, "dismiss", cursorRef, "--robot"); err != nil {
		t.Fatalf("attention dismiss error: %v", err)
	}
	stored, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil || stored == nil || stored.State != state.AttentionStateDismissed {
		t.Fatalf("expected dismissed in SQLite, got state=%+v err=%v", stored, err)
	}

	if _, err := execAttentionCLI(t, "restore", cursorRef, "--robot"); err != nil {
		t.Fatalf("attention restore error: %v", err)
	}
	stored, err = store.GetAttentionItemStateByCursor(cursor)
	if err != nil || stored == nil || stored.State != state.AttentionStateNew {
		t.Fatalf("expected restored to new in SQLite, got state=%+v err=%v", stored, err)
	}

	// 6. Escalate sets priority override.
	if _, err := execAttentionCLI(t, "escalate", cursorRef, "--priority", "critical", "--expires", "+1h", "--robot"); err != nil {
		t.Fatalf("attention escalate error: %v", err)
	}
	stored, err = store.GetAttentionItemStateByCursor(cursor)
	if err != nil || stored == nil || stored.OverridePriority != "critical" || stored.OverrideExpiresAt == nil {
		t.Fatalf("expected critical escalation in SQLite, got %+v (err=%v)", stored, err)
	}
}

func TestAttentionCLIValidationErrors(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("NTM_STATE_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(xdg, "cfg"))
	t.Setenv("HOME", xdg)
	seedCLIStateDB(t, "")

	// Snooze without --until fails with INVALID_FLAG JSON envelope.
	out, err := execAttentionCLI(t, "snooze", "alert:test", "--robot")
	if err == nil {
		t.Fatal("expected error when --until is missing")
	}
	var errEnv map[string]any
	if decErr := json.Unmarshal([]byte(out), &errEnv); decErr != nil {
		t.Fatalf("expected valid JSON error envelope, got %v\nraw: %s", decErr, out)
	}
	if errEnv["error_code"] != "INVALID_FLAG" {
		t.Fatalf("expected INVALID_FLAG, got %+v", errEnv)
	}

	// Unknown numeric cursor returns NOT_FOUND.
	out, err = execAttentionCLI(t, "ack", "999999", "--robot")
	if err == nil {
		t.Fatal("expected error for unknown numeric cursor")
	}
	errEnv = nil
	if decErr := json.Unmarshal([]byte(out), &errEnv); decErr != nil {
		t.Fatalf("expected valid JSON error envelope, got %v\nraw: %s", decErr, out)
	}
	if errEnv["error_code"] != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND, got %+v", errEnv)
	}
}

func TestAttentionCLIListFindsActionableItemsPastDismissedHistory(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	store, oldest := seedTestAttentionStore(t)
	event := state.StoredAttentionEvent{
		Ts: time.Now().UTC(), SessionName: "proj-alpha", Category: "mail", EventType: "mail.ack_required",
		Source: "agent_mail", Severity: state.SeverityWarning, Actionability: state.ActionabilityActionRequired,
		DedupKey: "pending-review", Summary: "Review requested", Details: `{"message_id":1}`,
	}
	var lastDismissed int64
	if err := store.Transaction(func(tx *state.Tx) error {
		for range 140 {
			var err error
			lastDismissed, err = tx.AppendAttentionEvent(&event)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := execAttentionCLI(t, "dismiss", fmt.Sprint(lastDismissed), "--robot"); err != nil {
		t.Fatalf("dismiss: %v, %s", err, out)
	}
	event.Details = `{"message_id":2}`
	replacement, err := store.AppendAttentionEvent(&event)
	if err != nil {
		t.Fatal(err)
	}
	list := func(flags ...string) []AttentionCLIItem {
		t.Helper()
		out, err := execAttentionCLI(t, append([]string{"list", "--session", "proj-alpha", "--limit", "2", "--robot"}, flags...)...)
		var result AttentionListResponse
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Count != 2 {
			t.Fatalf("list: %v, %s", err, out)
		}
		return result.Items
	}
	items := list()
	if items[0].Cursor != replacement || items[0].State != "new" || items[1].Cursor != oldest {
		t.Fatalf("lost changed or older actionable occurrence: %+v", items)
	}
	items = list("--all")
	if items[0].Cursor != replacement || items[1].Cursor != lastDismissed || items[1].State != "dismissed" || items[1].HandledThroughCursor != lastDismissed {
		t.Fatalf("unexpected unfiltered history: %+v", items)
	}
}

func TestAttentionCLIKeysAndCursorsAcknowledgeTheReplayedOccurrence(t *testing.T) {
	if runIsolatedCLITest(t) {
		return
	}
	store, first := seedTestAttentionStore(t)
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 100, RetentionPeriod: time.Hour}, robot.WithAttentionStore(store))
	t.Cleanup(feed.Stop)

	listed, err := execAttentionCLI(t, "list", "--robot")
	var list AttentionListResponse
	if err != nil || json.Unmarshal([]byte(listed), &list) != nil || len(list.Items) != 1 {
		t.Fatalf("list: %v, %s", err, listed)
	}
	ack := func(ref string, cursor int64) {
		t.Helper()
		output, err := execAttentionCLI(t, "ack", ref, "--robot")
		var result AttentionMutationResponse
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || result.Cursor != cursor || result.AttentionState.Fingerprint == "" {
			t.Fatalf("ack %q should identify occurrence %d: %v, %s", ref, cursor, err, output)
		}
	}
	checkReplay := func(cursor int64, want string) {
		t.Helper()
		events, _, err := feed.Replay(cursor-1, 1)
		if err != nil || len(events) != 1 || events[0].Cursor != cursor || events[0].Details["attention_state"] != want {
			t.Fatalf("replay of %d: got %+v, %v; want state %s", cursor, events, err, want)
		}
	}
	ack(list.Items[0].ItemKey, first)
	checkReplay(first, "acknowledged")

	stored, err := store.GetAttentionEventsSince(first-1, 1)
	if err != nil || len(stored) != 1 {
		t.Fatalf("load first occurrence: %+v, %v", stored, err)
	}
	changed := stored[0]
	changed.Details = `{"message_id":9007199254740993}`
	second, err := store.AppendAttentionEvent(&changed)
	if err != nil {
		t.Fatal(err)
	}
	checkReplay(second, "new")
	ack(list.Items[0].ItemKey, second)
	checkReplay(second, "acknowledged")
	ack(list.Items[0].DedupKey, second)
	checkReplay(second, "acknowledged")
	checkReplay(first, "acknowledged")
	ack(fmt.Sprint(first), first)
	checkReplay(second, "acknowledged")

	changed.Details = `{"message_id":9007199254740995}`
	third, err := store.AppendAttentionEvent(&changed)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"pin", "unpin"} {
		if out, err := execAttentionCLI(t, action, fmt.Sprint(third), "--robot"); err != nil {
			t.Fatalf("%s later occurrence: %v, %s", action, err, out)
		}
		checkReplay(third, "new")
		checkReplay(first, "acknowledged")
	}

	changed.DedupKey = ""
	oneOff, err := store.AppendAttentionEvent(&changed)
	if err != nil {
		t.Fatal(err)
	}
	ack(fmt.Sprintf("cursor:%d", oneOff), oneOff)
	checkReplay(oneOff, "acknowledged")
	ack(fmt.Sprint(first), first)
	checkReplay(first, "acknowledged")
}

func TestAttentionIncidentsCLILifecycle(t *testing.T) {
	store, cursor := seedTestAttentionStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Empty store returns [] (never null) in JSON mode.
	out, err := execAttentionCLI(t, "incidents", "--robot")
	if err != nil {
		t.Fatalf("attention incidents --robot (empty) error: %v\nout: %s", err, out)
	}
	var emptyList AttentionIncidentsListResponse
	if err := json.Unmarshal([]byte(out), &emptyList); err != nil {
		t.Fatalf("decode empty incidents list: %v\nraw: %s", err, out)
	}
	if !emptyList.Success || emptyList.Count != 0 || emptyList.Incidents == nil {
		t.Fatalf("expected non-nil empty incidents slice, got %+v", emptyList)
	}

	// Seed two incidents and link the seeded attention event to inc-1.
	if err := store.CreateIncident(&state.Incident{
		ID:          "inc-1",
		Title:       "Agent cc_2 stuck loop",
		Fingerprint: "alert:agent_stuck:pane-2",
		Family:      "agent_stuck",
		Category:    "alert",
		Status:      state.IncidentStatusOpen,
		Severity:    state.SeverityError,
		AlertCount:  2,
		StartedAt:   now.Add(-2 * time.Minute),
		LastEventAt: now.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateIncident(inc-1): %v", err)
	}
	if err := store.LinkEventToIncident("inc-1", cursor); err != nil {
		t.Fatalf("LinkEventToIncident: %v", err)
	}

	if err := store.CreateIncident(&state.Incident{
		ID:          "inc-2",
		Title:       "Mail bridge flap",
		Fingerprint: "source.outage:mail",
		Family:      "source.outage",
		Category:    "availability",
		Status:      state.IncidentStatusOpen,
		Severity:    state.SeverityWarning,
		AlertCount:  1,
		StartedAt:   now.Add(-1 * time.Minute),
		LastEventAt: now,
	}); err != nil {
		t.Fatalf("CreateIncident(inc-2): %v", err)
	}

	// 2. Human list + JSON list return both open incidents ordered newest-first.
	humanOut, err := execAttentionCLI(t, "incidents", "list")
	if err != nil {
		t.Fatalf("attention incidents list (human): %v\nout: %s", err, humanOut)
	}
	if !strings.Contains(humanOut, "inc-1") || !strings.Contains(humanOut, "inc-2") {
		t.Fatalf("expected human table to include inc-1 and inc-2, got:\n%s", humanOut)
	}

	out, err = execAttentionCLI(t, "incidents", "list", "--robot")
	if err != nil {
		t.Fatalf("attention incidents list --robot: %v", err)
	}
	var listResp AttentionIncidentsListResponse
	if err := json.Unmarshal([]byte(out), &listResp); err != nil {
		t.Fatalf("decode incidents list: %v", err)
	}
	if listResp.Count != 2 || listResp.Incidents[0].ID != "inc-2" || listResp.Incidents[1].ID != "inc-1" {
		t.Fatalf("unexpected incidents list: %+v", listResp)
	}

	// 3. Show returns incident metadata + linked event in JSON and human modes.
	out, err = execAttentionCLI(t, "incidents", "show", "inc-1", "--events-limit", "10", "--robot")
	if err != nil {
		t.Fatalf("attention incidents show --robot: %v\nout: %s", err, out)
	}
	var showResp AttentionIncidentShowResponse
	if err := json.Unmarshal([]byte(out), &showResp); err != nil {
		t.Fatalf("decode incident show: %v\nraw: %s", err, out)
	}
	if !showResp.Success || showResp.Incident == nil || showResp.Incident.ID != "inc-1" || len(showResp.Events) != 1 || showResp.Events[0].Cursor != cursor {
		t.Fatalf("unexpected incident show response: %+v", showResp)
	}
	humanShow, err := execAttentionCLI(t, "incidents", "show", "inc-1")
	if err != nil || !strings.Contains(humanShow, "Linked Events (1):") {
		t.Fatalf("unexpected human show: err=%v out=%s", err, humanShow)
	}

	// 4. Investigate transitions inc-1 to investigating with actor attribution.
	out, err = execAttentionCLI(t, "incidents", "investigate", "inc-1", "--by", "alice", "--reason", "checking logs", "--robot")
	if err != nil {
		t.Fatalf("incidents investigate: %v\nout: %s", err, out)
	}
	var mutResp AttentionIncidentMutationResponse
	if err := json.Unmarshal([]byte(out), &mutResp); err != nil {
		t.Fatalf("decode investigate JSON: %v", err)
	}
	if mutResp.PreviousStatus != "open" || mutResp.Status != string(state.IncidentStatusInvestigating) || mutResp.Incident.AcknowledgedBy != "alice" {
		t.Fatalf("unexpected investigate response: %+v", mutResp)
	}

	// 5. Resolve transitions inc-1 to resolved, hides it from default list, and repeat resolve is idempotent.
	out, err = execAttentionCLI(t, "incidents", "resolve", "inc-1", "--by", "alice", "--reason", "restarted pane", "--robot")
	if err != nil {
		t.Fatalf("incidents resolve: %v\nout: %s", err, out)
	}
	if err := json.Unmarshal([]byte(out), &mutResp); err != nil {
		t.Fatalf("decode resolve JSON: %v", err)
	}
	if mutResp.Idempotent || mutResp.Status != string(state.IncidentStatusResolved) || mutResp.Incident.Resolution != "restarted pane" {
		t.Fatalf("unexpected first resolve response: %+v", mutResp)
	}

	// Repeat resolve is idempotent and preserves original resolution note & actor.
	out, err = execAttentionCLI(t, "incidents", "resolve", "inc-1", "--by", "bob", "--robot")
	if err != nil {
		t.Fatalf("incidents repeat resolve: %v\nout: %s", err, out)
	}
	var repeatResp AttentionIncidentMutationResponse
	if err := json.Unmarshal([]byte(out), &repeatResp); err != nil {
		t.Fatalf("decode repeat resolve JSON: %v", err)
	}
	if !repeatResp.Idempotent || repeatResp.Incident.ResolvedBy != "alice" || repeatResp.Incident.Resolution != "restarted pane" {
		t.Fatalf("expected idempotent repeat resolve preserving alice/restarted pane, got %+v", repeatResp)
	}

	// 6. Mute transitions inc-2 to muted; default list is now empty, while --all and --status surface resolved/muted.
	if _, err := execAttentionCLI(t, "incidents", "mute", "inc-2", "--reason", "expected maintenance", "--robot"); err != nil {
		t.Fatalf("incidents mute: %v", err)
	}

	out, _ = execAttentionCLI(t, "incidents", "list", "--robot")
	_ = json.Unmarshal([]byte(out), &listResp)
	if listResp.Count != 0 {
		t.Fatalf("expected 0 active incidents after resolve+mute, got %d", listResp.Count)
	}

	out, _ = execAttentionCLI(t, "incidents", "list", "--status", "resolved", "--robot")
	_ = json.Unmarshal([]byte(out), &listResp)
	if listResp.Count != 1 || listResp.Incidents[0].ID != "inc-1" {
		t.Fatalf("expected --status resolved to return inc-1, got %+v", listResp)
	}

	out, _ = execAttentionCLI(t, "incidents", "list", "--all", "--limit", "1", "--robot")
	_ = json.Unmarshal([]byte(out), &listResp)
	if listResp.Count != 1 || listResp.Incidents[0].ID != "inc-2" {
		t.Fatalf("expected --all --limit 1 to return newest incident inc-2, got %+v", listResp)
	}
}

func TestAttentionIncidentsCLIValidationAndNotFound(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("NTM_STATE_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(xdg, "cfg"))
	t.Setenv("HOME", xdg)
	seedCLIStateDB(t, "")

	// Invalid --status returns INVALID_FLAG.
	out, err := execAttentionCLI(t, "incidents", "list", "--status", "bogus", "--robot")
	if err == nil {
		t.Fatal("expected error for invalid --status")
	}
	var errEnv map[string]any
	if decErr := json.Unmarshal([]byte(out), &errEnv); decErr != nil {
		t.Fatalf("expected JSON error envelope, got %v\nraw: %s", decErr, out)
	}
	if errEnv["error_code"] != "INVALID_FLAG" {
		t.Fatalf("expected INVALID_FLAG, got %+v", errEnv)
	}

	// Missing incident ID on show / resolve returns NOT_FOUND.
	for _, action := range [][]string{
		{"incidents", "show", "inc-missing", "--robot"},
		{"incidents", "resolve", "inc-missing", "--robot"},
	} {
		out, err = execAttentionCLI(t, action...)
		if err == nil {
			t.Fatalf("expected NOT_FOUND error for %v", action)
		}
		if !errors.Is(err, errJSONFailure) {
			t.Fatalf("expected errJSONFailure sentinel for %v so root.Execute does not emit duplicate JSON, got %v", action, err)
		}
		errEnv = nil
		if decErr := json.Unmarshal([]byte(out), &errEnv); decErr != nil {
			t.Fatalf("decode error envelope for %v: %v\nraw: %s", action, decErr, out)
		}
		if errEnv["error_code"] != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND for %v, got %+v", action, errEnv)
		}
	}
}

func TestAttentionListCLIPropagatesSessionScopeLookupError(t *testing.T) {
	xdg := t.TempDir()
	projectDir := t.TempDir()
	t.Setenv("NTM_CONFIG", "")
	t.Setenv("NTM_STATE_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(xdg, "cfg"))
	t.Setenv("HOME", xdg)
	seedCLIStateDB(t, "")

	store, err := state.Open("")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	at := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "proj", ProjectPath: projectDir, HealthStatus: state.HealthStatusHealthy,
		CollectedAt: at, StaleAfter: at.Add(time.Hour),
	}); err != nil {
		_ = store.Close()
		t.Fatalf("UpsertRuntimeSession: %v", err)
	}
	feed := robot.NewAttentionFeed(robot.AttentionFeedConfig{JournalSize: 32, RetentionPeriod: time.Hour}, robot.WithAttentionStore(store))
	mailEvt, err := feed.AppendDurable(robot.AttentionEvent{
		Category: robot.EventCategoryMail, Type: robot.EventTypeMailAckRequired,
		Actionability: robot.ActionabilityActionRequired, Severity: robot.SeverityWarning,
		Summary: "project mail needs ack",
		Details: map[string]any{"project_dir": projectDir},
	})
	feed.Stop()
	if err != nil {
		_ = store.Close()
		t.Fatalf("AppendDurable: %v", err)
	}

	// Simulate runtime_sessions lookup failure while attention_events stays readable.
	if _, err := store.DB().Exec("ALTER TABLE runtime_sessions RENAME TO runtime_sessions_offline"); err != nil {
		_ = store.Close()
		t.Fatalf("rename runtime_sessions: %v", err)
	}
	_ = store.Close()

	out, err := execAttentionCLI(t, "--session", "proj", "--robot")
	if err == nil {
		t.Fatalf("expected CLI error when runtime_sessions lookup fails, got output: %s", out)
	}
	var errEnv map[string]any
	if decErr := json.Unmarshal([]byte(out), &errEnv); decErr != nil {
		t.Fatalf("decode CLI error JSON: %v\nraw: %s", decErr, out)
	}
	if errEnv["error_code"] != "INTERNAL_ERROR" {
		t.Fatalf("expected INTERNAL_ERROR on scope lookup failure, got %+v", errEnv)
	}

	// Restore runtime_sessions and verify the project-scoped event surfaces cleanly.
	store, err = state.Open("")
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	if _, err := store.DB().Exec("ALTER TABLE runtime_sessions_offline RENAME TO runtime_sessions"); err != nil {
		_ = store.Close()
		t.Fatalf("restore runtime_sessions: %v", err)
	}
	_ = store.Close()

	out, err = execAttentionCLI(t, "--session", "proj", "--robot")
	if err != nil {
		t.Fatalf("expected CLI attention list to recover after runtime_sessions restored: %v\nraw: %s", err, out)
	}
	var okEnv struct {
		Success bool `json:"success"`
		Items   []struct {
			Cursor int64 `json:"cursor"`
		} `json:"items"`
	}
	if decErr := json.Unmarshal([]byte(out), &okEnv); decErr != nil {
		t.Fatalf("decode CLI success JSON: %v\nraw: %s", decErr, out)
	}
	if !okEnv.Success || len(okEnv.Items) != 1 || okEnv.Items[0].Cursor != mailEvt.Cursor {
		t.Fatalf("recovered CLI attention list = %+v, want single item cursor %d", okEnv, mailEvt.Cursor)
	}
}
