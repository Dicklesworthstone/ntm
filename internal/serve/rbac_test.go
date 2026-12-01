package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Exercise the permission middleware actually mounted on each legacy route.
// Authentication's role extraction is tested separately: injecting a context at
// that boundary lets this test prove that a missing or unprivileged identity
// cannot reach a handler, without mutating the process-wide role permissions.
func TestLegacyRoutesEnforcePermissions(t *testing.T) {
	srv := New(Config{})
	t.Cleanup(srv.Stop)
	want := map[string]Permission{
		"/events":                   PermReadEvents,
		"/api/sessions":             PermReadSessions,
		"/api/sessions/{id}":        PermReadSessions,
		"/api/sessions/{id}/agents": PermReadAgents,
		"/api/sessions/{id}/events": PermReadEvents,
		"/api/robot/status":         PermReadHealth,
		"/api/robot/health":         PermReadHealth,
	}
	seen := make(map[string]bool)
	globalMiddlewareCount := len(srv.Router().Middlewares())
	err := chi.Walk(srv.Router(), func(method, path string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		permission, ok := want[path]
		if !ok || method != http.MethodGet {
			return nil
		}
		seen[path] = true
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				role *RoleContext
				code int
			}{
				{"missing identity", nil, http.StatusForbidden},
				{"unprivileged identity", &RoleContext{Role: Role("unprivileged"), UserID: "test-user"}, http.StatusForbidden},
				{"viewer", &RoleContext{Role: RoleViewer, UserID: "test-user"}, http.StatusOK},
				{"operator", &RoleContext{Role: RoleOperator, UserID: "test-user"}, http.StatusOK},
				{"admin", &RoleContext{Role: RoleAdmin, UserID: "test-user"}, http.StatusOK},
			} {
				t.Run(tc.name, func(t *testing.T) {
					called := false
					handler := chi.Chain(middlewares[globalMiddlewareCount:]...).HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						called = true
						w.WriteHeader(http.StatusOK)
					})
					req := httptest.NewRequest(http.MethodGet, strings.ReplaceAll(path, "{id}", "test-session"), nil)
					if tc.role != nil {
						req = req.WithContext(withRoleContext(req.Context(), tc.role))
					}
					rr := httptest.NewRecorder()
					handler.ServeHTTP(rr, req)
					t.Logf("request=%s status=%d body=%s", req.URL.Path, rr.Code, rr.Body.String())
					if rr.Code != tc.code || called != (tc.code == http.StatusOK) {
						t.Fatalf("status=%d called=%t, want status=%d: %s", rr.Code, called, tc.code, rr.Body.String())
					}
					if tc.code == http.StatusForbidden {
						var response APIError
						if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
							t.Fatalf("decode error envelope: %v", err)
						}
						if response.Success || response.ErrorCode != ErrCodeForbidden {
							t.Fatalf("unexpected denial envelope: %+v", response)
						}
						if tc.role != nil && !strings.Contains(response.Error, string(permission)) {
							t.Errorf("route requires wrong permission: %s, want %s", response.Error, permission)
						}
					}
				})
			}
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for path := range want {
		if !seen[path] {
			t.Errorf("legacy route missing from served router: %s", path)
		}
	}
}

func TestParseRole(t *testing.T) {
	tests := []struct {
		input    string
		expected Role
	}{
		{"admin", RoleAdmin},
		{"Admin", RoleAdmin},
		{"ADMIN", RoleAdmin},
		{"operator", RoleOperator},
		{"Operator", RoleOperator},
		{"viewer", RoleViewer},
		{"Viewer", RoleViewer},
		{" viewer ", RoleViewer},
		{"none", RoleNone},
		{"unknown", RoleNone}, // Fails closed to RoleNone
		{"", RoleNone},        // Fails closed to RoleNone
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result := ParseRole(tc.input)
			if result != tc.expected {
				t.Errorf("ParseRole(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func TestRoleHasPermission(t *testing.T) {
	tests := []struct {
		role Role
		perm Permission
		want bool
	}{
		// Viewer permissions
		{RoleViewer, PermReadSessions, true},
		{RoleViewer, PermReadAgents, true},
		{RoleViewer, PermWriteSessions, false},
		{RoleViewer, PermDangerousOps, false},
		{RoleViewer, PermApproveRequests, false},

		// Operator permissions
		{RoleOperator, PermReadSessions, true},
		{RoleOperator, PermWriteSessions, true},
		{RoleOperator, PermWriteAgents, true},
		{RoleOperator, PermDangerousOps, false},
		{RoleOperator, PermApproveRequests, false},

		// Admin permissions
		{RoleAdmin, PermReadSessions, true},
		{RoleAdmin, PermWriteSessions, true},
		{RoleAdmin, PermDangerousOps, true},
		{RoleAdmin, PermApproveRequests, true},
		{RoleAdmin, PermForceRelease, true},
	}

	for _, tc := range tests {
		t.Run(string(tc.role)+"_"+string(tc.perm), func(t *testing.T) {
			result := tc.role.HasPermission(tc.perm)
			if result != tc.want {
				t.Errorf("%s.HasPermission(%s) = %v, want %v", tc.role, tc.perm, result, tc.want)
			}
		})
	}
}

func TestRoleHierarchy(t *testing.T) {
	// Admin > Operator > Viewer
	if roleHierarchy(RoleAdmin) <= roleHierarchy(RoleOperator) {
		t.Error("Admin should have higher hierarchy than Operator")
	}
	if roleHierarchy(RoleOperator) <= roleHierarchy(RoleViewer) {
		t.Error("Operator should have higher hierarchy than Viewer")
	}
	if roleHierarchy(RoleViewer) <= 0 {
		t.Error("Viewer should have positive hierarchy")
	}
}

func TestRoleFromContext(t *testing.T) {
	// Test with no role context
	ctx := context.Background()
	if rc := RoleFromContext(ctx); rc != nil {
		t.Error("Expected nil for context without role")
	}

	// Test with role context
	rc := &RoleContext{
		Role:   RoleOperator,
		UserID: "test-user",
	}
	ctx = withRoleContext(ctx, rc)
	extracted := RoleFromContext(ctx)
	if extracted == nil {
		t.Fatal("Expected role context to be present")
	}
	if extracted.Role != RoleOperator {
		t.Errorf("Role = %q, want %q", extracted.Role, RoleOperator)
	}
	if extracted.UserID != "test-user" {
		t.Errorf("UserID = %q, want %q", extracted.UserID, "test-user")
	}
}

func TestExtractUserIDFromClaims(t *testing.T) {
	tests := []struct {
		name   string
		claims map[string]interface{}
		want   string
	}{
		{
			name:   "sub claim",
			claims: map[string]interface{}{"sub": "user-123"},
			want:   "user-123",
		},
		{
			name:   "email claim",
			claims: map[string]interface{}{"email": "user@example.com"},
			want:   "user@example.com",
		},
		{
			name:   "preferred_username",
			claims: map[string]interface{}{"preferred_username": "jdoe"},
			want:   "jdoe",
		},
		{
			name:   "sub takes precedence",
			claims: map[string]interface{}{"sub": "user-123", "email": "other@example.com"},
			want:   "user-123",
		},
		{
			name:   "empty claims",
			claims: map[string]interface{}{},
			want:   "anonymous",
		},
		{
			name:   "nil claims",
			claims: nil,
			want:   "anonymous",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := extractUserIDFromClaims(tc.claims)
			if result != tc.want {
				t.Errorf("extractUserIDFromClaims() = %q, want %q", result, tc.want)
			}
		})
	}
}

func TestServerExtractRoleFromClaims(t *testing.T) {
	tests := []struct {
		name     string
		authMode AuthMode
		role     Role
		claims   map[string]interface{}
		want     Role
	}{
		{
			name:     "local mode gets admin",
			authMode: AuthModeLocal,
			claims:   nil,
			want:     RoleAdmin,
		},
		{
			name:     "role claim direct",
			authMode: AuthModeAPIKey,
			claims:   map[string]interface{}{"role": "operator"},
			want:     RoleOperator,
		},
		{
			name:     "roles array - highest wins",
			authMode: AuthModeAPIKey,
			claims:   map[string]interface{}{"roles": []interface{}{"viewer", "admin"}},
			want:     RoleAdmin,
		},
		{
			name:     "ntm_role custom claim",
			authMode: AuthModeAPIKey,
			claims:   map[string]interface{}{"ntm_role": "admin"},
			want:     RoleAdmin,
		},
		{
			name:     "keycloak realm_access format",
			authMode: AuthModeOIDC,
			claims: map[string]interface{}{
				"realm_access": map[string]interface{}{
					"roles": []interface{}{"operator"},
				},
			},
			want: RoleOperator,
		},
		{
			name:     "no role defaults to viewer",
			authMode: AuthModeAPIKey,
			claims:   map[string]interface{}{"sub": "user-123"},
			want:     RoleViewer,
		},
		{
			name:     "explicit unknown API key role remains unprivileged",
			authMode: AuthModeAPIKey,
			role:     Role("none"),
			claims:   map[string]interface{}{"role": "none"},
			want:     Role("none"),
		},
		{
			name:     "explicit unknown mTLS role remains unprivileged",
			authMode: AuthModeMTLS,
			role:     Role("none"),
			claims:   map[string]interface{}{"role": "admin"},
			want:     Role("none"),
		},
		{
			name:     "configured credential role controls access",
			authMode: AuthModeAPIKey,
			role:     RoleViewer,
			claims:   map[string]interface{}{"role": "admin"},
			want:     RoleViewer,
		},
		{
			name:     "OIDC explicit role none fails closed",
			authMode: AuthModeOIDC,
			claims:   map[string]interface{}{"role": "none"},
			want:     RoleNone,
		},
		{
			name:     "OIDC explicit unknown role fails closed",
			authMode: AuthModeOIDC,
			claims:   map[string]interface{}{"role": "suspended"},
			want:     RoleNone,
		},
		{
			name:     "OIDC explicit empty roles array fails closed",
			authMode: AuthModeOIDC,
			claims:   map[string]interface{}{"roles": []interface{}{}},
			want:     RoleNone,
		},
		{
			name:     "OIDC explicit unknown roles array fails closed",
			authMode: AuthModeOIDC,
			claims:   map[string]interface{}{"roles": []interface{}{"none", "revoked"}},
			want:     RoleNone,
		},
		{
			name:     "OIDC realm_access unknown roles fails closed",
			authMode: AuthModeOIDC,
			claims: map[string]interface{}{
				"realm_access": map[string]interface{}{
					"roles": []interface{}{"banned"},
				},
			},
			want: RoleNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{auth: AuthConfig{Mode: tc.authMode, Role: tc.role}}
			result := s.extractRoleFromClaims(tc.claims)
			if result != tc.want {
				t.Errorf("extractRoleFromClaims() = %q, want %q", result, tc.want)
			}
		})
	}
}

func TestRequirePermission(t *testing.T) {
	s := &Server{}

	// Create a test handler that just returns 200 OK
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name       string
		role       Role
		permission Permission
		wantCode   int
	}{
		{
			name:       "admin has dangerous ops",
			role:       RoleAdmin,
			permission: PermDangerousOps,
			wantCode:   http.StatusOK,
		},
		{
			name:       "operator lacks dangerous ops",
			role:       RoleOperator,
			permission: PermDangerousOps,
			wantCode:   http.StatusForbidden,
		},
		{
			name:       "viewer lacks write",
			role:       RoleViewer,
			permission: PermWriteSessions,
			wantCode:   http.StatusForbidden,
		},
		{
			name:       "operator has write",
			role:       RoleOperator,
			permission: PermWriteSessions,
			wantCode:   http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Wrap handler with permission middleware
			handler := s.RequirePermission(tc.permission)(testHandler)

			// Create request with role context
			req := httptest.NewRequest("GET", "/test", nil)
			rc := &RoleContext{Role: tc.role, UserID: "test-user"}
			ctx := withRoleContext(req.Context(), rc)
			req = req.WithContext(ctx)

			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", w.Code, tc.wantCode)
			}
		})
	}
}

// api_key and mtls callers carry no role in the credential itself, so
// authenticateRequest must supply one. Returning nil claims left RBAC with an
// empty claim set that fell through to RoleViewer, which holds no write
// permission — so enabling authentication turned every mutating endpoint into a
// 403 and no test covered it.
func TestAuthenticateRequestGrantsRoleForSharedCredentials(t *testing.T) {
	t.Run("api key defaults to admin", func(t *testing.T) {
		s := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sessions", nil)
		r.Header.Set("Authorization", "Bearer secret")

		claims, err := s.authenticateRequest(r)
		if err != nil {
			t.Fatalf("authenticateRequest: %v", err)
		}
		if claims == nil {
			t.Fatal("claims are nil; RBAC would fall through to viewer")
		}
		if got := s.extractRoleFromClaims(claims); got != RoleAdmin {
			t.Fatalf("role = %q, want %q", got, RoleAdmin)
		}
		if !RoleAdmin.HasPermission(PermWriteSessions) {
			t.Fatal("admin must hold sessions:write")
		}
	})

	t.Run("api key honors a configured lower role", func(t *testing.T) {
		s := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret", Role: RoleViewer}}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
		r.Header.Set("Authorization", "Bearer secret")

		claims, err := s.authenticateRequest(r)
		if err != nil {
			t.Fatalf("authenticateRequest: %v", err)
		}
		if got := s.extractRoleFromClaims(claims); got != RoleViewer {
			t.Fatalf("role = %q, want %q", got, RoleViewer)
		}
	})

	t.Run("bad api key still fails closed", func(t *testing.T) {
		s := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/sessions", nil)
		r.Header.Set("Authorization", "Bearer wrong")

		if _, err := s.authenticateRequest(r); err == nil {
			t.Fatal("an invalid api key must be rejected")
		}
	})
}

// The write API must actually work once authentication is enabled: a valid key
// reaches a permission-gated handler instead of being refused by RBAC.
func TestAuthenticatedAPIKeyReachesWriteGatedRoute(t *testing.T) {
	s := &Server{auth: AuthConfig{Mode: AuthModeAPIKey, APIKey: "secret"}}

	reached := false
	handler := s.authMiddlewareFunc(
		s.rbacMiddleware(
			s.RequirePermission(PermWriteSessions)(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					reached = true
					w.WriteHeader(http.StatusOK)
				}),
			),
		),
	)

	r := httptest.NewRequest(http.MethodPost, "/api/v1/sessions", nil)
	r.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)

	if rec.Code != http.StatusOK || !reached {
		t.Fatalf("authenticated write got status=%d reached=%t body=%s", rec.Code, reached, rec.Body.String())
	}
}

// Chi applies a sub-router's Use middlewares before routing, hence before an
// inline With chain, and an idempotency replay returns without calling next — so
// with idempotencyMiddleware on the sub-router, a replayed request never reached
// RequirePermission. The key also carried no principal, so one caller's cached
// response was served to another who reused the key.
func TestIdempotencyReplayStillEnforcesPermission(t *testing.T) {
	srv, _ := setupTestServer(t)

	calls := 0
	target := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"job":"created"}`))
	})
	// Production order: RequirePermission runs BEFORE idempotencyMiddleware, which
	// is what `With(RequirePermission(...), s.idempotencyMiddleware)` produces.
	// Nesting idempotency outside the permission check is the vulnerable shape.
	//
	// rbacMiddleware is deliberately not in this chain: it derives the role from
	// auth claims and would replace the injected RoleContext with admin in local
	// mode, so the per-caller distinction under test would vanish.
	handler := srv.RequirePermission(PermWriteJobs)(srv.idempotencyMiddleware(target))

	authorized := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", nil)
		r.Header.Set("Idempotency-Key", "shared-key")
		r = r.WithContext(withRoleContext(r.Context(), &RoleContext{Role: RoleAdmin, UserID: "alice"}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	// First call runs the handler and caches the response.
	if rec := authorized(); rec.Code != http.StatusOK {
		t.Fatalf("first authorized call status=%d body=%s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	// Same principal replaying the same key is served from cache.
	rec := authorized()
	if rec.Code != http.StatusOK || rec.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("replay status=%d replay-header=%q", rec.Code, rec.Header().Get("X-Idempotent-Replay"))
	}
	if calls != 1 {
		t.Fatalf("replay re-ran the handler: calls = %d", calls)
	}

	// A viewer reusing the same key must be refused, not handed the cached
	// response of an authorized caller.
	viewerReq := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", nil)
	viewerReq.Header.Set("Idempotency-Key", "shared-key")
	viewerReq = viewerReq.WithContext(withRoleContext(viewerReq.Context(), &RoleContext{Role: RoleViewer, UserID: "bob"}))
	viewerRec := httptest.NewRecorder()
	handler.ServeHTTP(viewerRec, viewerReq)

	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("viewer replay status=%d body=%s, want 403", viewerRec.Code, viewerRec.Body.String())
	}
	if strings.Contains(viewerRec.Body.String(), "created") {
		t.Fatalf("viewer received the authorized caller's cached response: %s", viewerRec.Body.String())
	}
	if calls != 1 {
		t.Fatalf("viewer reached the handler: calls = %d", calls)
	}
}

// The principal is part of the key, so the same key from different callers does
// not collide.
func TestScopedIdempotencyKeyIncludesPrincipal(t *testing.T) {
	newReq := func(rc *RoleContext) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/jobs", nil)
		r.Header.Set("Idempotency-Key", "same-key")
		if rc != nil {
			r = r.WithContext(withRoleContext(r.Context(), rc))
		}
		return r
	}

	alice := scopedIdempotencyKey(newReq(&RoleContext{Role: RoleAdmin, UserID: "alice"}))
	bob := scopedIdempotencyKey(newReq(&RoleContext{Role: RoleAdmin, UserID: "bob"}))
	anon := scopedIdempotencyKey(newReq(nil))

	if alice == bob {
		t.Fatal("different principals produced the same idempotency key")
	}
	for name, key := range map[string]string{"alice": alice, "bob": bob, "anonymous": anon} {
		if key == "" {
			t.Fatalf("%s produced an empty key", name)
		}
		if !strings.Contains(key, "same-key") {
			t.Fatalf("%s key lost the client key: %q", name, key)
		}
	}
	// No Idempotency-Key means no caching at all.
	if got := scopedIdempotencyKey(httptest.NewRequest(http.MethodPost, "/api/v1/jobs", nil)); got != "" {
		t.Fatalf("missing Idempotency-Key produced %q, want empty", got)
	}
}

func TestExtractRoleFromClaims_ExplicitNullAndNonStringFailClosed(t *testing.T) {
	t.Parallel()
	srv := &Server{auth: AuthConfig{Mode: AuthModeOIDC}}

	tests := []struct {
		name   string
		claims map[string]interface{}
		want   Role
	}{
		{"explicit null role", map[string]interface{}{"role": nil}, RoleNone},
		{"explicit null roles", map[string]interface{}{"roles": nil}, RoleNone},
		{"non-array roles string", map[string]interface{}{"roles": "revoked"}, RoleNone},
		{"non-string custom claim", map[string]interface{}{"ntm_role": 123}, RoleNone},
		{"explicit null realm_access", map[string]interface{}{"realm_access": nil}, RoleNone},
		{"explicit null realm_access roles", map[string]interface{}{"realm_access": map[string]interface{}{"roles": nil}}, RoleNone},
		{"typed string slice roles", map[string]interface{}{"roles": []string{"viewer", "operator"}}, RoleOperator},
		{"absent role claims still default to viewer", map[string]interface{}{"sub": "alice"}, RoleViewer},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := srv.extractRoleFromClaims(tc.claims); got != tc.want {
				t.Errorf("extractRoleFromClaims(%v) = %q, want %q", tc.claims, got, tc.want)
			}
		})
	}
}

func TestAuthorizeProjectDirOverride_ConfinesNonAdminCallers(t *testing.T) {
	t.Parallel()
	allowedRoot := t.TempDir()
	allowedChild := filepath.Join(allowedRoot, "subproj")
	if err := os.MkdirAll(allowedChild, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	foreignDir := t.TempDir()

	srv := New(Config{
		ProjectDir: allowedRoot,
		Auth: AuthConfig{
			Mode:   AuthModeAPIKey,
			APIKey: "op-key",
			Role:   RoleOperator,
		},
	})
	t.Cleanup(srv.Stop)

	doOp := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer op-key")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	// Non-admin RoleOperator must get 403 Forbidden targeting a directory outside ProjectDir.
	qForeign := url.QueryEscape(foreignDir)
	relForeign, relErr := filepath.Rel(allowedRoot, foreignDir)
	if relErr != nil {
		t.Fatalf("filepath.Rel: %v", relErr)
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"worktrees query", http.MethodGet, "/api/v1/worktrees?project=" + qForeign, ""},
		{"worktrees create body", http.MethodPost, "/api/v1/worktrees", `{"session":"s","agent":"cc-1","project_dir":` + jsonQuoteString(t, foreignDir) + `}`},
		{"handoffs query", http.MethodGet, "/api/v1/handoffs?project_dir=" + qForeign, ""},
		{"ensemble spawn body", http.MethodPost, "/api/v1/ensemble/spawn", `{"session":"ens","question":"q","preset":"project-diagnosis","project_dir":` + jsonQuoteString(t, foreignDir) + `}`},
		{"mail projects query", http.MethodGet, "/api/v1/mail/projects?project=" + qForeign, ""},
		{"async job ensemble body", http.MethodPost, "/api/v1/jobs", `{"type":"ensemble_spawn","params":{"session":"ens","question":"q","preset":"project-diagnosis","project_dir":` + jsonQuoteString(t, foreignDir) + `}}`},
		{"async job ensemble case-variant key", http.MethodPost, "/api/v1/jobs", `{"type":"ensemble_spawn","params":{"session":"ens","question":"q","preset":"project-diagnosis","Project_Dir":` + jsonQuoteString(t, foreignDir) + `}}`},
		{"async job ensemble relative path", http.MethodPost, "/api/v1/jobs", `{"type":"ensemble_spawn","params":{"session":"ens","question":"q","preset":"project-diagnosis","project_dir":"."}}`},
		{"async job swarm_spawn working_dir", http.MethodPost, "/api/v1/jobs", `{"type":"swarm_spawn","params":{"session":"sw","cc_count":1,"working_dir":` + jsonQuoteString(t, foreignDir) + `}}`},
		{"async job swarm_spawn relative working_dir", http.MethodPost, "/api/v1/jobs", `{"type":"swarm_spawn","params":{"session":"sw","cc_count":1,"Working_Dir":` + jsonQuoteString(t, relForeign) + `}}`},
		{"async job workflow_run case-variant key", http.MethodPost, "/api/v1/jobs", `{"type":"workflow_run","params":{"workflow":"wf","session":"s","Project_Dir":` + jsonQuoteString(t, foreignDir) + `}}`},
	} {
		t.Run("operator_blocked_"+tc.name, func(t *testing.T) {
			rec := doOp(tc.method, tc.path, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403 Forbidden (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Subdirectory inside configured ProjectDir remains authorized for RoleOperator.
	rec := doOp(http.MethodGet, "/api/v1/worktrees?project="+url.QueryEscape(allowedChild), "")
	if rec.Code == http.StatusForbidden {
		t.Fatalf("operator targeting child inside ProjectDir got 403 Forbidden: %s", rec.Body.String())
	}

	// Non-admin POST /api/v1/mail/contacts/request targeting foreign to_project must be rejected with 403.
	contactRec := doOp(http.MethodPost, "/api/v1/mail/contacts/request", `{"from_agent":"BlueLake","to_agent":"GreenCastle","to_project":`+jsonQuoteString(t, foreignDir)+`}`)
	if contactRec.Code != http.StatusForbidden {
		t.Fatalf("operator mail contact request to foreign to_project got %d, want 403 (body=%s)", contactRec.Code, contactRec.Body.String())
	}
	contactRelRec := doOp(http.MethodPost, "/api/v1/mail/contacts/request", `{"from_agent":"BlueLake","to_agent":"GreenCastle","to_project":"foreign-slug"}`)
	if contactRelRec.Code != http.StatusForbidden {
		t.Fatalf("operator mail contact request to non-absolute foreign to_project got %d, want 403 (body=%s)", contactRelRec.Code, contactRelRec.Body.String())
	}

	// Non-admin ensemble_spawn job carrying shared operation_id (no foreign project_dir)
	// must NOT be rejected with 400 unknown field "operation_id" during authorization.
	opIDRec := doOp(http.MethodPost, "/api/v1/jobs", `{"type":"ensemble_spawn","params":{"operation_id":"op-rbac-ens-1","session":"ens","question":"q","preset":"project-diagnosis"}}`)
	if opIDRec.Code == http.StatusBadRequest && strings.Contains(opIDRec.Body.String(), "operation_id") {
		t.Fatalf("operator ensemble_spawn with operation_id rejected on unknown field: %d %s", opIDRec.Code, opIDRec.Body.String())
	}
	if opIDRec.Code == http.StatusForbidden {
		t.Fatalf("operator ensemble_spawn without project_dir override got 403: %s", opIDRec.Body.String())
	}

	// Unscoped server (ProjectDir: ""): non-admin JobTypeWorkflowRun with
	// pre-bound executionProjectDir (omitting explicit params.project_dir, as
	// handleWorkflowsRunV1 does when caller omits project_dir) must NOT fail
	// with errProjectDirOverrideForbidden, whereas an explicit params.project_dir
	// MUST fail with errProjectDirOverrideForbidden.
	unscopedSrv := New(Config{
		Auth: AuthConfig{
			Mode:   AuthModeAPIKey,
			APIKey: "op-unscoped",
			Role:   RoleOperator,
		},
	})
	t.Cleanup(unscopedSrv.Stop)
	opCtx := withRoleContext(context.Background(), &RoleContext{Role: RoleOperator, UserID: "op"})
	if _, err := unscopedSrv.submitJob(opCtx, CreateJobRequest{
		Type:                JobTypeWorkflowRun,
		Session:             "wf_unscoped_op",
		Params:              map[string]interface{}{"workflow": "wf", "session": "wf_unscoped_op", "dry_run": true},
		executionProjectDir: allowedRoot,
	}); errors.Is(err, errProjectDirOverrideForbidden) {
		t.Fatalf("unscoped operator workflow job without explicit project_dir failed with forbidden override: %v", err)
	}
	if _, err := unscopedSrv.submitJob(opCtx, CreateJobRequest{
		Type:    JobTypeWorkflowRun,
		Session: "wf_unscoped_op",
		Params:  map[string]interface{}{"workflow": "wf", "session": "wf_unscoped_op", "dry_run": true, "project_dir": foreignDir},
	}); !errors.Is(err, errProjectDirOverrideForbidden) {
		t.Fatalf("unscoped operator workflow job with explicit project_dir err = %v, want errProjectDirOverrideForbidden", err)
	}

	// RoleAdmin retains cross-project authority.
	adminSrv := New(Config{
		ProjectDir: allowedRoot,
		Auth: AuthConfig{
			Mode:   AuthModeAPIKey,
			APIKey: "admin-key",
			Role:   RoleAdmin,
		},
	})
	t.Cleanup(adminSrv.Stop)
	adminReq := httptest.NewRequest(http.MethodGet, "/api/v1/worktrees?project="+qForeign, nil)
	adminReq.Header.Set("Authorization", "Bearer admin-key")
	adminRec := httptest.NewRecorder()
	adminSrv.Router().ServeHTTP(adminRec, adminReq)
	if adminRec.Code == http.StatusForbidden {
		t.Fatalf("admin targeting foreign project got 403 Forbidden: %s", adminRec.Body.String())
	}
}

func jsonQuoteString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(%q): %v", s, err)
	}
	return string(b)
}

func TestHandleRobotSnapshotAndActivityQueryParams(t *testing.T) {
	t.Parallel()
	srv := New(Config{})
	t.Cleanup(srv.Stop)

	// Invalid ?since= must return 400 Bad Request rather than silently ignoring it.
	badSinceReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/snapshot?since=not-a-timestamp", nil)
	badSinceRec := httptest.NewRecorder()
	srv.handleRobotSnapshotV1(badSinceRec, badSinceReq)
	if badSinceRec.Code != http.StatusBadRequest {
		t.Fatalf("GET /robot/snapshot?since=invalid status = %d, want 400 (body=%s)", badSinceRec.Code, badSinceRec.Body.String())
	}

	// Valid ?since= without a state store must surface 501 NOT_IMPLEMENTED from GetSnapshotDeltaForStore.
	noStoreReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/snapshot?since=2026-01-01T00:00:00Z", nil)
	noStoreRec := httptest.NewRecorder()
	srv.handleRobotSnapshotV1(noStoreRec, noStoreReq)
	if noStoreRec.Code != http.StatusNotImplemented {
		t.Fatalf("GET /robot/snapshot?since=valid without store status = %d, want 501 (body=%s)", noStoreRec.Code, noStoreRec.Body.String())
	}

	// Nonexistent session on /robot/activity must map robot error to non-200 (404), never HTTP 200.
	actReq := httptest.NewRequest(http.MethodGet, "/api/v1/robot/activity?session=definitely-nonexistent-session-xyz", nil)
	actRec := httptest.NewRecorder()
	srv.handleRobotActivityV1(actRec, actReq)
	if actRec.Code == http.StatusOK {
		t.Fatalf("GET /robot/activity for missing session returned HTTP 200, want non-200 error (body=%s)", actRec.Body.String())
	}
}
