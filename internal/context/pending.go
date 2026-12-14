// Package context provides context window monitoring for AI agent orchestration.
// pending.go implements persistent storage for pending rotation confirmations.
package context

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

const (
	pendingRotationDir  = "rotation_history"
	pendingRotationFile = "pending.jsonl"
)

var (
	// pendingMu is retained for same-package tests that model a writer mutex;
	// per-path locking lives in pendingMuByPath so distinct stores never contend.
	pendingMu sync.Mutex
	// pendingMuByPath provides per-file goroutine safety for pending operations.
	pendingMuByPath sync.Map // map[string]*sync.Mutex
)

// PendingRotationStoreContextKey is a context key whose *PendingRotationStore
// value directs context-bearing pending store operations to a scoped store.
type PendingRotationStoreContextKey struct{}

// StoredPendingRotation is the serialized form of PendingRotation for persistence.
type StoredPendingRotation struct {
	AgentID              string                  `json:"agent_id"`
	SessionName          string                  `json:"session_name"`
	PaneID               string                  `json:"pane_id"`
	ContextPercent       float64                 `json:"context_percent"`
	CreatedAt            time.Time               `json:"created_at"`
	TimeoutAt            time.Time               `json:"timeout_at"`
	WorkDir              string                  `json:"work_dir"`
	Triggers             []RotationTriggerHit    `json:"triggers,omitempty"`
	Trigger              RotationTrigger         `json:"trigger,omitempty"`
	TriggerThreshold     float64                 `json:"trigger_threshold,omitempty"`
	PanePID              int                     `json:"pane_pid,omitempty"`
	PaneType             string                  `json:"pane_type,omitempty"`
	Remote               string                  `json:"remote,omitempty"`
	SelectedAction       ConfirmAction           `json:"selected_action,omitempty"`
	ExecutionState       RotationState           `json:"execution_state,omitempty"`
	ExecutionID          string                  `json:"execution_id,omitempty"`
	Result               *RotationResult         `json:"result,omitempty"`
	Continuation         *RotationContinuation   `json:"continuation,omitempty"`
	ContinuationManifest *resilience.AgentConfig `json:"continuation_manifest,omitempty"`
	LegacyAbort          *LegacyRotationAbort    `json:"legacy_abort,omitempty"`
}

// ToPendingRotation converts a StoredPendingRotation to PendingRotation.
func (s *StoredPendingRotation) ToPendingRotation() *PendingRotation {
	continuation := cloneRotationContinuation(s.Continuation)
	var continuationManifest *resilience.AgentConfig
	if s.ContinuationManifest != nil {
		manifest := *s.ContinuationManifest
		manifest.LaunchBinding = resilience.CloneLaunchBinding(manifest.LaunchBinding)
		continuationManifest = &manifest
		if continuation != nil {
			continuation.Manifest = continuationManifest
		}
	}
	return &PendingRotation{
		AgentID:          s.AgentID,
		SessionName:      s.SessionName,
		PaneID:           s.PaneID,
		ContextPercent:   s.ContextPercent,
		CreatedAt:        s.CreatedAt,
		TimeoutAt:        s.TimeoutAt,
		WorkDir:          s.WorkDir,
		Triggers:         slices.Clone(s.Triggers),
		Trigger:          s.Trigger,
		TriggerThreshold: s.TriggerThreshold,
		PanePID:          s.PanePID,
		PaneType:         s.PaneType,
		Remote:           s.Remote,
		SelectedAction:   s.SelectedAction,
		ExecutionState:   s.ExecutionState,
		ExecutionID:      s.ExecutionID,
		Result:           s.Result,
		Continuation:     continuation,
		LegacyAbort:      cloneLegacyRotationAbort(s.LegacyAbort),

		continuationManifest: continuationManifest,
	}
}

// FromPendingRotation creates a StoredPendingRotation from PendingRotation.
func FromPendingRotation(p *PendingRotation) *StoredPendingRotation {
	stored := &StoredPendingRotation{
		AgentID:          p.AgentID,
		SessionName:      p.SessionName,
		PaneID:           p.PaneID,
		ContextPercent:   p.ContextPercent,
		CreatedAt:        p.CreatedAt,
		TimeoutAt:        p.TimeoutAt,
		WorkDir:          p.WorkDir,
		Triggers:         slices.Clone(p.Triggers),
		Trigger:          p.Trigger,
		TriggerThreshold: p.TriggerThreshold,
		PanePID:          p.PanePID,
		PaneType:         p.PaneType,
		Remote:           p.Remote,
		SelectedAction:   p.SelectedAction,
		ExecutionState:   p.ExecutionState,
		ExecutionID:      p.ExecutionID,
		Result:           p.Result,
		Continuation:     cloneRotationContinuation(p.Continuation),
		LegacyAbort:      cloneLegacyRotationAbort(p.LegacyAbort),
	}
	if p.continuationManifest != nil {
		manifest := *p.continuationManifest
		manifest.LaunchBinding = resilience.CloneLaunchBinding(manifest.LaunchBinding)
		stored.ContinuationManifest = &manifest
	}
	if p.Continuation != nil && p.Continuation.Manifest != nil {
		manifest := *p.Continuation.Manifest
		stored.ContinuationManifest = &manifest
	}
	return stored
}

// PendingRotationStore provides persistent storage for pending rotations.
type PendingRotationStore struct {
	storagePath string
	agentStores sync.Map // map[string]*PendingRotationStore
}

func (s *PendingRotationStore) pathMu() *sync.Mutex {
	key := filepath.Clean(s.storagePath)
	if mu, ok := pendingMuByPath.Load(key); ok {
		return mu.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := pendingMuByPath.LoadOrStore(key, mu)
	return actual.(*sync.Mutex)
}

func (s *PendingRotationStore) forContext(ctx context.Context) *PendingRotationStore {
	if ctx != nil {
		if scoped, ok := ctx.Value(PendingRotationStoreContextKey{}).(*PendingRotationStore); ok && scoped != nil {
			return scoped
		}
	}
	return s
}

// NewPendingRotationStore creates a new pending rotation store with default path.
func NewPendingRotationStore() *PendingRotationStore {
	return &PendingRotationStore{
		storagePath: defaultPendingRotationPath(),
	}
}

// NewPendingRotationStoreWithPath creates a store with a custom path.
// Test-only hook: retained because tests in other packages (notably
// internal/coordinator) isolate the global store with a temp path.
func NewPendingRotationStoreWithPath(path string) *PendingRotationStore {
	return &PendingRotationStore{
		storagePath: path,
	}
}

// defaultPendingRotationPath returns the path to the pending rotation file.
func defaultPendingRotationPath() string {
	ntmDir, err := util.NTMDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "ntm", pendingRotationDir, pendingRotationFile)
	}
	return filepath.Join(ntmDir, pendingRotationDir, pendingRotationFile)
}

// Add adds or updates a pending rotation in the store.
func (s *PendingRotationStore) Add(pending *PendingRotation) error {
	if pending == nil {
		return fmt.Errorf("pending rotation is nil")
	}
	s.agentStores.Delete(pending.AgentID)

	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()
	unlock, err := s.lock(context.Background())
	if err != nil {
		return err
	}
	defer unlock()

	// Preserve other requests, including expired ones awaiting their configured
	// default action. Only the matching agent may be replaced here.
	entries, err := s.readAllLocked()
	if err != nil {
		return fmt.Errorf("reading pending rotations: %w", err)
	}
	var newEntries []StoredPendingRotation

	for _, e := range entries {
		if pendingAgentIDEqual(e.AgentID, pending.AgentID) && e.ExecutionState != "" && e.ExecutionState != RotationStateCompleted {
			return fmt.Errorf("pending rotation %s has an unresolved confirmation", pending.AgentID)
		}
		if pendingAgentIDEqual(e.AgentID, pending.AgentID) && e.ExecutionState == RotationStateCompleted &&
			e.SelectedAction == ConfirmRotate && e.Result != nil && e.Result.NewPaneID != "" &&
			e.PaneID == pending.PaneID && e.PanePID > 0 && e.PanePID == pending.PanePID && e.Remote == pending.Remote {
			return fmt.Errorf("agent %s already rotated to %s; the original pane must not be rotated again", pending.AgentID, e.Result.NewPaneID)
		}
		if !pendingAgentIDEqual(e.AgentID, pending.AgentID) {
			newEntries = append(newEntries, e)
		}
	}

	// Add the new/updated entry
	newEntries = append(newEntries, *FromPendingRotation(pending))

	return s.writeAllLocked(newEntries)
}

// Remove removes a pending rotation by agent ID.
func (s *PendingRotationStore) Remove(agentID string) error {
	if scoped, ok := s.agentStores.Load(agentID); ok {
		if target := scoped.(*PendingRotationStore); target != nil && target != s {
			err := target.Remove(agentID)
			if err == nil {
				s.agentStores.CompareAndDelete(agentID, target)
			}
			return err
		}
	}
	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()
	unlock, err := s.lock(context.Background())
	if err != nil {
		return err
	}
	defer unlock()

	entries, err := s.readAllLocked()
	if err != nil {
		return fmt.Errorf("reading pending rotations: %w", err)
	}
	var newEntries []StoredPendingRotation

	for _, e := range entries {
		if pendingAgentIDEqual(e.AgentID, agentID) && e.ExecutionState != "" && e.ExecutionState != RotationStateCompleted {
			return fmt.Errorf("pending rotation %s has an unresolved confirmation", agentID)
		}
		if !pendingAgentIDEqual(e.AgentID, agentID) {
			newEntries = append(newEntries, e)
		}
	}

	return s.writeAllLocked(newEntries)
}

// GetContext retrieves a pending rotation by agent ID, honoring any
// context-scoped store attached via PendingRotationStoreContextKey.
func (s *PendingRotationStore) GetContext(ctx context.Context, agentID string) (*PendingRotation, error) {
	if scoped := s.forContext(ctx); scoped != s {
		return scoped.Get(agentID)
	}
	return s.Get(agentID)
}

// Get retrieves a pending rotation by agent ID.
func (s *PendingRotationStore) Get(agentID string) (*PendingRotation, error) {
	if scoped, ok := s.agentStores.Load(agentID); ok {
		if target := scoped.(*PendingRotationStore); target != nil && target != s {
			return target.Get(agentID)
		}
	}
	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()

	entries, err := s.readAllLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	for _, e := range entries {
		if pendingAgentIDEqual(e.AgentID, agentID) && storedPendingVisible(e, now) {
			return e.ToPendingRotation(), nil
		}
	}

	return nil, nil
}

// legacyAbortCompleted reads the atomically published journal without waiting
// on a writer's mutex. A concurrent rename can yield an older snapshot, which
// simply retains the cached request until the next coordinator pass.
func (s *PendingRotationStore) legacyAbortCompleted(agentID, executionID string) bool {
	if scoped, ok := s.agentStores.Load(agentID); ok {
		if target := scoped.(*PendingRotationStore); target != nil && target != s {
			return target.legacyAbortCompleted(agentID, executionID)
		}
	}
	entries, err := s.readAllContext(context.Background())
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.AgentID == agentID && entry.ExecutionID == executionID && entry.LegacyAbort != nil {
			return validateLegacyRotationAbortRecord(entry.ToPendingRotation()) == nil
		}
	}
	return false
}

// GetAll retrieves all non-expired pending rotations.
func (s *PendingRotationStore) GetAll() ([]*PendingRotation, error) {
	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()

	entries, err := s.readAllLocked()
	if err != nil {
		return nil, err
	}

	var result []*PendingRotation
	now := time.Now()
	for _, e := range entries {
		if storedPendingVisible(e, now) {
			result = append(result, e.ToPendingRotation())
		}
	}

	return result, nil
}

// GetForSession retrieves pending rotations for a specific session.
func (s *PendingRotationStore) GetForSession(session string) ([]*PendingRotation, error) {
	return s.GetForSessionContext(context.Background(), session)
}

// GetForSessionContext reads a serialized snapshot without waiting on the
// process-wide mutex. A writer may hold that mutex while waiting for another
// process, so readers use the cancellable file fence directly.
func (s *PendingRotationStore) GetForSessionContext(ctx context.Context, session string) ([]*PendingRotation, error) {
	if ctx == nil {
		return nil, errors.New("pending rotation context is required")
	}
	if scoped := s.forContext(ctx); scoped != s {
		return scoped.GetForSessionContext(ctx, session)
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	entries, err := s.readAllContext(ctx)
	if err != nil {
		return nil, err
	}

	var result []*PendingRotation
	now := time.Now()
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if pendingSessionNameEqual(e.SessionName, session) && storedPendingVisible(e, now) {
			result = append(result, e.ToPendingRotation())
		}
	}

	return result, ctx.Err()
}

func storedPendingRetained(entry StoredPendingRotation, now time.Time) bool {
	return entry.ExecutionState != "" || entry.TimeoutAt.After(now)
}

func storedPendingVisible(entry StoredPendingRotation, now time.Time) bool {
	return entry.ExecutionState != RotationStateCompleted && storedPendingRetained(entry, now)
}

func (s *PendingRotationStore) lock(ctx context.Context) (func(), error) {
	return acquirePendingFileLock(ctx, s.storagePath+".lock")
}

// BeginConfirmation owns one agent's confirmation across processes. The
// selected action is written before execution; a crashed owner leaves an
// explicit interrupted attempt rather than an apparently untouched request.
// The caller must retain release until FinishConfirmation has saved its result.
func (s *PendingRotationStore) BeginConfirmation(ctx context.Context, agentID string, action ConfirmAction, retry bool) (*PendingRotation, func(), error) {
	if ctx == nil {
		return nil, nil, errors.New("confirmation context is required")
	}
	if scoped := s.forContext(ctx); scoped != s {
		pending, release, err := scoped.BeginConfirmation(ctx, agentID, action, retry)
		if err != nil {
			return nil, nil, err
		}
		if agentID != "" {
			s.agentStores.Store(agentID, scoped)
		}
		wrappedRelease := func() {
			if agentID != "" {
				s.agentStores.CompareAndDelete(agentID, scoped)
			}
			if release != nil {
				release()
			}
		}
		return pending, wrappedRelease, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if agentID == "" {
		return nil, nil, errors.New("agent ID is required")
	}
	switch action {
	case ConfirmRotate, ConfirmCompact, ConfirmIgnore, ConfirmPostpone:
	default:
		return nil, nil, fmt.Errorf("unknown confirmation action: %s", action)
	}
	digest := sha256.Sum256([]byte(agentID))
	release, err := acquirePendingFileLock(ctx, fmt.Sprintf("%s.confirm-%x.lock", s.storagePath, digest[:16]))
	if err != nil {
		return nil, nil, err
	}
	claimed := false
	defer func() {
		if !claimed {
			release()
		}
	}()
	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	entries, err := s.readAllLocked()
	if err != nil {
		return nil, nil, err
	}
	for index := range entries {
		entry := &entries[index]
		if !pendingAgentIDEqual(entry.AgentID, agentID) {
			continue
		}
		if !storedPendingRetained(*entry, time.Now()) && !retry {
			return nil, nil, fmt.Errorf("pending rotation for %s has expired", agentID)
		}
		if entry.SelectedAction != "" && entry.SelectedAction != action && !(action == ConfirmIgnore && retry && entry.ExecutionState != RotationStateCompleted) {
			return nil, nil, fmt.Errorf("confirmation for %s already selected %s; cannot change it to %s", agentID, entry.SelectedAction, action)
		}
		if entry.LegacyAbort != nil {
			if err := validateLegacyRotationAbortRecord(entry.ToPendingRotation()); err != nil {
				return nil, nil, err
			}
		}
		if entry.Continuation == nil && (entry.ContinuationManifest != nil ||
			entry.ExecutionState != RotationStateCompleted && entry.Result != nil && (entry.Result.NewPaneID != "" || entry.Result.NewAgentID != "")) {
			return nil, nil, fmt.Errorf("rotation for %s has unverified replacement evidence; inspect it and use 'ntm rotate context recover' with its exact execution ID", agentID)
		}
		if entry.ExecutionState == RotationStateCompleted && entry.Result != nil {
			claimed = true
			return entry.ToPendingRotation(), release, nil
		}
		if entry.Continuation != nil {
			if action != ConfirmRotate {
				return nil, nil, fmt.Errorf("rotation for %s has an unresolved ownership continuation; it cannot be ignored or replaced", agentID)
			}
			if !retry {
				return nil, nil, fmt.Errorf("rotation for %s has an unresolved %s continuation; inspect pending state before retrying", agentID, entry.Continuation.Phase)
			}
			switch entry.Continuation.Phase {
			case rotationHandoffAccepted, rotationOwnershipCommitted, rotationRetired:
				// Continue the same execution, never overwrite its token or
				// redispatch the handoff whose receipt has already been saved.
				claimed = true
				return entry.ToPendingRotation(), release, nil
			default:
				return nil, nil, fmt.Errorf("rotation for %s has an unresolved %s continuation; panes and assignment ownership remain fenced, and handoff will not be repeated", agentID, entry.Continuation.Phase)
			}
		}
		if entry.ExecutionState != "" && !retry {
			return nil, nil, fmt.Errorf("confirmation for %s is %s; inspect pending state and use --retry to explicitly retry the same action", agentID, entry.ExecutionState)
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		entry.SelectedAction = action
		entry.ExecutionState = RotationStateInProgress
		entry.ExecutionID = rand.Text()
		entry.Result = nil
		if err := s.writeAllLocked(entries); err != nil {
			return nil, nil, fmt.Errorf("persist confirmation ownership: %w", err)
		}
		claimed = true
		return entry.ToPendingRotation(), release, nil
	}
	return nil, nil, fmt.Errorf("no pending rotation found for agent %s", agentID)
}

// BeginResolution owns the same execution fence as confirmation. Recovering
// an interrupted owner requires its exact token, so an operator inspecting an
// older request cannot resolve a newer rotation of the same agent.
func (s *PendingRotationStore) BeginResolution(ctx context.Context, agentID, executionID string, action RotationResolutionAction, reason string) (*PendingRotation, func(), error) {
	if ctx == nil {
		return nil, nil, errors.New("rotation recovery context is required")
	}
	if scoped := s.forContext(ctx); scoped != s {
		pending, release, err := scoped.BeginResolution(ctx, agentID, executionID, action, reason)
		if err != nil {
			return nil, nil, err
		}
		if agentID != "" {
			s.agentStores.Store(agentID, scoped)
		}
		wrappedRelease := func() {
			if agentID != "" {
				s.agentStores.CompareAndDelete(agentID, scoped)
			}
			if release != nil {
				release()
			}
		}
		return pending, wrappedRelease, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	reason = strings.TrimSpace(reason)
	if strings.TrimSpace(agentID) == "" || strings.TrimSpace(executionID) == "" || reason == "" {
		return nil, nil, errors.New("rotation recovery requires an agent, exact execution ID, and operator reason")
	}
	if action != RotationResolutionAccept && action != RotationResolutionAbort {
		return nil, nil, fmt.Errorf("unknown rotation resolution: %s", action)
	}
	digest := sha256.Sum256([]byte(agentID))
	release, err := acquirePendingFileLock(ctx, fmt.Sprintf("%s.confirm-%x.lock", s.storagePath, digest[:16]))
	if err != nil {
		return nil, nil, err
	}
	claimed := false
	defer func() {
		if !claimed {
			release()
		}
	}()
	// The file fence also serializes goroutines. Avoid pendingMu here: a
	// writer may hold it while waiting for a file lock owned by another
	// process, and an operator's canceled request must remain cancellable.
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	entries, err := s.readAllContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	for index := range entries {
		entry := &entries[index]
		if !pendingAgentIDEqual(entry.AgentID, agentID) {
			continue
		}
		if entry.ExecutionID != executionID {
			return nil, nil, errors.New("rotation execution changed; inspect the current pending request before resolving it")
		}
		pending := entry.ToPendingRotation()
		if pending.Continuation == nil || pending.LegacyAbort != nil {
			if err := validateLegacyRotationAbortRecord(pending); err != nil {
				return nil, nil, err
			}
			if action != RotationResolutionAbort {
				return nil, nil, errors.New("a failed legacy rotation without a continuation can only be aborted as a record; acceptance requires durable handoff evidence")
			}
			if abort := pending.LegacyAbort; abort != nil {
				if abort.Resolution.Reason != reason {
					return nil, nil, errors.New("rotation recovery already has a different recorded reason; retry the original decision and reason")
				}
				claimed = true
				return pending, release, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			now := time.Now().UTC()
			entry.LegacyAbort = &LegacyRotationAbort{
				Resolution:   RotationResolution{Action: action, Reason: reason, RecordedAt: now},
				FailedResult: *entry.Result,
			}
			entry.Result = &RotationResult{
				Success: true, OldAgentID: entry.AgentID, OldPaneID: entry.PaneID,
				Method: entry.Result.Method, State: RotationStateAborted, Timestamp: now,
				ResolutionAction: RotationResolutionAbort, RecordOnly: true,
			}
			entry.ExecutionState = RotationStateCompleted
			// There are no external effects to resume. Preserve the failure and
			// publish its administrative outcome in the same atomic store write.
			if err := s.writeAllLocked(entries); err != nil {
				return nil, nil, fmt.Errorf("persist legacy rotation abort: %w", err)
			}
			claimed = true
			return entry.ToPendingRotation(), release, nil
		}
		if err := validateRotationRecoveryRecord(pending); err != nil {
			return nil, nil, err
		}
		if !rotationResolutionAllowed(pending.Continuation, action) {
			return nil, nil, fmt.Errorf("cannot resolve rotation phase %s with %s; the recorded handoff or recovery decision cannot be reversed", pending.Continuation.Phase, action)
		}
		if resolution := pending.Continuation.Resolution; resolution != nil {
			if resolution.Reason != reason {
				return nil, nil, errors.New("rotation recovery already has a different recorded reason; retry the original decision and reason")
			}
			claimed = true
			return pending, release, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		pending.Continuation.Resolution = &RotationResolution{Action: action, Reason: reason, RecordedAt: time.Now().UTC()}
		entry.Continuation = cloneRotationContinuation(pending.Continuation)
		if err := s.writeAllLocked(entries); err != nil {
			return nil, nil, fmt.Errorf("persist operator rotation decision: %w", err)
		}
		claimed = true
		return pending, release, nil
	}
	return nil, nil, fmt.Errorf("no pending rotation found for agent %s", agentID)
}

// SaveContinuation journals a phase before crossing the next external
// boundary. The confirmation claim's token is a compare-and-swap guard; a
// stale executor cannot overwrite another attempt's recovery record.
func (s *PendingRotationStore) SaveContinuation(ctx context.Context, pending *PendingRotation, continuation *RotationContinuation) error {
	if ctx == nil || pending == nil || pending.ExecutionID == "" {
		return errors.New("confirmation ownership is required to save continuation")
	}
	if scoped := s.forContext(ctx); scoped != s {
		return scoped.SaveContinuation(ctx, pending, continuation)
	}
	if continuation != nil && continuation.Token != pending.ExecutionID {
		return errors.New("continuation token does not match confirmation ownership")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := s.readAllContext(ctx)
	if err != nil {
		return err
	}
	for index := range entries {
		entry := &entries[index]
		if entry.AgentID != pending.AgentID {
			continue
		}
		if entry.ExecutionID != pending.ExecutionID || entry.SelectedAction != pending.SelectedAction {
			return errors.New("confirmation ownership changed before saving continuation")
		}
		if entry.LegacyAbort != nil {
			return errors.New("a completed legacy rotation abort cannot acquire a continuation")
		}
		if entry.Continuation != nil && entry.Continuation.Resolution != nil {
			decision := entry.Continuation.Resolution
			if continuation == nil || continuation.Resolution == nil || continuation.Resolution.Action != decision.Action ||
				continuation.Resolution.Reason != decision.Reason || !continuation.Resolution.RecordedAt.Equal(decision.RecordedAt) ||
				!rotationResolutionAllowed(continuation, decision.Action) {
				return errors.New("the recorded operator recovery decision cannot be changed or removed")
			}
		}
		entry.Continuation = cloneRotationContinuation(continuation)
		entry.ContinuationManifest = nil
		if continuation != nil && continuation.Manifest != nil {
			manifest := *continuation.Manifest
			entry.ContinuationManifest = &manifest
		}
		if err := s.writeAllLocked(entries); err != nil {
			return err
		}
		pending.Continuation = cloneRotationContinuation(continuation)
		return nil
	}
	return errors.New("confirmation request disappeared before saving continuation")
}

// FinishConfirmation records the actual outcome, even when the execution
// context was canceled. Successful receipts remain replayable until a new
// threshold request is enqueued; unresolved outcomes remain visible in pending.
func (s *PendingRotationStore) FinishConfirmation(ctx context.Context, pending *PendingRotation, result RotationResult) error {
	if ctx == nil || pending == nil || pending.ExecutionID == "" {
		return errors.New("confirmation ownership is required")
	}
	if scoped := s.forContext(ctx); scoped != s {
		return scoped.FinishConfirmation(ctx, pending, result)
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	unlock, err := s.lock(persistCtx)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := s.readAllContext(persistCtx)
	if err != nil {
		return err
	}
	for index := range entries {
		entry := &entries[index]
		if entry.AgentID != pending.AgentID {
			continue
		}
		if entry.ExecutionID != pending.ExecutionID || entry.SelectedAction != pending.SelectedAction {
			return errors.New("confirmation ownership changed before recording outcome")
		}
		if entry.LegacyAbort != nil {
			return errors.New("the recorded legacy rotation abort outcome cannot be overwritten")
		}
		entry.Result = &result
		entry.ExecutionState = RotationStateFailed
		if result.Success {
			entry.ExecutionState = RotationStateCompleted
			if pending.SelectedAction == ConfirmPostpone {
				entry.TimeoutAt = pending.TimeoutAt
				entry.SelectedAction = ""
				entry.ExecutionState = ""
				entry.ExecutionID = ""
				entry.Result = nil
			}
		} else if result.RotationDue {
			// The action finished but left what raised the request in place
			// (compaction did not resolve it), so the request is open again
			// for any action, with this outcome kept as its last result.
			// Clearing it let the coordinator raise the same request again on
			// its next tick; a failed claim would demand a --retry of the
			// same action.
			entry.SelectedAction = ""
			entry.ExecutionState = ""
			entry.ExecutionID = ""
		}
		return s.writeAllLocked(entries)
	}
	return errors.New("confirmation request disappeared before recording outcome")
}

// Clear removes all pending rotations.
func (s *PendingRotationStore) Clear() error {
	s.agentStores.Clear()
	mu := s.pathMu()
	mu.Lock()
	defer mu.Unlock()
	unlock, err := s.lock(context.Background())
	if err != nil {
		return err
	}
	defer unlock()

	entries, err := s.readAllLocked()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.ExecutionState != "" && entry.ExecutionState != RotationStateCompleted {
			return fmt.Errorf("cannot clear unresolved confirmation for %s", entry.AgentID)
		}
	}
	err = os.Remove(s.storagePath)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// readAllLocked reads all entries (caller must hold lock).
func (s *PendingRotationStore) readAllLocked() ([]StoredPendingRotation, error) {
	return s.readAllContext(context.Background())
}

func (s *PendingRotationStore) readAllContext(ctx context.Context) ([]StoredPendingRotation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(s.storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return []StoredPendingRotation{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var entries []StoredPendingRotation
	agents := make(map[string]bool)
	executions := make(map[string]string)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	line := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line++
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var entry StoredPendingRotation
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, fmt.Errorf("pending rotation store is invalid at line %d: %w", line, err)
		}
		if strings.TrimSpace(entry.AgentID) == "" || agents[entry.AgentID] {
			return nil, fmt.Errorf("pending rotation store has an empty or duplicate agent ID at line %d", line)
		}
		agents[entry.AgentID] = true
		if entry.ExecutionID != "" {
			if owner, exists := executions[entry.ExecutionID]; exists {
				return nil, fmt.Errorf("pending rotation store reuses execution identity for %s and %s", owner, entry.AgentID)
			}
			executions[entry.ExecutionID] = entry.AgentID
		}
		entries = append(entries, entry)
	}

	if err := scanner.Err(); err != nil {
		return entries, err
	}

	return entries, ctx.Err()
}

func pendingAgentIDEqual(left, right string) bool {
	return strings.Compare(left, right) == 0
}

func pendingSessionNameEqual(left, right string) bool {
	return strings.Compare(left, right) == 0
}

// writeAllLocked writes all entries atomically (caller must hold lock).
func (s *PendingRotationStore) writeAllLocked(entries []StoredPendingRotation) error {
	// Ensure directory exists
	if err := os.MkdirAll(filepath.Dir(s.storagePath), 0755); err != nil {
		return fmt.Errorf("creating directory: %w", err)
	}

	// Write to temp file first
	tmpFile, err := os.CreateTemp(filepath.Dir(s.storagePath), "pending-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	tmpFileClosed := false
	defer func() {
		if !tmpFileClosed {
			_ = tmpFile.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	writer := bufio.NewWriter(tmpFile)
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("marshaling pending rotation %q: %w", entry.AgentID, err)
		}
		if _, err := writer.Write(data); err != nil {
			return err
		}
		if err := writer.WriteByte('\n'); err != nil {
			return err
		}
	}

	if err := writer.Flush(); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		tmpFileClosed = true
		return err
	}
	tmpFileClosed = true

	if err := os.Chmod(tmpPath, 0600); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, s.storagePath); err != nil {
		return err
	}
	tmpPath = "" // Prevent defer from removing the successfully renamed file
	return nil
}

// DefaultPendingRotationStore is the default global pending rotation store.
var DefaultPendingRotationStore = NewPendingRotationStore()

// AddPendingRotation adds a pending rotation to the default store.
func AddPendingRotation(pending *PendingRotation) error {
	return DefaultPendingRotationStore.Add(pending)
}

// RemovePendingRotation removes a pending rotation from the default store.
func RemovePendingRotation(agentID string) error {
	return DefaultPendingRotationStore.Remove(agentID)
}

// GetPendingRotationByID retrieves a pending rotation from the default store.
func GetPendingRotationByID(agentID string) (*PendingRotation, error) {
	return DefaultPendingRotationStore.Get(agentID)
}

// GetPendingRotationByIDContext retrieves a pending rotation from the default
// store or any context-scoped store attached to ctx.
func GetPendingRotationByIDContext(ctx context.Context, agentID string) (*PendingRotation, error) {
	return DefaultPendingRotationStore.GetContext(ctx, agentID)
}

// GetAllPendingRotations retrieves all pending rotations from the default store.
func GetAllPendingRotations() ([]*PendingRotation, error) {
	return DefaultPendingRotationStore.GetAll()
}

// GetPendingRotationsForSession retrieves pending rotations for a session.
func GetPendingRotationsForSession(session string) ([]*PendingRotation, error) {
	return DefaultPendingRotationStore.GetForSession(session)
}

// GetPendingRotationsForSessionContext retrieves a session's pending rotations
// while honoring cancellation during lock acquisition and snapshot reads.
func GetPendingRotationsForSessionContext(ctx context.Context, session string) ([]*PendingRotation, error) {
	return DefaultPendingRotationStore.GetForSessionContext(ctx, session)
}
