// Package worksource binds work projections to the local tracker and checkout.
// It never fetches, checks out, imports, or otherwise repairs either source.
package worksource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrChanged means a projection cannot be attributed to one source revision.
var ErrChanged = errors.New("STALE_WORK_COORDINATION")

// ErrSourceChanged identifies an observed tracker or HEAD change within the
// same source. Unlike ErrChanged, it does not include invalid policy, missing
// sources, malformed exports, or failed verification. A caller may discard the
// current scan and recollect after this error; it must never dispatch that scan.
var ErrSourceChanged = errors.New("tracker or checkout changed during verification")

// Identity identifies the bytes and checkout used to produce a projection.
// Dirty local edits are valid inputs: their actual digest, not their committed
// version, is recorded. A zero identity denotes a workspace without a JSONL
// export; consumers must not claim JSONL provenance for such a workspace.
type Identity struct {
	ProjectDir  string `json:"project_dir,omitempty"`
	JSONLPath   string `json:"jsonl_path,omitempty"`
	JSONLSHA256 string `json:"jsonl_sha256,omitempty"`
	HeadSHA     string `json:"head_sha,omitempty"`
}

// Bound reports whether a readable tracker export was included in this identity.
func (i Identity) Bound() bool { return i.JSONLSHA256 != "" }

// Verify rejects a stale saved identity, including a tracker appearing or
// disappearing between observations. It deliberately excludes filesystem mtimes
// from equality: timestamps alone do not identify content. The *StaleError it
// returns carries both identities: the remediation receipt naming which JSONL
// digest and HEAD moved.
func (i Identity) Verify(current Identity) error {
	if i != current {
		expected, observed := i, current
		receipt := &StaleError{Expected: &expected, Observed: &observed, Reason: "tracker or checkout changed; refresh work before dispatch"}
		// Only content/HEAD movement within a known source is retryable.
		// Losing a bound export or switching projects cannot silently relax
		// provenance requirements on the next scan.
		if i.Bound() && current.Bound() && i.ProjectDir == current.ProjectDir && i.JSONLPath == current.JSONLPath {
			receipt.Cause = ErrSourceChanged
		}
		return receipt
	}
	return nil
}

const maxTrackerBytes int64 = 64 << 20
const gitProbeTimeout = 2 * time.Second

// trackerDir follows br's directory redirects without consulting the process
// environment or walking up out of the selected project. A missing local
// workspace is valid for Capture, but an explicit route must resolve.
func trackerDir(root string) (string, error) {
	dir := filepath.Join(root, ".beads")
	seen := make(map[string]bool)
	for {
		target, err := readRedirect(filepath.Join(dir, "redirect"))
		if err != nil {
			return "", fmt.Errorf("resolve Beads redirect in %s: %w", dir, err)
		}
		if target == "" {
			break
		}
		if len(seen) >= 10 {
			return "", fmt.Errorf("Beads redirect chain from %s exceeds 10 hops", root)
		}
		if len(seen) == 0 {
			dir, err = filepath.EvalSymlinks(dir)
			if err != nil {
				return "", fmt.Errorf("resolve Beads directory: %w", err)
			}
		}
		seen[dir] = true
		if !filepath.IsAbs(target) {
			// Preserve ".." until EvalSymlinks has resolved preceding links.
			target = dir + string(filepath.Separator) + target
		}
		next, err := filepath.EvalSymlinks(target)
		if err != nil {
			return "", fmt.Errorf("resolve Beads redirect target %q: %w", target, err)
		}
		if next == dir {
			break
		}
		if seen[next] {
			return "", fmt.Errorf("Beads redirect loop at %s", next)
		}
		dir = next
	}
	if len(seen) > 0 {
		info, err := os.Stat(dir)
		if err != nil {
			return "", fmt.Errorf("inspect Beads redirect target: %w", err)
		}
		if !info.IsDir() || (filepath.Base(dir) != ".beads" && filepath.Base(dir) != "_beads") {
			return "", fmt.Errorf("Beads redirect target must be a .beads or _beads directory: %s", dir)
		}
	}
	return dir, nil
}

func readRedirect(path string) (string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(path)
		if err != nil {
			return "", err
		}
	}
	const maxBytes = 4096 // br's maximum redirect file size
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return "", errors.New("redirect must be a regular file no larger than 4096 bytes")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxBytes || !utf8.Valid(b) {
		return "", errors.New("redirect must contain at most 4096 bytes of UTF-8 text")
	}
	return strings.TrimSpace(string(b)), nil
}

// ResolveBeadsProjectDir validates an explicit workspace without walking up to
// an ancestor's tracker. Guarded claims and completion evidence must retain the
// project selected by their caller, even when the local tracker disappears.
func ResolveBeadsProjectDir(projectDir string) (string, error) {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return "", errors.New("Beads workspace requires an explicit project directory")
	}
	root, err := filepath.Abs(projectDir)
	if err != nil {
		return "", fmt.Errorf("resolve Beads project directory: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve Beads project directory: %w", err)
	}
	info, err := os.Stat(filepath.Join(root, ".beads"))
	if os.IsNotExist(err) {
		return "", fmt.Errorf("inspect local Beads workspace: no .beads directory in %s: %w", root, err)
	}
	if err != nil {
		return "", fmt.Errorf("inspect local Beads workspace: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("Beads workspace requires a local .beads directory")
	}
	return root, nil
}

// BindBeadsCommand scopes one subprocess to its authoritative project without
// changing process cwd or environment. br's inherited database/source overrides
// otherwise take precedence over cmd.Dir. Its explicit directory override also
// prevents parent discovery if the workspace disappears before execution.
// Project-local metadata and explicit routing remain under br's own resolution;
// in particular, this does not assume the database is named beads.db.
func BindBeadsCommand(cmd *exec.Cmd, projectDir string) error {
	if cmd == nil {
		return errors.New("Beads command is required")
	}
	root, err := ResolveBeadsProjectDir(projectDir)
	if err != nil {
		return err
	}
	cmd.Dir = root
	environment := cmd.Environ()
	cmd.Env = make([]string, 0, len(environment)+1)
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "BEADS_DIR", "BEADS_DB", "BD_DB", "BD_DATABASE", "BEADS_JSONL", "BEADS_CACHE_DIR":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "BEADS_DIR="+filepath.Join(root, ".beads"))
	return nil
}

// Capture reads a bounded local tracker digest and the local HEAD without
// mutating the checkout. A missing JSONL export preserves DB-only operation,
// but unreadable or unstable existing exports fail closed. ProjectDir should
// already be resolved to the authoritative Beads workspace by the caller.
func Capture(ctx context.Context, projectDir string) (Identity, error) {
	if ctx == nil {
		return Identity{}, errors.New("work source context is required")
	}
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	root, err := filepath.Abs(projectDir)
	if err != nil {
		return Identity{}, fmt.Errorf("resolve work source: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
		root = resolved
	}
	dir, err := trackerDir(root)
	if err != nil {
		return Identity{}, err
	}
	path := filepath.Join(dir, "issues.jsonl")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return Identity{}, nil
	}
	if err != nil {
		return Identity{}, fmt.Errorf("inspect work source: %w", err)
	}
	// Resolve an existing symlink explicitly: a dangling export is NOT the
	// same as a workspace that never had an export.
	if info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return Identity{}, fmt.Errorf("resolve work tracker: %w", err)
		}
		info, err = os.Stat(path)
		if err != nil {
			return Identity{}, fmt.Errorf("inspect work tracker: %w", err)
		}
	}
	if !info.Mode().IsRegular() || info.Size() > maxTrackerBytes {
		return Identity{}, errors.New("work tracker must be a regular file no larger than 64 MiB")
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return Identity{}, fmt.Errorf("resolve work tracker: %w", err)
	}
	head, err := readHead(ctx, root)
	if err != nil {
		return Identity{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return Identity{}, fmt.Errorf("open work tracker: %w", err)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return Identity{}, fmt.Errorf("stat work tracker: %w", err)
	}
	if !before.Mode().IsRegular() || !os.SameFile(info, before) {
		return Identity{}, sourceChanged(nil, nil, "tracker replaced during source capture")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(contextReader{ctx, file}, maxTrackerBytes+1))
	if err != nil {
		return Identity{}, fmt.Errorf("hash work tracker: %w", err)
	}
	if n > maxTrackerBytes {
		return Identity{}, errors.New("work tracker exceeds 64 MiB")
	}
	after, err := file.Stat()
	if err != nil {
		return Identity{}, fmt.Errorf("stat work tracker after read: %w", err)
	}
	currentDir, err := trackerDir(root)
	if err != nil {
		return Identity{}, stale(nil, nil, "resolve tracker after source capture", err)
	}
	if dir != currentDir {
		return Identity{}, stale(nil, nil, "Beads redirect target changed during source capture", nil)
	}
	current, err := os.Stat(filepath.Join(currentDir, "issues.jsonl"))
	if err != nil {
		return Identity{}, stale(nil, nil, "inspect tracker after source capture", err)
	}
	if !os.SameFile(before, current) || n != before.Size() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return Identity{}, sourceChanged(nil, nil, "tracker changed during source capture")
	}
	finalHead, err := readHead(ctx, root)
	if err != nil {
		return Identity{}, err
	}
	if head != finalHead {
		return Identity{}, sourceChanged(nil, nil, "HEAD changed during source capture")
	}
	if err := ctx.Err(); err != nil {
		return Identity{}, err
	}
	return Identity{ProjectDir: root, JSONLPath: path, JSONLSHA256: hex.EncodeToString(hash.Sum(nil)), HeadSHA: head}, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func readHead(ctx context.Context, dir string) (string, error) {
	// Do not require Git for non-Git Beads workspaces. A present but broken
	// .git marker, on the other hand, must not silently erase provenance.
	found := false
	for parent := dir; ; parent = filepath.Dir(parent) {
		_, err := os.Lstat(filepath.Join(parent, ".git"))
		if err == nil {
			found = true
			break
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect checkout identity: %w", err)
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	if !found {
		return "", nil
	}
	head, err := gitOutput(ctx, dir, "rev-parse", "--verify", "HEAD")
	if err == nil {
		if len(head) != 40 && len(head) != 64 {
			return "", errors.New("invalid checkout HEAD identity")
		}
		if _, err := hex.DecodeString(head); err != nil {
			return "", errors.New("invalid checkout HEAD identity")
		}
		return head, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// An unborn branch is a legitimate local-first workspace, not a broken
	// committed checkout. Verify the symbolic ref really does not exist.
	ref, refErr := gitOutput(ctx, dir, "symbolic-ref", "--quiet", "HEAD")
	if refErr == nil && strings.HasPrefix(ref, "refs/heads/") {
		_, existsErr := gitOutput(ctx, dir, "show-ref", "--verify", "--quiet", ref)
		var exit *exec.ExitError
		if errors.As(existsErr, &exit) && exit.ExitCode() == 1 {
			return "unborn:" + ref, nil
		}
	}
	return "", fmt.Errorf("read checkout HEAD: %w", err)
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	probe, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probe, "git", append([]string{"-C", dir}, args...)...)
	// A caller inside another worktree may export Git routing variables. The
	// explicit project, never that ambient repository, owns this identity.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_OPTIONAL_LOCKS":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if probe.Err() != nil {
		return "", probe.Err()
	}
	return strings.TrimSpace(string(out)), err
}
