package agentmail

// Reservation readback is shared by lock inspection, assignment, and recovery.
// Agent Mail's resource rows are project-scoped but omit project_id, and its
// grant response omits both project_id and agent_name (GH#328). Ownership must
// come from independent server reads, never from echoing the request fields.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	// Agent Mail's resource default is 20 rows; subsequent requests pin it
	// explicitly. Keep the initial URI stable for existing resource servers.
	reservationPageSize = 20
	// A bound is an error, not permission to return an incomplete lock set.
	maxReservationReadbackRows = 10000
)

// ErrReservationUnverified accompanies mutation receipts that could not be
// decoded or whose ownership readback failed. Returned paths and IDs remain
// inspection evidence, not authority to release, retry, or transfer a lease.
// The original cause (including cancellation) remains in the error chain.
var ErrReservationUnverified = errors.New("reservation grant evidence is unverified")

type reservationResourceRow struct {
	ID          int       `json:"id"`
	ProjectID   *int      `json:"project_id"`
	Agent       string    `json:"agent"`
	AgentName   string    `json:"agent_name"`
	PathPattern string    `json:"path_pattern"`
	Exclusive   bool      `json:"exclusive"`
	Reason      string    `json:"reason"`
	CreatedTS   FlexTime  `json:"created_ts"`
	ExpiresTS   FlexTime  `json:"expires_ts"`
	ReleasedTS  *FlexTime `json:"released_ts,omitempty"`
}

func resourceJSONText(raw json.RawMessage, label string) ([]byte, error) {
	var envelope struct {
		Contents []struct {
			Text string `json:"text"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode %s resource envelope: %w", label, err)
	}
	if len(envelope.Contents) != 1 {
		return nil, fmt.Errorf("%s resource requires one content item, got %d", label, len(envelope.Contents))
	}
	text := bytes.TrimSpace([]byte(envelope.Contents[0].Text))
	if len(text) == 0 || bytes.Equal(text, []byte("null")) {
		return nil, fmt.Errorf("%s resource returned no data; an explicit JSON value is required", label)
	}
	return text, nil
}

// ReadReservationProject resolves numeric identity via a read-only resource.
// In particular this must not use ensure_project: inspection and failed
// ownership verification must not create or repair a server-side project.
func (c *Client) ReadReservationProject(ctx context.Context, projectKey string) (*Project, error) {
	if c == nil || ctx == nil {
		return nil, errors.New("reservation project read requires a client and context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(projectKey)
	if key == "" {
		return nil, fmt.Errorf("reservation readback requires a project key")
	}
	uri := "resource://project/" + url.PathEscape(key)
	raw, err := c.ReadResource(ctx, uri)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read reservation project identity: %w", err)
	}
	text, err := resourceJSONText(raw, "reservation")
	if err != nil {
		return nil, err
	}
	var project Project
	if err := json.Unmarshal(text, &project); err != nil {
		return nil, fmt.Errorf("decode reservation project identity: %w", err)
	}
	if project.ID <= 0 || strings.TrimSpace(project.HumanKey) == "" {
		return nil, fmt.Errorf("reservation project resource has no durable identity")
	}
	if key != project.Slug && !ProjectKeysEquivalent(key, project.HumanKey) {
		return nil, fmt.Errorf("reservation project identity mismatch: got %q (%q), want %q", project.HumanKey, project.Slug, key)
	}
	return &project, nil
}

func activeReservationsURI(projectKey string) string {
	return fmt.Sprintf("resource://file_reservations/%s?active_only=true&format=json", url.PathEscape(projectKey))
}

// ReadActiveReservations lists every active reservation in the project through
// the read-only, paginated resource view only. Unlike ListReservations it never
// falls back to the legacy list_file_reservations/list_reservations tools
// (which current Agent Mail servers do not provide), so an unavailable resource
// surfaces as an error instead of extra tool calls. Inspection surfaces that
// promise read-only resource access use it.
func (c *Client) ReadActiveReservations(ctx context.Context, projectKey string) ([]FileReservation, error) {
	if ctx == nil {
		return nil, errors.New("reservation listing requires a context")
	}
	// Same overall bound as ListReservations, across every page and the
	// project identity read.
	ctx, cancel := context.WithTimeout(ctx, LongTimeout)
	defer cancel()
	return c.listActiveReservationsFromResource(ctx, projectKey)
}

// listActiveReservationsFromResource backs ReadActiveReservations. Grant
// verification uses it instead of ListReservations so an unavailable resource
// leaves the grant unverified rather than falling back to legacy list tools:
// ownership evidence must come from the same independent, paginated,
// project-checked readback.
func (c *Client) listActiveReservationsFromResource(ctx context.Context, projectKey string) ([]FileReservation, error) {
	uri := activeReservationsURI(projectKey)
	raw, err := c.ReadResource(ctx, uri)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return c.readReservationPages(ctx, projectKey, "", true, uri, raw)
}

func (c *Client) readReservationPages(ctx context.Context, projectKey, agentName string, allAgents bool, uri string, first json.RawMessage) ([]FileReservation, error) {
	rows := make([]reservationResourceRow, 0)
	seen := make(map[int]struct{})
	raw := first
	needsProject := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, err := resourceJSONText(raw, "reservation")
		if err != nil {
			return nil, err
		}
		var page []reservationResourceRow
		if err := json.Unmarshal(text, &page); err != nil {
			return nil, fmt.Errorf("decode reservation page at offset %d: %w", len(rows), err)
		}
		if len(rows)+len(page) > maxReservationReadbackRows {
			return nil, fmt.Errorf("reservation listing exceeds %d rows; refusing an incomplete readback", maxReservationReadbackRows)
		}
		for _, row := range page {
			if row.ID <= 0 || row.PathPattern == "" || (row.Agent == "" && row.AgentName == "") {
				return nil, fmt.Errorf("reservation page contains a row without a durable ID, path, or owner")
			}
			if _, duplicate := seen[row.ID]; duplicate {
				return nil, fmt.Errorf("reservation listing repeated ID %d; pagination did not produce a consistent readback", row.ID)
			}
			if row.Agent != "" && row.AgentName != "" && row.Agent != row.AgentName {
				return nil, fmt.Errorf("reservation %d has conflicting owner fields", row.ID)
			}
			seen[row.ID] = struct{}{}
			needsProject = needsProject || row.ProjectID == nil
		}
		rows = append(rows, page...)
		if len(page) < reservationPageSize {
			break
		}
		// Never filter by agent before advancing the server's offset. An
		// agent's first reservation may be on the last project-wide page.
		nextURI := fmt.Sprintf("%s&limit=%d&offset=%d", uri, reservationPageSize, len(rows))
		raw, err = c.ReadResource(ctx, nextURI)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("read reservation page at offset %d: %w", len(rows), err)
		}
	}

	var project *Project
	if needsProject {
		var err error
		project, err = c.ReadReservationProject(ctx, projectKey)
		if err != nil {
			return nil, err
		}
	}
	reservations := make([]FileReservation, 0, len(rows))
	for _, row := range rows {
		projectID := 0
		if row.ProjectID != nil {
			projectID = *row.ProjectID
			if project != nil && projectID != project.ID {
				return nil, fmt.Errorf("reservation %d project mismatch: got %d, want %d", row.ID, projectID, project.ID)
			}
		} else {
			// The numeric ID is from a validated project resource, and this
			// row was independently read from that project's reservation URI.
			projectID = project.ID
		}
		name := row.Agent
		if name == "" {
			name = row.AgentName
		}
		if agentName != "" && !allAgents && name != agentName {
			continue
		}
		reservations = append(reservations, FileReservation{
			ID: row.ID, ProjectID: projectID, AgentName: name,
			PathPattern: row.PathPattern, Exclusive: row.Exclusive, Reason: row.Reason,
			CreatedTS: row.CreatedTS, ExpiresTS: row.ExpiresTS, ReleasedTS: row.ReleasedTS,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return reservations, nil
}

// ReservePaths requests file path reservations.
func (c *Client) ReservePaths(ctx context.Context, opts FileReservationOptions) (*ReservationResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("reservation request requires a context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// One budget includes the mutation and any independent ownership reads.
	ctx, cancel := context.WithTimeout(ctx, LongTimeout)
	defer cancel()
	args := map[string]interface{}{
		"project_key": opts.ProjectKey,
		"agent_name":  opts.AgentName,
		"paths":       opts.Paths,
		// False is a requested shared lease, not an omitted server default.
		"exclusive": opts.Exclusive,
	}
	if opts.TTLSeconds > 0 {
		args["ttl_seconds"] = opts.TTLSeconds
	}
	if opts.Reason != "" {
		args["reason"] = opts.Reason
	}

	c.attachRegistrationToken(args)
	result, err := c.callTool(ctx, "file_reservation_paths", args)
	if err != nil {
		return nil, err
	}

	reservationResult, err := decodeReservationReply(result)
	var conflictErr error
	if reservationResult != nil && len(reservationResult.Conflicts) > 0 {
		conflictErr = fmt.Errorf("%w: %d conflicts", ErrReservationConflict, len(reservationResult.Conflicts))
	}
	if err != nil {
		return reservationResult, errors.Join(conflictErr, NewAPIError("file_reservation_paths", 0, err))
	}
	if err := c.completeReservationGrantOwnership(ctx, opts, result, reservationResult); err != nil {
		return reservationResult, errors.Join(conflictErr, NewAPIError("file_reservation_paths", 0, err))
	}
	return reservationResult, conflictErr
}

// decodeReservationReply decodes rows independently. A bad timestamp or
// conflict record must not discard lease IDs from an otherwise valid JSON
// mutation receipt. Recovered handles remain unverified and accompany an error.
func decodeReservationReply(raw json.RawMessage) (result *ReservationResult, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrReservationUnverified, err)
		}
	}()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("reservation server returned null instead of a result")
	}
	var wire struct {
		Granted   []json.RawMessage `json:"granted"`
		Conflicts json.RawMessage   `json:"conflicts"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	result = &ReservationResult{Granted: make([]FileReservation, len(wire.Granted))}
	var decodeErrors []error
	for i, rawGrant := range wire.Granted {
		if err := json.Unmarshal(rawGrant, &result.Granted[i]); err != nil {
			decodeErrors = append(decodeErrors, fmt.Errorf("decode grant %d: %w", i, err))
			var handle struct {
				ID          int    `json:"id"`
				PathPattern string `json:"path_pattern"`
			}
			if handleErr := json.Unmarshal(rawGrant, &handle); handleErr == nil {
				result.Granted[i].ID = handle.ID
				result.Granted[i].PathPattern = handle.PathPattern
			}
		}
	}
	if len(wire.Conflicts) > 0 {
		if err := json.Unmarshal(wire.Conflicts, &result.Conflicts); err != nil {
			decodeErrors = append(decodeErrors, fmt.Errorf("decode reservation conflicts: %w", err))
		}
	}
	return result, errors.Join(decodeErrors...)
}

// completeReservationGrantOwnership verifies every granted lease by exact ID
// against independent, live server reads, even when ownership is explicit.
// Explicit zero/empty/wrong values are not silently repaired. All grants stay
// untouched if any check fails, preserving the original recovery evidence.
func (c *Client) completeReservationGrantOwnership(ctx context.Context, opts FileReservationOptions, raw json.RawMessage, result *ReservationResult) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrReservationUnverified, err)
		}
	}()
	if ctx == nil {
		return errors.New("grant ownership verification requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if result == nil {
		return errors.New("grant ownership verification requires a mutation receipt")
	}
	var wire struct {
		Granted []struct {
			ProjectID json.RawMessage `json:"project_id"`
			AgentName json.RawMessage `json:"agent_name"`
		} `json:"granted"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("decode grant ownership fields: %w", err)
	}
	if len(wire.Granted) != len(result.Granted) {
		return errors.New("grant ownership fields do not match the decoded receipt")
	}
	// A successful mutation must cover the entire request, regardless of the
	// server's ownership-field dialect. Failure receipts may legitimately
	// contain partial grants, but never duplicate or unrequested lease handles.
	wantedPaths := make(map[string]bool, len(opts.Paths))
	for _, path := range opts.Paths {
		if path == "" {
			return errors.New("grant ownership verification requires nonempty paths")
		}
		wantedPaths[path] = true
	}
	seenPaths := make(map[string]bool, len(result.Granted))
	seenIDs := make(map[int]bool, len(result.Granted))
	for _, grant := range result.Granted {
		if grant.ID <= 0 || seenIDs[grant.ID] || !wantedPaths[grant.PathPattern] || seenPaths[grant.PathPattern] {
			return fmt.Errorf("grant has missing, repeated, or unrequested lease identity: %d", grant.ID)
		}
		seenIDs[grant.ID] = true
		seenPaths[grant.PathPattern] = true
	}
	if len(result.Conflicts) == 0 && len(seenPaths) != len(wantedPaths) {
		return fmt.Errorf("granted %d of %d requested paths without a conflict", len(seenPaths), len(wantedPaths))
	}
	// Complete-looking mutation receipts are not independent ownership
	// evidence. Only a receipt without grants (for example a conflict-only
	// reply) can skip readback, after the coverage checks above.
	if len(result.Granted) == 0 {
		return ctx.Err()
	}
	if strings.TrimSpace(opts.AgentName) == "" {
		return fmt.Errorf("grant ownership readback requires an agent name")
	}
	project, err := c.ReadReservationProject(ctx, opts.ProjectKey)
	if err != nil {
		return err
	}
	reservations, err := c.listActiveReservationsFromResource(ctx, opts.ProjectKey)
	if err != nil {
		return fmt.Errorf("read back granted reservations: %w", err)
	}
	byID := make(map[int]FileReservation, len(reservations))
	for _, reservation := range reservations {
		if _, duplicate := byID[reservation.ID]; duplicate {
			return fmt.Errorf("readback repeated reservation ID %d", reservation.ID)
		}
		byID[reservation.ID] = reservation
	}
	verified := make([]FileReservation, len(result.Granted))
	seen := make(map[int]bool, len(result.Granted))
	now := time.Now()
	for i, grant := range result.Granted {
		if grant.ID <= 0 || seen[grant.ID] {
			return fmt.Errorf("grant has missing or repeated durable reservation ID %d", grant.ID)
		}
		seen[grant.ID] = true
		row, found := byID[grant.ID]
		if !found {
			return fmt.Errorf("granted reservation %d is absent from active readback", grant.ID)
		}
		if row.ProjectID != project.ID || row.AgentName != opts.AgentName {
			return fmt.Errorf("reservation %d ownership mismatch: got project=%d agent=%q, want project=%d agent=%q", grant.ID, row.ProjectID, row.AgentName, project.ID, opts.AgentName)
		}
		if len(wire.Granted[i].ProjectID) != 0 && grant.ProjectID != row.ProjectID {
			return fmt.Errorf("reservation %d explicit grant project ID disagrees with readback", grant.ID)
		}
		if len(wire.Granted[i].AgentName) != 0 && grant.AgentName != row.AgentName {
			return fmt.Errorf("reservation %d explicit grant owner disagrees with readback", grant.ID)
		}
		if !wantedPaths[grant.PathPattern] || row.PathPattern != grant.PathPattern || row.Reason != grant.Reason || (opts.Reason != "" && row.Reason != opts.Reason) {
			return fmt.Errorf("reservation %d path or reason does not match the requested grant", grant.ID)
		}
		if row.Exclusive != grant.Exclusive || row.Exclusive != opts.Exclusive {
			return fmt.Errorf("reservation %d exclusivity does not match the requested grant", grant.ID)
		}
		if row.ReleasedTS != nil || grant.ReleasedTS != nil || !row.ExpiresTS.After(now) || !grant.ExpiresTS.After(now) {
			return fmt.Errorf("reservation %d is released or expired", grant.ID)
		}
		// Keep the original grant's path and reason. Use the earlier expiry:
		// neither a renewal nor a shortened lease may overstate its validity.
		verified[i] = grant
		if row.ExpiresTS.Before(grant.ExpiresTS.Time) {
			verified[i].ExpiresTS = row.ExpiresTS
		}
		verified[i].ProjectID = row.ProjectID
		verified[i].AgentName = row.AgentName
		verified[i].CreatedTS = row.CreatedTS
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result.Granted = verified
	return nil
}

// MaxReservationExtensionSeconds is the maximum extension supported by the
// Agent Mail renewal tool. A larger value would be silently clamped.
const MaxReservationExtensionSeconds = 365 * 24 * 60 * 60

// RenewOwnedReservations extends an operator's selected active leases once.
// With no IDs, snapshot the owner's current grants before sending exact IDs.
// The returned count includes only independently verified expiry advances.
func (c *Client) RenewOwnedReservations(ctx context.Context, projectKey, owner string, extendSeconds int, ids ...int) (*RenewReservationsResult, error) {
	if ctx == nil || strings.TrimSpace(projectKey) == "" || strings.TrimSpace(owner) == "" || extendSeconds <= 0 {
		return nil, errors.New("reservation renewal requires a context, project, owner and positive extension")
	}
	if extendSeconds > MaxReservationExtensionSeconds {
		return nil, fmt.Errorf("reservation extension exceeds %d seconds", MaxReservationExtensionSeconds)
	}
	wanted := make(map[int]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || wanted[id] {
			return nil, fmt.Errorf("invalid or repeated reservation ID %d", id)
		}
		wanted[id] = true
	}
	project, err := c.ReadReservationProject(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	rows, err := c.ReadActiveReservations(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	before := make(map[int]FileReservation)
	var selected []int
	for _, row := range rows {
		if row.ProjectID != project.ID {
			return nil, fmt.Errorf("reservation %d does not belong to project %d", row.ID, project.ID)
		}
		if (len(wanted) > 0 && !wanted[row.ID]) || !strings.EqualFold(owner, row.AgentName) || row.ReleasedTS != nil {
			continue
		}
		if row.ExpiresTS.IsZero() {
			return nil, fmt.Errorf("reservation %d has no verifiable expiry", row.ID)
		}
		if row.ExpiresTS.After(now) {
			before[row.ID] = row
			selected = append(selected, row.ID)
		}
	}
	if len(selected) == 0 || (len(wanted) > 0 && len(selected) != len(wanted)) {
		return nil, fmt.Errorf("%w: no active reservations were renewed; requested leases are missing or not held by %s", ErrNotFound, owner)
	}
	_, callErr := c.RenewReservations(ctx, RenewReservationsOptions{
		ProjectKey: projectKey, AgentName: before[selected[0]].AgentName,
		ExtendSeconds: extendSeconds, ReservationIDs: selected,
	})
	// A lost reply may follow a committed change. Read once; never replay
	// an additive operation or accept its reported count as ownership proof.
	after, err := c.ReadActiveReservations(ctx, projectKey)
	if err != nil {
		return nil, errors.Join(callErr, fmt.Errorf("%w: read back renewal before retrying: %w", ErrReservationUnverified, err))
	}
	result := &RenewReservationsResult{}
	extension := time.Duration(extendSeconds) * time.Second
	for _, row := range after {
		old, ok := before[row.ID]
		if !ok || row.ProjectID != old.ProjectID || row.AgentName != old.AgentName ||
			row.PathPattern != old.PathPattern || row.Reason != old.Reason || row.Exclusive != old.Exclusive ||
			!row.CreatedTS.Equal(old.CreatedTS.Time) || row.ReleasedTS != nil || !row.ExpiresTS.After(time.Now()) ||
			row.ExpiresTS.Before(old.ExpiresTS.Add(extension)) {
			continue
		}
		result.Reservations = append(result.Reservations, RenewedReservation{
			ID: row.ID, PathPattern: row.PathPattern, OldExpiresTS: old.ExpiresTS, NewExpiresTS: row.ExpiresTS,
		})
	}
	result.Renewed = len(result.Reservations)
	if result.Renewed != len(selected) {
		return result, errors.Join(callErr, fmt.Errorf("%w: verified the requested expiry extension for %d of %d reservations; inspect leases before retrying", ErrReservationUnverified, result.Renewed, len(selected)))
	}
	return result, nil
}
