package adapters

// Regression tests for #285: NTM status dropped completed Beads work state
// whenever Agent Mail enrichment (one fetch_inbox per historical identity,
// formerly sequential) outlived the shared collection deadline. Work and
// coordination must degrade independently, inbox reads must be bounded and
// concurrent, and no fetch may outlive the collection call.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
)

// slowMailServer fakes the Agent Mail MCP surface: instant health_check and
// agent listing (identityCount identities), fetch_inbox delayed by inboxDelay.
func slowMailServer(t *testing.T, identityCount int, inboxDelay time.Duration, fetches *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
			Params struct {
				Name      string                 `json:"name"`
				URI       string                 `json:"uri"`
				Arguments map[string]interface{} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		respond := func(result interface{}) {
			raw, _ := json.Marshal(result)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(raw),
			})
		}
		switch {
		case req.Method == "resources/read":
			agents := make([]map[string]interface{}, 0, identityCount)
			for i := range identityCount {
				agents = append(agents, map[string]interface{}{
					"id": i + 1, "name": fmt.Sprintf("Agent%03d", i), "program": "ntm", "model": "opus",
				})
			}
			text, _ := json.Marshal(map[string]interface{}{"agents": agents})
			respond(map[string]interface{}{
				"contents": []map[string]interface{}{{"text": string(text)}},
			})
		case req.Params.Name == "health_check":
			respond(map[string]interface{}{"status": "ok"})
		case req.Params.Name == "fetch_inbox":
			fetches.Add(1)
			time.Sleep(inboxDelay)
			respond(map[string]interface{}{"result": []interface{}{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]interface{}{"code": -32601, "message": "unknown tool: " + req.Params.Name},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fastBeadsProject creates a project dir with .beads and puts fake bv/br
// binaries on PATH that answer instantly with a healthy backlog.
func fastBeadsProject(t *testing.T, ready, inProgress int) string {
	t.Helper()
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	brScript := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *stats*) printf '%%s\n' '{"summary":{"total_issues":10,"open_issues":6,"in_progress_issues":%d,"blocked_issues":0,"ready_issues":%d,"closed_issues":4}}' ;;
  *) printf '%%s\n' '[]' ;;
esac
`, inProgress, ready)
	bvScript := `#!/bin/sh
printf '%s\n' '{"triage":{"recommendations":[]}}'
`
	for name, script := range map[string]string{"br": brScript, "bv": bvScript} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	return projectDir
}

// Status collection must not read every historical Agent Mail identity.
func TestCoordinationInboxSweepHasConstantUpperBound(t *testing.T) {
	t.Setenv("AGENT_MAIL_ENABLED", "true")
	project := t.TempDir()
	var fetches atomic.Int64
	server := slowMailServer(t, 600, 0, &fetches)
	cfg := DefaultWorkCoordinationAdapterConfig(project)
	cfg.AgentMailClient = agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project))
	section := NewWorkCoordinationAdapter(cfg).collectCoordination(context.Background(), time.Now())
	if got := fetches.Load(); got != 32 {
		t.Fatalf("fetch_inbox calls = %d for 600 historical agents, want at most 32", got)
	}
	if !strings.Contains(section.Reason, "32 of 600 registered agents") {
		t.Fatalf("unqualified partial mail totals: reason=%q", section.Reason)
	}
	if !section.MailComplete {
		t.Fatal("successful sweep of the bounded active-agent set must be complete")
	}
	if !section.MailScopeRestricted {
		t.Fatal("a bounded inbox sweep must not claim authority over omitted agents")
	}
}

func TestCoordinationCollectSourceCompleteness(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		agents                   int
		staleAgents              bool
		failedAgent              string
		listFailure              bool
		malformedRoster          bool
		reservationFailure       bool
		reservations             int
		wantMailComplete         bool
		wantMailScopeRestricted  bool
		wantMail                 bool
		wantPendingAck           int
		wantInboxFetches         int
		wantReservationsComplete bool
		wantReason               string
	}{
		{name: "complete", agents: 2, reservations: 1, wantMailComplete: true, wantMail: true, wantPendingAck: 2, wantInboxFetches: 2, wantReservationsComplete: true},
		{name: "partial_inbox_error", agents: 2, failedAgent: "Agent001", reservations: 1, wantMail: true, wantPendingAck: 1, wantInboxFetches: 2, wantReservationsComplete: true, wantReason: "incomplete: 1 of 2 inboxes read"},
		{name: "all_inboxes_failed", agents: 1, failedAgent: "Agent000", wantInboxFetches: 1, wantReservationsComplete: true, wantReason: "incomplete: 0 of 1 inboxes read"},
		{name: "agent_list_failed", agents: 2, listFailure: true, reservations: 1, wantReservationsComplete: true, wantReason: "list_agents failed"},
		{name: "malformed_roster", malformedRoster: true, reservations: 1, wantReservationsComplete: true, wantReason: "list_agents failed"},
		{name: "reservation_read_failed", agents: 2, reservationFailure: true, wantMailComplete: true, wantMail: true, wantPendingAck: 2, wantInboxFetches: 2},
		{name: "complete_empty", wantMailComplete: true, wantMail: true, wantReservationsComplete: true},
		{name: "capped_inbox_scope", agents: 40, wantMailComplete: true, wantMailScopeRestricted: true, wantMail: true, wantPendingAck: 32, wantInboxFetches: 32, wantReservationsComplete: true, wantReason: "32 of 40 registered agents"},
		{name: "all_agents_stale", agents: 2, staleAgents: true, wantMailComplete: true, wantMailScopeRestricted: true, wantMail: true, wantReservationsComplete: true, wantReason: "0 of 2 registered agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			now := time.Now().UTC()
			var fetches atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"status":"ok"}`))
					return
				}
				var req struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Name      string         `json:"name"`
						URI       string         `json:"uri"`
						Arguments map[string]any `json:"arguments"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				respond := func(result any) {
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				}
				resource := func(result any) {
					text, _ := json.Marshal(result)
					respond(map[string]any{"contents": []map[string]any{{"text": string(text)}}})
				}
				fail := func(message string) {
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": message}})
				}
				switch {
				case req.Params.Name == "health_check":
					respond(map[string]any{"status": "ok"})
				case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://agents/"):
					if tc.listFailure {
						fail("agent listing unavailable")
						return
					}
					if tc.malformedRoster {
						resource([]any{map[string]string{"name": "BlueLake"}, nil})
						return
					}
					agents := make([]map[string]any, 0, tc.agents)
					lastActive := now
					if tc.staleAgents {
						lastActive = now.Add(-48 * time.Hour)
					}
					for i := range tc.agents {
						agents = append(agents, map[string]any{"id": i + 1, "name": fmt.Sprintf("Agent%03d", i), "last_active_ts": lastActive.Format(time.RFC3339)})
					}
					resource(map[string]any{"agents": agents})
				case req.Params.Name == "fetch_inbox":
					fetches.Add(1)
					if req.Params.Arguments["agent_name"] == tc.failedAgent {
						fail("inbox unavailable")
						return
					}
					respond(map[string]any{"result": []map[string]any{{"id": 1, "from": "Sender", "subject": "Review", "ack_required": true, "created_ts": now.Format(time.RFC3339)}}})
				case req.Method == "resources/read" && strings.HasPrefix(req.Params.URI, "resource://file_reservations/"):
					if tc.reservationFailure {
						fail("reservations unavailable")
						return
					}
					reservations := make([]map[string]any, 0, tc.reservations)
					for i := range tc.reservations {
						reservations = append(reservations, map[string]any{"id": i + 1, "project_id": 17, "agent": "Peer", "path_pattern": fmt.Sprintf("src/%d.go", i), "exclusive": true, "expires_ts": now.Add(time.Hour).Format(time.RFC3339)})
					}
					resource(reservations)
				default:
					t.Errorf("unexpected request: %s %s %s", req.Method, req.Params.Name, req.Params.URI)
					fail("unexpected request")
				}
			}))
			defer server.Close()
			adapter := NewWorkCoordinationAdapter(WorkCoordinationAdapterConfig{
				ProjectDir: project, AgentMailEnabled: true,
				AgentMailClient: agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project)),
			})
			section := adapter.collectCoordination(context.Background(), now)
			if section.MailComplete != tc.wantMailComplete || section.ReservationsComplete != tc.wantReservationsComplete {
				t.Fatalf("source completeness = mail %t, reservations %t; want %t, %t", section.MailComplete, section.ReservationsComplete, tc.wantMailComplete, tc.wantReservationsComplete)
			}
			if section.MailScopeRestricted != tc.wantMailScopeRestricted {
				t.Fatalf("restricted mail scope = %t, want %t", section.MailScopeRestricted, tc.wantMailScopeRestricted)
			}
			if (section.Mail != nil) != tc.wantMail {
				t.Fatalf("mail = %+v, want present=%t", section.Mail, tc.wantMail)
			}
			if section.Mail != nil && (section.Mail.PendingAck != tc.wantPendingAck || section.Mail.TotalUnread != tc.wantPendingAck) {
				t.Fatalf("mail = %+v, want %d pending/unread", section.Mail, tc.wantPendingAck)
			}
			if tc.wantMail && section.Threads == nil {
				t.Fatal("a known mail result must include its thread summary, even when empty")
			}
			if (section.Reservations != nil) != tc.wantReservationsComplete {
				t.Fatalf("reservations = %+v, want present=%t", section.Reservations, tc.wantReservationsComplete)
			}
			if section.Reservations != nil && section.Reservations.Active != tc.reservations {
				t.Fatalf("active reservations = %d, want %d", section.Reservations.Active, tc.reservations)
			}
			if !section.Available {
				t.Fatal("a successful source must keep coordination available, including an authoritative empty result")
			}
			if tc.wantReason != "" && !strings.Contains(section.Reason, tc.wantReason) {
				t.Fatalf("reason = %q, want %q", section.Reason, tc.wantReason)
			}
			if got := fetches.Load(); got != int64(tc.wantInboxFetches) {
				t.Fatalf("fetch_inbox calls = %d, want %d", got, tc.wantInboxFetches)
			}
			wire, err := json.Marshal(section)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(wire), "Complete") || strings.Contains(string(wire), "_complete") ||
				strings.Contains(string(wire), "MailScopeRestricted") || strings.Contains(string(wire), "mail_scope_restricted") {
				t.Fatalf("internal collection authority leaked to the wire: %s", wire)
			}
		})
	}
}

func TestCoordinationDisabledAgentMailMakesNoRequests(t *testing.T) {
	for _, disableBy := range []string{"environment", "config"} {
		t.Run(disableBy, func(t *testing.T) {
			project := t.TempDir()
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected Agent Mail request", http.StatusInternalServerError)
			}))
			defer server.Close()
			t.Setenv("AGENT_MAIL_URL", server.URL+"/")
			t.Setenv("AGENT_MAIL_ENABLED", "")
			t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
			if disableBy == "environment" {
				t.Setenv("AGENT_MAIL_ENABLED", "false")
			} else {
				content := "[agent_mail]\nenabled = false\n"
				if err := os.WriteFile(os.Getenv("NTM_CONFIG"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := DefaultWorkCoordinationAdapterConfig(project)
			// Even an injected client must not bypass the explicit opt-out.
			cfg.AgentMailClient = agentmail.NewClient(agentmail.WithBaseURL(server.URL+"/"), agentmail.WithProjectKey(project))
			adapter := NewWorkCoordinationAdapter(cfg)
			if cfg.AgentMailEnabled || adapter.mailClient() != nil {
				t.Fatal("disabled Agent Mail must not create an adapter client")
			}
			section := adapter.collectCoordination(context.Background(), time.Now())
			if got := requests.Load(); got != 0 {
				t.Fatalf("disabled Agent Mail made %d HTTP requests", got)
			}
			if section.Reason != "agent mail disabled" {
				t.Fatalf("disabled reason = %q", section.Reason)
			}
		})
	}
}

// TestCollectPreservesWorkWhenMailEnrichmentTimesOut: fast Beads + 50 slow
// identities + a deadline the inbox sweep cannot meet. The completed work
// section must survive with correct counts; only coordination degrades.
func TestCollectPreservesWorkWhenMailEnrichmentTimesOut(t *testing.T) {
	projectDir := fastBeadsProject(t, 2, 4)
	var fetches atomic.Int64
	srv := slowMailServer(t, 50, 400*time.Millisecond, &fetches)

	cfg := DefaultWorkCoordinationAdapterConfig(projectDir)
	cfg.AgentMailClient = agentmail.NewClient(
		agentmail.WithBaseURL(srv.URL+"/"),
		agentmail.WithProjectKey(projectDir),
	)
	adapter := NewWorkCoordinationAdapter(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	batch, err := adapter.Collect(ctx)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Collect returned error %v; a coordination timeout must not fail a completed work section", err)
	}
	if batch == nil || batch.Work == nil || !batch.Work.Available || batch.Work.Summary == nil {
		t.Fatalf("work section missing/unavailable: %+v", batch)
	}
	if batch.Work.Summary.Ready != 2 || batch.Work.Summary.InProgress != 4 {
		t.Fatalf("work summary = ready %d / in_progress %d, want 2 / 4", batch.Work.Summary.Ready, batch.Work.Summary.InProgress)
	}
	// Coordination degrades honestly: either unavailable, or partial with an
	// explicit timeout reason — never silently presented as complete.
	if batch.Coordination == nil {
		t.Fatal("coordination section missing")
	}
	if batch.Coordination.Available && !strings.Contains(batch.Coordination.Reason, "timed out") {
		t.Fatalf("coordination = available with reason %q, want a timeout marker on a cut-short sweep", batch.Coordination.Reason)
	}
	if batch.Coordination.MailComplete {
		t.Fatal("a timed-out inbox sweep cannot advance an authoritative mail baseline")
	}
	// Bounded: the deadline plus at most one in-flight inbox round per worker.
	if elapsed > 4*time.Second {
		t.Fatalf("Collect took %v, want bounded near the 1.5s deadline", elapsed)
	}
	// No fetch outlives the call: the count is stable once Collect returns.
	after := fetches.Load()
	time.Sleep(600 * time.Millisecond)
	if final := fetches.Load(); final != after {
		t.Fatalf("inbox fetches continued after Collect returned: %d -> %d", after, final)
	}
}

// TestCollectAggregatorKeepsPartialBatchSections: even when an adapter DOES
// return an error, the aggregator must merge whatever sections its batch
// carries instead of discarding the batch wholesale.
func TestCollectAggregatorKeepsPartialBatchSections(t *testing.T) {
	agg := NewSignalAggregator(0)
	agg.RegisterAdapter(&partialBatchAdapter{})

	signals, err := agg.Collect(context.Background())
	if err != nil || signals == nil {
		t.Fatalf("aggregator Collect: signals=%v err=%v", signals, err)
	}
	if len(signals.CollectionErrors) != 1 {
		t.Fatalf("collection errors = %v, want the adapter's typed error recorded", signals.CollectionErrors)
	}
	if signals.Work == nil || !signals.Work.Available || signals.Work.Summary == nil || signals.Work.Summary.Ready != 7 {
		t.Fatalf("work section = %+v, want the partial batch's completed work merged", signals.Work)
	}
}

type partialBatchAdapter struct{}

func (p *partialBatchAdapter) Name() string                   { return "partial" }
func (p *partialBatchAdapter) Available(context.Context) bool { return true }
func (p *partialBatchAdapter) LastError() error               { return nil }
func (p *partialBatchAdapter) Collect(context.Context) (*SignalBatch, error) {
	work := NewWorkSection()
	work.Available = true
	work.Summary = &WorkSummary{Ready: 7}
	return &SignalBatch{Source: "partial", CollectedAt: time.Now(), Work: work}, context.DeadlineExceeded
}
