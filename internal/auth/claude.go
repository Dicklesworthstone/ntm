package auth

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// AuthState represents the current state of authentication
type AuthState string

const (
	AuthInProgress     AuthState = "in_progress"
	AuthNeedsBrowser   AuthState = "needs_browser"
	AuthNeedsChallenge AuthState = "needs_challenge"
	AuthSuccess        AuthState = "success"
	AuthFailed         AuthState = "failed"
)

// AuthResult contains the result of an authentication attempt
type AuthResult struct {
	State AuthState
	Error error
	URL   string // For manual browser opening
}

// ClaudeAuthFlow handles the authentication process for Claude Code
type ClaudeAuthFlow struct {
	isRemote      bool
	sendKeys      func(context.Context, string, string, bool) error
	pasteKeys     func(context.Context, string, string, bool) error
	captureOutput func(context.Context, string, int) (string, error)
	pollInterval  time.Duration
	wait          func(context.Context, time.Duration) error

	baselineMu sync.Mutex
	baselines  map[string]string // Last observed pane output, seeded before /login.
}

// NewClaudeAuthFlow creates a new Claude auth flow handler
func NewClaudeAuthFlow(isRemote bool) *ClaudeAuthFlow {
	return &ClaudeAuthFlow{
		isRemote: isRemote,
		sendKeys: tmux.SendKeysContext,
		pasteKeys: func(ctx context.Context, paneID, prompt string, enter bool) error {
			return tmux.DefaultClient.PasteKeysContext(ctx, paneID, prompt, enter)
		},
		captureOutput: tmux.CapturePaneOutputContext,
		pollInterval:  time.Second,
		wait: func(ctx context.Context, delay time.Duration) error {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
	}
}

// InitiateAuth starts the authentication process
func (f *ClaudeAuthFlow) InitiateAuth(ctx context.Context, paneID string) error {
	if ctx == nil {
		return fmt.Errorf("auth context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Sending /login does not immediately erase scrollback. Capture the old
	// output first so a previous login cannot authorize this attempt's work.
	baseline, err := f.captureOutput(ctx, paneID, 30)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("capture auth baseline for pane %q: %w", paneID, err)
	}
	if err := f.sendKeys(ctx, paneID, "/login", true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.baselineMu.Lock()
	if f.baselines == nil {
		f.baselines = make(map[string]string)
	}
	f.baselines[paneID] = baseline
	f.baselineMu.Unlock()
	return nil
}

// MonitorAuth watches pane output for auth prompts and terminal results.
// After InitiateAuth, only newly observed output can advance the attempt.
func (f *ClaudeAuthFlow) MonitorAuth(ctx context.Context, paneID string) (*AuthResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("auth context is required")
	}
	pollInterval := f.pollInterval
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			output, err := f.captureOutput(ctx, paneID, 30)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				return nil, fmt.Errorf("capture auth pane %q: %w", paneID, err)
			}

			f.baselineMu.Lock()
			baseline, initiated := f.baselines[paneID]
			if initiated {
				// Advance with the viewport. Keeping the original baseline forever
				// suppresses a genuinely new, identical success after a screen redraw.
				f.baselines[paneID] = output
			}
			f.baselineMu.Unlock()
			output = authOutputAfterBaseline(baseline, output)

			// Pending signals participate in ordering too: a newer browser URL
			// or code prompt invalidates an older terminal success or failure.
			switch f.latestAuthResult(output) {
			case AuthSuccess:
				return &AuthResult{State: AuthSuccess}, nil
			case AuthFailed:
				return &AuthResult{State: AuthFailed, Error: fmt.Errorf("authentication failed")}, nil
			case AuthNeedsChallenge:
				return &AuthResult{State: AuthNeedsChallenge}, nil
			case AuthNeedsBrowser:
				url, _ := f.DetectBrowserURL(output)
				return &AuthResult{State: AuthNeedsBrowser, URL: url}, nil
			}
		}
	}
}

// WaitForAuth waits for a terminal result, reporting changed pending prompts.
// Repeated prompts are normal while the operator works in the browser; neither
// a repeated prompt nor a browser-to-challenge transition is an auth failure.
func (f *ClaudeAuthFlow) WaitForAuth(ctx context.Context, paneID string, progress func(AuthResult)) error {
	var previous AuthResult
	for {
		result, err := f.MonitorAuth(ctx, paneID)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch result.State {
		case AuthSuccess:
			return nil
		case AuthFailed:
			if result.Error != nil {
				return result.Error
			}
			return fmt.Errorf("authentication failed")
		case AuthNeedsBrowser, AuthNeedsChallenge:
			if progress != nil && (result.State != previous.State || result.URL != previous.URL) {
				progress(*result)
			}
			previous = *result
		default:
			return fmt.Errorf("unexpected authentication state %q", result.State)
		}
	}
}

// authOutputAfterBaseline removes unchanged leading lines already visible
// in the preceding capture. The viewport may scroll or replace its last prompt
// line, so match complete lines at each possible old viewport offset, not byte
// prefixes that could accidentally strip part of a new authentication signal.
func authOutputAfterBaseline(baseline, output string) string {
	baseline = strings.TrimRight(baseline, " \t\r\n")
	if baseline == "" {
		return output
	}
	before := strings.Split(baseline, "\n")
	after := strings.Split(strings.TrimRight(output, " \t\r\n"), "\n")
	matched := 0
	for start := range before {
		n := 0
		for start+n < len(before) && n < len(after) && before[start+n] == after[n] {
			n++
		}
		if n > matched {
			matched = n
		}
	}
	return strings.Join(after[matched:], "\n")
}

// SendContinuation sends a prompt to continue after auth is complete
func (f *ClaudeAuthFlow) SendContinuation(ctx context.Context, paneID, prompt string) error {
	if ctx == nil {
		return fmt.Errorf("auth context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Wait briefly for the prompt to be ready, without outliving a canceled
	// rotation or sending into the pane after the caller has stopped waiting.
	if err := f.wait(ctx, 500*time.Millisecond); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Send continuation prompt
	return f.pasteKeys(ctx, paneID, prompt, true)
}

// claudeLoginURLRegex matches the Claude login URL
var claudeLoginURLRegex = regexp.MustCompile(`https://claude\.ai/login\S*`)

// DetectBrowserURL finds the auth URL in the output
func (f *ClaudeAuthFlow) DetectBrowserURL(output string) (string, bool) {
	// Pattern: "Visit https://claude.ai/login?..." or "Open this URL: https://..."
	// We'll look for standard https links associated with claude/login
	matches := claudeLoginURLRegex.FindAllString(output, -1)
	if len(matches) > 0 {
		return strings.TrimRight(matches[len(matches)-1], ".,;:!?)]}\"'"), true
	}
	return "", false
}

func (f *ClaudeAuthFlow) latestAuthResult(output string) AuthState {
	state, latest := AuthInProgress, -1
	for _, candidate := range []struct {
		state AuthState
		index int
	}{
		{AuthSuccess, latestAuthSignal(output, "Successfully logged in", "Login successful")},
		{AuthFailed, latestAuthSignal(output, "Login failed", "Authentication failed", "Error logging in")},
		{AuthNeedsChallenge, latestAuthSignal(output, "Enter code:", "Enter the code")},
	} {
		if candidate.index > latest {
			state, latest = candidate.state, candidate.index
		}
	}
	urls := claudeLoginURLRegex.FindAllStringIndex(output, -1)
	if len(urls) > 0 && urls[len(urls)-1][0] > latest {
		state = AuthNeedsBrowser
	}
	return state
}

func latestAuthSignal(output string, signals ...string) int {
	latest := -1
	for _, signal := range signals {
		if index := strings.LastIndex(output, signal); index > latest {
			latest = index
		}
	}
	return latest
}
