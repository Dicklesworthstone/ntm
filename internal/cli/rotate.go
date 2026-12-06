package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/auth"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/quota"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/rotation"
	"github.com/Dicklesworthstone/ntm/internal/swarm"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

type rotationOrchestrator interface {
	BindPane(tmux.Pane) error
	PreflightRestart(context.Context, string) (auth.RestartTargetCheck, error)
	TerminateSession(paneID string, provider string) error
	WaitForShellPrompt(paneID string, timeout time.Duration) error
	PromptBrowserAuth(email string) error
	PrepareNewAgentSession(context.Context, auth.RestartContext) (auth.RestartLaunch, error)
}

type reauthRotationOrchestrator interface {
	ExecuteReauthStrategy(context.Context, string, time.Duration, string, func(auth.AuthResult)) error
}

var (
	rotateGetPanes         = tmux.GetPanes
	rotateReadVisibleQuota = quota.ReadVisibleQuota
	newRotateOrchestrator  = func(cfg *config.Config) rotationOrchestrator {
		return auth.NewOrchestrator(cfg)
	}
	newReauthRotationOrchestrator = func(cfg *config.Config) reauthRotationOrchestrator {
		return auth.NewOrchestrator(cfg)
	}
)

func newRotateCmd() *cobra.Command {
	var paneSelector string
	var preserveContext bool
	var targetAccount string
	var dryRun bool
	var timeout int
	var allLimited bool
	var force bool

	cmd := &cobra.Command{
		Use:   "rotate [session]",
		Short: "Rotate to a different account when rate limited",
		Long: `Helps switch AI agent accounts when hitting rate limits.

By default, confirm the browser account, then stop the agent and start a fresh session.
Press ENTER when the browser account is ready. If confirmation cannot be read from
stdin, the agent keeps running.
Use --preserve-context to re-authenticate the existing session instead.

Examples:
  ntm rotate myproject --pane=0
  ntm rotate myproject --all-limited       # Rotate all rate-limited panes
  ntm rotate myproject --pane=0 --preserve-context
  ntm rotate myproject --pane=0 --account=backup1@gmail.com
  ntm rotate myproject --pane=0 --force    # Wedged CLI: bounded kill-and-relaunch`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return err
			}
			if preserveContext && allLimited {
				return fmt.Errorf("--all-limited uses the restart strategy and cannot be combined with --preserve-context; select a single pane to re-authenticate")
			}
			if preserveContext && force {
				return fmt.Errorf("--force kills and relaunches the CLI, which discards session context; it cannot be combined with --preserve-context")
			}
			if preserveContext && timeout <= 0 {
				return fmt.Errorf("--timeout must be positive for --preserve-context")
			}
			if err := tmux.EnsureInstalled(); err != nil {
				return err
			}

			var session string
			if len(args) > 0 {
				session = args[0]
			}

			res, err := ResolveSessionWithOptionsContext(ctx, session, cmd.OutOrStdout(), SessionResolveOptions{})
			if err != nil {
				return err
			}
			if res.Session == "" {
				return fmt.Errorf("session required")
			}
			res.ExplainIfInferred(os.Stderr)
			session = res.Session

			if allLimited {
				return rotateAllLimited(cmd.Context(), session, targetAccount, dryRun, res.Inferred)
			}

			if paneSelector == "" {
				return fmt.Errorf("pane selector required (use --pane=N, --pane=W.P, or --pane=%%ID) or --all-limited")
			}

			// Get pane info
			panes, err := tmux.GetPanesContext(ctx, session)
			if err != nil {
				return fmt.Errorf("getting panes: %w", err)
			}
			selected, err := tmux.ResolvePaneSelectors(panes, []string{paneSelector}, true)
			if err != nil {
				return err
			}
			pane := selected[0]
			paneIndex := pane.Index
			var paneID string
			var provider string
			var agentTypeStr string
			var modelAlias string
			paneID = pane.ID
			provider = normalizedProviderName(pane.Type)
			agentTypeStr = string(pane.Type.Canonical())
			modelAlias = pane.Variant

			// Suggest account from config if not specified
			if targetAccount == "" && cfg != nil {
				if suggested := cfg.Rotation.SuggestNextAccount(provider, ""); suggested != nil {
					targetAccount = suggested.Email
					if suggested.Alias != "" {
						targetAccount = fmt.Sprintf("%s (%s)", suggested.Email, suggested.Alias)
					}
				}
			}
			if targetAccount == "" {
				targetAccount = "<your other account>"
			}

			if dryRun {
				strategy := "restart"
				if preserveContext {
					strategy = "re-auth"
				}
				fmt.Printf("Dry run: rotate session=%s pane=%d provider=%s model=%s strategy=%s account=%s\n",
					session, paneIndex, provider, modelAlias, strategy, targetAccount)
				return nil
			}

			if force {
				return executeForcedRotation(cmd.Context(), session, pane, targetAccount)
			}
			if preserveContext {
				return executeReauthRotation(ctx, session, paneIndex, paneID, provider, time.Duration(timeout)*time.Second)
			}
			return executeRestartRotation(cmd.Context(), session, pane, provider, agentTypeStr, targetAccount, modelAlias, res.Inferred)
		},
	}

	cmd.Flags().StringVar(&paneSelector, "pane", "", "Pane selector: N (single-window), W.P, or %pane-id")
	cmd.Flags().BoolVar(&preserveContext, "preserve-context", false, "Re-authenticate existing session instead of restarting")
	cmd.Flags().StringVar(&targetAccount, "account", "", "Target account email (optional)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print action without executing")
	cmd.Flags().IntVar(&timeout, "timeout", 300, "Timeout in seconds for auth completion")
	cmd.Flags().BoolVar(&allLimited, "all-limited", false, "Rotate all rate-limited panes in the session")
	cmd.Flags().BoolVar(&force, "force", false, "Wedged-CLI rotation: bounded graceful exit, hard kill fallback, relaunch under the currently active account (no CLI cooperation needed)")
	cmd.ValidArgsFunction = completeSessionArgs
	_ = cmd.RegisterFlagCompletionFunc("pane", completePaneIndexes)

	// Add context rotation management subcommand
	cmd.AddCommand(newRotateContextCmd())

	// Add account pin (lock/unlock/status) management subcommands. These control
	// whether automatic account rotation (the caam-switch path triggered on a
	// usage-limit hit) is allowed to rotate away from an operator-pinned account.
	cmd.AddCommand(newRotateLockCmd())
	cmd.AddCommand(newRotateUnlockCmd())
	cmd.AddCommand(newRotateStatusCmd())

	return cmd
}

// rotatePinDataDir resolves the directory whose .ntm/account_pins.json holds the
// shared account pins. Honors an explicit override, else the current directory.
func rotatePinDataDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return os.Getwd()
}

func newRotateLockCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "lock <provider> <account>",
		Short: "Pin a provider to an account so auto-rotation won't switch away from it",
		Long: `Pin (lock) an account for a provider so the automatic account rotator refuses
to rotate away from it on a usage-limit hit. The pin is persisted to
<data-dir>/.ntm/account_pins.json and is honored by any running swarm.

provider may be an agent type (cc, cod, gmi) or a caam provider (claude, openai, google).

Example:
  ntm rotate lock cod acctB    # never auto-rotate Codex away from acctB`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := rotatePinDataDir(dataDir)
			if err != nil {
				return err
			}
			rotator := swarm.NewAccountRotator()
			if err := rotator.LoadPins(dir); err != nil {
				return err
			}
			rotator.PinAccount(args[0], args[1])
			if err := rotator.SavePins(dir); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Pinned %s to %q; automatic rotation will refuse to switch away (use --force-global-auth-clobber or 'ntm rotate unlock' to override).\n", args[0], args[1])
			return nil
		},
	}
	cmd.Flags().StringVar(&dataDir, "data-dir", "", "Directory holding .ntm/account_pins.json (default: current directory)")
	return cmd
}

func newRotateUnlockCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "unlock <provider>",
		Short: "Remove an account pin, re-enabling automatic rotation for the provider",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := rotatePinDataDir(dataDir)
			if err != nil {
				return err
			}
			rotator := swarm.NewAccountRotator()
			if err := rotator.LoadPins(dir); err != nil {
				return err
			}
			rotator.UnpinAccount(args[0])
			if err := rotator.SavePins(dir); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Unpinned %s; automatic rotation re-enabled.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&dataDir, "data-dir", "", "Directory holding .ntm/account_pins.json (default: current directory)")
	return cmd
}

func newRotateStatusCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show account pins and caam safe-restore capability that gate automatic rotation",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := rotatePinDataDir(dataDir)
			if err != nil {
				return err
			}
			rotator := swarm.NewAccountRotator()
			if err := rotator.LoadPins(dir); err != nil {
				return err
			}
			pins := rotator.PinnedAccounts()

			// Probe caam for the safe-restore capability (caam #19) so operators can
			// see whether a global Codex rotation would be permitted.
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			safeRestore := false
			capErr := ""
			if rotator.IsAvailable() {
				ok, probeErr := rotator.CaamSupportsSafeRestore(ctx)
				if probeErr != nil {
					capErr = probeErr.Error()
				} else {
					safeRestore = ok
				}
			} else {
				capErr = "caam not available"
			}

			type rotateProviderStatus struct {
				Name                string   `json:"name"`
				SupportsReauth      bool     `json:"supports_reauth"`
				LoginCommand        string   `json:"login_command"`
				AuthSuccessPatterns []string `json:"auth_success_patterns,omitempty"`
			}
			var providers []rotateProviderStatus
			for _, id := range []string{"claude", "codex", "gemini"} {
				if prov := rotation.GetProvider(id); prov != nil {
					providers = append(providers, rotateProviderStatus{
						Name:                prov.Name(),
						SupportsReauth:      prov.SupportsReauth(),
						LoginCommand:        prov.LoginCommand(),
						AuthSuccessPatterns: prov.AuthSuccessPatterns(),
					})
				}
			}

			if IsJSONOutput() {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				out := map[string]interface{}{
					"pins":                  pins,
					"caam_safe_restore":     safeRestore,
					"global_rotation_safe":  safeRestore,
					"safe_restore_required": true,
					"providers":             providers,
				}
				if capErr != "" {
					out["caam_capability_error"] = capErr
				}
				return enc.Encode(out)
			}
			if len(pins) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No account pins set; automatic rotation is unrestricted by pins.")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Pinned providers (auto-rotation refused for these):")
				for provider, account := range pins {
					fmt.Fprintf(cmd.OutOrStdout(), "  %s -> %s\n", provider, account)
				}
			}
			switch {
			case capErr != "":
				fmt.Fprintf(cmd.OutOrStdout(), "caam safe-restore: UNKNOWN (%s) — global Codex rotation refused without --force-global-auth-clobber.\n", capErr)
			case safeRestore:
				fmt.Fprintln(cmd.OutOrStdout(), "caam safe-restore: AVAILABLE — global Codex rotation permitted (caam #19 satisfied).")
			default:
				fmt.Fprintln(cmd.OutOrStdout(), "caam safe-restore: MISSING — global Codex rotation refused; upgrade caam (#19) or use --force-global-auth-clobber.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dataDir, "data-dir", "", "Directory holding .ntm/account_pins.json (default: current directory)")
	return cmd
}

func rotateAllLimited(ctx context.Context, session, targetAccount string, dryRun bool, inferred bool) (retErr error) {
	if ctx == nil {
		return fmt.Errorf("batch rotation context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 1. Identify limited panes.
	fmt.Printf("Scanning session '%s' for rate-limited panes...\n", session)
	panes, err := rotateGetPanes(session)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return err
	}

	var limitedPanes []tmux.Pane
	for _, p := range panes {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Skip user panes.
		if tmux.AgentType(p.Type).Canonical() == tmux.AgentUser {
			continue
		}

		provider, ok := quotaProviderForAgentType(p.Type)
		if !ok {
			continue
		}

		fmt.Printf("  Checking %s (index %d)... ", p.Title, p.Index)
		info, err := rotateReadVisibleQuota(ctx, p, provider)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			continue
		}
		if info == nil {
			fmt.Println("SKIPPED (no current quota evidence)")
			continue
		}
		if info.Unsupported != "" {
			// No quota reading exists; never report such a pane as "OK".
			fmt.Printf("SKIPPED (%s)\n", info.Unsupported)
			continue
		}

		// [rotation.thresholds] governs the classification (WS6-wire): a pane
		// is rotation-eligible when the provider reports a hard limit OR its
		// usage is at/over critical_percent; warning_percent surfaces panes
		// approaching the limit without rotating them.
		switch quota.ClassifyRotation(info) {
		case quota.RotationLimited:
			if info.IsLimited {
				fmt.Println("LIMITED (provider limit visible)")
			} else {
				fmt.Printf("LIMITED (usage %.0f%%)\n", info.HighestUsage())
			}
			limitedPanes = append(limitedPanes, p)
		case quota.RotationWarning:
			fmt.Printf("WARNING (usage %.0f%%)\n", info.HighestUsage())
		default:
			fmt.Printf("OK\n")
		}
	}

	if len(limitedPanes) == 0 {
		fmt.Println("No rate-limited panes detected in visible output.")
		return nil
	}

	fmt.Printf("\nFound %d limited panes to rotate.\n", len(limitedPanes))

	// Suggest account from config if not specified.
	if targetAccount == "" && cfg != nil {
		providerStr := normalizedProviderName(limitedPanes[0].Type)
		if suggested := cfg.Rotation.SuggestNextAccount(providerStr, ""); suggested != nil {
			targetAccount = suggested.Email
			if suggested.Alias != "" {
				targetAccount = fmt.Sprintf("%s (%s)", suggested.Email, suggested.Alias)
			}
		}
	}
	if targetAccount == "" {
		targetAccount = "<your other account>"
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("Dry run: would rotate %d panes to %s\n", len(limitedPanes), targetAccount)
		return nil
	}

	// Resolve the relaunch workspace and validate the entire target batch
	// before stopping any agent. A failed lookup must leave sessions running.
	projectDir, err := resolveRotationProjectDir(ctx, session, inferred)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return err
	}
	seenPanes := make(map[string]bool, len(limitedPanes))
	for _, p := range limitedPanes {
		if strings.TrimSpace(p.ID) == "" || seenPanes[p.ID] {
			return fmt.Errorf("batch rotation requires distinct physical pane IDs (pane %d: %q)", p.Index, p.ID)
		}
		seenPanes[p.ID] = true
		if p.PID <= 0 || p.Dead || p.IsServicePane() || p.RotationToken != "" {
			return fmt.Errorf("limited pane %d (%s) has no live root PID, is dead, a service pane, or owned by a context rotation", p.Index, p.ID)
		}
		if err := p.Type.ValidateAutomatedRelaunch(); err != nil {
			return fmt.Errorf("limited pane %d (%s) cannot be relaunched: %w", p.Index, p.ID, err)
		}
		if rotation.GetProvider(normalizedProviderName(p.Type)) == nil {
			return fmt.Errorf("limited pane %d (%s) has no supported authentication provider", p.Index, p.ID)
		}
	}

	// Batch rotation uses the same physical-pane leases as single-pane auth
	// restart, context rotation and CAAM failover. Claim the whole batch before
	// the first termination so a conflict cannot leave earlier panes stopped.
	type batchLifecycle struct {
		lease      *rotation.LifecycleLease
		check      auth.RestartTargetCheck
		launch     auth.RestartLaunch
		checkpoint string
		mutated    bool
		completed  bool
		failure    error
	}
	fsm := rotation.DefaultLifecycleCoordinator()
	lifecycles := make([]batchLifecycle, len(limitedPanes))
	defer func() {
		for i := range lifecycles {
			lifecycle := &lifecycles[i]
			if lifecycle.lease == nil || lifecycle.completed {
				continue
			}
			reason := "batch rotation interrupted before completion"
			if lifecycle.failure != nil {
				reason = lifecycle.failure.Error()
			} else if retErr != nil {
				reason = retErr.Error()
			}
			var cleanupErr error
			if lifecycle.mutated {
				cleanupErr = fsm.FailRecoverable(lifecycle.lease, lifecycle.checkpoint, reason,
					"inspect the pane and retry account rotation after verifying its process state")
			} else {
				cleanupErr = fsm.Abort(lifecycle.lease, reason)
			}
			if cleanupErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("release batch rotation lifecycle for pane %s: %w", limitedPanes[i].ID, cleanupErr))
			}
		}
	}()
	for i, p := range limitedPanes {
		if err := ctx.Err(); err != nil {
			return err
		}
		lease, err := fsm.Acquire(p.ID, "auth-restart", "", "auth_restart")
		if err != nil {
			return fmt.Errorf("acquire batch rotation lifecycle for pane %d (%s): %w", p.Index, p.ID, err)
		}
		lifecycles[i] = batchLifecycle{lease: lease, checkpoint: "preflight"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	activeCfg := cfg
	if activeCfg == nil {
		activeCfg = config.Default()
	}
	orchestrator := newRotateOrchestrator(activeCfg)
	// Pin each original shell and foreground agent before the operator may
	// spend an arbitrarily long time confirming the browser account.
	for i, p := range limitedPanes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := orchestrator.BindPane(p); err != nil {
			return fmt.Errorf("bind batch rotation pane %d (%s): %w", p.Index, p.ID, err)
		}
		preflightCtx, cancel := context.WithTimeout(ctx, tmux.DefaultCommandTimeout)
		check, err := orchestrator.PreflightRestart(preflightCtx, p.ID)
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return fmt.Errorf("preflight batch rotation pane %d (%s): %w", p.Index, p.ID, err)
		}
		if check == nil {
			return fmt.Errorf("preflight batch rotation pane %d (%s) returned no process guard", p.Index, p.ID)
		}
		lifecycles[i].check = check
	}
	recheckPane := func(i int) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		recheckCtx, cancel := context.WithTimeout(ctx, tmux.DefaultCommandTimeout)
		defer cancel()
		idle, err := lifecycles[i].check(recheckCtx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if err != nil {
			p := limitedPanes[i]
			return false, fmt.Errorf("recheck batch rotation pane %d (%s): %w", p.Index, p.ID, err)
		}
		return idle, nil
	}

	// A browser prompt can block or fail on EOF. Keep every agent running
	// until the operator confirms the account for the batch.
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Printf("\nConfirm the browser account before rotating %d limited panes.\n", len(limitedPanes))
	if activeCfg.Rotation.AutoOpenBrowser {
		openAccountsPage()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := orchestrator.PromptBrowserAuth(targetAccount); err != nil {
		return fmt.Errorf("browser auth prompt: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Validate every relaunch after confirmation, while all agents are still
	// running. A later pane's invalid template, token or workspace must not
	// strand an earlier pane that has already been stopped.
	for i, p := range limitedPanes {
		if err := ctx.Err(); err != nil {
			return err
		}
		restartCtx := auth.RestartContext{
			PaneID:      p.ID,
			Provider:    normalizedProviderName(p.Type),
			AgentType:   string(p.Type.Canonical()),
			TargetEmail: targetAccount,
			ModelAlias:  p.Variant,
			SessionName: session,
			PaneIndex:   p.Index,
			ProjectDir:  projectDir,
		}
		launch, err := orchestrator.PrepareNewAgentSession(ctx, restartCtx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return fmt.Errorf("prepare limited pane %d (%s) relaunch: %w", p.Index, p.ID, err)
		}
		if launch == nil {
			return fmt.Errorf("prepare limited pane %d (%s) returned no relaunch", p.Index, p.ID)
		}
		lifecycles[i].launch = launch
	}
	// Recheck the whole batch before its first termination, so a replacement
	// in a later pane cannot leave earlier, unchanged agents stopped.
	for i := range limitedPanes {
		if _, err := recheckPane(i); err != nil {
			return err
		}
	}

	var startErrs []error
	defer func() {
		if len(startErrs) > 0 {
			retErr = errors.Join(retErr, fmt.Errorf("batch rotation failed to restart one or more panes: %w", errors.Join(startErrs...)))
		}
	}()
	rotated := 0
	for i, p := range limitedPanes {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A turn can resume during confirmation or while other panes restart.
		// Recheck immediately before the first input to this physical pane.
		provider, _ := quotaProviderForAgentType(p.Type)
		info, err := rotateReadVisibleQuota(ctx, p, provider)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || quota.ClassifyRotation(info) != quota.RotationLimited {
			reason := "limit no longer visible"
			if err != nil {
				reason = err.Error()
			}
			fmt.Printf("  Skipping %s (pane %d): %s\n", p.Title, p.Index, reason)
			lifecycles[i].failure = errors.New(reason)
			continue
		}
		lifecycle := &lifecycles[i]
		idle, err := recheckPane(i)
		if err != nil {
			return err
		}
		if idle {
			lifecycle.failure = errors.New("agent already exited")
			fmt.Printf("  Skipping %s (pane %d): %s\n", p.Title, p.Index, lifecycle.failure)
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Printf("  Terminating %s (pane %d)...\n", p.Title, p.Index)
		lifecycle.mutated = true
		lifecycle.checkpoint = "terminate_session"
		if err := orchestrator.TerminateSession(p.ID, normalizedProviderName(p.Type)); err != nil {
			return fmt.Errorf("terminate limited pane %d (%s): %w", p.Index, p.ID, err)
		}
		// Once shutdown succeeds, finish this pane's bounded restart even if
		// the caller cancels. Cancellation still prevents stopping later panes.
		// Shell waiting and the prepared launcher retain their own deadlines.
		recoveryCtx := context.WithoutCancel(ctx)
		lifecycle.checkpoint = "wait_for_shell"
		if err := orchestrator.WaitForShellPrompt(p.ID, 5*time.Second); err != nil {
			return fmt.Errorf("wait for shell prompt in limited pane %d (%s): %w", p.Index, p.ID, err)
		}
		if err := fsm.Transition(lifecycle.lease, rotation.StateHandingOff, "relaunch_after_confirmation"); err != nil {
			return err
		}
		// Finish this restart before stopping the next agent. A later pane
		// can fail to drain without leaving earlier panes at a shell.
		fmt.Printf("  Starting %s...\n", p.Title)
		lifecycle.checkpoint = "start_new_session"
		if err := lifecycle.launch(recoveryCtx); err != nil {
			fmt.Printf("    Error starting: %v\n", err)
			lifecycle.failure = fmt.Errorf("start limited pane %d (%s): %w", p.Index, p.ID, err)
			startErrs = append(startErrs, lifecycle.failure)
			continue
		}
		lifecycle.checkpoint = "verifying"
		if err := fsm.Transition(lifecycle.lease, rotation.StateVerifying, "relaunch_submitted"); err != nil {
			lifecycle.failure = fmt.Errorf("verify batch rotation lifecycle for pane %s: %w", p.ID, err)
			startErrs = append(startErrs, lifecycle.failure)
			continue
		}
		if err := fsm.Complete(lifecycle.lease, "auth_restart_completed"); err != nil {
			lifecycle.failure = fmt.Errorf("complete batch rotation lifecycle for pane %s: %w", p.ID, err)
			startErrs = append(startErrs, lifecycle.failure)
			continue
		}
		lifecycle.completed = true
		rotated++
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(startErrs) == 0 {
		if rotated == 0 {
			fmt.Println("No panes still eligible for rotation.")
		} else {
			fmt.Println("\n✓ Batch rotation complete.")
		}
	}
	return nil
}

func resolveRotationProjectDir(ctx context.Context, session string, inferred bool) (string, error) {
	projectDir := resolveCommandProjectDirForSession(ctx, session, inferred)
	if projectDir == "" {
		return "", fmt.Errorf("getting project root failed")
	}
	return projectDir, nil
}

func executeRestartRotation(ctx context.Context, session string, pane tmux.Pane, provider, agentType, targetAccount, modelAlias string, inferred bool) error {
	// Initialize Orchestrator
	orchestrator := auth.NewOrchestrator(cfg)
	projectDir, err := resolveRotationProjectDir(ctx, session, inferred)
	if err != nil {
		return err
	}

	paneIdx := pane.Index
	paneID := pane.ID
	expectedPane := pane

	fmt.Printf("╔════════════════════════════════════════════════════════╗\n")
	fmt.Printf("║  ACCOUNT ROTATION - Restart Strategy                   ║\n")
	fmt.Printf("╠════════════════════════════════════════════════════════╣\n")
	fmt.Printf("║  Session: %-44s ║\n", session)
	fmt.Printf("║  Pane:    %-44d ║\n", paneIdx)
	fmt.Printf("║  Provider: %-43s ║\n", provider)
	fmt.Printf("╚════════════════════════════════════════════════════════╝\n\n")

	restartCtx := auth.RestartContext{
		PaneID:       paneID,
		Provider:     provider,
		AgentType:    agentType,
		TargetEmail:  targetAccount,
		ModelAlias:   modelAlias,
		SessionName:  session,
		PaneIndex:    paneIdx,
		ProjectDir:   projectDir,
		ExpectedPane: &expectedPane,
	}

	if err := orchestrator.ExecuteRestartStrategy(ctx, restartCtx); err != nil {
		return err
	}

	fmt.Println("\n✓ Rotation complete! New session started.")
	fmt.Println("  The new session will use your currently active browser account.")

	return nil
}

// executeForcedRotation rotates a wedged pane in bounded time (ntm-qdtd /
// AP-14): the interactive strategies need the CLI to cooperate, which is
// exactly what a wedged CLI cannot do, so they used to burn the full 5-minute
// auth timeout and push operators to raw tmux. This path tries the graceful
// exit choreography first, escalates to a process-tree kill, and relaunches —
// each step bounded in seconds and verified via the lifecycle verbs.
var forcedRotationLifecycleTuning func(*robot.LifecycleOptions)

func executeForcedRotation(ctx context.Context, session string, pane tmux.Pane, targetAccount string) (retErr error) {
	if ctx == nil {
		return fmt.Errorf("forced rotation context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	paneID := pane.ID

	fsm := rotation.DefaultLifecycleCoordinator()
	lease, err := fsm.Acquire(paneID, "auth-force-rotate", "", "auth_force_rotate")
	if err != nil {
		return fmt.Errorf("acquire forced rotation lifecycle lease: %w", err)
	}
	mutated, completed := false, false
	checkpoint := "preflight"
	defer func() {
		if err := ctx.Err(); err != nil && !errors.Is(retErr, err) {
			retErr = errors.Join(retErr, err)
		}
		if completed {
			return
		}
		reason := "forced rotation interrupted before completion"
		if retErr != nil {
			reason = retErr.Error()
		}
		var cleanupErr error
		if mutated {
			cleanupErr = fsm.FailRecoverable(lease, checkpoint, reason, "inspect the pane process state and retry forced rotation")
		} else {
			cleanupErr = fsm.Abort(lease, reason)
		}
		if cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release forced rotation lifecycle lease: %w", cleanupErr))
		}
	}()

	fmt.Printf("Forced rotation: session=%s pane=%d (%s)\n", session, pane.Index, paneID)

	opts := robot.LifecycleOptions{
		Session:      session,
		Panes:        []string{paneID},
		Relaunch:     true,
		ExpectedPane: &pane,
	}
	if forcedRotationLifecycleTuning != nil {
		forcedRotationLifecycleTuning(&opts)
	}
	fmt.Println("Step 1/2: Graceful exit (double Ctrl+C), hard kill if the CLI is wedged...")
	checkpoint = "exit_cli"
	result, err := robot.GetExitCLI(ctx, opts)
	if err != nil {
		return err
	}
	outcome := lifecycleOutcomeForPane(result.Results, paneID)
	if outcome == nil {
		return fmt.Errorf("pane %s produced no lifecycle result: %s", paneID, result.Error)
	}
	mutated = outcome.MutationAttempted
	if outcome.Refused || outcome.VerificationFailed || outcome.PaneState != "present" ||
		outcome.ProcessState == "unknown" || !outcome.ShellPreserved {
		return fmt.Errorf("refusing to escalate or relaunch pane %s: the original shell was not verified after graceful exit (%s)", paneID, outcome.Detail)
	}
	if !outcome.Exited {
		if outcome.ProcessState != "running" || outcome.ProcessIdentity == nil {
			return fmt.Errorf("refusing to escalate pane %s without a confirmed original live process", paneID)
		}
		// A graceful stop can finish after its final observation. Carry its
		// fenced identity into fallback even if cancellation arrives here;
		// the kill verb may reconcile that exit, but canceled ctx forbids signals.
		fmt.Println("  CLI did not exit gracefully; escalating to process-tree kill...")
		checkpoint = "kill_agent"
		opts.ExpectedPane = &tmux.Pane{
			ID: outcome.Target, PID: outcome.ShellPID, Type: tmux.AgentType(outcome.AgentType),
		}
		opts.ExpectedProcesses = outcome.ProcessIdentity
		killResult, err := robot.GetKillAgent(ctx, opts)
		if err != nil {
			return err
		}
		outcome = lifecycleOutcomeForPane(killResult.Results, paneID)
		if outcome == nil {
			return fmt.Errorf("pane %s produced no lifecycle result: %s", paneID, killResult.Error)
		}
		mutated = mutated || outcome.MutationAttempted
		if outcome.Refused || outcome.VerificationFailed || outcome.PaneState != "present" ||
			outcome.ProcessState == "unknown" || !outcome.ShellPreserved {
			return fmt.Errorf("could not verify the original shell after process-tree kill in pane %s (%s); further recovery requires fresh inspection", paneID, outcome.Detail)
		}
		if !outcome.Exited {
			return fmt.Errorf("original agent process remains active after process-tree kill (%s); inspect the pane before further recovery", outcome.Detail)
		}
		fmt.Printf("  ✓ Agent process tree exited (shell preserved: %v)\n", outcome.ShellPreserved)
	} else {
		fmt.Println("  ✓ Agent CLI exited; pane and shell preserved")
	}
	if !outcome.Relaunched {
		return fmt.Errorf("agent CLI was stopped but did not relaunch: %s", outcome.Detail)
	}
	checkpoint = "verifying"
	if err := fsm.Transition(lease, rotation.StateHandingOff, "forced_relaunch_submitted"); err != nil {
		return err
	}
	if err := fsm.Transition(lease, rotation.StateVerifying, "forced_relaunch_verified"); err != nil {
		return err
	}
	if err := fsm.Complete(lease, "forced_rotation_completed"); err != nil {
		return err
	}
	completed = true
	fmt.Println("Step 2/2: Relaunched agent CLI under the currently active account")
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("forced rotation recovered pane %s and verified its replacement before reporting cancellation: %w", paneID, err)
	}
	if targetAccount != "" && !strings.HasPrefix(targetAccount, "<") {
		fmt.Printf("\nTarget account: %s\n", targetAccount)
		fmt.Println("If the relaunched CLI is still on the old account, switch the active browser account and rerun, or use 'ntm rotate' without --force once the CLI is responsive.")
	}
	fmt.Println("\n✓ Forced rotation complete (bounded, no CLI cooperation required).")
	return nil
}

func lifecycleOutcomeForPane(results []robot.LifecyclePaneResult, paneID string) *robot.LifecyclePaneResult {
	for i := range results {
		if results[i].Target == paneID {
			return &results[i]
		}
	}
	return nil
}

func executeReauthRotation(ctx context.Context, session string, paneIdx int, paneID, provider string, timeout time.Duration) error {
	fmt.Printf("╔════════════════════════════════════════════════════════╗\n")
	fmt.Printf("║  ACCOUNT ROTATION - Re-auth Strategy                   ║\n")
	fmt.Printf("╠════════════════════════════════════════════════════════╣\n")
	fmt.Printf("║  Session: %-44s ║\n", session)
	fmt.Printf("║  Pane:    %-44d ║\n", paneIdx)
	fmt.Printf("║  Provider: %-43s ║\n", provider)
	fmt.Printf("╚════════════════════════════════════════════════════════╝\n\n")

	prov := rotation.GetProvider(provider)
	if prov == nil {
		return fmt.Errorf("unknown provider: %s", provider)
	}

	if !prov.SupportsReauth() {
		return fmt.Errorf("re-auth strategy not supported for provider %s (try restart strategy)", prov.Name())
	}

	// Claude is the only provider with a specialized re-auth flow; other
	// providers get an explicit pending error below and are covered by the
	// restart strategy instead.
	if prov.Name() != "Claude" {
		return fmt.Errorf("re-auth flow implementation pending for %s", prov.Name())
	}

	continuation := prov.ContinuationPrompt()
	if cfg != nil && cfg.Rotation.ContinuationPrompt != "" {
		continuation = cfg.Rotation.ContinuationPrompt
	}
	fmt.Printf("Re-authenticating with %s...\n", prov.LoginCommand())
	fmt.Println("  Complete the browser authentication when prompted...")
	if patterns := prov.AuthSuccessPatterns(); len(patterns) > 0 {
		fmt.Printf("  Watching for auth confirmation (%s)...\n", strings.Join(patterns, " / "))
	}

	if err := newReauthRotationOrchestrator(cfg).ExecuteReauthStrategy(ctx, paneID, timeout, continuation, func(result auth.AuthResult) {
		switch result.State {
		case auth.AuthNeedsBrowser:
			fmt.Printf("\n  Browser auth URL: %s\n", result.URL)
			fmt.Println("  Complete the authentication in your browser...")
		case auth.AuthNeedsChallenge:
			fmt.Println("  Challenge code required (SSH/remote mode)")
			fmt.Println("  Enter the code displayed in the browser into the agent pane")
		}
	}); err != nil {
		return fmt.Errorf("re-authenticating pane: %w", err)
	}

	fmt.Println("\n✓ Re-auth complete! Session context preserved.")

	return nil
}

// openAccountsPage prints the Google accounts URL as a tip. Deliberately does
// not auto-open a browser: rotation often runs over SSH or inside tmux where
// stealing focus (or having no display) would be worse than a printed link.
func openAccountsPage() {
	fmt.Println("  Tip: Visit https://accounts.google.com to switch accounts")
}
