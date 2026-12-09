package coordinator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentsession"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/policy"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// --- fake captures -----------------------------------------------------------

// failoverIdleCapture is an idle pane with no rate-limit chatter.
const failoverIdleCapture = "● Done. All tests pass.\n\n❯ \n"

// limitedCapture trips the generic rate-limit detector with no parseable
// reset information (treated as beyond the horizon by documented rule).
const limitedCapture = "Error: rate limit exceeded. Please retry later.\n\n❯ \n"

// limitedSoonCapture carries a parseable wait (300s = 5 minutes), inside the
// default 30-minute horizon.
const limitedSoonCapture = "Error: rate limit exceeded. Try again in 300 s.\n\n❯ \n"

// limitedLongWaitCapture carries a parseable wait (7200s = 2 hours), beyond
// the default 30-minute horizon.
const limitedLongWaitCapture = "Error: rate limit exceeded. Try again in 7200 s.\n\n❯ \n"

// limitedClockCapture carries a clock-time reset hint ("resets at 3:00 am").
const limitedClockCapture = "You've hit your usage limit. Limit resets at 3:00 am (America/New_York).\n\n❯ \n"

// limitedWorkingCapture is a rate-limited pane whose agent is mid-turn.
const limitedWorkingCapture = "✻ Simmering… (esc to interrupt · 12s)\nError: rate limit exceeded. Please retry later.\n"

// --- test env ----------------------------------------------------------------

type failoverTestEnv struct {
	fc        *failoverChecker
	published []robot.ActuationRecord
	switched  []string // "provider:account" per switchAccount call
	queried   []string // provider per listAccounts call
	watermark map[string]time.Time
}

// newFailoverTestEnv wires a failoverChecker with fake collaborators. The
// production constructor is exercised separately; decision tests inject seams
// directly so no caam binary or tmux server is needed.
func newFailoverTestEnv(t *testing.T, providers []string, horizonMinutes int, panes []tmux.Pane, captures map[string]string) *failoverTestEnv {
	t.Helper()
	env := &failoverTestEnv{watermark: make(map[string]time.Time)}
	providerSet := make(map[string]bool)
	for _, p := range providers {
		if c := canonicalFailoverProvider(p); c != "" {
			providerSet[c] = true
		}
	}
	fc := &failoverChecker{
		lifecycle: rotation.NewLifecycleCoordinator(),
		session:   "fosess",
		platform:  "linux",
		horizon:   time.Duration(horizonMinutes) * time.Minute,
		providers: providerSet,
		getPanes: func(context.Context, string) ([]tmux.Pane, error) {
			return panes, nil
		},
		capturePane: func(_ context.Context, paneID string, lines int) (string, error) {
			capture, ok := captures[paneID]
			if !ok {
				return "", errors.New("no capture for pane")
			}
			return capture, nil
		},
		caamAvailable:     func() bool { return true },
		guardSwitch:       func(context.Context, tmux.Pane, string) error { return nil },
		lockProvider:      func(context.Context, string) (func(), error) { return func() {}, nil },
		readProviderState: func(string) (accountProviderState, error) { return accountProviderState{}, nil },
		listAccounts: func(_ context.Context, provider string) ([]swarm.AccountInfo, error) {
			env.queried = append(env.queried, provider)
			return []swarm.AccountInfo{
				{Provider: provider, AccountName: "acct-active", IsActive: true},
				{Provider: provider, AccountName: "acct-alt"},
			}, nil
		},
		recoverPane: func(_ context.Context, _ tmux.Pane, provider string, request accountRecoveryRequest) (accountRecoveryOutcome, error) {
			if !env.fc.claimSwitch(request.Scope, provider, env.fc.now(), request.ObservedSwitch) {
				return accountRecoveryOutcome{}, &accountRecoveryDecline{reason: "cooldown"}
			}
			env.switched = append(env.switched, provider+":"+request.Account)
			return accountRecoveryOutcome{ActivationAttempted: true, AccountActivated: true,
				ConversationRecovered: true, PrevAccount: "acct-active", NativeSessionID: "native-session"}, nil
		},
		publish: func(record robot.ActuationRecord) {
			env.published = append(env.published, record)
		},
		now:           time.Now,
		memLastSwitch: make(map[string]time.Time),
		lastPublished: make(map[string]declineMark),
	}
	fc.lastSwitchAt = func(scope string) (time.Time, bool) {
		at, ok := env.watermark[scope]
		return at, ok
	}
	fc.claimSwitch = func(scope, provider string, at time.Time, _ *time.Time) bool {
		env.watermark[scope] = at
		return true
	}
	env.fc = fc
	return env
}

func foPane(id, title string) tmux.Pane {
	return tmux.Pane{ID: id, Title: title, Type: tmux.AgentClaude, Width: 120, PID: 1000, Index: 1}
}

// The monitor surface uses the real decision/recovery transaction with only
// external tmux, native-process and CAAM observations substituted. Robot's
// physical executor is covered separately through recording transports.
type accountRecoveryFixture struct {
	monitor                       *AccountFailoverMonitor
	paneIDs                       []string
	panes                         map[string]tmux.Pane
	specs                         map[string]tmux.AgentLaunchSpec
	started                       map[string]int64
	captures                      map[string]string
	active                        string
	provider                      accountProviderState
	now                           time.Time
	activated, respawned, queried int
	queryHook                     func()
	restartHook                   func()
	respawnBoundaryHook           func()
	activationHook                func()
	bindingError                  error
	activationError               error
	receiptError                  error
	wrongConversation             bool
}

func newAccountRecoveryFixture(t *testing.T, count int) *accountRecoveryFixture {
	t.Helper()
	dir := t.TempDir()
	f := &accountRecoveryFixture{panes: make(map[string]tmux.Pane), specs: make(map[string]tmux.AgentLaunchSpec),
		started: make(map[string]int64), captures: make(map[string]string), active: "acct-active", now: time.Now().UTC()}
	var panes []tmux.Pane
	for i := 1; i <= count; i++ {
		paneID := testPaneID(t)
		f.paneIDs = append(f.paneIDs, paneID)
		pane := foPane(paneID, fmt.Sprintf("fosess__cc_%d", i))
		pane.PID += i
		pane.Index = i
		f.panes[pane.ID] = pane
		panes = append(panes, pane)
		f.started[pane.ID] = f.now.Add(-2 * time.Hour).UnixMilli()
		f.captures[pane.ID] = limitedCapture
		f.specs[pane.ID] = tmux.AgentLaunchSpec{Version: tmux.AgentLaunchSpecVersion, AgentType: tmux.AgentClaude,
			Command: "claude --model opus --dangerously-skip-permissions", Model: "opus"}
	}
	env := newFailoverTestEnv(t, []string{"claude"}, 30, panes, f.captures)
	fc := env.fc
	f.monitor = &AccountFailoverMonitor{checker: fc}
	fc.config = config.Default()
	fc.now = func() time.Time { return f.now }
	fc.getPanes = func(context.Context, string) ([]tmux.Pane, error) {
		var result []tmux.Pane
		for _, pane := range f.panes {
			result = append(result, pane)
		}
		return result, nil
	}
	fc.paneCwd = func(context.Context, string) (string, error) { return dir, nil }
	fc.readSpec = func(_ context.Context, id string) (*tmux.AgentLaunchSpec, error) {
		spec := f.specs[id]
		return &spec, nil
	}
	fc.readProviderState = func(string) (accountProviderState, error) { return f.provider, nil }
	fc.writeProviderWatermark = func(kind, provider, account string, at time.Time) error {
		if kind == watermarkTypeCaamProviderAttempt {
			f.provider.AttemptAt = at
		} else {
			if f.receiptError != nil {
				return f.receiptError
			}
			f.provider.ActivatedAt, f.provider.Account = at, account
		}
		return nil
	}
	fc.listAccounts = func(context.Context, string) ([]swarm.AccountInfo, error) {
		f.queried++
		if f.queryHook != nil {
			f.queryHook()
		}
		return []swarm.AccountInfo{{AccountName: "acct-active", IsActive: f.active == "acct-active"},
			{AccountName: "acct-alt", IsActive: f.active == "acct-alt"}}, nil
	}
	fc.activateAccount = func(ctx context.Context, _ string, _ string, preflight swarm.AccountActivationPreflight) (*swarm.RotationRecord, error) {
		if f.activationHook != nil {
			f.activationHook()
		}
		if err := preflight(ctx, &swarm.AccountInfo{AccountName: f.active, IsActive: true}); err != nil {
			return nil, err
		}
		f.activated++
		if f.activationError != nil {
			return nil, f.activationError
		}
		f.active = "acct-alt"
		return &swarm.RotationRecord{}, nil
	}
	fc.observeBinding = func(_ context.Context, _ string, _ string, pid int) (agentsession.GlobalCredentialBinding, error) {
		if f.bindingError != nil {
			return agentsession.GlobalCredentialBinding{}, f.bindingError
		}
		for id, pane := range f.panes {
			if pane.PID != pid {
				continue
			}
			nativeID := "11111111-1111-4111-8111-111111111111"
			if f.wrongConversation && pid > 2000 {
				nativeID = "22222222-2222-4222-8222-222222222222"
			}
			return agentsession.GlobalCredentialBinding{ProcessPID: pid + 10000, ProcessStartedAt: f.started[id], CredentialHome: "/home/test/.claude",
				Session: agentsession.BindingObservation{SessionID: nativeID, SourcePath: "/home/test/.claude/projects/session.jsonl"}}, nil
		}
		return agentsession.GlobalCredentialBinding{}, errors.New("process disappeared")
	}
	fc.restartPane = func(ctx context.Context, opts robot.RestartPaneOptions) (*robot.RestartPaneOutput, error) {
		if opts.Recovery.ExpectedSession != opts.Session || opts.Recovery.RevalidateBinding == nil {
			t.Fatal("native recovery omitted its original session or final binding verifier")
		}
		if f.restartHook != nil {
			f.restartHook()
		}
		if err := opts.Recovery.BeforeRespawn(ctx); err != nil {
			return nil, err
		}
		if f.respawnBoundaryHook != nil {
			f.respawnBoundaryHook()
		}
		if err := opts.Recovery.RevalidateBinding(ctx); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pane := f.panes[opts.Panes[0]]
		beforePID := pane.PID
		pane.PID += 2000
		f.panes[pane.ID] = pane
		f.started[pane.ID] = f.now.Add(time.Millisecond).UnixMilli()
		f.respawned++
		spec := f.specs[pane.ID]
		var err error
		spec.Command, err = agentsession.ResumeLaunchCommand(agentsession.ResumeProvider(string(spec.AgentType)), opts.Recovery.NativeSessionID, spec.Command, agentsession.ResumeLaunchOptions{})
		if err != nil {
			return nil, err
		}
		f.specs[pane.ID] = spec
		key := strconv.Itoa(pane.Index)
		return &robot.RestartPaneOutput{RobotResponse: robot.NewRobotResponse(true), Session: opts.Session, Restarted: []string{key},
			AgentRelaunched: map[string]bool{key: true}, AgentRelaunchStatus: map[string]robot.RestartAgentRelaunchStatus{key: robot.RestartAgentRelaunchReady},
			ProcessAlive: map[string]bool{key: true}, PaneShellPIDs: map[string]robot.RestartPanePIDs{key: {Before: beforePID, After: pane.PID}}}, nil
	}
	fc.recoverPane = fc.recoverLimitedPane
	return f
}

func TestAccountFailoverMonitorRechecksResidentScopeAtMutationBoundaries(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"unchanged", "inventory", "activation", "durable_attempt", "after_activation", "confirmation"} {
		t.Run(boundary, func(t *testing.T) {
			t.Parallel()
			f := newAccountRecoveryFixture(t, 1)
			fc := f.monitor.checker
			live, checks := true, 0
			fc.validateScope = func(context.Context) error {
				checks++
				if !live {
					return errors.New("original session was replaced")
				}
				return nil
			}
			switch boundary {
			case "inventory":
				f.queryHook = func() { live = false }
			case "activation":
				f.activationHook = func() { live = false }
			case "durable_attempt":
				write := fc.writeProviderWatermark
				fc.writeProviderWatermark = func(kind, provider, account string, at time.Time) error {
					err := write(kind, provider, account, at)
					if kind == watermarkTypeCaamProviderAttempt {
						live = false
					}
					return err
				}
			case "after_activation":
				f.queryHook = func() {
					if f.activated > 0 {
						live = false
					}
				}
			case "confirmation":
				observe := fc.observeBinding
				fc.observeBinding = func(ctx context.Context, agentType, workDir string, pid int) (agentsession.GlobalCredentialBinding, error) {
					proof, err := observe(ctx, agentType, workDir, pid)
					if f.respawned > 0 {
						live = false
					}
					return proof, err
				}
			}
			decisions := f.monitor.RunOnce(t.Context())
			if checks == 0 || len(decisions) != 1 {
				t.Fatalf("scope not checked: checks=%d decisions=%+v", checks, decisions)
			}
			if boundary == "unchanged" {
				if !decisions[0].ConversationRecovered || f.activated != 1 || f.respawned != 1 {
					t.Fatalf("valid session refused: %+v", decisions)
				}
				return
			}
			if decisions[0].ConversationRecovered {
				t.Fatalf("replacement reported recovered: %+v", decisions)
			}
			if boundary != "after_activation" && boundary != "confirmation" && (f.activated != 0 || f.respawned != 0) {
				t.Fatalf("replacement mutated credentials or pane: activated=%d respawned=%d %+v", f.activated, f.respawned, decisions)
			}
			if boundary == "after_activation" && (f.activated != 1 || f.respawned != 0 || !decisions[0].AccountActivated) {
				t.Fatalf("activation receipt or restart boundary incorrect: %+v", decisions)
			}
			if boundary == "confirmation" && (f.activated != 1 || f.respawned != 1 || live) {
				t.Fatalf("confirmation boundary was not exercised: activated=%d respawned=%d live=%v", f.activated, f.respawned, live)
			}
		})
	}
}

func TestNewAccountFailoverMonitorRequiresResidentScopeGuard(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Integrations.CAAM.AutoFailover = true
	opts := AccountFailoverOptions{Config: cfg, Targets: map[string]AccountFailoverTarget{testPaneID(t): {AgentType: "cc", ProjectDir: t.TempDir()}}}
	session := testSessionName(t, "rotation")
	if _, err := NewAccountFailoverMonitor(session, opts); err == nil {
		t.Fatal("resident monitor accepted without a session identity guard")
	}
	opts.ValidateScope = func(context.Context) error { return errors.New("replaced") }
	monitor, err := NewAccountFailoverMonitor(session, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer monitor.Close()
	if err := monitor.checker.validateRecoveryScope(t.Context()); err == nil {
		t.Fatal("resident guard was not retained")
	}
}

func TestAccountFailoverMonitorPreservesTrustedSafetySettings(t *testing.T) {
	t.Parallel()
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom=%v", custom), func(t *testing.T) {
			t.Parallel()
			f := newAccountRecoveryFixture(t, 1)
			cfg := f.monitor.checker.config
			cfg.Safety.ClaudePolicyHook = true
			cfg.Integrations.DCG.Enabled = false
			cfg.Integrations.RCH.Enabled = true
			cfg.Integrations.RCH.BinaryPath = filepath.Join(t.TempDir(), "rch")
			if err := os.WriteFile(cfg.Integrations.RCH.BinaryPath, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			settings := policy.ClaudeAgentLaunchSettings(cfg).Settings
			if settings == "" || !strings.Contains(settings, "rch") {
				t.Fatalf("missing integrations: %s", settings)
			}
			if custom {
				settings = `{"apiKeyHelper":"external"}`
			}
			for id, spec := range f.specs {
				spec.Command += " --settings " + tmux.ShellQuote(settings)
				f.specs[id] = spec
			}
			decisions := f.monitor.RunOnce(t.Context())
			if custom {
				if f.activated != 0 || f.respawned != 0 {
					t.Fatalf("custom credentials rotated: %+v", decisions)
				}
				return
			}
			if len(decisions) != 1 || !decisions[0].ConversationRecovered || f.activated != 1 || f.respawned != 1 {
				t.Fatalf("trusted recovery failed: %+v", decisions)
			}
			for _, spec := range f.specs {
				if !strings.Contains(spec.Command, tmux.ShellQuote(settings)) || strings.Count(spec.Command, "--resume") != 1 {
					t.Fatalf("recovery dropped hooks: %s", spec.Command)
				}
			}
		})
	}
}

func TestAccountFailoverMonitorRecoversSiblingsWithoutRepeatedGlobalActivation(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 2)
	decisions := f.monitor.RunOnce(t.Context())
	if len(decisions) != 2 || f.activated != 1 || f.respawned != 2 {
		t.Fatalf("decisions=%+v activated=%d respawned=%d", decisions, f.activated, f.respawned)
	}
	if !decisions[0].AccountActivated || !decisions[0].ConversationRecovered || decisions[1].AccountActivated ||
		decisions[1].AccountActivationAttempted || !decisions[1].ConversationRecovered {
		t.Fatalf("incorrect recovery receipts: %+v", decisions)
	}
	for _, spec := range f.specs {
		if !strings.Contains(spec.Command, "--model opus") || strings.Count(spec.Command, "--resume") != 1 {
			t.Fatalf("launch settings not preserved: %s", spec.Command)
		}
	}
}

func TestAccountFailoverMonitorDeclinesStaleAndUnprovenRecovery(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"pane_replaced_during_query", "working_after_query", "owned_jobs_after_query", "owned_jobs_before_action", "owned_jobs_at_activation_boundary", "owned_jobs_after_activation", "binding_changes_during_query", "binding_changes_before_action", "account_changes_before_action", "binding_changes_at_activation_boundary", "account_changes_at_activation_boundary", "profile", "omitted_environment", "receipt_storage_failure", "activation_failure", "provider_storage_failure", "new_process_after_receipt", "active_receipt_mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			f := newAccountRecoveryFixture(t, 1)
			paneID := f.paneIDs[0]
			switch scenario {
			case "pane_replaced_during_query":
				f.queryHook = func() {
					if f.queried == 2 {
						pane := f.panes[paneID]
						pane.PID++
						f.panes[paneID] = pane
					}
				}
			case "working_after_query":
				f.queryHook = func() {
					if f.queried == 2 {
						f.captures[paneID] = limitedWorkingCapture
					}
				}
			case "owned_jobs_after_query":
				f.queryHook = func() {
					if f.queried == 2 {
						f.captures[paneID] = limitedCapture + "1 shell · ↓ to manage\n"
					}
				}
			case "owned_jobs_before_action":
				f.restartHook = func() { f.captures[paneID] = limitedCapture + "1 shell · ↓ to manage\n" }
			case "owned_jobs_at_activation_boundary":
				f.activationHook = func() { f.captures[paneID] = limitedCapture + "1 shell · ↓ to manage\n" }
			case "owned_jobs_after_activation":
				f.queryHook = func() {
					if f.queried == 3 {
						f.captures[paneID] = limitedCapture + "1 shell · ↓ to manage\n"
					}
				}
			case "binding_changes_before_action":
				f.restartHook = func() { f.started[paneID]++ }
			case "binding_changes_during_query":
				f.queryHook = func() {
					if f.queried == 2 {
						f.started[paneID]++
					}
				}
			case "account_changes_before_action":
				f.restartHook = func() { f.active = "acct-alt" }
			case "binding_changes_at_activation_boundary":
				f.activationHook = func() { f.started[paneID]++ }
			case "account_changes_at_activation_boundary":
				f.activationHook = func() { f.active = "acct-alt" }
			case "profile":
				spec := f.specs[paneID]
				spec.CAAMProfile = "pinned-launch"
				f.specs[paneID] = spec
			case "omitted_environment":
				spec := f.specs[paneID]
				spec.OmittedEnv = []string{"SECRET"}
				f.specs[paneID] = spec
			case "receipt_storage_failure":
				f.receiptError = errors.New("read-only runtime store")
			case "activation_failure":
				f.activationError = errors.New("activation failed")
			case "provider_storage_failure":
				f.monitor.checker.readProviderState = func(string) (accountProviderState, error) { return accountProviderState{}, errors.New("unavailable") }
			case "new_process_after_receipt":
				f.active = "acct-alt"
				f.provider = accountProviderState{AttemptAt: f.now.Add(-time.Minute), ActivatedAt: f.now.Add(-time.Minute), Account: "acct-alt"}
				f.started[paneID] = f.now.UnixMilli()
			case "active_receipt_mismatch":
				f.provider = accountProviderState{AttemptAt: f.now.Add(-time.Minute), ActivatedAt: f.now.Add(-time.Minute), Account: "acct-alt"}
			}
			decisions := f.monitor.RunOnce(t.Context())
			if len(decisions) != 1 || decisions[0].ConversationRecovered || f.respawned != 0 {
				t.Fatalf("unproven recovery acted: %+v; respawned=%d", decisions, f.respawned)
			}
			wantActivations := 0
			if scenario == "activation_failure" || scenario == "receipt_storage_failure" || scenario == "owned_jobs_after_activation" {
				wantActivations = 1
			}
			if f.activated != wantActivations {
				t.Fatalf("activated=%d want=%d; decision=%+v", f.activated, wantActivations, decisions)
			}
			if f.provider.Account != "" && (scenario == "activation_failure" || scenario == "receipt_storage_failure") {
				t.Fatalf("failed action wrote successful receipt: %+v", f.provider)
			}
		})
	}
}

func TestAccountFailoverMonitorFailedActivationBlocksSiblingAttempts(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 2)
	f.activationError = errors.New("activation failed")
	decisions := f.monitor.RunOnce(t.Context())
	if len(decisions) != 2 || f.activated != 1 || f.respawned != 0 || decisions[1].DeclineReason != "provider_cooldown" {
		t.Fatalf("failed provider was retried: %+v activated=%d respawned=%d", decisions, f.activated, f.respawned)
	}
}

func TestAccountFailoverMonitorRetriesTransientProofWithoutBurningCooldown(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 1)
	f.bindingError = errors.New("main transcript is temporarily closed")
	decisions := f.monitor.RunOnce(t.Context())
	if len(decisions) != 1 || decisions[0].DeclineReason != "native_binding_unverified" || f.activated != 0 {
		t.Fatalf("unexpected initial refusal: %+v", decisions)
	}
	f.bindingError = nil
	decisions = f.monitor.RunOnce(t.Context())
	if len(decisions) != 1 || !decisions[0].ConversationRecovered || f.activated != 1 {
		t.Fatalf("transient proof failure burned the cooldown: %+v", decisions)
	}
}

func TestAccountFailoverMonitorDefersOwnedJobsWithoutBurningCooldown(t *testing.T) {
	t.Parallel()
	// Full AccountFailoverMonitor recovery lifecycle with Claude alias.
	t.Run("claude_full_recovery", func(t *testing.T) {
		t.Parallel()
		f := newAccountRecoveryFixture(t, 1)
		paneID := f.paneIDs[0]
		pane := f.panes[paneID]
		pane.Type = "claude" // Stored metadata may use a provider alias.
		f.panes[paneID] = pane
		f.captures[paneID] = limitedCapture + "⏵⏵ bypass permissions on · 1 shell, 1 monitor · ↓ to manage\n"

		decisions := f.monitor.RunOnce(t.Context())
		if len(decisions) != 1 || decisions[0].DeclineReason != "working" || f.activated != 0 || f.respawned != 0 || f.queried != 0 {
			t.Fatalf("owned jobs reached account recovery: decisions=%+v activated=%d respawned=%d queried=%d", decisions, f.activated, f.respawned, f.queried)
		}
		if !f.provider.AttemptAt.IsZero() || f.provider.Account != "" {
			t.Fatalf("owned-job refusal wrote a provider attempt: %+v", f.provider)
		}

		// The newest footer clears the jobs, but the provider remains limited.
		// Recovery must be eligible immediately, without waiting out a cooldown.
		f.captures[paneID] += "⏵⏵ bypass permissions on\n"
		decisions = f.monitor.RunOnce(t.Context())
		if len(decisions) != 1 || !decisions[0].ConversationRecovered || !decisions[0].AccountActivated || f.activated != 1 || f.respawned != 1 {
			t.Fatalf("finished jobs did not release account recovery: decisions=%+v activated=%d respawned=%d", decisions, f.activated, f.respawned)
		}
	})

	// Owned jobs defer recovery. Once clear, Codex may recover; Antigravity
	// still requires native binding/resume support before any account switch.
	for _, tc := range []struct {
		name        string
		provider    string
		paneTitle   string
		agentType   tmux.AgentType
		busyFooter  string
		clearFooter string
	}{
		{
			name:        "codex",
			provider:    "openai",
			paneTitle:   "fosess__cod_1",
			agentType:   "codex",
			busyFooter:  "• Estimating brief wait time (5m 41s • esc to interrupt) · 2 background terminals ru…\n› Ask Codex to do anything\n",
			clearFooter: "› Ask Codex to do anything\n? for shortcuts\n",
		},
		{
			name:        "antigravity",
			provider:    "antigravity",
			paneTitle:   "fosess__agy_1",
			agentType:   "antigravity",
			busyFooter:  ">\n? for shortcuts   auto · Gemini 4 Neon · xhigh · 1 task(s) · /tasks\n",
			clearFooter: ">\n? for shortcuts   auto · Gemini 4 Neon · xhigh\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paneID := testPaneID(t)
			pane := foPane(paneID, tc.paneTitle)
			pane.Type = tc.agentType
			captures := map[string]string{paneID: limitedCapture + tc.busyFooter}
			env := newFailoverTestEnv(t, []string{tc.provider}, 30, []tmux.Pane{pane}, captures)

			decisions := env.fc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].DeclineReason != "working" || len(env.switched) != 0 || len(env.queried) != 0 {
				t.Fatalf("owned jobs reached failover for %s: decisions=%+v switched=%v queried=%v", tc.name, decisions, env.switched, env.queried)
			}

			captures[paneID] = limitedCapture + tc.clearFooter
			decisions = env.fc.runOnce(t.Context())
			if tc.agentType.Canonical() == tmux.AgentAntigravity {
				if len(decisions) != 1 || decisions[0].DeclineReason != "unsupported_provider" || len(env.switched) != 0 || len(env.queried) != 0 {
					t.Fatalf("unsupported provider reached failover after jobs cleared: decisions=%+v switched=%v queried=%v", decisions, env.switched, env.queried)
				}
				return
			}
			if len(decisions) != 1 || !decisions[0].AccountActivated || len(env.switched) != 1 {
				t.Fatalf("cleared jobs did not release failover for %s: decisions=%+v switched=%v", tc.name, decisions, env.switched)
			}
		})
	}
}

func TestAccountFailoverMonitorRechecksOwnedJobsAfterDurableReservations(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"activation_watermark", "reused_account_claim"} {
		t.Run(boundary, func(t *testing.T) {
			t.Parallel()
			f := newAccountRecoveryFixture(t, 1)
			fc := f.monitor.checker
			paneID := f.paneIDs[0]
			busy := limitedCapture + "1 shell · ↓ to manage\n"
			if boundary == "activation_watermark" {
				write := fc.writeProviderWatermark
				fc.writeProviderWatermark = func(kind, provider, account string, at time.Time) error {
					err := write(kind, provider, account, at)
					if kind == watermarkTypeCaamProviderAttempt {
						f.captures[paneID] = busy
					}
					return err
				}
			} else {
				f.active = "acct-alt"
				f.provider = accountProviderState{AttemptAt: f.now.Add(-time.Minute), ActivatedAt: f.now.Add(-time.Minute), Account: "acct-alt"}
				claim := fc.claimSwitch
				fc.claimSwitch = func(scope, provider string, at time.Time, observed *time.Time) bool {
					claimed := claim(scope, provider, at, observed)
					if claimed {
						f.captures[paneID] = busy
					}
					return claimed
				}
			}

			decisions := f.monitor.RunOnce(t.Context())
			if len(decisions) != 1 || decisions[0].AccountActivationAttempted || decisions[0].ConversationRecovered || f.activated != 0 || f.respawned != 0 {
				t.Fatalf("late jobs crossed mutation boundary: decisions=%+v activated=%d respawned=%d", decisions, f.activated, f.respawned)
			}
			if f.provider.AttemptAt.IsZero() || (boundary == "activation_watermark" && f.provider.Account != "") || (boundary == "reused_account_claim" && f.provider.Account != "acct-alt") {
				t.Fatalf("late refusal corrupted provider reservation or receipt: %+v", f.provider)
			}

			// A reservation made before discovering new work stays claimed.
			// Removing it could overwrite another coordinator's durable state.
			f.captures[paneID] = limitedCapture
			decisions = f.monitor.RunOnce(t.Context())
			if len(decisions) != 1 || decisions[0].DeclineReason != "cooldown" || f.activated != 0 || f.respawned != 0 {
				t.Fatalf("late refusal released a claimed cooldown: decisions=%+v activated=%d respawned=%d", decisions, f.activated, f.respawned)
			}
		})
	}
}

func TestAccountFailoverMonitorActualFailedAttemptConsumesPaneCooldown(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 1)
	f.activationError = errors.New("activation failed")
	first := f.monitor.RunOnce(t.Context())
	if len(first) != 1 || !first[0].AccountActivationAttempted {
		t.Fatalf("attempt was not reported: %+v", first)
	}
	f.activationError = nil
	second := f.monitor.RunOnce(t.Context())
	if len(second) != 1 || second[0].DeclineReason != "cooldown" || f.activated != 1 {
		t.Fatalf("actual failure was retried: %+v activations=%d", second, f.activated)
	}
}

func TestAccountFailoverMonitorRechecksNativeBindingAfterFinalAccountQuery(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 1)
	f.queryHook = func() {
		if f.respawned > 0 {
			f.wrongConversation = true
		}
	}
	decisions := f.monitor.RunOnce(t.Context())
	if len(decisions) != 1 || decisions[0].ConversationRecovered || !decisions[0].AccountActivated || f.respawned != 1 {
		t.Fatalf("stale native proof reported recovery: %+v", decisions)
	}
}

func TestAccountFailoverMonitorRevalidatesNativeChildAtRespawn(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"stable", "process-pid", "process-start", "conversation", "source", "credential-home", "unverified", "cancel", "changed-during-policy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newAccountRecoveryFixture(t, 1)
			fc := f.monitor.checker
			paneID := f.paneIDs[0]
			originalPane, originalSpec := f.panes[paneID], f.specs[paneID]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			atBoundary, policyObserved := false, false
			bindingChecks, claims := 0, 0
			claim := fc.claimSwitch
			fc.claimSwitch = func(scope, provider string, at time.Time, observed *time.Time) bool {
				claims++
				return claim(scope, provider, at, observed)
			}
			f.respawnBoundaryHook = func() {
				if f.activated != 1 {
					t.Fatal("fixture did not reach the post-activation respawn boundary")
				}
				atBoundary = true
			}
			guard := fc.guardSwitch
			fc.guardSwitch = func(checkCtx context.Context, pane tmux.Pane, provider string) error {
				if atBoundary && f.respawned == 0 {
					policyObserved = true
					if mode == "changed-during-policy" {
						f.started[paneID]++
					}
				}
				return guard(checkCtx, pane, provider)
			}
			observe := fc.observeBinding
			fc.observeBinding = func(checkCtx context.Context, kind, dir string, pid int) (agentsession.GlobalCredentialBinding, error) {
				binding, err := observe(checkCtx, kind, dir, pid)
				if !atBoundary || f.respawned != 0 {
					return binding, err
				}
				bindingChecks++
				if checkCtx != ctx || !policyObserved || pid != originalPane.PID {
					t.Fatal("final native proof preceded policy reads or lost its caller/parent binding")
				}
				switch mode {
				case "process-pid":
					binding.ProcessPID++
				case "process-start":
					binding.ProcessStartedAt++
				case "conversation":
					binding.Session.SessionID = "22222222-2222-4222-8222-222222222222"
				case "source":
					binding.Session.SourcePath += ".replacement"
				case "credential-home":
					binding.CredentialHome += "/replacement"
				case "unverified":
					return agentsession.GlobalCredentialBinding{}, errors.New("native child proof unavailable")
				case "cancel":
					cancel()
				}
				return binding, err
			}
			decisions := f.monitor.RunOnce(ctx)
			if len(decisions) != 1 || f.activated != 1 || claims != 1 || bindingChecks != 1 {
				t.Fatalf("final proof was missing or repeated activation/claim: decisions=%+v activations=%d claims=%d proofs=%d", decisions, f.activated, claims, bindingChecks)
			}
			decision := decisions[0]
			wantRecovered := mode == "stable"
			if decision.ConversationRecovered != wantRecovered || !decision.AccountActivated || !decision.AccountActivationAttempted {
				t.Fatalf("final native proof lost activation evidence or promoted uncertainty: %+v", decision)
			}
			wantState := rotation.StateFailedRecoverable
			if wantRecovered {
				wantState = rotation.StateIdle
				if f.respawned != 1 {
					t.Fatalf("stable child was not recovered: %+v", decision)
				}
			} else if f.respawned != 0 || f.panes[paneID].PID != originalPane.PID || f.specs[paneID].Command != originalSpec.Command {
				t.Fatalf("changed child caused pane or saved-launch mutation: decision=%+v respawned=%d", decision, f.respawned)
			}
			if snapshot, ok := fc.lifecycle.Snapshot(paneID); !ok || snapshot.State != wantState {
				t.Fatalf("final proof outcome was not retained: snapshot=%+v exists=%t", snapshot, ok)
			}
			if _, ok := fc.lastSwitchAt(fc.cooldownScope(originalPane)); !ok || f.provider.AttemptAt.IsZero() || f.provider.ActivatedAt.IsZero() {
				t.Fatal("final proof discarded the activation receipt or claimed cooldown")
			}
		})
	}
}

func TestAccountFailoverMonitorRequiresNativeProofAfterReady(t *testing.T) {
	t.Parallel()
	f := newAccountRecoveryFixture(t, 1)
	f.wrongConversation = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	origObserve := f.monitor.checker.observeBinding
	postRespawnChecks := 0
	f.monitor.checker.observeBinding = func(observeCtx context.Context, agentType, dir string, pid int) (agentsession.GlobalCredentialBinding, error) {
		binding, err := origObserve(observeCtx, agentType, dir, pid)
		if f.respawned > 0 {
			postRespawnChecks++
			cancel()
		}
		return binding, err
	}
	decisions := f.monitor.RunOnce(ctx)
	if len(decisions) != 1 || !decisions[0].AccountActivated || decisions[0].ConversationRecovered || f.respawned != 1 || postRespawnChecks < 1 {
		t.Fatalf("readiness was mistaken for native conversation recovery: %+v (postRespawnChecks=%d)", decisions, postRespawnChecks)
	}
}

func TestAccountFailoverMonitorConfirmsCanceledRecoveryUnderProviderLock(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{
		"recovered", "success-before-cancel", "cancel-during-confirmation", "no-caller-cancellation", "generic-error", "executor-error", "failed-pane",
		"unverified-pid", "unknown-agent", "dead-agent", "unexpected-pane",
		"replacement-changed", "account-changed", "conversation-changed",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			count := 2
			if mode == "no-caller-cancellation" {
				count = 1
			}
			f := newAccountRecoveryFixture(t, count)
			fc := f.monitor.checker
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			locked, unlocks, confirmations := false, 0, 0
			fc.lockProvider = func(context.Context, string) (func(), error) {
				if locked {
					t.Fatal("provider lock acquired twice")
				}
				locked = true
				return func() { locked = false; unlocks++ }, nil
			}
			observe := fc.observeBinding
			fc.observeBinding = func(observeCtx context.Context, kind, dir string, pid int) (agentsession.GlobalCredentialBinding, error) {
				if f.respawned > 0 {
					confirmations++
					if mode == "cancel-during-confirmation" {
						cancel()
					}
					if !locked || observeCtx.Err() != nil {
						t.Fatalf("native confirmation lost its provider lock or inherited cancellation: locked=%t err=%v", locked, observeCtx.Err())
					}
					if deadline, ok := observeCtx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
						t.Fatal("native confirmation must have its own bounded deadline")
					}
				}
				return observe(observeCtx, kind, dir, pid)
			}
			restart := fc.restartPane
			fc.restartPane = func(restartCtx context.Context, opts robot.RestartPaneOptions) (*robot.RestartPaneOutput, error) {
				if restartCtx != ctx || !locked {
					t.Fatal("activation and teardown lost the caller context or provider lock")
				}
				out, err := restart(restartCtx, opts)
				if err != nil {
					return out, err
				}
				key := out.Restarted[0]
				out.Session = opts.Session
				out.ProcessAlive = map[string]bool{key: true}
				out.AgentRelaunchStatus = map[string]robot.RestartAgentRelaunchStatus{key: robot.RestartAgentRelaunchReady}
				out.RobotResponse = robot.NewErrorResponse(context.Canceled, robot.ErrCodeTimeout, "caller canceled after the owned replacement recovered")
				if mode != "no-caller-cancellation" && mode != "cancel-during-confirmation" {
					cancel()
				}
				switch mode {
				case "success-before-cancel", "cancel-during-confirmation":
					out.RobotResponse = robot.NewRobotResponse(true)
				case "generic-error":
					out.RobotResponse = robot.NewErrorResponse(errors.New("unrelated restart failure"), robot.ErrCodeInternalError, "inspect")
				case "executor-error":
					return out, context.Canceled
				case "failed-pane":
					out.Failed = []robot.RestartError{{Pane: key, Reason: "respawn ownership is unknown"}}
				case "unverified-pid":
					pids := out.PaneShellPIDs[key]
					pids.After = 0
					out.PaneShellPIDs[key] = pids
				case "unknown-agent":
					out.AgentRelaunchStatus[key] = robot.RestartAgentRelaunchUnknown
				case "dead-agent":
					out.ProcessAlive[key] = false
				case "unexpected-pane":
					out.Restarted = []string{"999.999"}
				case "replacement-changed":
					pane := f.panes[opts.Panes[0]]
					pane.PID++
					f.panes[pane.ID] = pane
				case "account-changed":
					f.active = "acct-active"
				case "conversation-changed":
					f.queryHook = func() { f.wrongConversation = true }
				}
				return out, nil
			}
			decisions := f.monitor.RunOnce(ctx)
			if len(decisions) != 1 || f.activated != 1 || f.respawned != 1 || locked || unlocks != 1 {
				t.Fatalf("canceled recovery started another target or leaked its lock: decisions=%+v activated=%d respawned=%d locked=%t unlocks=%d", decisions, f.activated, f.respawned, locked, unlocks)
			}
			decision := decisions[0]
			wantRecovered := mode == "recovered" || mode == "success-before-cancel" || mode == "cancel-during-confirmation"
			if decision.ConversationRecovered != wantRecovered || !decision.AccountActivated || !decision.AccountActivationAttempted {
				t.Fatalf("canceled recovery lost confirmed evidence or promoted uncertainty: mode=%s decision=%+v", mode, decision)
			}
			wantState := rotation.StateFailedRecoverable
			if wantRecovered {
				wantState = rotation.StateIdle
				if confirmations < 2 || decision.Action != "recovered" {
					t.Fatalf("canceled recovery skipped independent native confirmation: confirmations=%d decision=%+v", confirmations, decision)
				}
			}
			if snapshot, ok := fc.lifecycle.Snapshot(decision.PaneID); !ok || snapshot.State != wantState {
				t.Fatalf("lifecycle discarded recovery evidence: snapshot=%+v exists=%t want=%s", snapshot, ok, wantState)
			}
			if _, ok := fc.lastSwitchAt(fc.cooldownScope(f.panes[decision.PaneID])); !ok || f.provider.AttemptAt.IsZero() || f.provider.ActivatedAt.IsZero() {
				t.Fatal("cancellation discarded the durable activation or pane cooldown")
			}
		})
	}
}

func TestAccountFailoverProviderLockAndReceiptAreIndependentOfSelectedConfig(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("global recovery uses Linux process proof")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := accountFailoverStatePath()
	if err != nil || path != filepath.Join(os.Getenv("HOME"), ".config", "ntm", "state.db") {
		t.Fatalf("global path=%q err=%v", path, err)
	}
	release, err := acquireFailoverProviderLock(t.Context(), "claude")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	t.Setenv("NTM_CONFIG", filepath.Join(t.TempDir(), "different.toml"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if duplicate, err := acquireFailoverProviderLock(ctx, "claude"); err == nil {
		duplicate()
		t.Fatal("different config bypassed the global credential lock")
	}
	other, err := acquireFailoverProviderLock(t.Context(), "openai")
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	again, err := acquireFailoverProviderLock(t.Context(), "claude")
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestAccountFailoverMonitorReusesDurableReceiptAcrossSessions(t *testing.T) {
	t.Parallel()
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	attachStore := func(f *accountRecoveryFixture) {
		fc := f.monitor.checker
		fc.store = store
		fc.storeOnce.Do(func() {})
		fc.readProviderState = fc.storedProviderState
		fc.writeProviderWatermark = fc.storeProviderWatermark
	}
	first := newAccountRecoveryFixture(t, 1)
	attachStore(first)
	if decisions := first.monitor.RunOnce(t.Context()); len(decisions) != 1 || !decisions[0].ConversationRecovered || first.activated != 1 {
		t.Fatalf("initial activation failed: %+v", decisions)
	}
	second := newAccountRecoveryFixture(t, 1)
	second.monitor.checker.session = "another-session"
	second.active = "acct-alt"
	second.now = first.now.Add(time.Minute)
	attachStore(second)
	decisions := second.monitor.RunOnce(t.Context())
	if len(decisions) != 1 || !decisions[0].ConversationRecovered || decisions[0].AccountActivated || second.activated != 0 {
		t.Fatalf("new session did not reuse the durable successful activation: %+v", decisions)
	}
	attempt, err := store.GetWatermark(watermarkTypeCaamProviderAttempt, "claude")
	if err != nil || attempt == nil || attempt.LastTs == nil || !attempt.LastTs.Equal(first.now) {
		t.Fatalf("sibling moved the provider attempt cooldown: %+v err=%v", attempt, err)
	}
	receipt, err := store.GetWatermark(watermarkTypeCaamProviderActivated, "claude")
	if err != nil || receipt == nil || receipt.Consumer != "acct-alt" {
		t.Fatalf("successful activation receipt=%+v err=%v", receipt, err)
	}
}

// TestFailoverChecker_DecisionTable exercises the trigger over
// (limited x allow-list x horizon x working x cooldown x alternate-available)
// with fake captures and a stub caam responder.
func TestFailoverChecker_DecisionTable(t *testing.T) {
	t.Parallel()
	// Fixed 'now' at 22:00 local: "resets at 3:00 am" is 5h away (beyond a
	// 30-minute horizon).
	nightNow := time.Date(2026, 8, 15, 22, 0, 0, 0, time.Local)
	// 02:45 local: "resets at 3:00 am" is 15 minutes away (within horizon).
	preDawnNow := time.Date(2026, 8, 15, 2, 45, 0, 0, time.Local)

	cases := []struct {
		name          string
		providers     []string
		horizonMin    int
		capture       string
		now           time.Time
		cooldownAgo   time.Duration // >0 seeds a prior switch this long ago
		noAlternate   bool
		listErr       error
		guardErr      error
		caamDown      bool
		switchFails   bool
		wantAction    string // "" = no decision at all
		wantDecline   string // prefix match
		wantPublished int
		wantSwitches  int
	}{
		{
			name: "not limited produces no decision", providers: []string{"claude"},
			horizonMin: 30, capture: failoverIdleCapture, now: nightNow,
			wantAction: "", wantPublished: 0,
		},
		{
			name: "provider not allow-listed declines", providers: []string{"openai"},
			horizonMin: 30, capture: limitedCapture, now: nightNow,
			wantAction: "declined", wantDecline: "provider_not_allowlisted", wantPublished: 1,
		},
		{
			name: "empty allow-list declines (doubly opt-in)", providers: nil,
			horizonMin: 30, capture: limitedCapture, now: nightNow,
			wantAction: "declined", wantDecline: "provider_not_allowlisted", wantPublished: 1,
		},
		{
			name: "working pane declines", providers: []string{"claude"},
			horizonMin: 30, capture: limitedWorkingCapture, now: nightNow,
			wantAction: "declined", wantDecline: "working", wantPublished: 1,
		},
		{
			name: "recent auto-switch declines (cooldown)", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, cooldownAgo: 20 * time.Minute,
			wantAction: "declined", wantDecline: "cooldown", wantPublished: 1,
		},
		{
			name: "cooldown expired proceeds", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, cooldownAgo: 2 * time.Hour,
			wantAction: "recovered", wantPublished: 1, wantSwitches: 1,
		},
		{
			name: "reset within horizon declines (wait seconds)", providers: []string{"claude"},
			horizonMin: 30, capture: limitedSoonCapture, now: nightNow,
			wantAction: "declined", wantDecline: "reset_within_horizon:", wantPublished: 1,
		},
		{
			name: "reset beyond horizon proceeds (wait seconds)", providers: []string{"claude"},
			horizonMin: 30, capture: limitedLongWaitCapture, now: nightNow,
			wantAction: "recovered", wantPublished: 1, wantSwitches: 1,
		},
		{
			name: "clock reset hint within horizon declines", providers: []string{"claude"},
			horizonMin: 30, capture: limitedClockCapture, now: preDawnNow,
			wantAction: "declined", wantDecline: "reset_within_horizon:", wantPublished: 1,
		},
		{
			name: "clock reset hint beyond horizon proceeds", providers: []string{"claude"},
			horizonMin: 30, capture: limitedClockCapture, now: nightNow,
			wantAction: "recovered", wantPublished: 1, wantSwitches: 1,
		},
		{
			name: "unparseable reset hint treated as beyond horizon", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow,
			wantAction: "recovered", wantPublished: 1, wantSwitches: 1,
		},
		{
			name: "horizon zero fails over on any detected limit", providers: []string{"claude"},
			horizonMin: 0, capture: limitedSoonCapture, now: nightNow,
			wantAction: "recovered", wantPublished: 1, wantSwitches: 1,
		},
		{
			name: "caam unavailable degrades silently", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, caamDown: true,
			wantAction: "declined", wantDecline: "caam_unavailable", wantPublished: 0,
		},
		{
			name: "rotation safety guard refusal declines", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow,
			guardErr:   swarm.ErrRotationBlocked,
			wantAction: "declined", wantDecline: "rotation_blocked", wantPublished: 1,
		},
		{
			name: "caam query failure declines (fail closed)", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, listErr: errors.New("caam exploded"),
			wantAction: "declined", wantDecline: "caam_query_failed", wantPublished: 1,
		},
		{
			name: "no alternate account declines", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, noAlternate: true,
			wantAction: "declined", wantDecline: "no_alternate_account", wantPublished: 1,
		},
		{
			name: "switch failure is reported", providers: []string{"claude"},
			horizonMin: 30, capture: limitedCapture, now: nightNow, switchFails: true,
			wantAction: "recovery_failed", wantPublished: 1, wantSwitches: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			paneID := testPaneID(t)
			pane := foPane(paneID, "fosess__cc_1")
			env := newFailoverTestEnv(t, tc.providers, tc.horizonMin,
				[]tmux.Pane{pane}, map[string]string{paneID: tc.capture})
			env.fc.now = func() time.Time { return tc.now }
			if tc.cooldownAgo > 0 {
				env.watermark["fosess:fosess__cc_1"] = tc.now.Add(-tc.cooldownAgo)
			}
			if tc.caamDown {
				env.fc.caamAvailable = func() bool { return false }
			}
			if tc.listErr != nil {
				env.fc.listAccounts = func(context.Context, string) ([]swarm.AccountInfo, error) { return nil, tc.listErr }
			}
			if tc.guardErr != nil {
				env.fc.guardSwitch = func(context.Context, tmux.Pane, string) error { return tc.guardErr }
			}
			if tc.noAlternate {
				env.fc.listAccounts = func(_ context.Context, provider string) ([]swarm.AccountInfo, error) {
					return []swarm.AccountInfo{
						{Provider: provider, AccountName: "acct-active", IsActive: true},
						{Provider: provider, AccountName: "acct-cool", RateLimited: true},
					}, nil
				}
			}
			if tc.switchFails {
				env.fc.recoverPane = func(_ context.Context, _ tmux.Pane, provider string, request accountRecoveryRequest) (accountRecoveryOutcome, error) {
					if !env.fc.claimSwitch(request.Scope, provider, env.fc.now(), request.ObservedSwitch) {
						return accountRecoveryOutcome{}, &accountRecoveryDecline{reason: "cooldown"}
					}
					env.switched = append(env.switched, provider+":"+request.Account)
					return accountRecoveryOutcome{ActivationAttempted: true}, errors.New("activate failed")
				}
			}

			decisions := env.fc.runOnce(t.Context())
			for _, d := range decisions {
				t.Logf("decision: %+v", d)
			}

			if tc.wantAction == "" {
				if len(decisions) != 0 {
					t.Fatalf("decisions = %+v, want none", decisions)
				}
				if len(env.published) != 0 {
					t.Fatalf("published = %+v, want none", env.published)
				}
				return
			}

			if len(decisions) != 1 {
				t.Fatalf("got %d decisions, want 1: %+v", len(decisions), decisions)
			}
			d := decisions[0]
			if d.Action != tc.wantAction {
				t.Fatalf("action = %q, want %q (decision %+v)", d.Action, tc.wantAction, d)
			}
			if tc.wantDecline != "" && !strings.HasPrefix(d.DeclineReason, tc.wantDecline) {
				t.Fatalf("decline reason = %q, want prefix %q", d.DeclineReason, tc.wantDecline)
			}
			if len(env.switched) != tc.wantSwitches {
				t.Fatalf("switch calls = %v, want %d", env.switched, tc.wantSwitches)
			}
			if len(env.published) != tc.wantPublished {
				t.Fatalf("published %d records, want %d: %+v", len(env.published), tc.wantPublished, env.published)
			}

			// Evidence invariants on every published record.
			for _, rec := range env.published {
				if rec.Action != "caam_failover" || rec.Session != "fosess" ||
					rec.Source != "coordinator.caam_failover" {
					t.Errorf("published record identity = %+v", rec)
				}
				if !strings.Contains(rec.MessagePreview, "provider=") ||
					!strings.Contains(rec.MessagePreview, "banner=") ||
					!strings.Contains(rec.MessagePreview, "reset_hint=") ||
					!strings.Contains(rec.MessagePreview, "account=") {
					t.Errorf("published evidence missing fields: %q", rec.MessagePreview)
				}
			}

			if tc.wantAction == "recovered" {
				if d.ChosenAccount != "acct-alt" {
					t.Errorf("chosen account = %q, want acct-alt", d.ChosenAccount)
				}
				if d.PrevAccount != "acct-active" {
					t.Errorf("previous account = %q, want acct-active", d.PrevAccount)
				}
				if d.Banner == "" {
					t.Error("banner evidence is empty on a switch")
				}
				// The attempt must start the per-pane cooldown.
				if at, ok := env.watermark["fosess:fosess__cc_1"]; !ok || !at.Equal(tc.now) {
					t.Errorf("cooldown watermark = %v (ok=%v), want %v", at, ok, tc.now)
				}
				if env.published[0].ReasonCode != "caam_failover_recovery" {
					t.Errorf("reason code = %q", env.published[0].ReasonCode)
				}
			}
			if tc.wantAction == "recovery_failed" {
				if env.published[0].Severity != robot.SeverityWarning {
					t.Errorf("switch failure severity = %q, want warning", env.published[0].Severity)
				}
				// Failed attempts start the cooldown too (no hammering caam).
				if _, ok := env.watermark["fosess:fosess__cc_1"]; !ok {
					t.Error("failed switch attempt did not start the cooldown")
				}
			}
			if tc.wantAction == "declined" {
				if len(env.published) == 1 {
					rec := env.published[0]
					if rec.ReasonCode != "caam_failover_declined" || !rec.Blocked {
						t.Errorf("decline record = %+v", rec)
					}
				}
				if len(env.switched) != 0 {
					t.Errorf("declined decision still switched: %v", env.switched)
				}
			}
		})
	}
}

// TestFailoverChecker_NeverSwitchesWithoutVerifiedAlternate pins the
// verification invariant: the switch seam must never fire when the caam
// query fails or returns no usable alternate.
func TestFailoverChecker_NeverSwitchesWithoutVerifiedAlternate(t *testing.T) {
	t.Parallel()
	paneID := testPaneID(t)
	pane := foPane(paneID, "fosess__cc_1")
	env := newFailoverTestEnv(t, []string{"claude"}, 30,
		[]tmux.Pane{pane}, map[string]string{paneID: limitedCapture})
	env.fc.listAccounts = func(context.Context, string) ([]swarm.AccountInfo, error) {
		return nil, nil // no accounts at all
	}
	decisions := env.fc.runOnce(t.Context())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	if len(env.switched) != 0 {
		t.Fatalf("switched without a verified alternate: %v", env.switched)
	}
	if len(decisions) != 1 || decisions[0].DeclineReason != "active_account_unverified" {
		t.Fatalf("decisions = %+v, want one active_account_unverified decline", decisions)
	}
}

// TestFailoverChecker_HonorsAccountPins exercises the PRODUCTION rotation
// safety guard: an operator pin persisted by `ntm rotate lock` (via
// swarm.SavePins) must make the auto-failover decline before ever querying
// for alternates or switching.
func TestFailoverChecker_HonorsAccountPins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pinner := swarm.NewAccountRotator()
	pinner.PinAccount("claude", "acct-active")
	if err := pinner.SavePins(dir); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultCAAMConfig()
	cfg.AutoFailover = true
	cfg.FailoverProviders = []string{"claude"}
	fc := newFailoverChecker("fosess", dir, cfg)
	if fc == nil {
		t.Fatal("checker not constructed")
	}
	fc.platform = "linux" // Exercise pins independently of the host platform.

	pane := foPane(testPaneID(t), "fosess__cc_1")
	var published []robot.ActuationRecord
	switched := 0
	fc.getPanes = func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil }
	fc.capturePane = func(context.Context, string, int) (string, error) { return limitedCapture, nil }
	fc.paneCwd = func(context.Context, string) (string, error) { return dir, nil }
	fc.caamAvailable = func() bool { return true }
	fc.listAccounts = func(context.Context, string) ([]swarm.AccountInfo, error) {
		t.Error("alternate query ran despite a pinned provider")
		return nil, nil
	}
	fc.recoverPane = func(context.Context, tmux.Pane, string, accountRecoveryRequest) (accountRecoveryOutcome, error) {
		switched++
		return accountRecoveryOutcome{}, nil
	}
	fc.lastSwitchAt = func(string) (time.Time, bool) { return time.Time{}, false }
	fc.claimSwitch = func(string, string, time.Time, *time.Time) bool { return true }
	fc.publish = func(r robot.ActuationRecord) { published = append(published, r) }

	decisions := fc.runOnce(context.Background())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	if len(decisions) != 1 || decisions[0].DeclineReason != "rotation_blocked" {
		t.Fatalf("decisions = %+v, want one rotation_blocked decline", decisions)
	}
	if switched != 0 {
		t.Fatalf("switched %d times despite a pinned provider", switched)
	}
	if len(published) != 1 {
		t.Fatalf("published %d records, want 1", len(published))
	}
}

func TestFailoverChecker_ReportsUnsupportedPlatformBeforeAccountProbe(t *testing.T) {
	t.Parallel()
	for _, agentType := range []tmux.AgentType{"codex", "antigravity"} {
		t.Run(string(agentType), func(t *testing.T) {
			pane := foPane(testPaneID(t), "fosess__"+string(agentType)+"_1")
			pane.Type = agentType
			env := newFailoverTestEnv(t, []string{"openai", "agy"}, 30, []tmux.Pane{pane}, map[string]string{pane.ID: limitedCapture})
			env.fc.platform = "darwin"
			env.fc.caamAvailable = func() bool {
				t.Fatal("unsupported platform probed CAAM")
				return false
			}

			decisions := env.fc.runOnce(t.Context())
			if len(decisions) != 1 || decisions[0].Action != "declined" {
				t.Fatalf("decisions = %+v, want a decline", decisions)
			}
			reason, detail := decisions[0].DeclineReason, decisions[0].Error
			if reason != "unsupported_platform" || !strings.Contains(detail, "requires Linux") || !strings.Contains(detail, "darwin") {
				t.Errorf("decline does not identify the platform requirement: reason=%q detail=%q", reason, detail)
			}
			if len(env.published) != 1 || !env.published[0].Blocked ||
				!strings.Contains(env.published[0].Summary, reason) || !strings.Contains(env.published[0].Summary, detail) {
				t.Errorf("platform decline missing from attention feed: %+v", env.published)
			}
			if len(env.watermark) != 0 || len(env.queried) != 0 || len(env.switched) != 0 {
				t.Errorf("unsupported platform attempted recovery: %+v", env)
			}
		})
	}
}

// TestFailoverChecker_DeclineRepublishSuppression verifies an unchanged
// decline reason is not re-published every tick.
func TestFailoverChecker_DeclineRepublishSuppression(t *testing.T) {
	t.Parallel()
	paneID := testPaneID(t)
	pane := foPane(paneID, "fosess__cc_1")
	env := newFailoverTestEnv(t, nil, 30,
		[]tmux.Pane{pane}, map[string]string{paneID: limitedCapture})

	base := time.Date(2026, 8, 15, 22, 0, 0, 0, time.Local)
	now := base
	env.fc.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		decisions := env.fc.runOnce(t.Context())
		for _, d := range decisions {
			t.Logf("tick %d decision: %+v", i, d)
		}
		if len(decisions) != 1 {
			t.Fatalf("tick %d: decisions = %+v, want 1", i, decisions)
		}
		now = now.Add(5 * time.Second)
	}
	if len(env.published) != 1 {
		t.Fatalf("published %d records over 3 ticks, want 1 (suppressed)", len(env.published))
	}

	// After the republish interval the same reason is published again.
	now = base.Add(failoverRepublishInterval + time.Minute)
	env.fc.runOnce(t.Context())
	if len(env.published) != 2 {
		t.Fatalf("published %d records after interval, want 2", len(env.published))
	}
}

// TestFailoverChecker_CooldownPersistsInRealStore exercises the production
// watermark path against a real temp runtime store: a switch recorded by one
// checker instance blocks a NEW checker instance (fresh process simulation)
// within the hour, and stops blocking after it.
func TestFailoverChecker_CooldownPersistsInRealStore(t *testing.T) {
	t.Parallel()
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}

	paneID := testPaneID(t)
	newChecker := func(now time.Time) *failoverTestEnv {
		pane := foPane(paneID, "fosess__cc_1")
		env := newFailoverTestEnv(t, []string{"claude"}, 30,
			[]tmux.Pane{pane}, map[string]string{paneID: limitedCapture})
		env.fc.now = func() time.Time { return now }
		// Production watermark path against the injected real store.
		env.fc.store = store
		env.fc.storeOnce.Do(func() {})
		env.fc.lastSwitchAt = env.fc.storedLastSwitch
		env.fc.claimSwitch = env.fc.storeLastSwitch
		return env
	}

	t0 := time.Date(2026, 8, 15, 22, 0, 0, 0, time.UTC)

	first := newChecker(t0)
	decisions := first.runOnceLogged(t)
	if len(decisions) != 1 || decisions[0].Action != "recovered" {
		t.Fatalf("first checker decisions = %+v, want one switched", decisions)
	}

	// A brand-new checker (same store) within the hour must decline.
	second := newChecker(t0.Add(30 * time.Minute))
	decisions = second.runOnceLogged(t)
	if len(decisions) != 1 || decisions[0].DeclineReason != "cooldown" {
		t.Fatalf("second checker decisions = %+v, want one cooldown decline", decisions)
	}
	if len(second.switched) != 0 {
		t.Fatalf("second checker switched during cooldown: %v", second.switched)
	}

	// After the hour the persisted watermark no longer blocks.
	third := newChecker(t0.Add(failoverSwitchCooldown + time.Minute))
	decisions = third.runOnceLogged(t)
	if len(decisions) != 1 || decisions[0].Action != "recovered" {
		t.Fatalf("third checker decisions = %+v, want one switched", decisions)
	}
}

func (env *failoverTestEnv) runOnceLogged(t *testing.T) []failoverDecision {
	t.Helper()
	decisions := env.fc.runOnce(context.Background())
	for _, d := range decisions {
		t.Logf("decision: %+v", d)
	}
	return decisions
}

// TestMaybeCheckCaamFailover_DefaultOffBuildsNothing pins the default-off
// guarantee at the construction level: no checker object is ever created when
// auto_failover is unset or no NTM config is loaded.
func TestMaybeCheckCaamFailover_DefaultOffBuildsNothing(t *testing.T) {
	t.Parallel()
	c := New("fo-off", t.TempDir(), nil, "Coordinator")
	c.maybeCheckCaamFailover(t.Context())
	if c.caamFailover != nil {
		t.Fatal("failover checker constructed despite nil ntm config")
	}

	cfg := config.Default()
	c.ntmConfig = cfg
	if cfg.Integrations.CAAM.AutoFailover {
		t.Fatal("auto_failover must default to false")
	}
	c.maybeCheckCaamFailover(t.Context())
	if c.caamFailover != nil {
		t.Fatal("failover checker constructed despite auto_failover=false")
	}
}

// Unsupported recovery must produce an actionable event before the global
// Codex guard, native binding, cooldown state, or CAAM can obscure the cause.
// Drive the coordinator entry point with a production checker, substituting
// only pane observations, platform, and the attention-feed sink (ntm#429).
func TestMaybeCheckCaamFailover_UnsupportedRecoveryLeavesPanesAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		platform   string
		agentType  tmux.AgentType
		provider   string
		wantReason string
		wantDetail string
	}{
		{"darwin_codex", "darwin", tmux.AgentCodex, "openai", "unsupported_platform", "Linux process and credential proof"},
		{"darwin_antigravity", "darwin", tmux.AgentAntigravity, "agy", "unsupported_platform", "Linux process and credential proof"},
		{"windows_claude", "windows", tmux.AgentClaude, "claude", "unsupported_platform", "Linux process and credential proof"},
		{"linux_antigravity", "linux", tmux.AgentAntigravity, "agy", "unsupported_provider", `provider "agy"`},
		{"linux_gemini", "linux", tmux.AgentGemini, "gemini", "unsupported_provider", `provider "gemini"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Integrations.CAAM.AutoFailover = true
			cfg.Integrations.CAAM.FailoverProviders = []string{tc.provider}
			c := New(testSessionName(t, "fo-support"), t.TempDir(), nil, "Coordinator")
			c.ntmConfig = cfg
			fc := newFailoverChecker(c.session, c.projectKey, cfg.Integrations.CAAM)
			c.caamFailover = fc
			t.Cleanup(func() { _ = fc.Close() })
			fc.platform = tc.platform
			fc.forceGlobal = true // An auth-clobber override cannot add platform support.
			pane := foPane(testPaneID(t), "probe__"+string(tc.agentType)+"_1")
			pane.Type = tc.agentType
			fc.getPanes = func(context.Context, string) ([]tmux.Pane, error) { return []tmux.Pane{pane}, nil }
			fc.capturePane = func(context.Context, string, int) (string, error) {
				return "■ You've hit your usage limit. Upgrade to Pro or try again in 2 hours 10 minutes.\n\n> \n", nil
			}
			fc.caamAvailable = func() bool {
				t.Fatal("unsupported recovery probed CAAM")
				return true
			}
			fc.lastSwitchAt = func(string) (time.Time, bool) {
				t.Fatal("unsupported recovery opened cooldown state")
				return time.Time{}, false
			}
			fc.guardSwitch = func(context.Context, tmux.Pane, string) error {
				t.Fatal("unsupported recovery reached the global-auth guard")
				return swarm.ErrRotationBlocked
			}
			fc.lockProvider = func(context.Context, string) (func(), error) {
				t.Fatal("unsupported recovery acquired a provider lock")
				return func() {}, nil
			}
			fc.recoverPane = func(context.Context, tmux.Pane, string, accountRecoveryRequest) (accountRecoveryOutcome, error) {
				t.Fatal("unsupported recovery attempted account activation or agent restart")
				return accountRecoveryOutcome{}, nil
			}
			var published []robot.ActuationRecord
			fc.publish = func(record robot.ActuationRecord) { published = append(published, record) }

			c.maybeCheckCaamFailover(t.Context())
			c.maybeCheckCaamFailover(t.Context())
			if len(published) != 1 {
				t.Fatalf("expected one deduplicated refusal, got %+v", published)
			}
			record := published[0]
			if !record.Blocked || record.ReasonCode != "caam_failover_declined" ||
				!strings.Contains(record.Summary, tc.wantReason) || !strings.Contains(record.Summary, tc.wantDetail) {
				t.Fatalf("missing explicit capability refusal: %+v", record)
			}
			if tc.wantReason == "unsupported_platform" && !strings.Contains(record.Summary, tc.platform) {
				t.Fatalf("platform missing from refusal: %+v", record)
			}
		})
	}
}

func TestPreflightAccountRotationChecksSupportBeforeCAAM(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultCAAMConfig()
	cfg.BinaryPath = filepath.Join(t.TempDir(), "no-caam")
	// Even a supported provider earlier in the allowlist must not cause CAAM
	// probes before the entire requested capability set has been checked.
	cfg.FailoverProviders = []string{"claude", "antigravity"}
	err := PreflightAccountRotation(t.Context(), cfg)
	if err == nil {
		t.Fatal("preflight accepted unsupported account recovery")
	}
	want := `does not support provider "antigravity"`
	if runtime.GOOS != "linux" {
		want = "Linux process and credential proof"
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("preflight did not reject unsupported recovery before probing CAAM: %v", err)
	}
}

// TestRunCycle_CaamFailoverGating is the integration-shaped tick test: the
// coordinator cycle invokes the failover checker exactly when auto_failover
// is configured, and never touches it otherwise.
func TestRunCycle_CaamFailoverGating(t *testing.T) {
	t.Parallel()
	session := testSessionName(t, "fo-tick")
	c := New(session, t.TempDir(), nil, "Coordinator")
	setTestMonitorObserver(c,
		func(_ context.Context, session string) ([]tmux.PaneActivity, error) {
			return nil, nil
		},
		func(_ context.Context, paneID string) (string, error) {
			return failoverIdleCapture, nil
		},
	)

	calls := 0
	c.caamFailover = &failoverChecker{
		session: session,
		getPanes: func(context.Context, string) ([]tmux.Pane, error) {
			calls++
			return nil, nil
		},
	}

	// auto_failover unset: the checker must never run.
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 0 {
		t.Fatalf("failover checker ran %d times with auto_failover off, want 0", calls)
	}

	// auto_failover configured: the tick runs the checker once per cycle.
	cfg := config.Default()
	cfg.Integrations.CAAM.AutoFailover = true
	c.ntmConfig = cfg
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 1 {
		t.Fatalf("failover checker ran %d times, want 1", calls)
	}
	if _, err := c.RunCycle(t.Context()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if calls != 2 {
		t.Fatalf("failover checker ran %d times after two cycles, want 2", calls)
	}
}

// TestNewFailoverChecker_ConstructionGate verifies the production constructor
// honors the default-off gate and canonicalizes the provider allow-list.
// TestFailoverProviderKeepsAntigravityOnItsOwnCAAMTool pins #388: caam keeps
// agy logins under their own tool, so an agy pane must never fail over by
// activating a gemini profile, and a gemini allow-list entry must not cover it.
func TestFailoverProviderKeepsAntigravityOnItsOwnCAAMTool(t *testing.T) {
	t.Parallel()
	if got := providerForAgentType(agent.AgentTypeAntigravity); got != "agy" {
		t.Errorf("providerForAgentType(antigravity) = %q, want agy", got)
	}
	if got := providerForAgentType(agent.AgentTypeGemini); got != "gemini" {
		t.Errorf("providerForAgentType(gemini) = %q, want gemini", got)
	}
	for _, entry := range []string{"agy", "Antigravity"} {
		if got := canonicalFailoverProvider(entry); got != "agy" {
			t.Errorf("canonicalFailoverProvider(%q) = %q, want agy", entry, got)
		}
	}
	for _, entry := range []string{"gemini", "gmi", "google"} {
		if got := canonicalFailoverProvider(entry); got != "gemini" {
			t.Errorf("canonicalFailoverProvider(%q) = %q, want gemini", entry, got)
		}
	}
}

// bd-0y8oj: after a verified native restart, failover waits up to ten
// seconds, NTM's own budget, for proof that the replacement resumed the same
// conversation. Its tmux reads ran with that budget's deadline, which tmux's
// process-wide circuit breaker counts as a wedged server when it expires:
// five recoveries whose confirmation ran out mid-read refused every tmux
// command in the process. The production reads must see the budget's end as
// a cancellation, none may be issued once it has ended, and the wait reports
// its own outcome; a call's own timeout must still count. tmux here answers
// its version, and logs and hangs on everything else.
func TestFailoverConfirmationBudgetLeavesTheBreakerClosed(t *testing.T) {
	dir := t.TempDir()
	stub, calls := filepath.Join(dir, "tmux"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\ncase \"$1\" in\n  -V) echo 'tmux 3.4' ;;\n  *) echo \"$*\" >> '" + calls + "'; exec sleep 30 ;;\nesac\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	originalClient := tmux.DefaultClient
	t.Cleanup(func() { tmux.DefaultClient = originalClient })
	client := tmux.NewClient("")
	client.Binary = stub
	tmux.DefaultClient = client

	on := config.DefaultCAAMConfig()
	on.AutoFailover = true
	on.FailoverProviders = []string{"claude"}
	session := testSessionName(t, "failover-budget")
	fc := newFailoverChecker(session, dir, on)
	if fc == nil {
		t.Fatal("failover checker not built")
	}
	replacement := tmux.Pane{ID: testPaneID(t), Title: session + "__cc_1", Type: tmux.AgentClaude, PID: 4242}
	before := agentsession.GlobalCredentialBinding{ProcessPID: 4141, ProcessStartedAt: 1, CredentialHome: "/home/test/.claude"}
	// More budgets end mid-read than the breaker's failure threshold.
	for range 6 {
		err := fc.confirmRecoveredConversation(t.Context(), 50*time.Millisecond, replacement, tmux.AgentLaunchSpec{}, dir, before, "claude", "backup")
		if !errors.Is(err, errRecoveredConversationUnconfirmed) {
			t.Fatalf("confirmation whose budget ended mid-read = %v, want %v", err, errRecoveredConversationUnconfirmed)
		}
	}
	logged, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(logged), "list-panes") {
		t.Fatalf("no confirmation read was in flight when a budget ended (%v): the test exercised nothing\n%s", err, logged)
	}
	if _, err := client.RunContext(t.Context(), "-V"); err != nil {
		t.Fatalf("after confirmation budgets ended mid-read, tmux was refused: %v", err)
	}
	// A call's own timeout is still evidence of a wedged server.
	for range 6 {
		call, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := client.RunContext(call, "list-panes")
		cancel()
		if errors.Is(err, tmux.ErrCircuitOpen) {
			break
		}
	}
	if _, err := client.RunContext(t.Context(), "-V"); !errors.Is(err, tmux.ErrCircuitOpen) {
		t.Fatalf("timed-out calls left the breaker closed: %v", err)
	}
}

func TestNewFailoverChecker_ConstructionGate(t *testing.T) {
	t.Parallel()
	off := config.DefaultCAAMConfig()
	if fc := newFailoverChecker("s", t.TempDir(), off); fc != nil {
		t.Fatal("checker constructed with auto_failover=false")
	}

	on := config.DefaultCAAMConfig()
	on.AutoFailover = true
	on.ResetHorizonMinutes = 45
	on.FailoverProviders = []string{"Anthropic", "cod", "bogus"}
	fc := newFailoverChecker("s", t.TempDir(), on)
	if fc == nil {
		t.Fatal("checker not constructed with auto_failover=true")
	}
	if fc.guardSwitch == nil {
		t.Error("production checker missing the rotation safety guard seam")
	}
	if fc.platform != runtime.GOOS {
		t.Errorf("production checker platform = %q, want %q", fc.platform, runtime.GOOS)
	}
	if fc.horizon != 45*time.Minute {
		t.Errorf("horizon = %v, want 45m", fc.horizon)
	}
	if !fc.providers["claude"] || !fc.providers["openai"] {
		t.Errorf("providers = %v, want claude+openai", fc.providers)
	}
	if fc.providers["bogus"] || len(fc.providers) != 2 {
		t.Errorf("providers = %v, want exactly claude+openai", fc.providers)
	}
}

// TestResetBeyondHorizon covers the horizon decision helper, including the
// documented unparseable-hint rule.
func TestResetBeyondHorizon(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 15, 22, 0, 0, 0, time.Local)
	horizon := 30 * time.Minute
	mk := func(wait int, hint string) (bool, string) {
		det := detectionFor(wait, hint)
		return resetBeyondHorizon(det, now, horizon)
	}

	if beyond, detail := mk(300, ""); beyond {
		t.Errorf("wait 300s beyond 30m horizon = true (%s), want false", detail)
	}
	if beyond, detail := mk(7200, ""); !beyond {
		t.Errorf("wait 7200s beyond 30m horizon = false (%s), want true", detail)
	}
	if beyond, detail := mk(0, "try again at 10:15 PM"); beyond {
		t.Errorf("reset in 15m beyond 30m horizon = true (%s), want false", detail)
	}
	if beyond, detail := mk(0, "resets at 3am (America/New_York)"); !beyond {
		t.Errorf("reset at 3am from 22:00 beyond 30m horizon = false (%s), want true", detail)
	}
	if beyond, detail := mk(0, "please slow down"); !beyond || detail != "unparseable_reset_hint" {
		t.Errorf("unparseable hint = (%v, %s), want (true, unparseable_reset_hint)", beyond, detail)
	}
	if beyond, detail := mk(0, ""); !beyond {
		t.Errorf("absent hint = (false, %s), want true", detail)
	}
	if beyond, detail := resetBeyondHorizon(detectionFor(60, ""), now, 0); !beyond || detail != "horizon_disabled" {
		t.Errorf("horizon 0 = (%v, %s), want (true, horizon_disabled)", beyond, detail)
	}
	t.Logf("horizon decision helper behaves per the documented table")
}

// TestParseResetClock covers 12h/24h clock extraction and next-occurrence
// rollover.
func TestParseResetClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 15, 22, 0, 0, 0, time.Local)
	cases := []struct {
		hint     string
		ok       bool
		wantHour int
		wantMin  int
		nextDay  bool
	}{
		{"try again at 7:00 PM", true, 19, 0, true}, // 19:00 <= 22:00 -> tomorrow
		{"resets at 11:30 pm", true, 23, 30, false}, // later tonight
		{"resets at 3am", true, 3, 0, true},         // tomorrow morning
		{"resets 19:30", true, 19, 30, true},        // 24h form, tomorrow
		{"available again at 23:59", true, 23, 59, false},
		{"quota exceeded, please wait", false, 0, 0, false},
		{"", false, 0, 0, false},
	}
	for _, tc := range cases {
		at, ok := parseResetClock(tc.hint, now)
		t.Logf("parseResetClock(%q) = %v, %v", tc.hint, at, ok)
		if ok != tc.ok {
			t.Errorf("parseResetClock(%q) ok = %v, want %v", tc.hint, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if at.Hour() != tc.wantHour || at.Minute() != tc.wantMin {
			t.Errorf("parseResetClock(%q) = %v, want %02d:%02d", tc.hint, at, tc.wantHour, tc.wantMin)
		}
		if !at.After(now) {
			t.Errorf("parseResetClock(%q) = %v, not after now %v", tc.hint, at, now)
		}
		if gotNextDay := at.Day() != now.Day(); gotNextDay != tc.nextDay {
			t.Errorf("parseResetClock(%q) nextDay = %v, want %v", tc.hint, gotNextDay, tc.nextDay)
		}
	}
}

// TestMatchedBannerLine verifies best-effort banner evidence extraction.
func TestMatchedBannerLine(t *testing.T) {
	t.Parallel()
	banner := matchedBannerLine(limitedCapture, "cc")
	t.Logf("banner: %q", banner)
	if !strings.Contains(banner, "rate limit exceeded") {
		t.Errorf("banner = %q, want the rate limit line", banner)
	}
	if got := matchedBannerLine(failoverIdleCapture, "cc"); got != "" {
		t.Errorf("banner for idle capture = %q, want empty", got)
	}
}

// detectionFor builds a synthetic detection for helper tests.
func detectionFor(wait int, hint string) ratelimit.RateLimitDetection {
	return ratelimit.RateLimitDetection{
		RateLimited: true,
		WaitSeconds: wait,
		ResetHint:   hint,
	}
}
