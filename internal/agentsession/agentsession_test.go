package agentsession

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	processutil "github.com/Dicklesworthstone/ntm/internal/process"
	"github.com/Dicklesworthstone/ntm/internal/shellword"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func (d *Discoverer) Discover(agentType, workDir string, panePID int) *Info {
	return d.DiscoverContext(context.Background(), agentType, workDir, panePID)
}

// waitForCmdline waits until pid shows a command line. Start returns when the
// exec pipe closes, which is before the kernel fills in the new image's argv, and
// discovery reading that empty argv would find no agent.
func waitForCmdline(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(processutil.GetCmdlineContext(t.Context(), pid)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("process %d never showed a command line", pid)
		}
		time.Sleep(time.Millisecond)
	}
}

func nativeDiscoverer(home string) *Discoverer {
	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return home, nil }
	discoverer.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info { return nil }
	discoverer.findProcessStart = func(int, string) int64 { return 0 }
	return discoverer
}

type manualDeadlineContext struct {
	done chan struct{}
	once sync.Once
}

func newManualDeadlineContext() *manualDeadlineContext {
	return &manualDeadlineContext{done: make(chan struct{})}
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *manualDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *manualDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
func (c *manualDeadlineContext) Value(any) any { return nil }
func (c *manualDeadlineContext) expire()       { c.once.Do(func() { close(c.done) }) }

func TestResumeProvider(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"cc":              "claude",
		"claude":          "claude",
		"claude-code":     "claude",
		"CC":              "claude",
		"cod":             "codex",
		"codex":           "codex",
		"gmi":             "gemini",
		"gemini":          "gemini",
		"agy":             "antigravity",
		"antigravity":     "antigravity",
		"antigravity-cli": "antigravity",
		"AGY":             "antigravity",
		"user":            "",
		"cursor":          "",
		"":                "",
		"  cc  ":          "claude",
	}
	for in, want := range cases {
		if got := ResumeProvider(in); got != want {
			t.Errorf("ResumeProvider(%q) = %q, want %q", in, got, want)
		}
	}

	// gmi and agy are distinct providers (shared ~/.gemini parent, different
	// stores) and must never collapse into the same provider name.
	if ResumeProvider("gmi") == ResumeProvider("agy") {
		t.Errorf("gmi and agy must map to distinct providers, both = %q", ResumeProvider("gmi"))
	}
}

func TestEncodeClaudeProjectDir(t *testing.T) {
	t.Parallel()
	// Claude Code encodes a cwd as `cwd.replace(/[^a-zA-Z0-9]/g, "-")` — ALL
	// non-alphanumerics (including '_' and '.') collapse to '-'. Expectations are
	// verified against the real ~/.claude/projects session dirs (e.g.
	// /data/projects/beads_rust -> -data-projects-beads-rust, which holds the
	// actual .jsonl sessions; the underscore variant is an empty stub).
	cases := map[string]string{
		"/data/projects/ntm":            "-data-projects-ntm",
		"/home/u/my.app":                "-home-u-my-app",
		"/a/b_c":                        "-a-b-c",
		"/data/projects/mcp_agent_mail": "-data-projects-mcp-agent-mail",
		"/data/projects/coding_agent_session_search": "-data-projects-coding-agent-session-search",
		"/data/projects/jeffreys-skills.md":          "-data-projects-jeffreys-skills-md",
		"/data/projects/ntm/":                        "-data-projects-ntm", // trailing slash cleaned
	}
	for in, want := range cases {
		if got := encodeClaudeProjectDir(in); got != want {
			t.Errorf("encodeClaudeProjectDir(%q) = %q, want %q", in, got, want)
		}
	}

	// Explicit regression guard for the underscore bug (#175): an interim fix
	// wrongly PRESERVED '_', which resolved to a non-existent (or a different
	// project's) directory and resumed the wrong Claude session. Underscores must
	// collapse to '-' to match Claude Code.
	if got := encodeClaudeProjectDir("/data/projects/coding_agent_session_search"); strings.Contains(got, "_") {
		t.Errorf("encodeClaudeProjectDir must collapse underscores to '-': got %q", got)
	}
}

func TestResumeCommandNative(t *testing.T) {
	// Force the native path by making casr unavailable.
	orig := lookPath
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	defer func() { lookPath = orig }()

	cases := []struct {
		provider string
		id       string
		prefer   bool
		want     string
	}{
		{"claude", "abc-123", true, "claude --resume 'abc-123'"},
		{"codex", "r1", false, "codex resume 'r1'"},
		{"gemini", "g9", true, "gemini --resume 'g9'"},
		{"antigravity", "uuid-9", false, "agy --conversation 'uuid-9' --model 'Gemini 4 Neon (XHigh)'"},
		{"antigravity", "uuid-9", true, "agy --conversation 'uuid-9' --model 'Gemini 4 Neon (XHigh)'"},
		{"claude", "", true, ""},
		{"unknown", "x", true, ""},
	}
	for _, c := range cases {
		if got := ResumeCommand(c.provider, c.id, c.prefer); got != c.want {
			t.Errorf("ResumeCommand(%q,%q,%v) = %q, want %q", c.provider, c.id, c.prefer, got, c.want)
		}
	}
}

func TestResumeCommandCASR(t *testing.T) {
	// Make casr "available" so the casr path is taken.
	orig := lookPath
	lookPath = func(name string) (string, error) {
		if name == "casr" {
			return "/usr/bin/casr", nil
		}
		return "", os.ErrNotExist
	}
	defer func() { lookPath = orig }()

	cases := []struct {
		provider string
		id       string
		want     string
	}{
		{"claude", "abc-123", "casr -cc 'abc-123'"},
		{"codex", "r1", "casr -cod 'r1'"},
		{"gemini", "g9", "casr -gmi 'g9'"},
		// Antigravity has no casr short-flag; even with preferCASR=true and
		// casr available it must fall through to its native agy command.
		{"antigravity", "uuid-9", "agy --conversation 'uuid-9' --model 'Gemini 4 Neon (XHigh)'"},
	}
	for _, c := range cases {
		if got := ResumeCommand(c.provider, c.id, true); got != c.want {
			t.Errorf("ResumeCommand(%q,%q,casr) = %q, want %q", c.provider, c.id, got, c.want)
		}
	}

	// preferCASR=false must still use native even when casr is available.
	if got := ResumeCommand("claude", "x", false); got != "claude --resume 'x'" {
		t.Errorf("native override failed: got %q", got)
	}
}

func TestResumeLaunchCommandPreservesSettingsAndReplacesSelector(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, provider, command, want string
	}{
		{"claude settings", "claude", `MODE='literal value' '/opt/agent bin/claude'  --model 'custom/model' --effort high --system-prompt-file '/work/persona.md' --custom='literal;value'`, `MODE='literal value' '/opt/agent bin/claude'  --model 'custom/model' --effort high --system-prompt-file '/work/persona.md' --custom='literal;value' --resume 'new-id'`},
		{"claude existing", "claude", `claude --resume 'old-id' --model model`, `claude --resume 'new-id' --model model`},
		{"claude inline", "claude", `claude --model model -r='old-id' --effort high`, `claude --model model --resume 'new-id' --effort high`},
		{"codex settings", "codex", `MODE=literal /opt/codex -m'custom/model' -c 'model_reasoning_effort="high"' --search --custom='quoted value'`, `MODE=literal /opt/codex resume 'new-id' -m'custom/model' -c 'model_reasoning_effort="high"' --search --custom='quoted value'`},
		{"codex existing", "codex", `codex --model custom resume 'old-id' --search`, `codex --model custom resume 'new-id' --search`},
		{"codex existing options before ID", "codex", `codex resume --model custom old-id --search`, `codex resume --model custom 'new-id' --search`},
		{"gemini persona", "gemini", `GEMINI_SYSTEM_MD='/work/persona.md' gemini --model custom --yolo`, `GEMINI_SYSTEM_MD='/work/persona.md' gemini --model custom --yolo --resume 'new-id'`},
		{"gemini inline", "gemini", `gemini --resume=old-id --model custom`, `gemini --resume 'new-id' --model custom`},
		{"antigravity locked", "antigravity", `/opt/agy-locked --model 'Gemini 4 Neon (XHigh)' --dangerously-skip-permissions`, `/opt/agy-locked --model 'Gemini 4 Neon (XHigh)' --dangerously-skip-permissions --conversation 'new-id'`},
		{"antigravity existing", "antigravity", `agy --conversation=old-id --model 'Gemini 4 Neon (XHigh)'`, `agy --conversation 'new-id' --model 'Gemini 4 Neon (XHigh)'`},
		{"omp settings", "omp", `omp --auto-approve --model 'provider/custom' --thinking high --append-system-prompt '/work/persona.md'`, `omp --auto-approve --model 'provider/custom' --thinking high --append-system-prompt '/work/persona.md' --resume 'new-id'`},
		{"omp existing", "omp", `omp --auto-approve --resume=old-id --thinking high`, `omp --auto-approve --resume 'new-id' --thinking high`},
		{"ntm memory wrapper", "claude", `systemd-run --user --scope -q -p MemoryMax=8192M claude --model custom --effort high`, `systemd-run --user --scope -q -p MemoryMax=8192M claude --model custom --effort high --resume 'new-id'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResumeLaunchCommand(tc.provider, "new-id", tc.command, ResumeLaunchOptions{})
			if err != nil || got != tc.want {
				t.Fatalf("resume = %q (%v), want %q", got, err, tc.want)
			}
			for _, nextID := range []string{"next-id", "last-id"} {
				got, err = ResumeLaunchCommand(tc.provider, nextID, got, ResumeLaunchOptions{})
				if err != nil {
					t.Fatalf("repeated resume: %v", err)
				}
				want := strings.Replace(tc.want, "'new-id'", shellQuote(nextID), 1)
				if got != want {
					t.Fatalf("repeated resume lost settings or duplicated selector: %q, want %q", got, want)
				}
			}
		})
	}
}

func TestResumeLaunchCommandGeneratedTemplates(t *testing.T) {
	t.Parallel()
	templates := config.DefaultAgentTemplates()
	for provider, template := range map[string]string{
		"claude": templates.Claude, "codex": templates.Codex, "gemini": templates.Gemini,
		"antigravity": templates.Antigravity, "omp": templates.Omp,
	} {
		t.Run(provider, func(t *testing.T) {
			command, err := config.GenerateAgentCommand(template, config.AgentTemplateVars{Model: "selected/model", ReasoningEffort: "high"})
			if err != nil {
				t.Fatal(err)
			}
			resumed, err := ResumeLaunchCommand(provider, "saved-id", command, ResumeLaunchOptions{})
			if err != nil {
				t.Fatalf("default template cannot resume: %q: %v", command, err)
			}
			before, err := shellword.Literal(command)
			if err != nil {
				t.Fatal(err)
			}
			after, err := shellword.Literal(resumed)
			if err != nil {
				t.Fatal(err)
			}
			var retained []string
			for i := 0; i < len(after); i++ {
				if after[i].Value == "--resume" || after[i].Value == "resume" || after[i].Value == "--conversation" {
					i++
					continue
				}
				retained = append(retained, after[i].Value)
			}
			var original []string
			for _, word := range before {
				original = append(original, word.Value)
			}
			if !reflect.DeepEqual(original, retained) {
				t.Fatalf("default launch settings changed: before=%q after=%q", original, retained)
			}
		})
	}
}

func TestResumeLaunchCommandCodexPreparedPersona(t *testing.T) {
	t.Parallel()
	path := "/work/persona's context.md"
	command, err := config.GenerateAgentCommand(config.DefaultAgentTemplates().Codex, config.AgentTemplateVars{Model: "custom", SystemPromptFile: path})
	if err != nil {
		t.Fatal(err)
	}
	legacy := strings.Replace(command, "$(/bin/cat ", "$(cat ", 1)
	legacyResumed, err := ResumeLaunchCommand("codex", "legacy-id", legacy, ResumeLaunchOptions{SystemPromptFile: path})
	if err != nil || legacyResumed != strings.Replace(command, " codex ", " codex resume 'legacy-id' ", 1) {
		t.Fatalf("legacy persona reader was not pinned during native resume: %q (%v)", legacyResumed, err)
	}
	got, err := ResumeLaunchCommand("codex", "first-id", command, ResumeLaunchOptions{SystemPromptFile: path})
	if err != nil || got != strings.Replace(command, " codex ", " codex resume 'first-id' ", 1) {
		t.Fatalf("prepared persona resume lost exact expansion: %q (%v)", got, err)
	}
	got, err = ResumeLaunchCommand("codex", "second-id", got, ResumeLaunchOptions{SystemPromptFile: path})
	if err != nil || !strings.Contains(got, " codex resume 'second-id' ") || strings.Contains(got, "first-id") {
		t.Fatalf("repeated prepared persona resume: %q (%v)", got, err)
	}
	for _, opts := range []ResumeLaunchOptions{{}, {SystemPromptFile: "/other.md"}, {SystemPromptFile: "relative.md"}} {
		if _, err := ResumeLaunchCommand("codex", "id", command, opts); err == nil {
			t.Fatalf("unbound persona expansion accepted: %+v", opts)
		}
	}
	for _, opaque := range []string{
		`CODEX_SYSTEM_PROMPT="$(/bin/cat '/work/persona.md'; touch /tmp/unexpected)" codex --model custom`,
		`CODEX_SYSTEM_PROMPT="$(/bin/cat '/other.md')" codex --model custom`,
		`CODEX_SYSTEM_PROMPT="$(cat '/work/persona.md'; touch /tmp/unexpected)" codex --model custom`,
		`CODEX_SYSTEM_PROMPT="$(cat '/work/persona.md')" codex --model "$MODEL"`,
		`CODEX_SYSTEM_PROMPT="$(cat '/other.md')" codex --model custom`,
	} {
		if _, err := ResumeLaunchCommand("codex", "id", opaque, ResumeLaunchOptions{SystemPromptFile: "/work/persona.md"}); err == nil {
			t.Fatalf("opaque expansion accepted: %q", opaque)
		}
	}
}

func TestResumeLaunchCommandRejectsAmbiguousOrConflictingModes(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"claude": {
			`claude --continue`, `claude -c`, `claude --resume old --resume other`, `claude --resume=`,
			`claude --resume --model custom`, `claude --resume`, `claude --fork-session`, `claude --session-id other`,
			`claude --model`, `claude --model --effort high`, `claude --custom value`, `claude --custom`,
			`claude mcp`, `claude --model custom auth login`, `claude 'initial task'`, `claude -- task`,
			`claude --print`, `claude -p 'task'`, `claude --worktree new`, `wrapper claude`, `sh -c 'claude'`,
			`claude --model "$MODEL"`, `claude $(cat flags)`, `claude; echo later`, `claude && echo later`,
			`claude | cat`, `claude > log`, `claude # comment`, `claude --model *`, `claude --model ~/alias`,
			`'MODE=x' claude`, `BAD-NAME=x claude`, `claude 'unterminated`, "claude \\",
			`systemd-run --scope -p MemoryMax=8192M claude`, `systemd-run --user --scope -q -p MemoryMax=1GM claude`,
		},
		"codex":       {`codex exec`, `codex fork old`, `codex resume`, `codex resume --last`, `codex resume old --all`, `codex resume old resume new`, `codex resume old prompt`, `codex --resume old`, `codex -c`, `codex --model custom review`},
		"gemini":      {`gemini --prompt-interactive task`, `gemini -p task`, `gemini --resume old -r other`, `gemini --list-sessions`},
		"antigravity": {`agy --conversation old`, `agy --model pinned --conversation old --conversation other`, `agy --model pinned --prompt-interactive task`},
		"omp":         {`omp --continue`, `omp -c`, `omp --session other`, `omp --mode json`, `omp --resume old --resume other`},
	}
	for provider, commands := range cases {
		for _, command := range commands {
			t.Run(provider+"/"+command, func(t *testing.T) {
				if got, err := ResumeLaunchCommand(provider, "id", command, ResumeLaunchOptions{}); err == nil || got != "" {
					t.Fatalf("unsafe resume accepted: %q (%v)", got, err)
				}
			})
		}
	}
	for _, id := range []string{"", " ", "--last", "id\nnext", "id\x00next"} {
		if _, err := ResumeLaunchCommand("claude", id, "claude", ResumeLaunchOptions{}); err == nil {
			t.Fatalf("invalid session ID accepted: %q", id)
		}
	}
	if got, err := ResumeLaunchCommand("claude", "session's name", "claude", ResumeLaunchOptions{}); err != nil || got != `claude --resume 'session'\''s name'` {
		t.Fatalf("session ID escaping = %q (%v)", got, err)
	}
	if _, err := ResumeLaunchCommand("unknown", "id", "unknown", ResumeLaunchOptions{}); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestObserveBindingRecordsProvenanceFreshnessAndKeepsSourcePathPrivate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		info           *Info
		wantSource     DiscoverySource
		wantFreshness  BindingFreshness
		wantConfidence float64
	}{
		{
			name: "current process tree binding",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-current",
				Provider:   "codex",
				SourcePath: "/private/transcript/location",
			},
			wantSource:     DiscoverySourceProcessTree,
			wantFreshness:  BindingFresh,
			wantConfidence: 0.99,
		},
		{
			name: "native fallback just inside bounded horizon is fresh",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-recent",
				Provider:   "codex",
				Source:     DiscoverySourceNativeStore,
				SourcePath: "/private/transcript/recent",
				UpdatedAt:  now.Add(-bindingFreshnessHorizon + time.Nanosecond),
			},
			wantSource:     DiscoverySourceNativeStore,
			wantFreshness:  BindingFresh,
			wantConfidence: 0.75,
		},
		{
			name: "native fallback at horizon is stale",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-boundary",
				Provider:   "codex",
				Source:     DiscoverySourceNativeStore,
				SourcePath: "/private/transcript/boundary",
				UpdatedAt:  now.Add(-bindingFreshnessHorizon),
			},
			wantSource:     DiscoverySourceNativeStore,
			wantFreshness:  BindingStale,
			wantConfidence: 0.375,
		},
		{
			name: "future native fallback is stale",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-future",
				Provider:   "codex",
				Source:     DiscoverySourceNativeStore,
				SourcePath: "/private/transcript/future",
				UpdatedAt:  now.Add(time.Second),
			},
			wantSource:     DiscoverySourceNativeStore,
			wantFreshness:  BindingStale,
			wantConfidence: 0.375,
		},
		{
			name: "zero-time native fallback is stale",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-zero",
				Provider:   "codex",
				Source:     DiscoverySourceNativeStore,
				SourcePath: "/private/transcript/zero",
			},
			wantSource:     DiscoverySourceNativeStore,
			wantFreshness:  BindingStale,
			wantConfidence: 0.375,
		},
		{
			name: "old native fallback is explicitly stale",
			info: &Info{
				AgentType:  "cod",
				SessionID:  "session-old",
				Provider:   "codex",
				Source:     DiscoverySourceNativeStore,
				SourcePath: "/private/transcript/location",
				UpdatedAt:  now.Add(-bindingFreshnessHorizon - time.Minute),
			},
			wantSource:     DiscoverySourceNativeStore,
			wantFreshness:  BindingStale,
			wantConfidence: 0.375,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			discoverer := NewDiscoverer()
			discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info {
				copy := *test.info
				return &copy
			}
			observation := discoverer.ObserveBinding(context.Background(), "cod", "/repo", 42, now)
			if observation.Source != test.wantSource || observation.Freshness != test.wantFreshness || observation.Confidence != test.wantConfidence {
				t.Fatalf("binding quality = source %q freshness %q confidence %v, want %q/%q/%v", observation.Source, observation.Freshness, observation.Confidence, test.wantSource, test.wantFreshness, test.wantConfidence)
			}
			if observation.SessionID != test.info.SessionID || observation.SourcePath != test.info.SourcePath {
				t.Fatalf("binding identity = %+v", observation)
			}
			encoded, err := json.Marshal(observation)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if strings.Contains(string(encoded), test.info.SourcePath) || strings.Contains(string(encoded), "source_path") {
				t.Fatalf("serialized binding leaked private source path: %s", encoded)
			}
		})
	}
}

func TestObserveBindingDeadlineIsUnavailableAndRetryable(t *testing.T) {
	t.Parallel()

	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return t.TempDir(), nil }
	discoverer.lookPath = func(string) (string, error) { return "/fake/casr", nil }
	discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info { return nil }
	discoverer.findProcessStart = func(int, string) int64 { return 0 }
	runs := 0
	deadlineCtx := newManualDeadlineContext()
	discoverer.runCommand = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		runs++
		if runs == 1 {
			deadlineCtx.expire()
			<-ctx.Done()
			return nil, context.DeadlineExceeded
		}
		return []byte(`{"items":[{"session_id":"retry-session","provider":"codex","workspace":"/repo","path":"/private/retry.jsonl","last_active_at":1783771200000}]}`), nil
	}

	first := discoverer.ObserveBinding(deadlineCtx, "cod", "/repo", 0, time.Now())
	if first.Freshness != BindingUnavailable || first.Confidence != 0 || first.FailureCode != "deadline_exceeded" {
		t.Fatalf("deadline observation = %+v", first)
	}
	second := discoverer.ObserveBinding(context.Background(), "cod", "/repo", 0, time.UnixMilli(1783771200000))
	if second.SessionID != "retry-session" || second.Source != DiscoverySourceCASR || second.Freshness != BindingFresh {
		t.Fatalf("retry observation = %+v", second)
	}
	if runs != 2 {
		t.Fatalf("CASR runs = %d, want 2 after cancelled lookup", runs)
	}
}

func TestDiscoverContextCancelledBeforeNativeScanIsRetryable(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	workDir := "/data/projects/native-cancel"
	projectDir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(workDir))
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "retry-session.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	discoverer := NewDiscoverer()
	discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	homeCalls := 0
	discoverer.homeDir = func() (string, error) {
		homeCalls++
		if homeCalls == 1 {
			cancel()
		}
		return home, nil
	}
	if info := discoverer.DiscoverContext(ctx, "cc", workDir, 0); info != nil {
		t.Fatalf("cancelled native discovery = %+v, want nil", info)
	}
	info := discoverer.DiscoverContext(context.Background(), "cc", workDir, 0)
	if info == nil || info.SessionID != "retry-session" {
		t.Fatalf("native retry = %+v, want retry-session", info)
	}
}

func TestNativeDiscoveryScansHonorCancelledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	home := t.TempDir()
	if info := discoverClaudeContext(ctx, home, "/repo"); info != nil {
		t.Fatalf("cancelled Claude scan = %+v", info)
	}
	if info := discoverCodexContext(ctx, home, "/repo", nil); info != nil {
		t.Fatalf("cancelled Codex scan = %+v", info)
	}
	if info := discoverGeminiContext(ctx, home, "/repo", 0, nil); info != nil {
		t.Fatalf("cancelled Gemini scan = %+v", info)
	}
	if info := discoverAntigravityContext(ctx, home, "/repo"); info != nil {
		t.Fatalf("cancelled Antigravity scan = %+v", info)
	}
}

func TestFileContainsCwdContextMatchesAcrossReadBoundary(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "conversation.db")
	workDir := "/data/projects/boundary"
	payload := append(make([]byte, 64*1024-3), []byte(workDir)...)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if !fileContainsCwdContext(context.Background(), path, workDir) {
		t.Fatal("cwd spanning read chunks was not detected")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if fileContainsCwdContext(ctx, path, workDir) {
		t.Fatal("cancelled scan reported a match")
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"abc":      "'abc'",
		"":         "''",
		"a'b":      `'a'\''b'`,
		"uuid-123": "'uuid-123'",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiscoverClaude(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/demo"
	projDir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(workDir))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write two session files; the newer one should win.
	older := filepath.Join(projDir, "old-session.jsonl")
	newer := filepath.Join(projDir, "new-session.jsonl")
	if err := os.WriteFile(older, []byte(`{"type":"user"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newer, []byte(`{"type":"user"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make newer file genuinely newer.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(older, old, old); err != nil {
		t.Fatal(err)
	}

	info := nativeDiscoverer(home).Discover("cc", workDir, 0)
	if info == nil {
		t.Fatal("expected to discover a claude session, got nil")
	}
	if info.SessionID != "new-session" {
		t.Errorf("SessionID = %q, want new-session", info.SessionID)
	}
	if info.Provider != "claude" {
		t.Errorf("Provider = %q, want claude", info.Provider)
	}
	if info.SourcePath != newer {
		t.Errorf("SourcePath = %q, want %q", info.SourcePath, newer)
	}
}

func TestDiscoverClaudeNoSession(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if info := nativeDiscoverer(home).Discover("cc", "/no/such/project", 0); info != nil {
		t.Errorf("expected nil for missing project, got %+v", info)
	}
}

func TestDiscoverNonResumableAgent(t *testing.T) {
	t.Parallel()
	discoverer := NewDiscoverer()
	if info := discoverer.Discover("user", "/data/projects/demo", 0); info != nil {
		t.Errorf("expected nil for user pane, got %+v", info)
	}
	if info := discoverer.Discover("cursor", "/data/projects/demo", 0); info != nil {
		t.Errorf("expected nil for cursor pane, got %+v", info)
	}
}

func TestDiscoverContextStopsAfterCanceledProcessSearch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	discoverer := NewDiscoverer()
	discoverer.findProcessSession = func(got context.Context, _, _, _ string, _ int) *Info {
		if got != ctx {
			t.Fatal("process search lost the operation context")
		}
		cancel()
		return nil
	}
	discoverer.findProcessStart = func(int, string) int64 {
		t.Fatal("canceled process search continued into fallback discovery")
		return 0
	}
	if info := discoverer.DiscoverContext(ctx, "cod", "/same/project", 123); info != nil {
		t.Fatalf("canceled discovery returned %+v", info)
	}
}

func TestDiscoverCodex(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/codexdemo"
	dayDir := filepath.Join(home, ".codex", "sessions", "2026", "06", "07")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "019f4e56-c2ba-7652-91d4-e4173bc0f302"
	roll := filepath.Join(dayDir, "rollout-2026-07-10T19-22-16-"+sessionID+".jsonl")
	content := `{"type":"session_meta","payload":{"id":"` + sessionID + `","cwd":"` + workDir + `"}}` + "\n"
	if err := os.WriteFile(roll, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// A newer rollout in a sibling prefix must not match this workspace.
	sibling := filepath.Join(dayDir, "rollout-2026-07-10T20-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl")
	if err := os.WriteFile(sibling, []byte(`{"type":"session_meta","payload":{"id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","cwd":"`+workDir+`-other"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(sibling, future, future); err != nil {
		t.Fatal(err)
	}
	subagent := filepath.Join(dayDir, "rollout-2026-07-10T21-00-00-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb.jsonl")
	if err := os.WriteFile(subagent, []byte(`{"type":"session_meta","payload":{"id":"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb","cwd":"`+workDir+`","thread_source":"subagent"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	furtherFuture := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(subagent, furtherFuture, furtherFuture); err != nil {
		t.Fatal(err)
	}

	discoverer := nativeDiscoverer(home)
	info := discoverer.Discover("cod", workDir, 0)
	if info == nil {
		t.Fatal("expected to discover a codex session, got nil")
	}
	if info.SessionID != sessionID {
		t.Errorf("SessionID = %q, want %q", info.SessionID, sessionID)
	}
	if info.Provider != "codex" {
		t.Errorf("Provider = %q, want codex", info.Provider)
	}

	// A rollout for a different cwd must not match.
	if info := discoverer.Discover("cod", "/some/other/dir", 0); info != nil {
		t.Errorf("expected nil for non-matching cwd, got %+v", info)
	}
}

func TestDiscoverGemini(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/gemdemo"
	geminiHome := filepath.Join(home, ".gemini")
	chatsDir := filepath.Join(geminiHome, "tmp", "gemdemo", "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	registry := `{"projects":{"` + workDir + `":"gemdemo"}}`
	if err := os.WriteFile(filepath.Join(geminiHome, "projects.json"), []byte(registry), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := filepath.Join(chatsDir, "session-2026-07-10T12-00-gemini42.jsonl")
	content := `{"sessionId":"gemini-native-42","workspace":"` + workDir + `"}`
	if err := os.WriteFile(sess, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	info := nativeDiscoverer(home).Discover("gmi", workDir, 0)
	if info == nil {
		t.Fatal("expected to discover a gemini session, got nil")
	}
	if info.SessionID != "gemini-native-42" {
		t.Errorf("SessionID = %q, want gemini-native-42", info.SessionID)
	}
}

func TestDiscoverPrefersPaneProcessSession(t *testing.T) {
	t.Parallel()
	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return t.TempDir(), nil }
	discoverer.findProcessSession = func(_ context.Context, agentType, provider, _ string, panePID int) *Info {
		if agentType != "cod" || provider != "codex" || (panePID != 4242 && panePID != 5252) {
			t.Fatalf("unexpected process lookup: agent=%q provider=%q pid=%d", agentType, provider, panePID)
		}
		return &Info{AgentType: "cod", Provider: "codex", SessionID: "pane-owned"}
	}
	discoverer.lookPath = func(string) (string, error) {
		t.Fatal("CASR must not run when pane process discovery succeeds")
		return "", os.ErrNotExist
	}

	info := discoverer.Discover("cod", "/data/projects/demo", 4242)
	if info == nil || info.SessionID != "pane-owned" {
		t.Fatalf("process-owned discovery = %+v, want pane-owned session", info)
	}
	repeated := discoverer.Discover("cod", "/data/projects/demo", 5252)
	if repeated == nil || repeated.SessionID != "pane-owned" {
		t.Fatalf("second pane process discovery = %+v, want shared pane-owned session", repeated)
	}
}

func TestDiscoverProcessSessionDoesNotRequireHomeOrWorkDir(t *testing.T) {
	t.Parallel()
	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return "", os.ErrNotExist }
	discoverer.findProcessSession = func(_ context.Context, agentType, provider, home string, panePID int) *Info {
		if agentType != "cod" || provider != "codex" || home != "" || panePID != 4242 {
			t.Fatalf("unexpected process lookup: agent=%q provider=%q home=%q pid=%d", agentType, provider, home, panePID)
		}
		return &Info{AgentType: "cod", Provider: "codex", SessionID: "pane-owned"}
	}
	discoverer.lookPath = func(string) (string, error) {
		t.Fatal("fallback discovery must not run after exact process ownership")
		return "", os.ErrNotExist
	}

	info := discoverer.Discover("cod", "", 4242)
	if info == nil || info.SessionID != "pane-owned" {
		t.Fatalf("process-owned discovery = %+v, want pane-owned session", info)
	}
}

func TestProcessNodeSessionPrefersExplicitResumeOverOpenFile(t *testing.T) {
	t.Parallel()
	const resumedID = "019f4e56-c2ba-7652-91d4-e4173bc0f302"
	path := filepath.Join(t.TempDir(), "rollout-root.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"open-file-id","cwd":"/data/projects/demo"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	info := processNodeSession("cod", "codex", []string{"codex", "resume", resumedID}, func() []string {
		t.Fatal("open files must not be inspected after a validated resume selector")
		return []string{path}
	})
	if info == nil || info.SessionID != resumedID || info.SourcePath != "" {
		t.Fatalf("process node session = %+v, want explicit resume %q", info, resumedID)
	}
}

func TestProcessNodeSessionIgnoresFilesForUnrelatedProcess(t *testing.T) {
	t.Parallel()
	info := processNodeSession("cod", "codex", []string{"zsh", "-l"}, func() []string {
		t.Fatal("open files must not be inspected for an unrelated process")
		return nil
	})
	if info != nil {
		t.Fatalf("unrelated process session = %+v, want nil", info)
	}
}

func TestProcessNodeSessionSkipsEarlierSubagentFile(t *testing.T) {
	t.Parallel()
	dayDir := filepath.Join(t.TempDir(), "sessions", "2026", "07", "10")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subagentPath := filepath.Join(dayDir, "rollout-subagent.jsonl")
	if err := os.WriteFile(subagentPath, []byte(`{"type":"session_meta","payload":{"id":"subagent","cwd":"/data/projects/demo","thread_source":"subagent"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(dayDir, "rollout-root.jsonl")
	if err := os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"id":"root-session","cwd":"/data/projects/demo","thread_source":"user"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	info := processNodeSession("cod", "codex", []string{"codex"}, func() []string {
		return []string{subagentPath, rootPath}
	})
	if info == nil || info.SessionID != "root-session" || info.SourcePath != rootPath {
		t.Fatalf("process discovery = %+v, want root-session from %s", info, rootPath)
	}
}

func TestDiscoverCASRStructuredResultAndCache(t *testing.T) {
	t.Parallel()
	const activity = int64(1_783_726_430_137)
	casrDir := t.TempDir()
	subagentPath := filepath.Join(casrDir, "rollout-subagent.jsonl")
	if err := os.WriteFile(subagentPath, []byte(`{"type":"session_meta","payload":{"id":"subagent","cwd":"/data/projects/demo","thread_source":"subagent"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootPath := filepath.Join(casrDir, "rollout-root.jsonl")
	if err := os.WriteFile(rootPath, []byte(`{"type":"session_meta","payload":{"id":"casr-session","cwd":"/data/projects/demo","thread_source":"user"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(casrListEnvelope{Items: []casrListItem{
		{
			SessionID:    "subagent",
			Provider:     "codex",
			Workspace:    "/data/projects/demo/subdir",
			Path:         subagentPath,
			LastActiveAt: activity + 1,
		},
		{
			SessionID:    "casr-session",
			Provider:     "codex",
			Workspace:    "/data/projects/demo/subdir",
			Path:         rootPath,
			LastActiveAt: activity,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}

	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return t.TempDir(), nil }
	discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info { return nil }
	discoverer.lookPath = func(name string) (string, error) {
		if name != "casr" {
			t.Fatalf("lookPath(%q), want casr", name)
		}
		return "/usr/bin/casr", nil
	}
	calls := 0
	discoverer.runCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls++
		if name != "/usr/bin/casr" {
			t.Fatalf("command = %q, want /usr/bin/casr", name)
		}
		wantArgs := []string{
			"list", "--workspace", "/data/projects/demo",
			"--provider", "codex", "--sort", "date",
			"--limit", "20", "--json",
		}
		if !reflect.DeepEqual(args, wantArgs) {
			t.Fatalf("args = %#v, want %#v", args, wantArgs)
		}
		return payload, nil
	}

	first := discoverer.Discover("cod", "/data/projects/demo", 100)
	second := discoverer.Discover("cod", "/data/projects/demo", 100)
	if calls != 1 {
		t.Fatalf("CASR calls = %d, want 1 cached workspace query", calls)
	}
	for _, info := range []*Info{first, second} {
		if info == nil || info.SessionID != "casr-session" || info.Provider != "codex" {
			t.Fatalf("CASR discovery = %+v", info)
		}
		if info.SourcePath != rootPath {
			t.Errorf("SourcePath = %q", info.SourcePath)
		}
		if got := info.UpdatedAt.UnixMilli(); got != activity {
			t.Errorf("UpdatedAt = %d, want %d", got, activity)
		}
	}
	if first == second {
		t.Fatal("cached discovery must return copies, not a shared mutable pointer")
	}
}

func TestDiscoverCASRRejectsSiblingPrefixAndFallsBack(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/demo"
	dayDir := filepath.Join(home, ".codex", "sessions", "2026", "07", "10")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeID := "11111111-1111-1111-1111-111111111111"
	nativePath := filepath.Join(dayDir, "rollout-2026-07-10T20-00-00-"+nativeID+".jsonl")
	if err := os.WriteFile(nativePath, []byte(`{"type":"session_meta","payload":{"id":"`+nativeID+`","cwd":"`+workDir+`"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(casrListEnvelope{Items: []casrListItem{{
		SessionID: "wrong-prefix-session",
		Provider:  "codex",
		Workspace: workDir + "-other",
		Path:      "/tmp/wrong.jsonl",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	discoverer := nativeDiscoverer(home)
	discoverer.lookPath = func(string) (string, error) { return "/usr/bin/casr", nil }
	discoverer.runCommand = func(context.Context, string, ...string) ([]byte, error) {
		return payload, nil
	}

	info := discoverer.Discover("cod", workDir, 0)
	if info == nil || info.SessionID != nativeID || info.SourcePath != nativePath {
		t.Fatalf("fallback discovery = %+v, want native %q", info, nativeID)
	}
}

func TestDiscoverCASRCorrelatesSameWorkspacePanesByProcessStart(t *testing.T) {
	t.Parallel()
	const (
		firstProcess  = int64(1_700_000_000_000)
		secondProcess = int64(1_700_000_100_000)
	)
	payload, err := json.Marshal(casrListEnvelope{Items: []casrListItem{
		{
			SessionID: "older-selector",
			Provider:  "gemini",
			Workspace: "/data/projects/demo",
			Path:      "/tmp/session-older.jsonl",
			StartedAt: firstProcess - 10,
		},
		{
			SessionID: "first-pane",
			Provider:  "gemini",
			Workspace: "/data/projects/demo",
			Path:      "/tmp/session-first.jsonl",
			StartedAt: firstProcess + 500,
		},
		{
			SessionID: "second-pane",
			Provider:  "gemini",
			Workspace: "/data/projects/demo",
			Path:      "/tmp/session-second.jsonl",
			StartedAt: secondProcess + 500,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}

	discoverer := NewDiscoverer()
	discoverer.homeDir = func() (string, error) { return t.TempDir(), nil }
	discoverer.findProcessSession = func(context.Context, string, string, string, int) *Info { return nil }
	discoverer.findProcessStart = func(pid int, _ string) int64 {
		switch pid {
		case 101:
			return firstProcess
		case 202:
			return secondProcess
		default:
			return 0
		}
	}
	discoverer.lookPath = func(string) (string, error) { return "/usr/bin/casr", nil }
	calls := 0
	discoverer.runCommand = func(context.Context, string, ...string) ([]byte, error) {
		calls++
		return payload, nil
	}

	first := discoverer.Discover("gmi", "/data/projects/demo", 101)
	second := discoverer.Discover("gmi", "/data/projects/demo", 202)
	if first == nil || first.SessionID != "first-pane" {
		t.Fatalf("first pane discovery = %+v, want first-pane", first)
	}
	if second == nil || second.SessionID != "second-pane" {
		t.Fatalf("second pane discovery = %+v, want second-pane", second)
	}
	if calls != 1 {
		t.Fatalf("CASR calls = %d, want one cached workspace enumeration", calls)
	}
}

func TestDiscoverCASRRejectsSessionPredatingProcess(t *testing.T) {
	t.Parallel()
	const processStartedAt = int64(1_700_000_000_000)
	home := t.TempDir()
	workDir := "/data/projects/gemdemo"
	geminiHome := filepath.Join(home, ".gemini")
	chatsDir := filepath.Join(geminiHome, "tmp", "gemdemo", "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiHome, "projects.json"), []byte(`{"projects":{"`+workDir+`":"gemdemo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	nativePath := filepath.Join(chatsDir, "session-current.jsonl")
	nativeStart := time.UnixMilli(processStartedAt + 1_000).UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(nativePath, []byte(`{"sessionId":"native-current","startTime":"`+nativeStart+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(casrListEnvelope{Items: []casrListItem{{
		SessionID: "stale-prior-session",
		Provider:  "gemini",
		Workspace: workDir,
		Path:      "/tmp/session-stale.jsonl",
		StartedAt: processStartedAt - 10_000,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	discoverer := nativeDiscoverer(home)
	discoverer.findProcessStart = func(int, string) int64 { return processStartedAt }
	discoverer.lookPath = func(string) (string, error) { return "/usr/bin/casr", nil }
	discoverer.runCommand = func(context.Context, string, ...string) ([]byte, error) {
		return payload, nil
	}

	info := discoverer.Discover("gmi", workDir, 101)
	if info == nil || info.SessionID != "native-current" || info.SourcePath != nativePath {
		t.Fatalf("stale-CASR fallback = %+v, want native-current", info)
	}
}

func TestDiscoverCASRMalformedOutputFallsBack(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/demo"
	dayDir := filepath.Join(home, ".codex", "sessions", "2026", "07", "10")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeID := "22222222-2222-2222-2222-222222222222"
	path := filepath.Join(dayDir, "rollout-modern-"+nativeID+".jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"`+nativeID+`","cwd":"`+workDir+`"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	discoverer := nativeDiscoverer(home)
	discoverer.lookPath = func(string) (string, error) { return "/usr/bin/casr", nil }
	discoverer.runCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("not json"), nil
	}
	info := discoverer.Discover("cod", workDir, 0)
	if info == nil || info.SessionID != nativeID {
		t.Fatalf("malformed-CASR fallback = %+v, want %q", info, nativeID)
	}
}

func TestDiscoverGeminiNativeCorrelatesSameWorkspacePanesByProcessStart(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/gemdemo"
	geminiHome := filepath.Join(home, ".gemini")
	chatsDir := filepath.Join(geminiHome, "tmp", "gemdemo", "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiHome, "projects.json"), []byte(`{"projects":{"`+workDir+`":"gemdemo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	firstStart := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	secondStart := firstStart.Add(2 * time.Minute)
	firstPath := filepath.Join(chatsDir, "session-first.jsonl")
	if err := os.WriteFile(firstPath, []byte(`{"sessionId":"first-pane","startTime":"`+firstStart.Format(time.RFC3339Nano)+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secondPath := filepath.Join(chatsDir, "session-second.jsonl")
	if err := os.WriteFile(secondPath, []byte(`{"sessionId":"second-pane","startTime":"`+secondStart.Format(time.RFC3339Nano)+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	discoverer := nativeDiscoverer(home)
	discoverer.findProcessStart = func(pid int, _ string) int64 {
		if pid == 101 {
			return firstStart.Add(-time.Second).UnixMilli()
		}
		return secondStart.Add(-time.Second).UnixMilli()
	}
	first := discoverer.Discover("gmi", workDir, 101)
	second := discoverer.Discover("gmi", workDir, 202)
	if first == nil || first.SessionID != "first-pane" || first.SourcePath != firstPath {
		t.Fatalf("first native Gemini pane = %+v", first)
	}
	if second == nil || second.SessionID != "second-pane" || second.SourcePath != secondPath {
		t.Fatalf("second native Gemini pane = %+v", second)
	}
}

func TestResumedSessionID(t *testing.T) {
	t.Parallel()
	const codexID = "019f4e56-c2ba-7652-91d4-e4173bc0f302"
	tests := []struct {
		provider string
		argv     []string
		want     string
	}{
		{"claude", []string{"claude", "--resume", "cc-id"}, "cc-id"},
		{"codex", []string{"codex", "resume", codexID}, codexID},
		{"codex", []string{"codex", "resume", "-m", "gpt-5", codexID}, codexID},
		{"codex", []string{"codex", "resume", "--last"}, ""},
		{"gemini", []string{"gemini", "--resume", "gmi-id"}, "gmi-id"},
		{"gemini", []string{"gemini", "--resume", "latest"}, ""},
		{"gemini", []string{"gemini", "--resume", "5"}, ""},
		{"antigravity", []string{"agy", "--conversation", "agy-id", "--model", "x"}, "agy-id"},
		{"codex", []string{"codex", "exec", "task"}, ""},
		{"codex", []string{"rg", "resume", "not-a-session"}, ""},
	}
	for _, test := range tests {
		if got := resumedSessionID(test.provider, test.argv); got != test.want {
			t.Errorf("resumedSessionID(%q, %#v) = %q, want %q", test.provider, test.argv, got, test.want)
		}
	}
}

func TestPathWithin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		candidate string
		want      bool
	}{
		{"/data/projects/demo", true},
		{"/data/projects/demo/internal", true},
		{"/data/projects/demo-other", false},
		{"/data/projects", false},
	}
	for _, test := range tests {
		if got := pathWithin("/data/projects/demo", test.candidate); got != test.want {
			t.Errorf("pathWithin(candidate=%q) = %v, want %v", test.candidate, got, test.want)
		}
	}
}

func TestParseLsofOpenFiles(t *testing.T) {
	t.Parallel()
	output := "p42\nfcwd\nn/data/projects/demo\nf12u\nn/tmp/sessions/rollout-root.jsonl\nf3r\nn/tmp/sessions/rollout-older.jsonl\n"
	want := []processOpenFile{
		{fd: 12, path: "/tmp/sessions/rollout-root.jsonl"},
		{fd: 3, path: "/tmp/sessions/rollout-older.jsonl"},
	}
	if got := parseLsofOpenFiles(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseLsofOpenFiles() = %#v, want %#v", got, want)
	}
}

// writeAgyConversation creates a synthetic agy conversation database. Real agy
// DBs are stock SQLite, but discovery only relies on the cwd appearing as a
// substring in the file (the cheap cwd-affinity check), so a payload that embeds
// the cwd faithfully exercises the discovery path without a sqlite dependency.
func writeAgyConversation(t *testing.T, dir, uuid, cwd string, modAge time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, uuid+".db")
	// Pad before the cwd so it lands past a naive small-prefix scan, matching
	// real DBs where the path lives ~16KB in.
	payload := append([]byte("SQLite format 3\x00"), make([]byte, 20*1024)...)
	payload = append(payload, []byte("...cwd="+cwd+"...")...)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if modAge != 0 {
		ts := time.Now().Add(-modAge)
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestAntigravityProcessBinding(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-4111-8111-111111111111"
	root := filepath.Join(t.TempDir(), "antigravity-cli")
	brain := filepath.Join(root, "brain", id)
	db := filepath.Join(root, "conversations", id+".db")
	log := filepath.Join(brain, ".system_generated", "logs", "transcript.jsonl")
	for _, files := range [][]string{{brain}, {db}, {brain, db}} {
		info := processNodeSession("agy", "antigravity", []string{"agy", "--conversation", id}, func() []string { return files })
		if info == nil || info.SessionID != id {
			t.Fatalf("open files %v resolved to %+v", files, info)
		}
		info.Source = DiscoverySourceProcessTree
		if got := AntigravityTranscriptPath(info); got != log {
			t.Fatalf("log for %v = %q, want %q", files, got, log)
		}
		info.Source = DiscoverySourceNativeStore
		if AntigravityTranscriptPath(info) != "" {
			t.Fatal("cwd discovery is not a process binding")
		}
	}
	for _, bad := range []string{db + "-wal", brain + "-other", filepath.Dir(brain), filepath.Join(t.TempDir(), "brain", id)} {
		if isProviderSessionFile("antigravity", bad) {
			t.Fatalf("accepted invalid conversation path %q", bad)
		}
	}
	peer := filepath.Join(root, "brain", "22222222-2222-4222-8222-222222222222")
	if got := processNodeSession("agy", "antigravity", []string{"agy"}, func() []string { return []string{peer, db} }); got != nil {
		t.Fatalf("picked one of two open conversations: %+v", got)
	}
}

func TestDiscoverAntigravity(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/agydemo"
	convDir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Two conversations for the SAME cwd; the newer one (by mtime) must win.
	writeAgyConversation(t, convDir, "11111111-1111-1111-1111-111111111111", workDir, time.Hour)
	newer := writeAgyConversation(t, convDir, "22222222-2222-2222-2222-222222222222", workDir, 0)
	// A conversation for a DIFFERENT cwd must be ignored even though it's newest.
	writeAgyConversation(t, convDir, "33333333-3333-3333-3333-333333333333", "/some/other/dir", -time.Hour)

	discoverer := nativeDiscoverer(home)
	info := discoverer.Discover("agy", workDir, 0)
	if info == nil {
		t.Fatal("expected to discover an agy session, got nil")
	}
	if info.SessionID != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("SessionID = %q, want the newer uuid", info.SessionID)
	}
	if info.Provider != "antigravity" {
		t.Errorf("Provider = %q, want antigravity", info.Provider)
	}
	if info.AgentType != "agy" {
		t.Errorf("AgentType = %q, want agy", info.AgentType)
	}
	if info.SourcePath != newer {
		t.Errorf("SourcePath = %q, want %q", info.SourcePath, newer)
	}

	// A cwd with no matching conversation yields no session.
	if info := discoverer.Discover("agy", "/no/such/agy/project", 0); info != nil {
		t.Errorf("expected nil for non-matching cwd, got %+v", info)
	}
}

// TestDiscoverAgyGmiDisambiguation proves the two providers that share the
// ~/.gemini parent never leak into each other: a gmi session under
// ~/.gemini/tmp/<hash>/chats is NOT reported as agy, and an agy conversation
// under ~/.gemini/antigravity-cli/conversations is NOT reported as gemini.
func TestDiscoverAgyGmiDisambiguation(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	workDir := "/data/projects/sharedcwd"

	// Lay down a gmi (legacy Gemini CLI) session.
	gmiChats := filepath.Join(home, ".gemini", "tmp", geminiProjectHash(workDir), "chats")
	if err := os.MkdirAll(gmiChats, 0o755); err != nil {
		t.Fatal(err)
	}
	gmiSess := filepath.Join(gmiChats, "session-77.json")
	if err := os.WriteFile(gmiSess, []byte(`{"workspace":"`+workDir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Lay down an agy conversation for the SAME cwd.
	convDir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAgyConversation(t, convDir, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", workDir, 0)

	discoverer := nativeDiscoverer(home)

	// gmi discovery must find ONLY the legacy session, never the agy uuid.
	gmiInfo := discoverer.Discover("gmi", workDir, 0)
	if gmiInfo == nil {
		t.Fatal("expected gmi to discover its legacy session, got nil")
	}
	if gmiInfo.Provider != "gemini" || gmiInfo.SessionID != "77" {
		t.Errorf("gmi discovery leaked: got provider=%q id=%q, want gemini/77", gmiInfo.Provider, gmiInfo.SessionID)
	}

	// agy discovery must find ONLY the conversation db, never the gmi session.
	agyInfo := discoverer.Discover("agy", workDir, 0)
	if agyInfo == nil {
		t.Fatal("expected agy to discover its conversation, got nil")
	}
	if agyInfo.Provider != "antigravity" || agyInfo.SessionID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("agy discovery leaked: got provider=%q id=%q, want antigravity/uuid", agyInfo.Provider, agyInfo.SessionID)
	}

	// Cross-check: removing the agy store entirely must NOT make gmi vanish,
	// and an agy lookup must never pick up the gmi tmp session.
	gmiOnlyHome := t.TempDir()
	gmiOnlyChats := filepath.Join(gmiOnlyHome, ".gemini", "tmp", geminiProjectHash(workDir), "chats")
	if err := os.MkdirAll(gmiOnlyChats, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gmiOnlyChats, "session-99.json"),
		[]byte(`{"workspace":"`+workDir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gmiOnlyDiscoverer := nativeDiscoverer(gmiOnlyHome)
	if info := gmiOnlyDiscoverer.Discover("agy", workDir, 0); info != nil {
		t.Errorf("agy must not discover a gmi tmp session, got %+v", info)
	}
}

// --- Oh My Pi (omp) --------------------------------------------------------

const (
	ompSessionUUID      = "01a0adc4-823b-70d0-aa1d-80adef4fd1b1"
	ompSessionFileName  = "2026-09-17T05-08-51-899Z_" + ompSessionUUID + ".jsonl"
	ompOtherSessionUUID = "01a0adc8-399e-7636-a3d9-8c0beb5249fb"
)

// writeOmpTranscript writes the head of a real omp v18.2.3 transcript: a
// space-padded title line precedes the session header carrying cwd.
func writeOmpTranscript(t *testing.T, dir, name, cwd string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"title","v":1,"title":"Reply With the Word Ok","source":"auto","updatedAt":"2026-09-17T05:10:17.723Z","pad":"                "}`,
		`{"type":"session","version":3,"id":"x","timestamp":"2026-09-17T05:08:51.899Z","cwd":"` + cwd + `","title":"Reply With the Word Ok"}`,
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func clearOmpEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"PI_CODING_AGENT_SESSION_DIR", "PI_CODING_AGENT_DIR", "OMP_PROFILE", "PI_PROFILE", "PI_CONFIG_DIR", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
}

func TestOmpResumeProviderAndCommand(t *testing.T) {
	for _, in := range []string{"omp", "OMP", "oh-my-pi", "oh_my_pi", " ohmypi "} {
		if got := ResumeProvider(in); got != "omp" {
			t.Errorf("ResumeProvider(%q) = %q, want omp", in, got)
		}
	}
	if got := canonicalAgentType("oh-my-pi", "omp"); got != "omp" {
		t.Errorf("canonicalAgentType = %q, want omp", got)
	}

	orig := lookPath
	t.Cleanup(func() { lookPath = orig })
	for _, casrOnPath := range []bool{false, true} {
		lookPath = func(string) (string, error) {
			if casrOnPath {
				return "/usr/bin/casr", nil
			}
			return "", os.ErrNotExist
		}
		// casr has no omp provider, so omp always resumes natively.
		if got := ResumeCommand("omp", ompSessionUUID, true); got != "omp --auto-approve --resume '"+ompSessionUUID+"'" {
			t.Errorf("ResumeCommand(omp, casr=%v) = %q", casrOnPath, got)
		}
	}
}

func TestOmpProcessArgvAndSessionFiles(t *testing.T) {
	t.Parallel()
	for _, argv := range [][]string{{"omp"}, {"omp", "--auto-approve"}, {"/home/u/.bun/bin/omp", "--auto-approve"}} {
		if !argvMatchesProvider("omp", argv) {
			t.Errorf("argvMatchesProvider(omp, %q) = false", argv)
		}
	}
	for _, argv := range [][]string{{"gcc", "compiler.c"}, {"/usr/lib/libomp.so"}, {"zsh", "-l"}, {"node", "component.js"}} {
		if argvMatchesProvider("omp", argv) {
			t.Errorf("argvMatchesProvider(omp, %q) = true; only the exact executable identifies omp", argv)
		}
	}

	tests := []struct {
		argv []string
		want string
	}{
		{[]string{"omp", "--auto-approve", "--resume", "01a0adc4"}, "01a0adc4"},
		{[]string{"omp", "-r", ompSessionUUID}, ompSessionUUID},
		{[]string{"omp", "--resume=" + ompSessionUUID}, ompSessionUUID},
		{[]string{"omp", "--resume", "/home/u/.omp/agent/sessions/--p--/" + ompSessionFileName}, ompSessionUUID},
		{[]string{"omp", "--resume", "--auto-approve"}, ""}, // interactive picker
		{[]string{"omp", "--continue"}, ""},
		{[]string{"rg", "--resume", "x"}, ""},
	}
	for _, test := range tests {
		if got := resumedSessionID("omp", test.argv); got != test.want {
			t.Errorf("resumedSessionID(omp, %q) = %q, want %q", test.argv, got, test.want)
		}
	}

	root := filepath.Join(t.TempDir(), ".omp", "agent", "sessions", "--data-projects-demo--")
	mainPath := writeOmpTranscript(t, root, ompSessionFileName, "/data/projects/demo")
	// omp also holds sub-agent transcripts open; they must never bind the pane.
	subPath := writeOmpTranscript(t, filepath.Join(root, strings.TrimSuffix(ompSessionFileName, ".jsonl")), "ExecFuzz.jsonl", "/data/projects/demo")
	if isProviderSessionFile("omp", subPath) || !isProviderSessionFile("omp", mainPath) {
		t.Fatalf("isProviderSessionFile: sub=%v main=%v", isProviderSessionFile("omp", subPath), isProviderSessionFile("omp", mainPath))
	}
	info := processNodeSession("omp", "omp", []string{"omp", "--auto-approve", "--no-lsp"}, func() []string {
		return []string{subPath, mainPath}
	})
	if info == nil || info.SessionID != ompSessionUUID || info.SourcePath != mainPath || info.AgentType != "omp" || info.Provider != "omp" {
		t.Fatalf("omp process discovery = %+v, want %s from %s", info, ompSessionUUID, mainPath)
	}
}

func TestOmpSessionRoots(t *testing.T) {
	t.Parallel()
	env := map[string]string{}
	getenv := func(key string) string { return env[key] }
	if got := OmpSessionRoots("/home/u", getenv); !reflect.DeepEqual(got, []string{"/home/u/.omp/agent/sessions"}) {
		t.Fatalf("default roots = %v", got)
	}
	env["PI_CODING_AGENT_SESSION_DIR"] = "/launch/sessions"
	env["PI_CODING_AGENT_DIR"] = "/agent-home"
	env["XDG_DATA_HOME"] = "/xdg"
	env["PI_CONFIG_DIR"] = "/.pi-alt"
	want := []string{"/launch/sessions", "/agent-home/sessions", "/home/u/.pi-alt/agent/sessions", "/xdg/omp/sessions"}
	if got := OmpSessionRoots("/home/u", getenv); !reflect.DeepEqual(got, want) {
		t.Fatalf("override roots = %v, want %v", got, want)
	}
	// A named profile ignores PI_CODING_AGENT_DIR, as omp's resolver does;
	// "default" is the default profile.
	env["OMP_PROFILE"] = "work"
	want = []string{"/launch/sessions", "/home/u/.pi-alt/profiles/work/agent/sessions", "/xdg/omp/profiles/work/sessions"}
	if got := OmpSessionRoots("/home/u", getenv); !reflect.DeepEqual(got, want) {
		t.Fatalf("profile roots = %v, want %v", got, want)
	}
	env["OMP_PROFILE"] = ""
	env["PI_PROFILE"] = "default"
	if got := OmpSessionRoots("/home/u", getenv); len(got) != 4 {
		t.Fatalf("legacy PI_PROFILE=default must select the default profile, got %v", got)
	}
}

func TestNewestOmpTranscriptForCwd(t *testing.T) {
	t.Parallel()
	sessions := t.TempDir()
	projDir := filepath.Join(sessions, "--data-proj--")
	older := writeOmpTranscript(t, projDir, "2026-09-16T01-00-00-000Z_"+ompOtherSessionUUID+".jsonl", "/data/proj")
	newest := writeOmpTranscript(t, projDir, ompSessionFileName, "/data/proj")
	writeOmpTranscript(t, filepath.Join(sessions, "--data-other--"), "2026-09-17T06-00-00-000Z_01a0adc8-398d-71c7-ad2b-e2959d588253.jsonl", "/data/other")
	sub := writeOmpTranscript(t, filepath.Join(projDir, strings.TrimSuffix(ompSessionFileName, ".jsonl")), "Explorer.jsonl", "/data/proj")

	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Minute)
	for path, at := range map[string]time.Time{older: past, sub: future} {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}

	roots := []string{filepath.Join(sessions, "missing"), sessions}
	if got, _ := NewestOmpTranscriptForCwd(roots, "/data/proj/", time.Time{}, nil); got != newest {
		t.Errorf("newest = %q, want main transcript %q (sub-agent files never compete)", got, newest)
	}
	claimed := map[string]bool{sessionClaimKey("omp", ompSessionUUID): true}
	if got, _ := NewestOmpTranscriptForCwd(roots, "/data/proj", time.Time{}, claimed); got != older {
		t.Errorf("with the newest claimed = %q, want %q", got, older)
	}
	// A resumed older session touched after newerThan beats a stale newer name.
	if err := os.Chtimes(newest, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(older, future, future); err != nil {
		t.Fatal(err)
	}
	if got, _ := NewestOmpTranscriptForCwd(roots, "/data/proj", time.Now(), nil); got != older {
		t.Errorf("fresh pick = %q, want %q", got, older)
	}
	if got, _ := NewestOmpTranscriptForCwd(roots, "/data/nomatch", time.Time{}, nil); got != "" {
		t.Errorf("unmatched cwd = %q, want none", got)
	}
	// Flat PI_CODING_AGENT_SESSION_DIR layout: transcripts directly in the root.
	flat := t.TempDir()
	flatPath := writeOmpTranscript(t, flat, ompSessionFileName, "/data/proj")
	if got, _ := NewestOmpTranscriptForCwd([]string{flat}, "/data/proj", time.Time{}, nil); got != flatPath {
		t.Errorf("flat store = %q, want %q", got, flatPath)
	}
}

func TestDiscoverOmpNativeStore(t *testing.T) {
	clearOmpEnv(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".omp", "agent", "sessions", "--data-projects-demo--")
	first := writeOmpTranscript(t, dir, ompSessionFileName, "/data/projects/demo")
	second := writeOmpTranscript(t, dir, "2026-09-17T05-12-55-454Z_"+ompOtherSessionUUID+".jsonl", "/data/projects/demo")
	older := time.Now().Add(-time.Minute)
	if err := os.Chtimes(first, older, older); err != nil {
		t.Fatal(err)
	}

	discoverer := nativeDiscoverer(home)
	info := discoverer.Discover("omp", "/data/projects/demo", 0)
	if info == nil || info.SessionID != ompOtherSessionUUID || info.SourcePath != second || info.Source != DiscoverySourceNativeStore {
		t.Fatalf("first omp pane = %+v, want %s", info, ompOtherSessionUUID)
	}
	// Same-workspace panes are handed distinct unclaimed sessions.
	next := discoverer.Discover("omp", "/data/projects/demo", 7)
	if next == nil || next.SessionID != ompSessionUUID {
		t.Fatalf("second omp pane = %+v, want %s", next, ompSessionUUID)
	}
}

// startFakeClaude runs a real process whose argv names it claude, so process
// tree discovery and /proc start times are exercised for real.
// recordedClaudeProcStart returns the procStart Claude Code would write for a
// live process, read independently of the code under test: field 22 of
// /proc/<pid>/stat on Linux, and `ps -o lstart=` in UTC with the C locale on
// macOS, which is what Claude Code records there.
func recordedClaudeProcStart(t *testing.T, pid int) string {
	t.Helper()
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
		return fields[19]
	case "darwin":
		cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
		cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ps lstart: %v", err)
		}
		return strings.TrimSpace(string(out))
	default:
		t.Skip("Claude session records carry a verifiable start time only on Linux and macOS")
		return ""
	}
}

func startFakeClaude(t *testing.T, files ...*os.File) int {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Claude session records are verified against process start times on Linux and macOS")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep unavailable")
	}
	claude := filepath.Join(t.TempDir(), "claude")
	if runtime.GOOS == "darwin" {
		// macOS kills a copied Apple platform binary on exec; a symlink runs the
		// signed original while argv[0] still names claude.
		if err := os.Symlink(sleepPath, claude); err != nil {
			t.Fatal(err)
		}
	} else {
		data, err := os.ReadFile(sleepPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(claude, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(claude, "60")
	cmd.ExtraFiles = files
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitForCmdline(t, cmd.Process.Pid)
	return cmd.Process.Pid
}

func writeClaudeSessionRecord(t *testing.T, home string, pid int, sessionID, cwd, procStart string) {
	t.Helper()
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": sessionID, "cwd": cwd, "procStart": procStart, "kind": "interactive"})
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), record, 0o600); err != nil {
		t.Fatal(err)
	}
}

// GH #338: Claude panes sharing one directory must each bind to their own
// session. The process's own session record names it exactly; the newest
// transcript in the directory belongs to whichever pane wrote last.
func TestClaudeProcessSessionBindsThroughTheSessionRecord(t *testing.T) {
	pid := startFakeClaude(t)
	start := recordedClaudeProcStart(t, pid)
	home, cwd := t.TempDir(), "/data/projects/demo"
	const mine, newer = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	projDir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(cwd))
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{mine, newer} {
		if err := os.WriteFile(filepath.Join(projDir, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The other pane's transcript is the newer one.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(projDir, newer+".jsonl"), later, later); err != nil {
		t.Fatal(err)
	}
	writeClaudeSessionRecord(t, home, pid, mine, cwd, start)

	info := discoverProcessSession(t.Context(), "cc", "claude", home, pid)
	if info == nil || info.SessionID != mine || info.SourcePath != filepath.Join(projDir, mine+".jsonl") || info.Source != DiscoverySourceProcessTree {
		t.Fatalf("binding = %+v, want this process's own session %s", info, mine)
	}
}

func TestClaudeProcessSessionRejectsRecordsItCannotTrust(t *testing.T) {
	pid := startFakeClaude(t)
	start := recordedClaudeProcStart(t, pid)
	const id = "11111111-1111-4111-8111-111111111111"
	for name, write := range map[string]func(home string){
		// A record left by an earlier process that had this PID.
		"reused pid": func(home string) { writeClaudeSessionRecord(t, home, pid, id, "/data/projects/demo", start+"0") },
		"pid mismatch": func(home string) {
			writeClaudeSessionRecord(t, home, pid, id, "/data/projects/demo", start)
			record, _ := json.Marshal(map[string]any{"pid": pid + 1, "sessionId": id, "cwd": "/data/projects/demo", "procStart": start})
			_ = os.WriteFile(filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json"), record, 0o600)
		},
		"unsafe session id": func(home string) {
			writeClaudeSessionRecord(t, home, pid, "../../etc/passwd", "/data/projects/demo", start)
		},
		"no record": func(string) {},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			write(home)
			if info := claudeProcessSession("cc", home, pid); info != nil {
				t.Fatalf("binding = %+v, want none", info)
			}
		})
	}
}

func TestDiscoverProcessSessionClaudeRejectsMetadataFailureDespiteReadableTranscript(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Claude process records require Linux or macOS start-time proof")
	}
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("lsof"); err != nil {
			t.Skip("lsof is needed to verify the generic discovery fallback")
		}
	}
	const other = "22222222-2222-4222-8222-222222222222"
	dir := filepath.Join(t.TempDir(), ".claude", "projects", "-shared-project")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, other+".jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opened, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	pid := startFakeClaude(t, opened)
	start := recordedClaudeProcStart(t, pid)
	for _, mode := range []string{"missing record", "reused pid", "different pid"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			switch mode {
			case "reused pid":
				writeClaudeSessionRecord(t, home, pid, other, "/shared/project", start+"0")
			case "different pid":
				writeClaudeSessionRecord(t, home, pid, other, "/shared/project", start)
				record, err := json.Marshal(map[string]any{"pid": pid + 1, "sessionId": other, "cwd": "/shared/project", "procStart": start})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json"), record, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// The process really holds this unrelated transcript open. Preserve
			// generic save/restore's heuristic while refusing it for automation.
			generic := discoverProcessSession(t.Context(), "cc", "claude", home, pid)
			if generic == nil || generic.SessionID != other || generic.SourcePath != path {
				t.Fatalf("fixture did not retain readable generic discovery: %+v", generic)
			}
			if SameProcessSession(generic, generic) {
				t.Fatal("an open descriptor fabricated verified process-record provenance")
			}
			if exact := DiscoverProcessSession(t.Context(), "cc", pid); exact != nil {
				t.Fatalf("invalid process metadata borrowed the open transcript: %+v", exact)
			}
		})
	}
}

func writeClaudeBindingTranscript(t *testing.T, home, cwd, id string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeProcessCommandRecognizesLaunchers(t *testing.T) {
	t.Parallel()
	const cli = "/usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js"
	for _, tc := range []struct {
		name           string
		argv           []string
		wantClaude     bool
		wantUnderstood bool
	}{
		{"native", []string{"/usr/local/bin/claude"}, true, true},
		{"native version", []string{"/home/user/.local/share/claude/versions/2.1.346"}, true, true},
		{"node package", []string{"node", cli}, true, true},
		{"node executable symlink", []string{"node", "/usr/local/bin/claude"}, true, true},
		{"node flags", []string{"node", "--no-warnings", "--max-old-space-size=4096", cli}, true, true},
		{"node separate flag value", []string{"nodejs", "--max-old-space-size", "4096", cli}, true, true},
		{"node separator", []string{"node", "--", cli}, true, true},
		{"bun executable symlink", []string{"bun", "/usr/local/bin/claude-code"}, true, true},
		{"bun flags", []string{"bun", "--smol", "--cwd", "/work", cli}, true, true},
		{"bun run", []string{"bun", "run", "--smol", cli}, true, true},
		{"unknown node option", []string{"node", "--unfamiliar-option", cli}, false, false},
		{"unknown bun option", []string{"bun", "--unfamiliar-option", cli}, false, false},
		{"evaluation mode", []string{"node", "-e", "require(" + strconv.Quote(cli) + ")"}, false, false},
		{"preload mode", []string{"node", "--require", cli, "/tools/inspect.js"}, false, false},
		{"missing option value", []string{"node", "--max-old-space-size"}, false, false},
		{"empty option value", []string{"node", "--max-old-space-size=", cli}, false, false},
		{"option instead of value", []string{"node", "--max-old-space-size", "--no-warnings", cli}, false, false},
		{"shell wrapper", []string{"sh", "-c", "exec claude --resume worker-session"}, false, true},
		{"unrelated node tool", []string{"node", "/tools/inspect.js", "/logs/claude.jsonl"}, false, false},
		{"other script mentions cli", []string{"node", "/tools/inspect.js", cli}, false, false},
		{"unrelated executable path", []string{"/tmp/claude-fixture/pane-shell"}, false, true},
		{"missing script", []string{"node"}, false, false},
		{"missing argv", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if gotClaude, gotUnderstood := claudeProcessCommand(tc.argv); gotClaude != tc.wantClaude || gotUnderstood != tc.wantUnderstood {
				t.Fatalf("claudeProcessCommand(%q) = (%v, %v), want (%v, %v)", tc.argv, gotClaude, gotUnderstood, tc.wantClaude, tc.wantUnderstood)
			}
		})
	}
}

func TestDiscoverProcessSessionClaudeProofCannotBeRestoredOrRebound(t *testing.T) {
	pid := startFakeClaude(t)
	home, cwd := t.TempDir(), "/data/projects/demo"
	t.Setenv("HOME", home)
	const id = "11111111-1111-4111-8111-111111111111"
	dir := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(cwd))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeClaudeSessionRecord(t, home, pid, id, cwd, recordedClaudeProcStart(t, pid))
	before := DiscoverProcessSession(t.Context(), "claude", pid)
	after := DiscoverProcessSession(t.Context(), "cc", pid)
	if !SameProcessSession(before, after) {
		t.Fatalf("unchanged live Claude record lost its exact proof: before=%+v after=%+v", before, after)
	}
	encoded, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	var restored Info
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	restored.SourcePath = path
	if SameProcessSession(before, &restored) || SameProcessSession(&restored, &restored) {
		t.Fatal("serialized provider metadata became a live process proof")
	}
	otherPID := startFakeClaude(t)
	writeClaudeSessionRecord(t, home, otherPID, id, cwd, recordedClaudeProcStart(t, otherPID))
	otherProcess := DiscoverProcessSession(t.Context(), "cc", otherPID)
	if !SameProcessSession(otherProcess, otherProcess) || SameProcessSession(before, otherProcess) {
		t.Fatal("another native process was treated as the original session owner")
	}
	if err := os.Rename(path, path+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	replaced := DiscoverProcessSession(t.Context(), "cc", pid)
	if !SameProcessSession(replaced, replaced) || SameProcessSession(before, replaced) || SameProcessSession(before, before) {
		t.Fatal("replacement transcript inode retained the original proof")
	}
}

// The foreign file is genuinely open in the live Claude-shaped process. This
// exercises the old fd fallback instead of mocking an already-proven binding.
func TestDiscoverProcessSessionClaudeRequiresOwnRecord(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	const mine = "11111111-1111-4111-8111-111111111111"
	const foreign = "22222222-2222-4222-8222-222222222222"
	const cleared = "33333333-3333-4333-8333-333333333333"
	minePath := writeClaudeBindingTranscript(t, home, cwd, mine)
	foreignPath := writeClaudeBindingTranscript(t, home, cwd, foreign)
	file, err := os.Open(foreignPath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	pid := startFakeClaude(t, file)
	start := recordedClaudeProcStart(t, pid)

	// Best-effort save/restore discovery still has access to its old fallback.
	if info := discoverProcessSession(t.Context(), "cc", "claude", home, pid); info == nil || info.SourcePath != foreignPath {
		t.Fatalf("fixture did not expose the foreign open transcript: %+v", info)
	}
	if info := DiscoverProcessSession(t.Context(), "cc", pid); info != nil {
		t.Fatalf("missing own record borrowed a foreign transcript: %+v", info)
	}
	writeClaudeSessionRecord(t, home, pid, mine, cwd, start+"0")
	if info := DiscoverProcessSession(t.Context(), "cc", pid); info != nil {
		t.Fatalf("stale own record borrowed a foreign transcript: %+v", info)
	}
	writeClaudeSessionRecord(t, home, pid, mine, cwd, start)
	if info := DiscoverProcessSession(t.Context(), "cc", pid); info == nil || info.SessionID != mine || info.SourcePath != minePath || info.Source != DiscoverySourceProcessTree || !SameProcessSession(info, info) {
		t.Fatalf("valid own record = %+v, want %s", info, minePath)
	}

	// /clear changes the native session while keeping the same live PID.
	clearedPath := writeClaudeBindingTranscript(t, home, cwd, cleared)
	writeClaudeSessionRecord(t, home, pid, cleared, cwd, start)
	if info := DiscoverProcessSession(t.Context(), "cc", pid); info == nil || info.SessionID != cleared || info.SourcePath != clearedPath || !SameProcessSession(info, info) {
		t.Fatalf("changed own session = %+v, want %s", info, clearedPath)
	}
}

// startClaudeProcessTree runs a real shell parent and Claude-named sleep
// children. parentArgv gives the parent's command name and optional interpreter
// flags; the shell can model `node -- <claude cli.js>` without requiring Node.
func startClaudeProcessTree(t *testing.T, parentArgv []string, count int) (int, []int) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Claude process records are supported on Linux and macOS")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep unavailable")
	}
	parentPath := filepath.Join(t.TempDir(), parentArgv[0])
	childPath := filepath.Join(t.TempDir(), "claude")
	if err := os.Symlink(shell, parentPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sleep, childPath); err != nil {
		t.Fatal(err)
	}
	readyPath := filepath.Join(t.TempDir(), "children")
	ready, err := os.Create(readyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	const script = `for command in "$@"; do
  "$command" 60 &
  printf '%s\n' "$!"
done
wait`
	args := []string{"-c", script, "ntm-process-fixture"}
	if len(parentArgv) > 1 {
		cli := filepath.Join(t.TempDir(), "@anthropic-ai", "claude-code", "cli.js")
		if err := os.MkdirAll(filepath.Dir(cli), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cli, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(append([]string(nil), parentArgv[1:]...), cli)
	}
	for range count {
		args = append(args, childPath)
	}
	cmd := exec.Command(parentPath, args...)
	cmd.Stdout = ready
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, pid := range processutil.GetChildPIDs(cmd.Process.Pid, count+1) {
			if process, err := os.FindProcess(pid); err == nil {
				_ = process.Kill()
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(readyPath)
		fields := strings.Fields(string(data))
		if len(data) > 0 && data[len(data)-1] == '\n' && len(fields) == count {
			pids := make([]int, 0, count)
			for _, value := range fields {
				pid, err := strconv.Atoi(value)
				if err != nil || pid <= 0 {
					t.Fatalf("invalid child PID %q", value)
				}
				for {
					argv := processutil.GetCmdlineContext(t.Context(), pid)
					if len(argv) > 0 && filepath.Base(argv[0]) == "claude" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("child %d did not exec its Claude fixture", pid)
					}
					time.Sleep(time.Millisecond)
				}
				pids = append(pids, pid)
			}
			return cmd.Process.Pid, pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("process tree did not report %d children: %q", count, data)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDiscoverProcessSessionClaudeDoesNotBorrowChild(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	parent, children := startClaudeProcessTree(t, []string{"claude"}, 1)
	const parentID = "11111111-1111-4111-8111-111111111111"
	const childID = "22222222-2222-4222-8222-222222222222"
	parentPath := writeClaudeBindingTranscript(t, home, cwd, parentID)
	writeClaudeBindingTranscript(t, home, cwd, childID)
	writeClaudeSessionRecord(t, home, children[0], childID, cwd, recordedClaudeProcStart(t, children[0]))
	if info := DiscoverProcessSession(t.Context(), "cc", parent); info != nil {
		t.Fatalf("unbound main process borrowed its child's session: %+v", info)
	}
	start := recordedClaudeProcStart(t, parent)
	writeClaudeSessionRecord(t, home, parent, parentID, cwd, start+"0")
	if info := DiscoverProcessSession(t.Context(), "cc", parent); info != nil {
		t.Fatalf("stale main record borrowed its child's session: %+v", info)
	}
	writeClaudeSessionRecord(t, home, parent, parentID, cwd, start)
	if info := DiscoverProcessSession(t.Context(), "cc", parent); info == nil || info.SessionID != parentID || info.SourcePath != parentPath || !SameProcessSession(info, info) {
		t.Fatalf("main process binding = %+v, want %s", info, parentPath)
	}
}

func TestDiscoverProcessSessionClaudeInterpreterDoesNotBorrowChild(t *testing.T) {
	for _, tc := range []struct {
		name       string
		argv       []string
		wantParent bool
	}{
		{"node separator", []string{"node", "--"}, true},
		{"bun separator", []string{"bun", "--"}, true},
		// -f is accepted by the shell fixture but is an unknown runtime
		// option to this reader. It must never expose the child as a root.
		{"unknown node option", []string{"node", "-f"}, false},
		{"unknown bun option", []string{"bun", "-f"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			parent, children := startClaudeProcessTree(t, tc.argv, 1)
			const parentID = "11111111-1111-4111-8111-111111111111"
			const childID = "22222222-2222-4222-8222-222222222222"
			parentPath := writeClaudeBindingTranscript(t, home, cwd, parentID)
			writeClaudeBindingTranscript(t, home, cwd, childID)
			writeClaudeSessionRecord(t, home, children[0], childID, cwd, recordedClaudeProcStart(t, children[0]))
			if info := DiscoverProcessSession(t.Context(), "cc", parent); info != nil {
				t.Fatalf("unbound interpreter borrowed its child's session: %+v", info)
			}
			start := recordedClaudeProcStart(t, parent)
			writeClaudeSessionRecord(t, home, parent, parentID, cwd, start+"0")
			if info := DiscoverProcessSession(t.Context(), "cc", parent); info != nil {
				t.Fatalf("stale interpreter record borrowed its child's session: %+v", info)
			}
			writeClaudeSessionRecord(t, home, parent, parentID, cwd, start)
			info := DiscoverProcessSession(t.Context(), "cc", parent)
			if tc.wantParent {
				if info == nil || info.SessionID != parentID || info.SourcePath != parentPath || !SameProcessSession(info, info) {
					t.Fatalf("interpreter binding = %+v, want parent %s", info, parentPath)
				}
			} else if info != nil {
				t.Fatalf("unknown interpreter invocation authorized a session: %+v", info)
			}
		})
	}
}

func TestDiscoverProcessSessionClaudeRequiresOneRoot(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			parent, children := startClaudeProcessTree(t, []string{"pane-shell"}, count)
			var expected string
			for i, pid := range children {
				id := "worker-session-" + strconv.Itoa(i)
				path := writeClaudeBindingTranscript(t, home, cwd, id)
				writeClaudeSessionRecord(t, home, pid, id, cwd, recordedClaudeProcStart(t, pid))
				if i == 0 {
					expected = path
				}
			}
			info := DiscoverProcessSession(t.Context(), "cc", parent)
			if count == 1 {
				if info == nil || info.SourcePath != expected || !SameProcessSession(info, info) {
					t.Fatalf("one root binding = %+v, want %s", info, expected)
				}
			} else if info != nil {
				t.Fatalf("multiple Claude roots were arbitrarily attributed: %+v", info)
			}
		})
	}
}

// These fixtures retain pi's actual header/message envelope, including a
// timestamped filename independent of the authoritative session header.
func writePiTranscript(t *testing.T, dir, name, id, cwd string, created, modified time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": id,
		"timestamp": created.UTC().Format(time.RFC3339Nano), "cwd": cwd,
	})
	if err != nil {
		t.Fatal(err)
	}
	body := "\n" + `{"type":"model_change","id":"70a0baf2","parentId":null,"timestamp":"2026-10-23T20:00:00.000Z","provider":"anthropic","modelId":"claude-sonnet-4-5"}
{"type":"thinking_level_change","id":"601affde","parentId":"70a0baf2","timestamp":"2026-10-23T20:00:00.001Z","thinkingLevel":"high"}
{"type":"message","id":"cf552a72","parentId":"601affde","timestamp":"2026-10-23T20:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"Inspect the project and fix the failing test."}],"timestamp":1792785601000}}
{"type":"message","id":"f09cab71","parentId":"cf552a72","timestamp":"2026-10-23T20:00:04.000Z","message":{"role":"assistant","content":[{"type":"text","text":"The test now passes."}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-4-5","stopReason":"stop","timestamp":1792785604000}}
`
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, append(header, []byte(body)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

func clearPiSessionEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
}

func TestPiProviderAndNativeResumeRemainSeparateFromOmp(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pi", "PI", "pi-cli", "pi-coding-agent"} {
		if got := ResumeProvider(name); got != "pi" {
			t.Errorf("ResumeProvider(%q) = %q", name, got)
		}
	}
	if got := ResumeProvider("oh-my-pi"); got != "omp" {
		t.Fatalf("Oh My Pi provider changed to %q", got)
	}
	if got := ResumeCommand("pi", "custom.session-1", false); got != "pi --session 'custom.session-1'" {
		t.Fatalf("native pi resume = %q", got)
	}
	if got := ResumeCommand("omp", "custom.session-1", false); got != "omp --auto-approve --resume 'custom.session-1'" {
		t.Fatalf("native omp resume changed = %q", got)
	}
}

func TestPiDiscoveryUsesEveryHeaderAndModificationTime(t *testing.T) {
	clearPiSessionEnvironment(t)
	home, cwd := t.TempDir(), t.TempDir()
	store := filepath.Join(home, ".pi", "agent", "sessions", "--encoded-cwd--")
	now := time.Now().Add(-time.Second)
	old := now.Add(-24 * time.Hour)
	want := writePiTranscript(t, store, "2026-01-01T00-00-00-000Z_filename-id.jsonl", "authoritative-id", cwd, old, now)
	for i := 0; i < 16; i++ {
		writePiTranscript(t, store, "2026-10-23T20-00-"+strconv.Itoa(i)+"-000Z_new.jsonl",
			"newer-created-"+strconv.Itoa(i), cwd, old.Add(time.Hour), old.Add(time.Duration(i)*time.Minute))
	}
	// A filename-newest transcript from another cwd must not hide this cwd.
	writePiTranscript(t, store, "2099-01-01T00-00-00-000Z_other.jsonl", "other-cwd", cwd+"-other", now, now.Add(time.Minute))
	got := nativeDiscoverer(home).Discover("pi", cwd+string(filepath.Separator), 0)
	if got == nil || got.SessionID != "authoritative-id" || got.SourcePath != want || got.Source != DiscoverySourceNativeStore {
		t.Fatalf("discover old resumed pi session = %+v; want %q", got, want)
	}
	if omp := nativeDiscoverer(home).Discover("omp", cwd, 0); omp != nil {
		t.Fatalf("pi store was mistaken for omp: %+v", omp)
	}
}

func TestPiFlatStoreChecksCwdAndClaimedHeaderIdentity(t *testing.T) {
	clearPiSessionEnvironment(t)
	store, cwd := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", store)
	now := time.Now().Add(-time.Second)
	first := writePiTranscript(t, store, "renamed-first.jsonl", "first-header", cwd, now, now)
	second := writePiTranscript(t, store, "renamed-second.jsonl", "second-header", cwd, now, now.Add(-time.Second))
	writePiTranscript(t, store, "zzz-other.jsonl", "other-header", cwd+"-other", now, now.Add(time.Second))
	claimed := map[string]bool{sessionClaimKey("omp", "first-header"): true}
	got := newestPiSession(context.Background(), []string{store}, cwd, claimed)
	if got == nil || got.SourcePath != first {
		t.Fatalf("other provider claim excluded pi session: %+v", got)
	}
	claimed[sessionClaimKey("pi", "first-header")] = true
	got = newestPiSession(context.Background(), []string{store}, cwd, claimed)
	if got == nil || got.SourcePath != second {
		t.Fatalf("claimed header identity not excluded: %+v", got)
	}
	if got := newestPiSession(context.Background(), []string{store}, cwd+"/child", nil); got != nil {
		t.Fatalf("different cwd bound to transcript: %+v", got)
	}
	// Explicit stores still work when a home directory cannot be determined.
	if got := nativeDiscoverer("").Discover("pi", cwd, 0); got == nil || got.SourcePath != first {
		t.Fatalf("home-less override discovery = %+v", got)
	}
}

func TestPiSessionRootsHonorPrecedenceAndRelativeDirectories(t *testing.T) {
	env := map[string]string{}
	getenv := func(name string) string { return env[name] }
	check := func(sessionDir string, want []string) {
		t.Helper()
		if got := piSessionRoots("/home/user", "/work/project", getenv, sessionDir); !reflect.DeepEqual(got, want) {
			t.Fatalf("pi roots = %v, want %v", got, want)
		}
	}
	check("", []string{"/home/user/.pi/agent/sessions"})
	env["PI_CODING_AGENT_DIR"] = "~/custom-agent"
	check("", []string{"/home/user/custom-agent/sessions"})
	env["PI_CODING_AGENT_SESSION_DIR"] = "transcripts"
	check("", []string{"/work/project/transcripts"})
	check("~/explicit-sessions", []string{"/home/user/explicit-sessions"})
	check("~", []string{"/home/user"})

	clearPiSessionEnvironment(t)
	home, cwd := t.TempDir(), t.TempDir()
	now := time.Now()
	writePiTranscript(t, filepath.Join(home, ".pi", "agent", "sessions", "--project--"), "default.jsonl", "default-id", cwd, now, now)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", filepath.Join(home, "missing-override"))
	if got := nativeDiscoverer(home).Discover("pi", cwd, 0); got != nil {
		t.Fatalf("missing override fell back to unrelated default store: %+v", got)
	}
}

func TestPiInvalidHeadersAndNestedSubagentsAreIgnored(t *testing.T) {
	t.Parallel()
	store, cwd := t.TempDir(), t.TempDir()
	now := time.Now()
	valid := writePiTranscript(t, store, "valid.jsonl", "valid-id", cwd, now, now)
	bad := []string{
		"",
		`{"type":"message","id":"looks-like-id","cwd":"/work"}`,
		`{"type":"session","id":"","cwd":"/work"}`,
		`{"type":"session","id":"safe-id","cwd":"relative/work"}`,
		`{"type":"session","id":"../escape","cwd":"/work"}`,
		`{"type":"session","id":"partial","cwd":`,
		strings.Repeat(" ", piSessionHeaderLimit+1) + `{"type":"session","id":"oversized","cwd":"/work"}`,
	}
	for i, contents := range bad {
		path := filepath.Join(store, "2026-10-23T20-00-00-000Z_fake-"+strconv.Itoa(i)+".jsonl")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := readPiSessionHeader(path); ok || isProviderSessionFile("pi", path) {
			t.Fatalf("malformed header %d accepted from filename", i)
		}
	}
	writePiTranscript(t, filepath.Join(store, "project", "subagents"), "nested.jsonl", "subagent-id", cwd, now, now.Add(time.Hour))
	if got := newestPiSession(context.Background(), []string{store}, cwd, nil); got == nil || got.SourcePath != valid {
		t.Fatalf("invalid or nested transcript displaced valid main session: %+v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := newestPiSession(ctx, []string{store}, cwd, nil); got != nil {
		t.Fatalf("cancelled lookup returned %+v", got)
	}
}

func TestPiProcessExecutableAndSelectors(t *testing.T) {
	t.Parallel()
	for _, argv := range [][]string{
		{"pi"}, {"/usr/bin/pi", "--approve"}, {"node", "/usr/bin/pi"},
		{"/usr/bin/node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/cli.js"},
		{"node", "/usr/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"},
		{"node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js"},
		{"node", "/usr/lib/node_modules/@mariozechner/pi-coding-agent/dist/bundle/cli.js"},
	} {
		if !argvMatchesProvider("pi", argv) {
			t.Errorf("real pi executable rejected: %q", argv)
		}
	}
	for _, argv := range [][]string{
		nil, {"pip", "install"}, {"ping"}, {"rg", "pi", "--session", "x"},
		{"node", "api.py"}, {"bash", "-c", "pi"}, {"node", "unrelated.js", "pi"},
	} {
		if argvMatchesProvider("pi", argv) {
			t.Errorf("unrelated process classified pi: %q", argv)
		}
	}
	tests := []struct {
		argv     []string
		selector string
		exact    bool
		valid    bool
	}{
		{[]string{"pi", "--session-id", "custom.id"}, "custom.id", true, true},
		{[]string{"pi", "--session-id=custom.id"}, "custom.id", true, true},
		{[]string{"node", "/usr/bin/pi", "--session", "abc"}, "abc", false, true},
		{[]string{"pi", "--session=abc"}, "abc", false, true},
		{[]string{"pi", "--model", "--session", "prompt"}, "", false, true},
		{[]string{"pi", "--", "--session", "prompt"}, "", false, true},
		{[]string{"pi", "--resume"}, "", false, true},
		{[]string{"pi", "-c"}, "", false, true},
		{[]string{"pi", "--session"}, "", false, false},
		{[]string{"pi", "--session", "--model"}, "", false, false},
		{[]string{"pi", "--session-id", "../escape"}, "", false, false},
		{[]string{"pi", "--session", "one", "--session-id", "two"}, "", false, false},
		{[]string{"pi", "--resume", "--session", "one"}, "", false, false},
		{[]string{"pi", "--session", "one", "--no-session"}, "", false, false},
		{[]string{"pi", "--extension-option", "--session", "prompt"}, "", false, false},
	}
	for _, tc := range tests {
		got, ok := piProcessSelection(tc.argv)
		if ok != tc.valid || ok && (got.selector != tc.selector || got.exact != tc.exact) {
			t.Errorf("piProcessSelection(%q) = %+v, %v", tc.argv, got, ok)
		}
	}
	if got := resumedSessionID("pi", []string{"pi", "--session", "ambiguous-prefix"}); got != "" {
		t.Fatalf("unresolved prefix persisted as exact identity: %q", got)
	}
}

func TestPiSelectorResolutionUsesHeaderAndRejectsAmbiguity(t *testing.T) {
	t.Parallel()
	store, cwd := t.TempDir(), t.TempDir()
	now := time.Now()
	one := writePiTranscript(t, store, "filename-disagrees.jsonl", "prefix-one", cwd, now, now)
	if got := resumedSessionID("pi", []string{"pi", "--session", one}); got != "prefix-one" {
		t.Fatalf("explicit path identity = %q; want authoritative header", got)
	}
	resolve := func(value string, exact bool) *Info {
		return resolvePiSelector(context.Background(), []string{store}, "", cwd, piSelection{selector: value, exact: exact})
	}
	if got := resolve(one, false); got == nil || got.SessionID != "prefix-one" {
		t.Fatalf("explicit path lost the matching header identity: %+v", got)
	}
	foreign := writePiTranscript(t, store, "foreign.jsonl", "foreign-id", cwd+"-other", now, now)
	if got := resolve(foreign, false); got != nil {
		t.Fatalf("explicit path bound another workspace to the pane: %+v", got)
	}
	relative, err := filepath.Rel(cwd, one)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolve(relative, false); got == nil || got.SourcePath != one {
		t.Fatalf("relative path did not resolve against process cwd: %+v", got)
	}
	if got := resolve("prefix", false); got == nil || got.SessionID != "prefix-one" {
		t.Fatalf("unique prefix did not resolve: %+v", got)
	}
	if got := resolve("prefix", true); got != nil {
		t.Fatalf("exact --session-id used a prefix: %+v", got)
	}
	writePiTranscript(t, store, "two.jsonl", "prefix-two", cwd, now, now)
	if got := resolve("prefix", false); got != nil {
		t.Fatalf("ambiguous prefix guessed a session: %+v", got)
	}
	if got := resolve("prefix-one", false); got == nil || got.SourcePath != one {
		t.Fatalf("exact ID lost to prefix candidates: %+v", got)
	}
	writePiTranscript(t, store, "duplicate.jsonl", "prefix-one", cwd, now, now)
	if got := resolve("prefix-one", true); got != nil {
		t.Fatalf("duplicate authoritative ID guessed a transcript: %+v", got)
	}
	if got := processNodeSession("pi", "pi", []string{"pi", "--session", "missing"}, func() []string { return []string{one} }); got != nil {
		t.Fatalf("unresolved explicit selector fell back to open unrelated transcript: %+v", got)
	}
}

func TestPiLiveProcessFailureNeverFallsBackToNewestTranscript(t *testing.T) {
	clearPiSessionEnvironment(t)
	home, cwd := t.TempDir(), t.TempDir()
	now := time.Now()
	writePiTranscript(t, filepath.Join(home, ".pi", "agent", "sessions", "--project--"), "unrelated.jsonl", "unrelated-id", cwd, now, now)
	d := nativeDiscoverer(home)
	d.findProcessSession = func(context.Context, string, string, string, int) *Info {
		return nil // Inaccessible process, missing selected file, or ambiguous ID.
	}
	if got := d.Discover("pi", cwd, 123); got != nil {
		t.Fatalf("failed live binding replaced by newest native transcript: %+v", got)
	}
}

func TestPiStartupBindingIsBoundedAndReportsNativeEvidence(t *testing.T) {
	t.Parallel()
	store, cwd := t.TempDir(), t.TempDir()
	started := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	writePiTranscript(t, store, "older.jsonl", "older-id", cwd, started.Add(-time.Hour), time.Now())
	want := writePiTranscript(t, store, "started.jsonl", "started-id", cwd, started.Add(time.Second), time.Now())
	got := piSessionNearProcessStart(context.Background(), []string{store}, cwd, started.UnixMilli())
	if got == nil || got.SourcePath != want || got.Source != DiscoverySourceNativeStore {
		t.Fatalf("startup session evidence = %+v", got)
	}
	writePiTranscript(t, store, "concurrent.jsonl", "concurrent-id", cwd, started.Add(2*time.Second), time.Now())
	if got := piSessionNearProcessStart(context.Background(), []string{store}, cwd, started.UnixMilli()); got != nil {
		t.Fatalf("ambiguous concurrent startup bound to %+v", got)
	}
}

func TestPiStartupCorrelationDoesNotBecomeExactProcessBinding(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native process inspection is supported on Linux and macOS")
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is unavailable for the process fixture")
	}
	home, cwd, store := t.TempDir(), t.TempDir(), t.TempDir()
	// A real process with pi's argv shape and initial environment exercises
	// both public binding surfaces without needing a configured model API.
	cmd := exec.CommandContext(t.Context(), sleep, "30")
	cmd.Args[0] = "pi"
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "HOME="+home, "PI_CODING_AGENT_DIR=", "PI_CODING_AGENT_SESSION_DIR="+store)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitForCmdline(t, cmd.Process.Pid)
	now := time.Now()
	// Offset header creation slightly forward so Linux /proc/stat btime integer-second
	// rounding in proc.CreateTime cannot place started ahead of created.
	writePiTranscript(t, store, "recent.jsonl", "recent-id", cwd, now.Add(2*time.Second), now)
	got := NewDiscoverer().DiscoverContext(t.Context(), "pi", cwd, cmd.Process.Pid)
	if got == nil || got.SessionID != "recent-id" || got.Source != DiscoverySourceNativeStore {
		t.Fatalf("best-effort startup capture = %+v", got)
	}
	if exact := DiscoverProcessSession(t.Context(), "pi", cmd.Process.Pid); exact != nil {
		t.Fatalf("native startup correlation promoted to exact identity: %+v", exact)
	}
}

func TestPiResumePreservesSettingsAndRejectsOtherModes(t *testing.T) {
	t.Parallel()
	tests := []struct{ launch, want string }{
		{`PI_SKIP_VERSION_CHECK='1' pi --no-approve --model 'provider/custom' --thinking high --append-system-prompt '/work/persona.md'`,
			`PI_SKIP_VERSION_CHECK='1' pi --no-approve --model 'provider/custom' --thinking high --append-system-prompt '/work/persona.md' --session 'new-id'`},
		{`pi --approve --session=old-id --thinking high`, `pi --approve --session 'new-id' --thinking high`},
		{`pi --session-id old-id --session-dir '/work/my sessions'`, `pi --session 'new-id' --session-dir '/work/my sessions'`},
		{`pi --session-id=old-id --model custom`, `pi --session 'new-id' --model custom`},
	}
	for _, tc := range tests {
		got, err := ResumeLaunchCommand("pi", "new-id", tc.launch, ResumeLaunchOptions{})
		if err != nil || got != tc.want {
			t.Errorf("resume %q = %q, %v; want %q", tc.launch, got, err, tc.want)
		}
	}
	for _, launch := range []string{
		"pi --resume", "pi -r", "pi --resume old-id", "pi --continue", "pi -c",
		"pi --fork old-id", "pi --no-session", "pi --print", "pi -p",
		"pi --mode rpc", "pi --export file.jsonl", "pi --list-models",
		"pi --session one --session-id two", "pi --session",
	} {
		if got, err := ResumeLaunchCommand("pi", "new-id", launch, ResumeLaunchOptions{}); err == nil {
			t.Errorf("ambiguous/noninteractive launch %q accepted as %q", launch, got)
		}
	}
}

func TestPinPiLaunchSessionPreservesSelectionsAndAllocatesDistinctIdentities(t *testing.T) {
	t.Parallel()
	for _, command := range []string{
		"pi --session chosen", "pi --session-id already-pinned", "pi --session-id=already-pinned",
		"pi --resume", "pi -r", "pi --continue", "pi -c", "pi --no-session", "pi --fork original",
		"pi --mode rpc", "pi --print", "pi --export session.jsonl", "pi --session",
		"pi -- initial-message", "pi 'initial message'", "pi --unknown option",
		"env CUSTOM=value pi", "pi | tee capture.log", "exec pi", "omp --auto-approve",
		"node /usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js",
	} {
		if got := PinPiLaunchSession(command); got != command {
			t.Errorf("launch %q changed to %q", command, got)
		}
	}
	command := `PI_CODING_AGENT_SESSION_DIR='/work/sessions' /usr/bin/pi --no-approve --model 'provider/model' --thinking high --append-system-prompt '/work/persona.md'`
	seen := make(map[string]bool)
	for i := 0; i < 2; i++ {
		pinned := PinPiLaunchSession(command)
		if !strings.HasPrefix(pinned, command+" --session-id ") {
			t.Fatalf("launch settings changed: %q", pinned)
		}
		words, err := shellword.Literal(pinned)
		if err != nil {
			t.Fatal(err)
		}
		id := words[len(words)-1].Value
		if !piSessionIDPattern.MatchString(id) || !strings.HasPrefix(id, "ntm-") || seen[id] {
			t.Fatalf("invalid or repeated per-pane session ID %q", id)
		}
		seen[id] = true
		if replay := PinPiLaunchSession(pinned); replay != pinned {
			t.Fatalf("replaying a launch replaced its identity: %q", replay)
		}
		resumed, err := ResumeLaunchCommand("pi", "/work/existing.jsonl", pinned, ResumeLaunchOptions{})
		if err != nil || resumed != command+" --session '/work/existing.jsonl'" {
			t.Fatalf("native resume did not replace the pinned selector: %q, %v", resumed, err)
		}
	}
}

func TestResolvePiResumeSessionValidatesExactBindingAndLaunchStore(t *testing.T) {
	clearPiSessionEnvironment(t)
	home, cwd, store := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	now := time.Now()
	want := writePiTranscript(t, store, "renamed-session.jsonl", "saved-id", cwd, now, now)
	launch := "PI_CODING_AGENT_SESSION_DIR=" + shellQuote(store) + " pi --no-approve --model 'provider/model' --thinking high"
	path, err := ResolvePiResumeSession(context.Background(), "saved-id", launch, cwd, "")
	if err != nil || path != want {
		t.Fatalf("resolve saved pi binding = %q, %v; want %q", path, err, want)
	}
	resume, err := ResumeLaunchCommand("pi", path, launch, ResumeLaunchOptions{})
	if err != nil || !strings.Contains(resume, "--session "+shellQuote(want)) || strings.Contains(resume, "--approve") {
		t.Fatalf("resolved launch did not preserve trust/settings: %q, %v", resume, err)
	}
	for _, tc := range []struct{ id, command, cwd string }{
		{"saved", launch, cwd}, // saved bindings are exact, never prefixes
		{"missing", launch, cwd},
		{"saved-id", launch, cwd + "-other"},
		{"saved-id", "pi --session-dir " + shellQuote(filepath.Join(store, "missing")), cwd},
		{"saved-id", "pi --session " + shellQuote(filepath.Join(store, "missing.jsonl")), cwd + "-other"},
		{"saved-id", "pi --no-session", cwd},
		{"saved-id", "pi; echo unsafe", cwd},
	} {
		if got, err := ResolvePiResumeSession(context.Background(), tc.id, tc.command, tc.cwd, ""); err == nil {
			t.Errorf("invalid resume %+v resolved to %q", tc, got)
		}
	}
	// An explicit renamed transcript remains usable without any environment
	// override, but its authoritative header must match the saved binding.
	direct := "pi --session " + shellQuote(want)
	if got, err := ResolvePiResumeSession(context.Background(), "saved-id", direct, cwd, ""); err != nil || got != want {
		t.Fatalf("direct saved transcript = %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ResolvePiResumeSession(ctx, "saved-id", launch, cwd, ""); err != context.Canceled {
		t.Fatalf("cancelled preflight = %v", err)
	}
}

func TestResolvePiResumeSessionDoesNotSubstituteForCapturedTranscript(t *testing.T) {
	clearPiSessionEnvironment(t)
	cwd, original, ambient := t.TempDir(), t.TempDir(), t.TempDir()
	now := time.Now()
	captured := writePiTranscript(t, original, "renamed.jsonl", "saved-id", cwd, now, now)
	writePiTranscript(t, ambient, "same-id-different-store.jsonl", "saved-id", cwd, now, now)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", ambient)
	command := "pi --session-id saved-id --model provider/model --thinking high"
	if got, err := ResolvePiResumeSession(t.Context(), "saved-id", command, cwd, captured); err != nil || got != captured {
		t.Fatalf("captured transcript was replaced by ambient store: %q, %v", got, err)
	}
	wrongID := writePiTranscript(t, original, "wrong-id.jsonl", "different-id", cwd, now, now)
	wrongCwd := writePiTranscript(t, original, "wrong-cwd.jsonl", "saved-id", t.TempDir(), now, now)
	for _, path := range []string{filepath.Join(original, "missing.jsonl"), wrongID, wrongCwd, "relative.jsonl"} {
		if got, err := ResolvePiResumeSession(t.Context(), "saved-id", command, cwd, path); err == nil {
			t.Errorf("invalid captured reference %q silently resolved to %q", path, got)
		}
	}
	if got, err := ResolvePiResumeSession(t.Context(), "saved-id", "pi; echo unsafe", cwd, captured); err == nil {
		t.Errorf("captured reference bypassed launch validation: %q", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ResolvePiResumeSession(ctx, "saved-id", command, cwd, captured); err != context.Canceled {
		t.Fatalf("captured reference ignored cancellation: %v", err)
	}
}

func TestPiProcessEnvironmentBinding(t *testing.T) {
	// The child gets a real initial process environment: /proc/environ does
	// not necessarily reflect later os.Setenv changes in the parent process.
	if os.Getenv("NTM_PI_BINDING_TEST_CHILD") == "1" {
		home, _ := os.UserHomeDir()
		argv := []string{"pi", "--session", os.Getenv("NTM_PI_BINDING_TEST_SELECTOR")}
		if dir := os.Getenv("NTM_PI_BINDING_TEST_SESSION_DIR"); dir != "" {
			argv = append(argv, "--session-dir", dir)
		}
		info := discoverPiProcess(context.Background(), "pi", home, os.Getpid(), argv)
		result := struct {
			ID, Path, Provider string
			Source             DiscoverySource
		}{}
		if info != nil {
			result.ID, result.Path, result.Provider, result.Source = info.SessionID, info.SourcePath, info.Provider, info.Source
		}
		if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
			t.Fatal(err)
		}
		return
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("process transcript discovery uses Linux procfs or macOS process inspection")
	}
	clearPiSessionEnvironment(t)
	// pi records process.cwd(), which the kernel reports symlink-resolved
	// (macOS t.TempDir() is a /var -> /private/var alias).
	home, cwd, envStore, argStore := t.TempDir(), testutil.CanonicalTempDir(t), t.TempDir(), t.TempDir()
	now := time.Now()
	envPath := writePiTranscript(t, envStore, "env.jsonl", "selected-id", cwd, now, now)
	argPath := writePiTranscript(t, argStore, "arg.jsonl", "selected-id", cwd, now, now)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ selector, sessionDir, want string }{
		{"selected-id", "", envPath},
		{"selected-id", argStore, argPath},
		{"missing-id", "", ""},
	} {
		cmd := exec.Command(binary, "-test.run=^TestPiProcessEnvironmentBinding$")
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(),
			"HOME="+home, "PI_CODING_AGENT_SESSION_DIR="+envStore,
			"NTM_PI_BINDING_TEST_CHILD=1",
			"NTM_PI_BINDING_TEST_SELECTOR="+tc.selector,
			"NTM_PI_BINDING_TEST_SESSION_DIR="+tc.sessionDir,
		)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("pi process environment helper: %v\n%s", err, output)
		}
		var got struct {
			ID, Path, Provider string
			Source             DiscoverySource
		}
		if err := json.NewDecoder(strings.NewReader(string(output))).Decode(&got); err != nil {
			t.Fatalf("decode helper binding: %v\n%s", err, output)
		}
		if got.Path != tc.want || tc.want != "" && (got.ID != "selected-id" || got.Provider != "pi" || got.Source != DiscoverySourceProcessTree) {
			t.Fatalf("process selection %+v = %+v", tc, got)
		}
	}
}
