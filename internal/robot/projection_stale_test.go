package robot

// Regression tests for GitHub issue #254: --robot-snapshot and --robot-status
// returned an authoritative empty session list when every runtime projection
// row aged past stale_after. GetFreshRuntimeSessions returns zero rows and no
// error in that window, and the projection-backed builders used to treat that
// as a valid answer, short-circuiting the live tmux path.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// A disabled Agent Mail integration must not be contacted by either of the
// projection's independent collectors (ntm#399). In particular, an empty
// configured URL must never become a probe of the default localhost port.
func TestProjectionMailCollectorHonorsDisableSettings(t *testing.T) {
	for _, mode := range []string{"environment", "config"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			defer server.Close()

			project := t.TempDir()
			configPath := filepath.Join(t.TempDir(), "config.toml")
			t.Setenv("NTM_CONFIG", configPath)
			t.Setenv("AGENT_MAIL_URL", server.URL+"/")
			t.Setenv("AGENT_MAIL_ENABLED", "")
			if mode == "environment" {
				t.Setenv("AGENT_MAIL_ENABLED", "false")
			} else {
				if err := os.WriteFile(configPath, []byte("[agent_mail]\nenabled = false\nurl = \"\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AGENT_MAIL_URL", "")
			}

			summary, agents, stats := fetchAgentMailDataContext(context.Background(), project)
			if summary != nil || len(agents) != 0 || len(stats) != 0 {
				t.Fatalf("disabled mail produced a projection: %+v, %+v, %+v", summary, agents, stats)
			}
			if got := requests.Load(); got != 0 {
				t.Fatalf("disabled mail collector sent %d HTTP requests", got)
			}
		})
	}
}

func newProjectionTestStore(t *testing.T) *state.Store {
	t.Helper()
	store := openFastRobotMemoryStore(t)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func upsertProjectionSession(t *testing.T, store *state.Store, name string, staleAfter time.Time) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name:         name,
		Attached:     true,
		WindowCount:  1,
		PaneCount:    1,
		AgentCount:   1,
		ActiveAgents: 1,
		HealthStatus: state.HealthStatusHealthy,
		CollectedAt:  now,
		StaleAfter:   staleAfter,
	}); err != nil {
		t.Fatalf("UpsertRuntimeSession(%s): %v", name, err)
	}
}

func TestProjectionRetainsInventoryUntilCompleteCensus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "tmux")
	script := `#!/bin/sh
case "$NTM_TEST_INVENTORY:$1" in
  denied:list-sessions) echo 'error connecting to socket (Permission denied)' >&2; exit 1 ;;
  empty:list-sessions) echo 'no sessions' >&2; exit 1 ;;
  malformed:list-sessions) echo 'bad row'; exit 0 ;;
  *:list-sessions) echo 'alpha_NTM_SEP_1_NTM_SEP_0_NTM_SEP_1700000000_NTM_SEP_/project'; exit 0 ;;
  failure:list-panes) echo 'read failed' >&2; exit 1 ;;
  changed:list-panes) exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_TMUX_BINARY", binary)
	prev := tmux.DefaultClient
	tmux.DefaultClient = tmux.NewClient("")
	t.Cleanup(func() { tmux.DefaultClient = prev })
	store := newProjectionTestStore(t)
	now := time.Now().UTC()
	seed := &NormalizedSnapshot{
		Sessions: []state.RuntimeSession{{Name: "alpha", ProjectPath: dir}, {Name: "expired", ProjectPath: dir}},
		Agents:   []state.RuntimeAgent{{SessionName: "alpha", Pane: "%1", AgentType: "claude"}},
	}
	if err := persistNormalizedProjection(store, &adapters.AggregatedSignals{CollectedAt: now}, seed, time.Hour); err != nil {
		t.Fatal(err)
	}
	old, err := store.GetRuntimeSession("expired")
	if err != nil || old == nil {
		t.Fatalf("read seeded session: %+v, %v", old, err)
	}
	old.StaleAfter = now.Add(-time.Hour)
	if err := store.UpsertRuntimeSession(old); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"denied", "malformed", "failure", "changed", "empty"} {
		t.Setenv("NTM_TEST_INVENTORY", mode)
		snapshot, err := collectNormalizedTmuxProjectionContext(t.Context(), store, dir, time.Hour)
		empty := mode == "empty"
		if (err == nil) != empty || (snapshot != nil) != empty {
			t.Fatalf("%s: snapshot=%+v, error=%v", mode, snapshot, err)
		}
		if err := persistNormalizedProjection(store, &adapters.AggregatedSignals{CollectedAt: now.Add(time.Minute)}, snapshot, time.Hour); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"alpha", "expired"} {
			row, err := store.GetRuntimeSession(name)
			if err != nil || (row == nil) != empty || (row != nil && (!row.CollectedAt.Equal(now) || row.ProjectPath != dir)) {
				t.Fatalf("%s: runtime session %s=%+v, %v", mode, name, row, err)
			}
		}
		agent, err := store.GetRuntimeAgent("alpha:%1")
		if err != nil || (agent == nil) != empty || (agent != nil && !agent.CollectedAt.Equal(now)) {
			t.Fatalf("%s: runtime agent=%+v, %v", mode, agent, err)
		}
	}
}

func TestProjectionSnapshotStaleRowsRefusesEmptyAnswer(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	// Every projection row has aged out.
	upsertProjectionSession(t, store, "alpha", time.Now().UTC().Add(-time.Minute))

	live := []tmux.Session{{Name: "alpha", Attached: true}}
	_, err := buildProjectionBackedSnapshotSessions(store, live, "", nil)
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("stale projection with live tmux sessions must return errProjectionStaleEmpty, got %v", err)
	}
}

func TestProjectionSnapshotEmptyStoreWithLiveSessionsRefusesEmptyAnswer(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)

	live := []tmux.Session{{Name: "alpha"}, {Name: "beta"}}
	_, err := buildProjectionBackedSnapshotSessions(store, live, "", nil)
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("empty projection with live tmux sessions must return errProjectionStaleEmpty, got %v", err)
	}
}

func TestProjectionSnapshotGenuinelyIdleStaysAuthoritative(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)

	sessions, err := buildProjectionBackedSnapshotSessions(store, nil, "", nil)
	if err != nil {
		t.Fatalf("idle machine (no live tmux sessions) must serve the projection, got %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

func TestProjectionSnapshotFreshRowsServed(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	upsertProjectionSession(t, store, "alpha", time.Now().UTC().Add(time.Hour))

	live := []tmux.Session{{Name: "alpha", Attached: true}}
	sessions, err := buildProjectionBackedSnapshotSessions(store, live, "", nil)
	if err != nil {
		t.Fatalf("fresh projection must be served: %v", err)
	}
	if len(sessions) != 1 || sessions[0].Name != "alpha" {
		t.Fatalf("expected [alpha], got %+v", sessions)
	}
}

func withProjectionLiveSessions(t *testing.T, fn func() ([]tmux.Session, error)) {
	t.Helper()
	old := projectionLiveSessions
	projectionLiveSessions = fn
	t.Cleanup(func() { projectionLiveSessions = old })
}

func TestProjectionStatusStaleRowsFallsBackWhenTmuxHasSessions(t *testing.T) {
	store := newProjectionTestStore(t)
	upsertProjectionSession(t, store, "alpha", time.Now().UTC().Add(-time.Minute))

	withProjectionLiveSessions(t, func() ([]tmux.Session, error) {
		return []tmux.Session{{Name: "alpha"}}, nil
	})

	_, err := buildProjectionBackedStatus(store, config.Default(), PaginationOptions{ProjectDir: t.TempDir()})
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("stale projection with live tmux sessions must return errProjectionStaleEmpty, got %v", err)
	}
}

func TestProjectionStatusStaleRowsFallsBackWhenTmuxCheckFails(t *testing.T) {
	store := newProjectionTestStore(t)

	withProjectionLiveSessions(t, func() ([]tmux.Session, error) {
		return nil, errors.New("tmux unavailable")
	})

	_, err := buildProjectionBackedStatus(store, config.Default(), PaginationOptions{ProjectDir: t.TempDir()})
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("unverifiable empty projection must not be served as authoritative, got %v", err)
	}
}

func TestProjectionStatusGenuinelyIdleServed(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	store := newProjectionTestStore(t)

	withProjectionLiveSessions(t, func() ([]tmux.Session, error) {
		return nil, nil
	})

	output, err := buildProjectionBackedStatus(store, config.Default(), PaginationOptions{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("confirmed-idle machine must serve the projection: %v", err)
	}
	if len(output.Sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(output.Sessions))
	}
}

func TestProjectionStatusFreshRowsServedWithoutLiveCheck(t *testing.T) {
	if runIsolatedRobotTest(t) {
		return
	}
	store := newProjectionTestStore(t)
	upsertProjectionSession(t, store, "alpha", time.Now().UTC().Add(time.Hour))

	withProjectionLiveSessions(t, func() ([]tmux.Session, error) {
		t.Fatal("fresh projection must not trigger a live tmux check")
		return nil, nil
	})

	output, err := buildProjectionBackedStatus(store, config.Default(), PaginationOptions{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("fresh projection must be served: %v", err)
	}
	if len(output.Sessions) != 1 || output.Sessions[0].Name != "alpha" {
		t.Fatalf("expected [alpha], got %+v", output.Sessions)
	}
}

func TestProjectionMailRefreshPreservesUnobservedInboxes(t *testing.T) {
	project := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("[alerts]\nenabled = false\n[agent_mail]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NTM_CONFIG", configPath)
	t.Setenv("AGENT_MAIL_ENABLED", "false")
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return &adapters.WorkSection{Available: true, Summary: &adapters.WorkSummary{}}, nil
	})

	for _, tc := range []struct {
		name         string
		coordination *adapters.CoordinationSection
		greenUnread  int
		greenRead    bool
	}{
		{name: "missing section", greenUnread: 2},
		{
			name:         "unavailable mail",
			coordination: &adapters.CoordinationSection{Reason: "agent mail unavailable"},
			greenUnread:  2,
		},
		{
			name: "handoff available while mail failed",
			coordination: &adapters.CoordinationSection{
				Available: true,
				Handoff:   &adapters.HandoffSummary{Session: "alpha", Status: "blocked"},
				Reason:    "agent mail unavailable",
			},
			greenUnread: 2,
		},
		{
			name: "reservations available while mail failed",
			coordination: &adapters.CoordinationSection{
				Available: true, ReservationsComplete: true,
				Reservations: &adapters.ReservationsSummary{},
			},
			greenUnread: 2,
		},
		{
			name: "partial inbox sweep updates observed agent",
			coordination: &adapters.CoordinationSection{
				Available: true,
				Mail: &adapters.MailSummary{ByAgent: map[string]adapters.AgentMailStats{
					"GreenStone": {Unread: 4},
				}},
			},
			greenUnread: 4,
			greenRead:   true,
		},
		{
			name: "successful empty inbox clears only observed agent",
			coordination: &adapters.CoordinationSection{
				Available: true,
				Mail: &adapters.MailSummary{ByAgent: map[string]adapters.AgentMailStats{
					"GreenStone": {},
				}},
			},
			greenRead: true,
		},
		{
			name: "complete restricted sweep preserves excluded agent",
			coordination: &adapters.CoordinationSection{
				Available: true, MailComplete: true, MailScopeRestricted: true,
				Mail: &adapters.MailSummary{ByAgent: map[string]adapters.AgentMailStats{
					"GreenStone": {Unread: 4},
				}},
			},
			greenUnread: 4,
			greenRead:   true,
		},
		{
			name: "empty restricted sweep is not project-wide absence",
			coordination: &adapters.CoordinationSection{
				Available: true, MailComplete: true, MailScopeRestricted: true,
				Mail: &adapters.MailSummary{ByAgent: map[string]adapters.AgentMailStats{}},
			},
			greenUnread: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newProjectionTestStore(t)
			collectedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			refreshAt := collectedAt.Add(time.Minute)
			const staleWindow = time.Hour
			snapshot := &NormalizedSnapshot{Sessions: []state.RuntimeSession{{
				Name: "alpha", ProjectPath: project, HealthStatus: state.HealthStatusHealthy,
			}}}
			seed := &adapters.AggregatedSignals{
				CollectedAt: collectedAt,
				Coordination: &adapters.CoordinationSection{
					Available: true, ProjectDir: project, MailComplete: true,
					Mail: &adapters.MailSummary{ByAgent: map[string]adapters.AgentMailStats{
						"BlueLake":   {Unread: 3, Pending: 2, Urgent: 1, LatestSubject: "Review needed"},
						"GreenStone": {Unread: 2, Pending: 1, Urgent: 1},
					}},
				},
			}
			if err := persistNormalizedProjection(store, seed, snapshot, staleWindow); err != nil {
				t.Fatal(err)
			}
			if tc.coordination != nil {
				tc.coordination.ProjectDir = project
			}
			refresh := &adapters.AggregatedSignals{CollectedAt: refreshAt, Coordination: tc.coordination}
			if err := persistNormalizedProjection(store, refresh, snapshot, staleWindow); err != nil {
				t.Fatal(err)
			}

			rows, err := store.ListFreshRuntimeCoordination(project, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 {
				t.Fatalf("refresh discarded an unobserved inbox: %+v", rows)
			}
			byAgent := make(map[string]state.RuntimeCoordination, len(rows))
			for _, row := range rows {
				byAgent[row.AgentName] = row
			}
			blue := byAgent["BlueLake"]
			if blue.UnreadCount != 3 || blue.PendingAckCount != 2 || blue.UrgentCount != 1 || blue.LastMessageSubject != "Review needed" {
				t.Fatalf("unobserved inbox changed: %+v", blue)
			}
			if !blue.CollectedAt.Equal(collectedAt) || !blue.StaleAfter.Equal(collectedAt.Add(staleWindow)) {
				t.Fatalf("unobserved inbox freshness was renewed: %+v", blue)
			}
			green := byAgent["GreenStone"]
			if green.UnreadCount != tc.greenUnread {
				t.Fatalf("observed inbox unread = %d, want %d", green.UnreadCount, tc.greenUnread)
			}
			wantGreenAt := collectedAt
			wantUrgent, wantPending := 2, 3
			if tc.greenRead {
				wantGreenAt = refreshAt
				wantUrgent, wantPending = 1, 2
			}
			if !green.CollectedAt.Equal(wantGreenAt) || !green.StaleAfter.Equal(wantGreenAt.Add(staleWindow)) {
				t.Fatalf("observed inbox freshness does not match collection: %+v", green)
			}

			// Exercise the same public status entry point used by --robot-status.
			status, err := GetStatusWithOptions(PaginationOptions{Store: store, ExplicitStore: true, ProjectDir: project})
			if err != nil {
				t.Fatal(err)
			}
			if status.Summary.MailUnread != 3+tc.greenUnread || status.Summary.MailUrgent != wantUrgent {
				t.Fatalf("status lost mail after refresh: %+v", status.Summary)
			}
			coordination := snapshotCoordinationFromRuntime(rows, nil)
			if coordination.PendingAck != wantPending {
				t.Fatalf("snapshot pending acknowledgements = %d, want %d", coordination.PendingAck, wantPending)
			}

			// A successful unscoped empty collection still removes old inboxes.
			refresh.CollectedAt = refreshAt.Add(time.Second)
			refresh.Coordination = adapters.NormalizeCoordination(adapters.CoordinationInputs{ProjectDir: project, MailComplete: true})
			if err := persistNormalizedProjection(store, refresh, snapshot, staleWindow); err != nil {
				t.Fatal(err)
			}
			rows, err = store.ListFreshRuntimeCoordination(project, "")
			if err != nil || len(rows) != 0 {
				t.Fatalf("complete empty collection did not clear inboxes: %+v, error=%v", rows, err)
			}
			status, err = GetStatusWithOptions(PaginationOptions{Store: store, ExplicitStore: true, ProjectDir: project})
			if err != nil || status.Summary.MailUnread != 0 || status.Summary.MailUrgent != 0 {
				t.Fatalf("complete empty collection did not clear status: %+v, error=%v", status, err)
			}
		})
	}
}

func TestInboxProjectionSeparatesProjectsWithIdenticalRecipients(t *testing.T) {
	store := newProjectionTestStore(t)
	first, second := t.TempDir(), t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	cfg := config.Default()
	cfg.Alerts.Enabled = false
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return &adapters.WorkSection{Available: true, Summary: &adapters.WorkSummary{}}, nil
	})
	// Keep status on its projection path without contacting a running tmux server.
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "active", ProjectPath: first, CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	refresh := func(project string, at time.Time, mail map[string]adapters.AgentMailStats) {
		t.Helper()
		signals := &adapters.AggregatedSignals{
			CollectedAt: at,
			Coordination: &adapters.CoordinationSection{
				ProjectDir: project, Available: true, MailComplete: true,
				Mail: &adapters.MailSummary{ByAgent: mail},
			},
		}
		if err := persistNormalizedProjection(store, signals, nil, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	refresh(first, now, map[string]adapters.AgentMailStats{
		"BlueLake": {Unread: 2, LatestSubject: "first project"},
	})
	refresh(second, now.Add(time.Second), map[string]adapters.AgentMailStats{
		"BlueLake": {Unread: 7, Urgent: 1, LatestSubject: "second project"},
		"RedHill":  {Unread: 3, Pending: 2},
	})
	// An unidentified collection cannot replace either project’s inbox.
	refresh("", now.Add(2*time.Second), map[string]adapters.AgentMailStats{"BlueLake": {Unread: 99}})
	inspect, err := GetInspectCoordination(InspectCoordinationOptions{AgentName: "BlueLake", ProjectDir: first, Store: store})
	if err != nil || !inspect.Success || inspect.Detail.Mail.Unread != 2 || inspect.Detail.Mail.LatestSubject != "first project" {
		t.Fatalf("first project's inbox: %+v, %v", inspect, err)
	}
	status, err := buildProjectionBackedStatus(store, cfg, PaginationOptions{ProjectDir: first})
	if err != nil || status.Summary.MailUnread != 2 || status.Summary.MailUrgent != 0 {
		t.Fatalf("first project's status: %+v, %v", status, err)
	}
	refresh(first, now.Add(3*time.Second), nil)
	firstRows, err := store.ListFreshRuntimeCoordination(first, "")
	if err != nil || len(firstRows) != 0 {
		t.Fatalf("first project after complete empty sweep: %+v, %v", firstRows, err)
	}
	snap, err := buildProjectionBackedSnapshot(store, cfg, PaginationOptions{ProjectDir: second}, nil, nil, second)
	if err != nil || snap.Coordination == nil || snap.Coordination.MailUnread != 10 || snap.Coordination.MailUrgent != 1 || snap.Coordination.PendingAck != 2 {
		t.Fatalf("second project's snapshot after first was cleared: %+v, %v", snap, err)
	}
	other, err := store.GetRuntimeCoordination(second, "BlueLake")
	if err != nil || other == nil || other.LastMessageSubject != "second project" || !other.CollectedAt.Equal(now.Add(time.Second)) {
		t.Fatalf("second project's inbox after first was cleared: %+v, %v", other, err)
	}
}

// bd-0p1kz: the mail sweep marks an inbox's unread count a lower bound when it
// could not read all of that inbox's unread mail, but the runtime coordination
// rows dropped the mark, so projection-backed --robot-status, the snapshot's
// coordination section and its summary, and coordination inspect printed the
// count as exact.
func TestInboxProjectionCarriesUnreadLowerBound(t *testing.T) {
	store := newProjectionTestStore(t)
	project := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	cfg := config.Default()
	cfg.Alerts.Enabled = false
	stubRobotWork(t, func(context.Context, *state.Store, adapters.WorkCoordinationAdapterConfig, bool) (*adapters.WorkSection, error) {
		return &adapters.WorkSection{Available: true, Summary: &adapters.WorkSummary{}}, nil
	})
	// Keep status on its projection path without contacting a running tmux server.
	if err := store.UpsertRuntimeSession(&state.RuntimeSession{
		Name: "active", ProjectPath: project, CollectedAt: now, StaleAfter: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	unread := func(at time.Time, ids ...int) []agentmail.InboxMessage {
		messages := make([]agentmail.InboxMessage, 0, len(ids))
		for _, id := range ids {
			messages = append(messages, agentmail.InboxMessage{ID: id, Subject: "work", CreatedTS: agentmail.FlexTime{Time: at}})
		}
		return messages
	}
	// The sweep's own normalization produces the stats the projection stores.
	refresh := func(at time.Time, lowerBound map[string]bool) {
		t.Helper()
		section := adapters.NormalizeCoordination(adapters.CoordinationInputs{
			ProjectDir: project,
			InboxByAgent: map[string][]agentmail.InboxMessage{
				"BlueLake": unread(at, 1, 2, 3),
				"RedHill":  unread(at, 4),
			},
			UnreadLowerBound: lowerBound,
			MailComplete:     true,
			Now:              at,
		})
		if section.Mail == nil || section.Mail.UnreadLowerBound != lowerBound["BlueLake"] {
			t.Fatalf("sweep mail summary %+v, want BlueLake's lower bound %v", section.Mail, lowerBound["BlueLake"])
		}
		if err := persistNormalizedProjection(store, &adapters.AggregatedSignals{CollectedAt: at, Coordination: section}, nil, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string, blueLakeLowerBound bool) {
		t.Helper()
		status, err := buildProjectionBackedStatus(store, cfg, PaginationOptions{ProjectDir: project})
		if err != nil || status.Summary.MailUnread != 4 || status.Summary.MailUnreadLowerBound != blueLakeLowerBound {
			t.Fatalf("%s: projection-backed status summary %+v, %v; want mail_unread 4, lower bound %v", stage, status.Summary, err, blueLakeLowerBound)
		}
		snap, err := buildProjectionBackedSnapshot(store, cfg, PaginationOptions{ProjectDir: project}, nil, nil, project)
		if err != nil || snap.Coordination == nil || snap.Coordination.MailUnread != 4 {
			t.Fatalf("%s: snapshot coordination %+v, %v; want mail_unread 4", stage, snap, err)
		}
		raw, err := json.Marshal(snap.Coordination)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"mail_unread_lower_bound":true`) != blueLakeLowerBound {
			t.Fatalf("%s: snapshot coordination %s, want mail_unread_lower_bound set exactly when %v", stage, raw, blueLakeLowerBound)
		}
		if snap.Summary.MailUnread != 4 || snap.Summary.MailUnreadLowerBound != blueLakeLowerBound {
			t.Fatalf("%s: snapshot summary %+v, want mail_unread 4, lower bound %v", stage, snap.Summary, blueLakeLowerBound)
		}
		for agent, want := range map[string]struct {
			unread     int
			lowerBound bool
		}{"BlueLake": {3, blueLakeLowerBound}, "RedHill": {1, false}} {
			inspect, err := GetInspectCoordination(InspectCoordinationOptions{AgentName: agent, ProjectDir: project, Store: store})
			if err != nil || !inspect.Success || inspect.Detail.Mail.Unread != want.unread || inspect.Detail.Mail.UnreadLowerBound != want.lowerBound {
				t.Fatalf("%s: inspect %s mail %+v, %v; want unread %d, lower bound %v", stage, agent, inspect.Detail.Mail, err, want.unread, want.lowerBound)
			}
		}
	}

	refresh(now, map[string]bool{"BlueLake": true})
	check("lower-bound sweep", true)
	// A later complete read replaces the mark along with the count.
	refresh(now.Add(time.Second), nil)
	check("exact sweep", false)
}

func TestDelayedTmuxCensusCannotResurrectRemovedPanes(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	start := time.Now().UTC()
	fleet := func(at time.Time, pane string) *NormalizedSnapshot {
		return &NormalizedSnapshot{
			CollectedAt: at,
			Sessions:    []state.RuntimeSession{{Name: "alpha"}},
			Agents:      []state.RuntimeAgent{{SessionName: "alpha", Pane: pane, AgentType: "claude"}},
		}
	}
	persist := func(snapshot *NormalizedSnapshot, finished time.Time) {
		t.Helper()
		if err := persistNormalizedProjection(store, &adapters.AggregatedSignals{CollectedAt: finished}, snapshot, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	old := fleet(start, "%1")
	persist(old, start)
	persist(&NormalizedSnapshot{CollectedAt: start.Add(time.Second)}, start.Add(time.Second))
	// An earlier census finishes its slow pane captures after an empty census.
	persist(old, start.Add(2*time.Second))
	sessions, err := store.GetFreshRuntimeSessions()
	if err != nil || len(sessions) != 0 {
		t.Fatalf("old census resurrected sessions: %+v, err %v", sessions, err)
	}
	persist(fleet(start.Add(3*time.Second), "%9"), start.Add(3*time.Second))
	persist(old, start.Add(4*time.Second))
	agents, err := store.GetRuntimeAgentsBySession("alpha")
	if err != nil || len(agents) != 1 || agents[0].Pane != "%9" {
		t.Fatalf("old census displaced replacement pane: %+v, err %v", agents, err)
	}
}
