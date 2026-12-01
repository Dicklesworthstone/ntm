package watcher

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestConfiguredWatcherRequiresProjectAndPaneGenerationForLegacyIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	project, other := t.TempDir(), t.TempDir()
	legacy := filepath.Join(home, ".claude", "agent-mail", "identity.7")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("BlueLake\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bind := func(dir string, pid int) {
		t.Helper()
		registry, err := agentmail.LoadSessionAgentRegistry("demo", dir)
		if err != nil {
			t.Fatal(err)
		}
		if registry == nil {
			registry = agentmail.NewSessionAgentRegistry("demo", dir)
		}
		registry.AddAgent("demo__cc_1", "%7", "BlueLake")
		registry.SetPanePID("%7", pid)
		if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
			t.Fatal(err)
		}
	}
	bind(other, 71)
	pane := tmux.Pane{ID: "%7", PID: 71, Type: tmux.AgentClaude}
	output := "Edited src/foreign.go"
	w := NewFileReservationWatcherFromConfig(DefaultFileReservationConfigValues(), nil, project, "", "demo", nil)
	w.listSessionPanes = func(_ context.Context, session string) ([]tmux.Pane, error) {
		if session != "demo" {
			t.Fatalf("wrong mutation session: %q", session)
		}
		return []tmux.Pane{pane}, nil
	}
	w.listAllPanes = func(context.Context) (map[string][]tmux.Pane, error) {
		return map[string][]tmux.Pane{"demo": {pane}}, nil
	}
	w.capturePaneOutput = func(context.Context, string, int) (string, error) { return output, nil }
	leases := make(map[int]agentmail.FileReservation)
	var acquisitions []agentmail.FileReservationOptions
	w.client = &ownershipWatcherClient{
		reserve: func(o agentmail.FileReservationOptions) (*agentmail.ReservationResult, error) {
			acquisitions = append(acquisitions, o)
			if o.ProjectKey != project || o.AgentName != "BlueLake" || len(o.Paths) != 1 {
				t.Fatalf("wrong acquisition scope: %+v", o)
			}
			id := len(acquisitions)
			leases[id] = agentmail.FileReservation{
				ID: id, ProjectID: 42, AgentName: o.AgentName, PathPattern: o.Paths[0], Exclusive: true,
				Reason: o.Reason, ExpiresTS: agentmail.FlexTime{Time: time.Now().Add(time.Minute)},
			}
			return &agentmail.ReservationResult{Granted: []agentmail.FileReservation{leases[id]}}, nil
		},
		read: func(scope string) ([]agentmail.FileReservation, error) {
			if scope != project {
				t.Fatalf("wrong read scope: %q", scope)
			}
			var rows []agentmail.FileReservation
			for _, row := range leases {
				rows = append(rows, row)
			}
			return rows, nil
		},
		renew: func(o agentmail.RenewReservationsOptions) (*agentmail.RenewReservationsResult, error) {
			t.Fatalf("replacement process renewed its predecessor's lease: %+v", o)
			return nil, nil
		},
	}
	poll := func() { w.checkPaneOutputs(context.Background()) }
	poll()
	if len(acquisitions) != 0 {
		t.Fatalf("foreign registry or home-wide name authorized an acquisition: %+v", acquisitions)
	}

	// A new process with corroborating project evidence can use its legacy
	// name. Its predecessor's unregistered pending edit must not follow it.
	pane.PID = 72
	bind(project, pane.PID)
	output = "Edited src/own.go"
	poll()
	if len(acquisitions) != 1 || !reflect.DeepEqual(acquisitions[0].Paths, []string{"src/own.go"}) {
		t.Fatalf("replacement acquired old work or missed its own: %+v", acquisitions)
	}
	// Keep the original handle live while the same name registers again.
	// Neither late registration nor a matching name transfers this handle.
	pane.PID = 73
	output = "Edited src/next.go"
	poll()
	bind(project, pane.PID)
	poll()
	if len(acquisitions) != 1 {
		t.Fatalf("reused pane inherited an existing reservation: %+v", acquisitions)
	}
	delete(leases, 1)
	w.mu.Lock()
	tracked := w.activeReservations[pane.ID]
	lease := tracked.leases[1]
	lease.ExpiresTS = agentmail.FlexTime{Time: time.Now().Add(-time.Second)}
	tracked.leases[1] = lease
	w.mu.Unlock()
	poll()
	if len(acquisitions) != 2 || !reflect.DeepEqual(acquisitions[1].Paths, []string{"src/next.go"}) {
		t.Fatalf("lost predecessor lease was replayed or new work was dropped: %+v", acquisitions)
	}
}

func TestConfiguredWatcherDoesNotAcquireWithCachedOwnerAfterReceiptLoss(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	project := t.TempDir()
	receipt := []byte(`{"name":"BlueLake","session_name":"demo","pane_id":"%7","pane_pid":71}`)
	path, err := agentmail.MirrorPaneIdentityReceipt(project, "%7", receipt)
	if err != nil {
		t.Fatal(err)
	}
	w := NewFileReservationWatcherFromConfig(DefaultFileReservationConfigValues(), nil, project, "Fallback", "demo", nil)
	pane := tmux.Pane{ID: "%7", PID: 71, Type: tmux.AgentClaude}
	confirmed := pane
	w.listSessionPanes = func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{confirmed}, nil }
	output := "Edited src/first.go"
	w.capturePaneOutput = func(context.Context, string, int) (string, error) { return output, nil }
	var calls int
	w.client = &ownershipWatcherClient{reserve: func(o agentmail.FileReservationOptions) (*agentmail.ReservationResult, error) {
		calls++
		if o.AgentName != "BlueLake" || o.ProjectKey != project || !reflect.DeepEqual(o.Paths, []string{"src/first.go"}) {
			t.Fatalf("unexpected mutation: %+v", o)
		}
		return &agentmail.ReservationResult{Granted: []agentmail.FileReservation{{
			ID: 9, AgentName: o.AgentName, PathPattern: o.Paths[0], ProjectID: 42,
			Reason: o.Reason, Exclusive: true, ExpiresTS: agentmail.FlexTime{Time: time.Now().Add(time.Hour)},
		}}}, nil
	}}
	poll := func() { w.checkPaneForFileEdits(context.Background(), "demo", pane) }
	confirmed.PID++ // The pane respawned between capture and mutation.
	poll()
	if calls != 0 {
		t.Fatal("changed live tmux generation authorized a mutation")
	}
	confirmed = pane
	poll()
	if calls != 1 {
		t.Fatal("matching project-scoped receipt failed to authorize first edit")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	output = "Edited src/unbound.go"
	poll()
	stale := []byte(`{"name":"BlueLake","session_name":"demo","pane_id":"%7","pane_pid":70}`)
	if _, err := agentmail.MirrorPaneIdentityReceipt(project, "%7", stale); err != nil {
		t.Fatal(err)
	}
	poll()
	if _, err := agentmail.MirrorPaneIdentityReceipt(project, "%7", receipt); err != nil {
		t.Fatal(err)
	}
	// Continuation transferred the name, but the original pane and its
	// matching receipt have not been removed yet.
	registry := agentmail.NewSessionAgentRegistry("demo", project)
	registry.AddAgent("demo__cc_2", "%8", "BlueLake")
	registry.SetPanePID("%8", 72)
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatal(err)
	}
	poll()
	if calls != 1 || !reflect.DeepEqual(w.GetActiveReservations()["%7"].ReservationID, []int{9}) {
		t.Fatalf("lost or stale receipt changed ownership: calls=%d tracked=%+v", calls, w.GetActiveReservations()["%7"])
	}
}
