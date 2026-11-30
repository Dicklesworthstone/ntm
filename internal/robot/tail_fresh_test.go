package robot

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestFreshTailUsesSameFrameForLinesAndDispatch(t *testing.T) {
	const prompt = "› Ask Codex to do anything\n47% context left"
	const withJob = "1 background terminal running\n" + prompt
	const session = "fresh-tail"
	for _, tc := range []struct {
		name, buffered, fresh string
		wantState, wantText   string
		wantSafe, captureFail bool
	}{
		{"job appeared", prompt, withJob, "active", withJob, false, false},
		{"job finished", withJob, prompt, "idle", prompt, true, false},
		{"recapture failed", withJob, "", "active", withJob, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := TailOptions{Session: session, Lines: 20, Fresh: true}
			observer := newRobotSessionObserver(opts.Lines)
			pane := tmux.PaneActivity{
				Pane:         tmux.Pane{ID: "%67", Type: tmux.AgentCodex, Width: 80, Height: 20},
				LastActivity: time.Now().Add(-time.Minute),
			}
			buffered := observer.ObservePaneCapture(session, pane, tc.buffered, nil)
			got := currentTailPaneOutput(opts, observer, buffered, func(target tmux.Pane, lines int) (string, error) {
				if target.ID != pane.Pane.ID || lines != opts.Lines {
					t.Fatalf("recaptured pane %q with %d lines", target.ID, lines)
				}
				if tc.captureFail {
					return "", errors.New("capture unavailable")
				}
				return tc.fresh, nil
			})
			if text := strings.Join(got.Lines, "\n"); text != tc.wantText {
				t.Errorf("lines = %q, want %q", text, tc.wantText)
			}
			if got.State != tc.wantState || got.SafeToDispatch != tc.wantSafe {
				t.Errorf("state = %s, safe_to_dispatch = %t, want %s, %t", got.State, got.SafeToDispatch, tc.wantState, tc.wantSafe)
			}
			wantObservation := "working"
			if tc.wantSafe {
				wantObservation = "idle"
			}
			wantProvenance := "fresh"
			if tc.captureFail {
				wantProvenance = "live"
			}
			if got.ObservationState != wantObservation || got.CaptureProvenance != wantProvenance {
				t.Errorf("observation = %q, provenance = %q, want %q, %q", got.ObservationState, got.CaptureProvenance, wantObservation, wantProvenance)
			}
		})
	}
}
