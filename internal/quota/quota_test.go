package quota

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

func TestQuotaInfoIsStale(t *testing.T) {
	tests := []struct {
		name     string
		info     *QuotaInfo
		maxAge   time.Duration
		expected bool
	}{
		{
			name:     "nil info is stale",
			info:     nil,
			maxAge:   time.Minute,
			expected: true,
		},
		{
			name: "fresh info is not stale",
			info: &QuotaInfo{
				FetchedAt: time.Now(),
			},
			maxAge:   time.Minute,
			expected: false,
		},
		{
			name: "old info is stale",
			info: &QuotaInfo{
				FetchedAt: time.Now().Add(-2 * time.Minute),
			},
			maxAge:   time.Minute,
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.info.IsStale(tt.maxAge)
			if got != tt.expected {
				t.Errorf("IsStale() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestQuotaInfoHealth(t *testing.T) {
	tests := []struct {
		name     string
		info     *QuotaInfo
		expected HealthState
	}{
		{
			name:     "nil info is unknown",
			info:     nil,
			expected: HealthUnknown,
		},
		{
			name: "failed fetch with all-zero usage is unknown, not healthy",
			info: &QuotaInfo{
				Error: "timeout waiting for usage data",
			},
			expected: HealthUnknown,
		},
		{
			name: "failed fetch with nonzero usage is still unknown",
			info: &QuotaInfo{
				SessionUsage: 95,
				Error:        "context cancelled",
			},
			expected: HealthUnknown,
		},
		{
			name:     "successful fetch at 0% usage is healthy",
			info:     &QuotaInfo{},
			expected: HealthHealthy,
		},
		{
			name: "limited is unhealthy",
			info: &QuotaInfo{
				IsLimited: true,
			},
			expected: HealthUnhealthy,
		},
		{
			name: "usage at 90% threshold is unhealthy",
			info: &QuotaInfo{
				PeriodUsage: 90,
			},
			expected: HealthUnhealthy,
		},
		{
			name: "usage just under threshold is healthy",
			info: &QuotaInfo{
				SessionUsage: 89.9,
				WeeklyUsage:  89.9,
				PeriodUsage:  89.9,
			},
			expected: HealthHealthy,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.info.Health()
			if got != tt.expected {
				t.Errorf("Health() = %v, want %v", got, tt.expected)
			}
			wantHealthy := tt.expected == HealthHealthy
			if gotHealthy := tt.info.IsHealthy(); gotHealthy != wantHealthy {
				t.Errorf("IsHealthy() = %v, want %v", gotHealthy, wantHealthy)
			}
		})
	}
}

func TestQuotaInfoIsHealthy(t *testing.T) {
	tests := []struct {
		name     string
		info     *QuotaInfo
		expected bool
	}{
		{
			name:     "nil info is unhealthy",
			info:     nil,
			expected: false,
		},
		{
			name: "failed all-zero fetch is not healthy",
			info: &QuotaInfo{
				Error: "failed to capture initial output: exit 1",
			},
			expected: false,
		},
		{
			name: "limited info is unhealthy",
			info: &QuotaInfo{
				IsLimited: true,
			},
			expected: false,
		},
		{
			name: "high session usage is unhealthy",
			info: &QuotaInfo{
				SessionUsage: 95,
			},
			expected: false,
		},
		{
			name: "high weekly usage is unhealthy",
			info: &QuotaInfo{
				WeeklyUsage: 92,
			},
			expected: false,
		},
		{
			name: "low usage is healthy",
			info: &QuotaInfo{
				SessionUsage: 50,
				WeeklyUsage:  60,
				PeriodUsage:  40,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.info.IsHealthy()
			if got != tt.expected {
				t.Errorf("IsHealthy() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestQuotaInfoHighestUsage(t *testing.T) {
	tests := []struct {
		name     string
		info     *QuotaInfo
		expected float64
	}{
		{
			name:     "nil info returns 100",
			info:     nil,
			expected: 100,
		},
		{
			name: "returns session when highest",
			info: &QuotaInfo{
				SessionUsage: 80,
				WeeklyUsage:  60,
				PeriodUsage:  50,
			},
			expected: 80,
		},
		{
			name: "returns weekly when highest",
			info: &QuotaInfo{
				SessionUsage: 40,
				WeeklyUsage:  90,
				PeriodUsage:  50,
			},
			expected: 90,
		},
		{
			name: "returns sonnet when highest",
			info: &QuotaInfo{
				SessionUsage: 40,
				WeeklyUsage:  50,
				SonnetUsage:  85,
			},
			expected: 85,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.info.HighestUsage()
			if got != tt.expected {
				t.Errorf("HighestUsage() = %v, want %v", got, tt.expected)
			}
		})
	}
}

// MockFetcher implements Fetcher for testing
type MockFetcher struct {
	mu        sync.Mutex
	calls     int
	returnVal *QuotaInfo
	returnErr error
}

func (m *MockFetcher) FetchQuota(ctx context.Context, paneID string, provider Provider) (*QuotaInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	return m.returnVal, m.returnErr
}

func (m *MockFetcher) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// The transport records every command and permits only one visible-frame
// capture. It cannot silently hide a menu probe, input, or scrollback query.
func installVisibleQuotaTmux(t *testing.T, output, mode string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture requires a POSIX shell")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "commands.log")
	binary := filepath.Join(dir, "tmux")
	const fixture = "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> \"$NTM_QUOTA_TEST_LOG\"\n" +
		"if [ \"$*\" != \"capture-pane -t %42 -p -S 0\" ]; then\n" +
		"  printf '%s\\n' 'unexpected quota scan command' >&2\n" +
		"  exit 97\n" +
		"fi\n" +
		"case \"$NTM_QUOTA_TEST_MODE\" in\n" +
		"  error) printf '%s\\n' \"can't find pane: %42\" >&2; exit 1 ;;\n" +
		"  block) exec sleep 30 ;;\n" +
		"esac\n" +
		"printf '%s\\n' \"$NTM_QUOTA_TEST_OUTPUT\"\n"
	if err := os.WriteFile(binary, []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_QUOTA_TEST_LOG", logPath)
	t.Setenv("NTM_QUOTA_TEST_OUTPUT", output)
	t.Setenv("NTM_QUOTA_TEST_MODE", mode)
	previous := tmux.DefaultClient
	client := tmux.NewClient("")
	client.Binary = binary
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previous })
	return logPath
}

func assertVisibleQuotaCommands(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && want == "" {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("quota scan commands = %q, want %q", data, want)
	}
}

func TestOmpQuotaIsExplicitlyUnsupported(t *testing.T) {
	logPath := installVisibleQuotaTmux(t, "", "")
	info, err := ReadVisibleQuota(t.Context(), tmux.Pane{ID: "%42", Type: tmux.AgentOmp}, ProviderOmp)
	if err != nil || info == nil {
		t.Fatalf("ReadVisibleQuota(omp) = (%+v, %v)", info, err)
	}
	if info.Provider != ProviderOmp || info.Error != "" || info.Unsupported != OmpQuotaUnsupported {
		t.Fatalf("omp reading = %+v, want an unsupported (not errored) reading", info)
	}
	if !strings.Contains(info.Unsupported, "provider-error classification") {
		t.Fatalf("unsupported reason must name the fallback: %q", info.Unsupported)
	}
	if info.Health() != HealthUnknown || info.IsHealthy() {
		t.Fatalf("an unsupported omp reading must never read healthy, got %s", info.Health())
	}
	if ClassifyRotation(info) != RotationOK {
		t.Fatal("absence of a quota API must never select an omp pane for rotation")
	}
	assertVisibleQuotaCommands(t, logPath, "")
}

func TestReadVisibleQuotaReadOnlyCurrentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    Provider
		kind        tmux.AgentType
		output      string
		known       bool
		wantUsage   float64
		wantLimited bool
		wantClass   RotationClass
	}{
		{
			name: "explicit zero is known", provider: ProviderClaude,
			output: "Usage\nCurrent session: 0% used\nEsc to cancel",
			known:  true, wantClass: RotationOK,
		},
		{
			name: "current critical quota", provider: ProviderClaude, kind: "claude",
			output: "Usage\nCurrent session\n████░ 95% used\nEsc to cancel",
			known:  true, wantUsage: 95, wantClass: RotationLimited,
		},
		{
			name: "current warning quota", provider: ProviderClaude, kind: tmux.AgentClaude,
			output: "Usage\nCurrent session: 82% used\nEsc to cancel",
			known:  true, wantUsage: 82, wantClass: RotationWarning,
		},
		{
			name: "old percentage above current panel", provider: ProviderClaude,
			output: "Session: 99%\nprior tool output\nUsage\nCurrent session: 42% used\nEsc to cancel",
			known:  true, wantUsage: 42, wantClass: RotationOK,
		},
		{
			name: "colored quota", provider: ProviderClaude,
			output: "Usage\n\x1b[32mCurrent session: 25% used\x1b[0m\nEsc to cancel",
			known:  true, wantUsage: 25, wantClass: RotationOK,
		},
		{
			name: "claude limit banner", provider: ProviderClaude,
			output: "You've hit your limit. Resets in 2 hours.",
			known:  true, wantLimited: true, wantClass: RotationLimited,
		},
		{
			name: "codex limit banner", provider: ProviderCodex, kind: "codex",
			output: "You've hit your usage limit. Try again at 7:00 PM.",
			known:  true, wantLimited: true, wantClass: RotationLimited,
		},
		{
			name: "gemini provider error", provider: ProviderGemini,
			output: "[API Error: RESOURCE_EXHAUSTED]",
			known:  true, wantLimited: true, wantClass: RotationLimited,
		},
		{
			name: "antigravity provider error", provider: ProviderGemini, kind: "antigravity",
			output: "[API Error: You exceeded your current quota.]",
			known:  true, wantLimited: true, wantClass: RotationLimited,
		},
		{
			name: "busy claude overrides old quota", provider: ProviderClaude,
			output:    "You've hit your limit.\n✻ Working… (esc to interrupt)\n❯",
			wantClass: RotationOK,
		},
		{
			name: "busy codex overrides old quota", provider: ProviderCodex,
			output:    "You've hit your usage limit.\n• Working (12s • esc to interrupt)\n›",
			wantClass: RotationOK,
		},
		{
			name: "busy gemini overrides old quota", provider: ProviderGemini,
			output:    "Quota exceeded\n⠋ Thinking... (esc to cancel, 12s)\n> Type your message or @path/to/file",
			wantClass: RotationOK,
		},
		{
			name: "busy antigravity overrides old quota", provider: ProviderGemini, kind: tmux.AgentAntigravity,
			output:    "[API Error: You exceeded your current quota.]\n>\nesc to cancel",
			wantClass: RotationOK,
		},
		{
			name: "owned background job blocks rotation", provider: ProviderGemini, kind: tmux.AgentAntigravity,
			output:    "Quota exceeded\n>\n? for shortcuts · 1 task(s) · /tasks",
			wantClass: RotationOK,
		},
		{
			name: "empty pane is unknown", provider: ProviderClaude,
			wantClass: RotationOK,
		},
		{
			name: "retry prose is unknown", provider: ProviderCodex,
			output: "Please try again later.", wantClass: RotationOK,
		},
		{
			name: "stale banner before a new response", provider: ProviderClaude,
			output: "You've hit your limit.\nFinished the task.\n❯", wantClass: RotationOK,
		},
		{
			name: "memory usage is not quota", provider: ProviderCodex,
			output: "Memory usage: 99%", wantClass: RotationOK,
		},
		{
			name: "context usage is not quota", provider: ProviderGemini,
			output: "Context usage: 99%", wantClass: RotationOK,
		},
		{
			name: "unframed percentage is unknown", provider: ProviderClaude,
			output: "Session: 99%", wantClass: RotationOK,
		},
		{
			name: "remaining percentage is unknown", provider: ProviderClaude,
			output: "Usage\nCurrent session: 99% remaining\nEsc to cancel", wantClass: RotationOK,
		},
		{
			name: "out of range percentage is unknown", provider: ProviderClaude,
			output: "Usage\nCurrent session: 101% used\nEsc to cancel", wantClass: RotationOK,
		},
		{
			name: "reset text alone is unknown", provider: ProviderClaude,
			output: "Resets in 2 hours\nEsc to cancel", wantClass: RotationOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installVisibleQuotaTmux(t, tc.output, "")
			pane := tmux.Pane{ID: "%42", Type: tc.kind, Width: 80}
			info, err := ReadVisibleQuota(t.Context(), pane, tc.provider)
			if err != nil {
				t.Fatalf("ReadVisibleQuota = (%+v, %v)", info, err)
			}
			if (info != nil) != tc.known {
				t.Fatalf("quota = %+v, want known=%v", info, tc.known)
			}
			if info != nil {
				if info.Provider != tc.provider || info.FetchedAt.IsZero() {
					t.Fatalf("missing observation metadata: %+v", info)
				}
				if info.SessionUsage != tc.wantUsage || info.IsLimited != tc.wantLimited {
					t.Fatalf("quota = %+v, want usage=%v limited=%v", info, tc.wantUsage, tc.wantLimited)
				}
				if tc.name == "codex limit banner" && info.ResetString != "Try again at 7:00 PM" {
					t.Fatalf("visible reset hint = %q", info.ResetString)
				}
			} else if info.Health() != HealthUnknown {
				t.Fatal("missing evidence must remain unknown")
			}
			if got := ClassifyRotation(info); got != tc.wantClass {
				t.Fatalf("rotation class = %q, want %q", got, tc.wantClass)
			}
			assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
		})
	}
}

func TestReadVisibleQuotaRejectsInvalidRequestsWithoutTmux(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider Provider
		pane     tmux.Pane
		ctx      context.Context
	}{
		{"unknown provider", Provider("unknown"), tmux.Pane{ID: "%42"}, context.Background()},
		{"incompatible hint", ProviderClaude, tmux.Pane{ID: "%42", Type: tmux.AgentAntigravity}, context.Background()},
		{"nonphysical target", ProviderClaude, tmux.Pane{ID: "session:0.1"}, context.Background()},
		{"noncanonical physical target", ProviderClaude, tmux.Pane{ID: "%042"}, context.Background()},
		{"nil context", ProviderClaude, tmux.Pane{ID: "%42"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := installVisibleQuotaTmux(t, "", "")
			info, err := ReadVisibleQuota(tc.ctx, tc.pane, tc.provider)
			if err == nil || info != nil {
				t.Fatalf("ReadVisibleQuota = (%+v, %v), want rejected request", info, err)
			}
			assertVisibleQuotaCommands(t, logPath, "")
		})
	}
}

func TestReadVisibleQuotaCaptureFailure(t *testing.T) {
	logPath := installVisibleQuotaTmux(t, "", "error")
	info, err := ReadVisibleQuota(t.Context(), tmux.Pane{ID: "%42", Type: tmux.AgentClaude}, ProviderClaude)
	if err == nil || info != nil || !strings.Contains(err.Error(), "can't find pane") {
		t.Fatalf("ReadVisibleQuota = (%+v, %v), want a failed observation", info, err)
	}
	assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
}

func TestReadVisibleQuotaHonorsCancellation(t *testing.T) {
	for _, provider := range []Provider{ProviderClaude, ProviderOmp} {
		t.Run("before capture "+string(provider), func(t *testing.T) {
			logPath := installVisibleQuotaTmux(t, "", "")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			info, err := ReadVisibleQuota(ctx, tmux.Pane{ID: "%42"}, provider)
			if info != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadVisibleQuota = (%+v, %v), want context canceled", info, err)
			}
			assertVisibleQuotaCommands(t, logPath, "")
		})
	}
	t.Run("during capture", func(t *testing.T) {
		logPath := installVisibleQuotaTmux(t, "", "block")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		info, err := ReadVisibleQuota(ctx, tmux.Pane{ID: "%42"}, ProviderClaude)
		if info != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReadVisibleQuota = (%+v, %v), want caller deadline", info, err)
		}
		assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
	})
}

func TestReadVisibleQuotaBoundsCaptureWithoutCallerDeadline(t *testing.T) {
	logPath := installVisibleQuotaTmux(t, "", "block")
	started := time.Now()
	info, err := ReadVisibleQuota(context.Background(), tmux.Pane{ID: "%42"}, ProviderClaude)
	if info != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadVisibleQuota = (%+v, %v), want bounded capture deadline", info, err)
	}
	if elapsed := time.Since(started); elapsed > quotaCaptureTimeout+5*time.Second {
		t.Fatalf("capture took %v despite its %v timeout", elapsed, quotaCaptureTimeout)
	}
	assertVisibleQuotaCommands(t, logPath, "capture-pane -t %42 -p -S 0\n")
}
