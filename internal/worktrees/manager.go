// Package worktrees provides Git worktree isolation for multi-agent sessions.
package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/git"
)

// gitTimeout is the maximum duration for any git command in the worktrees package.
const gitTimeout = 30 * time.Second

// gitCombinedOutput runs a git command with a timeout derived from the caller.
func gitCombinedOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("git operation requires a context")
	}
	commandCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	cmd := exec.CommandContext(commandCtx, "git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if commandErr := commandCtx.Err(); commandErr != nil {
		return output, errors.Join(err, commandErr)
	}
	return output, err
}

// gitRun runs a Git command with a timeout derived from the caller.
func gitRun(ctx context.Context, dir string, args ...string) error {
	if ctx == nil {
		return errors.New("git operation requires a context")
	}
	commandCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	cmd := exec.CommandContext(commandCtx, "git", args...)
	cmd.Dir = dir
	err := cmd.Run()
	if commandErr := commandCtx.Err(); commandErr != nil {
		return errors.Join(err, commandErr)
	}
	return err
}

// gitOutput runs a git command with a timeout derived from the caller.
func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("git operation requires a context")
	}
	commandCtx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	cmd := exec.CommandContext(commandCtx, "git", args...)
	cmd.Dir = dir
	output, err := cmd.Output()
	if commandErr := commandCtx.Err(); commandErr != nil {
		return output, errors.Join(err, commandErr)
	}
	return output, err
}

// WorktreeManager manages Git worktrees for agent isolation
type WorktreeManager struct {
	projectPath string
	session     string
}

// WorktreeInfo contains information about an agent's worktree
type WorktreeInfo struct {
	AgentName  string `json:"agent_name"`
	Path       string `json:"path"`
	BranchName string `json:"branch_name"`
	SessionID  string `json:"session_id"`
	Created    bool   `json:"created"`
	Error      string `json:"error,omitempty"`
}

// NewManager creates a new WorktreeManager
func NewManager(projectPath, session string) *WorktreeManager {
	return &WorktreeManager{
		projectPath: projectPath,
		session:     session,
	}
}

func (m *WorktreeManager) worktreesRoot() string {
	return filepath.Join(m.projectPath, ".ntm", "worktrees")
}

func (m *WorktreeManager) sessionRoot() string {
	return filepath.Join(m.worktreesRoot(), m.session)
}

// SessionHasWorktrees reports whether worktree isolation was previously
// provisioned for the session: its worktree root directory exists on disk.
// The root persists across `ntm kill`, so it doubles as the record of the
// session's last isolation mode when a respawn flips --worktrees (ntm-83dz).
func SessionHasWorktrees(projectPath, session string) bool {
	if projectPath == "" || session == "" {
		return false
	}
	sessionName, err := validateWorktreeComponent("session", session)
	if err != nil {
		return false
	}
	info, err := os.Stat(NewManager(projectPath, sessionName).sessionRoot())
	return err == nil && info.IsDir()
}

func validateWorktreeComponent(kind, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%s cannot be empty", kind)
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%s cannot be an absolute path: %q", kind, value)
	}
	if trimmed == "." || trimmed == ".." {
		return "", fmt.Errorf("%s cannot be %q", kind, trimmed)
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return "", fmt.Errorf("%s cannot contain path separators: %q", kind, value)
	}
	return trimmed, nil
}

func (m *WorktreeManager) buildWorktreeInfo(agentName string) (*WorktreeInfo, error) {
	sessionName, err := validateWorktreeComponent("session", m.session)
	if err != nil {
		return nil, err
	}
	agentName, err = validateWorktreeComponent("agent name", agentName)
	if err != nil {
		return nil, err
	}

	return &WorktreeInfo{
		AgentName:  agentName,
		Path:       filepath.Join(m.worktreesRoot(), sessionName, agentName),
		BranchName: fmt.Sprintf("ntm/%s/%s", sessionName, agentName),
		SessionID:  sessionName,
	}, nil
}

// AgentBranchNames includes agents whose checkout was removed while their
// branch was retained. Growing a session must not reuse that work.
func (m *WorktreeManager) AgentBranchNames(ctx context.Context) (map[string]bool, error) {
	session, err := validateWorktreeComponent("session", m.session)
	if err != nil {
		return nil, err
	}
	prefix := "refs/heads/ntm/" + session + "/"
	out, err := gitCombinedOutput(ctx, m.projectPath, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return nil, fmt.Errorf("listing managed branches: %w", err)
	}
	names := make(map[string]bool)
	for _, ref := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name, found := strings.CutPrefix(ref, prefix); found {
			names[name] = true
		}
	}
	return names, nil
}

// PreflightForAgent checks provisioning prerequisites before spawn mutates a
// session. It neither creates worktree directories nor initializes ownership
// files. This is a snapshot; CreateForAgent repeats checks while owning the
// repository fence at the mutation boundary.
func (m *WorktreeManager) PreflightForAgent(ctx context.Context, agentName string) error {
	if ctx == nil {
		return errors.New("worktree preflight requires a context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("worktree preflight canceled: %w", err)
	}
	if m == nil || strings.TrimSpace(m.projectPath) == "" {
		return errors.New("worktree preflight requires a project directory")
	}
	project, err := filepath.Abs(m.projectPath)
	if err != nil {
		return err
	}
	m = NewManager(project, m.session)
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	info, err := m.buildWorktreeInfo(agentName)
	if err != nil {
		return err
	}

	if output, err := gitCombinedOutput(ctx, m.projectPath, "check-ref-format", "refs/heads/"+info.BranchName); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("worktree preflight canceled: %w", ctxErr)
		}
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("invalid worktree branch %q: %s: %w", info.BranchName, detail, err)
	}
	if err := m.verifyWorktreeDirectories(info); err != nil {
		return fmt.Errorf("worktree path is not a directory or has been redirected: %w", err)
	}
	common, err := mergeCommonDirectory(ctx, m.projectPath)
	if err != nil {
		return err
	}
	if err := preflightMergeReadiness(ctx, common); err != nil {
		return err
	}

	stat, statErr := os.Stat(info.Path)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("worktree preflight canceled: %w", ctxErr)
	}
	switch {
	case statErr == nil:
		if !stat.IsDir() {
			return fmt.Errorf("worktree path exists but is not a directory: %s", info.Path)
		}
		valid, validErr := m.isValidWorktree(ctx, info.Path)
		if validErr != nil {
			return fmt.Errorf("inspect existing worktree registration at %s: %w", info.Path, validErr)
		}
		if !valid {
			return fmt.Errorf("worktree path exists but is not a valid git worktree: %s", info.Path)
		}
		currentBranch, branchErr := worktreeCurrentBranch(ctx, info.Path)
		if branchErr != nil {
			return fmt.Errorf("inspect existing worktree branch at %s: %w", info.Path, branchErr)
		}
		if currentBranch == "" {
			return fmt.Errorf("worktree path %s has detached HEAD; expected branch %q", info.Path, info.BranchName)
		}
		if currentBranch != info.BranchName {
			return fmt.Errorf(
				"worktree path %s already exists on branch %q; would collide with the new branch %q (likely cross-contamination; pass --worktree-name to disambiguate)",
				info.Path, currentBranch, info.BranchName,
			)
		}
		_, err := m.inspectWorktreeIdentity(ctx, info, common)
		return err
	case !errors.Is(statErr, os.ErrNotExist):
		return fmt.Errorf("stat worktree path %s: %w", info.Path, statErr)
	}

	ref := "refs/heads/" + info.BranchName
	output, branchErr := gitCombinedOutput(ctx, m.projectPath, "show-ref", "--verify", "--quiet", ref)
	if branchErr == nil {
		return fmt.Errorf("worktree branch %q already exists without its expected worktree path %s", info.BranchName, info.Path)
	}
	var exitErr *exec.ExitError
	if !errors.As(branchErr, &exitErr) || exitErr.ExitCode() != 1 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("worktree preflight canceled: %w", ctxErr)
		}
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			detail = branchErr.Error()
		}
		return fmt.Errorf("inspect worktree branch %q: %s: %w", info.BranchName, detail, branchErr)
	}
	// A missing branch is not enough: an old detached worktree may still
	// register this path. Do not discover that collision after spawn starts.
	registered, err := m.removalRegistered(ctx, info.Path)
	if err != nil {
		return err
	}
	if registered {
		return fmt.Errorf("worktree path %s is missing but remains registered; inspect before provisioning", info.Path)
	}
	return ctx.Err()
}

// CreateForAgent creates or reuses an agent checkout while holding the same
// repository ownership fence as merge, recovery, and destructive cleanup.
func (m *WorktreeManager) CreateForAgent(ctx context.Context, agentName string) (*WorktreeInfo, error) {
	if m == nil || strings.TrimSpace(m.projectPath) == "" {
		err := errors.New("worktree creation requires a project directory")
		info := &WorktreeInfo{AgentName: strings.TrimSpace(agentName), Error: err.Error()}
		if m != nil {
			info.SessionID = strings.TrimSpace(m.session)
		}
		return info, err
	}
	if ctx == nil {
		err := errors.New("worktree creation requires a context")
		return &WorktreeInfo{AgentName: strings.TrimSpace(agentName), SessionID: strings.TrimSpace(m.session), Error: err.Error()}, err
	}
	if err := ctx.Err(); err != nil {
		wrapped := fmt.Errorf("worktree creation canceled: %w", err)
		return &WorktreeInfo{AgentName: strings.TrimSpace(agentName), SessionID: strings.TrimSpace(m.session), Error: wrapped.Error()}, wrapped
	}
	// Resolve once without mutating the reusable manager. Passing a relative
	// worktree path to Git running inside that same relative project otherwise
	// resolves the project twice and can create the checkout in the wrong place.
	project, err := filepath.Abs(m.projectPath)
	if err != nil {
		return &WorktreeInfo{AgentName: strings.TrimSpace(agentName), SessionID: strings.TrimSpace(m.session), Error: err.Error()}, err
	}
	m = NewManager(project, m.session)
	info, err := m.buildWorktreeInfo(agentName)
	if err != nil {
		return &WorktreeInfo{
			AgentName: strings.TrimSpace(agentName),
			SessionID: strings.TrimSpace(m.session),
			Error:     err.Error(),
		}, err
	}
	worktreePath := info.Path
	fence, err := acquireMergeFence(ctx, m.projectPath)
	if err != nil {
		info.Error = fmt.Sprintf("acquire worktree creation ownership: %v", err)
		return info, fmt.Errorf("acquire worktree creation ownership: %w", err)
	}
	defer fence.close()
	// Neither creation nor reuse may launch an agent into checkout evidence
	// retained for an unresolved merge. Check before even creating directories.
	if err := fence.requireSettledMerge(); err != nil {
		info.Error = err.Error()
		return info, err
	}
	if err := m.verifyWorktreeDirectories(info); err != nil {
		info.Error = err.Error()
		return info, err
	}
	verifyOwnership := func() error {
		present, _, err := m.inspectRemoval(ctx, info, fence)
		if err != nil || !present {
			return errors.Join(err, errors.New("provisioned worktree ownership could not be verified"))
		}
		return nil
	}

	// Ensure the session-specific worktree directory exists.
	worktreeDir := filepath.Dir(worktreePath)
	if err := os.MkdirAll(worktreeDir, 0755); err != nil {
		info.Error = fmt.Sprintf("failed to create worktree directory: %v", err)
		return info, err
	}
	if err := ctx.Err(); err != nil {
		info.Error = fmt.Sprintf("worktree creation canceled: %v", err)
		return info, fmt.Errorf("worktree creation canceled: %w", err)
	}

	// Check if worktree already exists
	if stat, err := os.Stat(worktreePath); err == nil {
		if !stat.IsDir() {
			info.Error = "worktree path exists but is not a directory"
			return info, fmt.Errorf("worktree path exists but is not a directory: %s", worktreePath)
		}
		valid, validErr := m.isValidWorktree(ctx, worktreePath)
		if validErr != nil {
			info.Error = fmt.Sprintf("failed to inspect existing worktree registration: %v", validErr)
			return info, fmt.Errorf("inspect existing worktree registration at %s: %w", worktreePath, validErr)
		}
		if !valid {
			info.Error = "invalid or stale worktree"
			return info, fmt.Errorf("worktree path exists but is not a valid git worktree: %s", worktreePath)
		}
		// Defend against the silent-contamination scenario from #145: the
		// worktree path already exists, but a *different* prior spawn
		// created it under a different branch. Returning Created=false
		// here would silently hand the second spawn the first spawn's
		// checkout — that's exactly the cross-contamination the issue
		// reports. Compare the checked-out branch against what we'd have
		// created (`ntm/<session>/<agent>`); on mismatch, refuse loudly
		// so the caller has to either reuse the same agent name or pick
		// a non-colliding path. See ntm#145.
		currentBranch, branchErr := worktreeCurrentBranch(ctx, worktreePath)
		if branchErr != nil {
			info.Error = fmt.Sprintf("failed to inspect existing worktree branch: %v", branchErr)
			return info, fmt.Errorf("inspect existing worktree branch at %s: %w", worktreePath, branchErr)
		}
		if currentBranch == "" {
			info.Error = fmt.Sprintf("worktree path %s has detached HEAD; expected branch %q", worktreePath, info.BranchName)
			return info, errors.New(info.Error)
		}
		if currentBranch != info.BranchName {
			info.Error = fmt.Sprintf(
				"worktree path %s already exists on branch %q; would collide with the new branch %q (likely cross-contamination — see ntm#145; pass --worktree-name to disambiguate)",
				worktreePath, currentBranch, info.BranchName,
			)
			return info, errors.New(info.Error)
		}
		if err := verifyOwnership(); err != nil {
			info.Error = err.Error()
			return info, err
		}
		info.Created = false
		return info, nil
	} else if !os.IsNotExist(err) {
		info.Error = fmt.Sprintf("failed to stat worktree path: %v", err)
		return info, err
	}

	// Create the worktree with new branch
	if err := ctx.Err(); err != nil {
		info.Error = fmt.Sprintf("worktree creation canceled: %v", err)
		return info, fmt.Errorf("worktree creation canceled: %w", err)
	}
	output, err := gitCombinedOutput(ctx, m.projectPath, "worktree", "add", "-b", info.BranchName, worktreePath)
	if err != nil {
		// A wrapper can run the real `git worktree add` successfully and then
		// block until cancellation. Preserve the retained checkout in the
		// failure result instead of reporting an unmutated filesystem.
		info.Created = worktreePathProvisioned(worktreePath)
		if ctxErr := ctx.Err(); ctxErr != nil {
			info.Error = fmt.Sprintf("worktree creation canceled: %v", ctxErr)
			return info, fmt.Errorf("worktree creation canceled: %w", ctxErr)
		}
		info.Error = fmt.Sprintf("git worktree add failed: %v: %s", err, string(output))
		// Surface git's own diagnostics: a bare "exit status 128" is
		// undebuggable for the user (#222).
		if trimmed := strings.TrimSpace(string(output)); trimmed != "" {
			return info, fmt.Errorf("failed to create worktree: %w: %s", err, trimmed)
		}
		return info, fmt.Errorf("failed to create worktree: %w", err)
	}

	info.Created = true
	currentBranch, branchErr := worktreeCurrentBranch(ctx, worktreePath)
	if branchErr != nil {
		info.Error = fmt.Sprintf("failed to inspect created worktree branch: %v", branchErr)
		return info, fmt.Errorf("inspect created worktree branch at %s: %w", worktreePath, branchErr)
	}
	if currentBranch == "" {
		info.Error = fmt.Sprintf("created worktree path %s has detached HEAD; expected branch %q", worktreePath, info.BranchName)
		return info, errors.New(info.Error)
	}
	if currentBranch != info.BranchName {
		info.Error = fmt.Sprintf("created worktree path %s is on branch %q; expected %q", worktreePath, currentBranch, info.BranchName)
		return info, errors.New(info.Error)
	}
	if err := verifyOwnership(); err != nil {
		info.Error = err.Error()
		return info, err // Created remains true: retain and report partial mutation.
	}
	return info, nil
}

func worktreePathProvisioned(worktreePath string) bool {
	info, err := os.Stat(worktreePath)
	if err != nil || !info.IsDir() {
		return false
	}
	gitInfo, err := os.Stat(filepath.Join(worktreePath, ".git"))
	return err == nil && !gitInfo.IsDir()
}

// ListWorktrees returns information about all worktrees for the current session.
func (m *WorktreeManager) ListWorktrees(ctx context.Context) ([]*WorktreeInfo, error) {
	if ctx == nil {
		return nil, errors.New("list worktrees requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionName, err := validateWorktreeComponent("session", m.session)
	if err != nil {
		return nil, err
	}
	worktreesDir := filepath.Join(m.worktreesRoot(), sessionName)

	// Check if worktrees directory exists
	if _, err := os.Stat(worktreesDir); os.IsNotExist(err) {
		return []*WorktreeInfo{}, nil
	}

	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read worktrees directory: %w", err)
	}

	var worktrees []*WorktreeInfo
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !entry.IsDir() {
			continue
		}

		agentName := entry.Name()
		worktreePath := filepath.Join(worktreesDir, agentName)
		branchName := fmt.Sprintf("ntm/%s/%s", sessionName, agentName)

		info := &WorktreeInfo{
			AgentName:  agentName,
			Path:       worktreePath,
			BranchName: branchName,
			SessionID:  sessionName,
			Created:    true,
		}

		// Check if the worktree is still valid
		valid, validationErr := m.isValidWorktree(ctx, worktreePath)
		if validationErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, fmt.Errorf("inspect worktree registration at %s: %w", worktreePath, validationErr)
		}
		if !valid {
			info.Error = "invalid or stale worktree"
		}

		worktrees = append(worktrees, info)
	}

	return worktrees, nil
}

// MergeBack integrates a verified, conflict-free snapshot of committed agent
// work. It never switches the primary checkout or stashes an operator's edits.
// Optional expectations bind an earlier preview; both commit IDs are required.
func (m *WorktreeManager) MergeBack(ctx context.Context, agentName string, expectations ...MergeOptions) error {
	if ctx == nil {
		return errors.New("merge worktree requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	opts, err := mergeOptions(expectations)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	plan, err := m.PreviewMerge(ctx, agentName)
	if err != nil {
		return fmt.Errorf("merge preflight: %w", err)
	}
	if opts.ExpectedSource != "" && (opts.ExpectedSource != plan.SourceCommit || opts.ExpectedTarget != plan.TargetCommit) {
		return fmt.Errorf("%w: source or target differs from the supplied preview", ErrMergeSnapshotChanged)
	}
	if !plan.CanMerge {
		return fmt.Errorf("%w: %s; inspect worktrees merge --dry-run", ErrMergeUnsafe, strings.Join(plan.Blockers, ", "))
	}
	if plan.AlreadyMerged {
		return nil
	}
	return applyMergePreview(ctx, plan)
}

// RemovalRisk summarizes the work that removing a worktree would destroy.
//
// RemoveWorktree runs `git worktree remove --force` followed by `git branch -D`,
// so the force flag overrides the dirty-tree check, and -D overrides the merged
// check. Git's other refusals remain binding. Callers that can prompt
// should assess first and say what is about to be lost.
type RemovalRisk struct {
	// UncommittedFiles counts modified, staged, and untracked paths in the
	// worktree. Ignored files are excluded. `--force` deletes these outright.
	UncommittedFiles int
	// UnmergedCommits counts commits on the agent branch that are unreachable
	// from the repository's default branch — the same branch MergeBack merges
	// into. `branch -D` orphans these (recoverable only via reflog).
	UnmergedCommits int
}

// HasWork reports whether removal would destroy anything.
func (r RemovalRisk) HasWork() bool {
	return r.UncommittedFiles > 0 || r.UnmergedCommits > 0
}

// AssessRemovalRisk reports what RemoveWorktree would destroy for agentName.
//
// It never mutates the repository. An error means the risk could not be
// determined — callers must treat that as "unknown", never as "nothing at
// risk", since a silent zero here is exactly how work gets deleted unannounced.
func (m *WorktreeManager) AssessRemovalRisk(ctx context.Context, agentName string) (RemovalRisk, error) {
	var risk RemovalRisk
	if ctx == nil {
		return risk, errors.New("assessing worktree removal requires a context")
	}
	if err := ctx.Err(); err != nil {
		return risk, err
	}
	info, err := m.buildWorktreeInfo(agentName)
	if err != nil {
		return risk, err
	}

	// --untracked-files=all, not the default "normal": the default collapses an
	// untracked directory into a single `?? dir/` entry, so a worktree holding
	// fifty new files would be announced as one. A prompt that undercounts what
	// it is about to destroy is worse than no prompt.
	statusOut, err := gitOutput(ctx, info.Path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return risk, fmt.Errorf("inspect uncommitted changes in %s: %w", info.Path, err)
	}
	for _, line := range strings.Split(string(statusOut), "\n") {
		if strings.TrimSpace(line) != "" {
			risk.UncommittedFiles++
		}
	}

	defaultBranch, err := git.DefaultBranch(ctx, m.projectPath)
	if err != nil {
		return risk, fmt.Errorf("determine default branch for %s: %w", m.projectPath, err)
	}
	baseOID, err := mergeCommitAt(ctx, m.projectPath, "refs/heads/"+defaultBranch)
	if err != nil {
		baseOID, err = mergeCommitAt(ctx, m.projectPath, defaultBranch)
		if err != nil {
			return risk, fmt.Errorf("resolve default branch %s for %s: %w", defaultBranch, m.projectPath, err)
		}
	}
	branchOID, err := mergeCommitAt(ctx, m.projectPath, "refs/heads/"+info.BranchName)
	if err != nil {
		return risk, fmt.Errorf("resolve branch %s for %s: %w", info.BranchName, m.projectPath, err)
	}
	countOut, err := gitOutput(ctx, m.projectPath, "rev-list", "--count", "--end-of-options", baseOID+".."+branchOID, "--")
	if err != nil {
		return risk, fmt.Errorf("count commits on %s not merged into %s: %w", info.BranchName, defaultBranch, err)
	}
	unmerged, err := strconv.Atoi(strings.TrimSpace(string(countOut)))
	if err != nil {
		return risk, fmt.Errorf("parse unmerged commit count for %s: %w", info.BranchName, err)
	}
	risk.UnmergedCommits = unmerged

	return risk, nil
}

// removeWorktree runs under the repository fence held by RemoveWorktree or
// Cleanup. A Git refusal never authorizes filesystem fallback or branch cleanup.
func (m *WorktreeManager) removeWorktree(ctx context.Context, agentName string, fence *mergeFence) error {
	if ctx == nil {
		return errors.New("remove worktree requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fence == nil {
		return errors.New("worktree removal requires repository ownership")
	}
	if err := fence.requireSettledMerge(); err != nil {
		return err
	}
	info, err := m.buildWorktreeInfo(agentName)
	if err != nil {
		return err
	}
	worktreePath := info.Path
	branchName := info.BranchName
	present, tip, err := m.inspectRemoval(ctx, info, fence)
	if err != nil || !present {
		return err
	}

	// Remove the worktree
	output, err := gitCombinedOutput(ctx, m.projectPath, "worktree", "remove", worktreePath, "--force")
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("remove worktree %s canceled: %w", agentName, ctx.Err())
		}
		return fmt.Errorf("git refused removal of worktree %s: %w: %s; no filesystem fallback or branch deletion was attempted",
			agentName, err, strings.TrimSpace(string(output)))
	}

	// A wrapper may report success without removing anything. Do not advance
	// to the destructive branch step until the checkout is actually absent.
	if _, statErr := os.Lstat(worktreePath); !errors.Is(statErr, os.ErrNotExist) {
		if statErr != nil {
			return fmt.Errorf("verify removed worktree %s: %w", agentName, statErr)
		}
		return fmt.Errorf("worktree %s remains after git reported successful removal; branch retained", agentName)
	}

	// Preserve work committed while Git was removing the checkout. Independent
	// Git writers do not honor NTM's fence, so operators must still stop them.
	current, err := mergeCommitAt(ctx, m.projectPath, "refs/heads/"+branchName)
	if err != nil || current != tip {
		return errors.Join(err, fmt.Errorf("worktree branch %s changed during removal; branch retained for inspection", branchName))
	}
	if err := fence.requireSettledMerge(); err != nil {
		return err
	}
	registered, err := m.removalRegistered(ctx, worktreePath)
	if err != nil || registered {
		return errors.Join(err, fmt.Errorf("worktree %s registration remains after removal; branch retained", agentName))
	}

	// Delete the branch. A missing branch is harmless because removal is
	// intentionally idempotent, but any other deletion failure leaves a branch
	// that will block a future worktree creation for this agent.
	if branchErr := gitRun(ctx, m.projectPath, "branch", "-D", branchName); branchErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("remove worktree %s canceled before branch cleanup: %w", agentName, ctx.Err())
		}

		refErr := gitRun(ctx, m.projectPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName)
		if refErr == nil {
			return fmt.Errorf("delete worktree branch %s after removing %s: %w", branchName, agentName, branchErr)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("remove worktree %s canceled while checking branch cleanup: %w", agentName, ctx.Err())
		}
		var exitErr *exec.ExitError
		if !errors.As(refErr, &exitErr) || exitErr.ExitCode() != 1 {
			return fmt.Errorf("verify worktree branch %s after failed deletion: %w", branchName, refErr)
		}
	}
	refErr := gitRun(ctx, m.projectPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branchName)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErr *exec.ExitError
	if !errors.As(refErr, &exitErr) || exitErr.ExitCode() != 1 {
		return errors.Join(refErr, fmt.Errorf("worktree branch %s deletion is unverified; inspect before retrying", branchName))
	}

	return nil
}

// Cleanup removes all worktrees for the current session.
func (m *WorktreeManager) Cleanup(ctx context.Context) error {
	if ctx == nil {
		return errors.New("cleanup requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m, err := m.removalScope()
	if err != nil {
		return err
	}
	sessionName, err := validateWorktreeComponent("session", m.session)
	if err != nil {
		return err
	}

	isRepo, err := git.IsGitRepository(ctx, m.projectPath)
	if err != nil {
		return fmt.Errorf("cleanup errors: validate git repository %s: %w", m.projectPath, err)
	}
	var fence *mergeFence
	if isRepo {
		// One fence spans listing, removal, and empty-directory cleanup so a
		// concurrent CreateForAgent cannot race directory removal.
		fence, err = acquireMergeFence(ctx, m.projectPath)
		if err != nil {
			return fmt.Errorf("cleanup errors: %w", err)
		}
		defer fence.close()
		if err := fence.requireSettledMerge(); err != nil {
			return fmt.Errorf("cleanup errors: %w", err)
		}
	}

	worktrees, err := m.ListWorktrees(ctx)
	if err != nil {
		return fmt.Errorf("failed to list worktrees for cleanup: %w", err)
	}
	var failures []error
	for _, wt := range worktrees {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("cleanup canceled before removing worktree %s: %w", wt.AgentName, err)
		}
		if err := m.removeWorktree(ctx, wt.AgentName, fence); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("cleanup canceled while removing worktree %s: %w", wt.AgentName, ctx.Err())
			}
			failures = append(failures, fmt.Errorf("failed to remove worktree %s: %w", wt.AgentName, err))
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup canceled before directory cleanup: %w", err)
	}

	// Remove the session directory if empty, then the shared root if it is empty too.
	sessionDir := filepath.Join(m.worktreesRoot(), sessionName)
	if entries, err := os.ReadDir(sessionDir); err == nil && len(entries) == 0 {
		_ = os.Remove(sessionDir) // Ignore error for optional cleanup
	}
	worktreesDir := m.worktreesRoot()
	if entries, err := os.ReadDir(worktreesDir); err == nil && len(entries) == 0 {
		_ = os.Remove(worktreesDir) // Ignore error for optional cleanup
	}

	if len(failures) > 0 {
		return fmt.Errorf("cleanup errors: %w", errors.Join(failures...))
	}

	return nil
}

// isValidWorktree checks if a worktree path is still valid
func (m *WorktreeManager) isValidWorktree(ctx context.Context, worktreePath string) (bool, error) {
	if ctx == nil {
		return false, errors.New("worktree validation requires a context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Check if .git file exists (worktrees have a .git file pointing to the main repo)
	gitPath := filepath.Join(worktreePath, ".git")
	if _, err := os.Stat(gitPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("inspect worktree git file %s: %w", gitPath, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Check if it's recognized by git worktree list
	output, err := gitOutput(ctx, m.projectPath, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}

	return worktreeListed(output, worktreePath), nil
}

// worktreeCurrentBranch reads the checked-out branch name for the worktree
// at the given path. Returns "" with no error only for detached HEAD.
func worktreeCurrentBranch(ctx context.Context, worktreePath string) (string, error) {
	output, err := gitOutput(ctx, worktreePath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(strings.TrimSpace(string(output))) == 0 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func worktreeListed(output []byte, worktreePath string) bool {
	// macOS resolves /var/folders/... to /private/var/folders/... when
	// git emits worktree paths; the caller usually passes the
	// pre-resolved form. Normalise both sides via EvalSymlinks so the
	// comparison survives the substitution.
	target := canonicalisePath(worktreePath)
	for _, line := range strings.Split(string(output), "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		listed := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		if listed == "" {
			continue
		}
		if canonicalisePath(listed) == target {
			return true
		}
	}
	return false
}

// canonicalisePath returns filepath.Clean(p) with all existing symlinks
// resolved. If the path or an ancestor doesn't exist, it canonicalises
// the deepest ancestor that does and re-attaches the missing tail —
// this keeps comparisons stable across the macOS /var → /private/var
// substitution even for not-yet-created worktree paths.
func canonicalisePath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	dir := clean
	missing := ""
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			if missing == "" {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(filepath.Join(resolved, missing))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return clean
		}
		base := filepath.Base(dir)
		if missing == "" {
			missing = base
		} else {
			missing = filepath.Join(base, missing)
		}
		dir = parent
	}
}

// GetWorktreeForAgent returns worktree information for a specific agent
func (m *WorktreeManager) GetWorktreeForAgent(ctx context.Context, agentName string) (*WorktreeInfo, error) {
	if ctx == nil {
		err := errors.New("worktree lookup requires a context")
		return &WorktreeInfo{AgentName: strings.TrimSpace(agentName), SessionID: strings.TrimSpace(m.session), Error: err.Error()}, err
	}
	if err := ctx.Err(); err != nil {
		wrapped := fmt.Errorf("worktree lookup canceled: %w", err)
		return &WorktreeInfo{AgentName: strings.TrimSpace(agentName), SessionID: strings.TrimSpace(m.session), Error: wrapped.Error()}, wrapped
	}
	info, err := m.buildWorktreeInfo(agentName)
	if err != nil {
		return &WorktreeInfo{
			AgentName: strings.TrimSpace(agentName),
			SessionID: strings.TrimSpace(m.session),
			Error:     err.Error(),
		}, err
	}
	worktreePath := info.Path

	// Check if worktree exists
	stat, err := os.Stat(worktreePath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		info.Error = fmt.Sprintf("worktree lookup canceled: %v", ctxErr)
		return info, fmt.Errorf("worktree lookup canceled: %w", ctxErr)
	}
	if os.IsNotExist(err) {
		info.Created = false
		info.Error = "worktree does not exist"
		return info, nil
	}
	if err != nil {
		info.Error = fmt.Sprintf("failed to stat worktree path: %v", err)
		return info, err
	}

	info.Created = true
	if !stat.IsDir() {
		info.Error = "worktree path exists but is not a directory"
		return info, nil
	}
	valid, validErr := m.isValidWorktree(ctx, worktreePath)
	if validErr != nil {
		info.Error = fmt.Sprintf("failed to inspect worktree registration: %v", validErr)
		return info, fmt.Errorf("inspect worktree registration at %s: %w", worktreePath, validErr)
	}
	if !valid {
		info.Error = "invalid or stale worktree"
		return info, nil
	}
	currentBranch, branchErr := worktreeCurrentBranch(ctx, worktreePath)
	if branchErr != nil {
		info.Error = fmt.Sprintf("failed to inspect worktree branch: %v", branchErr)
		return info, fmt.Errorf("inspect worktree branch at %s: %w", worktreePath, branchErr)
	}
	if currentBranch == "" {
		info.Error = fmt.Sprintf("worktree has detached HEAD; expected branch %q", info.BranchName)
		return info, nil
	}
	if currentBranch != info.BranchName {
		info.Error = fmt.Sprintf("worktree is on branch %q; expected %q", currentBranch, info.BranchName)
	}

	return info, nil
}

// Prune removes stale Git worktree administrative files for directories that no
// longer exist on disk. When dryRun is true, it previews prunable entries
// without modifying repository metadata.
func (m *WorktreeManager) Prune(ctx context.Context, dryRun bool) (string, error) {
	if ctx == nil {
		return "", errors.New("prune worktrees requires a context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	isRepo, err := git.IsGitRepository(ctx, m.projectPath)
	if err != nil {
		return "", fmt.Errorf("validate git repository %s: %w", m.projectPath, err)
	}
	if !isRepo {
		return "", fmt.Errorf("not a git repository: %s", m.projectPath)
	}

	if !dryRun {
		fence, err := acquireMergeFence(ctx, m.projectPath)
		if err != nil {
			return "", fmt.Errorf("prune worktrees: %w", err)
		}
		defer fence.close()
		if err := fence.requireSettledMerge(); err != nil {
			return "", fmt.Errorf("prune worktrees: %w", err)
		}
	}

	args := []string{"worktree", "prune", "-v"}
	if dryRun {
		args = []string{"worktree", "prune", "--dry-run", "-v"}
	}
	out, err := gitCombinedOutput(ctx, m.projectPath, args...)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("prune worktrees canceled: %w", ctx.Err())
		}
		return "", fmt.Errorf("git worktree prune failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
