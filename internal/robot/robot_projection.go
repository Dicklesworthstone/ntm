package robot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/alerts"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/git"
	"github.com/Dicklesworthstone/ntm/internal/robot/adapters"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

const (
	normalizedProjectionStaleAfter   = 45 * time.Second
	normalizedProjectionEventSource  = "adapter.work_coordination"
	normalizedProjectionWorkStatus   = "open"
	normalizedProjectionInProgStatus = "in_progress"
)

// refreshQuotaAdapter builds the refresh's quota source: caut's quota reading
// when caut is installed, nil otherwise. A variable so the package's tests run
// the refresh without reaching a developer's real caut; the quota adapter's
// own test restores this production constructor.
var refreshQuotaAdapter = newQuotaProjectionAdapter

// projectionCensusReturnGrace is how long the refresh still waits, once the
// tmux census's budget has ended, for it to return what it has.
const projectionCensusReturnGrace = 250 * time.Millisecond

// projectionCollectionBudget is the share of the refresh's deadline its
// collections (each adapter, and the tmux census) may use. The rest, a
// quarter of what remains (between 250ms and 3s), is kept for persisting and
// publishing what they returned. Without a deadline the collections are
// bounded only by their own timeouts.
func projectionCollectionBudget(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	reserve := min(max(remaining/4, 250*time.Millisecond), 3*time.Second)
	if reserve >= remaining {
		return remaining / 2
	}
	return remaining - reserve
}

// RefreshNormalizedProjection collects normalized work/coordination state,
// persists the current runtime projection slice atomically, and publishes
// durable attention events derived from the normalized result.
func RefreshNormalizedProjection(ctx context.Context, store *state.Store, projectDir, sessionName string) error {
	if store == nil {
		return fmt.Errorf("refresh normalized projection: nil state store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	resolvedProjectDir, err := resolveNormalizedProjectDir(projectDir)
	if err != nil {
		return err
	}

	cfg, err := config.LoadMerged(resolvedProjectDir, config.DefaultPath())
	if err != nil {
		cfg = config.Default()
	}

	// Every collection gets a share of the refresh's deadline and the rest is
	// kept for persisting what they return, so one slow source (a cold caut
	// read, a busy tracker) costs its own sections, not the whole refresh.
	budget := projectionCollectionBudget(ctx)
	aggregator := adapters.NewSignalAggregator(0)
	aggregator.SetAdapterBudget(budget)
	aggregator.RegisterAdapter(adapters.NewWorkCoordinationAdapter(
		adapters.DefaultWorkCoordinationAdapterConfig(resolvedProjectDir),
	))
	// Active alerts are what the aggregator promotes to incidents. The store
	// supplies the evidence that judges agent_stuck_minutes.
	if alertCfg := AlertConfigWithStore(cfg, resolvedProjectDir, store); alertCfg.Enabled {
		aggregator.RegisterAdapter(adapters.NewAlertsAdapter(alertCfg))
	}
	if quota := refreshQuotaAdapter(resolvedProjectDir); quota != nil {
		aggregator.RegisterAdapter(quota)
	}

	// The work (bv/br) and tmux (capture, process) collections are
	// independent and each takes seconds on a busy host; run them together.
	type tmuxResult struct {
		snapshot *NormalizedSnapshot
		err      error
	}
	tmuxCtx, tmuxCancel := ctx, context.CancelFunc(func() {})
	if budget > 0 {
		tmuxCtx, tmuxCancel = context.WithTimeout(ctx, budget)
	}
	defer tmuxCancel()
	tmuxDone := make(chan tmuxResult, 1)
	go func() {
		snapshot, err := collectNormalizedTmuxProjectionContext(tmuxCtx, store, resolvedProjectDir, normalizedProjectionStaleAfter)
		tmuxDone <- tmuxResult{snapshot: snapshot, err: err}
	}()
	signals, err := aggregator.Collect(ctx)
	var census tmuxResult
	select {
	case census = <-tmuxDone:
	case <-tmuxCtx.Done():
		// Past its budget the census is a failed one (no inventory is
		// reconciled); a straggler's late result is dropped.
		grace := time.NewTimer(projectionCensusReturnGrace)
		select {
		case census = <-tmuxDone:
		case <-grace.C:
			census = tmuxResult{err: fmt.Errorf("no result within its collection budget: %w", tmuxCtx.Err())}
		}
		grace.Stop()
	}
	tmuxSnapshot, tmuxErr := census.snapshot, census.err
	if err != nil {
		return fmt.Errorf("collect normalized projection: %w", err)
	}
	if signals == nil {
		return nil
	}
	// Persist what finished even when the deadline has passed (store writes
	// take no context); only an explicit cancellation abandons the round.
	if err := ctx.Err(); errors.Is(err, context.Canceled) {
		return err
	}

	// Promotion counts an alert's occurrences across every process sharing
	// the store, not within this process's tracker: fold this generation
	// into the project's occurrence record, then promote from the restated
	// alerts. Only a generation this round accepted is folded. If the record
	// cannot be written, promotion keeps the tracker's counts.
	var occurrenceErr error
	if signals.Alerts != nil && signals.Alerts.Coverage != nil {
		if occurrenceErr = recordAlertOccurrences(store, resolvedProjectDir, signals.Alerts, time.Now().UTC()); occurrenceErr == nil {
			signals.Incidents = adapters.PromoteAlerts(signals.Alerts.Active)
		} else {
			occurrenceErr = fmt.Errorf("record alert occurrences: %w", occurrenceErr)
		}
	}

	if err := persistNormalizedProjection(store, signals, tmuxSnapshot, normalizedProjectionStaleAfter); err != nil {
		return errors.Join(err, occurrenceErr)
	}

	if err := publishNormalizedAttentionSignals(ctx, GetAttentionFeed(), store, resolvedProjectDir, signals); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// The work just collected is source-verified. Publish it as the project's
	// durable observation so the snapshot and status that follow read it back
	// (re-verified) instead of collecting again. RuntimeWork rows carry no
	// source identity and are never served as work (GH #283). Unavailable work
	// (no tracker here, br failing) is published as a marker and reported by
	// the readers; it is not a refresh failure.
	err = adapters.PublishDurableWork(ctx, store, adapters.DefaultWorkCoordinationAdapterConfig(resolvedProjectDir), signals.Work)
	if err != nil && !errors.Is(err, adapters.ErrWorkSnapshotUnavailable) {
		return fmt.Errorf("publish durable work: %w", err)
	}
	err = RefreshTrackerAttention(ctx, GetAttentionFeed(), resolvedProjectDir)
	if tmuxErr != nil {
		err = errors.Join(fmt.Errorf("collect tmux projection: %w", tmuxErr), err)
	}
	return errors.Join(err, occurrenceErr)
}

// RefreshTrackerAttention publishes changes from the complete canonical
// tracker, independently of assignment ownership or display-limited ready
// previews. The first valid observation establishes a quiet baseline. Changes
// and their baseline commit together, so short-lived CLI processes and
// resident monitors neither replay unchanged work nor lose a change on crash.
func RefreshTrackerAttention(ctx context.Context, feed *AttentionFeed, projectDir string) error {
	if ctx == nil {
		return errors.New("tracker attention requires a context")
	}
	if feed == nil {
		return errors.New("tracker attention requires an attention feed")
	}
	started := time.Now().UTC()
	identity, err := worksource.Capture(ctx, projectDir)
	if err != nil {
		return fmt.Errorf("capture tracker attention source: %w", err)
	}
	if !identity.Bound() {
		return nil // A project without a Beads export has no tracker to watch.
	}
	observation := &state.AttentionObservation{
		Scope:      "tracker:" + identity.ProjectDir,
		ProjectDir: identity.ProjectDir,
		SourcePath: identity.JSONLPath,
		Revision:   identity.JSONLSHA256,
		ObservedAt: started,
	}
	// Capture has already verified the current bytes. An unchanged revision
	// needs only a collection fence update, not Read's three additional reads,
	// lifecycle decoding, or baseline serialization on every monitor tick.
	if unchanged, err := feed.refreshObservation(ctx, observation); err != nil {
		return fmt.Errorf("refresh tracker attention observation: %w", err)
	} else if unchanged {
		return nil
	}
	snapshot, err := worksource.Read(ctx, identity.ProjectDir, worksource.Policy{Expected: &identity, IncludeLifecycle: true})
	if err != nil {
		return fmt.Errorf("read tracker attention source: %w", err)
	}
	rows, err := snapshot.LifecycleRecords()
	if err != nil {
		return err
	}
	baseline, err := trackerAttentionBaseline(rows)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(baseline)
	if err != nil {
		return fmt.Errorf("encode tracker attention baseline: %w", err)
	}
	observation.Payload = payload
	_, err = feed.PublishObservation(ctx, observation, func(previous []byte) ([]state.StoredAttentionEvent, error) {
		if len(previous) == 0 {
			return nil, nil
		}
		var old trackerAttentionSnapshot
		if err := json.Unmarshal(previous, &old); err != nil || old.Version != 1 || old.Issues == nil {
			return nil, errors.New("invalid durable tracker attention baseline")
		}
		events := trackerAttentionChanges(identity, rows, old, time.Now().UTC())
		stored := make([]state.StoredAttentionEvent, 0, len(events))
		for _, event := range events {
			stored = append(stored, attentionEventToStored(event, feed.config.RetentionPeriod))
		}
		return stored, nil
	})
	if err != nil {
		return fmt.Errorf("publish tracker attention: %w", err)
	}
	return nil
}

type trackerAttentionSnapshot struct {
	Version int                                   `json:"version"`
	Issues  map[string]trackerAttentionIssueState `json:"issues"`
}

type trackerAttentionIssueState struct {
	Status   string   `json:"status"`
	Comments []string `json:"comments,omitempty"`
}

func trackerAttentionBaseline(rows []worksource.LifecycleRecord) (trackerAttentionSnapshot, error) {
	baseline := trackerAttentionSnapshot{Version: 1, Issues: make(map[string]trackerAttentionIssueState, len(rows))}
	for _, row := range rows {
		item := trackerAttentionIssueState{Status: row.Status}
		for _, comment := range row.Comments {
			key, err := comment.Key()
			if err != nil {
				return baseline, err
			}
			item.Comments = append(item.Comments, key)
		}
		sort.Strings(item.Comments)
		baseline.Issues[row.ID] = item
	}
	return baseline, nil
}

func trackerAttentionChanges(identity worksource.Identity, rows []worksource.LifecycleRecord, previous trackerAttentionSnapshot, now time.Time) []AttentionEvent {
	var events []AttentionEvent
	for _, row := range rows {
		old, existed := previous.Issues[row.ID]
		if !existed || old.Status != row.Status {
			eventType, reason := EventTypeBeadUpdated, "TRACKER_STATUS_CHANGED"
			if row.Status == "closed" {
				eventType, reason = EventTypeBeadClosed, "TRACKER_BEAD_CLOSED"
			}
			details := trackerAttentionDetails(identity, row)
			details["previous_status"] = old.Status
			details["status"] = row.Status
			verb := fmt.Sprintf("status changed from %s to %s", old.Status, row.Status)
			if !existed {
				verb, reason = "observed with status "+row.Status, "TRACKER_BEAD_OBSERVED"
			}
			events = append(events, annotateAttentionSignal(AttentionEvent{
				Ts:            now.Format(time.RFC3339Nano),
				Category:      EventCategoryBead,
				Type:          eventType,
				Source:        "bead_tracker",
				Actionability: ActionabilityInteresting,
				Severity:      SeverityInfo,
				ReasonCode:    reason,
				Summary:       fmt.Sprintf("bead %s %s", row.ID, verb),
				Details:       details,
				NextActions:   attentionBeadActions(row.ID, "Inspect the tracker status and handoff"),
				DedupKey:      trackerAttentionKey(identity, row.ID, "status", row.Status, identity.JSONLSHA256),
			}))
		}
		seen := make(map[string]bool, len(old.Comments))
		for _, key := range old.Comments {
			seen[key] = true
		}
		for _, comment := range row.Comments {
			key, _ := comment.Key() // LifecycleRecords validated every key.
			if seen[key] {
				continue
			}
			text, disclosure := trackerAttentionText(comment.Text)
			author, authorDisclosure := trackerAttentionText(comment.Author)
			details := trackerAttentionDetails(identity, row)
			details["status"] = row.Status
			details["comment_id"] = strings.TrimPrefix(key, "id:")
			details["comment"] = text
			details["comment_disclosure"] = disclosure
			details["author"] = author
			details["author_disclosure"] = authorDisclosure
			details["created_at"] = comment.CreatedAt
			events = append(events, annotateAttentionSignal(AttentionEvent{
				Ts:            now.Format(time.RFC3339Nano),
				Category:      EventCategoryBead,
				Type:          EventTypeBeadCommentAdded,
				Source:        "bead_tracker",
				Actionability: ActionabilityInteresting,
				Severity:      SeverityInfo,
				ReasonCode:    "TRACKER_COMMENT_ADDED",
				Summary:       fmt.Sprintf("new comment on bead %s: %s", row.ID, text),
				Details:       details,
				NextActions:   attentionBeadActions(row.ID, "Read the new tracker comment"),
				DedupKey:      trackerAttentionKey(identity, row.ID, "comment", key),
			}))
		}
	}
	return events
}

func trackerAttentionDetails(identity worksource.Identity, row worksource.LifecycleRecord) map[string]any {
	title, disclosure := trackerAttentionText(row.Title)
	return map[string]any{
		"project_dir":      identity.ProjectDir,
		"source_path":      identity.JSONLPath,
		"source_revision":  identity.JSONLSHA256,
		"bead_id":          row.ID,
		"title":            title,
		"title_disclosure": disclosure,
		"updated_at":       row.UpdatedAt,
	}
}

func trackerAttentionText(raw string) (string, *adapters.DisclosureMetadata) {
	text, disclosure := adapters.NormalizeDisclosureText(raw)
	if disclosure != nil {
		// Redacted long text can still be returned in full by the shared
		// normalizer. Attention carries only its bounded safe preview; the
		// bead-show action supplies the full tracker context when requested.
		text = disclosure.Preview
	}
	return text, disclosure
}

func trackerAttentionKey(identity worksource.Identity, parts ...string) string {
	// Length-delimited JSON avoids collisions between paths/IDs containing the
	// separator used by older human-readable dedup keys.
	identityParts := append([]string{identity.ProjectDir, identity.JSONLPath}, parts...)
	raw, _ := json.Marshal(identityParts)
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("tracker:%x", digest)
}

func resolveNormalizedProjectDir(projectDir string) (string, error) {
	if path := strings.TrimSpace(projectDir); path != "" {
		if !filepath.IsAbs(path) {
			cwd, err := os.Getwd()
			if err != nil {
				return "", fmt.Errorf("resolve normalized projection directory: %w", err)
			}
			// Preserve symlink/.. semantics until canonical resolution.
			path = cwd + string(filepath.Separator) + path
		}
		return canonicalAttentionProject(path), nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve normalized projection directory: %w", err)
	}
	if root, err := git.FindProjectRoot(cwd); err == nil && strings.TrimSpace(root) != "" {
		return root, nil
	}
	return cwd, nil
}

func collectNormalizedTmuxProjection(store *state.Store, projectDir string, staleAfter time.Duration) (*NormalizedSnapshot, error) {
	return collectNormalizedTmuxProjectionContext(context.Background(), store, projectDir, staleAfter)
}

func collectNormalizedTmuxProjectionContext(ctx context.Context, store *state.Store, projectDir string, staleAfter time.Duration) (*NormalizedSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := config.LoadMerged(projectDir, config.DefaultPath())
	if err != nil {
		cfg = config.Default()
	}
	// ctx's deadline is the refresh's budget, not a verdict on tmux: tmux
	// calls see its end as a cancellation (alerts.DeadlineAsCancel), so the
	// captures in flight when it ends do not open tmux's circuit breaker for
	// the command the refresh runs for.
	tmuxCtx, stopTmux := alerts.DeadlineAsCancel(ctx)
	defer stopTmux()

	// Order inventories by when enumeration began. Pane enrichment can finish
	// much later, after another process has already observed a replacement.
	inventoryAt := time.Now().UTC()
	sessions, err := tmux.ListSessionsContext(tmuxCtx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	if len(sessions) == 0 {
		return &NormalizedSnapshot{
			Sessions:    []state.RuntimeSession{},
			Agents:      []state.RuntimeAgent{},
			CollectedAt: inventoryAt,
		}, nil
	}

	// Optimization: Get all panes across all sessions in one tmux call
	allPanes, err := tmux.GetAllPanesContext(tmuxCtx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("list panes: %w", err)
	}
	// A tmux session always contains a pane. A session created or removed
	// between the two listings makes this observation unsafe to reconcile.
	if len(allPanes) != len(sessions) {
		return nil, errors.New("session inventory changed while listing panes")
	}
	for _, session := range sessions {
		if len(allPanes[session.Name]) == 0 {
			return nil, fmt.Errorf("missing panes for session %q during inventory", session.Name)
		}
	}
	_, mailAgents, mailStats := fetchAgentMailDataContext(ctx, projectDir)
	roster := newProjectPaneRoster(projectDir, sessions, mailAgents)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	adapterConfig := DefaultTmuxAdapterConfig()
	if staleAfter > 0 {
		adapterConfig.SessionStaleness = staleAfter
		adapterConfig.AgentStaleness = staleAfter
	}
	adapter := NewTmuxAdapter(adapterConfig)

	agentsBySession := make(map[string][]Agent, len(sessions))
	outputTailsBySession := make(map[string]map[string]string, len(sessions))

	totalPaneCount := 0
	for _, panes := range allPanes {
		totalPaneCount += len(panes)
	}
	captureJobs := make([]normalizedTmuxCaptureJob, 0, totalPaneCount)
	for _, sess := range sessions {
		panes := allPanes[sess.Name]
		for _, pane := range panes {
			// Service panes are dropped from the agent projection below, so
			// capturing their scrollback would be pure waste (ntm#305).
			if pane.IsServicePane() {
				continue
			}
			captureJobs = append(captureJobs, normalizedTmuxCaptureJob{
				paneID:    pane.ID,
				modelName: modelNameForPane(pane, cfg),
			})
		}
	}
	allCapturedContent, err := captureNormalizedTmuxPanes(
		tmuxCtx,
		captureJobs,
		10,
		tmux.CaptureForStatusDetectionContext,
		tmux.CaptureForFullContextContext,
	)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}

	for i := range sessions {
		panes := allPanes[sessions[i].Name]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		paneTranscripts, err := resolvePaneTranscriptsContext(tmuxCtx, panes)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, err
		}
		// Ensure panes are associated with the session for the adapter
		sessions[i].Panes = append([]tmux.Pane(nil), panes...)

		agentMapping := roster.forSession(sessions[i].Name, panes)
		agents := make([]Agent, 0, len(panes))
		outputTails := make(map[string]string, len(panes))

		for _, pane := range panes {
			// Tagged service panes never enter the agent projection: they are
			// not agents, so counting them made a quiet service look like a
			// failed agent (ntm#305).
			if pane.IsServicePane() {
				continue
			}
			agent := Agent{
				Pane:     pane.ID,
				Window:   pane.WindowIndex,
				PaneIdx:  pane.Index,
				IsActive: pane.Active,
				Variant:  pane.Variant,
				PID:      pane.PID,
			}

			agent.Type = paneAgentType(pane)

			if mappedName, ok := agentMapping[pane.ID]; ok {
				agent.Name = mappedName
			}

			captured := allCapturedContent[pane.ID]
			content := captured.content
			agent.CaptureError = captured.captureErr
			modelName := paneLaunchModelContext(tmuxCtx, pane.ID)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if modelName == "" {
				modelName = detectModel(agent.Type, pane.Title)
			}
			// Context is enriched once below with attributed evidence, rather
			// than estimating it here and discarding it during normalization.
			enrichAgentStatus(store, &agent, sessions[i].Name, "", content)
			enrichAgentContext(&agent, modelName, content, paneTranscripts[pane.ID])
			if content != "" {
				outputTails[pane.ID] = content
			}

			agents = append(agents, agent)
		}

		agentsBySession[sessions[i].Name] = agents
		outputTailsBySession[sessions[i].Name] = outputTails
	}

	snapshot := adapter.NormalizeSnapshot(sessions, agentsBySession, outputTailsBySession)
	if snapshot == nil {
		snapshot = &NormalizedSnapshot{
			Sessions:    []state.RuntimeSession{},
			Agents:      []state.RuntimeAgent{},
			CollectedAt: inventoryAt,
		}
	}

	snapshot.CollectedAt = inventoryAt
	if staleAfter <= 0 {
		staleAfter = normalizedProjectionStaleAfter
	}
	expiresAt := inventoryAt.Add(staleAfter)

	for i := range snapshot.Sessions {
		snapshot.Sessions[i].CollectedAt = inventoryAt
		snapshot.Sessions[i].StaleAfter = expiresAt
	}
	for i := range snapshot.Agents {
		snapshot.Agents[i].CollectedAt = inventoryAt
		snapshot.Agents[i].StaleAfter = expiresAt
		if stats, ok := mailStats[snapshot.Agents[i].AgentMailName]; ok {
			snapshot.Agents[i].PendingMail = stats.Unread
		}
	}

	return snapshot, nil
}

type normalizedTmuxCaptureJob struct {
	paneID    string
	modelName string
}

type normalizedTmuxCaptureResult struct {
	paneID     string
	content    string
	captureErr string
}

type normalizedTmuxCaptureFunc func(context.Context, string) (string, error)

func captureNormalizedTmuxPanes(
	ctx context.Context,
	captureJobs []normalizedTmuxCaptureJob,
	workerLimit int,
	captureStatus normalizedTmuxCaptureFunc,
	captureFull normalizedTmuxCaptureFunc,
) (map[string]normalizedTmuxCaptureResult, error) {
	if ctx == nil {
		return nil, errors.New("normalized tmux capture context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if captureStatus == nil || captureFull == nil {
		return nil, errors.New("normalized tmux capture functions are required")
	}
	if len(captureJobs) == 0 {
		return map[string]normalizedTmuxCaptureResult{}, nil
	}
	if workerLimit <= 0 || workerLimit > len(captureJobs) {
		workerLimit = len(captureJobs)
	}

	jobs := make(chan normalizedTmuxCaptureJob, len(captureJobs))
	results := make(chan normalizedTmuxCaptureResult, len(captureJobs))
	for _, job := range captureJobs {
		select {
		case jobs <- job:
		case <-ctx.Done():
			close(jobs)
			return nil, ctx.Err()
		}
	}
	close(jobs)

	var workers sync.WaitGroup
	workers.Add(workerLimit)
	for range workerLimit {
		go func() {
			defer workers.Done()
			for job := range jobs {
				if ctx.Err() != nil {
					return
				}
				capture := captureStatus
				if job.modelName != "" {
					capture = captureFull
				}
				content, err := capture(ctx, job.paneID)
				captureErr := ""
				if err != nil {
					content = ""
					captureErr = err.Error()
				}
				select {
				case results <- normalizedTmuxCaptureResult{paneID: job.paneID, content: content, captureErr: captureErr}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	workers.Wait()
	close(results)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	captured := make(map[string]normalizedTmuxCaptureResult, len(results))
	for result := range results {
		captured[result.paneID] = result
	}
	return captured, nil
}

func persistNormalizedProjection(store *state.Store, signals *adapters.AggregatedSignals, tmuxSnapshot *NormalizedSnapshot, staleAfter time.Duration) error {
	if store == nil || signals == nil {
		return nil
	}

	collectedAt := signals.CollectedAt.UTC()
	if collectedAt.IsZero() {
		collectedAt = time.Now().UTC()
	}
	if staleAfter <= 0 {
		staleAfter = normalizedProjectionStaleAfter
	}
	expiresAt := collectedAt.Add(staleAfter)

	workRows := buildRuntimeWorkRows(signals.Work, collectedAt, expiresAt)
	coordinationRows := buildRuntimeCoordinationRows(signals.Coordination, collectedAt, expiresAt)
	handoffRow := buildRuntimeHandoffRow(signals.Coordination, collectedAt, expiresAt)
	quotaRows := buildRuntimeQuotaRows(signals.Quota, collectedAt, expiresAt)
	if keepFreshSourceHealth(store, signals.Health, staleAfter) {
		signals.DegradedFeatures = adapters.ComputeDegradedFeatures(signals.Health)
	}
	healthRows := buildSourceHealthRows(signals.Health, collectedAt)

	existingWork, err := store.ListFreshRuntimeWork("", 0)
	if err != nil {
		return fmt.Errorf("list runtime work: %w", err)
	}
	if err := persistNormalizedIncidents(store, signals); err != nil {
		return err
	}

	return store.Transaction(func(tx *state.Tx) error {
		for _, item := range existingWork {
			if _, ok := workRows[item.BeadID]; ok {
				continue
			}
			if err := tx.DeleteRuntimeWork(item.BeadID); err != nil {
				return err
			}
		}
		// Only a complete, unscoped inbox sweep can prove an absent agent has
		// no mail. Preserve unobserved rows on failed or bounded collections,
		// without renewing their original freshness deadline. Successfully
		// read inboxes still replace their own rows below, including zeros.
		if section := signals.Coordination; section != nil && section.MailComplete && !section.MailScopeRestricted {
			if project := canonicalAttentionProject(section.ProjectDir); project != "" {
				if err := tx.PruneRuntimeCoordination(project, sortedMapKeys(coordinationRows), collectedAt); err != nil {
					return err
				}
			}
		}
		if err := persistRuntimeInventory(tx, tmuxSnapshot, collectedAt, staleAfter); err != nil {
			return err
		}

		for _, key := range sortedMapKeys(workRows) {
			if err := tx.UpsertRuntimeWork(workRows[key]); err != nil {
				return err
			}
		}
		for _, key := range sortedMapKeys(coordinationRows) {
			if err := tx.UpsertRuntimeCoordination(coordinationRows[key]); err != nil {
				return err
			}
		}
		// Each observed account or health source owns only its row. A work-only
		// refresh has no evidence about an omitted provider or dependency.
		// Leave their original timestamps intact for freshness checks and GC.
		for _, key := range sortedMapKeys(quotaRows) {
			if err := tx.UpsertRuntimeQuota(quotaRows[key]); err != nil {
				return err
			}
		}
		for _, key := range sortedMapKeys(healthRows) {
			if err := tx.UpsertSourceHealth(healthRows[key]); err != nil {
				return err
			}
		}
		switch {
		case handoffRow != nil:
			if err := tx.UpsertRuntimeHandoff(handoffRow); err != nil {
				return err
			}
		case signals.Coordination != nil && signals.Coordination.HandoffRead:
			section := signals.Coordination
			return tx.DeleteRuntimeHandoffsForScope(canonicalAttentionProject(section.ProjectDir), section.HandoffSession, collectedAt)
		}
		return nil
	})
}

// A nil snapshot is a failed census. A complete empty one records its time
// and removes the old fleet, even when there are no surviving rows to timestamp.
func persistRuntimeInventory(tx *state.Tx, snapshot *NormalizedSnapshot, collectedAt time.Time, staleAfter time.Duration) error {
	if snapshot == nil {
		return nil
	}
	if !snapshot.CollectedAt.IsZero() {
		collectedAt = snapshot.CollectedAt.UTC()
	}
	current, err := tx.ClaimRuntimeInventory(collectedAt)
	if err != nil || !current {
		return err
	}
	expiresAt := collectedAt.Add(staleAfter)
	sessions := buildRuntimeSessionRows(snapshot, collectedAt, expiresAt)
	agents := buildRuntimeAgentRows(snapshot, collectedAt, expiresAt)
	if err := tx.PruneRuntimeInventory(sortedMapKeys(sessions), sortedMapKeys(agents), collectedAt); err != nil {
		return err
	}
	for _, name := range sortedMapKeys(sessions) {
		if err := tx.UpsertRuntimeSession(sessions[name]); err != nil {
			return err
		}
	}
	for _, id := range sortedMapKeys(agents) {
		if err := tx.UpsertRuntimeAgent(agents[id]); err != nil {
			return err
		}
	}
	return nil
}

func persistNormalizedIncidents(store *state.Store, signals *adapters.AggregatedSignals) error {
	if store == nil || signals == nil {
		return nil
	}

	var covering map[string]*state.Incident
	loadCovering := func() error {
		if covering != nil {
			return nil
		}
		var err error
		covering, err = unresolvedIncidentsByFingerprint(store)
		return err
	}
	included := make(map[string]bool)
	for i := range signals.Incidents {
		for _, id := range signals.Incidents[i].RelatedAlerts {
			included[strings.TrimSpace(id)] = true
		}
		draft := runtimeIncidentFromAdapter(signals.Incidents[i])
		if len(signals.Incidents[i].RelatedAlerts) > 0 {
			if err := loadCovering(); err != nil {
				return err
			}
			// The aggregator restates every qualifying alert on every refresh.
			// An unresolved incident with this fingerprint already covers it:
			// had its source alert been confirmed cleared, the incident would
			// have been resolved. The same ongoing alert is not a recurrence,
			// so it must not bump alert_count or re-announce the incident each
			// refresh, nor reopen one an operator muted. Only an escalation in
			// severity is news.
			if current := covering[draft.Fingerprint]; current != nil &&
				(current.Status == state.IncidentStatusMuted || incidentSeverityRank(draft.Severity) <= incidentSeverityRank(current.Severity)) {
				signals.Incidents[i] = adapterIncidentFromState(signals.Incidents[i], current)
				continue
			}
		}
		persisted, err := store.CreateOrUpdateIncident(draft)
		if err != nil {
			return fmt.Errorf("upsert incident %s: %w", robotFirstNonEmpty(signals.Incidents[i].ID, signals.Incidents[i].Title), err)
		}
		signals.Incidents[i] = adapterIncidentFromState(signals.Incidents[i], persisted)
	}
	// Whether an alert is promoted is this process's judgement, but whether
	// its incident is open is the store's. An unresolved incident stays in
	// this run's set for as long as its alert is active, also when this run's
	// rules did not restate it (a severity that dropped below critical, a
	// process with less history). Leaving it out would wipe it from the
	// shared incidents baseline, and the next run that does promote it
	// would announce the same ongoing incident again.
	if signals.Alerts != nil {
		for _, alert := range signals.Alerts.Active {
			id := strings.TrimSpace(alert.ID)
			if id == "" || included[id] {
				continue
			}
			if err := loadCovering(); err != nil {
				return err
			}
			base := adapters.IncidentForAlert(alert, "")
			if current := covering[normalizedIncidentFingerprint(base)]; current != nil {
				signals.Incidents = append(signals.Incidents, adapterIncidentFromState(base, current))
				included[id] = true
			}
		}
	}
	var open []state.Incident
	if signals.Alerts != nil && signals.Alerts.Coverage != nil {
		var err error
		if open, err = store.ListIncidents(false, 0); err != nil {
			return fmt.Errorf("list incidents for resolution: %w", err)
		}
	}
	active, resolved := alerts.GetGlobalTracker().GetAll()
	return store.ResolveIncidentsForClearedAlerts(confirmedAlertClears(signals, active, resolved, open))
}

// unresolvedIncidentsByFingerprint indexes every incident that is not
// resolved (open, investigating or muted) by fingerprint.
func unresolvedIncidentsByFingerprint(store *state.Store) (map[string]*state.Incident, error) {
	incidents, err := store.ListIncidents(true, 0)
	if err != nil {
		return nil, fmt.Errorf("list incidents for promotion: %w", err)
	}
	byFingerprint := make(map[string]*state.Incident, len(incidents))
	for i := range incidents {
		incident := &incidents[i]
		if incident.Status == state.IncidentStatusResolved || strings.TrimSpace(incident.Fingerprint) == "" {
			continue
		}
		if _, seen := byFingerprint[incident.Fingerprint]; !seen {
			byFingerprint[incident.Fingerprint] = incident
		}
	}
	return byFingerprint, nil
}

func incidentSeverityRank(severity state.Severity) int {
	switch severity {
	case state.SeverityCritical:
		return 4
	case state.SeverityError:
		return 3
	case state.SeverityWarning:
		return 2
	case state.SeverityInfo:
		return 1
	default:
		return 0
	}
}

func runtimeIncidentFromAdapter(item adapters.IncidentItem) *state.Incident {
	now := time.Now().UTC()
	startedAt := parseRobotTimestamp(item.CreatedAt)
	if startedAt == nil || startedAt.IsZero() {
		startedAt = &now
	}
	lastEventAt := parseRobotTimestamp(item.UpdatedAt)
	if lastEventAt == nil || lastEventAt.IsZero() {
		lastEventAt = startedAt
	}

	alertCount := item.AlertCount
	if alertCount <= 0 {
		alertCount = 1
	}

	return &state.Incident{
		ID:           strings.TrimSpace(item.ID),
		Title:        robotFirstNonEmpty(strings.TrimSpace(item.Title), strings.TrimSpace(item.Type)),
		Fingerprint:  normalizedIncidentFingerprint(item),
		Family:       robotFirstNonEmpty(strings.TrimSpace(item.Type), "incident"),
		Category:     robotFirstNonEmpty(strings.TrimSpace(item.Type), "incident"),
		Status:       normalizedIncidentStatus(item.Status),
		Severity:     normalizedIncidentStoreSeverity(item.Severity),
		SessionNames: jsonStringOrEmpty(sortedCompactStrings([]string{strings.TrimSpace(item.Session)})),
		AgentIDs:     jsonStringOrEmpty(sortedCompactStrings(item.Agents)),
		AlertCount:   alertCount,
		EventCount:   item.EventCount,
		StartedAt:    startedAt.UTC(),
		LastEventAt:  lastEventAt.UTC(),
		ResolvedAt:   parseRobotTimestamp(item.ResolvedAt),
		RootCause:    strings.TrimSpace(item.RootCause),
		Resolution:   strings.TrimSpace(item.Resolution),
		Notes:        strings.TrimSpace(item.Description),
	}
}

func adapterIncidentFromState(base adapters.IncidentItem, incident *state.Incident) adapters.IncidentItem {
	if incident == nil {
		return base
	}

	updated := base
	updated.ID = strings.TrimSpace(incident.ID)
	updated.Title = robotFirstNonEmpty(strings.TrimSpace(incident.Title), updated.Title)
	updated.Type = robotFirstNonEmpty(strings.TrimSpace(incident.Category), updated.Type)
	updated.Status = strings.TrimSpace(string(incident.Status))
	updated.Severity = strings.TrimSpace(string(incident.Severity))
	updated.AlertCount = incident.AlertCount
	updated.EventCount = incident.EventCount
	updated.CreatedAt = FormatTimestamp(incident.StartedAt)
	updated.UpdatedAt = FormatTimestamp(incident.LastEventAt)
	updated.ResolvedAt = FormatTimestampPtr(incident.ResolvedAt)
	if updated.Session == "" {
		sessions := decodeStringList(incident.SessionNames)
		if len(sessions) > 0 {
			updated.Session = sessions[0]
		}
	}
	if len(updated.Agents) == 0 {
		updated.Agents = decodeStringList(incident.AgentIDs)
	}
	return updated
}

func normalizedIncidentFingerprint(item adapters.IncidentItem) string {
	payload := map[string]any{
		"type":          strings.TrimSpace(item.Type),
		"title":         strings.TrimSpace(item.Title),
		"session":       strings.TrimSpace(item.Session),
		"panes":         sortedCompactStrings(item.Panes),
		"agents":        sortedCompactStrings(item.Agents),
		"related_beads": sortedCompactStrings(item.RelatedBeads),
	}
	// A promoted incident is the same incident for as long as its source alert
	// is. Its title is that alert's message, which carries live readings (free
	// GB, context percent, quiet minutes); fingerprinting it would open a new
	// incident whenever a reading moved. Alert IDs are deterministic over
	// type, session and pane, so they are the stable identity.
	if alertIDs := sortedUniqueCompactStrings(item.RelatedAlerts); len(alertIDs) > 0 {
		payload = map[string]any{
			"type":           strings.TrimSpace(item.Type),
			"related_alerts": alertIDs,
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// Fallback to deterministic hash from key fields when marshal fails
		fallback := fmt.Sprintf("%s:%s:%s", item.Type, item.Title, item.Session)
		sum := sha256.Sum256([]byte(fallback))
		return fmt.Sprintf("incident-%x", sum[:8])
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("incident-%x", sum[:8])
}

func normalizedIncidentStatus(raw string) state.IncidentStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(state.IncidentStatusResolved):
		return state.IncidentStatusResolved
	case string(state.IncidentStatusMuted):
		return state.IncidentStatusMuted
	case string(state.IncidentStatusInvestigating):
		return state.IncidentStatusInvestigating
	default:
		return state.IncidentStatusOpen
	}
}

func normalizedIncidentStoreSeverity(raw string) state.Severity {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "p0", string(SeverityCritical):
		return state.SeverityCritical
	case "p1", string(SeverityError):
		return state.SeverityError
	case "p2", string(SeverityWarning):
		return state.SeverityWarning
	case string(SeverityInfo):
		return state.SeverityInfo
	default:
		return state.SeverityWarning
	}
}

// confirmedAlertClears combines explicit recovery evidence with the tracker's
// event times. An active occurrence takes precedence over retained history.
//
// The tracker's resolved list only proves a clear to the process that saw the
// alert active, and a short-lived CLI process never has. So a generation's
// coverage is evidence too: an open incident promoted from a host-wide alert
// (read from the whole tmux server and judged by rules no project setting
// changes, alerts.HostWide) whose source this generation checked, and whose
// alert it did not re-detect, has cleared, whichever process promoted it.
// agent_stuck and context_warning are judged against a project's
// agent_stuck_minutes and context_warning_threshold, and disk and tracker
// alerts are read from a project's own filesystem and tracker, so another
// project's run proves nothing about them: a run whose settings never raise
// them would resolve an incident another project's settings still raise, and
// that project would promote and announce it again. Their clears come from
// the project's own occurrence record (RecentlyCleared).
func confirmedAlertClears(signals *adapters.AggregatedSignals, active, resolved []alerts.Alert, open []state.Incident) map[string]time.Time {
	cleared := make(map[string]time.Time)
	for _, alert := range resolved {
		if alert.ResolvedAt != nil && alert.ResolvedAt.After(cleared[alert.ID]) {
			cleared[alert.ID] = *alert.ResolvedAt
		}
	}
	if signals.Alerts != nil {
		for _, id := range signals.Alerts.RecentlyCleared {
			if signals.CollectedAt.After(cleared[id]) {
				cleared[id] = signals.CollectedAt
			}
		}
		if coverage := signals.Alerts.Coverage; coverage != nil {
			for _, incident := range open {
				id, ok := promotedAlertID(incident.Notes)
				alertType := alerts.AlertType(strings.TrimSpace(incident.Category))
				if !ok || !alerts.HostWide(alertType) {
					continue
				}
				session := ""
				if sessions := decodeStringList(incident.SessionNames); len(sessions) > 0 {
					session = sessions[0]
				}
				if coverage.Checked(alertType, session) && signals.CollectedAt.After(cleared[id]) {
					cleared[id] = signals.CollectedAt
				}
			}
		}
		for _, alert := range signals.Alerts.Active {
			delete(cleared, alert.ID)
		}
	}
	for _, alert := range active {
		delete(cleared, alert.ID)
	}
	for _, incident := range signals.Incidents {
		for _, id := range incident.RelatedAlerts {
			delete(cleared, id)
		}
	}
	return cleared
}

// promotedAlertPrefix starts the notes of every incident promoted from an
// alert ("Promoted from alert <id>: <reason>", adapters.PromoteToIncident),
// the same prefix state.ResolveIncidentsForClearedAlerts matches.
const promotedAlertPrefix = "Promoted from alert "

// promotedAlertID returns the alert an incident was promoted from.
func promotedAlertID(notes string) (string, bool) {
	rest, ok := strings.CutPrefix(notes, promotedAlertPrefix)
	if !ok {
		return "", false
	}
	id, _, ok := strings.Cut(rest, ": ")
	id = strings.TrimSpace(id)
	return id, ok && id != ""
}

// watermarkTypeAlertOccurrences persists, per project, the alerts that
// project's refreshes have seen, so that promotion counts an alert's
// occurrences and duration across every process sharing the store instead of
// within one process's tracker (a CLI process's starts empty every time). It
// follows the output_seq / mail_nudge precedent of documenting per-type
// column reuse instead of widening the schema. For rows of this type:
//
//	Scope        — the canonical project directory
//	BaselineHash — JSON object: alert ID -> alertOccurrence
//	LastTs       — when the row was last written; the compare-and-swap token
//	               that serializes concurrent refreshes
const watermarkTypeAlertOccurrences = "alert_occurrences"

// alertOccurrenceWriteAttempts bounds the read-fold-claim retries when other
// refreshes keep writing the same project's record.
const alertOccurrenceWriteAttempts = 5

// alertOccurrence is one alert's current occurrence: the alert as last
// reported, when the occurrence began, and how many generations have
// re-detected it.
type alertOccurrence struct {
	Alert     adapters.AlertItem `json:"alert"`
	FirstSeen time.Time          `json:"first_seen"`
	LastSeen  time.Time          `json:"last_seen"`
	Count     int                `json:"count"`
}

// recordAlertOccurrences reconciles one generation's alert section with the
// project's durable occurrence record. On success it restates the section's
// active alerts (Count, CreatedAt and DurationMs from the record, plus the
// recorded alerts whose source the generation could not check) and adds to
// RecentlyCleared the recorded alerts it confirmed gone. On error the section
// is unchanged. A nil store or an unresolvable project records nothing.
func recordAlertOccurrences(store *state.Store, projectDir string, section *adapters.AlertsSection, observedAt time.Time) error {
	project := canonicalAttentionProject(projectDir)
	if store == nil || project == "" || section == nil {
		return nil
	}
	observedAt = observedAt.UTC()
	for range alertOccurrenceWriteAttempts {
		record, err := store.GetWatermark(watermarkTypeAlertOccurrences, project)
		if err != nil {
			return err
		}
		previous := map[string]alertOccurrence{}
		var expected *time.Time
		if record != nil {
			expected = record.LastTs
			// An unreadable record restarts from this generation.
			if err := json.Unmarshal([]byte(record.BaselineHash), &previous); err != nil {
				previous = map[string]alertOccurrence{}
			}
		}
		next, active, cleared := foldAlertOccurrences(previous, section, observedAt)
		payload, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("encode alert occurrences: %w", err)
		}
		written := time.Now().UTC()
		if expected != nil && !written.After(*expected) {
			written = expected.Add(time.Microsecond)
		}
		claimed, err := store.ClaimWatermark(&state.OutputWatermark{
			WatermarkType: watermarkTypeAlertOccurrences,
			Scope:         project,
			LastTs:        &written,
			BaselineHash:  string(payload),
			CreatedAt:     written,
			UpdatedAt:     written,
		}, expected)
		if err != nil {
			return err
		}
		if claimed {
			section.Active = active
			section.RecentlyCleared = append(section.RecentlyCleared, cleared...)
			adapters.SortAndSummarizeAlerts(section)
			return nil
		}
	}
	return errors.New("the record kept changing under concurrent refreshes")
}

// foldAlertOccurrences folds one generation's alert section into the
// project's previous occurrences, the way the tracker folds a generation into
// its own state, but across processes. It returns the next record, the
// section's active alerts restated from it, and the recorded alerts this
// generation confirmed gone.
//
//   - An alert the generation re-detected (its source checked) counts one
//     more occurrence; a new one starts at the tracker's count. Its first
//     sighting is the earliest any process recorded.
//   - A recorded alert whose source this generation could not check is kept
//     and restored to the section, as a long-lived tracker would keep it.
//   - A recorded alert whose source was checked and that was not re-detected
//     has cleared: it is dropped and reported.
//   - Event alerts (rotation, compaction, robot-published) are raised and
//     cleared by their publishers; only a process that holds one reports it,
//     and its count is that process tracker's count of re-raises.
func foldAlertOccurrences(previous map[string]alertOccurrence, section *adapters.AlertsSection, at time.Time) (next map[string]alertOccurrence, active []adapters.AlertItem, cleared []string) {
	next = make(map[string]alertOccurrence, len(section.Active))
	active = make([]adapters.AlertItem, 0, len(section.Active))
	restate := func(item adapters.AlertItem, occurrence alertOccurrence) adapters.AlertItem {
		item.Count = occurrence.Count
		item.CreatedAt = adapters.FormatTimestamp(occurrence.FirstSeen)
		item.DurationMs = at.Sub(occurrence.FirstSeen).Milliseconds()
		return item
	}
	for _, item := range section.Active {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			active = append(active, item)
			continue
		}
		alertType := alerts.AlertType(strings.TrimSpace(item.Type))
		occurrence, seen := previous[id]
		first := at
		if created := parseRobotTimestamp(item.CreatedAt); created != nil && created.Before(first) {
			first = *created
		}
		if seen && !occurrence.FirstSeen.IsZero() && occurrence.FirstSeen.Before(first) {
			first = occurrence.FirstSeen
		}
		switch {
		case !seen || !alerts.Rechecks(alertType):
			occurrence.Count = max(item.Count, 1)
		case section.Coverage.Checked(alertType, item.Session):
			occurrence.Count++
		}
		occurrence.FirstSeen, occurrence.LastSeen = first, at
		item = restate(item, occurrence)
		occurrence.Alert = item
		next[id] = occurrence
		active = append(active, item)
	}
	for _, id := range sortedMapKeys(previous) {
		if _, kept := next[id]; kept {
			continue
		}
		occurrence := previous[id]
		alertType := alerts.AlertType(strings.TrimSpace(occurrence.Alert.Type))
		switch {
		case !alerts.Rechecks(alertType):
			// Absent from this process's tracker, which proves nothing.
		case section.Coverage.Checked(alertType, occurrence.Alert.Session):
			cleared = append(cleared, id)
		default:
			next[id] = occurrence
			active = append(active, restate(occurrence.Alert, occurrence))
		}
	}
	return next, active, cleared
}

func buildRuntimeSessionRows(snapshot *NormalizedSnapshot, collectedAt, staleAfter time.Time) map[string]*state.RuntimeSession {
	rows := make(map[string]*state.RuntimeSession)
	if snapshot == nil {
		return rows
	}

	for _, item := range snapshot.Sessions {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			continue
		}

		row := item
		row.Name = name
		row.Label = strings.TrimSpace(row.Label)
		row.ProjectPath = strings.TrimSpace(row.ProjectPath)
		row.HealthReason = strings.TrimSpace(row.HealthReason)
		row.CollectedAt = collectedAt
		row.StaleAfter = staleAfter
		rows[name] = &row
	}

	return rows
}

func buildRuntimeAgentRows(snapshot *NormalizedSnapshot, collectedAt, staleAfter time.Time) map[string]*state.RuntimeAgent {
	rows := make(map[string]*state.RuntimeAgent)
	if snapshot == nil {
		return rows
	}

	for _, item := range snapshot.Agents {
		sessionName := strings.TrimSpace(item.SessionName)
		pane := strings.TrimSpace(item.Pane)
		agentID := strings.TrimSpace(item.ID)
		if agentID == "" && sessionName != "" && pane != "" {
			agentID = fmt.Sprintf("%s:%s", sessionName, pane)
		}
		if agentID == "" || sessionName == "" || pane == "" {
			continue
		}

		row := item
		row.ID = agentID
		row.SessionName = sessionName
		row.Pane = pane
		row.AgentType = strings.TrimSpace(row.AgentType)
		row.Variant = strings.TrimSpace(row.Variant)
		row.TypeMethod = strings.TrimSpace(row.TypeMethod)
		row.StateReason = strings.TrimSpace(row.StateReason)
		row.PreviousState = strings.TrimSpace(row.PreviousState)
		row.CurrentBead = strings.TrimSpace(row.CurrentBead)
		row.AgentMailName = strings.TrimSpace(row.AgentMailName)
		row.HealthReason = strings.TrimSpace(row.HealthReason)
		row.CollectedAt = collectedAt
		row.StaleAfter = staleAfter
		rows[agentID] = &row
	}

	return rows
}

func buildRuntimeWorkRows(section *adapters.WorkSection, collectedAt, staleAfter time.Time) map[string]*state.RuntimeWork {
	return runtimeWorkRowsForID(section, collectedAt, staleAfter, "")
}

// An exact lookup walks the verified queues without allocating rows for every
// unrelated item in a full ready observation.
func runtimeWorkRowsForID(section *adapters.WorkSection, collectedAt, staleAfter time.Time, wanted string) map[string]*state.RuntimeWork {
	rows := make(map[string]*state.RuntimeWork)
	if section == nil {
		return rows
	}

	topRecommendationID := ""
	topRecommendationReason := ""
	if section.Triage != nil && section.Triage.TopRecommendation != nil {
		topRecommendationID = strings.TrimSpace(section.Triage.TopRecommendation.ID)
		topRecommendationReason = strings.Join(section.Triage.TopRecommendation.Reasons, "; ")
	}

	assign := func(item adapters.WorkItem, status string) {
		beadID := strings.TrimSpace(item.ID)
		if beadID == "" || (wanted != "" && beadID != wanted) {
			return
		}

		row := &state.RuntimeWork{
			BeadID:          beadID,
			Title:           robotFirstNonEmpty(item.Title, beadID),
			TitleDisclosure: jsonStringOrEmpty(item.TitleDisclosure),
			Status:          status,
			Priority:        item.Priority,
			BeadType:        strings.TrimSpace(item.Type),
			Assignee:        strings.TrimSpace(item.Assignee),
			BlockedByCount:  len(item.BlockedBy),
			UnblocksCount:   item.Unblocks,
			Labels:          jsonStringOrEmpty(item.Labels),
			CollectedAt:     collectedAt,
			StaleAfter:      staleAfter,
		}
		if item.Score != nil {
			score := *item.Score
			row.Score = &score
		}
		if item.Assignee != "" && item.UpdatedAt != "" {
			row.ClaimedAt = parseRobotTimestamp(item.UpdatedAt)
		}
		if beadID == topRecommendationID {
			row.ScoreReason = strings.TrimSpace(topRecommendationReason)
		}

		existing := rows[beadID]
		if existing != nil && runtimeWorkStatusPrecedence(existing.Status) > runtimeWorkStatusPrecedence(status) {
			return
		}
		rows[beadID] = row
	}

	for _, item := range section.Ready {
		assign(item, normalizedProjectionWorkStatus)
	}
	for _, item := range section.Blocked {
		assign(item, normalizedProjectionWorkStatus)
		// A blocked bead's blocker IDs come from triage, which may not list
		// it. It is still blocked: stored as an open row with no blockers, it
		// would read back as ready (GH #283 field case a).
		if row := rows[strings.TrimSpace(item.ID)]; row != nil && row.Status == normalizedProjectionWorkStatus && row.BlockedByCount == 0 {
			row.BlockedByCount = 1
		}
	}
	for _, item := range section.InProgress {
		assign(item, normalizedProjectionInProgStatus)
	}

	return rows
}

func buildRuntimeCoordinationRows(section *adapters.CoordinationSection, collectedAt, staleAfter time.Time) map[string]*state.RuntimeCoordination {
	rows := make(map[string]*state.RuntimeCoordination)
	if section == nil || section.Mail == nil {
		return rows
	}

	project := canonicalAttentionProject(section.ProjectDir)
	if project == "" {
		return rows
	}
	latestMessageAt := parseRobotTimestamp(section.Mail.LatestMessage)
	for agentName, stats := range section.Mail.ByAgent {
		trimmedName := strings.TrimSpace(agentName)
		if trimmedName == "" {
			continue
		}
		agentLatestMessageAt := parseRobotTimestamp(stats.LatestMessage)
		if agentLatestMessageAt == nil {
			agentLatestMessageAt = latestMessageAt
		}
		rows[trimmedName] = &state.RuntimeCoordination{
			ProjectDir:                   project,
			AgentName:                    trimmedName,
			SessionName:                  "",
			Pane:                         strings.TrimSpace(stats.Pane),
			UnreadCount:                  stats.Unread,
			UnreadLowerBound:             stats.UnreadLowerBound,
			PendingAckCount:              stats.Pending,
			UrgentCount:                  stats.Urgent,
			LastMessageSubject:           strings.TrimSpace(stats.LatestSubject),
			LastMessageSubjectDisclosure: jsonStringOrEmpty(stats.LatestSubjectDisclosure),
			LastMessagePreview:           strings.TrimSpace(stats.LatestPreview),
			LastMessagePreviewDisclosure: jsonStringOrEmpty(stats.LatestPreviewDisclosure),
			LastMessageAt:                agentLatestMessageAt,
			LastReceivedAt:               agentLatestMessageAt,
			CollectedAt:                  collectedAt,
			StaleAfter:                   staleAfter,
		}
	}

	return rows
}

func buildRuntimeHandoffRow(section *adapters.CoordinationSection, collectedAt, staleAfter time.Time) *state.RuntimeHandoff {
	if section == nil || section.Handoff == nil {
		return nil
	}
	handoff := section.Handoff
	if strings.TrimSpace(handoff.Session) == "" &&
		strings.TrimSpace(handoff.Goal) == "" &&
		strings.TrimSpace(handoff.Now) == "" &&
		strings.TrimSpace(handoff.Status) == "" {
		return nil
	}
	return &state.RuntimeHandoff{
		SessionName:        strings.TrimSpace(handoff.Session),
		WorkingDir:         canonicalAttentionProject(section.ProjectDir),
		Status:             strings.TrimSpace(handoff.Status),
		Goal:               strings.TrimSpace(handoff.Goal),
		GoalDisclosure:     jsonStringOrEmpty(handoff.GoalDisclosure),
		NowText:            strings.TrimSpace(handoff.Now),
		NowDisclosure:      jsonStringOrEmpty(handoff.NowDisclosure),
		UpdatedAt:          parseRobotTimestamp(handoff.UpdatedAt),
		ActiveBeads:        jsonStringOrEmpty(handoff.ActiveBeads),
		AgentMailThreads:   jsonStringOrEmpty(handoff.AgentMailThreads),
		Blockers:           jsonStringOrEmpty(handoff.Blockers),
		BlockerDisclosures: jsonStringOrEmpty(handoff.BlockerDisclosures),
		Files:              jsonStringOrEmpty(handoff.Files),
		CollectedAt:        collectedAt,
		StaleAfter:         staleAfter,
	}
}

func buildRuntimeQuotaRows(section *adapters.QuotaSection, collectedAt, staleAfter time.Time) map[string]*state.RuntimeQuota {
	rows := make(map[string]*state.RuntimeQuota)
	if section == nil || !section.Available {
		return rows
	}

	for _, account := range section.Accounts {
		provider := strings.TrimSpace(account.Provider)
		id := robotFirstNonEmpty(strings.TrimSpace(account.ID), provider)
		if provider == "" || id == "" {
			continue
		}

		usedPct, usedPctKnown, usedPctSource := quotaUsedPercent(account)
		// Only an account graded ok is healthy. A warning (a recorded
		// rate-limit cooldown, usage past 80%), an unreadable usage and an
		// ungraded account are not: the snapshot and --robot-inspect-quota
		// regrade from this row, and must never read any of them as ok.
		healthy := strings.EqualFold(strings.TrimSpace(account.Status), "ok") ||
			(strings.TrimSpace(account.Status) == "" && account.ReasonCode == adapters.ReasonQuotaOK)
		row := &state.RuntimeQuota{
			Provider:      provider,
			Account:       id,
			LimitHit:      strings.EqualFold(account.Status, "exceeded"),
			UsedPct:       usedPct,
			UsedPctKnown:  usedPctKnown,
			UsedPctSource: usedPctSource,
			ResetsAt:      parseRobotTimestamp(account.ResetAt),
			IsActive:      account.IsActive,
			Healthy:       healthy,
			HealthReason:  strings.TrimSpace(string(account.ReasonCode)),
			CollectedAt:   collectedAt,
			StaleAfter:    staleAfter,
		}
		rows[runtimeQuotaKey(provider, id)] = row
	}

	return rows
}

// keepFreshSourceHealth applies a timed-out collection's meaning to source
// health: the source was not refreshed this round, so whatever a previous
// round stored keeps its own freshness. A timed-out source whose stored row
// records a success still within staleAfter is reported from that row and
// marked Kept, so it is neither rewritten (which would renew its freshness)
// nor reported degraded; the health attention group, built from this section
// next, then sees the state already published instead of a "degraded" event
// that the next successful round reverses (caut is cold in CLI processes and
// warm in serve, so on a host running both the group alternated). Without
// such a row the timed-out reading stands, so a source that keeps timing out
// is still reported; a collection that failed rather than timed out is never
// kept. It reports whether it kept any source; the section's Degraded and
// AllFresh then follow the kept rows.
func keepFreshSourceHealth(store *state.Store, section *adapters.SourceHealthSection, staleAfter time.Duration) bool {
	if store == nil || section == nil {
		return false
	}
	kept := false
	for _, name := range sortedMapKeys(section.Sources) {
		if !section.Sources[name].TimedOut {
			continue
		}
		row, err := store.GetSourceHealth(strings.TrimSpace(name))
		if err != nil || row == nil || row.Status(staleAfter) != state.SourceStatusFresh {
			continue
		}
		info := statusSourceHealthFromRows([]state.SourceHealth{*row}).Sources[row.SourceName]
		info.Name = name
		info.Kept = true
		section.Sources[name] = info
		kept = true
	}
	if kept {
		section.Degraded = section.Degraded[:0]
		for _, name := range sortedMapKeys(section.Sources) {
			if section.Sources[name].Degraded {
				section.Degraded = append(section.Degraded, name)
			}
		}
		section.AllFresh = len(section.Degraded) == 0
	}
	return kept
}

func buildSourceHealthRows(section *adapters.SourceHealthSection, collectedAt time.Time) map[string]*state.SourceHealth {
	rows := make(map[string]*state.SourceHealth)
	if section == nil {
		return rows
	}

	for sourceName, info := range section.Sources {
		trimmedSource := strings.TrimSpace(sourceName)
		if trimmedSource == "" || info.Kept {
			// A kept source's stored row keeps its own freshness.
			continue
		}

		healthy := info.Available && info.Fresh && !info.Degraded
		row := &state.SourceHealth{
			SourceName:          trimmedSource,
			Available:           info.Available,
			Healthy:             healthy,
			Reason:              strings.TrimSpace(robotFirstNonEmpty(info.DegradedReason, string(info.ReasonCode))),
			LastSuccessAt:       parseRobotTimestamp(info.UpdatedAt),
			LastFailureAt:       parseRobotTimestamp(info.DegradedSince),
			LastCheckAt:         collectedAt,
			ConsecutiveFailures: 0,
			LastError:           strings.TrimSpace(info.LastError),
			LastErrorCode:       strings.TrimSpace(string(info.ReasonCode)),
		}
		if !healthy {
			row.ConsecutiveFailures = 1
		}
		if healthy && row.Reason == string(adapters.ReasonHealthOK) {
			row.Reason = ""
		}
		rows[trimmedSource] = row
	}

	return rows
}

func publishNormalizedAttentionSignals(ctx context.Context, feed *AttentionFeed, store *state.Store, projectDir string, signals *adapters.AggregatedSignals) error {
	if feed == nil || signals == nil {
		return nil
	}
	project := canonicalAttentionProject(projectDir)
	if project == "" {
		return fmt.Errorf("publish normalized attention: absolute project directory required")
	}
	observedAt := signals.CollectedAt.UTC()
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	// These are current source observations, not recurring notifications. A
	// durable baseline makes unchanged refreshes quiet across process restarts,
	// cooldown expiry and journal GC. Missing/unavailable sections must not clear
	// their previous baseline and manufacture a change when the source recovers.
	type observationGroup struct {
		name      string
		recipient string
		known     bool
		events    []AttentionEvent
	}
	groups := []observationGroup{
		{name: "work", known: signals.Work != nil && signals.Work.Available && signals.Work.Triage != nil},
		{name: "coordination", known: signals.Coordination != nil && signals.Coordination.Available},
		{name: "health", known: signals.Health != nil, events: normalizedSourceHealthEvents(observedAt, "", signals.Health)},
		// Incidents are known only from a round whose alert generation
		// completed: without one, an empty set is no evidence that the open
		// incidents ended, and publishing it would re-announce them all once
		// alerts are read again.
		{name: "incidents", known: signals.Incidents != nil && signals.Alerts != nil && signals.Alerts.Coverage != nil, events: normalizedIncidentEvents(observedAt, "", signals.Incidents)},
		{name: "mail", known: signals.Coordination != nil && signals.Coordination.MailComplete},
		{name: "reservations", known: signals.Coordination != nil && signals.Coordination.ReservationsComplete},
	}
	if event := normalizedTopRecommendationEvent(observedAt, "", signals.Work); event != nil {
		groups[0].events = []AttentionEvent{*event}
	}
	for _, event := range normalizedCoordinationProblemEvents(observedAt, "", signals.Coordination) {
		switch {
		case event.Category == EventCategoryMail:
			if event.ReasonCode == string(adapters.ReasonCoordinationUrgentMail) || event.ReasonCode == string(adapters.ReasonCoordinationPendingAck) {
				continue
			}
			// Backlog retains its aggregate threshold and collection authority.
			groups[4].events = append(groups[4].events, event)
		case event.ReasonCode == string(adapters.ReasonCoordinationReservationConflict):
			groups[5].events = append(groups[5].events, event)
		default:
			groups[1].events = append(groups[1].events, event)
		}
	}
	if signals.Coordination != nil && signals.Coordination.Mail != nil {
		// Each map entry represents a successfully read inbox, including an
		// explicit empty result. A bounded or partial sweep may update those
		// recipients, but cannot clear or renotify an omitted recipient merely
		// because the active roster changed. Do not synthesize project totals
		// by adding unseen recipients' older observations to this collection.
		for _, name := range sortedMapKeys(signals.Coordination.Mail.ByAgent) {
			recipient := strings.TrimSpace(name)
			if recipient == "" {
				continue
			}
			groups = append(groups, observationGroup{
				name: "mail", recipient: recipient, known: true,
				events: normalizedRecipientMailEvents(observedAt, recipient, signals.Coordination.Mail.ByAgent[name]),
			})
		}
	}
	for _, group := range groups {
		if !group.known {
			continue
		}
		fingerprints := make(map[string]string, len(group.events))
		for i := range group.events {
			event := &group.events[i]
			if event.Details == nil {
				event.Details = make(map[string]any)
			}
			event.Details["project_dir"] = project
			// JSON encoding keeps separators in project paths and source keys
			// unambiguous, and also isolates operator ack/snooze state.
			key, _ := json.Marshal([]string{"projection", project, event.Session, event.DedupKey})
			event.DedupKey = string(key)
			event.NextActions = sanitizeNextActions(event.NextActions)
			fingerprints[event.DedupKey] = normalizedObservationFingerprint(*event)
		}
		payload, err := json.Marshal(fingerprints)
		if err != nil {
			return fmt.Errorf("encode normalized attention observation: %w", err)
		}
		revision := sha256.Sum256(payload)
		scopeParts := []string{"projection", project, group.name}
		if group.recipient != "" {
			scopeParts = append(scopeParts, group.recipient)
		}
		scope, _ := json.Marshal(scopeParts)
		appended, err := feed.PublishObservation(ctx, &state.AttentionObservation{
			Scope: string(scope), ProjectDir: project, Revision: fmt.Sprintf("%x", revision),
			ObservedAt: observedAt, Payload: payload,
		}, func(previous []byte) ([]state.StoredAttentionEvent, error) {
			baseline := make(map[string]string)
			if len(previous) > 0 {
				if err := json.Unmarshal(previous, &baseline); err != nil {
					return nil, fmt.Errorf("decode normalized attention baseline: %w", err)
				}
			}
			var changed []state.StoredAttentionEvent
			for _, event := range group.events {
				if baseline[event.DedupKey] != fingerprints[event.DedupKey] {
					changed = append(changed, attentionEventToStored(event, feed.config.RetentionPeriod))
				}
			}
			return changed, nil
		})
		if err != nil {
			return fmt.Errorf("publish normalized %s attention: %w", group.name, err)
		}
		for _, event := range appended {
			linkIncidentAttentionEvent(store, event)
		}
	}
	return nil
}

// Urgent mail and pending acknowledgements have recipient-local authority.
// Their identity and counts must not depend on which other inboxes were read.
func normalizedRecipientMailEvents(ts time.Time, recipient string, stats adapters.AgentMailStats) []AttentionEvent {
	var problems []adapters.CoordinationProblem
	if stats.Urgent > 0 {
		problems = append(problems, adapters.CoordinationProblem{
			Kind: "urgent_mail", Severity: string(adapters.SeverityError),
			Summary: fmt.Sprintf("%s has %d urgent unread message(s)", recipient, stats.Urgent), Agents: []string{recipient},
		})
	}
	if stats.Pending > 0 {
		problems = append(problems, adapters.CoordinationProblem{
			Kind: "pending_ack", Severity: string(adapters.SeverityWarning),
			Summary: fmt.Sprintf("%s has %d message(s) awaiting acknowledgement", recipient, stats.Pending), Agents: []string{recipient},
		})
	}
	events := normalizedCoordinationProblemEvents(ts, "", &adapters.CoordinationSection{Problems: problems})
	for i := range events {
		var messageIDs []string
		switch events[i].ReasonCode {
		case string(adapters.ReasonCoordinationUrgentMail):
			messageIDs = stats.UrgentMessageIDs
		case string(adapters.ReasonCoordinationPendingAck):
			messageIDs = stats.PendingMessageIDs
		}
		if messageIDs = sortedUniqueCompactStrings(messageIDs); len(messageIDs) > 0 {
			// Membership is material even when counts stay unchanged. Keep
			// decimal strings intact through generic JSON event details.
			events[i].Details["message_ids"] = messageIDs
		}
	}
	return events
}

func normalizedObservationFingerprint(event AttentionEvent) string {
	event.Details = cloneAnyMap(event.Details)
	// Collection age/timestamps and our own incident journal links change on
	// every refresh without changing the underlying source state.
	for _, key := range []string{"updated_at", "age_ms", "degraded_since"} {
		delete(event.Details, key)
	}
	if event.Category == EventCategoryIncident {
		delete(event.Details, "event_count")
	}
	return attentionEventFingerprint(event)
}

func linkIncidentAttentionEvent(store *state.Store, event AttentionEvent) {
	if store == nil || event.Category != EventCategoryIncident || event.Cursor <= 0 {
		return
	}
	incidentID := attentionStringDetail(event.Details, "incident_id")
	if incidentID == "" {
		return
	}
	_ = store.LinkEventToIncident(incidentID, event.Cursor)
}

func normalizedIncidentEvents(ts time.Time, session string, incidents []adapters.IncidentItem) []AttentionEvent {
	if len(incidents) == 0 {
		return nil
	}

	events := make([]AttentionEvent, 0, len(incidents))
	for _, incident := range incidents {
		event, ok := normalizedIncidentEvent(ts, session, incident)
		if !ok {
			continue
		}
		events = append(events, event)
	}
	return events
}

func normalizedIncidentEvent(ts time.Time, session string, incident adapters.IncidentItem) (AttentionEvent, bool) {
	incidentID := strings.TrimSpace(incident.ID)
	if incidentID == "" {
		return AttentionEvent{}, false
	}

	eventType := normalizedIncidentEventType(incident)
	severity := normalizedIncidentEventSeverity(incident.Severity)
	actionability := normalizedIncidentActionability(eventType, severity)
	summaryVerb := "incident promoted"
	switch eventType {
	case EventTypeIncidentOpened:
		summaryVerb = "incident opened"
	case EventTypeIncidentRecurred:
		summaryVerb = "incident recurred"
	case EventTypeIncidentResolved:
		summaryVerb = "incident resolved"
	case EventTypeIncidentMuted:
		summaryVerb = "incident muted"
	}

	details := map[string]any{
		"incident_id": incidentID,
		"type":        strings.TrimSpace(incident.Type),
		"status":      strings.TrimSpace(incident.Status),
		"alert_count": incident.AlertCount,
		"event_count": incident.EventCount,
	}
	if detectedBy := strings.TrimSpace(incident.DetectedBy); detectedBy != "" {
		details["detected_by"] = detectedBy
	}
	if len(incident.Panes) > 0 {
		details["panes"] = append([]string(nil), incident.Panes...)
	}
	if len(incident.Agents) > 0 {
		details["agents"] = append([]string(nil), incident.Agents...)
	}
	if len(incident.RelatedAlerts) > 0 {
		details["related_alerts"] = append([]string(nil), incident.RelatedAlerts...)
	}
	if len(incident.RelatedBeads) > 0 {
		details["related_beads"] = append([]string(nil), incident.RelatedBeads...)
		details["bead_id"] = incident.RelatedBeads[0]
	}

	nextActions := []NextAction{
		{
			Action: "robot-snapshot",
			Args:   "--robot-snapshot",
			Reason: "Inspect the current active incidents and related runtime state",
		},
	}
	if len(incident.RelatedBeads) > 0 {
		nextActions = append(nextActions, attentionBeadActions(incident.RelatedBeads[0], "Inspect the related bead")...)
	}

	event := annotateAttentionSignal(AttentionEvent{
		Ts:            ts.Format(time.RFC3339Nano),
		Session:       robotFirstNonEmpty(strings.TrimSpace(incident.Session), session),
		Category:      EventCategoryIncident,
		Type:          eventType,
		Source:        normalizedProjectionEventSource,
		Actionability: actionability,
		Severity:      severity,
		ReasonCode:    normalizedIncidentReasonCode(eventType),
		Summary:       attentionSummary(robotFirstNonEmpty(strings.TrimSpace(incident.Session), session), "", fmt.Sprintf("%s: %s", summaryVerb, robotFirstNonEmpty(strings.TrimSpace(incident.Title), incidentID))),
		Details:       details,
		NextActions:   nextActions,
		DedupKey:      normalizedDedupKey("incident", incidentID, strings.ToLower(strings.TrimSpace(incident.Status)), string(eventType)),
	})
	return event, true
}

func normalizedIncidentEventType(incident adapters.IncidentItem) EventType {
	switch strings.ToLower(strings.TrimSpace(incident.Status)) {
	case string(state.IncidentStatusResolved):
		return EventTypeIncidentResolved
	case string(state.IncidentStatusMuted):
		return EventTypeIncidentMuted
	}
	if incident.AlertCount > 1 {
		return EventTypeIncidentRecurred
	}
	if strings.EqualFold(strings.TrimSpace(incident.DetectedBy), "alert_promotion") {
		return EventTypeIncidentPromoted
	}
	return EventTypeIncidentOpened
}

func normalizedIncidentEventSeverity(raw string) Severity {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "p0", string(SeverityCritical):
		return SeverityCritical
	case "p1", string(SeverityError):
		return SeverityError
	case "p2", string(SeverityWarning):
		return SeverityWarning
	default:
		return SeverityInfo
	}
}

func normalizedIncidentActionability(eventType EventType, severity Severity) Actionability {
	switch eventType {
	case EventTypeIncidentResolved, EventTypeIncidentMuted:
		return ActionabilityBackground
	}
	if attentionSeverityRank(severity) >= attentionSeverityRank(SeverityError) {
		return ActionabilityActionRequired
	}
	return ActionabilityInteresting
}

func normalizedIncidentReasonCode(eventType EventType) string {
	switch eventType {
	case EventTypeIncidentOpened:
		return "incident:opened"
	case EventTypeIncidentRecurred:
		return "incident:recurred"
	case EventTypeIncidentResolved:
		return "incident:resolved"
	case EventTypeIncidentMuted:
		return "incident:muted"
	default:
		return "incident:promoted"
	}
}

func normalizedTopRecommendationEvent(ts time.Time, session string, section *adapters.WorkSection) *AttentionEvent {
	if section == nil || section.Triage == nil || section.Triage.TopRecommendation == nil {
		return nil
	}
	rec := section.Triage.TopRecommendation
	beadID := strings.TrimSpace(rec.ID)
	if beadID == "" {
		return nil
	}

	details := map[string]any{
		"bead_id":  beadID,
		"title":    strings.TrimSpace(rec.Title),
		"priority": rec.Priority,
		"score":    rec.Score,
		"unblocks": rec.Unblocks,
		"source":   "top_recommendation",
	}
	if len(rec.Reasons) > 0 {
		details["reasons"] = append([]string(nil), rec.Reasons...)
	}

	event := AttentionEvent{
		Ts:            ts.Format(time.RFC3339Nano),
		Session:       session,
		Category:      EventCategoryBead,
		Type:          EventTypeBeadUpdated,
		Source:        normalizedProjectionEventSource,
		Actionability: ActionabilityInteresting,
		Severity:      SeverityInfo,
		ReasonCode:    string(adapters.ReasonWorkReadyTopRecommendation),
		Summary:       attentionSummary(session, "", fmt.Sprintf("top ready bead %s: %s", beadID, robotFirstNonEmpty(rec.Title, beadID))),
		Details:       details,
		NextActions:   attentionBeadActions(beadID, "Inspect the top ready bead"),
		DedupKey:      normalizedDedupKey("work", "top_recommendation", beadID),
	}

	annotated := annotateAttentionSignal(event)
	return &annotated
}

func normalizedSourceHealthEvents(ts time.Time, session string, section *adapters.SourceHealthSection) []AttentionEvent {
	if section == nil || len(section.Sources) == 0 {
		return nil
	}

	events := make([]AttentionEvent, 0, len(section.Sources))
	for _, sourceName := range sortedMapKeys(section.Sources) {
		info := section.Sources[sourceName]
		reasonCode := info.ReasonCode
		severity := Severity(adapters.ReasonToSeverity(reasonCode))
		actionability := Actionability(adapters.SeverityToActionability(adapters.ReasonToSeverity(reasonCode), false))
		summary := fmt.Sprintf("source %s healthy", sourceName)
		if info.Degraded || !info.Available || !info.Fresh {
			summary = fmt.Sprintf("source %s degraded", sourceName)
			if reason := strings.TrimSpace(info.DegradedReason); reason != "" {
				summary = fmt.Sprintf("source %s degraded: %s", sourceName, reason)
			}
		}

		details := map[string]any{
			"source_name": sourceName,
			"available":   info.Available,
			"fresh":       info.Fresh,
		}
		if info.UpdatedAt != "" {
			details["updated_at"] = info.UpdatedAt
		}
		if info.AgeMs > 0 {
			details["age_ms"] = info.AgeMs
		}
		if info.DegradedReason != "" {
			details["degraded_reason"] = info.DegradedReason
		}
		if info.DegradedSince != "" {
			details["degraded_since"] = info.DegradedSince
		}
		if info.LastError != "" {
			details["last_error"] = info.LastError
		}

		event := annotateAttentionSignal(AttentionEvent{
			Ts:            ts.Format(time.RFC3339Nano),
			Session:       session,
			Category:      EventCategoryHealth,
			Type:          EventTypeHealthChange,
			Source:        normalizedProjectionEventSource,
			Actionability: actionability,
			Severity:      severity,
			ReasonCode:    string(reasonCode),
			Summary:       attentionSummary(session, "", summary),
			Details:       details,
			NextActions:   []NextAction{attentionStatusNextAction("Inspect normalized source health")},
			DedupKey:      normalizedDedupKey("health", sourceName, string(reasonCode)),
		})
		events = append(events, event)
	}

	return events
}

func normalizedCoordinationProblemEvents(ts time.Time, session string, section *adapters.CoordinationSection) []AttentionEvent {
	if section == nil || len(section.Problems) == 0 {
		return nil
	}

	events := make([]AttentionEvent, 0, len(section.Problems))
	for _, problem := range section.Problems {
		event, ok := normalizedCoordinationProblemEvent(ts, session, problem)
		if !ok {
			continue
		}
		events = append(events, event)
	}
	return events
}

func normalizedCoordinationProblemEvent(ts time.Time, session string, problem adapters.CoordinationProblem) (AttentionEvent, bool) {
	var (
		reasonCode adapters.ReasonCode
		category   EventCategory
		eventType  EventType
		actions    []NextAction
		details    = map[string]any{
			"problem_kind": strings.TrimSpace(problem.Kind),
		}
	)

	agents := sortedCompactStrings(problem.Agents)
	paths := sortedCompactStrings(problem.Paths)
	threadIDs := sortedCompactStrings(problem.ThreadIDs)
	if len(agents) > 0 {
		details["agents"] = agents
	}
	if len(paths) > 0 {
		details["paths"] = paths
		details["path"] = paths[0]
	}
	if len(threadIDs) > 0 {
		details["thread_ids"] = threadIDs
	}

	switch strings.TrimSpace(problem.Kind) {
	case "urgent_mail":
		reasonCode = adapters.ReasonCoordinationUrgentMail
		category = EventCategoryMail
		eventType = EventTypeMailUnread
		actions = []NextAction{attentionStatusNextAction("Inspect urgent unread mail")}
	case "pending_ack":
		reasonCode = adapters.ReasonCoordinationPendingAck
		category = EventCategoryMail
		eventType = EventTypeMailAckRequired
		actions = []NextAction{attentionStatusNextAction("Inspect pending mail acknowledgements")}
	case "mail_backlog":
		reasonCode = adapters.ReasonCoordinationMailBacklog
		category = EventCategoryMail
		eventType = EventTypeMailUnread
		actions = []NextAction{attentionStatusNextAction("Inspect swarm mail backlog")}
	case "reservation_conflict":
		reasonCode = adapters.ReasonCoordinationReservationConflict
		category = EventCategoryFile
		eventType = EventTypeFileConflict
		if len(agents) > 0 {
			details["holders"] = agents
		}
		actions = attentionReservationConflictActions(session, details, "Inspect the conflicting reservation state")
	case "file_conflict":
		reasonCode = adapters.ReasonCoordinationFileConflict
		category = EventCategoryFile
		eventType = EventTypeFileConflict
		if len(agents) > 0 {
			details["agents"] = agents
			details["change_count"] = len(agents)
		}
		if strings.TrimSpace(problem.Severity) != "" {
			details["tracker_severity"] = strings.TrimSpace(problem.Severity)
		}
		actions = attentionConflictActions(session, attentionStringDetail(details, "path"), "Compare conflicting file edits")
	case "handoff_blocked":
		reasonCode = adapters.ReasonCoordinationHandoffBlocked
		category = EventCategoryAlert
		eventType = EventTypeAlertWarning
		actions = []NextAction{attentionStatusNextAction("Inspect blocked handoff state")}
	default:
		return AttentionEvent{}, false
	}

	severity := normalizedCoordinationProblemSeverity(problem.Severity, reasonCode)
	actionability := normalizedCoordinationProblemActionability(strings.TrimSpace(problem.Kind), severity)

	event := annotateAttentionSignal(AttentionEvent{
		Ts:            ts.Format(time.RFC3339Nano),
		Session:       session,
		Category:      category,
		Type:          eventType,
		Source:        normalizedProjectionEventSource,
		Actionability: actionability,
		Severity:      severity,
		ReasonCode:    string(reasonCode),
		Summary:       attentionSummary(session, "", robotFirstNonEmpty(strings.TrimSpace(problem.Summary), strings.TrimSpace(problem.Kind))),
		Details:       details,
		NextActions:   actions,
		DedupKey:      normalizedDedupKey(append([]string{"coordination", problem.Kind}, append(agents, append(paths, threadIDs...)...)...)...),
	})
	return event, true
}

func normalizedCoordinationProblemSeverity(raw string, reasonCode adapters.ReasonCode) Severity {
	switch strings.TrimSpace(raw) {
	case string(adapters.SeverityCritical):
		return SeverityCritical
	case string(adapters.SeverityError):
		return SeverityError
	case string(adapters.SeverityWarning):
		return SeverityWarning
	case string(adapters.SeverityDebug):
		return SeverityDebug
	case string(adapters.SeverityInfo):
		return SeverityInfo
	default:
		return Severity(adapters.ReasonToSeverity(reasonCode))
	}
}

func normalizedCoordinationProblemActionability(kind string, severity Severity) Actionability {
	switch kind {
	case "pending_ack", "reservation_conflict", "file_conflict", "handoff_blocked":
		return ActionabilityActionRequired
	}
	return Actionability(adapters.SeverityToActionability(adapters.Severity(severity), false))
}

func runtimeWorkStatusPrecedence(status string) int {
	switch status {
	case normalizedProjectionInProgStatus:
		return 2
	case normalizedProjectionWorkStatus:
		return 1
	default:
		return 0
	}
}

func runtimeQuotaKey(provider, account string) string {
	return strings.TrimSpace(provider) + "\x00" + strings.TrimSpace(account)
}

func quotaUsedPercent(account adapters.AccountQuota) (float64, bool, state.RuntimeQuotaUsedPctSource) {
	if account.UsagePercent != nil {
		return *account.UsagePercent, true, state.RuntimeQuotaUsedPctSourceProvider
	}
	if account.TokensLimit > 0 {
		return float64(account.TokensUsed) / float64(account.TokensLimit) * 100, true, state.RuntimeQuotaUsedPctSourceTokens
	}
	if account.RequestsLimit > 0 {
		return float64(account.RequestsUsed) / float64(account.RequestsLimit) * 100, true, state.RuntimeQuotaUsedPctSourceRequests
	}
	return 0, false, state.RuntimeQuotaUsedPctSourceUnknown
}

func sortedMapKeys[T any](items map[string]T) []string {
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedCompactStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func sortedUniqueCompactStrings(values []string) []string {
	sorted := sortedCompactStrings(values)
	if len(sorted) < 2 {
		return sorted
	}
	out := sorted[:1]
	for _, value := range sorted[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

func normalizedDedupKey(parts ...string) string {
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		filtered = append(filtered, trimmed)
	}
	return strings.Join(filtered, "|")
}

func jsonStringOrEmpty(value any) string {
	data, err := json.Marshal(value)
	if err != nil || string(data) == "null" {
		return ""
	}
	return string(data)
}

func decodeDisclosureMetadata(value string) *adapters.DisclosureMetadata {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	var disclosure adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(trimmed), &disclosure); err != nil {
		return nil
	}
	return &disclosure
}

func decodeDisclosureMetadataList(value string) []adapters.DisclosureMetadata {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	var disclosures []adapters.DisclosureMetadata
	if err := json.Unmarshal([]byte(trimmed), &disclosures); err != nil {
		return nil
	}
	return disclosures
}

func decodeStringList(value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	var items []string
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil
	}
	return items
}

func statusHandoffFromRuntime(row *state.RuntimeHandoff) *HandoffSummary {
	if row == nil {
		return nil
	}
	summary := &HandoffSummary{
		Session:            strings.TrimSpace(row.SessionName),
		Goal:               strings.TrimSpace(row.Goal),
		GoalDisclosure:     decodeDisclosureMetadata(row.GoalDisclosure),
		Now:                strings.TrimSpace(row.NowText),
		NowDisclosure:      decodeDisclosureMetadata(row.NowDisclosure),
		Status:             strings.TrimSpace(row.Status),
		ActiveBeads:        decodeStringList(row.ActiveBeads),
		AgentMailThreads:   decodeStringList(row.AgentMailThreads),
		Blockers:           decodeStringList(row.Blockers),
		BlockerDisclosures: decodeDisclosureMetadataList(row.BlockerDisclosures),
		Files:              decodeStringList(row.Files),
	}
	if row.UpdatedAt != nil && !row.UpdatedAt.IsZero() {
		summary.UpdatedAt = row.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return summary
}

func statusHandoffFromAdapter(handoff *adapters.HandoffSummary) *HandoffSummary {
	if handoff == nil {
		return nil
	}
	summary := &HandoffSummary{
		Session:          strings.TrimSpace(handoff.Session),
		Goal:             strings.TrimSpace(handoff.Goal),
		Now:              strings.TrimSpace(handoff.Now),
		Status:           strings.TrimSpace(handoff.Status),
		UpdatedAt:        strings.TrimSpace(handoff.UpdatedAt),
		ActiveBeads:      append([]string(nil), handoff.ActiveBeads...),
		AgentMailThreads: append([]string(nil), handoff.AgentMailThreads...),
		Blockers:         append([]string(nil), handoff.Blockers...),
		Files:            append([]string(nil), handoff.Files...),
	}
	if handoff.GoalDisclosure != nil {
		disclosure := *handoff.GoalDisclosure
		summary.GoalDisclosure = &disclosure
	}
	if handoff.NowDisclosure != nil {
		disclosure := *handoff.NowDisclosure
		summary.NowDisclosure = &disclosure
	}
	if len(handoff.BlockerDisclosures) > 0 {
		summary.BlockerDisclosures = append([]adapters.DisclosureMetadata(nil), handoff.BlockerDisclosures...)
	}
	return summary
}

func parseRobotTimestamp(value string) *time.Time {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		ts, err := time.Parse(layout, trimmed)
		if err == nil {
			utc := ts.UTC()
			return &utc
		}
	}
	return nil
}

func robotFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
