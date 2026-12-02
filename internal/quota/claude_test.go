package quota

import (
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestReadVisibleClaudeQuotaMeters(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		session float64
		weekly  float64
		sonnet  float64
	}{
		{
			name:    "separate session weekly and sonnet meters",
			output:  "Usage\nCurrent session: 42% used\nCurrent week (all models): 73% used\nCurrent week (Sonnet only): 91% used\nEsc to cancel",
			session: 42, weekly: 73, sonnet: 91,
		},
		{
			name:    "split decimal meter",
			output:  "Usage\nCurrent session\n████░ 42.5% used\nEsc to cancel",
			session: 42.5,
		},
		{
			name:   "highest general weekly meter",
			output: "Usage\nCurrent week: 92% used\nWeekly limit: 64% used\nEsc to cancel",
			weekly: 92,
		},
		{
			name:   "invalid meter does not hide valid weekly evidence",
			output: "Usage\nCurrent session: 101% used\nCurrent week: 35% used\nEsc to cancel",
			weekly: 35,
		},
		{
			name:    "old refusal does not contaminate open panel",
			output:  "You've hit your limit.\nUsage\nCurrent session: 20% used\nEsc to cancel",
			session: 20,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installVisibleQuotaTmux(t, tc.output, "")
			info, err := ReadVisibleQuota(t.Context(), tmux.Pane{ID: "%42", Type: tmux.AgentClaude, Width: 80}, ProviderClaude)
			assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
			if err != nil || info == nil {
				t.Fatalf("ReadVisibleQuota = (%+v, %v), want visible meters", info, err)
			}
			if info.SessionUsage != tc.session || info.WeeklyUsage != tc.weekly || info.SonnetUsage != tc.sonnet {
				t.Fatalf("meters = %+v, want session=%v weekly=%v sonnet=%v", info, tc.session, tc.weekly, tc.sonnet)
			}
			if info.Provider != ProviderClaude || info.FetchedAt.IsZero() || info.IsLimited || info.Error != "" {
				t.Fatalf("visible meter is a successful measurement, not a refusal: %+v", info)
			}
		})
	}
}
