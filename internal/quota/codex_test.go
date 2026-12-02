package quota

import (
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestDetectUsageLimit(t *testing.T) {
	for _, tc := range []struct {
		output string
		want   bool
	}{
		{"rate limit exceeded", true},
		{"RATE-LIMITED", true},
		{"You've hit your usage limit. Try again later.", true},
		{"You have reached your plan limit.", true},
		{"quota exhausted", true},
		{"exceeded quota", true},
		{"limit reached", true},
		{"The test fixture includes a rate limit error.", true},
		{"", false},
		{"Usage: 99%", false},
		{"Limit: 100%", false},
		{"Quota overview", false},
		{"Rate plan overview", false},
		{"Unlimited requests", false},
	} {
		t.Run(tc.output, func(t *testing.T) {
			if got := DetectUsageLimit(tc.output); got != tc.want {
				t.Errorf("DetectUsageLimit(%q) = %v, want %v", tc.output, got, tc.want)
			}
		})
	}
}

// Recognizing limit words is not enough to make an old or quoted error a
// current quota observation.
func TestReadVisibleCodexQuotaRequiresCurrentRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		limited bool
	}{
		{"current refusal above idle footer", "You've hit your usage limit.\n› Type a message", true},
		{"new response supersedes refusal", "You've hit your usage limit.\nThe requested update is complete.\n›", false},
		{"draft supersedes refusal", "You've hit your usage limit.\n› Continue with the next task", false},
		{"quoted error in response", "The test fixture includes a rate limit error.\n›", false},
		{"generic percentages are not quota", "Codex CLI\nUsage: 99%\nLimit: 100%\n›", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installVisibleQuotaTmux(t, tc.output, "")
			info, err := ReadVisibleQuota(t.Context(), tmux.Pane{ID: "%42", Type: tmux.AgentCodex, Width: 80}, ProviderCodex)
			assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
			if err != nil || (info != nil) != tc.limited {
				t.Fatalf("ReadVisibleQuota = (%+v, %v), want limited=%v", info, err, tc.limited)
			}
			if info != nil && (!info.IsLimited || info.Provider != ProviderCodex) {
				t.Fatalf("current refusal = %+v", info)
			}
		})
	}
}
