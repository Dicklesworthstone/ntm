package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
)

func newUnlockCmd() *cobra.Command {
	var all bool
	var paneIdx int
	var taskID string

	cmd := &cobra.Command{
		Use:   "unlock <session> [patterns...]",
		Short: "Release file reservations",
		Long: `Release file path reservations held by this session's agent.

Without patterns, you must use --all to release all reservations.

When --pane and --task-id are supplied, the JSON envelope includes a
ReleaseReceipt block — the unlock-side mirror of the dispatch receipt
emitted by ` + "`ntm assign`" + ` (ntm#128/#129). For named paths NTM
checks the session agent's exact reservation patterns before and after
release. A retry with no matching reservations reports already_released.
Pane and task identify the caller's work item in the receipt.

Examples:
  ntm unlock myproject "src/api/**"       # Release specific pattern
  ntm unlock myproject --all              # Release all reservations
  ntm unlock myproject "*.go" "*.json"    # Release multiple patterns
  ntm unlock myproject "src/api/x.go" --pane=2 --task-id=br-123 --json`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session := args[0]
			patterns := args[1:]
			return runUnlock(cmd.Context(), session, patterns, all, paneIdx, taskID)
		},
	}

	cmd.Flags().BoolVar(&all, "all", false, "Release all reservations for this session")
	cmd.Flags().IntVar(&paneIdx, "pane", -1, "Pane index that originally held the reservation (for the release receipt; ntm#129)")
	cmd.Flags().StringVar(&taskID, "task-id", "", "Work-item id that owned the reservation (for the release receipt; ntm#129)")

	return cmd
}

// UnlockResult represents the result of an unlock operation.
type UnlockResult struct {
	Success    bool       `json:"success"`
	Session    string     `json:"session"`
	Agent      string     `json:"agent"`
	Released   int        `json:"released"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	Error      string     `json:"error,omitempty"`
	// Receipt is the wrapper-grade release receipt — populated only
	// when the caller supplies `--pane` AND `--task-id`. Idempotent on
	// already-released paths (AlreadyReleased=true, Released=false).
	// Conflicts get a structured Conflict block instead of free-form
	// error text so callers don't have to grep prose. See ntm#129.
	Receipt *ReleaseReceipt `json:"receipt,omitempty"`
}

// ReleaseReceipt mirrors the assign-side DispatchReceipt: identifies
// the path/pane/task that was released, exposes idempotency, and
// surfaces ownership conflicts in machine-readable shape. See ntm#129.
type ReleaseReceipt struct {
	Paths           []string         `json:"paths"`
	Session         string           `json:"session"`
	Pane            int              `json:"pane"`
	TaskID          string           `json:"task_id"`
	Released        bool             `json:"released"`
	AlreadyReleased bool             `json:"already_released,omitempty"`
	ReleaseCount    int              `json:"release_count"`
	Timestamp       string           `json:"timestamp"`
	Conflict        *ReleaseConflict `json:"conflict,omitempty"`
}

// ReleaseConflict captures ownership mismatches in structured form
// (wrappers can match on Reason rather than grepping prose).
type ReleaseConflict struct {
	Owner  string `json:"owner,omitempty"`
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`
}

func (c *ReleaseConflict) Error() string {
	return fmt.Sprintf("reservation %q held by %s: %s", c.Path, c.Owner, c.Reason)
}

func runUnlock(ctx context.Context, session string, patterns []string, all bool, paneIdx int, taskID string) error {
	if len(patterns) == 0 && !all {
		return fmt.Errorf("specify patterns to release or use --all")
	}

	if len(patterns) > 0 && all {
		return fmt.Errorf("use either specific patterns or --all")
	}

	session, projectKey, err := resolveAgentMailScope(ctx, session)
	if err != nil {
		return err
	}

	sessionAgent, err := loadResolvedSessionAgent(session, projectKey)
	if err != nil {
		return fmt.Errorf("loading session agent: %w", err)
	}
	if sessionAgent == nil {
		if IsJSONOutput() {
			result := UnlockResult{Success: false, Session: session, Error: "Session has no Agent Mail identity"}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(result); encErr != nil {
				return encErr
			}
			return jsonFailureExit()
		}
		return fmt.Errorf("session '%s' has no Agent Mail identity", session)
	}

	client := newAgentMailClient(projectKey)
	if !client.IsAvailable() {
		if IsJSONOutput() {
			result := UnlockResult{Success: false, Session: session, Agent: sessionAgent.AgentName, Error: agentMailUnavailableMessage(client)}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(result); encErr != nil {
				return encErr
			}
			return jsonFailureExit()
		}
		return agentMailUnavailableCLIError(client)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	wantReceipt := paneIdx >= 0 && taskID != ""
	var releaseResult *agentmail.ReleaseReservationsResult
	if wantReceipt && !all {
		releaseResult, err = releasePathsForReceipt(reqCtx, client, projectKey, sessionAgent.AgentName, patterns)
	} else {
		releaseResult, err = client.ReleaseReservations(reqCtx, projectKey, sessionAgent.AgentName, patterns, nil)
	}
	result := UnlockResult{Session: session, Agent: sessionAgent.AgentName}
	if releaseResult != nil {
		result.Released = releaseResult.Released
		if releaseResult.ReleasedAt != nil {
			t := releaseResult.ReleasedAt.Time
			result.ReleasedAt = &t
		}
	}
	switch {
	case err != nil:
		result.Error = err.Error()
	case releaseResult == nil:
		result.Error = "release returned no result"
	case !all && !wantReceipt && result.Released == 0:
		result.Error = fmt.Sprintf("released 0 reservations for %d requested pattern(s)", len(patterns))
	default:
		result.Success = true
	}

	// Populate the release receipt when the caller supplied the
	// pane+task-id pair (ntm#129). Idempotency: when result.Released==0
	// but no error occurred, treat as "already released" so wrappers
	// can distinguish from genuine failures.
	if wantReceipt {
		ts := time.Now().UTC().Format(time.RFC3339Nano)
		if result.ReleasedAt != nil {
			ts = result.ReleasedAt.UTC().Format(time.RFC3339Nano)
		}
		receipt := &ReleaseReceipt{
			Paths:        patterns,
			Session:      session,
			Pane:         paneIdx,
			TaskID:       taskID,
			Released:     result.Success && result.Released > 0,
			ReleaseCount: result.Released,
			Timestamp:    ts,
		}
		if !receipt.Released && result.Error == "" {
			receipt.AlreadyReleased = true
		}
		// Transport and readback failures are errors, not ownership conflicts.
		errors.As(err, &receipt.Conflict)
		result.Receipt = receipt
	}

	if IsJSONOutput() {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(result); encErr != nil {
			return encErr
		}
		if !result.Success {
			return jsonFailureExit()
		}
		return nil
	}

	if result.Success {
		if all {
			if result.Released == 0 {
				fmt.Printf("No active reservations to release for %s\n", result.Agent)
			} else {
				fmt.Printf("Released %d reservation(s) for %s\n", result.Released, result.Agent)
			}
		} else {
			fmt.Printf("Released %d reservation(s)\n", result.Released)
			for _, p := range patterns {
				fmt.Printf("  [_] %s\n", p)
			}
		}
		return nil
	}

	if result.Error != "" {
		return fmt.Errorf("%s", result.Error)
	}
	return fmt.Errorf("unlock failed")
}

// receiptPatternKey compares the project-relative spelling used by Agent
// Mail with absolute and ./-prefixed spellings used by older servers and
// wrappers. Refuse ambiguous inputs instead of certifying they are absent.
func receiptPatternKey(projectKey, raw string) (string, error) {
	pattern := filepath.ToSlash(raw)
	if pattern == "" || strings.TrimSpace(pattern) != pattern || strings.ContainsRune(pattern, 0) ||
		strings.Contains(pattern, "\\") || pattern == "~" || strings.HasPrefix(pattern, "~/") ||
		strings.Contains("/"+pattern+"/", "/../") {
		return "", fmt.Errorf("cannot verify reservation pattern %q; use a project-relative pattern without parent traversal", raw)
	}
	key := agentmail.ReservationPatternKey(pattern, projectKey)
	if key == "." || key == "" || filepath.IsAbs(key) || filepath.VolumeName(key) != "" ||
		(len(key) >= 2 && key[1] == ':') {
		return "", fmt.Errorf("reservation pattern %q must identify a path within project %q", raw, projectKey)
	}
	return key, nil
}

// releasePathsForReceipt binds a release to the observed lease IDs. A newer
// lease acquired between inspection and release must survive that mutation.
func releasePathsForReceipt(ctx context.Context, client *agentmail.Client, projectKey, agent string, patterns []string) (*agentmail.ReleaseReservationsResult, error) {
	wanted := make(map[string]bool, len(patterns))
	keys := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		key, err := receiptPatternKey(projectKey, pattern)
		if err != nil {
			return nil, err
		}
		wanted[key] = true
		keys = append(keys, key)
	}
	active, err := client.ReadActiveReservations(ctx, projectKey)
	if err != nil {
		return nil, fmt.Errorf("inspect reservations before release: %w", err)
	}
	owned := make(map[string]bool)
	other := make(map[string]string)
	var ids []int
	spellings := make(map[string]string)
	for _, r := range active {
		if r.ReleasedTS != nil {
			continue
		}
		key, err := receiptPatternKey(projectKey, r.PathPattern)
		if err != nil {
			return nil, err
		}
		if !wanted[key] {
			continue
		}
		if prior, ok := spellings[key]; ok && prior != r.PathPattern {
			return nil, fmt.Errorf("ambiguous reservation spellings %q and %q", prior, r.PathPattern)
		}
		spellings[key] = r.PathPattern
		if r.AgentName == agent {
			ids = append(ids, r.ID)
			owned[key] = true
		} else {
			other[key] = r.AgentName
		}
	}
	for _, pattern := range keys {
		if !owned[pattern] && other[pattern] != "" {
			return nil, &ReleaseConflict{Path: pattern, Owner: other[pattern], Reason: "owner_mismatch"}
		}
	}
	if len(ids) == 0 {
		return &agentmail.ReleaseReservationsResult{}, nil
	}
	result, err := client.ReleaseReservations(ctx, projectKey, agent, nil, ids)
	if err != nil {
		return result, err
	}
	if result == nil || result.Released < 0 || result.Released > len(ids) {
		return nil, fmt.Errorf("invalid release count for %d observed reservations", len(ids))
	}
	active, err = client.ReadActiveReservations(ctx, projectKey)
	if err != nil {
		return result, fmt.Errorf("verify reservation release: %w", err)
	}
	for _, r := range active {
		if r.ReleasedTS != nil {
			continue
		}
		key, keyErr := receiptPatternKey(projectKey, r.PathPattern)
		if keyErr != nil {
			return result, keyErr
		}
		if !wanted[key] {
			continue
		}
		if r.AgentName == agent {
			return result, &ReleaseConflict{Path: r.PathPattern, Owner: agent, Reason: "still_reserved"}
		}
		if !owned[key] {
			return result, &ReleaseConflict{Path: r.PathPattern, Owner: r.AgentName, Reason: "owner_mismatch"}
		}
	}
	return result, nil
}
