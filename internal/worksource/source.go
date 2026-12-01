package worksource

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const (
	StaleCode       = "STALE_WORK_COORDINATION"
	NoClaimableCode = "NO_CLAIMABLE_WORK"
	maxRecordBytes  = 8 << 20
)

// ErrStale shares the existing source-capture sentinel; all consumers can use
// errors.Is without depending on how a mismatch was discovered.
var ErrStale = ErrChanged

// SameSource compares a bound receipt using the canonical identity contract.
func (i Identity) SameSource(other Identity) bool {
	return i.Bound() && i.Verify(other) == nil
}

// StaleError retains both identities when available for a remediation receipt.
type StaleError struct {
	Expected *Identity `json:"expected,omitempty"`
	Observed *Identity `json:"observed,omitempty"`
	Reason   string    `json:"reason"`
	Cause    error     `json:"-"`
}

func (e *StaleError) Error() string { return StaleCode + ": " + e.Reason }
func (e *StaleError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrStale}
	}
	return []error{ErrStale, e.Cause}
}

// Policy permits dirty/detached development checkouts by default. RequiredRef
// resolves an already-local, full refs/ name; it never fetches or checks out.
type Policy struct {
	Expected     *Identity
	RequiredRef  string
	RequireClean bool

	// IncludeLifecycle retains optional titles and comments for attention
	// observation. Authorization reads leave this false, preserving their lean
	// record shape and their independence from unrelated display fields.
	IncludeLifecycle bool
}

// ProjectPolicy is a project's opt-in dispatch policy ([assign.work_source]):
// the local ref the checkout must match, a clean committed checkout, and an
// allow-list of program labels. The zero value permits ordinary local
// development.
type ProjectPolicy struct {
	RequiredRef   string
	RequireClean  bool
	ProgramLabels []string
}

// Strict reports whether the policy asks for more than the default, in which
// case a workspace without a canonical JSONL export cannot satisfy it.
func (p ProjectPolicy) Strict() bool {
	return strings.TrimSpace(p.RequiredRef) != "" || p.RequireClean || len(p.ProgramLabels) > 0
}

// ValidateRequiredRef accepts only a full, literal refs/ name: no revision
// expressions, ranges, globs, or reflog selectors.
func ValidateRequiredRef(ref string) error {
	ref = strings.TrimSpace(ref)
	if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, " ~^:?*[\\\x00\r\n") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") {
		return fmt.Errorf("required ref %q must be a full literal refs/ name", ref)
	}
	return nil
}

// Snapshot keeps authorization data private. Dirty is advisory metadata, not
// part of Identity equality; ordinary edits must not invalidate work receipts.
type Snapshot struct {
	Identity          Identity
	Dirty             bool
	issues            map[string]issue
	lifecycleIncluded bool
}

type issue struct {
	ID           string       `json:"id"`
	Status       string       `json:"status"`
	Type         string       `json:"issue_type"`
	Assignee     string       `json:"assignee"`
	Labels       []string     `json:"labels"`
	Dependencies []dependency `json:"dependencies"`
	DeferUntil   string       `json:"defer_until"`
	Pinned       bool         `json:"pinned"`
	Ephemeral    bool         `json:"ephemeral"`
	IsTemplate   bool         `json:"is_template"`
	lifecycle    *issueLifecycleFields
}

type issueLifecycleFields struct {
	Title     string          `json:"title"`
	Priority  json.RawMessage `json:"priority"`
	UpdatedAt string          `json:"updated_at"`
	Comments  json.RawMessage `json:"comments"`
}

// IssueDetail is one point-in-time record from a verified tracker export.
type IssueDetail struct {
	ID        string
	Title     string
	Status    string
	Type      string
	Assignee  string
	UpdatedAt string
	Priority  int
	Labels    []string
	BlockedBy []string
}

// InspectIssue looks up an exact ID without the display limits of tracker lists.
func (s *Snapshot) InspectIssue(id string) (*IssueDetail, error) {
	if s == nil || !s.Identity.Bound() || !s.lifecycleIncluded {
		return nil, errors.New("issue inspection requires a verified tracker with lifecycle fields")
	}
	row, found := s.issues[strings.TrimSpace(id)]
	if !found {
		return nil, nil
	}
	var priority int
	if len(row.lifecycle.Priority) != 0 {
		if err := json.Unmarshal(row.lifecycle.Priority, &priority); err != nil {
			return nil, fmt.Errorf("invalid priority for bead %s: %w", row.ID, err)
		}
	}
	return &IssueDetail{
		ID: row.ID, Title: row.lifecycle.Title, Status: row.Status, Type: row.Type,
		Assignee: row.Assignee, UpdatedAt: row.lifecycle.UpdatedAt, Priority: priority,
		Labels: append([]string(nil), row.Labels...), BlockedBy: s.unresolvedBlockers(row),
	}, nil
}

// LifecycleRecord is the complete tracker observation used for attention
// deltas. Unlike a ready-work preview it includes custom statuses and closed
// issues, independently of whether NTM assigned the work.
type LifecycleRecord struct {
	ID        string
	Status    string
	Title     string
	UpdatedAt string
	Comments  []LifecycleComment
}

// LifecycleComment retains a stable tracker identity and its original text.
// Surface adapters must apply disclosure controls before publishing that text.
type LifecycleComment struct {
	ID        json.RawMessage `json:"id"`
	Author    string          `json:"author"`
	Text      string          `json:"text"`
	CreatedAt string          `json:"created_at"`
}

// Key identifies a comment independently of later edits to its text. Beads
// exports normally use numeric IDs; string IDs are accepted as well. Exports
// without IDs use a content identity so they can still be observed once.
func (c LifecycleComment) Key() (string, error) {
	raw := bytes.TrimSpace(c.ID)
	if len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			if strings.TrimSpace(text) == "" {
				return "", errors.New("empty tracker comment ID")
			}
			return "id:" + text, nil
		}
		var number json.Number
		if err := json.Unmarshal(raw, &number); err != nil {
			return "", errors.New("invalid tracker comment ID")
		}
		id, err := number.Int64()
		if err != nil || id < 0 {
			return "", errors.New("invalid tracker comment ID")
		}
		return "id:" + number.String(), nil
	}
	data, err := json.Marshal([]string{c.Author, c.Text, c.CreatedAt})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return "content:" + hex.EncodeToString(digest[:]), nil
}

// LifecycleRecords reads lifecycle fields from the same verified bytes as
// eligibility. Optional comment validation happens here so a malformed comment
// cannot change the separate dispatch-authorization contract.
func (s *Snapshot) LifecycleRecords() ([]LifecycleRecord, error) {
	if s == nil || !s.Identity.Bound() {
		return nil, errors.New("lifecycle observation requires a verified tracker")
	}
	if !s.lifecycleIncluded {
		return nil, errors.New("lifecycle fields were not requested for this observation")
	}
	rows := make([]LifecycleRecord, 0, len(s.issues))
	for _, row := range s.issues {
		if row.lifecycle == nil {
			return nil, errors.New("missing requested tracker lifecycle fields")
		}
		record := LifecycleRecord{ID: row.ID, Status: row.Status, Title: row.lifecycle.Title, UpdatedAt: row.lifecycle.UpdatedAt}
		if len(row.lifecycle.Comments) != 0 {
			if err := json.Unmarshal(row.lifecycle.Comments, &record.Comments); err != nil {
				return nil, fmt.Errorf("invalid comments for bead %s: %w", row.ID, err)
			}
		}
		seen := make(map[string]bool, len(record.Comments))
		for _, comment := range record.Comments {
			key, err := comment.Key()
			if err != nil {
				return nil, fmt.Errorf("invalid comment for bead %s: %w", row.ID, err)
			}
			if seen[key] {
				return nil, fmt.Errorf("duplicate comment identity for bead %s", row.ID)
			}
			seen[key] = true
		}
		rows = append(rows, record)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows, nil
}

type dependency struct {
	ID   string `json:"depends_on_id"`
	Type string `json:"type"`
}

// Read parses the exact bytes named by Capture, retaining the existing source
// identity implementation rather than introducing another Git/digest engine.
// Call Validate after collecting tool results as well. This is evidence
// validation, not a replacement for the final atomic tracker claim.
func Read(ctx context.Context, project string, policy Policy) (*Snapshot, error) {
	if ctx == nil {
		return nil, errors.New("work source requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(project) == "" {
		return nil, stale(policy.Expected, nil, "explicit project directory is required", nil)
	}
	identity, err := Capture(ctx, project)
	if err != nil {
		return nil, stale(policy.Expected, nil, "capture canonical Beads source", err)
	}
	if !identity.Bound() {
		return nil, stale(policy.Expected, &identity, "canonical Beads JSONL is unavailable", nil)
	}
	if policy.Expected != nil {
		if err := policy.Expected.Verify(identity); err != nil {
			return nil, err
		}
	}
	file, err := os.Open(identity.JSONLPath)
	if err != nil {
		return nil, stale(policy.Expected, &identity, "open canonical Beads JSONL", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, r: file}, maxTrackerBytes+1))
	readErr = errors.Join(readErr, file.Close())
	if readErr != nil || int64(len(data)) > maxTrackerBytes {
		return nil, stale(policy.Expected, &identity, "read canonical Beads JSONL within the 64 MiB limit", readErr)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != identity.JSONLSHA256 {
		return nil, sourceChanged(&identity, nil, "tracker changed before eligibility records were read")
	}
	current, err := Capture(ctx, project)
	if err != nil {
		return nil, stale(&identity, nil, "capture source after reading eligibility records", err)
	}
	if err := identity.Verify(current); err != nil {
		return nil, err
	}
	if policy.RequiredRef != "" {
		ref := strings.TrimSpace(policy.RequiredRef)
		if ValidateRequiredRef(ref) != nil {
			return nil, stale(policy.Expected, &identity, "required ref must be a full literal refs/ name", nil)
		}
		out, refErr := gitOutput(ctx, identity.ProjectDir, "rev-parse", "--verify", ref+"^{commit}")
		if refErr != nil || out != identity.HeadSHA {
			return nil, stale(policy.Expected, &identity, "checkout does not match required local ref", refErr)
		}
	}
	dirty := false
	if identity.HeadSHA != "" {
		// --no-optional-locks is already enforced by gitOutput. Disable a
		// configured fsmonitor hook too: verification must remain read-only.
		out, statusErr := gitOutput(ctx, identity.ProjectDir, "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "--untracked-files=normal", "--", ".")
		if statusErr != nil {
			return nil, stale(policy.Expected, &identity, "inspect checkout dirtiness", statusErr)
		}
		dirty = out != ""
	}
	if policy.RequireClean && (identity.HeadSHA == "" || strings.HasPrefix(identity.HeadSHA, "unborn:") || dirty) {
		return nil, stale(policy.Expected, &identity, "policy requires a clean committed checkout", nil)
	}
	issues, err := decodeIssues(ctx, data, policy.IncludeLifecycle)
	if err != nil {
		return nil, stale(policy.Expected, &identity, "invalid canonical Beads JSONL", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Snapshot{Identity: identity, Dirty: dirty, issues: issues, lifecycleIncluded: policy.IncludeLifecycle}, nil
}

// Validate never repairs mismatches or replaces an expected identity silently.
func Validate(ctx context.Context, expected Identity) error {
	_, err := Read(ctx, expected.ProjectDir, Policy{Expected: &expected})
	return err
}

func stale(expected, observed *Identity, reason string, cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	if cause != nil {
		reason += ": " + cause.Error()
	}
	return &StaleError{Expected: expected, Observed: observed, Reason: reason, Cause: cause}
}

func sourceChanged(expected, observed *Identity, reason string) error {
	return &StaleError{Expected: expected, Observed: observed, Reason: reason, Cause: ErrSourceChanged}
}

func decodeIssues(ctx context.Context, data []byte, includeLifecycle bool) (map[string]issue, error) {
	rows := make(map[string]issue)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), maxRecordBytes)
	for line := 1; scanner.Scan(); line++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var row issue
		if err := json.Unmarshal(text, &row); err != nil {
			return nil, fmt.Errorf("malformed record at line %d", line)
		}
		row.ID, row.Status = strings.TrimSpace(row.ID), normalized(row.Status)
		if row.ID == "" || row.Status == "" {
			return nil, fmt.Errorf("missing issue identity or lifecycle at line %d", line)
		}
		if _, exists := rows[row.ID]; exists {
			return nil, fmt.Errorf("duplicate issue identity at line %d", line)
		}
		if includeLifecycle {
			row.lifecycle = &issueLifecycleFields{}
			if err := json.Unmarshal(text, row.lifecycle); err != nil {
				return nil, fmt.Errorf("malformed lifecycle fields at line %d", line)
			}
		}
		rows[row.ID] = row
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read JSONL record: %w", err)
	}
	return rows, nil
}

func normalized(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
