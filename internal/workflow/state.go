package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/util"
)

// WorkflowState is the durable, session-scoped checkpoint for a workflow runtime.
type WorkflowState struct {
	WorkflowName   string            `json:"workflow"`
	SessionName    string            `json:"session"`
	CurrentStage   string            `json:"current_stage"`
	StageStartedAt time.Time         `json:"stage_started_at"`
	Paused         bool              `json:"paused"`
	PausedAt       *time.Time        `json:"paused_at,omitempty"`
	PauseReason    string            `json:"pause_reason,omitempty"`
	Agents         map[string]string `json:"agents"`
	Variables      map[string]string `json:"variables"`
	StageHistory   []StageRecord     `json:"history"`
	Errors         []WorkflowError   `json:"errors"`
	// ResumeVersion distinguishes execution checkpoints with a write-ahead
	// delivery journal from older observational snapshots. Missing evidence
	// must never be interpreted as permission to resend a stage.
	ResumeVersion int    `json:"resume_version,omitempty"`
	TemplateHash  string `json:"template_hash,omitempty"`
	ProjectRoot   string `json:"project_root,omitempty"`
	// TmuxEndpoint binds physical pane IDs and PIDs to their host namespace.
	// Equal numeric identities on a different SSH target are unrelated work.
	TmuxEndpoint string          `json:"tmux_endpoint,omitempty"`
	PanePIDs     map[string]int  `json:"pane_pids,omitempty"`
	NextByRole   map[string]int  `json:"next_by_role,omitempty"`
	Turn         int             `json:"turn"`
	Dispatches   []StageDispatch `json:"dispatches"`
	Completed    bool            `json:"completed"`
	// Evidence belongs to this particular visit to a stage. Its capture
	// boundary is saved before prompts, and observed verdicts are saved before
	// advancing. Resuming never substitutes old pane history for that boundary.
	Evidence *StageEvidence `json:"evidence,omitempty"`
	// Files retains the original filesystem boundary and observed file
	// transitions for this stage visit and prompt round, including downtime.
	Files *StageFileEvidence `json:"files,omitempty"`
	// ManualGate is published only after this stage's deliveries complete.
	ManualGate *ManualGate `json:"manual_gate,omitempty"`
	// Recovery retains consumed attempts for the entire workflow, including
	// resumed runs and later visits to the same stage or agent.
	Recovery *RecoveryBudgets `json:"recovery,omitempty"`
	// Timeout belongs to one stage visit and prompt round. Its absolute
	// deadline and action receipt survive runner restarts.
	Timeout *StageTimeout `json:"timeout,omitempty"`
}

// StageTimeout records a deadline before the round's first delivery. Handling
// is written before entering the policy; an interrupted action must never be
// replayed when its outcome is unknown. Handled acknowledges pause/notify/abort
// for this round, while retry and skip replace the entire receipt.
type StageTimeout struct {
	Version    int         `json:"version"`
	Stage      string      `json:"stage"`
	StartedAt  time.Time   `json:"started_at"`
	Round      int         `json:"round"`
	Deadline   time.Time   `json:"deadline"`
	Action     ErrorAction `json:"action"`
	Handling   bool        `json:"handling"`
	Handled    bool        `json:"handled"`
	StopReason string      `json:"stop_reason,omitempty"`
}

// RecoveryBudgets records attempts reserved before retrying a stage or
// restarting an agent. Failed or uncertain side effects still consume their
// reservation, so process restarts cannot replenish recovery budgets.
type RecoveryBudgets struct {
	Retries  map[string]int `json:"retries"`
	Restarts map[string]int `json:"restarts"`
}

// StageFileEvidence binds filesystem observations to exactly the same stage
// visit and dispatch round as pane evidence. A loop or intentional retry must
// establish a new boundary instead of inheriting an earlier file verdict.
type StageFileEvidence struct {
	Version   int                      `json:"version"`
	Stage     string                   `json:"stage"`
	StartedAt time.Time                `json:"started_at"`
	Round     int                      `json:"round"`
	Triggers  map[int]FileTriggerState `json:"triggers"`
}

// StageEvidence binds incremental pane observations to one stage dispatch.
// Matches uses the transition's index in the immutable workflow definition;
// different verdict patterns never share approvals.
type StageEvidence struct {
	Version   int                          `json:"version"`
	Stage     string                       `json:"stage"`
	StartedAt time.Time                    `json:"started_at"`
	Round     int                          `json:"round"`
	Panes     map[string]StagePaneEvidence `json:"panes"`
	Matches   map[int][]string             `json:"matches,omitempty"`
}

// StagePaneEvidence retains a bounded overlap boundary and exact response text.
// Matched verdicts live in StageEvidence.Matches, so a long-running agent cannot
// erase an already-observed approval by scrolling it out of the capture window.
// Fresh is discarded only after all applicable verdicts have been recorded;
// trimming it would change the meaning of anchored regular expressions.
type StagePaneEvidence struct {
	PID          int       `json:"pid"`
	Capture      string    `json:"capture"`
	Fresh        string    `json:"fresh,omitempty"`
	LastActivity time.Time `json:"last_activity"`
	// AgentType pins an agent-specific transcript normalization contract.
	// Empty retains the original raw-capture contract for other agents.
	AgentType  string `json:"agent_type,omitempty"`
	ScreenHash string `json:"screen_hash,omitempty"`
	// Working is a live readiness signal, never restored from a checkpoint.
	Working bool `json:"-"`
	// Incomplete marks a transient or unsupported TUI frame, never evidence.
	Incomplete bool `json:"-"`
}

// StageDispatch records one pane's prompt delivery in the current stage.
// pending proves no attempt has started; sending has an unknown outcome after
// a crash; delivered proves the dispatch port returned success. The sending
// record is persisted BEFORE calling that port, and delivered afterward.
type StageDispatch struct {
	Pane   string `json:"pane"`
	Role   string `json:"role"`
	Turn   int    `json:"turn"`
	Status string `json:"status"`
	// Pi repaint recovery uses the final prepared prompt, including any
	// redaction or enrichment, without persisting its potentially private text.
	PromptEchoHash   string `json:"prompt_echo_hash,omitempty"`
	PromptEchoLength int    `json:"prompt_echo_length,omitempty"`
	// Pi renders submitted Markdown before echoing it. Retain the expected
	// rendered identity without storing either prompt representation.
	PiPromptEchoHash   string     `json:"pi_prompt_echo_hash,omitempty"`
	PiPromptEchoLength int        `json:"pi_prompt_echo_length,omitempty"`
	Resolution         string     `json:"resolution,omitempty"`
	ResolvedAt         *time.Time `json:"resolved_at,omitempty"`
	ResolutionToken    string     `json:"resolution_token,omitempty"`
}
type StageRecord struct {
	Stage          string          `json:"stage"`
	StartedAt      time.Time       `json:"started_at"`
	CompletedAt    time.Time       `json:"completed_at"`
	DurationSec    int             `json:"duration_sec"`
	Result         string          `json:"result"`
	Trigger        string          `json:"trigger"`
	ManualDecision *ManualDecision `json:"manual_decision,omitempty"`
}

type StateStore struct{ Dir string }

// PaneSequence is a durable, named prompt sequence. Each pane advances through
// the same ordered prompts independently, so a reviewer can resume after a
// process restart without reconstructing state in a shell array or /tmp file.
type PaneSequence struct {
	Name      string         `json:"name"`
	Steps     []string       `json:"steps"`
	Positions map[string]int `json:"positions"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// PaneSequencePosition is the next prompt available to one pane. Position is
// zero-based and Complete reports that the pane has consumed every step.
type PaneSequencePosition struct {
	Sequence string `json:"sequence"`
	Pane     string `json:"pane"`
	Position int    `json:"position"`
	Prompt   string `json:"prompt,omitempty"`
	Complete bool   `json:"complete"`
	Advanced bool   `json:"advanced"`
}

// PaneSequenceStore persists project-local sequence state beneath .ntm. It is
// deliberately separate from template state: sequences represent live
// per-pane progress, not a reusable workflow definition.
type PaneSequenceStore struct {
	ProjectDir string
	Now        func() time.Time
}

const paneSequenceLockTimeout = 10 * time.Second

func NewPaneSequenceStore(projectDir string) (*PaneSequenceStore, error) {
	if strings.TrimSpace(projectDir) == "" {
		return nil, errors.New("sequence project directory is required")
	}
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, fmt.Errorf("resolve sequence project directory: %w", err)
	}
	return &PaneSequenceStore{ProjectDir: abs}, nil
}

func (s *PaneSequenceStore) sequenceDir() string {
	return filepath.Join(s.ProjectDir, ".ntm", "workflows", "sequences")
}

func (s *PaneSequenceStore) path(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, "/\\\x00") {
		return "", fmt.Errorf("invalid sequence name %q", name)
	}
	return filepath.Join(s.sequenceDir(), name+".json"), nil
}

// Lock a stable sidecar, not the JSON file: AtomicWriteFile replaces the JSON
// inode. Never unlink the sidecar, since that would let writers lock different
// inodes for the same sequence. The OS releases the lock if a writer crashes.
func (s *PaneSequenceStore) lockSequence(path string) (func(), error) {
	if err := os.MkdirAll(s.sequenceDir(), 0o755); err != nil {
		return nil, fmt.Errorf("create sequence directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), paneSequenceLockTimeout)
	defer cancel()
	unlock, err := lockPaneSequenceFile(ctx, path+".lock")
	if err != nil {
		return nil, fmt.Errorf("lock sequence: %w", err)
	}
	return unlock, nil
}

func (s *PaneSequenceStore) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func normalizePaneSequenceSteps(steps []string) ([]string, error) {
	if len(steps) == 0 {
		return nil, errors.New("sequence requires at least one prompt")
	}
	normalized := make([]string, len(steps))
	for i, step := range steps {
		if strings.TrimSpace(step) == "" {
			return nil, fmt.Errorf("sequence prompt %d is empty", i+1)
		}
		normalized[i] = step
	}
	return normalized, nil
}

func validatePaneSequence(sequence PaneSequence) error {
	if _, err := (&PaneSequenceStore{ProjectDir: "."}).path(sequence.Name); err != nil {
		return err
	}
	if _, err := normalizePaneSequenceSteps(sequence.Steps); err != nil {
		return err
	}
	for pane, position := range sequence.Positions {
		if strings.TrimSpace(pane) == "" {
			return errors.New("sequence contains an empty pane identity")
		}
		if position < 0 || position > len(sequence.Steps) {
			return fmt.Errorf("sequence pane %q has invalid position %d", pane, position)
		}
	}
	return nil
}

// Create records a named sequence. Existing names are rejected so that a
// retry cannot silently reset another pane's in-flight progress.
func (s *PaneSequenceStore) Create(name string, steps []string) (*PaneSequence, error) {
	if s == nil {
		return nil, errors.New("sequence store is required")
	}
	path, err := s.path(name)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizePaneSequenceSteps(steps)
	if err != nil {
		return nil, err
	}

	unlock, err := s.lockSequence(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("sequence %q already exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect sequence %q: %w", name, err)
	}
	sequence := &PaneSequence{
		Name:      strings.TrimSpace(name),
		Steps:     normalized,
		Positions: make(map[string]int),
		CreatedAt: s.now(),
		UpdatedAt: s.now(),
	}
	if err := s.saveLocked(sequence); err != nil {
		return nil, err
	}
	return clonePaneSequence(sequence), nil
}

func (s *PaneSequenceStore) Load(name string) (*PaneSequence, error) {
	if s == nil {
		return nil, errors.New("sequence store is required")
	}
	path, err := s.path(name)
	if err != nil {
		return nil, err
	}
	// Atomic replacement gives readers a complete old or new snapshot without
	// waiting for a writer (including a paused or stalled writer).
	return s.loadLocked(path)
}

// Next returns a pane's next prompt without changing its durable position.
func (s *PaneSequenceStore) Next(name, pane string) (PaneSequencePosition, error) {
	if strings.TrimSpace(pane) == "" {
		return PaneSequencePosition{}, errors.New("sequence pane is required")
	}
	sequence, err := s.Load(name)
	if err != nil {
		return PaneSequencePosition{}, err
	}
	return sequencePosition(sequence, pane, false), nil
}

// Advance records that a pane consumed its current prompt and returns the new
// next prompt. Advancing a completed pane is idempotent and reports Advanced
// false, which lets recovery code retry safely after observing completion.
//
// Supply the zero-based position returned by Next to make every advance safe
// to retry, not just completion. An already-consumed position returns the
// current snapshot with Advanced false; a future position is rejected. The
// comparison and write happen under the same cross-process sequence lock.
func (s *PaneSequenceStore) Advance(name, pane string, expectedPosition ...int) (PaneSequencePosition, error) {
	if s == nil {
		return PaneSequencePosition{}, errors.New("sequence store is required")
	}
	if len(expectedPosition) > 1 || (len(expectedPosition) == 1 && expectedPosition[0] < 0) {
		return PaneSequencePosition{}, errors.New("expected position must be a single non-negative integer")
	}
	if strings.TrimSpace(pane) == "" {
		return PaneSequencePosition{}, errors.New("sequence pane is required")
	}
	path, err := s.path(name)
	if err != nil {
		return PaneSequencePosition{}, err
	}

	unlock, err := s.lockSequence(path)
	if err != nil {
		return PaneSequencePosition{}, err
	}
	defer unlock()
	sequence, err := s.loadLocked(path)
	if err != nil {
		return PaneSequencePosition{}, err
	}
	position := sequence.Positions[pane]
	if len(expectedPosition) == 1 {
		expected := expectedPosition[0]
		if expected > position {
			return PaneSequencePosition{}, fmt.Errorf("sequence pane %q is at position %d, before expected position %d; refresh its next prompt", pane, position, expected)
		}
		if expected < position {
			return sequencePosition(sequence, pane, false), nil
		}
	}
	if position >= len(sequence.Steps) {
		return sequencePosition(sequence, pane, false), nil
	}
	sequence.Positions[pane] = position + 1
	sequence.UpdatedAt = s.now()
	if err := s.saveLocked(sequence); err != nil {
		return PaneSequencePosition{}, err
	}
	return sequencePosition(sequence, pane, true), nil
}

func (s *PaneSequenceStore) loadLocked(path string) (*PaneSequence, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("sequence %q not found", strings.TrimSuffix(filepath.Base(path), ".json"))
		}
		return nil, fmt.Errorf("read sequence: %w", err)
	}
	var sequence PaneSequence
	if err := json.Unmarshal(data, &sequence); err != nil {
		return nil, fmt.Errorf("decode sequence: %w", err)
	}
	if sequence.Positions == nil {
		sequence.Positions = make(map[string]int)
	}
	if err := validatePaneSequence(sequence); err != nil {
		return nil, fmt.Errorf("invalid persisted sequence: %w", err)
	}
	sequence.Name = strings.TrimSpace(sequence.Name)
	if sequence.Name != strings.TrimSuffix(filepath.Base(path), ".json") {
		return nil, fmt.Errorf("persisted sequence name %q does not match requested sequence", sequence.Name)
	}
	return &sequence, nil
}

func (s *PaneSequenceStore) saveLocked(sequence *PaneSequence) error {
	if err := validatePaneSequence(*sequence); err != nil {
		return err
	}
	if err := os.MkdirAll(s.sequenceDir(), 0o755); err != nil {
		return fmt.Errorf("create sequence directory: %w", err)
	}
	path, err := s.path(sequence.Name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(sequence, "", "  ")
	if err != nil {
		return fmt.Errorf("encode sequence: %w", err)
	}
	if err := util.AtomicWriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write sequence: %w", err)
	}
	return nil
}

func sequencePosition(sequence *PaneSequence, pane string, advanced bool) PaneSequencePosition {
	position := sequence.Positions[pane]
	result := PaneSequencePosition{
		Sequence: sequence.Name,
		Pane:     pane,
		Position: position,
		Advanced: advanced,
		Complete: position >= len(sequence.Steps),
	}
	if !result.Complete {
		result.Prompt = sequence.Steps[position]
	}
	return result
}

func clonePaneSequence(sequence *PaneSequence) *PaneSequence {
	clone := *sequence
	clone.Steps = append([]string(nil), sequence.Steps...)
	clone.Positions = make(map[string]int, len(sequence.Positions))
	for pane, position := range sequence.Positions {
		clone.Positions[pane] = position
	}
	return &clone
}

func DefaultStateStore() (*StateStore, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return &StateStore{Dir: filepath.Join(base, "ntm", "workflows")}, nil
}
func (s *StateStore) path(session string) (string, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return "", errors.New("workflow state directory is required")
	}
	if strings.TrimSpace(session) == "" || session == "." || session == ".." || filepath.Base(session) != session || strings.ContainsAny(session, "/\\\x00") {
		return "", errors.New("workflow session name must be a single path component")
	}
	return filepath.Join(s.Dir, session+".json"), nil
}

// Acquire serializes a session's entire workflow run across processes. The
// caller holds the returned lease from checkpoint load through its last
// checkpoint write, not merely around individual saves. Atomic writes alone
// cannot prevent two runners from dispatching the same stage concurrently.
func (s *StateStore) Acquire(ctx context.Context, session string) (func(), error) {
	if ctx == nil {
		return nil, errors.New("workflow lock context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := s.path(session)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("create workflow state directory: %w", err)
	}
	unlock, err := lockPaneSequenceFile(ctx, path+".lock")
	if err != nil {
		return nil, fmt.Errorf("acquire workflow run for session %q (another runner may be active): %w", session, err)
	}
	return unlock, nil
}

// CheckpointToken fingerprints the complete checkpoint, including task
// variables and pane lifetimes, without exposing those values in status.
func (s *WorkflowState) CheckpointToken() (string, error) {
	if s == nil {
		return "", errors.New("workflow checkpoint is required")
	}
	data, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("fingerprint workflow checkpoint: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// ReconcileDelivery records an operator's verified outcome for an interrupted
// send. It never types a prompt. The token from workflow status guards the
// entire checkpoint, not just a stage/turn that a fresh run could reuse.
// Only sending may change. Repeating the same resolution is a no-op.
func (s *StateStore) ReconcileDelivery(ctx context.Context, session, pane, token, outcome string) (*WorkflowState, error) {
	if strings.TrimSpace(pane) == "" || token == "" {
		return nil, errors.New("delivery recovery requires a pane and checkpoint token from workflow status")
	}
	status := ""
	switch outcome {
	case "delivered":
		status = "delivered"
	case "not-sent":
		status = "pending"
	default:
		return nil, errors.New("delivery outcome must be delivered or not-sent, based on independent verification")
	}
	unlock, err := s.Acquire(ctx, session)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := s.Load(session)
	if err != nil {
		return nil, err
	}
	if state == nil || state.ResumeVersion != 1 || state.Completed {
		return nil, errors.New("no unfinished execution checkpoint supports delivery recovery")
	}
	index := -1
	for i, delivery := range state.Dispatches {
		if delivery.Pane != pane {
			continue
		}
		if index >= 0 {
			return nil, errors.New("checkpoint contains duplicate pane deliveries")
		}
		index = i
	}
	if index < 0 {
		return nil, fmt.Errorf("pane %s has no delivery in the current stage", pane)
	}
	delivery := &state.Dispatches[index]
	if delivery.Turn <= 0 || delivery.Turn > state.Turn || delivery.Role == "" || state.Agents[pane] != delivery.Role {
		return nil, errors.New("workflow delivery identity changed; refresh workflow status before recovery")
	}
	if delivery.Status == status && delivery.Resolution == outcome && delivery.ResolutionToken == token {
		return state, nil // Preserve the original timestamp and file bytes.
	}
	currentToken, err := state.CheckpointToken()
	if err != nil {
		return nil, err
	}
	if currentToken != token {
		return nil, errors.New("workflow checkpoint changed; refresh workflow status before recovery")
	}
	if delivery.Status != "sending" {
		return nil, fmt.Errorf("pane %s turn %d is %s, not an uncertain send; refusing to change confirmed work", pane, delivery.Turn, delivery.Status)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	delivery.Status = status
	delivery.Resolution = outcome
	delivery.ResolvedAt = &now
	delivery.ResolutionToken = token
	if err := s.Save(state); err != nil {
		return nil, err
	}
	return state, nil
}

func (s *StateStore) Save(state *WorkflowState) error {
	if state == nil {
		return errors.New("workflow state is required")
	}
	path, err := s.path(state.SessionName)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("create workflow state directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), manualCheckpointTimeout)
	defer cancel()
	unlock, err := s.lockManualCheckpoint(ctx, state.SessionName)
	if err != nil {
		return err
	}
	defer unlock()
	if state.ManualGate != nil {
		ready, err := manualStageReady(state)
		if err != nil {
			return err
		}
		if !ready {
			state.ManualGate = nil
		} else if err := validateManualGate(state); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode workflow state: %w", err)
	}
	if len(data) > workflowStateMaxBytes {
		return fmt.Errorf("workflow checkpoint exceeds %d bytes", workflowStateMaxBytes)
	}
	if err := util.AtomicWriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write workflow state: %w", err)
	}
	return nil
}
func (s *StateStore) Load(session string) (*WorkflowState, error) {
	path, err := s.path(session)
	if err != nil {
		return nil, err
	}
	data, err := readWorkflowRegularFile(path, workflowStateMaxBytes)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read workflow state: %w", err)
	}
	var state WorkflowState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("decode workflow state: %w", err)
	}
	if state.SessionName != session {
		return nil, fmt.Errorf("workflow checkpoint session %q does not match requested session %q", state.SessionName, session)
	}
	return &state, nil
}
func (s *StateStore) Pause(state *WorkflowState, reason string, now time.Time) error {
	if state == nil {
		return errors.New("workflow state is required")
	}
	state.Paused = true
	state.PausedAt = &now
	state.PauseReason = reason
	return s.Save(state)
}
func (s *StateStore) Resume(state *WorkflowState) error {
	if state == nil {
		return errors.New("workflow state is required")
	}
	if !state.Paused {
		return errors.New("workflow is not paused")
	}
	state.Paused = false
	state.PausedAt = nil
	state.PauseReason = ""
	return s.Save(state)
}
func (s *StateStore) RecordStage(state *WorkflowState, result, trigger string, now time.Time) error {
	if state == nil {
		return errors.New("workflow state is required")
	}
	record := StageRecord{Stage: state.CurrentStage, StartedAt: state.StageStartedAt, CompletedAt: now, DurationSec: int(now.Sub(state.StageStartedAt).Seconds()), Result: result, Trigger: trigger}
	state.StageHistory = append(state.StageHistory, record)
	return s.Save(state)
}

func nextSequenceLockWait() time.Duration {
	// Uniform jittered interval [1ms, 3ms] avoids lockstep contention without
	// exponential-backoff starvation against long-waiting contenders.
	const (
		minWait = time.Millisecond
		span    = 2 * time.Millisecond
	)
	return minWait + time.Duration(randv2.Int64N(int64(span)+1))
}
