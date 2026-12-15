package robot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	dispatchsvc "github.com/Dicklesworthstone/ntm/internal/dispatch"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	statuspkg "github.com/Dicklesworthstone/ntm/internal/status"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func TestRestartBeadCorruptionRecovery(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	for _, corruptRead := range []string{"plan", "details"} {
		for _, test := range []struct {
			name     string
			dryRun   bool
			verified bool
		}{
			{name: "verified repair", verified: true},
			{name: "dry run", dryRun: true, verified: true},
			{name: "failed verification"},
		} {
			t.Run(corruptRead+"/"+test.name, func(t *testing.T) {
				if runIsolatedRobotTest(t) {
					return
				}
				t.Setenv("HOME", t.TempDir())
				w := newRobotRecoveryWorkspace(t, test.verified)
				pane := tmux.Pane{ID: "%7", Index: 1, Title: "restart-corrupt__cod_1", Type: tmux.AgentCodex}
				stores := 0
				deps := restartPaneDeps(&RestartPaneDependencies{
					LoadAssignmentPolicy:   func(string, string, bool) (*config.Config, error) { return config.Default(), nil },
					FetchActionable:        w.actionable,
					FetchBeadDetails:       bv.GetBeadAssignmentDetailsContext,
					AssignmentLedgerExists: func(string) (bool, error) { return false, nil },
					LoadStore: func(session string) (*assignment.AssignmentStore, error) {
						stores++
						return assignment.NewStore(session), nil
					},
					NewIdempotencyKey: func() (string, error) { return "restart-corruption-key", nil },
					ListPanes:         func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
				})
				if corruptRead == "details" {
					deps.FetchActionable = func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
						return []bv.TriageRecommendation{{ID: "bd-ctx", Title: "Add rate limiting middleware", Status: "open", Priority: 1}}, nil
					}
				}
				preflight, err := preflightRestartBead(t.Context(), RestartPaneOptions{
					Session: "restart-corrupt", Bead: "bd-ctx", ProjectDir: w.dir, DryRun: test.dryRun,
				}, pane, deps)
				if !test.dryRun && test.verified {
					if err != nil || preflight == nil || preflight.Coordinator == nil || stores != 1 {
						t.Fatalf("recovery did not prepare guarded assignment: %+v err=%v stores=%d", preflight, err, stores)
					}
				} else if err == nil || preflight != nil || stores != 0 {
					t.Fatalf("unsafe preflight reached mutation preparation: %+v err=%v stores=%d", preflight, err, stores)
				}
				repairs := 1
				if test.dryRun {
					repairs = 0
				}
				w.assertPreserved(t, repairs)
			})
		}
	}
}

func TestRestartPaneBeadPromptTemplate(t *testing.T) {
	t.Parallel()
	// Verify the template contains the expected placeholders
	if !strings.Contains(restartPaneBeadPromptTemplate, "{bead_id}") {
		t.Fatal("template missing {bead_id} placeholder")
	}
	if !strings.Contains(restartPaneBeadPromptTemplate, "{bead_title}") {
		t.Fatal("template missing {bead_title} placeholder")
	}
	if !strings.Contains(restartPaneBeadPromptTemplate, "AGENTS.md") {
		t.Fatal("template should reference AGENTS.md")
	}
	if !strings.Contains(restartPaneBeadPromptTemplate, "Agent Mail") {
		t.Fatal("template should reference Agent Mail")
	}
	if !strings.Contains(restartPaneBeadPromptTemplate, "br show") {
		t.Fatal("template should reference br show for bead details")
	}
}

func TestRestartPaneBeadPromptExpansion(t *testing.T) {
	t.Parallel()
	// Test that the template expands correctly using the same replacer logic
	beadID := "bd-abc12"
	beadTitle := "Fix authentication bug"

	prompt := strings.NewReplacer(
		"{bead_id}", beadID,
		"{bead_title}", beadTitle,
	).Replace(restartPaneBeadPromptTemplate)

	if strings.Contains(prompt, "{bead_id}") {
		t.Error("prompt still contains {bead_id} placeholder after expansion")
	}
	if strings.Contains(prompt, "{bead_title}") {
		t.Error("prompt still contains {bead_title} placeholder after expansion")
	}
	if !strings.Contains(prompt, beadID) {
		t.Errorf("prompt should contain bead ID %q", beadID)
	}
	if !strings.Contains(prompt, beadTitle) {
		t.Errorf("prompt should contain bead title %q", beadTitle)
	}
	// The bead_id should appear multiple times (in work-on and br show)
	if strings.Count(prompt, beadID) < 2 {
		t.Errorf("bead ID should appear at least twice in prompt (work-on + br show), got %d", strings.Count(prompt, beadID))
	}
}

func TestValidateRestartBeadTargetsRequiresOneAgentPane(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		targets []tmux.Pane
		want    string
	}{
		{name: "none", targets: nil, want: "exactly one"},
		{name: "multiple", targets: []tmux.Pane{{ID: "%1", Type: tmux.AgentCodex}, {ID: "%2", Type: tmux.AgentClaude}}, want: "exactly one"},
		{name: "user", targets: []tmux.Pane{{ID: "%1", Type: tmux.AgentUser}}, want: "not an agent pane"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := validateRestartBeadTargets(test.targets)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateRestartBeadTargets() error = %v, want containing %q", err, test.want)
			}
		})
	}
	if err := validateRestartBeadTargets([]tmux.Pane{{ID: "%7", Index: 2, Type: tmux.AgentCodex}}); err != nil {
		t.Fatalf("validateRestartBeadTargets(valid) error = %v", err)
	}
}

func TestPreflightRestartBeadOrdersPolicyPlanAndLiveEligibilityBeforeMutationPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const (
		session = "restart-preflight"
		beadID  = "ntm-restart-1"
	)
	pane := tmux.Pane{ID: "%7", Index: 2, WindowIndex: 0, Title: session + "__cod_1", Type: tmux.AgentCodex}
	var calls []string
	deps := RestartPaneDependencies{
		LoadAssignmentPolicy: func(projectDir, configPath string, require bool) (*config.Config, error) {
			calls = append(calls, "policy:"+projectDir+":"+configPath)
			if projectDir != "/authoritative/project" || configPath != "/selected/config.toml" || !require {
				t.Fatalf("policy scope = %q %q %t", projectDir, configPath, require)
			}
			return config.Default(), nil
		},
		FetchActionable: func(_ context.Context, projectDir string, limit int) ([]bv.TriageRecommendation, error) {
			calls = append(calls, "plan:"+projectDir)
			if limit != 0 {
				t.Fatalf("actionable limit = %d, want uncapped", limit)
			}
			return []bv.TriageRecommendation{{ID: beadID, Title: "Restart safely", Status: "open", Priority: 1}}, nil
		},
		AssignmentLedgerExists: func(got string) (bool, error) {
			calls = append(calls, "ledger-probe:"+got)
			return false, nil
		},
		FetchBeadDetails: func(_ context.Context, projectDir, got string) (*bv.BeadAssignmentDetails, error) {
			calls = append(calls, "live:"+projectDir+":"+got)
			return &bv.BeadAssignmentDetails{ID: beadID, Title: "Restart safely", Status: "open", Priority: 1}, nil
		},
		LoadStore: func(got string) (*assignment.AssignmentStore, error) {
			calls = append(calls, "store:"+got)
			return assignment.NewStore(got), nil
		},
		NewIdempotencyKey: func() (string, error) {
			calls = append(calls, "key")
			return "restart-preflight-key", nil
		},
		ListPanes: func(_ context.Context, got string) ([]tmux.Pane, error) {
			calls = append(calls, "pane-preflight:"+got)
			return []tmux.Pane{pane}, nil
		},
	}
	preflight, err := preflightRestartBead(t.Context(), RestartPaneOptions{
		Session: session, Bead: beadID, ProjectDir: "/authoritative/project",
		ConfigPath: "/selected/config.toml", RequireConfig: true,
	}, pane, restartPaneDeps(&deps))
	if err != nil {
		t.Fatalf("preflightRestartBead() error = %v", err)
	}
	wantCalls := []string{
		"policy:/authoritative/project:/selected/config.toml",
		"plan:/authoritative/project",
		"live:/authoritative/project:" + beadID,
		"ledger-probe:" + session,
		"pane-preflight:" + session,
		"store:" + session,
		"key",
	}
	if fmt.Sprint(calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("preflight call order = %v, want %v", calls, wantCalls)
	}
	if preflight.Request.BeadID != beadID || preflight.Request.Target != "%7" || preflight.Request.OccupancyKey != "%7" ||
		preflight.Request.Pane != 2 || preflight.Request.AgentType != "codex" ||
		preflight.Request.AgentName != session+"-pane-7" || preflight.Request.Actor != session+"-pane-7" ||
		preflight.Request.IdempotencyKey != "restart-preflight-key" || preflight.Coordinator == nil || preflight.Store == nil {
		t.Fatalf("atomic restart request = %+v preflight=%+v", preflight.Request, preflight)
	}
	if !strings.Contains(preflight.Prompt, beadID) || !strings.Contains(preflight.Prompt, "Restart safely") {
		t.Fatalf("restart prompt = %q", preflight.Prompt)
	}
}

// The public robot envelope must make the same dispatch-policy decision for
// preview and execution. A valid actual request reaches a deliberately refused
// respawn boundary; no real pane or assignment is mutated by this fixture.
func TestPrintRestartPaneBeadPreflightParity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("recording tmux executable requires a POSIX shell")
	}
	secret := "gh" + "p_" + strings.Repeat("q", 40)
	for _, test := range []struct {
		name    string
		title   string
		prompt  string
		blocked bool
	}{
		{name: "allowed", title: "Restart safely", prompt: "Continue the assigned work"},
		{name: "blocked title", title: "Restart token=" + secret, blocked: true},
		{name: "blocked prompt", title: "Restart safely", prompt: "Continue token=" + secret, blocked: true},
	} {
		for _, ledgerExists := range []bool{false, true} {
			for _, dryRun := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/ledger=%t/dry-run=%t", test.name, ledgerExists, dryRun), func(t *testing.T) {
					root := t.TempDir()
					t.Setenv("HOME", root)
					t.Setenv("NTM_RESTART_BEAD_PREFLIGHT_ROOT", root)
					binary := filepath.Join(root, "tmux")
					const script = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$NTM_RESTART_BEAD_PREFLIGHT_ROOT/calls"
case "$1" in
  has-session) ;;
  display-message)
    case "$*" in
      *@ntm_agent_type*) printf '[codex]\n' ;;
      *pane_pid*) printf '2000000001\n' ;;
      *) exit 74 ;;
    esac
    ;;
  if-shell)
    case "${6:-}" in
      *respawn-pane*) : > "$NTM_RESTART_BEAD_PREFLIGHT_ROOT/mutation-boundary"; exit 71 ;;
      *) exit 75 ;;
    esac
    ;;
  *) exit 76 ;;
esac
`
					if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
						t.Fatal(err)
					}
					t.Setenv("NTM_TMUX_BINARY", binary)
					originalClient := tmux.DefaultClient
					tmux.DefaultClient = tmux.NewClient("")
					t.Cleanup(func() { tmux.DefaultClient = originalClient })
					const session, beadID = "restart-policy", "ntm-restart-policy"
					pane := tmux.Pane{ID: "%7", Index: 2, PID: 2000000001, Title: session + "__cod_1", Type: tmux.AgentCodex, Command: "bash"}
					policy := config.Default()
					policy.Redaction.Mode = "block"
					store := assignment.NewStore(session)
					var storeCalls, readOnlyStoreCalls, keyCalls, claimCalls, deliveryCalls int
					deps := RestartPaneDependencies{
						LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) { return policy, nil },
						FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
							return []bv.TriageRecommendation{{ID: beadID, Title: test.title, Status: "open"}}, nil
						},
						FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
							return &bv.BeadAssignmentDetails{ID: beadID, Title: test.title, Status: "open"}, nil
						},
						AssignmentLedgerExists: func(string) (bool, error) { return ledgerExists, nil },
						LoadStore: func(string) (*assignment.AssignmentStore, error) {
							storeCalls++
							return store, nil
						},
						LoadStoreReadOnly: func(string) (*assignment.AssignmentStore, error) {
							readOnlyStoreCalls++
							return store, nil
						},
						NewIdempotencyKey: func() (string, error) { keyCalls++; return "restart-policy-key", nil },
						ClaimBead: func(context.Context, string, string, string) (bv.BeadClaimResult, error) {
							claimCalls++
							return bv.BeadClaimResult{}, errors.New("unexpected claim")
						},
						DispatchDeliverer: dispatchsvc.DelivererFunc(func(context.Context, dispatchsvc.Delivery) error {
							deliveryCalls++
							return errors.New("unexpected delivery")
						}),
						ListPanes:      func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
						LoadManifest:   func(string) (*resilience.SpawnManifest, error) { return nil, os.ErrNotExist },
						ReadLaunchSpec: func(context.Context, string) (*tmux.AgentLaunchSpec, error) { return nil, nil },
					}
					encoded, terminalErr := captureStdout(t, func() error {
						return PrintRestartPaneContext(t.Context(), RestartPaneOptions{
							Session: session, Panes: []string{pane.ID}, Bead: beadID, Prompt: test.prompt,
							ProjectDir: root, DryRun: dryRun, Config: policy, Deps: &deps,
						})
					})
					var out RestartPaneOutput
					if err := json.Unmarshal([]byte(encoded), &out); err != nil {
						t.Fatalf("restart did not emit a valid robot envelope: %v", err)
					}
					calls, err := os.ReadFile(filepath.Join(root, "calls"))
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(encoded+fmt.Sprint(terminalErr)+string(calls), secret) {
						t.Fatal("blocked assignment content leaked into robot output, diagnostics, or tmux arguments")
					}
					_, boundaryErr := os.Stat(filepath.Join(root, "mutation-boundary"))
					if boundaryErr != nil && !errors.Is(boundaryErr, os.ErrNotExist) {
						t.Fatal(boundaryErr)
					}
					if test.blocked {
						if out.Success || terminalErr == nil || out.ErrorCode != ErrCodeInvalidFlag || !strings.Contains(out.Error, "redaction") {
							t.Fatalf("blocked assignment was not refused by dispatch preflight: success=%t code=%q error=%q", out.Success, out.ErrorCode, out.Error)
						}
						if len(out.WouldAffect) != 0 || !errors.Is(boundaryErr, os.ErrNotExist) {
							t.Fatal("blocked assignment advertised recovery or reached respawn")
						}
					} else if dryRun {
						if !out.Success || terminalErr != nil || !slices.Equal(out.WouldAffect, []string{"2"}) || !errors.Is(boundaryErr, os.ErrNotExist) {
							t.Fatalf("allowed preview did not succeed without mutation: success=%t code=%q error=%q", out.Success, out.ErrorCode, out.Error)
						}
					} else if boundaryErr != nil || out.Success || terminalErr == nil {
						t.Fatal("allowed actual restart did not reach the deliberately refused respawn boundary")
					}
					if out.DryRun != dryRun || len(out.Restarted) != 0 || out.PromptSent || claimCalls != 0 || deliveryCalls != 0 {
						t.Fatal("preflight changed a pane, claimed work, or delivered a prompt")
					}
					wantStore, wantReadOnly, wantKey := 0, 0, 0
					if dryRun && ledgerExists {
						wantReadOnly = 1
					}
					if !dryRun && (ledgerExists || !test.blocked) {
						wantStore = 1
					}
					if !dryRun && !test.blocked {
						wantKey = 1
					}
					if storeCalls != wantStore || readOnlyStoreCalls != wantReadOnly || keyCalls != wantKey {
						t.Fatalf("assignment side effects: store=%d read-only=%d key=%d, want %d/%d/%d", storeCalls, readOnlyStoreCalls, keyCalls, wantStore, wantReadOnly, wantKey)
					}
				})
			}
		}
	}
}

func TestPreflightRestartBeadPolicyAndPlanFailuresDoNotReachMutationPorts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const beadID = "ntm-restart-fail"
	pane := tmux.Pane{ID: "%3", Index: 1, Type: tmux.AgentCodex, Title: "restart__cod_1"}
	tests := []struct {
		name       string
		policyErr  error
		plan       []bv.TriageRecommendation
		planErr    error
		want       string
		wantLedger int
		wantLive   int
	}{
		{name: "policy unavailable", policyErr: errors.New("invalid selected config"), want: "policy"},
		{name: "plan unavailable", planErr: bv.ErrActionablePlanUnverified, want: "plan"},
		{name: "bead absent from verified plan", plan: []bv.TriageRecommendation{{ID: "other", Status: "open"}}, want: "absent", wantLive: 1},
		{name: "plan status changed", plan: []bv.TriageRecommendation{{ID: beadID, Status: "closed"}}, want: "status", wantLive: 1},
		{name: "plan gained blocker", plan: []bv.TriageRecommendation{{ID: beadID, Status: "open", BlockedBy: []string{"dep"}}}, want: "blocked", wantLive: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var policyCalls, planCalls, ledgerCalls, liveCalls, storeCalls, keyCalls, paneCalls int
			expectedPlanCalls := 1
			if test.policyErr != nil {
				expectedPlanCalls = 0
			}
			deps := restartPaneDeps(&RestartPaneDependencies{
				LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) {
					policyCalls++
					return config.Default(), test.policyErr
				},
				FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
					planCalls++
					return test.plan, test.planErr
				},
				AssignmentLedgerExists: func(string) (bool, error) {
					ledgerCalls++
					return false, nil
				},
				FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
					liveCalls++
					return &bv.BeadAssignmentDetails{ID: beadID, Title: "Failure isolation", Status: "open"}, nil
				},
				LoadStore: func(session string) (*assignment.AssignmentStore, error) {
					storeCalls++
					return assignment.NewStore(session), nil
				},
				NewIdempotencyKey: func() (string, error) { keyCalls++; return "must-not-generate", nil },
				ListPanes: func(context.Context, string) ([]tmux.Pane, error) {
					paneCalls++
					return []tmux.Pane{pane}, nil
				},
			})
			preflight, err := preflightRestartBead(t.Context(), RestartPaneOptions{
				Session: "restart", Bead: beadID, ProjectDir: "/authoritative/project",
			}, pane, deps)
			if preflight != nil || err == nil || !strings.Contains(strings.ToLower(err.Error()), test.want) {
				t.Fatalf("preflight=%+v error=%v, want failure containing %q", preflight, err, test.want)
			}
			if policyCalls != 1 || planCalls != expectedPlanCalls ||
				ledgerCalls != test.wantLedger || liveCalls != test.wantLive || storeCalls != 0 || keyCalls != 0 || paneCalls != 0 {
				t.Fatalf("calls policy=%d plan=%d ledger=%d live=%d store=%d key=%d pane=%d", policyCalls, planCalls, ledgerCalls, liveCalls, storeCalls, keyCalls, paneCalls)
			}
		})
	}
}

func TestPreflightRestartBeadDryRunValidatesDurableLedgerConflicts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const (
		session = "restart-dry-run-ledger"
		beadID  = "ntm-restart-dry-run"
		title   = "Preview restart safely"
	)
	pane := tmux.Pane{ID: "%7", Index: 2, WindowIndex: 0, Title: session + "__cod_1", Type: tmux.AgentCodex}
	completionDetectedAt := time.Now().UTC()

	tests := []struct {
		name string
		seed func(*assignment.AssignmentStore)
		want string
	}{
		{
			name: "occupied target",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments["ntm-other-work"] = &assignment.Assignment{
					BeadID: "ntm-other-work", Status: assignment.StatusAssigned,
					DispatchTarget: pane.ID, OccupancyKey: pane.ID,
				}
			},
			want: "already occupied",
		},
		{
			name: "conflicting active intent",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusAssigned, Pane: pane.Index + 1,
					AgentType: "codex", AgentName: "different-agent", IdempotencyKey: "different-intent",
					DispatchTarget: "%8", OccupancyKey: "%8", IntentSHA256: assignment.PromptSHA256("different prompt"),
				}
			},
			want: "different active assignment intent",
		},
		{
			name: "pending completion event",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, PendingCompletionEventID: "completion-event-1",
					CompletionDetectedAt: &completionDetectedAt,
				}
			},
			want: "unacknowledged completion event",
		},
		{
			name: "reserved state without required flag",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, ReservationState: assignment.ReservationReserved,
				}
			},
			want: "reservation receipts",
		},
		{
			name: "reserving state without required flag",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, ReservationState: assignment.ReservationReserving,
				}
			},
			want: "reservation receipts",
		},
		{
			name: "unknown reservation state without required flag",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, ReservationState: assignment.ReservationUnknown,
				}
			},
			want: "reservation receipts",
		},
		{
			name: "reservation IDs without required flag",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, ReservationIDs: []int{41},
				}
			},
			want: "reservation receipts",
		},
		{
			name: "reserved paths without required flag",
			seed: func(store *assignment.AssignmentStore) {
				store.Assignments[beadID] = &assignment.Assignment{
					BeadID: beadID, Status: assignment.StatusCompleted, ReservedPaths: []string{"internal/robot/**"},
				}
			},
			want: "reservation receipts",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := assignment.NewStore(session)
			test.seed(store)
			var ledgerCalls, storeCalls, keyCalls, paneCalls int
			deps := restartPaneDeps(&RestartPaneDependencies{
				LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) {
					return config.Default(), nil
				},
				FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
					return []bv.TriageRecommendation{{ID: beadID, Title: title, Status: "open", Priority: 1}}, nil
				},
				FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
					return &bv.BeadAssignmentDetails{ID: beadID, Title: title, Status: "open", Priority: 1}, nil
				},
				AssignmentLedgerExists: func(got string) (bool, error) {
					ledgerCalls++
					if got != session {
						t.Fatalf("ledger session = %q, want %q", got, session)
					}
					return true, nil
				},
				LoadStore: func(string) (*assignment.AssignmentStore, error) {
					t.Fatal("dry-run used mutating assignment store loader")
					return nil, nil
				},
				LoadStoreReadOnly: func(got string) (*assignment.AssignmentStore, error) {
					storeCalls++
					if got != session {
						t.Fatalf("store session = %q, want %q", got, session)
					}
					return store, nil
				},
				NewIdempotencyKey: func() (string, error) {
					keyCalls++
					return "must-not-generate", nil
				},
				ListPanes: func(context.Context, string) ([]tmux.Pane, error) {
					paneCalls++
					return []tmux.Pane{pane}, nil
				},
				// The occupant's work is still open, so the pane stays held.
				GetBeadStatus: func(_ context.Context, _, id string) (string, error) {
					if id != "ntm-other-work" {
						t.Fatalf("tracker status read for %q, want only the occupant", id)
					}
					return "in_progress", nil
				},
			})

			preflight, err := preflightRestartBead(t.Context(), RestartPaneOptions{
				Session: session, Bead: beadID, ProjectDir: "/authoritative/project", DryRun: true,
			}, pane, deps)
			if preflight != nil || err == nil || !strings.Contains(strings.ToLower(err.Error()), test.want) {
				t.Fatalf("preflight=%+v error=%v, want durable conflict containing %q", preflight, err, test.want)
			}
			if ledgerCalls != 1 || storeCalls != 1 || keyCalls != 0 || paneCalls != 0 {
				t.Fatalf("calls ledger=%d store=%d key=%d panes=%d, want 1/1/0/0", ledgerCalls, storeCalls, keyCalls, paneCalls)
			}
		})
	}
}

func TestPreflightRestartBeadDryRunHonorsCancellationAfterReadOnlyLedgerLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const (
		session = "restart-dry-run-canceled"
		beadID  = "ntm-restart-canceled"
	)
	pane := tmux.Pane{ID: "%7", Index: 2, Type: tmux.AgentCodex}
	ctx, cancel := context.WithCancel(t.Context())
	store := assignment.NewStore(session)
	deps := restartPaneDeps(&RestartPaneDependencies{
		LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) { return config.Default(), nil },
		FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
			return []bv.TriageRecommendation{{ID: beadID, Title: "Canceled preview", Status: "open"}}, nil
		},
		FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: beadID, Title: "Canceled preview", Status: "open"}, nil
		},
		AssignmentLedgerExists: func(string) (bool, error) { return true, nil },
		LoadStoreReadOnly: func(string) (*assignment.AssignmentStore, error) {
			cancel()
			return store, nil
		},
		NewIdempotencyKey: func() (string, error) {
			t.Fatal("canceled dry-run generated assignment identity")
			return "", nil
		},
	})

	preflight, err := preflightRestartBead(ctx, RestartPaneOptions{
		Session: session, Bead: beadID, ProjectDir: "/authoritative/project", DryRun: true,
	}, pane, deps)
	if preflight != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled dry-run preflight=%+v error=%v, want context.Canceled", preflight, err)
	}
}

func TestRestartMatchingAssignmentRejectsReservationEvidenceWithoutRequiredFlag(t *testing.T) {
	t.Parallel()
	const prompt = "resume reserved work"
	base := assignment.Assignment{
		BeadID: "ntm-reserved-replay", Pane: 2, AgentType: "codex", AgentName: "restart-pane-7",
		DispatchTarget: "%7", OccupancyKey: "%7", IntentSHA256: assignment.PromptSHA256(prompt),
		IdempotencyKey: "restart-reserved-key",
	}
	if got := restartMatchingAssignment(&base, "%7", 2, "codex", "restart-pane-7", prompt); got == nil {
		t.Fatal("matching assignment without reservation evidence was rejected")
	}
	releasedRequired := base
	releasedRequired.ReservationRequired = true
	releasedRequired.ReservationState = assignment.ReservationReleased
	if got := restartMatchingAssignment(&releasedRequired, "%7", 2, "codex", "restart-pane-7", prompt); got == nil {
		t.Fatal("matching released assignment with sticky reservation policy was rejected")
	}
	tests := []struct {
		name string
		edit func(*assignment.Assignment)
	}{
		{name: "reserving state", edit: func(current *assignment.Assignment) { current.ReservationState = assignment.ReservationReserving }},
		{name: "reserved state", edit: func(current *assignment.Assignment) { current.ReservationState = assignment.ReservationReserved }},
		{name: "reserved error", edit: func(current *assignment.Assignment) {
			current.ReservationState = assignment.ReservationReserved
			current.ReservationCompleted = true
			current.ReservationError = "lease receipt is ambiguous"
		}},
		{name: "unknown state", edit: func(current *assignment.Assignment) { current.ReservationState = assignment.ReservationUnknown }},
		{name: "reservation IDs", edit: func(current *assignment.Assignment) { current.ReservationIDs = []int{9} }},
		{name: "reserved paths", edit: func(current *assignment.Assignment) { current.ReservedPaths = []string{"internal/robot/**"} }},
		{name: "clear in progress", edit: func(current *assignment.Assignment) {
			current.ClearState = assignment.ClearStateReservationReleasing
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			current := base
			test.edit(&current)
			if got := restartMatchingAssignment(&current, "%7", 2, "codex", "restart-pane-7", prompt); got != nil {
				t.Fatalf("reservation-bearing assignment was accepted: %+v", got)
			}
		})
	}
}

func TestValidateRestartStorePreflightAcceptsReleasedRequiredTerminalAssignment(t *testing.T) {
	t.Parallel()
	store := assignment.NewStore("restart-released-terminal")
	store.Assignments["ntm-released"] = &assignment.Assignment{
		BeadID:              "ntm-released",
		Status:              assignment.StatusCompleted,
		ReservationRequired: true,
		ReservationState:    assignment.ReservationReleased,
	}

	if err := validateRestartStorePreflight(store, "ntm-released", "%7", nil); err != nil {
		t.Fatalf("released required terminal assignment was rejected: %v", err)
	}
}

// GitHub #385: an earlier --restart-bead assignment stays active in the
// ledger after its agent closes the bead with `br close`, so the next
// --restart-bead on the same pane was refused as "already occupied" until an
// operator ran `ntm assign --clear-pane`.
func TestPreflightRestartBeadRetiresOccupantWhoseBeadIsClosed(t *testing.T) {
	if !isIsolatedRobotTestChild() {
		t.Parallel()
	}
	const (
		session    = "restart-closed-occupant"
		oldBead    = "demo-old"
		newBead    = "demo-new"
		projectDir = "/demo/project"
	)
	pane := tmux.Pane{ID: "%7", Index: 2, WindowIndex: 0, Title: session + "__cod_1", Type: tmux.AgentCodex}
	actor := restartPaneAssignmentActor(session, pane.ID)
	// The row --restart-bead records for delivered work: claimed, sent, no
	// file reservations.
	occupant := func() *assignment.Assignment {
		return &assignment.Assignment{
			BeadID: oldBead, BeadTitle: "Finished task", Pane: pane.Index, AgentType: "codex", AgentName: actor,
			Status: assignment.StatusAssigned, AssignedAt: time.Now().UTC().Add(-time.Hour),
			IdempotencyKey: "old-restart-key", ClaimActor: actor, ClaimState: assignment.ClaimClaimed,
			DispatchState: assignment.DispatchSent, DispatchTarget: pane.ID, OccupancyKey: pane.ID,
		}
	}
	type harness struct {
		deps          RestartPaneDependencies
		statusReads   []string
		claimReleases []string
	}
	setup := func(t *testing.T, seeded *assignment.Assignment, trackerStatus string, trackerErr, releaseErr error) *harness {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		store := assignment.NewStore(session)
		store.Assignments[seeded.BeadID] = seeded
		if err := store.Save(); err != nil {
			t.Fatalf("seed assignment ledger: %v", err)
		}
		h := &harness{}
		h.deps = restartPaneDeps(&RestartPaneDependencies{
			LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) { return config.Default(), nil },
			FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
				return []bv.TriageRecommendation{{ID: newBead, Title: "Follow-up task", Status: "open", Priority: 1}}, nil
			},
			FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
				return &bv.BeadAssignmentDetails{ID: newBead, Title: "Follow-up task", Status: "open", Priority: 1}, nil
			},
			GetBeadStatus: func(_ context.Context, dir, id string) (string, error) {
				h.statusReads = append(h.statusReads, dir+":"+id)
				return trackerStatus, trackerErr
			},
			ReleaseBeadClaim: func(_ context.Context, dir, id, claimActor string) (bool, error) {
				h.claimReleases = append(h.claimReleases, dir+":"+id+":"+claimActor)
				return releaseErr == nil, releaseErr
			},
			NewIdempotencyKey: func() (string, error) { return "new-restart-key", nil },
			ListPanes:         func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
		})
		return h
	}
	preflight := func(h *harness, dryRun bool) (*restartBeadPreflight, error) {
		return preflightRestartBead(t.Context(), RestartPaneOptions{
			Session: session, Bead: newBead, ProjectDir: projectDir, DryRun: dryRun,
		}, pane, h.deps)
	}
	ledgerRow := func(t *testing.T) *assignment.Assignment {
		t.Helper()
		store, err := assignment.LoadStoreStrictReadOnly(session)
		if err != nil {
			t.Fatalf("reload assignment ledger: %v", err)
		}
		return store.Get(oldBead)
	}
	wantRelease := []string{projectDir + ":" + oldBead + ":" + actor}

	for _, test := range []struct {
		trackerStatus string
		want          assignment.AssignmentStatus
	}{
		{"closed", assignment.StatusCompleted},
		{"tombstone", assignment.StatusFailed},
	} {
		t.Run("live restart retires "+test.trackerStatus+" occupant", func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			h := setup(t, occupant(), test.trackerStatus, nil, nil)
			got, err := preflight(h, false)
			if err != nil || got == nil || got.Coordinator == nil {
				t.Fatalf("preflight = (%+v, %v), want an authorized restart", got, err)
			}
			row := ledgerRow(t)
			if row == nil || row.Status != test.want || row.ClearState != assignment.ClearStateNone || row.PendingTerminalStatus != "" {
				t.Fatalf("occupant after restart preflight = %+v, want %s with no pending clear", row, test.want)
			}
			// The atomic coordinator re-checks occupancy against the ledger
			// before claiming; the retired row must no longer hold the pane.
			if err := validateRestartStorePreflight(got.Store, newBead, pane.ID, nil); err != nil {
				t.Fatalf("retired occupant still holds the pane: %v", err)
			}
			if !slices.Equal(h.claimReleases, wantRelease) {
				t.Fatalf("claim releases = %v, want %v", h.claimReleases, wantRelease)
			}
			if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], oldBead) {
				t.Fatalf("warnings = %v, want one naming %s", got.Warnings, oldBead)
			}
		})
	}

	t.Run("closed bead owned by someone else preserves that claim", func(t *testing.T) {
		if runIsolatedRobotTest(t) {
			return
		}
		blocked := &bv.BeadClaimReleaseBlockedError{BeadID: oldBead, ExpectedActor: actor, CurrentActor: "Reviewer", Status: "closed"}
		h := setup(t, occupant(), "closed", nil, blocked)
		got, err := preflight(h, false)
		if err != nil || got == nil {
			t.Fatalf("closed foreign claim prevented local retirement: got=%+v err=%v", got, err)
		}
		if row := ledgerRow(t); row == nil || row.Status != assignment.StatusCompleted || row.ClearState != assignment.ClearStateNone {
			t.Fatalf("closed occupant not retired: %+v", row)
		}
		if !slices.Equal(h.claimReleases, wantRelease) {
			t.Fatalf("cleanup attempted another actor's claim: %v", h.claimReleases)
		}
	})

	for _, owner := range []string{"BlueLake", "OtherWorker/ntm-new-generation"} {
		t.Run("reopened claim blocks restart for "+owner, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			seeded := occupant()
			seeded.AgentName = "BlueLake"
			blocked := &bv.BeadClaimReleaseBlockedError{BeadID: oldBead, ExpectedActor: actor, CurrentActor: owner, Status: "in_progress"}
			h := setup(t, seeded, "closed", nil, blocked)
			for range 2 {
				got, err := preflight(h, false)
				if got != nil || err == nil || !strings.Contains(err.Error(), owner) {
					t.Fatalf("reopened live claim allowed a restart: got=%+v err=%v", got, err)
				}
				row := ledgerRow(t)
				if row == nil || row.Status != assignment.StatusAssigned || row.ClearState != assignment.ClearStateLeasesReleased || row.TerminalClaimReleased ||
					row.PendingTerminalStatus != assignment.StatusCompleted || !strings.Contains(row.ClearError, owner) {
					t.Fatalf("restart lost the blocked retirement: %+v", row)
				}
			}
			// An operator has removed the claim. The new process resumes the
			// same barrier; no actor substitution or new closure proof is needed.
			h.deps.ReleaseBeadClaim = func(_ context.Context, dir, id, claimActor string) (bool, error) {
				h.claimReleases = append(h.claimReleases, dir+":"+id+":"+claimActor)
				return false, nil
			}
			got, err := preflight(h, false)
			if err != nil || got == nil {
				t.Fatalf("resolved ownership did not unblock restart: got=%+v err=%v", got, err)
			}
			if row := ledgerRow(t); row == nil || row.Status != assignment.StatusCompleted || row.ClearState != assignment.ClearStateNone {
				t.Fatalf("resolved restart retained its cleanup barrier: %+v", row)
			}
			if len(h.claimReleases) != 3 {
				t.Fatalf("cleanup attempts=%v, want exactly three", h.claimReleases)
			}
			for _, release := range h.claimReleases {
				if release != wantRelease[0] {
					t.Fatalf("cleanup substituted another owner's authority: %v", h.claimReleases)
				}
			}
		})
	}

	t.Run("dry run reports a free pane without changing ledger or tracker", func(t *testing.T) {
		if runIsolatedRobotTest(t) {
			return
		}
		h := setup(t, occupant(), "closed", nil, nil)
		got, err := preflight(h, true)
		if err != nil || got == nil {
			t.Fatalf("dry-run preflight = (%+v, %v), want success", got, err)
		}
		if row := ledgerRow(t); row == nil || row.Status != assignment.StatusAssigned || row.ClearState != assignment.ClearStateNone {
			t.Fatalf("dry run changed the occupant: %+v", row)
		}
		if len(h.claimReleases) != 0 {
			t.Fatalf("dry run released claims: %v", h.claimReleases)
		}
		if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "will first record") {
			t.Fatalf("dry-run warnings = %v", got.Warnings)
		}
	})

	for _, test := range []struct {
		name          string
		trackerStatus string
		trackerErr    error
		want          string
	}{
		{name: "open work keeps the pane", trackerStatus: "in_progress", want: "already occupied by bead " + oldBead},
		{name: "unreadable tracker keeps the pane", trackerErr: errors.New("tracker unavailable"), want: "tracker unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			h := setup(t, occupant(), test.trackerStatus, test.trackerErr, nil)
			got, err := preflight(h, false)
			if got != nil || err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "already occupied") {
				t.Fatalf("preflight = (%+v, %v), want occupied error containing %q", got, err, test.want)
			}
			if row := ledgerRow(t); row == nil || row.Status != assignment.StatusAssigned || row.ClearState != assignment.ClearStateNone {
				t.Fatalf("refused restart changed the occupant: %+v", row)
			}
			if len(h.claimReleases) != 0 {
				t.Fatalf("refused restart released claims: %v", h.claimReleases)
			}
		})
	}

	for _, test := range []struct {
		name string
		edit func(*assignment.Assignment)
	}{
		{name: "dispatch outcome unknown", edit: func(a *assignment.Assignment) { a.DispatchState = assignment.DispatchSending }},
		{name: "claim still in progress", edit: func(a *assignment.Assignment) { a.Status = assignment.StatusClaimed }},
		{name: "file reservations held", edit: func(a *assignment.Assignment) {
			a.ReservationRequired, a.ReservationState, a.ReservationCompleted = true, assignment.ReservationReserved, true
			a.ReservationIDs, a.ReservedPaths = []int{41}, []string{"internal/robot/**"}
		}},
		{name: "clear in progress", edit: func(a *assignment.Assignment) { a.ClearState = assignment.ClearStateReservationReleasing }},
	} {
		t.Run("closed bead but "+test.name, func(t *testing.T) {
			if runIsolatedRobotTest(t) {
				return
			}
			seeded := occupant()
			test.edit(seeded)
			h := setup(t, seeded, "closed", nil, nil)
			got, err := preflight(h, false)
			if got != nil || err == nil || !strings.Contains(err.Error(), "already occupied by bead "+oldBead) {
				t.Fatalf("preflight = (%+v, %v), want occupied error", got, err)
			}
			if len(h.statusReads) != 0 || len(h.claimReleases) != 0 {
				t.Fatalf("unsafe occupant reached tracker: reads=%v releases=%v", h.statusReads, h.claimReleases)
			}
		})
	}

	t.Run("failed claim release is resumed by the next restart", func(t *testing.T) {
		if runIsolatedRobotTest(t) {
			return
		}
		h := setup(t, occupant(), "closed", nil, errors.New("beads locked"))
		if got, err := preflight(h, false); got != nil || err == nil || !strings.Contains(err.Error(), "beads locked") {
			t.Fatalf("preflight = (%+v, %v), want the claim-release error", got, err)
		}
		row := ledgerRow(t)
		if row == nil || row.Status != assignment.StatusAssigned || row.ClearState != assignment.ClearStateLeasesReleased ||
			row.PendingTerminalStatus != assignment.StatusCompleted {
			t.Fatalf("occupant after failed claim release = %+v, want a durable completion barrier", row)
		}

		h.deps.GetBeadStatus = func(context.Context, string, string) (string, error) {
			t.Fatal("resuming a recorded barrier re-read the tracker")
			return "", nil
		}
		h.deps.ReleaseBeadClaim = func(_ context.Context, dir, id, claimActor string) (bool, error) {
			h.claimReleases = append(h.claimReleases, dir+":"+id+":"+claimActor)
			return true, nil
		}
		got, err := preflight(h, false)
		if err != nil || got == nil {
			t.Fatalf("resumed preflight = (%+v, %v), want success", got, err)
		}
		if row := ledgerRow(t); row == nil || row.Status != assignment.StatusCompleted || row.ClearState != assignment.ClearStateNone {
			t.Fatalf("occupant after resumed retirement = %+v, want completed", row)
		}
		if len(h.claimReleases) != 2 || h.claimReleases[1] != wantRelease[0] {
			t.Fatalf("claim releases = %v, want a retry of %v", h.claimReleases, wantRelease)
		}
	})
}

func TestRestartAssignmentEligibilityPortRechecksAuthoritativeLiveState(t *testing.T) {
	t.Parallel()
	const (
		projectDir = "/authoritative/project"
		beadID     = "ntm-final-live-check"
	)
	var fetchCalls int
	port := newRestartAssignmentEligibilityPort(projectDir, nil, nil, func(_ context.Context, gotProject, gotBead string) (*bv.BeadAssignmentDetails, error) {
		fetchCalls++
		if gotProject != projectDir || gotBead != beadID {
			t.Fatalf("final live scope = %q %q", gotProject, gotBead)
		}
		return &bv.BeadAssignmentDetails{
			ID: beadID, Title: "Final check", Status: "open", Labels: []string{"operator-gated"},
		}, nil
	})
	err := port.AuthorizeAssignment(t.Context(), assignment.AssignmentEligibilityAuthorizationRequest{
		BeadID: beadID, ClaimActor: "restart-pane/ntm-key", AllowUnassignedOpen: true,
	})
	if !errors.Is(err, assignment.ErrClaimIneligible) || fetchCalls != 1 {
		t.Fatalf("AuthorizeAssignment() error = %v calls=%d, want ErrClaimIneligible after one exact read", err, fetchCalls)
	}
}

// ntm#415: `--robot-restart-pane --restart-bead` must not hand a labelled bead to a
// restarted pane whose agent type the labels do not allow.
func TestRestartAssignmentEligibilityPortEnforcesLabelAgentTypes(t *testing.T) {
	t.Parallel()
	routing := assignment.NewLabelAgentTypes(map[string][]string{"fam:neon": {"agy"}})
	port := newRestartAssignmentEligibilityPort("/project", nil, routing, func(_ context.Context, _ string, beadID string) (*bv.BeadAssignmentDetails, error) {
		return &bv.BeadAssignmentDetails{ID: beadID, Title: "Routed", Status: "open", Labels: []string{"fam:neon"}}, nil
	})
	request := assignment.AssignmentEligibilityAuthorizationRequest{
		BeadID: "ntm-routed", ClaimActor: "restart-pane/ntm-key", AgentType: "cod", AllowUnassignedOpen: true,
	}
	if err := port.AuthorizeAssignment(t.Context(), request); !errors.Is(err, assignment.ErrClaimIneligible) || !strings.Contains(err.Error(), "label fam:neon requires agent type agy") {
		t.Fatalf("misrouted restart error = %v, want routing refusal", err)
	}
	request.AgentType = "antigravity"
	if err := port.AuthorizeAssignment(t.Context(), request); err != nil {
		t.Fatalf("allowed restart agent type refused: %v", err)
	}
}

func TestPreflightRestartBeadRecognizesExactDurableReplayWithoutNewIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const (
		session = "restart-replay"
		beadID  = "ntm-replay"
		title   = "Replay safely"
	)
	pane := tmux.Pane{ID: "%9", Index: 1, Type: tmux.AgentCodex, Title: session + "__cod_1"}
	prompt := buildRestartBeadPrompt(beadID, title)
	actorBase := restartPaneAssignmentActor(session, pane.ID)
	existing := &assignment.Assignment{
		BeadID: beadID, BeadTitle: title, Pane: pane.Index, AgentType: "codex", AgentName: actorBase,
		Status: assignment.StatusAssigned, IdempotencyKey: "durable-restart-key", ClaimActor: actorBase + "/ntm-durable-rest",
		ClaimState: assignment.ClaimClaimed, ClaimStatus: "in_progress", DispatchState: assignment.DispatchSent,
		DispatchTarget: pane.ID, OccupancyKey: pane.ID, IntentSHA256: assignment.PromptSHA256(prompt),
		PromptSHA256: assignment.PromptSHA256(prompt), PromptSent: prompt, DispatchReceiptID: "%9/tmux/durable-restart-key",
	}
	store := assignment.NewStore(session)
	store.Assignments[beadID] = existing
	newKeyCalls := 0
	deps := restartPaneDeps(&RestartPaneDependencies{
		LoadAssignmentPolicy: func(string, string, bool) (*config.Config, error) { return config.Default(), nil },
		FetchActionable: func(context.Context, string, int) ([]bv.TriageRecommendation, error) {
			return []bv.TriageRecommendation{}, nil
		},
		AssignmentLedgerExists: func(string) (bool, error) { return true, nil },
		LoadStore:              func(string) (*assignment.AssignmentStore, error) { return store, nil },
		FetchBeadDetails: func(context.Context, string, string) (*bv.BeadAssignmentDetails, error) {
			return &bv.BeadAssignmentDetails{ID: beadID, Title: title, Status: "in_progress", Assignee: existing.ClaimActor}, nil
		},
		NewIdempotencyKey: func() (string, error) { newKeyCalls++; return "wrong-new-key", nil },
		ListPanes:         func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil },
	})
	preflight, err := preflightRestartBead(t.Context(), RestartPaneOptions{
		Session: session, Bead: beadID, ProjectDir: "/authoritative/project",
	}, pane, deps)
	if err != nil {
		t.Fatalf("preflightRestartBead(replay) error = %v", err)
	}
	if preflight.Recovery == nil || preflight.Request.IdempotencyKey != existing.IdempotencyKey || newKeyCalls != 0 {
		t.Fatalf("replay preflight=%+v newKeyCalls=%d", preflight, newKeyCalls)
	}
	output := &RestartPaneOutput{}
	applyRestartAssignmentReplay(output, preflight.Recovery)
	if !output.PromptSent || !output.AssignmentReplayed || output.ClaimActor != existing.ClaimActor ||
		output.IdempotencyKey != existing.IdempotencyKey || output.DispatchReceiptID != existing.DispatchReceiptID {
		t.Fatalf("replay output = %+v", output)
	}
}

func TestRestartPaneOptionsPromptOverridesBead(t *testing.T) {
	t.Parallel()
	// When both Bead and Prompt are set, Prompt should take precedence.
	// This tests the logic flow: promptToSend defaults to Prompt, falling back to beadPrompt.
	opts := RestartPaneOptions{
		Session: "test-session",
		Bead:    "bd-xyz",
		Prompt:  "Custom prompt override",
	}

	// Simulate the priority logic from GetRestartPane
	promptToSend := opts.Prompt
	beadPrompt := "generated from bead"
	if promptToSend == "" && beadPrompt != "" {
		promptToSend = beadPrompt
	}

	if promptToSend != "Custom prompt override" {
		t.Errorf("explicit --prompt should override bead template, got %q", promptToSend)
	}
}

func TestRestartPaneOptionsBeadPromptFallback(t *testing.T) {
	t.Parallel()
	// When only Bead is set (no Prompt), beadPrompt should be used
	opts := RestartPaneOptions{
		Session: "test-session",
		Bead:    "bd-xyz",
	}

	promptToSend := opts.Prompt
	beadPrompt := "generated from bead"
	if promptToSend == "" && beadPrompt != "" {
		promptToSend = beadPrompt
	}

	if promptToSend != "generated from bead" {
		t.Errorf("bead template should be used when no explicit prompt, got %q", promptToSend)
	}
}

func TestRestartPaneOutputBeadFields(t *testing.T) {
	t.Parallel()
	// Verify the output struct carries bead assignment info
	output := RestartPaneOutput{
		BeadAssigned: "bd-abc12",
		PromptSent:   true,
	}

	if output.BeadAssigned != "bd-abc12" {
		t.Errorf("BeadAssigned = %q, want %q", output.BeadAssigned, "bd-abc12")
	}
	if !output.PromptSent {
		t.Error("PromptSent should be true")
	}
}

func TestRestartPaneOutputPromptError(t *testing.T) {
	t.Parallel()
	output := RestartPaneOutput{
		BeadAssigned: "bd-abc12",
		PromptSent:   false,
		PromptError:  "pane 1: connection refused",
	}

	if output.PromptSent {
		t.Error("PromptSent should be false when there's an error")
	}
	if output.PromptError == "" {
		t.Error("PromptError should be set when prompt sending fails")
	}
}

func TestSetRestartPanePromptFailureMarksTopLevelResponseFailed(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{RobotResponse: NewRobotResponse(true), Restarted: []string{"1"}}

	setRestartPanePromptFailure(output, []string{"pane 1: send-keys failed"})

	if output.Success {
		t.Fatal("prompt delivery failure must set success=false")
	}
	if output.ErrorCode != ErrCodePromptSendFailed {
		t.Fatalf("ErrorCode = %q, want %q", output.ErrorCode, ErrCodePromptSendFailed)
	}
	if output.PromptSent || output.PromptError != "pane 1: send-keys failed" {
		t.Fatalf("prompt outcome = sent:%t error:%q", output.PromptSent, output.PromptError)
	}
	if !strings.Contains(output.Error, "did not receive") || output.Hint == "" {
		t.Fatalf("failure envelope lost error or hint: %+v", output.RobotResponse)
	}
}

func TestSetRestartPanePromptFailureIgnoresEmptyErrors(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{RobotResponse: NewRobotResponse(true), PromptSent: true}

	setRestartPanePromptFailure(output, nil)

	if !output.Success || !output.PromptSent || output.ErrorCode != "" {
		t.Fatalf("empty errors changed response: %+v", output)
	}
}

func TestRestartPaneDryRunShowsBead(t *testing.T) {
	t.Parallel()
	// In dry-run mode, BeadAssigned should still be populated
	output := RestartPaneOutput{
		DryRun:       true,
		WouldAffect:  []string{"1", "2"},
		BeadAssigned: "bd-abc12",
	}

	if output.BeadAssigned == "" {
		t.Error("BeadAssigned should be set even in dry-run mode")
	}
	if !output.DryRun {
		t.Error("DryRun should be true")
	}
}

func TestRestartPaneAgentTypePrefersParsedPaneType(t *testing.T) {
	t.Parallel()

	pane := tmux.Pane{
		Title:   "custom title",
		Type:    tmux.AgentCodex,
		Command: "codex --model o3",
	}

	if got := restartPaneAgentType(pane); got != "codex" {
		t.Fatalf("restartPaneAgentType() = %q, want %q", got, "codex")
	}
}

func TestSelectRestartPaneTargetsUsesParsedPaneTypeForFilters(t *testing.T) {
	t.Parallel()

	panes := []tmux.Pane{
		{ID: "%0", Index: 0, Title: "shell", Type: tmux.AgentUser, Command: "zsh"},
		{ID: "%1", Index: 1, Title: "notes", Type: tmux.AgentClaude, Command: "claude"},
		{ID: "%2", Index: 2, Title: "build monitor", Type: tmux.AgentCodex, Command: "codex"},
	}

	targets := selectRestartPaneTargets(panes, nil, "codex", false)
	if len(targets) != 1 {
		t.Fatalf("selectRestartPaneTargets() returned %d panes, want 1", len(targets))
	}
	if targets[0].ID != "%2" {
		t.Fatalf("selectRestartPaneTargets() picked %s, want %%2", targets[0].ID)
	}
}

// GH#251 phase 2: grok supports automated relaunch, so grok-only and mixed
// batches pass the preflight and every pane (including grok) is respawned.
func TestRespawnRestartPaneTargetsAcceptsGrokBatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		targets []tmux.Pane
	}{
		{
			name:    "grok only",
			targets: []tmux.Pane{{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentGrok}},
		},
		{
			name: "mixed batch respawns grok alongside supported panes",
			targets: []tmux.Pane{
				{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentClaude},
				{ID: "%2", Index: 2, WindowIndex: 0, Type: tmux.AgentGrok},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var respawned []string
			output := &RestartPaneOutput{Restarted: []string{}, Failed: []RestartError{}}
			pid := 100
			info, err := respawnRestartPaneTargetsContext(
				t.Context(),
				tt.targets,
				false,
				output,
				func(_ context.Context, target string, _ bool) error {
					respawned = append(respawned, target)
					return nil
				},
				func(context.Context, string) (int, error) {
					// A fresh PID per observation so the respawn reads as a
					// genuine pane replacement.
					pid++
					return pid, nil
				},
			)
			if err != nil {
				t.Fatalf("respawnRestartPaneTargetsContext() error = %v, want nil (grok relaunch is supported)", err)
			}
			if len(respawned) != len(tt.targets) {
				t.Fatalf("respawn callback saw %v, want all %d panes including grok", respawned, len(tt.targets))
			}
			if len(output.Restarted) != len(tt.targets) || len(output.Failed) != 0 || len(info) != len(tt.targets) {
				t.Fatalf("batch results: info=%v output=%+v", info, output)
			}
		})
	}
}

func TestRespawnRestartPaneTargetsContextStopsAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	output := &RestartPaneOutput{Restarted: []string{}, Failed: []RestartError{}}
	targets := []tmux.Pane{
		{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentCodex},
		{ID: "%2", Index: 2, WindowIndex: 0, Type: tmux.AgentClaude},
		{ID: "%3", Index: 3, WindowIndex: 0, Type: tmux.AgentGemini},
	}
	var calls int
	info, err := respawnRestartPaneTargetsContext(
		ctx,
		targets,
		false,
		output,
		func(gotCtx context.Context, target string, kill bool) error {
			calls++
			if gotCtx != ctx || target != "%1" || !kill {
				t.Fatalf("first respawn call context=%v target=%q kill=%t", gotCtx, target, kill)
			}
			cancel()
			return nil
		},
		func(gotCtx context.Context, target string) (int, error) {
			if gotCtx != ctx || target != "%1" {
				t.Fatalf("pre-respawn PID observation context=%v target=%q", gotCtx, target)
			}
			return 100, nil
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("respawnRestartPaneTargetsContext() error = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("respawn callback calls = %d, want one before cancellation", calls)
	}
	if len(output.Restarted) != 1 || output.Restarted[0] != "1" || len(info) != 1 {
		t.Fatalf("partial restart details info=%v output=%+v", info, output)
	}
	if len(output.Failed) != 3 || output.Failed[0].Pane != "1" || output.Failed[1].Pane != "2" || output.Failed[2].Pane != "3" {
		t.Fatalf("canceled pending pane details = %+v", output.Failed)
	}
	for index, failure := range output.Failed {
		if !strings.Contains(failure.Reason, "canceled") {
			t.Fatalf("canceled pane failure %d=%+v", index, failure)
		}
	}
	if !strings.Contains(output.Failed[0].Reason, "post-respawn lifecycle") {
		t.Fatalf("mutated pane failure is not explicit about incomplete lifecycle: %+v", output.Failed[0])
	}
	for _, failure := range output.Failed[1:] {
		if !strings.Contains(failure.Reason, "respawn skipped") {
			t.Fatalf("unattempted pane failure is not explicit: %+v", failure)
		}
	}
}

func TestRespawnRestartPaneTargetsContextReportsMutationWhenCommandReturnsCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	output := &RestartPaneOutput{Restarted: []string{}, Failed: []RestartError{}}
	targets := []tmux.Pane{
		{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentCodex},
		{ID: "%2", Index: 2, WindowIndex: 0, Type: tmux.AgentClaude},
	}
	var pidCalls int
	info, err := respawnRestartPaneTargetsContext(
		ctx,
		targets,
		false,
		output,
		func(gotCtx context.Context, target string, kill bool) error {
			if gotCtx != ctx || target != "%1" || !kill {
				t.Fatalf("respawn context=%v target=%q kill=%t", gotCtx, target, kill)
			}
			cancel()
			return context.Canceled
		},
		func(gotCtx context.Context, target string) (int, error) {
			pidCalls++
			if target != "%1" {
				t.Fatalf("PID observation target=%q, want %%1", target)
			}
			switch pidCalls {
			case 1:
				if gotCtx != ctx {
					t.Fatalf("pre-respawn PID context=%v, want caller context", gotCtx)
				}
				return 100, nil
			case 2:
				if gotCtx.Err() != nil {
					t.Fatalf("post-cancellation PID context is canceled: %v", gotCtx.Err())
				}
				if _, ok := gotCtx.Deadline(); !ok {
					t.Fatal("post-cancellation PID context has no independent deadline")
				}
				return 200, nil
			default:
				t.Fatalf("unexpected PID observation call %d", pidCalls)
				return 0, nil
			}
		},
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("respawnRestartPaneTargetsContext() error=%v, want context.Canceled", err)
	}
	if pidCalls != 2 || !slices.Equal(output.Restarted, []string{"1"}) || len(info) != 1 {
		t.Fatalf("mutation evidence pidCalls=%d info=%v output=%+v", pidCalls, info, output)
	}
	if len(output.Failed) != 2 || output.Failed[0].Pane != "1" || output.Failed[1].Pane != "2" {
		t.Fatalf("canceled mutation failures=%+v, want mutated current plus skipped remaining", output.Failed)
	}
	if !strings.Contains(output.Failed[0].Reason, "100 to 200") ||
		!strings.Contains(output.Failed[0].Reason, "lifecycle is incomplete") {
		t.Fatalf("mutated pane failure does not preserve known actuation: %+v", output.Failed[0])
	}
	if !strings.Contains(output.Failed[1].Reason, "respawn skipped") {
		t.Fatalf("remaining pane failure does not report skipped actuation: %+v", output.Failed[1])
	}
	if output.PaneShellPIDs["1"].After != 0 {
		t.Fatal("a canceled respawn command must not authorize recovery from an arbitrary changed PID")
	}
}

func TestRespawnRestartPaneTargetsContextRetainsConfirmedReplacementAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	output := &RestartPaneOutput{}
	observations := 0
	info, err := respawnRestartPaneTargetsContext(ctx,
		[]tmux.Pane{{ID: "%1", Index: 1, PID: 100, Type: tmux.AgentCodex}}, false, output,
		func(gotCtx context.Context, target string, kill bool) error {
			if gotCtx != ctx || target != "%1" || !kill {
				t.Fatal("destructive respawn lost its caller context or physical target")
			}
			cancel()
			return nil // The guarded command acknowledged a successful respawn.
		},
		func(observeCtx context.Context, target string) (int, error) {
			observations++
			if target != "%1" {
				t.Fatal("PID observation changed its physical target")
			}
			switch observations {
			case 1:
				return 100, nil
			case 2:
				if observeCtx != ctx || observeCtx.Err() == nil {
					t.Fatal("test did not cancel after the successful respawn")
				}
				return 0, observeCtx.Err()
			case 3:
				if observeCtx.Err() != nil {
					t.Fatal("confirmed respawn evidence inherited caller cancellation")
				}
				if deadline, ok := observeCtx.Deadline(); !ok || time.Until(deadline) > restartPaneMutationObservationTimeout {
					t.Fatal("independent replacement observation is unbounded")
				}
				return 200, nil
			default:
				t.Fatalf("unexpected PID observation %d", observations)
				return 0, nil
			}
		},
	)
	if !errors.Is(err, context.Canceled) || observations != 3 || info["1"].ExpectedPID != 200 ||
		output.PaneShellPIDs["1"] != (RestartPanePIDs{Before: 100, After: 200}) {
		t.Fatalf("successful respawn lost its recoverable replacement evidence: observations=%d info=%+v output=%+v err=%v", observations, info, output, err)
	}
}

func TestRestartPaneRecoveryObservationsRetainTotalDeadline(t *testing.T) {
	t.Parallel()
	recoveryCtx, cancelRecovery := newRestartPaneRecoveryContext(t.Context())
	defer cancelRecovery()
	expiredCtx, cancelExpired := context.WithDeadline(recoveryCtx, time.Now().Add(-time.Millisecond))
	defer cancelExpired()
	observations := 0
	outcome := observeRestartPaneAgentAfterCancellation(expiredCtx,
		restartPromptTarget{Pane: "1", Target: "%1", ExpectedPID: 200},
		func(observeCtx context.Context, target string) (int, error) {
			observations++
			if !errors.Is(observeCtx.Err(), context.DeadlineExceeded) || target != "%1" {
				t.Fatalf("final observation escaped the recovery deadline: target=%s err=%v", target, observeCtx.Err())
			}
			return 0, observeCtx.Err()
		},
		func(context.Context, string, int, string, time.Duration) (bool, error) {
			t.Fatal("expired recovery started another readiness window")
			return false, nil
		},
		func(context.Context, string, int) (int, error) {
			t.Fatal("expired recovery started another process probe")
			return 0, nil
		},
	)
	if observations != 1 || outcome.Status != RestartAgentRelaunchUnknown || !errors.Is(outcome.ObservationError, context.DeadlineExceeded) {
		t.Fatalf("expired recovery discarded its bounded unknown outcome: observations=%d outcome=%+v", observations, outcome)
	}
}

func TestRestartPaneReadinessAndDelayHonorCancellation(t *testing.T) {
	t.Parallel()
	t.Run("readiness capture", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var captureCalls, childCalls int
		ready, err := waitForPaneAgentReadyWithContext(
			ctx, "%7", 1234, "codex", time.Minute, time.Second,
			func(gotCtx context.Context, target string) (string, error) {
				captureCalls++
				if gotCtx != ctx || target != "%7" {
					t.Fatalf("capture context=%v target=%q", gotCtx, target)
				}
				cancel()
				return "", nil
			},
			func(gotCtx context.Context, target string, shellPID int) (int, error) {
				childCalls++
				if gotCtx != ctx || target != "%7" || shellPID != 1234 {
					t.Fatalf("foreground context=%v target=%q shellPID=%d", gotCtx, target, shellPID)
				}
				return 1235, nil
			},
		)
		if ready || !errors.Is(err, context.Canceled) || captureCalls != 1 || childCalls != 1 {
			t.Fatalf("readiness ready=%t err=%v captureCalls=%d childCalls=%d", ready, err, captureCalls, childCalls)
		}
	})

	t.Run("settle delay", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		started := time.Now()
		err := waitForRestartPaneDelay(ctx, time.Minute)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waitForRestartPaneDelay() error = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("canceled restart delay took %s", elapsed)
		}
	})
}

func TestExecuteRestartBeadWaitsForCanonicalSafeDispatchObservation(t *testing.T) {
	t.Parallel()
	const (
		session = "restart-safe-dispatch"
		paneID  = "%7"
	)
	request := assignment.AtomicRequest{BeadID: "ntm-safe", Target: paneID}
	observation := func(state statuspkg.AgentState, observedAt time.Time) statuspkg.SessionObservation {
		return statuspkg.SessionObservation{
			Session: session, ObservedAt: observedAt, Complete: true,
			Panes: []statuspkg.PaneObservation{{
				Pane: tmux.PaneRef{ID: paneID},
				Current: statuspkg.StateObservation{
					Status:     statuspkg.AgentStatus{PaneID: paneID, State: state},
					ObservedAt: observedAt, Freshness: statuspkg.FreshnessFresh, Confidence: 0.95,
				},
			}},
		}
	}

	t.Run("delayed canonical idle", func(t *testing.T) {
		t.Parallel()
		var observeCalls, executeCalls int
		result, err := executeRestartBeadAfterSafeObservation(
			t.Context(), session, request, time.Second, time.Millisecond,
			func(_ context.Context, gotSession string) (statuspkg.SessionObservation, error) {
				observeCalls++
				if gotSession != session {
					t.Fatalf("observed session=%q, want %q", gotSession, session)
				}
				switch observeCalls {
				case 1:
					return statuspkg.SessionObservation{}, errors.New("transient observation failure")
				case 2:
					return observation(statuspkg.StateIdle, time.Now().Add(-statuspkg.DispatchObservationMaxAge-time.Second)), nil
				case 3:
					return observation(statuspkg.StateWorking, time.Now()), nil
				default:
					return observation(statuspkg.StateIdle, time.Now()), nil
				}
			},
			func(_ context.Context, got assignment.AtomicRequest) (assignment.AtomicResult, error) {
				executeCalls++
				if got.BeadID != request.BeadID || got.Target != paneID {
					t.Fatalf("executed request=%+v, want %+v", got, request)
				}
				return assignment.AtomicResult{Sent: true}, nil
			},
		)
		if err != nil || !result.Sent || observeCalls != 4 || executeCalls != 1 {
			t.Fatalf("result=%+v error=%v observations=%d executions=%d", result, err, observeCalls, executeCalls)
		}
	})

	t.Run("caller cancellation prevents execution", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var executeCalls int
		_, err := executeRestartBeadAfterSafeObservation(
			ctx, session, request, time.Minute, time.Millisecond,
			func(context.Context, string) (statuspkg.SessionObservation, error) {
				cancel()
				return observation(statuspkg.StateWorking, time.Now()), nil
			},
			func(context.Context, assignment.AtomicRequest) (assignment.AtomicResult, error) {
				executeCalls++
				return assignment.AtomicResult{}, nil
			},
		)
		if !errors.Is(err, context.Canceled) || executeCalls != 0 {
			t.Fatalf("error=%v executions=%d, want context cancellation before execution", err, executeCalls)
		}
	})

	t.Run("local timeout prevents execution", func(t *testing.T) {
		t.Parallel()
		var observeCalls, executeCalls int
		_, err := executeRestartBeadAfterSafeObservation(
			t.Context(), session, request, 25*time.Millisecond, time.Millisecond,
			func(context.Context, string) (statuspkg.SessionObservation, error) {
				observeCalls++
				return observation(statuspkg.StateWorking, time.Now()), nil
			},
			func(context.Context, assignment.AtomicRequest) (assignment.AtomicResult, error) {
				executeCalls++
				return assignment.AtomicResult{}, nil
			},
		)
		if err == nil || !strings.Contains(err.Error(), "did not become safe to dispatch") ||
			errors.Is(err, context.DeadlineExceeded) || observeCalls == 0 || executeCalls != 0 {
			t.Fatalf("error=%v observations=%d executions=%d", err, observeCalls, executeCalls)
		}
	})
}

func TestAppendRestartCancellationFailuresMarksEveryUnfinishedPane(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{
		Restarted: []string{"0", "1", "2"},
		Failed:    []RestartError{{Pane: "0", Reason: "readiness canceled: context canceled"}},
	}
	appendRestartCancellationFailures(output, output.Restarted, 1, "agent readiness skipped", context.Canceled)
	if len(output.Failed) != 3 {
		t.Fatalf("cancellation failures=%+v, want current plus every remaining pane", output.Failed)
	}
	for index, pane := range []string{"0", "1", "2"} {
		if output.Failed[index].Pane != pane || !strings.Contains(output.Failed[index].Reason, "canceled") {
			t.Fatalf("cancellation failure %d=%+v", index, output.Failed[index])
		}
	}
}

func TestSendRestartPromptsUsesAgentAwareSender(t *testing.T) {
	t.Parallel()
	targets := []restartPromptTarget{
		{Pane: "1", Target: "%1", AgentType: tmux.AgentCodex},
		{Pane: "2", Target: "%2", AgentType: tmux.AgentClaude},
	}

	var calls []string
	report, err := sendRestartPromptsContext(t.Context(), targets, "resume work", func(_ context.Context, target, keys string, agentType tmux.AgentType) error {
		calls = append(calls, fmt.Sprintf("%s|%s|%s", target, keys, agentType))
		return nil
	}, nil, nil)
	errs, canceledPanes, deliveryStatus := report.Errors, report.CanceledPanes, report.Status
	if err != nil || len(errs) != 0 || len(canceledPanes) != 0 {
		t.Fatalf("sendRestartPromptsContext() errors=%v canceled=%v error=%v", errs, canceledPanes, err)
	}
	if len(calls) != 2 {
		t.Fatalf("sendRestartPromptsContext() made %d calls, want 2", len(calls))
	}
	if calls[0] != "%1|resume work|cod" {
		t.Fatalf("first call = %q, want %q", calls[0], "%1|resume work|cod")
	}
	if calls[1] != "%2|resume work|cc" {
		t.Fatalf("second call = %q, want %q", calls[1], "%2|resume work|cc")
	}
	if deliveryStatus["1"] != RestartPromptDelivered || deliveryStatus["2"] != RestartPromptDelivered {
		t.Fatalf("prompt delivery status=%v, want confirmed delivery for both panes", deliveryStatus)
	}
}

func TestSendRestartPromptsContextStopsAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	targets := []restartPromptTarget{
		{Pane: "1", Target: "%1", AgentType: tmux.AgentCodex},
		{Pane: "2", Target: "%2", AgentType: tmux.AgentClaude},
		{Pane: "3", Target: "%3", AgentType: tmux.AgentGemini},
	}
	var calls int
	report, err := sendRestartPromptsContext(ctx, targets, "resume work", func(gotCtx context.Context, target, keys string, agentType tmux.AgentType) error {
		calls++
		if gotCtx != ctx || target != "%1" || keys != "resume work" || agentType != tmux.AgentCodex {
			t.Fatalf("first prompt call context=%v target=%q keys=%q type=%s", gotCtx, target, keys, agentType)
		}
		cancel()
		return context.Canceled
	}, nil, nil)
	errs, canceledPanes, deliveryStatus := report.Errors, report.CanceledPanes, report.Status
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("sendRestartPromptsContext() error=%v calls=%d, want canceled after one", err, calls)
	}
	if len(errs) != 3 || !slices.Equal(canceledPanes, []string{"1", "2", "3"}) {
		t.Fatalf("canceled prompt errors=%v panes=%v", errs, canceledPanes)
	}
	for index, pane := range []string{"1", "2", "3"} {
		if !strings.Contains(errs[index], "pane "+pane) || !strings.Contains(errs[index], "canceled") {
			t.Fatalf("canceled prompt error %d=%q", index, errs[index])
		}
	}
	if deliveryStatus["1"] != RestartPromptUnknown || deliveryStatus["2"] != RestartPromptSkipped || deliveryStatus["3"] != RestartPromptSkipped {
		t.Fatalf("canceled prompt delivery status=%v, want unknown current and skipped remaining", deliveryStatus)
	}
}

func TestSendRestartPromptsContextPreservesConfirmedDeliveryWhenCancellationFollowsNilReturn(t *testing.T) {
	t.Parallel()
	for _, targetCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("targets_%d", targetCount), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			targets := []restartPromptTarget{{Pane: "1", Target: "%1", AgentType: tmux.AgentCodex}}
			if targetCount == 2 {
				targets = append(targets, restartPromptTarget{Pane: "2", Target: "%2", AgentType: tmux.AgentClaude})
			}
			calls := 0
			report, err := sendRestartPromptsContext(
				ctx,
				targets,
				"resume work",
				func(context.Context, string, string, tmux.AgentType) error {
					calls++
					cancel()
					return nil
				},
				nil,
				nil,
			)
			errs, canceledPanes, deliveryStatus := report.Errors, report.CanceledPanes, report.Status
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Fatalf("send result error=%v calls=%d, want cancellation after one confirmed delivery", err, calls)
			}
			if deliveryStatus["1"] != RestartPromptDelivered {
				t.Fatalf("current delivery status=%v, want delivered", deliveryStatus)
			}
			if targetCount == 1 {
				if len(errs) != 0 || len(canceledPanes) != 0 {
					t.Fatalf("last-target cancellation errors=%v panes=%v", errs, canceledPanes)
				}
				return
			}
			if len(errs) != 1 || !slices.Equal(canceledPanes, []string{"2"}) || deliveryStatus["2"] != RestartPromptSkipped {
				t.Fatalf("remaining delivery errors=%v panes=%v status=%v", errs, canceledPanes, deliveryStatus)
			}
		})
	}
}

func TestRelaunchRestartPaneAgentContextObservesReadyAgentAfterSenderReturnsCancellation(t *testing.T) {
	t.Parallel()
	type contextKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "restart-test"))
	defer cancel()
	info := restartPromptTarget{
		Pane:         "1",
		Target:       "%1",
		AgentType:    tmux.AgentCodex,
		ResolvedType: "codex",
	}
	identitySet := false
	mutated := false
	var pidCalls int
	outcome, phase, err := relaunchRestartPaneAgentContext(
		ctx,
		info,
		"codex",
		time.Minute,
		func(gotCtx context.Context, target string, agentType tmux.AgentType) error {
			if gotCtx.Value(contextKey{}) != "restart-test" || target != "%1" || agentType != tmux.AgentCodex {
				t.Fatalf("identity context=%v target=%q type=%s", gotCtx, target, agentType)
			}
			identitySet = true
			return nil
		},
		func(gotCtx context.Context, target, command string, enter bool, agentType tmux.AgentType) error {
			if !identitySet || gotCtx != ctx || target != "%1" || command != "codex" || !enter || agentType != tmux.AgentCodex {
				t.Fatalf("launch identitySet=%t context=%v target=%q command=%q enter=%t type=%s", identitySet, gotCtx, target, command, enter, agentType)
			}
			mutated = true
			cancel()
			return context.Canceled
		},
		func(gotCtx context.Context, target string) (int, error) {
			pidCalls++
			if target != "%1" {
				t.Fatalf("PID target=%q, want %%1", target)
			}
			if pidCalls == 1 {
				if gotCtx != ctx {
					t.Fatalf("pre-launch PID context=%v, want caller context", gotCtx)
				}
				return 100, nil
			}
			if gotCtx.Err() != nil {
				t.Fatalf("post-cancellation PID context is canceled: %v", gotCtx.Err())
			}
			if _, ok := gotCtx.Deadline(); !ok {
				t.Fatal("post-cancellation PID context has no deadline")
			}
			return 100, nil
		},
		func(gotCtx context.Context, target string, shellPID int, agentType string, timeout time.Duration) (bool, error) {
			if !mutated || gotCtx.Err() != nil || target != "%1" || shellPID != 100 || agentType != "codex" || timeout != restartPaneMutationObservationTimeout {
				t.Fatalf("readiness mutated=%t contextErr=%v target=%q pid=%d type=%q timeout=%s", mutated, gotCtx.Err(), target, shellPID, agentType, timeout)
			}
			return true, nil
		},
		func(gotCtx context.Context, target string, shellPID int) (int, error) {
			if gotCtx.Err() != nil {
				t.Fatalf("post-cancellation foreground context is canceled: %v", gotCtx.Err())
			}
			if mutated && target == "%1" && shellPID == 100 {
				return 101, nil
			}
			return 0, nil
		},
	)
	if !identitySet || !errors.Is(err, context.Canceled) || phase != "launch" || pidCalls != 2 {
		t.Fatalf("relaunch error=%v phase=%q pidCalls=%d", err, phase, pidCalls)
	}
	if outcome.Status != RestartAgentRelaunchReady || !outcome.Ready || !outcome.ProcessAlive || outcome.ShellPID != 100 {
		t.Fatalf("post-cancellation relaunch outcome=%+v, want confirmed ready agent", outcome)
	}
	reason := formatRestartAgentLifecycleError(phase, err, outcome)
	if !strings.Contains(reason, "became ready") || !strings.Contains(reason, "lifecycle is incomplete") {
		t.Fatalf("post-cancellation relaunch reason=%q", reason)
	}
}

// A restart canceled while a live agent has not yet shown its prompt must
// still report the agent as alive. The post-cancellation readiness wait polls
// until its observation window runs out, so a liveness probe that shares that
// window sees an expired context.
func TestObserveRestartPaneAgentAfterCancellationReportsLiveAgentThatNeverBecameReady(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancel() // the restart was canceled before this observation runs
	info := restartPromptTarget{Pane: "1", Target: "%1", AgentType: tmux.AgentClaude, ResolvedType: "claude"}
	outcome := observeRestartPaneAgentAfterCancellation(
		ctx,
		info,
		func(context.Context, string) (int, error) { return 100, nil },
		func(readyCtx context.Context, _ string, _ int, _ string, _ time.Duration) (bool, error) {
			<-readyCtx.Done()
			return false, readyCtx.Err()
		},
		func(probeCtx context.Context, target string, shellPID int) (int, error) {
			if err := probeCtx.Err(); err != nil {
				return 0, err
			}
			if target != "%1" || shellPID != 100 {
				t.Errorf("probe target=%q shellPID=%d", target, shellPID)
			}
			return 101, nil
		},
	)
	if !outcome.ProcessAlive || outcome.Ready || outcome.Status != RestartAgentRelaunchUnknown || outcome.ShellPID != 100 {
		t.Fatalf("post-cancellation outcome=%+v, want a live agent of unknown readiness", outcome)
	}
}

func TestApplyRestartAtomicResultMapsCancellationToTimeout(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{
		RobotResponse: NewRobotResponse(true),
		Restarted:     []string{"0"},
		Failed:        []RestartError{{Pane: "0", Reason: "context canceled"}},
	}
	applyRestartAtomicResult(output, assignment.AtomicResult{}, context.Canceled)
	if output.Success || output.ErrorCode != ErrCodeTimeout || output.PromptSent ||
		!strings.Contains(output.Error, "atomic assignment") || !strings.Contains(output.PromptError, "canceled") {
		t.Fatalf("canceled atomic restart output = %+v", output)
	}
	if len(output.Restarted) != 1 || output.Restarted[0] != "0" || len(output.Failed) != 1 {
		t.Fatalf("cancellation lost partial restart details: %+v", output)
	}
}

func TestSetRestartPaneCancellationPreservesConfirmedOrdinaryPromptDelivery(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{
		RobotResponse: NewRobotResponse(true),
		PromptSent:    true,
		PromptDelivery: map[string]RestartPromptDeliveryStatus{
			"1": RestartPromptDelivered,
		},
	}
	setRestartPaneCancellation(output, context.Canceled, "restart canceled after prompt delivery")
	if output.Success || output.ErrorCode != ErrCodeTimeout || !output.PromptSent || output.PromptDelivery["1"] != RestartPromptDelivered {
		t.Fatalf("confirmed delivery was lost during aggregate cancellation: %+v", output)
	}
}

func TestRestartPaneOutputJSONFields(t *testing.T) {
	t.Parallel()
	output := RestartPaneOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "myproject",
		RestartedAt:   time.Date(2026, 1, 28, 12, 0, 0, 0, time.UTC),
		Restarted:     []string{"1", "2"},
		Failed:        []RestartError{{Pane: "3", Reason: "timeout"}},
		BeadAssigned:  "bd-test1",
		PromptSent:    true,
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	// Check that bead_assigned and prompt_sent are present
	if parsed["bead_assigned"] != "bd-test1" {
		t.Errorf("bead_assigned = %v, want %q", parsed["bead_assigned"], "bd-test1")
	}
	if parsed["prompt_sent"] != true {
		t.Errorf("prompt_sent = %v, want true", parsed["prompt_sent"])
	}
	if parsed["session"] != "myproject" {
		t.Errorf("session = %v, want %q", parsed["session"], "myproject")
	}
}

func TestRestartPaneOutputJSONOmitEmpty(t *testing.T) {
	t.Parallel()
	// When no bead is used, bead fields should be omitted from JSON
	output := RestartPaneOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       "myproject",
		RestartedAt:   time.Now().UTC(),
		Restarted:     []string{"1"},
		Failed:        []RestartError{},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	jsonStr := string(data)
	if strings.Contains(jsonStr, "bead_assigned") {
		t.Error("bead_assigned should be omitted when empty")
	}
	if strings.Contains(jsonStr, "prompt_error") {
		t.Error("prompt_error should be omitted when empty")
	}
}

func TestRestartPaneOptionsDefaults(t *testing.T) {
	t.Parallel()
	opts := RestartPaneOptions{
		Session: "test-session",
	}

	if opts.DryRun {
		t.Error("DryRun should default to false")
	}
	if opts.All {
		t.Error("All should default to false")
	}
	if opts.Bead != "" {
		t.Error("Bead should default to empty")
	}
	if opts.Prompt != "" {
		t.Error("Prompt should default to empty")
	}
	if len(opts.Panes) != 0 {
		t.Error("Panes should default to empty")
	}
	if opts.Config != nil {
		t.Error("Config should default to nil")
	}
}

func TestRestartPaneOptionsAllFieldsSet(t *testing.T) {
	t.Parallel()
	effectiveConfig := config.Default()
	opts := RestartPaneOptions{
		Session: "proj",
		Panes:   []string{"1", "2", "3"},
		Type:    "cc",
		All:     true,
		DryRun:  true,
		Bead:    "bd-abc12",
		Prompt:  "Work on this task",
		Config:  effectiveConfig,
	}

	if opts.Session != "proj" {
		t.Error("Session mismatch")
	}
	if len(opts.Panes) != 3 {
		t.Error("Panes length mismatch")
	}
	if opts.Type != "cc" {
		t.Error("Type mismatch")
	}
	if !opts.All {
		t.Error("All should be true")
	}
	if !opts.DryRun {
		t.Error("DryRun should be true")
	}
	if opts.Bead != "bd-abc12" {
		t.Error("Bead mismatch")
	}
	if opts.Prompt != "Work on this task" {
		t.Error("Prompt mismatch")
	}
	if opts.Config != effectiveConfig {
		t.Error("Config mismatch")
	}
}

func TestRestartErrorStructure(t *testing.T) {
	t.Parallel()
	re := RestartError{
		Pane:   "2",
		Reason: "failed to respawn: pane not found",
	}

	data, err := json.Marshal(re)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var parsed map[string]string
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	if parsed["pane"] != "2" {
		t.Errorf("pane = %q, want %q", parsed["pane"], "2")
	}
	if parsed["reason"] != "failed to respawn: pane not found" {
		t.Errorf("reason = %q, want proper error message", parsed["reason"])
	}
}

func TestRestartTargetIsAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		resolvedType string
		want         bool
	}{
		{"claude", true},
		{"codex", true},
		{"gemini", true},
		{"antigravity", true},
		{"grok", true},
		{"oc", true},
		{"ollama", true},
		{"user", false},
		{"unknown", false},
		{"", false},
	}

	for _, tt := range tests {
		if got := restartTargetIsAgent(tt.resolvedType); got != tt.want {
			t.Errorf("restartTargetIsAgent(%q) = %v, want %v", tt.resolvedType, got, tt.want)
		}
	}
}

func TestRestartAgentLaunchCommandNilConfigFallsBackToAlias(t *testing.T) {
	t.Parallel()
	// Without a config the canonical launch alias must be used (#187).
	tests := []struct {
		agentType string
		want      string
	}{
		{"claude", "cc"},
		{"codex", "cod"},
		{"gemini", "gmi"},
		{"antigravity", "agy"},
	}

	for _, tt := range tests {
		if got, err := restartAgentLaunchCommandWithOverride(nil, tt.agentType, "", restartLaunchOverride{}); err != nil || got != tt.want {
			t.Errorf("restartAgentLaunchCommandWithOverride(nil, %q) = %q, %v, want %q", tt.agentType, got, err, tt.want)
		}
	}
}

// GH#251 phase 2: grok has its own canonical launch command — and it must be
// the grok command, never a fallback to claude's alias.
func TestRestartAgentLaunchCommandGrokUsesGrokCommand(t *testing.T) {
	t.Parallel()
	if got, err := restartAgentLaunchCommandWithOverride(nil, "grok", "", restartLaunchOverride{}); err != nil || got != "grok --always-approve" {
		t.Fatalf("restartAgentLaunchCommandWithOverride(nil, grok) = %q, %v, want %q", got, err, "grok --always-approve")
	}
	if got := restartLaunchAlias("grok-build"); got != "grok --always-approve" {
		t.Fatalf("restartLaunchAlias(grok-build) = %q, want %q", got, "grok --always-approve")
	}
}

func TestRestartAgentLaunchCommandUsesConfiguredCommand(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	cfg.Agents.Claude = "claude --dangerously-skip-permissions"
	cfg.Agents.Codex = "codex --yolo"

	if got, err := restartAgentLaunchCommandWithOverride(cfg, "claude", "", restartLaunchOverride{}); err != nil || got != "claude --dangerously-skip-permissions" {
		t.Errorf("restartAgentLaunchCommandWithOverride(cfg, claude) = %q, %v, want configured command", got, err)
	}
	if got, err := restartAgentLaunchCommandWithOverride(cfg, "codex", "", restartLaunchOverride{}); err != nil || got != "codex --yolo" {
		t.Errorf("restartAgentLaunchCommandWithOverride(cfg, codex) = %q, %v, want configured command", got, err)
	}
	// Unconfigured type falls back to the alias.
	if got, err := restartAgentLaunchCommandWithOverride(cfg, "gemini", "", restartLaunchOverride{}); err != nil || got != "gmi" {
		t.Errorf("restartAgentLaunchCommandWithOverride(cfg, gemini) = %q, %v, want %q", got, err, "gmi")
	}
}

func TestRestartAgentLaunchCommandRendersTemplate(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	// Template with optional fields renders with empty vars — same as the
	// robot-spawn pattern (spawn.go getAgentCommands).
	cfg.Agents.Claude = "claude {{.Model}}"

	if got, err := restartAgentLaunchCommandWithOverride(cfg, "claude", "", restartLaunchOverride{}); err != nil || got != "claude" {
		t.Errorf("restartAgentLaunchCommandWithOverride template render = %q, %v, want %q", got, err, "claude")
	}
}

func TestRestartAgentLaunchCommandInvalidTemplateFallsBack(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	cfg.Agents.Claude = "claude {{.Broken"

	if got, err := restartAgentLaunchCommandWithOverride(cfg, "claude", "", restartLaunchOverride{}); err != nil || got != "cc" {
		t.Errorf("restartAgentLaunchCommandWithOverride invalid template = %q, %v, want fallback %q", got, err, "cc")
	}
}

func TestRestartAgentLaunchCommandRejectsControlCharacters(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	cfg.Agents.Claude = "claude\nrm -x"

	if got, err := restartAgentLaunchCommandWithOverride(cfg, "claude", "", restartLaunchOverride{}); err != nil || got != "cc" {
		t.Errorf("restartAgentLaunchCommandWithOverride control chars = %q, %v, want fallback %q", got, err, "cc")
	}
}

func TestRestartPaneOutputAgentRelaunchedJSON(t *testing.T) {
	t.Parallel()
	output := RestartPaneOutput{
		RobotResponse:       NewRobotResponse(true),
		Session:             "myproject",
		Restarted:           []string{"1"},
		Failed:              []RestartError{},
		AgentRelaunched:     map[string]bool{"1": true},
		AgentRelaunchStatus: map[string]RestartAgentRelaunchStatus{"1": RestartAgentRelaunchReady},
		PromptDelivery:      map[string]RestartPromptDeliveryStatus{"1": RestartPromptUnknown},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	relaunched, ok := parsed["agent_relaunched"].(map[string]interface{})
	if !ok {
		t.Fatalf("agent_relaunched missing or wrong type: %v", parsed["agent_relaunched"])
	}
	if relaunched["1"] != true {
		t.Errorf("agent_relaunched[1] = %v, want true", relaunched["1"])
	}
	if status, ok := parsed["agent_relaunch_status"].(map[string]interface{}); !ok || status["1"] != string(RestartAgentRelaunchReady) {
		t.Fatalf("agent_relaunch_status=%v, want ready", parsed["agent_relaunch_status"])
	}
	if status, ok := parsed["prompt_delivery"].(map[string]interface{}); !ok || status["1"] != string(RestartPromptUnknown) {
		t.Fatalf("prompt_delivery=%v, want unknown", parsed["prompt_delivery"])
	}

	// And omitted when empty (e.g., only user panes were restarted).
	output.AgentRelaunched = nil
	output.AgentRelaunchStatus = nil
	output.PromptDelivery = nil
	data, err = json.Marshal(output)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(data), "agent_relaunched") {
		t.Error("agent_relaunched should be omitted when empty")
	}
}

func TestRestartPaneBeadPromptTemplateMatchesBulkAssign(t *testing.T) {
	t.Parallel()
	// The restart-pane bead template should be compatible with the bulk-assign template.
	// Both should include: AGENTS.md reference, Agent Mail, bead ID, br show, ultrathink.
	template := restartPaneBeadPromptTemplate

	expectedParts := []string{
		"AGENTS.md",
		"Agent Mail",
		"{bead_id}",
		"{bead_title}",
		"br show",
		"ultrathink",
	}

	for _, part := range expectedParts {
		if !strings.Contains(template, part) {
			t.Errorf("template missing expected part %q", part)
		}
	}
}

func TestRestartPanePromptOnlyNoBeadAssigned(t *testing.T) {
	t.Parallel()
	// When --prompt is used without --bead, BeadAssigned should be empty
	output := RestartPaneOutput{
		Restarted:  []string{"1"},
		PromptSent: true,
	}

	if output.BeadAssigned != "" {
		t.Error("BeadAssigned should be empty when only --prompt is used")
	}
	if !output.PromptSent {
		t.Error("PromptSent should be true")
	}
}

func TestRestartAgentLaunchCommandPreservesModelPin(t *testing.T) {
	t.Parallel()
	// #223: restarting a pane pinned to a specific model must not silently
	// come back as the bare account-default command. The pin is recovered
	// from the pane-title variant via the configured model alias table.
	cfg := &config.Config{}
	cfg.Agents.Claude = "claude --dangerously-skip-permissions{{if .Model}} --model {{shellQuote .Model}}{{end}}"
	cfg.Models.Claude = map[string]string{"opus": "claude-opus-4-6"}

	got, err := restartAgentLaunchCommandWithOverride(cfg, "claude", "opus", restartLaunchOverride{})
	want := "claude --dangerously-skip-permissions --model 'claude-opus-4-6'"
	if err != nil || got != want {
		t.Errorf("restartAgentLaunchCommandWithOverride(cfg, claude, opus) = %q, %v, want %q", got, err, want)
	}

	// A full model name from the alias table is honored as-is (case-insensitive).
	got, err = restartAgentLaunchCommandWithOverride(cfg, "claude", "Claude-Opus-4-6", restartLaunchOverride{})
	if err != nil || got != want {
		t.Errorf("restartAgentLaunchCommandWithOverride full-name variant = %q, %v, want %q", got, err, want)
	}

	// An unknown variant (e.g. a persona name in the same title slot) must
	// not be guessed into a bogus --model value.
	got, err = restartAgentLaunchCommandWithOverride(cfg, "claude", "architect", restartLaunchOverride{})
	want = "claude --dangerously-skip-permissions"
	if err != nil || got != want {
		t.Errorf("restartAgentLaunchCommandWithOverride persona variant = %q, %v, want %q", got, err, want)
	}

	// No variant keeps the exact pre-#223 behavior.
	got, err = restartAgentLaunchCommandWithOverride(cfg, "claude", "", restartLaunchOverride{})
	if err != nil || got != want {
		t.Errorf("restartAgentLaunchCommandWithOverride empty variant = %q, %v, want %q", got, err, want)
	}
}

func TestRestartPaneMultiplePanesPromptErrors(t *testing.T) {
	t.Parallel()
	// Test that prompt errors for multiple panes are joined with semicolons
	errors := []string{
		"pane 1: connection refused",
		"pane 3: timeout",
	}
	joined := strings.Join(errors, "; ")

	if !strings.Contains(joined, "pane 1") {
		t.Error("should contain first pane error")
	}
	if !strings.Contains(joined, "pane 3") {
		t.Error("should contain second pane error")
	}
	if strings.Count(joined, "; ") != 1 {
		t.Errorf("expected 1 semicolon separator, got %d", strings.Count(joined, "; "))
	}
}

// A hard-pinned agent type must never be relaunched with an empty --model. agy's
// template injects --model unconditionally, so an empty value renders
// `--model ”` and the pane dies at the ready gate instead of restarting.
func TestRestartModelVarsKeepsPinnedAndAliasedModels(t *testing.T) {
	t.Parallel()
	cfg := config.Default()

	for _, agentType := range []string{"antigravity", "agy"} {
		vars := restartModelVars(cfg, agentType, "")
		if vars.Model != config.AntigravityRequiredModel {
			t.Fatalf("restartModelVars(%q, \"\").Model = %q, want the pinned %q",
				agentType, vars.Model, config.AntigravityRequiredModel)
		}
	}

	// An unrecognized variant (a persona name shares this title slot) must still
	// keep the pin rather than falling back to an empty model.
	if got := restartModelVars(cfg, "agy", "reviewer-persona").Model; got != config.AntigravityRequiredModel {
		t.Fatalf("unknown variant dropped the pin: Model = %q", got)
	}

	// Alias tables must resolve through short agent-type forms too.
	cfg.Models.Opencode = map[string]string{"fast": "anthropic/claude-haiku"}
	vars := restartModelVars(cfg, "oc", "fast")
	if vars.Model != "anthropic/claude-haiku" {
		t.Fatalf("restartModelVars(\"oc\", \"fast\").Model = %q, want the aliased model", vars.Model)
	}
	if !vars.ModelRequested || vars.ModelAlias != "fast" {
		t.Fatalf("alias metadata lost: requested=%t alias=%q", vars.ModelRequested, vars.ModelAlias)
	}
}

// Tests for the restart relaunch override (ntm-yusj).
func TestRestartAgentLaunchCommandWithOverride(t *testing.T) {
	t.Parallel()
	legacyCodex := `codex --dangerously-bypass-approvals-and-sandbox -m gpt-5.6-sol -c model_reasoning_effort=ultra`
	templateCodex := `codex -m {{.Model}} -c model_reasoning_effort={{.ReasoningEffort}}`

	cases := []struct {
		name        string
		agentType   string
		codexCmd    string
		claudeCmd   string
		cursorCmd   string
		aiderCmd    string
		windsurfCmd string
		override    restartLaunchOverride
		want        []string // substrings expected in the composed command
		wantErr     string
	}{
		{
			name:      "legacy codex config replaces scalar options",
			agentType: "codex",
			codexCmd:  legacyCodex,
			override:  restartLaunchOverride{Model: "gpt-5.6-terra", Effort: "high"},
			want:      []string{"-m 'gpt-5.6-terra'", "model_reasoning_effort='high'"},
		},
		{
			name:      "template codex config renders override directly",
			agentType: "codex",
			codexCmd:  templateCodex,
			override:  restartLaunchOverride{Model: "gpt-5.6-terra", Effort: "high"},
			want:      []string{"-m 'gpt-5.6-terra'", "model_reasoning_effort='high'"},
		},
		{
			name:      "claude legacy config appends --model/--effort",
			agentType: "claude",
			claudeCmd: "claude --dangerously-skip-permissions",
			override:  restartLaunchOverride{Model: "opus-x", Effort: "max"},
			want:      []string{"claude --dangerously-skip-permissions", "--model 'opus-x'", "--effort 'max'"},
		},
		{
			name:      "raw args appended last",
			agentType: "codex",
			codexCmd:  legacyCodex,
			override:  restartLaunchOverride{Args: "--search"},
			want:      []string{legacyCodex + " --search"},
		},
		{
			name:      "unsupported type rejects model override",
			agentType: "ollama",
			override:  restartLaunchOverride{Model: "whatever"},
			wantErr:   "does not support a restart model override",
		},
		{
			name:      "cursor default template accepts model override",
			agentType: "cursor",
			override:  restartLaunchOverride{Model: "claude-4-sonnet"},
			want:      []string{"cursor-agent", "--yolo", "--model 'claude-4-sonnet'"},
		},
		{
			name:      "aider accepts model override",
			agentType: "aider",
			aiderCmd:  config.DefaultAgentTemplates().Aider,
			override:  restartLaunchOverride{Model: "sonnet"},
			want:      []string{"aider", "--model 'sonnet'"},
		},
		{
			name:        "windsurf accepts model override",
			agentType:   "windsurf",
			windsurfCmd: config.DefaultAgentTemplates().Windsurf,
			override:    restartLaunchOverride{Model: "swe-1"},
			want:        []string{"windsurf", "--model 'swe-1'"},
		},
		{
			name:      "cursor rejects effort override",
			agentType: "cursor",
			cursorCmd: config.DefaultAgentTemplates().Cursor,
			override:  restartLaunchOverride{Model: "claude-4-sonnet", Effort: "high"},
			wantErr:   "no reasoning-effort flag",
		},
		{
			name:      "gemini rejects effort override",
			agentType: "gemini",
			override:  restartLaunchOverride{Model: "gemini-pro", Effort: "high"},
			wantErr:   "no reasoning-effort flag",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{}
			cfg.Agents.Codex = tc.codexCmd
			cfg.Agents.Claude = tc.claudeCmd
			cfg.Agents.Cursor = tc.cursorCmd
			cfg.Agents.Aider = tc.aiderCmd
			cfg.Agents.Windsurf = tc.windsurfCmd
			got, err := restartAgentLaunchCommandWithOverride(cfg, tc.agentType, "", tc.override)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("command %q missing %q", got, want)
				}
			}
			if tc.override.Model != "" && strings.Contains(got, "gpt-5.6-sol") {
				t.Errorf("old model remained in override command: %q", got)
			}
			if tc.override.Model != "" && tc.agentType == "codex" && strings.Count(got, "-m ") != 1 {
				t.Errorf("Codex scalar model flag must occur exactly once: %q", got)
			}
		})
	}
	if err := validateRestartOverrideCommand("agy-locked --dangerously-skip-permissions", "antigravity"); err != nil {
		t.Fatalf("expected agy-locked to validate as direct antigravity executable: %v", err)
	}
	if err := validateRestartOverrideCommand("Cursor-Agent.exe --yolo", "cursor"); err != nil {
		t.Fatalf("expected case-insensitive Cursor-Agent.exe to validate as cursor executable: %v", err)
	}
}

func TestParseRestartLaunchOverride(t *testing.T) {
	t.Parallel()
	if o, err := parseRestartLaunchOverride("gpt-5.6-terra@high", "--search"); err != nil ||
		o.Model != "gpt-5.6-terra" || o.Effort != "high" || o.Args != "--search" {
		t.Fatalf("parse = %+v err=%v", o, err)
	}
	if _, err := parseRestartLaunchOverride("model@", ""); err == nil {
		t.Fatal("expected error for empty effort")
	}
	if _, err := parseRestartLaunchOverride("@high", ""); err == nil {
		t.Fatal("expected error for empty model")
	}
	if o, err := parseRestartLaunchOverride("", ""); err != nil || !o.empty() {
		t.Fatalf("empty override parse = %+v err=%v", o, err)
	}
}

// Respawn PID evidence + soft-restart detection (ntm-tgkb): a "successful"
// respawn whose shell PID did not change was NOT a restart; it must be
// reported as a failure with the PID evidence instead of counted restarted.
func TestRespawnRecordsPIDEvidenceAndDetectsSoftRestart(t *testing.T) {
	t.Parallel()
	output := &RestartPaneOutput{Restarted: []string{}, Failed: []RestartError{}}
	targets := []tmux.Pane{
		{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentClaude},
		{ID: "%2", Index: 2, WindowIndex: 0, Type: tmux.AgentCodex},
	}
	pids := map[string][]int{
		"%1": {100, 100}, // soft restart: PID unchanged
		"%2": {200, 201}, // real restart: PID replaced
	}
	calls := map[string]int{}
	info, err := respawnRestartPaneTargetsContext(
		t.Context(),
		targets,
		false,
		output,
		func(_ context.Context, target string, kill bool) error {
			if !kill {
				t.Fatalf("respawn without kill for %s", target)
			}
			return nil
		},
		func(_ context.Context, target string) (int, error) {
			seq := pids[target]
			idx := calls[target]
			calls[target]++
			if idx >= len(seq) {
				idx = len(seq) - 1
			}
			return seq[idx], nil
		},
	)
	if err != nil {
		t.Fatalf("respawnRestartPaneTargetsContext: %v", err)
	}
	if len(output.Restarted) != 1 || output.Restarted[0] != "2" {
		t.Fatalf("Restarted = %v, want only the truly-respawned pane 2", output.Restarted)
	}
	if _, tracked := info["1"]; tracked {
		t.Fatal("soft-restarted pane must not enter the relaunch pipeline")
	}
	if len(output.Failed) != 1 || !strings.Contains(output.Failed[0].Reason, "soft restart") {
		t.Fatalf("Failed = %+v, want one soft-restart failure", output.Failed)
	}
	if got := output.PaneShellPIDs["1"]; got.Before != 100 || got.After != 100 {
		t.Fatalf("pane 1 PID evidence = %+v, want before=100 after=100", got)
	}
	if got := output.PaneShellPIDs["2"]; got.Before != 200 || got.After != 201 {
		t.Fatalf("pane 2 PID evidence = %+v, want before=200 after=201", got)
	}
}

// bd-qs6rj: a respawn must relaunch the pane on the model and reasoning effort
// it was SPAWNED with. Recovering only known aliases meant an exact model ID
// (`--cod=8:gpt-5.6-terra:high`) fell through to the config default, and the
// effort was never recovered at all — so a whole swarm silently changed model
// and reasoning budget on any recovery, with no operator signal.
func TestRestartModelVarsRecoversExactModelAndEffort(t *testing.T) {
	t.Parallel()
	cfg := config.Default()

	t.Run("exact model id and effort survive", func(t *testing.T) {
		t.Parallel()
		vars := restartModelVars(cfg, "codex", "gpt-5.6-terra@high")
		if vars.Model != "gpt-5.6-terra" {
			t.Fatalf("Model = %q, want gpt-5.6-terra (an exact model ID must not fall back to the default)", vars.Model)
		}
		if vars.ReasoningEffort != "high" {
			t.Fatalf("ReasoningEffort = %q, want high", vars.ReasoningEffort)
		}
		if !vars.ModelRequested {
			t.Fatal("ModelRequested = false; the render guard would let the model be silently dropped")
		}
	})

	t.Run("a bare unknown variant is still treated as a persona, not a model", func(t *testing.T) {
		t.Parallel()
		// Deliberate: spawn writes a persona name into the same field, and
		// rendering `--model 'architect'` would kill the pane at its ready
		// gate. Only the `model@effort` form proves the variant is a model.
		vars := restartModelVars(cfg, "codex", "reviewer-persona")
		if vars.Model != cfg.Models.DefaultCodex {
			t.Fatalf("Model = %q, want the default %q — a persona name must not become a model", vars.Model, cfg.Models.DefaultCodex)
		}
	})

	t.Run("configured alias still resolves to its full name", func(t *testing.T) {
		t.Parallel()
		aliased := config.Default()
		aliased.Models.Codex = map[string]string{"max": "gpt-5.1-codex-max"}
		vars := restartModelVars(aliased, "codex", "max@high")
		if vars.Model != "gpt-5.1-codex-max" {
			t.Fatalf("Model = %q, want the alias target gpt-5.1-codex-max", vars.Model)
		}
		if vars.ModelAlias != "max" {
			t.Fatalf("ModelAlias = %q, want max", vars.ModelAlias)
		}
		if vars.ReasoningEffort != "high" {
			t.Fatalf("ReasoningEffort = %q, want high — an alias must not cost the effort", vars.ReasoningEffort)
		}
	})

	t.Run("no variant keeps the configured default", func(t *testing.T) {
		t.Parallel()
		vars := restartModelVars(cfg, "codex", "")
		if vars.Model != cfg.Models.DefaultCodex {
			t.Fatalf("Model = %q, want the default %q", vars.Model, cfg.Models.DefaultCodex)
		}
	})
}

// A pane whose title carries a reasoning effort must still relaunch when the
// configured template cannot render one. The effort is recovered for the
// templates that CAN place it; for the rest it has to stay a quiet no-op, or
// the silent-drop guard turns every respawn of such a pane into a hard failure.
func TestRestartLaunchCommandToleratesEffortTemplateCannotRender(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	// A legacy hardcoded command: no placeholders at all.
	cfg.Agents.Codex = `codex --dangerously-bypass-approvals-and-sandbox -m gpt-5.6-sol`

	cmd, err := restartAgentLaunchCommandWithOverride(cfg, "cod", "gpt-5.6-terra@high", restartLaunchOverride{})
	if err != nil {
		t.Fatalf("respawn of an effort-carrying pane failed against a template that cannot render effort: %v", err)
	}
	if cmd == "" {
		t.Fatal("empty relaunch command")
	}
}

// notifyRestartPaneIdentityHook is the seam through which restarted panes
// regain Agent Mail identities (bd-vb7s3): it must forward only successfully
// restarted AGENT panes to the installed hook, and it must be a no-op when no
// hook is installed (robot used outside the ntm CLI binary).
func TestNotifyRestartPaneIdentityHookForwardsRestartedAgentPanes(t *testing.T) {
	targets := []tmux.Pane{
		{ID: "%1", Index: 1, WindowIndex: 0, Type: tmux.AgentClaude, Title: "demo__cc_1", Variant: "sonnet"},
		{ID: "%2", Index: 2, WindowIndex: 0, Type: tmux.AgentCodex, Title: "demo__cod_1"},
		{ID: "%0", Index: 0, WindowIndex: 0, Type: tmux.AgentUser, Title: "demo__user_0"},
	}
	// Pane %2 failed to restart; pane %0 restarted but is a user pane.
	restarted := []string{"1", "0"}

	// No hook installed: must not panic.
	SetRestartPaneIdentityHook(nil)
	notifyRestartPaneIdentityHook(t.Context(), "demo", targets, restarted, false)

	var gotSession string
	var got []RestartedAgentPane
	SetRestartPaneIdentityHook(func(_ context.Context, session string, panes []RestartedAgentPane) []string {
		gotSession = session
		got = panes
		return []string{"Agent Mail registration failed: server unavailable"}
	})
	defer SetRestartPaneIdentityHook(nil)

	warnings := notifyRestartPaneIdentityHook(t.Context(), "demo", targets, restarted, false)
	if len(warnings) != 1 || warnings[0] != "Agent Mail registration failed: server unavailable" {
		t.Fatalf("hook warnings = %q, want the hook's single warning passed through for the restart envelope", warnings)
	}
	if gotSession != "demo" {
		t.Fatalf("hook session = %q, want %q", gotSession, "demo")
	}
	if len(got) != 1 {
		t.Fatalf("hook received %d panes (%+v), want exactly the restarted Claude pane", len(got), got)
	}
	if got[0].PaneID != "%1" || got[0].PaneIndex != 1 || got[0].PaneTitle != "demo__cc_1" ||
		got[0].AgentType != "cc" || got[0].Variant != "sonnet" {
		t.Fatalf("hook pane = %+v, want the %%1 Claude pane with title/type/variant preserved", got[0])
	}

	// Nothing restarted: the hook must not fire at all.
	got = nil
	if warnings := notifyRestartPaneIdentityHook(t.Context(), "demo", targets, nil, false); warnings != nil {
		t.Fatalf("warnings with no restarted panes = %q, want none", warnings)
	}
	if got != nil {
		t.Fatalf("hook fired with no restarted panes: %+v", got)
	}
}

// =============================================================================
// bd-rf0ka: delivery-readiness gate + submission verification
// =============================================================================

// A pane that never becomes ready must have its prompt WITHHELD: no keystrokes
// are sent, and the response carries a typed per-pane failure so ready:true can
// never coexist with a silently swallowed prompt.
func TestSendRestartPromptsWithholdsPromptWhenPaneNeverReady(t *testing.T) {
	t.Parallel()
	targets := []restartPromptTarget{
		{Pane: "1", Target: "%1", AgentType: tmux.AgentClaude, ResolvedType: "claude"},
	}
	sendCalls := 0
	report, err := sendRestartPromptsContext(
		t.Context(),
		targets,
		"resume work",
		func(context.Context, string, string, tmux.AgentType) error {
			sendCalls++
			return nil
		},
		func(context.Context, restartPromptTarget) (bool, string, error) {
			return false, `pane foreground process is a shell ("zsh"), not the relaunched agent`, nil
		},
		func(context.Context, restartPromptTarget) error {
			t.Fatal("submission verification must not run for a withheld prompt")
			return nil
		},
	)
	if err != nil {
		t.Fatalf("sendRestartPromptsContext() error = %v", err)
	}
	if sendCalls != 0 {
		t.Fatalf("prompt was typed into an unready pane: %d send calls, want 0", sendCalls)
	}
	if !report.Withheld {
		t.Fatal("report.Withheld = false, want true")
	}
	if report.Status["1"] != RestartPromptSkipped {
		t.Fatalf("delivery status = %v, want skipped", report.Status)
	}
	if len(report.PaneFailures) != 1 ||
		report.PaneFailures[0].Pane != "1" ||
		!strings.Contains(report.PaneFailures[0].Reason, ErrCodeRestartPromptNotDelivered) ||
		!strings.Contains(report.PaneFailures[0].Reason, "shell") {
		t.Fatalf("pane failures = %+v, want typed RESTART_PROMPT_NOT_DELIVERED failure with the shell reason", report.PaneFailures)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "prompt withheld") {
		t.Fatalf("errors = %v, want a withheld-prompt error", report.Errors)
	}
}

// After keys are sent, an unconfirmed submission is a per-pane failure with
// status unknown, not a delivered success.
func TestSendRestartPromptsSurfacesUnconfirmedSubmission(t *testing.T) {
	t.Parallel()
	targets := []restartPromptTarget{
		{Pane: "1", Target: "%1", AgentType: tmux.AgentCodex, ResolvedType: "codex"},
		{Pane: "2", Target: "%2", AgentType: tmux.AgentClaude, ResolvedType: "claude"},
	}
	report, err := sendRestartPromptsContext(
		t.Context(),
		targets,
		"resume work",
		func(context.Context, string, string, tmux.AgentType) error { return nil },
		func(context.Context, restartPromptTarget) (bool, string, error) { return true, "", nil },
		func(_ context.Context, target restartPromptTarget) error {
			if target.Pane == "1" {
				return errors.New("codex submission unconfirmed: prompt still in composer after rescue (pane %1)")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("sendRestartPromptsContext() error = %v", err)
	}
	if report.Status["1"] != RestartPromptUnknown {
		t.Fatalf("unconfirmed pane status = %q, want unknown", report.Status["1"])
	}
	if report.Status["2"] != RestartPromptDelivered {
		t.Fatalf("confirmed pane status = %q, want delivered", report.Status["2"])
	}
	if len(report.PaneFailures) != 1 ||
		report.PaneFailures[0].Pane != "1" ||
		!strings.Contains(report.PaneFailures[0].Reason, "prompt submission unconfirmed") {
		t.Fatalf("pane failures = %+v, want one unconfirmed-submission failure for pane 1", report.PaneFailures)
	}
	if report.Withheld {
		t.Fatal("report.Withheld = true, want false: keys reached the pane")
	}
}

// The readiness gate must keep polling while the foreground is a shell, then
// report ready only when a non-shell foreground AND a ready composer coincide.
func TestWaitForRestartPromptDeliveryReadyGatesOnShellAndComposer(t *testing.T) {
	t.Parallel()
	target := restartPromptTarget{Pane: "1", Target: "%1", AgentType: tmux.AgentClaude, ResolvedType: "claude"}

	t.Run("becomes ready once agent is foreground with composer", func(t *testing.T) {
		t.Parallel()
		commands := []string{"zsh", "zsh", "node"}
		call := 0
		ready, reason, err := waitForRestartPromptDeliveryReadyContext(
			t.Context(),
			target,
			500*time.Millisecond,
			time.Millisecond,
			func(context.Context, string) (string, error) {
				cmd := commands[min(call, len(commands)-1)]
				call++
				return cmd, nil
			},
			func(context.Context, string, tmux.AgentType, int) (bool, string) { return true, "" },
		)
		if err != nil || !ready || reason != "" {
			t.Fatalf("gate = (%v, %q, %v), want ready", ready, reason, err)
		}
		if call < 3 {
			t.Fatalf("gate stopped polling after %d observations while the shell was foreground", call)
		}
	})

	t.Run("times out with shell reason when foreground never leaves the shell", func(t *testing.T) {
		t.Parallel()
		ready, reason, err := waitForRestartPromptDeliveryReadyContext(
			t.Context(),
			target,
			20*time.Millisecond,
			time.Millisecond,
			func(context.Context, string) (string, error) { return "zsh", nil },
			func(context.Context, string, tmux.AgentType, int) (bool, string) {
				t.Fatal("composer check must not run while the foreground is a shell")
				return true, ""
			},
		)
		if err != nil || ready {
			t.Fatalf("gate = (%v, %q, %v), want not ready without error", ready, reason, err)
		}
		if !strings.Contains(reason, "shell") || !strings.Contains(reason, "did not become ready") {
			t.Fatalf("gate reason = %q, want a shell-foreground timeout reason", reason)
		}
	})

	t.Run("times out with composer reason when composer never appears", func(t *testing.T) {
		t.Parallel()
		ready, reason, err := waitForRestartPromptDeliveryReadyContext(
			t.Context(),
			target,
			20*time.Millisecond,
			time.Millisecond,
			func(context.Context, string) (string, error) { return "node", nil },
			func(context.Context, string, tmux.AgentType, int) (bool, string) {
				return false, "claude composer not visible: pane appears to be initializing"
			},
		)
		if err != nil || ready {
			t.Fatalf("gate = (%v, %q, %v), want not ready without error", ready, reason, err)
		}
		if !strings.Contains(reason, "composer not visible") {
			t.Fatalf("gate reason = %q, want the composer reason", reason)
		}
	})
}

func TestRestartAgentLaunchCommandWithOverride_PiAndOpenCode(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("NTM_CONFIG", "")

	cfg := config.Default()

	piCmd, err := restartAgentLaunchCommandWithOverride(cfg, "pi", "", restartLaunchOverride{
		Model:  "claude-sonnet-4-6",
		Effort: "high",
	})
	if err != nil {
		t.Fatalf("restartAgentLaunchCommandWithOverride(pi): %v", err)
	}
	if !strings.Contains(piCmd, "--model") || !strings.Contains(piCmd, "claude-sonnet-4-6") || !strings.Contains(piCmd, "--thinking") || !strings.Contains(piCmd, "high") {
		t.Fatalf("pi restart command = %q, want --model and --thinking", piCmd)
	}

	// Custom agents/pi.toml without [agent.env]: custom command is honored through
	// override validation, scalar-override removal, and durable spec planning.
	agentsDir := filepath.Join(xdg, "ntm", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir agentsDir: %v", err)
	}
	cleanPiTOML := `[agent]
name = "pi"
alias = "pi"
command = "pi --model old-model --thinking low --verbose"
`
	if err := os.WriteFile(filepath.Join(agentsDir, "pi.toml"), []byte(cleanPiTOML), 0o644); err != nil {
		t.Fatalf("write clean pi.toml: %v", err)
	}
	piCustomCmd, err := restartAgentLaunchCommandWithOverride(cfg, "pi", "", restartLaunchOverride{
		Model:  "claude-sonnet-4-6",
		Effort: "medium",
	})
	if err != nil {
		t.Fatalf("restartAgentLaunchCommandWithOverride(pi custom): %v", err)
	}
	if strings.Contains(piCustomCmd, "old-model") || !strings.Contains(piCustomCmd, "--verbose") || !strings.Contains(piCustomCmd, "claude-sonnet-4-6") || !strings.Contains(piCustomCmd, "medium") {
		t.Fatalf("pi custom restart command = %q, want old overrides stripped and new overrides appended", piCustomCmd)
	}

	// Custom agents/pi.toml with [agent.env]: plugin env values must NEVER be
	// persisted into AgentLaunchSpec.Command; instead prepareRestartLaunchPlan
	// records their names in OmittedEnv and fails closed via ValidateReplay.
	envPiTOML := `[agent]
name = "pi"
alias = "pi"
command = "pi --model old-model --thinking low --verbose"

[agent.env]
PI_CUSTOM_FLAG = "secret-token-value"
`
	if err := os.WriteFile(filepath.Join(agentsDir, "pi.toml"), []byte(envPiTOML), 0o644); err != nil {
		t.Fatalf("write env pi.toml: %v", err)
	}
	piNoLeakCmd, err := restartAgentLaunchCommandWithOverride(cfg, "pi", "", restartLaunchOverride{
		Model:  "claude-sonnet-4-6",
		Effort: "medium",
	})
	if err != nil {
		t.Fatalf("restartAgentLaunchCommandWithOverride(pi with env): %v", err)
	}
	if strings.Contains(piNoLeakCmd, "secret-token-value") || strings.Contains(piNoLeakCmd, "PI_CUSTOM_FLAG") {
		t.Fatalf("pi restart command leaked plugin env into durable command: %q", piNoLeakCmd)
	}
	legacyPiPane := tmux.Pane{ID: "%9", Index: 1, NTMIndex: 1, PID: 4242, Type: tmux.AgentPi, Title: "sess__pi_1"}
	deps := RestartPaneDependencies{
		LoadManifest:   func(string) (*resilience.SpawnManifest, error) { return nil, os.ErrNotExist },
		ReadLaunchSpec: func(context.Context, string) (*tmux.AgentLaunchSpec, error) { return nil, nil },
		PrepareLaunchCommand: func(_ context.Context, _, _ string, _ *resilience.LaunchBinding, command string) (string, resilience.LaunchAffinity, error) {
			return command, resilience.LaunchAffinityUnknown, nil
		},
	}
	if _, err := prepareRestartLaunchPlan(t.Context(), "sess", []tmux.Pane{legacyPiPane}, false, cfg, restartLaunchOverride{}, deps, nil, ""); err == nil || !strings.Contains(err.Error(), "PI_CUSTOM_FLAG") {
		t.Fatalf("prepareRestartLaunchPlan(legacy pi with plugin env) err = %v, want ValidateReplay refusal citing PI_CUSTOM_FLAG", err)
	}

	strippedPi, err := removeRestartScalarOverrides("pi --model old --thinking low --verbose", "pi", true, true)
	if err != nil {
		t.Fatalf("removeRestartScalarOverrides(pi): %v", err)
	}
	if strings.Contains(strippedPi, "old") || strings.Contains(strippedPi, "--thinking") || !strings.Contains(strippedPi, "--verbose") {
		t.Fatalf("stripped pi command = %q, want old --model/--thinking removed and --verbose kept", strippedPi)
	}

	ocCmd, err := restartAgentLaunchCommandWithOverride(cfg, "oc", "", restartLaunchOverride{
		Model: "anthropic/claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("restartAgentLaunchCommandWithOverride(oc): %v", err)
	}
	if !strings.Contains(ocCmd, "anthropic/claude-sonnet-4-6") {
		t.Fatalf("oc restart command = %q, want model override", ocCmd)
	}

	if _, err := restartAgentLaunchCommandWithOverride(cfg, "oc", "", restartLaunchOverride{
		Model:  "anthropic/claude-sonnet-4-6",
		Effort: "high",
	}); err == nil || !strings.Contains(err.Error(), "no reasoning-effort flag") {
		t.Fatalf("oc effort override err = %v, want reasoning-effort rejection", err)
	}

	strippedOC, err := removeRestartScalarOverrides("opencode -m old-model --continue", "oc", true, false)
	if err != nil {
		t.Fatalf("removeRestartScalarOverrides(oc): %v", err)
	}
	if strings.Contains(strippedOC, "old-model") || !strings.Contains(strippedOC, "--continue") {
		t.Fatalf("stripped oc command = %q, want -m removed and --continue kept", strippedOC)
	}
}
