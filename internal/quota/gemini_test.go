package quota

import (
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestReadVisibleGoogleQuotaRequiresCurrentRefusal(t *testing.T) {
	for _, kind := range []tmux.AgentType{tmux.AgentGemini, tmux.AgentAntigravity} {
		t.Run(string(kind), func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				output  string
				limited bool
			}{
				{"current refusal", "Quota exceeded\n> Type your message or @path/to/file", true},
				{"response after refusal", "Quota exceeded\nThe requested update is complete.\n> Type your message or @path/to/file", false},
				{"quoted quota error", "The tests cover quota exceeded errors.\n> Type your message or @path/to/file", false},
				{"generic percentages", "Gemini API Status\nUsage: 99%\nQuota: 100%\n> Type your message or @path/to/file", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					logPath := installVisibleQuotaTmux(t, tc.output, "")
					info, err := ReadVisibleQuota(t.Context(), tmux.Pane{ID: "%42", Type: kind, Width: 80}, ProviderGemini)
					assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
					if err != nil || (info != nil) != tc.limited {
						t.Fatalf("ReadVisibleQuota = (%+v, %v), want limited=%v", info, err, tc.limited)
					}
					if info != nil && (!info.IsLimited || info.Provider != ProviderGemini) {
						t.Fatalf("current Google refusal = %+v", info)
					}
				})
			}
		})
	}
}
