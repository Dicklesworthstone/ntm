package coordinator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestRunCycleRecoversRateLimitedOwnerBeforeRetryingItsDueLease(t *testing.T) {
	t.Parallel()
	c, store, client := newAssignmentHeartbeatTestCoordinator(t)
	before := store.Get("ntm-heartbeat")
	pane := foPane("%94", c.session+"__cc_1")
	observedCapture := "Error: rate limit exceeded. Try again in 7200 s.\n"
	c.monitor.observer = status.NewSessionObserverWithDependencies(status.NewDetector(), status.SessionObserverConfig{}, status.SessionObserverDependencies{
		ListPanes: func(context.Context, string) ([]tmux.PaneActivity, error) {
			return []tmux.PaneActivity{{Pane: pane, LastActivity: time.Now().Add(-time.Minute)}}, nil
		},
		CapturePane: func(context.Context, string, int) (string, error) { return observedCapture, nil },
	})
	captures := map[string]string{pane.ID: limitedLongWaitCapture}
	env := newFailoverTestEnv(t, []string{"claude"}, 30, []tmux.Pane{pane}, captures)
	env.fc.session = c.session
	recoverPane := env.fc.recoverPane
	env.fc.recoverPane = func(ctx context.Context, target tmux.Pane, provider string, request accountRecoveryRequest) (accountRecoveryOutcome, error) {
		outcome, err := recoverPane(ctx, target, provider, request)
		if err == nil && outcome.ConversationRecovered {
			observedCapture = idleCapture
			captures[pane.ID] = idleCapture
		}
		return outcome, err
	}
	c.ntmConfig = config.Default()
	c.ntmConfig.Integrations.CAAM.AutoFailover = true
	c.caamFailover = env.fc
	c.config.AutoAssign, c.config.ConflictNotify, c.config.ConflictNegotiate = true, true, true
	c.config.RotationUsageThreshold = 1
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		t.Fatal("failed lease maintenance admitted new work")
		return nil, nil
	}
	c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
		t.Fatal("failed lease maintenance started conflict actions")
		return nil, nil
	}

	results, err := c.RunCycle(t.Context())
	if err == nil || !strings.Contains(err.Error(), "no fresh healthy agent observation") || len(results) != 0 {
		t.Fatalf("rate-limited owner did not retain its lease failure: results=%+v err=%v", results, err)
	}
	if observed := c.GetAgents()[pane.ID]; observed == nil || observed.Status != robot.StateError || observed.Healthy {
		t.Fatalf("fixture did not exercise an unhealthy assigned worker: %+v", observed)
	}
	if len(env.switched) != 1 || env.switched[0] != "claude:acct-alt" || len(env.queried) != 1 ||
		len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 || c.rotation != nil || c.conflictDetector != nil {
		t.Fatalf("maintenance failure blocked recovery or widened its actions: switches=%v queries=%v renewals=%v releases=%v", env.switched, env.queried, client.renewRequests, client.releaseIDs)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	interrupted := store.Get(before.BeadID)
	if interrupted.ReservationRenewalError == "" || !interrupted.ReservationExpiresAt.Equal(*before.ReservationExpiresAt) ||
		interrupted.IdempotencyKey != before.IdempotencyKey || interrupted.ClaimActor != before.ClaimActor {
		t.Fatalf("recovery erased the unresolved lease evidence: %+v", interrupted)
	}

	// Recovery alone does not authorize work. The next observation must first
	// prove the owner healthy and renew its original exact leases.
	c.config.RotationUsageThreshold = 0
	c.config.ConflictNotify, c.config.ConflictNegotiate = false, false
	assigned := 0
	c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
		if len(client.renewRequests) != 1 {
			t.Fatal("new work preceded successful original lease renewal")
		}
		assigned++
		return nil, nil
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("recovered worker could not resume maintenance: %v", err)
	}
	if err := store.LoadStrict(); err != nil {
		t.Fatal(err)
	}
	after := store.Get(before.BeadID)
	if after.ReservationRenewalError != "" || !after.ReservationExpiresAt.After(time.Now().Add(time.Hour)) ||
		assigned != 1 || len(env.switched) != 1 || len(env.queried) != 1 || len(client.releaseIDs) != 0 {
		t.Fatalf("recovered worker did not resume once: row=%+v assigned=%d switches=%v queries=%v", after, assigned, env.switched, env.queried)
	}
}

func TestRunCycleMaintenanceFailoverKeepsObservationOptInAndCancellationGates(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"disabled", "missing config", "topology unavailable", "pane capture unavailable", "canceled before cycle", "canceled during maintenance", "canceled during recovery"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			c, _, client := newAssignmentHeartbeatTestCoordinator(t)
			leaseErr := errors.New("lease server unavailable")
			client.listErr = leaseErr
			pane := foPane("%94", c.session+"__cc_1")
			env := newFailoverTestEnv(t, []string{"claude"}, 30, []tmux.Pane{pane}, map[string]string{pane.ID: limitedLongWaitCapture})
			c.ntmConfig = config.Default()
			c.ntmConfig.Integrations.CAAM.AutoFailover = true
			c.caamFailover = env.fc
			c.config.AutoAssign, c.config.ConflictNotify, c.config.ConflictNegotiate = true, true, true
			c.config.RotationUsageThreshold = 1
			c.assignWorkFn = func(context.Context) ([]AssignmentResult, error) {
				t.Fatal("failed maintenance admitted new work")
				return nil, nil
			}
			c.detectConflictsFn = func(context.Context) ([]Conflict, error) {
				t.Fatal("failed maintenance started conflict actions")
				return nil, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failoverReads := 0
			env.fc.getPanes = func(context.Context, string) ([]tmux.Pane, error) {
				failoverReads++
				if mode == "canceled during recovery" {
					cancel()
				}
				return []tmux.Pane{pane}, nil
			}
			switch mode {
			case "disabled":
				c.ntmConfig.Integrations.CAAM.AutoFailover = false
			case "missing config":
				c.ntmConfig = nil
			case "topology unavailable":
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					return nil, errors.New("topology unavailable")
				}, nil)
			case "pane capture unavailable":
				setLostAssignmentObservation(c, func(context.Context, string) ([]tmux.PaneActivity, error) {
					return []tmux.PaneActivity{{Pane: pane}}, nil
				}, errors.New("capture unavailable"))
			case "canceled before cycle":
				cancel()
			case "canceled during maintenance":
				client.beforeList = cancel
			}
			results, err := c.RunCycle(ctx)
			if err == nil || len(results) != 0 {
				t.Fatalf("lost blocked-cycle outcome: results=%+v err=%v", results, err)
			}
			if strings.HasPrefix(mode, "canceled") && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
			if mode == "canceled during recovery" && !errors.Is(err, leaseErr) {
				t.Fatalf("recovery cancellation erased the prior lease failure: %v", err)
			}
			wantReads := 0
			if mode == "canceled during recovery" {
				wantReads = 1
			}
			if failoverReads != wantReads || len(env.switched) != 0 || len(env.queried) != 0 ||
				c.rotation != nil || c.conflictDetector != nil || len(client.renewRequests) != 0 || len(client.releaseIDs) != 0 {
				t.Fatalf("recovery crossed a gate: reads=%d want=%d switches=%v queries=%v", failoverReads, wantReads, env.switched, env.queried)
			}
		})
	}
}
