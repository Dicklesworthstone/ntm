package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/privacy"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Capturer handles capturing session state for checkpoints.
type Capturer struct {
	storage *Storage
	// client overrides tmux.DefaultClient when non-nil. Production callers
	// leave it nil; tests inject a per-test client to avoid mutating globals.
	client *tmux.Client
}

func (c *Capturer) tmuxClient() *tmux.Client {
	if c != nil && c.client != nil {
		return c.client
	}
	return tmux.DefaultClient
}

// NewCapturer creates a new Capturer with the default storage.
func NewCapturer() *Capturer {
	return &Capturer{
		storage: NewStorage(),
	}
}

// NewCapturerWithStorage creates a Capturer with a custom storage.
func NewCapturerWithStorage(storage *Storage) *Capturer {
	return &Capturer{
		storage: storage,
	}
}

// Create creates a new checkpoint for the given session.
func (c *Capturer) Create(sessionName, name string, opts ...CheckpointOption) (*Checkpoint, error) {
	options := defaultOptions()
	for _, opt := range opts {
		opt(&options)
	}
	if options.captureUntracked && !options.captureGit {
		return nil, fmt.Errorf("including untracked files requires git capture")
	}

	// Check privacy mode before creating checkpoint
	if err := privacy.GetDefaultManager().CanPersist(sessionName, privacy.OpCheckpoint); err != nil {
		return nil, fmt.Errorf("checkpoint blocked: %w", err)
	}

	client := c.tmuxClient()

	// Check session exists
	if !client.SessionExists(sessionName) {
		return nil, fmt.Errorf("session %q does not exist", sessionName)
	}

	// Generate checkpoint ID
	checkpointID := GenerateID(name)

	// Get working directory from session. An unresolvable directory is
	// recorded on the checkpoint instead of silently degrading to clean
	// defaults (ntm#310).
	workingDir, workingDirErr := c.getSessionDir(sessionName)
	if workingDirErr != nil {
		workingDir = ""
		slog.Warn("failed to resolve session working directory; git state will not be captured", "session", sessionName, "error", workingDirErr)
	}

	// Capture session state
	sessionState, err := c.captureSessionState(sessionName)
	if err != nil {
		return nil, fmt.Errorf("capturing session state: %w", err)
	}

	// Create checkpoint structure
	cp := &Checkpoint{
		Version:     CurrentVersion,
		ID:          checkpointID,
		Name:        name,
		Description: options.description,
		SessionName: sessionName,
		RemoteHost:  client.Remote,
		WorkingDir:  workingDir,
		CreatedAt:   time.Now(),
		Session:     sessionState,
		Git:         gitStateNotCaptured(options.captureGit, workingDirErr),
		PaneCount:   len(sessionState.Panes),
	}
	if workingDirErr != nil {
		cp.WorkingDirError = workingDirErr.Error()
	}
	if options.captureGit && cp.RemoteHost != "" {
		cp.Git = GitState{SkipReason: GitSkipRemoteHost, SkipDetail: "run checkpoint save on the SSH host to capture its Git state"}
	}

	// Keep the entire capture private until the final metadata seals the Git
	// and scrollback payloads. Concurrent latest/restore must see only a
	// previously completed checkpoint or this completed one.
	if err := c.storage.publishCapture(cp, func(staged *Capturer) {
		staged.client = c.client
		staged.collectArtifacts(cp, options)
	}); err != nil {
		return nil, err
	}
	if options.captureUntracked && !cp.Git.Captured {
		// Preserve the useful session checkpoint, but do not report success
		// for an explicitly requested code snapshot that could not be made.
		return cp, fmt.Errorf("checkpoint %s saved without requested git files: %s", cp.ID, DescribeGitUnavailable(cp))
	}

	return cp, nil
}

func (c *Capturer) collectArtifacts(cp *Checkpoint, options checkpointOptions) {
	sessionName, checkpointID, workingDir := cp.SessionName, cp.ID, cp.WorkingDir
	// Capture pane scrollback with compression support
	scrollbackConfig := ScrollbackConfig{
		Lines:     options.scrollbackLines,
		Compress:  options.scrollbackCompress,
		MaxSizeMB: options.scrollbackMaxSizeMB,
		Timeout:   30 * time.Second,
	}
	if !options.captureScrollback {
		recordScrollbackNotCaptured(cp)
	} else if err := c.captureScrollbackEnhanced(cp, scrollbackConfig); err != nil {
		// Non-fatal, continue
		slog.Warn("failed to capture some scrollback", "error", err)
	}

	// Capture git state if enabled and the working directory resolved. A
	// failed capture is recorded as such rather than left looking clean.
	if options.captureGit && workingDir != "" && cp.RemoteHost == "" {
		gitState, err := c.captureGitState(workingDir, sessionName, checkpointID, options.captureUntracked)
		if err != nil {
			slog.Warn("failed to capture git state", "error", err)
			cp.Git = GitState{SkipReason: GitSkipCaptureFailed, SkipDetail: err.Error()}
		} else {
			cp.Git = gitState
		}
	}

	// Capture assignment state if enabled (bd-32ck)
	if options.captureAssignments && cp.RemoteHost == "" {
		assignments, err := c.captureAssignments(sessionName)
		if err != nil {
			slog.Warn("failed to capture assignments", "error", err)
		} else if len(assignments) > 0 {
			cp.Assignments = assignments
		}
	}

	// Capture BV snapshot if enabled (bd-32ck)
	if options.captureBVSnapshot && workingDir != "" && cp.RemoteHost == "" {
		bvSnapshot, err := c.captureBVSnapshot(workingDir)
		if err != nil {
			slog.Warn("failed to capture BV snapshot", "error", err)
		} else if bvSnapshot != nil {
			cp.BVSummary = bvSnapshot
		}
	}
}

// publishCapture builds a private Storage on the destination filesystem so the
// normal artifact writers, encryption, and checksum validation still apply.
func (s *Storage) publishCapture(cp *Checkpoint, collect func(*Capturer)) error {
	target, err := s.safeCheckpointDir(cp.SessionName, cp.ID)
	if err != nil {
		return err
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return fmt.Errorf("creating checkpoint session directory: %w", err)
	}
	// Hidden names cannot be checkpoint IDs, even if capture is interrupted.
	stage, err := os.MkdirTemp(parent, ".ntm-capture-*")
	if err != nil {
		return fmt.Errorf("creating private checkpoint directory: %w", err)
	}
	defer os.RemoveAll(stage)

	staged := &Storage{BaseDir: stage}
	source, err := staged.safeCheckpointDir(cp.SessionName, cp.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(source, 0700); err != nil {
		return fmt.Errorf("preparing checkpoint capture: %w", err)
	}
	collect(NewCapturerWithStorage(staged))
	if err := staged.Save(cp); err != nil {
		return fmt.Errorf("sealing checkpoint: %w", err)
	}
	if err := os.Rename(source, target); err != nil {
		return fmt.Errorf("publishing checkpoint: %w", err)
	}
	return nil
}

// captureSessionState captures the current state of a tmux session.
func (c *Capturer) captureSessionState(sessionName string) (SessionState, error) {
	client := c.tmuxClient()
	panes, err := client.GetPanes(sessionName)
	if err != nil {
		return SessionState{}, fmt.Errorf("getting panes: %w", err)
	}

	var paneStates []PaneState
	activeIndex := 0

	for i, p := range panes {
		state := FromTmuxPane(p)
		// Physical pane IDs keep worktree attribution independent of whichever
		// pane the operator selects while a checkpoint is being captured. A live
		// pane with an unreadable directory must not become a lossy successful
		// backup that later sends its agent into the session's other worktree.
		if !p.Dead {
			directory, err := c.getPaneDir(p.ID)
			if err != nil {
				return SessionState{}, fmt.Errorf("reading pane %s working directory: %w", p.ID, err)
			}
			state.WorkingDir = directory
		}
		// A pane-local launch record survives wrapper execs and foreground
		// command changes. Absence is legitimate for older/external panes;
		// a present but unreadable record must not silently become a lossy
		// checkpoint that appears to preserve the agent's configuration.
		if agentType := tmux.ParsePaneAgentTypeOption(string(p.Type)); agentType != tmux.AgentUnknown && agentType != tmux.AgentUser {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			launchSpec, err := client.ReadPaneLaunchSpecContext(ctx, p.ID)
			cancel()
			if err != nil {
				return SessionState{}, fmt.Errorf("reading pane %s launch specification: %w", p.ID, err)
			}
			if launchSpec != nil {
				if err := launchSpec.Validate(agentType); err != nil {
					return SessionState{}, fmt.Errorf("pane %s launch specification: %w", p.ID, err)
				}
				state.LaunchSpec = launchSpec
			}
		}
		if p.Active {
			activeIndex = i
		}
		paneStates = append(paneStates, state)
	}

	activePaneID, err := c.getSessionActivePaneID(sessionName)
	if err != nil {
		slog.Warn("failed to capture selected pane id, falling back to pane_active", "session", sessionName, "error", err)
	} else {
		for i := range paneStates {
			if paneStates[i].ID == activePaneID {
				activeIndex = i
				break
			}
		}
	}

	windowLayouts, err := c.getSessionWindowLayouts(sessionName)
	layout := legacyLayoutFromWindowLayouts(windowLayouts)
	if err != nil {
		slog.Warn("failed to capture per-window session layouts", "session", sessionName, "error", err)
		if canUseLegacyLayoutFallback(paneStates) {
			layout, err = c.getSessionLayout(sessionName)
			if err != nil {
				slog.Warn("failed to capture legacy session layout fallback", "session", sessionName, "error", err)
				layout = ""
			}
		} else {
			slog.Warn("skipping legacy layout fallback for multi-window session", "session", sessionName)
			layout = ""
		}
	}

	return SessionState{
		Panes:           paneStates,
		Layout:          layout,
		WindowLayouts:   windowLayouts,
		ActivePaneIndex: activeIndex,
	}, nil
}

// gitStateNotCaptured describes why git capture did not run before it was
// attempted: disabled by option, or no working directory to run it in.
func gitStateNotCaptured(captureEnabled bool, workingDirErr error) GitState {
	if !captureEnabled {
		return GitState{SkipReason: GitSkipDisabled}
	}
	if workingDirErr != nil {
		return GitState{SkipReason: GitSkipWorkingDirUnavailable, SkipDetail: workingDirErr.Error()}
	}
	return GitState{}
}

// captureGitState captures the git repository state.
func (c *Capturer) captureGitState(workingDir, sessionName, checkpointID string, includeUntracked bool) (GitState, error) {
	state := GitState{}

	// Check if it's a git repository
	if !isGitRepo(workingDir) {
		state.SkipReason = GitSkipNotRepository
		return state, nil
	}
	state.Captured = true

	// Get current branch
	branch, err := gitCommand(workingDir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return state, fmt.Errorf("getting git branch: %w", err)
	}
	state.Branch = strings.TrimSpace(branch)

	// Get current commit
	commit, err := gitCommand(workingDir, "rev-parse", "HEAD")
	if err != nil {
		return state, fmt.Errorf("getting git commit: %w", err)
	}
	state.Commit = strings.TrimSpace(commit)

	// Get status counts
	status, err := gitCommand(workingDir, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return state, fmt.Errorf("getting git status: %w", err)
	}
	state.StagedCount, state.UnstagedCount, state.UntrackedCount = parseGitStatus(status)
	state.IsDirty = (state.StagedCount + state.UnstagedCount + state.UntrackedCount) > 0

	// Save git status text
	statusText, _ := gitCommand(workingDir, "status")
	if statusText != "" {
		if err := c.storage.SaveGitStatus(sessionName, checkpointID, statusText); err != nil {
			slog.Warn("failed to save git status text", "error", err)
		} else {
			state.StatusFile = GitStatusFile
		}
	}

	if state.UntrackedCount > 0 && !includeUntracked {
		slog.Warn("untracked files will not be captured in git patch; use --include-untracked to preserve them", "count", state.UntrackedCount)
	}

	// Pin the base to the recorded commit. Capture even after a clean status
	// observation: another agent can have written files since that query.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	snapshot, err := captureWorkingTreePatch(ctx, workingDir, state.Commit, gitPatchCaptureOptions{
		IncludeUntracked: includeUntracked,
		MaxBytes:         MaxGitOutputBytes,
	})
	if err != nil {
		return state, fmt.Errorf("capturing git patch: %w", err)
	}
	if snapshot.Patch != "" {
		// Write only a complete snapshot. Output-limit, read and selection
		// failures above must not publish a plausible-looking partial patch.
		if err := c.storage.SaveGitPatch(sessionName, checkpointID, snapshot.Patch); err != nil {
			return state, fmt.Errorf("saving git patch: %w", err)
		}
		state.PatchFile = GitPatchFile
		state.IsDirty = true
	}
	state.UntrackedCaptured = snapshot.UntrackedCaptured
	if includeUntracked {
		state.UntrackedCount = snapshot.UntrackedCaptured
	}

	return state, nil
}

// getSessionDir gets the working directory of the session's active pane.
//
// The target must be the pane-qualified exact form (`=name:`): `display-message
// -p -t =name` exits 0 with empty output on tmux 3.4/3.6a, which used to be
// recorded as an empty working_dir with Git capture silently skipped (ntm#310).
//
// On Linux, tmux resolves `#{pane_current_path}` via `/proc/<pane_pid>/cwd`.
// Immediately after `new-session -d -c dir` or `new-window -c dir`, the tmux
// server has forked `pane_pid` (`#{pane_current_command}` is still `tmux`) but
// the child may not yet have executed `chdir(dir)` + `execve(shell)`, temporarily
// exposing the tmux server's own working directory. Waiting briefly while the
// pane command is still `tmux` ensures we observe the pane's actual directory
// without breaking mock tmux scripts (which return empty for unknown formats)
// or nested tmux clients (which settle to their own cwd once the bound expires).
// An empty answer is an error here so callers cannot mistake it for a path.
func (c *Capturer) getSessionDir(sessionName string) (string, error) {
	return c.getPaneDir(tmux.SessionPaneTarget(sessionName))
}

func (c *Capturer) getPaneDir(target string) (string, error) {
	client := c.tmuxClient()
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		cmdOut, err := client.Run("display-message", "-p", "-t", target, "#{pane_current_command}")
		if err != nil {
			return "", err
		}
		cmd := strings.TrimSpace(cmdOut)
		if cmd != "tmux" && !strings.HasPrefix(cmd, "tmux:") && !strings.HasPrefix(cmd, "tmux ") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	out, err := client.Run("display-message", "-p", "-t", target, "#{pane_current_path}")
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(out)
	if dir == "" {
		return "", fmt.Errorf("tmux reported no current path for pane %s", target)
	}
	if err := validateCheckpointDirectoryPath(dir, client.Remote != ""); err != nil {
		return "", err
	}
	return dir, nil
}

// getSessionLayout gets the tmux layout string for the session's current
// window (pane-qualified exact target; see getSessionDir).
func (c *Capturer) getSessionLayout(sessionName string) (string, error) {
	return c.tmuxClient().Run("display-message", "-p", "-t", tmux.SessionPaneTarget(sessionName), "#{window_layout}")
}

func (c *Capturer) getSessionWindowLayouts(sessionName string) ([]WindowLayoutState, error) {
	out, err := c.tmuxClient().Run("list-windows", "-t", tmux.TargetSession(sessionName), "-F", "#{window_index}\t#{window_layout}")
	if err != nil {
		return nil, err
	}

	var layouts []WindowLayoutState
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("unexpected window layout format: %q", line)
		}
		windowIndex, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			return nil, fmt.Errorf("parsing window index %q: %w", parts[0], err)
		}
		layout := strings.TrimSpace(parts[1])
		if layout == "" {
			continue
		}
		layouts = append(layouts, WindowLayoutState{
			WindowIndex: windowIndex,
			Layout:      layout,
		})
	}
	sortWindowLayouts(layouts)
	return layouts, nil
}

func canUseLegacyLayoutFallback(panes []PaneState) bool {
	return len(sessionWindowIndexesFromPanes(panes)) <= 1
}

func (c *Capturer) getSessionActivePaneID(sessionName string) (string, error) {
	// `-t =name` resolves for most commands, but `display-message -p` on tmux
	// 3.6 answers it with exit 0 and EMPTY output, which silently left the
	// pane_active fallback (the last window's active pane) in charge. The
	// `=name:` form resolves to the session's current window and its pane.
	paneID, err := c.tmuxClient().Run("display-message", "-p", "-t", tmux.SessionPaneTarget(sessionName), "#{pane_id}")
	if err != nil {
		return "", err
	}
	paneID = strings.TrimSpace(paneID)
	if paneID == "" {
		return "", fmt.Errorf("tmux reported no selected pane for session %s", sessionName)
	}
	return paneID, nil
}

// isGitRepo checks if a directory is a git repository.
func isGitRepo(dir string) bool {
	gitDir := filepath.Join(dir, ".git")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return isGitRepoWithCommand(ctx, "git", dir, gitDir)
}

func isGitRepoWithCommand(ctx context.Context, gitPath, dir, gitDir string) bool {
	cmd := exec.CommandContext(ctx, gitPath, "-C", dir, "rev-parse", "--git-dir")
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run() == nil || fileExists(gitDir)
}

// MaxGitOutputBytes limits the size of git command output to prevent OOM.
// 10MB is sufficient for most status/diff operations while preventing abuse.
const MaxGitOutputBytes = 10 * 1024 * 1024

// gitCommand runs a git command in the specified directory with output size limit.
func gitCommand(dir string, args ...string) (string, error) {
	allArgs := append([]string{"-C", dir}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", allArgs...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return runGitCommand(cmd, ctx, args...)
}

const maxGitStderrBytes = 64 * 1024

type boundedStderrBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedStderrBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return origLen, nil
}

func (b *boundedStderrBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "... (stderr truncated)"
	}
	return b.buf.String()
}

// runGitCommand captures a started git command's output while ensuring that
// every started process is reaped, including when output exceeds the limit.
func runGitCommand(cmd *exec.Cmd, ctx context.Context, args ...string) (string, error) {
	cmd.WaitDelay = 2 * time.Second

	// Capture stderr separately with a fixed memory cap for error reporting.
	stderr := &boundedStderrBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr

	stdout := &limitedGitOutput{cmd: cmd, limit: MaxGitOutputBytes}
	cmd.Stdout = stdout

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting git %s: %w", strings.Join(args, " "), err)
	}

	if err := cmd.Wait(); err != nil {
		if stdout.exceeded {
			return "", fmt.Errorf("git output exceeded limit of %d bytes", MaxGitOutputBytes)
		}
		// Verify context error first
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("git command timed out")
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			return "", fmt.Errorf("git command output did not close: %w", err)
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}

	return stdout.String(), nil
}

// limitedGitOutput bounds git stdout while allowing Cmd.Wait to enforce
// WaitDelay if a child keeps the inherited stdout descriptor open. Returning
// an error from Write alone would leave a still-running git command blocked on
// its pipe, so the process is killed as soon as the limit is exceeded.
type limitedGitOutput struct {
	output   bytes.Buffer
	cmd      *exec.Cmd
	limit    int
	exceeded bool
}

func (w *limitedGitOutput) Write(data []byte) (int, error) {
	if w.output.Len()+len(data) > w.limit {
		w.exceeded = true
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		return 0, fmt.Errorf("git output exceeded limit")
	}
	return w.output.Write(data)
}

func (w *limitedGitOutput) String() string {
	return w.output.String()
}

// parseGitStatus parses git status --porcelain output.
func parseGitStatus(status string) (staged, unstaged, untracked int) {
	// Only trim trailing newlines, not leading spaces which are significant in porcelain format
	lines := strings.Split(strings.TrimRight(status, "\n"), "\n")
	for _, line := range lines {
		if len(line) < 2 {
			continue
		}
		// First char is index status, second is worktree status
		indexStatus := line[0]
		worktreeStatus := line[1]

		switch {
		case line[0:2] == "??":
			untracked++
		case indexStatus != ' ' && indexStatus != '?':
			staged++
		}

		if worktreeStatus != ' ' && worktreeStatus != '?' && indexStatus != '?' {
			unstaged++
		}
	}
	return
}

// countLines counts the number of lines in a string.
// Empty strings return 0, trailing newlines don't count as extra lines.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	// Remove trailing newline to avoid counting an empty final line
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return 0 // String was just a newline
	}
	return len(strings.Split(s, "\n"))
}

// fileExists checks if a path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// FindByPattern finds checkpoints matching a pattern (prefix match or exact).
func (c *Capturer) FindByPattern(sessionName, pattern string) ([]*Checkpoint, error) {
	all, err := c.storage.List(sessionName)
	if err != nil {
		return nil, err
	}

	var matches []*Checkpoint
	for _, cp := range all {
		// Match by ID prefix or name
		if strings.HasPrefix(cp.ID, pattern) ||
			strings.EqualFold(cp.Name, pattern) ||
			matchWildcard(cp.Name, pattern) {
			matches = append(matches, cp)
		}
	}

	return matches, nil
}

// matchWildcard performs simple wildcard matching (* only).
func matchWildcard(s, pattern string) bool {
	if !strings.Contains(pattern, "*") {
		return strings.EqualFold(s, pattern)
	}

	// Convert to regex
	regexPattern := "(?i)^" + regexp.QuoteMeta(pattern) + "$"
	regexPattern = strings.ReplaceAll(regexPattern, `\*`, ".*")

	matched, _ := regexp.MatchString(regexPattern, s)
	return matched
}

// GetLatest returns the most recent checkpoint for a session.
func (c *Capturer) GetLatest(sessionName string) (*Checkpoint, error) {
	return c.storage.GetLatest(sessionName)
}

// GetByIndex returns the Nth most recent checkpoint (1-indexed, 1 = latest).
func (c *Capturer) GetByIndex(sessionName string, index int) (*Checkpoint, error) {
	return c.storage.getByRecentIndex(sessionName, index)
}

// ParseCheckpointRef parses a checkpoint reference which can be:
// - A checkpoint ID (timestamp-name)
// - A checkpoint name
// - "~N" for Nth most recent (e.g., "~1" = latest, "~2" = second latest)
// - "last" or "latest" for the most recent
func (c *Capturer) ParseCheckpointRef(sessionName, ref string) (*Checkpoint, error) {
	ref = strings.TrimSpace(ref)

	// Handle special keywords
	switch strings.ToLower(ref) {
	case "last", "latest", "~1", "~":
		return c.GetLatest(sessionName)
	}

	// Handle ~N notation
	if strings.HasPrefix(ref, "~") {
		indexStr := strings.TrimPrefix(ref, "~")
		index, err := strconv.Atoi(indexStr)
		if err != nil {
			return nil, fmt.Errorf("invalid checkpoint reference: %s", ref)
		}
		return c.GetByIndex(sessionName, index)
	}

	// For syntactically valid checkpoint IDs, prefer exact on-disk resolution.
	// This fails closed for broken paths like symlinks or files instead of
	// silently dropping into tolerant pattern matching.
	if err := validateCheckpointID(ref); err == nil {
		exists, err := c.storage.HasCheckpointPath(sessionName, ref)
		if err != nil {
			return nil, err
		}
		if exists {
			return c.storage.Load(sessionName, ref)
		}
	}

	// Try pattern match
	matches, err := c.FindByPattern(sessionName, ref)
	if err != nil {
		return nil, err
	}

	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no checkpoint found matching: %s", ref)
	case 1:
		return matches[0], nil
	default:
		return nil, fmt.Errorf("ambiguous checkpoint reference %q matches %d checkpoints", ref, len(matches))
	}
}

// captureAssignments captures bead-to-agent assignment state for a session (bd-32ck).
func (c *Capturer) captureAssignments(sessionName string) ([]AssignmentSnapshot, error) {
	store, err := assignment.LoadStore(sessionName)
	if err != nil {
		return nil, fmt.Errorf("loading assignment store: %w", err)
	}

	active := store.ListActive()
	if len(active) == 0 {
		return nil, nil
	}

	snapshots := make([]AssignmentSnapshot, 0, len(active))
	for _, a := range active {
		snapshots = append(snapshots, AssignmentSnapshot{
			BeadID:     a.BeadID,
			BeadTitle:  a.BeadTitle,
			Pane:       a.Pane,
			AgentType:  a.AgentType,
			AgentName:  a.AgentName,
			Status:     string(a.Status),
			AssignedAt: a.AssignedAt,
		})
	}

	return snapshots, nil
}

// captureBVSnapshot captures BV triage summary at checkpoint time (bd-32ck).
func (c *Capturer) captureBVSnapshot(workingDir string) (*BVSnapshot, error) {
	quickRef, err := bv.GetTriageQuickRef(workingDir)
	if err != nil {
		return nil, fmt.Errorf("getting triage quick ref: %w", err)
	}
	if quickRef == nil {
		return nil, nil
	}

	// Extract top pick IDs
	var topPicks []string
	for _, pick := range quickRef.TopPicks {
		topPicks = append(topPicks, pick.ID)
	}

	return &BVSnapshot{
		OpenCount:       quickRef.OpenCount,
		ActionableCount: quickRef.ActionableCount,
		BlockedCount:    quickRef.BlockedCount,
		InProgressCount: quickRef.InProgressCount,
		TopPicks:        topPicks,
		CapturedAt:      time.Now(),
	}, nil
}
