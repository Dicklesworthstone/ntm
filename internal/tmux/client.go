package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// ErrCircuitOpen is returned when the circuit breaker is open (tmux
// has failed too many times consecutively and we are in backoff).
var ErrCircuitOpen = errors.New("tmux circuit breaker open: too many consecutive failures, backing off")

// ErrPaneIdentityChanged means a pane no longer satisfies the process identity
// and ownership checked by a lifecycle operation. No guarded mutation ran.
var ErrPaneIdentityChanged = errors.New("pane process identity or ownership changed")

// ErrSessionIdentityChanged means a session name no longer resolves to the
// physical session a caller observed: it was removed, renamed or replaced, or
// its tmux server restarted. No guarded mutation ran.
var ErrSessionIdentityChanged = errors.New("tmux session identity or server lifetime changed")

// CommandErrorKind is the stable category for a tmux command failure.
type CommandErrorKind string

const (
	CommandErrorNone              CommandErrorKind = ""
	CommandErrorTimeout           CommandErrorKind = "timeout"
	CommandErrorCanceled          CommandErrorKind = "canceled"
	CommandErrorCircuitOpen       CommandErrorKind = "circuit_open"
	CommandErrorBinaryUnavailable CommandErrorKind = "binary_unavailable"
	CommandErrorPermissionDenied  CommandErrorKind = "permission_denied"
	CommandErrorRemoteUnavailable CommandErrorKind = "remote_unavailable"
	CommandErrorSessionNotFound   CommandErrorKind = "session_not_found"
	CommandErrorPaneNotFound      CommandErrorKind = "pane_not_found"
	CommandErrorNoServer          CommandErrorKind = "no_server"
	CommandErrorMalformedOutput   CommandErrorKind = "malformed_output"
	CommandErrorCommandFailed     CommandErrorKind = "command_failed"
	CommandErrorUnknown           CommandErrorKind = "unknown"
)

// CommandErrorClass describes how callers should treat a tmux command error.
type CommandErrorClass struct {
	Kind           CommandErrorKind
	Infrastructure bool
	Retryable      bool
}

// CommandError is a failed tmux/ssh invocation that keeps the command's STDERR
// separate from its arguments.
//
// Classification used to substring-match the flattened error string, which
// included the argv — and for `send-keys` the argv contains the agent PROMPT.
// Agent prompts routinely discuss tooling failures, so a prompt containing
// "permission denied" made an unrelated non-zero exit classify as
// permission_denied/Infrastructure (charged to the circuit breaker, routed down
// the wrong retry path), and a prompt containing "no server running" turned a
// real infrastructure failure into a benign retryable no_server. Caller-supplied
// payload text must never be able to change how an error is classified, so the
// classifier reads Stderr and nothing else.
type CommandError struct {
	// Command is the binary that was executed (tmux or ssh).
	Command string
	// Args is the argv. It may contain caller payload and is for humans only.
	Args []string
	// Stderr is what the command actually reported. This is the only field
	// classification is allowed to read.
	Stderr string
	// Err is the underlying exec error (*exec.ExitError, *exec.Error, ...).
	Err error
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s %s: %v: %s", e.Command, strings.Join(e.Args, " "), e.Err, e.Stderr)
}

// Unwrap keeps errors.Is/As working against the underlying exec error, which
// ClassifyCommandError relies on for exit codes and binary-missing detection.
func (e *CommandError) Unwrap() error { return e.Err }

// Circuit breaker configuration.
const (
	// cbMaxFailures is the number of consecutive failures before the circuit
	// opens and starts rejecting calls immediately during the backoff window.
	cbMaxFailures = 5
	// cbBackoffDuration is how long the circuit stays open before allowing a
	// single probe call through (half-open state).
	cbBackoffDuration = 10 * time.Second
)

// Client handles tmux operations, optionally on a remote host.
// It includes a built-in circuit breaker that prevents hammering
// the tmux server when it is consistently failing.
type Client struct {
	Remote string // "user@host" or empty for local

	// Binary, when non-empty, overrides BinaryPath() for local tmux invocations
	// executed through this client. Production callers leave it empty; tests can
	// inject a per-test stub binary without mutating NTM_TMUX_BINARY or PATH.
	Binary string

	// MaxSendDelay, when > 0, caps internal send/verification/composer-clear
	// pacing waits on this client. Production callers leave it zero to use the
	// full TUI timing budgets; stub-tmux tests can cap it (e.g. 2ms) without
	// skipping any protocol steps, rescue rounds, or verification polls.
	MaxSendDelay time.Duration

	// captureBackpressure keeps the most recent capture attempt for each pane
	// so runtime overload snapshots are based on live tmux activity.
	captureBackpressure *captureBackpressureTracker

	// Circuit breaker state
	cbFailures  atomic.Int64  // consecutive failure count
	cbOpenUntil atomic.Int64  // unix-nano timestamp when circuit closes (0 = closed)
	cbProbe     atomic.Uint64 // ticket of the half-open probe holding the slot (0 = none)
	cbTickets   atomic.Uint64 // source of probe tickets
}

// NewClient creates a new tmux client
func NewClient(remote string) *Client {
	return &Client{
		Remote:              remote,
		captureBackpressure: newCaptureBackpressureTracker(),
	}
}

// DefaultClient is the default local client
var DefaultClient = NewClient("")

// cbAdmit returns ErrCircuitOpen if the circuit breaker is open and no
// probe should be attempted.  In half-open state it allows exactly one
// call through (the probe) and returns that caller a nonzero probe ticket;
// a call admitted through a closed circuit gets ticket 0. The ticket lets a
// probe that ends without a verdict hand its slot back (cbReleaseProbe)
// without freeing a slot another caller has since taken.
func (c *Client) cbAdmit() (probe uint64, err error) {
	openUntil := c.cbOpenUntil.Load()
	if openUntil == 0 {
		return 0, nil // circuit closed
	}
	ticket := c.cbTickets.Add(1)
	if time.Now().UnixNano() < openUntil {
		// Still in backoff window. Allow one probe through.
		if c.cbProbe.CompareAndSwap(0, ticket) {
			return ticket, nil // this caller is the half-open probe
		}
		return 0, ErrCircuitOpen
	}

	// The backoff window retired. Transition to HALF-OPEN — admit exactly one
	// probe — rather than closing the circuit outright.
	//
	// Closing here meant the "one probe per window" property held only INSIDE
	// the window: against a still-broken tmux, every caller waiting at expiry
	// was admitted at once, so a 40-pane sweep failed fast for 10s and then
	// issued 40 execs in a burst before 5 failures re-opened the gate. Load
	// shedding was duty-cycled rather than effective.
	//
	// The CAS on the deadline is what picks the single winner. It also closes
	// the race that let a goroutine taking this branch Store(0) immediately
	// after another goroutine's cbRecordFailure had installed a fresh
	// deadline, silently disarming a just-opened breaker: the compare fails
	// there, so the stale observation cannot clobber the newer state.
	//
	// Only cbRecordSuccess closes the circuit now, which is what "the probe
	// proved tmux is healthy again" should mean.
	//
	// The winner re-grants the slot from the holder it observed (the previous
	// window's probe, or nobody) to itself. If the slot changed hands in
	// between — a caller that read the new deadline took a free slot, or the
	// previous probe handed it back — the winner is not admitted, so the
	// window still has exactly one probe.
	held := c.cbProbe.Load()
	next := time.Now().Add(cbBackoffDuration).UnixNano()
	if c.cbOpenUntil.CompareAndSwap(openUntil, next) && c.cbProbe.CompareAndSwap(held, ticket) {
		return ticket, nil // this caller is the half-open probe for the new window
	}

	// Another caller won the transition, so a new window is already open and
	// its probe is already designated. Reject rather than racing for the probe
	// slot: the next call re-reads the state and takes the in-window path.
	return 0, ErrCircuitOpen
}

// cbRecordSuccess resets the circuit breaker to a healthy state.
func (c *Client) cbRecordSuccess() {
	c.cbFailures.Store(0)
	c.cbOpenUntil.Store(0)
	c.cbProbe.Store(0)
}

// cbReleaseProbe records a call that ended without a verdict on tmux: the
// caller withdrew (context.Canceled) before tmux answered. Such a call
// neither counts as a failure nor closes the circuit, and leaves the failure
// count alone. If it was this window's half-open probe it hands the slot
// back, so the next caller can probe instead of every caller being shed
// until the window retires; a slot another caller holds is left alone.
func (c *Client) cbReleaseProbe(probe uint64) {
	if probe != 0 {
		c.cbProbe.CompareAndSwap(probe, 0)
	}
}

// cbRecordFailure increments the consecutive failure count and opens
// the circuit once the threshold is reached.
func (c *Client) cbRecordFailure() {
	n := c.cbFailures.Add(1)
	if n >= int64(cbMaxFailures) {
		wasAlreadyOpen := c.cbOpenUntil.Load() != 0
		deadline := time.Now().Add(cbBackoffDuration).UnixNano()
		c.cbOpenUntil.Store(deadline)
		// Deliberately does NOT clear cbProbe. Clearing it here meant a
		// FAILED half-open probe immediately re-armed the gate, so the very
		// next caller won the CompareAndSwap in cbAdmit and was admitted as a
		// fresh probe — and so on, forever. Against a fast-failing tmux
		// (missing binary, permission-denied socket) the breaker therefore
		// shed no load at all: a 40-pane status sweep issued 40 exec attempts
		// instead of failing fast after 5.
		//
		// The probe slot is re-granted only where a backoff window retires, by
		// the single caller that wins the deadline CAS in cbAdmit, cleared
		// outright on success (cbRecordSuccess), and handed back by a probe
		// that ended without a verdict (cbReleaseProbe). That is what "one
		// probe per window" requires.
		//
		// Log only on the transition from closed to open, not on
		// every subsequent failure or half-open probe failure.
		if !wasAlreadyOpen {
			slog.Warn("tmux circuit breaker opened",
				"consecutive_failures", n,
				"backoff", cbBackoffDuration.String())
		}
	}
}

var (
	tmuxBinaryOnce sync.Once
	tmuxBinaryPath string
)

// BinaryPath returns the resolved tmux binary path for local execution.
// An explicit override is evaluated on every call; only normal installation
// discovery is cached.
func BinaryPath() string {
	if override := strings.TrimSpace(os.Getenv("NTM_TMUX_BINARY")); override != "" {
		return override
	}
	tmuxBinaryOnce.Do(func() {
		tmuxBinaryPath = resolveInstalledTmuxBinaryPath()
	})
	if tmuxBinaryPath == "" {
		return "tmux"
	}
	return tmuxBinaryPath
}

func (c *Client) binaryPath() string {
	if c != nil {
		if override := strings.TrimSpace(c.Binary); override != "" {
			return override
		}
	}
	return BinaryPath()
}

func resolveInstalledTmuxBinaryPath() string {
	if path := findInstalledTmuxBinaryPath(); path != "" {
		return path
	}
	return "/usr/bin/tmux"
}

func findInstalledTmuxBinaryPath() string {
	if path := findStandardTmuxBinaryPath(); path != "" {
		return path
	}
	if path, err := exec.LookPath("tmux"); err == nil && path != "" {
		return path
	}
	return ""
}

func findStandardTmuxBinaryPath() string {
	candidates := []string{
		"/usr/bin/tmux",
		"/usr/local/bin/tmux",
		"/opt/homebrew/bin/tmux",
		"/bin/tmux",
	}

	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, fmt.Sprintf("%s/.local/bin/tmux", home))
	}

	for _, path := range candidates {
		if binaryExists(path) {
			return path
		}
	}
	return ""
}

func binaryExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// DefaultCommandTimeout is the maximum time a tmux command may run before
// being killed.  This prevents indefinite hangs when the tmux server is
// overloaded (e.g. during parallel tests) or a pane/session is wedged.
const DefaultCommandTimeout = 30 * time.Second

// Run executes a tmux command with a default timeout.
func (c *Client) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCommandTimeout)
	defer cancel()
	return c.RunContext(ctx, args...)
}

// RunContext executes a tmux command with cancellation support.
// It checks the circuit breaker before executing and records the
// result (success or failure) to update circuit state.
func (c *Client) RunContext(ctx context.Context, args ...string) (string, error) {
	out, err := c.runRawContext(ctx, args...)
	return strings.TrimSpace(out), err
}

// runRawContext preserves capture geometry, including leading indentation
// and blank rows at the bottom of a pane.
func (c *Client) runRawContext(ctx context.Context, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Circuit breaker: reject early if tmux has been consistently failing.
	probe, err := c.cbAdmit()
	if err != nil {
		return "", err
	}

	var out string
	if c.Remote == "" {
		out, err = c.runLocalContext(ctx, args...)
	} else {
		// Remote execution via ssh
		remoteCmd := buildRemoteShellCommand("tmux", args...)
		// Use "--" to prevent Remote from being parsed as an ssh option.
		out, err = runSSHContext(ctx, "--", c.Remote, remoteCmd)
	}

	switch class := ClassifyCommandError(err); {
	case err != nil && class.Kind == CommandErrorCanceled:
		// The caller withdrew before tmux answered, so this call says
		// nothing about tmux's health: it must neither open the circuit nor
		// close it. Recording success here reset the failure count and
		// closed an open circuit, with no answer from tmux behind it.
		c.cbReleaseProbe(probe)
	case err != nil && class.Infrastructure:
		c.cbRecordFailure()
	default:
		// Both success (err==nil) and application-level errors (tmux ran
		// but returned non-zero) prove tmux is responsive.  Reset the
		// consecutive infrastructure failure counter.
		c.cbRecordSuccess()
	}
	return out, err
}

// ClassifyCommandError returns the stable class for a tmux command failure.
// It keeps caller decisions about retry and circuit-breaker accounting aligned.
func ClassifyCommandError(err error) CommandErrorClass {
	if err == nil {
		return CommandErrorClass{Kind: CommandErrorNone}
	}

	// Match on STDERR alone when we have it. The flattened error string also
	// contains the argv, and for send-keys the argv is the agent's prompt —
	// letting caller payload steer classification. See CommandError.
	msg := strings.ToLower(err.Error())
	var cmdErr *CommandError
	if errors.As(err, &cmdErr) {
		msg = strings.ToLower(cmdErr.Stderr)
	}

	if errors.Is(err, ErrCircuitOpen) {
		return CommandErrorClass{Kind: CommandErrorCircuitOpen, Infrastructure: true, Retryable: true}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if errors.Is(err, context.Canceled) {
			// Deliberately NOT Infrastructure, for the same reason as
			// "no server running" below: Infrastructure feeds only
			// circuit-breaker accounting, and a cancellation is CALLER-initiated
			// — an operator Ctrl+C, a per-tick context in a TUI poll loop, a
			// shutting-down request. It is not evidence that tmux is sick.
			// Counting it meant five cancelled calls opened the breaker for
			// every caller in the process. A timeout is different and stays
			// Infrastructure: that IS evidence of a wedged server.
			return CommandErrorClass{Kind: CommandErrorCanceled}
		}
		return CommandErrorClass{Kind: CommandErrorTimeout, Infrastructure: true, Retryable: true}
	}
	if strings.Contains(msg, "can't find pane") || strings.Contains(msg, "can't find window") {
		return CommandErrorClass{Kind: CommandErrorPaneNotFound}
	}
	if strings.Contains(msg, "can't find session") ||
		strings.Contains(msg, "no such session") ||
		strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "no current target") {
		return CommandErrorClass{Kind: CommandErrorSessionNotFound}
	}
	if strings.Contains(msg, "permission denied") {
		return CommandErrorClass{Kind: CommandErrorPermissionDenied, Infrastructure: true}
	}
	if strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "error connecting to") ||
		strings.Contains(msg, "no sessions") {
		// Deliberately NOT Infrastructure. Infrastructure is consumed by
		// exactly one thing — circuit-breaker accounting — and "no server
		// running" is an instant, definitive answer meaning "there are no
		// tmux sessions", not evidence that tmux is sick. tmux returns it
		// without connecting to anything, so retrying costs nothing and there
		// is no load to shed. Counting it conflated "tmux is unhealthy" with
		// "tmux has nothing running": on a machine with no server, the sixth
		// consecutive session query stopped reporting SESSION_NOT_FOUND and
		// started reporting an INTERNAL_ERROR circuit-open instead — a
		// correct, actionable answer degraded into a confusing one.
		// Retryable stays true: a server may be started later.
		return CommandErrorClass{Kind: CommandErrorNoServer, Retryable: true}
	}
	if strings.Contains(msg, "unexpected session format") ||
		strings.Contains(msg, "malformed tmux output") ||
		strings.Contains(msg, "malformed output") {
		return CommandErrorClass{Kind: CommandErrorMalformedOutput, Infrastructure: true, Retryable: true}
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		switch {
		case errors.Is(execErr.Err, exec.ErrNotFound):
			return CommandErrorClass{Kind: CommandErrorBinaryUnavailable, Infrastructure: true}
		case errors.Is(execErr.Err, os.ErrPermission):
			return CommandErrorClass{Kind: CommandErrorPermissionDenied, Infrastructure: true}
		default:
			return CommandErrorClass{Kind: CommandErrorBinaryUnavailable, Infrastructure: true}
		}
	}

	if exitCode, ok := commandExitCode(err); ok {
		if exitCode == 255 {
			return CommandErrorClass{Kind: CommandErrorRemoteUnavailable, Infrastructure: true, Retryable: true}
		}
		return CommandErrorClass{Kind: CommandErrorCommandFailed}
	}

	return CommandErrorClass{Kind: CommandErrorUnknown, Infrastructure: true, Retryable: true}
}

// commandExitCode returns the process exit code carried by err, including when
// the exec.ExitError is wrapped with command and stderr context.
func commandExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

// ShellQuote returns a POSIX-shell-safe single-quoted string.
//
// This is required for ssh remote commands because OpenSSH transmits a single
// command string to the remote shell (not an argv vector).
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}

	// Close-quote, escape single quote, reopen: ' -> '\''.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildRemoteShellCommand(command string, args ...string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, command)
	for _, arg := range args {
		parts = append(parts, ShellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func (c *Client) runLocalContext(ctx context.Context, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	binary := c.binaryPath()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", &CommandError{
			Command: binary,
			Args:    append([]string(nil), args...),
			Stderr:  stderr.String(),
			Err:     err,
		}
	}
	return stdout.String(), nil
}

func runSSHContext(ctx context.Context, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Inject /bin/sh -c to ensure consistent shell behavior for the remote command.
	// The args passed here are already built by buildRemoteShellCommand, which
	// produces a single string like "tmux 'arg1' 'arg2'".
	// We want: ssh host /bin/sh -c "tmux 'arg1' 'arg2'"
	//
	// args[0] is flags like "-t"
	// args[1] is "--"
	// args[2] is remote host
	// args[3] is the command string

	if len(args) > 0 {
		commandIndex := len(args) - 1
		originalCommand := args[commandIndex]
		args[commandIndex] = fmt.Sprintf("/bin/sh -c %s", ShellQuote(originalCommand))
	}

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", &CommandError{
			Command: "ssh",
			Args:    append([]string(nil), args...),
			Stderr:  stderr.String(),
			Err:     err,
		}
	}
	return stdout.String(), nil
}

// ValidateRemoteDirectoryContext checks the filesystem on this client's SSH
// target. It does not consult or create a same-named local directory, and it
// also works before a remote tmux server exists.
func (c *Client) ValidateRemoteDirectoryContext(ctx context.Context, directory string) error {
	if c.Remote == "" {
		return errors.New("remote directory validation requires an SSH target")
	}
	if !strings.HasPrefix(directory, "/") {
		return fmt.Errorf("saved remote working directory must be absolute: %q", directory)
	}
	if _, err := SanitizePaneCommand(directory); err != nil {
		return fmt.Errorf("invalid saved remote working directory: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultCommandTimeout)
	defer cancel()
	command := buildRemoteShellCommand("test", "-d", directory) + " && " + buildRemoteShellCommand("test", "-x", directory)
	if _, err := runSSHContext(ctx, "--", c.Remote, command); err != nil {
		return fmt.Errorf("saved working directory %q is unavailable on SSH host %q: %w", directory, c.Remote, err)
	}
	return nil
}

// RunSilent executes a tmux command ignoring output
func (c *Client) RunSilent(args ...string) error {
	_, err := c.Run(args...)
	return err
}

// RunSilentContext executes a tmux command with cancellation support, ignoring stdout.
func (c *Client) RunSilentContext(ctx context.Context, args ...string) error {
	if guard := paneMutationGuardFromContext(ctx); guard != nil && isPaneInputCommand(args) {
		target := ""
		for i := 1; i < len(args); i++ {
			if args[i] == "--" {
				break
			}
			if args[i] == "-t" {
				if target != "" || i+1 >= len(args) {
					return fmt.Errorf("guarded pane input requires one exact target: %w", ErrPaneIdentityChanged)
				}
				i++
				target = args[i]
			}
		}
		if target != guard.target {
			return fmt.Errorf("guarded pane input cannot target another or implicit pane: %w", ErrPaneIdentityChanged)
		}
		return c.runPaneMutationIfCurrentContext(ctx, guard.target, guard.pid, paneMutationAgent, args...)
	}
	if _, fenced := observedSessionLifetimeFromContext(ctx); fenced && isPaneInputCommand(args) {
		return fmt.Errorf("pane input bound to an observed session requires a pane guard: %w", ErrPaneIdentityChanged)
	}
	_, err := c.RunContext(ctx, args...)
	return err
}

type observedSessionLifetimeContextKey struct{}

// WithObservedSessionLifetime binds guarded pane mutations executed with ctx
// to the physical session they were observed in. Each guarded mutation checks
// the session ID, name and server lifetime in tmux's command queue together
// with its pane guard, and pane input without a pane guard is refused, so a
// renamed, replaced or restarted session never receives it. A nested binding
// to a different lifetime fails closed.
func WithObservedSessionLifetime(ctx context.Context, observed SessionLifetime) context.Context {
	if ctx == nil {
		return nil
	}
	if existing, ok := observedSessionLifetimeFromContext(ctx); ok && existing != observed {
		// The zero lifetime never renders a condition, so every guarded
		// mutation under the conflicting binding is refused.
		observed = SessionLifetime{}
	}
	return context.WithValue(ctx, observedSessionLifetimeContextKey{}, observed)
}

func observedSessionLifetimeFromContext(ctx context.Context) (SessionLifetime, bool) {
	if ctx == nil {
		return SessionLifetime{}, false
	}
	observed, ok := ctx.Value(observedSessionLifetimeContextKey{}).(SessionLifetime)
	return observed, ok
}

type paneMutationGuardContextKey struct{}

type expectedPaneAgentTypeContextKey struct{}

type claimPaneAgentTypeContextKey struct{}

// expectedPaneAgentTypeConflict is an impossible canonical AgentType sentinel
// stored when a nested WithExpectedPaneAgentType conflicts with an outer pin,
// ensuring guarded mutations fail closed instead of weakening the outer pin.
const expectedPaneAgentTypeConflict AgentType = "\x00conflict"

// WithExpectedPaneAgentType pins the expected canonical @ntm_agent_type option
// for guarded pane mutations executed with ctx. If the pane's durable agent
// type has been rewritten or cleared (even on the same shell PID), guarded
// metadata, input, and Enter mutations fail closed with ErrPaneIdentityChanged.
// A nested binding cannot weaken or replace a conflicting outer pin.
func WithExpectedPaneAgentType(ctx context.Context, expected AgentType) context.Context {
	if ctx == nil {
		return nil
	}
	canonical := ParsePaneAgentTypeOption(string(expected))
	if canonical == AgentUnknown || canonical == AgentUser {
		return ctx
	}
	if existing := expectedPaneAgentTypeFromContext(ctx); existing != AgentUnknown {
		if existing == expectedPaneAgentTypeConflict || existing != canonical {
			return context.WithValue(ctx, expectedPaneAgentTypeContextKey{}, expectedPaneAgentTypeConflict)
		}
		return ctx
	}
	return context.WithValue(ctx, expectedPaneAgentTypeContextKey{}, canonical)
}

func expectedPaneAgentTypeFromContext(ctx context.Context) AgentType {
	if ctx == nil {
		return AgentUnknown
	}
	expected, ok := ctx.Value(expectedPaneAgentTypeContextKey{}).(AgentType)
	if !ok || expected == "" {
		return AgentUnknown
	}
	return expected
}

// WithObservedPaneAgentType fences guarded pane mutations against the agent
// identity that was observed on pane. When the pane carried an explicit durable
// @ntm_agent_type option (pane.RecordedType != ""), the mutation requires that
// exact durable option to remain unchanged (rejecting both clearing and
// re-tagging). When the pane was detected from its title or command without an
// explicit @ntm_agent_type option, the mutation allows the pane to remain
// unlabeled while still failing closed if another agent adopts it as a
// different type.
func WithObservedPaneAgentType(ctx context.Context, pane Pane) context.Context {
	if ctx == nil {
		return nil
	}
	if pane.RecordedType != "" {
		return WithExpectedPaneAgentType(ctx, pane.RecordedType)
	}
	canonical := ParsePaneAgentTypeOption(string(pane.Type))
	if canonical == AgentUnknown || canonical == AgentUser {
		return ctx
	}
	return withClaimPaneAgentType(ctx, canonical)
}

func withClaimPaneAgentType(ctx context.Context, claim AgentType) context.Context {
	if ctx == nil {
		return nil
	}
	if existing := claimPaneAgentTypeFromContext(ctx); existing != AgentUnknown {
		if existing == expectedPaneAgentTypeConflict || existing != claim {
			return context.WithValue(ctx, claimPaneAgentTypeContextKey{}, expectedPaneAgentTypeConflict)
		}
		return ctx
	}
	return context.WithValue(ctx, claimPaneAgentTypeContextKey{}, claim)
}

func claimPaneAgentTypeFromContext(ctx context.Context) AgentType {
	if ctx == nil {
		return AgentUnknown
	}
	claim, ok := ctx.Value(claimPaneAgentTypeContextKey{}).(AgentType)
	if !ok || claim == "" {
		return AgentUnknown
	}
	return claim
}

type paneMutationGuard struct {
	target      string
	pid         int
	beforeInput func(context.Context) error
}

// WithPaneMutationGuard fences shared agent delivery helpers without changing
// their protocols. Composer cleanup, ordinary sends, and verification/rescue
// keys all retain the same pane process and live-agent requirement. The scope
// covers pane input only; buffer loading and read-only observation are unchanged.
// An optional beforeInput check runs immediately before each queued input. A
// nested guard retains earlier checks and cannot weaken the existing binding.
func WithPaneMutationGuard(ctx context.Context, target string, expectedPID int, beforeInput ...func(context.Context) error) (context.Context, error) {
	if err := validatePhysicalPaneTarget(ctx, target); err != nil {
		return nil, err
	}
	if expectedPID <= 0 {
		return nil, errors.New("guarded pane input requires a positive expected PID")
	}
	if len(beforeInput) > 1 {
		return nil, errors.New("guarded pane input accepts at most one observation check")
	}
	var check func(context.Context) error
	if existing := paneMutationGuardFromContext(ctx); existing != nil {
		if existing.target != target || existing.pid != expectedPID {
			return nil, errors.New("guarded pane input cannot replace an existing pane binding")
		}
		check = existing.beforeInput
	}
	if len(beforeInput) == 1 && beforeInput[0] != nil {
		next := beforeInput[0]
		if check == nil {
			check = next
		} else {
			previous := check
			check = func(ctx context.Context) error {
				if err := previous(ctx); err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				return next(ctx)
			}
		}
	}
	return context.WithValue(ctx, paneMutationGuardContextKey{}, &paneMutationGuard{target: target, pid: expectedPID, beforeInput: check}), nil
}

func paneMutationGuardFromContext(ctx context.Context) *paneMutationGuard {
	if ctx == nil {
		return nil
	}
	guard, _ := ctx.Value(paneMutationGuardContextKey{}).(*paneMutationGuard)
	return guard
}

func isPaneInputCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "send-keys" || args[0] == "paste-buffer")
}

// IsInstalled checks if tmux is available on the target host
func (c *Client) IsInstalled() bool {
	if c.Remote == "" {
		return binaryExists(c.binaryPath())
	}
	// Check remote
	err := c.RunSilent("-V")
	return err == nil
}

// PreflightRestartShellContext checks the fixed shell used for a two-stage
// agent restart. It performs no pane mutation and belongs in dry-run preflight
// as well as immediately before respawn.
func (c *Client) PreflightRestartShellContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("restart shell preflight requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Remote != "" {
		out, err := c.RunContext(ctx, "if-shell", "/bin/sh -p -c 'test -f /bin/sh && test -x /bin/sh'",
			"display-message -p ntm_restart_shell_ready", "display-message -p ntm_restart_shell_unavailable")
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("cannot verify remote restart shell")
		}
		if out != "ntm_restart_shell_ready" {
			return errors.New("agent restart requires an executable /bin/sh")
		}
		return nil
	}
	info, err := os.Stat("/bin/sh")
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("agent restart requires an executable /bin/sh")
	}
	return nil
}

// RespawnPaneIfCurrentContext replaces only the process that the caller
// preflighted. The comparison and respawn share tmux's command queue, so another
// client cannot replace the pane between a separate PID read and this mutation.
// Agent callers request freshShell to prevent tmux from rerunning a stored
// direct-provider command before the saved launch can be delivered. Other panes
// retain ordinary respawn behavior. An observed working directory is preserved.
// An optional read-only check runs after ownership metadata is observed, before
// the queued mutation. Native recovery uses it to pin a child process whose
// parent shell PID can remain unchanged. It must not activate or claim anything.
func (c *Client) RespawnPaneIfCurrentContext(ctx context.Context, target string, expectedPID int, kill bool, workingDir string, freshShell bool, beforeRespawn ...func(context.Context) error) error {
	return c.respawnPaneIfCurrentContext(ctx, target, expectedPID, kill, workingDir, freshShell, paneMutationAny, beforeRespawn...)
}

// RespawnDeadPaneIfCurrentContext restores an observed retained pane to an
// interactive shell. Tmux 3.8 clears pane_pid after exit, so the dead-only guard
// compares an empty PID when none was observed. It also requires pane_dead=1
// in the same command queue as the respawn, preserving the ownership guards.
// No -k is issued: even a replacement that becomes live before respawn must
// not be killed. Callers must capture the working directory before exit.
func (c *Client) RespawnDeadPaneIfCurrentContext(ctx context.Context, pane Pane, workingDir string) error {
	if !pane.Dead || pane.PID < 0 || pane.IsServicePane() || pane.RotationToken != "" {
		return fmt.Errorf("pane %s is not an unclaimed retained pane: %w", pane.ID, ErrPaneIdentityChanged)
	}
	if workingDir == "" {
		return errors.New("retained pane recovery requires an observed working directory")
	}
	ctx = WithObservedPaneAgentType(ctx, pane)
	return c.respawnPaneIfCurrentContext(ctx, pane.ID, pane.PID, false, workingDir, true, paneMutationDead)
}

func (c *Client) respawnPaneIfCurrentContext(ctx context.Context, target string, expectedPID int, kill bool, workingDir string, freshShell bool, mode paneMutationMode, beforeRespawn ...func(context.Context) error) error {
	if len(beforeRespawn) > 1 {
		return errors.New("guarded respawn accepts at most one observation callback")
	}
	var check func(context.Context) error
	if len(beforeRespawn) == 1 {
		check = beforeRespawn[0]
	}
	if err := validatePhysicalPaneTarget(ctx, target); err != nil {
		return err
	}
	if expectedPID <= 0 && (mode != paneMutationDead || expectedPID != 0) {
		return errors.New("guarded pane mutation requires a positive expected PID")
	}
	if mode == paneMutationDead && kill {
		return errors.New("retained pane recovery cannot kill a live process")
	}
	if workingDir != "" {
		if !filepath.IsAbs(workingDir) {
			return errors.New("guarded respawn requires an absolute working directory")
		}
		for _, r := range workingDir {
			if unicode.IsControl(r) {
				return errors.New("guarded respawn working directory contains control characters")
			}
		}
	}
	if freshShell {
		if err := c.PreflightRestartShellContext(ctx); err != nil {
			return err
		}
	}
	args := []string{"respawn-pane", "-t", ExactTarget(target)}
	if kill {
		args = append(args, "-k")
	}
	if workingDir != "" {
		args = append(args, "-c", workingDir)
	}
	if freshShell {
		// Multiple argv bypass tmux's stored-command and default-shell -c
		// paths. -p ignores inherited startup/tracing controls; -i keeps the
		// replacement shell interactive for the saved launch and later input.
		args = append(args, "/bin/sh", "-p", "-i")
	}
	return c.runPaneMutationWithCheckIfCurrentContext(ctx, target, expectedPID, mode, check, args...)
}

type paneMutationMode int

const (
	paneMutationAny paneMutationMode = iota
	paneMutationShell
	paneMutationAgent
	paneMutationDead
)

// runPaneMutationIfCurrentContext evaluates its guard inside the tmux server,
// immediately before inserting the mutation in the same client command queue.
// It never uses a shell to interpret the command. The shell-only variant is for
// publishing and typing a launch into the replacement shell; a foreground agent
// that starts after the caller's observation must not receive those keystrokes.
func (c *Client) runPaneMutationIfCurrentContext(ctx context.Context, target string, expectedPID int, mode paneMutationMode, args ...string) error {
	return c.runPaneMutationWithCheckIfCurrentContext(ctx, target, expectedPID, mode, nil, args...)
}

func (c *Client) runPaneMutationWithCheckIfCurrentContext(ctx context.Context, target string, expectedPID int, mode paneMutationMode, beforeMutation func(context.Context) error, args ...string) error {
	if err := validatePhysicalPaneTarget(ctx, target); err != nil {
		return err
	}
	if expectedPID <= 0 && (mode != paneMutationDead || expectedPID != 0) {
		return errors.New("guarded pane mutation requires a positive expected PID")
	}
	if len(args) == 0 {
		return errors.New("guarded pane mutation requires a command")
	}
	if mode == paneMutationDead && args[0] != "respawn-pane" {
		return errors.New("dead pane guard is reserved for respawn")
	}
	guard := paneMutationGuardFromContext(ctx)
	if guard != nil && isPaneInputCommand(args) {
		if target != guard.target || expectedPID != guard.pid || mode == paneMutationShell {
			return fmt.Errorf("guarded pane input cannot override its agent binding: %w", ErrPaneIdentityChanged)
		}
		mode = paneMutationAgent
	}
	sessionCondition := ""
	if observed, fenced := observedSessionLifetimeFromContext(ctx); fenced {
		var err error
		if sessionCondition, err = observed.condition(); err != nil {
			return fmt.Errorf("pane %s: %w", target, ErrSessionIdentityChanged)
		}
	}
	// Adoption deliberately outranks old service tags. Observe the recorded
	// type using the same parser as topology, then pin that exact option in
	// the queued predicate before allowing a retained service tag. This also
	// supports registered plugin types without duplicating their registry.
	recorded, err := c.RunContext(ctx, "display-message", "-p", "-t", target, "[#{"+PaneAgentTypeOption+"}]")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch ClassifyCommandError(err).Kind {
		case CommandErrorPaneNotFound, CommandErrorSessionNotFound, CommandErrorNoServer:
			return fmt.Errorf("cannot observe guarded pane ownership: %w", ErrPaneIdentityChanged)
		}
		return errors.New("cannot observe guarded pane ownership")
	}
	if len(recorded) < 2 || len(recorded) > 258 || recorded[0] != '[' || recorded[len(recorded)-1] != ']' {
		return errors.New("guarded pane ownership metadata is malformed")
	}
	recorded = recorded[1 : len(recorded)-1]
	for _, r := range recorded {
		if unicode.IsControl(r) || strings.ContainsRune("#{},", r) {
			return errors.New("guarded pane ownership metadata cannot be compared safely")
		}
	}
	if claimType := claimPaneAgentTypeFromContext(ctx); claimType != AgentUnknown {
		if claimType == expectedPaneAgentTypeConflict || (recorded != "" && ParsePaneAgentTypeOption(recorded) != claimType) {
			return fmt.Errorf("pane %s already claimed as %q: %w", target, recorded, ErrPaneIdentityChanged)
		}
	}
	if expectedType := expectedPaneAgentTypeFromContext(ctx); expectedType != AgentUnknown {
		if expectedType == expectedPaneAgentTypeConflict || ParsePaneAgentTypeOption(recorded) != expectedType {
			return fmt.Errorf("pane %s: %w", target, ErrPaneIdentityChanged)
		}
	}
	condition := fmt.Sprintf("#{==:#{pane_pid},%d}", expectedPID)
	if mode == paneMutationDead {
		if expectedPID == 0 {
			condition = "#{==:#{pane_pid},}"
		}
		condition = "#{&&:#{==:#{pane_dead},1}," + condition + "}"
	}
	condition = "#{&&:" + condition + ",#{==:#{" + PaneAgentTypeOption + "}," + recorded + "}}"
	options := []string{PaneOptionRotationToken}
	if ParsePaneAgentTypeOption(recorded) == AgentUnknown {
		options = append(options, PaneOptionNTMService, PaneOptionACFSService)
	}
	for _, option := range options {
		condition = "#{&&:" + condition + ",#{==:#{" + option + "},}}"
	}
	if mode != paneMutationAny && mode != paneMutationDead {
		// Keep the permitted command names aligned with RunsBareShell. tmux
		// supplies the basename, even when the shell was invoked by full path.
		shells := make([]string, 0, len(bareShellCommands))
		for name := range bareShellCommands {
			shells = append(shells, name)
		}
		sort.Strings(shells)
		shellCondition := "0"
		for _, name := range shells {
			shellCondition = "#{||:" + shellCondition + ",#{==:#{pane_current_command}," + name + "}}"
		}
		if mode == paneMutationAgent {
			// A provider exiting to its parent shell does not change pane_pid.
			// Do not turn a delayed prompt or rescue Enter into shell input.
			shellCondition = "#{&&:#{!=:#{pane_current_command},},#{==:" + shellCondition + ",0}}"
		}
		condition = "#{&&:" + condition + ",#{&&:#{==:#{pane_dead},0}," + shellCondition + "}}"
	}
	if sessionCondition != "" {
		// Evaluated against the target pane's own session, so a pane whose
		// session was renamed, replaced or recreated by a restarted server
		// (which can reuse both the pane ID and the session ID) is refused.
		condition = "#{&&:" + condition + "," + sessionCondition + "}"
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = ShellQuote(arg)
	}
	if guard != nil && isPaneInputCommand(args) && guard.beforeInput != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := guard.beforeInput(ctx); err != nil {
			return err
		}
	}
	if beforeMutation != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := beforeMutation(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := c.RunContext(ctx, "if-shell", "-F", "-t", target, condition,
		strings.Join(quoted, " "), "display-message -p ntm_pane_identity_changed")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// CommandError includes the entire conditional command in argv. Saved
		// launch text and metadata must not escape through diagnostics.
		return fmt.Errorf("cannot perform guarded pane mutation (%s)", ClassifyCommandError(err).Kind)
	}
	if out != "" {
		return fmt.Errorf("pane %s: %w", target, ErrPaneIdentityChanged)
	}
	return nil
}

// WaitForPaneProcessStartContext waits until the same non-shell process is
// observed in the pane twice in succession on this client.
func (c *Client) WaitForPaneProcessStartContext(ctx context.Context, session, paneID string) (Pane, error) {
	return waitForPaneProcessStartContext(
		ctx,
		session,
		paneID,
		defaultPaneProcessStartTimeout,
		PaneProcessStartPoll,
		paneProcessStableObservations,
		c.GetPanesContext,
	)
}

// ApplyTiledLayout applies tiled layout to all windows
