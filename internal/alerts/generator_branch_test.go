package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// dummyPane returns a zero-value tmux.Pane for tests that need one.
func dummyPane() tmux.Pane {
	return tmux.Pane{ID: "%0", Title: "test"}
}

// =============================================================================
// truncateString — "all rune starts fit" fallthrough (line 350)
// =============================================================================

// TestTruncateString_AllRunesFit tests the fallthrough when all rune boundaries
// fit within targetLen but the string is still longer than maxLen.
// This covers the `return s[:prevI] + "..."` at the end of the loop (line 350).
func TestTruncateString_AllRunesFit(t *testing.T) {
	t.Parallel()

	// We need: len(s) > maxLen, but all rune start indices <= targetLen(=maxLen-3).
	// A string of length 5 with maxLen=4: targetLen=1.
	// Runes at i=0 (<=1, ok), i=1 (<=1, ok), i=2 (>1, returns s[:1]+"...").
	// That hits line 345 (inner return), not line 350.
	//
	// To hit line 350, the for-range loop must complete without the i > targetLen
	// check triggering. This happens when the LAST rune START is exactly at targetLen.
	// Example: "abcde" (len=5), maxLen=7: targetLen=4.
	// Rune starts: 0,1,2,3,4. Loop: i=0 (<=4), i=1 (<=4), ..., i=4 (<=4).
	// No i > 4, so loop completes. prevI=4. return s[:4]+"..." = "abcd..."
	// But len("abcde")=5 <= 7, so the len(s) <= maxLen guard returns early.
	//
	// We need: len(s) > maxLen AND last rune start <= targetLen.
	// Multi-byte chars: "aé" = 3 bytes. maxLen=5, targetLen=2.
	// Rune starts: 0 ('a'), 1 ('é' at byte 1, 2 bytes). i=0 (<=2), i=1 (<=2).
	// Loop completes. prevI=1. s[:1]+"..." = "a..." (4 bytes).
	// But len("aé")=3 <= 5. Guard returns early.
	//
	// Need: len(s) > maxLen, all rune starts fit.
	// "abc" (len=3) with multi-byte end: "abé" = 4 bytes. maxLen=6, targetLen=3.
	// Rune starts: 0,1,2. All <=3. Loop completes. prevI=2.
	// But len("abé")=4 <= 6. Guard returns early again.
	//
	// The key: string must have a multi-byte rune whose start <= targetLen
	// but whose end pushes len(s) > maxLen.
	// "é" at position 0: 2 bytes. String = "éb" (3 bytes).
	// maxLen=5, targetLen=2. Rune starts: 0,2. 0<=2, 2<=2. Loop completes.
	// prevI=2. But len("éb")=3 <= 5. Returns early.
	//
	// Actually, try: very long multibyte string.
	// "aaaa🌍" = 4 + 4 = 8 bytes. maxLen=7, targetLen=4.
	// Rune starts: 0,1,2,3,4. i=0..3 (<=4). i=4 (<=4).
	// Loop completes. prevI=4. return s[:4]+"..." = "aaaa..." (7 bytes). ✓
	// And len(s)=8 > 7. ✓ This should hit line 350!

	s := "aaaa\xf0\x9f\x8c\x8d" // "aaaa🌍" = 8 bytes
	got := truncateString(s, 7)
	want := "aaaa..."
	if got != want {
		t.Errorf("truncateString(%q, 7) = %q, want %q", s, got, want)
	}
	if len(got) > 7 {
		t.Errorf("result len = %d, want <= 7", len(got))
	}
}

// TestTruncateString_AllRunesFit2 is a second case: pure ASCII where last rune
// start == targetLen.
func TestTruncateString_AllRunesFit2(t *testing.T) {
	t.Parallel()

	// "abcdefgh" (8 bytes), maxLen=7, targetLen=4.
	// Rune starts: 0,1,2,3,4,5,6,7.
	// i=0..4 ok. i=5 > 4 → returns s[:4]+"..." = "abcd..." via line 345.
	// That's the inner return, not line 350.
	//
	// For line 350, need loop to exhaust. Pure ASCII won't do it because
	// there's always a rune start > targetLen when len(s) > maxLen.
	// Only multi-byte works. The test above covers it.
}

// =============================================================================
// AddAlert — update with non-nil Context on existing alert
// =============================================================================

func TestAddAlert_UpdateContext(t *testing.T) {
	t.Parallel()

	tracker := NewTracker(DefaultConfig())

	alert := Alert{
		ID:       "test-ctx-1",
		Type:     AlertAgentError,
		Severity: SeverityWarning,
		Source:   "test",
		Message:  "Test alert",
	}

	// Add initial alert without context
	tracker.AddAlert(alert)

	// Add same alert again with context — should update existing
	alert.Context = map[string]interface{}{"key": "value"}
	tracker.AddAlert(alert)

	active := tracker.GetActive()
	if len(active) != 1 {
		t.Fatalf("expected 1 active alert, got %d", len(active))
	}
	if active[0].Context == nil {
		t.Error("Context should be updated to non-nil")
	}
	if active[0].Context["key"] != "value" {
		t.Errorf("Context[\"key\"] = %v, want \"value\"", active[0].Context["key"])
	}
	if active[0].Count != 2 {
		t.Errorf("Count = %d, want 2", active[0].Count)
	}
}

// =============================================================================
// GetAlertStrings — additional coverage
// =============================================================================

// =============================================================================
// detectErrorState — truncation of long matched line
// =============================================================================

func TestDetectErrorState_LongLine(t *testing.T) {
	t.Parallel()

	g := &Generator{config: DefaultConfig()}

	// Create lines where one has an error pattern in a very long line
	longLine := "error: " + strings.Repeat("x", 300)
	lines := []string{longLine}

	// Need a tmux.Pane — use zero value
	// detectErrorState takes lines directly, doesn't call tmux
	alert := g.detectErrorState("sess", dummyPane(), lines)
	if alert == nil {
		t.Fatal("expected alert for error pattern")
	}

	// The matched_line in context should be truncated
	matched, ok := alert.Context["matched_line"].(string)
	if !ok {
		t.Fatal("expected matched_line in context")
	}
	if len(matched) > 200 {
		t.Errorf("matched_line should be truncated to 200, got %d", len(matched))
	}
}

// TestDetectErrorState_MoreThan20Lines tests the len(checkLines) > 20 branch.
func TestDetectErrorState_MoreThan20Lines(t *testing.T) {
	t.Parallel()

	g := &Generator{config: DefaultConfig()}

	// Create 25 clean lines + error in last line
	lines := make([]string, 25)
	for i := range lines {
		lines[i] = "clean output line"
	}
	lines[24] = "fatal: something went wrong"

	alert := g.detectErrorState("sess", dummyPane(), lines)
	if alert == nil {
		t.Fatal("expected alert for fatal pattern in last 20 lines")
	}
}

// TestDetectErrorState_NoMatch tests no pattern match returns nil.
func TestDetectErrorState_NoMatch(t *testing.T) {
	t.Parallel()

	g := &Generator{config: DefaultConfig()}
	lines := []string{"all good here", "nothing wrong", "just working"}

	alert := g.detectErrorState("sess", dummyPane(), lines)
	if alert != nil {
		t.Errorf("expected nil alert for clean output, got %v", alert)
	}
}

func TestScanAgentSessions_PartialSessionFailurePreservesHealthyAlerts(t *testing.T) {
	t.Parallel()

	g := &Generator{config: DefaultConfig()}
	sessions := []tmux.Session{
		{Name: "healthy"},
		{Name: "broken"},
	}

	alerts, failedSources := g.scanAgentSessions(
		sessions,
		func(session string) ([]tmux.Pane, error) {
			if session == "broken" {
				return nil, assertErr("pane lookup failed")
			}
			return []tmux.Pane{{ID: "%1", Title: "healthy__cod_1", Type: tmux.AgentCodex}}, nil
		},
		func(paneID string, lines int) (string, error) {
			return "fatal: crashed badly", nil
		},
	)

	if len(failedSources) != 1 || failedSources[0] != agentAlertSource("broken") {
		t.Fatalf("failedSources = %#v, want [%q]", failedSources, agentAlertSource("broken"))
	}
	if len(alerts) != 1 {
		t.Fatalf("expected 1 alert from healthy session, got %d", len(alerts))
	}
	if alerts[0].Session != "healthy" {
		t.Fatalf("expected alert from healthy session, got %q", alerts[0].Session)
	}
	if alerts[0].Source != agentAlertSource("healthy") {
		t.Fatalf("expected source %q, got %q", agentAlertSource("healthy"), alerts[0].Source)
	}
	if alerts[0].Type != AlertAgentError {
		t.Fatalf("expected AlertAgentError, got %s", alerts[0].Type)
	}
}

func TestScanAgentSessions_RespectsSessionFilterBeforePaneLookup(t *testing.T) {
	t.Parallel()

	g := &Generator{config: Config{Enabled: true, SessionFilter: "target"}}
	sessions := []tmux.Session{
		{Name: "target"},
		{Name: "ignored"},
	}

	called := make(map[string]int)
	alerts, failedSources := g.scanAgentSessions(
		sessions,
		func(session string) ([]tmux.Pane, error) {
			called[session]++
			return []tmux.Pane{{ID: "%1", Title: session + "__cc_1", Type: tmux.AgentClaude}}, nil
		},
		func(paneID string, lines int) (string, error) {
			return "all good", nil
		},
	)

	if len(failedSources) != 0 {
		t.Fatalf("did not expect failed sources, got %#v", failedSources)
	}
	if len(alerts) != 0 {
		t.Fatalf("expected no alerts, got %d", len(alerts))
	}
	if called["target"] != 1 {
		t.Fatalf("expected target session to be scanned once, got %d", called["target"])
	}
	if called["ignored"] != 0 {
		t.Fatalf("expected ignored session to be skipped, got %d calls", called["ignored"])
	}
}

// TestScanAgentSessions_ContextWarningAtThreshold: alerts.context_warning_threshold
// had no consumer (bd-r0j1n). A pane whose injected context usage reaches the
// threshold raises one context_warning keyed by session and pane under the
// session's agent source; panes below it, or without a reading, raise none.
func TestScanAgentSessions_ContextWarningAtThreshold(t *testing.T) {
	t.Parallel()

	panes := []tmux.Pane{
		{ID: "%1", Title: "proj__cc_1", Type: tmux.AgentClaude},
		{ID: "%2", Title: "proj__cod_1", Type: tmux.AgentCodex},
		{ID: "%3", Title: "proj__cc_2", Type: tmux.AgentClaude},
		{ID: "%4", Title: "user", Type: tmux.AgentUser},
	}
	scan := func(threshold float64) ([]Alert, int) {
		lookups := 0
		g := &Generator{config: Config{
			Enabled:                 true,
			ContextWarningThreshold: threshold,
			PaneContextUsage: func(session string, got []tmux.Pane) map[string]float64 {
				lookups++
				if session != "proj" || len(got) != len(panes) {
					t.Errorf("usage source got session %q with %d panes", session, len(got))
				}
				return map[string]float64{"%1": 80, "%2": 60, "%3": 75}
			},
		}}
		alerts, failed := g.scanAgentSessions(
			[]tmux.Session{{Name: "proj"}},
			func(string) ([]tmux.Pane, error) { return panes, nil },
			func(string, int) (string, error) { return "all good", nil },
		)
		if len(failed) != 0 {
			t.Fatalf("failed sources = %v", failed)
		}
		return alerts, lookups
	}

	alerts, lookups := scan(75)
	if lookups != 1 {
		t.Fatalf("usage source called %d times, want once per session", lookups)
	}
	warned := map[string]Alert{}
	for _, alert := range alerts {
		if alert.Type != AlertContextWarning {
			t.Fatalf("unexpected alert %+v", alert)
		}
		warned[alert.Pane] = alert
	}
	if len(warned) != 2 || warned["%2"].Pane != "" {
		t.Fatalf("warned panes = %v, want %%1 (80%%) and %%3 (75%%, at threshold) only", warned)
	}
	got := warned["%1"]
	if got.ID != generateAlertID(AlertContextWarning, "proj", "%1") || got.Source != agentAlertSource("proj") ||
		got.Severity != SeverityWarning || got.Session != "proj" {
		t.Fatalf("context warning keyed wrong: %+v", got)
	}
	if got.Context["context_percent"] != 80.0 || !strings.Contains(got.Message, "proj__cc_1 is at 80%") {
		t.Fatalf("context warning content: %+v", got)
	}

	if alerts, lookups := scan(0); len(alerts) != 0 || lookups != 0 {
		t.Fatalf("threshold 0 must disable context warnings: %d alerts, %d lookups", len(alerts), lookups)
	}
}

func TestScanAgentSessions_SkipsUserAndServicePanes(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%1", Title: "proj__cc_1", Type: tmux.AgentClaude},
		{ID: "%2", Title: "proj__user_0", Type: tmux.AgentUser},
		{ID: "%3", Title: "proj__svc_1", Type: tmux.AgentUnknown, Service: "postgres"},
	}
	var captured []string
	g := &Generator{config: Config{Enabled: true}}
	_, failed := g.scanAgentSessions(
		[]tmux.Session{{Name: "proj"}},
		func(string) ([]tmux.Pane, error) { return panes, nil },
		func(paneID string, _ int) (string, error) {
			captured = append(captured, paneID)
			return "all good", nil
		},
	)
	if len(failed) != 0 {
		t.Fatalf("failed sources = %v", failed)
	}
	if len(captured) != 1 || captured[0] != "%1" {
		t.Fatalf("expected only agent pane %%1 to be captured (user %%2 and service %%3 skipped), got %v", captured)
	}
}

// TestAgentStuckJudgement covers the branches of the agent_stuck check
// (bd-1f1h6) that the projection-refresh test does not reach: the threshold
// boundary, each pane state the canonical status detector can report, a pane
// whose output record cannot be read or whose output cannot be captured, and
// the tracker lifecycle that lets a run without evidence keep, and a run
// with evidence clear, an earlier judgement.
func TestAgentStuckJudgement(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const (
		claudeWorking     = "✻ Thinking… (esc to interrupt · 12s)\n❯\n⏵⏵ bypass permissions on"
		claudeIdle        = "✻ Cooked for 2s\n❯"
		claudeRateLimited = "API Error: Rate limit reached for requests\nPlease try again later"
		codexUnreadable   = "Applying edits to internal/robot/robot_projection.go across 14 hunks"
	)
	panes := []tmux.Pane{
		{ID: "%1", Title: "proj__cc_1", Type: tmux.AgentClaude},
		{ID: "%2", Title: "proj__cod_1", Type: tmux.AgentCodex},
		{ID: "%3", Title: "proj__cc_2", Type: tmux.AgentClaude},
		{ID: "%4", Title: "proj__cc_3", Type: tmux.AgentClaude},
		{ID: "%5", Title: "proj__cc_4", Type: tmux.AgentClaude},
		{ID: "%6", Title: "proj__cod_2", Type: tmux.AgentCodex},
	}
	output := map[string]string{
		"%1": claudeWorking,     // working, frozen: stuck
		"%2": claudeWorking,     // working, but quiet just short of the threshold
		"%3": claudeWorking,     // its output record cannot be read
		"%4": claudeIdle,        // at its idle prompt: waiting for work, not stuck
		"%5": claudeRateLimited, // rate-limited: has its own alert
		"%6": codexUnreadable,   // the detector cannot tell: unknown, frozen: stuck
	}
	quietSince := map[string]time.Time{
		"%1": now.Add(-6 * time.Minute),               // past a 5 minute threshold
		"%2": now.Add(-5*time.Minute + 2*time.Second), // just short of it
		"%4": now.Add(-30 * time.Minute),
		"%5": now.Add(-30 * time.Minute),
		"%6": now.Add(-7 * time.Minute),
	} // %3: its record cannot be read
	scanPanes := func(minutes int, evidence bool, panes []tmux.Pane, capture func(string, int) (string, error)) ([]Alert, []string) {
		cfg := Config{Enabled: true, AgentStuckMinutes: minutes}
		if evidence {
			cfg.PaneOutputQuietSince = func(session string, pane tmux.Pane, got string) (time.Time, bool) {
				if session != "proj" || got != output[pane.ID] {
					t.Errorf("evidence asked for session %q pane %s with output %q", session, pane.ID, got)
				}
				since, ok := quietSince[pane.ID]
				return since, ok
			}
		}
		g := &Generator{config: cfg}
		return g.scanAgentSessions(
			[]tmux.Session{{Name: "proj"}},
			func(string) ([]tmux.Pane, error) { return panes, nil },
			capture,
		)
	}
	capture := func(paneID string, _ int) (string, error) { return output[paneID], nil }
	scan := func(minutes int, evidence bool) ([]Alert, []string) {
		return scanPanes(minutes, evidence, panes, capture)
	}
	stuckOnly := func(alerts []Alert) map[string]Alert {
		byPane := map[string]Alert{}
		for _, alert := range alerts {
			if alert.Type == AlertAgentStuck {
				byPane[alert.Pane] = alert
			}
		}
		return byPane
	}

	all, failed := scan(5, true)
	got := stuckOnly(all)
	if len(got) != 2 || got["%1"].ID == "" || got["%6"].ID == "" {
		t.Fatalf("stuck alerts = %+v, want %%1 (working) and %%6 (unknown) only", got)
	}
	working := got["%1"]
	if working.Severity != SeverityWarning || working.Source != stuckAlertSource("proj") ||
		working.ID != generateAlertID(AlertAgentStuck, "proj", "%1") || working.Context["pane_state"] != "working" ||
		!strings.Contains(working.Message, "proj__cc_1 reads as working but has produced no new output for 6 min (threshold 5 min)") {
		t.Fatalf("working-pane stuck alert = %+v", working)
	}
	if got["%6"].Context["pane_state"] != "unknown" {
		t.Fatalf("unreadable-state stuck alert = %+v, want pane_state unknown", got["%6"])
	}
	if len(failed) != 1 || failed[0] != stuckAlertSource("proj") {
		t.Fatalf("failed sources = %v, want the session's stuck family (pane %%3 unreadable)", failed)
	}
	// A pane whose output cannot be captured keeps the last judgement.
	crashed, failed := scanPanes(5, true, panes[:1], func(string, int) (string, error) { return "", assertErr("capture failed") })
	if len(stuckOnly(crashed)) != 0 || len(failed) != 1 || failed[0] != stuckAlertSource("proj") {
		t.Fatalf("an uncapturable pane: alerts %+v, failed %v; want no stuck verdict and the stuck family unchecked", crashed, failed)
	}
	if all, failed := scan(0, true); len(stuckOnly(all)) != 0 || len(failed) != 0 {
		t.Fatalf("agent_stuck_minutes = 0 must disable the check: %+v, %v", all, failed)
	}
	if all, failed := scan(5, false); len(stuckOnly(all)) != 0 || len(failed) != 0 {
		t.Fatalf("a scan without evidence must neither raise nor fail per session: %+v, %v", all, failed)
	}

	// The tracker keeps a stuck alert through a run that could not judge it
	// (GenerateAll reports the family root as failed) and clears it after a
	// run that judged the pane active.
	tracker := NewTracker(DefaultConfig())
	stuck := []Alert{working}
	tracker.Update(stuck, nil)
	tracker.Update(nil, []string{stuckAlertSourceRoot})
	if active := tracker.GetActive(); len(active) != 1 || active[0].Type != AlertAgentStuck {
		t.Fatalf("an unjudged run cleared agent_stuck: %+v", active)
	}
	tracker.Update(nil, nil)
	if active := tracker.GetActive(); len(active) != 0 {
		t.Fatalf("a judging run that saw no stuck pane left %+v active", active)
	}
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
