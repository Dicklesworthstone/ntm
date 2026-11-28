package swarm

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ClaudeConfigDirEnvVar is the environment variable Claude Code honors to
// locate its configuration directory. When set, Claude Code reads settings,
// MCP config, skills, and — critically — .credentials.json from there instead
// of the default ~/.claude.
const ClaudeConfigDirEnvVar = "CLAUDE_CONFIG_DIR"

// ClaudeOAuthTokenEnvVar carries a non-rotating setup token (sk-ant-oat…)
// minted once per account with `claude setup-token`. It is only effective when
// no .credentials.json is reachable in the config dir: with one present,
// interactive Claude Code prefers the file credential and keeps racing.
const ClaudeOAuthTokenEnvVar = "CLAUDE_CODE_OAUTH_TOKEN"

// Keep the token reader independent of a pane's explicitly restored PATH.
// ResolveClaudeSetupTokenFile verifies it before a token-bearing launch.
const claudeSetupTokenReader = "/bin/cat"

// claudeCredentialsFile is the rotating credential that must NOT be reachable
// from an isolated config dir.
const claudeCredentialsFile = ".credentials.json"

// isClaudeCredentialEntry reports whether a config-dir entry name is, or may
// be, a copy of the rotating credential (claudeCredentialsFile), and so must
// never appear in an isolated config dir (GH#366).
//
// Excluding only the exact file name let every variant through: a hand-made
// backup (.credentials.json.bak-20261003), an editor or atomic-write leftover
// (.credentials.json.tmp.4242, ..credentials.json.swp, .credentials.json~,
// #.credentials.json#), or a future rename all carry the same refresh token.
// The rule is a deny by substring, not a list of known suffixes, so a name
// nobody anticipated is still caught: any entry whose name contains
// "credential", in any case. It is deliberately broad. A config entry hidden
// from panes costs little; a credential copy inside the pane's config dir
// hands a live refresh token to anything that reads that dir.
//
// Panes run as the operator's user and could still open ~/.claude directly;
// the guarantee is that the pane's CLAUDE_CONFIG_DIR itself holds no
// credential copy.
func isClaudeCredentialEntry(name string) bool {
	return strings.Contains(strings.ToLower(name), "credential")
}

// ClaudeCredentialStoreEnvVar lets an operator declare which store Claude Code
// uses on this machine: "file" (the credential lives in the config dir, so
// per-pane isolation applies) or "keychain" (it does not).
//
// It matters only on macOS, where the credential is normally Keychain-held and
// isolation therefore cannot be enforced. An operator who has removed the
// Keychain item and authenticates with a setup token sets this to "file". It
// does not skip any isolation check; it only supplies the one fact the probe
// cannot infer on its own.
const ClaudeCredentialStoreEnvVar = "NTM_CLAUDE_CREDENTIAL_STORE"

// ClaudeConfigProvisioner provisions per-pane isolated CLAUDE_CONFIG_DIRs so
// that Claude panes in a swarm never share the rotating
// ~/.claude/.credentials.json (GH#237).
//
// Anthropic OAuth uses single-use rotating refresh tokens and interactive
// Claude Code rewrites the shared credential file on every refresh. With N
// panes on one subscription, whichever pane refreshes first invalidates the
// refresh token every other pane holds, and they 401 in cascade — including
// the operator's own interactive session on the same machine. It presents as
// intermittent, spawn-count-dependent "account trouble": panes frozen on an
// auth-error frame while health checks still read them as alive.
//
// ntm cannot fix Claude Code's rotation, only shield it. Each pane gets a
// config dir that symlinks every entry of the real ~/.claude EXCEPT the
// rotating credential and every copy of it (see isClaudeCredentialEntry), so
// settings/MCP/skills survive while the credential is structurally
// unreachable. Combined with a non-rotating setup token in
// CLAUDE_CODE_OAUTH_TOKEN, the panes become stateless readers of one static
// token with no refresh cycle to race.
type ClaudeConfigProvisioner struct {
	// BaseDir roots the per-pane directories.
	BaseDir string
	// SourceDir is the operator's real Claude config dir. Empty means
	// ~/.claude.
	SourceDir string
}

// NewClaudeConfigProvisioner creates a provisioner rooted at baseDir.
func NewClaudeConfigProvisioner(baseDir string) *ClaudeConfigProvisioner {
	return &ClaudeConfigProvisioner{BaseDir: baseDir}
}

func (p *ClaudeConfigProvisioner) sourceDir() (string, error) {
	source := strings.TrimSpace(p.SourceDir)
	if source == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		source = filepath.Join(home, ".claude")
	}
	// Symlink targets are interpreted relative to the link's parent, not the
	// caller's working directory. A relative source here (an explicit one, or
	// one derived from a relative HOME) would therefore point into each
	// pane-private config dir and leave every inherited entry broken.
	// Normalize it before using it as a symlink target.
	absolute, err := filepath.Abs(source)
	if err != nil {
		return "", fmt.Errorf("resolve claude source config dir %s: %w", source, err)
	}
	return filepath.Clean(absolute), nil
}

// ConfigPath returns the isolated CLAUDE_CONFIG_DIR for a (session, pane) pair
// without creating it. The path is keyed to the pane so the dir a given pane
// gets is stable across restarts.
//
// Note that conversation history is NOT per-pane today: projects/, sessions/,
// todos/ and history.jsonl are symlinked back to the operator's ~/.claude, so
// every pane and the operator's own interactive session read and write the same
// files. Only the rotating credential is isolated. Privatizing the writable
// state is tracked separately (bd-ox0su) because it changes what `--resume`
// sees and is the operator's call, not a silent one.
func (p *ClaudeConfigProvisioner) ConfigPath(session, pane string) string {
	return filepath.Join(p.claudeHomesDir(), paneConfigRel(session, pane))
}

// claudeHomesDir is the directory that holds every pane config dir.
func (p *ClaudeConfigProvisioner) claudeHomesDir() string {
	return filepath.Join(p.BaseDir, ".ntm", "claude-homes")
}

// paneConfigRel is a pane's config dir relative to claudeHomesDir.
func paneConfigRel(session, pane string) string {
	return filepath.Join(sanitizeSegment(session), sanitizeSegment(pane))
}

// ProvisionPaneConfig creates the pane's isolated config dir, linking every
// entry of the source config dir except the rotating credential and its
// copies (isClaudeCredentialEntry). It is idempotent: re-provisioning
// refreshes links for entries added since, and removes credential symlinks
// that appeared inside the isolated dir, including links to credential
// backups made by ntm versions that excluded only the exact file name. It
// never deletes a credential-named regular file or directory. The pane's own
// login (paneOwnLogin) is kept silently; any other such entry is left in place
// and reported, and CredentialIsolated reports false while it is there (see
// removeCredentialLinks).
func (p *ClaudeConfigProvisioner) ProvisionPaneConfig(session, pane string) (string, error) {
	if strings.TrimSpace(p.BaseDir) == "" {
		return "", fmt.Errorf("ClaudeConfigProvisioner: BaseDir is required")
	}
	source, err := p.sourceDir()
	if err != nil {
		return "", err
	}
	homes := p.claudeHomesDir()
	if err := os.MkdirAll(homes, 0o700); err != nil {
		return "", fmt.Errorf("create claude config dir %s: %w", homes, err)
	}
	target := p.ConfigPath(session, pane)
	// Every deletion and relink below goes through this handle on the checked
	// directory, never through the path, so a pane dir swapped for a link
	// after the check cannot redirect them.
	paneDir, err := openPaneConfigDir(homes, paneConfigRel(session, pane), target, source)
	if err != nil {
		return "", err
	}
	defer paneDir.Close()
	if testHookPaneConfigDirOpened != nil {
		testHookPaneConfigDirOpened(target)
	}

	// A link to the operator's credential (or a backup of it) inside the
	// isolated dir would defeat the whole point: Claude Code prefers a file
	// credential over the static token, and through the link it rejoins the
	// rotation race.
	if err := removeCredentialLinks(paneDir, target, source, session, pane); err != nil {
		return "", err
	}

	entries, err := os.ReadDir(source)
	if err != nil {
		if os.IsNotExist(err) {
			// No operator config to inherit; an empty isolated dir is still a
			// valid, credential-free config dir.
			return target, nil
		}
		return "", fmt.Errorf("read claude config dir %s: %w", source, err)
	}

	linked := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isClaudeCredentialEntry(name) {
			continue
		}
		linked[name] = struct{}{}
		linkPath := filepath.Join(target, name)
		sourcePath := filepath.Join(source, name)

		// Replace a stale link so a re-provision picks up a moved target,
		// but never clobber a real file the pane created itself.
		if info, err := paneDir.Lstat(name); err == nil {
			if info.Mode()&os.ModeSymlink == 0 {
				// The link was replaced by a real file or directory. The usual
				// cause is a tool that writes atomically (tmp file + rename
				// over settings.json), which silently converts the link into a
				// point-in-time COPY: this pane stops tracking the operator's
				// config forever, and later edits to ~/.claude never reach it.
				// Clobbering would discard whatever the pane wrote, so report
				// the divergence instead of silently choosing for the operator.
				slog.Warn("claude config entry diverged from the operator config",
					"session", session,
					"pane", pane,
					"entry", name,
					"path", linkPath,
					"source", sourcePath,
					"detail", "no longer a symlink; this pane will not see further changes to the source entry",
				)
				continue
			}
			if err := paneDir.Remove(name); err != nil {
				// A concurrent provision of the same pane may have removed it
				// first; that is the state we wanted, not a failure.
				if !errors.Is(err, fs.ErrNotExist) {
					return "", fmt.Errorf("replace stale link %s: %w", linkPath, err)
				}
			}
		}
		if err := paneDir.Symlink(sourcePath, name); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("link %s -> %s: %w", linkPath, sourcePath, err)
		}
	}

	if err := pruneDanglingLinks(paneDir, target, source, linked); err != nil {
		return "", err
	}

	return target, nil
}

// testHookPaneConfigDirOpened, when set by a test, runs after the pane dir has
// been checked and opened and before anything in it is deleted or relinked.
var testHookPaneConfigDirOpened func(target string)

// pruneDanglingLinks removes symlinks in the isolated dir that point back into
// the source config dir but no longer correspond to an entry there.
//
// Without this, an entry deleted or renamed in ~/.claude leaves a broken
// symlink in every pane dir permanently: nothing ever revisits it, and Claude
// Code sees a name that resolves to nothing rather than a name that is absent.
// Only links into the source are pruned — anything the pane created itself is
// left strictly alone.
func pruneDanglingLinks(paneDir *os.Root, target, source string, linked map[string]struct{}) error {
	existing, err := readRootDir(paneDir)
	if err != nil {
		return fmt.Errorf("read isolated config dir %s: %w", target, err)
	}
	for _, entry := range existing {
		name := entry.Name()
		if _, current := linked[name]; current {
			continue
		}
		linkPath := filepath.Join(target, name)
		info, err := paneDir.Lstat(name)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue // not ours to remove
		}
		dest, err := paneDir.Readlink(name)
		if err != nil {
			continue
		}
		// Only reclaim links this provisioner would have created.
		if filepath.Dir(dest) != filepath.Clean(source) {
			continue
		}
		if err := paneDir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("prune stale link %s: %w", linkPath, err)
		}
	}
	return nil
}

// openPaneConfigDir opens the pane config dir for provisioning, refusing one
// that is not ntm's own.
//
// Provisioning removes credential symlinks directly inside the pane dir,
// replaces and prunes the links it manages there, and creates new ones. It
// never deletes a regular file, but done through a path all of this acts
// wherever the path leads. A pane dir linked to ~/.claude (to let one pane
// share the login, say) would have the operator's own symlinked config
// entries replaced by links to themselves and the operator's credential links
// removed; one that leads to another directory would be filled with links. So:
//
//   - the pane dir must lie inside the claude-homes dir: it is created and
//     opened through a handle on claude-homes (os.Root), which refuses a
//     session or pane component that is a link leading out of it. Links
//     above claude-homes, such as a .ntm kept on shared storage, are fine.
//     A claude-homes/<session> link to any other directory would otherwise
//     make that directory's numbered subdirectories pane dirs, and a set of
//     numbered Claude profile dirs would have their own links replaced or
//     removed;
//   - the pane dir itself must be a real directory, not a symlink;
//   - the directory opened must be the one that was checked, so swapping the
//     path for a link in between is caught, and everything after works on
//     the open handle (os.Root), which never follows a link out of it;
//   - it must not be the operator's config dir, HOME, or any directory above
//     either. This compares the directories themselves (device and inode),
//     not their names, so a bind mount, a differently cased spelling on a
//     case-insensitive filesystem, or a missing ~/.claude does not hide the
//     overlap.
func openPaneConfigDir(homesDir, rel, target, source string) (*os.Root, error) {
	homes, err := os.OpenRoot(homesDir)
	if err != nil {
		return nil, fmt.Errorf("open claude config dir %s: %w", homesDir, err)
	}
	defer homes.Close()
	info, err := homes.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		if err = homes.MkdirAll(rel, 0o700); err == nil {
			info, err = homes.Lstat(rel)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("claude config dir %s cannot be used inside %s: %w; ntm provisions only directories it creates there and will not delete or relink files through a link that leads out of it (remove the link and retry)", target, homesDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("claude config dir %s is a symlink; ntm provisions only directories it creates and will not delete or relink files through it (remove the link and retry)", target)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("claude config dir %s is not a directory", target)
	}
	paneDir, err := homes.OpenRoot(rel)
	if err != nil {
		return nil, fmt.Errorf("open claude config dir %s: %w", target, err)
	}
	opened, err := paneDir.Stat(".")
	if err != nil {
		paneDir.Close()
		return nil, fmt.Errorf("inspect claude config dir %s: %w", target, err)
	}
	if !os.SameFile(info, opened) {
		paneDir.Close()
		return nil, fmt.Errorf("claude config dir %s was replaced while it was being opened; refusing to provision it", target)
	}
	for _, protected := range operatorDirs(source) {
		if protectedInfo, err := os.Stat(protected); err == nil && os.SameFile(opened, protectedInfo) {
			paneDir.Close()
			return nil, fmt.Errorf("claude config dir %s is %s, which is or contains the operator's config dir %s or home directory; refusing to provision it", target, protected, source)
		}
	}
	return paneDir, nil
}

// operatorDirs lists the directories a pane config dir must never be: the
// operator's config dir, HOME, and every directory above either, each both as
// written and with symlinks resolved (from the deepest part that exists).
func operatorDirs(source string) []string {
	var dirs []string
	addWithParents := func(dir string) {
		for {
			dirs = append(dirs, dir)
			parent := filepath.Dir(dir)
			if parent == dir {
				return
			}
			dir = parent
		}
	}
	addResolved := func(dir string) {
		for {
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				addWithParents(resolved)
				return
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return
			}
			dir = parent
		}
	}
	roots := []string{source}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, home)
	}
	for _, root := range roots {
		absolute, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		addWithParents(absolute)
		addResolved(absolute)
	}
	return dirs
}

// readRootDir lists the entries of the directory paneDir is open on.
func readRootDir(paneDir *os.Root) ([]os.DirEntry, error) {
	dir, err := paneDir.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.ReadDir(-1)
}

// removeCredentialLinks removes every credential symlink
// (isClaudeCredentialEntry) inside the isolated config dir: a link to the
// operator's credential or to a backup of it, such as the links ntm versions
// that excluded only the exact file name created (GH#366). The link itself is
// removed; what it points to is never touched, so this cannot lose credential
// data.
//
// A credential-named regular file, directory or other entry is never deleted.
// ntm never creates one, so its contents came from somewhere else. Most often
// it is the pane's own login: Claude Code writes .credentials.json into
// CLAUDE_CONFIG_DIR when someone logs in there, and that login has its own
// refresh token, shared with no other pane. Deleting it would log the pane
// out, and deleting a copy that the pane has already refreshed would lose the
// only live token of that login. The substring rule also matches unrelated
// files that merely have "credential" in their name. The pane's own login
// (paneOwnLogin) is kept without comment. Any other such entry is left in
// place and reported. CredentialIsolated reports false while it is there, so
// the launch stops and names it instead of proceeding with a file credential
// that Claude Code would prefer over the setup token.
//
// A link replaced by a regular file between the Lstat and the Remove would
// still be removed. That needs a writer racing provisioning on a credential
// link name, and the only credential file Claude Code writes,
// .credentials.json, is a name ntm never links, so the window is left as is.
func removeCredentialLinks(paneDir *os.Root, target, source, session, pane string) error {
	entries, err := readRootDir(paneDir)
	if err != nil {
		return fmt.Errorf("read isolated config dir %s: %w", target, err)
	}
	for _, name := range credentialNames(entries) {
		credential := filepath.Join(target, name)
		info, err := paneDir.Lstat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("inspect %s: %w", credential, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if name == claudeCredentialsFile {
				// Only decides whether to warn; the launch check
				// (credentialState) makes the same decision and reports
				// any error from it.
				if own, err := paneOwnLogin(target, source); err == nil && own {
					continue
				}
			}
			slog.Warn("isolated claude config dir holds a credential entry that ntm does not delete",
				"session", session,
				"pane", pane,
				"entry", name,
				"kind", credentialEntryKind(info.Mode()),
				"path", credential,
				"detail", "it may be a copy or hard link of a credential; the pane will not launch with isolation until it is moved out of the pane dir",
			)
			continue
		}
		if err := paneDir.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove credential link %s: %w", credential, err)
		}
	}
	return nil
}

// credentialEntryKind names the kind of a config-dir entry for messages.
func credentialEntryKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "file"
	default:
		return "special file"
	}
}

// describeCredentialEntries describes the named entries directly inside dir
// as "name (kind)", for the error that stops a launch.
func describeCredentialEntries(dir string, names []string) []string {
	described := make([]string, 0, len(names))
	for _, name := range names {
		kind := "unreadable"
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			kind = credentialEntryKind(info.Mode())
		}
		described = append(described, fmt.Sprintf("%s (%s)", name, kind))
	}
	return described
}

// credentialEntriesIn lists the credential entries (isClaudeCredentialEntry)
// directly inside dir, in directory order. A missing dir has none.
func credentialEntriesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read isolated config dir %s: %w", dir, err)
	}
	return credentialNames(entries), nil
}

// credentialNames returns the names of the credential entries
// (isClaudeCredentialEntry) among entries, in order.
func credentialNames(entries []os.DirEntry) []string {
	var names []string
	for _, entry := range entries {
		if isClaudeCredentialEntry(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names
}

// paneOwnLogin reports whether dir/.credentials.json is the pane's own Claude
// login rather than the operator's credential under another name.
//
// Logging in inside the pane, which is how a pane authenticates when no
// claude_token_file is configured, makes Claude Code write
// CLAUDE_CONFIG_DIR/.credentials.json. That login starts its own refresh-token
// chain, shared with no other pane or the operator, so it does not rejoin the
// GH#237 rotation race, and the pane stays isolated. A hard link or byte copy
// of the operator's credential does rejoin it. The file counts as the pane's
// own login only when all of these hold:
//
//   - it is a regular file, not a symlink, with exactly one link, so no other
//     name (in ~/.claude, a backup, or another pane dir) shares it;
//   - it is not the same file as any credential entry
//     (isClaudeCredentialEntry) in the operator's config dir source;
//   - it is not a copy of such an entry, or of another pane's
//     .credentials.json: neither the same bytes nor the same refresh token
//     (sameCredential), which also catches a reformatted copy.
//
// Anything else is not, including any file on a platform where the link
// count cannot be read. Once the pane or the operator has refreshed, a copy
// (or a hard link the operator's atomic rewrite has since split off) no
// longer matches the operator's file and cannot be told from a login;
// copying a credential into a pane dir is not supported. The file is read
// only for the comparison, and its contents are never logged or returned.
func paneOwnLogin(dir, source string) (bool, error) {
	path := filepath.Join(dir, claudeCredentialsFile)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	login, opened, err := openSingleLinkRegularFile(path, info)
	if err != nil || login == nil {
		return false, err
	}
	defer login.Close()
	content, err := io.ReadAll(io.LimitReader(login, maxCredentialBytes+1))
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	shared, err := matchesOperatorCredential(content, opened, source)
	if err != nil || shared {
		return false, err
	}
	shared, err = matchesOtherPaneLogin(content, dir)
	if err != nil {
		return false, err
	}
	return !shared, nil
}

// maxCredentialBytes bounds how much of a credential-named file is read for a
// comparison. Claude Code's credential is a few hundred bytes; the bound keeps
// a large file with "credential" in its name from being read whole.
const maxCredentialBytes = 1 << 20

// sameCredential reports whether two credential files hold the same login:
// the same bytes, or the same claudeAiOauth.refreshToken in other formatting
// (pretty-printed, a trailing newline, reordered keys).
func sameCredential(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	token := refreshToken(a)
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(refreshToken(b))) == 1
}

// refreshToken returns the claudeAiOauth.refreshToken in a Claude credential
// file, or "" when there is none. It is used only to compare two files.
func refreshToken(content []byte) string {
	var credential struct {
		ClaudeAiOauth struct {
			RefreshToken string `json:"refreshToken"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(content, &credential) != nil {
		return ""
	}
	return credential.ClaudeAiOauth.RefreshToken
}

// matchesOperatorCredential reports whether the pane's login, read as content
// from the file described by info, is the same file as, or the same
// credential as, any credential entry directly inside the operator's config
// dir source. Entries that are links are followed to the file they name. A
// missing source dir has no entries to match.
func matchesOperatorCredential(content []byte, info fs.FileInfo, source string) (bool, error) {
	entries, err := os.ReadDir(source)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read claude config dir %s: %w", source, err)
	}
	for _, name := range credentialNames(entries) {
		path := filepath.Join(source, name)
		operator, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // a dangling link reaches no credential
			}
			return false, fmt.Errorf("inspect operator credential %s: %w", path, err)
		}
		if os.SameFile(info, operator) {
			return true, nil
		}
		if !operator.Mode().IsRegular() {
			continue
		}
		operatorContent, err := readAtMost(path, maxCredentialBytes+1)
		if err != nil {
			return false, fmt.Errorf("read operator credential %s: %w", path, err)
		}
		if sameCredential(content, operatorContent) {
			return true, nil
		}
	}
	return false, nil
}

// matchesOtherPaneLogin reports whether the login content of the pane config
// dir paneDir is the same credential as another pane's .credentials.json.
// Two panes holding one login share its refresh-token chain, which is the
// GH#237 race. Pane dirs sit two levels below the claude-homes dir
// (paneConfigRel); only regular files are compared, since ntm removes
// credential links from pane dirs and refuses any other entry anyway.
func matchesOtherPaneLogin(content []byte, paneDir string) (bool, error) {
	paneDir = filepath.Clean(paneDir)
	homes := filepath.Dir(filepath.Dir(paneDir))
	sessions, err := os.ReadDir(homes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read claude homes dir %s: %w", homes, err)
	}
	for _, session := range sessions {
		if !session.IsDir() {
			continue
		}
		panes, err := os.ReadDir(filepath.Join(homes, session.Name()))
		if err != nil {
			return false, fmt.Errorf("read claude homes dir %s: %w", filepath.Join(homes, session.Name()), err)
		}
		for _, pane := range panes {
			other := filepath.Join(homes, session.Name(), pane.Name())
			if !pane.IsDir() || other == paneDir {
				continue
			}
			path := filepath.Join(other, claudeCredentialsFile)
			info, err := os.Lstat(path)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return false, fmt.Errorf("inspect %s: %w", path, err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			otherContent, err := readAtMost(path, maxCredentialBytes+1)
			if err != nil {
				return false, fmt.Errorf("read %s: %w", path, err)
			}
			if sameCredential(content, otherContent) {
				return true, nil
			}
		}
	}
	return false, nil
}

// readAtMost reads up to limit bytes of the file at path, so a large
// credential-named file is never read into memory whole.
func readAtMost(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

// ProvisionClaudeIsolation builds a pane-private CLAUDE_CONFIG_DIR and returns
// the environment that launches the pane against it (GH#237). It returns the
// zero value and no error when the feature is not enabled, so callers can
// apply it unconditionally.
//
// This lives here, rather than in the spawn command, because EVERY path that
// renders a Claude launch command must apply it. It previously had a single
// caller in `ntm spawn`, and the env was a command-line prefix that dies with
// the process — so `ntm add`, the auth/limit auto-restarter, the controller,
// and saved-session restore all silently relaunched panes back onto the shared
// rotating credential. Isolation degraded away precisely at the moment the 401
// it prevents occurred, with nothing logged about the downgrade.
func ProvisionClaudeIsolation(cfg *config.Config, projectDir, session string, paneIndex int) (ClaudeLaunchEnv, error) {
	return ProvisionClaudeIsolationForKey(cfg, projectDir, session, strconv.Itoa(paneIndex))
}

// ProvisionClaudeIsolationForKey builds a pane-private CLAUDE_CONFIG_DIR keyed
// by paneKey (e.g., an agent slot number, "controller", or stable pane ID) and
// returns the launch environment. Callers that can share window-local indices
// across windows or spawn dedicated non-slot panes (such as controller) should
// pass a non-colliding key and persist it on tmux.AgentLaunchSpec.ClaudeIsolationKey.
func ProvisionClaudeIsolationForKey(cfg *config.Config, projectDir, session, paneKey string) (ClaudeLaunchEnv, error) {
	if cfg == nil || !cfg.Agents.ClaudeIsolateCredentials {
		return ClaudeLaunchEnv{}, nil
	}

	provisioner := NewClaudeConfigProvisioner(projectDir)
	pane := strings.TrimSpace(paneKey)
	if pane == "" {
		return ClaudeLaunchEnv{}, fmt.Errorf("ClaudeConfigProvisioner: pane key is required")
	}

	configDir, err := provisioner.ProvisionPaneConfig(session, pane)
	if err != nil {
		return ClaudeLaunchEnv{}, err
	}

	// Verify the property that actually prevents the cascade instead of
	// assuming the provision worked. This also refuses platforms where the
	// credential lives outside the config dir (macOS Keychain), where the
	// check would otherwise pass vacuously.
	state, err := provisioner.credentialState(session, pane)
	if err != nil {
		return ClaudeLaunchEnv{}, err
	}
	if !state.present {
		return ClaudeLaunchEnv{}, fmt.Errorf("config dir %s could not be verified to hold no credential", configDir)
	}
	if len(state.exposed) > 0 {
		return ClaudeLaunchEnv{}, fmt.Errorf("config dir %s still holds credential entries: %s. ntm removes credential symlinks there but never deletes a real file or directory. Such an entry may be a copy or hard link of a credential, which shares that credential's refresh token, and Claude Code would use it instead of the setup token. A .credentials.json counts as this pane's own login only when it is a regular file with a single link whose contents match no credential in the operator's Claude config dir. Move the entry out of the pane dir (or delete it) to restore isolation", configDir, strings.Join(describeCredentialEntries(configDir, state.exposed), ", "))
	}

	tokenFile, err := ResolveClaudeSetupTokenFile(cfg.Agents.ClaudeTokenFile)
	if err != nil {
		return ClaudeLaunchEnv{}, err
	}
	// The pane's own login is isolated, but Claude Code prefers a file
	// credential over CLAUDE_CODE_OAUTH_TOKEN. With a setup token configured,
	// launching would silently run the pane on a credential the operator did
	// not choose (maybe another account) while the configuration says the
	// setup token is in use. Refusing keeps this mode exactly as strict as it
	// was before the pane's own login was recognized. Only the operator can
	// choose which credential to keep, and ntm does not delete the file.
	if state.ownLogin && tokenFile != "" {
		return ClaudeLaunchEnv{}, fmt.Errorf("claude pane %s of session %s has its own Claude login in %s, which Claude Code would use instead of claude_token_file %s. Move the login out of the pane dir to launch with the setup token, or unset claude_token_file to keep the pane's login", pane, session, filepath.Join(configDir, claudeCredentialsFile), tokenFile)
	}
	return provisioner.EnvForPane(session, pane, tokenFile), nil
}

// CheckClaudeCredentialIsolation reports whether this platform's credential
// store supports pane-private configuration. It performs only the existing
// read-only store probe, so recovery can reject unsupported isolation before
// replacing a running session or provisioning any files.
func CheckClaudeCredentialIsolation() error {
	return credentialStoreIsolable()
}

// ResolveClaudeSetupTokenFile validates the non-rotating setup token file and
// returns its absolute path. An unset path is allowed (the pane gets an
// isolated but uncredentialed config dir and will prompt for login; the
// login's .credentials.json stays in that dir across restarts); a
// set-but-unusable one is an error, because silently continuing would leave the
// operator believing isolation is credentialed.
//
// It deliberately returns the PATH rather than the token. The value is read
// here only to prove the file is usable at launch time — failing now with a
// clear message beats a pane that starts and immediately cannot authenticate —
// and is then discarded so it cannot be interpolated into a command, a log
// line, or an error string. The pane's shell reads the file itself at launch.
func ResolveClaudeSetupTokenFile(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	reader, err := os.Stat(claudeSetupTokenReader)
	if err != nil || !reader.Mode().IsRegular() || reader.Mode().Perm()&0111 == 0 {
		return "", errors.New("Claude setup token launch requires an executable /bin/cat")
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home for claude_token_file: %w", err)
		}
		path = filepath.Join(home, path[2:])
	}
	// The token is read by the pane shell after its launch command changes to
	// the project directory. Keep a relative configuration path anchored to
	// the directory in which ntm validated it rather than silently making it
	// relative to that later shell directory.
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve claude_token_file %s: %w", path, err)
	}
	path = filepath.Clean(absolute)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read claude_token_file %s: %w", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("claude_token_file %s is empty", path)
	}
	// A multi-line token file would break `VAR="$(cat file)"` in ways that are
	// confusing at the pane rather than here.
	if strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("claude_token_file %s must contain a single-line token", path)
	}
	return path, nil
}

// ApplyToCommand prefixes cmd with this launch environment.
//
// Literal vars are shell-quoted; secret assignments are already complete,
// quoted shell text carrying only a PATH to the secret and are emitted
// verbatim. Re-quoting them would turn the command substitution into a literal
// string and hand the agent the text "$(cat …)" as its token.
func (e ClaudeLaunchEnv) ApplyToCommand(cmd string) string {
	if len(e.Vars) == 0 && len(e.SecretAssignments) == 0 {
		return cmd
	}
	// Deterministic order keeps rendered commands stable across runs.
	names := make([]string, 0, len(e.Vars))
	for name := range e.Vars {
		names = append(names, name)
	}
	sort.Strings(names)

	var prefix strings.Builder
	for _, assignment := range e.SecretAssignments {
		prefix.WriteString(assignment)
		prefix.WriteByte(' ')
	}
	for _, name := range names {
		prefix.WriteString(name)
		prefix.WriteByte('=')
		prefix.WriteString(tmux.ShellQuote(e.Vars[name]))
		prefix.WriteByte(' ')
	}
	return prefix.String() + cmd
}

// ClaudeLaunchEnv describes how to launch a Claude pane with isolated
// credentials, keeping the two kinds of value strictly apart.
type ClaudeLaunchEnv struct {
	// Vars are ordinary literal assignments. They are not secret and may be
	// displayed, logged, and quoted normally.
	Vars map[string]string

	// SecretAssignments are COMPLETE, already-quoted shell assignments whose
	// values must never appear in the command text. Callers prepend them to
	// the command verbatim and must not re-quote or log them.
	SecretAssignments []string
}

// EnvForPane returns the launch environment for a Claude pane with isolated
// credentials. tokenFile is the path to the operator's non-rotating setup
// token; an empty path means the pane has an isolated config dir but no
// credential at all and will need an interactive login.
//
// The token is passed BY REFERENCE, never by value. The pane command is typed
// into a shell with `tmux send-keys`, so a literal `CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat…`
// prefix put a long-lived, non-rotating secret into three places at once:
//   - the pane's scrollback, which ntm itself captures and exports (grep, copy,
//     extract, get-all-session-text, and the robot tail/capture surfaces),
//   - the argv of both the pane shell and the send-keys invocation, readable by
//     any local process via ps,
//   - runLocalContext's error strings, which embed the full argv and flow into
//     logs and JSON output on a failed send.
//
// Emitting `VAR="$(/bin/cat <path>)"` instead means the shell expands the file at
// launch: the command text, and therefore all three sinks above, carry only the
// path. The value reaches the process environment, which is where Claude Code
// reads it from and is the same exposure any exported credential has. The
// absolute reader keeps a restored PATH from selecting a different executable.
func (p *ClaudeConfigProvisioner) EnvForPane(session, pane, tokenFile string) ClaudeLaunchEnv {
	env := ClaudeLaunchEnv{
		Vars: map[string]string{ClaudeConfigDirEnvVar: p.ConfigPath(session, pane)},
	}
	if path := strings.TrimSpace(tokenFile); path != "" {
		env.SecretAssignments = append(env.SecretAssignments,
			fmt.Sprintf(`%s="$(%s %s)"`, ClaudeOAuthTokenEnvVar, claudeSetupTokenReader, tmux.ShellQuote(path)))
	}
	return env
}

// ErrCredentialStoreNotIsolable reports that the platform keeps Claude Code's
// credential somewhere this mechanism cannot reach, so isolation cannot be
// achieved — let alone verified — by excluding a file from a config dir.
var ErrCredentialStoreNotIsolable = errors.New("claude credential is held outside the config dir; per-pane isolation cannot be enforced")

// CredentialIsolated reports whether the pane's config dir exists and has no
// reachable rotating credential — the property that actually prevents the
// cascade. Callers use it to verify isolation rather than assume it.
//
// It first checks that the platform stores the credential in the config dir at
// all. On macOS, Claude Code keeps its OAuth credential in the login Keychain
// rather than ~/.claude/.credentials.json, so the file this provisioner
// excludes does not exist: every check trivially passed and callers were told
// "isolation verified" for panes that all still share and refresh one Keychain
// credential, leaving the GH#237 cascade completely unmitigated. A guard whose
// whole purpose is to verify rather than assume must fail closed there.
//
// The pane's own login (paneOwnLogin) does not count: it holds a refresh token
// no other pane or the operator shares. Whether a launch may proceed with it
// also depends on claude_token_file; see ProvisionClaudeIsolation.
func (p *ClaudeConfigProvisioner) CredentialIsolated(session, pane string) (bool, error) {
	state, err := p.credentialState(session, pane)
	if err != nil {
		return false, err
	}
	return state.present && len(state.exposed) == 0, nil
}

// paneCredentialState is what credentialState found in a pane's config dir.
type paneCredentialState struct {
	// present reports that the pane config dir exists.
	present bool
	// exposed lists the credential entries that defeat isolation, in
	// directory order.
	exposed []string
	// ownLogin reports that the dir holds the pane's own login
	// (paneOwnLogin), which is not in exposed.
	ownLogin bool
}

// credentialState inspects the pane's config dir for CredentialIsolated and
// ProvisionClaudeIsolation.
func (p *ClaudeConfigProvisioner) credentialState(session, pane string) (paneCredentialState, error) {
	if err := credentialStoreIsolable(); err != nil {
		return paneCredentialState{}, err
	}

	target := p.ConfigPath(session, pane)
	if _, err := os.Stat(target); err != nil {
		if os.IsNotExist(err) {
			return paneCredentialState{}, nil
		}
		return paneCredentialState{}, fmt.Errorf("inspect %s: %w", target, err)
	}
	// Any credential entry counts, not only the exact file name: a linked
	// backup is as reachable as the original (GH#366). A real file counts too,
	// because Claude Code would prefer it over the setup token, unless it is
	// the pane's own login.
	names, err := credentialEntriesIn(target)
	if err != nil {
		return paneCredentialState{}, err
	}
	state := paneCredentialState{present: true}
	for _, name := range names {
		if name == claudeCredentialsFile {
			// Resolved only here, so a pane dir without one needs no source.
			source, err := p.sourceDir()
			if err != nil {
				return paneCredentialState{}, err
			}
			own, err := paneOwnLogin(target, source)
			if err != nil {
				// Unverified is not isolated: stop rather than guess.
				return paneCredentialState{}, fmt.Errorf("check whether %s is the pane's own Claude login: %w", filepath.Join(target, claudeCredentialsFile), err)
			}
			if own {
				state.ownLogin = true
				continue
			}
		}
		state.exposed = append(state.exposed, name)
	}
	return state, nil
}
