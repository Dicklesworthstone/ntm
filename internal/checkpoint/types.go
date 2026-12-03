// Package checkpoint provides checkpoint/restore functionality for NTM sessions.
// Checkpoints capture the complete state of a session including git state,
// pane scrollback, and session layout for later restoration.
package checkpoint

import (
	"sort"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Checkpoint represents a saved session state.
type Checkpoint struct {
	// Version is the checkpoint format version (for compatibility)
	Version int `json:"version"`
	// ID is the unique identifier (timestamp-based)
	ID string `json:"id"`
	// Name is the user-provided checkpoint name
	Name string `json:"name"`
	// Description is an optional user description
	Description string `json:"description,omitempty"`
	// SessionName is the tmux session this checkpoint belongs to
	SessionName string `json:"session_name"`
	// RemoteHost identifies the SSH host that owns the captured pane paths.
	// Empty denotes a local checkpoint or a legacy checkpoint without provenance.
	RemoteHost string `json:"remote_host,omitempty"`
	// WorkingDir is the working directory at checkpoint time. Empty when the
	// session's active pane path could not be resolved; WorkingDirError then
	// says why.
	WorkingDir string `json:"working_dir"`
	// WorkingDirError explains an empty WorkingDir (tmux query failure or an
	// empty pane path). Omitted when WorkingDir resolved. Checkpoints written
	// before this field existed omit it as well.
	WorkingDirError string `json:"working_dir_error,omitempty"`
	// CreatedAt is when the checkpoint was created
	CreatedAt time.Time `json:"created_at"`
	// Session contains the captured session state
	Session SessionState `json:"session"`
	// Git contains the captured git state
	Git GitState `json:"git,omitempty"`
	// PaneCount is the number of panes captured
	PaneCount int `json:"pane_count"`

	// ArtifactIntegrity fingerprints all referenced payloads. Nil means an older
	// checkpoint with no recorded checksums, not a verified empty manifest.
	ArtifactIntegrity *ArtifactIntegrity `json:"artifact_integrity,omitempty"`

	// Assignments contains bead-to-agent assignment state at checkpoint time (bd-32ck)
	// This field is optional for backward compatibility with older checkpoints.
	Assignments []AssignmentSnapshot `json:"assignments,omitempty"`

	// BVSummary contains BV triage summary at checkpoint time (bd-32ck)
	// This field is optional for backward compatibility with older checkpoints.
	BVSummary *BVSnapshot `json:"bv_summary,omitempty"`
}

// AssignmentSnapshot captures bead assignment state for checkpointing.
// This is a simplified view of assignment.Assignment for checkpoint storage.
type AssignmentSnapshot struct {
	// BeadID is the assigned bead identifier
	BeadID string `json:"bead_id"`
	// BeadTitle is the bead title for display
	BeadTitle string `json:"bead_title"`
	// Pane is the pane index where the agent is working
	Pane int `json:"pane"`
	// AgentType is the agent type (cc, cod, gmi)
	AgentType string `json:"agent_type"`
	// AgentName is the Agent Mail name if registered
	AgentName string `json:"agent_name,omitempty"`
	// Status is the assignment status (assigned, working, completed, failed)
	Status string `json:"status"`
	// AssignedAt is when the bead was assigned
	AssignedAt time.Time `json:"assigned_at"`
}

// BVSnapshot captures BV triage state at checkpoint time.
type BVSnapshot struct {
	// OpenCount is the number of open beads
	OpenCount int `json:"open_count"`
	// ActionableCount is beads ready for work (unblocked)
	ActionableCount int `json:"actionable_count"`
	// BlockedCount is beads blocked by dependencies
	BlockedCount int `json:"blocked_count"`
	// InProgressCount is beads currently being worked
	InProgressCount int `json:"in_progress_count"`
	// TopPicks contains IDs of top recommended beads
	TopPicks []string `json:"top_picks,omitempty"`
	// CapturedAt is when the BV snapshot was taken
	CapturedAt time.Time `json:"captured_at"`
}

// SessionState captures the tmux session layout and agents.
type SessionState struct {
	// Panes contains info about each pane in the session
	Panes []PaneState `json:"panes"`
	// Layout is the legacy single-window tmux layout string.
	// Multi-window checkpoints should use WindowLayouts instead.
	Layout string `json:"layout,omitempty"`
	// WindowLayouts captures per-window tmux layout strings for restoration.
	WindowLayouts []WindowLayoutState `json:"window_layouts,omitempty"`
	// ActivePaneIndex is the currently selected pane
	ActivePaneIndex int `json:"active_pane_index"`
}

// WindowLayoutState captures the layout string for a specific tmux window.
type WindowLayoutState struct {
	// WindowIndex is the tmux window index.
	WindowIndex int `json:"window_index"`
	// Layout is the tmux layout string for this window.
	Layout string `json:"layout"`
}

// ScrollbackArtifactSummary records how a pane scrollback-like artifact was stored.
type ScrollbackArtifactSummary struct {
	// Captured indicates content was successfully captured before persistence.
	Captured bool `json:"captured"`
	// ArtifactPreserved indicates the complete content remains available by file path.
	ArtifactPreserved bool `json:"artifact_preserved"`
	// Compacted indicates the persisted artifact is compressed or otherwise compacted.
	Compacted bool `json:"compacted"`
	// Compression names the compaction format when Compacted is true.
	Compression string `json:"compression,omitempty"`
	// LineCount is the number of logical lines represented by the artifact.
	LineCount int `json:"line_count,omitempty"`
	// RawBytes is the uncompressed content size in bytes.
	RawBytes int `json:"raw_bytes,omitempty"`
	// StoredBytes is the persisted artifact size in bytes.
	StoredBytes int64 `json:"stored_bytes,omitempty"`
	// RequestedLines is the configured capture window when applicable.
	RequestedLines int `json:"requested_lines,omitempty"`
	// MaxSizeMB is the configured artifact size limit when applicable.
	MaxSizeMB int `json:"max_size_mb,omitempty"`
	// Skipped indicates capture or persistence was intentionally skipped.
	Skipped bool `json:"skipped,omitempty"`
	// Degraded indicates the artifact metadata describes incomplete capture.
	Degraded bool `json:"degraded,omitempty"`
	// Reason explains skipped or degraded artifact handling.
	Reason string `json:"reason,omitempty"`
}

// PaneState captures the state of a single pane.
type PaneState struct {
	// Index is the pane index in the session
	Index int `json:"index"`
	// WindowIndex is the window index containing this pane
	WindowIndex int `json:"window_index"`
	// ID is the tmux pane ID (e.g., "%0")
	ID string `json:"id"`
	// Title is the pane title
	Title string `json:"title"`
	// AgentType is the detected agent type ("cc", "cod", "gmi", "user")
	AgentType string `json:"agent_type"`
	// Command is the running command
	Command string `json:"command,omitempty"`
	// WorkingDir preserves this pane's project or worktree independently of the
	// selected pane's session-level directory. Empty legacy values inherit it.
	WorkingDir string `json:"working_dir,omitempty"`
	// LaunchSpec preserves the rendered agent launch command and its settings.
	// Command alone is tmux's foreground executable and may only name an
	// interpreter. Older checkpoints without launch metadata use the legacy
	// command reconstruction path.
	LaunchSpec *tmux.AgentLaunchSpec `json:"launch_spec,omitempty"`
	// Width is the pane width in columns
	Width int `json:"width"`
	// Height is the pane height in rows
	Height int `json:"height"`
	// ScrollbackFile is the relative path to scrollback capture
	ScrollbackFile string `json:"scrollback_file,omitempty"`
	// ScrollbackLines is the number of lines captured
	ScrollbackLines int `json:"scrollback_lines"`
	// Scrollback describes how the scrollback artifact was preserved.
	Scrollback *ScrollbackArtifactSummary `json:"scrollback,omitempty"`
}

// GitState captures the git repository state at checkpoint time.
type GitState struct {
	// Captured is true when the state below was read from a git repository
	// at checkpoint time. It is false when capture was skipped or failed
	// (SkipReason says why) and absent in checkpoints written before the
	// field existed; use HasState to interpret those.
	Captured bool `json:"captured"`
	// SkipReason is set when Captured is false and explains why the zero
	// values below must not be read as a clean repository: one of the
	// GitSkip* constants.
	SkipReason string `json:"skip_reason,omitempty"`
	// SkipDetail carries the underlying error text for SkipReason, when any.
	SkipDetail string `json:"skip_detail,omitempty"`
	// Branch is the current branch name
	Branch string `json:"branch"`
	// Commit is the current HEAD commit SHA
	Commit string `json:"commit"`
	// IsDirty indicates uncommitted changes exist
	IsDirty bool `json:"is_dirty"`
	// StatusFile is the relative path to the captured git status text
	StatusFile string `json:"status_file,omitempty"`
	// PatchFile is the relative path to the git diff patch
	PatchFile string `json:"patch_file,omitempty"`
	// StagedCount is the number of staged files
	StagedCount int `json:"staged_count"`
	// UnstagedCount is the number of modified but unstaged files
	UnstagedCount int `json:"unstaged_count"`
	// UntrackedCount is the number of untracked files
	UntrackedCount int `json:"untracked_count"`
	// UntrackedCaptured counts untracked files preserved in PatchFile by an
	// explicit capture request. Zero does not imply there were no untracked
	// files; compare UntrackedCount. Ignored files are never included.
	UntrackedCaptured int `json:"untracked_captured,omitempty"`
}

// Git capture skip reasons recorded in GitState.SkipReason.
const (
	// GitSkipDisabled: git capture was turned off for this checkpoint.
	GitSkipDisabled = "capture_disabled"
	// GitSkipWorkingDirUnavailable: the session's working directory could not
	// be resolved from tmux, so there was nowhere to run git.
	GitSkipWorkingDirUnavailable = "working_dir_unavailable"
	// GitSkipNotRepository: the working directory is not inside a git repository.
	GitSkipNotRepository = "not_git_repository"
	// GitSkipCaptureFailed: git commands failed; SkipDetail has the error.
	GitSkipCaptureFailed = "capture_failed"
	// GitSkipRemoteHost: a remote tmux path does not identify a local repository.
	GitSkipRemoteHost = "remote_host"
)

// HasState reports whether the GitState carries real repository state.
// Checkpoints written before Captured existed are recognised by a non-empty
// branch or commit.
func (g GitState) HasState() bool {
	return g.Captured || g.Branch != "" || g.Commit != ""
}

// Unavailable reports whether git state is explicitly known to be missing,
// as opposed to captured or simply undeclared by an older checkpoint.
func (g GitState) Unavailable() bool {
	return !g.HasState() && g.SkipReason != ""
}

// DescribeGitUnavailable explains why a checkpoint carries no git state, or
// returns "" when it does (or when an older checkpoint left it undeclared).
// A missing working directory is reported ahead of the derived git skip.
func DescribeGitUnavailable(cp *Checkpoint) string {
	if cp == nil || !cp.Git.Unavailable() {
		return ""
	}
	if cp.Git.SkipReason == GitSkipWorkingDirUnavailable && cp.WorkingDirError != "" {
		return GitSkipWorkingDirUnavailable + ": " + cp.WorkingDirError
	}
	return describeGitSkip(cp.Git)
}

// describeGitSkip renders SkipReason (and SkipDetail, if any) for humans.
func describeGitSkip(g GitState) string {
	if g.SkipDetail == "" {
		return g.SkipReason
	}
	return g.SkipReason + " (" + g.SkipDetail + ")"
}

// Summary returns a brief summary of the checkpoint.
func (c *Checkpoint) Summary() string {
	return c.Name + " (" + c.ID + ")"
}

// Age returns how long ago the checkpoint was created.
func (c *Checkpoint) Age() time.Duration {
	return time.Since(c.CreatedAt)
}

// HasGitPatch returns true if a git patch file exists.
func (c *Checkpoint) HasGitPatch() bool {
	return c.Git.PatchFile != ""
}

// FromTmuxPane converts a tmux.Pane to PaneState.
func FromTmuxPane(p tmux.Pane) PaneState {
	return PaneState{
		Index:       p.Index,
		WindowIndex: p.WindowIndex,
		ID:          p.ID,
		Title:       p.Title,
		AgentType:   string(p.Type),
		Command:     p.Command,
		Width:       p.Width,
		Height:      p.Height,
	}
}

func cloneWindowLayouts(layouts []WindowLayoutState) []WindowLayoutState {
	if len(layouts) == 0 {
		return nil
	}

	cloned := make([]WindowLayoutState, len(layouts))
	copy(cloned, layouts)
	sortWindowLayouts(cloned)
	return cloned
}

func sortWindowLayouts(layouts []WindowLayoutState) {
	sort.Slice(layouts, func(i, j int) bool {
		if layouts[i].WindowIndex != layouts[j].WindowIndex {
			return layouts[i].WindowIndex < layouts[j].WindowIndex
		}
		return layouts[i].Layout < layouts[j].Layout
	})
}

func legacyLayoutFromWindowLayouts(layouts []WindowLayoutState) string {
	if len(layouts) != 1 {
		return ""
	}
	return layouts[0].Layout
}

func sessionWindowIndexesFromPanes(panes []PaneState) []int {
	if len(panes) == 0 {
		return nil
	}

	seen := make(map[int]struct{}, len(panes))
	var indexes []int
	for _, pane := range panes {
		if _, ok := seen[pane.WindowIndex]; ok {
			continue
		}
		seen[pane.WindowIndex] = struct{}{}
		indexes = append(indexes, pane.WindowIndex)
	}
	sort.Ints(indexes)
	return indexes
}

// CheckpointOption configures checkpoint creation.
type CheckpointOption func(*checkpointOptions)

type checkpointOptions struct {
	description         string
	captureGit          bool
	captureUntracked    bool
	captureScrollback   bool
	scrollbackLines     int
	scrollbackCompress  bool
	scrollbackMaxSizeMB int
	captureAssignments  bool // bd-32ck: capture bead-to-agent assignments
	captureBVSnapshot   bool // bd-32ck: capture BV triage summary
}

// WithDescription sets the checkpoint description.
func WithDescription(desc string) CheckpointOption {
	return func(o *checkpointOptions) {
		o.description = desc
	}
}

// WithGitCapture enables/disables git state capture.
func WithGitCapture(capture bool) CheckpointOption {
	return func(o *checkpointOptions) {
		o.captureGit = capture
	}
}

// WithUntrackedCapture includes non-ignored untracked files in the Git patch.
// It is disabled by default and requires Git capture to be enabled. When
// requested, failure to capture Git data is an error even if a useful partial
// session checkpoint was saved; Create then returns that checkpoint and error.
func WithUntrackedCapture(capture bool) CheckpointOption {
	return func(o *checkpointOptions) {
		o.captureUntracked = capture
	}
}

// WithScrollbackLines sets the number of scrollback lines to capture.
func WithScrollbackLines(lines int) CheckpointOption {
	return func(o *checkpointOptions) {
		o.scrollbackLines = lines
	}
}

// WithScrollbackCapture enables/disables capturing pane contents. Disabled,
// the checkpoint reads no terminal contents at all (not even the visible
// screen) and writes no pane artifacts; it still records the layout, so a
// restore rebuilds the panes without any scrollback to inject.
func WithScrollbackCapture(capture bool) CheckpointOption {
	return func(o *checkpointOptions) {
		o.captureScrollback = capture
	}
}

func defaultOptions() checkpointOptions {
	return checkpointOptions{
		captureGit:          true,
		captureScrollback:   true,
		scrollbackLines:     5000,
		scrollbackCompress:  true,
		scrollbackMaxSizeMB: 10,
		captureAssignments:  true, // bd-32ck: enabled by default
		captureBVSnapshot:   true, // bd-32ck: enabled by default
	}
}
