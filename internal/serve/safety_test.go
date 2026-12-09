package serve

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	approvalpkg "github.com/Dicklesworthstone/ntm/internal/approval"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

func TestSafetyEscapeYAMLSingleQuote(t *testing.T) {

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no quotes", "hello world", "hello world"},
		{"single quote", "it's fine", "it''s fine"},
		{"multiple quotes", "it's Bob's", "it''s Bob''s"},
		{"empty string", "", ""},
		{"only quote", "'", "''"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := safetyEscapeYAMLSingleQuote(tc.input)
			if got != tc.want {
				t.Errorf("safetyEscapeYAMLSingleQuote(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestSafetyEscapeYAMLDoubleQuote(t *testing.T) {

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no special chars", "hello world", "hello world"},
		{"backslash", `path\to\file`, `path\\to\\file`},
		{"double quote", `say "hello"`, `say \"hello\"`},
		{"newline", "line1\nline2", `line1\nline2`},
		{"carriage return", "line1\rline2", `line1\rline2`},
		{"tab", "col1\tcol2", `col1\tcol2`},
		{"empty string", "", ""},
		{"all specials", "\"\\\n\r\t", `\"\\\n\r\t`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := safetyEscapeYAMLDoubleQuote(tc.input)
			if got != tc.want {
				t.Errorf("safetyEscapeYAMLDoubleQuote(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// ExpiresAt is never cleared when an approval resolves, so a resolved record
// stays past its TTL forever. Checking expiry before terminal state therefore
// let a retry hours later rewrite an APPROVED record to "expired" while
// leaving approved_by set — the audit trail then claimed a dangerous action
// had never been approved, though it had been approved and performed. The
// durable engine preserves this ordering (terminal-state check before expiry).
func TestApprovalResolvedRecordSurvivesLateRetry(t *testing.T) {
	s, store := setupTestServer(t)

	body := strings.NewReader(`{"action":"git push --force","resource":"main","reason":"deploy"}`)
	req := httptest.NewRequest("POST", "/api/v1/safety/approvals/request", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleApprovalRequestV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("request approval: got %d: %s", rec.Code, rec.Body.String())
	}
	var created map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("no approval id: %s", rec.Body.String())
	}

	approve := func() *httptest.ResponseRecorder {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", id)
		r := httptest.NewRequest("POST", "/api/v1/safety/approvals/"+id+"/approve", nil)
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
		w := httptest.NewRecorder()
		s.handleApprovalApproveV1(w, r)
		return w
	}

	if got := approve(); got.Code != http.StatusOK {
		t.Fatalf("first approve: got %d: %s", got.Code, got.Body.String())
	}

	// Push the durable record past its TTL, as wall-clock would.
	rec2, err := store.GetApproval(id)
	if err != nil || rec2 == nil {
		t.Fatalf("reload approval: %v (record=%v)", err, rec2)
	}
	rec2.ExpiresAt = time.Now().Add(-time.Hour)
	if err := store.UpdateApproval(rec2); err != nil {
		t.Fatalf("age approval: %v", err)
	}

	// A late retry must be refused as already-resolved, and must NOT rewrite
	// the record.
	if got := approve(); got.Code != http.StatusConflict {
		t.Fatalf("late retry: got %d, want 409", got.Code)
	}

	final, err := store.GetApproval(id)
	if err != nil || final == nil {
		t.Fatalf("reload approval: %v (record=%v)", err, final)
	}
	if final.Status != state.ApprovalApproved {
		t.Fatalf("status = %q after a late retry, want it to stay \"approved\" (approved_by=%q)", final.Status, final.ApprovedBy)
	}
}

func TestApprovalsHistoryTransitionsExpiredPendingApproval(t *testing.T) {
	s, store := setupTestServer(t)

	const approvalID = "apr-history-expired-regression"
	if err := store.CreateApproval(&state.Approval{
		ID:        approvalID,
		Action:    "dangerous-operation",
		Status:    state.ApprovalPending,
		CreatedAt: time.Now().Add(-2 * time.Hour),
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed approval: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/approvals/history", nil)
	rec := httptest.NewRecorder()
	s.handleApprovalsHistoryV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("history: got %d: %s", rec.Code, rec.Body.String())
	}

	var response ApprovalsListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode history response: %v", err)
	}
	for _, approval := range response.Approvals {
		if approval.ID == approvalID {
			if approval.Status != "expired" {
				t.Fatalf("history status = %q, want expired", approval.Status)
			}
			return
		}
	}
	t.Fatalf("expired approval %q missing from history: %+v", approvalID, response.Approvals)
}

func TestApprovalDecisionResponseSnapshotsResolvedStatus(t *testing.T) {
	s, store := setupTestServer(t)

	for _, tc := range []struct {
		name      string
		id        string
		handler   func(http.ResponseWriter, *http.Request)
		wantState string
	}{
		{
			name: "approve", id: "apr-snapshot-approve",
			handler: s.handleApprovalApproveV1, wantState: "approved",
		},
		{
			name: "deny", id: "apr-snapshot-deny",
			handler: s.handleApprovalDenyV1, wantState: "denied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.CreateApproval(&state.Approval{
				ID:        tc.id,
				Action:    "snapshot-action",
				Status:    state.ApprovalPending,
				CreatedAt: time.Now(),
				ExpiresAt: time.Now().Add(time.Hour),
			}); err != nil {
				t.Fatalf("seed approval: %v", err)
			}

			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", tc.id)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/safety/approvals/"+tc.id+"/"+tc.name, nil)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
			}

			var response ApprovalDecisionResponse
			if err := json.NewDecoder(rec.Body).Decode(&response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if response.ID != tc.id || response.Status != tc.wantState || response.Decision != tc.wantState {
				t.Fatalf("response = %+v, want resolved %q snapshot", response, tc.wantState)
			}
		})
	}
}

// bd-d2uxt: serve's approval surface is a view/controller over the durable
// approval engine. An approval created over HTTP must be visible to the
// engine (the same store `ntm approve list` reads), and an approval created
// by the engine must be visible over HTTP.
func TestApprovalsUnifiedWithDurableEngine(t *testing.T) {
	s, store := setupTestServer(t)
	eng := s.approvalEngine()
	if eng == nil {
		t.Fatal("approvalEngine() = nil with a configured state store")
	}

	// Engine-created approval shows up in the HTTP list.
	created, err := eng.Request(context.Background(), approvalpkg.RequestParams{
		Action:      "dangerous-op",
		Resource:    "res-1",
		Reason:      "test",
		RequestedBy: "cli-agent",
	})
	if err != nil {
		t.Fatalf("engine request: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/approvals?status=pending", nil)
	rec := httptest.NewRecorder()
	s.handleApprovalsListV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: got %d: %s", rec.Code, rec.Body.String())
	}
	var listResp ApprovalsListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	found := false
	for _, a := range listResp.Approvals {
		if a.ID == created.ID && a.Requestor == "cli-agent" && a.Status == "pending" {
			found = true
		}
	}
	if !found {
		t.Fatalf("engine-created approval %s missing from HTTP list: %+v", created.ID, listResp.Approvals)
	}

	// HTTP-created approval lands in the durable store the engine reads.
	body := strings.NewReader(`{"action":"http-op","resource":"res-2","reason":"via http"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/safety/approvals/request", body)
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(withRoleContext(req.Context(), &RoleContext{Role: RoleOperator, UserID: "web-user"}))
	rec = httptest.NewRecorder()
	s.handleApprovalRequestV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("request: got %d: %s", rec.Code, rec.Body.String())
	}
	var createResp map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	httpID, _ := createResp["id"].(string)
	durable, err := store.GetApproval(httpID)
	if err != nil || durable == nil {
		t.Fatalf("HTTP-created approval %q not in durable store: %v (record=%v)", httpID, err, durable)
	}
	if durable.RequestedBy != "web-user" {
		t.Fatalf("requested_by = %q, want RBAC principal \"web-user\"", durable.RequestedBy)
	}
}

// bd-d2uxt: the engine's SLB two-person rule must surface through HTTP — a
// second principal can approve, the requesting principal cannot.
func TestApprovalSLBRuleSurfacesThroughHTTP(t *testing.T) {
	s, store := setupTestServer(t)

	approveAs := func(id, user string) *httptest.ResponseRecorder {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", id)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/safety/approvals/"+id+"/approve", nil)
		ctx := withRoleContext(req.Context(), &RoleContext{Role: RoleAdmin, UserID: user})
		req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		s.handleApprovalApproveV1(rec, req)
		return rec
	}

	seed := func(id string) {
		t.Helper()
		if err := store.CreateApproval(&state.Approval{
			ID:          id,
			Action:      "force_release lock-1",
			RequestedBy: "requestor-a",
			RequiresSLB: true,
			Status:      state.ApprovalPending,
			CreatedAt:   time.Now(),
			ExpiresAt:   time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatalf("seed approval: %v", err)
		}
	}

	// Self-approval: the engine's SLB rule rejects it with 403.
	seed("apr-slb-http-self")
	if rec := approveAs("apr-slb-http-self", "requestor-a"); rec.Code != http.StatusForbidden {
		t.Fatalf("self-approve: got %d, want 403: %s", rec.Code, rec.Body.String())
	}

	// A second principal approves successfully; the durable record carries
	// the approver identity.
	seed("apr-slb-http-second")
	if rec := approveAs("apr-slb-http-second", "approver-b"); rec.Code != http.StatusOK {
		t.Fatalf("second-party approve: got %d, want 200: %s", rec.Code, rec.Body.String())
	}
	a, err := store.GetApproval("apr-slb-http-second")
	if err != nil || a == nil {
		t.Fatalf("reload approval: %v (record=%v)", err, a)
	}
	if a.Status != state.ApprovalApproved || a.ApprovedBy != "approver-b" {
		t.Fatalf("durable record = status %q approved_by %q, want approved by approver-b", a.Status, a.ApprovedBy)
	}
}

// TestApprovalRESTSurfacesSLBAssurance: an approval a reviewer granted in the
// installed slb under its same_host policy, which slb labels low assurance,
// reports that policy and assurance through GET /approvals/{id}, the list and
// the history (bd-4tam8). The server never runs slb itself (EnableSLB=false);
// the CLI's engine applies slb's decision to the state store they share.
func TestApprovalRESTSurfacesSLBAssurance(t *testing.T) {
	if _, err := exec.LookPath("slb"); err != nil {
		t.Skip("slb not installed")
	}
	s, store := setupTestServer(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NAME", "")
	t.Chdir(t.TempDir())
	slbJSON := func(args ...string) map[string]any {
		t.Helper()
		cmd := exec.Command("slb", args...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		var doc map[string]any
		if err != nil || json.Unmarshal(out, &doc) != nil {
			t.Fatalf("slb %s: %v\n%s%s", args[0], err, out, stderr.String())
		}
		return doc
	}
	slbJSON("init", "--json")
	if set := slbJSON("config", "set", "general.approval_policy", "same_host", "--json"); set["approval_policy"] != "same_host" {
		t.Fatalf("slb config set general.approval_policy same_host = %v", set)
	}
	requester := slbJSON("session", "start", "--agent", "requester", "--program", "ntm-test", "--model", "test", "--json")
	reviewer := slbJSON("session", "start", "--agent", "reviewer", "--program", "ntm-test", "--model", "test", "--json")
	requesterID, _ := requester["session_id"].(string)
	reviewerID, _ := reviewer["session_id"].(string)
	reviewerKey, _ := reviewer["session_key"].(string)
	if requesterID == "" || reviewerID == "" || reviewerKey == "" {
		t.Fatalf("slb sessions: requester %v, reviewer %v", requester, reviewer)
	}

	cliEngine := approvalpkg.New(store, nil, nil, approvalpkg.DefaultConfig())
	t.Setenv("SLB_SESSION_ID", requesterID)
	requested, err := cliEngine.Request(context.Background(), approvalpkg.RequestParams{
		Action: "force_release", Resource: "internal/b.go", Reason: "holder is stale", RequestedBy: "alice", RequiresSLB: true,
	})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	t.Setenv("SLB_SESSION_ID", "")
	slbRequest, mirrored := strings.CutPrefix(requested.CorrelationID, "slb:")
	if !mirrored || slbRequest == "" {
		t.Fatalf("CorrelationID = %q, want slb:<request_id>", requested.CorrelationID)
	}
	if decided := slbJSON("approve", "--json", "--session-id", reviewerID, "--session-key", reviewerKey, "--", slbRequest); decided["request_status"] != "approved" || decided["assurance"] != "same_host" {
		t.Fatalf("slb approve = %v, want an approved request with same_host assurance", decided)
	}
	if checked, err := cliEngine.Check(context.Background(), requested.ID); err != nil || checked.Status != state.ApprovalApproved {
		t.Fatalf("Check after slb approve = %+v, %v; want approved", checked, err)
	}

	serve := func(handler http.HandlerFunc, path, id string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("id", id)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		}
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	wantEvidence := func(record map[string]any, body string) {
		t.Helper()
		if record["id"] != requested.ID || record["status"] != "approved" || record["approved_by"] != "slb:reviewer" ||
			record["slb_approval_policy"] != "same_host" || record["slb_assurance"] != "same_host" {
			t.Fatalf("approval %s\nwant %s approved by slb:reviewer with slb_approval_policy and slb_assurance same_host", body, requested.ID)
		}
	}

	body := serve(s.handleApprovalGetV1, "/api/v1/approvals/"+requested.ID, requested.ID)
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode get: %v\n%s", err, body)
	}
	wantEvidence(got, body)
	for _, listing := range []struct {
		path    string
		handler http.HandlerFunc
	}{
		{"/api/v1/approvals", s.handleApprovalsListV1},
		{"/api/v1/approvals/history", s.handleApprovalsHistoryV1},
	} {
		body := serve(listing.handler, listing.path, "")
		var list struct {
			Approvals []map[string]any `json:"approvals"`
		}
		if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Approvals) != 1 {
			t.Fatalf("GET %s: %v\n%s\nwant one approval", listing.path, err, body)
		}
		wantEvidence(list.Approvals[0], body)
	}
}

// Without a state store the approval endpoints fail closed (503) instead of
// silently keeping decisions in process-local memory.
func TestApprovalEndpointsFailClosedWithoutStateStore(t *testing.T) {
	s := New(Config{})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/approvals", nil)
	rec := httptest.NewRecorder()
	s.handleApprovalsListV1(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("list without store: got %d, want 503: %s", rec.Code, rec.Body.String())
	}

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", "apr-x")
	req = httptest.NewRequest(http.MethodPost, "/api/v1/safety/approvals/apr-x/approve", nil)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec = httptest.NewRecorder()
	s.handleApprovalApproveV1(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("approve without store: got %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestRobotHealthAndAttentionParityPolicyDecisionsAndMTLSClientCN(t *testing.T) {
	t.Parallel()
	s, store := setupTestServer(t)

	// 1. GET /api/robot/health delegates to real robot.GetHealth() with deprecation headers and zero stub notes.
	req := httptest.NewRequest(http.MethodGet, "/api/robot/health", nil)
	rec := httptest.NewRecorder()
	s.handleRobotHealth(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/robot/health status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "requires robot package integration") {
		t.Fatalf("GET /api/robot/health still returned stub note: %s", rec.Body.String())
	}
	if rec.Header().Get("Deprecation") != "true" {
		t.Fatalf("Deprecation header = %q, want \"true\"", rec.Header().Get("Deprecation"))
	}
	if !strings.Contains(rec.Header().Get("Link"), "/api/v1/robot/health") {
		t.Fatalf("Link header = %q, want /api/v1/robot/health successor", rec.Header().Get("Link"))
	}

	// 2. GET /api/v1/robot/attention returns cursor-replayable AttentionOutput sorted by severity.
	feedCfg := robot.DefaultAttentionFeedConfig()
	feedCfg.JournalSize = 4
	feed := robot.NewAttentionFeed(feedCfg)
	s.attentionFeed = feed
	t.Cleanup(feed.Stop)

	feed.Append(robot.AttentionEvent{
		Session:       "alpha",
		Category:      robot.EventCategoryAlert,
		Type:          robot.EventTypeAlertWarning,
		Actionability: robot.ActionabilityInteresting,
		Severity:      robot.SeverityWarning,
		Summary:       "warning event",
	})
	evCrit := feed.Append(robot.AttentionEvent{
		Session:       "alpha",
		Category:      robot.EventCategoryAlert,
		Type:          robot.EventTypeAlertAttentionRequired,
		Actionability: robot.ActionabilityActionRequired,
		Severity:      robot.SeverityCritical,
		Summary:       "critical event",
		NextActions: []robot.NextAction{
			{Action: "robot-tail", Args: "--robot-tail=alpha"},
		},
	})

	req = httptest.NewRequest(http.MethodGet, "/api/v1/robot/attention?cursor=0", nil)
	rec = httptest.NewRecorder()
	s.handleRobotAttentionV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/robot/attention status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var attnOut robot.AttentionOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &attnOut); err != nil {
		t.Fatalf("decode AttentionOutput: %v (%s)", err, rec.Body.String())
	}
	if !attnOut.Success || len(attnOut.Items) != 2 {
		t.Fatalf("AttentionOutput = %+v, want 2 items", attnOut)
	}
	if attnOut.Items[0].Severity != robot.SeverityCritical || attnOut.Items[1].Severity != robot.SeverityWarning {
		t.Fatalf("items order = [%s, %s], want [critical, warning]", attnOut.Items[0].Severity, attnOut.Items[1].Severity)
	}
	if attnOut.CursorInfo == nil || attnOut.CursorInfo.EndCursor != evCrit.Cursor {
		t.Fatalf("cursor_info = %+v, want end_cursor=%d", attnOut.CursorInfo, evCrit.Cursor)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/robot/attention?cursor=0&action_required=true", nil)
	rec = httptest.NewRecorder()
	s.handleRobotAttentionV1(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("action_required filter status = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &attnOut); err != nil {
		t.Fatalf("decode filtered AttentionOutput: %v", err)
	}
	if len(attnOut.Items) != 1 || attnOut.Items[0].Severity != robot.SeverityCritical {
		t.Fatalf("action_required items = %+v, want only critical item", attnOut.Items)
	}

	// Overflow ring buffer (size 4) so cursor 1 expires and verify 409 CURSOR_EXPIRED.
	for i := 0; i < 6; i++ {
		feed.Append(robot.AttentionEvent{
			Session:       "alpha",
			Category:      robot.EventCategorySystem,
			Type:          robot.EventTypeAlertWarning,
			Actionability: robot.ActionabilityInteresting,
			Severity:      robot.SeverityInfo,
			Summary:       "churn",
		})
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/robot/attention?cursor=1", nil)
	rec = httptest.NewRecorder()
	s.handleRobotAttentionV1(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expired cursor status = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/v1/policy/decisions enforces PermSystemConfig RBAC and exposes durable AuditDecision rows.
	if _, err := store.RecordAuditDecision(&state.AuditDecision{
		DecisionType: "ack",
		DecisionAt:   time.Now().UTC(),
		ActorType:    "user",
		ActorID:      "admin-1",
		EntityType:   "attention_item",
		EntityID:     "attn-42",
		Reason:       "verified",
	}); err != nil {
		t.Fatalf("RecordAuditDecision: %v", err)
	}

	s.auth.Mode = AuthModeOIDC // enable RBAC enforcement on router
	viewerReq := httptest.NewRequest(http.MethodGet, "/api/v1/policy/decisions", nil)
	viewerReq = viewerReq.WithContext(withRoleContext(viewerReq.Context(), &RoleContext{Role: RoleViewer, UserID: "viewer-1"}))
	viewerRec := httptest.NewRecorder()
	s.RequirePermission(PermSystemConfig)(http.HandlerFunc(s.handlePolicyDecisionsV1)).ServeHTTP(viewerRec, viewerReq)
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("viewer status = %d, want 403: %s", viewerRec.Code, viewerRec.Body.String())
	}

	adminReq := httptest.NewRequest(http.MethodGet, "/api/v1/policy/decisions?entity_type=attention_item", nil)
	adminReq = adminReq.WithContext(withRoleContext(adminReq.Context(), &RoleContext{Role: RoleAdmin, UserID: "admin-1"}))
	adminRec := httptest.NewRecorder()
	s.RequirePermission(PermSystemConfig)(http.HandlerFunc(s.handlePolicyDecisionsV1)).ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin status = %d, want 200: %s", adminRec.Code, adminRec.Body.String())
	}
	var decOut robot.PolicyDecisionsOutput
	if err := json.Unmarshal(adminRec.Body.Bytes(), &decOut); err != nil {
		t.Fatalf("decode PolicyDecisionsOutput: %v", err)
	}
	if !decOut.Success || decOut.Count != 1 || decOut.Decisions[0].EntityID != "attn-42" {
		t.Fatalf("PolicyDecisionsOutput = %+v, want 1 attn-42 decision", decOut)
	}

	// 4. buildMTLSConfig() enforces MTLS.ClientCN when configured.
	certDir := t.TempDir()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(certDir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(certDir, "server.pem")
	keyPath := filepath.Join(certDir, "server.key")
	if err := os.WriteFile(certPath, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}

	mtlsSrv := New(Config{
		Auth: AuthConfig{
			Mode: AuthModeMTLS,
			MTLS: MTLSConfig{
				CertFile:     certPath,
				KeyFile:      keyPath,
				ClientCAFile: caPath,
				ClientCN:     "trusted-agent",
			},
		},
	})
	tlsCfg, err := mtlsSrv.buildMTLSConfig()
	if err != nil {
		t.Fatalf("buildMTLSConfig: %v", err)
	}
	if tlsCfg.VerifyConnection == nil {
		t.Fatal("expected VerifyConnection hook when ClientCN is set")
	}

	makeLeaf := func(cn string) *x509.Certificate {
		t.Helper()
		leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		leafTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, leafTmpl, caTmpl, &leafKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		_ = caCert
		return leaf
	}

	if err := tlsCfg.VerifyConnection(tls.ConnectionState{PeerCertificates: []*x509.Certificate{makeLeaf("trusted-agent")}}); err != nil {
		t.Fatalf("VerifyConnection rejected matching CN: %v", err)
	}
	if err := tlsCfg.VerifyConnection(tls.ConnectionState{PeerCertificates: []*x509.Certificate{makeLeaf("rogue-agent")}}); err == nil {
		t.Fatal("VerifyConnection accepted mismatched CN")
	}
}

func TestSafetyInstallPreChecksAllFilesAndPolicyResetUsesHardenedYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projDir := t.TempDir()

	// Pre-create ONLY the 3rd file (claude hook) so !force must fail with 409
	// WITHOUT creating gitWrapper or rmWrapper on disk.
	hookPath := filepath.Join(home, ".claude", "hooks", "PreToolUse", "ntm-safety.sh")
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := &Server{projectDir: projDir}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/safety/install", strings.NewReader(`{"force":false}`))
	rr := httptest.NewRecorder()
	s.handleSafetyInstallV1(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("handleSafetyInstallV1 existing hook status = %d, want %d (body=%s)", rr.Code, http.StatusConflict, rr.Body.String())
	}
	binDir := filepath.Join(home, ".ntm", "bin")
	for _, wrapper := range []string{"git", "rm"} {
		if _, err := os.Stat(filepath.Join(binDir, wrapper)); !os.IsNotExist(err) {
			t.Fatalf("handleSafetyInstallV1 wrote partial %s wrapper despite pre-check failure (err=%v)", wrapper, err)
		}
	}

	// Policy reset must emit the canonical hardened DefaultPolicyYAML.
	resetReq := httptest.NewRequest(http.MethodPost, "/api/v1/policy/reset", nil)
	resetRR := httptest.NewRecorder()
	s.handlePolicyResetV1(resetRR, resetReq)
	if resetRR.Code != http.StatusOK {
		t.Fatalf("handlePolicyResetV1 status = %d, want 200 (body=%s)", resetRR.Code, resetRR.Body.String())
	}
	var resetResp PolicyResetResponse
	if err := json.Unmarshal(resetRR.Body.Bytes(), &resetResp); err != nil {
		t.Fatalf("decode reset response: %v (body=%s)", err, resetRR.Body.String())
	}
	wantPolicyPath := filepath.Join(home, ".ntm", "policy.yaml")
	if resetResp.PolicyPath != wantPolicyPath {
		t.Fatalf("reset policy_path = %q, want %q", resetResp.PolicyPath, wantPolicyPath)
	}
	policyBytes, err := os.ReadFile(resetResp.PolicyPath)
	if err != nil {
		t.Fatalf("read reset policy.yaml: %v", err)
	}
	if !strings.Contains(string(policyBytes), "no-optional-locks") {
		t.Fatalf("reset policy.yaml did not emit hardened canonical DefaultPolicyYAML:\n%s", string(policyBytes))
	}

	// OPERATION_CANCELED must map to 409 Conflict.
	if got := robotErrorHTTPStatus("OPERATION_CANCELED"); got != http.StatusConflict {
		t.Fatalf("robotErrorHTTPStatus(OPERATION_CANCELED) = %d, want %d", got, http.StatusConflict)
	}
}

func TestRobotDigestV1_QueryParamsIsolationAndCursorExpired(t *testing.T) {
	t.Parallel()
	s, _ := setupTestServer(t)

	feedCfg := robot.DefaultAttentionFeedConfig()
	feedCfg.JournalSize = 3
	feed := robot.NewAttentionFeed(feedCfg)
	s.attentionFeed = feed
	t.Cleanup(feed.Stop)

	feed.Append(robot.AttentionEvent{
		Session:       "sess-a",
		Category:      robot.EventCategoryAlert,
		Type:          robot.EventTypeAlertAttentionRequired,
		Actionability: robot.ActionabilityActionRequired,
		Severity:      robot.SeverityCritical,
		Summary:       "alpha critical",
	})
	feed.Append(robot.AttentionEvent{
		Session:       "sess-b",
		Category:      robot.EventCategoryAlert,
		Type:          robot.EventTypeAlertWarning,
		Actionability: robot.ActionabilityInteresting,
		Severity:      robot.SeverityWarning,
		Summary:       "beta warning",
	})

	// Invalid cursor must return 400 Bad Request.
	badReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/digest?cursor=-5", nil)
	badRec := httptest.NewRecorder()
	s.handleRobotDigestV1(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status = %d, want 400: %s", badRec.Code, badRec.Body.String())
	}

	// Session filter must isolate sess-a from server-scoped feed.
	okReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/digest?cursor=0&session=sess-a&action_required_limit=2", nil)
	okRec := httptest.NewRecorder()
	s.handleRobotDigestV1(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid digest status = %d, want 200: %s", okRec.Code, okRec.Body.String())
	}
	if !strings.Contains(okRec.Body.String(), "alpha critical") || strings.Contains(okRec.Body.String(), "beta warning") {
		t.Fatalf("digest did not honor server feed + session filter: %s", okRec.Body.String())
	}

	// Overflow ring buffer so cursor=1 expires -> 409 Conflict with CURSOR_EXPIRED.
	for i := 0; i < 5; i++ {
		feed.Append(robot.AttentionEvent{
			Session:       "sess-a",
			Category:      robot.EventCategorySystem,
			Type:          robot.EventTypeAlertWarning,
			Actionability: robot.ActionabilityBackground,
			Severity:      robot.SeverityInfo,
			Summary:       "churn",
		})
	}
	expReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/digest?cursor=1", nil)
	expRec := httptest.NewRecorder()
	s.handleRobotDigestV1(expRec, expReq)
	if expRec.Code != http.StatusConflict || !strings.Contains(expRec.Body.String(), robot.ErrCodeCursorExpired) {
		t.Fatalf("expired digest cursor = %d body=%s, want 409 CURSOR_EXPIRED", expRec.Code, expRec.Body.String())
	}
}
