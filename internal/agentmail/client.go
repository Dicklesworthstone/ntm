package agentmail

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultBaseURL is the default Agent Mail server URL.
	// Canonical source: config.DefaultAgentMailURL
	DefaultBaseURL = "http://127.0.0.1:8765/mcp/"
	// NOTE: This duplicates config.DefaultAgentMailURL to avoid an import cycle
	// (agentmail ← config ← agentmail). If you change this, update config.go too.

	// DefaultTimeout is the default HTTP request timeout.
	DefaultTimeout = 10 * time.Second

	// LongTimeout is used for operations that may take longer (search, summarize).
	LongTimeout = 30 * time.Second

	// HealthCheckPath is the path for health checks.
	HealthCheckPath = "health"

	// AvailabilityCacheTTL is how long to cache IsAvailable() results.
	AvailabilityCacheTTL = 30 * time.Second

	// defaultAvailabilityProbeBudget bounds all health attempts and backoffs.
	// Keep the probe below two seconds so optional Agent Mail discovery cannot
	// stall CLI startup when the service is unavailable.
	defaultAvailabilityProbeBudget = 1250 * time.Millisecond
	availabilityProbeAttempts      = 3

	// ProbeBudgetEnv overrides the availability probe budget (a Go duration,
	// e.g. "5s"). Operators whose server has no cheap liveness endpoint and a
	// large mailbox need more than the default (issue #295).
	ProbeBudgetEnv = "NTM_AGENT_MAIL_PROBE_BUDGET"
)

// AvailabilityProbeBackoff is the delay between retryable availability probe
// attempts. Exported so tests exercising unreachable Agent Mail stubs can
// shorten inter-attempt sleeps without changing production defaults or attempt
// counts.
var AvailabilityProbeBackoff = 150 * time.Millisecond

// errLivenessUnsupported marks a liveness probe that the server answered but
// that cannot decide availability (no such endpoint, or it is auth-walled).
// The caller falls back to the MCP health_check tool.
var errLivenessUnsupported = errors.New("agent mail liveness endpoint unsupported")

// availabilityProbeBudget returns the wall-clock budget for one availability
// probe, honoring ProbeBudgetEnv. An unparseable or non-positive value falls
// back to the default rather than disabling the guard.
func availabilityProbeBudget() time.Duration {
	if raw := strings.TrimSpace(os.Getenv(ProbeBudgetEnv)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return defaultAvailabilityProbeBudget
}

// Client provides methods to interact with the Agent Mail API.
type Client struct {
	baseURL     string
	bearerToken string
	httpClient  *http.Client
	projectKey  string // Cached project path
	requestID   atomic.Int64

	// MCP session id issued by a stateful server (the Python Agent Mail
	// server's /mcp endpoint). Empty until a server rejects a sessionless
	// request; see postJSONRPC.
	mcpSessionMu sync.Mutex
	mcpSession   string

	// Per-agent registration tokens. Server-side mcp-agent-mail >=2.13
	// requires identity-scoped tool calls (fetch_inbox, send_message,
	// acknowledge_message, …) to include the agent's `registration_token`
	// in the call args. Tokens are returned by `create_agent_identity` /
	// `register_agent` and we cache them here so callers don't have to
	// thread the token through every call site. Keyed by
	// `<project_key>\x1f<agent_name>` (\x1f is unit separator — safe
	// because neither component contains it).
	registrationTokensMu sync.RWMutex
	registrationTokens   map[string]string

	// Availability cache (30s TTL)
	healthCheckMu      sync.Mutex
	availableCache     atomic.Bool
	availableCacheTime atomic.Int64 // Unix timestamp in seconds

	// lastAvailabilityErr stores the terminal error of the most recent
	// completed availability probe (nil-equivalent cleared on success) so
	// health surfaces can explain WHY Agent Mail looks unavailable instead
	// of collapsing the reason into a bare bool.
	lastAvailabilityErr atomic.Value // of availabilityErrBox
}

// availabilityErrBox wraps an error for atomic.Value storage (atomic.Value
// requires consistent concrete types; a nil error is stored as a box with a
// nil field).
type availabilityErrBox struct{ err error }

// tokenKey builds the cache key for the registration-token map. Canonicalizing
// symlinked project paths ensures tokens hydrated under one alias (e.g.
// /data/projects/ntm) are found when callers invoke from another (/dp/ntm).
// Using a unit-separator (\x1f) avoids ambiguity from paths containing colons.
func tokenKey(projectKey, agentName string) string {
	canonical := CanonicalProjectKey(projectKey)
	if canonical != "" {
		canonical = filepath.Clean(canonical)
	}
	return canonical + "\x1f" + agentName
}

// SetRegistrationToken stores the registration token for an agent so
// later identity-scoped MCP calls can include it. Callers that load
// agent metadata from disk (e.g. agent_registry.json) should populate
// the cache via this method at startup. Empty token clears the entry.
func (c *Client) SetRegistrationToken(projectKey, agentName, token string) {
	if c == nil {
		return
	}
	key := tokenKey(projectKey, agentName)
	c.registrationTokensMu.Lock()
	defer c.registrationTokensMu.Unlock()
	if c.registrationTokens == nil {
		c.registrationTokens = make(map[string]string)
	}
	if token == "" {
		delete(c.registrationTokens, key)
		return
	}
	c.registrationTokens[key] = token
}

// RegistrationToken returns the cached token for (project, agent), or
// the empty string if none is known. Safe for nil receiver.
func (c *Client) RegistrationToken(projectKey, agentName string) string {
	if c == nil {
		return ""
	}
	key := tokenKey(projectKey, agentName)
	c.registrationTokensMu.RLock()
	defer c.registrationTokensMu.RUnlock()
	return c.registrationTokens[key]
}

// rememberRegistrationToken caches the token returned by an identity
// creation / registration call so subsequent identity-scoped MCP calls
// for the same agent can succeed without the caller threading the
// token through.
func (c *Client) rememberRegistrationToken(projectKey string, agent *Agent) {
	if c == nil || agent == nil || agent.RegistrationToken == "" || agent.Name == "" {
		return
	}
	c.SetRegistrationToken(projectKey, agent.Name, agent.RegistrationToken)
}

// Option configures the Client.
type Option func(*Client)

// WithBaseURL sets the Agent Mail server base URL.
func WithBaseURL(url string) Option {
	return func(c *Client) {
		if !strings.HasSuffix(url, "/") {
			url += "/"
		}
		c.baseURL = url
	}
}

// configuredEndpoint is the `[agent_mail] url`/`token` the running process
// loaded. NewClient starts from it, so the twenty-odd call sites that build a
// client with no options (the pre-commit reservation guard, robot
// reservations, pipeline mail steps, handoff, ...) reach the same server, with
// the same bearer token, as the ones that pass ConfigOptions explicitly.
var configuredEndpoint struct {
	mu      sync.RWMutex
	baseURL string
	token   string
}

// UseConfiguredEndpoint records the process's configured Agent Mail endpoint
// and bearer token as the defaults for every client NewClient builds. The
// environment still overrides it (AGENT_MAIL_URL / AGENT_MAIL_TOKEN), and an
// explicit Option still overrides both. Empty strings clear a value.
func UseConfiguredEndpoint(baseURL, token string) {
	configuredEndpoint.mu.Lock()
	defer configuredEndpoint.mu.Unlock()
	configuredEndpoint.baseURL = strings.TrimSpace(baseURL)
	configuredEndpoint.token = strings.TrimSpace(token)
}

func configuredEndpointDefaults() (baseURL, token string) {
	configuredEndpoint.mu.RLock()
	defer configuredEndpoint.mu.RUnlock()
	return configuredEndpoint.baseURL, configuredEndpoint.token
}

// ConfigOptions returns the client options implied by a configured Agent Mail
// endpoint and bearer token, as read from `[agent_mail] url`/`token`, for a
// caller holding a config other than the one the process recorded with
// UseConfiguredEndpoint.
//
// It applies the same environment-versus-config precedence NewClient does:
// NewClient reads AGENT_MAIL_URL / AGENT_MAIL_TOKEN before applying options,
// so a configured value is yielded only when the matching variable is unset
// and the environment keeps overriding the file. Callers used to open-code
// this, and the copies had drifted — some honoured the override, some did
// not, and the doctor probe honoured neither (ntm#316).
//
// It deliberately takes strings rather than a *config.Config: internal/config
// imports this package, so the dependency cannot run the other way.
func ConfigOptions(baseURL, token string) []Option {
	var opts []Option
	if baseURL != "" && os.Getenv("AGENT_MAIL_URL") == "" {
		opts = append(opts, WithBaseURL(baseURL))
	}
	if token != "" && os.Getenv("AGENT_MAIL_TOKEN") == "" {
		opts = append(opts, WithToken(token))
	}
	return opts
}

// amConfigToken reads HTTP_BEARER_TOKEN from Agent Mail's user config file,
// $XDG_CONFIG_HOME/mcp-agent-mail/config.env (XDG_CONFIG_HOME only when
// absolute, else ~/.config), where `am setup` stores the token its server
// requires. ntm sends it only to a loopback server and only when no token is
// configured ([agent_mail] token, AGENT_MAIL_TOKEN or WithToken), so a machine
// set up with am works without copying the token into ntm's config.
func amConfigToken() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	data, err := os.ReadFile(filepath.Join(dir, "mcp-agent-mail", "config.env"))
	if err != nil {
		return ""
	}
	return dotenvValue(string(data), "HTTP_BEARER_TOKEN")
}

// dotenvValue returns key's value from dotenv text, following am's config.env
// grammar as far as a token needs: blank and # lines skipped, an `export `
// prefix allowed, the first '=' splits, a '#' outside quotes that starts the
// value or follows whitespace begins a comment, one pair of surrounding quotes
// is removed, and the last assignment wins. am also unescapes backslashes in
// double quotes and joins adjacent quoted segments; tokens use neither.
func dotenvValue(contents, key string) string {
	value := ""
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = stripDotenvComment(strings.TrimSpace(v))
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		value = v
	}
	return value
}

// stripDotenvComment cuts an inline comment from a dotenv value: a '#' outside
// quotes at the start of the value or after whitespace.
func stripDotenvComment(v string) string {
	var quote byte
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#' && (i == 0 || v[i-1] == ' ' || v[i-1] == '\t'):
			return strings.TrimRight(v[:i], " \t")
		}
	}
	return v
}

// WithToken sets the bearer token for authentication.
func WithToken(token string) Option {
	return func(c *Client) {
		c.bearerToken = token
	}
}

// WithProjectKey sets the default project key (working directory path).
func WithProjectKey(key string) Option {
	return func(c *Client) {
		c.projectKey = key
	}
}

// NewClient creates a new Agent Mail client with the given options.
func NewClient(opts ...Option) *Client {
	c := &Client{
		baseURL: DefaultBaseURL,
		httpClient: &http.Client{
			Timeout: DefaultTimeout,
			// In a test binary the transport refuses the default server port,
			// so a test whose environment lost AGENT_MAIL_URL cannot reach a
			// developer's real Agent Mail server (testbinary_guard.go).
			Transport: guardTestBinaryTransport(&http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        10,
				MaxIdleConnsPerHost: 10,
				IdleConnTimeout:     90 * time.Second,
			}),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	// Configured endpoint, then environment variables, then options.
	configuredURL, configuredToken := configuredEndpointDefaults()
	if configuredURL != "" {
		c.baseURL = configuredURL
	}
	c.bearerToken = configuredToken
	if token := os.Getenv("AGENT_MAIL_TOKEN"); token != "" {
		c.bearerToken = token
	}
	if baseURL := os.Getenv("AGENT_MAIL_URL"); baseURL != "" {
		c.baseURL = baseURL
	}

	// Ensure base URL ends with /
	if !strings.HasSuffix(c.baseURL, "/") {
		c.baseURL += "/"
	}

	// Apply options
	for _, opt := range opts {
		opt(c)
	}

	// With no token configured, a local server gets the token `am` set it up
	// with. Never a remote one: that token is a credential for this machine's
	// server only.
	if c.bearerToken == "" && isLoopbackURL(c.baseURL) {
		c.bearerToken = amConfigToken()
	}

	return c
}

// isLoopbackURL reports whether rawURL names localhost or a loopback IP.
func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsAvailable checks if the Agent Mail server is reachable.
// Results are cached for 30 seconds to avoid repeated health checks.
func (c *Client) IsAvailable() bool {
	return c.IsAvailableContext(context.Background())
}

// IsAvailableContext checks Agent Mail health while honoring caller
// cancellation. IsAvailable remains the compatibility entry point for callers
// without a lifecycle context.
func (c *Client) IsAvailableContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	// Optimistic check (lock-free)
	cacheTime := c.availableCacheTime.Load()
	if cacheTime > 0 && time.Now().Unix()-cacheTime < int64(AvailabilityCacheTTL.Seconds()) {
		return c.availableCache.Load()
	}

	// One deadline covers lock contention, every attempt, and every backoff.
	// Caller cancellation exits without changing either the cache or the last
	// completed diagnostic.
	probeCtx, cancelProbe := context.WithTimeout(ctx, availabilityProbeBudget())
	defer cancelProbe()

	// Acquire the health-check lock without losing caller cancellation while a
	// concurrent probe is in flight. A plain Mutex.Lock would make the context
	// API wait for that unrelated probe even after its own deadline expired.
	for !c.healthCheckMu.TryLock() {
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-probeCtx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	defer c.healthCheckMu.Unlock()
	if ctx.Err() != nil {
		return false
	}

	// Double-check after acquiring lock
	cacheTime = c.availableCacheTime.Load()
	if cacheTime > 0 && time.Now().Unix()-cacheTime < int64(AvailabilityCacheTTL.Seconds()) {
		return c.availableCache.Load()
	}
	if probeCtx.Err() != nil {
		return false
	}

	var err error
	available := false
probeLoop:
	for attempt := 1; attempt <= availabilityProbeAttempts; attempt++ {
		err = c.probeAvailability(probeCtx)
		if ctx.Err() != nil {
			return false
		}
		if err == nil {
			available = true
			break
		}
		if !isRetryableAvailabilityError(err) || attempt == availabilityProbeAttempts || probeCtx.Err() != nil {
			break
		}

		timer := time.NewTimer(AvailabilityProbeBackoff)
		if !waitForAvailabilityRetry(ctx, probeCtx, timer) {
			if ctx.Err() != nil {
				return false
			}
			break probeLoop
		}
	}
	if ctx.Err() != nil {
		return false
	}
	if available {
		c.lastAvailabilityErr.Store(availabilityErrBox{})
	} else {
		c.lastAvailabilityErr.Store(availabilityErrBox{err: err})
	}

	// Cache the result
	c.availableCache.Store(available)
	if available {
		c.availableCacheTime.Store(time.Now().Unix())
	} else {
		// Only cache failures for 2 seconds to allow quick recovery
		c.availableCacheTime.Store(time.Now().Unix() - int64(AvailabilityCacheTTL.Seconds()) + 2)
	}

	return available
}

func waitForAvailabilityRetry(ctx, probeCtx context.Context, timer *time.Timer) bool {
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-probeCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// isRetryableAvailabilityError limits availability retries to transport,
// timeout, busy, and explicitly transient HTTP failures. Protocol, decode,
// authentication, and other client errors fail immediately.
func isRetryableAvailabilityError(err error) bool {
	if errors.Is(err, ErrServerUnavailable) || errors.Is(err, ErrTimeout) || errors.Is(err, ErrTransientBusy) {
		return true
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	default:
		return apiErr.StatusCode >= http.StatusInternalServerError && apiErr.StatusCode <= 599
	}
}

func responseBodyReadError(ctx context.Context, operation string, err error) error {
	if ctx.Err() != nil {
		return NewAPIError(operation, 0, ErrTimeout)
	}
	return NewAPIError(operation, 0, fmt.Errorf("%w: reading response body: %w", ErrServerUnavailable, err))
}

// LastAvailabilityError returns the terminal error of the most recent
// completed availability probe, or nil when the last probe succeeded (or no
// probe has completed yet). Health and diagnostics surfaces use it to report
// WHY Agent Mail is considered unavailable.
func (c *Client) LastAvailabilityError() error {
	if c == nil {
		return nil
	}
	box, ok := c.lastAvailabilityErr.Load().(availabilityErrBox)
	if !ok {
		return nil
	}
	return box.err
}

// DefaultArchivePath is the default location for the Agent Mail archive.
const DefaultArchivePath = ".mcp_agent_mail_git_mailbox_repo"

// HasArchive checks if the Agent Mail archive directory exists.
// This provides a fallback detection method when the HTTP endpoint isn't available
// but Agent Mail is running via MCP stdio protocol.
func HasArchive() bool {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	archivePath := filepath.Join(homeDir, DefaultArchivePath)
	info, err := os.Stat(archivePath)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// HasArchiveForProject checks if the Agent Mail archive has data for a specific project.
func HasArchiveForProject(projectKey string) bool {
	if !HasArchive() {
		return false
	}
	homeDir, _ := os.UserHomeDir()
	for _, slug := range []string{ProjectSlugFromPath(projectKey), legacyProjectSlugFromPath(projectKey)} {
		if slug == "" {
			continue
		}
		projectPath := filepath.Join(homeDir, DefaultArchivePath, "projects", slug)
		info, err := os.Stat(projectPath)
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// livenessURL derives the server's cheap liveness endpoint from the MCP base
// URL: the MCP transport is mounted at a path (".../mcp/") while liveness is
// served from the origin root ("/health").
func (c *Client) livenessURL() (string, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("agent mail base URL %q has no origin", c.baseURL)
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/" + HealthCheckPath}).String(), nil
}

// QuickAvailable reports availability from a SINGLE cheap liveness probe,
// with the bearer attached.
//
// It exists because IsAvailableContext is built to gate mutating verbs: it
// retries availabilityProbeAttempts times with backoff inside a ~1.25s budget,
// so when the server is simply not running it spends that whole budget before
// answering. That is the right trade for "may I send this message", and the
// wrong one for filling an inventory row — `ntm doctor` and the tools registry
// probe Agent Mail on every snapshot, and a refused connection must cost a
// millisecond, not a second.
//
// decided reports whether the liveness endpoint could answer the question at
// all. When it is false the endpoint is missing or auth-walled and the caller
// may escalate to IsAvailableContext, which asks the MCP health tool instead.
func (c *Client) QuickAvailable(ctx context.Context) (available, decided bool) {
	err := c.LivenessCheck(ctx)
	switch {
	case err == nil:
		return true, true
	case errors.Is(err, errLivenessUnsupported):
		// The server is talking but this route cannot decide; escalating is
		// the caller's choice.
		return false, false
	default:
		// Transport failure or an explicit non-2xx: the server is down or
		// broken, and we know it now without retrying.
		return false, true
	}
}

// LivenessCheck performs a cheap liveness probe (GET /health) against the
// Agent Mail server. It exists because the MCP `health_check` tool is a full
// diagnostic — on a large mailbox it inventories the git archive against
// SQLite and takes seconds — which made it useless as a startup-budget gate
// for mutating verbs like `ntm lock` (issue #295).
//
// It returns nil when the server answers 2xx, errLivenessUnsupported when the
// server answers but the endpoint cannot decide availability (missing or
// auth-walled), and a transport/status error otherwise.
func (c *Client) LivenessCheck(ctx context.Context) error {
	target, err := c.livenessURL()
	if err != nil {
		return errLivenessUnsupported
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return NewAPIError("liveness", 0, err)
	}
	req.Header.Set("Accept", "application/json")
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return NewAPIError("liveness", 0, ErrTimeout)
		}
		return NewAPIError("liveness", 0, ErrServerUnavailable)
	}
	defer resp.Body.Close()
	// Drain a bounded prefix so the connection can be reused. A truncated body
	// is a transport failure, not a verdict, so it retries like any other.
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)); err != nil {
		return responseBodyReadError(ctx, "liveness", err)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode == http.StatusTooEarly,
		resp.StatusCode == http.StatusTooManyRequests:
		// Genuinely transient: let the shared retry classifier see them.
		return NewAPIError("liveness", resp.StatusCode, fmt.Errorf("unexpected status: %s", resp.Status))
	case resp.StatusCode >= 400 && resp.StatusCode < 500,
		resp.StatusCode == http.StatusNotImplemented:
		// The server is talking, but this endpoint cannot answer the question:
		// it does not exist here, rejects GET, or is auth-walled. Availability
		// falls back to the MCP dispatch path rather than being decided by a
		// route we do not own.
		return errLivenessUnsupported
	default:
		return NewAPIError("liveness", resp.StatusCode, fmt.Errorf("unexpected status: %s", resp.Status))
	}
}

// probeAvailability performs a single availability attempt: a cheap liveness
// GET first, falling back to the MCP health_check tool only when the server
// has no usable liveness endpoint. Availability must not depend on the cost of
// the heaviest diagnostic tool (issue #295).
func (c *Client) probeAvailability(ctx context.Context) error {
	err := c.LivenessCheck(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errLivenessUnsupported) {
		return err
	}
	if ctx.Err() != nil {
		return NewAPIError("health_check", 0, ErrTimeout)
	}
	_, toolErr := c.HealthCheck(ctx)
	return toolErr
}

// HealthCheck performs a health check against the Agent Mail server.
// This uses the MCP health_check tool via JSON-RPC.
func (c *Client) HealthCheck(ctx context.Context) (*HealthStatus, error) {
	result, err := c.callTool(ctx, "health_check", nil)
	if err != nil {
		return nil, err
	}

	var status HealthStatus
	if err := json.Unmarshal(result, &status); err != nil {
		return nil, NewAPIError("health_check", 0, err)
	}

	return &status, nil
}

// ProjectKey returns the configured project key.
func (c *Client) ProjectKey() string {
	return c.projectKey
}

// SetProjectKey sets the project key.
func (c *Client) SetProjectKey(key string) {
	c.projectKey = key
}

// BaseURL returns the configured Agent Mail base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// JSONRPCRequest represents a JSON-RPC 2.0 request.
type JSONRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
}

// JSONRPCResponse represents a JSON-RPC 2.0 response.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

// MCPToolResult represents the MCP tools/call result envelope.
// MCP wraps tool outputs in this structure rather than returning raw data.
type MCPToolResult struct {
	// Content is an array of content blocks (text, image, etc.)
	Content []MCPContentBlock `json:"content,omitempty"`
	// StructuredContent contains the parsed tool output (preferred)
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	// IsError indicates if the tool returned an error
	IsError bool `json:"isError,omitempty"`
}

// MCPContentBlock represents a single content block in an MCP response.
type MCPContentBlock struct {
	Type string `json:"type"` // "text", "image", etc.
	Text string `json:"text,omitempty"`
}

var errSenderTokenMismatch = errors.New("Agent Mail rejected the sender token (SENDER_TOKEN_MISMATCH)")

// extractMCPContent extracts the actual tool output from an MCP envelope.
// It prefers structuredContent (already parsed), falls back to content[0].text
// (JSON string), and finally returns the raw result if not an MCP envelope.
func extractMCPContent(result json.RawMessage) (json.RawMessage, error) {
	if len(result) == 0 {
		return result, nil
	}

	// Try to parse as MCP envelope
	var envelope MCPToolResult
	if err := json.Unmarshal(result, &envelope); err != nil {
		// Not an MCP envelope, return raw result (backward compatibility)
		return result, nil
	}

	// Check for tool-level error
	if envelope.IsError {
		// Token recovery needs a server error code and a confirmed rejection.
		// A mention of the code in free text is insufficient to replay a send.
		detail := envelope.StructuredContent
		if len(detail) == 0 && len(envelope.Content) > 0 {
			detail = json.RawMessage(envelope.Content[0].Text)
		}
		var rejection struct {
			Error struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"error"`
		}
		if json.Unmarshal(detail, &rejection) == nil &&
			(rejection.Error.Code == "SENDER_TOKEN_MISMATCH" || rejection.Error.Type == "SENDER_TOKEN_MISMATCH") {
			return nil, &ToolRejectionError{Err: errSenderTokenMismatch}
		}
		// Extract error message from content if available
		if len(envelope.Content) > 0 && envelope.Content[0].Text != "" {
			errMsg := envelope.Content[0].Text
			msgLower := strings.ToLower(errMsg)
			// Detect transient busy errors so callers can retry
			if strings.Contains(msgLower, "busy") || strings.Contains(msgLower, "temporarily unavailable") {
				return nil, &ToolRejectionError{Err: fmt.Errorf("%w: %s", ErrTransientBusy, errMsg)}
			}
			return nil, &ToolRejectionError{Err: fmt.Errorf("tool error: %s", errMsg)}
		}
		return nil, &ToolRejectionError{Err: errors.New("tool returned error")}
	}

	// Prefer structuredContent (already parsed JSON)
	if len(envelope.StructuredContent) > 0 {
		return envelope.StructuredContent, nil
	}

	// Fall back to content[0].text (JSON string that needs no re-parsing)
	if len(envelope.Content) > 0 && envelope.Content[0].Type == "text" && envelope.Content[0].Text != "" {
		// The text field contains JSON, return it as RawMessage
		return json.RawMessage(envelope.Content[0].Text), nil
	}

	// No structured content and no text content - might not be an MCP envelope
	// Check if it looks like raw tool output (has expected fields)
	// Return raw result for backward compatibility
	return result, nil
}

// ToolCallParams represents the params for a tools/call request.
type ToolCallParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
}

// callTool makes a JSON-RPC call to the Agent Mail server.
func (c *Client) callTool(ctx context.Context, toolName string, args map[string]interface{}) (json.RawMessage, error) {
	rpcResp, err := c.postJSONRPC(ctx, toolName, "tools/call", ToolCallParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}

	// Extract actual content from MCP envelope
	content, err := extractMCPContent(rpcResp.Result)
	if err != nil {
		return nil, NewAPIError(toolName, 0, err)
	}

	return content, nil
}

// mcpSessionProtocolVersion is the MCP revision ntm offers when a server
// demands a session handshake. 2025-03-26 is the first revision with
// Streamable HTTP sessions and does not yet require the MCP-Protocol-Version
// header on every later request.
const mcpSessionProtocolVersion = "2025-03-26"

// mcpSessionHeader carries the server-issued MCP session id.
const mcpSessionHeader = "Mcp-Session-Id"

// maxErrorDetailLen bounds how much of a non-200 response body is quoted
// back in an error message.
const maxErrorDetailLen = 200

// Bound the complete wire response, including SSE notifications and framing.
const maxMCPResponseBytes = 10 << 20

// postJSONRPC sends one JSON-RPC request to the MCP endpoint and returns the
// decoded response, mapping transport, HTTP, and JSON-RPC failures to
// APIErrors labeled with operation.
//
// ntm normally skips the MCP initialize handshake: the Rust Agent Mail server
// and the Python server's /api endpoint answer one-shot requests. The Python
// server's /mcp endpoint (ntm's default path) is stateful, though, and answers
// a sessionless request with HTTP 400 "Missing session ID" — which is how
// every spawn against it failed Agent Mail registration (GH #333). When a
// server rejects the request for want of a session, ntm performs the
// handshake once, keeps the issued session id for later calls, and retries.
func (c *Client) postJSONRPC(ctx context.Context, operation, method string, params interface{}) (*JSONRPCResponse, error) {
	body, err := json.Marshal(JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      c.requestID.Add(1),
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, NewAPIError(operation, 0, err)
	}

	for attempt := 0; ; attempt++ {
		sessionID := c.mcpSessionID()
		resp, respBody, err := c.postMCP(ctx, operation, body, sessionID)
		if err != nil {
			return nil, err
		}
		if attempt == 0 && mcpSessionRejected(resp.StatusCode, respBody) {
			if err := c.establishMCPSession(ctx, operation, sessionID); err != nil {
				// Keep the server's own rejection as the primary error: the
				// handshake was only an inference from its wording.
				_, rejection := decodeJSONRPCResponse(operation, resp, respBody)
				return nil, fmt.Errorf("%w (MCP session handshake failed: %v)", rejection, err)
			}
			continue
		}
		return decodeJSONRPCResponse(operation, resp, respBody)
	}
}

// postMCP performs one POST of an already-encoded JSON-RPC body to the MCP
// endpoint and returns the response with its (bounded) body read.
func (c *Client) postMCP(ctx context.Context, operation string, body []byte, sessionID string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, NewAPIError(operation, 0, err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if sessionID != "" {
		req.Header.Set(mcpSessionHeader, sessionID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, NewAPIError(operation, 0, ErrTimeout)
		}
		return nil, nil, NewAPIError(operation, 0, ErrServerUnavailable)
	}
	defer resp.Body.Close()

	var respBody []byte
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusOK && strings.EqualFold(mediaType, "text/event-stream") {
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(body, &request); err != nil || len(request.ID) == 0 {
			return nil, nil, NewAPIError(operation, 0, errors.New("MCP stream has no originating request ID"))
		}
		respBody, err = readMCPEventStream(ctx, resp.Body, request.ID)
	} else {
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes+1))
		if err == nil && len(respBody) > maxMCPResponseBytes {
			err = errors.New("MCP response exceeds size limit")
		}
	}
	if err != nil {
		return nil, nil, responseBodyReadError(ctx, operation, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, responseBodyReadError(ctx, operation, err)
	}
	return resp, respBody, nil
}

// readMCPEventStream waits for the response to this POST, allowing progress
// notifications and JSON-RPC batches before it. It returns at a complete SSE
// event boundary instead of waiting for the server to close a long-lived
// stream. A disconnect never replays the originating operation: a reservation
// or message may already have been applied even when its reply was lost.
func readMCPEventStream(ctx context.Context, body io.Reader, requestID json.RawMessage) ([]byte, error) {
	bounded := &io.LimitedReader{R: body, N: maxMCPResponseBytes + 1}
	scanner := bufio.NewScanner(bounded)
	scanner.Buffer(make([]byte, 4096), maxMCPResponseBytes+1)
	scanner.Split(splitMCPEventLines())
	var data []byte
	firstLine := true
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if bounded.N == 0 {
			return nil, errors.New("MCP event stream exceeds size limit")
		}
		line := scanner.Bytes()
		if firstLine {
			line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
			firstLine = false
		}
		if len(line) == 0 {
			if len(data) == 0 {
				continue
			}
			response, err := mcpEventResponse(data, requestID)
			if err != nil || response != nil {
				return response, err
			}
			data = data[:0]
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		if !bytes.Equal(field, []byte("data")) {
			continue // Comments, event names, retry hints and transport cursors.
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		data = append(data, value...)
		data = append(data, '\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if bounded.N == 0 {
		return nil, errors.New("MCP event stream exceeds size limit")
	}
	// SSE requires a blank line to dispatch the event. An unterminated JSON
	// payload at EOF cannot prove that the server completed its response.
	return nil, errors.New("MCP event stream ended before a complete matching response")
}

// SSE permits LF, CRLF, and bare CR delimiters, including across reads. Emit
// CR immediately: the last blank line need not be followed by another byte.
// A following LF belongs to that delimiter and must not dispatch an extra event.
func splitMCPEventLines() bufio.SplitFunc {
	afterCR := false
	return func(data []byte, atEOF bool) (int, []byte, error) {
		prefix := 0
		if afterCR && len(data) > 0 {
			afterCR = false
			if data[0] == '\n' {
				prefix = 1
				data = data[1:]
			}
		}
		for i, b := range data {
			if b == '\r' || b == '\n' {
				afterCR = b == '\r'
				return prefix + i + 1, data[:i], nil
			}
		}
		if atEOF && len(data) != 0 {
			return prefix + len(data), data, nil
		}
		return prefix, nil, nil
	}
}

func mcpEventResponse(data []byte, requestID json.RawMessage) ([]byte, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("MCP event contains invalid JSON-RPC data")
	}
	data = bytes.TrimSpace(data)
	messages := []json.RawMessage{data}
	if data[0] == '[' {
		if err := json.Unmarshal(data, &messages); err != nil || len(messages) == 0 {
			return nil, errors.New("MCP event contains an invalid JSON-RPC batch")
		}
	}
	var response []byte
	for _, message := range messages {
		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Result  json.RawMessage `json:"result"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(message, &envelope); err != nil || envelope.JSONRPC != "2.0" {
			return nil, errors.New("MCP event contains an invalid JSON-RPC envelope")
		}
		if envelope.Method != "" {
			if len(envelope.ID) != 0 || len(envelope.Result) != 0 || len(envelope.Error) != 0 {
				return nil, errors.New("MCP server requests are not supported during Agent Mail calls")
			}
			continue // Progress and logging notifications are not acknowledgments.
		}
		if !bytes.Equal(bytes.TrimSpace(envelope.ID), bytes.TrimSpace(requestID)) {
			continue
		}
		if (len(envelope.Result) == 0) == (len(envelope.Error) == 0) ||
			bytes.Equal(bytes.TrimSpace(envelope.Error), []byte("null")) {
			return nil, errors.New("MCP response must contain exactly one result or error")
		}
		if response != nil {
			return nil, errors.New("MCP event repeats the response to one request")
		}
		response = append([]byte(nil), message...)
	}
	return response, nil
}

// decodeJSONRPCResponse maps an MCP endpoint response to its JSON-RPC
// envelope, turning HTTP and JSON-RPC failures into APIErrors.
func decodeJSONRPCResponse(operation string, resp *http.Response, respBody []byte) (*JSONRPCResponse, error) {
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, NewAPIError(operation, resp.StatusCode, ErrUnauthorized)
	}
	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("unexpected status: %s", resp.Status)
		if detail := httpErrorDetail(respBody); detail != "" {
			statusErr = fmt.Errorf("unexpected status: %s: %s", resp.Status, detail)
		}
		return nil, NewAPIError(operation, resp.StatusCode, statusErr)
	}

	var rpcResp JSONRPCResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return nil, NewAPIError(operation, 0, err)
	}
	if rpcResp.Error != nil {
		return nil, NewAPIError(operation, 0, mapJSONRPCError(rpcResp.Error))
	}
	return &rpcResp, nil
}

// httpErrorDetail extracts the server's own explanation from a non-200 body:
// JSON-RPC and REST error messages, the legacy REST detail, or plain text.
// When error and detail explain different parts of a failure, retain both.
// A bare "unexpected status: 400 Bad Request" gave an operator nothing to
// act on (GH #333, #355).
func httpErrorDetail(respBody []byte) string {
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
	}
	detail := string(respBody)
	if err := json.Unmarshal(respBody, &envelope); err == nil {
		var message string
		if err := json.Unmarshal(envelope.Error, &message); err != nil {
			var object struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(envelope.Error, &object); err == nil {
				message = object.Message
			}
		}
		message = strings.Join(strings.Fields(message), " ")
		var serverDetail string
		_ = json.Unmarshal(envelope.Detail, &serverDetail)
		serverDetail = strings.Join(strings.Fields(serverDetail), " ")
		switch {
		case message != "" && serverDetail != "" && message != serverDetail:
			detail = message + ": " + serverDetail
		case message != "":
			detail = message
		case serverDetail != "":
			detail = serverDetail
		}
	}
	detail = strings.Join(strings.Fields(detail), " ")
	if runes := []rune(detail); len(runes) > maxErrorDetailLen {
		detail = string(runes[:maxErrorDetailLen]) + "…"
	}
	return detail
}

// mcpSessionRejected reports whether a response rejects the request because
// it carried no (or no longer a valid) MCP session: HTTP 400 or 404 whose body
// names the session. Stateful Streamable HTTP servers answer a sessionless
// request with 400 ("Missing session ID") and an unknown or expired one with
// 400 or 404, depending on the implementation.
func mcpSessionRejected(status int, respBody []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return false
	}
	return strings.Contains(strings.ToLower(string(respBody)), "session")
}

// mcpSessionID returns the MCP session id this client holds, if any.
func (c *Client) mcpSessionID() string {
	c.mcpSessionMu.Lock()
	defer c.mcpSessionMu.Unlock()
	return c.mcpSession
}

// establishMCPSession performs the MCP initialize handshake and stores the
// session id the server issues. stale is the session id the rejected request
// carried: when another goroutine has already replaced it, that new session
// is reused instead of opening a second one.
func (c *Client) establishMCPSession(ctx context.Context, operation, stale string) error {
	c.mcpSessionMu.Lock()
	defer c.mcpSessionMu.Unlock()
	if c.mcpSession != stale {
		return nil
	}

	initBody, err := json.Marshal(JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      c.requestID.Add(1),
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": mcpSessionProtocolVersion,
			"capabilities":    map[string]interface{}{},
			"clientInfo":      map[string]string{"name": "ntm", "version": "1"},
		},
	})
	if err != nil {
		return NewAPIError(operation, 0, err)
	}
	resp, respBody, err := c.postMCP(ctx, operation, initBody, "")
	if err != nil {
		return err
	}
	if _, err := decodeJSONRPCResponse(operation, resp, respBody); err != nil {
		return fmt.Errorf("mcp session initialize: %w", err)
	}
	sessionID := strings.TrimSpace(resp.Header.Get(mcpSessionHeader))
	if sessionID == "" {
		return NewAPIError(operation, 0, errors.New("server requires an MCP session but its initialize response carried no Mcp-Session-Id"))
	}

	// The initialized notification completes the handshake. It has no id, so
	// the server acknowledges it without a JSON-RPC body (202 Accepted).
	notifyBody, err := json.Marshal(map[string]string{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if err != nil {
		return NewAPIError(operation, 0, err)
	}
	resp, _, err = c.postMCP(ctx, operation, notifyBody, sessionID)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return NewAPIError(operation, resp.StatusCode, fmt.Errorf("mcp session initialized notification: unexpected status: %s", resp.Status))
	}

	c.mcpSession = sessionID
	return nil
}

// callToolWithTimeout calls a tool with a specific timeout.
func (c *Client) callToolWithTimeout(ctx context.Context, toolName string, args map[string]interface{}, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.callTool(ctx, toolName, args)
}

// callToolWithBusyRetry wraps callTool with retry logic for ErrTransientBusy errors.
// It retries up to maxRetries times with exponential backoff starting at the
// configured [retry.agent_mail] initial delay (default 500ms: 500ms, 1s, 2s).
func (c *Client) callToolWithBusyRetry(ctx context.Context, toolName string, args map[string]interface{}, perCallTimeout time.Duration, maxRetries int) (json.RawMessage, error) {
	_, backoff := busyRetryPolicy()
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, perCallTimeout)
		result, err := c.callTool(callCtx, toolName, args)
		cancel()
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !IsTransientBusy(err) {
			return nil, err
		}
		// Transient busy — wait before retrying (unless this was the last attempt)
		if attempt < maxRetries {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}
	}
	return nil, lastErr
}

// ReadResource reads a resource from the Agent Mail server.
func (c *Client) ReadResource(ctx context.Context, uri string) (json.RawMessage, error) {
	rpcResp, err := c.postJSONRPC(ctx, "resources/read", "resources/read", map[string]string{
		"uri": uri,
	})
	if err != nil {
		return nil, err
	}
	return rpcResp.Result, nil
}

// httpBaseURL returns the HTTP REST API base URL derived from the MCP base URL.
// MCP uses /mcp/ or the stateless /api/ endpoint, alongside the HTTP endpoints.
// Retain any reverse-proxy prefix when removing the final endpoint segment.
// Example: "http://127.0.0.1:8765/mcp/" -> "http://127.0.0.1:8765"
func (c *Client) httpBaseURL() string {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		// Preserve malformed input so request construction reports the URL error.
		return strings.TrimSuffix(c.baseURL, "/")
	}
	base.Path = strings.TrimSuffix(base.Path, "/")
	base.RawPath = strings.TrimSuffix(base.RawPath, "/")
	for _, endpoint := range []string{"/mcp", "/api"} {
		if strings.HasSuffix(base.EscapedPath(), endpoint) {
			base.Path = strings.TrimSuffix(base.Path, endpoint)
			base.RawPath = strings.TrimSuffix(base.RawPath, endpoint)
			break
		}
	}
	return base.String()
}

// ProjectSlugFromPath derives a project slug from an absolute path.
// This matches the logic in the Agent Mail server.
// Example: "/Users/jemanuel/projects/ntm" -> "users-jemanuel-projects-ntm"
func ProjectSlugFromPath(path string) string {
	if path == "" {
		return ""
	}

	cleaned := filepath.Clean(path)
	if cleaned == "." || cleaned == string(filepath.Separator) {
		return "root"
	}

	var sb strings.Builder
	lastWasDash := false
	for _, r := range cleaned {
		switch {
		case r == filepath.Separator || r == '/' || r == '\\' || unicode.IsSpace(r):
			if sb.Len() > 0 && !lastWasDash {
				sb.WriteByte('-')
				lastWasDash = true
			}
		case unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_':
			sb.WriteRune(unicode.ToLower(r))
			lastWasDash = false
		default:
			if sb.Len() > 0 && !lastWasDash {
				sb.WriteByte('-')
				lastWasDash = true
			}
		}
	}

	return strings.Trim(sb.String(), "-")
}

func legacyProjectSlugFromPath(path string) string {
	if path == "" {
		return ""
	}

	slug := filepath.Base(filepath.Clean(path))
	if slug == "." || slug == "/" {
		return "root"
	}

	var sb strings.Builder
	for _, r := range slug {
		r = unicode.ToLower(r)
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else if r == ' ' {
			sb.WriteRune('_')
		}
	}
	return sb.String()
}
