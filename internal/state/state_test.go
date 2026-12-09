package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

// testFreshMemoryStore creates a fresh in-memory SQLite store and runs all migrations.
func testFreshMemoryStore(t *testing.T) *Store {
	t.Helper()

	// Use in-memory SQLite for tests - no WAL mode needed
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.MemoryDSN("foreign_keys(1)"))
	if err != nil {
		t.Fatalf("Open in-memory db error: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})

	store := &Store{db: db, path: ":memory:"}

	if err := store.Migrate(); err != nil {
		t.Fatalf("Migrate() error: %v", err)
	}

	return store
}

// testStore creates a single-connection test store seeded from the cached migrated schema image.
func testStore(t *testing.T) *Store {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(dbPath, migratedFileDBBytes(t), 0o600); err != nil {
		t.Fatalf("write seeded db: %v", err)
	}
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(dbPath, "foreign_keys(1)", "synchronous(OFF)", "temp_store(MEMORY)"))
	if err != nil {
		t.Fatalf("Open seeded db error: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})

	return &Store{db: db, path: dbPath}
}

func TestOpenMemoryStore(t *testing.T) {
	t.Parallel()

	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})

	if err := store.Migrate(); err != nil {
		t.Fatalf("Migrate() error: %v", err)
	}

	if store.Path() != ":memory:" {
		t.Fatalf("Path() = %q, want %q", store.Path(), ":memory:")
	}
}

// ======================
// Schema Types Tests
// ======================

func TestSessionStatusConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status SessionStatus
		want   string
	}{
		{SessionActive, "active"},
		{SessionPaused, "paused"},
		{SessionTerminated, "terminated"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.want {
			t.Errorf("SessionStatus %v = %q, want %q", tt.status, string(tt.status), tt.want)
		}
	}
}

func TestAgentStatusConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status AgentStatus
		want   string
	}{
		{AgentIdle, "idle"},
		{AgentWorking, "working"},
		{AgentError, "error"},
		{AgentCrashed, "crashed"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.want {
			t.Errorf("AgentStatus %v = %q, want %q", tt.status, string(tt.status), tt.want)
		}
	}
}

func TestAgentTypeConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agentType AgentType
		want      string
	}{
		{AgentTypeClaude, "cc"},
		{AgentTypeCodex, "cod"},
		{AgentTypeGemini, "gmi"},
	}

	for _, tt := range tests {
		if string(tt.agentType) != tt.want {
			t.Errorf("AgentType %v = %q, want %q", tt.agentType, string(tt.agentType), tt.want)
		}
	}
}

func TestTaskStatusConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status TaskStatus
		want   string
	}{
		{TaskPending, "pending"},
		{TaskAssigned, "assigned"},
		{TaskWorking, "working"},
		{TaskCompleted, "completed"},
		{TaskFailed, "failed"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.want {
			t.Errorf("TaskStatus %v = %q, want %q", tt.status, string(tt.status), tt.want)
		}
	}
}

func TestTaskResultConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		result TaskResult
		want   string
	}{
		{TaskResultSuccess, "success"},
		{TaskResultFailure, "failure"},
		{TaskResultPartial, "partial"},
	}

	for _, tt := range tests {
		if string(tt.result) != tt.want {
			t.Errorf("TaskResult %v = %q, want %q", tt.result, string(tt.result), tt.want)
		}
	}
}

func TestApprovalStatusConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status ApprovalStatus
		want   string
	}{
		{ApprovalPending, "pending"},
		{ApprovalApproved, "approved"},
		{ApprovalDenied, "denied"},
		{ApprovalExpired, "expired"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.want {
			t.Errorf("ApprovalStatus %v = %q, want %q", tt.status, string(tt.status), tt.want)
		}
	}
}

// ======================
// Store Basic Tests
// ======================

func TestOpenDefault(t *testing.T) {
	t.Setenv("NTM_STATE_DIR", "")
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("XDG_CONFIG_HOME", "")
	// bd-ev740: clear ambient NTM_CONFIG so DefaultPath does not route the
	// state DB into a hostile or non-writable path that an outer
	// CI/agent shell may have exported (e.g. /nonexistent/config.toml).
	t.Setenv("NTM_CONFIG", "")

	store, err := Open("")
	if err != nil {
		t.Fatalf("Open(\"\") error: %v", err)
	}
	defer store.Close()

	wantPath := filepath.Join(tmpDir, ".config", "ntm", "state.db")
	if store.Path() != wantPath {
		t.Errorf("Path() = %q, want %q", store.Path(), wantPath)
	}
}

func TestOpenDefaultRespectsXDGConfigHome(t *testing.T) {
	t.Setenv("NTM_STATE_DIR", "")
	tmpDir := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmpDir, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "xdg-config"))
	// bd-ev740: clear ambient NTM_CONFIG; otherwise the state path resolver
	// honors NTM_CONFIG ahead of XDG_CONFIG_HOME and the test's XDG path
	// expectation breaks.
	t.Setenv("NTM_CONFIG", "")

	store, err := Open("")
	if err != nil {
		t.Fatalf("Open(\"\") error: %v", err)
	}
	defer store.Close()

	wantPath := filepath.Join(tmpDir, "xdg-config", "ntm", "state.db")
	if store.Path() != wantPath {
		t.Errorf("Path() = %q, want %q", store.Path(), wantPath)
	}
}

func TestOpenDefaultRespectsNTMConfigPath(t *testing.T) {
	t.Setenv("NTM_STATE_DIR", "")
	tmpDir := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmpDir, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "xdg-config"))
	t.Setenv("NTM_CONFIG", filepath.Join(tmpDir, "custom-root", "custom.toml"))

	store, err := Open("")
	if err != nil {
		t.Fatalf("Open(\"\") error: %v", err)
	}
	defer store.Close()

	wantPath := filepath.Join(tmpDir, "custom-root", "state.db")
	if store.Path() != wantPath {
		t.Errorf("Path() = %q, want %q", store.Path(), wantPath)
	}
}

func TestOpenCustomPath(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	customPath := filepath.Join(tmpDir, "custom", "db.sqlite")

	store, err := Open(customPath)
	if err != nil {
		t.Fatalf("Open(%q) error: %v", customPath, err)
	}
	defer store.Close()

	if store.Path() != customPath {
		t.Errorf("Path() = %q, want %q", store.Path(), customPath)
	}

	// Verify file was created
	if _, err := os.Stat(customPath); os.IsNotExist(err) {
		t.Errorf("Database file was not created at %q", customPath)
	}
}

func TestMigrate(t *testing.T) {
	t.Parallel()
	store := testFreshMemoryStore(t)

	// First, let's see what tables actually exist
	rows, err := store.db.Query("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatalf("Query sqlite_master error: %v", err)
	}
	defer rows.Close()

	var existingTables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("Scan error: %v", err)
		}
		existingTables = append(existingTables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err() error: %v", err)
	}
	t.Logf("Existing tables: %v", existingTables)

	// Verify tables exist by trying to query them
	tables := []string{"sessions", "agents", "tasks", "reservations", "approvals", "context_packs", "tool_health", "event_log", "ensemble_sessions", "mode_assignments", "_migrations"}
	for _, table := range tables {
		r, err := store.db.Query("SELECT 1 FROM " + table + " LIMIT 1")
		if err != nil {
			t.Errorf("Table %q should exist after migration: %v", table, err)
		} else {
			r.Close()
		}
	}
}

func TestTransaction(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	// Create a session within a transaction
	sess := &Session{
		ID:          "tx-sess-1",
		Name:        "tx-session",
		ProjectPath: "/test/project",
		CreatedAt:   time.Now(),
		Status:      SessionActive,
	}

	err := store.Transaction(func(tx *Tx) error {
		_, err := tx.tx.Exec(`
			INSERT INTO sessions (id, name, project_path, created_at, status)
			VALUES (?, ?, ?, ?, ?)`,
			sess.ID, sess.Name, sess.ProjectPath, sess.CreatedAt, sess.Status,
		)
		return err
	})
	if err != nil {
		t.Fatalf("Transaction error: %v", err)
	}

	// Verify session was created
	got, err := store.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession error: %v", err)
	}
	if got == nil || got.ID != sess.ID {
		t.Errorf("Session not found after transaction")
	}
}

func TestTransactionRollback(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID:          "tx-rollback-1",
		Name:        "rollback-session",
		ProjectPath: "/test/rollback",
		CreatedAt:   time.Now(),
		Status:      SessionActive,
	}

	// Transaction that returns an error should rollback
	err := store.Transaction(func(tx *Tx) error {
		_, err := tx.tx.Exec(`
			INSERT INTO sessions (id, name, project_path, created_at, status)
			VALUES (?, ?, ?, ?, ?)`,
			sess.ID, sess.Name, sess.ProjectPath, sess.CreatedAt, sess.Status,
		)
		if err != nil {
			return err
		}
		// Return error to trigger rollback
		return sql.ErrNoRows // Using this as a test error
	})
	if err == nil {
		t.Fatal("Transaction should have returned error")
	}

	// Verify session was NOT created
	got, _ := store.GetSession(sess.ID)
	if got != nil {
		t.Errorf("Session should not exist after rollback")
	}
}

func TestTransactionRollbackOnPanic(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID:          "tx-panic-1",
		Name:        "panic-session",
		ProjectPath: "/test/panic",
		CreatedAt:   time.Now(),
		Status:      SessionActive,
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("Transaction should re-panic")
		}

		got, err := store.GetSession(sess.ID)
		if err != nil {
			t.Fatalf("GetSession error after panic: %v", err)
		}
		if got != nil {
			t.Fatalf("session should not exist after panic rollback")
		}

		if err := store.CreateSession(&Session{
			ID:          "tx-after-panic",
			Name:        "after-panic",
			ProjectPath: "/test/after-panic",
			CreatedAt:   time.Now(),
			Status:      SessionActive,
		}); err != nil {
			t.Fatalf("store should remain usable after panic rollback: %v", err)
		}
	}()

	_ = store.Transaction(func(tx *Tx) error {
		if _, err := tx.tx.Exec(`
			INSERT INTO sessions (id, name, project_path, created_at, status)
			VALUES (?, ?, ?, ?, ?)`,
			sess.ID, sess.Name, sess.ProjectPath, sess.CreatedAt, sess.Status,
		); err != nil {
			return err
		}
		panic("boom")
	})
}

// ======================
// Session Operations Tests
// ======================

func TestSessionCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID:               "sess-1",
		Name:             "test-session",
		ProjectPath:      "/test/project",
		CreatedAt:        time.Now().UTC().Round(time.Second),
		Status:           SessionActive,
		ConfigSnapshot:   `{"agents": 2}`,
		CoordinatorAgent: "GreenLake",
	}

	// Create
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Read
	got, err := store.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession error: %v", err)
	}
	if got == nil {
		t.Fatal("GetSession returned nil")
	}
	if got.Name != sess.Name || got.Status != sess.Status {
		t.Errorf("GetSession = %+v, want name=%q status=%v", got, sess.Name, sess.Status)
	}

	// Update
	sess.Status = SessionPaused
	sess.ConfigSnapshot = `{"agents": 3}`
	if err := store.UpdateSession(sess); err != nil {
		t.Fatalf("UpdateSession error: %v", err)
	}

	got, _ = store.GetSession(sess.ID)
	if got.Status != SessionPaused {
		t.Errorf("After update, Status = %v, want %v", got.Status, SessionPaused)
	}

	// Delete
	if err := store.DeleteSession(sess.ID); err != nil {
		t.Fatalf("DeleteSession error: %v", err)
	}

	got, _ = store.GetSession(sess.ID)
	if got != nil {
		t.Error("Session should be nil after delete")
	}
}

func TestGetSessionNotFound(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	got, err := store.GetSession("nonexistent")
	if err != nil {
		t.Fatalf("GetSession error: %v", err)
	}
	if got != nil {
		t.Errorf("GetSession(nonexistent) = %v, want nil", got)
	}
}

func TestListSessions(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	// Create test sessions
	sessions := []*Session{
		{ID: "list-1", Name: "session-1", ProjectPath: "/p1", CreatedAt: time.Now(), Status: SessionActive},
		{ID: "list-2", Name: "session-2", ProjectPath: "/p2", CreatedAt: time.Now(), Status: SessionPaused},
		{ID: "list-3", Name: "session-3", ProjectPath: "/p3", CreatedAt: time.Now(), Status: SessionActive},
	}
	for _, s := range sessions {
		if err := store.CreateSession(s); err != nil {
			t.Fatalf("CreateSession error: %v", err)
		}
	}

	// List all
	all, err := store.ListSessions("")
	if err != nil {
		t.Fatalf("ListSessions(\"\") error: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ListSessions(\"\") returned %d sessions, want 3", len(all))
	}

	// List by status
	active, err := store.ListSessions("active")
	if err != nil {
		t.Fatalf("ListSessions(active) error: %v", err)
	}
	if len(active) != 2 {
		t.Errorf("ListSessions(active) returned %d sessions, want 2", len(active))
	}

	paused, err := store.ListSessions("paused")
	if err != nil {
		t.Fatalf("ListSessions(paused) error: %v", err)
	}
	if len(paused) != 1 {
		t.Errorf("ListSessions(paused) returned %d sessions, want 1", len(paused))
	}
}

func TestUpdateSessionNotFound(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID:          "nonexistent",
		Name:        "ghost",
		ProjectPath: "/ghost",
		Status:      SessionActive,
	}

	err := store.UpdateSession(sess)
	if err == nil {
		t.Error("UpdateSession should error for nonexistent session")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("Error should mention 'not found': %v", err)
	}
}

func TestDeleteSessionNotFound(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	err := store.DeleteSession("nonexistent")
	if err == nil {
		t.Error("DeleteSession should error for nonexistent session")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("Error should mention 'not found': %v", err)
	}
}

// ======================
// Agent Operations Tests
// ======================

func TestAgentCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	// Create session first (foreign key)
	sess := &Session{
		ID: "agent-sess", Name: "agent-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	now := time.Now().UTC().Round(time.Second)
	agent := &Agent{
		ID:              "agent-1",
		SessionID:       sess.ID,
		Name:            "BlueTiger",
		Type:            AgentTypeClaude,
		Model:           "claude-4",
		TmuxPaneID:      "%0",
		LastSeen:        &now,
		Status:          AgentIdle,
		CurrentTaskID:   "task-1",
		PerformanceData: `{"tokens": 1000}`,
	}

	// Create
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	// Read by ID
	got, err := store.GetAgent(agent.ID)
	if err != nil {
		t.Fatalf("GetAgent error: %v", err)
	}
	if got == nil || got.Name != agent.Name {
		t.Errorf("GetAgent = %+v, want name=%q", got, agent.Name)
	}

	// Read by name
	got, err = store.GetAgentByName(sess.ID, "BlueTiger")
	if err != nil {
		t.Fatalf("GetAgentByName error: %v", err)
	}
	if got == nil || got.ID != agent.ID {
		t.Errorf("GetAgentByName = %+v, want id=%q", got, agent.ID)
	}

	// Update
	agent.Status = AgentWorking
	if err := store.UpdateAgent(agent); err != nil {
		t.Fatalf("UpdateAgent error: %v", err)
	}

	got, _ = store.GetAgent(agent.ID)
	if got.Status != AgentWorking {
		t.Errorf("After update, Status = %v, want %v", got.Status, AgentWorking)
	}
}

func TestListAgents(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "list-agent-sess", Name: "list-agents", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	agents := []*Agent{
		{ID: "la-1", SessionID: sess.ID, Name: "Alpha", Type: AgentTypeClaude, Status: AgentIdle},
		{ID: "la-2", SessionID: sess.ID, Name: "Beta", Type: AgentTypeCodex, Status: AgentWorking},
	}
	for _, a := range agents {
		if err := store.CreateAgent(a); err != nil {
			t.Fatalf("CreateAgent error: %v", err)
		}
	}

	list, err := store.ListAgents(sess.ID)
	if err != nil {
		t.Fatalf("ListAgents error: %v", err)
	}
	if len(list) != 2 {
		t.Errorf("ListAgents returned %d agents, want 2", len(list))
	}
}

// ======================
// Task Operations Tests
// ======================

func TestTaskCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "task-sess", Name: "task-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Create agent for FK reference (agent_id can be NULL, but empty string fails FK check)
	agent := &Agent{
		ID: "task-agent", SessionID: sess.ID, Name: "TaskAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	task := &Task{
		ID:            "task-1",
		SessionID:     sess.ID,
		AgentID:       agent.ID,
		BeadID:        "bead-123",
		CorrelationID: "corr-456",
		Status:        TaskPending,
		CreatedAt:     time.Now().UTC().Round(time.Second),
	}

	// Create
	if err := store.CreateTask(task); err != nil {
		t.Fatalf("CreateTask error: %v", err)
	}

	// Read by ID
	got, err := store.GetTask(task.ID)
	if err != nil {
		t.Fatalf("GetTask error: %v", err)
	}
	if got == nil || got.BeadID != task.BeadID {
		t.Errorf("GetTask = %+v, want bead_id=%q", got, task.BeadID)
	}

	// Read by correlation ID
	got, err = store.GetTaskByCorrelation(task.CorrelationID)
	if err != nil {
		t.Fatalf("GetTaskByCorrelation error: %v", err)
	}
	if got == nil || got.ID != task.ID {
		t.Errorf("GetTaskByCorrelation = %+v, want id=%q", got, task.ID)
	}

	// Update
	now := time.Now()
	task.Status = TaskCompleted
	task.CompletedAt = &now
	result := TaskResultSuccess
	task.Result = &result
	if err := store.UpdateTask(task); err != nil {
		t.Fatalf("UpdateTask error: %v", err)
	}

	got, _ = store.GetTask(task.ID)
	if got.Status != TaskCompleted {
		t.Errorf("After update, Status = %v, want %v", got.Status, TaskCompleted)
	}
}

func TestListTasks(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "list-task-sess", Name: "list-tasks", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Create agent for FK reference
	agent := &Agent{
		ID: "list-task-agent", SessionID: sess.ID, Name: "ListTaskAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	tasks := []*Task{
		{ID: "lt-1", SessionID: sess.ID, AgentID: agent.ID, Status: TaskPending, CreatedAt: time.Now()},
		{ID: "lt-2", SessionID: sess.ID, AgentID: agent.ID, Status: TaskCompleted, CreatedAt: time.Now()},
		{ID: "lt-3", SessionID: sess.ID, AgentID: agent.ID, Status: TaskPending, CreatedAt: time.Now()},
	}
	for _, task := range tasks {
		if err := store.CreateTask(task); err != nil {
			t.Fatalf("CreateTask error: %v", err)
		}
	}

	// List all
	all, err := store.ListTasks(sess.ID, "")
	if err != nil {
		t.Fatalf("ListTasks(\"\") error: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ListTasks(\"\") returned %d tasks, want 3", len(all))
	}

	// List by status
	pending, err := store.ListTasks(sess.ID, "pending")
	if err != nil {
		t.Fatalf("ListTasks(pending) error: %v", err)
	}
	if len(pending) != 2 {
		t.Errorf("ListTasks(pending) returned %d tasks, want 2", len(pending))
	}
}

// ======================
// Reservation Operations Tests
// ======================

func TestReservationCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "res-sess", Name: "res-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	agent := &Agent{
		ID: "res-agent", SessionID: sess.ID, Name: "ResAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	res := &Reservation{
		SessionID:   sess.ID,
		AgentID:     agent.ID,
		PathPattern: "internal/**/*.go",
		Exclusive:   true,
		Reason:      "refactoring",
		ExpiresAt:   time.Now().Add(time.Hour),
	}

	// Create
	if err := store.CreateReservation(res); err != nil {
		t.Fatalf("CreateReservation error: %v", err)
	}
	if res.ID == 0 {
		t.Error("Reservation ID should be set after create")
	}

	// Read
	got, err := store.GetReservation(res.ID)
	if err != nil {
		t.Fatalf("GetReservation error: %v", err)
	}
	if got == nil || got.PathPattern != res.PathPattern {
		t.Errorf("GetReservation = %+v, want path_pattern=%q", got, res.PathPattern)
	}

	// Update (release)
	now := time.Now()
	res.ReleasedAt = &now
	if err := store.UpdateReservation(res); err != nil {
		t.Fatalf("UpdateReservation error: %v", err)
	}

	got, _ = store.GetReservation(res.ID)
	if got.ReleasedAt == nil {
		t.Error("ReleasedAt should be set after update")
	}
}

func TestListReservations(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "list-res-sess", Name: "list-res", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	agent := &Agent{
		ID: "list-res-agent", SessionID: sess.ID, Name: "ListResAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	// Create reservations: one active, one expired, one released
	now := time.Now()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	// Active reservation (future expiry, not released)
	activeRes := &Reservation{SessionID: sess.ID, AgentID: agent.ID, PathPattern: "active/*", Exclusive: true, ExpiresAt: future}
	if err := store.CreateReservation(activeRes); err != nil {
		t.Fatalf("CreateReservation (active) error: %v", err)
	}

	// Expired reservation (past expiry, not released)
	expiredRes := &Reservation{SessionID: sess.ID, AgentID: agent.ID, PathPattern: "expired/*", Exclusive: true, ExpiresAt: past}
	if err := store.CreateReservation(expiredRes); err != nil {
		t.Fatalf("CreateReservation (expired) error: %v", err)
	}

	// Released reservation (future expiry, but released)
	releasedRes := &Reservation{SessionID: sess.ID, AgentID: agent.ID, PathPattern: "released/*", Exclusive: true, ExpiresAt: future}
	if err := store.CreateReservation(releasedRes); err != nil {
		t.Fatalf("CreateReservation (released) error: %v", err)
	}
	releasedRes.ReleasedAt = &now
	if err := store.UpdateReservation(releasedRes); err != nil {
		t.Fatalf("UpdateReservation error: %v", err)
	}

	// List all
	all, err := store.ListReservations(sess.ID, false)
	if err != nil {
		t.Fatalf("ListReservations(all) error: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ListReservations(all) returned %d, want 3", len(all))
	}

	// List active only
	active, err := store.ListReservations(sess.ID, true)
	if err != nil {
		t.Fatalf("ListReservations(active) error: %v", err)
	}
	if len(active) != 1 {
		t.Errorf("ListReservations(active) returned %d, want 1", len(active))
	}
}

func TestFindConflicts(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "conflict-sess", Name: "conflict-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	agent := &Agent{
		ID: "conflict-agent", SessionID: sess.ID, Name: "ConflictAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	// Create exclusive reservation
	res := &Reservation{
		SessionID:   sess.ID,
		AgentID:     agent.ID,
		PathPattern: "internal/*",
		Exclusive:   true,
		ExpiresAt:   time.Now().Add(time.Hour),
	}
	if err := store.CreateReservation(res); err != nil {
		t.Fatalf("CreateReservation error: %v", err)
	}

	// Check for conflicts
	conflicts, err := store.FindConflicts(sess.ID, "internal/cli/main.go")
	if err != nil {
		t.Fatalf("FindConflicts error: %v", err)
	}
	if len(conflicts) != 1 {
		t.Errorf("FindConflicts returned %d conflicts, want 1", len(conflicts))
	}

	// Non-conflicting path
	noConflicts, err := store.FindConflicts(sess.ID, "cmd/main.go")
	if err != nil {
		t.Fatalf("FindConflicts error: %v", err)
	}
	if len(noConflicts) != 0 {
		t.Errorf("FindConflicts for non-matching path returned %d, want 0", len(noConflicts))
	}
}

// ======================
// Approval Operations Tests
// ======================

func TestApprovalCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	appr := &Approval{
		ID:          "appr-1",
		Action:      "git push --force",
		Resource:    "origin/main",
		Reason:      "rebase cleanup",
		RequestedBy: "BlueTiger",
		RequiresSLB: true,
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(time.Hour),
		Status:      ApprovalPending,
	}

	// Create
	if err := store.CreateApproval(appr); err != nil {
		t.Fatalf("CreateApproval error: %v", err)
	}

	// Read
	got, err := store.GetApproval(appr.ID)
	if err != nil {
		t.Fatalf("GetApproval error: %v", err)
	}
	if got == nil || got.Action != appr.Action {
		t.Errorf("GetApproval = %+v, want action=%q", got, appr.Action)
	}

	// Update (approve)
	appr.Status = ApprovalApproved
	appr.ApprovedBy = "human"
	now := time.Now()
	appr.ApprovedAt = &now
	if err := store.UpdateApproval(appr); err != nil {
		t.Fatalf("UpdateApproval error: %v", err)
	}

	got, _ = store.GetApproval(appr.ID)
	if got.Status != ApprovalApproved {
		t.Errorf("After update, Status = %v, want %v", got.Status, ApprovalApproved)
	}
}

func TestListPendingApprovals(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	now := time.Now().UTC()
	approvals := []*Approval{
		{ID: "pa-1", Action: "action1", Resource: "r1", RequestedBy: "a1", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Status: ApprovalPending},
		{ID: "pa-2", Action: "action2", Resource: "r2", RequestedBy: "a2", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Status: ApprovalApproved},
		{ID: "pa-3", Action: "action3", Resource: "r3", RequestedBy: "a3", CreatedAt: now, ExpiresAt: now.Add(-time.Hour), Status: ApprovalPending}, // expired
	}
	for _, a := range approvals {
		if err := store.CreateApproval(a); err != nil {
			t.Fatalf("CreateApproval error: %v", err)
		}
	}

	pending, err := store.ListPendingApprovals()
	if err != nil {
		t.Fatalf("ListPendingApprovals error: %v", err)
	}
	if len(pending) != 1 {
		t.Errorf("ListPendingApprovals returned %d, want 1", len(pending))
	}
}

// ======================
// Tool Health Operations Tests
// ======================

func TestToolHealthUpsert(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	now := time.Now()
	th := &ToolHealth{
		Tool:         "cass",
		Version:      "1.0.0",
		Capabilities: `["search", "index"]`,
		LastOK:       &now,
	}

	// Insert
	if err := store.UpsertToolHealth(th); err != nil {
		t.Fatalf("UpsertToolHealth (insert) error: %v", err)
	}

	got, err := store.GetToolHealth("cass")
	if err != nil {
		t.Fatalf("GetToolHealth error: %v", err)
	}
	if got == nil || got.Version != "1.0.0" {
		t.Errorf("GetToolHealth = %+v, want version=1.0.0", got)
	}

	// Update
	th.Version = "2.0.0"
	th.LastError = "connection timeout"
	if err := store.UpsertToolHealth(th); err != nil {
		t.Fatalf("UpsertToolHealth (update) error: %v", err)
	}

	got, _ = store.GetToolHealth("cass")
	if got.Version != "2.0.0" || got.LastError != "connection timeout" {
		t.Errorf("After upsert, got %+v, want version=2.0.0", got)
	}
}

func TestListToolHealth(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	tools := []*ToolHealth{
		{Tool: "bv", Version: "1.0.0"},
		{Tool: "cm", Version: "0.5.0"},
		{Tool: "ubs", Version: "2.0.0"},
	}
	for _, th := range tools {
		if err := store.UpsertToolHealth(th); err != nil {
			t.Fatalf("UpsertToolHealth error: %v", err)
		}
	}

	list, err := store.ListToolHealth()
	if err != nil {
		t.Fatalf("ListToolHealth error: %v", err)
	}
	if len(list) != 3 {
		t.Errorf("ListToolHealth returned %d, want 3", len(list))
	}
}

// ======================
// Context Pack Operations Tests
// ======================

func TestContextPackCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	cp := &ContextPack{
		ID:             "cp-1",
		BeadID:         "bead-123",
		AgentType:      AgentTypeClaude,
		RepoRev:        "abc123",
		CorrelationID:  "corr-1",
		CreatedAt:      time.Now(),
		TokenCount:     5000,
		RenderedPrompt: "Please implement...",
	}

	// Create
	if err := store.CreateContextPack(cp); err != nil {
		t.Fatalf("CreateContextPack error: %v", err)
	}

	// Read
	got, err := store.GetContextPack(cp.ID)
	if err != nil {
		t.Fatalf("GetContextPack error: %v", err)
	}
	if got == nil || got.TokenCount != 5000 {
		t.Errorf("GetContextPack = %+v, want token_count=5000", got)
	}
}

// ======================
// Event Log Operations Tests
// ======================

func TestEventLogCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "event-sess", Name: "event-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	entry := &EventLogEntry{
		SessionID:     sess.ID,
		EventType:     "task_assigned",
		EventData:     `{"task_id": "t1", "agent_id": "a1"}`,
		CorrelationID: "corr-1",
	}

	// Log event
	if err := store.LogEvent(entry); err != nil {
		t.Fatalf("LogEvent error: %v", err)
	}
	if entry.ID == 0 {
		t.Error("Event ID should be set after log")
	}

	// List events
	events, err := store.ListEvents(sess.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents error: %v", err)
	}
	if len(events) != 1 {
		t.Errorf("ListEvents returned %d events, want 1", len(events))
	}
}

func TestReplayEvents(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "replay-sess", Name: "replay-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Log multiple events
	for i := 0; i < 5; i++ {
		entry := &EventLogEntry{
			SessionID: sess.ID,
			EventType: "test_event",
			EventData: `{"seq": ` + string(rune('0'+i)) + `}`,
		}
		if err := store.LogEvent(entry); err != nil {
			t.Fatalf("LogEvent error: %v", err)
		}
	}

	// Replay from ID 2 (should get events 3, 4, 5)
	var replayed []EventLogEntry
	err := store.ReplayEvents(sess.ID, 2, func(e EventLogEntry) error {
		replayed = append(replayed, e)
		return nil
	})
	if err != nil {
		t.Fatalf("ReplayEvents error: %v", err)
	}
	if len(replayed) != 3 {
		t.Errorf("ReplayEvents from ID 2 returned %d events, want 3", len(replayed))
	}
}

func TestReplayEvents_HandlerMayWriteToStore(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "replay-write-sess", Name: "replay-write-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	for i := 0; i < 2; i++ {
		entry := &EventLogEntry{
			SessionID: sess.ID,
			EventType: "test_event",
			EventData: `{"seq": 1}`,
		}
		if err := store.LogEvent(entry); err != nil {
			t.Fatalf("LogEvent error: %v", err)
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- store.ReplayEvents(sess.ID, 0, func(e EventLogEntry) error {
			if e.ID != 1 {
				return nil
			}
			sess.Status = SessionPaused
			return store.UpdateSession(sess)
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReplayEvents error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReplayEvents deadlocked when handler wrote to store")
	}

	got, err := store.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession error: %v", err)
	}
	if got == nil {
		t.Fatal("session should still exist after replay handler update")
	}
	if got.Status != SessionPaused {
		t.Fatalf("session status = %q, want %q", got.Status, SessionPaused)
	}
}

// ======================
// Migration Tests
// ======================

func TestGetMigrationFiles(t *testing.T) {
	t.Parallel()

	files, err := GetMigrationFiles()
	if err != nil {
		t.Fatalf("GetMigrationFiles error: %v", err)
	}
	if len(files) == 0 {
		t.Error("GetMigrationFiles returned no files")
	}
	// Should have at least the initial migration
	if !strings.HasPrefix(files[0], "001_") {
		t.Errorf("First migration should be 001_*, got %q", files[0])
	}
}

func TestReadMigration(t *testing.T) {
	t.Parallel()

	content, err := ReadMigration("001_initial.sql")
	if err != nil {
		t.Fatalf("ReadMigration error: %v", err)
	}
	if !strings.Contains(content, "CREATE TABLE") {
		t.Error("Migration content should contain CREATE TABLE")
	}
}

func TestReadMigrationNotFound(t *testing.T) {
	t.Parallel()

	_, err := ReadMigration("999_nonexistent.sql")
	if err == nil {
		t.Error("ReadMigration should error for nonexistent file")
	}
}

func TestApplyMigrationsIdempotent(t *testing.T) {
	t.Parallel()
	store := testFreshMemoryStore(t)

	// Migrate is already called in testStore, call again to test idempotency
	if err := store.Migrate(); err != nil {
		t.Fatalf("Second Migrate() error: %v", err)
	}

	// Get expected migration count
	migrationFiles, err := GetMigrationFiles()
	if err != nil {
		t.Fatalf("GetMigrationFiles error: %v", err)
	}

	// Verify _migrations table has entry for each migration file
	var count int
	err = store.db.QueryRow("SELECT COUNT(*) FROM _migrations").Scan(&count)
	if err != nil {
		t.Fatalf("Query migrations count error: %v", err)
	}
	if count != len(migrationFiles) {
		t.Errorf("Migrations count = %d, want %d", count, len(migrationFiles))
	}
}

func TestApplyMigrationsConcurrent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	openDB := func() *sql.DB {
		db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(dbPath, "busy_timeout(5000)"))
		if err != nil {
			t.Fatalf("open migration database: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}

	dbOne := openDB()
	dbTwo := openDB()
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, db := range []*sql.DB{dbOne, dbTwo} {
		go func(db *sql.DB) {
			<-start
			errs <- ApplyMigrations(db)
		}(db)
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent ApplyMigrations: %v", err)
		}
	}

	files, err := GetMigrationFiles()
	if err != nil {
		t.Fatalf("GetMigrationFiles: %v", err)
	}
	var count int
	if err := dbOne.QueryRow("SELECT COUNT(*) FROM _migrations").Scan(&count); err != nil {
		t.Fatalf("count applied migrations: %v", err)
	}
	if count != len(files) {
		t.Fatalf("applied migration count = %d, want %d", count, len(files))
	}
}

// ======================
// Bead Status Constants Tests
// ======================

func TestBeadStatusConstants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status BeadStatus
		want   string
	}{
		{BeadStatusAssigned, "assigned"},
		{BeadStatusWorking, "working"},
		{BeadStatusCompleted, "completed"},
		{BeadStatusFailed, "failed"},
		{BeadStatusReassigned, "reassigned"},
	}

	for _, tt := range tests {
		if string(tt.status) != tt.want {
			t.Errorf("BeadStatus %v = %q, want %q", tt.status, string(tt.status), tt.want)
		}
	}
}

// ======================
// Bead History Operations Tests
// ======================

func TestBeadHistoryCRUD(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "bead-hist-sess", Name: "bead-hist-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	agent := &Agent{
		ID: "bead-hist-agent", SessionID: sess.ID, Name: "BeadHistAgent",
		Type: AgentTypeClaude, Status: AgentIdle,
	}
	if err := store.CreateAgent(agent); err != nil {
		t.Fatalf("CreateAgent error: %v", err)
	}

	entry := &BeadHistoryEntry{
		SessionID:    sess.ID,
		BeadID:       "bead-123",
		BeadTitle:    "Test bead",
		ToStatus:     BeadStatusAssigned,
		AgentID:      agent.ID,
		AgentType:    "cc",
		AgentName:    "BeadHistAgent",
		Pane:         1,
		Trigger:      "user_assign",
		PromptSent:   "Please implement feature X",
		TransitionAt: time.Now().UTC(),
	}

	// Record initial assignment
	if err := store.RecordBeadHistory(entry); err != nil {
		t.Fatalf("RecordBeadHistory error: %v", err)
	}
	if entry.ID == 0 {
		t.Error("BeadHistoryEntry ID should be set after record")
	}

	// Record working transition
	workingEntry := &BeadHistoryEntry{
		SessionID:  sess.ID,
		BeadID:     "bead-123",
		BeadTitle:  "Test bead",
		FromStatus: BeadStatusAssigned,
		ToStatus:   BeadStatusWorking,
		AgentID:    agent.ID,
		AgentType:  "cc",
		AgentName:  "BeadHistAgent",
		Pane:       1,
		Trigger:    "agent_start",
	}
	if err := store.RecordBeadHistory(workingEntry); err != nil {
		t.Fatalf("RecordBeadHistory (working) error: %v", err)
	}

	// Get bead history
	history, err := store.GetBeadHistory("bead-123")
	if err != nil {
		t.Fatalf("GetBeadHistory error: %v", err)
	}
	if len(history) != 2 {
		t.Errorf("GetBeadHistory returned %d entries, want 2", len(history))
	}
	if history[0].ToStatus != BeadStatusAssigned {
		t.Errorf("First entry ToStatus = %v, want %v", history[0].ToStatus, BeadStatusAssigned)
	}
	if history[1].FromStatus != BeadStatusAssigned || history[1].ToStatus != BeadStatusWorking {
		t.Errorf("Second entry transition incorrect: %v -> %v", history[1].FromStatus, history[1].ToStatus)
	}
}

func TestGetLatestBeadStatus(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "latest-status-sess", Name: "latest-status-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Record multiple transitions (using empty session_id to avoid FK issues - table allows NULL)
	transitions := []BeadStatus{BeadStatusAssigned, BeadStatusWorking, BeadStatusCompleted}
	for i, status := range transitions {
		entry := &BeadHistoryEntry{
			BeadID:       "bead-latest",
			ToStatus:     status,
			Trigger:      "test",
			TransitionAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
		}
		if i > 0 {
			entry.FromStatus = transitions[i-1]
		}
		if err := store.RecordBeadHistory(entry); err != nil {
			t.Fatalf("RecordBeadHistory error: %v", err)
		}
	}

	latest, err := store.GetLatestBeadStatus("bead-latest")
	if err != nil {
		t.Fatalf("GetLatestBeadStatus error: %v", err)
	}
	if latest == nil {
		t.Fatal("GetLatestBeadStatus returned nil")
	}
	if latest.ToStatus != BeadStatusCompleted {
		t.Errorf("GetLatestBeadStatus ToStatus = %v, want %v", latest.ToStatus, BeadStatusCompleted)
	}
}

func TestGetLatestBeadStatusNotFound(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	latest, err := store.GetLatestBeadStatus("nonexistent-bead")
	if err != nil {
		t.Fatalf("GetLatestBeadStatus error: %v", err)
	}
	if latest != nil {
		t.Errorf("GetLatestBeadStatus for nonexistent bead = %+v, want nil", latest)
	}
}

func TestGetBeadHistoryBySession(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "by-session-sess", Name: "by-session-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Create entries for multiple beads (no session_id to avoid FK issues, query by empty)
	beads := []string{"bead-a", "bead-b", "bead-c"}
	for _, beadID := range beads {
		entry := &BeadHistoryEntry{
			BeadID:   beadID,
			ToStatus: BeadStatusAssigned,
			Trigger:  "test",
		}
		if err := store.RecordBeadHistory(entry); err != nil {
			t.Fatalf("RecordBeadHistory error: %v", err)
		}
	}

	// Query with empty session - should return entries with NULL session_id
	history, err := store.GetBeadHistoryBySession("", 10)
	if err != nil {
		t.Fatalf("GetBeadHistoryBySession error: %v", err)
	}
	if len(history) != 3 {
		t.Errorf("GetBeadHistoryBySession returned %d entries, want 3", len(history))
	}
}

func TestGetBeadHistoryByStatus(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	sess := &Session{
		ID: "by-status-sess", Name: "by-status-test", ProjectPath: "/test",
		CreatedAt: time.Now(), Status: SessionActive,
	}
	if err := store.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession error: %v", err)
	}

	// Create entries with different statuses (no session_id to avoid FK issues)
	statuses := []BeadStatus{BeadStatusAssigned, BeadStatusWorking, BeadStatusCompleted, BeadStatusFailed}
	for i, status := range statuses {
		entry := &BeadHistoryEntry{
			BeadID:   "bead-" + string(rune('0'+i)),
			ToStatus: status,
			Trigger:  "test",
		}
		if err := store.RecordBeadHistory(entry); err != nil {
			t.Fatalf("RecordBeadHistory error: %v", err)
		}
	}

	// Query by specific status with empty session_id
	failed, err := store.GetBeadHistoryByStatus("", BeadStatusFailed, 10)
	if err != nil {
		t.Fatalf("GetBeadHistoryByStatus error: %v", err)
	}
	if len(failed) != 1 {
		t.Errorf("GetBeadHistoryByStatus(failed) returned %d entries, want 1", len(failed))
	}
}

func TestCountBeadTransitions(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	// Record 5 transitions for a bead (no session_id needed)
	for i := 0; i < 5; i++ {
		entry := &BeadHistoryEntry{
			BeadID:   "bead-count",
			ToStatus: BeadStatusWorking,
			Trigger:  "test",
		}
		if err := store.RecordBeadHistory(entry); err != nil {
			t.Fatalf("RecordBeadHistory error: %v", err)
		}
	}

	count, err := store.CountBeadTransitions("bead-count")
	if err != nil {
		t.Fatalf("CountBeadTransitions error: %v", err)
	}
	if count != 5 {
		t.Errorf("CountBeadTransitions = %d, want 5", count)
	}
}

func TestGetBeadHistoryStats(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	// Create diverse history entries (no session_id to avoid FK issues)
	entries := []struct {
		beadID    string
		status    BeadStatus
		agentName string
		reason    string
	}{
		{"bead-1", BeadStatusAssigned, "StatsAgent", ""},
		{"bead-1", BeadStatusWorking, "StatsAgent", ""},
		{"bead-1", BeadStatusCompleted, "StatsAgent", ""},
		{"bead-2", BeadStatusAssigned, "StatsAgent", ""},
		{"bead-2", BeadStatusWorking, "StatsAgent", ""},
		{"bead-2", BeadStatusFailed, "StatsAgent", "timeout"},
		{"bead-3", BeadStatusAssigned, "OtherAgent", ""},
		{"bead-3", BeadStatusFailed, "OtherAgent", "crash"},
	}

	for _, e := range entries {
		entry := &BeadHistoryEntry{
			BeadID:    e.beadID,
			ToStatus:  e.status,
			AgentName: e.agentName,
			Reason:    e.reason,
			Trigger:   "test",
		}
		if err := store.RecordBeadHistory(entry); err != nil {
			t.Fatalf("RecordBeadHistory error: %v", err)
		}
	}

	// Query stats with empty session_id
	stats, err := store.GetBeadHistoryStats("")
	if err != nil {
		t.Fatalf("GetBeadHistoryStats error: %v", err)
	}

	if stats.TotalTransitions != 8 {
		t.Errorf("TotalTransitions = %d, want 8", stats.TotalTransitions)
	}
	if stats.ByStatus["completed"] != 1 {
		t.Errorf("ByStatus[completed] = %d, want 1", stats.ByStatus["completed"])
	}
	if stats.ByStatus["failed"] != 2 {
		t.Errorf("ByStatus[failed] = %d, want 2", stats.ByStatus["failed"])
	}
	if stats.ByAgent["StatsAgent"] != 6 {
		t.Errorf("ByAgent[StatsAgent] = %d, want 6", stats.ByAgent["StatsAgent"])
	}
	if stats.FailureReasons["timeout"] != 1 {
		t.Errorf("FailureReasons[timeout] = %d, want 1", stats.FailureReasons["timeout"])
	}
}

func TestStoreDB(t *testing.T) {
	t.Parallel()
	store := testStore(t)

	db := store.DB()
	if db == nil {
		t.Fatal("DB() returned nil")
	}

	// Verify it's a working connection
	if err := db.Ping(); err != nil {
		t.Fatalf("DB().Ping(): %v", err)
	}
}

func TestRunGCPrunesStaleRuntimeData(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()
	staleAfter := now.Add(-10 * time.Minute)

	if err := store.UpsertRuntimeSession(&RuntimeSession{
		Name:        "stale-session",
		CollectedAt: now.Add(-20 * time.Minute),
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession(stale): %v", err)
	}
	if err := store.UpsertRuntimeAgent(&RuntimeAgent{
		ID:          "stale-session:%1",
		SessionName: "stale-session",
		Pane:        "%1",
		AgentType:   "claude",
		State:       AgentStateIdle,
		CollectedAt: now.Add(-20 * time.Minute),
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeAgent(stale): %v", err)
	}
	if err := store.UpsertRuntimeWork(&RuntimeWork{
		BeadID:      "bd-stale",
		Title:       "stale",
		Status:      "open",
		CollectedAt: now.Add(-20 * time.Minute),
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeWork(stale): %v", err)
	}
	if err := store.UpsertRuntimeCoordination(&RuntimeCoordination{
		ProjectDir:  t.TempDir(),
		AgentName:   "BlueLake",
		CollectedAt: now.Add(-20 * time.Minute),
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeCoordination(stale): %v", err)
	}
	if err := store.UpsertRuntimeHandoff(&RuntimeHandoff{
		SessionName: "stale-session",
		CollectedAt: now.Add(-20 * time.Minute),
		StaleAfter:  staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeHandoff(stale): %v", err)
	}
	if err := store.UpsertRuntimeQuota(&RuntimeQuota{
		Provider:      "anthropic",
		Account:       "acct-1",
		UsedPct:       97.0,
		UsedPctKnown:  true,
		UsedPctSource: RuntimeQuotaUsedPctSourceProvider,
		CollectedAt:   now.Add(-20 * time.Minute),
		StaleAfter:    staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeQuota(stale): %v", err)
	}
	if err := store.UpsertSourceHealth(&SourceHealth{
		SourceName:  "old-source",
		Available:   true,
		Healthy:     false,
		Reason:      "old check",
		LastCheckAt: now.Add(-25 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(old-source): %v", err)
	}
	if err := store.UpsertSourceHealth(&SourceHealth{
		SourceName:  "fresh-source",
		Available:   true,
		Healthy:     true,
		LastCheckAt: now,
	}); err != nil {
		t.Fatalf("UpsertSourceHealth(fresh-source): %v", err)
	}

	oldResolvedAt := now.Add(-8 * 24 * time.Hour)
	if err := store.CreateIncident(&Incident{
		ID:          "inc-resolved-old",
		Title:       "old resolved incident",
		Fingerprint: "source.outage:mail",
		Family:      "source.outage",
		Category:    "availability",
		Status:      IncidentStatusResolved,
		Severity:    SeverityError,
		AlertCount:  1,
		StartedAt:   oldResolvedAt.Add(-time.Hour),
		LastEventAt: oldResolvedAt,
		ResolvedAt:  &oldResolvedAt,
		ResolvedBy:  "operator",
	}); err != nil {
		t.Fatalf("CreateIncident(old resolved): %v", err)
	}
	if err := store.CreateIncident(&Incident{
		ID:          "inc-open-fresh",
		Title:       "fresh open incident",
		Fingerprint: "source.outage:tmux",
		Family:      "source.outage",
		Category:    "availability",
		Status:      IncidentStatusOpen,
		Severity:    SeverityWarning,
		AlertCount:  1,
		StartedAt:   now.Add(-time.Minute),
		LastEventAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateIncident(fresh open): %v", err)
	}

	expiredAt := now.Add(-time.Minute)
	if _, err := store.AppendAttentionEvent(&StoredAttentionEvent{
		Ts:            now.Add(-2 * time.Minute),
		Category:      "system",
		EventType:     "expired",
		Source:        "test",
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "expired",
		ExpiresAt:     &expiredAt,
	}); err != nil {
		t.Fatalf("AppendAttentionEvent(expired): %v", err)
	}
	liveExpiry := now.Add(time.Hour)
	if _, err := store.AppendAttentionEvent(&StoredAttentionEvent{
		Ts:            now,
		Category:      "system",
		EventType:     "live",
		Source:        "test",
		Actionability: ActionabilityBackground,
		Severity:      SeverityInfo,
		Summary:       "live",
		ExpiresAt:     &liveExpiry,
	}); err != nil {
		t.Fatalf("AppendAttentionEvent(live): %v", err)
	}

	result, err := store.RunGC(RuntimeGCConfig{ProjectionGracePeriod: DefaultRuntimeProjectionGCGrace, SourceHealthRetention: DefaultSourceHealthRetention, ResolvedIncidentRetention: DefaultResolvedIncidentRetention})
	if err != nil {
		t.Fatalf("RunGC() error: %v", err)
	}
	if result.StaleSessions != 1 || result.StaleAgents != 1 || result.StaleWork != 1 || result.StaleCoordination != 1 || result.StaleHandoff != 1 || result.StaleQuota != 1 {
		t.Fatalf("unexpected stale runtime GC result: %+v", result)
	}
	if result.StaleSourceHealth != 1 {
		t.Fatalf("StaleSourceHealth = %d, want 1", result.StaleSourceHealth)
	}
	if result.ExpiredIncidents != 1 {
		t.Fatalf("ExpiredIncidents = %d, want 1", result.ExpiredIncidents)
	}
	if result.ExpiredAttentionEvents != 1 {
		t.Fatalf("ExpiredAttentionEvents = %d, want 1", result.ExpiredAttentionEvents)
	}

	sessions, err := store.GetFreshRuntimeSessions()
	if err != nil {
		t.Fatalf("GetFreshRuntimeSessions() error: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected no fresh runtime sessions after GC, got %+v", sessions)
	}

	agents, err := store.GetRuntimeAgentsBySession("stale-session")
	if err != nil {
		t.Fatalf("GetRuntimeAgentsBySession() error: %v", err)
	}
	if len(agents) != 0 {
		t.Fatalf("expected stale runtime agents to be pruned, got %+v", agents)
	}

	quota, err := store.ListFreshRuntimeQuota("")
	if err != nil {
		t.Fatalf("ListFreshRuntimeQuota() error: %v", err)
	}
	if len(quota) != 0 {
		t.Fatalf("expected stale runtime quota rows to be pruned, got %+v", quota)
	}

	oldHealth, err := store.GetSourceHealth("old-source")
	if err != nil {
		t.Fatalf("GetSourceHealth(old-source) error: %v", err)
	}
	if oldHealth != nil {
		t.Fatalf("expected old source health to be pruned, got %+v", oldHealth)
	}

	freshHealth, err := store.GetSourceHealth("fresh-source")
	if err != nil {
		t.Fatalf("GetSourceHealth(fresh-source) error: %v", err)
	}
	if freshHealth == nil || !freshHealth.Healthy {
		t.Fatalf("expected fresh source health to remain, got %+v", freshHealth)
	}

	oldIncident, err := store.GetIncident("inc-resolved-old")
	if err != nil {
		t.Fatalf("GetIncident(old resolved) error: %v", err)
	}
	if oldIncident != nil {
		t.Fatalf("expected old resolved incident to be pruned, got %+v", oldIncident)
	}

	freshIncident, err := store.GetIncident("inc-open-fresh")
	if err != nil {
		t.Fatalf("GetIncident(fresh open) error: %v", err)
	}
	if freshIncident == nil || freshIncident.Status != IncidentStatusOpen {
		t.Fatalf("expected fresh open incident to remain, got %+v", freshIncident)
	}

	events, err := store.GetAttentionEventsSince(0, 10)
	if err != nil {
		t.Fatalf("GetAttentionEventsSince() error: %v", err)
	}
	if len(events) != 1 || events[0].EventType != "live" {
		t.Fatalf("expected only live attention event to remain, got %+v", events)
	}
}

func TestCreateOrUpdateIncidentDeduplicatesByFingerprint(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()

	first, err := store.CreateOrUpdateIncident(&Incident{
		Title:        "mail outage",
		Fingerprint:  "source.outage:mail",
		Family:       "source.outage",
		Category:     "availability",
		Status:       IncidentStatusOpen,
		Severity:     SeverityError,
		SessionNames: `["ntm--vibe-cockpit"]`,
		AgentIDs:     `["BlueLake"]`,
		AlertCount:   1,
		StartedAt:    now.Add(-2 * time.Minute),
		LastEventAt:  now.Add(-2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(first) error: %v", err)
	}

	second, err := store.CreateOrUpdateIncident(&Incident{
		Title:        "mail outage recurring",
		Fingerprint:  "source.outage:mail",
		Family:       "source.outage",
		Category:     "availability",
		Status:       IncidentStatusOpen,
		Severity:     SeverityCritical,
		SessionNames: `["ntm--vibe-cockpit"]`,
		AgentIDs:     `["BlueLake","RedStone"]`,
		AlertCount:   1,
		LastEventAt:  now,
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(second) error: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected deduped incident ID %q, got %q", first.ID, second.ID)
	}
	if second.AlertCount != 2 {
		t.Fatalf("AlertCount = %d, want 2", second.AlertCount)
	}
	if second.Severity != SeverityCritical {
		t.Fatalf("Severity = %s, want %s", second.Severity, SeverityCritical)
	}
	if second.Category != "availability" {
		t.Fatalf("Category = %q, want availability", second.Category)
	}

	gotByFingerprint, err := store.GetIncidentByFingerprint("source.outage:mail")
	if err != nil {
		t.Fatalf("GetIncidentByFingerprint() error: %v", err)
	}
	if gotByFingerprint == nil || gotByFingerprint.ID != first.ID {
		t.Fatalf("GetIncidentByFingerprint() = %+v, want incident %q", gotByFingerprint, first.ID)
	}

	open, err := store.ListOpenIncidents()
	if err != nil {
		t.Fatalf("ListOpenIncidents() error: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("expected 1 open incident, got %d", len(open))
	}
	if open[0].Fingerprint != "source.outage:mail" {
		t.Fatalf("Fingerprint = %q, want source.outage:mail", open[0].Fingerprint)
	}
}

func TestAttentionReplayQueriesByIncidentAndTimeRange(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	if err := store.CreateIncident(&Incident{
		ID:          "inc-replay",
		Title:       "incident replay",
		Fingerprint: "incident.replay:test",
		Family:      "incident.replay",
		Category:    "testing",
		Status:      IncidentStatusOpen,
		Severity:    SeverityWarning,
		StartedAt:   now.Add(-time.Minute),
		LastEventAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateIncident() error: %v", err)
	}

	liveExpiry := now.Add(time.Hour)
	expiredAt := now.Add(-time.Minute)
	appendEvent := func(ts time.Time, eventType, summary string, expiresAt *time.Time) int64 {
		t.Helper()
		cursor, err := store.AppendAttentionEvent(&StoredAttentionEvent{
			Ts:            ts,
			SessionName:   "ntm--vibe-cockpit",
			Category:      "incident",
			EventType:     eventType,
			Source:        "test",
			Actionability: ActionabilityInteresting,
			Severity:      SeverityWarning,
			Summary:       summary,
			ExpiresAt:     expiresAt,
		})
		if err != nil {
			t.Fatalf("AppendAttentionEvent(%s) error: %v", eventType, err)
		}
		return cursor
	}

	earlyCursor := appendEvent(now.Add(-40*time.Second), "incident.promoted", "early", &liveExpiry)
	expiredCursor := appendEvent(now.Add(-30*time.Second), "incident.noise", "expired", &expiredAt)
	lateCursor := appendEvent(now.Add(-20*time.Second), "incident.recurred", "late", &liveExpiry)
	otherCursor := appendEvent(now.Add(-10*time.Second), "incident.opened", "other", &liveExpiry)

	for _, cursor := range []int64{earlyCursor, expiredCursor, lateCursor} {
		if err := store.LinkEventToIncident("inc-replay", cursor); err != nil {
			t.Fatalf("LinkEventToIncident(%d) error: %v", cursor, err)
		}
	}

	incidentEvents, err := store.GetEventsForIncident("inc-replay", 10)
	if err != nil {
		t.Fatalf("GetEventsForIncident() error: %v", err)
	}
	if len(incidentEvents) != 2 {
		t.Fatalf("len(GetEventsForIncident()) = %d, want 2", len(incidentEvents))
	}
	if incidentEvents[0].Cursor != earlyCursor || incidentEvents[1].Cursor != lateCursor {
		t.Fatalf("unexpected incident event cursors: %+v", incidentEvents)
	}

	rangedEvents, err := store.GetAttentionEventsInTimeRange(now.Add(-25*time.Second), now.Add(-5*time.Second), 10)
	if err != nil {
		t.Fatalf("GetAttentionEventsInTimeRange() error: %v", err)
	}
	if len(rangedEvents) != 2 {
		t.Fatalf("len(GetAttentionEventsInTimeRange()) = %d, want 2", len(rangedEvents))
	}
	if rangedEvents[0].Cursor != lateCursor || rangedEvents[1].Cursor != otherCursor {
		t.Fatalf("unexpected ranged event cursors: %+v", rangedEvents)
	}

	empty, err := store.GetAttentionEventsInTimeRange(now, now.Add(-time.Second), 10)
	if err != nil {
		t.Fatalf("GetAttentionEventsInTimeRange(reversed) error: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected reversed time range to return no events, got %+v", empty)
	}
}

func TestGetAttentionReplayWindowWithEvents(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, ts := range []time.Time{now.Add(-time.Minute), now} {
		if _, err := store.AppendAttentionEvent(&StoredAttentionEvent{
			Ts:            ts,
			Category:      "system",
			EventType:     "test",
			Source:        "state-test",
			Actionability: ActionabilityInteresting,
			Severity:      SeverityInfo,
			Summary:       "attention replay window",
		}); err != nil {
			t.Fatalf("AppendAttentionEvent: %v", err)
		}
	}

	window, err := store.GetAttentionReplayWindow()
	if err != nil {
		t.Fatalf("GetAttentionReplayWindow: %v", err)
	}
	if window.EventCount != 2 || window.OldestCursor != 1 || window.NewestCursor != 2 {
		t.Fatalf("replay window = %+v, want two cursor-bounded events", window)
	}
	if window.LastEventAt == nil || !window.LastEventAt.Equal(now) {
		t.Fatalf("LastEventAt = %v, want %v", window.LastEventAt, now)
	}
}

func TestCreateOrUpdateIncidentConcurrentFileStores(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	if err := os.WriteFile(dbPath, migratedFileDBBytes(t), 0o600); err != nil {
		t.Fatalf("write seeded db: %v", err)
	}
	stores := make([]*Store, 2)
	for i := range stores {
		store, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.Migrate(); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		stores[i] = store
	}

	start := make(chan struct{})
	results := make(chan *Incident, len(stores))
	errs := make(chan error, len(stores))
	var wg sync.WaitGroup
	for _, store := range stores {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			<-start
			incident, err := store.CreateOrUpdateIncident(&Incident{
				Title:       "shared outage",
				Fingerprint: "concurrent.file.store",
				Family:      "test",
				Category:    "test",
				Status:      IncidentStatusOpen,
				Severity:    SeverityWarning,
				AlertCount:  1,
			})
			if err != nil {
				errs <- err
				return
			}
			results <- incident
		}(store)
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("CreateOrUpdateIncident: %v", err)
	}
	var incidents []*Incident
	for incident := range results {
		incidents = append(incidents, incident)
	}
	if len(incidents) != 2 || incidents[0].ID != incidents[1].ID {
		t.Fatalf("concurrent incidents = %+v, want one shared incident", incidents)
	}
}

func TestCreateOrUpdateIncidentReopensRecentlyResolvedFingerprint(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()

	created, err := store.CreateOrUpdateIncident(&Incident{
		Title:       "quota exceeded",
		Fingerprint: "quota.exceeded:anthropic",
		Family:      "quota.exceeded",
		Category:    "quota",
		Status:      IncidentStatusOpen,
		Severity:    SeverityError,
		AlertCount:  1,
		StartedAt:   now.Add(-10 * time.Minute),
		LastEventAt: now.Add(-10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(create) error: %v", err)
	}
	if err := store.UpdateIncidentStatus(created.ID, IncidentStatusResolved, "operator", "cleared"); err != nil {
		t.Fatalf("UpdateIncidentStatus(resolved) error: %v", err)
	}

	reopened, err := store.CreateOrUpdateIncident(&Incident{
		Title:       "quota exceeded again",
		Fingerprint: "quota.exceeded:anthropic",
		Family:      "quota.exceeded",
		Category:    "quota",
		Status:      IncidentStatusOpen,
		Severity:    SeverityCritical,
		AlertCount:  1,
		LastEventAt: now,
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(reopen) error: %v", err)
	}
	if reopened.ID != created.ID {
		t.Fatalf("expected reopened incident ID %q, got %q", created.ID, reopened.ID)
	}
	if reopened.Status != IncidentStatusOpen {
		t.Fatalf("Status = %s, want %s", reopened.Status, IncidentStatusOpen)
	}
	if reopened.ResolvedAt != nil || reopened.ResolvedBy != "" {
		t.Fatalf("expected resolved fields to be cleared, got %+v", reopened)
	}
	if !strings.Contains(reopened.Notes, "reopened by fingerprint recurrence") {
		t.Fatalf("expected reopen note in %q", reopened.Notes)
	}
}

func TestCreateOrUpdateIncidentCreatesNewRowAfterResolvedWindow(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()

	created, err := store.CreateOrUpdateIncident(&Incident{
		Title:       "source outage",
		Fingerprint: "source.outage:mail",
		Family:      "source.outage",
		Category:    "availability",
		Status:      IncidentStatusOpen,
		Severity:    SeverityError,
		AlertCount:  1,
		StartedAt:   now.Add(-3 * time.Hour),
		LastEventAt: now.Add(-3 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(create) error: %v", err)
	}
	if err := store.UpdateIncidentStatus(created.ID, IncidentStatusResolved, "operator", "recovered"); err != nil {
		t.Fatalf("UpdateIncidentStatus(resolved) error: %v", err)
	}
	oldResolvedAt := now.Add(-2 * DefaultIncidentReopenWindow)
	if _, err := store.DB().Exec(`UPDATE incidents SET resolved_at = ?, last_event_at = ? WHERE id = ?`, oldResolvedAt, oldResolvedAt, created.ID); err != nil {
		t.Fatalf("force old resolved timestamp: %v", err)
	}

	fresh, err := store.CreateOrUpdateIncident(&Incident{
		Title:       "source outage again",
		Fingerprint: "source.outage:mail",
		Family:      "source.outage",
		Category:    "availability",
		Status:      IncidentStatusOpen,
		Severity:    SeverityCritical,
		AlertCount:  1,
		LastEventAt: now,
	})
	if err != nil {
		t.Fatalf("CreateOrUpdateIncident(new after window) error: %v", err)
	}
	if fresh.ID == created.ID {
		t.Fatalf("expected a new incident after reopen window, got reused ID %q", fresh.ID)
	}
}

func TestListIncidentsFilteringOrderingAndLimit(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	empty, err := store.ListIncidents(true, 10)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListIncidents(empty) = %+v, err=%v; want empty", empty, err)
	}

	resolvedAt := now.Add(-2 * time.Minute)
	mutedAt := now.Add(-1 * time.Minute)
	seed := []Incident{
		{
			ID:          "inc-a",
			Title:       "older open",
			Fingerprint: "fp-a",
			Status:      IncidentStatusOpen,
			Severity:    SeverityWarning,
			StartedAt:   now.Add(-10 * time.Minute),
			LastEventAt: now.Add(-10 * time.Minute),
		},
		{
			ID:          "inc-b",
			Title:       "tie investigating lower id",
			Fingerprint: "fp-b",
			Status:      IncidentStatusInvestigating,
			Severity:    SeverityError,
			StartedAt:   now.Add(-5 * time.Minute),
			LastEventAt: now.Add(-5 * time.Minute),
		},
		{
			ID:          "inc-c",
			Title:       "tie open higher id",
			Fingerprint: "fp-c",
			Status:      IncidentStatusOpen,
			Severity:    SeverityCritical,
			StartedAt:   now.Add(-5 * time.Minute),
			LastEventAt: now.Add(-5 * time.Minute),
		},
		{
			ID:          "inc-d",
			Title:       "resolved incident",
			Fingerprint: "fp-d",
			Status:      IncidentStatusResolved,
			Severity:    SeverityError,
			StartedAt:   now.Add(-3 * time.Minute),
			LastEventAt: now.Add(-3 * time.Minute),
			ResolvedAt:  &resolvedAt,
			ResolvedBy:  "operator",
		},
		{
			ID:          "inc-e",
			Title:       "muted incident",
			Fingerprint: "fp-e",
			Status:      IncidentStatusMuted,
			Severity:    SeverityWarning,
			StartedAt:   now.Add(-1 * time.Minute),
			LastEventAt: now.Add(-1 * time.Minute),
			MutedAt:     &mutedAt,
			MutedBy:     "operator",
		},
	}
	for i := range seed {
		if err := store.CreateIncident(&seed[i]); err != nil {
			t.Fatalf("CreateIncident(%s): %v", seed[i].ID, err)
		}
	}

	active, err := store.ListIncidents(false, 0)
	if err != nil {
		t.Fatalf("ListIncidents(false, 0): %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("len(active) = %d, want 3: %+v", len(active), active)
	}
	// Deterministic started_at DESC, id DESC tiebreaker: inc-c before inc-b, then inc-a.
	if active[0].ID != "inc-c" || active[1].ID != "inc-b" || active[2].ID != "inc-a" {
		t.Fatalf("unexpected active ordering: [%s, %s, %s]", active[0].ID, active[1].ID, active[2].ID)
	}

	all, err := store.ListIncidents(true, 0)
	if err != nil {
		t.Fatalf("ListIncidents(true, 0): %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("len(all) = %d, want 5", len(all))
	}
	if all[0].ID != "inc-e" || all[1].ID != "inc-d" || all[2].ID != "inc-c" {
		t.Fatalf("unexpected all ordering: %+v", all)
	}

	limited, err := store.ListIncidents(true, 2)
	if err != nil {
		t.Fatalf("ListIncidents(true, 2): %v", err)
	}
	if len(limited) != 2 || limited[0].ID != "inc-e" || limited[1].ID != "inc-d" {
		t.Fatalf("unexpected limited result: %+v", limited)
	}
}

func TestRobotWaitHandleCancellationLifecycle(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	now := time.Now().UTC()
	handle := &RobotWaitHandle{ID: "wait-1", SessionName: "project", CreatedAt: now}
	if err := store.CreateRobotWaitHandle(handle); err != nil {
		t.Fatalf("CreateRobotWaitHandle: %v", err)
	}
	if err := store.CreateRobotWaitHandle(handle); err == nil {
		t.Fatal("duplicate handle creation succeeded")
	}

	canceled, err := store.IsRobotWaitHandleCanceled(handle.ID)
	if err != nil || canceled {
		t.Fatalf("IsRobotWaitHandleCanceled before cancellation = %v, %v; want false, nil", canceled, err)
	}
	if canceled, err = store.CancelRobotWaitHandle(handle, now.Add(time.Second)); err != nil || !canceled {
		t.Fatalf("CancelRobotWaitHandle = %v, %v; want true, nil", canceled, err)
	}
	if canceled, err = store.IsRobotWaitHandleCanceled(handle.ID); err != nil || !canceled {
		t.Fatalf("IsRobotWaitHandleCanceled after cancellation = %v, %v; want true, nil", canceled, err)
	}
	if err := store.CompleteRobotWaitHandle(handle.ID, now.Add(2*time.Second)); err != nil {
		t.Fatalf("CompleteRobotWaitHandle: %v", err)
	}
	if canceled, err = store.CancelRobotWaitHandle(handle, now.Add(3*time.Second)); err != nil || canceled {
		t.Fatalf("CancelRobotWaitHandle completed handle = %v, %v; want false, nil", canceled, err)
	}
	if canceled, err = store.CancelRobotWaitHandle(&RobotWaitHandle{ID: "missing", SessionName: handle.SessionName, CreatedAt: now}, now); err != nil || canceled {
		t.Fatalf("CancelRobotWaitHandle missing handle = %v, %v; want false, nil", canceled, err)
	}
}

// =============================================================================
// Same-package test helpers (schema/migration/store unit coverage)
// =============================================================================

func queryIncidentByFingerprint(queryer incidentQueryer, fingerprint string) (*Incident, error) {
	return scanIncident(queryer.QueryRow(`
		SELECT `+incidentSelectColumns+`
		FROM incidents
		WHERE fingerprint = ? AND fingerprint <> ''
		ORDER BY CASE WHEN status IN ('resolved', 'muted') THEN 1 ELSE 0 END, last_event_at DESC, started_at DESC
		LIMIT 1`, fingerprint))
}

func (s *Store) GetIncidentByFingerprint(fingerprint string) (*Incident, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	incident, err := queryIncidentByFingerprint(s.db, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("get incident by fingerprint: %w", err)
	}
	return incident, nil
}

func (s *Store) GetAgent(id string) (*Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agent := &Agent{}
	err := s.db.QueryRow(`
		SELECT id, session_id, name, type, COALESCE(model, ''), COALESCE(tmux_pane_id, ''), last_seen, status, COALESCE(current_task_id, ''), COALESCE(performance_data, '')
		FROM agents WHERE id = ?`, id,
	).Scan(&agent.ID, &agent.SessionID, &agent.Name, &agent.Type, &agent.Model, &agent.TmuxPaneID, &agent.LastSeen, &agent.Status, &agent.CurrentTaskID, &agent.PerformanceData)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get agent: %w", err)
	}
	return agent, nil
}

func (s *Store) GetAgentByName(sessionID, name string) (*Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agent := &Agent{}
	err := s.db.QueryRow(`
		SELECT id, session_id, name, type, COALESCE(model, ''), COALESCE(tmux_pane_id, ''), last_seen, status, COALESCE(current_task_id, ''), COALESCE(performance_data, '')
		FROM agents WHERE session_id = ? AND name = ?`, sessionID, name,
	).Scan(&agent.ID, &agent.SessionID, &agent.Name, &agent.Type, &agent.Model, &agent.TmuxPaneID, &agent.LastSeen, &agent.Status, &agent.CurrentTaskID, &agent.PerformanceData)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get agent by name: %w", err)
	}
	return agent, nil
}

func (s *Store) UpdateAgent(agent *Agent) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		UPDATE agents SET name = ?, type = ?, model = ?, tmux_pane_id = ?, last_seen = ?, status = ?, current_task_id = ?, performance_data = ?
		WHERE id = ?`,
		agent.Name, agent.Type, agent.Model, agent.TmuxPaneID, agent.LastSeen, agent.Status, agent.CurrentTaskID, agent.PerformanceData, agent.ID,
	)
	if err != nil {
		return fmt.Errorf("update agent: %w", err)
	}

	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return fmt.Errorf("rows affected: %w", rowsErr)
	}
	if rows == 0 {
		return fmt.Errorf("agent not found: %s", agent.ID)
	}
	return nil
}

func (s *Store) CreateTask(task *Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO tasks (id, session_id, agent_id, bead_id, correlation_id, context_pack_id, status, created_at, assigned_at, completed_at, result)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		task.ID, task.SessionID, task.AgentID, task.BeadID, task.CorrelationID, task.ContextPackID, task.Status, task.CreatedAt, task.AssignedAt, task.CompletedAt, task.Result,
	)
	if err != nil {
		return fmt.Errorf("create task: %w", err)
	}
	return nil
}

func (s *Store) GetTask(id string) (*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	task := &Task{}
	err := s.db.QueryRow(`
		SELECT id, session_id, COALESCE(agent_id, ''), COALESCE(bead_id, ''), COALESCE(correlation_id, ''), COALESCE(context_pack_id, ''), status, created_at, assigned_at, completed_at, result
		FROM tasks WHERE id = ?`, id,
	).Scan(&task.ID, &task.SessionID, &task.AgentID, &task.BeadID, &task.CorrelationID, &task.ContextPackID, &task.Status, &task.CreatedAt, &task.AssignedAt, &task.CompletedAt, &task.Result)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task: %w", err)
	}
	return task, nil
}

func (s *Store) GetTaskByCorrelation(correlationID string) (*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	task := &Task{}
	err := s.db.QueryRow(`
		SELECT id, session_id, COALESCE(agent_id, ''), COALESCE(bead_id, ''), COALESCE(correlation_id, ''), COALESCE(context_pack_id, ''), status, created_at, assigned_at, completed_at, result
		FROM tasks WHERE correlation_id = ?`, correlationID,
	).Scan(&task.ID, &task.SessionID, &task.AgentID, &task.BeadID, &task.CorrelationID, &task.ContextPackID, &task.Status, &task.CreatedAt, &task.AssignedAt, &task.CompletedAt, &task.Result)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get task by correlation: %w", err)
	}
	return task, nil
}

func (s *Store) UpdateTask(task *Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		UPDATE tasks SET agent_id = ?, status = ?, assigned_at = ?, completed_at = ?, result = ?
		WHERE id = ?`,
		task.AgentID, task.Status, task.AssignedAt, task.CompletedAt, task.Result, task.ID,
	)
	if err != nil {
		return fmt.Errorf("update task: %w", err)
	}

	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return fmt.Errorf("rows affected: %w", rowsErr)
	}
	if rows == 0 {
		return fmt.Errorf("task not found: %s", task.ID)
	}
	return nil
}

func (s *Store) ListTasks(sessionID string, status string) ([]Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows *sql.Rows
	var err error

	if status == "" {
		rows, err = s.db.Query(`
			SELECT id, session_id, COALESCE(agent_id, ''), COALESCE(bead_id, ''), COALESCE(correlation_id, ''), COALESCE(context_pack_id, ''), status, created_at, assigned_at, completed_at, result
			FROM tasks WHERE session_id = ? ORDER BY created_at DESC`, sessionID)
	} else {
		rows, err = s.db.Query(`
			SELECT id, session_id, COALESCE(agent_id, ''), COALESCE(bead_id, ''), COALESCE(correlation_id, ''), COALESCE(context_pack_id, ''), status, created_at, assigned_at, completed_at, result
			FROM tasks WHERE session_id = ? AND status = ? ORDER BY created_at DESC`, sessionID, status)
	}

	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		var task Task
		if err := rows.Scan(&task.ID, &task.SessionID, &task.AgentID, &task.BeadID, &task.CorrelationID, &task.ContextPackID, &task.Status, &task.CreatedAt, &task.AssignedAt, &task.CompletedAt, &task.Result); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *Store) CreateReservation(res *Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		INSERT INTO reservations (session_id, agent_id, path_pattern, exclusive, correlation_id, reason, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		res.SessionID, res.AgentID, res.PathPattern, res.Exclusive, res.CorrelationID, res.Reason, res.ExpiresAt,
	)
	if err != nil {
		return fmt.Errorf("create reservation: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get reservation id: %w", err)
	}
	res.ID = id
	return nil
}

func (s *Store) GetReservation(id int64) (*Reservation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	res := &Reservation{}
	err := s.db.QueryRow(`
		SELECT id, session_id, agent_id, path_pattern, exclusive, COALESCE(correlation_id, ''), COALESCE(reason, ''), expires_at, released_at, COALESCE(force_released_by, '')
		FROM reservations WHERE id = ?`, id,
	).Scan(&res.ID, &res.SessionID, &res.AgentID, &res.PathPattern, &res.Exclusive, &res.CorrelationID, &res.Reason, &res.ExpiresAt, &res.ReleasedAt, &res.ForceReleasedBy)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get reservation: %w", err)
	}
	return res, nil
}

func (s *Store) UpdateReservation(res *Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`
		UPDATE reservations SET expires_at = ?, released_at = ?, force_released_by = ?
		WHERE id = ?`,
		res.ExpiresAt, res.ReleasedAt, res.ForceReleasedBy, res.ID,
	)
	if err != nil {
		return fmt.Errorf("update reservation: %w", err)
	}

	rows, rowsErr := result.RowsAffected()
	if rowsErr != nil {
		return fmt.Errorf("rows affected: %w", rowsErr)
	}
	if rows == 0 {
		return fmt.Errorf("reservation not found: %d", res.ID)
	}
	return nil
}

func (s *Store) ListReservations(sessionID string, activeOnly bool) ([]Reservation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows *sql.Rows
	var err error

	if activeOnly {
		rows, err = s.db.Query(`
			SELECT id, session_id, agent_id, path_pattern, exclusive, COALESCE(correlation_id, ''), COALESCE(reason, ''), expires_at, released_at, COALESCE(force_released_by, '')
			FROM reservations WHERE session_id = ? AND released_at IS NULL AND expires_at > ?
			ORDER BY expires_at`, sessionID, time.Now())
	} else {
		rows, err = s.db.Query(`
			SELECT id, session_id, agent_id, path_pattern, exclusive, COALESCE(correlation_id, ''), COALESCE(reason, ''), expires_at, released_at, COALESCE(force_released_by, '')
			FROM reservations WHERE session_id = ? ORDER BY expires_at DESC`, sessionID)
	}

	if err != nil {
		return nil, fmt.Errorf("list reservations: %w", err)
	}
	defer rows.Close()

	var reservations []Reservation
	for rows.Next() {
		var res Reservation
		if err := rows.Scan(&res.ID, &res.SessionID, &res.AgentID, &res.PathPattern, &res.Exclusive, &res.CorrelationID, &res.Reason, &res.ExpiresAt, &res.ReleasedAt, &res.ForceReleasedBy); err != nil {
			return nil, fmt.Errorf("scan reservation: %w", err)
		}
		reservations = append(reservations, res)
	}
	return reservations, rows.Err()
}

func (s *Store) FindConflicts(sessionID, pattern string) ([]Reservation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT id, session_id, agent_id, path_pattern, exclusive, COALESCE(correlation_id, ''), COALESCE(reason, ''), expires_at, released_at, COALESCE(force_released_by, '')
		FROM reservations
		WHERE session_id = ? AND exclusive = 1 AND released_at IS NULL AND expires_at > ?
		AND (path_pattern = ? OR ? GLOB path_pattern OR path_pattern GLOB ?)
		ORDER BY expires_at`, sessionID, time.Now(), pattern, pattern, pattern)

	if err != nil {
		return nil, fmt.Errorf("find conflicts: %w", err)
	}
	defer rows.Close()

	var conflicts []Reservation
	for rows.Next() {
		var res Reservation
		if err := rows.Scan(&res.ID, &res.SessionID, &res.AgentID, &res.PathPattern, &res.Exclusive, &res.CorrelationID, &res.Reason, &res.ExpiresAt, &res.ReleasedAt, &res.ForceReleasedBy); err != nil {
			return nil, fmt.Errorf("scan conflict: %w", err)
		}
		conflicts = append(conflicts, res)
	}
	return conflicts, rows.Err()
}

func (s *Store) UpsertToolHealth(th *ToolHealth) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`
		INSERT INTO tool_health (tool, version, capabilities, last_ok, last_error)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(tool) DO UPDATE SET
			version = excluded.version,
			capabilities = excluded.capabilities,
			last_ok = excluded.last_ok,
			last_error = excluded.last_error`,
		th.Tool, th.Version, th.Capabilities, th.LastOK, th.LastError,
	)
	if err != nil {
		return fmt.Errorf("upsert tool health: %w", err)
	}
	return nil
}

func (s *Store) GetToolHealth(tool string) (*ToolHealth, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	th := &ToolHealth{}
	err := s.db.QueryRow(`
		SELECT tool, COALESCE(version, ''), COALESCE(capabilities, ''), last_ok, COALESCE(last_error, '')
		FROM tool_health WHERE tool = ?`, tool,
	).Scan(&th.Tool, &th.Version, &th.Capabilities, &th.LastOK, &th.LastError)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get tool health: %w", err)
	}
	return th, nil
}

func (s *Store) ListToolHealth() ([]ToolHealth, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT tool, COALESCE(version, ''), COALESCE(capabilities, ''), last_ok, COALESCE(last_error, '')
		FROM tool_health ORDER BY tool`)
	if err != nil {
		return nil, fmt.Errorf("list tool health: %w", err)
	}
	defer rows.Close()

	var health []ToolHealth
	for rows.Next() {
		var th ToolHealth
		if err := rows.Scan(&th.Tool, &th.Version, &th.Capabilities, &th.LastOK, &th.LastError); err != nil {
			return nil, fmt.Errorf("scan tool health: %w", err)
		}
		health = append(health, th)
	}
	return health, rows.Err()
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{Valid: false}
	}
	return sql.NullString{String: s, Valid: true}
}

func (s *Store) RecordBeadHistory(entry *BeadHistoryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry.TransitionAt.IsZero() {
		entry.TransitionAt = time.Now().UTC()
	}

	result, err := s.db.Exec(`
		INSERT INTO bead_history (session_id, bead_id, bead_title, from_status, to_status, agent_id, agent_type, agent_name, pane, trigger, reason, prompt_sent, retry_count, transition_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullString(entry.SessionID), entry.BeadID, entry.BeadTitle, entry.FromStatus, entry.ToStatus,
		nullString(entry.AgentID), entry.AgentType, entry.AgentName, entry.Pane,
		entry.Trigger, entry.Reason, entry.PromptSent, entry.RetryCount, entry.TransitionAt,
	)
	if err != nil {
		return fmt.Errorf("record bead history: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get bead history id: %w", err)
	}
	entry.ID = id
	return nil
}

func (s *Store) GetBeadHistory(beadID string) ([]BeadHistoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
		       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
		       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
		FROM bead_history WHERE bead_id = ?
		ORDER BY transition_at ASC`, beadID)
	if err != nil {
		return nil, fmt.Errorf("get bead history: %w", err)
	}
	defer rows.Close()

	var history []BeadHistoryEntry
	for rows.Next() {
		var entry BeadHistoryEntry
		if err := rows.Scan(&entry.ID, &entry.SessionID, &entry.BeadID, &entry.BeadTitle, &entry.FromStatus, &entry.ToStatus,
			&entry.AgentID, &entry.AgentType, &entry.AgentName, &entry.Pane,
			&entry.Trigger, &entry.Reason, &entry.PromptSent, &entry.RetryCount, &entry.TransitionAt); err != nil {
			return nil, fmt.Errorf("scan bead history: %w", err)
		}
		history = append(history, entry)
	}
	return history, rows.Err()
}

func (s *Store) GetBeadHistoryBySession(sessionID string, limit int) ([]BeadHistoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	var rows *sql.Rows
	var err error

	if sessionID == "" {
		rows, err = s.db.Query(`
			SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
			       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
			       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
			FROM bead_history WHERE session_id IS NULL
			ORDER BY transition_at DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
			       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
			       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
			FROM bead_history WHERE session_id = ?
			ORDER BY transition_at DESC LIMIT ?`, sessionID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("get bead history by session: %w", err)
	}
	defer rows.Close()

	var history []BeadHistoryEntry
	for rows.Next() {
		var entry BeadHistoryEntry
		if err := rows.Scan(&entry.ID, &entry.SessionID, &entry.BeadID, &entry.BeadTitle, &entry.FromStatus, &entry.ToStatus,
			&entry.AgentID, &entry.AgentType, &entry.AgentName, &entry.Pane,
			&entry.Trigger, &entry.Reason, &entry.PromptSent, &entry.RetryCount, &entry.TransitionAt); err != nil {
			return nil, fmt.Errorf("scan bead history: %w", err)
		}
		history = append(history, entry)
	}
	return history, rows.Err()
}

func (s *Store) GetBeadHistoryByStatus(sessionID string, status BeadStatus, limit int) ([]BeadHistoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	var rows *sql.Rows
	var err error

	if sessionID == "" {
		rows, err = s.db.Query(`
			SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
			       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
			       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
			FROM bead_history WHERE session_id IS NULL AND to_status = ?
			ORDER BY transition_at DESC LIMIT ?`, status, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
			       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
			       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
			FROM bead_history WHERE session_id = ? AND to_status = ?
			ORDER BY transition_at DESC LIMIT ?`, sessionID, status, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("get bead history by status: %w", err)
	}
	defer rows.Close()

	var history []BeadHistoryEntry
	for rows.Next() {
		var entry BeadHistoryEntry
		if err := rows.Scan(&entry.ID, &entry.SessionID, &entry.BeadID, &entry.BeadTitle, &entry.FromStatus, &entry.ToStatus,
			&entry.AgentID, &entry.AgentType, &entry.AgentName, &entry.Pane,
			&entry.Trigger, &entry.Reason, &entry.PromptSent, &entry.RetryCount, &entry.TransitionAt); err != nil {
			return nil, fmt.Errorf("scan bead history: %w", err)
		}
		history = append(history, entry)
	}
	return history, rows.Err()
}

func (s *Store) GetLatestBeadStatus(beadID string) (*BeadHistoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry := &BeadHistoryEntry{}
	err := s.db.QueryRow(`
		SELECT id, COALESCE(session_id, ''), bead_id, COALESCE(bead_title, ''), COALESCE(from_status, ''), to_status,
		       COALESCE(agent_id, ''), COALESCE(agent_type, ''), COALESCE(agent_name, ''), COALESCE(pane, 0),
		       COALESCE(trigger, ''), COALESCE(reason, ''), COALESCE(prompt_sent, ''), COALESCE(retry_count, 0), transition_at
		FROM bead_history WHERE bead_id = ?
		ORDER BY transition_at DESC LIMIT 1`, beadID,
	).Scan(&entry.ID, &entry.SessionID, &entry.BeadID, &entry.BeadTitle, &entry.FromStatus, &entry.ToStatus,
		&entry.AgentID, &entry.AgentType, &entry.AgentName, &entry.Pane,
		&entry.Trigger, &entry.Reason, &entry.PromptSent, &entry.RetryCount, &entry.TransitionAt)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get latest bead status: %w", err)
	}
	return entry, nil
}

func (s *Store) CountBeadTransitions(beadID string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM bead_history WHERE bead_id = ?`, beadID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count bead transitions: %w", err)
	}
	return count, nil
}

type BeadHistoryStats struct {
	TotalTransitions int            `json:"total_transitions"`
	ByStatus         map[string]int `json:"by_status"`
	ByAgent          map[string]int `json:"by_agent"`
	FailureReasons   map[string]int `json:"failure_reasons,omitempty"`
}

func (s *Store) GetBeadHistoryStats(sessionID string) (*BeadHistoryStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := &BeadHistoryStats{
		ByStatus:       make(map[string]int),
		ByAgent:        make(map[string]int),
		FailureReasons: make(map[string]int),
	}

	var sessionFilter string
	var args []interface{}
	if sessionID == "" {
		sessionFilter = "session_id IS NULL"
	} else {
		sessionFilter = "session_id = ?"
		args = []interface{}{sessionID}
	}

	if err := s.db.QueryRow(`SELECT COUNT(*) FROM bead_history WHERE `+sessionFilter, args...).Scan(&stats.TotalTransitions); err != nil {
		return nil, fmt.Errorf("count total transitions: %w", err)
	}

	// #nosec G202 -- sessionFilter is internally generated, not user input
	rows, err := s.db.Query(`SELECT to_status, COUNT(*) FROM bead_history WHERE `+sessionFilter+` GROUP BY to_status`, args...)
	if err != nil {
		return nil, fmt.Errorf("count by status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("scan status count: %w", err)
		}
		stats.ByStatus[status] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate status rows: %w", err)
	}

	// #nosec G202 -- sessionFilter is internally generated, not user input
	rows2, err := s.db.Query(`SELECT COALESCE(agent_name, agent_type), COUNT(*) FROM bead_history WHERE `+sessionFilter+` GROUP BY COALESCE(agent_name, agent_type)`, args...)
	if err != nil {
		return nil, fmt.Errorf("count by agent: %w", err)
	}
	defer rows2.Close()
	for rows2.Next() {
		var agent string
		var count int
		if err := rows2.Scan(&agent, &count); err != nil {
			return nil, fmt.Errorf("scan agent count: %w", err)
		}
		if agent != "" {
			stats.ByAgent[agent] = count
		}
	}
	if err := rows2.Err(); err != nil {
		return nil, fmt.Errorf("iterate agent rows: %w", err)
	}

	failedArgs := append(args[:0:0], args...)
	// #nosec G202 -- sessionFilter is internally generated, not user input
	rows3, err := s.db.Query(`SELECT reason, COUNT(*) FROM bead_history WHERE `+sessionFilter+` AND to_status = 'failed' AND reason != '' GROUP BY reason`, failedArgs...)
	if err != nil {
		return nil, fmt.Errorf("count failure reasons: %w", err)
	}
	defer rows3.Close()
	for rows3.Next() {
		var reason string
		var count int
		if err := rows3.Scan(&reason, &count); err != nil {
			return nil, fmt.Errorf("scan reason count: %w", err)
		}
		stats.FailureReasons[reason] = count
	}
	if err := rows3.Err(); err != nil {
		return nil, fmt.Errorf("iterate reason rows: %w", err)
	}

	return stats, nil
}

func TestRuntimeInboxMigrationKeepsUnattributedMailOutOfProjectReads(t *testing.T) {
	t.Parallel()
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Recreate the original Agent Mail table and its later disclosure columns.
	for _, file := range []string{"007_runtime.sql", "009_runtime_coordination_disclosure.sql"} {
		ddl, err := ReadMigration(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`INSERT INTO runtime_coordination
		(agent_name, unread_count, last_message_subject, stale_after)
		VALUES ('BlueLake', 19, 'legacy subject', datetime('now', '+1 hour'))`); err != nil {
		t.Fatal(err)
	}
	// Then the later migrations of this table, which the store's readers need.
	for _, file := range []string{"033_project_inboxes.sql", "037_runtime_coordination_unread_lower_bound.sql"} {
		ddl, err := ReadMigration(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	project := t.TempDir()
	for _, scope := range []string{"", project} {
		row, err := store.GetRuntimeCoordination(scope, "BlueLake")
		if err != nil || row != nil {
			t.Fatalf("unattributed inbox returned for %q: %+v, %v", scope, row, err)
		}
	}
	now := time.Now().UTC()
	if err := store.UpsertRuntimeCoordination(&RuntimeCoordination{
		ProjectDir: project, AgentName: "BlueLake", UnreadCount: 2, CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	row, err := store.GetRuntimeCoordination(project, "BlueLake")
	if err != nil || row == nil || row.UnreadCount != 2 || row.LastMessageSubject != "" {
		t.Fatalf("new project inbox after migration: %+v, %v", row, err)
	}
	var legacy string
	if err := store.DB().QueryRow(`SELECT last_message_subject FROM runtime_coordination WHERE project_dir = ''`).Scan(&legacy); err != nil || legacy != "legacy subject" {
		t.Fatalf("legacy row changed: %q, %v", legacy, err)
	}
}

// bd-0p1kz: runtime_coordination records whether an inbox's unread count is a
// lower bound (migration 037). A database last migrated before 037 keeps its
// rows, which read as exact; migrating again changes nothing; a fresh schema
// has the same column; and the mark round-trips through insert, update and
// both readers on either.
func TestRuntimeCoordinationUnreadLowerBoundMigration(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	key := CanonicalAttentionProject(project)
	now := time.Now().UTC().Truncate(time.Second)

	legacy, err := Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, err := legacy.DB().Exec(`
		CREATE TABLE _migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`); err != nil {
		t.Fatal(err)
	}
	files, err := GetMigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if name >= "037_" {
			continue
		}
		migration, err := ReadMigration(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.DB().Exec(migration); err != nil {
			t.Fatalf("apply old migration %s: %v", name, err)
		}
		var version int
		if n, _ := fmt.Sscanf(name, "%03d_", &version); n != 1 {
			t.Fatalf("invalid migration name %q", name)
		}
		if _, err := legacy.DB().Exec("INSERT INTO _migrations (version, name) VALUES (?, ?)", version, name); err != nil {
			t.Fatal(err)
		}
	}
	// An inbox the projection stored before the column existed.
	if _, err := legacy.DB().Exec(`INSERT INTO runtime_coordination
		(project_dir, agent_name, unread_count, collected_at, stale_after)
		VALUES (?, 'BlueLake', 7, ?, ?)`, key, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := legacy.Migrate(); err != nil {
			t.Fatalf("migrate existing database (pass %d): %v", i+1, err)
		}
	}
	var applied int
	if err := legacy.DB().QueryRow("SELECT COUNT(*) FROM _migrations").Scan(&applied); err != nil || applied != len(files) {
		t.Fatalf("applied migrations = %d, %v; want %d", applied, err, len(files))
	}
	old, err := legacy.GetRuntimeCoordination(project, "BlueLake")
	if err != nil || old == nil || old.UnreadCount != 7 || old.UnreadLowerBound {
		t.Fatalf("pre-037 inbox after migration: %+v, %v; want 7 unread, exact", old, err)
	}
	if rows, err := legacy.ListFreshRuntimeCoordination(project, ""); err != nil || len(rows) != 1 || rows[0].UnreadCount != 7 || rows[0].UnreadLowerBound {
		t.Fatalf("pre-037 inbox listed after migration: %+v, %v; want 7 unread, exact", rows, err)
	}

	fresh := testFreshMemoryStore(t)
	for name, store := range map[string]*Store{"migrated": legacy, "fresh": fresh} {
		var colType, dflt string
		var notNull int
		if err := store.DB().QueryRow(`
			SELECT type, "notnull", COALESCE(dflt_value, '')
			FROM pragma_table_info('runtime_coordination') WHERE name = 'unread_lower_bound'`,
		).Scan(&colType, &notNull, &dflt); err != nil || colType != "INTEGER" || notNull != 1 || dflt != "0" {
			t.Fatalf("%s schema unread_lower_bound: type %q notnull %d default %q, %v; want INTEGER NOT NULL DEFAULT 0", name, colType, notNull, dflt, err)
		}

		for i, lowerBound := range []bool{true, false} {
			collectedAt := now.Add(time.Duration(i+1) * time.Second)
			if err := store.UpsertRuntimeCoordination(&RuntimeCoordination{
				ProjectDir: project, AgentName: "BlueLake", UnreadCount: 25 + i, UnreadLowerBound: lowerBound,
				CollectedAt: collectedAt, StaleAfter: collectedAt.Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetRuntimeCoordination(project, "BlueLake")
			if err != nil || got == nil || got.UnreadCount != 25+i || got.UnreadLowerBound != lowerBound {
				t.Fatalf("%s inbox after upsert %d: %+v, %v; want %d unread, lower bound %v", name, i+1, got, err, 25+i, lowerBound)
			}
			rows, err := store.ListFreshRuntimeCoordination(project, "")
			if err != nil || len(rows) != 1 || rows[0].UnreadCount != 25+i || rows[0].UnreadLowerBound != lowerBound {
				t.Fatalf("%s inboxes listed after upsert %d: %+v, %v; want %d unread, lower bound %v", name, i+1, rows, err, 25+i, lowerBound)
			}
		}
	}
}
