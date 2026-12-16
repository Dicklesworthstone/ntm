// Package agentmail — pane_identity.go
//
// Canonical per-pane agent identity file contract, compatible with the
// mcp-agent-mail Rust reference implementation in
// `crates/mcp-agent-mail-core/src/pane_identity.rs`.
//
// Canonical path:
//
//	~/.config/agent-mail/identity/<sha1(project_key)[:12]>/<sanitized_pane_id>
//
// Pane IDs are sanitized the same way the reference implementation sanitizes
// them: the leading `%` is stripped; ASCII alphanumerics, `-`, and `_` are
// preserved; `:` is replaced with `-` (so composite keys like
// `main:0:2` become `main-0-2`); all other characters become `_`. An empty
// result becomes `unknown`.
//
// Reads also check a small set of legacy locations for backwards
// compatibility with identity files written by older `ntm` versions:
//
//   - Old NTM canonical (pre-issue-#107): `<XDG_STATE_HOME or ~/.local/state>/agent-mail/identity/<sha256(project)[:12]>/<raw_pane_id>`
//   - Legacy NTM tmp (sha1-hashed):       `/tmp/agent-mail-name.<sha1(project)[:12]>.<sanitized_pane_id>`
//   - Legacy NTM tmp (sha256-hashed):     `/tmp/agent-mail-name.<sha256(project)[:12]>.<raw_pane_id>`
//   - Legacy Claude Code:                 `~/.claude/agent-mail/identity.<sanitized_pane_id>`
//
// When ResolveIdentity finds an identity in a legacy location, the returned
// value is still the agent name; the caller can opt-in to a one-shot
// migration by calling WriteIdentity with the same arguments to move the
// value into the canonical path.
package agentmail

import (
	"crypto/sha1" //nolint:gosec // Not cryptographic; path namespace only.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	// identityDirName is the sub-path under the user's config dir used to
	// store per-pane identity files.
	identityDirName = "agent-mail/identity"

	// projectHashLen is the number of hex characters of the project hash to
	// use in the directory name. Matches the Rust reference implementation.
	projectHashLen = 12
)

// CanonicalIdentityPath returns the canonical identity file path for a given
// project and tmux pane. This matches the path format used by the
// mcp-agent-mail Rust `pane_identity::canonical_identity_path` helper.
func CanonicalIdentityPath(projectKey, paneID string) string {
	base := configBaseDir()
	hash := projectSha1Short(projectKey)
	sanitized := sanitizePaneID(paneID)
	return filepath.Join(base, identityDirName, hash, sanitized)
}

// CanonicalSenderTokenPath returns the private per-pane sender token file path
// for a given project and tmux pane. It mirrors CanonicalIdentityPath's
// namespace under `agent-mail/tokens` so a pane can pass `--sender-token-file`
// without reading the whole session registry or sharing other panes' secrets.
func CanonicalSenderTokenPath(projectKey, paneID string) string {
	base := configBaseDir()
	hash := projectSha1Short(projectKey)
	sanitized := sanitizePaneID(paneID)
	return filepath.Join(base, "agent-mail", "tokens", hash, sanitized)
}

// WriteSenderToken atomically writes a pane's current Agent Mail sender token
// to its private canonical token file (0700 dirs, 0600 file). Unlike identity
// files, tokens are never mirrored to /tmp and existing symlinks are refused.
func WriteSenderToken(projectKey, paneID, token string) (string, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return "", fmt.Errorf("sender token must not be empty")
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("sender token must not contain control characters")
	}
	path := CanonicalSenderTokenPath(projectKey, paneID)
	if err := writePrivateFileNoSymlink(path, ".token-*", trimmed+"\n"); err != nil {
		return "", err
	}
	return path, nil
}

// WriteIdentity writes the agent name to the canonical identity file for a
// pane. The write is atomic (write-then-rename). Parent directories are
// created with mode 0o700.
//
// A newline is appended to the agent name so the file is easy to read with
// shell tooling; ResolveIdentity trims whitespace when reading.
func WriteIdentity(projectKey, paneID, agentName string) (string, error) {
	trimmed := strings.TrimSpace(agentName)
	if trimmed == "" {
		return "", fmt.Errorf("agent name must not be empty")
	}
	path := CanonicalIdentityPath(projectKey, paneID)
	if err := writeIdentityFile(path, trimmed+"\n"); err != nil {
		return "", err
	}
	return path, nil
}

// BareTmuxPaneID reports whether paneID is a bare tmux pane address (%N) and
// returns its trimmed form. This is the only shape the Agent Mail server's
// pane-binding contract accepts (its is_trusted_tmux_pane_header allowlist);
// composite session:window:pane labels are ntm-side provenance, not addresses.
func BareTmuxPaneID(paneID string) (string, bool) {
	paneID = strings.TrimSpace(paneID)
	if len(paneID) < 2 || len(paneID) > 64 || paneID[0] != '%' {
		return "", false
	}
	for _, ch := range paneID[1:] {
		if ch < '0' || ch > '9' {
			return "", false
		}
	}
	return paneID, true
}

// ReadPaneIdentityReceipt reads the canonical identity file for a pane and,
// when it holds the Agent Mail server's structured PaneIdentityRecord JSON
// (the generation receipt its pane-binding registration writes), returns the
// raw receipt bytes and the agent name it binds. Plain-text legacy files and
// unreadable/malformed content return ok=false: a bare name carries no
// generation-binding facts worth preserving.
func ReadPaneIdentityReceipt(projectKey, paneID string) (receipt []byte, name string, ok bool) {
	path := CanonicalIdentityPath(projectKey, paneID)
	data, err := os.ReadFile(path) //nolint:gosec // canonical project/pane path
	if err != nil {
		return nil, "", false
	}
	trimmed := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, "", false
	}
	var record struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(trimmed), &record); err != nil {
		return nil, "", false
	}
	record.Name = strings.TrimSpace(record.Name)
	if record.Name == "" {
		return nil, "", false
	}
	return data, record.Name, true
}

// MirrorPaneIdentityReceipt copies a server-written generation receipt into
// another project-key namespace byte-for-byte, so worktree/symlink aliases of
// the project resolve the same binding facts instead of a weaker plain name.
func MirrorPaneIdentityReceipt(projectKey, paneID string, receipt []byte) (string, error) {
	if len(receipt) == 0 {
		return "", fmt.Errorf("cannot mirror an empty pane identity receipt")
	}
	path := CanonicalIdentityPath(projectKey, paneID)
	if err := writeIdentityFile(path, string(receipt)); err != nil {
		return "", err
	}
	return path, nil
}

func writeIdentityFile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create identity dir %s: %w", dir, err)
	}
	// Atomic write: temp file in the same directory, then rename.
	tmp, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return fmt.Errorf("create temp identity file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp identity file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp identity file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync temp identity file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp identity file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp identity file: %w", err)
	}
	return nil
}

// writePrivateFileNoSymlink atomically writes a 0600 secret file inside 0700
// directories, refusing if the target path or its immediate token directories
// are symlinks.
func writePrivateFileNoSymlink(path, tempPattern, content string) error {
	projectDir := filepath.Dir(path)
	tokensRoot := filepath.Dir(projectDir)
	for _, checkDir := range []string{tokensRoot, projectDir} {
		if info, err := os.Lstat(checkDir); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("refusing non-directory or symlink token dir %s", checkDir)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat token dir %s: %w", checkDir, err)
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return fmt.Errorf("refusing symlink or directory token path %s", path)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat token file %s: %w", path, err)
	}
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		return fmt.Errorf("create token dir %s: %w", projectDir, err)
	}
	_ = os.Chmod(tokensRoot, 0o700)
	_ = os.Chmod(projectDir, 0o700)
	tmp, err := os.CreateTemp(projectDir, tempPattern)
	if err != nil {
		return fmt.Errorf("create temp token file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp token file: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync temp token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp token file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp token file: %w", err)
	}
	return nil
}

// ResolveIdentity returns the agent name stored for the given project/pane,
// checking the canonical path first and then a prioritized list of legacy
// locations. Returns the agent name and the path it was read from, or empty
// strings if no identity file was found.
//
// Legacy lookups are intentionally narrow: each legacy format is checked
// exactly once with the precise inputs that a prior version of ntm would have
// written.
func ResolveIdentity(projectKey, paneID string) (name string, path string) {
	// 1. Canonical path.
	canonical := CanonicalIdentityPath(projectKey, paneID)
	if v, ok := readIdentityFile(canonical); ok {
		return v, canonical
	}

	// 2. Old NTM canonical (pre-#107): XDG_STATE_HOME with sha256(project).
	if p := oldNtmStatePath(projectKey, paneID); p != "" {
		if v, ok := readIdentityFile(p); ok {
			return v, p
		}
	}

	// 3. Legacy NTM tmp (sha1).
	sha1Tmp := fmt.Sprintf("/tmp/agent-mail-name.%s.%s", projectSha1Short(projectKey), sanitizePaneID(paneID))
	if v, ok := readIdentityFile(sha1Tmp); ok {
		return v, sha1Tmp
	}

	// 4. Legacy NTM tmp (sha256) — what ntm <=1.13 actually wrote.
	sha256Tmp := fmt.Sprintf("/tmp/agent-mail-name.%s.%s", projectSha256Short(projectKey), paneID)
	if v, ok := readIdentityFile(sha256Tmp); ok {
		return v, sha256Tmp
	}

	// 5. Legacy Claude Code.
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".claude", "agent-mail", "identity."+sanitizePaneID(paneID))
		if v, ok := readIdentityFile(p); ok {
			return v, p
		}
	}

	return "", ""
}

// WriteLegacyCompatIdentity writes the legacy `/tmp/agent-mail-name.<sha1>.<sanitized_pane>`
// file in addition to the canonical path so that older consumers keep working
// during the deprecation window. Returns the path written to (or empty on
// error). Errors are not returned because failing to write the legacy file
// must never abort a spawn.
func WriteLegacyCompatIdentity(projectKey, paneID, agentName string) string {
	p := fmt.Sprintf("/tmp/agent-mail-name.%s.%s", projectSha1Short(projectKey), sanitizePaneID(paneID))
	return writeLegacyCompatIdentityAtPath(p, agentName)
}

func writeLegacyCompatIdentityAtPath(path, agentName string) string {
	name := strings.TrimSpace(agentName)
	if name == "" {
		return ""
	}
	if err := writeIdentityFile(path, name+"\n"); err != nil {
		return ""
	}
	return path
}

// ----------------------------------------------------------------------------
// Internal helpers
// ----------------------------------------------------------------------------

// configBaseDir returns the XDG-compatible config base directory (~/.config on
// Linux; ~/Library/Application Support on macOS via UserConfigDir). Falls back
// to ~/.config when UserConfigDir is unavailable (should be effectively
// impossible on any supported platform).
func configBaseDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config")
	}
	return "/tmp/.config"
}

// projectSha1Short returns the lowercase hex SHA-1 of the project key,
// truncated to projectHashLen characters. Matches the Rust implementation.
func projectSha1Short(projectKey string) string {
	h := sha1.Sum([]byte(projectKey)) //nolint:gosec // Not cryptographic; path namespace only.
	full := hex.EncodeToString(h[:])
	if len(full) < projectHashLen {
		return full
	}
	return full[:projectHashLen]
}

// projectSha256Short returns the lowercase hex SHA-256 of the project key,
// truncated to projectHashLen characters. Used only for reading legacy NTM
// identity files written before issue #107.
func projectSha256Short(projectKey string) string {
	h := sha256.Sum256([]byte(projectKey))
	full := hex.EncodeToString(h[:])
	if len(full) < projectHashLen {
		return full
	}
	return full[:projectHashLen]
}

// sanitizePaneID strips the leading `%` and replaces characters that are
// unsafe in filenames. Must match the reference implementation exactly:
//   - `:`            -> `-`  (for composite pane keys)
//   - ascii alnum, `-`, `_` -> unchanged
//   - everything else -> `_`
//
// An empty result returns "unknown" (matching Rust behaviour).
func sanitizePaneID(paneID string) string {
	stripped := strings.TrimPrefix(paneID, "%")
	var b strings.Builder
	b.Grow(len(stripped))
	for _, ch := range stripped {
		switch {
		case ch == ':':
			b.WriteRune('-')
		case ch == '-' || ch == '_':
			b.WriteRune(ch)
		case (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9'):
			b.WriteRune(ch)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// readIdentityFile reads the identity file at path and returns the agent
// name and true, or ("", false) if the file does not exist or holds no usable
// name.
//
// Two on-disk formats exist. Legacy writers (older ntm, this package's
// WriteIdentity) store the bare adjective+noun name as plain text. The
// current mcp-agent-mail reference implementation stores a structured
// PaneIdentityRecord JSON object ({"name":"BlueLake","pane_id":"%25",...}) in
// the SAME canonical path. Returning the raw contents of a structured file
// made the entire JSON blob the caller's Agent Mail actor and Beads assignee
// (PR #275 finding), so JSON content is decoded down to its "name" field, and
// malformed JSON fails closed — a JSON document is never itself a valid agent
// name.
func readIdentityFile(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var record struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(trimmed), &record); err != nil {
			return "", false
		}
		name := strings.TrimSpace(record.Name)
		if name == "" {
			return "", false
		}
		return name, true
	}
	return trimmed, true
}

// oldNtmStatePath returns the pre-#107 NTM identity file path (sha256 hashed,
// stored under XDG_STATE_HOME) or "" if XDG_STATE_HOME and ~/.local/state
// cannot be determined. The returned path is NOT created.
func oldNtmStatePath(projectKey, paneID string) string {
	stateDir := os.Getenv("XDG_STATE_HOME")
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		stateDir = filepath.Join(home, ".local", "state")
	}
	hash := projectSha256Short(projectKey)
	// Old code stored the raw pane ID (e.g. "%0"), so pass through unchanged.
	return filepath.Join(stateDir, "agent-mail", "identity", hash, paneID)
}
