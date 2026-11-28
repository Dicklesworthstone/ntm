package state

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

var (
	migratedFileDBOnce  sync.Once
	migratedFileDBImage []byte
	migratedFileDBErr   error
)

func migratedFileDBBytes(t *testing.T) []byte {
	t.Helper()
	migratedFileDBOnce.Do(func() {
		seedPath := filepath.Join(t.TempDir(), "seed.db")
		db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(seedPath, "foreign_keys(1)", "synchronous(OFF)", "temp_store(MEMORY)"))
		if err != nil {
			migratedFileDBErr = fmt.Errorf("open seed db: %w", err)
			return
		}
		store := &Store{db: db, path: seedPath}
		if err := store.Migrate(); err != nil {
			_ = db.Close()
			migratedFileDBErr = fmt.Errorf("migrate seed db: %w", err)
			return
		}
		if err := db.Close(); err != nil {
			migratedFileDBErr = fmt.Errorf("close seed db: %w", err)
			return
		}
		migratedFileDBImage, migratedFileDBErr = os.ReadFile(seedPath)
	})
	if migratedFileDBErr != nil {
		t.Fatalf("seed migrated db image: %v", migratedFileDBErr)
	}
	return migratedFileDBImage
}

func openSeededFileStore(t *testing.T, filename string) (*Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), filename)
	if err := os.WriteFile(dbPath, migratedFileDBBytes(t), 0o600); err != nil {
		t.Fatalf("write seeded db: %v", err)
	}
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, dbPath
}

// testStoreFile creates a file-backed test store. This avoids in-memory SQLite's
// per-connection database isolation, which breaks nested queries (e.g. ListEnsembles
// iterating ensemble_sessions while fetching mode_assignments on a second connection).
func testStoreFile(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	if err := os.WriteFile(dbPath, migratedFileDBBytes(t), 0o600); err != nil {
		t.Fatalf("write seeded db: %v", err)
	}
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(dbPath, "foreign_keys(1)", "synchronous(OFF)", "temp_store(MEMORY)"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return &Store{db: db, path: dbPath}
}

func TestNewEnsembleStore(t *testing.T) {
	t.Parallel()

	t.Run("nil store returns nil", func(t *testing.T) {
		t.Parallel()
		es := NewEnsembleStore(nil)
		if es != nil {
			t.Fatal("expected nil")
		}
	})

	t.Run("valid store returns non-nil", func(t *testing.T) {
		t.Parallel()
		store := testStore(t)
		es := NewEnsembleStore(store)
		if es == nil {
			t.Fatal("expected non-nil")
		}
	})
}

func TestEnsembleStore_SaveAndGet(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	now := time.Now().UTC().Truncate(time.Second)

	t.Run("save minimal ensemble", func(t *testing.T) {
		session := &EnsembleSession{
			SessionName: "test-session",
			Question:    "What is the answer?",
			Status:      "pending",
			CreatedAt:   now,
		}

		if err := es.SaveEnsemble(session); err != nil {
			t.Fatalf("save: %v", err)
		}

		if session.ID == 0 {
			t.Error("expected non-zero ID after save")
		}
	})

	t.Run("get saved ensemble", func(t *testing.T) {
		got, err := es.GetEnsemble("test-session")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got == nil {
			t.Fatal("expected non-nil result")
		}
		if got.SessionName != "test-session" {
			t.Errorf("SessionName: want %q, got %q", "test-session", got.SessionName)
		}
		if got.Question != "What is the answer?" {
			t.Errorf("Question: want %q, got %q", "What is the answer?", got.Question)
		}
		if got.Status != "pending" {
			t.Errorf("Status: want %q, got %q", "pending", got.Status)
		}
	})

	t.Run("get nonexistent returns nil", func(t *testing.T) {
		got, err := es.GetEnsemble("no-such-session")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if got != nil {
			t.Fatalf("expected nil, got %+v", got)
		}
	})
}

func TestEnsembleStore_SaveWithAssignments(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	now := time.Now().UTC().Truncate(time.Second)

	session := &EnsembleSession{
		SessionName:       "ensemble-with-assignments",
		Question:          "Analyze this code",
		Status:            "collecting",
		PresetUsed:        "three-way",
		SynthesisStrategy: "majority",
		CreatedAt:         now,
		Assignments: []ModeAssignment{
			{
				ModeID:    "creative",
				PaneName:  "cc_1",
				AgentType: "cc",
				Status:    "pending",
			},
			{
				ModeID:     "analytical",
				PaneName:   "cod_1",
				AgentType:  "cod",
				Status:     "completed",
				OutputPath: "/tmp/output.txt",
				AssignedAt: now.Add(-5 * time.Minute),
			},
		},
	}

	if err := es.SaveEnsemble(session); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := es.GetEnsemble("ensemble-with-assignments")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got == nil {
		t.Fatal("expected non-nil")
	}

	if len(got.Assignments) != 2 {
		t.Fatalf("expected 2 assignments, got %d", len(got.Assignments))
	}

	if got.Assignments[0].ModeID != "creative" {
		t.Errorf("assignment[0].ModeID: want %q, got %q", "creative", got.Assignments[0].ModeID)
	}
	if got.Assignments[0].PaneName != "cc_1" {
		t.Errorf("assignment[0].PaneName: want %q, got %q", "cc_1", got.Assignments[0].PaneName)
	}
	if got.Assignments[1].ModeID != "analytical" {
		t.Errorf("assignment[1].ModeID: want %q, got %q", "analytical", got.Assignments[1].ModeID)
	}
	if got.Assignments[1].Status != "completed" {
		t.Errorf("assignment[1].Status: want %q, got %q", "completed", got.Assignments[1].Status)
	}
	if got.Assignments[1].OutputPath != "/tmp/output.txt" {
		t.Errorf("assignment[1].OutputPath: want %q, got %q", "/tmp/output.txt", got.Assignments[1].OutputPath)
	}

	if got.PresetUsed != "three-way" {
		t.Errorf("PresetUsed: want %q, got %q", "three-way", got.PresetUsed)
	}
	if got.SynthesisStrategy != "majority" {
		t.Errorf("SynthesisStrategy: want %q, got %q", "majority", got.SynthesisStrategy)
	}
}

func TestEnsembleStore_SaveUpdatesExisting(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	now := time.Now().UTC().Truncate(time.Second)

	// Save initial version
	session := &EnsembleSession{
		SessionName: "updatable",
		Question:    "First question",
		Status:      "pending",
		CreatedAt:   now,
	}
	if err := es.SaveEnsemble(session); err != nil {
		t.Fatalf("save initial: %v", err)
	}

	// Update with new question and status
	synthTime := now.Add(10 * time.Minute)
	session.Question = "Updated question"
	session.Status = "synthesized"
	session.SynthesizedAt = &synthTime
	session.SynthesisOutput = "The answer is 42."
	if err := es.SaveEnsemble(session); err != nil {
		t.Fatalf("save update: %v", err)
	}

	got, err := es.GetEnsemble("updatable")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Question != "Updated question" {
		t.Errorf("Question: want %q, got %q", "Updated question", got.Question)
	}
	if got.Status != "synthesized" {
		t.Errorf("Status: want %q, got %q", "synthesized", got.Status)
	}
	if got.SynthesizedAt == nil {
		t.Error("SynthesizedAt: want non-nil")
	}
	if got.SynthesisOutput != "The answer is 42." {
		t.Errorf("SynthesisOutput: want %q, got %q", "The answer is 42.", got.SynthesisOutput)
	}
}

func TestEnsembleStore_SaveValidation(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	t.Run("nil session", func(t *testing.T) {
		t.Parallel()
		if err := es.SaveEnsemble(nil); err == nil {
			t.Error("expected error for nil session")
		}
	})

	t.Run("empty session name", func(t *testing.T) {
		t.Parallel()
		if err := es.SaveEnsemble(&EnsembleSession{Question: "q"}); err == nil {
			t.Error("expected error for empty session name")
		}
	})

	t.Run("empty question", func(t *testing.T) {
		t.Parallel()
		if err := es.SaveEnsemble(&EnsembleSession{SessionName: "s"}); err == nil {
			t.Error("expected error for empty question")
		}
	})

	t.Run("nil ensemble store", func(t *testing.T) {
		t.Parallel()
		var nilStore *EnsembleStore
		if err := nilStore.SaveEnsemble(&EnsembleSession{SessionName: "s", Question: "q"}); err == nil {
			t.Error("expected error for nil store")
		}
	})

	t.Run("assignment missing mode_id", func(t *testing.T) {
		t.Parallel()
		err := es.SaveEnsemble(&EnsembleSession{
			SessionName: "bad-assignment",
			Question:    "q",
			Status:      "pending",
			Assignments: []ModeAssignment{
				{PaneName: "cc_1"},
			},
		})
		if err == nil {
			t.Error("expected error for missing mode_id")
		}
	})

	t.Run("assignment missing pane_name", func(t *testing.T) {
		t.Parallel()
		err := es.SaveEnsemble(&EnsembleSession{
			SessionName: "bad-pane",
			Question:    "q",
			Status:      "pending",
			Assignments: []ModeAssignment{
				{ModeID: "creative"},
			},
		})
		if err == nil {
			t.Error("expected error for missing pane_name")
		}
	})
}

func TestEnsembleStore_GetValidation(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	t.Run("empty session name", func(t *testing.T) {
		t.Parallel()
		_, err := es.GetEnsemble("")
		if err == nil {
			t.Error("expected error for empty name")
		}
	})

	t.Run("nil store", func(t *testing.T) {
		t.Parallel()
		var nilStore *EnsembleStore
		_, err := nilStore.GetEnsemble("x")
		if err == nil {
			t.Error("expected error for nil store")
		}
	})
}

func TestEnsembleStore_SaveDefaultsStatus(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	// Assignment with empty status should default to "pending"
	es.SaveEnsemble(&EnsembleSession{
		SessionName: "default-status",
		Question:    "q",
		Status:      "collecting",
		Assignments: []ModeAssignment{
			{ModeID: "m1", PaneName: "p1", AgentType: "cc"}, // no Status set
		},
	})

	got, _ := es.GetEnsemble("default-status")
	if got == nil {
		t.Fatal("expected non-nil")
	}
	if len(got.Assignments) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(got.Assignments))
	}
	if got.Assignments[0].Status != "pending" {
		t.Errorf("Status: want %q (default), got %q", "pending", got.Assignments[0].Status)
	}
}

func TestEnsembleStore_CompletedAtTimestamp(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	now := time.Now().UTC().Truncate(time.Second)
	completed := now.Add(-1 * time.Minute)

	es.SaveEnsemble(&EnsembleSession{
		SessionName: "completed-ts",
		Question:    "q",
		Status:      "done",
		Assignments: []ModeAssignment{
			{
				ModeID:      "m1",
				PaneName:    "p1",
				AgentType:   "cc",
				Status:      "completed",
				AssignedAt:  now.Add(-5 * time.Minute),
				CompletedAt: &completed,
			},
		},
	})

	got, _ := es.GetEnsemble("completed-ts")
	if got == nil {
		t.Fatal("expected non-nil")
	}
	if len(got.Assignments) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(got.Assignments))
	}
	if got.Assignments[0].CompletedAt == nil {
		t.Error("CompletedAt: want non-nil")
	}
}

func TestEnsembleStore_SaveSetsCreatedAt(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	// Save with zero CreatedAt - should auto-fill
	session := &EnsembleSession{
		SessionName: "auto-created",
		Question:    "q",
		Status:      "pending",
	}
	before := time.Now().UTC()
	if err := es.SaveEnsemble(session); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, _ := es.GetEnsemble("auto-created")
	if got == nil {
		t.Fatal("expected non-nil")
	}
	if got.CreatedAt.Before(before.Add(-1 * time.Second)) {
		t.Errorf("CreatedAt too early: %v", got.CreatedAt)
	}
}

func TestEnsembleStore_SaveReplacesAssignments(t *testing.T) {
	t.Parallel()
	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	// Save with 2 assignments
	es.SaveEnsemble(&EnsembleSession{
		SessionName: "replace-test",
		Question:    "q",
		Status:      "collecting",
		Assignments: []ModeAssignment{
			{ModeID: "a", PaneName: "p1", AgentType: "cc"},
			{ModeID: "b", PaneName: "p2", AgentType: "cod"},
		},
	})

	// Re-save with 1 assignment (should replace, not append)
	es.SaveEnsemble(&EnsembleSession{
		SessionName: "replace-test",
		Question:    "q",
		Status:      "done",
		Assignments: []ModeAssignment{
			{ModeID: "c", PaneName: "p3", AgentType: "gmi"},
		},
	})

	got, _ := es.GetEnsemble("replace-test")
	if got == nil {
		t.Fatal("expected non-nil")
	}
	if len(got.Assignments) != 1 {
		t.Fatalf("expected 1 assignment after replace, got %d", len(got.Assignments))
	}
	if got.Assignments[0].ModeID != "c" {
		t.Errorf("ModeID: want %q, got %q", "c", got.Assignments[0].ModeID)
	}
}

func TestEnsembleExecutionConfigMigrationPreservesOlderRuns(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.db.Exec(`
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
		if name >= "031_ensemble_execution_config.sql" {
			continue
		}
		migration, err := ReadMigration(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(migration); err != nil {
			t.Fatalf("apply old migration %s: %v", name, err)
		}
		var version int
		if n, _ := fmt.Sscanf(name, "%03d_", &version); n != 1 {
			t.Fatalf("invalid migration name %q", name)
		}
		if _, err := store.db.Exec("INSERT INTO _migrations (version, name) VALUES (?, ?)", version, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`
		INSERT INTO ensemble_sessions
			(session_name, question, status, synthesis_strategy, created_at, synthesis_output)
		VALUES (?, ?, ?, ?, ?, ?)`,
		"legacy", "Keep the completed analysis", "complete", "manual", time.Now().UTC(), "Saved synthesis"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		INSERT INTO mode_assignments (ensemble_id, mode_id, pane_name, agent_type, status, output_path)
		SELECT id, 'deductive', 'cc_1', 'cc', 'done', '/saved/output.md'
		FROM ensemble_sessions WHERE session_name = 'legacy'`); err != nil {
		t.Fatal(err)
	}

	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	ensembles := NewEnsembleStore(store)
	loaded, err := ensembles.GetEnsemble("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.Question != "Keep the completed analysis" || loaded.SynthesisOutput != "Saved synthesis" {
		t.Fatalf("migration changed legacy analysis: %+v", loaded)
	}
	if len(loaded.Assignments) != 1 || loaded.Assignments[0].OutputPath != "/saved/output.md" {
		t.Fatalf("migration changed legacy assignments: %+v", loaded.Assignments)
	}
	if loaded.BudgetJSON != "" || loaded.SynthesisConfigJSON != "" {
		t.Fatalf("legacy snapshots should be absent: %+v", loaded)
	}

	loaded.BudgetJSON = "{}"
	loaded.SynthesisConfigJSON = `{"strategy":"manual"}`
	if err := ensembles.SaveEnsemble(loaded); err != nil {
		t.Fatal(err)
	}
	reloaded, err := ensembles.GetEnsemble("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.BudgetJSON != loaded.BudgetJSON || reloaded.SynthesisConfigJSON != loaded.SynthesisConfigJSON {
		t.Fatalf("explicit zero configuration lost: %+v", reloaded)
	}
}

func TestEnsembleStore_ListEnsembles(t *testing.T) {
	t.Parallel()

	store := testStoreFile(t)
	es := NewEnsembleStore(store)

	empty, err := es.ListEnsembles()
	if err != nil {
		t.Fatalf("ListEnsembles (empty): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 sessions on empty store, got %d", len(empty))
	}

	t1 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	if err := es.SaveEnsemble(&EnsembleSession{
		SessionName:       "alpha-run",
		Question:          "First run question",
		PresetUsed:        "project-diagnosis",
		Status:            "ready",
		SynthesisStrategy: "consensus",
		CreatedAt:         t1,
		Assignments: []ModeAssignment{
			{ModeID: "deductive", PaneName: "alpha-run__cc_1", AgentType: "cc", Status: "done", OutputPath: "/tmp/a.json"},
		},
	}); err != nil {
		t.Fatalf("SaveEnsemble(alpha-run): %v", err)
	}
	if err := es.SaveEnsemble(&EnsembleSession{
		SessionName:       "beta-run",
		Question:          "Second run question",
		PresetUsed:        "security-review",
		Status:            "complete",
		SynthesisStrategy: "adversarial",
		CreatedAt:         t2,
		SynthesisOutput:   "Consolidated synthesis",
		Assignments: []ModeAssignment{
			{ModeID: "bayesian", PaneName: "beta-run__cod_1", AgentType: "cod", Status: "done", OutputPath: "/tmp/b1.json"},
			{ModeID: "abductive", PaneName: "beta-run__cc_1", AgentType: "cc", Status: "pending"},
		},
	}); err != nil {
		t.Fatalf("SaveEnsemble(beta-run): %v", err)
	}

	listed, err := es.ListEnsembles()
	if err != nil {
		t.Fatalf("ListEnsembles: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 listed ensembles, got %d", len(listed))
	}
	if listed[0].SessionName != "beta-run" || listed[1].SessionName != "alpha-run" {
		t.Fatalf("expected newest-first order [beta-run, alpha-run], got [%s, %s]", listed[0].SessionName, listed[1].SessionName)
	}
	if len(listed[0].Assignments) != 2 || len(listed[1].Assignments) != 1 {
		t.Fatalf("expected assignments hydrated per session, got %+v / %+v", listed[0].Assignments, listed[1].Assignments)
	}
}
