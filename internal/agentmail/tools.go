package agentmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Dicklesworthstone/ntm/internal/reservationpath"
)

// statusInboxMaxAgents is the hard upper bound on inbox RPCs per status
// collection. Historical registered identities must never turn a periodic
// status/robot invocation into O(project lifetime) Agent Mail traffic.
const statusInboxMaxAgents = 32

const statusInboxRecentWindow = 24 * time.Hour

// StatusInboxAgents selects recently active Agent Mail identities for
// best-effort status enrichment. Agents without a last-active timestamp are
// eligible (older servers omit it), but the hard cap still applies. The
// returned excluded count lets callers disclose incomplete mail totals.
func StatusInboxAgents(agents []Agent, now time.Time) ([]Agent, int) {
	if now.IsZero() {
		now = time.Now()
	}
	candidates := make([]Agent, 0, len(agents))
	total := 0
	for _, agent := range agents {
		if agent.Name == "" || agent.Name == "HumanOverseer" {
			continue
		}
		total++
		if !agent.LastActiveTS.IsZero() && now.Sub(agent.LastActiveTS.Time) > statusInboxRecentWindow {
			continue
		}
		candidates = append(candidates, agent)
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if !a.LastActiveTS.Equal(b.LastActiveTS.Time) {
			return a.LastActiveTS.After(b.LastActiveTS.Time)
		}
		return a.Name < b.Name
	})
	if len(candidates) > statusInboxMaxAgents {
		candidates = candidates[:statusInboxMaxAgents]
	}
	return candidates, total - len(candidates)
}

// attachTokenFromField adds a cached token to an MCP tool arg map.
// Different Agent Mail tools use different token parameter names:
// send_message/reply_message and handshake welcome messages use sender_token;
// most agent-scoped reads and reservation tools use registration_token.
func (c *Client) attachTokenFromField(args map[string]interface{}, tokenField, agentField string) {
	if c == nil || args == nil {
		return
	}
	if _, ok := args[tokenField]; ok {
		return // caller supplied it explicitly; do not clobber
	}
	projectKey, _ := args["project_key"].(string)
	if projectKey == "" {
		projectKey, _ = args["human_key"].(string)
	}
	if projectKey == "" {
		return
	}
	agentName, _ := args[agentField].(string)
	if agentName == "" {
		return
	}
	if token := c.RegistrationToken(projectKey, agentName); token != "" {
		args[tokenField] = token
	}
}

func (c *Client) attachRegistrationToken(args map[string]interface{}) {
	c.attachTokenFromField(args, "registration_token", "agent_name")
}

func (c *Client) attachSenderToken(args map[string]interface{}) {
	c.attachTokenFromField(args, "sender_token", "sender_name")
}

// EnsureProject ensures a project exists for the given path.
func (c *Client) EnsureProject(ctx context.Context, projectKey string) (*Project, error) {
	args := map[string]interface{}{
		"human_key": projectKey,
	}

	// Use retry logic for project creation as it's often the first call made
	// by multiple agents starting simultaneously.
	result, err := c.callToolWithBusyRetry(ctx, "ensure_project", args, 3*time.Second, busyMaxRetries())
	if err != nil {
		return nil, err
	}

	var project Project
	if err := json.Unmarshal(result, &project); err != nil {
		return nil, NewAPIError("ensure_project", 0, err)
	}

	return &project, nil
}

// EnsureRegistrationProject verifies the scope before a launch publishes identities.
func (c *Client) EnsureRegistrationProject(ctx context.Context, projectKey string) (*Project, error) {
	project, err := c.EnsureProject(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(project.HumanKey) == "" || !ProjectKeysEquivalent(projectKey, project.HumanKey) {
		return nil, errors.New("Agent Mail returned a missing or different registration project")
	}
	return project, nil
}

// attachPaneBinding adds the caller's tmux pane id to a registration call's
// arguments when it is a bare %N address, which is the only shape the server's
// pane-binding contract accepts. Registration works without a pane binding, so
// an empty or non-bare id (a composite session:window:pane label, say) is
// simply omitted rather than failing the call.
func attachPaneBinding(args map[string]interface{}, paneID string) {
	if bare, ok := BareTmuxPaneID(paneID); ok {
		args["pane_id"] = bare
	}
}

// callRegistrationTool runs an identity registration tool call. Servers
// without the pane-binding contract — the Python Agent Mail server, whose
// strict argument validation answers "pane_id: Unexpected keyword argument" —
// reject the whole registration over the optional pane_id, leaving every
// spawned pane without an identity (GH #333). Registration works without a
// pane binding, so such a rejection is retried once without it.
func (c *Client) callRegistrationTool(ctx context.Context, toolName string, args map[string]interface{}) (json.RawMessage, error) {
	result, err := c.callToolWithBusyRetry(ctx, toolName, args, 3*time.Second, busyMaxRetries())
	if err == nil || !toolArgumentUnsupported(err, "pane_id") {
		return result, err
	}
	if _, bound := args["pane_id"]; !bound {
		return result, err
	}
	delete(args, "pane_id")
	return c.callToolWithBusyRetry(ctx, toolName, args, 3*time.Second, busyMaxRetries())
}

// toolArgumentUnsupported recognizes an explicit tool argument rejection.
func toolArgumentUnsupported(err error, field string) bool {
	var rejection *ToolRejectionError
	if !errors.As(err, &rejection) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, field) &&
		(strings.Contains(msg, "unexpected keyword") || strings.Contains(msg, "unexpected argument") ||
			strings.Contains(msg, "unknown argument") || strings.Contains(msg, "unknown field"))
}

// RegisterAgent registers an agent in a project.
func (c *Client) RegisterAgent(ctx context.Context, opts RegisterAgentOptions) (*Agent, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"program":     opts.Program,
		"model":       opts.Model,
	}
	if opts.Name != "" {
		args["name"] = opts.Name
	}
	if opts.TaskDescription != "" {
		args["task_description"] = opts.TaskDescription
	}
	attachPaneBinding(args, opts.PaneID)

	// Re-claim path: include the agent's registration token when known so
	// the server can authenticate us as the existing identity instead of
	// rejecting the call. New registrations leave it empty and the
	// server returns a fresh token in the response.
	c.attachTokenFromField(args, "registration_token", "name")

	result, err := c.callRegistrationTool(ctx, "register_agent", args)
	if err != nil {
		return nil, err
	}

	return c.readRegistrationReceipt("register_agent", opts, opts.Name, result)
}

// CreateAgentIdentity creates a new unique agent identity.
func (c *Client) CreateAgentIdentity(ctx context.Context, opts RegisterAgentOptions) (*Agent, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"program":     opts.Program,
		"model":       opts.Model,
	}
	if opts.Name != "" {
		args["name_hint"] = opts.Name
	}
	if opts.TaskDescription != "" {
		args["task_description"] = opts.TaskDescription
	}
	attachPaneBinding(args, opts.PaneID)

	result, err := c.callRegistrationTool(ctx, "create_agent_identity", args)
	if err != nil {
		return nil, err
	}

	// A create name is a hint; the server chooses the new identity.
	return c.readRegistrationReceipt("create_agent_identity", opts, "", result)
}

func (c *Client) readRegistrationReceipt(tool string, opts RegisterAgentOptions, requestedName string, result json.RawMessage) (*Agent, error) {
	var agent Agent
	if err := json.Unmarshal(result, &agent); err != nil {
		return nil, NewAPIError(tool, 0, err)
	}
	if strings.TrimSpace(agent.Name) == "" || (requestedName != "" && !strings.EqualFold(agent.Name, requestedName)) {
		return nil, NewAPIError(tool, 0, errors.New("missing or mismatched registered agent identity"))
	}
	if opts.ExpectedProjectID > 0 && agent.ProjectID != 0 && agent.ProjectID != opts.ExpectedProjectID {
		return nil, NewAPIError(tool, 0, errors.New("agent registered in a different project"))
	}
	c.rememberRegistrationToken(opts.ProjectKey, &agent)
	if requestedName != "" && requestedName != agent.Name && agent.RegistrationToken != "" {
		c.SetRegistrationToken(opts.ProjectKey, requestedName, agent.RegistrationToken)
	}
	return &agent, nil
}

// Whois retrieves agent profile details.
func (c *Client) Whois(ctx context.Context, projectKey, agentName string, includeRecentCommits bool) (*Agent, error) {
	args := map[string]interface{}{
		"project_key":            projectKey,
		"agent_name":             agentName,
		"include_recent_commits": includeRecentCommits,
	}

	result, err := c.callTool(ctx, "whois", args)
	if err != nil {
		return nil, err
	}

	var agent Agent
	if err := json.Unmarshal(result, &agent); err != nil {
		return nil, NewAPIError("whois", 0, err)
	}

	return &agent, nil
}

// SendMessage sends a message to one or more agents.
func (c *Client) SendMessage(ctx context.Context, opts SendMessageOptions) (*SendResult, error) {
	return c.SendSessionMessage(ctx, "", opts)
}

// SendSessionMessage sends as the session's coordinator. Another ntm process
// may have refreshed its registration. Only replay an explicitly refused send
// when the same session and project now hold a new token for the same sender.
func (c *Client) SendSessionMessage(ctx context.Context, session string, opts SendMessageOptions) (*SendResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"sender_name": opts.SenderName,
		"to":          opts.To,
		"subject":     opts.Subject,
		"body_md":     opts.BodyMD,
	}
	if len(opts.CC) > 0 {
		args["cc"] = opts.CC
	}
	if len(opts.BCC) > 0 {
		args["bcc"] = opts.BCC
	}
	if opts.Importance != "" {
		args["importance"] = opts.Importance
	}
	if opts.AckRequired {
		args["ack_required"] = true
	}
	if opts.ThreadID != "" {
		args["thread_id"] = opts.ThreadID
	}
	if opts.ConvertImages != nil {
		args["convert_images"] = *opts.ConvertImages
	}

	c.attachSenderToken(args)
	result, err := c.callTool(ctx, "send_message", args)
	if errors.Is(err, errSenderTokenMismatch) && session != "" && opts.ProjectKey != "" && ctx.Err() == nil {
		saved, loadErr := LoadSessionAgent(session, opts.ProjectKey)
		if loadErr == nil && saved != nil && saved.AgentName == opts.SenderName &&
			saved.RegistrationToken != "" && saved.RegistrationToken != args["sender_token"] {
			c.SetRegistrationToken(opts.ProjectKey, opts.SenderName, saved.RegistrationToken)
			args["sender_token"] = saved.RegistrationToken
			result, err = c.callTool(ctx, "send_message", args)
		}
	}
	if err != nil {
		return nil, err
	}

	var sendResult SendResult
	if err := json.Unmarshal(result, &sendResult); err != nil {
		return nil, NewAPIError("send_message", 0, err)
	}

	return &sendResult, nil
}

// ReplyMessage replies to an existing message.
func (c *Client) ReplyMessage(ctx context.Context, opts ReplyMessageOptions) (*Message, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"message_id":  opts.MessageID,
		"sender_name": opts.SenderName,
		"body_md":     opts.BodyMD,
	}
	if len(opts.To) > 0 {
		args["to"] = opts.To
	}
	if len(opts.CC) > 0 {
		args["cc"] = opts.CC
	}
	if len(opts.BCC) > 0 {
		args["bcc"] = opts.BCC
	}
	if opts.SubjectPrefix != "" {
		args["subject_prefix"] = opts.SubjectPrefix
	}

	c.attachSenderToken(args)
	result, err := c.callTool(ctx, "reply_message", args)
	if err != nil {
		return nil, err
	}

	var msg Message
	if err := json.Unmarshal(result, &msg); err != nil {
		return nil, NewAPIError("reply_message", 0, err)
	}

	return &msg, nil
}

// InboxScanLimit is the most messages one fetch_inbox call or inbox resource
// read returns: both Agent Mail servers clamp limit to 1000 (Rust
// tools/src/messaging.rs fetch_inbox; Python app.py _validate_limit, shared
// by the fetch_inbox tool and resource://inbox).
const InboxScanLimit = 1000

// defaultInboxLimit is both servers' page size when no limit is sent.
const defaultInboxLimit = 20

// inboxAckOverdueAfter is the age at which ack_overdue_only counts an
// unacknowledged ack-required message (Rust tools/src/messaging.rs
// FETCH_INBOX_ACK_OVERDUE_THRESHOLD_US).
const inboxAckOverdueAfter = 30 * time.Minute

// FetchInbox inspects messages. Read receipts are written by MarkMessageRead
// or AcknowledgeMessage, never as a side effect of polling a pane or dashboard.
// It returns FetchInboxPage's messages, except that a read-state filtered page
// that cannot be shown complete and is not full is an error: a caller that
// reads only a full page as possibly incomplete would take it as all the
// matching mail.
func (c *Client) FetchInbox(ctx context.Context, opts FetchInboxOptions) ([]InboxMessage, error) {
	page, err := c.FetchInboxPage(ctx, opts)
	if err != nil {
		return nil, err
	}
	if len(page.Messages) < inboxPageLimit(opts) {
		switch {
		case page.ScanCapReached:
			return nil, fmt.Errorf("fetch_inbox: the server cannot filter by read state, and the newest %d messages held only %d matches; older matching mail was not read", page.Scanned, len(page.Messages))
		case page.ScanTimedOut:
			return nil, fmt.Errorf("fetch_inbox: the server cannot filter by read state, and the scan of its newest %d messages did not finish in time; the newest %d held only %d matches", InboxScanLimit, page.Scanned, len(page.Messages))
		}
	}
	return page.Messages, nil
}

// inboxPageLimit is the page size a fetch with opts asks the server for.
func inboxPageLimit(opts FetchInboxOptions) int {
	if opts.Limit <= 0 {
		return defaultInboxLimit
	}
	return min(opts.Limit, InboxScanLimit)
}

// FetchInboxPage reads one page of an agent's inbox and reports whether more
// messages may match opts than it holds.
//
// A server without UnreadOnly or AckOverdueOnly (see FetchInboxOptions)
// answers with the newest messages in any read state, which fill a page with
// mail the agent already handled. Then the client applies the filters to that
// page, and when it is full without enough matches reads further. On the
// Python server it reads the view that holds the answer (pythonInboxView),
// one database query without the inbox resource's per-message git lookups;
// otherwise, or where that view cannot be read, it reads the newest
// InboxScanLimit messages, keeping the other options, and filters those. Only
// a read that reaches InboxScanLimit messages without reaching the end
// (ScanCapReached), or that ctx's deadline cuts short (ScanTimedOut: the
// first page's matches are returned, not an error), leaves the result short
// of proof.
//
// The Python server's inbox rows carry no acknowledgement state; it comes
// from that server's ack-required view (markInboxAcks), so PendingAck holds
// only for unacknowledged mail. Where the view cannot say, a read
// ack-required message is AckStateUnknown and the page AckStateUnavailable;
// AckOverdueOnly sets such messages aside in AckStateUnknownIDs rather than
// call them pending: no acknowledgement would ever clear them.
func (c *Client) FetchInboxPage(ctx context.Context, opts FetchInboxOptions) (*InboxPage, error) {
	limit := inboxPageLimit(opts)
	rows, source, err := c.fetchInboxRows(ctx, opts)
	if err != nil {
		return nil, err
	}
	if !source.acksReported {
		c.markInboxAcks(ctx, opts, rows)
	}
	page := &InboxPage{}
	defer page.noteAckState()
	if source.serverFiltered || (!opts.UnreadOnly && !opts.AckOverdueOnly) {
		page.Messages, page.Truncated = rows, len(rows) >= limit
		return page, nil
	}
	now := time.Now()
	read := limit
	matches, unknown := inboxReadStateMatches(rows, opts, now)
	if len(matches) < limit && len(rows) >= read && read < InboxScanLimit {
		if source.inboxResource {
			if view := c.pythonInboxView(ctx, opts, rows, now); view != nil {
				*page = *view
				return page, nil
			}
		}
		scan := opts
		scan.UnreadOnly, scan.AckOverdueOnly, scan.Limit = false, false, InboxScanLimit
		scanned, scanSource, err := c.fetchInboxRows(ctx, scan)
		switch {
		case err == nil:
			if !scanSource.acksReported {
				c.markInboxAcks(ctx, opts, scanned)
			}
			rows, read = scanned, InboxScanLimit
			matches, unknown = inboxReadStateMatches(rows, opts, now)
		case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || IsTimeout(err):
			page.ScanTimedOut = true
		default:
			return nil, err
		}
	}
	page.Messages, page.AckStateUnknownIDs, page.LocallyFiltered, page.Scanned = matches, unknown, true, len(rows)
	switch {
	case len(matches) >= limit:
		page.Messages, page.Truncated = matches[:limit], true
	case page.ScanTimedOut:
		page.Truncated = true
	case len(rows) >= read:
		page.Truncated, page.ScanCapReached = true, true
	}
	return page, nil
}

// inboxReadStateMatches applies the UnreadOnly and AckOverdueOnly filters to
// rows a server returned without them, as the Rust server applies them: both
// must hold. A message with no creation time is not shown to be younger than
// the overdue age, so it stays. AckOverdueOnly sets aside a message whose
// acknowledgement is unknown (InboxMessage.AckStateUnknown) and returns its
// ID (InboxPage.AckStateUnknownIDs).
func inboxReadStateMatches(rows []InboxMessage, opts FetchInboxOptions, now time.Time) ([]InboxMessage, []int) {
	matches := make([]InboxMessage, 0, len(rows))
	var unknown []int
	for _, msg := range rows {
		if opts.UnreadOnly && msg.isRead() {
			continue
		}
		if opts.AckOverdueOnly && (!msg.PendingAck() ||
			(!msg.CreatedTS.Time.IsZero() && now.Sub(msg.CreatedTS.Time) <= inboxAckOverdueAfter)) {
			continue
		}
		if opts.AckOverdueOnly && msg.AckStateUnknown() {
			unknown = append(unknown, msg.ID)
			continue
		}
		matches = append(matches, msg)
	}
	return matches, unknown
}

// pythonInboxView answers a read-state filtered page the Python server's
// inbox resource could not, its first page full without enough matches, from
// the view that holds the answer, or returns nil where no view applies or
// it cannot be read (the caller then scans). Both views are one database
// query, without the per-message git lookups that make the inbox resource's
// InboxScanLimit scan outlast a short deadline.
//
//   - UnreadOnly urgent mail: resource://views/urgent-unread/{agent}
//     (mcp_agent_mail app.py urgent_unread_view), urgent and high-importance
//     messages with no read receipt, newest first. It filters before its
//     limit since mcp_agent_mail 2c8e253 (May 2026), older than the read_at
//     its inbox rows report (e8701f3, August 2026), so a first page showing
//     a read message proves the view complete. It has no since_ts or bodies.
//   - AckOverdueOnly: the ack-required view (readAckRequiredView), every
//     unacknowledged message, filtered here by urgency, since_ts and age. Its
//     rows carry no read_at or sender; those of the first page's messages are
//     kept.
func (c *Client) pythonInboxView(ctx context.Context, opts FetchInboxOptions, first []InboxMessage, now time.Time) *InboxPage {
	limit := inboxPageLimit(opts)
	switch {
	case opts.UnreadOnly && !opts.AckOverdueOnly && opts.UrgentOnly && opts.SinceTS == nil && !opts.IncludeBodies &&
		slices.ContainsFunc(first, InboxMessage.isRead):
		view, err := c.readAgentResource(ctx, "views/urgent-unread", opts.ProjectKey, opts.AgentName,
			url.Values{"limit": {strconv.Itoa(limit)}})
		if err != nil || len(view.Messages) > limit || slices.ContainsFunc(view.Messages, func(msg InboxMessage) bool {
			return msg.isRead() || !urgentImportance(msg.Importance)
		}) {
			return nil
		}
		// Unread, so pending if ack-required: acknowledging marks a
		// message read there.
		return &InboxPage{Messages: view.Messages, Truncated: len(view.Messages) >= limit}
	case opts.AckOverdueOnly && !opts.UnreadOnly:
		view, err := c.readAckRequiredView(ctx, opts)
		if err != nil {
			return nil
		}
		firstRows := make(map[int]InboxMessage, len(first))
		for _, msg := range first {
			firstRows[msg.ID] = msg
		}
		matches := make([]InboxMessage, 0, len(view.rows))
		for _, msg := range view.rows {
			if (opts.UrgentOnly && !urgentImportance(msg.Importance)) ||
				(opts.SinceTS != nil && !msg.CreatedTS.After(*opts.SinceTS)) ||
				(!msg.CreatedTS.Time.IsZero() && now.Sub(msg.CreatedTS.Time) <= inboxAckOverdueAfter) {
				continue
			}
			if row, ok := firstRows[msg.ID]; ok {
				row.ack = ackReported // The view lists it: unacknowledged.
				msg = row
			}
			matches = append(matches, msg)
		}
		page := &InboxPage{Messages: matches, LocallyFiltered: true, Scanned: len(view.rows)}
		switch {
		case len(matches) >= limit:
			page.Messages, page.Truncated = matches[:limit], true
		case !view.complete:
			page.Truncated, page.ScanCapReached = true, true
		}
		return page
	}
	return nil
}

// urgentImportance reports whether importance is one urgent_only keeps.
func urgentImportance(importance string) bool {
	return importance == "urgent" || importance == "high"
}

// markInboxAcks gives rows that carry no acknowledgement state (the Python
// server's inbox resource) the state its ack-required view reports. An unread
// ack-required row needs none: acknowledging marks a message read there
// (app.py acknowledge_message sets read_ts and ack_ts), so it is pending. A
// read one is pending if the view lists it, acknowledged if the view would
// list it but does not, and AckStateUnknown otherwise, including when the
// view cannot be read. The view is read after the rows, so a row it omits had
// been acknowledged by then.
func (c *Client) markInboxAcks(ctx context.Context, opts FetchInboxOptions, rows []InboxMessage) {
	var view *ackRequiredView
	consulted := false
	for i := range rows {
		msg := &rows[i]
		if !msg.AckRequired || msg.acknowledgedAtReported() || !msg.isRead() {
			continue
		}
		if !consulted {
			consulted = true
			view, _ = c.readAckRequiredView(ctx, opts)
		}
		msg.ack = view.state(*msg)
	}
}

// ackRequiredView is the Python server's resource://views/ack-required/{agent}
// (mcp_agent_mail app.py ack_required_view): the agent's ack-required
// messages with no acknowledgement (ack_ts NULL), newest first, read up to
// InboxScanLimit, the server's limit cap. Its rows are the message fields
// (no read_at or sender name).
type ackRequiredView struct {
	rows    []InboxMessage
	pending map[int]bool
	// complete: fewer rows than were asked for, so it lists every
	// unacknowledged message.
	complete bool
}

func (c *Client) readAckRequiredView(ctx context.Context, opts FetchInboxOptions) (*ackRequiredView, error) {
	resource, err := c.readAgentResource(ctx, "views/ack-required", opts.ProjectKey, opts.AgentName,
		url.Values{"limit": {strconv.Itoa(InboxScanLimit)}})
	if err != nil {
		return nil, err
	}
	view := &ackRequiredView{rows: resource.Messages, pending: make(map[int]bool, len(resource.Messages)),
		complete: len(resource.Messages) < InboxScanLimit}
	for _, msg := range resource.Messages {
		if msg.ID <= 0 || view.pending[msg.ID] || !msg.AckRequired {
			return nil, fmt.Errorf("ack-required view row %d is not a distinct ack-required message", msg.ID)
		}
		view.pending[msg.ID] = true
	}
	return view, nil
}

// state is the acknowledgement of an ack-required message read before the
// view: unacknowledged when the view lists it; acknowledged when the view
// would list it but does not, because the view is complete or the message is
// newer than the oldest one it lists; unknown otherwise, or without a view.
func (v *ackRequiredView) state(msg InboxMessage) ackState {
	switch {
	case v == nil:
		return ackUnknown
	case v.pending[msg.ID]:
		return ackReported
	case v.complete || (len(v.rows) > 0 && msg.CreatedTS.After(v.rows[len(v.rows)-1].CreatedTS.Time)):
		return ackConfirmed
	}
	return ackUnknown
}

// inboxRowSource says what a fetchInboxRows page can show.
type inboxRowSource struct {
	// serverFiltered: the server applied the read-state filters asked for;
	// without them the rows are the unfiltered page, a superset.
	serverFiltered bool
	// acksReported: the rows carry acknowledgement state. The Python
	// server's inbox resource reports read_at only.
	acksReported bool
	// inboxResource: the rows are the Python server's inbox resource.
	inboxResource bool
}

// fetchInboxRows reads one page of rows and says what they can show.
func (c *Client) fetchInboxRows(ctx context.Context, opts FetchInboxOptions) ([]InboxMessage, inboxRowSource, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"agent_name":  opts.AgentName,
		"mark_read":   false,
	}
	if opts.UrgentOnly {
		args["urgent_only"] = true
	}
	if opts.UnreadOnly {
		args["unread_only"] = true
	}
	if opts.AckOverdueOnly {
		args["ack_overdue_only"] = true
	}
	if opts.SinceTS != nil {
		args["since_ts"] = opts.SinceTS.Format("2006-01-02T15:04:05Z07:00")
	}
	if opts.Limit > 0 {
		args["limit"] = opts.Limit
	}
	if opts.IncludeBodies {
		args["include_bodies"] = true
	}

	c.attachRegistrationToken(args)
	source := inboxRowSource{serverFiltered: true, acksReported: true}
	result, err := c.callTool(ctx, "fetch_inbox", args)
	for _, filter := range []string{"unread_only", "ack_overdue_only"} {
		if _, sent := args[filter]; sent && err != nil && toolArgumentUnsupported(err, filter) {
			// A server without the read-state filters answers the
			// unfiltered page, a superset; see FetchInboxPage.
			delete(args, "unread_only")
			delete(args, "ack_overdue_only")
			source.serverFiltered = false
			result, err = c.callTool(ctx, "fetch_inbox", args)
			break
		}
	}
	if err != nil && toolArgumentUnsupported(err, "mark_read") {
		// The Python server rejects the Rust peek option. Its inbox resource
		// preserves read state and leaves notification signals in place, but
		// has no read-state filters and reports no acknowledgements.
		inbox, err := c.readInboxResource(ctx, opts)
		if err != nil {
			return nil, inboxRowSource{}, err
		}
		return inbox.Messages, inboxRowSource{inboxResource: true}, nil
	}
	if err != nil {
		return nil, inboxRowSource{}, err
	}

	trimmed := bytes.TrimSpace(result)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, inboxRowSource{}, NewAPIError("fetch_inbox", 0, fmt.Errorf("unexpected null response"))
	}

	var wrapper struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(result, &wrapper); err == nil && len(bytes.TrimSpace(wrapper.Result)) > 0 {
		rawMessages := bytes.TrimSpace(wrapper.Result)
		if bytes.Equal(rawMessages, []byte("null")) {
			return nil, inboxRowSource{}, NewAPIError("fetch_inbox", 0, fmt.Errorf("unexpected null result field"))
		}

		var messages []InboxMessage
		if err := json.Unmarshal(rawMessages, &messages); err != nil {
			return nil, inboxRowSource{}, NewAPIError("fetch_inbox", 0, fmt.Errorf("parsing result field: %w", err))
		}
		return messages, source, nil
	}

	var messages []InboxMessage
	if err := json.Unmarshal(result, &messages); err != nil {
		return nil, inboxRowSource{}, NewAPIError("fetch_inbox", 0, fmt.Errorf("unexpected response shape: %w", err))
	}
	return messages, source, nil
}

type inboxResource struct {
	Project  string         `json:"project"`
	Agent    string         `json:"agent"`
	Count    *int           `json:"count"`
	Messages []InboxMessage `json:"messages"`
}

// ReadLiveInbox reads the project-scoped inbox resource from the live database.
// A recovery decision requires a verified mailbox and count. The fetch_inbox
// tool can return archive history with snapshot-local IDs on a database outage.
func (c *Client) ReadLiveInbox(ctx context.Context, opts FetchInboxOptions) ([]InboxMessage, error) {
	inbox, err := c.readInboxResource(ctx, opts)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(inbox.Project) == "" || !ProjectKeysEquivalent(inbox.Project, opts.ProjectKey) ||
		strings.TrimSpace(inbox.Agent) == "" || !strings.EqualFold(inbox.Agent, opts.AgentName) {
		return nil, errors.New("live inbox resource does not identify the requested project and recipient")
	}
	if inbox.Count == nil || *inbox.Count != len(inbox.Messages) || (opts.Limit > 0 && *inbox.Count > opts.Limit) {
		return nil, errors.New("live inbox resource count does not match the requested page")
	}
	return inbox.Messages, nil
}

func (c *Client) readInboxResource(ctx context.Context, opts FetchInboxOptions) (*inboxResource, error) {
	query := url.Values{}
	if opts.Limit > 0 {
		query.Set("limit", fmt.Sprint(opts.Limit))
	}
	if opts.SinceTS != nil {
		query.Set("since_ts", opts.SinceTS.Format(time.RFC3339))
	}
	if opts.UrgentOnly {
		query.Set("urgent_only", "true")
	}
	if opts.IncludeBodies {
		query.Set("include_bodies", "true")
	}
	return c.readAgentResource(ctx, "inbox", opts.ProjectKey, opts.AgentName, query)
}

// readAgentResource reads one of the Python server's per-agent message
// resources, resource://{name}/{agent}: the inbox and its views, each
// {project, agent, count, messages}. It sets query's project, format and
// agent_token (app.py inbox_resource, urgent_unread_view,
// ack_required_view).
func (c *Client) readAgentResource(ctx context.Context, name, projectKey, agentName string, query url.Values) (*inboxResource, error) {
	query.Set("project", projectKey)
	query.Set("format", "json")
	token := c.RegistrationToken(projectKey, agentName)
	if token != "" {
		query.Set("agent_token", token)
	}
	raw, err := c.ReadResource(ctx, "resource://"+name+"/"+url.PathEscape(agentName)+"?"+query.Encode())
	if err != nil {
		// A server error can echo the resource URI, including its credential.
		if token != "" && (strings.Contains(err.Error(), token) || strings.Contains(err.Error(), url.QueryEscape(token))) {
			return nil, fmt.Errorf("authenticated %s resource read failed", name)
		}
		return nil, err
	}
	text, err := resourceJSONText(raw, name)
	if err != nil {
		return nil, err
	}
	var inbox inboxResource
	if err := json.Unmarshal(text, &inbox); err != nil {
		return nil, fmt.Errorf("decode %s resource: %w", name, err)
	}
	if inbox.Messages == nil {
		return nil, fmt.Errorf("%s resource requires a messages array", name)
	}
	return &inbox, nil
}

// MarkMessageRead marks a message as read for an agent.
func (c *Client) MarkMessageRead(ctx context.Context, projectKey, agentName string, messageID int) (*MessageReadResult, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"agent_name":  agentName,
		"message_id":  messageID,
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "mark_message_read", args)
	if err != nil {
		return nil, err
	}

	var readResult MessageReadResult
	if err := json.Unmarshal(result, &readResult); err != nil {
		return nil, NewAPIError("mark_message_read", 0, err)
	}

	return &readResult, nil
}

// AcknowledgeMessage acknowledges a message for an agent.
func (c *Client) AcknowledgeMessage(ctx context.Context, projectKey, agentName string, messageID int) (*MessageAckResult, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"agent_name":  agentName,
		"message_id":  messageID,
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "acknowledge_message", args)
	if err != nil {
		return nil, err
	}

	var ackResult MessageAckResult
	if err := json.Unmarshal(result, &ackResult); err != nil {
		return nil, NewAPIError("acknowledge_message", 0, err)
	}

	return &ackResult, nil
}

// ContactRequestResult contains the result of a contact request.
type ContactRequestResult struct {
	Status    string       `json:"status"` // "pending", "approved", etc.
	Link      *ContactLink `json:"link,omitempty"`
	ExpiresTS *string      `json:"expires_ts,omitempty"`
}

// ContactRespondResult contains the result of responding to a contact request.
type ContactRespondResult struct {
	Status    string       `json:"status,omitempty"`
	Link      *ContactLink `json:"link,omitempty"`
	ExpiresTS *string      `json:"expires_ts,omitempty"`
}

// RequestContact requests contact approval from another agent.
func (c *Client) RequestContact(ctx context.Context, opts RequestContactOptions) (*ContactRequestResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"from_agent":  opts.FromAgent,
		"to_agent":    opts.ToAgent,
	}
	if opts.ToProject != "" {
		args["to_project"] = opts.ToProject
	}
	if opts.Reason != "" {
		args["reason"] = opts.Reason
	}
	if opts.TTLSeconds > 0 {
		args["ttl_seconds"] = opts.TTLSeconds
	}

	c.attachTokenFromField(args, "registration_token", "from_agent")
	result, err := c.callTool(ctx, "request_contact", args)
	if err != nil {
		return nil, err
	}

	var contactResult ContactRequestResult
	if err := json.Unmarshal(result, &contactResult); err != nil {
		return nil, NewAPIError("request_contact", 0, err)
	}

	return &contactResult, nil
}

// RespondContact approves or denies a contact request.
func (c *Client) RespondContact(ctx context.Context, opts RespondContactOptions) (*ContactRespondResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"to_agent":    opts.ToAgent,
		"from_agent":  opts.FromAgent,
		"accept":      opts.Accept,
	}
	if opts.TTLSeconds > 0 {
		args["ttl_seconds"] = opts.TTLSeconds
	}

	c.attachTokenFromField(args, "registration_token", "to_agent")
	result, err := c.callTool(ctx, "respond_contact", args)
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(result)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return &ContactRespondResult{}, nil
	}

	var respondResult ContactRespondResult
	if err := json.Unmarshal(result, &respondResult); err != nil {
		return nil, NewAPIError("respond_contact", 0, err)
	}

	return &respondResult, nil
}

// ListContacts lists contact links for an agent.
func (c *Client) ListContacts(ctx context.Context, projectKey, agentName string) ([]ContactLink, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"agent_name":  agentName,
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "list_contacts", args)
	if err != nil {
		return nil, err
	}

	contacts := []ContactLink{}
	if err := json.Unmarshal(result, &contacts); err != nil {
		return nil, NewAPIError("list_contacts", 0, err)
	}
	if contacts == nil {
		contacts = []ContactLink{}
	}

	return contacts, nil
}

// SearchMessages searches messages by query.
func (c *Client) SearchMessages(ctx context.Context, opts SearchOptions) ([]SearchResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"query":       opts.Query,
	}
	if opts.Limit > 0 {
		args["limit"] = opts.Limit
	}

	c.attachRegistrationToken(args)
	result, err := c.callToolWithTimeout(ctx, "search_messages", args, LongTimeout)
	if err != nil {
		return nil, err
	}

	var wrapper struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(result, &wrapper); err == nil && len(bytes.TrimSpace(wrapper.Result)) > 0 {
		var results []SearchResult
		if err := json.Unmarshal(wrapper.Result, &results); err != nil {
			return nil, NewAPIError("search_messages", 0, fmt.Errorf("parsing result field: %w", err))
		}
		return results, nil
	}

	var results []SearchResult
	if err := json.Unmarshal(result, &results); err != nil {
		return nil, NewAPIError("search_messages", 0, err)
	}

	return results, nil
}

// SummarizeThread summarizes a message thread using options struct.
func (c *Client) SummarizeThread(ctx context.Context, opts SummarizeThreadOptions) (*ThreadSummaryResponse, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"thread_id":   opts.ThreadID,
	}
	if opts.AgentName != "" {
		args["agent_name"] = opts.AgentName
		c.attachRegistrationToken(args)
	}
	if opts.IncludeExamples != nil {
		args["include_examples"] = *opts.IncludeExamples
	}
	if opts.LLMMode != nil {
		args["llm_mode"] = *opts.LLMMode
	}
	if opts.LLMModel != "" {
		args["llm_model"] = opts.LLMModel
	}

	result, err := c.callToolWithTimeout(ctx, "summarize_thread", args, LongTimeout)
	if err != nil {
		return nil, err
	}

	var wrapped ThreadSummaryResponse
	if err := json.Unmarshal(result, &wrapped); err == nil && (wrapped.ThreadID != "" || len(wrapped.Summary.Participants) > 0 || len(wrapped.Summary.KeyPoints) > 0 || len(wrapped.Summary.ActionItems) > 0 || len(wrapped.Examples) > 0) {
		if wrapped.ThreadID == "" {
			wrapped.ThreadID = wrapped.Summary.ThreadID
		}
		if wrapped.ThreadID == "" {
			wrapped.ThreadID = opts.ThreadID
		}
		if wrapped.Summary.ThreadID == "" {
			wrapped.Summary.ThreadID = wrapped.ThreadID
		}
		return &wrapped, nil
	}

	var summary ThreadSummary
	if err := json.Unmarshal(result, &summary); err != nil {
		return nil, NewAPIError("summarize_thread", 0, err)
	}

	if summary.ThreadID == "" {
		summary.ThreadID = opts.ThreadID
	}

	return &ThreadSummaryResponse{
		ThreadID: summary.ThreadID,
		Summary:  summary,
	}, nil
}

// ReleaseReservations releases file path reservations.
func (c *Client) ReleaseReservations(ctx context.Context, projectKey, agentName string, paths []string, ids []int) (*ReleaseReservationsResult, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"agent_name":  agentName,
	}
	if len(paths) > 0 {
		args["paths"] = paths
	}
	if len(ids) > 0 {
		args["file_reservation_ids"] = ids
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "release_file_reservations", args)
	if err != nil {
		return nil, err
	}

	var releaseResult ReleaseReservationsResult
	if err := json.Unmarshal(result, &releaseResult); err != nil {
		return nil, NewAPIError("release_file_reservations", 0, err)
	}

	return &releaseResult, nil
}

// CleanupPaneIdentities invokes the cleanup_pane_identities MCP tool, which
// removes stale per-pane identity files for tmux panes that no longer exist
// (the server checks live tmux panes itself and no-ops when tmux is down).
// Pass an empty projectKey to clean up across all projects.
func (c *Client) CleanupPaneIdentities(ctx context.Context, projectKey string) (*CleanupPaneIdentitiesResult, error) {
	args := map[string]interface{}{}
	if projectKey != "" {
		args["project_key"] = projectKey
	}

	result, err := c.callTool(ctx, "cleanup_pane_identities", args)
	if err != nil {
		return nil, err
	}

	var cleanupResult CleanupPaneIdentitiesResult
	if err := json.Unmarshal(result, &cleanupResult); err != nil {
		return nil, NewAPIError("cleanup_pane_identities", 0, err)
	}

	return &cleanupResult, nil
}

// RenewReservations extends the TTL of existing reservations using options struct.
func (c *Client) RenewReservations(ctx context.Context, opts RenewReservationsOptions) (*RenewReservationsResult, error) {
	args := map[string]interface{}{
		"project_key":    opts.ProjectKey,
		"agent_name":     opts.AgentName,
		"extend_seconds": opts.ExtendSeconds,
	}
	if len(opts.ReservationIDs) > 0 {
		args["file_reservation_ids"] = opts.ReservationIDs
	}
	if len(opts.Paths) > 0 {
		args["paths"] = opts.Paths
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "renew_file_reservations", args)
	if err != nil {
		return nil, err
	}

	var renewResult RenewReservationsResult
	if err := json.Unmarshal(result, &renewResult); err != nil {
		return nil, NewAPIError("renew_file_reservations", 0, err)
	}

	return &renewResult, nil
}

// ListReservations lists active file reservations for a project (optionally filtered by agent).
// If the Agent Mail server does not support this tool, callers will receive an error rather
// than an empty slice so the CLI can surface the limitation instead of misreporting "no locks".
func (c *Client) ListReservations(ctx context.Context, projectKey, agentName string, allAgents bool) ([]FileReservation, error) {
	if ctx == nil {
		return nil, fmt.Errorf("reservation listing requires a context")
	}
	ctx, cancel := context.WithTimeout(ctx, LongTimeout)
	defer cancel()
	// Preferred: use the MCP resource view.
	// Resource URI: resource://file_reservations/{slug}?active_only=true
	//
	// The server accepts either project slug or human_key in {slug}; we pass projectKey
	// (usually an absolute path) URL-escaped for compatibility.
	uri := activeReservationsURI(projectKey)

	result, err := c.ReadResource(ctx, uri)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Fallback for older Agent Mail deployments: try legacy tools.
		args := map[string]interface{}{
			"project_key": projectKey,
		}
		if agentName != "" {
			args["agent_name"] = agentName
		}
		if allAgents {
			args["all_agents"] = true
		}

		c.attachRegistrationToken(args)
		toolResult, toolErr := c.callTool(ctx, "list_file_reservations", args)
		if toolErr != nil {
			fallbackResult, fallbackErr := c.callTool(ctx, "list_reservations", args)
			if fallbackErr != nil {
				return nil, err // return original resource error to make diagnosis clear
			}
			toolResult = fallbackResult
		}

		var reservations []FileReservation
		if unmarshalErr := json.Unmarshal(toolResult, &reservations); unmarshalErr != nil {
			return nil, NewAPIError("list_file_reservations", 0, unmarshalErr)
		}

		// Some legacy tool implementations may ignore agent_name filtering. Mirror the
		// resource path behavior and defensively filter client-side when requested.
		if agentName != "" && !allAgents {
			filtered := make([]FileReservation, 0, len(reservations))
			for _, r := range reservations {
				if r.AgentName == agentName {
					filtered = append(filtered, r)
				}
			}
			reservations = filtered
		}
		if reservations == nil {
			reservations = []FileReservation{}
		}
		return reservations, nil
	}

	return c.readReservationPages(ctx, projectKey, agentName, allAgents, uri, result)
}

// StartSession is a macro that starts a project session (ensure project, register agent, fetch inbox).
func (c *Client) StartSession(ctx context.Context, projectKey, program, model, taskDescription string) (*SessionStartResult, error) {
	args := map[string]interface{}{
		"human_key": projectKey,
		"program":   program,
		"model":     model,
	}
	if taskDescription != "" {
		args["task_description"] = taskDescription
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "macro_start_session", args)
	if err != nil {
		return nil, err
	}

	var sessionResult SessionStartResult
	if err := json.Unmarshal(result, &sessionResult); err != nil {
		return nil, NewAPIError("macro_start_session", 0, err)
	}
	c.rememberRegistrationToken(projectKey, sessionResult.Agent)

	return &sessionResult, nil
}

// PrepareThread aligns an agent with an existing thread, optionally summarizing the thread.
// This is a macro that ensures registration, summarizes the thread, and fetches recent inbox context.
func (c *Client) PrepareThread(ctx context.Context, opts PrepareThreadOptions) (*PrepareThreadResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"thread_id":   opts.ThreadID,
		"program":     opts.Program,
		"model":       opts.Model,
	}

	if opts.AgentName != "" {
		args["agent_name"] = opts.AgentName
	}
	if opts.TaskDescription != "" {
		args["task_description"] = opts.TaskDescription
	}
	if opts.LLMModel != "" {
		args["llm_model"] = opts.LLMModel
	}
	if opts.InboxLimit > 0 {
		args["inbox_limit"] = opts.InboxLimit
	}

	// Only send boolean options when explicitly set (non-nil).
	// Server defaults: include_examples=true, include_inbox_bodies=false, llm_mode=true, register_if_missing=true
	if opts.IncludeExamples != nil {
		args["include_examples"] = *opts.IncludeExamples
	}
	if opts.IncludeInboxBodies != nil {
		args["include_inbox_bodies"] = *opts.IncludeInboxBodies
	}
	if opts.LLMMode != nil {
		args["llm_mode"] = *opts.LLMMode
	}
	if opts.RegisterIfMissing != nil {
		args["register_if_missing"] = *opts.RegisterIfMissing
	}

	c.attachTokenFromField(args, "registration_proof", "agent_name")
	result, err := c.callTool(ctx, "macro_prepare_thread", args)
	if err != nil {
		return nil, err
	}

	var threadResult PrepareThreadResult
	if err := json.Unmarshal(result, &threadResult); err != nil {
		return nil, NewAPIError("macro_prepare_thread", 0, err)
	}
	c.rememberRegistrationToken(opts.ProjectKey, threadResult.Agent)

	return &threadResult, nil
}

// ContactHandshake requests contact permissions and optionally auto-approves and sends a welcome message.
func (c *Client) ContactHandshake(ctx context.Context, opts ContactHandshakeOptions) (*ContactHandshakeResult, error) {
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
	}

	if opts.AgentName != "" {
		args["agent_name"] = opts.AgentName
	}
	if opts.ToAgent != "" {
		args["to_agent"] = opts.ToAgent
	}
	if opts.ToProject != "" {
		args["to_project"] = opts.ToProject
	}
	if opts.Reason != "" {
		args["reason"] = opts.Reason
	}
	if opts.Program != "" {
		args["program"] = opts.Program
	}
	if opts.Model != "" {
		args["model"] = opts.Model
	}
	if opts.TaskDescription != "" {
		args["task_description"] = opts.TaskDescription
	}
	if opts.WelcomeSubject != "" {
		args["welcome_subject"] = opts.WelcomeSubject
	}
	if opts.WelcomeBody != "" {
		args["welcome_body"] = opts.WelcomeBody
	}
	if opts.TTLSeconds > 0 {
		args["ttl_seconds"] = opts.TTLSeconds
	}

	args["auto_accept"] = opts.AutoAccept
	args["register_if_missing"] = opts.RegisterIfMissing

	// The macro forwards sender_token to the welcome send. The server's MCP
	// actor authorization controls both request and acceptance; a same-named
	// target token from the requester's project is never contact authority.
	c.attachTokenFromField(args, "sender_token", "agent_name")
	result, err := c.callTool(ctx, "macro_contact_handshake", args)
	if err != nil {
		return nil, err
	}

	var handshakeResult ContactHandshakeResult
	if err := json.Unmarshal(result, &handshakeResult); err != nil {
		return nil, NewAPIError("macro_contact_handshake", 0, err)
	}

	return &handshakeResult, nil
}

// SendOverseerMessage uses the server's audited human intervention route.
// Only a missing route permits a legacy MCP send, using an already provisioned
// identity. Never register the reserved name, downgrade a rejected intervention,
// or retry an ambiguous send (which could duplicate delivery).
func (c *Client) SendOverseerMessage(ctx context.Context, opts OverseerMessageOptions) (*OverseerSendResult, error) {
	invalid := func(message string) (*OverseerSendResult, error) {
		return nil, NewAPIError("overseer_send", 0, fmt.Errorf("%w: %s", ErrInvalidRequest, message))
	}
	opts.ProjectSlug = strings.TrimSpace(opts.ProjectSlug)
	if opts.ProjectSlug == "" && strings.TrimSpace(opts.ProjectKey) == "" {
		return invalid("project_slug or project_key is required")
	}
	if opts.Reason == "" {
		opts.Reason = DefaultOverseerReason
	}
	opts.Reason = strings.TrimSpace(opts.Reason)
	if !utf8.ValidString(opts.Reason) || opts.Reason == "" || utf8.RuneCountInString(opts.Reason) > MaxOverseerReasonLength {
		return invalid("intervention reason must contain 1 to 500 valid Unicode characters")
	}
	if subject := strings.TrimSpace(opts.Subject); !utf8.ValidString(subject) || subject == "" || utf8.RuneCountInString(subject) > 200 {
		return invalid("subject must contain 1 to 200 valid Unicode characters")
	}
	if body := strings.TrimSpace(opts.BodyMD); !utf8.ValidString(body) || body == "" || utf8.RuneCountInString(body) > 50000 {
		return invalid("message body must contain 1 to 50,000 valid Unicode characters")
	}
	if !utf8.ValidString(opts.ThreadID) {
		return invalid("thread_id must contain valid Unicode characters")
	}
	opts.ThreadID = strings.TrimSpace(opts.ThreadID)

	// Normalize a copy, so repeated names neither duplicate a legacy delivery nor
	// require multiple-recipient confirmation for a single effective recipient.
	recipients := make([]string, 0, len(opts.Recipients))
	seen := make(map[string]bool, len(opts.Recipients))
	for _, recipient := range opts.Recipients {
		name := strings.TrimSpace(recipient)
		if name == "" || !utf8.ValidString(name) {
			return invalid("recipient names must be nonempty valid Unicode strings")
		}
		key := strings.ToLower(name)
		if !seen[key] {
			recipients = append(recipients, name)
			seen[key] = true
		}
	}
	if len(recipients) == 0 || len(recipients) > 100 {
		return invalid("between 1 and 100 recipients must be specified")
	}
	opts.Recipients = recipients

	// Resolve the server's slug instead of guessing a potentially different
	// project's identity from its filesystem path.
	if opts.ProjectSlug == "" {
		project, err := c.EnsureProject(ctx, opts.ProjectKey)
		if err != nil {
			return nil, fmt.Errorf("resolving overseer project: %w", err)
		}
		if project.Slug == "" {
			return invalid("server returned no project slug for overseer delivery")
		}
		opts.ProjectSlug = project.Slug
	}
	result, err := c.sendOverseerMessageHTTP(ctx, opts)
	if err == nil || !errors.Is(err, ErrNotImplemented) || opts.ProjectKey == "" {
		return result, err
	}
	legacyToken := c.RegistrationToken(opts.ProjectKey, HumanOverseerAgentName)
	if strings.TrimSpace(legacyToken) == "" {
		return nil, fmt.Errorf("overseer intervention route unavailable and no existing authorized HumanOverseer identity is configured: %w", err)
	}

	// Only an absent route and an already authorized legacy identity permit this
	// compatibility path. The server must still validate its existing sender token.
	// A scoped client also prevents redirected MCP sends from replaying this
	// mutation, without changing another caller's transport or MCP session.
	legacyClient := NewClient(WithBaseURL(c.baseURL), WithToken(c.bearerToken))
	legacyClient.httpClient = c.overseerHTTPClient()
	legacyClient.SetRegistrationToken(opts.ProjectKey, HumanOverseerAgentName, legacyToken)
	body := HumanOverseerPreamble + "Human intervention reason: " + opts.Reason + "\n\n" + opts.BodyMD
	send, err := legacyClient.SendMessage(ctx, SendMessageOptions{
		ProjectKey: opts.ProjectKey,
		SenderName: HumanOverseerAgentName,
		To:         opts.Recipients,
		Subject:    opts.Subject,
		BodyMD:     body,
		Importance: "high",
		ThreadID:   opts.ThreadID,
	})
	if err != nil {
		return nil, fmt.Errorf("legacy overseer send requires an existing authorized HumanOverseer identity; use a server with the overseer intervention route: %w", err)
	}

	// Preserve actual delivery evidence. An empty, partial, or inconsistent MCP
	// receipt must not become a success for the originally requested recipients.
	result = &OverseerSendResult{
		Success: len(send.Deliveries) > 0,
	}
	for _, d := range send.Deliveries {
		if d.Payload == nil || d.Payload.ID <= 0 {
			result.Success = false
			continue
		}
		if result.MessageID == 0 {
			result.MessageID = d.Payload.ID
		} else if result.MessageID != d.Payload.ID {
			result.Success = false
		}
		if !d.Payload.CreatedTS.IsZero() && result.SentAt.IsZero() {
			result.SentAt = d.Payload.CreatedTS
		}
		result.Recipients = append(result.Recipients, d.Payload.To...)
	}
	return result, validateOverseerReceipt(result, opts.Recipients, 0)
}

// overseerHTTPClient retains the configured transport and timeout but forbids
// redirected sends. Copying the HTTP client avoids changing concurrent callers.
func (c *Client) overseerHTTPClient() *http.Client {
	client := *c.httpClient
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

// sendOverseerMessageHTTP leaves identity provisioning, policy bypass, preamble,
// importance, and audit recording to the server's designated intervention route.
func (c *Client) sendOverseerMessageHTTP(ctx context.Context, opts OverseerMessageOptions) (*OverseerSendResult, error) {
	// Build request body
	reqBody := map[string]interface{}{
		"intent":           "human_overseer_send",
		"reason":           opts.Reason,
		"confirm_multiple": len(opts.Recipients) > 1,
		"recipients":       opts.Recipients,
		"subject":          opts.Subject,
		"body_md":          opts.BodyMD,
	}
	if opts.ThreadID != "" {
		reqBody["thread_id"] = opts.ThreadID
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, NewAPIError("overseer_send", 0, err)
	}

	// Build URL: /mail/{project_slug}/overseer/send
	httpBaseURL := c.httpBaseURL()
	// Encode path segments to ensure valid URL
	url := fmt.Sprintf("%s/mail/%s/overseer/send", httpBaseURL, url.PathEscape(opts.ProjectSlug))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, NewAPIError("overseer_send", 0, err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}

	// A redirected POST must not become a GET or replay the intervention at a
	// different authorization surface.
	resp, err := c.overseerHTTPClient().Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, NewAPIError("overseer_send", 0, ctx.Err())
		}
		var netErr net.Error
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, NewAPIError("overseer_send", 0, fmt.Errorf("%w: %w", ErrTimeout, err))
		}
		return nil, NewAPIError("overseer_send", 0, fmt.Errorf("%w: %w", ErrServerUnavailable, err))
	}
	defer resp.Body.Close()

	// Read one extra byte so an oversized response is explicitly ambiguous,
	// never mistaken for an absent route after silently truncating its error.
	const maxResponseBody = 10 << 20
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, NewAPIError("overseer_send", 0, ctx.Err())
		}
		var netErr net.Error
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, NewAPIError("overseer_send", 0, fmt.Errorf("%w: %w", ErrTimeout, err))
		}
		return nil, responseBodyReadError(ctx, "overseer_send", err)
	}
	if len(respBody) > maxResponseBody {
		return nil, NewAPIError("overseer_send", resp.StatusCode, errors.New("overseer response exceeds 10 MiB (send was not retried; inspect the inbox before resending)"))
	}

	if resp.StatusCode != http.StatusOK {
		message := strings.ToLower(resp.Status)
		if detail := httpErrorDetail(respBody); detail != "" {
			message += ": " + detail
		}
		cause := error(nil)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			cause = ErrUnauthorized
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			cause = ErrInvalidRequest
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			// A structured rejection may mean an unknown project or a policy
			// denial, rather than an absent route. Malformed or truncated JSON
			// is ambiguous too, regardless of the advertised content type.
			trimmed := bytes.TrimSpace(respBody)
			looksJSON := len(trimmed) > 0 && strings.ContainsRune("{[\"", rune(trimmed[0]))
			isJSON := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json")
			if !json.Valid(respBody) && !looksJSON && !isJSON {
				cause = ErrNotImplemented
			} else if resp.StatusCode == http.StatusNotFound {
				cause = ErrNotFound
			}
		}
		if cause != nil {
			return nil, NewAPIError("overseer_send", resp.StatusCode, fmt.Errorf("%w: %s", cause, message))
		}
		return nil, NewAPIError("overseer_send", resp.StatusCode, errors.New(message))
	}

	// Parse response
	var result OverseerSendResult
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, NewAPIError("overseer_send", resp.StatusCode, fmt.Errorf("invalid delivery receipt (send was not retried): %w", err))
	}
	if !result.Success || result.MessageID <= 0 {
		message := "server did not confirm overseer delivery (send was not retried)"
		if detail := httpErrorDetail(respBody); detail != "" {
			message += ": " + detail
		}
		return &result, NewAPIError("overseer_send", resp.StatusCode, errors.New(message))
	}
	return &result, validateOverseerReceipt(&result, opts.Recipients, resp.StatusCode)
}

func validateOverseerReceipt(result *OverseerSendResult, recipients []string, statusCode int) error {
	if !result.Success || result.MessageID <= 0 {
		return NewAPIError("overseer_send", statusCode, fmt.Errorf("server did not confirm overseer delivery (send was not retried; inspect the inbox before resending)"))
	}
	// Python servers can return success after silently dropping unknown names.
	// Keep the actual receipt and report incomplete/unexpected delivery instead
	// of claiming every selected recipient was reached or retrying the message.
	delivered := make(map[string]bool, len(result.Recipients))
	for _, name := range result.Recipients {
		delivered[strings.ToLower(strings.TrimSpace(name))] = true
	}
	complete := len(delivered) == len(recipients) && len(delivered) == len(result.Recipients)
	for _, name := range recipients {
		complete = complete && delivered[strings.ToLower(name)]
	}
	if !complete {
		return NewAPIError("overseer_send", statusCode, fmt.Errorf("message %d delivery mismatch: requested %v; server reported %v (send was not retried; inspect the inbox before resending)", result.MessageID, recipients, result.Recipients))
	}
	return nil
}

// ListProjectAgents lists all agents registered in a project.
// This is useful for discovering recipients for overseer messages.
func (c *Client) ListProjectAgents(ctx context.Context, projectKey string) ([]Agent, error) {
	// Use the MCP resource to list agents
	// Resource URI: resource://agents/{project_key}
	uri := fmt.Sprintf("resource://agents/%s", url.PathEscape(projectKey))

	result, err := c.ReadResource(ctx, uri)
	if err != nil {
		return nil, err
	}

	text, err := resourceJSONText(result, "agent roster")
	if err != nil {
		return nil, NewAPIError("list_agents", 0, err)
	}

	// Both server formats carry an explicit array. Only [] can establish
	// that there are no registered agents.
	var agents []Agent
	if text[0] == '{' {
		var wrapped struct {
			Agents []Agent `json:"agents"`
		}
		err = json.Unmarshal(text, &wrapped)
		agents = wrapped.Agents
	} else {
		err = json.Unmarshal(text, &agents)
	}
	if err != nil {
		return nil, NewAPIError("list_agents", 0, err)
	}
	if agents == nil {
		return nil, NewAPIError("list_agents", 0, errors.New("agent roster is missing an explicit agents array"))
	}
	for i, agent := range agents {
		if strings.TrimSpace(agent.Name) == "" {
			return nil, NewAPIError("list_agents", 0, fmt.Errorf("agent roster entry %d has no name", i))
		}
	}

	return agents, nil
}

// InstallPrecommitGuard installs the Agent Mail pre-commit guard for a repo.
func (c *Client) InstallPrecommitGuard(ctx context.Context, projectKey, repoPath string) error {
	args := map[string]interface{}{
		"project_key":    projectKey,
		"code_repo_path": repoPath,
	}

	_, err := c.callTool(ctx, "install_precommit_guard", args)
	return err
}

// UninstallPrecommitGuard removes the Agent Mail pre-commit guard from a repo.
func (c *Client) UninstallPrecommitGuard(ctx context.Context, repoPath string) error {
	args := map[string]interface{}{
		"code_repo_path": repoPath,
	}

	_, err := c.callTool(ctx, "uninstall_precommit_guard", args)
	return err
}

// GetMessage retrieves a specific message by ID.
func (c *Client) GetMessage(ctx context.Context, projectKey string, messageID int) (*Message, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"message_id":  messageID,
	}

	result, err := c.callTool(ctx, "get_message", args)
	if err != nil {
		return nil, err
	}

	var msg Message
	if err := json.Unmarshal(result, &msg); err != nil {
		return nil, NewAPIError("get_message", 0, err)
	}

	return &msg, nil
}

// SetContactPolicy sets the contact policy for an agent.
func (c *Client) SetContactPolicy(ctx context.Context, projectKey, agentName, policy string) (*ContactPolicyResult, error) {
	args := map[string]interface{}{
		"project_key": projectKey,
		"agent_name":  agentName,
		"policy":      policy,
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "set_contact_policy", args)
	if err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(result)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return &ContactPolicyResult{}, nil
	}

	var policyResult ContactPolicyResult
	if err := json.Unmarshal(result, &policyResult); err != nil {
		return nil, NewAPIError("set_contact_policy", 0, err)
	}

	return &policyResult, nil
}

// CheckConflicts checks for file reservation conflicts on the given paths:
// for each, the holders of active reservations overlapping it that contend
// with one another (ReservationsConflict).
func (c *Client) CheckConflicts(ctx context.Context, projectKey string, paths []string) ([]ReservationConflict, error) {
	reservations, err := c.ListReservations(ctx, projectKey, "", true)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	conflicts := make([]ReservationConflict, 0, len(paths))
	for _, target := range paths {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}

		matched := make([]FileReservation, 0, len(reservations))
		for _, reservation := range reservations {
			if !reservation.ActiveAt(now) {
				continue
			}
			if ReservationPatternsOverlap(target, reservation.PathPattern, projectKey) {
				matched = append(matched, reservation)
			}
		}

		holderSet := make(map[string]struct{})
		for i := 0; i < len(matched); i++ {
			for j := i + 1; j < len(matched); j++ {
				if !ReservationsConflict(matched[i], matched[j], projectKey) {
					continue
				}
				if matched[i].AgentName != "" {
					holderSet[matched[i].AgentName] = struct{}{}
				}
				if matched[j].AgentName != "" {
					holderSet[matched[j].AgentName] = struct{}{}
				}
			}
		}

		if len(holderSet) == 0 {
			continue
		}

		holders := make([]string, 0, len(holderSet))
		for holder := range holderSet {
			holders = append(holders, holder)
		}
		sort.Strings(holders)

		conflicts = append(conflicts, ReservationConflict{
			Path:    target,
			Holders: holders,
		})
	}

	sort.Slice(conflicts, func(i, j int) bool {
		return conflicts[i].Path < conflicts[j].Path
	})

	return conflicts, nil
}

// ReservationsConflict reports whether two reservations of the project
// projectKey contend: different holders, at least one exclusive, and
// patterns that may cover a common path (ReservationPatternsOverlap).
// Whether each is still live is FileReservation.ActiveAt.
func ReservationsConflict(a, b FileReservation, projectKey string) bool {
	if a.AgentName == b.AgentName {
		return false
	}
	if !a.Exclusive && !b.Exclusive {
		return false
	}
	return ReservationPatternsOverlap(a.PathPattern, b.PathPattern, projectKey)
}

// ReservationCoversPath reports whether a reservation pattern covers a path
// of the project projectKey. With ReservationPatternsOverlap, its reading of
// two patterns, it is the one reservation semantics of every surface: the
// holder checks (`ntm locks check`, the pre-commit guard
// CheckStagedReservations, robot-diff, robot routing, `ntm bugs watch`) and
// the overlap checks (CheckConflicts and so `ntm serve`'s conflict endpoint,
// the coordinator, robot-mail, the work coordination section).
//
// NTM works with both Agent Mail servers, which read patterns differently:
// the Rust server compiles globs with globset (literal_separator, {a,b}
// alternation, case-insensitive on macOS and Windows; mcp_agent_mail_rust
// core/src/pattern_overlap.rs), and the Python server, when it grants
// reservations and in its pre-commit guard, matches them as gitignore lines
// (a pattern without '/' at any depth, braces literal, case folded under
// git's core.ignorecase; mcp_agent_mail app.py _file_reservations_conflict
// and _patterns_overlap, guard.py render_precommit_script). A path is covered
// when either server would treat it as covered, so that, but for the
// difference listed last, NTM never reports a path free that a server's
// guard blocks (fail closed):
//
//   - Spelling. A pattern is trimmed of surrounding whitespace, as both
//     servers store it (ReservationPatternKey). A path is not: whitespace is
//     part of a filename, so the path " " and the relative path " /x" are
//     what they say (ReservationPathKey). A path with surrounding whitespace
//     is also checked without it, so a reservation asked for "a.go "
//     (stored "a.go") still covers the file "a.go ". Both sides are cleaned
//     ("./x", "x//y", "x/../y"), and an absolute path inside projectKey is
//     made project-relative.
//   - Both servers read '\' as a directory separator (Rust core
//     pattern_overlap.rs normalize_pattern and tools reservations.rs
//     relativize_path split on it; Python replaces it with '/'), where
//     reservationpath reads it as an escape: a pattern or path containing
//     '\' is read both ways.
//   - The Python server strips the leading '/' of an absolute pattern and
//     reads the rest as project-relative (app.py _normalize_pathspec_pattern;
//     the guard's gitignore lines anchor a leading '/' at the root), so an
//     absolute pattern also names that relative path: "/src/*.go" covers
//     src/a.go. Inside the project it also names the project-relative path,
//     as the Rust server relativizes it.
//   - On macOS and Windows the project root of an absolute path is also
//     recognized in another letter case (reservationRelativeKey).
//   - A pattern naming the project root covers every path in the project.
//   - Globs are reservationpath's: *, ?, [...], {a,b} alternation and \
//     escapes, where only ** crosses directories. A glob written without
//     '/' (such as "*.go") names basenames at any depth, as the Python
//     server reads it; written with one ("./*.go", "src/*.go", an absolute
//     path inside the project), it is anchored at the project root, as both
//     servers read it.
//   - On macOS and Windows letters match either case, as both servers do
//     there; elsewhere matching is case-sensitive.
//   - A literal pattern covers its path and everything under it. Any pattern
//     also covers the path its text names literally, and that path's
//     subtree, as the Python server does for braces and the guard for file
//     names with glob characters such as app/[slug]/page.tsx. Written
//     without '/' ("main.go"), that text also names the entry at any depth,
//     and its subtree, as gitignore reads it: "main.go" covers
//     src/main.go.
//   - A path naming a directory that contains the pattern (the project root,
//     or "src" for "src/main.go" or "src/**") is covered: changing it
//     changes reserved files.
//
// Not followed: gitignore also covers what lies under a directory a glob
// matches ("*.go" covers x.go/y); here, as on the Rust server, a glob covers
// only the paths it matches, and pathspec itself does not do so for every
// glob ("src/*" does not cover src/a/b there).
//
// Whether the reservation is still live is FileReservation.ActiveAt.
func ReservationCoversPath(pattern, file, projectKey string) bool {
	readings := reservationReadings(pattern, projectKey)
	if len(readings) == 0 {
		return false
	}
	for _, path := range reservationPathReadings(file, projectKey) {
		for _, reading := range readings {
			if reading.covers(path) {
				return true
			}
		}
	}
	return false
}

// ReservationPatternsOverlap reports whether two reservation patterns of the
// project projectKey may cover a common path, each read as
// ReservationCoversPath reads a pattern: as a glob, and as the path its text
// names literally. Invalid or too complex patterns overlap
// (reservationpath.MayOverlap): false is evidence of disjointness.
//
// A pattern written without '/' is compared at any depth as the Python
// server compares it (app.py _patterns_overlap): against the path the other
// pattern's text names. Read as a pattern, every literal reservation could
// hold that name somewhere beneath it ("go.mod" and "README.md" share
// go.mod/README.md), which neither server reports as a conflict.
func ReservationPatternsOverlap(a, b, projectKey string) bool {
	readingsB := reservationReadings(b, projectKey)
	for _, ra := range reservationReadings(a, projectKey) {
		for _, rb := range readingsB {
			if ra.overlaps(rb) {
				return true
			}
		}
	}
	return false
}

// reservationReading is one way a reservation pattern can be read (see
// reservationReadings). key is the project-relative path its text names.
// glob and literal are the reservationpath patterns for key as a glob and as
// that path: "./"-rooted when the pattern was written with a directory part
// that key no longer shows ("./*.go", "/project/*.go"), so a pattern without
// '/' stays at the root. anyDepth, for a pattern written without '/', is the
// gitignore reading of its text at any depth ("**/main.go"); it is empty
// otherwise.
type reservationReading struct {
	key, glob, literal, anyDepth string
}

func newReservationReading(key string, rooted bool) reservationReading {
	r := reservationReading{key: key, glob: key, literal: reservationpath.Escape(key)}
	switch {
	case strings.Contains(key, "/") || key == "." || key == "..":
	case rooted:
		r.glob, r.literal = "./"+r.glob, "./"+r.literal
	default:
		r.anyDepth = "**/" + r.literal
	}
	return r
}

// covers is ReservationCoversPath for one reading of the pattern and one
// spelling of the path (reservationPathReadings).
func (r reservationReading) covers(path string) bool {
	switch {
	case path == "":
		return false
	case r.key == ".":
		return projectRelativeKey(path)
	case path == ".":
		return projectRelativeKey(r.key)
	}
	return reservationpath.Matches(r.glob, path) ||
		// The path the pattern's text names, and its subtree.
		reservationpath.Matches(r.literal, path) ||
		// That name at any depth, as gitignore reads it.
		r.coversAtAnyDepth(path) ||
		// A directory holding that path.
		reservationpath.Matches(reservationpath.Escape(path), r.key)
}

// overlaps is ReservationPatternsOverlap for one reading of each pattern.
func (r reservationReading) overlaps(o reservationReading) bool {
	switch {
	case r.key == ".":
		return projectRelativeKey(o.key)
	case o.key == ".":
		return projectRelativeKey(r.key)
	}
	return reservationpath.MayOverlap(r.glob, o.glob) || reservationpath.MayOverlap(r.literal, o.literal) ||
		reservationpath.MayOverlap(r.glob, o.literal) || reservationpath.MayOverlap(r.literal, o.glob) ||
		r.coversAtAnyDepth(o.key) || o.coversAtAnyDepth(r.key)
}

// coversAtAnyDepth reports whether the gitignore reading of an unqualified
// pattern's text covers path: an entry of that name at any depth, or what
// lies under it.
func (r reservationReading) coversAtAnyDepth(path string) bool {
	return r.anyDepth != "" &&
		(reservationpath.Matches(r.anyDepth, path) || reservationpath.Matches(r.anyDepth+"/**", path))
}

// reservationReadings returns the readings of a reservation pattern that
// ReservationCoversPath documents, NTM's own first; none for a blank
// pattern. Each spelling of the pattern (as written, and with '\' as a
// separator) is read project-relative (reservationRelativeKey), and an
// absolute spelling also without its leading '/', as the Python server reads
// it.
func reservationReadings(pattern, projectKey string) []reservationReading {
	written := strings.TrimSpace(pattern)
	if written == "" {
		return nil
	}
	spellings := []string{written}
	if strings.Contains(written, `\`) {
		spellings = append(spellings, strings.ReplaceAll(written, `\`, "/"))
	}
	var readings []reservationReading
	add := func(key string, rooted bool) {
		if key == "" {
			return
		}
		if r := newReservationReading(key, rooted); !slices.Contains(readings, r) {
			readings = append(readings, r)
		}
	}
	for _, spelling := range spellings {
		slashed := filepath.ToSlash(spelling)
		add(reservationRelativeKey(spelling, projectKey), strings.Contains(strings.TrimRight(slashed, "/"), "/"))
		if cleaned := pathpkg.Clean(slashed); pathpkg.IsAbs(cleaned) {
			add(strings.TrimLeft(cleaned, "/"), false)
		}
	}
	return readings
}

// reservationPathReadings returns the spellings a path is compared in: as
// written and without its surrounding whitespace, each also with '\' as a
// directory separator, as the Python server's guard reads a path, and each
// project-relative (reservationRelativeKey).
func reservationPathReadings(file, projectKey string) []string {
	var keys []string
	add := func(spelling string) {
		if key := reservationRelativeKey(spelling, projectKey); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, spelling := range []string{file, strings.TrimSpace(file)} {
		add(spelling)
		if strings.Contains(spelling, `\`) {
			add(strings.ReplaceAll(spelling, `\`, "/"))
		}
	}
	return keys
}

// reservationRelativeKey is ReservationPathKey, except that on macOS and
// Windows (reservationpath.FoldCase), whose filesystems ignore case, the
// project root of an absolute path is also recognized in another letter
// case: it names the same directory, and the Rust server compares the root
// that way on Windows (tools/src/reservations.rs relativize_path). Only the
// coverage and overlap checks read paths so; a release binds to
// ReservationPatternKey and is never broadened by it.
func reservationRelativeKey(path, projectKey string) string {
	key := ReservationPathKey(path, projectKey)
	projectKey = strings.TrimSpace(projectKey)
	if !reservationpath.FoldCase || projectKey == "" || !pathpkg.IsAbs(key) {
		return key
	}
	keyParts := strings.Split(key, "/")
	rootParts := strings.Split(pathpkg.Clean(filepath.ToSlash(projectKey)), "/")
	if len(keyParts) < len(rootParts) {
		return key
	}
	for i, part := range rootParts {
		if !strings.EqualFold(part, keyParts[i]) {
			return key
		}
	}
	if len(keyParts) == len(rootParts) {
		return "."
	}
	return strings.Join(keyParts[len(rootParts):], "/")
}

// projectRelativeKey reports whether a reservation key names a path inside
// its project.
func projectRelativeKey(key string) bool {
	return !pathpkg.IsAbs(key) && key != ".." && !strings.HasPrefix(key, "../")
}

// ReservationPatternKey is the spelling a reservation pattern is compared
// in: without surrounding whitespace (Agent Mail trims patterns when it
// grants them), cleaned, and project-relative when it is absolute inside
// projectKey ("." for the project root itself). Spellings of one pattern
// share one key.
func ReservationPatternKey(pattern, projectKey string) string {
	return ReservationPathKey(strings.TrimSpace(pattern), projectKey)
}

// ReservationPathKey is the spelling a path is compared in: cleaned, and
// project-relative when it is absolute inside projectKey ("." for the project
// root itself). It is not trimmed: whitespace is part of a filename, so " "
// and " /x" are relative paths.
func ReservationPathKey(path, projectKey string) string {
	if path == "" {
		return ""
	}
	value := pathpkg.Clean(filepath.ToSlash(path))
	projectKey = strings.TrimSpace(projectKey)
	if projectKey == "" || !pathpkg.IsAbs(value) {
		return value
	}
	root := pathpkg.Clean(filepath.ToSlash(projectKey))
	if value == root {
		return "."
	}
	if rest, ok := strings.CutPrefix(value, root+"/"); ok {
		return rest
	}
	return value
}

// GetReservation retrieves a specific file reservation by ID.
func (c *Client) GetReservation(ctx context.Context, projectKey string, reservationID int) (*FileReservation, error) {
	// The MCP server doesn't have a direct get_reservation tool,
	// so we list all and filter. This is a limitation we can improve later.
	reservations, err := c.ListReservations(ctx, projectKey, "", true)
	if err != nil {
		return nil, err
	}

	for i := range reservations {
		if reservations[i].ID == reservationID {
			return &reservations[i], nil
		}
	}

	return nil, fmt.Errorf("%w: reservation %d not found", ErrNotFound, reservationID)
}

// ListAgents is an alias for ListProjectAgents for convenience.
func (c *Client) ListAgents(ctx context.Context, projectKey string) ([]Agent, error) {
	return c.ListProjectAgents(ctx, projectKey)
}

// ForceReleaseReservation forcibly releases a stale reservation held by another agent.
// The tool validates inactivity heuristics before allowing the release.
// Optionally notifies the previous holder about the forced release.
func (c *Client) ForceReleaseReservation(ctx context.Context, opts ForceReleaseOptions) (*ForceReleaseResult, error) {
	args := map[string]interface{}{
		"project_key":         opts.ProjectKey,
		"agent_name":          opts.AgentName,
		"file_reservation_id": opts.ReservationID,
	}
	if opts.Note != "" {
		args["note"] = opts.Note
	}
	args["notify_previous"] = opts.NotifyPrevious

	result, err := c.callTool(ctx, "force_release_file_reservation", args)
	if err != nil {
		return nil, err
	}

	var releaseResult ForceReleaseResult
	if err := json.Unmarshal(result, &releaseResult); err != nil {
		return nil, NewAPIError("force_release_file_reservation", 0, err)
	}

	return &releaseResult, nil
}
