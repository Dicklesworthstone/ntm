package robot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestAgentTypeToProvider(t *testing.T) {
	tests := []struct {
		agentType string
		expected  string
	}{
		{"claude", "claude"},
		{"cc", "claude"},
		{" claude_code ", "claude"},
		{"codex", "openai"},
		{"cod", "openai"},
		{"openai-codex", "openai"},
		{"gemini", "gemini"},
		{"gmi", "gemini"},
		{"google-gemini", "gemini"},
		{"unknown", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			got := agentTypeToProvider(tt.agentType)
			if got != tt.expected {
				t.Errorf("agentTypeToProvider(%q) = %q, want %q", tt.agentType, got, tt.expected)
			}
		})
	}
}

func TestDetectOAuthStatus(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected OAuthStatus
	}{
		{
			name:     "authentication failed",
			output:   "error: authentication failed",
			expected: OAuthError,
		},
		{
			name:     "unauthorized",
			output:   "401 unauthorized",
			expected: OAuthError,
		},
		{
			name:     "invalid api key",
			output:   "error: invalid api key provided",
			expected: OAuthError,
		},
		{
			name:     "api key not found",
			output:   "api key not found in environment",
			expected: OAuthError,
		},
		{
			name:     "authentication error",
			output:   "authentication error: check credentials",
			expected: OAuthError,
		},
		{
			name:     "token expired",
			output:   "token expired, please reauthenticate",
			expected: OAuthExpired,
		},
		{
			name:     "session expired",
			output:   "session expired",
			expected: OAuthExpired,
		},
		{
			name:     "please log in",
			output:   "please log in to continue",
			expected: OAuthExpired,
		},
		{
			name:     "needs reauth",
			output:   "needs reauth before next request",
			expected: OAuthExpired,
		},
		{
			name:     "refresh token",
			output:   "refresh token failed to renew",
			expected: OAuthExpired,
		},
		{
			name:     "working agent",
			output:   "thinking about the problem...",
			expected: OAuthValid,
		},
		{
			name:     "reading file",
			output:   "reading src/main.go",
			expected: OAuthValid,
		},
		{
			name:     "writing code",
			output:   "writing internal/foo.go",
			expected: OAuthValid,
		},
		{
			name:     "searching",
			output:   "searching for relevant files",
			expected: OAuthValid,
		},
		{
			name:     "analyzing",
			output:   "analyzing test coverage",
			expected: OAuthValid,
		},
		{
			name:     "unknown output",
			output:   "random text",
			expected: OAuthUnknown,
		},
		{
			name:     "empty output",
			output:   "",
			expected: OAuthUnknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := detectOAuthStatus(tt.output)
			if got != tt.expected {
				t.Errorf("detectOAuthStatus(%q) = %v, want %v", tt.output, got, tt.expected)
			}
		})
	}
}

func TestDetectOAuthStatusErrorMessage(t *testing.T) {
	// Verify the error message is populated for error/expired cases
	_, msg := detectOAuthStatus("token expired")
	if msg == "" {
		t.Error("detectOAuthStatus should return a non-empty error message for token expired")
	}
	_, msg = detectOAuthStatus("error: authentication failed")
	if msg == "" {
		t.Error("detectOAuthStatus should return a non-empty error message for auth failed")
	}
	// Valid case should have empty message
	_, msg = detectOAuthStatus("thinking about the problem")
	if msg != "" {
		t.Errorf("detectOAuthStatus valid case should return empty message, got %q", msg)
	}
}

func TestDetectRateLimitStatusFromOutput(t *testing.T) {
	// A current refusal is limited immediately and contributes one observation.
	// Diagnostic vocabulary and retry advice do not establish a refusal, and
	// several synonyms in one banner must not manufacture several events.
	for _, tt := range []struct {
		name         string
		agentType    string
		output       string
		expectStatus RateLimitStatus
		expectCount  int
	}{
		{"rate limit hit", "cc", "error: rate limit exceeded, try again later", RateLimitLimited, 1},
		{"429 error", "cc", "HTTP 429 too many requests", RateLimitLimited, 1},
		{"one refusal with several synonyms", "cc", "rate limit exceeded (429), quota exceeded, too many requests", RateLimitLimited, 1},
		{"clean output", "cc", "successfully completed the task", RateLimitOK, 0},
		{"diagnostic text", "cc", "ratelimit detected", RateLimitOK, 0},
		{"rate-limit hyphenated", "cc", "rate-limit error", RateLimitLimited, 1},
		{"quota exceeded", "cc", "quota exceeded for this billing period", RateLimitLimited, 1},
		{"retry advice alone", "cc", "retry after 30s", RateLimitOK, 0},
		{"empty output", "cc", "", RateLimitOK, 0},
		{"Codex insufficient quota alias", "openai-codex", "error: insufficient_quota", RateLimitLimited, 1},
		{"Codex billing limit alias", "openai-codex", "billing limit reached", RateLimitLimited, 1},
		{"rate-limit implementation discussion", "cod", "Reading rate limit handling: 429, too many requests, quota exceeded, try again, retry after, backoff.", RateLimitOK, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			health := AgentOAuthHealth{AgentType: tt.agentType, RateLimitStatus: RateLimitOK}
			health.observeVisibleRateLimit(tt.output, 100)
			status, count := health.RateLimitStatus, health.RateLimitCount
			if status != tt.expectStatus || count != tt.expectCount {
				t.Errorf("detectRateLimitStatusFromOutput(%q, %q) = (%v, %d), want (%v, %d)",
					tt.output, tt.agentType, status, count, tt.expectStatus, tt.expectCount)
			}
		})
	}
}

func TestDetectRateLimitStatusFromOutput_RespectsAgentContext(t *testing.T) {

	health := AgentOAuthHealth{AgentType: "cc", RateLimitStatus: RateLimitOK}
	health.observeVisibleRateLimit("error: insufficient_quota", 100)
	status, count := health.RateLimitStatus, health.RateLimitCount
	if status != RateLimitOK || count != 0 {
		t.Fatalf("expected non-Codex agent to ignore Codex-specific limit pattern, got status=%v count=%d", status, count)
	}
}

// Exercise the public aggregation path with the real tmux capture and rate
// detector. Only terminal transport and recorded cooldown inputs are fixtures.
func TestGetHealthOAuthCurrentRateLimitEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	script := "#!/bin/sh\nset -eu\ncase \"$1\" in\n" +
		"  -V) printf 'tmux 3.6a\\n' ;;\n" +
		"  has-session) ;;\n" +
		"  list-panes) printf '%s\\n' \"$NTM_OAUTH_TEST_PANES\" ;;\n" +
		"  display-message) printf '%s\\n' \"$NTM_OAUTH_TEST_ACTIVITY\" ;;\n" +
		"  capture-pane)\n" +
		"    if [ \"$NTM_OAUTH_TEST_CAPTURE_FAIL\" = 1 ]; then exit 1; fi\n" +
		"    printf '%s' \"$NTM_OAUTH_TEST_FRAME\" ;;\n" +
		"  *) exit 2 ;;\nesac\n"
	client := tmux.NewClient("")
	client.Binary = filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(client.Binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previousClient })

	const banner = "Rate limit exceeded (429), too many requests; retry in 60s"
	const agyQuota = "Individual quota reached. Please upgrade your subscription. Resets in 104h54m45s."
	const working = "• Working (esc to interrupt)\nError: insufficient_quota\n›\n"
	queuedRows := strings.Repeat("│ queued task detail │\n", 18)
	for i, tc := range []struct {
		name             string
		kind             string
		frame            string
		width, height    int
		recordedCount    int
		cooldown         bool
		captureFails     bool
		wantStatus       RateLimitStatus
		wantCount        int
		wantResetHint    string
		wantResetSeconds int
	}{
		{
			name: "Claude working transcript", kind: "cc",
			frame: banner + "\n✻ Simmering… (esc to interrupt · 12s)\n ❯\n",
			width: 80, height: 24, wantStatus: RateLimitOK,
		},
		{
			name: "Codex working transcript", kind: "cod", frame: working,
			width: 80, height: 24, wantStatus: RateLimitOK,
		},
		{
			name: "narrow Claude working", kind: "cc",
			frame: "✻ Simmering…\n  (esc to interrupt · 12s)\n" + queuedRows + "Rate limit exceeded\n ❯\n",
			width: 26, height: 40, wantStatus: RateLimitOK,
		},
		{
			name: "narrow Codex working", kind: "cod",
			frame: "• Working\n  (esc to interrupt)\n" + queuedRows + "Error: insufficient_quota\n›\n",
			width: 26, height: 40, wantStatus: RateLimitOK,
		},
		{
			name: "offscreen refusal above blank rows", kind: "cc",
			frame: banner + "\n ❯\n\n\n",
			width: 80, height: 3, wantStatus: RateLimitOK,
		},
		{
			name: "current Claude refusal counts once", kind: "cc", frame: banner + "\n ❯\n",
			width: 80, height: 24, wantStatus: RateLimitLimited, wantCount: 1,
		},
		{
			name: "current Codex refusal", kind: "cod", frame: "Error: insufficient_quota\n›\n",
			width: 80, height: 24, wantStatus: RateLimitLimited, wantCount: 1,
		},
		{
			name: "offscreen work cannot hide current refusal", kind: "cc",
			frame: "✻ Simmering… (esc to interrupt · 12s)\n" + banner + "\n ❯\n",
			width: 80, height: 2, wantStatus: RateLimitLimited, wantCount: 1,
		},
		{
			name: "Antigravity individual quota", kind: "agy", frame: agyQuota,
			width: 120, height: 24, wantStatus: RateLimitLimited, wantCount: 1,
			wantResetHint: "Resets in 104h54m45s", wantResetSeconds: 104*3600 + 54*60 + 45,
		},
		{
			name: "narrow Antigravity quota", kind: "agy", frame: agyQuota[:40] + "\n" + agyQuota[40:80] + "\n.",
			width: 40, height: 24, wantStatus: RateLimitLimited, wantCount: 1,
			wantResetHint: "Resets in 104h54m45s", wantResetSeconds: 104*3600 + 54*60 + 45,
		},
		{
			name: "provider reset outlasts recorded backoff", kind: "agy", frame: agyQuota,
			width: 120, height: 24, recordedCount: 1, cooldown: true, wantStatus: RateLimitLimited, wantCount: 1,
			wantResetHint: "Resets in 104h54m45s", wantResetSeconds: 104*3600 + 54*60 + 45,
		},
		{
			name: "Antigravity quota in tool transcript", kind: "agy", frame: "● Ran 1 command\n  " + agyQuota + "\n>\n? for shortcuts",
			width: 120, height: 24, wantStatus: RateLimitOK,
		},
		{
			name: "Antigravity resumed after quota", kind: "agy", frame: agyQuota + "\n>\nesc to cancel · Gemini 4 Neon",
			width: 120, height: 24, wantStatus: RateLimitOK,
		},
		{
			name: "Antigravity completed tool header above viewport", kind: "agy",
			frame: "● Ran 1 command\n" + strings.Repeat("  tool detail\n", 5) + "  Quota exceeded\n>\n? for shortcuts · 1 task(s) · /tasks\n",
			width: 80, height: 3, wantStatus: RateLimitOK,
		},
		// A recorded cooldown is provider-wide and outlives recovery, so it is
		// reported in its own field and does not make a working pane limited.
		{
			name: "recorded cooldown reported beside a working pane", kind: "cod", frame: working,
			width: 80, height: 24, recordedCount: 1, cooldown: true,
			wantStatus: RateLimitOK, wantCount: 1,
		},
		{
			name: "capture failure retains recorded cooldown", kind: "cod",
			width: 80, height: 24, recordedCount: 1, cooldown: true, captureFails: true,
			wantStatus: RateLimitOK, wantCount: 1,
		},
		{
			name: "recorded events retain warning", kind: "cod", frame: working,
			width: 80, height: 24, recordedCount: 3,
			wantStatus: RateLimitWarning, wantCount: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := fmt.Sprintf("oauth-evidence-%d-%d", time.Now().UnixNano(), i)
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // resilience manifests
			if tc.recordedCount > 0 {
				// Recorded the way the session monitor records a rate limit,
				// in the project its manifest names.
				projectDir := t.TempDir()
				tracker := ratelimit.NewRateLimitTracker(projectDir)
				provider := ratelimit.NormalizeProvider(tc.kind)
				for range tc.recordedCount {
					tracker.RecordRateLimitWithCooldown(provider, "send", 120)
				}
				if !tc.cooldown {
					tracker.ClearCooldown(provider) // as `ntm quota --clear` does
				}
				if err := tracker.SaveToDir(projectDir); err != nil {
					t.Fatal(err)
				}
				if err := resilience.SaveManifest(&resilience.SpawnManifest{Session: session, ProjectDir: projectDir}); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("NTM_OAUTH_TEST_PANES", strings.Join([]string{
				"%7", "1", session + "__" + tc.kind + "_1", tc.kind,
				strconv.Itoa(tc.width), strconv.Itoa(tc.height), "1",
				strconv.Itoa(os.Getpid()), "0", tc.kind, "", "", "0",
			}, tmux.FieldSeparator))
			t.Setenv("NTM_OAUTH_TEST_ACTIVITY", strconv.FormatInt(time.Now().Unix(), 10))
			t.Setenv("NTM_OAUTH_TEST_FRAME", tc.frame)
			t.Setenv("NTM_OAUTH_TEST_CAPTURE_FAIL", "0")
			if tc.captureFails {
				t.Setenv("NTM_OAUTH_TEST_CAPTURE_FAIL", "1")
			}

			for range 2 {
				out, err := GetHealthOAuth(session)
				if err != nil || out == nil || !out.Success || len(out.Agents) != 1 || out.Summary.Total != 1 {
					t.Fatalf("GetHealthOAuth() = %+v, %v", out, err)
				}
				health := out.Agents[0]
				if health.RateLimitStatus != tc.wantStatus || health.RateLimitCount != tc.wantCount {
					t.Fatalf("rate health = %+v, want status %s and count %d", health, tc.wantStatus, tc.wantCount)
				}
				if health.ResetHint != tc.wantResetHint || (tc.wantResetSeconds != 0 && health.CooldownRemaining != tc.wantResetSeconds) {
					t.Fatalf("visible reset = %q, cooldown = %d; want %q and %d seconds", health.ResetHint, health.CooldownRemaining, tc.wantResetHint, tc.wantResetSeconds)
				}
				// The pane's own cooldown comes only from the refusal it shows.
				if (health.CooldownRemaining > 0) != (tc.wantResetSeconds > 0) {
					t.Fatalf("CooldownRemaining = %d, want a pane cooldown only from a visible reset (%d)", health.CooldownRemaining, tc.wantResetSeconds)
				}
				// The recorded 120s provider cooldown is still reported, in its own field.
				if recorded := recordedCooldownJSON(t, health); (recorded > 0 && recorded <= 120) != tc.cooldown || (!tc.cooldown && recorded != 0) {
					t.Fatalf("recorded_cooldown_remaining = %d, want a recorded 120s cooldown %t", recorded, tc.cooldown)
				}
				wantOK, wantWarn, wantLimited := 0, 0, 0
				recommendation := "continue"
				switch tc.wantStatus {
				case RateLimitOK:
					wantOK = 1
				case RateLimitWarning:
					wantWarn = 1
				case RateLimitLimited:
					wantLimited = 1
					recommendation = "rotate_provider"
				}
				if out.Summary.RateLimitOK != wantOK || out.Summary.RateLimitWarn != wantWarn || out.Summary.RateLimited != wantLimited {
					t.Fatalf("rate summary = %+v", out.Summary)
				}
				pool, ok := out.Pools[agentTypeToProvider(tc.kind)]
				if !ok || pool.RateLimitedCount != wantLimited || pool.AllRateLimited != (wantLimited == 1) || pool.Recommendation != recommendation {
					t.Fatalf("provider pool = %+v, want recommendation %s", pool, recommendation)
				}
				if got, want := recordedCooldownJSON(t, pool), recordedCooldownJSON(t, health); got != want {
					t.Fatalf("pool recorded_cooldown_remaining = %d, want its only pane's %d", got, want)
				}
			}
		})
	}
}

// recordedCooldownJSON reads recorded_cooldown_remaining from v's robot JSON,
// the contract agents consume. A missing field reads as -1.
func recordedCooldownJSON(t *testing.T, v any) int {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	seconds, ok := fields["recorded_cooldown_remaining"].(float64)
	if !ok {
		return -1
	}
	return int(seconds)
}

// bd-o6mi7 follow-up: the recorded cooldown is keyed by provider, so treating
// it as pane status marked every pane of the provider limited while one was
// refused, and kept them limited after it recovered. Three Claude panes, one
// showing a refusal, with the monitor's recorded cooldown: the pool must route
// to the two working panes, then continue once the refusal clears, while the
// recorded cooldown stays visible in its own field throughout.
//
// No-Claim: green proves the health aggregation and its JSON. Only the tmux
// transport and the recorded tracker file are fixtures; it does not run the
// session monitor (backoff_test.go does) or prove which account a pane uses.
func TestGetHealthOAuthRecordedCooldownDoesNotLimitHealthyPanes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("deterministic tmux transport requires a POSIX shell")
	}
	script := "#!/bin/sh\nset -eu\ncase \"$1\" in\n" +
		"  -V) printf 'tmux 3.6a\\n' ;;\n" +
		"  has-session) ;;\n" +
		"  list-panes) printf '%s\\n' \"$NTM_OAUTH_TEST_PANES\" ;;\n" +
		"  display-message) printf '%s\\n' \"$NTM_OAUTH_TEST_ACTIVITY\" ;;\n" +
		"  capture-pane)\n" +
		"    case \"$*\" in\n" +
		"      *%7*) printf '%s' \"$NTM_OAUTH_TEST_REFUSED_FRAME\" ;;\n" +
		"      *) printf '%s' \"$NTM_OAUTH_TEST_WORKING_FRAME\" ;;\n" +
		"    esac ;;\n" +
		"  *) exit 2 ;;\nesac\n"
	client := tmux.NewClient("")
	client.Binary = filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(client.Binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	previousClient := tmux.DefaultClient
	tmux.DefaultClient = client
	t.Cleanup(func() { tmux.DefaultClient = previousClient })
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // resilience manifests

	session := fmt.Sprintf("oauth-recorded-pool-%d", time.Now().UnixNano())
	projectDir := t.TempDir()
	tracker := ratelimit.NewRateLimitTracker(projectDir)
	tracker.RecordRateLimitWithCooldown(ratelimit.NormalizeProvider("cc"), "send", 120)
	if err := tracker.SaveToDir(projectDir); err != nil {
		t.Fatal(err)
	}
	if err := resilience.SaveManifest(&resilience.SpawnManifest{Session: session, ProjectDir: projectDir}); err != nil {
		t.Fatal(err)
	}
	var panes []string
	for i, id := range []string{"%7", "%8", "%9"} {
		panes = append(panes, strings.Join([]string{
			id, strconv.Itoa(i + 1), fmt.Sprintf("%s__cc_%d", session, i+1), "cc",
			"80", "24", "1", strconv.Itoa(os.Getpid()), "0", "cc", "", "", "0",
		}, tmux.FieldSeparator))
	}
	t.Setenv("NTM_OAUTH_TEST_PANES", strings.Join(panes, "\n"))
	t.Setenv("NTM_OAUTH_TEST_ACTIVITY", strconv.FormatInt(time.Now().Unix(), 10))
	const working = "✻ Working… (esc to interrupt · 12s)\n ❯\n"
	t.Setenv("NTM_OAUTH_TEST_WORKING_FRAME", working)

	for _, phase := range []struct {
		name, refusedFrame string
		limitedPanes       []int
		rateLimited        int
		healthy            int
		recommendation     string
	}{
		{"one pane refused", "Rate limit exceeded (429), too many requests; retry in 60s\n ❯\n", []int{1}, 1, 2, "route_to_healthy_panes"},
		{"refusal cleared", working, nil, 0, 3, "continue"},
	} {
		t.Setenv("NTM_OAUTH_TEST_REFUSED_FRAME", phase.refusedFrame)
		out, err := GetHealthOAuth(session)
		if err != nil || out == nil || !out.Success || len(out.Agents) != 3 {
			t.Fatalf("%s: GetHealthOAuth() = %+v, %v", phase.name, out, err)
		}
		var limited []int
		for _, health := range out.Agents {
			if health.RateLimitStatus == RateLimitLimited {
				limited = append(limited, health.Pane)
			}
		}
		if fmt.Sprint(limited) != fmt.Sprint(phase.limitedPanes) || out.Summary.RateLimited != phase.rateLimited {
			t.Fatalf("%s: limited panes = %v (summary %+v), want %v", phase.name, limited, out.Summary, phase.limitedPanes)
		}
		pool := out.Pools["claude"]
		if pool.RateLimitedCount != phase.rateLimited || pool.AllRateLimited || pool.HealthyPanesRemaining != phase.healthy || pool.Recommendation != phase.recommendation {
			t.Fatalf("%s: claude pool = %+v, want %d limited, %d healthy, %s", phase.name, pool, phase.rateLimited, phase.healthy, phase.recommendation)
		}
		for _, health := range out.Agents {
			if recorded := recordedCooldownJSON(t, health); recorded <= 0 || recorded > 120 {
				t.Fatalf("%s: pane %d recorded_cooldown_remaining = %d, want the recorded 120s provider cooldown", phase.name, health.Pane, recorded)
			}
		}
		if got := strings.Count(out.Display, "(recorded provider cooldown: "); got != 3 {
			t.Fatalf("%s: display names the recorded provider cooldown on %d panes, want 3:\n%s", phase.name, got, out.Display)
		}
		if recorded := recordedCooldownJSON(t, pool); recorded <= 0 || recorded > 120 {
			t.Fatalf("%s: pool recorded_cooldown_remaining = %d, want the recorded 120s provider cooldown", phase.name, recorded)
		}
	}
}

func TestRateLimitWarningThreshold(t *testing.T) {
	// The warning threshold constant should be 3
	if RateLimitWarningThreshold != 3 {
		t.Errorf("RateLimitWarningThreshold = %d, want 3", RateLimitWarningThreshold)
	}
}

func TestCountErrorsInOutput(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected int
	}{
		{
			name:     "no errors",
			output:   "success",
			expected: 0,
		},
		{
			name:     "single error",
			output:   "error occurred",
			expected: 1,
		},
		{
			name:     "multiple errors",
			output:   "error: connection failed with timeout exception",
			expected: 4, // error, failed, timeout, exception
		},
		{
			name:     "panic",
			output:   "goroutine panic in handler",
			expected: 1,
		},
		{
			name:     "connection refused",
			output:   "connection refused by remote host",
			expected: 1,
		},
		{
			name:     "empty output",
			output:   "",
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := countErrorsInOutput(tt.output)
			if got != tt.expected {
				t.Errorf("countErrorsInOutput(%q) = %d, want %d", tt.output, got, tt.expected)
			}
		})
	}
}

// TestFormatOAuthHealthDisplay verifies the human-readable display format.
func TestFormatOAuthHealthDisplay(t *testing.T) {
	output := &OAuthHealthOutput{
		Agents: []AgentOAuthHealth{
			{
				AgentType:       "cc",
				Pane:            1,
				OAuthStatus:     OAuthValid,
				RateLimitStatus: RateLimitOK,
				LastActivitySec: 120,
			},
			{
				AgentType:       "cc",
				Pane:            2,
				OAuthStatus:     OAuthValid,
				RateLimitStatus: RateLimitWarning,
				RateLimitCount:  3,
				LastActivitySec: 30,
			},
			{
				AgentType:       "cod",
				Pane:            3,
				OAuthStatus:     OAuthExpired,
				RateLimitStatus: RateLimitLimited,
				RateLimitCount:  5,
				LastActivitySec: 5,
			},
		},
	}

	display := FormatOAuthHealthDisplay(output)
	if display == "" {
		t.Fatal("FormatOAuthHealthDisplay returned empty string")
	}

	// Check header
	if !oauthContainsSubstr(display, "OAuth/Rate Status:") {
		t.Error("display missing header")
	}
	// Check agent lines
	if !oauthContainsSubstr(display, "cc-1:") {
		t.Error("display missing cc-1 agent")
	}
	if !oauthContainsSubstr(display, "cc-2:") {
		t.Error("display missing cc-2 agent")
	}
	if !oauthContainsSubstr(display, "cod-3:") {
		t.Error("display missing cod-3 agent")
	}
	// Check OAuth icons
	if !oauthContainsSubstr(display, "\u2713") {
		t.Error("display missing checkmark for valid OAuth")
	}
	if !oauthContainsSubstr(display, "EXP") {
		t.Error("display missing EXP for expired OAuth")
	}
	// Check rate labels
	if !oauthContainsSubstr(display, "OK") {
		t.Error("display missing OK rate label")
	}
	if !oauthContainsSubstr(display, "WARN") {
		t.Error("display missing WARN rate label")
	}
	if !oauthContainsSubstr(display, "LIMITED") {
		t.Error("display missing LIMITED rate label")
	}
	// Check rate limit count annotation
	if !oauthContainsSubstr(display, "rate-limit count:") {
		t.Error("display missing rate limit count annotation")
	}
}

func TestFormatOAuthHealthDisplayNoAgents(t *testing.T) {
	output := &OAuthHealthOutput{Agents: []AgentOAuthHealth{}}
	display := FormatOAuthHealthDisplay(output)
	if display != "OAuth/Rate Status: (no agents)" {
		t.Errorf("unexpected display for no agents: %q", display)
	}
}

func TestFormatOAuthHealthDisplayNil(t *testing.T) {
	display := FormatOAuthHealthDisplay(nil)
	if display != "OAuth/Rate Status: (no agents)" {
		t.Errorf("unexpected display for nil: %q", display)
	}
}

// TestOAuthHealthOutputJSONStructure verifies the JSON output includes
// all expected fields.
func TestOAuthHealthOutputJSONStructure(t *testing.T) {
	output := OAuthHealthOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "test-session",
		Agents: []AgentOAuthHealth{
			{
				Pane:            1,
				AgentType:       "cc",
				Provider:        "claude",
				OAuthStatus:     OAuthValid,
				RateLimitStatus: RateLimitOK,
				LastActivitySec: 60,
			},
		},
		Summary: OAuthHealthSummary{
			Total:       1,
			OAuthValid:  1,
			RateLimitOK: 1,
		},
		Display: "OAuth/Rate Status:\n  cc-1: OAuth=\u2713 Rate=OK      Last=1m ago",
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	// Unmarshal into generic map to check structure
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	// Check top-level fields
	requiredFields := []string{"success", "timestamp", "session", "agents", "pools", "summary", "display"}
	for _, f := range requiredFields {
		if _, ok := m[f]; !ok {
			t.Errorf("JSON missing required field %q", f)
		}
	}

	// Check that success is true
	if s, ok := m["success"].(bool); !ok || !s {
		t.Error("expected success=true in JSON")
	}

	// Check agents array structure
	agents, ok := m["agents"].([]interface{})
	if !ok || len(agents) != 1 {
		t.Fatalf("expected agents array with 1 element, got %v", m["agents"])
	}
	agent, ok := agents[0].(map[string]interface{})
	if !ok {
		t.Fatal("agent should be an object")
	}

	agentFields := []string{"pane", "agent_type", "provider", "oauth_status", "rate_limit_status", "last_activity_sec"}
	for _, f := range agentFields {
		if _, ok := agent[f]; !ok {
			t.Errorf("agent JSON missing field %q", f)
		}
	}

	// Check summary structure
	summary, ok := m["summary"].(map[string]interface{})
	if !ok {
		t.Fatal("summary should be an object")
	}
	summaryFields := []string{"total", "oauth_valid", "oauth_expired", "oauth_error", "oauth_unknown", "rate_limit_ok", "rate_limit_warn", "rate_limited"}
	for _, f := range summaryFields {
		if _, ok := summary[f]; !ok {
			t.Errorf("summary JSON missing field %q", f)
		}
	}
}

func TestSummarizeOAuthProviderPools(t *testing.T) {
	pools := summarizeOAuthProviderPools([]AgentOAuthHealth{
		{Pane: 3, Provider: "openai", OAuthStatus: OAuthValid, RateLimitStatus: RateLimitLimited},
		{Pane: 1, Provider: "openai", OAuthStatus: OAuthValid, RateLimitStatus: RateLimitOK},
		{Pane: 2, Provider: "claude", OAuthStatus: OAuthValid, RateLimitStatus: RateLimitLimited},
		{Pane: 4, Provider: "claude", OAuthStatus: OAuthExpired, RateLimitStatus: RateLimitLimited},
	})

	openAIPool := pools["openai"]
	if openAIPool.RateLimitedCount != 1 || openAIPool.AllRateLimited || openAIPool.HealthyPanesRemaining != 1 || openAIPool.Recommendation != "route_to_healthy_panes" {
		t.Fatalf("openai pool = %+v", openAIPool)
	}
	if len(openAIPool.Panes) != 2 || openAIPool.Panes[0] != 1 || openAIPool.Panes[1] != 3 {
		t.Fatalf("openai panes = %v, want sorted [1 3]", openAIPool.Panes)
	}

	claudePool := pools["claude"]
	if !claudePool.AllRateLimited || claudePool.HealthyPanesRemaining != 0 || claudePool.Recommendation != "rotate_provider" {
		t.Fatalf("claude pool = %+v", claudePool)
	}
}

// TestExitCodeForResponse is the ntm#207 unit guard for the shared exit-code
// mapping: a robot envelope that reports success:false must map to a nonzero
// process exit code so agents branching on the shell status don't treat a
// failure as success.
func TestExitCodeForResponse(t *testing.T) {
	tests := []struct {
		name string
		resp RobotResponse
		want int
	}{
		{"success", NewRobotResponse(true), 0},
		{
			"session_not_found",
			NewErrorResponse(errors.New("no session"), ErrCodeSessionNotFound, ""),
			1,
		},
		{
			"internal_error",
			NewErrorResponse(errors.New("boom"), ErrCodeInternalError, ""),
			1,
		},
		{
			"not_implemented",
			NewErrorResponse(errors.New("later"), ErrCodeNotImplemented, ""),
			2,
		},
		{
			"not_implemented_ignores_stale_error_meta",
			func() RobotResponse {
				resp := NewErrorResponse(errors.New("later"), ErrCodeNotImplemented, "")
				resp.Meta = NewResponseMeta("x").WithExitCode(1)
				return resp
			}(),
			2,
		},
		{
			"failure_without_code",
			RobotResponse{Success: false},
			1,
		},
		{
			"success_ignores_nonzero_meta",
			NewRobotResponseWithMeta(true, NewResponseMeta("x").WithExitCode(2)),
			0,
		},
		{
			"dependency_missing_cannot_claim_unavailable_exit",
			func() RobotResponse {
				resp := NewErrorResponse(errors.New("missing"), ErrCodeDependencyMissing, "")
				resp.Meta = NewResponseMeta("x").WithExitCode(2)
				return resp
			}(),
			1,
		},
		{
			"legacy_meta_exit_code_is_normalized",
			NewRobotResponseWithMeta(false, NewResponseMeta("x").WithExitCode(3)),
			1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExitCodeForResponse(tt.resp); got != tt.want {
				t.Errorf("ExitCodeForResponse(%s) = %d, want %d", tt.name, got, tt.want)
			}
		})
	}
}

func TestNormalizeProcessExitCode(t *testing.T) {
	tests := map[int]int{-10: 1, -1: 1, 0: 0, 1: 1, 2: 2, 3: 1, 50: 1}
	for input, want := range tests {
		if got := NormalizeProcessExitCode(input); got != want {
			t.Errorf("NormalizeProcessExitCode(%d) = %d, want %d", input, got, want)
		}
	}
}

func TestEncodeErrorJSONReturnsTypedUnavailableResult(t *testing.T) {
	originalFormat := GetOutputFormat()
	SetOutputFormat(FormatTOON)
	t.Cleanup(func() { SetOutputFormat(originalFormat) })

	out, err := captureStdout(t, func() error {
		return EncodeErrorJSON(errors.New("feature unavailable"), ErrCodeNotImplemented, "use another command", "robot-test")
	})
	var result *ProcessExitError
	if !errors.As(err, &result) {
		t.Fatalf("EncodeErrorJSON() error = %T, want *ProcessExitError", err)
	}
	if result.ExitCode() != 2 || !result.JSONWritten() {
		t.Fatalf("process result = (exit=%d, JSONWritten=%v), want (2, true)", result.ExitCode(), result.JSONWritten())
	}

	var payload RobotResponse
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("EncodeErrorJSON() did not emit JSON: %v\noutput=%q", err, out)
	}
	if payload.Success || payload.ErrorCode != ErrCodeNotImplemented || payload.OutputFormat != string(FormatJSON) {
		t.Fatalf("failure envelope = %+v, want NOT_IMPLEMENTED JSON response", payload)
	}
}

// TestPrintHealthOAuthFailingCallExitsNonzero is the ntm#207 regression guard.
// A failing --robot-health-oauth call (here: an unknown session) must (a) still
// print the JSON envelope carrying success:false + an error_code, and (b) make
// PrintHealthOAuth return a nonzero exit code so the process exits nonzero. It
// also proves the negative: a synthetic success envelope maps to exit 0.
func TestPrintHealthOAuthFailingCallExitsNonzero(t *testing.T) {
	// A session name that cannot exist in the test environment.
	session := "ntm-207-nonexistent-session-xyz"

	var code int
	out, _ := captureStdout(t, func() error {
		code = PrintHealthOAuth(session)
		return nil
	})

	if code == 0 {
		t.Errorf("PrintHealthOAuth returned exit code 0 for a failing call; want nonzero")
	}

	// The JSON payload must still be emitted with success:false.
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("PrintHealthOAuth did not print valid JSON: %v\noutput=%q", err, out)
	}
	if s, ok := m["success"].(bool); !ok || s {
		t.Errorf("expected success=false in failing-call JSON, got %v", m["success"])
	}
	if _, ok := m["error_code"]; !ok {
		t.Errorf("expected error_code in failing-call JSON, got keys %v", m)
	}

	// Positive control: a success envelope maps to exit 0.
	if got := ExitCodeForResponse(NewRobotResponse(true)); got != 0 {
		t.Errorf("passing call exit code = %d, want 0", got)
	}
}

// TestOAuthHealthSummaryCountsUnknownDistinctly guards the ntm#207 secondary:
// an "unknown" OAuth status must be counted in its own summary bucket and never
// folded into oauth_valid, so the summary invariant
// total == valid+expired+error+unknown holds and a live-but-indeterminate agent
// never reads as healthy.
func TestOAuthHealthSummaryCountsUnknownDistinctly(t *testing.T) {
	s := OAuthHealthSummary{
		Total:        3,
		OAuthValid:   1,
		OAuthExpired: 0,
		OAuthError:   1,
		OAuthUnknown: 1,
	}
	if s.OAuthValid+s.OAuthExpired+s.OAuthError+s.OAuthUnknown != s.Total {
		t.Errorf("summary buckets %d+%d+%d+%d != total %d",
			s.OAuthValid, s.OAuthExpired, s.OAuthError, s.OAuthUnknown, s.Total)
	}
	// oauthIcon must render unknown distinctly from valid.
	if oauthIcon(OAuthUnknown) == oauthIcon(OAuthValid) {
		t.Errorf("unknown OAuth icon must differ from valid icon")
	}
}

// TestFormatLastActivity verifies the duration formatting helper.
func TestFormatLastActivity(t *testing.T) {
	tests := []struct {
		sec      int
		expected string
	}{
		{-1, "now"},
		{0, "0s ago"},
		{30, "30s ago"},
		{59, "59s ago"},
		{60, "1m ago"},
		{120, "2m ago"},
		{3599, "59m ago"},
		{3600, "1h ago"},
		{7200, "2h ago"},
	}

	for _, tt := range tests {
		got := formatLastActivity(tt.sec)
		if got != tt.expected {
			t.Errorf("formatLastActivity(%d) = %q, want %q", tt.sec, got, tt.expected)
		}
	}
}

// TestOAuthIcons verifies icon/label helper functions.
func TestOAuthIcons(t *testing.T) {
	if oauthIcon(OAuthValid) != "\u2713" {
		t.Error("OAuthValid icon should be checkmark")
	}
	if oauthIcon(OAuthExpired) != "EXP" {
		t.Error("OAuthExpired icon should be EXP")
	}
	if oauthIcon(OAuthError) != "ERR" {
		t.Error("OAuthError icon should be ERR")
	}
	if oauthIcon(OAuthUnknown) != "?" {
		t.Error("OAuthUnknown icon should be ?")
	}
}

func TestRateLabels(t *testing.T) {
	if rateLabel(RateLimitOK) != "OK" {
		t.Error("RateLimitOK label should be OK")
	}
	if rateLabel(RateLimitWarning) != "WARN" {
		t.Error("RateLimitWarning label should be WARN")
	}
	if rateLabel(RateLimitLimited) != "LIMITED" {
		t.Error("RateLimitLimited label should be LIMITED")
	}
}

func oauthContainsSubstr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(s) > 0 && oauthContainsCheck(s, sub))
}

func oauthContainsCheck(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
