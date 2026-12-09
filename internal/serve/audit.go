// Package serve provides audit trail functionality for REST and WebSocket actions.
package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

// AuditAction represents the type of action being audited.
type AuditAction string

const (
	AuditActionCreate    AuditAction = "create"
	AuditActionUpdate    AuditAction = "update"
	AuditActionDelete    AuditAction = "delete"
	AuditActionApprove   AuditAction = "approve"
	AuditActionDeny      AuditAction = "deny"
	AuditActionExecute   AuditAction = "execute"
	AuditActionLogin     AuditAction = "login"
	AuditActionLogout    AuditAction = "logout"
	AuditActionSubscribe AuditAction = "subscribe"
)

// AuditRecord represents a single audit trail entry.
type AuditRecord struct {
	ID         int64       `json:"id"`
	Timestamp  time.Time   `json:"timestamp"`
	RequestID  string      `json:"request_id"`
	UserID     string      `json:"user_id"`
	Role       Role        `json:"role"`
	Action     AuditAction `json:"action"`
	Resource   string      `json:"resource"`
	ResourceID string      `json:"resource_id,omitempty"`
	Method     string      `json:"method"`
	Path       string      `json:"path"`
	StatusCode int         `json:"status_code"`
	Duration   int64       `json:"duration_ms"`
	SessionID  string      `json:"session_id,omitempty"`
	PaneID     string      `json:"pane_id,omitempty"`
	AgentID    string      `json:"agent_id,omitempty"`
	Details    string      `json:"details,omitempty"`
	RemoteAddr string      `json:"remote_addr"`
	UserAgent  string      `json:"user_agent,omitempty"`
	ApprovalID string      `json:"approval_id,omitempty"`
}

// AuditStore persists audit records to durable storage.
type AuditStore struct {
	mu        sync.Mutex
	db        *sql.DB
	jsonlPath string
	jsonlFile *os.File

	// appendMu serializes JSONL appends only. It is separate from mu so that
	// Record does not hold the store lock across its I/O: the SQLite handle is
	// opened with SetMaxOpenConns(1) and busy_timeout=5000, so holding mu
	// across the INSERT serialized EVERY mutating request behind the database
	// — a concurrent POST could stall up to 5s after its handler had already
	// run, and Close() (same mutex) stalled shutdown behind it. An O_APPEND
	// write is not atomic for records larger than the pipe buffer, so the
	// appends still need a lock of their own; it is just a much shorter one.
	appendMu sync.Mutex

	// writeFailures counts audit records that failed to reach the JSONL sink.
	// Logging alone made a silently truncated audit log indistinguishable from
	// a quiet one.
	writeFailures atomic.Int64

	// maxBytes is the size at which the active log rotates. It exists as a
	// field rather than a bare constant so a test can drive rotation without
	// writing 64 MiB; production always uses maxJSONLBytes.
	maxBytes int64

	retention   time.Duration
	stopCleanup chan struct{}
	stopOnce    sync.Once
	cleanupWG   sync.WaitGroup
}

// AuditStoreConfig configures the audit store.
type AuditStoreConfig struct {
	// DBPath is the SQLite database file path.
	DBPath string

	// JSONLPath is the JSONL file path for append-only logging.
	JSONLPath string

	// Retention is how long to keep audit records.
	Retention time.Duration

	// CleanupInterval is how often to run retention cleanup.
	CleanupInterval time.Duration
}

var auditTimestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

func formatAuditTimestamp(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339Nano)
}

func parseAuditTimestamp(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	for _, layout := range auditTimestampLayouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

// DefaultAuditStoreConfig returns sensible defaults for audit storage.
func DefaultAuditStoreConfig(dataDir string) AuditStoreConfig {
	return AuditStoreConfig{
		DBPath:          filepath.Join(dataDir, "audit.db"),
		JSONLPath:       filepath.Join(dataDir, "audit.jsonl"),
		Retention:       90 * 24 * time.Hour, // 90 days
		CleanupInterval: 24 * time.Hour,
	}
}

// NewAuditStore creates a new audit store with SQLite and JSONL persistence.
func NewAuditStore(cfg AuditStoreConfig) (*AuditStore, error) {
	if cfg.Retention <= 0 {
		cfg.Retention = 90 * 24 * time.Hour
	}
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = 24 * time.Hour
	}

	// Ensure directory exists
	if cfg.DBPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0700); err != nil {
			return nil, fmt.Errorf("create audit db dir: %w", err)
		}
	}

	store := &AuditStore{
		retention:   cfg.Retention,
		stopCleanup: make(chan struct{}),
	}

	// Initialize SQLite database
	if cfg.DBPath != "" {
		// Every transaction here writes (schema, repair), so each takes the
		// write lock when it begins; see backfillApprovalDecisions.
		db, err := sql.Open(sqliteutil.DriverName, sqliteutil.ImmediateTransactionFileDSN(
			cfg.DBPath,
			"journal_mode(WAL)",
			"synchronous(NORMAL)",
			"busy_timeout(5000)",
			"foreign_keys(1)",
		))
		if err != nil {
			return nil, fmt.Errorf("open audit db: %w", err)
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		store.db = db

		if err := store.initSchema(); err != nil {
			if closeErr := db.Close(); closeErr != nil {
				log.Printf("audit: close db after init failure: %v", closeErr)
			}
			return nil, fmt.Errorf("init audit schema: %w", err)
		}
	}

	// Initialize JSONL file
	if cfg.JSONLPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.JSONLPath), 0700); err != nil {
			if store.db != nil {
				if closeErr := store.db.Close(); closeErr != nil {
					log.Printf("audit: close db after mkdir failure: %v", closeErr)
				}
			}
			return nil, fmt.Errorf("create audit log dir: %w", err)
		}
		f, err := os.OpenFile(cfg.JSONLPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			if store.db != nil {
				if closeErr := store.db.Close(); closeErr != nil {
					log.Printf("audit: close db after jsonl open failure: %v", closeErr)
				}
			}
			return nil, fmt.Errorf("open audit log: %w", err)
		}
		store.jsonlPath = cfg.JSONLPath
		store.jsonlFile = f
	}

	// Either durable sink can require maintenance: SQLite needs row retention,
	// while a JSONL-only store still needs rotation and segment pruning. Starting
	// this only for SQLite left the supported JSONL-only configuration growing
	// without bound because cleanup() was never called.
	if store.db != nil || store.jsonlFile != nil {
		store.cleanupWG.Add(1)
		go store.cleanupLoop(cfg.CleanupInterval)
	}

	return store, nil
}

// initSchema creates the audit table if it doesn't exist, then repairs rows
// older binaries wrote (backfillApprovalDecisions).
func (s *AuditStore) initSchema() error {
	if err := s.createSchema(); err != nil {
		return err
	}
	// The repair is idempotent and retried on the next open, so a busy
	// database must not keep the audit trail from recording new requests.
	if err := s.backfillApprovalDecisions(); err != nil {
		log.Printf("audit: approval decision backfill deferred: %v", err)
	}
	return nil
}

func (s *AuditStore) createSchema() error {
	// Fast path on restarts: skip write-lock DDL only when the table and all 7
	// expected indexes already exist.
	var existing int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE (type='table' AND name='audit_records') OR (type='index' AND name IN ('idx_audit_timestamp','idx_audit_user_id','idx_audit_request_id','idx_audit_action','idx_audit_resource','idx_audit_session','idx_audit_approval'))`,
	).Scan(&existing); err == nil && existing == 8 {
		return nil
	}

	schema := `
	CREATE TABLE IF NOT EXISTS audit_records (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp TEXT NOT NULL,
		request_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		role TEXT NOT NULL,
		action TEXT NOT NULL,
		resource TEXT NOT NULL,
		resource_id TEXT,
		method TEXT NOT NULL,
		path TEXT NOT NULL,
		status_code INTEGER NOT NULL,
		duration_ms INTEGER NOT NULL,
		session_id TEXT,
		pane_id TEXT,
		agent_id TEXT,
		details TEXT,
		remote_addr TEXT NOT NULL,
		user_agent TEXT,
		approval_id TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON audit_records(timestamp);
	CREATE INDEX IF NOT EXISTS idx_audit_user_id ON audit_records(user_id);
	CREATE INDEX IF NOT EXISTS idx_audit_request_id ON audit_records(request_id);
	CREATE INDEX IF NOT EXISTS idx_audit_action ON audit_records(action);
	CREATE INDEX IF NOT EXISTS idx_audit_resource ON audit_records(resource);
	CREATE INDEX IF NOT EXISTS idx_audit_session ON audit_records(session_id);
	CREATE INDEX IF NOT EXISTS idx_audit_approval ON audit_records(approval_id);
	`
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(schema); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// auditDataVersion is the audit database's PRAGMA user_version once every data
// repair below has run. Binaries before it never set user_version (0).
//
//	1: approve/deny rows carry their approval id and decision action.
const auditDataVersion = 1

// approvalDecisionActions maps the last segment of POST
// /api/v1/approvals/{id}/<decision> to the action it records.
var approvalDecisionActions = map[string]AuditAction{
	"approve": AuditActionApprove,
	"deny":    AuditActionDeny,
}

// approvalDecisionSQL reads approve and deny decisions back from the request
// an audit row recorded. From v1.29.0 (670f6380 removed SetAuditApproval)
// until bd-9uqso and bd-vl313, POST /api/v1/approvals/{id}/approve|deny was
// stored with an empty approval_id and the POST default action "create", and
// the 90-day retention keeps those rows. Every reader (Query, so also
// QueryAuditDBFile behind `ntm audit http`) filters and reports a row's
// approval id and action through these expressions, so it finds those
// decisions whether or not backfillApprovalDecisions has repaired the
// database, and whichever binary wrote the row.
//
// A row is a decision when it is a POST to /api/v1/approvals/{id}/<decision>,
// <decision> a key of approvalDecisionActions, whose {id} is not empty and
// has no "/" and no leading or trailing ASCII whitespace.
var approvalDecisionSQL = newApprovalDecisionSQL()

type approvalDecisionExprs struct {
	// pathID is the {id} of a decision row, NULL for any other row.
	pathID string
	// approvalID is the stored approval id, or pathID when none is stored.
	approvalID string
	// action is the stored action, or the decision a decision row names
	// when the stored action is the POST default.
	action string
}

func newApprovalDecisionSQL() approvalDecisionExprs {
	const prefix = "/api/v1/approvals/"
	decisions := make([]string, 0, len(approvalDecisionActions))
	for decision := range approvalDecisionActions {
		decisions = append(decisions, decision)
	}
	sort.Strings(decisions)
	var ids, actions []string
	for _, decision := range decisions {
		suffix := "/" + decision
		idLen := fmt.Sprintf("(length(path) - %d)", len(prefix)+len(suffix))
		id := fmt.Sprintf("substr(path, %d, %s)", len(prefix)+1, idLen)
		when := fmt.Sprintf("WHEN substr(path, -%d) = '%s' AND %s > 0 AND instr(%s, '/') = 0 AND trim(%s, ' ' || char(9, 10, 11, 12, 13)) = %s",
			len(suffix), suffix, idLen, id, id, id)
		ids = append(ids, when+" THEN "+id)
		actions = append(actions, when+" THEN '"+string(approvalDecisionActions[decision])+"'")
	}
	decisionRow := fmt.Sprintf("method = 'POST' AND substr(path, 1, %d) = '%s'", len(prefix), prefix)
	pathID := "(CASE WHEN " + decisionRow + " THEN CASE " + strings.Join(ids, " ") + " END END)"
	pathAction := "(CASE WHEN " + decisionRow + " THEN CASE " + strings.Join(actions, " ") + " END END)"
	return approvalDecisionExprs{
		pathID:     pathID,
		approvalID: "(CASE WHEN COALESCE(approval_id, '') = '' THEN COALESCE(" + pathID + ", approval_id) ELSE approval_id END)",
		action:     "(CASE WHEN action = '" + string(AuditActionCreate) + "' THEN COALESCE(" + pathAction + ", action) ELSE action END)",
	}
}

// backfillApprovalDecisions stores the approval id and action that
// approvalDecisionSQL reads back for rows older binaries wrote, so the
// database itself (an export, an older reader) carries them too. It runs once
// per database and is idempotent: an approval id already present and an
// action other than the POST default are never overwritten. The audit DSN
// begins every transaction IMMEDIATE, so a concurrent writer makes it wait
// out busy_timeout instead of failing the read-to-write upgrade at once.
func (s *AuditStore) backfillApprovalDecisions() error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read audit data version: %w", err)
	}
	if version >= auditDataVersion {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin approval decision repair: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Another process may have finished the repair while this one waited.
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read audit data version: %w", err)
	}
	if version >= auditDataVersion {
		return nil
	}
	expr := approvalDecisionSQL
	repair := `UPDATE audit_records SET approval_id = ` + expr.approvalID + `, action = ` + expr.action + `
		WHERE ` + expr.pathID + ` IS NOT NULL AND (COALESCE(approval_id, '') = '' OR action = ?)`
	if _, err := tx.Exec(repair, string(AuditActionCreate)); err != nil {
		return fmt.Errorf("repair approval decisions: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, auditDataVersion)); err != nil {
		return fmt.Errorf("record audit data version: %w", err)
	}
	return tx.Commit()
}

// Record stores an audit record.
func (s *AuditStore) Record(rec *AuditRecord) error {
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}

	// Snapshot the database handle under the store lock, then release it before
	// any I/O. Holding mu across the JSONL append AND the SQLite INSERT made
	// every mutating request serialize behind a single-connection database, and
	// made Close() wait behind them. cleanupWG.Wait() already joins the cleanup
	// goroutine, so the wide lock was not load-bearing.
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()

	// Write to JSONL
	data, marshalErr := json.Marshal(rec)
	if marshalErr != nil {
		log.Printf("audit: json marshal error: %v", marshalErr)
	} else {
		// appendMu is taken BEFORE the file handle is read, and the handle is
		// read inside that critical section. Snapshotting it earlier raced
		// rotation: rotateJSONLIfLarge closes the old handle and opens a new
		// one while holding appendMu, so a writer holding a pre-rotation
		// snapshot would append to a CLOSED file and lose the record. Ordering
		// it this way means rotation either completes first (we see the new
		// handle) or waits for us.
		//
		// The lock is also what makes the append safe at all: an O_APPEND
		// write is only atomic for small records, and audit records carrying
		// details are not reliably small.
		s.appendMu.Lock()
		s.mu.Lock()
		jsonlFile := s.jsonlFile
		jsonlPath := s.jsonlPath
		s.mu.Unlock()

		var writeErr error
		if jsonlFile != nil {
			_, writeErr = jsonlFile.Write(append(data, '\n'))
		} else if jsonlPath != "" {
			// A configured sink can become unavailable after a failed rotation
			// reopen. Treat that as a write failure rather than silently accepting
			// every later record while the audit log has holes. An empty path still
			// means the caller intentionally configured a DB-only store.
			writeErr = fmt.Errorf("audit JSONL sink unavailable")
		}
		s.appendMu.Unlock()

		if writeErr != nil {
			// Counted as well as logged: a full disk would otherwise stop
			// the audit log silently, and a silently truncated audit log
			// is worse than one that errors.
			s.writeFailures.Add(1)
			log.Printf("audit: jsonl write error: %v", writeErr)
		}
	}

	// Write to SQLite. database/sql is safe for concurrent use and already
	// serializes on its single connection.
	if db != nil {
		_, err := db.Exec(`
			INSERT INTO audit_records (
				timestamp, request_id, user_id, role, action, resource, resource_id,
				method, path, status_code, duration_ms, session_id, pane_id, agent_id,
				details, remote_addr, user_agent, approval_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			formatAuditTimestamp(rec.Timestamp),
			rec.RequestID, rec.UserID, string(rec.Role), string(rec.Action),
			rec.Resource, rec.ResourceID, rec.Method, rec.Path,
			rec.StatusCode, rec.Duration, rec.SessionID, rec.PaneID, rec.AgentID,
			rec.Details, rec.RemoteAddr, rec.UserAgent, rec.ApprovalID,
		)
		if err != nil {
			return fmt.Errorf("insert audit record: %w", err)
		}
	}

	// Structured log output
	log.Printf("AUDIT action=%s resource=%s user=%s role=%s status=%d request_id=%s session=%s",
		rec.Action, rec.Resource, rec.UserID, rec.Role, rec.StatusCode, rec.RequestID, rec.SessionID)

	return nil
}

// AuditFilter specifies criteria for querying audit records.
type AuditFilter struct {
	UserID     string
	Action     AuditAction
	Resource   string
	SessionID  string
	RequestID  string
	ApprovalID string
	Since      time.Time
	Until      time.Time
	Limit      int
	Offset     int
}

const (
	defaultAuditQueryLimit = 50
	maxAuditQueryLimit     = 1000
)

// NormalizeAuditQueryPage normalizes limit and offset using AuditStore.Query bounds.
func NormalizeAuditQueryPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = defaultAuditQueryLimit
	} else if limit > maxAuditQueryLimit {
		limit = maxAuditQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// Query retrieves persisted HTTP/WebSocket audit records matching filter,
// ordered newest-first, along with the total unpaginated match count.
func (s *AuditStore) Query(ctx context.Context, filter AuditFilter) ([]AuditRecord, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return []AuditRecord{}, 0, nil
	}

	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db == nil {
		return []AuditRecord{}, 0, nil
	}

	var clauses []string
	var args []any

	if filter.UserID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, filter.UserID)
	}
	// Approval id and action are matched as approvalDecisionSQL reads them
	// back, so decisions older binaries stored without them are found.
	decision := approvalDecisionSQL
	if filter.Action != "" {
		// The read-back action is the stored one or replaces the POST
		// default; the IN keeps idx_audit_action usable.
		clauses = append(clauses, "action IN (?, ?) AND "+decision.action+" = ?")
		args = append(args, string(filter.Action), string(AuditActionCreate), string(filter.Action))
	}
	if filter.Resource != "" {
		clauses = append(clauses, "resource = ?")
		args = append(args, filter.Resource)
	}
	if filter.SessionID != "" {
		clauses = append(clauses, "session_id = ?")
		args = append(args, filter.SessionID)
	}
	if filter.RequestID != "" {
		clauses = append(clauses, "request_id = ?")
		args = append(args, filter.RequestID)
	}
	if filter.ApprovalID != "" {
		clauses = append(clauses, decision.approvalID+" = ?")
		args = append(args, filter.ApprovalID)
	}
	if !filter.Since.IsZero() {
		clauses = append(clauses, "datetime(timestamp) >= datetime(?)")
		args = append(args, formatAuditTimestamp(filter.Since))
	}
	if !filter.Until.IsZero() {
		clauses = append(clauses, "datetime(timestamp) <= datetime(?)")
		args = append(args, formatAuditTimestamp(filter.Until))
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var totalCount int
	countQuery := "SELECT COUNT(*) FROM audit_records" + whereSQL
	if err := db.QueryRowContext(ctx, countQuery, args...).Scan(&totalCount); err != nil {
		return nil, 0, fmt.Errorf("count audit records: %w", err)
	}

	limit, offset := NormalizeAuditQueryPage(filter.Limit, filter.Offset)
	records := []AuditRecord{}
	if totalCount == 0 || offset >= totalCount {
		return records, totalCount, nil
	}

	selectQuery := `
		SELECT
			id, timestamp, request_id, user_id, role, ` + decision.action + `, resource, resource_id,
			method, path, status_code, duration_ms, session_id, pane_id, agent_id,
			details, remote_addr, user_agent, ` + decision.approvalID + `
		FROM audit_records` + whereSQL + `
		ORDER BY datetime(timestamp) DESC, id DESC
		LIMIT ? OFFSET ?`
	queryArgs := make([]any, 0, len(args)+2)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, limit, offset)

	rows, err := db.QueryContext(ctx, selectQuery, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query audit records: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			rec        AuditRecord
			rawTS      string
			roleStr    string
			actionStr  string
			resourceID sql.NullString
			sessionID  sql.NullString
			paneID     sql.NullString
			agentID    sql.NullString
			details    sql.NullString
			userAgent  sql.NullString
			approvalID sql.NullString
		)
		if err := rows.Scan(
			&rec.ID,
			&rawTS,
			&rec.RequestID,
			&rec.UserID,
			&roleStr,
			&actionStr,
			&rec.Resource,
			&resourceID,
			&rec.Method,
			&rec.Path,
			&rec.StatusCode,
			&rec.Duration,
			&sessionID,
			&paneID,
			&agentID,
			&details,
			&rec.RemoteAddr,
			&userAgent,
			&approvalID,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit record: %w", err)
		}
		rec.Timestamp = parseAuditTimestamp(rawTS)
		rec.Role = Role(roleStr)
		rec.Action = AuditAction(actionStr)
		rec.ResourceID = resourceID.String
		rec.SessionID = sessionID.String
		rec.PaneID = paneID.String
		rec.AgentID = agentID.String
		rec.Details = details.String
		rec.UserAgent = userAgent.String
		rec.ApprovalID = approvalID.String
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate audit records: %w", err)
	}

	return records, totalCount, nil
}

// QueryAuditDBFile queries an existing audit SQLite database file without
// creating files, mutating schema, or starting retention goroutines. When
// dbPath does not exist yet, it returns an empty slice and zero matches.
func QueryAuditDBFile(ctx context.Context, dbPath string, filter AuditFilter) ([]AuditRecord, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" {
		return []AuditRecord{}, 0, nil
	}

	info, err := os.Stat(trimmed)
	if err != nil {
		if os.IsNotExist(err) {
			return []AuditRecord{}, 0, nil
		}
		return nil, 0, fmt.Errorf("stat audit db: %w", err)
	}
	if info.IsDir() {
		return nil, 0, fmt.Errorf("audit db path %q is a directory", trimmed)
	}
	if info.Size() == 0 {
		return []AuditRecord{}, 0, nil
	}

	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(
		trimmed,
		"busy_timeout(5000)",
		"query_only(1)",
	))
	if err != nil {
		return nil, 0, fmt.Errorf("open audit db: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	var tableExists int
	if err := db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'audit_records'`).Scan(&tableExists); err != nil {
		if err == sql.ErrNoRows {
			return []AuditRecord{}, 0, nil
		}
		return nil, 0, fmt.Errorf("inspect audit db schema: %w", err)
	}

	tempStore := &AuditStore{db: db}
	return tempStore.Query(ctx, filter)
}

// maxJSONLBytes is the size at which the active audit log is rotated. An
// append-only log is rotated rather than rewritten so appends stay O(1) and no
// concurrent writer can lose a record to a rewrite.
const maxJSONLBytes = 64 << 20 // 64 MiB

// rotatedJSONLSuffix marks files this store rotated, so pruning only ever
// considers its own output and never an unrelated file that happens to sit in
// the audit directory.
const rotatedJSONLSuffix = ".jsonl"

// rotatedSegmentPath names a rotated segment, guaranteeing it does not collide
// with one that already exists.
//
// The timestamp has one-second resolution, so two rotations inside the same
// second would otherwise produce the same name and os.Rename would silently
// OVERWRITE the earlier segment — destroying audit records, which is the one
// thing this subsystem must never do. The suffix loop is safe because rotation
// happens under appendMu+mu, so only one rotation is in flight at a time.
func rotatedSegmentPath(path string, now time.Time) string {
	base := strings.TrimSuffix(path, rotatedJSONLSuffix)
	stamp := now.Format("20060102T150405Z")

	// Bounded. An unbounded search spins forever if Lstat keeps returning a
	// non-NotExist error (a permission problem on the directory, an I/O
	// error) — and it runs while holding both appendMu and mu, so it would
	// wedge every request that records an audit entry, not just rotation.
	candidate := fmt.Sprintf("%s.%s%s", base, stamp, rotatedJSONLSuffix)
	for seq := 1; seq <= rotationNameAttempts; seq++ {
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = fmt.Sprintf("%s.%s-%d%s", base, stamp, seq, rotatedJSONLSuffix)
	}

	// Either the directory is unreadable or a second's worth of names is
	// genuinely taken. Nanosecond precision is collision-free in practice, and
	// an unverifiable name still beats spinning: the worst case is one rename
	// failing loudly rather than the audit log hanging.
	return fmt.Sprintf("%s.%s%s", base, now.Format("20060102T150405.000000000Z"), rotatedJSONLSuffix)
}

// rotationNameAttempts bounds the search for a free rotated-segment name.
const rotationNameAttempts = 100

// cleanupJSONL rotates the active audit log when it grows past maxJSONLBytes
// and deletes previously rotated segments older than the retention window.
func (s *AuditStore) cleanupJSONL() {
	s.mu.Lock()
	path := s.jsonlPath
	s.mu.Unlock()
	if path == "" {
		return
	}

	if err := s.rotateJSONLIfLarge(path); err != nil {
		log.Printf("audit cleanup: rotate jsonl: %v", err)
	}
	s.pruneRotatedJSONL(path)
}

// rotateJSONLIfLarge renames the active log aside and reopens a fresh one.
//
// The rename and the reopen happen under appendMu so no Record can be holding
// the old handle mid-write, and under mu so the handle swap is visible to the
// next Record.
func (s *AuditStore) rotateJSONLIfLarge(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat audit log: %w", err)
	}
	threshold := s.maxBytes
	if threshold <= 0 {
		threshold = maxJSONLBytes
	}
	if info.Size() < threshold {
		return nil
	}

	s.appendMu.Lock()
	defer s.appendMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.jsonlFile == nil {
		return nil // closed underneath us
	}

	rotated := rotatedSegmentPath(path, time.Now().UTC())

	if err := s.jsonlFile.Close(); err != nil {
		log.Printf("audit: close before rotate: %v", err)
	}
	if err := os.Rename(path, rotated); err != nil {
		// Reopen the original so auditing continues even if rotation failed.
		if f, openErr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); openErr == nil {
			s.jsonlFile = f
		} else {
			s.jsonlFile = nil
		}
		return fmt.Errorf("rename audit log: %w", err)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		s.jsonlFile = nil
		return fmt.Errorf("reopen audit log after rotate: %w", err)
	}
	s.jsonlFile = f
	return nil
}

// pruneRotatedJSONL deletes rotated segments older than the retention window.
// It only removes files matching the segment naming this store produces.
func (s *AuditStore) pruneRotatedJSONL(path string) {
	dir := filepath.Dir(path)
	prefix := filepath.Base(strings.TrimSuffix(path, rotatedJSONLSuffix)) + "."

	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("audit cleanup: read audit dir: %v", err)
		return
	}
	cutoff := time.Now().Add(-s.retention)
	active := filepath.Base(path)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == active {
			continue
		}
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, rotatedJSONLSuffix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			log.Printf("audit cleanup: remove rotated segment %s: %v", name, err)
		}
	}
}

// cleanupLoop periodically removes old audit records.
func (s *AuditStore) cleanupLoop(interval time.Duration) {
	defer s.cleanupWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCleanup:
			return
		case <-ticker.C:
			s.cleanup()
		}
	}
}

// cleanup removes audit records older than retention period.
func (s *AuditStore) cleanup() {
	// The JSONL sink has its own retention and must run even when no SQLite
	// database is configured. Returning early on s.db == nil meant audit.jsonl
	// was never rotated or truncated at all, so it grew without bound while
	// audit.db stayed correctly pruned — and because Record's write failure was
	// only logged, the eventual ENOSPC would have stopped the audit log
	// silently.
	s.cleanupJSONL()

	if s.db == nil {
		return
	}

	cutoff := formatAuditTimestamp(time.Now().Add(-s.retention))
	result, err := s.db.Exec("DELETE FROM audit_records WHERE datetime(timestamp) < datetime(?)", cutoff)
	if err != nil {
		log.Printf("audit cleanup error: %v", err)
		return
	}

	affected, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		log.Printf("audit cleanup: rows affected error: %v", rowsErr)
		return
	}
	if affected > 0 {
		log.Printf("audit cleanup: removed %d records older than %s", affected, s.retention)
	}
}

// Close closes the audit store and releases resources.
func (s *AuditStore) Close() error {
	s.stopOnce.Do(func() {
		close(s.stopCleanup)
	})
	s.cleanupWG.Wait()

	// Acquire appendMu before mu (matching Record and rotateJSONLIfLarge lock
	// order) so Close cannot close jsonlFile while a concurrent Record is
	// actively writing to it.
	s.appendMu.Lock()
	defer s.appendMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []error
	if s.jsonlFile != nil {
		if err := s.jsonlFile.Close(); err != nil {
			errs = append(errs, err)
		}
		s.jsonlFile = nil
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil {
			errs = append(errs, err)
		}
		s.db = nil
	}

	if len(errs) > 0 {
		return fmt.Errorf("close audit store: %v", errs)
	}
	return nil
}

// auditContextKey is the context key for audit context.
type auditContextKey struct{}

var ctxKeyAudit = auditContextKey{}

// AuditContext holds audit information collected during request processing.
type AuditContext struct {
	Resource   string
	ResourceID string
	SessionID  string
	PaneID     string
	AgentID    string
	Details    string
	ApprovalID string
	Action     AuditAction
}

// AuditContextFromRequest extracts audit context from request context.
func AuditContextFromRequest(r *http.Request) *AuditContext {
	if ctx, ok := r.Context().Value(ctxKeyAudit).(*AuditContext); ok {
		return ctx
	}
	return nil
}

// SetAuditContext adds audit context to a request.
func SetAuditContext(r *http.Request, ac *AuditContext) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKeyAudit, ac))
}

// SetAuditResource sets the resource being accessed for audit logging.
// Handlers should call this to provide context for the audit record.
func SetAuditResource(r *http.Request, resource, resourceID string) {
	if ac := AuditContextFromRequest(r); ac != nil {
		ac.Resource = resource
		ac.ResourceID = resourceID
	}
}

// SetAuditSession sets session/pane/agent IDs for audit logging.
func SetAuditSession(r *http.Request, sessionID, paneID, agentID string) {
	if ac := AuditContextFromRequest(r); ac != nil {
		ac.SessionID = sessionID
		ac.PaneID = paneID
		ac.AgentID = agentID
	}
}

// SetAuditDetails sets additional details for audit logging.
func SetAuditDetails(r *http.Request, details string) {
	if ac := AuditContextFromRequest(r); ac != nil {
		ac.Details = details
	}
}

// SetAuditApproval sets the approval the request acted on, so the record is
// found by GET /api/v1/audit?approval_id= and `ntm audit http --approval-id`.
// Routes that carry the approval as /approvals/{id}/... get it from
// enrichAuditFromRoute; handlers whose approval is not in the route (request,
// force-release) must call this.
func SetAuditApproval(r *http.Request, approvalID string) {
	if ac := AuditContextFromRequest(r); ac != nil {
		ac.ApprovalID = approvalID
	}
}

// SetAuditAction sets the audit action type.
func SetAuditAction(r *http.Request, action AuditAction) {
	if ac := AuditContextFromRequest(r); ac != nil {
		ac.Action = action
	}
}

// isMutatingMethod returns true if the HTTP method modifies state.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// inferAction infers the audit action from HTTP method.
func inferAction(method string) AuditAction {
	switch method {
	case http.MethodPost:
		return AuditActionCreate
	case http.MethodPut, http.MethodPatch:
		return AuditActionUpdate
	case http.MethodDelete:
		return AuditActionDelete
	default:
		return AuditActionExecute
	}
}

// inferResource infers the resource name from URL path.
func inferResource(path string) string {
	// Extract resource from /api/v1/{resource}/...
	parts := splitPath(path)
	if len(parts) >= 3 && parts[0] == "api" && parts[1] == "v1" {
		return parts[2]
	}
	if len(parts) >= 2 && parts[0] == "api" {
		return parts[1]
	}
	return "unknown"
}

// splitPath splits a URL path into segments.
func splitPath(path string) []string {
	rawParts := strings.Split(path, "/")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// AuditMiddleware creates middleware that records audit trail for mutating requests.
func (s *Server) AuditMiddleware(store *AuditStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only audit mutating methods
			if !isMutatingMethod(r.Method) {
				next.ServeHTTP(w, r)
				return
			}

			start := time.Now()
			cfg := s.requestRedactionConfig(r)

			// Initialize audit context. Action stays unset until the
			// request finishes so the route can name it (approve, deny)
			// when the handler did not; the method is only the fallback.
			ac := &AuditContext{
				Resource: inferResource(r.URL.Path),
			}
			r = SetAuditContext(r, ac)

			// Wrap response writer to capture status code
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)

			// Process request
			next.ServeHTTP(ww, r)

			// Record audit entry
			duration := time.Since(start).Milliseconds()
			reqID := requestIDFromContext(r.Context())

			// Get RBAC context
			rc := RoleFromContext(r.Context())
			userID := "anonymous"
			role := RoleViewer
			if rc != nil {
				userID = rc.UserID
				role = rc.Role
			}

			// Fill anything the handler did not set from the routed URL
			// params. Handler-set values always win.
			enrichAuditFromRoute(ac, r)

			// Use context values if set by handler
			resource := ac.Resource
			action := ac.Action
			if action == "" {
				action = inferAction(r.Method)
			}

			rec := &AuditRecord{
				Timestamp:  start,
				RequestID:  reqID,
				UserID:     redactRequestDiagnostic(userID, cfg),
				Role:       role,
				Action:     action,
				Resource:   redactRequestDiagnostic(resource, cfg),
				ResourceID: redactRequestDiagnostic(ac.ResourceID, cfg),
				Method:     redactRequestDiagnostic(r.Method, cfg),
				Path:       redactRequestDiagnostic(r.URL.Path, cfg),
				StatusCode: ww.Status(),
				Duration:   duration,
				SessionID:  redactRequestDiagnostic(ac.SessionID, cfg),
				PaneID:     redactRequestDiagnostic(ac.PaneID, cfg),
				AgentID:    redactRequestDiagnostic(ac.AgentID, cfg),
				Details:    redactRequestDiagnostic(ac.Details, cfg),
				RemoteAddr: redactRequestDiagnostic(r.RemoteAddr, cfg),
				UserAgent:  redactRequestDiagnostic(r.UserAgent(), cfg),
				ApprovalID: redactRequestDiagnostic(ac.ApprovalID, cfg),
			}

			if err := store.Record(rec); err != nil {
				log.Printf("audit record error: %v request_id=%s", err, reqID)
			}
		})
	}
}

// enrichAuditFromRoute fills empty audit fields from the chi route params that
// the request actually matched. Values a handler set explicitly always win.
//
// The middleware's contract used to be that handlers "dutifully call
// SetAuditResource/SetAuditSession/SetAuditAction" — but exactly one handler in
// the tree ever did. Every other audit record (rollback, checkpoint restore,
// agent spawn, pane input, approval approve/deny) was written with empty
// resource_id, session_id, pane_id and agent_id, so an operator investigating a
// destructive action and filtering by session got ZERO rows and had to
// string-match the unindexed path instead.
//
// Deriving from the route is strictly better than adding ~30 handler calls: it
// covers routes that do not exist yet and cannot rot when a handler is added.
// It runs AFTER next.ServeHTTP because chi populates the RouteContext during
// routing, and the same *chi.Context is carried in the request context.
func enrichAuditFromRoute(ac *AuditContext, r *http.Request) {
	if ac == nil {
		return
	}
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return
	}

	param := func(names ...string) string {
		for _, name := range names {
			if v := strings.TrimSpace(rctx.URLParam(name)); v != "" {
				return v
			}
		}
		return ""
	}

	if ac.SessionID == "" {
		// Checkpoint routes name it sessionName; session routes use sessionId.
		ac.SessionID = param("sessionName", "sessionId")
	}
	if ac.PaneID == "" {
		if decoded, err := paneSelectorURLParam(r); err == nil && strings.TrimSpace(decoded) != "" {
			ac.PaneID = strings.TrimSpace(decoded)
		} else {
			ac.PaneID = param("paneIdx")
		}
	}
	if ac.ResourceID == "" {
		// The subject of the request. Prefer the most specific id the route
		// carries, then fall back to the generic {id} that most collections use.
		ac.ResourceID = param("checkpointId", "depId", "provider", "id")
		// A session-scoped route with no more specific id is about the session.
		if ac.ResourceID == "" {
			ac.ResourceID = ac.SessionID
		}
	}
	// An approve or deny names its approval in the route. Deriving it here
	// also records attempts refused before the handler ran, such as an RBAC
	// denial, under that approval_id.
	if ac.ApprovalID == "" && strings.HasPrefix(rctx.RoutePattern(), "/api/v1/approvals/{id}/") {
		ac.ApprovalID = param("id")
	}
	// A decision is not a create. Without this every approve and deny was
	// recorded as the POST default, so GET /api/v1/audit?action=approve|deny
	// and `ntm audit http --action` never found one (bd-vl313). Keyed on the
	// matched route like the approval id, so refused attempts carry it too.
	if ac.Action == "" {
		if decision, ok := strings.CutPrefix(rctx.RoutePattern(), "/api/v1/approvals/{id}/"); ok {
			if action, known := approvalDecisionActions[decision]; known {
				ac.Action = action
			}
		}
	}
}
