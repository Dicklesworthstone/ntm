package agentmail

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The contract must match the mcp-agent-mail Rust reference implementation in
// `crates/mcp-agent-mail-core/src/pane_identity.rs`. These tests lock down
// the canonical format so any future divergence fails loudly.

func TestCanonicalIdentityPathMatchesRustReference(t *testing.T) {
	// Force the config base dir. os.UserConfigDir honours XDG_CONFIG_HOME on
	// Linux but derives from $HOME on macOS ($HOME/Library/Application Support),
	// so we set both and resolve the expected base via os.UserConfigDir to
	// stay portable. Cannot use t.Parallel() alongside t.Setenv.
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}

	projectKey := "/data/projects/backend"
	paneID := "%3"

	got := CanonicalIdentityPath(projectKey, paneID)

	// Compute expected sha1[:12] independently to catch any drift.
	h := sha1.Sum([]byte(projectKey))
	expectedHash := hex.EncodeToString(h[:])[:12]
	expected := filepath.Join(base, "agent-mail", "identity", expectedHash, "3")

	if got != expected {
		t.Fatalf("canonical path mismatch:\n got: %s\nwant: %s", got, expected)
	}
}

func TestCanonicalIdentityPathCompositePaneKey(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	got := CanonicalIdentityPath("/p", "main:0:2")
	if !strings.HasSuffix(got, "/main-0-2") {
		t.Fatalf("expected composite pane key %q to become 'main-0-2', got: %s", "main:0:2", got)
	}
}

func TestSanitizePaneID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{"%0", "0"},
		{"%123", "123"},
		{"42", "42"},
		{"%foo/bar", "foo_bar"},
		{"", "unknown"},
		{"%", "unknown"},
		{"main:0:2", "main-0-2"},
		{"my_session:1:0", "my_session-1-0"},
	}
	for _, c := range cases {
		if got := sanitizePaneID(c.in); got != c.want {
			t.Errorf("sanitizePaneID(%q) = %q; want %q", c.in, got, c.want)
		}
	}
}

func TestWriteIdentityAtomicRoundtrip(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectKey := "/a/b/c"
	paneID := "%42"
	path, err := WriteIdentity(projectKey, paneID, "BlueLake  \n")
	if err != nil {
		t.Fatalf("WriteIdentity: %v", err)
	}
	// File must exist and contain the trimmed name plus a trailing newline.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "BlueLake\n" {
		t.Fatalf("unexpected content: %q", string(data))
	}

	name, foundPath := ResolveIdentity(projectKey, paneID)
	if name != "BlueLake" {
		t.Fatalf("expected BlueLake, got %q (path=%s)", name, foundPath)
	}
	if foundPath != path {
		t.Fatalf("expected ResolveIdentity to return canonical path %s, got %s", path, foundPath)
	}
}

func TestWriteIdentityRejectsEmptyName(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	if _, err := WriteIdentity("/p", "%0", "   "); err == nil {
		t.Fatal("expected error for empty/whitespace agent name")
	}
}

func TestResolveIdentityIgnoresCanonicalSymlink(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectKey := "/symlink/read"
	paneID := "%11"
	path := CanonicalIdentityPath(projectKey, paneID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir identity dir: %v", err)
	}
	outsidePath := filepath.Join(t.TempDir(), "outside-identity")
	if err := os.WriteFile(outsidePath, []byte("SpoofedName\n"), 0o600); err != nil {
		t.Fatalf("write outside identity: %v", err)
	}
	if err := os.Symlink(outsidePath, path); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	name, foundPath := ResolveIdentity(projectKey, paneID)
	if name != "" || foundPath != "" {
		t.Fatalf("expected symlinked identity to be ignored, got name=%q path=%q", name, foundPath)
	}
}

func TestWriteLegacyCompatIdentityDoesNotOverwriteSymlinkTarget(t *testing.T) {
	legacyPath := filepath.Join(t.TempDir(), "agent-mail-name.test.legacy-symlink")

	outsidePath := filepath.Join(t.TempDir(), "outside-identity")
	outsideContent := []byte("OutsideName\n")
	if err := os.WriteFile(outsidePath, outsideContent, 0o600); err != nil {
		t.Fatalf("write outside identity: %v", err)
	}
	if err := os.Symlink(outsidePath, legacyPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	writtenPath := writeLegacyCompatIdentityAtPath(legacyPath, "BlueLake")
	if writtenPath != legacyPath {
		t.Fatalf("legacy path = %q, want %q", writtenPath, legacyPath)
	}
	outside, err := os.ReadFile(outsidePath)
	if err != nil {
		t.Fatalf("read outside identity: %v", err)
	}
	if string(outside) != string(outsideContent) {
		t.Fatalf("outside identity was overwritten: got %q, want %q", string(outside), string(outsideContent))
	}
	info, err := os.Lstat(legacyPath)
	if err != nil {
		t.Fatalf("lstat legacy identity: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("legacy identity path is still a symlink")
	}
	data, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("read legacy identity: %v", err)
	}
	if string(data) != "BlueLake\n" {
		t.Fatalf("legacy identity content = %q, want %q", string(data), "BlueLake\n")
	}
}

func TestResolveIdentityLegacyPathsInPriorityOrder(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	projectKey := "/test/proj"
	paneID := "%9"

	// Write the OLD NTM sha256/state-dir file that ntm <=1.13 used. This
	// must be read correctly so upgraders do not lose their state.
	oldPath := oldNtmStatePath(projectKey, paneID)
	if err := os.MkdirAll(filepath.Dir(oldPath), 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.WriteFile(oldPath, []byte("LegacyName\n"), 0o600); err != nil {
		t.Fatalf("write legacy: %v", err)
	}

	name, foundPath := ResolveIdentity(projectKey, paneID)
	if name != "LegacyName" {
		t.Fatalf("expected legacy name LegacyName, got %q (path=%s)", name, foundPath)
	}
	if foundPath != oldPath {
		t.Fatalf("expected legacy state path %s, got %s", oldPath, foundPath)
	}
}

func TestResolveIdentityReturnsEmptyWhenMissing(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	name, path := ResolveIdentity("/nowhere", "%0")
	if name != "" || path != "" {
		t.Fatalf("expected empty result, got name=%q path=%q", name, path)
	}
}

// Guarantees #107 regression: ntm-written identities must be discoverable at
// the exact path the mcp-agent-mail Rust reference computes. We recompute
// the reference path independently (sha1[:12] of project_key under
// `~/.config/agent-mail/identity/<hash>/<sanitized>`) and assert byte
// equality with CanonicalIdentityPath. If this ever drifts — e.g. someone
// swaps sha1 for sha256, or adds a `.` before the pane id — this test
// fails loudly.
func TestRustContractCompatibility(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}

	type vec struct {
		projectKey string
		paneID     string
		want       string
	}
	cases := []vec{
		{"/project/alpha", "%0", "0"},
		{"/project/beta", "%42", "42"},
		{"/project/gamma", "main:0:2", "main-0-2"},
	}

	for _, c := range cases {
		got := CanonicalIdentityPath(c.projectKey, c.paneID)
		h := sha1.Sum([]byte(c.projectKey))
		expectedHash := hex.EncodeToString(h[:])[:12]
		expected := filepath.Join(base, "agent-mail", "identity", expectedHash, c.want)
		if got != expected {
			t.Fatalf("Rust contract drift for (%q, %q):\n got: %s\nwant: %s",
				c.projectKey, c.paneID, got, expected)
		}

		// Round-trip: the name we write must be readable by ResolveIdentity
		// at the same path.
		agentName := fmt.Sprintf("agent-%s", c.want)
		if _, err := WriteIdentity(c.projectKey, c.paneID, agentName); err != nil {
			t.Fatalf("WriteIdentity: %v", err)
		}
		resolved, path := ResolveIdentity(c.projectKey, c.paneID)
		if resolved != agentName {
			t.Fatalf("resolve mismatch: got %q want %q", resolved, agentName)
		}
		if path != expected {
			t.Fatalf("resolve path mismatch: got %q want %q", path, expected)
		}
	}
}

// The current mcp-agent-mail reference implementation stores a structured
// PaneIdentityRecord JSON object in the canonical identity file (its GH#252
// binding-liveness work); older writers stored a bare name. Resolving must
// decode the structured form to its "name" field — returning the raw blob
// made an entire JSON object the Beads assignee and Agent Mail actor for the
// pane (PR #275 finding 5).
func TestResolveIdentity_StructuredPaneBindingDecodesToName(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectKey := "/structured/binding"
	paneID := "%25"
	path := CanonicalIdentityPath(projectKey, paneID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir identity dir: %v", err)
	}
	record := `{"name":"BlueLake","session_name":"proj","pane_id":"%25","pane_pid":4242,` +
		`"socket_path":"/tmp/tmux-1000/default","written_at":"2026-08-30T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(record+"\n"), 0o600); err != nil {
		t.Fatalf("write structured identity: %v", err)
	}

	name, foundPath := ResolveIdentity(projectKey, paneID)
	if name != "BlueLake" {
		t.Fatalf("ResolveIdentity name = %q, want BlueLake (a raw JSON blob must never be an identity)", name)
	}
	if foundPath != path {
		t.Fatalf("ResolveIdentity path = %q, want %q", foundPath, path)
	}
}

// Malformed or name-less JSON must fail closed: falling through to "use the
// raw contents" would resurrect the JSON-blob-as-assignee bug for exactly the
// files most likely to be corrupt.
func TestResolveIdentity_MalformedOrNamelessJSONFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"truncated object", `{"name":"Blue`},
		{"object without name", `{"pane_id":"%25"}`},
		{"object with empty name", `{"name":"   "}`},
		{"array", `["BlueLake"]`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", tmp)
			t.Setenv("HOME", tmp)

			projectKey := fmt.Sprintf("/malformed/binding/%d", i)
			paneID := "%26"
			path := CanonicalIdentityPath(projectKey, paneID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatalf("mkdir identity dir: %v", err)
			}
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write identity: %v", err)
			}
			if name, foundPath := ResolveIdentity(projectKey, paneID); name != "" || foundPath != "" {
				t.Fatalf("ResolveIdentity = (%q, %q), want no identity for %s", name, foundPath, tc.name)
			}
		})
	}
}

// Plain-text legacy identities must keep resolving exactly as before.
func TestResolveIdentity_PlainTextStillResolves(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectKey := "/plain/legacy"
	paneID := "%27"
	path := CanonicalIdentityPath(projectKey, paneID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir identity dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("SnowyOwl\n"), 0o600); err != nil {
		t.Fatalf("write identity: %v", err)
	}
	if name, _ := ResolveIdentity(projectKey, paneID); name != "SnowyOwl" {
		t.Fatalf("ResolveIdentity = %q, want SnowyOwl", name)
	}
}

// TestBareTmuxPaneID: only %N addresses pass; composite labels, bare digits,
// and junk are refused — those are ntm-side provenance, not addresses the
// server's pane-binding contract accepts.
func TestBareTmuxPaneID(t *testing.T) {
	accepted := map[string]string{"%0": "%0", "%42": "%42", "  %7 ": "%7"}
	for in, want := range accepted {
		if got, ok := BareTmuxPaneID(in); !ok || got != want {
			t.Errorf("BareTmuxPaneID(%q) = %q,%v want %q,true", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "%", "42", "main:0:2", "%1a", "%1\r\nEvil: x"} {
		if got, ok := BareTmuxPaneID(in); ok {
			t.Errorf("BareTmuxPaneID(%q) = %q,true want refusal", in, got)
		}
	}
}

// TestPaneIdentityReceiptReadAndMirror: the server's structured generation
// receipt round-trips byte-for-byte into another project namespace, and both
// namespaces resolve to the same agent name.
func TestPaneIdentityReceiptReadAndMirror(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	raw := `{"name":"BlueLake","session_name":"proj","pane_id":"%42","pane_pid":4242,` +
		`"socket_path":"/tmp/tmux-1000/default","written_at":"2026-08-31T00:00:00Z"}`
	path := CanonicalIdentityPath("/source/project", "%42")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	receipt, name, ok := ReadPaneIdentityReceipt("/source/project", "%42")
	if !ok || name != "BlueLake" || string(receipt) != raw {
		t.Fatalf("ReadPaneIdentityReceipt = %q,%q,%v", receipt, name, ok)
	}
	if _, err := MirrorPaneIdentityReceipt("/worktree/project", "%42", receipt); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	mirrored, err := os.ReadFile(CanonicalIdentityPath("/worktree/project", "%42"))
	if err != nil || string(mirrored) != raw {
		t.Fatalf("mirrored receipt = %q err=%v, want byte-identical copy", mirrored, err)
	}
	if got, _ := ResolveIdentity("/worktree/project", "%42"); got != "BlueLake" {
		t.Fatalf("mirrored namespace resolves to %q, want BlueLake", got)
	}
}

// TestPaneIdentityReceiptRejectsPlainAndMalformed: a legacy plain-name file or
// malformed JSON is not a generation receipt.
func TestPaneIdentityReceiptRejectsPlainAndMalformed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	for name, content := range map[string]string{
		"plain":    "BlueLake\n",
		"broken":   "{not json",
		"nameless": `{"pane_id":"%42"}`,
	} {
		path := CanonicalIdentityPath("/p-"+name, "%42")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := ReadPaneIdentityReceipt("/p-"+name, "%42"); ok {
			t.Errorf("%s content was accepted as a generation receipt", name)
		}
	}
}

func TestWriteSenderTokenAtomicPermissionsAndSymlinkRefusal(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("HOME", tmp)

	projectKey := "/workspace/ntm-443"
	paneID := "%7"
	gotPath := CanonicalSenderTokenPath(projectKey, paneID)
	h := sha1.Sum([]byte(projectKey))
	wantSuffix := filepath.Join("agent-mail", "tokens", hex.EncodeToString(h[:])[:12], "7")
	if !strings.HasSuffix(gotPath, wantSuffix) {
		t.Fatalf("CanonicalSenderTokenPath = %q, want suffix %q", gotPath, wantSuffix)
	}

	// Reject empty or control-character tokens before touching disk.
	for _, bad := range []string{"", "   \n", "tok\nwith-newline", "tok\x00nul"} {
		if _, err := WriteSenderToken(projectKey, paneID, bad); err == nil {
			t.Fatalf("WriteSenderToken(%q) succeeded, want validation error", bad)
		}
	}
	if _, err := os.Stat(gotPath); !os.IsNotExist(err) {
		t.Fatalf("invalid token write created %s", gotPath)
	}

	written, err := WriteSenderToken(projectKey, paneID, "  TOK-FIRST  ")
	if err != nil {
		t.Fatalf("WriteSenderToken(first): %v", err)
	}
	if written != gotPath {
		t.Fatalf("written path = %q, want %q", written, gotPath)
	}
	info, err := os.Lstat(written)
	if err != nil {
		t.Fatalf("Lstat token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", perm)
	}
	dirInfo, err := os.Lstat(filepath.Dir(written))
	if err != nil {
		t.Fatalf("Lstat token dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("token dir perm = %o, want 0700", perm)
	}
	data, err := os.ReadFile(written)
	if err != nil || string(data) != "TOK-FIRST\n" {
		t.Fatalf("token file content = %q err=%v, want TOK-FIRST\\n", data, err)
	}

	// Atomic replacement updates the file in place with 0600 permissions.
	if _, err := WriteSenderToken(projectKey, paneID, "TOK-ROTATED"); err != nil {
		t.Fatalf("WriteSenderToken(rotated): %v", err)
	}
	data, err = os.ReadFile(written)
	if err != nil || string(data) != "TOK-ROTATED\n" {
		t.Fatalf("rotated token content = %q err=%v, want TOK-ROTATED\\n", data, err)
	}

	// Refuse symlink at the target token file without modifying its target.
	victim := filepath.Join(tmp, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPane := "%88"
	symlinkPath := CanonicalSenderTokenPath(projectKey, symlinkPane)
	if err := os.Symlink(victim, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteSenderToken(projectKey, symlinkPane, "TOK-SYMLINK"); err == nil {
		t.Fatal("WriteSenderToken overwrote symlink target, want refusal")
	}
	victimData, err := os.ReadFile(victim)
	if err != nil || string(victimData) != "original" {
		t.Fatalf("symlink victim modified: %q err=%v", victimData, err)
	}

	// Refuse symlinked token project directory.
	linkProj := "/workspace/symlink-dir"
	linkProjPath := CanonicalSenderTokenPath(linkProj, "%1")
	if err := os.Symlink(tmp, filepath.Dir(linkProjPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteSenderToken(linkProj, "%1", "TOK-DIR-SYMLINK"); err == nil {
		t.Fatal("WriteSenderToken wrote through symlinked token dir, want refusal")
	}
}
