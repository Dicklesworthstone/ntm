package adapters

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/bv"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/handoff"
	"github.com/Dicklesworthstone/ntm/internal/redaction"
	"github.com/Dicklesworthstone/ntm/internal/tracker"
	"github.com/Dicklesworthstone/ntm/internal/worksource"
)

const (
	defaultWorkItemLimit             = 10
	defaultThreadStaleAfter          = 24 * time.Hour
	defaultReservationExpiringWithin = time.Hour
	defaultConflictWindow            = 30 * time.Minute
	defaultSafePreviewLimit          = 120
)

// defaultMailBacklogThreshold is [alerts] mail_backlog_threshold's default,
// for collections that run without a loaded config.
var defaultMailBacklogThreshold = config.DefaultAlertsConfig().MailBacklogThreshold

// mailBacklogDisabled is the threshold no inbox reaches: what
// mail_backlog_threshold = 0 resolves to, so every `unread >= threshold`
// comparison is false.
const mailBacklogDisabled = math.MaxInt

// MailBacklogThreshold resolves [alerts] mail_backlog_threshold, the unread
// count at which one agent's inbox is a backlog problem, for every surface
// that grades it (each compares a single inbox, never a swarm-wide total).
// 0 disables the check, as agent_stuck_minutes = 0 disables its own: it
// resolves to a threshold no inbox reaches. A nil config, or a negative
// value (which config validation rejects), means the default.
func MailBacklogThreshold(cfg *config.Config) int {
	if cfg == nil || cfg.Alerts.MailBacklogThreshold < 0 {
		return defaultMailBacklogThreshold
	}
	if cfg.Alerts.MailBacklogThreshold == 0 {
		return mailBacklogDisabled
	}
	return cfg.Alerts.MailBacklogThreshold
}

// BacklogUnverified reports whether an incomplete inbox could still meet
// the configured threshold. Use the resolved MailBacklogThreshold value.
func (s AgentMailStats) BacklogUnverified(threshold int) bool {
	return s.UnreadLowerBound && s.Unread < threshold && threshold != mailBacklogDisabled
}

// WorkSection normalizes beads and bv state into one stable projection shape.
type WorkSection struct {
	Ready      []WorkItem   `json:"ready"`
	Blocked    []WorkItem   `json:"blocked"`
	InProgress []WorkItem   `json:"in_progress"`
	Summary    *WorkSummary `json:"summary,omitempty"`
	Triage     *WorkTriage  `json:"triage,omitempty"`
	Graph      *WorkGraph   `json:"graph,omitempty"`
	Available  bool         `json:"available"`
	Reason     string       `json:"reason,omitempty"`

	Verification *WorkVerification `json:"verification,omitempty"`
}

// WorkItem is a normalized bead record suitable for robot surfaces.
type WorkItem struct {
	ID              string              `json:"id"`
	Title           string              `json:"title"`
	TitleDisclosure *DisclosureMetadata `json:"title_disclosure,omitempty"`
	Priority        int                 `json:"priority,omitempty"`
	Type            string              `json:"type,omitempty"`
	Labels          []string            `json:"labels,omitempty"`
	Assignee        string              `json:"assignee,omitempty"`
	BlockedBy       []string            `json:"blocked_by,omitempty"`
	Unblocks        int                 `json:"unblocks,omitempty"`
	Score           *float64            `json:"score,omitempty"`
	UpdatedAt       string              `json:"updated_at,omitempty"`
}

// WorkSummary captures aggregate bead state without exposing raw tool output.
type WorkSummary struct {
	Total      int `json:"total"`
	Open       int `json:"open"`
	InProgress int `json:"in_progress"`
	Closed     int `json:"closed"`
	Ready      int `json:"ready"`
	Blocked    int `json:"blocked"`
}

// WorkTriage captures the high-value guidance from bv triage.
type WorkTriage struct {
	TopRecommendation *WorkRecommendation `json:"top_recommendation,omitempty"`
	ReadyCount        int                 `json:"ready_count"`
	QuickWinsCount    int                 `json:"quick_wins_count"`
	BlockersCount     int                 `json:"blockers_count"`
}

// WorkRecommendation is the normalized shape surfaces consume from bv triage.
type WorkRecommendation struct {
	ID              string              `json:"id"`
	Title           string              `json:"title"`
	TitleDisclosure *DisclosureMetadata `json:"title_disclosure,omitempty"`
	Priority        int                 `json:"priority"`
	Score           float64             `json:"score"`
	Reasons         []string            `json:"reasons,omitempty"`
	Unblocks        int                 `json:"unblocks"`
}

// WorkGraph summarizes graph-level dependency health.
type WorkGraph struct {
	TotalNodes int     `json:"total_nodes"`
	TotalEdges int     `json:"total_edges"`
	CycleCount int     `json:"cycle_count"`
	MaxDepth   int     `json:"max_depth"`
	Density    float64 `json:"density,omitempty"`
}

// CoordinationSection normalizes mail, reservation, conflict, and handoff state.
type CoordinationSection struct {
	// Scope and completeness of the local handoff file read are independent of Agent Mail.
	ProjectDir     string `json:"-"`
	HandoffSession string `json:"-"`
	HandoffRead    bool   `json:"-"`

	Mail         *MailSummary          `json:"mail,omitempty"`
	Threads      *ThreadsSummary       `json:"threads,omitempty"`
	Reservations *ReservationsSummary  `json:"reservations,omitempty"`
	Handoff      *HandoffSummary       `json:"handoff,omitempty"`
	Problems     []CoordinationProblem `json:"problems,omitempty"`
	Available    bool                  `json:"available"`
	Reason       string                `json:"reason,omitempty"`

	// Completeness is collection authority for attention baselines. A partial
	// summary remains useful for inspection but cannot prove an item disappeared.
	MailComplete         bool `json:"-"`
	ReservationsComplete bool `json:"-"`

	// MailComplete covers the selected inboxes. A restricted roster cannot
	// prove that mail belonging to an omitted registered agent disappeared.
	MailScopeRestricted bool `json:"-"`
}

// MailSummary captures unread and pending coordination load.
type MailSummary struct {
	TotalUnread int `json:"total_unread"`
	// UnreadLowerBound: some agent's unread count, and so TotalUnread, is a
	// lower bound (AgentMailStats.UnreadLowerBound).
	UnreadLowerBound bool `json:"unread_lower_bound,omitempty"`
	UrgentUnread     int  `json:"urgent_unread"`
	PendingAck       int  `json:"pending_ack"`
	// AckUnknown counts ack-required messages whose acknowledgement the
	// server could not report (AgentMailStats.AckUnknown); PendingAck
	// excludes them.
	AckUnknown    int                       `json:"ack_unknown,omitempty"`
	ByAgent       map[string]AgentMailStats `json:"by_agent,omitempty"`
	LatestMessage string                    `json:"latest_message,omitempty"`
}

// AgentMailStats captures per-agent inbox load.
type AgentMailStats struct {
	// Unread is exact unless UnreadLowerBound: then the agent's unread mail
	// filled the unread page the sweep reads, or could not all be read (the
	// read failed or ran out of time, or mail_backlog_threshold is disabled
	// and the sweep read only the newest messages), and more may exist.
	Unread           int  `json:"unread"`
	UnreadLowerBound bool `json:"unread_lower_bound,omitempty"`
	Pending          int  `json:"pending"`
	// AckUnknown counts read ack-required messages whose acknowledgement
	// the server could not report: the Python server's inbox has none, and
	// its ack-required view could not be read or does not reach them
	// (agentmail InboxMessage.AckStateUnknown). They are not counted as
	// Pending, as commit-ready does not: no acknowledgement would clear them.
	AckUnknown              int                 `json:"ack_unknown,omitempty"`
	Urgent                  int                 `json:"urgent"`
	Pane                    string              `json:"pane,omitempty"`
	LatestMessage           string              `json:"latest_message,omitempty"`
	LatestSubject           string              `json:"latest_subject,omitempty"`
	LatestSubjectDisclosure *DisclosureMetadata `json:"latest_subject_disclosure,omitempty"`
	LatestPreview           string              `json:"latest_preview,omitempty"`
	LatestPreviewDisclosure *DisclosureMetadata `json:"latest_preview_disclosure,omitempty"`

	// Message membership lets attention distinguish new mail at the same
	// count. Decimal strings preserve exact IDs through generic JSON details;
	// these collection signals are not part of the public count summary.
	PendingMessageIDs []string `json:"-"`
	UrgentMessageIDs  []string `json:"-"`
}

// ThreadsSummary captures recent message thread activity.
type ThreadsSummary struct {
	Active     int      `json:"active"`
	Stale      int      `json:"stale"`
	TopThreads []string `json:"top_threads,omitempty"`
}

// ReservationsSummary captures live file reservation pressure.
type ReservationsSummary struct {
	Active    int            `json:"active"`
	Expiring  int            `json:"expiring"`
	Conflicts int            `json:"conflicts"`
	ByAgent   map[string]int `json:"by_agent,omitempty"`
}

// HandoffSummary captures the latest handoff context surfaces should understand.
type HandoffSummary struct {
	Session            string               `json:"session,omitempty"`
	Status             string               `json:"status,omitempty"`
	Goal               string               `json:"goal,omitempty"`
	GoalDisclosure     *DisclosureMetadata  `json:"goal_disclosure,omitempty"`
	Now                string               `json:"now,omitempty"`
	NowDisclosure      *DisclosureMetadata  `json:"now_disclosure,omitempty"`
	UpdatedAt          string               `json:"updated_at,omitempty"`
	ActiveBeads        []string             `json:"active_beads,omitempty"`
	AgentMailThreads   []string             `json:"agent_mail_threads,omitempty"`
	Blockers           []string             `json:"blockers,omitempty"`
	BlockerDisclosures []DisclosureMetadata `json:"blocker_disclosures,omitempty"`
	Files              []string             `json:"files,omitempty"`
}

// DisclosureMetadata reports how a free-text field was normalized for safe surfaces.
// disclosure_state uses the existing repo vocabulary: visible, redacted, preview_only, withheld.
type DisclosureMetadata struct {
	DisclosureState string `json:"disclosure_state,omitempty"`
	Preview         string `json:"preview,omitempty"`
	RedactionMode   string `json:"redaction_mode,omitempty"`
	Findings        int    `json:"findings,omitempty"`
}

// CoordinationProblem captures coordination issues that deserve operator attention.
type CoordinationProblem struct {
	Kind      string   `json:"kind"`
	Severity  string   `json:"severity"`
	Summary   string   `json:"summary"`
	Agents    []string `json:"agents,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	ThreadIDs []string `json:"thread_ids,omitempty"`
}

// ReservationConflict is the adapter-local shape for overlapping file reservations.
type ReservationConflict struct {
	ID         string              `json:"id"`
	FilePath   string              `json:"file_path,omitempty"`
	Pattern    string              `json:"pattern,omitempty"`
	Holders    []ReservationHolder `json:"holders,omitempty"`
	DetectedAt time.Time           `json:"detected_at"`
}

// ReservationHolder is the adapter-local shape for a conflicting reservation owner.
type ReservationHolder struct {
	AgentName  string    `json:"agent_name"`
	ReservedAt time.Time `json:"reserved_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Reason     string    `json:"reason,omitempty"`
}

// WorkInputs supplies raw beads/bv data to NormalizeWork.
type WorkInputs struct {
	Summary    *bv.BeadsSummary
	Ready      []bv.BeadPreview
	Blocked    []bv.BeadPreview
	InProgress []bv.BeadInProgress
	Triage     *bv.TriageResponse
}

// CoordinationInputs supplies raw coordination data to NormalizeCoordination.
type CoordinationInputs struct {
	ProjectDir     string
	HandoffSession string
	HandoffRead    bool
	InboxByAgent   map[string][]agentmail.InboxMessage
	// UnreadLowerBound names the inboxes whose unread mail could not all be
	// read (fetchInboxes): their unread count is a lower bound.
	UnreadLowerBound          map[string]bool
	MailComplete              bool `json:"-"`
	MailScopeRestricted       bool `json:"-"`
	Reservations              []agentmail.FileReservation
	ReservationsComplete      bool `json:"-"`
	ReservationConflicts      []ReservationConflict
	FileConflicts             []tracker.Conflict
	Handoff                   *handoff.Handoff
	ThreadStaleAfter          time.Duration
	ReservationExpiringWithin time.Duration
	// MailBacklogThreshold is MailBacklogThreshold's per-inbox threshold;
	// the zero value means unset (the default), not disabled.
	MailBacklogThreshold int
	Now                  time.Time
	Reason               string
}

// WorkCoordinationAdapterConfig controls live work/coordination collection.
type WorkCoordinationAdapterConfig struct {
	ProjectDir                string
	SessionName               string
	WorkItemLimit             int
	ThreadStaleAfter          time.Duration
	ReservationExpiringWithin time.Duration
	ConflictWindow            time.Duration
	// MailBacklogThreshold is MailBacklogThreshold's per-inbox threshold;
	// the zero value means unset (the default), not disabled.
	MailBacklogThreshold int
	AgentMailEnabled     bool
	AgentMailURL         string
	AgentMailToken       string
	AgentMailClient      *agentmail.Client

	VerificationPolicy WorkVerificationPolicy
}

// DefaultWorkCoordinationAdapterConfig returns conservative defaults.
func DefaultWorkCoordinationAdapterConfig(projectDir string) WorkCoordinationAdapterConfig {
	// Snapshots verify work under the same [assign.work_source] policy that
	// dispatch applies, so they never advertise work dispatch would refuse.
	policy := bv.WorkSourcePolicyForProject(projectDir)
	// Status collection must honor the same merged project/global/env toggle
	// as interactive Agent Mail users. Fail closed on invalid global config.
	mailCfg, mailErr := config.LoadMerged(projectDir, config.DefaultPath())
	mailEnabled, mailURL, mailToken := false, "", ""
	mailBacklogThreshold := MailBacklogThreshold(nil)
	if mailErr == nil {
		mailEnabled = mailCfg.AgentMail.Enabled
		mailURL = mailCfg.AgentMail.URL
		mailToken = mailCfg.AgentMail.Token
		// The swarm-wide unread backlog problem is the operator's
		// [alerts] mail_backlog_threshold, not a private constant.
		mailBacklogThreshold = MailBacklogThreshold(mailCfg)
	}
	return WorkCoordinationAdapterConfig{
		ProjectDir:                projectDir,
		WorkItemLimit:             defaultWorkItemLimit,
		ThreadStaleAfter:          defaultThreadStaleAfter,
		ReservationExpiringWithin: defaultReservationExpiringWithin,
		ConflictWindow:            defaultConflictWindow,
		MailBacklogThreshold:      mailBacklogThreshold,
		AgentMailEnabled:          mailEnabled,
		AgentMailURL:              mailURL,
		AgentMailToken:            mailToken,
		VerificationPolicy: WorkVerificationPolicy{
			Source:        worksource.Policy{RequiredRef: policy.RequiredRef, RequireClean: policy.RequireClean},
			ProgramLabels: policy.ProgramLabels,
		},
	}
}

// WorkCoordinationAdapter collects work and coordination state from live sources.
type WorkCoordinationAdapter struct {
	config WorkCoordinationAdapterConfig
}

// NewWorkCoordinationAdapter constructs a live work/coordination adapter.
func NewWorkCoordinationAdapter(config WorkCoordinationAdapterConfig) *WorkCoordinationAdapter {
	if config.WorkItemLimit <= 0 {
		config.WorkItemLimit = defaultWorkItemLimit
	}
	if config.ThreadStaleAfter <= 0 {
		config.ThreadStaleAfter = defaultThreadStaleAfter
	}
	if config.ReservationExpiringWithin <= 0 {
		config.ReservationExpiringWithin = defaultReservationExpiringWithin
	}
	if config.ConflictWindow <= 0 {
		config.ConflictWindow = defaultConflictWindow
	}
	if config.MailBacklogThreshold <= 0 {
		config.MailBacklogThreshold = defaultMailBacklogThreshold
	}
	return &WorkCoordinationAdapter{config: config}
}

// Name returns the adapter identifier.
func (a *WorkCoordinationAdapter) Name() string {
	return "work_coordination"
}

// Available returns true when at least one work/coordination source should be readable.
func (a *WorkCoordinationAdapter) Available(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	if a.config.ProjectDir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(a.config.ProjectDir, ".beads")); err == nil {
		return true
	}
	if client := a.mailClient(); client != nil && client.IsAvailableContext(ctx) {
		return true
	}
	if handoff, _, err := handoffReaderForProject(a.config.ProjectDir).FindLatestAny(); err == nil && handoff != nil {
		return true
	}
	return false
}

// Collect gathers the live work and coordination sections.
func (a *WorkCoordinationAdapter) Collect(ctx context.Context) (*SignalBatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	work, workErr := a.collectVerifiedWork(ctx)
	coordination := a.collectCoordination(ctx, now)

	batch := &SignalBatch{
		Source:       a.Name(),
		CollectedAt:  now,
		Work:         work,
		Coordination: coordination,
	}
	// Work and coordination degrade independently (#285). A deadline that
	// expires during Agent Mail enrichment must not discard a Beads work
	// section that already completed — that turned slow mail history into a
	// false "queue dry" status. collectWork surfaces its own context errors;
	// collectCoordination degrades in-section (Available=false + Reason).
	if workErr != nil {
		return batch, workErr
	}

	if (work == nil || !work.Available) && (coordination == nil || !coordination.Available) {
		return batch, sourcesUnavailableError(work, coordination)
	}

	return batch, nil
}

// sourcesUnavailableError names why neither section could be collected. The
// per-section reasons ("br stats failed: …", "agent mail unavailable") are
// what an operator needs to act on; a bare "sources unavailable" reached the
// persisted source-health row and the snapshot as the only diagnostic while
// the tracker itself was readable (#283, 2026-09-04 report).
func sourcesUnavailableError(work *WorkSection, coordination *CoordinationSection) error {
	workReason := "work section missing"
	if work != nil {
		workReason = firstNonEmpty(strings.TrimSpace(work.Reason), "work data unavailable")
	}
	coordinationReason := "coordination section missing"
	if coordination != nil {
		coordinationReason = firstNonEmpty(strings.TrimSpace(coordination.Reason), "coordination data unavailable")
	}
	return fmt.Errorf("work/coordination sources unavailable (work: %s; coordination: %s)", workReason, coordinationReason)
}

func (a *WorkCoordinationAdapter) collectWork(ctx context.Context) (*WorkSection, error) {
	triage, triageErr := bv.GetTriageContext(ctx, a.config.ProjectDir)
	if isStaleWorkSourceError(triageErr) {
		return rejectWorkSource(nil, triageErr), triageErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	summary, err := bv.GetBeadsSummaryContext(ctx, a.config.ProjectDir, a.config.WorkItemLimit)
	if err != nil {
		return nil, err
	}
	blocked, blockedErr := bv.GetBlockedListContext(ctx, a.config.ProjectDir, a.config.WorkItemLimit)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if blockedErr != nil {
		blocked = nil
	}
	return NormalizeWork(WorkInputs{
		Summary:    summary,
		Ready:      readyItems(summary),
		Blocked:    blocked,
		InProgress: inProgressItems(summary),
		Triage:     triage,
	}), nil
}

func (a *WorkCoordinationAdapter) collectCoordination(ctx context.Context, now time.Time) *CoordinationSection {
	if ctx == nil {
		ctx = context.Background()
	}
	h, handoffErr := latestHandoff(a.config.ProjectDir, a.config.SessionName)
	inputs := CoordinationInputs{
		ProjectDir:     a.config.ProjectDir,
		HandoffSession: strings.TrimSpace(a.config.SessionName),
		HandoffRead:    handoffErr == nil,
		// Scoped to the configured project, not the process working directory:
		// this adapter runs wherever the caller happens to be.
		FileConflicts:             tracker.ConflictsForProject(a.config.ProjectDir, a.config.ConflictWindow),
		Handoff:                   h,
		ThreadStaleAfter:          a.config.ThreadStaleAfter,
		ReservationExpiringWithin: a.config.ReservationExpiringWithin,
		MailBacklogThreshold:      a.config.MailBacklogThreshold,
		Now:                       now,
	}

	client := a.mailClient()
	if client == nil {
		inputs.Reason = "agent mail disabled"
		return NormalizeCoordination(inputs)
	}
	if !client.IsAvailableContext(ctx) {
		inputs.Reason = "agent mail unavailable"
		return NormalizeCoordination(inputs)
	}

	agents, err := client.ListProjectAgents(ctx, a.config.ProjectDir)
	if err != nil {
		inputs.Reason = fmt.Sprintf("list_agents failed: %v", err)
	} else {
		active, excluded := agentmail.StatusInboxAgents(agents, now)
		inputs.MailScopeRestricted = excluded > 0
		names := make([]string, 0, len(active))
		for _, agent := range active {
			names = append(names, agent.Name)
		}
		inboxes, lowerBound, timedOut := a.fetchInboxes(ctx, client, names)
		inputs.InboxByAgent = inboxes
		inputs.UnreadLowerBound = lowerBound
		inputs.MailComplete = !timedOut && len(inboxes) == len(names)
		if excluded > 0 {
			inputs.Reason = fmt.Sprintf("agent mail inbox summary scoped to %d of %d registered agents", len(names), len(names)+excluded)
		}
		var inboxReason string
		if timedOut {
			// Partial results stay usable, but the section must say so: mail
			// counts derived from a cut-short sweep are a floor, not a total.
			inboxReason = fmt.Sprintf("agent mail inbox enrichment timed out after %d of %d inboxes", len(inboxes), len(names))
		} else if !inputs.MailComplete {
			inboxReason = fmt.Sprintf("agent mail inbox enrichment incomplete: %d of %d inboxes read", len(inboxes), len(names))
		}
		if inboxReason != "" {
			if inputs.Reason != "" {
				inputs.Reason += "; "
			}
			inputs.Reason += inboxReason
		}
	}

	// Resource-only read: coordination inspection must not issue tool calls,
	// including legacy list tools, when the reservation resource is down.
	if reservations, err := client.ReadActiveReservations(ctx, a.config.ProjectDir); err == nil {
		inputs.Reservations = reservations
		inputs.ReservationConflicts = deriveReservationConflicts(reservations, a.config.ProjectDir, now)
		inputs.ReservationsComplete = true
	}

	return NormalizeCoordination(inputs)
}

// statusInboxFetchConcurrency bounds parallel fetch_inbox calls during status
// enrichment. Projects accumulate many historical Agent Mail identities; a
// sequential sweep made status latency grow linearly with that history and
// routinely blew the shared collection deadline (#285).
const statusInboxFetchConcurrency = 8

// statusInboxFetchLimit is the fewest of an inbox's newest messages, in any
// read state, the sweep reads for the mail summary.
const statusInboxFetchLimit = 25

// inboxFetchLimit is the sweep's window for mail_backlog_threshold: how many
// of an inbox's newest messages it reads in any read state (so pending
// acknowledgements up to the threshold are seen), and how many unread
// messages it reads to count an inbox's unread mail. Agent Mail's
// fetch_inbox reports no unread total, so the count is the length of an
// unread_only page (agentmail FetchInboxPage, which filters locally on
// servers without unread_only): exact when the page is not full, and a lower
// bound of at least the threshold when it is. A window narrower than the
// threshold could never reach it. It is never less than
// statusInboxFetchLimit.
func inboxFetchLimit(mailBacklogThreshold int) int {
	if mailBacklogThreshold > statusInboxFetchLimit && mailBacklogThreshold != mailBacklogDisabled {
		return mailBacklogThreshold
	}
	return statusInboxFetchLimit
}

// fetchInboxes reads the given agents' inboxes with bounded concurrency,
// stopping as soon as ctx expires. It returns whatever completed, the agents
// whose unread count is a lower bound, and whether the sweep was cut short;
// per-inbox errors are skipped as before. No fetch outlives the call: the
// worker pool drains before returning.
//
// Each inbox is its inboxFetchLimit newest messages. When those fill the
// page, older unread mail may exist. With mail_backlog_threshold enabled, an
// unread_only page of inboxFetchLimit messages is read too and merged in
// (summarizeMail counts each message once); the unread count is then exact
// unless that page is truncated (on a server without unread_only, also when
// its scan ran out of time) or cannot be read. With the check disabled that
// read is skipped: on the Python server it scans up to
// agentmail.InboxScanLimit messages per agent, for a count nothing then
// compares. Either way an agent whose count is not exact is in lowerBound.
func (a *WorkCoordinationAdapter) fetchInboxes(ctx context.Context, client *agentmail.Client, names []string) (inboxes map[string][]agentmail.InboxMessage, lowerBound map[string]bool, cutShort bool) {
	inboxes = make(map[string][]agentmail.InboxMessage, len(names))
	lowerBound = make(map[string]bool)
	if len(names) == 0 {
		return inboxes, lowerBound, false
	}

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		timedOut atomic.Bool
	)
	work := make(chan string)

	workers := statusInboxFetchConcurrency
	if workers > len(names) {
		workers = len(names)
	}
	window := inboxFetchLimit(a.config.MailBacklogThreshold)
	backlogChecked := a.config.MailBacklogThreshold != mailBacklogDisabled
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range work {
				if ctx.Err() != nil {
					timedOut.Store(true)
					continue // keep draining so the feeder never blocks
				}
				inbox, err := client.FetchInbox(ctx, agentmail.FetchInboxOptions{
					ProjectKey:    a.config.ProjectDir,
					AgentName:     name,
					Limit:         window,
					IncludeBodies: true,
				})
				if err != nil {
					if ctx.Err() != nil {
						timedOut.Store(true)
					}
					continue
				}
				partial := false
				switch {
				case len(inbox) < window:
					// The whole inbox: the unread count is exact.
				case !backlogChecked:
					partial = true
				default:
					unread, err := client.FetchInboxPage(ctx, agentmail.FetchInboxOptions{
						ProjectKey: a.config.ProjectDir,
						AgentName:  name,
						UnreadOnly: true,
						Limit:      window,
					})
					if err != nil {
						partial = true
					} else {
						inbox = append(inbox, unread.Messages...)
						partial = unread.Truncated
					}
					if ctx.Err() != nil {
						timedOut.Store(true)
					}
				}
				mu.Lock()
				inboxes[name] = inbox
				if partial {
					lowerBound[name] = true
				}
				mu.Unlock()
			}
		}()
	}

	for _, name := range names {
		work <- name
	}
	close(work)
	wg.Wait()

	return inboxes, lowerBound, timedOut.Load()
}

func (a *WorkCoordinationAdapter) mailClient() *agentmail.Client {
	if !a.config.AgentMailEnabled || strings.TrimSpace(a.config.ProjectDir) == "" {
		return nil
	}
	if a.config.AgentMailClient != nil {
		return a.config.AgentMailClient
	}
	opts := []agentmail.Option{agentmail.WithProjectKey(a.config.ProjectDir)}
	opts = append(opts, agentmail.ConfigOptions(a.config.AgentMailURL, a.config.AgentMailToken)...)
	return agentmail.NewClient(opts...)
}

// NewWorkSection returns an initialized work section.
func NewWorkSection() *WorkSection {
	return &WorkSection{
		Ready:      []WorkItem{},
		Blocked:    []WorkItem{},
		InProgress: []WorkItem{},
		Available:  false,
	}
}

// NewCoordinationSection returns an initialized coordination section.
func NewCoordinationSection() *CoordinationSection {
	return &CoordinationSection{
		Problems:  []CoordinationProblem{},
		Available: false,
	}
}

// NormalizeWork converts beads/bv data into a stable projection section.
func NormalizeWork(inputs WorkInputs) *WorkSection {
	section := NewWorkSection()

	recByID := make(map[string]bv.TriageRecommendation)
	if inputs.Triage != nil {
		for _, rec := range inputs.Triage.Triage.Recommendations {
			recByID[rec.ID] = rec
		}
		for _, rec := range inputs.Triage.Triage.QuickWins {
			if _, exists := recByID[rec.ID]; !exists {
				recByID[rec.ID] = rec
			}
		}
	}

	for _, preview := range inputs.Ready {
		section.Ready = append(section.Ready, workItemFromPreview(preview, recByID[preview.ID]))
	}
	for _, preview := range inputs.Blocked {
		section.Blocked = append(section.Blocked, workItemFromPreview(preview, recByID[preview.ID]))
	}
	for _, item := range inputs.InProgress {
		section.InProgress = append(section.InProgress, workItemFromInProgress(item, recByID[item.ID]))
	}

	if inputs.Summary != nil {
		section.Summary = &WorkSummary{
			Total:      inputs.Summary.Total,
			Open:       inputs.Summary.Open,
			InProgress: inputs.Summary.InProgress,
			Closed:     inputs.Summary.Closed,
			Ready:      inputs.Summary.Ready,
			Blocked:    inputs.Summary.Blocked,
		}
		if inputs.Summary.Available {
			section.Available = true
		} else if inputs.Summary.Reason != "" {
			section.Reason = inputs.Summary.Reason
		}
	}

	if inputs.Triage != nil {
		section.Available = true
		section.Triage = &WorkTriage{
			ReadyCount:     inputs.Triage.Triage.QuickRef.ActionableCount,
			QuickWinsCount: len(inputs.Triage.Triage.QuickWins),
			BlockersCount:  len(inputs.Triage.Triage.BlockersToClear),
		}
		if len(inputs.Triage.Triage.Recommendations) > 0 {
			section.Triage.TopRecommendation = workRecommendationFromTriage(inputs.Triage.Triage.Recommendations[0])
		}
		if metrics := graphMetricsForWork(inputs.Triage); metrics != nil {
			section.Graph = metrics
		}
	}

	if !section.Available && (len(section.Ready) > 0 || len(section.Blocked) > 0 || len(section.InProgress) > 0) {
		section.Available = true
	}
	if !section.Available && section.Reason == "" {
		section.Reason = "work data unavailable"
	}

	return section
}

// NormalizeCoordination converts coordination inputs into a shared projection section.
func NormalizeCoordination(inputs CoordinationInputs) *CoordinationSection {
	section := NewCoordinationSection()
	section.ProjectDir = inputs.ProjectDir
	section.HandoffSession = inputs.HandoffSession
	section.HandoffRead = inputs.HandoffRead
	section.MailComplete = inputs.MailComplete
	section.MailScopeRestricted = inputs.MailScopeRestricted
	section.ReservationsComplete = inputs.ReservationsComplete
	now := inputs.Now
	if now.IsZero() {
		now = time.Now()
	}

	threadStaleAfter := inputs.ThreadStaleAfter
	if threadStaleAfter <= 0 {
		threadStaleAfter = defaultThreadStaleAfter
	}
	reservationExpiringWithin := inputs.ReservationExpiringWithin
	if reservationExpiringWithin <= 0 {
		reservationExpiringWithin = defaultReservationExpiringWithin
	}
	mailBacklogThreshold := inputs.MailBacklogThreshold
	if mailBacklogThreshold <= 0 {
		mailBacklogThreshold = defaultMailBacklogThreshold
	}

	var backlogUnknown []string
	if inputs.MailComplete || len(inputs.InboxByAgent) > 0 {
		section.Mail, section.Threads = summarizeMail(inputs.InboxByAgent, inputs.UnreadLowerBound, now, threadStaleAfter)
		section.Available = true
		// A lower bound below the threshold cannot rule a backlog out, so
		// the sweep cannot prove an earlier backlog cleared.
		for agent, stats := range section.Mail.ByAgent {
			if stats.BacklogUnverified(mailBacklogThreshold) {
				backlogUnknown = append(backlogUnknown, agent)
			}
		}
		sort.Strings(backlogUnknown)
		if len(backlogUnknown) > 0 {
			section.MailComplete = false
		}
	}

	reservationConflicts := inputs.ReservationConflicts
	if len(reservationConflicts) == 0 && len(inputs.Reservations) > 0 {
		reservationConflicts = deriveReservationConflicts(inputs.Reservations, inputs.ProjectDir, now)
	}
	if inputs.ReservationsComplete || len(inputs.Reservations) > 0 || len(reservationConflicts) > 0 {
		section.Reservations = summarizeReservations(inputs.Reservations, reservationConflicts, now, reservationExpiringWithin)
		section.Available = true
	}

	if inputs.Handoff != nil {
		section.Handoff = summarizeHandoff(inputs.Handoff)
		section.Available = true
	}

	section.Problems = collectCoordinationProblems(section.Mail, section.Threads, section.Reservations, reservationConflicts, inputs.FileConflicts, section.Handoff, mailBacklogThreshold)
	if len(section.Problems) > 0 {
		section.Available = true
	}

	reason := inputs.Reason
	if len(backlogUnknown) > 0 {
		reason = strings.TrimPrefix(reason+"; ", "; ") + fmt.Sprintf(
			"unread mail of %s could not all be read: the count is a lower bound below mail_backlog_threshold = %d, so a backlog is not ruled out",
			strings.Join(backlogUnknown, ", "), mailBacklogThreshold)
	}
	if !section.Available {
		section.Reason = firstNonEmpty(reason, "coordination data unavailable")
	} else if reason != "" {
		section.Reason = reason
	}

	return section
}

func summarizeMail(inboxByAgent map[string][]agentmail.InboxMessage, unreadLowerBound map[string]bool, now time.Time, threadStaleAfter time.Duration) (*MailSummary, *ThreadsSummary) {
	mail := &MailSummary{
		ByAgent: make(map[string]AgentMailStats),
	}
	type threadActivity struct {
		key     string
		count   int
		lastAt  time.Time
		subject string
	}
	threadsByKey := make(map[string]*threadActivity)

	for agentName, inbox := range inboxByAgent {
		stats := AgentMailStats{UnreadLowerBound: unreadLowerBound[agentName]}
		mail.UnreadLowerBound = mail.UnreadLowerBound || stats.UnreadLowerBound
		seenMessageIDs := make(map[int]struct{}, len(inbox))
		var latestAt time.Time
		for _, msg := range inbox {
			messageID := ""
			if msg.ID > 0 {
				// Deduplicate within this inbox only. A broadcast message
				// remains separate work for each of its recipients.
				if _, seen := seenMessageIDs[msg.ID]; seen {
					continue
				}
				seenMessageIDs[msg.ID] = struct{}{}
				messageID = strconv.Itoa(msg.ID)
			}
			switch {
			case msg.AckStateUnknown():
				stats.AckUnknown++
				mail.AckUnknown++
			case msg.PendingAck():
				stats.Pending++
				mail.PendingAck++
				if messageID != "" {
					stats.PendingMessageIDs = append(stats.PendingMessageIDs, messageID)
				}
			}
			if msg.ReadAt == nil {
				stats.Unread++
				mail.TotalUnread++
				if strings.EqualFold(msg.Importance, "urgent") {
					stats.Urgent++
					mail.UrgentUnread++
					if messageID != "" {
						stats.UrgentMessageIDs = append(stats.UrgentMessageIDs, messageID)
					}
				}
			}
			if msg.CreatedTS.After(parseTimestamp(mail.LatestMessage)) {
				mail.LatestMessage = FormatTimestamp(msg.CreatedTS.Time)
			}
			if msg.CreatedTS.After(latestAt) {
				latestAt = msg.CreatedTS.Time
				stats.LatestMessage = FormatTimestamp(latestAt)
				stats.LatestSubject, stats.LatestSubjectDisclosure = NormalizeDisclosureText(msg.Subject)
				previewSource := strings.TrimSpace(msg.BodyMD)
				if previewSource == "" {
					previewSource = msg.Subject
				}
				stats.LatestPreview, stats.LatestPreviewDisclosure = NormalizeDisclosureText(previewSource)
			}

			threadKey := fmt.Sprintf("msg:%d", msg.ID)
			if msg.ThreadID != nil && *msg.ThreadID != "" {
				threadKey = *msg.ThreadID
			}
			activity := threadsByKey[threadKey]
			if activity == nil {
				subject, _ := NormalizeDisclosureText(msg.Subject)
				activity = &threadActivity{key: threadKey, subject: subject}
				threadsByKey[threadKey] = activity
			}
			activity.count++
			if msg.CreatedTS.After(activity.lastAt) {
				activity.lastAt = msg.CreatedTS.Time
				if strings.TrimSpace(msg.Subject) != "" {
					subject, _ := NormalizeDisclosureText(msg.Subject)
					activity.subject = subject
				}
			}
		}
		sort.Strings(stats.PendingMessageIDs)
		sort.Strings(stats.UrgentMessageIDs)
		mail.ByAgent[agentName] = stats
	}

	threads := &ThreadsSummary{}
	if len(threadsByKey) == 0 {
		return mail, threads
	}

	list := make([]threadActivity, 0, len(threadsByKey))
	for _, activity := range threadsByKey {
		if activity.lastAt.IsZero() {
			activity.lastAt = now
		}
		list = append(list, *activity)
		threads.Active++
		if now.Sub(activity.lastAt) > threadStaleAfter {
			threads.Stale++
		}
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].lastAt.After(list[j].lastAt)
	})
	for _, item := range list {
		threads.TopThreads = append(threads.TopThreads, item.key)
		if len(threads.TopThreads) >= 5 {
			break
		}
	}

	return mail, threads
}

func summarizeReservations(reservations []agentmail.FileReservation, conflicts []ReservationConflict, now time.Time, expiringWithin time.Duration) *ReservationsSummary {
	summary := &ReservationsSummary{
		ByAgent: make(map[string]int),
	}
	for _, reservation := range reservations {
		if reservation.ReleasedTS != nil || now.After(reservation.ExpiresTS.Time) {
			continue
		}
		summary.Active++
		summary.ByAgent[reservation.AgentName]++
		if reservation.ExpiresTS.Sub(now) <= expiringWithin {
			summary.Expiring++
		}
	}
	summary.Conflicts = len(conflicts)
	return summary
}

func summarizeHandoff(h *handoff.Handoff) *HandoffSummary {
	if h == nil {
		return nil
	}
	files := append([]string{}, h.Files.Created...)
	files = append(files, h.Files.Modified...)
	files = append(files, h.Files.Deleted...)
	sort.Strings(files)
	goal, goalDisclosure := normalizeFreeText(h.Goal)
	nowText, nowDisclosure := normalizeFreeText(h.Now)
	blockers, blockerDisclosures := normalizeFreeTextList(h.Blockers)
	return &HandoffSummary{
		Session:            h.Session,
		Status:             h.Status,
		Goal:               goal,
		GoalDisclosure:     goalDisclosure,
		Now:                nowText,
		NowDisclosure:      nowDisclosure,
		UpdatedAt:          FormatTimestamp(h.UpdatedAt),
		ActiveBeads:        append([]string{}, h.ActiveBeads...),
		AgentMailThreads:   append([]string{}, h.AgentMailThreads...),
		Blockers:           blockers,
		BlockerDisclosures: blockerDisclosures,
		Files:              files,
	}
}

func collectCoordinationProblems(mail *MailSummary, threads *ThreadsSummary, reservations *ReservationsSummary, reservationConflicts []ReservationConflict, fileConflicts []tracker.Conflict, handoff *HandoffSummary, mailBacklogThreshold int) []CoordinationProblem {
	var problems []CoordinationProblem

	if mail != nil {
		if mail.UrgentUnread > 0 {
			problems = append(problems, CoordinationProblem{
				Kind:     "urgent_mail",
				Severity: string(SeverityError),
				Summary:  fmt.Sprintf("%d urgent unread message(s)", mail.UrgentUnread),
				Agents:   busyMailAgents(mail.ByAgent, func(stats AgentMailStats) bool { return stats.Urgent > 0 }),
			})
		}
		if mail.PendingAck > 0 {
			problems = append(problems, CoordinationProblem{
				Kind:     "pending_ack",
				Severity: string(SeverityWarning),
				Summary:  fmt.Sprintf("%d message(s) awaiting acknowledgement", mail.PendingAck),
				Agents:   busyMailAgents(mail.ByAgent, func(stats AgentMailStats) bool { return stats.Pending > 0 }),
			})
		}
		// mail_backlog_threshold is per agent: the swarm has a backlog when
		// some inbox holds that many unread messages, not when many quiet
		// inboxes add up to it (--robot-inspect-coordination compares the
		// same way).
		if backlogged := busyMailAgents(mail.ByAgent, func(stats AgentMailStats) bool { return stats.Unread >= mailBacklogThreshold }); len(backlogged) > 0 {
			problems = append(problems, CoordinationProblem{
				Kind:     "mail_backlog",
				Severity: string(SeverityWarning),
				Summary:  fmt.Sprintf("%d agent(s) with %d or more unread message(s)", len(backlogged), mailBacklogThreshold),
				Agents:   backlogged,
			})
		}
	}

	for _, conflict := range reservationConflicts {
		problems = append(problems, CoordinationProblem{
			Kind:     "reservation_conflict",
			Severity: string(SeverityWarning),
			Summary:  firstNonEmpty(conflict.Pattern, conflict.FilePath),
			Agents:   holderNames(conflict.Holders),
			Paths:    nonEmptyStrings(conflict.Pattern, conflict.FilePath),
		})
	}

	for _, conflict := range fileConflicts {
		severity := string(SeverityWarning)
		if strings.EqualFold(conflict.Severity, "critical") {
			severity = string(SeverityError)
		}
		problems = append(problems, CoordinationProblem{
			Kind:     "file_conflict",
			Severity: severity,
			Summary:  fmt.Sprintf("file conflict on %s", conflict.Path),
			Agents:   append([]string{}, conflict.Agents...),
			Paths:    nonEmptyStrings(conflict.Path),
		})
	}

	if handoff != nil && (strings.EqualFold(handoff.Status, "blocked") || len(handoff.Blockers) > 0) {
		problems = append(problems, CoordinationProblem{
			Kind:     "handoff_blocked",
			Severity: string(SeverityWarning),
			Summary:  fmt.Sprintf("handoff for %s is blocked", firstNonEmpty(handoff.Session, "latest session")),
			Paths:    append([]string{}, handoff.Files...),
		})
	}

	sort.Slice(problems, func(i, j int) bool {
		left := coordinationProblemRank(problems[i].Severity)
		right := coordinationProblemRank(problems[j].Severity)
		if left != right {
			return left > right
		}
		return problems[i].Summary < problems[j].Summary
	})

	return problems
}

func workItemFromPreview(preview bv.BeadPreview, rec bv.TriageRecommendation) WorkItem {
	title, disclosure := normalizeFreeText(preview.Title)
	item := WorkItem{
		ID:              preview.ID,
		Title:           title,
		TitleDisclosure: disclosure,
		Priority:        parsePriorityLabel(preview.Priority),
	}
	if rec.ID == "" {
		return item
	}
	item.Type = rec.Type
	item.Labels = append([]string{}, rec.Labels...)
	item.BlockedBy = append([]string{}, rec.BlockedBy...)
	item.Unblocks = len(rec.UnblocksIDs)
	item.Score = floatPointer(rec.Score)
	if item.Title == "" {
		item.Title, item.TitleDisclosure = normalizeFreeText(rec.Title)
	}
	if item.Priority == 0 {
		item.Priority = rec.Priority
	}
	return item
}

func workItemFromInProgress(item bv.BeadInProgress, rec bv.TriageRecommendation) WorkItem {
	title, disclosure := normalizeFreeText(item.Title)
	workItem := WorkItem{
		ID:              item.ID,
		Title:           title,
		TitleDisclosure: disclosure,
		Assignee:        item.Assignee,
	}
	if !item.UpdatedAt.IsZero() {
		workItem.UpdatedAt = FormatTimestamp(item.UpdatedAt)
	}
	if rec.ID == "" {
		return workItem
	}
	workItem.Type = rec.Type
	workItem.Labels = append([]string{}, rec.Labels...)
	workItem.BlockedBy = append([]string{}, rec.BlockedBy...)
	workItem.Unblocks = len(rec.UnblocksIDs)
	workItem.Score = floatPointer(rec.Score)
	if workItem.Title == "" {
		workItem.Title, workItem.TitleDisclosure = normalizeFreeText(rec.Title)
	}
	if workItem.Priority == 0 {
		workItem.Priority = rec.Priority
	}
	return workItem
}

func normalizeFreeText(raw string) (string, *DisclosureMetadata) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}

	cfg := redaction.DefaultConfig()
	cfg.Mode = redaction.ModeRedact
	result := redaction.ScanAndRedact(trimmed, cfg)

	preview, truncated := safePreview(result.Output)
	disclosure := &DisclosureMetadata{
		DisclosureState: "visible",
		Preview:         preview,
		RedactionMode:   string(cfg.Mode),
	}
	normalized := strings.TrimSpace(result.Output)
	if len(result.Findings) > 0 {
		disclosure.DisclosureState = "redacted"
		disclosure.Findings = len(result.Findings)
	} else if truncated {
		disclosure.DisclosureState = "preview_only"
		normalized = preview
	}

	return normalized, disclosure
}

// NormalizeDisclosureText applies the shared disclosure-control semantics used by
// normalized robot-visible free-text fields.
func NormalizeDisclosureText(raw string) (string, *DisclosureMetadata) {
	return normalizeFreeText(raw)
}

func normalizeFreeTextList(values []string) ([]string, []DisclosureMetadata) {
	if len(values) == 0 {
		return nil, nil
	}

	normalized := make([]string, 0, len(values))
	disclosures := make([]DisclosureMetadata, 0, len(values))
	for _, value := range values {
		safe, disclosure := normalizeFreeText(value)
		if safe == "" {
			continue
		}
		normalized = append(normalized, safe)
		if disclosure != nil {
			disclosures = append(disclosures, *disclosure)
		}
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, disclosures
}

func safePreview(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	runes := []rune(trimmed)
	if len(runes) <= defaultSafePreviewLimit {
		return trimmed, false
	}
	return string(runes[:defaultSafePreviewLimit-3]) + "...", true
}

func workRecommendationFromTriage(rec bv.TriageRecommendation) *WorkRecommendation {
	title, disclosure := normalizeFreeText(rec.Title)
	return &WorkRecommendation{
		ID:              rec.ID,
		Title:           title,
		TitleDisclosure: disclosure,
		Priority:        rec.Priority,
		Score:           rec.Score,
		Reasons:         append([]string{}, rec.Reasons...),
		Unblocks:        len(rec.UnblocksIDs),
	}
}

func graphMetricsForWork(triage *bv.TriageResponse) *WorkGraph {
	if triage == nil || triage.Triage.ProjectHealth == nil || triage.Triage.ProjectHealth.GraphMetrics == nil {
		return nil
	}
	metrics := triage.Triage.ProjectHealth.GraphMetrics
	return &WorkGraph{
		TotalNodes: metrics.TotalNodes,
		TotalEdges: metrics.TotalEdges,
		CycleCount: metrics.CycleCount,
		MaxDepth:   metrics.MaxDepth,
		Density:    metrics.Density,
	}
}

// deriveReservationConflicts groups the reservations of the project
// projectKey that are active at now and contend, with the liveness
// (FileReservation.ActiveAt: no expiry is active) and overlap
// (agentmail.ReservationsConflict) rules every reservation surface shares.
func deriveReservationConflicts(reservations []agentmail.FileReservation, projectKey string, now time.Time) []ReservationConflict {
	type aggregate struct {
		pattern string
		holders map[string]ReservationHolder
	}

	groups := make(map[string]*aggregate)
	for i := 0; i < len(reservations); i++ {
		for j := i + 1; j < len(reservations); j++ {
			left := reservations[i]
			right := reservations[j]
			if !left.ActiveAt(now) || !right.ActiveAt(now) {
				continue
			}
			if !agentmail.ReservationsConflict(left, right, projectKey) {
				continue
			}

			pattern := normalizeConflictPattern(left.PathPattern, right.PathPattern)
			group := groups[pattern]
			if group == nil {
				group = &aggregate{
					pattern: pattern,
					holders: make(map[string]ReservationHolder),
				}
				groups[pattern] = group
			}
			group.holders[left.AgentName] = ReservationHolder{
				AgentName:  left.AgentName,
				ReservedAt: left.CreatedTS.Time,
				ExpiresAt:  left.ExpiresTS.Time,
				Reason:     left.Reason,
			}
			group.holders[right.AgentName] = ReservationHolder{
				AgentName:  right.AgentName,
				ReservedAt: right.CreatedTS.Time,
				ExpiresAt:  right.ExpiresTS.Time,
				Reason:     right.Reason,
			}
		}
	}

	conflicts := make([]ReservationConflict, 0, len(groups))
	for _, group := range groups {
		conflict := ReservationConflict{
			ID:         group.pattern,
			Pattern:    group.pattern,
			DetectedAt: now,
		}
		for _, holder := range group.holders {
			conflict.Holders = append(conflict.Holders, holder)
		}
		sort.Slice(conflict.Holders, func(i, j int) bool {
			return conflict.Holders[i].AgentName < conflict.Holders[j].AgentName
		})
		conflicts = append(conflicts, conflict)
	}

	sort.Slice(conflicts, func(i, j int) bool {
		return conflicts[i].Pattern < conflicts[j].Pattern
	})
	return conflicts
}

func normalizeConflictPattern(a, b string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return a
	}
	if a > b {
		a, b = b, a
	}
	return a + " <-> " + b
}

func readyItems(summary *bv.BeadsSummary) []bv.BeadPreview {
	if summary == nil {
		return nil
	}
	return summary.ReadyPreview
}

func inProgressItems(summary *bv.BeadsSummary) []bv.BeadInProgress {
	if summary == nil {
		return nil
	}
	return summary.InProgressList
}

func latestHandoff(projectDir, sessionName string) (*handoff.Handoff, error) {
	reader := handoffReaderForProject(projectDir)
	if session := strings.TrimSpace(sessionName); session != "" {
		h, _, err := reader.FindLatest(session)
		return h, err
	}
	h, _, err := reader.FindLatestAny()
	return h, err
}

func handoffReaderForProject(projectDir string) *handoff.Reader {
	return handoff.NewReader(projectDir)
}

func parsePriorityLabel(label string) int {
	label = strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(label), "P"))
	if label == "" {
		return 0
	}
	value, err := strconv.Atoi(label)
	if err != nil {
		return 0
	}
	return value
}

func floatPointer(v float64) *float64 {
	if v == 0 {
		return nil
	}
	return &v
}

func coordinationProblemRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case string(SeverityCritical):
		return 4
	case string(SeverityError):
		return 3
	case string(SeverityWarning):
		return 2
	default:
		return 1
	}
}

func holderNames(holders []ReservationHolder) []string {
	names := make([]string, 0, len(holders))
	for _, holder := range holders {
		if strings.TrimSpace(holder.AgentName) == "" {
			continue
		}
		names = append(names, holder.AgentName)
	}
	sort.Strings(names)
	return names
}

func busyMailAgents(byAgent map[string]AgentMailStats, keep func(AgentMailStats) bool) []string {
	agents := make([]string, 0, len(byAgent))
	for agent, stats := range byAgent {
		if keep(stats) {
			agents = append(agents, agent)
		}
	}
	sort.Strings(agents)
	return agents
}

func nonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out = append(out, value)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseTimestamp(value string) time.Time {
	if strings.TrimSpace(value) == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}
