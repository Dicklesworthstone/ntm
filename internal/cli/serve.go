package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/integrations/pt"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/serve"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/webui"
)

func newServeCmd() *cobra.Command {
	opts := serveOptions{
		Host:     "127.0.0.1",
		Port:     serve.DefaultPort,
		AuthMode: "local",
	}

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start HTTP server with REST API and event streaming",
		Long: `Start a local HTTP server providing REST API and SSE event streaming
for dashboards, monitoring tools, and robot consumption.

API Endpoints:
  GET /api/sessions          List all sessions
  GET /api/sessions/:id      Get session details
  GET /api/sessions/:id/agents  Get agents in session
  GET /api/sessions/:id/events  Get recent events for session
  GET /api/robot/status      Robot status (JSON)
  GET /api/robot/health      Robot health (JSON)
  GET /events                Server-Sent Events stream
  GET /health                Health check

Examples:
  ntm serve                              # Start on default port
  ntm serve --port 8080                  # Start on custom port
  ntm serve --project-dir ./myproject    # Scope mail, beads, and jobs to a project
  ntm serve --host 0.0.0.0 --auth-mode api_key --api-key $KEY
  ntm serve --auth-mode oidc --oidc-issuer https://issuer --oidc-jwks-url https://issuer/.well-known/jwks.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServe(opts)
		},
	}

	registerServerFlags(cmd, &opts, true)

	return cmd
}

func newWebCmd() *cobra.Command {
	opts := serveOptions{
		Host:     "127.0.0.1",
		Port:     serve.DefaultPort,
		AuthMode: "local",
		Web:      true,
	}

	cmd := &cobra.Command{
		Use:   "web",
		Short: "Start the NTM server with the embedded web dashboard",
		Long: `Start the HTTP server (identical to ` + "`ntm serve`" + `) with the embedded
web dashboard mounted at /. The dashboard is the static export of web/,
compiled into the binary at build time, so its version is always in lockstep
with the binary.

Examples:
  ntm web                    # Dashboard + API on http://127.0.0.1:7337
  ntm web --port 8080        # Custom port
  ntm web --project-dir .    # Scope the dashboard and API to this project
  ntm web --host 0.0.0.0 --auth-mode oidc --oidc-issuer https://issuer --oidc-jwks-url https://issuer/.well-known/jwks.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServe(opts)
		},
	}

	registerServerFlags(cmd, &opts, false)

	return cmd
}

func registerServerFlags(cmd *cobra.Command, opts *serveOptions, includeWebToggle bool) {
	cmd.Flags().StringVar(&opts.Host, "host", opts.Host, "HTTP bind host (default 127.0.0.1)")
	cmd.Flags().IntVar(&opts.Port, "port", opts.Port, "HTTP server port")
	cmd.Flags().StringVar(&opts.ProjectDir, "project-dir", "", "Server-wide project directory for mail, beads, and jobs (optional)")
	cmd.Flags().IntVar(&opts.JobConcurrency, "job-concurrency", serve.DefaultJobConcurrency, "Maximum concurrent async jobs")
	cmd.Flags().IntVar(&opts.JobQueueCapacity, "job-queue-capacity", serve.DefaultJobQueueCapacity, "Maximum waiting async jobs")
	cmd.Flags().StringVar(&opts.AuthMode, "auth-mode", opts.AuthMode, "Auth mode: local|api_key|oidc|mtls")
	cmd.Flags().StringVar(&opts.APIKey, "api-key", "", "API key for api_key auth mode")
	cmd.Flags().StringVar(&opts.OIDCIssuer, "oidc-issuer", "", "OIDC issuer URL for oidc auth mode")
	cmd.Flags().StringVar(&opts.OIDCAudience, "oidc-audience", "", "OIDC audience for oidc auth mode")
	cmd.Flags().StringVar(&opts.OIDCJWKSURL, "oidc-jwks-url", "", "JWKS URL for oidc auth mode")
	cmd.Flags().StringVar(&opts.MTLSCert, "mtls-cert", "", "Server TLS cert file for mtls auth mode")
	cmd.Flags().StringVar(&opts.MTLSKey, "mtls-key", "", "Server TLS key file for mtls auth mode")
	cmd.Flags().StringVar(&opts.MTLSCA, "mtls-ca", "", "Client CA bundle for mtls auth mode")
	cmd.Flags().StringVar(&opts.MTLSClientCN, "mtls-client-cn", "", "Required client certificate Common Name (CN) for mtls auth mode (optional)")
	cmd.Flags().StringArrayVar(&opts.CORSAllowOrigins, "cors-allow-origin", nil, "Allowed CORS origins (repeatable). Defaults to localhost only.")
	cmd.Flags().StringVar(&opts.PublicBaseURL, "public-base-url", "", "Public base URL for external clients (optional)")
	if includeWebToggle {
		cmd.Flags().BoolVar(&opts.Web, "web", false, "Also serve the embedded web dashboard at / (same as `ntm web`)")
	}
}

type serveOptions struct {
	JobConcurrency   int
	JobQueueCapacity int

	Web              bool
	Host             string
	Port             int
	PublicBaseURL    string
	ProjectDir       string
	AuthMode         string
	APIKey           string
	OIDCIssuer       string
	OIDCAudience     string
	OIDCJWKSURL      string
	MTLSCert         string
	MTLSKey          string
	MTLSCA           string
	MTLSClientCN     string
	CORSAllowOrigins []string
}

// serveStateMaintenance keeps serve's runtime state current and bounded until
// ctx ends: an immediate asynchronous projection refresh after listener bind
// (transitioning projection_state from "warming_up" to "ready" or "degraded"),
// periodic normalized projection refreshes every refreshEvery, and a full
// state-store GC (stale projections and source health, resolved incidents,
// expired attention and audit rows, compacted audit_decision_log, completed
// send operations, idle output watermarks) at start and every gcEvery.
func serveStateMaintenance(ctx context.Context, store *state.Store, projectDirFn func() string, refreshEvery, gcEvery time.Duration, setProjectionState func(string)) {
	collect := func() {
		if ctx.Err() != nil {
			return
		}
		result, err := store.RunGC(state.RuntimeGCConfig{})
		if err != nil {
			slog.Warn("state store GC failed", "err", err)
			return
		}
		slog.Debug("state store GC", "result", result)
	}
	refreshOnce := func() {
		if ctx.Err() != nil {
			return
		}
		projectDir := ""
		if projectDirFn != nil {
			projectDir = projectDirFn()
		}
		refreshCtx, refreshCancel := context.WithTimeout(ctx, 10*time.Second)
		err := robot.RefreshNormalizedProjection(refreshCtx, store, projectDir, "")
		refreshCancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("normalized projection refresh failed", "err", err)
				if setProjectionState != nil {
					setProjectionState("degraded")
				}
			}
			return
		}
		if setProjectionState != nil {
			setProjectionState("ready")
		}
	}

	collect()
	refreshOnce()

	refresh := time.NewTicker(refreshEvery)
	defer refresh.Stop()
	gc := time.NewTicker(gcEvery)
	defer gc.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-refresh.C:
			refreshOnce()
		case <-gc.C:
			collect()
		}
	}
}

// startServeProcessTriage starts the process-triage health monitor when
// [integrations.process_triage] is enabled and pt's passive watch is
// available, publishing its classification changes and alerts to feed (the
// durable attention feed). Robot agent-health readers in this process see its
// states. It returns the monitor's stop function, or nil when not started.
func startServeProcessTriage(ctx context.Context, cfg *config.Config, feed *robot.AttentionFeed) func() {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	ptCfg := config.DefaultProcessTriageConfig()
	ranoDatabase := config.DefaultRanoConfig().SQLitePath
	if cfg != nil {
		ptCfg = cfg.Integrations.ProcessTriage
		ranoDatabase = cfg.Integrations.Rano.SQLitePath
	}
	if !ptCfg.Enabled {
		return nil
	}
	monitor := pt.InitGlobalMonitor(&ptCfg,
		pt.WithRanoDatabase(ranoDatabase),
		pt.WithStateChangeCallback(func(change pt.ClassificationStateChange) {
			if feed == nil {
				return
			}
			feed.PublishPTStateChange(change)
		}),
		pt.WithAlertCallback(func(alert pt.Alert) {
			if feed == nil {
				return
			}
			feed.PublishPTAlert(alert)
		}),
	)
	if err := monitor.StartContext(ctx); err != nil {
		slog.Warn("process triage monitor start failed", "err", err)
		return nil
	}
	return monitor.Stop
}

func runServe(opts serveOptions) error {
	var rateLimit config.ServeRateLimitConfig
	if cfg != nil {
		rateLimit = cfg.Serve.RateLimit
	}
	// Reject malformed admission controls before opening persistent state.
	if err := config.ValidateServeRateLimitConfig(&rateLimit); err != nil {
		return err
	}
	// Reject an unusable project before opening state or starting background
	// monitors, and pass one canonical identity to every project-scoped route.
	projectDir, err := serve.ResolveProjectDir(opts.ProjectDir)
	if err != nil {
		return fmt.Errorf("invalid --project-dir: %w", err)
	}
	// Open state store
	stateStore, err := state.Open("")
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	defer stateStore.Close()

	// Ensure migrations are applied
	if err := stateStore.Migrate(); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}

	feed := robot.NewAttentionFeed(
		robot.DefaultAttentionFeedConfig(),
		robot.WithAttentionStore(stateStore),
	)
	robot.SetAttentionFeed(feed)
	// Later defers stop producers and drain the event bus first. Release then
	// flushes and joins this exact feed before the earlier store-close defer.
	defer robot.ReleaseAttentionFeed(feed)
	// Lifecycle events published in this process (agent and session events,
	// assignment changes) reach the durable feed as well (bd-viwo4).
	unsubscribeBus := feed.SubscribeEventBus(events.DefaultBus)
	busEventsPersistedLive.Store(true)
	defer func() {
		drainEvents()
		unsubscribeBus()
	}()

	mode, err := serve.ParseAuthMode(opts.AuthMode)
	if err != nil {
		return err
	}
	// Open the audit store so mutating REST/WS actions are recorded. The store is
	// owned here, not by the server, because opening it creates files and starts a
	// retention goroutine — work that must not happen in serve.New. Auditing is
	// best-effort: if the store cannot be opened the server still starts, but that
	// is logged loudly because every mutating action then goes unrecorded.
	var auditStore *serve.AuditStore
	if auditDir, err := serve.DefaultAuditDir(); err != nil {
		slog.Error("serve: audit store unavailable, mutating actions will not be recorded", "error", err)
	} else if store, err := serve.NewAuditStore(serve.DefaultAuditStoreConfig(auditDir)); err != nil {
		slog.Error("serve: audit store unavailable, mutating actions will not be recorded", "dir", auditDir, "error", err)
	} else {
		auditStore = store
		defer func() {
			if err := store.Close(); err != nil {
				slog.Warn("serve: closing audit store", "error", err)
			}
		}()
	}

	// Scrub secrets/PII out of REST bodies and WebSocket frames when the operator
	// configured a mode that is supposed to change content. `warn` — the shipped
	// default — only logs findings, so honoring it here would add a regex scan to
	// every HTTP response and every pane-output frame for every user while
	// redacting nothing; root.go's write-time hooks already cover warn on the
	// persistence surfaces. Leaving this nil reproduces the previous (always
	// inert) behavior exactly.
	var redactionCfg *serve.RedactionConfig
	if cfg != nil {
		libCfg := cfg.Redaction.ToRedactionLibConfig()
		if libCfg.Mode == redaction.ModeRedact || libCfg.Mode == redaction.ModeBlock {
			redactionCfg = &serve.RedactionConfig{Enabled: true, Config: libCfg}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		srv         *serve.Server
		bgStartOnce sync.Once
		bgWG        sync.WaitGroup
		ptMu        sync.Mutex
		stopPT      func()
	)
	startBackground := func(string) {
		bgStartOnce.Do(func() {
			bgWG.Add(2)
			go func() {
				defer bgWG.Done()
				if ctx.Err() != nil {
					return
				}
				fn := startServeProcessTriage(ctx, cfg, feed)
				if fn == nil {
					return
				}
				ptMu.Lock()
				if ctx.Err() != nil {
					ptMu.Unlock()
					fn()
					return
				}
				stopPT = fn
				ptMu.Unlock()
			}()

			go func() {
				defer bgWG.Done()
				serveStateMaintenance(ctx, stateStore, srv.ProjectDirSnapshot, 15*time.Second, time.Hour, srv.SetProjectionState)
			}()
		})
	}

	serverCfg := serve.Config{
		JobConcurrency:   opts.JobConcurrency,
		JobQueueCapacity: opts.JobQueueCapacity,
		RateLimit:        rateLimit,
		OnListening:      startBackground,

		Host:           opts.Host,
		Port:           opts.Port,
		PublicBaseURL:  opts.PublicBaseURL,
		ProjectDir:     projectDir,
		Version:        Version,
		EventBus:       events.DefaultBus,
		StateStore:     stateStore,
		AllowedOrigins: opts.CORSAllowOrigins,
		AuditStore:     auditStore,
		Redaction:      redactionCfg,
		Auth: serve.AuthConfig{
			Mode:   mode,
			APIKey: opts.APIKey,
			OIDC: serve.OIDCConfig{
				Issuer:   opts.OIDCIssuer,
				Audience: opts.OIDCAudience,
				JWKSURL:  opts.OIDCJWKSURL,
			},
			MTLS: serve.MTLSConfig{
				CertFile:     opts.MTLSCert,
				KeyFile:      opts.MTLSKey,
				ClientCAFile: opts.MTLSCA,
				ClientCN:     opts.MTLSClientCN,
			},
		},
	}
	if opts.Web {
		ui, err := webui.FS()
		if err != nil {
			return fmt.Errorf("embedded web UI unavailable: %w", err)
		}
		serverCfg.WebUI = ui
	}
	if err := serve.ValidateConfig(serverCfg); err != nil {
		return err
	}
	// Create server with default event bus
	srv = serve.New(serverCfg)
	// API launches must honor the same selected policy as robot CLI launches,
	// including an explicit --config/NTM_CONFIG and per-project safety overlays.
	if err := srv.ConfigureSpawnPolicy(selectedConfigPath(), selectedConfigIsExplicit()); err != nil {
		srv.Stop()
		return fmt.Errorf("configure agent spawn policy: %w", err)
	}
	closeJobs, err := srv.RestoreJobHistory()
	if err != nil {
		srv.Stop()
		return fmt.Errorf("restore asynchronous job history: %w", err)
	}
	defer func() {
		// Stop accepting requests before draining job workers and relinquishing
		// journal ownership. The state store outlives this cleanup.
		srv.Stop()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := closeJobs(shutdownCtx); err != nil {
			slog.Warn("serve: asynchronous jobs still draining", "error", err)
		}
	}()

	// Setup signal handling for graceful shutdown. Wait for background state
	// maintenance and process triage init (started on TCP bind via OnListening)
	// to observe cancellation before srv.Stop() and stateStore.Close() run.
	defer func() {
		cancel()
		bgWG.Wait()
		ptMu.Lock()
		fn := stopPT
		ptMu.Unlock()
		if fn != nil {
			fn()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	sigDone := make(chan struct{})
	defer close(sigDone)

	go func() {
		select {
		case <-sigCh:
			fmt.Println("\nReceived shutdown signal")
			cancel()
		case <-sigDone:
		}
	}()

	scheme := "http"
	if mode == serve.AuthModeMTLS {
		scheme = "https"
	}
	slog.Info("server starting",
		"host", opts.Host,
		"port", opts.Port,
		"auth_mode", opts.AuthMode,
		"tls_enabled", mode == serve.AuthModeMTLS,
		"public_base_url", opts.PublicBaseURL,
		"project_dir", projectDir,
		"allowed_origins", len(opts.CORSAllowOrigins),
	)
	fmt.Printf("Starting NTM server on %s://%s:%d\n", scheme, opts.Host, opts.Port)
	fmt.Println("Press Ctrl+C to stop")

	return srv.Start(ctx)
}
