package quota

import "testing"

// These tests cover the sole numeric parser used by the passive reader. The
// caller has already isolated a current Claude usage panel.
func TestClaudeOverlayQuotaRequiresLabeledUsedMeter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
		known bool
		usage float64
	}{
		{"explicit zero", "Current session: 0% used", true, 0},
		{"upper boundary", "Current session: 100% used", true, 100},
		{"decimal", "Current session: 99.9% used", true, 99.9},
		{"bordered split meter", "│ Current session │\n│ ████░ 80% used │", true, 80},
		{"remaining percentage", "Current session: 99% remaining", false, 0},
		{"missing used qualifier", "Current session: 99%", false, 0},
		{"unlabeled percentage", "99% used", false, 0},
		{"context percentage", "Context usage: 99% used", false, 0},
		{"negative percentage", "Current session: -1% used", false, 0},
		{"out of range percentage", "Current session: 100.1% used", false, 0},
		{"reset text only", "Resets in 2 hours", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := claudeOverlayQuota(tc.frame)
			if (info != nil) != tc.known {
				t.Fatalf("claudeOverlayQuota(%q) = %+v, want known=%v", tc.frame, info, tc.known)
			}
			if info != nil && (info.SessionUsage != tc.usage || info.IsLimited) {
				t.Fatalf("meter = %+v, want usage=%v without a hard refusal", info, tc.usage)
			}
		})
	}
}
