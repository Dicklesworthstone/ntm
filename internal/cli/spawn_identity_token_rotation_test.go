package cli

// Regression tests for GitHub issue #321.
//
// Re-registering a REUSED Agent Mail identity can rotate its registration
// token. The spawn identity coordinator's prepareAgent used to throw the
// re-registration response away (`_, _ = c.client.RegisterAgent(...)`), so the
// session registry — the durable store a later ntm process and the restarted
// worker both read — kept the superseded credential. The fresh-identity branch
// right below it had always persisted its token, which is what made the gap
// invisible.
//
// The contract pinned here: a nonempty replacement token is persisted through
// the existing registry path before PrepareAgent returns (and therefore before
// the pane's agent process is launched); a refused registration, an
// empty-token response, or a response naming a different identity all preserve
// the recorded token; unrelated identities are never touched.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/spawnidentity"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// rotationMailServer is an MCP JSON-RPC stub whose register_agent response is
// configurable, so a test can model a server that rotates the token, one that
// returns no token, and one that refuses the re-claim outright.
type rotationMailServer struct {
	// registerToken is returned as registration_token by register_agent.
	registerToken string
	// createToken is returned as registration_token by create_agent_identity.
	createToken string
	// registerName overrides the name in the register_agent response ("" ->
	// echo the requested name).
	registerName string
	// registerFails makes register_agent answer with a JSON-RPC error.
	registerFails bool
	createBusy    bool

	mu    sync.Mutex
	calls []string
}

func (s *rotationMailServer) recordCall(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, name)
}

func (s *rotationMailServer) callCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, call := range s.calls {
		if call == name {
			n++
		}
	}
	return n
}

func (s *rotationMailServer) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
			Params struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeErr := func(msg string) {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]interface{}{"code": -32000, "message": msg},
			})
		}
		if req.Method == "resources/read" && s.createBusy {
			s.recordCall(req.Method)
			// This is the highest matching ID, but it belongs to the old pane.
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"contents": []map[string]string{{
					"uri": "resource://agents/project", "mimeType": "application/json",
					"text": `[{"id":99,"name":"GreenCastle","program":"claude-code","model":"opus"}]`,
				}}},
			})
			return
		}
		if req.Method != "tools/call" {
			writeErr("unknown method")
			return
		}
		s.recordCall(req.Params.Name)

		var result interface{}
		switch req.Params.Name {
		case "ensure_project":
			result = map[string]interface{}{"id": 1, "slug": "proj", "human_key": req.Params.Arguments["human_key"]}
		case "register_agent":
			if s.registerFails {
				writeErr("re-claim refused")
				return
			}
			name := s.registerName
			if name == "" {
				if requested, ok := req.Params.Arguments["name"].(string); ok {
					name = requested
				}
			}
			agent := map[string]interface{}{
				"id":      42,
				"name":    name,
				"program": req.Params.Arguments["program"],
				"model":   req.Params.Arguments["model"],
			}
			if s.registerToken != "" {
				agent["registration_token"] = s.registerToken
			}
			result = agent
		case "create_agent_identity":
			if s.createBusy {
				writeErr("server temporarily busy")
				return
			}
			agent := map[string]interface{}{
				"id": 43, "name": "FreshMintedAgent",
				"program": req.Params.Arguments["program"],
				"model":   req.Params.Arguments["model"],
			}
			if s.createToken != "" {
				agent["registration_token"] = s.createToken
			}
			result = agent
		default:
			writeErr("unknown tool: " + req.Params.Name)
			return
		}
		raw, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(raw),
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/"
}

// rotationFixture seeds a session registry that already binds paneID to
// agentName with oldToken recorded, plus an unrelated identity whose token
// must survive untouched. It returns the project key and session name.
func rotationFixture(t *testing.T, srvURL, agentName, paneTitle, paneID, oldToken string) (string, string) {
	t.Helper()
	isolateIdentityDirs(t)
	t.Setenv("AGENT_MAIL_URL", "")

	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })
	cfg = config.Default()
	cfg.AgentMail.Enabled = true
	cfg.AgentMail.AutoRegister = true
	cfg.AgentMail.URL = srvURL

	// Keep the coordinator off a real tmux server: pane liveness is
	// irrelevant here because ResolveForPane matches on the pane id first.
	oldProbe := spawnIdentityPaneProbe
	t.Cleanup(func() { spawnIdentityPaneProbe = oldProbe })
	spawnIdentityPaneProbe = func(context.Context, string) ([]tmux.Pane, error) {
		return []tmux.Pane{{ID: paneID, PID: 4242}}, nil
	}

	projectKey := t.TempDir()
	session := "spawn_identity_token_rotation_test"

	registry := agentmail.NewSessionAgentRegistry(session, projectKey)
	registry.AddAgent(paneTitle, paneID, agentName)
	registry.SetRegistrationToken(agentName, oldToken)
	registry.AddAgent(session+"__cc_9", "%99", "UnrelatedNeighbor")
	registry.SetRegistrationToken("UnrelatedNeighbor", "TOK-UNRELATED")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("seed registry: %v", err)
	}
	return projectKey, session
}

// reloadRegistry reads the registry back off disk, which is what a later ntm
// process (and the restarted worker's credential lookup) actually sees.
func reloadRegistry(t *testing.T, session, projectKey string) *agentmail.SessionAgentRegistry {
	t.Helper()
	registry, err := agentmail.LoadSessionAgentRegistry(session, projectKey)
	if err != nil || registry == nil {
		t.Fatalf("LoadSessionAgentRegistry: %v (registry=%v)", err, registry)
	}
	return registry
}

// TestReusedIdentityPersistsRotatedRegistrationToken is the core #321
// property: when re-registration hands back a replacement token, the
// persisted registry holds the replacement, not the token it was primed with.
func TestReusedIdentityPersistsRotatedRegistrationToken(t *testing.T) {
	const (
		agentName    = "BraveFalcon"
		paneID       = "%7"
		oldToken     = "TOK-OLD-SUPERSEDED"
		rotatedToken = "TOK-ROTATED-REPLACEMENT"
	)
	srv := &rotationMailServer{registerToken: rotatedToken}
	url := srv.start(t)
	paneTitle := "spawn_identity_token_rotation_test__cc_1"
	projectKey, session := rotationFixture(t, url, agentName, paneTitle, paneID, oldToken)

	coordinator := newSpawnIdentityCoordinator(projectKey, session, false)
	coordinator.PrepareAgent(context.Background(), spawnidentity.Agent{
		PaneIndex: 1,
		PaneID:    paneID,
		PaneTitle: paneTitle,
		AgentType: "cc",
		Model:     "opus",
	})

	// The reuse branch must be the one that ran.
	status := coordinator.Status()
	if status == nil || status.AgentMap[paneID] != agentName {
		t.Fatalf("status = %+v, want the reused identity %s bound to %s", status, agentName, paneID)
	}
	if got := srv.callCount("create_agent_identity"); got != 0 {
		t.Fatalf("create_agent_identity calls = %d, want 0 (the identity must be reused, not re-minted)", got)
	}
	if got := srv.callCount("register_agent"); got != 1 {
		t.Fatalf("register_agent calls = %d, want exactly 1", got)
	}

	registry := reloadRegistry(t, session, projectKey)
	if got := registry.RegistrationToken(agentName); got != rotatedToken {
		t.Errorf("persisted token for %s = %q, want %q — the rotated credential must reach the registry before the agent process starts (#321)",
			agentName, got, rotatedToken)
	}
	if got := registry.RegistrationToken("UnrelatedNeighbor"); got != "TOK-UNRELATED" {
		t.Errorf("unrelated identity token = %q, want TOK-UNRELATED (untouched)", got)
	}
}

// TestReusedIdentityKeepsTokenWhenResponseCarriesNone: an empty
// registration_token means "unchanged", never "clear it". SetRegistrationToken
// deletes on an empty value, so this is the case a naive fix breaks.
func TestReusedIdentityKeepsTokenWhenResponseCarriesNone(t *testing.T) {
	const (
		agentName = "SteadyHeron"
		paneID    = "%11"
		oldToken  = "TOK-STILL-VALID"
	)
	srv := &rotationMailServer{registerToken: ""}
	url := srv.start(t)
	paneTitle := "spawn_identity_token_rotation_test__cc_2"
	projectKey, session := rotationFixture(t, url, agentName, paneTitle, paneID, oldToken)

	coordinator := newSpawnIdentityCoordinator(projectKey, session, false)
	coordinator.PrepareAgent(context.Background(), spawnidentity.Agent{
		PaneIndex: 2, PaneID: paneID, PaneTitle: paneTitle, AgentType: "cc", Model: "opus",
	})

	registry := reloadRegistry(t, session, projectKey)
	if got := registry.RegistrationToken(agentName); got != oldToken {
		t.Errorf("persisted token = %q, want the preserved %q (an empty response must not clear the credential)", got, oldToken)
	}
}

// TestReusedIdentityKeepsTokenWhenReRegistrationFails: reuse deliberately does
// not depend on the server (#69), so a refused or timed-out re-claim must
// leave the recorded credential exactly as it was.
func TestReusedIdentityKeepsTokenWhenReRegistrationFails(t *testing.T) {
	const (
		agentName = "QuietBadger"
		paneID    = "%13"
		oldToken  = "TOK-SURVIVES-OUTAGE"
	)
	srv := &rotationMailServer{registerFails: true}
	url := srv.start(t)
	paneTitle := "spawn_identity_token_rotation_test__cc_3"
	projectKey, session := rotationFixture(t, url, agentName, paneTitle, paneID, oldToken)

	coordinator := newSpawnIdentityCoordinator(projectKey, session, false)
	coordinator.PrepareAgent(context.Background(), spawnidentity.Agent{
		PaneIndex: 3, PaneID: paneID, PaneTitle: paneTitle, AgentType: "cc", Model: "opus",
	})

	// Reuse still succeeds locally even though the server refused.
	status := coordinator.Status()
	if status == nil || status.AgentsFailed != 1 || status.AgentsRegistered != 0 || status.LocalAgentMap[paneID] != agentName || status.AgentMap[paneID] != "" {
		t.Fatalf("status = %+v, want only local reuse of %s after failed registration", status, agentName)
	}
	registry := reloadRegistry(t, session, projectKey)
	if got := registry.RegistrationToken(agentName); got != oldToken {
		t.Errorf("persisted token = %q, want the preserved %q (a failed re-claim must not disturb it)", got, oldToken)
	}
}

// TestReusedIdentityIgnoresTokenForDifferentName: a response naming another
// identity is a server anomaly; recording its credential under our name would
// hand the pane a token that authenticates as somebody else.
func TestReusedIdentityIgnoresTokenForDifferentName(t *testing.T) {
	const (
		agentName = "AmberVole"
		paneID    = "%17"
		oldToken  = "TOK-OURS"
	)
	srv := &rotationMailServer{registerToken: "TOK-SOMEONE-ELSE", registerName: "NotOurAgent"}
	url := srv.start(t)
	paneTitle := "spawn_identity_token_rotation_test__cc_4"
	projectKey, session := rotationFixture(t, url, agentName, paneTitle, paneID, oldToken)

	coordinator := newSpawnIdentityCoordinator(projectKey, session, false)
	coordinator.PrepareAgent(context.Background(), spawnidentity.Agent{
		PaneIndex: 4, PaneID: paneID, PaneTitle: paneTitle, AgentType: "cc", Model: "opus",
	})

	status := coordinator.Status()
	if status == nil || status.AgentsFailed != 1 || status.AgentsRegistered != 0 || status.LocalAgentMap[paneID] != agentName || status.AgentMap[paneID] != "" {
		t.Fatalf("unexpected identity receipt counted as a registration: %+v", status)
	}
	registry := reloadRegistry(t, session, projectKey)
	if got := registry.RegistrationToken(agentName); got != oldToken {
		t.Errorf("persisted token = %q, want the preserved %q (a token issued for a different name is not ours to record)", got, oldToken)
	}
	if got := registry.RegistrationToken("NotOurAgent"); got != "" {
		t.Errorf("token recorded for the unexpected name %q = %q, want none", "NotOurAgent", got)
	}
}

func TestBusyIdentityCreationCannotClaimAnotherPane(t *testing.T) {
	srv := &rotationMailServer{createBusy: true}
	project, session := rotationFixture(t, srv.start(t), "GreenCastle", "original", "%7", "prior")
	coordinator := newSpawnIdentityCoordinator(project, session, false)
	coordinator.PrepareAgent(t.Context(), spawnidentity.Agent{
		PaneIndex: 2, PaneID: "%8", PaneTitle: "new-pane", AgentType: "cc", Model: "opus",
	})
	status := coordinator.Status()
	if status == nil || status.AgentsFailed != 1 || status.AgentsRegistered != 0 || status.AgentMap["%8"] != "" {
		t.Fatalf("busy create reported a new identity: %+v", status)
	}
	if srv.callCount("create_agent_identity") == 0 || srv.callCount("resources/read") != 0 {
		t.Fatal("unconfirmed create tried to infer pane ownership from a roster")
	}
	registry := reloadRegistry(t, session, project)
	if _, ok := registry.GetAgentByID("%8"); ok || readIdentity(t, project, "%8") != "" {
		t.Fatal("unconfirmed identity was published for the new pane")
	}
	if warning := formatAgentMailSpawnWarning(status); !strings.Contains(warning, "failed for 1 agent(s)") {
		t.Fatalf("formatAgentMailSpawnWarning(busy) = %q, want failure count", warning)
	}
}

func TestFormatAgentMailSpawnWarningSurfacesLocalIdentities(t *testing.T) {
	if got := formatAgentMailSpawnWarning(nil); got != "" {
		t.Fatalf("nil status warning = %q, want empty", got)
	}
	if got := formatAgentMailSpawnWarning(&spawnidentity.AgentMailSpawnStatus{AgentsRegistered: 2}); got != "" {
		t.Fatalf("clean status warning = %q, want empty", got)
	}
	got := formatAgentMailSpawnWarning(&spawnidentity.AgentMailSpawnStatus{
		AgentsFailed: 2,
		LocalAgentMap: map[string]string{
			"%9": "OldTenant",
			"%2": "CoralBay",
		},
	})
	if !strings.Contains(got, "unconfirmed for 2 agent(s)") || !strings.Contains(got, "%2=CoralBay, %9=OldTenant") {
		t.Fatalf("formatAgentMailSpawnWarning(local) = %q, want deterministic pane=name list", got)
	}
}

func readPaneSenderToken(t *testing.T, projectKey, paneID string) string {
	t.Helper()
	raw, err := os.ReadFile(agentmail.CanonicalSenderTokenPath(projectKey, paneID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// TestRegisterBatchPreservesLivePaneTokensWithoutRotating is the ntm#443
// regression: a post-launch batch (such as `ntm adopt`) over a session that
// already has live bound panes must NOT re-call register_agent for those
// unchanged panes (which would rotate their tokens and strand `am mail send`
// with SENDER_TOKEN_MISMATCH). New panes still mint fresh identities and
// private 0600 per-pane token files, and an explicit relaunch (ForceRebind)
// still refreshes only the restarted pane and updates its token file in place.
func TestRegisterBatchPreservesLivePaneTokensWithoutRotating(t *testing.T) {
	isolateIdentityDirs(t)
	t.Setenv("AGENT_MAIL_URL", "")

	srv := &rotationMailServer{
		registerToken: "TOK-ROTATED-RESPAWN",
		createToken:   "TOK-FRESH-PANE9",
	}
	url := srv.start(t)

	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })
	cfg = config.Default()
	cfg.AgentMail.Enabled = true
	cfg.AgentMail.AutoRegister = true
	cfg.AgentMail.URL = url

	projectKey := t.TempDir()
	worktreeDir := t.TempDir()
	session := "ntm_443_live_roster"

	registry := agentmail.NewSessionAgentRegistry(session, projectKey)
	registry.AddAgent(session+"__cc_1", "%5", "OldTenant")
	registry.SetPanePID("%5", 111)
	registry.SetRegistrationToken("OldTenant", "TOK-OLD-5")
	registry.AddAgent(session+"__cod_2", "%6", "CalmOwl")
	registry.SetPanePID("%6", 222)
	registry.SetRegistrationToken("CalmOwl", "TOK-OLD-6")
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	oldProbe := spawnIdentityPaneProbe
	t.Cleanup(func() { spawnIdentityPaneProbe = oldProbe })
	spawnIdentityPaneProbe = func(context.Context, string) ([]tmux.Pane, error) {
		return []tmux.Pane{
			{ID: "%5", PID: 111, Title: session + "__cc_1"},
			{ID: "%6", PID: 222, Title: session + "__cod_2"},
			{ID: "%9", PID: 999, Title: session + "__cc_3"},
		}, nil
	}

	// Post-launch batch across 2 already-live panes + 1 new pane (adopt shape).
	status := registerSpawnedAgents(context.Background(), projectKey, session, []spawnidentity.Agent{
		{PaneIndex: 1, PaneID: "%5", PaneTitle: session + "__cc_1", AgentType: "cc", Model: "opus"},
		{PaneIndex: 2, PaneID: "%6", PaneTitle: session + "__cod_2", AgentType: "cod", Model: "gpt5"},
		{PaneIndex: 3, PaneID: "%9", PaneTitle: session + "__cc_3", PaneDir: worktreeDir, AgentType: "cc", Model: "opus"},
	})
	if status == nil || status.AgentsRegistered != 3 || status.AgentsFailed != 0 {
		t.Fatalf("batch status = %+v, want 3 registered / 0 failed", status)
	}
	if got := srv.callCount("register_agent"); got != 0 {
		t.Fatalf("register_agent calls = %d, want 0 (already-live unchanged panes must not rotate tokens, #443)", got)
	}
	if got := srv.callCount("create_agent_identity"); got != 1 {
		t.Fatalf("create_agent_identity calls = %d, want 1 (only new pane %%9)", got)
	}

	reloaded := reloadRegistry(t, session, projectKey)
	if got := reloaded.RegistrationToken("OldTenant"); got != "TOK-OLD-5" {
		t.Errorf("OldTenant registry token = %q, want TOK-OLD-5 untouched", got)
	}
	if got := reloaded.RegistrationToken("CalmOwl"); got != "TOK-OLD-6" {
		t.Errorf("CalmOwl registry token = %q, want TOK-OLD-6 untouched", got)
	}
	if got := reloaded.RegistrationToken("FreshMintedAgent"); got != "TOK-FRESH-PANE9" {
		t.Errorf("FreshMintedAgent registry token = %q, want TOK-FRESH-PANE9", got)
	}

	// Per-pane private 0600 token files are published for all panes + worktree mirror.
	if got := readPaneSenderToken(t, projectKey, "%5"); got != "TOK-OLD-5" {
		t.Errorf("pane %%5 token file = %q, want TOK-OLD-5", got)
	}
	if got := readPaneSenderToken(t, projectKey, "%6"); got != "TOK-OLD-6" {
		t.Errorf("pane %%6 token file = %q, want TOK-OLD-6", got)
	}
	if got := readPaneSenderToken(t, projectKey, "%9"); got != "TOK-FRESH-PANE9" {
		t.Errorf("pane %%9 token file = %q, want TOK-FRESH-PANE9", got)
	}
	if got := readPaneSenderToken(t, worktreeDir, "%9"); got != "TOK-FRESH-PANE9" {
		t.Errorf("pane %%9 worktree token file = %q, want TOK-FRESH-PANE9", got)
	}

	// Explicit relaunch (ForceRebind) refreshes ONLY the restarted pane (%5)
	// and updates %5's per-pane token file without touching %6 or %9.
	relaunchOpts := spawnIdentityOptionsForContext(context.Background())
	relaunchOpts.ForceRebind = true
	relaunchStatus := spawnidentity.RegisterBatch(context.Background(), projectKey, session, []spawnidentity.Agent{
		{PaneIndex: 1, PaneID: "%5", PaneTitle: session + "__cc_1", AgentType: "cc", Model: "opus"},
	}, relaunchOpts)
	if relaunchStatus == nil || relaunchStatus.AgentsRegistered != 1 {
		t.Fatalf("relaunch status = %+v, want 1 registered", relaunchStatus)
	}
	if got := srv.callCount("register_agent"); got != 1 {
		t.Fatalf("register_agent calls after single-pane relaunch = %d, want 1", got)
	}
	reloaded = reloadRegistry(t, session, projectKey)
	if got := reloaded.RegistrationToken("OldTenant"); got != "TOK-ROTATED-RESPAWN" {
		t.Errorf("restarted OldTenant registry token = %q, want TOK-ROTATED-RESPAWN", got)
	}
	if got := readPaneSenderToken(t, projectKey, "%5"); got != "TOK-ROTATED-RESPAWN" {
		t.Errorf("restarted pane %%5 token file = %q, want TOK-ROTATED-RESPAWN", got)
	}
	if got := reloaded.RegistrationToken("CalmOwl"); got != "TOK-OLD-6" {
		t.Errorf("untouched CalmOwl registry token = %q, want TOK-OLD-6", got)
	}
	if got := readPaneSenderToken(t, projectKey, "%6"); got != "TOK-OLD-6" {
		t.Errorf("untouched pane %%6 token file = %q, want TOK-OLD-6", got)
	}
}
