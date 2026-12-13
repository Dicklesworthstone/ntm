package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MaxAttentionObservationBytes bounds a source baseline independently of the
// event journal. It is large enough for full tracker exports while preventing
// an unbounded payload from being copied into the runtime store.
const MaxAttentionObservationBytes = 32 << 20

// AttentionObservation identifies a complete source observation. ObservedAt
// is the collection's start time, so a slow older collection cannot replace a
// newer baseline. Payload is an internal, versioned representation owned by
// the producer; it is never served as a user-facing projection.
type AttentionObservation struct {
	Scope      string
	ProjectDir string
	SourcePath string
	Revision   string
	ObservedAt time.Time
	Payload    []byte
}

// RefreshAttentionObservation advances the collection fence for an already
// published source revision without loading or replacing its baseline payload.
// The source comparison and fence update are atomic across stores/processes.
// A false result requires collecting and publishing a complete observation.
func (s *Store) RefreshAttentionObservation(ctx context.Context, observation *AttentionObservation) (bool, error) {
	if ctx == nil || observation == nil {
		return false, errors.New("attention observation requires a context and observation")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(observation.Scope) == "" || strings.TrimSpace(observation.Revision) == "" || observation.ObservedAt.IsZero() {
		return false, errors.New("attention observation requires scope, revision, and collection time")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// An unchanged collection must fence off a late older one. MAX also
	// preserves that fence when refreshes arrive out of collection order.
	result, err := s.db.ExecContext(ctx, `
		UPDATE attention_observations SET observed_at_ns = MAX(observed_at_ns, ?)
		WHERE scope = ? AND project_dir = ? AND source_path = ? AND revision = ?`,
		observation.ObservedAt.UnixNano(), observation.Scope, observation.ProjectDir,
		observation.SourcePath, observation.Revision)
	if err != nil {
		return false, fmt.Errorf("refresh attention observation: %w", err)
	}
	matched, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read attention observation refresh: %w", err)
	}
	return matched != 0, nil
}

// PublishAttentionObservation commits source deltas and their baseline
// atomically. diff receives nil for the first observation or a changed source
// identity, and decides whether that baseline warrants any events. It must be
// pure: no IO or calls back into Store, because it runs under the write lock.
//
// Concurrent publishers serialize at SQLite before reading the baseline; only
// the first observer of a revision can append its events. A failed event write,
// canceled context, or failed commit leaves the previous baseline intact for
// retry. The returned events already have durable cursors and must not be
// appended to the store a second time when notifying feed subscribers.
func (s *Store) PublishAttentionObservation(ctx context.Context, observation *AttentionObservation, diff func(previous []byte) ([]StoredAttentionEvent, error)) ([]StoredAttentionEvent, error) {
	if ctx == nil || observation == nil || diff == nil {
		return nil, errors.New("attention observation requires a context, observation, and diff")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(observation.Scope) == "" || strings.TrimSpace(observation.Revision) == "" || observation.ObservedAt.IsZero() {
		return nil, errors.New("attention observation requires scope, revision, and collection time")
	}
	if len(observation.Payload) == 0 || len(observation.Payload) > MaxAttentionObservationBytes {
		return nil, errors.New("attention observation payload exceeds bounds")
	}
	var committed []StoredAttentionEvent
	err := s.Transaction(func(tx *Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Acquire SQLite's writer lock before SELECT, including when another
		// process already inserted the scope. A deferred read-first transaction
		// would race that publisher or fail its read-to-write WAL upgrade.
		insert, err := tx.tx.ExecContext(ctx, `
			INSERT INTO attention_observations
				(scope, project_dir, source_path, revision, observed_at_ns, payload)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(scope) DO NOTHING`, observation.Scope, observation.ProjectDir,
			observation.SourcePath, observation.Revision, observation.ObservedAt.UnixNano(), observation.Payload)
		if err != nil {
			return fmt.Errorf("claim attention observation: %w", err)
		}
		inserted, err := insert.RowsAffected()
		if err != nil {
			return fmt.Errorf("read attention observation claim: %w", err)
		}
		var previous []byte
		if inserted == 0 {
			var project, path, revision string
			var observedAt int64
			err := tx.tx.QueryRowContext(ctx, `
				SELECT project_dir, source_path, revision, observed_at_ns, payload
				FROM attention_observations WHERE scope = ?`, observation.Scope).
				Scan(&project, &path, &revision, &observedAt, &previous)
			if err != nil {
				return fmt.Errorf("read attention observation: %w", err)
			}
			if observation.ObservedAt.UnixNano() <= observedAt {
				return nil
			}
			if project == observation.ProjectDir && path == observation.SourcePath && revision == observation.Revision {
				// Advance the collection fence even for an unchanged source, so
				// a late older observation cannot manufacture a reverse delta.
				_, err := tx.tx.ExecContext(ctx, `UPDATE attention_observations SET observed_at_ns = ? WHERE scope = ?`, observation.ObservedAt.UnixNano(), observation.Scope)
				return err
			}
			if project != observation.ProjectDir || path != observation.SourcePath {
				previous = nil
			}
		}
		events, err := diff(previous)
		if err != nil {
			return fmt.Errorf("diff attention observation: %w", err)
		}
		for i := range events {
			if err := ctx.Err(); err != nil {
				return err
			}
			cursor, err := tx.AppendAttentionEvent(&events[i])
			if err != nil {
				return err
			}
			events[i].Cursor = cursor
		}
		if _, err := tx.tx.ExecContext(ctx, `
			UPDATE attention_observations SET project_dir = ?, source_path = ?,
				revision = ?, observed_at_ns = ?, payload = ? WHERE scope = ?`,
			observation.ProjectDir, observation.SourcePath, observation.Revision,
			observation.ObservedAt.UnixNano(), observation.Payload, observation.Scope); err != nil {
			return fmt.Errorf("publish attention observation: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		committed = events
		return nil
	})
	if err != nil {
		return nil, err
	}
	return committed, nil
}
