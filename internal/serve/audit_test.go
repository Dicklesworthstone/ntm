package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

func TestAuditStore_Record(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		JSONLPath:       filepath.Join(tmpDir, "audit.jsonl"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	}

	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	// Record an audit entry
	rec := &AuditRecord{
		RequestID:  "req-123",
		UserID:     "user-456",
		Role:       RoleOperator,
		Action:     AuditActionCreate,
		Resource:   "session",
		ResourceID: "sess-789",
		Method:     "POST",
		Path:       "/api/v1/sessions",
		StatusCode: 201,
		Duration:   42,
		SessionID:  "sess-789",
		RemoteAddr: "127.0.0.1:54321",
		UserAgent:  "TestAgent/1.0",
	}

	if err := store.Record(rec); err != nil {
		t.Fatalf("Record error: %v", err)
	}

	// Verify JSONL file was written
	data, err := os.ReadFile(cfg.JSONLPath)
	if err != nil {
		t.Fatalf("read jsonl error: %v", err)
	}
	if len(data) == 0 {
		t.Error("jsonl file is empty")
	}

	// Parse the JSONL record
	var parsed AuditRecord
	if err := json.Unmarshal(data[:len(data)-1], &parsed); err != nil {
		t.Fatalf("parse jsonl error: %v", err)
	}
	if parsed.RequestID != "req-123" {
		t.Errorf("parsed.RequestID = %q, want %q", parsed.RequestID, "req-123")
	}
	if parsed.Action != AuditActionCreate {
		t.Errorf("parsed.Action = %q, want %q", parsed.Action, AuditActionCreate)
	}
}

func TestAuditStore_JSONLOnlySchedulesRetentionCleanup(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	jsonlPath := filepath.Join(tmpDir, "audit.jsonl")
	store, err := NewAuditStore(AuditStoreConfig{
		JSONLPath:       jsonlPath,
		Retention:       24 * time.Hour,
		CleanupInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	// Keep the test small while exercising the periodic cleanup path rather
	// than calling cleanup() directly.
	store.maxBytes = 1
	if err := store.Record(&AuditRecord{Action: AuditActionCreate, Resource: "sessions"}); err != nil {
		t.Fatalf("Record error: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		entries, readErr := os.ReadDir(tmpDir)
		if readErr != nil {
			t.Fatalf("ReadDir: %v", readErr)
		}
		for _, entry := range entries {
			if entry.Name() != "audit.jsonl" && strings.HasPrefix(entry.Name(), "audit.") && strings.HasSuffix(entry.Name(), ".jsonl") {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("JSONL-only audit store never rotated its configured audit log")
}

func TestAuditStore_RecordCountsUnavailableConfiguredJSONLSink(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store, err := NewAuditStore(AuditStoreConfig{
		JSONLPath:       filepath.Join(tmpDir, "audit.jsonl"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	store.appendMu.Lock()
	store.mu.Lock()
	if err := store.jsonlFile.Close(); err != nil {
		store.mu.Unlock()
		store.appendMu.Unlock()
		t.Fatalf("close JSONL sink: %v", err)
	}
	store.jsonlFile = nil
	store.mu.Unlock()
	store.appendMu.Unlock()

	if err := store.Record(&AuditRecord{Action: AuditActionCreate, Resource: "sessions"}); err != nil {
		t.Fatalf("Record error: %v", err)
	}
	if got := store.writeFailures.Load(); got != 1 {
		t.Fatalf("WriteFailures() = %d, want 1 for an unavailable configured JSONL sink", got)
	}
}

func TestAuditStore_Retention(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       1 * time.Millisecond, // Very short retention
		CleanupInterval: 24 * time.Hour,       // Don't run auto-cleanup
	}

	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	// Record an entry
	rec := &AuditRecord{
		Timestamp:  time.Now().Add(-time.Hour), // Old record
		RequestID:  "old-req",
		UserID:     "user",
		Role:       RoleViewer,
		Action:     AuditActionExecute,
		Resource:   "test",
		Method:     "GET",
		Path:       "/test",
		StatusCode: 200,
		Duration:   0,
		RemoteAddr: "127.0.0.1",
	}
	if err := store.Record(rec); err != nil {
		t.Fatalf("Record error: %v", err)
	}

	// Verify record exists
	if got := countAuditRows(t, store); got != 1 {
		t.Fatalf("expected 1 record before cleanup, got %d", got)
	}

	// Run cleanup manually
	store.cleanup()

	// Verify record was removed
	if got := countAuditRows(t, store); got != 0 {
		t.Errorf("expected 0 records after cleanup, got %d", got)
	}
}

func TestInferAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   AuditAction
	}{
		{"POST", AuditActionCreate},
		{"PUT", AuditActionUpdate},
		{"PATCH", AuditActionUpdate},
		{"DELETE", AuditActionDelete},
		{"GET", AuditActionExecute},
		{"OPTIONS", AuditActionExecute},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			got := inferAction(tt.method)
			if got != tt.want {
				t.Errorf("inferAction(%q) = %q, want %q", tt.method, got, tt.want)
			}
		})
	}
}

func TestInferResource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want string
	}{
		{"/api/v1/sessions", "sessions"},
		{"/api/v1/sessions/123", "sessions"},
		{"/api/v1/agents/a1/status", "agents"},
		{"/api/v1/jobs", "jobs"},
		{"/api/sessions", "sessions"},
		{"/api/health", "health"},
		{"/other", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := inferResource(tt.path)
			if got != tt.want {
				t.Errorf("inferResource(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestIsMutatingMethod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   bool
	}{
		{"GET", false},
		{"HEAD", false},
		{"OPTIONS", false},
		{"POST", true},
		{"PUT", true},
		{"PATCH", true},
		{"DELETE", true},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			got := isMutatingMethod(tt.method)
			if got != tt.want {
				t.Errorf("isMutatingMethod(%q) = %v, want %v", tt.method, got, tt.want)
			}
		})
	}
}

func TestSplitPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want []string
	}{
		{"/api/v1/sessions", []string{"api", "v1", "sessions"}},
		{"/api/v1/sessions/123/agents", []string{"api", "v1", "sessions", "123", "agents"}},
		{"/", nil},
		{"", nil},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := splitPath(tt.path)
			if len(got) != len(tt.want) {
				t.Errorf("splitPath(%q) = %v (len %d), want %v (len %d)", tt.path, got, len(got), tt.want, len(tt.want))
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("splitPath(%q)[%d] = %q, want %q", tt.path, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestDefaultAuditStoreConfig(t *testing.T) {
	t.Parallel()
	dataDir := "/tmp/test-data"
	cfg := DefaultAuditStoreConfig(dataDir)

	expectedDBPath := filepath.Join(dataDir, "audit.db")
	if cfg.DBPath != expectedDBPath {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, expectedDBPath)
	}

	expectedJSONLPath := filepath.Join(dataDir, "audit.jsonl")
	if cfg.JSONLPath != expectedJSONLPath {
		t.Errorf("JSONLPath = %q, want %q", cfg.JSONLPath, expectedJSONLPath)
	}

	expectedRetention := 90 * 24 * time.Hour
	if cfg.Retention != expectedRetention {
		t.Errorf("Retention = %v, want %v", cfg.Retention, expectedRetention)
	}

	expectedCleanupInterval := 24 * time.Hour
	if cfg.CleanupInterval != expectedCleanupInterval {
		t.Errorf("CleanupInterval = %v, want %v", cfg.CleanupInterval, expectedCleanupInterval)
	}
}

func TestSetAuditAction(t *testing.T) {
	t.Parallel()
	// Create a request with audit context
	req := httptest.NewRequest("POST", "/api/v1/test", nil)

	// Set audit context on the request
	ac := &AuditContext{}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyAudit, ac))

	// Set action
	SetAuditAction(req, AuditActionApprove)

	if ac.Action != AuditActionApprove {
		t.Errorf("Action = %q, want %q", ac.Action, AuditActionApprove)
	}
}

func TestSetAuditAction_NilContext(t *testing.T) {
	t.Parallel()
	// Create a request without audit context
	req := httptest.NewRequest("GET", "/api/v1/test", nil)

	// Should not panic when context is nil
	SetAuditAction(req, AuditActionExecute)
	// No assertion needed - just verify no panic
}

func TestNewAuditStore_DefaultRetentionValues(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       0,  // Should default to 90 days
		CleanupInterval: -1, // Should default to 24h
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	if store.retention != 90*24*time.Hour {
		t.Errorf("retention = %v, want 90 days", store.retention)
	}
}

func TestNewAuditStore_UsesSingleSQLiteConnection(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store, err := NewAuditStore(AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	if store.db == nil {
		t.Fatal("expected sqlite db to be configured")
	}

	stats := store.db.Stats()
	if stats.MaxOpenConnections != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1", stats.MaxOpenConnections)
	}
}

func TestNewAuditStore_DBOnly(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
		// No JSONLPath
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	if store.db == nil {
		t.Error("db should not be nil")
	}
	if store.jsonlFile != nil {
		t.Error("jsonlFile should be nil when no JSONLPath")
	}

	// Recording should still work (just DB, no JSONL)
	rec := &AuditRecord{
		RequestID:  "req-db-only",
		UserID:     "user",
		Role:       RoleViewer,
		Action:     AuditActionExecute,
		Resource:   "test",
		Method:     "GET",
		Path:       "/test",
		StatusCode: 200,
		RemoteAddr: "127.0.0.1",
	}
	if err := store.Record(rec); err != nil {
		t.Fatalf("Record error: %v", err)
	}
	if got := countAuditRows(t, store); got != 1 {
		t.Errorf("expected 1 record, got %d", got)
	}
}

// countAuditRows counts persisted audit records directly; the exported Query
// method was removed as dead code.
func countAuditRows(t *testing.T, store *AuditStore) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM audit_records`).Scan(&n); err != nil {
		t.Fatalf("count audit records: %v", err)
	}
	return n
}

func TestNewAuditStore_JSONLOnly(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		JSONLPath:       filepath.Join(tmpDir, "audit.jsonl"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
		// No DBPath
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	if store.db != nil {
		t.Error("db should be nil when no DBPath")
	}
	if store.jsonlFile == nil {
		t.Error("jsonlFile should not be nil")
	}

	// Recording should still work (just JSONL, no DB)
	rec := &AuditRecord{
		RequestID:  "req-jsonl-only",
		UserID:     "user",
		Role:       RoleViewer,
		Action:     AuditActionExecute,
		Resource:   "test",
		Method:     "GET",
		Path:       "/test",
		StatusCode: 200,
		RemoteAddr: "127.0.0.1",
	}
	if err := store.Record(rec); err != nil {
		t.Fatalf("Record error: %v", err)
	}

	data, _ := os.ReadFile(cfg.JSONLPath)
	if len(data) == 0 {
		t.Error("JSONL file should have content")
	}
}

func TestAuditStore_CleanupNilDB(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		JSONLPath:       filepath.Join(tmpDir, "audit.jsonl"),
		Retention:       time.Millisecond,
		CleanupInterval: time.Hour,
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}
	defer store.Close()

	// cleanup with nil db should not panic
	store.cleanup()
}

func TestAuditStore_Close_DBOnly(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}

	// Close with only DB (no JSONL file)
	if err := store.Close(); err != nil {
		t.Errorf("Close error: %v", err)
	}
}

func TestAuditStore_Close_Idempotent(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := AuditStoreConfig{
		DBPath:          filepath.Join(tmpDir, "audit.db"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	}
	store, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore error: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("first Close error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close error: %v", err)
	}
}

func TestAuditContextFromRequest_NilContext(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest("GET", "/test", nil)

	// Should return nil when no audit context is set
	ac := AuditContextFromRequest(req)
	if ac != nil {
		t.Error("Expected nil audit context from request without context")
	}
}

func TestAuditContextFromRequest_WithContext(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest("GET", "/test", nil)
	expected := &AuditContext{
		Resource:   "test",
		ResourceID: "123",
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyAudit, expected))

	ac := AuditContextFromRequest(req)
	if ac != expected {
		t.Error("Expected audit context from request")
	}
	if ac.Resource != "test" {
		t.Errorf("Resource = %q, want %q", ac.Resource, "test")
	}
}

// bd-w8uwo: cleanup() returned early when no SQLite DB was configured and only
// ever issued a DELETE against the database, so the JSONL sink was never
// rotated or truncated despite Retention being documented as "how long to keep
// audit records".
func TestAuditStore_RotatesAndPrunesJSONL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jsonlPath := filepath.Join(dir, "audit.jsonl")

	store, err := NewAuditStore(AuditStoreConfig{
		JSONLPath: jsonlPath,
		Retention: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Grow the active log past the rotation threshold.
	big := make([]byte, maxJSONLBytes+1024)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(jsonlPath, big, 0644); err != nil {
		t.Fatalf("seed oversized log: %v", err)
	}

	store.cleanupJSONL()

	// The active path must exist again and be small, and a rotated segment
	// must be alongside it.
	info, err := os.Stat(jsonlPath)
	if err != nil {
		t.Fatalf("active audit log missing after rotation: %v", err)
	}
	if info.Size() >= maxJSONLBytes {
		t.Fatalf("active log was not rotated (size=%d)", info.Size())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	rotated := ""
	for _, e := range entries {
		if e.Name() != "audit.jsonl" && strings.HasSuffix(e.Name(), ".jsonl") {
			rotated = e.Name()
		}
	}
	if rotated == "" {
		t.Fatalf("no rotated segment was produced; entries=%v", entries)
	}

	// Auditing must keep working through a rotation.
	if err := store.Record(&AuditRecord{Action: AuditActionCreate, Resource: "sessions"}); err != nil {
		t.Fatalf("Record after rotation: %v", err)
	}
	if store.writeFailures.Load() != 0 {
		t.Fatalf("write failures after rotation = %d, want 0", store.writeFailures.Load())
	}
	after, err := os.ReadFile(jsonlPath)
	if err != nil || len(after) == 0 {
		t.Fatalf("record did not reach the reopened log (len=%d err=%v)", len(after), err)
	}

	// A rotated segment older than the retention window is pruned.
	stale := filepath.Join(dir, rotated)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	store.cleanupJSONL()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("rotated segment past retention survived (err=%v)", err)
	}
	// The active log is never pruned, however old it looks.
	if _, err := os.Stat(jsonlPath); err != nil {
		t.Fatalf("active log was pruned: %v", err)
	}
}

// Unrelated files in the audit directory must not be deleted by pruning.
func TestAuditStore_PruneLeavesUnrelatedFilesAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jsonlPath := filepath.Join(dir, "audit.jsonl")

	store, err := NewAuditStore(AuditStoreConfig{JSONLPath: jsonlPath, Retention: time.Hour})
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bystander := filepath.Join(dir, "notes.jsonl")
	if err := os.WriteFile(bystander, []byte("{}\n"), 0644); err != nil {
		t.Fatalf("write bystander: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(bystander, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	store.cleanupJSONL()

	if _, err := os.Stat(bystander); err != nil {
		t.Fatalf("an unrelated .jsonl file was deleted by audit pruning: %v", err)
	}
}

// Two rotations inside the same second must not collide: the timestamp has
// one-second resolution, so a naive name would make os.Rename OVERWRITE the
// earlier segment and destroy audit records.
func TestRotatedSegmentPath_NeverCollides(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)

	first := rotatedSegmentPath(path, now)
	if err := os.WriteFile(first, []byte("first\n"), 0644); err != nil {
		t.Fatalf("write first segment: %v", err)
	}

	second := rotatedSegmentPath(path, now)
	if second == first {
		t.Fatalf("two rotations in the same second produced the same name %q; the first segment would be overwritten", first)
	}
	if err := os.WriteFile(second, []byte("second\n"), 0644); err != nil {
		t.Fatalf("write second segment: %v", err)
	}

	// The original must still be intact.
	data, err := os.ReadFile(first)
	if err != nil || string(data) != "first\n" {
		t.Fatalf("first segment = (%q, %v), want it untouched", data, err)
	}
}

// Records written concurrently with a rotation must all land somewhere. The
// writer used to snapshot the file handle BEFORE taking appendMu, so a
// rotation could close that handle underneath it and the record was lost.
func TestAuditStore_ConcurrentWritesSurviveRotation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jsonlPath := filepath.Join(dir, "audit.jsonl")

	store, err := NewAuditStore(AuditStoreConfig{JSONLPath: jsonlPath, Retention: time.Hour})
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const writers = 8
	const perWriter = 25
	var wg sync.WaitGroup
	var start sync.WaitGroup
	start.Add(1)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			start.Wait()
			for i := 0; i < perWriter; i++ {
				_ = store.Record(&AuditRecord{
					Action:   AuditActionCreate,
					Resource: "sessions",
					UserID:   fmt.Sprintf("w%d-%d", w, i),
				})
			}
		}(w)
	}

	// Rotate continuously while the writers run. A tiny threshold makes every
	// call rotate, which is the point: maximize the window in which a writer
	// could be holding a handle that rotation is about to close.
	store.maxBytes = 1
	wg.Add(1)
	go func() {
		defer wg.Done()
		start.Wait()
		for i := 0; i < 40; i++ {
			if err := store.rotateJSONLIfLarge(jsonlPath); err != nil {
				t.Errorf("rotate: %v", err)
			}
		}
	}()

	start.Done()
	wg.Wait()

	if got := store.writeFailures.Load(); got != 0 {
		t.Fatalf("write failures = %d, want 0 — records were lost across rotation", got)
	}

	// Every record must be findable across the active log plus all segments.
	total := 0
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) != "" {
				total++
			}
		}
	}
	if want := writers * perWriter; total != want {
		t.Fatalf("found %d audit records across all segments, want %d — records were lost or duplicated by rotation", total, want)
	}
}

// rotatedSegmentPath must terminate even when the directory cannot be read.
// An unbounded search spins forever on a persistent non-NotExist Lstat error —
// while holding both appendMu and mu, which would wedge every request that
// records an audit entry, not just rotation.
func TestRotatedSegmentPath_TerminatesWhenTheDirectoryIsUnreadable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Remove search permission so Lstat inside it fails with EACCES, not ENOENT.
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	done := make(chan string, 1)
	go func() {
		done <- rotatedSegmentPath(filepath.Join(locked, "audit.jsonl"), time.Now().UTC())
	}()

	select {
	case got := <-done:
		if got == "" {
			t.Fatal("rotatedSegmentPath returned an empty name")
		}
		if !strings.HasSuffix(got, ".jsonl") {
			t.Fatalf("rotatedSegmentPath = %q, want a .jsonl segment name", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rotatedSegmentPath did not terminate on an unreadable directory; it holds appendMu and mu while spinning")
	}
}

func TestAuditStoreQueryFiltersPaginationAndMissingDB(t *testing.T) {
	t.Parallel()
	// 1. QueryAuditDBFile on non-existent DB returns non-nil empty slice without creating files.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	missingDB := filepath.Join(missingDir, "audit.db")
	missingRecs, missingTotal, err := QueryAuditDBFile(context.Background(), missingDB, AuditFilter{})
	if err != nil {
		t.Fatalf("QueryAuditDBFile(missing): %v", err)
	}
	if missingRecs == nil || len(missingRecs) != 0 || missingTotal != 0 {
		t.Fatalf("QueryAuditDBFile(missing) = (%v, %d), want non-nil [], 0", missingRecs, missingTotal)
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("QueryAuditDBFile created missing directory %s (stat err=%v)", missingDir, statErr)
	}

	// 2. JSONL-only store (nil db) returns non-nil empty slice.
	jsonlOnlyDir := t.TempDir()
	jsonlOnlyStore, err := NewAuditStore(AuditStoreConfig{
		JSONLPath: filepath.Join(jsonlOnlyDir, "audit.jsonl"),
		Retention: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore(jsonlOnly): %v", err)
	}
	t.Cleanup(func() { _ = jsonlOnlyStore.Close() })

	nilDBRecs, nilDBTotal, err := jsonlOnlyStore.Query(nil, AuditFilter{})
	if err != nil {
		t.Fatalf("jsonlOnlyStore.Query: %v", err)
	}
	if nilDBRecs == nil || len(nilDBRecs) != 0 || nilDBTotal != 0 {
		t.Fatalf("jsonlOnlyStore.Query = (%v, %d), want non-nil [], 0", nilDBRecs, nilDBTotal)
	}

	// 3. Seed SQLite audit store with multiple records and verify all filters + pagination + 19 columns.
	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "audit.db")
	store, err := NewAuditStore(AuditStoreConfig{
		DBPath:          dbPath,
		JSONLPath:       filepath.Join(dbDir, "audit.jsonl"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore(db): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	baseTS := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	fixtures := []AuditRecord{
		{
			Timestamp:  baseTS,
			RequestID:  "req-1",
			UserID:     "alice",
			Role:       RoleOperator,
			Action:     AuditActionCreate,
			Resource:   "sessions",
			ResourceID: "proj-alpha",
			Method:     "POST",
			Path:       "/api/v1/sessions",
			StatusCode: 201,
			Duration:   15,
			SessionID:  "proj-alpha",
			PaneID:     "%1",
			AgentID:    "cc_1",
			Details:    "created session alpha",
			RemoteAddr: "127.0.0.1:40001",
			UserAgent:  "NTM-Test/1.0",
			ApprovalID: "appr-1",
		},
		{
			Timestamp:  baseTS.Add(10 * time.Minute),
			RequestID:  "req-2",
			UserID:     "bob",
			Role:       RoleAdmin,
			Action:     AuditActionApprove,
			Resource:   "approvals",
			ResourceID: "appr-2",
			Method:     "POST",
			Path:       "/api/v1/approvals/appr-2/approve",
			StatusCode: 200,
			Duration:   8,
			SessionID:  "proj-alpha",
			PaneID:     "%2",
			AgentID:    "cod_1",
			Details:    "approved action",
			RemoteAddr: "127.0.0.1:40002",
			UserAgent:  "NTM-Test/1.0",
			ApprovalID: "appr-2",
		},
		{
			Timestamp:  baseTS.Add(20 * time.Minute),
			RequestID:  "req-3",
			UserID:     "alice",
			Role:       RoleOperator,
			Action:     AuditActionDelete,
			Resource:   "sessions",
			ResourceID: "proj-beta",
			Method:     "DELETE",
			Path:       "/api/v1/sessions/proj-beta",
			StatusCode: 204,
			Duration:   21,
			SessionID:  "proj-beta",
			RemoteAddr: "127.0.0.1:40003",
		},
		{
			Timestamp:  baseTS.Add(30 * time.Minute),
			RequestID:  "req-4",
			UserID:     "alice",
			Role:       RoleOperator,
			Action:     AuditActionExecute,
			Resource:   "panes",
			ResourceID: "proj-alpha:1",
			Method:     "POST",
			Path:       "/api/v1/sessions/proj-alpha/panes/1/send",
			StatusCode: 200,
			Duration:   11,
			SessionID:  "proj-alpha",
			PaneID:     "%1",
			AgentID:    "cc_1",
			Details:    "sent prompt",
			RemoteAddr: "127.0.0.1:40004",
			UserAgent:  "NTM-Test/2.0",
		},
	}

	for i := range fixtures {
		rec := fixtures[i]
		if err := store.Record(&rec); err != nil {
			t.Fatalf("Record(%d): %v", i, err)
		}
	}

	// Unfiltered newest-first + pagination
	page1, total, err := store.Query(context.Background(), AuditFilter{Limit: 2, Offset: 0})
	if err != nil {
		t.Fatalf("Query page1: %v", err)
	}
	if total != 4 || len(page1) != 2 {
		t.Fatalf("page1 len=%d total=%d, want len=2 total=4", len(page1), total)
	}
	if page1[0].RequestID != "req-4" || page1[1].RequestID != "req-3" {
		t.Fatalf("page1 order = [%s, %s], want [req-4, req-3]", page1[0].RequestID, page1[1].RequestID)
	}

	page2, total2, err := store.Query(context.Background(), AuditFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("Query page2: %v", err)
	}
	if total2 != 4 || len(page2) != 2 || page2[0].RequestID != "req-2" || page2[1].RequestID != "req-1" {
		t.Fatalf("page2 = %+v (total=%d), want [req-2, req-1] total=4", page2, total2)
	}

	// Verify all 19 columns round-tripped on req-1
	got1 := page2[1]
	if got1.ID <= 0 || !got1.Timestamp.Equal(baseTS) || got1.UserID != "alice" || got1.Role != RoleOperator ||
		got1.Action != AuditActionCreate || got1.Resource != "sessions" || got1.ResourceID != "proj-alpha" ||
		got1.Method != "POST" || got1.Path != "/api/v1/sessions" || got1.StatusCode != 201 || got1.Duration != 15 ||
		got1.SessionID != "proj-alpha" || got1.PaneID != "%1" || got1.AgentID != "cc_1" ||
		got1.Details != "created session alpha" || got1.RemoteAddr != "127.0.0.1:40001" ||
		got1.UserAgent != "NTM-Test/1.0" || got1.ApprovalID != "appr-1" {
		t.Fatalf("req-1 19-column round-trip mismatch: %+v", got1)
	}

	// Filter combinations
	byUserAction, totalUA, err := store.Query(context.Background(), AuditFilter{
		UserID: "alice",
		Action: AuditActionDelete,
	})
	if err != nil || totalUA != 1 || len(byUserAction) != 1 || byUserAction[0].RequestID != "req-3" {
		t.Fatalf("filter UserID+Action = (%+v, %d, %v), want req-3", byUserAction, totalUA, err)
	}

	byApproval, totalAppr, err := store.Query(context.Background(), AuditFilter{ApprovalID: "appr-2"})
	if err != nil || totalAppr != 1 || len(byApproval) != 1 || byApproval[0].UserID != "bob" {
		t.Fatalf("filter ApprovalID = (%+v, %d, %v), want bob/appr-2", byApproval, totalAppr, err)
	}

	byTimeWindow, totalWin, err := store.Query(context.Background(), AuditFilter{
		SessionID: "proj-alpha",
		Since:     baseTS.Add(5 * time.Minute),
		Until:     baseTS.Add(25 * time.Minute),
	})
	if err != nil || totalWin != 1 || len(byTimeWindow) != 1 || byTimeWindow[0].RequestID != "req-2" {
		t.Fatalf("filter SessionID+Since+Until = (%+v, %d, %v), want req-2", byTimeWindow, totalWin, err)
	}

	// Read-only QueryAuditDBFile against existing WAL DB
	roRecs, roTotal, err := QueryAuditDBFile(context.Background(), dbPath, AuditFilter{
		Resource:  "panes",
		RequestID: "req-4",
	})
	if err != nil || roTotal != 1 || len(roRecs) != 1 || roRecs[0].RequestID != "req-4" {
		t.Fatalf("QueryAuditDBFile(existing) = (%+v, %d, %v), want req-4", roRecs, roTotal, err)
	}

	// Empty match marshals as [] not null
	emptyRecs, emptyTotal, err := store.Query(context.Background(), AuditFilter{UserID: "nobody"})
	if err != nil || emptyTotal != 0 || emptyRecs == nil {
		t.Fatalf("empty match = (%v, %d, %v), want non-nil [], 0", emptyRecs, emptyTotal, err)
	}
	rawJSON, _ := json.Marshal(emptyRecs)
	if string(rawJSON) != "[]" {
		t.Fatalf("empty match JSON = %s, want []", rawJSON)
	}
}

func TestAuditStore_CloseConcurrentWithRecord(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	store, err := NewAuditStore(AuditStoreConfig{
		JSONLPath:       filepath.Join(tmpDir, "audit.jsonl"),
		Retention:       24 * time.Hour,
		CleanupInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < 40; i++ {
				_ = store.Record(&AuditRecord{
					RequestID:  fmt.Sprintf("req-%d-%d", worker, i),
					UserID:     "alice",
					Role:       RoleAdmin,
					Action:     AuditActionExecute,
					Resource:   "workflows",
					Method:     "POST",
					Path:       "/api/v1/workflows/test/run",
					StatusCode: 202,
				})
			}
		}(g)
	}

	close(start)
	time.Sleep(2 * time.Millisecond)
	if err := store.Close(); err != nil {
		t.Fatalf("AuditStore.Close during concurrent Record: %v", err)
	}
	wg.Wait()
}

// GET /api/v1/audit?approval_id= and `ntm audit http --approval-id` filtered on
// a column the audit middleware never wrote, so they matched nothing (bd-9uqso).
// Drive approval decisions through the router New builds around a real audit
// store, as `ntm serve` does, then query each approval's trail by its ID.
func TestAuditApprovalIDRecordedForApprovalDecisionsThroughRouter(t *testing.T) {
	setForceReleasePolicy(t, "approval")
	stateStore := openFastMigratedMemoryStore(t)
	t.Cleanup(func() { _ = stateStore.Close() })
	auditStore, err := NewAuditStore(DefaultAuditStoreConfig(t.TempDir()))
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = auditStore.Close() })
	project, err := ResolveProjectDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{
		EventBus:   events.NewEventBus(100),
		StateStore: stateStore,
		AuditStore: auditStore,
		ProjectDir: project,
	})
	t.Cleanup(srv.Stop)
	// Agent Mail is the only fixture. Routing, RBAC, the audit middleware and
	// the approval engine are the ones `ntm serve` runs.
	srv.mailClient = newReservationProjectClient(t, map[string]int{project: 1}, nil)
	router := srv.Router()

	as := func(user, method, target string, body any) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		t.Setenv("NTM_USER", user)
		return doServeJSONRequest(t, router, method, target, body)
	}
	const releasePath = "/api/v1/reservations/17/force-release"
	releaseBody := map[string]any{"agent_name": "RedStone", "note": "holder crashed"}

	// Force-release: the approval ID comes from the gate decision, not the route.
	rec, decoded := as("alice", http.MethodPost, releasePath, releaseBody)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("force-release before approval: %d %s", rec.Code, rec.Body)
	}
	releaseID := forceReleaseResponseApprovalID(t, decoded)
	approvePath := "/api/v1/approvals/" + releaseID + "/approve"
	if rec, _ = as("alice", http.MethodPost, approvePath, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("self-approval of an SLB request: %d %s", rec.Code, rec.Body)
	}
	if rec, _ = as("bob", http.MethodPost, approvePath, nil); rec.Code != http.StatusOK {
		t.Fatalf("second-operator approval: %d %s", rec.Code, rec.Body)
	}
	if rec, decoded = as("alice", http.MethodPost, releasePath, releaseBody); rec.Code != http.StatusOK || decoded["force_released"] != true {
		t.Fatalf("approved force-release: %d %s", rec.Code, rec.Body)
	}

	// Request and deny: the ID is minted by the request and routed on deny.
	rec, decoded = as("alice", http.MethodPost, "/api/v1/approvals/request", map[string]any{"action": "deploy", "resource": "prod"})
	if rec.Code != http.StatusOK {
		t.Fatalf("approval request: %d %s", rec.Code, rec.Body)
	}
	requestID, _ := decoded["id"].(string)
	if requestID == "" {
		t.Fatalf("approval request returned no id: %s", rec.Body)
	}
	denyPath := "/api/v1/approvals/" + requestID + "/deny"
	if rec, _ = as("bob", http.MethodPost, denyPath, map[string]any{"reason": "not today"}); rec.Code != http.StatusOK {
		t.Fatalf("deny: %d %s", rec.Code, rec.Body)
	}

	trail := func(approvalID string) []string {
		t.Helper()
		rec, payload := doServeJSONRequest(t, router, http.MethodGet, "/api/v1/audit?approval_id="+url.QueryEscape(approvalID), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/audit?approval_id=%s: %d %s", approvalID, rec.Code, rec.Body)
		}
		records, _ := payload["records"].([]any)
		if payload["total_matches"] != float64(len(records)) {
			t.Fatalf("approval %s: total_matches=%v for %d records", approvalID, payload["total_matches"], len(records))
		}
		got := make([]string, 0, len(records))
		for _, raw := range records {
			record, _ := raw.(map[string]any)
			if record["approval_id"] != approvalID {
				t.Fatalf("filter by %s returned a record for %v: %+v", approvalID, record["approval_id"], record)
			}
			got = append(got, fmt.Sprintf("%v %v %v", record["method"], record["path"], record["status_code"]))
		}
		sort.Strings(got)
		return got
	}

	wantRelease := []string{
		"POST " + approvePath + " 200",
		"POST " + approvePath + " 403",
		"POST " + releasePath + " 200",
		"POST " + releasePath + " 403",
	}
	if got := trail(releaseID); strings.Join(got, "\n") != strings.Join(wantRelease, "\n") {
		t.Fatalf("audit trail for force-release approval %s:\n got %q\nwant %q", releaseID, got, wantRelease)
	}
	wantRequest := []string{
		"POST " + denyPath + " 200",
		"POST /api/v1/approvals/request 200",
	}
	if got := trail(requestID); strings.Join(got, "\n") != strings.Join(wantRequest, "\n") {
		t.Fatalf("audit trail for approval %s:\n got %q\nwant %q", requestID, got, wantRequest)
	}
}

// A decision refused by RBAC never reaches the approval handler, so only the
// routed {id} can name the approval in its audit record.
func TestAuditApprovalIDRecordedWhenRBACRefusesDecision(t *testing.T) {
	t.Parallel()
	stateStore := openFastMigratedMemoryStore(t)
	t.Cleanup(func() { _ = stateStore.Close() })
	auditStore, err := NewAuditStore(DefaultAuditStoreConfig(t.TempDir()))
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = auditStore.Close() })
	srv := New(Config{
		EventBus:   events.NewEventBus(100),
		StateStore: stateStore,
		AuditStore: auditStore,
		ProjectDir: t.TempDir(),
		Auth:       AuthConfig{Mode: AuthModeAPIKey, APIKey: "viewer-key", Role: RoleViewer},
	})
	t.Cleanup(srv.Stop)

	const approvalID = "apr-viewer-attempt"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/"+approvalID+"/approve", nil)
	req.Header.Set("X-API-Key", "viewer-key")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer approve: %d %s, want 403 from RBAC", rec.Code, rec.Body)
	}

	records, total, err := auditStore.Query(context.Background(), AuditFilter{ApprovalID: approvalID})
	if err != nil {
		t.Fatalf("Query by approval_id: %v", err)
	}
	if total != 1 || len(records) != 1 || records[0].StatusCode != http.StatusForbidden || records[0].Role != RoleViewer {
		t.Fatalf("refused decision on %s not in its audit trail: total=%d records=%+v", approvalID, total, records)
	}
	if records[0].Action != AuditActionApprove {
		t.Fatalf("refused approve on %s recorded as action %q, want %q", approvalID, records[0].Action, AuditActionApprove)
	}
}

// Every approve and deny was recorded under the POST default, action=create,
// so GET /api/v1/audit?action=approve|deny matched nothing (bd-vl313). Decide
// approvals through the router `ntm serve` builds around a real audit store,
// then query the trail by each action.
func TestAuditActionRecordedForApprovalDecisionsThroughRouter(t *testing.T) {
	stateStore := openFastMigratedMemoryStore(t)
	t.Cleanup(func() { _ = stateStore.Close() })
	auditStore, err := NewAuditStore(DefaultAuditStoreConfig(t.TempDir()))
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	t.Cleanup(func() { _ = auditStore.Close() })
	srv := New(Config{
		EventBus:   events.NewEventBus(100),
		StateStore: stateStore,
		AuditStore: auditStore,
		ProjectDir: t.TempDir(),
	})
	t.Cleanup(srv.Stop)
	router := srv.Router()

	as := func(user, target string, body any) map[string]any {
		t.Helper()
		t.Setenv("NTM_USER", user)
		rec, decoded := doServeJSONRequest(t, router, http.MethodPost, target, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s as %s: %d %s", target, user, rec.Code, rec.Body)
		}
		return decoded
	}
	request := func(action string) string {
		t.Helper()
		decoded := as("alice", "/api/v1/approvals/request", map[string]any{"action": action, "resource": "prod"})
		id, _ := decoded["id"].(string)
		if id == "" {
			t.Fatalf("approval request returned no id: %+v", decoded)
		}
		return id
	}
	approvePath := "/api/v1/approvals/" + request("deploy") + "/approve"
	denyPath := "/api/v1/approvals/" + request("restart") + "/deny"
	as("bob", approvePath, nil)
	as("bob", denyPath, map[string]any{"reason": "not today"})

	byAction := func(action AuditAction) []string {
		t.Helper()
		rec, payload := doServeJSONRequest(t, router, http.MethodGet, "/api/v1/audit?action="+url.QueryEscape(string(action)), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/audit?action=%s: %d %s", action, rec.Code, rec.Body)
		}
		records, _ := payload["records"].([]any)
		if payload["total_matches"] != float64(len(records)) {
			t.Fatalf("action %s: total_matches=%v for %d records", action, payload["total_matches"], len(records))
		}
		got := make([]string, 0, len(records))
		for _, raw := range records {
			record, _ := raw.(map[string]any)
			if record["action"] != string(action) {
				t.Fatalf("filter by %s returned a record for %v: %+v", action, record["action"], record)
			}
			got = append(got, fmt.Sprintf("%v %v %v", record["method"], record["path"], record["status_code"]))
		}
		sort.Strings(got)
		return got
	}

	for _, tc := range []struct {
		action AuditAction
		want   []string
	}{
		{AuditActionApprove, []string{"POST " + approvePath + " 200"}},
		{AuditActionDeny, []string{"POST " + denyPath + " 200"}},
		// The decisions no longer hide among the requests that created them.
		{AuditActionCreate, []string{"POST /api/v1/approvals/request 200", "POST /api/v1/approvals/request 200"}},
	} {
		if got := byAction(tc.action); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Fatalf("audit trail for action=%s:\n got %q\nwant %q", tc.action, got, tc.want)
		}
	}
}

// From v1.29.0 until bd-9uqso and bd-vl313, approve and deny requests were
// recorded with no approval_id and the POST default action "create", and the
// 90-day retention keeps those rows. Opening the store must repair them, once,
// so the approval-id and action filters find every decision, without touching
// rows that were not decisions or values a handler chose.
//
// No-Claim: green proves the repair on rows in the shape those versions wrote
// (the table has not changed since it gained approval_id). It does not repair
// the JSONL log, and a row an older binary writes after the repair ran stays
// as written.
func TestAuditStoreBackfillsApprovalDecisionsFromOlderVersions(t *testing.T) {
	cfg := AuditStoreConfig{DBPath: filepath.Join(t.TempDir(), "audit.db"), Retention: 90 * 24 * time.Hour, CleanupInterval: time.Hour}
	type want struct {
		action     AuditAction
		approvalID string
	}
	rows := []struct {
		rec  AuditRecord
		want want
	}{
		// v1.29.0 until bd-9uqso: no approval id, POST default action.
		{AuditRecord{RequestID: "approve-old", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-1/approve", StatusCode: 200}, want{AuditActionApprove, "appr-1"}},
		{AuditRecord{RequestID: "deny-old", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-2/deny", StatusCode: 200}, want{AuditActionDeny, "appr-2"}},
		// bd-9uqso until bd-vl313: approval id from the route, action still create.
		{AuditRecord{RequestID: "deny-refused", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-3/deny", StatusCode: 403, ApprovalID: "appr-3"}, want{AuditActionDeny, "appr-3"}},
		// A handler-chosen action stays; only the missing approval id is filled.
		{AuditRecord{RequestID: "handler-action", Action: AuditActionExecute, Method: "POST", Path: "/api/v1/approvals/appr-4/approve", StatusCode: 200}, want{AuditActionExecute, "appr-4"}},
		// Not decisions: left as recorded.
		{AuditRecord{RequestID: "request", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/request", StatusCode: 200}, want{AuditActionCreate, ""}},
		{AuditRecord{RequestID: "nested", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-5/approve/extra", StatusCode: 404}, want{AuditActionCreate, ""}},
		{AuditRecord{RequestID: "put", Action: AuditActionUpdate, Method: "PUT", Path: "/api/v1/approvals/appr-6/deny", StatusCode: 405}, want{AuditActionUpdate, ""}},
		{AuditRecord{RequestID: "other-route", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/sessions/appr-7/approve", StatusCode: 404}, want{AuditActionCreate, ""}},
	}

	legacy, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	for i := range rows {
		rec := rows[i].rec
		rec.UserID, rec.Role, rec.Resource, rec.RemoteAddr = "bob", RoleOperator, "approvals", "127.0.0.1"
		if err := legacy.Record(&rec); err != nil {
			t.Fatalf("Record(%s): %v", rec.RequestID, err)
		}
	}
	// Binaries from those versions never set user_version.
	if _, err := legacy.db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	snapshot := func(store *AuditStore) map[string]want {
		t.Helper()
		got := map[string]want{}
		records, total, err := store.Query(context.Background(), AuditFilter{Limit: 100})
		if err != nil || total != len(rows) {
			t.Fatalf("Query() = %d records (total %d), %v; want %d", len(records), total, err, len(rows))
		}
		for _, rec := range records {
			got[rec.RequestID] = want{rec.Action, rec.ApprovalID}
		}
		return got
	}
	byFilter := func(store *AuditStore, filter AuditFilter) []string {
		t.Helper()
		records, _, err := store.Query(context.Background(), filter)
		if err != nil {
			t.Fatalf("Query(%+v): %v", filter, err)
		}
		ids := make([]string, 0, len(records))
		for _, rec := range records {
			ids = append(ids, rec.RequestID)
		}
		sort.Strings(ids)
		return ids
	}
	check := func(store *AuditStore) {
		t.Helper()
		got := snapshot(store)
		stored := storedApprovalColumns(t, store.db)
		for _, row := range rows {
			if got[row.rec.RequestID] != row.want {
				t.Fatalf("row %s (%s %s) = %+v, want %+v", row.rec.RequestID, row.rec.Method, row.rec.Path, got[row.rec.RequestID], row.want)
			}
			// Readers derive these at query time too; the repair must
			// also have written them.
			if stored[row.rec.RequestID] != [2]string{string(row.want.action), row.want.approvalID} {
				t.Fatalf("stored row %s = %v, want %+v", row.rec.RequestID, stored[row.rec.RequestID], row.want)
			}
		}
		for _, tc := range []struct {
			filter AuditFilter
			want   string
		}{
			{AuditFilter{Action: AuditActionApprove}, "approve-old"},
			{AuditFilter{Action: AuditActionDeny}, "deny-old,deny-refused"},
			{AuditFilter{ApprovalID: "appr-2"}, "deny-old"},
			{AuditFilter{ApprovalID: "appr-4"}, "handler-action"},
		} {
			if got := strings.Join(byFilter(store, tc.filter), ","); got != tc.want {
				t.Fatalf("Query(%+v) = %s, want %s", tc.filter, got, tc.want)
			}
		}
		// The repair is recorded so later opens skip the scan.
		var version int
		if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 1 {
			t.Fatalf("user_version = %d, %v; want 1 after the repair", version, err)
		}
	}

	upgraded, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore after upgrade: %v", err)
	}
	check(upgraded)

	// Running the repair again changes nothing it already repaired.
	if _, err := upgraded.db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore again: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened)
}

// storedApprovalColumns reads each row's action and approval id as stored,
// keyed by request id, bypassing the read-back Query applies.
func storedApprovalColumns(t *testing.T, db *sql.DB) map[string][2]string {
	t.Helper()
	rows, err := db.Query(`SELECT request_id, action, COALESCE(approval_id, '') FROM audit_records`)
	if err != nil {
		t.Fatalf("read stored audit rows: %v", err)
	}
	defer rows.Close()
	stored := map[string][2]string{}
	for rows.Next() {
		var requestID, action, approvalID string
		if err := rows.Scan(&requestID, &action, &approvalID); err != nil {
			t.Fatalf("scan stored audit row: %v", err)
		}
		stored[requestID] = [2]string{action, approvalID}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate stored audit rows: %v", err)
	}
	return stored
}

// Review R2 E2-5: the repair of approve and deny rows older binaries stored
// (no approval id, the POST default action) runs only when `ntm serve` opens
// the database. `ntm audit http` reads through QueryAuditDBFile, which never
// writes, and a row an older binary writes after the repair is never
// repaired, so filtering by approval id or by approve|deny missed those
// decisions. Every reader now reads the decision back from the recorded
// request, exactly as the repair would store it.
//
// No-Claim: the rows are written by this binary's Record in the shape those
// versions stored; no older binary runs here.
func TestAuditQueryReadsBackApprovalDecisionsNoRepairStored(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "audit.db")
	store, err := NewAuditStore(AuditStoreConfig{DBPath: dbPath, Retention: 90 * 24 * time.Hour, CleanupInterval: time.Hour})
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	// The repair ran when the (empty) store opened; these rows arrive after
	// it, as from an older binary still writing to the same database.
	for _, rec := range []AuditRecord{
		{RequestID: "approve-old", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-1/approve", StatusCode: 200},
		{RequestID: "deny-old", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-2/deny", StatusCode: 403},
		{RequestID: "handler-action", Action: AuditActionExecute, Method: "POST", Path: "/api/v1/approvals/appr-3/approve", StatusCode: 200},
		// Not decisions, though each resembles one.
		{RequestID: "nested", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/appr-1/approve/extra", StatusCode: 404},
		{RequestID: "put", Action: AuditActionUpdate, Method: "PUT", Path: "/api/v1/approvals/appr-1/deny", StatusCode: 405},
		{RequestID: "spaced", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals/ appr-1/approve", StatusCode: 404},
		{RequestID: "upper", Action: AuditActionCreate, Method: "POST", Path: "/API/v1/approvals/appr-1/approve", StatusCode: 404},
		{RequestID: "empty-id", Action: AuditActionCreate, Method: "POST", Path: "/api/v1/approvals//deny", StatusCode: 404},
	} {
		rec.UserID, rec.Role, rec.Resource, rec.RemoteAddr = "bob", RoleOperator, "approvals", "127.0.0.1"
		if err := store.Record(&rec); err != nil {
			t.Fatalf("Record(%s): %v", rec.RequestID, err)
		}
	}

	type want struct {
		ids                string
		action, approvalID string // of the first match
	}
	cases := []struct {
		filter AuditFilter
		want   want
	}{
		{AuditFilter{ApprovalID: "appr-1"}, want{"approve-old", "approve", "appr-1"}},
		{AuditFilter{ApprovalID: "appr-2"}, want{"deny-old", "deny", "appr-2"}},
		{AuditFilter{ApprovalID: "appr-3"}, want{"handler-action", "execute", "appr-3"}},
		{AuditFilter{ApprovalID: " appr-1"}, want{}},
		{AuditFilter{Action: AuditActionApprove}, want{"approve-old", "approve", "appr-1"}},
		{AuditFilter{Action: AuditActionDeny}, want{"deny-old", "deny", "appr-2"}},
		{AuditFilter{Action: AuditActionDeny, ApprovalID: "appr-1"}, want{}},
		{AuditFilter{Action: AuditActionCreate}, want{"empty-id,nested,spaced,upper", "create", ""}},
	}
	checkReader := func(reader string, query func(AuditFilter) ([]AuditRecord, int, error)) {
		t.Helper()
		for _, tc := range cases {
			records, total, err := query(tc.filter)
			if err != nil {
				t.Fatalf("%s(%+v): %v", reader, tc.filter, err)
			}
			ids := make([]string, 0, len(records))
			for _, rec := range records {
				ids = append(ids, rec.RequestID)
			}
			sort.Strings(ids)
			if got := strings.Join(ids, ","); got != tc.want.ids || total != len(records) {
				t.Fatalf("%s(%+v) = %q (total %d), want %q", reader, tc.filter, got, total, tc.want.ids)
			}
			for _, rec := range records {
				if rec.RequestID == ids[0] && (string(rec.Action) != tc.want.action || rec.ApprovalID != tc.want.approvalID) {
					t.Fatalf("%s(%+v) reported %s as %s/%q, want %s/%q", reader, tc.filter, rec.RequestID, rec.Action, rec.ApprovalID, tc.want.action, tc.want.approvalID)
				}
			}
		}
	}

	checkReader("AuditStore.Query", func(filter AuditFilter) ([]AuditRecord, int, error) {
		return store.Query(context.Background(), filter)
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	checkReader("QueryAuditDBFile", func(filter AuditFilter) ([]AuditRecord, int, error) {
		return QueryAuditDBFile(context.Background(), dbPath, filter)
	})

	// Both read it back; neither wrote it.
	raw, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(dbPath, "query_only(1)"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if got := storedApprovalColumns(t, raw)["approve-old"]; got != [2]string{"create", ""} {
		t.Fatalf("a reader rewrote the stored row: %v", got)
	}
}

// Review R2 E2-5: the repair ran in a deferred transaction (the audit DSN
// had no _txlock=immediate), so when another process was writing, its
// read-to-write upgrade failed at once with SQLITE_BUSY instead of waiting
// out busy_timeout, and the repair waited for the next start. Opening the
// store while another connection holds the write lock for a moment must
// still complete the repair.
func TestAuditStoreRepairWaitsOutAConcurrentWriter(t *testing.T) {
	t.Parallel()
	cfg := AuditStoreConfig{DBPath: filepath.Join(t.TempDir(), "audit.db"), Retention: 90 * 24 * time.Hour, CleanupInterval: time.Hour}
	legacy, err := NewAuditStore(cfg)
	if err != nil {
		t.Fatalf("NewAuditStore: %v", err)
	}
	old := AuditRecord{RequestID: "approve-old", UserID: "bob", Role: RoleOperator, Action: AuditActionCreate, Resource: "approvals",
		Method: "POST", Path: "/api/v1/approvals/appr-1/approve", StatusCode: 200, RemoteAddr: "127.0.0.1"}
	if err := legacy.Record(&old); err != nil {
		t.Fatal(err)
	}
	// Binaries from before the repair never set user_version.
	if _, err := legacy.db.Exec(`PRAGMA user_version = 0`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	other, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(cfg.DBPath, "busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	writer, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO audit_records (timestamp, request_id, user_id, role, action, resource, method, path, status_code, duration_ms, remote_addr)
		VALUES (?, 'concurrent', 'alice', 'operator', 'create', 'sessions', 'POST', '/api/v1/sessions', 201, 1, '127.0.0.1')`,
		formatAuditTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	// Well inside the 5s busy_timeout, and long enough that the store is
	// open and repairing before the writer commits, even on a loaded host.
	committed := make(chan error, 1)
	go func() {
		time.Sleep(time.Second)
		_, err := writer.ExecContext(ctx, `COMMIT`)
		committed <- err
	}()

	store, err := NewAuditStore(cfg)
	if commitErr := <-committed; commitErr != nil {
		t.Fatalf("concurrent writer commit: %v", commitErr)
	}
	if err != nil {
		t.Fatalf("NewAuditStore while another connection writes: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var version int
	if err := store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != auditDataVersion {
		t.Fatalf("user_version = %d, %v; want %d: the repair gave up on the concurrent writer", version, err, auditDataVersion)
	}
	stored := storedApprovalColumns(t, store.db)
	if got := stored["approve-old"]; got != [2]string{"approve", "appr-1"} {
		t.Fatalf("stored decision = %v, want [approve appr-1]", got)
	}
	if got := stored["concurrent"]; got != [2]string{"create", ""} {
		t.Fatalf("the concurrent writer's row = %v, want it kept as written", got)
	}
}
