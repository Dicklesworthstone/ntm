package bv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

// ReleaseAssignmentBeadClaim releases a generation's exact Beads actor, or
// its delivered recipient when Beads proves the worker renamed that claim.
// The ownership history and compare-and-set share one SQLite transaction.
// A later generation or a handoff away and back to the same name is preserved.
func ReleaseAssignmentBeadClaim(ctx context.Context, dir string, current *assignment.Assignment) (bool, error) {
	if current == nil {
		return false, errors.New("assignment is required for claim release")
	}
	return releaseBeadClaim(ctx, dir, current.BeadID, current.ClaimActor, current)
}

// AssignmentOwnsBeadClaim checks a previously read assignee against the exact
// generation or a proven recipient rename. Callers still need their normal
// live-pane, reservation and generation guards; claim release rechecks this
// proof atomically rather than relying on this observation.
func AssignmentOwnsBeadClaim(ctx context.Context, dir string, current *assignment.Assignment, assignee string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if current == nil || strings.TrimSpace(current.ClaimActor) == "" {
		return false, nil
	}
	assignee = strings.TrimSpace(assignee)
	if assignee == current.ClaimActor {
		return true, nil
	}
	if assignee == "" || assignee != assignmentClaimRecipient(current) {
		return false, nil
	}
	project, err := worksource.ResolveBeadsProjectDir(dir)
	if err != nil {
		return false, err
	}
	output, err := runBdContext(ctx, project, false, "info", "--json", "--no-auto-import", "--no-auto-flush")
	if err != nil {
		return false, fmt.Errorf("resolve Beads database for assignment ownership: %w", err)
	}
	var info beadsWorkspaceInfo
	if err := json.Unmarshal([]byte(output), &info); err != nil {
		return false, fmt.Errorf("parse Beads workspace for assignment ownership: %w", err)
	}
	if strings.TrimSpace(info.DatabasePath) == "" {
		return false, errors.New("assignment ownership requires a SQLite Beads database")
	}
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(info.DatabasePath, "busy_timeout(5000)", "foreign_keys(ON)"))
	if err != nil {
		return false, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var liveAssignee sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT assignee FROM issues WHERE id = ?", current.BeadID).Scan(&liveAssignee); err != nil {
		return false, fmt.Errorf("read assignment claim owner: %w", err)
	}
	if strings.TrimSpace(liveAssignee.String) != assignee {
		return false, errors.New("assignment claim owner changed during verification")
	}
	return assignmentRecipientOwnsClaim(ctx, tx, current)
}

// A familiar name alone never proves ownership. Legacy, unclaimed and
// undelivered generations retain the exact-actor-only release contract.
func assignmentClaimRecipient(current *assignment.Assignment) string {
	if current == nil || current.BeadID == "" || strings.TrimSpace(current.AgentName) == "" ||
		strings.TrimSpace(current.IdempotencyKey) == "" || current.ClaimState != assignment.ClaimClaimed ||
		current.DispatchState != assignment.DispatchSent || strings.TrimSpace(current.DispatchReceiptID) == "" ||
		strings.TrimSpace(current.ClaimActor) == "" || current.ClaimActor == current.AgentName {
		return ""
	}
	// A replacement generation can retain its predecessor's claim actor.
	// Its durable claim receipt and the tracker transition, rather than the
	// spelling of a newly derived actor, establish the ownership lineage.
	return strings.TrimSpace(current.AgentName)
}

func assignmentRecipientOwnsClaim(ctx context.Context, tx *sql.Tx, current *assignment.Assignment) (bool, error) {
	recipient := assignmentClaimRecipient(current)
	if recipient == "" {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, old_value, new_value FROM events
		WHERE issue_id = ? AND event_type = 'assignee_changed'
		ORDER BY id DESC LIMIT 2`, current.BeadID)
	if err != nil {
		return false, fmt.Errorf("read assignment ownership history: %w", err)
	}
	type transition struct {
		id       int64
		old, new sql.NullString
	}
	var history []transition
	for rows.Next() {
		var event transition
		if err := rows.Scan(&event.id, &event.old, &event.new); err != nil {
			rows.Close()
			return false, fmt.Errorf("read assignment ownership transition: %w", err)
		}
		history = append(history, event)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(history) == 0 || history[0].new.String != recipient {
		return false, nil // Missing history is not proof of ownership.
	}
	if history[0].old.String != current.ClaimActor {
		return false, nil // A different generation or an intervening owner.
	}
	if len(history) < 2 || history[1].new.String != current.ClaimActor {
		return false, nil // The original generation's claim must also be recorded.
	}
	// Closing and reopening creates new work even when a worker keeps the
	// same assignee. Do not let the earlier delivered generation release it.
	var reopened bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM events
		WHERE issue_id = ? AND id > ? AND event_type = 'status_changed'
		AND LOWER(TRIM(old_value)) IN ('closed', 'tombstone'))`,
		current.BeadID, history[1].id).Scan(&reopened); err != nil {
		return false, fmt.Errorf("inspect assignment claim lifecycle: %w", err)
	}
	return !reopened, nil
}
