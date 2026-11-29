package robot

// Regression tests for GitHub issue #254: --robot-snapshot and --robot-status
// returned an authoritative empty session list when every runtime projection
// row aged past stale_after. GetFreshRuntimeSessions returns zero rows and no
// error in that window, and the projection-backed builders used to treat that
// as a valid answer, short-circuiting the live tmux path.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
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

func TestProjectionSnapshotStaleRowsRefusesEmptyAnswer(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)
	// Every projection row has aged out.
	upsertProjectionSession(t, store, "alpha", time.Now().UTC().Add(-time.Minute))

	live := []tmux.Session{{Name: "alpha", Attached: true}}
	_, err := buildProjectionBackedSnapshotSessions(store, live)
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("stale projection with live tmux sessions must return errProjectionStaleEmpty, got %v", err)
	}
}

func TestProjectionSnapshotEmptyStoreWithLiveSessionsRefusesEmptyAnswer(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)

	live := []tmux.Session{{Name: "alpha"}, {Name: "beta"}}
	_, err := buildProjectionBackedSnapshotSessions(store, live)
	if !errors.Is(err, errProjectionStaleEmpty) {
		t.Fatalf("empty projection with live tmux sessions must return errProjectionStaleEmpty, got %v", err)
	}
}

func TestProjectionSnapshotGenuinelyIdleStaysAuthoritative(t *testing.T) {
	t.Parallel()
	store := newProjectionTestStore(t)

	sessions, err := buildProjectionBackedSnapshotSessions(store, nil)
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
	sessions, err := buildProjectionBackedSnapshotSessions(store, live)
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
