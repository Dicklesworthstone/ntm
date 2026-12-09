package assurance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSignalJSONUsesStableNamesAndZeroDefaults(t *testing.T) {
	got := mustMarshalSignal(t, Signal{Type: SignalEvidenceFreshness})
	want := `{"type":"evidence_freshness","status":"unknown"}`
	if got != want {
		t.Fatalf("minimal Signal JSON = %s, want %s", got, want)
	}

	if strings.Contains(got, "observed_at") {
		t.Fatalf("minimal Signal JSON should omit observed_at: %s", got)
	}
}

func TestSignalJSONIncludesObservedAtWhenProvided(t *testing.T) {
	observedAt := time.Date(2026, 5, 8, 7, 0, 0, 0, time.UTC)
	got := mustMarshalSignal(t, Signal{
		Type:       SignalProviderDegraded,
		Status:     SignalStatusDegraded,
		Reasons:    []ReasonCode{ReasonProviderTimeout},
		Evidence:   "agent-mail fetch timed out",
		ObservedAt: &observedAt,
	})

	want := `{"type":"provider_degraded","status":"degraded","reasons":["provider.timeout"],"evidence":"agent-mail fetch timed out","observed_at":"2026-05-08T07:00:00Z"}`
	if got != want {
		t.Fatalf("Signal JSON = %s, want %s", got, want)
	}
}

func TestSignalEffectiveStatusAndConfidence(t *testing.T) {
	tests := []struct {
		name           string
		signal         Signal
		wantStatus     SignalStatus
		wantConfidence float64
	}{
		{
			name:           "zero value",
			signal:         Signal{},
			wantStatus:     SignalStatusUnknown,
			wantConfidence: 0,
		},
		{
			name: "healthy",
			signal: Signal{
				Status:     SignalStatusHealthy,
				Confidence: 0.75,
			},
			wantStatus:     SignalStatusHealthy,
			wantConfidence: 0.75,
		},
		{
			name: "negative confidence clamps to zero",
			signal: Signal{
				Status:     SignalStatusDegraded,
				Confidence: -0.1,
			},
			wantStatus:     SignalStatusDegraded,
			wantConfidence: 0,
		},
		{
			name: "overfull confidence clamps to one",
			signal: Signal{
				Status:     SignalStatusDegraded,
				Confidence: 1.25,
			},
			wantStatus:     SignalStatusDegraded,
			wantConfidence: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.signal.EffectiveStatus(); got != tt.wantStatus {
				t.Fatalf("EffectiveStatus() = %q, want %q", got, tt.wantStatus)
			}
			if got := tt.signal.EffectiveConfidence(); got != tt.wantConfidence {
				t.Fatalf("EffectiveConfidence() = %v, want %v", got, tt.wantConfidence)
			}
		})
	}
}

// queue-dry reported an unreadable worktree as quiescence.dirty_worktree and
// an unreadable inbox as quiescence.urgent_mail plus pending_ack_mail: codes
// for things it never observed. The unknown states need codes of their own,
// registered once, in the quiescence group.
func TestQuiescenceUnknownInputReasonCodes(t *testing.T) {
	want := map[ReasonCode]string{
		ReasonQuiescenceWorktreeUnknown: "quiescence.worktree_unknown",
		ReasonQuiescenceMailUnknown:     "quiescence.mail_unknown",
	}
	observed := []ReasonCode{ReasonQuiescenceDirtyWorktree, ReasonQuiescenceUrgentMail, ReasonQuiescencePendingAckMail}
	registered := make(map[ReasonCode]int)
	for _, code := range allReasonCodes {
		registered[code]++
	}
	for code, str := range want {
		if string(code) != str {
			t.Errorf("reason code = %q, want %q", code, str)
		}
		if registered[code] != 1 {
			t.Errorf("%s appears %d times in allReasonCodes, want once", code, registered[code])
		}
		for _, obs := range observed {
			if code == obs {
				t.Errorf("%s reuses the observation code %s", code, obs)
			}
		}
	}
	for code, n := range registered {
		if n != 1 {
			t.Errorf("%s appears %d times in allReasonCodes, want once", code, n)
		}
	}
}

func mustMarshalSignal(t *testing.T, signal Signal) string {
	t.Helper()

	b, err := json.Marshal(signal)
	if err != nil {
		t.Fatalf("json.Marshal(Signal) error = %v", err)
	}
	return string(b)
}

func ExampleSignal_healthy() {
	b, _ := json.Marshal(Signal{
		Type:       SignalCloseoutIntegrity,
		Status:     SignalStatusHealthy,
		Confidence: 1,
		Evidence:   "bd-123 verification complete",
	})
	fmt.Println(string(b))
	// Output:
	// {"type":"closeout_integrity","status":"healthy","confidence":1,"evidence":"bd-123 verification complete"}
}

func ExampleSignal_degraded() {
	b, _ := json.Marshal(Signal{
		Type:     SignalProviderDegraded,
		Status:   SignalStatusDegraded,
		Reasons:  []ReasonCode{ReasonProviderTimeout},
		Evidence: "agent-mail fetch timed out",
	})
	fmt.Println(string(b))
	// Output:
	// {"type":"provider_degraded","status":"degraded","reasons":["provider.timeout"],"evidence":"agent-mail fetch timed out"}
}

func ExampleSignal_unknown() {
	b, _ := json.Marshal(Signal{Type: SignalQuiescenceCandidate})
	fmt.Println(string(b))
	// Output:
	// {"type":"quiescence_candidate","status":"unknown"}
}
