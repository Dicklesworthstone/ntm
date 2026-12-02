package robot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestNewVelocityTracker(t *testing.T) {
	tracker := NewVelocityTracker("test-pane")

	if tracker.PaneID != "test-pane" {
		t.Errorf("expected PaneID 'test-pane', got %q", tracker.PaneID)
	}
	if tracker.MaxSamples != DefaultMaxSamples {
		t.Errorf("expected MaxSamples %d, got %d", DefaultMaxSamples, tracker.MaxSamples)
	}
	if len(tracker.Samples) != 0 {
		t.Errorf("expected empty samples, got %d", len(tracker.Samples))
	}
}

func TestVelocityTracker_CurrentVelocity(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Empty tracker should return 0
	if v := tracker.CurrentVelocity(); v != 0 {
		t.Errorf("expected 0 velocity for empty tracker, got %f", v)
	}

	// Add samples
	tracker.mu.Lock()
	tracker.addSampleLocked(VelocitySample{Velocity: 5.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 10.0})
	tracker.mu.Unlock()

	// Should return last sample's velocity
	if v := tracker.CurrentVelocity(); v != 10.0 {
		t.Errorf("expected velocity 10.0, got %f", v)
	}
}

func TestVelocityTracker_AverageVelocity(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Empty tracker should return 0
	if v := tracker.AverageVelocity(); v != 0 {
		t.Errorf("expected 0 average for empty tracker, got %f", v)
	}

	// Add samples with known velocities
	tracker.mu.Lock()
	tracker.addSampleLocked(VelocitySample{Velocity: 5.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 10.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 15.0})
	tracker.mu.Unlock()

	// Average should be (5 + 10 + 15) / 3 = 10
	expected := 10.0
	if v := tracker.AverageVelocity(); v != expected {
		t.Errorf("expected average %f, got %f", expected, v)
	}
}

func TestVelocityTracker_RecentVelocity(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Empty tracker should return 0
	if v := tracker.RecentVelocity(2); v != 0 {
		t.Errorf("expected 0 for empty tracker, got %f", v)
	}

	// Add samples
	tracker.mu.Lock()
	tracker.addSampleLocked(VelocitySample{Velocity: 5.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 10.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 15.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 20.0})
	tracker.mu.Unlock()

	// Recent 2 should be (15 + 20) / 2 = 17.5
	if v := tracker.RecentVelocity(2); v != 17.5 {
		t.Errorf("expected 17.5, got %f", v)
	}

	// Recent 0 or negative should use all samples
	expected := (5.0 + 10.0 + 15.0 + 20.0) / 4.0
	if v := tracker.RecentVelocity(0); v != expected {
		t.Errorf("expected %f for n=0, got %f", expected, v)
	}

	// Recent larger than samples should use all
	if v := tracker.RecentVelocity(100); v != expected {
		t.Errorf("expected %f for n=100, got %f", expected, v)
	}
}

func TestVelocityTracker_GetSamples(t *testing.T) {
	tracker := NewVelocityTracker("test")

	tracker.mu.Lock()
	tracker.addSampleLocked(VelocitySample{Velocity: 5.0})
	tracker.addSampleLocked(VelocitySample{Velocity: 10.0})
	tracker.mu.Unlock()

	samples := tracker.GetSamples()

	// Should be a copy
	if len(samples) != 2 {
		t.Errorf("expected 2 samples, got %d", len(samples))
	}

	// Modifying copy shouldn't affect original
	samples[0].Velocity = 999.0
	if tracker.Samples[0].Velocity == 999.0 {
		t.Error("GetSamples should return a copy, not the original")
	}
}

func TestVelocityTracker_LastOutputAge(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Before any captures, should return 0
	if age := tracker.LastOutputAge(); age != 0 {
		t.Errorf("expected 0 age before captures, got %v", age)
	}

	// Add samples with no output (CharsAdded = 0)
	oldTime := time.Now().Add(-5 * time.Second)
	tracker.mu.Lock()
	tracker.Samples = append(tracker.Samples, VelocitySample{
		Timestamp:  oldTime,
		CharsAdded: 0,
		Velocity:   0,
	})
	tracker.LastCaptureAt = time.Now()
	tracker.mu.Unlock()

	// With no output, should return time since oldest sample (approx 5 seconds)
	age := tracker.LastOutputAge()
	if age < 4*time.Second || age > 6*time.Second {
		t.Errorf("expected ~5s age with no output, got %v", age)
	}

	// Now add a sample with output
	recentTime := time.Now().Add(-1 * time.Second)
	tracker.mu.Lock()
	tracker.Samples = append(tracker.Samples, VelocitySample{
		Timestamp:  recentTime,
		CharsAdded: 10,
		Velocity:   5.0,
	})
	tracker.lastOutputAt = recentTime
	tracker.mu.Unlock()

	// Should now return time since the sample with output (approx 1 second)
	age = tracker.LastOutputAge()
	if age > 2*time.Second {
		t.Errorf("expected ~1s age after output, got %v", age)
	}
}

func TestVelocityTracker_LastOutputTime(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Before any output, should return zero time
	if lt := tracker.LastOutputTime(); !lt.IsZero() {
		t.Errorf("expected zero time before output, got %v", lt)
	}

	// Add sample with output
	outputTime := time.Now().Add(-2 * time.Second)
	tracker.mu.Lock()
	tracker.Samples = append(tracker.Samples, VelocitySample{
		Timestamp:  outputTime,
		CharsAdded: 10,
		Velocity:   5.0,
	})
	tracker.lastOutputAt = outputTime
	tracker.mu.Unlock()

	// Should return the timestamp of that sample
	lt := tracker.LastOutputTime()
	if lt != outputTime {
		t.Errorf("expected %v, got %v", outputTime, lt)
	}
}

func TestVelocityTracker_Reset(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// Add some state
	tracker.mu.Lock()
	tracker.addSampleLocked(VelocitySample{Velocity: 5.0})
	tracker.LastCapture = "some content"
	tracker.LastCaptureAt = time.Now()
	tracker.mu.Unlock()

	tracker.Reset()

	if len(tracker.Samples) != 0 {
		t.Errorf("expected empty samples after reset, got %d", len(tracker.Samples))
	}
	if tracker.LastCapture != "" {
		t.Errorf("expected empty LastCapture after reset")
	}
	if !tracker.LastCaptureAt.IsZero() {
		t.Errorf("expected zero LastCaptureAt after reset")
	}
}

func TestVelocityTracker_UpdateWithOutput(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// First update establishes baseline
	sample1, err := tracker.UpdateWithOutput("hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sample1 == nil {
		t.Fatal("expected non-nil sample")
	}
	// First update should have 0 velocity (no previous capture)
	if sample1.Velocity != 0 {
		t.Errorf("first sample should have 0 velocity, got %f", sample1.Velocity)
	}
	if tracker.LastCapture != "hello" {
		t.Errorf("expected LastCapture='hello', got %q", tracker.LastCapture)
	}

	// Small delay for velocity calculation
	time.Sleep(10 * time.Millisecond)

	// Second update with more content
	sample2, err := tracker.UpdateWithOutput("hello world")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have added 6 chars (" world")
	if sample2.CharsAdded != 6 {
		t.Errorf("expected 6 chars added, got %d", sample2.CharsAdded)
	}
	// Velocity should be positive
	if sample2.Velocity <= 0 {
		t.Errorf("expected positive velocity, got %f", sample2.Velocity)
	}
	if tracker.LastCapture != "hello world" {
		t.Errorf("expected LastCapture='hello world', got %q", tracker.LastCapture)
	}

	// Verify sample count
	if tracker.SampleCount() != 2 {
		t.Errorf("expected 2 samples, got %d", tracker.SampleCount())
	}
}

func TestVelocityTracker_UpdateWithOutput_ShrinkingContent(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// First update establishes baseline
	_, _ = tracker.UpdateWithOutput("hello world")

	time.Sleep(10 * time.Millisecond)

	// Second update with LESS content (simulating scroll/clear)
	sample, err := tracker.UpdateWithOutput("hi")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// CharsAdded should be 0, not negative
	if sample.CharsAdded != 0 {
		t.Errorf("expected 0 chars added for shrinking content, got %d", sample.CharsAdded)
	}
}

func TestVelocityTracker_RollingCapturesPreserveProgress(t *testing.T) {
	tests := []struct {
		name     string
		previous string
		current  string
		added    int
	}{
		{"same size scroll", "one\ntwo\nsix\n", "two\nsix\nend\n", 4},
		{"smaller scroll", "a very long completed line\ntwo\nthree\n", "two\nthree\nx\n", 2},
		{"multiple lines scroll", "one\ntwo\nthree\n", "three\nfour\nfive\n", 10},
		{"repeated lines", "same\nsame\nlast\n", "same\nlast\nnext\n", 5},
		{"unicode scroll", "old\n猫\n犬\n", "猫\n犬\n鳥🐦\n", 3},
		{"same size redraw", "progress 001", "progress 002", 1},
		{"unicode redraw", "進捗: 猫", "進捗: 犬", 1},
		{"append", "one\ntwo", "one\ntwo more", 5},
		{"empty pane starts writing", "", "new output", 10},
		{"unchanged", "one\ntwo\n", "one\ntwo\n", 0},
		{"ANSI repaint", "\x1b[31mone\x1b[0m", "\x1b[32mone\x1b[0m", 0},
		{"tail truncation", "one\ntwo\nthree\n", "two\nthree\n", 0},
		{"unrelated clear", "one\ntwo\nthree\n", "hi", 0},
		{"empty clear", "one\ntwo\n", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := NewVelocityTracker("%1")
			if _, err := tracker.UpdateWithOutput(tt.previous); err != nil {
				t.Fatal(err)
			}
			tracker.LastCaptureAt = time.Now().Add(-time.Second)
			lastOutput := time.Now().Add(-time.Minute)
			tracker.lastOutputAt = lastOutput
			sample, err := tracker.UpdateWithOutput(tt.current)
			if err != nil {
				t.Fatal(err)
			}
			if sample.CharsAdded != tt.added {
				t.Fatalf("new visible characters = %d, want %d", sample.CharsAdded, tt.added)
			}
			if tt.added > 0 {
				if sample.Velocity <= 0 || !tracker.LastOutputTime().Equal(sample.Timestamp) {
					t.Fatalf("new output lost its velocity or timestamp: sample=%+v last=%v", sample, tracker.LastOutputTime())
				}
			} else if sample.Velocity != 0 || !tracker.LastOutputTime().Equal(lastOutput) {
				t.Fatalf("unchanged/reset capture invented progress: sample=%+v last=%v", sample, tracker.LastOutputTime())
			}
		})
	}
}

func TestStateClassifier_RollingOutputRemainsGenerating(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		classifier := NewStateClassifier("%1", &ClassifierConfig{AgentType: "codex"})
		lines := []string{
			strings.Repeat("a", 30) + "\n",
			strings.Repeat("b", 30) + "\n",
			strings.Repeat("c", 30) + "\n",
			strings.Repeat("d", 30) + "\n",
			strings.Repeat("e", 30) + "\n",
			strings.Repeat("f", 30) + "\n",
		}
		if _, err := classifier.ClassifyWithOutput(strings.Join(lines[:3], "")); err != nil {
			t.Fatal(err)
		}
		var activity *AgentActivity
		for start := 1; start <= 3; start++ {
			time.Sleep(time.Second)
			var err error
			activity, err = classifier.ClassifyWithOutput(strings.Join(lines[start:start+3], ""))
			if err != nil {
				t.Fatal(err)
			}
		}
		if activity.State != StateGenerating || activity.Velocity != 31 || !activity.LastOutput.Equal(time.Now()) {
			t.Fatalf("actively scrolling agent was not generating: %+v", activity)
		}
		met, _, _ := checkWaitPaneObservations([]*AgentActivity{activity}, nil,
			WaitOptions{Condition: "stalled", WaitForAny: true, CountN: 1}, []string{"stalled"}, nil, nil)
		if met {
			t.Fatal("active rolling output satisfied the stalled wait")
		}
	})
}

func TestStateClassifierScrollingBetweenFixedRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sc := NewStateClassifier("%7", &ClassifierConfig{AgentType: "codex", PaneHeight: 6})
		// Every scroll evicts a longer line than the one it adds. The live
		// composer stays on screen while the agent streams a response.
		rows := []string{
			strings.Repeat("a", 100), strings.Repeat("b", 90), strings.Repeat("c", 80),
			strings.Repeat("d", 70), strings.Repeat("e", 60), strings.Repeat("f", 50),
			strings.Repeat("g", 40),
		}
		for start := 0; start+3 <= len(rows); start++ {
			frame := "session header\n" + strings.Join(rows[start:start+3], "\n") + "\n›\nstatus\n"
			a, err := sc.ClassifyWithOutput(frame)
			if err != nil {
				t.Fatal(err)
			}
			if start > 0 {
				want := float64(len(rows[start+2]) + 1)
				if a.Velocity != want || !a.LastOutput.Equal(time.Now()) {
					t.Fatalf("scroll %d: got velocity %v last output %v, want %v at %v", start, a.Velocity, a.LastOutput, want, time.Now())
				}
			}
			if start+3 == len(rows) && (!meetsSingleWaitCondition(a, WaitConditionGenerating) || meetsSingleWaitCondition(a, WaitConditionIdle)) {
				t.Fatalf("active scroll between fixed rows was classified idle: %+v", a)
			}
			time.Sleep(time.Second)
		}
	})
}

func TestVelocityTracker_UpdateWithOutput_ANSI(t *testing.T) {
	tracker := NewVelocityTracker("test")

	// First update with ANSI codes
	_, _ = tracker.UpdateWithOutput("\x1b[32mhello\x1b[0m")

	time.Sleep(10 * time.Millisecond)

	// Second update with more visible content (ANSI stripped)
	sample, _ := tracker.UpdateWithOutput("\x1b[32mhello world\x1b[0m")

	// Should only count visible characters added (6 for " world")
	if sample.CharsAdded != 6 {
		t.Errorf("expected 6 visible chars added (ANSI stripped), got %d", sample.CharsAdded)
	}
}

// =============================================================================
// State Classification Tests
// =============================================================================

func TestNewStateClassifier(t *testing.T) {
	sc := NewStateClassifier("test-pane", nil)

	if sc.velocityTracker == nil {
		t.Error("velocity tracker should be initialized")
	}
	if sc.patternLibrary == nil {
		t.Error("pattern library should be initialized")
	}
	if sc.currentState != StateUnknown {
		t.Errorf("expected initial state UNKNOWN, got %s", sc.currentState)
	}
	if sc.stallThreshold != DefaultStallThreshold {
		t.Errorf("expected default stall threshold")
	}
	if sc.hysteresisDuration != DefaultHysteresisDuration {
		t.Errorf("expected default hysteresis duration")
	}
}

func TestNewStateClassifierWithConfig(t *testing.T) {
	cfg := &ClassifierConfig{
		AgentType:          "claude",
		StallThreshold:     time.Minute,
		HysteresisDuration: 5 * time.Second,
	}

	sc := NewStateClassifier("test-pane", cfg)

	if sc.agentType != "claude" {
		t.Errorf("expected agent type 'claude', got %s", sc.agentType)
	}
	if sc.stallThreshold != time.Minute {
		t.Errorf("expected stall threshold 1m, got %v", sc.stallThreshold)
	}
	if sc.hysteresisDuration != 5*time.Second {
		t.Errorf("expected hysteresis 5s, got %v", sc.hysteresisDuration)
	}
}

func TestStateClassifier_classifyState(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	tests := []struct {
		name        string
		velocity    float64
		matches     []PatternMatch
		wantState   AgentState
		wantMinConf float64
	}{
		{
			name:        "error_pattern",
			velocity:    0,
			matches:     []PatternMatch{{Pattern: "rate_limit", Category: CategoryError}},
			wantState:   StateError,
			wantMinConf: 0.95,
		},
		{
			name:        "idle_prompt_low_velocity",
			velocity:    0.5,
			matches:     []PatternMatch{{Pattern: "claude_prompt", Category: CategoryIdle}},
			wantState:   StateWaiting,
			wantMinConf: 0.90,
		},
		{
			name:        "thinking_pattern",
			velocity:    0,
			matches:     []PatternMatch{{Pattern: "thinking_text", Category: CategoryThinking}},
			wantState:   StateThinking,
			wantMinConf: 0.80,
		},
		{
			name:        "high_velocity",
			velocity:    15.0,
			matches:     nil,
			wantState:   StateGenerating,
			wantMinConf: 0.85,
		},
		{
			name:        "medium_velocity",
			velocity:    5.0,
			matches:     nil,
			wantState:   StateGenerating,
			wantMinConf: 0.70,
		},
		{
			name:        "unknown_insufficient_signals",
			velocity:    0.5,
			matches:     nil,
			wantState:   StateUnknown,
			wantMinConf: 0.50,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, conf, _ := sc.classifyState(tt.velocity, tt.matches)

			if state != tt.wantState {
				t.Errorf("expected state %s, got %s", tt.wantState, state)
			}
			if conf < tt.wantMinConf {
				t.Errorf("expected confidence >= %f, got %f", tt.wantMinConf, conf)
			}
		})
	}
}

// TestStateClassifier_ThinkingBeatsIdlePrompt guards against a regression
// where codex panes (and any agent whose UI chrome persists in the
// scrollback while busy) were classified as WAITING even while actively
// working. Codex keeps rendering its chevron input line and context status
// bar at all times, so those pattern matches appear alongside the real
// "Working (…)" / "esc to interrupt" spinner lines when the agent is
// busy. Whenever a positive thinking signal is present the classifier
// must trust it over the idle-prompt pattern.
func TestStateClassifier_ThinkingBeatsIdlePrompt(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Simulate a codex working scrollback: both idle chrome (chevron +
	// context status) AND positive thinking signals (working bullet +
	// esc-to-interrupt) are present. Velocity is low because the agent
	// is mid-tool-call and not streaming tokens.
	matches := []PatternMatch{
		{Pattern: "codex_chevron_prompt", Category: CategoryIdle, Priority: 92},
		{Pattern: "codex_context_left", Category: CategoryIdle, Priority: 96},
		{Pattern: "codex_working", State: StateThinking, Category: CategoryThinking, Priority: 115},
		{Pattern: "codex_esc_interrupt", State: StateThinking, Category: CategoryThinking, Priority: 115},
	}

	state, conf, trigger := sc.classifyState(0.2, matches)

	if state != StateThinking {
		t.Fatalf("expected THINKING when positive work signals are present alongside idle chrome, got %s (trigger=%q)", state, trigger)
	}
	if conf < 0.80 {
		t.Errorf("expected confidence >= 0.80 for thinking trigger, got %f", conf)
	}
	if trigger == "idle_prompt" {
		t.Errorf("idle_prompt trigger fired even though a thinking pattern was present: %s", trigger)
	}
}

// TestStateClassifier_IdleWhenNoThinkingSignal verifies the inverse:
// when only idle patterns match (no thinking patterns), the classifier
// must still return WAITING. This protects the common idle-codex path
// from being accidentally broken by the thinking-first reorder.
func TestStateClassifier_IdleWhenNoThinkingSignal(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Idle codex pane: chevron + context line, no working bullet.
	matches := []PatternMatch{
		{Pattern: "codex_chevron_prompt", Category: CategoryIdle, Priority: 92},
		{Pattern: "codex_context_left", Category: CategoryIdle, Priority: 96},
	}

	state, conf, trigger := sc.classifyState(0.0, matches)

	if state != StateWaiting {
		t.Fatalf("expected WAITING for idle codex pane without thinking signals, got %s (trigger=%q)", state, trigger)
	}
	if conf < 0.90 {
		t.Errorf("expected confidence >= 0.90 for idle_prompt trigger, got %f", conf)
	}
}

// TestStateClassifier_CodexWorkingScrollback exercises the full
// classification pipeline against a captured codex pane snapshot from an
// actively-working agent. Before the thinking-first reorder this
// returned WAITING; after the fix it must return THINKING.
func TestStateClassifier_CodexWorkingScrollback(t *testing.T) {

	// Verbatim-shape snapshot of a busy codex pane: UI chrome (chevron
	// and context status) is present, and so are the "Working" bullet
	// and "esc to interrupt" hint. This is exactly what `ntm activity`
	// previously misclassified as WAITING.
	content := "" +
		"• Working (4m 51s • esc to interrupt)\n" +
		"› Improve documentation i\n" +
		"  gpt-5.4 xhigh · 52% left · /data/projects/frankensqlite\n"

	lib := NewPatternLibrary()
	matches := lib.Match(content, "codex")

	// Sanity: both idle chrome and thinking signals should match so the
	// reorder fix is actually being exercised, not trivially bypassed.
	var sawIdle, sawThinking bool
	for _, m := range matches {
		if m.Category == CategoryIdle {
			sawIdle = true
		}
		if m.Category == CategoryThinking {
			sawThinking = true
		}
	}
	if !sawIdle {
		t.Fatalf("expected idle chrome to match on codex working snapshot; got %+v", matches)
	}
	if !sawThinking {
		t.Fatalf("expected thinking signal to match on codex working snapshot; got %+v", matches)
	}

	sc := NewStateClassifier("test", nil)
	state, _, trigger := sc.classifyState(0.0, matches)
	if state != StateThinking {
		t.Fatalf("codex working scrollback misclassified: got state=%s trigger=%q, want THINKING", state, trigger)
	}
}

// TestFilterThinkingToLive_DropsHistoricalBullets is the critical
// regression test for the stale-scrollback false positive observed on
// pane 7 during the frankensqlite swarm session: codex leaves
// "• Working (Xm Xs)" bullets in scrollback after a tool call completes.
// A classifier that naively runs CategoryThinking matches over the whole
// capture would keep a long-dead pane in THINKING forever. This test
// constructs a "historical working bullet above, idle chevron below"
// snapshot and verifies the live-window filter drops the stale match.
func TestFilterThinkingToLive_DropsHistoricalBullets(t *testing.T) {

	// Content: a completed tool call with its "• Working" bullet high
	// in scrollback, followed by 30+ lines of later output, ending in
	// an idle codex chevron. The bullet is 40 lines above the visible
	// bottom — well outside the 15-line live window.
	var b strings.Builder
	b.WriteString("• Working (7m 06s • esc to interrupt)\n")
	b.WriteString("  └ Read cursor.rs\n")
	b.WriteString("\n")
	for i := 0; i < 30; i++ {
		b.WriteString("    additional output line that scrolled past the live window\n")
	}
	b.WriteString("• I finished the exploration and have no more actions to run.\n")
	b.WriteString("\n")
	b.WriteString("›\n")
	b.WriteString("\n")
	b.WriteString("  gpt-5.4 xhigh · 47% left\n")
	content := b.String()

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")

	// Sanity: full-capture scan SHOULD see the historical working
	// bullet as a thinking match (this is the bug being fixed).
	sawHistoricalThinking := false
	for _, m := range full {
		if m.Category == CategoryThinking && m.Pattern == "codex_working" {
			sawHistoricalThinking = true
			break
		}
	}
	if !sawHistoricalThinking {
		t.Fatalf("expected historical codex_working match in full-capture scan (test premise broken); got %+v", full)
	}

	// Live-window scan must NOT see the bullet — it scrolled past.
	for _, m := range live {
		if m.Category == CategoryThinking && m.Pattern == "codex_working" {
			t.Fatalf("live-window scan unexpectedly saw historical codex_working bullet: %+v", live)
		}
	}

	// The filter should drop the stale thinking match entirely.
	filtered := filterCategoryToLive(full, live, CategoryThinking)
	for _, m := range filtered {
		if m.Category == CategoryThinking && m.Pattern == "codex_working" {
			t.Fatalf("filterCategoryToLive failed to drop stale codex_working match: %+v", filtered)
		}
	}

	// And now the full classifier run: with the stale bullet filtered,
	// classifyState should see only the idle chevron + context line
	// and return WAITING.
	sc := NewStateClassifier("test", nil)
	state, _, trigger := sc.classifyState(0.0, filtered)
	if state != StateWaiting {
		t.Fatalf("classifier returned %s (trigger=%q) on long-idle codex pane with historical Working bullet; want WAITING", state, trigger)
	}
}

// TestFilterThinkingToLive_KeepsCurrentBullets is the inverse of the
// stale-scrollback test: when the "• Working" bullet IS in the live
// window (i.e. the pane is actively in a tool call), the filter must
// keep it so the classifier still reports THINKING.
func TestFilterThinkingToLive_KeepsCurrentBullets(t *testing.T) {

	content := "" +
		"  Explored connection.rs\n" +
		"  Read shared_lock_table.rs\n" +
		"\n" +
		"• Working (23s • esc to interrupt)\n" +
		"› Improve documentation i\n" +
		"\n" +
		"  gpt-5.4 xhigh · 68% left · /data/projects/frankensqlite\n"

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")
	filtered := filterCategoryToLive(full, live, CategoryThinking)

	sawThinking := false
	for _, m := range filtered {
		if m.Category == CategoryThinking && m.Pattern == "codex_working" {
			sawThinking = true
			break
		}
	}
	if !sawThinking {
		t.Fatalf("live Working bullet was dropped by filterCategoryToLive: %+v", filtered)
	}

	sc := NewStateClassifier("test", nil)
	state, _, trigger := sc.classifyState(0.0, filtered)
	if state != StateThinking {
		t.Fatalf("classifier returned %s (trigger=%q) on live working pane; want THINKING", state, trigger)
	}
}

// TestFilterErrorToLiveWhenIdle_DropsHistoricalErrorAboveLivePrompt is the
// regression test for ntm#118: codex panes were reported as ERROR when a
// stale "failed" or "api error" line sat high in scrollback above a current
// chevron prompt. The classifier's unconditional ERROR-priority rule
// promoted the historical match over the live idle signal and pinned the
// pane to ERROR until a human poked it. The fix mirrors the existing
// CategoryThinking live-window filter: when the live tail contains an idle
// prompt and the error pattern only appears in the older scrollback,
// classifyState should land on WAITING.
func TestFilterErrorToLiveWithCurrentSignal_DropsHistoricalErrorAboveLivePrompt(t *testing.T) {
	// "failed" 40 lines above an idle codex chevron.
	var b strings.Builder
	b.WriteString("Error: failed to upload chunk 17 with: connection reset\n")
	b.WriteString("\n")
	for i := 0; i < 30; i++ {
		b.WriteString("    additional output line that scrolled past the live window\n")
	}
	b.WriteString("• I retried successfully and have no more actions to run.\n")
	b.WriteString("\n")
	b.WriteString("› Summarize recent commits\n")
	b.WriteString("\n")
	b.WriteString("  gpt-5.5 high · 47% left\n")
	content := b.String()

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")

	// Sanity: full-capture scan SHOULD see the historical failed_text
	// match (this is the bug being fixed).
	sawHistoricalError := false
	for _, m := range full {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			sawHistoricalError = true
			break
		}
	}
	if !sawHistoricalError {
		t.Fatalf("expected historical failed_text in full-capture scan (test premise broken); got %+v", full)
	}

	// Live-window scan must NOT see the failed_text — it scrolled past.
	for _, m := range live {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			t.Fatalf("live-window scan unexpectedly saw historical failed_text: %+v", live)
		}
	}

	// Live tail must contain the codex chevron (idle prompt) so the
	// debounce predicate fires.
	sawLiveIdle := false
	for _, m := range live {
		if m.Category == CategoryIdle {
			sawLiveIdle = true
			break
		}
	}
	if !sawLiveIdle {
		t.Fatalf("expected idle prompt in live tail (test premise broken); got %+v", live)
	}

	// The filter should drop the stale error match entirely.
	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	for _, m := range filtered {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			t.Fatalf("filterErrorToLiveWithCurrentSignal failed to drop stale failed_text: %+v", filtered)
		}
	}

	// And now the full classifier run: with the stale error filtered,
	// classifyState should see only the idle chevron + context line and
	// return WAITING.
	sc := NewStateClassifier("test", nil)
	state, _, trigger := sc.classifyState(0.0, filtered)
	if state != StateWaiting {
		t.Fatalf("classifier returned %s (trigger=%q) on idle codex pane with historical failed_text; want WAITING", state, trigger)
	}
}

// TestFilterErrorToLiveWhenIdle_KeepsFreshErrorInLiveTail is the inverse:
// when the failure is currently visible in the live tail (e.g. a fresh API
// error that just landed alongside the chevron), the filter must NOT drop
// it. The pane is genuinely in trouble and should classify as ERROR.
func TestFilterErrorToLiveWithCurrentSignal_KeepsFreshErrorInLiveTail(t *testing.T) {
	content := "" +
		"  Read connection.rs\n" +
		"  Edited connection.rs\n" +
		"\n" +
		"Error: failed to commit changes: write conflict\n" +
		"› Please fix the merge conflict and continue\n" +
		"\n" +
		"  gpt-5.5 high · ~/Developer/flywheel\n"

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")

	// Both error and idle prompt are in the live tail.
	sawLiveError := false
	sawLiveIdle := false
	for _, m := range live {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			sawLiveError = true
		}
		if m.Category == CategoryIdle {
			sawLiveIdle = true
		}
	}
	if !sawLiveError || !sawLiveIdle {
		t.Fatalf("test premise broken: liveError=%v liveIdle=%v live=%+v", sawLiveError, sawLiveIdle, live)
	}

	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	sawError := false
	for _, m := range filtered {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			sawError = true
			break
		}
	}
	if !sawError {
		t.Fatalf("filterErrorToLiveWithCurrentSignal dropped a fresh in-live-tail failed_text: %+v", filtered)
	}

	sc := NewStateClassifier("test", nil)
	state, _, _ := sc.classifyState(0.0, filtered)
	if state != StateError {
		t.Fatalf("classifier returned %s on fresh failed_text in live tail; want ERROR", state)
	}
}

// TestFilterErrorToLiveWhenIdle_NoIdlePromptKeepsHistoricalError ensures the
// debounce only fires when the live tail actually shows the pane is
// currently waiting at a prompt. A pane that is generating output (no idle
// match) with an error somewhere in the buffer should keep ERROR priority,
// since "no live prompt + historical error" is not the false-positive shape
// the issue describes — it could just be a stalled error mid-output.
func TestFilterErrorToLiveWithCurrentSignal_NoIdlePromptKeepsHistoricalError(t *testing.T) {
	var b strings.Builder
	b.WriteString("Error: failed to acquire lock on resource\n")
	for i := 0; i < 30; i++ {
		b.WriteString("    streaming output without an idle chrome line yet\n")
	}
	content := b.String()

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")

	// Premise: live tail has neither a fresh error nor an idle prompt.
	for _, m := range live {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			t.Fatalf("test premise broken: live tail unexpectedly contains failed_text; got %+v", live)
		}
		if m.Category == CategoryIdle {
			t.Fatalf("test premise broken: live tail unexpectedly contains an idle prompt; got %+v", live)
		}
	}

	// With no idle prompt in the live tail the filter must be a no-op
	// and the historical error must survive.
	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	sawError := false
	for _, m := range filtered {
		if m.Category == CategoryError && m.Pattern == "failed_text" {
			sawError = true
			break
		}
	}
	if !sawError {
		t.Fatalf("filterErrorToLiveWithCurrentSignal wrongly dropped historical error with no live idle prompt; got %+v", filtered)
	}
}

func TestFilterErrorToLiveWithCurrentSignal_GenericThinkingKeepsHistoricalError(t *testing.T) {
	full := []PatternMatch{
		{Pattern: "failed_text", Category: CategoryError},
		{Pattern: "processing_text", Category: CategoryThinking},
	}
	live := []PatternMatch{{Pattern: "processing_text", Category: CategoryThinking}}

	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	for _, match := range filtered {
		if match.Pattern == "failed_text" && match.Category == CategoryError {
			return
		}
	}
	t.Fatalf("generic thinking text discarded an ambiguous historical error: %+v", filtered)
}

func TestFilterErrorToLiveWithCurrentSignal_AuthoritativeWorkDropsHistoricalError(t *testing.T) {
	full := []PatternMatch{
		{Pattern: "failed_text", Category: CategoryError},
		{Pattern: "agy_esc_cancel", Category: CategoryThinking},
	}
	live := []PatternMatch{{Pattern: "agy_esc_cancel", Category: CategoryThinking}}

	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	for _, match := range filtered {
		if match.Pattern == "failed_text" && match.Category == CategoryError {
			t.Fatalf("authoritative live-work marker did not discard stale error: %+v", filtered)
		}
	}
}

func TestStateClassifier_AntigravityLiveFrames(t *testing.T) {
	idleOutput := `Antigravity

  >

  ? for shortcuts
  Gemini 4 Neon (XHigh)`
	idleClassifier := NewStateClassifier("agy-idle", &ClassifierConfig{AgentType: "agy"})
	idle, err := idleClassifier.ClassifyWithOutput(idleOutput)
	if err != nil {
		t.Fatalf("classify idle Antigravity frame: %v", err)
	}
	if idle.State != StateWaiting {
		t.Fatalf("idle Antigravity state = %s, want %s; patterns=%v", idle.State, StateWaiting, idle.DetectedPatterns)
	}

	var workingOutput strings.Builder
	workingOutput.WriteString("Error: failed to run an earlier tool\n")
	for i := 0; i < 20; i++ {
		workingOutput.WriteString("historical output outside the live window\n")
	}
	workingOutput.WriteString("⠹ Analyzing repository\n")
	workingOutput.WriteString("esc to cancel\n")
	workingOutput.WriteString("Gemini 4 Neon (XHigh)\n")
	workingClassifier := NewStateClassifier("agy-working", &ClassifierConfig{AgentType: "agy"})
	working, err := workingClassifier.ClassifyWithOutput(workingOutput.String())
	if err != nil {
		t.Fatalf("classify working Antigravity frame: %v", err)
	}
	if working.State != StateThinking {
		t.Fatalf("working Antigravity state = %s, want %s; patterns=%v", working.State, StateThinking, working.DetectedPatterns)
	}
}

func TestStateClassifierAntigravityCurrentRateLimitEvidence(t *testing.T) {
	t.Parallel()

	const background = ">\n? for shortcuts · Gemini 4 Neon · 1 task(s) · /tasks\n"
	const foreground = ">\nesc to cancel · Gemini 4 Neon\n"
	for _, tc := range []struct {
		name        string
		output      string
		wantState   AgentState
		wantLimited bool
		wantJobs    int
	}{
		{"background prose", "Reviewed rate limit handling and quota configuration.\n" + background, StateWaitingOnJob, false, 1},
		{"completed rate-limit tool result", "● Ran 1 command\n  Rate limit exceeded; retry in 60s\n" + background, StateWaitingOnJob, false, 1},
		{"completed API tool result", "● Ran 1 command\n  [API Error: 429 RESOURCE_EXHAUSTED: Quota exceeded]\n" + background, StateWaitingOnJob, false, 1},
		{"tool header before live window", "● Ran 1 command\n" + strings.Repeat("  checking configuration\n", 25) + "  Rate limit exceeded; retry in 60s\n" + background, StateWaitingOnJob, false, 1},
		{"background provider wall", "Quota exceeded; retry in 60s\n" + background, StateError, true, 1},
		{"ownerless provider wall after tool", "● Ran 1 command\n  docs mention rate limit\nQuota exceeded; retry in 60s\n" + background, StateError, true, 1},
		{"new foreground clears old wall", "Quota exceeded; retry in 60s\n" + foreground, StateThinking, false, 0},
		{"new wall below foreground", foreground + "Quota exceeded; retry in 60s\n", StateError, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Leave PatternLibrary unset to exercise production defaults.
			classifier := NewStateClassifier("%20", &ClassifierConfig{AgentType: "agy", PaneWidth: 160})
			got, err := classifier.ClassifyWithOutput(tc.output)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.wantState || got.RateLimited != tc.wantLimited || got.BackgroundJobCount != tc.wantJobs {
				t.Fatalf("activity = %+v, want state=%s rate_limited=%v background_jobs=%d",
					got, tc.wantState, tc.wantLimited, tc.wantJobs)
			}
		})
	}
}

func TestStateClassifierAntigravityBackgroundRateLimitRecovery(t *testing.T) {
	t.Parallel()

	const background = ">\n? for shortcuts · Gemini 4 Neon · 1 task(s) · /tasks\n"
	classifier := NewStateClassifier("%21", &ClassifierConfig{AgentType: "agy", PaneWidth: 160})
	blocked, err := classifier.ClassifyWithOutput("Quota exceeded; retry in 60s\n" + background)
	if err != nil {
		t.Fatal(err)
	}
	if blocked.State != StateError || !blocked.RateLimited {
		t.Fatalf("provider wall was not classified as rate-limited: %+v", blocked)
	}

	recovered, err := classifier.ClassifyWithOutput("The rate limit settings are documented.\n" + background)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.State != StateWaitingOnJob || recovered.RateLimited || recovered.BackgroundJobCount != 1 {
		t.Fatalf("current background work retained the previous error: %+v", recovered)
	}
}

// TestActivity_RateLimitedFlagFollowsLiveWindow asserts that the
// activity-level RateLimited flag stays consistent with the classified
// state when a stale rate-limit pattern scrolled above a current idle
// prompt: the pane has recovered and downstream consumers
// (resilience monitor, health surface) must no longer treat it as
// throttled. Without the fix, `rate_limit_text` matched anywhere in the
// capture would keep `RateLimited: true` even though `State: WAITING` —
// the resilience monitor would then continue applying rate-limit
// recovery against an already-healthy pane.
func TestActivity_RateLimitedFlagFollowsLiveWindow(t *testing.T) {
	var b strings.Builder
	b.WriteString("Error: rate limit exceeded — back off and retry\n")
	b.WriteString("\n")
	for i := 0; i < 30; i++ {
		b.WriteString("    additional output line that scrolled past the live window\n")
	}
	b.WriteString("• Recovered after rate-limit cooldown.\n")
	b.WriteString("\n")
	b.WriteString("› Continue the previous task\n")
	b.WriteString("\n")
	b.WriteString("  gpt-5.5 high · 47% left\n")
	content := b.String()

	lib := NewPatternLibrary()
	full := lib.Match(content, "codex")
	live := lib.Match(lastNLines(content, liveThinkingWindowLines), "codex")

	// Test premise: rate_limit_text only appears in `full`, not `live`,
	// and `live` carries an idle prompt (codex chevron) so the filter
	// debounce predicate fires.
	sawFullRateLimit := false
	for _, m := range full {
		if m.Pattern == "rate_limit_text" {
			sawFullRateLimit = true
			break
		}
	}
	if !sawFullRateLimit {
		t.Fatalf("test premise broken: rate_limit_text not in full-capture matches; got %+v", full)
	}
	for _, m := range live {
		if m.Pattern == "rate_limit_text" {
			t.Fatalf("test premise broken: rate_limit_text leaked into live-window matches; got %+v", live)
		}
	}
	sawLiveIdle := false
	for _, m := range live {
		if m.Category == CategoryIdle {
			sawLiveIdle = true
			break
		}
	}
	if !sawLiveIdle {
		t.Fatalf("test premise broken: no idle prompt in live tail; got %+v", live)
	}

	// Pre-filter: isRateLimitPatternMatch over the unfiltered set still
	// flags rate_limit_text — that's the inconsistent reading we no
	// longer want to see propagated.
	if !isRateLimitPatternMatch(full) {
		t.Fatalf("isRateLimitPatternMatch over `full` should still observe rate_limit_text (sanity)")
	}

	// Post-filter (what activity.go actually feeds the flag now): the
	// stale rate_limit_text is dropped, so the flag must read false.
	filtered := filterErrorToLiveWithCurrentSignal(full, live)
	if isRateLimitPatternMatch(filtered) {
		t.Fatalf("isRateLimitPatternMatch(filtered) returned true; rate_limit_text leaked through filter on a recovered pane: %+v", filtered)
	}

	// And the classifier on the filtered set must land on WAITING — the
	// pane is healthy.
	sc := NewStateClassifier("test", nil)
	state, _, trigger := sc.classifyState(0.0, filtered)
	if state != StateWaiting {
		t.Fatalf("classifier returned %s (trigger=%q); want WAITING for a recovered-from-rate-limit pane", state, trigger)
	}
}

// TestLastNLines covers the off-by-one edges of the helper that feeds
// the live-window thinking filter.
func TestLastNLines(t *testing.T) {

	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"empty", "", 5, ""},
		{"n_zero", "a\nb\nc", 0, "a\nb\nc"},
		{"n_negative", "a\nb\nc", -1, "a\nb\nc"},
		{"fewer_lines_than_window", "a\nb\nc", 10, "a\nb\nc"},
		{"exact_line_count", "a\nb\nc", 3, "a\nb\nc"},
		{"drop_leading", "a\nb\nc\nd\ne", 2, "d\ne"},
		{"trailing_newline_preserved", "a\nb\nc\n", 2, "c\n"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := lastNLines(tc.in, tc.n)
			if got != tc.want {
				t.Errorf("lastNLines(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

func TestStateClassifier_applyHysteresis_ErrorImmediate(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	// Set initial state
	sc.currentState = StateGenerating
	sc.stateSince = time.Now().Add(-time.Hour)

	// Error should transition immediately
	result := sc.applyHysteresis(StateError, 0.95, "test_error")

	if result != StateError {
		t.Errorf("expected immediate ERROR transition, got %s", result)
	}
	if sc.currentState != StateError {
		t.Errorf("current state should be ERROR")
	}
	if len(sc.stateHistory) != 1 {
		t.Errorf("expected 1 transition in history, got %d", len(sc.stateHistory))
	}
}

func TestStateClassifier_applyHysteresis_FirstClassificationImmediate(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	// First classification should transition immediately (except to UNKNOWN)
	// This ensures single-shot queries like PrintActivity get useful results
	result := sc.applyHysteresis(StateWaiting, 0.90, "idle_prompt")

	if result != StateWaiting {
		t.Errorf("expected immediate transition to WAITING on first classification, got %s", result)
	}
	if sc.currentState != StateWaiting {
		t.Errorf("current state should be WAITING, got %s", sc.currentState)
	}
	if len(sc.stateHistory) != 1 {
		t.Errorf("expected 1 transition in history, got %d", len(sc.stateHistory))
	}

	// After first classification, hysteresis should apply normally
	// Reset for second test
	sc2 := NewStateClassifier("test2", nil)

	// First call with GENERATING
	result = sc2.applyHysteresis(StateGenerating, 0.85, "high_velocity")
	if result != StateGenerating {
		t.Errorf("expected immediate GENERATING on first call, got %s", result)
	}

	// Second call with WAITING should NOT transition immediately (hysteresis)
	result = sc2.applyHysteresis(StateWaiting, 0.90, "idle_prompt")
	if result != StateGenerating {
		t.Errorf("expected hysteresis to keep GENERATING, got %s", result)
	}
	if sc2.pendingState != StateWaiting {
		t.Errorf("expected WAITING as pending state, got %s", sc2.pendingState)
	}
}

func TestStateClassifier_applyHysteresis_RequiresStability(t *testing.T) {
	sc := NewStateClassifier("test", &ClassifierConfig{
		HysteresisDuration: 2 * time.Second,
	})

	// Set initial state
	sc.currentState = StateGenerating

	// First call starts pending
	result := sc.applyHysteresis(StateWaiting, 0.90, "idle")
	if result != StateGenerating {
		t.Error("should stay in GENERATING until stable")
	}
	if sc.pendingState != StateWaiting {
		t.Error("should have WAITING as pending")
	}

	// Should still be GENERATING
	result = sc.applyHysteresis(StateWaiting, 0.90, "idle")
	if result != StateGenerating {
		t.Error("should still be GENERATING (hysteresis not elapsed)")
	}

	// Simulate time passing (set pendingSince to past)
	sc.pendingSince = time.Now().Add(-3 * time.Second)

	// Now should transition
	result = sc.applyHysteresis(StateWaiting, 0.90, "idle")
	if result != StateWaiting {
		t.Errorf("expected WAITING after hysteresis, got %s", result)
	}
}

func TestStateClassifier_recordTransition(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	// Record transitions up to max
	for i := 0; i < MaxStateHistory+5; i++ {
		sc.recordTransition(StateGenerating, StateWaiting, 0.90, "test")
	}

	// Should be capped at MaxStateHistory
	if len(sc.stateHistory) != MaxStateHistory {
		t.Errorf("expected %d transitions, got %d", MaxStateHistory, len(sc.stateHistory))
	}
}

func TestStateClassifier_CurrentState(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	if sc.CurrentState() != StateUnknown {
		t.Errorf("expected UNKNOWN, got %s", sc.CurrentState())
	}

	sc.currentState = StateGenerating
	if sc.CurrentState() != StateGenerating {
		t.Errorf("expected GENERATING, got %s", sc.CurrentState())
	}
}

func TestStateClassifier_Reset(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	// Add some state
	sc.currentState = StateGenerating
	sc.recordTransition(StateUnknown, StateGenerating, 0.85, "test")
	sc.pendingState = StateWaiting
	sc.lastPatterns = []string{"pattern1"}

	sc.Reset()

	if sc.currentState != StateUnknown {
		t.Errorf("expected UNKNOWN after reset")
	}
	if len(sc.stateHistory) != 0 {
		t.Error("expected empty history after reset")
	}
	if sc.pendingState != "" {
		t.Error("expected empty pending state after reset")
	}
	if sc.lastPatterns != nil {
		t.Error("expected nil patterns after reset")
	}
}

func TestStateClassifier_SetAgentType(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	sc.SetAgentType("codex")
	if sc.agentType != "codex" {
		t.Errorf("expected 'codex', got %s", sc.agentType)
	}
}

func TestStateClassifier_GetStateHistory(t *testing.T) {
	sc := NewStateClassifier("test", nil)

	sc.recordTransition(StateUnknown, StateGenerating, 0.85, "test1")
	sc.recordTransition(StateGenerating, StateWaiting, 0.90, "test2")

	history := sc.GetStateHistory()

	if len(history) != 2 {
		t.Errorf("expected 2 transitions, got %d", len(history))
	}

	// Modifying copy shouldn't affect original
	history = nil
	if len(sc.stateHistory) != 2 {
		t.Error("GetStateHistory should return a copy")
	}
}

func TestStateClassifier_StateDuration(t *testing.T) {
	sc := NewStateClassifier("test", nil)
	sc.stateSince = time.Now().Add(-10 * time.Second)

	duration := sc.StateDuration()

	// Should be approximately 10 seconds (allow some margin)
	if duration < 9*time.Second || duration > 11*time.Second {
		t.Errorf("expected ~10s duration, got %v", duration)
	}
}

func TestActivityMonitor_GetOrCreate(t *testing.T) {
	am := NewActivityMonitor(nil)

	sc1 := am.GetOrCreate("pane1")
	if sc1 == nil {
		t.Fatal("expected classifier, got nil")
	}

	sc2 := am.GetOrCreate("pane1")
	if sc1 != sc2 {
		t.Error("should return same classifier")
	}

	sc3 := am.GetOrCreate("pane2")
	if sc3 == sc1 {
		t.Error("should create new classifier for different pane")
	}
}

func TestActivityMonitor_Get(t *testing.T) {
	am := NewActivityMonitor(nil)

	// Non-existent
	if am.Get("nonexistent") != nil {
		t.Error("expected nil for non-existent")
	}

	am.GetOrCreate("pane1")
	if am.Get("pane1") == nil {
		t.Error("expected classifier")
	}
}

func TestActivityMonitor_Remove(t *testing.T) {
	am := NewActivityMonitor(nil)

	am.GetOrCreate("pane1")
	am.GetOrCreate("pane2")

	am.Remove("pane1")

	if am.Get("pane1") != nil {
		t.Error("pane1 should be removed")
	}
	if am.Get("pane2") == nil {
		t.Error("pane2 should still exist")
	}
}

func TestActivityMonitor_GetAllStates(t *testing.T) {
	am := NewActivityMonitor(nil)

	sc1 := am.GetOrCreate("pane1")
	sc2 := am.GetOrCreate("pane2")

	sc1.mu.Lock()
	sc1.currentState = StateGenerating
	sc1.mu.Unlock()

	sc2.mu.Lock()
	sc2.currentState = StateWaiting
	sc2.mu.Unlock()

	states := am.GetAllStates()

	if states["pane1"] != StateGenerating {
		t.Errorf("expected GENERATING, got %s", states["pane1"])
	}
	if states["pane2"] != StateWaiting {
		t.Errorf("expected WAITING, got %s", states["pane2"])
	}
}

func TestActivityMonitor_Clear(t *testing.T) {
	am := NewActivityMonitor(nil)

	am.GetOrCreate("pane1")
	am.GetOrCreate("pane2")

	am.Clear()

	if am.Count() != 0 {
		t.Errorf("expected 0 after clear, got %d", am.Count())
	}
}

func TestActivityMonitor_Count(t *testing.T) {
	am := NewActivityMonitor(nil)

	if am.Count() != 0 {
		t.Errorf("expected 0, got %d", am.Count())
	}

	am.GetOrCreate("pane1")
	am.GetOrCreate("pane2")

	if am.Count() != 2 {
		t.Errorf("expected 2, got %d", am.Count())
	}
}

// =============================================================================
// Activity API Tests
// =============================================================================

func TestActivityOptions(t *testing.T) {
	opts := ActivityOptions{
		Session:    "test-session",
		Panes:      []string{"1", "2"},
		AgentTypes: []string{"claude", "codex"},
	}

	if opts.Session != "test-session" {
		t.Errorf("expected session test-session, got %s", opts.Session)
	}
	if len(opts.Panes) != 2 {
		t.Errorf("expected 2 panes, got %d", len(opts.Panes))
	}
	if len(opts.AgentTypes) != 2 {
		t.Errorf("expected 2 agent types, got %d", len(opts.AgentTypes))
	}
}

func TestPrintActivityFailureReturnsTypedErrorAndRawJSON(t *testing.T) {
	stdout, err := captureStdout(t, func() error {
		return PrintActivity(ActivityOptions{Session: "ntm-activity-missing-session-for-test"})
	})
	if err == nil {
		t.Fatal("PrintActivity() error = nil, want typed terminal failure")
	}
	var response RobotResponse
	if json.Unmarshal([]byte(stdout), &response) != nil {
		t.Fatalf("stdout is not raw JSON: %q", stdout)
	}
	if response.Success || response.ErrorCode != ErrCodeSessionNotFound {
		t.Fatalf("response = %+v, want SESSION_NOT_FOUND", response)
	}
}

func TestResolveActivityPaneIDsSelectors(t *testing.T) {
	panes := []tmux.Pane{
		{ID: "%1", WindowIndex: 0, Index: 0},
		{ID: "%2", WindowIndex: 1, Index: 0},
	}
	selected, err := resolveActivityPaneIDs(panes, []string{"1", "1.0", "%2"})
	if err != nil {
		t.Fatalf("resolveActivityPaneIDs() error = %v", err)
	}
	if len(selected) != 1 {
		t.Fatalf("selected IDs = %v, want one deduplicated pane", selected)
	}
	if _, ok := selected["%2"]; !ok {
		t.Fatalf("selected IDs = %v, want %%2", selected)
	}
	if _, err := resolveActivityPaneIDs(panes, []string{"9.0"}); err == nil || paneSelectorRobotErrorCode(err) != ErrCodePaneNotFound {
		t.Fatalf("missing selector error = %v", err)
	}
	if _, err := resolveActivityPaneIDs(panes, []string{"1.x"}); err == nil || paneSelectorRobotErrorCode(err) != ErrCodeInvalidFlag {
		t.Fatalf("invalid selector error = %v", err)
	}
}

func TestActivityOutput(t *testing.T) {
	output := ActivityOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test",
		Agents:        []AgentActivityInfo{},
		Summary: ActivitySummary{
			TotalAgents: 0,
			ByState:     make(map[string]int),
		},
	}

	if !output.Success {
		t.Error("expected success to be true")
	}
	if output.Session != "test" {
		t.Errorf("expected session test, got %s", output.Session)
	}
}

func TestAgentActivityInfo(t *testing.T) {
	info := AgentActivityInfo{
		Pane:             "1",
		PaneIdx:          1,
		AgentType:        "claude",
		State:            "WAITING",
		Confidence:       0.85,
		Velocity:         0.0,
		DetectedPatterns: []string{"claude_prompt"},
	}

	if info.Pane != "1" {
		t.Errorf("expected pane 1, got %s", info.Pane)
	}
	if info.State != "WAITING" {
		t.Errorf("expected state WAITING, got %s", info.State)
	}
	if info.Confidence != 0.85 {
		t.Errorf("expected confidence 0.85, got %f", info.Confidence)
	}
}

// TestAgentActivityInfo_CaptureProvenance covers the per-pane capture
// metadata added for ntm#117 deferred item #1. The fields are additive
// and `omitempty`-tagged, so they must round-trip through JSON without
// breaking consumers that don't know about them; they must also identify
// pane-specific failures distinct from output-level source-health drops.
func TestAgentActivityInfo_CaptureProvenance(t *testing.T) {
	t.Run("live capture omits error and serializes provenance", func(t *testing.T) {
		info := AgentActivityInfo{
			Pane:                  "0",
			PaneIdx:               0,
			AgentType:             "claude",
			State:                 "WAITING",
			Confidence:            0.95,
			PanePID:               12345,
			CaptureCollectedAt:    "2026-05-03T20:30:00Z",
			CaptureProvenance:     "live",
			ObservationState:      "idle",
			ObservationFreshness:  "fresh",
			ObservationConfidence: 0.95,
			SafeToDispatch:        true,
		}
		blob, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		if !strings.Contains(s, `"capture_provenance":"live"`) {
			t.Errorf("expected capture_provenance=live in JSON, got %s", s)
		}
		if !strings.Contains(s, `"capture_collected_at":"2026-05-03T20:30:00Z"`) {
			t.Errorf("expected capture_collected_at in JSON, got %s", s)
		}
		if strings.Contains(s, "capture_error") {
			t.Errorf("happy-path live capture must omit capture_error, got %s", s)
		}
		if !strings.Contains(s, `"observation_freshness":"fresh"`) || !strings.Contains(s, `"safe_to_dispatch":true`) {
			t.Errorf("expected canonical observation metadata, got %s", s)
		}
	})

	t.Run("failed capture preserves error string", func(t *testing.T) {
		info := AgentActivityInfo{
			Pane:                 "1",
			PaneIdx:              1,
			AgentType:            "codex",
			State:                "UNKNOWN",
			PanePID:              6789,
			CaptureCollectedAt:   "2026-05-03T20:30:01Z",
			CaptureProvenance:    "unavailable",
			CaptureError:         "tmux capture-pane: pane not found",
			ObservationState:     "unknown",
			ObservationFreshness: "unavailable",
		}
		blob, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		if !strings.Contains(s, `"capture_provenance":"unavailable"`) {
			t.Errorf("expected capture_provenance=unavailable, got %s", s)
		}
		// CaptureCollectedAt is populated on the failure path too — that's
		// the load-bearing fact for a watchdog correlating the failure
		// with what was happening at that moment. Lock it down.
		if !strings.Contains(s, `"capture_collected_at":"2026-05-03T20:30:01Z"`) {
			t.Errorf("expected capture_collected_at on failure path, got %s", s)
		}
		if !strings.Contains(s, "tmux capture-pane: pane not found") {
			t.Errorf("expected capture_error preserved, got %s", s)
		}
		if strings.Contains(s, `"last_known_state"`) || strings.Contains(s, `"last_known_observed_at"`) {
			t.Errorf("one-shot activity output must not claim a persistent prior state, got %s", s)
		}
		if strings.Contains(s, `"safe_to_dispatch":true`) {
			t.Errorf("failed capture must remain fail-closed, got %s", s)
		}
	})

	t.Run("zero values omit all capture fields", func(t *testing.T) {
		info := AgentActivityInfo{Pane: "2", PaneIdx: 2, AgentType: "gemini", State: "WAITING"}
		blob, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		// Backwards-compat: a consumer pinned to the pre-#117 shape sees
		// nothing new in their JSON unless the producer populates the fields.
		for _, key := range []string{"capture_provenance", "capture_collected_at", "capture_error"} {
			if strings.Contains(s, key) {
				t.Errorf("zero-value AgentActivityInfo must omit %q (omitempty), got %s", key, s)
			}
		}
	})
}

// TestPaneOutput_CaptureProvenance mirrors the activity-side test above
// for `--robot-tail` (ntm#117 deferred item #1).
func TestPaneOutput_CaptureProvenance(t *testing.T) {
	t.Run("live capture", func(t *testing.T) {
		p := PaneOutput{
			Type:               "claude",
			State:              "active",
			Lines:              []string{"hello"},
			PanePID:            42,
			CaptureCollectedAt: "2026-05-03T20:31:00Z",
			CaptureProvenance:  "live",
		}
		blob, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		if !strings.Contains(s, `"capture_provenance":"live"`) {
			t.Errorf("expected capture_provenance=live, got %s", s)
		}
		if !strings.Contains(s, `"capture_collected_at":"2026-05-03T20:31:00Z"`) {
			t.Errorf("expected capture_collected_at in JSON, got %s", s)
		}
		if strings.Contains(s, "capture_error") {
			t.Errorf("happy path must omit capture_error, got %s", s)
		}
	})

	t.Run("failed capture", func(t *testing.T) {
		p := PaneOutput{
			Type:               "claude",
			State:              "unknown",
			Lines:              []string{},
			PanePID:            42,
			CaptureCollectedAt: "2026-05-03T20:31:01Z",
			CaptureProvenance:  "unavailable",
			CaptureError:       "exit status 1",
		}
		blob, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		if !strings.Contains(s, `"capture_provenance":"unavailable"`) {
			t.Errorf("expected capture_provenance=unavailable, got %s", s)
		}
		// CaptureCollectedAt is populated on the failure path too — locking
		// this down so a future refactor that drops it isn't silent.
		if !strings.Contains(s, `"capture_collected_at":"2026-05-03T20:31:01Z"`) {
			t.Errorf("expected capture_collected_at on failure path, got %s", s)
		}
		if !strings.Contains(s, "exit status 1") {
			t.Errorf("expected capture_error preserved, got %s", s)
		}
	})

	t.Run("zero values omit all capture fields", func(t *testing.T) {
		// Backwards-compat: a consumer pinned to the pre-#117 shape sees
		// nothing new in their JSON unless the producer populates the fields.
		p := PaneOutput{Type: "claude", State: "active", Lines: []string{}}
		blob, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		s := string(blob)
		for _, key := range []string{"capture_provenance", "capture_collected_at", "capture_error"} {
			if strings.Contains(s, key) {
				t.Errorf("zero-value PaneOutput must omit %q (omitempty), got %s", key, s)
			}
		}
	})
}

func TestActivitySummary(t *testing.T) {
	summary := ActivitySummary{
		TotalAgents: 4,
		ByState: map[string]int{
			"WAITING":    2,
			"GENERATING": 1,
			"ERROR":      1,
		},
	}

	if summary.TotalAgents != 4 {
		t.Errorf("expected 4 total agents, got %d", summary.TotalAgents)
	}
	if summary.ByState["WAITING"] != 2 {
		t.Errorf("expected 2 waiting, got %d", summary.ByState["WAITING"])
	}
}

func TestGenerateActivityHints(t *testing.T) {
	tests := []struct {
		name            string
		available       []string
		busy            []string
		problem         []string
		summary         ActivitySummary
		wantSummaryHas  string
		wantSuggestions int
	}{
		{
			name:      "no_agents",
			available: []string{},
			busy:      []string{},
			problem:   []string{},
			summary: ActivitySummary{
				TotalAgents: 0,
				ByState:     map[string]int{},
			},
			wantSummaryHas:  "No agents",
			wantSuggestions: 1,
		},
		{
			name:      "all_available",
			available: []string{"1", "2"},
			busy:      []string{},
			problem:   []string{},
			summary: ActivitySummary{
				TotalAgents: 2,
				ByState:     map[string]int{"WAITING": 2},
			},
			wantSummaryHas:  "2 available",
			wantSuggestions: 2, // "all idle" + "send work"
		},
		{
			name:      "all_busy",
			available: []string{},
			busy:      []string{"1", "2"},
			problem:   []string{},
			summary: ActivitySummary{
				TotalAgents: 2,
				ByState:     map[string]int{"GENERATING": 2},
			},
			wantSummaryHas:  "2 busy",
			wantSuggestions: 1, // "all busy"
		},
		{
			name:      "with_problems",
			available: []string{"1"},
			busy:      []string{"2"},
			problem:   []string{"3"},
			summary: ActivitySummary{
				TotalAgents: 3,
				ByState:     map[string]int{"WAITING": 1, "GENERATING": 1, "ERROR": 1},
			},
			wantSummaryHas:  "1 problems",
			wantSuggestions: 2, // "check error" + "send work"
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hints := generateActivityHints(tt.available, tt.busy, tt.problem, tt.summary)

			if hints == nil {
				t.Fatal("expected hints, got nil")
			}

			if tt.wantSummaryHas != "" && !strings.Contains(hints.Summary, tt.wantSummaryHas) {
				t.Errorf("expected summary to contain %q, got %q", tt.wantSummaryHas, hints.Summary)
			}

			if len(hints.SuggestedActions) < tt.wantSuggestions {
				t.Errorf("expected at least %d suggestions, got %d: %v",
					tt.wantSuggestions, len(hints.SuggestedActions), hints.SuggestedActions)
			}
		})
	}
}

func TestNormalizeAgentType(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"claude", "claude"},
		{"Claude", "claude"},
		{" Claude ", "claude"},
		{"cc", "claude"},
		{"claude-code", "claude"},
		{"codex", "codex"},
		{" CODEX ", "codex"},
		{"cod", "codex"},
		{"codex-cli", "codex"},
		{"gemini", "gemini"},
		{" Gemini ", "gemini"},
		{"gmi", "gemini"},
		{"gemini-cli", "gemini"},
		{"cursor", "cursor"},
		{" ws ", "windsurf"},
		{"Unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeAgentType(tt.input)
			if got != tt.want {
				t.Errorf("normalizeAgentType(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestActivityAgentHints(t *testing.T) {
	hints := &ActivityAgentHints{
		Summary:          "3 agents: 1 available, 1 busy, 1 problems",
		AvailableAgents:  []string{"1"},
		BusyAgents:       []string{"2"},
		ProblemAgents:    []string{"3"},
		SuggestedActions: []string{"Check error agents", "Send work"},
	}

	if hints.Summary == "" {
		t.Error("expected summary to be set")
	}
	if len(hints.AvailableAgents) != 1 {
		t.Errorf("expected 1 available agent, got %d", len(hints.AvailableAgents))
	}
	if len(hints.BusyAgents) != 1 {
		t.Errorf("expected 1 busy agent, got %d", len(hints.BusyAgents))
	}
	if len(hints.ProblemAgents) != 1 {
		t.Errorf("expected 1 problem agent, got %d", len(hints.ProblemAgents))
	}
}

// =============================================================================
// Edge Case Tests for Activity Detection
// =============================================================================

func TestVelocitySampleStruct(t *testing.T) {

	now := time.Now()
	sample := VelocitySample{
		Timestamp:  now,
		CharsAdded: 100,
		Velocity:   15.5,
	}

	if sample.Timestamp != now {
		t.Error("timestamp not set correctly")
	}
	if sample.CharsAdded != 100 {
		t.Errorf("expected 100 chars added, got %d", sample.CharsAdded)
	}
	if sample.Velocity != 15.5 {
		t.Errorf("expected velocity 15.5, got %f", sample.Velocity)
	}
}

func TestVelocitySampleZeroValues(t *testing.T) {

	var sample VelocitySample

	if !sample.Timestamp.IsZero() {
		t.Error("zero sample should have zero timestamp")
	}
	if sample.CharsAdded != 0 {
		t.Errorf("zero sample should have 0 chars, got %d", sample.CharsAdded)
	}
	if sample.Velocity != 0 {
		t.Errorf("zero sample should have 0 velocity, got %f", sample.Velocity)
	}
}

func TestStateTransitionStruct(t *testing.T) {

	transition := StateTransition{
		From:       StateGenerating,
		To:         StateWaiting,
		At:         time.Now(),
		Confidence: 0.95,
		Trigger:    "idle_prompt",
	}

	if transition.From != StateGenerating {
		t.Errorf("expected From GENERATING, got %s", transition.From)
	}
	if transition.To != StateWaiting {
		t.Errorf("expected To WAITING, got %s", transition.To)
	}
	if transition.Confidence != 0.95 {
		t.Errorf("expected confidence 0.95, got %f", transition.Confidence)
	}
	if transition.Trigger != "idle_prompt" {
		t.Errorf("expected trigger idle_prompt, got %s", transition.Trigger)
	}
}

func TestAgentStateConstants(t *testing.T) {

	// Verify all state constants have expected values
	states := map[AgentState]string{
		StateGenerating: "GENERATING",
		StateWaiting:    "WAITING",
		StateThinking:   "THINKING",
		StateError:      "ERROR",
		StateStalled:    "STALLED",
		StateUnknown:    "UNKNOWN",
	}

	for state, expected := range states {
		if string(state) != expected {
			t.Errorf("state %v should equal %q", state, expected)
		}
	}
}

func TestPatternCategoryConstants(t *testing.T) {

	categories := map[PatternCategory]string{
		CategoryIdle:       "idle",
		CategoryError:      "error",
		CategoryThinking:   "thinking",
		CategoryCompletion: "completion",
	}

	for cat, expected := range categories {
		if string(cat) != expected {
			t.Errorf("category %v should equal %q", cat, expected)
		}
	}
}

func TestClassifyState_StalledAfterGenerating(t *testing.T) {

	sc := NewStateClassifier("test", &ClassifierConfig{
		StallThreshold: 100 * time.Millisecond, // Very short for testing
	})

	// Observe real generation before aging its output timestamp. Quiet polls
	// may change currentState later, but do not complete the observed work.
	if _, err := sc.ClassifyWithOutput("baseline"); err != nil {
		t.Fatal(err)
	}
	sc.velocityTracker.LastCaptureAt = time.Now().Add(-time.Second)
	activity, err := sc.ClassifyWithOutput("baseline" + strings.Repeat(" output", 20))
	if err != nil || activity.State != StateGenerating {
		t.Fatalf("generation was not observed: activity=%+v err=%v", activity, err)
	}
	sc.mu.Lock()

	// Mock the velocity tracker's last output time to be old
	oldTime := time.Now().Add(-200 * time.Millisecond)
	sc.velocityTracker.Samples = []VelocitySample{
		{Timestamp: oldTime, CharsAdded: 100, Velocity: 50.0}, // Had output
	}
	sc.velocityTracker.LastCaptureAt = time.Now()
	sc.velocityTracker.lastOutputAt = oldTime
	sc.mu.Unlock()

	// Classify with 0 velocity and no patterns - should detect stall after generating
	state, conf, trigger := sc.classifyState(0, nil)

	if state != StateStalled {
		t.Errorf("expected STALLED state, got %s", state)
	}
	if conf < 0.7 {
		t.Errorf("expected confidence >= 0.7, got %f", conf)
	}
	if trigger != "stalled_after_generating" {
		t.Errorf("expected trigger 'stalled_after_generating', got %s", trigger)
	}
}

func TestClassifyState_IdleNoOutputNotGenerating(t *testing.T) {

	sc := NewStateClassifier("test", &ClassifierConfig{
		StallThreshold: 100 * time.Millisecond,
	})

	// Set current state to WAITING (not GENERATING)
	sc.mu.Lock()
	sc.currentState = StateWaiting

	// Mock old last output
	oldTime := time.Now().Add(-200 * time.Millisecond)
	sc.velocityTracker.Samples = []VelocitySample{
		{Timestamp: oldTime, CharsAdded: 100, Velocity: 50.0},
	}
	sc.velocityTracker.LastCaptureAt = time.Now()
	sc.mu.Unlock()

	// Classify with 0 velocity - should return WAITING, not STALLED
	state, _, trigger := sc.classifyState(0, nil)

	if state != StateWaiting {
		t.Errorf("expected WAITING state, got %s", state)
	}
	if trigger != "idle_no_output" {
		t.Errorf("expected trigger 'idle_no_output', got %s", trigger)
	}
}

func TestClassifyState_IdlePromptWithHighVelocity(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Idle prompt pattern detected but high velocity
	matches := []PatternMatch{{Pattern: "claude_prompt", Category: CategoryIdle}}

	// High velocity should mean GENERATING, not WAITING
	state, _, _ := sc.classifyState(20.0, matches)

	if state != StateGenerating {
		t.Errorf("expected GENERATING state with high velocity, got %s", state)
	}
}

func TestClassifyState_ErrorTakesPriority(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Multiple patterns including error
	matches := []PatternMatch{
		{Pattern: "claude_prompt", Category: CategoryIdle},
		{Pattern: "rate_limit", Category: CategoryError},
		{Pattern: "thinking_text", Category: CategoryThinking},
	}

	// Error should take priority even with high velocity
	state, conf, _ := sc.classifyState(50.0, matches)

	if state != StateError {
		t.Errorf("expected ERROR state, got %s", state)
	}
	if conf < 0.95 {
		t.Errorf("expected high confidence for error, got %f", conf)
	}
}

func TestApplyHysteresis_SameStateResetsPending(t *testing.T) {

	sc := NewStateClassifier("test", &ClassifierConfig{
		HysteresisDuration: time.Hour, // Long duration
	})

	// Set initial state
	sc.mu.Lock()
	sc.currentState = StateGenerating
	sc.pendingState = StateWaiting
	sc.pendingSince = time.Now().Add(-time.Minute)
	sc.mu.Unlock()

	// Apply hysteresis with same state as current
	result := sc.applyHysteresis(StateGenerating, 0.85, "test")

	if result != StateGenerating {
		t.Errorf("expected GENERATING, got %s", result)
	}
	if sc.pendingState != "" {
		t.Errorf("pending state should be reset, got %s", sc.pendingState)
	}
}

func TestApplyHysteresis_DifferentPendingState(t *testing.T) {

	sc := NewStateClassifier("test", &ClassifierConfig{
		HysteresisDuration: time.Hour,
	})

	// Set initial state
	sc.mu.Lock()
	sc.currentState = StateGenerating
	sc.pendingState = StateWaiting
	sc.pendingSince = time.Now()
	// Add a transition so we're past first classification
	sc.stateHistory = []StateTransition{{From: StateUnknown, To: StateGenerating}}
	sc.mu.Unlock()

	// Apply hysteresis with DIFFERENT state than pending
	result := sc.applyHysteresis(StateThinking, 0.80, "thinking")

	if result != StateGenerating {
		t.Errorf("expected GENERATING (unchanged), got %s", result)
	}
	if sc.pendingState != StateThinking {
		t.Errorf("pending should be THINKING, got %s", sc.pendingState)
	}
}

func TestRecordTransition_MaxHistoryBoundary(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Fill history to exactly MaxStateHistory - 1
	for i := 0; i < MaxStateHistory-1; i++ {
		sc.recordTransition(StateGenerating, StateWaiting, 0.90, "test")
	}

	if len(sc.stateHistory) != MaxStateHistory-1 {
		t.Errorf("expected %d transitions, got %d", MaxStateHistory-1, len(sc.stateHistory))
	}

	// Add one more (should be exactly at max)
	sc.recordTransition(StateWaiting, StateGenerating, 0.85, "boundary")

	if len(sc.stateHistory) != MaxStateHistory {
		t.Errorf("expected %d transitions at boundary, got %d", MaxStateHistory, len(sc.stateHistory))
	}

	// Add one more (should still be at max, oldest removed)
	sc.recordTransition(StateGenerating, StateError, 0.95, "overflow")

	if len(sc.stateHistory) != MaxStateHistory {
		t.Errorf("expected %d transitions after overflow, got %d", MaxStateHistory, len(sc.stateHistory))
	}
}

func TestAgentActivityStruct(t *testing.T) {

	now := time.Now()
	activity := AgentActivity{
		PaneID:           "cc_1",
		AgentType:        "claude",
		State:            StateGenerating,
		Confidence:       0.85,
		Velocity:         15.5,
		StateSince:       now,
		DetectedPatterns: []string{"pattern1", "pattern2"},
		LastOutput:       now.Add(-5 * time.Second),
		StateHistory: []StateTransition{
			{From: StateUnknown, To: StateGenerating},
		},
		PendingState: StateWaiting,
		PendingSince: now.Add(-time.Second),
	}

	if activity.PaneID != "cc_1" {
		t.Errorf("expected pane cc_1, got %s", activity.PaneID)
	}
	if activity.State != StateGenerating {
		t.Errorf("expected state GENERATING, got %s", activity.State)
	}
	if len(activity.DetectedPatterns) != 2 {
		t.Errorf("expected 2 patterns, got %d", len(activity.DetectedPatterns))
	}
	if len(activity.StateHistory) != 1 {
		t.Errorf("expected 1 history entry, got %d", len(activity.StateHistory))
	}
}

func TestClassifierConfigDefaults(t *testing.T) {

	// Nil config should use defaults
	sc := NewStateClassifier("test", nil)

	if sc.stallThreshold != DefaultStallThreshold {
		t.Errorf("expected default stall threshold, got %v", sc.stallThreshold)
	}
	if sc.hysteresisDuration != DefaultHysteresisDuration {
		t.Errorf("expected default hysteresis, got %v", sc.hysteresisDuration)
	}
	if sc.patternLibrary != DefaultLibrary {
		t.Error("expected default pattern library")
	}
}

func TestClassifierConfigCustomPatternLibrary(t *testing.T) {

	customLib := NewPatternLibrary()
	cfg := &ClassifierConfig{
		PatternLibrary: customLib,
	}

	sc := NewStateClassifier("test", cfg)

	if sc.patternLibrary != customLib {
		t.Error("expected custom pattern library")
	}
}

func TestActivityMonitorWithConfig(t *testing.T) {

	cfg := &ClassifierConfig{
		AgentType:          "claude",
		StallThreshold:     time.Minute,
		HysteresisDuration: 5 * time.Second,
	}

	am := NewActivityMonitor(cfg)
	sc := am.GetOrCreate("pane1")

	if sc.agentType != "claude" {
		t.Errorf("expected agent type claude, got %s", sc.agentType)
	}
	if sc.stallThreshold != time.Minute {
		t.Errorf("expected stall threshold 1m, got %v", sc.stallThreshold)
	}
}

func TestVelocityThresholdConstants(t *testing.T) {

	// Verify threshold ordering
	if VelocityHighThreshold <= VelocityMediumThreshold {
		t.Error("high threshold should be > medium threshold")
	}
	if VelocityMediumThreshold <= VelocityIdleThreshold {
		t.Error("medium threshold should be > idle threshold")
	}
}

func TestDefaultConstantValues(t *testing.T) {

	if DefaultMaxSamples != 10 {
		t.Errorf("expected DefaultMaxSamples=10, got %d", DefaultMaxSamples)
	}
	if DefaultStallThreshold != 30*time.Second {
		t.Errorf("expected DefaultStallThreshold=30s, got %v", DefaultStallThreshold)
	}
	if DefaultHysteresisDuration != 2*time.Second {
		t.Errorf("expected DefaultHysteresisDuration=2s, got %v", DefaultHysteresisDuration)
	}
	if MaxStateHistory != 20 {
		t.Errorf("expected MaxStateHistory=20, got %d", MaxStateHistory)
	}
}

func TestGenerateActivityHintsEdgeCases(t *testing.T) {

	tests := []struct {
		name         string
		available    []string
		busy         []string
		problem      []string
		summary      ActivitySummary
		checkSummary func(string) bool
	}{
		{
			name:      "single_available",
			available: []string{"1"},
			busy:      []string{},
			problem:   []string{},
			summary: ActivitySummary{
				TotalAgents: 1,
				ByState:     map[string]int{"WAITING": 1},
			},
			checkSummary: func(s string) bool { return strings.Contains(s, "1 available") },
		},
		{
			name:      "single_busy",
			available: []string{},
			busy:      []string{"1"},
			problem:   []string{},
			summary: ActivitySummary{
				TotalAgents: 1,
				ByState:     map[string]int{"GENERATING": 1},
			},
			checkSummary: func(s string) bool { return strings.Contains(s, "1 busy") },
		},
		{
			name:      "mixed_agents",
			available: []string{"1", "2"},
			busy:      []string{"3", "4", "5"},
			problem:   []string{"6"},
			summary: ActivitySummary{
				TotalAgents: 6,
				ByState:     map[string]int{"WAITING": 2, "GENERATING": 3, "ERROR": 1},
			},
			checkSummary: func(s string) bool {
				return strings.Contains(s, "2 available") &&
					strings.Contains(s, "3 busy") &&
					strings.Contains(s, "1 problems")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hints := generateActivityHints(tt.available, tt.busy, tt.problem, tt.summary)
			if !tt.checkSummary(hints.Summary) {
				t.Errorf("summary check failed: %s", hints.Summary)
			}
		})
	}
}

func TestNormalizeAgentTypeEdgeCases(t *testing.T) {

	tests := []struct {
		input string
		want  string
	}{
		{"", ""}, // Empty string stays empty
		{"CLAUDE", "claude"},
		{"CODEX", "codex"},
		{"GEMINI", "gemini"},
		{"CC", "claude"},
		{"COD", "codex"},
		{"GMI", "gemini"},
		{"  claude  ", "claude"},
		{"  Codex  ", "codex"},
		{"  gemini  ", "gemini"},
		{"  ws  ", "windsurf"},
		{"  Unknown  ", "unknown"},
		{"user", "user"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeAgentType(tt.input)
			if got != tt.want {
				t.Errorf("normalizeAgentType(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestActivityMonitorNilConfig(t *testing.T) {

	am := NewActivityMonitor(nil)

	// Should still work with nil config
	sc := am.GetOrCreate("pane1")
	if sc == nil {
		t.Fatal("expected classifier even with nil config")
	}

	// Should use defaults
	if sc.stallThreshold != DefaultStallThreshold {
		t.Errorf("expected default stall threshold")
	}
}

func TestActivityMonitorConcurrentAccess(t *testing.T) {

	am := NewActivityMonitor(nil)

	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func(idx int) {
			paneID := "pane_" + string(rune('0'+idx))
			sc := am.GetOrCreate(paneID)
			_ = sc.CurrentState()
			_ = am.GetAllStates()
			done <- true
		}(i)
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	if am.Count() != 10 {
		t.Errorf("expected 10 classifiers, got %d", am.Count())
	}
}

func TestStateClassifierConcurrentAccess(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func() {
			_ = sc.CurrentState()
			_ = sc.GetStateHistory()
			_ = sc.StateDuration()
			done <- true
		}()
	}

	for i := 0; i < 10; i++ {
		<-done
	}
}

func TestVelocityTrackerResetClearsPersistedBaseline(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "reset-store-pane"
	tracker := NewVelocityTracker(paneID, WithWatermarkStore(store))

	if _, err := tracker.UpdateWithOutput("persisted baseline"); err != nil {
		t.Fatalf("initial update failed: %v", err)
	}
	if tracker.baselineHash == "" {
		t.Fatal("expected baseline hash after initial update")
	}
	if tracker.baselineRuneCount == 0 {
		t.Fatal("expected baseline rune count after initial update")
	}

	tracker.Reset()

	if tracker.baselineHash != "" {
		t.Fatalf("baseline hash should be cleared after reset, got %q", tracker.baselineHash)
	}
	if tracker.baselineRuneCount != 0 {
		t.Fatalf("baseline rune count should be 0 after reset, got %d", tracker.baselineRuneCount)
	}

	wm, err := store.GetWatermark(WatermarkTypeVelocity, paneID)
	if err != nil {
		t.Fatalf("get watermark after reset: %v", err)
	}
	if wm == nil {
		t.Fatal("expected watermark to exist after reset")
	}
	if wm.BaselineHash != "" {
		t.Fatalf("persisted baseline hash should be cleared after reset, got %q", wm.BaselineHash)
	}
	if wm.BaselineCursor == nil || *wm.BaselineCursor != 0 {
		t.Fatalf("persisted baseline cursor should be 0 after reset, got %v", wm.BaselineCursor)
	}
	if wm.LastTs != nil {
		t.Fatalf("persisted last timestamp should be cleared after reset, got %v", *wm.LastTs)
	}

	restarted := NewVelocityTracker(paneID, WithWatermarkStore(store))
	if restarted.baselineHash != "" {
		t.Fatalf("restarted tracker should not restore a baseline hash after reset, got %q", restarted.baselineHash)
	}
	if restarted.baselineRuneCount != 0 {
		t.Fatalf("restarted tracker should not restore a baseline rune count after reset, got %d", restarted.baselineRuneCount)
	}
}

func TestClassifyStateVelocityBoundaries(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Test exactly at VelocityHighThreshold
	// At boundary: 10.0 > 10.0 is false, but 10.0 > 2.0 (medium) is true
	// So it's GENERATING but via medium threshold (0.70 conf, not 0.85)
	state, conf, _ := sc.classifyState(VelocityHighThreshold, nil)
	if state != StateGenerating {
		t.Errorf("at exact high threshold, expected GENERATING via medium path, got %s", state)
	}
	if conf != 0.70 {
		t.Errorf("at exact high threshold, expected 0.70 confidence (medium), got %f", conf)
	}

	// Test just above VelocityHighThreshold
	state, _, _ = sc.classifyState(VelocityHighThreshold+0.1, nil)
	if state != StateGenerating {
		t.Errorf("expected GENERATING above high threshold, got %s", state)
	}

	// Test exactly at VelocityMediumThreshold
	// At exactly medium, should not be generating (need > not >=)
	state, _, _ = sc.classifyState(VelocityMediumThreshold, nil)
	if state == StateGenerating {
		t.Errorf("at exact medium threshold, should not be GENERATING (uses > not >=), got %s", state)
	}

	// Test just above VelocityMediumThreshold
	state, _, _ = sc.classifyState(VelocityMediumThreshold+0.1, nil)
	if state != StateGenerating {
		t.Errorf("expected GENERATING above medium threshold, got %s", state)
	}
}

func TestClassifyStateIdleAtBoundary(t *testing.T) {

	sc := NewStateClassifier("test", nil)

	// Idle prompt pattern with velocity exactly at idle threshold
	matches := []PatternMatch{{Pattern: "claude_prompt", Category: CategoryIdle}}

	// At exact boundary WITH idle prompt, should NOT be waiting
	// The condition is `velocity < VelocityIdleThreshold` (strictly less than)
	// So at exactly 1.0, with 1.0 < 1.0 being false, we should not get WAITING
	state, _, _ := sc.classifyState(VelocityIdleThreshold, matches)
	if state == StateWaiting {
		t.Errorf("at exact idle threshold with prompt, should not be WAITING (uses < not <=), got %s", state)
	}

	// With idle prompt and below threshold
	state, _, _ = sc.classifyState(VelocityIdleThreshold-0.1, matches)
	if state != StateWaiting {
		t.Errorf("expected WAITING with idle prompt below threshold, got %s", state)
	}
}

// =============================================================================
// Restart-Safe Baseline Tests (bd-j9jo3.4.3)
// =============================================================================

// mockWatermarkStore implements WatermarkStore for testing.
type mockWatermarkStore struct {
	watermarks map[string]*state.OutputWatermark
}

func newMockWatermarkStore() *mockWatermarkStore {
	return &mockWatermarkStore{
		watermarks: make(map[string]*state.OutputWatermark),
	}
}

func (m *mockWatermarkStore) GetWatermark(wmType, scope string) (*state.OutputWatermark, error) {
	key := wmType + ":" + scope
	return m.watermarks[key], nil
}

func (m *mockWatermarkStore) SetWatermark(wm *state.OutputWatermark) error {
	key := wm.WatermarkType + ":" + wm.Scope
	m.watermarks[key] = wm
	return nil
}

func TestVelocityTracker_RestartSafeBaseline_UnchangedContent(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "test-pane-unchanged"

	// Simulate pre-restart: create tracker, add some output, persist
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	content1 := "Hello world content"
	sample1, err := tracker1.UpdateWithOutput(content1)
	if err != nil {
		t.Fatalf("initial update failed: %v", err)
	}
	// First sample establishes baseline, no delta reported
	if sample1.CharsAdded != 0 {
		t.Errorf("first sample should establish baseline with charsAdded=0, got %d", sample1.CharsAdded)
	}

	// Second update with more content
	content2 := "Hello world content - more stuff"
	sample2, err := tracker1.UpdateWithOutput(content2)
	if err != nil {
		t.Fatalf("second update failed: %v", err)
	}
	// Should detect new chars
	expectedGrowth := len(content2) - len(content1)
	if sample2.CharsAdded != expectedGrowth {
		t.Errorf("second sample should have charsAdded=%d, got %d", expectedGrowth, sample2.CharsAdded)
	}

	// Now simulate restart: create new tracker with same store and paneID
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))

	// First post-restart update with UNCHANGED content
	sample3, err := tracker2.UpdateWithOutput(content2)
	if err != nil {
		t.Fatalf("post-restart update failed: %v", err)
	}

	// Critical: should NOT show spurious activity (charsAdded should be 0)
	if sample3.CharsAdded != 0 {
		t.Errorf("post-restart with unchanged content should have 0 charsAdded, got %d", sample3.CharsAdded)
	}
}

func TestVelocityTracker_RestartSafeBaseline_ChangedContent(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "test-pane-changed"

	// Pre-restart: establish baseline
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput("Initial content before restart")

	// Simulate restart with different content (buffer was scrolled/reset)
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	sample, err := tracker2.UpdateWithOutput("Completely different content after restart")
	if err != nil {
		t.Fatalf("post-restart update failed: %v", err)
	}

	// Buffer reset: should NOT show activity (fresh baseline)
	if sample.CharsAdded != 0 {
		t.Errorf("post-restart with buffer reset should have 0 charsAdded, got %d", sample.CharsAdded)
	}
}

func TestVelocityTracker_RestartSafeBaseline_NoStore(t *testing.T) {

	// Tracker without store should work normally (no persistence)
	tracker := NewVelocityTracker("no-store-pane")
	content1 := "First content"
	sample1, err := tracker.UpdateWithOutput(content1)
	if err != nil {
		t.Fatalf("first update failed: %v", err)
	}
	// First sample establishes baseline, no delta reported
	if sample1.CharsAdded != 0 {
		t.Errorf("first sample should establish baseline with charsAdded=0, got %d", sample1.CharsAdded)
	}

	content2 := "First content plus more"
	sample2, err := tracker.UpdateWithOutput(content2)
	if err != nil {
		t.Fatalf("second update failed: %v", err)
	}
	expectedGrowth := len(content2) - len(content1)
	if sample2.CharsAdded != expectedGrowth {
		t.Errorf("second sample should have charsAdded=%d, got %d", expectedGrowth, sample2.CharsAdded)
	}
}

func TestVelocityTracker_RestartSafeBaseline_VelocityAcrossRestart(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "test-pane-velocity"

	// Pre-restart
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput("Content before restart")

	// Simulate restart (new tracker)
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))

	// Post-restart update with unchanged content
	sample, _ := tracker2.UpdateWithOutput("Content before restart")

	// Velocity should be 0 on first post-restart sample
	// (we don't compute velocity across restart boundary as the time gap is meaningless)
	if sample.Velocity != 0 {
		t.Errorf("velocity across restart boundary should be 0, got %f", sample.Velocity)
	}
}

func TestVelocityTracker_RestartSafeBaseline_WithGrowth(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "test-pane-growth"

	// Pre-restart: establish baseline with 20 chars
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput("12345678901234567890") // 20 chars

	// Simulate restart
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))

	// Post-restart: content grew by 5 chars (same prefix, new suffix)
	sample, err := tracker2.UpdateWithOutput("1234567890123456789012345") // 25 chars
	if err != nil {
		t.Fatalf("post-restart update failed: %v", err)
	}

	// Hash differs (content changed), so buffer reset semantics apply
	// This is treated as a fresh baseline, not growth
	if sample.CharsAdded != 0 {
		// Because hash changed, we treat it as buffer reset
		t.Errorf("hash mismatch should trigger buffer reset semantics (0 charsAdded), got %d", sample.CharsAdded)
	}
}

func TestStateClassifier_WithWatermarkStore(t *testing.T) {

	store := newMockWatermarkStore()
	cfg := &ClassifierConfig{
		WatermarkStore: store,
	}

	sc := NewStateClassifier("classifier-pane", cfg)

	// Use ClassifyWithOutput to trigger velocity tracker update
	_, err := sc.ClassifyWithOutput("Some classifier output")
	if err != nil {
		t.Fatalf("classify failed: %v", err)
	}

	// Verify watermark was persisted via classifier
	wm, _ := store.GetWatermark(WatermarkTypeVelocity, "classifier-pane")
	if wm == nil {
		t.Error("watermark should have been persisted via classifier's velocity tracker")
	}
}

// =============================================================================
// Focused Restart Tests for bd-j9jo3.4.3
// These tests isolate specific restart scenarios without entangling first-sample
// baseline establishment behavior.
// =============================================================================

// TestVelocityTracker_PostRestartUnchangedContent_CharsAddedZero verifies that
// when content is unchanged after restart, CharsAdded is 0 (no false positive delta).
// This is the critical test for bd-j9jo3.4.3 restart-safe baselines.
func TestVelocityTracker_PostRestartUnchangedContent_CharsAddedZero(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "restart-delta-unchanged"
	content := "Stable output that persists across restart"

	// Pre-restart: establish baseline (ignore first sample's CharsAdded - that's a separate issue)
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput(content)

	// Verify baseline was persisted
	wm, err := store.GetWatermark(WatermarkTypeVelocity, paneID)
	if err != nil || wm == nil {
		t.Fatalf("baseline should have been persisted: err=%v, wm=%v", err, wm)
	}
	if wm.BaselineHash == "" {
		t.Fatal("BaselineHash should be set after first update")
	}

	// Simulate restart: create new tracker with same store
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))

	// Post-restart: same content as before
	sample, err := tracker2.UpdateWithOutput(content)
	if err != nil {
		t.Fatalf("post-restart update failed: %v", err)
	}

	// CRITICAL: CharsAdded should be 0 (content unchanged, no false positive)
	if sample.CharsAdded != 0 {
		t.Errorf("post-restart unchanged content: expected CharsAdded=0, got %d (false positive delta)", sample.CharsAdded)
	}

	// Velocity should also be 0 (don't compute velocity across restart boundary)
	if sample.Velocity != 0 {
		t.Errorf("post-restart unchanged content: expected Velocity=0, got %f", sample.Velocity)
	}
}

// TestVelocityTracker_PostRestartClearedBuffer_CharsAddedZero verifies that
// when buffer is cleared/reset between restarts, CharsAdded is 0 (no spurious transition).
// A cleared buffer means hash mismatch, so it should treat current content as fresh baseline.
func TestVelocityTracker_PostRestartClearedBuffer_CharsAddedZero(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "restart-delta-cleared"

	// Pre-restart: establish baseline with substantial content
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput("Long output that was visible before restart with lots of text")

	// Simulate restart: buffer was cleared (e.g., tmux pane was reset, new shell started)
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	sample, err := tracker2.UpdateWithOutput("$") // Just a prompt, buffer cleared

	if err != nil {
		t.Fatalf("post-restart update failed: %v", err)
	}

	// CharsAdded should be 0 (fresh baseline after buffer reset, not spurious activity)
	if sample.CharsAdded != 0 {
		t.Errorf("post-restart cleared buffer: expected CharsAdded=0, got %d (spurious transition)", sample.CharsAdded)
	}
}

// TestVelocityTracker_PostRestartGrowingContent_CorrectDelta verifies that
// after restart, if content grows compared to persisted baseline, delta is correct.
func TestVelocityTracker_PostRestartGrowingContent_CorrectDelta(t *testing.T) {

	store := newMockWatermarkStore()
	paneID := "restart-delta-growth"
	baseContent := "Initial output"
	grownContent := "Initial output plus more text"

	// Pre-restart: establish baseline
	tracker1 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	_, _ = tracker1.UpdateWithOutput(baseContent)

	// Simulate restart with same content initially
	tracker2 := NewVelocityTracker(paneID, WithWatermarkStore(store))
	sample1, _ := tracker2.UpdateWithOutput(baseContent) // unchanged

	// First post-restart should be 0 (unchanged)
	if sample1.CharsAdded != 0 {
		t.Errorf("first post-restart (unchanged): expected CharsAdded=0, got %d", sample1.CharsAdded)
	}

	// Now content grows
	sample2, err := tracker2.UpdateWithOutput(grownContent)
	if err != nil {
		t.Fatalf("growth update failed: %v", err)
	}

	// Growth should be detected normally
	expectedGrowth := len(grownContent) - len(baseContent) // " plus more text" = 16 chars
	if sample2.CharsAdded != expectedGrowth {
		t.Errorf("post-restart growth: expected CharsAdded=%d, got %d", expectedGrowth, sample2.CharsAdded)
	}
}

// TestVelocityTracker_FirstSampleBaseline_ZeroCharsAdded verifies that
// the very first sample in a fresh tracker (no prior baseline) has CharsAdded=0.
// This is distinct from restart scenarios - it's about establishing a clean baseline.
func TestVelocityTracker_FirstSampleBaseline_ZeroCharsAdded(t *testing.T) {

	// No store - truly fresh tracker
	tracker := NewVelocityTracker("first-sample-test")
	sample, err := tracker.UpdateWithOutput("First ever content")
	if err != nil {
		t.Fatalf("first update failed: %v", err)
	}

	// First sample should establish baseline, not report delta
	// (comparing against nothing should not count as "all chars added")
	if sample.CharsAdded != 0 {
		t.Errorf("first sample (no prior baseline): expected CharsAdded=0, got %d (should establish baseline, not report delta)", sample.CharsAdded)
	}

	// Velocity should also be 0
	if sample.Velocity != 0 {
		t.Errorf("first sample (no prior baseline): expected Velocity=0, got %f", sample.Velocity)
	}
}

// =============================================================================
// Durable output-change sequence tests (#246)
// =============================================================================

func TestAdvanceOutputSequenceContract(t *testing.T) {
	store := newMockWatermarkStore()
	scope := outputSeqScope("proj", "%3")
	now := time.Now().UTC()

	// First observation establishes a baseline: sequence 0, fresh epoch,
	// no change timestamp.
	first, err := advanceOutputSequence(store, scope, computeContentHash("hello"), now)
	if err != nil {
		t.Fatalf("first observation error = %v", err)
	}
	if first == nil || first.Epoch == "" {
		t.Fatalf("first observation = %+v, want fresh epoch", first)
	}
	if first.Sequence != 0 || first.ChangedAt != "" {
		t.Errorf("first observation = %+v, want sequence 0 with no changed_at", first)
	}

	// Repeated observation of unchanged content stays stable.
	same, err := advanceOutputSequence(store, scope, computeContentHash("hello"), now.Add(time.Second))
	if err != nil {
		t.Fatalf("stable observation error = %v", err)
	}
	if same.Sequence != 0 || same.Epoch != first.Epoch {
		t.Errorf("stable observation = %+v, want unchanged sequence and epoch", same)
	}

	// A real content change advances the sequence within the same epoch.
	changed, err := advanceOutputSequence(store, scope, computeContentHash("hello world"), now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("changed observation error = %v", err)
	}
	if changed.Sequence != 1 || changed.Epoch != first.Epoch {
		t.Errorf("changed observation = %+v, want sequence 1 in epoch %s", changed, first.Epoch)
	}
	if changed.ChangedAt == "" {
		t.Error("changed observation missing changed_at")
	}

	// Stability again after the change.
	stable, err := advanceOutputSequence(store, scope, computeContentHash("hello world"), now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("post-change stable observation error = %v", err)
	}
	if stable.Sequence != 1 {
		t.Errorf("post-change stable sequence = %d, want 1", stable.Sequence)
	}

	// A second change keeps advancing monotonically.
	again, err := advanceOutputSequence(store, scope, computeContentHash("more"), now.Add(4*time.Second))
	if err != nil {
		t.Fatalf("second change error = %v", err)
	}
	if again.Sequence != 2 {
		t.Errorf("second change sequence = %d, want 2", again.Sequence)
	}
}

func TestAdvanceOutputSequenceSurvivesRestartAndRotatesEpochOnReset(t *testing.T) {
	store := newMockWatermarkStore()
	scope := outputSeqScope("proj", "%7")
	now := time.Now().UTC()

	first, err := advanceOutputSequence(store, scope, computeContentHash("a"), now)
	if err != nil {
		t.Fatalf("baseline error = %v", err)
	}
	if _, err := advanceOutputSequence(store, scope, computeContentHash("b"), now.Add(time.Second)); err != nil {
		t.Fatalf("change error = %v", err)
	}

	// "Producer restart": a fresh observer over the same durable store must
	// continue the same epoch and sequence rather than resetting.
	restarted, err := advanceOutputSequence(store, scope, computeContentHash("b"), now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("restart observation error = %v", err)
	}
	if restarted.Epoch != first.Epoch || restarted.Sequence != 1 {
		t.Errorf("restart observation = %+v, want epoch %s sequence 1", restarted, first.Epoch)
	}

	// State store reset (row lost): a NEW epoch is minted so consumers can
	// detect the discontinuity instead of comparing incomparable sequences.
	fresh := newMockWatermarkStore()
	reset, err := advanceOutputSequence(fresh, scope, computeContentHash("b"), now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("reset observation error = %v", err)
	}
	if reset.Epoch == first.Epoch {
		t.Error("epoch survived a state reset; want a fresh epoch")
	}
	if reset.Sequence != 0 {
		t.Errorf("reset sequence = %d, want 0", reset.Sequence)
	}
}

func TestAdvanceOutputSequenceNilStoreDegrades(t *testing.T) {
	info, err := advanceOutputSequence(nil, "s|%1", computeContentHash("x"), time.Now())
	if err != nil || info != nil {
		t.Fatalf("nil store = (%+v, %v), want (nil, nil)", info, err)
	}
}

func TestOutputSequenceScopesAreIndependent(t *testing.T) {
	store := newMockWatermarkStore()
	now := time.Now().UTC()

	a1, _ := advanceOutputSequence(store, outputSeqScope("s", "%1"), computeContentHash("a"), now)
	b1, _ := advanceOutputSequence(store, outputSeqScope("s", "%2"), computeContentHash("a"), now)
	if a1.Epoch == b1.Epoch {
		t.Error("distinct scopes share an epoch; want independent epochs")
	}

	// Advancing one scope must not move the other.
	a2, _ := advanceOutputSequence(store, outputSeqScope("s", "%1"), computeContentHash("b"), now.Add(time.Second))
	b2, _ := advanceOutputSequence(store, outputSeqScope("s", "%2"), computeContentHash("a"), now.Add(time.Second))
	if a2.Sequence != 1 {
		t.Errorf("scope A sequence = %d, want 1", a2.Sequence)
	}
	if b2.Sequence != 0 {
		t.Errorf("scope B sequence = %d, want 0", b2.Sequence)
	}
}

// TestObserveActivityStateSurvivesOneShotProcesses pins ntm#301: a StateClassifier
// is per-process, so a one-shot `ntm activity` reported every state as brand
// new. The durable watermark must hold state_since steady while the state is
// unchanged, and move it only when the state actually changes.
func TestObserveActivityStateSurvivesOneShotProcesses(t *testing.T) {
	store := newMockWatermarkStore()
	started := time.Date(2026, 9, 3, 11, 30, 0, 0, time.UTC)
	scope := "agent-factory|%9|4242"

	first, err := ObserveActivityState(store, scope, StateWaiting, started)
	if err != nil {
		t.Fatalf("first observation: %v", err)
	}
	second, err := ObserveActivityState(store, scope, StateWaiting, started.Add(37*time.Second))
	if err != nil {
		t.Fatalf("second observation: %v", err)
	}
	if !first.Equal(started) || !second.Equal(started) {
		t.Fatalf("stable WAITING state_since = %v then %v, want %v both times", first, second, started)
	}

	changedAt := started.Add(38 * time.Second)
	changed, err := ObserveActivityState(store, scope, StateThinking, changedAt)
	if err != nil {
		t.Fatalf("changed observation: %v", err)
	}
	if !changed.Equal(changedAt) {
		t.Fatalf("THINKING state_since = %v, want the transition time %v", changed, changedAt)
	}
	stableAgain, err := ObserveActivityState(store, scope, StateThinking, changedAt.Add(time.Minute))
	if err != nil {
		t.Fatalf("stable THINKING observation: %v", err)
	}
	if !stableAgain.Equal(changedAt) {
		t.Fatalf("stable THINKING state_since = %v, want %v", stableAgain, changedAt)
	}

	// A different pane lifetime must not inherit that age.
	other, err := ObserveActivityState(store, "agent-factory|%9|5252", StateThinking, changedAt.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("other-scope observation: %v", err)
	}
	if other.Equal(changedAt) {
		t.Fatal("a new pane PID inherited the previous pane's state age")
	}
}

// TestObserveActivityStateWithoutStore keeps the degradation path honest: with
// no runtime store the caller still gets a usable timestamp, never a zero time.
func TestObserveActivityStateWithoutStore(t *testing.T) {
	at := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	got, err := ObserveActivityState(nil, "s|%1|1", StateWaiting, at)
	if err != nil {
		t.Fatalf("nil store: %v", err)
	}
	if !got.Equal(at) {
		t.Fatalf("nil store state_since = %v, want %v", got, at)
	}
	if got, err := ObserveActivityState(nil, "s|%1|1", StateWaiting, time.Time{}); err != nil || got.IsZero() {
		t.Fatalf("zero observedAt must be filled in: %v, %v", got, err)
	}
}

// TestObserveActivityStateIgnoresFutureWatermark guards against a corrupt or
// clock-skewed watermark producing a negative age.
func TestObserveActivityStateIgnoresFutureWatermark(t *testing.T) {
	store := newMockWatermarkStore()
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	if err := store.SetWatermark(&state.OutputWatermark{
		WatermarkType: WatermarkTypeActivityState,
		Scope:         "s|%1|1",
		LastTs:        &future,
		Consumer:      string(StateWaiting),
	}); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}
	got, err := ObserveActivityState(store, "s|%1|1", StateWaiting, now)
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if !got.Equal(now) {
		t.Fatalf("future watermark state_since = %v, want the observation time %v", got, now)
	}
}

// TestStateClassifierLimitsTransientMarkersToVisiblePane pins the other half of
// ntm#301: a capture includes scrollback, so on a short pane a codex "Working"
// spinner that has scrolled off must not keep the pane in THINKING.
func TestStateClassifierLimitsTransientMarkersToVisiblePane(t *testing.T) {
	const offscreenSpinner = "• Working (12s • Esc to interrupt)\n" +
		"historical output\n" +
		"more historical output\n" +
		"\n" +
		"▌ Ask Codex to do something\n" +
		"›\n" +
		"  ⏎ send   ⌃J newline   ⌃T transcript   ⌃C quit\n"

	idle := NewStateClassifier("%9", &ClassifierConfig{AgentType: "codex", PaneWidth: 80, PaneHeight: 4})
	activity, err := idle.ClassifyWithOutput(offscreenSpinner)
	if err != nil {
		t.Fatalf("idle classification: %v", err)
	}
	if activity.State != StateWaiting {
		t.Fatalf("off-screen spinner classified %s, want %s", activity.State, StateWaiting)
	}

	const onscreenSpinner = "historical output\n" +
		"• Working (12s • Esc to interrupt)\n" +
		"▌ Ask Codex to do something\n" +
		"›\n" +
		"  ⏎ send   ⌃J newline   ⌃T transcript   ⌃C quit\n"
	working := NewStateClassifier("%10", &ClassifierConfig{AgentType: "codex", PaneWidth: 80, PaneHeight: 4})
	activity, err = working.ClassifyWithOutput(onscreenSpinner)
	if err != nil {
		t.Fatalf("working classification: %v", err)
	}
	if activity.State != StateThinking {
		t.Fatalf("on-screen spinner classified %s, want %s", activity.State, StateThinking)
	}
}

// TestRegisteredPluginActivityAndLiveBusy covers ntm#362: a registered plugin
// pane classifies from its declared readiness patterns in the robot activity
// classifier, the shared live-busy guard and the health gate predicate,
// instead of falling through to UNKNOWN or the velocity heuristics.
func TestRegisteredPluginActivityAndLiveBusy(t *testing.T) {
	name := registerReadinessPlugin(t)

	idleOutput := "pluginready 1.0\nready for the next task\n------\n------"
	idle, err := NewStateClassifier("plugin-idle", &ClassifierConfig{AgentType: name}).ClassifyWithOutput(idleOutput)
	if err != nil {
		t.Fatalf("classify idle plugin frame: %v", err)
	}
	if idle.State != StateWaiting {
		t.Fatalf("idle plugin state = %s, want %s; patterns=%v", idle.State, StateWaiting, idle.DetectedPatterns)
	}

	// An old declared error high in scrollback must not pin a pane whose live
	// tail shows the plugin's declared working chrome: that chrome is
	// authoritative current-turn evidence, like the built-in providers'.
	var working strings.Builder
	working.WriteString("BOOM\n")
	for i := 0; i < 30; i++ {
		working.WriteString("historical output outside the live window\n")
	}
	working.WriteString("editing files\n[stop] to interrupt\n")
	busy, err := NewStateClassifier("plugin-working", &ClassifierConfig{AgentType: name}).ClassifyWithOutput(working.String())
	if err != nil {
		t.Fatalf("classify working plugin frame: %v", err)
	}
	if busy.State != StateThinking {
		t.Fatalf("working plugin state = %s, want %s; patterns=%v", busy.State, StateThinking, busy.DetectedPatterns)
	}

	errOutput := "running task\nBOOM\n------\n------"
	failed, err := NewStateClassifier("plugin-error", &ClassifierConfig{AgentType: name}).ClassifyWithOutput(errOutput)
	if err != nil {
		t.Fatalf("classify errored plugin frame: %v", err)
	}
	if failed.State != StateError {
		t.Fatalf("errored plugin state = %s, want %s; patterns=%v", failed.State, StateError, failed.DetectedPatterns)
	}

	if !isAIAgentLiveBusy(working.String(), name, 0) {
		t.Fatal("declared working chrome in the live tail must read live-busy")
	}
	if isAIAgentLiveBusy(idleOutput, name, 0) {
		t.Fatal("idle plugin pane must not read live-busy")
	}
	if isAIAgentLiveBusy("[stop] to interrupt\n", "pluginready-unregistered", 0) {
		t.Fatal("an unregistered type is not an agent pane")
	}

	for _, tc := range []struct {
		agentType string
		want      bool
	}{
		{name, true},
		{"PluginReady", true},
		{"codex", true},
		{"user", false},
		{"unknown", false},
		{"", false},
		{"pluginready-unregistered", false},
	} {
		if got := isAIAgentPaneType(tc.agentType); got != tc.want {
			t.Errorf("isAIAgentPaneType(%q) = %v, want %v", tc.agentType, got, tc.want)
		}
	}
}

// Poll the public classifier at the normal wait cadence. A quiet interval can
// legitimately become UNKNOWN, but must not erase the earlier proof that the
// agent was generating: after the stall deadline, --wait-until=stalled needs a
// stable STALLED observation rather than permanent UNKNOWN/WAITING.
func TestStateClassifierStalledAfterQuietPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		classifier := NewStateClassifier("%7", nil)
		output := "Initial transcript"
		if _, err := classifier.ClassifyWithOutput(output); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		output += strings.Repeat(" generated output", 10)
		activity, err := classifier.ClassifyWithOutput(output)
		if err != nil || activity.State != StateGenerating {
			t.Fatalf("generation was not observed: activity=%+v err=%v", activity, err)
		}
		lastProgress := time.Now()
		var firstStall time.Time
		for elapsed := time.Second; elapsed <= 2*DefaultStallThreshold; elapsed += time.Second {
			time.Sleep(time.Second)
			activity, err = classifier.ClassifyWithOutput(output)
			if err != nil {
				t.Fatal(err)
			}
			if activity.State == StateStalled && firstStall.IsZero() {
				firstStall = time.Now()
			}
			if elapsed <= DefaultStallThreshold && activity.State == StateStalled {
				t.Fatalf("stalled before the no-output deadline: elapsed=%v activity=%+v", elapsed, activity)
			}
			if elapsed > DefaultStallThreshold+DefaultHysteresisDuration && activity.State != StateStalled {
				t.Fatalf("quiet polling lost or cleared the stall: elapsed=%v activity=%+v", elapsed, activity)
			}
		}
		if firstStall.IsZero() || firstStall.Sub(lastProgress) > DefaultStallThreshold+DefaultHysteresisDuration+time.Second {
			t.Fatalf("stall never became observable on time: first=%v last_progress=%v", firstStall, lastProgress)
		}
		met, matching, pending := checkWaitPaneObservations([]*AgentActivity{activity}, nil,
			WaitOptions{}, []string{WaitConditionStalled}, nil, nil)
		if !met || len(matching) != 1 || matching[0].Pane != "%7" || len(pending) != 0 {
			t.Fatalf("stalled wait stayed pending: met=%v matching=%+v pending=%v", met, matching, pending)
		}
		if meetsSingleWaitCondition(activity, WaitConditionIdle) || meetsSingleWaitCondition(activity, WaitConditionHealthy) {
			t.Fatalf("stalled generation was certified idle or healthy: %+v", activity)
		}

		// Real output must recover the agent and restart the silence deadline.
		for range 4 {
			time.Sleep(time.Second)
			output += strings.Repeat(" resumed output", 10)
			activity, err = classifier.ClassifyWithOutput(output)
			if err != nil {
				t.Fatal(err)
			}
		}
		if activity.State != StateGenerating || meetsSingleWaitCondition(activity, WaitConditionStalled) {
			t.Fatalf("new generation did not recover the stalled agent: %+v", activity)
		}
		for range int(DefaultStallThreshold / time.Second) {
			time.Sleep(time.Second)
			activity, err = classifier.ClassifyWithOutput(output)
			if err != nil || activity.State == StateStalled {
				t.Fatalf("previous stall deadline leaked into a new turn: activity=%+v err=%v", activity, err)
			}
		}
	})
}

func TestStateClassifierIgnoresOffscreenPromptDuringUnfinishedTurn(t *testing.T) {
	for _, height := range []int{0, 4, 20} {
		t.Run(fmt.Sprintf("height_%d", height), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				classifier := NewStateClassifier("%7", &ClassifierConfig{AgentType: "codex", PaneHeight: height})
				output := "› previous prompt\n" + strings.Repeat("transcript line\n", 24)
				classify := func() *AgentActivity {
					t.Helper()
					a, err := classifier.ClassifyWithOutput(output)
					if err != nil {
						t.Fatal(err)
					}
					return a
				}
				a := classify()
				if a.State == StateWaiting || !slices.Contains(a.DetectedPatterns, "codex_chevron_prompt") {
					t.Fatalf("historical prompt should be diagnostic only: %+v", a)
				}
				time.Sleep(time.Second)
				output += "generating the current response\n"
				if a := classify(); a.State != StateGenerating {
					t.Fatalf("missed observed generation: %+v", a)
				}
				for elapsed := time.Duration(0); elapsed < DefaultStallThreshold+2*DefaultHysteresisDuration; elapsed += time.Second {
					time.Sleep(time.Second)
					a = classify()
					if meetsSingleWaitCondition(a, WaitConditionIdle) {
						t.Fatalf("an old prompt ended an unfinished turn: %+v", a)
					}
				}
				if !meetsSingleWaitCondition(a, WaitConditionStalled) {
					t.Fatalf("quiet unfinished turn never satisfied stalled wait: %+v", a)
				}
				output += "› Ask Codex to do anything\n"
				for range 4 {
					time.Sleep(time.Second)
					a = classify()
				}
				if !meetsSingleWaitCondition(a, WaitConditionIdle) {
					t.Fatalf("current prompt did not recover the pane: %+v", a)
				}
			})
		})
	}
}

func TestStateClassifierCaptureKeepsBlankScreenRows(t *testing.T) {
	previous := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = previous })
	client := tmux.NewClient("")
	client.Binary = filepath.Join(t.TempDir(), "tmux")
	// The old prompt is the last nonblank line in scrollback; only three
	// blank rows and the current response are actually visible on screen.
	stub := "#!/bin/sh\nprintf '› historical prompt\n  current response\n\n\n\n'\n"
	if err := os.WriteFile(client.Binary, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	tmux.DefaultClient = client
	classifier := NewStateClassifier("%2", &ClassifierConfig{AgentType: "codex", PaneHeight: 4})
	a, err := classifier.Classify()
	if err != nil || a.State != StateUnknown || !slices.Contains(a.DetectedPatterns, "codex_chevron_prompt") {
		t.Fatalf("normal capture pulled an off-screen prompt into the viewport: activity=%+v err=%v", a, err)
	}
}

func TestStateClassifierKeepsPromptOnTallVisibleScreen(t *testing.T) {
	classifier := NewStateClassifier("%1", &ClassifierConfig{AgentType: "codex", PaneHeight: 30})
	output := strings.Repeat("history\n", 8) + "› Ask Codex to do anything\n" + strings.Repeat("\n", 24)
	a, err := classifier.ClassifyWithOutput(output)
	if err != nil || a.State != StateWaiting {
		t.Fatalf("on-screen prompt above the spinner window was lost: activity=%+v err=%v", a, err)
	}
}

func TestStateClassifierStallDoesNotOverrideCurrentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
		frame     string
		want      AgentState
	}{
		{"idle prompt", "codex", "\n› Ask Codex to do anything\n", StateWaiting},
		{"live thinking", "codex", "\n• Working (1s • esc to interrupt)\n", StateThinking},
		{"provider error", "codex", "\nRate limit exceeded; retry in 60s\n", StateError},
		{"owned background job", "agy", "\n? for shortcuts · 1 task(s) · /tasks\n", StateWaitingOnJob},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				classifier := NewStateClassifier("%7", &ClassifierConfig{AgentType: tc.agentType})
				output := "Initial transcript"
				if _, err := classifier.ClassifyWithOutput(output); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				output += strings.Repeat(" generated output", 10)
				activity, err := classifier.ClassifyWithOutput(output)
				if err != nil || activity.State != StateGenerating {
					t.Fatalf("generation was not observed: activity=%+v err=%v", activity, err)
				}
				output += tc.frame
				for elapsed := time.Second; elapsed <= 2*DefaultStallThreshold; elapsed += time.Second {
					time.Sleep(time.Second)
					activity, err = classifier.ClassifyWithOutput(output)
					if err != nil || activity.State == StateStalled {
						t.Fatalf("current evidence produced a false stall: elapsed=%v activity=%+v err=%v", elapsed, activity, err)
					}
				}
				if activity.State != tc.want {
					t.Fatalf("current state=%s, want %s: %+v", activity.State, tc.want, activity)
				}
			})
		})
	}
}

func TestStateClassifierNeverStallsWithoutObservedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		classifier := NewStateClassifier("%7", nil)
		for elapsed := time.Duration(0); elapsed <= 2*DefaultStallThreshold; elapsed += time.Second {
			activity, err := classifier.ClassifyWithOutput("Old transcript, with no observed turn")
			if err != nil || activity.State == StateStalled {
				t.Fatalf("a baseline without generation was called stalled: activity=%+v err=%v", activity, err)
			}
			time.Sleep(time.Second)
		}
	})
}

// Exercise the robot surface with real tmux command parsing and classification.
// The stub only supplies two terminal snapshots; it never returns a state or
// changes a timeout. The fake Go clock runs the full production stall and
// hysteresis deadlines without adding half a minute to the short suite.
func TestRobotWaitStalledAfterQuietPolling(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "tmux")
	seen := filepath.Join(dir, "captured")
	pane := strings.Join([]string{
		"%7", "3", "stall-test__cod_1", "codex", "120", "40", "1", "7007", "0", "codex", "", "", "0", "[]",
	}, tmux.FieldSeparator)
	initial := "Initial transcript"
	progress := initial + strings.Repeat(" generated output", 10)
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  has-session) exit 0 ;;
  list-panes) printf '%%s\n' %s ;;
  capture-pane)
    if [ -f %s ]; then
      printf '%%s\n' %s
    else
      : > %s
      printf '%%s\n' %s
    fi
    ;;
  *) printf 'unexpected tmux command: %%s\n' "$1" >&2; exit 2 ;;
esac
`, tmux.ShellQuote(pane), tmux.ShellQuote(seen), tmux.ShellQuote(progress), tmux.ShellQuote(seen), tmux.ShellQuote(initial))
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previousClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = previousClient })
	code := -1
	raw, err := captureStdout(t, func() error {
		synctest.Test(t, func(t *testing.T) {
			client := tmux.NewClient("")
			client.Binary = stub
			tmux.DefaultClient = client
			code = PrintWaitContext(context.Background(), WaitOptions{
				Session: "stall-test", Condition: WaitConditionStalled,
				Timeout: time.Minute, PollInterval: time.Second,
			})
		})
		return nil
	})
	var response WaitResponse
	if err != nil || json.Unmarshal([]byte(raw), &response) != nil {
		t.Fatalf("robot wait did not return JSON: output=%s err=%v", raw, err)
	}
	if code != 0 || !response.Success || response.TimedOut || len(response.Agents) != 1 ||
		response.Agents[0].Pane != "%7" || response.Agents[0].State != string(StateStalled) {
		t.Fatalf("robot wait did not observe the stopped generation: code=%d output=%s", code, raw)
	}
	if response.WaitedSeconds <= DefaultStallThreshold.Seconds() || response.WaitedSeconds >= 40 {
		t.Fatalf("robot wait bypassed or missed the real stall deadline: %s", raw)
	}
}

// Same-package test inspection and reset helpers for VelocityTracker, StateClassifier, and ActivityMonitor.

func (vt *VelocityTracker) CurrentVelocity() float64 {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	if len(vt.Samples) == 0 {
		return 0
	}
	return vt.Samples[len(vt.Samples)-1].Velocity
}

func (vt *VelocityTracker) AverageVelocity() float64 {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	if len(vt.Samples) == 0 {
		return 0
	}

	var sum float64
	for _, s := range vt.Samples {
		sum += s.Velocity
	}
	return sum / float64(len(vt.Samples))
}

func (vt *VelocityTracker) RecentVelocity(n int) float64 {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	if len(vt.Samples) == 0 {
		return 0
	}

	if n <= 0 || n > len(vt.Samples) {
		n = len(vt.Samples)
	}

	var sum float64
	start := len(vt.Samples) - n
	for i := start; i < len(vt.Samples); i++ {
		sum += vt.Samples[i].Velocity
	}
	return sum / float64(n)
}

func (vt *VelocityTracker) SampleCount() int {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	return len(vt.Samples)
}

func (vt *VelocityTracker) GetSamples() []VelocitySample {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	result := make([]VelocitySample, len(vt.Samples))
	copy(result, vt.Samples)
	return result
}

func (vt *VelocityTracker) Reset() {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	vt.Samples = vt.Samples[:0]
	vt.LastCapture = ""
	vt.LastCaptureAt = time.Time{}
	vt.lastOutputAt = time.Time{}
	vt.hasCapture = false
	vt.baselineHash = ""
	vt.baselineRuneCount = 0
	vt.persistToStore()
}

func (sc *StateClassifier) CurrentState() AgentState {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.currentState
}

func (sc *StateClassifier) Reset() {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	sc.velocityTracker.Reset()
	sc.currentState = StateUnknown
	sc.stateSince = time.Now()
	sc.stateHistory = sc.stateHistory[:0]
	sc.pendingState = ""
	sc.pendingSince = time.Time{}
	sc.lastPatterns = nil
	sc.lastOutputContent = ""
	sc.generationPending = false
}

func (sc *StateClassifier) GetStateHistory() []StateTransition {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.getHistoryCopy()
}

func (sc *StateClassifier) StateDuration() time.Duration {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return time.Since(sc.stateSince)
}

func (am *ActivityMonitor) Get(paneID string) *StateClassifier {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return am.classifiers[paneID]
}

func (am *ActivityMonitor) Remove(paneID string) {
	am.mu.Lock()
	defer am.mu.Unlock()
	delete(am.classifiers, paneID)
}

func (am *ActivityMonitor) ClassifyAll() (map[string]*AgentActivity, map[string]error) {
	am.mu.RLock()
	paneIDs := make([]string, 0, len(am.classifiers))
	for id := range am.classifiers {
		paneIDs = append(paneIDs, id)
	}
	am.mu.RUnlock()

	activities := make(map[string]*AgentActivity)
	errors := make(map[string]error)

	for _, paneID := range paneIDs {
		classifier := am.Get(paneID)
		if classifier == nil {
			continue
		}

		activity, err := classifier.Classify()
		if err != nil {
			errors[paneID] = err
		} else {
			activities[paneID] = activity
		}
	}

	return activities, errors
}

func (am *ActivityMonitor) GetAllStates() map[string]AgentState {
	am.mu.RLock()
	defer am.mu.RUnlock()

	result := make(map[string]AgentState, len(am.classifiers))
	for paneID, classifier := range am.classifiers {
		result[paneID] = classifier.CurrentState()
	}
	return result
}

func (am *ActivityMonitor) Clear() {
	am.mu.Lock()
	defer am.mu.Unlock()
	am.classifiers = make(map[string]*StateClassifier)
}

func (am *ActivityMonitor) Count() int {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return len(am.classifiers)
}

func TestActivityLiveTurnQuotesRateLimit(t *testing.T) {
	for _, tc := range []struct{ kind, footer string }{
		{"claude", "✻ Simmering… (esc to interrupt · 12s)\n ❯"},
		{"codex", "• Working (esc to interrupt)"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			classifier := NewStateClassifier("%1", &ClassifierConfig{AgentType: tc.kind, PaneWidth: 80, PaneHeight: 24})
			activity, err := classifier.ClassifyWithOutput("Rate limit exceeded, retry in 60s\n" + tc.footer)
			if err != nil {
				t.Fatal(err)
			}
			if activity.State != StateThinking || activity.RateLimited {
				t.Fatalf("active turn discussing limit classified as %s, rate_limited=%t", activity.State, activity.RateLimited)
			}
		})
	}
}
