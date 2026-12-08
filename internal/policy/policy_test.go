package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()

	blocked, approval, allowed := p.Stats()
	if blocked == 0 {
		t.Error("expected blocked rules in default policy")
	}
	if approval == 0 {
		t.Error("expected approval rules in default policy")
	}
	if allowed == 0 {
		t.Error("expected allowed rules in default policy")
	}
}

func TestCheck_Blocked(t *testing.T) {
	p := DefaultPolicy()

	cases := []struct {
		name    string
		command string
		blocked bool
	}{
		{"git reset --hard", "git reset --hard HEAD", true},
		{"git reset --hard with spaces", "git   reset   --hard", true},
		{"git clean -fd", "git clean -fd", true},
		{"git push --force", "git push --force", true},
		{"git push -f end", "git push origin main -f", true},
		{"git push -f space", "git push -f origin main", true},
		{"rm -rf /", "rm -rf /", true},
		{"rm -rf ~", "rm -rf ~", true},
		{"git branch -D", "git branch -D feature", true},
		{"git stash drop", "git stash drop", true},
		{"git stash clear", "git stash clear", true},

		// Not blocked
		{"git status", "git status", false},
		{"git add", "git add .", false},
		{"git commit", "git commit -m 'test'", false},
		{"git push", "git push origin main", false},
		{"rm file", "rm file.txt", false},
		{"git reset --soft", "git reset --soft HEAD~1", false},
		// force-with-lease is explicitly allowed (takes precedence)
		{"git push --force-with-lease", "git push --force-with-lease", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkAction(p, tc.command) == ActionBlock; got != tc.blocked {
				t.Errorf("Check(%q) blocks = %v, want %v", tc.command, got, tc.blocked)
			}
		})
	}
}

func TestCheck_ApprovalRequired(t *testing.T) {
	p := DefaultPolicy()

	cases := []struct {
		name     string
		command  string
		approval bool
	}{
		{"git rebase -i", "git rebase -i HEAD~3", true},
		{"git commit --amend", "git commit --amend", true},
		{"rm -rf (general)", "rm -rf node_modules", true},

		// Not requiring approval
		{"git status", "git status", false},
		{"git add", "git add .", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkAction(p, tc.command) == ActionApprove; got != tc.approval {
				t.Errorf("Check(%q) needs approval = %v, want %v", tc.command, got, tc.approval)
			}
		})
	}
}

func TestCheck_Allowed(t *testing.T) {
	p := DefaultPolicy()

	cases := []struct {
		name    string
		command string
		action  Action
	}{
		{"force-with-lease allowed", "git push --force-with-lease origin main", ActionAllow},
		{"soft reset allowed", "git reset --soft HEAD~1", ActionAllow},
		{"mixed reset allowed", "git reset HEAD~1", ActionAllow},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			match := p.Check(tc.command)
			if match == nil {
				t.Errorf("Check(%q) = nil, want Action=%v", tc.command, tc.action)
				return
			}
			if match.Action != tc.action {
				t.Errorf("Check(%q).Action = %v, want %v", tc.command, match.Action, tc.action)
			}
		})
	}
}

func TestCheck_Precedence(t *testing.T) {
	// Allowed should take precedence over blocked
	p := DefaultPolicy()

	// git push --force-with-lease contains --force which could match block pattern
	// but should be allowed due to explicit allow rule
	match := p.Check("git push --force-with-lease")
	if match == nil {
		t.Error("expected match for git push --force-with-lease")
		return
	}
	if match.Action != ActionAllow {
		t.Errorf("expected ActionAllow, got %v", match.Action)
	}
}

func TestCheck_NoMatch(t *testing.T) {
	p := DefaultPolicy()

	match := p.Check("ls -la")
	if match != nil {
		t.Errorf("Check('ls -la') = %v, want nil", match)
	}
}

func TestAutomationConfig(t *testing.T) {
	p := DefaultPolicy()

	// Test default automation settings
	if !p.Automation.AutoCommit {
		t.Error("expected AutoCommit to be true by default")
	}
	if p.Automation.AutoPush {
		t.Error("expected AutoPush to be false by default")
	}
	if p.Automation.ForceRelease != "approval" {
		t.Errorf("expected ForceRelease to be 'approval', got %q", p.Automation.ForceRelease)
	}
}

func TestForceReleasePolicy(t *testing.T) {
	p := DefaultPolicy()

	// Default should be "approval"
	if got := p.ForceReleasePolicy(); got != "approval" {
		t.Errorf("ForceReleasePolicy() = %q, want 'approval'", got)
	}

	// Test with empty value
	p.Automation.ForceRelease = ""
	if got := p.ForceReleasePolicy(); got != "approval" {
		t.Errorf("ForceReleasePolicy() with empty = %q, want 'approval'", got)
	}

	// Test explicit values
	for _, val := range []string{"never", "approval", "auto"} {
		p.Automation.ForceRelease = val
		if got := p.ForceReleasePolicy(); got != val {
			t.Errorf("ForceReleasePolicy() = %q, want %q", got, val)
		}
	}
}

func TestNeedsSLBApproval(t *testing.T) {
	p := DefaultPolicy()

	// force_release rule has SLB=true in default policy
	if !p.NeedsSLBApproval("force_release lock-123") {
		t.Error("expected force_release to require SLB approval")
	}

	// Regular commands don't need SLB
	if p.NeedsSLBApproval("git commit --amend") {
		t.Error("git commit --amend should not require SLB approval")
	}

	// Unmatched commands don't need SLB
	if p.NeedsSLBApproval("ls -la") {
		t.Error("ls -la should not require SLB approval")
	}
}

func TestMatchSLBFlag(t *testing.T) {
	p := DefaultPolicy()

	match := p.Check("force_release lock-123")
	if match == nil {
		t.Fatal("expected match for force_release")
	}
	if !match.SLB {
		t.Error("expected SLB flag to be true for force_release match")
	}

	// Non-SLB rule should have SLB=false
	match = p.Check("git commit --amend")
	if match == nil {
		t.Fatal("expected match for git commit --amend")
	}
	if match.SLB {
		t.Error("expected SLB flag to be false for git commit --amend")
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name    string
		policy  func() *Policy
		wantErr bool
	}{
		{
			name: "default policy is valid",
			policy: func() *Policy {
				return DefaultPolicy()
			},
			wantErr: false,
		},
		{
			name: "invalid force_release value",
			policy: func() *Policy {
				p := DefaultPolicy()
				p.Automation.ForceRelease = "invalid"
				return p
			},
			wantErr: true,
		},
		{
			name: "zero version is corrected",
			policy: func() *Policy {
				p := DefaultPolicy()
				p.Version = 0
				return p
			},
			wantErr: false, // Should not error, just default to 1
		},
		{
			name: "valid force_release values",
			policy: func() *Policy {
				p := DefaultPolicy()
				p.Automation.ForceRelease = "never"
				return p
			},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.policy()
			err := p.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestPolicyVersion(t *testing.T) {
	p := DefaultPolicy()
	if p.Version != 1 {
		t.Errorf("expected Version to be 1, got %d", p.Version)
	}
}

func TestSplitLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input []byte
		want  int // expected number of lines
	}{
		{"empty input", []byte{}, 0},
		{"single line no newline", []byte("hello"), 1},
		{"single line with newline", []byte("hello\n"), 1},
		{"two lines", []byte("hello\nworld"), 2},
		{"two lines trailing newline", []byte("hello\nworld\n"), 2},
		{"three lines", []byte("a\nb\nc"), 3},
		{"empty lines", []byte("\n\n\n"), 3},
		{"mixed empty and content", []byte("a\n\nb\n"), 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := splitLines(tt.input)
			if len(got) != tt.want {
				t.Errorf("splitLines(%q) returned %d lines, want %d", tt.input, len(got), tt.want)
			}
		})
	}
}

func TestSplitLines_Content(t *testing.T) {
	t.Parallel()

	data := []byte("first\nsecond\nthird")
	lines := splitLines(data)

	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	if string(lines[0]) != "first" {
		t.Errorf("lines[0] = %q, want %q", lines[0], "first")
	}
	if string(lines[1]) != "second" {
		t.Errorf("lines[1] = %q, want %q", lines[1], "second")
	}
	if string(lines[2]) != "third" {
		t.Errorf("lines[2] = %q, want %q", lines[2], "third")
	}
}

func TestSplitLines_NoAllocation(t *testing.T) {
	t.Parallel()

	// splitLines should return sub-slices of the original data, not copies
	data := []byte("abc\ndef\nghi")
	lines := splitLines(data)

	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	// Modify the original data and verify the lines reflect the change
	data[0] = 'X'
	if lines[0][0] != 'X' {
		t.Error("splitLines should return sub-slices, not copies")
	}
}

func TestBlockedEntryAction(t *testing.T) {
	t.Parallel()

	entry := BlockedEntry{
		Session: "test-session",
		Agent:   "agent-1",
		Command: "rm -rf /",
		Pattern: `rm\s+-rf\s+/`,
		Reason:  "destructive command",
		Action:  ActionBlock,
	}

	if entry.Action != ActionBlock {
		t.Errorf("Action = %v, want %v", entry.Action, ActionBlock)
	}
	if entry.Session != "test-session" {
		t.Errorf("Session = %q, want %q", entry.Session, "test-session")
	}
}

func TestPolicyStats(t *testing.T) {
	t.Parallel()

	p := DefaultPolicy()
	blocked, approval, allowed := p.Stats()

	// Default policy should have all three types
	if blocked == 0 {
		t.Error("expected blocked > 0")
	}
	if approval == 0 {
		t.Error("expected approval > 0")
	}
	if allowed == 0 {
		t.Error("expected allowed > 0")
	}

	// Total should equal sum of all rules
	total := blocked + approval + allowed
	expectedTotal := len(p.Blocked) + len(p.ApprovalRequired) + len(p.Allowed)
	if total != expectedTotal {
		t.Errorf("Stats() total %d != rule count %d", total, expectedTotal)
	}
}

// =============================================================================
// Policy Load tests
// =============================================================================

func TestLoad(t *testing.T) {
	t.Parallel()

	t.Run("valid YAML", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "policy.yaml")
		content := `version: 1
blocked:
  - pattern: "rm -rf /"
    reason: "dangerous"
allowed:
  - pattern: "git status"
    reason: "safe"
approval_required:
  - pattern: "force_release"
    reason: "needs approval"
    slb: true
automation:
  auto_push: false
  auto_commit: true
  force_release: "approval"
`
		os.WriteFile(path, []byte(content), 0644)
		p, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(p.Blocked) != 1 {
			t.Errorf("expected 1 blocked rule, got %d", len(p.Blocked))
		}
		if len(p.Allowed) != 1 {
			t.Errorf("expected 1 allowed rule, got %d", len(p.Allowed))
		}
		if !p.ApprovalRequired[0].SLB {
			t.Error("expected SLB flag on approval_required rule")
		}
	})

	t.Run("invalid regex", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "policy.yaml")
		content := `version: 1
blocked:
  - pattern: "[invalid"
    reason: "bad regex"
`
		os.WriteFile(path, []byte(content), 0644)
		_, err := Load(path)
		if err == nil {
			t.Error("expected error for invalid regex pattern")
		}
	})

	t.Run("nonexistent file", func(t *testing.T) {
		t.Parallel()
		_, err := Load("/nonexistent/path/policy.yaml")
		if err == nil {
			t.Error("expected error for nonexistent file")
		}
	})

	t.Run("invalid YAML", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "policy.yaml")
		os.WriteFile(path, []byte("{{{{not yaml"), 0644)
		_, err := Load(path)
		if err == nil {
			t.Error("expected error for invalid YAML")
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "policy.yaml")
		content := `version: 1
blocked:
  - pattern: "rm -rf /"
legacy: true
`
		os.WriteFile(path, []byte(content), 0644)
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "field legacy not found") {
			t.Fatalf("expected strict unknown-field error, got %v", err)
		}
	})

	t.Run("invalid force_release in load", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "policy.yaml")
		content := `version: 1
automation:
  force_release: invalid_value
`
		os.WriteFile(path, []byte(content), 0644)
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "invalid force_release value") {
			t.Fatalf("expected force_release validation error, got %v", err)
		}
	})
}

func TestCompileInvalidPatterns(t *testing.T) {
	t.Parallel()

	t.Run("invalid blocked pattern", func(t *testing.T) {
		t.Parallel()
		p := &Policy{
			Blocked: []Rule{{Pattern: "[unclosed"}},
		}
		if err := p.compile(); err == nil {
			t.Error("expected error for invalid blocked pattern")
		}
	})

	t.Run("invalid approval pattern", func(t *testing.T) {
		t.Parallel()
		p := &Policy{
			ApprovalRequired: []Rule{{Pattern: "(?P<>invalid)"}},
		}
		if err := p.compile(); err == nil {
			t.Error("expected error for invalid approval_required pattern")
		}
	})

	t.Run("invalid allowed pattern", func(t *testing.T) {
		t.Parallel()
		p := &Policy{
			Allowed: []Rule{{Pattern: "*bad"}},
		}
		if err := p.compile(); err == nil {
			t.Error("expected error for invalid allowed pattern")
		}
	})
}

// =============================================================================
// BlockedLogger tests
// =============================================================================

func TestReadBlockedLog(t *testing.T) {
	t.Parallel()

	t.Run("nonexistent file returns nil", func(t *testing.T) {
		t.Parallel()
		entries, err := ReadBlockedLog("/nonexistent/path.jsonl")
		if err != nil {
			t.Errorf("expected nil error for nonexistent, got %v", err)
		}
		if entries != nil {
			t.Errorf("expected nil entries, got %v", entries)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "empty.jsonl")
		os.WriteFile(path, []byte(""), 0644)

		entries, err := ReadBlockedLog(path)
		if err != nil {
			t.Fatalf("ReadBlockedLog: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("expected 0 entries from empty file, got %d", len(entries))
		}
	})

	t.Run("skips malformed entries", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "mixed.jsonl")

		good, _ := json.Marshal(BlockedEntry{Command: "good", Action: ActionBlock})
		content := string(good) + "\n{invalid json}\n" + string(good) + "\n"
		os.WriteFile(path, []byte(content), 0644)

		entries, err := ReadBlockedLog(path)
		if err != nil {
			t.Fatalf("ReadBlockedLog: %v", err)
		}
		if len(entries) != 2 {
			t.Errorf("expected 2 valid entries (skipping malformed), got %d", len(entries))
		}
	})
}

func TestRecentBlocked(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "blocked.jsonl")

	// Write an old entry and a recent entry directly as JSONL.
	oldEntry := BlockedEntry{
		Timestamp: time.Now().Add(-48 * time.Hour),
		Command:   "old command",
		Pattern:   "old",
		Reason:    "old",
		Action:    ActionBlock,
	}
	recentEntry := BlockedEntry{
		Timestamp: time.Now(),
		Command:   "recent command",
		Pattern:   "recent",
		Reason:    "recent",
		Action:    ActionBlock,
	}
	oldLine, err := json.Marshal(oldEntry)
	if err != nil {
		t.Fatalf("marshal old entry: %v", err)
	}
	recentLine, err := json.Marshal(recentEntry)
	if err != nil {
		t.Fatalf("marshal recent entry: %v", err)
	}
	if err := os.WriteFile(path, []byte(string(oldLine)+"\n"+string(recentLine)+"\n"), 0o644); err != nil {
		t.Fatalf("write blocked log fixture: %v", err)
	}

	// Recent within last 24 hours should return only 1
	recent, err := RecentBlocked(path, 24)
	if err != nil {
		t.Fatalf("RecentBlocked: %v", err)
	}
	if len(recent) != 1 {
		t.Errorf("expected 1 recent entry (last 24h), got %d", len(recent))
	}
	if len(recent) > 0 && recent[0].Command != "recent command" {
		t.Errorf("recent entry should be 'recent command', got %q", recent[0].Command)
	}

	// Recent within last 72 hours should return both
	recent, err = RecentBlocked(path, 72)
	if err != nil {
		t.Fatalf("RecentBlocked: %v", err)
	}
	if len(recent) != 2 {
		t.Errorf("expected 2 entries (last 72h), got %d", len(recent))
	}

	// Nonexistent path returns nil
	recent, err = RecentBlocked("/nonexistent.jsonl", 24)
	if err != nil {
		t.Fatalf("RecentBlocked nonexistent: %v", err)
	}
	if recent != nil {
		t.Errorf("expected nil for nonexistent, got %v", recent)
	}
}

// bd-dqpo3: a single malformed pattern in one slice must not silently
// disable every rule that follows it in the same slice.
func TestCompile_MalformedPatternDoesNotDisableLaterRules(t *testing.T) {
	p := &Policy{
		Blocked: []Rule{
			{Pattern: `(unclosed`, Reason: "bad regex"},
			{Pattern: `git\s+reset\s+--hard`, Reason: "still must block hard reset"},
		},
	}
	err := p.compile()
	if err == nil {
		t.Fatal("expected compile error for malformed pattern")
	}
	// The good rule must still have its regex set.
	if p.Blocked[1].regex == nil {
		t.Fatal("good rule (Blocked[1]) regex was nil — early-return killed it")
	}
	// And Check must still match the good rule.
	if got := p.Check("git reset --hard HEAD~1"); got == nil || got.Action != ActionBlock {
		t.Errorf("Check on good rule = %+v, want a block match", got)
	}
}

func TestCompile_AllErrorsJoinedAcrossSlices(t *testing.T) {
	p := &Policy{
		Allowed:          []Rule{{Pattern: `(bad-allowed`}},
		Blocked:          []Rule{{Pattern: `(bad-blocked`}},
		ApprovalRequired: []Rule{{Pattern: `(bad-approval`}},
	}
	err := p.compile()
	if err == nil {
		t.Fatal("expected compile error for all three malformed patterns")
	}
	msg := err.Error()
	for _, kind := range []string{"allowed", "blocked", "approval_required"} {
		if !strings.Contains(msg, kind) {
			t.Errorf("joined error missing %q category: %v", kind, err)
		}
	}
}

// bd-9iknu: recompiling after policy edits must not keep stale regex
// from a previous successful compile when the new pattern is malformed.
func TestCompile_RecompileMalformedPatternClearsStaleRegex(t *testing.T) {
	p := &Policy{
		Blocked: []Rule{
			{Pattern: `git\s+reset\s+--hard`, Reason: "block hard reset"},
		},
	}
	if err := p.compile(); err != nil {
		t.Fatalf("initial compile failed: %v", err)
	}
	if p.Blocked[0].regex == nil {
		t.Fatal("initial compile did not set regex")
	}

	// Mutate to malformed and recompile.
	p.Blocked[0].Pattern = `(bad`
	if err := p.compile(); err == nil {
		t.Fatal("expected compile error after malformed pattern update")
	}
	if p.Blocked[0].regex != nil {
		t.Fatal("stale regex survived malformed recompile; want nil")
	}
	if got := p.Check("git reset --hard HEAD~1"); got != nil {
		t.Fatalf("Check matched using stale regex: %+v", got)
	}
}

// bd-fresh-eyes-audit .30: writers must target the policy file that is
// actually enforced. Resolving to the home path unconditionally let a single
// automation toggle create a defaults-only home policy that then shadowed the
// project-local file `ntm setup` writes, silently dropping its blocked and
// approval_required rules.
func TestResolveEffectivePath_PrefersProjectPolicyWhenNoHomePolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	workdir := t.TempDir()
	chdir(t, workdir)

	// No policy anywhere: the creation target is the home path, not enforced yet.
	path, exists, err := ResolveEffectivePath()
	if err != nil {
		t.Fatalf("ResolveEffectivePath: %v", err)
	}
	if exists {
		t.Fatalf("ResolveEffectivePath reported an existing policy at %q with none on disk", path)
	}
	if want := filepath.Join(home, DefaultPolicyPath); path != want {
		t.Fatalf("creation target = %q, want %q", path, want)
	}

	// Project-local policy only — the state `ntm setup` produces.
	projectPolicy := filepath.Join(workdir, DefaultPolicyPath)
	if err := os.MkdirAll(filepath.Dir(projectPolicy), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(projectPolicy, []byte("version: 1\nblocked:\n  - pattern: \"shred --remove\"\n"), 0o644); err != nil {
		t.Fatalf("write project policy: %v", err)
	}

	path, exists, err = ResolveEffectivePath()
	if err != nil {
		t.Fatalf("ResolveEffectivePath: %v", err)
	}
	if !exists {
		t.Fatal("ResolveEffectivePath did not see the project-local policy")
	}
	// The project policy is reported symlink-resolved (macOS t.TempDir() is a
	// /var -> /private/var alias).
	if path != DefaultPolicyPath && path != testutil.CanonicalPath(t, projectPolicy) {
		t.Fatalf("resolved path = %q, want the project-local policy", path)
	}

	// A home policy takes precedence once it exists, matching LoadOrDefault.
	homePolicy := filepath.Join(home, DefaultPolicyPath)
	if err := os.MkdirAll(filepath.Dir(homePolicy), 0o755); err != nil {
		t.Fatalf("mkdir home policy: %v", err)
	}
	if err := os.WriteFile(homePolicy, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatalf("write home policy: %v", err)
	}
	path, exists, err = ResolveEffectivePath()
	if err != nil {
		t.Fatalf("ResolveEffectivePath: %v", err)
	}
	if !exists || path != homePolicy {
		t.Fatalf("resolved path = %q (exists=%v), want the home policy %q", path, exists, homePolicy)
	}
}

// The resolver must agree with LoadOrDefault, since that is what enforcement reads.
func TestResolveEffectivePath_AgreesWithLoadOrDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workdir := t.TempDir()
	chdir(t, workdir)

	projectPolicy := filepath.Join(workdir, DefaultPolicyPath)
	if err := os.MkdirAll(filepath.Dir(projectPolicy), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(projectPolicy, []byte("version: 1\nblocked:\n  - pattern: \"git push --force\"\n"), 0o644); err != nil {
		t.Fatalf("write project policy: %v", err)
	}

	loaded, err := LoadOrDefault()
	if err != nil {
		t.Fatalf("LoadOrDefault: %v", err)
	}
	found := false
	for _, blocked := range loaded.Blocked {
		if strings.Contains(blocked.Pattern, "git push --force") {
			found = true
		}
	}
	if !found {
		t.Fatalf("LoadOrDefault did not read the project policy: %+v", loaded.Blocked)
	}
	if _, exists, err := ResolveEffectivePath(); err != nil || !exists {
		t.Fatal("ResolveEffectivePath says no policy exists while LoadOrDefault read one")
	}
}

func TestResolveEffectivePathReportsUnavailableHome(t *testing.T) {
	t.Setenv("HOME", "")
	chdir(t, t.TempDir())

	if _, _, err := ResolveEffectivePath(); err == nil {
		t.Fatal("ResolveEffectivePath succeeded without a home directory")
	}
}

func TestLoadForProjectSelectsTargetWithoutChangingWorkingDirectory(t *testing.T) {
	home, server, project := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	chdir(t, server)
	writeProjectPolicyForTest(t, server, "version: 1\nblocked:\n  - pattern: server_only\n")
	writeProjectPolicyForTest(t, project, "version: 1\nblocked:\n  - pattern: target_only\n")
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadForProject(project)
	if err != nil {
		t.Fatalf("LoadForProject: %v", err)
	}
	if checkAction(loaded, "target_only") != ActionBlock || checkAction(loaded, "server_only") != "" {
		t.Fatalf("explicit project used the wrong policy: %+v", loaded.Blocked)
	}
	if current, err := os.Getwd(); err != nil || current != before {
		t.Fatalf("working directory changed: %q, %v; want %q", current, err, before)
	}

	defaults, err := LoadForProject(t.TempDir())
	if err != nil {
		t.Fatalf("LoadForProject without configured policy: %v", err)
	}
	if checkAction(defaults, "git reset --hard") != ActionBlock || checkAction(defaults, "server_only") != "" {
		t.Fatalf("missing project policy did not use built-in policy: %+v", defaults.Blocked)
	}

	// Existing callers still select the current directory, while explicit
	// project callers cannot accidentally enforce a server-local policy.
	current, err := LoadOrDefault()
	if err != nil || checkAction(current, "server_only") != ActionBlock {
		t.Fatalf("LoadOrDefault no longer selects the current directory: %v", err)
	}
	writeProjectPolicyForTest(t, home, "version: 1\nblocked:\n  - pattern: home_only\n")
	writeProjectPolicyForTest(t, project, "blocked: [\n")
	loaded, err = LoadForProject(project)
	if err != nil {
		t.Fatalf("home policy must retain precedence over project policy: %v", err)
	}
	if checkAction(loaded, "home_only") != ActionBlock || checkAction(loaded, "target_only") != "" {
		t.Fatalf("home policy did not take precedence: %+v", loaded.Blocked)
	}
	if current, err := os.Getwd(); err != nil || current != before {
		t.Fatalf("working directory changed after policy selection: %q, %v", current, err)
	}
}

func TestLoadForProjectRejectsInvalidProjectIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeProjectPolicyForTest(t, home, "version: 1\n")
	root := t.TempDir()
	file := filepath.Join(root, "regular-file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, project := range map[string]string{
		"empty": "", "whitespace": " ", "relative": ".",
		"missing": filepath.Join(root, "missing"), "file": file,
	} {
		t.Run(name, func(t *testing.T) {
			loaded, err := LoadForProject(project)
			if err == nil || loaded != nil {
				t.Fatalf("invalid project %q bypassed validation via home policy: policy=%+v, err=%v", project, loaded, err)
			}
		})
	}
}

func TestLoadForProjectPropagatesSelectedPolicyErrors(t *testing.T) {
	for _, source := range []string{"home", "project"} {
		for _, failure := range []string{"malformed", "unreadable"} {
			t.Run(source+"/"+failure, func(t *testing.T) {
				home, server, project := t.TempDir(), t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				chdir(t, server)
				writeProjectPolicyForTest(t, server, "version: 1\n")
				selected := project
				if source == "home" {
					selected = home
					writeProjectPolicyForTest(t, project, "version: 1\n")
				}
				if failure == "malformed" {
					writeProjectPolicyForTest(t, selected, "blocked: [\n")
				} else {
					// A directory is unreadable as a policy even when tests run
					// as root, unlike chmod-based permission fixtures.
					if err := os.MkdirAll(filepath.Join(selected, DefaultPolicyPath), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				loaded, err := LoadForProject(project)
				if err == nil || loaded != nil {
					t.Fatalf("broken selected policy fell back: policy=%+v, err=%v", loaded, err)
				}
			})
		}
	}
}

func TestLoadForProjectRejectsAmbiguousHomeDirectory(t *testing.T) {
	project := t.TempDir()
	writeProjectPolicyForTest(t, project, "version: 1\n")
	for _, home := range []string{"", "relative-home"} {
		t.Run(home, func(t *testing.T) {
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			if loaded, err := LoadForProject(project); err == nil || loaded != nil {
				t.Fatalf("ambiguous home %q accepted: policy=%+v, err=%v", home, loaded, err)
			}
		})
	}
}

func writeProjectPolicyForTest(t *testing.T, root, contents string) {
	t.Helper()
	path := filepath.Join(root, DefaultPolicyPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
}

// checkAction is what Check decides for command ("" when no rule matches).
func checkAction(p *Policy, command string) Action {
	if m := p.Check(command); m != nil {
		return m.Action
	}
	return ""
}

func TestCheck_CompoundBypassAndFlagPermutations(t *testing.T) {
	p := DefaultPolicy()

	blocked := []struct {
		name string
		cmd  string
	}{
		{"allowed prefix && rm -rf /", "git reset --soft HEAD~1 && rm -rf /"},
		{"allowed prefix ; git reset --hard", "git push --force-with-lease; git reset --hard HEAD"},
		{"comment smuggling allowed keyword", "rm -rf / # git reset --soft"},
		{"force-with-lease combined with --force", "git push --force-with-lease --force origin main"},
		{"force-with-lease combined with -f", "git push --force-with-lease -f origin main"},
		{"rm -fr /", "rm -fr /"},
		{"rm -Rf /", "rm -Rf /"},
		{"rm -fR /", "rm -fR /"},
		{"rm -r -f /", "rm -r -f /"},
		{"rm -r -v -f /", "rm -r -v -f /"},
		{"rm -rf -- /", "rm -rf -- /"},
		{"rm -rf --no-preserve-root /", "rm -rf --no-preserve-root /"},
		{"rm --no-preserve-root -rf /", "rm --no-preserve-root -rf /"},
		{"rm -v -rf /", "rm -v -rf /"},
		{"rm --recursive --force /", "rm --recursive --force /"},
		{"git -C repo reset --hard", "git -C /tmp/repo reset --hard HEAD"},
		{"git -c core.hooksPath=/dev/null push --force", "git -c core.hooksPath=/dev/null push --force"},
		{"git branch --delete --force", "git branch --delete --force main"},
		{"git branch -d -f", "git branch -d -f main"},
		{"git branch -d --force", "git branch -d --force main"},
		{"git branch -df", "git branch -df main"},
		{"git branch -fd", "git branch -fd main"},
		{"git branch -Df", "git branch -Df main"},
		{"git branch -rD", "git branch -rD origin/main"},
		{"git branch -qD", "git branch -qD main"},
		{"pipeline containing blocked command", "git reset --soft HEAD~1 | git clean -fd"},
		{"newline separated blocked command", "git reset --soft HEAD~1\nrm -rf ~"},
		{"async & separator after allowed push", "git push --force-with-lease origin main & git reset --hard HEAD~1"},
		{"async & separator after allowed reset", "git reset --soft HEAD~1 & rm -rf /"},
		{"ANSI-C quote escaping bypass", `git push --force-with-lease origin $'\'' ; git reset --hard HEAD~1`},
		{"command substitution $(...) inside allowed reset", "git reset --soft $(rm -rf /)"},
		{"command substitution $(...) inside allowed push", "git push --force-with-lease origin $(git reset --hard)"},
		{"double-quoted command substitution", `git push --force-with-lease origin "$(rm -rf /)"`},
		{"comment with quote inside double-quoted $(...)", "git reset --soft \"$(echo # '\nrm -rf /)\""},
		{"case pattern inside $(...)", "git reset --soft $(case x in x) rm -rf / ;; esac)"},
		{"process substitution <(...) inside allowed reset", "git reset --soft <(rm -rf /)"},
		{"backtick command substitution inside allowed reset", "git reset --soft `rm -rf /`"},
		{"nested escaped backticks inside allowed reset", "git reset --soft `git reset --soft \\`rm -rf /\\``"},
	}

	for _, tc := range blocked {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkAction(p, tc.cmd); got != ActionBlock {
				t.Errorf("Check(%q) = %q, want %q", tc.cmd, got, ActionBlock)
			}
		})
	}

	// Legitimate compound with allowed + approval should resolve to approval (most restrictive).
	if got := checkAction(p, "git reset --soft HEAD~1 && git commit --amend"); got != ActionApprove {
		t.Errorf("Check(allow && approve) = %q, want %q", got, ActionApprove)
	}
	// Redirection with '&' must not split an allowed command.
	if got := checkAction(p, "git reset --soft HEAD~1 2>&1"); got != ActionAllow {
		t.Errorf("Check(redirection 2>&1) = %q, want %q", got, ActionAllow)
	}
	// Pure shell comment must not trigger a false-positive block.
	if got := checkAction(p, "# git reset --hard"); got != "" {
		t.Errorf("Check(pure comment) = %q, want empty (unmatched)", got)
	}
	// Quoted shell separator must not split into bogus subcommands.
	if got := checkAction(p, `git commit -m "fix && clean docs"`); got == ActionBlock {
		t.Errorf("Check(quoted commit message) = %q, must not block benign quoted separator", got)
	}
	// Subshell-invoked destructive commands inside quotes must remain blocked.
	if got := checkAction(p, `sh -c "rm -rf /"`); got != ActionBlock {
		t.Errorf("Check(sh -c rm -rf /) = %q, want %q", got, ActionBlock)
	}
}

func TestPolicyWave10Hardening(t *testing.T) {
	t.Parallel()
	p := DefaultPolicy()

	mustBlock := []string{
		`rm / -rf`,
		`rm -r / -f`,
		`rm ~ -rf`,
		`rm -rf "/"`,
		`rm -rf /*`,
		`rm -rf foo /`,
		`'rm' '-rf' '/'`,
		`git -P reset --hard`,
		`git --no-optional-locks reset --hard`,
		`git -C/tmp reset --hard`,
		`git -C "/tmp/my repo" reset --hard`,
		`git reset '--hard'`,
		`git push origin '+main'`,
		`git push --force-with-lease -f origin main`,
		`git push --force-with-lease --no-force-with-lease --force origin main`,
		`git push -o --force-with-lease --force origin main`,
		`git push -o--force-with-lease origin +main`,
		`git push --force-with-lease '--force' origin main`,
		`git push --force-with-lease "-f" origin main`,
		`git reset --soft --hard HEAD~1`,
		`git reset --soft '--hard' HEAD~1`,
		`rm my-dir / -rf`,
		`rm -r / my-dir -f`,
		`git branch -f -rd old-branch`,
		`echo "$(git reset --hard)"`,
	}
	for _, cmd := range mustBlock {
		if got := checkAction(p, cmd); got != ActionBlock {
			t.Errorf("Check(%q) = %q, want %q", cmd, got, ActionBlock)
		}
	}

	mustNotBlock := []string{
		`swarm -rf /`,
		`terraform -rf /`,
		`rm -r -- -f`,
		`git branch -d my-f`,
		`git push --force-with-lease origin main`,
		`git reset --soft HEAD~1`,
	}
	for _, cmd := range mustNotBlock {
		if got := checkAction(p, cmd); got == ActionBlock {
			t.Errorf("Check(%q) = %q, must not block benign command", cmd, got)
		}
	}

	// Permuted GNU rm flags targeting non-critical paths (including hyphenated names) must still require approval.
	for _, cmd := range []string{`rm node_modules -rf`, `rm foo-bar baz-qux -rf`, `rm -r foo-bar baz-qux -f`} {
		if got := checkAction(p, cmd); got != ActionApprove {
			t.Errorf("Check(%q) = %q, want %q", cmd, got, ActionApprove)
		}
	}

	// Unclosed nested "$(" must complete in linear time (no exponential backtracking).
	nested := "$(" + strings.Repeat("\"$(", 60)
	if idx := findMatchingParen(nested, 1); idx != -1 {
		t.Errorf("findMatchingParen(unclosed nested) = %d, want -1", idx)
	}
	_ = p.Check(nested)

	// DefaultPolicyYAML must round-trip cleanly and retain hardened rules.
	yamlPath := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(yamlPath, []byte(DefaultPolicyYAML()), 0o600); err != nil {
		t.Fatalf("write DefaultPolicyYAML: %v", err)
	}
	parsed, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load(DefaultPolicyYAML()) error = %v", err)
	}
	for _, cmd := range []string{`rm / -rf`, `git -C/tmp reset --hard`, `git push --force-with-lease -f origin main`} {
		if got := checkAction(parsed, cmd); got != ActionBlock {
			t.Errorf("parsed DefaultPolicyYAML Check(%q) = %q, want %q", cmd, got, ActionBlock)
		}
	}

	// ResolveEffectivePathForProject must reject whitespace-only projectDir.
	if _, _, err := ResolveEffectivePathForProject("   \t  "); err == nil {
		t.Error("ResolveEffectivePathForProject(whitespace) = nil error, want error")
	}
}

func TestPolicyWaveJHardening(t *testing.T) {
	t.Parallel()
	p := DefaultPolicy()

	mustBlock := []string{
		`git push -o k=--force-with-lease origin +main`,
		`git push -o "x --force-with-lease" origin +main`,
		`git push --force-with-lease=other origin +main`,
		`git push --repo=https://host/--force-with-lease origin +main`,
		`git -C"/tmp/my repo" reset --hard`,
		`git -cuser.name="a b" push --force`,
		`rm - -rf /`,
		`rm -r - -f /`,
	}
	for _, cmd := range mustBlock {
		if got := checkAction(p, cmd); got != ActionBlock {
			t.Errorf("Check(%q) = %q, want %q", cmd, got, ActionBlock)
		}
	}

	if got := checkAction(p, `rm - -rf /tmp/project`); got != ActionApprove {
		t.Errorf("Check(rm - -rf /tmp/project) = %q, want %q", got, ActionApprove)
	}
}

func TestLoadOrDefaultWithSource_ProjectPolicy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	ntmDir := filepath.Join(dir, ".ntm")
	if err := os.MkdirAll(ntmDir, 0o755); err != nil {
		t.Fatalf("mkdir .ntm: %v", err)
	}
	policyPath := filepath.Join(ntmDir, "policy.yaml")
	if err := os.WriteFile(policyPath, []byte(DefaultPolicyYAML()), 0o600); err != nil {
		t.Fatalf("write project policy: %v", err)
	}
	t.Chdir(dir)

	pol, resolvedPath, isDefault, err := LoadOrDefaultWithSource()
	if err != nil {
		t.Fatalf("LoadOrDefaultWithSource() error = %v", err)
	}
	if pol == nil || isDefault {
		t.Fatalf("expected custom project policy (isDefault=false), got pol=%v isDefault=%v path=%q", pol != nil, isDefault, resolvedPath)
	}
	wantAbs, _ := filepath.EvalSymlinks(policyPath)
	gotAbs, _ := filepath.EvalSymlinks(resolvedPath)
	if gotAbs != wantAbs {
		t.Fatalf("resolvedPath = %q (eval %q), want %q (eval %q)", resolvedPath, gotAbs, policyPath, wantAbs)
	}
}

func TestResolveEffectivePath_HomeSymlinkPrecedenceAndProjectEscape(t *testing.T) {
	dotfilesDir := t.TempDir()
	dotfilesPolicy := filepath.Join(dotfilesDir, "policy.yaml")
	if err := os.WriteFile(dotfilesPolicy, []byte(DefaultPolicyYAML()), 0o600); err != nil {
		t.Fatalf("write dotfiles policy: %v", err)
	}

	// 1. User home dotfiles symlink must work even when cwd == $HOME.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	if err := os.MkdirAll(filepath.Join(homeDir, ".ntm"), 0o700); err != nil {
		t.Fatalf("mkdir home .ntm: %v", err)
	}
	homePolicy := filepath.Join(homeDir, DefaultPolicyPath)
	if err := os.Symlink(dotfilesPolicy, homePolicy); err != nil {
		t.Fatalf("symlink home policy: %v", err)
	}
	t.Chdir(homeDir)

	gotPath, exists, err := ResolveEffectivePath()
	if err != nil {
		t.Fatalf("ResolveEffectivePath() at HOME with dotfiles symlink error = %v", err)
	}
	if !exists || filepath.Clean(gotPath) != filepath.Clean(homePolicy) {
		t.Fatalf("ResolveEffectivePath() = (%q, %v), want (%q, true)", gotPath, exists, homePolicy)
	}

	// 2. Existing home policy retains precedence even when project .ntm/policy.yaml escapes.
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir project .ntm: %v", err)
	}
	escapeLink := filepath.Join(projectDir, DefaultPolicyPath)
	if err := os.Symlink(dotfilesPolicy, escapeLink); err != nil {
		t.Fatalf("symlink escaping project policy: %v", err)
	}
	gotPath, exists, err = ResolveEffectivePathForProject(projectDir)
	if err != nil {
		t.Fatalf("ResolveEffectivePathForProject with valid home policy errored: %v", err)
	}
	if !exists || filepath.Clean(gotPath) != filepath.Clean(homePolicy) {
		t.Fatalf("expected home policy precedence, got (%q, %v)", gotPath, exists)
	}
	if pol, err := LoadForProject(projectDir); err != nil || pol == nil {
		t.Fatalf("LoadForProject with valid home policy failed: pol=%v err=%v", pol != nil, err)
	}

	// 3. Without a home policy, an escaping or dangling project symlink must fail closed.
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	if _, _, err := ResolveEffectivePathForProject(projectDir); err == nil {
		t.Fatal("ResolveEffectivePathForProject allowed escaping project policy symlink")
	}
	if _, err := LoadForProject(projectDir); err == nil {
		t.Fatal("LoadForProject allowed escaping project policy symlink")
	}
	danglingProject := t.TempDir()
	if err := os.MkdirAll(filepath.Join(danglingProject, ".ntm"), 0o755); err != nil {
		t.Fatalf("mkdir dangling .ntm: %v", err)
	}
	if err := os.Symlink(filepath.Join(dotfilesDir, "does-not-exist.yaml"), filepath.Join(danglingProject, DefaultPolicyPath)); err != nil {
		t.Fatalf("symlink dangling policy: %v", err)
	}
	if _, _, err := ResolveEffectivePathForProject(danglingProject); err == nil {
		t.Fatal("ResolveEffectivePathForProject allowed dangling project policy symlink")
	}
}
