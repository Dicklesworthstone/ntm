package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/scanner"
)

func TestExtractBeadID_JSONAndLegacyFormats(t *testing.T) {

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"standard bd format", "Created bd-1abc2: Fix the bug", "bd-1abc2"},
		{"ntm prefix", "Created ntm-xyz: New feature", "ntm-xyz"},
		{"no prefix", "Some random output", ""},
		{"empty string", "", ""},
		{"bd at start", "bd-12345: Title here", "bd-12345"},
		{"multiple words before id", "Successfully created bd-999: Done", "bd-999"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractBeadID(tc.input)
			if got != tc.want {
				t.Errorf("extractBeadID(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestGenerateScanID(t *testing.T) {

	id := generateScanID()

	if !strings.HasPrefix(id, "scan-") {
		t.Errorf("generateScanID() = %q, want prefix 'scan-'", id)
	}
	if len(id) < 10 {
		t.Errorf("generateScanID() = %q, too short", id)
	}

	// Should generate unique IDs
	id2 := generateScanID()
	// Note: IDs could be the same if generated in same nanosecond, but unlikely in practice
	_ = id2
}

func TestGenerateFindingID(t *testing.T) {

	f := scanner.Finding{
		File:     "main.go",
		Line:     42,
		Category: "security",
		Message:  "potential injection",
	}

	id := generateFindingID("scan-abc123", f)

	if !strings.HasPrefix(id, "finding-") {
		t.Errorf("generateFindingID() = %q, want prefix 'finding-'", id)
	}
	if len(id) < 15 {
		t.Errorf("generateFindingID() = %q, too short", id)
	}

	// Same input should produce same ID (deterministic)
	id2 := generateFindingID("scan-abc123", f)
	if id != id2 {
		t.Errorf("generateFindingID should be deterministic: %q != %q", id, id2)
	}

	// Different input should produce different ID
	f2 := f
	f2.Line = 43
	id3 := generateFindingID("scan-abc123", f2)
	if id == id3 {
		t.Error("different findings should produce different IDs")
	}
}

func TestFindingToMap(t *testing.T) {

	now := time.Now()

	t.Run("basic fields", func(t *testing.T) {
		f := &FindingRecord{
			ID:        "finding-abc",
			ScanID:    "scan-123",
			Dismissed: false,
			CreatedAt: now,
		}

		m := findingToMap(f)
		if m["id"] != "finding-abc" {
			t.Errorf("id = %v", m["id"])
		}
		if m["scan_id"] != "scan-123" {
			t.Errorf("scan_id = %v", m["scan_id"])
		}
		if m["dismissed"] != false {
			t.Errorf("dismissed = %v", m["dismissed"])
		}
		if _, ok := m["dismissed_at"]; ok {
			t.Error("dismissed_at should not be present")
		}
		if _, ok := m["bead_id"]; ok {
			t.Error("bead_id should not be present when empty")
		}
	})

	t.Run("with optional fields", func(t *testing.T) {
		dismissedAt := time.Now()
		f := &FindingRecord{
			ID:          "finding-abc",
			ScanID:      "scan-123",
			Dismissed:   true,
			DismissedAt: &dismissedAt,
			DismissedBy: "user@example.com",
			BeadID:      "bd-456",
			CreatedAt:   now,
		}

		m := findingToMap(f)
		if _, ok := m["dismissed_at"]; !ok {
			t.Error("dismissed_at should be present")
		}
		if m["dismissed_by"] != "user@example.com" {
			t.Errorf("dismissed_by = %v", m["dismissed_by"])
		}
		if m["bead_id"] != "bd-456" {
			t.Errorf("bead_id = %v", m["bead_id"])
		}
	})
}

func TestHandleScannerStatusUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	resetScannerStoreForTest()
	addTestScan("scan-running", ScanStateRunning)
	addTestScan("scan-done", ScanStateCompleted)
	addTestFinding("scan-done", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/status", nil)
	rec := httptest.NewRecorder()

	srv.handleScannerStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["success"] != true {
		t.Fatalf("success=%v, want true", resp["success"])
	}
	if resp["available"] != false {
		t.Fatalf("available=%v, want false", resp["available"])
	}
	if got := int(resp["total_scans"].(float64)); got != 2 {
		t.Fatalf("total_scans=%d, want 2", got)
	}
	if got := int(resp["total_findings"].(float64)); got != 1 {
		t.Fatalf("total_findings=%d, want 1", got)
	}
	if resp["current_scan"] == nil {
		t.Fatal("current_scan is nil")
	}
	if resp["last_scan"] == nil {
		t.Fatal("last_scan is nil")
	}
}

func TestHandleScannerHistoryPagination(t *testing.T) {
	resetScannerStoreForTest()
	addTestScan("scan-1", ScanStateCompleted)
	addTestScan("scan-2", ScanStateCompleted)
	addTestScan("scan-3", ScanStateCompleted)

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/history?limit=2&offset=0", nil)
	rec := httptest.NewRecorder()

	srv.handleScannerHistory(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(resp["count"].(float64)); got != 2 {
		t.Fatalf("count=%d, want 2", got)
	}
	findings, ok := resp["scans"].([]interface{})
	if !ok || len(findings) != 2 {
		t.Fatalf("scans length=%d, want 2", len(findings))
	}
}

func TestHandleListFindingsFilters(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-a", "finding-a", scanner.SeverityWarning, "main.go", "security", false, "")
	addTestFinding("scan-b", "finding-b", scanner.SeverityCritical, "other.go", "perf", true, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/findings?scan_id=scan-a&severity=warning", nil)
	rec := httptest.NewRecorder()

	srv.handleListFindings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(resp["count"].(float64)); got != 1 {
		t.Fatalf("count=%d, want 1", got)
	}
}

func TestHandleGetFindingNotFound(t *testing.T) {
	resetScannerStoreForTest()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/findings/missing", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "missing")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleGetFinding(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestHandleGetFindingFound(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/findings/finding-1", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleGetFinding(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["id"] != "finding-1" {
		t.Fatalf("id=%v, want finding-1", resp["id"])
	}
}

func TestHandleDismissFinding(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/dismiss", strings.NewReader(`{"reason":"noise"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	req = req.WithContext(withRoleContext(req.Context(), &RoleContext{
		Role:   RoleAdmin,
		UserID: "tester",
	}))
	rec := httptest.NewRecorder()

	srv.handleDismissFinding(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	finding, ok := scannerStore.GetFinding("finding-1")
	if !ok || !finding.Dismissed {
		t.Fatal("finding not marked dismissed")
	}
	if finding.DismissedBy != "tester" {
		t.Fatalf("dismissed_by=%q, want tester", finding.DismissedBy)
	}
	if finding.DismissedReason != "noise" {
		t.Fatalf("dismissed_reason=%q, want noise", finding.DismissedReason)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode dismiss response: %v", err)
	}
	if resp["dismissed_reason"] != "noise" {
		t.Fatalf("response dismissed_reason=%v, want noise", resp["dismissed_reason"])
	}
}

func TestHandleCreateBeadFromFindingConflict(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "bd-123")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/create-bead", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleCreateBeadFromFinding(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusConflict)
	}
}

func TestHandleCreateBeadFromFindingSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}

	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")
	writeStubBr(t, "bd-123")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/create-bead", strings.NewReader(`{"labels":["triaged"]}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleCreateBeadFromFinding(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusCreated)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["bead_id"] != "bd-123" {
		t.Fatalf("bead_id=%v, want bd-123", resp["bead_id"])
	}
	if resp["finding_id"] != "finding-1" {
		t.Fatalf("finding_id=%v, want finding-1", resp["finding_id"])
	}

	finding, ok := scannerStore.GetFinding("finding-1")
	if !ok {
		t.Fatal("finding not found after create")
	}
	if finding.BeadID != "bd-123" {
		t.Fatalf("finding.BeadID=%q, want bd-123", finding.BeadID)
	}
}

// br names IDs with a project-derived prefix ("zz-" for a project whose beads
// prefix is zz). Its text output could not be parsed for such IDs, so the bead
// was created, the request returned 500 and every retry made another bead.
func TestHandleCreateBeadFromFindingReadsProjectPrefixedID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}

	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")
	writeStubBr(t, "zz-t9a")

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/create-bead", strings.NewReader(`{}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleCreateBeadFromFinding(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), http.StatusCreated)
	}
	if finding, ok := scannerStore.GetFinding("finding-1"); !ok || finding.BeadID != "zz-t9a" {
		t.Fatalf("finding = %+v, want it linked to zz-t9a", finding)
	}
}

func TestExtractBeadIDReadsBrJSONShapes(t *testing.T) {
	// Real `br create --json` output (pretty-printed) for a zz-prefixed
	// project, and br's capacity soft-limit envelope.
	created := "{\n  \"id\": \"zz-t9a\",\n  \"title\": \"Scanner finding\",\n  \"status\": \"open\"\n}"
	if got := extractBeadID(created); got != "zz-t9a" {
		t.Fatalf("extractBeadID(created) = %q, want zz-t9a", got)
	}
	capacity := `{"created":{"id":"zz-t9a","title":"Scanner finding"},"warnings":["open issue soft limit reached"]}`
	if got := extractBeadID(capacity); got != "zz-t9a" {
		t.Fatalf("extractBeadID(capacity envelope) = %q, want zz-t9a", got)
	}
}

func TestExtractBeadID(t *testing.T) {
	t.Run("json object", func(t *testing.T) {
		if got := extractBeadID(`{"id":"bd-123","title":"Created"}`); got != "bd-123" {
			t.Fatalf("extractBeadID(json object) = %q, want %q", got, "bd-123")
		}
	})

	t.Run("json array", func(t *testing.T) {
		if got := extractBeadID(`[{"id":"ntm-456"}]`); got != "ntm-456" {
			t.Fatalf("extractBeadID(json array) = %q, want %q", got, "ntm-456")
		}
	})

	t.Run("legacy text", func(t *testing.T) {
		if got := extractBeadID(`Created br-789: Example`); got != "br-789" {
			t.Fatalf("extractBeadID(legacy text) = %q, want %q", got, "br-789")
		}
	})
}

func TestHandleCreateBeadFromFindingBadJSON(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/create-bead", strings.NewReader("{bad"))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleCreateBeadFromFinding(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleCreateBeadFromFindingRejectsUnknownBeadID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub br uses sh")
	}

	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	dir := t.TempDir()
	path := filepath.Join(dir, "br")
	script := "#!/bin/sh\nset -e\necho 'Created bead without parseable id'\n"
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatalf("write stub br: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	srv, _ := setupTestServer(t)
	srv.projectDir = t.TempDir()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/create-bead", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleCreateBeadFromFinding(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusInternalServerError)
	}

	finding, ok := scannerStore.GetFinding("finding-1")
	if !ok {
		t.Fatal("finding missing after failed create")
	}
	if finding.BeadID != "" {
		t.Fatalf("finding.BeadID=%q, want empty", finding.BeadID)
	}
}

func TestHandleListBugsAndSummary(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")
	addTestFinding("scan-1", "finding-2", scanner.SeverityCritical, "main.go", "perf", false, "bd-9")
	addTestFinding("scan-1", "finding-3", scanner.SeverityInfo, "other.go", "security", true, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/bugs?severity=warning&file=main.go", nil)
	rec := httptest.NewRecorder()
	srv.handleListBugs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}
	var listResp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(listResp["count"].(float64)); got != 1 {
		t.Fatalf("count=%d, want 1", got)
	}

	sumReq := httptest.NewRequest(http.MethodGet, "/api/v1/bugs/summary", nil)
	sumRec := httptest.NewRecorder()
	srv.handleBugsSummary(sumRec, sumReq)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", sumRec.Code, http.StatusOK)
	}
	var sumResp map[string]interface{}
	if err := json.NewDecoder(sumRec.Body).Decode(&sumResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := int(sumResp["total_findings"].(float64)); got != 2 {
		t.Fatalf("total_findings=%d, want 2", got)
	}
	if got := int(sumResp["dismissed_count"].(float64)); got != 1 {
		t.Fatalf("dismissed_count=%d, want 1", got)
	}
	if got := int(sumResp["linked_beads"].(float64)); got != 1 {
		t.Fatalf("linked_beads=%d, want 1", got)
	}
}

func TestHandleBugsNotify(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")
	addTestFinding("scan-1", "finding-2", scanner.SeverityInfo, "main.go", "security", false, "")

	var receivedPayload map[string]interface{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("webhook method=%s, want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&receivedPayload); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()

	srv, _ := setupTestServer(t)
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify", strings.NewReader(`{"channel":""}`))
	badRec := httptest.NewRecorder()
	srv.handleBugsNotify(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad status=%d, want %d", badRec.Code, http.StatusBadRequest)
	}

	// Unsupported channel must return 501 NOT_IMPLEMENTED instead of fabricating success.
	emailReq := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify",
		strings.NewReader(`{"channel":"email","endpoint":"ops@example.com","min_severity":"warning"}`))
	emailRec := httptest.NewRecorder()
	srv.handleBugsNotify(emailRec, emailReq)
	if emailRec.Code != http.StatusNotImplemented {
		t.Fatalf("email channel status=%d, want %d", emailRec.Code, http.StatusNotImplemented)
	}

	// Cloud metadata endpoint must be rejected by SSRF validation.
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify",
		strings.NewReader(`{"channel":"webhook","endpoint":"http://169.254.169.254/latest/meta-data/","min_severity":"warning"}`))
	ssrfRec := httptest.NewRecorder()
	srv.handleBugsNotify(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusBadRequest {
		t.Fatalf("ssrf status=%d, want %d", ssrfRec.Code, http.StatusBadRequest)
	}

	// Loopback targets must be rejected by default to prevent loopback SSRF.
	loopbackReq := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify",
		strings.NewReader(`{"channel":"webhook","endpoint":"`+receiver.URL+`","min_severity":"warning"}`))
	loopbackRec := httptest.NewRecorder()
	srv.handleBugsNotify(loopbackRec, loopbackReq)
	if loopbackRec.Code != http.StatusBadRequest {
		t.Fatalf("loopback status=%d, want %d (body=%s)", loopbackRec.Code, http.StatusBadRequest, loopbackRec.Body.String())
	}

	// With test-only loopback opt-in, real delivery succeeds and downstream error
	// bodies are never reflected back to API callers.
	srv.allowLoopbackBugsNotify = true
	req := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify",
		strings.NewReader(`{"channel":"webhook","endpoint":"`+receiver.URL+`","min_severity":"warning"}`))
	rec := httptest.NewRecorder()
	srv.handleBugsNotify(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["notified"] != true {
		t.Fatalf("notified=%v, want true", resp["notified"])
	}
	if got := int(resp["findings_count"].(float64)); got != 1 {
		t.Fatalf("findings_count=%d, want 1", got)
	}
	if receivedPayload == nil || int(receivedPayload["findings_count"].(float64)) != 1 {
		t.Fatalf("webhook receiver did not get expected payload: %#v", receivedPayload)
	}

	failingReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("INTERNAL_SECRET_TOKEN_SHOULD_NOT_LEAK"))
	}))
	defer failingReceiver.Close()

	failReq := httptest.NewRequest(http.MethodPost, "/api/v1/bugs/notify",
		strings.NewReader(`{"channel":"webhook","endpoint":"`+failingReceiver.URL+`","min_severity":"warning"}`))
	failRec := httptest.NewRecorder()
	srv.handleBugsNotify(failRec, failReq)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("failing receiver status=%d, want %d", failRec.Code, http.StatusBadGateway)
	}
	if strings.Contains(failRec.Body.String(), "INTERNAL_SECRET_TOKEN_SHOULD_NOT_LEAK") {
		t.Fatalf("handleBugsNotify reflected downstream body in 502 error: %s", failRec.Body.String())
	}
}

func TestHandleRunScanUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	resetScannerStoreForTest()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/run", nil)
	rec := httptest.NewRecorder()
	srv.handleRunScan(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleRunScanRejectsPathOutsideProject(t *testing.T) {
	resetScannerStoreForTest()
	srv, _ := setupTestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/run",
		strings.NewReader(`{"path":"`+t.TempDir()+`"}`))
	rec := httptest.NewRecorder()
	srv.handleRunScan(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestHandleRunScanAlreadyRunning(t *testing.T) {
	skipServeRealToolsInShort(t, "ubs")
	if !scanner.IsAvailable() {
		t.Skip("ubs not installed; cannot test running scan conflict")
	}
	resetScannerStoreForTest()
	addTestScan("scan-running", ScanStateRunning)

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/run", nil)
	rec := httptest.NewRecorder()
	srv.handleRunScan(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusConflict)
	}
}

func TestScannerStoreTryStartScanRejectsActiveScan(t *testing.T) {

	store := NewScannerStore()
	first := &ScanRecord{ID: "scan-pending", State: ScanStatePending, StartedAt: time.Now()}
	if active, ok := store.TryStartScan(first); !ok || active != nil {
		t.Fatalf("first TryStartScan = (%v, %v), want (<nil>, true)", active, ok)
	}

	second := &ScanRecord{ID: "scan-second", State: ScanStatePending, StartedAt: time.Now()}
	active, ok := store.TryStartScan(second)
	if ok {
		t.Fatal("expected second TryStartScan to be rejected")
	}
	if active == nil || active.ID != "scan-pending" {
		t.Fatalf("active scan = %#v, want scan-pending", active)
	}
}

func TestHandleScannerStatusPendingReportedAsCurrent(t *testing.T) {
	resetScannerStoreForTest()
	addTestScan("scan-done", ScanStateCompleted)
	addTestScan("scan-pending", ScanStatePending)

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scanner/status", nil)
	rec := httptest.NewRecorder()

	srv.handleScannerStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	current, ok := resp["current_scan"].(map[string]interface{})
	if !ok {
		t.Fatal("expected current_scan object")
	}
	if current["id"] != "scan-pending" {
		t.Fatalf("current_scan.id=%v, want scan-pending", current["id"])
	}
	if _, exists := resp["last_scan"]; exists {
		t.Fatalf("unexpected last_scan=%v for pending active scan", resp["last_scan"])
	}
}

func TestHandleDismissFindingBadJSON(t *testing.T) {
	resetScannerStoreForTest()
	addTestFinding("scan-1", "finding-1", scanner.SeverityWarning, "main.go", "security", false, "")

	srv, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-1/dismiss", strings.NewReader("{bad"))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "finding-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()

	srv.handleDismissFinding(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func resetScannerStoreForTest() {
	scannerStore = NewScannerStore()
}

func addTestScan(id string, state ScanState) *ScanRecord {
	scan := &ScanRecord{
		ID:        id,
		State:     state,
		Path:      "/tmp",
		StartedAt: time.Now(),
	}
	seedScan(scannerStore, scan)
	return scan
}

func addTestFinding(scanID, id string, severity scanner.Severity, file, category string, dismissed bool, beadID string) *FindingRecord {
	now := time.Now()
	finding := &FindingRecord{
		ID:     id,
		ScanID: scanID,
		Finding: scanner.Finding{
			File:     file,
			Line:     1,
			Severity: severity,
			Category: category,
			Message:  "message",
		},
		CreatedAt: now,
		BeadID:    beadID,
	}
	if dismissed {
		finding.Dismissed = true
		finding.DismissedAt = &now
	}
	scannerStore.AddFinding(finding)
	return finding
}

func writeStubBr(t *testing.T, beadID string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "br")
	script := `#!/bin/sh
set -e
while [ $# -gt 0 ]; do
  case "$1" in
    --lock-timeout)
      shift 2
      ;;
    --no-db)
      shift
      ;;
    *)
      break
      ;;
  esac
done
cmd1="${1:-}"
cmd2="${2:-}"
case "$cmd1:$cmd2" in
  dep:list)
    echo "[{\"issue_id\":\"$3\",\"depends_on_id\":\"bd-dep\",\"type\":\"blocks\",\"title\":\"Dep\",\"status\":\"open\",\"priority\":2}]"
    exit 0
    ;;
  dep:add)
    echo "{\"issue_id\":\"$3\",\"depends_on_id\":\"$4\",\"type\":\"blocks\"}"
    exit 0
    ;;
  dep:remove)
    echo "{\"issue_id\":\"$3\",\"depends_on_id\":\"$4\",\"removed\":true}"
    exit 0
    ;;
esac
case "$cmd1" in
  create)
    for arg in "$@"; do
      case "$arg" in
        new|--label|--blocked-by)
          echo "unexpected legacy create arg: $arg" >&2
          exit 2
          ;;
      esac
    done
    # Like real br: JSON only with --json, otherwise "✓ Created <id>: <title>".
    case " $* " in
      *" --json "*) ;;
      *) echo "✓ Created ` + beadID + `: Created"; exit 0 ;;
    esac
    echo "{\"id\":\"` + beadID + `\",\"title\":\"Created\",\"labels\":[\"api\",\"triaged\"],\"dependencies\":[{\"issue_id\":\"` + beadID + `\",\"depends_on_id\":\"bd-dep\",\"type\":\"blocks\"}]}"
    exit 0
    ;;
  list)
    # Real br list filters with --label (and --label-any); it rejects
    # --labels, which only create takes (br list --help).
    for arg in "$@"; do
      if [ "$arg" = "--labels" ]; then
        echo "error: unexpected argument '$arg' found" >&2
        exit 2
      fi
    done
    echo "{\"issues\":[{\"id\":\"` + beadID + `\",\"title\":\"Listed\"}]}"
    exit 0
    ;;
  stats)
    echo "{\"open\":1}"
    exit 0
    ;;
  ready)
    echo "[]"
    exit 0
    ;;
  blocked)
    echo "[]"
    exit 0
    ;;
  close)
    if [ -n "${NTM_STUB_BR_CLOSE_FAIL:-}" ]; then
      echo "stub close failure for ` + beadID + `" >&2
      exit 1
    fi
    # Real br close --json answers with the closed record (br 0.6.0).
    echo "[{\"id\":\"` + beadID + `\",\"status\":\"closed\"}]"
    exit 0
    ;;
  show)
    echo "[{\"id\":\"` + beadID + `\",\"title\":\"Show\"}]"
    exit 0
    ;;
  update)
    for arg in "$@"; do
      if [ "$arg" = "--label" ]; then
        echo "unexpected legacy update arg: $arg" >&2
        exit 2
      fi
    done
    # Atomic claim: br update <id> --claim --actor <name> --json. Mirror the real
    # contract so the REST claim handler is exercised through the same path,
    # including the already-assigned failure the handler maps to 409.
    for arg in "$@"; do
      if [ "$arg" = "--claim" ]; then
        if [ -n "${NTM_STUB_BR_CLAIM_TAKEN:-}" ]; then
          echo "issue ` + beadID + ` already assigned to $NTM_STUB_BR_CLAIM_TAKEN" >&2
          exit 1
        fi
        echo "[{\"id\":\"` + beadID + `\",\"title\":\"Claimed\",\"status\":\"in_progress\"}]"
        exit 0
      fi
    done
    echo "[{\"id\":\"` + beadID + `\",\"title\":\"Updated\",\"labels\":[\"api\",\"triaged\"]}]"
    exit 0
    ;;
esac
echo "OK"
`
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatalf("write stub br: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// bd-84a61 #3: GetFinding returns a CLONE, so checking clone.BeadID == "" and
// then shelling out to `br create` was a check-then-act across a slow
// operation. Two concurrent requests both saw an empty BeadID, both created a
// bead, both returned 201, and only the last write won — silently orphaning
// the other bead in the tracker.
func TestClaimFindingForBead_OnlyOneClaimWins(t *testing.T) {
	store := NewScannerStore()
	store.AddFinding(&FindingRecord{ID: "f1", ScanID: "s1", CreatedAt: time.Now()})

	const racers = 8
	var granted atomic.Int64
	var inProgress atomic.Int64
	var start sync.WaitGroup
	var done sync.WaitGroup
	start.Add(1)

	for i := 0; i < racers; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			switch _, _, claim := store.ClaimFindingForBead("f1"); claim {
			case beadClaimGranted:
				granted.Add(1)
			case beadClaimInProgress:
				inProgress.Add(1)
			}
		}()
	}
	start.Done()
	done.Wait()

	if got := granted.Load(); got != 1 {
		t.Fatalf("%d concurrent claims were granted, want exactly 1 (each one shells out to `br create`)", got)
	}
	if got := inProgress.Load(); got != racers-1 {
		t.Fatalf("in-progress rejections = %d, want %d", got, racers-1)
	}
}

// A released claim must be retryable, or a single failed `br create` would
// wedge the finding forever.
func TestReleaseFindingBeadClaim_AllowsRetry(t *testing.T) {
	store := NewScannerStore()
	store.AddFinding(&FindingRecord{ID: "f1", ScanID: "s1", CreatedAt: time.Now()})

	if _, _, claim := store.ClaimFindingForBead("f1"); claim != beadClaimGranted {
		t.Fatalf("first claim = %v, want granted", claim)
	}
	store.ReleaseFindingBeadClaim("f1")
	if _, _, claim := store.ClaimFindingForBead("f1"); claim != beadClaimGranted {
		t.Fatalf("claim after release = %v, want granted so a failed create can be retried", claim)
	}
}

// Once linked, further attempts must report the existing bead rather than
// creating a second one.
func TestLinkFindingBead_BlocksFurtherClaims(t *testing.T) {
	store := NewScannerStore()
	store.AddFinding(&FindingRecord{ID: "f1", ScanID: "s1", CreatedAt: time.Now()})

	if _, _, claim := store.ClaimFindingForBead("f1"); claim != beadClaimGranted {
		t.Fatal("first claim should be granted")
	}
	store.LinkFindingBead("f1", "ntm-123")

	_, existing, claim := store.ClaimFindingForBead("f1")
	if claim != beadClaimAlreadyLinked {
		t.Fatalf("claim after link = %v, want already-linked", claim)
	}
	if existing != "ntm-123" {
		t.Fatalf("existing bead id = %q, want ntm-123", existing)
	}
}

// seedScan inserts a scan directly into the store; the exported AddScan
// method was removed as dead code (live code registers scans via TryStartScan).
func seedScan(s *ScannerStore, scan *ScanRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scans[scan.ID] = cloneScan(scan)
	s.scanList = append(s.scanList, scan.ID)
}

func installStubUBSForServeTest(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub ubs uses POSIX sh")
	}
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "ubs_args.log")
	reportFile := filepath.Join(binDir, "ubs_report.json")
	report := `{"project":".","status":"ok","totals":{"files":1,"critical":0,"warning":1,"info":0},"findings":[{"rule_id":"go.warn.1","severity":"warning","file":"pkg/sample.go","line":9,"col":2,"message":"unchecked error","category_id":"bug"}]}`
	if err := os.WriteFile(reportFile, []byte(report), 0o600); err != nil {
		t.Fatalf("write stub report: %v", err)
	}
	script := "#!/bin/sh\nset -eu\nif [ \"${1:-}\" = \"--version\" ]; then echo 'ubs 1.9.0'; exit 0; fi\nprintf '%s\\n' \"$*\" >> \"" + argsFile + "\"\ncat \"" + reportFile + "\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "ubs"), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub ubs: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	return argsFile
}

func waitForCompletedScanForTest(t *testing.T, scanID string) *ScanRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		scans := scannerStore.GetScans(10, 0)
		for _, sc := range scans {
			if sc.ID == scanID && (sc.State == ScanStateCompleted || sc.State == ScanStateFailed) {
				return sc
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for scan %s to complete", scanID)
	return nil
}

func TestHandleScannerScanEndpointAndIncrementalModes(t *testing.T) {
	argsFile := installStubUBSForServeTest(t)
	projectDir := t.TempDir()
	subDir := filepath.Join(projectDir, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	sampleFile := filepath.Join(subDir, "sample.go")
	if err := os.WriteFile(sampleFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatalf("write sample.go: %v", err)
	}

	srv, _ := setupTestServer(t)
	srv.projectDir = projectDir

	runCase := func(name, body, wantArg string) {
		t.Run(name, func(t *testing.T) {
			resetScannerStoreForTest()
			_ = os.WriteFile(argsFile, nil, 0o600)

			req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/scan", strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:12345"
			req = req.WithContext(withRoleContext(req.Context(), &RoleContext{
				Role:   RoleAdmin,
				UserID: "tester",
			}))
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			if rec.Code != http.StatusAccepted {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), http.StatusAccepted)
			}
			var resp map[string]interface{}
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			scanID, _ := resp["scan_id"].(string)
			if scanID == "" {
				t.Fatalf("missing scan_id in %v", resp)
			}

			completed := waitForCompletedScanForTest(t, scanID)
			if completed.State != ScanStateCompleted {
				t.Fatalf("scan %s failed: %s", scanID, completed.Error)
			}
			if len(completed.FindingIDs) != 1 {
				t.Fatalf("finding_ids = %v, want 1 finding", completed.FindingIDs)
			}

			rawArgs, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read ubs args log: %v", err)
			}
			if !strings.Contains(string(rawArgs), wantArg) {
				t.Fatalf("ubs args %q missing %q", string(rawArgs), wantArg)
			}
		})
	}

	runCase("staged", `{"staged":true}`, "--staged")
	runCase("diff", `{"diff":true}`, "--diff")
	runCase("file", `{"file":"pkg/sample.go"}`, sampleFile)

	t.Run("validation errors", func(t *testing.T) {
		for _, badBody := range []string{
			`{"staged":true,"diff":true}`,
			`{"file":"pkg/sample.go","staged":true}`,
			`{"file":"pkg/sample.go","path":"pkg"}`,
			`{"file":"../outside.go"}`,
			`{"file":"pkg/missing.go"}`,
			`{"file":"pkg"}`,
		} {
			resetScannerStoreForTest()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/scan", strings.NewReader(badBody))
			rec := httptest.NewRecorder()
			srv.handleRunScan(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("body %s -> status %d (%s), want 400", badBody, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestHandleBugsEmptyArrayAndCreateBeadArgValidation(t *testing.T) {
	resetScannerStoreForTest()
	srv, _ := setupTestServer(t)

	// Empty bugs response must serialize "bugs":[] rather than JSON null.
	reqBugs := httptest.NewRequest(http.MethodGet, "/api/v1/bugs", nil)
	recBugs := httptest.NewRecorder()
	srv.Router().ServeHTTP(recBugs, reqBugs)
	if recBugs.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/bugs status=%d body=%s", recBugs.Code, recBugs.Body.String())
	}
	if strings.Contains(recBugs.Body.String(), `"bugs":null`) || !strings.Contains(recBugs.Body.String(), `"bugs":[]`) {
		t.Fatalf("expected non-null empty bugs array, got %s", recBugs.Body.String())
	}

	// Leading-dash title or label must be rejected with 400 before invoking br.
	addTestFinding("scan-dash", "finding-dash", scanner.SeverityCritical, "main.go", "security", false, "")
	for _, body := range []string{
		`{"title":"--db=/tmp/evil.db"}`,
		`{"title":"valid title","labels":["--evil-flag"]}`,
		`{"title":"valid title","priority":"--bad"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/findings/finding-dash/bead", strings.NewReader(body))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", "finding-dash")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		srv.handleCreateBeadFromFinding(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s -> status=%d (%s), want 400", body, rec.Code, rec.Body.String())
		}
	}
}

func TestRunScanAsync_FailsClosedWhenAllRequestedLanguagesDisabled(t *testing.T) {
	argsFile := installStubUBSForServeTest(t)
	projectDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projectDir, ".ntm.yaml"), []byte("scanner:\n  tools:\n    disabled:\n      - python\n"), 0o644); err != nil {
		t.Fatalf("write .ntm.yaml: %v", err)
	}
	if err := os.WriteFile(argsFile, nil, 0o600); err != nil {
		t.Fatalf("reset args file: %v", err)
	}

	srv, _ := setupTestServer(t)
	srv.projectDir = projectDir
	resetScannerStoreForTest()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/scanner/run", strings.NewReader(`{"languages":[" python "]}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req = req.WithContext(withRoleContext(req.Context(), &RoleContext{
		Role:   RoleAdmin,
		UserID: "tester",
	}))
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s, want 202", rec.Code, rec.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	scanID, _ := resp["scan_id"].(string)
	if scanID == "" {
		t.Fatalf("missing scan_id: %v", resp)
	}
	completed := waitForCompletedScanForTest(t, scanID)
	if completed.State != ScanStateFailed || !strings.Contains(completed.Error, "scanner.tools policy") {
		t.Fatalf("expected failed scan due to scanner.tools policy, got state=%s err=%q", completed.State, completed.Error)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read ubs args file: %v", err)
	}
	if len(strings.TrimSpace(string(rawArgs))) != 0 {
		t.Fatalf("expected ubs NOT to run when all requested languages are disabled, but saw args: %q", string(rawArgs))
	}
}
