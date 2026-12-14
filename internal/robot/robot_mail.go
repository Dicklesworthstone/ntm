package robot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// MailOptions configures the GetMail operation.
type MailOptions struct {
	Session    string
	ProjectKey string
}

// MailOutput represents the output for --robot-mail.
type MailOutput struct {
	RobotResponse
	GeneratedAt  time.Time                   `json:"generated_at"`
	Session      string                      `json:"session,omitempty"`
	ProjectKey   string                      `json:"project_key"`
	Available    bool                        `json:"available"`
	ServerURL    string                      `json:"server_url,omitempty"`
	SessionAgent *agentmail.SessionAgentInfo `json:"session_agent,omitempty"`
	// agents is a required array: it is always present, and empty means
	// "checked, found none" rather than "did not check". Never omitempty.
	Agents           []AgentMailAgent       `json:"agents"`
	UnmappedAgents   []AgentMailAgent       `json:"unmapped_agents,omitempty"`
	Messages         AgentMailMessageCounts `json:"messages,omitempty"`
	FileReservations []AgentMailReservation `json:"file_reservations,omitempty"`
	Conflicts        []AgentMailConflict    `json:"conflicts,omitempty"`
	Warnings         []string               `json:"warnings,omitempty"`
}

// GetMail returns detailed Agent Mail state for AI orchestrators.
// This function returns the data struct directly, enabling CLI/REST parity.
func GetMail(opts MailOptions) (*MailOutput, error) {
	projectKey := opts.ProjectKey
	if cwdProject := util.ResolveProjectDir(""); cwdProject != "" {
		projectKey = util.BestProjectDir(projectKey, cwdProject)
	}

	sessionAgent, err := func() (*agentmail.SessionAgentInfo, error) {
		if opts.Session == "" {
			return nil, nil
		}
		return agentmail.LoadBestSessionAgent(opts.Session, projectKey)
	}()
	if err != nil {
		return nil, err
	}
	if sessionAgent != nil {
		resolvedProjectKey := util.BestProjectDir(projectKey, sessionAgent.ProjectKey)
		if resolvedProjectKey == "" {
			resolvedProjectKey = projectKey
		}
		if strings.TrimSpace(sessionAgent.ProjectKey) != "" && filepath.Clean(sessionAgent.ProjectKey) != filepath.Clean(resolvedProjectKey) {
			sessionAgent = nil
		}
		projectKey = resolvedProjectKey
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	client := agentmail.NewClient(agentmail.WithProjectKey(projectKey))
	serverURL := client.BaseURL()

	output := &MailOutput{
		RobotResponse: NewRobotResponse(true),
		GeneratedAt:   time.Now().UTC(),
		Session:       opts.Session,
		ProjectKey:    projectKey,
		Available:     false,
		ServerURL:     serverURL,
		SessionAgent:  sessionAgent,
		// Initialized here so the unavailable-server return below still carries
		// the required agents array as [].
		Agents:   []AgentMailAgent{},
		Messages: AgentMailMessageCounts{LimitPerInbox: 50},
	}

	if !client.IsAvailableContext(ctx) {
		return output, nil
	}
	output.Available = true

	// Ensure project exists
	if _, err := ensureProjectWithRetry(ctx, client, projectKey); err != nil {
		return mailReadFailed(output, "ensure_project", err), nil
	}

	agents, err := client.ListProjectAgents(ctx, projectKey)
	if err != nil {
		return mailReadFailed(output, "list_agents", err), nil
	}

	agentByName := make(map[string]AgentMailAgent, len(agents))
	output.Messages.Complete = true
	var inboxErr error
	failed := 0

	// Gather per-agent mail counts (best-effort).
	for _, a := range agents {
		if a.Name == "HumanOverseer" {
			continue
		}
		entry := AgentMailAgent{AgentName: a.Name, Program: a.Program, Model: a.Model, LastActiveTs: a.LastActiveTS.Time}
		tally, err := getInboxTally(ctx, client, projectKey, a.Name, output.Messages.LimitPerInbox)
		if err != nil {
			failed++
			entry.InboxError = err.Error()
			output.Messages.Complete = false
			if inboxErr == nil || agentmail.IsUnauthorized(err) {
				inboxErr = fmt.Errorf("%s: %w", a.Name, err)
			}
		} else {
			entry.InboxObserved = true
			entry.UnreadCount = tally.Unread
			entry.UrgentCount = tally.Urgent
			output.Messages.Total += tally.Total
			output.Messages.Unread += tally.Unread
			output.Messages.Urgent += tally.Urgent
			output.Messages.PendingAck += tally.PendingAck
			output.Messages.AckUnknown += tally.AckUnknown
			if tally.Total == output.Messages.LimitPerInbox {
				output.Messages.Complete = false
			}
		}
		agentByName[a.Name] = entry
	}
	if inboxErr != nil {
		mailReadFailed(output, fmt.Sprintf("fetch_inbox for %d recipient(s)", failed), inboxErr)
	}

	// Best-effort pane mapping when a session is provided and tmux is available.
	assigned := make(map[string]bool)
	if opts.Session != "" && tmux.IsInstalled() {
		sessions, err := tmux.ListSessionsContext(ctx)
		roster := newProjectPaneRoster(projectKey, sessions, agents)
		if err != nil {
			output.Warnings = append(output.Warnings, fmt.Sprintf("list sessions for mail: %v", err))
		}
		if _, belongs := roster.sessions[opts.Session]; belongs {
			panes, err := tmux.GetPanesContext(ctx, opts.Session)
			if err != nil {
				output.Warnings = append(output.Warnings, fmt.Sprintf("list panes for mail: %v", err))
			}
			mapping := roster.forSession(opts.Session, panes)
			paneInfos := parseNTMPanes(panes)

			// Collect and sort all pane types found
			var paneTypes []string
			for t := range paneInfos {
				paneTypes = append(paneTypes, t)
			}
			sort.Strings(paneTypes)

			for _, paneType := range paneTypes {
				for _, pane := range paneInfos[paneType] {
					var entry AgentMailAgent
					if agentName, ok := mapping[pane.Key]; ok {
						assigned[agentName] = true
						entry = agentByName[agentName]
					}
					entry.Pane = pane.Label
					output.Agents = append(output.Agents, entry)
				}
			}
		}
	}

	// If no panes were added (no session context), fall back to listing agents as-is.
	if len(output.Agents) == 0 {
		for _, a := range agents {
			if a.Name == "HumanOverseer" {
				continue
			}
			output.Agents = append(output.Agents, agentByName[a.Name])
		}
	} else {
		// Include any registered agents that we couldn't map to panes.
		for _, a := range agents {
			if a.Name == "HumanOverseer" {
				continue
			}
			if (a.Program == "ntm" && agentByName[a.Name].InboxError == "") || assigned[a.Name] {
				continue
			}
			output.UnmappedAgents = append(output.UnmappedAgents, agentByName[a.Name])
		}
	}

	reservations, err := client.ListReservations(ctx, projectKey, "", true)
	if err == nil {
		output.FileReservations = summarizeReservations(reservations)
		output.Conflicts = detectReservationConflicts(reservations, projectKey, time.Now())
	} else {
		output.Warnings = append(output.Warnings, fmt.Sprintf("list_reservations failed: %v", err))
	}

	return output, nil
}

// mailReadFailed marks output failed when the project's agents could not be
// read: success with an empty agents array would claim the server has none.
func mailReadFailed(output *MailOutput, step string, err error) *MailOutput {
	code, hint := ErrCodeInternalError, "Check the Agent Mail server's health and logs"
	if agentmail.IsUnauthorized(err) {
		code, hint = ErrCodePermissionDenied, "Set [agent_mail] token or AGENT_MAIL_TOKEN to the bearer token the Agent Mail server requires"
	}
	output.RobotResponse = NewErrorResponse(fmt.Errorf("%s failed: %w", step, err), code, hint)
	return output
}

// PrintMail outputs detailed Agent Mail state for AI orchestrators.
// This is a thin wrapper around GetMail() for CLI output.
func PrintMail(sessionName, projectKey string) error {
	output, err := GetMail(MailOptions{
		Session:    sessionName,
		ProjectKey: projectKey,
	})
	if err != nil {
		return err
	}
	return encodeTerminalRobotOutput(output, output.RobotResponse, "robot mail failed")
}

// AgentMailAgent is a per-agent view for --robot-mail.
type AgentMailAgent struct {
	Pane          string    `json:"pane,omitempty"`
	AgentName     string    `json:"agent_name,omitempty"`
	Program       string    `json:"program,omitempty"`
	Model         string    `json:"model,omitempty"`
	UnreadCount   int       `json:"unread_count,omitempty"`
	UrgentCount   int       `json:"urgent_count,omitempty"`
	InboxObserved bool      `json:"inbox_observed"`
	InboxError    string    `json:"inbox_error,omitempty"`
	LastActiveTs  time.Time `json:"last_active_ts,omitempty"`
}

type AgentMailMessageCounts struct {
	Total      int `json:"total"`
	Unread     int `json:"unread"`
	Urgent     int `json:"urgent"`
	PendingAck int `json:"pending_ack"`
	// AckUnknown counts read ack-required messages whose acknowledgement the
	// server could not report (agentmail InboxMessage.AckStateUnknown: the
	// Python server's ack-required view could not be read or does not reach
	// them). PendingAck excludes them, as the status sweep and commit-ready
	// do.
	AckUnknown    int  `json:"ack_unknown,omitempty"`
	Complete      bool `json:"complete"`
	LimitPerInbox int  `json:"limit_per_inbox"`
}

type AgentMailReservation struct {
	ID        int    `json:"id"`
	Pattern   string `json:"pattern"`
	Agent     string `json:"agent"`
	Exclusive bool   `json:"exclusive"`
	// ExpiresInSeconds is the time left, 0 once expired. It is omitted, and
	// NoExpiry set, for a reservation listed with no expiry, which holds its
	// paths until released (agentmail FileReservation.ActiveAt).
	ExpiresInSeconds *int   `json:"expires_in_seconds,omitempty"`
	NoExpiry         bool   `json:"no_expiry,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

type AgentMailConflict struct {
	Pattern string   `json:"pattern"`
	Holders []string `json:"holders"`
}

type inboxTally struct {
	Total      int
	Unread     int
	Urgent     int
	PendingAck int
	AckUnknown int
}

// ackCounts counts msgs' pending acknowledgements and those whose
// acknowledgement the server could not report, which are not pending
// (agentmail InboxMessage.AckStateUnknown).
func ackCounts(msgs []agentmail.InboxMessage) (pending, unknown int) {
	for _, msg := range msgs {
		switch {
		case msg.AckStateUnknown():
			unknown++
		case msg.PendingAck():
			pending++
		}
	}
	return pending, unknown
}

func readRobotInboxPage(ctx context.Context, client *agentmail.Client, projectKey, agentName string, limit int) ([]agentmail.InboxMessage, error) {
	msgs, err := client.FetchInbox(ctx, agentmail.FetchInboxOptions{
		ProjectKey:    projectKey,
		AgentName:     agentName,
		UrgentOnly:    false,
		Limit:         limit,
		IncludeBodies: false,
	})
	if err != nil {
		return nil, err
	}
	if len(msgs) > limit {
		return nil, fmt.Errorf("inbox returned %d messages for a limit of %d", len(msgs), limit)
	}
	seen := make(map[int]bool, len(msgs))
	for i, msg := range msgs {
		if msg.ID <= 0 || seen[msg.ID] {
			return nil, fmt.Errorf("inbox entry %d has missing or repeated message ID %d", i+1, msg.ID)
		}
		seen[msg.ID] = true
	}
	return msgs, nil
}

func getInboxTally(ctx context.Context, client *agentmail.Client, projectKey, agentName string, limit int) (inboxTally, error) {
	msgs, err := readRobotInboxPage(ctx, client, projectKey, agentName, limit)
	if err != nil {
		return inboxTally{}, err
	}

	tally := inboxTally{Total: len(msgs)}
	tally.PendingAck, tally.AckUnknown = ackCounts(msgs)
	for _, msg := range msgs {
		if !isUnreadInboxMessage(msg) {
			continue
		}
		tally.Unread++
		if strings.EqualFold(msg.Importance, "urgent") {
			tally.Urgent++
		}
	}
	return tally, nil
}

type ntmPaneInfo struct {
	Key         string
	Label       string
	Type        string
	Index       int
	TmuxIndex   int
	WindowIndex int // tmux window index of the pane (for round-trippable W.P addresses, #172)
	Variant     string
}

func parseNTMPanes(panes []tmux.Pane) map[string][]ntmPaneInfo {
	out := make(map[string][]ntmPaneInfo)

	for _, p := range panes {
		if p.IsServicePane() {
			continue
		}
		// Use the NTM-specific index parsed by the tmux package
		// This avoids duplicate regex parsing and ensures consistency
		idx := p.NTMIndex
		if idx == 0 && p.Type == "user" {
			// Skip user pane or panes that didn't parse correctly
			// Note: parseAgentFromTitle returns 0 if no match.
			// But for valid NTM panes, index should be > 0 (e.g. cc_1)
			// User pane might be user_0 or just user?
			// Let's check tmux.parseAgentFromTitle logic: matches[2] is the index group.
			// "session__cc_1" -> index 1.
			// "session__user" -> no match for regex which expects _\d+
			// So if NTMIndex is 0, it's not a standard numbered agent pane.
			continue
		}

		// Convert AgentType to string for map key
		typ := string(p.Type)
		key := p.ID
		if key == "" {
			key = fmt.Sprintf("%s:%d:%d", typ, idx, p.Index)
		}

		out[typ] = append(out[typ], ntmPaneInfo{
			Key:         key,
			Label:       fmt.Sprintf("%s_%d", typ, idx),
			Type:        typ,
			Index:       idx,
			TmuxIndex:   p.Index,
			WindowIndex: p.WindowIndex,
			Variant:     p.Variant,
		})
	}

	for typ := range out {
		sort.SliceStable(out[typ], func(i, j int) bool { return out[typ][i].Index < out[typ][j].Index })
	}
	return out
}

func groupAgentsByType(agents []agentmail.Agent) map[string][]agentmail.Agent {
	out := make(map[string][]agentmail.Agent)

	for _, a := range agents {
		if a.Program == "" || a.Program == "ntm" {
			continue
		}
		typ := agentTypeFromProgram(a.Program)
		if typ == "" {
			continue
		}
		out[typ] = append(out[typ], a)
	}

	for typ := range out {
		sort.SliceStable(out[typ], func(i, j int) bool { return out[typ][i].InceptionTS.Before(out[typ][j].InceptionTS.Time) })
	}
	return out
}

func agentTypeFromProgram(program string) string {
	p := strings.ToLower(strings.TrimSpace(program))
	switch {
	case strings.Contains(p, "claude"):
		return "cc"
	case strings.Contains(p, "codex"):
		return "cod"
	case strings.Contains(p, "antigravity") || p == "agy":
		return "agy"
	case strings.Contains(p, "gemini"):
		return "gmi"
	case strings.Contains(p, "grok"):
		return "grok"
	case strings.Contains(p, "opencode") || p == "oc":
		return "oc"
	case strings.Contains(p, "oh-my-pi") || p == "omp":
		return "omp"
	case p == "pi" || strings.HasPrefix(p, "pi-") || strings.HasPrefix(p, "pi "):
		return "pi"
	case strings.Contains(p, "cursor"):
		return "cursor"
	case strings.Contains(p, "windsurf"):
		return "windsurf"
	case strings.Contains(p, "aider"):
		return "aider"
	case strings.Contains(p, "ollama"):
		return "ollama"
	default:
		return p
	}
}

func normalizedProgramType(program string) string {
	switch agentTypeFromProgram(program) {
	case "cc":
		return "claude"
	case "cod":
		return "codex"
	case "gmi":
		return "gemini"
	case "agy":
		return "antigravity"
	case "grok":
		return "grok"
	case "oc":
		return "oc"
	case "omp":
		return "omp"
	case "pi":
		return "pi"
	case "cursor":
		return "cursor"
	case "windsurf":
		return "windsurf"
	case "aider":
		return "aider"
	case "ollama":
		return "ollama"
	case "user":
		return "user"
	default:
		return "unknown"
	}
}

func assignAgentsToPanes(panes []ntmPaneInfo, agents []agentmail.Agent) map[string]string {
	assigned := make(map[string]bool)
	mapping := make(map[string]string)

	// Create a copy of panes to sort without affecting the caller
	sortedPanes := make([]ntmPaneInfo, len(panes))
	copy(sortedPanes, panes)

	// Prioritize panes with variants (more specific requirements)
	sort.SliceStable(sortedPanes, func(i, j int) bool {
		hasVarI := sortedPanes[i].Variant != ""
		hasVarJ := sortedPanes[j].Variant != ""
		if hasVarI && !hasVarJ {
			return true
		}
		if !hasVarI && hasVarJ {
			return false
		}
		return sortedPanes[i].Index < sortedPanes[j].Index
	})

	for _, pane := range sortedPanes {
		bestIdx := -1
		bestScore := -1

		for i, a := range agents {
			if assigned[a.Name] {
				continue
			}
			score := 0
			if pane.Variant != "" {
				v := strings.ToLower(pane.Variant)
				if strings.Contains(strings.ToLower(a.Model), v) {
					score = 2
				} else if strings.Contains(strings.ToLower(a.TaskDescription), v) {
					score = 1
				}
			}
			if bestIdx == -1 || score > bestScore {
				bestIdx = i
				bestScore = score
			}
		}

		if bestIdx == -1 {
			continue
		}
		if bestIdx >= len(agents) {
			continue
		}

		chosen := agents[bestIdx]
		mapping[pane.Key] = chosen.Name
		assigned[chosen.Name] = true
	}

	return mapping
}

func summarizeReservations(reservations []agentmail.FileReservation) []AgentMailReservation {
	now := time.Now()
	out := make([]AgentMailReservation, 0, len(reservations))
	for _, r := range reservations {
		summary := AgentMailReservation{
			ID:        r.ID,
			Pattern:   r.PathPattern,
			Agent:     r.AgentName,
			Exclusive: r.Exclusive,
			Reason:    r.Reason,
		}
		if r.ExpiresTS.Time.IsZero() {
			summary.NoExpiry = true
		} else {
			expiresIn := max(int(r.ExpiresTS.Sub(now).Seconds()), 0)
			summary.ExpiresInSeconds = &expiresIn
		}
		out = append(out, summary)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].Pattern < out[j].Pattern
	})
	return out
}

// detectReservationConflicts groups the reservations of the project
// projectKey that are active at now and contend, with the liveness
// (FileReservation.ActiveAt) and overlap (agentmail.ReservationsConflict)
// rules every reservation surface shares.
func detectReservationConflicts(reservations []agentmail.FileReservation, projectKey string, now time.Time) []AgentMailConflict {
	type conflictState struct {
		holders map[string]bool
	}
	byPattern := make(map[string]*conflictState)
	for i := 0; i < len(reservations); i++ {
		for j := i + 1; j < len(reservations); j++ {
			a := reservations[i]
			b := reservations[j]
			if !a.ActiveAt(now) || !b.ActiveAt(now) {
				continue
			}
			if !agentmail.ReservationsConflict(a, b, projectKey) {
				continue
			}

			pattern := normalizeConflictPattern(a.PathPattern, b.PathPattern)
			state := byPattern[pattern]
			if state == nil {
				state = &conflictState{holders: make(map[string]bool)}
				byPattern[pattern] = state
			}
			state.holders[a.AgentName] = true
			state.holders[b.AgentName] = true
		}
	}

	var conflicts []AgentMailConflict
	for pattern, state := range byPattern {
		if len(state.holders) <= 1 {
			continue
		}
		var holders []string
		for name := range state.holders {
			holders = append(holders, name)
		}
		sort.Strings(holders)
		conflicts = append(conflicts, AgentMailConflict{Pattern: pattern, Holders: holders})
	}
	sort.SliceStable(conflicts, func(i, j int) bool { return conflicts[i].Pattern < conflicts[j].Pattern })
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

// fetchAgentMailData retrieves Agent Mail state for the project.
// Returns the summary, raw agent list, and per-agent stats map.
func fetchAgentMailData(projectKey string) (*SnapshotAgentMail, []agentmail.Agent, map[string]SnapshotAgentMailStats) {
	return fetchAgentMailDataContext(context.Background(), projectKey)
}

func fetchAgentMailDataContext(parent context.Context, projectKey string) (*SnapshotAgentMail, []agentmail.Agent, map[string]SnapshotAgentMailStats) {
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		return nil, nil, nil
	}
	// The tmux projection is a second, independent inbox reader. It must
	// respect the same merged Agent Mail opt-out as the work adapter, before
	// even probing the server (ntm#399).
	mailCfg, err := config.LoadMerged(projectKey, config.DefaultPath())
	if err != nil || !mailCfg.AgentMail.Enabled {
		return nil, nil, nil
	}
	opts := []agentmail.Option{agentmail.WithProjectKey(projectKey)}
	opts = append(opts, agentmail.ConfigOptions(mailCfg.AgentMail.URL, mailCfg.AgentMail.Token)...)
	client := agentmail.NewClient(opts...)

	if !client.IsAvailableContext(parent) {
		return nil, nil, nil
	}

	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	// Ensure project exists
	if _, err := ensureProjectWithRetry(ctx, client, projectKey); err != nil {
		if isAgentMailDBLockError(err) {
			return &SnapshotAgentMail{
				Available: true,
				Reason:    "temporarily unavailable: Agent Mail resource busy",
				Project:   projectKey,
			}, nil, nil
		}
		return &SnapshotAgentMail{
			Available: true,
			Reason:    fmt.Sprintf("ensure_project failed: %v", err),
			Project:   projectKey,
		}, nil, nil
	}

	agents, err := client.ListProjectAgents(ctx, projectKey)
	if err != nil {
		if isAgentMailDBLockError(err) {
			return &SnapshotAgentMail{
				Available: true,
				Reason:    "temporarily unavailable: Agent Mail resource busy",
				Project:   projectKey,
			}, nil, nil
		}
		return &SnapshotAgentMail{
			Available: true,
			Reason:    fmt.Sprintf("list_agents failed: %v", err),
			Project:   projectKey,
		}, nil, nil
	}

	summary := &SnapshotAgentMail{
		Available:     true,
		Project:       projectKey,
		Agents:        make(map[string]SnapshotAgentMailStats),
		Complete:      true,
		LimitPerInbox: 25,
	}
	statsMap := make(map[string]SnapshotAgentMailStats)

	// Keep the full identity roster for pane-name mapping below, but never
	// query every historical inbox while refreshing a status projection.
	// Totals are explicitly marked partial when identities are excluded.
	selected, excluded := agentmail.StatusInboxAgents(agents, time.Now())
	if excluded > 0 {
		summary.Complete = false
		summary.Reason = fmt.Sprintf("agent mail inbox summary scoped to %d of %d registered agents",
			len(selected), len(selected)+excluded)
	}
	threadSet := make(map[string]struct{})
	for _, agent := range selected {
		inbox, err := readRobotInboxPage(ctx, client, projectKey, agent.Name, summary.LimitPerInbox)
		if err != nil {
			summary.Complete = false
			if summary.InboxErrors == nil {
				summary.InboxErrors = make(map[string]string)
			}
			summary.InboxErrors[agent.Name] = err.Error()
			continue
		}
		if len(inbox) == summary.LimitPerInbox {
			summary.Complete = false
		}
		unread := 0
		pendingAck, ackUnknown := ackCounts(inbox)
		for _, msg := range inbox {
			if !isUnreadInboxMessage(msg) {
				continue
			}
			unread++
			threadKey := inboxThreadKey(msg)
			threadSet[threadKey] = struct{}{}
		}
		summary.TotalUnread += unread
		stats := SnapshotAgentMailStats{
			Unread:     unread,
			PendingAck: pendingAck,
			AckUnknown: ackUnknown,
		}
		summary.Agents[agent.Name] = stats
		statsMap[agent.Name] = stats
	}

	if len(threadSet) > 0 {
		summary.ThreadsKnown = len(threadSet)
	}

	return summary, agents, statsMap
}

// resolveAgentsForSession maps stable pane identifiers to agent names for a specific session.
func resolveAgentsForSession(panes []tmux.Pane, mailAgents []agentmail.Agent) map[string]string {
	if len(mailAgents) == 0 || len(panes) == 0 {
		return nil
	}

	paneInfos := parseNTMPanes(panes)
	agentsByType := groupAgentsByType(mailAgents)
	mapping := make(map[string]string)

	for paneType, info := range paneInfos {
		if agents, ok := agentsByType[paneType]; ok {
			typeMapping := assignAgentsToPanes(info, agents)
			for k, v := range typeMapping {
				mapping[k] = v
			}
		}
	}

	return mapping
}

// A mail roster describes one project. Only bind it to sessions whose
// launch directories identify that project; the global tmux listing also
// contains panes belonging to unrelated projects.
type projectPaneRoster struct {
	project  string
	sessions map[string]bool
	agents   []agentmail.Agent
	names    map[string]bool
}

func newProjectPaneRoster(project string, sessions []tmux.Session, agents []agentmail.Agent) projectPaneRoster {
	r := projectPaneRoster{project: project, agents: agents, sessions: make(map[string]bool), names: make(map[string]bool)}
	if !filepath.IsAbs(project) || tmux.DefaultClient.Remote != "" {
		return r
	}
	for _, session := range sessions {
		if agentmail.ProjectKeysEquivalent(project, session.Directory) {
			r.sessions[session.Name] = true
		}
	}
	for _, agent := range agents {
		r.names[agent.Name] = true
	}
	return r
}

func (r projectPaneRoster) forSession(name string, panes []tmux.Pane) map[string]string {
	return r.bindSession(name, panes, true)
}

func (r projectPaneRoster) bindSession(name string, panes []tmux.Pane, allowLegacy bool) map[string]string {
	if !r.sessions[name] || len(r.names) == 0 || len(panes) == 0 {
		return nil
	}
	registry, err := agentmail.LoadSessionAgentRegistry(name, r.project)
	if err != nil {
		return nil
	}
	if registry == nil {
		// Older, unmanaged sessions have only type/model hints. These
		// cannot disambiguate two sessions sharing the same project roster.
		if allowLegacy && len(r.sessions) == 1 {
			return resolveAgentsForSession(panes, r.agents)
		}
		return nil
	}
	if registry.SessionName != name {
		return nil
	}
	bound := make(map[string]string)
	for _, pane := range panes {
		agent, ok := registry.GetAgentByID(pane.ID)
		if !ok || !r.names[agent] || pane.IsServicePane() {
			continue
		}
		pid := registry.PanePID(pane.ID)
		if pid > 0 && pid == pane.PID {
			bound[pane.ID] = agent
		} else if pid == 0 {
			// Old registries can still have a newer, process-bound receipt.
			obs := agentmail.ObservePaneIdentity([]string{r.project}, pane.ID)
			state, verified, _ := obs.Compare(agent, agentmail.PaneBindingFacts{SessionName: name, PaneID: pane.ID, PanePID: pane.PID})
			if state == agentmail.PaneObservationMatched && verified {
				bound[pane.ID] = agent
			}
		}
	}
	return bound
}

// ensureProjectWithRetry wraps EnsureProject with a small retry window for
// transient SQLite lock contention on the Agent Mail server.
func ensureProjectWithRetry(ctx context.Context, client *agentmail.Client, projectKey string) (*agentmail.Project, error) {
	const maxAttempts = 4 // Canonical default: config.RetryConfig.DB.MaxAttempts
	backoff := 100 * time.Millisecond

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		project, err := client.EnsureProject(ctx, projectKey)
		if err == nil {
			return project, nil
		}
		lastErr = err

		if !isAgentMailDBLockError(err) || attempt == maxAttempts {
			return nil, err
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-timer.C:
		}

		if backoff < time.Second {
			backoff *= 2
		}
	}

	return nil, lastErr
}

func isAgentMailDBLockError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database is busy") ||
		strings.Contains(msg, "resource busy")
}

func isUnreadInboxMessage(msg agentmail.InboxMessage) bool {
	return msg.ReadAt == nil
}

func inboxThreadKey(msg agentmail.InboxMessage) string {
	if msg.ThreadID != nil {
		if threadID := strings.TrimSpace(*msg.ThreadID); threadID != "" {
			return threadID
		}
	}
	return fmt.Sprintf("%d", msg.ID)
}

const (
	mailAttentionInboxLimit   = 100
	mailAttentionConcurrency  = 4
	mailAttentionInboxTimeout = 5 * time.Second
)

// AttentionMailRefresher observes a selected inbox and returns the verified
// project used for that read. Waiters use the same scope for replay and digest.
type AttentionMailRefresher func(context.Context, *AttentionFeed) (string, error)

// RefreshMailRecipientAttention observes an explicitly selected recipient,
// including standalone operators that are not bound to a managed tmux pane.
// It never registers identities, enumerates a roster, or marks messages read.
func RefreshMailRecipientAttention(ctx context.Context, feed *AttentionFeed, projectDir, recipient, globalConfigPath string) error {
	if ctx == nil || feed == nil {
		return errors.New("mail attention requires a context and attention feed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	project := canonicalAttentionProject(projectDir)
	recipient = strings.TrimSpace(recipient)
	if project == "" || recipient == "" {
		return errors.New("recipient mail attention requires a project and recipient")
	}
	mailCfg, err := config.LoadMerged(project, globalConfigPath)
	if err != nil {
		return fmt.Errorf("load mail attention configuration: %w", err)
	}
	if !mailCfg.AgentMail.Enabled {
		return nil
	}
	client := newMailAttentionClient(project, mailCfg)
	agentmail.HydrateClientTokensForProject(client, project)
	if err := agentmail.HydrateSessionAgentTokenForProject(ctx, client, project, recipient); err != nil {
		return fmt.Errorf("hydrate recipient mail identity: %w", err)
	}
	return refreshMailAttentionInboxes(ctx, feed, project, []string{recipient}, client.FetchInboxPage)
}

func newMailAttentionClient(project string, mailCfg *config.Config) *agentmail.Client {
	options := []agentmail.Option{agentmail.WithProjectKey(project)}
	// Project settings replace launch-directory defaults. Explicit environment
	// overrides retain the same precedence as other Agent Mail commands.
	if os.Getenv("AGENT_MAIL_URL") == "" {
		options = append(options, agentmail.WithBaseURL(agentmail.DefaultBaseURL))
	}
	if os.Getenv("AGENT_MAIL_TOKEN") == "" {
		options = append(options, agentmail.WithToken(""))
	}
	options = append(options, agentmail.ConfigOptions(mailCfg.AgentMail.URL, mailCfg.AgentMail.Token)...)
	return agentmail.NewClient(options...)
}

func attentionEventMatchesMailRecipient(event AttentionEvent, recipient, project string) bool {
	if recipient == "" || event.Category != EventCategoryMail {
		return true
	}
	project = canonicalAttentionProject(project)
	return project != "" &&
		strings.EqualFold(strings.TrimSpace(attentionStringDetail(event.Details, "to")), strings.TrimSpace(recipient)) &&
		canonicalAttentionProject(attentionStringDetail(event.Details, "project_dir")) == project
}

// RefreshMailAttention observes the resident session's inboxes without a TUI,
// coordinator action, or read receipt. Saved identities are reloaded each
// round so replacement panes and rotated registration tokens take effect.
func RefreshMailAttention(ctx context.Context, feed *AttentionFeed, projectDir, sessionName, globalConfigPath string) error {
	if ctx == nil || feed == nil {
		return errors.New("mail attention requires a context and attention feed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	project := canonicalAttentionProject(projectDir)
	if project == "" || strings.TrimSpace(sessionName) == "" {
		return errors.New("mail attention requires a project and session")
	}

	mailCfg, err := config.LoadMerged(project, globalConfigPath)
	if err != nil {
		return fmt.Errorf("load mail attention configuration: %w", err)
	}
	if !mailCfg.AgentMail.Enabled {
		return nil
	}

	registry, err := agentmail.LoadSessionAgentRegistry(sessionName, project)
	if err != nil {
		return fmt.Errorf("load mail attention registry: %w", err)
	}
	if registry != nil && registry.SessionName != sessionName {
		return errors.New("mail attention registry belongs to a different session")
	}
	sessionAgent, err := agentmail.LoadSessionAgent(sessionName, project)
	if err != nil {
		return fmt.Errorf("load mail attention coordinator: %w", err)
	}

	names := make(map[string]struct{})
	if registry != nil {
		topologyCtx, cancel := context.WithTimeout(ctx, mailAttentionInboxTimeout)
		panes, err := tmux.GetPanesContext(topologyCtx, sessionName)
		cancel()
		if err != nil {
			return fmt.Errorf("observe mail attention panes: %w", err)
		}
		for _, pane := range panes {
			name, ok := registry.GetAgentByID(pane.ID)
			name = strings.TrimSpace(name)
			if !ok || name == "" || pane.IsServicePane() {
				continue
			}
			pid := registry.PanePID(pane.ID)
			if pid > 0 && pid == pane.PID {
				names[name] = struct{}{}
			} else if pid == 0 {
				// An older registry needs a process-bound identity receipt;
				// a recycled physical pane ID alone does not prove ownership.
				observation := agentmail.ObservePaneIdentity([]string{project}, pane.ID)
				state, verified, _ := observation.Compare(name, agentmail.PaneBindingFacts{
					SessionName: sessionName, PaneID: pane.ID, PanePID: pane.PID,
				})
				if state == agentmail.PaneObservationMatched && verified {
					names[name] = struct{}{}
				}
			}
		}
	}
	if sessionAgent != nil {
		if name := strings.TrimSpace(sessionAgent.AgentName); name != "" {
			names[name] = struct{}{}
		}
	}
	if len(names) == 0 {
		return nil
	}

	client := newMailAttentionClient(project, mailCfg)
	if registry != nil {
		registry.HydrateClientTokens(client)
	}
	if sessionAgent != nil {
		client.SetRegistrationToken(project, sessionAgent.AgentName, sessionAgent.RegistrationToken)
	}
	recipients := make([]string, 0, len(names))
	for name := range names {
		recipients = append(recipients, name)
	}
	sort.Strings(recipients)

	return refreshMailAttentionInboxes(ctx, feed, project, recipients, client.FetchInboxPage)
}

// refreshMailAttentionInboxes publishes only positively observed unread or
// unacknowledged messages. A failed inbox does not silence other recipients,
// and a bounded page never asserts that unseen mail was read or acknowledged.
func refreshMailAttentionInboxes(
	ctx context.Context,
	feed *AttentionFeed,
	project string,
	recipients []string,
	fetch func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error),
) error {
	if ctx == nil || feed == nil || fetch == nil {
		return errors.New("mail attention requires a context, feed, and inbox reader")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	jobs := make(chan string, len(recipients))
	for _, name := range recipients {
		jobs <- name
	}
	close(jobs)
	failures := make(chan error, len(recipients))
	var workers sync.WaitGroup
	for i := 0; i < min(mailAttentionConcurrency, len(recipients)); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for name := range jobs {
				if ctx.Err() != nil {
					return
				}
				inboxCtx, cancel := context.WithTimeout(ctx, mailAttentionInboxTimeout)
				messages, err := readMailAttentionInbox(inboxCtx, project, name, fetch)
				cancel()

				// A bounded read may time out after returning useful headers.
				// Parent cancellation alone abandons their publication.
				if ctx.Err() != nil {
					return
				}
				var inboxErrors []error
				if err != nil {
					inboxErrors = append(inboxErrors, err)
				}
				for _, observed := range messages {
					if ctx.Err() != nil {
						return
					}
					msg := observed.message
					thread := ""
					if msg.ThreadID != nil {
						thread = *msg.ThreadID
					}
					if observed.unread {
						if _, err := feed.publishMailPending(project, msg.From, name, msg.Subject, msg.ID, thread); err != nil {
							inboxErrors = append(inboxErrors, fmt.Errorf("publish unread message %d: %w", msg.ID, err))
						}
					}
					if observed.ackPending {
						if _, err := feed.publishMailAckRequired(project, msg.From, name, msg.Subject, msg.ID, thread); err != nil {
							inboxErrors = append(inboxErrors, fmt.Errorf("publish acknowledgment for message %d: %w", msg.ID, err))
						}
					}
				}
				if err := errors.Join(inboxErrors...); err != nil {
					failures <- fmt.Errorf("observe inbox %s: %w", name, err)
				}
			}
		}()
	}
	workers.Wait()
	close(failures)

	var errs []error
	for err := range failures {
		errs = append(errs, err)
	}
	errs = append(errs, ctx.Err())
	return errors.Join(errs...)
}

// Ack-only views may omit read receipts even for already-read messages.
// Preserve the source's evidence instead of interpreting that omission as unread.
type mailAttentionMessage struct {
	message    agentmail.InboxMessage
	unread     bool
	ackPending bool
}

func readMailAttentionInbox(
	ctx context.Context,
	project, recipient string,
	fetch func(context.Context, agentmail.FetchInboxOptions) (*agentmail.InboxPage, error),
) ([]mailAttentionMessage, error) {
	opts := agentmail.FetchInboxOptions{
		ProjectKey: project, AgentName: recipient,
		Limit: mailAttentionInboxLimit, IncludeBodies: false,
	}
	recent, err := fetch(ctx, opts)
	if err != nil {
		return nil, err
	}
	messages := make(map[int]mailAttentionMessage)
	addPage := func(page *agentmail.InboxPage, readStateKnown bool) error {
		if page == nil || len(page.Messages) > mailAttentionInboxLimit {
			return errors.New("mail attention inbox returned an invalid page")
		}
		seen := make(map[int]bool, len(page.Messages))
		for _, msg := range page.Messages {
			if msg.ID <= 0 || seen[msg.ID] {
				return fmt.Errorf("mail attention inbox has missing or repeated message ID %d", msg.ID)
			}
			seen[msg.ID] = true
		}
		for _, msg := range page.Messages {
			observed, exists := messages[msg.ID]
			if readStateKnown || !exists {
				observed.message = msg
			} else {
				if observed.message.From == "" {
					observed.message.From = msg.From
				}
				if observed.message.Subject == "" {
					observed.message.Subject = msg.Subject
				}
				if observed.message.ThreadID == nil {
					observed.message.ThreadID = msg.ThreadID
				}
			}
			if readStateKnown {
				observed.unread = msg.ReadAt == nil || msg.ReadAt.Time.IsZero()
			} else if msg.ReadAt != nil && !msg.ReadAt.Time.IsZero() {
				observed.unread = false
				observed.message.ReadAt = msg.ReadAt
			}
			observed.ackPending = msg.PendingAck() && !msg.AckStateUnknown()
			messages[msg.ID] = observed
		}
		return nil
	}
	if err := addPage(recent, true); err != nil {
		return nil, err
	}

	var failures []error
	if recent.Truncated {
		// Recent headers include immediately pending acknowledgements even
		// after reading. Filtered pages also expose older unread mail and
		// overdue acknowledgements hidden behind a large handled history.
		for _, overdue := range []bool{false, true} {
			filtered := opts
			filtered.UnreadOnly = !overdue
			filtered.AckOverdueOnly = overdue
			page, err := fetch(ctx, filtered)
			if err == nil {
				err = addPage(page, !overdue)
			}
			if err != nil {
				failures = append(failures, err)
			}
		}
	}
	result := make([]mailAttentionMessage, 0, len(messages))
	for _, msg := range messages {
		result = append(result, msg)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].message.ID < result[j].message.ID })
	return result, errors.Join(failures...)
}
