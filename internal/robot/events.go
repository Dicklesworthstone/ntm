package robot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// =============================================================================
// --robot-events Command Implementation (br-kpvhy)
// =============================================================================

// EventsOptions configures the --robot-events command.
type EventsOptions struct {
	// SinceCursor is the cursor to replay from. 0 = from beginning.
	SinceCursor int64

	// Limit is the maximum number of events to return.
	Limit int

	// Tail requests the newest Limit matching events instead of the oldest page
	// starting at SinceCursor=0.
	Tail bool

	// Order controls result ordering ("asc" default, or "desc" for newest-first).
	Order string

	// IncidentID enables bounded replay around a durable incident timeline.
	IncidentID string

	// AsOf reconstructs the most recent bounded attention context at or before a timestamp.
	AsOf time.Time

	// WindowBefore controls bounded incident replay context before the incident start.
	WindowBefore time.Duration

	// WindowAfter controls bounded incident replay context after the incident end.
	WindowAfter time.Duration

	// Session filters events to a specific session.
	Session string

	// Profile is the filter preset to use (operator, debug, minimal, alerts).
	// Explicit filters override profile defaults.
	Profile string

	// CategoryFilter restricts to specific event categories.
	CategoryFilter []string

	// ActionabilityFilter restricts to specific actionability levels.
	ActionabilityFilter []string

	// SeverityFilter restricts to specific severity levels.
	SeverityFilter []string

	// Feed overrides the process-global attention feed when non-nil.
	Feed *AttentionFeed `json:"-"`

	// Store overrides the process-global projection store when ExplicitStore is true.
	Store         *state.Store `json:"-"`
	ExplicitStore bool         `json:"-"`

	// ResolveProject optionally resolves a validated live session's project
	// directory when the durable runtime inventory has not observed it yet.
	ResolveProject func() (string, error) `json:"-"`
}

// EventsOutput is the JSON response for --robot-events.
type EventsOutput struct {
	RobotResponse

	// Events is the list of events matching the query.
	Events []AttentionEvent `json:"events"`

	// NextCursor is the cursor to use for the next request.
	// Use this as --since-cursor for the next --robot-events call to continue from here.
	NextCursor int64 `json:"next_cursor"`

	// HasMore indicates if more events exist beyond limit.
	HasMore bool `json:"has_more"`

	// ReplayWindow describes the available cursor range.
	ReplayWindow *SnapshotReplayWindowInfo `json:"replay_window,omitempty"`

	// ReplayTarget describes the historical replay mode when replay is not cursor-based.
	ReplayTarget *HistoricalReplayTarget `json:"replay_target,omitempty"`

	// Reconstruction describes how historical replay was built when applicable.
	Reconstruction *ReconstructionMeta `json:"reconstruction,omitempty"`

	// Boundedness describes the effective limits applied to a historical replay.
	Boundedness *HistoricalBoundedness `json:"boundedness,omitempty"`

	// Incident surfaces the durable incident anchor for incident replay mode.
	Incident *SnapshotIncident `json:"incident,omitempty"`
}

const (
	DefaultIncidentReplayWindowBefore = 5 * time.Minute
	DefaultIncidentReplayWindowAfter  = time.Minute
	MaxIncidentReplayWindow           = time.Hour
	MaxHistoricalAsOfAge              = 24 * time.Hour
)

// HistoricalReplayTarget identifies the explicit historical replay target.
type HistoricalReplayTarget struct {
	Mode        string `json:"mode"`
	Ref         string `json:"ref,omitempty"`
	RequestedAt string `json:"requested_at,omitempty"`
}

// HistoricalBoundedness reports the effective limits applied to a historical replay query.
type HistoricalBoundedness struct {
	RequestedRangeMS int64  `json:"requested_range_ms,omitempty"`
	AllowedRangeMS   int64  `json:"allowed_range_ms,omitempty"`
	EventsRequested  string `json:"events_requested,omitempty"`
	EventsLimit      int    `json:"events_limit,omitempty"`
	Truncated        bool   `json:"truncated"`
}

// PrintEvents outputs attention events since a cursor with optional filtering.
// This is the raw replay/feed surface for robot clients.
func PrintEvents(opts EventsOptions) error {
	output, _ := BuildEventsOutput(opts)
	return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot events failed")
}

// BuildEventsOutput resolves a robot attention replay request and returns the JSON payload plus suggested HTTP status.
func BuildEventsOutput(opts EventsOptions) (EventsOutput, int) {
	feed := opts.Feed
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return EventsOutput{
			RobotResponse: NewErrorResponse(
				errors.New("attention feed not initialized"),
				"FEED_UNAVAILABLE",
				"The attention feed service is not running",
			),
			Events: []AttentionEvent{},
		}, 503
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	modeCount := 0
	if strings.TrimSpace(opts.IncidentID) != "" {
		modeCount++
	}
	if !opts.AsOf.IsZero() {
		modeCount++
	}
	if modeCount > 1 {
		return EventsOutput{
			RobotResponse: NewErrorResponse(
				fmt.Errorf("historical replay modes are mutually exclusive"),
				ErrCodeInvalidFlag,
				"Use either --events-incident or --events-as-of, not both",
			),
			Events: []AttentionEvent{},
		}, 400
	}

	var (
		events          []AttentionEvent
		newestCursor    int64
		err             error
		reconstruction  *ReconstructionMeta
		replayTarget    *HistoricalReplayTarget
		boundedness     *HistoricalBoundedness
		incidentSummary *SnapshotIncident
		tailMode        bool
	)

	switch {
	case strings.TrimSpace(opts.IncidentID) != "":
		windowBefore := opts.WindowBefore
		if windowBefore <= 0 {
			windowBefore = DefaultIncidentReplayWindowBefore
		}
		windowAfter := opts.WindowAfter
		if windowAfter <= 0 {
			windowAfter = DefaultIncidentReplayWindowAfter
		}
		requestedRange := windowBefore + windowAfter
		if requestedRange > MaxIncidentReplayWindow {
			return EventsOutput{
				RobotResponse: NewErrorResponse(
					fmt.Errorf("incident replay window %s exceeds max %s", requestedRange, MaxIncidentReplayWindow),
					ErrCodeInvalidFlag,
					fmt.Sprintf("Reduce the replay window so it is <= %s", MaxIncidentReplayWindow),
				),
				Events: []AttentionEvent{},
			}, 400
		}

		events, newestCursor, err = feed.ReplayForIncident(opts.IncidentID, windowBefore, windowAfter)
		if err != nil {
			code := ErrCodeInternalError
			status := 500
			if strings.Contains(err.Error(), "not found") {
				code = ErrCodeNotFound
				status = 404
			}
			return EventsOutput{
				RobotResponse: NewErrorResponse(err, code, ""),
				Events:        []AttentionEvent{},
			}, status
		}
		if store := opts.Store; store != nil {
			if incident, incidentErr := store.GetIncident(opts.IncidentID); incidentErr == nil && incident != nil {
				summary := snapshotIncidentFromState(*incident)
				incidentSummary = &summary
			}
		}
		replayTarget = &HistoricalReplayTarget{
			Mode: "incident_replay",
			Ref:  "incident:" + strings.TrimSpace(opts.IncidentID),
		}
		boundedness = &HistoricalBoundedness{
			RequestedRangeMS: requestedRange.Milliseconds(),
			AllowedRangeMS:   MaxIncidentReplayWindow.Milliseconds(),
			EventsRequested:  "bounded_context",
			EventsLimit:      limit,
		}
	case !opts.AsOf.IsZero():
		asOf := opts.AsOf.UTC()
		now := time.Now().UTC()
		if asOf.After(now) {
			return EventsOutput{
				RobotResponse: NewErrorResponse(
					fmt.Errorf("as-of time cannot be in the future"),
					ErrCodeInvalidFlag,
					"Use an RFC3339 timestamp at or before the current time",
				),
				Events: []AttentionEvent{},
			}, 400
		}
		if now.Sub(asOf) > MaxHistoricalAsOfAge {
			return EventsOutput{
				RobotResponse: NewErrorResponse(
					fmt.Errorf("as-of time is older than %s", MaxHistoricalAsOfAge),
					ErrCodeInvalidFlag,
					fmt.Sprintf("Use an as-of timestamp within the last %s", MaxHistoricalAsOfAge),
				),
				Events: []AttentionEvent{},
			}, 400
		}

		opts.Limit = limit
		events, reconstruction, err = feed.ReconstructAsOf(opts)
		if err != nil {
			return EventsOutput{
				RobotResponse: NewErrorResponse(err, ErrCodeInternalError, ""),
				Events:        []AttentionEvent{},
				NextCursor:    opts.SinceCursor,
			}, 500
		}
		newestCursor = maxAttentionEventCursor(events)
		replayTarget = &HistoricalReplayTarget{
			Mode:        "as_of",
			RequestedAt: asOf.Format(time.RFC3339Nano),
		}
		boundedness = &HistoricalBoundedness{
			RequestedRangeMS: feed.Stats().RetentionPeriod.Milliseconds(),
			AllowedRangeMS:   MaxHistoricalAsOfAge.Milliseconds(),
			EventsRequested:  "bounded_context",
			EventsLimit:      limit,
			Truncated:        reconstruction != nil && reconstruction.Partial,
		}
	case opts.Tail && opts.SinceCursor == 0:
		tailMode = true
		events, newestCursor, err = feed.replayRecentMatching(limit+1, opts)
		if err != nil {
			return EventsOutput{
				RobotResponse: NewErrorResponse(err, ErrCodeInternalError, ""),
				Events:        []AttentionEvent{},
			}, 500
		}
	default:
		events, newestCursor, err = feed.Replay(opts.SinceCursor, limit+1)
		if err != nil {
			var cursorErr *CursorExpiredError
			if errors.As(err, &cursorErr) {
				details := cursorErr.ToDetails()
				return EventsOutput{
					RobotResponse: NewErrorResponse(
						cursorErr,
						ErrCodeCursorExpired,
						details.ResyncCommand,
					),
					Events: []AttentionEvent{},
					ReplayWindow: &SnapshotReplayWindowInfo{
						Supported:       true,
						OldestCursor:    details.EarliestCursor,
						RetentionPeriod: details.RetentionPeriod,
						ResyncCommand:   details.ResyncCommand,
					},
				}, 409
			}
			return EventsOutput{
				RobotResponse: NewErrorResponse(err, ErrCodeInternalError, ""),
				Events:        []AttentionEvent{},
				NextCursor:    opts.SinceCursor,
			}, 500
		}
	}

	// Apply filters
	opts.Feed = feed
	filtered := events
	if !tailMode && opts.AsOf.IsZero() {
		filtered, err = filterEventsForRobot(events, opts)
		if err != nil {
			return EventsOutput{
				RobotResponse: NewErrorResponse(err, ErrCodeInternalError, ""),
				Events:        []AttentionEvent{},
				NextCursor:    opts.SinceCursor,
			}, 500
		}
	}

	// Forward replay may have another raw page even when filters exclude all
	// its rows. Tail replay already fetched up to limit+1 matching events.
	hasMore := len(events) > limit
	if len(filtered) > limit {
		if tailMode {
			filtered = filtered[len(filtered)-limit:]
		} else {
			filtered = filtered[:limit]
		}
		hasMore = true
	}

	// Compute next cursor.
	//
	// When the page filtered empty, the caller must resume from the end of the
	// page it just consumed — not from the whole feed's newest cursor. Jumping to
	// the newest skipped every event in between, so a filter matching one event
	// at cursor 300 in a 500-event feed reported an empty page with
	// next_cursor 500 and the match was never returned.
	nextCursor := int64(0)
	switch {
	case !opts.AsOf.IsZero():
		// Historical results are ordered by observation time, which can differ
		// from insertion order when a producer reports an older observation.
		nextCursor = newestCursor
	case len(filtered) > 0:
		nextCursor = filtered[len(filtered)-1].Cursor
	case len(events) > 0:
		nextCursor = events[len(events)-1].Cursor
	case newestCursor > 0:
		nextCursor = newestCursor
	}
	if tailMode && newestCursor > nextCursor {
		nextCursor = newestCursor
	}
	if strings.EqualFold(strings.TrimSpace(opts.Order), "desc") && len(filtered) > 1 {
		for i, j := 0, len(filtered)-1; i < j; i, j = i+1, j-1 {
			filtered[i], filtered[j] = filtered[j], filtered[i]
		}
	}

	// Build replay window info
	stats := feed.Stats()
	replayWindow := &SnapshotReplayWindowInfo{
		Supported:       true,
		OldestCursor:    stats.OldestCursor,
		LatestCursor:    stats.NewestCursor,
		RetentionPeriod: stats.RetentionPeriod.String(),
		ResyncCommand:   "ntm --robot-snapshot",
	}

	if boundedness != nil {
		boundedness.Truncated = boundedness.Truncated || hasMore
	}
	if reconstruction != nil && hasMore && !containsReplayWarning(reconstruction.Warnings, "PARTIAL_DATA") {
		reconstruction.Warnings = append(reconstruction.Warnings, "PARTIAL_DATA")
		reconstruction.Partial = true
		if reconstruction.Confidence == "" || reconstruction.Confidence == ReconstructionConfidenceHigh {
			reconstruction.Confidence = ReconstructionConfidenceMedium
		}
	}

	return EventsOutput{
		RobotResponse: RobotResponse{
			Success:      true,
			Timestamp:    time.Now().UTC().Format(time.RFC3339),
			Version:      AttentionContractVersion,
			OutputFormat: "json",
		},
		Events:         filtered,
		NextCursor:     nextCursor,
		HasMore:        hasMore,
		ReplayWindow:   replayWindow,
		ReplayTarget:   replayTarget,
		Reconstruction: reconstruction,
		Boundedness:    boundedness,
		Incident:       incidentSummary,
	}, 200
}

// filterEventsForRobot applies profile-based and explicit filters.
// Profile filters use minimum thresholds; explicit filters are exact matches.
func filterEventsForRobot(events []AttentionEvent, opts EventsOptions) ([]AttentionEvent, error) {
	// Check if any filters are active
	hasFilters := opts.Profile != "" || opts.Session != "" ||
		len(opts.CategoryFilter) > 0 || len(opts.ActionabilityFilter) > 0 ||
		len(opts.SeverityFilter) > 0

	if !hasFilters {
		return events, nil
	}

	scope := AttentionScope{Session: opts.Session}
	feed := opts.Feed
	if feed == nil {
		feed = PeekAttentionFeed()
	}
	if feed != nil {
		var err error
		scope, err = feed.Scope(opts.Session)
		if err != nil {
			return nil, err
		}
	}

	matches := robotEventMatcher(opts, scope)
	filtered := make([]AttentionEvent, 0, len(events))
	for _, event := range events {
		if matches(event) {
			filtered = append(filtered, event)
		}
	}
	return filtered, nil
}

func robotEventMatcher(opts EventsOptions, scope AttentionScope) func(AttentionEvent) bool {
	// Resolve profile filters (only if profile specified)
	var resolved ResolvedFilters
	if opts.Profile != "" {
		resolved = ResolveEffectiveFilters(opts.Profile, ProfileFilters{})
	}

	// Build filter sets for explicit filters (exact match)
	categorySet := toStringSetForEvents(opts.CategoryFilter)
	actionabilitySet := toStringSetForEvents(opts.ActionabilityFilter)
	severitySet := toStringSetForEvents(opts.SeverityFilter)
	return func(event AttentionEvent) bool {
		return (opts.Profile == "" || resolved.MatchesFilters(&event)) &&
			(len(categorySet) == 0 || categorySet[string(event.Category)]) &&
			(len(actionabilitySet) == 0 || actionabilitySet[string(event.Actionability)]) &&
			(len(severitySet) == 0 || severitySet[string(event.Severity)]) &&
			scope.Matches(event)
	}
}

// toStringSetForEvents converts a slice of strings to a set (map[string]bool).
func toStringSetForEvents(strs []string) map[string]bool {
	if len(strs) == 0 {
		return nil
	}
	set := make(map[string]bool, len(strs))
	for _, s := range strs {
		set[s] = true
	}
	return set
}

func maxAttentionEventCursor(events []AttentionEvent) int64 {
	var cursor int64
	for _, event := range events {
		if event.Cursor > cursor {
			cursor = event.Cursor
		}
	}
	return cursor
}

func containsReplayWarning(items []string, needle string) bool {
	for _, item := range items {
		if item == needle {
			return true
		}
	}
	return false
}

func applyProfileToDigestOptions(profile string, opts AttentionDigestOptions) AttentionDigestOptions {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return opts
	}

	resolved := ResolveEffectiveFilters(profile, ProfileFilters{})
	if len(resolved.Categories) > 0 {
		opts.Categories = append([]EventCategory(nil), resolved.Categories...)
	}
	if len(resolved.ExcludeTypes) > 0 {
		opts.ExcludeTypes = append([]EventType(nil), resolved.ExcludeTypes...)
	}
	if resolved.MinSeverity != "" {
		opts.MinSeverity = resolved.MinSeverity
	}
	if resolved.MinActionability != "" {
		opts.MinActionability = resolved.MinActionability
	}
	return opts
}

func filterAttentionEventsByProfile(events []AttentionEvent, profile string) []AttentionEvent {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return events
	}

	resolved := ResolveEffectiveFilters(profile, ProfileFilters{})
	filtered := make([]AttentionEvent, 0, len(events))
	for _, event := range events {
		if resolved.MatchesFilters(&event) {
			filtered = append(filtered, event)
		}
	}
	return filtered
}

func buildAttentionNextCommand(opts AttentionOptions, cursor int64) string {
	parts := []string{fmt.Sprintf("ntm --robot-attention --attention-cursor=%d", cursor)}
	if opts.TimeoutSet && opts.Timeout == 0 {
		parts = append(parts, "--attention-timeout=0")
	}
	if opts.Session != "" {
		parts = append(parts, fmt.Sprintf("--attention-session=%s", opts.Session))
	}
	if opts.Profile != "" {
		parts = append(parts, fmt.Sprintf("--profile=%s", opts.Profile))
	}
	if opts.Condition != "" && opts.Condition != WaitConditionAttention {
		parts = append(parts, fmt.Sprintf("--attention-condition=%s", opts.Condition))
	}
	if opts.MailTo != "" {
		parts = append(parts, "--attention-mail-to="+tmux.ShellQuote(opts.MailTo))
	}
	return strings.Join(parts, " ")
}

// =============================================================================
// --robot-overlay (br-a6cmp)
// =============================================================================

var (
	overlayExecCommand      = exec.Command
	overlayBinaryPath       = tmux.BinaryPath
	overlayIsInstalled      = tmux.IsInstalled
	overlayInTmux           = tmux.InTmux
	overlaySessionExists    = tmux.SessionExists
	overlayCurrentSession   = tmux.GetCurrentSession
	overlayOSExecutable     = os.Executable
	overlayLaunchProbeDelay = 150 * time.Millisecond
	overlayWaitCommand      = func(cmd *exec.Cmd) <-chan error {
		waitCh := make(chan error, 1)
		go func() {
			waitCh <- cmd.Wait()
		}()
		return waitCh
	}
)

// OverlayOptions configures the --robot-overlay command.
type OverlayOptions struct {
	Session string
	Cursor  int64
	NoWait  bool
}

// OverlayOutput reports the result of a --robot-overlay request.
type OverlayOutput struct {
	RobotResponse
	Session   string `json:"session"`
	Cursor    int64  `json:"cursor,omitempty"`
	NoWait    bool   `json:"no_wait"`
	Launched  bool   `json:"launched"`
	Dismissed bool   `json:"dismissed"`
	PID       int    `json:"pid,omitempty"`
}

func overlayPopupInnerCommand(ntmBin, session string, attentionCursor int64) string {
	parts := []string{
		"NTM_POPUP=1",
		tmux.ShellQuote(ntmBin),
		"dashboard",
		"--popup",
	}
	if attentionCursor > 0 {
		parts = append(parts, "--attention-cursor", strconv.FormatInt(attentionCursor, 10))
	}
	parts = append(parts, tmux.ShellQuote(session))
	return strings.Join(parts, " ")
}

func overlayPopupArgs(ntmBin, session string, attentionCursor int64) []string {
	return []string{
		"display-popup",
		"-E",
		"-w", "95%",
		"-h", "95%",
		overlayPopupInnerCommand(ntmBin, session, attentionCursor),
	}
}

func resolveOverlaySession(session string) string {
	session = strings.TrimSpace(session)
	if session != "" {
		return session
	}
	return strings.TrimSpace(overlayCurrentSession())
}

func newOverlayErrorOutput(opts OverlayOptions, err error, code, hint string) OverlayOutput {
	return OverlayOutput{
		RobotResponse: NewErrorResponse(err, code, hint),
		Session:       strings.TrimSpace(opts.Session),
		Cursor:        opts.Cursor,
		NoWait:        opts.NoWait,
	}
}

func printOverlayOutput(output OverlayOutput) error {
	return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot overlay failed")
}

// PrintOverlay launches the dashboard overlay and returns JSON status.
func PrintOverlay(opts OverlayOptions) error {
	if opts.Cursor < 0 {
		return printOverlayOutput(newOverlayErrorOutput(
			opts,
			fmt.Errorf("overlay cursor must be >= 0"),
			ErrCodeInvalidFlag,
			"Use --overlay-cursor with a non-negative event cursor",
		))
	}
	if !overlayIsInstalled() {
		return printOverlayOutput(newOverlayErrorOutput(
			opts,
			fmt.Errorf("tmux not installed"),
			ErrCodeDependencyMissing,
			"Install tmux to use overlay popups",
		))
	}
	session := resolveOverlaySession(opts.Session)
	if session == "" {
		return printOverlayOutput(newOverlayErrorOutput(
			opts,
			fmt.Errorf("session is required"),
			ErrCodeInvalidFlag,
			"Pass --overlay-session=<session> or run --robot-overlay inside the target tmux session",
		))
	}
	if !overlayInTmux() {
		return printOverlayOutput(newOverlayErrorOutput(
			OverlayOptions{Session: session, Cursor: opts.Cursor, NoWait: opts.NoWait},
			fmt.Errorf("overlay requires an attached tmux client"),
			ErrCodeInternalError,
			"Run --robot-overlay from inside tmux so tmux can draw the popup",
		))
	}
	if !overlaySessionExists(session) {
		return printOverlayOutput(newOverlayErrorOutput(
			OverlayOptions{Session: session, Cursor: opts.Cursor, NoWait: opts.NoWait},
			fmt.Errorf("session %q not found", session),
			ErrCodeSessionNotFound,
			"Use 'ntm list' to see available sessions",
		))
	}

	ntmBin, err := overlayOSExecutable()
	if err != nil || strings.TrimSpace(ntmBin) == "" {
		ntmBin = "ntm"
	}

	cmd := overlayExecCommand(overlayBinaryPath(), overlayPopupArgs(ntmBin, session, opts.Cursor)...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	output := OverlayOutput{
		RobotResponse: NewRobotResponse(true),
		Session:       session,
		Cursor:        opts.Cursor,
		NoWait:        opts.NoWait,
	}

	if opts.NoWait {
		if err := cmd.Start(); err != nil {
			return printOverlayOutput(newOverlayErrorOutput(
				OverlayOptions{Session: session, Cursor: opts.Cursor, NoWait: opts.NoWait},
				err,
				ErrCodeInternalError,
				"Check that tmux popup support is available in this client",
			))
		}

		waitCh := overlayWaitCommand(cmd)

		select {
		case err := <-waitCh:
			if err != nil {
				return printOverlayOutput(newOverlayErrorOutput(
					OverlayOptions{Session: session, Cursor: opts.Cursor, NoWait: opts.NoWait},
					err,
					ErrCodeInternalError,
					"Check that tmux popup support is available in this client",
				))
			}
		case <-time.After(overlayLaunchProbeDelay):
		}

		output.Launched = true
		if cmd.Process != nil {
			output.PID = cmd.Process.Pid
		}
		return printOverlayOutput(output)
	}

	if err := cmd.Run(); err != nil {
		return printOverlayOutput(newOverlayErrorOutput(
			OverlayOptions{Session: session, Cursor: opts.Cursor, NoWait: opts.NoWait},
			err,
			ErrCodeInternalError,
			"Check that tmux popup support is available in this client",
		))
	}

	output.Launched = true
	output.Dismissed = true
	return printOverlayOutput(output)
}

// =============================================================================
// --robot-digest Command Implementation (br-6tzh9)
// =============================================================================

// DigestOptions configures the --robot-digest command.
type DigestOptions struct {
	// SinceCursor is the cursor to digest from. 0 = from beginning.
	SinceCursor int64

	// Session filters events to a specific session.
	Session string

	// Profile is the filter preset to use (operator, debug, minimal, alerts).
	// Explicit filters override profile defaults.
	Profile string

	// ActionRequiredLimit is the max action_required items to surface.
	ActionRequiredLimit int

	// InterestingLimit is the max interesting items to surface.
	InterestingLimit int

	// BackgroundLimit is the max background items to surface.
	BackgroundLimit int

	// IncludeTrace enables detailed decision tracing for debugging.
	IncludeTrace bool

	// Feed overrides the process-global attention feed when non-nil.
	Feed *AttentionFeed `json:"-"`

	// Store overrides the process-global projection store when ExplicitStore is true.
	Store         *state.Store `json:"-"`
	ExplicitStore bool         `json:"-"`

	// ResolveProject optionally resolves a validated live session's project
	// directory when the durable runtime inventory has not observed it yet.
	ResolveProject func() (string, error) `json:"-"`
}

// DigestResponse is the JSON response for --robot-digest.
// It wraps AttentionDigest with robot envelope and replay window metadata.
type DigestResponse struct {
	RobotResponse

	// CursorStart is the earliest cursor in this digest window.
	CursorStart int64 `json:"cursor_start"`

	// CursorEnd is the latest cursor included in this digest.
	// Use this as --since-cursor for the next --robot-events call.
	CursorEnd int64 `json:"cursor_end"`

	// PeriodStart is the RFC3339 timestamp of the earliest event.
	PeriodStart string `json:"period_start,omitempty"`

	// PeriodEnd is the RFC3339 timestamp of the latest event.
	PeriodEnd string `json:"period_end,omitempty"`

	// EventCount is the total raw events that were processed.
	EventCount int `json:"event_count"`

	// ByCategory breaks down event counts by category.
	ByCategory map[EventCategory]int `json:"by_category"`

	// ByActionability breaks down event counts by actionability level.
	ByActionability map[Actionability]int `json:"by_actionability"`

	// Buckets contains the surfaced digest items by urgency.
	Buckets AttentionDigestBuckets `json:"buckets"`

	// Suppressed summarizes how much feed noise was filtered out.
	Suppressed AttentionDigestSuppression `json:"suppressed"`

	// Summary is a human-readable summary of the digest.
	Summary string `json:"summary"`

	// PrioritizedQueue is a flattened, pre-ordered list of digest items for
	// operator loops. Items appear in actionability order (action_required
	// first, then interesting, then background) capped at 10 total.
	PrioritizedQueue []AttentionDigestItem `json:"prioritized_queue,omitempty"`

	// ActiveIncidents surfaces the currently open durable incidents.
	ActiveIncidents []SnapshotIncident `json:"active_incidents"`

	// Trace contains detailed decision logs when IncludeTrace is enabled.
	Trace []AttentionDigestDecision `json:"trace,omitempty"`

	// ReplayWindow describes the available cursor range for follow-up commands.
	ReplayWindow *SnapshotReplayWindowInfo `json:"replay_window,omitempty"`
}

func printDigestResponse(output DigestResponse) error {
	return encodeTerminalRobotOutput(&output, output.RobotResponse, "robot digest failed")
}

// PrintDigest outputs a token-efficient digest of what changed since a cursor.
// This is the default delta surface for operators that don't need raw event replay.
func PrintDigest(opts DigestOptions) error {
	feed := opts.Feed
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return printDigestResponse(DigestResponse{
			RobotResponse: NewErrorResponse(
				errors.New("attention feed not initialized"),
				"FEED_UNAVAILABLE",
				"The attention feed service is not running",
			),
			ByCategory:      map[EventCategory]int{},
			ByActionability: map[Actionability]int{},
			Buckets: AttentionDigestBuckets{
				ActionRequired: []AttentionDigestItem{},
				Interesting:    []AttentionDigestItem{},
				Background:     []AttentionDigestItem{},
			},
			ActiveIncidents: []SnapshotIncident{},
			Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
		})
	}

	// Build digest options from CLI options
	digestOpts := AttentionDigestOptions{
		Session:             opts.Session,
		ActionRequiredLimit: opts.ActionRequiredLimit,
		InterestingLimit:    opts.InterestingLimit,
		BackgroundLimit:     opts.BackgroundLimit,
		IncludeTrace:        opts.IncludeTrace,
	}
	digestOpts = applyProfileToDigestOptions(opts.Profile, digestOpts)

	// Apply defaults if not specified
	if digestOpts.ActionRequiredLimit <= 0 {
		digestOpts.ActionRequiredLimit = 5
	}
	if digestOpts.InterestingLimit <= 0 {
		digestOpts.InterestingLimit = 4
	}
	if digestOpts.BackgroundLimit <= 0 {
		digestOpts.BackgroundLimit = 3
	}

	// Build the digest
	digest, err := feed.Digest(opts.SinceCursor, digestOpts)
	if err != nil {
		var cursorErr *CursorExpiredError
		if errors.As(err, &cursorErr) {
			details := cursorErr.ToDetails()
			return printDigestResponse(DigestResponse{
				RobotResponse: NewErrorResponse(
					cursorErr,
					ErrCodeCursorExpired,
					details.ResyncCommand,
				),
				ByCategory:      map[EventCategory]int{},
				ByActionability: map[Actionability]int{},
				Buckets: AttentionDigestBuckets{
					ActionRequired: []AttentionDigestItem{},
					Interesting:    []AttentionDigestItem{},
					Background:     []AttentionDigestItem{},
				},
				ActiveIncidents: []SnapshotIncident{},
				Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
				ReplayWindow: &SnapshotReplayWindowInfo{
					Supported:       true,
					OldestCursor:    details.EarliestCursor,
					RetentionPeriod: details.RetentionPeriod,
					ResyncCommand:   details.ResyncCommand,
				},
			})
		}
		return printDigestResponse(DigestResponse{
			RobotResponse:   NewErrorResponse(err, ErrCodeInternalError, ""),
			ByCategory:      map[EventCategory]int{},
			ByActionability: map[Actionability]int{},
			Buckets: AttentionDigestBuckets{
				ActionRequired: []AttentionDigestItem{},
				Interesting:    []AttentionDigestItem{},
				Background:     []AttentionDigestItem{},
			},
			ActiveIncidents: []SnapshotIncident{},
			Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
		})
	}

	// Build replay window info
	stats := feed.Stats()
	replayWindow := &SnapshotReplayWindowInfo{
		Supported:       true,
		OldestCursor:    stats.OldestCursor,
		LatestCursor:    stats.NewestCursor,
		RetentionPeriod: stats.RetentionPeriod.String(),
		ResyncCommand:   "ntm --robot-snapshot",
	}
	activeIncidents, err := snapshotIncidentsFromStore(opts.Store)
	if err != nil {
		activeIncidents = []SnapshotIncident{}
	}

	return printDigestResponse(DigestResponse{
		RobotResponse: RobotResponse{
			Success:      true,
			Timestamp:    time.Now().UTC().Format(time.RFC3339),
			Version:      AttentionContractVersion,
			OutputFormat: "json",
		},
		CursorStart:      digest.CursorStart,
		CursorEnd:        digest.CursorEnd,
		PeriodStart:      digest.PeriodStart,
		PeriodEnd:        digest.PeriodEnd,
		EventCount:       digest.EventCount,
		ByCategory:       digest.ByCategory,
		ByActionability:  digest.ByActionability,
		Buckets:          digest.Buckets,
		Suppressed:       digest.Suppressed,
		Summary:          digest.Summary,
		PrioritizedQueue: digest.PrioritizedQueue,
		ActiveIncidents:  activeIncidents,
		Trace:            digest.Trace,
		ReplayWindow:     replayWindow,
	})
}

// GetDigest returns a token-efficient digest of what changed since a cursor.
// This returns the data struct directly for REST/API parity with CLI.
func GetDigest(opts DigestOptions) (*DigestResponse, error) {
	feed := opts.Feed
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return &DigestResponse{
			RobotResponse: NewErrorResponse(
				errors.New("attention feed not initialized"),
				"FEED_UNAVAILABLE",
				"The attention feed service is not running",
			),
			ByCategory:      map[EventCategory]int{},
			ByActionability: map[Actionability]int{},
			Buckets: AttentionDigestBuckets{
				ActionRequired: []AttentionDigestItem{},
				Interesting:    []AttentionDigestItem{},
				Background:     []AttentionDigestItem{},
			},
			ActiveIncidents: []SnapshotIncident{},
			Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
		}, nil
	}

	// Build digest options from CLI options
	digestOpts := AttentionDigestOptions{
		Session:             opts.Session,
		ActionRequiredLimit: opts.ActionRequiredLimit,
		InterestingLimit:    opts.InterestingLimit,
		BackgroundLimit:     opts.BackgroundLimit,
		IncludeTrace:        opts.IncludeTrace,
	}
	digestOpts = applyProfileToDigestOptions(opts.Profile, digestOpts)

	// Apply defaults if not specified
	if digestOpts.ActionRequiredLimit <= 0 {
		digestOpts.ActionRequiredLimit = 5
	}
	if digestOpts.InterestingLimit <= 0 {
		digestOpts.InterestingLimit = 4
	}
	if digestOpts.BackgroundLimit <= 0 {
		digestOpts.BackgroundLimit = 3
	}

	// Build the digest
	digest, err := feed.Digest(opts.SinceCursor, digestOpts)
	if err != nil {
		var cursorErr *CursorExpiredError
		if errors.As(err, &cursorErr) {
			details := cursorErr.ToDetails()
			return &DigestResponse{
				RobotResponse: NewErrorResponse(
					cursorErr,
					ErrCodeCursorExpired,
					details.ResyncCommand,
				),
				ByCategory:      map[EventCategory]int{},
				ByActionability: map[Actionability]int{},
				Buckets: AttentionDigestBuckets{
					ActionRequired: []AttentionDigestItem{},
					Interesting:    []AttentionDigestItem{},
					Background:     []AttentionDigestItem{},
				},
				ActiveIncidents: []SnapshotIncident{},
				Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
				ReplayWindow: &SnapshotReplayWindowInfo{
					Supported:       true,
					OldestCursor:    details.EarliestCursor,
					RetentionPeriod: details.RetentionPeriod,
					ResyncCommand:   details.ResyncCommand,
				},
			}, nil
		}
		return &DigestResponse{
			RobotResponse:   NewErrorResponse(err, ErrCodeInternalError, ""),
			ByCategory:      map[EventCategory]int{},
			ByActionability: map[Actionability]int{},
			Buckets: AttentionDigestBuckets{
				ActionRequired: []AttentionDigestItem{},
				Interesting:    []AttentionDigestItem{},
				Background:     []AttentionDigestItem{},
			},
			ActiveIncidents: []SnapshotIncident{},
			Suppressed:      AttentionDigestSuppression{ByReason: map[string]int{}},
		}, nil
	}

	// Build replay window info
	stats := feed.Stats()
	replayWindow := &SnapshotReplayWindowInfo{
		Supported:       true,
		OldestCursor:    stats.OldestCursor,
		LatestCursor:    stats.NewestCursor,
		RetentionPeriod: stats.RetentionPeriod.String(),
		ResyncCommand:   "ntm --robot-snapshot",
	}
	activeIncidents, err := snapshotIncidentsFromStore(opts.Store)
	if err != nil {
		activeIncidents = []SnapshotIncident{}
	}

	return &DigestResponse{
		RobotResponse: RobotResponse{
			Success:      true,
			Timestamp:    time.Now().UTC().Format(time.RFC3339),
			Version:      AttentionContractVersion,
			OutputFormat: "json",
		},
		CursorStart:      digest.CursorStart,
		CursorEnd:        digest.CursorEnd,
		PeriodStart:      digest.PeriodStart,
		PeriodEnd:        digest.PeriodEnd,
		EventCount:       digest.EventCount,
		ByCategory:       digest.ByCategory,
		ByActionability:  digest.ByActionability,
		Buckets:          digest.Buckets,
		Suppressed:       digest.Suppressed,
		Summary:          digest.Summary,
		PrioritizedQueue: digest.PrioritizedQueue,
		ActiveIncidents:  activeIncidents,
		Trace:            digest.Trace,
		ReplayWindow:     replayWindow,
	}, nil
}

// =============================================================================
// --robot-attention Command Implementation (br-t540i)
// =============================================================================

// AttentionOptions configures the --robot-attention command.
// This is the one obvious tending primitive: wait for attention, then digest.
type AttentionOptions struct {
	// SinceCursor is the cursor to wait/digest from. Required for tending loops.
	SinceCursor int64

	// Session filters attention to a specific session.
	Session string

	// MailTo limits mail events to one recipient in the verified project.
	// RefreshMail reads that inbox even when no resident publisher is running.
	MailTo      string
	RefreshMail AttentionMailRefresher `json:"-"`

	// Timeout defaults to five minutes. An explicitly set zero waits indefinitely.
	Timeout    time.Duration
	TimeoutSet bool

	// PollInterval is how often to check for attention (default: 1s).
	PollInterval time.Duration

	// Condition specifies which attention conditions to wait for.
	// Default: "attention" (any action_required or interesting event).
	// Options: attention, action_required, mail_pending, mail_ack_required,
	//          context_hot, reservation_conflict, file_conflict, session_changed, pane_changed
	Condition string

	// Profile is the filter preset to use (operator, debug, minimal, alerts).
	// Explicit filters override profile defaults.
	Profile string

	// ActionRequiredLimit is the max action_required items in the digest.
	ActionRequiredLimit int

	// InterestingLimit is the max interesting items in the digest.
	InterestingLimit int

	// BackgroundLimit is the max background items in the digest.
	BackgroundLimit int

	// IncludeTrace enables detailed decision tracing for debugging.
	IncludeTrace bool

	// Feed overrides the process-global attention feed when non-nil.
	Feed *AttentionFeed `json:"-"`

	// Store overrides the process-global projection store when ExplicitStore is true.
	Store         *state.Store `json:"-"`
	ExplicitStore bool         `json:"-"`

	// ResolveProject optionally resolves a validated live session's project
	// directory when the durable runtime inventory has not observed it yet.
	ResolveProject func() (string, error) `json:"-"`
}

// AttentionResponse is the JSON response for --robot-attention.
// It combines wake information with a digest for the tending loop pattern.
type AttentionResponse struct {
	RobotResponse

	// WakeReason describes why attention returned (condition met or timeout).
	WakeReason string `json:"wake_reason"`

	// MatchedCondition is the specific condition that triggered the wake.
	// Empty if woke due to timeout.
	MatchedCondition string `json:"matched_condition,omitempty"`

	// TriggerEvent is the event that caused the wake (if applicable).
	TriggerEvent *AttentionEvent `json:"trigger_event,omitempty"`

	// WaitedSeconds is how long the command waited before returning.
	WaitedSeconds float64 `json:"waited_seconds"`

	// Digest contains the token-efficient summary of what changed.
	Digest *AttentionDigest `json:"digest"`

	// CursorInfo provides cursor handoff for the next tending iteration.
	CursorInfo AttentionCursorInfo `json:"cursor_info"`

	// ReplayWindow describes the available cursor range for follow-up commands.
	ReplayWindow *SnapshotReplayWindowInfo `json:"replay_window,omitempty"`
}

// AttentionCursorInfo provides cursor handoff for tending loops.
type AttentionCursorInfo struct {
	// StartCursor is the cursor this attention call started from.
	StartCursor int64 `json:"start_cursor"`

	// EndCursor is the cursor at the time of wake/timeout.
	// Use this as --attention-cursor for the next --robot-attention call.
	EndCursor int64 `json:"end_cursor"`

	// OldestCursor is the oldest cursor still available in the feed.
	OldestCursor int64 `json:"oldest_cursor"`

	// NextCommand is a copy-paste ready command for the next iteration.
	NextCommand string `json:"next_command"`
}

func printAttentionResponse(output AttentionResponse, exitCode int) int {
	return printLegacyRobotOutput(&output, output.RobotResponse, exitCode, "robot attention failed")
}

// PrintAttention implements the --robot-attention command.
// This is the one obvious tending primitive: sleep until attention is needed,
// then wake with a compact digest. Returns exit code 0 on attention, 1 on timeout.
func PrintAttention(opts AttentionOptions) int {
	// Apply defaults
	if opts.Timeout < 0 {
		return printAttentionResponse(AttentionResponse{
			RobotResponse: NewErrorResponse(errors.New("attention timeout cannot be negative"), ErrCodeInvalidFlag, "Use --attention-timeout=0 for no deadline"),
			WakeReason:    "error",
			Digest:        &AttentionDigest{},
			CursorInfo:    AttentionCursorInfo{StartCursor: opts.SinceCursor},
		}, 1)
	}
	if opts.Timeout == 0 && !opts.TimeoutSet {
		opts.Timeout = 5 * time.Minute
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 1 * time.Second
	}
	if opts.Condition == "" {
		opts.Condition = WaitConditionAttention
	}
	if opts.ActionRequiredLimit <= 0 {
		opts.ActionRequiredLimit = 5
	}
	if opts.InterestingLimit <= 0 {
		opts.InterestingLimit = 3
	}
	if opts.BackgroundLimit <= 0 {
		opts.BackgroundLimit = 0
	}

	feed := opts.Feed
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return printAttentionResponse(AttentionResponse{
			RobotResponse: NewErrorResponse(
				errors.New("attention feed not initialized"),
				"FEED_UNAVAILABLE",
				"The attention feed service is not running",
			),
			WakeReason: "error",
			Digest:     &AttentionDigest{},
			CursorInfo: AttentionCursorInfo{StartCursor: opts.SinceCursor},
		}, 1)
	}

	startTime := time.Now()
	deadline := startTime.Add(opts.Timeout)
	refreshCtx := context.Background()
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		refreshCtx, cancel = context.WithDeadline(refreshCtx, deadline)
		defer cancel()
	}
	readFailure := func(err error) int {
		nextCommand := buildAttentionNextCommand(opts, opts.SinceCursor)
		code, reason := ErrCodeInternalError, "error"
		if opts.Timeout > 0 && !time.Now().Before(deadline) && errors.Is(err, context.DeadlineExceeded) {
			code, reason = ErrCodeTimeout, "timeout"
		}
		return printAttentionResponse(AttentionResponse{
			RobotResponse: NewErrorResponse(err, code, nextCommand),
			WakeReason:    reason,
			WaitedSeconds: time.Since(startTime).Seconds(),
			Digest:        &AttentionDigest{},
			CursorInfo: AttentionCursorInfo{
				StartCursor: opts.SinceCursor,
				EndCursor:   opts.SinceCursor,
				NextCommand: nextCommand,
			},
		}, 1)
	}
	attentionState := attentionWaitState{mailTo: strings.TrimSpace(opts.MailTo)}
	if opts.ResolveProject != nil && (attentionState.mailTo != "" || (strings.TrimSpace(opts.Session) != "" && attentionWaitNeedsProjectScope([]string{opts.Condition}))) {
		attentionState.resolveProject = opts.ResolveProject
	}
	mailRefreshed := false

	// Resolve start-from-now once. Reusing -1 for the final digest would
	// discard the events that arrived while this call was waiting.
	if opts.SinceCursor == -1 {
		// Existing unread messages establish the baseline; only mail arriving
		// after it should wake a start-from-now wait.
		if err := attentionState.refreshMail(refreshCtx, feed, opts.RefreshMail); err != nil {
			return readFailure(err)
		}
		mailRefreshed = true
		_, cursor, err := feed.Replay(-1, 1)
		if err != nil {
			return readFailure(err)
		}
		opts.SinceCursor = cursor
	}

	var wakeReason string
	var matchedCondition string
	var triggerEvent *AttentionEvent
	var finalCursor = opts.SinceCursor
	attentionCursor := opts.SinceCursor

	// Polling loop for attention conditions
	for {
		if opts.Timeout > 0 && !time.Now().Before(deadline) {
			wakeReason = "timeout"
			break
		}
		if !mailRefreshed {
			if err := attentionState.refreshMail(refreshCtx, feed, opts.RefreshMail); err != nil {
				return readFailure(err)
			}
		}
		mailRefreshed = false

		// Check for attention events since our cursor against the same feed we digest.
		result := checkAttentionConditionsWithFeedAndState(
			feed,
			[]string{opts.Condition},
			attentionCursor,
			opts.Session,
			opts.Profile,
			&attentionState,
		)
		if result != nil && result.CursorExpired != nil {
			cursorErr := result.CursorExpired
			details := cursorErr.ToDetails()
			return printAttentionResponse(AttentionResponse{
				RobotResponse: NewErrorResponse(
					cursorErr,
					ErrCodeCursorExpired,
					details.ResyncCommand,
				),
				WakeReason: "cursor_expired",
				Digest:     &AttentionDigest{},
				CursorInfo: AttentionCursorInfo{
					StartCursor:  opts.SinceCursor,
					EndCursor:    opts.SinceCursor,
					OldestCursor: details.EarliestCursor,
					NextCommand:  details.ResyncCommand,
				},
			}, 1)
		}

		if result != nil && result.ReplayError != nil {
			return readFailure(result.ReplayError)
		}

		if result != nil && result.Met {
			wakeReason = "attention"
			matchedCondition = result.Condition
			if result.TriggerEvent != nil {
				triggerEvent = result.TriggerEvent
			}
			finalCursor = result.NextCursor
			break
		}
		if result != nil && result.NextCursor > attentionCursor {
			// Attention replay is page-bounded. Continue from the last inspected
			// event so a matching event beyond the first page is not retried
			// forever until this command times out.
			attentionCursor = result.NextCursor
			finalCursor = attentionCursor
		}

		pause := opts.PollInterval
		if opts.Timeout > 0 {
			pause = min(pause, time.Until(deadline))
		}
		time.Sleep(pause)
	}

	waitedSeconds := time.Since(startTime).Seconds()

	// Build digest from the cursor window
	digestOpts := AttentionDigestOptions{
		Session:             opts.Session,
		ProjectDir:          attentionState.verifiedProjectDir,
		MailTo:              attentionState.mailTo,
		ActionRequiredLimit: opts.ActionRequiredLimit,
		InterestingLimit:    opts.InterestingLimit,
		BackgroundLimit:     opts.BackgroundLimit,
		BackgroundLimitSet:  true,
		IncludeTrace:        opts.IncludeTrace,
	}
	digestOpts = applyProfileToDigestOptions(opts.Profile, digestOpts)

	digest, err := digestAfterAttentionWait(feed, opts.SinceCursor, triggerEvent, digestOpts)
	if err != nil {
		var cursorErr *CursorExpiredError
		if errors.As(err, &cursorErr) {
			details := cursorErr.ToDetails()
			return printAttentionResponse(AttentionResponse{
				RobotResponse: NewErrorResponse(
					cursorErr,
					ErrCodeCursorExpired,
					details.ResyncCommand,
				),
				WakeReason: "cursor_expired",
				Digest:     &AttentionDigest{},
				CursorInfo: AttentionCursorInfo{
					StartCursor:  opts.SinceCursor,
					EndCursor:    opts.SinceCursor,
					OldestCursor: details.EarliestCursor,
					NextCommand:  details.ResyncCommand,
				},
			}, 1)
		}
		return readFailure(err)
	}

	// Build replay window info
	stats := feed.Stats()
	resyncCmd := "ntm --robot-snapshot"
	replayWindow := &SnapshotReplayWindowInfo{
		Supported:       true,
		OldestCursor:    stats.OldestCursor,
		LatestCursor:    stats.NewestCursor,
		EventCount:      stats.Count,
		RetentionPeriod: stats.RetentionPeriod.String(),
		ResyncCommand:   resyncCmd,
	}

	// Only inspected replay pages establish a continuation. A later Stats
	// read may include an external event absent from this digest.
	endCursor := max(digest.CursorEnd, finalCursor)

	cursorInfo := AttentionCursorInfo{
		StartCursor:  opts.SinceCursor,
		EndCursor:    endCursor,
		OldestCursor: stats.OldestCursor,
		NextCommand:  buildAttentionNextCommand(opts, endCursor),
	}

	response := NewRobotResponse(true)
	response.Version = AttentionContractVersion
	exitCode := 0
	if wakeReason == "timeout" {
		response = NewErrorResponse(
			fmt.Errorf("attention condition %q was not met within %s", opts.Condition, opts.Timeout),
			ErrCodeTimeout,
			cursorInfo.NextCommand,
		)
		response.Version = AttentionContractVersion
		exitCode = 1
	}

	return printAttentionResponse(AttentionResponse{
		RobotResponse:    response,
		WakeReason:       wakeReason,
		MatchedCondition: matchedCondition,
		TriggerEvent:     triggerEvent,
		WaitedSeconds:    waitedSeconds,
		Digest:           digest,
		CursorInfo:       cursorInfo,
		ReplayWindow:     replayWindow,
	}, exitCode)
}

// An armed wait can outlive its starting cursor even though it has kept up
// with every replay page. Preserve the observed match and digest as much of
// the original window as the feed can still replay.
func digestAfterAttentionWait(feed *AttentionFeed, since int64, trigger *AttentionEvent, opts AttentionDigestOptions) (*AttentionDigest, error) {
	digest, err := feed.Digest(since, opts)
	var expired *CursorExpiredError
	if trigger == nil || !errors.As(err, &expired) {
		return digest, err
	}
	if expired.EarliestCursor <= trigger.Cursor {
		digest, err = feed.Digest(expired.EarliestCursor-1, opts)
		if !errors.As(err, &expired) {
			return digest, err
		}
	}
	// Retention advanced past the match itself. The poll already observed
	// and scoped this event, including project-wide mail in a session wait.
	opts.Session = ""
	return BuildAttentionDigest([]AttentionEvent{*trigger}, trigger.Cursor-1, trigger.Cursor, opts), nil
}

// AttentionQueryOptions configures non-blocking cursor-based attention queries
// (such as GET /api/v1/robot/attention).
type AttentionQueryOptions struct {
	Cursor             int64
	Limit              int
	Session            string
	Profile            string
	CategoryFilter     []string
	ActionRequiredOnly bool
	// Feed overrides the package-global attention feed when non-nil so callers
	// (such as an isolated Server instance) read and report cursors from one feed.
	Feed *AttentionFeed
}

// GetAttention returns a non-blocking, cursor-replayable AttentionOutput sorted
// by severity (critical first) and timestamp.
func GetAttention(opts AttentionQueryOptions) (*AttentionOutput, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	} else if limit > 1000 {
		limit = 1000
	}

	resp := NewRobotResponse(true)
	resp.Version = AttentionContractVersion

	feed := opts.Feed
	if feed == nil {
		feed = GetAttentionFeed()
	}
	if feed == nil {
		return &AttentionOutput{
			RobotResponse: resp,
			Items:         make([]AttentionEvent, 0),
			Counts:        make(map[Severity]int),
			Profile:       strings.TrimSpace(opts.Profile),
			CursorInfo: &AttentionCursorInfo{
				StartCursor: opts.Cursor,
				EndCursor:   opts.Cursor,
				NextCommand: fmt.Sprintf("ntm --robot-attention --attention-cursor=%d", opts.Cursor),
			},
		}, nil
	}

	events, newestCursor, err := feed.Replay(opts.Cursor, limit+1)
	if err != nil {
		return nil, err
	}

	var actionabilityFilter []string
	if opts.ActionRequiredOnly {
		actionabilityFilter = []string{string(ActionabilityActionRequired)}
	} else if strings.TrimSpace(opts.Profile) == "" && len(opts.CategoryFilter) == 0 {
		actionabilityFilter = []string{
			string(ActionabilityActionRequired),
			string(ActionabilityInteresting),
		}
	}

	filtered, err := filterEventsForRobot(events, EventsOptions{
		Feed:                feed,
		SinceCursor:         opts.Cursor,
		Limit:               limit,
		Session:             strings.TrimSpace(opts.Session),
		Profile:             strings.TrimSpace(opts.Profile),
		CategoryFilter:      opts.CategoryFilter,
		ActionabilityFilter: actionabilityFilter,
	})
	if err != nil {
		return nil, err
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	endCursor := opts.Cursor
	switch {
	case len(filtered) > 0:
		for _, item := range filtered {
			if item.Cursor > endCursor {
				endCursor = item.Cursor
			}
		}
	case len(events) > 0:
		if last := events[len(events)-1].Cursor; last > endCursor {
			endCursor = last
		}
	case newestCursor > endCursor:
		endCursor = newestCursor
	}

	items := make([]AttentionEvent, len(filtered))
	copy(items, filtered)
	sort.SliceStable(items, func(i, j int) bool {
		ri := attentionSeverityRank(items[i].Severity)
		rj := attentionSeverityRank(items[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if items[i].Ts != items[j].Ts {
			return items[i].Ts < items[j].Ts
		}
		return items[i].Cursor < items[j].Cursor
	})

	counts := make(map[Severity]int)
	var suggested []NextAction
	seenActions := make(map[string]struct{})
	for _, item := range items {
		counts[item.Severity]++
		for _, act := range item.NextActions {
			key := act.Action + "\x00" + act.Args
			if _, exists := seenActions[key]; exists {
				continue
			}
			seenActions[key] = struct{}{}
			suggested = append(suggested, act)
		}
	}

	stats := feed.Stats()
	replayWindow := &SnapshotReplayWindowInfo{
		Supported:       true,
		OldestCursor:    stats.OldestCursor,
		LatestCursor:    stats.NewestCursor,
		EventCount:      stats.Count,
		RetentionPeriod: stats.RetentionPeriod.String(),
		ResyncCommand:   "ntm --robot-snapshot",
	}
	cursorInfo := &AttentionCursorInfo{
		StartCursor:  opts.Cursor,
		EndCursor:    endCursor,
		OldestCursor: stats.OldestCursor,
		NextCommand: buildAttentionNextCommand(AttentionOptions{
			Session: strings.TrimSpace(opts.Session),
			Profile: strings.TrimSpace(opts.Profile),
		}, endCursor),
	}

	return &AttentionOutput{
		RobotResponse:    resp,
		Items:            items,
		SuggestedActions: suggested,
		Counts:           counts,
		Profile:          strings.TrimSpace(opts.Profile),
		CursorInfo:       cursorInfo,
		ReplayWindow:     replayWindow,
	}, nil
}
