package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/cm"
	"github.com/Dicklesworthstone/ntm/internal/output"
	"github.com/Dicklesworthstone/ntm/internal/supervisor"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Interact with CASS Memory (cm) system",
	}

	cmd.AddCommand(
		newMemoryServeCmd(),
		newMemoryStatusCmd(),
		newMemoryContextCmd(),
		newMemoryOutcomeCmd(),
		newMemoryPrivacyCmd(),
	)

	return cmd
}

func newMemoryServeCmd() *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the CASS Memory (cm) daemon under NTM supervision (foreground)",
		Long: `Run the CASS Memory (cm) daemon in the foreground under the NTM supervisor.

The supervisor launches 'cm serve', restarts it on crashes with backoff, and
health-checks it with an MCP JSON-RPC round-trip at the daemon root (cm speaks
MCP only; it has no REST /health endpoint). State transitions are printed here
and appended to .ntm/logs/. Stop with Ctrl-C.

Note: 'ntm spawn' does NOT start the memory daemon; only 'ntm monitor' and this
command run the supervisor. This is the one obvious way to run cm by hand.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMemoryServe(cmd.Context(), cmd.OutOrStdout(), port)
		},
	}
	cmd.Flags().IntVar(&port, "port", 8200, "Port for the cm daemon to listen on")
	return cmd
}

// memoryServePollInterval is how often runMemoryServe samples supervisor state
// for transition reporting. Package-level so tests can tighten it.
var memoryServePollInterval = 500 * time.Millisecond

// memoryServeRestartBackoffMax, memoryServeHealthInterval, and
// memoryServeStartupDelay override supervisor timing budgets when non-zero;
// production leaves them zero for supervisor defaults.
var (
	memoryServeRestartBackoffMax time.Duration
	memoryServeHealthInterval    time.Duration
	memoryServeStartupDelay      time.Duration
)

// runMemoryServe supervises the cm daemon in the foreground until ctx is
// cancelled (Ctrl-C) or the daemon reaches a terminal recovery failure.
func runMemoryServe(ctx context.Context, out io.Writer, port int) error {
	// Fail fast and loud when cm is not installed: the most common real-world
	// failure must not become a silent launch-retry loop.
	if _, err := exec.LookPath("cm"); err != nil {
		return fmt.Errorf("cm binary not found in PATH: %w\ninstall CASS Memory first (https://github.com/Dicklesworthstone/cass_memory), then re-run 'ntm memory serve'", err)
	}

	dir, err := os.Getwd()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	sessionID := fmt.Sprintf("memory-serve-%d", os.Getpid())
	sup, err := supervisor.New(supervisor.Config{
		SessionID:         sessionID,
		ProjectDir:        dir,
		HealthInterval:    memoryServeHealthInterval,
		MaxRestarts:       supervisor.DefaultMaxRestarts,
		RestartBackoffMax: memoryServeRestartBackoffMax,
		StartupDelay:      memoryServeStartupDelay,
	})
	if err != nil {
		return fmt.Errorf("initialize supervisor: %w", err)
	}
	defer sup.Shutdown()

	var spec supervisor.DaemonSpec
	found := false
	for _, s := range supervisor.DefaultSpecs() {
		if s.Name == "cm" {
			spec = s
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("internal error: no 'cm' daemon spec in supervisor defaults")
	}
	if port > 0 {
		spec.DefaultPort = port
	}

	if err := sup.Start(spec); err != nil {
		return fmt.Errorf("start cm daemon: %w", err)
	}

	d, ok := sup.GetDaemon("cm")
	if !ok {
		return fmt.Errorf("internal error: cm daemon not tracked after start")
	}
	fmt.Fprintf(out, "Supervising cm daemon (pid=%d port=%d state=%s)\n", d.PID, d.Port, d.State)
	fmt.Fprintf(out, "Logs: %s\n", filepath.Join(dir, ".ntm", "logs", fmt.Sprintf("cm-%s.log", sessionID)))
	fmt.Fprintln(out, "Press Ctrl-C to stop.")

	lastState := d.State
	ticker := time.NewTicker(memoryServePollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(out, "Shutting down cm daemon...")
			if err := sup.Shutdown(); err != nil {
				return fmt.Errorf("shutdown: %w", err)
			}
			fmt.Fprintln(out, "cm daemon stopped.")
			return nil
		case <-ticker.C:
			d, ok := sup.GetDaemon("cm")
			if !ok {
				return fmt.Errorf("cm daemon disappeared from supervisor")
			}
			if d.State != lastState {
				fmt.Fprintf(out, "cm daemon state: %s -> %s (pid=%d restarts=%d)\n", lastState, d.State, d.PID, d.Restarts)
				lastState = d.State
			}
			if d.State == supervisor.StateFailed {
				// Ownership/persistence failures can stop recovery before the
				// retry budget is exhausted. Do not wait forever in that state.
				if d.LastError != "" {
					return fmt.Errorf("cm daemon recovery stopped: %s; see .ntm/logs/cm-%s.log", d.LastError, sessionID)
				}
				return fmt.Errorf("cm daemon failed permanently after %d restart attempts; see .ntm/logs/cm-%s.log", d.Restarts-1, sessionID)
			}
		}
	}
}

func newMemoryStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Check CASS Memory (cm) CLI and daemon health",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := os.Getwd()
			if err != nil {
				return err
			}

			cliClient := cm.NewCLIClient()
			cliAvailable := cliClient.IsInstalled()

			type memoryStatusReport struct {
				CLIAvailable  bool   `json:"cli_available"`
				DaemonRunning bool   `json:"daemon_running"`
				DaemonHealthy bool   `json:"daemon_healthy"`
				SessionID     string `json:"session_id,omitempty"`
				Port          int    `json:"port,omitempty"`
				DaemonError   string `json:"daemon_error,omitempty"`
			}

			report := memoryStatusReport{
				CLIAvailable: cliAvailable,
			}

			if sessionID, findErr := findSessionID(dir); findErr == nil {
				report.SessionID = sessionID
				if daemonClient, clientErr := cm.NewClient(dir, sessionID); clientErr == nil {
					report.DaemonRunning = true
					report.Port = daemonClient.Port()
					ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
					defer cancel()
					if healthErr := daemonClient.Health(ctx); healthErr == nil {
						report.DaemonHealthy = true
					} else {
						report.DaemonError = healthErr.Error()
					}
				} else {
					report.DaemonError = clientErr.Error()
				}
			}

			if IsJSONOutput() {
				return output.PrintJSON(report)
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "CM CLI available: %v\n", report.CLIAvailable)
			if report.DaemonRunning {
				fmt.Fprintf(out, "CM daemon: session=%s port=%d healthy=%v\n", report.SessionID, report.Port, report.DaemonHealthy)
				if report.DaemonError != "" {
					fmt.Fprintf(out, "CM daemon error: %s\n", report.DaemonError)
				}
			} else {
				fmt.Fprintln(out, "CM daemon: not running in current directory")
			}
			return nil
		},
	}
}

func newMemoryContextCmd() *cobra.Command {
	var (
		recovery bool
		maxRules int
	)
	cmd := &cobra.Command{
		Use:   "context <task>",
		Short: "Get relevant context for a task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			task := args[0]

			dir, err := os.Getwd()
			if err != nil {
				return err
			}

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			if !recovery {
				if sessionID, findErr := findSessionID(dir); findErr == nil {
					if client, clientErr := cm.NewClient(dir, sessionID); clientErr == nil {
						// `dir` is the project directory the user invoked us from; pass it
						// as the workspace scope so same-basename projects don't bleed
						// memory results into each other (#132).
						ctxResult, rpcErr := client.GetContext(ctx, task, dir)
						if rpcErr == nil {
							truncateCMContextResult(ctxResult, maxRules)
							return output.PrintJSON(ctxResult)
						}
					}
				}
			}

			cliClient := cm.NewCLIClient()
			if !cliClient.IsInstalled() {
				return cm.ErrNotInstalled
			}
			cliResp, err := cliClient.GetContext(ctx, task, dir)
			if err != nil {
				return err
			}
			if cliResp != nil && maxRules > 0 {
				if len(cliResp.RelevantBullets) > maxRules {
					cliResp.RelevantBullets = cliResp.RelevantBullets[:maxRules]
				}
				if len(cliResp.AntiPatterns) > maxRules {
					cliResp.AntiPatterns = cliResp.AntiPatterns[:maxRules]
				}
			}

			if recovery {
				formatted := cliClient.FormatForRecovery(cliResp)
				if IsJSONOutput() {
					return output.PrintJSON(map[string]any{
						"context":           cliResp,
						"recovery_markdown": formatted,
					})
				}
				_, err = fmt.Fprint(cmd.OutOrStdout(), formatted)
				return err
			}

			return output.PrintJSON(cliResp)
		},
	}
	cmd.Flags().BoolVar(&recovery, "recovery", false, "Format context as markdown recovery summary")
	cmd.Flags().IntVar(&maxRules, "max-rules", 10, "Maximum rules per section when formatting context")
	return cmd
}

func newMemoryOutcomeCmd() *cobra.Command {
	var rules []string
	var session string
	cmd := &cobra.Command{
		Use:   "outcome <success|failure|partial>",
		Short: "Record task outcome feedback",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			statusStr := args[0]
			var status cm.OutcomeStatus
			switch statusStr {
			case "success":
				status = cm.OutcomeSuccess
			case "failure":
				status = cm.OutcomeFailure
			case "partial":
				status = cm.OutcomePartial
			default:
				return fmt.Errorf("invalid status: %s", statusStr)
			}

			dir, err := os.Getwd()
			if err != nil {
				return err
			}

			report := cm.OutcomeReport{
				Status:    status,
				RuleIDs:   rules,
				Workspace: dir,
			}

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			sessionID := session
			if sessionID == "" {
				sessions, err := memoryDaemonSessionIDs(dir)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if len(sessions) > 1 {
					return fmt.Errorf("multiple memory daemon sessions in %s; select one with --session", dir)
				}
				if len(sessions) == 1 {
					sessionID = sessions[0]
				}
			}
			if sessionID != "" {
				if err := tmux.ValidateSessionName(sessionID); err != nil {
					return err
				}
				client, err := cm.NewClient(dir, sessionID)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if err == nil {
					probe, cancel := context.WithTimeout(ctx, 2*time.Second)
					healthy := client.Health(probe) == nil
					cancel()
					if healthy {
						// A failed write can still have reached CM. Never
						// replay it on a different transport.
						return client.RecordOutcome(ctx, report)
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			client := cm.NewCLIClient()
			if !client.IsInstalled() {
				return cm.ErrNotInstalled
			}
			return client.RecordOutcome(ctx, sessionID, report)
		},
	}
	cmd.Flags().StringSliceVar(&rules, "rules", nil, "Comma-separated list of rule IDs applied")
	cmd.Flags().StringVar(&session, "session", "", "CM session to credit (or use --rules for manual CLI feedback)")
	return cmd
}

func truncateCMContextResult(res *cm.ContextResult, maxRules int) {
	if res == nil || maxRules <= 0 {
		return
	}
	if len(res.RelevantBullets) > maxRules {
		res.RelevantBullets = res.RelevantBullets[:maxRules]
	}
	if len(res.AntiPatterns) > maxRules {
		res.AntiPatterns = res.AntiPatterns[:maxRules]
	}
}

func findSessionID(dir string) (string, error) {
	sessions, err := memoryDaemonSessionIDs(dir)
	if err != nil {
		return "", err
	}
	if len(sessions) == 0 {
		return "", fmt.Errorf("no running memory daemon found in %s", filepath.Join(dir, ".ntm", "pids"))
	}
	return sessions[0], nil
}

func memoryDaemonSessionIDs(dir string) ([]string, error) {
	pidsDir := filepath.Join(dir, ".ntm", "pids")
	if dir == "" {
		pidsDir = filepath.Join(".ntm", "pids")
	}
	entries, err := os.ReadDir(pidsDir)
	if err != nil {
		return nil, fmt.Errorf("could not find %s (run from project root): %w", pidsDir, err)
	}

	var sessions []string
	for _, entry := range entries {
		name := entry.Name()
		if len(name) > 7 && name[:3] == "cm-" && name[len(name)-4:] == ".pid" {
			sessions = append(sessions, name[3:len(name)-4])
		}
	}
	return sessions, nil
}

func newMemoryPrivacyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "privacy",
		Short: "Manage cross-agent privacy settings",
		Long: `Manage privacy controls for cross-agent enrichment in CASS Memory.

Cross-agent enrichment allows agents to share relevant context and learned rules
with each other. By default, this is disabled for privacy. You can enable it
and control which agents can participate.

Examples:
  ntm memory privacy status           # Show privacy settings
  ntm memory privacy enable           # Enable cross-agent enrichment
  ntm memory privacy disable          # Disable cross-agent enrichment
  ntm memory privacy allow GreenLake  # Allow specific agent
  ntm memory privacy deny BlueCat     # Remove agent from allowlist`,
	}

	cmd.AddCommand(
		newMemoryPrivacyStatusCmd(),
		newMemoryPrivacyEnableCmd(),
		newMemoryPrivacyDisableCmd(),
		newMemoryPrivacyAllowCmd(),
		newMemoryPrivacyDenyCmd(),
	)

	return cmd
}

func newMemoryPrivacyStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show cross-agent privacy settings",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCMPrivacyCommand(cmd.Context(), "status", "--json")
		},
	}
}

func newMemoryPrivacyEnableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "enable [agents...]",
		Short: "Enable cross-agent enrichment",
		Long: `Enable cross-agent enrichment. Optionally specify agents to auto-allow.
This requires explicit consent as it allows sharing data between agents.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmdArgs := []string{"enable", "--json"}
			for _, arg := range args {
				trimmed := strings.TrimSpace(arg)
				if trimmed == "" || strings.HasPrefix(trimmed, "-") {
					return fmt.Errorf("invalid agent name %q", arg)
				}
				cmdArgs = append(cmdArgs, trimmed)
			}
			return runCMPrivacyCommand(cmd.Context(), cmdArgs...)
		},
	}
}

func newMemoryPrivacyDisableCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "disable",
		Short: "Disable cross-agent enrichment",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCMPrivacyCommand(cmd.Context(), "disable", "--json")
		},
	}
}

func newMemoryPrivacyAllowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "allow <agent>",
		Short: "Allow a specific agent for cross-agent enrichment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentName := strings.TrimSpace(args[0])
			if agentName == "" || strings.HasPrefix(agentName, "-") {
				return fmt.Errorf("invalid agent name %q", args[0])
			}
			return runCMPrivacyCommand(cmd.Context(), "allow", agentName, "--json")
		},
	}
}

func newMemoryPrivacyDenyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "deny <agent>",
		Short: "Remove an agent from the cross-agent allowlist",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentName := strings.TrimSpace(args[0])
			if agentName == "" || strings.HasPrefix(agentName, "-") {
				return fmt.Errorf("invalid agent name %q", args[0])
			}
			return runCMPrivacyCommand(cmd.Context(), "deny", agentName, "--json")
		},
	}
}

// runCMPrivacyCommand executes a cm privacy subcommand
func runCMPrivacyCommand(ctx context.Context, args ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	dir, err := os.Getwd()
	if err != nil {
		return err
	}

	fullArgs := append([]string{"privacy"}, args...)
	cmd := exec.CommandContext(ctx, "cm", fullArgs...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return cmd.Run()
}
