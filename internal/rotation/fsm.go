package rotation

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// LifecycleState is the unified state of a pane undergoing context rotation,
// coordinator-triggered rotation, CAAM account failover, or auth restart.
type LifecycleState string

const (
	StateIdle              LifecycleState = "idle"
	StateDraining          LifecycleState = "draining"
	StateHandingOff        LifecycleState = "handing_off"
	StateVerifying         LifecycleState = "verifying"
	StateActive            LifecycleState = "active"
	StateFailedRecoverable LifecycleState = "failed_recoverable"
)

var (
	// ErrLifecycleLeaseHeld indicates another rotation/failover owner currently
	// holds an active in-flight transition lease for the target pane.
	ErrLifecycleLeaseHeld = errors.New("pane lifecycle lease held by another owner")
	// ErrLeaseFenced indicates a stale or mismatched lease token attempted a
	// transition after ownership expired, completed, or was taken over.
	ErrLeaseFenced = errors.New("pane lifecycle lease is stale or fenced")
	// ErrInvalidTransition indicates a disallowed FSM state transition.
	ErrInvalidTransition = errors.New("invalid pane lifecycle state transition")
)

// validLifecycleTransitions defines the canonical transition table shared by
// context rotation, coordinator rotation, CAAM failover, and auth restart.
var validLifecycleTransitions = map[LifecycleState]map[LifecycleState]bool{
	StateIdle: {
		StateDraining: true,
	},
	StateDraining: {
		StateHandingOff:        true,
		StateFailedRecoverable: true,
		StateIdle:              true,
	},
	StateHandingOff: {
		StateVerifying:         true,
		StateFailedRecoverable: true,
	},
	StateVerifying: {
		StateActive:            true,
		StateFailedRecoverable: true,
	},
	StateActive: {
		StateIdle: true,
	},
	StateFailedRecoverable: {
		StateDraining: true,
		StateIdle:     true,
	},
}

// ValidTransition reports whether moving from -> to is permitted by the unified
// rotation/failover FSM transition table.
func ValidTransition(from, to LifecycleState) bool {
	allowed, ok := validLifecycleTransitions[from]
	if !ok {
		return false
	}
	return allowed[to]
}

// LifecycleTransition records one audited state change on a pane lifecycle.
type LifecycleTransition struct {
	From      LifecycleState `json:"from"`
	To        LifecycleState `json:"to"`
	OwnerID   string         `json:"owner_id"`
	OpID      string         `json:"op_id"`
	Kind      string         `json:"kind"`
	Reason    string         `json:"reason,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

// PaneLifecycle is an immutable snapshot of a pane's rotation/failover FSM state.
type PaneLifecycle struct {
	PaneKey        string                `json:"pane_key"`
	State          LifecycleState        `json:"state"`
	OwnerID        string                `json:"owner_id,omitempty"`
	OpID           string                `json:"op_id,omitempty"`
	Kind           string                `json:"kind,omitempty"`
	Token          uint64                `json:"token,omitempty"`
	FailedFrom     LifecycleState        `json:"failed_from,omitempty"`
	LastCheckpoint string                `json:"last_checkpoint,omitempty"`
	RecoveryHint   string                `json:"recovery_hint,omitempty"`
	UpdatedAt      time.Time             `json:"updated_at"`
	History        []LifecycleTransition `json:"history,omitempty"`
}

// LifecycleLease is a fenced single-owner capability token for one pane's
// rotation or failover attempt.
type LifecycleLease struct {
	PaneKey string
	OwnerID string
	OpID    string
	Kind    string
	Token   uint64
	// scopedKey pins the original server identity for the entire lease. A
	// later client/socket change must never release another server's pane.
	scopedKey string
}

// LifecycleCoordinator enforces single-owner pane lease fencing, valid FSM
// transitions, idempotent retries, and unambiguous crash-recovery states across
// all rotation and failover engines.
type LifecycleCoordinator struct {
	mu      sync.Mutex
	panes   map[string]*PaneLifecycle
	nextTok atomic.Uint64
	now     func() time.Time
	// The default coordinator takes a kernel-backed lease as well as the
	// in-memory FSM lease. Isolated coordinators leave these hooks nil.
	scopePane   func(string) (string, error)
	lockPane    func(string) (func() error, error)
	probePane   func(string) (bool, error)
	releasePane map[string]func() error
}

var (
	defaultLifecycleOnce sync.Once
	defaultLifecycle     *LifecycleCoordinator
)

// DefaultLifecycleCoordinator returns the rotation/failover FSM shared across
// context rotation, coordinator rotation, CAAM failover, and auth restart. Its
// pane leases exclude cooperating NTM processes sharing the local user cache;
// the kernel releases ownership when an owner exits. Lifecycle history remains
// process-local, and each engine retains its own durable recovery receipts.
func DefaultLifecycleCoordinator() *LifecycleCoordinator {
	defaultLifecycleOnce.Do(func() {
		defaultLifecycle = NewLifecycleCoordinator()
		defaultLifecycle.scopePane = lifecyclePaneScope
		defaultLifecycle.lockPane = lockLifecyclePane
		defaultLifecycle.probePane = probeLifecyclePane
	})
	return defaultLifecycle
}

// NewLifecycleCoordinator constructs an isolated, in-memory FSM coordinator.
// Production rotation/failover entry points use DefaultLifecycleCoordinator so
// their leases also exclude other NTM processes.
func NewLifecycleCoordinator() *LifecycleCoordinator {
	return &LifecycleCoordinator{
		panes:       make(map[string]*PaneLifecycle),
		now:         time.Now,
		releasePane: make(map[string]func() error),
	}
}

const lifecycleScopeFormat = "#{socket_path}\t#{pid}\t#{host}\t#{pane_id}"

// lifecyclePaneScope asks the selected tmux server for its identity instead of
// guessing from TMUX: a wrapper can select a different socket, and the same
// server can be reached through different SSH aliases.
func lifecyclePaneScope(paneKey string) (string, error) {
	return lifecyclePaneScopeForClient(tmux.DefaultClient, paneKey)
}

// lifecyclePaneScopeForClient binds ownership to the client that will perform
// the mutations, even if the global client changes while an operation waits.
// The physical pane ID is verified so an index selector cannot bind elsewhere.
func lifecyclePaneScopeForClient(client *tmux.Client, paneKey string) (string, error) {
	if client == nil {
		return "", errors.New("lifecycle lease requires a tmux client")
	}
	if len(paneKey) < 2 || paneKey[0] != '%' {
		return "", errors.New("lifecycle lease requires a physical tmux pane ID")
	}
	for _, ch := range paneKey[1:] {
		if ch < '0' || ch > '9' {
			return "", errors.New("lifecycle lease requires a physical tmux pane ID")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := client.RunContext(ctx, "display-message", "-p", "-t", paneKey, lifecycleScopeFormat)
	if err != nil {
		return "", fmt.Errorf("resolve lifecycle tmux server identity: %w", err)
	}
	trimmed := strings.TrimRight(output, "\r\n")
	parts := strings.Split(trimmed, "\t")
	socketOK := len(parts) > 0 && (strings.HasPrefix(parts[0], "/") || filepath.IsAbs(parts[0]))
	if len(parts) != 4 || !socketOK || parts[2] == "" || parts[3] != paneKey || strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errors.New("tmux returned an invalid lifecycle server identity")
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil || pid <= 0 {
		return "", errors.New("tmux returned an invalid lifecycle server PID")
	}
	return strings.Join(parts, "\x00"), nil
}

func lifecycleLockPath(scopedKey string, createDir bool) (string, error) {
	root, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(root) {
		return "", errors.New("lifecycle lease requires an absolute user cache directory")
	}
	dir := filepath.Join(root, "ntm", "pane-lifecycle")
	if createDir {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create lifecycle lease directory: %w", err)
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if !createDir && errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("inspect lifecycle lease directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return "", errors.New("lifecycle lease directory must be a real, non-shared directory")
	}
	if err := validateLifecycleDirOwner(info); err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(scopedKey))
	return filepath.Join(dir, fmt.Sprintf("%x.lock", digest)), nil
}

func lockLifecyclePane(scopedKey string) (func() error, error) {
	path, err := lifecycleLockPath(scopedKey, true)
	if err != nil {
		return nil, err
	}
	return tryLifecycleFileLock(path)
}

func probeLifecyclePane(scopedKey string) (bool, error) {
	path, err := lifecycleLockPath(scopedKey, false)
	if err != nil {
		return true, err
	}
	if path == "" {
		return false, nil
	}
	return probeLifecycleFileLock(path)
}

func (c *LifecycleCoordinator) paneKey(paneKey string) (string, error) {
	paneKey = strings.TrimSpace(paneKey)
	if c.scopePane != nil {
		return c.scopePane(paneKey)
	}
	return paneKey, nil
}

func (c *LifecycleCoordinator) releasePaneLocked(key string) error {
	release := c.releasePane[key]
	delete(c.releasePane, key)
	if release != nil {
		return release()
	}
	return nil
}

const maxLifecycleHistory = 64

func isInFlightState(st LifecycleState) bool {
	return st == StateDraining || st == StateHandingOff || st == StateVerifying
}

func appendLifecycleHistory(cur *PaneLifecycle, tr LifecycleTransition) {
	cur.History = append(cur.History, tr)
	if len(cur.History) > maxLifecycleHistory {
		trimmed := make([]LifecycleTransition, maxLifecycleHistory)
		copy(trimmed, cur.History[len(cur.History)-maxLifecycleHistory:])
		cur.History = trimmed
	}
}

// Acquire claims exclusive ownership for paneKey and transitions idle (or
// failed_recoverable on retry) into draining. Re-acquiring with the same
// (ownerID, opID) while already active is idempotent and returns the live lease.
func (c *LifecycleCoordinator) Acquire(paneKey, ownerID, opID, kind string) (*LifecycleLease, error) {
	return c.acquire(paneKey, ownerID, opID, kind, c.scopePane)
}

// AcquireForClient uses the same lifecycle protocol while pinning scope to the
// client that will mutate the pane. This prevents an operation prepared for one
// server from acquiring ownership on a later-selected global server instead.
// Isolated coordinators remain in-memory for injected behavioral tests.
func (c *LifecycleCoordinator) AcquireForClient(client *tmux.Client, paneKey, ownerID, opID, kind string) (*LifecycleLease, error) {
	if client == nil {
		return nil, errors.New("lifecycle lease requires a tmux client")
	}
	scope := c.scopePane
	if scope != nil {
		scope = func(pane string) (string, error) {
			return lifecyclePaneScopeForClient(client, pane)
		}
	}
	return c.acquire(paneKey, ownerID, opID, kind, scope)
}

func (c *LifecycleCoordinator) acquire(paneKey, ownerID, opID, kind string, scope func(string) (string, error)) (*LifecycleLease, error) {
	paneKey = strings.TrimSpace(paneKey)
	ownerID = strings.TrimSpace(ownerID)
	opID = strings.TrimSpace(opID)
	kind = strings.TrimSpace(kind)
	if paneKey == "" {
		return nil, fmt.Errorf("%w: pane key is required", ErrInvalidTransition)
	}
	scopedKey := paneKey
	if scope != nil {
		var err error
		scopedKey, err = scope(paneKey)
		if err != nil {
			return nil, err
		}
	}
	if ownerID == "" {
		ownerID = kind
	}
	if opID == "" {
		opID = fmt.Sprintf("%s-%d", ownerID, c.nextTok.Add(1))
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cur, ok := c.panes[scopedKey]
	if !ok {
		cur = &PaneLifecycle{
			PaneKey: paneKey,
			State:   StateIdle,
		}
		c.panes[scopedKey] = cur
	}

	if isInFlightState(cur.State) {
		if cur.OwnerID == ownerID && cur.OpID == opID {
			return &LifecycleLease{
				PaneKey:   paneKey,
				OwnerID:   cur.OwnerID,
				OpID:      cur.OpID,
				Kind:      cur.Kind,
				Token:     cur.Token,
				scopedKey: scopedKey,
			}, nil
		}
		return nil, fmt.Errorf("%w: pane %s currently in %s owned by %s (kind=%s op=%s)",
			ErrLifecycleLeaseHeld, paneKey, cur.State, cur.OwnerID, cur.Kind, cur.OpID)
	}

	if !ValidTransition(cur.State, StateDraining) {
		return nil, fmt.Errorf("%w: cannot acquire pane %s from state %s", ErrInvalidTransition, paneKey, cur.State)
	}
	if c.lockPane != nil {
		release, err := c.lockPane(scopedKey)
		if err != nil {
			return nil, fmt.Errorf("acquire pane %s lifecycle lease: %w", paneKey, err)
		}
		c.releasePane[scopedKey] = release
	}

	now := c.now().UTC()
	tok := c.nextTok.Add(1)
	from := cur.State
	cur.State = StateDraining
	cur.OwnerID = ownerID
	cur.OpID = opID
	cur.Kind = kind
	cur.Token = tok
	cur.FailedFrom = ""
	cur.LastCheckpoint = "acquired"
	cur.RecoveryHint = ""
	cur.UpdatedAt = now
	appendLifecycleHistory(cur, LifecycleTransition{
		From:      from,
		To:        StateDraining,
		OwnerID:   ownerID,
		OpID:      opID,
		Kind:      kind,
		Reason:    "lease_acquired",
		Timestamp: now,
	})

	slog.Info("rotation fsm transition",
		"pane", paneKey,
		"owner", ownerID,
		"op_id", opID,
		"kind", kind,
		"from", string(from),
		"to", string(StateDraining))

	return &LifecycleLease{
		PaneKey:   paneKey,
		OwnerID:   ownerID,
		OpID:      opID,
		Kind:      kind,
		Token:     tok,
		scopedKey: scopedKey,
	}, nil
}

// Transition advances the leased pane to next while enforcing owner/token
// fencing and the canonical transition table. Re-applying the current state
// with the same lease is idempotent.
func (c *LifecycleCoordinator) Transition(lease *LifecycleLease, next LifecycleState, reason string) error {
	if lease == nil {
		return ErrLeaseFenced
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cur, ok := c.panes[lease.scopedKey]
	if !ok || cur.PaneKey != lease.PaneKey || cur.Token != lease.Token || cur.OwnerID != lease.OwnerID || cur.OpID != lease.OpID {
		return fmt.Errorf("%w: pane %s owner %s op %s", ErrLeaseFenced, lease.PaneKey, lease.OwnerID, lease.OpID)
	}
	if !isInFlightState(cur.State) {
		return fmt.Errorf("%w: pane %s is in non-active state %s; re-acquire lease", ErrLeaseFenced, lease.PaneKey, cur.State)
	}
	if cur.State == next {
		return nil // idempotent retry
	}
	if next == StateIdle || next == StateDraining || next == StateActive || next == StateFailedRecoverable {
		return fmt.Errorf("%w: pane %s cannot use Transition to move %s -> %s", ErrInvalidTransition, lease.PaneKey, cur.State, next)
	}
	if !ValidTransition(cur.State, next) {
		return fmt.Errorf("%w: pane %s cannot move %s -> %s", ErrInvalidTransition, lease.PaneKey, cur.State, next)
	}

	now := c.now().UTC()
	from := cur.State
	cur.State = next
	cur.LastCheckpoint = string(next)
	cur.UpdatedAt = now
	appendLifecycleHistory(cur, LifecycleTransition{
		From:      from,
		To:        next,
		OwnerID:   lease.OwnerID,
		OpID:      lease.OpID,
		Kind:      lease.Kind,
		Reason:    reason,
		Timestamp: now,
	})

	slog.Info("rotation fsm transition",
		"pane", lease.PaneKey,
		"owner", lease.OwnerID,
		"op_id", lease.OpID,
		"kind", lease.Kind,
		"from", string(from),
		"to", string(next),
		"reason", reason)
	return nil
}

// FailRecoverable moves an active lease into failed_recoverable and records
// the interrupted checkpoint and recovery hint so a retry or operator can
// recover unambiguously without split-brain ownership.
func (c *LifecycleCoordinator) FailRecoverable(lease *LifecycleLease, checkpoint, reason, recoveryHint string) error {
	if lease == nil {
		return ErrLeaseFenced
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cur, ok := c.panes[lease.scopedKey]
	if !ok || cur.PaneKey != lease.PaneKey || cur.Token != lease.Token || cur.OwnerID != lease.OwnerID || cur.OpID != lease.OpID {
		return fmt.Errorf("%w: pane %s owner %s op %s", ErrLeaseFenced, lease.PaneKey, lease.OwnerID, lease.OpID)
	}
	if cur.State == StateFailedRecoverable {
		return nil
	}
	if !ValidTransition(cur.State, StateFailedRecoverable) {
		return fmt.Errorf("%w: pane %s cannot fail from %s", ErrInvalidTransition, lease.PaneKey, cur.State)
	}

	now := c.now().UTC()
	from := cur.State
	cur.FailedFrom = from
	cur.State = StateFailedRecoverable
	if strings.TrimSpace(checkpoint) != "" {
		cur.LastCheckpoint = checkpoint
	}
	cur.RecoveryHint = recoveryHint
	cur.UpdatedAt = now
	appendLifecycleHistory(cur, LifecycleTransition{
		From:      from,
		To:        StateFailedRecoverable,
		OwnerID:   lease.OwnerID,
		OpID:      lease.OpID,
		Kind:      lease.Kind,
		Reason:    reason,
		Timestamp: now,
	})

	slog.Warn("rotation fsm failed_recoverable",
		"pane", lease.PaneKey,
		"owner", lease.OwnerID,
		"op_id", lease.OpID,
		"kind", lease.Kind,
		"from", string(from),
		"checkpoint", cur.LastCheckpoint,
		"reason", reason,
		"recovery_hint", recoveryHint)
	return c.releasePaneLocked(lease.scopedKey)
}

// Complete finishes a verified lifecycle transition (verifying -> active -> idle)
// and releases the pane for subsequent cycles.
func (c *LifecycleCoordinator) Complete(lease *LifecycleLease, reason string) error {
	if lease == nil {
		return ErrLeaseFenced
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cur, ok := c.panes[lease.scopedKey]
	if !ok || cur.PaneKey != lease.PaneKey || cur.Token != lease.Token || cur.OwnerID != lease.OwnerID || cur.OpID != lease.OpID {
		return fmt.Errorf("%w: pane %s owner %s op %s", ErrLeaseFenced, lease.PaneKey, lease.OwnerID, lease.OpID)
	}
	if cur.State == StateIdle {
		if cur.LastCheckpoint == "completed" {
			return nil
		}
		return fmt.Errorf("%w: pane %s was already released via %s", ErrInvalidTransition, lease.PaneKey, cur.LastCheckpoint)
	}

	now := c.now().UTC()
	if cur.State == StateVerifying {
		cur.State = StateActive
		appendLifecycleHistory(cur, LifecycleTransition{
			From:      StateVerifying,
			To:        StateActive,
			OwnerID:   lease.OwnerID,
			OpID:      lease.OpID,
			Kind:      lease.Kind,
			Reason:    reason,
			Timestamp: now,
		})
	}
	if cur.State != StateActive {
		return fmt.Errorf("%w: pane %s cannot complete from %s", ErrInvalidTransition, lease.PaneKey, cur.State)
	}

	cur.State = StateIdle
	cur.LastCheckpoint = "completed"
	cur.RecoveryHint = ""
	cur.UpdatedAt = now
	appendLifecycleHistory(cur, LifecycleTransition{
		From:      StateActive,
		To:        StateIdle,
		OwnerID:   lease.OwnerID,
		OpID:      lease.OpID,
		Kind:      lease.Kind,
		Reason:    "lease_released",
		Timestamp: now,
	})
	return c.releasePaneLocked(lease.scopedKey)
}

// Abort safely returns a draining or failed_recoverable pane back to idle
// (for example when compaction resolved pressure before handoff or a preflight
// guard declined failover before mutation).
func (c *LifecycleCoordinator) Abort(lease *LifecycleLease, reason string) error {
	if lease == nil {
		return ErrLeaseFenced
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	cur, ok := c.panes[lease.scopedKey]
	if !ok || cur.PaneKey != lease.PaneKey || cur.Token != lease.Token || cur.OwnerID != lease.OwnerID || cur.OpID != lease.OpID {
		return fmt.Errorf("%w: pane %s owner %s op %s", ErrLeaseFenced, lease.PaneKey, lease.OwnerID, lease.OpID)
	}
	if cur.State == StateIdle {
		if cur.LastCheckpoint == "aborted" {
			return nil
		}
		return fmt.Errorf("%w: pane %s was already released via %s", ErrInvalidTransition, lease.PaneKey, cur.LastCheckpoint)
	}
	if !ValidTransition(cur.State, StateIdle) {
		return fmt.Errorf("%w: pane %s cannot abort from %s", ErrInvalidTransition, lease.PaneKey, cur.State)
	}

	now := c.now().UTC()
	from := cur.State
	cur.State = StateIdle
	cur.LastCheckpoint = "aborted"
	cur.FailedFrom = ""
	cur.RecoveryHint = ""
	cur.UpdatedAt = now
	appendLifecycleHistory(cur, LifecycleTransition{
		From:      from,
		To:        StateIdle,
		OwnerID:   lease.OwnerID,
		OpID:      lease.OpID,
		Kind:      lease.Kind,
		Reason:    reason,
		Timestamp: now,
	})
	return c.releasePaneLocked(lease.scopedKey)
}

// IsActive reports whether paneKey currently has an in-flight lease, including
// another process's ownership for the default coordinator. An unavailable
// identity or lock store also blocks automatic actions; Acquire reports why.
func (c *LifecycleCoordinator) IsActive(paneKey string) bool {
	key, err := c.paneKey(paneKey)
	if err != nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.panes[key]
	if ok && isInFlightState(cur.State) {
		return true
	}
	if c.probePane != nil {
		active, err := c.probePane(key)
		return err != nil || active
	}
	if c.lockPane != nil {
		release, err := c.lockPane(key)
		if err != nil {
			return true
		}
		return release() != nil
	}
	return false
}

// Snapshot returns a defensive copy of the pane's lifecycle state.
func (c *LifecycleCoordinator) Snapshot(paneKey string) (PaneLifecycle, bool) {
	key, err := c.paneKey(paneKey)
	if err != nil {
		return PaneLifecycle{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.panes[key]
	if !ok {
		return PaneLifecycle{}, false
	}
	cp := *cur
	cp.History = append([]LifecycleTransition(nil), cur.History...)
	return cp, true
}
