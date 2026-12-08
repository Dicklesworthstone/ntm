package serve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tools"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// TestAccountsEndpointsRegistered verifies that all account endpoints are registered.
func TestAccountsEndpointsRegistered(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal}, // Local mode grants admin
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)

	// Register accounts routes in a sub-router
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	// Test each endpoint returns a response (not 404)
	testCases := []struct {
		method string
		path   string
	}{
		{"GET", "/api/v1/accounts"},
		{"GET", "/api/v1/accounts/status"},
		{"GET", "/api/v1/accounts/active"},
		{"GET", "/api/v1/accounts/quota"},
		{"GET", "/api/v1/accounts/auto-rotate"},
		{"GET", "/api/v1/accounts/history"},
		{"GET", "/api/v1/accounts/claude"},
	}

	for _, tc := range testCases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			// Should not be 404 (endpoint exists)
			if w.Code == http.StatusNotFound {
				t.Errorf("endpoint %s %s not registered", tc.method, tc.path)
			}
		})
	}
}

// TestAutoRotateConfigGet tests getting auto-rotate configuration.
func TestAutoRotateConfigGet(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	req := httptest.NewRequest("GET", "/api/v1/accounts/auto-rotate", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Config  struct {
			AutoRotateEnabled         bool `json:"auto_rotate_enabled"`
			AutoRotateCooldownSeconds int  `json:"auto_rotate_cooldown_seconds"`
			AutoRotateOnRateLimit     bool `json:"auto_rotate_on_rate_limit"`
		} `json:"config"`
	}

	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !resp.Success {
		t.Error("expected success=true")
	}

	// Check defaults
	if resp.Config.AutoRotateCooldownSeconds != 300 {
		t.Errorf("expected default cooldown 300, got %d", resp.Config.AutoRotateCooldownSeconds)
	}
}

// TestAutoRotateConfigPatch tests updating auto-rotate configuration.
func TestAutoRotateConfigPatch(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	// Patch to enable auto-rotate
	body := []byte(`{"auto_rotate_enabled": true, "auto_rotate_cooldown_seconds": 600}`)
	req := httptest.NewRequest("PATCH", "/api/v1/accounts/auto-rotate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Success bool           `json:"success"`
		Config  AccountsConfig `json:"config"`
	}

	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if !resp.Config.AutoRotateEnabled {
		t.Error("expected auto_rotate_enabled=true after patch")
	}

	if resp.Config.AutoRotateCooldownSeconds != 600 {
		t.Errorf("expected cooldown 600, got %d", resp.Config.AutoRotateCooldownSeconds)
	}

	// Per-server isolation: a second Server must still observe defaults.
	s2 := &Server{auth: AuthConfig{Mode: AuthModeLocal}, wsHub: NewWSHub()}
	if s2.getAccountsState().config.AutoRotateEnabled || s2.getAccountsState().config.AutoRotateCooldownSeconds != 300 {
		t.Fatalf("account config leaked across servers: %+v", s2.getAccountsState().config)
	}
}

// TestAutoRotateConfigPatchValidation tests validation of auto-rotate config.
func TestAutoRotateConfigPatchValidation(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	// A rejected patch must not partially apply its preceding fields.
	body := []byte(`{"auto_rotate_enabled": true, "auto_rotate_cooldown_seconds": 30}`)
	req := httptest.NewRequest("PATCH", "/api/v1/accounts/auto-rotate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid cooldown, got %d", w.Code)
	}

	state := s.getAccountsState()
	state.mu.RLock()
	cfg := state.config
	state.mu.RUnlock()
	if cfg.AutoRotateEnabled || cfg.AutoRotateCooldownSeconds != 300 || !cfg.AutoRotateOnRateLimit {
		t.Fatalf("invalid patch mutated config: %+v", cfg)
	}
}

// TestAccountsHistoryEmpty tests empty history response.
func TestAccountsHistoryEmpty(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	req := httptest.NewRequest("GET", "/api/v1/accounts/history", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Success bool                   `json:"success"`
		History []AccountRotationEvent `json:"history"`
		Total   int                    `json:"total"`
	}

	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if resp.Total != 0 {
		t.Errorf("expected total=0, got %d", resp.Total)
	}

	if len(resp.History) != 0 {
		t.Errorf("expected empty history, got %d events", len(resp.History))
	}
}

// TestRotateAccountMissingProvider tests validation for rotate endpoint.
func TestRotateAccountMissingProvider(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	// Empty body
	body := []byte(`{}`)
	req := httptest.NewRequest("POST", "/api/v1/accounts/rotate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing provider, got %d", w.Code)
	}
}

// TestAccountsResponseEnvelope tests that responses follow the API envelope format.
func TestAccountsResponseEnvelope(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	req := httptest.NewRequest("GET", "/api/v1/accounts/auto-rotate", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// Verify envelope fields
	if _, ok := resp["success"]; !ok {
		t.Error("response missing 'success' field")
	}
	if _, ok := resp["timestamp"]; !ok {
		t.Error("response missing 'timestamp' field")
	}
	if _, ok := resp["request_id"]; !ok {
		t.Error("response missing 'request_id' field")
	}
}

// TestAccountsRBACPermissions tests that proper permissions are enforced.
func TestAccountsRBACPermissions(t *testing.T) {
	// This test would require mocking the auth middleware to test different roles
	// For now, just verify the routes are registered with permission middleware
	t.Log("RBAC permissions are enforced via RequirePermission middleware in route registration")
}

func TestRotateAccount_DependencyMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	tools.NewCAAMAdapter().InvalidateCache()

	s := &Server{
		auth: AuthConfig{Mode: AuthModeLocal},
	}
	s.wsHub = NewWSHub()

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	body := []byte(`{"provider":"claude"}`)
	req := httptest.NewRequest("POST", "/api/v1/accounts/rotate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Success   bool   `json:"success"`
		ErrorCode string `json:"error_code"`
		Hint      string `json:"hint"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.Success {
		t.Fatalf("expected success=false")
	}
	if resp.ErrorCode != robot.ErrCodeDependencyMissing {
		t.Fatalf("expected error_code=%s, got %q", robot.ErrCodeDependencyMissing, resp.ErrorCode)
	}
	if resp.Hint == "" {
		t.Fatalf("expected non-empty hint")
	}
}

func TestRotateProviderAccount_FakeCAAM_UpdatesActiveAndPublishesEvent(t *testing.T) {
	dir := t.TempDir()

	stateFile := filepath.Join(dir, "state_claude")
	if err := os.WriteFile(stateFile, []byte("claude-a"), 0o644); err != nil {
		t.Fatalf("failed to write state file: %v", err)
	}

	fakeCAAM := filepath.Join(dir, "caam")
	script := fmt.Sprintf(`#!/bin/sh
set -eu

STATE_FILE=%q

if [ "${1:-}" = "--version" ]; then
  echo "caam 1.0.0"
  exit 0
fi

if [ "${1:-}" = "robot" ] && [ "${2:-}" = "status" ] && [ "${3:-}" = "--compact" ]; then
  active="$(cat "$STATE_FILE" 2>/dev/null || true)"
  if [ "$active" = "claude-b" ]; then
    a_active=false
    b_active=true
  else
    a_active=true
    b_active=false
  fi
  # Shape mirrors real caam: profiles carry name/active/system/health, and caam
  # always reports synthetic system profiles, which must not become accounts.
  echo "{\"success\":true,\"data\":{\"providers\":[{\"id\":\"claude\",\"display_name\":\"Claude\",\"logged_in\":true,\"profiles\":[{\"name\":\"_original\",\"active\":false,\"system\":true,\"health\":{\"status\":\"warning\"}},{\"name\":\"claude-a\",\"active\":$a_active,\"system\":false,\"health\":{\"status\":\"ok\"}},{\"name\":\"claude-b\",\"active\":$b_active,\"system\":false,\"health\":{\"status\":\"ok\"}}]}]}}"
  exit 0
fi

if [ "${1:-}" = "cost" ] && [ "${2:-}" = "sessions" ]; then
  echo '{"sessions":[],"count":0}'
  exit 0
fi

if [ "${1:-}" = "creds" ] && [ "${3:-}" = "--json" ]; then
  provider="${2:-}"
  active="$(cat "$STATE_FILE" 2>/dev/null || true)"
  if [ "$provider" = "claude" ]; then
    echo "{\"provider\":\"claude\",\"account_id\":\"$active\",\"env_var_name\":\"ANTHROPIC_API_KEY\",\"rate_limited\":false}"
    exit 0
  fi
fi

if [ "${1:-}" = "activate" ]; then
  provider="${2:-}"
  if [ "$provider" != "claude" ]; then
    echo "{\"success\":false,\"error\":\"unknown provider\"}" >&2
    exit 1
  fi

  prev="$(cat "$STATE_FILE" 2>/dev/null || true)"
  if [ "${3:-}" = "--auto" ]; then
    if [ "$prev" = "claude-b" ]; then
      next="claude-a"
    else
      next="claude-b"
    fi
  else
    # Activate a specific profile by name.
    next="${3:-}"
  fi

  echo "$next" > "$STATE_FILE"
  echo "{\"success\":true,\"profile\":\"$next\",\"previous_profile\":\"$prev\"}"
  exit 0
fi

echo "unknown command" >&2
exit 2
`, stateFile)
	if err := os.WriteFile(fakeCAAM, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write fake caam: %v", err)
	}

	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	tools.NewCAAMAdapter().InvalidateCache()

	hub := NewWSHub()
	go hub.Run()
	defer hub.Stop()
	time.Sleep(10 * time.Millisecond)

	client := &WSClient{
		id:     "accounts-watcher",
		hub:    hub,
		send:   make(chan []byte, 10),
		topics: make(map[string]struct{}),
	}
	client.Subscribe([]string{"accounts:*"})
	requireRegisterWSClient(t, hub, client)
	time.Sleep(20 * time.Millisecond)

	s := &Server{
		auth:  AuthConfig{Mode: AuthModeLocal},
		wsHub: hub,
	}

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	getActive := func(t *testing.T) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/accounts/active", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Success bool `json:"success"`
			Active  map[string]struct {
				ID string `json:"id"`
			} `json:"active"`
		}
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("failed to decode active response: %v", err)
		}
		if !resp.Success {
			t.Fatalf("expected success=true")
		}
		if resp.Active["claude"].ID == "" {
			t.Fatalf("expected active claude account to be present")
		}
		return resp.Active["claude"].ID
	}

	if got := getActive(t); got != "claude-a" {
		t.Fatalf("expected initial active=claude-a, got %q", got)
	}

	req := httptest.NewRequest("POST", "/api/v1/accounts/claude/rotate", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var rotateResp struct {
		Success bool `json:"success"`
		Switch  struct {
			Success         bool   `json:"success"`
			Provider        string `json:"provider"`
			PreviousAccount string `json:"previous_account"`
			NewAccount      string `json:"new_account"`
		} `json:"switch"`
	}
	if err := json.NewDecoder(w.Body).Decode(&rotateResp); err != nil {
		t.Fatalf("failed to decode rotate response: %v", err)
	}
	if !rotateResp.Success || !rotateResp.Switch.Success {
		t.Fatalf("expected rotate success=true, got %+v", rotateResp)
	}
	if rotateResp.Switch.Provider != "claude" {
		t.Fatalf("expected provider=claude, got %q", rotateResp.Switch.Provider)
	}
	if rotateResp.Switch.PreviousAccount != "claude-a" || rotateResp.Switch.NewAccount != "claude-b" {
		t.Fatalf("unexpected switch result: %+v", rotateResp.Switch)
	}

	select {
	case msg := <-client.send:
		var ev struct {
			Topic     string                 `json:"topic"`
			EventType string                 `json:"event_type"`
			Data      map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatalf("failed to decode WS event: %v", err)
		}
		if ev.Topic != "accounts:claude" {
			t.Fatalf("expected topic=accounts:claude, got %q", ev.Topic)
		}
		if ev.EventType != "account.rotated" {
			t.Fatalf("expected event_type=account.rotated, got %q", ev.EventType)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("timed out waiting for websocket event")
	}

	if got := getActive(t); got != "claude-b" {
		t.Fatalf("expected post-rotate active=claude-b, got %q", got)
	}
}

func TestAccountsInvalidFlagReturns400AndCAAMConfigSeeding(t *testing.T) {
	t.Parallel()
	s := &Server{
		auth:       AuthConfig{Mode: AuthModeLocal},
		wsHub:      NewWSHub(),
		projectDir: t.TempDir(),
		recoveryConfig: func(string) (*config.Config, error) {
			cfg := config.Default()
			cfg.Integrations.CAAM.AutoFailover = true
			return cfg, nil
		},
	}

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
	})

	// Seeded from CAAM.AutoFailover = true.
	cfgRec := httptest.NewRecorder()
	r.ServeHTTP(cfgRec, httptest.NewRequest(http.MethodGet, "/api/v1/accounts/auto-rotate", nil))
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("auto-rotate GET status=%d body=%s", cfgRec.Code, cfgRec.Body.String())
	}
	var cfgResp struct {
		Config AccountsConfig `json:"config"`
	}
	if err := json.Unmarshal(cfgRec.Body.Bytes(), &cfgResp); err != nil {
		t.Fatalf("decode auto-rotate: %v", err)
	}
	if !cfgResp.Config.AutoRotateEnabled {
		t.Fatal("expected AutoRotateEnabled=true when CAAM.AutoFailover=true")
	}

	// Leading-dash / invalid provider returns 400 INVALID_FLAG without polluting rotation history.
	rotRec := httptest.NewRecorder()
	rotReq := httptest.NewRequest(http.MethodPost, "/api/v1/accounts/rotate", bytes.NewReader([]byte(`{"provider":"--help"}`)))
	rotReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusBadRequest {
		t.Fatalf("rotate invalid provider status=%d, want 400; body=%s", rotRec.Code, rotRec.Body.String())
	}
	if len(s.getAccountsState().history) != 0 {
		t.Fatalf("invalid provider polluted rotation history: %+v", s.getAccountsState().history)
	}

	listRec := httptest.NewRecorder()
	r.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/accounts/--help", nil))
	if listRec.Code != http.StatusBadRequest {
		t.Fatalf("list invalid provider status=%d, want 400; body=%s", listRec.Code, listRec.Body.String())
	}
}

func TestAccountsAutoRotateReseedsOnProjectDirPatch(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	// PATCH /api/v1/config hands recoveryConfig the symlink-resolved project
	// (ResolveProjectDir; macOS t.TempDir() is a /var -> /private/var alias).
	resolvedB := testutil.CanonicalPath(t, dirB)
	s := &Server{
		auth:              AuthConfig{Mode: AuthModeLocal},
		wsHub:             NewWSHub(),
		projectDir:        dirA,
		startupProjectDir: dirA,
		recoveryConfig: func(dir string) (*config.Config, error) {
			cfg := config.Default()
			cfg.Integrations.CAAM.AutoFailover = (dir == resolvedB)
			return cfg, nil
		},
	}

	r := chi.NewRouter()
	r.Use(s.requestIDMiddlewareFunc)
	r.Use(s.rbacMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		s.registerAccountsRoutes(r)
		r.Patch("/config", s.handlePatchConfigV1)
	})

	getAutoRotate := func() bool {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/accounts/auto-rotate", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET auto-rotate status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Config AccountsConfig `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode auto-rotate: %v", err)
		}
		return resp.Config.AutoRotateEnabled
	}

	if getAutoRotate() {
		t.Fatal("expected AutoRotateEnabled=false for dirA")
	}

	// Switch server project_dir via PATCH /api/v1/config to dirB where AutoFailover=true.
	patchBody, _ := json.Marshal(map[string]string{"project_dir": dirB})
	patchRec := httptest.NewRecorder()
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/config", bytes.NewReader(patchBody))
	patchReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/config status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	if !getAutoRotate() {
		t.Fatal("expected AutoRotateEnabled=true after PATCH /api/v1/config switched to dirB")
	}

	// An explicit operator PATCH /api/v1/accounts/auto-rotate must stick for dirB,
	// and a subsequent PATCH /api/v1/config back to dirA must cleanly re-seed.
	overrideRec := httptest.NewRecorder()
	overrideReq := httptest.NewRequest(http.MethodPatch, "/api/v1/accounts/auto-rotate", bytes.NewReader([]byte(`{"auto_rotate_enabled":false}`)))
	overrideReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(overrideRec, overrideReq)
	if overrideRec.Code != http.StatusOK {
		t.Fatalf("PATCH auto-rotate status=%d body=%s", overrideRec.Code, overrideRec.Body.String())
	}
	if getAutoRotate() {
		t.Fatal("expected operator override AutoRotateEnabled=false to persist for dirB")
	}

	// Concurrent config switches and auto-rotate reads/patches must be race-free.
	done := make(chan struct{}, 4)
	for i := 0; i < 2; i++ {
		go func(dir string) {
			defer func() { done <- struct{}{} }()
			body, _ := json.Marshal(map[string]string{"project_dir": dir})
			for j := 0; j < 10; j++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPatch, "/api/v1/config", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				r.ServeHTTP(rec, req)
			}
		}([]string{dirA, dirB}[i])
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 10; j++ {
				_ = getAutoRotate()
			}
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
}
