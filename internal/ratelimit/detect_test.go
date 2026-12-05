package ratelimit

import (
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

// Realistic banner fixtures captured from (or modeled directly on) actual
// agent CLI output for bd-wtm0w.
const (
	codexHitUsageLimitBanner = `■ You've hit your usage limit. Upgrade to Pro (https://openai.com/chatgpt/pricing)
or try again at 7:00 PM.

› Type a message
  47% context left · ? for shortcuts`

	codexHaveHitUsageLimitBanner = `■ You have hit your usage limit. To get more access now, send a new request
after your limit resets at 11:30 AM (America/New_York).`

	codexUsageLimitReachedBanner = `error: usage limit reached — resets at 3:00 AM (UTC). Upgrade to continue
using Codex, or wait for your limit to reset.`

	codexPlanLimitReachedBanner = `Plan limit reached. Upgrade to continue, or try again at 9:15 pm.`

	claudeHitLimitBanner = `Claude usage limit reached. Your limit will reset at 7pm (America/New_York).

  > continue where we left off`

	geminiQuotaBanner = `[API Error: 429 RESOURCE_EXHAUSTED: Quota exceeded for quota metric
'Generate Content API requests per minute' ... please retry later]`
)

func TestDetectRateLimit_UsageLimitBanners(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		wantLimited bool
	}{
		{"codex_hit_usage_limit", codexHitUsageLimitBanner, true},
		{"codex_have_hit_usage_limit", codexHaveHitUsageLimitBanner, true},
		{"codex_usage_limit_reached", codexUsageLimitReachedBanner, true},
		{"codex_plan_limit_reached", codexPlanLimitReachedBanner, true},
		{"claude_hit_limit", claudeHitLimitBanner, true},
		{"gemini_quota_exhausted", geminiQuotaBanner, true},
		{"benign_retry_limit", "increase the limit of retries to 5 before failing the request", false},
		{"benign_speed_limit", "the speed limit is 65 mph on this stretch", false},
		{"benign_memory_limit", "set the container memory limit to 512MB in the deployment spec", false},
		{"benign_upgrade", "run brew upgrade to continue with the install", false},
		{"empty", "", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			det := DetectRateLimit(tc.output)
			if det.RateLimited != tc.wantLimited {
				t.Errorf("DetectRateLimit(%q).RateLimited = %v, want %v",
					tc.output, det.RateLimited, tc.wantLimited)
			}
			if tc.wantLimited && det.Source != "output" {
				t.Errorf("Source = %q, want %q", det.Source, "output")
			}
		})
	}
}

func TestDetectRateLimitForAgent_CodexUsageBanner(t *testing.T) {
	for _, banner := range []string{
		codexHitUsageLimitBanner,
		codexHaveHitUsageLimitBanner,
		codexUsageLimitReachedBanner,
		codexPlanLimitReachedBanner,
	} {
		det := DetectRateLimitForAgent(banner, "cod")
		if !det.RateLimited {
			t.Errorf("DetectRateLimitForAgent(cod) missed banner: %q", banner)
		}
	}

	// The banners must also be caught for panes whose agent type hint is
	// wrong or missing (field evidence: codex banners on mis-hinted panes).
	if det := DetectRateLimitForAgent(codexHitUsageLimitBanner, "claude"); !det.RateLimited {
		t.Error("codex usage-limit banner should be detected regardless of agent-type hint")
	}
}

func TestDetectCodexRateLimit_NewPhrasings(t *testing.T) {
	tests := []struct {
		output string
		want   bool
	}{
		{"You've hit your usage limit.", true},
		{"You have hit your usage limit.", true},
		{"usage limit reached", true},
		{"Plan limit reached", true},
		{"plan limits reached for this workspace", true},
		{"increase the limit of retries", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := DetectCodexRateLimit(tc.output); got != tc.want {
			t.Errorf("DetectCodexRateLimit(%q) = %v, want %v", tc.output, got, tc.want)
		}
	}
}

func TestExtractResetHint(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "codex_try_again_at",
			output: codexHitUsageLimitBanner,
			want:   "try again at 7:00 PM",
		},
		{
			name:   "codex_resets_at_tz",
			output: codexHaveHitUsageLimitBanner,
			want:   "resets at 11:30 AM (America/New_York)",
		},
		{
			name:   "claude_reset_at_7pm",
			output: claudeHitLimitBanner,
			want:   "reset at 7pm (America/New_York)",
		},
		{
			name:   "bare_resets_ampm",
			output: "You've hit your limit · resets 4pm",
			want:   "resets 4pm",
		},
		{
			name:   "available_again_at",
			output: "Service capacity reached; available again at 10:30 AM.",
			want:   "available again at 10:30 AM",
		},
		{
			name:   "no_hint",
			output: "increase the limit of retries to 5",
			want:   "",
		},
		{
			name:   "empty",
			output: "",
			want:   "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractResetHint(tc.output)
			if tc.want == "" {
				if got != "" {
					t.Errorf("ExtractResetHint(%q) = %q, want empty", tc.output, got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("ExtractResetHint(%q) = %q, want it to contain %q", tc.output, got, tc.want)
			}
		})
	}
}

func TestDetectRateLimit_SurfacesResetHint(t *testing.T) {
	det := DetectRateLimit(codexHitUsageLimitBanner)
	if !det.RateLimited {
		t.Fatal("expected RateLimited for codex usage-limit banner")
	}
	if !strings.Contains(det.ResetHint, "try again at 7:00 PM") {
		t.Errorf("ResetHint = %q, want it to contain %q", det.ResetHint, "try again at 7:00 PM")
	}
}

func TestDetectRateLimitForAgentAntigravityLiveEvidence(t *testing.T) {
	t.Parallel()

	const background = ">\n? for shortcuts · 1 task(s) · /tasks\n"
	const foreground = ">\nesc to cancel\n"
	for _, tc := range []struct {
		name        string
		output      string
		wantLimited bool
		wantWait    int
	}{
		{"prose with owned job", "Reviewed rate limit handling and quota configuration.\n" + background, false, 0},
		{"quoted provider phrase", "The docs quote: You've hit your usage limit.\n" + background, false, 0},
		{"completed tool result", "● Ran 1 command\n  status 429; retry in 60s\n" + background, false, 0},
		{"completed quota tool result", "● Ran 1 command\n  [API Error: You exceeded your current quota.]\n" + background, false, 0},
		{"foreground supersedes old wall", "Quota exceeded; retry in 60s\n" + foreground, false, 0},
		{"foreground supersedes current quota wall", "[API Error: You exceeded your current quota.]\n" + foreground, false, 0},
		{"new wall below foreground", foreground + "Quota exceeded; retry in 60s\n", true, 60},
		{"new current quota wall below foreground", foreground + "[API Error: You exceeded your current quota.]\n", true, 0},
		{"real wall with owned job", "Quota exceeded; retry in 60s\n" + background, true, 60},
		{"api wall with owned job", "[API Error: 429 RESOURCE_EXHAUSTED: retry in 60s]\n" + background, true, 60},
		{"current quota wall without retry", "[API Error: You exceeded your current quota.]\n" + background, true, 0},
		{"quota has been exceeded", "Your quota has been exceeded.\n" + background, true, 0},
		{"usage limit wall", "■ You've hit your usage limit; retry in 60s\n" + background, true, 60},
		{"curly apostrophe usage limit wall", "■ You’ve reached your usage limit; retry in 60s\n" + background, true, 60},
		{"have hit usage limit wall", "■ You have hit your usage limit; retry in 60s\n" + background, true, 60},
		{"colored current quota wall", "\x1b[31m[API Error: You exceeded your current quota.]\x1b[0m\n" + background, true, 0},
		{"no active work", "Quota exceeded; retry in 60s\n", true, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectRateLimitForAgent(tc.output, "antigravity")
			if got.RateLimited != tc.wantLimited {
				t.Fatalf("RateLimited = %v, want %v: %+v", got.RateLimited, tc.wantLimited, got)
			}
			if got.WaitSeconds != tc.wantWait {
				t.Fatalf("WaitSeconds = %d, want %d", got.WaitSeconds, tc.wantWait)
			}
			if tc.wantLimited && got.Source != detectionSourceOutput {
				t.Fatalf("Source = %q, want %q", got.Source, detectionSourceOutput)
			}
			if !tc.wantLimited && got.ResetHint != "" {
				t.Fatalf("historical reset hint survived: %+v", got)
			}
		})
	}
}

func TestLiveRateLimitBanner(t *testing.T) {
	const current = "You've hit your usage limit."
	for _, tc := range []struct {
		name    string
		kind    agent.AgentType
		output  string
		limited bool
	}{
		{"Codex banner with footer", "cod", codexHitUsageLimitBanner, true},
		{"Codex wrapped reset", "cod", codexHaveHitUsageLimitBanner, true},
		{"Codex upgrade", "cod", codexUsageLimitReachedBanner, true},
		{"Codex plan", "cod", codexPlanLimitReachedBanner, true},
		{"Gemini wrapped quota error", "gmi", geminiQuotaBanner, true},
		{"Claude reset", "cc", "You've hit your limit · resets 4pm\n  ❯", true},
		{"standalone API status", "agy", "[API Error: 429]", true},
		{"numeric transcript row", "cod", "429 files were updated.", false},
		{"retry advice", "cod", "Please try again later", false},
		{"user discussing quotas", "cc", "I hit rate limit testing the client", false},
		{"real error before newer turn", "cc", current + "\nFinished the task.\n❯", false},
		{"error before new draft", "cod", current + "\n› please analyze this code", false},
		{"error before dialog", "cc", current + "\nDo you trust this workspace?\nYes\nNo", false},
		{"active even with explicit text", "cc", "✻ Simmering… (esc to interrupt · 12s)\n" + current, false},
		{"active Gemini", "gmi", "⠋ Thinking (esc to cancel)\n" + current, false},
		{"Antigravity individual quota", "agy", "Individual quota reached. Please upgrade your subscription. Resets in 104h54m45s.", true},
		{"wrapped Antigravity individual quota", "agy", "Individual quota reached. Please upgrade your subscription. Resets in 104h54m45s\n.", true},
		{"wrapped quota superseded by a response", "agy", "Individual quota reached. Please upgrade your subscription. Resets in 104h54m45s\n.\nTask complete", false},
		{"Antigravity completed tool result", "agy", "● Ran 1 command\n  Quota exceeded\n>\n? for shortcuts", false},
		{"Antigravity newer refusal", "agy", ">\nesc to cancel · Gemini 4 Neon\nQuota exceeded; retry in 60s", true},
		{"Antigravity resumed work", "agy", "Quota exceeded; retry in 60s\n>\nesc to cancel · Gemini 4 Neon", false},
		{"Codex insufficient quota", "openai-codex", "Error: insufficient_quota\n›", true},
		{"Codex billing refusal", "cod", "billing limit reached", true},
		{"Codex token throughput refusal", "cod", "Error: tokens per min exceeded", true},
		{"Codex request throughput refusal", "cod", "Error: requests per min limit", true},
		{"Codex provider refusal", "cod", "Error: OpenAI rate limit exceeded", true},
		{"Codex usage cap refusal", "cod", "usage cap reached", true},
		{"Codex API refusal", "cod", "api.openai.com returned 429", true},
		{"Codex quota is provider specific", "cc", "Error: insufficient_quota", false},
		{"Codex throughput documentation", "cod", "tokens per min limit is configured here", false},
		{"Codex quota discussion", "cod", "The insufficient_quota and billing limit reached errors use this handler.", false},
		{"Codex working quota transcript", "cod", "• Working (12s • esc to interrupt)\nError: insufficient_quota", false},
		{"Codex refusal before newer response", "cod", "Error: insufficient_quota\nFinished the requested change.\n›", false},
		{"refusal followed by retry progress", "cc", "Rate limit exceeded; retry in 60s\n" + strings.Repeat("retrying request\n", 25), true},
		{"retry progress without refusal", "cc", strings.Repeat("retrying request\n", 25), false},
		{"refusal outside retry context", "cc", "Rate limit exceeded; retry in 60s\n" + strings.Repeat("retrying request\n", 50), false},
		{"response supersedes refusal before retry progress", "cc", "Rate limit exceeded; retry in 60s\nCompleted the task.\n" + strings.Repeat("retrying request\n", 25), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LiveRateLimitBanner(tc.output, tc.kind, 80)
			if (got != "") != tc.limited {
				t.Fatalf("LiveRateLimitBanner(%q)=%q, want limited %t", tc.output, got, tc.limited)
			}
		})
	}
}
