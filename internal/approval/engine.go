// Package approval provides a unified approval workflow engine for NTM.
// It handles approval requests, SLB (two-person rule) enforcement, notifications,
// and event emission for sensitive operations like force-releasing reservations.
package approval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/notify"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tools"
)

// DefaultExpiry is the default time before an approval request expires.
const DefaultExpiry = 24 * time.Hour

// Sentinel errors for approval workflow failures. Callers that surface engine
// results over another protocol (the serve REST/WS layer maps these onto HTTP
// status codes) classify with errors.Is instead of matching message text.
var (
	// ErrNotFound reports that no approval record exists for the given ID.
	ErrNotFound = errors.New("approval not found")
	// ErrNotPending reports a decision attempted on a record already in a
	// terminal state (approved/denied/expired/consumed).
	ErrNotPending = errors.New("approval is not pending")
	// ErrExpired reports a decision attempted after the record's deadline;
	// the record has been durably transitioned to expired.
	ErrExpired = errors.New("approval has expired")
	// ErrSLBSelfApproval reports a two-person-rule violation: the approver is
	// the identity that requested the approval.
	ErrSLBSelfApproval = errors.New("SLB violation: approver cannot be the same as requester")
	// ErrConcurrentDecision reports that the guarded SQL transition lost to a
	// decision landed by a concurrent process.
	ErrConcurrentDecision = errors.New("concurrently decided or expired")
)

// Config holds configuration for the approval engine.
type Config struct {
	// DefaultExpiry is how long approvals stay pending before expiring.
	DefaultExpiry time.Duration

	// ApproverList is the list of identities allowed to approve requests.
	// If empty, any identity can approve (except the requester for SLB).
	ApproverList []string

	// NotifyOnRequest enables notifications when requests are created.
	NotifyOnRequest bool

	// NotifyOnDecision enables notifications when requests are approved/denied.
	NotifyOnDecision bool

	// EnableSLB routes SLB-required approvals to the slb queue when available.
	EnableSLB bool
}

// DefaultConfig returns a default configuration.
func DefaultConfig() Config {
	return Config{
		DefaultExpiry:    DefaultExpiry,
		ApproverList:     nil, // Anyone can approve
		NotifyOnRequest:  true,
		NotifyOnDecision: true,
		EnableSLB:        true,
	}
}

// Engine manages approval workflows.
type Engine struct {
	store    *state.Store
	notifier *notify.Notifier
	eventBus *events.EventBus
	config   Config
	mu       sync.Mutex

	// waiters maps approval ID to channels waiting for completion
	waiters   map[string][]chan struct{}
	waitersMu sync.Mutex
}

// New creates a new approval engine.
func New(store *state.Store, notifier *notify.Notifier, eventBus *events.EventBus, cfg Config) *Engine {
	if cfg.DefaultExpiry == 0 {
		cfg.DefaultExpiry = DefaultExpiry
	}
	return &Engine{
		store:    store,
		notifier: notifier,
		eventBus: eventBus,
		config:   cfg,
		waiters:  make(map[string][]chan struct{}),
	}
}

// RequestParams contains parameters for creating an approval request.
type RequestParams struct {
	Action              string        // What action needs approval (e.g., "force_release")
	Resource            string        // What resource is being acted on
	Reason              string        // Why approval is needed
	RequestedBy         string        // Who is requesting (agent or user identity)
	RequestedProvenance string        // Non-spoofable actor provenance (UID/pane/SLB session/auth)
	CorrelationID       string        // Optional correlation ID for tracing
	RequiresSLB         bool          // Whether two-person rule applies
	ExpiresIn           time.Duration // Override default expiry (0 = use default)
	ProjectDir          string        // SLB project directory (empty = current working directory; any spelling, see slbRequestDir)
}

type actorProvenanceContextKey struct{}

type slbVerifiedContextKey struct{}

// WithActorProvenance attaches explicit actor provenance (such as HTTP auth
// principal or local daemon request origin) to ctx for Request and Approve.
func WithActorProvenance(ctx context.Context, provenance string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, actorProvenanceContextKey{}, strings.TrimSpace(provenance))
}

func resolveActorProvenance(ctx context.Context, explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if ctx != nil {
		if p, ok := ctx.Value(actorProvenanceContextKey{}).(string); ok && p != "" {
			return p
		}
	}
	return LocalActorProvenance()
}

// LocalActorProvenance builds non-spoofable local caller provenance binding OS
// UID, tmux pane ID, SLB session ID, and Agent Mail identity when present.
func LocalActorProvenance() string {
	parts := []string{"uid=" + strconv.Itoa(os.Getuid())}
	if pane := sanitizeProvenanceValue(os.Getenv("TMUX_PANE")); pane != "" {
		parts = append(parts, "pane="+pane)
	}
	if slbSess := sanitizeProvenanceValue(os.Getenv("SLB_SESSION_ID")); slbSess != "" {
		parts = append(parts, "slb_session="+slbSess)
	}
	if agent := sanitizeProvenanceValue(os.Getenv("AGENT_NAME")); agent != "" {
		parts = append(parts, "agent="+agent)
	}
	return strings.Join(parts, ";")
}

func sanitizeProvenanceValue(v string) string {
	v = strings.TrimSpace(v)
	v = strings.ReplaceAll(v, ";", "_")
	v = strings.ReplaceAll(v, "=", "_")
	return v
}

func parseActorProvenance(raw string) map[string]string {
	out := make(map[string]string)
	for _, token := range strings.Split(strings.TrimSpace(raw), ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(token), "="); ok && k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func normalizeActorIdentity(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	for strings.HasPrefix(s, "slb:") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "slb:"))
	}
	return s
}

func slbActorProvenanceConflict(requestedProv, approverProv string, slbVerified bool) bool {
	req := parseActorProvenance(requestedProv)
	if len(req) == 0 {
		return false
	}
	if slbVerified {
		return false
	}
	app := parseActorProvenance(approverProv)
	if req["auth"] != "" && app["auth"] != "" {
		return req["auth"] == app["auth"] && req["principal"] != "" && req["principal"] == app["principal"]
	}
	appAuthenticated := app["auth"] != "" && app["principal"] != ""
	appHasDistinctSession := (app["slb_session"] != "" && app["slb_session"] != req["slb_session"]) ||
		(app["pane"] != "" && app["pane"] != req["pane"])

	if req["slb_session"] != "" {
		if app["slb_session"] == req["slb_session"] {
			return true
		}
		if !appAuthenticated && !appHasDistinctSession {
			return true
		}
	}
	if req["pane"] != "" {
		if app["pane"] == req["pane"] && req["uid"] == app["uid"] {
			return true
		}
		if !appAuthenticated && !appHasDistinctSession {
			return true
		}
	}
	if req["agent"] != "" {
		if app["agent"] == req["agent"] && req["uid"] == app["uid"] {
			return true
		}
		if !appAuthenticated && !appHasDistinctSession && (app["agent"] == "" || app["agent"] == req["agent"]) {
			return true
		}
	}
	return false
}

// Request creates a new approval request.
func (e *Engine) Request(ctx context.Context, params RequestParams) (*state.Approval, error) {
	record, _, err := e.requestWithID(ctx, params, generateApprovalID(), false)
	return record, err
}

// requestWithID lets an operation use a deterministic primary key. SQLite's
// unique insert deduplicates admission requests across independent processes;
// a retry receives the stored request and never resets its decision.
func (e *Engine) requestWithID(ctx context.Context, params RequestParams, id string, reuse bool) (*state.Approval, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if reuse {
		existing, err := e.store.GetApproval(id)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			return existing, false, nil
		}
	}

	// Set expiry
	expiry := params.ExpiresIn
	if expiry == 0 {
		expiry = e.config.DefaultExpiry
	}

	now := time.Now().UTC()
	approval := &state.Approval{
		ID:                  id,
		Action:              params.Action,
		Resource:            params.Resource,
		Reason:              params.Reason,
		RequestedBy:         params.RequestedBy,
		RequestedProvenance: resolveActorProvenance(ctx, params.RequestedProvenance),
		CorrelationID:       params.CorrelationID,
		RequiresSLB:         params.RequiresSLB,
		CreatedAt:           now,
		ExpiresAt:           now.Add(expiry),
		Status:              state.ApprovalPending,
	}

	// Persist admission before contacting SLB. Only the winner of this
	// unique insert may enqueue; another process replaying the same request
	// must not create a second external authorization. An interrupted mirror
	// remains a native approval, never an invitation to resubmit blindly.
	if err := e.store.CreateApproval(approval); err != nil {
		if reuse {
			existing, readErr := e.store.GetApproval(id)
			if readErr == nil && existing != nil {
				return existing, false, nil
			}
		}
		return nil, false, fmt.Errorf("create approval: %w", err)
	}
	if params.RequiresSLB && e.config.EnableSLB {
		link, err := e.enqueueSLBRequest(ctx, params)
		if err != nil {
			return approval, true, err
		}
		if link != nil {
			link.ApprovalID = approval.ID
			if err := e.store.CreateApprovalSLBLink(ctx, *link); err != nil {
				return approval, true, fmt.Errorf("approval %s was saved but its SLB request %s could not be linked; inspect before retrying: %w", approval.ID, link.RequestID, err)
			}
			if approval.CorrelationID == "" {
				approval.CorrelationID = "slb:" + link.RequestID
			}
		}
	}

	// Emit event
	if e.eventBus != nil {
		e.eventBus.Publish(events.BaseEvent{
			Type:      "approval.requested",
			Timestamp: now,
		})
	}

	// Send notification
	if e.notifier != nil && e.config.NotifyOnRequest {
		e.notifyApprovalRequest(approval)
	}

	return approval, true, nil
}

func (e *Engine) enqueueSLBRequest(ctx context.Context, params RequestParams) (*state.ApprovalSLBLink, error) {
	adapter := tools.NewSLBAdapter()
	if _, installed := adapter.Detect(); !installed {
		return nil, nil
	}

	// slb files requests under an agent session; without one in the
	// environment there is nothing to mirror into.
	session := tools.SLBSessionFromEnv()
	if session.ID == "" {
		return nil, nil
	}
	runDir, identity, err := slbRequestDir(params.ProjectDir)
	if err != nil {
		return nil, err
	}
	// Request from the caller's own spelling; link the resolved directory, which
	// Check re-verifies and from which `slb status` finds the request.
	adapter.ProjectDir = runDir

	command := buildSLBCommand(params.Action, params.Resource)
	raw, err := adapter.Request(ctx, session, command, params.Reason)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Graceful fallback to internal approvals if SLB is unavailable or errors.
		slog.Warn("SLB adapter request failed, falling back to internal approval", "error", err, "command", command)
		return nil, nil
	}
	requestID := parseSLBRequestID(raw)
	if strings.TrimSpace(requestID) == "" || strings.TrimSpace(requestID) != requestID {
		return nil, errors.New("SLB returned no exact request ID; native approval retained without automatic resubmission")
	}
	return &state.ApprovalSLBLink{RequestID: requestID, ProjectDir: identity}, nil
}

// slbRequestDir returns the directory `slb request` runs from and the resolved
// project identity the link records. slb admits a requester session only from
// the project path spelling the session was started under, which is the agent
// shell's logical $PWD (a symlinked /dp/ntm, or macOS /tmp and /var), not the
// resolved directory. Force-release passes the canonical (resolved) project
// key, so when the caller's working directory lies in that project the request
// runs from the caller's spelling of the project root, found the way slb finds
// it: the nearest lexical ancestor of $PWD that resolves to the project. A
// caller outside the project runs from projectDir as given.
func slbRequestDir(projectDir string) (runDir, identity string, err error) {
	cwd, cwdErr := os.Getwd()
	if projectDir == "" {
		if cwdErr != nil {
			return "", "", fmt.Errorf("resolve SLB working directory: %w", cwdErr)
		}
		projectDir = cwd
	}
	runDir, err = filepath.Abs(projectDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve SLB project: %w", err)
	}
	identity, err = filepath.EvalSymlinks(runDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve SLB project identity: %w", err)
	}
	if cwdErr != nil {
		return runDir, identity, nil
	}
	for candidate := filepath.Clean(cwd); ; candidate = filepath.Dir(candidate) {
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil && resolved == identity {
			return candidate, identity, nil
		}
		if filepath.Dir(candidate) == candidate {
			return runDir, identity, nil
		}
	}
}

func buildSLBCommand(action, resource string) string {
	action = strings.TrimSpace(action)
	resource = strings.TrimSpace(resource)
	if action == "" {
		return ""
	}
	if resource == "" {
		return "ntm approval: " + action
	}
	return "ntm approval: " + action + " " + resource
}

func parseSLBRequestID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.RequestID
}

// Check returns the current status of an approval request.
func (e *Engine) Check(ctx context.Context, id string) (*state.Approval, error) {
	approval, err := e.store.GetApproval(id)
	if err != nil {
		return nil, fmt.Errorf("get approval: %w", err)
	}
	if approval == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	// Check if expired
	if approval.Status == state.ApprovalPending && time.Now().After(approval.ExpiresAt) {
		if err := e.expireApproval(approval, time.Now().UTC()); err != nil {
			return nil, err
		}
	}

	// An approval mirrored into slb takes slb's decision once a reviewer has
	// made one there.
	if approval.Status == state.ApprovalPending && e.syncSLBDecision(ctx, approval) {
		synced, err := e.store.GetApproval(id)
		if err != nil {
			return nil, fmt.Errorf("get approval: %w", err)
		}
		if synced != nil {
			approval = synced
		}
	}

	return approval, nil
}

// syncSLBDecision follows the persisted external link, not the operation's
// correlation key or the checking process's cwd. Native Approve/Deny retain
// authority over the allowed reviewer and the guarded final transition.
func (e *Engine) syncSLBDecision(ctx context.Context, approval *state.Approval) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || approval == nil || !approval.RequiresSLB || approval.Status != state.ApprovalPending {
		return false
	}
	if !e.config.EnableSLB {
		return false
	}
	link, err := e.store.GetApprovalSLBLink(ctx, approval.ID)
	if err != nil || link == nil {
		if err != nil {
			slog.Warn("SLB linkage unavailable; approval stays pending", "approval", approval.ID, "error", err)
		}
		return false
	}
	requestID := link.RequestID
	resolved, err := filepath.EvalSymlinks(link.ProjectDir)
	if err != nil || resolved != link.ProjectDir {
		slog.Warn("SLB project identity changed; approval stays pending", "approval", approval.ID, "slb_request", requestID)
		return false
	}
	adapter := tools.NewSLBAdapter()
	adapter.ProjectDir = link.ProjectDir
	if _, installed := adapter.Detect(); !installed {
		return false
	}
	status, err := adapter.RequestStatus(ctx, requestID)
	if err != nil {
		slog.Debug("slb status unavailable; approval stays pending", "approval", approval.ID, "slb_request", requestID, "error", err)
		return false
	}

	if ctx.Err() != nil {
		return false
	}
	if status != nil && status.Status != "approved" && status.Status != "rejected" {
		return false
	}
	deciding, valid := slbDecisionReview(requestID, approval.RequestedBy, status)
	if !valid {
		slog.Warn("slb decision lacks bound reviewer evidence; approval stays pending", "approval", approval.ID, "slb_request", requestID)
		return false
	}
	// The decision is applied whatever its assurance (bd-4tam8: record and
	// surface, never gate); the evidence travels in the decision's provenance.
	evidence := slbReviewEvidence(status, deciding)
	verifiedCtx := context.WithValue(
		WithActorProvenance(ctx, "slb_verified=1;reviewer="+sanitizeProvenanceValue(deciding.Reviewer)+evidence),
		slbVerifiedContextKey{},
		true,
	)
	if status.Status == "approved" {
		err = e.Approve(verifiedCtx, approval.ID, "slb:"+deciding.Reviewer)
	} else {
		// Older slb reports no assurance; its rejections stay recorded as
		// before, without provenance.
		denyCtx := ctx
		if evidence != "" {
			denyCtx = verifiedCtx
		}
		err = e.Deny(denyCtx, approval.ID, "slb:"+deciding.Reviewer, deciding.Comments)
	}
	if err != nil {
		slog.Warn("could not apply slb decision to approval", "approval", approval.ID, "slb_request", requestID, "slb_status", status.Status, "error", err)
		return false
	}
	return true
}

// slbDecisionReview requires evidence for this exact external request. A
// terminal status alone is not an approval, and an unknown review decision is
// not a rejection. Preserve the adapter's review order, but never synthesize
// an anonymous reviewer when the matching review is absent or malformed.
func slbDecisionReview(requestID, requester string, status *tools.SLBRequestStatus) (tools.SLBReview, bool) {
	if status == nil || requestID == "" || status.RequestID != requestID {
		return tools.SLBReview{}, false
	}
	var decision string
	switch status.Status {
	case "approved":
		decision = "approve"
	case "rejected":
		decision = "reject"
	default:
		return tools.SLBReview{}, false
	}
	var review tools.SLBReview
	found := false
	for _, candidate := range status.Reviews {
		if candidate.Decision == decision {
			review, found = candidate, true
		}
	}
	if !found || strings.TrimSpace(review.Reviewer) == "" || strings.TrimSpace(review.Reviewer) != review.Reviewer {
		return tools.SLBReview{}, false
	}
	// "slb:" is an audit-source prefix, not another human. A requester
	// named alice cannot approve her own request by coming back as slb:alice.
	if decision == "approve" {
		normRequester := normalizeActorIdentity(requester)
		normReviewer := normalizeActorIdentity(review.Reviewer)
		if normRequester == "" || normReviewer == "" || normReviewer == normRequester {
			return tools.SLBReview{}, false
		}
	}
	return review, true
}

// Provenance keys for the review evidence slb 0.6+ reports with a decision.
const (
	slbPolicyProvenanceKey    = "slb_approval_policy"
	slbAssuranceProvenanceKey = "slb_assurance"
)

// slbReviewEvidence renders the deciding review's approval policy (falling
// back to the request's) and assurance as provenance fields, so a same-host
// approval, which slb labels low assurance, is never recorded as plain
// authorization. It is empty for slb releases that report neither.
func slbReviewEvidence(status *tools.SLBRequestStatus, review tools.SLBReview) string {
	policy := review.ApprovalPolicy
	if policy == "" && status != nil {
		policy = status.ApprovalPolicy
	}
	var b strings.Builder
	if v := sanitizeProvenanceValue(policy); v != "" {
		b.WriteString(";" + slbPolicyProvenanceKey + "=" + v)
	}
	if v := sanitizeProvenanceValue(review.Assurance); v != "" {
		b.WriteString(";" + slbAssuranceProvenanceKey + "=" + v)
	}
	return b.String()
}

// SLBEvidence is the review policy and assurance slb recorded for a decision
// ntm applied from an slb review. Both are empty for native decisions and for
// slb releases before 0.6, which report neither.
type SLBEvidence struct {
	ApprovalPolicy string
	Assurance      string
}

// DecisionSLBEvidence reads the slb evidence recorded with a's decision. Only
// provenance written by an slb-verified decision is read; the values of every
// other provenance source are sanitized and cannot spell these keys.
func DecisionSLBEvidence(a *state.Approval) SLBEvidence {
	if a == nil {
		return SLBEvidence{}
	}
	prov := parseActorProvenance(a.ApprovedProvenance)
	if prov["slb_verified"] != "1" {
		return SLBEvidence{}
	}
	return SLBEvidence{ApprovalPolicy: prov[slbPolicyProvenanceKey], Assurance: prov[slbAssuranceProvenanceKey]}
}

// Label describes the evidence for a decision line: "low assurance: same_host"
// for anything slb did not record as independent review, "assurance:
// independent" for independent review, and "" when slb reported nothing.
func (s SLBEvidence) Label() string {
	switch {
	case s.Assurance == "independent":
		return "assurance: independent"
	case s.Assurance != "":
		return "low assurance: " + s.Assurance
	case s.ApprovalPolicy != "":
		return "low assurance: unreported, policy " + s.ApprovalPolicy
	default:
		return ""
	}
}

// DecidedBy names who decided a and, for an slb review, the assurance slb
// recorded, e.g. "slb:reviewer (low assurance: same_host)".
func DecidedBy(a *state.Approval) string {
	if a == nil || a.ApprovedBy == "" {
		return ""
	}
	if label := DecisionSLBEvidence(a).Label(); label != "" {
		return a.ApprovedBy + " (" + label + ")"
	}
	return a.ApprovedBy
}

// Record is the JSON view of an approval: the durable record plus the slb
// review evidence recorded with its decision.
type Record struct {
	state.Approval
	SLBApprovalPolicy string `json:"slb_approval_policy,omitempty"`
	SLBAssurance      string `json:"slb_assurance,omitempty"`
}

// NewRecord builds the JSON view of a.
func NewRecord(a state.Approval) Record {
	evidence := DecisionSLBEvidence(&a)
	return Record{Approval: a, SLBApprovalPolicy: evidence.ApprovalPolicy, SLBAssurance: evidence.Assurance}
}

// Approve grants an approval request.
func (e *Engine) Approve(ctx context.Context, id string, approverID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	approval, err := e.store.GetApproval(id)
	if err != nil {
		return fmt.Errorf("get approval: %w", err)
	}
	if approval == nil {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	now := time.Now().UTC()
	if err := e.ensurePendingApproval(approval); err != nil {
		return err
	}
	expired, err := e.expireIfNeeded(approval, now)
	if err != nil {
		return err
	}
	if expired {
		return ErrExpired
	}
	if !approval.RequiresSLB && strings.TrimSpace(approverID) == "" {
		return fmt.Errorf("approver identity is required")
	}
	if len(e.config.ApproverList) > 0 && !isAuthorizedApprover(e.config.ApproverList, approverID) {
		return fmt.Errorf("%s is not an authorized approver", approverID)
	}
	approverProv := resolveActorProvenance(ctx, "")
	slbVerified := ctx != nil && ctx.Value(slbVerifiedContextKey{}) == true
	normApprover := normalizeActorIdentity(approverID)
	normRequester := normalizeActorIdentity(approval.RequestedBy)
	sameActor := normRequester == "" || normApprover == "" || normApprover == normRequester
	if approval.RequiresSLB && (sameActor || slbActorProvenanceConflict(approval.RequestedProvenance, approverProv, slbVerified)) {
		return ErrSLBSelfApproval
	}

	// Update approval. The pending->approved transition is guarded in SQL
	// (like Consume's approved->consumed): a concurrent `ntm approve deny`
	// runs in a separate process, so both may read status=pending; the
	// conditional UPDATE ensures the first decision is terminal instead of
	// letting this write silently flip a landed denial to approved.
	approval.Status = state.ApprovalApproved
	approval.ApprovedBy = approverID
	approval.ApprovedProvenance = approverProv
	approval.ApprovedAt = &now

	ok, err := e.store.UpdateApprovalFrom(approval, state.ApprovalPending)
	if err != nil {
		return fmt.Errorf("update approval: %w", err)
	}
	if !ok {
		return fmt.Errorf("approval %s was %w; re-check its status before approving", id, ErrConcurrentDecision)
	}

	// Emit event
	if e.eventBus != nil {
		e.eventBus.Publish(events.BaseEvent{
			Type:      "approval.approved",
			Timestamp: now,
		})
	}

	// Notify
	if e.notifier != nil && e.config.NotifyOnDecision {
		e.notifyApprovalDecision(approval, "approved")
	}

	// Wake up waiters
	e.notifyWaiters(id)

	return nil
}

// Deny rejects an approval request.
func (e *Engine) Deny(ctx context.Context, id string, approverID string, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	approval, err := e.store.GetApproval(id)
	if err != nil {
		return fmt.Errorf("get approval: %w", err)
	}
	if approval == nil {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	now := time.Now().UTC()
	if err := e.ensurePendingApproval(approval); err != nil {
		return err
	}
	expired, err := e.expireIfNeeded(approval, now)
	if err != nil {
		return err
	}
	if expired {
		return ErrExpired
	}
	if strings.TrimSpace(approverID) == "" {
		return fmt.Errorf("approver identity is required")
	}
	if len(e.config.ApproverList) > 0 && !isAuthorizedApprover(e.config.ApproverList, approverID) {
		return fmt.Errorf("%s is not an authorized approver", approverID)
	}

	// Update approval. Guarded like Approve: the first decision to land is
	// terminal; a racing process's approve must not be overwritten blindly.
	approval.Status = state.ApprovalDenied
	approval.ApprovedBy = approverID // Record who denied
	approval.ApprovedAt = &now
	approval.DeniedReason = reason
	// A rejection applied from an slb review keeps that review's evidence,
	// including its assurance; other denials record no provenance.
	if ctx != nil && ctx.Value(slbVerifiedContextKey{}) == true {
		approval.ApprovedProvenance = resolveActorProvenance(ctx, "")
	}

	ok, err := e.store.UpdateApprovalFrom(approval, state.ApprovalPending)
	if err != nil {
		return fmt.Errorf("update approval: %w", err)
	}
	if !ok {
		return fmt.Errorf("approval %s was %w; re-check its status before denying", id, ErrConcurrentDecision)
	}

	// Emit event
	if e.eventBus != nil {
		e.eventBus.Publish(events.BaseEvent{
			Type:      "approval.denied",
			Timestamp: now,
		})
	}

	// Notify
	if e.notifier != nil && e.config.NotifyOnDecision {
		e.notifyApprovalDecision(approval, "denied")
	}

	// Wake up waiters
	e.notifyWaiters(id)

	return nil
}

// Consume marks an approved record as spent (status=consumed). One approval
// authorizes exactly one gated execution (bd-2y2on): callers that find an
// approved record for their operation must Consume it before proceeding so a
// later run of the same operation requires a fresh approval. Only approved
// records can be consumed.
func (e *Engine) Consume(ctx context.Context, id string, consumerID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	approval, err := e.store.GetApproval(id)
	if err != nil {
		return fmt.Errorf("get approval: %w", err)
	}
	if approval == nil {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if approval.Status != state.ApprovalApproved {
		return fmt.Errorf("approval is not approved (status: %s)", approval.Status)
	}
	if time.Now().After(approval.ExpiresAt) {
		// An approval authorizes only within its record's validity window
		// (mirroring how denials go inert after expires_at). Refuse to spend
		// a stale grant; the gate files a fresh request instead.
		return fmt.Errorf("approval %s expired at %s and can no longer be consumed", id, approval.ExpiresAt.Format(time.RFC3339))
	}

	// The approved->consumed transition MUST be guarded in SQL, not by the
	// read above: e.mu only serializes consumers inside this process, while
	// gated commands run as independent processes sharing state.db. The
	// conditional UPDATE lets exactly one of two racing consumers win.
	consumed, err := e.store.ConsumeApproval(id)
	if err != nil {
		return fmt.Errorf("consume approval: %w", err)
	}
	if !consumed {
		return fmt.Errorf("approval %s was already spent by a concurrent consumer", id)
	}

	if e.eventBus != nil {
		e.eventBus.Publish(events.BaseEvent{
			Type:      "approval.consumed",
			Timestamp: time.Now().UTC(),
		})
	}
	return nil
}

// ListPending returns all pending approval requests.
func (e *Engine) ListPending(ctx context.Context) ([]state.Approval, error) {
	approvals, err := e.store.ListPendingApprovals()
	if err != nil {
		return nil, fmt.Errorf("list pending approvals: %w", err)
	}

	// Filter out expired ones and update them
	var pending []state.Approval
	now := time.Now()
	for _, a := range approvals {
		if a.Status == state.ApprovalPending && now.After(a.ExpiresAt) {
			// Mark as expired (best-effort, continue even if update fails)
			_ = e.expireApproval(&a, now.UTC())
		} else if a.Status == state.ApprovalPending {
			pending = append(pending, a)
		}
	}

	return pending, nil
}

// History returns every approval record — pending, approved, denied,
// consumed, and expired — newest first. Pending rows past their deadline are
// transitioned to expired on the way out (same best-effort policy as
// ListPending) so history reflects reality, not a stale pending status.
func (e *Engine) History(ctx context.Context) ([]state.Approval, error) {
	approvals, err := e.store.ListApprovalHistory()
	if err != nil {
		return nil, fmt.Errorf("list approval history: %w", err)
	}

	now := time.Now()
	for i := range approvals {
		if approvals[i].Status == state.ApprovalPending && now.After(approvals[i].ExpiresAt) {
			// Best-effort: expireApproval updates the row's status in place
			// (or reloads the record if a concurrent decision won the race).
			_ = e.expireApproval(&approvals[i], now.UTC())
		}
	}
	return approvals, nil
}

// notifyWaiters wakes up all goroutines waiting on this approval.
func (e *Engine) notifyWaiters(id string) {
	e.waitersMu.Lock()
	defer e.waitersMu.Unlock()

	for _, ch := range e.waiters[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// notifyApprovalRequest sends a notification when an approval is requested.
func (e *Engine) notifyApprovalRequest(appr *state.Approval) {
	if e.notifier == nil {
		return
	}

	slbNote := ""
	if appr.RequiresSLB {
		slbNote = " [SLB: Two-person rule required]"
	}

	// Notification is best-effort; don't fail the operation if it fails
	_ = e.notifier.Notify(notify.Event{
		Type:    "approval.requested",
		Message: fmt.Sprintf("Approval needed: %s on %s%s", appr.Action, appr.Resource, slbNote),
		Session: appr.CorrelationID,
		Details: map[string]string{
			"approval_id":  appr.ID,
			"action":       appr.Action,
			"resource":     appr.Resource,
			"reason":       appr.Reason,
			"requested_by": appr.RequestedBy,
			"expires_at":   appr.ExpiresAt.Format(time.RFC3339),
		},
	})
}

// notifyApprovalDecision sends a notification when an approval is decided.
func (e *Engine) notifyApprovalDecision(appr *state.Approval, decision string) {
	if e.notifier == nil {
		return
	}

	details := map[string]string{
		"approval_id": appr.ID,
		"action":      appr.Action,
		"resource":    appr.Resource,
		"decision":    decision,
		"decided_by":  appr.ApprovedBy,
	}
	if appr.DeniedReason != "" {
		details["reason"] = appr.DeniedReason
	}

	// Notification is best-effort; don't fail the operation if it fails
	_ = e.notifier.Notify(notify.Event{
		Type:    notify.EventType(fmt.Sprintf("approval.%s", decision)),
		Message: fmt.Sprintf("Approval %s: %s on %s", decision, appr.Action, appr.Resource),
		Session: appr.CorrelationID,
		Details: details,
	})
}

func (e *Engine) ensurePendingApproval(approval *state.Approval) error {
	if approval.Status != state.ApprovalPending {
		return fmt.Errorf("%w (status: %s)", ErrNotPending, approval.Status)
	}
	return nil
}

func (e *Engine) expireIfNeeded(approval *state.Approval, now time.Time) (bool, error) {
	if !now.After(approval.ExpiresAt) {
		return false, nil
	}
	if err := e.expireApproval(approval, now); err != nil {
		return false, err
	}
	return true, nil
}

// expireApproval lazily transitions a pending record to expired. The write is
// guarded on the record still being pending in the database: a concurrent
// process may have decided (or already expired) it since our read, and that
// durable transition must win — a blind write here would erase a landed
// decision's status/approver/reason. On a lost race the fresh record is
// reloaded into approval and nil is returned.
func (e *Engine) expireApproval(approval *state.Approval, now time.Time) error {
	approval.Status = state.ApprovalExpired
	ok, err := e.store.UpdateApprovalFrom(approval, state.ApprovalPending)
	if err != nil {
		return fmt.Errorf("update expired approval: %w", err)
	}
	if !ok {
		fresh, gerr := e.store.GetApproval(approval.ID)
		if gerr != nil {
			return fmt.Errorf("reload concurrently updated approval: %w", gerr)
		}
		if fresh != nil {
			*approval = *fresh
		}
		return nil
	}
	if e.eventBus != nil {
		e.eventBus.Publish(events.BaseEvent{
			Type:      "approval.expired",
			Timestamp: now,
		})
	}
	e.notifyWaiters(approval.ID)
	return nil
}

// isAuthorizedApprover checks whether approverID matches any entry in list
// after canonicalizing actor identities (so "slb:bob" matches "bob" and
// "slb:bob" identically, while still distinguishing distinct users).
func isAuthorizedApprover(list []string, approverID string) bool {
	normApprover := normalizeActorIdentity(approverID)
	if normApprover == "" {
		return false
	}
	for _, entry := range list {
		if normalizeActorIdentity(entry) == normApprover {
			return true
		}
	}
	return false
}

// generateApprovalID creates a unique approval ID.
func generateApprovalID() string {
	timestamp := time.Now().Format("20060102-150405")
	randBytes := make([]byte, 8)
	if _, err := rand.Read(randBytes); err != nil {
		// Fallback to timestamp-based if crypto/rand fails
		return fmt.Sprintf("appr-%s-%x", timestamp, time.Now().UnixNano()%0xffffffff)
	}
	return fmt.Sprintf("appr-%s-%s", timestamp, hex.EncodeToString(randBytes))
}
