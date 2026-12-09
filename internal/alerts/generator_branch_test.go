package alerts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

// TestAgentStuckIgnoresPanesWaitingOnAGate: Claude's /usage overlay, its LSP
// recommendation and the workspace trust dialog read as state "unknown", so a
// pane parked on one for longer than agent_stuck_minutes raised agent_stuck,
// though it is waiting for a human answer that a restart cannot give. The
// captures are the live frames the dialog classifier's tests use
// (internal/robot/dialogs_test.go). A frozen working turn still alerts.
func TestAgentStuckIgnoresPanesWaitingOnAGate(t *testing.T) {
	t.Parallel()
	const (
		// Live fixture captured 2026-08-04 from a real Claude Code first boot.
		trustDialog  = "\n Quick safety check: Is this a project you created or one you trust? (Like your\n own code, a well-known open source project, or work from your team). If not,\n take a moment to review what's in this folder first.\n\n Claude Code'll be able to read, edit, and execute files here.\n\n Security guide\n\n ❯ 1. Yes, I trust this folder\n   2. No, exit\n\n Enter to confirm · Esc to cancel\n"
		usageOverlay = "\n  Running tests on the rate limit handler.\n  Status · Config · Usage\n  Current week (all models)\n  ███░░ 42% used\n  Resets Dec 5 at 3pm (UTC)\n  Esc to cancel\n"
		// Reported live Claude Code 2.1.333 menu in GH#404.
		lspRecommendation = "Install this LSP plugin?\n1. Yes, install\n2. Not now\n3. Never for this plugin\n4. Disable all LSP recommendations"
		frozenTurn        = "✻ Thinking… (esc to interrupt · 12s)\n❯\n⏵⏵ bypass permissions on"
	)
	output := map[string]string{"%1": trustDialog, "%2": usageOverlay, "%3": lspRecommendation, "%4": frozenTurn}
	panes := []tmux.Pane{
		{ID: "%1", Title: "proj__cc_1", Type: tmux.AgentClaude, Width: 120, Height: 30},
		{ID: "%2", Title: "proj__cc_2", Type: tmux.AgentClaude, Width: 120, Height: 30},
		{ID: "%3", Title: "proj__cc_3", Type: tmux.AgentClaude, Width: 120, Height: 30},
		{ID: "%4", Title: "proj__cc_4", Type: tmux.AgentClaude, Width: 120, Height: 30},
	}
	quietSince := time.Now().Add(-30 * time.Minute)
	g := &Generator{config: Config{
		Enabled:           true,
		AgentStuckMinutes: 5,
		PaneOutputQuietSince: func(string, tmux.Pane, string) (time.Time, bool) {
			return quietSince, true
		},
	}}
	all, failed := g.scanAgentSessions(
		[]tmux.Session{{Name: "proj"}},
		func(string) ([]tmux.Pane, error) { return panes, nil },
		func(paneID string, _ int) (string, error) { return output[paneID], nil },
	)
	if len(failed) != 0 {
		t.Fatalf("failed sources = %v", failed)
	}
	stuck := map[string]Alert{}
	for _, alert := range all {
		if alert.Type == AlertAgentStuck {
			stuck[alert.Pane] = alert
		}
	}
	for pane, name := range map[string]string{"%1": "workspace trust dialog", "%2": "usage overlay", "%3": "LSP recommendation"} {
		if alert, raised := stuck[pane]; raised {
			t.Errorf("a pane waiting on its %s raised agent_stuck: %+v", name, alert)
		}
	}
	if _, raised := stuck["%4"]; !raised {
		t.Fatalf("the frozen working turn must still raise agent_stuck; stuck alerts = %+v", stuck)
	}
}

// TestCoverageNamesOnlyTheSourcesAGenerationChecked: an alert's absence from
// a generation proves it cleared only when the generation checked the source
// it is filed under, so coverage must refuse event types, failed sources (a
// session's own, or a family root), sessions outside the session filter, and
// a disabled generation.
func TestCoverageNamesOnlyTheSourcesAGenerationChecked(t *testing.T) {
	t.Parallel()
	cfg := Config{Enabled: true}
	coverage := NewCoverage(cfg, []string{agentAlertSource("broken"), stuckAlertSourceRoot, "beads"})
	for _, tc := range []struct {
		alertType AlertType
		session   string
		want      bool
	}{
		{AlertAgentCrashed, "proj", true},
		{AlertAgentError, "gone", true}, // a session no longer listed was still covered by the listing
		{AlertAgentCrashed, "broken", false},
		{AlertAgentStuck, "proj", false}, // the stuck family went unjudged
		{AlertDiskLow, "", true},
		{AlertBeadStale, "", false},
		{AlertRotationFailed, "proj", false}, // event alerts are cleared by their publisher
		{AlertType("quota_warning"), "", false},
	} {
		if got := coverage.Checked(tc.alertType, tc.session); got != tc.want {
			t.Errorf("Checked(%s, %q) = %v, want %v", tc.alertType, tc.session, got, tc.want)
		}
	}
	filtered := NewCoverage(Config{Enabled: true, SessionFilter: "proj"}, nil)
	if !filtered.Checked(AlertAgentCrashed, "proj") || filtered.Checked(AlertAgentCrashed, "other") || !filtered.Checked(AlertDiskLow, "") {
		t.Fatal("a session-filtered generation checked only its session's agent alerts (and the host's disk)")
	}
	if NewCoverage(Config{}, nil).Checked(AlertDiskLow, "") || (*Coverage)(nil).Checked(AlertDiskLow, "") {
		t.Fatal("a disabled or absent generation checked nothing")
	}
	// Host-wide means every project's generation reaches the same verdict:
	// read from the whole tmux server by rules no [alerts] override changes.
	for alertType, want := range map[AlertType]bool{
		AlertAgentCrashed:    true,
		AlertAgentError:      true,
		AlertRateLimit:       true,
		AlertAgentStuck:      false, // judged against the project's agent_stuck_minutes
		AlertContextWarning:  false, // judged against the project's context_warning_threshold
		AlertDiskLow:         false,
		AlertBeadStale:       false,
		AlertDependencyCycle: false,
		AlertRotationFailed:  false,
	} {
		if got := HostWide(alertType); got != want {
			t.Errorf("HostWide(%s) = %v, want %v", alertType, got, want)
		}
	}
	// A session filter still limits the tmux-read types that are not
	// host-wide, and never the project's own disk and tracker checks.
	if filtered.Checked(AlertAgentStuck, "other") || filtered.Checked(AlertContextWarning, "other") || !filtered.Checked(AlertBeadStale, "") {
		t.Fatal("the session filter must limit agent_stuck and context_warning, and not the project's tracker check")
	}
	if !Rechecks(AlertDependencyCycle) || Rechecks(AlertCompactionFailed) {
		t.Fatal("Rechecks must name exactly the types every generation re-checks")
	}
}

// TestHostWideVerdictsDoNotDependOnProjectSettings: an incident promoted from
// a host-wide alert is resolved by any project's generation that checked its
// source without re-detecting it, which is sound only for verdicts every
// project's [alerts] settings reach. Two projects scan the same panes: a
// Claude turn frozen for 30 minutes at 80% context, and a Codex pane that
// printed a fatal error. Project B (agent_stuck_minutes 5, threshold 75)
// raises agent_stuck and context_warning; project A (agent_stuck_minutes 0,
// threshold 90) raises neither, yet its coverage reports the panes' sources
// checked. Both raise agent_error. So every type B raised and A did not must
// not be host-wide, and the type both raised must be.
func TestHostWideVerdictsDoNotDependOnProjectSettings(t *testing.T) {
	t.Parallel()
	panes := []tmux.Pane{
		{ID: "%4", Title: "proj__cc_4", Type: tmux.AgentClaude, Width: 120, Height: 30},
		{ID: "%5", Title: "proj__cod_5", Type: tmux.AgentCodex, Width: 120, Height: 30},
	}
	output := map[string]string{
		"%4": "✻ Thinking… (esc to interrupt · 12s)\n❯\n⏵⏵ bypass permissions on",
		"%5": "fatal: crashed badly\n$ ",
	}
	scan := func(stuckMinutes int, threshold float64) (map[AlertType]bool, *Coverage) {
		t.Helper()
		cfg := Config{
			Enabled:                 true,
			AgentStuckMinutes:       stuckMinutes,
			ContextWarningThreshold: threshold,
			PaneContextUsage: func(string, []tmux.Pane) map[string]float64 {
				return map[string]float64{"%4": 80}
			},
			PaneOutputQuietSince: func(string, tmux.Pane, string) (time.Time, bool) {
				return time.Now().Add(-30 * time.Minute), true
			},
		}
		raised, failed := NewGenerator(cfg).scanAgentSessions(
			[]tmux.Session{{Name: "proj"}},
			func(string) ([]tmux.Pane, error) { return panes, nil },
			func(paneID string, _ int) (string, error) { return output[paneID], nil },
		)
		types := map[AlertType]bool{}
		for _, alert := range raised {
			types[alert.Type] = true
		}
		return types, NewCoverage(cfg, failed)
	}
	projectB, _ := scan(5, 75)
	projectA, coverageA := scan(0, 90)
	for _, want := range []AlertType{AlertAgentStuck, AlertContextWarning, AlertAgentError} {
		if !projectB[want] {
			t.Fatalf("project B's settings must raise %s; raised %v", want, projectB)
		}
	}
	if projectA[AlertAgentStuck] || projectA[AlertContextWarning] || !projectA[AlertAgentError] {
		t.Fatalf("project A's settings must raise only agent_error; raised %v", projectA)
	}
	for alertType := range projectB {
		if !coverageA.Checked(alertType, "proj") {
			t.Fatalf("project A's generation checked the panes' %s source", alertType)
		}
		if got, want := HostWide(alertType), projectA[alertType]; got != want {
			t.Errorf("HostWide(%s) = %v, but project A's generation re-detected it: %v. A host-wide clear from A would resolve B's ongoing incident", alertType, got, want)
		}
	}
}

// TestGenerateIsSharedAndSerialized: the refresh's generation (Generate)
// stands in for the alert reads that follow it in the same process
// (GetActiveAlerts / GenerateAndTrack) instead of each capturing every pane
// and running br and bv again; a different configuration or a stale shared
// generation regenerates; and a generation waits for the one in flight,
// giving up with its context.
func TestGenerateIsSharedAndSerialized(t *testing.T) {
	// The session filter names no session, so no real pane is captured.
	cfg := Config{Enabled: true, DiskLowThresholdGB: 1e9, ResolvedPruneMinutes: 60, ProjectsDir: t.TempDir(), SessionFilter: "ntm-alerts-test-no-such-session"}
	tracker := GetGlobalTracker()
	clearTracker(tracker)
	diskCount := func() int {
		t.Helper()
		for _, alert := range tracker.GetActive() {
			if alert.Type == AlertDiskLow {
				return alert.Count
			}
		}
		t.Fatal("no disk_low alert under a 1e9 GB threshold")
		return 0
	}

	generation, err := Generate(t.Context(), cfg)
	if err != nil || generation == nil || generation.Coverage == nil || !generation.Coverage.Checked(AlertDiskLow, "") {
		t.Fatalf("Generate = %+v, %v", generation, err)
	}
	if got := diskCount(); got != 1 {
		t.Fatalf("disk_low count after one generation = %d", got)
	}
	GetActiveAlerts(cfg)
	GenerateAndTrack(cfg)
	if got := diskCount(); got != 1 {
		t.Fatalf("reads right after the shared generation generated again: disk_low count %d, want 1", got)
	}
	other := cfg
	other.BeadStaleHours = 7
	GetActiveAlerts(other)
	if got := diskCount(); got != 2 {
		t.Fatalf("a read with another configuration must generate: disk_low count %d, want 2", got)
	}
	// A refresh never takes a complete generation: the previous refresh may
	// already have counted it.
	if generation, err := Generate(t.Context(), cfg); err != nil || generation == nil {
		t.Fatalf("second Generate = %+v, %v", generation, err)
	}
	if got := diskCount(); got != 3 {
		t.Fatalf("a refresh right after another reused its generation: disk_low count %d, want 3", got)
	}

	// A generation in flight (here one for another configuration, which
	// serves no other) makes the next wait, and give up with its context
	// rather than run alongside it.
	inFlight := &runningGeneration{key: generationKeyFor(other), done: make(chan struct{})}
	generations.mu.Lock()
	generations.running = inFlight
	generations.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	generation, err = Generate(ctx, cfg)
	generations.mu.Lock()
	generations.running = nil
	generations.mu.Unlock()
	close(inFlight.done)
	if generation != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Generate while another was running = %+v, %v; want no generation and the deadline", generation, err)
	}
	if got := diskCount(); got != 3 {
		t.Fatalf("a refused generation still ran: disk_low count %d", got)
	}
	if ReadGenerationTimeout != 10*time.Second {
		t.Fatalf("TestReadGenerationIsBounded assumes a 10s read bound, got %v", ReadGenerationTimeout)
	}
}

// blockingBr installs a stand-in br, the only br on PATH (and no bv), whose
// in-progress listing, which every generation runs once, records itself in
// the returned log and blocks until release() (or the caller's context kills
// it, or the test's directory is removed); it then lists no bead. tmux is a
// stand-in that lists no session, so no real pane is read.
func blockingBr(t *testing.T) (listings func() int, release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the br stand-in requires /bin/sh")
	}
	dir := t.TempDir()
	logPath, releasePath := filepath.Join(dir, "listings.log"), filepath.Join(dir, "release")
	brScript := "#!/bin/sh\ncase \"$*\" in\n  *in_progress*)\n    echo list >> '" + logPath + "'\n" +
		"    while [ ! -e '" + releasePath + "' ] && [ -e '" + logPath + "' ]; do sleep 0.02; done ;;\nesac\necho '[]'\n"
	for name, script := range map[string]string{"br": brScript, "tmux": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(dir, "tmux"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	var once sync.Once
	release = func() {
		once.Do(func() {
			if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(release)
	listings = func() int {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			return 0
		}
		return strings.Count(string(raw), "list\n")
	}
	return listings, release
}

func hasAlertType(active []Alert, alertType AlertType) bool {
	for _, alert := range active {
		if alert.Type == alertType {
			return true
		}
	}
	return false
}

// TestReadsTakeTheGenerationInFlight (R1-2): a read used to run its own full
// generation whenever no refresh had just published one, queued behind every
// other: after one cut-short refresh in serve, each status, snapshot,
// dashboard and alerts read ran another, and the next refresh waited behind
// all of them past its budget. Reads (and a refresh whose configuration the
// running generation serves) arriving while one runs must take its result,
// and the reads that follow must reuse it.
func TestReadsTakeTheGenerationInFlight(t *testing.T) {
	listings, release := blockingBr(t)
	cfg := Config{Enabled: true, DiskLowThresholdGB: 1e9, ResolvedPruneMinutes: 60, ProjectsDir: t.TempDir()}
	clearTracker(GetGlobalTracker())

	var wg sync.WaitGroup
	reads := make([][]Alert, 3)
	read := func(i int) {
		defer wg.Done()
		reads[i] = GetActiveAlerts(cfg)
	}
	wg.Add(1)
	go read(0)
	deadline := time.Now().Add(30 * time.Second)
	for listings() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first read never started a generation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	wg.Add(2)
	go read(1)
	go read(2)
	var refresh *Generation
	var refreshErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		refresh, refreshErr = Generate(ctx, cfg)
	}()
	time.Sleep(time.Second) // the three arrive while the first read's generation runs
	release()
	wg.Wait()

	if n := listings(); n != 1 {
		t.Fatalf("three reads and a refresh arriving together ran %d generations, want the one in flight", n)
	}
	if refreshErr != nil || refresh == nil || !hasAlertType(refresh.Active, AlertDiskLow) {
		t.Fatalf("the refresh took %+v, %v; want the running generation's result", refresh, refreshErr)
	}
	for i, active := range reads {
		if !hasAlertType(active, AlertDiskLow) {
			t.Errorf("read %d reported %+v, want the generation's disk_low", i, active)
		}
	}
	if active := GetActiveAlerts(cfg); !hasAlertType(active, AlertDiskLow) || listings() != 1 {
		t.Fatalf("a read right after a read's complete generation ran another (%d listings) or lost its verdicts: %+v", listings(), active)
	}
}

// TestReadGenerationIsBounded (R1-2): a read ran its generation with no
// deadline, so one wedged tmux or br call held the read, and every
// generation queued behind it, forever.
func TestReadGenerationIsBounded(t *testing.T) {
	_, release := blockingBr(t)
	cfg := Config{Enabled: true, DiskLowThresholdGB: 1e9, ResolvedPruneMinutes: 60, ProjectsDir: t.TempDir()}
	clearTracker(GetGlobalTracker())

	// The bound is ReadGenerationTimeout (10s); allow scheduling slack on a
	// loaded host.
	const bound, slack = 10 * time.Second, 10 * time.Second
	done := make(chan []Alert, 1)
	started := time.Now()
	go func() { done <- GetActiveAlerts(cfg) }()
	select {
	case active := <-done:
		if elapsed := time.Since(started); elapsed < bound/2 {
			t.Fatalf("the read returned after %v while br was still wedged", elapsed)
		}
		// The cut-short run still reports what it judged.
		if !hasAlertType(active, AlertDiskLow) {
			t.Errorf("the bounded read reported %+v, want its disk_low verdict", active)
		}
	case <-time.After(bound + slack):
		// Unwedge br so the unbounded read finishes before the next test.
		release()
		<-done
		t.Fatalf("a read with br wedged did not return within %v", bound+slack)
	}
}

// TestReadNeverServesAnotherConfigurationsVerdicts (R1-7): a read with one
// configuration changes the shared process tracker. A read with the
// configuration of the generation shared a moment earlier reused it by
// returning that tracker, so it reported the other configuration's verdicts.
func TestReadNeverServesAnotherConfigurationsVerdicts(t *testing.T) {
	cfg := Config{Enabled: true, DiskLowThresholdGB: 1e9, ResolvedPruneMinutes: 60, ProjectsDir: t.TempDir(), SessionFilter: "ntm-alerts-test-no-such-session"}
	clearTracker(GetGlobalTracker())
	if generation, err := Generate(t.Context(), cfg); err != nil || !hasAlertType(generation.Active, AlertDiskLow) {
		t.Fatalf("Generate = %+v, %v; want disk_low under a 1e9 GB threshold", generation, err)
	}
	other := cfg
	other.DiskLowThresholdGB = 0 // no disk is below it
	if active := GetActiveAlerts(other); hasAlertType(active, AlertDiskLow) {
		t.Fatalf("the other configuration raised disk_low: %+v", active)
	}
	if active := GetActiveAlerts(cfg); !hasAlertType(active, AlertDiskLow) {
		t.Fatalf("a read for the shared generation's configuration reported the other configuration's verdicts: %+v", active)
	}
	if summary := GenerateAndTrack(cfg).Summary(); summary.ByType[string(AlertDiskLow)] != 1 {
		t.Fatalf("the read's summary = %+v, want its disk_low", summary)
	}
}

// TestReadAfterANewerGenerationRunsItsOwn: a read whose own generation
// cannot judge agent_stuck (no output records: the robot surfaces' config)
// carries the tracker's earlier agent_stuck verdicts over. Once a refresh's
// generation, which can judge it, raised agent_stuck for a frozen pane, a
// read reusing its own earlier generation reported the stale verdicts, with
// no agent_stuck, for up to 15s. Only the last generation run may stand in
// for a read.
func TestReadAfterANewerGenerationRunsItsOwn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tmux stand-in requires /bin/sh")
	}
	dir := t.TempDir()
	const sep = tmux.FieldSeparator
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"  list-sessions) printf 'proj" + sep + "1" + sep + "0" + sep + "1700000000" + sep + "/tmp\\n' ;;\n" +
		"  list-panes) printf '%%4" + sep + "0" + sep + "proj__cc_4" + sep + "claude" + sep + "120" + sep + "30" + sep + "1" + sep + "999999" + sep + "0" + sep + "cc" + sep + sep + sep + "0" + sep + "[]\\n' ;;\n" +
		"  capture-pane) printf '%s\\n' '✻ Thinking… (esc to interrupt · 12s)' '❯' '⏵⏵ bypass permissions on' ;;\n" +
		"esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", filepath.Join(dir, "tmux"))
	t.Setenv("PATH", "/usr/bin"+string(os.PathListSeparator)+"/bin")
	clearTracker(GetGlobalTracker())

	read := Config{Enabled: true, AgentStuckMinutes: 5, ResolvedPruneMinutes: 60, ProjectsDir: t.TempDir()}
	if active := GetActiveAlerts(read); hasAlertType(active, AlertAgentStuck) {
		t.Fatalf("no generation has judged agent_stuck yet, but the read reported %+v", active)
	}
	refresh := read
	refresh.ProjectsDir = t.TempDir() // another project's refresh: it serves no read above
	refresh.PaneOutputQuietSince = func(string, tmux.Pane, string) (time.Time, bool) {
		return time.Now().Add(-30 * time.Minute), true
	}
	if generation, err := Generate(t.Context(), refresh); err != nil || !hasAlertType(generation.Active, AlertAgentStuck) {
		t.Fatalf("the refresh's generation = %+v, %v; want agent_stuck for the frozen pane", generation, err)
	}
	if active := GetActiveAlerts(read); !hasAlertType(active, AlertAgentStuck) {
		t.Fatalf("a read after the refresh judged agent_stuck reported its own earlier verdicts: %+v", active)
	}
}

// TestDeadlineAsCancelEndsABudgetAsCancellation: tmux's circuit breaker
// counts an expired deadline as a sick server and a cancellation as nothing.
// The end of NTM's own budget must reach tmux calls as a cancellation; a
// deadline set on the derived context (one call's own timeout) must still
// expire as a deadline; an explicit cancellation stays one; and the derived
// context keeps the parent's values.
func TestDeadlineAsCancelEndsABudgetAsCancellation(t *testing.T) {
	t.Parallel()
	type key struct{}
	budget, cancelBudget := context.WithTimeout(context.WithValue(context.Background(), key{}, "v"), 50*time.Millisecond)
	defer cancelBudget()
	derived, stop := DeadlineAsCancel(budget)
	defer stop()
	if _, has := derived.Deadline(); has || derived.Value(key{}) != "v" {
		t.Fatalf("derived context: deadline set=%v, value=%v", has, derived.Value(key{}))
	}
	<-derived.Done()
	if !errors.Is(budget.Err(), context.DeadlineExceeded) || !errors.Is(derived.Err(), context.Canceled) {
		t.Fatalf("budget ended with %v, derived with %v; want the deadline read as a cancellation", budget.Err(), derived.Err())
	}
	if class := tmux.ClassifyCommandError(derived.Err()); class.Infrastructure {
		t.Fatalf("the budget's end classifies as %+v, which the breaker counts", class)
	}

	long, cancelLong := context.WithTimeout(context.Background(), time.Hour)
	defer cancelLong()
	derived, stop = DeadlineAsCancel(long)
	defer stop()
	call, cancelCall := context.WithTimeout(derived, 20*time.Millisecond)
	defer cancelCall()
	<-call.Done()
	if !errors.Is(call.Err(), context.DeadlineExceeded) || !tmux.ClassifyCommandError(call.Err()).Infrastructure {
		t.Fatalf("a call's own timeout ended with %v (%+v), want a deadline the breaker counts", call.Err(), tmux.ClassifyCommandError(call.Err()))
	}

	parent, cancelParent := context.WithCancel(context.Background())
	derived, stop = DeadlineAsCancel(parent)
	defer stop()
	cancelParent()
	<-derived.Done()
	if !errors.Is(derived.Err(), context.Canceled) {
		t.Fatalf("an explicit cancellation ended the derived context with %v", derived.Err())
	}
}

// TestGenerateAllCutShortChecksNothing: once its context has ended, a
// generation's tmux, br and bv calls are refused, and a refused pane capture
// would read as a crashed agent. GenerateAll must report those sources
// unchecked instead of judging from the refusals.
func TestGenerateAllCutShortChecksNothing(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := Config{Enabled: true, DiskLowThresholdGB: 1e9, AgentStuckMinutes: 5, ProjectsDir: t.TempDir()}
	detected, failed := NewGenerator(cfg).GenerateAll(ctx)
	for _, alert := range detected {
		if alert.Type != AlertDiskLow {
			t.Fatalf("a cancelled generation judged %+v from refused calls", alert)
		}
	}
	coverage := NewCoverage(cfg, failed)
	if coverage.Checked(AlertAgentCrashed, "proj") || coverage.Checked(AlertAgentStuck, "proj") {
		t.Fatalf("failed sources %v leave the agent family checked", failed)
	}
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
